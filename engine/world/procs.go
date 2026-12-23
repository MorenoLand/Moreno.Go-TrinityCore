package world

import (
	"context"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	protocol "github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Enchant proc attributes (SpellMgr.h:268-272) and the combat-spell
// enchantment effect type (DBCEnums.h:356).
const (
	enchantProcAttrWhiteHit uint32 = 0x00000001 // ENCHANT_PROC_ATTR_WHITE_HIT
	enchantProcAttrLimit60  uint32 = 0x00000002 // ENCHANT_PROC_ATTR_LIMIT_60

	itemEnchantmentTypeCombatSpell uint32 = 1 // ITEM_ENCHANTMENT_TYPE_COMBAT_SPELL

	// Enchantment slots (ItemDefines.h:146-160): the item_instance
	// enchantments column packs (id, duration, charges) triplets.
	tempEnchantmentSlot = 1  // TEMP_ENCHANTMENT_SLOT
	maxEnchantmentSlot  = 12 // MAX_ENCHANTMENT_SLOT
)

// enchantProcData mirrors SpellEnchantProcEntry (SpellMgr.h:274-280), one
// spell_enchant_proc_data row.
type enchantProcData struct {
	Chance         float32
	ProcsPerMinute float32
	HitMask        uint32
	AttributesMask uint32
}

// getEnchantProcData returns the spell_enchant_proc_data row for an enchant
// ID, mirroring SpellMgr::LoadSpellEnchantProcData (SpellMgr.cpp:2080-2120).
// A missing table or query error degrades to an empty map, matching C++'s
// load-empty behavior; ok is false when no row exists.
func (s *Server) getEnchantProcData(enchantID uint32) (enchantProcData, bool) {
	if s == nil {
		return enchantProcData{}, false
	}
	s.enchantProcAttrMu.RLock()
	if s.enchantProcAttrLoaded {
		data, ok := s.enchantProcAttrs[enchantID]
		s.enchantProcAttrMu.RUnlock()
		return data, ok
	}
	s.enchantProcAttrMu.RUnlock()

	s.enchantProcAttrMu.Lock()
	defer s.enchantProcAttrMu.Unlock()
	if s.enchantProcAttrLoaded {
		data, ok := s.enchantProcAttrs[enchantID]
		return data, ok
	}
	s.enchantProcAttrs = make(map[uint32]enchantProcData)
	s.enchantProcAttrLoaded = true
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		rows, err := s.WorldStore.DB.Query(`SELECT EnchantID, Chance, ProcsPerMinute, HitMask, AttributesMask FROM spell_enchant_proc_data`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var entry uint32
				var data enchantProcData
				if err := rows.Scan(&entry, &data.Chance, &data.ProcsPerMinute, &data.HitMask, &data.AttributesMask); err == nil && entry > 0 {
					s.enchantProcAttrs[entry] = data
				}
			}
		}
	}
	data, ok := s.enchantProcAttrs[enchantID]
	return data, ok
}

// selectNearbyTarget mirrors Unit::SelectNearbyTarget (Unit.cpp:10811-10840):
// every alive unfriendly unit in range (neutrals count unfriendly,
// AnyUnfriendlyUnitInObjectRangeCheck, GridNotifiers.h:916), minus the
// current victim and the exclude, minus non-LoS targets, totems,
// spirit services and critters; a uniform random pick of what
// remains, or false when nothing qualifies. The range gate is the
// shared in-range family (lua_worldobject_range.go: IsWithinDistInMap
// 3D + both reaches, same map and phase overlap). Only callers in C++
// are Blade Flurry (spell_rogue.cpp:79) and Sweeping Strikes
// (spell_warrior.cpp:981); both port in Lua through the
// SelectNearbyTarget bridges (lua_player.go player surface,
// lua_creature_events.go creature surface) over this twin.
func (s *session) selectNearbyTarget(ctx context.Context, excludeGUID uint64, dist float32) (uint64, bool) {
	if s == nil || s.player == nil || s.server == nil || dist < 0 {
		return 0, false
	}
	return s.server.selectNearbyTargetFromOrigin(ctx, s.luaRangeOriginForPlayer(), s.attackTarget, excludeGUID, dist)
}

// selectNearbyTargetCreature is the creature twin: GetVictim() reads
// the motion's current target (the threat victim model).
func (s *Server) selectNearbyTargetCreature(ctx context.Context, motion *creatureMotion, excludeGUID uint64, dist float32) (uint64, bool) {
	if s == nil || motion == nil || dist < 0 {
		return 0, false
	}
	s.motionMu.Lock()
	victimGUID := motion.TargetGUID
	s.motionMu.Unlock()
	return s.selectNearbyTargetFromOrigin(ctx, s.luaRangeOriginForMotion(motion), victimGUID, excludeGUID, dist)
}

func (s *Server) selectNearbyTargetFromOrigin(ctx context.Context, origin luaRangeOrigin, victimGUID, excludeGUID uint64, dist float32) (uint64, bool) {
	if origin.srv == nil {
		return 0, false
	}
	cands := s.luaRangeCollect(ctx, origin, []luaRangeKind{luaRangeKindPlayer, luaRangeKindCreature}, dist)
	pool := make([]uint64, 0, len(cands))
	for _, cand := range cands {
		if _, ok := origin.passes(s, cand, float64(dist), 0, 0, 1, 0); !ok {
			continue
		}
		// AnyUnfriendlyUnitInObjectRangeCheck is !IsFriendlyTo, so
		// neutrals count: the hostile=1 gate reads IsHostileTo and
		// drops them. The shared friendly twin decides instead.
		if origin.unit == nil || s.luaRangeFriendlyTo(*origin.unit, cand) {
			continue
		}
		if cand.guid == victimGUID || cand.guid == excludeGUID {
			continue
		}
		if !s.hasLineOfSight(origin.mapID, origin.x, origin.y, origin.z, cand.x, cand.y, cand.z) {
			continue
		}
		// Unit::IsTotem (Unit.h:841): the totem-GUID registries plus
		// the motion flag — a creature-summoned totem motion that
		// never entered either registry still reads IsTotem in C++.
		if s.isTotemGUID(cand.guid) || (cand.motion != nil && cand.motion.IsTotem) {
			continue
		}
		if cand.motion != nil {
			if cand.motion.CreatureType == creatureTypeCritter {
				continue
			}
			if cand.motion.NPCFlags&0x0000C000 != 0 { // UNIT_NPC_FLAG_SPIRITHEALER | UNIT_NPC_FLAG_SPIRITGUIDE
				continue
			}
		}
		pool = append(pool, cand.guid)
	}
	if len(pool) == 0 {
		return 0, false
	}
	return pool[rand.Intn(len(pool))], true
}

// Proc spell IDs triggered by weapon enchantments, trinkets, and talents.
// Weapon-enchant proc spells resolve generically from
// SpellItemEnchantment.dbc EffectArg (Player::CastItemCombatSpell,
// Player.cpp:8149-8223); these constants name the well-known ones for
// duration fallbacks elsewhere, not for proc resolution.
const (
	ProcSpellFieryWeapon = 13897 // Fiery Weapon damage
	ProcSpellCrusader    = 20007 // Holy Strength (+100 Str + Heal)
	ProcSpellMongoose    = 28093 // Lightning Speed (+120 Agi + 2% Haste)
	ProcSpellExecutioner = 42976 // Executioner (+120 ArP)
	ProcSpellBerserking  = 59620 // Berserking (+400 AP)
	ProcSpellBlackMagic  = 59626 // Black Magic (+250 Haste)
	ProcSpellCrippling   = 3408  // Crippling Poison (-70% speed)
	ProcSpellInstantPois = 57965 // Instant Poison IX
	ProcSpellDeadlyPois  = 57970 // Deadly Poison IX
	ProcSpellWoundPois   = 57975 // Wound Poison VII

	// Trinket Proc Spells & ICDs
	// Deathbringer's Will (DBW) - 45s ICD. Buff IDs are C++-exact
	// vs the DeathbringersWill enum (spell_item.cpp:543-554):
	// normal Str 71484 / Agi 71485 / AP 71486 / Crit 71491 /
	// Haste 71492, heroic Agi 71556 / AP 71558 / Crit 71559 /
	// Haste 71560 / Str 71561.
	ProcSpellDBWAgilityNorm  = 71485 // +600 Agi (Taunka)
	ProcSpellDBWStrengthNorm = 71484 // +600 Str (Vrykul)
	ProcSpellDBWAPNorm       = 71486 // +1200 AP (Iron Dwarf)
	ProcSpellDBWCritNorm     = 71491 // +600 Crit (Iron Dwarf)
	ProcSpellDBWHasteNorm    = 71492 // +600 Haste (Vrykul)
	ProcSpellDBWAgilityHero  = 71556 // +700 Agi
	ProcSpellDBWStrengthHero = 71561 // +700 Str
	ProcSpellDBWAPHero       = 71558 // +1400 AP
	ProcSpellDBWCritHero     = 71559 // +700 Crit
	ProcSpellDBWHasteHero    = 71560 // +700 Haste

	// Whispering Fanged Skull (WFS) - 45s ICD
	ProcSpellWFSNorm = 71401 // +1100 AP
	ProcSpellWFSHero = 71403 // +1250 AP

	// Death's Choice / Death's Verdict - 45s ICD
	ProcSpellDeathsChoiceNorm = 67703 // +450 Str/Agi
	ProcSpellDeathsChoiceHero = 67772 // +510 Str/Agi

	// Darkmoon Card: Greatness - 45s ICD
	ProcSpellDMCGStrength  = 60229 // +300 Str
	ProcSpellDMCGAgility   = 60233 // +300 Agi
	ProcSpellDMCGIntellect = 60234 // +300 Int
	ProcSpellDMCGSpirit    = 60235 // +300 Spi

	// Mjolnir Runestone - 45s ICD
	ProcSpellMjolnirRunestone = 60298 // +665 ArP

	// Ashen Band rings have no hand-rolled proc here: 71562 is the
	// Deathbringer's Will heroic aura and 71563 the Deadly Precision
	// dummy (spell_item.cpp:518,561), not ring buffs — the old
	// constants cast the wrong spells live. The rings' item spells
	// (Vengeance 71650, Destruction 71581, TDB item_template
	// spellid_1, trigger 5) are equip auras whose
	// SPELL_AURA_PROC_TRIGGER_SPELL buffs ride Spell.dbc, unmodeled.

	// Sundial of the Exiled - 45s ICD
	ProcSpellSundialOfTheExiled = 59626 // +590 SP

	// Reign of the Dead / Reign of the Unliving - 2s ICD
	ProcSpellReignOfTheDeadNorm = 67758 // Mote of Anger
	ProcSpellReignOfTheDeadHero = 67759

	// Talent / Class Ability ICDs
	ProcSpellSuddenDeath = 52437 // Sudden Death (Warrior, 10s ICD)
	ProcSpellSwordSpec   = 12281 // Sword Specialization (0.5s ICD)
	ProcSpellWindfury    = 25505 // Windfury Weapon (3.0s ICD)
)

// Item IDs for popular proc trinkets and rings
const (
	ItemDeathbringersWillNorm = 50362
	ItemDeathbringersWillHero = 50363

	ItemWhisperingFangedSkullNorm = 50342
	ItemWhisperingFangedSkullHero = 50343

	ItemDeathsChoiceNormA = 47115
	ItemDeathsChoiceHeroA = 47131
	ItemDeathsChoiceNormH = 47303
	ItemDeathsChoiceHeroH = 47464

	ItemDMCGStrength  = 44253
	ItemDMCGAgility   = 44254
	ItemDMCGIntellect = 44255
	ItemDMCGSpirit    = 44256

	ItemMjolnirRunestone = 45931

	ItemSundialOfTheExiled = 40682

	ItemReignOfTheDeadNorm = 47182
	ItemReignOfTheDeadHero = 47188
)

// spellAttr4CantTriggerItemSpells is SPELL_ATTR4_CANT_TRIGGER_ITEM_SPELLS
// (SharedDefines.h:583); ATTR4 is Go's AttributesEx4 (Spell.dbc field 8).
const spellAttr4CantTriggerItemSpells uint32 = 0x00800000

// spellHitMayFireItemProcs mirrors the spell-hit gate on item combat spells
// (Spell.cpp:2588-2596): on spell hits they fire only for melee/ranged
// damage-class spells without SPELL_ATTR0_STOP_ATTACK_TARGET or
// SPELL_ATTR4_CANT_TRIGGER_ITEM_SPELLS. The fork loads DmgClass from
// Spell.dbc field 213 (SpellInfo.cpp:856), which Go parses as
// Spell.DefenseType. Unresolvable DBC data fails open, preserving the
// previous behavior.
func (s *session) spellHitMayFireItemProcs(spellID uint32) bool {
	if s == nil || s.server == nil || s.server.Data == nil {
		return true
	}
	spell, ok, err := s.server.Data.Spell(spellID)
	if err != nil || !ok {
		return true
	}
	if spell.DefenseType != spellDamageClassMelee && spell.DefenseType != spellDamageClassRanged {
		return false
	}
	if spell.Attributes&spellAttr0StopAttackTarget != 0 {
		return false
	}
	if spell.AttributesEx4&spellAttr4CantTriggerItemSpells != 0 {
		return false
	}
	return true
}

// spellHitCanTriggerItemProcs mirrors the canTrigger gate on item combat
// spells (Player::CastItemCombatSpell, Player.cpp:8109): the item-spell
// table is only evaluated when the hit mask intersects
// PROC_HIT_NORMAL | PROC_HIT_CRITICAL | PROC_HIT_ABSORB. A missed spell
// carries PROC_HIT_MISS (createProcHitMask, Unit.cpp:10179), an immune
// target PROC_HIT_IMMUNE (Spell.cpp:2581), and a fully resisted hit
// PROC_HIT_FULL_RESIST — none of which intersect, so no item procs fire.
// A fully absorbed hit still carries PROC_HIT_ABSORB and fires, so a
// nonzero absorb keeps the gate open. The same default hit mask applies
// inside SpellMgr::CanSpellTriggerProcOnEvent (SpellMgr.cpp:562-576).
func spellHitCanTriggerItemProcs(isHit, immune, fullyResisted bool, absorbed uint32) bool {
	if !isHit || immune || (fullyResisted && absorbed == 0) {
		return false
	}
	return true
}

// ppmChancePercent mirrors Unit::GetPPMProcChance (Unit.cpp:8296-8309):
// a non-positive PPM returns 0 BEFORE the SPELLMOD_PROC_PER_MINUTE fold, so
// a flat op-26 mod can never resurrect a zero/negative PPM; the percent
// floor((speed * PPM) / 600) is computed in float32 like the C++ float
// arithmetic, so a 2.6s weapon at 1.0 PPM procs at 4.0%, not 4.33%.
// modOwner is the caster's spell-mod owner (GetSpellModOwner); a nil
// owner leaves the PPM unmodified.
func ppmChancePercent(modOwner *session, procSpell wotlk.Spell, ppm float32, weaponSpeedMs uint32) float64 {
	if ppm <= 0 {
		return 0
	}
	if modOwner != nil {
		ppm = float32(modOwner.applySpellModFloat(procSpell, spellModProcPerMinute, float64(ppm)))
	}
	return float64(float32(math.Floor(float64(float32(weaponSpeedMs) * ppm / 600.0))))
}

// rollChancePercent mirrors roll_chance_f: rand*100 < chance. A chance at
// or below 0 never fires; 100 or more always does.
func rollChancePercent(chance float64) bool {
	return rand.Float64()*100 < chance
}

// procChanceDefault resolves the proc roll chance for a triggered proc spell.
// Mirrors TrinityCore SpellMgr::LoadSpellProc (SpellMgr.cpp:1597): a proc entry
// with no explicit Chance and no ProcsPerMinute falls back to the proc spell's
// Spell.dbc ProcChance (field 35). Go's per-item chances stand in for the
// spell_proc table rows, so they win when set; the DBC field is the default.
func (s *session) procChanceDefault(procSpellID uint32, configuredChance float64) float64 {
	if configuredChance > 0 {
		return configuredChance
	}
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	spell, ok, err := s.server.Data.Spell(procSpellID)
	if err != nil || !ok {
		return 0
	}
	return float64(spell.ProcChance) / 100.0
}

// advantageT10ProcAllowed mirrors spell_dk_advantage_t10_4p::CheckProc
// (spell_dk.cpp:229-247): the T10 4P melee bonus procs only when the
// actor is a Death Knight player with every rune on cooldown
// (GetRuneCooldown(i) != 0 for all MAX_RUNES). The default trigger
// (70657) is DBC-driven, so this gate alone is the port; Lua has no
// rune-cooldown bridge, so there is no ev6 twin.
func (s *session) advantageT10ProcAllowed(ev procEventInfo) bool {
	if s == nil || s.player == nil || s.player.Class != classDeathKnight {
		return false
	}
	if ev.actorGUID != s.playerGUID {
		return false
	}
	if s.runes == nil {
		return false
	}
	nowMs := time.Now().UnixMilli()
	for i := 0; i < maxRunes; i++ {
		if s.runes.runeCooldownRemainingMs(i, nowMs) == 0 {
			return false
		}
	}
	return true
}

// hungeringColdProcAllowed mirrors spell_dk_hungering_cold::CheckProc
// (spell_dk.cpp:1371-1379): melee damage (no triggering spell) always
// procs; a triggering spell procs unless its Dispel is DISPEL_DISEASE.
// The default trigger is DBC-driven, so this gate alone is the port,
// like the 70656 gate below. DORMANT until Spell.dbc ships the 51209
// proc entry.
func (s *session) hungeringColdProcAllowed(ev procEventInfo) bool {
	if ev.eventSpell == nil {
		return true
	}
	return ev.eventSpell.DispelType != dispelDisease
}

// burningDeterminationProcAllowed mirrors
// spell_mage_burning_determination::CheckProc (spell_mage.cpp:272-281):
// the aura only procs when the triggering spell's mechanic mask
// carries MECHANIC_INTERRUPT (26) or MECHANIC_SILENCE (9)
// (SharedDefines.h:1366,1383). The mask is the OR over the triggering
// spell's effect mechanics, the Second Wind precedent in
// scriptAuraProcCast below. The default trigger is DBC-driven, so this
// gate alone is the port. Both ranks share the loader
// (spell_mage.cpp:261,1486). DORMANT until Spell.dbc ships the
// 54747/54748 proc entries.
func (s *session) burningDeterminationProcAllowed(ev procEventInfo) bool {
	if ev.eventSpell == nil {
		return false
	}
	var mechanicMask uint32
	for _, eff := range ev.eventSpell.Effects {
		if eff.Mechanic < 32 {
			mechanicMask |= uint32(1) << eff.Mechanic
		}
	}
	return mechanicMask&((uint32(1)<<26)|(uint32(1)<<9)) != 0
}

// retaliationProcAllowed mirrors spell_warr_retaliation::CheckProc
// (spell_warrior.cpp:821-826): the attack must come from the front
// (GetTarget()->isInFront(actor, PI) — the 180-degree frontal arc,
// the combat.go attackerInFront idiom) and the warrior must not be
// stunned (UNIT_STATE_STUNNED, the conditions.go hasAuraType
// (spellAuraModStun) live source). The gate runs before the chance
// roll, like the C++ CheckProc in GetProcEffectMask (70656 precedent
// above). DORMANT until Spell.dbc ships the 20230 proc entry.
func (s *session) retaliationProcAllowed(ctx context.Context, ev procEventInfo) bool {
	if s == nil || s.player == nil || ev.actorGUID == 0 {
		return false
	}
	if s.hasAuraType(spellAuraModStun) {
		return false
	}
	actor, ok := s.getCombatTarget(ctx, ev.actorGUID)
	if !ok {
		return false
	}
	return hasInArc(s.player.Orientation, s.player.X, s.player.Y, actor.X, actor.Y, math.Pi)
}

// cheatDeathProcAllowed mirrors spell_warr_t3_prot_8p_bonus::CheckProc
// (spell_warrior.cpp:1064-1076): the ACTION TARGET (the holder on a
// taken event, Unit.cpp:10412) is below 20% health already, or the
// incoming damage would drop it below 20%
// (HealthBelowPctDamaged(20, damage), Unit.h:873 — the 57989
// boss_ai.go formula: post-damage health strictly below
// maxHealth*20/100). The gate runs before the chance roll, like the
// C++ CheckProc in GetProcEffectMask (70656 precedent above). The
// default proc action is DBC-driven, so this gate alone is the port.
// DORMANT until Spell.dbc ships the 28845 proc entry.
func (s *session) cheatDeathProcAllowed(ctx context.Context, ev procEventInfo, triggerTargetGUID uint64) bool {
	if s == nil || s.player == nil || s.server == nil {
		return false
	}
	actionTarget := procActionTargetGUID(ev.actorGUID, s.playerGUID, triggerTargetGUID)
	if actionTarget == 0 {
		return false
	}
	target, ok := s.getCombatTarget(ctx, actionTarget)
	if !ok || target.MaxHealth == 0 {
		return false
	}
	if int64(target.Health) < int64(target.MaxHealth)*20/100 {
		return true
	}
	if ev.damage == 0 {
		return false
	}
	return int64(target.Health)-int64(ev.damage) < int64(target.MaxHealth)*20/100
}

// combustionCheckProc mirrors spell_mage_combustion::CheckProc
// (spell_mage.cpp:395-409): a non-critical hit casts the Combustion
// proc aura (28682) on the actor, triggered, and takes no charge; a
// critical hit lets the default proc action run. The cast rides the
// aura-triggered guards the proc arms use, so the 28682 cast cannot
// re-proc Combustion itself. DORMANT until Spell.dbc ships the 11129
// proc entry.
func (s *session) combustionCheckProc(ctx context.Context, ev procEventInfo) bool {
	if ev.hitMask&procHitCritical != 0 {
		return true
	}
	if s == nil || s.player == nil || s.server == nil || ev.actorGUID == 0 {
		return false
	}
	s.triggeredByAuraCast = true
	s.triggeredByAuraSpell = 11129
	s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 28682, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID})
	s.triggeredByAuraCast = false
	s.triggeredByAuraSpell = 0
	return false
}

// focusMagicProcAllowed mirrors spell_mage_focus_magic::CheckProc
// (spell_mage.cpp:737-741): the proc target is the aura's caster (the
// mage who cast Focus Magic on the holder) and the proc only fires while
// that caster is alive. The caster is always a mage player, so the
// session lookup covers the live cases; an offline caster has no session
// and the gate stays closed, matching C++ GetCaster() returning null.
// DORMANT until Spell.dbc ships the 54646 proc entry.
func (s *session) focusMagicProcAllowed(aura *activeAura) bool {
	if aura == nil || aura.CasterGUID == 0 {
		return false
	}
	if s == nil || s.server == nil {
		return false
	}
	if casterSess := s.server.findSessionByGUID(aura.CasterGUID); casterSess != nil && casterSess.player != nil {
		return casterSess.player.Health > 0
	}
	return false
}

// genExtraEffectsProcAllowed mirrors
// spell_mage_gen_extra_effects::CheckProc (spell_mage.cpp:784-799): the
// actor never procs from an event whose proc target is itself (the
// Arcane Missiles double-proc guard), and a live T8 4P bonus aura
// (64869 EFFECT_0) suppresses the proc on its own chance roll
// (roll_chance_i on the effect amount; a missing aura never suppresses).
// DORMANT until Spell.dbc ships the 48108 proc entry.
func (s *session) genExtraEffectsProcAllowed(ev procEventInfo, triggerTargetGUID uint64) bool {
	if ev.actorGUID != 0 && ev.actorGUID == triggerTargetGUID {
		return false
	}
	if s == nil || s.server == nil || ev.actorGUID == 0 {
		return true
	}
	if actorSess := s.server.findSessionByGUID(ev.actorGUID); actorSess != nil {
		if amt, ok := actorSess.auraEffectAmount(64869, 0); ok && amt > 0 && rand.Intn(100) < int(amt) {
			return false
		}
	}
	return true
}

// glyphOfArcaneShotProcAllowed mirrors
// spell_hun_glyph_of_arcane_shot::CheckProc (spell_hunter.cpp:430-451):
// the proc target must carry a sting cast by the holder — hunter family,
// SpellFamilyFlags HasFlag(0xC000, 0x1080) (Util.h:401-404, OR across
// parts: Serpent, Viper, Scorpid, Wyvern Sting). The aura scan is the
// chimera-shot scan (spells.go) over the hit unit's auras, candidates
// collected under the aura lock and DBC-read after it.
func (s *session) glyphOfArcaneShotProcAllowed(targetGUID uint64, casterGUID uint64) bool {
	if s == nil || s.server == nil || s.server.Data == nil || targetGUID == 0 {
		return false
	}
	var candidates []uint32
	if targetSess := s.server.findSessionByGUID(targetGUID); targetSess != nil && targetSess.player != nil {
		targetSess.castMu.Lock()
		for _, aura := range targetSess.activeAuras {
			if aura == nil || aura.CasterGUID != casterGUID {
				continue
			}
			candidates = append(candidates, aura.SpellID)
		}
		targetSess.castMu.Unlock()
	} else if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, targetGUID); motion != nil {
		key := creatureAuraKeyForMotion(motion)
		s.server.auraMu.Lock()
		for _, aura := range s.server.activeCreatureAuras[key] {
			if aura == nil || aura.CasterGUID != casterGUID {
				continue
			}
			candidates = append(candidates, aura.SpellID)
		}
		s.server.auraMu.Unlock()
	} else {
		return false
	}
	for _, spellID := range candidates {
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		if spell.SpellFamilyName == spellFamilyHunter && len(spell.SpellFamilyFlags) >= 2 &&
			(spell.SpellFamilyFlags[0]&0xC000 != 0 || spell.SpellFamilyFlags[1]&0x1080 != 0) {
			return true
		}
	}
	return false
}

// roarOfSacrificeProcAllowed mirrors
// spell_hun_roar_of_sacrifice::CheckProc (spell_hunter.cpp:1279-1292):
// the proc needs a damage event (DamageInfo non-null in C++; the
// ev.damage == 0 proxy stands in, as in checkEffectProcGates), a
// damage school intersecting the EFFECT_1 MiscValue mask, and a live
// aura caster (GetCaster() non-null).
func (s *session) roarOfSacrificeProcAllowed(aura *activeAura, auraSpell wotlk.Spell, ev procEventInfo) bool {
	if aura == nil || aura.CasterGUID == 0 {
		return false
	}
	if ev.damage == 0 {
		return false
	}
	if len(auraSpell.Effects) < 2 {
		return false
	}
	return ev.schoolMask&uint32(auraSpell.Effects[1].MiscValue) != 0
}

// lockAndLoadProcAllowed mirrors
// spell_hun_lock_and_load::CheckProc/CheckTrapProc/CheckPeriodicProc
// (spell_hunter.cpp:759-790): the marker aura 67544 blocks re-procs, a
// trap-activation event procs only from a frost-school trap spell with a
// roll against the EFFECT_0 amount, and a periodic event procs only
// with a roll against the EFFECT_1 amount. The ev6 hook carries no type
// mask or proc spell, so the leg checks and rolls run here before the
// chance roll, like the roar-of-sacrifice gate above; the Lua handler
// only does HandleProc (cast trigger 56453 + marker 67544). The
// marker check reads the session player's auras: trap and periodic
// procs reach this loop as the hunter's own events, never the pet's.
func (s *session) lockAndLoadProcAllowed(aura *activeAura, auraSpell wotlk.Spell, ev procEventInfo) bool {
	if aura == nil {
		return false
	}
	if s.hasAura(67544) {
		return false
	}
	if ev.typeMask&procFlagDoneTrapActivation != 0 {
		if ev.eventSpell == nil || ev.eventSpell.SchoolMask&spellSchoolMaskFrost == 0 {
			return false
		}
		return rand.Float64()*100 < float64(aura.Amounts[0])
	}
	if ev.typeMask&procFlagDonePeriodic != 0 {
		return rand.Float64()*100 < float64(aura.Amounts[1])
	}
	return false
}

// isProcOnCooldown checks whether an internal cooldown (ICD) is active for the given proc ID.
func (s *session) isProcOnCooldown(procID uint32) bool {
	if s == nil || s.procICD == nil {
		return false
	}
	expires, ok := s.procICD[procID]
	if !ok {
		return false
	}
	return time.Now().Before(expires)
}

// triggerProcCooldown registers an internal cooldown for the given proc ID.
func (s *session) triggerProcCooldown(procID uint32, duration time.Duration) {
	if s == nil || duration <= 0 {
		return
	}
	if s.procICD == nil {
		s.procICD = make(map[uint32]time.Time)
	}
	s.procICD[procID] = time.Now().Add(duration)
}

// getProcRemainingCooldown returns the remaining duration of an active ICD.
func (s *session) getProcRemainingCooldown(procID uint32) time.Duration {
	if s == nil || s.procICD == nil {
		return 0
	}
	expires, ok := s.procICD[procID]
	if !ok {
		return 0
	}
	now := time.Now()
	if now.Before(expires) {
		return expires.Sub(now)
	}
	return 0
}

// canUseAttackType mirrors Unit::CanUseAttackType (Unit.cpp:2462-2475): the
// mainhand swing is lost to UNIT_FLAG_DISARMED, the offhand swing to
// UNIT_FLAG2_DISARM_OFFHAND, the ranged swing to UNIT_FLAG2_DISARM_RANGED;
// any other attack type is always usable. Player::CastItemCombatSpell
// (Player.cpp:8066) gates both its template and enchant arms on it.
func (s *session) canUseAttackType(attType protocol.WeaponAttackType) bool {
	if s == nil || s.player == nil {
		return false
	}
	switch attType {
	case protocol.BaseAttack:
		return s.player.UnitFlags&unitFlagDisarmed == 0
	case protocol.OffAttack:
		return s.player.UnitFlags2&unitFlag2DisarmOffhand == 0
	case protocol.RangedAttack:
		return s.player.UnitFlags2&unitFlag2DisarmRanged == 0
	default:
		return true
	}
}

// windfuryWeaponProc resolves the spell_sha_windfury_weapon CheckProc
// (spell_shaman.cpp:2387-2435) for the aura's cast item: the item must
// still be equipped, in the mainhand or offhand slot matching the swing's
// proc flags, and carrying a temporary enchantment (index 3 of the
// item_instance enchantments column, TEMP_ENCHANTMENT_SLOT). The attack
// type follows the slot (GetAttackBySlot); a swapped or unenchanted
// weapon never procs. The NPCBot leg has no Go model.
func (s *session) windfuryWeaponProc(ctx context.Context, aura *activeAura, ev procEventInfo) (offhand bool, tempEnchantID uint32, ok bool) {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || ctx == nil || aura == nil || aura.ItemGUID == 0 {
		return false, 0, false
	}
	var slot int64
	var encStr string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ci.slot, COALESCE(ii.enchantments, '') FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? AND ci.item = ? AND ci.bag = 0 LIMIT 1`, s.playerGUID, int64(aura.ItemGUID)).Scan(&slot, &encStr); err != nil {
		return false, 0, false
	}
	switch slot {
	case int64(equipSlotMainhand):
	case int64(equipSlotOffhand):
		offhand = true
	default:
		return false, 0, false
	}
	if offhand {
		if ev.typeMask&procFlagDoneOffhandAttack == 0 {
			return false, 0, false
		}
	} else if ev.typeMask&procFlagDoneMainhandAttack == 0 {
		return false, 0, false
	}
	fields := strings.Fields(encStr)
	if len(fields) <= 3 {
		return false, 0, false
	}
	tempID, err := strconv.ParseUint(fields[3], 10, 32)
	if err != nil || tempID == 0 {
		return false, 0, false
	}
	return offhand, uint32(tempID), true
}

// getEquipmentItem returns the item entry ID present on the given equipment slot.
func (s *session) getEquipmentItem(slot uint8) uint32 {
	if s == nil || s.player == nil || s.player.Equipment == "" {
		return 0
	}
	fields := strings.Fields(s.player.Equipment)
	itemIdx := int(slot) * 2
	if itemIdx >= len(fields) {
		return 0
	}
	itemID, err := strconv.ParseUint(fields[itemIdx], 10, 32)
	if err != nil {
		return 0
	}
	return uint32(itemID)
}

// procWeaponEnchantments evaluates item combat spells and combat-spell
// enchantments on a successful melee swing, mirroring
// Player::CastItemCombatSpell (Player.cpp:8055-8223) via DealMeleeDamage
// (Unit.cpp:1549). The hit mask derives from the outcome alone: the
// absorb/block amounts are not threaded from the combat.go caller, so a
// fully absorbed swing reads as a plain normal/critical hit here.
func (s *session) procWeaponEnchantments(ctx context.Context, target combatTarget, attType protocol.WeaponAttackType, outcome protocol.MeleeHitOutcome) {
	if s == nil || s.player == nil || target.Health == 0 {
		return
	}
	// Player::CastItemCombatSpell (Player.cpp:8066): a disarmed attack type
	// procs nothing — the overload-1 CanUseAttackType gate covers the
	// template and enchant arms alike (Unit::CanUseAttackType,
	// Unit.cpp:2462-2475).
	if !s.canUseAttackType(attType) {
		return
	}

	// DamageInfo hit mask from the outcome (Unit.cpp:139-185): avoidance
	// outcomes still evaluate, since a spell_enchant_proc_data HitMask
	// naming miss/dodge/parry fires there (Player.cpp:8165-8170) even
	// though the template arm's canTrigger gate stays shut.
	var hitMask uint32
	switch outcome {
	case protocol.MeleeHitCrit:
		hitMask = procHitCritical
	case protocol.MeleeHitBlock:
		hitMask = procHitNormal | procHitBlock
	case protocol.MeleeHitNormal, protocol.MeleeHitGlancing, protocol.MeleeHitCrushing:
		hitMask = procHitNormal
	case protocol.MeleeHitMiss:
		hitMask = procHitMiss
	case protocol.MeleeHitDodge:
		hitMask = procHitDodge
	case protocol.MeleeHitParry:
		hitMask = procHitParry
	case protocol.MeleeHitEvade, protocol.MeleeHitImmune:
		hitMask = procHitEvade
	default:
		return
	}

	s.procItemCombatSpells(ctx, target, itemCombatProcEvent{
		attType:  attType,
		hitMask:  hitMask,
		swinging: true,
	})
}

// itemSpellTriggerChanceOnHit mirrors ITEM_SPELLTRIGGER_CHANCE_ON_HIT
// (ItemTemplate.h:82): template spells evaluated by
// Player::CastItemCombatSpell (Player.cpp:8105) on damaging melee events.
const itemSpellTriggerChanceOnHit = 2

// itemCombatProcEvent carries the DamageInfo inputs
// Player::CastItemCombatSpell reads: the attack type, the proc hit mask
// (DamageInfo::GetHitMask), whether the event carries a spell info
// (DamageInfo::GetSpellInfo, the white-hit gate), and whether the event
// is the swing itself. swinging matters for GetWeaponProcChance: C++
// resets the swing timer only after AttackerStateUpdate returns
// (Player.cpp:1158,1176), so the swinging arm is still attack-ready
// during its own procs, while Go stamps lastSwing at swing start
// (combat.go) — the flag restores the C++ readiness for that arm. Spell
// hits are not swings: both melee timers are checked as they stand.
// No caller passes RANGED_ATTACK yet (the spell-hit path carries no
// per-spell attack type), so ranged-weapon item procs on auto-shot do
// not evaluate — the weapon-slot match reads BASE_ATTACK there.
type itemCombatProcEvent struct {
	attType  protocol.WeaponAttackType
	hitMask  uint32
	spellHit bool
	swinging bool
}

// weaponProcChancePercent mirrors Unit::GetWeaponProcChance
// (Unit.cpp:8285-8295) exactly: a ready base attack yields
// mainTime*1.8/1000, else a ready off-hand (with an offhand weapon)
// yields offTime*1.6/1000, else 0. Float32 arithmetic like the C++.
func weaponProcChancePercent(baseReady, offReady, haveOffhand bool, mainTime, offTime uint32) float64 {
	if baseReady {
		return float64(float32(mainTime) * 1.8 / 1000.0)
	}
	if haveOffhand && offReady {
		return float64(float32(offTime) * 1.6 / 1000.0)
	}
	return 0
}

// weaponAttackTime is Unit::GetAttackTime for the attack type, with the
// 2000ms seed default the player fields carry before equipment loads.
func (s *session) weaponAttackTime(attType protocol.WeaponAttackType) uint32 {
	t := s.player.AttackTime
	switch attType {
	case protocol.OffAttack:
		t = s.player.OffhandAttackTime
	case protocol.RangedAttack:
		t = s.player.RangedAttackTime
	}
	if t == 0 {
		t = 2000
	}
	return t
}

// weaponProcChance resolves GetWeaponProcChance against the live swing
// timers: readiness is elapsed-since-last-swing against the hasted swing
// duration (the server.go Player::Update ready-check shape), with the
// swinging arm ready by construction (see itemCombatProcEvent). A zero
// last-swing stamp reads ready, like a C++ attack timer at 0.
func (s *session) weaponProcChance(ev itemCombatProcEvent) float64 {
	now := time.Now()
	mainSpeed := 2 * time.Second
	if s.player.AttackTime > 0 {
		mainSpeed = s.getHastedMeleeSpeed(time.Duration(s.player.AttackTime)*time.Millisecond, false)
	}
	offSpeed := 2 * time.Second
	if s.player.OffhandAttackTime > 0 {
		offSpeed = s.getHastedMeleeSpeed(time.Duration(s.player.OffhandAttackTime)*time.Millisecond, true)
	}
	baseReady := (ev.swinging && ev.attType == protocol.BaseAttack) ||
		s.lastSwing.IsZero() || now.Sub(s.lastSwing) >= mainSpeed
	offReady := (ev.swinging && ev.attType == protocol.OffAttack) ||
		s.lastOffhandSwing.IsZero() || now.Sub(s.lastOffhandSwing) >= offSpeed
	return weaponProcChancePercent(baseReady, offReady, s.haveOffhandWeapon(),
		s.weaponAttackTime(protocol.BaseAttack), s.weaponAttackTime(protocol.OffAttack))
}

// itemCombatSpellEntry is one item_template spell row relevant to
// Player::CastItemCombatSpell.
type itemCombatSpellEntry struct {
	spellID uint32
	trigger uint32
	ppm     float64
}

// itemCombatSpellInfo caches an item template's class, delay, and spell
// rows for the CastItemCombatSpell evaluation. Delay is the carrying
// item's template delay (ItemTemplate::Delay), the enchant PPM speed
// (Player.cpp:8195).
type itemCombatSpellInfo struct {
	class    uint32
	subclass uint32
	delay    uint32
	spells   [5]itemCombatSpellEntry
}

// getItemCombatSpellInfo returns the cached class + delay + spell rows
// for an item template, loading them from the world DB's item_template
// on first use. Mirrors the ItemTemplate data
// Player::CastItemCombatSpell (Player.cpp:8055-8223) reads.
func (s *Server) getItemCombatSpellInfo(ctx context.Context, entry uint32) *itemCombatSpellInfo {
	if s == nil || entry == 0 {
		return nil
	}
	s.itemCombatSpellMu.RLock()
	if s.itemCombatSpells != nil {
		if info, ok := s.itemCombatSpells[entry]; ok {
			s.itemCombatSpellMu.RUnlock()
			return info
		}
	}
	s.itemCombatSpellMu.RUnlock()
	if s.WorldStore == nil || s.WorldStore.DB == nil || ctx == nil {
		return nil
	}
	var class, subclass, delay uint32
	var ids, triggers [5]uint32
	var ppms [5]float64
	err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT class, subclass, delay,
		spellid_1, spelltrigger_1, spellppmRate_1,
		spellid_2, spelltrigger_2, spellppmRate_2,
		spellid_3, spelltrigger_3, spellppmRate_3,
		spellid_4, spelltrigger_4, spellppmRate_4,
		spellid_5, spelltrigger_5, spellppmRate_5
		FROM item_template WHERE entry = ? LIMIT 1`, entry).Scan(&class, &subclass, &delay,
		&ids[0], &triggers[0], &ppms[0],
		&ids[1], &triggers[1], &ppms[1],
		&ids[2], &triggers[2], &ppms[2],
		&ids[3], &triggers[3], &ppms[3],
		&ids[4], &triggers[4], &ppms[4])
	if err != nil {
		return nil
	}
	info := &itemCombatSpellInfo{class: class, subclass: subclass, delay: delay}
	for i := 0; i < 5; i++ {
		info.spells[i] = itemCombatSpellEntry{spellID: ids[i], trigger: triggers[i], ppm: ppms[i]}
	}
	s.itemCombatSpellMu.Lock()
	if s.itemCombatSpells == nil {
		s.itemCombatSpells = make(map[uint32]*itemCombatSpellInfo)
	}
	s.itemCombatSpells[entry] = info
	s.itemCombatSpellMu.Unlock()
	return info
}

// procItemCombatSpells mirrors Player::CastItemCombatSpell
// (Player.cpp:8055-8223): every equipped item evaluates its
// ITEM_SPELLTRIGGER_CHANCE_ON_HIT template spells and then its
// combat-spell enchantments, in equipment-slot order. Broken items are
// skipped; weapon-class items only proc from the slot matching the
// attack type (mainhand/offhand/ranged), non-weapons from any hit. The
// extra-attacks gate (m_extraAttacks + SPELL_EFFECT_ADD_EXTRA_ATTACKS,
// Player.cpp:8135) aborts that item's evaluation only — its enchant arm
// included — and later items still evaluate. Documented deltas: the
// CanUseAttackType disarm gate rides the callers (the overload-1
// position, Player.cpp:8066); the BASE_ATTACK
// IsUseEquipedWeapon/feral-form arm (Player.cpp:8094) is vacuous behind
// that gate — reaching it implies !UNIT_FLAG_DISARMED, so
// !IsUseEquipedWeapon(true) && !IsInFeralForm() reduces to feral &&
// !feral and never skips (Unit::CanUseAttackType, Unit.cpp:2462-2476).
func (s *session) procItemCombatSpells(ctx context.Context, target combatTarget, ev itemCombatProcEvent) {
	if s == nil || s.player == nil || target.GUID == 0 || target.GUID == s.playerGUID || ctx == nil {
		return
	}
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil {
		return
	}
	type slotEntry struct {
		slot  uint8
		entry uint32
		info  *itemCombatSpellInfo
	}
	var candidates []slotEntry
	for slot := uint8(0); slot < uint8(equipmentSlotEnd); slot++ {
		entry := s.getEquipmentItem(slot)
		if entry == 0 {
			continue
		}
		info := s.server.getItemCombatSpellInfo(ctx, entry)
		if info == nil {
			continue
		}
		candidates = append(candidates, slotEntry{slot: slot, entry: entry, info: info})
	}
	if len(candidates) == 0 {
		return
	}
	// Broken-item skip (Player.cpp:8063: !item->IsBroken()) plus the
	// per-item GUID and enchantments string: one inventory lookup for
	// the equipped candidates.
	broken := make(map[uint8]bool)
	guidBySlot := make(map[uint8]uint64)
	enchBySlot := make(map[uint8]string)
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.slot, ii.durability, ci.item, COALESCE(ii.enchantments, '')
			FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < ?`, s.playerGUID, equipmentSlotEnd)
		if err == nil {
			durBySlot := make(map[uint8]uint32)
			for rows.Next() {
				var slot, itemGUID int64
				var dur uint32
				var ench string
				if rows.Scan(&slot, &dur, &itemGUID, &ench) == nil && slot >= 0 && slot < int64(equipmentSlotEnd) {
					durBySlot[uint8(slot)] = dur
					enchBySlot[uint8(slot)] = ench
					if itemGUID != 0 {
						guidBySlot[uint8(slot)] = uint64(itemGUID)
					}
				}
			}
			rows.Close()
			for _, c := range candidates {
				if tmpl, ok := s.server.getItemStoreTemplateInfo(ctx, c.entry); ok && tmpl.MaxDurability > 0 {
					if dur, found := durBySlot[c.slot]; found && dur == 0 {
						broken[c.slot] = true
					}
				}
			}
		}
	}
	// Weapon-class slot match (Player.cpp:8068-8089): the swinging slot's
	// weapon alone procs — mainhand for BASE, offhand for OFF, ranged for RANGED.
	wantSlot := uint8(255)
	if ev.attType == protocol.BaseAttack {
		wantSlot = 15 // EQUIPMENT_SLOT_MAINHAND
	} else if ev.attType == protocol.OffAttack {
		wantSlot = 16 // EQUIPMENT_SLOT_OFFHAND
	} else if ev.attType == protocol.RangedAttack {
		wantSlot = 17 // EQUIPMENT_SLOT_RANGED
	}
	// Player.cpp:8110: the template arm runs only when the hit mask
	// intersects normal/critical/absorb; the enchant arm has its own
	// per-enchant gate below.
	canTrigger := ev.hitMask&(procHitNormal|procHitCritical|procHitAbsorb) != 0
	for _, c := range candidates {
		if broken[c.slot] {
			continue
		}
		if c.info.class == itemClassWeapon && c.slot != wantSlot {
			continue
		}
		aborted := false
		if canTrigger {
			for i := 0; i < 5; i++ {
				sp := c.info.spells[i]
				if sp.spellID == 0 || sp.trigger != itemSpellTriggerChanceOnHit {
					continue
				}
				spell, ok, err := s.server.Data.Spell(sp.spellID)
				if err != nil || !ok {
					continue
				}
				// Player.cpp:8135-8136: an extra-attack swing never procs an
				// extra-attack spell — aborts this item's overload-2 call,
				// enchant arm included; later items still evaluate.
				if s.extraAttacks > 0 && spellHasEffect(spell, spellEffectAddExtraAttacks) {
					aborted = true
					break
				}
				var chance float64
				if sp.ppm != 0 {
					// Player.cpp:8140-8143: PPM chance on the swing's weapon
					// speed. A negative rate enters the arm and yields 0
					// (GetPPMProcChance), never the ProcChance fallback.
					chance = ppmChancePercent(s, spell, float32(sp.ppm), s.weaponAttackTime(ev.attType))
				} else {
					chance = float64(spell.ProcChance)
					// Player.cpp:8144-8145: unset ProcChance (>100 in C++'s
					// float compare) falls back to the normalized weapon
					// proc chance.
					if chance > 100 {
						chance = s.weaponProcChance(ev)
					}
				}
				if !rollChancePercent(chance) {
					continue
				}
				// CastSpell(victim, spellId, item) — triggered (Player.cpp:8146):
				// the weapon rides as the cast item (CastSpellExtraArgs(Item*),
				// SpellDefines.h:165 -> Object.cpp:2900), so prepare's CheckCast
				// runs the CheckItems charge gate (Spell.cpp:6699-6703), bridged
				// in castSpellDirectWithOverrides. A missing row keeps the
				// item-less direct cast.
				s.castSpellDirectWithItem(ctx, sp.spellID, target.GUID, guidBySlot[c.slot])
			}
		}
		if aborted {
			continue
		}
		s.procItemCombatEnchantments(ctx, target, ev, guidBySlot[c.slot], c.info.delay, enchBySlot[c.slot])
	}
}

// procItemCombatEnchantments mirrors the enchant arm of
// Player::CastItemCombatSpell (Player.cpp:8149-8223) for one equipped
// item: every enchantment slot resolves through SpellItemEnchantment.dbc,
// every ITEM_ENCHANTMENT_TYPE_COMBAT_SPELL effect evaluates its
// spell_enchant_proc_data row (HitMask, white-hit attribute) and the
// chance chain EffectPointsMin/GetWeaponProcChance, overridden by the
// row's ProcsPerMinute (on the carrying item's template delay) or
// Chance, folded through SPELLMOD_CHANCE_OF_SUCCESS, with Shiv forcing
// the temporary slot to 100. Positive spells cast on the player, the
// rest on the victim; the cast carries the item, and
// ENCHANT_PROC_ATTR_LIMIT_60 scales effect base points past level 60.
// There is no per-enchant internal cooldown in this path: the old
// hardcoded Black Magic 35s ICD had no C++ counterpart (no script, no
// spell_proc arm — the enchant casts its buff directly) and is gone.
func (s *session) procItemCombatEnchantments(ctx context.Context, target combatTarget, ev itemCombatProcEvent, itemGUID uint64, itemDelay uint32, enchantments string) {
	if s.server.Data == nil || enchantments == "" {
		return
	}
	fields := strings.Fields(enchantments)
	canTrigger := ev.hitMask&(procHitNormal|procHitCritical|procHitAbsorb) != 0
	shiv := s.hasCurrentSpell(5938)
	for eSlot := 0; eSlot < maxEnchantmentSlot; eSlot++ {
		if eSlot*3 >= len(fields) {
			break
		}
		enchantID64, err := strconv.ParseUint(fields[eSlot*3], 10, 32)
		if err != nil || enchantID64 == 0 {
			continue
		}
		enchantID := uint32(enchantID64)
		pEnchant, found, err := s.server.Data.SpellItemEnchantment(enchantID)
		if err != nil || !found {
			continue
		}
		for i := 0; i < 3; i++ {
			if pEnchant.Effects[i] != itemEnchantmentTypeCombatSpell {
				continue
			}
			entry, hasEntry := s.server.getEnchantProcData(enchantID)
			if hasEntry && entry.HitMask != 0 {
				// Player.cpp:8165-8170: the row's hit mask decides.
				if entry.HitMask&ev.hitMask == 0 {
					continue
				}
			} else if !canTrigger {
				// Player.cpp:8171-8176: default normal/critical/absorb.
				continue
			}
			// Player.cpp:8179-8180: white-hit-only enchants never fire
			// from a spell hit.
			if hasEntry && entry.AttributesMask&enchantProcAttrWhiteHit != 0 && ev.spellHit {
				continue
			}
			spellID := pEnchant.EffectArg[i]
			spell, ok, err := s.server.Data.Spell(spellID)
			if err != nil || !ok {
				continue
			}
			// Player.cpp:8191-8201: the chance chain.
			var chance float64
			if pEnchant.EffectPointsMin[i] != 0 {
				chance = float64(float32(pEnchant.EffectPointsMin[i]))
			} else {
				chance = s.weaponProcChance(ev)
			}
			if hasEntry {
				if entry.ProcsPerMinute != 0 {
					chance = ppmChancePercent(s, spell, entry.ProcsPerMinute, itemDelay)
				} else if entry.Chance != 0 {
					chance = float64(entry.Chance)
				}
			}
			// Player.cpp:8204: SPELLMOD_CHANCE_OF_SUCCESS folds over the
			// resolved chance, PPM percent included.
			chance = s.applySpellModFloat(spell, spellModChanceOfSuccess, chance)
			// Player.cpp:8206-8208: Shiv forces the temporary enchant.
			if shiv && eSlot == tempEnchantmentSlot {
				chance = 100
			}
			if !rollChancePercent(chance) {
				continue
			}
			targetGUID := target.GUID
			targetLevel := uint32(target.Level)
			// SpellInfo::IsPositive (SpellInfo.cpp:1205) is the
			// CU_NEGATIVE mask alone, not an effect heuristic.
			if spell.AttributesCu&spellAttr0CuNegativeMask == 0 {
				targetGUID = s.playerGUID
				targetLevel = uint32(s.player.Level)
			}
			// Player.cpp:8212-8220: LIMIT_60 scales effect values down
			// 4% per level past 60 (CalculatePct on CalcValue(this),
			// caster-level scaling included).
			var overrides map[int]int32
			if hasEntry && entry.AttributesMask&enchantProcAttrLimit60 != 0 && targetLevel > 60 {
				effectPct := 100 - int32(targetLevel-60)*4
				if effectPct < 0 {
					effectPct = 0
				}
				overrides = make(map[int]int32)
				for j := range spell.Effects {
					if spell.Effects[j].Effect != 0 {
						overrides[j] = int32(int64(spell.Effects[j].CalcValueForLevel(spell, uint32(s.player.Level))) * int64(effectPct) / 100)
					}
				}
			}
			s.castSpellDirectWithOverrides(ctx, spellID, targetGUID, false, overrides, itemGUID, nil, 0)
		}
	}
}

// procWeaponEnchantProcsFromSpellHit mirrors the spell-driven arm of
// Player::CastItemCombatSpell (Spell.cpp:2588-2596): melee/ranged
// damage-class spell hits evaluate item combat spells and combat-spell
// enchants too, with white-hit-only enchants suppressed (Player.cpp:8180).
// Go's spell pipeline carries no per-spell attack type (C++
// Spell::m_attackType) and threads no crit/absorb state to this call, so
// the mainhand slot drives the weapon match and the hit mask reads as a
// plain normal hit — offhand-driven instant strikes (Shiv) evaluate the
// mainhand weapon's enchants instead of the offhand's. Readiness checks
// both swing timers as they stand: a spell hit is not a swing.
func (s *session) procWeaponEnchantProcsFromSpellHit(ctx context.Context, target combatTarget, targetAlive bool) {
	if s == nil || s.player == nil || !targetAlive || target.GUID == 0 || target.GUID == s.playerGUID {
		return
	}
	// Player::CastItemCombatSpell (Player.cpp:8066): the overload-1
	// CanUseAttackType gate. Go carries no per-spell attack type (see the
	// header), so the mainhand disarm check is the approximation.
	if !s.canUseAttackType(protocol.BaseAttack) {
		return
	}
	s.procItemCombatSpells(ctx, target, itemCombatProcEvent{
		attType:  protocol.BaseAttack,
		hitMask:  procHitNormal,
		spellHit: true,
	})
}

// deathbringersWillForms mirrors spell_item_deathbringers_will::
// HandleProc (spell_item.cpp:584-620): the class table picks one of
// three buffs uniformly — warrior/paladin/death knight take
// Strength/Critical/Haste, hunter Agility/Critical/AP, rogue/shaman
// Agility/Haste/AP, druid Strength/Agility/Haste; priest, mage and
// warlock take none (C++ returns early on the empty list). Class
// numbers are SharedDefines.h (1 warrior, 2 paladin, 3 hunter,
// 4 rogue, 5 priest, 6 death knight, 7 shaman, 8 mage, 9 warlock,
// 11 druid).
func deathbringersWillForms(class uint8, heroic bool) []uint32 {
	var str, agi, ap, crit, haste uint32 = ProcSpellDBWStrengthNorm, ProcSpellDBWAgilityNorm, ProcSpellDBWAPNorm, ProcSpellDBWCritNorm, ProcSpellDBWHasteNorm
	if heroic {
		str, agi, ap, crit, haste = ProcSpellDBWStrengthHero, ProcSpellDBWAgilityHero, ProcSpellDBWAPHero, ProcSpellDBWCritHero, ProcSpellDBWHasteHero
	}
	switch class {
	case 1, 2, 6:
		return []uint32{str, crit, haste}
	case 3:
		return []uint32{agi, crit, ap}
	case 4, 7:
		return []uint32{agi, haste, ap}
	case 11:
		return []uint32{str, agi, haste}
	default:
		return nil
	}
}

// procItemAndTrinketEffects evaluates and triggers equipped trinkets and rings on melee/ranged attacks.
// Respects exact TrinityCore 3.3.5 Internal Cooldowns (ICD) and proc chances.
// Reference: TrinityCore Unit::ProcDamageAndSpellFor (Unit.cpp:10950-11250).
func (s *session) procItemAndTrinketEffects(ctx context.Context, target combatTarget, attType protocol.WeaponAttackType, outcome protocol.MeleeHitOutcome) {
	if s == nil || s.player == nil || target.Health == 0 {
		return
	}

	switch outcome {
	case protocol.MeleeHitNormal, protocol.MeleeHitCrit, protocol.MeleeHitBlock, protocol.MeleeHitGlancing, protocol.MeleeHitCrushing:
		// valid hit outcome
	default:
		return
	}

	// Check Trinket 1 (slot 12), Trinket 2 (slot 13), Finger 1 (slot 10), Finger 2 (slot 11)
	slots := []uint8{equipSlotTrinket1, equipSlotTrinket2, equipSlotFinger1, equipSlotFinger2}
	for _, slot := range slots {
		itemID := s.getEquipmentItem(slot)
		if itemID == 0 {
			continue
		}

		switch itemID {
		case ItemDeathbringersWillNorm:
			// 35% chance on attack, 45s ICD. The buff is one of the
			// three class-table forms (deathbringersWillForms); a
			// class with no forms never procs.
			if forms := deathbringersWillForms(s.player.Class, false); len(forms) > 0 && !s.isProcOnCooldown(ProcSpellDBWAgilityNorm) && rand.Float64() < s.procChanceDefault(ProcSpellDBWAgilityNorm, 0.35) {
				chosen := forms[rand.Intn(len(forms))]
				s.castSpellDirect(ctx, chosen, s.playerGUID)
				s.triggerProcCooldown(ProcSpellDBWAgilityNorm, 45*time.Second)
			}

		case ItemDeathbringersWillHero:
			// 35% chance on attack, 45s ICD. The buff is one of the
			// three class-table forms (deathbringersWillForms); a
			// class with no forms never procs.
			if forms := deathbringersWillForms(s.player.Class, true); len(forms) > 0 && !s.isProcOnCooldown(ProcSpellDBWAgilityHero) && rand.Float64() < s.procChanceDefault(ProcSpellDBWAgilityHero, 0.35) {
				chosen := forms[rand.Intn(len(forms))]
				s.castSpellDirect(ctx, chosen, s.playerGUID)
				s.triggerProcCooldown(ProcSpellDBWAgilityHero, 45*time.Second)
			}

		case ItemWhisperingFangedSkullNorm:
			// 35% chance on attack, 45s ICD
			if !s.isProcOnCooldown(ProcSpellWFSNorm) && rand.Float64() < s.procChanceDefault(ProcSpellWFSNorm, 0.35) {
				s.castSpellDirect(ctx, ProcSpellWFSNorm, s.playerGUID)
				s.triggerProcCooldown(ProcSpellWFSNorm, 45*time.Second)
			}

		case ItemWhisperingFangedSkullHero:
			if !s.isProcOnCooldown(ProcSpellWFSHero) && rand.Float64() < s.procChanceDefault(ProcSpellWFSHero, 0.35) {
				s.castSpellDirect(ctx, ProcSpellWFSHero, s.playerGUID)
				s.triggerProcCooldown(ProcSpellWFSHero, 45*time.Second)
			}

		case ItemDeathsChoiceNormA, ItemDeathsChoiceNormH:
			if !s.isProcOnCooldown(ProcSpellDeathsChoiceNorm) && rand.Float64() < s.procChanceDefault(ProcSpellDeathsChoiceNorm, 0.35) {
				s.castSpellDirect(ctx, ProcSpellDeathsChoiceNorm, s.playerGUID)
				s.triggerProcCooldown(ProcSpellDeathsChoiceNorm, 45*time.Second)
			}

		case ItemDeathsChoiceHeroA, ItemDeathsChoiceHeroH:
			if !s.isProcOnCooldown(ProcSpellDeathsChoiceHero) && rand.Float64() < s.procChanceDefault(ProcSpellDeathsChoiceHero, 0.35) {
				s.castSpellDirect(ctx, ProcSpellDeathsChoiceHero, s.playerGUID)
				s.triggerProcCooldown(ProcSpellDeathsChoiceHero, 45*time.Second)
			}

		case ItemDMCGStrength:
			if !s.isProcOnCooldown(ProcSpellDMCGStrength) && rand.Float64() < s.procChanceDefault(ProcSpellDMCGStrength, 0.35) {
				s.castSpellDirect(ctx, ProcSpellDMCGStrength, s.playerGUID)
				s.triggerProcCooldown(ProcSpellDMCGStrength, 45*time.Second)
			}

		case ItemDMCGAgility:
			if !s.isProcOnCooldown(ProcSpellDMCGAgility) && rand.Float64() < s.procChanceDefault(ProcSpellDMCGAgility, 0.35) {
				s.castSpellDirect(ctx, ProcSpellDMCGAgility, s.playerGUID)
				s.triggerProcCooldown(ProcSpellDMCGAgility, 45*time.Second)
			}

		case ItemMjolnirRunestone:
			if !s.isProcOnCooldown(ProcSpellMjolnirRunestone) && rand.Float64() < s.procChanceDefault(ProcSpellMjolnirRunestone, 0.15) {
				s.castSpellDirect(ctx, ProcSpellMjolnirRunestone, s.playerGUID)
				s.triggerProcCooldown(ProcSpellMjolnirRunestone, 45*time.Second)
			}

		}
	}
}

// procSpellCastAndHitEffects evaluates caster trinkets and rings upon direct spell damage or healing.
// Reference: TrinityCore Unit::ProcDamageAndSpellFor (Unit.cpp:11300-11500).
func (s *session) procSpellCastAndHitEffects(ctx context.Context, target combatTarget, spellID uint32) {
	if s == nil || s.player == nil {
		return
	}

	slots := []uint8{equipSlotTrinket1, equipSlotTrinket2, equipSlotFinger1, equipSlotFinger2}
	for _, slot := range slots {
		itemID := s.getEquipmentItem(slot)
		if itemID == 0 {
			continue
		}

		switch itemID {
		case ItemSundialOfTheExiled:
			// 10% chance on damaging spell, 45s ICD
			if !s.isProcOnCooldown(ProcSpellSundialOfTheExiled) && rand.Float64() < s.procChanceDefault(ProcSpellSundialOfTheExiled, 0.10) {
				s.castSpellDirect(ctx, ProcSpellSundialOfTheExiled, s.playerGUID)
				s.triggerProcCooldown(ProcSpellSundialOfTheExiled, 45*time.Second)
			}

		case ItemReignOfTheDeadNorm:
			// Mote generation on spell crit (or hit), 2s ICD
			if !s.isProcOnCooldown(ProcSpellReignOfTheDeadNorm) {
				s.castSpellDirect(ctx, ProcSpellReignOfTheDeadNorm, s.playerGUID)
				s.triggerProcCooldown(ProcSpellReignOfTheDeadNorm, 2*time.Second)
			}

		case ItemReignOfTheDeadHero:
			if !s.isProcOnCooldown(ProcSpellReignOfTheDeadHero) {
				s.castSpellDirect(ctx, ProcSpellReignOfTheDeadHero, s.playerGUID)
				s.triggerProcCooldown(ProcSpellReignOfTheDeadHero, 2*time.Second)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Aura proc pipeline (Aura::GetProcEffectMask / SpellMgr::CanSpellTriggerProcOnEvent)
// ---------------------------------------------------------------------------

// Proc event type flags (SpellMgr.h:114-186). Go's Spell.ProcTypeMask is
// Spell.dbc field 34, which C++ loads as SpellInfo::ProcFlags
// (SpellInfo.cpp:822).
const (
	procFlagNone                       uint32 = 0x00000000
	procFlagKilled                     uint32 = 0x00000001
	procFlagKill                       uint32 = 0x00000002
	procFlagDoneMeleeAutoAttack        uint32 = 0x00000004
	procFlagTakenMeleeAutoAttack       uint32 = 0x00000008
	procFlagDoneSpellMeleeDmgClass     uint32 = 0x00000010
	procFlagTakenSpellMeleeDmgClass    uint32 = 0x00000020
	procFlagDoneRangedAutoAttack       uint32 = 0x00000040
	procFlagTakenRangedAutoAttack      uint32 = 0x00000080
	procFlagDoneSpellRangedDmgClass    uint32 = 0x00000100
	procFlagTakenSpellRangedDmgClass   uint32 = 0x00000200
	procFlagDoneSpellNoneDmgClassPos   uint32 = 0x00000400
	procFlagTakenSpellNoneDmgClassPos  uint32 = 0x00000800
	procFlagDoneSpellNoneDmgClassNeg   uint32 = 0x00001000
	procFlagTakenSpellNoneDmgClassNeg  uint32 = 0x00002000
	procFlagDoneSpellMagicDmgClassPos  uint32 = 0x00004000
	procFlagTakenSpellMagicDmgClassPos uint32 = 0x00008000
	procFlagDoneSpellMagicDmgClassNeg  uint32 = 0x00010000
	procFlagTakenSpellMagicDmgClassNeg uint32 = 0x00020000
	procFlagDonePeriodic               uint32 = 0x00040000
	procFlagTakenPeriodic              uint32 = 0x00080000
	procFlagTakenDamage                uint32 = 0x00100000
	procFlagDoneTrapActivation         uint32 = 0x00200000
	procFlagDoneMainhandAttack         uint32 = 0x00400000
	procFlagDoneOffhandAttack          uint32 = 0x00800000
	procFlagDeath                      uint32 = 0x01000000
)

// Proc flag masks (SpellMgr.h:188-216).
const (
	procSpellProcFlagMask = procFlagDoneSpellMeleeDmgClass | procFlagTakenSpellMeleeDmgClass |
		procFlagDoneRangedAutoAttack | procFlagTakenRangedAutoAttack |
		procFlagDoneSpellRangedDmgClass | procFlagTakenSpellRangedDmgClass |
		procFlagDoneSpellNoneDmgClassPos | procFlagTakenSpellNoneDmgClassPos |
		procFlagDoneSpellNoneDmgClassNeg | procFlagTakenSpellNoneDmgClassNeg |
		procFlagDoneSpellMagicDmgClassPos | procFlagTakenSpellMagicDmgClassPos |
		procFlagDoneSpellMagicDmgClassNeg | procFlagTakenSpellMagicDmgClassNeg |
		procFlagDonePeriodic | procFlagTakenPeriodic | procFlagDoneTrapActivation
	procDoneHitProcFlagMask = procFlagDoneMeleeAutoAttack | procFlagDoneRangedAutoAttack |
		procFlagDoneSpellMeleeDmgClass | procFlagDoneSpellRangedDmgClass |
		procFlagDoneSpellNoneDmgClassPos | procFlagDoneSpellNoneDmgClassNeg |
		procFlagDoneSpellMagicDmgClassPos | procFlagDoneSpellMagicDmgClassNeg |
		procFlagDonePeriodic | procFlagDoneTrapActivation |
		procFlagDoneMainhandAttack | procFlagDoneOffhandAttack
	procTakenHitProcFlagMask = procFlagTakenMeleeAutoAttack | procFlagTakenRangedAutoAttack |
		procFlagTakenSpellMeleeDmgClass | procFlagTakenSpellRangedDmgClass |
		procFlagTakenSpellNoneDmgClassPos | procFlagTakenSpellNoneDmgClassNeg |
		procFlagTakenSpellMagicDmgClassPos | procFlagTakenSpellMagicDmgClassNeg |
		procFlagTakenPeriodic | procFlagTakenDamage
	procReqSpellPhaseProcFlagMask = procSpellProcFlagMask & procDoneHitProcFlagMask
)

// autoAttackProcFlagMask (SpellMgr.h:156): auto-attack events are exempt
// from the triggered-cast suppression in CanSpellTriggerProcOnEvent.
const autoAttackProcFlagMask = procFlagDoneMeleeAutoAttack | procFlagTakenMeleeAutoAttack |
	procFlagDoneRangedAutoAttack | procFlagTakenRangedAutoAttack

// Triggered-cast attributes (SharedDefines.h:516/532/539). ATTR2 is Go's
// AttributesEx1 (Spell.dbc field 6); ATTR3 is Go's AttributesEx3
// (Spell.dbc field 7).
const (
	spellAttr2TriggeredCanTriggerProc  uint32 = 0x40000000
	spellAttr3TriggeredCanTriggerProc2 uint32 = 0x00000200
	spellAttr3CanProcWithTriggered     uint32 = 0x04000000 // SharedDefines.h:549 — aura may proc from triggered spells
	spellAttr3CantTriggerProc          uint32 = 0x00010000
	spellAttr3DisableProc              uint32 = 0x00080000 // SharedDefines.h:542 — no procs while this aura's proc trigger runs
	spellAttr2AutoRepeatFlag           uint32 = 0x00000020 // SharedDefines.h:491
)

// ITEM_SUBCLASS_WEAPON_WAND (ItemTemplate.h:368); itemClassWeapon = 2 lives
// in spells.go. C++ builds EquippedItemSubClassMask straight from the DBC
// field (SpellInfo.cpp:843), so the wand check is a bit test on the raw
// field value.
const itemSubclassWeaponWand = 19

// Proc spell type and phase (SpellMgr.h:224-238).
const (
	procSpellTypeNone      uint32 = 0x0000000
	procSpellTypeDamage    uint32 = 0x0000001
	procSpellTypeHeal      uint32 = 0x0000002
	procSpellTypeNoDmgHeal uint32 = 0x0000004
	procSpellTypeMaskAll   uint32 = 0x0000007
	procSpellPhaseNone     uint32 = 0x0000000
	procSpellPhaseCast     uint32 = 0x0000001
	procSpellPhaseHit      uint32 = 0x0000002
	procSpellPhaseFinish   uint32 = 0x0000004
)

// Proc hit results (SpellMgr.h:240-258).
const (
	procHitNone       uint32 = 0x0000000
	procHitNormal     uint32 = 0x0000001
	procHitCritical   uint32 = 0x0000002
	procHitMiss       uint32 = 0x0000004
	procHitFullResist uint32 = 0x0000008
	procHitDodge      uint32 = 0x0000010
	procHitParry      uint32 = 0x0000020
	procHitBlock      uint32 = 0x0000040
	procHitEvade      uint32 = 0x0000080
	procHitImmune     uint32 = 0x0000100
	procHitDeflect    uint32 = 0x0000200
	procHitAbsorb     uint32 = 0x0000400
	procHitReflect    uint32 = 0x0000800
	procHitInterrupt  uint32 = 0x0001000
	procHitFullBlock  uint32 = 0x0002000
)

// Proc attributes (SpellMgr.h:260-268).
const (
	procAttrReqExpOrHonor        uint32 = 0x0000001
	procAttrTriggeredCanProc     uint32 = 0x0000002
	procAttrReqManaCost          uint32 = 0x0000004
	procAttrReqSpellmod          uint32 = 0x0000008
	procAttrReduceProc60         uint32 = 0x0000080
	procAttrCantProcFromItemCast uint32 = 0x0000100
)

// Proc-trigger aura types (SpellAuraDefines.h:84/122/123/311/313).
const (
	spellAuraProcTriggerSpell            = 42
	spellAuraProcTriggerDamage           = 43
	spellAuraProcTriggerSpellWithValue   = 231
	spellAuraRaidProcFromCharge          = 223
	spellAuraRaidProcFromChargeWithValue = 225
)

// isAlwaysTriggeredAura mirrors the LoadSpellProc always-triggered set
// (SpellMgr.cpp:1736-1743): an aura spell carrying any of these effects
// gets PROC_ATTR_TRIGGERED_CAN_PROC on its generated entry regardless of
// its proc flags (SpellMgr.cpp:1777-1782, 1866-1867).
const (
	spellAuraModStealth           = 16  // SPELL_AURA_MOD_STEALTH (SpellAuraDefines.h:96)
	spellAuraModInvisibility      = 18  // SPELL_AURA_MOD_INVISIBILITY (SpellAuraDefines.h:98)
	spellAuraOverrideClassScripts = 112 // SPELL_AURA_OVERRIDE_CLASS_SCRIPTS (SpellAuraDefines.h:192)
)

// spellAuraAddTargetTrigger mirrors SPELL_AURA_ADD_TARGET_TRIGGER
// (SpellAuraDefines.h:189).
const spellAuraAddTargetTrigger = 109

// spellAuraAbilityConsumeNoAmmo mirrors SPELL_AURA_ABILITY_CONSUME_NO_AMMO
// (SpellAuraDefines.h:354): HandleLaunchPhase (Spell.cpp:7705) skips
// TakeAmmo for spells it affects.
const spellAuraAbilityConsumeNoAmmo = 274

// spellVampiricAura is the dreadlord bot aura (botcommon.h:652) whose proc
// trigger spell is triggerReplenishLifeSpell: HandleProcTriggerSpellAuraProc
// carries a fork special case (SpellAuraEffects.cpp:5670-5705) that fires
// the heal with the proc damage as base points instead of the normal
// triggered-by-aura cast.
const spellVampiricAura = 20810

// isProcTriggerAuraType mirrors the LoadSpellProc trigger-aura subset whose
// C++ HandleProc arm fires a spell, damage, or a charge-jump
// (SpellMgr.cpp:1686-1729, SpellAuraEffects.cpp:1010-1043): dummy,
// proc-trigger-spell, proc-trigger-damage, proc-trigger-spell-with-value,
// and the raid-proc-from-charge pair, plus ADD_FLAT_MODIFIER
// (SpellMgr.cpp:1716 lists it in isTriggerAura): its only C++ arm is the
// script hook — the Cobra Strikes stack drop (spell_hunter.cpp:361-364) —
// and the default leg no-ops on the TriggerSpell == 0 gate below, so the
// type enters the loop for its hook alone. OVERRIDE_CLASS_SCRIPTS
// (SpellMgr.cpp:1708) enters the same way, for the Improved Mana Gems
// arm (spell_mage.cpp:515-526) — its default leg likewise no-ops on
// TriggerSpell == 0. MOD_SPELL_CRIT_CHANCE (SpellMgr.cpp:1718) enters
// the same way, for the Focus Magic arm (spell_mage.cpp:743-747); its
// CheckEffectProc gate (SpellAuraEffects.cpp:1023-1026, skip spells that
// can't crit) already lives in checkEffectProcGates. MOD_MELEE_HASTE
// (SpellMgr.cpp:1709) enters the same way, for Blade Flurry
// (spell_rogue.cpp:94-98, OnEffectProc EFFECT_0 MOD_MELEE_HASTE): its
// C++ HandleProc arm is the default no-op (SpellAuraEffects.cpp:
// 1010-1043), so only the script hook fires. The remaining
// isTriggerAura types (reflect, stealth-break) have no Go HandleProc
// arm yet.
func isProcTriggerAuraType(auraType uint32) bool {
	switch auraType {
	case spellAuraDummy, spellAuraProcTriggerSpell, spellAuraProcTriggerDamage, spellAuraProcTriggerSpellWithValue,
		spellAuraRaidProcFromCharge, spellAuraRaidProcFromChargeWithValue, spellAuraAddFlatModifier, spellAuraAddPctModifier, spellAuraOverrideClassScripts,
		spellAuraModSpellCritChance, spellAuraModMeleeHaste,
		10, 11, 13, 14, 16, 18, 22, 40, 51, 52, 54, 65, 72, 73, 79, 87, 99, 111, 139, 166, 184, 221, 262: // charge-dropping auras without a HandleProc arm (SpellMgr.cpp:1689-1723)
		return true
	}
	return false
}

// procAuraSpellTypeMask mirrors the spellTypeMask table (SpellMgr.cpp:1737-1743).
func procAuraSpellTypeMask(auraType uint32) uint32 {
	switch auraType {
	case spellAuraModStealth:
		return procSpellTypeDamage | procSpellTypeNoDmgHeal
	case spellAuraModInvisibility:
		return procSpellTypeDamage
	}
	return procSpellTypeMaskAll
}

// procAuraCastsTrigger reports the aura types whose HandleProc arm casts the effect's trigger spell (SpellAuraEffects.cpp:1030-1036).
func procAuraCastsTrigger(auraType uint32) bool {
	return auraType == spellAuraDummy || auraType == spellAuraProcTriggerSpell || auraType == spellAuraProcTriggerSpellWithValue
}

// scriptProcCast describes one AuraScript proc arm the generic trigger-spell
// loop cannot express: a SPELL_AURA_DUMMY proc effect with no DBC trigger
// spell, whose C++ OnEffectProc handler casts a fixed spell with a
// damage-derived base point. The generic loop reaches such effects (dummy is
// a proc-trigger aura type) but skips them at the TriggerSpell == 0 gate,
// so without this dispatch the script arm never fires even when the aura
// procs, rolls, and spends its charge.
type scriptProcCast struct {
	spellID    uint32
	casterGUID uint64
	targetGUID uint64
	bp0        uint32
	bp0Set     bool
	bp1        uint32
	bp1Set     bool
}

// procTargetVitals resolves a proc target's (GetProcTarget, Unit.h:474)
// vitals for the judgement proc arms below: max health, base mana
// (Unit::GetCreateMana), and power type. ProcEventInfo builds the
// proc target as the other unit on both sides (Unit.cpp:10388, 10412),
// which is exactly the triggerTargetGUID both proc loops pass, so the
// caller passes that GUID. Players read the live state (BaseMana is
// the player_classlevelstats base); creatures have no CreateMana in
// Go, so MaxMana stands in for it (judgement procs on mana creatures
// are the only consumers). A zero GUID or an unresolvable unit reads
// not-ok, and the caller skips the leg like a failed C++ gate.
func (s *Server) procTargetVitals(mapID, instanceID uint32, guid uint64) (maxHealth, baseMana uint32, powerType uint8, ok bool) {
	if s == nil || guid == 0 {
		return 0, 0, 0, false
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return sess.player.MaxHealth, energizeCreateMana(sess), playerPowerType(sess.player), true
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		return m.MaxHealth, m.MaxMana, uint8(m.PowerType), true
	}
	return 0, 0, 0, false
}

// procTargetFullHealth reports whether a proc target sits at full health
// (Unit::GetHealth() >= GetMaxHealth(), Unit.h:872): the overheal gate of
// spell_pri_t5_heal_2p_bonus::CheckProc (spell_priest.cpp:1504-1513), read
// post-heal on the done side (the heal is applied before the proc loop
// runs, spells.go). Players read the live state; creatures the motion
// health. A zero GUID, an unresolvable unit, or a zero max health reads
// not-full, and the caller skips the leg like a failed C++ gate.
func (s *Server) procTargetFullHealth(mapID, instanceID uint32, guid uint64) bool {
	if s == nil || guid == 0 {
		return false
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return sess.player.MaxHealth > 0 && sess.player.Health >= sess.player.MaxHealth
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		return m.MaxHealth > 0 && m.Health >= m.MaxHealth
	}
	return false
}

// procTargetClass resolves a proc target's class (Unit::GetClass,
// Unit.h:850: the UNIT_FIELD_BYTES_0 class byte): the player's class
// for player targets, the template unit_class (Creature.cpp:494) for
// creatures. A zero GUID or an unresolvable unit reads not-ok, and the
// caller skips the leg like the C++ default case.
func (s *Server) procTargetClass(mapID, instanceID uint32, guid uint64) (uint8, bool) {
	if s == nil || guid == 0 {
		return 0, false
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return sess.player.Class, true
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		return uint8(m.UnitClass), true
	}
	return 0, false
}

// extendTargetFlameShockDuration mirrors the duration leg of
// spell_sha_t10_elemental_4p_bonus::HandleProc
// (spell_shaman.cpp:2275-2295): the caster's Flame Shock periodic-damage
// aura on the target (GetAuraEffect SPELL_AURA_PERIODIC_DAMAGE,
// SPELLFAMILY_SHAMAN 0x10000000, caster GUID) gains extraMs on its
// remaining duration, and its max duration grows past the old max, just
// like Aura::SetDuration/SetMaxDuration. Player targets push the client
// update (SpellAuras.cpp:902); creature targets ride the server-side
// records. Reports whether a matching aura was found.
func (s *Server) extendTargetFlameShockDuration(mapID, instanceID uint32, targetGUID, casterGUID uint64, extraMs uint32) bool {
	if s == nil || s.Data == nil || targetGUID == 0 || casterGUID == 0 {
		return false
	}
	remainingOf := func(remainingMs uint32, updatedAt time.Time) uint32 {
		remaining := int64(remainingMs)
		if !updatedAt.IsZero() {
			if elapsed := time.Since(updatedAt).Milliseconds(); elapsed > 0 {
				if uint64(elapsed) < uint64(remaining) {
					remaining -= elapsed
				} else {
					remaining = 0
				}
			}
		}
		if remaining < 0 {
			remaining = 0
		}
		return uint32(remaining)
	}
	extend := func(aura *activeAura) bool {
		if aura == nil || aura.Stopped || aura.CasterGUID != casterGUID {
			return false
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			return false
		}
		if auraSpell.SpellFamilyName != spellFamilyShaman || auraSpell.SpellFamilyFlags[0]&0x10000000 == 0 {
			return false
		}
		matched := false
		for index, eff := range auraSpell.Effects {
			if index >= len(aura.Amounts) || index >= 8 || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if !spellEffectIsAuraEffect(eff) || eff.Aura != spellAuraPeriodicDamage {
				continue
			}
			matched = true
			break
		}
		if !matched {
			return false
		}
		newRemaining := remainingOf(aura.RemainingMs, aura.DurationUpdatedAt) + extraMs
		if newRemaining > aura.DurationMs {
			aura.DurationMs = newRemaining
		}
		aura.RemainingMs = newRemaining
		aura.DurationUpdatedAt = time.Now()
		return true
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		for _, aura := range ts.loadedAuras() {
			if extend(aura) {
				ts.sendAuraUpdate(aura.Slot, aura.SpellID, false, aura.Positive, aura.DurationMs, aura.RemainingMs)
				return true
			}
		}
		return false
	}
	if tm := s.findCreatureMotion(mapID, instanceID, targetGUID); tm != nil {
		key := creatureAuraKeyForMotion(tm)
		s.auraMu.Lock()
		defer s.auraMu.Unlock()
		for _, aura := range s.activeCreatureAuras[key] {
			if extend(aura) {
				return true
			}
		}
	}
	return false
}

// procActionTargetGUID mirrors ProcEventInfo::GetActionTarget
// (Unit.h:473): the actor-side event's action target is the other unit
// (Unit.cpp:10388: actor=this, actionTarget=other, procTarget=other),
// the target-side event's action target is the aura holder itself
// (Unit.cpp:10412: actor=attacker, actionTarget=holder, procTarget=
// attacker). The side is the event actor: actorGUID == holderGUID is the
// actor-side event; anything else is the target-side event. The loops
// pass triggerTargetGUID as the other unit on both sides, so it is the
// action target exactly on the actor side.
func procActionTargetGUID(actorGUID, holderGUID, triggerTargetGUID uint64) uint64 {
	if actorGUID != 0 && actorGUID == holderGUID {
		return triggerTargetGUID
	}
	return holderGUID
}

// scriptAuraProcCast resolves the script arm for a dummy proc effect.
// C++ owners: spell_deathwhisper_vampiric_might::HandleProc
// (boss_lady_deathwhisper.cpp:1019-1032),
// spell_gen_vampiric_touch::HandleProc (spell_generic.cpp:3479-3495),
// spell_uk_second_wind::HandleProc (utgarde_keep.cpp:198-240), and
// spell_dk_mark_of_blood::HandleProc (spell_dk.cpp:1716-1720).
// A zero-damage event fires nothing for the first two (the C++ early
// return); the effect index gates to the registered effect (70674
// EFFECT_1, 52723/60501 EFFECT_0, 42770 EFFECT_0) so sibling dummy
// effects of the same aura never double-fire. Second Wind carries no
// damage gate in C++ (its CheckProc reads only the triggering spell's
// mechanic mask), so its case bypasses the damage gate; its trigger
// spell rides DBC base points (the C++ aurEff overload marks the cast
// aura-triggered only), so bp0Set stays false and no base-point
// override is applied. Second Wind and Vampiric Touch cast from the
// proc ACTOR (eventInfo.GetActor / the damage dealer); Second Wind's
// target is the ACTION TARGET, which the caller passes as
// triggerTargetGUID — on a taken event that is the holder, on a done
// event (a root/stun the holder cast, e.g. Charge) it is the enemy, and
// the C++ cast lands on the enemy (utgarde_keep.cpp:225-227).
// bp1/bp1Set are the EFFECT_1 twin of bp0 (spell_pal_glyph_of_divinity,
// 54939: BP1 = twice the triggering spell's EFFECT_1 CalcValue); the
// fire arm folds either override into the cast's base-point map.
func scriptAuraProcCast(auraSpellID uint32, effIndex int, effAura uint32, damage uint32, effAmount uint32, actorGUID, holderGUID, triggerTargetGUID uint64, triggerSpell *wotlk.Spell) (scriptProcCast, bool) {
	if effAura != spellAuraDummy {
		return scriptProcCast{}, false
	}
	switch auraSpellID {
	case 70674: // Vampiric Might, EFFECT_1: holder casts 70677 on self, BP0 = pct of damage.
		if damage == 0 || effIndex != 1 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 70677, casterGUID: holderGUID, targetGUID: holderGUID, bp0: uint32(uint64(damage) * uint64(effAmount) / 100), bp0Set: true}, true
	case 52723, 60501: // Vampiric Touch, EFFECT_0: proc actor casts 52724 on self, BP0 = damage / 2.
		if damage == 0 || effIndex != 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 52724, casterGUID: actorGUID, targetGUID: actorGUID, bp0: damage / 2, bp0Set: true}, true
	case 42770: // Second Wind, EFFECT_0: action target casts 42771 on self when the triggering spell roots or stuns.
		if effIndex != 0 || triggerSpell == nil {
			return scriptProcCast{}, false
		}
		var mechanicMask uint32
		for _, eff := range triggerSpell.Effects {
			if eff.Mechanic < 32 {
				mechanicMask |= uint32(1) << eff.Mechanic
			}
		}
		if mechanicMask&((uint32(1)<<7)|(uint32(1)<<12)) == 0 { // MECHANIC_ROOT, MECHANIC_STUN (SharedDefines.h:1364,1369)
			return scriptProcCast{}, false
		}
		actionTarget := procActionTargetGUID(actorGUID, holderGUID, triggerTargetGUID)
		if actionTarget == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 42771, casterGUID: actionTarget, targetGUID: actionTarget}, true
	case 49005: // Mark of Blood, EFFECT_0: the marked enemy (proc actor) casts 61607 on the damage victim; no damage gate in C++.
		if effIndex != 0 || actorGUID == 0 || triggerTargetGUID == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 61607, casterGUID: actorGUID, targetGUID: triggerTargetGUID}, true
	case 58642: // Glyph of Scourge Strike, EFFECT_0: the proc actor casts 69961 on the proc target; PreventDefaultAction.
		if effIndex != 0 || actorGUID == 0 || triggerTargetGUID == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 69961, casterGUID: actorGUID, targetGUID: triggerTargetGUID}, true
	case 56800: // Glyph of Backstab, EFFECT_0: the proc actor casts 63975 on the proc target with the aura effect (triggered); PreventDefaultAction.
		if effIndex != 0 || actorGUID == 0 || triggerTargetGUID == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 63975, casterGUID: actorGUID, targetGUID: triggerTargetGUID}, true
	case 56218: // Glyph of Corruption, EFFECT_0: the proc actor casts 17941 Shadow Trance on self; PreventDefaultAction (spell_warlock.cpp:670-692). DORMANT until Spell.dbc ships the 56218 proc entry.
		if effIndex != 0 || actorGUID == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 17941, casterGUID: actorGUID, targetGUID: actorGUID}, true
	case 63320: // Glyph of Life Tap, EFFECT_0: the proc actor casts 63321 on self; PreventDefaultAction (spell_warlock.cpp:704-728). DORMANT until Spell.dbc ships the 63320 proc entry.
		if effIndex != 0 || actorGUID == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 63321, casterGUID: actorGUID, targetGUID: actorGUID}, true
	case 63310: // Glyph of Shadowflame, EFFECT_0: the aura holder casts 63311 on the proc target; PreventDefaultAction (spell_warlock.cpp:738-760). DORMANT until Spell.dbc ships the 63310 proc entry.
		if effIndex != 0 || holderGUID == 0 || triggerTargetGUID == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 63311, casterGUID: holderGUID, targetGUID: triggerTargetGUID}, true
	case 58375: // Glyph of Blocking, EFFECT_0: the proc actor casts 58374 on self; PreventDefaultAction (spell_warrior.cpp:502-507). The actor is the ATTACKER on this taken/block event (Unit.cpp:10412: actor=attacker, actionTarget=holder), so the literal C++ lands the 58374 buff on the attacker, not the blocking warrior — preserved as written. DORMANT until Spell.dbc ships the 58375 proc entry.
		if effIndex != 0 || actorGUID == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 58374, casterGUID: actorGUID, targetGUID: actorGUID}, true
	case 20230: // Retaliation, EFFECT_0: the holder casts 20240 on the proc target; PreventDefaultAction (spell_warrior.cpp:828-832). The aurEff overload marks the cast triggered, which the triggered funnel carries. The isInFront/not-stunned CheckProc rides the gate block below in both proc loops. DORMANT until Spell.dbc ships the 20230 proc entry.
		if effIndex != 0 || holderGUID == 0 || triggerTargetGUID == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 20240, casterGUID: holderGUID, targetGUID: triggerTargetGUID}, true
	case 61257: // Runic Power Back on Snare/Root (PvP 4P), EFFECT_0: the action target casts 61258 on itself when the triggering spell roots or snares.
		if effIndex != 0 || triggerSpell == nil {
			return scriptProcCast{}, false
		}
		var mechanicMask uint32
		for _, eff := range triggerSpell.Effects {
			if eff.Mechanic < 32 {
				mechanicMask |= uint32(1) << eff.Mechanic
			}
		}
		if mechanicMask&((uint32(1)<<7)|(uint32(1)<<11)) == 0 { // MECHANIC_ROOT, MECHANIC_SNARE (SharedDefines.h:1364,1368)
			return scriptProcCast{}, false
		}
		actionTarget := procActionTargetGUID(actorGUID, holderGUID, triggerTargetGUID)
		if actionTarget == 0 {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: 61258, casterGUID: actionTarget, targetGUID: actionTarget}, true
	case 40470: // Paladin Tier 6 Trinket, EFFECT_0: Holy Light / Flash of Light (family flags[0] & 0xC0000000) rolls 15% for Enduring Light (40471); Judgements (flags[0] & 0x00800000) roll 50% for Enduring Judgement (40472); anything else returns. The proc actor casts the winner on the proc target with the aura effect (roll_chance_i, spell_paladin.cpp:1466-1493). DORMANT until Spell.dbc ships the 40470 proc entry.
		if effIndex != 0 || triggerSpell == nil || actorGUID == 0 || triggerTargetGUID == 0 {
			return scriptProcCast{}, false
		}
		if len(triggerSpell.SpellFamilyFlags) < 1 {
			return scriptProcCast{}, false
		}
		var spellID uint32
		chance := 0
		if triggerSpell.SpellFamilyFlags[0]&0xC0000000 != 0 {
			spellID = 40471
			chance = 15
		} else if triggerSpell.SpellFamilyFlags[0]&0x00800000 != 0 {
			spellID = 40472
			chance = 50
		} else {
			return scriptProcCast{}, false
		}
		if rand.Intn(100) >= chance {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: spellID, casterGUID: actorGUID, targetGUID: triggerTargetGUID}, true
	case 40463: // Shaman Tier 6 Trinket, EFFECT_0: Lesser Healing Wave (family flags[0] & 0x80) rolls 10% for Energy Surge (40465); Lightning Bolt (flags[0] & 0x01) rolls 15% for Energy Surge; Stormstrike (flags[1] & 0x10) rolls 50% for Power Surge (40466); anything else returns. The proc actor casts the winner on itself with the aura effect (roll_chance_i, spell_shaman.cpp:1380-1414). DORMANT until Spell.dbc ships the 40463 proc entry.
		if effIndex != 0 || triggerSpell == nil || actorGUID == 0 {
			return scriptProcCast{}, false
		}
		if len(triggerSpell.SpellFamilyFlags) < 1 {
			return scriptProcCast{}, false
		}
		var spellID uint32
		chance := 0
		if triggerSpell.SpellFamilyFlags[0]&0x00000080 != 0 {
			spellID = 40465
			chance = 10
		} else if triggerSpell.SpellFamilyFlags[0]&0x00000001 != 0 {
			spellID = 40465
			chance = 15
		} else if len(triggerSpell.SpellFamilyFlags) >= 2 && triggerSpell.SpellFamilyFlags[1]&0x00000010 != 0 {
			spellID = 40466
			chance = 50
		} else {
			return scriptProcCast{}, false
		}
		if rand.Intn(100) >= chance {
			return scriptProcCast{}, false
		}
		return scriptProcCast{spellID: spellID, casterGUID: actorGUID, targetGUID: actorGUID}, true
	}
	return scriptProcCast{}, false
}

// scriptProcEffAmount reads an aura effect's amount the way the
// proc-trigger-with-value arm does: the per-effect amount when tracked,
// else the aura amount.
func scriptProcEffAmount(aura *activeAura, effIndex int) uint32 {
	if aura == nil {
		return 0
	}
	if effIndex >= 0 && effIndex < len(aura.Amounts) && aura.Amounts[effIndex] > 0 {
		return uint32(aura.Amounts[effIndex])
	}
	return aura.Amount
}

// fireScriptProcCast casts a script-proc arm's spell from its C++ caster: a
// player caster casts through its session, a creature caster through the
// creature cast path on the holder's map/instance. An unresolvable caster
// (zero GUID, offline player, unloaded creature) fizzles silently.
func (s *Server) fireScriptProcCast(ctx context.Context, holderMap uint32, holderInstance uint32, cast scriptProcCast) {
	if s == nil || cast.spellID == 0 || cast.casterGUID == 0 {
		return
	}
	if sess := s.findSessionByGUID(cast.casterGUID); sess != nil {
		if cast.bp0Set || cast.bp1Set {
			overrides := make(map[int]int32)
			if cast.bp0Set {
				overrides[0] = int32(cast.bp0)
			}
			if cast.bp1Set {
				overrides[1] = int32(cast.bp1)
			}
			sess.castSpellDirectWithOverrides(ctx, cast.spellID, cast.targetGUID, false, overrides, 0, nil, 0)
		} else {
			sess.castSpellDirectWithOverrides(ctx, cast.spellID, cast.targetGUID, false, nil, 0, nil, 0)
		}
		return
	}
	if motion := s.findCreatureMotion(holderMap, holderInstance, cast.casterGUID); motion != nil {
		var overrides map[int]int32
		if cast.bp0Set || cast.bp1Set {
			overrides = make(map[int]int32)
			if cast.bp0Set {
				overrides[0] = int32(cast.bp0)
			}
			if cast.bp1Set {
				overrides[1] = int32(cast.bp1)
			}
		}
		s.castCreatureSpellInternalWithBasePoints(ctx, motion, cast.spellID, cast.targetGUID, true, overrides, nil, false, 0, 0)
	}
}

// spellProcEntry mirrors SpellProcEntry (SpellMgr.h:249-264). Entries
// come from the spell_proc DB table when a row exists
// (SpellMgr::LoadSpellProcs, SpellMgr.cpp:1516-1680), else from the
// generated-default branch (SpellMgr.cpp:1755-1869) for aura spells
// carrying DBC ProcFlags (Spell.dbc field 34) plus a proc-trigger aura
// effect, exactly as C++ does when the table holds no row for it.
type spellProcEntry struct {
	SchoolMask         uint32
	SpellFamilyName    uint32
	SpellFamilyMask    [3]uint32
	ProcFlags          uint32
	SpellTypeMask      uint32
	SpellPhaseMask     uint32
	HitMask            uint32
	AttributesMask     uint32
	DisableEffectsMask uint32
	// ProcsPerMinute is SpellProcEntry::ProcsPerMinute (SpellMgr.h:260):
	// nonzero replaces Chance with the PPM percent on damage events
	// (Aura::CalcProcChance, SpellAuras.cpp:2177-2182). Generated
	// entries never carry it.
	ProcsPerMinute float32
	// Chance is SpellProcEntry::Chance (SpellMgr.h:261), a float percent;
	// the DB row wins, else the DBC ProcChance.
	Chance float32
	// CooldownMs is SpellProcEntry::Cooldown (SpellMgr.h:262), loaded from
	// spell_proc field 14 (SpellMgr.cpp:1578); the generated-default
	// branch zeroes it (SpellMgr.cpp:1871).
	CooldownMs uint32
	Charges    uint32
	// FromSpellProcTable marks an entry built from a spell_proc DB row
	// (or the spellProcTableRows twin) rather than generated from DBC:
	// every effect of the aura is proc-eligible subject to
	// DisableEffectsMask (GetProcEffectMask, SpellAuras.cpp:2104-2112),
	// even when none is a trigger aura.
	FromSpellProcTable bool
	// allRanks marks a raw DB row keyed by a negative SpellId
	// (SpellMgr.cpp:1547-1553): it applies to every rank of the chain.
	// Only set on loader-cache rows, never on resolved entries.
	allRanks bool
}

// getSpellProcRow returns the raw spell_proc DB row for an aura spell,
// mirroring the mSpellProcMap lookup after LoadSpellProcs
// (SpellMgr.cpp:1516-1680): an exact row wins; otherwise an all-ranks
// row on the chain's first rank applies. A missing table or query error
// degrades to an empty map, matching C++'s load-empty behavior. The
// row's DBC defaults and negative-value clamps apply at resolution in
// serverSpellProcEntryFor, per rank, like the C++ load loop.
func (s *Server) getSpellProcRow(spellID uint32) (spellProcEntry, bool) {
	if s == nil {
		return spellProcEntry{}, false
	}
	s.spellProcMu.RLock()
	loaded := s.spellProcLoaded
	s.spellProcMu.RUnlock()
	if !loaded {
		s.spellProcMu.Lock()
		if !s.spellProcLoaded {
			s.spellProcRows = make(map[uint32]spellProcEntry)
			s.spellProcLoaded = true
			if s.WorldStore != nil && s.WorldStore.DB != nil {
				rows, err := s.WorldStore.DB.Query(`SELECT SpellId, SchoolMask, SpellFamilyName, SpellFamilyMask0, SpellFamilyMask1, SpellFamilyMask2, ProcFlags, SpellTypeMask, SpellPhaseMask, HitMask, AttributesMask, DisableEffectsMask, ProcsPerMinute, Chance, Cooldown, Charges FROM spell_proc`)
				if err == nil {
					defer rows.Close()
					for rows.Next() {
						var id, schoolMask int32
						var e spellProcEntry
						if err := rows.Scan(&id, &schoolMask, &e.SpellFamilyName,
							&e.SpellFamilyMask[0], &e.SpellFamilyMask[1], &e.SpellFamilyMask[2],
							&e.ProcFlags, &e.SpellTypeMask, &e.SpellPhaseMask, &e.HitMask,
							&e.AttributesMask, &e.DisableEffectsMask, &e.ProcsPerMinute,
							&e.Chance, &e.CooldownMs, &e.Charges); err == nil && id != 0 {
							// C++ field widths (SpellMgr.cpp:1568-1580):
							// SchoolMask GetInt8, SpellFamilyName
							// GetUInt16, Charges GetUInt8.
							e.SchoolMask = uint32(int32(int8(schoolMask)))
							e.SpellFamilyName &= 0xFFFF
							e.Charges &= 0xFF
							if id < 0 {
								e.allRanks = true
								id = -id
							}
							e.FromSpellProcTable = true
							// First row wins per spell (SpellMgr.cpp:1584:
							// an existing entry aborts the row).
							if _, exists := s.spellProcRows[uint32(id)]; !exists {
								s.spellProcRows[uint32(id)] = e
							}
						}
					}
				}
			}
		}
		s.spellProcMu.Unlock()
	}
	s.spellProcMu.RLock()
	row, ok := s.spellProcRows[spellID]
	s.spellProcMu.RUnlock()
	// An all-ranks row keyed off the chain's first rank is skipped at
	// load (SpellMgr.cpp:1560-1564), so it never resolves exactly.
	if ok && (!row.allRanks || s.getFirstSpellInChain(spellID) == spellID) {
		return row, true
	}
	if first := s.getFirstSpellInChain(spellID); first != 0 && first != spellID {
		s.spellProcMu.RLock()
		row, ok = s.spellProcRows[first]
		s.spellProcMu.RUnlock()
		if ok && row.allRanks {
			return row, true
		}
	}
	return spellProcEntry{}, false
}

// spellProcTableRows is the Go twin of the spell_proc DB rows C++
// loads for spells whose proc behavior the DBC cannot generate
// (SpellMgr::LoadSpellProc, SpellMgr.cpp:1578-1615): the row supplies
// ProcFlags; Chance/Charges fall back to the DBC spell
// (SpellMgr.cpp:1596-1597). Lightwell Renew's ranks need it: their
// only aura effect is PERIODIC_HEAL, not a trigger aura
// (SpellMgr.cpp:1686 isTriggerAura), so no generated entry exists
// and the spell_pri_lightwell_renew script (spell_priest.cpp:788-846)
// could never proc. The row's flags are PROC_FLAG_TAKEN_DAMAGE
// (SpellMgr.h:147) — the script procs on any damage taken
// (HandleProc reads the DamageInfo with no filter) and every
// taken-damage event carries the flag (Unit.cpp:1430,
// Spell.cpp:2545). The ranks are single-effect spells, so the ev6
// hook fires once per proc.
var spellProcTableRows = map[uint32]uint32{
	7001:  procFlagTakenDamage, // lightwell renew R1
	27873: procFlagTakenDamage, // R2
	27874: procFlagTakenDamage, // R3
	28276: procFlagTakenDamage, // R4
	48084: procFlagTakenDamage, // R5
	48085: procFlagTakenDamage, // R6
}

// serverSpellProcEntryFor builds the spell_proc entry for an aura
// spell: the spell_proc DB row when one exists (getSpellProcRow), else
// the spellProcTableRows twin, else the generated entry. Returns the
// entry and the DBC spell; ok is false when the spell has no DB row, no
// DBC ProcFlags, or no proc-trigger aura effect
// (SpellMgr::LoadSpellProcs, SpellMgr.cpp:1516-1869). The session twin
// delegates here: the logic needs only the DBC spell store and the
// spell_proc cache, so the creature proc path (boss_ai.go) reuses it
// exactly. The DBC lookup gates every arm — with no Spell.dbc a DB row
// stays dormant like every generated entry.
func (s *Server) serverSpellProcEntryFor(auraSpellID uint32) (entry spellProcEntry, auraSpell wotlk.Spell, ok bool) {
	if s == nil || s.Data == nil {
		return entry, auraSpell, false
	}
	spell, found, err := s.Data.Spell(auraSpellID)
	if err != nil || !found {
		return entry, auraSpell, false
	}
	if row, ok := s.getSpellProcRow(auraSpellID); ok {
		// SpellMgr.cpp:1593-1597: DBC defaults fill the row's zero
		// fields, per rank; the Chance default applies only when both
		// Chance and ProcsPerMinute are zero, before the negative
		// clamps below (SpellMgr.cpp:1606-1615), so a negative PPM
		// leaves Chance at 0 rather than resurrecting the DBC chance.
		entry = row
		entry.allRanks = false
		if entry.ProcFlags == 0 {
			entry.ProcFlags = spell.ProcTypeMask
		}
		if entry.Charges == 0 {
			entry.Charges = spell.ProcCharges
		}
		if entry.Chance == 0 && entry.ProcsPerMinute == 0 {
			entry.Chance = float32(spell.ProcChance)
		}
		if entry.Chance < 0 {
			entry.Chance = 0
		}
		if entry.ProcsPerMinute < 0 {
			entry.ProcsPerMinute = 0
		}
		return entry, spell, true
	}
	if flags, ok := spellProcTableRows[auraSpellID]; ok {
		entry.ProcFlags = flags
		entry.SpellTypeMask = procSpellTypeMaskAll
		entry.SpellPhaseMask = procSpellPhaseHit
		entry.Chance = float32(spell.ProcChance)
		entry.Charges = spell.ProcCharges
		entry.FromSpellProcTable = true
		return entry, spell, true
	}
	if spell.ProcTypeMask == 0 {
		return entry, auraSpell, false
	}
	hasTrigger := false
	hasTriggerSpellOrDamage := false
	alwaysTriggered := false
	hitMaskDone := false
	var hitMask uint32
	for i := range spell.Effects {
		eff := &spell.Effects[i]
		if eff.Effect == 0 {
			continue
		}
		// SpellMgr.cpp:1777-1782 — the always-triggered arm runs over every
		// effect, not just trigger auras: any always-triggered effect sets
		// the entry's TRIGGERED_CAN_PROC attribute below.
		switch eff.Aura {
		case spellAuraOverrideClassScripts, spellAuraModStealth, spellAuraModConfuse,
			spellAuraModFear, spellAuraModRoot, spellAuraModStun, spellAuraTransform,
			spellAuraModInvisibility:
			alwaysTriggered = true
		}
		// SpellMgr.cpp:1834-1863 — the HitMask scan runs over aura effects
		// in order and stops at the first matching effect (the loop break
		// after the switch), even when a MOD_HIT_CHANCE effect does not
		// qualify (CalcValue > -100 leaves HitMask NONE but still stops
		// the scan). Reflect, crit-percent, block-percent, and the
		// qualifying hit-chance arms all terminate the scan alike.
		if !hitMaskDone && eff.Aura != 0 {
			switch eff.Aura {
			case spellAuraReflectSpells, spellAuraReflectSpellsSchool:
				hitMask = procHitReflect
				hitMaskDone = true
			case spellAuraModWeaponCritPercent:
				hitMask = procHitCritical
				hitMaskDone = true
			case spellAuraModBlockPercent:
				hitMask = procHitBlock
				hitMaskDone = true
			case spellAuraModHitChance:
				if eff.CalcValue() <= -100 {
					hitMask = procHitMiss
				}
				hitMaskDone = true
			}
		}
		triggerAura := isProcTriggerAuraType(eff.Aura)
		// SpellMgr.cpp:1697/1704 — reflect auras (28/74) sit in isTriggerAura
		// even though Go has no HandleProc arm for them (documented at
		// isProcTriggerAuraType); they still qualify the spell for a
		// generated entry.
		if eff.Aura == spellAuraReflectSpells || eff.Aura == spellAuraReflectSpellsSchool {
			triggerAura = true
		}
		if !triggerAura {
			continue
		}
		hasTrigger = true
		entry.SpellTypeMask |= procAuraSpellTypeMask(eff.Aura)
		if eff.Aura == spellAuraProcTriggerSpell || eff.Aura == spellAuraProcTriggerDamage {
			hasTriggerSpellOrDamage = true
		}
		for k := 0; k < 3; k++ {
			entry.SpellFamilyMask[k] |= eff.SpellClassMask[k]
		}
	}
	if !hasTrigger {
		return entry, auraSpell, false
	}
	entry.ProcFlags = spell.ProcTypeMask
	if entry.SpellFamilyMask != [3]uint32{} {
		entry.SpellFamilyName = spell.SpellFamilyName
	}
	entry.SpellPhaseMask = procSpellPhaseHit
	entry.Chance = float32(spell.ProcChance)
	entry.Charges = spell.ProcCharges
	// The HitMask scan above already holds the first matching effect's
	// mask (NONE when a MOD_HIT_CHANCE effect did not qualify); a zero
	// HitMask keeps the CanSpellTriggerProcOnEvent default gate.
	entry.HitMask = hitMask
	// SpellMgr.cpp:1866-1867 — the always-triggered arm sets
	// TRIGGERED_CAN_PROC on the entry regardless of proc flags.
	if alwaysTriggered {
		entry.AttributesMask |= procAttrTriggeredCanProc
	}
	if spell.ProcTypeMask&procFlagKill != 0 {
		entry.AttributesMask |= procAttrReqExpOrHonor
	}
	// LoadSpellProc's taken-flag fallback (SpellMgr.cpp:1783-1797): proc
	// trigger auras on taken-flagged spells proc from triggered hits anyway.
	// C++ applies this only to SPELL_AURA_PROC_TRIGGER_SPELL (42) and
	// SPELL_AURA_PROC_TRIGGER_DAMAGE (43) — never to dummy (4) or
	// proc-trigger-spell-with-value (231).
	if hasTriggerSpellOrDamage && spell.ProcTypeMask&procTakenHitProcFlagMask != 0 {
		entry.AttributesMask |= procAttrTriggeredCanProc
	}
	return entry, spell, true
}

// spellProcEntryFor builds the generated spell_proc entry for an aura spell.
// Returns the entry and the DBC spell; ok is false when the spell has no DBC
// ProcFlags or no proc-trigger aura effect (SpellMgr.cpp:1755-1814).
func (s *session) spellProcEntryFor(auraSpellID uint32) (entry spellProcEntry, auraSpell wotlk.Spell, ok bool) {
	if s == nil || s.server == nil {
		return entry, auraSpell, false
	}
	return s.server.serverSpellProcEntryFor(auraSpellID)
}

// procEventInfo carries the CanSpellTriggerProcOnEvent inputs (SpellMgr.cpp:502).
// The melee paths fill the masks only; spell-driven paths additionally fill
// eventSpell (the casting spell) and triggered (Spell::IsTriggered,
// Spell.cpp:7501-7504) so the mana-cost, spell-family, and triggered-cast
// gates engage exactly.
type procEventInfo struct {
	typeMask        uint32
	schoolMask      uint32
	spellTypeMask   uint32
	spellPhaseMask  uint32
	hitMask         uint32
	xpOrHonorTarget bool
	triggered       bool
	eventSpell      *wotlk.Spell
	actorGUID       uint64
	damage          uint32
	// attackType is DamageInfo::GetAttackType (Unit.h:465-500): the
	// weapon attack type of the event's damage. The melee done-side
	// site (procAuraTriggers) and the ranged auto-attack sites thread
	// it; every other construction site reads BASE_ATTACK (0), the
	// C++ DamageInfo default for spell, kill, and creature damage.
	// Backs the Deep Wounds main/off-hand weapon-damage leg
	// (spell_warrior.cpp:353-357) and the CalcProcChance PPM speed.
	attackType protocol.WeaponAttackType
	// heal / effectiveHeal carry HealInfo::GetHeal / GetEffectiveHeal
	// (Spell.cpp:2512) on heal proc events: the pre-absorb, pre-overheal
	// heal and the health actually gained. Zero on every non-heal event
	// and on heal events whose amount was never threaded (periodic /
	// funnel / leech ticks) — the 54937 leg reads the zero as the C++
	// null/zero-heal early return.
	heal          uint32
	effectiveHeal uint32
	// triggeredByAuraSpell is Spell::m_triggeredByAuraSpell (Spell.cpp:3068):
	// the aura spell whose proc trigger cast the event's spell, 0 when the
	// cast was not triggered by an aura. Aura::GetProcEffectMask
	// (SpellAuras.cpp:2057) never lets an aura proc from a spell its own
	// trigger fired (Spell::IsTriggeredByAura, Spell.h:544).
	triggeredByAuraSpell uint32
}

// procActorIsPlayerGUID reports whether a proc actor GUID belongs to a
// player: player GUIDs ride the zero high word (HighGuid::HIGHGUID_PLAYER,
// 0x0000); creatures and pets carry 0xF130/0xF140 (creatureWorldGUID,
// petGUIDFor). A zero GUID is no actor at all.
func procActorIsPlayerGUID(guid uint64) bool {
	return guid != 0 && uint16(guid>>48) == 0
}

// canSpellTriggerProcOnEvent mirrors SpellMgr::CanSpellTriggerProcOnEvent
// (SpellMgr.cpp:502-583): the entry's ProcFlags must intersect the event's
// type mask, then the attribute, school, spell-family, spell-type,
// spell-phase, and hit-mask gates apply in C++ order.
// auraCanProcWithTriggered is the aura spell's
// SPELL_ATTR3_CAN_PROC_WITH_TRIGGERED (SharedDefines.h:549): the
// Aura::GetProcEffectMask arm of the triggered-cast suppression
// (SpellAuras.cpp:2058-2062) — an aura carrying it may proc from triggered
// spells even without PROC_ATTR_TRIGGERED_CAN_PROC on the entry.
func canSpellTriggerProcOnEvent(entry spellProcEntry, ev procEventInfo, auraCanProcWithTriggered bool) bool {
	if ev.typeMask&entry.ProcFlags == 0 {
		return false
	}
	// XP/honor gate (SpellMgr.cpp:508-511): C++ applies it only when the proc
	// event's actor is a player — eventInfo.GetActor()->ToPlayer() is null
	// for creature and pet actors, so the check never engages there. A nil
	// action target passes the C++ null check; player-actor KILL sites fill
	// xpOrHonorTarget from Player::isHonorOrXPTarget.
	if entry.AttributesMask&procAttrReqExpOrHonor != 0 && procActorIsPlayerGUID(ev.actorGUID) && !ev.xpOrHonorTarget {
		return false
	}
	if entry.AttributesMask&procAttrReqManaCost != 0 && ev.eventSpell != nil {
		if ev.eventSpell.ManaCost == 0 && ev.eventSpell.ManaCostPct == 0 {
			return false
		}
	}
	if ev.typeMask&(procFlagKilled|procFlagKill|procFlagDeath) != 0 {
		return true
	}
	// Triggered-cast suppression (SpellMgr.cpp:526-539): a triggered event
	// spell cannot proc an entry unless the entry allows it
	// (PROC_ATTR_TRIGGERED_CAN_PROC), the event is an auto-attack
	// (AUTO_ATTACK_PROC_FLAG_MASK, SpellMgr.h:156), the triggered spell
	// itself carries SPELL_ATTR2_TRIGGERED_CAN_TRIGGER_PROC
	// (SharedDefines.h:516) or SPELL_ATTR3_TRIGGERED_CAN_TRIGGER_PROC_2
	// (SharedDefines.h:532), or the aura's own spell carries
	// SPELL_ATTR3_CAN_PROC_WITH_TRIGGERED (SharedDefines.h:549 — the
	// Aura::GetProcEffectMask arm, SpellAuras.cpp:2058-2062).
	if entry.AttributesMask&procAttrTriggeredCanProc == 0 && ev.typeMask&autoAttackProcFlagMask == 0 &&
		ev.eventSpell != nil && ev.triggered && !eventSpellCanTriggerProc(ev.eventSpell) && !auraCanProcWithTriggered {
		return false
	}
	if entry.SchoolMask != 0 && ev.schoolMask&entry.SchoolMask == 0 {
		return false
	}
	if ev.typeMask&procSpellProcFlagMask != 0 {
		if ev.eventSpell != nil && !spellAffectedBySpellFamilyMask(entry.SpellFamilyName, entry.SpellFamilyMask, *ev.eventSpell) {
			return false
		}
		if entry.SpellTypeMask != 0 && ev.spellTypeMask&entry.SpellTypeMask == 0 {
			return false
		}
	}
	if ev.typeMask&procReqSpellPhaseProcFlagMask != 0 {
		if ev.spellPhaseMask&entry.SpellPhaseMask == 0 {
			return false
		}
	}
	if ev.typeMask&procTakenHitProcFlagMask != 0 || (ev.typeMask&procDoneHitProcFlagMask != 0 && ev.spellPhaseMask&procSpellPhaseCast == 0) {
		hitMask := entry.HitMask
		if hitMask == 0 {
			if ev.typeMask&procTakenHitProcFlagMask != 0 {
				hitMask = procHitNormal | procHitCritical
			} else {
				hitMask = procHitNormal | procHitCritical | procHitAbsorb
			}
		}
		if ev.hitMask&hitMask == 0 {
			return false
		}
	}
	return true
}

// eventSpellCanTriggerProc mirrors the SpellInfo attribute arm of the
// triggered-cast suppression (SpellMgr.cpp:531-535): a triggered spell
// carrying SPELL_ATTR2_TRIGGERED_CAN_TRIGGER_PROC or
// SPELL_ATTR3_TRIGGERED_CAN_TRIGGER_PROC_2 may proc other auras.
func eventSpellCanTriggerProc(spell *wotlk.Spell) bool {
	return spell != nil &&
		(spell.AttributesEx1&spellAttr2TriggeredCanTriggerProc != 0 ||
			spell.AttributesEx3&spellAttr3TriggeredCanTriggerProc2 != 0)
}

// spellDamageProcTypeMask mirrors Spell::prepareDataForTriggerSystem
// (Spell.cpp:1999-2055): melee damage-class spells use their class flag plus
// the mainhand bit; ranged damage-class spells with SPELL_ATTR2_AUTOREPEAT_FLAG
// (Auto Shot, spell 75) use DONE_RANGED_AUTO_ATTACK, other ranged spells their
// class flag; wand auto attacks (Shoot, spell 5019 — weapon class, wand
// subclass mask bit, AUTOREPEAT_FLAG) use DONE_RANGED_AUTO_ATTACK; every other
// spell on the damage path is negative, magic class or none class per its
// DmgClass (Spell.dbc field 213). The hunter-trap and Hellfire arms sit after
// the DmgClass switch in C++ (Spell.cpp:2038-2057) and apply on the hit phase
// too: traps OR the activation flag (plus the magic NEG pair, which also
// keeps the DoDamageAndTriggers fallback gate !procAttacker && !procVictim
// closed) on top of the DmgClass fill, and Hellfire ASSIGNS the periodic
// pair, replacing it. Trap is checked first, matching C++ order.
func spellDamageProcTypeMask(spell wotlk.Spell) uint32 {
	var mask uint32
	switch spell.DefenseType {
	case spellDamageClassMelee:
		// Spell::prepareDataForTriggerSystem ORs the mainhand/offhand bit
		// (Spell.cpp:2009-2012); the direct-spell-damage path always uses
		// the base attack type, so the mainhand bit applies.
		mask = procFlagDoneSpellMeleeDmgClass | procFlagDoneMainhandAttack
	case spellDamageClassRanged:
		// Spell.cpp:2018-2023 — auto attack.
		if spell.AttributesEx1&spellAttr2AutoRepeatFlag != 0 {
			mask = procFlagDoneRangedAutoAttack
		} else {
			mask = procFlagDoneSpellRangedDmgClass
		}
	default:
		// Spell.cpp:2026-2034 — wands auto attack.
		if spell.EquippedItemClass == itemClassWeapon &&
			spell.EquippedItemSubClass&(1<<itemSubclassWeaponWand) != 0 &&
			spell.AttributesEx1&spellAttr2AutoRepeatFlag != 0 {
			mask = procFlagDoneRangedAutoAttack
		} else if spell.DefenseType == spellDamageClassMagic {
			mask = procFlagDoneSpellMagicDmgClassNeg
		} else {
			mask = procFlagDoneSpellNoneDmgClassNeg
		}
	}
	if spell.SpellFamilyName == spellFamilyHunter &&
		(spell.SpellFamilyFlags[0]&0x18 != 0 || spell.ID == 57879 ||
			spell.SpellFamilyFlags[2]&0x00024000 != 0) {
		mask |= procFlagDoneTrapActivation | procFlagDoneSpellMagicDmgClassNeg
	}
	if spell.SpellFamilyName == spellFamilyWarlock && spell.SpellFamilyFlags[0]&0x00000040 != 0 {
		mask = procFlagDonePeriodic
	}
	return mask
}

// spellDamageTakenProcTypeMask mirrors the victim-side half of
// Spell::prepareDataForTriggerSystem (Spell.cpp:2006-2035) for the damage
// path: melee damage-class spells pre-fill TAKEN_SPELL_MELEE_DMG_CLASS (no
// mainhand/offhand arm on the victim side — Spell.cpp:2012 fills only
// procAttacker), ranged AUTOREPEAT_FLAG and wand auto attacks pre-fill
// TAKEN_RANGED_AUTO_ATTACK, other ranged spells TAKEN_SPELL_RANGED_DMG_CLASS,
// and magic/none-class spells fall through to the DoDamageAndTriggers
// positivity fallback (Spell.cpp:2447-2492), negative on the damage arm. The
// hunter-trap and Hellfire arms (Spell.cpp:2038-2057) apply after the
// DmgClass fill: traps OR the magic NEG victim flag, Hellfire assigns the
// periodic victim flag — trap checked first, matching C++ order. The
// damage arm's procVictim |= PROC_FLAG_TAKEN_DAMAGE (Spell.cpp:2545) is ORed
// at the call site, gated on non-immunity — the immune branch bypasses it.
func spellDamageTakenProcTypeMask(spell wotlk.Spell) uint32 {
	var mask uint32
	switch spell.DefenseType {
	case spellDamageClassMelee:
		mask = procFlagTakenSpellMeleeDmgClass
	case spellDamageClassRanged:
		// Spell.cpp:2018-2023 — auto attack.
		if spell.AttributesEx1&spellAttr2AutoRepeatFlag != 0 {
			mask = procFlagTakenRangedAutoAttack
		} else {
			mask = procFlagTakenSpellRangedDmgClass
		}
	default:
		// Spell.cpp:2026-2034 — wands auto attack.
		if spell.EquippedItemClass == itemClassWeapon &&
			spell.EquippedItemSubClass&(1<<itemSubclassWeaponWand) != 0 &&
			spell.AttributesEx1&spellAttr2AutoRepeatFlag != 0 {
			mask = procFlagTakenRangedAutoAttack
		} else if spell.DefenseType == spellDamageClassMagic {
			mask = procFlagTakenSpellMagicDmgClassNeg
		} else {
			mask = procFlagTakenSpellNoneDmgClassNeg
		}
	}
	// Spell.cpp:2038-2050 — hunter traps OR the magic NEG victim flag on
	// top of the DmgClass fill; Spell.cpp:2052-2057 — Hellfire ASSIGNS the
	// periodic victim flag, replacing the fill. Trap is checked first,
	// matching C++ order.
	if spell.SpellFamilyName == spellFamilyHunter &&
		(spell.SpellFamilyFlags[0]&0x18 != 0 || spell.ID == 57879 ||
			spell.SpellFamilyFlags[2]&0x00024000 != 0) {
		mask |= procFlagTakenSpellMagicDmgClassNeg
	}
	if spell.SpellFamilyName == spellFamilyWarlock && spell.SpellFamilyFlags[0]&0x00000040 != 0 {
		mask = procFlagTakenPeriodic
	}
	return mask
}

// spellFinishPhaseProcTypeMask mirrors the procAttacker leg of
// Spell::_handle_finish_phase (Spell.cpp:3764-3776): the finish-phase
// ProcSkillsAndAuras call reuses the m_procAttacker fill from
// Spell::prepareDataForTriggerSystem (Spell.cpp:1999-2056) and only falls
// back to the magic/none positivity split when that fill left nothing.
// The melee/ranged/wand auto-attack arms match spellDamageProcTypeMask's
// reading of the fill; the hunter-trap arm (PROC_FLAG_DONE_TRAP_ACTIVATION
// ORed with DONE_SPELL_MAGIC_DMG_CLASS_NEG, Spell.cpp:2040-2049) and the
// Hellfire arm (PROC_FLAG_DONE_PERIODIC by assignment, Spell.cpp:2052-2057)
// ride on top. Positivity is SpellInfo::IsPositive (SpellInfo.cpp:1205:
// !SPELL_ATTR0_CU_NEGATIVE), which the fork defines as the OR of the three
// CU_NEGATIVE_EFF bits (SpellInfo.h:203) — exactly the
// spellDamageNoDmgPositive sweep over IsPositiveEffect.
func spellFinishPhaseProcTypeMask(spell wotlk.Spell) uint32 {
	switch spell.DefenseType {
	case spellDamageClassMelee:
		return procFlagDoneSpellMeleeDmgClass | procFlagDoneMainhandAttack
	case spellDamageClassRanged:
		// Spell.cpp:2018-2023 — auto attack.
		if spell.AttributesEx1&spellAttr2AutoRepeatFlag != 0 {
			return procFlagDoneRangedAutoAttack
		}
		return procFlagDoneSpellRangedDmgClass
	default:
		// Spell.cpp:2026-2034 — wands auto attack.
		if spell.EquippedItemClass == itemClassWeapon &&
			spell.EquippedItemSubClass&(1<<itemSubclassWeaponWand) != 0 &&
			spell.AttributesEx1&spellAttr2AutoRepeatFlag != 0 {
			return procFlagDoneRangedAutoAttack
		}
	}
	if spell.SpellFamilyName == spellFamilyHunter &&
		(spell.SpellFamilyFlags[0]&0x18 != 0 || spell.ID == 57879 ||
			spell.SpellFamilyFlags[2]&0x00024000 != 0) {
		return procFlagDoneTrapActivation | procFlagDoneSpellMagicDmgClassNeg
	}
	if spell.SpellFamilyName == spellFamilyWarlock && spell.SpellFamilyFlags[0]&0x00000040 != 0 {
		return procFlagDonePeriodic
	}
	positive := spellDamageNoDmgPositive(spell)
	if spell.DefenseType == spellDamageClassMagic {
		if positive {
			return procFlagDoneSpellMagicDmgClassPos
		}
		return procFlagDoneSpellMagicDmgClassNeg
	}
	if positive {
		return procFlagDoneSpellNoneDmgClassPos
	}
	return procFlagDoneSpellNoneDmgClassNeg
}

// procSpellFinishAuraTriggers bridges the on-finish proc leg of
// Spell::_handle_finish_phase (Spell.cpp:3764-3777): once every target is
// processed, the original caster's auras evaluate one proc event with
// PROC_SPELL_PHASE_FINISH, PROC_SPELL_TYPE_MASK_ALL, and the accumulated
// hit mask, ProcSkillsAndAuras(m_originalCaster, nullptr, procAttacker,
// PROC_FLAG_NONE, ...). C++ passes the action target as nullptr, so the
// trigger target is null and triggered spells resolve their own implicit
// targets — Go passes triggerTargetGUID 0, which castSpellDirect handles
// the same way. The event's triggered state mirrors the hit path
// (s.triggeredNoProcEvents), and the caster's own session runs the loop
// (Go has no creature casters; m_originalCaster is the casting player).
// Documented deltas: the hit mask is the cast's accumulated m_hitMask
// (s.castProcHitMask, ORed per target in procSpellHitAuraTriggers /
// procSpellHealAuraTriggers, Spell.cpp:2603), carried RAW — the
// PROC_HIT_NORMAL normalization (Spell.cpp:3541-3543) is a _cast-phase leg
// only; the empty-target arm (Spell.cpp:3605) seeds PROC_HIT_NORMAL.
// Generated proc entries only carry PROC_SPELL_PHASE_HIT
// (spellProcEntryFor, mirroring SpellMgr.cpp:1828); spell_proc DB rows
// bearing PHASE_FINISH fire through the real CanSpellTriggerProcOnEvent
// phase gate.
func (s *session) procSpellFinishAuraTriggers(ctx context.Context, spell wotlk.Spell) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	typeMask := spellFinishPhaseProcTypeMask(spell)
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	// Spell::_handle_finish_phase (Spell.cpp:3777) carries the cast's
	// accumulated m_hitMask RAW — the PROC_HIT_NORMAL normalization
	// (Spell.cpp:3541-3543) is a _cast-phase leg only. A cast whose targets
	// were all e.g. fully resisted lands on the FINISH event with just
	// PROC_HIT_FULL_RESIST (createProcHitMask sets no hit/crit bit for
	// nullified damage, Unit.cpp:10232-10241); the empty-target arm
	// (Spell.cpp:3604-3605) seeds PROC_HIT_NORMAL before any processing.
	s.procAuraTriggerLoop(ctx, 0, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeMaskAll,
		spellPhaseMask:       procSpellPhaseFinish,
		hitMask:              s.castProcHitMask,
		triggered:            s.triggeredNoProcEvents > 0,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: s.castTriggerAuraSpell,
		actorGUID:            s.playerGUID,
	})
}

// procSpellCastPhaseAuraTriggers bridges the on-cast proc leg at the end of
// Spell::_cast (Spell.cpp:3525-3545): after the spell_linked_spell tail and
// SetExecutedCurrently(false), the original caster's auras evaluate one proc
// event with PROC_SPELL_PHASE_CAST, PROC_SPELL_TYPE_MASK_ALL, and the
// accumulated hit mask, ProcSkillsAndAuras(m_originalCaster, nullptr,
// procAttacker, PROC_FLAG_NONE, ...). The type mask reuses
// spellFinishPhaseProcTypeMask: C++ runs the same m_procAttacker fallback
// (the prepareDataForTriggerSystem fill, else the magic/none positivity
// split) at both _cast legs (Spell.cpp:3529-3542 vs 3764-3776). The hit mask
// is the cast's accumulated m_hitMask (s.castProcHitMask), normalized to
// PROC_HIT_NORMAL when no target crit (Spell.cpp:3537-3538) — the _cast
// leg normalizes; the FINISH leg carries the mask raw (Spell.cpp:3777).
// The m_originalCaster early-return gate is vacuous here (every cast runs on
// a player session; Go has no creature casters), and the CreatureAI
// OnSpellCastFinished hook has no bridge (no creature casters or AI). The
// event's triggered state mirrors the other phases
// (s.triggeredNoProcEvents), so triggered casts pass through the same
// CanSpellTriggerProcOnEvent gate. Generated proc entries only carry
// PROC_SPELL_PHASE_HIT (spellProcEntryFor, mirroring SpellMgr.cpp:1828);
// spell_proc DB rows bearing PHASE_CAST fire through the phase gate.
func (s *session) procSpellCastPhaseAuraTriggers(ctx context.Context, spell wotlk.Spell) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	typeMask := spellFinishPhaseProcTypeMask(spell)
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	// Spell::_cast (Spell.cpp:3537-3538): the event carries the cast's
	// accumulated m_hitMask, normalized to PROC_HIT_NORMAL when no target
	// crit — same normalization as the FINISH-phase leg above.
	hitMask := s.castProcHitMask
	if hitMask&procHitCritical == 0 {
		hitMask |= procHitNormal
	}
	s.procAuraTriggerLoop(ctx, 0, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeMaskAll,
		spellPhaseMask:       procSpellPhaseCast,
		hitMask:              hitMask,
		triggered:            s.triggeredNoProcEvents > 0,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: s.castTriggerAuraSpell,
		actorGUID:            s.playerGUID,
	})
}

// spellHealProcTypeMask mirrors the done-side half of the
// DoDamageAndTriggers type-mask fallback (Spell.cpp:2458-2492) for the heal
// path: a direct heal runs with m_healing > 0, so the spell is positive by
// construction and magic damage-class spells (Spell.dbc field 213) use
// DONE_SPELL_MAGIC_DMG_CLASS_POS while none-class spells use
// DONE_SPELL_NONE_DMG_CLASS_POS. Spell::prepareDataForTriggerSystem
// (Spell.cpp:1999-2036) fills the flags for melee/ranged/wand spells before
// the fallback runs, so those damage classes never reach this branch for
// heals; fail closed.
func spellHealProcTypeMask(spell wotlk.Spell) uint32 {
	switch spell.DefenseType {
	case spellDamageClassMagic:
		return procFlagDoneSpellMagicDmgClassPos
	case spellDamageClassNone:
		return procFlagDoneSpellNoneDmgClassPos
	default:
		return procFlagNone
	}
}

// spellHealTakenProcTypeMask mirrors the taken-side half of the
// DoDamageAndTriggers type-mask fallback (Spell.cpp:2462-2473) for the heal
// path: the positivity fallback assigns the TAKEN_SPELL_*_DMG_CLASS_POS flags
// to the heal target's auras alongside the done-side flags. Fails closed for
// non-magic/none damage classes, matching the done-side mask.
func spellHealTakenProcTypeMask(spell wotlk.Spell) uint32 {
	switch spell.DefenseType {
	case spellDamageClassMagic:
		return procFlagTakenSpellMagicDmgClassPos
	case spellDamageClassNone:
		return procFlagTakenSpellNoneDmgClassPos
	default:
		return procFlagNone
	}
}

// spellNoDmgHealPositive mirrors the per-effect positivity fallback for the
// no-damage arm (Spell.cpp:2447-2457): with zero healing the positivity is
// not assumed from m_healing but read from IsPositiveEffect over the effects
// in the mask. The CU_NEGATIVE_EFF bits (SpellInfo.h:190-192) are computed
// at spell load from the DBC-visible arms of _isPositiveEffectImpl
// (SpellInfo.cpp:3385-3847) in wotlk.initializeSpellPositivity, so this is
// the Go SpellInfo::IsPositiveEffect read (SpellInfo.cpp:1213-1222).
func spellNoDmgHealPositive(spell wotlk.Spell, effIndex int) bool {
	return spell.IsPositiveEffect(effIndex)
}

// spellNoDmgHealProcTypeMask mirrors the done-side half of the
// DoDamageAndTriggers type-mask fallback (Spell.cpp:2458-2492) for the
// no-damage arm: magic and none damage classes take the POS or NEG flag pair
// per the per-effect positivity above; melee/ranged/wand classes were
// pre-filled by Spell::prepareDataForTriggerSystem (Spell.cpp:1999-2036) and
// fail closed here, matching the heal-arm masks.
func spellNoDmgHealProcTypeMask(spell wotlk.Spell, positive bool) uint32 {
	switch spell.DefenseType {
	case spellDamageClassMagic:
		if positive {
			return procFlagDoneSpellMagicDmgClassPos
		}
		return procFlagDoneSpellMagicDmgClassNeg
	case spellDamageClassNone:
		if positive {
			return procFlagDoneSpellNoneDmgClassPos
		}
		return procFlagDoneSpellNoneDmgClassNeg
	default:
		return procFlagNone
	}
}

// spellNoDmgHealTakenProcTypeMask mirrors the taken-side half of the
// type-mask fallback for the no-damage arm: the same positivity fallback
// assigns the TAKEN_SPELL_*_DMG_CLASS_POS/NEG flags to the target's auras
// alongside the done-side flags. Fails closed for non-magic/none damage
// classes, matching the done-side mask.
func spellNoDmgHealTakenProcTypeMask(spell wotlk.Spell, positive bool) uint32 {
	switch spell.DefenseType {
	case spellDamageClassMagic:
		if positive {
			return procFlagTakenSpellMagicDmgClassPos
		}
		return procFlagTakenSpellMagicDmgClassNeg
	case spellDamageClassNone:
		if positive {
			return procFlagTakenSpellNoneDmgClassPos
		}
		return procFlagTakenSpellNoneDmgClassNeg
	default:
		return procFlagNone
	}
}

// procSpellNoDmgHealAuraTriggers evaluates real aura procs on the done side
// of a zero-heal spell: the no-damage arm of Unit::ProcDamageAndSpellFor via
// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2563-2579, 2581-2586).
// The event carries PROC_SPELL_TYPE_NO_DMG_HEAL ("other spells",
// SpellMgr.h:206) with PROC_SPELL_PHASE_HIT; the type mask comes from the
// per-effect positivity fallback (Spell.cpp:2447-2457) swept over every
// spell effect — a negative sibling effect flips the arm to the NEG flags,
// exactly as C++ sweeps the full EffectMask rather than the triggering
// effect alone. Heals always land in Go's model, so the hit mask is
// PROC_HIT_NORMAL — matching C++ createProcHitMask (Unit.cpp:10224-10234)
// for a landed hit with zero damage (MissCondition == SPELL_MISS_NONE, no
// block/absorb/crit bits). Spells with SPELL_ATTR3_CANT_TRIGGER_PROC never
// reach the loop (Spell.cpp:2441). The event carries the casting spell and
// the triggered state (Spell::IsTriggered, Spell.cpp:7501-7504) so the
// CanSpellTriggerProcOnEvent mana-cost, spell-family, and triggered-cast
// gates engage exactly. The trigger spell targets the spell target.
func (s *session) procSpellNoDmgHealAuraTriggers(ctx context.Context, targetGUID uint64, spellID uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	typeMask := spellNoDmgHealProcTypeMask(spell, spellDamageNoDmgPositive(spell))
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeNoDmgHeal,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              procHitNormal,
		triggered:            s.triggeredNoProcEvents > 0,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: s.castTriggerAuraSpell,
		actorGUID:            s.playerGUID,
	})
}

// procSpellNoDmgHealTakenAuraTriggers evaluates real aura procs on the taken
// side of a zero-heal spell: the victim-side half of the no-damage arm
// (Spell.cpp:2462-2473, 2563-2579, 2581-2586). The event mirrors the
// done-side no-damage event exactly (PROC_SPELL_TYPE_NO_DMG_HEAL,
// PROC_SPELL_PHASE_HIT, PROC_HIT_NORMAL, the casting spell, and the
// triggered state) and the type mask shares the done side's full-effect
// positivity sweep — C++ computes one positive value for both the
// procAttacker and procVictim flags — so the target's
// TAKEN_SPELL_*_DMG_CLASS_POS/NEG auras gate against it. Runs on the
// target's session so its own auras gate; the trigger spell targets the
// caster. The triggered state and the triggering-aura attribution come from
// the caster's cast, not the victim's session, matching Spell::IsTriggered
// and Spell::m_triggeredByAuraSpell on the shared spell (Spell.cpp:3068).
func (s *session) procSpellNoDmgHealTakenAuraTriggers(ctx context.Context, casterGUID uint64, spellID uint32, casterTriggered bool, triggerAuraSpell uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	typeMask := spellNoDmgHealTakenProcTypeMask(spell, spellDamageNoDmgPositive(spell))
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeNoDmgHeal,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              procHitNormal,
		triggered:            casterTriggered,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: triggerAuraSpell,
		actorGUID:            casterGUID,
	})
}

// spellHasHealEffect reports whether any of the spell's effects is a heal
// effect type (SPELL_EFFECT_HEAL/HEAL_PCT/HEAL_MAX_HEALTH/HEAL_MECHANICAL,
// SpellInfo.cpp:3501-3505, 3571-3577). DoDamageAndTriggers keys hasHealing
// off spell->m_healing; in Go the heal path (executeSpellHeal) owns the
// trigger decision for any spell carrying heal effects, so the damage path
// takes the no-damage arm only for spells without them.
func spellHasHealEffect(spell wotlk.Spell) bool {
	for i := range spell.Effects {
		switch spell.Effects[i].Effect {
		case 10, // SPELL_EFFECT_HEAL
			spellEffectHealMaxHealth,
			spellEffectHealMechanical,
			spellEffectHealPct:
			return true
		}
	}
	return false
}

// spellDamageNoDmgPositive folds the per-effect positivity fallback
// (Spell.cpp:2447-2457) over every spell effect for the no-damage arm: a
// single negative effect flips the arm negative, matching C++'s EffectMask
// sweep over IsPositiveEffect. Used on both the damage path (zero incoming
// damage) and the heal path (zero healing) — C++ runs one shared fallback
// in Spell::TargetInfo::DoDamageAndTriggers, never the triggering effect
// alone. The per-effect read is spellNoDmgHealPositive above, backed by the
// CU_NEGATIVE_EFF bits computed at spell load.
func spellDamageNoDmgPositive(spell wotlk.Spell) bool {
	for i := range spell.Effects {
		if !spellNoDmgHealPositive(spell, i) {
			return false
		}
	}
	return true
}

// procSpellDamageNoDmgAuraTriggers evaluates real aura procs on the done
// side of a spell whose incoming damage is zero and which has no healing
// effects: the no-damage arm of Unit::ProcDamageAndSpellFor via
// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2563-2579, 2581-2586).
// C++ keys the arm off the incoming damage (if (spell->m_damage > 0)
// hasDamage = true, Spell.cpp:2519) — damage later reduced to zero by
// absorb or resist stays on the damage arm — and keys the type mask off
// the per-effect positivity fallback (Spell.cpp:2447-2457), not the damage
// arm's assumed NEG. The event carries PROC_SPELL_TYPE_NO_DMG_HEAL
// (SpellMgr.h:206) with PROC_SPELL_PHASE_HIT; the hit mask is
// PROC_HIT_NORMAL for a landed hit — the arm builds a fresh
// SpellNonMeleeDamage (HitInfo 0, absorb 0, no block), so createProcHitMask
// (Unit.cpp:10179-10234) emits neither the crit bit (fresh HitInfo carries
// no SPELL_HIT_TYPE_CRIT) nor the absorb/full-absorb bits — and the miss
// and immune arms are shared with the damage path. A full resist is
// unreachable here (calcMagicSpellResistance early-outs on zero damage),
// as is absorption (the absorption guards require damage > 0). Spells with
// heal effects fire nothing on the damage side: the heal path owns their
// trigger decision, matching C++ where hasHealing suppresses the arm.
// Spells with SPELL_ATTR3_CANT_TRIGGER_PROC never reach the loop
// (Spell.cpp:2441). The event carries the casting spell and the triggered
// state (Spell::IsTriggered, Spell.cpp:7501-7504) so the
// CanSpellTriggerProcOnEvent mana-cost, spell-family, and triggered-cast
// gates engage exactly. The trigger spell targets the victim.
func (s *session) procSpellDamageNoDmgAuraTriggers(ctx context.Context, targetGUID uint64, spellID uint32, miss uint8, immune, reflected bool) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	if spellHasHealEffect(spell) {
		return
	}
	typeMask := spellNoDmgHealProcTypeMask(spell, spellDamageNoDmgPositive(spell))
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeNoDmgHeal,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              spellNoDmgMissProcHitMask(miss, immune, reflected),
		triggered:            s.triggeredNoProcEvents > 0,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: s.castTriggerAuraSpell,
		actorGUID:            s.playerGUID,
	})
}

// procSpellDamageNoDmgTakenAuraTriggers evaluates real aura procs on the
// taken side of a spell whose incoming damage is zero and which has no
// healing effects: the victim-side half of the no-damage arm of
// Unit::ProcDamageAndSpellFor via Spell::TargetInfo::DoDamageAndTriggers
// (Spell.cpp:2563-2579, 2581-2586; Unit::TriggerAurasProcOnEvent,
// Unit.cpp:10385-10418). The event mirrors the done-side no-damage event
// (PROC_SPELL_TYPE_NO_DMG_HEAL, PROC_SPELL_PHASE_HIT, the casting spell, the
// miss/immune/shared hit mask) but the type mask is the taken-side
// positivity fallback; the no-damage arm never ORs PROC_FLAG_TAKEN_DAMAGE
// into procVictim (Spell.cpp:2545 sits inside the damage arm only). Spells
// with heal effects fire nothing on the damage side — the heal path owns
// their trigger decision, matching C++ where hasHealing suppresses the arm.
// Runs on the victim's session so its own auras gate; the trigger spell
// targets the caster (Unit.cpp:10413). The triggered state comes from the
// caster's cast, not the victim's session, matching Spell::IsTriggered on
// the shared spell.
func (s *session) procSpellDamageNoDmgTakenAuraTriggers(ctx context.Context, casterGUID uint64, spellID uint32, miss uint8, immune, casterTriggered, reflected bool, triggerAuraSpell uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	if spellHasHealEffect(spell) {
		return
	}
	typeMask := spellNoDmgHealTakenProcTypeMask(spell, spellDamageNoDmgPositive(spell))
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeNoDmgHeal,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              spellNoDmgMissProcHitMask(miss, immune, reflected),
		triggered:            casterTriggered,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: triggerAuraSpell,
		actorGUID:            casterGUID,
	})
}

// fireCreatureMissNodmgTakenProcs is the creature-victim twin of
// procSpellDamageNoDmgTakenAuraTriggers for a missed target's no-damage arm
// (Spell.cpp:2563-2579): the victim creature's own auras proc with the
// taken-side positivity fallback, PROC_SPELL_TYPE_NO_DMG_HEAL,
// PROC_SPELL_PHASE_HIT, and the miss-kind hit mask, and the trigger spell
// targets the caster. The caller gates on motion high words (0xF130
// creature, 0xF140 pet, 0xF150 vehicle): pet motions are keyed by petGUID
// in the same motion map (registerPetMotion) and findCreatureMotion
// resolves them by direct map hit, the 11959 hit-event precedent, so no
// separate pet proc loop is needed; the creature path carries no
// per-motion procDeep model (boss_ai.go), so no CanProc gate applies here,
// matching the other creature taken legs.
func (s *Server) fireCreatureMissNodmgTakenProcs(ctx context.Context, motion *creatureMotion, casterGUID uint64, spell wotlk.Spell, miss uint8, triggered bool, triggerAuraSpell uint32) {
	if s == nil || motion == nil {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	if spellHasHealEffect(spell) {
		return
	}
	typeMask := spellNoDmgHealTakenProcTypeMask(spell, spellDamageNoDmgPositive(spell))
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	s.fireCreatureAuraProcLoop(ctx, motion, casterGUID, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeNoDmgHeal,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              spellNoDmgMissProcHitMask(miss, false, false),
		triggered:            triggered,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: triggerAuraSpell,
		actorGUID:            casterGUID,
	})
}

// spellDamageProcHitMask mirrors the hit-mask derivation for spell damage
// events (DamageInfo ctor from SpellNonMeleeDamage, Unit.cpp:183-192;
// createProcHitMask, Unit.cpp:10179-10247): miss, immunity, and full resist
// map to their bits, crits to the critical bit, everything else to normal,
// with the absorb bit ORed in whenever any damage was absorbed. A full
// absorb (damage - absorb == 0 -> HITINFO_FULL_ABSORB, Unit.cpp:1128)
// nullifies the hit: the normal/critical bit is suppressed while the
// absorb bit is kept (createProcHitMask's damageNullified arm).
func spellDamageProcHitMask(isHit, immune, fullyResisted, fullAbsorb, crit bool, absorbed uint32, reflected bool) uint32 {
	var hitMask uint32
	switch {
	case !isHit:
		hitMask = procHitMiss
	case immune:
		hitMask = procHitImmune
	case fullyResisted:
		hitMask = procHitFullResist
	case fullAbsorb:
		hitMask = procHitNone
	case crit:
		hitMask = procHitCritical
	default:
		hitMask = procHitNormal
	}
	// The absorb bit rides only the missCondition == NONE arm: the miss
	// switch and the Spell.cpp:2540 immune assignment yield their single
	// bit alone, so a miss/immune mask never gains PROC_HIT_ABSORB.
	if absorbed > 0 && isHit && !immune {
		hitMask |= procHitAbsorb
	}
	// createProcHitMask (Unit.cpp:10179-10247) on a reflected hit: the
	// TargetInfo's MissCondition stays SPELL_MISS_REFLECT into
	// DoDamageAndTriggers (Spell.cpp:2544), so the missCondition != NONE
	// switch returns PROC_HIT_REFLECT alone — the missCondition == NONE
	// arm (normal/critical, absorb, block, full-resist, nullification)
	// never runs, no matter how the return-trip damage crit, absorbed,
	// or resisted. The damage arm's immunity check instead ASSIGNS
	// PROC_HIT_IMMUNE (Spell.cpp:2540-2546); the no-damage arm carries
	// no immunity check, so its callers pass false for immune and the
	// immune-first fold above is damage-arm-only semantics.
	// The heal arm never calls createProcHitMask, so heals take no
	// reflect bit.
	if reflected {
		if immune {
			return procHitImmune
		}
		return procHitReflect
	}
	return hitMask
}

// spellMissProcHitMask mirrors the missCondition switch of createProcHitMask
// (Unit.cpp:10179-10247) for the no-damage arm: the arm builds a fresh
// SpellNonMeleeDamage (HitInfo 0, absorb 0, no block), so the miss kind
// alone decides the mask — SPELL_MISS_NONE lands as NORMAL, SPELL_MISS_BLOCK
// yields BLOCK|FULL_BLOCK ("spells can't be partially blocked"), and any
// unknown kind yields PROC_HIT_NONE (the C++ default arm).
func spellMissProcHitMask(miss uint8) uint32 {
	switch miss {
	case protocol.SpellMissNone:
		return procHitNormal
	case protocol.SpellMissMiss:
		return procHitMiss
	case protocol.SpellMissDodge:
		return procHitDodge
	case protocol.SpellMissParry:
		return procHitParry
	case protocol.SpellMissBlock:
		return procHitBlock | procHitFullBlock
	case protocol.SpellMissEvade:
		return procHitEvade
	case protocol.SpellMissImmune, protocol.SpellMissImmune2:
		return procHitImmune
	case protocol.SpellMissDeflect:
		return procHitDeflect
	case protocol.SpellMissAbsorb:
		return procHitAbsorb
	case protocol.SpellMissReflect:
		return procHitReflect
	case protocol.SpellMissResist:
		return procHitFullResist
	default:
		return procHitNone
	}
}

// spellNoDmgMissProcHitMask folds a miss kind with the damage-arm-only
// immune/reflected overrides of spellDamageProcHitMask: the no-damage arm
// carries no IsImmunedToDamage check (Spell.cpp:2563-2575), so its callers
// pass false for immune and the immune fold below only preserves the
// shared helper's shape for the reflected arm (Spell.cpp:2540-2546).
func spellNoDmgMissProcHitMask(miss uint8, immune, reflected bool) uint32 {
	if reflected {
		if immune {
			return procHitImmune
		}
		return procHitReflect
	}
	if immune {
		return procHitImmune
	}
	return spellMissProcHitMask(miss)
}

// procSpellHitAuraTriggers evaluates real aura procs on the done side of a
// spell damage hit: the spell-damage arm of Unit::ProcDamageAndSpellFor via
// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2427-2540). The event
// carries the casting spell and the triggered state (Spell::IsTriggered,
// Spell.cpp:7501-7504), so the CanSpellTriggerProcOnEvent mana-cost,
// spell-family, and triggered-cast gates engage exactly. Spells with
// SPELL_ATTR3_CANT_TRIGGER_PROC never reach the loop (Spell.cpp:2441).
// The trigger spell targets the victim.
func (s *session) procSpellHitAuraTriggers(ctx context.Context, targetGUID uint64, spellID uint32, isHit, immune, fullyResisted, fullAbsorb, crit bool, absorbed, damage uint32, reflected, blocked, fullBlock bool) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	// Spell::m_hitMask (Spell.cpp:2603): the per-target mask accumulates
	// unconditionally — the |= sits outside the canEffectTrigger gate, so
	// even suppressed or CANT_TRIGGER_PROC targets feed the FINISH/CAST
	// phase mask.
	hitMask := spellDamageProcHitMask(isHit, immune, fullyResisted, fullAbsorb, crit, absorbed, reflected)
	// createProcHitMask block arm (Unit.cpp:10227-10246), same fold as the
	// taken helper: partial block ORs BLOCK, full block replaces the
	// normal/critical bit with BLOCK | FULL_BLOCK (absorb rides along);
	// immune and reflected trips take neither.
	if !reflected && !immune {
		if fullBlock {
			hitMask = (hitMask & procHitFullResist) | procHitBlock | procHitFullBlock
			if absorbed > 0 {
				hitMask |= procHitAbsorb
			}
		} else if blocked {
			hitMask |= procHitBlock
		}
	}
	s.castProcHitMask |= hitMask
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:             spellDamageProcTypeMask(spell),
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeDamage,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              hitMask,
		triggered:            s.triggeredNoProcEvents > 0,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: s.castTriggerAuraSpell,
		actorGUID:            s.playerGUID,
		damage:               damage,
	})
}

// procSpellHitTakenAuraTriggers evaluates real aura procs on the taken side
// of a spell damage hit: the victim-side half of Unit::ProcDamageAndSpellFor
// via Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2427-2540, 2581-2586;
// Unit::TriggerAurasProcOnEvent, Unit.cpp:10385-10418). The event mirrors
// the done-side damage event (PROC_SPELL_TYPE_DAMAGE, PROC_SPELL_PHASE_HIT,
// the casting spell, the same hit mask) but the type mask is the victim-side
// pre-fill/fallback, and the damage arm ORs PROC_FLAG_TAKEN_DAMAGE into
// procVictim (Spell.cpp:2545) — skipped on the immune arm, whose branch
// bypasses the TAKEN_DAMAGE OR. Block bits ride the
// createProcHitMask arm (Unit.cpp:10227-10246): blocked ORs PROC_HIT_BLOCK
// and fullBlock replaces the normal/critical bit with PROC_HIT_BLOCK |
// PROC_HIT_FULL_BLOCK (absorb rides along); immune and reflected trips
// take neither. Spells with SPELL_ATTR3_CANT_TRIGGER_PROC
// never reach the loop (Spell.cpp:2441). Runs on the victim's session so its
// own auras gate; the trigger spell targets the caster (Unit.cpp:10413). The
// triggered state comes from the caster's cast, not the victim's session,
// matching Spell::IsTriggered on the shared spell.
func (s *session) procSpellHitTakenAuraTriggers(ctx context.Context, casterGUID uint64, spellID uint32, isHit, immune, fullyResisted, fullAbsorb, crit bool, absorbed, damage uint32, casterTriggered, reflected bool, triggerAuraSpell uint32, blocked, fullBlock bool) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	typeMask := spellDamageTakenProcTypeMask(spell)
	if !immune {
		typeMask |= procFlagTakenDamage
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	// createProcHitMask (Unit.cpp:10227-10246) on the missCondition == NONE
	// arm: a blocked hit carries PROC_HIT_BLOCK, and a fully blocked hit
	// carries PROC_HIT_BLOCK | PROC_HIT_FULL_BLOCK in place of the
	// normal/critical bit (the absorb bit rides along); the immune arm
	// assigns IMMUNE and the reflected arm yields REFLECT alone, so
	// neither takes block bits — the same fold the creature-victim twin
	// applies outside this helper.
	hitMask := spellDamageProcHitMask(isHit, immune, fullyResisted, fullAbsorb, crit, absorbed, reflected)
	if !reflected && !immune {
		if fullBlock {
			hitMask = (hitMask & procHitFullResist) | procHitBlock | procHitFullBlock
			if absorbed > 0 {
				hitMask |= procHitAbsorb
			}
		} else if blocked {
			hitMask |= procHitBlock
		}
	}
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeDamage,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              hitMask,
		triggered:            casterTriggered,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: triggerAuraSpell,
		actorGUID:            casterGUID,
		damage:               damage,
	})
}

// procPeriodicDamageTickAuraTriggers evaluates real aura procs on the done
// side of a periodic damage tick (SpellAuraEffects.cpp:5210-5225): the tail of
// AuraEffect::HandlePeriodicDamageAurasTick (and the leech tick at :5295-5305)
// runs Unit::ProcSkillsAndAuras(caster, target, PROC_FLAG_DONE_PERIODIC,
// PROC_FLAG_TAKEN_PERIODIC | (damage ? PROC_FLAG_TAKEN_DAMAGE : 0),
// PROC_SPELL_TYPE_DAMAGE, PROC_SPELL_PHASE_HIT, hitMask, nullptr, &damageInfo,
// nullptr). C++ passes no Spell, so ProcEventInfo::GetProcSpell is nil and the
// triggered-cast suppression in CanSpellTriggerProcOnEvent (SpellMgr.cpp:526)
// never engages — the tick event is deliberately NOT marked triggered. There
// is no SPELL_ATTR3_CANT_TRIGGER_PROC arm on the tick path (that gate lives in
// Spell::TargetInfo::DoDamageAndTriggers, Spell.cpp:2440), so none is checked
// here. The hit mask starts from the absorb/resist state (C++
// damageInfo.GetHitMask() after CalcAbsorbResist) with PROC_HIT_NORMAL /
// PROC_HIT_CRITICAL ORed in only when damage landed; the absorb bit rides
// along via spellDamageProcHitMask like the direct-damage path. Runs on the
// caster's own session; offline casters (no session) skip the done side —
// documented delta.
func (s *session) procPeriodicDamageTickAuraTriggers(ctx context.Context, tickSpell wotlk.Spell, schoolMask uint32, targetGUID uint64, crit bool, absorbed, resisted, damage uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spellCopy := tickSpell
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:       procFlagDonePeriodic,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeDamage,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        spellDamageProcHitMask(true, false, resisted > 0 && damage == 0, absorbed > 0 && damage == 0, crit, absorbed, false),
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      s.playerGUID,
		damage:         damage,
	})
}

// procPeriodicDamageTickTakenAuraTriggers is the victim-side half of the
// periodic damage tick proc (SpellAuraEffects.cpp:5210-5225): the target's own
// session runs the loop so its TAKEN_PERIODIC / TAKEN_DAMAGE auras gate
// (Unit::TriggerAurasProcOnEvent, Unit.cpp:10413-10418); the trigger targets
// the caster. PROC_FLAG_TAKEN_DAMAGE is ORed in only when damage landed, like
// C++. Creature victims have no aura plumbing in Go, so only online players
// run the taken pass, like the direct-damage path.
func (s *session) procPeriodicDamageTickTakenAuraTriggers(ctx context.Context, tickSpell wotlk.Spell, schoolMask uint32, casterGUID uint64, crit bool, absorbed, resisted, damage uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	typeMask := procFlagTakenPeriodic
	if damage > 0 {
		typeMask |= procFlagTakenDamage
	}
	spellCopy := tickSpell
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:       typeMask,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeDamage,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        spellDamageProcHitMask(true, false, resisted > 0 && damage == 0, absorbed > 0 && damage == 0, crit, absorbed, false),
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      casterGUID,
		damage:         damage,
	})
}

// procPeriodicPowerBurnTickAuraTriggers evaluates real aura procs on the done
// side of a power-burn tick (SpellAuraEffects.cpp:5583-5623): the tail of
// AuraEffect::HandlePeriodicPowerBurnAuraTick runs Unit::ProcSkillsAndAuras(caster,
// target, PROC_FLAG_DONE_PERIODIC, PROC_FLAG_TAKEN_PERIODIC | (damage ?
// PROC_FLAG_TAKEN_DAMAGE : 0), PROC_SPELL_TYPE_NO_DMG_HEAL | (damage ?
// PROC_SPELL_TYPE_DAMAGE : 0), PROC_SPELL_PHASE_HIT, hitMask, nullptr,
// &dotDamageInfo, nullptr). A burn that deals no damage still procs as a
// no-damage event (C++ always runs the call); the hit mask is built the same
// way as the damage tick, with no crit model on the burn path (matching C++,
// which never crits the burn). The tick event is deliberately NOT marked
// triggered (C++ passes no Spell).
func (s *session) procPeriodicPowerBurnTickAuraTriggers(ctx context.Context, burnSpell wotlk.Spell, schoolMask uint32, targetGUID uint64, absorbed, resisted, damage uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spellTypeMask := procSpellTypeNoDmgHeal
	if damage > 0 {
		spellTypeMask |= procSpellTypeDamage
	}
	spellCopy := burnSpell
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:       procFlagDonePeriodic,
		schoolMask:     schoolMask,
		spellTypeMask:  spellTypeMask,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        spellDamageProcHitMask(true, false, resisted > 0 && damage == 0, absorbed > 0 && damage == 0, false, absorbed, false),
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      s.playerGUID,
		damage:         damage,
	})
}

// procPeriodicPowerBurnTickTakenAuraTriggers is the victim-side half of the
// power-burn tick proc (SpellAuraEffects.cpp:5583-5623): the victim's own
// session runs the loop so its TAKEN_PERIODIC / TAKEN_DAMAGE auras gate; the
// trigger targets the caster. PROC_FLAG_TAKEN_DAMAGE and
// PROC_SPELL_TYPE_DAMAGE are ORed in only when damage landed, like C++.
func (s *session) procPeriodicPowerBurnTickTakenAuraTriggers(ctx context.Context, burnSpell wotlk.Spell, schoolMask uint32, casterGUID uint64, absorbed, resisted, damage uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	typeMask := procFlagTakenPeriodic
	spellTypeMask := procSpellTypeNoDmgHeal
	if damage > 0 {
		typeMask |= procFlagTakenDamage
		spellTypeMask |= procSpellTypeDamage
	}
	spellCopy := burnSpell
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:       typeMask,
		schoolMask:     schoolMask,
		spellTypeMask:  spellTypeMask,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        spellDamageProcHitMask(true, false, resisted > 0 && damage == 0, absorbed > 0 && damage == 0, false, absorbed, false),
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      casterGUID,
		damage:         damage,
	})
}

// procPeriodicHealthFunnelAuraTriggers evaluates real aura procs on the done
// side of a Health Funnel tick heal (SpellAuraEffects.cpp:5350):
// Unit::ProcSkillsAndAuras(caster, target, PROC_FLAG_DONE_PERIODIC,
// PROC_FLAG_TAKEN_PERIODIC, PROC_SPELL_TYPE_HEAL, PROC_SPELL_PHASE_HIT,
// PROC_HIT_NORMAL, nullptr, nullptr, &healInfo). No crit, no absorb, no damage
// mask on the taken side — C++ never ORs TAKEN_DAMAGE here. Runs on the
// caster's own session; offline casters skip the done side.
func (s *session) procPeriodicHealthFunnelAuraTriggers(ctx context.Context, funnelSpell wotlk.Spell, schoolMask uint32, targetGUID uint64) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spellCopy := funnelSpell
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:       procFlagDonePeriodic,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeHeal,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        procHitNormal,
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      s.playerGUID,
	})
}

// procPeriodicHealthFunnelTakenAuraTriggers is the victim-side half of the
// Health Funnel tick heal proc (SpellAuraEffects.cpp:5350): the heal target's
// own session runs the loop so its TAKEN_PERIODIC auras gate; the trigger
// targets the caster. Creature targets have no aura plumbing in Go.
func (s *session) procPeriodicHealthFunnelTakenAuraTriggers(ctx context.Context, funnelSpell wotlk.Spell, schoolMask uint32, casterGUID uint64) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spellCopy := funnelSpell
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:       procFlagTakenPeriodic,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeHeal,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        procHitNormal,
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      casterGUID,
	})
}

// procPeriodicHealTickAuraTriggers evaluates real aura procs on the done side
// of a periodic heal tick (SpellAuraEffects.cpp:5423-5433): the tail of
// AuraEffect::HandlePeriodicHealAurasTick runs Unit::ProcSkillsAndAuras(caster,
// target, PROC_FLAG_DONE_PERIODIC, PROC_FLAG_TAKEN_PERIODIC,
// PROC_SPELL_TYPE_HEAL, PROC_SPELL_PHASE_HIT, hitMask, nullptr, nullptr,
// &healInfo) where hitMask = PROC_HIT_CRITICAL on a tick crit and
// PROC_HIT_NORMAL otherwise. C++ passes no Spell, so ProcEventInfo::GetProcSpell
// is nil and the triggered-cast suppression in CanSpellTriggerProcOnEvent
// (SpellMgr.cpp:526) never engages — the tick event is deliberately NOT marked
// triggered. Runs on the caster's own session; offline casters (no session)
// skip the done side — documented delta, same as the damage-tick legs.
func (s *session) procPeriodicHealTickAuraTriggers(ctx context.Context, tickSpell wotlk.Spell, schoolMask uint32, targetGUID uint64, crit bool) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	hitMask := procHitNormal
	if crit {
		hitMask = procHitCritical
	}
	spellCopy := tickSpell
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:       procFlagDonePeriodic,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeHeal,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        hitMask,
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      s.playerGUID,
	})
}

// procPeriodicHealTickTakenAuraTriggers is the victim-side half of the
// periodic heal tick proc (SpellAuraEffects.cpp:5423-5433): the heal target's
// own session runs the loop so its TAKEN_PERIODIC auras gate; the trigger
// targets the caster. No TAKEN_DAMAGE arm — C++ ORs none on the heal path.
// Creature targets have no aura plumbing in Go.
func (s *session) procPeriodicHealTickTakenAuraTriggers(ctx context.Context, tickSpell wotlk.Spell, schoolMask uint32, casterGUID uint64, crit bool) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	hitMask := procHitNormal
	if crit {
		hitMask = procHitCritical
	}
	spellCopy := tickSpell
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:       procFlagTakenPeriodic,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeHeal,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        hitMask,
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      casterGUID,
	})
}

// procPeriodicLeechSelfHealAuraTriggers fires both legs of the
// PERIODIC_LEECH self-heal proc (SpellAuraEffects.cpp:5316-5320): the tail of
// AuraEffect::HandlePeriodicHealthLeechAuraTick runs
// Unit::ProcSkillsAndAuras(caster, caster, PROC_FLAG_DONE_PERIODIC,
// PROC_FLAG_TAKEN_PERIODIC, PROC_SPELL_TYPE_HEAL, PROC_SPELL_PHASE_HIT,
// hitMask, nullptr, nullptr, &healInfo) — both legs evaluate on the caster's
// own auras with the caster itself as trigger target and attacker. C++ fires
// it unconditionally of the healed amount (no heal==0 gate); the caller
// carries the unknown-spell gate like the rest of the tick's proc legs. The
// hit mask reuses the damage half's in C++ (absorb/resist bits included),
// so Go builds the same mask the damage-tick legs use rather than the
// crit-conditional normal/critical heal-tick mask.
func (s *session) procPeriodicLeechSelfHealAuraTriggers(ctx context.Context, leechSpell wotlk.Spell, schoolMask uint32, casterGUID uint64, crit bool, absorbed, resisted, damage uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	hitMask := spellDamageProcHitMask(true, false, resisted > 0 && damage == 0, absorbed > 0 && damage == 0, crit, absorbed, false)
	spellCopy := leechSpell
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:       procFlagDonePeriodic,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeHeal,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        hitMask,
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      s.playerGUID,
	})
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:       procFlagTakenPeriodic,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeHeal,
		spellPhaseMask: procSpellPhaseHit,
		hitMask:        hitMask,
		triggered:      false,
		eventSpell:     &spellCopy,
		actorGUID:      casterGUID,
	})
}

// procSpellReflectTakenAuraTriggers fires the reflector-side proc for a
// reflected spell: ProcReflectDelayed (Spell.cpp:2069-2090, scheduled at
// Spell.cpp:2181) runs Unit::ProcSkillsAndAuras(caster, reflector,
// PROC_FLAG_NONE, PROC_FLAG_TAKEN_SPELL_MAGIC_DMG_CLASS_NEG |
// PROC_FLAG_TAKEN_SPELL_NONE_DMG_CLASS_NEG, PROC_SPELL_TYPE_DAMAGE |
// PROC_SPELL_TYPE_NO_DMG_HEAL, PROC_SPELL_PHASE_NONE, PROC_HIT_REFLECT) at
// outbound-missile arrival. The actor mask is NONE so only the reflector's
// taken-side auras evaluate, carrying the REFLECT hit bit. Runs on the
// reflector's session so its own auras gate; the trigger resolves against
// the original caster, and the triggered state is captured from the
// reflect-causing cast (Spell::IsTriggered, Spell.cpp:7501-7504).
func (s *session) procSpellReflectTakenAuraTriggers(ctx context.Context, casterGUID uint64, spell wotlk.Spell, triggered bool) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	s.procAuraTriggerLoop(ctx, casterGUID, procEventInfo{
		typeMask:       procFlagTakenSpellMagicDmgClassNeg | procFlagTakenSpellNoneDmgClassNeg,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeDamage | procSpellTypeNoDmgHeal,
		spellPhaseMask: procSpellPhaseNone,
		hitMask:        procHitReflect,
		triggered:      triggered,
		eventSpell:     &spellCopy,
		actorGUID:      casterGUID,
	})
}

// procSpellHealAuraTriggers evaluates real aura procs on the done side of a
// direct heal: the heal arm of Unit::ProcDamageAndSpellFor via
// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2493-2513, 2581-2586).
// The event mirrors C++ exactly: the spell type is PROC_SPELL_TYPE_HEAL with
// PROC_SPELL_PHASE_HIT, crits carry PROC_HIT_CRITICAL and other heals
// PROC_HIT_NORMAL (Spell.cpp:2497-2507), and the type mask comes from the
// heal positivity fallback. Spells with SPELL_ATTR3_CANT_TRIGGER_PROC never
// reach the loop (Spell.cpp:2440), and a zero heal takes C++'s no-damage
// arm (PROC_SPELL_TYPE_NO_DMG_HEAL, Spell.cpp:2563-2579), not the heal arm.
// The event carries the casting spell and the triggered state
// (Spell::IsTriggered, Spell.cpp:7501-7504) so the
// CanSpellTriggerProcOnEvent mana-cost, spell-family, and triggered-cast
// gates engage exactly. The trigger spell targets the heal target.
func (s *session) procSpellHealAuraTriggers(ctx context.Context, targetGUID uint64, spellID uint32, heal uint32, effectiveHeal uint32, crit bool) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	if heal == 0 {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	typeMask := spellHealProcTypeMask(spell)
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	hitMask := uint32(procHitNormal)
	if crit {
		hitMask = procHitCritical
	}
	// Spell::m_hitMask (Spell.cpp:2506-2509): heal crits OR into the same
	// per-target mask the FINISH/CAST phase events read, so the heal arm
	// accumulates like the damage arm.
	s.castProcHitMask |= hitMask
	spellCopy := spell
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeHeal,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              hitMask,
		triggered:            s.triggeredNoProcEvents > 0,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: s.castTriggerAuraSpell,
		actorGUID:            s.playerGUID,
		heal:                 heal,
		effectiveHeal:        effectiveHeal,
	})
}

// procSpellHealTakenAuraTriggers evaluates real aura procs on the taken side
// of a direct heal: the victim-side half of Unit::ProcDamageAndSpellFor via
// Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2462-2473, 2581-2586).
// The event mirrors the done-side heal event exactly (PROC_SPELL_TYPE_HEAL,
// PROC_SPELL_PHASE_HIT, crit -> PROC_HIT_CRITICAL else PROC_HIT_NORMAL, the
// casting spell, and the triggered state) but the type mask is the taken-side
// positivity fallback, so the heal target's TAKEN_SPELL_*_DMG_CLASS_POS auras
// gate against it. Runs on the target's session so its own auras gate; the
// trigger spell targets the healer. Spells with SPELL_ATTR3_CANT_TRIGGER_PROC
// never reach the loop (Spell.cpp:2440), and a zero heal takes C++'s
// no-damage arm (PROC_SPELL_TYPE_NO_DMG_HEAL, Spell.cpp:2563-2579), not the
// heal arm. The triggered state and the triggering-aura attribution come from
// the caster's cast, not the victim's session, matching Spell::IsTriggered
// and Spell::m_triggeredByAuraSpell on the shared spell (Spell.cpp:3068).
func (s *session) procSpellHealTakenAuraTriggers(ctx context.Context, healerGUID uint64, spellID uint32, heal uint32, effectiveHeal uint32, crit bool, casterTriggered bool, triggerAuraSpell uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	if heal == 0 {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	typeMask := spellHealTakenProcTypeMask(spell)
	if typeMask == procFlagNone {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	hitMask := uint32(procHitNormal)
	if crit {
		hitMask = procHitCritical
	}
	spellCopy := spell
	s.procAuraTriggerLoop(ctx, healerGUID, procEventInfo{
		typeMask:             typeMask,
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeHeal,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              hitMask,
		triggered:            casterTriggered,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: triggerAuraSpell,
		actorGUID:            healerGUID,
		heal:                 heal,
		effectiveHeal:        effectiveHeal,
	})
}

// meleeOutcomeProcHitMask mirrors the DamageInfo constructor's hit-mask
// derivation (Unit.cpp:130-180): the victim-state arms (immune, full
// block), the absorb bits from HitInfo, the block bit from the blocked
// amount, and the damageNullified suppression of the normal/critical bit
// when the damage was fully absorbed, fully resisted, immuned, or fully
// blocked. Block, crushing, and glancing blows count as normal hits; only
// crits set the critical bit. MeleeHitImmune is a Go-side outcome for the
// immune early-return (CalculateMeleeDamage leaves HitOutCome at
// MELEE_HIT_EVADE, Unit.cpp:1178/1213-1220), so it carries the evade bit
// alongside immune, exactly as the C++ ctor does.
func meleeOutcomeProcHitMask(outcome protocol.MeleeHitOutcome, hitInfo uint32, targetState uint8, blocked uint32) uint32 {
	hitMask := procHitNone
	switch targetState {
	case protocol.VictimStateIsImmune:
		hitMask |= procHitImmune
	case protocol.VictimStateBlocks:
		hitMask |= procHitFullBlock
	}
	if hitInfo&(protocol.HitInfoPartialAbsorb|protocol.HitInfoFullAbsorb) != 0 {
		hitMask |= procHitAbsorb
	}
	if hitInfo&protocol.HitInfoFullResist != 0 {
		hitMask |= procHitFullResist
	}
	if blocked > 0 {
		hitMask |= procHitBlock
	}
	damageNullified := hitInfo&(protocol.HitInfoFullAbsorb|protocol.HitInfoFullResist) != 0 ||
		hitMask&(procHitImmune|procHitFullBlock) != 0
	switch outcome {
	case protocol.MeleeHitMiss:
		hitMask |= procHitMiss
	case protocol.MeleeHitDodge:
		hitMask |= procHitDodge
	case protocol.MeleeHitParry:
		hitMask |= procHitParry
	case protocol.MeleeHitEvade, protocol.MeleeHitImmune:
		hitMask |= procHitEvade
	case protocol.MeleeHitCrit:
		if !damageNullified {
			hitMask |= procHitCritical
		}
	case protocol.MeleeHitNormal, protocol.MeleeHitBlock, protocol.MeleeHitGlancing, protocol.MeleeHitCrushing:
		if !damageNullified {
			hitMask |= procHitNormal
		}
	}
	return hitMask
}

// rangedAutoProcHitMask derives the proc hit mask for a ranged auto attack.
// C++ routes ranged auto-shot through the spell arm, not the melee DamageInfo
// ctor: Spell::TargetInfo::DoDamageAndTriggers (Spell.cpp:2527-2531) sets
// hitMask = PROC_HIT_IMMUNE outright on damage immunity, and createProcHitMask
// (Unit.cpp:10206-10209) maps SPELL_MISS_IMMUNE/IMMUNE2 to PROC_HIT_IMMUNE
// alone — the evade bit that accompanies melee immunity (the C++ melee
// early-return leaves HitOutCome at MELEE_HIT_EVADE) never appears. All other
// outcomes follow the melee ctor via meleeOutcomeProcHitMask.
func rangedAutoProcHitMask(outcome protocol.MeleeHitOutcome, hitInfo uint32, targetState uint8, blocked uint32) uint32 {
	if outcome == protocol.MeleeHitImmune {
		return procHitImmune
	}
	return meleeOutcomeProcHitMask(outcome, hitInfo, targetState, blocked)
}

// rangedAutoProcHitState derives the DamageInfo-style mask inputs for a
// ranged auto attack from the values the ranged path tracks. Absorb bits
// come from the absorbed amount (full absorb when nothing of the damage
// remains, the same absorbed > 0 && damage == 0 determination the spell
// path uses); the immune outcome maps to the immune target state. The
// ranged path rolls melee-style outcomes; the mask itself is derived by
// rangedAutoProcHitMask (spell-arm semantics) rather than the melee ctor.
func rangedAutoProcHitState(outcome protocol.MeleeHitOutcome, absorbed, blocked, damage uint32) (uint32, uint8) {
	var hitInfo uint32
	if absorbed > 0 {
		hitInfo |= protocol.HitInfoPartialAbsorb
		if damage == 0 {
			hitInfo |= protocol.HitInfoFullAbsorb
		}
	}
	targetState := uint8(protocol.VictimStateHit)
	if outcome == protocol.MeleeHitImmune {
		targetState = protocol.VictimStateIsImmune
	}
	return hitInfo, targetState
}

// procEventKeepsProcCharges mirrors the SPELL_ATTR6_DONT_CONSUME_PROC_CHARGES
// arm of Aura::PrepareProcToTrigger (SpellAuras.cpp:2032): when the event's
// triggering spell carries the attribute, the aura's proc charges survive
// the proc. Events without a spell (melee swings) always consume.
func procEventKeepsProcCharges(ev procEventInfo) bool {
	return ev.eventSpell != nil && ev.eventSpell.AttributesEx6&spellAttr6DontConsumeProcCharges != 0
}

// procEventHasDamageInfo reports whether the event carries a DamageInfo
// (ProcEventInfo::GetDamageInfo), the gate on the PPM arm of
// Aura::CalcProcChance (SpellAuras.cpp:2177). Go's procEventInfo has no
// damage-info pointer, so presence derives from the event shape the C++
// ProcSkillsAndAuras call sites produce: melee/ranged auto-attack and
// main/off-hand events always carry one (Unit.cpp:2169, misses included),
// spell/periodic damage events carry one at phase HIT with spell type
// DAMAGE (Spell.cpp:2584, SpellAuraEffects.cpp:5632), while heal events
// carry a HealInfo instead and cast/finish/kill events carry neither
// (Spell.cpp:3545,3777; Unit.cpp:11283-11290). A taken-damage event
// (lightwell renew) is a damage event by construction.
func procEventHasDamageInfo(ev procEventInfo) bool {
	if ev.typeMask&(autoAttackProcFlagMask|procFlagDoneMainhandAttack|procFlagDoneOffhandAttack|procFlagTakenDamage) != 0 {
		return true
	}
	return ev.spellTypeMask&procSpellTypeDamage != 0 && ev.spellPhaseMask&procSpellPhaseHit != 0
}

// rollAuraProcChance mirrors Aura::CalcProcChance (SpellAuras.cpp:2164-2190):
// the entry Chance, replaced by the PPM percent on damage events when the
// entry carries ProcsPerMinute (speed = the caster's attack time for the
// damage's attack type), then SPELLMOD_CHANCE_OF_SUCCESS over the result
// (floored PPM percent included), then the over-60 level reduction. The
// session is the aura holder; for self-cast auras holder and caster
// coincide, and the caster!=holder spell-mod/speed delta is pre-existing.
func (s *session) rollAuraProcChance(entry spellProcEntry, auraSpell wotlk.Spell, ev procEventInfo) bool {
	chance := float64(entry.Chance)
	if s != nil && s.player != nil {
		if entry.ProcsPerMinute != 0 && procEventHasDamageInfo(ev) {
			chance = ppmChancePercent(s, auraSpell, entry.ProcsPerMinute, s.weaponAttackTime(ev.attackType))
		}
		chance = s.applySpellModFloat(auraSpell, spellModChanceOfSuccess, chance)
		if entry.AttributesMask&procAttrReduceProc60 != 0 && s.player.Level > 60 {
			chance = math.Max(0, (1-float64(s.player.Level-60)/30)*chance)
		}
	}
	return rollChancePercent(chance)
}

// rollCreatureProcChanceEv mirrors Aura::CalcProcChance
// (SpellAuras.cpp:2164-2190) for the creature proc path: the entry
// Chance, replaced by the PPM percent on damage events when the entry
// carries ProcsPerMinute (speed = the aura caster's attack time for the
// damage's attack type: a player caster's session times, else the
// creature motion's base/ranged times — creatures carry no offhand
// attack-time field, so OFF_ATTACK reads the base time), folded through
// the aura caster's spell-mod owner (SPELLMOD_CHANCE_OF_SUCCESS,
// SpellAuras.cpp:2181 via WorldObject::GetSpellModOwner,
// Object.cpp:2246-2261): a true pet's aura caster resolves to the owner
// player's session, a player caster to its own session, a wild
// creature's caster to nil and the roll stays plain. The REDUCE_PROC_60
// arm reads the event actor's level (SpellAuras.cpp:2185), which this
// path does not thread, so it stays unapplied here.
func (s *Server) rollCreatureProcChanceEv(mapID, instanceID uint32, casterGUID uint64, entry spellProcEntry, auraSpell wotlk.Spell, ev procEventInfo) bool {
	chance := float64(entry.Chance)
	modOwner := s.spellModOwnerSession(mapID, instanceID, casterGUID)
	if entry.ProcsPerMinute != 0 && procEventHasDamageInfo(ev) {
		speed := uint32(2000)
		if caster := s.findSessionByGUID(casterGUID); caster != nil && caster.player != nil {
			speed = caster.weaponAttackTime(ev.attackType)
		} else if motion := s.findCreatureMotion(mapID, instanceID, casterGUID); motion != nil {
			speed = motion.AttackTime
			if ev.attackType == protocol.RangedAttack {
				speed = motion.RangedAttackTime
			}
			if speed == 0 {
				speed = 2000
			}
		}
		chance = ppmChancePercent(modOwner, auraSpell, entry.ProcsPerMinute, speed)
	}
	if modOwner != nil {
		chance = modOwner.applySpellModFloat(auraSpell, spellModChanceOfSuccess, chance)
	}
	return rollChancePercent(chance)
}

// rollCreatureProcChance is the ev-less form of rollCreatureProcChanceEv
// kept for the boss_ai.go creature loop, which does not thread its
// procEventInfo into the roll: without the event the PPM arm cannot
// engage (damageInfo presence and attack type unknown), so PPM entries
// roll their Chance (0 when the row set only ProcsPerMinute) until that
// caller passes ev.
func (s *Server) rollCreatureProcChance(mapID, instanceID uint32, casterGUID uint64, entry spellProcEntry, auraSpell wotlk.Spell) bool {
	return s.rollCreatureProcChanceEv(mapID, instanceID, casterGUID, entry, auraSpell, procEventInfo{})
}

// procAuraTriggers evaluates real aura procs on a melee hit: the done-side
// half of Unit::ProcDamageAndSpellFor's aura loop (Unit.cpp:10355-10380 via
// TriggerAurasProcOnEvent). The trigger spell targets the victim.
func (s *session) procAuraTriggers(ctx context.Context, target combatTarget, attType protocol.WeaponAttackType, outcome protocol.MeleeHitOutcome, hitInfo uint32, targetState uint8, blocked, damage uint32) {
	typeMask := procFlagDoneMeleeAutoAttack | procFlagDoneMainhandAttack
	if attType == protocol.OffAttack {
		typeMask = procFlagDoneMeleeAutoAttack | procFlagDoneOffhandAttack
	}
	s.procAuraTriggerLoop(ctx, target.GUID, procEventInfo{
		typeMask:       typeMask,
		schoolMask:     spellSchoolMaskNormal,
		spellTypeMask:  procSpellTypeNone,
		spellPhaseMask: procSpellPhaseNone,
		hitMask:        meleeOutcomeProcHitMask(outcome, hitInfo, targetState, blocked),
		actorGUID:      s.playerGUID,
		damage:         damage,
		attackType:     attType,
	})
}

// procKillAuraTriggers evaluates the kill/death proc legs of Unit::Kill
// (Unit.cpp:11257-11272): the KILL leg on the killer/owner side and the
// KILLED/DEATH legs on the victim side. C++ passes PROC_SPELL_TYPE_MASK_ALL,
// PROC_SPELL_PHASE_NONE, PROC_HIT_NONE, no spell, and no school mask — the
// generated proc model already carries the matching early-exit for
// kill-flagged events (canSpellTriggerProcOnEvent), so the school and
// triggered-suppression gates are bypassed exactly as in C++.
// triggerTargetGUID is the kill victim for the killer's KILL event and the
// killer for the victim's KILLED event; the DEATH event targets the victim
// itself (ProcSkillsAndAuras(victim, victim, NONE, DEATH)). actorGUID follows
// the damage-path convention: the aura owner's GUID on the done side, the
// attacker's on the taken side. xpOrHonorTarget carries the
// Player::isHonorOrXPTarget verdict (Player.cpp:24064) for the event's action
// target — the C++ gate (SpellMgr.cpp:508-511) engages only for player
// actors, which the shared gate derives from actorGUID.
func (s *session) procKillAuraTriggers(ctx context.Context, triggerTargetGUID uint64, actorGUID uint64, typeMask uint32, xpOrHonorTarget bool) {
	s.procAuraTriggerLoop(ctx, triggerTargetGUID, procEventInfo{
		typeMask:        typeMask,
		schoolMask:      0,
		spellTypeMask:   procSpellTypeMaskAll,
		spellPhaseMask:  procSpellPhaseNone,
		hitMask:         procHitNone,
		xpOrHonorTarget: xpOrHonorTarget,
		actorGUID:       actorGUID,
	})
}

// procVictimAuraTriggers evaluates real aura procs on the taken side of a
// melee hit: the victim-side half of Unit::ProcDamageAndSpellFor's aura loop
// (Unit.cpp:1194-1198 — ProcVictim = PROC_FLAG_TAKEN_MELEE_AUTO_ATTACK for
// BASE_ATTACK and OFF_ATTACK, with no mainhand/offhand arm on the victim
// side; Unit.cpp:10385-10448 TriggerAurasProcOnEvent). The trigger spell
// targets the attacker.
// takenMeleeTypeMask is the victim flag set of a melee auto-attack
// (Unit::DealMeleeDamage, Unit.cpp:1427-1431): the auto-attack flag
// always, plus PROC_FLAG_TAKEN_DAMAGE when the hit dealt damage — a
// miss deals none and carries no damage flag. The spell-hit taken
// sites already OR the flag in; the melee sites did not, so a
// taken-damage-only entry (e.g. the lightwell renew spell_proc row)
// never fired on melee.
func takenMeleeTypeMask(damage uint32) uint32 {
	mask := procFlagTakenMeleeAutoAttack
	if damage > 0 {
		mask |= procFlagTakenDamage
	}
	return mask
}

func (s *session) procVictimAuraTriggers(ctx context.Context, attackerGUID uint64, outcome protocol.MeleeHitOutcome, hitInfo uint32, targetState uint8, blocked, damage uint32) {
	s.procAuraTriggerLoop(ctx, attackerGUID, procEventInfo{
		typeMask:       takenMeleeTypeMask(damage),
		schoolMask:     spellSchoolMaskNormal,
		spellTypeMask:  procSpellTypeNone,
		spellPhaseMask: procSpellPhaseNone,
		hitMask:        meleeOutcomeProcHitMask(outcome, hitInfo, targetState, blocked),
		actorGUID:      attackerGUID,
		damage:         damage,
	})
}

// procRangedAutoAttackAuraTriggers evaluates real aura procs on the done side
// of a ranged auto attack (Auto Shot / Shoot): the spell-damage arm of
// Unit::ProcDamageAndSpellFor via Spell::TargetInfo::DoDamageAndTriggers
// (Spell.cpp:2427-2540) with m_procAttacker = DONE_RANGED_AUTO_ATTACK from
// Spell::prepareDataForTriggerSystem (Spell.cpp:2018-2034). The event carries
// the auto-shot spell and the triggered state (Spell::IsTriggered,
// Spell.cpp:7501-7504), so the CanSpellTriggerProcOnEvent mana-cost,
// spell-family, and triggered-cast gates engage exactly; the hit mask follows
// the spell arm via rangedAutoProcHitMask (IMMUNE alone on immunity, never
// the melee ctor's evade bit). Spells with SPELL_ATTR3_CANT_TRIGGER_PROC never
// reach the loop (Spell.cpp:2441). The trigger spell targets the victim.
func (s *session) procRangedAutoAttackAuraTriggers(ctx context.Context, targetGUID uint64, spellID uint32, outcome protocol.MeleeHitOutcome, absorbed, blocked, damage uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	if spell.AttributesEx3&spellAttr3CantTriggerProc != 0 {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	spellCopy := spell
	hitInfo, targetState := rangedAutoProcHitState(outcome, absorbed, blocked, damage)
	s.procAuraTriggerLoop(ctx, targetGUID, procEventInfo{
		typeMask:             spellDamageProcTypeMask(spell),
		schoolMask:           schoolMask,
		spellTypeMask:        procSpellTypeDamage,
		spellPhaseMask:       procSpellPhaseHit,
		hitMask:              rangedAutoProcHitMask(outcome, hitInfo, targetState, blocked),
		triggered:            s.triggeredNoProcEvents > 0,
		eventSpell:           &spellCopy,
		triggeredByAuraSpell: s.castTriggerAuraSpell,
		actorGUID:            s.playerGUID,
		damage:               damage,
		attackType:           protocol.RangedAttack,
	})
}

// procRangedVictimAuraTriggers evaluates real aura procs on the taken side of
// a ranged auto attack (Spell.cpp:2020/2032 — ProcVictim =
// PROC_FLAG_TAKEN_RANGED_AUTO_ATTACK, with no mainhand/offhand arm on the
// victim side; the damage arm of DoDamageAndTriggers ORs
// PROC_FLAG_TAKEN_DAMAGE, Spell.cpp:2545). The event carries the auto-shot
// spell's school mask, matching the damage event's school on both sides of
// DoDamageAndTriggers. The trigger spell targets the attacker.
func (s *session) procRangedVictimAuraTriggers(ctx context.Context, attackerGUID uint64, spellID uint32, outcome protocol.MeleeHitOutcome, absorbed, blocked, damage uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	schoolMask := spell.SchoolMask
	if schoolMask == 0 {
		schoolMask = 1
	}
	hitInfo, targetState := rangedAutoProcHitState(outcome, absorbed, blocked, damage)
	s.procAuraTriggerLoop(ctx, attackerGUID, procEventInfo{
		typeMask:       procFlagTakenRangedAutoAttack | procFlagTakenDamage,
		schoolMask:     schoolMask,
		spellTypeMask:  procSpellTypeNone,
		spellPhaseMask: procSpellPhaseNone,
		hitMask:        rangedAutoProcHitMask(outcome, hitInfo, targetState, blocked),
		actorGUID:      attackerGUID,
		damage:         damage,
		attackType:     protocol.RangedAttack,
	})
}

// checkEffectProc mirrors AuraEffect::CheckEffectProc
// (SpellAuraEffects.cpp:933-999): per-effect conditions that must hold for
// the effect to join the proc effect mask. AuraScript check handlers have no
// Go model and are treated as passing. SPELL_AURA_MOD_SPELL_CRIT_CHANCE's
// no-crit arm is unmodeled by design: that aura type never enters Go's proc
// pipeline (isProcTriggerAuraType), and in C++ its HandleProc does nothing
// anyway (default arm).
// checkEffectProcGates is the shared body of AuraEffect::CheckEffectProc
// (SpellAuraEffects.cpp:835-1043) behind the session and creature twins.
// extraAttacks is the aura target's banked extra-attack counter (player
// sessions bank it; creatures bank it on creatureMotion.extraAttacks via
// creatureEffectAddExtraAttacks).
func checkEffectProcGates(srv *Server, extraAttacks uint32, aura *activeAura, eff *wotlk.SpellEffect, ev procEventInfo) bool {
	if aura == nil || eff == nil {
		return false
	}
	switch eff.Aura {
	case spellAuraModConfuse, spellAuraModFear, spellAuraModStun, spellAuraModRoot, spellAuraTransform:
		// CC auras only proc on damaging events; the aura's own damage at
		// apply time (duration untouched) never breaks it.
		if ev.damage == 0 {
			return false
		}
		if ev.eventSpell != nil && ev.eventSpell.ID == aura.SpellID && aura.RemainingMs == aura.DurationMs {
			return false
		}
	case spellAuraMechanicImmunity, spellAuraModMechanicResistance:
		// compare mechanic
		if ev.eventSpell == nil || int32(ev.eventSpell.Mechanic) != eff.MiscValue {
			return false
		}
	case spellAuraCastingSpeedNotStack:
		// skip melee hits and instant cast spells
		if ev.eventSpell == nil {
			return false
		}
		castTime := int32(0)
		if srv != nil && srv.Data != nil {
			if ct, _, err := srv.Data.SpellCastTime(ev.eventSpell.ID); err == nil {
				castTime = ct
			}
		}
		if castTime == 0 {
			return false
		}
	case spellAuraModDamageFromCaster:
		// Compare casters
		if aura.CasterGUID != ev.actorGUID {
			return false
		}
	case spellAuraModPowerCostSchool, spellAuraModPowerCostSchoolPct:
		// Skip melee hits and spells with wrong school or zero cost
		if ev.eventSpell == nil || (ev.eventSpell.ManaCost == 0 && ev.eventSpell.ManaCostPct == 0) ||
			ev.eventSpell.SchoolMask&uint32(eff.MiscValue) == 0 {
			return false
		}
	case spellAuraReflectSpellsSchool:
		// Skip melee hits and spells with wrong school
		if ev.eventSpell == nil || ev.eventSpell.SchoolMask&uint32(eff.MiscValue) == 0 {
			return false
		}
	case spellAuraModSpellCritChance:
		// Skip spells that can't crit (SpellAuraEffects.cpp:1023-1026);
		// melee events carry no spell, so they never pass this arm.
		if ev.eventSpell == nil || ev.eventSpell.AttributesCu&spellAttr0CuCanCrit == 0 {
			return false
		}
	case spellAuraProcTriggerSpell, spellAuraProcTriggerSpellWithValue:
		// C++ AuraEffect::CheckEffectProc (SpellAuraEffects.cpp:978-984):
		// don't proc extra attacks while the aura target is already
		// processing an extra-attack spell (Unit::m_extraAttacks non-zero).
		// The session loop evaluates the session player's own auras, so it
		// passes the player's banked counter; the creature loop passes the
		// motion's bank the same way.
		if eff.TriggerSpell != 0 && extraAttacks != 0 && srv != nil && srv.Data != nil {
			if trig, found, err := srv.Data.Spell(eff.TriggerSpell); err == nil && found &&
				spellHasEffect(trig, spellEffectAddExtraAttacks) {
				return false
			}
		}
	default:
	}
	return true
}

// checkEffectProc delegates the session's AuraEffect::CheckEffectProc gate
// to the shared body with the player's banked extra-attack counter.
func (s *session) checkEffectProc(aura *activeAura, eff *wotlk.SpellEffect, ev procEventInfo) bool {
	var extraAttacks uint32
	var srv *Server
	if s != nil {
		extraAttacks = s.extraAttacks
		srv = s.server
	}
	return checkEffectProcGates(srv, extraAttacks, aura, eff, ev)
}

// checkCreatureEffectProc is the creature-proc twin of
// session.checkEffectProc (AuraEffect::CheckEffectProc,
// SpellAuraEffects.cpp:835-1043): the shared gates with the aura
// target's banked extra-attack counter — the loop iterates auras on m,
// so the target is m and the bank reads through creatureExtraAttacks.
func (s *Server) checkCreatureEffectProc(m *creatureMotion, aura *activeAura, eff *wotlk.SpellEffect, ev procEventInfo) bool {
	return checkEffectProcGates(s, s.creatureExtraAttacks(m), aura, eff, ev)
}

// procAuraTriggerLoop runs one aura-proc pass over the player's active auras:
// each aura with a spell_proc entry runs the
// CanSpellTriggerProcOnEvent gate against the event; on pass, the chance roll
// fires each eligible aura effect's trigger spell on triggerTargetGUID
// (Aura::TriggerProcOnEvent, SpellAuras.cpp:2192-2212, calls
// AuraEffect::HandleProc per effect in the proc effect mask,
// SpellAuraEffects.cpp:1010-1043). The modOwner arm of
// Unit::TriggerAurasProcOnEvent (Unit.cpp:10395-10408) — "needed for example
// for Cobra Strikes, pet does the attack, but aura is on owner" — runs as
// procAuraTriggerLoopFiltered from the pet spell proc sites
// (firePetModOwnerAuraProcs, pet_combat.go): only the owner's auras
// registered on the triggering cast's applied-mods registry join the
// triggering set, evaluated against the same event. Pet melee/kill events
// carry no spell, so the arm's spell != nil gate keeps them out there.
func (s *session) procAuraTriggerLoop(ctx context.Context, triggerTargetGUID uint64, ev procEventInfo) {
	s.procAuraTriggerLoopFiltered(ctx, triggerTargetGUID, ev, nil)
}

// procAuraTriggerLoopFiltered is procAuraTriggerLoop over a filtered aura
// set: a nil filter evaluates every active aura, a non-nil filter keeps
// only the auras it accepts (the mod-owner arm's registry join).
func (s *session) procAuraTriggerLoopFiltered(ctx context.Context, triggerTargetGUID uint64, ev procEventInfo, filter func(*activeAura) bool) {
	if s == nil || s.player == nil || len(s.activeAuras) == 0 {
		return
	}
	// Unit::TriggerAurasProcOnEvent (Unit.cpp:10424-10428): when the
	// triggering spell disallows proc events (Spell::IsProcDisabled —
	// every Go triggered direct cast carries
	// TRIGGERED_DISALLOW_PROC_EVENTS, SpellDefines.h:146), the evaluated
	// unit cannot proc again for the whole evaluation (Unit::CanProc,
	// Unit.h:1609) — the same-unit recursion guard Spell::DoDamageAndTriggers
	// consults per hit target (Spell.cpp:2441).
	if ev.triggered {
		s.procDeep++
		defer func() { s.procDeep-- }()
	}
	auras := make([]*activeAura, 0, len(s.activeAuras))
	for _, aura := range s.activeAuras {
		if filter != nil && !filter(aura) {
			continue
		}
		auras = append(auras, aura)
	}
	// GetProcAurasTriggeredOnEvent (Unit.cpp:10354-10383) walks
	// GetAppliedAuras(), an AuraApplicationMap multimap keyed by spell
	// id — ascending spell-id order, not Go map order.
	sort.Slice(auras, func(i, j int) bool { return auras[i].SpellID < auras[j].SpellID })
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		entry, auraSpell, ok := s.spellProcEntryFor(aura.SpellID)
		if !ok {
			continue
		}
		// Aura::GetProcEffectMask (SpellAuras.cpp:2055-2057): an aura never
		// procs from a spell its own trigger fired
		// (Spell::IsTriggeredByAura, Spell.h:544) — the recursion
		// terminator for triggered-proc chains. Placed before the charge
		// check, matching C++ order (PrepareProcToTrigger runs only after
		// GetProcEffectMask passes).
		if ev.eventSpell != nil && ev.triggeredByAuraSpell != 0 && ev.triggeredByAuraSpell == auraSpell.ID {
			continue
		}
		// Aura::GetProcEffectMask (SpellAuras.cpp:2078) gates on
		// IsUsingCharges, not the proc entry: SetCharges(0) clears
		// m_isUsingCharges and the aura procs freely again.
		if hitTriggerAuraUsingCharges(aura) && aura.RemainingCharges == 0 {
			continue
		}
		// C++ Aura::GetProcEffectMask (SpellAuras.cpp:2089-2091): a proc on
		// cooldown (Aura::IsProcOnCooldown, SpellAuras.cpp:2010-2013,
		// m_procCooldown > now) gates before the chance roll, per aura —
		// "cooldowns should be added to the whole aura" (SpellAuras.cpp:2042).
		if time.Now().Before(aura.ProcCooldownUntil) {
			continue
		}
		// C++ Aura::GetProcEffectMask (SpellAuras.cpp:2082-2086): a
		// charge-using aura with PROC_ATTR_REQ_SPELLMOD only procs when the
		// triggering spell's applied-mods registry holds the aura. The Go
		// registry is the innermost live taking context of the cast whose
		// phase is firing this event (each Go cast opens its own context,
		// matching the per-Spell m_appliedMods; nested triggered casts see
		// their own). With no proc spell or no live window the check fails,
		// matching an empty m_appliedMods. Documented delta: delayed-phase
		// events run in the arrival closure's fresh registry, so a
		// REQ_SPELLMOD aura whose mods were applied at cast time does not
		// fire there — C++ keeps the same Spell object across the phases.
		if entry.AttributesMask&procAttrReqSpellmod != 0 {
			if ev.eventSpell == nil {
				continue
			}
			if !s.spellModTakingApplied(s.spellModTakingCurrent(), aura) {
				continue
			}
		}
		if !canSpellTriggerProcOnEvent(entry, ev, auraSpell.AttributesEx3&spellAttr3CanProcWithTriggered != 0) {
			continue
		}
		// spell_dk_advantage_t10_4p::CheckProc (spell_dk.cpp:209-252):
		// the T10 4P gate runs before the chance roll, like the C++
		// CheckProc in GetProcEffectMask.
		if auraSpell.ID == 70656 && !s.advantageT10ProcAllowed(ev) {
			continue
		}
		// spell_warr_retaliation::CheckProc (spell_warrior.cpp:821-826):
		// the front-arc / not-stunned gate runs before the chance roll,
		// like the C++ CheckProc in GetProcEffectMask (70656 precedent
		// above). DORMANT until Spell.dbc ships the 20230 proc entry.
		if auraSpell.ID == 20230 && !s.retaliationProcAllowed(ctx, ev) {
			continue
		}
		// spell_warr_t3_prot_8p_bonus::CheckProc
		// (spell_warrior.cpp:1064-1076): the below-20% gate runs before
		// the chance roll, like the C++ CheckProc in GetProcEffectMask
		// (70656 precedent above). DORMANT until Spell.dbc ships the
		// 28845 proc entry.
		if auraSpell.ID == 28845 && !s.cheatDeathProcAllowed(ctx, ev, triggerTargetGUID) {
			continue
		}
		// spell_dk_hungering_cold::CheckProc (spell_dk.cpp:1371-1379):
		// the disease-dispel gate runs before the chance roll, like the
		// C++ CheckProc in GetProcEffectMask (70656 precedent above).
		if auraSpell.ID == 51209 && !s.hungeringColdProcAllowed(ev) {
			continue
		}
		// spell_dk_improved_blood_presence_triggered::CheckProc
		// (spell_dk.cpp:1512-1517): only a player actor procs the
		// heal; a creature or pet dealing the damage never fires it.
		if auraSpell.ID == 63611 && !procActorIsPlayerGUID(ev.actorGUID) {
			continue
		}
		// spell_hun_glyph_of_arcane_shot::CheckProc
		// (spell_hunter.cpp:430-451): the glyph only procs when the
		// proc target carries a sting cast by the holder (Serpent,
		// Viper, Scorpid, Wyvern: hunter family, flags 0xC000/0x1080).
		// The gate runs before the chance roll, like the C++ CheckProc
		// in GetProcEffectMask (70656 precedent above).
		if auraSpell.ID == 56841 && !s.glyphOfArcaneShotProcAllowed(triggerTargetGUID, s.playerGUID) {
			continue
		}
		// spell_hun_roar_of_sacrifice::CheckProc
		// (spell_hunter.cpp:1279-1292): the proc only fires on damage
		// events whose school matches the EFFECT_1 MiscValue mask, with
		// a live aura caster. The damage-info null leg rides the
		// ev.damage == 0 proxy (the CC-aura gate in
		// checkEffectProcGates uses the same proxy); the school mask is
		// the proc event's, the MiscValue the DBC effect-1 value.
		// Placed before the chance roll, like the C++ CheckProc in
		// GetProcEffectMask (70656 precedent above).
		if auraSpell.ID == 53480 && !s.roarOfSacrificeProcAllowed(aura, auraSpell, ev) {
			continue
		}
		// spell_hun_lock_and_load::CheckProc/CheckTrapProc/
		// CheckPeriodicProc (spell_hunter.cpp:759-790): the marker,
		// trap-school and periodic legs plus their per-effect rolls
		// live in lockAndLoadProcAllowed above — the ev6 hook carries
		// no type mask or proc spell, so the Lua handler cannot tell
		// the legs apart. Placed before the chance roll, like the
		// C++ checks in GetProcEffectMask (roar precedent above).
		if auraSpell.ID == 56342 && !s.lockAndLoadProcAllowed(aura, auraSpell, ev) {
			continue
		}
		// spell_hun_t9_4p_bonus::CheckProc (spell_hunter.cpp:1591-1596):
		// the T9 4P bonus only procs when the actor is a player with a
		// pet out. The gate runs before the chance roll, like the C++
		// CheckProc in GetProcEffectMask (70656 precedent above).
		if auraSpell.ID == 67151 && !(procActorIsPlayerGUID(ev.actorGUID) && s.player != nil && s.player.PetGUID != 0) {
			continue
		}
		// spell_item_zandalarian_charm::CheckProc
		// (spell_item.cpp:4124-4131): the charm only procs on a
		// triggering spell other than itself (24658); a proc event
		// with no spell info never procs. The gate runs before the
		// chance roll, like the C++ CheckProc in GetProcEffectMask
		// (70656 precedent above).
		if auraSpell.ID == 24658 && (ev.eventSpell == nil || ev.eventSpell.ID == 24658) {
			continue
		}
		// spell_item_zandalarian_charm::CheckProc, Restless Strength
		// twin (spell_item.cpp:4124-4131, registered
		// spell_item.cpp:4414 with stack aura 24662): the charm only
		// procs on a triggering spell other than itself (24661); a
		// proc event with no spell info never procs.
		if auraSpell.ID == 24661 && (ev.eventSpell == nil || ev.eventSpell.ID == 24661) {
			continue
		}
		// spell_mage_burning_determination::CheckProc
		// (spell_mage.cpp:272-281): the aura only procs when the
		// triggering spell carries an interrupt or silence mechanic.
		// The gate runs before the chance roll, like the C++
		// CheckProc in GetProcEffectMask (70656 precedent above).
		// Both ranks share the loader (spell_mage.cpp:261, 1486).
		// DORMANT until Spell.dbc ships the 54747/54748 proc entries.
		if (auraSpell.ID == 54747 || auraSpell.ID == 54748) && !s.burningDeterminationProcAllowed(ev) {
			continue
		}
		// spell_mage_combustion::CheckProc (spell_mage.cpp:395-409):
		// a non-critical hit casts the Combustion proc aura (28682)
		// on the actor, triggered, and takes no charge; a critical
		// hit lets the default proc action run. The gate runs before
		// the chance roll, like the C++ CheckProc in
		// GetProcEffectMask (70656 precedent above). DORMANT until
		// Spell.dbc ships the 11129 proc entry.
		if auraSpell.ID == 11129 && !s.combustionCheckProc(ctx, ev) {
			continue
		}
		// spell_mage_focus_magic::CheckProc (spell_mage.cpp:737-741):
		// the proc only fires while the aura's caster (the mage) is
		// alive. The gate runs before the chance roll, like the C++
		// CheckProc in GetProcEffectMask (70656 precedent above).
		// DORMANT until Spell.dbc ships the 54646 proc entry.
		if auraSpell.ID == 54646 && !s.focusMagicProcAllowed(aura) {
			continue
		}
		// spell_mage_gen_extra_effects::CheckProc
		// (spell_mage.cpp:784-799): no self-target proc events (the
		// Arcane Missiles double-proc guard) and the T8 4P bonus roll
		// suppresses the proc. The gate runs before the chance roll,
		// like the C++ CheckProc in GetProcEffectMask (70656 precedent
		// above). DORMANT until Spell.dbc ships the 48108 proc entry.
		if auraSpell.ID == 48108 && !s.genExtraEffectsProcAllowed(ev, triggerTargetGUID) {
			continue
		}
		// spell_sha_windfury_weapon::CheckProc
		// (spell_shaman.cpp:2387-2435): the aura's cast item must still
		// be the equipped weapon for the swinging attack type, carrying
		// the temporary Windfury enchantment. The gate runs before the
		// chance roll, like the C++ CheckProc in GetProcEffectMask
		// (70656 precedent above). DORMANT until Spell.dbc ships the
		// 33757 proc entry.
		if auraSpell.ID == 33757 {
			if _, _, ok := s.windfuryWeaponProc(ctx, aura, ev); !ok {
				continue
			}
		}
		// C++ GetProcEffectMask/TriggerProcOnEvent (SpellAuras.cpp:2045-2129,
		// 2192-2212): the proc effect mask can hold several effects and every
		// one fires its own trigger spell — collect all eligible effects,
		// don't stop at the first.
		eligible := make([]int, 0, len(auraSpell.Effects))
		for i := range auraSpell.Effects {
			eff := &auraSpell.Effects[i]
			// A spell_proc-row entry (FromSpellProcTable) carries
			// DisableEffectsMask 0, so a non-trigger effect is
			// eligible too (GetProcEffectMask, SpellAuras.cpp:2104-2112):
			// the script's OnEffectProc is what fires for it (the
			// default leg is a TriggerSpell==0 no-op), which is how
			// lightwell renew's PERIODIC_HEAL effect procs. The
			// row-twin spells are single-effect, so the ev6 hook
			// fires once per proc — a second proc-eligible effect
			// would double-fire the handler (the hot-streak class).
			if eff.Effect == 0 || (!isProcTriggerAuraType(eff.Aura) && !entry.FromSpellProcTable) {
				continue
			}
			// SpellProcEntry::DisableEffectsMask (SpellMgr.h:259): a
			// disabled effect never procs (GetProcEffectMask,
			// SpellAuras.cpp:2104-2112).
			if entry.DisableEffectsMask&(1<<uint(i)) != 0 {
				continue
			}
			// GetProcEffectMask (SpellAuras.cpp:2104-2112) starts from
			// aurApp->GetEffectMask(): an effect the application does not
			// carry never procs (creature loop twin, boss_ai.go).
			if aura.EffectMask&(1<<uint(i)) == 0 {
				continue
			}
			if !s.checkEffectProc(aura, eff, ev) {
				continue
			}
			eligible = append(eligible, i)
		}
		if len(eligible) == 0 {
			continue
		}
		if !s.auraProcAllowed(ctx, auraSpell, ev, procActionTargetGUID(ev.actorGUID, s.playerGUID, triggerTargetGUID)) || !s.rollAuraProcChance(entry, auraSpell, ev) {
			continue
		}
		// C++ PrepareProcToTrigger (SpellAuras.cpp:2032): a charge is taken
		// only when the triggering spell is absent (melee swings carry no
		// spell info) or lacks SPELL_ATTR6_DONT_CONSUME_PROC_CHARGES.
		chargesDepleted := false
		if hitTriggerAuraUsingCharges(aura) && !procEventKeepsProcCharges(ev) {
			aura.RemainingCharges--
			chargesDepleted = aura.RemainingCharges == 0
		}
		// C++ Aura::PrepareProcToTrigger (SpellAuras.cpp:2042):
		// AddProcCooldown(now + procEntry->Cooldown) — set only after the
		// chance roll succeeded (GetProcEffectMask returned nonzero).
		if entry.CooldownMs > 0 {
			aura.ProcCooldownUntil = time.Now().Add(time.Duration(entry.CooldownMs) * time.Millisecond)
		}
		// Unit::TriggerAurasProcOnEvent (Unit.cpp:10433-10440): an aura
		// carrying SPELL_ATTR3_DISABLE_PROC elevates the no-proc guard
		// around its own trigger — a spell it casts cannot proc the same
		// unit's auras again (Unit::CanProc, Unit.h:1609).
		disableProc := auraSpell.AttributesEx3&spellAttr3DisableProc != 0
		if disableProc {
			s.procDeep++
		}
		for _, i := range eligible {
			eff := &auraSpell.Effects[i]
			// AuraScript OnEffectProc (AuraEventOnProc, lua_aura.go):
			// fires per eligible effect after the gates and the charge
			// consume, before the default leg; a true return is
			// PreventDefaultAction and skips that leg for this effect.
			// The HasHook gate keeps the aura/actor object builds out
			// of the hot path when no handler is registered.
			if s.server.hasAuraProcHook(aura.SpellID) {
				auraObj := (&luaAuraRef{server: s.server, spellID: aura.SpellID, player: s, mapID: s.player.Map, instanceID: s.player.InstanceID}).luaAuraObject()
				if s.server.fireAuraProc(ctx, aura, auraObj, s.luaPlayer(), s.server.luaUnitObjectForGUID(s.player.Map, s.player.InstanceID, ev.actorGUID), s.server.luaUnitObjectForGUID(s.player.Map, s.player.InstanceID, triggerTargetGUID), ev.damage, s.server.procEventObject(ev, s.playerGUID, triggerTargetGUID, s.player.Map, s.player.InstanceID), i) {
					continue
				}
			}
			if auraSpell.ID == 49028 && i == 1 && eff.Aura == spellAuraDummy {
				// spell_dk_dancing_rune_weapon::HandleProc
				// (spell_dk.cpp:763-793): PreventDefaultAction; the
				// caster's controlled Dancing Rune Weapon (27893)
				// mirrors half the triggering spell's damage onto its
				// own victim — SendSpellNonMeleeDamageLog with the
				// triggering spell's id/school, then DealDamage
				// (SPELL_DIRECT_DAMAGE, triggered=true). No Lua ev6
				// port: ev6 args carry no proc spell id/school, Lua
				// has no controlled-unit enumeration, and the Lua
				// DealDamage spell leg deals 0 by design
				// (lua_unit_combat.go) — so this Go twin is the only
				// leg, not a Lua-off fallback. DORMANT until Spell.dbc
				// ships the 49028 proc entry; the DRW itself rides the
				// guardian summon funnel (owner faction stamped,
				// 27893 display arm stays out per boss_ai.go).
				if ev.eventSpell == nil || ev.damage == 0 {
					continue
				}
				// spell_dk.cpp:789-794 gates only on triggering
				// damage != 0: a 1-damage trigger still logs/deals 0.
				amount := ev.damage / 2
				s.server.motionMu.Lock()
				var drw *creatureMotion
				for _, m := range s.server.motionMapLocked(s.player.Map, s.player.InstanceID) {
					if m != nil && m.Entry == 27893 && m.OwnerGUID == s.playerGUID {
						drw = m
						break
					}
				}
				s.server.motionMu.Unlock()
				if drw == nil {
					continue
				}
				s.server.motionMu.Lock()
				victimGUID, dx, dy, dz := drw.TargetGUID, drw.X, drw.Y, drw.Z
				s.server.motionMu.Unlock()
				if victimGUID == 0 {
					continue
				}
				spellID := ev.eventSpell.ID
				schoolMask := uint32(ev.eventSpell.SchoolMask)
				if ts := s.server.findSessionByGUID(victimGUID); ts != nil && ts.player != nil {
					var overkill uint32
					if victimHealth := ts.player.Health; amount >= victimHealth {
						overkill = amount - victimHealth
					}
					logPkt := buildSpellNonMeleeDamageLog(victimGUID, drw.GUID, spellID, amount, overkill, uint8(schoolMask), 0, 0, 0, 0)
					_ = ts.write(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPkt, true)
					s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPkt, s.player.Map, s.player.InstanceID, dx, dy, dz, ts)
					s.server.dealDirectDamageToPlayer(ctx, drw.GUID, nil, ts, spellID, schoolMask, amount)
				} else if vm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, victimGUID); vm != nil {
					s.server.motionMu.Lock()
					victimHealth := vm.Health
					s.server.motionMu.Unlock()
					var overkill uint32
					if amount >= victimHealth {
						overkill = amount - victimHealth
					}
					logPkt := buildSpellNonMeleeDamageLog(victimGUID, drw.GUID, spellID, amount, overkill, uint8(schoolMask), 0, 0, 0, 0)
					s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG), logPkt, s.player.Map, s.player.InstanceID, dx, dy, dz, nil)
					s.server.dealDirectDamageToCreature(ctx, drw.GUID, nil, vm, creatureAuraKeyForMotion(vm), spellID, schoolMask, true, amount)
				}
				continue
			}
			if auraSpell.ID == 62259 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_dk_glyph_of_death_grip::HandleProc
				// (spell_dk.cpp:1234-1238): PreventDefaultAction; the
				// glyph resets the cooldown of Death Grip Initial
				// (49576). No Lua ev6 twin: spell_dk.lua holds no 62259
				// handler, and the Lua ev6 veto above would fire first
				// if one ever registers. DORMANT until Spell.dbc ships
				// the 62259 proc entry.
				s.resetPlayerCooldown(49576, true)
				continue
			}
			if auraSpell.ID == 63611 && i == 1 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_dk_improved_blood_presence_triggered::HandleProc
				// (spell_dk.cpp:1519-1529): PreventDefaultAction; the
				// actor casts Improved Blood Presence Heal (50475) on
				// itself with BP0 = pct of the triggering damage by the
				// effect amount. No damage gate in C++ (a null
				// DamageInfo skips the cast; Go cannot distinguish a
				// null info from zero damage, so a zero-damage event
				// still fires with BP0 0). No Lua ev6 twin: spell_dk.lua
				// holds no 63611 handler (it only casts 63611 from the
				// blood-presence apply leg), and the Lua ev6 veto above
				// would fire first if one ever registers. DORMANT until
				// Spell.dbc ships the 63611 proc entry.
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 50475, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID, bp0: uint32(uint64(ev.damage) * uint64(scriptProcEffAmount(aura, i)) / 100), bp0Set: true})
				continue
			}
			if auraSpell.ID == 58642 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_dk_glyph_of_scourge_strike::HandleProc
				// (spell_dk.cpp:1260-1270): PreventDefaultAction; the
				// actor casts the script spell (69961) on the proc
				// target, triggered with the aura effect. No Lua ev6
				// twin: spell_dk.lua holds no 58642 handler, and the
				// Lua ev6 veto above would fire first if one ever
				// registers. DORMANT until Spell.dbc ships the 58642
				// proc entry.
				if triggerTargetGUID == 0 {
					continue
				}
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 69961, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
				continue
			}
			if auraSpell.ID == 64127 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_pri_body_and_soul::HandleProcTriggerSpell
				// (spell_priest.cpp:254-263): PreventDefaultAction unless the
				// proc spell carries family flag [0] 0x1 (Power Word: Shield);
				// a pass falls through to the generic leg below, which casts
				// the DBC trigger spell. No Lua ev6 twin: ev6 fires once per
				// eligible effect with no effect index, so a Lua handler could
				// not veto EFFECT_0 without also vetoing the EFFECT_1 arm
				// below. DORMANT until Spell.dbc ships the 64127 proc entry.
				if ev.eventSpell == nil || ev.eventSpell.SpellFamilyFlags[0]&0x00000001 == 0 {
					continue
				}
			}
			if auraSpell.ID == 64127 && i == 1 && eff.Aura == spellAuraDummy {
				// spell_pri_body_and_soul::HandleProcDummy
				// (spell_priest.cpp:265-280): PreventDefaultAction; proc only
				// on a self-cast Abolish Disease (552) — the event spell id
				// must match and the actor must be the proc target — then a
				// roll against the EFFECT_1 amount casts the poison trigger
				// (64136) on the caster. No Lua ev6 twin: see the EFFECT_0
				// leg above (no effect index in the ev6 args; a single handler
				// would double-roll and double-cast 64136). DORMANT until
				// Spell.dbc ships the 64127 proc entry.
				if ev.eventSpell == nil || ev.eventSpell.ID != 552 || ev.actorGUID == 0 || ev.actorGUID != triggerTargetGUID {
					continue
				}
				if amount := scriptProcEffAmount(aura, i); amount <= 0 || rand.Float64()*100 >= float64(amount) {
					continue
				}
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 64136, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID})
				continue
			}
			if auraSpell.ID == 50240 && i == 2 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_oculus_evasive_maneuvers::HandleProc
				// (oculus.cpp:488-493): PreventDefaultAction; the holder
				// loses one Ruby Evasive Charges (50241) stack, and the
				// maneuvers aura itself goes when the last charge is
				// gone. The player-side twin of the creature-loop arm:
				// Go runs vehicle-bar casts as the player (the
				// vehicle-caster delta, spells.go), so a self-targeted
				// 50240 lands on the rider instead of the drake. Placed
				// before the generic arm, which would cast the DBC
				// trigger instead. Lua-off fallback twin of the
				// oculus.lua event-6 handler: the Lua hook vetoes first
				// when loaded, so this never double-fires.
				if s.removePlayerAuraFromStack(50241, 0) {
					s.removeAura(auraSpell.ID)
				}
				continue
			}
			if auraSpell.ID == 50421 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_dk_scent_of_blood::HandleProc (spell_dk.cpp:2205-2210):
				// PreventDefaultAction; the holder casts Scent of Blood
				// (50422) on itself and loses one stack of the talent
				// aura. Placed before the generic arm, which would cast
				// the DBC trigger on the proc target instead. The cast
				// carries the triggering-aura attribution (the C++ aurEff
				// overload), mirroring the generic leg below. No Lua ev6
				// twin: spell_dk.lua holds no 50421 handler, and the Lua
				// ev6 veto above would fire first if one ever registers.
				// DORMANT until Spell.dbc ships the 50421 proc entry.
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.castSpellDirect(ctx, 50422, s.playerGUID)
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				_ = s.removePlayerAuraFromStack(50421, 0)
				continue
			}
			if auraSpell.ID == 23552 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_sha_item_lightning_shield_trigger::HandleProc
				// (spell_shaman.cpp:1302-1311): PreventDefaultAction; the
				// holder casts Lightning Shield T2 damage (27635) on
				// itself. Placed before the generic arm, which would cast
				// the DBC trigger on the proc target instead. The cast
				// carries the triggering-aura attribution (the C++ aurEff
				// overload), mirroring the generic leg below (50421
				// precedent). The Lua ev6 twin exists (spell_shaman.lua
				// lightningShieldT2TriggerProc) and fires first (:4026),
				// returning true, so this Go arm is the shadowed
				// fallback. DORMANT until Spell.dbc ships the 23552
				// proc entry.
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.castSpellDirect(ctx, 27635, s.playerGUID)
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 23572 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_sha_item_mana_surge::HandleProc
				// (spell_shaman.cpp:1336-1355): PreventDefaultAction; the
				// holder casts Mana Surge (23571) on itself with BP0 =
				// 35% of the triggering spell's power cost. Placed before
				// the generic arm, which would cast the DBC trigger on the
				// proc target with no base points. The cast carries the
				// triggering-aura attribution (the C++ aurEff overload),
				// mirroring the generic leg below (56841 precedent for the
				// power-cost read). No Lua ev6 twin: spell_shaman.lua holds
				// no 23572 handler. DORMANT until Spell.dbc ships the 23572
				// proc entry.
				if ev.eventSpell == nil {
					continue
				}
				mana := int64(s.calculateSpellPowerCost(*ev.eventSpell)) * 35 / 100
				if mana < 0 {
					mana = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.castSpellDirectWithBasePoint(ctx, 23571, s.playerGUID, uint32(mana))
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 30823 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_sha_shamanistic_rage::HandleProc
				// (spell_shaman.cpp:1826-1834): PreventDefaultAction;
				// the holder casts Shamanistic Rage Proc (30824) on
				// itself with BP0 = pct of its total base attack
				// power by the effect amount (CastSpellExtraArgs
				// (aurEff)). Placed before the generic arm, which
				// would cast the DBC trigger on the proc target with
				// no base points. The cast carries the
				// triggering-aura attribution (the C++ aurEff
				// overload), mirroring the generic leg below (23572
				// precedent). No Lua ev6 twin: spell_shaman.lua holds
				// no 30823 handler — the census lua_hit is a comment
				// mention only. DORMANT until Spell.dbc ships the
				// 30823 proc entry.
				amount := int64(int32(s.totalAttackPowerValue(false))) * int64(scriptProcEffAmount(aura, i)) / 100
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.castSpellDirectWithBasePoint(ctx, 30824, s.playerGUID, uint32(amount))
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 55198 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_tidal_force_dummy::HandleProc
				// (spell_shaman.cpp:1988-1993): PreventDefaultAction;
				// the proc actor loses one stack of Tidal Force Crit
				// (55166). The actor is the holder for this aura's
				// healing-spell procs, so the player-side stack drop
				// is the C++ RemoveAuraFromStack(55166) (74396
				// precedent). No Lua ev6 twin: ev6 carries no
				// RemoveAuraFromStack bridge. DORMANT until Spell.dbc
				// ships the 55198 proc entry.
				_ = s.removePlayerAuraFromStack(55166, 0)
				continue
			}
			if auraSpell.ID == 67151 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_hun_t9_4p_bonus::HandleProc
				// (spell_hunter.cpp:1598-1607): PreventDefaultAction; the
				// actor casts T9 4P Greatness (68130) on its pet with the
				// aura effect. Placed before the generic arm, which would
				// cast the DBC trigger on the proc target instead. The
				// cast carries the triggering-aura attribution (the C++
				// aurEff overload), mirroring the generic leg below
				// (50421 precedent). No Lua ev6 twin: the cast target is
				// the pet, and Lua has no player-side pet-object bridge
				// (only GetPetGUID, lua_player.go:1466; a GUID does not
				// survive the Lua float64 round-trip, lua_spell.go).
				// DORMANT until Spell.dbc ships the 67151 proc entry.
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 68130, casterGUID: ev.actorGUID, targetGUID: s.player.PetGUID})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if (auraSpell.ID == 71519 || auraSpell.ID == 71562) && i == 0 && eff.Aura == spellAuraDummy {
				// spell_item_deathbringers_will::HandleProc
				// (spell_item.cpp:586-612): PreventDefaultAction; the
				// actor casts one of three stat buffs on itself with
				// the aura effect, picked uniformly by class — the
				// normal (71519) and heroic (71562) trigger sets
				// differ. Priest/mage/warlock tables are empty in C++
				// (no cast). Placed before the generic arm, which would
				// cast the DBC trigger on the proc target instead. The
				// cast carries the triggering-aura attribution (the C++
				// aurEff overload), mirroring the generic leg below
				// (67151 precedent). DORMANT until Spell.dbc ships the
				// 71519/71562 proc entries; 71562 is this trinket's
				// heroic aura (spell_item.cpp:561), not an Ashen Band
				// buff — the old Ashen Band constants were removed.
				if s.player == nil {
					continue
				}
				var pool []uint32
				if auraSpell.ID == 71562 {
					// Heroic trigger set (spell_item.cpp:550-554).
					switch s.player.Class {
					case 1, 2, 6: // CLASS_WARRIOR, CLASS_PALADIN, CLASS_DEATH_KNIGHT
						pool = []uint32{71561, 71559, 71560}
					case 3: // CLASS_HUNTER
						pool = []uint32{71556, 71559, 71558}
					case 4, 7: // CLASS_ROGUE, CLASS_SHAMAN
						pool = []uint32{71556, 71560, 71558}
					case 11: // CLASS_DRUID
						pool = []uint32{71561, 71556, 71560}
					}
				} else {
					// Normal trigger set (spell_item.cpp:544-548).
					switch s.player.Class {
					case 1, 2, 6: // CLASS_WARRIOR, CLASS_PALADIN, CLASS_DEATH_KNIGHT
						pool = []uint32{71484, 71491, 71492}
					case 3: // CLASS_HUNTER
						pool = []uint32{71485, 71491, 71486}
					case 4, 7: // CLASS_ROGUE, CLASS_SHAMAN
						pool = []uint32{71485, 71492, 71486}
					case 11: // CLASS_DRUID
						pool = []uint32{71484, 71485, 71492}
					}
				}
				if len(pool) > 0 {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: pool[rand.Intn(len(pool))], casterGUID: ev.actorGUID, targetGUID: ev.actorGUID})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				continue
			}
			if auraSpell.ID == 69739 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_item_shard_of_the_scale::HandleProc
				// (spell_item.cpp:3444-3456): PreventDefaultAction; a
				// DONE_SPELL_MAGIC_DMG_CLASS_POS event casts the heal
				// 69734 on the proc target, a NEG event the damage
				// 69730, both with the aura effect. The two legs are
				// independent in C++ (two ifs), so both fire if both
				// flags are set. Lua ev6 twin in spell_item.lua
				// (procEvent:GetTypeMask) vetoes this leg via return
				// true. DORMANT until Spell.dbc ships the 69739 proc
				// entry.
				if ev.typeMask&procFlagDoneSpellMagicDmgClassPos != 0 {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 69734, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				if ev.typeMask&procFlagDoneSpellMagicDmgClassNeg != 0 {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 69730, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				continue
			}
			if auraSpell.ID == 69755 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_item_shard_of_the_scale::HandleProc, purified
				// rank (spell_item.cpp:3444-3456, template args
				// SPELL_PURIFIED_CAUTERIZING_HEAL 69733 /
				// SPELL_PURIFIED_SEARING_FLAMES 69729): same POS/NEG
				// split as the shiny 69739 arm above — a
				// DONE_SPELL_MAGIC_DMG_CLASS_POS event casts the heal
				// 69733 on the proc target, a NEG event the damage
				// 69729, both with the aura effect, independent legs.
				// Lua ev6 twin in spell_item.lua
				// (procEvent:GetTypeMask) vetoes this leg via return
				// true. DORMANT until Spell.dbc ships the 69755 proc
				// entry.
				if ev.typeMask&procFlagDoneSpellMagicDmgClassPos != 0 {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 69733, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				if ev.typeMask&procFlagDoneSpellMagicDmgClassNeg != 0 {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 69729, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				continue
			}
			if auraSpell.ID == 24658 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_item_zandalarian_charm::HandleStackDrop
				// (spell_item.cpp:4133-4137): PreventDefaultAction;
				// the holder loses one stack of the Unstable Power
				// stack aura 24659. Lua ev6 twin in spell_item.lua
				// (procEvent:GetSpellId) vetoes this leg via return
				// true. DORMANT until Spell.dbc ships the 24658 proc
				// entry.
				_ = s.removePlayerAuraFromStack(24659, 0)
				continue
			}
			if auraSpell.ID == 24661 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_item_zandalarian_charm::HandleStackDrop,
				// Restless Strength twin (spell_item.cpp:4133-4137):
				// PreventDefaultAction; the holder loses one stack of
				// the Restless Strength stack aura 24662. Lua ev6 twin
				// in spell_item.lua (procEvent:GetSpellId) vetoes this
				// leg via return true. DORMANT until Spell.dbc ships
				// the 24661 proc entry.
				_ = s.removePlayerAuraFromStack(24662, 0)
				continue
			}
			if (auraSpell.ID == 37447 || auraSpell.ID == 61062) && i == 1 && eff.Aura == spellAuraOverrideClassScripts {
				// spell_mage_imp_mana_gems::HandleProc
				// (spell_mage.cpp:515-526): PreventDefaultAction; the
				// proc actor casts Mana Surge (37445) on nil (self),
				// triggered by the aura effect. Both ranks share the
				// loader (spell_mage.cpp:505-506). No Lua ev6 twin:
				// the arm rides the aura-triggered cast the generic
				// path cannot express. DORMANT until Spell.dbc ships
				// the 37447/61062 proc entries.
				if ev.actorGUID != 0 {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 37445, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				continue
			}
			if auraSpell.ID == 74396 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_mage_fingers_of_frost::HandleDummy
				// (spell_mage.cpp:600-604): PreventDefaultAction; the
				// proc actor loses one stack of Fingers of Frost
				// (74396). The actor is the holder for this aura's
				// own-crit procs, so the player-side stack drop is
				// the C++ RemoveAuraFromStack(GetId()). The mode-3
				// OnRemove leg (drop 44544) stays the Lua leg in
				// spell_mage.lua. No Lua ev6 twin: ev6 carries no
				// RemoveAuraFromStack bridge. DORMANT until Spell.dbc
				// ships the 74396 proc entry.
				_ = s.removePlayerAuraFromStack(74396, 0)
				continue
			}
			if auraSpell.ID == 54646 && i == 0 && eff.Aura == spellAuraModSpellCritChance {
				// spell_mage_focus_magic::HandleProc
				// (spell_mage.cpp:743-747): PreventDefaultAction; the
				// holder casts Focus Magic Proc (54648) on the aura's
				// caster (the mage), with the aura effect. The gate
				// above already verified the caster is alive. No Lua
				// ev6 twin: ev6 carries no aura-caster GUID. DORMANT
				// until Spell.dbc ships the 54646 proc entry.
				if ev.actorGUID != 0 && aura.CasterGUID != 0 {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 54648, casterGUID: s.playerGUID, targetGUID: aura.CasterGUID})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				continue
			}
			if auraSpell.ID == 48108 && i == 0 && eff.Aura == spellAuraAddFlatModifier {
				// spell_mage_gen_extra_effects::HandleProc
				// (spell_mage.cpp:801-807): no PreventDefaultAction,
				// so the default 57761 Fireball! trigger still fires
				// via the generic leg below; the proc actor casts
				// the T10 2P bonus effect (70753) on
				// nil (self), triggered, when it carries the T10 2P
				// bonus aura (70752). The C++ script registers whole-
				// aura OnProc; 48108 carries exactly one DBC effect
				// (EFFECT_0 ADD_FLAT_MODIFIER, SpellModOp 10
				// CASTING_TIME for Pyroblast, Wowhead WotLK
				// 2026-11-10), so the effect-0 gate fires once per
				// proc. ADD_FLAT_MODIFIER is already a proc-trigger
				// type (Cobra Strikes precedent). No Lua ev6 twin:
				// ev6 carries no HasAura check. DORMANT until
				// Spell.dbc ships the 48108 proc entry.
				if ev.actorGUID != 0 {
					actorHasT10 := false
					if actorSess := s.server.findSessionByGUID(ev.actorGUID); actorSess != nil {
						actorHasT10 = actorSess.hasAura(70752)
					}
					if actorHasT10 {
						s.triggeredByAuraCast = true
						s.triggeredByAuraSpell = auraSpell.ID
						s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 70753, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID})
						s.triggeredByAuraCast = false
						s.triggeredByAuraSpell = 0
					}
				}
			}
			if auraSpell.ID == 56375 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_mage_glyph_of_polymorph::HandleProc
				// (spell_mage.cpp:831-840): PreventDefaultAction; the
				// polymorph target loses every periodic-damage aura
				// except Shadow Word: Death (32409), plus every
				// periodic-damage-percent and periodic-leech aura.
				// C++ uses the RemoveAurasByType defaults
				// (negative=true, positive=true, Unit.h:1263), so
				// the plain type helpers match. No
				// Lua ev6 twin: ev6 carries no proc-target aura
				// removal. DORMANT until Spell.dbc ships the 56375
				// proc entry.
				if triggerTargetGUID != 0 {
					if ts := s.server.findSessionByGUID(triggerTargetGUID); ts != nil && ts.player != nil {
						ts.removeAurasByTypeExcept(spellAuraPeriodicDamage, 32409)
						ts.removeAurasByType(spellAuraPeriodicDamagePercent)
						ts.removeAurasByType(spellAuraPeriodicLeech)
					} else if m := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, triggerTargetGUID); m != nil {
						key := creatureAuraKeyForMotion(m)
						s.server.removeCreatureAurasByTypeExcept(key, spellAuraPeriodicDamage, 32409)
						s.server.removeCreatureAurasByType(key, spellAuraPeriodicDamagePercent)
						s.server.removeCreatureAurasByType(key, spellAuraPeriodicLeech)
					}
				}
				continue
			}
			if auraSpell.ID == 56374 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_mage_glyph_of_icy_veins::HandleProc
				// (spell_mage.cpp:862-870): PreventDefaultAction; the
				// actor loses every haste-spells aura (negative-only:
				// C++ passes true, false) and every decrease-speed
				// aura (both polarities: C++ uses the
				// RemoveAurasByType defaults, negative=true,
				// positive=true, Unit.h:1263). The haste leg keeps
				// the inline Positive filter so a positive haste
				// buff survives; the snare leg uses the plain type
				// helper, which removes both polarities. The actor
				// is the holder for this self-cast glyph proc. No
				// Lua ev6 twin: ev6 carries no aura-type removal.
				// DORMANT until Spell.dbc ships the 56374 proc
				// entry.
				var auras []*activeAura
				s.castMu.Lock()
				for _, a := range s.activeAuras {
					if a != nil && !a.Positive {
						auras = append(auras, a)
					}
				}
				s.castMu.Unlock()
				var ids []uint32
				for _, a := range auras {
					if s.server.auraHasEffectType(a, spellAuraHasteSpells) {
						ids = append(ids, a.SpellID)
					}
				}
				for _, id := range ids {
					s.removeAura(id)
				}
				s.removeAurasByType(spellAuraModDecreaseSpeed)
				continue
			}
			if auraSpell.ID == 56372 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_mage_glyph_of_ice_block::HandleProc
				// (spell_mage.cpp:892-904): PreventDefaultAction; the
				// proc actor's Mage-family cooldowns whose family
				// flags[0] carry 0x40 finish (Frost Nova). The actor
				// is the holder for this self-cast glyph proc; the
				// session lookup covers an actor that is not the
				// holder. No Lua ev6 twin: ev6 carries no cooldown
				// reset. DORMANT until Spell.dbc ships the 56372
				// proc entry.
				actorSess := s
				if ev.actorGUID != 0 {
					if as := s.server.findSessionByGUID(ev.actorGUID); as != nil {
						actorSess = as
					}
				}
				actorSess.glyphOfIceBlockProcReset()
				continue
			}
			if auraSpell.ID == 49592 && i == 2 && eff.Aura == spellAuraDummy {
				// spell_oculus_temporal_rift::HandleProc
				// (oculus.cpp:606-621): PreventDefaultAction; the
				// triggering damage accumulates in the effect amount
				// (a zero-damage event adds nothing and returns before
				// the threshold check); at 15000 the aura caster casts
				// Amber Shock Charge (49836) on the holder and the
				// counter drops by 15000. The amount lives in the
				// per-effect slot, not the aura-level Amount; the
				// unlocked write matches the loop's RemainingCharges
				// mutation above. The player-side twin of the
				// creature-loop arm, for a player holder. Lua-off
				// fallback twin of the oculus.lua event-6 handler
				// (same veto-first ordering).
				if ev.damage == 0 {
					continue
				}
				amount := aura.Amounts[i] + int32(ev.damage)
				fire := amount >= 15000
				if fire {
					amount -= 15000
				}
				aura.Amounts[i] = amount
				if fire {
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 49836, casterGUID: aura.CasterGUID, targetGUID: s.playerGUID})
				}
				continue
			}
			if auraSpell.ID == 49194 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_dk_unholy_blight::HandleProc (spell_dk.cpp:2527-2549):
				// PreventDefaultAction; on a damaging proc the actor casts
				// Unholy Blight damage (50536) on the proc target with BP0
				// = pct(damage, eff0 amount), plus the Glyph of Unholy
				// Blight (63332, EFFECT_0 on the actor) pct, divided by
				// the damage spell's max ticks. The zero-damage gate is
				// the C++ early return (!damageInfo || !GetDamage()).
				// No Lua ev6 twin: spell_dk.lua holds no 49194 handler.
				// DORMANT until Spell.dbc ships the 49194 proc entry and
				// the 50536 duration row; a missing 50536 row falls
				// through to the generic dummy dispatch below, which
				// no-ops for 49194.
				if ev.damage == 0 || triggerTargetGUID == 0 || ev.actorGUID == 0 {
					continue
				}
				amount := int32(int64(ev.damage) * int64(scriptProcEffAmount(aura, i)) / 100)
				if actorSess := s.server.findSessionByGUID(ev.actorGUID); actorSess != nil {
					if glyphAmt, ok := actorSess.auraEffectAmount(63332, 0); ok {
						amount += amount * glyphAmt / 100
					}
				}
				if s.server != nil && s.server.Data != nil {
					if dmgSpell, found, err := s.server.Data.Spell(50536); err == nil && found {
						if ticks := s.spellMaxTicks(dmgSpell); ticks > 0 {
							amount /= int32(ticks)
							s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 50536, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
							continue
						}
					}
				}
			}
			if auraSpell.ID == 56841 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_hun_glyph_of_arcane_shot::HandleProc
				// (spell_hunter.cpp:454-468): PreventDefaultAction; the
				// refunded mana is pct of the triggering spell's power
				// cost by the effect amount, cast as 61389 on the holder
				// with BP0. The CheckProc sting gate ran before the
				// chance roll above. No Lua ev6 twin: the hook carries
				// no proc-spell object, so Lua cannot read the
				// triggering cost, and it has no family-flag aura scan.
				// DORMANT until Spell.dbc ships the 56841 proc entry.
				// C++ casts 61389 non-triggered ("is this intended?"
				// in the source); Go has no non-triggered direct-cast
				// twin, so the triggered twin rides
				// castSpellDirectWithBasePoint (the 43714 precedent).
				if ev.eventSpell == nil {
					continue
				}
				mana := int64(s.calculateSpellPowerCost(*ev.eventSpell)) * int64(scriptProcEffAmount(aura, i)) / 100
				if mana < 0 {
					mana = 0
				}
				s.castSpellDirectWithBasePoint(ctx, 61389, s.playerGUID, uint32(mana))
				continue
			}
			if auraSpell.ID == 54939 && i == 0 && eff.Aura == spellAuraAddPctModifier {
				// spell_pal_glyph_of_divinity::OnProc
				// (spell_paladin.cpp:819-833): Lay on Hands (Rank 1) has
				// no mana effect — the gate is the triggering spell's
				// EFFECT_1 being SPELL_EFFECT_ENERGIZE; a cast on the
				// proc target itself (self-cast LoH) takes nothing. The
				// actor casts Glyph of Divinity Proc (54986) on nil
				// (self) with BP1 = twice the triggering spell's
				// EFFECT_1 CalcValue (no-caster CalcValue,
				// SpellInfo.cpp:402 — no level scaling, no mods). No
				// PreventDefaultAction in C++, but HandleProc's default
				// arm is a no-op for ADD_PCT_MODIFIER
				// (SpellAuraEffects.cpp:1010-1043), so the `continue`
				// past the generic leg below is exact. No Lua ev6 twin:
				// ev6 carries no proc spell. DORMANT until Spell.dbc
				// ships the 54939 proc entry.
				if ev.eventSpell == nil || len(ev.eventSpell.Effects) < 2 || ev.eventSpell.Effects[1].Effect != spellEffectEnergize {
					continue
				}
				if ev.actorGUID == 0 || ev.actorGUID == triggerTargetGUID {
					continue
				}
				bp1 := ev.eventSpell.Effects[1].CalcValue() * 2
				if bp1 < 0 {
					bp1 = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 54986, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID, bp1: uint32(bp1), bp1Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 54937 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pal_glyph_of_holy_light_dummy::HandleProc
				// (spell_paladin.cpp:898-912): PreventDefaultAction; on a
				// heal proc the actor casts Glyph of Holy Light Heal
				// (54968) on the proc target with BP0 = pct of the heal
				// amount by the effect amount, where the amount is the
				// effective heal when it reaches the triggering spell's
				// EFFECT_0 BasePoints + DieSides, else the raw heal
				// (HealInfo::GetHeal / GetEffectiveHeal,
				// Spell.cpp:2512). The proc loop carries no heal info on
				// non-heal events, so a zero heal is the C++ null/zero
				// early return. No Lua ev6 twin: ev6 carries no heal
				// amounts. DORMANT until Spell.dbc ships the 54937 proc
				// entry; periodic / funnel / leech heal events carry no
				// amounts in Go, so they skip here where C++ would fire
				// with the tick amount.
				if ev.heal == 0 || ev.eventSpell == nil || len(ev.eventSpell.Effects) == 0 {
					continue
				}
				basePoints := ev.eventSpell.Effects[0].BasePoints + ev.eventSpell.Effects[0].DieSides
				healAmount := ev.heal
				if int64(ev.effectiveHeal) >= int64(basePoints) {
					healAmount = ev.effectiveHeal
				}
				if triggerTargetGUID == 0 || ev.actorGUID == 0 {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 54968, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(uint64(healAmount) * uint64(scriptProcEffAmount(aura, i)) / 100), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 37705 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_pal_item_healing_discount::HandleProc
				// (spell_paladin.cpp:1424-1431): PreventDefaultAction; the
				// aura holder casts Healing Trance (37706) on itself with
				// the aura effect. The generic leg below would cast the
				// DBC trigger spell on the proc target instead — the
				// holder-self target is the deviation this case exists
				// for. No Lua ev6 twin: ev6 carries no proc spell.
				// DORMANT until Spell.dbc ships the 37705 proc entry.
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.castSpellDirect(ctx, 37706, s.playerGUID)
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 20185 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pal_judgement_of_light_heal::HandleProc
				// (spell_paladin.cpp:1610-1631): PreventDefaultAction;
				// the proc target (GetProcTarget, the other unit on
				// both sides — triggerTargetGUID here) casts
				// Judgement of Light Heal (20267) on itself with BP0
				// = pct of its max health by the effect amount. No
				// Lua ev6 twin: ev6 carries no max-health value. The
				// C++ OriginalCaster (the judging paladin) has no Go
				// bridge — the heal rides the proc target as caster.
				// DORMANT until Spell.dbc ships the 20185 proc entry.
				if triggerTargetGUID == 0 {
					continue
				}
				maxHealth, _, _, ok := s.server.procTargetVitals(s.player.Map, s.player.InstanceID, triggerTargetGUID)
				if !ok || maxHealth == 0 {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 20267, casterGUID: triggerTargetGUID, targetGUID: triggerTargetGUID, bp0: uint32(uint64(maxHealth) * uint64(scriptProcEffAmount(aura, i)) / 100), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 20186 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pal_judgement_of_wisdom_mana::HandleProc
				// (spell_paladin.cpp:1649-1679): PreventDefaultAction;
				// the CheckProc mana-power gate runs first (a rage /
				// energy / runic-power proc target takes nothing),
				// then the proc target casts Judgement of Wisdom Mana
				// (20268) on itself with BP0 = pct of its CreateMana
				// by the 20268 EFFECT_0 CalcValue. Same no-Original-
				// Caster and no-ev6 notes as the 20185 leg above. A
				// missing 20268 DBC row skips where C++ would assert.
				// DORMANT until Spell.dbc ships the 20186 proc entry.
				if triggerTargetGUID == 0 {
					continue
				}
				_, baseMana, powerType, ok := s.server.procTargetVitals(s.player.Map, s.player.InstanceID, triggerTargetGUID)
				if !ok || powerType != 0 { // POWER_MANA (SharedDefines.h:1186)
					continue
				}
				manaSpell, found, err := s.server.Data.Spell(20268)
				if err != nil || !found || len(manaSpell.Effects) == 0 {
					continue
				}
				amount := int64(baseMana) * int64(manaSpell.Effects[0].CalcValue()) / 100
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 20268, casterGUID: triggerTargetGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 53651 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pal_light_s_beacon::HandleProc
				// (spell_paladin.cpp:1825-1865): PreventDefaultAction;
				// the 53651 dummy aura rides every raid member in the
				// beacon's range (the 53563 periodic trigger applies
				// it), so this is a heal-TAKEN proc on the holder. The
				// CheckProc veto fires when the holder itself carries
				// the beacon (53563) from the healer — healing the
				// beacon target directly never re-triggers. The actor
				// (healer) casts the beacon heal on the beacon target
				// (the aura caster, which must still carry 53563 from
				// the actor) with BP0 = pct of the heal by the effect
				// amount: 53652 for a Holy Light rank, 53654 for any
				// other heal (53653 is validated in C++ but never
				// cast). The rank check rides spellFirstRank; an
				// unchained rank falls through to 53654. No Lua ev6
				// twin: ev6 carries no heal amount or proc spell.
				// DORMANT until Spell.dbc ships the 53651 proc entry.
				if ev.actorGUID == 0 || ev.eventSpell == nil || ev.heal == 0 {
					continue
				}
				if s.unitHasAuraFromCaster(s.playerGUID, 53563, ev.actorGUID) {
					continue
				}
				healSpellID := uint32(53654)
				if s.server.spellFirstRank(ev.eventSpell.ID) == s.server.spellFirstRank(635) {
					healSpellID = 53652
				}
				beaconTarget := aura.CasterGUID
				if beaconTarget == 0 || !s.unitHasAuraFromCaster(beaconTarget, 53563, ev.actorGUID) {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: healSpellID, casterGUID: ev.actorGUID, targetGUID: beaconTarget, bp0: uint32(uint64(ev.heal) * uint64(scriptProcEffAmount(aura, i)) / 100), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 53601 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pal_sacred_shield_dummy::HandleProc
				// (spell_paladin.cpp:2049-2066): PreventDefaultAction;
				// the caster (the paladin) casts Sacred Shield (58597)
				// on the action target (the healed unit) with the
				// triggering aura. The cooldown is the effect amount
				// in seconds, overridden by the T8 Holy 4P bonus
				// (64895) EFFECT_0 amount on the caster; the per-aura
				// ProcCooldownUntil is the Go twin of the C++
				// _cooldownEnd member (the loop gate above already
				// skips while it is in the future). No Lua ev6 twin:
				// ev6 carries no cooldown state. DORMANT until
				// Spell.dbc ships the 53601 proc entry.
				casterGUID := aura.CasterGUID
				if casterGUID == 0 {
					continue
				}
				cooldown := time.Duration(scriptProcEffAmount(aura, i)) * time.Second
				if amt, ok := s.auraEffectAmountFromCaster(64895, 0, casterGUID); ok {
					cooldown = time.Duration(amt) * time.Second
				}
				aura.ProcCooldownUntil = time.Now().Add(cooldown)
				if actionTarget := procActionTargetGUID(ev.actorGUID, s.playerGUID, triggerTargetGUID); actionTarget != 0 {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 58597, casterGUID: casterGUID, targetGUID: actionTarget})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				continue
			}
			if (auraSpell.ID == 31801 || auraSpell.ID == 53736) && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pal_seal_of_vengeance::HandleApplyDoT +
				// HandleSeal (spell_paladin.cpp:2180-2231): both
				// OnEffectProc legs on EFFECT_0 DUMMY, each with
				// PreventDefaultAction, so they run independently on
				// the same proc event. HandleApplyDoT applies the seal
				// DoT (Holy Vengeance 31803 / Blood Corruption 53742)
				// on the proc target: only auto-attacks, or Hammer of
				// the Righteous (icon 3023) otherwise. HandleSeal deals
				// the stack-scaled damage (Seal of Vengeance 42463 /
				// Seal of Corruption 53739): it needs the target's live
				// periodic-damage seal DoT from the actor, and below max
				// stacks it only fires on spell-melee-damage-class
				// events; the amount is the DBC EFFECT_0 CalcValue
				// scaled by stacks/maxStacks. TRIGGERED_DONT_RESET_
				// PERIODIC_TIMER has no twin in the Go script-proc cast
				// path. No Lua ev6 twin: ev6 carries no stack counts
				// or type masks. DORMANT until Spell.dbc ships the
				// 31801/53736 proc entries.
				if ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				dotSpellID := uint32(31803)
				damageSpellID := uint32(42463)
				if auraSpell.ID == 53736 {
					dotSpellID = 53742
					damageSpellID = 53739
				}
				if ev.typeMask&procFlagDoneMeleeAutoAttack != 0 || (ev.eventSpell != nil && ev.eventSpell.SpellIconID == 3023) {
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: dotSpellID, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
				}
				if stacks, maxStacks, ok := s.server.sealOfVengeanceDoTStacks(s.player.Map, s.player.InstanceID, triggerTargetGUID, ev.actorGUID); ok {
					if stacks >= maxStacks || ev.typeMask&procFlagDoneSpellMeleeDmgClass != 0 {
						if dmgSpell, found, err := s.server.Data.Spell(damageSpellID); err == nil && found && len(dmgSpell.Effects) > 0 {
							amount := int64(dmgSpell.Effects[0].CalcValue()) * int64(stacks) / int64(maxStacks)
							if amount < 0 {
								amount = 0
							}
							s.triggeredByAuraCast = true
							s.triggeredByAuraSpell = auraSpell.ID
							s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: damageSpellID, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
							s.triggeredByAuraCast = false
							s.triggeredByAuraSpell = 0
						}
					}
				}
				continue
			}
			if auraSpell.ID == 28789 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pal_t3_6p_bonus::HandleProc
				// (spell_paladin.cpp:2380-2423): PreventDefaultAction;
				// the actor casts the class-bonus spell on the proc
				// target by its class: MP5 (28795) for paladin /
				// priest / shaman / druid, spell power (28793) for
				// mage / warlock, attack power (28791) for hunter /
				// rogue, armor (28790) for warrior; any other class
				// casts nothing. No Lua ev6 twin: ev6 carries no
				// target class. DORMANT until Spell.dbc ships the
				// 28789 proc entry.
				if ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				classID, ok := s.server.procTargetClass(s.player.Map, s.player.InstanceID, triggerTargetGUID)
				if !ok {
					continue
				}
				var bonusSpellID uint32
				switch classID {
				case 2, 5, 7, 11: // CLASS_PALADIN, CLASS_PRIEST, CLASS_SHAMAN, CLASS_DRUID
					bonusSpellID = 28795
				case 8, 9: // CLASS_MAGE, CLASS_WARLOCK
					bonusSpellID = 28793
				case 3, 4: // CLASS_HUNTER, CLASS_ROGUE
					bonusSpellID = 28791
				case 1: // CLASS_WARRIOR
					bonusSpellID = 28790
				default:
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: bonusSpellID, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 26169 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pri_aq_3p_bonus::HandleProc
				// (spell_priest.cpp:159-173): PreventDefaultAction; on a
				// heal proc the actor casts Oracular Heal (26170) on
				// itself with BP0 = 10% of the heal — unless the actor
				// healed itself, or the heal is null/zero. No Lua ev6
				// twin: ev6 carries no heal amounts. DORMANT until
				// Spell.dbc ships the 26169 proc entry; periodic /
				// funnel / leech heal events carry no amounts in Go,
				// so they skip here where C++ would fire with the tick
				// amount (the 54937 precedent).
				if ev.heal == 0 || ev.actorGUID == 0 || ev.actorGUID == triggerTargetGUID {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 26170, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID, bp0: uint32(uint64(ev.heal) * 10 / 100), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 55440 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_glyph_of_healing_wave::HandleProc
				// (spell_shaman.cpp:951-965): PreventDefaultAction; on a
				// heal proc the actor casts Glyph of Healing Wave Heal
				// (55533) on itself with BP0 = pct of the heal by the
				// effect amount — unless the actor healed itself, or
				// the heal is null/zero. No Lua ev6 twin: ev6 carries
				// no heal amounts. DORMANT until Spell.dbc ships the
				// 55440 proc entry; periodic / funnel / leech heal
				// events carry no amounts in Go, so they skip here
				// where C++ would fire with the tick amount (the
				// 54937 precedent).
				if ev.heal == 0 || ev.actorGUID == 0 || ev.actorGUID == triggerTargetGUID {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 55533, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID, bp0: uint32(uint64(ev.heal) * uint64(scriptProcEffAmount(aura, i)) / 100), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 70811 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_item_t10_elemental_2p_bonus::HandleEffectProc
				// (spell_shaman.cpp:1446-1452): PreventDefaultAction; the
				// target player (the aura holder in this loop) has
				// Elemental Mastery (16166) shifted by -EFFECT_0 amount.
				// The C++ ToPlayer gate makes this a player-only leg:
				// no creature twin (creatures carry no spell history).
				// No Lua ev6 twin: spell_shaman.lua holds no 70811
				// handler. DORMANT until Spell.dbc ships the 70811 proc
				// entry.
				s.modifyPlayerSpellCooldown(16166, -int32(scriptProcEffAmount(aura, i)))
				continue
			}
			if auraSpell.ID == 28823 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_t3_6p_bonus::HandleProc
				// (spell_shaman.cpp:2100-2128): PreventDefaultAction;
				// the actor casts the class-bonus spell on the proc
				// target by its class: MP5 (28824) for paladin /
				// priest / shaman / druid, spell power (28825) for
				// mage / warlock, attack power (28826) for hunter /
				// rogue, armor (28827) for warrior; any other class
				// casts nothing. No Lua ev6 twin: ev6 carries no
				// target class (the 28789 precedent). DORMANT until
				// Spell.dbc ships the 28823 proc entry.
				if ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				classID, ok := s.server.procTargetClass(s.player.Map, s.player.InstanceID, triggerTargetGUID)
				if !ok {
					continue
				}
				var bonusSpellID uint32
				switch classID {
				case 2, 5, 7, 11: // CLASS_PALADIN, CLASS_PRIEST, CLASS_SHAMAN, CLASS_DRUID
					bonusSpellID = 28824
				case 8, 9: // CLASS_MAGE, CLASS_WARLOCK
					bonusSpellID = 28825
				case 3, 4: // CLASS_HUNTER, CLASS_ROGUE
					bonusSpellID = 28826
				case 1: // CLASS_WARRIOR
					bonusSpellID = 28827
				default:
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: bonusSpellID, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 64928 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_t8_elemental_4p_bonus::HandleProc
				// (spell_shaman.cpp:2177-2197): PreventDefaultAction;
				// on a damaging proc the actor casts Electrified
				// (64930) on the proc target with BP0 = pct of the
				// damage by the effect amount, divided by the
				// triggered spell's max ticks. The zero-damage gate
				// is the C++ null/zero-damage early return. No Lua
				// ev6 twin: ev6 carries the damage but no max-ticks
				// bridge. DORMANT until Spell.dbc ships the 64928
				// proc entry and the 64930 duration row; a missing
				// 64930 row skips where C++ would assert (the 55680
				// precedent).
				if ev.damage == 0 || ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				if s.server == nil || s.server.Data == nil {
					continue
				}
				dotSpell, found, err := s.server.Data.Spell(64930)
				if err != nil || !found {
					continue
				}
				ticks := s.spellMaxTicks(dotSpell)
				if ticks == 0 {
					continue
				}
				amount := int64(ev.damage) * int64(scriptProcEffAmount(aura, i)) / 100 / int64(ticks)
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 64930, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 67228 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_t9_elemental_4p_bonus::HandleProc
				// (spell_shaman.cpp:2226-2246): PreventDefaultAction;
				// on a damaging proc the actor casts Lava Burst
				// Bonus Damage (71824) on the proc target with BP0 =
				// pct of the damage by the effect amount, divided by
				// the triggered spell's max ticks. The zero-damage
				// gate is the C++ null/zero-damage early return. No
				// Lua ev6 twin: ev6 carries the damage but no
				// max-ticks bridge. DORMANT until Spell.dbc ships
				// the 67228 proc entry and the 71824 duration row; a
				// missing 71824 row skips where C++ would assert
				// (the 55680 precedent).
				if ev.damage == 0 || ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				if s.server == nil || s.server.Data == nil {
					continue
				}
				dotSpell, found, err := s.server.Data.Spell(71824)
				if err != nil || !found {
					continue
				}
				ticks := s.spellMaxTicks(dotSpell)
				if ticks == 0 {
					continue
				}
				amount := int64(ev.damage) * int64(scriptProcEffAmount(aura, i)) / 100 / int64(ticks)
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 71824, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 70817 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_t10_elemental_4p_bonus::HandleProc
				// (spell_shaman.cpp:2275-2295): PreventDefaultAction;
				// the caster's Flame Shock on the proc target gains
				// the effect amount in seconds on its remaining
				// duration, and its max duration grows past the old
				// max; without the caster's Flame Shock on the target
				// nothing happens. No Lua ev6 twin: Lua GetAuraEffect
				// returns an amount, not a mutable aura, and has no
				// family-flag lookup. DORMANT until Spell.dbc ships
				// the 70817 proc entry.
				if ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				extraMs := uint32(scriptProcEffAmount(aura, i)) * 1000
				s.server.extendTargetFlameShockDuration(s.player.Map, s.player.InstanceID, triggerTargetGUID, ev.actorGUID, extraMs)
				continue
			}
			if auraSpell.ID == 70808 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_t10_restoration_4p_bonus::HandleProc
				// (spell_shaman.cpp:2320-2342): PreventDefaultAction;
				// on a heal proc the actor casts Chained Heal (70809)
				// on the proc target with BP0 = pct of the heal by
				// the effect amount, divided by the triggered spell's
				// max ticks. The zero-heal gate is the C++ null/zero-
				// heal early return. No Lua ev6 twin: ev6 carries no
				// heal amounts. DORMANT until Spell.dbc ships the
				// 70808 proc entry and the 70809 duration row; a
				// missing 70809 row skips where C++ would assert (the
				// 55680 precedent).
				if ev.heal == 0 || ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				if s.server == nil || s.server.Data == nil {
					continue
				}
				dotSpell, found, err := s.server.Data.Spell(70809)
				if err != nil || !found {
					continue
				}
				ticks := s.spellMaxTicks(dotSpell)
				if ticks == 0 {
					continue
				}
				amount := int64(ev.heal) * int64(scriptProcEffAmount(aura, i)) / 100 / int64(ticks)
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 70809, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 33757 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_sha_windfury_weapon::HandleProc
				// (spell_shaman.cpp:2437-2501): PreventDefaultAction; the
				// actor is the aura holder (the CheckProc gate above
				// already matched the swinging weapon); the swinging
				// weapon's temporary enchantment picks the rank whose
				// EFFECT_0 MiscValue equals it, and EFFECT_1 CalcValue
				// is the extra attack power. The Windfury Attack (25504
				// mainhand / 33750 offhand) fires twice, triggered, on
				// the proc target with BP0 = extraAP / 14 * hasted
				// attack time / 1000. No Lua ev6 twin: spell_shaman.lua
				// holds no 33757 handler. DORMANT until Spell.dbc ships
				// the 33757 proc entry.
				if ev.actorGUID == 0 || ev.actorGUID != s.playerGUID || triggerTargetGUID == 0 {
					continue
				}
				_, enchantID, ok := s.windfuryWeaponProc(ctx, aura, ev)
				if !ok {
					continue
				}
				if s.server == nil || s.server.Data == nil {
					continue
				}
				var extraAttackPower int32
				for rank := uint8(1); rank <= 8; rank++ {
					rankID := s.server.spellWithRank(8232, rank)
					if rankID == 0 {
						break
					}
					rankSpell, found, err := s.server.Data.Spell(rankID)
					if err != nil || !found || len(rankSpell.Effects) < 2 {
						continue
					}
					if rankSpell.Effects[0].MiscValue != int32(enchantID) {
						continue
					}
					extraAttackPower = rankSpell.Effects[1].CalcValueForLevel(rankSpell, uint32(s.player.Level))
					break
				}
				if extraAttackPower == 0 {
					continue
				}
				attackSpellID := uint32(25504)
				attackTime := s.player.AttackTime
				offhand := false
				if ev.typeMask&procFlagDoneOffhandAttack != 0 {
					attackSpellID = 33750
					attackTime = s.player.OffhandAttackTime
					offhand = true
				}
				hasted := s.getHastedMeleeSpeed(time.Duration(attackTime)*time.Millisecond, offhand)
				amount := int32(float64(extraAttackPower) / 14.0 * float64(hasted) / float64(time.Second))
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				for n := 0; n < 2; n++ {
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: attackSpellID, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
				}
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 55677 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pri_glyph_of_dispel_magic::HandleProc
				// (spell_priest.cpp:439-457): PreventDefaultAction; on a
				// Dispel Magic (or Abolish Disease — both share spell
				// icon 74) proc the actor casts Glyph of Dispel Magic
				// Heal (56131) on the proc target with BP0 = the effect
				// amount pct of the target's max health. The icon gate
				// is the C++ SpellIconID check on the triggering spell;
				// a dispel that dispels nothing still procs in C++, so
				// there is no dispelled-count gate here. No Lua ev6
				// twin: ev6 carries no proc spell or max health.
				// DORMANT until Spell.dbc ships the 55677 proc entry.
				if ev.eventSpell == nil || ev.eventSpell.SpellIconID != 74 || triggerTargetGUID == 0 || ev.actorGUID == 0 {
					continue
				}
				maxHealth, _, _, ok := s.server.procTargetVitals(s.player.Map, s.player.InstanceID, triggerTargetGUID)
				if !ok || maxHealth == 0 {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 56131, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(uint64(maxHealth) * uint64(scriptProcEffAmount(aura, i)) / 100), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 55680 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pri_glyph_of_prayer_of_healing::HandleProc
				// (spell_priest.cpp:480-501): PreventDefaultAction; on a
				// heal proc the aura HOLDER casts Glyph of Prayer of
				// Healing Heal (56161) on the proc target with BP0 = pct
				// of the heal by the effect amount, divided by the
				// triggered spell's max ticks. The zero-heal gate is the
				// C++ null/zero-heal early return. No Lua ev6 twin: ev6
				// carries no heal amounts. DORMANT until Spell.dbc ships
				// the 55680 proc entry and the 56161 duration row; a
				// missing 56161 row skips where C++ would assert (the
				// 49194 precedent).
				if ev.heal == 0 || triggerTargetGUID == 0 {
					continue
				}
				if s.server == nil || s.server.Data == nil {
					continue
				}
				healSpell, found, err := s.server.Data.Spell(56161)
				if err != nil || !found {
					continue
				}
				ticks := s.spellMaxTicks(healSpell)
				if ticks == 0 {
					continue
				}
				amount := int64(ev.heal) * int64(scriptProcEffAmount(aura, i)) / 100 / int64(ticks)
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 56161, casterGUID: s.playerGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 40438 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pri_item_t6_trinket::HandleProc
				// (spell_priest.cpp:696-705): PreventDefaultAction; on a
				// heal proc the actor casts Divine Blessing (40440) on
				// null, on a damage proc Divine Wrath (40441) on null —
				// both spells are self-targeted, so the null target reads
				// as the actor (the 26170 self-cast precedent). Both
				// arms can fire on one event when the mask carries both
				// bits. The spell-type mask is the C++ GetSpellTypeMask
				// twin: HIT-phase events carry Damage or Heal (melee
				// events carry None and fire neither); the generated
				// entry's HIT-only phase mask keeps CAST/FINISH events
				// out, so no extra phase gate is needed. No Lua ev6
				// twin: ev6 carries no spell-type mask. DORMANT until
				// Spell.dbc ships the 40438 proc entry.
				if ev.actorGUID == 0 {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				if ev.spellTypeMask&procSpellTypeHeal != 0 {
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 40440, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID})
				}
				if ev.spellTypeMask&procSpellTypeDamage != 0 {
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 40441, casterGUID: ev.actorGUID, targetGUID: ev.actorGUID})
				}
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 15286 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pri_vampiric_embrace::HandleProc
				// (spell_priest.cpp:1363-1378): PreventDefaultAction; on a
				// damage proc the actor casts Vampiric Embrace Heal
				// (15290) on null with BP0 = selfHeal/5 (integer division)
				// and BP1 = selfHeal, where selfHeal is pct of the damage
				// by the effect amount. The null target is the spell's own
				// implicit targets (TARGET_UNIT_CASTER_AREA_PARTY) — the
				// zero target rides the cast path's fallback legs, not the
				// 40438 self-cast precedent. No Lua ev6 twin: ev6 carries
				// no damage amounts. DORMANT until Spell.dbc ships the
				// 15286 proc entry.
				if ev.damage == 0 || ev.actorGUID == 0 {
					continue
				}
				selfHeal := uint32(uint64(ev.damage) * uint64(scriptProcEffAmount(aura, i)) / 100)
				partyHeal := selfHeal / 5
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 15290, casterGUID: ev.actorGUID, targetGUID: 0, bp0: partyHeal, bp0Set: true, bp1: selfHeal, bp1Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 34914 && i == 2 && eff.Aura == spellAuraDummy {
				// spell_pri_vampiric_touch::HandleProc
				// (spell_priest.cpp:1437-1442): PreventDefaultAction; on a
				// damage proc the actor casts Replenishment (57669) on
				// null. The null target is the spell's own implicit
				// targets (TARGET_UNIT_CASTER_AREA_PARTY) — the zero
				// target rides the cast path's fallback legs, not the
				// 40438 self-cast precedent. C++ CheckDummy (:1411-1414)
				// returns false for EFFECT_0, so only this EFFECT_2 arm
				// fires; the EFFECT_0 default leg no-ops on
				// TriggerSpell == 0. No Lua ev6 twin: ev6 fires once per
				// eligible effect with no effect index in its args, so a
				// handler would cast twice per proc. DORMANT until
				// Spell.dbc ships the 34914 proc entry.
				if ev.actorGUID == 0 {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 57669, casterGUID: ev.actorGUID, targetGUID: 0})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 28809 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pri_t3_4p_bonus::HandleProc
				// (spell_priest.cpp:1467-1472): PreventDefaultAction; the
				// actor casts Armor of Faith (28810) on the proc target
				// with the aura effect. No Lua ev6 twin: ev6 carries no
				// proc-target routing for this arm. DORMANT until
				// Spell.dbc ships the 28809 proc entry.
				if ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 28810, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 37594 && i == 0 && eff.Aura == spellAuraProcTriggerSpell {
				// spell_pri_t5_heal_2p_bonus::HandleProc + CheckProc
				// (spell_priest.cpp:1504-1524): PreventDefaultAction; on a
				// heal proc whose effective heal is positive and whose
				// heal target sits at full health (the overheal gate) the
				// aura HOLDER casts Item Efficiency (37595) on itself
				// with the aura effect. Placed before the generic
				// PROC_TRIGGER_SPELL arm, which would cast the DBC
				// trigger instead (the 62259 precedent); the
				// TriggerSpell == 0 gate below never sees it. The heal
				// is already applied when the proc loop runs (spells.go
				// heal leg), so the full-health read is post-heal, like
				// C++. No Lua ev6 twin: ev6 carries no heal amounts.
				// DORMANT until Spell.dbc ships the 37594 proc entry.
				if ev.effectiveHeal == 0 || triggerTargetGUID == 0 {
					continue
				}
				if !s.server.procTargetFullHealth(s.player.Map, s.player.InstanceID, triggerTargetGUID) {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 37595, casterGUID: s.playerGUID, targetGUID: s.playerGUID})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 70770 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_pri_t10_heal_2p_bonus::HandleProc
				// (spell_priest.cpp:1547-1576): PreventDefaultAction; on a
				// heal proc the actor casts Blessed Healing (70772) on the
				// proc target with BP0 = pct of the heal by the effect
				// amount, divided by the triggered spell's max ticks. The
				// zero-heal gate is the C++ null/zero-heal early return; a
				// missing 70772 row skips where C++ would assert (the
				// 49194 precedent). No Lua ev6 twin: ev6 carries no heal
				// amounts. DORMANT until Spell.dbc ships the 70770 proc
				// entry and the 70772 duration row.
				if ev.heal == 0 || ev.actorGUID == 0 || triggerTargetGUID == 0 {
					continue
				}
				if s.server == nil || s.server.Data == nil {
					continue
				}
				healSpell, found, err := s.server.Data.Spell(70772)
				if err != nil || !found {
					continue
				}
				ticks := s.spellMaxTicks(healSpell)
				if ticks == 0 {
					continue
				}
				amount := int64(ev.heal) * int64(scriptProcEffAmount(aura, i)) / 100 / int64(ticks)
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 70772, casterGUID: ev.actorGUID, targetGUID: triggerTargetGUID, bp0: uint32(amount), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 39367 && i == 1 && eff.Aura == spellAuraDummy {
				// spell_warl_seed_of_corruption_generic::HandleProc
				// (spell_warlock.cpp:1260-1283): PreventDefaultAction; a
				// damaging proc counts the damage down against the
				// EFFECT_1 amount — while the remainder stays positive
				// the aura survives with the reduced amount; at zero the
				// aura is removed and the caster casts Seed of
				// Corruption (32865) on the ACTION TARGET — the holder
				// on a taken event (Unit.cpp:10412: actor=attacker,
				// actionTarget=holder, procTarget=attacker) — triggered,
				// with the aura effect (CastSpellExtraArgs(aurEff) is
				// TRIGGERED_FULL_MASK, SpellDefines.h:166). The
				// zero-damage gate is the C++ null/zero-damage early
				// return. Lua ev6 twin: spell_warlock.lua registers
				// 39367 (ev6, :517-519); the Lua veto fires first,
				// so this leg is the Lua-off fallback. DORMANT until Spell.dbc
				// ships the 39367 proc entry.
				if ev.damage == 0 || i >= len(aura.Amounts) {
					continue
				}
				amount := aura.Amounts[i] - int32(ev.damage)
				if amount > 0 {
					aura.Amounts[i] = amount
					continue
				}
				s.removeAura(auraSpell.ID)
				actionTarget := procActionTargetGUID(ev.actorGUID, s.playerGUID, triggerTargetGUID)
				if aura.CasterGUID == 0 || actionTarget == 0 {
					continue
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 32865, casterGUID: aura.CasterGUID, targetGUID: actionTarget})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 63108 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_warl_siphon_life::OnProc + CheckProc
				// (spell_warlock.cpp:1353-1375): PreventDefaultAction; on
				// a damaging proc with the holder alive, the holder
				// casts Siphon Life Heal (63106) on itself with BP0 =
				// pct of the damage by the effect amount, plus the Glyph
				// of Siphon Life (56216, EFFECT_0 on the holder) pct —
				// triggered, with the aura effect (CastSpellExtraArgs
				// (aurEff) is TRIGGERED_FULL_MASK, SpellDefines.h:166).
				// The zero-damage gate and the alive gate are the C++
				// CheckProc. No Lua ev6 twin: spell_warlock.lua holds no
				// 63108 handler, and the Lua ev6 veto above would fire
				// first if one ever registers. DORMANT until Spell.dbc
				// ships the 63108 proc entry.
				if ev.damage == 0 || s.player == nil || s.player.Health == 0 {
					continue
				}
				amount := int64(ev.damage) * int64(scriptProcEffAmount(aura, i)) / 100
				if glyphAmt, ok := s.auraEffectAmount(56216, 0); ok {
					amount += amount * int64(glyphAmt) / 100
				}
				if amount < 0 {
					amount = 0
				}
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 63106, casterGUID: s.playerGUID, targetGUID: s.playerGUID, bp0: uint32(amount), bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if auraSpell.ID == 70844 && i == 0 && eff.Aura == spellAuraDummy {
				// spell_warr_item_t10_prot_4p_bonus::HandleProc
				// (spell_warrior.cpp:657-669): PreventDefaultAction; the
				// ACTION TARGET casts Stoicism (70845) on itself,
				// triggered, with BP0 = pct of its max health by the
				// EFFECT_1 CalcValue. C++ reads Effects[EFFECT_1]
				// explicitly (not the proc effect's amount), so the
				// trigger is EFFECT_0 and the pct rides Amounts[1];
				// a missing EFFECT_1 amount skips like a failed gate.
				// The action target is the holder on a taken event
				// (Unit.cpp:10412), the victim on a done event — the
				// literal C++ read either way. No Lua ev6 twin:
				// spell_warrior.lua holds no 70844 handler, and the Lua
				// ev6 veto above would fire first if one ever registers.
				// DORMANT until Spell.dbc ships the 70844 proc entry.
				if len(aura.Amounts) < 2 || aura.Amounts[1] <= 0 {
					continue
				}
				actionTarget := procActionTargetGUID(ev.actorGUID, s.playerGUID, triggerTargetGUID)
				if actionTarget == 0 {
					continue
				}
				maxHealth, _, _, ok := s.server.procTargetVitals(s.player.Map, s.player.InstanceID, actionTarget)
				if !ok || maxHealth == 0 {
					continue
				}
				bp0 := uint32(uint64(maxHealth) * uint64(aura.Amounts[1]) / 100)
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: 70845, casterGUID: actionTarget, targetGUID: actionTarget, bp0: bp0, bp0Set: true})
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
				continue
			}
			if eff.Aura == spellAuraDummy {
				if cast, ok := scriptAuraProcCast(auraSpell.ID, i, eff.Aura, ev.damage, scriptProcEffAmount(aura, i), ev.actorGUID, s.playerGUID, triggerTargetGUID, ev.eventSpell); ok {
					// The generic cast carries the triggering-aura
					// attribution (the C++ aurEff overload,
					// Spell.cpp:3068 m_triggeredByAuraSpell), like
					// the inline legs above (50421, 70844): the
					// dead-caster gate and LOS origin in
					// castSpellDirectWithOverrides read it.
					s.triggeredByAuraCast = true
					s.triggeredByAuraSpell = auraSpell.ID
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, cast)
					s.triggeredByAuraCast = false
					s.triggeredByAuraSpell = 0
					continue
				}
			}
			if eff.Aura == spellAuraProcTriggerDamage {
				// AuraEffect::HandleProcTriggerDamageAuraProc
				// (SpellAuraEffects.cpp:5738-5762) deals the effect's own
				// amount as direct spell damage — no triggered spell to
				// look up, no hit or crit roll.
				s.procTriggerDamageAuraProc(ctx, aura, auraSpell, i, triggerTargetGUID)
				continue
			}
			if eff.Aura == spellAuraRaidProcFromCharge || eff.Aura == spellAuraRaidProcFromChargeWithValue {
				// AuraEffect::HandleRaidProcFromChargeAuraProc /
				// HandleRaidProcFromChargeWithValueAuraProc
				// (SpellAuraEffects.cpp:5765-5858): the charge-jump proc.
				// The generic charge consume above already ran (C++
				// PrepareProcToTrigger, SpellAuras.cpp:2025-2043), so
				// aura.RemainingCharges is the post-prepare count C++
				// reads as jumps.
				s.procRaidProcFromCharge(ctx, aura, auraSpell, eff, i)
				continue
			}
			if eff.TriggerSpell == 0 || !procAuraCastsTrigger(eff.Aura) {
				// C++ HandleProcTriggerSpellAuraProc warns and returns when
				// the effect carries no triggered spell (SpellAuraEffects.cpp:5654-5661).
				continue
			}
			if auraSpell.ID == 71770 {
				// spell_putricide_ooze_tank_protection::HandleProc
				// (boss_professor_putricide.cpp:1017-1040): PreventDefaultAction
				// + the ACTION TARGET casts the DBC trigger spell on null
				// (self). The generic arm below would cast from the holder
				// onto the proc target instead.
				if actionTarget := procActionTargetGUID(ev.actorGUID, s.playerGUID, triggerTargetGUID); actionTarget != 0 {
					s.server.fireScriptProcCast(ctx, s.player.Map, s.player.InstanceID, scriptProcCast{spellID: eff.TriggerSpell, casterGUID: actionTarget, targetGUID: actionTarget})
				}
				continue
			}
			if eff.Aura == spellAuraProcTriggerSpell && eff.TriggerSpell == triggerReplenishLifeSpell && auraSpell.ID == spellVampiricAura {
				// SpellAuraEffects.cpp:5670-5705 — npcbot fork: Vampiric
				// Aura's proc trigger replaces the normal triggered-by-aura
				// cast with a plain triggered cast of 25155 carrying the
				// proc damage as base points (full when the trigger target
				// is the aura caster, quartered otherwise); zero damage
				// fizzles the trigger. No triggeredByAuraCast: C++ passes
				// plain extra args, not the aura effect.
				if ev.damage == 0 {
					continue
				}
				basePoint := ev.damage
				if triggerTargetGUID != aura.CasterGUID {
					basePoint /= 4
				}
				s.castSpellDirectWithBasePoint(ctx, eff.TriggerSpell, triggerTargetGUID, basePoint)
				continue
			}
			if eff.Aura == spellAuraProcTriggerSpellWithValue {
				// HandleProcTriggerSpellWithValueAuraProc passes the
				// triggering effect's own amount (SpellAuraEffects.cpp:5726-5728).
				basePoint := aura.Amount
				if i < len(aura.Amounts) && aura.Amounts[i] > 0 {
					basePoint = uint32(aura.Amounts[i])
				}
				// HandleProcTriggerSpellAuraProc passes the triggering aura
				// effect (SpellAuraEffects.cpp:5706), so m_triggeredByAuraSpell
				// is set — the DR group resolves the triggered variant
				// (Spell.cpp:2798).
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.castSpellDirectWithBasePoint(ctx, eff.TriggerSpell, triggerTargetGUID, basePoint)
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
			} else {
				s.triggeredByAuraCast = true
				s.triggeredByAuraSpell = auraSpell.ID
				s.castSpellDirect(ctx, eff.TriggerSpell, triggerTargetGUID)
				s.triggeredByAuraCast = false
				s.triggeredByAuraSpell = 0
			}
		}
		if disableProc {
			s.procDeep--
		}
		// Aura::TriggerProcOnEvent (SpellAuras.cpp:2209-2211): the aura is
		// removed only after all proc effects and after-proc handlers
		// complete — never before the effects fire.
		if chargesDepleted {
			s.removeAura(aura.SpellID)
		}
	}
}

// procTriggerDamageAuraProc mirrors
// AuraEffect::HandleProcTriggerDamageAuraProc
// (SpellAuraEffects.cpp:5738-5762): a SPELL_AURA_PROC_TRIGGER_DAMAGE (43)
// effect deals its own amount as direct spell damage of the aura spell's
// school on the proc target. The C++ arm goes straight from
// SpellDamageBonusDone into CalculateSpellDamageTaken, the damage mods, and
// the non-melee damage log — never a hit roll, never a crit roll — which the
// NoCrit pipeline leg reproduces; DealSpellDamage's kill and proc aftermath
// flows through the same shared path. The IsImmunedToDamage /
// SendTickImmune pre-check (SpellAuraEffects.cpp:5745-5749) runs below
// for player and creature trigger targets.
func (s *session) procTriggerDamageAuraProc(ctx context.Context, aura *activeAura, auraSpell wotlk.Spell, effIndex int, triggerTargetGUID uint64) {
	if aura == nil {
		return
	}
	// SendTickImmune pre-check: isolated/immune trigger target takes
	// nothing and the holder sends SMSG_SPELLORDAMAGE_IMMUNE.
	if s.server != nil && s.player != nil {
		schoolMask := auraSpell.SchoolMask
		if schoolMask == 0 {
			schoolMask = 1
		}
		immune := false
		if ts := s.server.findSessionByGUID(triggerTargetGUID); ts != nil && ts.player != nil {
			immune = ts.playerIsIsolated() || ts.isImmuneToDamageSpell(auraSpell, schoolMask)
		} else if vm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, triggerTargetGUID); vm != nil {
			vkey := creatureAuraKeyForMotion(vm)
			immune = s.server.creatureIsIsolated(vkey) || creatureImmuneToDamageSpell(s.server, vkey, auraSpell, schoolMask)
		}
		if immune {
			immunePkt := protocol.BuildSpellDamageImmune(s.playerGUID, triggerTargetGUID, auraSpell.ID)
			_ = s.write(uint16(protocol.OpcodeSMSG_SPELLORDAMAGE_IMMUNE), immunePkt, true)
			s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELLORDAMAGE_IMMUNE), immunePkt, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s)
			return
		}
	}
	basePoint := aura.Amount
	if effIndex >= 0 && effIndex < len(aura.Amounts) && aura.Amounts[effIndex] > 0 {
		basePoint = uint32(aura.Amounts[effIndex])
	}
	s.executeSpellDamageNoCrit(ctx, triggerTargetGUID, auraSpell.ID, basePoint, effIndex)
}

// procRaidProcFromCharge mirrors AuraEffect::HandleRaidProcFromChargeAuraProc
// (SpellAuraEffects.cpp:5765-5809) and
// HandleRaidProcFromChargeWithValueAuraProc (SpellAuraEffects.cpp:5811-5858):
// the 223/225 charge-jump proc (Shiver, Cold Stare, Prayer of Mending). The
// current aura expires on proc finish; when charges remain, the aura spell
// jumps to a random raid member or pet in radius with the remaining charge
// count, then the trigger spell fires on the current holder.
func (s *session) procRaidProcFromCharge(ctx context.Context, aura *activeAura, auraSpell wotlk.Spell, eff *wotlk.SpellEffect, effIndex int) {
	if s == nil || s.player == nil || aura == nil || eff == nil {
		return
	}
	triggerSpellID, ok := raidProcTriggerSpellID(auraSpell, eff)
	if !ok {
		return
	}
	// Capture live aura state before the expiry below drops the record.
	jumps := aura.RemainingCharges
	casterGUID := aura.CasterGUID
	spellID := aura.SpellID
	schoolMask := aura.SchoolMask
	durationMs := aura.DurationMs
	amount := aura.Amount
	if effIndex >= 0 && effIndex < len(aura.Amounts) && aura.Amounts[effIndex] > 0 {
		amount = uint32(aura.Amounts[effIndex])
	}
	// Current aura expires on proc finish (SetCharges(0) + SetUsingCharges,
	// SpellAuraEffects.cpp:5787-5788).
	s.removeAura(spellID)
	if jumps > 0 {
		// Next-target selection needs a live caster for CalcRadius
		// (SpellAuraEffects.cpp:5793-5794).
		if radius, ok := raidProcJumpRadius(s.server, s.player.Map, s.player.InstanceID, casterGUID, eff); ok {
			holder := raidProcHolder{
				guid: s.playerGUID, anchor: s,
				mapID: s.player.Map, instanceID: s.player.InstanceID,
				x: s.player.X, y: s.player.Y, z: s.player.Z,
				reach: playerCombatReachOrDefault(s.player.CombatReach),
				phase: luaRangePhase(s.currentPlayerPhaseMask()),
			}
			if targetGUID := s.server.nextRaidMemberOrPetGUID(holder, radius); targetGUID != 0 {
				// target->CastSpell(triggerTarget, GetId(), {this,
				// GetCasterGUID()}): the aura spell re-applies on the new
				// holder with the original caster. The 225 arm additionally
				// carries BP0 = the triggering amount and the original
				// caster (CastSpellExtraArgs, SpellAuraEffects.cpp:5791,
				// 5828-5830); Go's apply path takes the amount directly and
				// the explicit caster GUID.
				s.applyAuraToTarget(ctx, targetGUID, auraSpell, *eff, effIndex, durationMs, eff.AuraPeriod, amount, schoolMask, nil, false, casterGUID, false, 0, true, nil)
				// aura->SetCharges(jumps) on the freshly jumped aura
				// (SpellAuraEffects.cpp:5798-5799), player or creature
				// jump target alike.
				s.server.setJumpedAuraCharges(s.player.Map, s.player.InstanceID, targetGUID, auraSpell.ID, jumps)
			}
		}
	}
	// target->CastSpell(target, triggerSpellId, {this, GetCasterGUID()}):
	// the trigger fires on the current holder. Go's cast path has no
	// OriginalCaster slot, so the trigger runs with the holder as caster;
	// the original caster GUID rides triggeredByAuraCasterGUID into
	// castTriggerAuraCasterGUID, where the Prayer of Mending Heal leg
	// reads it (the holder-as-caster delta otherwise stands).
	s.triggeredByAuraCast = true
	s.triggeredByAuraSpell = auraSpell.ID
	s.triggeredByAuraCasterGUID = casterGUID
	s.castSpellDirect(ctx, triggerSpellID, s.playerGUID)
	s.triggeredByAuraCast = false
	s.triggeredByAuraSpell = 0
	s.triggeredByAuraCasterGUID = 0
}

// raidProcTriggerSpellID resolves the trigger spell for a 223/225 proc
// effect: the hardcoded Shiver/Cold Stare table
// (SpellAuraEffects.cpp:5765-5785) for 223, and Prayer of Mending's
// priest-family flags[1] & 0x20 gate (SpellAuraEffects.cpp:5813-5820)
// for 225. ok is false where C++ logs and returns before expiring the
// aura. Shared by the player arm above and the creature-holder arm
// (boss_ai.go creatureProcRaidProcFromCharge).
func raidProcTriggerSpellID(auraSpell wotlk.Spell, eff *wotlk.SpellEffect) (uint32, bool) {
	if eff == nil {
		return 0, false
	}
	if eff.Aura != spellAuraRaidProcFromChargeWithValue {
		switch auraSpell.ID {
		case 57949: // Shiver
			return 57952, true
		case 59978: // Shiver
			return 59979, true
		case 43593: // Cold Stare
			return 43594, true
		default:
			return 0, false
		}
	}
	if auraSpell.SpellFamilyName != spellFamilyPriest || len(auraSpell.SpellFamilyFlags) < 2 || auraSpell.SpellFamilyFlags[1]&0x20 == 0 {
		return 0, false
	}
	return 33110, true
}

// setJumpedAuraCharges is aura->SetCharges(jumps) on the freshly jumped
// raid-proc aura (SpellAuraEffects.cpp:5798-5799, 5833-5834): the charge
// count rides to the new holder whether the jump landed on a player
// session or a creature (pet) aura record.
func (srv *Server) setJumpedAuraCharges(mapID, instanceID uint32, targetGUID uint64, spellID uint32, jumps uint8) {
	if srv == nil || targetGUID == 0 {
		return
	}
	if ts := srv.findSessionByGUID(targetGUID); ts != nil {
		ts.castMu.Lock()
		if na := ts.activeAuras[spellID]; na != nil && !na.Stopped {
			na.RemainingCharges = jumps
		}
		ts.castMu.Unlock()
		return
	}
	if m := srv.findCreatureMotion(mapID, instanceID, targetGUID); m != nil {
		key := creatureAuraKeyForMotion(m)
		srv.auraMu.Lock()
		if na := srv.activeCreatureAuras[key][spellID]; na != nil && !na.Stopped {
			na.RemainingCharges = jumps
		}
		srv.auraMu.Unlock()
	}
}

// playerCombatReachOrDefault is the player twin of
// creatureMotion.combatReachOrDefault: a stored reach of 0 reads as the
// 1.5 default (the lua_player.go GetNextRandomRaidMember precedent).
func playerCombatReachOrDefault(reach float32) float32 {
	if reach <= 0 {
		return 1.5
	}
	return reach
}

// raidProcJumpRadius resolves the jump radius for a raid-proc-from-charge
// aura: SpellInfo::Effects[effIndex].CalcRadius(caster)
// (SpellAuraEffects.cpp:5793-5794, 5826-5827). The jump only happens
// with a live caster, mirroring the C++ GetCaster() gate; the holder's
// map/instance scope the creature-caster lookup so a pet holder
// resolves its caster on its own map.
func raidProcJumpRadius(srv *Server, mapID, instanceID uint32, casterGUID uint64, eff *wotlk.SpellEffect) (float32, bool) {
	if srv == nil || srv.Data == nil || eff == nil || casterGUID == 0 {
		return 0, false
	}
	var level uint32
	if cs := srv.findSessionByGUID(casterGUID); cs != nil && cs.player != nil {
		level = uint32(cs.player.Level)
	} else if uint16(casterGUID>>48) == 0xF130 {
		if m := srv.findCreatureMotion(mapID, instanceID, casterGUID); m != nil {
			level = m.Level
		} else {
			return 0, false
		}
	} else {
		return 0, false
	}
	radius, ok, err := srv.Data.SpellRadius(eff.RadiusIndex, level)
	if err != nil || !ok || radius <= 0 {
		return 0, false
	}
	return radius, true
}

// raidProcHolder is the GetNextRandomRaidMemberOrPet holder shape
// (Unit.cpp:6423-6439): the aura holder itself (guid, position, reach,
// phase) plus the anchor player whose group and pet slot define the
// candidate set — the holder when it is a player, its owner when it is
// a pet. charmerGUID is the pet holder's motion CharmerGUID (0 for a
// player holder, whose charm state reads from its charm auras).
type raidProcHolder struct {
	guid        uint64
	anchor      *session
	mapID       uint32
	instanceID  uint32
	x, y, z     float32
	reach       float32
	phase       uint32
	charmerGUID uint64
}

// nextRaidMemberOrPetGUID mirrors Unit::GetNextRandomRaidMemberOrPet
// (Unit.cpp:6423-6494): a random alive, non-hostile raid member or
// guardian pet within radius of the holder, excluding the holder
// itself. The pet push sits outside the member-eligibility guard
// (Unit.cpp:6462 vs 6466-6468 — the brace quirk): a member who is
// dead, out of range, cross-map, dueling, or charmed still contributes
// its guardian pet as a candidate, judged on the pet's own legs.
// Distance is IsWithinDistInMap (Object.cpp:1238-1241): same map,
// phase overlap (InSamePhase), and center distance within radius plus
// both combat reaches. The !IsHostileTo legs (Unit.cpp:6462, 6467)
// cover the duel opponent and its pet, a member or pet charmed by an
// enemy (the charmed unit takes the charmer's faction,
// Unit.cpp:11829-11830), and a holder charmed by an enemy, who sees
// the whole raid hostile except its own pet. Carried: the FFA-PvP and
// forced-reputation GetReactionTo terms (Object.cpp:2718-2792) have no
// Go read here, and a charmer whose faction template cannot resolve
// reads as an enemy. With no group the C++ legs return the holder's
// guardian pet (player holder) or the owner (pet holder) on distance
// alone — no alive or hostile check (Unit.cpp:6439-6452).
func (srv *Server) nextRaidMemberOrPetGUID(h raidProcHolder, radius float32) uint64 {
	if srv == nil || h.anchor == nil || h.anchor.player == nil || radius <= 0 {
		return 0
	}
	anchor := h.anchor
	holderIsAnchor := h.guid == anchor.playerGUID
	within := func(x, y, z, reach float32) bool {
		return distance3D(h.x, h.y, h.z, x, y, z) < float64(radius)+float64(h.reach)+float64(reach)
	}
	// Duel opponent (Object.cpp:2749-2751): both duel teams stamped.
	var duelOpponent uint64
	if anchor.duelPartner != 0 && anchor.player.DuelTeam != 0 {
		if opp := srv.findSessionByGUID(anchor.duelPartner); opp != nil && opp.player != nil && opp.player.DuelTeam != 0 {
			duelOpponent = anchor.duelPartner
		}
	}
	// charmerIsEnemy judges a charm caster against the anchor's side:
	// the holder, the anchor, and group members are friendly; the duel
	// opponent is hostile; anyone else is judged by faction (the
	// charmed unit carries the charmer's faction), with an
	// unresolvable charmer or faction reading as an enemy.
	charmerIsEnemy := func(charmerGUID uint64) bool {
		if charmerGUID == 0 || charmerGUID == h.guid || charmerGUID == anchor.playerGUID {
			return false
		}
		if charmerGUID == duelOpponent {
			return true
		}
		if cs := srv.findSessionByGUID(charmerGUID); cs != nil && cs.player != nil {
			if anchor.groupID != 0 && cs.groupID == anchor.groupID {
				return false
			}
			if tpl := cs.effectiveFactionTemplate(cs.player.Race); tpl != 0 && srv.Data != nil {
				if _, found, err := srv.Data.FactionTemplate(tpl); err == nil && found {
					return srv.playerHostileToUnit(anchor, tpl)
				}
			}
			return true
		}
		if cm := srv.findCreatureMotion(h.mapID, h.instanceID, charmerGUID); cm != nil {
			if cm.Faction != 0 && srv.Data != nil {
				if _, found, err := srv.Data.FactionTemplate(cm.Faction); err == nil && found {
					return srv.playerHostileToUnit(anchor, cm.Faction)
				}
			}
			return true
		}
		return true
	}
	// sessionCharmedByEnemy reads a player's charm state from its live
	// MOD_CHARM / AOE_CHARM / MOD_POSSESS aura records (the player has
	// no CharmerGUID field; the aura caster is the charmer,
	// SpellAuraEffects.cpp:2946-2958). A charm aura with no recorded
	// caster still proves the charm and reads as enemy-held.
	sessionCharmedByEnemy := func(sess *session) bool {
		if sess == nil || sess.player == nil {
			return false
		}
		sess.castMu.Lock()
		auras := make([]*activeAura, 0, len(sess.activeAuras))
		for _, aura := range sess.activeAuras {
			if aura != nil && !aura.Stopped {
				auras = append(auras, aura)
			}
		}
		sess.castMu.Unlock()
		for _, aura := range auras {
			if srv.auraHasEffectType(aura, spellAuraCharm) || srv.auraHasEffectType(aura, spellAuraAoeCharm) || srv.auraHasEffectType(aura, spellAuraModPossess) {
				if aura.CasterGUID == 0 || charmerIsEnemy(aura.CasterGUID) {
					return true
				}
			}
		}
		return false
	}
	holderCharmedByEnemy := charmerIsEnemy(h.charmerGUID)
	if holderIsAnchor && sessionCharmedByEnemy(anchor) {
		holderCharmedByEnemy = true
	}
	// guardianPet resolves one member's GetGuardianPet (Unit.cpp:6023-6036):
	// the pet-slot GUID whose motion carries the guardian mask, on the
	// holder's map (IsInMap, Object.cpp:1207-1212).
	guardianPet := func(owner *session) (*creatureMotion, uint64) {
		if owner == nil || owner.player == nil || owner.player.PetGUID == 0 {
			return nil, 0
		}
		m := srv.findCreatureMotion(h.mapID, h.instanceID, owner.player.PetGUID)
		if m == nil || !m.IsGuardian {
			return nil, 0
		}
		return m, owner.player.PetGUID
	}
	if anchor.groupID == 0 {
		// No group (Unit.cpp:6439-6452): distance legs only.
		if holderIsAnchor {
			if m, petGUID := guardianPet(anchor); m != nil && luaRangePhase(m.PhaseMask)&h.phase != 0 && within(m.X, m.Y, m.Z, m.combatReachOrDefault()) {
				return petGUID
			}
			return 0
		}
		if anchor.player.Map == h.mapID && anchor.player.InstanceID == h.instanceID &&
			luaRangePhase(anchor.currentPlayerPhaseMask())&h.phase != 0 &&
			within(anchor.player.X, anchor.player.Y, anchor.player.Z, playerCombatReachOrDefault(anchor.player.CombatReach)) {
			return anchor.playerGUID
		}
		return 0
	}
	var candidates []uint64
	considerPet := func(owner *session) {
		m, petGUID := guardianPet(owner)
		if m == nil || petGUID == h.guid || m.Health == 0 {
			return
		}
		if luaRangePhase(m.PhaseMask)&h.phase == 0 || !within(m.X, m.Y, m.Z, m.combatReachOrDefault()) {
			return
		}
		// !IsHostileTo(pet) (Unit.cpp:6467): the duel opponent's pet,
		// a pet charmed by an enemy, and — for a charmed holder —
		// every pet except its own.
		if owner.playerGUID == duelOpponent && duelOpponent != 0 {
			return
		}
		if charmerIsEnemy(m.CharmerGUID) {
			return
		}
		if holderCharmedByEnemy && !(holderIsAnchor && owner.playerGUID == anchor.playerGUID) {
			return
		}
		candidates = append(candidates, petGUID)
	}
	for _, member := range srv.getGroupSessions(anchor.groupID) {
		if member == nil || member.player == nil {
			continue
		}
		// Member leg (Unit.cpp:6462): alive, same map, phase overlap,
		// in radius, not the holder, not hostile (duel opponent,
		// enemy-charmed, or any member while the holder is
		// enemy-charmed).
		if member.playerGUID != h.guid && !holderCharmedByEnemy &&
			(member.playerGUID != duelOpponent || duelOpponent == 0) &&
			member.player.Map == h.mapID && member.player.InstanceID == h.instanceID &&
			member.player.Health != 0 &&
			luaRangePhase(member.currentPlayerPhaseMask())&h.phase != 0 &&
			within(member.player.X, member.player.Y, member.player.Z, playerCombatReachOrDefault(member.player.CombatReach)) &&
			!sessionCharmedByEnemy(member) {
			candidates = append(candidates, member.playerGUID)
		}
		// Pet leg (Unit.cpp:6466-6468): independent of the member
		// verdict above — the brace quirk.
		considerPet(member)
	}
	if len(candidates) == 0 {
		return 0
	}
	return candidates[rand.Intn(len(candidates))]
}
