package world

import (
	"context"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Instance-validity homebind subsystem.
//
// C++ owners:
//   - Player::UpdateHomebindTime (Player.cpp:22106-22147): while the player's
//     instance is invalid a 60s SMSG_RAID_GROUP_ONLY countdown runs, ending in
//     RepopAtGraveyard; regaining validity hides the reminder (0,0).
//   - Group::_homebindIfInstance (Group.cpp:2387-2391): group removal (and
//     disband) inside a dungeon map marks the player's instance invalid.
//   - Group::AddMember (Group.cpp:451): re-adding a player recomputes validity
//     via Player::CheckInstanceValidity.
//   - Player::CheckInstanceValidity (Player.cpp:19370-19418): GM/dungeon/
//     raid-group/group-bind/other-players arms.
//   - Player::LoadFromDB (Player.cpp:17831-17835): validity is rechecked once
//     the login map position is determined.
//   - WorldSession::LogoutPlayer (WorldSession.cpp:540-542): a player whose
//     instance is invalid is teleported to their homebind on logout.
//   - MovementHandler (MovementHandler.cpp:69-70): leaving the instance
//     restores validity on the next movement packet.
//
// session.instanceValid mirrors Player::m_InstanceValid (Player.h, init true at
// Player.cpp:324); session.homebindTimerMs mirrors Player::m_HomebindTimer.

const homebindTimerDurationMs = 60000

// sessionIsGameMaster mirrors the IsGameMaster arms in CheckInstanceValidity /
// UpdateHomebindTime via the drowning.go:86 GM test.
func sessionIsGameMaster(s *session) bool {
	if s == nil || s.player == nil {
		return false
	}
	return (s.player.ExtraFlags&playerExtraGMOn != 0) || (s.player.PlayerFlags&playerFlagGM != 0) || s.security > 0
}

// sessionIsGameMasterOn is the narrow Player::IsGameMaster (Player.h:959:
// PLAYER_EXTRA_GM_ON only) for the homebind/validity arms. The wide helper
// above also exempts privileged accounts with GM mode off; C++ gives those
// players the homebind timer, so the homebind paths test GM mode alone.
func sessionIsGameMasterOn(s *session) bool {
	if s == nil || s.player == nil {
		return false
	}
	return s.player.ExtraFlags&playerExtraGMOn != 0
}

// sessionIsUber mirrors the caster-side PLAYER_FLAGS_UBER arm of
// WorldObject::IsValidAttackTarget (Object.cpp:2977): a player attacker
// carrying UBER cannot attack anything. No server code sets UBER (the
// CMSG_GM_UBERINVIS handler is Handle_NULL and SetGameMaster sets GM,
// not UBER), so the bit can only arrive via a stale characters row —
// but Go loads PlayerFlags from that row and neither codebase clears
// UBER at login, so the arm is live for such rows. It fires only in
// IsValidAttackTarget, never in IsValidAssistTarget, so it gates
// TARGET_CHECK_ENEMY selections only, never assist-family ones.
func sessionIsUber(s *session) bool {
	if s == nil || s.player == nil {
		return false
	}
	return s.player.PlayerFlags&playerFlagUber != 0
}

// sendRaidGroupOnly mirrors the two SMSG_RAID_GROUP_ONLY forms in
// UpdateHomebindTime: (remainingMs, 1) shows the countdown reminder,
// (0, 0) hides it.
func (s *session) sendRaidGroupOnly(remainingMs, flag uint32) {
	buf := protocol.NewBuffer(8)
	buf.WriteU32(remainingMs)
	buf.WriteU32(flag)
	_ = s.write(uint16(protocol.OpcodeSMSG_RAID_GROUP_ONLY), buf.Bytes(), true)
}

// updateHomebindTimers runs Player::UpdateHomebindTime for every connected
// player from the world tick (Player::Update, Player.cpp:1316).
func (s *Server) updateHomebindTimers(ctx context.Context, diff time.Duration) {
	if s == nil {
		return
	}
	diffMs := uint32(diff / time.Millisecond)
	if diffMs == 0 {
		diffMs = 1
	}
	s.sessionsMu.RLock()
	due := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess != nil && sess.playerLoaded && sess.player != nil {
			due = append(due, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range due {
		sess.updateHomebindTimer(ctx, diffMs)
	}
}

func (s *session) updateHomebindTimer(ctx context.Context, diffMs uint32) {
	// GMs never get the homebind timer; a regained-valid instance resets a
	// running timer and hides the reminder (Player.cpp:22108-22119).
	// The valid branch runs every tick, like C++ Player::Update calling
	// UpdateHomebindTime unconditionally — the pre-filter used to skip
	// valid sessions, so a regained-valid timer was never hidden or cleared.
	if s.instanceValid || sessionIsGameMasterOn(s) {
		if s.homebindTimerMs != 0 {
			s.homebindTimerMs = 0
			s.sendRaidGroupOnly(0, 0)
		}
		return
	}
	if s.homebindTimerMs > 0 {
		if diffMs >= s.homebindTimerMs {
			// teleport to nearest graveyard (Player.cpp:22126-22128);
			// the timer is NOT reset here — a failed repop re-fires
			// on the next tick, and a successful one is hidden by the
			// valid branch once the worldport ack restores validity.
			s.repopAtGraveyard(ctx)
		} else {
			s.homebindTimerMs -= diffMs
		}
		return
	}
	// instance is invalid, start homebind timer (Player.cpp:22131-22145)
	s.homebindTimerMs = homebindTimerDurationMs
	s.sendRaidGroupOnly(homebindTimerDurationMs, 1)
}

// homebindIfInstance mirrors Group::_homebindIfInstance: a player removed
// from (or disbanded out of) a group while inside a dungeon map is marked
// instance-invalid, which starts the homebind countdown.
func (s *Server) homebindIfInstance(target *session) {
	if s == nil || target == nil || target.player == nil {
		return
	}
	if sessionIsGameMasterOn(target) {
		return
	}
	if dungeonMapID(s, target.player.Map) {
		target.instanceValid = false
	}
}

// checkInstanceValidity mirrors Player::CheckInstanceValidity
// (Player.cpp:19370-19418).
func (s *session) checkInstanceValidity(ctx context.Context, g *groupState) bool {
	// game masters' instances are always valid
	if sessionIsGameMasterOn(s) {
		return true
	}
	// non-instances are always valid
	mapID := s.player.Map
	if !dungeonMapID(s.server, mapID) {
		return true
	}
	isRaid := raidMapID(s.server, mapID)
	difficulty := s.player.DungeonDifficulty
	if isRaid {
		difficulty = s.player.RaidDifficulty
		// raid instances require the player to be in a raid group to be valid
		// (the CONFIG_INSTANCE_IGNORE_RAID config has no Go twin)
		if g == nil || !g.IsRaid {
			return false
		}
	}
	instanceID := s.player.InstanceID
	if g != nil {
		// check if player's group is bound to this instance
		boundID, ok := s.groupBoundInstanceID(ctx, g.DBID, mapID, difficulty)
		if !ok || boundID != instanceID {
			return false
		}
		// ignore players that currently have a homebind timer active; anyone
		// else in this instance copy outside this group invalidates
		return !s.otherPlayerInInstance(g, false)
	}
	// instance is invalid if we are not grouped and there are other players
	// (GetPlayersCountExceptGMs: every non-GM player counts, including one
	// with a homebind timer active — unlike the grouped arm above, which
	// skips !m_InstanceValid players).
	if s.otherPlayerInInstance(nil, true) {
		return false
	}
	// check if the player is bound to this instance
	boundID, ok := s.playerBoundInstanceID(ctx, mapID, difficulty)
	return ok && boundID == instanceID
}

// otherPlayerInInstance mirrors the map player-list arms of
// CheckInstanceValidity: any other non-GM player in the same map instance
// copy, optionally restricted to a different group than g. The grouped arm
// ignores players with a homebind timer active (!m_InstanceValid,
// Player.cpp:19400-19408); the ungrouped arm counts every non-GM player
// (GetPlayersCountExceptGMs, Player.cpp:19413-19414), so ignoreValidity
// selects which arm is modeled.
func (s *session) otherPlayerInInstance(g *groupState, ignoreValidity bool) bool {
	key := s.worldInstance.Load()
	s.server.sessionsMu.RLock()
	defer s.server.sessionsMu.RUnlock()
	for sess := range s.server.sessions {
		if sess == s || sess == nil || !sess.playerLoaded || sess.player == nil {
			continue
		}
		if sessionIsGameMasterOn(sess) || (!ignoreValidity && !sess.instanceValid) {
			continue
		}
		if sess.worldInstance.Load() != key {
			continue
		}
		if g == nil || sess.groupID != g.ID {
			return true
		}
	}
	return false
}

// groupBoundInstanceID mirrors Group::GetBoundInstance(difficulty, mapId) for
// the group-bind arm of CheckInstanceValidity (group_instance JOIN instance).
// Group::GetBoundInstance (Group.cpp:2322-2332) downscales the difficulty
// first via GetDownscaledMapDifficultyData, like Player::GetBoundInstance;
// a map with no difficulty row at all has no bind.
func (s *session) groupBoundInstanceID(ctx context.Context, dbGroupID uint32, mapID uint32, difficulty uint8) (uint32, bool) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || dbGroupID == 0 {
		return 0, false
	}
	lookupDifficulty := uint32(difficulty)
	if s.server.Data != nil {
		if _, downscaled, found, diffErr := s.server.Data.DownscaledMapDifficulty(mapID, uint32(difficulty)); diffErr == nil {
			if !found {
				return 0, false
			}
			lookupDifficulty = downscaled
		}
	}
	var id int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT i.id FROM group_instance AS gi JOIN instance AS i ON i.id = gi.instance WHERE gi.guid = ? AND i.map = ? AND i.difficulty = ? LIMIT 1`, dbGroupID, mapID, lookupDifficulty).Scan(&id)
	if err != nil {
		return 0, false
	}
	return uint32(id), true
}

// playerBoundInstanceID mirrors Player::GetBoundInstance(map, difficulty)
// (findInstanceBind in spells.go scans loaded rows; the DB form here matches
// the map_admission.go:363 bind lookup).
func (s *session) playerBoundInstanceID(ctx context.Context, mapID uint32, difficulty uint8) (uint32, bool) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0, false
	}
	var id int64
	// Player::GetBoundInstance (Player.cpp:19067-19079) with withExpired=false
	// (the ungrouped CheckInstanceValidity arm) only counts a bind whose
	// extendState is set. GetDownscaledMapDifficultyData (:19069, via
	// DBCStores.cpp:808-830) mutates the local difficulty first, so the bind
	// is looked up under the downscaled difficulty; a map with no difficulty
	// row at all has no bind.
	lookupDifficulty := uint32(difficulty)
	if s.server.Data != nil {
		if _, downscaled, found, diffErr := s.server.Data.DownscaledMapDifficulty(mapID, uint32(difficulty)); diffErr == nil {
			if !found {
				return 0, false
			}
			lookupDifficulty = downscaled
		}
	}
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT i.id FROM character_instance AS ci JOIN instance AS i ON i.id = ci.instance WHERE ci.guid = ? AND i.map = ? AND i.difficulty = ? AND ci.extendState <> 0 LIMIT 1`, s.playerGUID, mapID, lookupDifficulty).Scan(&id)
	if err != nil {
		return 0, false
	}
	return uint32(id), true
}

// instanceLoginGameMasterException mirrors
// Player::IsInstanceLoginGameMasterException (Player.cpp:19359-19366): a GM
// keeps a technically invalid instance on login. CanBeGameMaster is
// HasPermission(RBAC_PERM_COMMAND_GM) (Player.cpp:2499-2502), bridged by
// commandAllowed — a plain security>0 test would also exempt moderators,
// who hold no GM command permission.
func (s *session) instanceLoginGameMasterException(ctx context.Context) bool {
	if s != nil && s.commandAllowed(ctx, permissionCommandGM) {
		s.sendSystemMessage("You are a game master, instance login restrictions do not apply.")
		return true
	}
	return false
}
