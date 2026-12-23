package world

import (
	"context"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	nagrandZone               uint32 = 3518
	nagrandGraveyard          uint32 = 993
	nagrandCreditMarker       uint32 = 24867
	nagrandAllianceToken      uint32 = 33005
	nagrandHordeToken         uint32 = 33004
	nagrandBuff               uint32 = 33795 // Strength of the Halaani
	nagrandBomb               uint32 = 24538
	nagrandBombCount          uint32 = 10
	nagrandGuardCount         uint32 = 15
	nagrandVendorCount               = 5
	nagrandRespawnTime        uint32 = 3600000
	nagrandTakenAlliance      uint32 = 15018
	nagrandTakenHorde         uint32 = 15019
	nagrandHordeGuardsShow    uint32 = 2503
	nagrandAllianceGuardsShow uint32 = 2502
	nagrandGuardsMax          uint32 = 2493
	nagrandGuardsLeft         uint32 = 2491
)

// The WyvernStates and HalaaStates bits (OutdoorPvPNA.h:141-156).
const (
	wyvernNeutralHorde uint32 = 1 << iota
	wyvernNeutralAlliance
	wyvernHorde
	wyvernAlliance
)

const (
	halaaNeutral uint32 = 1 << iota
	halaaNeutralAlliance
	halaaAlliance
	halaaNeutralHorde
	halaaHorde
)

type nagrandField struct{ field, bit uint32 }

// nagrandRoostFields holds each roost's map states, south, west, north, east.
var nagrandRoostFields = [4][4]nagrandField{
	{{2760, wyvernNeutralHorde}, {2670, wyvernNeutralAlliance}, {2668, wyvernHorde}, {2669, wyvernAlliance}},
	{{2761, wyvernNeutralHorde}, {2667, wyvernNeutralAlliance}, {2665, wyvernHorde}, {2666, wyvernAlliance}},
	{{2762, wyvernNeutralHorde}, {2662, wyvernNeutralAlliance}, {2663, wyvernHorde}, {2664, wyvernAlliance}},
	{{2763, wyvernNeutralHorde}, {2659, wyvernNeutralAlliance}, {2660, wyvernHorde}, {2661, wyvernAlliance}},
}

var nagrandHalaaFields = [5]nagrandField{{2671, halaaNeutral}, {2676, halaaNeutralAlliance}, {2677, halaaNeutralHorde}, {2672, halaaHorde}, {2673, halaaAlliance}}

// nagrandFlySpells maps a wyvern roost's spell to its bombing run (OutdoorPvPNA.cpp:36-37).
var nagrandFlySpells = map[uint32][2]uint32{32059: {103, 104}, 32068: {105, 106}, 32075: {107, 108}, 32081: {109, 110}}

// nagrandObjects is indexed by the controlling team, then by roost, bomb wagon and destroyed roost of the south, west, north and east (OutdoorPvPNA.cpp:40-75).
var nagrandObjects = [2][12]outdoorObject{
	{
		{182301, 530, -1815.8, 8036.51, -26.2354, -2.89725, [4]float32{0, 0, 0.992546, -0.121869}},
		{182302, 530, -1507.95, 8132.1, -19.5585, -1.3439, [4]float32{0, 0, 0.622515, -0.782608}},
		{182303, 530, -1384.52, 7779.33, -11.1663, -0.575959, [4]float32{0, 0, 0.284015, -0.95882}},
		{182304, 530, -1650.11, 7732.56, -15.4505, -2.80998, [4]float32{0, 0, 0.986286, -0.165048}},
		{182305, 530, -1825.4022, 8039.2602, -26.08, -2.89725, [4]float32{0, 0, 0.992546, -0.121869}},
		{182306, 530, -1515.37, 8136.91, -20.42, -1.3439, [4]float32{0, 0, 0.622515, -0.782608}},
		{182307, 530, -1377.95, 7773.44, -10.31, -0.575959, [4]float32{0, 0, 0.284015, -0.95882}},
		{182308, 530, -1659.87, 7733.15, -15.75, -2.80998, [4]float32{0, 0, 0.986286, -0.165048}},
		{182297, 530, -1815.8, 8036.51, -26.2354, -2.89725, [4]float32{0, 0, 0.992546, -0.121869}},
		{182298, 530, -1507.95, 8132.1, -19.5585, -1.3439, [4]float32{0, 0, 0.622515, -0.782608}},
		{182299, 530, -1384.52, 7779.33, -11.1663, -0.575959, [4]float32{0, 0, 0.284015, -0.95882}},
		{182300, 530, -1650.11, 7732.56, -15.4505, -2.80998, [4]float32{0, 0, 0.986286, -0.165048}},
	},
	{
		{182267, 530, -1815.8, 8036.51, -26.2354, -2.89725, [4]float32{0, 0, 0.992546, -0.121869}},
		{182280, 530, -1507.95, 8132.1, -19.5585, -1.3439, [4]float32{0, 0, 0.622515, -0.782608}},
		{182281, 530, -1384.52, 7779.33, -11.1663, -0.575959, [4]float32{0, 0, 0.284015, -0.95882}},
		{182282, 530, -1650.11, 7732.56, -15.4505, -2.80998, [4]float32{0, 0, 0.986286, -0.165048}},
		{182222, 530, -1825.4022, 8039.2602, -26.08, -2.89725, [4]float32{0, 0, 0.992546, -0.121869}},
		{182272, 530, -1515.37, 8136.91, -20.42, -1.3439, [4]float32{0, 0, 0.622515, -0.782608}},
		{182273, 530, -1377.95, 7773.44, -10.31, -0.575959, [4]float32{0, 0, 0.284015, -0.95882}},
		{182274, 530, -1659.87, 7733.15, -15.75, -2.80998, [4]float32{0, 0, 0.986286, -0.165048}},
		{182266, 530, -1815.8, 8036.51, -26.2354, -2.89725, [4]float32{0, 0, 0.992546, -0.121869}},
		{182275, 530, -1507.95, 8132.1, -19.5585, -1.3439, [4]float32{0, 0, 0.622515, -0.782608}},
		{182276, 530, -1384.52, 7779.33, -11.1663, -0.575959, [4]float32{0, 0, 0.284015, -0.95882}},
		{182277, 530, -1650.11, 7732.56, -15.4505, -2.80998, [4]float32{0, 0, 0.986286, -0.165048}},
	},
}

// nagrandCreatures is indexed by the controlling team; the guards follow the five vendors (OutdoorPvPNA.cpp:77-123).
var nagrandCreatures = [2][20]outdoorCreature{
	{
		{entry: 18817, mapID: 530, x: -1591.18, y: 8020.39, z: -22.2042, o: 4.59022},
		{entry: 18822, mapID: 530, x: -1588, y: 8019, z: -22.2042, o: 4.06662},
		{entry: 21485, mapID: 530, x: -1521.93, y: 7927.37, z: -20.2299, o: 3.24631},
		{entry: 21487, mapID: 530, x: -1540.33, y: 7971.95, z: -20.7186, o: 3.07178},
		{entry: 21488, mapID: 530, x: -1570.01, y: 7993.8, z: -22.4505, o: 5.02655},
		{entry: 18256, mapID: 530, x: -1654.06, y: 8000.46, z: -26.59, o: 3.37},
		{entry: 18256, mapID: 530, x: -1487.18, y: 7899.1, z: -19.53, o: 0.954},
		{entry: 18256, mapID: 530, x: -1480.88, y: 7908.79, z: -19.19, o: 4.485},
		{entry: 18256, mapID: 530, x: -1540.56, y: 7995.44, z: -20.45, o: 0.947},
		{entry: 18256, mapID: 530, x: -1546.95, y: 8000.85, z: -20.72, o: 6.035},
		{entry: 18256, mapID: 530, x: -1595.31, y: 7860.53, z: -21.51, o: 3.747},
		{entry: 18256, mapID: 530, x: -1642.31, y: 7995.59, z: -25.8, o: 3.317},
		{entry: 18256, mapID: 530, x: -1545.46, y: 7995.35, z: -20.63, o: 1.094},
		{entry: 18256, mapID: 530, x: -1487.58, y: 7907.99, z: -19.27, o: 5.567},
		{entry: 18256, mapID: 530, x: -1651.54, y: 7988.56, z: -26.5289, o: 2.98451},
		{entry: 18256, mapID: 530, x: -1602.46, y: 7866.43, z: -22.1177, o: 4.74729},
		{entry: 18256, mapID: 530, x: -1591.22, y: 7875.29, z: -22.3536, o: 4.34587},
		{entry: 18256, mapID: 530, x: -1603.75, y: 8000.36, z: -24.18, o: 4.516},
		{entry: 18256, mapID: 530, x: -1585.73, y: 7994.68, z: -23.29, o: 4.439},
		{entry: 18256, mapID: 530, x: -1595.5, y: 7991.27, z: -23.53, o: 4.738},
	},
	{
		{entry: 18816, mapID: 530, x: -1523.92, y: 7951.76, z: -17.6942, o: 3.51172},
		{entry: 18821, mapID: 530, x: -1527.75, y: 7952.46, z: -17.6948, o: 3.99317},
		{entry: 21474, mapID: 530, x: -1520.14, y: 7927.11, z: -20.2527, o: 3.39389},
		{entry: 21484, mapID: 530, x: -1524.84, y: 7930.34, z: -20.182, o: 3.6405},
		{entry: 21483, mapID: 530, x: -1570.01, y: 7993.8, z: -22.4505, o: 5.02655},
		{entry: 18192, mapID: 530, x: -1654.06, y: 8000.46, z: -26.59, o: 3.37},
		{entry: 18192, mapID: 530, x: -1487.18, y: 7899.1, z: -19.53, o: 0.954},
		{entry: 18192, mapID: 530, x: -1480.88, y: 7908.79, z: -19.19, o: 4.485},
		{entry: 18192, mapID: 530, x: -1540.56, y: 7995.44, z: -20.45, o: 0.947},
		{entry: 18192, mapID: 530, x: -1546.95, y: 8000.85, z: -20.72, o: 6.035},
		{entry: 18192, mapID: 530, x: -1595.31, y: 7860.53, z: -21.51, o: 3.747},
		{entry: 18192, mapID: 530, x: -1642.31, y: 7995.59, z: -25.8, o: 3.317},
		{entry: 18192, mapID: 530, x: -1545.46, y: 7995.35, z: -20.63, o: 1.094},
		{entry: 18192, mapID: 530, x: -1487.58, y: 7907.99, z: -19.27, o: 5.567},
		{entry: 18192, mapID: 530, x: -1651.54, y: 7988.56, z: -26.5289, o: 2.98451},
		{entry: 18192, mapID: 530, x: -1602.46, y: 7866.43, z: -22.1177, o: 4.74729},
		{entry: 18192, mapID: 530, x: -1591.22, y: 7875.29, z: -22.3536, o: 4.34587},
		{entry: 18192, mapID: 530, x: -1550.6, y: 7944.45, z: -21.63, o: 3.559},
		{entry: 18192, mapID: 530, x: -1545.57, y: 7935.83, z: -21.13, o: 3.448},
		{entry: 18192, mapID: 530, x: -1550.86, y: 7937.56, z: -21.7, o: 3.801},
	},
}

// nagrandPvP is OutdoorPvPNA with its Halaa point; owner is the controlling team, -1 for none.
type nagrandPvP struct {
	*outdoorPvP
	halaa        *nagrandHalaa
	owner        int
	capturable   bool
	guardsAlive  uint32
	respawnTimer uint32
	halaaState   uint32
	roosts       [4]uint32
	placed       [12]*dynamicGameObjectState
	creatures    []outdoorCreature
}

type nagrandHalaa struct {
	*capturePoint
	zone *nagrandPvP
}

func newNagrandPvP(mgr *outdoorPvPManager) outdoorPvPZone {
	return &nagrandPvP{outdoorPvP: newOutdoorPvP(mgr, nagrandZone), owner: -1, capturable: true, halaaState: halaaNeutral, respawnTimer: nagrandRespawnTime}
}

func (z *nagrandPvP) setup(ctx context.Context) bool {
	z.halaa = &nagrandHalaa{capturePoint: z.mgr.newCapturePoint(ctx, outdoorObject{182210, 530, -1572.57, 7945.3, -22.475, 2.05949, [4]float32{0, 0, 0.857167, 0.515038}}), zone: z}
	z.points = append(z.points, z.halaa)
	return true
}

func (z *nagrandPvP) playerEnterZone(ctx context.Context, sess *session) {
	if int(effectiveTeamFor(sess.player)) == z.owner {
		z.mgr.queue(func() { sess.castSpellDirect(ctx, nagrandBuff, sess.playerGUID) })
	}
	z.enter(sess)
}

func (z *nagrandPvP) playerLeaveZone(_ context.Context, sess *session) {
	z.mgr.queue(func() { sess.removeAura(nagrandBuff) })
	var cleared []uint32
	for _, state := range z.worldStates() {
		cleared = append(cleared, uint32(state[0]))
	}
	z.leave(sess, cleared)
}

// update is OPvPCapturePointNA::Update (OutdoorPvPNA.cpp:593-630). The guards are counted outside the manager lock.
func (z *nagrandPvP) update(ctx context.Context, diff uint32, present [][]outdoorPvPVisitor) bool {
	var guards []uint64
	for i := nagrandVendorCount; i < len(z.creatures); i++ {
		guards = append(guards, z.creatures[i].guid)
	}
	z.mgr.queue(func() {
		alive := z.mgr.aliveCreatures(530, guards)
		z.mgr.apply(func() { z.advance(ctx, diff, present, alive) })
	})
	return false
}

func (z *nagrandPvP) advance(ctx context.Context, diff uint32, present [][]outdoorPvPVisitor, alive uint32) {
	alliance, horde := len(z.halaa.active[0]), len(z.halaa.active[1])
	outnumbered := z.owner == 0 && alliance > horde || z.owner == 1 && alliance < horde
	if alive != z.guardsAlive {
		z.guardsAlive = alive
		if alive == 0 {
			z.capturable = true
		}
		z.sendUpdateWorldState(nagrandGuardsLeft, alive)
	}
	if !z.capturable && !outnumbered {
		return
	}
	if z.respawnTimer < diff {
		if z.owner >= 0 {
			z.takeOver(ctx, z.owner)
		}
		z.respawnTimer = nagrandRespawnTime
	} else {
		z.respawnTimer -= diff
	}
	z.updatePoints(ctx, diff, present)
}

// takeOver is OPvPCapturePointNA::FactionTakeOver (OutdoorPvPNA.cpp:234-277).
func (z *nagrandPvP) takeOver(ctx context.Context, team int) {
	factions := [2]uint32{teamAlliance, teamHorde}
	if z.owner >= 0 {
		z.mgr.server.removeGraveyardLink(ctx, nagrandGraveyard, nagrandZone, factions[z.owner])
	}
	z.owner = team
	z.mgr.server.addGraveyardLink(ctx, nagrandGraveyard, nagrandZone, factions[team])
	textID, roost := nagrandTakenAlliance, wyvernNeutralHorde
	if team == 1 {
		textID, roost = nagrandTakenHorde, wyvernNeutralAlliance
	}
	for i, object := range z.placed {
		z.removeObject(object)
		z.placed[i] = nil
	}
	for i := range z.creatures {
		z.mgr.removeCreature(ctx, z.creatures[i])
	}
	for i := 8; i < len(z.placed); i++ {
		z.placeObject(ctx, i)
	}
	z.creatures = append([]outdoorCreature(nil), nagrandCreatures[team][:]...)
	for i := range z.creatures {
		z.mgr.spawnCreature(ctx, &z.creatures[i])
	}
	z.guardsAlive, z.capturable = nagrandGuardCount, false
	z.sendFields(z.halaaState, nagrandHalaaFields[:])
	z.roosts = [4]uint32{roost, roost, roost, roost}
	z.teamCast(ctx, uint32(team), nagrandBuff)
	z.teamRemoveAura(uint32(1-team), nagrandBuff)
	z.sendUpdateWorldState(nagrandHordeGuardsShow, uint32(team))
	z.sendUpdateWorldState(nagrandAllianceGuardsShow, uint32(1-team))
	z.sendUpdateWorldState(nagrandGuardsLeft, z.guardsAlive)
	z.sendDefenseMessage(ctx, nagrandZone, textID)
	for _, i := range [4]int{0, 2, 1, 3} {
		z.sendFields(z.roosts[i], nagrandRoostFields[i][:])
	}
}

func (z *nagrandPvP) placeObject(ctx context.Context, index int) {
	z.placed[index] = z.replaceObject(ctx, z.placed[index], nagrandObjects[z.owner][index])
}

func (z *nagrandPvP) sendFields(state uint32, fields []nagrandField) {
	for _, entry := range nagrandStates(nil, state, fields) {
		z.sendUpdateWorldState(uint32(entry[0]), uint32(entry[1]))
	}
}

func nagrandStates(states [][2]int32, state uint32, fields []nagrandField) [][2]int32 {
	for _, entry := range fields {
		shown := int32(0)
		if state&entry.bit != 0 {
			shown = 1
		}
		states = append(states, [2]int32{int32(entry.field), shown})
	}
	return states
}

func (z *nagrandPvP) worldStates() [][2]int32 {
	var horde, alliance int32
	switch z.owner {
	case 0:
		alliance = 1
	case 1:
		horde = 1
	}
	states := [][2]int32{{int32(nagrandHordeGuardsShow), horde}, {int32(nagrandAllianceGuardsShow), alliance}, {int32(nagrandGuardsMax), int32(nagrandGuardCount)}, {int32(nagrandGuardsLeft), int32(z.guardsAlive)}}
	for _, i := range [4]int{2, 0, 1, 3} {
		states = nagrandStates(states, z.roosts[i], nagrandRoostFields[i][:])
	}
	return nagrandStates(states, z.halaaState, nagrandHalaaFields[:])
}

func (z *nagrandPvP) playerKill(ctx context.Context, killer, victim *session) {
	team := effectiveTeamFor(killer.player)
	if team == effectiveTeamFor(victim.player) {
		return
	}
	token := nagrandAllianceToken
	if team != 0 {
		token = nagrandHordeToken
	}
	z.mgr.queue(func() {
		killer.grantKillCreditMonster(ctx, nagrandCreditMarker, 0)
		killer.castSpellDirect(ctx, token, killer.playerGUID)
	})
}

// openObject is OPvPCapturePointNA::HandleOpenGo (OutdoorPvPNA.cpp:471-591): a destroyed roost is rebuilt with its bomb wagon, a bomb wagon burns its roost down.
func (z *nagrandPvP) openObject(ctx context.Context, _ *session, guid uint64) bool {
	index := -1
	for i, object := range z.placed {
		if object != nil && object.GUID == guid {
			index = i
		}
	}
	if z.owner < 0 || index < 4 {
		return false
	}
	roost, wagon, destroyed := index%4, index%4+4, index%4+8
	if index == destroyed {
		z.roosts[roost] = wyvernHorde
		if z.owner == 1 {
			z.roosts[roost] = wyvernAlliance
		}
	} else {
		z.roosts[roost] = wyvernNeutralHorde
		if z.owner == 1 {
			z.roosts[roost] = wyvernNeutralAlliance
		}
	}
	z.sendFields(z.roosts[roost], nagrandRoostFields[roost][:])
	if index == destroyed {
		z.removeObject(z.placed[destroyed])
		z.placed[destroyed] = nil
		z.placeObject(ctx, roost)
		z.placeObject(ctx, wagon)
		return true
	}
	z.removeObject(z.placed[wagon])
	z.removeObject(z.placed[roost])
	z.placed[wagon], z.placed[roost] = nil, nil
	z.placeObject(ctx, destroyed)
	return true
}

// customSpell is OPvPCapturePointNA::HandleCustomSpell (OutdoorPvPNA.cpp:396-469): the bombing run with its fire bombs.
func (z *nagrandPvP) customSpell(ctx context.Context, sess *session, spellID uint32, _ *dynamicGameObjectState, _ bool) bool {
	nodes, ok := nagrandFlySpells[spellID]
	if !ok {
		return false
	}
	z.mgr.queue(func() {
		sess.startTaxiByNodes(ctx, nodes[0], nodes[1])
		sess.player.PlayerFlags |= playerFlagInPVP
		sess.setPvPFlag(true)
		sess.pvpEnd = time.Time{}
		if count := sess.addItemFittingCount(ctx, sess.playerGUID, nagrandBomb, nagrandBombCount); count != 0 {
			if res, err := sess.storeOrStackItem(ctx, sess.playerGUID, nagrandBomb, count); err == nil && res != nil && res.ItemGUID != 0 {
				_ = sess.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), buildItemPushResult(sess.playerGUID, res.ClientBag, pushResultSlot(res), nagrandBomb, count, res.InventoryCount, res.IsStack, true, false, true), true)
				_ = sess.sendInventoryItems(ctx)
			}
		}
		sess.sendPlayerUpdate()
	})
	return true
}

// changeState is OPvPCapturePointNA::ChangeState (OutdoorPvPNA.cpp:632-671).
func (h *nagrandHalaa) changeState(ctx context.Context) {
	z, artKit := h.zone, uint8(21)
	switch h.state {
	case objectiveNeutral:
		z.halaaState = halaaNeutral
	case objectiveAlliance:
		z.halaaState, artKit = halaaAlliance, 2
		z.takeOver(ctx, 0)
	case objectiveHorde:
		z.halaaState, artKit = halaaHorde, 1
		z.takeOver(ctx, 1)
	case objectiveNeutralAllianceChallenge:
		z.halaaState = halaaNeutralAlliance
	case objectiveNeutralHordeChallenge:
		z.halaaState = halaaNeutralHorde
	case objectiveAllianceHordeChallenge:
		z.halaaState, artKit = halaaNeutralAlliance, 2
	case objectiveHordeAllianceChallenge:
		z.halaaState, artKit = halaaNeutralHorde, 1
	}
	z.mgr.setArtKit(h.object, artKit)
	z.sendFields(z.halaaState, nagrandHalaaFields[:])
}

func (h *nagrandHalaa) worldStates() [][2]int32 { return nil }
