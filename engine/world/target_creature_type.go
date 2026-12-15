package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// checkTargetCreatureType mirrors SpellInfo::CheckTargetCreatureType
// (SpellInfo.cpp:1868-1886) and its CheckTarget call site (SpellInfo.cpp:1728):
// the spell's TargetCreatureType mask (Spell.dbc field 17) must intersect the
// target's creature-type mask, or the cast fails. Returns 0 when the cast may
// proceed, otherwise the SPELL_FAILED_* reason C++ returns.
func (s *session) checkTargetCreatureType(ctx context.Context, spell wotlk.Spell, targetGUID uint64) uint8 {
	if targetGUID == 0 {
		return 0
	}
	mask, isPlayer := s.targetCreatureTypeMask(ctx, targetGUID)
	// Curse of Doom special case (SpellInfo.cpp:1871-1878): warlock spells of
	// category 1179 reject player targets outright, creatures always pass.
	if spell.SpellFamilyName == spellFamilyWarlock && spell.Category == 1179 {
		if isPlayer {
			return spellFailedTargetIsPlayer
		}
		return 0
	}
	// Magnet (SpellInfo.cpp:1880-1882): a Grounding Totem target skips the
	// creature-type check entirely (Unit::IsMagnet, Unit.cpp:6340-6346).
	if !isPlayer && s.server != nil && s.server.isGroundingTotemGUID(targetGUID) {
		return 0
	}
	if spell.TargetCreatureType == 0 || mask == 0 || mask&spell.TargetCreatureType != 0 {
		return 0
	}
	if isPlayer {
		return spellFailedTargetIsPlayer
	}
	return spellFailedBadTargets
}

// creatureTypeMaskOf is Unit::GetCreatureTypeMask's shift
// (Unit.cpp:9153-9156): (type >= 1) ? 1 << (type-1) : 0. Valid types
// run 1-13 (SharedDefines.h:2661-2673); a template/DBC type >= 33
// shifts past the 32-bit word, which is UB in C++ and wraps the shift
// count modulo 32 in the compiled x86 code — the &31 mirrors that
// instead of Go's shift-to-zero.
func creatureTypeMaskOf(creatureType uint32) uint32 {
	if creatureType < 1 {
		return 0
	}
	return uint32(1) << ((creatureType - 1) & 31)
}

// targetCreatureTypeMask mirrors Unit::GetCreatureTypeMask (Unit.cpp:9153):
// mask = (type >= 1) ? 1 << (type-1) : 0. A zero mask means the type could not
// be resolved; like C++'s !creatureType short-circuit, an unknown type does
// not fail the check.
// Gaps (not stubs): NPC-bot shapeshift targets (Unit.cpp:9135) do not exist
// in Go. The magnet (Grounding Totem, SpellInfo.cpp:1880) is skipped by the
// caller (checkTargetCreatureType, via isGroundingTotemGUID), not here.
func (s *session) targetCreatureTypeMask(ctx context.Context, targetGUID uint64) (uint32, bool) {
	if s.player != nil && targetGUID == s.playerGUID {
		return s.playerCreatureTypeMask(s.player), true
	}
	if s.server != nil {
		if targetSess := s.server.findSessionByGUID(targetGUID); targetSess != nil && targetSess.player != nil {
			return s.playerCreatureTypeMask(targetSess.player), true
		}
	}
	entry, ok := s.targetCreatureEntry(targetGUID)
	if !ok {
		return 0, false
	}
	var creatureType int64
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0, false
	}
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT type FROM creature_template WHERE entry = ?", entry).Scan(&creatureType); err != nil {
		return 0, false
	}
	// creature_template.type loads as uint8 (ObjectMgr.cpp:562), so a
	// DB value outside 0-255 wraps before GetCreatureType reads it.
	return creatureTypeMaskOf(uint32(uint8(creatureType))), false
}

// playerCreatureTypeMask mirrors Unit::GetCreatureType (Unit.cpp:9124-9150)
// for players: the shapeshift form's CreatureType when set (> 0), else the
// race's CreatureType (ChrRaces.dbc field 8).
func (s *session) playerCreatureTypeMask(p *playerState) uint32 {
	if p == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	// C++ looks the form up unconditionally (Unit.cpp:9128-9130):
	// form 0 normally has no DBC row and falls through to the race.
	if shape, found, err := s.server.Data.ShapeshiftForm(uint32(p.ShapeshiftForm)); err == nil && found && shape.CreatureType > 0 {
		return creatureTypeMaskOf(uint32(shape.CreatureType))
	}
	if race, found, err := s.server.Data.Race(uint32(p.Race)); err == nil && found {
		return creatureTypeMaskOf(race.CreatureType)
	}
	return 0
}

// targetCreatureEntry resolves a non-player unit target's template entry:
// runtime dynamic spawns from the motion map, static spawns from the entry
// embedded in the runtime creature GUID (creatureWorldGUID, creatures.go:376).
func (s *session) targetCreatureEntry(targetGUID uint64) (uint32, bool) {
	if s.server != nil && s.player != nil {
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, targetGUID)
		s.server.motionMu.Unlock()
		if motion != nil {
			return motion.Entry, true
		}
	}
	if entry := uint32(targetGUID>>24) & 0xFFFFFF; entry != 0 {
		return entry, true
	}
	return 0, false
}
