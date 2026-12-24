package world

import "github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"

// updateInstanceWorldState mirrors InstanceScript::DoUpdateWorldState (InstanceScript.cpp:555-567),
// which sends SMSG_UPDATE_WORLD_STATE only to the players of that instance,
// not to the whole map.
func (s *Server) updateInstanceWorldState(mapID, instanceID, variableID, value uint32) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU32(variableID)
	buf.WriteU32(value)
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil ||
			target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		_ = target.write(uint16(protocol.OpcodeSMSG_UPDATE_WORLD_STATE), buf.Bytes(), true)
	}
}
