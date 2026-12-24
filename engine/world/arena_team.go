package world

import (
	"context"
	"unicode/utf8"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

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

// Arena team event codes (ArenaTeam.h:62, ArenaTeamEvents).
const (
	arenaTeamEventJoinSS           = 3
	arenaTeamEventLeaveSS          = 4
	arenaTeamEventRemoveSSS        = 5
	arenaTeamEventLeaderChangedSSS = 7
)

// arenaTeamSlotByType is ArenaTeam::GetSlotByType (ArenaTeam.cpp:599).
func arenaTeamSlotByType(teamType uint32) uint32 {
	switch teamType {
	case ArenaTeamType2v2:
		return 0
	case ArenaTeamType3v3:
		return 1
	case ArenaTeamType5v5:
		return 2
	}
	return 0xFF
}

// arenaTeamRequest reads the team id every arena team packet starts with and finds the team.
func (s *session) arenaTeamRequest(payload []byte) (*protocol.Buffer, uint32, *arenaTeam) {
	if !s.playerLoaded || s.player == nil || s.server.arenaTeams == nil {
		return nil, 0, nil
	}
	r := protocol.NewReader(payload)
	id, err := r.ReadU32()
	if err != nil {
		return nil, 0, nil
	}
	return r, id, s.server.arenaTeams.team(id)
}

func readPlayerName(r *protocol.Buffer) (string, bool) {
	name, err := r.ReadCString()
	if err != nil || name == "" || !utf8.ValidString(name) {
		return "", false
	}
	return normalizePlayerName(name), true
}

// arenaQueueInvited reports whether the player holds an unanswered invitation to an arena of this size.
func (s *session) arenaQueueInvited(teamType uint32) bool {
	slot := bgQueueSlotFor(s, bgQueueTypeID(battlegroundAA, uint8(teamType)))
	return slot >= 0 && s.bgQueues[slot].Status == BGStatusWaitJoin
}

// handleArenaTeamQuery is WorldSession::HandleArenaTeamQueryOpcode (ArenaTeamHandler.cpp:61).
func (s *session) handleArenaTeamQuery(_ context.Context, payload []byte) bool {
	_, _, team := s.arenaTeamRequest(payload)
	if team == nil {
		return true
	}
	buf := protocol.NewBuffer(64 + len(team.name))
	buf.WriteU32(team.id)
	buf.WriteCString(team.name)
	for _, value := range [6]uint32{team.teamType, team.backgroundColor, uint32(team.emblemStyle), team.emblemColor, uint32(team.borderStyle), team.borderColor} {
		buf.WriteU32(value)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_QUERY_RESPONSE), buf.Bytes(), true)
	_ = s.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_STATS), team.statsPacket(), true)
	return true
}

// handleArenaTeamRoster is WorldSession::HandleArenaTeamRosterOpcode with ArenaTeam::Roster (ArenaTeamHandler.cpp:75, ArenaTeam.cpp:432).
func (s *session) handleArenaTeamRoster(_ context.Context, payload []byte) bool {
	_, _, team := s.arenaTeamRequest(payload)
	if team == nil {
		return true
	}
	buf := protocol.NewBuffer(13 + len(team.members)*60)
	buf.WriteU32(team.id)
	buf.WriteU8(0)
	buf.WriteU32(uint32(len(team.members)))
	buf.WriteU32(team.teamType)
	for _, member := range team.members {
		online, level, rank := uint8(0), uint8(0), uint32(1)
		if sess := s.server.findSessionByGUID(member.guid); sess != nil && sess.player != nil {
			online, level = 1, sess.player.Level
		}
		if member.guid == team.captain {
			rank = 0
		}
		buf.WriteU64(member.guid)
		buf.WriteU8(online)
		buf.WriteCString(member.name)
		buf.WriteU32(rank)
		buf.WriteU8(level)
		buf.WriteU8(member.class)
		for _, value := range [5]uint32{member.weekGames, member.weekWins, member.seasonGames, member.seasonWins, member.personalRating} {
			buf.WriteU32(value)
		}
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_ROSTER), buf.Bytes(), true)
	return true
}

// sendArenaTeamCommandResult is WorldSession::SendArenaTeamCommandResult (ArenaTeamHandler.cpp:404).
func (s *session) sendArenaTeamCommandResult(teamAction uint32, team, player string, errorID uint32) {
	buf := protocol.NewBuffer(12 + len(team) + len(player))
	buf.WriteU32(teamAction)
	buf.WriteCString(team)
	buf.WriteCString(player)
	buf.WriteU32(errorID)
	_ = s.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_COMMAND_RESULT), buf.Bytes(), true)
}

// handleArenaTeamInvite is WorldSession::HandleArenaTeamInviteOpcode (ArenaTeamHandler.cpp:87).
func (s *session) handleArenaTeamInvite(ctx context.Context, payload []byte) bool {
	r, id, team := s.arenaTeamRequest(payload)
	if r == nil {
		return true
	}
	name, err := r.ReadCString()
	if err != nil || !utf8.ValidString(name) {
		return true
	}
	var target *session
	if name != "" {
		name = normalizePlayerName(name)
		target = s.server.findSessionByName(name)
	}
	if target == nil || target.player == nil || !target.worldReady.Load() {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", name, arenaTeamPlayerNotFoundS)
		return true
	}
	teams, maxLevel := s.server.arenaTeams, s.server.Config.MaxPlayerLevel
	if maxLevel == 0 {
		maxLevel = 80
	}
	switch {
	case uint32(target.player.Level) < maxLevel:
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", target.player.Name, arenaTeamTargetTooLowS)
		return true
	case team == nil:
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamPlayerNotInTeam)
		return true
	case teams.teamIDOf(s.playerGUID, team.teamType) != id:
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamPermissions)
		return true
	}
	var ignored int64
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_social WHERE guid = ? AND friend = ? AND flags & 2 != 0", target.playerGUID, s.playerGUID).Scan(&ignored)
	switch {
	case ignored > 0:
	case !s.server.Config.AllowTwoSideInteractionGuild && sessionTeam(target) != sessionTeam(s):
		s.sendArenaTeamCommandResult(arenaTeamInviteSS, "", "", arenaTeamNotAllied)
	case teams.teamIDOf(target.playerGUID, team.teamType) != 0:
		s.sendArenaTeamCommandResult(arenaTeamInviteSS, "", target.player.Name, alreadyInArenaTeamS)
	case target.arenaTeamInvited != 0:
		s.sendArenaTeamCommandResult(arenaTeamInviteSS, "", target.player.Name, alreadyInvitedToArenaTeamS)
	case uint32(len(team.members)) >= team.teamType*2:
		s.sendArenaTeamCommandResult(arenaTeamCreateS, team.name, "", arenaTeamTooManyMembersS)
	default:
		target.arenaTeamInvited = id
		buf := protocol.NewBuffer(len(s.player.Name) + len(team.name) + 2)
		buf.WriteCString(s.player.Name)
		buf.WriteCString(team.name)
		_ = target.write(uint16(protocol.OpcodeSMSG_ARENA_TEAM_INVITE), buf.Bytes(), true)
	}
	return true
}

// handleArenaTeamAccept is WorldSession::HandleArenaTeamAcceptOpcode (ArenaTeamHandler.cpp:170).
func (s *session) handleArenaTeamAccept(ctx context.Context, _ []byte) bool {
	if !s.playerLoaded || s.player == nil || s.server.arenaTeams == nil {
		return true
	}
	teams := s.server.arenaTeams
	team := teams.team(s.arenaTeamInvited)
	switch {
	case team == nil:
	case teams.teamIDOf(s.playerGUID, team.teamType) != 0:
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", alreadyInArenaTeam)
	case !s.server.Config.AllowTwoSideInteractionGuild && s.server.characterTeam(ctx, team.captain) != sessionTeam(s):
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamNotAllied)
	case !teams.addMember(ctx, team.id, s.playerGUID):
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamInternal)
	default:
		teams.broadcastEvent(team.id, arenaTeamEventJoinSS, s.playerGUID, s.player.Name, team.name)
	}
	return true
}

// characterTeam is CharacterCache::GetCharacterTeamByGuid (CharacterCache.cpp:219).
func (s *Server) characterTeam(ctx context.Context, guid uint64) uint32 {
	var race uint8
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		race = sess.player.Race
	} else if s.CharactersStore == nil || s.CharactersStore.DB == nil || s.CharactersStore.DB.QueryRowContext(ctx, "SELECT race FROM characters WHERE guid = ?", guid).Scan(&race) != nil {
		return 0
	}
	return bgTeams[teamForRace(race)]
}

// handleArenaTeamDecline is WorldSession::HandleArenaTeamDeclineOpcode (ArenaTeamHandler.cpp:205).
func (s *session) handleArenaTeamDecline(_ context.Context, _ []byte) bool {
	s.arenaTeamInvited = 0
	return true
}

// handleArenaTeamLeave is WorldSession::HandleArenaTeamLeaveOpcode (ArenaTeamHandler.cpp:213).
func (s *session) handleArenaTeamLeave(ctx context.Context, payload []byte) bool {
	_, id, team := s.arenaTeamRequest(payload)
	if team == nil {
		return true
	}
	teams, captain := s.server.arenaTeams, team.captain == s.playerGUID
	switch {
	case s.inArena():
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamInternal)
	case captain && len(team.members) > 1:
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamLeaderLeaveS)
	case s.arenaQueueInvited(team.teamType):
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamsLocked)
	case captain:
		teams.disband(ctx, id)
	default:
		teams.delMember(ctx, id, s.playerGUID, true)
		teams.broadcastEvent(id, arenaTeamEventLeaveSS, s.playerGUID, s.player.Name, team.name)
		s.sendArenaTeamCommandResult(arenaTeamQuitS, team.name, "", 0)
	}
	return true
}

// handleArenaTeamDisband is WorldSession::HandleArenaTeamDisbandOpcode (ArenaTeamHandler.cpp:264).
func (s *session) handleArenaTeamDisband(ctx context.Context, payload []byte) bool {
	_, id, team := s.arenaTeamRequest(payload)
	if team != nil && team.captain == s.playerGUID && !s.arenaQueueInvited(team.teamType) && !s.server.arenaTeams.isFighting(team) {
		s.server.arenaTeams.disband(ctx, id)
	}
	return true
}

// arenaTeamCaptainRequest is the part the remove and leader requests share: the sender must lead the team and the named member must exist.
func (s *session) arenaTeamCaptainRequest(payload []byte) (*arenaTeam, *arenaTeamMember, string) {
	r, _, team := s.arenaTeamRequest(payload)
	if team == nil {
		return nil, nil, ""
	}
	if team.captain != s.playerGUID {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", "", arenaTeamPermissions)
		return nil, nil, ""
	}
	name, ok := readPlayerName(r)
	if !ok {
		return nil, nil, ""
	}
	member := team.memberByName(name)
	if member == nil {
		s.sendArenaTeamCommandResult(arenaTeamCreateS, "", name, arenaTeamPlayerNotFoundS)
	}
	return team, member, name
}

// handleArenaTeamRemove is WorldSession::HandleArenaTeamRemoveOpcode (ArenaTeamHandler.cpp:300).
func (s *session) handleArenaTeamRemove(ctx context.Context, payload []byte) bool {
	team, member, name := s.arenaTeamCaptainRequest(payload)
	if member == nil {
		return true
	}
	teams := s.server.arenaTeams
	switch {
	case team.captain == member.guid:
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamLeaderLeaveS)
	case s.arenaQueueInvited(team.teamType):
		s.sendArenaTeamCommandResult(arenaTeamQuitS, "", "", arenaTeamsLocked)
	case !teams.isFighting(team):
		teams.delMember(ctx, team.id, member.guid, true)
		teams.broadcastEvent(team.id, arenaTeamEventRemoveSSS, 0, name, team.name, s.player.Name)
	}
	return true
}

// handleArenaTeamLeader is WorldSession::HandleArenaTeamLeaderOpcode (ArenaTeamHandler.cpp:361).
func (s *session) handleArenaTeamLeader(ctx context.Context, payload []byte) bool {
	team, member, name := s.arenaTeamCaptainRequest(payload)
	if member == nil || team.captain == member.guid {
		return true
	}
	s.server.arenaTeams.setCaptain(ctx, team.id, member.guid)
	s.server.arenaTeams.broadcastEvent(team.id, arenaTeamEventLeaderChangedSSS, 0, s.player.Name, name, team.name)
	return true
}
