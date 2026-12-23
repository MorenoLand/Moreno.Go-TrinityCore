package world

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

type creatureAuraKey struct {
	Map        uint32
	InstanceID uint32
	GUID       uint64
}

// nextAuraApplySeq hands out the next application-order stamp for a fresh
// creature aura (Unit::RestoreDisplayId's newest-to-oldest scan,
// Unit.cpp:10609-10653). A re-application carries the existing record's
// stamp; only a genuinely fresh apply advances the counter.
func (s *Server) nextAuraApplySeq() uint64 {
	return atomic.AddUint64(&s.auraApplySeq, 1)
}

// firstFreeCreatureAuraSlot mirrors the AuraApplication::_Init slot
// search (SpellAuras.cpp:69-78): the first free visible-aura slot in
// 0..MAX_AURAS-1 (255, SpellAuraDefines.h:28) among the target's live
// creature auras. A stopped record still occupies its slot until the
// remove leg deletes it, matching C++ where the slot frees only on
// _Remove. Returns 255 when no slot is free — the C++ no-slot sentinel
// (slot stays MAX_AURAS, no visible aura is registered). Caller must
// hold auraMu.
func (s *Server) firstFreeCreatureAuraSlot(key creatureAuraKey) uint8 {
	used := make(map[uint8]bool, len(s.activeCreatureAuras[key]))
	for _, aura := range s.activeCreatureAuras[key] {
		if aura != nil {
			used[aura.Slot] = true
		}
	}
	for slot := 0; slot < 256; slot++ {
		if !used[uint8(slot)] {
			return uint8(slot)
		}
	}
	return 255
}

func creatureAuraKeyForTarget(target combatTarget) creatureAuraKey {
	return creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}
}

func creatureAuraKeyForPlayer(state playerState, guid uint64) creatureAuraKey {
	return creatureAuraKey{Map: state.Map, InstanceID: state.InstanceID, GUID: guid}
}

func creatureAuraKeyForMotion(motion *creatureMotion) creatureAuraKey {
	if motion == nil {
		return creatureAuraKey{}
	}
	return creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID}
}

// refreshCreaturePhaseOverrideLocked mirrors the creature arm of
// AuraEffect::HandlePhase (SpellAuraEffects.cpp:1581-1632): a creature's
// runtime phase mask is the OR of its remaining SPELL_AURA_PHASE (261) aura
// misc values. With no 261 aura the C++ falls back to PHASEMASK_NORMAL or
// the spawn's data phaseMask — exactly the c.phaseMask row the visibility
// queries already read — so the override exists only while a 261 aura is
// active. The aura's MiscValue carries the effect's misc (see the activeAura
// construction in applyAuraToTarget); multi-effect spells store one record
// per spell ID, so the OR runs over the per-spell records. Caller must hold
// auraMu.
func (s *Server) refreshCreaturePhaseOverrideLocked(key creatureAuraKey) {
	if s == nil || key.GUID == 0 {
		return
	}
	var mask uint32
	if s.activeCreatureAuras != nil {
		if auras, ok := s.activeCreatureAuras[key]; ok {
			for _, aura := range auras {
				if aura != nil && !aura.Stopped && aura.AuraType == spellAuraPhase {
					mask |= uint32(aura.MiscValue)
				}
			}
		}
	}
	if s.creaturePhaseOverride == nil {
		s.creaturePhaseOverride = make(map[creatureAuraKey]uint32)
	}
	if mask == 0 {
		delete(s.creaturePhaseOverride, key)
	} else {
		s.creaturePhaseOverride[key] = mask
	}
}

// creaturePhaseOverrideGUIDs returns the spawn-table GUIDs (c.guid) on mapID
// whose runtime 261-phase override intersects observerMask — observerMask 0
// matches any non-zero override. The visibility queries only see the spawn's
// static c.phaseMask row, so these GUIDs are OR'd into the SQL phase
// predicate. Pets (0xF140) and non-creature keys are excluded: they have no
// creature-table row to match.
func (s *Server) creaturePhaseOverrideGUIDs(mapID uint32, observerMask uint32) []uint32 {
	if s == nil {
		return nil
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	var guids []uint32
	for key, mask := range s.creaturePhaseOverride {
		if key.Map != mapID || mask == 0 || key.GUID>>48 != 0xF130 {
			continue
		}
		if observerMask == 0 || mask&observerMask != 0 {
			guids = append(guids, uint32(key.GUID&0xFFFFFF))
		}
	}
	return guids
}

// creaturePhaseOverrideExcludedGUIDs returns the spawn-table GUIDs whose
// runtime phase override does NOT intersect observerMask (mask 0
// included): their static c.phaseMask row may still match the query, so
// they must be excluded explicitly or a phased-away creature re-creates
// on every re-stream. PHASEMASK_ANYWHERE observers exclude nothing.
func (s *Server) creaturePhaseOverrideExcludedGUIDs(mapID uint32, observerMask uint32) []uint32 {
	if s == nil || observerMask == ^uint32(0) {
		return nil
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	var guids []uint32
	for key, mask := range s.creaturePhaseOverride {
		if key.Map != mapID || key.GUID>>48 != 0xF130 {
			continue
		}
		if mask&observerMask == 0 {
			guids = append(guids, uint32(key.GUID&0xFFFFFF))
		}
	}
	return guids
}

// creaturePhasePredicate builds the SQL phase clause for a creature query:
// the static row gate plus the runtime phase overrides intersecting
// observerMask (OR'd in), minus the overrides that do not intersect
// (excluded outright — the static row alone would re-create a
// phased-away creature). Args are returned in clause order.
func creaturePhasePredicate(staticClause string, overrideGUIDs, excludedGUIDs []uint32) (string, []any) {
	clause := staticClause
	var args []any
	if len(overrideGUIDs) > 0 {
		marks := make([]string, len(overrideGUIDs))
		for i, g := range overrideGUIDs {
			marks[i] = "?"
			args = append(args, g)
		}
		clause = "(" + clause + " OR c.guid IN (" + strings.Join(marks, ",") + "))"
	}
	if len(excludedGUIDs) > 0 {
		marks := make([]string, len(excludedGUIDs))
		for i, g := range excludedGUIDs {
			marks[i] = "?"
			args = append(args, g)
		}
		clause = "(" + clause + " AND c.guid NOT IN (" + strings.Join(marks, ",") + "))"
	}
	return clause, args
}

// creatureAuraScaleSum mirrors the creature half of
// Unit::RecalculateObjectScale (Unit.cpp:10593-10598): the summed amounts
// of SPELL_AURA_MOD_SCALE (61) and SPELL_AURA_MOD_SCALE_2 (239) effects
// on the creature's live auras. The player half is auraObjectScale
// (aura_unit.go); creatures floor at 0.01, not 0.1.
func (s *Server) creatureAuraScaleSum(key creatureAuraKey) int32 {
	// GetTotalAuraModifier applies the Same Effect Stack Rule
	// (Unit.cpp:4831-4855): gated per-type sums, not a raw total.
	return s.creatureAuraTypeSum(key, spellAuraModScale) + s.creatureAuraTypeSum(key, spellAuraModScale2)
}

// recalculateCreatureObjectScale is Unit::RecalculateObjectScale
// (Unit.cpp:10593-10598) for creatures: native scale + the live
// MOD_SCALE/MOD_SCALE_2 aura sum as a percent, floored at 0.01,
// pushed to clients via the object-scale field — the C++
// HandleAuraModScale live push at aura apply/remove. The SetScale
// bridge (lua_creature_events.go) shares the formula; this is the
// aura-path twin.
func (s *Server) recalculateCreatureObjectScale(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	base := motion.BaseScale
	if base <= 0 {
		base = 1
	}
	key := creatureAuraKeyForMotion(motion)
	s.motionMu.Unlock()
	effective := float64(base) + float64(s.creatureAuraScaleSum(key))/100
	if effective < 0.01 {
		effective = 0.01
	}
	// Recalc rebases on native scale: any SetObjectScale script value
	// is overwritten by the recomputed field (Unit.cpp:10593-10598).
	s.creatureSetObjectScale(motion, float32(effective))
}

// creatureSetObjectScale is Creature::SetObjectScale
// (Creature.cpp:3199-3207): OBJECT_FIELD_SCALE_X plus bounding
// radius / combat reach from the live display's model info (pet
// branch 1.0 / 1.5), each times the scale, broadcast live. The
// script-scale slot is the current-field twin GetScale reads.
// Callers must not hold motionMu.
func (s *Server) creatureSetObjectScale(motion *creatureMotion, scale float32) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	displayID := motion.DisplayID
	isPet := motionIsPet(motion)
	motion.ScriptScale, motion.ScriptScaleKnown = scale, true
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	fields := map[int]uint32{objectFieldScale: math.Float32bits(scale)}
	var boundingRadius, combatReach float64
	rowFound := false
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		var br, cr sql.NullFloat64
		if err := s.WorldStore.DB.QueryRowContext(context.Background(), "SELECT BoundingRadius, CombatReach FROM creature_model_info WHERE DisplayID = ?", displayID).Scan(&br, &cr); err == nil {
			rowFound = true
			if isPet {
				boundingRadius, combatReach = 1.0, 1.5
			} else {
				if br.Valid {
					boundingRadius = br.Float64
				}
				if cr.Valid {
					combatReach = cr.Float64
				}
			}
		}
	}
	if rowFound {
		if combatReach < 0.1 {
			combatReach = 1.5
		}
		fields[unitFieldBoundingRadius] = math.Float32bits(float32(boundingRadius) * scale)
		fields[unitFieldCombatReach] = math.Float32bits(float32(combatReach) * scale)
		s.motionMu.Lock()
		motion.BoundingRadius = float32(boundingRadius) * scale
		motion.CombatReach = float32(combatReach) * scale
		s.motionMu.Unlock()
	}
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, fields)
}

// creatureCanInstantCast mirrors the >=1000 arm of
// AuraEffect::HandleModCastingSpeed (SpellAuraEffects.cpp:3901-3922): a
// live SPELL_AURA_MOD_CASTING_SPEED_NOT_STACK (65) or
// SPELL_AURA_HASTE_SPELLS (216) effect with amount >= 1000 sets the
// unit's instant-cast flag (Unit::SetInstantCast) — both types share the
// handler (SpellAuraEffects.cpp:3893-3936) — and
// WorldObject::ModSpellCastTime (Object.cpp:2471) then reduces the cast
// time to 0. Deliberate deviation: the C++ removal re-check scans
// only 65 effects (:3910-3920), so a surviving >=1000 216 does not
// hold the flag there; the live-set read here keeps it.
func (s *Server) creatureCanInstantCast(key creatureAuraKey) bool {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != spellAuraCastingSpeedNotStack && effect.Aura != spellAuraHasteSpells {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if aura.Amounts[index] >= 1000 {
				return true
			}
		}
	}
	return false
}

// creatureCastingSpeedLiveAmounts mirrors the sub-1000 arm of
// AuraEffect::HandleModCastingSpeed (SpellAuraEffects.cpp:3924-3936) for
// creature auras — the creature twin of castingSpeedNotStackLiveAmounts
// (aura_haste.go:191). Each live 65/216 effect with amount < 1000 is a
// candidate; the exclusive-same-effect gate
// (Unit::GetHighestExclusiveSameEffectSpellGroupValue, Unit.cpp:13967)
// keeps an effect only when no same-type rival in a shared exclusive
// group carries |amount| >= its own (ties lose, C++ :3931).
func (s *Server) creatureCastingSpeedLiveAmounts(key creatureAuraKey) []int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return nil
	}
	var cands []statCandidate
	s.auraMu.Lock()
	order := 0
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			order++
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			order++
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != spellAuraCastingSpeedNotStack && effect.Aura != spellAuraHasteSpells {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			// Amounts >= 1000 stay in cands as rivals only: C++
			// GetHighestExclusiveSameEffectSpellGroupValue scans every
			// registered effect of the type (Unit.cpp:13975), so an
			// instant-cast rival still gates a sub-1000 effect dormant
			// (SpellAuraEffects.cpp:3928-3931); the live loop below
			// skips them as candidates.
			cands = append(cands, statCandidate{
				order:       order,
				spellID:     aura.SpellID,
				effectIndex: index,
				amount:      aura.Amounts[index],
				firstRank:   s.spellFirstRank(aura.SpellID),
				auraType:    effect.Aura,
			})
		}
		order++
	}
	s.auraMu.Unlock()
	if len(cands) == 0 {
		return nil
	}
	cache := s.petAuraStackGroups()
	var live []int32
	for _, c := range cands {
		if c.amount >= 1000 {
			continue
		}
		rivalMax := int32(0)
		for _, r := range cands {
			if r.auraType != c.auraType {
				continue
			}
			if r.spellID == c.spellID && r.effectIndex == c.effectIndex && r.order == c.order {
				continue
			}
			if !sharesExclusiveSameEffectGroup(c.firstRank, r.firstRank, cache) {
				continue
			}
			if absAuraAmount(r.amount) > absAuraAmount(rivalMax) {
				rivalMax = r.amount
			}
		}
		if absAuraAmount(rivalMax) >= absAuraAmount(c.amount) {
			continue
		}
		live = append(live, c.amount)
	}
	return live
}

// creatureCastingSpeedCastFactor mirrors the cast-time arm of
// AuraEffect::HandleModCastingSpeed (SpellAuraEffects.cpp:3933/3935) via
// Unit::ApplyCastTimePercentMod (Unit.cpp:10867) for creature auras — the
// creature twin of castingSpeedCastFactor (aura_haste.go:261): positive
// amounts divide UNIT_MOD_CAST_SPEED by (1+amount/100) (haste), negative
// amounts multiply by (1+|amount|/100) (slow), composing multiplicatively.
func (s *Server) creatureCastingSpeedCastFactor(key creatureAuraKey) float64 {
	factor := 1.0
	for _, a := range s.creatureCastingSpeedLiveAmounts(key) {
		if a > 0 {
			factor /= 1.0 + float64(a)/100.0
		} else {
			factor *= 1.0 + float64(-a)/100.0
		}
	}
	return factor
}

// creatureCombatSlowLiveAmounts mirrors the exclusive gate of
// AuraEffect::HandleModCombatSpeedPct (SpellAuraEffects.cpp:3950-3971)
// for creature auras — the creature twin of combatSlowLiveAmounts
// (aura_haste.go:67): SPELL_AURA_MELEE_SLOW (193) and
// SPELL_AURA_MOD_SPEED_SLOW_ALL (252) both feed
// Unit::ApplyCastTimePercentMod, and the rival scan is type-193-only, so
// a 193 effect is gated by other 193 effects in a shared exclusive group
// while 252 effects never gate each other (they always stack). An effect
// is dormant when a rival's |amount| >= its own (ties lose, C++ :3957).
func (s *Server) creatureCombatSlowLiveAmounts(key creatureAuraKey) []int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return nil
	}
	var cands []statCandidate
	s.auraMu.Lock()
	order := 0
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			order++
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			order++
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != spellAuraMeleeSlow && effect.Aura != spellAuraModSpeedSlowAll {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			cands = append(cands, statCandidate{
				order:       order,
				spellID:     aura.SpellID,
				effectIndex: index,
				amount:      aura.Amounts[index],
				firstRank:   s.spellFirstRank(aura.SpellID),
				auraType:    effect.Aura,
			})
		}
		order++
	}
	s.auraMu.Unlock()
	if len(cands) == 0 {
		return nil
	}
	cache := s.petAuraStackGroups()
	var live []int32
	for _, c := range cands {
		rivalMax := int32(0)
		for _, r := range cands {
			if r.auraType != spellAuraMeleeSlow {
				continue
			}
			if r.spellID == c.spellID && r.effectIndex == c.effectIndex && r.order == c.order {
				continue
			}
			if !sharesExclusiveSameEffectGroup(c.firstRank, r.firstRank, cache) {
				continue
			}
			if absAuraAmount(r.amount) > absAuraAmount(rivalMax) {
				rivalMax = r.amount
			}
		}
		if absAuraAmount(rivalMax) >= absAuraAmount(c.amount) {
			continue
		}
		live = append(live, c.amount)
	}
	return live
}

// creatureCombatSlowCastFactor mirrors the cast-time arm of
// AuraEffect::HandleModCombatSpeedPct (SpellAuraEffects.cpp:3962/3967)
// via Unit::ApplyCastTimePercentMod (Unit.cpp:10867) for creature auras —
// the creature twin of combatSlowCastFactor (aura_haste.go:142).
func (s *Server) creatureCombatSlowCastFactor(key creatureAuraKey) float64 {
	factor := 1.0
	for _, a := range s.creatureCombatSlowLiveAmounts(key) {
		if a > 0 {
			factor /= 1.0 + float64(a)/100.0
		} else {
			factor *= 1.0 + float64(-a)/100.0
		}
	}
	return factor
}

// creatureAuraTypeAmountsByMiscMask mirrors the per-effect iteration of
// Unit::GetTotalAuraModifierByMiscMask (Unit.cpp:4937-4946) for creature
// auras: the live amount of each active effect of auraType whose DBC
// MiscValue overlaps miscMask, with the Same Effect Stack Rule applied by
// the gated twin — the raw list read the grouped effects in full.
func (s *Server) creatureAuraTypeAmountsByMiscMask(key creatureAuraKey, auraType uint32, miscMask uint32) []int32 {
	return creatureAuraModifiersByMiscMask(s, key, auraType, miscMask)
}

// creatureMaxNegativeAuraModifierByMechanicMask is the creature-side twin of
// the session maxNegativeAuraModifierByMechanicMask: the most-negative amount
// among the mechanic-gated effects of the aura type (0 when none is
// negative), the SPELL_AURA_MECHANIC_DURATION_MOD_NOT_STACK (234) arm of
// WorldObject::ModSpellDuration (Object.cpp:2381). The min runs over the raw
// amounts — C++ takes the max-negative fold with no stack-rule arm, so the
// gated list (which keeps only the highest-|amount| per group) must not
// feed it.
func creatureMaxNegativeAuraModifierByMechanicMask(s *Server, key creatureAuraKey, auraType uint32, mechanicMask uint32) int32 {
	minValue := int32(0)
	if s == nil || s.Data == nil || key.GUID == 0 || mechanicMask == 0 {
		return minValue
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != auraType {
				continue
			}
			mv := effect.MiscValue
			if mv < 0 || mv >= 32 || mechanicMask&(1<<uint32(mv)) == 0 {
				continue
			}
			if aura.Amounts[index] < minValue {
				minValue = aura.Amounts[index]
			}
		}
	}
	return minValue
}

// creatureMaxNegativeAuraModifierByMiscValue is the creature-side twin of the
// session maxNegativeAuraModifierByMiscValue: the most-negative amount among
// the effects of the aura type whose MiscValue equals miscValue (0 when none
// is negative), the SPELL_AURA_MOD_AURA_DURATION_BY_DISPEL_NOT_STACK (246)
// arm of WorldObject::ModSpellDuration (Object.cpp:2391). Raw amounts, like
// the mechanic-mask twin — no stack-rule arm in the C++ max fold.
func creatureMaxNegativeAuraModifierByMiscValue(s *Server, key creatureAuraKey, auraType uint32, miscValue int32) int32 {
	minValue := int32(0)
	if s == nil || s.Data == nil || key.GUID == 0 {
		return minValue
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != auraType {
				continue
			}
			if effect.MiscValue != miscValue {
				continue
			}
			if aura.Amounts[index] < minValue {
				minValue = aura.Amounts[index]
			}
		}
	}
	return minValue
}

// creatureMaxNegativeAuraModifierByMiscMask is the creature-side twin of the
// session maxNegativeAuraModifierByMiscMask: the most-negative amount among
// the effects of the aura type whose MiscValue overlaps miscMask (0 when none
// is negative), Unit::GetMaxNegativeAuraModifierByMiscMask (Unit.cpp:4967).
// Raw amounts, like the ByMiscValue twin — no stack-rule arm in the C++
// max fold.
func creatureMaxNegativeAuraModifierByMiscMask(s *Server, key creatureAuraKey, auraType uint32, miscMask uint32) int32 {
	minValue := int32(0)
	if s == nil || s.Data == nil || key.GUID == 0 || miscMask == 0 {
		return minValue
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != auraType {
				continue
			}
			if uint32(effect.MiscValue)&miscMask == 0 {
				continue
			}
			if aura.Amounts[index] < minValue {
				minValue = aura.Amounts[index]
			}
		}
	}
	return minValue
}

// creatureMaxPositiveAuraModifierByMiscValue is the creature-side twin of the
// session maxPositiveAuraModifierByMiscValue: the largest positive amount
// among the effects of the aura type whose MiscValue equals miscValue (0 when
// none is positive), Unit::GetMaxPositiveAuraModifierByMiscValue
// (Unit.cpp:4997). Raw amounts — no stack-rule arm in the C++ max fold.
func creatureMaxPositiveAuraModifierByMiscValue(s *Server, key creatureAuraKey, auraType uint32, miscValue int32) int32 {
	maxValue := int32(0)
	if s == nil || s.Data == nil || key.GUID == 0 {
		return maxValue
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != auraType {
				continue
			}
			if effect.MiscValue != miscValue {
				continue
			}
			if aura.Amounts[index] > maxValue {
				maxValue = aura.Amounts[index]
			}
		}
	}
	return maxValue
}

// creatureIgnoreTargetResistArmor mirrors the creature-attacker arms of
// Unit::CalcArmorReducedDamage (Unit.cpp:1632-1650) on the auto-swing path
// (null spellInfo): the attacker's SPELL_AURA_MOD_TARGET_RESISTANCE (123)
// NORMAL-misc flat sum lands on the victim's armor first, then each
// SPELL_AURA_MOD_IGNORE_TARGET_RESIST (269) NORMAL-misc effect shrinks it by
// floor(armor*(100-amount)/100). The 270 leg never fires (null spellInfo),
// the SPELLMOD_IGNORE_ARMOR leg is player-only, and the 280/rating armor
// penetration leg is TYPEID_PLAYER-gated in C++ — creatures get none.
func (s *Server) creatureIgnoreTargetResistArmor(key creatureAuraKey, armor float64) float64 {
	if armor <= 0 {
		return armor
	}
	var flat int32
	for _, amount := range s.creatureAuraTypeAmountsByMiscMask(key, spellAuraModTargetResistance, spellSchoolMaskNormal) {
		flat += amount
	}
	armor += float64(flat)
	for _, amount := range s.creatureAuraTypeAmountsByMiscMask(key, spellAuraModIgnoreTargetResist, spellSchoolMaskNormal) {
		armor = math.Floor(armor * (100 - float64(amount)) / 100)
	}
	if armor < 0 {
		armor = 0
	}
	return armor
}

// creatureAuraDamageDoneFlat mirrors the creature half of the flat arm
// AuraEffect::HandleModDamageDone calls on every target type
// (SpellAuraEffects.cpp: the NORMAL-school gate into
// Unit::UpdateAllDamageDoneMods → Unit::UpdateDamageDoneMods,
// Unit.cpp:9334-9360): the same-effect-gated sum (the SetStatFlatModifier
// TOTAL_VALUE value is GetTotalAuraModifier's gated fold) of
// SPELL_AURA_MOD_DAMAGE_DONE (13) effects whose misc value carries the
// NORMAL school bit.
// Unit::CheckAttackFitToAuraRequirement (Unit.h:1416) returns true for
// non-players, so creatures skip the weapon-fit gate C++-exactly; the player
// twin meleeDamageDoneFlat (aura_damage.go) applies it via
// attackFitsAuraRequirement. Only the flat arm belongs here: the
// percent arm is the separate HandleModDamagePercentDone (79) handler.
func (s *Server) creatureAuraDamageDoneFlat(key creatureAuraKey) int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 0
	}
	var sum int32
	for _, amount := range creatureAuraModifiersByMiscMask(s, key, spellAuraModDamageDone, spellSchoolMaskNormal) {
		sum += amount
	}
	return sum
}

// creatureAuraDamageDonePct mirrors the creature half of the percent arm
// AuraEffect::HandleModDamagePercentDone calls on every target type
// (SpellAuraEffects.cpp:4176-4199): the product of (1 + amount/100) over
// SPELL_AURA_MOD_DAMAGE_PERCENT_DONE (79) effects whose misc value carries
// NORMAL school bit. This is the 79 arm only; the off-hand 122 product
// and 0.5 factor of Unit::UpdateDamagePctDoneMods (Unit.cpp:9393-9413)
// layer on in creatureDamageDoneTotalPct (aura_damage.go), mirroring the
// player twin meleeDamageDonePctMod.
func (s *Server) creatureAuraDamageDonePct(key creatureAuraKey) float64 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 1.0
	}
	mod := 1.0
	for _, amount := range creatureAuraModifiersByMiscMask(s, key, auraModDamagePercentDone, spellSchoolMaskNormal) {
		mod *= 1 + float64(amount)/100
	}
	return mod
}

// creatureAuraAttackPowerFlat mirrors the creature half of
// AuraEffect::HandleAuraModAttackPower (SpellAuraEffects.cpp:4065-4074): the
// summed amounts of SPELL_AURA_MOD_ATTACK_POWER (99) effects, ungated — the
// handler feeds UNIT_MOD_ATTACK_POWER TOTAL_VALUE on every target type.
func (s *Server) creatureAuraAttackPowerFlat(key creatureAuraKey) int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 0
	}
	var sum int32
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != spellAuraModAttackPower {
				continue
			}
			if index < len(aura.Amounts) {
				sum += aura.Amounts[index]
			}
		}
	}
	s.auraMu.Unlock()
	return sum
}

// creatureAuraAttackPowerPct mirrors the creature half of
// AuraEffect::HandleAuraModAttackPowerPercent
// (SpellAuraEffects.cpp:4088-4103): the product of (1 + amount/100) over
// SPELL_AURA_MOD_ATTACK_POWER_PCT (166) effects, ungated — the handler feeds
// UNIT_MOD_ATTACK_POWER TOTAL_PCT on every target type.
func (s *Server) creatureAuraAttackPowerPct(key creatureAuraKey) float64 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 1.0
	}
	mod := 1.0
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != spellAuraAttackPowerPercent {
				continue
			}
			if index < len(aura.Amounts) {
				mod *= 1 + float64(aura.Amounts[index])/100
			}
		}
	}
	s.auraMu.Unlock()
	return mod
}

// motionIsPet mirrors Unit::IsPet (Unit.h:839): (m_unitTypeMask & UNIT_MASK_PET)
// != 0, set only for Pet objects (Pet.cpp:49). In Go only registerPetMotion
// sets motion.PetID, so PetID != 0 is the twin — charmed creatures and any
// guardian/temp-summon motions carry an owner but are not pets, and must not
// receive the IsPet-gated arms (aura-142 BASE_PCT, aura-83 TOTAL_VALUE, the
// 35% owner-armor bonus).
func motionIsPet(motion *creatureMotion) bool {
	return motion != nil && motion.PetID != 0
}

// petBaseArmorBonus sums the live flat TOTAL_VALUE armor legs for a pet
// creature, mirroring Guardian::UpdateArmor's GetFlatModifierValue
// (UNIT_MOD_ARMOR, TOTAL_VALUE) (StatSystem.cpp:1326): the
// SPELL_AURA_MOD_BASE_RESISTANCE (83) pets-only arm with the NORMAL school
// misc bit (SpellAuraEffects.cpp:3340-3350) plus the
// SPELL_AURA_MOD_RESISTANCE (22) NORMAL-school leg, which the school loop
// folds into UNIT_MOD_ARMOR (UNIT_MOD_RESISTANCE_START+0,
// SpellAuraEffects.cpp:3255-3269). The 22/83 arms for players are bridged
// elsewhere; non-pet creatures get nothing (C++ gates on IsPet()).
func (s *Server) petBaseArmorBonus(key creatureAuraKey, isPet bool) float64 {
	if s == nil || key.GUID == 0 || !isPet || s.Data == nil {
		return 0
	}
	bonus := 0.0
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.MiscValue&1 == 0 {
				continue
			}
			switch effect.Aura {
			case spellAuraModBaseResistance, spellAuraModResistance:
			default:
				continue
			}
			if index < len(aura.Amounts) {
				bonus += float64(aura.Amounts[index])
			}
		}
	}
	s.auraMu.Unlock()
	return bonus
}

// petOwnerArmorValue mirrors the IsPet() arm of Guardian::UpdateArmor
// (StatSystem.cpp:1323-1324): hunter and warlock pets gain 35% of the
// owner's armor, added after the agility leg and before the TOTAL_PCT fold.
// Go's character pets (summon/hunter) are the Pet twin; guardians keep 0.
func petOwnerArmorValue(petType uint8, ownerArmor uint32) float64 {
	if petType != petTypeHunter && petType != petTypeSummon {
		return 0
	}
	// CalculatePct(ownerArmor, 35) is integer math in C++
	// (StatSystem.cpp:1323-1324): truncates before the float composition.
	return float64(ownerArmor * 35 / 100)
}

// petOwnerArmorBonus resolves the 35% owner-armor leg of
// Guardian::UpdateArmor (StatSystem.cpp:1323-1324), gated on Unit::IsPet
// (Unit.h:839) via motionIsPet: charmed creatures carry an owner but are
// Creature objects, not Pets, so they get nothing here — a charmed motion's
// zero-value PetType previously read as petTypeSummon (0) and leaked the
// bonus whenever the charmer was connected. C++ recomputes it from
// the owner's live armor whenever the owner's armor changes
// (Player::UpdateArmor calls pet->UpdateArmor(), StatSystem.cpp:283), so a
// connected owner's live armor is the C++-exact source; the
// stat-compute-point snapshot on the motion covers offline owners (the
// established pass-through convention).
func (s *Server) petOwnerArmorBonus(motion *creatureMotion) float64 {
	if s == nil || motion == nil || motion.OwnerGUID == 0 || !motionIsPet(motion) {
		return 0
	}
	if sess := s.playerSessionForGUID(motion.OwnerGUID); sess != nil && sess.player != nil {
		return petOwnerArmorValue(motion.PetType, sess.player.Armor)
	}
	return motion.PetOwnerArmorBonus
}

// statAgilityIndex is STAT_AGILITY (SharedDefines.h: the Stats enum runs
// 0 strength, 1 agility, 2 stamina, 3 intellect, 4 spirit).
const statAgilityIndex = 1

// petGuardianStat mirrors the stat-aura feed of Unit::GetStat for a guardian
// (StatSystem.cpp:1316-1330, 1337-1379): GetTotalStatValue(stat) —
// ((BASE_VALUE + createStat) * BASE_PCT + aura-29 flat) * aura-137 pct —
// before the owner-bonus arms, which Go folds separately. The stat BASE_VALUE
// has no feeder (Unit.cpp) and stays 0; aura-80 (SPELL_AURA_MOD_PERCENT_STAT)
// returns early for non-players (SpellAuraEffects.cpp:3427), so the stat
// BASE_PCT stays 1.0 for guardians. The aura-29 (SPELL_AURA_MOD_STAT,
// SpellAuraEffects.cpp:3379-3413) flat leg sums the live amounts covering the
// stat (misc < 0 or == stat; other misc values are rejected like the C++
// log-and-return) under the exclusive-same-effect winner gate, resolved per
// misc value exactly like Unit::GetHighestExclusiveSameEffectSpellGroupValue
// (Unit.cpp:13967) with checkMiscValue=true: a candidate is suppressed only
// by a peer with the same misc value sharing an exclusive group and a
// strictly larger |amount| (ties to the earliest-applied record, matching
// the C++ apply leg's first-wins). The aura-137
// (SPELL_AURA_MOD_TOTAL_STAT_PERCENTAGE, SpellAuraEffects.cpp:3525-3566) pct
// leg is the handler's gated GetTotalAuraMultiplier product over the live
// effects with misc == stat or == -1 — misc -2 is NOT all-stats for 137,
// unlike 29 (both legs SetStatPctModifier from the gated fold,
// SpellAuraEffects.cpp:3550-3562).
func (s *Server) petGuardianStat(key creatureAuraKey, motion *creatureMotion, stat int) float64 {
	var base float64
	if motion != nil && stat >= 0 && stat < len(motion.Stats) {
		base = float64(motion.Stats[stat])
	}
	if s == nil || s.Data == nil || key.GUID == 0 || stat < 0 || stat > 4 {
		return base
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	// Slot-sorted apply order, matching the other creature folds, so
	// same-effect tie-breaking is deterministic.
	sort.Slice(copies, func(i, j int) bool {
		if copies[i] == nil || copies[j] == nil {
			return copies[j] == nil
		}
		return copies[i].Slot < copies[j].Slot
	})
	type stat29Candidate struct {
		order       int
		spellID     uint32
		effectIndex int
		misc        int32
		amount      int32
		firstRank   uint32
	}
	var cands []stat29Candidate
	var cands137 []auraModifierCandidate
	for order, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		usedStoredAmount := false
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == effect.Aura && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
				usedStoredAmount = true
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amount = effect.BasePoints
			}
			switch effect.Aura {
			case spellAuraModStat:
				if effect.MiscValue < -2 || effect.MiscValue > 4 {
					continue
				}
				if effect.MiscValue < 0 || int(effect.MiscValue) == stat {
					cands = append(cands, stat29Candidate{order: order, spellID: aura.SpellID, effectIndex: index, misc: effect.MiscValue, amount: amount, firstRank: s.spellFirstRank(aura.SpellID)})
				}
			case spellAuraModTotalStatPct:
				if effect.MiscValue < -1 || effect.MiscValue > 4 {
					continue
				}
				if effect.MiscValue == -1 || int(effect.MiscValue) == stat {
					cands137 = append(cands137, auraModifierCandidate{spellID: aura.SpellID, amount: amount})
				}
			}
		}
	}
	cache := s.petAuraStackGroups()
	var flat int64
	for _, c := range cands {
		suppressed := false
		for _, p := range cands {
			if p.order == c.order && p.spellID == c.spellID && p.effectIndex == c.effectIndex {
				continue
			}
			if p.misc != c.misc {
				continue
			}
			if !sharesExclusiveSameEffectGroup(c.firstRank, p.firstRank, cache) {
				continue
			}
			pa, ca := absAuraAmount(p.amount), absAuraAmount(c.amount)
			if pa > ca || (pa == ca && p.order < c.order) {
				suppressed = true
				break
			}
		}
		if !suppressed {
			flat += int64(c.amount)
		}
	}
	totalPct := 1.0
	for _, amount := range gatedCreatureAuraModifierAmounts(s, spellAuraModTotalStatPct, cands137) {
		totalPct *= 1 + float64(amount)/100
	}
	return (base + float64(flat)) * totalPct
}

// statIntellectIndex is STAT_INTELLECT (SharedDefines.h: the Stats enum runs
// 0 strength, 1 agility, 2 stamina, 3 intellect, 4 spirit).
const statIntellectIndex = 3

// petManaMultiplicator mirrors the entry switch in Guardian::UpdateMaxPower
// (StatSystem.cpp:1359-1379).
func petManaMultiplicator(entry uint32) float64 {
	switch entry {
	case 416: // ENTRY_IMP
		return 4.95
	case 1860, 1863, 417, 17252: // ENTRY_VOIDWALKER, ENTRY_SUCCUBUS, ENTRY_FELHUNTER, ENTRY_FELGUARD
		return 11.5
	default:
		return 15.0
	}
}

// petStaminaAuraHealthDelta mirrors the stamina arm of
// Guardian::UpdateMaxHealth (StatSystem.cpp:1336-1357):
// (GetStat(STAT_STAMINA) - GetCreateStat(STAT_STAMINA)) * multiplicator.
// GetStat carries the live aura-29/137 feed (petGuardianStat) plus the owner
// bonus; the owner bonus already lives in the stored max through
// petOwnerStaminaHealthBonus, so this returns only the aura-feed part:
// (auraFed - createStamina) * petHealthMultiplicator(entry). C++ recomputes
// it on every UpdateStats — including aura apply/remove — not just at the
// pet stat-compute points.
func (s *Server) petStaminaAuraHealthDelta(key creatureAuraKey, motion *creatureMotion, entry uint32) float64 {
	if s == nil || motion == nil || len(motion.Stats) <= statStaminaIndex {
		return 0
	}
	fed := s.petGuardianStat(key, motion, statStaminaIndex)
	return (fed - float64(motion.Stats[statStaminaIndex])) * petHealthMultiplicator(entry)
}

// petIntellectAuraManaDelta mirrors the intellect arm of
// Guardian::UpdateMaxPower (StatSystem.cpp:1359-1379):
// (GetStat(STAT_INTELLECT) - GetCreateStat(STAT_INTELLECT)) * multiplicator.
// Unlike the owner-intellect bonus (warlock/mage pets only,
// StatSystem.cpp:1251-1257), the (GetStat - createStat) arm applies to every
// guardian — a hunter pet carrying an intellect aura gains max mana in C++.
func (s *Server) petIntellectAuraManaDelta(key creatureAuraKey, motion *creatureMotion, entry uint32) float64 {
	if s == nil || motion == nil || len(motion.Stats) <= statIntellectIndex {
		return 0
	}
	fed := s.petGuardianStat(key, motion, statIntellectIndex)
	return (fed - float64(motion.Stats[statIntellectIndex])) * petManaMultiplicator(entry)
}

// creatureHealthAuraMods folds the live UNIT_MOD_HEALTH modifier auras on a
// creature motion (SpellAuraEffects.cpp:3650-3768): 34/230/250 flat amounts
// sum into TOTAL_VALUE (HandleAuraModIncreaseHealth feeds
// HandleStatFlatModifier, whose flat group sums like the 22/83 legs),
// 282 multiplies BASE_PCT and 133 multiplies TOTAL_PCT (both
// ApplyStatPctModifier product folds; the remove leg rebuilds the product
// from the remaining auras, SpellAuraEffects.cpp:3742). Amounts resolve per
// effect like the other creature folds (stored amount, then aura record,
// then DBC base points).
func (s *Server) creatureHealthAuraMods(key creatureAuraKey) (flat int32, basePct, totalPct float64) {
	basePct, totalPct = 1, 1
	if s == nil || s.Data == nil || key.GUID == 0 {
		return 0, 1, 1
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		usedStoredAmount := false
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == effect.Aura && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
				usedStoredAmount = true
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amount = effect.BasePoints
			}
			switch effect.Aura {
			case spellAuraModIncreaseHealth, spellAuraModIncreaseHealthOld, spellAuraModIncreaseHealth2:
				flat += amount
			case spellAuraModBaseHealthPct:
				basePct *= 1 + float64(amount)/100
			case spellAuraModIncreaseHealthPercent:
				totalPct *= 1 + float64(amount)/100
			}
		}
	}
	return flat, basePct, totalPct
}

// creaturePowerAuraMods is the UNIT_MOD_POWER_START+power twin of
// creatureHealthAuraMods (SpellAuraEffects.cpp:3686-3727): 35 flat amounts
// sum into TOTAL_VALUE (misc-gated to the power) and 132 multiplies
// TOTAL_PCT (ApplyStatPctModifier product fold). No BASE feeders exist for
// the power modifiers in C++.
func (s *Server) creaturePowerAuraMods(key creatureAuraKey, power uint32) (flat int32, totalPct float64) {
	totalPct = 1
	if s == nil || s.Data == nil || key.GUID == 0 {
		return 0, 1
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		usedStoredAmount := false
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.MiscValue != int32(power) {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == effect.Aura && !usedStoredAmount && aura.BaseAmounts[index] == 0 {
				amount = int32(aura.Amount)
				usedStoredAmount = true
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amount = effect.BasePoints
			}
			switch effect.Aura {
			case spellAuraModIncreaseEnergy:
				flat += amount
			case spellAuraModIncreaseEnergyPercent:
				totalPct *= 1 + float64(amount)/100
			}
		}
	}
	return flat, totalPct
}

// recomputeCreatureMaxHealthPower folds the live UNIT_MOD_HEALTH /
// UNIT_MOD_POWER modifier auras over the banked aura-free base — the
// Creature::UpdateMaxHealth / Creature::UpdateMaxPower twins
// (StatSystem.cpp:1024-1041): ((base*basePct282)+flat34/230/250)*totalPct133
// for health (GetTotalAuraModValue composition, Unit.cpp:9437-9448),
// (base+flat35)*totalPct132 per misc-gated power (Creature::UpdateMaxPower
// keys UNIT_MOD_POWER_START+power off the power, :1030-1041). Creatures have
// no stamina/intellect arm. A zero bank falls back to the stored max
// (callers bank the fallback before writing when the motion predates the
// bank fields). Callers must not hold auraMu or motionMu.
func (s *Server) recomputeCreatureMaxHealthPower(key creatureAuraKey, motion *creatureMotion) (newMaxHealth uint32, newMaxPowers [7]uint32) {
	if motion == nil {
		return 0, [7]uint32{}
	}
	base := motion.BaseMaxHealth
	if base == 0 {
		base = motion.MaxHealth
	}
	flat, basePct, totalPct := s.creatureHealthAuraMods(key)
	v := (float64(base)*basePct + float64(flat)) * totalPct
	if v < 1 {
		v = 1
	}
	newMaxHealth = uint32(v)
	for p := 0; p < 7; p++ {
		powerBase := motion.BaseMaxPowers[p]
		if powerBase == 0 {
			// GetCreatePowerValue leg (Unit.cpp:9679-9701) when no
			// BASE_VALUE is banked; mana's create value banks at
			// spawn, so slot 0 falls back to the stored max.
			powerBase = getCreatePowerValue(uint32(p), motion.PetType == petTypeHunter, motion.MaxPowers[0])
			if p != 0 && powerBase == 0 {
				powerBase = motion.MaxPowers[p]
			}
		}
		pflat, ptotal := s.creaturePowerAuraMods(key, uint32(p))
		pv := (float64(powerBase) + float64(pflat)) * ptotal
		if pv < 0 {
			pv = 0
		}
		// Creature::UpdateMaxPower rounds with std::lroundf
		// (StatSystem.cpp:1040); Guardian::UpdateMaxPower truncates.
		newMaxPowers[p] = uint32(math.Round(pv))
	}
	return newMaxHealth, newMaxPowers
}

// recomputeCreatureHealthPowerOnAuraChange is the non-pet twin of
// recomputePetDerivedOnStatAuraChange: Creature::UpdateMaxHealth /
// UpdateMaxPower (StatSystem.cpp:1024-1041) refold the live 34/230/250/133/
// 282 and 35/132 auras over the banked aura-free base on every aura
// apply/remove (SpellAuraEffects.cpp:3650-3768) — previously Go tracked no
// creature aura health deltas at all. Creatures have no stamina/intellect
// arm and no owner session. Current health follows the per-spell halves
// (34 heal/drop, 133 pct-keep); a pure max drop still clamps current
// health to the new max (SetMaxHealth -> SetHealth, Unit.cpp:9609-9610).
// The 35/132 folds are misc-gated per power
// (HandleAuraModIncreaseEnergy/EnergyPercent key UNIT_MOD_POWER_START+power
// off GetMiscValue(), :3686-3727), so every power slot refolds — a
// rage-gated aura moves slot 1, not slot 0. Callers must not hold auraMu
// or motionMu.
func (s *Server) recomputeCreatureHealthPowerOnAuraChange(key creatureAuraKey, motion *creatureMotion, halves auraHealthPowerHalves, apply bool) {
	if s == nil || motion == nil || key.GUID == 0 || motion.IsTotem {
		// Totem::UpdateMaxHealth/UpdateMaxPower are no-ops (Totem.h:55-56).
		return
	}
	// Folds read under auraMu only — never nested inside motionMu.
	healthFlat, healthBasePct, healthTotalPct := s.creatureHealthAuraMods(key)
	powerMods := [7]struct {
		flat     int32
		totalPct float64
	}{}
	for p := 0; p < 7; p++ {
		flat, totalPct := s.creaturePowerAuraMods(key, uint32(p))
		powerMods[p].flat, powerMods[p].totalPct = flat, totalPct
	}
	s.motionMu.Lock()
	m := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if m == nil || m != motion {
		s.motionMu.Unlock()
		return
	}
	if m.BaseMaxHealth == 0 {
		// Motions that predate the bank fields never had a fold applied,
		// so the stored max is the aura-free base.
		m.BaseMaxHealth = m.MaxHealth
	}
	curHealth := m.Health
	oldMaxHealth := m.MaxHealth
	var healthPct float64
	if oldMaxHealth > 0 && curHealth > 0 {
		healthPct = float64(curHealth) / float64(oldMaxHealth)
	}
	zeroHealth := curHealth == 0
	v := (float64(m.BaseMaxHealth)*healthBasePct + float64(healthFlat)) * healthTotalPct
	if v < 1 {
		v = 1
	}
	newMaxHealth := uint32(v)
	var newPowers, newMaxPowers [7]uint32
	for p := 0; p < 7; p++ {
		curPower, oldMaxPower := m.Powers[p], m.MaxPowers[p]
		if powerMods[p].flat == 0 && powerMods[p].totalPct == 1 && !m.PowerMaxRefolded[p] {
			// C++ UpdateMaxPower runs only for the slot a 35/132
			// aura touches; an untouched slot keeps its spawn
			// field instead of jumping to the create leg.
			newPowers[p], newMaxPowers[p] = curPower, oldMaxPower
			continue
		}
		m.PowerMaxRefolded[p] = true
		powerBase := m.BaseMaxPowers[p]
		if powerBase == 0 {
			// Creature::UpdateMaxPower (StatSystem.cpp:1030-1041):
			// BASE_VALUE (banked) + GetCreatePowerValue
			// (Unit.cpp:9679-9701) — rage/runic 1000, energy 100,
			// hunter-pet focus/happiness; mana's create value is
			// banked at spawn for every class.
			powerBase = getCreatePowerValue(uint32(p), m.PetType == petTypeHunter, 0)
		}
		pv := (float64(powerBase) + float64(powerMods[p].flat)) * powerMods[p].totalPct
		if pv < 0 {
			pv = 0
		}
		np := uint32(math.Round(pv))
		newMaxPowers[p] = np
		newPower := curPower
		if halves.powerPct[p] {
			// HandleAuraModIncreaseEnergyPercent (SpellAuraEffects.cpp:3698-3727):
			// current power shifts by the max-power change, on apply and
			// remove alike, clamped into [0, new max] like ModifyPower.
			if x := int64(curPower) + int64(np) - int64(oldMaxPower); x < 0 {
				newPower = 0
			} else if x > int64(np) {
				newPower = np
			} else {
				newPower = uint32(x)
			}
		} else if newPower > np {
			newPower = np
		}
		newPowers[p] = newPower
		m.Powers[p], m.MaxPowers[p] = newPower, np
	}
	newHealth := curHealth
	switch {
	case halves.hasHealthPct:
		newHealth = uint32(healthPct * float64(newMaxHealth))
		if !zeroHealth && newHealth < 1 {
			newHealth = 1
		}
	case halves.flatHealth != 0 && curHealth > 0:
		// HandleAuraModIncreaseHealth (SpellAuraEffects.cpp:3650-3665):
		// the flat mod lands first, then current health heals by the
		// amount on apply (capped at the new max) or drops by the amount
		// floored at 1 on remove; a negative amount inverts the halves.
		// ModifyHealth no-ops on a dead unit, so a dead creature keeps 0.
		if apply {
			if halves.flatHealth < 0 {
				if drop := uint32(-halves.flatHealth); drop >= newHealth {
					newHealth = 1
				} else {
					newHealth -= drop
				}
			} else if nh := newHealth + uint32(halves.flatHealth); nh > newMaxHealth {
				newHealth = newMaxHealth
			} else {
				newHealth = nh
			}
		} else if halves.flatHealth > 0 {
			if drop := uint32(halves.flatHealth); drop >= newHealth {
				newHealth = 1
			} else {
				newHealth -= drop
			}
		} else if nh := newHealth + uint32(-halves.flatHealth); nh > newMaxHealth {
			newHealth = newMaxHealth
		} else {
			newHealth = nh
		}
	}
	if newHealth > newMaxHealth {
		// SetMaxHealth clamps current health down (Unit.cpp:9609-9610);
		// a dead creature's 0 stays 0.
		newHealth = newMaxHealth
	}
	m.Health, m.MaxHealth = newHealth, newMaxHealth
	m.Mana, m.MaxMana = newPowers[0], newMaxPowers[0]
	mapID, instanceID, guid := m.Map, m.InstanceID, m.GUID
	s.motionMu.Unlock()
	fields := map[int]uint32{
		unitFieldHealth:    newHealth,
		unitFieldMaxHealth: newMaxHealth,
	}
	for p := 0; p < 7; p++ {
		fields[unitFieldPower1+p] = newPowers[p]
		fields[unitFieldMaxPower1+p] = newMaxPowers[p]
	}
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, fields)
}

// petFullArmor computes the live Guardian::UpdateArmor value
// (StatSystem.cpp:1316-1330) for a pet motion (callers must gate on
// motionIsPet; the IsPet-gated arms — aura-142 BASE_PCT, aura-83 TOTAL_VALUE,
// the 35% owner bonus — apply only to Pets, Unit.h:839) from the stored
// aura-free flat BASE_VALUE (motion.Armor): the BASE_PCT fold (aura-142)
// multiplies ONLY the flat base — C++ adds agility*2, the TOTAL_VALUE flats
// (aura-22/83) and the 35% owner bonus AFTER, then multiplies TOTAL_PCT
// (aura-101). The previous combat-time fold applied basePct over the whole
// stored value (which carried agility*2 and the owner bonus), wrongly scaling
// those legs. The agility leg is the C++-exact GetStat(STAT_AGILITY) via
// petGuardianStat (create-stat base plus the live aura-29 flat / aura-137 pct
// feeds); non-pet motions must not reach this function — they take
// creatureArmorFold (Creature::UpdateArmor) via liveCreatureArmor.
func (s *Server) petFullArmor(key creatureAuraKey, motion *creatureMotion) float64 {
	if s == nil || motion == nil {
		return 0
	}
	if motion.OwnerGUID == 0 {
		return float64(motion.Armor)
	}
	basePct, totalPct := s.petArmorPctBonus(key, motionIsPet(motion))
	// C++: flat(BASE_VALUE)*pct(BASE_PCT) + agility*2 + flat(TOTAL_VALUE) +
	// owner bonus, x pct(TOTAL_PCT) (StatSystem.cpp:1316-1330). The flat base
	// is the DB base (SetStatFlatModifier(BASE_VALUE), Pet.cpp:906) plus the
	// ungated aura-143 exclusive winner (SpellAuraEffects.cpp:3232-3252),
	// beside the IsPet-gated 142/83 arms.
	armor := (float64(motion.Armor) + s.exclusiveResistanceArmorBase(key)) * basePct
	// GetStat(STAT_AGILITY) reads the SetStat field: truncated, clamped
	// at 0 (StatSystem.cpp:1325, Object.cpp:764-770).
	agi := s.petGuardianStat(key, motion, statAgilityIndex)
	if agi < 0 {
		agi = 0
	}
	armor += float64(int32(agi)) * 2
	armor += s.petBaseArmorBonus(key, motionIsPet(motion)) + s.petOwnerArmorBonus(motion)
	armor *= totalPct
	if armor < 0 {
		armor = 0
	}
	return armor
}

// petResistanceBonus sums the live SPELL_AURA_MOD_RESISTANCE (22) amounts
// per school for a pet creature, mirroring the pet arm of
// AuraEffect::HandleAuraModResistance (SpellAuraEffects.cpp:3255-3271):
// pets (only) gain flat UNIT_MOD_RESISTANCE TOTAL_VALUE per school from
// effects whose misc bit covers that school (1<<x). Negative school totals
// stand (C++ TOTAL_VALUE goes negative under resistance debuffs; only the
// final field clamps) — the caller folds signed. This helper serves the
// pet path only; non-pet creatures fold 22 in petFoldedResistances' own
// leg, since the C++ handler itself is ungated.
func (s *Server) petResistanceBonus(key creatureAuraKey, isPet bool) [schoolCount]int32 {
	var bonus [schoolCount]int32
	if s == nil || key.GUID == 0 || !isPet || s.Data == nil {
		return bonus
	}
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != spellAuraModResistance {
				continue
			}
			if index < len(aura.Amounts) {
				for x := 0; x < schoolCount; x++ {
					if effect.MiscValue&(1<<x) != 0 {
						bonus[x] += aura.Amounts[index]
					}
				}
			}
		}
	}
	s.auraMu.Unlock()
	return bonus
}

// petFoldedResistances returns base with the live resistance fold applied
// for magic-resistance mitigation at damage time. The pet path mirrors
// Guardian::UpdateResistances (StatSystem.cpp:1301-1314): GetTotalAuraModValue
// per school — the ungated aura-143 exclusive winner and aura-22 flat sum
// into the flat leg, the gated aura-101 product multiplies, all for schools 1-6 —
// plus the IsPet-gated 40% of the owner's live resistance
// (hunter/warlock pets only; offline owners resolve to no bonus).
// School 0 (armor) keeps the old 22-only fold here — the armor composition
// lives in liveCreatureArmor/petFullArmor, not here.
// The non-pet path was gated on OwnerGUID != 0 — but the C++ handlers are
// ungated: HandleAuraModResistance (SpellAuraEffects.cpp:3255-3269), the
// aura-143 exclusive arm (SpellAuraEffects.cpp:3232-3252) and
// HandleModResistancePercent (SpellAuraEffects.cpp:3313-3331) all fold into
// UNIT_MOD_RESISTANCE for every unit, so regular creature victims get
// Creature::UpdateResistances (StatSystem.cpp:1007-1014): (DB base + 143
// winner + 22 flat) x gated 101 product per school. School 0 (armor) routes to
// UpdateArmor in C++ and is folded by liveCreatureArmor, so it stays out
// here; aura-83 is IsPet-gated (:3344) and stays out for non-pet creatures.
func (s *Server) petFoldedResistances(key creatureAuraKey, base [schoolCount]uint32) [schoolCount]uint32 {
	if s == nil || key.GUID == 0 {
		return base
	}
	tm := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if tm != nil && tm.IsTotem {
		// Totem::UpdateResistances is a no-op (Totem.h:54).
		return base
	}
	if tm == nil || motionIsPet(tm) {
		if tm == nil {
			return base
		}
		bonus := s.petResistanceBonus(key, true)
		out := base
		// The aura-143 exclusive winner is ungated and the aura-101
		// TOTAL_PCT is the gated multiplier (SpellAuraEffects.cpp:3232-3252,
		// :3313-3331), so the pet
		// schools fold them exactly like Creature::UpdateResistances:
		// (base + winner + flat) x totalPct (GetTotalAuraModValue,
		// Unit.cpp:9437-9448).
		var exclusive [schoolCount]int64
		var cands101 [schoolCount][]auraModifierCandidate
		s.auraMu.Lock()
		for _, aura := range s.activeCreatureAuras[key] {
			if aura == nil || aura.Stopped {
				continue
			}
			spell, found, err := s.Data.Spell(aura.SpellID)
			if err != nil || !found {
				continue
			}
			for index, effect := range spell.Effects {
				if aura.EffectMask&(1<<uint(index)) == 0 || index >= len(aura.Amounts) {
					continue
				}
				for x := 1; x < schoolCount; x++ {
					if effect.MiscValue&(1<<uint(x)) == 0 {
						continue
					}
					switch effect.Aura {
					case spellAuraModResistanceExclusive:
						if a := int64(aura.Amounts[index]); a > exclusive[x] {
							exclusive[x] = a
						}
					case spellAuraModResistancePct:
						cands101[x] = append(cands101[x], auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
					}
				}
			}
		}
		s.auraMu.Unlock()
		// Aura 101 TOTAL_PCT is SetStatPctModifier from the gated
		// GetTotalAuraMultiplierByMiscMask on both legs
		// (SpellAuraEffects.cpp:3313-3331), never the raw product.
		totalPct := [schoolCount]float64{1, 1, 1, 1, 1, 1, 1}
		for x := 1; x < schoolCount; x++ {
			for _, amount := range gatedCreatureAuraModifierAmounts(s, spellAuraModResistancePct, cands101[x]) {
				totalPct[x] *= 1 + float64(amount)/100
			}
		}
		// School 0 (armor) keeps the old 22-only fold — the armor composition
		// lives in liveCreatureArmor/petFullArmor, not here. Signed: a
		// negative bonus lowers the field, clamped at 0 like the schools.
		if v := int64(out[0]) + int64(bonus[0]); v > 0 {
			out[0] = uint32(v)
		} else {
			out[0] = 0
		}
		// Guardian::UpdateResistances (StatSystem.cpp:1301-1314): hunter and
		// warlock pets add 40% of the owner's live resistance on top of the
		// folded value; school <= NORMAL routes to UpdateArmor in C++.
		var ownerRes40 [schoolCount]float64
		if tm.PetType == petTypeHunter || tm.PetType == petTypeSummon {
			if sess := s.playerSessionForGUID(tm.OwnerGUID); sess != nil && sess.player != nil {
				for x := 1; x < schoolCount; x++ {
					// CalculatePct(ownerRes, 40) integer trunc
					// (StatSystem.cpp:1307-1308).
					ownerRes40[x] = float64(sess.player.Resistances[x] * 40 / 100)
				}
			}
		}
		for x := 1; x < schoolCount; x++ {
			v := (float64(base[x]) + float64(exclusive[x]) + float64(bonus[x])) * totalPct[x]
			v += ownerRes40[x]
			if v < 0 {
				v = 0
			}
			out[x] = uint32(v)
		}
		return out
	}
	var flat [schoolCount]int64
	var exclusive [schoolCount]int64
	var cands101 [schoolCount][]auraModifierCandidate
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 || index >= len(aura.Amounts) {
				continue
			}
			amount := aura.Amounts[index]
			for x := 1; x < schoolCount; x++ {
				if effect.MiscValue&(1<<uint(x)) == 0 {
					continue
				}
				switch effect.Aura {
				case spellAuraModResistance:
					flat[x] += int64(amount)
				case spellAuraModResistanceExclusive:
					if a := int64(amount); a > exclusive[x] {
						exclusive[x] = a
					}
				case spellAuraModResistancePct:
					cands101[x] = append(cands101[x], auraModifierCandidate{spellID: aura.SpellID, amount: amount})
				}
			}
		}
	}
	s.auraMu.Unlock()
	totalPct := [schoolCount]float64{1, 1, 1, 1, 1, 1, 1}
	for x := 1; x < schoolCount; x++ {
		for _, amount := range gatedCreatureAuraModifierAmounts(s, spellAuraModResistancePct, cands101[x]) {
			totalPct[x] *= 1 + float64(amount)/100
		}
	}
	out := base
	for x := 1; x < schoolCount; x++ {
		v := (float64(base[x]) + float64(exclusive[x]) + float64(flat[x])) * totalPct[x]
		if v < 0 {
			v = 0
		}
		out[x] = uint32(v)
	}
	return out
}

// petArmorPctBonus mirrors the pet arms of
// AuraEffect::HandleAuraModBaseResistancePCT (142,
// SpellAuraEffects.cpp:3278-3311) and AuraEffect::HandleModResistancePercent
// (101, SpellAuraEffects.cpp:3313-3331): pets (only) multiply UNIT_MOD_ARMOR
// BASE_PCT by the product of (1 + amount/100) over live 142 effects carrying
// the NORMAL school misc bit — the apply leg is ApplyStatPctModifier with
// no same-effect gate, so the product is raw (the remove leg's gated
// rebuild is stateful, a documented recompute delta) — and UNIT_MOD_ARMOR
// TOTAL_PCT by the gated product over live 101 effects carrying the NORMAL
// bit (UNIT_MOD_RESISTANCE_START+0 is UNIT_MOD_ARMOR). Returns (basePct,
// totalPct) as multipliers; the pet armor composition lives in
// petFullArmor, which applies basePct to the flat base only per
// Guardian::UpdateArmor (StatSystem.cpp:1316-1330). Like
// petBaseArmorBonus, non-pet creatures get nothing (C++ gates both on
// IsPet()).
func (s *Server) petArmorPctBonus(key creatureAuraKey, isPet bool) (float64, float64) {
	if s == nil || key.GUID == 0 || !isPet || s.Data == nil {
		return 1.0, 1.0
	}
	basePct, totalPct := 1.0, 1.0
	for _, amount := range creatureRawAuraAmountsByMiscMask(s, key, spellAuraModBaseResistancePct, spellSchoolMaskNormal) {
		basePct *= 1 + float64(amount)/100
	}
	for _, amount := range creatureAuraModifiersByMiscMask(s, key, spellAuraModResistancePct, spellSchoolMaskNormal) {
		totalPct *= 1 + float64(amount)/100
	}
	return basePct, totalPct
}

// exclusiveResistanceArmorBase mirrors the armor (misc NORMAL) leg of
// AuraEffect::HandleAuraModResistanceExclusive (SpellAuraEffects.cpp:3232-3252,
// aura 143): ungated — every creature target, pets included, adds the max
// positive exclusive amount into UNIT_MOD_ARMOR BASE_VALUE
// (UNIT_MOD_RESISTANCE_START+0 == UNIT_MOD_ARMOR, Unit.h:178). The C++
// apply/remove legs net to the max positive winner
// (GetMaxPositiveAuraModifierByMiscMask + the amount< GetAmount() guard), so
// the live fold takes max() directly.
func (s *Server) exclusiveResistanceArmorBase(key creatureAuraKey) float64 {
	if s == nil || s.Data == nil || key.GUID == 0 {
		return 0
	}
	var winner int64
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != spellAuraModResistanceExclusive ||
				aura.EffectMask&(1<<uint(index)) == 0 || effect.MiscValue&1 == 0 ||
				index >= len(aura.Amounts) {
				continue
			}
			if amt := int64(aura.Amounts[index]); amt > winner {
				winner = amt
			}
		}
	}
	s.auraMu.Unlock()
	if winner < 0 {
		return 0
	}
	return float64(winner)
}

// creatureArmorFold mirrors Creature::UpdateArmor (StatSystem.cpp:1018-1022)
// for non-pet creatures: GetTotalAuraModValue(UNIT_MOD_ARMOR) — the stored
// template armor (BASE_VALUE, Creature.cpp:1553) times BASE_PCT, plus the
// flat TOTAL_VALUE, times TOTAL_PCT. The only BASE_PCT feeder is the
// IsPet-gated 142 arm (SpellAuraEffects.cpp:3287), so it stays 1.0 here; the
// flat leg is the ungated aura-22 (SPELL_AURA_MOD_RESISTANCE, misc NORMAL)
// sum — the 22 handler has no IsPet gate (SpellAuraEffects.cpp:3255-3269),
// so Sunder Armor / Faerie Fire land on regular creatures too — plus the
// ungated aura-143 (SPELL_AURA_MOD_RESISTANCE_EXCLUSIVE, misc NORMAL) max
// positive winner into BASE_VALUE (SpellAuraEffects.cpp:3232-3252) — and the
// pct leg is the gated aura-101 (SPELL_AURA_MOD_RESISTANCE_PCT, misc NORMAL)
// multiplier (:3313-3331). Aura-83 (SPELL_AURA_MOD_BASE_RESISTANCE) is
// IsPet-gated (:3344) and stays out, like the 35% owner bonus. Negative
// totals clamp at 0, matching the pet fold's convention (C++ SetArmor takes
// the raw int32).
func (s *Server) creatureArmorFold(key creatureAuraKey, storedArmor float64) float64 {
	if s == nil || s.Data == nil || key.GUID == 0 {
		if storedArmor < 0 {
			storedArmor = 0
		}
		return storedArmor
	}
	var flat int64
	var cands101 []auraModifierCandidate
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 || effect.MiscValue&1 == 0 || index >= len(aura.Amounts) {
				continue
			}
			switch effect.Aura {
			case spellAuraModResistance:
				flat += int64(aura.Amounts[index])
			case spellAuraModResistancePct:
				cands101 = append(cands101, auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
			}
		}
	}
	s.auraMu.Unlock()
	totalPct := 1.0
	for _, amount := range gatedCreatureAuraModifierAmounts(s, spellAuraModResistancePct, cands101) {
		totalPct *= 1 + float64(amount)/100
	}
	// C++: (flat(BASE)*pct(BASE_PCT) + flat(TOTAL)) * pct(TOTAL_PCT); the
	// only BASE_PCT feeder (142) is IsPet-gated so it stays 1.0 here, and the
	// 143 winner joins the BASE_VALUE leg beside the stored template base.
	armor := (storedArmor + s.exclusiveResistanceArmorBase(key) + float64(flat)) * totalPct
	if armor < 0 {
		armor = 0
	}
	return armor
}

// liveCreatureArmor dispatches the C++-exact live armor fold by victim kind:
// Guardian::UpdateArmor (StatSystem.cpp:1316-1330) for pet motions
// (motionIsPet, the Unit::IsPet twin, Unit.h:839) via petFullArmor,
// Creature::UpdateArmor (StatSystem.cpp:1018-1022) for everything else via
// creatureArmorFold — charmed creatures carry an owner but are Creature
// objects, not Pets, so they must not receive the IsPet-gated 142/83/owner
// arms that the old OwnerGUID!=0 gate applied. (A non-pet Guardian such as a
// treant would add agility*2 over the Creature fold, but Go has no
// temp-summon/guardian motions — item-9 parked — so the Creature fold is the
// live-correct branch.) C++ recomputes both on every stat-modifier change
// (Unit::UpdateUnitMod, Unit.cpp:9307-9340); Go folds live at damage/display
// time per the established convention. The stored armor is the no-aura
// fallback base, so callers no longer need to gate on OwnerGUID themselves.
func (s *Server) liveCreatureArmor(key creatureAuraKey, motion *creatureMotion, storedArmor float64) float64 {
	if motion != nil && motion.IsTotem {
		// Totem::UpdateArmor is a no-op (Totem.h:54): template armor stands.
		if storedArmor < 0 {
			return 0
		}
		return storedArmor
	}
	if motionIsPet(motion) || motion.IsGuardian {
		return s.petFullArmor(key, motion)
	}
	return s.creatureArmorFold(key, storedArmor)
}

// spellHasCreatureAttackCastAura reports whether the spell carries an
// effect feeding UNIT_FIELD_BASEATTACKTIME/OFFHAND/RANGED
// (9/138/140/192/193/218/252) or
// UNIT_MOD_CAST_SPEED (65/216/193/252) — the gate for
// recomputeCreatureAttackCastFieldsOnAuraChange.
func spellHasCreatureAttackCastAura(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		switch eff.Aura {
		case spellAuraModAttackSpeed, spellAuraModMeleeHaste,
			spellAuraModRangedHaste, spellAuraHasteRanged,
			spellAuraModMeleeRangedHaste, spellAuraMeleeSlow,
			spellAuraModSpeedSlowAll, spellAuraCastingSpeedNotStack,
			spellAuraHasteSpells:
			return true
		}
	}
	return false
}

// recomputeCreatureAttackCastFieldsOnAuraChange is the field-broadcast
// twin of Unit::ApplyAttackTimePercentMod (Unit.cpp:10847-10864) and
// Unit::ApplyCastTimePercentMod (:10867-10877) for creatures/pets: C++
// scales UNIT_FIELD_BASEATTACKTIME+arm and UNIT_MOD_CAST_SPEED in place
// on every feeder apply/remove, so the advertised fields always carry the
// scaled values. Go's swing/cast folds already read the live auras; this
// pushes the same scaled values to observers. Aura 9 scales BASE_ATTACK
// only (SpellAuraEffects.cpp:3980), hence the separate offhand factor.
// Encoding delta: C++ stores the scaled attack time as float bits
// (SetFloatValue, Unit.cpp:10863); Go's attack-time fields are
// integer ms everywhere (create blocks included), so the broadcast
// truncates to integer ms like the pristine fields it replaces.
// The >=1000 instant-cast arm never touches UNIT_MOD_CAST_SPEED, and
// creatureCastingSpeedLiveAmounts already excludes it. Callers must not
// hold auraMu or motionMu.
func (s *Server) recomputeCreatureAttackCastFieldsOnAuraChange(key creatureAuraKey, spellID uint32) {
	if s == nil || s.Data == nil || key.GUID == 0 || spellID == 0 {
		return
	}
	spell, found, err := s.Data.Spell(spellID)
	if err != nil || !found || !spellHasCreatureAttackCastAura(spell) {
		return
	}
	motion := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if motion == nil {
		return
	}
	base := float64(motion.AttackTime)
	fields := map[int]uint32{
		unitFieldAttackTime:        uint32(base * s.creatureAttackTimeFactor(key)),
		unitFieldAttackTimeOffhand: uint32(base * s.creatureAttackTimeFactorArm(key, true)),
		unitFieldRangedAttackTime:  uint32(float64(motion.RangedAttackTime) * s.creatureRangedAttackTimeFactor(key)),
		unitModCastSpeed:           math.Float32bits(float32(s.creatureCastingSpeedCastFactor(key) * s.creatureCombatSlowCastFactor(key))),
	}
	s.broadcastCreatureValuesUpdateInInstance(key.Map, key.InstanceID, key.GUID, fields)
}

// recomputeCreatureArmorOnAuraChange is the SetArmor broadcast twin of the
// UpdateArmor arms C++ runs when a creature/pet armor aura applies or is
// removed (Creature::UpdateArmor StatSystem.cpp:1018-1022,
// Guardian::UpdateArmor :1317-1330, driven by the 22/83/101/142/143
// UNIT_MOD_ARMOR handlers): the damage-side folds already read the live
// value, but UNIT_FIELD_RESISTANCES (armor) went stale until the next
// stat/maxima rebroadcast — a direct armor aura (e.g. an Inner-Fire-type
// 22/101 pair or a Sunder Armor-type 22) never moved the advertised armor.
// The fold reads post-apply / post-remove state (C++ erases before the
// remove handlers, Unit.cpp:3548), pet and non-pet targets dispatch through
// liveCreatureArmor, and offline owners ride the stored snapshot (C++ has
// no offline-owner concept). Callers must not hold auraMu or motionMu.
func (s *Server) recomputeCreatureArmorOnAuraChange(key creatureAuraKey, spellID uint32) {
	if s == nil || s.Data == nil || key.GUID == 0 || spellID == 0 {
		return
	}
	// Every creature aura apply/remove/amount-change funnel already calls
	// this hook unconditionally (session, boss-AI and pet-cast applies;
	// both remove funnels; the amount-change recompute), each recompute
	// gating on its own aura types — the attack/cast field broadcast
	// rides the same hook instead of widening every funnel.
	s.recomputeCreatureAttackCastFieldsOnAuraChange(key, spellID)
	spell, found, err := s.Data.Spell(spellID)
	if err != nil || !found || !spellHasCreatureResistanceAura(spell) {
		return
	}
	motion := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if motion == nil {
		return
	}
	armor := uint32(s.liveCreatureArmor(key, motion, float64(motion.Armor)))
	fields := map[int]uint32{unitFieldResistances: armor}
	// The school arms of the same handlers rewrite
	// UNIT_FIELD_RESISTANCES+school (Creature::UpdateResistances /
	// Guardian::UpdateResistances, StatSystem.cpp:1007-1014, 1301-1314);
	// petFoldedResistances is that composition over the template base.
	resistances := s.petFoldedResistances(key, motion.Resistances)
	for x := 1; x < schoolCount; x++ {
		fields[unitFieldResistances+x] = resistances[x]
	}
	s.broadcastCreatureValuesUpdateInInstance(key.Map, key.InstanceID, key.GUID, fields)
}

// creatureAuraSpellHitSum mirrors the creature half of
// AuraEffect::HandleModSpellHitChance (SpellAuraEffects.cpp:3839): the summed
// creatureAuraTypeSum folds the live amounts of one aura type on the
// creature's active auras, per effect via the DBC spell (no misc gate),
// mirroring the creatureAuraSpellHitSum pattern. It serves the
// Unit::MeleeSpellMissChance victim arm (Unit.cpp:12425):
// SPELL_AURA_MOD_ATTACKER_MELEE_HIT_CHANCE (184) and
// SPELL_AURA_MOD_ATTACKER_RANGED_HIT_CHANCE (185) are summed on the victim.
// creatureInvisibilityAuraState mirrors the SelectVictim tail
// (Creature.cpp:1240-1249): the live SPELL_AURA_MOD_INVISIBILITY (18)
// auras on the creature, split into any-live vs permanent.
// Aura::IsPermanent (SpellAuras.h:152) is max duration -1, which Go
// stores as DurationMs == 0 (arena-strip precedent,
// battleground_arena.go:892).
func (s *Server) creatureInvisibilityAuraState(key creatureAuraKey) (anyInvis, permanentInvis bool) {
	if s == nil || key.GUID == 0 {
		return false, false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped || aura.AuraType != spellAuraModInvisibility {
			continue
		}
		anyInvis = true
		if aura.DurationMs == 0 {
			permanentInvis = true
		}
	}
	return anyInvis, permanentInvis
}

// creatureAuraTypeSum mirrors Unit::GetTotalAuraModifier (Unit.cpp:4917,
// via the gated predicate form :4831-4855) for creature victims: the sum of
// live amounts of one aura type, with the Same Effect Stack Rule applied —
// effects whose spell sits in an EXCLUSIVE_SAME_EFFECT group for the aura
// type contribute only the group's highest-|amount|, like the player-side
// total and the creatureAuraModifierSum twin. The raw sum read the grouped
// effects in full.
func (s *Server) creatureAuraTypeSum(key creatureAuraKey, auraType uint32) int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 0
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	// Slot-sorted apply order, matching the player-side loadedAuras order,
	// so same-effect tie-breaking is deterministic.
	sort.Slice(copies, func(i, j int) bool {
		if copies[i] == nil || copies[j] == nil {
			return copies[j] == nil
		}
		return copies[i].Slot < copies[j].Slot
	})
	cands := make([]auraModifierCandidate, 0)
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != auraType {
				continue
			}
			cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
		}
	}
	var sum int32
	for _, amount := range gatedCreatureAuraModifierAmounts(s, auraType, cands) {
		sum += amount
	}
	return sum
}

// creatureAuraTypeSumByMisc mirrors Unit::GetTotalAuraModifierByMiscValue
// (Unit.cpp:4977-4985) for creature victims: the sum of live amounts of one
// aura type whose effect MiscValue equals miscValue. It serves the
// SPELL_AURA_MOD_DEBUFF_RESISTANCE (178) arm of
// WorldObject::MagicSpellHitResult (Object.cpp:2585-2592), where the sum is
// gated on the spell's DispelType. The sum runs through the Same Effect
// Stack Rule like the predicate form it delegates to in C++.
func (s *Server) creatureAuraTypeSumByMisc(key creatureAuraKey, auraType uint32, miscValue int32) int32 {
	var sum int32
	for _, amount := range s.creatureAuraTypeAmountsByMisc(key, auraType, miscValue) {
		sum += amount
	}
	return sum
}

// creatureAuraTypeAmountsByMisc is the amounts-list form of
// creatureAuraTypeSumByMisc: Unit::GetTotalAuraMultiplierByMiscValue
// (Unit.cpp:4999-5007) folds the same gated per-effect amounts as a
// percent-multiplier product instead of a sum.
func (s *Server) creatureAuraTypeAmountsByMisc(key creatureAuraKey, auraType uint32, miscValue int32) []int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return nil
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	// Slot-sorted apply order, matching the player-side loadedAuras order,
	// so same-effect tie-breaking is deterministic.
	sort.Slice(copies, func(i, j int) bool {
		if copies[i] == nil || copies[j] == nil {
			return copies[j] == nil
		}
		return copies[i].Slot < copies[j].Slot
	})
	cands := make([]auraModifierCandidate, 0)
	for _, aura := range copies {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != auraType || effect.MiscValue != miscValue {
				continue
			}
			cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
		}
	}
	return gatedCreatureAuraModifierAmounts(s, auraType, cands)
}

// amounts of SPELL_AURA_MOD_SPELL_HIT_CHANCE (55) effects on the creature's
// live auras. C++ accumulates the amounts straight into m_modSpellHitChance
// (no misc/school gate), and WorldObject::MagicSpellHitResult
// (Object.cpp:2555) consumes that field for any unit caster, so creature
// casters fold it into the spell-hit roll in percent units.
func (s *Server) creatureAuraSpellHitSum(key creatureAuraKey) int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 0
	}
	var sum int32
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if effect.Aura != spellAuraModSpellHitChance {
				continue
			}
			if index < len(aura.Amounts) {
				sum += aura.Amounts[index]
			}
		}
	}
	s.auraMu.Unlock()
	return sum
}

// creatureHasAuraType reports whether the creature carries a live (unstopped)
// aura with an applied effect of the given type, mirroring Unit::HasAuraType
// (m_modAuras holds every applied effect, not just the first). The per-effect
// DBC scan is EffectMask-gated; the stored AuraType is the fallback when no
// DBC spell is available.
func (s *Server) creatureHasAuraType(key creatureAuraKey, auraType uint32) bool {
	if s == nil || key.GUID == 0 {
		return false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if effect.Aura == auraType {
						return true
					}
				}
				continue
			}
		}
		if aura.AuraType == auraType {
			return true
		}
	}
	// Presence-only (Lua-added) auras carry no record, so the live scan
	// above misses them — the player twin folds s.auras the same way
	// (movement.go). A presence entry matches when any DBC effect of the
	// spell carries the type; there is no EffectMask to gate on, the
	// same approximation the player presence leg makes.
	if s.Data != nil && s.creatureAuras != nil {
		for spellID := range s.creatureAuras[key] {
			if spell, found, err := s.Data.Spell(spellID); err == nil && found {
				for _, effect := range spell.Effects {
					if effect.Aura == auraType {
						return true
					}
				}
			}
		}
	}
	return false
}

// creatureHasAuraEffectIndex is the creature-side twin of
// session.hasAuraEffectIndex: Unit::HasAuraEffect (Unit.cpp:4630-4642)
// with the C++ caster filter defaulted to the empty wildcard — whether
// the creature carries the named aura with an effect at the given index.
// Presence-only (Lua-added) auras carry no EffectMask and read false,
// the same blind spot the Lua HasAuraEffect bridges have.
func (s *Server) creatureHasAuraEffectIndex(key creatureAuraKey, spellID uint32, effIndex int) bool {
	if s == nil || key.GUID == 0 || effIndex < 0 || effIndex > 2 {
		return false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	aura := s.activeCreatureAuras[key][spellID]
	if aura == nil || aura.Stopped || effIndex >= len(aura.Amounts) {
		return false
	}
	return aura.EffectMask&(1<<uint(effIndex)) != 0
}

// creatureHasAuraTypeWithCaster is Unit::HasAuraTypeWithCaster
// (Unit.cpp:4672-4677) for creatures: whether any live effect of the
// type was cast by the given caster. Strict equality, no empty-caster
// wildcard — C++ compares caster == eff->GetCasterGUID() directly, so
// caster 0 matches only an effect whose caster GUID is 0.
func (s *Server) creatureHasAuraTypeWithCaster(key creatureAuraKey, auraType uint32, casterGUID uint64) bool {
	if s == nil || key.GUID == 0 {
		return false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped || aura.CasterGUID != casterGUID {
			continue
		}
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if effect.Aura == auraType {
						return true
					}
				}
				continue
			}
		}
		if aura.AuraType == auraType {
			return true
		}
	}
	return false
}

// creatureHasAuraTypeWithMiscValue is Unit::HasAuraTypeWithMiscvalue
// (Unit.cpp:4680-4686) for creatures: whether any live effect of the
// type carries the given misc value. Presence, not a sum — C++ never
// reads the amount here, so a zero-amount effect still matches. The
// stored MiscValue fallback mirrors creatureHasAuraType's stored
// AuraType fallback when no DBC row exists.
func (s *Server) creatureHasAuraTypeWithMiscValue(key creatureAuraKey, auraType uint32, miscValue int32) bool {
	if s == nil || key.GUID == 0 {
		return false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if effect.Aura == auraType && effect.MiscValue == miscValue {
						return true
					}
				}
				continue
			}
		}
		if aura.AuraType == auraType && aura.MiscValue == miscValue {
			return true
		}
	}
	return false
}

// removeCreatureAurasWithMechanic is the creature-target twin of
// session removeAurasWithMechanic (Unit::RemoveAurasWithMechanic,
// Unit.cpp:4217-4232): every live creature aura whose
// GetAllEffectsMechanicMask intersects the mask comes off. Snapshot
// under auraMu, remove outside it — removeCreatureAura locks auraMu
// itself, like removeCreatureAurasByType.
func (s *Server) removeCreatureAurasWithMechanic(key creatureAuraKey, mechanicMask uint32) {
	s.removeCreatureAurasWithMechanicWithMode(key, mechanicMask, auraRemoveByDefault, 0)
}

// removeCreatureAurasWithMechanicWithMode is
// removeCreatureAurasWithMechanic with the full C++ signature
// (Unit.h:1268): removemode is passed through to each removal and
// except keeps one spell's aura. A 0 mode or except keeps the plain
// helper's behavior.
func (s *Server) removeCreatureAurasWithMechanicWithMode(key creatureAuraKey, mechanicMask uint32, mode auraRemoveMode, except uint32) {
	if s == nil || key.GUID == 0 {
		return
	}
	var ids []uint32
	s.auraMu.Lock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura != nil && !aura.Stopped && (except == 0 || aura.SpellID != except) && s.serverAuraSpellMechanicMask(aura)&mechanicMask != 0 {
			ids = append(ids, aura.SpellID)
		}
	}
	s.auraMu.Unlock()
	for _, id := range ids {
		s.removeCreatureAuraWithMode(key, id, mode)
	}
}

// attackTimeAuraModFactor converts one live attack-time aura amount into the
// Unit::ApplyAttackTimePercentMod swing-interval multiplier
// (Unit.cpp:10847-10864 via ApplyPercentModFloatVar, Unit.cpp:10842-10845):
// a positive amount speeds the swing (x 100/(100+amount)), a negative amount
// slows it (x (100+|amount|)/100). Each effect multiplies the running
// UNIT_FIELD_BASEATTACKTIME field and m_modAttackSpeedPct by the same
// factor, so GetAttackTime (field/m, Unit.cpp:8609-8613) always returns the
// pristine base — only the actual swing timer (GetAttackTime*m, reset at
// Unit.cpp:580) moves. The damage-field legs therefore stay on the
// pristine time; only the swing cadence folds here.
func attackTimeAuraModFactor(amount int32) float64 {
	if amount > 0 {
		return 100.0 / (100.0 + float64(amount))
	}
	if amount < 0 {
		return (100.0 - float64(amount)) / 100.0
	}
	return 1.0
}

// creatureAttackTimeFactor mirrors Unit::ApplyAttackTimePercentMod
// (Unit.cpp:10847-10864) for the BASE_ATTACK arm over live creature auras —
// the creature twin of the player-side getHastedMeleeSpeed aura legs
// (melee_stats.go). creatureAttackTimeFactorArm(offhand=true) is the
// OFF_ATTACK arm: every feeder below folds into both arms except
// SPELL_AURA_MOD_ATTACKSPEED (9), whose handler scales BASE_ATTACK only
// (SpellAuraEffects.cpp:3980), so the offhand arm excludes it:
//   - SPELL_AURA_MOD_ATTACKSPEED (9, HandleModAttackSpeed,
//     SpellAuraEffects.cpp:3973-3981): BASE_ATTACK only; every live effect
//     stacks multiplicatively, and also re-runs UpdateDamagePhysical — the
//     speed leg is a no-op there (GetAttackTime is pristine), the
//     61682/61683 damage leg is folded separately by
//     petWeaponDamageSpeedDebuffPct.
//   - SPELL_AURA_MOD_MELEE_RANGED_HASTE (192, HandleModMeleeRangedSpeedPct,
//     SpellAuraEffects.cpp:3938-3948): every live effect stacks.
//   - SPELL_AURA_MOD_MELEE_HASTE (138, HandleModMeleeSpeedPct,
//     SpellAuraEffects.cpp:3984-4004): the exclusive-same-effect gate keeps
//     one winner per shared group (statWinners, same as the player-side
//     meleeHaste138Factor).
//   - SPELL_AURA_MELEE_SLOW (193) / SPELL_AURA_MOD_SPEED_SLOW_ALL (252,
//     HandleModCombatSpeedPct, SpellAuraEffects.cpp:3950-3971): 252 effects
//     always stack; a 193 effect goes dormant when a same-type rival in a
//     shared exclusive group carries |amount| >= its own (ties lose,
//     C++ :3957 — same rival scan as combatSlowLiveAmounts).
//
// Ranged-only arms 140/218 fold in creatureRangedAttackTimeFactor; 141
// is player-only. The fold reads
// the live aura map, so apply/merge/remove need no recalc hook — the same
// convention as the other creature folds. Callers must not hold auraMu.
func (s *Server) creatureAttackTimeFactor(key creatureAuraKey) float64 {
	return s.creatureAttackTimeFactorArm(key, false)
}

func (s *Server) creatureAttackTimeFactorArm(key creatureAuraKey, offhand bool) float64 {
	arm := 0
	if offhand {
		arm = 1
	}
	return s.creatureAttackTimeFactorForArm(key, arm)
}

// creatureRangedAttackTimeFactor is the RANGED_ATTACK arm: feeders
// 140/218 (HandleAuraModRangedHaste, SpellAuraEffects.cpp:4003-4011,
// stacking), 192 and 193/252; 9/138 are melee-only and 141 is
// player-only (HandleRangedAmmoHaste, :4013-4024).
func (s *Server) creatureRangedAttackTimeFactor(key creatureAuraKey) float64 {
	return s.creatureAttackTimeFactorForArm(key, 2)
}

func (s *Server) creatureAttackTimeFactorForArm(key creatureAuraKey, arm int) float64 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 1.0
	}
	var stack []int32
	var cands138, cands193 []statCandidate
	s.auraMu.Lock()
	order := 0
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			order++
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			order++
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			amount := aura.Amounts[index]
			switch effect.Aura {
			case spellAuraModAttackSpeed:
				// HandleModAttackSpeed scales BASE_ATTACK only
				// (SpellAuraEffects.cpp:3980); the offhand and
				// ranged arms never see aura 9.
				if arm == 0 {
					stack = append(stack, amount)
				}
			case spellAuraModRangedHaste, spellAuraHasteRanged:
				// HandleAuraModRangedHaste scales RANGED_ATTACK
				// only (SpellAuraEffects.cpp:4003-4011).
				if arm == 2 {
					stack = append(stack, amount)
				}
			case spellAuraModMeleeRangedHaste:
				stack = append(stack, amount)
			case spellAuraModMeleeHaste:
				// HandleModMeleeSpeedPct scales BASE+OFF only
				// (SpellAuraEffects.cpp:3984-4001).
				if arm == 2 {
					continue
				}
				cands138 = append(cands138, statCandidate{
					order:       order,
					spellID:     aura.SpellID,
					effectIndex: index,
					amount:      amount,
					firstRank:   s.spellFirstRank(aura.SpellID),
					auraType:    effect.Aura,
				})
			case spellAuraMeleeSlow, spellAuraModSpeedSlowAll:
				cands193 = append(cands193, statCandidate{
					order:       order,
					spellID:     aura.SpellID,
					effectIndex: index,
					amount:      amount,
					firstRank:   s.spellFirstRank(aura.SpellID),
					auraType:    effect.Aura,
				})
			}
		}
		order++
	}
	s.auraMu.Unlock()
	factor := 1.0
	for _, a := range stack {
		factor *= attackTimeAuraModFactor(a)
	}
	for _, w := range statWinners(cands138, s.petAuraStackGroups()) {
		factor *= attackTimeAuraModFactor(w.amount)
	}
	cache := s.petAuraStackGroups()
	for _, c := range cands193 {
		rivalMax := int32(0)
		for _, r := range cands193 {
			// HandleModCombatSpeedPct (SpellAuraEffects.cpp:3956): only
			// 193 effects rival-gate; a 252 candidate is gated by
			// stronger same-group 193s, never the reverse.
			if r.auraType != spellAuraMeleeSlow {
				continue
			}
			if r.spellID == c.spellID && r.effectIndex == c.effectIndex && r.order == c.order {
				continue
			}
			if !sharesExclusiveSameEffectGroup(c.firstRank, r.firstRank, cache) {
				continue
			}
			if absAuraAmount(r.amount) > absAuraAmount(rivalMax) {
				rivalMax = r.amount
			}
		}
		if absAuraAmount(rivalMax) >= absAuraAmount(c.amount) {
			continue
		}
		factor *= attackTimeAuraModFactor(c.amount)
	}
	return factor
}
