package world

import (
	"context"
	"sort"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	bgMaxBrackets         = 16
	bgInviteRemindTimeMS  = uint32(20000)
	bgInviteAcceptTimeMS  = uint32(60000)
	langBGQueueAnnounceMe = uint32(711)
	langBGQueueAnnounce   = uint32(712)
)

// BattlegroundQueueTypeId (SharedDefines.h:3530-3543).
const (
	bgQueueNone uint32 = iota
	bgQueueAV
	bgQueueWS
	bgQueueAB
	bgQueueEY
	bgQueueSA
	bgQueueIC
	bgQueueRB
	bgQueue2v2
	bgQueue3v3
	bgQueue5v5
	bgQueueTypeCount
)

// bgWaitSampleCount is COUNT_OF_PLAYERS_TO_AVERAGE_WAIT_TIME (BattlegroundQueue.h:31).
const bgWaitSampleCount = 10

// bgQueueTypeID is BattlegroundMgr::BGQueueTypeId (BattlegroundMgr.cpp:737).
func bgQueueTypeID(bgTypeID uint32, arenaType uint8) uint32 {
	switch bgTypeID {
	case 1:
		return bgQueueAV
	case 2:
		return bgQueueWS
	case 3:
		return bgQueueAB
	case 7:
		return bgQueueEY
	case 9:
		return bgQueueSA
	case 30:
		return bgQueueIC
	case battlegroundRB:
		return bgQueueRB
	case battlegroundAA, 4, 5, 8, 10, 11:
		switch arenaType {
		case 2:
			return bgQueue2v2
		case 3:
			return bgQueue3v3
		case 5:
			return bgQueue5v5
		}
	}
	return bgQueueNone
}

// bgQueueSlotFor is Player::GetBattlegroundQueueIndex, or -1.
func bgQueueSlotFor(sess *session, queueType uint32) int {
	for i := range sess.bgQueues {
		if entry := &sess.bgQueues[i]; entry.Active && bgQueueTypeID(entry.BgTypeID, entry.ArenaType) == queueType {
			return i
		}
	}
	return -1
}

// bgBracket is a PvPDifficulty.dbc row for a battleground map.
type bgBracket struct{ id, minLevel, maxLevel, difficulty uint32 }

type bgQueueEvent struct {
	at, instanceID, bgTypeID, removeTime uint32
	guid                                 uint64
	arenaType                            uint8
	remove                               bool
}

// battlegroundQueue is BattlegroundQueue (BattlegroundQueue.h:78). It belongs to the battleground worker.
type battlegroundQueue struct {
	manager   *battlegroundManager
	queueType uint32
	players   map[uint64]*bgQueuePlayerInfo
	groups    [bgMaxBrackets][bgQueueGroupTypesCount][]*bgGroupQueueInfo
	waitTimes [2][bgMaxBrackets][bgWaitSampleCount]uint32
	waitSums  [2][bgMaxBrackets]uint32
	waitNext  [2][bgMaxBrackets]int
	events    []bgQueueEvent
	clock     uint32
}

func newBattlegroundQueue(manager *battlegroundManager, queueType uint32) *battlegroundQueue {
	return &battlegroundQueue{manager: manager, queueType: queueType, players: map[uint64]*bgQueuePlayerInfo{}}
}

// connectedPlayer is ObjectAccessor::FindConnectedPlayer.
func (m *battlegroundManager) connectedPlayer(guid uint64) *session {
	if sess := m.server.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return sess
	}
	return nil
}

func queueGroupGUIDs(group *bgGroupQueueInfo) []uint64 {
	guids := make([]uint64, 0, len(group.players))
	for guid := range group.players {
		guids = append(guids, guid)
	}
	sort.Slice(guids, func(i, j int) bool { return guids[i] < guids[j] })
	return guids
}

// addGroup is BattlegroundQueue::AddGroup (BattlegroundQueue.cpp:129-237) for a battleground.
func (q *battlegroundQueue) addGroup(ctx context.Context, leader *session, members []*session, bgTypeID uint32, bracket bgBracket, premade bool) *bgGroupQueueInfo {
	if members == nil {
		members = []*session{leader}
	}
	guids := make([]uint64, len(members))
	for i, member := range members {
		guids[i] = member.playerGUID
	}
	group := newBGGroupQueueInfo(bgTypeID, 0, 0, false, 0, 0, 0, sessionTeam(leader), guids)
	for guid, info := range group.players {
		q.players[guid] = info
	}
	index := bgQueueGroupIndex(false, premade, group.team)
	q.groups[bracket.id][index] = append(q.groups[bracket.id][index], group)
	s := q.manager.server
	template := s.bgTemplateForType(ctx, bgTypeID)
	if premade || template == nil || !s.Config.BattlegroundQueueAnnouncerEnable {
		return group
	}
	counts, needed := [2]uint32{}, [2]uint32{}
	for i := range counts {
		for _, queued := range q.groups[bracket.id][bgQueueNormalAlliance+uint8(i)] {
			if queued.isInvitedToBGInstanceGUID == 0 {
				counts[i] += uint32(len(queued.players))
			}
		}
		if template.minPlayersPerTeam > counts[i] {
			needed[i] = template.minPlayersPerTeam - counts[i]
		}
	}
	args := []any{template.name, bracket.minLevel, bracket.maxLevel, counts[0], needed[0], counts[1], needed[1]}
	if s.Config.BattlegroundQueueAnnouncerPlayerOnly {
		leader.sendSysString(ctx, langBGQueueAnnounceMe, args...)
	} else {
		s.sendWorldString(ctx, langBGQueueAnnounce, args...)
	}
	return group
}

// waitTeam picks the average-wait table of a group (BattlegroundQueue.cpp:239-252).
func (g *bgGroupQueueInfo) waitTeam() int {
	if g.arenaType == 0 && g.team == teamHorde || g.arenaType != 0 && g.isRated {
		return 1
	}
	return 0
}

// recordWait is BattlegroundQueue::PlayerInvitedToBGUpdateAverageWaitTime (BattlegroundQueue.cpp:239).
func (q *battlegroundQueue) recordWait(group *bgGroupQueueInfo, bracket uint32) {
	waited, team := gameTimeMS()-group.joinTime, group.waitTeam()
	next := &q.waitNext[team][bracket]
	q.waitSums[team][bracket] += waited - q.waitTimes[team][bracket][*next]
	q.waitTimes[team][bracket][*next] = waited
	*next = (*next + 1) % bgWaitSampleCount
}

// averageWait is BattlegroundQueue::GetAverageQueueWaitTime (BattlegroundQueue.cpp:266).
func (q *battlegroundQueue) averageWait(group *bgGroupQueueInfo, bracket uint32) uint32 {
	team := group.waitTeam()
	if q.waitTimes[team][bracket][bgWaitSampleCount-1] == 0 {
		return 0
	}
	return q.waitSums[team][bracket] / bgWaitSampleCount
}

// removePlayer is BattlegroundQueue::RemovePlayer (BattlegroundQueue.cpp:290-410).
func (q *battlegroundQueue) removePlayer(ctx context.Context, guid uint64, decreaseInvited bool) {
	info := q.players[guid]
	if info == nil {
		return
	}
	group := info.groupInfo
	first := bgQueuePremadeAlliance
	if group.team == teamHorde {
		first = bgQueuePremadeHorde
	}
	for bracket := bgMaxBrackets - 1; bracket >= 0; bracket-- {
		for index := first; index < bgQueueGroupTypesCount; index += 2 {
			for i, queued := range q.groups[bracket][index] {
				if queued != group {
					continue
				}
				group.removeQueuedPlayer(guid)
				if decreaseInvited && group.isInvitedToBGInstanceGUID != 0 {
					if bg := q.manager.battleground(group.isInvitedToBGInstanceGUID); bg != nil {
						if team := bgTeamIndex(group.team); bg.invited[team] > 0 {
							bg.invited[team]--
						}
					}
				}
				delete(q.players, guid)
				if len(group.players) == 0 {
					q.groups[bracket][index] = append(q.groups[bracket][index][:i:i], q.groups[bracket][index][i+1:]...)
				}
				q.leaveRatedQueue(ctx, group, guid, decreaseInvited)
				return
			}
		}
	}
}

func (q *battlegroundQueue) isPlayerInvited(guid uint64, instanceID, removeTime uint32) bool {
	info := q.players[guid]
	return info != nil && info.groupInfo.isInvitedToBGInstanceGUID == instanceID && info.groupInfo.removeInviteTime == removeTime
}

// inviteGroup is BattlegroundQueue::InviteGroupToBG (BattlegroundQueue.cpp:430-489).
func (q *battlegroundQueue) inviteGroup(group *bgGroupQueueInfo, bg *battleground) {
	if group.isInvitedToBGInstanceGUID != 0 {
		return
	}
	group.isInvitedToBGInstanceGUID = bg.instanceID
	group.removeInviteTime = gameTimeMS() + bgInviteAcceptTimeMS
	if bg.arena && bg.rated {
		bg.arenaTeamIDs[bgTeamIndex(group.team)] = group.arenaTeamID
	}
	for _, guid := range queueGroupGUIDs(group) {
		sess := q.manager.connectedPlayer(guid)
		if sess == nil {
			continue
		}
		q.recordWait(group, bg.bracketID)
		bg.invited[bgTeamIndex(group.team)]++
		event := bgQueueEvent{guid: guid, instanceID: bg.instanceID, bgTypeID: bg.typeID, arenaType: group.arenaType, removeTime: group.removeInviteTime, at: q.clock + bgInviteRemindTimeMS}
		q.events = append(q.events, event)
		event.at, event.remove = q.clock+bgInviteAcceptTimeMS, true
		q.events = append(q.events, event)
		slot := bgQueueSlotFor(sess, q.queueType)
		if slot < 0 {
			continue
		}
		bg.markInvited(sess, slot)
		_ = sess.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_STATUS), bg.statusPacket(uint32(slot), BGStatusWaitJoin, bgInviteAcceptTimeMS, 0, group.arenaType, 0), true)
	}
}

// updateEvents runs the BGQueueInviteEvent and BGQueueRemoveEvent entries that are due (BattlegroundQueue.cpp:1018-1109).
func (q *battlegroundQueue) updateEvents(ctx context.Context, diff uint32) {
	q.clock += diff
	var due []bgQueueEvent
	kept := q.events[:0]
	for _, event := range q.events {
		if event.at <= q.clock {
			due = append(due, event)
		} else {
			kept = append(kept, event)
		}
	}
	q.events = kept
	for _, event := range due {
		sess := q.manager.connectedPlayer(event.guid)
		if sess == nil {
			continue
		}
		bg, slot := q.manager.battleground(event.instanceID), bgQueueSlotFor(sess, q.queueType)
		if slot < 0 || !q.isPlayerInvited(event.guid, event.instanceID, event.removeTime) {
			continue
		}
		if !event.remove {
			if bg != nil {
				_ = sess.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_STATUS), bg.statusPacket(uint32(slot), BGStatusWaitJoin, bgInviteAcceptTimeMS-bgInviteRemindTimeMS, 0, event.arenaType, 0), true)
			}
			continue
		}
		if bg != nil && bg.isBattleground() && (bg.status == BGStatusInProgress || bg.status == BGStatusWaitJoin) {
			q.manager.server.trackBGDeserterByGUID(ctx, event.guid, bgDesertionTypeNoEnter)
		}
		sess.bgQueues[slot] = bgQueueEntry{}
		q.removePlayer(ctx, event.guid, true)
		if bg != nil && bg.isBattleground() && bg.status != BGStatusWaitLeave {
			q.manager.scheduleQueueUpdate(0, 0, q.queueType, event.bgTypeID, bg.bracketID)
		}
		_ = sess.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_STATUS), buildBattlefieldStatusNone(uint32(slot)), true)
	}
}

// checkPremade is BattlegroundQueue::CheckPremadeMatch (BattlegroundQueue.cpp:590-660); a premade that waited too long moves to the normal queue.
func (q *battlegroundQueue) checkPremade(bracket, minPlayers, maxPlayers uint32) (ali, horde *bgSelectionPool, ok bool) {
	groups := &q.groups[bracket]
	if ali, horde, ok = checkPremadeMatch(groups[0], groups[1], groups[2], groups[3], maxPlayers); ok {
		return ali, horde, true
	}
	for i := 0; i < 2; i++ {
		if len(groups[i]) != 0 && premadeShouldDemote(groups[i][0], gameTimeMS(), uint32(q.manager.server.Config.BattlegroundPremadeGroupWait), minPlayers) {
			front := groups[i][0]
			groups[i+2] = append([]*bgGroupQueueInfo{front}, groups[i+2]...)
			groups[i] = append([]*bgGroupQueueInfo(nil), groups[i][1:]...)
		}
	}
	return ali, horde, false
}

// update is BattlegroundQueue::BattlegroundQueueUpdate (BattlegroundQueue.cpp:781-1000).
func (q *battlegroundQueue) update(ctx context.Context, bgTypeID, bracketID uint32, arenaType uint8, rating uint32, rated bool) {
	groups := &q.groups[bracketID]
	if len(groups[0])+len(groups[1])+len(groups[2])+len(groups[3]) == 0 {
		return
	}
	m, s := q.manager, q.manager.server
	invitation := uint8(s.Config.BattlegroundInvitationType)
	for _, bg := range append([]*battleground(nil), m.freeSlots[bgTypeID]...) {
		if bg.rated || bg.typeID != bgTypeID || bg.bracketID != bracketID || bg.status <= BGStatusWaitQueue || bg.status >= BGStatusWaitLeave {
			continue
		}
		ali, horde := fillPlayersToBG(int32(bg.freeSlotsForTeam(teamAlliance)), int32(bg.freeSlotsForTeam(teamHorde)), groups[bgQueueNormalAlliance], groups[bgQueueNormalHorde], invitation)
		q.invitePools(ali, horde, bg)
		if !bg.hasFreeSlots() {
			bg.removeFromFreeSlotQueue()
		}
	}
	template := s.bgTemplateForType(ctx, bgTypeID)
	if template == nil {
		return
	}
	bracket, found := s.bgBracketByID(template.mapID, bracketID)
	if !found {
		return
	}
	if arenaType != 0 {
		q.updateArenas(ctx, bracket, arenaType, rated, rating)
		return
	}
	minPlayers, testing := template.minPlayersPerTeam, s.bgTestingEnabled()
	if testing {
		minPlayers = 1
	}
	if ali, horde, ok := q.checkPremade(bracketID, minPlayers, template.maxPlayersPerTeam); ok && !q.startMatch(ctx, bgTypeID, bracket, 0, ali, horde) {
		return
	}
	if ali, horde, ok := checkNormalMatch(groups[bgQueueNormalAlliance], groups[bgQueueNormalHorde], minPlayers, template.maxPlayersPerTeam, invitation, testing, true); ok {
		q.startMatch(ctx, bgTypeID, bracket, 0, ali, horde)
	}
}

func (q *battlegroundQueue) invitePools(ali, horde *bgSelectionPool, bg *battleground) {
	for _, pool := range [2]*bgSelectionPool{ali, horde} {
		for _, group := range pool.selectedGroups {
			q.inviteGroup(group, bg)
		}
	}
}

func (q *battlegroundQueue) startMatch(ctx context.Context, bgTypeID uint32, bracket bgBracket, arenaType uint8, ali, horde *bgSelectionPool) bool {
	bg := q.manager.createBattleground(ctx, bgTypeID, bracket, arenaType, false)
	if bg == nil {
		if q.manager.server.Logger != nil {
			q.manager.server.Logger.Error("cannot create battleground", "type", bgTypeID)
		}
		return false
	}
	q.invitePools(ali, horde, bg)
	bg.startBattleground()
	return true
}
