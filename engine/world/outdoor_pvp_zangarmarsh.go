package world

import "context"

const (
	zangarmarshGraveyard         uint32 = 969
	zangarmarshBuff              uint32 = 33779 // Twin Spire Blessing
	zangarmarshAllianceStandard  uint32 = 32430
	zangarmarshHordeStandard     uint32 = 32431
	zangarmarshAllianceReward    uint32 = 32155
	zangarmarshHordeReward       uint32 = 32158
	zangarmarshUnknown           uint32 = 2653
	zangarmarshGraveyardNeutral  uint32 = 2647
	zangarmarshGraveyardHorde    uint32 = 2649
	zangarmarshGraveyardAlliance uint32 = 2648
	zangarmarshAllianceReady     uint32 = 2655
	zangarmarshAllianceNotReady  uint32 = 2656
	zangarmarshHordeReady        uint32 = 2658
	zangarmarshHordeNotReady     uint32 = 2657
)

type zangarmarshBeaconData struct {
	banner                         outdoorObject
	uiNeutral, uiHorde, uiAlliance uint32
	neutral, horde, alliance       uint32
	textAlliance, textHorde        uint32
}

// zangarmarshBeacons holds the west beacon, then the east one (OutdoorPvPZM.cpp:60-90).
var zangarmarshBeacons = [2]zangarmarshBeaconData{
	{outdoorObject{182522, 530, 336.466, 7340.26, 41.4984, -1.58825, [4]float32{0, 0, 0.71325, -0.700909}}, 2557, 2556, 2555, 2646, 2645, 2644, 15541, 15543},
	{outdoorObject{182523, 530, 303.243, 6841.36, 40.1245, -1.58825, [4]float32{0, 0, 0.71325, -0.700909}}, 2560, 2559, 2558, 2652, 2651, 2650, 15546, 15545},
}

// zangarmarshSide is what a team brings to the Twin Spire graveyard.
type zangarmarshSide struct {
	bannerEntry, standard, faction, textID uint32
}

var zangarmarshSides = [2]zangarmarshSide{{182527, zangarmarshAllianceStandard, teamAlliance, 15591}, {182528, zangarmarshHordeStandard, teamHorde, 15590}}

// zangarmarshPvP is OutdoorPvPZM with its graveyard point; controller holds the team with both beacons and owner the graveyard's team, -1 for none.
type zangarmarshPvP struct {
	*outdoorPvP
	towers            [2]uint32
	controller, owner int
	carrier           uint64
	scouts            [2]outdoorCreature
	banner            *dynamicGameObjectState
}

type zangarmarshBeacon struct {
	*capturePoint
	zone *zangarmarshPvP
	data *zangarmarshBeaconData
}

func newZangarmarshPvP(mgr *outdoorPvPManager) outdoorPvPZone {
	return &zangarmarshPvP{outdoorPvP: newOutdoorPvP(mgr, 3521, 3607, 3717, 3715, 3716), controller: -1, owner: -1, scouts: [2]outdoorCreature{
		{entry: 18581, mapID: 530, x: 374.395, y: 6230.08, z: 22.8351, o: 0.593412},
		{entry: 18564, mapID: 530, x: 296.625, y: 7818.4, z: 42.6294, o: 5.18363},
	}}
}

func zangarmarshBanner(entry uint32) outdoorObject {
	return outdoorObject{entry, 530, 253.54, 7083.81, 36.7728, -0.017453, [4]float32{0, 0, 0.008727, -0.999962}}
}

func (z *zangarmarshPvP) setup(ctx context.Context) bool {
	for i := range zangarmarshBeacons {
		data := &zangarmarshBeacons[i]
		z.points = append(z.points, &zangarmarshBeacon{capturePoint: z.mgr.newCapturePoint(ctx, data.banner), zone: z, data: data})
	}
	z.banner = z.addObject(ctx, zangarmarshBanner(182529))
	return true
}

func (z *zangarmarshPvP) playerEnterZone(ctx context.Context, sess *session) {
	if int(effectiveTeamFor(sess.player)) == z.owner {
		z.mgr.queue(func() { sess.castSpellDirect(ctx, zangarmarshBuff, sess.playerGUID) })
	}
	z.enter(sess)
}

func (z *zangarmarshPvP) playerLeaveZone(_ context.Context, sess *session) {
	z.mgr.queue(func() {
		sess.removeAura(zangarmarshBuff)
		sess.removeAura(zangarmarshAllianceStandard)
		sess.removeAura(zangarmarshHordeStandard)
	})
	cleared := []uint32{zangarmarshGraveyardNeutral, zangarmarshGraveyardHorde, zangarmarshGraveyardAlliance, zangarmarshAllianceReady, zangarmarshAllianceNotReady, zangarmarshHordeReady, zangarmarshHordeNotReady}
	for i := range zangarmarshBeacons {
		data := &zangarmarshBeacons[i]
		cleared = append(cleared, data.uiNeutral, data.uiHorde, data.uiAlliance, data.neutral, data.horde, data.alliance)
	}
	z.leave(sess, cleared)
	if !sess.logoutHook {
		z.mgr.queue(func() { sess.sendWorldState(zangarmarshUnknown, 1) })
	}
}

func (z *zangarmarshPvP) update(ctx context.Context, diff uint32, present [][]outdoorPvPVisitor) bool {
	if len(z.players[0])+len(z.players[1]) != 0 {
		for i := range z.scouts {
			z.mgr.keepCreature(ctx, &z.scouts[i])
		}
	}
	if !z.updatePoints(ctx, diff, present) {
		return false
	}
	switch {
	case z.towers[0] == 2:
		z.setController(0)
	case z.towers[1] == 2:
		z.setController(1)
	default:
		z.setController(-1)
	}
	return true
}

// setController is OPvPCapturePointZM_Graveyard::SetBeaconState (OutdoorPvPZM.cpp:326-377).
func (z *zangarmarshPvP) setController(team int) {
	if z.controller == team {
		return
	}
	z.controller = team
	if team >= 0 && z.owner == team {
		return
	}
	if team < 0 && z.owner < 0 && z.carrier != 0 {
		z.mgr.each(map[uint64]struct{}{z.carrier: {}}, func(sess *session) {
			sess.removeAura(zangarmarshAllianceStandard)
			sess.removeAura(zangarmarshHordeStandard)
		})
		z.carrier = 0
	}
	z.sendGraveyardStates()
}

func (z *zangarmarshPvP) graveyardStates() [][2]int32 {
	flag := func(shown bool) int32 {
		if shown {
			return 1
		}
		return 0
	}
	return [][2]int32{
		{int32(zangarmarshGraveyardNeutral), flag(z.owner < 0)},
		{int32(zangarmarshGraveyardHorde), flag(z.owner == 1)},
		{int32(zangarmarshGraveyardAlliance), flag(z.owner == 0)},
		{int32(zangarmarshAllianceReady), flag(z.controller == 0)},
		{int32(zangarmarshAllianceNotReady), flag(z.controller != 0)},
		{int32(zangarmarshHordeReady), flag(z.controller == 1)},
		{int32(zangarmarshHordeNotReady), flag(z.controller != 1)},
	}
}

func (z *zangarmarshPvP) sendGraveyardStates() {
	for _, state := range z.graveyardStates() {
		z.sendUpdateWorldState(uint32(state[0]), uint32(state[1]))
	}
}

// worldStates lists the graveyard first: its point has spawn id 0 in the ordered point map.
func (z *zangarmarshPvP) worldStates() [][2]int32 {
	states := append([][2]int32{{int32(zangarmarshUnknown), 1}}, z.graveyardStates()...)
	for _, point := range z.points {
		states = append(states, point.worldStates()...)
	}
	return states
}

func (z *zangarmarshPvP) playerKill(ctx context.Context, killer, victim *session) {
	team := effectiveTeamFor(killer.player)
	if team == effectiveTeamFor(victim.player) {
		return
	}
	reward := zangarmarshAllianceReward
	if team != 0 {
		reward = zangarmarshHordeReward
	}
	z.mgr.queue(func() { killer.castSpellDirect(ctx, reward, killer.playerGUID) })
}

// openObject is OPvPCapturePointZM_Graveyard::HandleOpenGo (OutdoorPvPZM.cpp:245-278): a carried battle standard takes the graveyard.
func (z *zangarmarshPvP) openObject(ctx context.Context, sess *session, guid uint64) bool {
	if !z.outdoorPvP.openObject(ctx, sess, guid) {
		return false
	}
	for team := range zangarmarshSides {
		side := &zangarmarshSides[team]
		if z.owner == team || !sess.hasAura(side.standard) {
			continue
		}
		z.owner = team
		z.banner = z.replaceObject(ctx, z.banner, zangarmarshBanner(side.bannerEntry))
		z.mgr.server.removeGraveyardLink(ctx, zangarmarshGraveyard, z.zoneIDs[0], zangarmarshSides[1-team].faction)
		z.mgr.server.addGraveyardLink(ctx, zangarmarshGraveyard, z.zoneIDs[0], side.faction)
		z.teamCast(ctx, uint32(team), zangarmarshBuff)
		z.teamRemoveAura(uint32(1-team), zangarmarshBuff)
		z.mgr.queue(func() { sess.removeAura(side.standard) })
		z.sendDefenseMessage(ctx, z.zoneIDs[0], side.textID)
		break
	}
	z.sendGraveyardStates()
	return true
}

// scout is the team whose field scout has the GUID, -1 for any other creature.
func (z *zangarmarshPvP) scout(creatureGUID uint64) int {
	for team := range z.scouts {
		if creatureGUID != 0 && z.scouts[team].guid == creatureGUID {
			return team
		}
	}
	return -1
}

func (z *zangarmarshPvP) canTalkTo(sess *session, creatureGUID uint64) bool {
	team := z.scout(creatureGUID)
	return team >= 0 && team == int(effectiveTeamFor(sess.player)) && z.controller == team && z.carrier == 0 && z.owner != team
}

// gossipOption is OPvPCapturePointZM_Graveyard::HandleGossipOption (OutdoorPvPZM.cpp:393-419): the scout hands out the battle standard.
func (z *zangarmarshPvP) gossipOption(ctx context.Context, sess *session, creatureGUID uint64) bool {
	team := z.scout(creatureGUID)
	if team < 0 {
		return false
	}
	if z.carrier != 0 {
		return true
	}
	z.carrier = sess.playerGUID
	z.mgr.queue(func() {
		if motion := z.mgr.server.findCreatureMotion(530, 0, creatureGUID); motion != nil {
			z.mgr.server.castCreatureSpellTriggered(ctx, motion, zangarmarshSides[team].standard, sess.playerGUID)
		}
	})
	z.sendGraveyardStates()
	z.mgr.queue(func() { sess.sendGossipComplete() })
	return true
}

func (z *zangarmarshPvP) dropFlag(_ context.Context, _ *session, spellID uint32) bool {
	if spellID != zangarmarshAllianceStandard && spellID != zangarmarshHordeStandard {
		return false
	}
	z.carrier = 0
	return true
}

// changeState is OPvPCapturePointZM_Beacon::ChangeState (OutdoorPvPZM.cpp:118-171).
func (b *zangarmarshBeacon) changeState(ctx context.Context) {
	z := b.zone
	switch {
	case b.oldState == objectiveAlliance && z.towers[0] > 0:
		z.towers[0]--
	case b.oldState == objectiveHorde && z.towers[1] > 0:
		z.towers[1]--
	}
	switch b.state {
	case objectiveAlliance:
		z.towers[0] = min(z.towers[0]+1, 2)
		z.sendDefenseMessage(ctx, z.zoneIDs[0], b.data.textAlliance)
	case objectiveHorde:
		z.towers[1] = min(z.towers[1]+1, 2)
		z.sendDefenseMessage(ctx, z.zoneIDs[0], b.data.textHorde)
	}
	for _, state := range b.worldStates() {
		z.sendUpdateWorldState(uint32(state[0]), uint32(state[1]))
	}
}

func (b *zangarmarshBeacon) worldStates() [][2]int32 {
	neutral, horde, alliance := int32(1), int32(0), int32(0)
	switch b.state {
	case objectiveAlliance:
		neutral, alliance = 0, 1
	case objectiveHorde:
		neutral, horde = 0, 1
	}
	return [][2]int32{{int32(b.data.uiNeutral), neutral}, {int32(b.data.neutral), neutral}, {int32(b.data.uiAlliance), alliance}, {int32(b.data.alliance), alliance}, {int32(b.data.uiHorde), horde}, {int32(b.data.horde), horde}}
}
