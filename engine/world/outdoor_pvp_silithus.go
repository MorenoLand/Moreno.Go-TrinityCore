package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	silithusMaxResources    uint32 = 200
	silithusMound           uint32 = 181597
	silithusFlagObjectSpell uint32 = 29518
	silithusFlag            uint32 = 29519
	silithusTraces          uint32 = 29534
	silithusFavor           uint32 = 30754
	silithusAllianceCount   uint32 = 2313
	silithusHordeCount      uint32 = 2314
	silithusMaxField        uint32 = 2317
	silithusFaction         uint32 = 609 // Cenarion Circle
)

type silithusTeamData struct {
	trigger, questCredit, textID uint32
}

var silithusTeams = [2]silithusTeamData{{4162, 17090, 10050}, {4168, 18199, 10049}}

// silithusPvP is OutdoorPvPSI; controller is the last team to fill its silithyst count, -1 before that.
type silithusPvP struct {
	*outdoorPvP
	gathered   [2]uint32
	controller int
}

func newSilithusPvP(mgr *outdoorPvPManager) outdoorPvPZone {
	return &silithusPvP{outdoorPvP: newOutdoorPvP(mgr, 1377, 3428, 3429), controller: -1}
}

func (z *silithusPvP) setup(context.Context) bool { return true }

func (z *silithusPvP) update(context.Context, uint32, [][]outdoorPvPVisitor) bool { return false }

func (z *silithusPvP) playerEnterZone(ctx context.Context, sess *session) {
	if int(effectiveTeamFor(sess.player)) == z.controller {
		z.mgr.queue(func() { sess.castSpellDirect(ctx, silithusFavor, sess.playerGUID) })
	}
	z.enter(sess)
}

func (z *silithusPvP) playerLeaveZone(_ context.Context, sess *session) {
	z.mgr.queue(func() { sess.removeAura(silithusFavor) })
	z.leave(sess, []uint32{silithusAllianceCount, silithusHordeCount, silithusMaxField})
}

func (z *silithusPvP) worldStates() [][2]int32 {
	return [][2]int32{{int32(silithusAllianceCount), int32(z.gathered[0])}, {int32(silithusHordeCount), int32(z.gathered[1])}, {int32(silithusMaxField), int32(silithusMaxResources)}}
}

// areaTrigger is OutdoorPvPSI::HandleAreaTrigger (OutdoorPvPSI.cpp:97-161): a silithyst turn-in at the team's own camp.
func (z *silithusPvP) areaTrigger(ctx context.Context, sess *session, triggerID uint32) bool {
	if triggerID != silithusTeams[0].trigger && triggerID != silithusTeams[1].trigger {
		return false
	}
	team := effectiveTeamFor(sess.player)
	data := silithusTeams[team]
	if triggerID != data.trigger || !sess.hasAura(silithusFlag) {
		return true
	}
	z.mgr.queue(func() { sess.removeAura(silithusFlag) })
	if z.gathered[team]++; z.gathered[team] >= silithusMaxResources {
		z.teamCast(ctx, team, silithusFavor)
		z.teamRemoveAura(1-team, silithusFavor)
		z.mgr.queue(func() { z.mgr.server.sendZoneString(ctx, z.zoneIDs[0], data.textID) })
		z.controller, z.gathered = int(team), [2]uint32{}
	}
	for _, state := range z.worldStates() {
		z.sendUpdateWorldState(uint32(state[0]), uint32(state[1]))
	}
	z.mgr.queue(func() {
		sess.castSpellDirect(ctx, silithusTraces, sess.playerGUID)
		sess.rewardHonorPoints(ctx, 19)
		sess.addReputationAmount(ctx, silithusFaction, 20)
		sess.grantKillCreditMonster(ctx, data.questCredit, 0)
	})
	return true
}

// dropFlag is OutdoorPvPSI::HandleDropFlag (OutdoorPvPSI.cpp:163-234): silithyst lost away from the turn-in point leaves a mound.
func (z *silithusPvP) dropFlag(ctx context.Context, sess *session, spellID uint32) bool {
	if spellID != silithusFlag {
		return false
	}
	z.mgr.queue(func() {
		state, server := sess.player, z.mgr.server
		trigger, found, err := server.Data.AreaTrigger(silithusTeams[effectiveTeamFor(state)].trigger)
		if err != nil || !found || max(distance3D(state.X, state.Y, state.Z, trigger.X, trigger.Y, trigger.Z)-float64(state.CombatReach), 0) <= float64(5+trigger.Radius) {
			return
		}
		mound := z.mgr.newObject(ctx, outdoorObject{entry: silithusMound, mapID: state.Map, x: state.X, y: state.Y, z: state.Z, o: state.Orientation, rotation: [4]float32{0, 0, 0, 1}})
		if mound == nil {
			return
		}
		mound.InstanceID, mound.PhaseMask, mound.AnimProgress = state.InstanceID, sess.currentPlayerPhaseMask(), 255
		server.spawnDynamicGameObject(mound)
	})
	return true
}

// customSpell is OutdoorPvPSI::HandleCustomSpell (OutdoorPvPSI.cpp:236-249).
func (z *silithusPvP) customSpell(ctx context.Context, sess *session, spellID uint32, object *dynamicGameObjectState, _ bool) bool {
	if object == nil || spellID != silithusFlagObjectSpell {
		return false
	}
	z.mgr.queue(func() {
		sess.castSpellDirect(ctx, silithusFlag, sess.playerGUID)
		if object.Entry == silithusMound {
			z.mgr.server.despawnDynamicGameObjectInInstance(object.Map, object.InstanceID, object.GUID)
		}
	})
	return true
}

// sendZoneString is World::SendZoneText of a trinity_string row (World.cpp:2735-2763).
func (s *Server) sendZoneString(ctx context.Context, zoneID, textID uint32) {
	var text string
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT content_default FROM trinity_string WHERE entry = ?", textID).Scan(&text); err != nil || text == "" {
		return
	}
	packet := protocol.BuildSystemChatMessage(text)
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Zone == zoneID {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		_ = sess.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packet, true)
	}
}
