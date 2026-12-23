package world

import "context"

const (
	hellfireAllianceKillReward uint32 = 32155
	hellfireHordeKillReward    uint32 = 32158
	hellfireAllianceBuff       uint32 = 32071
	hellfireHordeBuff          uint32 = 32049
	hellfireShowAllianceCount  uint32 = 0x9ba
	hellfireShowHordeCount     uint32 = 0x9b9
	hellfireHordeCount         uint32 = 0x9ae
	hellfireAllianceCount      uint32 = 0x9ac
)

type hellfireTowerData struct {
	banner, flag                               outdoorObject
	creditMarker                               uint32
	mapNeutral, mapAlliance, mapHorde          uint32
	flagKitAlliance, flagKitHorde, flagKitNone uint8
	textAlliance, textHorde                    uint32
}

// hellfireTowers holds Broken Hill, the Overlook and the Stadium (OutdoorPvPHP.cpp:26-54).
var hellfireTowers = [3]hellfireTowerData{
	{outdoorObject{182175, 530, -471.462, 3451.09, 34.6432, 0.174533, [4]float32{0, 0, 0.087156, 0.996195}}, outdoorObject{183514, 530, -467.078, 3528.17, 64.7121, 3.14159, [4]float32{0, 0, 1, 0}}, 19032, 0x9b5, 0x9b3, 0x9b4, 65, 64, 66, 14845, 14846},
	{outdoorObject{182174, 530, -184.889, 3476.93, 38.2050, -0.017453, [4]float32{0, 0, 0.008727, -0.999962}}, outdoorObject{182525, 530, -187.887, 3459.38, 60.0403, -3.12414, [4]float32{0, 0, 0.999962, -0.008727}}, 19028, 0x9b2, 0x9b0, 0x9b1, 62, 61, 63, 14841, 14842},
	{outdoorObject{182173, 530, -290.016, 3702.42, 56.6729, 0.034907, [4]float32{0, 0, 0.017452, 0.999848}}, outdoorObject{183515, 530, -289.610, 3696.83, 75.9447, 3.12414, [4]float32{0, 0, 0.999962, 0.008727}}, 19029, 0x9a8, 0x9a7, 0x9a6, 67, 68, 69, 14843, 14844},
}

// hellfirePvP is OutdoorPvPHP; towers counts the towers each team holds.
type hellfirePvP struct {
	*outdoorPvP
	towers [2]uint32
}

type hellfireTower struct {
	*capturePoint
	zone *hellfirePvP
	data *hellfireTowerData
	flag *dynamicGameObjectState
}

func newHellfirePvP(mgr *outdoorPvPManager) outdoorPvPZone {
	return &hellfirePvP{outdoorPvP: newOutdoorPvP(mgr, 3483, 3563, 3562, 3713, 3714, 3836)}
}

func (z *hellfirePvP) setup(ctx context.Context) bool {
	for i := range hellfireTowers {
		data := &hellfireTowers[i]
		z.points = append(z.points, &hellfireTower{capturePoint: z.mgr.newCapturePoint(ctx, data.banner), zone: z, data: data, flag: z.mgr.spawnObject(ctx, data.flag)})
	}
	return true
}

func hellfireBuff(team uint32) uint32 {
	if team == 0 {
		return hellfireAllianceBuff
	}
	return hellfireHordeBuff
}

func (z *hellfirePvP) playerEnterZone(ctx context.Context, sess *session) {
	if team := effectiveTeamFor(sess.player); z.towers[team] >= 3 {
		z.mgr.queue(func() { sess.castSpellDirect(ctx, hellfireBuff(team), sess.playerGUID) })
	}
	z.enter(sess)
}

func (z *hellfirePvP) playerLeaveZone(_ context.Context, sess *session) {
	buff := hellfireBuff(effectiveTeamFor(sess.player))
	z.mgr.queue(func() { sess.removeAura(buff) })
	cleared := []uint32{hellfireShowAllianceCount, hellfireShowHordeCount, hellfireHordeCount, hellfireAllianceCount}
	for i := range hellfireTowers {
		cleared = append(cleared, hellfireTowers[i].mapNeutral, hellfireTowers[i].mapAlliance, hellfireTowers[i].mapHorde)
	}
	z.leave(sess, cleared)
}

func (z *hellfirePvP) update(ctx context.Context, diff uint32, present [][]outdoorPvPVisitor) bool {
	if !z.updatePoints(ctx, diff, present) {
		return false
	}
	switch {
	case z.towers[0] == 3:
		z.teamCast(ctx, 0, hellfireAllianceBuff)
		z.teamRemoveAura(1, hellfireHordeBuff)
	case z.towers[1] == 3:
		z.teamCast(ctx, 1, hellfireHordeBuff)
		z.teamRemoveAura(0, hellfireAllianceBuff)
	default:
		z.teamRemoveAura(0, hellfireAllianceBuff)
		z.teamRemoveAura(1, hellfireHordeBuff)
	}
	z.sendUpdateWorldState(hellfireAllianceCount, z.towers[0])
	z.sendUpdateWorldState(hellfireHordeCount, z.towers[1])
	return true
}

func (z *hellfirePvP) worldStates() [][2]int32 {
	states := [][2]int32{{int32(hellfireShowAllianceCount), 1}, {int32(hellfireShowHordeCount), 1}, {int32(hellfireAllianceCount), int32(z.towers[0])}, {int32(hellfireHordeCount), int32(z.towers[1])}}
	for _, point := range z.points {
		states = append(states, point.worldStates()...)
	}
	return states
}

func (z *hellfirePvP) playerKill(ctx context.Context, killer, victim *session) {
	team := effectiveTeamFor(killer.player)
	if team == effectiveTeamFor(victim.player) {
		return
	}
	reward := hellfireAllianceKillReward
	if team != 0 {
		reward = hellfireHordeKillReward
	}
	z.mgr.queue(func() { killer.castSpellDirect(ctx, reward, killer.playerGUID) })
}

// mapField is the map icon a state shows.
func (t *hellfireTower) mapField(state objectiveState) uint32 {
	switch state {
	case objectiveAlliance, objectiveAllianceHordeChallenge:
		return t.data.mapAlliance
	case objectiveHorde, objectiveHordeAllianceChallenge:
		return t.data.mapHorde
	}
	return t.data.mapNeutral
}

// changeState is OPvPCapturePointHP::ChangeState (OutdoorPvPHP.cpp:155-276).
func (t *hellfireTower) changeState(ctx context.Context) {
	z := t.zone
	switch {
	case t.oldState == objectiveAlliance && z.towers[0] > 0:
		z.towers[0]--
	case t.oldState == objectiveHorde && z.towers[1] > 0:
		z.towers[1]--
	}
	z.sendUpdateWorldState(t.mapField(t.oldState), 0)
	switch t.state {
	case objectiveAlliance:
		z.towers[0] = min(z.towers[0]+1, 3)
		z.sendDefenseMessage(ctx, z.zoneIDs[0], t.data.textAlliance)
	case objectiveHorde:
		z.towers[1] = min(z.towers[1]+1, 3)
		z.sendDefenseMessage(ctx, z.zoneIDs[0], t.data.textHorde)
	}
	field, bannerKit, flagKit := t.mapField(t.state), uint8(21), t.data.flagKitNone
	switch field {
	case t.data.mapAlliance:
		bannerKit, flagKit = 2, t.data.flagKitAlliance
	case t.data.mapHorde:
		bannerKit, flagKit = 1, t.data.flagKitHorde
	}
	z.mgr.setArtKit(t.object, bannerKit)
	z.mgr.setArtKit(t.flag, flagKit)
	z.sendUpdateWorldState(field, 1)
	t.objectiveComplete(ctx, t.data.creditMarker)
}

func (t *hellfireTower) worldStates() [][2]int32 {
	shown := t.mapField(t.state)
	states := make([][2]int32, 0, 3)
	for _, field := range []uint32{t.data.mapNeutral, t.data.mapAlliance, t.data.mapHorde} {
		value := int32(0)
		if field == shown {
			value = 1
		}
		states = append(states, [2]int32{int32(field), value})
	}
	return states
}
