package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	langArenaQueueJoined = uint32(718)
	langArenaQueueLeft   = uint32(719)
	langArenaDisabled    = uint32(748)
)

// joinArena is WorldSession::HandleBattlemasterJoinArena (BattleGroundHandler.cpp:610-793) after the battlemaster and slot checks.
func (m *battlegroundManager) joinArena(ctx context.Context, sess *session, arenaType uint8, asGroup, rated bool) {
	s := m.server
	template := s.bgTemplateForType(ctx, battlegroundAA)
	if sess.player == nil || sess.bgData.InstanceID != 0 || template == nil {
		return
	}
	bracket, found := s.bgBracketForLevel(template.mapID, uint32(sess.player.Level))
	if !found {
		return
	}
	queueType, members, result := bgQueueTypeID(battlegroundAA, arenaType), []*session{sess}, int32(battlegroundAA)
	var party *groupState
	if !asGroup {
		switch {
		case isLFGUsing(sess, sess.playerGUID):
			sess.sendJoinedBGResult(groupJoinBattlegroundLFGCantUse)
			return
		case !sess.canJoinArenas:
			sess.sendJoinedBGResult(groupJoinBattlegroundFailed)
			return
		case bgQueueSlotFor(sess, queueType) >= 0 || memberFreeBGQueueIndex(sess) < 0:
			return
		}
	} else {
		if party = s.findGroupByID(sess.groupID); party == nil || party.LeaderGUID != sess.playerGUID {
			return
		}
		members, result = sess.arenaGroupJoinResult(party, template.mapID, arenaType, rated)
	}
	group := bgGroupQueueInfo{bgTypeID: battlegroundAA, arenaType: arenaType, isRated: rated}
	if rated {
		team := s.arenaTeams.team(s.arenaTeams.teamIDOf(sess.playerGUID, uint32(arenaType)))
		if team == nil {
			sess.sendNotInArenaTeam(arenaType)
			return
		}
		group.arenaTeamID, group.arenaTeamRating, group.previousOpponentsTeamID = team.id, max(team.rating, 1), team.previousOpponents
		group.arenaMatchmakerRating = s.arenaTeams.averageMMR(team.id, sess.groupID)
	}
	if result <= 0 {
		sess.sendGroupJoinBGResult(party.Members, result)
	} else {
		queue := m.queues[queueType]
		queued := queue.addArenaGroup(ctx, sess, members, group, bracket)
		average := queue.averageWait(queued, bracket.id)
		if asGroup {
			template.rated = rated
		}
		source := template.statusSource()
		for _, member := range members {
			member.enterBGQueue(source, queued, battlegroundAA, average)
			if asGroup {
				member.sendJoinedBGResult(result)
			}
		}
	}
	m.scheduleQueueUpdate(group.arenaMatchmakerRating, arenaType, queueType, battlegroundAA, bracket.id)
}

// sendNotInArenaTeam is WorldSession::SendNotInArenaTeamPacket (ArenaTeamHandler.cpp:414).
func (s *session) sendNotInArenaTeam(arenaType uint8) {
	buf := protocol.NewBuffer(5)
	buf.WriteU32(0)
	buf.WriteU8(arenaType)
	_ = s.write(uint16(protocol.OpcodeSMSG_ARENA_ERROR), buf.Bytes(), true)
}

// arenaGroupJoinResult is Group::CanJoinBattlegroundQueue (Group.cpp:2024-2104) for an arena, with the members when it succeeds.
func (s *session) arenaGroupJoinResult(party *groupState, mapID uint32, arenaType uint8, rated bool) ([]*session, int32) {
	if party.IsLFG {
		return nil, groupJoinBattlegroundLFGCantUse
	}
	maxSize, found := battlemasterMaxGroupSize(s.server, battlegroundAA)
	if !found {
		return nil, 0
	}
	if uint32(len(party.Members)) > maxSize {
		return nil, groupJoinBattlegroundNone
	}
	leader := s.server.findSessionByGUID(party.Members[0].GUID)
	if leader == nil || leader.player == nil {
		return nil, groupJoinBattlegroundFailed
	}
	bracket, found := s.server.bgBracketForLevel(mapID, uint32(leader.player.Level))
	if !found {
		return nil, groupJoinBattlegroundFailed
	}
	teams, queueType := s.server.arenaTeams, bgQueueTypeID(battlegroundAA, arenaType)
	teamID := teams.teamIDOf(leader.playerGUID, uint32(arenaType))
	members := make([]*session, 0, len(party.Members))
	for _, entry := range party.Members {
		member := s.server.findSessionByGUID(entry.GUID)
		if member == nil || member.player == nil {
			return nil, groupJoinBattlegroundFailed
		}
		if !member.canJoinArenas || sessionTeam(member) != sessionTeam(leader) {
			return nil, groupJoinBattlegroundTimedOut
		}
		if own, found := s.server.bgBracketForLevel(mapID, uint32(member.player.Level)); !found || own != bracket {
			return nil, groupJoinBattlegroundRangeIndex
		}
		switch {
		case rated && teams.teamIDOf(member.playerGUID, uint32(arenaType)) != teamID, bgQueueSlotFor(member, queueType) >= 0:
			return nil, groupJoinBattlegroundFailed
		case memberFreeBGQueueIndex(member) < 0:
			return nil, groupJoinTooManyQueues
		case isLFGUsing(s, member.playerGUID):
			return nil, groupJoinBattlegroundLFGCantUse
		case member.hasAura(freezeAuraSpellID):
			return nil, groupJoinBattlegroundFailed
		}
		members = append(members, member)
	}
	if len(members) != int(arenaType) {
		return nil, arenaTeamPartySize
	}
	return members, int32(battlegroundAA)
}

// addArenaGroup is BattlegroundQueue::AddGroup (BattlegroundQueue.cpp:129-237) for an arena; info carries the team's ratings.
func (q *battlegroundQueue) addArenaGroup(ctx context.Context, leader *session, members []*session, info bgGroupQueueInfo, bracket bgBracket) *bgGroupQueueInfo {
	guids := make([]uint64, len(members))
	for i, member := range members {
		guids[i] = member.playerGUID
	}
	group := newBGGroupQueueInfo(info.bgTypeID, info.arenaType, info.arenaTeamID, info.isRated, info.arenaTeamRating, info.arenaMatchmakerRating, info.previousOpponentsTeamID, sessionTeam(leader), guids)
	q.announceArenaTeam(ctx, group, langArenaQueueJoined)
	for guid, player := range group.players {
		q.players[guid] = player
	}
	index := bgQueueGroupIndex(info.isRated, false, group.team)
	q.groups[bracket.id][index] = append(q.groups[bracket.id][index], group)
	return group
}

func (q *battlegroundQueue) announceArenaTeam(ctx context.Context, group *bgGroupQueueInfo, text uint32) {
	s := q.manager.server
	if !group.isRated || !s.Config.ArenaQueueAnnouncerEnable {
		return
	}
	if team := s.arenaTeams.team(group.arenaTeamID); team != nil {
		s.sendWorldString(ctx, text, team.name, uint32(group.arenaType), uint32(group.arenaType), group.arenaTeamRating)
	}
}

// leaveRatedQueue is the rated part of BattlegroundQueue::RemovePlayer (BattlegroundQueue.cpp:362-410): an invited member loses, and the rest of an uninvited team leaves too.
func (q *battlegroundQueue) leaveRatedQueue(ctx context.Context, group *bgGroupQueueInfo, guid uint64, decreaseInvited bool) {
	if !group.isRated {
		return
	}
	s := q.manager.server
	if len(group.players) == 0 {
		q.announceArenaTeam(ctx, group, langArenaQueueLeft)
	}
	if group.isInvitedToBGInstanceGUID != 0 {
		if decreaseInvited && s.arenaTeams.team(group.arenaTeamID) != nil {
			s.arenaTeams.memberPlayed(group.arenaTeamID, guid, q.manager.connectedPlayer(guid), group.opponentsMatchmakerRating, 0, false)
			s.arenaTeams.save(ctx, group.arenaTeamID)
		}
		return
	}
	if len(group.players) == 0 {
		return
	}
	next := queueGroupGUIDs(group)[0]
	if sess := q.manager.connectedPlayer(next); sess != nil {
		if slot := bgQueueSlotFor(sess, q.queueType); slot >= 0 {
			sess.bgQueues[slot] = bgQueueEntry{}
			sess.writeBattlefieldStatus(buildBattlefieldStatusNone(uint32(slot)))
		}
	}
	q.removePlayer(ctx, next, decreaseInvited)
}

// updateArenas is the arena half of BattlegroundQueue::BattlegroundQueueUpdate (BattlegroundQueue.cpp:831-1000).
func (q *battlegroundQueue) updateArenas(ctx context.Context, bracket bgBracket, arenaType uint8, rated bool, rating uint32) {
	s, groups := q.manager.server, &q.groups[bracket.id]
	if !rated {
		minPlayers, maxPlayers := uint32(arenaType), uint32(arenaType)
		if s.arenaTestingEnabled() {
			minPlayers = 1
		}
		ali, horde, ok := checkNormalMatch(groups[bgQueueNormalAlliance], groups[bgQueueNormalHorde], minPlayers, maxPlayers, uint8(s.Config.BattlegroundInvitationType), false, false)
		if !ok {
			ok, groups[bgQueueNormalAlliance], groups[bgQueueNormalHorde] = checkSkirmishForSameFaction(ali, horde, groups[bgQueueNormalAlliance], groups[bgQueueNormalHorde], minPlayers)
		}
		if ok {
			q.startMatch(ctx, battlegroundAA, bracket, arenaType, ali, horde)
		}
		return
	}
	first, second, _, alliance, horde, ok := selectRatedArenaMatch(groups[bgQueuePremadeAlliance], groups[bgQueuePremadeHorde], rating, gameTimeMS(), s.Config.ArenaMaxRatingDifference, s.Config.ArenaRatingDiscardTimer, s.Config.ArenaPreviousOpponentsDiscardTimer)
	if !ok {
		return
	}
	bg := q.manager.createBattleground(ctx, battlegroundAA, bracket, arenaType, true)
	if bg == nil {
		return
	}
	groups[bgQueuePremadeAlliance], groups[bgQueuePremadeHorde] = alliance, horde
	for side, group := range [2]*bgGroupQueueInfo{first, second} {
		group.team, bg.arenaMMR[side], bg.arenaTeamIDs[side] = bgTeams[side], group.arenaMatchmakerRating, group.arenaTeamID
		q.inviteGroup(group, bg)
	}
	bg.startBattleground()
}

// updateRated is the forced update of the rated arena queues (BattlegroundMgr.cpp:138-160).
func (m *battlegroundManager) updateRated(ctx context.Context, diff uint32) {
	config := m.server.Config
	if config.ArenaMaxRatingDifference == 0 || config.ArenaRatedUpdateTimer == 0 {
		return
	}
	if m.nextRatedUpdate >= diff {
		m.nextRatedUpdate -= diff
		return
	}
	for i, arenaType := range [3]uint8{2, 3, 5} {
		for bracket := range uint32(bgMaxBrackets) {
			m.queues[bgQueue2v2+uint32(i)].update(ctx, battlegroundAA, bracket, arenaType, 0, true)
		}
	}
	m.nextRatedUpdate = config.ArenaRatedUpdateTimer
}
