package world

import (
	"context"
	"math/rand"
	"time"
)

// BattlegroundSA.h:24-420.
const (
	SAMapID uint32 = 607

	saNotStarted   uint8 = 0
	saWarmup       uint8 = 1
	saRoundOne     uint8 = 2
	saSecondWarmup uint8 = 3
	saRoundTwo     uint8 = 4

	saGateIntact    uint32 = 1
	saGateDamaged   uint32 = 2
	saGateDestroyed uint32 = 3

	saGreenGate   = 0
	saYellowGate  = 1
	saBlueGate    = 2
	saRedGate     = 3
	saPurpleGate  = 4
	saAncientGate = 5

	saObjectRelic       = 6
	saObjectPortalRed   = 11
	saObjectBoatOne     = 12
	saObjectBoatTwo     = 13
	saObjectSigils      = 14
	saObjectFlagpoleEnd = 21
	saObjectFlagCentral = 22
	saObjectFlagRight   = 23
	saObjectFlagLeft    = 24
	saObjectBombs       = 25
	saObjectSlots       = 93

	saDemolisherFirst   = 10
	saDemolisherFactory = 14
	saSparklight        = 18
	saRigspark          = 19
	saKanrethad         = 20
	saCreaturePlaces    = 21
	saGraveyards        = 5

	saGraveBeach   = 0
	saGraveLast    = 1
	saGraveRight   = 2
	saGraveLeft    = 3
	saGraveCentral = 4

	saBoatStart       uint32 = 60000
	saWarmupLength    uint32 = 120000
	saRoundLength     uint32 = 600000
	saRespawnDelay    uint32 = 600
	saDemolisherDelay        = 30 * time.Second

	saEventRelic         uint32 = 22097
	saCreatureTrigger    uint32 = 22515
	saCreatureDemolisher uint32 = 28781
	saObjectBomb         uint32 = 190753
	saSpellEndOfRound    uint32 = 52459
	saSpellAlliancePhase uint32 = 60027
	saSpellHordePhase    uint32 = 60028
	saSpellStormBeach    uint32 = 65246

	saTextRoundStarted    uint8  = 1
	saTextRoundFinished   uint8  = 2
	saTextShopOpen        uint8  = 1
	saTextRelicAlliance   uint32 = 28944
	saTextRelicHorde      uint32 = 28945
	saTextRoundTwoMinute  uint32 = 29448
	saTextRoundTwoHalf    uint32 = 29449
	saStateTimerMinutes   uint32 = 3559
	saStateTimerTens      uint32 = 3560
	saStateTimerSeconds   uint32 = 3561
	saStateEnableTimer    uint32 = 3564
	saStateBonusTimer     uint32 = 3571
	saStateAllyAttacks    uint32 = 4352
	saStateHordeAttacks   uint32 = 4353
	saStateLeftTokenAlly  uint32 = 3626
	saStateRightTokenAlly uint32 = 3627
	saStateRightTokenH    uint32 = 3628
	saStateLeftTokenH     uint32 = 3629
	saStateDefenceAlly    uint32 = 3630
	saStateDefenceHorde   uint32 = 3631
)

type saGate struct {
	entry, worldState          uint32
	damagedText, destroyedText uint8
}

var (
	// saGates is Gates (BattlegroundSA.h:568) by gate slot.
	saGates = [6]saGate{{190722, 3623, 2, 9}, {190727, 3638, 5, 6}, {190724, 3620, 1, 10}, {190726, 3617, 3, 8}, {190723, 3614, 4, 7}, {192549, 3849, 17, 18}}
	// saObjectEntries holds BG_SA_ObjEntries up to the bombs; the boats depend on the attackers.
	saObjectEntries   = [saObjectBombs]uint32{190722, 190727, 190724, 190726, 190723, 192549, 192834, 192819, 192819, 192819, 192819, 192819, 0, 0, 192687, 192685, 192689, 192690, 192691, 191311, 191311, 191311, 191310, 191306, 191308}
	saBoats           = [2][2]uint32{{193182, 193185}, {193184, 193183}}
	saFactions        = [2]uint32{1732, 1735}
	saGraveyardIDs    = [saGraveyards]uint32{1350, 1349, 1347, 1346, 1348}
	saGraveyardFacing = [saGraveyards]float32{6.202, 1.926, 3.917, 3.104, 6.148}
	// saGraveStates holds the alliance and horde world states of a capturable graveyard.
	saGraveStates = [saGraveyards][2]uint32{saGraveRight: {3636, 3632}, saGraveLeft: {3635, 3633}, saGraveCentral: {3637, 3634}}
	// saGraveTexts holds the capture lines of a graveyard by the capturing team.
	saGraveTexts = [saGraveyards][2]uint8{saGraveRight: {11, 14}, saGraveLeft: {12, 15}, saGraveCentral: {13, 16}}
	saGateSounds = [2][2]uint32{{15912, 15911}, {15909, 15910}}
)

func saCreatureEntry(slot int) uint32 {
	switch {
	case slot < saDemolisherFirst:
		return 27894
	case slot < saSparklight:
		return saCreatureDemolisher
	case slot == saSparklight:
		return 29260
	case slot == saRigspark:
		return 29262
	}
	return 29
}

type saRoundScore struct {
	winner int
	time   uint32
}

// strandOfTheAncients is BattlegroundSA (BattlegroundSA.h:640). Teams are kept as indexes, 0 alliance and 1 horde.
type strandOfTheAncients struct {
	*battleground
	attackers                                                           int
	phase                                                               uint8
	totalTime, endRoundTimer, updateWaitTimer                           uint32
	shipsStarted, timerEnabled                                          bool
	signaledRoundTwo, signaledRoundTwoHalf, initSecondRound, gateBroken bool
	gates                                                               [6]uint32
	graves                                                              [saGraveyards]int
	rounds                                                              [2]saRoundScore
	vehiclesAlive                                                       [2]bool
	demolisherRespawns                                                  map[int]time.Time
}

// newStrandOfTheAncients is the BattlegroundSA constructor (BattlegroundSA.cpp:39-73).
func newStrandOfTheAncients(bg *battleground) battlegroundZone {
	bg.startTexts[3] = 0
	bg.objects, bg.creatures = make([]battlegroundObject, saObjectSlots), make([]uint64, saCreaturePlaces+saGraveyards)
	return &strandOfTheAncients{battleground: bg, phase: saNotStarted, vehiclesAlive: [2]bool{true, true}, gates: [6]uint32{1, 1, 1, 1, 1, 1}, demolisherRespawns: map[int]time.Time{}}
}

// resetZone is BattlegroundSA::Reset (BattlegroundSA.cpp:77).
func (sa *strandOfTheAncients) resetZone() {
	sa.totalTime, sa.attackers, sa.phase = 0, 1-rand.Intn(2), saWarmup
	sa.gates = [6]uint32{1, 1, 1, 1, 1, 1}
	sa.shipsStarted, sa.gateBroken, sa.vehiclesAlive = false, false, [2]bool{true, true}
}

// setup is BattlegroundSA::SetupBattleground (BattlegroundSA.cpp:90).
func (sa *strandOfTheAncients) setup(ctx context.Context) bool { return sa.resetObjects(ctx) }

// resetObjects is BattlegroundSA::ResetObjs (BattlegroundSA.cpp:95-296). The ships are visible from everywhere on the map, so removing and adding them reaches every player.
func (sa *strandOfTheAncients) resetObjects(ctx context.Context) bool {
	defender := 1 - sa.attackers
	for slot := range sa.objects {
		sa.delObject(slot)
	}
	for slot := range sa.creatures {
		sa.delCreature(ctx, slot)
	}
	sa.gates = [6]uint32{1, 1, 1, 1, 1, 1}
	if sa.addCreature(ctx, saKanrethad, saCreatureEntry(saKanrethad), saCreaturePositions[saKanrethad]) == nil {
		return false
	}
	for slot := range saObjectFlagpoleEnd + 1 {
		entry, position := saObjectEntries[slot], saObjectPositions[slot]
		if slot == saObjectBoatOne || slot == saObjectBoatTwo {
			entry = saBoats[sa.attackers][slot-saObjectBoatOne]
			if sa.attackers == 1 {
				position[2] -= 3.75
			}
		}
		sa.addObject(ctx, slot, entry, position[0], position[1], position[2], position[3], [4]float32{})
	}
	sa.setObjectParentRotation(saObjectBoatOne, [4]float32{0, 0, 1, 0.0002})
	sa.setObjectParentRotation(saObjectBoatTwo, [4]float32{0, 0, 1, 0.00001})
	for slot := range saDemolisherFactory {
		sa.addGunOrDemolisher(ctx, slot)
	}
	sa.overrideGunFaction()
	sa.demolisherStartState(true)
	for slot := range saObjectPortalRed + 1 {
		sa.setObjectFaction(slot, saFactions[defender])
	}
	sa.setObjectFaction(saObjectRelic, saFactions[sa.attackers])
	sa.totalTime, sa.shipsStarted = 0, false
	for grave, id := range saGraveyardIDs {
		loc, found, err := sa.server.Data.WorldSafeLoc(id)
		if err != nil || !found {
			return false
		}
		sa.graves[grave] = defender
		if grave == saGraveBeach {
			sa.graves[grave] = sa.attackers
		}
		sa.addSpiritGuideAt(ctx, saCreaturePlaces+grave, loc.X, loc.Y, loc.Z, saGraveyardFacing[grave], bgTeams[sa.graves[grave]])
	}
	for slot := saObjectFlagCentral; slot <= saObjectFlagLeft; slot++ {
		sa.addFlag(ctx, slot, defender)
		sa.setObjectFaction(slot, saFactions[sa.attackers])
	}
	sa.updateInteraction()
	for slot := saObjectBombs; slot < saObjectSlots; slot++ {
		position := saObjectPositions[slot]
		sa.addObject(ctx, slot, saObjectBomb, position[0], position[1], position[2], position[3], [4]float32{})
		sa.setObjectFaction(slot, saFactions[sa.attackers])
	}
	for grave := saGraveRight; grave <= saGraveCentral; grave++ {
		sa.sendGraveStates(grave)
	}
	for _, state := range sa.attackStates() {
		sa.updateWorldState(state[0], state[1])
	}
	for _, gate := range saGates {
		sa.updateWorldState(gate.worldState, saGateIntact)
	}
	sa.status = BGStatusWaitJoin
	sa.publish()
	sa.teleportPlayers(ctx)
	return true
}

// addFlag puts up the graveyard flag of a team; the horde flag's entry is one below the alliance one.
func (sa *strandOfTheAncients) addFlag(ctx context.Context, slot, team int) {
	position := saObjectPositions[slot]
	sa.addObject(ctx, slot, saObjectEntries[slot]-uint32(team), position[0], position[1], position[2], position[3], [4]float32{})
}

func (sa *strandOfTheAncients) addGunOrDemolisher(ctx context.Context, slot int) {
	if sa.addCreature(ctx, slot, saCreatureEntry(slot), saCreaturePositions[slot]) != nil {
		sa.creatureSpawns[slot].respawnDelay = saRespawnDelay
	}
}

// attackStates lists the world states that name the attacking and the defending team.
func (sa *strandOfTheAncients) attackStates() [][2]uint32 {
	ally, horde := uint32(1-sa.attackers), uint32(sa.attackers)
	return [][2]uint32{{saStateAllyAttacks, ally}, {saStateHordeAttacks, horde}, {saStateRightTokenAlly, ally}, {saStateLeftTokenAlly, ally}, {saStateRightTokenH, horde}, {saStateLeftTokenH, horde}, {saStateDefenceHorde, ally}, {saStateDefenceAlly, horde}}
}

func (sa *strandOfTheAncients) graveStates(grave int) [2][2]uint32 {
	return [2][2]uint32{{saGraveStates[grave][0], uint32(1 - sa.graves[grave])}, {saGraveStates[grave][1], uint32(sa.graves[grave])}}
}

func (sa *strandOfTheAncients) sendGraveStates(grave int) {
	for _, state := range sa.graveStates(grave) {
		sa.updateWorldState(state[0], state[1])
	}
}

// startShips is BattlegroundSA::StartShips (BattlegroundSA.cpp:298).
func (sa *strandOfTheAncients) startShips() {
	if sa.shipsStarted {
		return
	}
	sa.doorOpen(saObjectBoatOne)
	sa.doorOpen(saObjectBoatTwo)
	sa.shipsStarted = true
}

// postUpdate is BattlegroundSA::PostUpdateImpl (BattlegroundSA.cpp:322-445).
func (sa *strandOfTheAncients) postUpdate(ctx context.Context, diff uint32) {
	if sa.initSecondRound {
		if sa.updateWaitTimer >= diff {
			sa.updateWaitTimer -= diff
			return
		}
		if !sa.signaledRoundTwo {
			sa.signaledRoundTwo, sa.initSecondRound = true, false
			sa.sendBroadcastText(ctx, saTextRoundTwoMinute, chatBGSystemNeutral, nil)
		}
	}
	sa.totalTime += diff
	switch {
	case sa.phase == saWarmup:
		sa.endRoundTimer = saRoundLength
		if sa.totalTime >= saWarmupLength {
			sa.beginRound(ctx, saRoundOne)
		}
		if sa.totalTime >= saBoatStart {
			sa.startShips()
		}
	case sa.phase == saSecondWarmup:
		sa.endRoundTimer = min(sa.rounds[0].time, saRoundLength)
		if sa.totalTime >= 60000 {
			sa.beginRound(ctx, saRoundTwo)
			sa.status = BGStatusInProgress
			sa.publish()
			for _, guid := range sa.guids() {
				if sess := sa.findPlayer(guid); sess != nil {
					sess.removeAura(bgSpellPreparation)
				}
			}
		}
		if sa.totalTime >= 30000 && !sa.signaledRoundTwoHalf {
			sa.signaledRoundTwoHalf = true
			sa.sendBroadcastText(ctx, saTextRoundTwoHalf, chatBGSystemNeutral, nil)
		}
		sa.startShips()
	case sa.status == BGStatusInProgress && sa.phase == saRoundOne:
		if sa.totalTime >= saRoundLength {
			sa.castEndOfRound(ctx)
			sa.rounds[0] = saRoundScore{sa.attackers, saRoundLength}
			sa.beginSecondWarmup(ctx)
			return
		}
		sa.sendTime()
		sa.updateDemolishers(ctx)
	case sa.status == BGStatusInProgress && sa.phase == saRoundTwo:
		if sa.totalTime >= sa.endRoundTimer {
			sa.castEndOfRound(ctx)
			sa.rounds[1] = saRoundScore{1 - sa.attackers, saRoundLength}
			sa.finish(ctx)
			return
		}
		sa.sendTime()
		sa.updateDemolishers(ctx)
	}
}

func (sa *strandOfTheAncients) beginRound(ctx context.Context, phase uint8) {
	sa.creatureTalk(ctx, saKanrethad, saTextRoundStarted)
	sa.totalTime = 0
	sa.toggleTimer()
	sa.demolisherStartState(false)
	sa.phase = phase
	sa.startTimedAchievement(timedTypeEvent, [2]uint32{23748, 21702}[sa.attackers])
}

func (sa *strandOfTheAncients) beginSecondWarmup(ctx context.Context) {
	sa.attackers, sa.phase, sa.totalTime = 1-sa.attackers, saSecondWarmup, 0
	sa.toggleTimer()
	sa.updateWaitTimer, sa.signaledRoundTwo, sa.signaledRoundTwoHalf, sa.initSecondRound = 5000, false, false, true
	sa.resetObjects(ctx)
	sa.server.updateAreaDependentAurasOnMap(sa.mapID)
}

func (sa *strandOfTheAncients) castEndOfRound(ctx context.Context) {
	sa.castSpellOnTeam(ctx, saSpellEndOfRound, teamAlliance)
	sa.castSpellOnTeam(ctx, saSpellEndOfRound, teamHorde)
}

// finish ends the match for the team with the shorter round; equal rounds are a draw.
func (sa *strandOfTheAncients) finish(ctx context.Context) {
	switch {
	case sa.rounds[0].time == sa.rounds[1].time:
		sa.zone.end(ctx, 0)
	case sa.rounds[0].time < sa.rounds[1].time:
		sa.zone.end(ctx, bgTeams[sa.rounds[0].winner])
	default:
		sa.zone.end(ctx, bgTeams[sa.rounds[1].winner])
	}
}

// initialWorldStates is BattlegroundSA::FillInitialWorldStates (BattlegroundSA.cpp:451).
func (sa *strandOfTheAncients) initialWorldStates() [][2]uint32 {
	states := make([][2]uint32, 0, 25)
	for gate, status := range sa.gates {
		states = append(states, [2]uint32{saGates[gate].worldState, status})
	}
	enabled := uint32(0)
	if sa.timerEnabled {
		enabled = 1
	}
	states = append(states, [2]uint32{saStateBonusTimer, 0}, [2]uint32{saStateEnableTimer, enabled}, [2]uint32{saStateTimerMinutes, 0}, [2]uint32{saStateTimerTens, 0}, [2]uint32{saStateTimerSeconds, 0})
	for grave := saGraveRight; grave <= saGraveCentral; grave++ {
		pair := sa.graveStates(grave)
		states = append(states, pair[:]...)
	}
	return append(states, sa.attackStates()...)
}

// addPlayer is BattlegroundSA::AddPlayer (BattlegroundSA.cpp:493).
func (sa *strandOfTheAncients) addPlayer(ctx context.Context, sess *session) {
	sa.battleground.addPlayer(ctx, sess)
	sa.server.createBGScoreRow(bgScoreKey{MapID: sa.mapID, InstanceID: sa.instanceID}, sess.playerGUID)
	sa.teleportToEntrance(sess)
}

// teleportPlayers is BattlegroundSA::TeleportPlayers (BattlegroundSA.cpp:512).
func (sa *strandOfTheAncients) teleportPlayers(ctx context.Context) {
	for _, guid := range sa.guids() {
		sess := sa.findPlayer(guid)
		if sess == nil {
			continue
		}
		if sess.hasAuraType(spellAuraSpiritOfRedemption) {
			sess.removeAurasByType(spellAuraModShapeshift)
		}
		if sess.isDeadOrGhost() {
			sess.resurrectPlayerNoSickness(ctx, 1.0)
			sess.spawnCorpseBones(ctx)
		}
		sess.resetAllPowers()
		sess.combatStopWithPets(ctx, true)
		sess.castSpellDirect(ctx, bgSpellPreparation, guid)
		sa.teleportToEntrance(sess)
	}
}

// teleportToEntrance is BattlegroundSA::TeleportToEntrancePosition (BattlegroundSA.cpp:542).
func (sa *strandOfTheAncients) teleportToEntrance(sess *session) {
	switch {
	case bgTeamIndex(sessionTeam(sess)) != sa.attackers:
		sess.teleportTo(SAMapID, 1209.7, -65.16, 70.1, 0)
	case sa.shipsStarted:
		sess.teleportTo(SAMapID, 1600.381, -106.263, 8.8745, 3.78)
	case rand.Intn(2) == 1:
		sess.teleportTo(SAMapID, 2682.936, -830.368, 15, 2.895)
	default:
		sess.teleportTo(SAMapID, 2577.003, 980.261, 15, 0.807)
	}
}

// processEvent is BattlegroundSA::ProcessEvent (BattlegroundSA.cpp:566-655).
func (sa *strandOfTheAncients) processEvent(ctx context.Context, guid uint64, eventID uint32, invoker uint64) {
	entry := uint32(guid>>24) & 0xFFFFFF
	if entry == saObjectEntries[saObjectRelic] {
		if eventID == saEventRelic {
			sa.relicActivated(ctx, sa.findPlayer(invoker))
		}
		return
	}
	gate := 0
	for ; gate < len(saGates) && saGates[gate].entry != entry; gate++ {
	}
	if gate == len(saGates) {
		return
	}
	building, found := sa.server.destructibleBuildingTemplate(ctx, entry)
	if !found {
		return
	}
	position := saObjectPositions[gate]
	switch eventID {
	case building.DamagedEvent:
		sa.gates[gate] = saGateDamaged
		sa.nearestCreatureTalk(ctx, saCreatureTrigger, position, 500, saGates[gate].damagedText, invoker)
		sa.playSoundToAll(saGateSounds[0][sa.attackers])
	case building.DestroyedEvent:
		sa.gates[gate], sa.gateBroken = saGateDestroyed, true
		if gate < saAncientGate {
			sa.delObject(saObjectSigils + gate)
		}
		sa.nearestCreatureTalk(ctx, saCreatureTrigger, position, 500, saGates[gate].destroyedText, invoker)
		sa.playSoundToAll(saGateSounds[1][sa.attackers])
		other := [6]int{saGreenGate: saBlueGate, saBlueGate: saGreenGate, saRedGate: saPurpleGate, saPurpleGate: saRedGate, saYellowGate: -1, saAncientGate: -1}[gate]
		if sess := sa.playerBehind(invoker); sess != nil {
			sa.zone.updatePlayerScore(ctx, sess, bgScoreDestroyedWall, 1)
			if other < 0 || sa.gates[other] != saGateDestroyed {
				sa.zone.updatePlayerScore(ctx, sess, bgScoreBonusHonor, sa.bonusHonorFromKill(1))
			}
		}
		sa.updateInteraction()
	default:
		return
	}
	sa.updateWorldState(saGates[gate].worldState, sa.gates[gate])
}

// killUnit is BattlegroundSA::HandleKillUnit (BattlegroundSA.cpp:657).
func (sa *strandOfTheAncients) killUnit(ctx context.Context, _ uint64, entry uint32, killer *session) {
	if entry == saCreatureDemolisher {
		sa.zone.updatePlayerScore(ctx, killer, bgScoreDestroyedDemolisher, 1)
		sa.vehiclesAlive[sa.attackers] = false
	}
}

// overrideGunFaction is BattlegroundSA::OverrideGunFaction (BattlegroundSA.cpp:670).
func (sa *strandOfTheAncients) overrideGunFaction() {
	if sa.creatures[0] == 0 {
		return
	}
	for slot := range saDemolisherFirst {
		sa.setCreatureFaction(slot, saFactions[1-sa.attackers])
	}
	for slot := saDemolisherFirst; slot < saDemolisherFactory; slot++ {
		sa.setCreatureFaction(slot, saFactions[sa.attackers])
	}
}

// demolisherStartState is BattlegroundSA::DemolisherStartState (BattlegroundSA.cpp:688): the beach demolishers cannot be used before the round.
func (sa *strandOfTheAncients) demolisherStartState(start bool) {
	if sa.creatures[0] == 0 {
		return
	}
	for slot := saDemolisherFirst; slot < saDemolisherFactory; slot++ {
		sa.setCreatureFlags(slot, unitFlagNonAttackable|unitFlagNotSelectable, start)
	}
}

// closestGraveyard is BattlegroundSA::GetClosestGraveyard (BattlegroundSA.cpp:712).
func (sa *strandOfTheAncients) closestGraveyard(view *battlegroundView, sess *session) uint32 {
	team := bgTeamIndex(sessionTeam(sess))
	distance := func(id uint32) float64 {
		loc, found, err := sa.server.Data.WorldSafeLoc(id)
		if err != nil || !found {
			return 1e12
		}
		return distance3D(sess.player.X, sess.player.Y, sess.player.Z, loc.X, loc.Y, loc.Z)
	}
	closest := saGraveyardIDs[saGraveLast]
	if team == view.Attackers {
		closest = saGraveyardIDs[saGraveBeach]
	}
	nearest := distance(closest)
	for grave := saGraveRight; grave < saGraveyards; grave++ {
		if int(view.Nodes[grave]) != team {
			continue
		}
		if d := distance(saGraveyardIDs[grave]); d < nearest {
			closest, nearest = saGraveyardIDs[grave], d
		}
	}
	return closest
}

// sendTime is BattlegroundSA::SendTime (BattlegroundSA.cpp:747).
func (sa *strandOfTheAncients) sendTime() {
	left := sa.endRoundTimer - sa.totalTime
	sa.updateWorldState(saStateTimerMinutes, left/60000)
	sa.updateWorldState(saStateTimerTens, left%60000/10000)
	sa.updateWorldState(saStateTimerSeconds, left%60000%10000/1000)
}

// canInteract is BattlegroundSA::CanInteractWithObject (BattlegroundSA.cpp:755): each object also needs the walls in front of it down.
func (sa *strandOfTheAncients) canInteract(slot int) bool {
	down := func(gate int) bool { return sa.gates[gate] == saGateDestroyed }
	if slot == saObjectRelic && (!down(saAncientGate) || !down(saYellowGate)) {
		return false
	}
	if (slot == saObjectRelic || slot == saObjectFlagCentral) && !down(saRedGate) && !down(saPurpleGate) {
		return false
	}
	return down(saGreenGate) || down(saBlueGate)
}

// updateInteraction is BattlegroundSA::UpdateObjectInteractionFlags (BattlegroundSA.cpp:782-799).
func (sa *strandOfTheAncients) updateInteraction() {
	for _, slot := range [4]int{saObjectFlagCentral, saObjectFlagRight, saObjectFlagLeft, saObjectRelic} {
		sa.setObjectFlag(slot, goFlagNotSelectable, !sa.canInteract(slot))
	}
}

// playerClickedOnFlag is BattlegroundSA::EventPlayerClickedOnFlag (BattlegroundSA.cpp:801).
func (sa *strandOfTheAncients) playerClickedOnFlag(ctx context.Context, sess *session, object dynamicGameObjectState) {
	slot, grave := 0, 0
	switch object.Entry {
	case 191307, 191308:
		slot, grave = saObjectFlagLeft, saGraveLeft
	case 191305, 191306:
		slot, grave = saObjectFlagRight, saGraveRight
	case 191309, 191310:
		slot, grave = saObjectFlagCentral, saGraveCentral
	default:
		return
	}
	if sa.canInteract(slot) {
		sa.captureGraveyard(ctx, grave, slot, sess)
	}
}

// captureGraveyard is BattlegroundSA::CaptureGraveyard (BattlegroundSA.cpp:826-912).
func (sa *strandOfTheAncients) captureGraveyard(ctx context.Context, grave, flag int, sess *session) {
	if sa.graves[grave] == sa.attackers {
		return
	}
	team := bgTeamIndex(sessionTeam(sess))
	sa.delCreature(ctx, saCreaturePlaces+grave)
	sa.graves[grave] = team
	loc, found, err := sa.server.Data.WorldSafeLoc(saGraveyardIDs[grave])
	if err != nil || !found {
		return
	}
	sa.addSpiritGuideAt(ctx, saCreaturePlaces+grave, loc.X, loc.Y, loc.Z, saGraveyardFacing[grave], bgTeams[team])
	sa.delObject(flag)
	sa.addFlag(ctx, flag, team)
	if grave != saGraveCentral {
		seller, first := saSparklight, saDemolisherFactory
		if grave == saGraveLeft {
			seller, first = saRigspark, saDemolisherFactory+2
		}
		if sa.addCreature(ctx, seller, saCreatureEntry(seller), saCreaturePositions[seller]) != nil {
			sa.creatureTalk(ctx, seller, saTextShopOpen)
		}
		for slot := first; slot < first+2; slot++ {
			sa.addGunOrDemolisher(ctx, slot)
			sa.setCreatureFaction(slot, saFactions[sa.attackers])
		}
	}
	sa.sendGraveStates(grave)
	sa.nearestCreatureTalk(ctx, saCreatureTrigger, [4]float32{sess.player.X, sess.player.Y, sess.player.Z}, 500, saGraveTexts[grave][team], sess.playerGUID)
}

// relicActivated is BattlegroundSA::TitanRelicActivated (BattlegroundSA.cpp:914-985).
func (sa *strandOfTheAncients) relicActivated(ctx context.Context, clicker *session) {
	if clicker == nil || !sa.canInteract(saObjectRelic) || bgTeamIndex(sessionTeam(clicker)) != sa.attackers {
		return
	}
	sa.sendBroadcastText(ctx, [2]uint32{saTextRelicAlliance, saTextRelicHorde}[sa.attackers], [2]uint8{chatBGSystemAlliance, chatBGSystemHorde}[sa.attackers], nil)
	switch sa.phase {
	case saRoundOne:
		sa.rounds[0] = saRoundScore{sa.attackers, sa.totalTime}
		sa.creditStormTheBeach()
		sa.beginSecondWarmupWithText(ctx)
		sa.castEndOfRound(ctx)
	case saRoundTwo:
		sa.rounds[1] = saRoundScore{sa.attackers, sa.totalTime}
		sa.toggleTimer()
		sa.creditStormTheBeach()
		sa.finish(ctx)
	}
}

func (sa *strandOfTheAncients) beginSecondWarmupWithText(ctx context.Context) {
	sa.creatureTalk(ctx, saKanrethad, saTextRoundFinished)
	sa.beginSecondWarmup(ctx)
}

func (sa *strandOfTheAncients) creditStormTheBeach() {
	for _, guid := range sa.guids() {
		if sess := sa.findPlayer(guid); sess != nil && bgTeamIndex(sessionTeam(sess)) == sa.attackers {
			sess.updateAchievementCriteria(criteriaTypeBeSpellTarget, saSpellStormBeach, 1)
		}
	}
}

func (sa *strandOfTheAncients) toggleTimer() {
	sa.timerEnabled = !sa.timerEnabled
	enabled := uint32(0)
	if sa.timerEnabled {
		enabled = 1
	}
	sa.updateWorldState(saStateEnableTimer, enabled)
}

// end is BattlegroundSA::EndBattleground (BattlegroundSA.cpp:993).
func (sa *strandOfTheAncients) end(ctx context.Context, winner uint32) {
	if winner != 0 {
		sa.rewardHonorToTeam(ctx, sa.bonusHonorFromKill(1), winner)
	}
	sa.rewardHonorToTeam(ctx, sa.bonusHonorFromKill(2), teamAlliance)
	sa.rewardHonorToTeam(ctx, sa.bonusHonorFromKill(2), teamHorde)
	sa.battleground.end(ctx, winner)
}

// updateDemolishers is BattlegroundSA::UpdateDemolisherSpawns (BattlegroundSA.cpp:1008).
func (sa *strandOfTheAncients) updateDemolishers(ctx context.Context) {
	now := time.Now()
	for slot := saDemolisherFirst; slot < saSparklight; slot++ {
		if sa.creatures[slot] == 0 || !sa.creatureDead(slot) {
			continue
		}
		if at, waiting := sa.demolisherRespawns[slot]; !waiting {
			sa.demolisherRespawns[slot] = now.Add(saDemolisherDelay)
		} else if at.Before(now) {
			sa.respawnCreature(ctx, slot)
			delete(sa.demolisherRespawns, slot)
		}
	}
}

// fillView publishes what IsSpellAllowed and CheckAchievementCriteriaMeet read (BattlegroundSA.cpp:1066-1100).
func (sa *strandOfTheAncients) fillView(view *battlegroundView) {
	for grave, team := range sa.graves {
		view.Nodes[grave] = uint8(team)
	}
	view.Attackers, view.Phase, view.GateBroken, view.VehiclesAlive = sa.attackers, sa.phase, sa.gateBroken, sa.vehiclesAlive
}
