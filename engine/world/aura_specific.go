package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// cryptFeverSpells maps the Ebon Plaguebringer and Crypt Fever talent ranks to the disease they add (SpellAuras.cpp:1540-1549).
var cryptFeverSpells = map[uint32]uint32{51161: 51735, 51160: 51734, 51099: 51726, 49632: 50510, 49631: 50509, 49032: 50508}

// firstAuraEffect reports whether effIndex is the spell's first aura effect, the one the per-aura arms run on.
func firstAuraEffect(spell wotlk.Spell, effIndex int) bool {
	for i, eff := range spell.Effects {
		if eff.Aura != 0 {
			return i == effIndex
		}
	}
	return false
}

// glyphAuraDuration is the Glyph of Fireball and Glyph of Frostbolt SetDuration(0) (SpellAuras.cpp:1429-1440): the aura ends on the next world tick.
func (s *session) glyphAuraDuration(spell wotlk.Spell, casterGUID uint64, durationMs uint32) uint32 {
	if s.server == nil || spell.SpellFamilyName != spellFamilyMage || durationMs == 0 {
		return durationMs
	}
	glyph := uint32(0)
	if spell.SpellFamilyFlags[0]&0x1 != 0 && spell.SpellFamilyFlags[2]&0x8 != 0 {
		glyph = 56368
	} else if spell.SpellFamilyFlags[0]&0x20 != 0 && spell.SpellVisual[0] == 13 {
		glyph = 56370
	}
	if glyph == 0 {
		return durationMs
	}
	if caster := s.server.findSessionByGUID(casterGUID); caster != nil && caster.hasAura(glyph) {
		return 100
	}
	return durationMs
}

// auraRecord copies the live aura a player or creature target holds.
func (s *Server) auraRecord(key creatureAuraKey, target *session, spellID uint32) (activeAura, bool) {
	if target != nil {
		target.castMu.Lock()
		defer target.castMu.Unlock()
		if aura := target.activeAuras[spellID]; aura != nil && !aura.Stopped {
			return *aura, true
		}
		return activeAura{}, false
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	if aura := s.activeCreatureAuras[key][spellID]; aura != nil && !aura.Stopped {
		return *aura, true
	}
	return activeAura{}, false
}

// auraTargetSelfCast makes the aura's target cast a triggered spell on itself.
func (s *Server) auraTargetSelfCast(ctx context.Context, key creatureAuraKey, target *session, spellID uint32) {
	if target != nil {
		target.castSpellDirect(ctx, spellID, target.playerGUID)
	} else if m := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID); m != nil && m.Health != 0 {
		s.castCreatureSpellInternal(ctx, m, spellID, key.GUID, true)
	}
}

// auraTargetOwner is the player owning a creature aura target.
func (s *Server) auraTargetOwner(key creatureAuraKey, target *session) *session {
	if target != nil {
		return nil
	}
	if m := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID); m != nil && m.OwnerGUID != 0 {
		return s.findSessionByGUID(m.OwnerGUID)
	}
	return nil
}

// applyAuraSpecificMods is the apply half of Aura::HandleAuraSpecificMods (SpellAuras.cpp:1385-1557, 1746-1812); a reapply runs the remove half first, as Aura::SetStackAmount does.
func (s *Server) applyAuraSpecificMods(ctx context.Context, spell wotlk.Spell, effIndex int, key creatureAuraKey, targetGUID, casterGUID uint64, reapply bool) {
	if s == nil || s.Data == nil || !firstAuraEffect(spell, effIndex) {
		return
	}
	if reapply {
		s.removeAuraSpecificMods(ctx, spell, key, targetGUID, casterGUID)
	}
	target := s.findSessionByGUID(targetGUID)
	caster := s.findSessionByGUID(casterGUID)
	aura, ok := s.auraRecord(key, target, spell.ID)
	if !ok {
		return
	}
	flags := spell.SpellFamilyFlags
	switch spell.SpellFamilyName {
	case spellFamilyGeneric:
		stoned := uint32(0)
		switch spell.ID {
		case 32474: // Buffeting Winds of Susurrus
			if target != nil {
				target.handleEffectSendTaxi(ctx, wotlk.SpellEffect{MiscValue: 506})
			}
		case 33572: // Gronn Lord's Grasp
			stoned = 33652
		case 50836: // Petrifying Grip
			stoned = 50812
		}
		if stoned != 0 && aura.StackCount >= 5 {
			if _, has := s.auraRecord(key, target, stoned); !has {
				s.auraTargetSelfCast(ctx, key, target, stoned)
			}
		}
	case spellFamilyDruid:
		// Item - Druid T8 Restoration 4P Bonus
		if caster != nil && flags[0]&0x10 != 0 && aura.EffectMask&1 != 0 && caster.hasAura(64760) {
			caster.castSpellDirectWithBasePoint(ctx, 64801, targetGUID, uint32(aura.Amounts[0]))
		}
	case spellFamilyMage:
		if flags[0]&0x01000000 != 0 && spell.SpellIconID == 82 && spell.SpellVisual[0] == 12978 {
			if caster != nil {
				sound := uint32(61634)
				if caster.hasAura(52648) { // Glyph of the Penguin
					sound = 61635
				}
				caster.castSpellDirect(ctx, sound, targetGUID)
			} else if m := s.findCreatureMotion(key.Map, key.InstanceID, casterGUID); m != nil {
				s.castCreatureSpellInternal(ctx, m, 61634, targetGUID, true)
			}
		}
		if spell.ID == 44544 && target != nil {
			if visual, found, err := s.Data.Spell(74396); err == nil && found {
				target.castSpellDirect(ctx, 74396, target.playerGUID)
				target.unitSetAuraStackSelf(74396, visual.StackAmount)
			}
		}
	case spellFamilyPriest:
		if caster == nil || aura.EffectMask&1 == 0 {
			return
		}
		if flags[0]&0x02000000 != 0 {
			// Improved Devouring Plague
			if pct, has := caster.dummyAuraAmountByIconEffIndex(spellFamilyPriest, 3790, 1); has && aura.PeriodMs != 0 {
				damage := uint32(max(aura.Amounts[0], 0))
				if target != nil {
					damage = spellDamageBonusTaken(damage, spell, spell.SchoolMask, target, caster, 1)
				} else {
					damage = creatureSpellDamageBonusTaken(s, damage, spell, spell.SchoolMask, key, caster, 1)
				}
				total := int32(float32(aura.DurationMs/aura.PeriodMs*damage) * float32(pct) / 100)
				caster.castSpellDirectWithBasePoint(ctx, 63675, targetGUID, uint32(total))
				caster.castSpellDirectWithBasePoint(ctx, 75999, caster.playerGUID, uint32(float32(total)*15/100))
			}
		} else if flags[0]&0x1 != 0 && flags[2]&0x400 != 0 {
			// Glyph of Power Word: Shield
			if pct, has := caster.rankedAuraEffectAmountWithFallback(55672, 0, 0); has {
				caster.castSpellDirectWithBasePoint(ctx, 56160, targetGUID, uint32(pct*aura.Amounts[0]/100))
			}
		}
	case spellFamilyRogue:
		if target == nil {
			return
		}
		if flags[0]&0x40 != 0 && spell.Category == 44 && target.hasAura(58039) { // Glyph of Blurred Speed
			target.castSpellDirect(ctx, 61922, target.playerGUID)
		}
		if flags[0]&0x00400000 != 0 {
			if amount, has := target.rankedAuraEffectAmountWithFallback(31221, 0, 0); has { // Master of Subtlety
				target.removeAura(31666)
				target.castSpellDirectWithBasePoint(ctx, 31665, target.playerGUID, uint32(amount))
			}
			if target.hasAura(58426) { // Overkill
				target.removeAura(58428)
				target.castSpellDirect(ctx, 58427, target.playerGUID)
			}
		}
	case spellFamilyDeathKnight:
		// Frost Fever and Blood Plague
		if caster != nil && flags[2]&0x2 != 0 && casterGUID != targetGUID {
			if disease := caster.cryptFeverSpell(); disease != 0 {
				caster.castSpellDirect(ctx, disease, targetGUID)
			}
		}
	case spellFamilyHunter:
		if spell.ID == 19574 {
			if owner := s.auraTargetOwner(key, target); owner != nil && owner.hasAura(34692) { // The Beast Within
				owner.castSpellDirect(ctx, 34471, owner.playerGUID)
			}
		}
	case spellFamilyPaladin:
		if spell.ID == 31842 && target != nil && target.hasAura(70755) { // Item - Paladin T10 Holy 2P Bonus
			target.castSpellDirect(ctx, 71166, target.playerGUID)
		}
	}
}

// removeAuraSpecificMods is the remove half (SpellAuras.cpp:1613-1631, 1739-1744, 1746-1812).
func (s *Server) removeAuraSpecificMods(ctx context.Context, spell wotlk.Spell, key creatureAuraKey, targetGUID, casterGUID uint64) {
	if s == nil || s.Data == nil {
		return
	}
	target := s.findSessionByGUID(targetGUID)
	flags := spell.SpellFamilyFlags
	switch spell.SpellFamilyName {
	case spellFamilyWarlock:
		if flags[1]&0x400 == 0 || !s.auraTargetAlive(key, target) {
			return
		}
		if caster := s.findSessionByGUID(casterGUID); caster != nil {
			talent, _ := caster.dummyAuraEffectSpellID(spellFamilyWarlock, 98)
			switch talent { // Improved Fear
			case 53759:
				caster.castSpellDirect(ctx, 60947, targetGUID)
			case 53754:
				caster.castSpellDirect(ctx, 60946, targetGUID)
			}
		}
	case spellFamilyRogue:
		if target == nil || flags[0]&0x00400000 == 0 {
			return
		}
		if _, has := target.rankedAuraEffectAmountWithFallback(31221, 0, 0); has {
			target.castSpellDirect(ctx, 31666, target.playerGUID)
		}
		if target.hasAura(58426) {
			target.castSpellDirect(ctx, 58428, target.playerGUID)
		}
	case spellFamilyHunter:
		if flags[0]&0x8 != 0 && s.auraTargetAlive(key, target) {
			if caster := s.findSessionByGUID(casterGUID); caster != nil && caster.hasAura(56845) { // Glyph of Freezing Trap
				s.auraTargetSelfCast(ctx, key, target, 61394)
			}
		}
		if spell.ID == 19574 {
			if owner := s.auraTargetOwner(key, target); owner != nil && owner.hasAura(34692) {
				owner.removeAura(34471)
			}
		}
	case spellFamilyPaladin:
		if spell.ID == 31842 && target != nil && target.hasAura(70755) {
			target.removeAura(71166)
		}
	}
}

// applyAuraSpecificModsByID resolves the spell for the direct apply path on a player.
func (s *Server) applyAuraSpecificModsByID(ctx context.Context, spellID uint32, targetGUID, casterGUID uint64) {
	if s == nil || s.Data == nil {
		return
	}
	if spell, found, err := s.Data.Spell(spellID); err == nil && found {
		for i, eff := range spell.Effects {
			if eff.Aura != 0 {
				s.applyAuraSpecificMods(ctx, spell, i, creatureAuraKey{}, targetGUID, casterGUID, false)
				return
			}
		}
	}
}

// removeAuraSpecificModsByID resolves the spell for the remove funnels.
func (s *Server) removeAuraSpecificModsByID(ctx context.Context, spellID uint32, key creatureAuraKey, targetGUID, casterGUID uint64) {
	if s == nil || s.Data == nil {
		return
	}
	if spell, found, err := s.Data.Spell(spellID); err == nil && found {
		s.removeAuraSpecificMods(ctx, spell, key, targetGUID, casterGUID)
	}
}

// auraTargetAlive reports whether the aura's target can still be hit by a cast.
func (s *Server) auraTargetAlive(key creatureAuraKey, target *session) bool {
	if target != nil {
		return target.player != nil && !target.isDeadOrGhost()
	}
	m := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	return m != nil && m.Health != 0
}

// cryptFeverSpell picks the disease of the last class-script aura with misc 7282, stopping at Ebon Plaguebringer.
func (s *session) cryptFeverSpell() uint32 {
	disease := uint32(0)
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for i, eff := range spell.Effects {
			if eff.Aura == spellAuraOverrideClassScripts && eff.MiscValue == 7282 && aura.EffectMask&(1<<uint(i)) != 0 {
				disease = cryptFeverSpells[aura.SpellID]
				if spell.SpellIconID == 1766 {
					return disease
				}
			}
		}
	}
	return disease
}
