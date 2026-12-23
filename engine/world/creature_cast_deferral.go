package world

import (
	"context"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// cancelPendingCreatureCast drops a motion's pending cast-time cast: the
// token moves so an armed twin fire callback no longer matches, the
// tick-driven inline pending clears, and the twin pending spell ID
// clears. Callers are every site that ends a cast early (evade,
// breakable-CC interrupt, Lua CombatStop with includingCast, the
// EffectInterruptCast arm) and every site where a new non-triggered cast
// irrevocably starts (the twin deferral point, the twin GO send, the
// inline schedule point) — C++ Unit::CastSpell replaces the current
// generic spell, and a fizzled CheckCast never reaches those points, so
// a failed cast never cancels a live one.
func (s *Server) cancelPendingCreatureCast(m *creatureMotion) {
	if m == nil {
		return
	}
	m.PendingCastToken++
	m.PendingCastSpellID = 0
	m.PendingInlineSpellID = 0
	m.PendingInlineTargetGUID = 0
	m.PendingInlineFireAt = time.Time{}
	// Spell::finish (Spell.cpp:3886-3916) releases the spell focus when
	// a cast ends early — interrupt, evade, combat stop, or replacement
	// by a new cast. The delay tail runs in the motion tick; callers may
	// hold motionMu, so a pet's immediate re-acquire goes there as well.
	if now := time.Now(); s.releaseSpellFocusState(m, 0, true, now) {
		m.SpellFocusDelayUntil = now
	}
}

// scheduleDeferredTwinCast arms the fire timer for a twin cast-time cast
// (Spell::prepare, Spell.cpp:3174-3206: START at t0, _cast at
// t0+casttime). The callback re-looks-up the motion and drops the cast
// when the motion is gone or dead, or the token moved (a newer cast, an
// interrupt, an evade, or a combat stop). The fire call re-runs the whole
// twin body (C++ _cast re-runs CheckCast), with deferredFire suppressing
// the deferral decision, the START snapshot, and the cast-time
// CastingUntil stamp. The time.AfterFunc shape mirrors the aura-expiry
// and reflect-proc timers already in this package.
// A gameobject-base cast takes the rebuild leg instead of the
// re-lookup: the GO motion is synthetic and never stored
// (smartStateForGO builds a fresh one per fire), so findCreatureMotion
// can never resolve it and the fire would drop. A GO with no SmartAI
// rows rebuilds through syntheticGOMotion instead (the goober Use leg
// casts from row-less GOs). No token or health gate on that leg: C++
// GO casts are independent SpellEvents on the GO's own m_Events
// (GameObject::Update, GameObject.cpp:437; Spell::prepare,
// Spell.cpp:3072-3075), and prepare's in-progress check is
// ToUnit-gated, so a second GO cast never cancels the first; a
// despawned GO drops via the nil rebuild (its m_Events die with it
// in C++). Transports ride the same leg (smartStateForGO routes the
// 0x1FC0 GUID mark to smartStateForTransport).
func (s *Server) scheduleDeferredTwinCast(m *creatureMotion, spellID uint32, targetGUID uint64, basePointOverrides map[int]int32, explicitDest *[3]float32, castMs uint32, token uint64, radiusMod float32, maxTargets int32) {
	if s == nil || m == nil || castMs == 0 {
		return
	}
	mapID, instanceID, guid := m.Map, m.InstanceID, m.GUID
	isGameObject := m.BaseIsGameObject
	var bpCopy map[int]int32
	if basePointOverrides != nil {
		bpCopy = make(map[int]int32, len(basePointOverrides))
		for i, bp := range basePointOverrides {
			bpCopy[i] = bp
		}
	}
	var destCopy *[3]float32
	if explicitDest != nil {
		d := *explicitDest
		destCopy = &d
	}
	time.AfterFunc(time.Duration(castMs)*time.Millisecond, func() {
		motion := s.findCreatureMotion(mapID, instanceID, guid)
		if motion == nil {
			if !isGameObject {
				return
			}
			motion, _ = s.smartStateForGO(context.Background(), mapID, instanceID, guid)
			if motion == nil {
				// A GO with no SmartAI rows has no script state to
				// rebuild from, but the GO itself is still a live
				// caster — rebuild the bare synthetic motion (the
				// goober Use leg casts from row-less GOs).
				motion = s.syntheticGOMotion(mapID, instanceID, guid)
			}
			if motion == nil {
				return
			}
		} else {
			if motion.Health == 0 || motion.PendingCastToken != token {
				return
			}
			motion.PendingCastSpellID = 0
		}
		s.castCreatureSpellInternalWithBasePoints(context.Background(), motion, spellID, targetGUID, false, bpCopy, destCopy, true, radiusMod, maxTargets)
	})
}

// creatureSetTargetLocked is Creature::SetTarget (Creature.cpp:3221-3226):
// while a spell focus (or its re-acquire delay tail) is live the write
// diverts to the saved focus target and the visual UNIT_FIELD_TARGET is
// untouched — the re-acquire restores the diverted value; otherwise the
// visual field takes the guid. The caller holds motionMu and broadcasts
// unitFieldTarget only when this returns true (the visual write ran).
func creatureSetTargetLocked(m *creatureMotion, guid uint64) bool {
	if creatureMotionHasSpellFocus(m) {
		m.SpellFocusTargetGUID = guid
		return false
	}
	m.ScriptTargetGUID = guid
	m.ScriptTargetKnown = true
	return true
}

// creatureFocusTargetPos resolves a spell-focus facing target: C++ holds
// a WorldObject (SetSpellFocus target, ReacquireSpellFocusTarget's
// ObjectAccessor::GetWorldObject, Creature.cpp:3344), so a gameobject
// target faces too — creatureUnitTargetPos alone rejects GO guids.
func (s *Server) creatureFocusTargetPos(m *creatureMotion, targetGUID uint64) (float32, float32, bool) {
	if tx, ty, ok := s.creatureUnitTargetPos(m, targetGUID); ok {
		return tx, ty, true
	}
	if uint16(targetGUID>>48) == 0xF110 {
		if x, y, _, _, ok := s.gameObjectPositionInInstance(m.Map, m.InstanceID, targetGUID); ok {
			return x, y, true
		}
	}
	return 0, 0, false
}

// creatureSetSpellFocus is Creature::SetSpellFocus (Creature.cpp:3229-3280):
// a cast-time creature cast focuses its target — the pre-cast visual target
// and orientation are saved, the visual target is set to the cast target
// (or cleared when the spell forbids turning during the cast), the caster
// faces the target when turning is forbidden but a target exists, and
// DONT_TURN_DURING_CAST adds UNIT_STATE_FOCUSING. Guards mirror C++:
// an existing focus, a dead/feign-death/stunned caster, a focus-disabled
// spell (channeled without CHANNEL_TRACK_TARGET), a CONTROL_VEHICLE aura,
// and instant non-channeled casts with no target all focus nothing.
func (s *Server) creatureSetSpellFocus(m *creatureMotion, spellID uint32, spellInfo wotlk.Spell, targetGUID uint64, castMs uint32, now time.Time) {
	if s == nil || m == nil || spellID == 0 {
		return
	}
	if m.SpellFocusSpellID != 0 {
		return
	}
	if m.Health == 0 {
		return
	}
	if m.UnitFlags2&unitFlag2FeignDeath != 0 || s.creatureHasAuraType(creatureAuraKeyForMotion(m), spellAuraFeignDeath) {
		return
	}
	if m.UnitFlags&unitFlagStunned != 0 {
		return
	}
	if isChanneledSpell(spellInfo) && spellInfo.AttributesEx&spellAttr1ChannelTrackTarget == 0 {
		return
	}
	// spellInfo->HasAura(SPELL_AURA_CONTROL_VEHICLE) (Creature.cpp:3250):
	// the spell's own aura effect (SpellInfo.cpp:890-896), not an aura
	// the caster currently carries.
	for _, eff := range spellInfo.Effects {
		if spellEffectIsAuraEffect(eff) && eff.Aura == spellAuraControlVehicle {
			return
		}
	}
	if targetGUID == 0 && castMs == 0 && !isChanneledSpell(spellInfo) {
		return
	}
	if m.SpellFocusDelayUntil.IsZero() {
		m.SpellFocusTargetGUID = m.ScriptTargetGUID
		m.SpellFocusOrientation = m.Orientation
	} else {
		m.SpellFocusDelayUntil = time.Time{}
	}
	m.SpellFocusSpellID = spellID
	noTurnDuringCast := spellInfo.AttributesEx5&spellAttr5DontTurnDuringCast != 0
	turnDisabled := m.UnitFlags2&unitFlag2DisableTurn != 0
	var newTarget uint64
	if targetGUID != 0 && !noTurnDuringCast && !turnDisabled {
		newTarget = targetGUID
	}
	if m.ScriptTargetGUID != newTarget {
		m.ScriptTargetGUID = newTarget
		s.broadcastCreatureValuesUpdateInInstance(m.Map, m.InstanceID, m.GUID, map[int]uint32{unitFieldTarget: uint32(newTarget), unitFieldTarget + 1: uint32(newTarget >> 32)})
	}
	if !turnDisabled && noTurnDuringCast && targetGUID != 0 {
		// Creature::SetSpellFocus faces the target through
		// SetFacingToObject(target, false) (Creature.cpp:3278): the
		// gated in-place spline + packet, not SetInFront's raw slot
		// write.
		if tx, ty, ok := s.creatureFocusTargetPos(m, targetGUID); ok {
			s.creatureSetFacingToObject(m, tx, ty, false)
		}
	}
	if noTurnDuringCast {
		s.creatureUnitStateAdd(m, unitStateFocusing)
	}
}

// creatureHasSpellFocus is Creature::HasSpellFocus (Creature.cpp:3283-3300):
// dead creatures never focus; with a spell id it tests identity, without
// one it tests whether any focus (or pending re-acquire) is live.
func (s *Server) creatureHasSpellFocus(m *creatureMotion, spellID uint32) bool {
	if m == nil || m.Health == 0 {
		return false
	}
	if spellID != 0 {
		return spellID == m.SpellFocusSpellID
	}
	return creatureMotionHasSpellFocus(m)
}

// creatureMotionHasSpellFocus is the motion-field read behind
// creatureHasSpellFocus for the spellID==0 (any focus) case: dead
// creatures never focus; a live SpellFocusSpellID or a pending
// re-acquire delay counts (Creature.cpp:3283-3300). Shared with
// creatureMovementPreventedByCasting, which consults the focus leg
// directly (Creature.cpp:3368-3371).
func creatureMotionHasSpellFocus(m *creatureMotion) bool {
	return m != nil && m.Health != 0 && (m.SpellFocusSpellID != 0 || !m.SpellFocusDelayUntil.IsZero())
}

// creatureReleaseSpellFocus is Creature::ReleaseSpellFocus (Creature.cpp:3301-3329):
// clears UNIT_STATE_FOCUSING for DONT_TURN_DURING_CAST spells; player pets
// and npcbots re-acquire immediately, others arm the 1s (withDelay) or 1ms
// delay tail.
// A non-matching spell id releases nothing.
func (s *Server) creatureReleaseSpellFocus(m *creatureMotion, spellID uint32, withDelay bool, now time.Time) {
	if s.releaseSpellFocusState(m, spellID, withDelay, now) {
		m.SpellFocusDelayUntil = now
		s.creatureReacquireSpellFocusTarget(m)
	}
}

// releaseSpellFocusState is the field half of creatureReleaseSpellFocus and reports whether the target must be re-acquired at once.
func (s *Server) releaseSpellFocusState(m *creatureMotion, spellID uint32, withDelay bool, now time.Time) (reacquire bool) {
	if s == nil || m == nil || m.SpellFocusSpellID == 0 {
		return false
	}
	if spellID != 0 && spellID != m.SpellFocusSpellID {
		return false
	}
	if s.Data != nil {
		if spell, found, err := s.Data.Spell(m.SpellFocusSpellID); err == nil && found && spell.AttributesEx5&spellAttr5DontTurnDuringCast != 0 {
			m.ScriptUnitState &^= unitStateFocusing
		}
	}
	// IsPet, and the npcbot arm (IsNPCBot/IsNPCBotPet, Creature.cpp:3315-3322):
	// neither uses the delay system. npcbotCreatureFlagMask is the
	// flags_extra NPCBOT|NPCBOT_PET mask (Creature.cpp:3545-3558).
	if m.PetID != 0 || m.FlagsExtra&npcbotCreatureFlagMask != 0 {
		reacquire = m.UnitFlags2&unitFlag2DisableTurn == 0
	} else if withDelay {
		m.SpellFocusDelayUntil = now.Add(time.Second)
	} else {
		m.SpellFocusDelayUntil = now.Add(time.Millisecond)
	}
	m.SpellFocusSpellID = 0
	return reacquire
}

// creatureReacquireSpellFocusTarget is Creature::ReacquireSpellFocusTarget
// (Creature.cpp:3331-3350): restores the saved visual target and facing
// (the target when one was saved, else the saved orientation) and clears
// the delay. A no-op without a live focus.
func (s *Server) creatureReacquireSpellFocusTarget(m *creatureMotion) {
	if s == nil || m == nil || !s.creatureHasSpellFocus(m, 0) {
		return
	}
	target := m.SpellFocusTargetGUID
	if m.ScriptTargetGUID != target {
		m.ScriptTargetGUID = target
		s.broadcastCreatureValuesUpdateInInstance(m.Map, m.InstanceID, m.GUID, map[int]uint32{unitFieldTarget: uint32(target), unitFieldTarget + 1: uint32(target >> 32)})
	}
	if m.UnitFlags2&unitFlag2DisableTurn == 0 {
		if target != 0 {
			// ReacquireSpellFocusTarget faces through
			// SetFacingToObject(objTarget, false)
			// (Creature.cpp:3346), like SetSpellFocus.
			if tx, ty, ok := s.creatureFocusTargetPos(m, target); ok {
				s.creatureSetFacingToObject(m, tx, ty, false)
			}
		} else {
			s.creatureSetFacingTo(m, m.SpellFocusOrientation, false)
		}
	}
	m.SpellFocusDelayUntil = time.Time{}
}

// creatureDoNotReacquireSpellFocusTarget is Creature::DoNotReacquireSpellFocusTarget
// (Creature.cpp:3352-3356): cancels the delayed re-target outright.
func (s *Server) creatureDoNotReacquireSpellFocusTarget(m *creatureMotion) {
	if m == nil {
		return
	}
	m.SpellFocusDelayUntil = time.Time{}
	m.SpellFocusSpellID = 0
}
