package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// creatureUnitFlagAuras lists the auras whose handlers hold a unit flag on any unit (SpellAuraEffects.cpp:2256-2417).
var creatureUnitFlagAuras = [...]uint32{spellAuraModSilence, spellAuraModPacify, spellAuraModPacifySilence, spellAuraModUnattackable, spellAuraModDisarm, spellAuraModDisarmOffhand, spellAuraModDisarmRanged}

// creatureAuraUnitFlags returns the UNIT_FIELD_FLAGS and UNIT_FIELD_FLAGS_2 bits an aura type holds.
func creatureAuraUnitFlags(auraType uint32) (flags, flags2 uint32) {
	switch auraType {
	case spellAuraModSilence:
		flags = unitFlagSilenced
	case spellAuraModPacify:
		flags = unitFlagPacified
	case spellAuraModPacifySilence:
		flags = unitFlagPacified | unitFlagSilenced
	case spellAuraModUnattackable:
		flags = unitFlagNonAttackable2
	case spellAuraModDisarm:
		flags = unitFlagDisarmed
	case spellAuraModDisarmOffhand:
		flags2 = unitFlag2DisarmOffhand
	case spellAuraModDisarmRanged:
		flags2 = unitFlag2DisarmRanged
	}
	return flags, flags2
}

// applyCreatureUnitFlagAura is the creature apply leg of the silence, pacify, unattackable and disarm handlers.
func (s *Server) applyCreatureUnitFlagAura(m *creatureMotion, auraType uint32) bool {
	flags, flags2 := creatureAuraUnitFlags(auraType)
	if flags|flags2 == 0 || s.Data == nil {
		return false
	}
	s.setCreatureUnitFlags(m, flags, flags2, true)
	if flags&unitFlagSilenced != 0 {
		s.interruptCreatureSilencePrevention(m)
	}
	if auraType == spellAuraModUnattackable {
		if mapEntry, found, err := s.Data.Map(m.Map); err == nil && found && mapEntry.IsDungeon() {
			s.creatureAttackStop(m.Map, m.InstanceID, m)
		} else {
			s.smartActionCombatStop(context.Background(), m, nil, nil, 0)
		}
		s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagImmuneOrLostSelection)
	}
	return true
}

// removeCreatureUnitFlagAuras is the remove leg: each bit clears once no remaining aura holds it.
func (s *Server) removeCreatureUnitFlagAuras(key creatureAuraKey, flags, flags2 uint32) {
	if s == nil || flags|flags2 == 0 {
		return
	}
	for _, auraType := range creatureUnitFlagAuras {
		if held, held2 := creatureAuraUnitFlags(auraType); (held&flags != 0 || held2&flags2 != 0) && s.creatureHasAuraType(key, auraType) {
			flags, flags2 = flags&^held, flags2&^held2
		}
	}
	if m := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID); m != nil {
		s.setCreatureUnitFlags(m, flags, flags2, false)
	}
}

// auraUnitFlags folds creatureAuraUnitFlags over the effects of an aura.
func (s *Server) auraUnitFlags(aura *activeAura) (flags, flags2 uint32) {
	for _, auraType := range creatureUnitFlagAuras {
		if s.auraHasEffectType(aura, auraType) {
			held, held2 := creatureAuraUnitFlags(auraType)
			flags, flags2 = flags|held, flags2|held2
		}
	}
	return flags, flags2
}

func (s *Server) setCreatureUnitFlags(m *creatureMotion, flags, flags2 uint32, apply bool) {
	s.motionMu.Lock()
	old, old2 := m.UnitFlags, m.UnitFlags2
	if apply {
		m.UnitFlags, m.UnitFlags2 = old|flags, old2|flags2
	} else {
		m.UnitFlags, m.UnitFlags2 = old&^flags, old2&^flags2
	}
	now, now2, mapID, instanceID, guid := m.UnitFlags, m.UnitFlags2, m.Map, m.InstanceID, m.GUID
	s.motionMu.Unlock()
	if now != old || now2 != old2 {
		s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldFlags: now, unitFieldFlags2: now2})
	}
}

// interruptCreatureSilencePrevention stops the current creature spells a silence prevents (SpellAuraEffects.cpp:2360-2366).
func (s *Server) interruptCreatureSilencePrevention(m *creatureMotion) {
	if s.Data == nil {
		return
	}
	prevented := func(spellID uint32) bool {
		spell, found, err := s.Data.Spell(spellID)
		return spellID != 0 && err == nil && found && spell.PreventionType == spellPreventionTypeSilence
	}
	var interrupted []interruptedCreatureCast
	if prevented(m.PendingInlineSpellID) || m.PendingInlineSpellID == 0 && prevented(m.PendingCastSpellID) {
		interrupted = s.interruptCreatureGenericCast(m)
	}
	if prevented(m.ChannelSpellID) {
		interrupted = append(interrupted, s.interruptCreatureChannelCast(m)...)
	}
	for _, arm := range interrupted {
		s.sendCreatureInterruptPackets(m, arm)
	}
}

// creatureDamageRange is the live weapon and attack power part of Creature::CalculateMinMaxDamage (StatSystem.cpp:1111-1172): attack power auras move it and a disarm drops the weapon.
func (s *Server) creatureDamageRange(ctx context.Context, m *creatureMotion, attType protocol.WeaponAttackType) (minDmg, maxDmg float64) {
	minDmg, maxDmg = float64(m.MinDamage), float64(m.MaxDamage)
	if s == nil || motionIsPet(m) {
		return minDmg, maxDmg
	}
	if attType != protocol.RangedAttack && m.IsGuardian && m.PetType == petTypeNone {
		owner := s.playerSessionForGUID(motionOwnerGUID(m))
		total, _, _, _ := s.petGuardianAttackPower(owner, m)
		bonus := total/14*float64(m.AttackTime)/1000 + petGuardianBonusDamage(owner, m)
		minDmg, maxDmg = minDmg+bonus, maxDmg+bonus
	} else if attType != protocol.RangedAttack && m.AttackPowerDamage != 0 {
		key := creatureAuraKeyForMotion(m)
		if delta := (max(0, float64(m.AttackPower)+float64(s.creatureAuraAttackPowerFlat(key)))*s.creatureAuraAttackPowerPct(key) - float64(m.AttackPower)) * float64(m.AttackPowerDamage); delta != 0 {
			minDmg, maxDmg = minDmg+delta, maxDmg+delta
		}
	}
	disarmed, dropped := m.UnitFlags&unitFlagDisarmed != 0, 1.0
	switch attType {
	case protocol.OffAttack:
		disarmed = m.UnitFlags2&unitFlag2DisarmOffhand != 0
	case protocol.RangedAttack:
		disarmed = m.UnitFlags2&unitFlag2DisarmRanged != 0
	default:
		if m.FlagsExtra&creatureFlagExtraNPCBot != 0 {
			dropped = 0.75
		}
	}
	if disarmed && s.creatureVirtualItems(ctx, m) != [3]uint32{} {
		minDmg, maxDmg = minDmg-float64(m.WeaponMinDamage)*dropped, maxDmg-float64(m.WeaponMaxDamage)*dropped
	}
	return max(0, minDmg), max(0, maxDmg)
}

// crowdControlAmount is the crowd control arm of AuraEffect::CalculateAmount (SpellAuraEffects.cpp:475-505): an aura that breaks on damage first absorbs a tenth of the target's maximum health, more with the caster's glyphs.
func (s *Server) crowdControlAmount(spell wotlk.Spell, eff wotlk.SpellEffect, casterGUID, targetGUID uint64, mapID, instanceID uint32, amount int32) int32 {
	if s == nil || spell.ProcTypeMask == 0 || !isBreakableCCAuraType(eff.Aura) {
		return amount
	}
	if target := s.findSessionByGUID(targetGUID); target != nil && target.player != nil {
		amount = int32(target.player.MaxHealth / 10)
	} else if m := s.findCreatureMotion(mapID, instanceID, targetGUID); m != nil {
		s.motionMu.Lock()
		amount = int32(m.MaxHealth / 10)
		s.motionMu.Unlock()
	} else {
		return amount
	}
	if caster := s.findSessionByGUID(casterGUID); caster != nil {
		for _, script := range caster.overrideClassScriptAuras(spell) {
			if script.misc == 7801 {
				amount += int32(float32(amount) * float32(script.amount) / 100)
				break
			}
		}
	}
	return amount
}

// creaturePowerType is Unit::GetPowerType for a creature, mana when it is not loaded.
func (s *Server) creaturePowerType(key creatureAuraKey) uint32 {
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if m := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID); m != nil {
		return m.PowerType
	}
	return 0
}
