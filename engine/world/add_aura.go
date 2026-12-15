package world

import "context"

// unitAddAuraToCreature mirrors Unit::AddAura(uint32, Unit*)
// (Unit.cpp:12262-12272) composed with the SpellInfo arm (:12274-12306)
// for a creature caster on a creature target: unknown spell returns
// false (GetSpellInfo null), the whole-spell IsImmunedToSpell gate runs
// before creation (the per-effect strip, dead gate and same-caster
// TryRefresh merge live inside serverApplyAuraToCreatureTarget), the
// duration is the DBC CalcMaxDuration at the caster's level, and a
// direct AddAura carries no cast, so the evade gate does not apply
// (allowEvading). Returns whether the apply funnel ran; a fully
// immune-stripped mask still creates nothing inside the funnel, like
// C++ returning nullptr there.
func (srv *Server) unitAddAuraToCreature(ctx context.Context, caster *creatureMotion, targetGUID uint64, spellID uint32) bool {
	if srv == nil || caster == nil || targetGUID == 0 || srv.Data == nil {
		return false
	}
	spell, found, err := srv.Data.Spell(spellID)
	if err != nil || !found {
		return false
	}
	target := srv.findCreatureMotion(caster.Map, caster.InstanceID, targetGUID)
	if target == nil {
		return false
	}
	if target.Health == 0 && spell.Attributes&spellAttr0Passive == 0 && spell.AttributesEx1&spellAttr2CanTargetDead == 0 {
		return false
	}
	stats := srv.creatureImmunityStats(ctx, target)
	if creatureImmuneToSpell(srv, creatureAuraKeyForMotion(target), spell, stats, srv.isTotemGUID(targetGUID), nil, true, target.Faction, func(uint32) bool { return srv.creatureFriendlyToTarget(caster, targetGUID) }) {
		return false
	}
	var durationMs uint32
	if spell.DurationIndex > 0 {
		if dur, ok, derr := srv.Data.SpellDuration(spell.DurationIndex, casterLevel(caster)); derr == nil && ok && dur > 0 {
			durationMs = uint32(dur)
		}
	}
	srv.serverApplyAuraToCreatureTarget(ctx, caster, spell, durationMs, targetGUID, nil, false, nil, 0, false, true)
	return true
}

// unitAddAuraSelf mirrors Unit::AddAura(spellId, this) for a player:
// unknown spell is a no-op, a dead player rejects non-passive,
// non-CAN_TARGET_DEAD spells (:12279), the duration is the DBC
// CalcMaxDuration at the player's level (-1 permanent), and a
// same-caster live aura merges through the TryRefresh arm
// (refreshCommandAura: stack+1 clamped, charges/timer refresh) instead
// of replacing at stack 1. The whole-spell/per-effect immunity strip
// runs inside applyAuraFromCaster.
func (s *session) unitAddAuraSelf(spellID uint32) bool {
	if s == nil || s.server == nil || s.server.Data == nil || s.player == nil {
		return false
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return false
	}
	if s.player.Health == 0 && spell.Attributes&spellAttr0Passive == 0 && spell.AttributesEx1&spellAttr2CanTargetDead == 0 {
		return false
	}
	var durationMs uint32
	if spell.DurationIndex > 0 {
		if dur, ok, derr := s.server.Data.SpellDuration(spell.DurationIndex, uint32(s.player.Level)); derr == nil && ok && dur > 0 {
			durationMs = uint32(dur)
		}
	}
	if s.refreshCommandAura(spellID, durationMs) {
		return true
	}
	s.applyAuraWithDuration(spellID, durationMs)
	return true
}

// unitSetAuraStackCreature mirrors Unit::SetAuraStack (Unit.cpp:12308-
// 12315) for a creature caster on a creature target: caster-exact
// GetAura first, AddAura when absent, and stack == 0 is a no-op that
// still creates the aura at 1 stack when missing. Aura::SetStackAmount
// (SpellAuras.cpp:1007) truncates to uint8, is unclamped, rescales
// amounts, and does not refresh duration.
func (srv *Server) unitSetAuraStackCreature(ctx context.Context, caster *creatureMotion, targetGUID uint64, spellID, stack uint32) {
	if srv == nil || caster == nil || targetGUID == 0 {
		return
	}
	target := srv.findCreatureMotion(caster.Map, caster.InstanceID, targetGUID)
	if target == nil {
		return
	}
	key := creatureAuraKeyForMotion(target)
	srv.auraMu.Lock()
	aura := srv.activeCreatureAuras[key][spellID]
	present := aura != nil && !aura.Stopped && aura.CasterGUID == caster.GUID
	srv.auraMu.Unlock()
	if !present {
		if !srv.unitAddAuraToCreature(ctx, caster, targetGUID, spellID) {
			return
		}
		srv.auraMu.Lock()
		aura = srv.activeCreatureAuras[key][spellID]
		srv.auraMu.Unlock()
		if aura == nil || aura.Stopped {
			return
		}
	}
	if stack == 0 {
		return
	}
	srv.auraMu.Lock()
	if aura.Stopped {
		srv.auraMu.Unlock()
		return
	}
	oldCount := uint32(auraWireStackCount(aura))
	aura.StackCount = uint8(stack)
	rescaleAuraAmountsByStack(aura, oldCount, uint32(uint8(stack)))
	srv.auraMu.Unlock()
}

// unitSetAuraStackSelf mirrors Unit::SetAuraStack (Unit.cpp:12308-12315)
// with the player as caster and target: caster-exact GetAura first (a
// foreign-caster aura does not count), AddAura when absent, stack == 0
// leaves the aura untouched (creating it at 1 stack when missing), and
// SetStackAmount rescales + client-updates with no duration refresh
// and no clamp (uint8 truncation only).
func (s *session) unitSetAuraStackSelf(spellID, stack uint32) {
	if s == nil || s.player == nil {
		return
	}
	s.castMu.Lock()
	aura := s.activeAuras[spellID]
	present := aura != nil && !aura.Stopped && aura.CasterGUID == s.playerGUID
	s.castMu.Unlock()
	if !present {
		if !s.unitAddAuraSelf(spellID) {
			return
		}
		s.castMu.Lock()
		aura = s.activeAuras[spellID]
		s.castMu.Unlock()
		if aura == nil || aura.Stopped {
			return
		}
	}
	if stack == 0 {
		return
	}
	s.castMu.Lock()
	if aura.Stopped {
		s.castMu.Unlock()
		return
	}
	oldCount := uint32(auraWireStackCount(aura))
	aura.StackCount = uint8(stack)
	rescaleAuraAmountsByStack(aura, oldCount, uint32(uint8(stack)))
	slot, positive, maxDur, dur := aura.Slot, aura.Positive, aura.DurationMs, aura.RemainingMs
	statsDirty := s.auraTouchesStats(aura)
	resistDirty := s.auraTouchesResistance(aura)
	s.castMu.Unlock()
	if statsDirty || resistDirty {
		_ = s.calculatePlayerStats(context.Background(), s.player)
	}
	s.sendAuraUpdateWithStack(slot, spellID, false, positive, maxDur, dur, uint8(stack))
}
