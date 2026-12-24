package world

import (
	"context"
	"math"
	"math/rand"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// BattlegroundAB.h:24-240.
const (
	ABMapID uint32 = 529

	abNodes                  = 5
	abSpiritAlliance         = 5
	abSpiritHorde            = 6
	abAllNodes               = 7
	abNodeNeutral     uint8  = 0
	abNodeContested   uint8  = 1
	abNodeOccupied    uint8  = 3
	abCapturingTime   uint32 = 60000
	abBannerDelay     uint32 = 2000
	abNearVictory     uint32 = 1400
	abMaxTeamScore    uint32 = 1600
	abObjectiveAttack uint32 = 122
	abObjectiveDefend uint32 = 123
	abEventStart      uint32 = 9158
	abObjectAuraAlly         = 5
	abObjectContested        = 7
	abObjectGateA            = 40
	abObjectGateH            = 41
	abObjectBuffs            = 42
	abObjectMax              = 57

	abStateResourcesA    uint32 = 1776
	abStateResourcesH    uint32 = 1777
	abStateBasesH        uint32 = 1778
	abStateBasesA        uint32 = 1779
	abStateResourcesMax  uint32 = 1780
	abStateResourcesWarn uint32 = 1955
	abStateUnknown       uint32 = 1861

	abTextNearVictoryA      uint32 = 10598
	abTextNearVictoryH      uint32 = 10599
	abSoundClaimed          uint32 = 8192
	abSoundCapturedAlliance uint32 = 8173
	abSoundCapturedHorde    uint32 = 8213
	abSoundAssaultedA       uint32 = 8212
	abSoundAssaultedH       uint32 = 8174
	abSoundNearVictory      uint32 = 8456
)

var (
	abNodeStates    = [abNodes]uint32{1767, 1782, 1772, 1792, 1787}
	abNodeIcons     = [abNodes]uint32{1842, 1846, 1845, 1844, 1843}
	abStateOffsets  = [abNodes]uint32{0, 2, 3, 0, 1}
	abTickIntervals = [6]uint32{0, 12000, 9000, 6000, 3000, 1000}
	abTickPoints    = [6]uint32{0, 10, 10, 10, 10, 30}
	abGraveyards    = [abAllNodes]uint32{895, 894, 893, 897, 896, 898, 899}
	// abNodeObjects lists the eight objects of a node after its own neutral banner.
	abNodeObjects = [7]uint32{180059, 180061, 180058, 180060, 180100, 180101, 180102}
	// abNodePositions holds the banner positions by node.
	abNodePositions = [abNodes][4]float32{
		{1166.785, 1200.132, -56.70859, 0.9075713},
		{977.0156, 1046.616, -44.80923, -2.600541},
		{806.1821, 874.2723, -55.99371, -2.303835},
		{856.1419, 1148.902, 11.18469, -2.303835},
		{1146.923, 848.1782, -110.917, -0.7330382},
	}
	abGates = [2]wsObjectSpawn{
		{180255, 1284.597, 1281.167, -15.97792, 0.7068594, [4]float32{0.012957, -0.060288, 0.344959, 0.93659}},
		{180256, 708.0903, 708.4479, -17.8342, -2.391099, [4]float32{0.050291, 0.015127, 0.929217, -0.365784}},
	}
	abBuffPositions = [abNodes][4]float32{
		{1185.566, 1184.629, -56.36329, 2.303831},
		{990.1131, 1008.73, -42.60328, 0.8203033},
		{818.0089, 842.3543, -56.54062, 3.176533},
		{808.8463, 1185.417, 11.92161, 5.619962},
		{1147.091, 816.8362, -98.39896, 6.056293},
	}
	abSpiritGuides = [abAllNodes][4]float32{
		{1200.03, 1171.09, -56.47, 5.15},
		{1017.43, 960.61, -42.95, 4.88},
		{833.00, 793.00, -57.25, 5.27},
		{775.17, 1206.40, 15.79, 1.90},
		{1207.48, 787.00, -83.36, 5.51},
		{1354.05, 1275.48, -11.30, 4.77},
		{714.61, 646.15, -10.87, 4.34},
	}
)

// abNodeText holds the broadcast texts of a node, each by the acting team's index.
type abNodeText struct {
	assaulted, taken, defended, claims [2]uint32
}

var abNodeTexts = [abNodes]abNodeText{
	{[2]uint32{10199, 10200}, [2]uint32{10203, 10204}, [2]uint32{10201, 10202}, [2]uint32{10286, 10287}},
	{[2]uint32{10211, 10212}, [2]uint32{10213, 10214}, [2]uint32{10215, 10216}, [2]uint32{10290, 10291}},
	{[2]uint32{10217, 10218}, [2]uint32{10219, 10220}, [2]uint32{10221, 10222}, [2]uint32{10288, 10289}},
	{[2]uint32{10224, 10225}, [2]uint32{10226, 10227}, [2]uint32{10228, 10229}, [2]uint32{10284, 10285}},
	{[2]uint32{10230, 10231}, [2]uint32{10232, 10233}, [2]uint32{10234, 10235}, [2]uint32{10282, 10283}},
}

type abBannerTimer struct {
	timer     uint32
	kind      uint8
	teamIndex int
}

// arathiBasin is BattlegroundAB (BattlegroundAB.h:243).
type arathiBasin struct {
	*battleground
	nodes, prevNodes                [abNodes]uint8
	bannerTimers                    [abNodes]abBannerTimer
	nodeTimers                      [abNodes]uint32
	lastTick                        [2]uint32
	honorTicks, reputationTicks     [2]uint32
	honorPerTick, reputationPerTick uint32
	informedNearVictory             bool
	disadvantage                    [2]bool
}

// newArathiBasin is the BattlegroundAB constructor (BattlegroundAB.cpp:38-66).
func newArathiBasin(bg *battleground) battlegroundZone {
	bg.buffChange = true
	bg.objects, bg.creatures = make([]battlegroundObject, abObjectMax), make([]uint64, abAllNodes+abNodes)
	return &arathiBasin{battleground: bg}
}

// postUpdate is BattlegroundAB::PostUpdateImpl (BattlegroundAB.cpp:70-194).
func (ab *arathiBasin) postUpdate(ctx context.Context, diff uint32) {
	if ab.status != BGStatusInProgress {
		return
	}
	owned := [2]int{}
	for node := range ab.nodes {
		if banner := &ab.bannerTimers[node]; banner.timer > diff {
			banner.timer -= diff
		} else if banner.timer != 0 {
			banner.timer = 0
			ab.createBanner(node, banner.kind, banner.teamIndex, false)
		}
		if ab.nodeTimers[node] > diff {
			ab.nodeTimers[node] -= diff
		} else if ab.nodeTimers[node] != 0 {
			ab.nodeTimers[node] = 0
			team := int(ab.nodes[node] - 1)
			ab.prevNodes[node] = ab.nodes[node]
			ab.nodes[node] += 2
			ab.deleteBanner(node, abNodeContested, team)
			ab.createBanner(node, abNodeOccupied, team, true)
			ab.sendNodeUpdate(node)
			ab.nodeOccupied(ctx, node, team)
			ab.sendNodeText(ctx, abNodeTexts[node].taken, team, nil)
			ab.playSoundToAll([2]uint32{abSoundCapturedAlliance, abSoundCapturedHorde}[team])
		}
		if ab.nodes[node] >= abNodeOccupied {
			owned[ab.nodes[node]-abNodeOccupied]++
		}
	}
	for index, team := range [2]uint32{teamAlliance, teamHorde} {
		if owned[index] == 0 {
			continue
		}
		if ab.lastTick[index] += diff; ab.lastTick[index] <= abTickIntervals[owned[index]] {
			continue
		}
		ab.lastTick[index] -= abTickIntervals[owned[index]]
		points := abTickPoints[owned[index]]
		ab.teamScores[index] += points
		ab.honorTicks[index] += points
		ab.reputationTicks[index] += points
		if ab.reputationTicks[index] >= ab.reputationPerTick {
			ab.rewardReputationToTeam(ctx, [2]uint32{509, 510}[index], 10, team)
			ab.reputationTicks[index] -= ab.reputationPerTick
		}
		if ab.honorTicks[index] >= ab.honorPerTick {
			ab.rewardHonorToTeam(ctx, ab.bonusHonorFromKill(1), team)
			ab.honorTicks[index] -= ab.honorPerTick
		}
		if !ab.informedNearVictory && ab.teamScores[index] > abNearVictory {
			ab.sendBroadcastText(ctx, [2]uint32{abTextNearVictoryA, abTextNearVictoryH}[index], chatBGSystemNeutral, nil)
			ab.playSoundToAll(abSoundNearVictory)
			ab.informedNearVictory = true
		}
		ab.teamScores[index] = min(ab.teamScores[index], abMaxTeamScore)
		ab.updateWorldState([2]uint32{abStateResourcesA, abStateResourcesH}[index], ab.teamScores[index])
		if ab.teamScores[index] > ab.teamScores[1-index]+500 {
			ab.disadvantage[1-index] = true
		}
	}
	if ab.teamScores[0] >= abMaxTeamScore {
		ab.zone.end(ctx, teamAlliance)
	} else if ab.teamScores[1] >= abMaxTeamScore {
		ab.zone.end(ctx, teamHorde)
	}
}

// startingEventCloseDoors is BattlegroundAB::StartingEventCloseDoors (BattlegroundAB.cpp:196).
func (ab *arathiBasin) startingEventCloseDoors(ctx context.Context) {
	for i := range abObjectGateA {
		ab.spawnObject(i, bgRespawnOneDay)
	}
	for i := abObjectBuffs; i < abObjectMax; i++ {
		ab.spawnObject(i, bgRespawnOneDay)
	}
	for _, gate := range [2]int{abObjectGateA, abObjectGateH} {
		ab.doorClose(gate)
		ab.spawnObject(gate, bgRespawnImmediately)
	}
	ab.nodeOccupied(ctx, abSpiritAlliance, 0)
	ab.nodeOccupied(ctx, abSpiritHorde, 1)
}

// startingEventOpenDoors is BattlegroundAB::StartingEventOpenDoors (BattlegroundAB.cpp:215).
func (ab *arathiBasin) startingEventOpenDoors(context.Context) {
	for node := range abNodes {
		ab.spawnObject(node*8, bgRespawnImmediately)
	}
	for node := range abNodes {
		ab.spawnObject(abObjectBuffs+rand.Intn(3)+node*3, bgRespawnImmediately)
	}
	ab.doorOpen(abObjectGateA)
	ab.doorOpen(abObjectGateH)
	ab.startTimedAchievement(timedTypeEvent, abEventStart)
}

// addPlayer is BattlegroundAB::AddPlayer (BattlegroundAB.cpp:235).
func (ab *arathiBasin) addPlayer(ctx context.Context, sess *session) {
	ab.battleground.addPlayer(ctx, sess)
	ab.server.createBGScoreRow(bgScoreKey{MapID: ab.mapID, InstanceID: ab.instanceID}, sess.playerGUID)
}

// handleAreaTrigger is BattlegroundAB::HandleAreaTrigger (BattlegroundAB.cpp:245).
func (ab *arathiBasin) handleAreaTrigger(ctx context.Context, sess *session, trigger uint32) {
	if ab.status != BGStatusInProgress {
		return
	}
	switch trigger {
	case 3948:
		ab.useExit(ctx, sess, teamAlliance)
	case 3949:
		ab.useExit(ctx, sess, teamHorde)
	}
}

// useExit is the exit portal arm of HandleAreaTrigger: only the portal's own team leaves through it.
func (bg *battleground) useExit(ctx context.Context, sess *session, team uint32) {
	if sessionTeam(sess) == team {
		bg.server.bgManager.leaveBattleground(ctx, sess, true)
		return
	}
	name := "Alliance"
	if team == teamHorde {
		name = "Horde"
	}
	_ = sess.write(uint16(protocol.OpcodeSMSG_AREA_TRIGGER_MESSAGE), protocol.BuildAreaTriggerMessage("Only The "+name+" can use that portal"), true)
}

// bannerAura is the aura object shown with a contested or occupied banner.
func (ab *arathiBasin) bannerAura(node int, kind uint8, team int) int {
	if kind == abNodeOccupied {
		return node*8 + abObjectAuraAlly + team
	}
	return node*8 + abObjectContested
}

// createBanner is BattlegroundAB::_CreateBanner (BattlegroundAB.cpp:286).
func (ab *arathiBasin) createBanner(node int, kind uint8, team int, delay bool) {
	if delay {
		ab.bannerTimers[node] = abBannerTimer{abBannerDelay, kind, team}
		return
	}
	ab.setBanner(node, kind, team, bgRespawnImmediately)
}

// deleteBanner is BattlegroundAB::_DelBanner (BattlegroundAB.cpp:309).
func (ab *arathiBasin) deleteBanner(node int, kind uint8, team int) {
	ab.setBanner(node, kind, team, bgRespawnOneDay)
}

func (ab *arathiBasin) setBanner(node int, kind uint8, team int, respawn uint32) {
	ab.spawnObject(node*8+int(kind)+team, respawn)
	if kind != abNodeNeutral {
		ab.spawnObject(ab.bannerAura(node, kind, team), respawn)
	}
}

func (ab *arathiBasin) sendNodeText(ctx context.Context, texts [2]uint32, team int, source *session) {
	ab.sendBroadcastText(ctx, texts[team], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[team], source)
}

// ownedNodes counts each team's occupied nodes.
func (ab *arathiBasin) ownedNodes() (owned [2]uint32) {
	for _, state := range ab.nodes {
		if state >= abNodeOccupied {
			owned[state-abNodeOccupied]++
		}
	}
	return
}

// initialWorldStates is BattlegroundAB::FillInitialWorldStates (BattlegroundAB.cpp:323).
func (ab *arathiBasin) initialWorldStates() [][2]uint32 {
	states := make([][2]uint32, 0, 32)
	flag := func(set bool) uint32 {
		if set {
			return 1
		}
		return 0
	}
	for node, state := range ab.nodes {
		states = append(states, [2]uint32{abNodeIcons[node], flag(state == abNodeNeutral)})
	}
	for node, state := range ab.nodes {
		for kind := uint8(1); kind < abNodes; kind++ {
			states = append(states, [2]uint32{abNodeStates[node] + abStateOffsets[kind], flag(state == kind)})
		}
	}
	owned := ab.ownedNodes()
	return append(states, [2]uint32{abStateBasesA, owned[0]}, [2]uint32{abStateBasesH, owned[1]}, [2]uint32{abStateResourcesMax, abMaxTeamScore}, [2]uint32{abStateResourcesWarn, abNearVictory}, [2]uint32{abStateResourcesA, ab.teamScores[0]}, [2]uint32{abStateResourcesH, ab.teamScores[1]}, [2]uint32{abStateUnknown, 2})
}

// sendNodeUpdate is BattlegroundAB::_SendNodeUpdate (BattlegroundAB.cpp:361).
func (ab *arathiBasin) sendNodeUpdate(node int) {
	if previous := ab.prevNodes[node]; previous != abNodeNeutral {
		ab.updateWorldState(abNodeStates[node]+abStateOffsets[previous], 0)
	} else {
		ab.updateWorldState(abNodeIcons[node], 0)
	}
	ab.updateWorldState(abNodeStates[node]+abStateOffsets[ab.nodes[node]], 1)
	owned := ab.ownedNodes()
	ab.updateWorldState(abStateBasesA, owned[0])
	ab.updateWorldState(abStateBasesH, owned[1])
}

// nodeOccupied is BattlegroundAB::_NodeOccupied (BattlegroundAB.cpp:387).
func (ab *arathiBasin) nodeOccupied(ctx context.Context, node, team int) {
	guide, teamID := abSpiritGuides[node], [2]uint32{teamAlliance, teamHorde}[team]
	if !ab.addSpiritGuideAt(ctx, node, guide[0], guide[1], guide[2], guide[3], teamID) && ab.server.Logger != nil {
		ab.server.Logger.Error("battleground spirit guide missing", "node", node, "team", teamID, "instance", ab.instanceID)
	}
	if node >= abNodes {
		return
	}
	captured := 0
	for i, state := range ab.nodes {
		if state == uint8(team)+abNodeOccupied && ab.nodeTimers[i] == 0 {
			captured++
		}
	}
	if captured >= 5 {
		ab.castSpellOnTeam(ctx, bgSpellQuestReward5Bases, teamID)
	}
	if captured >= 4 {
		ab.castSpellOnTeam(ctx, bgSpellQuestReward4Bases, teamID)
	}
	ab.addHonorTrigger(ctx, node+abAllNodes, abNodePositions[node], team, bgSpellHonorableDefender25)
}

// nodeDeOccupied is BattlegroundAB::_NodeDeOccupied (BattlegroundAB.cpp:424).
func (ab *arathiBasin) nodeDeOccupied(ctx context.Context, node int) {
	ab.delCreature(ctx, node+abAllNodes)
	ab.relocateDeadPlayers(ab.creatures[node])
	ab.delCreature(ctx, node)
}

// playerClickedOnFlag is BattlegroundAB::EventPlayerClickedOnFlag (BattlegroundAB.cpp:441-590).
func (ab *arathiBasin) playerClickedOnFlag(ctx context.Context, sess *session, _ dynamicGameObjectState) {
	if ab.status != BGStatusInProgress {
		return
	}
	node := 0
	for ; node < abNodes; node++ {
		position := abNodePositions[node]
		if distance3D(sess.player.X, sess.player.Y, sess.player.Z, position[0], position[1], position[2]) < 10+float64(sess.player.CombatReach) {
			break
		}
	}
	if node == abNodes {
		return
	}
	team, state := bgTeamIndex(sessionTeam(sess)), ab.nodes[node]
	if state != abNodeNeutral && uint8(team) != state%2 {
		return
	}
	sess.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
	texts, sound := abNodeTexts[node], [2]uint32{abSoundAssaultedA, abSoundAssaultedH}[team]
	contest := func(oldKind uint8, oldTeam int, text [2]uint32) {
		ab.zone.updatePlayerScore(ctx, sess, bgScoreBasesAssaulted, 1)
		ab.prevNodes[node], ab.nodes[node] = state, uint8(team)+abNodeContested
		ab.deleteBanner(node, oldKind, oldTeam)
		ab.createBanner(node, abNodeContested, team, true)
		ab.sendNodeUpdate(node)
		if oldKind == abNodeOccupied {
			ab.nodeDeOccupied(ctx, node)
		}
		ab.nodeTimers[node] = abCapturingTime
		ab.sendNodeText(ctx, text, team, sess)
	}
	switch {
	case state == abNodeNeutral:
		contest(abNodeNeutral, 0, texts.claims)
		sound = abSoundClaimed
	case state >= abNodeOccupied:
		contest(abNodeOccupied, 1-team, texts.assaulted)
	case ab.prevNodes[node] < abNodeOccupied:
		contest(abNodeContested, 1-team, texts.assaulted)
	default:
		ab.zone.updatePlayerScore(ctx, sess, bgScoreBasesDefended, 1)
		ab.prevNodes[node], ab.nodes[node] = state, uint8(team)+abNodeOccupied
		ab.deleteBanner(node, abNodeContested, 1-team)
		ab.createBanner(node, abNodeOccupied, team, true)
		ab.sendNodeUpdate(node)
		ab.nodeTimers[node] = 0
		ab.nodeOccupied(ctx, node, team)
		ab.sendNodeText(ctx, texts.defended, team, sess)
		ab.sendNodeText(ctx, texts.taken, team, nil)
	}
	ab.playSoundToAll(sound)
}

// prematureWinner is BattlegroundAB::GetPrematureWinner (BattlegroundAB.cpp:592).
func (ab *arathiBasin) prematureWinner() uint32 {
	owned := ab.ownedNodes()
	if owned[0] > owned[1] {
		return teamAlliance
	}
	if owned[1] > owned[0] {
		return teamHorde
	}
	return ab.battleground.prematureWinner()
}

// setup is BattlegroundAB::SetupBattleground (BattlegroundAB.cpp:611-655).
func (ab *arathiBasin) setup(ctx context.Context) bool {
	turn := func(o float32) [4]float32 {
		sin, cos := math.Sincos(float64(o / 2))
		return [4]float32{0, 0, float32(sin), float32(cos)}
	}
	for node, position := range abNodePositions {
		for i, entry := range append([]uint32{180087 + uint32(node)}, abNodeObjects[:]...) {
			if !ab.addObject(ctx, node*8+i, entry, position[0], position[1], position[2], position[3], turn(position[3])) {
				return false
			}
		}
	}
	for i, gate := range abGates {
		if !ab.addObject(ctx, abObjectGateA+i, gate.entry, gate.x, gate.y, gate.z, gate.o, gate.rotation) {
			return false
		}
	}
	for node, position := range abBuffPositions {
		for i, entry := range bgBuffEntries {
			ab.addObject(ctx, abObjectBuffs+node*3+i, entry, position[0], position[1], position[2], position[3], turn(position[3]))
		}
	}
	return true
}

// resetZone is BattlegroundAB::Reset (BattlegroundAB.cpp:657).
func (ab *arathiBasin) resetZone() {
	bg := ab.battleground
	*ab = arathiBasin{battleground: bg, honorPerTick: 260, reputationPerTick: 160}
	bg.teamScores = [2]uint32{}
	if bg.server.isBGWeekend(context.Background(), bg.typeID) {
		ab.honorPerTick, ab.reputationPerTick = 160, 120
	}
}

// end is BattlegroundAB::EndBattleground (BattlegroundAB.cpp:693).
func (ab *arathiBasin) end(ctx context.Context, winner uint32) {
	if winner != 0 {
		ab.rewardHonorToTeam(ctx, ab.bonusHonorFromKill(1), winner)
	}
	ab.rewardHonorToTeam(ctx, ab.bonusHonorFromKill(1), teamHorde)
	ab.rewardHonorToTeam(ctx, ab.bonusHonorFromKill(1), teamAlliance)
	ab.battleground.end(ctx, winner)
}

// closestGraveyard is BattlegroundAB::GetClosestGraveyard (BattlegroundAB.cpp:707): the nearest occupied node, or the team's start.
func (ab *arathiBasin) closestGraveyard(view *battlegroundView, sess *session) uint32 {
	team := bgTeamIndex(sessionTeam(sess))
	grave, nearest := abGraveyards[abSpiritAlliance+team], float32(999999)
	for node, state := range view.Nodes[:abNodes] {
		if state != uint8(team)+abNodeOccupied {
			continue
		}
		loc, found, err := ab.server.Data.WorldSafeLoc(abGraveyards[node])
		if err != nil || !found {
			continue
		}
		dx, dy := loc.X-sess.player.X, loc.Y-sess.player.Y
		if distance := dx*dx + dy*dy; distance < nearest {
			grave, nearest = abGraveyards[node], distance
		}
	}
	return grave
}

// updatePlayerScore is BattlegroundAB::UpdatePlayerScore (BattlegroundAB.cpp:750).
func (ab *arathiBasin) updatePlayerScore(ctx context.Context, sess *session, kind, value uint32) bool {
	if !ab.battleground.updatePlayerScore(ctx, sess, kind, value) {
		return false
	}
	switch kind {
	case bgScoreBasesAssaulted:
		sess.updateAchievementCriteria(criteriaTypeBGObjective, abObjectiveAttack, 1)
	case bgScoreBasesDefended:
		sess.updateAchievementCriteria(criteriaTypeBGObjective, abObjectiveDefend, 1)
	}
	return true
}

// fillView publishes the nodes and the facts behind IsAllNodesControlledByTeam and the resilient victory check (BattlegroundAB.cpp:770-795).
func (ab *arathiBasin) fillView(view *battlegroundView) {
	copy(view.Nodes[:], ab.nodes[:])
	view.Disadvantage = ab.disadvantage
	owned := ab.ownedNodes()
	view.AllNodes = [2]bool{owned[0] == abNodes, owned[1] == abNodes}
}
