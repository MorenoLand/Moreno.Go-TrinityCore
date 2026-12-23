package world

import "context"

const (
	terokkarLockTime         uint32 = 6 * 3600 * 1000
	terokkarLockUpdate       uint32 = 15000
	terokkarBuff             uint32 = 33377 // Blessing of Auchindoun
	terokkarTowerCount              = 5
	terokkarAllianceQuest    uint32 = 11505
	terokkarHordeQuest       uint32 = 11506
	terokkarTakenAlliance    uint32 = 18285
	terokkarTakenHorde       uint32 = 18286
	terokkarLostHorde        uint32 = 18287
	terokkarLostAlliance     uint32 = 18288
	terokkarHordeCount       uint32 = 0xa3e
	terokkarAllianceCount    uint32 = 0xa3d
	terokkarShowCounts       uint32 = 0xa3c
	terokkarMinuteTens       uint32 = 0x9d0
	terokkarMinuteUnits      uint32 = 0x9ce
	terokkarHours            uint32 = 0x9cd
	terokkarLockedNeutral    uint32 = 0x9cc
	terokkarLockedByHorde    uint32 = 0xad0
	terokkarLockedByAlliance uint32 = 0xacf
)

type terokkarTowerData struct {
	banner                   outdoorObject
	neutral, horde, alliance uint32
}

// terokkarTowers holds the spirit towers, north-west to south (OutdoorPvPTF.cpp:51-73).
var terokkarTowers = [terokkarTowerCount]terokkarTowerData{
	{outdoorObject{183104, 530, -3081.65, 5335.03, 17.1853, -2.146750, [4]float32{0, 0, 0.878817, -0.477159}}, 0xa79, 0xa7a, 0xa7b},
	{outdoorObject{183411, 530, -2939.90, 4788.73, 18.9870, 2.775070, [4]float32{0, 0, 0.983255, 0.182236}}, 0xa7e, 0xa7d, 0xa7c},
	{outdoorObject{183412, 530, -3174.94, 4440.97, 16.2281, 1.867500, [4]float32{0, 0, 0.803857, 0.594823}}, 0xa82, 0xa81, 0xa80},
	{outdoorObject{183413, 530, -3603.31, 4529.15, 20.9077, 0.994838, [4]float32{0, 0, 0.477159, 0.878817}}, 0xa88, 0xa87, 0xa86},
	{outdoorObject{183414, 530, -3812.37, 4899.30, 17.7249, 0.087266, [4]float32{0, 0, 0.043619, 0.999048}}, 0xa85, 0xa84, 0xa83},
}

// terokkarPvP is OutdoorPvPTF: holding all five towers locks them for six hours.
type terokkarPvP struct {
	*outdoorPvP
	towers                        [2]uint32
	locked                        bool
	lockTimer, lockUpdate         uint32
	hours, minuteTens, minuteUnit uint32
}

type terokkarTower struct {
	*capturePoint
	zone *terokkarPvP
	data *terokkarTowerData
}

func newTerokkarPvP(mgr *outdoorPvPManager) outdoorPvPZone {
	return &terokkarPvP{outdoorPvP: newOutdoorPvP(mgr, 3519, 3791, 3789, 3792, 3790), lockTimer: terokkarLockTime, hours: 6}
}

func (z *terokkarPvP) setup(ctx context.Context) bool {
	for i := range terokkarTowers {
		data := &terokkarTowers[i]
		z.points = append(z.points, &terokkarTower{capturePoint: z.mgr.newCapturePoint(ctx, data.banner), zone: z, data: data})
	}
	return true
}

func (z *terokkarPvP) playerEnterZone(ctx context.Context, sess *session) {
	if z.towers[effectiveTeamFor(sess.player)] >= terokkarTowerCount {
		z.mgr.queue(func() { sess.castSpellDirect(ctx, terokkarBuff, sess.playerGUID) })
	}
	z.enter(sess)
}

func (z *terokkarPvP) playerLeaveZone(_ context.Context, sess *session) {
	z.mgr.queue(func() { sess.removeAura(terokkarBuff) })
	cleared := []uint32{terokkarHordeCount, terokkarAllianceCount, terokkarShowCounts, terokkarMinuteTens, terokkarMinuteUnits, terokkarHours, terokkarLockedNeutral, terokkarLockedByHorde, terokkarLockedByAlliance}
	for i := range terokkarTowers {
		cleared = append(cleared, terokkarTowers[i].neutral, terokkarTowers[i].horde, terokkarTowers[i].alliance)
	}
	z.leave(sess, cleared)
}

// update is OutdoorPvPTF::Update (OutdoorPvPTF.cpp:173-246).
func (z *terokkarPvP) update(ctx context.Context, diff uint32, present [][]outdoorPvPVisitor) bool {
	changed := z.updatePoints(ctx, diff, present)
	if changed {
		switch {
		case z.towers[0] == terokkarTowerCount:
			z.lock(ctx, 0)
		case z.towers[1] == terokkarTowerCount:
			z.lock(ctx, 1)
		default:
			z.teamRemoveAura(0, terokkarBuff)
			z.teamRemoveAura(1, terokkarBuff)
		}
		z.sendUpdateWorldState(terokkarAllianceCount, z.towers[0])
		z.sendUpdateWorldState(terokkarHordeCount, z.towers[1])
	}
	if !z.locked {
		return changed
	}
	if z.lockTimer < diff {
		z.lockTimer, z.lockUpdate, z.locked = terokkarLockTime, 0, false
		z.sendUpdateWorldState(terokkarShowCounts, 1)
		z.sendUpdateWorldState(terokkarLockedNeutral, 0)
		z.sendUpdateWorldState(terokkarLockedByHorde, 0)
		z.sendUpdateWorldState(terokkarLockedByAlliance, 0)
		return changed
	}
	if z.lockUpdate < diff {
		z.lockUpdate = terokkarLockUpdate
		minutes := z.lockTimer / 60000
		z.hours, minutes = minutes/60, minutes%60
		z.minuteTens, z.minuteUnit = minutes/10, minutes%10
		z.sendUpdateWorldState(terokkarMinuteTens, z.minuteTens)
		z.sendUpdateWorldState(terokkarMinuteUnits, z.minuteUnit)
		z.sendUpdateWorldState(terokkarHours, z.hours)
	} else {
		z.lockUpdate -= diff
	}
	z.lockTimer -= diff
	return changed
}

func (z *terokkarPvP) lock(ctx context.Context, team uint32) {
	z.teamCast(ctx, team, terokkarBuff)
	z.teamRemoveAura(1-team, terokkarBuff)
	z.locked = true
	z.sendUpdateWorldState(terokkarLockedNeutral, 0)
	z.sendUpdateWorldState(terokkarLockedByHorde, team)
	z.sendUpdateWorldState(terokkarLockedByAlliance, 1-team)
	z.sendUpdateWorldState(terokkarShowCounts, 0)
}

func (z *terokkarPvP) worldStates() [][2]int32 {
	flag := func(shown bool) int32 {
		if shown {
			return 1
		}
		return 0
	}
	states := [][2]int32{
		{int32(terokkarHordeCount), int32(z.towers[1])},
		{int32(terokkarAllianceCount), int32(z.towers[0])},
		{int32(terokkarShowCounts), flag(!z.locked)},
		{int32(terokkarMinuteTens), int32(z.minuteTens)},
		{int32(terokkarMinuteUnits), int32(z.minuteUnit)},
		{int32(terokkarHours), int32(z.hours)},
		{int32(terokkarLockedNeutral), flag(z.locked && z.towers == [2]uint32{})},
		{int32(terokkarLockedByHorde), flag(z.locked && z.towers[1] > z.towers[0])},
		{int32(terokkarLockedByAlliance), flag(z.locked && z.towers[1] < z.towers[0])},
	}
	for _, point := range z.points {
		states = append(states, point.worldStates()...)
	}
	return states
}

// canUpdate is the gate of OPvPCapturePointTF::Update (OutdoorPvPTF.cpp:324-333): a locked tower moves only for a team that still holds one and has more players on the roster.
func (t *terokkarTower) canUpdate() bool {
	alliance, horde := len(t.active[0]), len(t.active[1])
	return !t.zone.locked || (t.zone.towers[0] > 0 && alliance > horde) || (t.zone.towers[1] > 0 && alliance < horde)
}

// changeState is OPvPCapturePointTF::ChangeState (OutdoorPvPTF.cpp:335-401).
func (t *terokkarTower) changeState(ctx context.Context) {
	z := t.zone
	switch t.oldState {
	case objectiveAlliance:
		if z.towers[0] > 0 {
			z.towers[0]--
		}
		z.sendDefenseMessage(ctx, z.zoneIDs[0], terokkarLostAlliance)
	case objectiveHorde:
		if z.towers[1] > 0 {
			z.towers[1]--
		}
		z.sendDefenseMessage(ctx, z.zoneIDs[0], terokkarLostHorde)
	}
	artKit := uint8(21)
	switch t.state {
	case objectiveAlliance:
		artKit = 2
		t.taken(ctx, 0, terokkarTakenAlliance, terokkarAllianceQuest)
	case objectiveHorde:
		artKit = 1
		t.taken(ctx, 1, terokkarTakenHorde, terokkarHordeQuest)
	}
	z.mgr.setArtKit(t.object, artKit)
	for _, state := range t.worldStates() {
		z.sendUpdateWorldState(uint32(state[0]), uint32(state[1]))
	}
}

func (t *terokkarTower) taken(ctx context.Context, team, textID, questID uint32) {
	z := t.zone
	z.towers[team] = min(z.towers[team]+1, terokkarTowerCount)
	z.sendDefenseMessage(ctx, z.zoneIDs[0], textID)
	z.mgr.each(t.active[team], func(sess *session) { sess.areaExploredOrEventHappens(ctx, questID) })
}

func (t *terokkarTower) worldStates() [][2]int32 {
	neutral, horde, alliance := int32(1), int32(0), int32(0)
	switch t.state {
	case objectiveAlliance:
		neutral, alliance = 0, 1
	case objectiveHorde:
		neutral, horde = 0, 1
	}
	return [][2]int32{{int32(t.data.neutral), neutral}, {int32(t.data.horde), horde}, {int32(t.data.alliance), alliance}}
}
