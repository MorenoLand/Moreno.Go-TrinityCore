package world

import (
	"context"
	"math/rand/v2"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

const (
	spellAuraSchoolImmunity            uint32 = 39         // SPELL_AURA_SCHOOL_IMMUNITY (SpellAuraDefines.h:119) — was mislabeled as 2 (SPELL_AURA_MOD_POSSESS); corrected 2026-10-03 during the CheckCasterAuras audit
	spellAuraDamageImmunity            uint32 = 40         // SPELL_AURA_DAMAGE_IMMUNITY (SpellAuraDefines.h:120)
	spellAuraReflectSpells             uint32 = 28         // SPELL_AURA_REFLECT_SPELLS (SpellAuraDefines.h:108)
	spellAuraReflectSpellsSchool       uint32 = 74         // SPELL_AURA_REFLECT_SPELLS_SCHOOL (SpellAuraDefines.h:154)
	spellAuraModMaxAffectedTargets     uint32 = 277        // SPELL_AURA_MOD_MAX_AFFECTED_TARGETS (SpellAuraDefines.h:357)
	spellAuraModIgnoreShapeshift       uint32 = 275        // SPELL_AURA_MOD_IGNORE_SHAPESHIFT (SpellAuraDefines.h:355)
	spellAttr3IgnoreHitResult          uint32 = 0x00040000 // SPELL_ATTR3_IGNORE_HIT_RESULT (SharedDefines.h:541) — ATTR3 is Go's AttributesEx3 (Spell.dbc field 7 = AttributesExC)
	spellAttr3DeathPersistent          uint32 = 0x00100000 // SPELL_ATTR3_DEATH_PERSISTENT (SharedDefines.h:543) — auras with this attribute survive RemoveAllAurasOnDeath (Unit.cpp)
	spellAttr1UnaffectedBySchoolImmune uint32 = 0x00010000 // SPELL_ATTR1_UNAFFECTED_BY_SCHOOL_IMMUNE (SharedDefines.h:465) — ATTR1 is Go's AttributesEx (Spell.dbc field 5)
	mechanicBanish                     uint32 = 18         // MECHANIC_BANISH (SharedDefines.h:1375)
	mechanicShield                     uint32 = 19         // MECHANIC_SHIELD (SharedDefines.h:1376)
	mechanicInvulnerability            uint32 = 25         // MECHANIC_INVULNERABILITY (SharedDefines.h:1382)
	mechanicImmuneShield               uint32 = 29         // MECHANIC_IMMUNE_SHIELD (SharedDefines.h:1386)
	mechanicDisoriented                uint32 = 2          // MECHANIC_DISORIENTED (SharedDefines.h:1359)
	mechanicSilence                    uint32 = 9          // MECHANIC_SILENCE (SharedDefines.h:1366)
	mechanicStun                       uint32 = 12         // MECHANIC_STUN (SharedDefines.h:1369)
	mechanicFreeze                     uint32 = 13         // MECHANIC_FREEZE (SharedDefines.h:1370)
	mechanicKnockout                   uint32 = 14         // MECHANIC_KNOCKOUT (SharedDefines.h:1371)
	mechanicInterrupt                  uint32 = 26         // MECHANIC_INTERRUPT (SharedDefines.h:1383)
	spellAuraModDecreaseSpeed          uint32 = 33         // SPELL_AURA_MOD_DECREASE_SPEED (SpellAuraDefines.h:113)
	spellAuraModDisarm                 uint32 = 67         // SPELL_AURA_MOD_DISARM (SpellAuraDefines.h:147)
	spellAuraModDisarmOffhand          uint32 = 254        // SPELL_AURA_MOD_DISARM_OFFHAND (SpellAuraDefines.h:334)
	spellAuraModDisarmRanged           uint32 = 278        // SPELL_AURA_MOD_DISARM_RANGED (SpellAuraDefines.h:358)
	// Creature-side immunity writers (Creature::LoadTemplateImmunities,
	// Creature.cpp:2279-2313; flags_extra arms, Creature.cpp:634-638 /
	// 1184-1187; Totem::IsImmunedToSpellEffect, Totem.cpp:183-204).
	creatureTypeMechanical uint32 = 9     // CREATURE_TYPE_MECHANICAL (UnitMethods.h:1115)
	sentryStoneclawSpellID uint32 = 55277 // SENTRY_STONECLAW_SPELLID (Totem.h:35)
	sentryBindSightSpellID uint32 = 6277  // SENTRY_BIND_SIGHT_SPELLID (Totem.h:36)
	// m_spellImmune op slots (Unit::ApplySpellImmune, Unit.cpp:8268;
	// SharedDefines.h:1426-1432): the script-written rows the
	// creature:ApplySpellImmune event-surface bridge writes.
	immunityOpEffect   uint32 = 0 // IMMUNITY_EFFECT: SpellEffects
	immunityOpState    uint32 = 1 // IMMUNITY_STATE: AuraType
	immunityOpSchool   uint32 = 2 // IMMUNITY_SCHOOL: SpellSchoolMask
	immunityOpDamage   uint32 = 3 // IMMUNITY_DAMAGE: SpellSchoolMask
	immunityOpDispel   uint32 = 4 // IMMUNITY_DISPEL: DispelType
	immunityOpMechanic uint32 = 5 // IMMUNITY_MECHANIC: Mechanics
	immunityOpID       uint32 = 6 // IMMUNITY_ID: spell id
	// immunityOpRemovedBit marks a tombstone row: a script
	// ApplySpellImmune(0, op, type, false) removal of a spell-id-0 row
	// (Unit.cpp:8272-8280) also erases the flags_extra rows
	// Creature::LoadFromDB writes with spell id 0 (Creature.cpp:636-637,
	// 1185-1186), which Go derives from stats.FlagsExtra instead of
	// storing — the tombstone is how the derived arms learn the row was
	// removed (Supremus/Gurtogg/Deathwhisper taunt phases). It rides a
	// high-bit op key so presence folds on the real op never see it.
	immunityOpRemovedBit uint32 = 1 << 31

	mechanicPolymorph uint32 = 17 // MECHANIC_POLYMORPH (SharedDefines.h:1374)
)

// isTotalImmune mirrors Player::isTotalImmune (Player.cpp:24785-24798): any
// SPELL_AURA_SCHOOL_IMMUNITY (39) aura counts — C++ ORs the aura effects'
// misc values into immuneMask and tests (immuneMask & SPELL_SCHOOL_MASK_ALL)
// as a boolean, so any covered school (not just full coverage) trips it.
// The fold is per effect, not per record: a 39 effect that is not the
// record's stored type still counts (GetAuraEffectsByType, not the record).
func (s *session) isTotalImmune() bool {
	if s == nil || s.player == nil {
		return false
	}

	s.castMu.Lock()
	defer s.castMu.Unlock()

	var immuneMask uint32
	for _, aura := range s.activeAuras {
		if aura == nil {
			continue
		}
		spell, found := wotlk.Spell{}, false
		if s.server != nil && s.server.Data != nil {
			if sp, f, err := s.server.Data.Spell(aura.SpellID); err == nil && f {
				spell, found = sp, true
			}
		}
		immuneMask |= auraEffectMiscMask(aura, spell, found, spellAuraSchoolImmunity)
		if immuneMask&0x7F != 0 {
			return true
		}
	}
	return false
}

// playerGOImmunityBlocked is the GameObject-immunity predicate for the
// player GO gates (Spell.cpp:5181-5186, SpellEffects.cpp:1969,
// GameObject.cpp:1493): C++ reads the raw UNIT_FLAG_IMMUNE bit, and every
// player-session aura funnel now maintains it — live apply, self-apply,
// login restore, glyph load, and the pet-player branch — while every
// removal clears it only when no live 39 effect remains. The pure bit
// read is therefore C++-exact, and the live-aura scan leg is dropped.
func (s *session) playerGOImmunityBlocked() bool {
	if s == nil || s.player == nil {
		return false
	}
	return s.player.UnitFlags&unitFlagImmune != 0
}

// isImmuneToDamage determines whether the player is immune to damage of the given schoolMask.
// Mirrors TrinityCore Unit::IsImmunedToDamage(SpellSchoolMask) (Unit.cpp:7800-7816):
// full-coverage OR over the live SPELL_AURA_SCHOOL_IMMUNITY (39) misc values
// (m_spellImmune[IMMUNITY_SCHOOL]), then the SPELL_AURA_DAMAGE_IMMUNITY (40)
// misc OR (m_spellImmune[IMMUNITY_DAMAGE]). The misc value — not the granting
// spell's school — is the immune mask (ApplyAllSpellImmunitiesTo,
// SpellInfo.cpp:2860-2910). The hardcoded spell-ID arms below predate the
// live-aura fold and stay as belt-and-braces for auras whose rows may not
// have been recorded; they agree with the fold for non-piercing spells.
func (s *session) isImmuneToDamage(schoolMask uint32) bool {
	if s == nil || s.player == nil {
		return false
	}
	// Unit.cpp:7802-7803 — a zero mask never reports immune, ahead of
	// the hardcoded total-immunity arms below.
	if schoolMask == 0 {
		return false
	}

	s.castMu.Lock()
	defer s.castMu.Unlock()

	// 1. Total damage immunities (all damage schools)
	// Divine Shield (642), Ice Block (45438), Cyclone (33786), Banish (710, 18647).
	// Their granting misc is SPELL_SCHOOL_MASK_ALL (127), so the arm only
	// fires when the incoming mask is fully covered by it — a mask with
	// bits outside 127 falls through to the folds (Unit.cpp:7806-7813
	// full-coverage test).
	if schoolMask&^0x7F == 0 {
		totalImmunitySpells := []uint32{642, 45438, 33786, 710, 18647}
		for _, id := range totalImmunitySpells {
			if _, ok := s.auras[id]; ok {
				return true
			}
			if _, ok := s.activeAuras[id]; ok {
				return true
			}
		}
	}

	// 2. Physical damage immunity
	// Blessing of Protection (1022, 5599, 10278) / Hand of Protection.
	// Unit.cpp:7811-7814 requires full coverage: BoP alone covers only
	// physical, so a multi-school mask must fall through to the folds
	// below instead of reporting immune here.
	if schoolMask == 1 {
		bopSpells := []uint32{1022, 5599, 10278}
		for _, id := range bopSpells {
			if _, ok := s.auras[id]; ok {
				return true
			}
			if _, ok := s.activeAuras[id]; ok {
				return true
			}
		}
	}

	// 3. Live-aura + script-row folds, C++-exact: misc-based full
	// coverage, no pierce filter (the mask overload has no spell to
	// pierce with). Unit.cpp:7806-7813.
	scriptSchool, scriptDamage := s.playerScriptDamageImmunityMasksLocked(wotlk.Spell{}, schoolMask)
	if (s.immuneSchoolMaskLocked(wotlk.Spell{}, schoolMask)|scriptSchool)&schoolMask == schoolMask {
		return true
	}
	if (s.immuneDamageMaskLocked()|scriptDamage)&schoolMask == schoolMask {
		return true
	}

	return false
}

// immuneSchoolMaskLocked is the Unit.cpp:7831-7841 fold over live aura-39
// rows: each entry whose misc overlaps schoolMask contributes its misc,
// unless the incoming spell pierces that entry's granting aura
// (SpellInfo::CanPierceImmuneAura per entry). The fold is per effect, not
// per record — m_spellImmune[IMMUNITY_SCHOOL] holds one row per 39 effect.
// Caller holds castMu.
func (s *session) immuneSchoolMaskLocked(spell wotlk.Spell, schoolMask uint32) uint32 {
	var mask uint32
	for _, aura := range s.activeAuras {
		if aura == nil {
			continue
		}
		immuneSpell, found := wotlk.Spell{}, false
		if s.server != nil && s.server.Data != nil {
			if sp, f, err := s.server.Data.Spell(aura.SpellID); err == nil && f {
				immuneSpell, found = sp, true
			}
		}
		if found && canSpellPierceImmuneAura(spell, immuneSpell) {
			continue
		}
		if misc := auraEffectMiscMask(aura, immuneSpell, found, spellAuraSchoolImmunity); misc&schoolMask != 0 {
			mask |= misc
		}
	}
	return mask
}

// immuneDamageMaskLocked is the Unit.cpp:7844-7847 fold: the OR of the live
// aura-40 (SPELL_AURA_DAMAGE_IMMUNITY) misc school masks, per effect like
// the school fold. Caller holds castMu.
func (s *session) immuneDamageMaskLocked() uint32 {
	var mask uint32
	for _, aura := range s.activeAuras {
		if aura == nil {
			continue
		}
		spell, found := wotlk.Spell{}, false
		if s.server != nil && s.server.Data != nil {
			if sp, f, err := s.server.Data.Spell(aura.SpellID); err == nil && f {
				spell, found = sp, true
			}
		}
		mask |= auraEffectMiscMask(aura, spell, found, spellAuraDamageImmunity)
	}
	return mask
}

// playerScriptSpellImmuneRowsLocked snapshots the player's script-written
// immunity rows (Unit::ApplySpellImmune, Unit.cpp:8268) for a fold that
// needs the granting spell per row. Caller holds castMu; the snapshot
// follows the playerSpellImmunityMasks pattern (spellImmuneMu taken
// under castMu, as playerSpellImmuneHas does).
func (s *session) playerScriptSpellImmuneRowsLocked() map[uint64][]uint32 {
	if s == nil {
		return nil
	}
	s.spellImmuneMu.Lock()
	defer s.spellImmuneMu.Unlock()
	rows := make(map[uint64][]uint32, len(s.spellImmuneRows))
	for k, ids := range s.spellImmuneRows {
		rows[k] = ids
	}
	return rows
}

// playerScriptDamageImmunityMasksLocked is the script-row half of
// Unit::IsImmunedToDamage (Unit.cpp:7829-7847) for the player twin: the
// (school, damage) masks from spellImmuneRows (Unit::ApplySpellImmune,
// Unit.cpp:8268), mirroring creatureImmuneToDamageSpell's script fold.
// The school fold is per-row with the CanPierceImmuneAura filter on the
// granting spell (Unit.cpp:7831-7841); the damage fold needs no pierce
// (Unit.cpp:7844-7847). The mask overload passes a zero spell, whose
// pierce test never fires (canSpellPierceImmuneAura). Caller holds
// castMu.
func (s *session) playerScriptDamageImmunityMasksLocked(spell wotlk.Spell, schoolMask uint32) (uint32, uint32) {
	if s == nil {
		return 0, 0
	}
	rows := s.playerScriptSpellImmuneRowsLocked()
	var school, damage uint32
	for k, ids := range rows {
		switch uint32(k >> 32) {
		case immunityOpSchool:
			bit := uint32(k)
			if bit&schoolMask == 0 {
				continue
			}
			for _, id := range ids {
				var immuneSpell wotlk.Spell
				if id != 0 && s.server != nil && s.server.Data != nil {
					if sp, found, err := s.server.Data.Spell(id); err == nil && found {
						immuneSpell = sp
					}
				}
				if !canSpellPierceImmuneAura(spell, immuneSpell) {
					school |= bit
				}
			}
		case immunityOpDamage:
			damage |= uint32(k)
		}
	}
	return school, damage
}

// isImmuneToDamageSpell mirrors Unit::IsImmunedToDamage(SpellInfo const*)
// (Unit.cpp:7818-7860): the attribute gates run before any aura fold, and
// the school-immunity fold applies the per-entry CanPierceImmuneAura filter.
// A spell with zero school mask never immunizes via this path
// (Unit.cpp:7830).
func (s *session) isImmuneToDamageSpell(spell wotlk.Spell, schoolMask uint32) bool {
	if s == nil || s.player == nil {
		return false
	}
	// C++ reads spellInfo->GetSchoolMask() (Unit.cpp:7830), whose load
	// strips NORMAL from hybrid masks (SpellMgr.cpp:2831-2833): derive
	// the mask from the spell and ignore the caller's. A zero spell
	// keeps the parameter (the mask-overload twin).
	if spell.ID != 0 {
		schoolMask = normalizeSchoolMask(spell.SchoolMask)
	}
	if schoolMask == 0 {
		return false
	}
	// Unit.cpp:7824-7825 — e.g. 40175.
	if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 &&
		spell.AttributesEx3&spellAttr3IgnoreHitResult != 0 {
		return false
	}
	// Unit.cpp:7827-7828.
	if spell.AttributesEx&spellAttr1UnaffectedBySchoolImmune != 0 ||
		spell.AttributesEx1&spellAttr2UnaffectedByAuraSchoolImmune != 0 {
		return false
	}

	s.castMu.Lock()
	defer s.castMu.Unlock()

	// Hardcoded total/physical arms for presence-only records the folds
	// below cannot see, gated to the fold semantics: the total arms'
	// granting misc is SPELL_SCHOOL_MASK_ALL (127), so the normalized
	// mask must be fully covered by it, and each arm runs the per-entry
	// CanPierceImmuneAura test the school fold applies
	// (Unit.cpp:7831-7841).
	if schoolMask&^0x7F == 0 {
		totalImmunitySpells := []uint32{642, 45438, 33786, 710, 18647}
		for _, id := range totalImmunitySpells {
			if _, ok := s.auras[id]; ok && !s.spellPiercesImmunityGrant(spell, id) {
				return true
			}
			if _, ok := s.activeAuras[id]; ok && !s.spellPiercesImmunityGrant(spell, id) {
				return true
			}
		}
	}
	// Blessing of Protection covers physical only: full coverage means
	// the normalized mask is exactly NORMAL.
	if schoolMask == 1 {
		for _, id := range []uint32{1022, 5599, 10278} {
			if _, ok := s.auras[id]; ok {
				return true
			}
			if _, ok := s.activeAuras[id]; ok {
				return true
			}
		}
	}

	// Unit.cpp:7831-7841 — full coverage required.
	scriptSchool, scriptDamage := s.playerScriptDamageImmunityMasksLocked(spell, schoolMask)
	if (s.immuneSchoolMaskLocked(spell, schoolMask)|scriptSchool)&schoolMask == schoolMask {
		return true
	}
	// Unit.cpp:7844-7847.
	if (s.immuneDamageMaskLocked()|scriptDamage)&schoolMask == schoolMask {
		return true
	}
	return false
}

// mechanicImmuneMaskGranted mirrors the per-effect MechanicImmuneMask rows
// (SpellInfo::_LoadImmunityInfo, SpellInfo.cpp:2592-2818) exactly as
// SpellInfo::ApplyAllSpellImmunitiesTo writes them into
// m_spellImmune[IMMUNITY_MECHANIC] (SpellInfo.cpp:2883-2891): the union of
// mechanicImmuneMaskForEffect over every effect of the spell. The
// SPELL_ATTR5_USABLE_WHILE_* bits are deliberately EXCLUDED — C++ ORs those
// into _allowedMechanicMask only (SpellInfo.cpp:2822-2856), never into the
// per-effect ImmunityInfo rows the live immunity evals consult. The live
// evals below must use this, not spellAllowedMechanicMask (whose ATTR5 bits
// would wrongly grant mechanic immunity — e.g. a USABLE_WHILE_STUNNED spell
// reporting stun immunity); spellAllowedMechanicMask stays the correct mask
// for the CheckCast mechanicCheck path (Spell.cpp:6309), the one C++
// consumer of GetAllowedMechanicMask.
func mechanicImmuneMaskGranted(spell wotlk.Spell) uint32 {
	var mask uint32
	for _, eff := range spell.Effects {
		mask |= mechanicImmuneMaskForEffect(spell, eff)
	}
	return mask
}

// addPlayerSpellImmuneRow is the player twin of addCreatureSpellImmuneRow
// (Unit::ApplySpellImmune, Unit.cpp:8268): it appends grantingSpellID under
// key (op<<32|immType) unless already present, so a refreshed aura re-firing
// the linked apply arm cannot stack duplicate rows. It takes only
// spellImmuneMu, never castMu, so callers holding castMu keep the
// castMu -> spellImmuneMu order the immunity eval uses.
func (s *session) addPlayerSpellImmuneRow(op, immType, grantingSpellID uint32) {
	if s == nil {
		return
	}
	s.spellImmuneMu.Lock()
	defer s.spellImmuneMu.Unlock()
	if s.spellImmuneRows == nil {
		s.spellImmuneRows = map[uint64][]uint32{}
	}
	k := uint64(op)<<32 | uint64(immType)
	for _, id := range s.spellImmuneRows[k] {
		if id == grantingSpellID {
			return
		}
	}
	s.spellImmuneRows[k] = append(s.spellImmuneRows[k], grantingSpellID)
}

// removePlayerSpellImmuneRows is the apply=false twin of
// addPlayerSpellImmuneRow: it erases every row under (op<<32|immType)
// granted by grantingSpellID, matching C++'s equal_range erase of entries
// whose value is the granting spell (Unit.cpp:8272-8280).
func (s *session) removePlayerSpellImmuneRows(op, immType, grantingSpellID uint32) {
	if s == nil {
		return
	}
	s.spellImmuneMu.Lock()
	defer s.spellImmuneMu.Unlock()
	if s.spellImmuneRows == nil {
		return
	}
	k := uint64(op)<<32 | uint64(immType)
	ids := s.spellImmuneRows[k]
	kept := ids[:0]
	for _, id := range ids {
		if id != grantingSpellID {
			kept = append(kept, id)
		}
	}
	if len(kept) == 0 {
		delete(s.spellImmuneRows, k)
	} else {
		s.spellImmuneRows[k] = kept
	}
}

// playerSpellImmuneHas reports whether the player rows contain any entry
// for (op, immType) — the Go twin of m_spellImmune[op].count(immType) > 0.
// Callers hold castMu (the immunity eval) or no lock (the linked arms use
// the row writers, not this read).
func (s *session) playerSpellImmuneHas(op, immType uint32) bool {
	if s == nil {
		return false
	}
	s.spellImmuneMu.Lock()
	defer s.spellImmuneMu.Unlock()
	return len(s.spellImmuneRows[uint64(op)<<32|uint64(immType)]) > 0
}

// isImmuneToSpell determines whether the player is immune to the effects of an incoming spell.
// Mirrors TrinityCore Unit::IsImmunedToSpell (Unit.cpp:7852-7922), the
// whole-spell immunity gate C++ consults in Unit::AddAura (Unit.cpp:12282)
// before applying any aura of the spell. The pre-existing arms below
// (Cyclone/Banish, Divine Shield, Anti-Magic Shell,
// Cloak of Shadows, school/damage aura scan) are the Go engine's live
// approximations of the C++ state/mechanic immunity model; the
// UNAFFECTED_BY_INVULNERABILITY arm keeps its C++ position ahead of the
// state/mechanic arms (Unit.cpp:7861-7862 — even Banish's mechanic list sits
// below it), and the structured arms (IMMUNITY_DISPEL / IMMUNITY_MECHANIC /
// the all-effects fold / the school fold) run after them in C++ order. The
// IMMUNITY_ID arm sits ahead of the gate, as in C++ (:7858-7862): its only
// player-side writer is the spell_linked_spell negative row at aura apply
// (SpellAuras.cpp:1341), stored in spellImmuneRows and cleared at remove
// (:1371-1372); the creature twin writes ScriptSpellImmune rows.
func (s *session) isImmuneToSpell(spell wotlk.Spell, caster *session) bool {
	return s.isImmuneToSpellFiltered(spell, caster, true, nil)
}

// isImmuneToSpellCreatureCaster mirrors Unit::IsImmunedToSpell for a
// creature caster, which has no player session: the friendly verdict
// comes from the caller (creatureFriendlyToTarget), so the school-fold
// exemption (Unit.cpp:7909) keys on the live caster's friendliness
// instead of a nil session forcing the arm to apply. Only the school
// fold reads the override — the ID/dispel/mechanic/all-effects arms
// never depended on the caster — so a positive spell on a friendly
// target is now gated on those arms alone, as in C++.
func (s *session) isImmuneToSpellCreatureCaster(spell wotlk.Spell, friendly bool) bool {
	return s.isImmuneToSpellFiltered(spell, nil, true, &friendly)
}

// isImmuneToSpellNoHarmfulGate mirrors Unit::IsImmunedToSpell for the
// reflect return-trip roll (Spell.cpp:2178 -> Object.cpp:2617-2627): the C++
// immunity check has no positivity/harmfulness gate — a reflected positive
// spell still reports ReflectResult=IMMUNE on an immune caster, so the
// return trip lands nothing — which the hit-path twin's harmful bail would
// wrongly soften to NONE.
func (s *session) isImmuneToSpellNoHarmfulGate(spell wotlk.Spell, caster *session) bool {
	return s.isImmuneToSpellFiltered(spell, caster, false, nil)
}

// removeOwnBanishOnImmuneMiss is the spell_warl_banish BeforeHit arm
// (spell_warlock.cpp:155-167, registered at :170): a Banish cast whose
// hit resolves SPELL_MISS_IMMUNE removes the caster's own Banish aura
// from the target. GetAura(Id, casterGUID) matches the exact spell ID
// and caster only, so another caster's Banish and the other rank's
// Banish survive; the script returns on any other miss, so IMMUNE2,
// reflect, and evade never remove. The miss stands (hitTargets stays
// empty), so the recast cancels instead of refreshing.
func (s *session) removeOwnBanishOnImmuneMiss(spellID uint32, targetGUID uint64, casterGUID uint64) {
	if s == nil || s.server == nil || casterGUID == 0 || (spellID != 710 && spellID != 18647) {
		return
	}
	if targetSess := s.server.findSessionByGUID(targetGUID); targetSess != nil {
		targetSess.castMu.Lock()
		own := false
		if aura := targetSess.activeAuras[spellID]; aura != nil && !aura.Stopped && aura.CasterGUID == casterGUID {
			own = true
		}
		targetSess.castMu.Unlock()
		if own {
			targetSess.removeAuraWithMode(spellID, auraRemoveByDefault)
		}
		return
	}
	if s.player == nil {
		return
	}
	key := creatureAuraKeyForPlayer(*s.player, targetGUID)
	s.server.auraMu.Lock()
	own := false
	if auras, ok := s.server.activeCreatureAuras[key]; ok {
		if aura := auras[spellID]; aura != nil && !aura.Stopped && aura.CasterGUID == casterGUID {
			own = true
		}
	}
	s.server.auraMu.Unlock()
	if own {
		s.server.removeCreatureAuraWithMode(key, spellID, auraRemoveByDefault)
	}
}

// spellPiercesImmunityGrant runs the school fold's pierce test for a
// hardcoded immunity arm: whether spell pierces the immunity granted by
// grantID's aura (SpellInfo::CanPierceImmuneAura, SpellInfo.cpp:1336-1361).
// An unresolvable granting spell cannot be pierced (the zero-Spell twin of
// a nil immuneSpellInfo), so the arm keeps its old behavior where the DBC
// row is absent.
func (s *session) spellPiercesImmunityGrant(spell wotlk.Spell, grantID uint32) bool {
	if s == nil || s.server == nil || s.server.Data == nil {
		return false
	}
	grant, found, err := s.server.Data.Spell(grantID)
	if err != nil || !found {
		return false
	}
	return canSpellPierceImmuneAura(spell, grant)
}

// hardcodedSchoolImmunityArmApplies gates a presence-only hardcoded
// school-immunity arm (s.auras records the live-aura fold cannot see) to
// the C++ school-fold semantics (Unit.cpp:7900-7922): the normalized
// incoming mask must be non-zero and fully covered by coverMask (the
// granting aura's misc — 127 total, 126 magic), the spell must not
// pierce the granting aura, and, for the Divine Shield/Ice Block/AMS/
// Cloak arms, the school leg's positivity/friendly condition must hold,
// with an unresolvable granting spell counting as condition-true (the
// fold's !found leg). Caller holds castMu.
func (s *session) hardcodedSchoolImmunityArmApplies(spell wotlk.Spell, grantID, normalizedMask, coverMask uint32, casterFriendly, positivityGate bool) bool {
	if normalizedMask == 0 || normalizedMask&^coverMask != 0 {
		return false
	}
	if s.spellPiercesImmunityGrant(spell, grantID) {
		return false
	}
	if !positivityGate {
		return true
	}
	grantKnown, grantPositive := false, false
	if s.server != nil && s.server.Data != nil {
		if grant, found, err := s.server.Data.Spell(grantID); err == nil && found {
			grantKnown, grantPositive = true, spellIsPositive(grant)
		}
	}
	return !grantKnown || !grantPositive || !spellIsPositive(spell) || !casterFriendly
}

func (s *session) isImmuneToSpellFiltered(spell wotlk.Spell, caster *session, requireHarmful bool, friendlyOverride *bool) bool {
	if s == nil || s.player == nil {
		return false
	}

	s.castMu.Lock()
	defer s.castMu.Unlock()

	// Unit.cpp:7858-7862 — IMMUNITY_ID ahead of the
	// UNAFFECTED_BY_INVULNERABILITY gate: a single-spell immunity blocks
	// even a piercing spell, while the dispel arm below sits behind it.
	if s.playerSpellImmuneHas(immunityOpID, spell.ID) {
		return true
	}

	// Unit.cpp:7861-7862 — invulnerability-piercing spells are never immune,
	// ahead of every state/mechanic list.
	if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 {
		return false
	}

	harmful := !spellIsPositive(spell)
	// GetSchoolMask normalization (SpellMgr.cpp:2831-2833) for every
	// school-mask read below, and the caster-friendliness verdict the
	// school fold and the hardcoded arms share (Unit.cpp:7909).
	normalizedSchoolMask := normalizeSchoolMask(spell.SchoolMask)
	casterFriendly := caster != nil && s.isFriendlyToPlayer(caster)
	if friendlyOverride != nil {
		casterFriendly = *friendlyOverride
	}

	// Cyclone (33786) and Banish (710, 18647) make the unit immune to ALL spells (beneficial or harmful),
	// including a re-cast Banish on a banished target: C++ has no self-exemption in
	// IsImmunedToSpell (Unit.cpp:7852-7922) — their immunity arrives via the
	// school fold below (39 rows) — so these arms run through the same
	// CanPierceImmuneAura test the fold uses (SpellInfo.cpp:1336-1361):
	// a school-piercing spell still reports immune when the granting
	// spell's mechanic is IMMUNE_SHIELD/INVULNERABILITY/BANISH, and an
	// unresolvable granting spell cannot be pierced, preserving the old
	// behavior where the DBC row is absent. The arms also require the
	// normalized school mask to be non-zero and covered by the granting
	// misc (127), as the fold's full-coverage test does — a zero-school
	// spell never immunizes through the school list.
	if _, ok := s.auras[33786]; ok {
		if s.hardcodedSchoolImmunityArmApplies(spell, 33786, normalizedSchoolMask, 0x7F, casterFriendly, false) {
			return true
		}
	}
	if _, ok := s.activeAuras[33786]; ok {
		if s.hardcodedSchoolImmunityArmApplies(spell, 33786, normalizedSchoolMask, 0x7F, casterFriendly, false) {
			return true
		}
	}
	if s.hasAuraInLock(710) {
		if s.hardcodedSchoolImmunityArmApplies(spell, 710, normalizedSchoolMask, 0x7F, casterFriendly, false) {
			return true
		}
	}
	if s.hasAuraInLock(18647) {
		if s.hardcodedSchoolImmunityArmApplies(spell, 18647, normalizedSchoolMask, 0x7F, casterFriendly, false) {
			return true
		}
	}

	// Unit.cpp:7864-7876 run ahead of the requireHarmful bail: C++ checks
	// the dispel and spell-level mechanic arms with no positivity gate, so
	// a positive spell carrying a DispelType/Mechanic still reports immune
	// on a matching row.
	// Unit.cpp:7864-7868 — IMMUNITY_DISPEL: the list holds dispel types
	// written by SPELL_AURA_DISPEL_IMMUNITY (41) effects
	// (SpellInfo::_LoadImmunityInfo, SpellInfo.cpp:2786-2788 — misc is the
	// dispel type), derived here live from the active auras.
	if spell.DispelType != 0 {
		dispelImmune := false
		for _, aura := range s.activeAuras {
			if aura == nil {
				continue
			}
			// Stored leg: the recorded effect's row survives a missing
			// DBC row, as in the school fold above; the mask-gated scan
			// below covers the remaining effects when the row is known.
			if aura.AuraType == spellAuraDispelImmunity && uint32(aura.MiscValue) == spell.DispelType {
				dispelImmune = true
				break
			}
			if s.server == nil || s.server.Data == nil {
				continue
			}
			auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
			if err != nil || !found {
				continue
			}
			for index, eff := range auraSpell.Effects {
				if aura.EffectMask != 0 && aura.EffectMask&(1<<uint(index)) == 0 {
					continue
				}
				if eff.Effect == spellEffectApplyAura && eff.Aura == spellAuraDispelImmunity && uint32(eff.MiscValue) == spell.DispelType {
					dispelImmune = true
					break
				}
			}
			if dispelImmune {
				break
			}
		}
		if dispelImmune {
			return true
		}
	}
	// Script-written IMMUNITY_DISPEL rows (Unit.cpp:7864-7868),
	// mirroring the creature twin's script arm.
	if spell.DispelType != 0 && s.playerSpellImmuneHas(immunityOpDispel, spell.DispelType) {
		return true
	}

	// Unit.cpp:7871-7876 — IMMUNITY_MECHANIC (spell-level mechanic): writers
	// are the SPELL_AURA_MECHANIC_IMMUNITY (77) effects (the
	// _LoadImmunityInfo carve-outs SpellInfo.cpp:2750-2780) and the
	// SPELL_AURA_MECHANIC_IMMUNITY_MASK (147) miscVal table
	// (SpellInfo.cpp:2594-2724, mechanicImmuneMask147) — the raw misc bits
	// are NOT a mechanic mask in C++, and the ATTR5 usable-while bits never
	// enter these rows (they feed _allowedMechanicMask only), so the eval
	// uses mechanicImmuneMaskGranted, not spellAllowedMechanicMask. The
	// scan is per mask-covered effect (auraMechanicImmuneMask), not the
	// stored type: C++ writes one IMMUNITY_MECHANIC row per 77/147 effect
	// (SpellInfo.cpp:2883-2891), so a mechanic effect that is not the
	// record's stored type still grants at spell level.
	if spell.Mechanic != 0 && s.server != nil && s.server.Data != nil {
		mechanicImmune := false
		for _, aura := range s.activeAuras {
			if aura == nil {
				continue
			}
			auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
			if err != nil || !found {
				if auraMechanicImmuneMask(aura, wotlk.Spell{}, false)&(1<<spell.Mechanic) != 0 {
					mechanicImmune = true
					break
				}
				continue
			}
			if auraMechanicImmuneMask(aura, auraSpell, found)&(1<<spell.Mechanic) != 0 {
				mechanicImmune = true
				break
			}
		}
		if mechanicImmune {
			return true
		}
	}
	// Script-written IMMUNITY_MECHANIC rows (Unit.cpp:7871-7876): the
	// mounted-flight aura's polymorph row (SpellAuraEffects.cpp:3047-3050)
	// lands here — a mounted-flying player is immune to Polymorph.
	if spell.Mechanic != 0 && s.playerSpellImmuneHas(immunityOpMechanic, spell.Mechanic) {
		return true
	}

	// Unit.cpp:7900-7922 school fold over the live aura-39 rows: the
	// gate is the effect's MiscValue (SpellInfo::_LoadImmunityInfo,
	// SpellInfo.cpp:2785), not the granting spell's SchoolMask, full
	// coverage is required, and the positivity/friendly/pierce gates
	// apply. IMMUNITY_DAMAGE has no arm in IsImmunedToSpell (damage
	// immunity is consulted only by IsImmunedToDamage), so a live
	// aura-40 row no longer blocks whole-spell application here.
	if schoolMask := normalizedSchoolMask; schoolMask != 0 {
		var schoolImmunityMask uint32
		for _, aura := range s.activeAuras {
			if aura == nil {
				continue
			}
			// Per-effect misc, not the record's: a 39 effect that is not
			// the stored type still writes its IMMUNITY_SCHOOL row.
			immuneSpell, found := wotlk.Spell{}, false
			if s.server != nil && s.server.Data != nil {
				if sp, f, err := s.server.Data.Spell(aura.SpellID); err == nil && f {
					immuneSpell, found = sp, true
				}
			}
			misc := auraEffectMiscMask(aura, immuneSpell, found, spellAuraSchoolImmunity)
			if misc&schoolMask == 0 {
				continue
			}
			if (found && !spellIsPositive(immuneSpell)) || !spellIsPositive(spell) || !casterFriendly {
				if !found || !canSpellPierceImmuneAura(spell, immuneSpell) {
					schoolImmunityMask |= misc
				}
			}
		}
		// Script-written IMMUNITY_SCHOOL rows (Unit.cpp:7888-7919),
		// mirroring creatureImmuneToSpell's per-row fold: whole masks
		// like SPELL_SCHOOL_MASK_MAGIC ride the same positivity /
		// friendly / pierce gates as the live-aura rows.
		if rows := s.playerScriptSpellImmuneRowsLocked(); len(rows) > 0 {
			for k, ids := range rows {
				if uint32(k>>32) != immunityOpSchool {
					continue
				}
				bit := uint32(k)
				if bit&schoolMask == 0 {
					continue
				}
				for _, id := range ids {
					var immuneSpell wotlk.Spell
					immuneKnown := false
					if id != 0 && s.server != nil && s.server.Data != nil {
						if sp, found, err := s.server.Data.Spell(id); err == nil && found {
							immuneSpell, immuneKnown = sp, true
						}
					}
					if (immuneKnown && !spellIsPositive(immuneSpell)) || !spellIsPositive(spell) || !casterFriendly {
						if !canSpellPierceImmuneAura(spell, immuneSpell) {
							schoolImmunityMask |= bit
						}
					}
				}
			}
		}
		if schoolImmunityMask&schoolMask == schoolMask {
			return true
		}
	}

	// Unit.cpp:7884-7898 — immune to the whole spell when immune to all of
	// its effects, via the per-effect model. immuneToAllEffects starts
	// true in C++, so a zero-effect spell reports immune here too; the
	// IMMUNE2 strip helpers keep their anyEffect guard (AddUnitTarget
	// returns at the "no effects left" gate, Spell.cpp:2105), but this
	// whole-spell gate does not.
	snap := s.immuneAuraSnapshotLocked()
	immuneToAllEffects := true
	for i := range spell.Effects {
		if spell.Effects[i].Effect == 0 {
			continue
		}
		if !immunedToSpellEffectEval(spell, i, s, caster, snap, friendlyOverride) {
			immuneToAllEffects = false
			break
		}
	}
	if immuneToAllEffects {
		return true
	}

	// Unit.cpp:7880-7922 order: the per-effect loop and the school fold
	// run with no positivity/harmfulness gate (only their own gates: the
	// 267 harmful leg inside the per-effect eval, and the
	// immune-spell-positive / spell-positive / caster / friendly gate in
	// the school fold), so both folds above already ran ahead of this
	// bail. Only the hardcoded arms below stay behind it: the Divine
	// Shield/Ice Block/Anti-Magic Shell/Cloak of Shadows arms are
	// presence-only approximations of the school fold for records it
	// cannot see, gated to the fold's coverage/pierce/positivity
	// semantics, and letting them fire on non-harmful spells would
	// over-block the friendly-positive cases the school gate exempts.
	// Blessing of Protection has no arm here: IMMUNITY_DAMAGE is never
	// consulted by IsImmunedToSpell (only IsImmunedToDamage reads it).
	if requireHarmful && !harmful {
		return false
	}

	// Harmful spell immunities, presence-only arms gated to the school
	// fold: Divine Shield (642) and Ice Block (45438) grant all-school
	// (127) misc rows.
	for _, id := range []uint32{642, 45438} {
		if s.hasAuraInLock(id) && s.hardcodedSchoolImmunityArmApplies(spell, id, normalizedSchoolMask, 0x7F, casterFriendly, true) {
			return true
		}
	}

	// Anti-Magic Shell (48707) and Cloak of Shadows (31224) grant
	// magic-school (126) misc rows: the normalized mask must be
	// non-zero and fully magic-covered, so a zero-school spell never
	// fires these arms.
	for _, id := range []uint32{48707, 31224} {
		if s.hasAuraInLock(id) && s.hardcodedSchoolImmunityArmApplies(spell, id, normalizedSchoolMask, 0x7E, casterFriendly, true) {
			return true
		}
	}

	// No second school fold here: the activeAuras fold above is the same
	// Unit.cpp:7900-7922 read with identical positivity/friendly/pierce
	// gates and full-coverage test, and its per-aura misc is a superset of
	// any snapshot entry's stored misc (stored leg plus mask-covered DBC
	// 39 effects, and it still counts the stored leg when the granting
	// spell is unresolvable, where the snapshot fold skipped the entry) —
	// so a snapshot fold could only fire where the earlier fold already
	// returned true. C++ itself reads the school list once, at the end.

	return false
}

// playerIsIsolated mirrors the UNIT_STATE_ISOLATED leg
// HandleAuraModSchoolImmunity maintains (SpellAuraEffects.cpp:3142-3182): a
// SPELL_AURA_SCHOOL_IMMUNITY aura whose spell Mechanic is MECHANIC_BANISH
// adds the state on REAL apply and clears it on remove only when no other
// banish-mechanic school-immunity aura remains on the target. Go derives it
// live from the active auras — the remove-time remaining-aura recheck folds
// into the scan, so no extra state needs syncing. The periodic tick arms
// (SpellAuraEffects.cpp:5113-5596) consult it before the tick lands.
func (s *session) playerIsIsolated() bool {
	if s == nil || s.player == nil {
		return false
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()
	for _, aura := range s.activeAuras {
		if aura == nil {
			continue
		}
		// C++ gates on the granting spell's Mechanic (SpellAuraEffects
		// :3160-3178 remove leg scans GetAuraEffectsByType(39) the same
		// way), so the type leg must be per effect, not the record's:
		// a 39 effect that is not the stored type still isolates.
		spell, found := wotlk.Spell{}, false
		if s.server != nil && s.server.Data != nil {
			if sp, f, err := s.server.Data.Spell(aura.SpellID); err == nil && f {
				spell, found = sp, true
			}
		}
		mechanic := aura.Mechanic
		if found {
			mechanic = spell.Mechanic
		}
		if mechanic == mechanicBanish && auraHasEffectType(aura, spell, found, spellAuraSchoolImmunity) {
			return true
		}
	}
	return false
}

// creatureIsIsolated is the creature-victim counterpart: any active
// banish-mechanic school-immunity aura on the motion isolates it.
func (srv *Server) creatureIsIsolated(key creatureAuraKey) bool {
	if srv == nil {
		return false
	}
	srv.auraMu.Lock()
	defer srv.auraMu.Unlock()
	for _, aura := range srv.activeCreatureAuras[key] {
		if aura == nil {
			continue
		}
		spell, found := wotlk.Spell{}, false
		if srv.Data != nil {
			if sp, f, err := srv.Data.Spell(aura.SpellID); err == nil && f {
				spell, found = sp, true
			}
		}
		mechanic := aura.Mechanic
		if found {
			mechanic = spell.Mechanic
		}
		if mechanic == mechanicBanish && auraHasEffectType(aura, spell, found, spellAuraSchoolImmunity) {
			return true
		}
	}
	return false
}

// auraEffectMiscMask is the per-effect misc fold C++ immunity reads use
// (GetAuraEffectsByType, m_spellImmune rows written per effect by
// ApplyAllSpellImmunitiesTo, SpellInfo.cpp:2860-2920): the OR of the
// MiscValue of every effect of the given aura type the record's EffectMask
// covers. The stored type/misc leg covers the recorded effect when the
// spell row is unknown; the mask-gated DBC leg covers the rest. Records
// now carry the full cast mask (live apply accumulates it across effects,
// restore keeps the saved mask, self-apply and glyph masks cover every aura
// effect), so this is exact for those paths; single-effect records
// (dynobj, steal, pet-owner) correctly carry only their one bit.
func auraEffectMiscMask(aura *activeAura, spell wotlk.Spell, spellFound bool, auraType uint32) uint32 {
	if aura == nil {
		return 0
	}
	var mask uint32
	if aura.AuraType == auraType {
		mask |= uint32(aura.MiscValue)
	}
	if !spellFound {
		return mask
	}
	for index, effect := range spell.Effects {
		if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == auraType {
			mask |= uint32(effect.MiscValue)
		}
	}
	return mask
}

// auraHasEffectType reports whether the record carries an effect of the
// given aura type: the stored type, or any mask-covered DBC effect of that
// type. Same record model as auraEffectMiscMask.
func auraHasEffectType(aura *activeAura, spell wotlk.Spell, spellFound bool, auraType uint32) bool {
	if aura == nil {
		return false
	}
	if aura.AuraType == auraType {
		return true
	}
	if !spellFound {
		return false
	}
	for index, effect := range spell.Effects {
		if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == auraType {
			return true
		}
	}
	return false
}

// auraMechanicImmuneMask is the mask-gated mechanic-immunity fold C++
// whole-spell and per-effect evals read from m_spellImmune[IMMUNITY_MECHANIC]
// (SpellInfo.cpp:2883-2891 writes one row per 77/147 effect): the union of
// mechanicImmuneMaskForEffect over the record's mask-covered effects. A
// stored-type gate would miss a mechanic effect that is not the record's
// stored type; the stored effect itself is always mask-covered (live apply
// accumulates the mask, self-apply covers every aura effect), so the gated
// scan is exact on those paths and narrower — correctly — on single-effect
// records (dynobj, steal, pet-owner), whose other effects are not live.
func auraMechanicImmuneMask(aura *activeAura, spell wotlk.Spell, spellFound bool) uint32 {
	if aura == nil {
		return 0
	}
	// Stored-type fallback, mirroring snapshotMechanicMask's mask-less
	// read: when the granting spell is unknown or the record carries no
	// effect mask, a stored SPELL_AURA_MECHANIC_IMMUNITY (77) effect
	// still grants its misc mechanic (mechanicImmuneMaskForEffect's
	// default leg), capped to the valid mechanic range.
	if !spellFound || aura.EffectMask == 0 {
		if aura.AuraType == spellAuraMechanicImmunity && aura.MiscValue >= 1 && aura.MiscValue <= 31 {
			return 1 << uint32(aura.MiscValue)
		}
		return 0
	}
	var mask uint32
	for index, eff := range spell.Effects {
		if aura.EffectMask&(1<<uint(index)) != 0 {
			mask |= mechanicImmuneMaskForEffect(spell, eff)
		}
	}
	return mask
}

// hasLiveAuraEffectType reports whether any live active aura on the player
// carries an effect of the given aura type. Unlike hasAuraType's
// activeAuras leg (stored last-effect AuraType only) and its spellbook
// scan (live auras only in C++), this folds the stored type and the
// spell-effect scan over the live set — the Unit::HasAuraType gate the
// AuraEffect remove legs use (e.g. HandleAuraModSchoolImmunity's
// HasAuraType(39) flag-clear gate, SpellAuraEffects.cpp:3196-3198).
func (s *session) hasLiveAuraEffectType(auraType uint32) bool {
	if s == nil || s.player == nil {
		return false
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.activeAuraHasEffect(aura, auraType) {
			return true
		}
	}
	return false
}

// creatureHasLiveAuraEffectType is the creature-target twin: whether any
// live creature aura carries an effect of the given type, folding the
// stored type and the spell-effect scan like activeAuraHasEffect does for
// players. creatureHasAuraType's stored-type-only fold would miss a
// multi-effect aura whose school-immunity effect is not its last effect.
func (s *Server) creatureHasLiveAuraEffectType(key creatureAuraKey, auraType uint32) bool {
	if s == nil || key.GUID == 0 {
		return false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if aura.AuraType == auraType {
			return true
		}
		if s.Data == nil {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == auraType {
				return true
			}
		}
	}
	return false
}

// suppressThreatForSchoolImmuneVictim is the fan-out half of the
// EvaluateSuppressed() calls in AuraEffect::HandleAuraModSchoolImmunity
// apply (SpellAuraEffects.cpp:3192) and AuraEffect::HandleAuraModDmgImmunity
// apply (:3212): both run on apply only, and ShouldBeSuppressed's first leg
// (ThreatManager.cpp:112-116) suppresses the ref when the victim is
// immune to the attacker's melee damage — IsImmunedToDamage folds the
// 39 school mask and the 40 damage mask alike (Unit.cpp:7831-7847), so
// one fan-out serves both aura types. The C++ calls run on the target's
// manager over its refs on attackers' lists
// (ThreatManager.cpp:290-304). Go models melee damage at
// NORMAL school throughout, so the caller gates on NORMAL-school damage
// immunity; attackers are the threat-list owners in the victim's
// map/instance. The confuse and breakable-stun legs of
// ShouldBeSuppressed are not evaluated here.
func (s *Server) suppressThreatForSchoolImmuneVictim(mapID, instanceID uint32, victimGUID uint64, victimDamageImmune bool) {
	if s == nil || victimGUID == 0 || !victimDamageImmune {
		return
	}
	s.motionMu.Lock()
	motions := make([]*creatureMotion, 0, len(s.motionMapLocked(mapID, instanceID)))
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m != nil {
			motions = append(motions, m)
		}
	}
	s.motionMu.Unlock()
	for _, m := range motions {
		if m.ThreatMgr != nil {
			m.ThreatMgr.SuppressVictim(victimGUID)
		}
	}
}

// suppressThreatForControlledVictim is the fan-out half of the
// EvaluateSuppressed() calls in AuraEffect::HandleModConfuse
// (SpellAuraEffects.cpp:2812) and AuraEffect::HandleAuraModStun (:2834):
// the C++ calls run on the target's manager over its refs on attackers'
// lists (ThreatManager.cpp:290-304), and ShouldBeSuppressed's confuse
// leg (:116-117, any SPELL_AURA_MOD_CONFUSE aura) and breakable-stun
// leg (:118-119, HasBreakableByDamageAuraType(SPELL_AURA_MOD_STUN))
// suppress the ref. Root carries neither an EvaluateSuppressed call
// (HandleAuraModRoot only sets UNIT_STATE_ROOT) nor a
// ShouldBeSuppressed leg, so it fans out nothing here. The caller gates
// on the legs; SuppressVictim records a mid-taunt arrival in
// suppressDeferred and clears a prior deferral on a non-taunting
// victim, so a fresh CC apply re-suppresses a deferred victim (the
// tick-177 residual).
func (s *Server) suppressThreatForControlledVictim(mapID, instanceID uint32, victimGUID uint64, controlled bool) {
	if s == nil || victimGUID == 0 || !controlled {
		return
	}
	s.motionMu.Lock()
	motions := make([]*creatureMotion, 0, len(s.motionMapLocked(mapID, instanceID)))
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m != nil {
			motions = append(motions, m)
		}
	}
	s.motionMu.Unlock()
	for _, m := range motions {
		if m.ThreatMgr != nil {
			m.ThreatMgr.SuppressVictim(victimGUID)
		}
	}
}

// hasAuraInLock checks if the session has an aura while castMu is already held.
func (s *session) hasAuraInLock(spellID uint32) bool {
	if s.auras != nil {
		if _, ok := s.auras[spellID]; ok {
			return true
		}
	}
	if s.activeAuras != nil {
		if _, ok := s.activeAuras[spellID]; ok {
			return true
		}
	}
	return false
}

// spellCanBeReflected mirrors Spell::prepare's m_canReflect computation
// (Spell.cpp:622): only spells of the magic damage class (Spell.dbc field
// 213, DefenseType) that are not abilities, passives, invulnerability-piercing
// or flagged unreflectable can be reflected.
func spellCanBeReflected(spell wotlk.Spell) bool {
	if spell.DefenseType != spellDamageClassMagic {
		return false
	}
	if spell.Attributes&(spellAttr0Ability|spellAttr0UnaffectedByInvulnerability|spellAttributePassive) != 0 {
		return false
	}
	return spell.AttributesEx&spellAttr1CantBeReflected == 0
}

// spellReflectOffered mirrors the canReflect argument Spell::AddUnitTarget
// passes to WorldObject::SpellHitResult (Spell.cpp:2152):
// m_canReflect && !(IsPositive() && m_caster->IsFriendlyTo(target)).
// SpellInfo::IsPositive (SpellInfo.cpp:1205) is !SPELL_ATTR0_CU_NEGATIVE,
// i.e. none of the three load-computed CU_NEGATIVE_EFF bits is set. Without
// this gate a positive harmful spell (e.g. an AoE heal/damage hybrid) cast
// on a friendly target could be reflected back at the caster.
// checkSpellReflection keeps the C++ roll itself (Object.cpp:2641-2648).
func spellReflectOffered(spell wotlk.Spell, caster *session, targetGUID uint64, targetSess *session) bool {
	if !spellCanBeReflected(spell) {
		return false
	}
	if spell.AttributesCu&spellAttr0CuNegativeMask == 0 && caster.isFriendlyToTarget(targetGUID, targetSess) {
		return false
	}
	return true
}

// checkSpellReflection rolls the target's reflect chance for an incoming
// spell whose reflect was offered. The offer itself — m_canReflect
// (Spell.cpp:622) plus the !(IsPositive() && m_caster->IsFriendlyTo(target))
// carve-out (Spell.cpp:2152) — is decided by the caller via
// spellReflectOffered; this only performs the WorldObject::SpellHitResult
// roll (Object.cpp:2641-2648):
//
//	reflectchance = GetTotalAuraModifier(SPELL_AURA_REFLECT_SPELLS)
//	              + GetTotalAuraModifierByMiscMask(SPELL_AURA_REFLECT_SPELLS_SCHOOL, schoolMask)
//	if (reflectchance > 0 && roll_chance_i(reflectchance)) return SPELL_MISS_REFLECT
//
// The sums come from the per-effect same-effect-gated total folds, so they
// match C++ per-effect GetAmount accumulation. The roll consumes
// nothing: C++ spends the reflect aura's charge at outbound-missile arrival
// through the proc system (ProcReflectDelayed, Spell.cpp:2181;
// Aura::PrepareProcToTrigger, SpellAuras.cpp:2025-2043), never at the
// Object.cpp:2641-2648 roll. Every reflect site arms that arrival timer and
// spends the charge there via consumeReflectAuraCharge; the synchronous
// paths (pet casts, chain jumps) spend it immediately after the roll, which
// is their arrival-timer equivalent.
func (s *session) checkSpellReflection(spell wotlk.Spell) bool {
	if s == nil || s.player == nil {
		return false
	}

	if !spellCanBeReflected(spell) {
		return false
	}

	// Object.cpp:2641-2648: reflectchance = GetTotalAuraModifier(28) +
	// GetTotalAuraModifierByMiscMask(74, schoolMask) — per-effect sums over
	// live effects, through the same-effect-gated folds. The hand-rolled
	// loop read the record's single stored Amount keyed by the first
	// effect's type, missing non-first 28/74 effects and counting Stopped
	// records.
	chance := s.totalAuraModifier(spellAuraReflectSpells)
	for _, amount := range s.auraTypeModifiersByMiscMask(spellAuraReflectSpellsSchool, spell.SchoolMask) {
		chance += amount
	}

	// Warrior Spell Reflection (23920) tracked in the presence set rather
	// than the per-effect map: its DBC reflect effect carries amount 100.
	// The gated fold above already counts it when the record is live; the
	// fallback only fires when the presence set carries it without a live
	// record.
	if _, ok := s.auras[23920]; ok {
		seen23920 := false
		for _, aura := range s.loadedAuras() {
			if aura != nil && aura.SpellID == 23920 {
				seen23920 = true
				break
			}
		}
		if !seen23920 {
			chance += 100
		}
	}

	// roll_chance_i(reflectchance): urand(0, 99) < chance.
	return chance > 0 && rand.Float64()*100 < float64(chance)
}

// creatureReflectOffered is the creature-target form of spellReflectOffered:
// the same Spell.cpp:622/2152 offer gate, with the positive-and-friendly
// carve-out resolved through the creature's faction
// (creatureFriendlyToCaster) since there is no target session.
func (s *session) creatureReflectOffered(spell wotlk.Spell, targetFaction uint32) bool {
	if !spellCanBeReflected(spell) {
		return false
	}
	if spell.AttributesCu&spellAttr0CuNegativeMask == 0 && s.creatureFriendlyToCaster(s, targetFaction) {
		return false
	}
	return true
}

// creatureCheckSpellReflection is the creature-target analog of
// checkSpellReflection: WorldObject::SpellHitResult's reflect arm
// (Object.cpp:2641-2648) runs on any Unit, so a creature victim carrying
// SPELL_AURA_REFLECT_SPELLS (28) / SPELL_AURA_REFLECT_SPELLS_SCHOOL (74)
// auras rolls the same summed chance, through the same-effect-gated total
// folds. The roll consumes nothing — the charge is spent at outbound-missile
// arrival (ProcReflectDelayed, Spell.cpp:2181) via
// consumeCreatureReflectAuraCharge; the synchronous paths spend it
// immediately after the roll. The 23920 presence-set fallback
// is player-session state and has no creature analog.
func (srv *Server) creatureCheckSpellReflection(key creatureAuraKey, spell wotlk.Spell) bool {
	if srv == nil || key.GUID == 0 {
		return false
	}
	if !spellCanBeReflected(spell) {
		return false
	}
	// Object.cpp:2641-2648, same per-effect gated sums as the player twin.
	chance := creatureAuraModifierSum(srv, key, spellAuraReflectSpells)
	for _, amount := range creatureAuraModifiersByMiscMask(srv, key, spellAuraReflectSpellsSchool, spell.SchoolMask) {
		chance += amount
	}

	// roll_chance_i(reflectchance): urand(0, 99) < chance.
	return chance > 0 && rand.Float64()*100 < float64(chance)
}

// consumeReflectAuraCharge spends one charge on each of the session's
// SPELL_AURA_REFLECT_SPELLS (28) auras, removing auras whose last charge is
// spent. This is the arrival-time half of the ProcReflectDelayed bridge
// (Spell.cpp:2181): C++ never consumes the reflect aura at the
// WorldObject::SpellHitResult roll (Object.cpp:2641-2648) — the charge is
// spent through the proc system when the outbound missile would have
// arrived (Aura::PrepareProcToTrigger, SpellAuras.cpp:2025-2043), and the
// aura is removed once its charges run out (Aura::TriggerProcOnEvent,
// SpellAuras.cpp:2209-2211). SPELL_AURA_REFLECT_SPELLS_SCHOOL (74) auras
// never proc at the spell-less arrival event (AuraEffect::CheckEffectProc,
// SpellAuraEffects.cpp:987-989 — the !spellInfo arm fails the school
// comparison), so their charges stand, exactly like C++. Auras with no
// charges left are untouched: C++ only drops charges on charge-using auras,
// so a chargeless reflect aura keeps reflecting until it expires.
func (s *session) consumeReflectAuraCharge() {
	if s == nil {
		return
	}
	s.castMu.Lock()
	var depleted []uint32
	saw23920Entry := false
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped || aura.AuraType != spellAuraReflectSpells {
			continue
		}
		if aura.SpellID == 23920 {
			saw23920Entry = true
		}
		if aura.RemainingCharges == 0 {
			continue
		}
		aura.RemainingCharges--
		if aura.RemainingCharges == 0 {
			depleted = append(depleted, aura.SpellID)
		}
	}
	_, presence23920 := s.auras[23920]
	s.castMu.Unlock()
	for _, id := range depleted {
		s.removeAura(id)
	}
	if presence23920 && !saw23920Entry {
		// Warrior Spell Reflection (23920): tracked in the presence set
		// rather than as a 28-type activeAura entry — its single DBC
		// charge is spent at arrival here.
		s.removeAura(23920)
	}
}

// consumeCreatureReflectAuraCharge is the creature-side twin of
// consumeReflectAuraCharge: at outbound-missile arrival each
// SPELL_AURA_REFLECT_SPELLS (28) aura on the creature drops one charge
// (ProcReflectDelayed → Aura::PrepareProcToTrigger, Spell.cpp:2181,
// SpellAuras.cpp:2025-2043), removed at zero (Aura::TriggerProcOnEvent,
// SpellAuras.cpp:2209-2211). Go has no creature event-list model, so the
// reflect sites arm this on the same arrival timer as the player arm.
func (srv *Server) consumeCreatureReflectAuraCharge(key creatureAuraKey) {
	if srv == nil || key.GUID == 0 {
		return
	}
	srv.auraMu.Lock()
	var depleted []uint32
	if auras, ok := srv.activeCreatureAuras[key]; ok {
		for _, aura := range auras {
			if aura == nil || aura.Stopped || aura.AuraType != spellAuraReflectSpells {
				continue
			}
			if aura.RemainingCharges == 0 {
				continue
			}
			aura.RemainingCharges--
			if aura.RemainingCharges == 0 {
				depleted = append(depleted, aura.SpellID)
			}
		}
	}
	srv.auraMu.Unlock()
	for _, id := range depleted {
		srv.removeCreatureAura(key, id)
	}
}

// spellHasOnlyDamageEffects mirrors SpellInfo::HasOnlyDamageEffects
// (SpellInfo.cpp:906-928): every present effect is a damage effect
// (weapon/normalized/percent/school/environmental damage or health leech).
// WorldObject::SpellHitResult (Object.cpp:2624-2627) consults damage
// immunity at hit resolution only for such spells; for other spells the
// GO packet must show a hit and the immunity zeroes the damage instead
// (the isImmuneToDamageSpell arm at the damage path).
func spellHasOnlyDamageEffects(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		switch eff.Effect {
		case spellEffectWeaponDamage, spellEffectWeaponDamageNoschool,
			spellEffectNormalizedWeaponDmg, spellEffectWeaponPercentDamage,
			spellEffectSchoolDamage, spellEffectEnvironmentalDamage,
			spellEffectHealthLeech:
			continue
		default:
			return false
		}
	}
	return true
}

// immuneAura is one active aura flattened for the immunity model.
type immuneAura struct {
	auraType uint32
	misc     int32
	spellID  uint32
	effMask  uint32
}

// isImmunedToSpellEffect mirrors Unit::IsImmunedToSpellEffect
// (Unit.cpp:7952-7994) with Player::IsImmunedToSpellEffect's pre-arms
// (Player.cpp:2015-2024): players are immune to the taunt aura and the
// ATTACK_ME effect. The IMMUNITY_* lists are derived live from the
// target's active auras — the same data the C++ writers feed through
// SpellInfo::ApplyAllSpellImmunitiesTo (SpellInfo.cpp:2860-2920) —
// plus the script-written rows (session.spellImmuneRows,
// Unit::ApplySpellImmune, Unit.cpp:8268), consulted at their C++
// positions below:
//   - IMMUNITY_EFFECT <- SPELL_AURA_EFFECT_IMMUNITY (37) misc (:2920)
//   - IMMUNITY_MECHANIC <- SPELL_AURA_MECHANIC_IMMUNITY (77) via
//     mechanicImmuneMaskGranted (the _LoadImmunityInfo carve-outs + misc
//     mapping, :2877 — the ATTR5 _allowedMechanicMask bits are excluded,
//     they never enter the per-effect rows) and
//     SPELL_AURA_MECHANIC_IMMUNITY_MASK (147) via the
//     miscVal table (mechanicImmuneMask147 / mechanicMask147Grants,
//     :2594-2742)
//   - IMMUNITY_STATE <- SPELL_AURA_STATE_IMMUNITY (38) misc (:2913) plus
//     the 147 AuraTypeImmune inserts (mechanicMask147Grants)
//
// The SPELL_AURA_MOD_IMMUNE_AURA_APPLY_SCHOOL (267) arm is a live
// aura-list check in C++ (no m_spellImmune entry; handler is
// HandleNoImmediateEffect, SpellAuraEffects.cpp:332), mirrored here.
// The creature-target chain (creatureImmuneToSpellEffect) mirrors the same
// Unit arms from the Creature/Totem template writers, including the 267
// live-aura arm. IMMUNITY_ID has no arm in IsImmunedToSpellEffect in
// C++ either (it is whole-spell only, consulted by
// isImmuneToSpellFiltered); IMMUNITY_DISPEL is never consulted by
// IsImmunedToSpellEffect.
func (s *session) isImmunedToSpellEffect(spell wotlk.Spell, effIndex int, caster *session) bool {
	if s == nil || s.player == nil {
		return false
	}
	s.castMu.Lock()
	snap := s.immuneAuraSnapshotLocked()
	s.castMu.Unlock()
	return immunedToSpellEffectEval(spell, effIndex, s, caster, snap, nil)
}

// isImmunedToSpellEffectCreatureCaster is the creature-caster twin of
// isImmunedToSpellEffect: the 267 arm (Unit.cpp:7987) keys on the live
// caster's friendliness instead of a nil session, so a positive effect
// on a hostile target reports immune where the nil-caster call did not.
func (s *session) isImmunedToSpellEffectCreatureCaster(spell wotlk.Spell, effIndex int, friendly bool) bool {
	if s == nil || s.player == nil {
		return false
	}
	s.castMu.Lock()
	snap := s.immuneAuraSnapshotLocked()
	s.castMu.Unlock()
	return immunedToSpellEffectEval(spell, effIndex, s, nil, snap, &friendly)
}

// snapshotMechanicMask is the per-effect IMMUNITY_MECHANIC list one live
// aura writes (SpellInfo::ApplyAllSpellImmunitiesTo, SpellInfo.cpp:2860-2920,
// called per effect index): mechanicImmuneMaskForEffect over the record's
// mask-covered effects only. The old whole-spell unions over-granted on
// single-effect records whose other 77/147 effects are not live. A
// mask-less record keeps the old whole-spell read (no live-effect set is
// known for it), so the change narrows only records that carry a mask.
func snapshotMechanicMask(spell wotlk.Spell, effMask uint32) uint32 {
	if effMask == 0 {
		return mechanicImmuneMaskGranted(spell) | mechanicImmuneMask147(spell)
	}
	var mask uint32
	for index, eff := range spell.Effects {
		if effMask&(1<<uint(index)) != 0 {
			mask |= mechanicImmuneMaskForEffect(spell, eff)
		}
	}
	return mask
}

// snapshotMechanic147Grants is the per-effect form of
// mechanicMask147SpellGrants: the AuraTypeImmune / SpellEffectImmune inserts
// of the record's mask-covered 147 effects only, with the whole-spell read
// as the mask-less fallback, as in snapshotMechanicMask.
func snapshotMechanic147Grants(spell wotlk.Spell, effMask uint32) (auraTypes []uint32, spellEffects []uint32) {
	if effMask == 0 {
		return mechanicMask147SpellGrants(spell)
	}
	for index, eff := range spell.Effects {
		if effMask&(1<<uint(index)) == 0 || eff.Aura != spellAuraMechanicImmunityMask {
			continue
		}
		at, se := mechanicMask147Grants(spell.ID, eff)
		auraTypes = append(auraTypes, at...)
		spellEffects = append(spellEffects, se...)
	}
	return auraTypes, spellEffects
}

// immuneAuraSnapshotLocked collects the immunity-relevant active auras.
// Caller holds castMu.
func (s *session) immuneAuraSnapshotLocked() []immuneAura {
	var auras []immuneAura
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		switch aura.AuraType {
		case spellAuraEffectImmunity, spellAuraMechanicImmunity,
			spellAuraMechanicImmunityMask, spellAuraStateImmunity,
			spellAuraModImmuneAuraApplySchool:
			auras = append(auras, immuneAura{aura.AuraType, aura.MiscValue, aura.SpellID, uint32(aura.EffectMask)})
		}
		// A record keeps only its first effect's stored type/misc, so a
		// 37/38/77/147/267 effect that is not the first aura effect never
		// reaches the snapshot above, while C++ writes one
		// m_spellImmune row per effect (SpellInfo.cpp:2860-2920) and
		// reads the containers, not the stored type (Unit.cpp:7952-7994).
		// Fold the mask-covered DBC effects of those types in as extra
		// entries (same any-match semantics as the stored leg; the
		// stored leg covers the unknown-spell case). The 77/147 eval
		// arms union over the entry's record mask (not the whole
		// granting spell), so one folded entry per covered effect is
		// enough to reach them and a non-live effect of the same spell
		// grants nothing.
		if s.server != nil && s.server.Data != nil {
			if auraSpell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range auraSpell.Effects {
					if aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					switch effect.Aura {
					case spellAuraEffectImmunity, spellAuraStateImmunity,
						spellAuraMechanicImmunity, spellAuraMechanicImmunityMask,
						spellAuraModImmuneAuraApplySchool:
					default:
						continue
					}
					if aura.AuraType == effect.Aura && aura.MiscValue == effect.MiscValue {
						continue
					}
					auras = append(auras, immuneAura{effect.Aura, effect.MiscValue, aura.SpellID, uint32(aura.EffectMask)})
				}
			}
		}
	}
	return auras
}

// immunedToSpellEffectEval is the lock-free evaluation half of
// isImmunedToSpellEffect: target is the immune target, caster the spell
// caster, auras a snapshot from immuneAuraSnapshotLocked.
func immunedToSpellEffectEval(spell wotlk.Spell, effIndex int, target, caster *session, auras []immuneAura, friendlyOverride *bool) bool {
	if target == nil || target.player == nil {
		return false
	}
	if effIndex < 0 || effIndex >= len(spell.Effects) {
		return false
	}
	eff := spell.Effects[effIndex]
	if eff.Effect == 0 {
		return false
	}
	// Player::IsImmunedToSpellEffect pre-arms (Player.cpp:2018-2022):
	// players are immune to taunt — the aura and the spell effect. The
	// aura leg is IsAura(SPELL_AURA_MOD_TAUNT) (SpellInfo.cpp:370-377):
	// a non-aura effect carrying the taunt aura id does not count.
	if (eff.Aura == spellAuraModTaunt && spellEffectIsAuraEffect(eff)) || eff.Effect == spellEffectAttackMe {
		return true
	}
	if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 {
		return false
	}
	// Script-written IMMUNITY_EFFECT / IMMUNITY_MECHANIC rows
	// (Unit.cpp:7962-7973), mirroring creatureImmuneToSpellEffect.
	if target.playerSpellImmuneHas(immunityOpEffect, eff.Effect) {
		return true
	}
	if eff.Mechanic != 0 && target.playerSpellImmuneHas(immunityOpMechanic, eff.Mechanic) {
		return true
	}
	for _, a := range auras {
		switch a.auraType {
		case spellAuraEffectImmunity: // IMMUNITY_EFFECT (SpellInfo.cpp:2920)
			if a.misc == int32(eff.Effect) {
				return true
			}
		case spellAuraMechanicImmunity: // IMMUNITY_MECHANIC (SpellInfo.cpp:2877) — the granting spell's per-effect rows only, no ATTR5 bits
			if eff.Mechanic == 0 {
				continue
			}
			if target.server == nil || target.server.Data == nil {
				if a.misc >= 1 && a.misc <= 31 && uint32(a.misc) == eff.Mechanic {
					return true
				}
				continue
			}
			auraSpell, found, err := target.server.Data.Spell(a.spellID)
			if err != nil || !found {
				// Stored-leg fallback (auraMechanicImmuneMask's): an
				// unresolvable granting spell still grants its misc
				// mechanic, as the 37/38 stored legs grant theirs.
				if a.misc >= 1 && a.misc <= 31 && uint32(a.misc) == eff.Mechanic {
					return true
				}
				continue
			}
			if snapshotMechanicMask(auraSpell, a.effMask)&(1<<eff.Mechanic) != 0 {
				return true
			}
		case spellAuraMechanicImmunityMask: // IMMUNITY_MECHANIC/EFFECT via the 147 miscVal table (SpellInfo.cpp:2594-2724)
			if target.server == nil || target.server.Data == nil {
				continue
			}
			auraSpell, found, err := target.server.Data.Spell(a.spellID)
			if err != nil || !found {
				continue
			}
			if eff.Mechanic != 0 && snapshotMechanicMask(auraSpell, a.effMask)&(1<<eff.Mechanic) != 0 {
				return true
			}
			if _, spellEffects := snapshotMechanic147Grants(auraSpell, a.effMask); uint32InSlice(eff.Effect, spellEffects) {
				return true
			}
		}
	}
	if spell.AttributesEx3&spellAttr3IgnoreHitResult == 0 && eff.Aura != 0 {
		// Script-written IMMUNITY_STATE rows (Unit.cpp:7977-7980).
		if target.playerSpellImmuneHas(immunityOpState, uint32(eff.Aura)) {
			return true
		}
		for _, a := range auras {
			if a.auraType == spellAuraStateImmunity && a.misc == int32(eff.Aura) { // IMMUNITY_STATE (SpellInfo.cpp:2913)
				return true
			}
			// PvP trinket / Every Man for Himself 77 carve-out inserts
			// SPELL_AURA_USE_NORMAL_MOVEMENT_SPEED (SpellInfo.cpp:2752-2757).
			if a.auraType == spellAuraMechanicImmunity && eff.Aura == spellAuraUseNormalMovementSpeed &&
				(a.spellID == 42292 || a.spellID == 59752) {
				return true
			}
			// 147 AuraTypeImmune inserts (SpellInfo.cpp:2594-2742) also land
			// in the IMMUNITY_STATE list via ApplyAllSpellImmunitiesTo.
			if a.auraType == spellAuraMechanicImmunityMask {
				if target.server == nil || target.server.Data == nil {
					continue
				}
				auraSpell, found, err := target.server.Data.Spell(a.spellID)
				if err != nil || !found {
					continue
				}
				if auraTypes, _ := snapshotMechanic147Grants(auraSpell, a.effMask); uint32InSlice(eff.Aura, auraTypes) {
					return true
				}
			}
		}
		if spell.AttributesEx1&spellAttr2UnaffectedByAuraSchoolImmune == 0 {
			for _, a := range auras {
				if a.auraType != spellAuraModImmuneAuraApplySchool {
					continue
				}
				if uint32(a.misc)&normalizeSchoolMask(spell.SchoolMask) == 0 {
					continue
				}
				// (caster && !IsFriendlyTo(caster)) || !IsPositiveEffect(index) (Unit.cpp:7987)
				casterHostile := caster != nil && !target.isFriendlyToPlayer(caster)
				if friendlyOverride != nil {
					casterHostile = !*friendlyOverride
				}
				if casterHostile || !spell.IsPositiveEffect(effIndex) {
					return true
				}
			}
		}
	}
	return false
}

// spellEffectImmunityInfo is one per-effect ImmunityInfo row
// (SpellInfo::_LoadImmunityInfo, SpellInfo.cpp:2560-2818): the immunities a
// single effect of a spell grants while applied as an aura.
type spellEffectImmunityInfo struct {
	schoolMask       uint32          // SPELL_AURA_SCHOOL_IMMUNITY (39) misc
	mechanicMask     uint32          // 77 carve-outs/misc + 147 table (mechanicImmuneMaskForEffect)
	dispelImmune     uint32          // SPELL_AURA_DISPEL_IMMUNITY (41) misc
	spellEffects     map[uint32]bool // SPELL_AURA_EFFECT_IMMUNITY (37) misc set + 147 inserts
	auraTypes        map[uint32]bool // SPELL_AURA_STATE_IMMUNITY (38) misc set + 147 inserts
	applyHarmfulMask uint32          // SPELL_AURA_MOD_IMMUNE_AURA_APPLY_SCHOOL (267) misc
}

// immunityInfoForEffect builds one effect's ImmunityInfo row from the spell
// row (SpellInfo.cpp:2585-2818). Only the writers
// CanSpellProvideImmunityAgainstAura consults are included: the ATTR5
// _allowedMechanicMask bits and the damage-immunity mask are not part of
// ImmunityInfo in C++.
func immunityInfoForEffect(spell wotlk.Spell, effIndex int) spellEffectImmunityInfo {
	info := spellEffectImmunityInfo{
		spellEffects: map[uint32]bool{},
		auraTypes:    map[uint32]bool{},
	}
	if effIndex < 0 || effIndex >= len(spell.Effects) {
		return info
	}
	eff := spell.Effects[effIndex]
	info.mechanicMask = mechanicImmuneMaskForEffect(spell, eff)
	switch eff.Aura {
	case spellAuraSchoolImmunity:
		info.schoolMask |= uint32(eff.MiscValue)
	case spellAuraDispelImmunity:
		info.dispelImmune = uint32(eff.MiscValue)
	case spellAuraEffectImmunity:
		info.spellEffects[uint32(eff.MiscValue)] = true
	case spellAuraStateImmunity:
		info.auraTypes[uint32(eff.MiscValue)] = true
	case spellAuraModImmuneAuraApplySchool:
		info.applyHarmfulMask |= uint32(eff.MiscValue)
	case spellAuraMechanicImmunityMask:
		auraTypes, spellEffects := mechanicMask147Grants(spell.ID, eff)
		for _, a := range auraTypes {
			info.auraTypes[a] = true
		}
		for _, s := range spellEffects {
			info.spellEffects[s] = true
		}
	case spellAuraMechanicImmunity:
		// PvP trinket / Every Man for Himself insert
		// SPELL_AURA_USE_NORMAL_MOVEMENT_SPEED into AuraTypeImmune
		// alongside the mechanic mask (SpellInfo.cpp:2752-2757).
		if spell.ID == 42292 || spell.ID == 59752 {
			info.auraTypes[spellAuraUseNormalMovementSpeed] = true
		}
	}
	return info
}

// canSpellProvideImmunityAgainstAura mirrors
// SpellInfo::CanSpellProvideImmunityAgainstAura (SpellInfo.cpp:2923-2998):
// whether the incoming spell grants any immunity that covers the aura spell
// already on the target.
func canSpellProvideImmunityAgainstAura(spell, auraSpell wotlk.Spell) bool {
	for i := range spell.Effects {
		info := immunityInfoForEffect(spell, i)
		if auraSpell.AttributesEx&spellAttr1UnaffectedBySchoolImmune == 0 &&
			auraSpell.AttributesEx1&spellAttr2UnaffectedByAuraSchoolImmune == 0 {
			if info.schoolMask != 0 && auraSpell.SchoolMask&info.schoolMask != 0 {
				return true
			}
		}
		if info.mechanicMask&(1<<auraSpell.Mechanic) != 0 {
			return true
		}
		if info.dispelImmune != 0 && auraSpell.DispelType == info.dispelImmune {
			return true
		}
		immuneToAllEffects := true
		for effIndex := range auraSpell.Effects {
			aeff := auraSpell.Effects[effIndex]
			if aeff.Effect == 0 {
				continue
			}
			if !info.spellEffects[aeff.Effect] {
				immuneToAllEffects = false
				break
			}
			if aeff.Mechanic != 0 && info.mechanicMask&(1<<aeff.Mechanic) == 0 {
				immuneToAllEffects = false
				break
			}
			if auraSpell.AttributesEx3&spellAttr3IgnoreHitResult == 0 && aeff.Aura != 0 {
				immune := info.auraTypes[aeff.Aura]
				if !immune && !auraSpell.IsPositiveEffect(effIndex) &&
					auraSpell.AttributesEx1&spellAttr2UnaffectedByAuraSchoolImmune == 0 {
					if info.applyHarmfulMask != 0 && auraSpell.SchoolMask&info.applyHarmfulMask != 0 {
						immune = true
					}
				}
				if !immune {
					immuneToAllEffects = false
					break
				}
			}
		}
		if immuneToAllEffects {
			return true
		}
	}
	return false
}

// canSpellPierceImmuneAura mirrors SpellInfo::CanPierceImmuneAura
// (SpellInfo.cpp:1336-1361): whether the incoming spell pierces the aura
// that grants the target its immunity. The DISPEL_AURAS_ON_IMMUNITY arm is
// the full CanSpellProvideImmunityAgainstAura form (SpellInfo.cpp:2923-2998).
func canSpellPierceImmuneAura(spell, immuneSpell wotlk.Spell) bool {
	// Aura can't be pierced. The zero-value immune spell is the Go twin
	// of a nil auraSpellInfo (SpellInfo.cpp:1339): an unresolvable
	// immunity grant cannot be pierced.
	if immuneSpell.ID == 0 || immuneSpell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 {
		return false
	}
	// These spells pierce all available spells (Resurrection Sickness for example).
	if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 {
		return true
	}
	// These spells (Cyclone for example) can pierce all...
	if spell.AttributesEx&spellAttr1UnaffectedBySchoolImmune != 0 ||
		spell.AttributesEx1&spellAttr2UnaffectedByAuraSchoolImmune != 0 {
		// ...but not these (Divine shield, Ice block, Cyclone and Banish for example).
		if immuneSpell.Mechanic != mechanicImmuneShield &&
			immuneSpell.Mechanic != mechanicInvulnerability &&
			immuneSpell.Mechanic != mechanicBanish {
			return true
		}
	}
	// Dispels other auras on immunity: the spell pierces when it provides
	// immunity against the aura spell.
	if spell.AttributesEx&spellAttr1DispelAurasOnImmunity != 0 &&
		canSpellProvideImmunityAgainstAura(spell, immuneSpell) {
		return true
	}
	return false
}

// spellCanDispelAura mirrors SpellInfo::CanDispelAura
// (SpellInfo.cpp:1363-1381): whether the applying spell may dispel the
// already-applied aura spell.
func spellCanDispelAura(spell, auraSpell wotlk.Spell) bool {
	// These auras (like Divine Shield) can't be dispelled.
	if auraSpell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 {
		return false
	}
	// These spells (like Mass Dispel) can dispel all auras.
	if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 {
		return true
	}
	// These auras (Cyclone for example) are not dispelable.
	if (auraSpell.AttributesEx&spellAttr1UnaffectedBySchoolImmune != 0 && auraSpell.Mechanic != 0) ||
		auraSpell.AttributesEx1&spellAttr2UnaffectedByAuraSchoolImmune != 0 {
		return false
	}
	return true
}

// dispelAurasOnImmunityApply mirrors the ATTR1_DISPEL_AURAS_ON_IMMUNITY
// removal arms of SpellInfo::ApplyAllSpellImmunitiesTo
// (SpellInfo.cpp:2860-2920): when the just-applied aura effect grants
// immunity and its spell carries the attribute, the target's existing auras
// are dispelled per the granted row — school mask (RemoveAppliedAuras
// predicate, SpellInfo.cpp:2866-2875), mechanic mask
// (Unit::RemoveAurasWithMechanic, Unit.cpp:4217-4232), dispel type
// (SpellInfo.cpp:2894-2903), and aura-type list (RemoveAurasByType,
// SpellInfo.cpp:2908-2916). C++ runs this per aura effect from the immunity
// aura handlers (SpellAuraEffects.cpp:3108-3221); the IMMUNITY_DAMAGE row
// has no dispel arm. The school arm skips the applying spell itself and the
// mechanic arm passes it as except (C++); the self-skip on the dispel arm is
// a harmless guard (C++ has none, but self-match needs pathological data).
func dispelAurasOnImmunityApply(target *session, spell wotlk.Spell, eff wotlk.SpellEffect) {
	if target == nil || target.player == nil {
		return
	}
	if spell.AttributesEx&spellAttr1DispelAurasOnImmunity == 0 {
		return
	}
	if target.server == nil || target.server.Data == nil {
		return
	}
	var schoolMask uint32
	if eff.Aura == spellAuraSchoolImmunity {
		schoolMask = uint32(eff.MiscValue)
	}
	mechanicMask := mechanicImmuneMaskForEffect(spell, eff)
	var dispelImmune uint32
	if eff.Aura == spellAuraDispelImmunity {
		dispelImmune = uint32(eff.MiscValue)
	}
	var auraTypes []uint32
	switch eff.Aura {
	case spellAuraStateImmunity:
		auraTypes = append(auraTypes, uint32(eff.MiscValue))
	case spellAuraMechanicImmunityMask:
		types, _ := mechanicMask147Grants(spell.ID, eff)
		auraTypes = append(auraTypes, types...)
	case spellAuraMechanicImmunity:
		if spell.ID == 42292 || spell.ID == 59752 {
			auraTypes = append(auraTypes, spellAuraUseNormalMovementSpeed)
		}
	}
	if schoolMask == 0 && mechanicMask == 0 && dispelImmune == 0 && len(auraTypes) == 0 {
		return
	}
	spellPositive := spellIsPositive(spell)
	// Restart-from-begin (Unit.cpp:3832-3844), the
	// removeShortDurationPositiveAuras 50-pass mirror: a remove leg that
	// applies a matching aura mid-sweep is caught on the next pass.
	for pass := 0; pass < 50; pass++ {
		removedAny := false
		for _, aura := range target.loadedAuras() {
			if aura == nil || aura.SpellID == spell.ID {
				continue
			}
			auraSpell, found, err := target.server.Data.Spell(aura.SpellID)
			if err != nil || !found {
				continue
			}
			remove := false
			if schoolMask != 0 && auraSpell.SchoolMask&schoolMask != 0 &&
				spellCanDispelAura(spell, auraSpell) &&
				spellPositive != aura.Positive &&
				auraSpell.Attributes&spellAttributePassive == 0 {
				remove = true
			}
			if !remove && mechanicMask != 0 && spellMechanicMask(auraSpell)&mechanicMask != 0 {
				remove = true
			}
			if !remove && dispelImmune != 0 && auraSpell.DispelType == dispelImmune {
				remove = true
			}
			if remove {
				target.removeAura(aura.SpellID)
				removedAny = true
			}
		}
		if !removedAny {
			break
		}
	}
	for _, auraType := range auraTypes {
		target.removeAurasByType(auraType)
	}
}

// dispelCreatureAurasOnImmunityApply is the creature-target twin of
// dispelAurasOnImmunityApply (SpellInfo::ApplyAllSpellImmunitiesTo,
// SpellInfo.cpp:2860-2920): the same school/mechanic/dispel/aura-type
// removal arms over the target's activeCreatureAuras, with the same
// self-skip on the predicate arms (the C++ RemoveAppliedAuras self-check
// and the RemoveAurasWithMechanic except) and the same unguarded
// aura-type arm. The IMMUNITY_DAMAGE row has no dispel arm, as in C++.
// Callers run it per fresh-apply effect, like the player twin; merges
// never re-run the C++ aura-effect handlers (Aura::RefreshDuration,
// SpellAuras.cpp:905-927, only resets timers), so merge paths do not
// call it.
func (s *Server) dispelCreatureAurasOnImmunityApply(key creatureAuraKey, spell wotlk.Spell, eff wotlk.SpellEffect) {
	if s == nil || key.GUID == 0 {
		return
	}
	if spell.AttributesEx&spellAttr1DispelAurasOnImmunity == 0 {
		return
	}
	if s.Data == nil {
		return
	}
	var schoolMask uint32
	if eff.Aura == spellAuraSchoolImmunity {
		schoolMask = uint32(eff.MiscValue)
	}
	mechanicMask := mechanicImmuneMaskForEffect(spell, eff)
	var dispelImmune uint32
	if eff.Aura == spellAuraDispelImmunity {
		dispelImmune = uint32(eff.MiscValue)
	}
	var auraTypes []uint32
	switch eff.Aura {
	case spellAuraStateImmunity:
		auraTypes = append(auraTypes, uint32(eff.MiscValue))
	case spellAuraMechanicImmunityMask:
		types, _ := mechanicMask147Grants(spell.ID, eff)
		auraTypes = append(auraTypes, types...)
	case spellAuraMechanicImmunity:
		if spell.ID == 42292 || spell.ID == 59752 {
			auraTypes = append(auraTypes, spellAuraUseNormalMovementSpeed)
		}
	}
	if schoolMask == 0 && mechanicMask == 0 && dispelImmune == 0 && len(auraTypes) == 0 {
		return
	}
	spellPositive := spellIsPositive(spell)
	// Restart-from-begin (Unit.cpp:3832-3844), the
	// removeShortDurationPositiveAuras 50-pass mirror: a remove leg that
	// applies a matching aura mid-sweep is caught on the next pass.
	for pass := 0; pass < 50; pass++ {
		removedAny := false
		type creatureAuraSnapshot struct {
			spellID  uint32
			positive bool
		}
		var snapshot []creatureAuraSnapshot
		s.auraMu.Lock()
		if s.activeCreatureAuras != nil {
			for _, aura := range s.activeCreatureAuras[key] {
				if aura != nil {
					snapshot = append(snapshot, creatureAuraSnapshot{spellID: aura.SpellID, positive: aura.Positive})
				}
			}
		}
		s.auraMu.Unlock()
		for _, snap := range snapshot {
			if snap.spellID == spell.ID {
				continue
			}
			auraSpell, found, err := s.Data.Spell(snap.spellID)
			if err != nil || !found {
				continue
			}
			remove := false
			if schoolMask != 0 && auraSpell.SchoolMask&schoolMask != 0 &&
				spellCanDispelAura(spell, auraSpell) &&
				spellPositive != snap.positive &&
				auraSpell.Attributes&spellAttributePassive == 0 {
				remove = true
			}
			if !remove && mechanicMask != 0 && spellMechanicMask(auraSpell)&mechanicMask != 0 {
				remove = true
			}
			if !remove && dispelImmune != 0 && auraSpell.DispelType == dispelImmune {
				remove = true
			}
			if remove {
				s.removeCreatureAura(key, snap.spellID)
				removedAny = true
			}
		}
		if !removedAny {
			break
		}
	}
	for _, auraType := range auraTypes {
		s.removeCreatureAurasByType(key, auraType)
	}
}

// spellHasSchoolImmunityFlagArm reports whether the spell carries a
// school-immunity (39) effect and both attributes of the second flag-aura
// arm of AuraEffect::HandleAuraModSchoolImmunity
// (SpellAuraEffects.cpp:3188-3190): ATTR1_DISPEL_AURAS_ON_IMMUNITY plus
// ATTR2_DAMAGE_REDUCED_SHIELD. Unlike the NORMAL-school arm, this arm is
// unguarded by apply, so it also runs on remove — the remove funnels use
// this scan because a stored activeAura's AuraType is only its last
// applied effect, not the spell's full effect list.
func spellHasSchoolImmunityFlagArm(spell wotlk.Spell) bool {
	if spell.AttributesEx&spellAttr1DispelAurasOnImmunity == 0 ||
		spell.AttributesEx1&spellAttr2DamageReducedShield == 0 {
		return false
	}
	for _, eff := range spell.Effects {
		if eff.Aura == spellAuraSchoolImmunity {
			return true
		}
	}
	return false
}

// spellTargetFullyEffectImmune reduces the AddUnitTarget effect-immune
// strip (Spell.cpp:2108-2112) to its IMMUNE2 consequence: true when the
// spell has at least one effect and every non-zero effect is per-effect
// immune on the target. (A spell with zero effects never reaches the
// strip in C++ — AddUnitTarget returns at the "no effects left" gate,
// Spell.cpp:2105 — so it reports no IMMUNE2.)
func (s *session) spellTargetFullyEffectImmune(spell wotlk.Spell, targetSess *session) bool {
	anyEffect := false
	for i := range spell.Effects {
		if spell.Effects[i].Effect == 0 {
			continue
		}
		anyEffect = true
		if !targetSess.isImmunedToSpellEffect(spell, i, s) {
			return false
		}
	}
	return anyEffect
}

// creatureTargetImmuneToSpellEffect is the single-effect form of
// creatureTargetImmuneToSpell: Unit::IsImmunedToSpellEffect (Unit.cpp:7952-7994)
// for creature targets. It serves the Mocking Blow arm of
// Spell::EffectWeaponDmg (SpellEffects.cpp:3193-3200), which zeroes the damage
// when the target is immune to EFFECT_1 even though the weapon-damage effect
// itself still hits — the AddUnitTarget strip (Spell.cpp:2108-2112) only
// reports IMMUNE2 when every effect is immune, so this leg is not redundant
// with the hit-resolution gates.
func (s *session) creatureTargetImmuneToSpellEffect(ctx context.Context, targetGUID uint64, spell wotlk.Spell, effIndex int, caster *session) bool {
	if s == nil || s.server == nil || s.player == nil {
		return false
	}
	stats, ok := s.creatureTargetImmunityStats(ctx, targetGUID)
	if !ok {
		return false
	}
	var targetFaction uint32
	if tgt, ok := s.getCombatTarget(ctx, targetGUID); ok {
		targetFaction = tgt.Faction
	}
	return creatureImmuneToSpellEffect(s.server, creatureAuraKeyForPlayer(*s.player, targetGUID), spell, effIndex, stats, s.server.isTotemGUID(targetGUID), caster, caster != nil, s.creatureFriendlyToCaster(caster, targetFaction))
}

// scriptSpellImmuneRows snapshots the creature's script-written
// m_spellImmune rows (Unit::ApplySpellImmune, Unit.cpp:8268) as
// (op<<32|type) -> granting spell ids. Presence of a key is what the C++
// evals test (SpellImmuneContainer::count); the spell ids are only
// removal keys there (and the immuneSpellInfo lookup in the school
// folds). Resolved from the live motion under motionMu — callers must
// not hold motionMu (none of the immunity evals do) and should snapshot
// before taking auraMu.
func scriptSpellImmuneRows(srv *Server, key creatureAuraKey) map[uint64][]uint32 {
	if srv == nil {
		return nil
	}
	srv.motionMu.Lock()
	defer srv.motionMu.Unlock()
	motion := srv.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if motion == nil || len(motion.ScriptSpellImmune) == 0 {
		return nil
	}
	out := make(map[uint64][]uint32, len(motion.ScriptSpellImmune))
	for k, ids := range motion.ScriptSpellImmune {
		if len(ids) == 0 {
			continue
		}
		cp := make([]uint32, len(ids))
		copy(cp, ids)
		out[k] = cp
	}
	return out
}

// scriptImmuneHas reports whether the script rows contain any entry for
// (op, immType) — the Go twin of m_spellImmune[op].count(immType) > 0.
func scriptImmuneHas(rows map[uint64][]uint32, op, immType uint32) bool {
	return len(rows[uint64(op)<<32|uint64(immType)]) > 0
}

// scriptImmuneRemoved reports whether a script ApplySpellImmune(0, op,
// type, false) tombstone is recorded (see immunityOpRemovedBit): the
// derived flags_extra arms consult it so a removed spell-id-0 row stops
// granting, exactly as the C++ equal_range erase removes the stored row.
func scriptImmuneRemoved(rows map[uint64][]uint32, op, immType uint32) bool {
	return len(rows[uint64(op|immunityOpRemovedBit)<<32|uint64(immType)]) > 0
}

// playerSpellImmunityMasks mirrors Unit::GetSchoolImmunityMask /
// GetMechanicImmunityMask (Unit.cpp:7922-7955) for the player caster: the
// raw OR of the m_spellImmune[IMMUNITY_SCHOOL] keys and the (1<<mechanic)
// bits of the IMMUNITY_MECHANIC keys — the values Spell::SendSpellStart
// writes into the CAST_FLAG_IMMUNITY block (Spell.cpp:4224-4234,
// :4271-4276). Script rows (spellImmuneRows) carry the ApplySpellImmune
// writes; live aura 39/96/97 effects carry the ApplyAllSpellImmunitiesTo
// writes (SpellInfo.cpp:2860-2891), which Go never funnels into rows, so
// both sources fold in. IMMUNITY_DAMAGE stays out: C++'s school getter
// reads only the SCHOOL slot.
func (s *session) playerSpellImmunityMasks() (schoolMask, mechanicMask uint32) {
	if s == nil || s.player == nil {
		return 0, 0
	}
	s.spellImmuneMu.Lock()
	rows := make(map[uint64][]uint32, len(s.spellImmuneRows))
	for k, ids := range s.spellImmuneRows {
		rows[k] = ids
	}
	s.spellImmuneMu.Unlock()
	for k := range rows {
		switch uint32(k >> 32) {
		case immunityOpSchool:
			schoolMask |= uint32(k)
		case immunityOpMechanic:
			if m := uint32(k); m < 32 {
				mechanicMask |= 1 << m
			}
		}
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()
	for _, aura := range s.activeAuras {
		if aura == nil {
			continue
		}
		spell, found := wotlk.Spell{}, false
		if s.server != nil && s.server.Data != nil {
			if sp, f, err := s.server.Data.Spell(aura.SpellID); err == nil && f {
				spell, found = sp, true
			}
		}
		schoolMask |= auraEffectMiscMask(aura, spell, found, spellAuraSchoolImmunity)
		mechanicMask |= auraMechanicImmuneMask(aura, spell, found)
	}
	return schoolMask, mechanicMask
}

// creatureSpellImmunityMasks is the creature-caster twin of
// playerSpellImmunityMasks (Unit.cpp:7922-7955): script rows
// (motion.ScriptSpellImmune), template school rows
// (cachedTemplateSchoolImmuneMask, Creature.cpp:2303-2312), and the
// live-aura folds — school via creatureAuraDamageImmunityMasks with a zero
// spell (canSpellPierceImmuneAura never pierces on a zero spell, so the
// fold is the raw OR the C++ getter returns) and mechanic via
// creatureLiveMechanicImmunityMasks. Lock order follows
// creatureImmuneToDamageSpell: motionMu-derived reads first, then auraMu.
func (srv *Server) creatureSpellImmunityMasks(key creatureAuraKey) (schoolMask, mechanicMask uint32) {
	if srv == nil || key.GUID == 0 {
		return 0, 0
	}
	if rows := scriptSpellImmuneRows(srv, key); len(rows) > 0 {
		for k := range rows {
			switch uint32(k >> 32) {
			case immunityOpSchool:
				schoolMask |= uint32(k)
			case immunityOpMechanic:
				if m := uint32(k); m < 32 {
					mechanicMask |= 1 << m
				}
			}
		}
	}
	schoolMask |= srv.cachedTemplateSchoolImmuneMask(key)
	mechanicMask |= srv.cachedTemplateMechanicImmuneMask(key)
	// The C++ getter ORs every IMMUNITY_SCHOOL key unfiltered
	// (Unit.cpp:7922-7931), so the live-aura leg passes an all-bits
	// mask: a misc with bits outside 0x7F still counts in full.
	schoolMask, _ = creatureAuraDamageImmunityMasks(srv, key, wotlk.Spell{}, ^uint32(0), schoolMask, 0)
	if mech, _ := creatureLiveMechanicImmunityMasks(srv, key); mech != 0 {
		mechanicMask |= mech
	}
	return schoolMask, mechanicMask
}

// addCreatureSpellImmuneRow is the non-script twin of the Lua
// creature:ApplySpellImmune bridge (Unit::ApplySpellImmune, Unit.cpp:8268):
// it appends grantingSpellID under key (op<<32|immType) unless already
// present, so a refreshed aura re-firing the linked apply arm cannot stack
// duplicate rows. Callers hold no motionMu.
func (srv *Server) addCreatureSpellImmuneRow(key creatureAuraKey, op, immType, grantingSpellID uint32) {
	if srv == nil {
		return
	}
	srv.motionMu.Lock()
	defer srv.motionMu.Unlock()
	motion := srv.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if motion == nil {
		return
	}
	k := uint64(op)<<32 | uint64(immType)
	if motion.ScriptSpellImmune == nil {
		motion.ScriptSpellImmune = map[uint64][]uint32{}
	}
	for _, id := range motion.ScriptSpellImmune[k] {
		if id == grantingSpellID {
			return
		}
	}
	motion.ScriptSpellImmune[k] = append(motion.ScriptSpellImmune[k], grantingSpellID)
}

// removeCreatureSpellImmuneRows is the apply=false twin of
// addCreatureSpellImmuneRow: it erases every row under
// (op<<32|immType) granted by grantingSpellID, matching C++'s
// equal_range erase of entries whose value is the granting spell
// (Unit.cpp:8272-8280). Callers hold no motionMu.
func (srv *Server) removeCreatureSpellImmuneRows(key creatureAuraKey, op, immType, grantingSpellID uint32) {
	if srv == nil {
		return
	}
	srv.motionMu.Lock()
	defer srv.motionMu.Unlock()
	motion := srv.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if motion == nil {
		return
	}
	if motion.ScriptSpellImmune == nil {
		motion.ScriptSpellImmune = map[uint64][]uint32{}
	}
	k := uint64(op)<<32 | uint64(immType)
	ids := motion.ScriptSpellImmune[k]
	kept := ids[:0]
	for _, id := range ids {
		if id != grantingSpellID {
			kept = append(kept, id)
		}
	}
	if len(kept) == 0 {
		delete(motion.ScriptSpellImmune, k)
	} else {
		motion.ScriptSpellImmune[k] = kept
	}
	if grantingSpellID == 0 {
		tk := uint64(op|immunityOpRemovedBit)<<32 | uint64(immType)
		if len(motion.ScriptSpellImmune[tk]) == 0 {
			motion.ScriptSpellImmune[tk] = []uint32{0}
		}
	}
}

// creatureImmuneToDamageSpell is the creature-target analog of
// isImmuneToDamageSpell: Unit::IsImmunedToDamage(SpellInfo const*)
// (Unit.cpp:7818-7860) applies to any Unit, but Go's player-only
// isImmuneToDamage skipped creature victims entirely, so a creature with
// live aura-39/aura-40 rows took full spell damage. Fold is the same
// misc-based full-coverage OR with the per-entry CanPierceImmuneAura filter
// and the attribute gates; the school/damage masks come from the target's
// live creature auras (m_spellImmune[IMMUNITY_SCHOOL/IMMUNITY_DAMAGE]).
// creatureImmuneToDamage is the mask overload of Unit::IsImmunedToDamage
// (Unit.cpp:7800-7816): no incoming spell, so no attribute gates and no
// pierce filter — the empty-spell twin of creatureImmuneToDamageSpell, whose
// zero-spell path already evaluates exactly this (canSpellPierceImmuneAura
// returns false for a zero immune spell, and the attribute gates pass on
// zero attributes). ScriptedAI gates such as darnavan's SHATTERING_THROW
// check call this overload, not the spell overload.
func creatureImmuneToDamage(srv *Server, key creatureAuraKey, schoolMask uint32) bool {
	return creatureImmuneToDamageSpell(srv, key, wotlk.Spell{}, schoolMask)
}

// cachedTemplateSchoolImmuneMask is the template leg of
// Unit::IsImmunedToDamage (Unit.cpp:7800-7816): Creature::
// LoadTemplateImmunities (Creature.cpp:2279-2313) writes the template
// SpellSchoolImmuneMask rows into m_spellImmune[IMMUNITY_SCHOOL], so the
// damage fold reads them alongside script and live-aura rows. Cache-only
// read: live motions are seated from loadCreatureStats, so the cache is
// warm; a miss returns 0 (today's behavior), never a DB query — this
// path carries no ctx. Hunter pets inherit no template immunities
// (Creature.cpp:2293), matched by the in-tree motion PetType test.
func (srv *Server) cachedTemplateSchoolImmuneMask(key creatureAuraKey) uint32 {
	if srv == nil {
		return 0
	}
	motion := srv.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if motion == nil || (motion.OwnerGUID != 0 && motion.PetType == petTypeHunter) {
		return 0
	}
	return srv.templateSchoolImmuneMaskByEntry(motion.Entry)
}

// templateMechanicImmuneMaskByEntry is the mechanic twin of
// templateSchoolImmuneMaskByEntry: the template MechanicImmuneMask row
// for the entry, translated to getter bits — Creature::
// LoadTemplateImmunities (Creature.cpp:2294-2301) writes template bit
// (i-1) as IMMUNITY_MECHANIC row i, so the getter returns (1<<i).
// Hunter pets inherit no template immunities (Creature.cpp:2293), so
// callers apply the same owner/pet test the resolving twin applies.
func (srv *Server) templateMechanicImmuneMaskByEntry(entry uint32) uint32 {
	if srv == nil {
		return 0
	}
	srv.statsMu.RLock()
	defer srv.statsMu.RUnlock()
	if st, ok := srv.creatureStatsCache[entry]; ok {
		var mask uint32
		// Template bits 0..30 only (mechanics 1..31, Creature.cpp:2296);
		// bit 31 has no mechanic and C++ never reads it.
		for i := uint(0); i < 31; i++ {
			if st.MechanicImmuneMask&(1<<i) != 0 {
				mask |= 1 << (i + 1)
			}
		}
		return mask
	}
	return 0
}

// cachedTemplateMechanicImmuneMask is the template leg of
// Unit::GetMechanicImmunityMask (Unit.cpp:7942-7950) for the
// creature-caster mask getter: Creature::LoadTemplateImmunities
// (Creature.cpp:2294-2301) writes the template MechanicImmuneMask rows
// into m_spellImmune[IMMUNITY_MECHANIC], so the getter reads them
// alongside script and live-aura rows. Cache-only read, like the
// school twin.
func (srv *Server) cachedTemplateMechanicImmuneMask(key creatureAuraKey) uint32 {
	if srv == nil {
		return 0
	}
	motion := srv.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if motion == nil || (motion.OwnerGUID != 0 && motion.PetType == petTypeHunter) {
		return 0
	}
	return srv.templateMechanicImmuneMaskByEntry(motion.Entry)
}

// templateSchoolImmuneMaskByEntry is the cache leg of
// cachedTemplateSchoolImmuneMask for a caller that already resolved the
// motion: the template SpellSchoolImmuneMask row for the entry, 0 on a
// miss. Hunter pets inherit no template immunities (Creature.cpp:2293),
// so callers apply the same owner/pet test the resolving twin applies.
func (srv *Server) templateSchoolImmuneMaskByEntry(entry uint32) uint32 {
	if srv == nil {
		return 0
	}
	srv.statsMu.RLock()
	defer srv.statsMu.RUnlock()
	if st, ok := srv.creatureStatsCache[entry]; ok {
		// LoadTemplateImmunities writes only school bits 0..6
		// (Creature.cpp:2303-2312); stray template bits never become
		// IMMUNITY_SCHOOL rows.
		return st.SpellSchoolImmuneMask & 0x7F
	}
	return 0
}

func creatureImmuneToDamageSpell(srv *Server, key creatureAuraKey, spell wotlk.Spell, schoolMask uint32) bool {
	if srv == nil {
		return false
	}
	// GetSchoolMask derivation, as in isImmuneToDamageSpell: a real
	// spell's normalized mask replaces the caller's; a zero spell keeps
	// the parameter (creatureImmuneToDamage, the mask overload).
	if spell.ID != 0 {
		schoolMask = normalizeSchoolMask(spell.SchoolMask)
	}
	if schoolMask == 0 {
		return false
	}
	// Unit.cpp:7824-7828 attribute gates.
	if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 &&
		spell.AttributesEx3&spellAttr3IgnoreHitResult != 0 {
		return false
	}
	if spell.AttributesEx&spellAttr1UnaffectedBySchoolImmune != 0 ||
		spell.AttributesEx1&spellAttr2UnaffectedByAuraSchoolImmune != 0 {
		return false
	}

	// Script-written IMMUNITY_SCHOOL / IMMUNITY_DAMAGE rows
	// (Unit::IsImmunedToDamage, Unit.cpp:7829-7847): the school fold is
	// per-row with the pierce filter; the damage mask needs full
	// coverage, no pierce (Unit.cpp:7844-7847).
	// C++ iterates ONE container per op (m_spellImmune[IMMUNITY_SCHOOL /
	// IMMUNITY_DAMAGE], Unit.cpp:7831-7847), ORing template, script and
	// live-aura rows together before the full-coverage test — so a
	// multi-school spell covered only by two sources combined still
	// reports immune. Each source below ORs into the shared masks; the
	// school and damage masks stay separate (C++ tests them separately).
	var schoolImmunityMask uint32
	var damageImmunityMask uint32
	if scriptRows := scriptSpellImmuneRows(srv, key); len(scriptRows) > 0 {
		for k, ids := range scriptRows {
			if uint32(k>>32) != immunityOpSchool {
				continue
			}
			bit := uint32(k)
			if bit&schoolMask == 0 {
				continue
			}
			for _, id := range ids {
				var immuneSpell wotlk.Spell
				if id != 0 && srv.Data != nil {
					if sp, found, err := srv.Data.Spell(id); err == nil && found {
						immuneSpell = sp
					}
				}
				if !canSpellPierceImmuneAura(spell, immuneSpell) {
					schoolImmunityMask |= bit
				}
			}
		}
		for k := range scriptRows {
			if uint32(k>>32) == immunityOpDamage {
				damageImmunityMask |= uint32(k)
			}
		}
	}

	// Template IMMUNITY_SCHOOL rows (Creature::LoadTemplateImmunities,
	// Creature.cpp:2303-2312): single-school bits with the placeholder
	// spell id, so the immuneSpellInfo is nil and the row can never be
	// pierced (SpellInfo.cpp:1339, Go's zero-spell twin) — the bits count
	// unconditionally once the attribute gates above have passed.
	schoolImmunityMask |= srv.cachedTemplateSchoolImmuneMask(key)

	schoolImmunityMask, damageImmunityMask = creatureAuraDamageImmunityMasks(srv, key, spell, schoolMask, schoolImmunityMask, damageImmunityMask)
	if schoolImmunityMask&schoolMask == schoolMask {
		return true
	}
	return damageImmunityMask&schoolMask == schoolMask
}

// creatureAuraDamageImmunityMasks folds the live-aura IMMUNITY_SCHOOL /
// IMMUNITY_DAMAGE rows of Unit::IsImmunedToDamage (Unit.cpp:7829-7847)
// into the caller's masks: the school fold is per-row with the pierce
// filter, the damage mask needs full coverage with no pierce filter.
// The caller runs the full-coverage tests. Shared by the
// map-resolving creatureImmuneToDamageSpell and the resolved-motion
// creatureImmuneToDamageResolved so the two can never drift apart.
func creatureAuraDamageImmunityMasks(srv *Server, key creatureAuraKey, spell wotlk.Spell, schoolMask, schoolImmunityMask, damageImmunityMask uint32) (uint32, uint32) {
	srv.auraMu.Lock()
	defer srv.auraMu.Unlock()
	for _, aura := range srv.activeCreatureAuras[key] {
		if aura == nil {
			continue
		}
		immuneSpell, found := wotlk.Spell{}, false
		if srv.Data != nil {
			if sp, f, err := srv.Data.Spell(aura.SpellID); err == nil && f {
				immuneSpell, found = sp, true
			}
		}
		if found && canSpellPierceImmuneAura(spell, immuneSpell) {
			continue
		}
		// Per-effect misc, not the record's: a 39 effect that is not the
		// stored type still writes its IMMUNITY_SCHOOL row.
		if misc := auraEffectMiscMask(aura, immuneSpell, found, spellAuraSchoolImmunity); misc&schoolMask != 0 {
			schoolImmunityMask |= misc
		}
	}
	for _, aura := range srv.activeCreatureAuras[key] {
		if aura == nil {
			continue
		}
		spell, found := wotlk.Spell{}, false
		if srv.Data != nil {
			if sp, f, err := srv.Data.Spell(aura.SpellID); err == nil && f {
				spell, found = sp, true
			}
		}
		damageImmunityMask |= auraEffectMiscMask(aura, spell, found, spellAuraDamageImmunity)
	}
	return schoolImmunityMask, damageImmunityMask
}

// creatureImmuneToDamageResolved is the motionMu-free twin of
// creatureImmuneToDamage for callers that already resolved the victim
// motion and run under motionMu (threatVictimSuppressed, called from
// creatureAddThreat on the damage paths): the map-resolving twin would
// deadlock there — scriptSpellImmuneRows and
// cachedTemplateSchoolImmuneMask both take motionMu through
// findCreatureMotion — so the script rows read the resolved motion
// directly and the template mask reads by its entry. The fold is
// otherwise identical: the zero-spell attribute gates pass vacuously,
// the live-aura fold is the shared creatureAuraDamageImmunityMasks,
// and the full-coverage tests match. vm must be the motion for
// key.GUID on the caller's map/instance.
func creatureImmuneToDamageResolved(srv *Server, key creatureAuraKey, vm *creatureMotion, schoolMask uint32) bool {
	if srv == nil || vm == nil || schoolMask == 0 {
		return false
	}
	var schoolImmunityMask uint32
	var damageImmunityMask uint32
	if len(vm.ScriptSpellImmune) > 0 {
		for k, ids := range vm.ScriptSpellImmune {
			if uint32(k>>32) != immunityOpSchool {
				continue
			}
			bit := uint32(k)
			if bit&schoolMask == 0 {
				continue
			}
			for _, id := range ids {
				var immuneSpell wotlk.Spell
				if id != 0 && srv.Data != nil {
					if sp, found, err := srv.Data.Spell(id); err == nil && found {
						immuneSpell = sp
					}
				}
				if !canSpellPierceImmuneAura(wotlk.Spell{}, immuneSpell) {
					schoolImmunityMask |= bit
				}
			}
		}
		for k := range vm.ScriptSpellImmune {
			if uint32(k>>32) == immunityOpDamage {
				damageImmunityMask |= uint32(k)
			}
		}
	}
	if vm.OwnerGUID == 0 || vm.PetType != petTypeHunter {
		schoolImmunityMask |= srv.templateSchoolImmuneMaskByEntry(vm.Entry)
	}
	schoolImmunityMask, damageImmunityMask = creatureAuraDamageImmunityMasks(srv, key, wotlk.Spell{}, schoolMask, schoolImmunityMask, damageImmunityMask)
	if schoolImmunityMask&schoolMask == schoolMask {
		return true
	}
	return damageImmunityMask&schoolMask == schoolMask
}

// creatureImmuneAuraApplySchoolMask is the creature-target analog of the
// player-side 267 snapshot arm: the OR of the misc (school-mask) values of
// the target's live SPELL_AURA_MOD_IMMUNE_AURA_APPLY_SCHOOL (267) auras
// (GetAuraEffectsByType, Unit.cpp:7984). A record keeps only its first
// effect's stored type/misc, so the scan folds the mask-covered DBC 267
// effects alongside the stored leg (the auraEffectMiscMask twin for
// creature records; the stored leg covers the unknown-spell case).
func (s *Server) creatureImmuneAuraApplySchoolMask(key creatureAuraKey) uint32 {
	if s == nil {
		return 0
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	var mask uint32
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if aura.AuraType == spellAuraModImmuneAuraApplySchool {
			mask |= uint32(aura.MiscValue)
		}
		if s.Data == nil {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == spellAuraModImmuneAuraApplySchool {
				mask |= uint32(effect.MiscValue)
			}
		}
	}
	return mask
}

// creatureLiveMechanicImmunityMasks is the creature-target analog of the
// player-side live mechanic arms (the 77/147 scan in isImmuneToSpellFiltered
// and immunedToSpellEffectEval): the union of the mechanic masks granted by
// the target's live SPELL_AURA_MECHANIC_IMMUNITY (77) and
// SPELL_AURA_MECHANIC_IMMUNITY_MASK (147) auras, plus the 147 spell-effect
// grants. C++ writes these rows into m_spellImmune[IMMUNITY_MECHANIC /
// IMMUNITY_EFFECT] for any Unit when the aura applies
// (SpellInfo::ApplyAllSpellImmunitiesTo, SpellInfo.cpp:2883-2891 and the 147
// table at :2594-2724), so the creature evals must fold them exactly like
// the player evals do. Live-mask bits are mechanic ids (C++
// GetMechanicImmunityMask, Unit.cpp:7945), unlike the template mask whose
// bits are mechanic-1 (Creature.cpp:2299-2301).
func creatureLiveMechanicImmunityMasks(srv *Server, key creatureAuraKey) (uint32, map[uint32]bool) {
	if srv == nil || srv.Data == nil {
		return 0, nil
	}
	srv.auraMu.Lock()
	defer srv.auraMu.Unlock()
	var mask uint32
	effectGrants := make(map[uint32]bool)
	for _, aura := range srv.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			mask |= auraMechanicImmuneMask(aura, wotlk.Spell{}, false)
			continue
		}
		// Mask-gated, not stored-type: a 77/147 effect that is not the
		// record's stored type still writes its IMMUNITY_MECHANIC row in
		// C++ (SpellInfo.cpp:2883-2891).
		mask |= auraMechanicImmuneMask(aura, auraSpell, found)
		for index, eff := range auraSpell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 || eff.Aura != spellAuraMechanicImmunityMask {
				continue
			}
			_, spellEffects := mechanicMask147Grants(auraSpell.ID, eff)
			for _, se := range spellEffects {
				effectGrants[se] = true
			}
		}
	}
	return mask, effectGrants
}

// creatureLiveEffectStateImmunity is the creature-target analog of the
// live 37/38 arms in immunedToSpellEffectEval: the effect ids granted by
// the target's live SPELL_AURA_EFFECT_IMMUNITY (37) auras and the aura
// ids granted by live SPELL_AURA_STATE_IMMUNITY (38) auras, plus the
// SPELL_AURA_MECHANIC_IMMUNITY_MASK (147) AuraTypeImmune inserts
// (mechanicMask147SpellGrants, SpellInfo.cpp:2594-2742). C++ writes
// these rows into m_spellImmune[IMMUNITY_EFFECT / IMMUNITY_STATE] for
// any Unit when the aura applies (SpellInfo.cpp:2913-2920), so the
// creature eval must fold them exactly like the player eval does;
// the 37 arm is ungated (Unit.cpp:7962-7966) while the 38/147-state
// arms live under the ATTR3 gate in Unit.cpp:7977-7980, so the caller
// applies the two sets at different points.
func creatureLiveEffectStateImmunity(srv *Server, key creatureAuraKey) (map[uint32]bool, map[uint32]bool) {
	if srv == nil || srv.Data == nil {
		return nil, nil
	}
	srv.auraMu.Lock()
	defer srv.auraMu.Unlock()
	effectGrants := make(map[uint32]bool)
	stateGrants := make(map[uint32]bool)
	for _, aura := range srv.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		switch aura.AuraType {
		case spellAuraEffectImmunity:
			effectGrants[uint32(aura.MiscValue)] = true
		case spellAuraStateImmunity:
			stateGrants[uint32(aura.MiscValue)] = true
		case spellAuraMechanicImmunity:
			if aura.SpellID == 42292 || aura.SpellID == 59752 {
				stateGrants[spellAuraUseNormalMovementSpeed] = true
			}
		}
		// A record keeps only its first effect's stored type/misc, so a
		// 37/38/147 effect that is not the first aura effect never
		// reaches the switch above, while C++ writes one m_spellImmune
		// row per effect (SpellInfo.cpp:2913-2920, :2594-2742). Fold
		// the mask-covered DBC effects in (the stored leg covers the
		// unknown-spell case); the 147 inserts are per effect, not the
		// whole-spell union the old stored-147 leg used.
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, eff := range auraSpell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			switch eff.Aura {
			case spellAuraEffectImmunity:
				effectGrants[uint32(eff.MiscValue)] = true
			case spellAuraStateImmunity:
				stateGrants[uint32(eff.MiscValue)] = true
			case spellAuraMechanicImmunity:
				if auraSpell.ID == 42292 || auraSpell.ID == 59752 {
					stateGrants[spellAuraUseNormalMovementSpeed] = true
				}
			case spellAuraMechanicImmunityMask:
				auraTypes, _ := mechanicMask147Grants(auraSpell.ID, eff)
				for _, at := range auraTypes {
					stateGrants[at] = true
				}
			}
		}
	}
	return effectGrants, stateGrants
}

// creatureLiveDispelImmune is the creature-target live-aura fold for the
// whole-spell IMMUNITY_DISPEL arm (Unit.cpp:7865-7869): C++ writes one
// m_spellImmune[IMMUNITY_DISPEL] row per SPELL_AURA_DISPEL_IMMUNITY (41)
// effect when the aura applies (SpellInfo::ApplyAllSpellImmunitiesTo,
// SpellInfo.cpp:2893-2894), for any Unit, so the creature arm must fold
// live 41 auras exactly like the player arm does — not script rows only.
// The arm carries no positivity/friendly/pierce gate in C++, so none is
// added here. The stored leg covers the recorded effect when the granting
// spell row is unknown; the mask-gated DBC leg covers the rest. Dispel
// types are set members, not a bitmask, so the scan tests equality per
// effect rather than OR-ing misc values (auraEffectMiscMask would corrupt
// them: 1|2 == 3 would false-match dispel type 3).

func creatureLiveDispelImmune(srv *Server, key creatureAuraKey, dispelType uint32) bool {
	if srv == nil || dispelType == 0 {
		return false
	}
	srv.auraMu.Lock()
	defer srv.auraMu.Unlock()
	for _, aura := range srv.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if aura.AuraType == spellAuraDispelImmunity && uint32(aura.MiscValue) == dispelType {
			return true
		}
		if srv.Data == nil {
			continue
		}
		auraSpell, found, err := srv.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, eff := range auraSpell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if eff.Effect == spellEffectApplyAura && eff.Aura == spellAuraDispelImmunity && uint32(eff.MiscValue) == dispelType {
				return true
			}
		}
	}
	return false
}

// creatureImmuneToSpellEffect mirrors the creature-target per-effect
// immunity chain: Totem::IsImmunedToSpellEffect (Totem.cpp:183-204),
// Creature::IsImmunedToSpellEffect (Creature.cpp:2336-2341), then
// Unit::IsImmunedToSpellEffect (Unit.cpp:7952-7994) fed by the
// Creature::LoadTemplateImmunities (Creature.cpp:2279-2313) and
// flags_extra (Creature.cpp:634-638, 1184-1187) ApplySpellImmune writers.
// stats carries the template rows; isTotem marks a live player totem;
// the 267 arm scans the target's live creature auras via
// creatureImmuneAuraApplySchoolMask (GetAuraEffectsByType, Unit.cpp:7984),
// and friendly is the target's IsFriendlyTo(caster) verdict, precomputed
// by the caller. casterLive is the liveness signal the nil-session sites
// need: a creature caster has no session, so its call sites pass nil for
// caster with casterLive true (the player-side friendlyOverride twin);
// a nil caster with casterLive false keeps the C++ null-caster reading,
// where only non-positive effects immunize.
// isEntryCheckTargetType is the TARGET_CHECK_ENTRY target set
// (SpellInfo.cpp target table): 7 UNIT_SRC_AREA_ENTRY, 8
// UNIT_DEST_AREA_ENTRY, 38 UNIT_NEARBY_ENTRY, 40
// GAMEOBJECT_NEARBY_ENTRY, 46 DEST_NEARBY_ENTRY, 60 UNIT_CONE_ENTRY,
// 110 UNIT_CONE_ENTRY_110. Wider than isEntryAreaTargetType ({7,8}),
// which governs area-target selection, not the immunity check type.
func isEntryCheckTargetType(targetType uint32) bool {
	switch targetType {
	case 7, 8, 38, 40, 46, 60, 110:
		return true
	}
	return false
}

func creatureImmuneToSpellEffect(srv *Server, key creatureAuraKey, spell wotlk.Spell, effIndex int, stats creatureStats, isTotem bool, caster *session, casterLive bool, friendly bool) bool {
	if effIndex < 0 || effIndex >= len(spell.Effects) {
		return false
	}
	eff := spell.Effects[effIndex]
	if eff.Effect == 0 {
		return false
	}
	// Totem::IsImmunedToSpellEffect (Totem.cpp:183-194) and
	// Creature::IsImmunedToSpellEffect (Creature.cpp:2336-2341) run
	// ahead of Unit::IsImmunedToSpellEffect, so their arms sit above
	// the UNAFFECTED_BY_INVULNERABILITY gate: an invulnerability-piercing
	// positive spell still cannot land on a totem, and a piercing heal
	// still cannot land on a mechanical creature.
	// Totem: immune to all positive spells except DUMMY/SCRIPT_EFFECT
	// effects, effects whose first implicit target is the caster,
	// TARGET_CHECK_ENTRY area effects (Go models the entry-area target
	// ids 7/8 via isEntryAreaTargetType), and the stoneclaw-absorb /
	// sentry-bind-sight spells. The aura switch is a raw ApplyAuraName
	// switch in C++ (Totem.cpp:196-202), not IsAura-gated.
	if isTotem {
		if eff.Effect != spellEffectDummy && eff.Effect != spellEffectScriptEffect &&
			spellIsPositive(spell) && eff.ImplicitTargetA != targetUnitCaster &&
			!isEntryCheckTargetType(eff.ImplicitTargetA) &&
			spell.ID != sentryStoneclawSpellID && spell.ID != sentryBindSightSpellID {
			return true
		}
		switch eff.Aura {
		case spellAuraPeriodicDamage, spellAuraPeriodicLeech, spellAuraModFear, spellAuraTransform:
			return true
		}
	}
	// Creature: mechanical creatures are immune to SPELL_EFFECT_HEAL.
	if stats.CreatureType == creatureTypeMechanical && eff.Effect == spellEffectHeal {
		return true
	}
	// Unit::IsImmunedToSpellEffect (Unit.cpp:7958-7959).
	if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 {
		return false
	}
	// Script-written m_spellImmune rows (Unit.cpp:7962-7973):
	// IMMUNITY_EFFECT contains the effect id, IMMUNITY_MECHANIC the
	// effect's mechanic.
	scriptRows := scriptSpellImmuneRows(srv, key)
	if scriptImmuneHas(scriptRows, immunityOpEffect, eff.Effect) {
		return true
	}
	if eff.Mechanic != 0 && scriptImmuneHas(scriptRows, immunityOpMechanic, eff.Mechanic) {
		return true
	}
	// Live 37 auras (SpellInfo.cpp:2918-2920, Unit.cpp:7962-7966):
	// a live SPELL_AURA_EFFECT_IMMUNITY aura whose MiscValue is this
	// effect's id blocks the effect, ungated like the script row above.
	liveEffectGrants, liveStateGrants := creatureLiveEffectStateImmunity(srv, key)
	if liveEffectGrants[eff.Effect] {
		return true
	}
	// IMMUNITY_EFFECT (Unit.cpp:7962-7966): the NO_TAUNT flags_extra arm
	// (Creature.cpp:634-638) and the knockback-immunity arm
	// (Creature.cpp:1184-1187).
	if stats.FlagsExtra&creatureFlagExtraNoTaunt != 0 && eff.Effect == spellEffectAttackMe &&
		!scriptImmuneRemoved(scriptRows, immunityOpEffect, spellEffectAttackMe) {
		return true
	}
	if stats.FlagsExtra&creatureFlagExtraImmunityKnockback != 0 &&
		(eff.Effect == spellEffectKnockBack || eff.Effect == spellEffectKnockBackDest) &&
		!scriptImmuneRemoved(scriptRows, immunityOpEffect, eff.Effect) {
		return true
	}
	// IMMUNITY_MECHANIC (Unit.cpp:7968-7973): the template mask stores bit
	// (i-1) for mechanic i (Creature.cpp:2299-2301).
	if eff.Mechanic != 0 && stats.MechanicImmuneMask&(1<<(eff.Mechanic-1)) != 0 {
		return true
	}
	// Live 77/147 auras (SpellInfo.cpp:2883-2891, :2594-2724): the
	// template/script rows above miss a mechanic-immunity aura applied
	// after spawn — the player per-effect eval folds these, the creature
	// eval did not, so a creature under a live 77/147 aura still took the
	// mechanic's effects through this path.
	if liveMask, liveEffectGrants := creatureLiveMechanicImmunityMasks(srv, key); (eff.Mechanic != 0 && liveMask&(1<<eff.Mechanic) != 0) || liveEffectGrants[eff.Effect] {
		return true
	}
	// IMMUNITY_STATE (Unit.cpp:7977-7989): the NO_TAUNT arm's MOD_TAUNT
	// row — the Unit arm tests ApplyAuraName raw, with no IsAura gate
	// (unlike Player::IsImmunedToSpellEffect's pre-arm, Player.cpp:2018).
	if spell.AttributesEx3&spellAttr3IgnoreHitResult == 0 && eff.Aura != 0 {
		if stats.FlagsExtra&creatureFlagExtraNoTaunt != 0 && eff.Aura == spellAuraModTaunt &&
			!scriptImmuneRemoved(scriptRows, immunityOpState, spellAuraModTaunt) {
			return true
		}
		// IMMUNITY_STATE script row (Unit.cpp:7977-7980): the aura id
		// itself is the immunity type.
		if scriptImmuneHas(scriptRows, immunityOpState, eff.Aura) {
			return true
		}
		// Live 38 auras (SpellInfo.cpp:2913-2916, Unit.cpp:7977-7980)
		// and the 147 AuraTypeImmune inserts, folded under the same
		// ATTR3/aura gate as the script row above.
		if liveStateGrants[eff.Aura] {
			return true
		}
		// SPELL_AURA_MOD_IMMUNE_AURA_APPLY_SCHOOL (267) arm
		// (Unit.cpp:7981-7989): immune to the application of harmful
		// magical effects whose school overlaps a live 267 row's misc
		// mask — harmful means the caster exists and is not friendly to
		// the target, or the effect is not positive. casterLive is the
		// live-caster signal: C++ always passes a Unit here (AddAura
		// passes `this`), while Go creature casters carry no session.
		if spell.AttributesEx1&spellAttr2UnaffectedByAuraSchoolImmune == 0 {
			if mask := srv.creatureImmuneAuraApplySchoolMask(key); mask&normalizeSchoolMask(spell.SchoolMask) != 0 &&
				((casterLive && !friendly) || !spell.IsPositiveEffect(effIndex)) {
				return true
			}
		}
	}
	return false
}

// creatureImmuneToSpell mirrors Creature::IsImmunedToSpell
// (Creature.cpp:2315-2333): the all-effects per-effect fold, then the
// Unit::IsImmunedToSpell arms (Unit.cpp:7852-7922) reachable from the
// template writers — spell-level mechanic and the school fold. IMMUNITY_ID
// rows come from the script bridge and from spell_linked_spell negative
// rows written at aura apply (SpellAuras.cpp:1337-1342); IMMUNITY_DISPEL
// has no template writer, so the script arm stays vacuous without a live
// 41 aura — the live fold below covers that case.
func creatureImmuneToSpell(srv *Server, key creatureAuraKey, spell wotlk.Spell, stats creatureStats, isTotem bool, caster *session, casterLive bool, targetFaction uint32, friendlyToCaster func(uint32) bool) bool {
	scriptRows := scriptSpellImmuneRows(srv, key)
	// The friendly verdict defers to the callback even when caster is nil: the
	// only in-tree callback (creatureTargetImmuneToSpell) already reports false
	// for a nil caster, so this is behavior-identical there, and it lets a
	// return-trip caller pass an always-friendly verdict for a caster that is
	// the target itself (Unit.cpp:7909 IsFriendlyTo(caster) with caster == self).
	// casterLive rides through to the per-effect 267 arm: a nil-session
	// creature caster is still a live C++ Unit (Unit.cpp:7987).
	friendly := friendlyToCaster != nil && friendlyToCaster(targetFaction)
	// Creature::IsImmunedToSpell (Creature.cpp:2315-2333) runs the
	// all-effects fold before delegating to Unit::IsImmunedToSpell, so
	// the fold precedes the IMMUNITY_ID / invulnerability / dispel arms
	// below: a totem or mechanical creature immune to every effect
	// reports immune even to an invulnerability-piercing spell.
	// immunedToAllEffects starts true, so a zero-effect spell reports
	// immune here, as in C++.
	immunedToAllEffects := true
	for i := range spell.Effects {
		if spell.Effects[i].Effect == 0 {
			continue
		}
		if !creatureImmuneToSpellEffect(srv, key, spell, i, stats, isTotem, caster, casterLive, friendly) {
			immunedToAllEffects = false
			break
		}
	}
	if immunedToAllEffects {
		return true
	}
	// Unit::IsImmunedToSpell checks IMMUNITY_ID before the
	// UNAFFECTED_BY_INVULNERABILITY gate (Unit.cpp:7858-7862): a
	// single-spell immunity blocks even a piercing spell, while the
	// dispel arm below sits behind the gate (:7865-7869).
	if scriptImmuneHas(scriptRows, immunityOpID, spell.ID) {
		return true
	}
	if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 {
		return false
	}
	// Script-written m_spellImmune rows (Unit.cpp:7865-7876):
	// IMMUNITY_DISPEL holds the spell's dispel type.
	if spell.DispelType != 0 && scriptImmuneHas(scriptRows, immunityOpDispel, spell.DispelType) {
		return true
	}
	// Live 41 auras (SpellInfo.cpp:2893-2894): the player whole-spell arm
	// folds these, the creature arm did not — a creature carrying a live
	// dispel-immunity aura still took the dispel spell in full.
	if spell.DispelType != 0 && creatureLiveDispelImmune(srv, key, spell.DispelType) {
		return true
	}
	// Spell-level mechanic (Unit.cpp:7870-7876): the template
	// IMMUNITY_MECHANIC rows plus any script-written row.
	if spell.Mechanic != 0 && (stats.MechanicImmuneMask&(1<<(spell.Mechanic-1)) != 0 ||
		scriptImmuneHas(scriptRows, immunityOpMechanic, spell.Mechanic)) {
		return true
	}
	// Live 77/147 auras at spell level (SpellInfo.cpp:2883-2891): the
	// player whole-spell arm folds these, the creature arm did not — a
	// spell whose spell-level mechanic (not any effect mechanic) is covered
	// only by a live aura slipped past the all-effects fold above.
	if spell.Mechanic != 0 {
		if liveMask, _ := creatureLiveMechanicImmunityMasks(srv, key); liveMask&(1<<spell.Mechanic) != 0 {
			return true
		}
	}
	// School fold (Unit.cpp:7888-7919): each template IMMUNITY_SCHOOL row
	// is a single-school bit (Creature.cpp:2303-2312) with the placeholder
	// spell id, so immuneSpellInfo is nil — the row grants immunity unless
	// the spell is positive AND has a caster AND the target is friendly to
	// the caster, and the spell cannot pierce it (nil immuneSpellInfo
	// behaves like Go's zero-value immune spell in
	// canSpellPierceImmuneAura).
	// C++ IsImmunedToSpell (Unit.cpp:7909) exempts a positive spell on a
	// target friendly to its caster; the caster is a live Unit, never nil,
	// so the exemption keys on the friendly verdict alone, not on a
	// non-nil session caster.
	if schoolMask := normalizeSchoolMask(spell.SchoolMask); schoolMask != 0 {
		var schoolImmunityMask uint32
		for row := stats.SpellSchoolImmuneMask; row != 0; row &= row - 1 {
			bit := row & -row
			if bit&schoolMask == 0 {
				continue
			}
			if !spellIsPositive(spell) || !friendly {
				if !canSpellPierceImmuneAura(spell, wotlk.Spell{}) {
					schoolImmunityMask |= bit
				}
			}
		}
		// Script-written IMMUNITY_SCHOOL rows (Unit.cpp:7888-7919):
		// whole masks like SPELL_SCHOOL_MASK_MAGIC ride the same
		// per-row fold; spellId 0 means no immuneSpellInfo (the zero
		// Spell twin), exactly like the template rows above.
		for k, ids := range scriptRows {
			if uint32(k>>32) != immunityOpSchool {
				continue
			}
			bit := uint32(k)
			if bit&schoolMask == 0 {
				continue
			}
			for _, id := range ids {
				var immuneSpell wotlk.Spell
				immuneKnown := false
				if id != 0 && srv.Data != nil {
					if sp, found, err := srv.Data.Spell(id); err == nil && found {
						immuneSpell, immuneKnown = sp, true
					}
				}
				if (immuneKnown && !spellIsPositive(immuneSpell)) || !spellIsPositive(spell) || !friendly {
					if !canSpellPierceImmuneAura(spell, immuneSpell) {
						schoolImmunityMask |= bit
					}
				}
			}
		}
		// Live aura-39 rows (m_spellImmune[IMMUNITY_SCHOOL] via
		// ApplyAllSpellImmunitiesTo, SpellInfo.cpp:2860-2867): the
		// damage path already folds these (creatureImmuneToDamageSpell)
		// but the whole-spell fold above only covered template and
		// script rows, so a creature carrying a live school-immunity
		// aura reported no whole-spell immunity. MiscValue gate, same
		// positivity/friendly/pierce gates as the script rows.
		if srv != nil {
			srv.auraMu.Lock()
			for _, aura := range srv.activeCreatureAuras[key] {
				if aura == nil {
					continue
				}
				immuneSpell, immuneKnown := wotlk.Spell{}, false
				if srv.Data != nil {
					if sp, found, err := srv.Data.Spell(aura.SpellID); err == nil && found {
						immuneSpell, immuneKnown = sp, true
					}
				}
				// Per-effect misc, not the record's.
				misc := auraEffectMiscMask(aura, immuneSpell, immuneKnown, spellAuraSchoolImmunity)
				if misc&schoolMask == 0 {
					continue
				}
				if (immuneKnown && !spellIsPositive(immuneSpell)) || !spellIsPositive(spell) || !friendly {
					if !canSpellPierceImmuneAura(spell, immuneSpell) {
						schoolImmunityMask |= misc
					}
				}
			}
			srv.auraMu.Unlock()
		}
		if schoolImmunityMask&schoolMask == schoolMask {
			return true
		}
	}
	return false
}

// creatureTargetImmunityStats resolves the template rows for a creature
// hit target: entry via the live creature motion, masks via the cached
// per-entry loadCreatureStats. Reports false when the GUID is not a live
// creature (player targets and unresolvable GUIDs use the session-side
// immunity evals instead).
// creatureImmunityStats resolves the stats row used by the
// creature-target immunity folds, with the hunter-pet leg of
// Creature::LoadTemplateImmunities (Creature.cpp:2293) applied:
// hunter pets inherit no template immunities, so the template
// MechanicImmuneMask / SpellSchoolImmuneMask rows read out of the
// stats cache are zeroed for them at decision time. The
// cachedTemplate* getters apply the same owner/pet test; the
// stats-direct folds need it here because they read the masks off
// the stats row instead of the getters.
func (srv *Server) creatureImmunityStats(ctx context.Context, motion *creatureMotion) creatureStats {
	if srv == nil || motion == nil {
		return creatureStats{}
	}
	stats := srv.loadCreatureStats(ctx, motion.Entry)
	if motion.OwnerGUID != 0 && motion.PetType == petTypeHunter {
		stats.MechanicImmuneMask = 0
		stats.SpellSchoolImmuneMask = 0
	}
	return stats
}

func (s *session) creatureTargetImmunityStats(ctx context.Context, targetGUID uint64) (creatureStats, bool) {
	if s == nil || s.server == nil || s.player == nil {
		return creatureStats{}, false
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, targetGUID)
	s.server.motionMu.Unlock()
	if motion == nil {
		return creatureStats{}, false
	}
	return s.server.creatureImmunityStats(ctx, motion), true
}

// creatureFriendlyToCaster mirrors the IsFriendlyTo(caster) verdict from
// the target creature's side: the target faction is not attackable by the
// caster (the same verdict the school folds use).
func (s *session) creatureFriendlyToCaster(caster *session, targetFaction uint32) bool {
	if s == nil || s.server == nil || caster == nil || caster.player == nil {
		return false
	}
	pos := playerPos{Map: caster.player.Map, InstanceID: caster.player.InstanceID, X: caster.player.X, Y: caster.player.Y, Z: caster.player.Z, GUID: caster.playerGUID, Race: caster.player.Race, Class: caster.player.Class, Level: caster.player.Level, FactionTemplate: caster.effectiveFactionTemplate(caster.player.Race), Reputations: playerReputationMap(caster.player.Reputations), Sess: caster}
	return !s.server.isAttackableFaction(targetFaction, pos)
}

// creatureTargetImmuneToSpell is the creature-target whole-spell gate
// (Creature::IsImmunedToSpell) at hit resolution; caster is the casting
// session for the school fold's friendliness gate.
func (s *session) creatureTargetImmuneToSpell(ctx context.Context, targetGUID uint64, spell wotlk.Spell, caster *session, targetFaction uint32) bool {
	stats, ok := s.creatureTargetImmunityStats(ctx, targetGUID)
	if !ok {
		return false
	}
	isTotem := s.server.isTotemGUID(targetGUID)
	friendlyToCaster := func(faction uint32) bool {
		return s.creatureFriendlyToCaster(caster, faction)
	}
	return creatureImmuneToSpell(s.server, creatureAuraKeyForPlayer(*s.player, targetGUID), spell, stats, isTotem, caster, caster != nil, targetFaction, friendlyToCaster)
}

// creatureTargetFullyEffectImmune is the creature-target IMMUNE2 gate:
// every non-zero effect per-effect immune (Spell.cpp:2108-2112, 4491-4492).
func (s *session) creatureTargetFullyEffectImmune(ctx context.Context, targetGUID uint64, spell wotlk.Spell, caster *session, targetFaction uint32) bool {
	stats, ok := s.creatureTargetImmunityStats(ctx, targetGUID)
	if !ok {
		return false
	}
	isTotem := s.server.isTotemGUID(targetGUID)
	friendly := s.creatureFriendlyToCaster(caster, targetFaction)
	key := creatureAuraKeyForPlayer(*s.player, targetGUID)
	anyEffect := false
	for i := range spell.Effects {
		if spell.Effects[i].Effect == 0 {
			continue
		}
		anyEffect = true
		if !creatureImmuneToSpellEffect(s.server, key, spell, i, stats, isTotem, caster, caster != nil, friendly) {
			return false
		}
	}
	return anyEffect
}
