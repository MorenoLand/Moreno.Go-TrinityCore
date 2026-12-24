package world

import (
	"context"
	"strings"
)

// Arena command texts (Language.h:795-808).
const (
	langArenaBadValue          = uint32(115)
	langArenaErrorNotFound     = uint32(857)
	langArenaErrorNameExists   = uint32(858)
	langArenaErrorSize         = uint32(859)
	langArenaErrorCombat       = uint32(860)
	langArenaErrorNameNotFound = uint32(861)
	langArenaErrorNotMember    = uint32(862)
	langArenaErrorCaptain      = uint32(863)
	langArenaCreate            = uint32(864)
	langArenaDisband           = uint32(865)
	langArenaRename            = uint32(866)
	langArenaCaptain           = uint32(867)
	langArenaInfoHeader        = uint32(868)
	langArenaInfoMembers       = uint32(869)
	langArenaLookup            = uint32(870)
)

// arenaCommandTeam parses the team id of an arena command and reports a missing team.
func (s *session) arenaCommandTeam(ctx context.Context, token string) *arenaTeam {
	id, ok := parseCommandUint32(token)
	if !ok {
		s.sendSysMessage("Invalid team ID.")
		return nil
	}
	team := s.server.arenaTeams.team(id)
	if team == nil {
		s.sendSysString(ctx, langArenaErrorNotFound, id)
	}
	return team
}

// arenaCommandPlayer is the optional player argument: a name or guid, otherwise the target or the player itself.
func (s *session) arenaCommandPlayer(ctx context.Context, token string) (guid uint64, name string, ok bool) {
	db := s.arenaCharactersDB()
	if db == nil {
		return 0, "", false
	}
	if token == "" {
		return s.arenaTargetOrSelf(ctx, db)
	}
	if guid, name, ok = s.resolveArenaCaptain(ctx, db, token); !ok {
		s.sendSysMessage("Character not found.")
	}
	return guid, name, ok
}

// handleCmdArenaDisband is HandleArenaDisbandCommand (cs_arena.cpp:91).
func (s *session) handleCmdArenaDisband(ctx context.Context, args []string) bool {
	if len(args) != 1 {
		return false
	}
	team := s.arenaCommandTeam(ctx, args[0])
	if team == nil {
		return true
	}
	if s.server.arenaTeams.isFighting(team) {
		s.sendSysString(ctx, langArenaErrorCombat)
		return true
	}
	s.server.arenaTeams.disband(ctx, team.id)
	s.sendSysString(ctx, langArenaDisband, team.name, team.id)
	return true
}

// handleCmdArenaRename is HandleArenaRenameCommand (cs_arena.cpp:117).
func (s *session) handleCmdArenaRename(ctx context.Context, args []string) bool {
	tokens := splitQuotedArgs(args)
	if len(tokens) != 2 {
		return false
	}
	oldName, newName := unquoteCommandToken(tokens[0]), unquoteCommandToken(tokens[1])
	teams := s.server.arenaTeams
	team := teams.teamByName(oldName)
	switch {
	case team == nil:
		s.sendSysString(ctx, langArenaErrorNameNotFound, oldName)
	case teams.teamByName(newName) != nil:
		s.sendSysString(ctx, langArenaErrorNameExists, newName)
	case teams.isFighting(team):
		s.sendSysString(ctx, langArenaErrorCombat)
	case !teams.setName(ctx, team.id, newName):
		s.sendSysString(ctx, langArenaBadValue)
	default:
		s.sendSysString(ctx, langArenaRename, team.id, oldName, newName)
	}
	return true
}

// handleCmdArenaCaptain is HandleArenaCaptainCommand (cs_arena.cpp:156).
func (s *session) handleCmdArenaCaptain(ctx context.Context, args []string) bool {
	if len(args) < 1 || len(args) > 2 {
		return false
	}
	team := s.arenaCommandTeam(ctx, args[0])
	if team == nil {
		return true
	}
	if s.server.arenaTeams.isFighting(team) {
		s.sendSysString(ctx, langArenaErrorCombat)
		return true
	}
	token := ""
	if len(args) == 2 {
		token = args[1]
	}
	guid, name, ok := s.arenaCommandPlayer(ctx, token)
	switch {
	case !ok:
		return token != ""
	case team.member(guid) == nil:
		s.sendSysString(ctx, langArenaErrorNotMember, name, team.name)
	case team.captain == guid:
		s.sendSysString(ctx, langArenaErrorCaptain, name, team.name)
	default:
		captain, _ := s.server.arenaTeams.characterNameClass(ctx, team.captain)
		if captain == "" {
			captain = "<unknown>"
		}
		s.server.arenaTeams.setCaptain(ctx, team.id, guid)
		s.sendSysString(ctx, langArenaCaptain, team.name, team.id, captain, name)
	}
	return true
}

// handleCmdArenaInfo is HandleArenaInfoCommand (cs_arena.cpp:206).
func (s *session) handleCmdArenaInfo(ctx context.Context, args []string) bool {
	if len(args) != 1 {
		return false
	}
	team := s.arenaCommandTeam(ctx, args[0])
	if team == nil {
		return true
	}
	s.sendSysString(ctx, langArenaInfoHeader, team.name, team.id, team.rating, team.teamType, team.teamType)
	for _, member := range team.members {
		mark := ""
		if member.guid == team.captain {
			mark = "- Captain"
		}
		s.sendSysString(ctx, langArenaInfoMembers, member.name, uint32(member.guid), member.personalRating, mark)
	}
	return true
}

// handleCmdArenaLookup is HandleArenaLookupCommand (cs_arena.cpp:224).
func (s *session) handleCmdArenaLookup(ctx context.Context, args []string) bool {
	needle, found := s.commandTail(args), false
	if strings.TrimSpace(needle) == "" {
		return false
	}
	for _, team := range s.server.arenaTeams.all() {
		if strings.Contains(strings.ToLower(team.name), strings.ToLower(needle)) {
			s.sendSysString(ctx, langArenaLookup, team.name, team.id, team.teamType, team.teamType)
			found = true
		}
	}
	if !found {
		s.sendSysString(ctx, langArenaErrorNameNotFound, needle)
	}
	return true
}

// handleCmdArenaCreate is HandleArenaCreateCommand (cs_arena.cpp:55).
func (s *session) handleCmdArenaCreate(ctx context.Context, args []string) bool {
	tokens := splitQuotedArgs(args)
	if len(tokens) < 2 || len(tokens) > 3 {
		return false
	}
	var guid uint64
	var captain string
	if len(tokens) == 3 {
		var ok bool
		if guid, captain, ok = s.arenaCommandPlayer(ctx, tokens[0]); !ok {
			return true
		}
		tokens = tokens[1:]
	}
	teamType, ok := parseArenaTeamType(tokens[1])
	if !ok {
		s.sendSysMessage("Invalid arena team type. Use 2, 3 or 5.")
		return true
	}
	name, teams := unquoteCommandToken(tokens[0]), s.server.arenaTeams
	if teams.teamByName(name) != nil {
		s.sendSysString(ctx, langArenaErrorNameExists, name)
		return true
	}
	if guid == 0 {
		if guid, captain, ok = s.arenaCommandPlayer(ctx, ""); !ok {
			return false
		}
	}
	if teams.teamIDOf(guid, teamType) != 0 {
		s.sendSysString(ctx, langArenaErrorSize, captain)
		return true
	}
	id := teams.create(ctx, guid, arenaTeam{name: name, teamType: teamType, backgroundColor: 4293102085, emblemStyle: 101, emblemColor: 4293253939, borderStyle: 4, borderColor: 4284049911})
	if id == 0 {
		s.sendSysString(ctx, langArenaBadValue)
		return true
	}
	s.sendSysString(ctx, langArenaCreate, name, id, teamType, uint32(guid))
	return true
}
