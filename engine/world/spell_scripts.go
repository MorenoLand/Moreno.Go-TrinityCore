package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type scriptRowKey struct {
	typ scriptsType
	id  uint32
}

const targetFlagGameObjectMask = targetFlagGameObject | targetFlagGameObjectItem

func scriptUnitTarget(guid uint64) *scriptObject {
	if high := uint16(guid >> 48); guid == 0 || high == highGuidGameObject || high == highGuidCorpse || high == highGuidItem {
		return nil
	}
	return &scriptObject{guid: guid}
}

// startSpellScripts runs the spell_scripts rows of a dummy or script effect for one target (SpellEffects.cpp:812, 3754).
func (s *Server) startSpellScripts(ctx context.Context, caster *scriptObject, spellID uint32, effectIndex int, targetGUID uint64) {
	if s != nil && caster != nil {
		s.scriptsStart(ctx, caster.mapID, caster.instanceID, scriptsSpell, spellID|uint32(effectIndex)<<24, caster, scriptUnitTarget(targetGUID))
	}
}

// startCreatureSpellScripts runs startSpellScripts for every target a creature's effect landed on.
func (s *Server) startCreatureSpellScripts(ctx context.Context, m *creatureMotion, spellID uint32, effectIndex int, targets []uint64) {
	caster := scriptCreatureObject(m)
	for _, guid := range targets {
		s.startSpellScripts(ctx, caster, spellID, effectIndex, guid)
	}
}

// sendSpellEvent is EffectSendEvent (SpellEffects.cpp:1309-1351): once per object target, or once with the focus object when the effect targets no object.
func (s *Server) sendSpellEvent(ctx context.Context, caster *scriptObject, eff wotlk.SpellEffect, targets []uint64, focusGUID uint64) {
	if s == nil || caster == nil {
		return
	}
	if spellEffectProvidedTargetMask(eff)&(targetFlagUnitMask|targetFlagGameObjectMask) == 0 {
		targets = []uint64{focusGUID}
	}
	for _, guid := range targets {
		var target *scriptObject
		if guid != 0 {
			target = &scriptObject{guid: guid}
		}
		s.scriptsStart(ctx, caster.mapID, caster.instanceID, scriptsEvent, uint32(eff.MiscValue), caster, target)
	}
}

func (s *session) sendSpellEvent(ctx context.Context, spell wotlk.Spell, eff wotlk.SpellEffect, targets []uint64) {
	focusGUID, _, _, _, _ := s.spellFocusObject(ctx, spell)
	s.server.sendSpellEvent(ctx, scriptPlayerObject(s), eff, uniqueTargets(targets), focusGUID)
}

func uniqueTargets(targets []uint64) []uint64 {
	seen, out := make(map[uint64]bool, len(targets)), make([]uint64, 0, len(targets))
	for _, guid := range targets {
		if guid != 0 && !seen[guid] {
			seen[guid], out = true, append(out, guid)
		}
	}
	return out
}

// landedCreatureTargets drops evaded, immune and missed targets and turns a landed reflect into the caster.
func landedCreatureTargets(m *creatureMotion, targets []uint64, reflected map[uint64]uint8, evaded, immune map[uint64]bool, missed map[uint64]uint8) []uint64 {
	out := make([]uint64, 0, len(targets))
	for _, guid := range targets {
		if evaded[guid] || immune[guid] || missed[guid] != protocol.SpellMissNone {
			continue
		}
		if status, isReflected := reflected[guid]; isReflected {
			if status != protocol.SpellMissNone {
				continue
			}
			guid = m.GUID
		}
		out = append(out, guid)
	}
	return uniqueTargets(out)
}

// forceCreatureCast makes a creature target of a player's force-cast effect cast the triggered spell (SpellEffects.cpp:1048-1107).
func (s *session) forceCreatureCast(ctx context.Context, m *creatureMotion, spellID uint32, eff wotlk.SpellEffect, damage int32) {
	target, points := s.playerGUID, map[int]int32(nil)
	if eff.Effect == spellEffectForceCast && damage != 0 {
		switch spellID {
		case 52588, 48598:
			s.server.removeCreatureAura(creatureAuraKeyForMotion(m), uint32(damage))
		case 52463, 52349:
			target, points = m.GUID, map[int]int32{0: damage}
		}
	}
	if eff.TriggerSpell == 72298 {
		target = m.GUID
	}
	if eff.Effect == spellEffectForceCastWithValue {
		points = map[int]int32{0: damage, 1: damage, 2: damage}
	}
	s.server.castCreatureSpellInternalWithBasePoints(ctx, m, eff.TriggerSpell, target, true, points, nil, false, 0, 0)
}

func castDestination(has bool, x, y, z float32) *[3]float32 {
	if !has {
		return nil
	}
	return &[3]float32{x, y, z}
}

// grabCrate is the Grab Crate arm of Spell::EffectScriptEffect (SpellEffects.cpp:3728-3745): the crate boards the vehicle that carries the caster's seat.
func (s *Server) grabCrate(ctx context.Context, m *creatureMotion, targetGUID uint64, eff wotlk.SpellEffect) {
	seat := s.findCreatureMotion(m.Map, m.InstanceID, m.VehicleGUID)
	if seat == nil || seat.VehicleGUID == 0 {
		return
	}
	parent := s.findCreatureMotion(m.Map, m.InstanceID, seat.VehicleGUID)
	if parent == nil {
		return
	}
	s.castCreatureSpellInternal(ctx, m, 62496, parent.GUID, true)
	if crate := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); crate != nil {
		s.castCreatureSpellInternal(ctx, crate, uint32(eff.CalcValue()), parent.GUID, false)
	}
}
