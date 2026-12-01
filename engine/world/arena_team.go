package world

import (
	"context"
	"database/sql"
	"unicode/utf8"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// handleArenaTeamQuery processes CMSG_ARENA_TEAM_QUERY (0x34B).
// Reference: WorldSession::HandleArenaTeamQueryOpcode (ArenaTeamHandler.cpp:61).
func (s *session) handleArenaTeamQuery(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	teamID, err := r.ReadU32()
	if err != nil {
		return true
	}

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	var name string
	var aType, bgCol, embStyle, embCol, bordStyle, bordCol uint32
	var rating, weekGames, weekWins, seasonGames, seasonWins, rank uint32
	err = cdb.QueryRowContext(ctx, "SELECT name, type, backgroundColor, emblemStyle, emblemColor, borderStyle, borderColor, rating, weekGames, weekWins, seasonGames, seasonWins, rank FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(
		&name, &aType, &bgCol, &embStyle, &embCol, &bordStyle, &bordCol,
		&rating, &weekGames, &weekWins, &seasonGames, &seasonWins, &rank,
	)
	if err != nil {
		return true
	}

	// SMSG_ARENA_TEAM_QUERY_RESPONSE (0x34C)
	qBuf := protocol.NewBuffer(64 + len(name))
	qBuf.WriteU32(teamID)
	qBuf.WriteCString(name)
	qBuf.WriteU32(aType)
	qBuf.WriteU32(bgCol)
	qBuf.WriteU32(embStyle)
	qBuf.WriteU32(embCol)
	qBuf.WriteU32(bordStyle)
	qBuf.WriteU32(bordCol)
	_ = s.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_QUERY_RESPONSE), qBuf.Bytes(), true)

	// SMSG_ARENA_TEAM_STATS (0x35B)
	sBuf := protocol.NewBuffer(28)
	sBuf.WriteU32(teamID)
	sBuf.WriteU32(rating)
	sBuf.WriteU32(weekGames)
	sBuf.WriteU32(weekWins)
	sBuf.WriteU32(seasonGames)
	sBuf.WriteU32(seasonWins)
	sBuf.WriteU32(rank)
	_ = s.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_STATS), sBuf.Bytes(), true)
	return true
}

// handleArenaTeamRoster processes CMSG_ARENA_TEAM_ROSTER (0x34D).
// Reference: WorldSession::HandleArenaTeamRosterOpcode (ArenaTeamHandler.cpp:75).
func (s *session) handleArenaTeamRoster(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	teamID, err := r.ReadU32()
	if err != nil {
		return true
	}

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	var aType, captainGuid uint32
	// C++: GetArenaTeamById miss → silent return, no packet (ArenaTeamHandler.cpp:82-83).
	if err := cdb.QueryRowContext(ctx, "SELECT type, captainGuid FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(&aType, &captainGuid); err != nil {
		return true
	}

	type memberInfo struct {
		guid           uint64
		name           string
		class          uint8
		level          uint8
		weekGames      uint32
		weekWins       uint32
		seasonGames    uint32
		seasonWins     uint32
		personalRating uint32
	}
	var members []memberInfo

	// ORDER BY guid == C++: Members is a std::list in DB-load order, and the
	// C++ load query is ORDER BY arenaTeamId ASC over PK (arenaTeamId, guid),
	// so rows arrive guid-ascending within a team (ArenaTeamMgr.cpp:111-116).
	rows, err := cdb.QueryContext(ctx, "SELECT atm.guid, COALESCE(c.name, ''), COALESCE(c.class, 1), COALESCE(c.level, 80), atm.weekGames, atm.weekWins, atm.seasonGames, atm.seasonWins, atm.personalRating FROM arena_team_member AS atm LEFT JOIN characters AS c ON c.guid = atm.guid WHERE atm.arenaTeamId = ? ORDER BY atm.guid", teamID)
	if err == nil {
		for rows.Next() {
			var m memberInfo
			var mGuid int64
			if rows.Scan(&mGuid, &m.name, &m.class, &m.level, &m.weekGames, &m.weekWins, &m.seasonGames, &m.seasonWins, &m.personalRating) == nil {
				m.guid = uint64(mGuid)
				if m.name == "" {
					// C++ LoadMembersFromDB deletes members whose character
					// row is missing (ArenaTeam.cpp:248-253) instead of
					// listing a ghost row, so skip them here too.
					continue
				}
				members = append(members, m)
			}
		}
		rows.Close()
	}

	buf := protocol.NewBuffer(13 + len(members)*60)
	buf.WriteU32(teamID)
	buf.WriteU8(0) // unk308
	buf.WriteU32(uint32(len(members)))
	buf.WriteU32(aType)
	for _, m := range members {
		buf.WriteU64(m.guid)
		// C++: uint8(player ? player->GetLevel() : 0) — live level of the
		// connected player, 0 when offline (ArenaTeam.cpp:449).
		online := uint8(0)
		var level uint8
		if ms := s.server.findSessionByGUID(m.guid); ms != nil && ms.player != nil {
			online = 1
			level = ms.player.Level
		}
		buf.WriteU8(online)
		buf.WriteCString(m.name)
		captainFlag := uint32(1)
		if m.guid == uint64(captainGuid) {
			captainFlag = 0
		}
		buf.WriteU32(captainFlag)
		buf.WriteU8(level)
		buf.WriteU8(m.class)
		buf.WriteU32(m.weekGames)
		buf.WriteU32(m.weekWins)
		buf.WriteU32(m.seasonGames)
		buf.WriteU32(m.seasonWins)
		buf.WriteU32(m.personalRating)
	}

	return s.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_ROSTER), buf.Bytes(), true) == nil
}

// Arena-team command-result action/error ids.
// Reference: the ArenaTeamError enum (ArenaTeam.h:33-57).
const (
	arenaTeamCreateS           uint32 = 0x00
	arenaTeamInviteSS          uint32 = 0x01
	arenaTeamQuitS             uint32 = 0x03
	arenaTeamInternal          uint32 = 0x01
	arenaTeamNameInvalid       uint32 = 0x06
	arenaTeamNameExistsS       uint32 = 0x07
	arenaTeamLeaderLeaveS      uint32 = 0x08
	arenaTeamsLocked           uint32 = 0x1E
	alreadyInArenaTeam         uint32 = 0x02
	alreadyInArenaTeamS        uint32 = 0x03
	alreadyInvitedToArenaTeamS uint32 = 0x05
	arenaTeamPermissions       uint32 = 0x08
	arenaTeamPlayerNotInTeam   uint32 = 0x09
	arenaTeamPlayerNotFoundS   uint32 = 0x0B
	arenaTeamNotAllied         uint32 = 0x0C
	arenaTeamTargetTooLowS     uint32 = 0x15
	arenaTeamTooManyMembersS   uint32 = 0x17
)

// sendArenaTeamCommandResult answers SMSG_ARENA_TEAM_COMMAND_RESULT.
// Reference: WorldSession::SendArenaTeamCommandResult (ArenaTeamHandler.cpp:404).
func (s *session) sendArenaTeamCommandResult(teamAction uint32, team, player string, errorID uint32) {
	buf := protocol.NewBuffer(12 + len(team) + len(player))
	buf.WriteU32(teamAction)
	buf.WriteCString(team)
	buf.WriteCString(player)
	buf.WriteU32(errorID)
	_ = s.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_COMMAND_RESULT), buf.Bytes(), true)
}

// Arena team event codes (ArenaTeam.h:62, ArenaTeamEvents).
const (
	arenaTeamEventJoinSS           = 3
	arenaTeamEventLeaveSS          = 4
	arenaTeamEventRemoveSSS        = 5
	arenaTeamEventLeaderChangedSSS = 7
)

// broadcastArenaTeamEvent sends SMSG_ARENA_TEAM_EVENT to every online member
// of the team. Mirrors ArenaTeam::BroadcastEvent (ArenaTeam.cpp:551) +
// BroadcastPacket (:544): u8 event, u8 strCount, the CStrings, then the raw
// u64 GUID when non-empty (ObjectGuid operator<< raw semantics).
func (s *session) broadcastArenaTeamEvent(ctx context.Context, cdb *sql.DB, teamID uint32, event uint8, guid uint64, strs ...string) {
	if s.server == nil || cdb == nil {
		return
	}
	rows, err := cdb.QueryContext(ctx, "SELECT guid FROM arena_team_member WHERE arenaTeamId = ?", teamID)
	if err != nil {
		return
	}
	defer rows.Close()
	payload := make([]byte, 0, 2+8)
	payload = append(payload, event, uint8(len(strs)))
	for _, st := range strs {
		payload = append(payload, []byte(st)...)
		payload = append(payload, 0)
	}
	if guid != 0 {
		var le [8]byte
		for i := 0; i < 8; i++ {
			le[i] = byte(guid >> (8 * i))
		}
		payload = append(payload, le[:]...)
	}
	for rows.Next() {
		var mGUID int64
		if rows.Scan(&mGUID) != nil {
			continue
		}
		if ms := s.server.findSessionByGUID(uint64(mGUID)); ms != nil && ms.player != nil {
			_ = ms.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_EVENT), payload, true)
		}
	}
}

// arenaTeamSlotByType mirrors ArenaTeam::GetSlotByType (ArenaTeam.cpp:599):
// 2v2 -> 0, 3v3 -> 1, 5v5 -> 2, anything else -> 0xFF.
func arenaTeamSlotByType(aType uint32) uint32 {
	switch aType {
	case 2:
		return 0
	case 3:
		return 1
	case 5:
		return 2
	}
	return 0xFF
}

// setLiveArenaTeamSlot mirrors Player::SetInArenaTeam plus the
// ARENA_TEAM_MEMBER leg of ArenaTeam::AddMember (Player.cpp:7101-7110,
// ArenaTeam.cpp:175-178): the joiner's slot gains the team id, the team
// type, and the member flag (0 captain, 1 member). C++ sets no other
// field here — the slot was empty by the already-in-team gate, so the
// games/personal fields stay at their zero values.
func setLiveArenaTeamSlot(ms *session, aType, teamID uint32, captain bool) {
	if ms == nil || ms.player == nil {
		return
	}
	slot := arenaTeamSlotByType(aType)
	if slot == 0xFF {
		return
	}
	base := slot * 7
	ms.player.ArenaTeamInfo[base] = teamID
	ms.player.ArenaTeamInfo[base+1] = aType
	if captain {
		ms.player.ArenaTeamInfo[base+2] = 0
	} else {
		ms.player.ArenaTeamInfo[base+2] = 1
	}
	ms.sendPlayerUpdate()
}

// setLiveArenaTeamMemberFlag mirrors the single-field leg of
// ArenaTeam::SetCaptain (ArenaTeam.cpp:287-303): only the member flag
// flips, old captain to 1, new captain to 0.
func setLiveArenaTeamMemberFlag(ms *session, aType uint32, captain bool) {
	if ms == nil || ms.player == nil {
		return
	}
	slot := arenaTeamSlotByType(aType)
	if slot == 0xFF {
		return
	}
	if captain {
		ms.player.ArenaTeamInfo[slot*7+2] = 0
	} else {
		ms.player.ArenaTeamInfo[slot*7+2] = 1
	}
	ms.sendPlayerUpdate()
}

// clearLiveArenaTeamSlot mirrors the field-clearing leg of
// ArenaTeam::DelMember (ArenaTeam.cpp:353-357): all seven slot fields
// go back to zero.
func clearLiveArenaTeamSlot(ms *session, aType uint32) {
	if ms == nil || ms.player == nil {
		return
	}
	slot := arenaTeamSlotByType(aType)
	if slot == 0xFF {
		return
	}
	for i := 0; i < 7; i++ {
		ms.player.ArenaTeamInfo[slot*7+uint32(i)] = 0
	}
	ms.sendPlayerUpdate()
}

// updateLiveArenaTeamMatchFields mirrors the live unit-field legs of
// ArenaTeam::MemberWon/MemberLost (ArenaTeam.cpp:824-825, 873-874) plus
// ArenaTeamMember::ModifyPersonalRating (ArenaTeam.cpp:531): an online
// participant's week/season games tick up and the personal rating is
// replaced. C++ writes no wins fields to the unit fields here — wins
// only reach the client at login load — so base+5 is left alone.
func updateLiveArenaTeamMatchFields(ms *session, slot uint32, personalRating uint32) {
	if ms == nil || ms.player == nil || slot == 0xFF {
		return
	}
	base := slot * 7
	ms.player.ArenaTeamInfo[base+3]++
	ms.player.ArenaTeamInfo[base+4]++
	ms.player.ArenaTeamInfo[base+6] = personalRating
	ms.sendPlayerUpdate()
}

// arenaTeamJoinPersonalRating mirrors the personal-rating leg of
// ArenaTeam::AddMember (ArenaTeam.cpp:126-131): CONFIG_ARENA_START_PERSONAL_RATING
// wins when positive (1000 default); otherwise the joiner inherits 1000
// only when the team rating is at least 1000, else 0. The uint16 cast
// caps an oversized config.
func arenaTeamJoinPersonalRating(startRating int32, teamRating uint32) uint32 {
	if startRating > 0 {
		if startRating > 0xFFFF {
			return 0xFFFF
		}
		return uint32(startRating)
	}
	if teamRating >= 1000 {
		return 1000
	}
	return 0
}

// arenaTeamIDForSlot returns the arena team id the character holds for the
// given team type's slot, or 0. Mirrors Player::GetArenaTeamId(slot).
func arenaTeamIDForSlot(ctx context.Context, cdb *sql.DB, guid uint64, aType uint32) uint32 {
	var teamID uint32
	if cdb == nil {
		return 0
	}
	_ = cdb.QueryRowContext(ctx, "SELECT atm.arenaTeamId FROM arena_team_member AS atm JOIN arena_team AS at ON at.arenaTeamId = atm.arenaTeamId WHERE atm.guid = ? AND at.type = ?", guid, aType).Scan(&teamID)
	return teamID
}

// leaveAllArenaTeams mirrors Player::LeaveAllArenaTeams
// (Player.cpp:21461-21476): per arena slot (MAX_ARENA_SLOT = 3,
// ArenaTeam.h:114 — 2v2, 3v3, 5v5 in slot order) the character's team is
// looked up and DelMember(guid, true) runs on it. The CharacterCache miss
// is a silent skip in C++; arenaTeamIDForSlot joins arena_team, so a
// nonzero id is a GetArenaTeamById hit and 0 is the skip.
func leaveAllArenaTeams(ctx context.Context, srv interface {
	findSessionByGUID(guid uint64) *session
}, cdb *sql.DB, guid uint64) {
	if cdb == nil {
		return
	}
	for _, aType := range []uint32{2, 3, 5} {
		teamID := arenaTeamIDForSlot(ctx, cdb, guid, aType)
		if teamID == 0 {
			continue
		}
		delArenaTeamMember(ctx, srv, cdb, teamID, aType, guid)
	}
}

// delArenaTeamMember runs the ArenaTeam::DelMember(guid, cleanDb=true) legs
// (ArenaTeam.cpp:316-371) for one team: the same-group queued-entry
// cleanup, the member-row erase (CHAR_DEL_ARENA_TEAM_MEMBER), and for an
// online member ERR_ARENA_TEAM_QUIT_S plus the live slot clear. An offline
// member has no group in C++ (DelMember :319), so the queue leg is skipped
// when no session is found. The CharacterCache ArenaTeamId update (:349)
// has no Go twin — Go holds no character cache.
func delArenaTeamMember(ctx context.Context, srv interface {
	findSessionByGUID(guid uint64) *session
}, cdb *sql.DB, teamID, aType uint32, guid uint64) {
	var ms *session
	if srv != nil {
		ms = srv.findSessionByGUID(guid)
	}
	if ms != nil {
		ms.clearArenaTeamGroupQueues(ctx, cdb, teamID, uint8(aType), ms.groupID, false)
	}
	_, _ = cdb.ExecContext(ctx, "DELETE FROM arena_team_member WHERE arenaTeamId = ? AND guid = ?", teamID, guid)
	if ms != nil && ms.player != nil {
		var teamName string
		_ = cdb.QueryRowContext(ctx, "SELECT name FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(&teamName)
		ms.sendArenaTeamCommandResult(arenaTeamQuitS, teamName, "", 0)
		clearLiveArenaTeamSlot(ms, aType)
	}
}

// handleArenaTeamInvite processes CMSG_ARENA_TEAM_INVITE (0x34F).
// Reference: WorldSession::HandleArenaTeamInviteOpcode (ArenaTeamHandler.cpp:86).
func (s *session) handleArenaTeamInvite(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 5 {
		return true
	}
	r := protocol.NewReader(payload)
	teamID, err := r.ReadU32()
	if err != nil {
		return true
	}
	invitedName, err := r.ReadCString()
	if err != nil {
		// Truncated name: C++ throws ByteBufferPositionException -> packet
		// skipped, connection kept (WorldSession.cpp:425). Drop, never close.
		return true
	}
	// C++ normalizePlayerName fails on invalid UTF-8 (ObjectMgr.cpp:147) and
	// the handler returns silently (ArenaTeamHandler.cpp:94-96); Go's
	// case-mapper never fails, so gate it here == the social.go precedent.
	if invitedName != "" && !utf8.ValidString(invitedName) {
		return true
	}
	invitedName = normalizePlayerName(invitedName)

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	targetSess := s.server.findSessionByName(invitedName)
	if targetSess == nil || targetSess.player == nil {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", invitedName, arenaTeamPlayerNotFoundS)
		return true
	}

	maxLevel := s.server.Config.MaxPlayerLevel
	if maxLevel == 0 {
		maxLevel = 80
	}
	if uint32(targetSess.player.Level) < maxLevel {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", targetSess.player.Name, arenaTeamTargetTooLowS)
		return true
	}

	var teamName string
	var aType uint32
	if err := cdb.QueryRowContext(ctx, "SELECT name, type FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(&teamName, &aType); err != nil {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamPlayerNotInTeam)
		return true
	}

	if arenaTeamIDForSlot(ctx, cdb, s.playerGUID, aType) != teamID {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamPermissions)
		return true
	}

	// OK result but don't send the invite.
	var ignored int64
	_ = cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_social WHERE guid = ? AND friend = ? AND flags & 2 != 0", targetSess.playerGUID, s.playerGUID).Scan(&ignored)
	if ignored > 0 {
		return true
	}

	if !s.server.Config.AllowTwoSideInteractionGuild && teamForRace(targetSess.player.Race) != teamForRace(s.player.Race) {
		s.sendArenaTeamCommandResult(arenaTeamInviteSS, "", "", arenaTeamNotAllied)
		return true
	}

	if arenaTeamIDForSlot(ctx, cdb, targetSess.playerGUID, aType) != 0 {
		s.sendArenaTeamCommandResult(arenaTeamInviteSS, "", targetSess.player.Name, alreadyInArenaTeamS)
		return true
	}

	if targetSess.arenaTeamInvited != 0 {
		s.sendArenaTeamCommandResult(arenaTeamInviteSS, "", targetSess.player.Name, alreadyInvitedToArenaTeamS)
		return true
	}

	var members int64
	_ = cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM arena_team_member WHERE arenaTeamId = ?", teamID).Scan(&members)
	if uint64(members) >= uint64(aType)*2 {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, teamName, "", arenaTeamTooManyMembersS)
		return true
	}

	targetSess.arenaTeamInvited = teamID
	invBuf := protocol.NewBuffer(len(s.player.Name) + len(teamName) + 2)
	invBuf.WriteCString(s.player.Name)
	invBuf.WriteCString(teamName)
	_ = targetSess.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_INVITE), invBuf.Bytes(), true)

	s.debug("arena team invite sent", "team", teamName, "target", invitedName)
	return true
}

// handleArenaTeamAccept processes CMSG_ARENA_TEAM_ACCEPT (0x351).
// Reference: WorldSession::HandleArenaTeamAcceptOpcode (ArenaTeamHandler.cpp:170)
// and ArenaTeam::AddMember (ArenaTeam.cpp:93).
func (s *session) handleArenaTeamAccept(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.arenaTeamInvited == 0 {
		return true
	}
	teamID := s.arenaTeamInvited

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	// GetArenaTeamById miss -> silent return == C++.
	var teamName string
	var aType, captainGUID, teamRating uint32
	if err := cdb.QueryRowContext(ctx, "SELECT name, type, captainGuid, rating FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(&teamName, &aType, &captainGUID, &teamRating); err != nil {
		return true
	}

	// Already in another team of the same size == C++ GetArenaTeamId(slot) arm.
	if arenaTeamIDForSlot(ctx, cdb, s.playerGUID, aType) != 0 {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", alreadyInArenaTeam)
		return true
	}

	// Only the other faction joins when cross-faction interaction is on ==
	// C++ GetCharacterTeamByGuid(arenaTeam->GetCaptain()). On a cache miss the
	// C++ returns 0 (TEAM_ALLIANCE, CharacterCache.cpp:227-228), so fail the
	// DB arm to the same default instead of skipping the gate.
	var captainRace uint8
	captainTeam := uint32(0)
	if err := cdb.QueryRowContext(ctx, "SELECT race FROM characters WHERE guid = ?", captainGUID).Scan(&captainRace); err == nil {
		captainTeam = teamForRace(captainRace)
	}
	if !s.server.Config.AllowTwoSideInteractionGuild && teamForRace(s.player.Race) != captainTeam {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamNotAllied)
		return true
	}

	// Team full == C++ AddMember GetMembersSize() >= GetType() * 2.
	var members int64
	_ = cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM arena_team_member WHERE arenaTeamId = ?", teamID).Scan(&members)
	if uint64(members) >= uint64(aType)*2 {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamInternal)
		return true
	}

	// Player::RemovePetitionsAndSigns: drop the player's arena-charter signs and
	// owned arena charters of this type == C++ (charter type == arena type: 2/3/5).
	removePetitionsAndSigns(ctx, cdb, s.playerGUID, uint8(aType))

	personalRating := arenaTeamJoinPersonalRating(s.server.Config.ArenaStartPersonalRating, teamRating)
	if _, err := cdb.ExecContext(ctx, "INSERT INTO arena_team_member (arenaTeamId, guid, weekGames, weekWins, seasonGames, seasonWins, personalRating) VALUES (?, ?, 0, 0, 0, 0, ?)", teamID, s.playerGUID, personalRating); err != nil {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamInternal)
		return true
	}

	// Player::SetArenaTeamIdInvited(0) on the online player == C++ AddMember.
	s.arenaTeamInvited = 0

	// ArenaTeam::AddMember (ArenaTeam.cpp:175-178) sets the joiner's live
	// slot fields; the DB row alone leaves the client showing no team
	// until relog.
	setLiveArenaTeamSlot(s, aType, teamID, s.playerGUID == uint64(captainGUID))

	// BroadcastEvent(ERR_ARENA_TEAM_JOIN_SS) == C++ (ArenaTeamHandler.cpp:200):
	// the new member row is in the table, so the fan-out reaches every online
	// member including the joiner == C++ AddMember-then-broadcast order.
	s.broadcastArenaTeamEvent(ctx, cdb, teamID, arenaTeamEventJoinSS, s.playerGUID, s.player.Name, teamName)

	// C++ HandleArenaTeamAcceptOpcode ends after BroadcastEvent(JOIN_SS)
	// (ArenaTeamHandler.cpp:200-201): the client shows "you joined"
	// automatically and requests the roster itself, so no roster packet is
	// sent here. A previous port fabricated one; removed.
	s.debug("arena team accepted", "team", teamID)
	return true
}

// handleArenaTeamDecline processes CMSG_ARENA_TEAM_DECLINE (0x352).
// Reference: WorldSession::HandleArenaTeamDeclineOpcode (ArenaTeamHandler.cpp:203).
func (s *session) handleArenaTeamDecline(ctx context.Context, payload []byte) bool {
	s.arenaTeamInvited = 0
	return true
}

// handleArenaTeamLeave processes CMSG_ARENA_TEAM_LEAVE (0x353).
// Reference: WorldSession::HandleArenaTeamLeaveOpcode (ArenaTeamHandler.cpp:211)
// plus ArenaTeam::DelMember (ArenaTeam.cpp:316) and ArenaTeam::Disband
// (ArenaTeam.cpp:374).
func (s *session) handleArenaTeamLeave(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	teamID, err := r.ReadU32()
	if err != nil {
		return true
	}

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	// GetArenaTeamById miss -> silent return == C++.
	var teamName string
	var aType, captainGUID uint32
	if err := cdb.QueryRowContext(ctx, "SELECT name, type, captainGuid FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(&teamName, &aType, &captainGUID); err != nil {
		return true
	}

	var members int64
	_ = cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM arena_team_member WHERE arenaTeamId = ?", teamID).Scan(&members)

	// Disallow leave team while in arena == C++ Player::InArena(). Go keeps no
	// live-instance model; an active arena queue entry past wait-queue is the
	// port-arm's established proxy. InProgress AND WaitLeave both map to
	// InArena (Player.cpp:23647-23652: inside the instance through the
	// wait-leave window) — invited-but-not-ported players fall to the locked
	// arm below, == C++.
	inArena := false
	invited := false
	for i := range s.bgQueues {
		e := &s.bgQueues[i]
		if !e.Active || !e.IsArena {
			continue
		}
		if e.Status == BGStatusInProgress || e.Status == BGStatusWaitLeave {
			inArena = true
		}
		if e.ArenaType == uint8(aType) && e.InstanceID != 0 {
			invited = true
		}
	}
	if inArena {
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamInternal)
		return true
	}

	// Team captain can't leave the team if other members are still present.
	if s.playerGUID == uint64(captainGUID) && members > 1 {
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamLeaderLeaveS)
		return true
	}

	// Player cannot be removed during queues: an invited arena queue entry of
	// this team's type locks the team (BattlegroundMgr::BGQueueTypeId
	// (BATTLEGROUND_AA, type) + GetPlayerGroupInfoData IsInvitedToBGInstanceGUID
	// arm). Go's invited ⇔ entry.InstanceID != 0 convention comes from the
	// port arm.
	if invited {
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamsLocked)
		return true
	}

	// If team consists only of the captain, disband the team ==
	// ArenaTeam::Disband: DelMember each member (online members get QUIT_S with
	// the team name), then delete the team and member rows. C++ returns without
	// the leave event or a further command result on this path. The
	// union of the per-member DelMember queue-cleanup legs runs first
	// (ArenaTeam::Disband == ArenaTeam.cpp:374-383).
	s.clearArenaTeamGroupQueues(ctx, cdb, teamID, uint8(aType), 0, true)
	if s.playerGUID == uint64(captainGUID) {
		rows, err := cdb.QueryContext(ctx, "SELECT guid FROM arena_team_member WHERE arenaTeamId = ?", teamID)
		if err == nil {
			for rows.Next() {
				var mGUID int64
				if rows.Scan(&mGUID) == nil {
					if ms := s.server.findSessionByGUID(uint64(mGUID)); ms != nil && ms.player != nil {
						ms.sendArenaTeamCommandResult(arenaTeamQuitS, teamName, "", 0)
						// ArenaTeam::Disband runs DelMember per member
						// (ArenaTeam.cpp:374-383), clearing each live slot.
						clearLiveArenaTeamSlot(ms, aType)
					}
				}
			}
			rows.Close()
		}
		_, _ = cdb.ExecContext(ctx, "DELETE FROM arena_team_member WHERE arenaTeamId = ?", teamID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM arena_team WHERE arenaTeamId = ?", teamID)
		s.debug("arena team disbanded on captain leave", "team", teamID)
		return true
	}

	// ArenaTeam::DelMember (cleanDb = true) == ArenaTeam.cpp:316: the member
	// loop drops queued (not invited) arena queue entries of every online
	// member sharing the leaver's group (invited players never reach here),
	// then the member row is erased and the leaver gets QUIT_S
	// (ArenaTeam.cpp:357); the handler sends it again below
	// (ArenaTeamHandler.cpp:261).
	s.clearArenaTeamGroupQueues(ctx, cdb, teamID, uint8(aType), s.groupID, false)
	_, _ = cdb.ExecContext(ctx, "DELETE FROM arena_team_member WHERE arenaTeamId = ? AND guid = ?", teamID, s.playerGUID)
	s.sendArenaTeamCommandResult(arenaTeamQuitS, teamName, "", 0)
	// ArenaTeam::DelMember (ArenaTeam.cpp:353-357) clears the leaver's
	// live slot fields.
	clearLiveArenaTeamSlot(s, aType)
	// BroadcastEvent(ERR_ARENA_TEAM_LEAVE_SS) == C++ (ArenaTeamHandler.cpp:260):
	// the leaver's row is gone, so the fan-out reaches only remaining members.
	s.broadcastArenaTeamEvent(ctx, cdb, teamID, arenaTeamEventLeaveSS, s.playerGUID, s.player.Name, teamName)
	s.sendArenaTeamCommandResult(arenaTeamQuitS, teamName, "", 0)
	s.debug("arena team leave", "team", teamID)
	return true
}

// handleArenaTeamRemove processes CMSG_ARENA_TEAM_REMOVE (0x354).
// Reference: WorldSession::HandleArenaTeamRemoveOpcode (ArenaTeamHandler.cpp:298)
// plus ArenaTeam::DelMember (ArenaTeam.cpp:316).
func (s *session) handleArenaTeamRemove(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 5 {
		return true
	}
	r := protocol.NewReader(payload)
	teamID, err := r.ReadU32()
	if err != nil {
		return true
	}
	name, err := r.ReadCString()
	if err != nil {
		// Truncated name: C++ throws ByteBufferPositionException -> packet
		// skipped, connection kept (WorldSession.cpp:425). Drop, never close.
		return true
	}

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	// Check for valid arena team -> silent return == C++.
	var teamName string
	var aType, captainGUID uint32
	if err := cdb.QueryRowContext(ctx, "SELECT name, type, captainGuid FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(&teamName, &aType, &captainGUID); err != nil {
		return true
	}

	// Only captain can remove members == C++.
	if s.playerGUID != uint64(captainGUID) {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamPermissions)
		return true
	}

	// normalizePlayerName arm == C++ (ArenaTeamHandler.cpp:333): fails on empty
	// and on invalid UTF-8 (ObjectMgr.cpp:143/147) -> silent return.
	if name == "" || !utf8.ValidString(name) {
		return true
	}
	name = normalizePlayerName(name)

	// GetMember(name) miss -> CREATE_S/PLAYER_NOT_FOUND_S == C++.
	var memberGUID int64
	if err := cdb.QueryRowContext(ctx, "SELECT atm.guid FROM arena_team_member AS atm JOIN characters AS c ON c.guid = atm.guid WHERE atm.arenaTeamId = ? AND c.name = ?", teamID, name).Scan(&memberGUID); err != nil || memberGUID == 0 {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", name, arenaTeamPlayerNotFoundS)
		return true
	}

	// Captain cannot be removed == C++.
	if uint64(memberGUID) == uint64(captainGUID) {
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamLeaderLeaveS)
		return true
	}

	// Team cannot be removed during queues: the captain's invited arena queue
	// entry of this type locks the team == C++ (same port-arm convention as
	// the leave handler).
	if s.arenaTeamQueueLocked(uint8(aType)) {
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamsLocked)
		return true
	}

	// Player cannot be removed during fights == C++ IsFighting().
	if arenaTeamIsFighting(ctx, s.server, cdb, teamID) {
		return true
	}

	// ArenaTeam::DelMember(guid, true) == ArenaTeam.cpp:316: the member loop
	// drops queued (not invited) arena entries of every online member
	// sharing the removed member's group, then the member row is erased and
	// an online member gets QUIT_S with the team name (ArenaTeam.cpp:357).
	removedGroupID := uint64(0)
	if ms := s.server.findSessionByGUID(uint64(memberGUID)); ms != nil {
		removedGroupID = ms.groupID
	}
	s.clearArenaTeamGroupQueues(ctx, cdb, teamID, uint8(aType), removedGroupID, false)
	_, _ = cdb.ExecContext(ctx, "DELETE FROM arena_team_member WHERE arenaTeamId = ? AND guid = ?", teamID, memberGUID)
	if ms := s.server.findSessionByGUID(uint64(memberGUID)); ms != nil && ms.player != nil {
		ms.sendArenaTeamCommandResult(arenaTeamQuitS, teamName, "", 0)
		// ArenaTeam::DelMember (ArenaTeam.cpp:353-357) clears the removed
		// member's live slot fields.
		clearLiveArenaTeamSlot(ms, aType)
	}
	// BroadcastEvent(ERR_ARENA_TEAM_REMOVE_SSS) == C++
	// (ArenaTeamHandler.cpp:358): removed member's row is gone, so the
	// fan-out reaches only remaining members; the GUID slot is empty.
	s.broadcastArenaTeamEvent(ctx, cdb, teamID, arenaTeamEventRemoveSSS, 0, name, teamName, s.player.Name)
	s.debug("arena team member removed", "team", teamID, "member", memberGUID)
	return true
}

// handleArenaTeamDisband processes CMSG_ARENA_TEAM_DISBAND (0x355).
// Reference: WorldSession::HandleArenaTeamDisbandOpcode (ArenaTeamHandler.cpp:266)
// plus ArenaTeam::Disband (ArenaTeam.cpp:374) and ArenaTeam::DelMember
// (ArenaTeam.cpp:316).
func (s *session) handleArenaTeamDisband(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	teamID, err := r.ReadU32()
	if err != nil {
		return true
	}

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	// GetArenaTeamById miss -> silent return == C++.
	var teamName string
	var aType, captainGUID uint32
	if err := cdb.QueryRowContext(ctx, "SELECT name, type, captainGuid FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(&teamName, &aType, &captainGUID); err != nil {
		return true
	}

	// Only captain can disband the team == C++ (no error packet).
	if s.playerGUID != uint64(captainGUID) {
		return true
	}

	// Teams cannot be disbanded during queues == C++.
	if s.arenaTeamQueueLocked(uint8(aType)) {
		return true
	}

	// Teams cannot be disbanded during fights == C++ IsFighting().
	if arenaTeamIsFighting(ctx, s.server, cdb, teamID) {
		return true
	}

	// ArenaTeam::Disband: DelMember each member (online members get QUIT_S
	// with the team name), then delete the team and member rows. C++ sends no
	// command result on this path; C++'s BroadcastEvent(ERR_ARENA_TEAM_DISBANDED_S)
	// runs after Members was emptied (ArenaTeam.cpp:376-383), so BroadcastPacket
	// iterates zero members and no event packet ever hits the wire — skipping it
	// is C++-exact, not a gap. The union of the per-member DelMember
	// queue-cleanup legs runs first.
	s.clearArenaTeamGroupQueues(ctx, cdb, teamID, uint8(aType), 0, true)
	rows, err := cdb.QueryContext(ctx, "SELECT guid FROM arena_team_member WHERE arenaTeamId = ?", teamID)
	if err == nil {
		for rows.Next() {
			var mGUID int64
			if rows.Scan(&mGUID) == nil {
				if ms := s.server.findSessionByGUID(uint64(mGUID)); ms != nil && ms.player != nil {
					ms.sendArenaTeamCommandResult(arenaTeamQuitS, teamName, "", 0)
					// ArenaTeam::Disband runs DelMember per member
					// (ArenaTeam.cpp:374-383), clearing each live slot.
					clearLiveArenaTeamSlot(ms, aType)
				}
			}
		}
		rows.Close()
	}
	_, _ = cdb.ExecContext(ctx, "DELETE FROM arena_team_member WHERE arenaTeamId = ?", teamID)
	_, _ = cdb.ExecContext(ctx, "DELETE FROM arena_team WHERE arenaTeamId = ?", teamID)
	s.debug("arena team disbanded", "team", teamID)
	return true
}

// handleArenaTeamLeader processes CMSG_ARENA_TEAM_LEADER (0x356).
// Reference: WorldSession::HandleArenaTeamLeaderOpcode (ArenaTeamHandler.cpp:361).
func (s *session) handleArenaTeamLeader(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 5 {
		return true
	}
	r := protocol.NewReader(payload)
	teamID, err := r.ReadU32()
	if err != nil {
		return true
	}
	name, err := r.ReadCString()
	if err != nil {
		// Truncated name: C++ throws ByteBufferPositionException -> packet
		// skipped, connection kept (WorldSession.cpp:425). Drop, never close.
		return true
	}

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	// Check for valid arena team -> silent return == C++.
	var teamName string
	var aType, captainGUID uint32
	if err := cdb.QueryRowContext(ctx, "SELECT name, type, captainGuid FROM arena_team WHERE arenaTeamId = ?", teamID).Scan(&teamName, &aType, &captainGUID); err != nil {
		return true
	}

	// Only captain can pass leadership == C++.
	if s.playerGUID != uint64(captainGUID) {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamPermissions)
		return true
	}

	// normalizePlayerName arm == C++ (ArenaTeamHandler.cpp:380): fails on empty
	// and on invalid UTF-8 (ObjectMgr.cpp:143/147) -> silent return.
	if name == "" || !utf8.ValidString(name) {
		return true
	}
	name = normalizePlayerName(name)

	// GetMember(name) miss -> CREATE_S/PLAYER_NOT_FOUND_S == C++.
	var memberGUID int64
	if err := cdb.QueryRowContext(ctx, "SELECT atm.guid FROM arena_team_member AS atm JOIN characters AS c ON c.guid = atm.guid WHERE atm.arenaTeamId = ? AND c.name = ?", teamID, name).Scan(&memberGUID); err != nil || memberGUID == 0 {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", name, arenaTeamPlayerNotFoundS)
		return true
	}

	// Target already captain -> silent return == C++.
	if uint64(memberGUID) == uint64(captainGUID) {
		return true
	}

	// ArenaTeam::SetCaptain == C++ (ArenaTeam.cpp). BroadcastEvent
	// (ERR_ARENA_TEAM_LEADER_CHANGED_SSS) == C++
	// (ArenaTeamHandler.cpp:401): old captain, new captain, team name.
	_, _ = cdb.ExecContext(ctx, "UPDATE arena_team SET captainGuid = ? WHERE arenaTeamId = ?", memberGUID, teamID)
	// ArenaTeam::SetCaptain (ArenaTeam.cpp:287-303) flips the member flag
	// on both captains' live slot fields.
	if oldSess := s.server.findSessionByGUID(uint64(captainGUID)); oldSess != nil {
		setLiveArenaTeamMemberFlag(oldSess, aType, false)
	}
	if newSess := s.server.findSessionByGUID(uint64(memberGUID)); newSess != nil {
		setLiveArenaTeamMemberFlag(newSess, aType, true)
	}
	s.broadcastArenaTeamEvent(ctx, cdb, teamID, arenaTeamEventLeaderChangedSSS, 0, s.player.Name, name, teamName)
	s.debug("arena team leader changed", "team", teamID, "captain", memberGUID)
	return true
}

// clearArenaTeamGroupQueues mirrors the queue-cleanup leg of
// ArenaTeam::DelMember (ArenaTeam.cpp:316-352): the member loop drops queued
// (not invited — IsInvitedToBGInstanceGUID, Go's entry.InstanceID == 0
// convention) arena queue entries of this team's type for every online member
// sharing the removed player's group, each answered with a STATUS_NONE
// battlefield-status packet. A null C++ group — the removed player is offline
// or groupless — clears nothing, so groupID 0 with clearAll unset is a no-op;
// clearAll selects the union of the per-member DelMember legs that
// ArenaTeam::Disband runs (ArenaTeam.cpp:374-383).
func (s *session) clearArenaTeamGroupQueues(ctx context.Context, cdb *sql.DB, teamID uint32, arenaType uint8, groupID uint64, clearAll bool) {
	if cdb == nil {
		return
	}
	if !clearAll && groupID == 0 {
		return
	}
	rows, err := cdb.QueryContext(ctx, "SELECT guid FROM arena_team_member WHERE arenaTeamId = ?", teamID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var mGUID int64
		if rows.Scan(&mGUID) != nil {
			continue
		}
		ms := s.server.findSessionByGUID(uint64(mGUID))
		if ms == nil || ms.groupID == 0 {
			continue
		}
		if !clearAll && ms.groupID != groupID {
			continue
		}
		for i := range ms.bgQueues {
			e := &ms.bgQueues[i]
			if e.Active && e.IsArena && e.ArenaType == arenaType && e.InstanceID == 0 {
				ms.bgQueues[i] = bgQueueEntry{}
				ms.sendBattlefieldStatus(uint8(i))
			}
		}
	}
}

// arenaTeamQueueLocked reports whether the session holds an invited arena
// queue entry of the given arena type (BattlegroundMgr::BGQueueTypeId
// (BATTLEGROUND_AA, type) + GetPlayerGroupInfoData IsInvitedToBGInstanceGUID).
// Go's invited ⇔ entry.InstanceID != 0 convention comes from the port arm.
func (s *session) arenaTeamQueueLocked(arenaType uint8) bool {
	for i := range s.bgQueues {
		e := &s.bgQueues[i]
		if e.Active && e.IsArena && e.ArenaType == arenaType && e.InstanceID != 0 {
			return true
		}
	}
	return false
}

// arenaTeamIsFighting mirrors ArenaTeam::IsFighting (ArenaTeam.cpp:973): any
// team member on a battle-arena map. Go keeps no live-map model; an online
// member session with an active arena queue entry past wait-queue is the
// port-arm's established proxy for being inside the arena.
func arenaTeamIsFighting(ctx context.Context, srv interface {
	findSessionByGUID(guid uint64) *session
}, cdb *sql.DB, teamID uint32) bool {
	rows, err := cdb.QueryContext(ctx, "SELECT guid FROM arena_team_member WHERE arenaTeamId = ?", teamID)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var mGUID int64
		if rows.Scan(&mGUID) != nil {
			continue
		}
		ms := srv.findSessionByGUID(uint64(mGUID))
		if ms == nil {
			continue
		}
		for i := range ms.bgQueues {
			e := &ms.bgQueues[i]
			if e.Active && e.IsArena && e.Status == BGStatusInProgress {
				return true
			}
		}
	}
	return false
}
