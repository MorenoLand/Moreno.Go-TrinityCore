package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Explicit-target hostility/faction gates for SpellInfo::CheckExplicitTarget.

// SpellCastTargetFlags unit bits (SpellInfo.h:41-47). ENEMY/ALLY/PARTY/RAID
// are never sent by the client; they only validate the explicit unit target.
const (
	targetFlagUnit           uint32 = 0x2
	targetFlagUnitRaid       uint32 = 0x4
	targetFlagUnitParty      uint32 = 0x8
	targetFlagUnitEnemy      uint32 = 0x80
	targetFlagUnitAlly       uint32 = 0x100
	targetFlagUnitPassenger  uint32 = 0x100000 // TARGET_FLAG_UNIT_PASSENGER (SpellInfo.h:68)
	targetFlagSourceLocation uint32 = 0x20     // TARGET_FLAG_SOURCE_LOCATION (SpellInfo.h:44)
	targetFlagDestLocation   uint32 = 0x40     // TARGET_FLAG_DEST_LOCATION (SpellInfo.h:45)
	targetFlagGameObject     uint32 = 0x800    // TARGET_FLAG_GAMEOBJECT (SpellInfo.h:54)
	targetFlagGameObjectItem uint32 = 0x4000   // TARGET_FLAG_GAMEOBJECT_ITEM (SpellInfo.h:58)
	targetFlagItem           uint32 = 0x10     // TARGET_FLAG_ITEM (SpellInfo.h:52)
	targetFlagUnitMinipet    uint32 = 0x10000  // TARGET_FLAG_UNIT_MINIPET (SpellInfo.h:60)
	// targetFlagUnitMask mirrors TARGET_FLAG_UNIT_MASK (SpellInfo.h:70-71).
	targetFlagUnitMask uint32 = targetFlagUnit | targetFlagUnitRaid | targetFlagUnitParty | targetFlagUnitEnemy | targetFlagUnitAlly | targetFlagUnitDead | targetFlagUnitMinipet | targetFlagUnitPassenger
)

// UNIT_FIELD_BYTES_2 PvP-flag byte values (UnitDefines.h:103-106); Go's
// playerState.PVPFlags mirrors the byte exactly.
const (
	pvpFlagPvP       uint8 = 0x01 // UNIT_BYTE2_FLAG_PVP
	pvpFlagFFA       uint8 = 0x04 // UNIT_BYTE2_FLAG_FFA_PVP
	pvpFlagSanctuary uint8 = 0x08 // UNIT_BYTE2_FLAG_SANCTUARY
)

// spellExplicitUnitTargetMask mirrors the unit-target half of
// SpellImplicitTargetInfo::GetExplicitTargetMask (SpellInfo.cpp:134-210).
// Per effect and per TargetA/TargetB, TARGET-reference rows map their
// selection check type to the validating flag: TARGET_CHECK_ENEMY ->
// TARGET_FLAG_UNIT_ENEMY, TARGET_CHECK_ALLY -> TARGET_FLAG_UNIT_ALLY,
// TARGET_CHECK_PARTY -> TARGET_FLAG_UNIT_PARTY, TARGET_CHECK_RAID ->
// TARGET_FLAG_UNIT_RAID, TARGET_CHECK_PASSENGER ->
// TARGET_FLAG_UNIT_PASSENGER. TARGET_OBJECT_TYPE_DEST rows are grouped
// with the UNIT rows under TARGET_REFERENCE_TYPE_TARGET (SpellInfo.cpp:158),
// so target 53 (TARGET_DEST_TARGET_ENEMY, TARGET_CHECK_ENEMY) maps to
// TARGET_FLAG_UNIT_ENEMY as well. The table rows used are:
// 6 -> ENEMY; 21, 45 -> ALLY; 35 -> PARTY; 57 -> RAID (SpellInfo.cpp:226,
// 241, 255, 265, 277); 95 -> PASSENGER (SpellInfo.cpp:184, 315).
// Target 90 (TARGET_UNIT_TARGET_MINIPET) carries TARGET_CHECK_DEFAULT and
// falls through to plain TARGET_FLAG_UNIT (SpellInfo.cpp:184-210), and the
// GetMissingTargetMask extension only ever adds TARGET_FLAG_UNIT
// (SpellInfo.cpp:38-64) — neither implicit path produces
// TARGET_FLAG_UNIT_MINIPET (0x10000, SpellInfo.h:64). The sole live source is
// the raw DBC Targets field, which _InitializeExplicitTargetMask ORs in
// first (SpellInfo.cpp:3347), folded below so the faction gate sees the same
// bit C++ tests at SpellInfo.cpp:1795/1806.
func spellExplicitUnitTargetMask(spell wotlk.Spell) uint32 {
	mask := spell.Targets & targetFlagUnitMinipet
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for _, target := range [2]uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			switch target {
			case 6:
				mask |= targetFlagUnitEnemy
			case 21, 45:
				mask |= targetFlagUnitAlly
			case 35:
				mask |= targetFlagUnitParty
			case 53:
				mask |= targetFlagUnitEnemy // TARGET_DEST_TARGET_ENEMY: DEST rows group with UNIT rows under TARGET_REFERENCE_TYPE_TARGET (SpellInfo.cpp:158-184)
			case 57:
				mask |= targetFlagUnitRaid
			case 90:
				mask |= targetFlagUnit // TARGET_CHECK_DEFAULT fall-through to plain TARGET_FLAG_UNIT (SpellInfo.cpp:184)
			case 95:
				mask |= targetFlagUnitPassenger
			}
		}
	}
	return mask
}

// spellEffectExplicitUsedTargetFlag ports the used-target-object-type column
// of SpellEffectInfo::_data (SpellInfo.cpp:618-775) for effects whose static
// implicit-target type is EFFECT_IMPLICIT_TARGET_EXPLICIT (SpellInfo.h:144),
// as a target-flag mask via GetTargetFlagMask (SpellInfo.cpp:38-64). Effects
// absent from the table are not EXPLICIT-typed and contribute nothing.
func spellEffectExplicitUsedTargetFlag(effect uint32) uint32 {
	switch effect {
	case 5, 29, 43, 69, 83, 144, 145:
		return targetFlagDestLocation | targetFlagUnit // TARGET_OBJECT_TYPE_UNIT_AND_DEST
	case 18, 113:
		return targetFlagCorpseAlly // TARGET_OBJECT_TYPE_CORPSE_ALLY
	case 116:
		return targetFlagCorpseEnemy // TARGET_OBJECT_TYPE_CORPSE_ENEMY
	case 27, 28, 50, 56, 72, 76, 81, 104, 105, 106, 107, 109, 135, 149:
		return targetFlagDestLocation // TARGET_OBJECT_TYPE_DEST
	case 33:
		return targetFlagGameObjectItem // TARGET_OBJECT_TYPE_GOBJ_ITEM
	case 86, 87, 88, 89:
		return targetFlagGameObject // TARGET_OBJECT_TYPE_GOBJ
	case 53, 54, 99, 101, 127, 156, 158:
		return targetFlagItem // TARGET_OBJECT_TYPE_ITEM
	case 1, 2, 6, 7, 8, 9, 10, 11, 16, 17, 19, 24, 31, 35, 36, 38, 40, 41,
		44, 45, 55, 57, 58, 59, 62, 63, 65, 66, 67, 68, 70, 71, 73, 75,
		80, 82, 90, 91, 92, 95, 96, 98, 100, 102, 103, 108, 111, 112,
		114, 115, 117, 119, 120, 121, 123, 124, 125, 126, 128, 129, 130,
		132, 133, 136, 137, 138, 139, 140, 141, 142, 143, 146, 147, 150,
		153, 154, 157, 159, 160, 161, 162, 163, 164:
		return targetFlagUnit // TARGET_OBJECT_TYPE_UNIT
	default:
		return 0
	}
}

// spellMissingExplicitTargetMask mirrors the GetMissingTargetMask arm of
// SpellInfo::_InitializeExplicitTargetMask (SpellInfo.cpp:3358-3371): for
// each effect whose static implicit-target type is
// EFFECT_IMPLICIT_TARGET_EXPLICIT, the used target object type's flag mask
// (SpellEffectInfo::GetMissingTargetMask, SpellInfo.cpp:581-603) is OR'd into
// the explicit mask when the effect's own implicit targets don't already
// provide it. baseMask is the mask accumulated from the DBC Targets field and
// the per-effect GetExplicitTargetMask bits, matching the sequential C++
// loop; the src/dst latch mirrors the trailing switch of
// SpellImplicitTargetInfo::GetExplicitTargetMask (SpellInfo.cpp:203-212) —
// no implicit target number carries TARGET_OBJECT_TYPE_UNIT_AND_DEST, so the
// flag-based latch is exact. The no-max-range strip (SpellInfo.cpp:3367-3369)
// is unmodeled: it needs the DBC SpellRange row, which the pure mask
// functions cannot reach; it only fires for self-range spells whose EXPLICIT
// used type is uncovered, a combination with no known spell.
func spellMissingExplicitTargetMask(spell wotlk.Spell, baseMask uint32) uint32 {
	mask := baseMask
	var srcSet, dstSet bool
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for _, tgt := range [2]uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			fl := spellImplicitTargetObjectFlag(tgt)
			if fl&targetFlagSourceLocation != 0 {
				srcSet = true
			}
			if fl&targetFlagDestLocation != 0 {
				dstSet = true
			}
		}
		used := spellEffectExplicitUsedTargetFlag(eff.Effect)
		if used == 0 {
			continue
		}
		effMask := used
		provided := spellEffectProvidedTargetMask(eff) | mask
		if provided&targetFlagUnitMask != 0 {
			effMask &^= targetFlagUnitMask
		}
		if provided&(targetFlagCorpseAlly|targetFlagCorpseEnemy) != 0 {
			effMask &^= targetFlagUnitMask | targetFlagCorpseAlly | targetFlagCorpseEnemy
		}
		if provided&targetFlagGameObjectItem != 0 {
			effMask &^= targetFlagGameObjectItem | targetFlagGameObject | targetFlagItem
		}
		if provided&targetFlagGameObject != 0 {
			effMask &^= targetFlagGameObject | targetFlagGameObjectItem
		}
		if provided&targetFlagItem != 0 {
			effMask &^= targetFlagItem | targetFlagGameObjectItem
		}
		if dstSet || provided&targetFlagDestLocation != 0 {
			effMask &^= targetFlagDestLocation
		}
		if srcSet || provided&targetFlagSourceLocation != 0 {
			effMask &^= targetFlagSourceLocation
		}
		mask |= effMask
	}
	return mask &^ baseMask
}

// spellExplicitObjectTargetMask mirrors the object-target half of
// SpellInfo::GetExplicitTargetMask (SpellInfo.cpp:1956;
// _InitializeExplicitTargetMask, SpellInfo.cpp:3344-3370) as tested by
// CheckExplicitTarget's null-target arm (SpellInfo.cpp:1784-1790):
// (mask & (TARGET_FLAG_UNIT_MASK | TARGET_FLAG_GAMEOBJECT_MASK |
// TARGET_FLAG_CORPSE_MASK)) != 0. The DBC Targets field is OR'd in first
// (SpellInfo.cpp:3347), then the per-effect GetExplicitTargetMask bits
// (SpellInfo.cpp:134-210): the unit half via spellNeedsExplicitUnitTarget
// (the named check types plus the plain-TARGET_FLAG_UNIT fall-through for
// TARGET-reference UNIT/UNIT_AND_DEST/DEST rows), TARGET_FLAG_GAMEOBJECT
// from target 23 (TARGET_GAMEOBJECT_TARGET — the only TARGET-reference GOBJ
// row; 40/51/52/108 use CASTER/SRC/DEST references and contribute nothing),
// and TARGET_FLAG_GAMEOBJECT_ITEM from target 26
// (TARGET_GAMEOBJECT_ITEM_TARGET). The CORPSE bits arrive via the
// GetMissingTargetMask extension below: a resurrect spell's effect 18/113
// carries used type CORPSE_ALLY (SpellInfo.cpp:636,731) and its implicit
// targets provide no corpse bit, so the missing mask ORs
// TARGET_FLAG_CORPSE_ALLY into the explicit mask (SpellInfo.cpp:3358-3371;
// effect 116 likewise contributes CORPSE_ENEMY). The SRC/DEST-location and
// TRAJ legs are irrelevant to the null arm. The GetMissingTargetMask
// extension (SpellInfo.cpp:3364) for EFFECT_IMPLICIT_TARGET_EXPLICIT
// effects rides spellMissingExplicitTargetMask above.
// explicitWireTargetFitsMask mirrors the object-target validity arm of
// Spell::InitExplicitTargets (Spell.cpp:668-678): a wire target whose object
// type the spell's explicit mask does not need is dropped before the
// selection/self fallbacks run. A gameobject wire target is never adopted as
// the explicit unit target — C++ keeps it as the GO object target on the
// GOTargetInfo path (Go's gameobject_destructible.go wire-GO append is the
// mirror). A corpse wire target is kept exactly when the explicit mask needs
// corpse bits (resurrect 18/113, skin 116) — C++ keeps it as the corpse
// object target (Spell.cpp:674-675) and SelectEffectTypeImplicitTargets
// (Spell.cpp:1785-1805) feeds it to AddCorpseTarget. A unit wire target
// (player, creature, pet, minipet — C++ ToUnit covers them all, including a
// not-released player corpse) needs a unit bit in the mask.
func explicitWireTargetFitsMask(spell wotlk.Spell, target protocol.SpellTargetData) bool {
	if target.Flags&protocol.SpellTargetFlagGameObject != 0 {
		return false
	}
	if target.Flags&(protocol.SpellTargetFlagCorpseEnemy|protocol.SpellTargetFlagCorpseAlly) != 0 {
		return spellExplicitObjectTargetMask(spell)&(targetFlagCorpseAlly|targetFlagCorpseEnemy) != 0
	}
	return spellExplicitObjectTargetMask(spell)&targetFlagUnitMask != 0
}

func spellExplicitObjectTargetMask(spell wotlk.Spell) uint32 {
	mask := spell.Targets & (targetFlagUnitMask | targetFlagGameObject | targetFlagGameObjectItem)
	if spellNeedsExplicitUnitTarget(spell) {
		mask |= targetFlagUnit
	}
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for _, target := range [2]uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			switch target {
			case 23:
				mask |= targetFlagGameObject
			case 26:
				mask |= targetFlagGameObjectItem
			}
		}
	}
	// The GetMissingTargetMask extension (SpellInfo.cpp:3364) for
	// EFFECT_IMPLICIT_TARGET_EXPLICIT effects.
	return mask | spellMissingExplicitTargetMask(spell, mask)
}

// isDestReferenceImplicitTarget lists the implicit target numbers whose
// _data row carries TARGET_REFERENCE_TYPE_DEST (SpellInfo.cpp:216-340).
func isDestReferenceImplicitTarget(target uint32) bool {
	switch target {
	case 8, 16, 28, 29, 31, 34, 52, 78, 79, 80, 81, 82, 83, 84, 85, 86, 87, 88, 89, 91, 107:
		return true
	default:
		return false
	}
}

// spellExplicitDestLocationNeeded mirrors the DEST_LOCATION bit of
// SpellInfo::GetExplicitTargetMask (SpellInfo.cpp:1956;
// _InitializeExplicitTargetMask, SpellInfo.cpp:3344-3373) as tested by
// Spell::InitExplicitTargets (Spell.cpp:700-712): the DBC Targets field,
// then the per-effect SpellImplicitTargetInfo::GetExplicitTargetMask bits
// (SpellInfo.cpp:134-210) in effect order under the dstSet latch — a
// TARGET_REFERENCE_TYPE_DEST row contributes DEST_LOCATION only before
// any TARGET_OBJECT_TYPE_DEST row sets the latch, and TARGET_DEST_TRAJ
// (89) contributes it through its own branch — then the
// GetMissingTargetMask extension for EFFECT_IMPLICIT_TARGET_EXPLICIT
// effects. The no-max-range strip (SpellInfo.cpp:3367-3369) is unmodeled,
// as in spellMissingExplicitTargetMask: it only fires for self-range
// spells. No implicit target number carries
// TARGET_OBJECT_TYPE_UNIT_AND_DEST (SpellInfo.cpp:216-340), so the latch
// is exactly the TARGET_OBJECT_TYPE_DEST list (isDestImplicitTarget).
func spellExplicitDestLocationNeeded(spell wotlk.Spell) bool {
	if spell.Targets&targetFlagDestLocation != 0 {
		return true
	}
	dstSet := false
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for _, tgt := range [2]uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if !dstSet && isDestReferenceImplicitTarget(tgt) {
				return true
			}
			if isDestImplicitTarget(tgt) {
				dstSet = true
			}
		}
	}
	return spellMissingExplicitTargetMask(spell, spell.Targets)&targetFlagDestLocation != 0
}

// isSrcReferenceImplicitTarget lists the implicit target numbers whose
// _data row carries TARGET_REFERENCE_TYPE_SRC (SpellInfo.cpp:216-340).
func isSrcReferenceImplicitTarget(target uint32) bool {
	switch target {
	case 7, 11, 15, 30, 33, 51, 93:
		return true
	default:
		return false
	}
}

// spellHasImplicitSrcCasterTarget reports whether a non-empty effect
// carries TARGET_SRC_CASTER (22), the only TARGET_OBJECT_TYPE_SRC row:
// its DEFAULT-category arm (Spell.cpp:930-936) re-sets the source to the
// caster during selection, re-setting the flag even after a RemoveSrc at
// prepare time.
func spellHasImplicitSrcCasterTarget(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == 22 || eff.ImplicitTargetB == 22 {
			return true
		}
	}
	return false
}

// spellExplicitSourceLocationNeeded mirrors the SOURCE_LOCATION bit of
// SpellInfo::GetExplicitTargetMask (SpellInfo.cpp:1956;
// _InitializeExplicitTargetMask, SpellInfo.cpp:3344-3373) as tested by
// Spell::InitExplicitTargets (Spell.cpp:720-727), in the same shape as
// spellExplicitDestLocationNeeded: the DBC Targets field, then the
// per-effect GetExplicitTargetMask bits (SpellInfo.cpp:134-210) in effect
// order under the srcSet latch — TARGET_DEST_TRAJ (89) contributes
// SOURCE_LOCATION before any TARGET_OBJECT_TYPE_SRC row sets the latch,
// a TARGET_REFERENCE_TYPE_SRC row contributes it before the latch, and a
// TARGET_OBJECT_TYPE_SRC row (22) sets the latch without contributing —
// then the GetMissingTargetMask extension for
// EFFECT_IMPLICIT_TARGET_EXPLICIT effects.
func spellExplicitSourceLocationNeeded(spell wotlk.Spell) bool {
	if spell.Targets&targetFlagSourceLocation != 0 {
		return true
	}
	srcSet := false
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for _, tgt := range [2]uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if tgt == 89 {
				if !srcSet {
					return true
				}
			} else if !srcSet && isSrcReferenceImplicitTarget(tgt) {
				return true
			}
			if tgt == 22 {
				srcSet = true
			}
		}
	}
	return spellMissingExplicitTargetMask(spell, spell.Targets)&targetFlagSourceLocation != 0
}

// explicitSelectionTargetOK mirrors the selection-adoption gate in
// Spell::SetTargetMap (Spell.cpp:684-690): the caster's current selection
// becomes the fallback explicit target only when it resolves to a unit in
// the world (ObjectAccessor::GetUnit) and passes
// SpellInfo::CheckExplicitTarget (SpellInfo.cpp:1793-1816) — the
// IsValidAttackTarget/IsValidAssistTarget flag gates
// (spellTargetUnitBlocked) and the hostility/faction gates
// (explicitTargetFactionBlocked). The GM-invisibility arm is a CheckTarget
// leg (SpellInfo.cpp:1736-1743), not a CheckExplicitTarget leg, so it does
// not participate here.
func (s *session) explicitSelectionTargetOK(ctx context.Context, spell wotlk.Spell, guid uint64) bool {
	tgt, ok := s.getCombatTarget(ctx, guid)
	if !ok {
		return false
	}
	explicitMask := spellExplicitUnitTargetMask(spell)
	// Spell::SetTargetMap (Spell.cpp:678-679): the selection/victim/self
	// fallbacks run only when the explicit mask needs a unit target; a
	// selection is never adopted for dest/GO/item-only spells.
	if explicitMask&targetFlagUnitMask == 0 {
		return false
	}
	assist := explicitMask&(targetFlagUnitAlly|targetFlagUnitParty|targetFlagUnitRaid) != 0
	if spellTargetUnitBlocked(spell, tgt.UnitFlags, tgt.FlagsExtra, assist) {
		return false
	}
	return !s.explicitTargetFactionBlocked(spell, explicitMask, guid, tgt)
}

// resolveExplicitUnitTarget mirrors Spell::InitExplicitTargets (Spell.cpp:659-700)
// and SpellInfo::CheckExplicitTarget (Spell.cpp:5353-5367, SpellInfo.cpp:1784-1816,
// 1736-1743): it resolves the explicit unit target the way C++ fills m_targets
// before CheckCast runs, and validates it the way CheckExplicitTarget does at
// the CheckCast gauntlet position.
//
// Adoption (InitExplicitTargets / SetTargetMap):
//   - a wire unit target is adopted only when its object type fits the spell's
//     explicit mask (explicitWireTargetFitsMask); a mismatched wire unit target
//     is dropped like C++'s RemoveObjectTarget (Spell.cpp:668-678). Gameobject
//     wire targets never adopt as units (they ride the GOTargetInfo path),
//     and the guid type decides, not the flag: a GO guid sent with only the
//     Unit flag is kept as the GO target when the mask takes gameobjects,
//     dropped otherwise — never adopted as a unit, so the faction/blocked
//     gates never run on a getCombatTarget reconstruction of it; a corpse
//     guid (0xF101) is likewise kept as the corpse target when the mask
//     takes corpse bits (resurrect 18/113, skin 116) and the corpse row
//     exists on the caster's map+instance, adopted as the corpse GUID so it
//     rides hitTargets and the GO packet's hit list like C++'s AddCorpseTarget.
//   - the selection/self fallbacks run only when NO wire object target was sent
//     at all (Spell.cpp:668 — the else branch): the selection additionally needs
//     the unit-mask gate and a passing CheckExplicitTarget (Spell.cpp:678-690,
//     explicitSelectionTargetOK); the self fallback fires only on the
//     RAID/PARTY/ALLY mask bits (Spell.cpp:694-696).
//
// The adopted unit is mirrored into the target slot (like m_targets) so the
// CheckTarget gates, the per-effect arms, the START packet, and the completion
// path read the same object C++ does.
//
// Validation (CheckExplicitTarget):
//   - null-target arm (SpellInfo.cpp:1784-1790): BAD_TARGETS when the explicit
//     mask needs a unit, gameobject, or corpse target and none was adopted,
//     with the GAMEOBJECT_ITEM + itemTarget escape (SpellInfo.cpp:1787). A
//     fitting gameobject wire target satisfies the arm like C++'s non-null
//     GO object target, and a fitting corpse wire target like C++'s non-null
//     corpse object target.
//   - unit gates (SpellInfo.cpp:1793-1816): the IsValidAttackTarget/
//     IsValidAssistTarget flag gates (spellTargetUnitBlocked) and the
//     hostility/faction gates (explicitTargetFactionBlocked, BAD_TARGETS).
//   - GM-invisibility gate (SpellInfo.cpp:1736-1743, explicitTargetGMBlocked):
//     SPELL_FAILED_BM_OR_INVISGOD.
//
// Self runs only the faction gate: IsValidAssistTarget returns true for self
// (Object.cpp:3092) but an ENEMY-mask self target is not a valid attack target;
// self is exempt from the GM gate (SpellInfo.cpp:1738, unitTarget != caster).
//
// The function is idempotent: running it on an already-adopted target
// re-derives the same unit, so the CheckCast-position call in handleCastSpell
// and the _cast-tail call in finishSpellCast agree. (C++ re-runs CheckCast at
// _cast for cast-time spells — Spell.cpp:3349 via cast(!m_casttime) at 3841 —
// while instant casts skip the revalidation; the second run here is vacuous
// for instant casts because the gauntlet and the tail execute synchronously
// on the same state.)
//
// Precondition: not a self-cast-only spell (their explicit mask is empty — no
// C++ adoption — and the dedicated arms own their target slot).
//
// Returns the adopted unit GUID (0 if none), the target with the adoption
// mirrored in, and a non-zero SpellCastResult plus debug detail on failure.
func (s *session) resolveExplicitUnitTarget(ctx context.Context, spell wotlk.Spell, target protocol.SpellTargetData) (uint64, protocol.SpellTargetData, uint8, string) {
	adoptedUnit := uint64(0)
	wireObject := target.UnitGUID != 0 && target.Flags&(protocol.SpellTargetFlagUnit|protocol.SpellTargetFlagUnitMinipet|
		protocol.SpellTargetFlagGameObject|protocol.SpellTargetFlagCorpseEnemy|protocol.SpellTargetFlagCorpseAlly) != 0
	// A gameobject guid is never a unit target in C++: SpellCastTargets::Update
	// resolves the shared wire guid slot by guid type (Spell.cpp:462), so a GO
	// guid sent with only the Unit flag still resolves to the GameObject, and
	// InitExplicitTargets keeps it as the GO object target or removes it
	// (Spell.cpp:668-678) — it is never adopted as the unit target, and the
	// CheckExplicitTarget unit gates never run on it (SpellInfo.cpp:1793,
	// ToUnit null). The guid type, not the flag, decides adoption.
	wireGO := wireObject && uint16(target.UnitGUID>>48) == 0xF110
	// A corpse guid resolves by guid type, not by flag, like C++'s
	// SpellCastTargets::Update (Spell.cpp:462): a 0xF101 guid sent with only
	// the Unit flag is still a corpse target, never a unit.
	wireCorpse := wireObject && uint16(target.UnitGUID>>48) == 0xF101
	wireUnit := !wireGO && !wireCorpse && target.UnitGUID != 0 && target.Flags&protocol.SpellTargetFlagGameObject == 0 &&
		target.Flags&(protocol.SpellTargetFlagUnit|protocol.SpellTargetFlagUnitMinipet) != 0
	switch {
	case wireUnit && explicitWireTargetFitsMask(spell, target):
		adoptedUnit = target.UnitGUID
	case wireCorpse && explicitWireTargetFitsMask(spell, target):
		// Spell::InitExplicitTargets (Spell.cpp:668-678) keeps a corpse wire
		// target when the explicit mask needs corpse bits; the corpse must
		// exist on the caster's map+instance (ObjectAccessor::GetCorpse
		// twin) or the adoption fails and the null arm below rejects the
		// cast. The adopted corpse GUID rides hitTargets like C++'s
		// AddCorpseTarget (Spell.cpp:2281) and lands in the GO packet's hit
		// list (Spell.cpp:4515-4517).
		if s.player != nil {
			if _, ok := s.server.lookupCorpse(ctx, target.UnitGUID, s.player.Map, s.player.InstanceID); ok {
				adoptedUnit = target.UnitGUID
			}
		}
	case !wireObject && s.selection != 0 && s.player.CritterGUID != 0 && s.selection == s.player.CritterGUID &&
		spellExplicitUnitTargetMask(spell)&targetFlagUnitMinipet != 0:
		// Spell::InitExplicitTargets selection arm (Spell.cpp:678-690) for
		// the caster's own critter: C++ resolves the TempSummon via
		// ObjectAccessor::GetUnit and CheckExplicitTarget's MINIPET arm
		// (SpellInfo.cpp:1806-1808) passes on pure GUID equality with the
		// caster's UNIT_FIELD_CRITTER. Go registers no creatureMotion for
		// critters, so explicitSelectionTargetOK (getCombatTarget) can never
		// resolve it — the equality needs no target data and is checked
		// here directly.
		adoptedUnit = s.selection
	case !wireObject && s.selection != 0 && s.explicitSelectionTargetOK(ctx, spell, s.selection):
		adoptedUnit = s.selection
	case !wireObject && spellExplicitUnitTargetMask(spell)&(targetFlagUnitAlly|targetFlagUnitParty|targetFlagUnitRaid) != 0:
		adoptedUnit = s.playerGUID
	}
	if adoptedUnit != 0 {
		target.UnitGUID = adoptedUnit
		// A corpse adoption keeps its corpse flags: the Unit flag would make
		// the START/GO target data read the guid as a unit (Spell.cpp:248).
		if !isCorpseGUID(adoptedUnit) {
			target.Flags |= protocol.SpellTargetFlagUnit
		}
	} else if wireUnit {
		target.UnitGUID = 0
		target.Flags &^= protocol.SpellTargetFlagUnit | protocol.SpellTargetFlagUnitMinipet
	} else if wireGO {
		// Lying-flags GO wire target (Unit/Minipet flag, GO guid): C++ keeps
		// it as the GO object target when the explicit mask takes gameobjects,
		// removes it otherwise (Spell.cpp:668-678). The flags are normalized
		// to the guid type so the flag-gated GO readers downstream
		// (spellGameObjectTargetGUID, the wire-GO append) see the same object
		// C++ resolved by guid type; a properly-flagged GO wire target
		// already rides this shape.
		if spellExplicitObjectTargetMask(spell)&(targetFlagGameObject|targetFlagGameObjectItem) != 0 {
			target.Flags &^= protocol.SpellTargetFlagUnit | protocol.SpellTargetFlagUnitMinipet | protocol.SpellTargetFlagCorpseEnemy | protocol.SpellTargetFlagCorpseAlly
			target.Flags |= protocol.SpellTargetFlagGameObject
		} else {
			target.UnitGUID = 0
			target.Flags &^= protocol.SpellTargetFlagUnit | protocol.SpellTargetFlagUnitMinipet | protocol.SpellTargetFlagGameObject | protocol.SpellTargetFlagCorpseEnemy | protocol.SpellTargetFlagCorpseAlly
		}
	} else if wireObject && target.Flags&protocol.SpellTargetFlagGameObject == 0 {
		// Corpse wire target that failed adoption (the mask needs no corpse
		// bits, or the corpse row is missing/stale): C++ removes it
		// (Spell.cpp:674-675) — the null arm below then rejects the cast
		// when the mask needed a corpse target.
		target.UnitGUID = 0
		target.Flags &^= protocol.SpellTargetFlagCorpseEnemy | protocol.SpellTargetFlagCorpseAlly
	}
	// C++ RemoveObjectTarget (Spell.cpp:672-673): a gameobject wire target the
	// explicit mask does not need is dropped from m_targets. The downstream GO
	// readers that matter (the CheckRange GO leg, the GOTargetInfo append) are
	// all mask-gated on a fitting target, so only the unfit wire target is
	// cleared here — without this, an out-of-range unfit GO wire target fails
	// the range check C++ passes with a null GO target.
	if spellGameObjectTargetGUID(target) != 0 &&
		spellExplicitObjectTargetMask(spell)&(targetFlagGameObject|targetFlagGameObjectItem) == 0 {
		target.UnitGUID = 0
		target.Flags &^= protocol.SpellTargetFlagGameObject
	}
	if adoptedUnit == 0 {
		wireGOSatisfies := spellGameObjectTargetGUID(target) != 0 &&
			spellExplicitObjectTargetMask(spell)&(targetFlagGameObject|targetFlagGameObjectItem) != 0
		if !wireGOSatisfies {
			if needed := spellExplicitObjectTargetMask(spell); needed&(targetFlagUnitMask|targetFlagGameObject|targetFlagGameObjectItem|targetFlagCorpseAlly|targetFlagCorpseEnemy) != 0 {
				if needed&targetFlagGameObjectItem == 0 || target.Flags&protocol.SpellTargetFlagItemWireMask == 0 || target.ItemGUID == 0 {
					return 0, target, spellFailedBadTargets, "no explicit target for mask-needing spell"
				}
			}
		}
	} else if tgt, ok := s.getCombatTarget(ctx, adoptedUnit); ok {
		explicitMask := spellExplicitUnitTargetMask(spell)
		if adoptedUnit != s.playerGUID {
			assist := explicitMask&(targetFlagUnitAlly|targetFlagUnitParty|targetFlagUnitRaid) != 0
			if spellTargetUnitBlocked(spell, tgt.UnitFlags, tgt.FlagsExtra, assist) {
				return 0, target, spellFailedBadTargets, "explicit target blocked"
			}
		}
		// IsValidAttackTarget/IsValidAssistTarget pre-gates that run inside
		// CheckExplicitTarget (SpellInfo.cpp:1793-1816) ahead of the
		// hostility terms, for the ENEMY/ALLY/PARTY/RAID check bits only
		// (plain-unit, minipet, and passenger masks never reach IsValid*
		// Target, so their dead/in-flight handling stays with the later
		// CheckTarget gates). Self is exempt, like the blocked and GM
		// gates above (Object.cpp:3092 self arm).
		if adoptedUnit != s.playerGUID && explicitMask&(targetFlagUnitEnemy|targetFlagUnitAlly|targetFlagUnitParty|targetFlagUnitRaid) != 0 {
			// Dead (Object.cpp:2968/3124): IsAllowingDeadTarget exempts.
			// Player targets read isDeadOrGhost (ghosts carry Health=1,
			// so the combatTarget health read would miss them); creature
			// targets read the fetched health. This fires at the gauntlet
			// with BAD_TARGETS, ahead of the completion-path TARGETS_DEAD
			// recheck and ahead of the item path's own dead gate.
			if !spellAllowsDeadTarget(spell) {
				dead := tgt.Health == 0
				if ts := s.server.findSessionByGUID(adoptedUnit); ts != nil && ts.player != nil {
					dead = ts.isDeadOrGhost()
				}
				if dead {
					return 0, target, spellFailedBadTargets, "explicit target dead"
				}
			}
			// Unattackable (Object.cpp:2942/3100): UNIT_STATE_UNATTACKABLE
			// is UNIT_STATE_IN_FLIGHT in this fork (Unit.h:249), so the
			// arm refuses in-flight targets with no bypass — unlike the
			// later CheckTarget in-flight gate, which honors
			// CU_ALLOW_INFLIGHT_TARGET. Only player targets carry the
			// state in Go (taxi paths); creatures fail open.
			if ts := s.server.findSessionByGUID(adoptedUnit); ts != nil && ts.player != nil && ts.inFlight {
				return 0, target, spellFailedBadTargets, "explicit target in flight"
			}
		}
		// Vehicle (Object.cpp:3109-3117, assist only): a seated caster
		// cannot assist its own vehicle or the vehicle carrying it.
		if adoptedUnit != s.playerGUID && explicitMask&(targetFlagUnitAlly|targetFlagUnitParty|targetFlagUnitRaid) != 0 && s.explicitTargetVehicleBlocked(adoptedUnit) {
			return 0, target, spellFailedBadTargets, "explicit target is caster vehicle"
		}
		if s.explicitTargetFactionBlocked(spell, explicitMask, adoptedUnit, tgt) {
			return 0, target, spellFailedBadTargets, "explicit target faction mismatch"
		}
		if adoptedUnit != s.playerGUID && s.explicitTargetGMBlocked(adoptedUnit) {
			return 0, target, spellFailedBmOrInvisGod, "explicit target GM/invisible"
		}
	}
	return adoptedUnit, target, 0, ""
}

// explicitTargetFactionBlocked mirrors the hostility terms that
// SpellInfo::CheckExplicitTarget (SpellInfo.cpp:1799-1816) applies to an
// explicit unit target. TARGET_FLAG_UNIT_ENEMY runs the
// Unit::IsValidAttackTarget hostility term ("can't attack friendly targets"
// - IsFriendlyTo fails in either direction, Object.cpp), so neutral units
// stay valid targets; TARGET_FLAG_UNIT_
// ALLY/PARTY/RAID runs the WorldObject::IsValidAssistTarget term ("can't
// assist non-friendly targets" - GetReactionTo below REP_NEUTRAL in both
// directions, Object.cpp:3145), with the PARTY/RAID membership terms
// (Unit::IsInPartyWith/Unit::IsInRaidWith, Unit.cpp:12126). A wild creature
// target additionally takes the PvC type-flags case (Object.cpp:3173-3183)
// via explicitWildCreatureAssistPasses, and a wild PARTY/RAID target passes
// membership only on TREAT_AS_RAID_UNIT (Unit.cpp:12126).
// TARGET_FLAG_UNIT_MINIPET runs the unitTarget->GetGUID() ==
// unitCaster->GetCritterGUID() term (SpellInfo.cpp:1806-1808): only the
// caster's own vanity-pet minion is a valid target. Go's per-player critter
// GUID (player.CritterGUID, set/cleared by the Unit::SetMinion add/remove
// arms, Unit.cpp:6085-6087/6111-6114) is the UNIT_FIELD_CRITTER mirror, so
// the caster is always the session player here and its null arm is vacuous.
// TARGET_FLAG_UNIT_PASSENGER runs the unitTarget->IsOnVehicle(unitCaster)
// term (SpellInfo.cpp:1809-1811) via explicitTargetPassengerBlocked.
// Returns true when no branch passes and the cast must fail with
// SPELL_FAILED_BAD_TARGETS.
func (s *session) explicitTargetFactionBlocked(spell wotlk.Spell, mask uint32, explicitUnitGUID uint64, tgt combatTarget) bool {
	if mask&(targetFlagUnitEnemy|targetFlagUnitAlly|targetFlagUnitParty|targetFlagUnitRaid|targetFlagUnitMinipet|targetFlagUnitPassenger) == 0 {
		return false
	}
	targetSess := s.server.findSessionByGUID(explicitUnitGUID)
	// A player-owned creature target resolves to its owner's session:
	// IsValidAttackTarget/IsValidAssistTarget run the both-affecting
	// arms (Object.cpp:3028-3080, 3145-3171) on the two affecting
	// players, not the single-direction faction verdict below, so
	// duel-opponent pets, same-group pets, and non-PvP cross-faction
	// pets no longer take the faction gate. An unresolvable owner
	// keeps the faction verdict, as in the creature-caster twin.
	var targetOwner *session
	var ownedFaction uint32
	ownedCreature := false
	var wildMotion *creatureMotion
	if targetSess == nil || targetSess.player == nil {
		if tm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, explicitUnitGUID); tm != nil {
			wildMotion = tm
			if tm.UnitFlags&unitFlagPlayerControlled != 0 && tm.OwnerGUID != 0 {
				if owner := s.server.findSessionByGUID(tm.OwnerGUID); owner != nil && owner.player != nil {
					targetOwner, ownedFaction, ownedCreature = owner, tm.Faction, true
				}
			}
		}
	}
	friendly, hostile := false, false
	duelHostile := false
	if targetSess != nil && targetSess.player != nil {
		// Duel opponents are hostile even across the same faction
		// (WorldObject::GetReactionTo, Object.cpp:2744-2746: "duel - always
		// hostile to opponent"). Go's DuelTeam is the in-progress marker,
		// set after the accept countdown like DUEL_STATE_IN_PROGRESS
		// (Player.cpp:20791-20796).
		duelHostile = s.duelPartner != 0 && s.duelPartner == targetSess.playerGUID &&
			s.player.DuelTeam != 0 && targetSess.player.DuelTeam != 0
		// The ALLY/PARTY/RAID arms run IsValidAssistTarget, whose
		// reaction is GetReactionTo, not faction alliance: a
		// same-group member is friendly even cross-faction and a
		// same-faction FFA pair is hostile (playerReactionAlly).
		// Duel stays on its own arm: attackPvPBlocked below exempts
		// duel opponents from the sanctuary/PvP-flag terms.
		friendly = s.playerReactionAlly(targetSess)
		hostile = !friendly
	} else {
		caster := playerPos{Map: s.player.Map, InstanceID: s.player.InstanceID, X: s.player.X, Y: s.player.Y, Z: s.player.Z, GUID: s.playerGUID, Race: s.player.Race, Class: s.player.Class, Level: s.player.Level, FactionTemplate: s.effectiveFactionTemplate(s.player.Race), Reputations: playerReputationMap(s.player.Reputations), Sess: s}
		friendly = s.server.isFriendlyFaction(tgt.Faction, caster)
		hostile = !friendly && s.server.isHostileFaction(tgt.Faction, caster)
	}
	if mask&targetFlagUnitEnemy != 0 {
		if ownedCreature {
			if s.explicitOwnedCreatureAttackPasses(targetOwner, ownedFaction) {
				return false
			}
		} else if !friendly && !s.explicitWildCreatureAttackBlocked(tgt) && !s.explicitTargetAttackPvPBlocked(targetSess, duelHostile) {
			return false
		}
	}
	if mask&targetFlagUnitAlly != 0 {
		if ownedCreature {
			if s.explicitOwnedCreatureAssistPasses(targetOwner, ownedFaction, !hostile) {
				return false
			}
		} else if targetSess != nil && !hostile && !s.explicitTargetAssistPvPBlocked(targetSess) {
			return false
		} else if targetSess == nil && s.explicitWildCreatureAssistPasses(spell, tgt, wildMotion, !hostile) {
			return false
		}
	}
	// PARTY/RAID membership is Unit::IsInPartyWith/IsInRaidWith
	// (Unit.cpp:12126/12155) via unitInGroupWith, so a charmed player
	// target resolves through its charmer and a wild creature through
	// the TREAT_AS_RAID_UNIT arm, not just the session/owner snapshot.
	if mask&targetFlagUnitParty != 0 && s.server.unitInGroupWith(s.player.Map, s.player.InstanceID, s.playerGUID, explicitUnitGUID, false) {
		if ownedCreature {
			if s.explicitOwnedCreatureAssistPasses(targetOwner, ownedFaction, !hostile) {
				return false
			}
		} else if targetSess != nil && !hostile && !s.explicitTargetAssistPvPBlocked(targetSess) {
			return false
		} else if targetSess == nil && s.explicitWildCreatureAssistPasses(spell, tgt, wildMotion, !hostile) {
			return false
		}
	}
	if mask&targetFlagUnitRaid != 0 && s.server.unitInGroupWith(s.player.Map, s.player.InstanceID, s.playerGUID, explicitUnitGUID, true) {
		if ownedCreature {
			if s.explicitOwnedCreatureAssistPasses(targetOwner, ownedFaction, !hostile) {
				return false
			}
		} else if targetSess != nil && !hostile && !s.explicitTargetAssistPvPBlocked(targetSess) {
			return false
		} else if targetSess == nil && s.explicitWildCreatureAssistPasses(spell, tgt, wildMotion, !hostile) {
			return false
		}
	}
	if mask&targetFlagUnitMinipet != 0 && s.player.CritterGUID != 0 && explicitUnitGUID == s.player.CritterGUID {
		return false
	}
	if mask&targetFlagUnitPassenger != 0 && !s.explicitTargetPassengerBlocked(explicitUnitGUID) {
		return false
	}
	return true
}

// explicitTargetPassengerBlocked mirrors the TARGET_FLAG_UNIT_PASSENGER arm
// of SpellInfo::CheckExplicitTarget (SpellInfo.cpp:1809-1811):
// unitTarget->IsOnVehicle(unitCaster) (Unit.cpp:12074-12077: m_vehicle &&
// m_vehicle == vehicle->GetVehicleKit()). The caster is always the session
// player on this path, so the caster's vehicle kit is the one registered
// under their own GUID (getVehicleKit, vehicle.go:404); a missing kit means
// the caster is not a vehicle and the target cannot ride it. The target
// must occupy one of that kit's seats (VehicleKit.GetSeatForPassenger,
// vehicle.go:94) — kit-pointer equality collapses to the same base GUID,
// the m_vehicle non-null leg collapses to seat occupancy, and seats store
// raw GUIDs so creature passengers ride the same lookup. The unitCaster
// null arm is vacuous (the caster is always a player session here).
// Returns true when the cast must fail with SPELL_FAILED_BAD_TARGETS.
func (s *session) explicitTargetPassengerBlocked(explicitUnitGUID uint64) bool {
	if s == nil || s.server == nil || s.player == nil {
		return true
	}
	kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.playerGUID)
	if kit == nil {
		return true
	}
	seatID, _, _ := kit.GetSeatForPassenger(explicitUnitGUID)
	return seatID < 0
}

// explicitTargetVehicleBlocked mirrors the vehicle arm of
// WorldObject::IsValidAssistTarget (Object.cpp:3109-3117) for a player
// caster against an explicit ALLY/PARTY/RAID target: when the caster is
// seated, the target may not be the vehicle the caster rides
// (unit->IsOnVehicle(unitTarget): the caster's m_vehicle is the target's
// kit) nor the vehicle carrying that vehicle (GetVehicleBase()->
// IsOnVehicle(unitTarget)). The caster's VehicleGUID is the base GUID
// while seated, and a base's own VehicleGUID is the nested-vehicle leg;
// a player base and a creature-motion base are both consulted, and an
// unresolvable base fails open. IsValidAttackTarget has no vehicle arm,
// so ENEMY masks never reach this helper.
// Returns true when the cast must fail with SPELL_FAILED_BAD_TARGETS.
func (s *session) explicitTargetVehicleBlocked(explicitUnitGUID uint64) bool {
	if s == nil || s.player == nil || s.player.VehicleGUID == 0 {
		return false
	}
	if explicitUnitGUID == s.player.VehicleGUID {
		return true
	}
	base := s.player.VehicleGUID
	if ts := s.server.findSessionByGUID(base); ts != nil && ts.player != nil {
		return ts.player.VehicleGUID != 0 && ts.player.VehicleGUID == explicitUnitGUID
	}
	if tm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, base); tm != nil {
		return tm.VehicleGUID != 0 && tm.VehicleGUID == explicitUnitGUID
	}
	return false
}

// explicitOwnedCreatureAttackPasses mirrors the hostility terms of
// WorldObject::IsValidAttackTarget (Object.cpp:3028-3080) for a player
// caster against a player-owned creature target, behind the explicit
// TARGET_FLAG_UNIT_ENEMY check. Both sides have an affecting player, so
// the exactly-one arm (3036-3053) never fires: a decided reaction arm
// (same owner, duel, same group, both FFA) decides first, an undecided
// pair takes the both-directions friendly refusal
// (creatureAffectingReactionFriendly on the caster's and the target's
// effective templates), the duel arm admits outright ahead of sanctuary
// (3062 before 3065), and the rest takes the owner-flag PvP tail
// (target owner PvP-flagged, or both FFA). Sanctuary reads the caster
// player's own byte here - the caster is a player session, unlike the
// creature-caster twin - while the target creature's own sanctuary byte
// has no Go model and fails open. Returns true when the cast may proceed.
func (s *session) explicitOwnedCreatureAttackPasses(targetOwner *session, targetFaction uint32) bool {
	if s == nil || s.player == nil || targetOwner == nil || targetOwner.player == nil {
		return false
	}
	if reactionAlly, decided := playerOwnedCreatureReactionAlly(s, targetOwner); decided {
		if reactionAlly {
			return false
		}
		if s.duelPartner != 0 && s.duelPartner == targetOwner.playerGUID && s.player.DuelTeam != 0 && targetOwner.player.DuelTeam != 0 {
			return true
		}
	} else {
		casterFaction := s.effectiveFactionTemplate(s.player.Race)
		if s.server.creatureAffectingReactionFriendly(s, targetOwner, casterFaction, targetFaction) || s.server.creatureAffectingReactionFriendly(targetOwner, s, targetFaction, casterFaction) {
			return false
		}
	}
	if s.player.PVPFlags&pvpFlagSanctuary != 0 {
		return false
	}
	return chainCreatureAttackPvPTail(s, targetOwner)
}

// explicitOwnedCreatureAssistPasses mirrors the hostility terms of
// WorldObject::IsValidAssistTarget (Object.cpp:3145-3171) for a player
// caster against a player-owned creature target, behind the explicit
// TARGET_FLAG_UNIT_ALLY/PARTY/RAID checks: the PvP case (a target owner
// dueling someone else, or FFA-flagged while the caster is not - the
// sanctuary term reads the target creature's own byte and stays
// unmodeled, as in the creature-caster twin) refuses first, then a
// decided reaction arm decides, and an undecided pair takes the
// both-directions 3149 gate (sessionChainOwnedAssist3149) with the
// single-direction faction verdict as its data-gap fallback. Returns
// true when the cast may proceed; PARTY/RAID membership is the caller's
// additional term (IsInPartyWith/IsInRaidWith on the owner, Unit.cpp:12126).
func (s *session) explicitOwnedCreatureAssistPasses(targetOwner *session, targetFaction uint32, factionAlly bool) bool {
	if s == nil || s.player == nil || targetOwner == nil || targetOwner.player == nil {
		return false
	}
	if playerOwnedCreatureAssistPvPBlocked(s, targetOwner) {
		return false
	}
	if reactionAlly, decided := playerOwnedCreatureReactionAlly(s, targetOwner); decided {
		return reactionAlly
	}
	return s.sessionChainOwnedAssist3149(targetFaction, targetOwner, factionAlly)
}

// explicitWildCreatureAttackBlocked mirrors the exactly-one-affecting-player
// arm of WorldObject::IsValidAttackTarget (Object.cpp:3036-3053) behind the
// explicit TARGET_FLAG_UNIT_ENEMY check for a player caster against a wild
// creature target: the else branch has no resolving player session, so the
// both-affecting arms never fire, and an owner-unresolvable creature takes
// the same arm since its affecting player is absent too. A contested-guard
// target admits outright against a contested-PvP caster, and a saved caster
// row against the target's faction decides on the at-war flag alone: not at
// war refuses, at war and no saved row fall through to admit. The forced-rank
// skip (GetForcedRankIfAny) stays unmodeled - no Go forced-rank model, as in
// the creature-caster twin. Returns true when the cast must fail with
// SPELL_FAILED_BAD_TARGETS.
func (s *session) explicitWildCreatureAttackBlocked(tgt combatTarget) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return false
	}
	if s.server.creatureContestedHostile(tgt.Faction, s) {
		return false
	}
	tpl, found, err := s.server.Data.FactionTemplate(tgt.Faction)
	if err != nil || !found {
		return false
	}
	if !s.server.factionCanHaveReputation(tpl.Faction) {
		return false
	}
	if saved, ok := playerReputationMap(s.player.Reputations)[tpl.Faction]; ok && saved.Flags&factionFlagAtWar == 0 {
		return true
	}
	return false
}

// explicitWildCreatureAssistPasses mirrors WorldObject::IsValidAssistTarget
// (Object.cpp:3149, 3173-3183) for a player caster against a wild creature
// target behind the explicit TARGET_FLAG_UNIT_ALLY/PARTY/RAID checks: the
// non-friendly gate refuses only when BOTH reactions are below neutral,
// via the chain twin sessionChainWildAssist3149 (forward = common template
// rank, reverse = the caster's reputation rank against the target faction,
// contested-guard hostile outright), replacing the single-direction
// isHostileFaction proxy — a template-hostile one-direction pair now
// passes, and a hostile-standing rep pair with a neutral forward rank
// passes too. Then the PvC case: a non-player-controlled target takes the
// type-flags arm unless the spell carries ASSIST_IGNORE_IMMUNE_FLAG, so a
// wild creature without TREAT_AS_RAID_UNIT or CAN_ASSIST refuses. A
// player-controlled motion with an unresolvable owner skips the PvC arm
// (the PvP case owns that flag, its terms unmodeled for an offline owner),
// and an unresolvable motion skips it too (no flags to read, fail open).
// A target IsPvP (tm.PVPFlags) is exempt from the arm (Object.cpp:3179).
// Returns true when the cast may proceed; PARTY/RAID membership is the
// caller's additional term (TREAT_AS_RAID_UNIT, Unit.cpp:12126).
func (s *session) explicitWildCreatureAssistPasses(spell wotlk.Spell, tgt combatTarget, tm *creatureMotion, factionAlly bool) bool {
	if !s.sessionChainWildAssist3149(tgt.Faction, factionAlly) {
		return false
	}
	if tm != nil && tm.UnitFlags&unitFlagPlayerControlled == 0 && tm.PVPFlags&pvpFlagPvP == 0 &&
		spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag == 0 &&
		tm.TypeFlags&(creatureTypeFlagTreatAsRaidUnit|creatureTypeFlagCanAssist) == 0 {
		return false
	}
	return true
}

// explicitTargetAttackPvPBlocked mirrors the player-vs-player tail of
// WorldObject::IsValidAttackTarget (Object.cpp:3045-3080) behind the
// explicit TARGET_FLAG_UNIT_ENEMY check: a duel opponent in progress is
// attackable, sanctuary on either side blocks, otherwise the target must be
// PvP-flagged or both sides in FFA. The UNIT_BYTE2_FLAG_UNK1 fallback term
// is dead in C++ (the flag is never set), so a non-flagged non-FFA target
// blocks the cast. Creature targets degrade to the faction verdict - every
// term here is player-only in C++. Returns true when the cast must fail.
func (s *session) explicitTargetAttackPvPBlocked(targetSess *session, duelHostile bool) bool {
	if targetSess == nil || targetSess.player == nil {
		return false
	}
	if duelHostile {
		return false
	}
	attackerFlags := s.player.PVPFlags
	targetFlags := targetSess.player.PVPFlags
	if attackerFlags&pvpFlagSanctuary != 0 || targetFlags&pvpFlagSanctuary != 0 {
		return true
	}
	if targetFlags&pvpFlagPvP != 0 {
		return false
	}
	if attackerFlags&pvpFlagFFA != 0 && targetFlags&pvpFlagFFA != 0 {
		return false
	}
	return true
}

// playerReactionAlly mirrors the player-vs-player arms of
// WorldObject::GetReactionTo (Object.cpp:2744-2762) ahead of the
// faction-template tail: self is friendly, a duel opponent in progress
// is hostile even same-faction, a same-group member is friendly even
// cross-faction (the IsInSameRaidWith arm, Player.cpp:2543, exists so
// AllowTwoSide.Interaction.Group groups can assist), and two FFA-flagged
// players are hostile even same-faction (the group arm precedes the FFA
// arm, so a same-group FFA pair stays friendly). Alliance equality alone
// misses the cross-faction group case and over-admits duel/FFA pairs.
// Forced-rank (SPELL_AURA_FORCE_REACTION) stays unmodeled: no Go model.
func (s *session) playerReactionAlly(targetSess *session) bool {
	if s == nil || s.player == nil || targetSess == nil || targetSess.player == nil {
		return false
	}
	if targetSess.playerGUID == s.playerGUID {
		return true
	}
	if s.duelPartner != 0 && s.duelPartner == targetSess.playerGUID && s.player.DuelTeam != 0 && targetSess.player.DuelTeam != 0 {
		return false
	}
	if s.groupID != 0 && s.groupID == targetSess.groupID {
		return true
	}
	if targetSess.playerAlliance() != s.playerAlliance() {
		return false
	}
	return s.player.PVPFlags&pvpFlagFFA == 0 || targetSess.player.PVPFlags&pvpFlagFFA == 0
}

// explicitTargetAssistPvPBlocked mirrors the player-vs-player PvP terms of
// WorldObject::IsValidAssistTarget (Object.cpp:3160-3171) behind the
// explicit TARGET_FLAG_UNIT_ALLY/PARTY/RAID checks: a player mid-duel with
// someone else cannot be assisted, a player in an FFA zone cannot be
// assisted from outside one, and a PvP-flagged player outside sanctuary
// cannot be assisted from inside one. Self is exempt from the duel term
// (C++ compares the caster's and target's players). Creature targets
// degrade to the faction verdict - every term here is player-only in C++.
// Returns true when the cast must fail.
func (s *session) explicitTargetAssistPvPBlocked(targetSess *session) bool {
	if targetSess == nil || targetSess.player == nil || targetSess == s {
		return false
	}
	if targetSess.duelPartner != 0 {
		return true
	}
	targetFlags := targetSess.player.PVPFlags
	attackerFlags := s.player.PVPFlags
	if targetFlags&pvpFlagFFA != 0 && attackerFlags&pvpFlagFFA == 0 {
		return true
	}
	if targetFlags&pvpFlagPvP != 0 && attackerFlags&pvpFlagSanctuary != 0 && targetFlags&pvpFlagSanctuary == 0 {
		return true
	}
	return false
}

// playerOwnedCreatureReactionAlly mirrors the player-controlled arms of
// WorldObject::GetReactionTo (Object.cpp:2744-2762) for a player-owned
// creature caster against a player target: the caster's affecting player
// (owner/charmer session) is the reaction subject, so a duel opponent in
// progress is hostile even same-faction, a same-group member is friendly
// even cross-faction (IsInRaidWith, Player.cpp:2543), and two FFA-flagged
// players are hostile even same-faction (the group arm precedes the FFA
// arm; the caster's FFA byte rides the owner's fan-out, Player.cpp:22162).
// The second result reports whether an arm decided: false falls back to
// the faction-template gate (the tail past the reputation arms, which
// need a reputation faction and stay out here, as does forced-rank).
func playerOwnedCreatureReactionAlly(ownerSess, targetSess *session) (bool, bool) {
	if ownerSess == nil || ownerSess.player == nil || targetSess == nil || targetSess.player == nil {
		return false, false
	}
	if targetSess.playerGUID == ownerSess.playerGUID {
		return true, true
	}
	if ownerSess.duelPartner != 0 && ownerSess.duelPartner == targetSess.playerGUID && ownerSess.player.DuelTeam != 0 && targetSess.player.DuelTeam != 0 {
		return false, true
	}
	if ownerSess.groupID != 0 && ownerSess.groupID == targetSess.groupID {
		return true, true
	}
	if ownerSess.player.PVPFlags&pvpFlagFFA != 0 && targetSess.player.PVPFlags&pvpFlagFFA != 0 {
		return false, true
	}
	return false, false
}

// playerOwnedCreatureAssistPvPBlocked mirrors the portable PvP terms of
// WorldObject::IsValidAssistTarget (Object.cpp:3160-3171) for a
// player-owned creature caster: a player mid-duel with someone else
// cannot be assisted, and a player in an FFA zone cannot be assisted
// from outside one (the caster's FFA state rides the owner's byte).
// The sanctuary term stays out: a motion caster carries no sanctuary
// byte (its IsInSanctuary is area-based and unmodeled).
func playerOwnedCreatureAssistPvPBlocked(ownerSess, targetSess *session) bool {
	if ownerSess == nil || ownerSess.player == nil || targetSess == nil || targetSess.player == nil || targetSess.playerGUID == ownerSess.playerGUID {
		return false
	}
	if targetSess.duelPartner != 0 {
		return true
	}
	if targetSess.player.PVPFlags&pvpFlagFFA != 0 && ownerSess.player.PVPFlags&pvpFlagFFA == 0 {
		return true
	}
	return false
}

// sameGroupAs is the player-player half of Unit::IsInPartyWith/
// Unit::IsInRaidWith (Unit.cpp:12126): same group, raid flag matched.
// Creature/pet/charm terms have no Go model.
func (s *session) sameGroupAs(targetSess *session, raid bool) bool {
	if s == nil || targetSess == nil || s.groupID == 0 || targetSess.groupID == 0 || s.groupID != targetSess.groupID {
		return false
	}
	g := s.server.findGroupByID(s.groupID)
	return g != nil && g.IsRaid == raid
}

// sameSubGroupAs is the player-player half of Unit::IsInPartyWith
// (Unit.cpp:12126 -> Player::IsInSameGroupWith, Player.cpp:2536-2541):
// the same group and the same subgroup, with no raid-flag check — a
// raid member in the caster's subgroup IS in party, which
// sameGroupAs(raid=false) missed: it required a non-raid group and
// never compared subgroups.
func (s *session) sameSubGroupAs(targetSess *session) bool {
	if s == nil || targetSess == nil {
		return false
	}
	if s == targetSess {
		return true
	}
	if s.groupID == 0 || targetSess.groupID == 0 || s.groupID != targetSess.groupID {
		return false
	}
	g := s.server.findGroupByID(s.groupID)
	if g == nil {
		return false
	}
	sg1, ok1 := g.memberSubGroup(s.playerGUID)
	sg2, ok2 := g.memberSubGroup(targetSess.playerGUID)
	return ok1 && ok2 && sg1 == sg2
}

// sameRaidGroupAs is the player-player half of Unit::IsInRaidWith
// (Unit.cpp:12155 -> Player::IsInSameRaidWith, Player.cpp:2543): the same
// nonzero group, with no raid-flag check and no subgroup check — a 5-man
// party is a raid for this purpose, so sameGroupAs(raid=true) was wrong
// here: it read every party member as not-in-raid and the Circle of
// Healing RaidCheck stripped them, leaving only the caster.
func (s *session) sameRaidGroupAs(targetSess *session) bool {
	if s == nil || targetSess == nil || s.groupID == 0 || targetSess.groupID == 0 || s.groupID != targetSess.groupID {
		return false
	}
	return s.server.findGroupByID(s.groupID) != nil
}

// explicitTargetGMBlocked mirrors the GM/invisibility gate in
// SpellInfo::CheckTarget (SpellInfo.cpp:1736-1743) for the explicit unit
// path: a player target that is GM-invisible (Unit::IsVisible false) or in
// GM mode (Player::IsGameMaster) rejects the cast with
// SPELL_FAILED_BM_OR_INVISGOD. C++ guards this with unitTarget != caster
// (self is exempt), GetTypeId() == TYPEID_PLAYER (creatures are never
// checked), and (caster->GetAffectingPlayer() || !IsPositive()) - the
// GetAffectingPlayer term is always true in Go since the caster is always
// the player session, so player casters gate positive spells too, like
// C++. Lookup failure degrades to the old accept path. Returns true when
// the cast must fail.
func (s *session) explicitTargetGMBlocked(explicitUnitGUID uint64) bool {
	targetSess := s.server.findSessionByGUID(explicitUnitGUID)
	if targetSess == nil || targetSess.player == nil {
		return false
	}
	flags := targetSess.player.ExtraFlags
	return flags&playerExtraGMInvisible != 0 || flags&playerExtraGMOn != 0
}

// explicitTargetFlyingBlocked mirrors the flying-target gate in
// SpellInfo::CheckTarget (SpellInfo.cpp:1745-1747) for the explicit unit
// path: a unit target with UNIT_STATE_IN_FLIGHT rejects the cast with
// SPELL_FAILED_BAD_TARGETS unless the spell carries
// SPELL_ATTR0_CU_ALLOW_INFLIGHT_TARGET (AttributesCu, SpellInfo.h:196/422,
// mirrored via Server.getSpellCustomAttr). C++ runs this gate in CheckCast
// on the explicit unit target (Spell.cpp:197-201); implicit area/cone/chain
// selection skips CheckTarget entirely (AddUnitTarget with checkIfValid
// false, Spell.cpp:1217/1303 and SelectImplicitChainTargets), so the gate
// applies only here. Go's only in-flight units are players on taxi paths
// (session.inFlight, taxi.go:544; isInFlight mirrors Unit::IsInFlight,
// taxi.go:560); creatures never carry the state. Returns true when the cast
// must fail.
func (s *session) explicitTargetFlyingBlocked(spell wotlk.Spell, explicitUnitGUID uint64) bool {
	if s == nil || explicitUnitGUID == 0 {
		return false
	}
	if s.server != nil && s.server.getSpellCustomAttr(spell.ID)&SpellCustomAttrAllowInflightTarget != 0 {
		return false
	}
	if s.player != nil && explicitUnitGUID == s.playerGUID {
		return s.inFlight
	}
	if s.server != nil {
		if targetSess := s.server.findSessionByGUID(explicitUnitGUID); targetSess != nil {
			return targetSess.inFlight
		}
	}
	return false
}
