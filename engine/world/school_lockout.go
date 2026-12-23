package world

import (
	"context"
	"math/bits"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// lockCreatureSchool is SpellHistory::LockSpellSchool for a creature hit by an interrupt (SpellHistory.cpp:517-572, SpellEffects.cpp:3536-3537).
func (s *Server) lockCreatureSchool(ctx context.Context, m *creatureMotion, interruptSpell wotlk.Spell, interruptedSpellID uint32) {
	if s == nil || m == nil || s.Data == nil {
		return
	}
	interrupted, found, err := s.Data.Spell(interruptedSpellID)
	if err != nil || !found {
		return
	}
	base, found, err := s.Data.SpellDurationBase(interruptSpell.DurationIndex)
	if err != nil || !found || base <= 0 {
		return
	}
	var effectMask uint8
	for i, eff := range interruptSpell.Effects {
		if eff.Effect == spellEffectInterruptCast {
			effectMask = 1 << uint(i)
			break
		}
	}
	key, dispel := creatureAuraKeyForMotion(m), int32(interruptSpell.DispelType)
	mechMask := spellMechanicMaskByEffectMask(interruptSpell, effectMask)
	var total int32
	for _, amount := range creatureAuraModifiersByMechanicMask(s, key, spellAuraMechanicDurationMod, mechMask) {
		total += amount
	}
	lockoutMs := applyModSpellDuration(uint32(base), interruptSpell, false, total,
		creatureMaxNegativeAuraModifierByMechanicMask(s, key, spellAuraMechanicDurationModNotStack, mechMask),
		s.creatureAuraTypeSumByMisc(key, spellAuraModDurationByDispel, dispel),
		creatureMaxNegativeAuraModifierByMiscValue(s, key, spellAuraModDurationByDispelNotStack, dispel))
	if lockoutMs == 0 {
		return
	}
	now := time.Now()
	end := now.Add(time.Duration(lockoutMs) * time.Millisecond)
	for mask := normalizeSchoolMask(interrupted.SchoolMask) & 0x7F; mask != 0; mask &= mask - 1 {
		atomic.StoreInt64(&m.SchoolLockouts[bits.TrailingZeros32(mask)], end.UnixMilli())
	}
	owner := s.charmerOrOwnerSession(m)
	if owner == nil {
		return
	}
	cooldowns := map[uint32]uint32{}
	for _, id := range s.creatureKnownSpells(ctx, m) {
		known, found, err := s.Data.Spell(id)
		if err != nil || !found || known.PreventionType != spellPreventionTypeSilence || known.SchoolMask&interrupted.SchoolMask == 0 || s.spellIsCooldownStartedOnEvent(known) {
			continue
		}
		s.motionMu.Lock()
		if m.SpellCooldowns == nil {
			m.SpellCooldowns = map[uint32]time.Time{}
		}
		if m.SpellCooldowns[id].Before(end) {
			m.SpellCooldowns[id] = end
			delete(m.SpellCooldownCategories, id)
			delete(m.SpellCooldownCategoryEnds, id)
			cooldowns[id] = lockoutMs
		}
		s.motionMu.Unlock()
	}
	if len(cooldowns) > 0 {
		_ = owner.write(uint16(protocol.OpcodeSMSG_SPELL_COOLDOWN), buildSpellCooldownMulti(m.GUID, cooldowns), true)
	}
}

// creatureSchoolLocked is SpellHistory::IsSchoolLocked behind the silence check of IsReady (SpellHistory.cpp:192-194, 574-583).
func creatureSchoolLocked(m *creatureMotion, spell wotlk.Spell) bool {
	if m == nil || spell.PreventionType != spellPreventionTypeSilence {
		return false
	}
	now := time.Now().UnixMilli()
	for mask := normalizeSchoolMask(spell.SchoolMask) & 0x7F; mask != 0; mask &= mask - 1 {
		if atomic.LoadInt64(&m.SchoolLockouts[bits.TrailingZeros32(mask)]) > now {
			return true
		}
	}
	return false
}

// creatureKnownSpells lists a pet's learned spells or a creature's template spells.
func (s *Server) creatureKnownSpells(ctx context.Context, m *creatureMotion) []uint32 {
	if m.PetID == 0 {
		return s.loadCreatureSpells(ctx, m.Entry)
	}
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return nil
	}
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT spell FROM pet_spell WHERE guid = ? ORDER BY spell", m.PetID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var spells []uint32
	for rows.Next() {
		var id uint32
		if rows.Scan(&id) == nil {
			spells = append(spells, id)
		}
	}
	return spells
}
