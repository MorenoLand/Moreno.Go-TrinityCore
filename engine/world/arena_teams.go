package world

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"strings"
	"sync"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	ArenaTeamType2v2 uint32 = 2
	ArenaTeamType3v3 uint32 = 3
	ArenaTeamType5v5 uint32 = 5

	ArenaMinTeamGamesForPoints uint32 = 10
	ArenaMinPlayerGameRatio           = 0.30
	ArenaPointsCap             uint32 = 10000
)

// ArenaTeamInfoType (ArenaTeam.h:97-107).
const (
	arenaTeamInfoID uint32 = iota
	arenaTeamInfoType
	arenaTeamInfoMember
	arenaTeamInfoGamesWeek
	arenaTeamInfoGamesSeason
	arenaTeamInfoWinsSeason
	arenaTeamInfoPersonalRating
	arenaTeamInfoEnd
)

var arenaTeamTypes = [3]uint32{ArenaTeamType2v2, ArenaTeamType3v3, ArenaTeamType5v5}

// arenaTeamMember is ArenaTeamMember (ArenaTeam.h:109).
type arenaTeamMember struct {
	guid                                         uint64
	name                                         string
	class                                        uint8
	weekGames, weekWins, seasonGames, seasonWins uint32
	personalRating, matchMakerRating             uint32
}

// arenaTeam is ArenaTeam (ArenaTeam.h:125). The manager's mutex guards every stored team; callers outside it work on copies.
type arenaTeam struct {
	id, teamType                                         uint32
	name                                                 string
	captain                                              uint64
	backgroundColor, emblemColor, borderColor            uint32
	emblemStyle, borderStyle                             uint8
	rating, weekGames, weekWins, seasonGames, seasonWins uint32
	rank, previousOpponents                              uint32
	members                                              []arenaTeamMember
}

// arenaTeamManager is ArenaTeamMgr with the arena team ids CharacterCache keeps per character.
type arenaTeamManager struct {
	server *Server
	mu     sync.Mutex
	nextID uint32
	teams  map[uint32]*arenaTeam
	owned  map[uint64][3]uint32
}

func newArenaTeamManager(server *Server) *arenaTeamManager {
	return &arenaTeamManager{server: server, nextID: 1, teams: map[uint32]*arenaTeam{}, owned: map[uint64][3]uint32{}}
}

func (t *arenaTeam) slot() uint32 { return arenaTeamSlotByType(t.teamType) }

func (t *arenaTeam) member(guid uint64) *arenaTeamMember {
	for i := range t.members {
		if t.members[i].guid == guid {
			return &t.members[i]
		}
	}
	return nil
}

func (t *arenaTeam) memberByName(name string) *arenaTeamMember {
	for i := range t.members {
		if t.members[i].name == name {
			return &t.members[i]
		}
	}
	return nil
}

func (t *arenaTeam) copy() *arenaTeam {
	clone := *t
	clone.members = append([]arenaTeamMember(nil), t.members...)
	return &clone
}

// team is ArenaTeamMgr::GetArenaTeamById (ArenaTeamMgr.cpp:46); it returns a copy, or nil.
func (m *arenaTeamManager) team(id uint32) *arenaTeam {
	m.mu.Lock()
	defer m.mu.Unlock()
	if team := m.teams[id]; team != nil {
		return team.copy()
	}
	return nil
}

func (m *arenaTeamManager) find(match func(team *arenaTeam) bool) *arenaTeam {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range m.idsLocked() {
		if match(m.teams[id]) {
			return m.teams[id].copy()
		}
	}
	return nil
}

func (m *arenaTeamManager) idsLocked() []uint32 {
	ids := make([]uint32, 0, len(m.teams))
	for id := range m.teams {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// all lists copies of every team in id order.
func (m *arenaTeamManager) all() []*arenaTeam {
	m.mu.Lock()
	defer m.mu.Unlock()
	teams := make([]*arenaTeam, 0, len(m.teams))
	for _, id := range m.idsLocked() {
		teams = append(teams, m.teams[id].copy())
	}
	return teams
}

// teamByName is ArenaTeamMgr::GetArenaTeamByName (ArenaTeamMgr.cpp:54).
func (m *arenaTeamManager) teamByName(name string) *arenaTeam {
	return m.find(func(team *arenaTeam) bool { return strings.EqualFold(team.name, name) })
}

// teamByCaptain is ArenaTeamMgr::GetArenaTeamByCaptain (ArenaTeamMgr.cpp:62).
func (m *arenaTeamManager) teamByCaptain(guid uint64) *arenaTeam {
	return m.find(func(team *arenaTeam) bool { return team.captain == guid })
}

// teamIDOf is CharacterCache::GetCharacterArenaTeamIdByGuid (CharacterCache.cpp:269).
func (m *arenaTeamManager) teamIDOf(guid uint64, teamType uint32) uint32 {
	slot := arenaTeamSlotByType(teamType)
	if slot >= 3 {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.owned[guid][slot]
}

// teamOf returns a character's team of one type and their place in it, or nils.
func (m *arenaTeamManager) teamOf(guid uint64, teamType uint32) (*arenaTeam, *arenaTeamMember) {
	if team := m.team(m.teamIDOf(guid, teamType)); team != nil {
		if member := team.member(guid); member != nil {
			return team, member
		}
	}
	return nil, nil
}

func (m *arenaTeamManager) setTeamIDLocked(guid uint64, slot, id uint32) {
	ids := m.owned[guid]
	ids[slot] = id
	if ids == ([3]uint32{}) {
		delete(m.owned, guid)
		return
	}
	m.owned[guid] = ids
}

func (m *arenaTeamManager) startMatchmakerRating() uint32 {
	return uint32(m.server.Config.ArenaStartMatchmakerRating)
}

// load is ArenaTeamMgr::LoadArenaTeams (ArenaTeamMgr.cpp:84-138) with the next id ObjectMgr::SetHighestGuids picks.
func (m *arenaTeamManager) load(ctx context.Context) error {
	store := m.server.CharactersStore
	if store == nil || store.DB == nil {
		return nil
	}
	if _, err := store.DB.ExecContext(ctx, "DELETE FROM arena_team_member WHERE arenaTeamId NOT IN (SELECT arenaTeamId FROM arena_team)"); err != nil {
		return err
	}
	teams, err := m.loadTeams(ctx)
	if err != nil {
		return err
	}
	missing, err := m.loadMembers(ctx, teams)
	if err != nil {
		return err
	}
	for _, member := range missing {
		if m.server.Logger != nil {
			m.server.Logger.Error("arena team member has no character, removing it", "team", member.teamID, "guid", member.guid)
		}
		_, _ = store.ExecStatement(ctx, "CHAR_DEL_ARENA_TEAM_MEMBER", member.teamID, member.guid)
	}
	m.mu.Lock()
	var broken []uint32
	for _, team := range teams {
		m.nextID = max(m.nextID, team.id+1)
		if team.member(team.captain) == nil {
			broken = append(broken, team.id)
			continue
		}
		m.teams[team.id] = team
		for _, member := range team.members {
			m.setTeamIDLocked(member.guid, team.slot(), team.id)
		}
	}
	count := len(m.teams)
	m.mu.Unlock()
	for _, id := range broken {
		m.deleteRows(ctx, id)
	}
	if m.server.Logger != nil {
		m.server.Logger.Info("arena teams loaded", "count", count)
	}
	return nil
}

func (m *arenaTeamManager) loadTeams(ctx context.Context) ([]*arenaTeam, error) {
	rows, err := m.server.CharactersStore.DB.QueryContext(ctx, "SELECT arenaTeamId, name, captainGuid, type, backgroundColor, emblemStyle, emblemColor, borderStyle, borderColor, rating, weekGames, weekWins, seasonGames, seasonWins, `rank` FROM arena_team ORDER BY arenaTeamId ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var teams []*arenaTeam
	for rows.Next() {
		team := &arenaTeam{}
		if err := rows.Scan(&team.id, &team.name, &team.captain, &team.teamType, &team.backgroundColor, &team.emblemStyle, &team.emblemColor, &team.borderStyle, &team.borderColor, &team.rating, &team.weekGames, &team.weekWins, &team.seasonGames, &team.seasonWins, &team.rank); err != nil {
			return nil, err
		}
		if team.slot() < 3 {
			teams = append(teams, team)
		}
	}
	return teams, rows.Err()
}

type arenaMissingMember struct {
	teamID uint32
	guid   uint64
}

func (m *arenaTeamManager) loadMembers(ctx context.Context, teams []*arenaTeam) ([]arenaMissingMember, error) {
	rows, err := m.server.CharactersStore.DB.QueryContext(ctx, "SELECT atm.arenaTeamId, atm.guid, atm.weekGames, atm.weekWins, atm.seasonGames, atm.seasonWins, COALESCE(c.name, ''), COALESCE(c.class, 0), atm.personalRating, COALESCE(cas.matchMakerRating, 0) FROM arena_team_member atm INNER JOIN arena_team ate ON ate.arenaTeamId = atm.arenaTeamId LEFT JOIN characters AS c ON atm.guid = c.guid LEFT JOIN character_arena_stats AS cas ON c.guid = cas.guid AND (cas.slot = 0 AND ate.type = 2 OR cas.slot = 1 AND ate.type = 3 OR cas.slot = 2 AND ate.type = 5) ORDER BY atm.arenaTeamId ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[uint32]*arenaTeam, len(teams))
	for _, team := range teams {
		byID[team.id] = team
	}
	var missing []arenaMissingMember
	for rows.Next() {
		var id uint32
		var member arenaTeamMember
		if err := rows.Scan(&id, &member.guid, &member.weekGames, &member.weekWins, &member.seasonGames, &member.seasonWins, &member.name, &member.class, &member.personalRating, &member.matchMakerRating); err != nil {
			return nil, err
		}
		if member.name == "" {
			missing = append(missing, arenaMissingMember{id, member.guid})
			continue
		}
		if member.matchMakerRating == 0 {
			member.matchMakerRating = m.startMatchmakerRating()
		}
		if team := byID[id]; team != nil {
			team.members = append(team.members, member)
		}
	}
	return missing, rows.Err()
}

// create is ArenaTeam::Create with ArenaTeamMgr::AddArenaTeam (ArenaTeam.cpp:47-91); it returns the new team's id, or 0.
func (m *arenaTeamManager) create(ctx context.Context, captain uint64, team arenaTeam) uint32 {
	store := m.server.CharactersStore
	if store == nil || store.DB == nil || team.slot() >= 3 || m.teamByName(team.name) != nil {
		return 0
	}
	if name, _ := m.characterNameClass(ctx, captain); name == "" {
		return 0
	}
	team.captain, team.rating, team.members = captain, uint32(uint16(m.server.Config.ArenaStartRating)), nil
	m.mu.Lock()
	team.id = m.nextID
	m.nextID++
	m.teams[team.id] = &team
	m.mu.Unlock()
	if _, err := store.ExecStatement(ctx, "CHAR_INS_ARENA_TEAM", team.id, team.name, captain, team.teamType, team.rating, team.backgroundColor, team.emblemStyle, team.emblemColor, team.borderStyle, team.borderColor); err != nil && m.server.Logger != nil {
		m.server.Logger.Error("arena team insert failed", "team", team.id, "error", err)
	}
	m.addMember(ctx, team.id, captain)
	return team.id
}

func (m *arenaTeamManager) characterNameClass(ctx context.Context, guid uint64) (name string, class uint8) {
	if sess := m.server.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return sess.player.Name, sess.player.Class
	}
	_ = m.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT name, class FROM characters WHERE guid = ?", guid).Scan(&name, &class)
	return name, class
}

// addMember is ArenaTeam::AddMember (ArenaTeam.cpp:93-185).
func (m *arenaTeamManager) addMember(ctx context.Context, id uint32, guid uint64) bool {
	store, team := m.server.CharactersStore, m.team(id)
	if team == nil || uint32(len(team.members)) >= team.teamType*2 {
		return false
	}
	member := arenaTeamMember{guid: guid, matchMakerRating: m.startMatchmakerRating()}
	if member.name, member.class = m.characterNameClass(ctx, guid); member.name == "" {
		return false
	}
	if m.teamIDOf(guid, team.teamType) != 0 {
		return false
	}
	if start := m.server.Config.ArenaStartPersonalRating; start > 0 {
		member.personalRating = uint32(uint16(start))
	} else if team.rating >= 1000 {
		member.personalRating = 1000
	}
	var stored uint32
	if row, err := store.QueryRowStatement(ctx, "CHAR_SEL_MATCH_MAKER_RATING", guid, team.slot()); err == nil && row.Scan(&stored) == nil {
		member.matchMakerRating = stored
	}
	m.server.removePetitionsAndSigns(ctx, store.DB, guid, uint8(team.teamType))
	m.mu.Lock()
	live := m.teams[id]
	if live == nil || uint32(len(live.members)) >= live.teamType*2 || m.owned[guid][live.slot()] != 0 {
		m.mu.Unlock()
		return false
	}
	live.members = append(live.members, member)
	m.setTeamIDLocked(guid, live.slot(), id)
	m.mu.Unlock()
	if _, err := store.ExecStatement(ctx, "CHAR_INS_ARENA_TEAM_MEMBER", id, guid, member.personalRating); err != nil && m.server.Logger != nil {
		m.server.Logger.Error("arena team member insert failed", "team", id, "guid", guid, "error", err)
	}
	if sess := m.server.findSessionByGUID(guid); sess != nil && sess.player != nil {
		sess.arenaTeamInvited = 0
		fields := map[uint32]uint32{arenaTeamInfoID: id, arenaTeamInfoType: team.teamType}
		if team.captain != guid {
			fields[arenaTeamInfoMember] = 1
		}
		sess.setArenaTeamInfo(team.slot(), fields)
	}
	return true
}

// setArenaTeamInfo is Player::SetArenaTeamInfoField (Player.cpp:7112) for several fields of one slot.
func (s *session) setArenaTeamInfo(slot uint32, fields map[uint32]uint32) {
	if s == nil || s.player == nil || slot >= 3 {
		return
	}
	for field, value := range fields {
		s.player.ArenaTeamInfo[slot*arenaTeamInfoEnd+field] = value
	}
	s.sendPlayerUpdate()
}

// setName is ArenaTeam::SetName (ArenaTeam.cpp:272-285).
func (m *arenaTeamManager) setName(ctx context.Context, id uint32, name string) bool {
	if name == "" || len(name) > 24 || m.server.isReservedName(ctx, name) || !m.server.validCharterName(name) {
		return false
	}
	m.mu.Lock()
	team := m.teams[id]
	if team == nil || team.name == name {
		m.mu.Unlock()
		return false
	}
	team.name = name
	m.mu.Unlock()
	_, _ = m.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_ARENA_TEAM_NAME", name, id)
	return true
}

// setCaptain is ArenaTeam::SetCaptain (ArenaTeam.cpp:287-314).
func (m *arenaTeamManager) setCaptain(ctx context.Context, id uint32, guid uint64) {
	m.mu.Lock()
	team := m.teams[id]
	if team == nil {
		m.mu.Unlock()
		return
	}
	previous, slot := team.captain, team.slot()
	team.captain = guid
	m.mu.Unlock()
	m.server.findSessionByGUID(previous).setArenaTeamInfo(slot, map[uint32]uint32{arenaTeamInfoMember: 1})
	_, _ = m.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_ARENA_TEAM_CAPTAIN", guid, id)
	m.server.findSessionByGUID(guid).setArenaTeamInfo(slot, map[uint32]uint32{arenaTeamInfoMember: 0})
}

// delMember is ArenaTeam::DelMember (ArenaTeam.cpp:316-372): members queued in the leaver's group lose their place in the queue.
func (m *arenaTeamManager) delMember(ctx context.Context, id uint32, guid uint64, cleanDB bool) {
	team, sess := m.team(id), m.server.findSessionByGUID(guid)
	if team == nil {
		return
	}
	if sess != nil && sess.player != nil && sess.groupID != 0 {
		m.unqueueGroup(team, guid, sess.groupID)
	}
	m.mu.Lock()
	if live := m.teams[id]; live != nil {
		for i := range live.members {
			if live.members[i].guid == guid {
				live.members = append(live.members[:i], live.members[i+1:]...)
				m.setTeamIDLocked(guid, live.slot(), 0)
				break
			}
		}
	}
	m.mu.Unlock()
	if sess != nil && sess.player != nil {
		sess.sendArenaTeamCommandResult(arenaTeamQuitS, team.name, "", 0)
		cleared := map[uint32]uint32{}
		for field := arenaTeamInfoID; field < arenaTeamInfoEnd; field++ {
			cleared[field] = 0
		}
		sess.setArenaTeamInfo(team.slot(), cleared)
	}
	if cleanDB {
		_, _ = m.server.CharactersStore.ExecStatement(ctx, "CHAR_DEL_ARENA_TEAM_MEMBER", id, guid)
	}
}

// unqueueGroup takes the members listed up to the leaver out of the arena queue when they share the leaver's group and were not invited yet.
func (m *arenaTeamManager) unqueueGroup(team *arenaTeam, leaver, groupID uint64) {
	var members []*session
	for _, member := range team.members {
		if sess := m.server.findSessionByGUID(member.guid); sess != nil && sess.player != nil && sess.groupID == groupID {
			members = append(members, sess)
		}
		if member.guid == leaver {
			break
		}
	}
	queueType := bgQueueTypeID(battlegroundAA, uint8(team.teamType))
	m.server.bgManager.post(func(ctx context.Context) {
		queue := m.server.bgManager.queues[queueType]
		for _, sess := range members {
			info := queue.players[sess.playerGUID]
			if info == nil || info.groupInfo.isInvitedToBGInstanceGUID != 0 {
				continue
			}
			slot := bgQueueSlotFor(sess, queueType)
			queue.removePlayer(ctx, sess.playerGUID, true)
			if slot >= 0 {
				sess.bgQueues[slot] = bgQueueEntry{}
				_ = sess.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_STATUS), buildBattlefieldStatusNone(uint32(slot)), true)
			}
		}
	})
}

// disband is ArenaTeam::Disband with ArenaTeamMgr::RemoveArenaTeam (ArenaTeam.cpp:374-430). The disband event goes out after the members are gone, so nobody receives it.
func (m *arenaTeamManager) disband(ctx context.Context, id uint32) {
	for {
		team := m.team(id)
		if team == nil || len(team.members) == 0 {
			break
		}
		m.delMember(ctx, id, team.members[0].guid, false)
	}
	m.deleteRows(ctx, id)
	m.mu.Lock()
	delete(m.teams, id)
	m.mu.Unlock()
}

func (m *arenaTeamManager) deleteRows(ctx context.Context, id uint32) {
	_, _ = m.server.CharactersStore.ExecStatement(ctx, "CHAR_DEL_ARENA_TEAM", id)
	_, _ = m.server.CharactersStore.ExecStatement(ctx, "CHAR_DEL_ARENA_TEAM_MEMBERS", id)
}

// leaveAll is Player::LeaveAllArenaTeams (Player.cpp:21461-21476).
func (m *arenaTeamManager) leaveAll(ctx context.Context, guid uint64) {
	for _, teamType := range arenaTeamTypes {
		if id := m.teamIDOf(guid, teamType); id != 0 {
			m.delMember(ctx, id, guid, true)
		}
	}
}

func (m *arenaTeamManager) eachOnline(team *arenaTeam, f func(sess *session)) {
	for _, member := range team.members {
		if sess := m.server.findSessionByGUID(member.guid); sess != nil && sess.player != nil {
			f(sess)
		}
	}
}

// broadcastEvent is ArenaTeam::BroadcastEvent (ArenaTeam.cpp:551-586).
func (m *arenaTeamManager) broadcastEvent(id uint32, event uint8, guid uint64, texts ...string) {
	team := m.team(id)
	if team == nil {
		return
	}
	buf := protocol.NewBuffer(64)
	buf.WriteU8(event)
	buf.WriteU8(uint8(len(texts)))
	for _, text := range texts {
		buf.WriteCString(text)
	}
	if guid != 0 {
		buf.WriteU64(guid)
	}
	m.eachOnline(team, func(sess *session) { _ = sess.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_EVENT), buf.Bytes(), true) })
}

// statsPacket is ArenaTeam::SendStats (ArenaTeam.cpp:482).
func (t *arenaTeam) statsPacket() []byte {
	buf := protocol.NewBuffer(28)
	for _, value := range [7]uint32{t.id, t.rating, t.weekGames, t.weekWins, t.seasonGames, t.seasonWins, t.rank} {
		buf.WriteU32(value)
	}
	return buf.Bytes()
}

// notifyStatsChanged is ArenaTeam::NotifyStatsChanged (ArenaTeam.cpp:495).
func (m *arenaTeamManager) notifyStatsChanged(id uint32) {
	if team := m.team(id); team != nil {
		m.eachOnline(team, func(sess *session) {
			_ = sess.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_STATS), team.statsPacket(), true)
		})
	}
}

// isFighting is ArenaTeam::IsFighting (ArenaTeam.cpp:973).
func (m *arenaTeamManager) isFighting(team *arenaTeam) bool {
	for _, member := range team.members {
		if sess := m.server.findSessionByGUID(member.guid); sess != nil && sess.player != nil && sess.worldReady.Load() && IsArenaMap(sess.player.Map) {
			return true
		}
	}
	return false
}

// points is ArenaTeam::GetPoints (ArenaTeam.cpp:624-655).
func (t *arenaTeam) points(memberRating, season uint32, rate float64) uint32 {
	rating := t.rating
	if memberRating+150 < t.rating {
		rating = memberRating
	}
	points := float32(344)
	if rating > 1500 {
		points = 1511.26 / (1 + 1639.28*float32(math.Exp(float64(-0.00412*float32(rating)))))
	} else if season < 6 {
		points = float32(rating)*0.22 + 14
	}
	switch t.teamType {
	case ArenaTeamType2v2:
		points *= 0.76
	case ArenaTeamType3v3:
		points *= 0.88
	}
	return uint32(points * float32(rate))
}

// averageMMR is ArenaTeam::GetAverageMMR (ArenaTeam.cpp:657-685) over the online members of a group.
func (m *arenaTeamManager) averageMMR(id uint32, groupID uint64) uint32 {
	team := m.team(id)
	if team == nil || groupID == 0 {
		return 0
	}
	sum, count := uint32(0), uint32(0)
	for _, member := range team.members {
		if sess := m.server.findSessionByGUID(member.guid); sess != nil && sess.player != nil && sess.groupID == groupID {
			sum += member.matchMakerRating
			count++
		}
	}
	return sum / max(1, count)
}

// arenaChance is ArenaTeam::GetChanceAgainst (ArenaTeam.cpp:687).
func arenaChance(own, opponent uint32) float32 {
	return 1 / (1 + float32(math.Exp(float64(float32(math.Log(10))*(float32(opponent)-float32(own))/650))))
}

// matchmakerRatingMod is ArenaTeam::GetMatchmakerRatingMod (ArenaTeam.cpp:694).
func (m *arenaTeamManager) matchmakerRatingMod(own, opponent uint32, won bool) int32 {
	mod := -arenaChance(own, opponent)
	if won {
		mod = 1 + mod
	}
	return int32(math.Ceil(float64(mod * float32(m.server.Config.ArenaMatchmakerRatingModifier))))
}

// ratingMod is ArenaTeam::GetRatingMod (ArenaTeam.cpp:722).
func (m *arenaTeamManager) ratingMod(own, opponent uint32, won bool) int32 {
	chance, first := arenaChance(own, opponent), float32(m.server.Config.ArenaWinRatingModifier1)
	mod := float32(m.server.Config.ArenaLoseRatingModifier) * -chance
	switch {
	case won && own < 1000:
		mod = first * (1 - chance)
	case won && own < 1300:
		mod = (first/2 + first/2*(1300-float32(own))/300) * (1 - chance)
	case won:
		mod = float32(m.server.Config.ArenaWinRatingModifier2) * (1 - chance)
	}
	return int32(math.Ceil(float64(mod)))
}

func arenaRatingAfter(rating uint32, mod int32) uint32 { return uint32(max(0, int32(rating)+mod)) }

// finishGame is ArenaTeam::FinishGame (ArenaTeam.cpp:751-780); a win counts through WonAgainst.
func (m *arenaTeamManager) finishGame(id uint32, mod int32, won bool) {
	m.mu.Lock()
	team := m.teams[id]
	if team == nil {
		m.mu.Unlock()
		return
	}
	floored := int32(team.rating)+mod < 0
	team.rating = arenaRatingAfter(team.rating, mod)
	team.weekGames++
	team.seasonGames++
	if won {
		team.weekWins++
		team.seasonWins++
	}
	team.rank = 1
	for _, other := range m.teams {
		if other.teamType == team.teamType && other.rating > team.rating {
			team.rank++
		}
	}
	view := team.copy()
	m.mu.Unlock()
	if !floored {
		m.eachOnline(view, func(sess *session) {
			sess.setAchievementCriteria(criteriaTypeHighestTeamRating, view.teamType, view.rating)
		})
	}
}

// playedAgainst is ArenaTeam::WonAgainst and ArenaTeam::LostAgainst (ArenaTeam.cpp:782-822); it returns the matchmaker and team rating changes.
func (m *arenaTeamManager) playedAgainst(team *arenaTeam, ownMMR, opponentMMR uint32, won bool) (mmrChange, ratingChange int32) {
	mmrChange, ratingChange = m.matchmakerRatingMod(ownMMR, opponentMMR, won), m.ratingMod(team.rating, opponentMMR, won)
	m.finishGame(team.id, ratingChange, won)
	return mmrChange, ratingChange
}

// memberPlayed is ArenaTeam::MemberWon, MemberLost and OfflineMemberLost (ArenaTeam.cpp:824-905); sess is nil for a member who is not there.
func (m *arenaTeamManager) memberPlayed(id uint32, guid uint64, sess *session, againstMMR uint32, mmrChange int32, won bool) {
	m.mu.Lock()
	team := m.teams[id]
	var member *arenaTeamMember
	if team != nil {
		member = team.member(guid)
	}
	if member == nil {
		m.mu.Unlock()
		return
	}
	member.personalRating = arenaRatingAfter(member.personalRating, m.ratingMod(member.personalRating, againstMMR, won))
	member.matchMakerRating = arenaRatingAfter(member.matchMakerRating, mmrChange)
	member.weekGames++
	member.seasonGames++
	if won {
		member.weekWins++
		member.seasonWins++
	}
	played, slot, teamType := *member, team.slot(), team.teamType
	m.mu.Unlock()
	if sess == nil || sess.player == nil {
		return
	}
	sess.setArenaTeamInfo(slot, map[uint32]uint32{arenaTeamInfoPersonalRating: played.personalRating, arenaTeamInfoGamesWeek: played.weekGames, arenaTeamInfoGamesSeason: played.seasonGames})
	sess.setAchievementCriteria(criteriaTypeHighestPersonalRating, teamType, played.personalRating)
}

func (m *arenaTeamManager) setPreviousOpponents(id, opponents uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if team := m.teams[id]; team != nil {
		team.previousOpponents = opponents
	}
}

// save is ArenaTeam::SaveToDB (ArenaTeam.cpp:933-973).
func (m *arenaTeamManager) save(ctx context.Context, id uint32) {
	team, store := m.team(id), m.server.CharactersStore
	if team == nil || store == nil || store.DB == nil {
		return
	}
	err := store.RunTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := store.ExecStatementTx(ctx, tx, "CHAR_UPD_ARENA_TEAM_STATS", team.rating, team.weekGames, team.weekWins, team.seasonGames, team.seasonWins, team.rank, id); err != nil {
			return err
		}
		for _, member := range team.members {
			if member.weekGames == 0 {
				continue
			}
			if _, err := store.ExecStatementTx(ctx, tx, "CHAR_UPD_ARENA_TEAM_MEMBER", member.personalRating, member.weekGames, member.weekWins, member.seasonGames, member.seasonWins, id, member.guid); err != nil {
				return err
			}
			if _, err := store.ExecStatementTx(ctx, tx, "CHAR_REP_CHARACTER_ARENA_STATS", member.guid, team.slot(), member.matchMakerRating); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && m.server.Logger != nil {
		m.server.Logger.Error("arena team save failed", "team", id, "error", err)
	}
}

// distributePoints is ArenaTeamMgr::DistributeArenaPoints with ArenaTeam::UpdateArenaPointsHelper and FinishWeek (ArenaTeamMgr.cpp:140-189, ArenaTeam.cpp:907-931, 975-995).
func (m *arenaTeamManager) distributePoints(ctx context.Context) {
	s := m.server
	s.sendWorldString(ctx, langDistArenaPointsStart)
	s.sendWorldString(ctx, langDistArenaPointsOnlineStart)
	points := map[uint64]uint32{}
	for _, team := range m.all() {
		if team.weekGames < ArenaMinTeamGamesForPoints {
			continue
		}
		required := uint32(math.Ceil(float64(float32(team.weekGames) * float32(ArenaMinPlayerGameRatio))))
		for _, member := range team.members {
			earned := uint32(0)
			if member.weekGames >= required {
				earned = team.points(member.personalRating, s.Config.ArenaSeasonID, s.Config.RateArenaPoints)
			}
			points[member.guid] = max(points[member.guid], earned)
		}
	}
	for guid, earned := range points {
		if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
			sess.modifyArenaPoints(ctx, int32(earned))
		} else {
			_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_UPD_ADD_CHAR_ARENA_POINTS", earned, guid)
		}
	}
	s.sendWorldString(ctx, langDistArenaPointsOnlineEnd)
	s.sendWorldString(ctx, langDistArenaPointsTeamStart)
	for _, team := range m.all() {
		if m.finishWeek(team.id) {
			m.save(ctx, team.id)
		}
		m.notifyStatsChanged(team.id)
	}
	s.sendWorldString(ctx, langDistArenaPointsTeamEnd)
	s.sendWorldString(ctx, langDistArenaPointsEnd)
}

func (m *arenaTeamManager) finishWeek(id uint32) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	team := m.teams[id]
	if team == nil || team.weekGames == 0 {
		return false
	}
	team.weekGames, team.weekWins = 0, 0
	for i := range team.members {
		team.members[i].weekGames, team.members[i].weekWins = 0, 0
	}
	return true
}

// modifyArenaPoints mirrors Player::ModifyArenaPoints (Player.cpp:7085-7097):
// the total floors at 0 and caps at CONFIG_MAX_ARENA_POINTS via
// SetArenaPoints (Player.cpp:7060-7064), which also grants the arena-points
// known currency when the capped value is nonzero. Persistence is immediate
// (characters UPDATE + values-update broadcast), the SetCoinage/.modify
// precedent — C++ persists via the player save or the caller's transaction
// instead, so a crash between the call and the next save loses nothing here
// that C++ would have kept.
func (s *session) modifyArenaPoints(ctx context.Context, delta int32) {
	if s == nil || s.player == nil {
		return
	}
	newValue := int64(s.player.ArenaPoints) + int64(delta)
	if newValue < 0 {
		newValue = 0
	}
	maxPoints := int64(ArenaPointsCap)
	if s.server != nil && s.server.Config.MaxArenaPoints > 0 {
		maxPoints = int64(s.server.Config.MaxArenaPoints)
	}
	if newValue > maxPoints {
		newValue = maxPoints
	}
	s.player.ArenaPoints = uint32(newValue)
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET arenaPoints = ? WHERE guid = ?", newValue, s.playerGUID)
	}
	if s.player.ArenaPoints != 0 {
		s.addKnownCurrency(s.player, itemArenaPointsID)
	}
	s.sendPlayerUpdate()
}
