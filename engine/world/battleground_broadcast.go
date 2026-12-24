package world

import "github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"

// broadcastWorldState sends a world state update to a BG map's roster, not
// to the map's players: C++ UpdateWorldState sends via SendPacketToAll over
// m_Players (Battleground.cpp:659-664, :568-571), and the port teleport is
// no-bridge, so a genuine sim participant never stands on the BG map while
// an on-map bystander holds no roster slot. The audience is bgRewardTargets
// (entered InProgress or WaitLeave slots): end arms flip slots to WaitLeave
// before the final worldstate sends, same as the end-honor roster.
// broadcastToMap itself stays map-keyed: gameobject/GO-command broadcasts
// genuinely address whoever stands on the map.
func (s *Server) broadcastWorldState(mapID uint32, variableID, value uint32) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU32(variableID)
	buf.WriteU32(value)
	for _, target := range s.bgRewardTargets(mapID) {
		_ = target.write(uint16(protocol.OpcodeSMSG_UPDATE_WORLD_STATE), buf.Bytes(), true)
	}
}

// updateInstanceWorldState is the instance-scoped twin of broadcastWorldState:
// it mirrors InstanceScript::DoUpdateWorldState (InstanceScript.cpp:555-567),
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

// broadcastBattlegroundMessage sends a system chat message to a BG map's
// roster, not to the map's players: C++ BG announcements reach m_Players
// via SendPacketToAll (Battleground.cpp:568-571), and the port teleport is
// no-bridge, so off-map sim participants missed every capture/victory/draw
// message while on-map bystanders received them. The audience is
// bgRewardTargets (entered InProgress or WaitLeave slots): every end arm
// flips slots to WaitLeave before its victory/draw message, so the end
// messages reach the finished match's players. A previous match's WaitLeave
// stayers on the same map are the standing successor-conflation residual,
// same as the reward roster.
func (s *Server) broadcastBattlegroundMessage(mapID uint32, message string) {
	if s == nil {
		return
	}
	payload := protocol.BuildChatMessageWithOptions(chatSystem, 0, 0, 0, message, "", false, "", 0)
	for _, target := range s.bgRewardTargets(mapID) {
		_ = target.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), payload, true)
	}
}
