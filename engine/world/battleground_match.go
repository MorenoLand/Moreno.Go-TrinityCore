package world

import (
	"context"
	"math/rand"
	"sort"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Battleground.h:52-190.
const (
	bgStartingEvent1 uint8 = 1 << iota
	bgStartingEvent2
	bgStartingEvent3
	bgStartingEvent4
)

const (
	bgTextAllianceWins     uint32 = 10633
	bgTextHordeWins        uint32 = 10634
	bgTextStartTwoMinutes  uint32 = 18193
	bgTextStartOneMinute   uint32 = 18194
	bgTextStartHalfMinute  uint32 = 18195
	bgTextBattleHasBegun   uint32 = 18196
	bgSoundHordeWins       uint32 = 8454
	bgSoundAllianceWins    uint32 = 8455
	bgSoundStart           uint32 = 3439
	bgCreatureSpiritGuideA uint32 = 13116
	bgCreatureSpiritGuideH uint32 = 13117
	bgSpellWaitResurrect   uint32 = 2584
	bgSpellHealChannel     uint32 = 22011
	bgSpellHeal            uint32 = 22012
	bgSpellResurrectVisual uint32 = 24171
	bgSpellPreparation     uint32 = 44521
	bgSpellHealMana        uint32 = 44535
	bgCheckPositionTime    uint32 = 1000
	bgResurrectInterval    uint32 = 30000
	bgAutoRemoveTime       int32  = 120000
	bgOfflineSeconds       int64  = 300
	bgRespawnOneDay        uint32 = 86400
	bgRespawnImmediately   uint32 = 0
	bgBuffRespawnTime      uint32 = 180
	bgObjectSpeedBuff      uint32 = 179871
	bgObjectRegenBuff      uint32 = 179904
	bgObjectBerserkBuff    uint32 = 179905
	chatBGSystemNeutral    uint8  = 0x24
	chatBGSystemAlliance   uint8  = 0x25
	chatBGSystemHorde      uint8  = 0x26
	langBGStartedAnnounce  uint32 = 717
	langBGPrematureMinutes uint32 = 750
	langBGPrematureSeconds uint32 = 751
)

var bgBuffEntries = [3]uint32{bgObjectSpeedBuff, bgObjectRegenBuff, bgObjectBerserkBuff}

// ScoreType (BattlegroundScore.h:27-54).
const (
	bgScoreKillingBlows   uint32 = 1
	bgScoreDeaths         uint32 = 2
	bgScoreHonorableKills uint32 = 3
	bgScoreBonusHonor     uint32 = 4
	bgScoreFlagCaptures   uint32 = 7
	bgScoreFlagReturns    uint32 = 8

	bgScoreBasesAssaulted      uint32 = 9
	bgScoreBasesDefended       uint32 = 10
	bgScoreGraveyardsAssaulted uint32 = 11
	bgScoreGraveyardsDefended  uint32 = 12
	bgScoreTowersAssaulted     uint32 = 13
	bgScoreTowersDefended      uint32 = 14
	bgScoreMinesCaptured       uint32 = 15
	bgScoreDestroyedDemolisher uint32 = 16
	bgScoreDestroyedWall       uint32 = 17
)

// battlegroundZone holds the virtual functions of Battleground that a battleground type can override.
type battlegroundZone interface {
	setup(ctx context.Context) bool
	startingEventCloseDoors(ctx context.Context)
	startingEventOpenDoors(ctx context.Context)
	resetZone()
	addPlayer(ctx context.Context, sess *session)
	removePlayer(ctx context.Context, sess *session, guid uint64, team uint32)
	postUpdate(ctx context.Context, diff uint32)
	end(ctx context.Context, winner uint32)
	checkWinConditions(ctx context.Context)
	handleAreaTrigger(ctx context.Context, sess *session, trigger uint32)
	playerClickedOnFlag(ctx context.Context, sess *session, object dynamicGameObjectState)
	playerDroppedFlag(ctx context.Context, sess *session)
	killPlayer(ctx context.Context, victim, killer *session)
	killUnit(ctx context.Context, guid uint64, entry uint32, killer *session)
	questComplete(ctx context.Context, questID uint32, sess *session)
	processEvent(ctx context.Context, objectGUID uint64, eventID uint32, invokerGUID uint64)
	playerResurrected(ctx context.Context, sess *session)
	destroyGate(ctx context.Context, sess *session, entry uint32)
	worldStatesRequested()
	updatePlayerScore(ctx context.Context, sess *session, kind, value uint32) bool
	closestGraveyard(view *battlegroundView, sess *session) uint32
	initialWorldStates() [][2]uint32
	prematureWinner() uint32
	setDroppedFlag(guid uint64, team uint32)
	fillView(view *battlegroundView)
}

type battlegroundPlayer struct {
	team          uint32
	offlineRemove int64
}

// battlegroundObject is one BgObjects slot. A battleground object stays on the map while its respawn time runs, but nobody sees it.
type battlegroundObject struct {
	guid        uint64
	entry       uint32
	goType      uint8
	deactivated bool
	respawnAt   time.Time
}

// battleground is Battleground (Battleground.h). Every field belongs to the battleground worker; other goroutines read view.
type battleground struct {
	server                                          *Server
	zone                                            battlegroundZone
	name                                            string
	typeID, randomTypeID, mapID, instanceID         uint32
	clientInstanceID, bracketID                     uint32
	minLevel, maxLevel                              uint8
	minPlayersPerTeam, maxPlayersPerTeam            uint32
	startPositions                                  [2][4]float32
	startMaxDistSq                                  float32
	arena, rated, random, holiday, buffChange       bool
	arenaType                                       uint8
	status                                          uint32
	winner                                          uint8
	startTime, lastResurrectTime, resetStatTimer    uint32
	validPositionTimer                              uint32
	endTime, startDelay                             int32
	events                                          uint8
	startDelays                                     [4]int32
	startTexts                                      [4]uint32
	invited, playerCounts, teamScores               [2]uint32
	players                                         map[uint64]*battlegroundPlayer
	offlineQueue, resurrectQueue                    []uint64
	reviveQueue                                     map[uint64][]uint64
	prematureCountDown, inFreeSlotQueue, deleteThis bool
	prematureTimer                                  uint32
	objects                                         []battlegroundObject
	creatures                                       []uint64
	creatureSpawns                                  map[int]*bgCreatureSpawn
	arenaTeamIDs, arenaMMR                          [2]uint32
	arenaScores                                     [2]arenaTeamScore
	view                                            atomic.Pointer[battlegroundView]
}

// battlegroundView is the published copy of a battleground's state for readers outside the worker.
type battlegroundView struct {
	Status, StartTime, LastResurrectTime uint32
	EndTime                              int32
	Winner                               uint8
	Players                              map[uint64]uint32
	Invited, PlayerCounts, TeamScores    [2]uint32
	WorldStates                          [][2]uint32
	FlagKeepers                          [2]uint64
	FlagState                            [2]uint32
	Nodes, NodeStates                    [7]uint8
	Disadvantage, AllNodes, Perfection   [2]bool
	MineOwners                           [2]uint32
	Attackers                            int
	Phase                                uint8
	GateBroken                           bool
	VehiclesAlive                        [2]bool
}

// bgTeamIndex is Battleground::GetTeamIndexByTeamId (Battleground.h:478).
func bgTeamIndex(team uint32) int {
	if team == teamAlliance {
		return 0
	}
	return 1
}

// bgOtherTeam is Battleground::GetOtherTeam (Battleground.cpp:1705).
func bgOtherTeam(team uint32) uint32 {
	switch team {
	case 0:
		return 0
	case teamAlliance:
		return teamHorde
	}
	return teamAlliance
}

// sessionTeam is Player::GetTeam.
func sessionTeam(sess *session) uint32 {
	if effectiveTeamFor(sess.player) == 1 {
		return teamHorde
	}
	return teamAlliance
}

// sessionBGTeam is Player::GetBGTeam (Player.cpp:22463).
func sessionBGTeam(sess *session) uint32 {
	if sess.bgData.InstanceID == 0 {
		return sessionTeam(sess)
	}
	if sess.bgData.Team == 1 {
		return teamHorde
	}
	return teamAlliance
}

// publish refreshes the copy outside readers use; the worker calls it after every job and before criteria or scripts look at the match.
func (bg *battleground) publish() {
	view := &battlegroundView{Status: bg.status, StartTime: bg.startTime, LastResurrectTime: bg.lastResurrectTime, EndTime: bg.endTime, Winner: bg.winner, Players: make(map[uint64]uint32, len(bg.players)), Invited: bg.invited, PlayerCounts: bg.playerCounts, TeamScores: bg.teamScores, WorldStates: bg.zone.initialWorldStates()}
	for guid, player := range bg.players {
		view.Players[guid] = player.team
	}
	bg.zone.fillView(view)
	bg.view.Store(view)
}

// guids lists the players in the ascending order m_Players keeps.
func (bg *battleground) guids() []uint64 {
	guids := make([]uint64, 0, len(bg.players))
	for guid := range bg.players {
		guids = append(guids, guid)
	}
	sort.Slice(guids, func(i, j int) bool { return guids[i] < guids[j] })
	return guids
}

// findPlayer is ObjectAccessor::FindPlayer: the session of a player who is in the world.
func (bg *battleground) findPlayer(guid uint64) *session {
	if guid == 0 {
		return nil
	}
	if sess := bg.server.findSessionByGUID(guid); sess != nil && sess.player != nil && sess.worldReady.Load() {
		return sess
	}
	return nil
}

// eachPlayer is the _GetPlayer loop over m_Players (Battleground.cpp:496-510).
func (bg *battleground) eachPlayer(f func(sess *session, team uint32)) {
	for _, guid := range bg.guids() {
		player := bg.players[guid]
		if player == nil || player.offlineRemove != 0 {
			continue
		}
		if sess := bg.findPlayer(guid); sess != nil {
			f(sess, player.team)
		}
	}
}

// eachTeamPlayer is _GetPlayerForTeam (Battleground.cpp:512-526).
func (bg *battleground) eachTeamPlayer(team uint32, f func(sess *session)) {
	bg.eachPlayer(func(sess *session, playerTeam uint32) {
		if playerTeam == 0 {
			playerTeam = sessionTeam(sess)
		}
		if playerTeam == team {
			f(sess)
		}
	})
}

func (bg *battleground) isBattleground() bool { return !bg.arena }

func (bg *battleground) maxPlayers() uint32 { return bg.maxPlayersPerTeam * 2 }

// update is Battleground::Update (Battleground.cpp:161-238).
func (bg *battleground) update(ctx context.Context, diff uint32) {
	if len(bg.players) == 0 {
		if bg.invited[0] == 0 && bg.invited[1] == 0 {
			bg.deleteThis = true
		}
		return
	}
	switch bg.status {
	case BGStatusWaitJoin:
		bg.processJoin(ctx, diff)
		bg.checkSafePositions(diff)
	case BGStatusInProgress:
		bg.processOfflineQueue(ctx)
		if bg.arena {
			if bg.startTime >= arenaTimeLimit {
				bg.zone.end(ctx, 0)
				return
			}
			break
		}
		bg.processResurrect(ctx, diff)
		if bg.server.Config.BattlegroundPrematureFinishTimer != 0 && (bg.playerCounts[0] < bg.minPlayersPerTeam || bg.playerCounts[1] < bg.minPlayersPerTeam) {
			bg.processProgress(ctx, diff)
		} else {
			bg.prematureCountDown = false
		}
	case BGStatusWaitLeave:
		bg.processLeave(ctx, diff)
	}
	bg.startTime += diff
	bg.resetStatTimer += diff
	bg.updateObjects()
	bg.updateCreatures(ctx)
	bg.zone.postUpdate(ctx, diff)
}

// checkSafePositions is Battleground::_CheckSafePositions (Battleground.cpp:240-268).
func (bg *battleground) checkSafePositions(diff uint32) {
	if bg.startMaxDistSq == 0 {
		return
	}
	if bg.validPositionTimer += diff; bg.validPositionTimer < bgCheckPositionTime {
		return
	}
	bg.validPositionTimer = 0
	for _, guid := range bg.guids() {
		sess := bg.findPlayer(guid)
		if sess == nil || sessionIsGameMasterOn(sess) {
			continue
		}
		start := bg.startPositions[bgTeamIndex(sessionBGTeam(sess))]
		dx, dy, dz := sess.player.X-start[0], sess.player.Y-start[1], sess.player.Z-start[2]
		if dx*dx+dy*dy+dz*dz > bg.startMaxDistSq {
			sess.teleportTo(bg.mapID, start[0], start[1], start[2], start[3])
		}
	}
}

// processOfflineQueue is Battleground::_ProcessOfflineQueue (Battleground.cpp:270-296).
func (bg *battleground) processOfflineQueue(ctx context.Context) {
	if len(bg.offlineQueue) == 0 {
		return
	}
	guid := bg.offlineQueue[0]
	player := bg.players[guid]
	if player == nil || player.offlineRemove > time.Now().Unix() {
		return
	}
	if bg.isBattleground() {
		bg.server.trackBGDeserterByGUID(ctx, guid, bgDesertionTypeOffline)
	}
	bg.removePlayerAtLeave(ctx, guid, true, true)
	bg.offlineQueue = bg.offlineQueue[1:]
}

// processResurrect is Battleground::_ProcessResurrect (Battleground.cpp:298-358).
func (bg *battleground) processResurrect(ctx context.Context, diff uint32) {
	bg.lastResurrectTime += diff
	if bg.lastResurrectTime >= bgResurrectInterval {
		guides := make([]uint64, 0, len(bg.reviveQueue))
		for guide := range bg.reviveQueue {
			guides = append(guides, guide)
		}
		sort.Slice(guides, func(i, j int) bool { return guides[i] < guides[j] })
		for _, guide := range guides {
			healed := false
			for _, guid := range bg.reviveQueue[guide] {
				sess := bg.findPlayer(guid)
				if sess == nil {
					continue
				}
				if !healed {
					if motion := bg.server.findCreatureMotion(bg.mapID, bg.instanceID, guide); motion != nil {
						healed = true
						bg.server.castCreatureSpellTriggered(ctx, motion, bgSpellHeal, guide)
					}
				}
				sess.castSpellDirect(ctx, bgSpellResurrectVisual, guid)
				bg.resurrectQueue = append(bg.resurrectQueue, guid)
			}
		}
		clear(bg.reviveQueue)
		bg.lastResurrectTime = 0
	} else if bg.lastResurrectTime > 500 {
		for _, guid := range bg.resurrectQueue {
			if sess := bg.findPlayer(guid); sess != nil {
				sess.resurrectPlayerNoSickness(ctx, 1.0)
				sess.castSpellDirect(ctx, 6962, guid)
				sess.castSpellDirect(ctx, bgSpellHealMana, guid)
				sess.spawnCorpseBones(ctx)
			}
		}
		bg.resurrectQueue = nil
	}
}

// prematureWinner is Battleground::GetPrematureWinner (Battleground.cpp:360-369).
func (bg *battleground) prematureWinner() uint32 {
	if bg.playerCounts[0] >= bg.minPlayersPerTeam {
		return teamAlliance
	}
	if bg.playerCounts[1] >= bg.minPlayersPerTeam {
		return teamHorde
	}
	return 0
}

// processProgress is Battleground::_ProcessProgress (Battleground.cpp:371-406).
func (bg *battleground) processProgress(ctx context.Context, diff uint32) {
	const minute, step = uint32(60000), uint32(15000)
	if !bg.prematureCountDown {
		bg.prematureCountDown, bg.prematureTimer = true, uint32(bg.server.Config.BattlegroundPrematureFinishTimer)
		return
	}
	if bg.prematureTimer < diff {
		bg.zone.end(ctx, bg.zone.prematureWinner())
		bg.prematureCountDown = false
		return
	}
	if bg.server.bgTestingEnabled() {
		return
	}
	left := bg.prematureTimer - diff
	if left > minute {
		if left/minute != bg.prematureTimer/minute {
			bg.sendMessageToAll(ctx, langBGPrematureMinutes, bg.prematureTimer/minute)
		}
	} else if left/step != bg.prematureTimer/step {
		bg.sendMessageToAll(ctx, langBGPrematureSeconds, bg.prematureTimer/1000)
	}
	bg.prematureTimer = left
}

// processJoin is Battleground::_ProcessJoin (Battleground.cpp:408-516).
func (bg *battleground) processJoin(ctx context.Context, diff uint32) {
	bg.startDelay -= int32(diff)
	if bg.resetStatTimer > 5000 {
		bg.resetStatTimer = 0
		for _, guid := range bg.guids() {
			if sess := bg.findPlayer(guid); sess != nil {
				sess.resetAllPowers()
			}
		}
	}
	switch {
	case bg.events&bgStartingEvent1 == 0:
		bg.events |= bgStartingEvent1
		if !bg.zone.setup(ctx) {
			if bg.server.Logger != nil {
				bg.server.Logger.Error("battleground setup failed", "name", bg.name, "map", bg.mapID, "instance", bg.instanceID)
			}
			bg.endNow()
			return
		}
		bg.zone.startingEventCloseDoors(ctx)
		bg.startDelay = bg.startDelays[0]
		bg.sendBroadcastText(ctx, bg.startTexts[0], chatBGSystemNeutral, nil)
	case bg.startDelay <= bg.startDelays[1] && bg.events&bgStartingEvent2 == 0:
		bg.events |= bgStartingEvent2
		bg.sendBroadcastText(ctx, bg.startTexts[1], chatBGSystemNeutral, nil)
	case bg.startDelay <= bg.startDelays[2] && bg.events&bgStartingEvent3 == 0:
		bg.events |= bgStartingEvent3
		bg.sendBroadcastText(ctx, bg.startTexts[2], chatBGSystemNeutral, nil)
	case bg.startDelay <= 0 && bg.events&bgStartingEvent4 == 0:
		bg.events |= bgStartingEvent4
		bg.zone.startingEventOpenDoors(ctx)
		bg.sendBroadcastText(ctx, bg.startTexts[3], chatBGSystemNeutral, nil)
		bg.status, bg.startDelay = BGStatusInProgress, bg.startDelays[3]
		bg.publish()
		if bg.arena {
			bg.startArena(ctx)
			return
		}
		bg.playSoundToAll(bgSoundStart)
		for _, guid := range bg.guids() {
			if sess := bg.findPlayer(guid); sess != nil {
				sess.removeAura(bgSpellPreparation)
				sess.resetAllPowers()
			}
		}
		if bg.server.Config.BattlegroundQueueAnnouncerEnable {
			bg.server.sendWorldString(ctx, langBGStartedAnnounce, bg.name, uint32(bg.minLevel), uint32(bg.maxLevel))
		}
		bg.server.triggerArenaBGEvent(bg.mapID, bg.scriptTypeID(), bg.instanceID, scripting.BGEventOnStart)
	}
}

// processLeave is Battleground::_ProcessLeave (Battleground.cpp:518-539).
func (bg *battleground) processLeave(ctx context.Context, diff uint32) {
	if bg.endTime -= int32(diff); bg.endTime > 0 {
		return
	}
	bg.endTime = 0
	for _, guid := range bg.guids() {
		bg.removePlayerAtLeave(ctx, guid, true, true)
	}
}

func (bg *battleground) scriptTypeID() uint32 { return bg.typeID }

func (bg *battleground) sendPacketToAll(opcode uint16, payload []byte) {
	bg.eachPlayer(func(sess *session, _ uint32) { _ = sess.write(opcode, payload, true) })
}

// sendPacketToTeam is Battleground::SendPacketToTeam (Battleground.cpp:547-558) without the sender.
func (bg *battleground) sendPacketToTeam(team uint32, opcode uint16, payload []byte, sender uint64) {
	bg.eachTeamPlayer(team, func(sess *session) {
		if sess.playerGUID != sender {
			_ = sess.write(opcode, payload, true)
		}
	})
}

func (bg *battleground) updateWorldState(variable, value uint32) {
	bg.eachPlayer(func(sess *session, _ uint32) { sess.sendWorldState(variable, value) })
}

func (bg *battleground) playSoundToAll(sound uint32) {
	bg.sendPacketToAll(uint16(protocol.OpcodeSMSG_PLAY_SOUND), buildPlaySound(sound))
}

// sendBroadcastText is Battleground::SendBroadcastText (Battleground.cpp:565-577) in each player's language.
func (bg *battleground) sendBroadcastText(ctx context.Context, textID uint32, chatType uint8, target *session) {
	if textID == 0 {
		return
	}
	row, found := bg.server.lookupBroadcastText(ctx, textID)
	if !found {
		return
	}
	targetGUID, payloads := uint64(0), map[uint8][]byte{}
	if target != nil {
		targetGUID = target.playerGUID
	}
	bg.eachPlayer(func(sess *session, _ uint32) {
		payload := payloads[sess.locale]
		if payload == nil {
			payload = protocol.BuildChatMessageWithOptions(chatType, row.language, 0, targetGUID, bg.server.broadcastTextGetText(ctx, textID, row, sess.locale, 0), "", false, "", 0)
			payloads[sess.locale] = payload
		}
		_ = sess.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), payload, true)
	})
}

// sendMessageToAll is Battleground::PSendMessageToAll (Battleground.cpp:1567) as a system message.
func (bg *battleground) sendMessageToAll(ctx context.Context, entry uint32, args ...any) {
	bg.sendPacketToAll(uint16(protocol.OpcodeSMSG_MESSAGECHAT), protocol.BuildSystemChatMessage(bg.server.trinityString(ctx, entry, args...)))
}

func (bg *battleground) castSpellOnTeam(ctx context.Context, spellID, team uint32) {
	bg.eachTeamPlayer(team, func(sess *session) { sess.castSpellDirect(ctx, spellID, sess.playerGUID) })
}

// rewardHonorToTeam is Battleground::RewardHonorToTeam (Battleground.cpp:633).
func (bg *battleground) rewardHonorToTeam(ctx context.Context, honor, team uint32) {
	bg.eachTeamPlayer(team, func(sess *session) { bg.zone.updatePlayerScore(ctx, sess, bgScoreBonusHonor, honor) })
}

// rewardReputationToTeam is Battleground::RewardReputationToTeam (Battleground.cpp:640); giveReputation adds the aura bonuses.
func (bg *battleground) rewardReputationToTeam(ctx context.Context, faction, reputation, team uint32) {
	bg.eachTeamPlayer(team, func(sess *session) { sess.giveReputation(ctx, faction, int32(reputation)) })
}

// bonusHonorFromKill is Battleground::GetBonusHonorFromKill (Battleground.cpp:806).
func (bg *battleground) bonusHonorFromKill(kills uint32) uint32 {
	return honorAtLevel(min(uint32(bg.maxLevel), 80), float32(kills))
}

// end is Battleground::EndBattleground (Battleground.cpp:667-804).
func (bg *battleground) end(ctx context.Context, winner uint32) {
	s := bg.server
	bg.removeFromFreeSlotQueue()
	switch winner {
	case teamAlliance:
		if bg.isBattleground() {
			bg.sendBroadcastText(ctx, bgTextAllianceWins, chatBGSystemNeutral, nil)
		}
		bg.playSoundToAll(bgSoundAllianceWins)
		bg.winner = 1
	case teamHorde:
		if bg.isBattleground() {
			bg.sendBroadcastText(ctx, bgTextHordeWins, chatBGSystemNeutral, nil)
		}
		bg.playSoundToAll(bgSoundHordeWins)
		bg.winner = 0
	default:
		bg.winner = 2
	}
	winnerIndex := uint32(2)
	if winner != 0 {
		winnerIndex = uint32(bgTeamIndex(winner))
	}
	var statsID uint64
	if bg.isBattleground() {
		statsID = s.insertBattlegroundStats(uint32(bg.winner), uint32(bg.minLevel)/10, bg.randomTypeID)
	}
	bg.status, bg.endTime = BGStatusWaitLeave, bgAutoRemoveTime
	bg.publish()
	logData := bg.logData()
	bonus := bg.random || s.isBGWeekend(ctx, bg.typeID)
	bg.eachPlayer(func(sess *session, team uint32) {
		if sess.hasAuraType(spellAuraSpiritOfRedemption) {
			sess.removeAurasByType(spellAuraModShapeshift)
		}
		if sess.isDeadOrGhost() {
			sess.resurrectPlayerNoSickness(ctx, 1.0)
			sess.spawnCorpseBones(ctx)
		} else {
			sess.combatStopWithPets(ctx, false)
		}
		winnerKills, loserKills, winnerArena := s.Config.BGRewardWinnerHonorFirst, s.Config.BGRewardLoserHonorFirst, s.Config.BGRewardWinnerArenaFirst
		if sess.randomBGWinner {
			winnerKills, loserKills, winnerArena = s.Config.BGRewardWinnerHonorLast, s.Config.BGRewardLoserHonorLast, s.Config.BGRewardWinnerArenaLast
		}
		if bg.isBattleground() {
			s.recordBattlegroundPlayerStats(bg.mapID, bg.instanceID, bg.randomTypeID, statsID, winnerIndex, []*session{sess})
		}
		if team == winner {
			if bonus {
				bg.zone.updatePlayerScore(ctx, sess, bgScoreBonusHonor, bg.bonusHonorFromKill(uint32(winnerKills)))
				if bg.minLevel >= bgAwardArenaPointsMinLevel {
					sess.modifyArenaPoints(ctx, int32(winnerArena))
				}
				if !sess.randomBGWinner {
					s.setRandomBGWinner(sess)
				}
			}
			sess.updateAchievementCriteria(criteriaTypeWinBG, sess.player.Map, 1)
		} else if bonus {
			bg.zone.updatePlayerScore(ctx, sess, bgScoreBonusHonor, bg.bonusHonorFromKill(uint32(loserKills)))
		}
		sess.resetAllPowers()
		sess.combatStopWithPets(ctx, true)
		sess.sendClientControl(sess.playerGUID, false)
		_ = sess.write(uint16(protocol.OpcodeMSG_PVP_LOG_DATA), logData, true)
		if slot := bg.queueSlot(sess); slot >= 0 {
			_ = sess.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_STATUS), bg.statusPacket(uint32(slot), BGStatusInProgress, uint32(bgAutoRemoveTime), bg.startTime, bg.arenaType, sessionBGTeam(sess)), true)
		}
		sess.updateAchievementCriteria(criteriaTypeCompleteBattleground, sess.player.Map, 1)
	})
	s.triggerArenaBGEvent(bg.mapID, bg.scriptTypeID(), bg.instanceID, scripting.BGEventOnEnd, winnerIndex)
}

// queueSlot is Player::GetBattlegroundQueueIndex for this battleground's queue, or -1.
func (bg *battleground) queueSlot(sess *session) int {
	return bgQueueSlotFor(sess, bgQueueTypeID(bg.typeID, bg.arenaType))
}

// removePlayerAtLeave is Battleground::RemovePlayerAtLeave (Battleground.cpp:817-932).
func (bg *battleground) removePlayerAtLeave(ctx context.Context, guid uint64, transport, sendPacket bool) {
	s := bg.server
	bg.leaveRatedMatch(guid)
	team, participant := uint32(0), false
	if player := bg.players[guid]; player != nil {
		team, participant = player.team, true
		if index := bgTeamIndex(team); bg.playerCounts[index] > 0 {
			bg.playerCounts[index]--
		}
		delete(bg.players, guid)
	}
	s.deleteBGScoreRow(bg.mapID, bg.instanceID, guid)
	bg.removePlayerFromResurrectQueue(guid)
	sess := bg.findPlayer(guid)
	if sess != nil {
		if sess.hasAuraType(spellAuraSpiritOfRedemption) {
			sess.removeAurasByType(spellAuraModShapeshift)
		}
		sess.removeAurasByType(spellAuraMounted)
		if sess.isDeadOrGhost() {
			sess.resurrectPlayerNoSickness(ctx, 1.0)
			sess.spawnCorpseBones(ctx)
		}
	} else {
		s.offlineResurrect(ctx, guid)
	}
	bg.zone.removePlayer(ctx, sess, guid, team)
	if participant {
		if sess != nil {
			sess.clearAFKReporters()
			if bg.arena {
				sess.unsummonPet(ctx, petSaveNotInSlot)
				sess.resummonTemporaryPet(ctx)
			}
			slot := bg.queueSlot(sess)
			if sendPacket && slot >= 0 {
				_ = sess.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_STATUS), buildBattlefieldStatusNone(uint32(slot)), true)
			}
			if slot >= 0 {
				sess.bgQueues[slot] = bgQueueEntry{}
			}
		}
		s.removeGUIDFromBGRaid(bg.instanceID, uint8(bgTeamIndex(team)), guid, sess)
		if index := bgTeamIndex(team); bg.invited[index] > 0 {
			bg.invited[index]--
		}
		if bg.isBattleground() && bg.status < BGStatusWaitLeave {
			bg.addToFreeSlotQueue()
			s.bgManager.scheduleQueueUpdate(0, 0, bgQueueTypeID(bg.typeID, bg.arenaType), bg.typeID, bg.bracketID)
		}
		bg.sendPacketToTeam(team, uint16(protocol.OpcodeSMSG_BATTLEGROUND_PLAYER_LEFT), buildPlayerLeftBattlegroundPacket(guid), guid)
	}
	if sess != nil {
		sess.setBattlegroundID(0, 0)
		sess.setBGTeam(0)
		sess.resetAchievementCriteriaByCondition(criteriaConditionBGMap, bg.mapID, true)
		if transport {
			sess.teleportToBGEntryPoint()
		}
	}
}

// startBattleground is Battleground::StartBattleground (Battleground.cpp:963).
func (bg *battleground) startBattleground() {
	bg.startTime, bg.lastResurrectTime = 0, 0
	bg.addToFreeSlotQueue()
	bg.server.bgManager.addBattleground(bg)
}

// addPlayer is Battleground::AddPlayer (Battleground.cpp:976-1033).
func (bg *battleground) addPlayer(ctx context.Context, sess *session) {
	if sess.player.PlayerFlags&playerFlagAFK != 0 {
		sess.setPlayerAFK(false)
	}
	team, guid := sessionBGTeam(sess), sess.playerGUID
	bg.players[guid] = &battlegroundPlayer{team: team}
	bg.playerCounts[bgTeamIndex(team)]++
	bg.sendPacketToTeam(team, uint16(protocol.OpcodeSMSG_BATTLEGROUND_PLAYER_JOINED), buildPlayerJoinedBattlegroundPacket(guid), guid)
	sess.removeAurasByType(spellAuraMounted)
	if bg.arena {
		bg.prepareArenaPlayer(ctx, sess)
	} else if bg.status == BGStatusWaitJoin {
		sess.castSpellDirect(ctx, bgSpellPreparation, guid)
	}
	sess.resetAchievementCriteriaByCondition(criteriaConditionBGMap, bg.mapID, true)
	bg.playerAddedCheckIfRunning(sess)
	bg.server.addOrSetPlayerToCorrectBGGroup(sess)
}

// playerAddedCheckIfRunning is Battleground::PlayerAddedToBGCheckIfBGIsRunning (Battleground.cpp:1721).
func (bg *battleground) playerAddedCheckIfRunning(sess *session) {
	if bg.status != BGStatusWaitLeave {
		return
	}
	bg.publish()
	sess.sendClientControl(sess.playerGUID, false)
	_ = sess.write(uint16(protocol.OpcodeMSG_PVP_LOG_DATA), bg.logData(), true)
	if slot := bg.queueSlot(sess); slot >= 0 {
		_ = sess.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_STATUS), bg.statusPacket(uint32(slot), BGStatusInProgress, uint32(bg.endTime), bg.startTime, bg.arenaType, sessionBGTeam(sess)), true)
	}
}

// playerLoggedIn is Battleground::EventPlayerLoggedIn (Battleground.cpp:1068).
func (bg *battleground) playerLoggedIn(sess *session) {
	for i, guid := range bg.offlineQueue {
		if guid == sess.playerGUID {
			bg.offlineQueue = append(bg.offlineQueue[:i], bg.offlineQueue[i+1:]...)
			break
		}
	}
	if player := bg.players[sess.playerGUID]; player != nil {
		player.offlineRemove = 0
	}
	bg.playerAddedCheckIfRunning(sess)
}

// playerLoggedOut is Battleground::EventPlayerLoggedOut (Battleground.cpp:1088).
func (bg *battleground) playerLoggedOut(ctx context.Context, sess *session) {
	player := bg.players[sess.playerGUID]
	if player == nil {
		return
	}
	bg.offlineQueue = append(bg.offlineQueue, sess.playerGUID)
	player.offlineRemove = time.Now().Unix() + bgOfflineSeconds
	if bg.status == BGStatusInProgress {
		bg.zone.removePlayer(ctx, sess, sess.playerGUID, player.team)
	}
}

func (bg *battleground) addToFreeSlotQueue() {
	if !bg.inFreeSlotQueue && bg.isBattleground() {
		bg.server.bgManager.addToFreeSlotQueue(bg)
		bg.inFreeSlotQueue = true
	}
}

func (bg *battleground) removeFromFreeSlotQueue() {
	if bg.inFreeSlotQueue {
		bg.server.bgManager.removeFromFreeSlotQueue(bg)
		bg.inFreeSlotQueue = false
	}
}

// freeSlotsForTeam is Battleground::GetFreeSlotsForTeam (Battleground.cpp:1131-1190).
func (bg *battleground) freeSlotsForTeam(team uint32) uint32 {
	index := bgTeamIndex(team)
	thisInvited, otherInvited, thisPlayers, otherPlayers := bg.invited[index], bg.invited[1-index], bg.playerCounts[index], bg.playerCounts[1-index]
	room := uint32(0)
	if thisInvited < bg.maxPlayersPerTeam {
		room = bg.maxPlayersPerTeam - thisInvited
	}
	if bg.status == BGStatusWaitJoin && uint8(bg.server.Config.BattlegroundInvitationType) == bgQueueInvitationNoBalance {
		return room
	}
	if bg.status != BGStatusInProgress && bg.status != BGStatusWaitJoin {
		return 0
	}
	diff, playerDiff := uint32(0), uint32(0)
	if otherInvited == thisInvited {
		diff = 1
	} else if otherInvited > thisInvited {
		diff = otherInvited - thisInvited
	}
	if otherPlayers == thisPlayers {
		playerDiff = 1
	} else if otherPlayers > thisPlayers {
		playerDiff = otherPlayers - thisPlayers
	} else if thisInvited <= bg.minPlayersPerTeam {
		playerDiff = bg.minPlayersPerTeam - thisInvited + 1
	}
	return min(diff, room, playerDiff)
}

func (bg *battleground) hasFreeSlots() bool { return uint32(len(bg.players)) < bg.maxPlayers() }

// updatePlayerScore is Battleground::UpdatePlayerScore (Battleground.cpp:1223); rewardHonorPoints adds the bonus honor to the row itself.
func (bg *battleground) updatePlayerScore(ctx context.Context, sess *session, kind, value uint32) bool {
	key := bgScoreKey{MapID: bg.mapID, InstanceID: bg.instanceID}
	if kind == bgScoreBonusHonor && bg.isBattleground() {
		if !bg.server.hasBGScoreRow(key, sess.playerGUID) {
			return false
		}
		sess.rewardHonorPoints(ctx, value)
		return true
	}
	return bg.server.updateBGScoreRow(key, sess.playerGUID, func(row *bgPlayerScore) {
		switch kind {
		case bgScoreKillingBlows:
			row.KillingBlows += value
		case bgScoreDeaths:
			row.Deaths += value
		case bgScoreHonorableKills:
			row.HonorableKills += value
		case bgScoreFlagCaptures:
			row.FlagCaptures += value
		case bgScoreFlagReturns:
			row.FlagReturns += value
		case bgScoreBasesAssaulted:
			row.BasesAssaulted += value
		case bgScoreBasesDefended:
			row.BasesDefended += value
		case bgScoreGraveyardsAssaulted:
			row.GraveyardsAssaulted += value
		case bgScoreGraveyardsDefended:
			row.GraveyardsDefended += value
		case bgScoreTowersAssaulted:
			row.TowersAssaulted += value
		case bgScoreTowersDefended:
			row.TowersDefended += value
		case bgScoreMinesCaptured:
			row.MinesCaptured += value
		case bgScoreDestroyedDemolisher:
			row.DemolishersDestroyed += value
		case bgScoreDestroyedWall:
			row.GatesDestroyed += value
		}
	})
}

// killPlayer is Battleground::HandleKillPlayer (Battleground.cpp:1662-1694).
func (bg *battleground) killPlayer(ctx context.Context, victim, killer *session) {
	bg.zone.updatePlayerScore(ctx, victim, bgScoreDeaths, 1)
	if killer != nil {
		if killer == victim {
			return
		}
		bg.zone.updatePlayerScore(ctx, killer, bgScoreHonorableKills, 1)
		bg.zone.updatePlayerScore(ctx, killer, bgScoreKillingBlows, 1)
		for _, guid := range bg.guids() {
			credited := bg.findPlayer(guid)
			if credited == nil || credited == killer || sessionTeam(credited) != sessionTeam(killer) || credited.player.Map != victim.player.Map {
				continue
			}
			x, y, z := groupRewardAnchorPos(credited)
			if ResolveGroupXPDistance(distance3D(x, y, z, victim.player.X, victim.player.Y, victim.player.Z), groupRewardAnchorReach(credited), float64(victim.player.CombatReach)) <= bg.server.Config.MaxGroupXPDistance {
				bg.zone.updatePlayerScore(ctx, credited, bgScoreHonorableKills, 1)
			}
		}
	}
	if bg.isBattleground() {
		victim.player.UnitFlags |= unitFlagSkinnable
		victim.sendPlayerUpdate()
		killer.rewardBattlegroundKillXP(ctx, victim)
	}
}

// useFlag is the FLAGSTAND and FLAGDROP tail of GameObject::Use (GameObject.cpp:1976-1985, 2016-2040).
func (bg *battleground) useFlag(ctx context.Context, sess *session, object dynamicGameObjectState) {
	if object.Type == GameObjectTypeFlagStand || bg.randomTypeID == 2 && (object.Entry == wsGroundFlagA || object.Entry == wsGroundFlagH) || bg.randomTypeID == 7 && object.Entry == eyGroundFlag {
		bg.zone.playerClickedOnFlag(ctx, sess, object)
	}
	if object.Type == GameObjectTypeFlagDrop {
		bg.server.despawnDynamicGameObjectInInstance(object.Map, object.InstanceID, object.GUID)
	}
}

// addPlayerToResurrectQueue is Battleground::AddPlayerToResurrectQueue (Battleground.cpp:1238).
func (bg *battleground) addPlayerToResurrectQueue(ctx context.Context, guide, guid uint64) {
	bg.reviveQueue[guide] = append(bg.reviveQueue[guide], guid)
	if sess := bg.findPlayer(guid); sess != nil {
		sess.castSpellDirect(ctx, bgSpellWaitResurrect, guid)
	}
}

// removePlayerFromResurrectQueue is Battleground::RemovePlayerFromResurrectQueue (Battleground.cpp:1249).
func (bg *battleground) removePlayerFromResurrectQueue(guid uint64) {
	for guide, queue := range bg.reviveQueue {
		for i, queued := range queue {
			if queued != guid {
				continue
			}
			bg.reviveQueue[guide] = append(queue[:i], queue[i+1:]...)
			if sess := bg.findPlayer(guid); sess != nil {
				sess.removeAura(bgSpellWaitResurrect)
			}
			return
		}
	}
}

// relocateDeadPlayers is Battleground::RelocateDeadPlayers (Battleground.cpp:1266).
func (bg *battleground) relocateDeadPlayers(guide uint64) {
	ghosts := bg.reviveQueue[guide]
	if len(ghosts) == 0 {
		return
	}
	bg.publish()
	grave := uint32(0)
	for _, guid := range ghosts {
		sess := bg.findPlayer(guid)
		if sess == nil {
			continue
		}
		if grave == 0 {
			grave = bg.zone.closestGraveyard(bg.view.Load(), sess)
		}
		if loc, found, err := bg.server.Data.WorldSafeLoc(grave); err == nil && found {
			sess.teleportTo(bg.mapID, loc.X, loc.Y, loc.Z, sess.player.Orientation)
		}
	}
	bg.reviveQueue[guide] = nil
}

// addObject is Battleground::AddObject (Battleground.cpp:1290-1350).
func (bg *battleground) addObject(ctx context.Context, slot int, entry uint32, x, y, z, o float32, rotation [4]float32) bool {
	s := bg.server
	if rotation == ([4]float32{}) {
		rotation = rotationFromOrientation(o)
	}
	object := (&outdoorPvPManager{server: s}).newObject(ctx, outdoorObject{entry: entry, mapID: bg.mapID, x: x, y: y, z: z, o: o, rotation: rotation})
	if object == nil {
		if s.Logger != nil {
			s.Logger.Error("battleground gameobject template not found", "entry", entry, "map", bg.mapID, "instance", bg.instanceID)
		}
		return false
	}
	object.InstanceID, object.AnimProgress = bg.instanceID, 255
	s.spawnDynamicGameObject(object)
	bg.objects[slot] = battlegroundObject{guid: object.GUID, entry: entry, goType: object.Type}
	return true
}

// doorClose is Battleground::DoorClose (Battleground.cpp:1361).
func (bg *battleground) doorClose(slot int) {
	object := bg.server.gameObjectState(bg.mapID, bg.instanceID, bg.objects[slot].guid)
	if object == nil {
		return
	}
	bg.server.objectsMu.RLock()
	open := object.LootState == goLootStateActivated && object.State != GameObjectStateReady
	bg.server.objectsMu.RUnlock()
	if open {
		bg.server.setGameObjectLootState(bg.mapID, bg.instanceID, bg.objects[slot].guid, goLootStateReady, 0)
		bg.server.setGameObjectStateInInstance(bg.mapID, bg.instanceID, bg.objects[slot].guid, GameObjectStateReady)
	}
}

// doorOpen is Battleground::DoorOpen (Battleground.cpp:1378).
func (bg *battleground) doorOpen(slot int) {
	bg.server.setGameObjectLootState(bg.mapID, bg.instanceID, bg.objects[slot].guid, goLootStateActivated, 0)
	bg.server.setGameObjectStateInInstance(bg.mapID, bg.instanceID, bg.objects[slot].guid, GameObjectStateActive)
}

// spawnObject is Battleground::SpawnBGObject (Battleground.cpp:1415) with the following GameObject::Update applied right away.
func (bg *battleground) spawnObject(slot int, respawn uint32) {
	object := &bg.objects[slot]
	if object.guid == 0 {
		return
	}
	if respawn != 0 {
		object.respawnAt = time.Now().Add(time.Duration(respawn) * time.Second)
		if !object.deactivated {
			object.deactivated = true
			bg.server.setGameObjectLootState(bg.mapID, bg.instanceID, object.guid, goLootStateJustDeactivated, 0)
		}
		bg.showObject(object, false)
		return
	}
	object.respawnAt = time.Time{}
	if object.deactivated {
		object.deactivated = false
		bg.server.setGameObjectLootState(bg.mapID, bg.instanceID, object.guid, goLootStateReady, 0)
	}
	bg.showObject(object, true)
}

// updateObjects brings back objects whose respawn time has run out, the GO_READY arm of GameObject::Update (GameObject.cpp:556-625).
func (bg *battleground) updateObjects() {
	now := time.Now()
	for i := range bg.objects {
		object := &bg.objects[i]
		if object.respawnAt.IsZero() || now.Before(object.respawnAt) {
			continue
		}
		object.respawnAt, object.deactivated = time.Time{}, false
		bg.server.setGameObjectLootState(bg.mapID, bg.instanceID, object.guid, goLootStateReady, 0)
		if object.goType == GameObjectTypeDoor || object.goType == GameObjectTypeButton {
			if live := bg.server.gameObjectState(bg.mapID, bg.instanceID, object.guid); live != nil && live.State != GameObjectStateReady {
				bg.server.setGameObjectStateInInstance(bg.mapID, bg.instanceID, object.guid, GameObjectStateReady)
			}
		}
		bg.showObject(object, true)
	}
}

func (bg *battleground) showObject(object *battlegroundObject, shown bool) {
	s := bg.server
	if s.isGameObjectHiddenInInstance(bg.mapID, bg.instanceID, object.guid) != shown {
		return
	}
	s.setGameObjectHiddenInInstance(bg.mapID, bg.instanceID, object.guid, !shown)
	if !shown {
		s.broadcastDestroyObjectInstanceWide(bg.mapID, bg.instanceID, object.guid)
		return
	}
	s.objectsMu.RLock()
	var state dynamicGameObjectState
	live := s.gameObjectStateLocked(bg.mapID, bg.instanceID, object.guid)
	if live != nil {
		state = *live
	}
	s.objectsMu.RUnlock()
	if live != nil {
		s.broadcastGameObjectCreateForState(&state)
	}
}

// addSpiritGuide is Battleground::AddSpiritGuide (Battleground.cpp:1537).
func (bg *battleground) addSpiritGuide(ctx context.Context, slot int, graveyard uint32, o float32, team uint32) bool {
	loc, found, err := bg.server.Data.WorldSafeLoc(graveyard)
	return err == nil && found && bg.addSpiritGuideAt(ctx, slot, loc.X, loc.Y, loc.Z, o, team)
}

func (bg *battleground) addSpiritGuideAt(ctx context.Context, slot int, x, y, z, o float32, team uint32) bool {
	entry := bgCreatureSpiritGuideH
	if team == teamAlliance {
		entry = bgCreatureSpiritGuideA
	}
	guide := bg.server.summonTempCreature(ctx, tempSummonOrigin{Map: bg.mapID, InstanceID: bg.instanceID, X: x, Y: y, Z: z, O: o, Phase: 1, HasPhase: true, SuppressSummonHooks: true, InitStats: bg.server.initBattlegroundSpiritGuide}, entry, x, y, z, o, tempSummonManualDespawn, 0)
	if guide == nil {
		bg.endNow()
		return false
	}
	bg.creatures[slot] = guide.GUID
	return true
}

// delCreature is Battleground::DelCreature (Battleground.cpp:1488).
func (bg *battleground) delCreature(ctx context.Context, slot int) {
	if bg.creatures[slot] != 0 {
		bg.server.despawnCreatureMotion(ctx, bg.mapID, bg.instanceID, bg.creatures[slot])
		bg.creatures[slot] = 0
	}
	delete(bg.creatureSpawns, slot)
}

// delObject is Battleground::DelObject (Battleground.cpp:1506).
func (bg *battleground) delObject(slot int) {
	if bg.objects[slot].guid != 0 {
		bg.server.despawnDynamicGameObjectInInstance(bg.mapID, bg.instanceID, bg.objects[slot].guid)
		bg.objects[slot] = battlegroundObject{}
	}
}

// endNow is Battleground::EndNow (Battleground.cpp:1583).
func (bg *battleground) endNow() {
	bg.removeFromFreeSlotQueue()
	bg.status, bg.endTime = BGStatusWaitLeave, 0
}

// triggerBuff is Battleground::HandleTriggerBuff (Battleground.cpp:1593-1630).
func (bg *battleground) triggerBuff(guid uint64) {
	slot := len(bg.objects) - 1
	for ; slot >= 0 && bg.objects[slot].guid != guid; slot-- {
	}
	if slot < 0 || bg.objects[slot].goType != GameObjectTypeTrap || bg.objects[slot].deactivated {
		return
	}
	buff, entry := rand.Intn(3), bg.objects[slot].entry
	if bg.buffChange && entry != bgBuffEntries[buff] {
		bg.spawnObject(slot, bgRespawnOneDay)
		for current, currentEntry := range bgBuffEntries {
			if entry == currentEntry {
				slot += buff - current
			}
		}
	}
	bg.spawnObject(slot, bgBuffRespawnTime)
}

// destroy is the Battleground destructor (Battleground.cpp:124-156).
func (bg *battleground) destroy(ctx context.Context) {
	bg.server.triggerArenaBGEvent(bg.mapID, bg.scriptTypeID(), bg.instanceID, scripting.BGEventOnPreDestroy)
	for i := range bg.creatures {
		bg.delCreature(ctx, i)
	}
	for i := range bg.objects {
		bg.delObject(i)
	}
	bg.server.removeInstanceTransports(bg.instanceID)
	bg.server.bgManager.removeBattleground(bg)
	bg.removeFromFreeSlotQueue()
	bg.server.clearBGScoreTable(bgScoreKey{MapID: bg.mapID, InstanceID: bg.instanceID})
}

func (bg *battleground) startTimedAchievement(timedType, entry uint32) {
	for _, guid := range bg.guids() {
		if sess := bg.findPlayer(guid); sess != nil {
			sess.startTimedAchievement(timedType, entry)
		}
	}
}

func (bg *battleground) setup(context.Context) bool                                            { return true }
func (bg *battleground) startingEventCloseDoors(context.Context)                               {}
func (bg *battleground) startingEventOpenDoors(context.Context)                                {}
func (bg *battleground) killUnit(context.Context, uint64, uint32, *session)                    {}
func (bg *battleground) questComplete(context.Context, uint32, *session)                       {}
func (bg *battleground) processEvent(context.Context, uint64, uint32, uint64)                  {}
func (bg *battleground) playerResurrected(context.Context, *session)                           {}
func (bg *battleground) destroyGate(context.Context, *session, uint32)                         {}
func (bg *battleground) worldStatesRequested()                                                 {}
func (bg *battleground) checkWinConditions(context.Context)                                    {}
func (bg *battleground) resetZone()                                                            {}
func (bg *battleground) removePlayer(context.Context, *session, uint64, uint32)                {}
func (bg *battleground) postUpdate(context.Context, uint32)                                    {}
func (bg *battleground) handleAreaTrigger(context.Context, *session, uint32)                   {}
func (bg *battleground) playerClickedOnFlag(context.Context, *session, dynamicGameObjectState) {}
func (bg *battleground) playerDroppedFlag(context.Context, *session)                           {}
func (bg *battleground) initialWorldStates() [][2]uint32                                       { return nil }
func (bg *battleground) setDroppedFlag(uint64, uint32)                                         {}
func (bg *battleground) fillView(*battlegroundView)                                            {}
func (bg *battleground) closestGraveyard(*battlegroundView, *session) uint32                   { return 0 }
