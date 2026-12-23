package world

import "context"

const (
	plaguelandsZone          uint32 = 139
	plaguelandsGraveyard     uint32 = 927
	plaguelandsAllianceCount uint32 = 2327
	plaguelandsHordeCount    uint32 = 2328
	factionHordeGeneric      uint32 = 83
	factionAllianceGeneric   uint32 = 84
)

const (
	plaguelandsEastwall = iota
	plaguelandsPlaguewood
	plaguelandsCrownGuard
	plaguelandsNorthpass
	plaguelandsTowerCount
)

type plaguelandsTowerData struct {
	banner, flag                  outdoorObject
	creditMarker                  uint32
	alliance, horde               uint32
	neutralAlliance, neutralHorde uint32
	neutral                       uint32
	textAlliance, textHorde       uint32
}

// plaguelandsTowers holds the towers in capture point order (OutdoorPvPEP.cpp:43-57). Plaguewood shows its Horde challenge as neutral.
var plaguelandsTowers = [plaguelandsTowerCount]plaguelandsTowerData{
	{outdoorObject{182097, 0, 2574.51, -4794.89, 144.704, -1.45003, [4]float32{-0.097056, 0.095578, -0.656229, 0.742165}}, outdoorObject{182106, 0, 2569.6, -4772.93, 115.399, 2.72271, [4]float32{0, 0, 0.978148, 0.207912}}, 17690, 2354, 2356, 2359, 2360, 2361, 13631, 13636},
	{outdoorObject{182098, 0, 2962.71, -3042.31, 154.789, 2.08426, [4]float32{-0.074807, -0.113837, 0.855928, 0.49883}}, outdoorObject{182106, 0, 2992.63, -3022.95, 125.593, 3.03687, [4]float32{0, 0, 0.99863, 0.052336}}, 17698, 2370, 2371, 2366, 2353, 2353, 13629, 13634},
	{outdoorObject{182096, 0, 1860.85, -3731.23, 196.716, -2.53214, [4]float32{0.033967, -0.131914, 0.944741, -0.298177}}, outdoorObject{182106, 0, 1838.42, -3703.56, 167.713, 0.890118, [4]float32{0, 0, 0.430511, 0.902585}}, 17689, 2378, 2379, 2374, 2375, 2355, 13632, 13633},
	{outdoorObject{181899, 0, 3181.08, -4379.36, 174.123, -2.03472, [4]float32{-0.065392, 0.119494, -0.842275, 0.521553}}, outdoorObject{182106, 0, 3148.17, -4365.51, 145.029, 1.53589, [4]float32{0, 0, 0.694658, 0.71934}}, 17696, 2372, 2373, 2362, 2363, 2352, 13630, 13635},
}

var plaguelandsShrine = outdoorObject{181682, 0, 3167.72, -4355.91, 138.785, 1.69297, [4]float32{0, 0, 0.748956, 0.66262}}

// plaguelandsBuffs is indexed by team, then by towers held minus one.
var plaguelandsBuffs = [2][4]uint32{{11413, 11414, 11415, 1386}, {30880, 30683, 30682, 29520}}

// plaguelandsPvP is OutdoorPvPEP. The sides hold the team that last took each tower's reward, -1 for none.
type plaguelandsPvP struct {
	*outdoorPvP
	towers                                                 [2]uint32
	squadSide, shrineSide, graveyardSide, flightMasterSide int
	squad                                                  []outdoorCreature
	shrine                                                 *dynamicGameObjectState
	flightMaster                                           *outdoorCreature
}

type plaguelandsTower struct {
	*capturePoint
	zone *plaguelandsPvP
	data *plaguelandsTowerData
	flag *dynamicGameObjectState
}

func newPlaguelandsPvP(mgr *outdoorPvPManager) outdoorPvPZone {
	return &plaguelandsPvP{outdoorPvP: newOutdoorPvP(mgr, plaguelandsZone, 2017, 2057), squadSide: -1, shrineSide: -1, graveyardSide: -1, flightMasterSide: -1}
}

func (z *plaguelandsPvP) setup(ctx context.Context) bool {
	for i := range plaguelandsTowers {
		data := &plaguelandsTowers[i]
		z.points = append(z.points, &plaguelandsTower{capturePoint: z.mgr.newCapturePoint(ctx, data.banner), zone: z, data: data, flag: z.addObject(ctx, data.flag)})
	}
	return true
}

func (z *plaguelandsPvP) playerEnterZone(ctx context.Context, sess *session) {
	team := effectiveTeamFor(sess.player)
	if held := z.towers[team]; held != 0 {
		z.mgr.queue(func() { sess.castSpellDirect(ctx, plaguelandsBuffs[team][held-1], sess.playerGUID) })
	}
	z.enter(sess)
}

func (z *plaguelandsPvP) playerLeaveZone(_ context.Context, sess *session) {
	team := effectiveTeamFor(sess.player)
	z.mgr.queue(func() {
		for _, buff := range plaguelandsBuffs[team] {
			sess.removeAura(buff)
		}
	})
	cleared := []uint32{plaguelandsAllianceCount, plaguelandsHordeCount}
	for _, i := range [plaguelandsTowerCount]int{plaguelandsEastwall, plaguelandsPlaguewood, plaguelandsNorthpass, plaguelandsCrownGuard} {
		data := &plaguelandsTowers[i]
		cleared = append(cleared, data.alliance, data.horde, data.neutral, data.neutralAlliance, data.neutralHorde)
	}
	z.leave(sess, cleared)
}

// update is OutdoorPvPEP::Update (OutdoorPvPEP.cpp:539-558), which reports and buffs the running count after every tower.
func (z *plaguelandsPvP) update(ctx context.Context, diff uint32, present [][]outdoorPvPVisitor) bool {
	changed := z.updatePoints(ctx, diff, present)
	if changed {
		z.towers = [2]uint32{}
		for _, i := range [plaguelandsTowerCount]int{plaguelandsEastwall, plaguelandsNorthpass, plaguelandsPlaguewood, plaguelandsCrownGuard} {
			switch z.points[i].base().state {
			case objectiveAlliance:
				z.towers[0]++
			case objectiveHorde:
				z.towers[1]++
			}
			z.sendUpdateWorldState(plaguelandsAllianceCount, z.towers[0])
			z.sendUpdateWorldState(plaguelandsHordeCount, z.towers[1])
			z.buffTeams(ctx)
		}
	}
	if z.flightMaster != nil && len(z.players[0])+len(z.players[1]) != 0 {
		z.mgr.keepCreature(ctx, z.flightMaster)
	}
	return changed
}

func (z *plaguelandsPvP) buffTeams(ctx context.Context) {
	for team, held := range z.towers {
		z.mgr.each(z.players[team], func(sess *session) {
			for _, buff := range plaguelandsBuffs[team] {
				sess.removeAura(buff)
			}
			if held != 0 {
				sess.castSpellDirect(ctx, plaguelandsBuffs[team][held-1], sess.playerGUID)
			}
		})
	}
}

func (z *plaguelandsPvP) worldStates() [][2]int32 {
	states := [][2]int32{{int32(plaguelandsAllianceCount), int32(z.towers[0])}, {int32(plaguelandsHordeCount), int32(z.towers[1])}}
	for _, point := range z.points {
		states = append(states, point.worldStates()...)
	}
	return states
}

// summonSquad is SummonSupportUnitAtNorthpassTower (OutdoorPvPEP.cpp:165-183): a commander and four soldiers, not replaced until the other side takes Eastwall.
func (z *plaguelandsPvP) summonSquad(ctx context.Context, team int) {
	if z.squadSide == team {
		return
	}
	z.squadSide = team
	for _, creature := range z.squad {
		z.mgr.removeCreature(ctx, creature)
	}
	commander, soldier := uint32(17635), uint32(17647)
	if team == 1 {
		commander, soldier = 17995, 17996
	}
	z.squad = []outdoorCreature{
		{entry: commander, x: 3167.61, y: -4352.09, z: 138.2, o: 4.5811},
		{entry: soldier, x: 3172.74, y: -4352.99, z: 139.14, o: 4.9873},
		{entry: soldier, x: 3165.89, y: -4354.46, z: 138.67, o: 3.7244},
		{entry: soldier, x: 3164.65, y: -4350.26, z: 138.22, o: 2.4794},
		{entry: soldier, x: 3169.91, y: -4349.68, z: 138.37, o: 0.7444},
	}
	for i := range z.squad {
		z.mgr.spawnCreature(ctx, &z.squad[i])
	}
}

// summonShrine is OPvPCapturePointEP_NPT::SummonGO (OutdoorPvPEP.cpp:273-288).
func (z *plaguelandsPvP) summonShrine(ctx context.Context, team int) {
	if z.shrineSide == team {
		return
	}
	z.shrineSide = team
	if z.shrine = z.replaceObject(ctx, z.shrine, plaguelandsShrine); z.shrine != nil {
		z.shrine.Faction = [2]uint32{factionAllianceGeneric, factionHordeGeneric}[team]
	}
}

func (z *plaguelandsPvP) dropShrine() {
	z.shrineSide = -1
	z.removeObject(z.shrine)
	z.shrine = nil
}

// linkGraveyard is OPvPCapturePointEP_CGT::LinkGraveyard (OutdoorPvPEP.cpp:368-376); it leaves a link the other faction holds.
func (z *plaguelandsPvP) linkGraveyard(ctx context.Context, team int) {
	if z.graveyardSide == team {
		return
	}
	z.graveyardSide = team
	faction := [2]uint32{teamAlliance, teamHorde}[team]
	z.mgr.server.removeGraveyardLink(ctx, plaguelandsGraveyard, plaguelandsZone, faction)
	z.mgr.server.addGraveyardLink(ctx, plaguelandsGraveyard, plaguelandsZone, faction)
}

// summonFlightMaster is OPvPCapturePointEP_PWT::SummonFlightMaster (OutdoorPvPEP.cpp:467-516).
func (z *plaguelandsPvP) summonFlightMaster(ctx context.Context, team int) {
	if z.flightMasterSide == team {
		return
	}
	z.dropFlightMaster(ctx)
	z.flightMasterSide, z.flightMaster = team, &outdoorCreature{entry: 17209, x: 2987.5, y: -3049.11, z: 120.126, o: 5.75959}
}

func (z *plaguelandsPvP) dropFlightMaster(ctx context.Context) {
	z.flightMasterSide = -1
	if z.flightMaster != nil {
		z.mgr.removeCreature(ctx, *z.flightMaster)
		z.flightMaster = nil
	}
}

// changeState is the ChangeState of the four towers, which differ in the reward a side gets (OutdoorPvPEP.cpp:94-145, 192-253, 297-348, 386-447).
func (t *plaguelandsTower) changeState(ctx context.Context) {
	z, artKit := t.zone, uint8(21)
	switch t.state {
	case objectiveAlliance, objectiveHorde:
		team, textID := 0, t.data.textAlliance
		artKit = 2
		if t.state == objectiveHorde {
			team, textID, artKit = 1, t.data.textHorde, 1
		}
		switch t.data {
		case &plaguelandsTowers[plaguelandsEastwall]:
			z.summonSquad(ctx, team)
		case &plaguelandsTowers[plaguelandsPlaguewood]:
			z.summonFlightMaster(ctx, team)
		case &plaguelandsTowers[plaguelandsCrownGuard]:
			z.linkGraveyard(ctx, team)
		case &plaguelandsTowers[plaguelandsNorthpass]:
			z.summonShrine(ctx, team)
		}
		z.sendDefenseMessage(ctx, plaguelandsZone, textID)
	case objectiveNeutral, objectiveAllianceHordeChallenge, objectiveHordeAllianceChallenge:
		switch t.data {
		case &plaguelandsTowers[plaguelandsPlaguewood]:
			z.dropFlightMaster(ctx)
		case &plaguelandsTowers[plaguelandsNorthpass]:
			z.dropShrine()
		}
	}
	z.mgr.setArtKit(t.object, artKit)
	z.mgr.setArtKit(t.flag, artKit)
	for _, state := range t.worldStates() {
		z.sendUpdateWorldState(uint32(state[0]), uint32(state[1]))
	}
	t.objectiveComplete(ctx, t.data.creditMarker)
}

func (t *plaguelandsTower) worldStates() [][2]int32 {
	states := [][2]int32{{int32(t.data.alliance)}, {int32(t.data.horde)}, {int32(t.data.neutralAlliance)}, {int32(t.data.neutralHorde)}, {int32(t.data.neutral)}}
	index := 4
	switch t.state {
	case objectiveAlliance:
		index = 0
	case objectiveHorde:
		index = 1
	case objectiveNeutralAllianceChallenge, objectiveHordeAllianceChallenge:
		index = 2
	case objectiveNeutralHordeChallenge, objectiveAllianceHordeChallenge:
		index = 3
	}
	states[index][1] = 1
	return states
}
