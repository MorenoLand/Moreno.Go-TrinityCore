package world

import (
	"context"
	"math"
	"math/rand"
	"slices"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	bgObjectiveUpdateMS = uint32(1000)
	langBGDisabled      = uint32(747)
)

// newBattlegroundZone builds the zone of a battleground type that runs as real matches, or nil.
func newBattlegroundZone(bgTypeID uint32, bg *battleground) battlegroundZone {
	switch bgTypeID {
	case 1:
		return newAlteracValley(bg)
	case 2:
		return newWarsongGulch(bg)
	case 3:
		return newArathiBasin(bg)
	case 7:
		return newEyeOfTheStorm(bg)
	case 9:
		return newStrandOfTheAncients(bg)
	case 30:
		return newIsleOfConquest(bg)
	case 4:
		return newDoorArena(bg, naObjects, arenaStateShowNagrand, false)
	case 5:
		return newDoorArena(bg, beObjects, arenaStateShowBladesEdge, true)
	case 8:
		return newDoorArena(bg, rlObjects, arenaStateShowLordaeron, false)
	case 10:
		return newDalaranSewers(bg)
	case 11:
		return newRingOfValor(bg)
	}
	return nil
}

func bgHasZone(bgTypeID uint32) bool {
	switch bgTypeID {
	case 1, 2, 3, 4, 5, 7, 8, 9, 10, 11, 30:
		return true
	}
	return false
}

// battlegroundManager is BattlegroundMgr (BattlegroundMgr.h:88). One worker goroutine runs every job in order, so callers may hold any lock when they post.
type battlegroundManager struct {
	server          *Server
	jobMu           sync.Mutex
	jobs            []func(ctx context.Context)
	running         bool
	mu              sync.RWMutex
	live            map[uint32]*battleground
	freeSlots       map[uint32][]*battleground
	queues          [bgQueueTypeCount]*battlegroundQueue
	scheduled       []bgScheduledUpdate
	updateTimer     uint32
	nextRatedUpdate uint32
}

type bgScheduledUpdate struct {
	rating                         uint32
	arenaType                      uint8
	queueType, bgTypeID, bracketID uint32
}

func newBattlegroundManager(server *Server) *battlegroundManager {
	m := &battlegroundManager{server: server, live: map[uint32]*battleground{}, freeSlots: map[uint32][]*battleground{}}
	for i := range m.queues {
		m.queues[i] = newBattlegroundQueue(m, uint32(i))
	}
	return m
}

// post queues f for the battleground worker and never runs it on the caller's goroutine.
func (m *battlegroundManager) post(f func(ctx context.Context)) {
	m.jobMu.Lock()
	m.jobs = append(m.jobs, f)
	start := !m.running
	m.running = true
	m.jobMu.Unlock()
	if start {
		go m.work()
	}
}

func (m *battlegroundManager) work() {
	ctx := context.Background()
	for {
		m.jobMu.Lock()
		jobs := m.jobs
		m.jobs = nil
		if len(jobs) == 0 {
			m.running = false
			m.jobMu.Unlock()
			return
		}
		m.jobMu.Unlock()
		for _, job := range jobs {
			job(ctx)
		}
		for _, bg := range m.all() {
			bg.publish()
		}
	}
}

// wait runs f on the worker and returns when it is done. Only logout may use it: a worker job can need a lock or script the caller holds.
func (m *battlegroundManager) wait(f func(ctx context.Context)) {
	done := make(chan struct{})
	m.post(func(ctx context.Context) {
		defer close(done)
		f(ctx)
	})
	<-done
}

// battleground is BattlegroundMgr::GetBattleground (BattlegroundMgr.cpp:300).
func (m *battlegroundManager) battleground(instanceID uint32) *battleground {
	if m == nil || instanceID == 0 {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.live[instanceID]
}

func (m *battlegroundManager) all() []*battleground {
	m.mu.RLock()
	bgs := make([]*battleground, 0, len(m.live))
	for _, bg := range m.live {
		bgs = append(bgs, bg)
	}
	m.mu.RUnlock()
	slices.SortFunc(bgs, func(a, b *battleground) int { return int(int64(a.instanceID) - int64(b.instanceID)) })
	return bgs
}

// liveBattleground is Player::GetBattleground for a player in a real match.
func (s *session) liveBattleground() *battleground {
	if s == nil || s.server == nil {
		return nil
	}
	return s.server.bgManager.battleground(s.bgData.InstanceID)
}

// inBattleground posts f with the player's battleground and reports whether the player is in a real match.
func (s *session) inBattleground(f func(ctx context.Context, bg *battleground)) bool {
	bg := s.liveBattleground()
	if bg == nil {
		return false
	}
	s.server.bgManager.post(func(ctx context.Context) {
		if s.liveBattleground() == bg {
			f(ctx, bg)
		}
	})
	return true
}

// update is BattlegroundMgr::Update (BattlegroundMgr.cpp:86-170).
func (m *battlegroundManager) update(ctx context.Context, diff uint32) {
	if m.updateTimer += diff; m.updateTimer > bgObjectiveUpdateMS {
		for _, bg := range m.all() {
			if bg.update(ctx, m.updateTimer); bg.deleteThis {
				m.server.releaseBGClientInstanceID(bg.typeID, uint8(bg.bracketID), bg.instanceID)
				bg.destroy(ctx)
			}
		}
		m.updateTimer = 0
	}
	for _, queue := range m.queues {
		queue.updateEvents(ctx, diff)
	}
	scheduled := m.scheduled
	m.scheduled = nil
	for _, update := range scheduled {
		m.queues[update.queueType].update(ctx, update.bgTypeID, update.bracketID, update.arenaType, update.rating, update.rating > 0)
	}
	m.updateRated(ctx, diff)
}

// scheduleQueueUpdate is BattlegroundMgr::ScheduleQueueUpdate (BattlegroundMgr.cpp:820).
func (m *battlegroundManager) scheduleQueueUpdate(rating uint32, arenaType uint8, queueType, bgTypeID, bracketID uint32) {
	if update := (bgScheduledUpdate{rating, arenaType, queueType, bgTypeID, bracketID}); !slices.Contains(m.scheduled, update) {
		m.scheduled = append(m.scheduled, update)
	}
}

func (m *battlegroundManager) addToFreeSlotQueue(bg *battleground) {
	m.freeSlots[bg.typeID] = append([]*battleground{bg}, m.freeSlots[bg.typeID]...)
}

func (m *battlegroundManager) removeFromFreeSlotQueue(bg *battleground) {
	m.freeSlots[bg.typeID] = slices.DeleteFunc(slices.Clone(m.freeSlots[bg.typeID]), func(other *battleground) bool { return other == bg })
}

func (m *battlegroundManager) addBattleground(bg *battleground) {
	bg.publish()
	m.mu.Lock()
	m.live[bg.instanceID] = bg
	m.mu.Unlock()
	m.server.triggerArenaBGEvent(bg.mapID, bg.scriptTypeID(), bg.instanceID, scripting.BGEventOnCreate)
}

func (m *battlegroundManager) removeBattleground(bg *battleground) {
	m.mu.Lock()
	delete(m.live, bg.instanceID)
	m.mu.Unlock()
}

// createBattleground is BattlegroundMgr::CreateNewBattleground (BattlegroundMgr.cpp:350-458).
func (m *battlegroundManager) createBattleground(ctx context.Context, bgTypeID uint32, bracket bgBracket, arenaType uint8, rated bool) *battleground {
	s := m.server
	resolved := s.getRandomBG(ctx, bgTypeID, rand.Float64())
	template := s.bgTemplateForType(ctx, resolved)
	if template == nil || !bgHasZone(resolved) {
		return nil
	}
	bg := &battleground{server: s, name: template.name, typeID: resolved, randomTypeID: resolved, mapID: template.mapID, instanceID: s.mintBGInstanceID(), bracketID: bracket.id, minLevel: uint8(bracket.minLevel), maxLevel: uint8(bracket.maxLevel), minPlayersPerTeam: template.minPlayersPerTeam, maxPlayersPerTeam: template.maxPlayersPerTeam, startPositions: template.start, startMaxDistSq: template.maxStartDistSq, winner: 2, holiday: s.isBGWeekend(ctx, resolved), players: map[uint64]*battlegroundPlayer{}, reviveQueue: map[uint64][]uint64{}, creatureSpawns: map[int]*bgCreatureSpawn{}}
	bg.startDelays = [4]int32{120000, 60000, 30000, 0}
	bg.startTexts = [4]uint32{bgTextStartTwoMinutes, bgTextStartOneMinute, bgTextStartHalfMinute, bgTextBattleHasBegun}
	bg.zone = newBattlegroundZone(resolved, bg)
	if !bg.arena {
		bg.clientInstanceID = s.claimBGClientInstanceID(bgTypeID, uint8(bracket.id), bg.instanceID)
	}
	s.bankBGBracket(0, bg.instanceID, bracket.id, bracket.minLevel, bracket.maxLevel, bracket.difficulty, true)
	bg.zone.resetZone()
	bg.status, bg.typeID, bg.random = BGStatusWaitJoin, bgTypeID, resolved != bgTypeID && !bg.arena
	if bg.arenaType, bg.rated = arenaType, rated; bg.arena {
		bg.maxPlayersPerTeam = uint32(arenaType)
	}
	return bg
}

type bgStatusSource struct {
	typeID, mapID, clientInstanceID uint32
	minLevel, maxLevel              uint8
	arena, rated                    bool
}

func buildBattlefieldStatusNone(slot uint32) []byte {
	buf := protocol.NewBuffer(12)
	buf.WriteU32(slot)
	buf.WriteU64(0)
	return buf.Bytes()
}

// buildBattlefieldStatus is BattlegroundMgr::BuildBattlegroundStatusPacket (BattlegroundMgr.cpp:183-237).
func buildBattlefieldStatus(source bgStatusSource, slot, status, time1, time2 uint32, arenaType uint8, team uint32) []byte {
	buf := protocol.NewBuffer(48)
	buf.WriteU32(slot)
	buf.WriteU8(arenaType)
	if source.arena {
		buf.WriteU8(0x0E)
	} else {
		buf.WriteU8(0)
	}
	buf.WriteU32(source.typeID)
	buf.WriteU16(0x1F90)
	buf.WriteU8(source.minLevel)
	buf.WriteU8(source.maxLevel)
	buf.WriteU32(source.clientInstanceID)
	if source.rated {
		buf.WriteU8(1)
	} else {
		buf.WriteU8(0)
	}
	buf.WriteU32(status)
	switch status {
	case BGStatusWaitQueue:
		buf.WriteU32(time1)
		buf.WriteU32(time2)
	case BGStatusWaitJoin:
		buf.WriteU32(source.mapID)
		buf.WriteU64(0)
		buf.WriteU32(time1)
	case BGStatusInProgress:
		buf.WriteU32(source.mapID)
		buf.WriteU64(0)
		buf.WriteU32(time1)
		buf.WriteU32(time2)
		if team == teamAlliance {
			buf.WriteU8(1)
		} else {
			buf.WriteU8(0)
		}
	}
	return buf.Bytes()
}

func (bg *battleground) statusSource() bgStatusSource {
	return bgStatusSource{typeID: bg.typeID, mapID: bg.mapID, clientInstanceID: bg.clientInstanceID, minLevel: bg.minLevel, maxLevel: bg.maxLevel, arena: bg.arena, rated: bg.rated}
}

func (bg *battleground) statusPacket(slot, status, time1, time2 uint32, arenaType uint8, team uint32) []byte {
	return buildBattlefieldStatus(bg.statusSource(), slot, status, time1, time2, arenaType, team)
}

func (t *bgTemplate) statusSource() bgStatusSource {
	return bgStatusSource{typeID: t.id, mapID: t.mapID, minLevel: t.minLevel, maxLevel: t.maxLevel, arena: t.id == battlegroundAA || IsArenaMap(t.mapID), rated: t.rated}
}

func (bg *battleground) markInvited(sess *session, slot int) {
	entry := &sess.bgQueues[slot]
	entry.InstanceID, entry.ClientInstanceID, entry.MapID, entry.ResolvedBgTypeID = bg.instanceID, bg.clientInstanceID, bg.mapID, bg.randomTypeID
	entry.Status, entry.InviteTime = BGStatusWaitJoin, time.Now()
}

func (s *session) setBattlegroundID(instanceID, bgTypeID uint32) {
	s.bgData.InstanceID, s.bgData.TypeID = instanceID, bgTypeID
}

// setBGTeam is Player::SetBGTeam (Player.cpp:22458).
func (s *session) setBGTeam(team uint32) {
	s.bgData.Team, s.player.ArenaFaction = 0, 0
	switch team {
	case teamAlliance:
		s.player.ArenaFaction = 1
	case teamHorde:
		s.bgData.Team = 1
	}
	s.sendPlayerUpdate()
}

func (s *session) writeBattlefieldStatus(payload []byte) {
	_ = s.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_STATUS), payload, true)
}

// throughClientInstance is BattlegroundMgr::GetBattlegroundThroughClientInstance (BattlegroundMgr.cpp:275).
func (m *battlegroundManager) throughClientInstance(bgTypeID, clientInstanceID uint32) *battleground {
	if clientInstanceID == 0 {
		return nil
	}
	for _, bg := range m.all() {
		if bg.typeID == bgTypeID && bg.clientInstanceID == clientInstanceID {
			return bg
		}
	}
	return nil
}

// join is WorldSession::HandleBattlemasterJoinOpcode (BattleGroundHandler.cpp:74-260) after the type and disable checks.
func (m *battlegroundManager) join(ctx context.Context, sess *session, bgTypeID, clientInstanceID uint32, asGroup bool) {
	s := m.server
	template := s.bgTemplateForType(ctx, bgTypeID)
	if sess.player == nil || sess.bgData.InstanceID != 0 || template == nil {
		return
	}
	source := template.statusSource()
	if bg := m.throughClientInstance(bgTypeID, clientInstanceID); bg != nil {
		source = bg.statusSource()
	}
	bracket, found := s.bgBracketForLevel(source.mapID, uint32(sess.player.Level))
	if !found {
		return
	}
	queueType := bgQueueTypeID(bgTypeID, 0)
	queue := m.queues[queueType]
	if !asGroup {
		switch {
		case isLFGUsing(sess, sess.playerGUID):
			sess.sendJoinedBGResult(groupJoinBattlegroundLFGCantUse)
			return
		case bgTypeID == battlegroundRB && !sess.canJoinRandomBG || bgTypeID != battlegroundRB && !sess.canJoinNormalBG:
			sess.sendJoinedBGResult(groupJoinBattlegroundTimedOut)
			return
		case sess.hasAura(deserterSpellBG):
			sess.sendJoinedBGResult(groupJoinBattlegroundDeserters)
			return
		case sess.inRandomBGQueue():
			sess.sendJoinedBGResult(groupJoinInRandomBG)
			return
		case bgTypeID == battlegroundRB && sess.inNonArenaBGQueue():
			sess.sendJoinedBGResult(groupJoinInNonRandomBG)
			return
		case bgQueueSlotFor(sess, queueType) >= 0:
			return
		case memberFreeBGQueueIndex(sess) < 0:
			sess.sendJoinedBGResult(groupJoinTooManyQueues)
			return
		case sess.hasAura(freezeAuraSpellID):
			return
		}
		group := queue.addGroup(ctx, sess, nil, bgTypeID, bracket, false)
		sess.enterBGQueue(source, group, bgTypeID, queue.averageWait(group, bracket.id))
	} else {
		party := s.findGroupByID(sess.groupID)
		if party == nil || party.LeaderGUID != sess.playerGUID {
			return
		}
		members, result := sess.battlegroundGroupJoinResult(party, bgTypeID, source.mapID)
		if result <= 0 {
			sess.sendGroupJoinBGResult(party.Members, result)
		} else {
			group := queue.addGroup(ctx, sess, members, bgTypeID, bracket, uint32(len(party.Members)) >= template.minPlayersPerTeam)
			average := queue.averageWait(group, bracket.id)
			for _, member := range members {
				member.enterBGQueue(source, group, bgTypeID, average)
				member.sendJoinedBGResult(result)
			}
		}
	}
	m.scheduleQueueUpdate(0, 0, queueType, bgTypeID, bracket.id)
}

// enterBGQueue is Player::AddBattlegroundQueueId with the status packet of a new queue entry.
func (s *session) enterBGQueue(source bgStatusSource, group *bgGroupQueueInfo, bgTypeID, average uint32) {
	slot := memberFreeBGQueueIndex(s)
	if slot < 0 {
		return
	}
	s.bgQueues[slot] = bgQueueEntry{Active: true, BgTypeID: bgTypeID, JoinTime: time.Now(), Status: BGStatusWaitQueue, ArenaType: group.arenaType, IsArena: group.arenaType != 0, IsRated: group.isRated}
	s.writeBattlefieldStatus(buildBattlefieldStatus(source, uint32(slot), BGStatusWaitQueue, average, 0, group.arenaType, 0))
}

// port is WorldSession::HandleBattleFieldPortOpcode (BattleGroundHandler.cpp:352-545) after the list check.
func (m *battlegroundManager) port(ctx context.Context, sess *session, bgTypeID uint32, arenaType uint8, accept bool) {
	s := m.server
	queueType := bgQueueTypeID(bgTypeID, arenaType)
	queue, slot := m.queues[queueType], bgQueueSlotFor(sess, queueType)
	info := queue.players[sess.playerGUID]
	if sess.player == nil || slot < 0 || info == nil {
		return
	}
	group := *info.groupInfo
	if group.isInvitedToBGInstanceGUID == 0 && accept {
		return
	}
	bg, template := m.battleground(group.isInvitedToBGInstanceGUID), s.bgTemplateForType(ctx, bgTypeID)
	if bg == nil && (accept || template == nil) {
		return
	}
	mapID, maxLevel := uint32(0), uint8(0)
	if bg != nil {
		mapID, maxLevel = bg.mapID, bg.maxLevel
	} else {
		mapID, maxLevel = template.mapID, template.maxLevel
	}
	bracket, found := s.bgBracketForLevel(mapID, uint32(sess.player.Level))
	if !found {
		return
	}
	if accept && group.arenaType == 0 && sess.hasAura(deserterSpellBG) {
		sess.sendJoinedBGResult(groupJoinBattlegroundDeserters)
		accept = false
	}
	if accept && group.arenaType == 0 && uint8(sess.player.Level) > maxLevel {
		accept = false
	}
	if !accept {
		if bg != nil && bg.arena && bg.status > BGStatusWaitQueue {
			return
		}
		if group.isRated && group.isInvitedToBGInstanceGUID != 0 && s.arenaTeams.team(group.team) != nil {
			s.arenaTeams.memberPlayed(group.team, sess.playerGUID, sess, group.opponentsMatchmakerRating, 0, false)
			s.arenaTeams.save(ctx, group.team)
		}
		sess.bgQueues[slot] = bgQueueEntry{}
		queue.removePlayer(ctx, sess.playerGUID, true)
		if group.arenaType == 0 {
			m.scheduleQueueUpdate(0, 0, queueType, bgTypeID, bracket.id)
		}
		sess.writeBattlefieldStatus(buildBattlefieldStatusNone(uint32(slot)))
		if bg != nil && bg.isBattleground() && (bg.status == BGStatusInProgress || bg.status == BGStatusWaitJoin) {
			sess.trackBGDeserter(ctx, bgDesertionTypeLeaveQueue)
		}
		return
	}
	if sess.hasAura(freezeAuraSpellID) || sess.bgQueues[slot].InstanceID == 0 {
		return
	}
	if sess.bgData.InstanceID == 0 {
		sess.setBattlegroundEntryPoint()
	}
	if sess.isDeadOrGhost() {
		sess.resurrectPlayerNoSickness(ctx, 1.0)
		sess.spawnCorpseBones(ctx)
	}
	sess.finishTaxiArrival(sess.currentTaxiFlight())
	entry := &sess.bgQueues[slot]
	entry.Status, entry.StartTime, entry.ArenaFaction = BGStatusInProgress, time.Now(), uint8(1-bgTeamIndex(group.team))
	sess.writeBattlefieldStatus(bg.statusPacket(uint32(slot), BGStatusInProgress, 0, bg.startTime, bg.arenaType, group.team))
	queue.removePlayer(ctx, sess.playerGUID, false)
	if current := sess.liveBattleground(); current != nil {
		current.removePlayerAtLeave(ctx, sess.playerGUID, false, true)
	}
	sess.setBattlegroundID(bg.instanceID, bgTypeID)
	sess.setBGTeam(group.team)
	start := bg.startPositions[bgTeamIndex(group.team)]
	sess.teleportTo(bg.mapID, start[0], start[1], start[2], start[3])
}

// leaveBattleground is Player::LeaveBattleground (Player.cpp:22469-22501).
func (m *battlegroundManager) leaveBattleground(ctx context.Context, sess *session, teleportToEntryPoint bool) {
	bg := sess.liveBattleground()
	if bg == nil {
		return
	}
	bg.removePlayerAtLeave(ctx, sess.playerGUID, teleportToEntryPoint, true)
	if bg.arena || bg.status != BGStatusInProgress && bg.status != BGStatusWaitJoin {
		return
	}
	if !sessionIsGameMasterOn(sess) && m.server.Config.BattlegroundCastDeserter {
		if teleportToEntryPoint && sess.farTeleportPending {
			sess.pendingDeserterCast = true
			return
		}
		sess.castSpellDirect(ctx, deserterSpellBG, sess.playerGUID)
	}
	sess.trackBGDeserter(ctx, bgDesertionTypeLeaveBG)
}

// sendStatus is one slot of WorldSession::HandleBattlefieldStatusOpcode (BattleGroundHandler.cpp:566-632).
func (m *battlegroundManager) sendStatus(ctx context.Context, sess *session, slot int) {
	entry := sess.bgQueues[slot]
	if !entry.Active || sess.player == nil {
		return
	}
	queue := m.queues[bgQueueTypeID(entry.BgTypeID, entry.ArenaType)]
	if bg := sess.liveBattleground(); bg != nil && entry.BgTypeID == sess.bgData.TypeID {
		sess.writeBattlefieldStatus(bg.statusPacket(uint32(slot), BGStatusInProgress, uint32(bg.endTime), bg.startTime, bg.arenaType, sessionBGTeam(sess)))
		return
	}
	info := queue.players[sess.playerGUID]
	if info == nil {
		return
	}
	group := info.groupInfo
	if group.isInvitedToBGInstanceGUID != 0 {
		if bg := m.battleground(group.isInvitedToBGInstanceGUID); bg != nil {
			remaining := max(int32(group.removeInviteTime-gameTimeMS()), 0)
			sess.writeBattlefieldStatus(bg.statusPacket(uint32(slot), BGStatusWaitJoin, uint32(remaining), 0, group.arenaType, 0))
		}
		return
	}
	template := m.server.bgTemplateForType(ctx, entry.BgTypeID)
	if template == nil {
		return
	}
	if bracket, found := m.server.bgBracketForLevel(template.mapID, uint32(sess.player.Level)); found {
		sess.writeBattlefieldStatus(buildBattlefieldStatus(template.statusSource(), uint32(slot), BGStatusWaitQueue, queue.averageWait(group, bracket.id), gameTimeMS()-group.joinTime, group.arenaType, 0))
	}
}

// logout is the battleground part of WorldSession::LogoutPlayer (WorldSession.cpp:541-557).
func (m *battlegroundManager) logout(ctx context.Context, sess *session) {
	if bg := sess.liveBattleground(); bg != nil {
		bg.playerLoggedOut(ctx, sess)
	}
	for slot := range sess.bgQueues {
		if entry := sess.bgQueues[slot]; entry.Active {
			m.queues[bgQueueTypeID(entry.BgTypeID, entry.ArenaType)].removePlayer(ctx, sess.playerGUID, true)
			sess.bgQueues[slot] = bgQueueEntry{}
		}
	}
}

// logoutLiveBattleground waits for the match and queues to process the logout.
func (s *session) logoutLiveBattleground() {
	inside := s.liveBattleground() != nil
	if inside || slices.ContainsFunc(s.bgQueues[:], func(entry bgQueueEntry) bool { return entry.Active }) {
		s.server.bgManager.wait(func(ctx context.Context) { s.server.bgManager.logout(ctx, s) })
	}
	if inside {
		s.clearAFKReporters()
	}
}

// bgBracketForLevel is GetBattlegroundBracketByLevel (DBCStores.cpp:832).
func (s *Server) bgBracketForLevel(mapID, level uint32) (bgBracket, bool) {
	if s.Data == nil {
		return bgBracket{}, false
	}
	file, err := s.Data.File("PvPDifficulty")
	if err != nil {
		return bgBracket{}, false
	}
	id, minLevel, maxLevel, difficulty, found := pvpDifficultyBracketRow(file, mapID, level)
	return bgBracket{id, minLevel, maxLevel, difficulty}, found && id < bgMaxBrackets
}

// bgBracketByID is GetBattlegroundBracketById (DBCStores.cpp:856).
func (s *Server) bgBracketByID(mapID, bracketID uint32) (bgBracket, bool) {
	if s.Data == nil {
		return bgBracket{}, false
	}
	file, err := s.Data.File("PvPDifficulty")
	if err != nil {
		return bgBracket{}, false
	}
	for i := 0; i < file.Records(); i++ {
		record, err := file.Record(i)
		if err != nil {
			continue
		}
		rowMap, _ := record.Uint32(1)
		id, _ := record.Uint32(2)
		if rowMap != mapID || id != bracketID {
			continue
		}
		minLevel, _ := record.Uint32(3)
		maxLevel, _ := record.Uint32(4)
		difficulty, _ := record.Uint32(5)
		return bgBracket{id, minLevel, maxLevel, difficulty}, true
	}
	return bgBracket{}, false
}

// releaseBGClientInstanceID frees the client-visible number of a deleted battleground (BattlegroundMgr.cpp:103-106).
func (s *Server) releaseBGClientInstanceID(bgTypeID uint32, bracketID uint8, instanceID uint32) {
	s.bgClientIDsMu.Lock()
	defer s.bgClientIDsMu.Unlock()
	id, found := s.bgClientIDByInstance[instanceID]
	if !found {
		return
	}
	delete(s.bgClientIDByInstance, instanceID)
	key := bgClientIDKey{bgTypeID: bgTypeID, bracketID: bracketID}
	s.bgClientIDs[key] = slices.DeleteFunc(slices.Clone(s.bgClientIDs[key]), func(used uint32) bool { return used == id })
}

func (s *Server) bgTestingEnabled() bool {
	s.bgTestingMu.Lock()
	defer s.bgTestingMu.Unlock()
	return s.bgTesting
}

func (s *Server) arenaTestingEnabled() bool {
	s.bgTestingMu.Lock()
	defer s.bgTestingMu.Unlock()
	return s.arenaTesting
}

// clearAFKReporters is Player::ClearAfkReports (Player.h:1937).
func (s *session) clearAFKReporters() {
	s.writeMu.Lock()
	s.afkReporters = make(map[uint64]struct{})
	s.writeMu.Unlock()
}

// offlineResurrect is Player::OfflineResurrect (Player.cpp:4801).
func (s *Server) offlineResurrect(ctx context.Context, guid uint64) {
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	if _, err := s.CharactersStore.ExecStatement(ctx, "CHAR_DEL_CORPSE", uint32(guid)); err != nil && s.Logger != nil {
		s.Logger.Error("corpse delete failed", "guid", guid, "error", err)
	}
	if _, err := s.CharactersStore.ExecStatement(ctx, "CHAR_UPD_ADD_AT_LOGIN_FLAG", uint16(atLoginResurrect), uint32(guid)); err != nil && s.Logger != nil {
		s.Logger.Error("at-login flag update failed", "guid", guid, "error", err)
	}
}

func (s *Server) createBGScoreRow(key bgScoreKey, guid uint64) {
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	if s.bgScores == nil {
		s.bgScores = make(map[bgScoreKey]map[uint64]*bgPlayerScore)
	}
	if s.bgScores[key] == nil {
		s.bgScores[key] = make(map[uint64]*bgPlayerScore)
	}
	s.bgScores[key][guid] = &bgPlayerScore{}
}

// updateBGScoreRow changes an existing scoreboard row and reports whether there was one.
func (s *Server) updateBGScoreRow(key bgScoreKey, guid uint64, change func(row *bgPlayerScore)) bool {
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	row := s.bgScores[key][guid]
	if row == nil {
		return false
	}
	change(row)
	return true
}

func (s *Server) hasBGScoreRow(key bgScoreKey, guid uint64) bool {
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	return s.bgScores[key][guid] != nil
}

func (s *Server) clearBGScoreTable(key bgScoreKey) {
	s.objectsMu.Lock()
	delete(s.bgScores, key)
	s.objectsMu.Unlock()
}

func rotationFromOrientation(o float32) [4]float32 {
	sin, cos := math.Sincos(float64(o) / 2)
	return [4]float32{0, 0, float32(sin), float32(cos)}
}

// initBattlegroundSpiritGuide is the creature setup of Battleground::AddSpiritGuide (Battleground.cpp:1541-1556).
func (s *Server) initBattlegroundSpiritGuide(guide *creatureMotion) {
	s.motionMu.Lock()
	guide.ChannelTargetGUID, guide.ChannelVisual = guide.GUID, bgSpellHealChannel
	s.motionMu.Unlock()
}

// battlegroundGroupJoinResult is Group::CanJoinBattlegroundQueue (Group.cpp:2024-2098) for a battleground, with the members when it succeeds.
func (s *session) battlegroundGroupJoinResult(party *groupState, bgTypeID, mapID uint32) ([]*session, int32) {
	if party.IsLFG {
		return nil, groupJoinBattlegroundLFGCantUse
	}
	maxSize, found := battlemasterMaxGroupSize(s.server, bgTypeID)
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
	members := make([]*session, 0, len(party.Members))
	for _, entry := range party.Members {
		member := s.server.findSessionByGUID(entry.GUID)
		if member == nil || member.player == nil {
			return nil, groupJoinBattlegroundFailed
		}
		if bgTypeID == battlegroundRB && !member.canJoinRandomBG || bgTypeID != battlegroundRB && !member.canJoinNormalBG || sessionTeam(member) != sessionTeam(leader) {
			return nil, groupJoinBattlegroundTimedOut
		}
		if own, found := s.server.bgBracketForLevel(mapID, uint32(member.player.Level)); !found || own != bracket {
			return nil, groupJoinBattlegroundRangeIndex
		}
		switch {
		case bgQueueSlotFor(member, bgQueueTypeID(bgTypeID, 0)) >= 0:
			return nil, groupJoinBattlegroundFailed
		case member.inRandomBGQueue():
			return nil, groupJoinInRandomBG
		case bgTypeID == battlegroundRB && member.inNonArenaBGQueue():
			return nil, groupJoinInNonRandomBG
		case member.hasAura(deserterSpellBG):
			return nil, groupJoinBattlegroundDeserters
		case memberFreeBGQueueIndex(member) < 0:
			return nil, groupJoinTooManyQueues
		case isLFGUsing(s, member.playerGUID):
			return nil, groupJoinBattlegroundLFGCantUse
		case member.hasAura(freezeAuraSpellID):
			return nil, groupJoinBattlegroundFailed
		}
		members = append(members, member)
	}
	return members, int32(bgTypeID)
}

// restoreLiveBattleground is the battleground arm of Player::LoadFromDB (Player.cpp:17593-17637); a player who is no longer in the match keeps no instance id and goes to the entry point.
func (s *session) restoreLiveBattleground() {
	s.server.bgManager.wait(func(ctx context.Context) {
		bg := s.liveBattleground()
		if bg == nil || bg.players[s.playerGUID] == nil {
			s.bgData.InstanceID = 0
			return
		}
		if bg.status == BGStatusWaitLeave {
			bg.removePlayerAtLeave(ctx, s.playerGUID, false, true)
			s.bgData.InstanceID = 0
			return
		}
		if slot := memberFreeBGQueueIndex(s); slot >= 0 {
			s.bgQueues[slot] = bgQueueEntry{Active: true, BgTypeID: bg.typeID, ResolvedBgTypeID: bg.randomTypeID, InstanceID: bg.instanceID, ClientInstanceID: bg.clientInstanceID, MapID: bg.mapID, Status: BGStatusInProgress, StartTime: time.Now(), ArenaFaction: uint8(1 - bgTeamIndex(sessionBGTeam(s))), ArenaType: bg.arenaType, IsArena: bg.arena, IsRated: bg.rated}
		}
		s.bgData.TypeID = bg.typeID
		bg.playerLoggedIn(s)
	})
}

// battlegroundSpiritTimeLeft is the time BattlegroundMgr::SendAreaSpiritHealerQueryOpcode sends (BattlegroundMgr.cpp:717).
func (s *session) battlegroundSpiritTimeLeft() uint32 {
	if bg := s.liveBattleground(); bg != nil {
		return bgResurrectInterval - bg.view.Load().LastResurrectTime
	}
	return s.server.spiritWaveTimeLeftMs()
}

// battlegroundWaitsToStart reports STATUS_WAIT_JOIN for a player in a real match, the state the preparation aura needs.
func (s *session) battlegroundWaitsToStart() bool {
	bg := s.liveBattleground()
	return bg != nil && bg.view.Load().Status == BGStatusWaitJoin
}

// zoneWorldStates is the zone part of Player::SendInitWorldStates (Player.cpp:8870-9560): the player's battleground or outdoor PvP zone fills it, otherwise the zone's defaults apply.
func (s *session) zoneWorldStates(zoneID uint32) [][2]int32 {
	if bg := s.liveBattleground(); bg != nil && bg.mapID == s.player.Map {
		var states [][2]int32
		for _, state := range bg.view.Load().WorldStates {
			states = append(states, [2]int32{int32(state[0]), int32(state[1])})
		}
		s.inBattleground(func(_ context.Context, bg *battleground) { bg.zone.worldStatesRequested() })
		return states
	}
	return s.server.outdoorPvPWorldStates(zoneID)
}
