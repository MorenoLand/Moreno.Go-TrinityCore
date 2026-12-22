package world

import (
	"context"
	"strconv"
	"strings"
)

func (s *session) setBattlegroundEntryPoint() {
	if s == nil || s.server == nil || s.player == nil {
		return
	}
	state := s.player
	setPosition := func(mapID uint32, x, y, z, orientation float32) {
		s.bgData.JoinMap, s.bgData.JoinX, s.bgData.JoinY, s.bgData.JoinZ, s.bgData.JoinO = mapID, x, y, z, orientation
		s.bgData.JoinRecorded = true
	}
	s.bgData.TaxiStart, s.bgData.TaxiEnd, s.bgData.TaxiFaction = 0, 0, 0
	if state.TaxiPath != "" {
		path := strings.Fields(state.TaxiPath)
		if len(path) >= 3 {
			if faction, err := strconv.ParseUint(path[0], 10, 32); err == nil {
				s.bgData.TaxiFaction = uint32(faction)
			}
			if start, err := strconv.ParseUint(path[1], 10, 32); err == nil {
				s.bgData.TaxiStart = uint32(start)
			}
			if end, err := strconv.ParseUint(path[2], 10, 32); err == nil {
				s.bgData.TaxiEnd = uint32(end)
			}
		}
		s.bgData.MountSpell = 0
		setPosition(state.Map, state.X, state.Y, state.Z, state.Orientation)
		return
	}
	s.bgData.MountSpell = s.currentMountedAuraSpell()
	if _, _, _, inBattlefield := battlegroundTypeForMap(state.Map); inBattlefield {
		// C++ falls through to the MAPID_INVALID check below (Player.cpp:22454):
		// an unrecorded entry point falls back to the homebind, a recorded
		// one is kept.
		if !s.hasBattlegroundEntryPoint() {
			s.setBattlegroundHomebind()
		}
		return
	}
	if s.server.Data != nil {
		if mapInfo, found, err := s.server.Data.Map(state.Map); err == nil && found {
			if mapInfo.IsDungeon() {
				if location, found := s.server.closestGraveyard(context.Background(), state.X, state.Y, state.Z, state.Map, state.Zone, teamForRace(state.Race)); found {
					setPosition(location.MapID, location.X, location.Y, location.Z, 0)
					return
				}
				// C++ only logs the missing graveyard here
				// (Player.cpp:22447); the homebind fallback is the
				// trailing MAPID_INVALID check (:22454), so a
				// previously recorded entry point is kept.
				if !s.hasBattlegroundEntryPoint() {
					s.setBattlegroundHomebind()
				}
				return
			}
			setPosition(state.Map, state.X, state.Y, state.Z, state.Orientation)
			return
		}
	}
	s.setBattlegroundHomebind()
}

// hasBattlegroundEntryPoint reports whether bgData carries a recorded
// entry point. C++'s invalid sentinel is MAPID_INVALID
// (Player::TeleportToBGEntryPoint, Player.cpp:1896-1906), stored as
// UInt16 65535 in character_battleground_data — never map 0: Eastern
// Kingdoms is a valid entry point, and a player who entered a
// battleground from EK has JoinMap 0 with real EK coordinates. An
// unrecorded entry point is the all-zero tuple, which is what a fresh
// bgData (no row, or an InstanceID set without an entry-point
// recording) carries.
func (s *session) hasBattlegroundEntryPoint() bool {
	if s == nil {
		return false
	}
	if s.bgData.JoinMap == 65535 {
		return false
	}
	return s.bgData.JoinRecorded || s.bgData.JoinMap != 0 || s.bgData.JoinX != 0 || s.bgData.JoinY != 0 || s.bgData.JoinZ != 0
}

// setBattlegroundHomebind records the player's homebind as the battleground
// entry point. C++ takes it from the loaded in-memory homebind with
// orientation 0 (Player::SetBattlegroundEntryPoint, Player.cpp:22454-22455),
// never from the database.
func (s *session) setBattlegroundHomebind() {
	if s == nil || s.server == nil || s.player == nil {
		return
	}
	s.bgData.JoinMap, s.bgData.JoinX, s.bgData.JoinY, s.bgData.JoinZ, s.bgData.JoinO = s.player.HomebindMap, s.player.HomebindX, s.player.HomebindY, s.player.HomebindZ, 0
	s.bgData.JoinRecorded = true
}

func (s *session) currentMountedAuraSpell() uint32 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura == spellAuraMounted && aura.EffectMask&(1<<uint(index)) != 0 {
				return aura.SpellID
			}
		}
	}
	return 0
}
