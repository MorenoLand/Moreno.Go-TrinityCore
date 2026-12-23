package world

import (
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// SpellAuraInterruptFlags bitmask values from TrinityCore SharedDefines.h:925-955
const (
	auraInterruptFlagHitBySpell            uint32 = 0x00000001 // removed by any damage (direct or periodic)
	auraInterruptFlagTakeDamage            uint32 = 0x00000002 // removed by damage taken
	auraInterruptFlagCast                  uint32 = 0x00000004 // removed by casting
	auraInterruptFlagMove                  uint32 = 0x00000008 // removed by moving
	auraInterruptFlagTurning               uint32 = 0x00000010 // removed by turning
	auraInterruptFlagJump                  uint32 = 0x00000020 // removed by jumping
	auraInterruptFlagNotMounted            uint32 = 0x00000040 // removed by dismounting
	auraInterruptFlagNotAboveWater         uint32 = 0x00000080 // removed by entering water (AURA_INTERRUPT_FLAG_NOT_ABOVEWATER, SpellDefines.h:54)
	auraInterruptFlagNotUnderwater         uint32 = 0x00000100 // removed by leaving water (AURA_INTERRUPT_FLAG_NOT_UNDERWATER, SpellDefines.h:55)
	auraInterruptFlagNotSeated             uint32 = 0x00040000 // removed by standing up (AURA_INTERRUPT_FLAG_NOT_SEATED, SpellDefines.h:65)
	auraInterruptFlagTalk                  uint32 = 0x00000400 // removed by talking to an npc (AURA_INTERRUPT_FLAG_TALK, SpellDefines.h:57)
	auraInterruptFlagChangeMap             uint32 = 0x00080000 // removed by changing map (AURA_INTERRUPT_FLAG_CHANGE_MAP, SpellDefines.h:66)
	auraInterruptFlagEnterPvPCombat        uint32 = 0x00800000 // removed by entering pvp combat (AURA_INTERRUPT_FLAG_ENTER_PVP_COMBAT, SpellDefines.h:70)
	auraInterruptFlagDirectDamage          uint32 = 0x01000000 // removed only by direct damage (AURA_INTERRUPT_FLAG_DIRECT_DAMAGE, SpellDefines.h:71)
	auraInterruptFlagLanding               uint32 = 0x02000000 // removed on landing
	auraInterruptFlagSpellAttack           uint32 = 0x00002000 // AURA_INTERRUPT_FLAG_SPELL_ATTACK (SpellDefines.h:60)
	auraInterruptFlagMeleeAttack           uint32 = 0x00001000 // AURA_INTERRUPT_FLAG_MELEE_ATTACK (SpellDefines.h:59): removed by attacking
	auraInterruptFlagImmuneOrLostSelection uint32 = 0x00100000 // AURA_INTERRUPT_FLAG_IMMUNE_OR_LOST_SELECTION (SpellDefines.h:67)
	auraInterruptFlagMount                 uint32 = 0x00020000 // removed by mounting (AURA_INTERRUPT_FLAG_MOUNT, SpellDefines.h:64)
	auraInterruptFlagLeaveCombat           uint32 = 0x80000000 // removed by leaving combat (AURA_INTERRUPT_FLAG_LEAVE_COMBAT, SpellDefines.h:73)
)

// Spell attribute from TrinityCore src/server/shared/SharedDefines.h:574.
const (
	spellAttr4DamageDoesntBreakAuras uint32 = 0x00004000 // SPELL_ATTR4_DAMAGE_DOESNT_BREAK_AURAS: the spell's damage does not strip TAKE_DAMAGE-interrupt auras
)

// tickDamageBreaksAuras mirrors the Unit::DealDamage gate (Unit.cpp:743):
// a damaging spell skips the TAKE_DAMAGE aura strip only when the spell
// carries SPELL_ATTR4_DAMAGE_DOESNT_BREAK_AURAS. Spells with no DBC row
// take the strip — the no-data regime carries no attribute data, so the
// gate only ever suppresses the strip once Spell.dbc is loaded.
func tickDamageBreaksAuras(srv *Server, spellID uint32) bool {
	if srv == nil || srv.Data == nil {
		return true
	}
	if sp, found, err := srv.Data.Spell(spellID); err == nil && found {
		return sp.AttributesEx4&spellAttr4DamageDoesntBreakAuras == 0
	}
	return true
}

// isExceptedSpellID mirrors the `except` parameter of
// Unit::RemoveAurasWithInterruptFlags: the aura of the spell that caused the
// removal is kept.
func isExceptedSpellID(spellID uint32, except []uint32) bool {
	for _, id := range except {
		if id != 0 && id == spellID {
			return true
		}
	}
	return false
}

// getSpellAuraInterruptFlags returns the aura interrupt bitmask from Spell.dbc with
// hardcoded fallbacks for primary crowd-control and utility spells if DBC is unavailable.
func getSpellAuraInterruptFlags(spellID uint32, dbcFlags uint32) uint32 {
	if dbcFlags != 0 {
		return dbcFlags
	}
	switch spellID {
	case 1776: // Gouge (Rogue)
		return auraInterruptFlagTakeDamage | auraInterruptFlagDirectDamage
	case 6770, 2070, 11297: // Sap (Rogue)
		return auraInterruptFlagTakeDamage | auraInterruptFlagDirectDamage
	case 2094: // Blind (Rogue)
		return auraInterruptFlagTakeDamage | auraInterruptFlagDirectDamage
	case 118, 12824, 12825, 12826, 28271, 28272, 61305, 61721, 61780: // Polymorph (Mage)
		return auraInterruptFlagTakeDamage | auraInterruptFlagDirectDamage
	case 1499, 14308, 14309, 3355: // Freezing Trap (Hunter)
		return auraInterruptFlagTakeDamage | auraInterruptFlagDirectDamage
	case 20066: // Repentance (Paladin)
		return auraInterruptFlagTakeDamage | auraInterruptFlagDirectDamage
	case 2637, 18657, 18658: // Hibernate (Druid)
		return auraInterruptFlagTakeDamage | auraInterruptFlagDirectDamage
	case 9484, 9485, 10955: // Shackle Undead (Priest)
		return auraInterruptFlagTakeDamage | auraInterruptFlagDirectDamage
	case 1784: // Stealth (Rogue)
		return auraInterruptFlagTakeDamage
	case 5215: // Prowl (Druid)
		return auraInterruptFlagTakeDamage
	case 58984: // Shadowmeld (Night Elf)
		return auraInterruptFlagTakeDamage | auraInterruptFlagMove
	case 430, 431, 432, 1133, 1135, 1137: // Food / Drink
		return auraInterruptFlagMove | auraInterruptFlagTakeDamage | auraInterruptFlagCast
	default:
		return 0
	}
}

// isBreakableCCAuraType mirrors the AuraEffect::HandleProc switch
// (SpellAuraEffects.cpp:1017-1024): the CC aura types whose own amount
// drains on damage procs via HandleBreakableCCAuraProc.
func isBreakableCCAuraType(auraType uint32) bool {
	switch auraType {
	case 5, 7, 12, 26, 56: // MOD_CONFUSE, MOD_FEAR, MOD_STUN, MOD_ROOT, TRANSFORM
		return true
	}
	return false
}

// drainBreakableCCAura mirrors AuraEffect::HandleBreakableCCAuraProc
// (SpellAuraEffects.cpp:5644-5653): per damage hit, a breakable-CC aura's
// own effect amount drops by the damage dealt; at zero or below the aura
// breaks. drained=false with remove=false means the spell carries no
// breakable-CC effect or lacks the taken proc flag — C++ runs no drain
// there (the aura breaks only via interrupt flags, handled by the caller).
// Multi-effect CC auras drain each CC effect and break when the first
// drained effect hits zero (single-effect auras: exact).
func drainBreakableCCAura(aura *activeAura, spell wotlk.Spell, wantProcFlag uint32, dmg uint32) (drained, remove bool) {
	if aura == nil || spell.ProcTypeMask&wantProcFlag == 0 {
		return false, false
	}
	first := -1
	for idx := range spell.Effects {
		eff := &spell.Effects[idx]
		if eff.Effect == 0 || !isBreakableCCAuraType(eff.Aura) || idx >= len(aura.Amounts) {
			continue
		}
		if first < 0 {
			first = idx
		}
		if left := aura.Amounts[idx] - int32(dmg); left <= 0 {
			return false, true
		} else {
			aura.Amounts[idx] = left
		}
	}
	if first >= 0 && hitTriggerAuraUsingCharges(aura) {
		if aura.RemainingCharges > 0 {
			aura.RemainingCharges--
		}
		if aura.RemainingCharges == 0 {
			return false, true
		}
	}
	if first < 0 {
		return false, false
	}
	// Keep the primary amount in sync with the first drained effect.
	aura.Amount = uint32(aura.Amounts[first])
	return true, false
}

// procDamageAuras removes CC and break-on-damage auras (e.g. Gouge, Sap, Blind, Polymorph, Stealth)
// when the player takes damage, and drains breakable-CC aura amounts per
// AuraEffect::HandleBreakableCCAuraProc.
// Mirrors RemoveAurasWithInterruptFlags (Unit.cpp:744/897) plus the proc drain.
func (s *session) procDamageAuras(isDirectDamage bool, damage ...uint32) {
	flags := auraInterruptFlagTakeDamage | auraInterruptFlagHitBySpell
	if isDirectDamage {
		flags |= auraInterruptFlagDirectDamage
	}
	s.removeAurasWithInterruptFlags(flags)

	dmg := uint32(0)
	if len(damage) > 0 {
		dmg = damage[0]
	}
	if dmg == 0 {
		return
	}

	// The taken proc flags follow the damage kind: a melee swing raises
	// TAKEN_MELEE_AUTO_ATTACK (Unit.cpp:1195), otherwise
	// PROC_FLAG_TAKEN_PERIODIC, both with TAKEN_DAMAGE. C++ has no max-HP threshold model for
	// CC breaks — the 15%/10% accumulation this replaces was a Go
	// invention (the cited Unit::ProcDamageAndSpellFor does not exist in
	// this TrinityCore fork).
	wantProcFlag := procFlagTakenPeriodic | procFlagTakenDamage
	if isDirectDamage {
		wantProcFlag = procFlagTakenMeleeAutoAttack | procFlagTakenDamage
	}
	s.drainBreakableCCAurasOnTakenDamage(wantProcFlag, dmg)
}

// procSpellDirectDamageAuras mirrors the two Unit::DealDamage strip arms for
// spell-caused direct damage (Unit.cpp:743-748 + 897-898): the TAKE_DAMAGE
// strip — skipped when the damaging spell carries
// SPELL_ATTR4_DAMAGE_DOESNT_BREAK_AURAS — and the DIRECT_DAMAGE strip, both
// excepting the damaging spell's own aura; then the breakable-CC drain with
// the taken-damage proc flag. HITBYSPELL rides along excepting the hitting
// spell: C++ strips it only at hit time (Spell.cpp:2743-2744, before
// HandleEffects), never in DealDamage, so a damage-time re-strip must not
// kill the aura the hitting spell itself just applied — the player path
// pre-strips ahead of the effect loops and the pet/creature funnels keep
// this as late coverage for other spells' auras.
func (s *session) procSpellDirectDamageAuras(spellID uint32, damage ...uint32) {
	if tickDamageBreaksAuras(s.server, spellID) {
		s.removeAurasWithInterruptFlags(auraInterruptFlagTakeDamage, spellID)
	}
	s.removeAurasWithInterruptFlags(auraInterruptFlagDirectDamage, spellID)
	s.removeAurasWithInterruptFlags(auraInterruptFlagHitBySpell, spellID)

	dmg := uint32(0)
	if len(damage) > 0 {
		dmg = damage[0]
	}
	if dmg == 0 {
		return
	}
	s.drainBreakableCCAurasOnTakenDamage(s.server.takenDamageProcFlags(spellID), dmg)
}

// procCreatureDirectDamageAuras mirrors the Unit::DealDamage strip arms for
// direct damage on a creature victim (Unit.cpp:743-748 + 897-898): the
// TAKE_DAMAGE strip (attr4-gated, excepting the damaging spell) and the
// DIRECT_DAMAGE strip (excepting the damaging spell), then the breakable-CC
// drain with the taken-damage proc flag. spellID 0 is the melee arm
// (spellProto null in C++): both strips run with no exception. The
// HITBYSPELL strip rides along for spell hits only:
// Spell::PreprocessSpellHit (Spell.cpp:2743-2744) strips it at hit time on
// every non-miss spell hit — melee never passes through that arm — and the
// pet funnel never models the hit arm, so this is its only coverage
// for other spells' auras — excepting the hitting spell, since C++ never
// re-strips HITBYSPELL in DealDamage and a spell's own just-applied aura
// must survive its own damage leg.
func (s *Server) procCreatureDirectDamageAuras(key creatureAuraKey, spellID uint32, damage uint32, maxHealth uint32) {
	if s != nil {
		s.motionMu.Lock()
		m := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
		s.motionMu.Unlock()
		if m != nil {
			if tickDamageBreaksAuras(s, spellID) {
				s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagTakeDamage, spellID)
			}
			s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagDirectDamage, spellID)
			if spellID != 0 {
				s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagHitBySpell, spellID)
			}
		}
	}
	s.procCreatureDamageAuras(key, s.takenDamageProcFlags(spellID), damage, maxHealth)
}

// procCreatureLethalDamageAuras mirrors the Unit::DealDamage strip arms that
// run on a lethal pet-spell hit (Unit.cpp:738-748 fire before the
// health<=damage check at :882): the TAKE_DAMAGE strip (attr4-gated,
// excepting the damaging spell) and the HITBYSPELL strip for spell hits
// (Spell.cpp:2743-2744, excepting the hitting spell like the direct arm —
// C++ strips it only at hit time, before effects) — then the breakable-CC drain. The DIRECT_DAMAGE
// strip (Unit.cpp:897) sits inside the non-lethal else and never fires on a
// lethal hit; Kill's death cleanup owns those auras instead.
func (s *Server) procCreatureLethalDamageAuras(key creatureAuraKey, spellID uint32, damage uint32, maxHealth uint32) {
	if s != nil {
		s.motionMu.Lock()
		m := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
		s.motionMu.Unlock()
		if m != nil {
			if tickDamageBreaksAuras(s, spellID) {
				s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagTakeDamage, spellID)
			}
			if spellID != 0 {
				s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagHitBySpell, spellID)
			}
		}
	}
	s.procCreatureDamageAuras(key, s.takenDamageProcFlags(spellID), damage, maxHealth)
}

// stripRecursiveTakeDamageAuras mirrors the first Unit::DealDamage strip arm
// (Unit.cpp:738-750) for recursive direct-damage strikes that never pass
// through a spell hit (damage shields, split-damage redirection): the
// TAKE_DAMAGE strip — skipped when the striking spell carries
// SPELL_ATTR4_DAMAGE_DOESNT_BREAK_AURAS, excepting the striking spell's own
// aura. No HITBYSPELL strip: C++ never strips it on this path (no spell hit
// happens; Spell.cpp:2747 fires only in DoSpellHitOnUnit).
func (s *session) stripRecursiveTakeDamageAuras(spellID uint32) {
	if tickDamageBreaksAuras(s.server, spellID) {
		s.removeAurasWithInterruptFlags(auraInterruptFlagTakeDamage, spellID)
	}
}

// stripRecursiveDirectDamageAuras mirrors the second Unit::DealDamage strip
// arm (Unit.cpp:897-898) plus the taken proc drain for recursive
// direct-damage strikes: the DIRECT_DAMAGE strip excepting the striking
// spell's own aura, then the breakable-CC drain with the taken-damage proc
// flag (AuraEffect::HandleProc, SpellAuraEffects.cpp:1017-1025).
func (s *session) stripRecursiveDirectDamageAuras(spellID uint32, damage uint32) {
	s.removeAurasWithInterruptFlags(auraInterruptFlagDirectDamage, spellID)
	if damage > 0 {
		s.drainBreakableCCAurasOnTakenDamage(procFlagTakenSpellMagicDmgClassNeg, damage)
	}
}

// stripCreatureRecursiveTakeDamageAuras is the creature-victim twin of
// stripRecursiveTakeDamageAuras (Unit.cpp:738-750).
func (s *Server) stripCreatureRecursiveTakeDamageAuras(m *creatureMotion, spellID uint32) {
	if s == nil || m == nil {
		return
	}
	if tickDamageBreaksAuras(s, spellID) {
		s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagTakeDamage, spellID)
	}
}

// stripCreatureRecursiveDirectDamageAuras is the creature-victim twin of
// stripRecursiveDirectDamageAuras (Unit.cpp:897-898 + the taken proc drain).
func (s *Server) stripCreatureRecursiveDirectDamageAuras(key creatureAuraKey, spellID uint32, damage uint32, maxHealth uint32) {
	if s != nil {
		s.motionMu.Lock()
		m := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
		s.motionMu.Unlock()
		if m != nil {
			s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagDirectDamage, spellID)
		}
	}
	s.procCreatureDamageAuras(key, procFlagTakenSpellMagicDmgClassNeg, damage, maxHealth)
}

// takenDamageProcFlags is the victim's proc mask for a direct hit: the spell's defense class, or a melee swing for spell 0, plus TAKEN_DAMAGE (Spell.cpp:1999-2057, 2545).
func (s *Server) takenDamageProcFlags(spellID uint32) uint32 {
	if s != nil && s.Data != nil && spellID != 0 {
		if spell, found, err := s.Data.Spell(spellID); err == nil && found {
			return spellDamageTakenProcTypeMask(spell) | procFlagTakenDamage
		}
	}
	return procFlagTakenMeleeAutoAttack | procFlagTakenDamage
}

// drainBreakableCCAurasOnTakenDamage runs the breakable-CC amount drain on
// the session's active auras per AuraEffect::HandleBreakableCCAuraProc
// (SpellAuraEffects.cpp:5644-5653): per damage hit, a breakable-CC aura's
// own effect amount drops by the damage dealt, and the aura breaks at zero.
func (s *session) drainBreakableCCAurasOnTakenDamage(wantProcFlag uint32, dmg uint32) {
	var toRemove []uint32
	s.castMu.Lock()
	if s.activeAuras != nil && s.server != nil && s.server.Data != nil {
		for spellID, aura := range s.activeAuras {
			if aura == nil || aura.Stopped {
				continue
			}
			sp, found, err := s.server.Data.Spell(spellID)
			if err != nil || !found {
				continue
			}
			if _, remove := drainBreakableCCAura(aura, sp, wantProcFlag, dmg); remove {
				toRemove = append(toRemove, spellID)
			}
		}
	}
	s.castMu.Unlock()

	for _, spellID := range toRemove {
		s.removeAura(spellID)
	}
}

// procPeriodicTickDamageAuras mirrors the Unit::DealDamage victim arm
// (Unit.cpp:738-750) for a periodic (DoT) tick: the strip covers
// AURA_INTERRUPT_FLAG_TAKE_DAMAGE only — HITBYSPELL was already stripped at
// spell-hit time (Spell.cpp:2743-2744) — excludes the ticking spell's own
// aura, and is skipped entirely when the tick spell carries
// SPELL_ATTR4_DAMAGE_DOESNT_BREAK_AURAS (Unit.cpp:743). The strip runs even
// on zero-damage ticks (it precedes the !damage early-return in C++); the
// breakable-CC drain follows with the taken-periodic proc flag.
func (s *session) procPeriodicTickDamageAuras(spellID uint32, damage uint32) {
	if tickDamageBreaksAuras(s.server, spellID) {
		s.removeAurasWithInterruptFlags(auraInterruptFlagTakeDamage, spellID)
	}
	if damage == 0 {
		return
	}
	s.drainBreakableCCAurasOnTakenDamage(procFlagTakenPeriodic|procFlagTakenDamage, damage)
}

// procCreatureDamageAuras drains breakable-CC aura amounts on creatures per
// AuraEffect::HandleBreakableCCAuraProc (SpellAuraEffects.cpp:5644-5653),
// mirroring the player path above.
func (s *Server) procCreatureDamageAuras(key creatureAuraKey, wantProcFlag uint32, damage uint32, maxHealth uint32) {
	if s == nil || key.GUID == 0 || damage == 0 {
		return
	}

	var toRemove []uint32
	s.auraMu.Lock()
	if s.activeCreatureAuras != nil && s.Data != nil {
		if auras, ok := s.activeCreatureAuras[key]; ok && auras != nil {
			for spellID, aura := range auras {
				if aura == nil || aura.Stopped {
					continue
				}
				sp, found, err := s.Data.Spell(spellID)
				if err != nil || !found {
					continue
				}
				if _, remove := drainBreakableCCAura(aura, sp, wantProcFlag, damage); remove {
					toRemove = append(toRemove, spellID)
				}
			}
		}
	}
	s.auraMu.Unlock()

	for _, spellID := range toRemove {
		s.removeCreatureAura(key, spellID)
	}
}

// procCastAuras removes auras broken by casting an active spell (e.g. Food, Drink, Stealth).
func (s *session) procCastAuras() {
	s.removeAurasWithInterruptFlags(auraInterruptFlagCast)
}

// removeCreatureAurasWithInterruptFlags mirrors Unit::RemoveAurasWithInterruptFlags
// for creature motions: drops the motion's activeCreatureAuras whose spell
// interrupt flags intersect the mask. exceptSpellID mirrors the C++ `except`
// parameter — the aura of the spell that caused the removal is kept.
// Serves the Spell::prepare stealth-break
// arm (Spell.cpp:3180-3191, AURA_INTERRUPT_FLAG_CAST and
// AURA_INTERRUPT_FLAG_SPELL_ATTACK) on the creature and pet cast paths.
// Collects under auraMu, then removes outside it — removeCreatureAura locks
// auraMu itself.
func (s *Server) removeCreatureAurasWithInterruptFlags(m *creatureMotion, flags uint32, exceptSpellID ...uint32) {
	if s == nil || m == nil || flags == 0 {
		return
	}
	key := creatureAuraKeyForMotion(m)
	var toRemove []uint32
	s.auraMu.Lock()
	if s.activeCreatureAuras != nil {
		if auras, ok := s.activeCreatureAuras[key]; ok {
			for spellID, aura := range auras {
				if aura == nil {
					continue
				}
				if isExceptedSpellID(spellID, exceptSpellID) {
					continue
				}
				if getSpellAuraInterruptFlags(spellID, aura.AuraInterruptFlags)&flags != 0 {
					toRemove = append(toRemove, spellID)
				}
			}
		}
	}
	s.auraMu.Unlock()
	for _, spellID := range toRemove {
		s.removeCreatureAura(key, spellID)
	}
	// Unit::RemoveAurasWithInterruptFlags (Unit.cpp:4165-4170): the
	// channeled-spell leg runs after the aura loop for every flag, not
	// just damage — a live channel whose ChannelInterruptFlags carry
	// the flag breaks via InterruptNonMeleeSpells(false), unless it
	// is the excepted spell.
	for _, arm := range s.breakCreatureChannelOnInterruptFlags(m, flags, exceptSpellID...) {
		s.sendCreatureInterruptPackets(m, arm)
	}
}

// stripHitBySpellAurasForCreatureCaster mirrors the AURA_INTERRUPT_FLAG_HITBYSPELL
// arm of Spell::PreprocessSpellHit (Spell.cpp:2743-2744) for a creature caster:
// on a valid-attack-target hit the victim loses its HITBYSPELL-flagged auras,
// whether or not the spell deals damage. The self gate mirrors the m_caster !=
// unit outer gate (Spell.cpp:2737); the friendly gate is the IsValidAttackTarget
// core twin (creatureFriendlyToTarget, same approximation the player path's
// isFriendlyLaunchTarget uses). GO targets resolve to neither a session nor a
// motion and no-op. Pre-effect callers pass no exception: C++ strips
// pre-existing auras of every spell at hit time, including the hitting
// spell's own. Damage-time callers pass the hitting spell, so a
// just-applied own aura survives its own damage leg (the damage-arm rule).
func (s *Server) stripHitBySpellAurasForCreatureCaster(caster *creatureMotion, targetGUID uint64, exceptSpellID ...uint32) {
	if s == nil || caster == nil || targetGUID == 0 || targetGUID == caster.GUID {
		return
	}
	if s.creatureFriendlyToTarget(caster, targetGUID) {
		return
	}
	if vs := s.findSessionByGUID(targetGUID); vs != nil && vs.player != nil {
		vs.removeAurasWithInterruptFlags(auraInterruptFlagHitBySpell, exceptSpellID...)
		return
	}
	if tm := s.findCreatureMotion(caster.Map, caster.InstanceID, targetGUID); tm != nil {
		s.removeCreatureAurasWithInterruptFlags(tm, auraInterruptFlagHitBySpell, exceptSpellID...)
	}
}

// breakCreatureChannelOnInterruptFlags is the flag-parameterized
// channeled-spell leg of Unit::RemoveAurasWithInterruptFlags
// (Unit.cpp:4165-4170): a live channel breaks when the given mask
// intersects the channel spell's ChannelInterruptFlags, via
// InterruptNonMeleeSpells(false) — which is why the cast gate
// (CastingUntil) and the channel stamp clear together with the
// pending cast, exactly like the evade/CC/CombatStop clears. The
// excepted spell never breaks its own channel (the C++ `except`
// parameter; 0 means no exception). A missing DBC row leaves the
// gate unevaluable and the channel stands, like the interrupt.go arm.
// Takes no locks itself; callers hold motionMu or follow the DOT
// funnel's lookup-then-operate pattern.
func (s *Server) breakCreatureChannelOnInterruptFlags(m *creatureMotion, flags uint32, exceptSpellID ...uint32) []interruptedCreatureCast {
	if s == nil || m == nil || flags == 0 || !s.creatureChannelLive(m) {
		return nil
	}
	if isExceptedSpellID(m.ChannelSpellID, exceptSpellID) {
		return nil
	}
	if s.Data == nil {
		return nil
	}
	sp, found, err := s.Data.Spell(m.ChannelSpellID)
	if err != nil || !found {
		return nil
	}
	if sp.ChannelInterrupt&flags == 0 {
		return nil
	}
	// RemoveAurasWithInterruptFlags ends in InterruptNonMeleeSpells ->
	// Spell::cancel, so the broken channel (and any co-live deferral
	// arm) broadcasts its cancel packets, not a silent clear: the
	// caller sends them once motionMu is free.
	interrupted := s.interruptCreatureNonMeleeCasts(m)
	if len(interrupted) == 0 {
		m.CastingUntil = time.Time{}
		s.cancelPendingCreatureCast(m)
	}
	return interrupted
}

// breakCreatureChannelOnDamage mirrors the channeled-spell leg of
// Unit::RemoveAurasWithInterruptFlags (Unit.cpp:4165-4170) for the
// damage flags: a live channel breaks when the damage mask intersects
// the channel spell's ChannelInterruptFlags, via
// InterruptNonMeleeSpells(false) — which is why the cast gate
// (CastingUntil) and the channel stamp clear together with the
// pending cast, exactly like the evade/CC/CombatStop clears. The
// TAKE_DAMAGE leg (Unit.cpp:743-747) runs on any damage unless the
// damaging spell carries SPELL_ATTR4_DAMAGE_DOESNT_BREAK_AURAS; the
// DIRECT_DAMAGE leg (Unit.cpp:897-898) runs only on direct damage. The
// damaging spell itself never breaks its own channel (the C++ `except`
// parameter; melee damage carries except 0). A cast-time, non-channeled
// creature cast is NOT broken here: C++ breaks preparing spells on damage
// only through the player-gated ABORT_ON_DMG/Delayed arms (Unit.cpp:749-761,
// 936-953), so a creature's cast-time window survives damage. A missing
// DBC row leaves the gate unevaluable and the channel stands, like the
// interrupt.go arm. Takes no locks itself; callers hold motionMu or follow
// the DOT funnel's lookup-then-operate pattern.
func (s *Server) breakCreatureChannelOnDamage(m *creatureMotion, damagingSpellID uint32, isDirect bool) []interruptedCreatureCast {
	if s == nil || m == nil || !s.creatureChannelLive(m) {
		return nil
	}
	flags := auraInterruptFlagTakeDamage
	if isDirect {
		flags |= auraInterruptFlagDirectDamage
	}
	if damagingSpellID != 0 && !tickDamageBreaksAuras(s, damagingSpellID) {
		flags &^= auraInterruptFlagTakeDamage
	}
	if flags == 0 {
		return nil
	}
	return s.breakCreatureChannelOnInterruptFlags(m, flags, damagingSpellID)
}
