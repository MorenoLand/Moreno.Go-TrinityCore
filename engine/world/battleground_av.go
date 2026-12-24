package world

import (
	"context"
	"math/rand"
)

// BattlegroundAV.h:24-1500.
const (
	AVMapID uint32 = 30

	avScoreInitial      int32  = 600
	avNearLose          int32  = 120
	avKillBoss          uint32 = 4
	avRepBoss           uint32 = 350
	avKillCaptain       uint32 = 3
	avRepCaptain        uint32 = 125
	avResCaptain        int32  = 100
	avKillTower         uint32 = 3
	avRepTower          uint32 = 12
	avResTower          int32  = 75
	avSurvivorKills     uint32 = 2
	avCaptureTime       uint32 = 240000
	avSnowfallFirstTime uint32 = 300000
	avMineTickTime      int32  = 45000
	avMineReclaimTime   uint32 = 1200000
	avEventStart        uint32 = 9166
	avActionBuffYell    int32  = -30001

	avTextStartOneMinute  uint32 = 10638
	avTextStartHalfMinute uint32 = 10639
	avTextBattleHasBegun  uint32 = 10640
	avTextNearLoseA       uint32 = 23210
	avTextNearLoseH       uint32 = 23211
	avSoundNearVictory    uint32 = 8456

	avStateScoreA     uint32 = 3127
	avStateScoreH     uint32 = 3128
	avStateShowScoreH uint32 = 3133
	avStateShowScoreA uint32 = 3134
	avStateSnowfallN  uint32 = 1966

	avSpellBossQuest uint32 = 23658
	avBuffArmor      uint32 = 21163
	avBuffCaptainA   uint32 = 23693
	avBuffCaptainH   uint32 = 22751
	avFactionH       uint32 = 729
	avFactionA       uint32 = 730

	avObjectMineSupplyN uint32 = 178785
	avObjectMineSupplyS uint32 = 178784
	avObjectAuraA       uint32 = 180421
	avObjectAuraH       uint32 = 180422
	avObjectAuraN       uint32 = 180423
	avObjectGate        uint32 = 180424
	avObjectFire        uint32 = 179065
	avObjectSmoke       uint32 = 179066
	avObjectSnowfallN   uint32 = 180418
)

const (
	avNodes            = 15
	avNodeStoneheart   = 2
	avNodeSnowfall     = 3
	avNodeHut          = 6
	avNodeDunBaldarS   = 7
	avNodeStoneBunker  = 10
	avNodeIceTower     = 11
	avPointAssaulted   = 1
	avPointDestroyed   = 2
	avPointControlled  = 3
	avMineNorth        = 0
	avMineSouth        = 1
	avSlotFlagN        = 44
	avSlotDoorH        = 45
	avSlotDoorA        = 46
	avSlotAuraN        = 47
	avSlotAuraA        = 48
	avSlotTowerFlag    = 67
	avSlotTowerAura    = 83
	avSlotBurn         = 99
	avSlotBurnBuilding = 179
	avSlotSnowA        = 199
	avSlotSnowPA       = 203
	avSlotSnowH        = 207
	avSlotSnowPH       = 211
	avSlotSupplyN      = 215
	avSlotSupplyS      = 225
	avObjectSlots      = 237
	avPlaceTowerTop    = 15
	avPlaceBurn        = 23
	avPlaceBuilding    = 103
	avPlaceSnow        = 123
	avPlaceSupply      = 127
	avCreaturePlaces   = 321
	avStaticPlaces     = 123
	avCreatureDefense  = 9
	avCreatureMarshal  = 69
	avCreatureHerald   = 301
	avCreatureTriggers = 302
	avTriggerCaptainA  = 317
	avTriggerBossA     = 318
	avTriggerCaptainH  = 319
	avTriggerBossH     = 320

	avInfoTowerDefenseA = 4
	avInfoCaptainA      = 5
	avInfoBossA         = 6
	avInfoDefenseH      = 7
	avInfoTowerDefenseH = 11
	avInfoCaptainH      = 12
	avInfoBossH         = 13
	avInfoMarshal       = 14
	avInfoHerald        = 47

	avHeraldColdtooth    = 61
	avHeraldIrondeep     = 62
	avHeraldCaptainHDead = 65
	avHeraldCaptainADead = 66
)

// avNodeInfo is StaticNodeInfo (BattlegroundAV.h:1498): the herald's lines and the world states, each by the owning team's index.
type avNodeInfo struct {
	captureText, attackText    [2]uint8
	controlState, assaultState [2]uint32
}

// avMinePlaces are the creature slots of a mine: miners, special types and the boss, with the first entry index by owner (neutral, alliance, horde).
type avMinePlaces struct {
	miners, specials [2]int
	boss             int
	entries          [3]int
	worldStates      [3]uint32
}

var (
	avNodeInfos = [avNodes]avNodeInfo{
		{[2]uint8{47, 45}, [2]uint8{48, 46}, [2]uint32{1325, 1327}, [2]uint32{1326, 1328}},
		{[2]uint8{1, 3}, [2]uint8{2, 4}, [2]uint32{1333, 1334}, [2]uint32{1335, 1336}},
		{[2]uint8{55, 53}, [2]uint8{56, 54}, [2]uint32{1302, 1301}, [2]uint32{1304, 1303}},
		{[2]uint8{5, 7}, [2]uint8{6, 8}, [2]uint32{1341, 1342}, [2]uint32{1343, 1344}},
		{[2]uint8{59, 57}, [2]uint8{60, 58}, [2]uint32{1346, 1347}, [2]uint32{1348, 1349}},
		{[2]uint8{9, 11}, [2]uint8{10, 12}, [2]uint32{1337, 1338}, [2]uint32{1339, 1340}},
		{[2]uint8{51, 49}, [2]uint8{52, 50}, [2]uint32{1329, 1330}, [2]uint32{1331, 1332}},
		{[2]uint8{16, 14}, [2]uint8{15, 13}, [2]uint32{1361, 1370}, [2]uint32{1375, 1378}},
		{[2]uint8{20, 18}, [2]uint8{19, 17}, [2]uint32{1362, 1371}, [2]uint32{1374, 1379}},
		{[2]uint8{24, 22}, [2]uint8{23, 21}, [2]uint32{1363, 1372}, [2]uint32{1376, 1380}},
		{[2]uint8{28, 26}, [2]uint8{27, 25}, [2]uint32{1364, 1373}, [2]uint32{1377, 1381}},
		{[2]uint8{44, 42}, [2]uint8{43, 41}, [2]uint32{1368, 1385}, [2]uint32{1390, 1395}},
		{[2]uint8{40, 38}, [2]uint8{39, 37}, [2]uint32{1367, 1384}, [2]uint32{1389, 1394}},
		{[2]uint8{36, 34}, [2]uint8{35, 33}, [2]uint32{1366, 1383}, [2]uint32{1388, 1393}},
		{[2]uint8{32, 30}, [2]uint8{31, 29}, [2]uint32{1365, 1382}, [2]uint32{1387, 1392}},
	}
	avMines = [2]avMinePlaces{
		{[2]int{77, 136}, [2]int{137, 192}, 193, [3]int{22, 26, 30}, [3]uint32{1360, 1358, 1359}},
		{[2]int{194, 250}, [2]int{251, 289}, 300, [3]int{34, 39, 43}, [3]uint32{1357, 1355, 1356}},
	}
	avVermin        = [2]int{290, 299}
	avVerminEntries = [3]int{38, 41, 45}
	avGraveyards    = [9]uint32{751, 689, 729, 169, 749, 690, 750, 611, 610}
	avDoors         = [2]wsObjectSpawn{
		{avObjectGate, 794.6431, -493.4745, 99.77789, -0.122173, [4]float32{0, 0, -0.06104851, 0.9981348}},
		{avObjectGate, -1382.057, -545.9169, 54.90467, 0.7679439, [4]float32{0, 0, 0.3746061, 0.927184}},
	}
)

type avNode struct {
	state                        uint8
	timer                        uint32
	totalOwner, owner, prevOwner uint32
	tower                        bool
}

// alteracValley is BattlegroundAV (BattlegroundAV.h:1623).
type alteracValley struct {
	*battleground
	scores              [2]int32
	questStatus         [2][9]uint32
	nodes               [avNodes]avNode
	mineOwner, minePrev [2]uint32
	mineTimer           int32
	mineReclaim         [2]uint32
	captainBuffTimer    [2]uint32
	captainAlive        [2]bool
	informedNearVictory [2]bool
}

// newAlteracValley is the BattlegroundAV constructor (BattlegroundAV.cpp:40-70). The last object slot keeps the hut's horde aura, whose own slot the first tower flag takes over.
func newAlteracValley(bg *battleground) battlegroundZone {
	bg.objects, bg.creatures = make([]battlegroundObject, avObjectSlots+1), make([]uint64, avCreaturePlaces+avStaticPlaces)
	bg.startTexts = [4]uint32{bg.startTexts[0], avTextStartOneMinute, avTextStartHalfMinute, avTextBattleHasBegun}
	return &alteracValley{battleground: bg}
}

// killPlayer is BattlegroundAV::HandleKillPlayer (BattlegroundAV.cpp:74).
func (av *alteracValley) killPlayer(ctx context.Context, victim, killer *session) {
	if av.status != BGStatusInProgress {
		return
	}
	av.battleground.killPlayer(ctx, victim, killer)
	av.updateScore(ctx, sessionTeam(victim), -1)
}

// killUnit is BattlegroundAV::HandleKillUnit (BattlegroundAV.cpp:83-157).
func (av *alteracValley) killUnit(ctx context.Context, _ uint64, entry uint32, killer *session) {
	if av.status != BGStatusInProgress {
		return
	}
	switch entry {
	case avCreatureEntries[avInfoBossA]:
		av.bossKilled(ctx, avFactionH, teamHorde, avTriggerBossA)
	case avCreatureEntries[avInfoBossH]:
		av.bossKilled(ctx, avFactionA, teamAlliance, avTriggerBossH)
	case avCreatureEntries[avInfoCaptainA]:
		av.captainKilled(ctx, 0)
	case avCreatureEntries[avInfoCaptainH]:
		av.captainKilled(ctx, 1)
	default:
		for mine := range avMines {
			for _, first := range avMines[mine].entries {
				if entry == avCreatureEntries[first+3] {
					av.changeMineOwner(ctx, mine, sessionTeam(killer), false)
					return
				}
			}
		}
	}
}

func (av *alteracValley) bossKilled(ctx context.Context, faction, winner uint32, trigger int) {
	av.castSpellOnTeam(ctx, avSpellBossQuest, winner)
	av.rewardReputationToTeam(ctx, faction, avRepBoss, winner)
	av.rewardHonorToTeam(ctx, av.bonusHonorFromKill(avKillBoss), winner)
	av.zone.end(ctx, winner)
	av.delCreature(ctx, trigger)
}

func (av *alteracValley) captainKilled(ctx context.Context, index int) {
	if !av.captainAlive[index] {
		if av.server.Logger != nil {
			av.server.Logger.Error("battleground captain killed twice", "team", index, "instance", av.instanceID)
		}
		return
	}
	team, enemy := [2]uint32{teamAlliance, teamHorde}[index], [2]uint32{teamHorde, teamAlliance}[index]
	av.captainAlive[index] = false
	av.rewardReputationToTeam(ctx, [2]uint32{avFactionH, avFactionA}[index], avRepCaptain, enemy)
	av.rewardHonorToTeam(ctx, av.bonusHonorFromKill(avKillCaptain), enemy)
	av.updateScore(ctx, team, -avResCaptain)
	for i := range 10 {
		av.spawnObject(avSlotBurnBuilding+index*10+i, bgRespawnImmediately)
	}
	av.delCreature(ctx, [2]int{avTriggerCaptainA, avTriggerCaptainH}[index])
	av.heraldTalk(ctx, [2]uint8{avHeraldCaptainADead, avHeraldCaptainHDead}[index])
}

func (av *alteracValley) heraldTalk(ctx context.Context, group uint8) {
	av.creatureTalk(ctx, avCreatureHerald, group)
}

// questComplete is BattlegroundAV::HandleQuestComplete (BattlegroundAV.cpp:159-261).
func (av *alteracValley) questComplete(ctx context.Context, questID uint32, sess *session) {
	if av.status != BGStatusInProgress {
		return
	}
	team := sessionTeam(sess)
	index := bgTeamIndex(team)
	status := &av.questStatus[index]
	switch questID {
	case 7223, 6781, 7224, 6741:
		status[0] += 20
		if status[0] != 500 && status[0] != 1000 && status[0] != 1500 {
			return
		}
		for node := range avNodeHut + 1 {
			if av.nodes[node].owner == team && av.nodes[node].state == avPointControlled {
				av.depopulateNode(ctx, node)
				av.populateNode(ctx, node)
			}
		}
	case 6942, 6825:
		status[1]++
		av.rewardReputationToTeam(ctx, uint32(index), 1, team)
	case 6941, 6826:
		status[2]++
		av.rewardReputationToTeam(ctx, uint32(index), 1, team)
	case 6943, 6827:
		status[3]++
		av.rewardReputationToTeam(ctx, uint32(index), 1, team)
	case 7386, 7385:
		status[4] += 10
	case 6881, 6801:
		status[4]++
	case 5892, 5893:
		status[5]++
	case 6982, 6985:
		status[6]++
	case 7026, 7002:
		status[7]++
	case 7027, 7001:
		status[8]++
	}
}

// updateScore is BattlegroundAV::UpdateScore (BattlegroundAV.cpp:263); a negative amount removes reinforcements.
func (av *alteracValley) updateScore(ctx context.Context, team uint32, points int32) {
	index := bgTeamIndex(team)
	av.scores[index] += points
	av.updateWorldState([2]uint32{avStateScoreA, avStateScoreH}[index], uint32(av.scores[index]))
	if points >= 0 {
		return
	}
	if av.scores[index] < 1 {
		av.scores[index] = 0
		av.zone.end(ctx, bgOtherTeam(team))
	} else if !av.informedNearVictory[index] && av.scores[index] < avNearLose {
		av.sendBroadcastText(ctx, [2]uint32{avTextNearLoseA, avTextNearLoseH}[index], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[index], nil)
		av.playSoundToAll(avSoundNearVictory)
		av.informedNearVictory[index] = true
	}
}

// addAVCreature is BattlegroundAV::AddAVCreature (BattlegroundAV.cpp:289-364). The graveyard defenders' wander data goes to a spawn id they do not have, so they stand still.
func (av *alteracValley) addAVCreature(ctx context.Context, info, slot int) {
	var entry uint32
	var position [4]float32
	if slot >= avCreaturePlaces {
		static := avStaticCreatures[slot-avCreaturePlaces]
		entry, position = avStaticCreatureEntries[int(static[4])], [4]float32(static[:4])
	} else {
		entry, position = avCreatureEntries[info], avCreaturePositions[slot]
	}
	if av.addCreature(ctx, slot, entry, position) == nil {
		return
	}
	trigger, index := 0, 0
	switch entry {
	case avCreatureEntries[avInfoCaptainA]:
		trigger = avTriggerCaptainA
	case avCreatureEntries[avInfoBossA]:
		trigger = avTriggerBossA
	case avCreatureEntries[avInfoCaptainH]:
		trigger, index = avTriggerCaptainH, 1
	case avCreatureEntries[avInfoBossH]:
		trigger, index = avTriggerBossH, 1
	default:
		return
	}
	if trigger == avTriggerCaptainA || trigger == avTriggerCaptainH {
		av.creatureSpawns[slot].respawnDelay = bgRespawnOneDay
	}
	av.addHonorTrigger(ctx, trigger, avCreaturePositions[trigger], index, bgSpellHonorableDefender25)
}

// postUpdate is BattlegroundAV::PostUpdateImpl (BattlegroundAV.cpp:366-422).
func (av *alteracValley) postUpdate(ctx context.Context, diff uint32) {
	if av.status != BGStatusInProgress {
		return
	}
	for index := range av.captainAlive {
		if !av.captainAlive[index] {
			continue
		}
		if av.captainBuffTimer[index] > diff {
			av.captainBuffTimer[index] -= diff
			continue
		}
		av.castSpellOnTeam(ctx, [2]uint32{avBuffCaptainA, avBuffCaptainH}[index], [2]uint32{teamAlliance, teamHorde}[index])
		av.creatureDoAction(ctx, avCreaturePlaces+[2]int{61, 59}[index], avActionBuffYell)
		av.captainBuffTimer[index] = 120000 + uint32(rand.Intn(5))*60000
	}
	av.mineTimer -= int32(diff)
	for mine, owner := range av.mineOwner {
		if owner == 0 {
			continue
		}
		if av.mineTimer <= 0 {
			av.updateScore(ctx, owner, 1)
		}
		if av.mineReclaim[mine] > diff {
			av.mineReclaim[mine] -= diff
		} else {
			av.changeMineOwner(ctx, mine, 0, false)
		}
	}
	if av.mineTimer <= 0 {
		av.mineTimer = avMineTickTime
	}
	for node := range av.nodes {
		if av.nodes[node].state != avPointAssaulted {
			continue
		}
		if av.nodes[node].timer > diff {
			av.nodes[node].timer -= diff
		} else {
			av.pointDestroyed(ctx, node)
		}
	}
}

// startingEventCloseDoors is BattlegroundAV::StartingEventCloseDoors (BattlegroundAV.cpp:424).
func (av *alteracValley) startingEventCloseDoors(context.Context) {
	av.doorClose(avSlotDoorA)
	av.doorClose(avSlotDoorH)
}

// startingEventOpenDoors is BattlegroundAV::StartingEventOpenDoors (BattlegroundAV.cpp:430).
func (av *alteracValley) startingEventOpenDoors(ctx context.Context) {
	for slot := avSlotSupplyN; slot < avObjectSlots; slot++ {
		av.spawnObject(slot, bgRespawnImmediately)
	}
	for mine := range avMines {
		av.changeMineOwner(ctx, mine, 0, true)
	}
	av.updateWorldState(avStateShowScoreH, 1)
	av.updateWorldState(avStateShowScoreA, 1)
	av.doorOpen(avSlotDoorH)
	av.doorOpen(avSlotDoorA)
	av.startTimedAchievement(timedTypeEvent, avEventStart)
}

// addPlayer is BattlegroundAV::AddPlayer (BattlegroundAV.cpp:450).
func (av *alteracValley) addPlayer(ctx context.Context, sess *session) {
	av.battleground.addPlayer(ctx, sess)
	av.server.createBGScoreRow(bgScoreKey{MapID: av.mapID, InstanceID: av.instanceID}, sess.playerGUID)
}

// end is BattlegroundAV::EndBattleground (BattlegroundAV.cpp:456). A surviving horde tower adds its kills to the alliance reputation, as in the original.
func (av *alteracValley) end(ctx context.Context, winner uint32) {
	var kills, reputation [2]uint32
	for node := avNodeDunBaldarS; node < avNodes; node++ {
		if av.nodes[node].state != avPointControlled {
			continue
		}
		if av.nodes[node].owner == teamAlliance {
			reputation[0] += avRepTower
			kills[0] += avSurvivorKills
		} else {
			reputation[0] += avSurvivorKills
			kills[1] += avSurvivorKills
		}
	}
	for index, team := range [2]uint32{teamAlliance, teamHorde} {
		if av.captainAlive[index] {
			kills[index] += avSurvivorKills
			reputation[index] += avRepCaptain
		}
		if reputation[index] != 0 {
			av.rewardReputationToTeam(ctx, [2]uint32{avFactionA, avFactionH}[index], reputation[index], team)
		}
		if kills[index] != 0 {
			av.rewardHonorToTeam(ctx, av.bonusHonorFromKill(kills[index]), team)
		}
	}
	av.battleground.end(ctx, winner)
}

// removePlayer is BattlegroundAV::RemovePlayer (BattlegroundAV.cpp:496).
func (av *alteracValley) removePlayer(_ context.Context, sess *session, _ uint64, _ uint32) {
	if sess == nil {
		return
	}
	for _, spellID := range [3]uint32{avBuffArmor, avBuffCaptainA, avBuffCaptainH} {
		sess.removeAura(spellID)
	}
}

// handleAreaTrigger is BattlegroundAV::HandleAreaTrigger (BattlegroundAV.cpp:509).
func (av *alteracValley) handleAreaTrigger(ctx context.Context, sess *session, trigger uint32) {
	if av.status != BGStatusInProgress {
		return
	}
	switch trigger {
	case 95, 2608:
		av.useExit(ctx, sess, teamAlliance)
	case 2606:
		av.useExit(ctx, sess, teamHorde)
	}
}

// updatePlayerScore is BattlegroundAV::UpdatePlayerScore (BattlegroundAV.cpp:543).
func (av *alteracValley) updatePlayerScore(ctx context.Context, sess *session, kind, value uint32) bool {
	if !av.battleground.updatePlayerScore(ctx, sess, kind, value) {
		return false
	}
	objective := uint32(0)
	switch kind {
	case bgScoreGraveyardsAssaulted:
		objective = 63
	case bgScoreGraveyardsDefended:
		objective = 65
	case bgScoreTowersAssaulted:
		objective = 61
	case bgScoreTowersDefended:
		objective = 64
	default:
		return true
	}
	sess.updateAchievementCriteria(criteriaTypeBGObjective, objective, 1)
	return true
}

// pointDestroyed is BattlegroundAV::EventPlayerDestroyedPoint (BattlegroundAV.cpp:568): an assault that ran its time.
func (av *alteracValley) pointDestroyed(ctx context.Context, node int) {
	object, point := av.objectThroughNode(node), &av.nodes[node]
	av.spawnObject(object, bgRespawnOneDay)
	point.totalOwner, point.prevOwner, point.state, point.timer = point.owner, point.owner, avPointControlled, 0
	if point.tower {
		point.state = avPointDestroyed
	}
	av.updateNodeWorldState(node)
	owner := point.owner
	index := bgTeamIndex(owner)
	if point.tower {
		tower := node - avNodeDunBaldarS
		av.delCreature(ctx, avCreatureMarshal+tower)
		for i := range 10 {
			av.spawnObject(avSlotBurn+tower*10+i, bgRespawnImmediately)
		}
		av.updateScore(ctx, bgOtherTeam(owner), -avResTower)
		av.rewardReputationToTeam(ctx, [2]uint32{avFactionA, avFactionH}[index], avRepTower, owner)
		av.rewardHonorToTeam(ctx, av.bonusHonorFromKill(avKillTower), owner)
		av.spawnObject(avSlotTowerAura+index+2*tower, bgRespawnOneDay)
		av.spawnObject(avSlotTowerFlag+index+2*tower, bgRespawnOneDay)
	} else {
		av.spawnObject(object+[2]int{-11, 11}[index], bgRespawnImmediately)
		av.spawnObject(avSlotAuraN+3*node, bgRespawnOneDay)
		av.spawnObject(avSlotAuraA+index+3*node, bgRespawnImmediately)
		av.populateNode(ctx, node)
		if node == avNodeSnowfall {
			av.swapSnowfallFlags([2]int{avSlotSnowPA, avSlotSnowPH}[index], [2]int{avSlotSnowA, avSlotSnowH}[index])
		}
	}
	av.heraldTalk(ctx, avNodeInfos[node].captureText[index])
}

func (av *alteracValley) swapSnowfallFlags(gone, shown int) {
	for i := range 4 {
		av.spawnObject(gone+i, bgRespawnOneDay)
		av.spawnObject(shown+i, bgRespawnImmediately)
	}
}

// mineOwnerIndex orders the owners as the mine tables do: neutral, alliance, horde.
func mineOwnerIndex(owner uint32) int {
	if owner == 0 {
		return 0
	}
	return bgTeamIndex(owner) + 1
}

// changeMineOwner is BattlegroundAV::ChangeMineOwner (BattlegroundAV.cpp:622-709).
func (av *alteracValley) changeMineOwner(ctx context.Context, mine int, team uint32, initial bool) {
	if av.mineOwner[mine] == team && !initial {
		return
	}
	av.minePrev[mine], av.mineOwner[mine] = av.mineOwner[mine], team
	places, owner := avMines[mine], mineOwnerIndex(team)
	if !initial {
		if mine == avMineSouth {
			for slot := avVermin[0]; slot <= avVermin[1]; slot++ {
				av.delCreature(ctx, slot)
			}
		}
		last := places.boss
		for slot := places.miners[0]; slot <= last; slot++ {
			av.delCreature(ctx, slot)
		}
	}
	av.sendMineWorldStates(mine)
	if mine == avMineSouth {
		for slot := avVermin[0]; slot <= avVermin[1]; slot++ {
			av.addAVCreature(ctx, avVerminEntries[owner], slot)
		}
	}
	miner := places.entries[owner]
	for slot := places.miners[0]; slot <= places.miners[1]; slot++ {
		av.addAVCreature(ctx, miner, slot)
	}
	for slot := places.specials[0]; slot <= places.specials[1]; slot++ {
		av.addAVCreature(ctx, miner+1+rand.Intn(2), slot)
	}
	av.addAVCreature(ctx, miner+3, places.boss)
	if team == 0 {
		if mine == avMineSouth {
			av.creatureTalk(ctx, places.boss, 0)
		}
		return
	}
	av.mineReclaim[mine] = avMineReclaimTime
	av.heraldTalk(ctx, [2]uint8{avHeraldIrondeep, avHeraldColdtooth}[mine]+uint8(bgTeamIndex(team))*2)
}

// populateNode is BattlegroundAV::PopulateNode (BattlegroundAV.cpp:720).
func (av *alteracValley) populateNode(ctx context.Context, node int) {
	index := bgTeamIndex(av.nodes[node].owner)
	info := [2]int{avInfoTowerDefenseA, avInfoTowerDefenseH}[index]
	if !av.nodes[node].tower {
		info = [2]int{0, avInfoDefenseH}[index] + int(min(av.questStatus[index][0]/500, 3))
		av.delCreature(ctx, node)
		guide := avCreaturePositions[node]
		if !av.addSpiritGuideAt(ctx, node, guide[0], guide[1], guide[2], guide[3], av.nodes[node].owner) && av.server.Logger != nil {
			av.server.Logger.Error("battleground spirit guide missing", "node", node, "instance", av.instanceID)
		}
	}
	for i := range 4 {
		av.addAVCreature(ctx, info, avCreatureDefense+4*node+i)
	}
	av.addHonorTrigger(ctx, avCreatureTriggers+node, avCreaturePositions[avCreatureTriggers+node], index, bgSpellHonorableDefender25)
}

// depopulateNode is BattlegroundAV::DePopulateNode (BattlegroundAV.cpp:774).
func (av *alteracValley) depopulateNode(ctx context.Context, node int) {
	for i := range 4 {
		av.delCreature(ctx, avCreatureDefense+4*node+i)
	}
	if !av.nodes[node].tower {
		av.delCreature(ctx, node)
	}
	av.delCreature(ctx, avCreatureTriggers+node)
}

// nodeThroughObject is BattlegroundAV::GetNodeThroughObject (BattlegroundAV.cpp:789), or -1.
func (av *alteracValley) nodeThroughObject(object int) int {
	switch {
	case object < 0 || object > avSlotFlagN:
		return -1
	case object <= 10:
		return object
	case object <= 17:
		return object - 11
	case object <= 21:
		return object - 7
	case object <= 32:
		return object - 22
	case object <= 39:
		return object - 33
	case object <= 43:
		return object - 29
	}
	return avNodeSnowfall
}

// objectThroughNode is BattlegroundAV::GetObjectThroughNode (BattlegroundAV.cpp:811): the banner a node shows now.
func (av *alteracValley) objectThroughNode(node int) int {
	assaulted := av.nodes[node].state == avPointAssaulted
	switch av.nodes[node].owner {
	case teamAlliance:
		if !assaulted {
			return node
		}
		if node <= avNodeHut {
			return node + 11
		}
		return node + 7
	case teamHorde:
		if assaulted {
			return node + 22
		}
		if node <= avNodeHut {
			return node + 33
		}
		return node + 29
	}
	return avSlotFlagN
}

// playerClickedOnFlag is BattlegroundAV::EventPlayerClickedOnFlag (BattlegroundAV.cpp:851).
func (av *alteracValley) playerClickedOnFlag(ctx context.Context, sess *session, object dynamicGameObjectState) {
	if av.status != BGStatusInProgress {
		return
	}
	slot := av.objectSlot(object.GUID)
	if av.nodeThroughObject(slot) < 0 {
		return
	}
	switch object.Entry {
	case 178925, 178365, 178943, 178364, avObjectSnowfallN:
		av.playerAssaultsPoint(ctx, sess, slot)
	case 178940, 179286, 179435, 179287:
		av.playerDefendsPoint(ctx, sess, slot)
	}
}

// showTowerFlag shows a team's flag and aura on top of a tower and hides the other team's.
func (av *alteracValley) showTowerFlag(node, index int) {
	first := 2 * (node - avNodeDunBaldarS)
	for _, slot := range [2]int{avSlotTowerAura, avSlotTowerFlag} {
		for team, respawn := range [2][2]uint32{{bgRespawnImmediately, bgRespawnOneDay}, {bgRespawnOneDay, bgRespawnImmediately}}[index] {
			av.spawnObject(slot+first+team, respawn)
		}
	}
}

// playerDefendsPoint is BattlegroundAV::EventPlayerDefendsPoint (BattlegroundAV.cpp:882).
func (av *alteracValley) playerDefendsPoint(ctx context.Context, sess *session, object int) {
	node, team := av.nodeThroughObject(object), sessionTeam(sess)
	point := &av.nodes[node]
	if point.owner == team || point.state != avPointAssaulted {
		return
	}
	if point.totalOwner == 0 {
		av.playerAssaultsPoint(ctx, sess, object)
		return
	}
	if point.prevOwner != team {
		if av.server.Logger != nil {
			av.server.Logger.Error("battleground point defended by the wrong team", "node", node, "team", team, "instance", av.instanceID)
		}
		return
	}
	index := bgTeamIndex(team)
	av.spawnObject(object+[2]int{-22, 22}[index], bgRespawnImmediately)
	if !point.tower {
		av.spawnObject(avSlotAuraN+3*node, bgRespawnOneDay)
		av.spawnObject(avSlotAuraA+index+3*node, bgRespawnImmediately)
	}
	av.spawnObject(object, bgRespawnOneDay)
	point.prevOwner, point.owner, point.state, point.timer = point.owner, team, avPointControlled, 0
	av.populateNode(ctx, node)
	av.updateNodeWorldState(node)
	if point.tower {
		av.showTowerFlag(node, index)
	} else if node == avNodeSnowfall {
		av.swapSnowfallFlags([2]int{avSlotSnowPH, avSlotSnowPA}[index], [2]int{avSlotSnowA, avSlotSnowH}[index])
	}
	av.heraldTalk(ctx, avNodeInfos[node].captureText[index])
	kind := bgScoreGraveyardsDefended
	if point.tower {
		kind = bgScoreTowersDefended
	}
	av.zone.updatePlayerScore(ctx, sess, kind, 1)
}

// playerAssaultsPoint is BattlegroundAV::EventPlayerAssaultsPoint (BattlegroundAV.cpp:952).
func (av *alteracValley) playerAssaultsPoint(ctx context.Context, sess *session, object int) {
	node, team := av.nodeThroughObject(object), sessionTeam(sess)
	point, index := &av.nodes[node], bgTeamIndex(team)
	if point.owner == team || point.totalOwner == team {
		return
	}
	if node == avNodeSnowfall {
		if object == avSlotFlagN {
			if point.owner != 0 || point.totalOwner != 0 {
				return
			}
			av.spawnObject([2]int{14, 25}[index], bgRespawnImmediately)
			av.spawnObject(avSlotAuraN+3*node, bgRespawnImmediately)
		} else if point.totalOwner == 0 {
			if point.state == avPointControlled {
				return
			}
			av.spawnObject(object+[2]int{-11, 11}[index], bgRespawnImmediately)
		}
		gone := [2]int{avSlotSnowH, avSlotSnowA}
		if point.state == avPointAssaulted {
			gone = [2]int{avSlotSnowPH, avSlotSnowPA}
		}
		av.swapSnowfallFlags(gone[index], [2]int{avSlotSnowPA, avSlotSnowPH}[index])
	}
	if point.totalOwner != 0 {
		av.spawnObject(object+[2]int{-22, 22}[index], bgRespawnImmediately)
		if point.tower {
			av.showTowerFlag(node, index)
		} else {
			av.spawnObject(avSlotAuraN+3*node, bgRespawnImmediately)
			av.spawnObject(avSlotAuraA+bgTeamIndex(point.owner)+3*node, bgRespawnOneDay)
			av.relocateDeadPlayers(av.creatures[node])
		}
		av.depopulateNode(ctx, node)
	}
	av.spawnObject(object, bgRespawnOneDay)
	point.timer = avCaptureTime
	if point.prevOwner == 0 {
		point.timer = avSnowfallFirstTime
	}
	point.prevOwner, point.owner, point.state = point.owner, team, avPointAssaulted
	av.updateNodeWorldState(node)
	av.heraldTalk(ctx, avNodeInfos[node].attackText[index])
	kind := bgScoreGraveyardsAssaulted
	if point.tower {
		kind = bgScoreTowersAssaulted
	}
	av.zone.updatePlayerScore(ctx, sess, kind, 1)
}

// nodeWorldStates lists a node's four map icons: assaulted and held by the alliance, then by the horde.
func (av *alteracValley) nodeWorldStates(node int) (states [4][2]uint32) {
	info, point := avNodeInfos[node], av.nodes[node]
	for index, team := range [2]uint32{teamAlliance, teamHorde} {
		states[index*2][0], states[index*2+1][0] = info.assaultState[index], info.controlState[index]
		if point.owner != team {
			continue
		}
		if point.state == avPointAssaulted {
			states[index*2][1] = 1
		} else if point.state >= avPointDestroyed {
			states[index*2+1][1] = 1
		}
	}
	return
}

func (av *alteracValley) snowfallNeutral() uint32 {
	if av.nodes[avNodeSnowfall].owner == 0 {
		return 1
	}
	return 0
}

// initialWorldStates is BattlegroundAV::FillInitialWorldStates (BattlegroundAV.cpp:1035).
func (av *alteracValley) initialWorldStates() [][2]uint32 {
	states := make([][2]uint32, 0, 4*avNodes+5)
	for node := range av.nodes {
		icons := av.nodeWorldStates(node)
		states = append(states, icons[:]...)
	}
	shown := uint32(0)
	if av.status == BGStatusInProgress {
		shown = 1
	}
	return append(states, [2]uint32{avStateSnowfallN, av.snowfallNeutral()}, [2]uint32{avStateScoreA, uint32(av.scores[0])}, [2]uint32{avStateScoreH, uint32(av.scores[1])}, [2]uint32{avStateShowScoreA, shown}, [2]uint32{avStateShowScoreH, shown})
}

// worldStatesRequested sends the mine icons, which FillInitialWorldStates leaves out of its packet (BattlegroundAV.cpp:1065).
func (av *alteracValley) worldStatesRequested() {
	av.sendMineWorldStates(avMineNorth)
	av.sendMineWorldStates(avMineSouth)
}

// updateNodeWorldState is BattlegroundAV::UpdateNodeWorldState (BattlegroundAV.cpp:1069).
func (av *alteracValley) updateNodeWorldState(node int) {
	for _, state := range av.nodeWorldStates(node) {
		av.updateWorldState(state[0], state[1])
	}
	if node == avNodeSnowfall {
		av.updateWorldState(avStateSnowfallN, av.snowfallNeutral())
	}
}

// sendMineWorldStates is BattlegroundAV::SendMineWorldStates (BattlegroundAV.cpp:1086).
func (av *alteracValley) sendMineWorldStates(mine int) {
	owner, previous := mineOwnerIndex(av.mineOwner[mine]), mineOwnerIndex(av.minePrev[mine])
	av.updateWorldState(avMines[mine].worldStates[owner], 1)
	if previous != owner {
		av.updateWorldState(avMines[mine].worldStates[previous], 0)
	}
}

// closestGraveyard is BattlegroundAV::GetClosestGraveyard (BattlegroundAV.cpp:1118).
func (av *alteracValley) closestGraveyard(view *battlegroundView, sess *session) uint32 {
	index := bgTeamIndex(sessionTeam(sess))
	distance := func(id uint32) (float32, bool) {
		loc, found, err := av.server.Data.WorldSafeLoc(id)
		if err != nil || !found {
			return 0, false
		}
		dx, dy := loc.X-sess.player.X, loc.Y-sess.player.Y
		return dx*dx + dy*dy, true
	}
	grave := avGraveyards[7+index]
	nearest, found := distance(grave)
	if !found {
		return 0
	}
	for node := range avNodeHut + 1 {
		if view.Nodes[node] != uint8(index)+1 {
			continue
		}
		if away, found := distance(avGraveyards[node]); found && away < nearest {
			grave, nearest = avGraveyards[node], away
		}
	}
	return grave
}

// setup is BattlegroundAV::SetupBattleground (BattlegroundAV.cpp:1148-1423).
func (av *alteracValley) setup(ctx context.Context) bool {
	add := func(slot int, entry uint32, place int) bool {
		position := avObjectPositions[place]
		return av.addObject(ctx, slot, entry, position[0], position[1], position[2], position[3], [4]float32{})
	}
	for i, slot := range [2]int{avSlotDoorA, avSlotDoorH} {
		door := avDoors[i]
		if !av.addObject(ctx, slot, door.entry, door.x, door.y, door.z, door.o, door.rotation) {
			return false
		}
	}
	for node := range avNodes {
		if node <= avNodeHut {
			for i, entry := range [7]uint32{178365, 179286, 179287, 178364, avObjectAuraN, avObjectAuraA, avObjectAuraH} {
				slot := node + i*11
				if i >= 4 {
					slot = avSlotAuraN + node*3 + i - 4
				}
				if !add(slot, entry, node) {
					return false
				}
			}
			continue
		}
		banners, tops := [2]uint32{178925, 179435}, [4]uint32{avObjectAuraA, avObjectAuraN, 178927, 179436}
		slots := [2]int{node, node + 22}
		if node >= avNodeIceTower {
			banners, tops = [2]uint32{178940, 178943}, [4]uint32{avObjectAuraN, avObjectAuraH, 179446, 178955}
			slots = [2]int{node + 7, node + 29}
		} else if node == avNodeDunBaldarS {
			av.objects[avObjectSlots], av.objects[avSlotTowerFlag] = av.objects[avSlotTowerFlag], battlegroundObject{}
		}
		tower := node - avNodeDunBaldarS
		for i := range 2 {
			if !add(slots[i], banners[i], node) || !add(avSlotTowerAura+2*tower+i, tops[i], avPlaceTowerTop+tower) || !add(avSlotTowerFlag+2*tower+i, tops[2+i], avPlaceTowerTop+tower) {
				return false
			}
		}
		for i := range 10 {
			if !add(avSlotBurn+tower*10+i, avObjectFire, avPlaceBurn+tower*10+i) {
				return false
			}
		}
	}
	for i := range 20 {
		entry := avObjectSmoke
		if i%10 >= 5 {
			entry = avObjectFire
		}
		if !add(avSlotBurnBuilding+i, entry, avPlaceBuilding+i) {
			return false
		}
	}
	for slot := avSlotSupplyN; slot < avObjectSlots; slot++ {
		entry := avObjectMineSupplyN
		if slot >= avSlotSupplyS {
			entry = avObjectMineSupplyS
		}
		if !add(slot, entry, avPlaceSupply+slot-avSlotSupplyN) {
			return false
		}
	}
	if !add(avSlotFlagN, avObjectSnowfallN, avNodeSnowfall) {
		return false
	}
	for kind, entry := range [4]uint32{179044, 179424, 179064, 179425} {
		for i := range 4 {
			if !add(avSlotSnowA+kind*4+i, entry, avPlaceSnow+i) {
				return false
			}
		}
	}
	for slot := range avObjectSlots {
		av.spawnObject(slot, bgRespawnOneDay)
	}
	for node := range avNodeStoneheart + 1 {
		av.spawnObject(avSlotAuraA+3*node, bgRespawnImmediately)
		av.spawnObject(node, bgRespawnImmediately)
	}
	for node := avNodeDunBaldarS; node <= avNodeStoneBunker; node++ {
		av.spawnObject(node, bgRespawnImmediately)
	}
	for slot := 37; slot <= 43; slot++ {
		av.spawnObject(slot, bgRespawnImmediately)
		if slot <= 39 {
			av.spawnObject(avSlotAuraA+1+3*av.nodeThroughObject(slot), bgRespawnImmediately)
		}
	}
	for tower := range 8 {
		slot := avSlotTowerFlag + 2*tower
		if tower >= 4 {
			slot++
		}
		av.spawnObject(slot, bgRespawnImmediately)
		av.spawnObject(slot+avSlotTowerAura-avSlotTowerFlag, bgRespawnImmediately)
	}
	for _, slot := range [4]int{avSlotFlagN, avSlotDoorH, avSlotDoorA, avSlotAuraN + 3*avNodeSnowfall} {
		av.spawnObject(slot, bgRespawnImmediately)
	}
	for node := range av.nodes {
		if av.nodes[node].owner != 0 {
			av.populateNode(ctx, node)
		}
	}
	for slot := range avStaticPlaces {
		av.addAVCreature(ctx, 0, avCreaturePlaces+slot)
	}
	for i, team := range [2]uint32{teamAlliance, teamHorde} {
		guide := avCreaturePositions[7+i]
		av.addSpiritGuideAt(ctx, 7+i, guide[0], guide[1], guide[2], guide[3], team)
	}
	for i := range 8 {
		av.addAVCreature(ctx, avInfoMarshal+i, avCreatureMarshal+i)
	}
	av.addAVCreature(ctx, avInfoHerald, avCreatureHerald)
	return true
}

// resetZone is BattlegroundAV::ResetBGSubclass (BattlegroundAV.cpp:1487).
func (av *alteracValley) resetZone() {
	bg := av.battleground
	*av = alteracValley{battleground: bg, mineTimer: avMineTickTime, scores: [2]int32{avScoreInitial, avScoreInitial}, captainAlive: [2]bool{true, true}}
	for i := range av.captainBuffTimer {
		av.captainBuffTimer[i] = 120000 + uint32(rand.Intn(5))*60
	}
	for node := range av.nodes {
		owner := teamAlliance
		if node >= avNodeSnowfall && node <= avNodeHut || node >= avNodeIceTower {
			owner = teamHorde
		}
		av.nodes[node] = avNode{state: avPointControlled, totalOwner: owner, owner: owner, tower: node >= avNodeDunBaldarS}
	}
	av.nodes[avNodeSnowfall].totalOwner, av.nodes[avNodeSnowfall].owner = 0, 0
	for slot := range av.creatures {
		av.delCreature(context.Background(), slot)
	}
}

// perfection is the BG_CRITERIA_CHECK_AV_PERFECTION arm of CheckAchievementCriteriaMeet (BattlegroundAV.cpp:1543): every own tower held, every enemy tower destroyed and the captain alive.
func (av *alteracValley) perfection(index int) bool {
	for node := avNodeDunBaldarS; node < avNodes; node++ {
		own := (node >= avNodeIceTower) == (index == 1)
		if own && (av.nodes[node].state != avPointControlled || bgTeamIndex(av.nodes[node].owner) != index) || !own && av.nodes[node].state != avPointDestroyed {
			return false
		}
	}
	return av.captainAlive[index]
}

// prematureWinner is BattlegroundAV::GetPrematureWinner (BattlegroundAV.cpp:1604).
func (av *alteracValley) prematureWinner() uint32 {
	if av.scores[0] > av.scores[1] {
		return teamAlliance
	}
	if av.scores[1] > av.scores[0] {
		return teamHorde
	}
	return av.battleground.prematureWinner()
}

// fillView publishes the graveyards each team holds as 1 alliance or 2 horde, the mine owners and the perfection check.
func (av *alteracValley) fillView(view *battlegroundView) {
	for node := range avNodeHut + 1 {
		if av.nodes[node].state == avPointControlled && av.nodes[node].owner != 0 {
			view.Nodes[node] = uint8(bgTeamIndex(av.nodes[node].owner)) + 1
		}
	}
	view.MineOwners = av.mineOwner
	view.Perfection = [2]bool{av.perfection(0), av.perfection(1)}
}

// canActivateBattlegroundObject is Battleground::CanActivateGO (BattlegroundAV.cpp:708): a mine's supplies belong to the team that holds it.
func (s *session) canActivateBattlegroundObject(entry uint32) bool {
	bg := s.liveBattleground()
	if bg == nil || bg.randomTypeID != 1 || entry != avObjectMineSupplyN && entry != avObjectMineSupplyS {
		return true
	}
	owners := bg.view.Load().MineOwners
	if entry == avObjectMineSupplyN {
		return owners[avMineNorth] == sessionTeam(s)
	}
	return owners[avMineSouth] == sessionTeam(s)
}
