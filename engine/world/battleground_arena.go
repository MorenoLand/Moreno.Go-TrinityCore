package world

import (
	"context"
	"math/rand"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// BattlegroundStatus (Battleground.h:176).
const (
	BGStatusNone uint32 = iota
	BGStatusWaitQueue
	BGStatusWaitJoin
	BGStatusInProgress
	BGStatusWaitLeave
)

const (
	ArenaMapNagrand          uint32 = 559
	ArenaMapBladesEdge       uint32 = 562
	ArenaMapRuinsOfLordaeron uint32 = 572
	ArenaMapDalaranSewers    uint32 = 617
	ArenaMapRingOfValor      uint32 = 618
)

// IsArenaMap returns true if the specified map ID is an arena map.
func IsArenaMap(mapID uint32) bool {
	switch mapID {
	case ArenaMapNagrand, ArenaMapBladesEdge, ArenaMapRuinsOfLordaeron, ArenaMapDalaranSewers, ArenaMapRingOfValor:
		return true
	}
	return false
}

// Arena.h:24-63.
const (
	arenaSpellLastManStanding uint32 = 26549
	arenaSpellPreparation     uint32 = 32727
	arenaStateAliveGreen      uint32 = 3600
	arenaStateAliveGold       uint32 = 3601
	arenaTimeLimitPointsLoss  int32  = -16
	arenaTimeLimit            uint32 = 47 * 60000
	arenaBuffDelay            uint32 = 60
	arenaDoorRemoval          uint32 = 5000
	arenaStateShowNagrand     uint32 = 2577
	arenaStateShowBladesEdge  uint32 = 2547
	arenaStateShowLordaeron   uint32 = 3002
)

// arenaFlagSpells holds the team flag auras, by arena team and then by the player's own team.
var arenaFlagSpells = [2][2]uint32{{32724, 35774}, {32725, 35775}}

// arenaTeamScore is ArenaTeamScore (ArenaScore.h:49).
type arenaTeamScore struct {
	ratingChange     int32
	matchmakerRating uint32
	teamName         string
}

// arenaMatch is Arena (Arena.h:66), the part all arena maps share.
type arenaMatch struct {
	*battleground
	doorTimer uint32
}

// newArenaMatch is the Arena constructor (Arena.cpp:60-72).
func newArenaMatch(bg *battleground, objects, creatures int) arenaMatch {
	bg.arena = true
	bg.startDelays = [4]int32{60000, 30000, 15000, 0}
	bg.startTexts = [4]uint32{15740, 15741, 15739, 15742}
	bg.objects, bg.creatures = make([]battlegroundObject, objects), make([]uint64, creatures)
	return arenaMatch{battleground: bg}
}

// addPlayer is Arena::AddPlayer (Arena.cpp:74-97).
func (a *arenaMatch) addPlayer(ctx context.Context, sess *session) {
	a.battleground.addPlayer(ctx, sess)
	team := sessionBGTeam(sess)
	a.server.createBGScoreRow(bgScoreKey{MapID: a.mapID, InstanceID: a.instanceID}, sess.playerGUID)
	a.server.updateBGScoreRow(bgScoreKey{MapID: a.mapID, InstanceID: a.instanceID}, sess.playerGUID, func(row *bgPlayerScore) { row.ArenaTeam = uint8(1 - bgTeamIndex(team)) })
	sess.castSpellDirect(ctx, arenaFlagSpells[bgTeamIndex(team)][bgTeamIndex(sessionTeam(sess))], sess.playerGUID)
	a.updateAliveStates()
}

// removePlayer is Arena::RemovePlayer (Arena.cpp:99-106).
func (a *arenaMatch) removePlayer(ctx context.Context, _ *session, _ uint64, _ uint32) {
	if a.status != BGStatusWaitLeave {
		a.updateAliveStates()
		a.checkWinConditions(ctx)
	}
}

func (a *arenaMatch) initialWorldStates() [][2]uint32 {
	return [][2]uint32{{arenaStateAliveGreen, a.aliveCount(teamHorde)}, {arenaStateAliveGold, a.aliveCount(teamAlliance)}}
}

func (a *arenaMatch) updateAliveStates() {
	a.updateWorldState(arenaStateAliveGreen, a.aliveCount(teamHorde))
	a.updateWorldState(arenaStateAliveGold, a.aliveCount(teamAlliance))
}

// killPlayer is Arena::HandleKillPlayer (Arena.cpp:120-129).
func (a *arenaMatch) killPlayer(ctx context.Context, victim, killer *session) {
	if a.status != BGStatusInProgress {
		return
	}
	a.battleground.killPlayer(ctx, victim, killer)
	a.updateAliveStates()
	a.checkWinConditions(ctx)
}

// checkWinConditions is Arena::CheckWinConditions (Arena.cpp:161-167).
func (a *arenaMatch) checkWinConditions(ctx context.Context) {
	if a.aliveCount(teamAlliance) == 0 && a.playerCounts[1] != 0 {
		a.zone.end(ctx, teamHorde)
	} else if a.playerCounts[0] != 0 && a.aliveCount(teamHorde) == 0 {
		a.zone.end(ctx, teamAlliance)
	}
}

// end is Arena::EndBattleground (Arena.cpp:169-317). A draw counts the alliance side as the winner's side.
func (a *arenaMatch) end(ctx context.Context, winner uint32) {
	defer a.battleground.end(ctx, winner)
	if !a.rated {
		return
	}
	teams, side := a.server.arenaTeams, 0
	if winner != 0 {
		side = bgTeamIndex(winner)
	}
	winners, losers := teams.team(a.arenaTeamIDs[side]), teams.team(a.arenaTeamIDs[1-side])
	if winners == nil || losers == nil || winners.id == losers.id {
		return
	}
	winnerMMR, loserMMR := a.arenaMMR[side], a.arenaMMR[1-side]
	winnerScore, loserScore := arenaTeamScore{arenaTimeLimitPointsLoss, winnerMMR, winners.name}, arenaTeamScore{arenaTimeLimitPointsLoss, loserMMR, losers.name}
	var winnerMMRChange, loserMMRChange int32
	if winner != 0 {
		winnerMMRChange, winnerScore.ratingChange = teams.playedAgainst(winners, winnerMMR, loserMMR, true)
		loserMMRChange, loserScore.ratingChange = teams.playedAgainst(losers, loserMMR, winnerMMR, false)
		a.arenaMMR[side], a.arenaMMR[1-side] = uint32(int32(winnerMMR)+winnerMMRChange), uint32(int32(loserMMR)+loserMMRChange)
	} else {
		teams.finishGame(winners.id, arenaTimeLimitPointsLoss, false)
		teams.finishGame(losers.id, arenaTimeLimitPointsLoss, false)
	}
	a.arenaScores[side], a.arenaScores[1-side] = winnerScore, loserScore
	aliveWinners := a.aliveCount(winner)
	for _, guid := range a.guids() {
		player := a.players[guid]
		sess := a.findPlayer(guid)
		if player.offlineRemove != 0 {
			if player.team == winner || winner == 0 {
				teams.memberPlayed(winners.id, guid, nil, loserMMR, winnerMMRChange, false)
			}
			if player.team != winner {
				teams.memberPlayed(losers.id, guid, nil, winnerMMR, loserMMRChange, false)
			}
			continue
		}
		if sess == nil {
			continue
		}
		if player.team == winner {
			rating := sess.player.ArenaTeamInfo[winners.slot()*arenaTeamInfoEnd+arenaTeamInfoPersonalRating]
			sess.updateAchievementCriteria(criteriaTypeWinRatedArena, max(rating, 1), 1)
			sess.updateAchievementCriteria(criteriaTypeWinArena, sess.player.Map, 1)
			if a.arenaType == 5 && aliveWinners == 1 && !sess.isDeadOrGhost() {
				sess.castSpellDirect(ctx, arenaSpellLastManStanding, guid)
			}
			teams.memberPlayed(winners.id, guid, sess, loserMMR, winnerMMRChange, true)
			continue
		}
		if winner == 0 {
			teams.memberPlayed(winners.id, guid, sess, loserMMR, winnerMMRChange, false)
		}
		teams.memberPlayed(losers.id, guid, sess, winnerMMR, loserMMRChange, false)
		sess.resetAchievementCriteriaByCondition(criteriaConditionNoLose, 0, false)
	}
	teams.setPreviousOpponents(winners.id, losers.id)
	teams.setPreviousOpponents(losers.id, winners.id)
	for _, id := range [2]uint32{winners.id, losers.id} {
		teams.save(ctx, id)
	}
	for _, id := range [2]uint32{winners.id, losers.id} {
		teams.notifyStatsChanged(id)
	}
}

// openDoors opens the way out of the start rooms and takes the doors away five seconds later.
func (a *arenaMatch) openDoors(doors, buffs [2]int) {
	for _, slot := range doors {
		a.doorOpen(slot)
	}
	for _, slot := range buffs {
		a.spawnObject(slot, arenaBuffDelay)
	}
	a.doorTimer = arenaDoorRemoval
}

func (a *arenaMatch) updateDoors(diff uint32, doors [2]int) {
	if a.status != BGStatusInProgress || a.doorTimer == 0 {
		return
	}
	if a.doorTimer > diff {
		a.doorTimer -= diff
		return
	}
	a.doorTimer = 0
	for _, slot := range doors {
		a.delObject(slot)
	}
}

func (a *arenaMatch) addObjects(ctx context.Context, spawns []wsObjectSpawn) bool {
	for slot, spawn := range spawns {
		if !a.addObject(ctx, slot, spawn.entry, spawn.x, spawn.y, spawn.z, spawn.o, spawn.rotation) {
			return false
		}
	}
	return true
}

// aliveCount is Battleground::GetAlivePlayersCountByTeam (Battleground.cpp:1737).
func (bg *battleground) aliveCount(team uint32) (count uint32) {
	for guid, player := range bg.players {
		if player.team != team {
			continue
		}
		if sess := bg.findPlayer(guid); sess != nil && !sess.isDeadOrGhost() && !sess.hasAuraType(spellAuraSpiritOfRedemption) {
			count++
		}
	}
	return count
}

// leaveRatedMatch is the rating part of Arena::RemovePlayerAtLeave (Arena.cpp:131-156): leaving a rated match in progress is a loss.
func (bg *battleground) leaveRatedMatch(guid uint64) {
	player := bg.players[guid]
	if !bg.rated || bg.status != BGStatusInProgress || player == nil {
		return
	}
	side := bgTeamIndex(player.team)
	own, other := bg.arenaTeamIDs[side], bg.arenaTeamIDs[1-side]
	teams := bg.server.arenaTeams
	if own == other || teams.team(own) == nil || teams.team(other) == nil {
		return
	}
	var sess *session
	if player.offlineRemove == 0 {
		sess = bg.findPlayer(guid)
	}
	teams.memberPlayed(own, guid, sess, bg.arenaMMR[1-side], 0, false)
}

// prepareArenaPlayer is the arena part of Battleground::AddPlayer (Battleground.cpp:1003-1015).
func (bg *battleground) prepareArenaPlayer(ctx context.Context, sess *session) {
	sess.removeArenaEnchantments(ctx, 1)
	sess.destroyConjuredItems(ctx, sess.playerGUID, true)
	sess.temporarilyUnsummonPet(ctx)
	if bg.status == BGStatusWaitJoin {
		sess.castSpellDirect(ctx, arenaSpellPreparation, sess.playerGUID)
		sess.resetAllPowers()
	}
}

// startArena is the arena part of the match start (Battleground.cpp:460-492).
func (bg *battleground) startArena(ctx context.Context) {
	for _, guid := range bg.guids() {
		sess := bg.findPlayer(guid)
		if sess == nil {
			continue
		}
		if slot := bg.queueSlot(sess); slot >= 0 {
			sess.writeBattlefieldStatus(bg.statusPacket(uint32(slot), BGStatusInProgress, 0, bg.startTime, bg.arenaType, sessionBGTeam(sess)))
		}
		sess.removeAura(arenaSpellPreparation)
		sess.resetAllPowers()
		if !sessionIsGameMasterOn(sess) {
			sess.removeShortDurationPositiveAuras()
		}
	}
	bg.server.triggerArenaBGEvent(bg.mapID, bg.scriptTypeID(), bg.instanceID, scripting.BGEventOnStart)
	bg.zone.checkWinConditions(ctx)
}

// logData is Battleground::BuildPvPLogDataPacket (Battleground.cpp:1196) for either kind of match.
func (bg *battleground) logData() []byte {
	if !bg.arena {
		return bg.server.buildNonArenaPvPLogDataPacket(bg.mapID, bg.instanceID, bg.randomTypeID)
	}
	scores := bg.server.bgKillPlayerScores(bg.mapID, bg.instanceID)
	buf := protocol.NewBuffer(64 + len(scores)*25)
	buf.WriteU8(1)
	for _, side := range [2]int{1, 0} {
		score := bg.arenaScores[side]
		buf.WriteU32(uint32(max(-score.ratingChange, 0)))
		buf.WriteU32(uint32(max(score.ratingChange, 0)))
		buf.WriteU32(score.matchmakerRating)
	}
	for _, side := range [2]int{1, 0} {
		buf.WriteCString(bg.arenaScores[side].teamName)
	}
	if bg.status == BGStatusWaitLeave {
		buf.WriteU8(1)
		buf.WriteU8(bg.winner)
	} else {
		buf.WriteU8(0)
	}
	buf.WriteU32(uint32(len(scores)))
	for _, guid := range sortedScoreGUIDs(scores) {
		row := scores[guid]
		buf.WriteU64(guid)
		buf.WriteU32(row.KillingBlows)
		buf.WriteU8(row.ArenaTeam)
		buf.WriteU32(row.DamageDone)
		buf.WriteU32(row.HealingDone)
		buf.WriteU32(0)
	}
	return buf.Bytes()
}

var (
	arenaDoorSlots = [2]int{0, 1}

	beObjects = []wsObjectSpawn{
		{183971, 6287.277, 282.1877, 3.810925, -2.260201, [4]float32{0, 0, 0.9044551, -0.4265689}},
		{183973, 6189.546, 241.7099, 3.101481, 0.8813917, [4]float32{0, 0, 0.4265689, 0.9044551}},
		{183970, 6299.116, 296.5494, 3.308032, 0.8813917, [4]float32{0, 0, 0.4265689, 0.9044551}},
		{183972, 6177.708, 227.3481, 3.604374, -2.260201, [4]float32{0, 0, 0.9044551, -0.4265689}},
		{184663, 6249.042, 275.3239, 11.22033, -1.448624, [4]float32{0, 0, 0.6626201, -0.7489557}},
		{184664, 6228.26, 249.566, 11.21812, -0.06981307, [4]float32{0, 0, 0.03489945, -0.9993908}},
	}
	naObjects = []wsObjectSpawn{
		{183978, 4031.854, 2966.833, 12.6462, -2.648788, [4]float32{0, 0, 0.9697962, -0.2439165}},
		{183980, 4081.179, 2874.97, 12.39171, 0.4928045, [4]float32{0, 0, 0.2439165, 0.9697962}},
		{183977, 4023.709, 2981.777, 10.70117, -2.648788, [4]float32{0, 0, 0.9697962, -0.2439165}},
		{183979, 4090.064, 2858.438, 10.23631, 0.4928045, [4]float32{0, 0, 0.2439165, 0.9697962}},
		{184663, 4009.189941, 2895.25, 13.0527, -1.448624, [4]float32{0, 0, 0.6626201, -0.7489557}},
		{184664, 4103.330078, 2946.350098, 13.0513, -0.06981307, [4]float32{0, 0, 0.03489945, -0.9993908}},
	}
	rlObjects = []wsObjectSpawn{
		{185918, 1293.561, 1601.938, 31.60557, -1.457349, [4]float32{0, 0, -0.6658813, 0.7460576}},
		{185917, 1278.648, 1730.557, 31.60557, 1.684245, [4]float32{0, 0, 0.7460582, 0.6658807}},
		{184663, 1328.719971, 1632.719971, 36.7304, -1.448624, [4]float32{0, 0, 0.6626201, -0.7489557}},
		{184664, 1243.300049, 1699.170044, 34.872601, -0.06981307, [4]float32{0, 0, 0.03489945, -0.9993908}},
	}
	dsObjects = []wsObjectSpawn{
		{192642, 1350.95, 817.2, 20.8096, 3.15, [4]float32{0, 0, 0.99627, 0.0862864}},
		{192643, 1232.65, 764.913, 20.0729, 6.3, [4]float32{0, 0, 0.0310211, -0.999519}},
		{194395, 1291.56, 790.837, 7.1, 3.14238, [4]float32{0, 0, 0.694215, -0.719768}},
		{191877, 1291.56, 790.837, 7.1, 3.14238, [4]float32{0, 0, 0.694215, -0.719768}},
		{184663, 1291.7, 813.424, 7.11472, 4.64562, [4]float32{0, 0, 0.730314, -0.683111}},
		{184664, 1291.7, 768.911, 7.11472, 1.55194, [4]float32{0, 0, 0.700409, 0.713742}},
	}
	dsSpouts = [3][4]float32{
		{1292.587, 790.2205, 7.19796, 3.054326},
		{1369.977, 817.2882, 16.08718, 3.106686},
		{1212.833, 765.3871, 16.09484, 0},
	}
	rvObjects = [rvObjectMax]wsObjectSpawn{
		rvObjectBuff1:               {184663, 735.551819, -284.794678, 28.276682, 0.034906, [4]float32{}},
		rvObjectBuff1 + 1:           {184664, 791.224487, -284.794464, 28.276682, 2.600535, [4]float32{}},
		rvObjectFire1:               {192704, 743.543457, -283.799469, 28.286655, 3.141593, [4]float32{}},
		rvObjectFire1 + 1:           {192705, 782.971802, -283.799469, 28.286655, 3.141593, [4]float32{}},
		rvObjectFire1 + 2:           {192388, 743.71106, -284.099609, 27.542587, 3.141593, [4]float32{}},
		rvObjectFireDoor2:           {192387, 783.221252, -284.133362, 27.535686, 0, [4]float32{}},
		rvObjectPillar1:             {194583, 763.632385, -306.162384, 25.909504, 3.141593, [4]float32{}},
		rvObjectPillar1 + 1:         {194585, 763.611145, -261.85675, 25.909504, 0, [4]float32{}},
		rvObjectPillar1 + 2:         {192393, 763.664551, -261.872986, 26.686588, 0, [4]float32{}},
		rvObjectGear2:               {192394, 763.578979, -306.146149, 26.665222, 3.141593, [4]float32{}},
		rvObjectPillar2:             {194584, 723.644287, -284.493256, 24.648525, 3.141593, [4]float32{}},
		rvObjectPillar2 + 1:         {194587, 802.211609, -284.493256, 24.648525, 0, [4]float32{}},
		rvObjectPillar2 + 2:         {192389, 700.72229, -283.990662, 39.517582, 3.141593, [4]float32{}},
		rvObjectPulley2:             {192390, 826.303833, -283.996429, 39.517582, 0, [4]float32{}},
		rvObjectPillarCollision:     {194580, 763.632385, -306.162384, 30.63966, 3.141593, [4]float32{}},
		rvObjectPillarCollision + 1: {194579, 723.644287, -284.493256, 32.38271, 0, [4]float32{}},
		rvObjectPillarCollision + 2: {194581, 763.611145, -261.85675, 30.63966, 0, [4]float32{}},
		rvObjectPillarCollision + 3: {194578, 802.211609, -284.493256, 32.38271, 3.141593, [4]float32{}},
		rvObjectElevator1:           {194582, 763.536377, -294.535767, 0.505383, 3.141593, [4]float32{}},
		rvObjectElevator1 + 1:       {194586, 763.506348, -273.873352, 0.505383, 0, [4]float32{}},
	}
)

// doorArena covers the arenas that only have doors and shadow sight orbs: Blade's Edge, Nagrand and Ruins of Lordaeron.
type doorArena struct {
	arenaMatch
	spawns        []wsObjectSpawn
	showState     uint32
	closed, buffs [2]int
	hideBuffs     bool
}

func newDoorArena(bg *battleground, spawns []wsObjectSpawn, showState uint32, hideBuffs bool) battlegroundZone {
	last := len(spawns) - 1
	return &doorArena{arenaMatch: newArenaMatch(bg, len(spawns), 0), spawns: spawns, showState: showState, closed: [2]int{0, last - 2}, buffs: [2]int{last - 1, last}, hideBuffs: hideBuffs}
}

func (d *doorArena) setup(ctx context.Context) bool {
	if !d.addObjects(ctx, d.spawns) {
		return false
	}
	for _, slot := range d.buffs {
		d.spawnObject(slot, 120)
	}
	return true
}

func (d *doorArena) startingEventCloseDoors(context.Context) {
	for slot := d.closed[0]; slot <= d.closed[1]; slot++ {
		d.spawnObject(slot, bgRespawnImmediately)
	}
	if d.hideBuffs {
		for _, slot := range d.buffs {
			d.spawnObject(slot, bgRespawnOneDay)
		}
	}
}

func (d *doorArena) startingEventOpenDoors(context.Context) { d.openDoors(arenaDoorSlots, d.buffs) }

func (d *doorArena) postUpdate(_ context.Context, diff uint32) { d.updateDoors(diff, arenaDoorSlots) }

func (d *doorArena) initialWorldStates() [][2]uint32 {
	return append([][2]uint32{{d.showState, 1}}, d.arenaMatch.initialWorldStates()...)
}

// BattlegroundDS.h:24-102.
const (
	dsObjectWater1             = 2
	dsObjectWater2             = 3
	dsObjectBuff1              = 4
	dsCreatureWaterSpout       = uint32(28567)
	dsSpellFlush               = uint32(57405)
	dsSpellWaterSpout          = uint32(58873)
	dsSpellDemonicCircle       = uint32(48018)
	dsWaterfallMin             = 30000
	dsWaterfallMax             = 60000
	dsWaterfallWarning         = uint32(5000)
	dsWaterfallDuration        = uint32(30000)
	dsWaterfallKnockback       = uint32(1500)
	dsPipeFirstDelay           = uint32(5000)
	dsPipeDelay                = uint32(3000)
	dsPipeCount                = uint8(2)
	dsStateShow                = uint32(3610)
	dsEventWarning       uint8 = 1
	dsEventOn            uint8 = 2
	dsEventOff           uint8 = 3
)

// dalaranSewers is BattlegroundDS (BattlegroundDS.h:105).
type dalaranSewers struct {
	arenaMatch
	waterfall                 uint8
	waterfallTimer, knockback uint32
	pipeTimer                 uint32
	pipeCount                 uint8
}

func newDalaranSewers(bg *battleground) battlegroundZone {
	return &dalaranSewers{arenaMatch: newArenaMatch(bg, len(dsObjects), len(dsSpouts))}
}

func (d *dalaranSewers) setup(ctx context.Context) bool {
	if !d.addObjects(ctx, dsObjects) {
		return false
	}
	for slot := dsObjectWater1; slot < len(dsObjects); slot++ {
		d.spawnObject(slot, 120)
	}
	for slot, position := range dsSpouts {
		if d.addCreature(ctx, slot, dsCreatureWaterSpout, position) == nil {
			return false
		}
	}
	return true
}

func (d *dalaranSewers) startingEventCloseDoors(context.Context) {
	for _, slot := range arenaDoorSlots {
		d.spawnObject(slot, bgRespawnImmediately)
	}
}

func (d *dalaranSewers) scheduleWaterfall(event uint8, delay uint32) {
	d.waterfall, d.waterfallTimer = event, delay
}

func dsWaterfallDelay() uint32 {
	return uint32(dsWaterfallMin + rand.Intn(dsWaterfallMax-dsWaterfallMin+1))
}

// startingEventOpenDoors is BattlegroundDS::StartingEventOpenDoors (BattlegroundDS.cpp:114-141).
func (d *dalaranSewers) startingEventOpenDoors(context.Context) {
	for _, slot := range arenaDoorSlots {
		d.doorOpen(slot)
	}
	for slot := dsObjectBuff1; slot < len(dsObjects); slot++ {
		d.spawnObject(slot, arenaBuffDelay)
	}
	d.scheduleWaterfall(dsEventWarning, dsWaterfallDelay())
	d.pipeCount, d.pipeTimer = 0, dsPipeFirstDelay
	d.spawnObject(dsObjectWater2, bgRespawnImmediately)
	d.doorOpen(dsObjectWater1)
	d.doorOpen(dsObjectWater2)
	d.eachPlayer(func(sess *session, _ uint32) { sess.removeAura(dsSpellDemonicCircle) })
}

func (d *dalaranSewers) spoutCast(ctx context.Context, spellID uint32, slots ...int) {
	for _, slot := range slots {
		if spout := d.creature(slot); spout != nil {
			d.server.castCreatureSpellTriggered(ctx, spout, spellID, spout.GUID)
		}
	}
}

// postUpdate is BattlegroundDS::PostUpdateImpl (BattlegroundDS.cpp:35-101).
func (d *dalaranSewers) postUpdate(ctx context.Context, diff uint32) {
	if d.status != BGStatusInProgress {
		return
	}
	if d.waterfallTimer > diff {
		d.waterfallTimer -= diff
	} else {
		switch d.waterfall {
		case dsEventWarning:
			d.doorClose(dsObjectWater2)
			d.scheduleWaterfall(dsEventOn, dsWaterfallWarning)
		case dsEventOn:
			d.doorClose(dsObjectWater1)
			d.scheduleWaterfall(dsEventOff, dsWaterfallDuration)
			d.knockback = dsWaterfallKnockback + diff
		case dsEventOff:
			d.doorOpen(dsObjectWater1)
			d.doorOpen(dsObjectWater2)
			d.knockback = 0
			d.scheduleWaterfall(dsEventWarning, dsWaterfallDelay())
		}
	}
	if d.knockback > diff {
		d.knockback -= diff
	} else if d.knockback != 0 {
		d.spoutCast(ctx, dsSpellWaterSpout, 0)
		d.knockback = dsWaterfallKnockback
	}
	if d.pipeCount >= dsPipeCount {
		return
	}
	if d.pipeTimer < diff {
		d.spoutCast(ctx, dsSpellFlush, 1, 2)
		d.pipeCount++
		d.pipeTimer = dsPipeDelay
	} else {
		d.pipeTimer -= diff
	}
}

// handleAreaTrigger is BattlegroundDS::HandleAreaTrigger (BattlegroundDS.cpp:143-165).
func (d *dalaranSewers) handleAreaTrigger(_ context.Context, sess *session, trigger uint32) {
	if d.status != BGStatusInProgress || trigger != 5347 && trigger != 5348 {
		return
	}
	sess.removeAura(dsSpellDemonicCircle)
	if d.pipeCount >= dsPipeCount {
		d.pipeCount = 0
	}
}

func (d *dalaranSewers) initialWorldStates() [][2]uint32 {
	return append([][2]uint32{{dsStateShow, 1}}, d.arenaMatch.initialWorldStates()...)
}

// BattlegroundRV.h:22-104.
const (
	rvObjectBuff1           = 0
	rvObjectFire1           = 2
	rvObjectFireDoor2       = 5
	rvObjectPillar1         = 6
	rvObjectGear2           = 9
	rvObjectPillar2         = 10
	rvObjectPulley2         = 13
	rvObjectPillarCollision = 14
	rvObjectElevator1       = 18
	rvObjectMax             = 20

	rvStateOpenFences    uint8  = 0
	rvStateSwitchPillars uint8  = 1
	rvStateCloseFire     uint8  = 2
	rvPillarSwitchTimer  uint32 = 25000
	rvFireToPillarTimer  uint32 = 20000
	rvCloseFireTimer     uint32 = 5000
	rvFirstTimer         uint32 = 20133
	rvBuffDelay          uint32 = 90
	rvStateShow          uint32 = 0xe1a
)

// ringOfValor is BattlegroundRV (BattlegroundRV.h:107).
type ringOfValor struct {
	arenaMatch
	timer           uint32
	state           uint8
	pillarCollision bool
}

func newRingOfValor(bg *battleground) battlegroundZone {
	return &ringOfValor{arenaMatch: newArenaMatch(bg, rvObjectMax, 0)}
}

func (r *ringOfValor) setup(ctx context.Context) bool { return r.addObjects(ctx, rvObjects[:]) }

// startingEventOpenDoors is BattlegroundRV::StartingEventOpenDoors (BattlegroundRV.cpp:73-89).
func (r *ringOfValor) startingEventOpenDoors(context.Context) {
	r.spawnObject(rvObjectBuff1, rvBuffDelay)
	r.spawnObject(rvObjectBuff1+1, rvBuffDelay)
	r.doorOpen(rvObjectElevator1)
	r.doorOpen(rvObjectElevator1 + 1)
	r.state, r.timer, r.pillarCollision = rvStateOpenFences, rvFirstTimer, true
	r.togglePillars()
}

// postUpdate is BattlegroundRV::PostUpdateImpl (BattlegroundRV.cpp:37-71).
func (r *ringOfValor) postUpdate(_ context.Context, diff uint32) {
	if r.status != BGStatusInProgress {
		return
	}
	if r.timer >= diff {
		r.timer -= diff
		return
	}
	switch r.state {
	case rvStateOpenFences:
		for slot := rvObjectFire1; slot <= rvObjectFireDoor2; slot++ {
			r.doorOpen(slot)
		}
		r.timer, r.state = rvCloseFireTimer, rvStateCloseFire
	case rvStateCloseFire:
		for slot := rvObjectFire1; slot <= rvObjectFireDoor2; slot++ {
			r.doorClose(slot)
		}
		r.timer, r.state = rvFireToPillarTimer, rvStateSwitchPillars
	case rvStateSwitchPillars:
		r.togglePillars()
		r.timer = rvPillarSwitchTimer
	}
}

// togglePillars is BattlegroundRV::TogglePillarCollision (BattlegroundRV.cpp:172-199).
func (r *ringOfValor) togglePillars() {
	toggle := func(first, last int, open bool) {
		for slot := first; slot <= last; slot++ {
			if open {
				r.doorOpen(slot)
			} else {
				r.doorClose(slot)
			}
		}
	}
	toggle(rvObjectPillar1, rvObjectGear2, r.pillarCollision)
	toggle(rvObjectPillar2, rvObjectPulley2, !r.pillarCollision)
	for slot := rvObjectPillarCollision; slot < rvObjectElevator1; slot++ {
		state := GameObjectStateReady
		if (r.server.loadGameObjectTemplateData(context.Background(), r.objects[slot].entry)[0] != 0) == r.pillarCollision {
			state = GameObjectStateActive
		}
		r.server.setGameObjectStateInInstance(r.mapID, r.instanceID, r.objects[slot].guid, state)
	}
	r.pillarCollision = !r.pillarCollision
}

func (r *ringOfValor) initialWorldStates() [][2]uint32 {
	return append([][2]uint32{{rvStateShow, 1}}, r.arenaMatch.initialWorldStates()...)
}
