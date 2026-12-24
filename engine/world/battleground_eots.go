package world

import (
	"context"
	"math/rand"
	"slices"
)

// BattlegroundEY.h:24-310.
const (
	EOTSMapID uint32 = 566

	eyPoints                  = 4
	eyOutOfPoints             = 4
	eyEventStart       uint32 = 13180
	eyFlagRespawnTime  int32  = 8000
	eyTickTime         int32  = 2000
	eyMaxTeamScore     uint32 = 1600
	eyObjectiveCapture uint32 = 183
	eyCaptureRadius           = 70
	eyMaxCapturers     int32  = 5
	eyBarMiddle        int32  = 50
	eyBarNeutralLow    int32  = 30
	eyBarNeutralHigh   int32  = 70
	eyBarFull          int32  = 100
	eyBarPercentGrey   uint32 = 40

	eySpellFlag        uint32 = 34976
	eySpellDroppedFlag uint32 = 34991
	eyGroundFlag       uint32 = 184142

	eyStateResourcesA uint32 = 2749
	eyStateResourcesH uint32 = 2750
	eyStateBasesA     uint32 = 2752
	eyStateBasesH     uint32 = 2753
	eyStateFlag       uint32 = 2757
	eyStateFlagA      uint32 = 2769
	eyStateFlagH      uint32 = 2770
	eyStateBarShow    uint32 = 2718
	eyStateBarStatus  uint32 = 2719
	eyStateBarGrey    uint32 = 2720

	eyTextFlagTaken    uint32 = 18359
	eyTextFlagDropped  uint32 = 18361
	eyTextFlagReset    uint32 = 18364
	eyTextFlagCaptureA uint32 = 18375
	eyTextFlagCaptureH uint32 = 18384
	eySoundPickedUpA   uint32 = 8212
	eySoundPickedUpH   uint32 = 8174
	eySoundCapturedA   uint32 = 8173
	eySoundCapturedH   uint32 = 8213
	eySoundFlagReset   uint32 = 8192

	eyGraveMainA = 1103
	eyGraveMainH = 1104

	eyObjectDoorA         = 0
	eyObjectDoorH         = 1
	eyObjectBannerA       = 2
	eyObjectBannerH       = 14
	eyObjectBannerN       = 26
	eyObjectTowerCap      = 38
	eyObjectFlag          = 42
	eyObjectFlagFelReaver = 43
	eyObjectBuffs         = 47
	eyObjectMax           = 59
	eyCreatureMainA       = 4
	eyCreatureMainH       = 5
	eyCreatureTriggers    = 6
	eyCreaturesMax        = 10
)

// Points are ordered Fel Reaver Ruins, Blood Elf Tower, Draenei Ruins, Mage Tower.
var (
	eyTickPoints       = [eyPoints]uint32{1, 2, 5, 10}
	eyFlagPoints       = [eyPoints]uint32{75, 85, 100, 500}
	eyPointTriggers    = [eyPoints]uint32{4514, 4476, 4518, 4516}
	eyBuffTriggers     = [eyPoints]uint32{4569, 4568, 4571, 4570}
	eyGraveyards       = [eyPoints]uint32{1105, 1106, 1107, 1108}
	eyStateUncontrol   = [eyPoints]uint32{2725, 2722, 2731, 2728}
	eyStateControl     = [eyPoints][2]uint32{{2726, 2727}, {2723, 2724}, {2732, 2733}, {2730, 2729}}
	eyTextTaken        = [eyPoints][2]uint32{{17828, 17829}, {17819, 17823}, {17826, 17827}, {17824, 17825}}
	eyTextLost         = [eyPoints][2]uint32{{17835, 17836}, {17831, 17832}, {17833, 17834}, {17837, 17838}}
	eyTriggerPositions = [eyPoints][4]float32{
		{2044.28, 1729.68, 1189.96, 0.017453},
		{2048.83, 1393.65, 1194.49, 0.20944},
		{2286.56, 1402.36, 1197.11, 3.72381},
		{2284.48, 1731.23, 1189.99, 2.89725},
	}
	eyDoors = [2]wsObjectSpawn{
		{184719, 2527.6, 1596.91, 1262.13, -3.12414, [4]float32{-0.173642, -0.001515, 0.98477, -0.008594}},
		{184720, 1803.21, 1539.49, 1261.09, 3.14159, [4]float32{0.173648, 0, 0.984808, 0}},
	}
	eyBannerEntries = [3]uint32{184381, 184380, 184382}
	// eyBanners holds the center, left and right banner of each point.
	eyBanners = [12]wsObjectSpawn{
		{0, 2057.46, 1735.07, 1187.91, -0.925024, [4]float32{0, 0, 0.446198, -0.894934}},
		{0, 2032.25, 1729.53, 1190.33, 1.8675, [4]float32{0, 0, 0.803857, 0.594823}},
		{0, 2092.35, 1775.46, 1187.08, -0.401426, [4]float32{0, 0, 0.199368, -0.979925}},
		{0, 2047.19, 1349.19, 1189.0, -1.62316, [4]float32{0, 0, 0.725374, -0.688354}},
		{0, 2074.32, 1385.78, 1194.72, 0.488692, [4]float32{0, 0, 0.241922, 0.970296}},
		{0, 2025.13, 1386.12, 1192.74, 2.3911, [4]float32{0, 0, 0.930418, 0.366501}},
		{0, 2276.8, 1400.41, 1196.33, 2.44346, [4]float32{0, 0, 0.939693, 0.34202}},
		{0, 2305.78, 1404.56, 1199.38, 1.74533, [4]float32{0, 0, 0.766044, 0.642788}},
		{0, 2245.4, 1366.41, 1195.28, 2.21657, [4]float32{0, 0, 0.894934, 0.446198}},
		{0, 2270.84, 1784.08, 1186.76, 2.42601, [4]float32{0, 0, 0.936672, 0.350207}},
		{0, 2269.13, 1737.7, 1186.66, 0.994838, [4]float32{0, 0, 0.477159, 0.878817}},
		{0, 2300.86, 1741.25, 1187.7, -0.785398, [4]float32{0, 0, 0.382683, -0.92388}},
	}
	// eyStands holds the capture point banners and then the flag stand and the captured flags.
	eyStands = [9]wsObjectSpawn{
		{184081, 2024.600708, 1742.81958, 1195.157715, 2.443461, [4]float32{0, 0, 0.939693, 0.34202}},
		{184080, 2050.493164, 1372.235962, 1194.563477, 1.710423, [4]float32{0, 0, 0.75471, 0.656059}},
		{184083, 2301.010498, 1386.931641, 1197.183472, 1.570796, [4]float32{0, 0, 0.707107, 0.707107}},
		{184082, 2282.121582, 1760.006958, 1189.707153, 1.919862, [4]float32{0, 0, 0.819152, 0.573576}},
		{184141, 2174.782227, 1569.054688, 1160.361938, -1.448624, [4]float32{0, 0, 0.66262, -0.748956}},
		{184493, 2044.28, 1729.68, 1189.96, -0.017453, [4]float32{0, 0, 0.008727, -0.999962}},
		{184493, 2048.83, 1393.65, 1194.49, 0.20944, [4]float32{0, 0, 0.104528, 0.994522}},
		{184493, 2286.56, 1402.36, 1197.11, 3.72381, [4]float32{0, 0, 0.957926, -0.287016}},
		{184493, 2284.48, 1731.23, 1189.99, 2.89725, [4]float32{0, 0, 0.992546, 0.121869}},
	}
)

// eyeOfTheStorm is BattlegroundEY (BattlegroundEY.h:372).
type eyeOfTheStorm struct {
	*battleground
	honorTicks, teamPoints  [2]uint32
	honorPerTick            uint32
	flagKeeper, droppedFlag uint64
	capturedFlagObject      int
	flagState               uint32
	flagsTimer, towerTimer  int32
	pointTimer              int32
	pointOwner              [eyPoints]uint32
	pointBar                [eyPoints]int32
	nearPoint               [eyPoints + 1][]uint64
	pointPlayers            [eyPoints][2]int32
}

// newEyeOfTheStorm is the BattlegroundEY constructor (BattlegroundEY.cpp:44-76).
func newEyeOfTheStorm(bg *battleground) battlegroundZone {
	bg.buffChange = true
	bg.objects, bg.creatures = make([]battlegroundObject, eyObjectMax), make([]uint64, eyCreaturesMax)
	return &eyeOfTheStorm{battleground: bg}
}

// postUpdate is BattlegroundEY::PostUpdateImpl (BattlegroundEY.cpp:80-122).
func (ey *eyeOfTheStorm) postUpdate(ctx context.Context, diff uint32) {
	if ey.status != BGStatusInProgress {
		return
	}
	if ey.pointTimer -= int32(diff); ey.pointTimer <= 0 {
		ey.pointTimer = eyTickTime
		for index, team := range [2]uint32{teamAlliance, teamHorde} {
			if ey.teamPoints[index] > 0 {
				ey.addPoints(ctx, team, eyTickPoints[ey.teamPoints[index]-1])
			}
		}
	}
	if ey.flagState == wsFlagWaitRespawn || ey.flagState == wsFlagOnGround {
		if ey.flagsTimer -= int32(diff); ey.flagsTimer < 0 {
			ey.flagsTimer = 0
			if ey.flagState == wsFlagWaitRespawn {
				ey.respawnFlag(ctx)
			} else {
				ey.respawnFlagAfterDrop(ctx)
			}
		}
	}
	if ey.towerTimer -= int32(diff); ey.towerTimer <= 0 {
		ey.checkSomeoneJoinedPoint()
		ey.checkSomeoneLeftPoint()
		ey.updatePointStatuses(ctx)
		ey.towerTimer = eyTickTime
	}
}

// startingEventCloseDoors is BattlegroundEY::StartingEventCloseDoors (BattlegroundEY.cpp:124).
func (ey *eyeOfTheStorm) startingEventCloseDoors(context.Context) {
	ey.spawnObject(eyObjectDoorA, bgRespawnImmediately)
	ey.spawnObject(eyObjectDoorH, bgRespawnImmediately)
	for i := eyObjectBannerA; i < eyObjectMax; i++ {
		ey.spawnObject(i, bgRespawnOneDay)
	}
}

// startingEventOpenDoors is BattlegroundEY::StartingEventOpenDoors (BattlegroundEY.cpp:133).
func (ey *eyeOfTheStorm) startingEventOpenDoors(context.Context) {
	ey.spawnObject(eyObjectDoorA, bgRespawnOneDay)
	ey.spawnObject(eyObjectDoorH, bgRespawnOneDay)
	for i := eyObjectBannerN; i <= eyObjectFlag; i++ {
		ey.spawnObject(i, bgRespawnImmediately)
	}
	for point := range eyPoints {
		ey.spawnObject(eyObjectBuffs+rand.Intn(3)+point*3, bgRespawnImmediately)
	}
	ey.startTimedAchievement(timedTypeEvent, eyEventStart)
}

// addPoints is BattlegroundEY::AddPoints and UpdateTeamScore (BattlegroundEY.cpp:151, 297).
func (ey *eyeOfTheStorm) addPoints(ctx context.Context, team, points uint32) {
	index := bgTeamIndex(team)
	ey.teamScores[index] += points
	if ey.honorTicks[index] += points; ey.honorTicks[index] >= ey.honorPerTick {
		ey.rewardHonorToTeam(ctx, ey.bonusHonorFromKill(1), team)
		ey.honorTicks[index] -= ey.honorPerTick
	}
	score := ey.teamScores[index]
	if score >= eyMaxTeamScore {
		score = eyMaxTeamScore
		ey.zone.end(ctx, team)
	}
	ey.updateWorldState([2]uint32{eyStateResourcesA, eyStateResourcesH}[index], score)
}

// canCaptureTowerPoint is Player::CanCaptureTowerPoint (Player.cpp:24710).
func (s *session) canCaptureTowerPoint() bool {
	return !s.hasAuraType(spellAuraStealth) && !s.hasAuraType(spellAuraInvisibility) && !s.isDeadOrGhost()
}

// nearTowerCap is CanCaptureTowerPoint with IsWithinDistInMap to the point's capture banner.
func (ey *eyeOfTheStorm) nearTowerCap(sess *session, point int) bool {
	banner := eyStands[point]
	return sess.canCaptureTowerPoint() && distance3D(sess.player.X, sess.player.Y, sess.player.Z, banner.x, banner.y, banner.z) < eyCaptureRadius+float64(sess.player.CombatReach)
}

// checkSomeoneJoinedPoint is BattlegroundEY::CheckSomeoneJoinedPoint (BattlegroundEY.cpp:164).
func (ey *eyeOfTheStorm) checkSomeoneJoinedPoint() {
	for point := range eyPoints {
		ey.nearPoint[eyOutOfPoints] = slices.DeleteFunc(ey.nearPoint[eyOutOfPoints], func(guid uint64) bool {
			sess := ey.findPlayer(guid)
			if sess == nil || !ey.nearTowerCap(sess, point) {
				return false
			}
			sess.sendWorldState(eyStateBarGrey, eyBarPercentGrey)
			sess.sendWorldState(eyStateBarStatus, uint32(ey.pointBar[point]))
			sess.sendWorldState(eyStateBarShow, 1)
			ey.nearPoint[point] = append(ey.nearPoint[point], guid)
			return true
		})
	}
}

// checkSomeoneLeftPoint is BattlegroundEY::CheckSomeoneLeftPoint (BattlegroundEY.cpp:202).
func (ey *eyeOfTheStorm) checkSomeoneLeftPoint() {
	ey.pointPlayers = [eyPoints][2]int32{}
	for point := range eyPoints {
		ey.nearPoint[point] = slices.DeleteFunc(ey.nearPoint[point], func(guid uint64) bool {
			sess := ey.findPlayer(guid)
			if sess != nil && ey.nearTowerCap(sess, point) {
				ey.pointPlayers[point][bgTeamIndex(sessionTeam(sess))]++
				return false
			}
			ey.nearPoint[eyOutOfPoints] = append(ey.nearPoint[eyOutOfPoints], guid)
			if sess != nil {
				sess.sendWorldState(eyStateBarShow, 0)
			}
			return true
		})
	}
}

// updatePointStatuses is BattlegroundEY::UpdatePointStatuses (BattlegroundEY.cpp:244).
func (ey *eyeOfTheStorm) updatePointStatuses(ctx context.Context) {
	for point := range eyPoints {
		if len(ey.nearPoint[point]) == 0 {
			continue
		}
		ey.pointBar[point] = max(min(ey.pointBar[point]+min(ey.pointPlayers[point][0]-ey.pointPlayers[point][1], eyMaxCapturers), eyBarFull), 0)
		owner := uint32(0)
		if ey.pointBar[point] <= eyBarNeutralLow {
			owner = teamHorde
		} else if ey.pointBar[point] >= eyBarNeutralHigh {
			owner = teamAlliance
		}
		for _, guid := range slices.Clone(ey.nearPoint[point]) {
			sess := ey.findPlayer(guid)
			if sess == nil {
				continue
			}
			sess.sendWorldState(eyStateBarStatus, uint32(ey.pointBar[point]))
			team := sessionTeam(sess)
			if owner != ey.pointOwner[point] {
				if ey.pointOwner[point] == 0 && team == owner {
					ey.teamCapturedPoint(ctx, sess, point)
				}
				if ey.pointOwner[point] != 0 && team != ey.pointOwner[point] {
					ey.teamLostPoint(ctx, sess, point)
				}
			}
			if point == 0 && ey.pointOwner[point] == team && ey.flagState != wsFlagOnBase && ey.flagKeeper == guid && distance3D(sess.player.X, sess.player.Y, sess.player.Z, 2044, 1729.729, 1190.03) < 3+float64(sess.player.CombatReach) {
				ey.playerCapturedFlag(ctx, sess, eyObjectFlagFelReaver)
			}
		}
	}
}

// end is BattlegroundEY::EndBattleground (BattlegroundEY.cpp:316).
func (ey *eyeOfTheStorm) end(ctx context.Context, winner uint32) {
	if winner != 0 {
		ey.rewardHonorToTeam(ctx, ey.bonusHonorFromKill(1), winner)
	}
	ey.rewardHonorToTeam(ctx, ey.bonusHonorFromKill(1), teamAlliance)
	ey.rewardHonorToTeam(ctx, ey.bonusHonorFromKill(1), teamHorde)
	ey.battleground.end(ctx, winner)
}

// updatePointsCount is BattlegroundEY::UpdatePointsCount (BattlegroundEY.cpp:330).
func (ey *eyeOfTheStorm) updatePointsCount(index int) {
	ey.updateWorldState([2]uint32{eyStateBasesA, eyStateBasesH}[index], ey.teamPoints[index])
}

// updatePointsIcons is BattlegroundEY::UpdatePointsIcons (BattlegroundEY.cpp:338); the vanishing icon goes first.
func (ey *eyeOfTheStorm) updatePointsIcons(index, point int) {
	gone, shown := eyStateControl[point][index], eyStateUncontrol[point]
	if ey.pointOwner[point] != 0 {
		gone, shown = shown, gone
	}
	ey.updateWorldState(gone, 0)
	ey.updateWorldState(shown, 1)
}

// addPlayer is BattlegroundEY::AddPlayer (BattlegroundEY.cpp:359).
func (ey *eyeOfTheStorm) addPlayer(ctx context.Context, sess *session) {
	ey.battleground.addPlayer(ctx, sess)
	ey.server.createBGScoreRow(bgScoreKey{MapID: ey.mapID, InstanceID: ey.instanceID}, sess.playerGUID)
	ey.nearPoint[eyOutOfPoints] = append(ey.nearPoint[eyOutOfPoints], sess.playerGUID)
}

// removePlayer is BattlegroundEY::RemovePlayer (BattlegroundEY.cpp:367).
func (ey *eyeOfTheStorm) removePlayer(ctx context.Context, sess *session, guid uint64, _ uint32) {
	for i := range ey.nearPoint {
		ey.nearPoint[i] = slices.DeleteFunc(ey.nearPoint[i], func(other uint64) bool { return other == guid })
	}
	if ey.flagKeeper == 0 || ey.flagKeeper != guid {
		return
	}
	if sess != nil {
		ey.playerDroppedFlag(ctx, sess)
		return
	}
	ey.flagKeeper = 0
	ey.respawnFlag(ctx)
}

// handleAreaTrigger is BattlegroundEY::HandleAreaTrigger (BattlegroundEY.cpp:391).
func (ey *eyeOfTheStorm) handleAreaTrigger(ctx context.Context, sess *session, trigger uint32) {
	if ey.status != BGStatusInProgress || sess.isDeadOrGhost() {
		return
	}
	if point := slices.Index(eyPointTriggers[:], trigger); point >= 0 && ey.pointOwner[point] == sessionTeam(sess) && ey.flagState != wsFlagOnBase && ey.flagKeeper == sess.playerGUID {
		ey.playerCapturedFlag(ctx, sess, eyObjectFlagFelReaver+point)
	}
}

// setup is BattlegroundEY::SetupBattleground (BattlegroundEY.cpp:439-531).
func (ey *eyeOfTheStorm) setup(ctx context.Context) bool {
	add := func(slot int, entry uint32, object wsObjectSpawn) bool {
		return ey.addObject(ctx, slot, entry, object.x, object.y, object.z, object.o, object.rotation)
	}
	for i, door := range eyDoors {
		if !add(eyObjectDoorA+i, door.entry, door) {
			return false
		}
	}
	for kind, entry := range eyBannerEntries {
		for i, banner := range eyBanners {
			if !add(eyObjectBannerA+kind*len(eyBanners)+i, entry, banner) {
				return false
			}
		}
	}
	for i, stand := range eyStands {
		if !add(eyObjectTowerCap+i, stand.entry, stand) {
			return false
		}
	}
	for point, trigger := range eyBuffTriggers {
		area, found, err := ey.server.Data.AreaTrigger(trigger)
		if err != nil || !found {
			if ey.server.Logger != nil {
				ey.server.Logger.Error("battleground buff area trigger not found", "trigger", trigger)
			}
			continue
		}
		for i, entry := range bgBuffEntries {
			ey.addObject(ctx, eyObjectBuffs+point*3+i, entry, area.X, area.Y, area.Z, 0.907571, [4]float32{0, 0, 0.438371, 0.898794})
		}
	}
	return ey.addSpiritGuide(ctx, eyCreatureMainA, eyGraveMainA, 3.124139, teamAlliance) && ey.addSpiritGuide(ctx, eyCreatureMainH, eyGraveMainH, 3.193953, teamHorde)
}

// resetZone is BattlegroundEY::Reset (BattlegroundEY.cpp:533).
func (ey *eyeOfTheStorm) resetZone() {
	bg := ey.battleground
	*ey = eyeOfTheStorm{battleground: bg, honorPerTick: 260, pointBar: [eyPoints]int32{eyBarMiddle, eyBarMiddle, eyBarMiddle, eyBarMiddle}}
	bg.teamScores = [2]uint32{}
	if bg.server.isBGWeekend(context.Background(), bg.typeID) {
		ey.honorPerTick = 160
	}
}

// respawnFlag is BattlegroundEY::RespawnFlag (BattlegroundEY.cpp:565).
func (ey *eyeOfTheStorm) respawnFlag(ctx context.Context) {
	if ey.capturedFlagObject > 0 {
		ey.spawnObject(ey.capturedFlagObject, bgRespawnOneDay)
	}
	ey.capturedFlagObject, ey.flagState = 0, wsFlagOnBase
	ey.spawnObject(eyObjectFlag, bgRespawnImmediately)
	ey.sendBroadcastText(ctx, eyTextFlagReset, chatBGSystemNeutral, nil)
	ey.playSoundToAll(eySoundFlagReset)
	ey.updateWorldState(eyStateFlag, 1)
}

// respawnFlagAfterDrop is BattlegroundEY::RespawnFlagAfterDrop (BattlegroundEY.cpp:583).
func (ey *eyeOfTheStorm) respawnFlagAfterDrop(ctx context.Context) {
	ey.respawnFlag(ctx)
	if ey.droppedFlag != 0 {
		ey.server.despawnDynamicGameObjectInInstance(ey.mapID, ey.instanceID, ey.droppedFlag)
	}
	ey.droppedFlag = 0
}

// killPlayer is BattlegroundEY::HandleKillPlayer (BattlegroundEY.cpp:597).
func (ey *eyeOfTheStorm) killPlayer(ctx context.Context, victim, killer *session) {
	if ey.status != BGStatusInProgress {
		return
	}
	ey.battleground.killPlayer(ctx, victim, killer)
	ey.playerDroppedFlag(ctx, victim)
}

// playerDroppedFlag is BattlegroundEY::EventPlayerDroppedFlag (BattlegroundEY.cpp:606).
func (ey *eyeOfTheStorm) playerDroppedFlag(ctx context.Context, sess *session) {
	if ey.flagKeeper != sess.playerGUID {
		return
	}
	ey.flagKeeper = 0
	sess.removeAura(eySpellFlag)
	if ey.status != BGStatusInProgress {
		return
	}
	ey.flagState, ey.flagsTimer = wsFlagOnGround, eyFlagRespawnTime
	ey.publish()
	sess.castSpellDirect(ctx, spellRecentlyDroppedFlag, sess.playerGUID)
	sess.castSpellDirect(ctx, eySpellDroppedFlag, sess.playerGUID)
	ey.updateWorldState(eyStateFlagH, wsFlagWaitRespawn)
	ey.updateWorldState(eyStateFlagA, wsFlagWaitRespawn)
	ey.sendBroadcastText(ctx, eyTextFlagDropped, [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[bgTeamIndex(sessionTeam(sess))], nil)
}

// playerClickedOnFlag is BattlegroundEY::EventPlayerClickedOnFlag (BattlegroundEY.cpp:642).
func (ey *eyeOfTheStorm) playerClickedOnFlag(ctx context.Context, sess *session, object dynamicGameObjectState) {
	if ey.status != BGStatusInProgress || ey.flagKeeper != 0 || !withinFlagReach(sess, object) {
		return
	}
	index := bgTeamIndex(sessionTeam(sess))
	ey.updateWorldState([2]uint32{eyStateFlagA, eyStateFlagH}[index], wsFlagOnPlayer)
	ey.playSoundToAll([2]uint32{eySoundPickedUpA, eySoundPickedUpH}[index])
	if ey.flagState == wsFlagOnBase {
		ey.updateWorldState(eyStateFlag, 0)
	}
	ey.flagState = wsFlagOnPlayer
	ey.spawnObject(eyObjectFlag, bgRespawnOneDay)
	ey.flagKeeper = sess.playerGUID
	ey.publish()
	sess.castSpellDirect(ctx, eySpellFlag, sess.playerGUID)
	sess.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
	ey.sendBroadcastText(ctx, eyTextFlagTaken, [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[index], sess)
}

func (ey *eyeOfTheStorm) spawnBanners(first int, respawn uint32) {
	for i := range 3 {
		ey.spawnObject(first+i, respawn)
	}
}

// teamLostPoint is BattlegroundEY::EventTeamLostPoint (BattlegroundEY.cpp:674).
func (ey *eyeOfTheStorm) teamLostPoint(ctx context.Context, sess *session, point int) {
	if ey.status != BGStatusInProgress || ey.pointOwner[point] == 0 {
		return
	}
	index := bgTeamIndex(ey.pointOwner[point])
	ey.teamPoints[index]--
	ey.spawnBanners([2]int{eyObjectBannerA, eyObjectBannerH}[index]+point*3, bgRespawnOneDay)
	ey.spawnBanners(eyObjectBannerN+point*3, bgRespawnImmediately)
	ey.pointOwner[point] = 0
	ey.sendBroadcastText(ctx, eyTextLost[point][index], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[index], sess)
	ey.updatePointsIcons(index, point)
	ey.updatePointsCount(index)
	ey.delCreature(ctx, eyCreatureTriggers+point)
}

// teamCapturedPoint is BattlegroundEY::EventTeamCapturedPoint (BattlegroundEY.cpp:721).
func (ey *eyeOfTheStorm) teamCapturedPoint(ctx context.Context, sess *session, point int) {
	if ey.status != BGStatusInProgress {
		return
	}
	team := sessionTeam(sess)
	index := bgTeamIndex(team)
	ey.spawnBanners(eyObjectBannerN+point*3, bgRespawnOneDay)
	ey.teamPoints[index]++
	ey.spawnBanners([2]int{eyObjectBannerA, eyObjectBannerH}[index]+point*3, bgRespawnImmediately)
	ey.pointOwner[point] = team
	ey.sendBroadcastText(ctx, eyTextTaken[point][index], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[index], sess)
	ey.delCreature(ctx, point)
	if !ey.addSpiritGuide(ctx, point, eyGraveyards[point], 3.124139, team) && ey.server.Logger != nil {
		ey.server.Logger.Error("battleground spirit guide missing", "point", point, "team", team, "instance", ey.instanceID)
	}
	ey.updatePointsIcons(index, point)
	ey.updatePointsCount(index)
	ey.addHonorTrigger(ctx, eyCreatureTriggers+point, eyTriggerPositions[point], index, bgSpellHonorableDefender25)
}

// playerCapturedFlag is BattlegroundEY::EventPlayerCapturedFlag (BattlegroundEY.cpp:784).
func (ey *eyeOfTheStorm) playerCapturedFlag(ctx context.Context, sess *session, object int) {
	if ey.status != BGStatusInProgress || ey.flagKeeper != sess.playerGUID {
		return
	}
	team := sessionTeam(sess)
	index := bgTeamIndex(team)
	ey.flagKeeper, ey.flagState = 0, wsFlagWaitRespawn
	sess.removeAura(eySpellFlag)
	sess.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
	ey.sendBroadcastText(ctx, [2]uint32{eyTextFlagCaptureA, eyTextFlagCaptureH}[index], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[index], sess)
	ey.playSoundToAll([2]uint32{eySoundCapturedA, eySoundCapturedH}[index])
	ey.spawnObject(object, bgRespawnImmediately)
	ey.flagsTimer, ey.capturedFlagObject = eyFlagRespawnTime, object
	if ey.teamPoints[index] > 0 {
		ey.addPoints(ctx, team, eyFlagPoints[ey.teamPoints[index]-1])
	}
	ey.zone.updatePlayerScore(ctx, sess, bgScoreFlagCaptures, 1)
}

// updatePlayerScore is BattlegroundEY::UpdatePlayerScore (BattlegroundEY.cpp:818).
func (ey *eyeOfTheStorm) updatePlayerScore(ctx context.Context, sess *session, kind, value uint32) bool {
	if !ey.battleground.updatePlayerScore(ctx, sess, kind, value) {
		return false
	}
	if kind == bgScoreFlagCaptures {
		sess.updateAchievementCriteria(criteriaTypeBGObjective, eyObjectiveCapture, 1)
	}
	return true
}

// initialWorldStates is BattlegroundEY::FillInitialWorldStates (BattlegroundEY.cpp:834).
func (ey *eyeOfTheStorm) initialWorldStates() [][2]uint32 {
	flag := func(set bool) uint32 {
		if set {
			return 1
		}
		return 0
	}
	states := [][2]uint32{{eyStateBasesH, ey.teamPoints[1]}, {eyStateBasesA, ey.teamPoints[0]}, {2742, 0}, {2741, 0}, {2740, 0}, {2739, 0}, {2738, 0}, {2737, 0}, {2736, 0}, {2735, 0}}
	for _, point := range [eyPoints]int{2, 3, 0, 1} {
		owner := ey.pointOwner[point]
		states = append(states, [2]uint32{eyStateControl[point][1], flag(owner == teamHorde)}, [2]uint32{eyStateControl[point][0], flag(owner == teamAlliance)}, [2]uint32{eyStateUncontrol[point], flag(owner == 0)})
	}
	return append(states, [2]uint32{eyStateFlag, flag(ey.flagState == wsFlagOnBase)}, [2]uint32{eyStateFlagH, 1}, [2]uint32{eyStateFlagA, 1}, [2]uint32{eyStateResourcesH, ey.teamScores[1]}, [2]uint32{eyStateResourcesA, ey.teamScores[0]}, [2]uint32{2565, 142}, [2]uint32{eyStateBarGrey, 0}, [2]uint32{eyStateBarStatus, 0}, [2]uint32{eyStateBarShow, 0}, [2]uint32{3085, 379})
}

// closestGraveyard is BattlegroundEY::GetClosestGraveyard (BattlegroundEY.cpp:872).
func (ey *eyeOfTheStorm) closestGraveyard(view *battlegroundView, sess *session) uint32 {
	index := bgTeamIndex(sessionTeam(sess))
	grave, nearest := uint32(0), float32(0)
	consider := func(id uint32) {
		loc, found, err := ey.server.Data.WorldSafeLoc(id)
		if err != nil || !found {
			return
		}
		dx, dy, dz := loc.X-sess.player.X, loc.Y-sess.player.Y, loc.Z-sess.player.Z
		if distance := dx*dx + dy*dy + dz*dz; grave == 0 || distance < nearest {
			grave, nearest = id, distance
		}
	}
	if consider([2]uint32{eyGraveMainA, eyGraveMainH}[index]); grave == 0 {
		return 0
	}
	for point, id := range eyGraveyards {
		if view.Nodes[point] == uint8(index)+1 {
			consider(id)
		}
	}
	return grave
}

// prematureWinner is BattlegroundEY::GetPrematureWinner (BattlegroundEY.cpp:935).
func (ey *eyeOfTheStorm) prematureWinner() uint32 {
	if ey.teamScores[0] > ey.teamScores[1] {
		return teamAlliance
	}
	if ey.teamScores[1] > ey.teamScores[0] {
		return teamHorde
	}
	return ey.battleground.prematureWinner()
}

func (ey *eyeOfTheStorm) setDroppedFlag(guid uint64, _ uint32) { ey.droppedFlag = guid }

// fillView publishes the keeper for both teams, as GetFlagPickerGUID ignores the team, and each point's owner as 1 alliance or 2 horde.
func (ey *eyeOfTheStorm) fillView(view *battlegroundView) {
	view.FlagKeepers = [2]uint64{ey.flagKeeper, ey.flagKeeper}
	for point, owner := range ey.pointOwner {
		if owner != 0 {
			view.Nodes[point] = uint8(bgTeamIndex(owner)) + 1
		}
	}
	view.AllNodes = [2]bool{ey.teamPoints[0] == eyPoints, ey.teamPoints[1] == eyPoints}
}
