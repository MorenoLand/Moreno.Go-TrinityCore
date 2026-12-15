package world

import "github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"

// getCreatePowerValue is Unit::GetCreatePowerValue (Unit.cpp:9679-9701):
// the create-time max for a power type. Only hunter pets have FOCUS
// (100) and HAPPINESS (1050000); MANA reads the base-mana value
// (UNIT_FIELD_BASE_MANA); RAGE/RUNIC_POWER 1000, ENERGY 100, RUNE/HEALTH 0.
func getCreatePowerValue(power uint32, hunterPet bool, baseMana uint32) uint32 {
	switch power {
	case 0: // POWER_MANA
		return baseMana
	case 1: // POWER_RAGE
		return 1000
	case 2: // POWER_FOCUS
		if hunterPet {
			return 100
		}
		return 0
	case 3: // POWER_ENERGY
		return 100
	case 4: // POWER_HAPPINESS
		if hunterPet {
			return 1050000
		}
		return 0
	case 6: // POWER_RUNIC_POWER
		return 1000
	default: // POWER_RUNE, POWER_HEALTH, anything else
		return 0
	}
}

// creatureSetHealthGuard is the death-state arm of Unit::SetHealth
// (Unit.cpp:9556-9560): a JUST_DIED/CORPSE creature's health is forced
// to 0 whatever value SetHealth is asked for; otherwise the value passes
// through (the max clamp is the caller's job).
func creatureSetHealthGuard(deathState uint8, val uint32) uint32 {
	if deathState == creatureDeathJustDied || deathState == creatureDeathCorpse {
		return 0
	}
	return val
}

// playerSetHealthGuard is the death-state arm of Unit::SetHealth
// (Unit.cpp:9556-9562) for players: a DEAD player (ghost) is forced to
// 1, a JUST_DIED/CORPSE player (health 0, no ghost flag) to 0. The Go
// model carries no player death-state field, so the ghost flag is the
// DEAD discriminator: ghosts carry Health=1 (death.go:1930), so a
// health==0 check alone would miss the DEAD leg entirely.
func playerSetHealthGuard(health uint32, ghost bool, val uint32) uint32 {
	if ghost {
		return 1
	}
	if health == 0 {
		return 0
	}
	return val
}

// sendPowerUpdate is the SMSG_POWER_UPDATE leg of Unit::SetPower
// (Unit.cpp:9625-9629): packed GUID, power-type byte, value, sent to
// the visible set (SendMessageToSet). Player callers also write it to
// self first (the SendMessageToSet self leg).
func (s *Server) sendCreaturePowerUpdate(mapID, instanceID uint32, guid uint64, x, y, z float32, phase uint32, powerType, value uint32) {
	packet := protocol.NewBuffer(packedGUIDSize(guid) + 5)
	packet.WritePackedGUID(guid)
	packet.WriteU8(uint8(powerType))
	packet.WriteU32(value)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_POWER_UPDATE), packet.Bytes(), mapID, instanceID, x, y, z, phase)
}

func (s *session) sendPlayerPowerUpdate(powerType, value uint32) {
	packet := protocol.NewBuffer(packedGUIDSize(s.playerGUID) + 5)
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU8(uint8(powerType))
	packet.WriteU32(value)
	_ = s.write(uint16(protocol.OpcodeSMSG_POWER_UPDATE), packet.Bytes(), true)
	s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_POWER_UPDATE), packet.Bytes())
}
