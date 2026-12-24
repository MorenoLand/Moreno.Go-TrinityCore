package world

import (
	"context"
)

// BattlegroundWS.h:26-150.
const (
	WSGMapID uint32 = 489

	wsMaxTeamScore      uint32 = 3
	wsFlagRespawnTime   int32  = 23000
	wsFlagDropTime      int32  = 10000
	wsFocusedTime       uint32 = 600000
	wsBrutalTime        uint32 = 900000
	wsFlagOnBase        uint32 = 0
	wsFlagWaitRespawn   uint32 = 1
	wsFlagOnPlayer      uint32 = 2
	wsFlagOnGround      uint32 = 3
	wsObjectiveCapture  uint32 = 42
	wsObjectiveReturn   uint32 = 44
	wsEventStartBattle  uint32 = 8563
	wsGroundFlagA       uint32 = 179785
	wsGroundFlagH       uint32 = 179786
	wsSpellHordeFlag    uint32 = 23333
	wsSpellHordeDrop    uint32 = 23334
	wsSpellAllyFlag     uint32 = 23335
	wsSpellAllyDrop     uint32 = 23336
	wsTimerHordePicked  uint32 = 61266
	wsTimerAllyPicked   uint32 = 61265
	wsSpellFocused      uint32 = 46392
	wsSpellBrutal       uint32 = 46393
	wsStateUnkAlliance  uint32 = 1545
	wsStateUnkHorde     uint32 = 1546
	wsStateCapturesA    uint32 = 1581
	wsStateCapturesH    uint32 = 1582
	wsStateCapturesMax  uint32 = 1601
	wsStateFlagHorde    uint32 = 2338
	wsStateFlagAlliance uint32 = 2339
	wsStateTimerActive  uint32 = 4247
	wsStateTimer        uint32 = 4248
	wsGraveFlagroomA    uint32 = 769
	wsGraveFlagroomH    uint32 = 770
	wsGraveMainA        uint32 = 771
	wsGraveMainH        uint32 = 772
)

const (
	wsTextHordeFlagCaptured uint32 = 9801
	wsTextAllyFlagCaptured  uint32 = 9802
	wsTextFlagsPlaced       uint32 = 9803
	wsTextAllyFlagPicked    uint32 = 9804
	wsTextAllyFlagDropped   uint32 = 9805
	wsTextHordeFlagDropped  uint32 = 9806
	wsTextHordeFlagPicked   uint32 = 9807
	wsTextAllyFlagReturned  uint32 = 9808
	wsTextHordeFlagReturned uint32 = 9809
	wsTextBattleHasBegun    uint32 = 10014
	wsTextStartOneMinute    uint32 = 10015
	wsTextStartHalfMinute   uint32 = 10016
	wsSoundCapturedAlliance uint32 = 8173
	wsSoundAllyFlagPicked   uint32 = 8174
	wsSoundFlagReturned     uint32 = 8192
	wsSoundHordeFlagPicked  uint32 = 8212
	wsSoundCapturedHorde    uint32 = 8213
	wsSoundFlagsRespawned   uint32 = 8232
)

const (
	wsObjectDoorA1      = 0
	wsObjectDoorA5      = 4
	wsObjectDoorA6      = 5
	wsObjectDoorH3      = 8
	wsObjectDoorH4      = 9
	wsObjectFlagA       = 10
	wsObjectFlagH       = 11
	wsObjectBerserkBuff = 17
	wsObjectMax         = 18
)

type wsObjectSpawn struct {
	entry      uint32
	x, y, z, o float32
	rotation   [4]float32
}

// wsObjects lists the objects of BattlegroundWS::SetupBattleground (BattlegroundWS.cpp:644-690) by object type.
var wsObjects = [wsObjectMax]wsObjectSpawn{
	{179918, 1503.335, 1493.466, 352.1888, 3.115414, [4]float32{0, 0, 0.9999143, 0.01308903}},
	{179919, 1492.478, 1457.912, 342.9689, 3.115414, [4]float32{0, 0, 0.9999143, 0.01308903}},
	{179920, 1468.503, 1494.357, 351.8618, 3.115414, [4]float32{0, 0, 0.9999143, 0.01308903}},
	{179921, 1471.555, 1458.778, 362.6332, 3.115414, [4]float32{0, 0, 0.9999143, 0.01308903}},
	{180322, 1492.347, 1458.34, 342.3712, -0.03490669, [4]float32{0, 0, 0.01745246, -0.9998477}},
	{180322, 1503.466, 1493.367, 351.7352, -0.03490669, [4]float32{0, 0, 0.01745246, -0.9998477}},
	{179916, 949.1663, 1423.772, 345.6241, -0.5756807, [4]float32{-0.01673368, -0.004956111, -0.2839723, 0.9586737}},
	{179917, 953.0507, 1459.842, 340.6526, -1.99662, [4]float32{-0.1971825, 0.1575096, -0.8239487, 0.5073641}},
	{180322, 949.9523, 1422.751, 344.9273, 0, [4]float32{0, 0, 0, 1}},
	{180322, 950.7952, 1459.583, 342.1523, 0.05235988, [4]float32{0, 0, 0.02617695, 0.9996573}},
	{179830, 1540.423, 1481.325, 351.8284, 3.089233, [4]float32{0, 0, 0.9996573, 0.02617699}},
	{179831, 916.0226, 1434.405, 345.413, 0.01745329, [4]float32{0, 0, 0.008726535, 0.9999619}},
	{bgObjectSpeedBuff, 1449.93, 1470.71, 342.6346, -1.64061, [4]float32{0, 0, 0.7313537, -0.6819983}},
	{bgObjectSpeedBuff, 1005.171, 1447.946, 335.9032, 1.64061, [4]float32{0, 0, 0.7313537, 0.6819984}},
	{bgObjectRegenBuff, 1317.506, 1550.851, 313.2344, -0.2617996, [4]float32{0, 0, 0.1305263, -0.9914448}},
	{bgObjectRegenBuff, 1110.451, 1353.656, 316.5181, -0.6806787, [4]float32{0, 0, 0.333807, -0.9426414}},
	{bgObjectBerserkBuff, 1320.09, 1378.79, 314.7532, 1.186824, [4]float32{0, 0, 0.5591929, 0.8290376}},
	{bgObjectBerserkBuff, 1139.688, 1560.288, 306.8432, -2.443461, [4]float32{0, 0, 0.9396926, -0.3420201}},
}

// warsongGulch is BattlegroundWS (BattlegroundWS.h:197). Flag arrays are indexed by the flag's own team: 0 alliance, 1 horde.
type warsongGulch struct {
	*battleground
	flagKeepers        [2]uint64
	droppedFlags       [2]uint64
	flagState          [2]uint32
	flagTimers         [2]int32
	flagDropTimers     [2]int32
	lastCaptureTeam    uint32
	reputationCapture  uint32
	honorWinKills      uint32
	honorEndKills      uint32
	minutesElapsed     uint32
	bothFlagsKept      bool
	debuffState        uint8
	flagSpellForceTime uint32
}

// newWarsongGulch is the BattlegroundWS constructor (BattlegroundWS.cpp:46-76).
func newWarsongGulch(bg *battleground) battlegroundZone {
	bg.objects, bg.creatures = make([]battlegroundObject, wsObjectMax), make([]uint64, 2)
	bg.startTexts = [4]uint32{bgTextStartTwoMinutes, wsTextStartOneMinute, wsTextStartHalfMinute, wsTextBattleHasBegun}
	return &warsongGulch{battleground: bg}
}

// postUpdate is BattlegroundWS::PostUpdateImpl (BattlegroundWS.cpp:87-210).
func (ws *warsongGulch) postUpdate(ctx context.Context, diff uint32) {
	const minute = uint32(60000)
	if ws.status != BGStatusInProgress {
		return
	}
	if ws.startTime >= 27*minute {
		alliance, horde := ws.teamScores[0], ws.teamScores[1]
		switch {
		case alliance == 0 && horde == 0:
			ws.zone.end(ctx, 0)
		case alliance == horde:
			ws.zone.end(ctx, ws.lastCaptureTeam)
		case horde > alliance:
			ws.zone.end(ctx, teamHorde)
		default:
			ws.zone.end(ctx, teamAlliance)
		}
	} else if ws.startTime > ws.minutesElapsed*minute+3*minute {
		ws.minutesElapsed++
		ws.updateWorldState(wsStateTimer, 25-ws.minutesElapsed)
	}
	for index, team := range [2]uint32{teamAlliance, teamHorde} {
		if ws.flagState[index] == wsFlagWaitRespawn {
			if ws.flagTimers[index] -= int32(diff); ws.flagTimers[index] < 0 {
				ws.flagTimers[index] = 0
				ws.respawnFlag(ctx, team, true)
			}
		}
		if ws.flagState[index] == wsFlagOnGround {
			if ws.flagDropTimers[index] -= int32(diff); ws.flagDropTimers[index] < 0 {
				ws.flagDropTimers[index] = 0
				ws.respawnFlagAfterDrop(ctx, team)
				ws.bothFlagsKept = false
			}
		}
	}
	if !ws.bothFlagsKept {
		ws.eachKeeper(func(sess *session) {
			sess.removeAura(wsSpellFocused)
			sess.removeAura(wsSpellBrutal)
		})
		ws.flagSpellForceTime, ws.debuffState = 0, 0
		return
	}
	ws.flagSpellForceTime += diff
	if ws.debuffState == 0 && ws.flagSpellForceTime >= wsFocusedTime {
		ws.eachKeeper(func(sess *session) { sess.castSpellDirect(ctx, wsSpellFocused, sess.playerGUID) })
		ws.debuffState = 1
	} else if ws.debuffState == 1 && ws.flagSpellForceTime >= wsBrutalTime {
		ws.eachKeeper(func(sess *session) {
			sess.removeAura(wsSpellFocused)
			sess.castSpellDirect(ctx, wsSpellBrutal, sess.playerGUID)
		})
		ws.debuffState = 2
	}
}

func (ws *warsongGulch) eachKeeper(f func(sess *session)) {
	for _, guid := range ws.flagKeepers {
		if sess := ws.findPlayer(guid); sess != nil {
			f(sess)
		}
	}
}

// startingEventCloseDoors is BattlegroundWS::StartingEventCloseDoors (BattlegroundWS.cpp:212).
func (ws *warsongGulch) startingEventCloseDoors(context.Context) {
	for i := wsObjectDoorA1; i <= wsObjectDoorH4; i++ {
		ws.doorClose(i)
		ws.spawnObject(i, bgRespawnImmediately)
	}
	for i := wsObjectFlagA; i <= wsObjectBerserkBuff; i++ {
		ws.spawnObject(i, bgRespawnOneDay)
	}
	ws.updateWorldState(wsStateTimerActive, 1)
	ws.updateWorldState(wsStateTimer, 25)
}

// startingEventOpenDoors is BattlegroundWS::StartingEventOpenDoors (BattlegroundWS.cpp:226).
func (ws *warsongGulch) startingEventOpenDoors(context.Context) {
	for i := wsObjectDoorA1; i <= wsObjectDoorH4; i++ {
		ws.doorOpen(i)
	}
	for i := wsObjectFlagA; i <= wsObjectBerserkBuff; i++ {
		ws.spawnObject(i, bgRespawnImmediately)
	}
	for _, i := range [4]int{wsObjectDoorA5, wsObjectDoorA6, wsObjectDoorH3, wsObjectDoorH4} {
		ws.spawnObject(i, bgRespawnOneDay)
	}
	ws.startTimedAchievement(timedTypeEvent, wsEventStartBattle)
}

// addPlayer is BattlegroundWS::AddPlayer (BattlegroundWS.cpp:247).
func (ws *warsongGulch) addPlayer(ctx context.Context, sess *session) {
	ws.battleground.addPlayer(ctx, sess)
	ws.server.createBGScoreRow(bgScoreKey{MapID: ws.mapID, InstanceID: ws.instanceID}, sess.playerGUID)
}

// respawnFlag is BattlegroundWS::RespawnFlag (BattlegroundWS.cpp:253).
func (ws *warsongGulch) respawnFlag(ctx context.Context, team uint32, captured bool) {
	ws.flagState[bgTeamIndex(team)] = wsFlagOnBase
	if captured {
		ws.spawnObject(wsObjectFlagH, bgRespawnImmediately)
		ws.spawnObject(wsObjectFlagA, bgRespawnImmediately)
		ws.sendBroadcastText(ctx, wsTextFlagsPlaced, chatBGSystemNeutral, nil)
		ws.playSoundToAll(wsSoundFlagsRespawned)
	}
	ws.bothFlagsKept = false
}

// respawnFlagAfterDrop is BattlegroundWS::RespawnFlagAfterDrop (BattlegroundWS.cpp:277).
func (ws *warsongGulch) respawnFlagAfterDrop(ctx context.Context, team uint32) {
	if ws.status != BGStatusInProgress {
		return
	}
	index := bgTeamIndex(team)
	ws.respawnFlag(ctx, team, false)
	ws.spawnObject(wsObjectFlagA+index, bgRespawnImmediately)
	ws.sendBroadcastText(ctx, wsTextFlagsPlaced, chatBGSystemNeutral, nil)
	ws.playSoundToAll(wsSoundFlagsRespawned)
	if guid := ws.droppedFlags[index]; guid != 0 {
		ws.server.despawnDynamicGameObjectInInstance(ws.mapID, ws.instanceID, guid)
	}
	ws.droppedFlags[index] = 0
	ws.bothFlagsKept = false
}

func (ws *warsongGulch) removeAssaultAura(sess *session) {
	switch ws.debuffState {
	case 1:
		sess.removeAura(wsSpellFocused)
	case 2:
		sess.removeAura(wsSpellBrutal)
	}
}

// playerCapturedFlag is BattlegroundWS::EventPlayerCapturedFlag (BattlegroundWS.cpp:303-404).
func (ws *warsongGulch) playerCapturedFlag(ctx context.Context, sess *session) {
	if ws.status != BGStatusInProgress {
		return
	}
	sess.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
	team := sessionTeam(sess)
	own := bgTeamIndex(team)
	flag := 1 - own
	if ws.flagKeepers[flag] == 0 {
		return
	}
	ws.flagKeepers[flag] = 0
	ws.flagState[flag] = wsFlagWaitRespawn
	sess.removeAura([2]uint32{wsSpellAllyFlag, wsSpellHordeFlag}[flag])
	ws.removeAssaultAura(sess)
	if ws.teamScores[own] < wsMaxTeamScore {
		ws.teamScores[own]++
	}
	ws.playSoundToAll([2]uint32{wsSoundCapturedAlliance, wsSoundCapturedHorde}[own])
	ws.rewardReputationToTeam(ctx, [2]uint32{890, 889}[own], ws.reputationCapture, team)
	ws.rewardHonorToTeam(ctx, ws.bonusHonorFromKill(2), team)
	ws.spawnObject(wsObjectFlagH, uint32(wsFlagRespawnTime))
	ws.spawnObject(wsObjectFlagA, uint32(wsFlagRespawnTime))
	ws.sendBroadcastText(ctx, [2]uint32{wsTextHordeFlagCaptured, wsTextAllyFlagCaptured}[own], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[own], sess)
	ws.updateFlagState(team, 1)
	ws.updateWorldState([2]uint32{wsStateCapturesA, wsStateCapturesH}[own], ws.teamScores[own])
	ws.publish()
	ws.zone.updatePlayerScore(ctx, sess, bgScoreFlagCaptures, 1)
	ws.lastCaptureTeam = team
	winner := uint32(0)
	if ws.teamScores[0] == wsMaxTeamScore {
		winner = teamAlliance
	}
	if ws.teamScores[1] == wsMaxTeamScore {
		winner = teamHorde
	}
	if winner == 0 {
		ws.flagTimers[flag] = wsFlagRespawnTime
		return
	}
	ws.updateWorldState(wsStateUnkAlliance, 0)
	ws.updateWorldState(wsStateUnkHorde, 0)
	ws.updateWorldState(wsStateFlagAlliance, 1)
	ws.updateWorldState(wsStateFlagHorde, 1)
	ws.updateWorldState(wsStateTimerActive, 0)
	winHonor := uint32(20)
	if ws.holiday {
		winHonor = 60
	}
	ws.rewardHonorToTeam(ctx, winHonor, winner)
	ws.zone.end(ctx, winner)
}

// playerDroppedFlag is BattlegroundWS::EventPlayerDroppedFlag (BattlegroundWS.cpp:406-505).
func (ws *warsongGulch) playerDroppedFlag(ctx context.Context, sess *session) {
	team := sessionTeam(sess)
	flag := 1 - bgTeamIndex(team)
	if ws.flagKeepers[flag] != sess.playerGUID {
		return
	}
	ws.flagKeepers[flag] = 0
	sess.removeAura([2]uint32{wsSpellAllyFlag, wsSpellHordeFlag}[flag])
	if ws.status != BGStatusInProgress {
		return
	}
	ws.removeAssaultAura(sess)
	ws.flagState[flag] = wsFlagOnGround
	ws.publish()
	sess.castSpellDirect(ctx, [2]uint32{wsSpellAllyDrop, wsSpellHordeDrop}[flag], sess.playerGUID)
	sess.castSpellDirect(ctx, spellRecentlyDroppedFlag, sess.playerGUID)
	ws.updateFlagState(team, 1)
	ws.sendBroadcastText(ctx, [2]uint32{wsTextAllyFlagDropped, wsTextHordeFlagDropped}[flag], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[flag], sess)
	ws.updateWorldState([2]uint32{wsStateUnkAlliance, wsStateUnkHorde}[flag], ^uint32(0))
	ws.flagDropTimers[flag] = wsFlagDropTime
}

// playerClickedOnFlag is BattlegroundWS::EventPlayerClickedOnFlag (BattlegroundWS.cpp:507-625).
func (ws *warsongGulch) playerClickedOnFlag(ctx context.Context, sess *session, object dynamicGameObjectState) {
	if ws.status != BGStatusInProgress {
		return
	}
	team := sessionTeam(sess)
	own := bgTeamIndex(team)
	for flag := range 2 {
		if own != flag && ws.flagState[flag] == wsFlagOnBase && ws.objects[wsObjectFlagA+flag].guid == object.GUID {
			ws.pickUpFlag(ctx, sess, flag)
			sess.startTimedAchievement(timedTypeSpellTarget, [2]uint32{wsTimerAllyPicked, wsTimerHordePicked}[flag])
			if ws.flagState[1-flag] == wsFlagOnPlayer {
				ws.bothFlagsKept = true
			}
		}
	}
	for flag, flagTeam := range [2]uint32{teamAlliance, teamHorde} {
		if ws.flagState[flag] != wsFlagOnGround || object.Entry != [2]uint32{wsGroundFlagA, wsGroundFlagH}[flag] || !withinFlagReach(sess, object) {
			continue
		}
		if own != flag {
			ws.pickUpFlag(ctx, sess, flag)
			switch ws.debuffState {
			case 1:
				sess.castSpellDirect(ctx, wsSpellFocused, sess.playerGUID)
			case 2:
				sess.castSpellDirect(ctx, wsSpellBrutal, sess.playerGUID)
			}
			continue
		}
		ws.sendBroadcastText(ctx, [2]uint32{wsTextAllyFlagReturned, wsTextHordeFlagReturned}[flag], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[flag], sess)
		ws.updateFlagState(bgOtherTeam(flagTeam), wsFlagWaitRespawn)
		ws.respawnFlag(ctx, flagTeam, false)
		ws.spawnObject(wsObjectFlagA+flag, bgRespawnImmediately)
		ws.playSoundToAll(wsSoundFlagReturned)
		ws.zone.updatePlayerScore(ctx, sess, bgScoreFlagReturns, 1)
		ws.bothFlagsKept = false
	}
	sess.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
}

// pickUpFlag is the shared pick-up arm of EventPlayerClickedOnFlag for the flag of team index flag.
func (ws *warsongGulch) pickUpFlag(ctx context.Context, sess *session, flag int) {
	ws.sendBroadcastText(ctx, [2]uint32{wsTextAllyFlagPicked, wsTextHordeFlagPicked}[flag], [2]uint8{chatBGSystemHorde, chatBGSystemAlliance}[flag], sess)
	ws.playSoundToAll([2]uint32{wsSoundAllyFlagPicked, wsSoundHordeFlagPicked}[flag])
	ws.spawnObject(wsObjectFlagA+flag, bgRespawnOneDay)
	ws.flagKeepers[flag] = sess.playerGUID
	ws.flagState[flag] = wsFlagOnPlayer
	ws.updateFlagState([2]uint32{teamHorde, teamAlliance}[flag], wsFlagOnPlayer)
	ws.updateWorldState([2]uint32{wsStateUnkAlliance, wsStateUnkHorde}[flag], 1)
	ws.publish()
	sess.castSpellDirect(ctx, [2]uint32{wsSpellAllyFlag, wsSpellHordeFlag}[flag], sess.playerGUID)
}

// withinFlagReach is player->IsWithinDistInMap(target_obj, 10).
func withinFlagReach(sess *session, object dynamicGameObjectState) bool {
	return sess.player.Map == object.Map && distance3D(sess.player.X, sess.player.Y, sess.player.Z, object.X, object.Y, object.Z) < 10+float64(sess.player.CombatReach)
}

// removePlayer is BattlegroundWS::RemovePlayer (BattlegroundWS.cpp:627).
func (ws *warsongGulch) removePlayer(ctx context.Context, sess *session, guid uint64, _ uint32) {
	for flag, team := range [2]uint32{teamAlliance, teamHorde} {
		if ws.flagKeepers[flag] == 0 || ws.flagKeepers[flag] != guid {
			continue
		}
		if sess != nil {
			ws.playerDroppedFlag(ctx, sess)
			continue
		}
		ws.flagKeepers[flag] = 0
		ws.respawnFlag(ctx, team, false)
	}
}

// updateFlagState is BattlegroundWS::UpdateFlagState (BattlegroundWS.cpp:655).
func (ws *warsongGulch) updateFlagState(team, value uint32) {
	ws.updateWorldState([2]uint32{wsStateFlagAlliance, wsStateFlagHorde}[bgTeamIndex(team)], value)
}

// handleAreaTrigger is BattlegroundWS::HandleAreaTrigger (BattlegroundWS.cpp:671); the buff triggers do nothing there either.
func (ws *warsongGulch) handleAreaTrigger(ctx context.Context, sess *session, trigger uint32) {
	if ws.status != BGStatusInProgress {
		return
	}
	switch trigger {
	case 3646:
		if ws.flagState[1] != wsFlagOnBase && ws.flagState[0] == wsFlagOnBase && ws.flagKeepers[1] == sess.playerGUID {
			ws.playerCapturedFlag(ctx, sess)
		}
	case 3647:
		if ws.flagState[0] != wsFlagOnBase && ws.flagState[1] == wsFlagOnBase && ws.flagKeepers[0] == sess.playerGUID {
			ws.playerCapturedFlag(ctx, sess)
		}
	}
}

// setup is BattlegroundWS::SetupBattleground (BattlegroundWS.cpp:732-790).
func (ws *warsongGulch) setup(ctx context.Context) bool {
	for i, object := range wsObjects {
		if !ws.addObject(ctx, i, object.entry, object.x, object.y, object.z, object.o, object.rotation) {
			return false
		}
	}
	return ws.addSpiritGuide(ctx, 0, wsGraveMainA, 3.124139, teamAlliance) && ws.addSpiritGuide(ctx, 1, wsGraveMainH, 3.193953, teamHorde)
}

// resetZone is BattlegroundWS::Reset (BattlegroundWS.cpp:792).
func (ws *warsongGulch) resetZone() {
	bg := ws.battleground
	*ws = warsongGulch{battleground: bg, reputationCapture: 35, honorWinKills: 1, honorEndKills: 2}
	bg.teamScores = [2]uint32{}
	if bg.server.isBGWeekend(context.Background(), bg.typeID) {
		ws.reputationCapture, ws.honorWinKills, ws.honorEndKills = 45, 3, 4
	}
}

// end is BattlegroundWS::EndBattleground (BattlegroundWS.cpp:833).
func (ws *warsongGulch) end(ctx context.Context, winner uint32) {
	if winner != 0 {
		ws.rewardHonorToTeam(ctx, ws.bonusHonorFromKill(ws.honorWinKills), winner)
	}
	ws.rewardHonorToTeam(ctx, ws.bonusHonorFromKill(ws.honorEndKills), teamAlliance)
	ws.rewardHonorToTeam(ctx, ws.bonusHonorFromKill(ws.honorEndKills), teamHorde)
	ws.battleground.end(ctx, winner)
}

// killPlayer is BattlegroundWS::HandleKillPlayer (BattlegroundWS.cpp:847).
func (ws *warsongGulch) killPlayer(ctx context.Context, victim, killer *session) {
	if ws.status != BGStatusInProgress {
		return
	}
	ws.playerDroppedFlag(ctx, victim)
	ws.battleground.killPlayer(ctx, victim, killer)
}

// updatePlayerScore is BattlegroundWS::UpdatePlayerScore (BattlegroundWS.cpp:857).
func (ws *warsongGulch) updatePlayerScore(ctx context.Context, sess *session, kind, value uint32) bool {
	if !ws.battleground.updatePlayerScore(ctx, sess, kind, value) {
		return false
	}
	switch kind {
	case bgScoreFlagCaptures:
		sess.updateAchievementCriteria(criteriaTypeBGObjective, wsObjectiveCapture, 1)
	case bgScoreFlagReturns:
		sess.updateAchievementCriteria(criteriaTypeBGObjective, wsObjectiveReturn, 1)
	}
	return true
}

// closestGraveyard is BattlegroundWS::GetClosestGraveyard (BattlegroundWS.cpp:877): the flag room until the gates open.
func (ws *warsongGulch) closestGraveyard(view *battlegroundView, sess *session) uint32 {
	index := bgTeamIndex(sessionTeam(sess))
	if view.Status == BGStatusInProgress {
		return [2]uint32{wsGraveMainA, wsGraveMainH}[index]
	}
	return [2]uint32{wsGraveFlagroomA, wsGraveFlagroomH}[index]
}

// initialWorldStates is BattlegroundWS::FillInitialWorldStates (BattlegroundWS.cpp:903).
func (ws *warsongGulch) initialWorldStates() [][2]uint32 {
	carried, shown := [2]uint32{}, [2]uint32{1, 1}
	for i, state := range ws.flagState {
		switch state {
		case wsFlagOnGround:
			carried[i] = ^uint32(0)
		case wsFlagOnPlayer:
			carried[i], shown[i] = 1, 2
		}
	}
	states := [][2]uint32{{wsStateCapturesA, ws.teamScores[0]}, {wsStateCapturesH, ws.teamScores[1]}, {wsStateUnkAlliance, carried[0]}, {wsStateUnkHorde, carried[1]}, {wsStateCapturesMax, wsMaxTeamScore}}
	if ws.status == BGStatusInProgress {
		states = append(states, [2]uint32{wsStateTimerActive, 1}, [2]uint32{wsStateTimer, 25 - ws.minutesElapsed})
	} else {
		states = append(states, [2]uint32{wsStateTimerActive, 0})
	}
	return append(states, [2]uint32{wsStateFlagHorde, shown[1]}, [2]uint32{wsStateFlagAlliance, shown[0]})
}

// prematureWinner is BattlegroundWS::GetPrematureWinner (BattlegroundWS.cpp:944).
func (ws *warsongGulch) prematureWinner() uint32 {
	if ws.teamScores[0] > ws.teamScores[1] {
		return teamAlliance
	}
	if ws.teamScores[1] > ws.teamScores[0] {
		return teamHorde
	}
	return ws.battleground.prematureWinner()
}

func (ws *warsongGulch) setDroppedFlag(guid uint64, team uint32) {
	ws.droppedFlags[bgTeamIndex(team)] = guid
}

func (ws *warsongGulch) fillView(view *battlegroundView) {
	view.FlagKeepers, view.FlagState = ws.flagKeepers, ws.flagState
}
