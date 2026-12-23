package world

import (
	"context"
	"math/rand"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// skillDiscoveryEntry mirrors SkillDiscoveryEntry (SkillDiscovery.cpp):
// the spell a reqSpell can discover, the skill value it requires, and
// its discovery chance.
type skillDiscoveryEntry struct {
	spellID       uint32
	reqSkillValue uint32
	chance        float64
}

// loadSkillDiscovery mirrors LoadSkillDiscoveryTable (SkillDiscovery.cpp:50-156):
// entries are keyed by the required spell, or by the negated skill line when reqSpell is 0.
func (s *Server) loadSkillDiscovery(ctx context.Context) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || s.Data == nil {
		return
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT spellId, reqSpell, reqSkillValue, chance FROM skill_discovery_template ORDER BY spellId, reqSpell")
	if err != nil {
		s.Logger.Error("skill discovery load failed", "error", err)
		return
	}
	defer rows.Close()
	store := make(map[int32][]skillDiscoveryEntry)
	for rows.Next() {
		var entry skillDiscoveryEntry
		var reqSpell int32
		if err := rows.Scan(&entry.spellID, &reqSpell, &entry.reqSkillValue, &entry.chance); err != nil {
			s.Logger.Error("skill discovery load failed", "error", err)
			return
		}
		switch {
		case entry.chance <= 0:
			s.Logger.Error("skill discovery: chance is not positive", "spell", entry.spellID, "reqSpell", reqSpell)
		case reqSpell > 0:
			spell, found, err := s.Data.Spell(uint32(reqSpell))
			if err != nil || !found || spell.Mechanic != mechanicDiscovery && !isExplicitDiscovery(spell) {
				s.Logger.Error("skill discovery: required spell is missing or not a discovery spell", "spell", entry.spellID, "reqSpell", reqSpell)
				continue
			}
			store[reqSpell] = append(store[reqSpell], entry)
		case reqSpell == 0:
			abilities, _, err := s.Data.SkillLineAbilities(entry.spellID)
			if err != nil || len(abilities) == 0 {
				s.Logger.Error("skill discovery: spell has no skill line", "spell", entry.spellID)
				continue
			}
			for _, ability := range abilities {
				store[-int32(ability.SkillLine)] = append(store[-int32(ability.SkillLine)], entry)
			}
		default:
			s.Logger.Error("skill discovery: negative required spell", "spell", entry.spellID, "reqSpell", reqSpell)
		}
	}
	if err := rows.Err(); err != nil {
		s.Logger.Error("skill discovery load failed", "error", err)
		return
	}
	s.skillDiscovery.Store(&store)
}

// isExplicitDiscovery mirrors SpellInfo::IsExplicitDiscovery (SpellInfo.cpp:931-937).
func isExplicitDiscovery(spell wotlk.Spell) bool {
	return (spell.Effects[0].Effect == spellEffectCreateRandomItem || spell.Effects[0].Effect == spellEffectCreateItem2) && spell.Effects[1].Effect == spellEffectScriptEffect || spell.ID == 64323
}

func (s *Server) skillDiscoveryEntries(key int32) []skillDiscoveryEntry {
	if s == nil {
		return nil
	}
	if store := s.skillDiscovery.Load(); store != nil {
		return (*store)[key]
	}
	return nil
}

// hasDiscoveredAllSpells mirrors HasDiscoveredAllSpells
// (SkillDiscovery.cpp:195-208): no store entry means nothing is left to
// discover (true); otherwise every listed spell must be known.
func (s *session) hasDiscoveredAllSpells(spellID uint32) bool {
	if s == nil || s.player == nil {
		return true
	}
	for _, entry := range s.server.skillDiscoveryEntries(int32(spellID)) {
		if !playerHasSpell(s.player, entry.spellID) {
			return false
		}
	}
	return true
}

// hasDiscoveredAnySpell mirrors HasDiscoveredAnySpell
// (SkillDiscovery.cpp:210-222): no store entry means nothing was ever
// discoverable (false); otherwise any one listed spell known is enough.
func (s *session) hasDiscoveredAnySpell(spellID uint32) bool {
	if s == nil || s.player == nil {
		return false
	}
	for _, entry := range s.server.skillDiscoveryEntries(int32(spellID)) {
		if playerHasSpell(s.player, entry.spellID) {
			return true
		}
	}
	return false
}

// professionResearchCheckCast mirrors the CheckRequirement arms of the
// explicit-discovery research scripts (spell_gen_profession_research,
// spell_generic.cpp:2808-2820; spell_item_book_of_glyph_mastery,
// spell_item.cpp:2429-2438; bindings from TDB spell_script_names):
// when every discoverable spell is already known the cast fails with
// SPELL_FAILED_CUSTOM_ERROR — 46 NOTHING_TO_DISCOVER for the four
// profession-research spells, 62 LEARNED_EVERYTHING for the Book of
// Glyph Mastery (64323). Returns 0 when the cast may proceed. The
// C++ Load() caster-is-player gate is vacuous: callers are sessions.
func (s *session) professionResearchCheckCast(spellID uint32) uint32 {
	if s == nil || s.player == nil {
		return 0
	}
	switch spellID {
	case 60893, 61177, 61288, 61756:
		if s.hasDiscoveredAllSpells(spellID) {
			return spellCustomErrorNothingToDiscover
		}
	case 64323:
		if s.hasDiscoveredAllSpells(spellID) {
			return spellCustomErrorLearnedEverything
		}
	}
	return 0
}

// getExplicitDiscoverySpell mirrors GetExplicitDiscoverySpell
// (SkillDiscovery.cpp:158-192): a weighted pick among the reqSpell's
// undiscovered entries whose reqSkillValue the player's skill meets.
// The skill line comes from the reqSpell's first SkillLineAbility row
// (no row, or no DBC at runtime, reads skill 0, the C++ bounds-empty
// twin); the skill value is Player::GetSkillValue
// (playerSkillTotalValue). The roll is rand_chance() * fullChance/100
// (rand.Float64()*100 is the rand_chance twin, procs.go:245), walked
// the C++ way, so with the TDB all-100 chances behind the research
// spells the pick is uniform among the eligible undiscovered spells.
// 0 means no eligible undiscovered spell.
func (s *session) getExplicitDiscoverySpell(reqSpell uint32) uint32 {
	if s == nil || s.player == nil {
		return 0
	}
	state := s.player
	entries := s.server.skillDiscoveryEntries(int32(reqSpell))
	if len(entries) == 0 {
		return 0
	}
	skillValue := uint32(0)
	if s != nil && s.server != nil && s.server.Data != nil {
		if abilities, found, err := s.server.Data.SkillLineAbilities(reqSpell); err == nil && found && len(abilities) > 0 {
			skillValue = uint32(s.playerSkillTotalValue(abilities[0].SkillLine))
		}
	}
	fullChance := float64(0)
	for _, entry := range entries {
		if entry.reqSkillValue > skillValue {
			continue
		}
		if playerHasSpell(state, entry.spellID) {
			continue
		}
		fullChance += entry.chance
	}
	roll := rand.Float64() * 100 * (fullChance / 100)
	for _, entry := range entries {
		if entry.reqSkillValue > skillValue {
			continue
		}
		if playerHasSpell(state, entry.spellID) {
			continue
		}
		if entry.chance > roll {
			return entry.spellID
		}
		roll -= entry.chance
	}
	return 0
}

// getSkillDiscoverySpell mirrors GetSkillDiscoverySpell
// (SkillDiscovery.cpp:224-257): the first undiscovered entry for the
// crafted spell whose reqSkillValue the player's total skill value meets
// and whose chance * RATE_SKILL_DISCOVERY roll passes. The roll is
// evaluated first per entry, matching the C++ && order (a failed roll
// consumes the RNG before the skill and known gates are read). The
// spell case returns 0 on a miss with no fallthrough to the skill-line
// case; the skill-line case runs only when no spell-case tab exists
// and the skill line is nonzero. 0 means no discovery.
func (s *session) getSkillDiscoverySpell(skillID, spellID uint32) uint32 {
	if s == nil || s.player == nil {
		return 0
	}
	skillValue := uint32(0)
	if skillID != 0 {
		skillValue = uint32(s.playerSkillTotalValue(skillID))
	}
	entries := s.server.skillDiscoveryEntries(int32(spellID))
	if len(entries) == 0 && skillID != 0 {
		entries = s.server.skillDiscoveryEntries(-int32(skillID))
	}
	for _, entry := range entries {
		if rand.Float64()*100 < entry.chance*s.server.Config.RateSkillDiscovery && entry.reqSkillValue <= skillValue && !playerHasSpell(s.player, entry.spellID) {
			return entry.spellID
		}
	}
	return 0
}
