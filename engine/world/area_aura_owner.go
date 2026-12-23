package world

import (
	"context"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

func (a *areaAuraState) hold(guid uint64) {
	a.holdersMu.Lock()
	a.holders[guid] = struct{}{}
	a.holdersMu.Unlock()
}

func (a *areaAuraState) drop(guid uint64) {
	a.holdersMu.Lock()
	delete(a.holders, guid)
	a.holdersMu.Unlock()
}

func (a *areaAuraState) holds(guid uint64) bool {
	a.holdersMu.Lock()
	defer a.holdersMu.Unlock()
	_, ok := a.holders[guid]
	return ok
}

func (a *areaAuraState) holderGUIDs() []uint64 {
	a.holdersMu.Lock()
	defer a.holdersMu.Unlock()
	guids := make([]uint64, 0, len(a.holders))
	for guid := range a.holders {
		guids = append(guids, guid)
	}
	return guids
}

// newAreaAuraState resolves the area effects of a caster-owned aura; nil when the spell has none.
func (s *Server) newAreaAuraState(spell wotlk.Spell, casterGUID uint64, mapID, instanceID, durationMs, level uint32) *areaAuraState {
	now := time.Now()
	state := &areaAuraState{key: areaAuraKey{casterGUID: casterGUID, spellID: spell.ID}, spell: spell, mapID: mapID, instanceID: instanceID, durationMs: durationMs, nextTargetMapPass: now.Add(dynobjTargetMapInterval), holders: make(map[uint64]struct{})}
	if durationMs > 0 {
		state.expiresAt = now.Add(time.Duration(durationMs) * time.Millisecond)
	}
	for i, eff := range spell.Effects {
		if selection, ok := areaAuraSelectionForEffect(eff.Effect); ok && eff.Aura != 0 {
			radius, _, _ := s.Data.SpellRadius(eff.RadiusIndex, level)
			state.effects = append(state.effects, areaAuraEffect{index: i, effect: eff, selection: selection, radius: max(radius, 0)})
		}
	}
	if len(state.effects) == 0 {
		return nil
	}
	return state
}

// endAreaAura strips every holder and forgets the aura, as Aura::_Remove does for all applications (SpellAuras.cpp:626-645).
func (s *Server) endAreaAura(state *areaAuraState) {
	for _, guid := range state.holderGUIDs() {
		s.expireAreaAuraHolder(state, guid)
	}
	s.objectsMu.Lock()
	if s.areaAuras[state.key] == state {
		delete(s.areaAuras, state.key)
	}
	s.objectsMu.Unlock()
}

// moveAreaAura follows an owner to another map: Unit::RemoveAreaAurasDueToLeaveWorld (Unit.cpp:4249-4266) keeps only the owner's own application.
func (s *Server) moveAreaAura(state *areaAuraState, mapID, instanceID uint32) {
	if state.mapID == mapID && state.instanceID == instanceID {
		return
	}
	for _, guid := range state.holderGUIDs() {
		if guid != state.key.casterGUID {
			s.expireAreaAuraHolder(state, guid)
			state.drop(guid)
		}
	}
	state.mapID, state.instanceID = mapID, instanceID
}

// withUnitAuras runs fn on a target's live auras under their lock.
func (s *Server) withUnitAuras(mapID, instanceID uint32, guid uint64, fn func(map[uint32]*activeAura)) {
	if target := s.findSessionByGUID(guid); target != nil {
		target.castMu.Lock()
		defer target.castMu.Unlock()
		fn(target.activeAuras)
		return
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	fn(s.activeCreatureAuras[creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid}])
}

// areaAuraOwned reports whether the owner still carries its own application.
func (s *Server) areaAuraOwned(state *areaAuraState) bool {
	owned := false
	s.withUnitAuras(state.mapID, state.instanceID, state.key.casterGUID, func(auras map[uint32]*activeAura) {
		aura := auras[state.key.spellID]
		owned = aura != nil && !aura.Stopped && aura.CasterGUID == state.key.casterGUID
	})
	return owned
}

// areaAuraOwnerKeeps reports whether the owner holds static effects of the aura next to its area effects.
func (s *Server) areaAuraOwnerKeeps(state *areaAuraState) bool {
	for _, eff := range state.spell.Effects {
		if eff.Aura != 0 && eff.Effect == spellEffectApplyAura {
			return s.areaAuraOwned(state)
		}
	}
	return false
}

// areaAuraNoStack lists the live auras the area aura cannot stack with, apart from the exclusive-highest group (Aura::CanStackWith, SpellAuras.cpp:1880-2007).
func (s *Server) areaAuraNoStack(state *areaAuraState, existing map[uint32]*activeAura) []rankPurgeTarget {
	conflicts := s.rankChainNoStackPurge(state.spell, state.key.casterGUID, 0, existing)
	conflicts = append(conflicts, s.spellGroupNoStackPurge(state.spell, state.key.casterGUID, existing)...)
	conflicts = append(conflicts, s.spellSpecificNoStackPurge(state.spell, state.key.casterGUID, existing)...)
	return append(conflicts, s.singleTargetNoStackPurge(state.spell, state.key.casterGUID, existing)...)
}

// claimAreaAuraOwner is Unit::_RemoveNoStackAurasDueToAura for a new area aura on its owner (Unit.cpp:3640-3668); false when a higher exclusive aura refuses it.
func (s *Server) claimAreaAuraOwner(state *areaAuraState, level uint32) bool {
	if isPassiveStackableWithRanks(state.spell) {
		return true
	}
	owner := state.key.casterGUID
	values := s.unitEffectValues(state.mapID, state.instanceID, owner, state.spell, level)
	allowed := true
	var purge []rankPurgeTarget
	s.withUnitAuras(state.mapID, state.instanceID, owner, func(existing map[uint32]*activeAura) {
		if aura := existing[state.key.spellID]; aura != nil && !aura.Stopped && aura.CasterGUID == owner {
			return
		}
		for i, eff := range state.spell.Effects {
			if eff.Aura != 0 {
				verdict := s.exclusiveHighestVerdict(state.spell, eff, values[i], owner, existing, false, nil)
				if verdict.suppressed {
					allowed = false
					return
				}
				purge = append(purge, verdict.purge...)
			}
		}
		purge = append(purge, s.areaAuraNoStack(state, existing)...)
	})
	if !allowed {
		return false
	}
	target := s.findSessionByGUID(owner)
	for _, old := range purge {
		s.objectsMu.Lock()
		owned := s.areaAuras[areaAuraKey{casterGUID: owner, spellID: old.spellID}]
		s.objectsMu.Unlock()
		if owned != nil {
			s.endAreaAura(owned)
		}
		if target != nil {
			target.removeAura(old.spellID)
		} else {
			s.removeCreatureAura(creatureAuraKey{Map: state.mapID, InstanceID: state.instanceID, GUID: owner}, old.spellID)
		}
	}
	return true
}

// areaAuraBlocked is the CanStackWith scan Aura::UpdateTargetMap runs on every target but the owner (SpellAuras.cpp:703-718).
func (s *Server) areaAuraBlocked(state *areaAuraState, level uint32, holderGUID uint64) bool {
	if holderGUID == state.key.casterGUID {
		return false
	}
	values := s.unitEffectValues(state.mapID, state.instanceID, state.key.casterGUID, state.spell, level)
	blocked := false
	s.withUnitAuras(state.mapID, state.instanceID, holderGUID, func(existing map[uint32]*activeAura) {
		if aura := existing[state.key.spellID]; aura != nil && !aura.Stopped && aura.CasterGUID != state.key.casterGUID {
			blocked = true
			return
		}
		if len(s.areaAuraNoStack(state, existing)) != 0 {
			blocked = true
			return
		}
		lower := make(map[uint32]struct{})
		for i, eff := range state.spell.Effects {
			if eff.Aura == 0 {
				continue
			}
			verdict := s.exclusiveHighestVerdict(state.spell, eff, values[i], holderGUID, existing, true, lower)
			if verdict.suppressed {
				return
			}
			for _, peer := range verdict.purge {
				lower[peer.spellID] = struct{}{}
			}
		}
		first := s.spellFirstRank(state.key.spellID)
		for id, aura := range existing {
			if _, gone := lower[id]; gone || id == state.key.spellID || aura == nil || aura.Stopped {
				continue
			}
			if s.spellGroupStackRule(first, s.spellFirstRank(id)) == spellGroupStackRuleExclusiveHighest {
				blocked = true
				return
			}
		}
	})
	return blocked
}

// spellIsAreaAura caches whether a spell owns an area aura effect.
func (s *Server) spellIsAreaAura(spellID uint32) bool {
	if known, ok := s.areaAuraSpells.Load(spellID); ok {
		return known.(bool)
	}
	spell, found, err := s.Data.Spell(spellID)
	area := err == nil && found && spellHasAreaAuraEffect(spell)
	s.areaAuraSpells.Store(spellID, area)
	return area
}

// adoptAreaAuras registers the area auras units already own without a cast behind them: auras loaded at login, passive talents and pet auras.
func (s *Server) adoptAreaAuras(ctx context.Context, now time.Time) {
	if s.Data == nil || now.Before(s.nextAreaAuraAdoption) {
		return
	}
	s.nextAreaAuraAdoption = now.Add(dynobjTargetMapInterval)
	type owned struct {
		spellID, mapID, instanceID, level, durationMs, remainingMs uint32
		guid                                                       uint64
	}
	var found []owned
	collect := func(unit owned, auras map[uint32]*activeAura) {
		for id, aura := range auras {
			if aura == nil || aura.Stopped || aura.CasterGUID != unit.guid || !s.spellIsAreaAura(id) {
				continue
			}
			aura.PersistentAreaAura = true
			entry := unit
			entry.spellID, entry.durationMs = id, aura.DurationMs
			if aura.DurationMs > 0 {
				entry.remainingMs = uint32(max(auraRemainingMs(aura), 1))
			}
			found = append(found, entry)
		}
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess != nil && sess.player != nil {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		sess.castMu.Lock()
		collect(owned{guid: sess.playerGUID, mapID: sess.player.Map, instanceID: sess.player.InstanceID, level: uint32(sess.player.Level)}, sess.activeAuras)
		sess.castMu.Unlock()
	}
	s.auraMu.Lock()
	for key, auras := range s.activeCreatureAuras {
		collect(owned{guid: key.GUID, mapID: key.Map, instanceID: key.InstanceID}, auras)
	}
	s.auraMu.Unlock()
	for _, unit := range found {
		s.objectsMu.Lock()
		known := s.areaAuras[areaAuraKey{casterGUID: unit.guid, spellID: unit.spellID}] != nil
		s.objectsMu.Unlock()
		if known {
			continue
		}
		if unit.level == 0 {
			m := s.findCreatureMotion(unit.mapID, unit.instanceID, unit.guid)
			if m == nil || m.Health == 0 {
				continue
			}
			unit.level = casterLevel(m)
		}
		spell, ok, err := s.Data.Spell(unit.spellID)
		if err != nil || !ok {
			continue
		}
		state := s.newAreaAuraState(spell, unit.guid, unit.mapID, unit.instanceID, unit.durationMs, unit.level)
		if state == nil {
			continue
		}
		if unit.remainingMs > 0 {
			state.durationMs, state.expiresAt = unit.remainingMs, now.Add(time.Duration(unit.remainingMs)*time.Millisecond)
		}
		state.nextTargetMapPass = now
		state.hold(unit.guid)
		state.ownerKeeps = s.areaAuraOwnerKeeps(state)
		s.objectsMu.Lock()
		if s.areaAuras == nil {
			s.areaAuras = make(map[areaAuraKey]*areaAuraState)
		}
		if s.areaAuras[state.key] == nil {
			s.areaAuras[state.key] = state
		}
		s.objectsMu.Unlock()
	}
}
