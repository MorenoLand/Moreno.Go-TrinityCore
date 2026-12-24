package world

import (
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// removeShortDurationPositiveAuras implements the arena-start strip in
// Battleground.cpp:476-484 (RemoveAppliedAuras predicate): a
// non-permanent positive aura with 30s or less of live remaining
// duration goes, unless its spell is UNAFFECTED_BY_INVULNERABILITY or
// carries a MOD_INVISIBILITY effect. DurationMs == 0 is the Go
// permanent marker (scheduleAuraUpkeepLocked precedent); remaining time
// is the live DurationUpdatedAt-adjusted value, matching Aura::GetDuration.
// A spell unresolvable from DBC data is left alone: its two exclusions
// cannot be checked, so stripping it could remove an exempt aura.
func (s *session) removeShortDurationPositiveAuras() {
	if s == nil || s.player == nil {
		return
	}
	// Unit::RemoveAppliedAuras (Unit.cpp:3832-3844) restarts from
	// m_appliedAuras.begin() after every removal, so a remove leg that
	// applies a matching aura mid-sweep is caught on the restart. Mirror
	// it with the bounded 50-pass repeat-until-clean loop of
	// removeAllPlayerAuras (spells.go).
	for pass := 0; pass < 50; pass++ {
		var ids []uint32
		for _, aura := range s.loadedAuras() {
			if aura == nil || aura.Stopped || !aura.Positive || aura.DurationMs == 0 {
				continue
			}
			remaining := aura.RemainingMs
			if !aura.DurationUpdatedAt.IsZero() {
				if elapsed := time.Since(aura.DurationUpdatedAt).Milliseconds(); elapsed > 0 {
					if uint64(elapsed) < uint64(remaining) {
						remaining -= uint32(elapsed)
					} else {
						remaining = 0
					}
				}
			}
			if remaining > 30*1000 {
				continue
			}
			if s.server == nil || s.server.Data == nil {
				continue
			}
			spell, found, _ := s.server.Data.Spell(aura.SpellID)
			if !found {
				continue
			}
			if spell.Attributes&spellAttr0UnaffectedByInvulnerability != 0 || spellHasAura(spell, spellAuraInvisibility) {
				continue
			}
			ids = append(ids, aura.SpellID)
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			s.removeAura(id)
		}
	}
}

// arenaAuraRemoved is the RemoveAppliedAuras predicate of
// Unit::RemoveArenaAuras (Unit.cpp:4329-4342): auras carrying
// SPELL_ATTR4_UNK21 (stances, shadowform, pally/hunter auras) stay, passive
// auras stay, and negative death-persistent auras stay; everything else
// goes, and SPELL_ATTR5_REMOVE_ON_ARENA_ENTER auras always go regardless
// of the other properties. positive is the per-application flag from
// AuraApplication::_InitFlags (SpellAuras.cpp:130-165), not the
// spell-level spellIsPositive: a masked-out negative effect does not
// make the application negative, and a friendly-cast mixed-effect aura
// is positive when any masked effect is positive.
func arenaAuraRemoved(spell wotlk.Spell, positive bool) bool {
	if spell.AttributesEx5&spellAttr5RemoveOnArenaEnter != 0 {
		return true
	}
	if spell.AttributesEx4&spellAttr4Unk21 != 0 {
		return false
	}
	if spell.Attributes&spellAttributePassive != 0 {
		return false
	}
	if !positive && spell.AttributesEx3&spellAttr3DeathPersistent != 0 {
		return false
	}
	return true
}

// auraApplicationPositive mirrors AuraApplication::_InitFlags
// (SpellAuras.cpp:130-165) for one applied aura: cast by self or an
// enemy (friendly == false), the application is negative when any
// masked effect is not positive; cast by a friend, it is positive
// when any masked effect is positive. Masked-out effects never count
// either way.
func auraApplicationPositive(aura *activeAura, spell wotlk.Spell, friendly bool) bool {
	if friendly {
		for i := range spell.Effects {
			if aura.EffectMask&(1<<uint(i)) != 0 && spell.IsPositiveEffect(i) {
				return true
			}
		}
		return false
	}
	for i := range spell.Effects {
		if aura.EffectMask&(1<<uint(i)) != 0 && !spell.IsPositiveEffect(i) {
			return false
		}
	}
	return true
}

// removeArenaAuras mirrors Unit::RemoveArenaAuras (Unit.cpp:4329-4342) for
// the player: on arena entry every applied aura goes except the ones the
// predicate above keeps. A spell unresolvable from DBC data is left alone:
// its exemptions cannot be checked (the removeShortDurationPositiveAuras
// precedent). Runs through the standard remove funnel with
// AURA_REMOVE_BY_DEFAULT, like RemoveAppliedAuras.
func (s *session) removeArenaAuras() {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	// Restart-from-begin (Unit.cpp:3832-3844), the
	// removeShortDurationPositiveAuras 50-pass mirror above: a remove leg
	// that applies a matching aura mid-sweep is caught on the next pass.
	for pass := 0; pass < 50; pass++ {
		var ids []uint32
		for _, aura := range s.loadedAuras() {
			if aura == nil || aura.Stopped {
				continue
			}
			spell, found, err := s.server.Data.Spell(aura.SpellID)
			if err != nil || !found {
				continue
			}
			// Per-application positivity (AuraApplication::_InitFlags,
			// SpellAuras.cpp:130-165): self-cast uses the self/enemy
			// branch, another player's cast resolves through the
			// faction/team read, a creature caster through the
			// faction-reaction read (own pet counts friendly).
			friendly := false
			if aura.CasterGUID != 0 && aura.CasterGUID != s.playerGUID {
				if cs := s.server.findSessionByGUID(aura.CasterGUID); cs != nil {
					friendly = s.isFriendlyToTarget(aura.CasterGUID, cs)
				} else {
					friendly = s.isFriendlyToCreatureTarget(aura.CasterGUID)
				}
			}
			if arenaAuraRemoved(spell, auraApplicationPositive(aura, spell, friendly)) {
				ids = append(ids, aura.SpellID)
			}
		}
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			s.removeAura(id)
		}
	}
}

// removeCreatureArenaAuras is the creature-target twin of removeArenaAuras
// (Unit.cpp:4329-4342) for the pet leg of Player.cpp:1821-1823: a pet
// entering an arena loses the same auras its owner does. Presence-only
// Lua-AddAura entries prune by the same predicate, with positivity read
// from the spell row (the presence map carries none).
func (s *Server) removeCreatureArenaAuras(key creatureAuraKey) {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return
	}
	// Restart-from-begin (Unit.cpp:3832-3844), the
	// removeShortDurationPositiveAuras 50-pass mirror: a remove leg that
	// applies a matching aura mid-sweep is caught on the next pass. The
	// presence-only prune below is idempotent, so re-running it per pass
	// is harmless.
	for pass := 0; pass < 50; pass++ {
		var ids []uint32
		s.auraMu.Lock()
		if s.activeCreatureAuras != nil {
			for _, aura := range s.activeCreatureAuras[key] {
				if aura == nil || aura.Stopped {
					continue
				}
				spell, found, err := s.Data.Spell(aura.SpellID)
				if err != nil || !found {
					continue
				}
				// Creature auras carry no per-application Positive
				// (default true at pet load), so the predicate reads
				// the spell-level positivity here; the player twin
				// above uses the _InitFlags per-application value.
				if arenaAuraRemoved(spell, spellIsPositive(spell)) {
					ids = append(ids, aura.SpellID)
				}
			}
		}
		if s.creatureAuras != nil {
			if present, ok := s.creatureAuras[key]; ok {
				for id := range present {
					if _, active := s.activeCreatureAuras[key][id]; active {
						continue
					}
					spell, found, err := s.Data.Spell(id)
					if err != nil || !found {
						continue
					}
					if arenaAuraRemoved(spell, spellIsPositive(spell)) {
						delete(present, id)
					}
				}
				if len(present) == 0 {
					delete(s.creatureAuras, key)
				}
			}
		}
		s.auraMu.Unlock()
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			s.removeCreatureAura(key, id)
		}
	}
}
