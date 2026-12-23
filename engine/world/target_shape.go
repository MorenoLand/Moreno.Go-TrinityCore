package world

import (
	"math"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

const (
	spellAttr0CuConeBack uint32 = 0x00000002
	spellAttr0CuConeLine uint32 = 0x00000004
	unitSearchMargin            = 30
)

// inSpellCylinder is the area test of WorldObjectSpellAreaTargetCheck (Spell.cpp:8420-8427): the target's combat reach widens the radius but not the height.
func inSpellCylinder(x, y, z, reach, centerX, centerY, centerZ, radius float32) bool {
	dx, dy, bound := float64(x-centerX), float64(y-centerY), float64(radius+reach)
	return dx*dx+dy*dy < bound*bound && math.Abs(float64(z-centerZ)) <= float64(radius)
}

// hasInLine mirrors Position::HasInLine (Position.cpp:139-147).
func hasInLine(o, x, y, targetX, targetY, width float32) bool {
	dx, dy := float64(targetX-x), float64(targetY-y)
	return hasInArc(o, x, y, targetX, targetY, math.Pi) && math.Abs(math.Sin(math.Atan2(dy, dx)-float64(o)))*math.Hypot(dx, dy) < float64(width)
}

// coneSelects is the direction test of WorldObjectSpellConeTargetCheck (Spell.cpp:8432-8453).
func coneSelects(spell wotlk.Spell, o, x, y, reach, targetX, targetY, targetReach float32) bool {
	switch {
	case spell.SpellVisual[0] == 3879 || spell.AttributesCu&spellAttr0CuConeBack != 0:
		return !hasInArc(o, x, y, targetX, targetY, 2*math.Pi-math.Pi/2)
	case spell.AttributesCu&spellAttr0CuConeLine != 0:
		return hasInLine(o, x, y, targetX, targetY, targetReach+reach)
	}
	return hasInArc(o, x, y, targetX, targetY, math.Pi/2)
}

// loadCustomSpellAttributes hands the spell_custom_attr rows to the spell store (SpellMgr.cpp:2610-2651).
func (s *Server) loadCustomSpellAttributes() {
	if s.Data == nil {
		return
	}
	s.getSpellCustomAttr(0)
	s.spellCustomAttrMu.RLock()
	defer s.spellCustomAttrMu.RUnlock()
	attributes := make(map[uint32]uint32, len(s.spellCustomAttr))
	for id, bits := range s.spellCustomAttr {
		attributes[id] = bits
	}
	s.Data.SetCustomAttributes(attributes)
	s.loadZoneAuras()
}

// loadZoneAuras hands the autocast spell_area spells to the spell store (SpellMgr::LoadSpellAreas).
func (s *Server) loadZoneAuras() {
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	rows, err := s.WorldStore.DB.Query("SELECT DISTINCT spell FROM spell_area WHERE autocast <> 0")
	if err != nil {
		return
	}
	defer rows.Close()
	ids := make(map[uint32]struct{})
	for rows.Next() {
		var id uint32
		if rows.Scan(&id) == nil {
			ids[id] = struct{}{}
		}
	}
	s.Data.SetZoneAuras(ids)
}
