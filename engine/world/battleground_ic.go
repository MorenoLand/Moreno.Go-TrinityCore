package world

import "context"

// BattlegroundIC.h:24-1000.
const (
	ICMapID uint32 = 628

	icObjectAllianceBanner  = 0
	icObjectAllianceGate    = 1
	icObjectDocksBanner     = 31
	icObjectHumanPortcullis = 32
	icObjectHumanGateFX     = 34
	icObjectAllianceKeep    = 38
	icObjectOrcPortcullis   = 39
	icObjectHangarBanner    = 49
	icObjectHordeBanner     = 50
	icObjectHordeGate       = 51
	icObjectHordeKeep       = 54
	icObjectQuarryBanner    = 55
	icObjectWorkshopBanner  = 60
	icObjectRefineryBanner  = 61
	icObjectHugeBombs       = 62
	icObjectOrcGateFX       = 70
	icObjectWorkshopBombs   = 73
	icObjectHangarPortals   = 75
	icObjectHangarEffects   = 78
	icObjectTeleporters     = 81
	icObjectTeleportEffects = 93
	icObjectSlots           = 105

	icCreatureAgmar        = 0
	icCreatureHalford      = 1
	icCreatureKeepCannons  = 10
	icFixedCreatures       = 34
	icCreatureSiegeEngine  = 34
	icCreatureDemolishers  = 36
	icCreatureGlaives      = 44
	icCreatureCatapults    = 48
	icCreatureTrigger      = 56
	icCreatureCaptains     = 57
	icCreatureSpiritGuides = 59
	icCreatureSlots        = 66

	icNodeRefinery = 0
	icNodeQuarry   = 1
	icNodeDocks    = 2
	icNodeHangar   = 3
	icNodeWorkshop = 4
	icNodeKeepA    = 5
	icNodeKeepH    = 6
	icNodes        = 7
	icNeutral      = 2

	icStateConflict   = 1
	icStateControlled = 3

	icReinforcements        = 300
	icWorkshopTime   uint32 = 180000
	icDocksTime      uint32 = 180000
	icResourceTime   uint32 = 45000
	icCloseDoorsTime uint32 = 20000
	icBannerTime     uint32 = 60000
	icBombRespawn           = 10
	icResourceHonor  uint32 = 12
	icWinnerHonor    uint32 = 500
	icActionGunship  int32  = 1

	icSpellRefinery         uint32 = 68719
	icSpellQuarry           uint32 = 68720
	icSpellDestroyedVehicle uint32 = 68357
	icSpellBackDoor         uint32 = 68502

	icEntryAgmar      uint32 = 34922
	icEntryHalford    uint32 = 34924
	icEntryDemolisher uint32 = 34775
	icEntryCatapult   uint32 = 34793
	icEntryTrigger    uint32 = 34984
	icEntryBombs      uint32 = 195237

	icStateReinforceSetA uint32 = 4221
	icStateReinforceSetH uint32 = 4222
	icStateReinforce     uint32 = 4226

	icUnitFlagCannotSwim uint32 = 0x4000
)

// icGate is one fortress gate with the states and the text of GetWorldStateFromGateEntry and DestroyGate (BattlegroundIC.h:975, .cpp:792).
type icGate struct {
	entry, closed, open, text uint32
	team                      int
}

type icNodeInfo struct {
	object     int
	owner      int
	banners    [4]uint32
	texts      [4]uint32
	states     [5]uint32
	firstState int
}

var (
	icFactions   = [2]uint32{1732, 1735}
	icGates      = [6]icGate{{195494, 4317, 4322, 35409, 1}, {195496, 4318, 4321, 35411, 1}, {195495, 4319, 4320, 35413, 1}, {195700, 4328, 4323, 35410, 0}, {195699, 4327, 4324, 35412, 0}, {195698, 4326, 4325, 35414, 0}}
	icGateOrder  = [6]int{4, 5, 3, 0, 1, 2}
	icSiege      = [2]uint32{34776, 35069}
	icGlaives    = [2]uint32{34802, 35273}
	icCannons    = [2]uint32{34929, 34935}
	icCaptains   = [2]uint32{34960, 35003}
	icGunships   = [2]uint32{195121, 195276}
	icPortals    = [2]uint32{195320, 195326}
	icPortalGlow = [2]uint32{195705, 195706}
	// icNodeInfos joins nodePointInitial and ICNodes (BattlegroundIC.h:910-960). Banners: alliance, alliance contested, horde, horde contested. Texts: assaulted, defended, taken by alliance, taken by horde.
	icNodeInfos = [icNodes]icNodeInfo{
		{icObjectRefineryBanner, icNeutral, [4]uint32{195339, 195340, 195341, 195342}, [4]uint32{35377, 35378, 35379, 35380}, [5]uint32{4311, 4315, 4312, 4314, 4313}, 0},
		{icObjectQuarryBanner, icNeutral, [4]uint32{195334, 195335, 195336, 195337}, [4]uint32{35373, 35374, 35375, 35376}, [5]uint32{4306, 4310, 4307, 4309, 4308}, 0},
		{icObjectDocksBanner, icNeutral, [4]uint32{195153, 195154, 195155, 195156}, [4]uint32{35365, 35366, 35367, 35368}, [5]uint32{4301, 4305, 4302, 4304, 4303}, 0},
		{icObjectHangarBanner, icNeutral, [4]uint32{195132, 195144, 195130, 195145}, [4]uint32{35369, 35370, 35371, 35372}, [5]uint32{4296, 4300, 4297, 4299, 4298}, 0},
		{icObjectWorkshopBanner, icNeutral, [4]uint32{195149, 195150, 195151, 195152}, [4]uint32{35278, 35286, 35279, 35280}, [5]uint32{4294, 4228, 4293, 4229, 4230}, 0},
		{icObjectAllianceBanner, 0, [4]uint32{195396, 195397, 195398, 195399}, [4]uint32{35461, 35459, 35463, 35466}, [5]uint32{4341, 4342, 4343, 4339, 4340}, 3},
		{icObjectHordeBanner, 1, [4]uint32{195391, 195392, 195393, 195394}, [4]uint32{35462, 35460, 35464, 35465}, [5]uint32{4346, 4347, 4348, 4344, 4345}, 4},
	}
	icGraveyardIDs = [icNodes + 2]uint32{0, 0, 1480, 1481, 1482, 1485, 1486, 1483, 1484}
	icSpiritGuides = [icNodes + 2][4]float32{{}, {}, {629.57, -279.83, 11.33, 0}, {780.729, -1103.08, 135.51, 2.27}, {775.74, -652.77, 9.31, 4.27}, {278.42, -883.20, 49.89, 1.53}, {1300.91, -834.04, 48.91, 1.69}, {438.86, -310.04, 51.81, 5.87}, {1148.65, -1250.98, 16.60, 1.74}}
	// icWorkshopVehicles holds the four demolishers and the siege engine.
	icWorkshopVehicles = [5][4]float32{{751.8281, -852.732666, 12.5250978, 1.46607661}, {761.809, -854.2274, 12.5263243, 1.46607661}, {783.4722, -853.9601, 12.54775, 1.71042264}, {793.055542, -852.71875, 12.5671329, 1.71042264}, {773.680542, -884.092041, 16.8090363, 1.58824956}}
	icDocksGlaives     = [2][4]float32{{779.3125, -342.972229, 12.2104874, 4.712389}, {790.029541, -342.899323, 12.2128582, 4.71238}}
	icDocksCatapults   = [4][4]float32{{757.283, -341.7795, 12.2113762, 4.729842}, {766.947937, -342.053833, 12.2009945, 4.694}, {800.3785, -342.607635, 12.1669979, 4.6774}, {810.7257, -342.083344, 12.1675768, 4.6600}}
	icHangarPortals    = [3][4]float32{{827.9219, -993.3249, 134.1972, 3.141593}, {739.0226, -1106.661, 134.7551, 2.426008}, {672.0799, -1156.776, 133.7057, 1.832595}}
	icHangarEffects    = [3][4]float32{{827.9236, -993.2986, 134.2002, 3.141593}, {739.0139, -1106.661, 134.7548, 3.141593}, {672.0868, -1156.786, 133.7057, 3.141593}}
	icHangarTriggers   = [2][4]float32{{11.69965, 0.034146, 20.62076, 3.211406}, {7.305609, -0.095246, 34.51022, 3.159046}}
	icHangarCaptains   = [2][2][4]float32{{{826.2205, -994.40280, 134.2812, 3.351032}, {10.89952, 4.88029700, 20.49038, 4.840575}}, {{825.6667, -994.00520, 134.3569, 3.403392}, {53.65112, -0.1139221, 30.09546, 3.106686}}}
	icWorkshopBombs    = [2][4]float32{{750.601, -864.597, 13.4754, 1.93731}, {785.509, -864.715, 13.3993, 2.47837}}
)

// icNode is ICNodePoint (BattlegroundIC.h:895).
type icNode struct {
	entry, lastEntry, timer uint32
	owner, state            int
	needChange              bool
}

// isleOfConquest is BattlegroundIC (BattlegroundIC.h:930). Teams are kept as indexes, 0 alliance and 1 horde.
type isleOfConquest struct {
	*battleground
	closeDoorsTimer, docksTimer, resourceTimer, workshopTimer uint32
	doorsClosed                                               bool
	reinforcements                                            [2]int
	gatesDown                                                 [6]bool
	nodes                                                     [icNodes]icNode
	gunships                                                  [2]*continentTransport
}

// newIsleOfConquest is the BattlegroundIC constructor (BattlegroundIC.cpp:36).
func newIsleOfConquest(bg *battleground) battlegroundZone {
	bg.objects, bg.creatures = make([]battlegroundObject, icObjectSlots), make([]uint64, icCreatureSlots)
	ic := &isleOfConquest{battleground: bg, closeDoorsTimer: icCloseDoorsTime, docksTimer: icDocksTime, resourceTimer: icResourceTime, workshopTimer: icWorkshopTime, reinforcements: [2]int{icReinforcements, icReinforcements}}
	for i, info := range icNodeInfos {
		ic.nodes[i] = icNode{entry: icObjectSpawns[info.object].entry, owner: info.owner, state: info.firstState}
	}
	return ic
}

func icTeamSlot(first, perTeam, team int) int { return first + perTeam*team }

// setup is BattlegroundIC::SetupBattleground (BattlegroundIC.cpp:345-432).
func (ic *isleOfConquest) setup(ctx context.Context) bool {
	for slot, spawn := range icObjectSpawns {
		if spawn.entry != 0 && !ic.addObject(ctx, slot, spawn.entry, spawn.position[0], spawn.position[1], spawn.position[2], spawn.position[3], [4]float32{}) {
			return false
		}
	}
	for slot := icCreatureHalford + 1; slot < icFixedCreatures; slot++ {
		if !ic.addVehicleOrGuard(ctx, slot, icCreatureSpawns[slot].entry, icCreatureSpawns[slot].position, icNeutral) {
			return false
		}
	}
	for grave := icNodeKeepA; grave < len(icSpiritGuides); grave++ {
		if !ic.addGuide(ctx, grave, 1-grave%2) {
			return false
		}
	}
	for team, entry := range icGunships {
		if ic.gunships[team] = ic.server.createInstanceTransport(ctx, entry, ic.mapID, ic.instanceID); ic.gunships[team] == nil {
			return false
		}
		ic.moveGunship(team, false)
	}
	for i := range icFixedCreatures - icCreatureKeepCannons {
		ic.setCreatureFaction(icCreatureKeepCannons+i, icFactions[i/12])
	}
	for slot := icObjectHugeBombs; slot < icObjectHugeBombs+7; slot++ {
		ic.server.setGameObjectRespawnDelay(ic.mapID, ic.instanceID, ic.objects[slot].guid, icBombRespawn)
	}
	return true
}

func (ic *isleOfConquest) addGuide(ctx context.Context, grave, team int) bool {
	position := icSpiritGuides[grave]
	return ic.addSpiritGuideAt(ctx, icCreatureSpiritGuides+grave-icNodeDocks, position[0], position[1], position[2], position[3], bgTeams[team])
}

// addVehicleOrGuard spawns a creature that stays dead for a day; a team index sets its faction.
func (ic *isleOfConquest) addVehicleOrGuard(ctx context.Context, slot int, entry uint32, position [4]float32, team int) bool {
	if ic.addCreature(ctx, slot, entry, position) == nil {
		return false
	}
	ic.creatureSpawns[slot].respawnDelay = bgRespawnOneDay
	if team != icNeutral {
		ic.setCreatureFaction(slot, icFactions[team])
	}
	return true
}

func (ic *isleOfConquest) moveGunship(team int, enabled bool) {
	ic.server.enableTransportMovement(transportGUID(ic.gunships[team].Spawn.GUID), enabled)
}

// playerResurrected is BattlegroundIC::HandlePlayerResurrect (BattlegroundIC.cpp:68).
func (ic *isleOfConquest) playerResurrected(ctx context.Context, sess *session) {
	controlled := icStateControlled + bgTeamIndex(sessionTeam(sess))
	if ic.nodes[icNodeQuarry].state == controlled {
		sess.castSpellDirect(ctx, icSpellQuarry, sess.playerGUID)
	}
	if ic.nodes[icNodeRefinery].state == controlled {
		sess.castSpellDirect(ctx, icSpellRefinery, sess.playerGUID)
	}
}

// postUpdate is BattlegroundIC::PostUpdateImpl (BattlegroundIC.cpp:77-248).
func (ic *isleOfConquest) postUpdate(ctx context.Context, diff uint32) {
	if ic.status != BGStatusInProgress {
		return
	}
	if !ic.doorsClosed {
		if ic.closeDoorsTimer <= diff {
			for i := range 3 {
				ic.delObject(icObjectHumanGateFX + i)
				ic.delObject(icObjectOrcGateFX + i)
				for _, gate := range [2]int{icObjectAllianceGate + i, icObjectHordeGate + i} {
					ic.server.setDestructibleBuildingState(ctx, ic.mapID, ic.instanceID, ic.objects[gate].guid, goDestructibleDamaged, false, 0)
				}
			}
			ic.doorsClosed = true
		} else {
			ic.closeDoorsTimer -= diff
		}
	}
	for i := range ic.nodes {
		node := &ic.nodes[i]
		if node.state >= icStateControlled && i == icNodeDocks {
			if ic.docksTimer <= diff {
				ic.respawnDead(ctx, icTeamSlot(icCreatureCatapults, 4, node.owner), 3)
				ic.respawnDead(ctx, icTeamSlot(icCreatureGlaives, 2, node.owner), 1)
				ic.docksTimer = icDocksTime
			} else {
				ic.docksTimer -= diff
			}
		}
		if node.state >= icStateControlled && i == icNodeWorkshop {
			if ic.workshopTimer <= diff {
				ic.serviceSiegeEngine(ctx, icCreatureSiegeEngine+node.owner)
				ic.respawnDead(ctx, icTeamSlot(icCreatureDemolishers, 4, node.owner), 3)
				ic.workshopTimer = icWorkshopTime
			} else {
				ic.workshopTimer -= diff
			}
		}
		if !node.needChange {
			continue
		}
		if node.timer > diff {
			node.timer -= diff
			continue
		}
		node.lastEntry, node.entry = node.entry, ic.nextBanner(i, node.owner, true)
		if ic.objects[icNodeInfos[i].object].guid == 0 || !ic.replaceBanner(ctx, i) {
			return
		}
		ic.updateNodeState(i)
		ic.nodeCaptured(ctx, i, false)
		ic.sendBroadcastText(ctx, icNodeInfos[i].texts[2+node.owner], chatBGSystemAlliance+uint8(node.owner), nil)
		node.needChange, node.timer = false, icBannerTime
	}
	if ic.resourceTimer > diff {
		ic.resourceTimer -= diff
		return
	}
	for i := range icNodeDocks {
		if node := &ic.nodes[i]; node.state >= icStateControlled {
			ic.reinforcements[node.owner]++
			ic.rewardHonorToTeam(ctx, icResourceHonor, bgTeams[node.owner])
			ic.updateWorldState(icStateReinforce+uint32(node.owner), uint32(ic.reinforcements[node.owner]))
		}
	}
	ic.resourceTimer = icResourceTime
}

func (ic *isleOfConquest) respawnDead(ctx context.Context, first, count int) {
	for slot := first; slot < first+count; slot++ {
		if ic.creatures[slot] != 0 && ic.creatureDead(slot) {
			ic.respawnCreature(ctx, slot)
		}
	}
}

// serviceSiegeEngine finishes a siege engine that is still being built, repairs a finished one and replaces a destroyed one (BattlegroundIC.cpp:141-160).
func (ic *isleOfConquest) serviceSiegeEngine(ctx context.Context, slot int) {
	siege := ic.creature(slot)
	if siege == nil {
		return
	}
	if ic.creatureDead(slot) {
		ic.respawnCreature(ctx, slot)
		return
	}
	s := ic.server
	s.motionMu.Lock()
	flags, health := siege.UnitFlags, siege.MaxHealth
	building := flags&(unitFlagNotSelectable|icUnitFlagCannotSwim|unitFlagImmuneToPC) != 0
	if !building {
		siege.Health = health
	}
	s.motionMu.Unlock()
	if building {
		ic.setCreatureFlags(slot, unitFlagNotSelectable|unitFlagImmuneToPC, false)
		return
	}
	s.broadcastCreatureValuesUpdateInInstance(ic.mapID, ic.instanceID, siege.GUID, map[int]uint32{unitFieldHealth: health})
}

// startingEventOpenDoors is BattlegroundIC::StartingEventOpenDoors (BattlegroundIC.cpp:254).
func (ic *isleOfConquest) startingEventOpenDoors(context.Context) {
	for i := range 3 {
		ic.doorOpen(icObjectHumanGateFX + i)
		ic.doorOpen(icObjectOrcGateFX + i)
	}
	for i := range 2 {
		ic.doorOpen(icObjectHumanPortcullis + i)
		ic.doorOpen(icObjectOrcPortcullis + i)
	}
	for slot := icObjectTeleporters; slot < icObjectTeleportEffects; slot++ {
		ic.setObjectFlag(slot, goFlagNotSelectable, false)
	}
	for slot := icObjectTeleportEffects; slot < icObjectSlots; slot++ {
		ic.server.setGameObjectStateInInstance(ic.mapID, ic.instanceID, ic.objects[slot].guid, GameObjectStateActive)
	}
}

// addPlayer is BattlegroundIC::AddPlayer (BattlegroundIC.cpp:279).
func (ic *isleOfConquest) addPlayer(ctx context.Context, sess *session) {
	ic.battleground.addPlayer(ctx, sess)
	ic.server.createBGScoreRow(bgScoreKey{MapID: ic.mapID, InstanceID: ic.instanceID}, sess.playerGUID)
	ic.playerResurrected(ctx, sess)
}

// removePlayer is BattlegroundIC::RemovePlayer (BattlegroundIC.cpp:291).
func (ic *isleOfConquest) removePlayer(_ context.Context, sess *session, _ uint64, _ uint32) {
	if sess != nil {
		sess.removeAura(icSpellQuarry)
		sess.removeAura(icSpellRefinery)
	}
}

// handleAreaTrigger is BattlegroundIC::HandleAreaTrigger (BattlegroundIC.cpp:300): entering the enemy keep with all of its gates still standing.
func (ic *isleOfConquest) handleAreaTrigger(ctx context.Context, sess *session, trigger uint32) {
	team := bgTeamIndex(sessionTeam(sess))
	if ic.status != BGStatusInProgress || trigger != [2]uint32{5535, 5555}[team] {
		return
	}
	for i, gate := range icGates {
		if gate.team != team && ic.gatesDown[i] {
			return
		}
	}
	sess.castSpellDirect(ctx, icSpellBackDoor, sess.playerGUID)
}

// initialWorldStates is BattlegroundIC::FillInitialWorldStates (BattlegroundIC.cpp:328).
func (ic *isleOfConquest) initialWorldStates() [][2]uint32 {
	states := [][2]uint32{{icStateReinforceSetA, 1}, {icStateReinforceSetH, 1}, {icStateReinforce, uint32(ic.reinforcements[0])}, {icStateReinforce + 1, uint32(ic.reinforcements[1])}}
	for _, i := range icGateOrder {
		state := icGates[i].closed
		if ic.gatesDown[i] {
			state = icGates[i].open
		}
		states = append(states, [2]uint32{state, 1})
	}
	for i, node := range ic.nodes {
		states = append(states, [2]uint32{icNodeInfos[i].states[node.state], 1})
	}
	return states
}

// killUnit is BattlegroundIC::HandleKillUnit (BattlegroundIC.cpp:434).
func (ic *isleOfConquest) killUnit(ctx context.Context, _ uint64, entry uint32, killer *session) {
	if ic.status != BGStatusInProgress {
		return
	}
	switch entry {
	case icEntryHalford:
		ic.rewardHonorToTeam(ctx, icWinnerHonor, teamHorde)
		ic.zone.end(ctx, teamHorde)
	case icEntryAgmar:
		ic.rewardHonorToTeam(ctx, icWinnerHonor, teamAlliance)
		ic.zone.end(ctx, teamAlliance)
	}
	if ic.server.creatureTemplateVehicleID(ctx, entry) != 0 {
		killer.castSpellDirect(ctx, icSpellDestroyedVehicle, killer.playerGUID)
	}
}

// killPlayer is BattlegroundIC::HandleKillPlayer (BattlegroundIC.cpp:460).
func (ic *isleOfConquest) killPlayer(ctx context.Context, victim, killer *session) {
	if ic.status != BGStatusInProgress {
		return
	}
	ic.battleground.killPlayer(ctx, victim, killer)
	team := bgTeamIndex(sessionTeam(victim))
	ic.reinforcements[team]--
	ic.updateWorldState(icStateReinforce+uint32(team), uint32(ic.reinforcements[team]))
	if ic.reinforcements[team] < 1 && killer != nil {
		ic.zone.end(ctx, sessionTeam(killer))
	}
}

// playerClickedOnFlag is BattlegroundIC::EventPlayerClickedOnFlag (BattlegroundIC.cpp:477-560).
func (ic *isleOfConquest) playerClickedOnFlag(ctx context.Context, sess *session, object dynamicGameObjectState) {
	if ic.status != BGStatusInProgress {
		return
	}
	for i := range ic.nodes {
		node, info, team := &ic.nodes[i], &icNodeInfos[i], bgTeamIndex(sessionTeam(sess))
		if node.entry != object.Entry {
			continue
		}
		if node.owner == team {
			return
		}
		banner := ic.nextBanner(i, team, false)
		node.owner, node.lastEntry, node.entry = team, node.entry, banner
		switch banner {
		case info.banners[1], info.banners[3]:
			node.timer, node.needChange = icBannerTime, true
			if i >= icNodeDocks {
				ic.relocateDeadPlayers(ic.creatures[icCreatureSpiritGuides+i-icNodeDocks])
				ic.delCreature(ctx, icCreatureSpiritGuides+i-icNodeDocks)
			}
			ic.zone.updatePlayerScore(ctx, sess, bgScoreBasesAssaulted, 1)
			ic.sendBroadcastText(ctx, info.texts[0], chatBGSystemAlliance+uint8(team), sess)
			ic.nodeContested(ctx, i)
		case info.banners[0], info.banners[2]:
			node.timer, node.needChange = icBannerTime, false
			ic.sendBroadcastText(ctx, info.texts[1], chatBGSystemAlliance+uint8(team), sess)
			ic.nodeCaptured(ctx, i, true)
			ic.zone.updatePlayerScore(ctx, sess, bgScoreBasesDefended, 1)
		}
		if ic.objects[info.object].guid == 0 {
			return
		}
		if !ic.replaceBanner(ctx, i) {
			ic.zone.end(ctx, 0)
			return
		}
		ic.updateNodeState(i)
		return
	}
}

// replaceBanner puts up the current banner of a node; the other team can use it.
func (ic *isleOfConquest) replaceBanner(ctx context.Context, i int) bool {
	node, slot := &ic.nodes[i], icNodeInfos[i].object
	position := icObjectSpawns[slot].position
	ic.delObject(slot)
	if !ic.addObject(ctx, slot, node.entry, position[0], position[1], position[2], position[3], [4]float32{}) {
		return false
	}
	ic.setObjectFaction(slot, icFactions[1-node.owner])
	return true
}

// updateNodeState is BattlegroundIC::UpdateNodeWorldState (BattlegroundIC.cpp:562).
func (ic *isleOfConquest) updateNodeState(i int) {
	node, info := &ic.nodes[i], &icNodeInfos[i]
	for banner, state := range [4]int{icStateControlled, icStateConflict, icStateControlled + 1, icStateConflict + 1} {
		if node.entry == info.banners[banner] {
			node.state = state
			break
		}
	}
	for state, variable := range info.states {
		if state != node.state {
			ic.updateWorldState(variable, 0)
		}
	}
	ic.updateWorldState(info.states[node.state], 1)
}

// nextBanner is BattlegroundIC::GetNextBanner (BattlegroundIC.cpp:588): a contested banner that changes hands goes back to the one before it.
func (ic *isleOfConquest) nextBanner(i, team int, definitive bool) uint32 {
	node, banners := &ic.nodes[i], &icNodeInfos[i].banners
	switch {
	case definitive:
		return banners[team*2]
	case node.lastEntry == 0 || node.entry == banners[0] || node.entry == banners[2]:
		return banners[team*2+1]
	}
	return node.lastEntry
}

// nodeContested is BattlegroundIC::HandleContestedNodes (BattlegroundIC.cpp:613).
func (ic *isleOfConquest) nodeContested(ctx context.Context, i int) {
	switch i {
	case icNodeHangar:
		other := 1 - ic.nodes[i].owner
		ic.moveGunship(other, false)
		for slot := icObjectHangarPortals; slot < icObjectTeleporters; slot++ {
			ic.delObject(slot)
		}
		for slot := icCreatureTrigger; slot < icCreatureSpiritGuides; slot++ {
			ic.delCreature(ctx, slot)
		}
		for _, cannon := range ic.gunshipCannons(other) {
			if kit := ic.server.getVehicleKit(ic.mapID, ic.instanceID, cannon.GUID); kit != nil {
				for seat := range kit.Seats {
					ic.server.ejectVehicleSeatOccupant(ctx, ic.mapID, ic.instanceID, kit, cannon.GUID, seat, 0)
				}
			}
			ic.server.updateCreatureUnitFlag(cannon, unitFlagNotSelectable, true)
		}
	case icNodeWorkshop:
		ic.delObject(icObjectWorkshopBombs)
		ic.delObject(icObjectWorkshopBombs + 1)
	}
}

// gunshipCannons lists the cannons of a team's gunship within 150 yards of it.
func (ic *isleOfConquest) gunshipCannons(team int) []*creatureMotion {
	s := ic.server
	x, y, z, _, found := s.transportBasePosition(ic.mapID, ic.instanceID, transportGUID(ic.gunships[team].Spawn.GUID))
	if !found {
		return nil
	}
	var cannons []*creatureMotion
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	for _, motion := range s.motionMapLocked(ic.mapID, ic.instanceID) {
		if motion.Entry == icCannons[team] && distance3D(x, y, z, motion.X, motion.Y, motion.Z) <= 150 {
			cannons = append(cannons, motion)
		}
	}
	return cannons
}

// nodeCaptured is BattlegroundIC::HandleCapturedNodes (BattlegroundIC.cpp:655-790).
func (ic *isleOfConquest) nodeCaptured(ctx context.Context, i int, recapture bool) {
	team := ic.nodes[i].owner
	if i >= icNodeDocks {
		ic.addGuide(ctx, i, team)
	}
	switch i {
	case icNodeRefinery, icNodeQuarry:
		spell := [2]uint32{icSpellRefinery, icSpellQuarry}[i]
		ic.publish()
		ic.eachTeamPlayer(bgTeams[1-team], func(sess *session) { sess.removeAura(spell) })
		ic.castSpellOnTeam(ctx, spell, bgTeams[team])
	case icNodeHangar:
		ic.hangarCaptured(ctx, team)
	case icNodeDocks:
		if recapture {
			return
		}
		ic.docksTimer = max(ic.docksTimer, icDocksTime)
		ic.removeUnused(ctx, icTeamSlot(icCreatureGlaives, 2, 1-team), 1, false)
		ic.removeUnused(ctx, icTeamSlot(icCreatureCatapults, 4, 1-team), 3, false)
		for n, position := range icDocksGlaives {
			ic.addMissingVehicle(ctx, icTeamSlot(icCreatureGlaives, 2, team)+n, icGlaives[team], position, team)
		}
		for n, position := range icDocksCatapults {
			ic.addMissingVehicle(ctx, icTeamSlot(icCreatureCatapults, 4, team)+n, icEntryCatapult, position, team)
		}
	case icNodeWorkshop:
		ic.workshopTimer = max(ic.workshopTimer, icWorkshopTime)
		if !recapture {
			ic.removeUnused(ctx, icTeamSlot(icCreatureDemolishers, 4, 1-team), 3, true)
			for n, position := range icWorkshopVehicles[:4] {
				ic.addMissingVehicle(ctx, icTeamSlot(icCreatureDemolishers, 4, team)+n, icEntryDemolisher, position, team)
			}
			ic.removeUnused(ctx, icCreatureSiegeEngine+1-team, 1, true)
			if siege := icCreatureSiegeEngine + team; ic.addMissingVehicle(ctx, siege, icSiege[team], icWorkshopVehicles[4], team) {
				ic.setCreatureFlags(siege, unitFlagNotSelectable|icUnitFlagCannotSwim|unitFlagImmuneToPC, true)
			}
		}
		for n, position := range icWorkshopBombs {
			slot := icObjectWorkshopBombs + n
			if ic.addObject(ctx, slot, icEntryBombs, position[0], position[1], position[2], position[3], [4]float32{}) {
				ic.server.setGameObjectRespawnDelay(ic.mapID, ic.instanceID, ic.objects[slot].guid, icBombRespawn)
				ic.setObjectFaction(slot, icFactions[team])
			}
		}
	}
}

// hangarCaptured opens the way to the gunship and sets it moving (BattlegroundIC.cpp:668-724).
func (ic *isleOfConquest) hangarCaptured(ctx context.Context, team int) {
	for _, cannon := range ic.gunshipCannons(team) {
		ic.server.updateCreatureUnitFlag(cannon, unitFlagNotSelectable, false)
	}
	for i := range icHangarPortals {
		portal, glow := icHangarPortals[i], icHangarEffects[i]
		ic.addObject(ctx, icObjectHangarPortals+i, icPortals[team], portal[0], portal[1], portal[2], portal[3], [4]float32{})
		if slot := icObjectHangarEffects + i; ic.addObject(ctx, slot, icPortalGlow[team], glow[0], glow[1], glow[2], glow[3], [4]float32{}) {
			ic.server.setGameObjectStateInInstance(ic.mapID, ic.instanceID, ic.objects[slot].guid, GameObjectStateActive)
		}
	}
	ic.addPassenger(ctx, icCreatureTrigger, icEntryTrigger, icHangarTriggers[team], team)
	if ic.addVehicleOrGuard(ctx, icCreatureCaptains, icCaptains[team], icHangarCaptains[team][0], icNeutral) {
		ic.creatureDoAction(ctx, icCreatureCaptains, icActionGunship)
	}
	ic.addPassenger(ctx, icCreatureCaptains+1, icCaptains[team], icHangarCaptains[team][1], team)
	ic.moveGunship(team, true)
}

func (ic *isleOfConquest) addPassenger(ctx context.Context, slot int, entry uint32, offset [4]float32, team int) {
	if passenger := ic.server.summonTransportPassenger(ctx, ic.gunships[team], entry, offset[0], offset[1], offset[2], offset[3], 8, 0); passenger != nil {
		ic.creatures[slot] = passenger.GUID
	}
}

// removeUnused deletes the vehicles nobody drives; with anySeat every seat counts, otherwise only the driver's.
func (ic *isleOfConquest) removeUnused(ctx context.Context, first, count int, anySeat bool) {
	for slot := first; slot < first+count; slot++ {
		if ic.creatures[slot] == 0 {
			continue
		}
		kit := ic.server.getVehicleKit(ic.mapID, ic.instanceID, ic.creatures[slot])
		if kit != nil && (anySeat && !kit.IsVehicleInUse() || !anySeat && !ic.server.vehiclePassengerLive(ic.mapID, ic.instanceID, kit.GetPassenger(0))) {
			ic.delCreature(ctx, slot)
		}
	}
}

func (ic *isleOfConquest) addMissingVehicle(ctx context.Context, slot int, entry uint32, position [4]float32, team int) bool {
	if ic.creature(slot) != nil && !ic.creatureDead(slot) {
		return false
	}
	return ic.addVehicleOrGuard(ctx, slot, entry, position, team)
}

// destroyGate is BattlegroundIC::DestroyGate (BattlegroundIC.cpp:792-870).
func (ic *isleOfConquest) destroyGate(ctx context.Context, sess *session, entry uint32) {
	gate := 0
	for ; gate < len(icGates) && icGates[gate].entry != entry; gate++ {
	}
	if gate == len(icGates) {
		return
	}
	info := &icGates[gate]
	ic.gatesDown[gate] = true
	ic.updateWorldState(info.closed, 0)
	ic.updateWorldState(info.open, 1)
	keep, banner := icObjectHordeKeep, icObjectHordeBanner
	if sessionTeam(sess) != teamAlliance {
		keep, banner = icObjectAllianceKeep, icObjectAllianceBanner
	}
	ic.doorOpen(keep)
	ic.setObjectFlag(banner, goFlagNotSelectable, false)
	boss := icCreatureHalford
	if info.team == 1 {
		boss = icCreatureAgmar
	}
	if ic.creature(boss) == nil {
		ic.addVehicleOrGuard(ctx, boss, icCreatureSpawns[boss].entry, icCreatureSpawns[boss].position, icNeutral)
	}
	ic.sendBroadcastText(ctx, info.text, chatBGSystemAlliance+uint8(1-info.team), nil)
}

// closestGraveyard is BattlegroundIC::GetClosestGraveyard (BattlegroundIC.cpp:872).
func (ic *isleOfConquest) closestGraveyard(view *battlegroundView, sess *session) uint32 {
	team := bgTeamIndex(sessionTeam(sess))
	closest, nearest := icGraveyardIDs[icNodes+team], float32(999999)
	for i, owner := range view.Nodes {
		if int(owner) != team || icGraveyardIDs[i] == 0 {
			continue
		}
		loc, found, err := ic.server.Data.WorldSafeLoc(icGraveyardIDs[i])
		if err != nil || !found {
			continue
		}
		dx, dy := loc.X-sess.player.X, loc.Y-sess.player.Y
		if d := dx*dx + dy*dy; d < nearest {
			closest, nearest = icGraveyardIDs[i], d
		}
	}
	return closest
}

// fillView publishes what GetClosestGraveyard, IsSpellAllowed and IsAllNodesControlledByTeam read (BattlegroundIC.cpp:905-933).
func (ic *isleOfConquest) fillView(view *battlegroundView) {
	counts := [2]int{}
	for i, node := range ic.nodes {
		view.Nodes[i], view.NodeStates[i] = uint8(node.owner), uint8(node.state)
		if i < icNodeWorkshop && node.state >= icStateControlled {
			counts[node.state-icStateControlled]++
		}
	}
	view.AllNodes = [2]bool{counts[0] == icNodeWorkshop, counts[1] == icNodeWorkshop}
}
