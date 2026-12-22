package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// sendPlaySpellVisual mirrors Unit::SendPlaySpellVisual (Unit.cpp:12317-
// 12323): SMSG_PLAY_SPELL_VISUAL (own GUID + SpellVisualKit index) to
// SendMessageToSet(data, true). The self leg exists only for a player
// source (Player::SendMessageToSet honors self via SendDirectMessage,
// Player.cpp:6487; the WorldObject arm ignores it, Object.cpp:1814), so
// a creature source fans out to its visibility set only, keyed on the
// motion's own phase.
func (srv *Server) sendPlaySpellVisual(sourceGUID uint64, visualKit uint32) {
	if srv == nil || sourceGUID == 0 {
		return
	}
	payload := buildPlaySpellVisualPacket(sourceGUID, visualKit)
	opcode := uint16(protocol.OpcodeSMSG_PLAY_SPELL_VISUAL)
	if sess := srv.findSessionByGUID(sourceGUID); sess != nil {
		_ = sess.write(opcode, payload, true)
		srv.broadcastToVisibleSetFromSession(sess, opcode, payload)
		return
	}
	if mapID, instanceID, x, y, z, phase, radius, ok := srv.luaSoundSourcePosition(sourceGUID); ok {
		srv.broadcastToSetWithinFromPhase(opcode, payload, mapID, instanceID, x, y, z, radius, phase)
		return
	}
	srv.broadcastToNearby(opcode, payload, nil)
}

// sendPlaySpellImpact mirrors Unit::SendPlaySpellImpact (Unit.cpp:12325-
// 12331): SMSG_PLAY_SPELL_IMPACT (target GUID + SpellVisualKit index) to
// SendMessageToSet(data, false) — a player sender is excluded even when
// it is the target; a creature sender's set includes the target player.
func (srv *Server) sendPlaySpellImpact(senderGUID, targetGUID uint64, visualKit uint32) {
	if srv == nil || senderGUID == 0 {
		return
	}
	payload := buildPlaySpellImpactPacket(targetGUID, visualKit)
	opcode := uint16(protocol.OpcodeSMSG_PLAY_SPELL_IMPACT)
	if sess := srv.findSessionByGUID(senderGUID); sess != nil {
		srv.broadcastToVisibleSetFromSession(sess, opcode, payload)
		return
	}
	if mapID, instanceID, x, y, z, phase, radius, ok := srv.luaSoundSourcePosition(senderGUID); ok {
		srv.broadcastToSetWithinFromPhase(opcode, payload, mapID, instanceID, x, y, z, radius, phase)
		return
	}
	srv.broadcastToNearby(opcode, payload, nil)
}

// luaUnitVisualMethods registers SendPlaySpellVisual(kit) and
// SendPlaySpellImpact(target, kit) on a unit Lua object. Eluna exposes
// neither (no LuaEngine binding), so this is a Go-extension bridge in
// the luaWorldObjectSoundMethods pattern, for script arms whose C++
// owner calls the Unit methods directly (e.g. the Illidan glaive-return
// visual, boss_illidan.cpp:2064).
func luaUnitVisualMethods(srv *Server, sourceGUID uint64, methods map[string]scripting.ObjectMethod) {
	methods["SendPlaySpellVisual"] = func(_ context.Context, args []any) ([]any, error) {
		kit, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		srv.sendPlaySpellVisual(sourceGUID, kit)
		return nil, nil
	}
	methods["SendPlaySpellImpact"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, nil
		}
		kit, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		srv.sendPlaySpellImpact(sourceGUID, luaObjectGUID(args[0]), kit)
		return nil, nil
	}
}
