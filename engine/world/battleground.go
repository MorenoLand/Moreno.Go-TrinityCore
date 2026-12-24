package world

import (
	"context"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// handleBattlemasterHello processes CMSG_BATTLEMASTER_HELLO (0x2D7).
// Reference: WorldSession::HandleBattlemasterHelloOpcode (BattleGroundHandler.cpp:41).
func (s *session) handleBattlemasterHello(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// BattleGroundHandler.cpp:44: `recvData >> guid` reads eight raw bytes (ObjectGuid.cpp:76).
	r := protocol.NewReader(payload)
	bmGUID, err := r.ReadU64()
	if err != nil {
		return true
	}

	// WorldSession::HandleBattlemasterHelloOpcode (BattleGroundHandler.cpp:41-45): the
	// creature must be interactable with UNIT_NPC_FLAG_BATTLEMASTER, or the hello is ignored.
	if !s.canInteractWithNPC(ctx, bmGUID, uint64(unitNPCFlagBattlemaster)) {
		return true
	}

	// BattleGroundHandler.cpp:47-48: the battlemaster pauses its movement and
	// re-bases its home position on hello.
	s.pauseCreatureMotionForHello(bmGUID)

	// BattleGroundHandler.cpp:47 — the battleground type is derived server-side from the
	// battlemaster's creature entry (BattlegroundMgr::GetBattleMasterBG: battlemaster_entry.entry
	// → bg_template), never from the client. The previous hardcoded bgTypeId 1 was Go-original.
	bgTypeID := s.battlemasterBGType(ctx, uint32(bmGUID>>24)&0x00FFFFFF)
	if bgTypeID == battlegroundTypeNone {
		// == GetBattleMasterBG returning BATTLEGROUND_TYPE_NONE: the level gate below denies it
		// (GetBattlegroundTemplate null), so the list is never sent.
		return true
	}

	// Player::GetBGAccessByLevel (Player.cpp:23656-23672): a missing battleground_template row
	// (== GetBattlegroundTemplate null) or a level outside [MinLvl, MaxLvl] answers with
	// SendNotification(LANG_YOUR_BG_LEVEL_REQ_ERROR) and no list. trinity_string 715 is not
	// seeded in this repo's world.sql, so the arm returns without the message — the same
	// documented delta class as the arena unit's LANG_ARENA_DISABLED.
	if !s.bgAccessByLevel(ctx, bgTypeID) {
		return true
	}

	return s.sendBattlefieldList(bmGUID, 0, bgTypeID)
}

// battlegroundTypeNone mirrors BATTLEGROUND_TYPE_NONE (SharedDefines.h:3509).
const battlegroundTypeNone = uint32(0)

// Battleground desertion types (Battleground.h:52-56), recorded by
// CHAR_INS_DESERTER_TRACK into battleground_deserters.
const (
	bgDesertionTypeLeaveBG      uint8 = 0 // player leaves the BG
	bgDesertionTypeOffline      uint8 = 1 // player is kicked from BG because offline
	bgDesertionTypeLeaveQueue   uint8 = 2 // player is invited to join and refuses to do it
	bgDesertionTypeNoEnter      uint8 = 3 // player is invited to join and does nothing (time expires)
	bgDesertionTypeInviteLogout uint8 = 4 // player is invited to join and logs out
)

// trackBGDeserter records a battleground desertion row — the Go form of
// CHAR_INS_DESERTER_TRACK ("INSERT INTO battleground_deserters (guid, type,
// datetime) VALUES (?, ?, NOW())", CharacterDatabase.cpp:596). It fires only
// when Battleground.TrackDeserters.Enable is set; the C++ default is false
// (World.cpp:1193), so this stays silent unless the operator opts in.
func (s *session) trackBGDeserter(ctx context.Context, desertionType uint8) {
	if s == nil || s.server == nil {
		return
	}
	s.server.trackBGDeserterByGUID(ctx, s.playerGUID, desertionType)
}

// trackBGDeserterByGUID is the server-level form of trackBGDeserter for
// expiry paths with no live session: the _ProcessOfflineQueue deserter arm
// (Battleground.cpp:260-284) fires from the server tick, not a session.
func (s *Server) trackBGDeserterByGUID(ctx context.Context, guid uint64, desertionType uint8) {
	if s == nil || guid == 0 || !s.Config.BattlegroundTrackDeserters {
		return
	}
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	_, _ = s.CharactersStore.DB.ExecContext(ctx,
		"INSERT INTO battleground_deserters (guid, type, datetime) VALUES (?, ?, CURRENT_TIMESTAMP)",
		guid, desertionType)
}

// battlemasterBGType mirrors BattlegroundMgr::LoadBattleMastersEntry/GetBattleMasterBG
// (BattlegroundMgr.cpp:872-915, BattlegroundMgr.h:127-133): entry → bg_template from the
// battlemaster_entry table, validated against the BattlemasterList DBC (the loader skips rows
// whose bg_template has no DBC entry). Unknown entries map to BATTLEGROUND_TYPE_NONE.
func (s *session) battlemasterBGType(ctx context.Context, entry uint32) uint32 {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil {
		return battlegroundTypeNone
	}
	var bgTypeID uint32
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT bg_template FROM battlemaster_entry WHERE entry = ?`, entry).Scan(&bgTypeID); err != nil {
		return battlegroundTypeNone
	}
	file, fileErr := s.server.Data.File("BattlemasterList")
	if fileErr != nil {
		return battlegroundTypeNone
	}
	if _, found := file.Find(bgTypeID); !found {
		return battlegroundTypeNone
	}
	return bgTypeID
}

// bgAccessByLevel mirrors Player::GetBGAccessByLevel (Player.cpp:23656-23672): the player's
// level is capped at the max player level (DEFAULT_MAX_LEVEL in C++) and must fall inside the
// battleground_template row's [MinLvl, MaxLvl]; a missing row (== GetBattlegroundTemplate null)
// denies access.
func (s *session) bgAccessByLevel(ctx context.Context, bgTypeID uint32) bool {
	if s.server == nil || s.player == nil {
		return false
	}
	tmpl := s.server.bgTemplateForType(ctx, bgTypeID)
	if tmpl == nil {
		return false
	}
	maxLevel := s.server.Config.MaxPlayerLevel
	if maxLevel == 0 {
		maxLevel = 80
	}
	level := uint32(s.player.Level)
	if level > maxLevel {
		level = maxLevel
	}
	return level >= uint32(tmpl.minLevel) && level <= uint32(tmpl.maxLevel)
}

// handleBattlefieldList processes CMSG_BATTLEFIELD_LIST (0x23C).
// Reference: WorldSession::HandleBattlefieldListOpcode (BattleGroundHandler.cpp:338).
func (s *session) handleBattlefieldList(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 6 {
		return true
	}
	r := protocol.NewReader(payload)
	bgTypeID, err := r.ReadU32()
	if err != nil {
		return true
	}
	fromWhere, err := r.ReadU8()
	if err != nil {
		return true
	}
	// BattleGroundHandler.cpp:340-342: canGainXP is read (players with locked
	// XP have their own bg queue on retail) but never used downstream; a short
	// packet throws before the battlemaster lookup, so the read is still
	// error-checked — truncated packets answer nothing.
	if _, err := r.ReadU8(); err != nil {
		return true
	}

	// sBattlemasterListStore.LookupEntry(bgTypeId) (BattleGroundHandler.cpp:347):
	// an invalid bgTypeId is answered with silence.
	if s.server == nil || s.server.Data == nil {
		return true
	}
	file, fileErr := s.server.Data.File("BattlemasterList")
	if fileErr != nil {
		return true
	}
	if _, found := file.Find(bgTypeID); !found {
		return true
	}

	return s.sendBattlefieldList(0, fromWhere, bgTypeID)
}

func (s *session) sendBattlefieldList(bmGUID uint64, fromWhere uint8, bgTypeID uint32) bool {
	// Reference: BattlegroundMgr::BuildBattlegroundListPacket (BattlegroundMgr.cpp:638-659) —
	// the winner/loser reward kills come from the 6 Battleground.Reward* configs
	// (World.cpp:1445-1450: RewardWinnerHonorFirst=30, RewardWinnerHonorLast=15,
	// RewardWinnerArenaFirst=25, RewardWinnerArenaLast=0, RewardLoserHonorFirst=5,
	// RewardLoserHonorLast=5) selected on Player::GetRandomWinner, and the honor
	// rewards scale with the player's level via Trinity::Honor::hk_honor_at_level
	// (Formulas.h:34-44: ceil(level*1.55*kills)). The random-reward repeat block
	// re-writes the same computed values.
	var winHonor, winArena, lossHonor uint32
	if s != nil && s.server != nil && s.player != nil {
		cfg := &s.server.Config
		winnerKills := cfg.BGRewardWinnerHonorFirst
		winnerArena := cfg.BGRewardWinnerArenaFirst
		loserKills := cfg.BGRewardLoserHonorFirst
		if s.randomBGWinner {
			winnerKills = cfg.BGRewardWinnerHonorLast
			winnerArena = cfg.BGRewardWinnerArenaLast
			loserKills = cfg.BGRewardLoserHonorLast
		}
		winHonor = honorAtLevel(uint32(s.player.Level), float32(winnerKills))
		winArena = winnerArena
		lossHonor = honorAtLevel(uint32(s.player.Level), float32(loserKills))
	}
	buf := protocol.NewBuffer(64)
	buf.WriteU64(bmGUID)
	buf.WriteU8(fromWhere)
	buf.WriteU32(bgTypeID)
	buf.WriteU8(0) // unk
	buf.WriteU8(0) // unk
	if s.randomBGWinner {
		buf.WriteU8(1)
	} else {
		buf.WriteU8(0)
	}
	buf.WriteU32(winHonor)
	buf.WriteU32(winArena)
	buf.WriteU32(lossHonor)
	isRandom := bgTypeID == battlegroundRB
	if isRandom {
		buf.WriteU8(1)
	} else {
		buf.WriteU8(0)
	}
	if isRandom {
		if s.randomBGWinner {
			buf.WriteU8(1)
		} else {
			buf.WriteU8(0)
		}
		buf.WriteU32(winHonor)
		buf.WriteU32(winArena)
		buf.WriteU32(lossHonor)
	}
	// BattlegroundMgr::BuildBattlegroundListPacket (BattlegroundMgr.cpp:677-698):
	// arenas write a bare 0; battlegrounds write the claimed client ids for
	// the requester's bracket (m_ClientBattlegroundIds[type][bracket]) — the
	// same set the simulated pop claims into, so a popped instance appears
	// in the list exactly as a C++ CreateNewBattleground instance would
	// until its BG is deleted. Go never deletes (no BG lifecycle past the
	// invite dialog), so a row may outlive its pop — the recorded
	// never-release delta of the claim map, not a new one. The bracket key
	// is the same bgBracketIndex the pop claim uses, so list and claim
	// cannot drift apart.
	var listIDs []uint32
	if bgTypeID != battlegroundAA && s != nil && s.player != nil {
		if idx := bgBracketIndex(uint32(s.player.Level)); idx >= 0 {
			listIDs = s.server.bgClientInstanceIDs(bgTypeID, uint8(idx))
		}
	}
	buf.WriteU32(uint32(len(listIDs)))
	for _, id := range listIDs {
		buf.WriteU32(id)
	}
	return s.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_LIST), buf.Bytes(), true) == nil
}

// handleBattlemasterJoin processes CMSG_BATTLEMASTER_JOIN (0x2EE).
// Reference: WorldSession::HandleBattlemasterJoinOpcode (BattleGroundHandler.cpp:74).
func (s *session) handleBattlemasterJoin(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// BattleGroundHandler.cpp:83: `recvData >> guid` reads eight raw bytes (ObjectGuid.cpp:76).
	r := protocol.NewReader(payload)
	if _, err := r.ReadU64(); err != nil {
		return true
	}
	bgTypeID, err := r.ReadU32()
	if err != nil {
		return true
	}
	// BattleGroundHandler.cpp:85: instance id, 0 if First Available selected; it only picks the battleground of the status packet.
	instanceID, err := r.ReadU32()
	if err != nil {
		return true
	}
	joinAsGroup, err := r.ReadU8()
	if err != nil {
		return true
	}

	// sBattlemasterListStore.LookupEntry(bgTypeId_) (BattleGroundHandler.cpp:84-88):
	// an invalid bgTypeId is answered with silence (error log on the C++ side).
	if s.server == nil || s.server.Data == nil {
		return true
	}
	file, fileErr := s.server.Data.File("BattlemasterList")
	if fileErr != nil {
		return true
	}
	if _, found := file.Find(bgTypeID); !found {
		s.debug("invalid bgtype in battlemaster join", "account", s.accountName, "bg", bgTypeID)
		return true
	}

	// BattleGroundHandler.cpp:96-100 — DisableMgr::IsDisabledFor(DISABLE_TYPE_BATTLEGROUND, bgTypeId)
	// → PSendSysMessage(LANG_BG_DISABLED) + return.
	if s.battlegroundDisabled(ctx, bgTypeID) {
		s.sendSysString(ctx, langBGDisabled)
		return true
	}

	// BattleGroundHandler.cpp:104-105 — _player->InBattleground() → silent return.
	// Player::InBattleground is m_bgData.bgInstanceID != 0 (Player.h:1906), mirrored by
	// s.bgData.InstanceID (spells.go:2000 precedent); the gate covers both the solo and
	// the group arms since it sits before the joinAsGroup split.
	if s.bgData.InstanceID != 0 {
		return true
	}
	if bgQueueTypeID(bgTypeID, 0) != bgQueueNone {
		s.server.bgManager.post(func(ctx context.Context) { s.server.bgManager.join(ctx, s, bgTypeID, instanceID, joinAsGroup != 0) })
	}
	return true
}

// groupJoinBattlegroundTimedOut mirrors ERR_BATTLEGROUND_JOIN_TIMED_OUT
// (SharedDefines.h:3701 — "%s was unavailable to join the queue.").
const groupJoinBattlegroundTimedOut = int32(-11)

// groupJoinBattlegroundFailed mirrors ERR_BATTLEGROUND_JOIN_FAILED
// (SharedDefines.h:3702 — "Join as a group failed").
const groupJoinBattlegroundFailed = int32(-12)

// groupJoinBattlegroundLFGCantUse mirrors ERR_LFG_CANT_USE_BATTLEGROUND
// (SharedDefines.h:3703 — "You cannot queue for a battleground or arena while
// using the dungeon system.").
const groupJoinBattlegroundLFGCantUse = int32(-13)

// groupJoinBattlegroundNone mirrors ERR_BATTLEGROUND_NONE (SharedDefines.h:3691 —
// "not show anything"): the over-MaxGroupSize answer.
const groupJoinBattlegroundNone = int32(-1)

// groupJoinBattlegroundRangeIndex mirrors ERR_BATTLEGROUND_JOIN_RANGE_INDEX
// (SharedDefines.h:3700 — "Cannot join the queue unless all members of your
// party are in the same battleground level range.").
const groupJoinBattlegroundRangeIndex = int32(-10)

// bgBracketIndex mirrors the PvPDifficulty.dbc bracket lookup behind
// GetBattlegroundBracketByLevel: WotLK battlegrounds use the standard
// 10-level brackets 10-19 … 70-79 plus 80. A level outside every bracket
// (GetBattlegroundBracketByLevel returns null) yields -1.
func bgBracketIndex(level uint32) int {
	if level < 10 || level > 80 {
		return -1
	}
	return int((level - 1) / 10)
}

// battlemasterMaxGroupSize reads the BattlemasterList.dbc MaxGroupSize field
// (DBCStructure.h:303 — field 28) behind Group::CanJoinBattlegroundQueue's
// memberscount > bgEntry->MaxGroupSize arm (Group.cpp:2035-2037).
func battlemasterMaxGroupSize(srv *Server, bgTypeID uint32) (uint32, bool) {
	if srv == nil || srv.Data == nil {
		return 0, false
	}
	file, err := srv.Data.File("BattlemasterList")
	if err != nil {
		return 0, false
	}
	rec, found := file.Find(bgTypeID)
	if !found {
		return 0, false
	}
	size, err := rec.Uint32(28)
	if err != nil {
		return 0, false
	}
	return size, true
}

// sendGroupJoinBGResult mirrors BattlegroundMgr::BuildGroupJoinedBattlegroundPacket
// (BattlegroundMgr.cpp:239): SMSG_GROUP_JOINED_BATTLEGROUND carries int32(result); the u64
// arm fires only for ERR_BATTLEGROUND_JOIN_TIMED_OUT/JOIN_FAILED. The packet goes to every
// online group member, mirroring the C++ per-member SendDirectMessage fan-out.
func (s *session) sendGroupJoinBGResult(members []groupMember, result int32) {
	buf := protocol.NewBuffer(12)
	buf.WriteI32(result)
	if result == groupJoinBattlegroundTimedOut || result == groupJoinBattlegroundFailed {
		buf.WriteU64(0) // player guid — C++ writes a zero GUID here (BattlegroundMgr.cpp:244)
	}
	pkt := buf.Bytes()
	for _, m := range members {
		if member := s.server.findSessionByGUID(m.GUID); member != nil {
			_ = member.write(uint16(protocol.OpcodeSMSG_GROUP_JOINED_BATTLEGROUND), pkt, true)
		}
	}
}

// sendJoinedBGResult mirrors BattlegroundMgr::BuildGroupJoinedBattlegroundPacket
// (BattlegroundMgr.cpp:239-244) for a single session: SMSG_GROUP_JOINED_BATTLEGROUND
// carries int32(result), with the u64(0) arm only for ERR_BATTLEGROUND_JOIN_TIMED_OUT
// (-11) and ERR_BATTLEGROUND_JOIN_FAILED (-12).
func (s *session) sendJoinedBGResult(result int32) {
	buf := protocol.NewBuffer(12)
	buf.WriteI32(result)
	if result == groupJoinBattlegroundTimedOut || result == groupJoinBattlegroundFailed {
		buf.WriteU64(0)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_GROUP_JOINED_BATTLEGROUND), buf.Bytes(), true)
}

// inRandomBGQueue mirrors GetBattlegroundQueueIndex(BGQueueTypeId(BATTLEGROUND_RB, 0)) <
// PLAYER_MAX_BATTLEGROUND_QUEUES (BattleGroundHandler.cpp:149-156, Group.cpp:2081):
// the player holds an active random-battleground queue slot.
func (s *session) inRandomBGQueue() bool {
	for i := 0; i < len(s.bgQueues); i++ {
		if s.bgQueues[i].Active && !s.bgQueues[i].IsArena && s.bgQueues[i].BgTypeID == battlegroundRB {
			return true
		}
	}
	return false
}

// inNonArenaBGQueue mirrors Player::InBattlegroundQueue(true) (Player.h:1912 — the true
// arm ignores arenas): the player holds any active non-arena battleground queue slot.
func (s *session) inNonArenaBGQueue() bool {
	for i := 0; i < len(s.bgQueues); i++ {
		if s.bgQueues[i].Active && !s.bgQueues[i].IsArena {
			return true
		}
	}
	return false
}

// memberFreeBGQueueIndex mirrors Player::HasFreeBattlegroundQueueId: the first inactive
// queue slot of the member, -1 when the member is queued for the maximum.
func memberFreeBGQueueIndex(member *session) int {
	for i := 0; i < len(member.bgQueues); i++ {
		if !member.bgQueues[i].Active {
			return i
		}
	}
	return -1
}

// battlegroundAA mirrors BATTLEGROUND_AA (SharedDefines.h:3515 — BattlemasterList.dbc index 6, All Arenas).
const battlegroundAA = uint32(6)

// battlegroundRB mirrors BATTLEGROUND_RB (SharedDefines.h:3522 — BattlemasterList.dbc index 32,
// Random Battleground): Player::CanJoinToBattleground keys the RBAC permission on it
// (Player.cpp:22503) and the join handlers exclude random/non-random queue mixing on it.
const battlegroundRB = uint32(32)

// groupJoinInRandomBG mirrors ERR_IN_RANDOM_BG (SharedDefines.h:3704 — "Can't do that while
// in a Random Battleground queue.").
const groupJoinInRandomBG = int32(-14)

// groupJoinInNonRandomBG mirrors ERR_IN_NON_RANDOM_BG (SharedDefines.h:3705 — "Can't queue for
// Random Battleground while in another Battleground queue.").
const groupJoinInNonRandomBG = int32(-15)

// battlegroundDisabled mirrors DisableMgr::IsDisabledFor(DISABLE_TYPE_BATTLEGROUND, entry)
// (DisableMgr.cpp:401-405): for battlegrounds, mere presence of the row in the disables table
// disables it. Same shape as questDisabled (commands_quest.go:78).
func (s *session) battlegroundDisabled(ctx context.Context, entry uint32) bool {
	db := s.server.WorldStore.DB
	if db == nil {
		return false
	}
	var one int
	return db.QueryRowContext(ctx, "SELECT 1 FROM disables WHERE sourceType = ? AND entry = ?", disableTypeBattleground, entry).Scan(&one) == nil
}

// handleBattlemasterJoinArena processes CMSG_BATTLEMASTER_JOIN_ARENA (0x358).
// Reference: WorldSession::HandleBattlemasterJoinArena (BattleGroundHandler.cpp:610).
func (s *session) handleBattlemasterJoinArena(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// BattleGroundHandler.cpp:620: `recvData >> guid` reads eight raw bytes (ObjectGuid.cpp:76).
	r := protocol.NewReader(payload)
	guid, err := r.ReadU64()
	if err != nil {
		return true
	}
	arenaSlot, err := r.ReadU8()
	if err != nil {
		return true
	}
	asGroup, err := r.ReadU8()
	if err != nil {
		return true
	}
	isRated, err := r.ReadU8()
	if err != nil {
		return true
	}

	// BattleGroundHandler.cpp:618-619 — ignore if already in a battleground
	// (the "or BG queue" half of the comment is the queue checks below; the code
	// gates only InBattleground). Player::InBattleground is m_bgData.bgInstanceID != 0
	// (Player.h:1906), mirrored by s.bgData.InstanceID (spells.go:2000 precedent).
	if s.bgData.InstanceID != 0 {
		return true
	}

	// BattleGroundHandler.cpp:621-623 — GetNPCIfCanInteractWith(guid,
	// UNIT_NPC_FLAG_BATTLEMASTER) miss → silent return.
	if !s.canInteractWithNPC(ctx, guid, uint64(unitNPCFlagBattlemaster)) {
		return true
	}

	arenaType := uint8(2)
	switch arenaSlot {
	case 0:
		arenaType = 2
	case 1:
		arenaType = 3
	case 2:
		arenaType = 5
	default:
		// BattleGroundHandler.cpp:646-647 — unknown arena slot: error log + silent return.
		s.debug("unknown arena slot in join arena", "account", s.accountName, "slot", arenaSlot)
		return true
	}

	if s.battlegroundDisabled(ctx, battlegroundAA) {
		s.sendSysString(ctx, langArenaDisabled)
		return true
	}
	s.server.bgManager.post(func(ctx context.Context) { s.server.bgManager.joinArena(ctx, s, arenaType, asGroup != 0, isRated != 0) })
	return true
}

// arenaTeamPartySize mirrors ERR_ARENA_TEAM_PARTY_SIZE
// (SharedDefines.h:3693 — "Incorrect party size for this arena.").
const arenaTeamPartySize = int32(-3)

// isLFGUsing bridges Player::isUsingLfg (GetState(guid) != LFG_STATE_NONE).
// Go's LFGManager holds one queue entry per non-NONE state, so every
// non-NONE state (ROLECHECK/QUEUED/PROPOSAL/DUNGEON/FINISHED/RAIDBROWSER)
// is covered, not just QUEUED.
func isLFGUsing(s *session, guid uint64) bool {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.LFG == nil {
		return false
	}
	_, using := s.server.Features.LFG.Status(guid)
	return using
}

// groupJoinBattlegroundDeserters mirrors ERR_GROUP_JOIN_BATTLEGROUND_DESERTERS
// (SharedDefines.h:3692 — "You cannot join the battleground yet because you or
// one of your party members is flagged as a Deserter.").
const groupJoinBattlegroundDeserters = int32(-2)

// groupJoinTooManyQueues mirrors ERR_BATTLEGROUND_TOO_MANY_QUEUES
// (SharedDefines.h:3694 — "You can only be queued for 2 battles at once").
const groupJoinTooManyQueues = int32(-4)

// handleBattlefieldPort processes CMSG_BATTLEFIELD_PORT (0x2D5).
// Reference: WorldSession::HandleBattleFieldPortOpcode (BattleGroundHandler.cpp:357).
func (s *session) handleBattlefieldPort(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 9 {
		return true
	}
	r := protocol.NewReader(payload)
	// BattleGroundHandler.cpp:359: type is the arena type for arena queues;
	// it selects the queue via BGQueueTypeId(bgTypeId, type)
	// (BattleGroundHandler.cpp:382) — QUEUE_2v2/3v3/5v5 for arenas.
	arenaType, _ := r.ReadU8()
	_, _ = r.ReadU8() // unk2
	// len(payload) >= 9 is guarded above, so this read cannot fail; a
	// short read drops the packet with the connection open
	// (WorldSession.cpp:432), never closes it.
	bgTypeID, err := r.ReadU32()
	if err != nil {
		return true
	}
	_, _ = r.ReadU16() // unk
	action, _ := r.ReadU8()

	// sBattlemasterListStore.LookupEntry(bgTypeId_) (BattleGroundHandler.cpp:368-372):
	// an invalid bgTypeId is answered with silence.
	if s.server == nil || s.server.Data == nil {
		return true
	}
	if file, fileErr := s.server.Data.File("BattlemasterList"); fileErr == nil {
		if _, found := file.Find(bgTypeID); !found {
			return true
		}
	}

	s.server.bgManager.post(func(ctx context.Context) { s.server.bgManager.port(ctx, s, bgTypeID, arenaType, action != 0) })
	return true
}

// handleBattlefieldStatus processes CMSG_BATTLEFIELD_STATUS (0x2D3).
// Reference: WorldSession::HandleBattlefieldStatusOpcode (BattleGroundHandler.cpp:546).
func (s *session) handleBattlefieldStatus(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	for slot := uint8(0); slot < uint8(len(s.bgQueues)); slot++ {
		// C++ sends no packet for slots with no queue type
		// (BattleGroundHandler.cpp:554-556).
		if !s.bgQueues[slot].Active {
			continue
		}
		s.server.bgManager.post(func(ctx context.Context) { s.server.bgManager.sendStatus(ctx, s, int(slot)) })
	}
	return true
}

// relocateLoginToBGEntryPoint moves a logging-in player to the saved
// battleground entry point, the Relocate(GetBattlegroundEntryPoint()) leg
// of Player::LoadFromDB (Player.cpp:17614-17633). s.player aliases the
// login state, so the move flows into LOGIN_VERIFY_WORLD and the map
// add below. An unrecorded entry point leaves the position untouched,
// and the homebind fallback is a separate leg.
func (s *session) relocateLoginToBGEntryPoint() {
	if s == nil || s.player == nil || !s.hasBattlegroundEntryPoint() {
		return
	}
	// Reference: Player::UpdateLocalChannels (Player.cpp:5199-5202) — a
	// login relocation to another map is the far-teleport arm that lets the
	// zone walk run during PlayerLoading().
	if s.bgData.JoinMap != s.player.Map {
		s.loginFarTeleport = true
	}
	s.player.Map = s.bgData.JoinMap
	s.player.X = s.bgData.JoinX
	s.player.Y = s.bgData.JoinY
	s.player.Z = s.bgData.JoinZ
	s.player.Orientation = s.bgData.JoinO
}

func battlegroundTypeForMap(mapID uint32) (uint32, uint8, bool, bool) {
	switch mapID {
	case 30:
		return 1, 0, false, true
	case 489:
		return 2, 0, false, true
	case 529:
		return 3, 0, false, true
	case 566:
		return 7, 0, false, true
	case 607:
		return 9, 0, false, true
	case 628:
		return 30, 0, false, true
	case 559, 562, 572, 617, 618:
		return 4, uint8(2), true, true
	default:
		return 0, 0, false, false
	}
}

// BattlegroundMgr::BGTypeToWeekendHolidayId (BattlegroundMgr.cpp:936-949):
// the Call to Arms holiday each battleground's weekend runs on
// (HolidayIds, SharedDefines.h:2782-2801).
const (
	holidayCallToArmsAV uint32 = 283
	holidayCallToArmsWS uint32 = 284
	holidayCallToArmsAB uint32 = 285
	holidayCallToArmsEY uint32 = 353
	holidayCallToArmsSA uint32 = 400
	holidayCallToArmsIC uint32 = 420
)

// bgAwardArenaPointsMinLevel mirrors BG_AWARD_ARENA_POINTS_MIN_LEVEL
// (Battleground.h:232): CanAwardArenaPoints is m_LevelMin >= 71.
const bgAwardArenaPointsMinLevel uint8 = 71

func bgWeekendHolidayID(bgTypeID uint32) int64 {
	switch bgTypeID {
	case 1:
		return int64(holidayCallToArmsAV)
	case 2:
		return int64(holidayCallToArmsWS)
	case 3:
		return int64(holidayCallToArmsAB)
	case 7:
		return int64(holidayCallToArmsEY)
	case 9:
		return int64(holidayCallToArmsSA)
	case 30:
		return int64(holidayCallToArmsIC)
	default:
		return 0
	}
}

// isBGWeekend mirrors BattlegroundMgr::IsBGWeekend (BattlegroundMgr.cpp:963-965):
// IsHolidayActive(BGTypeToWeekendHolidayId(bgTypeId)) — true when any
// currently active game event carries the battleground's Call to Arms
// holiday (GameEventMgr.cpp:1847). HOLIDAY_NONE (0) is never active; the
// active-holiday set comes from the cached game-event reader
// (cachedActiveGameHolidays), the same source the item/LFG/Lua holiday
// gates use.
func (s *Server) isBGWeekend(ctx context.Context, bgTypeID uint32) bool {
	if s == nil {
		return false
	}
	holiday := bgWeekendHolidayID(bgTypeID)
	if holiday == 0 {
		return false
	}
	_, ok := s.cachedActiveGameHolidays(ctx)[holiday]
	return ok
}

// setRandomBGWinner mirrors Player::SetRandomWinner(true)
// (Player.cpp:26705-26715): the in-memory GetRandomWinner flag plus the
// character_battleground_random row (CHAR_INS_BATTLEGROUND_RANDOM), read
// back at login by loadRandomBGStatus. Best-effort: a missing store
// keeps the in-memory flag only.
func (s *Server) setRandomBGWinner(sess *session) {
	if s == nil || sess == nil {
		return
	}
	sess.randomBGWinner = true
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	_, _ = s.CharactersStore.DB.ExecContext(context.Background(), "INSERT INTO character_battleground_random (guid) VALUES (?)", sess.playerGUID)
}

// resetRandomBG ports World::ResetRandomBG (World.cpp:3432-3445): the
// character_battleground_random table is emptied, online players lose
// their in-memory random-winner flag (Player::SetRandomWinner(false)),
// and the next reset is stored as WS_BG_DAILY_RESET_TIME (World.cpp:3348-3371).
func (s *Server) resetRandomBG(ctx context.Context, now time.Time) {
	if s != nil && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_battleground_random")
	}
	for _, sess := range s.resetQuestSessions() {
		sess.randomBGWinner = false
	}
	if s != nil {
		next := nextDailyQuestResetTime(now, s.Config.RandomBGResetHour)
		s.setWorldState(ctx, worldStateBgDailyResetTime, uint64(next.Unix()))
	}
}

// handleBfEntryInviteResponse processes CMSG_BATTLEFIELD_MGR_ENTRY_INVITE_RESPONSE (0x4DF).
// Reference: WorldSession::HandleBfEntryInviteResponse (BattlefieldHandler.cpp:143).
func (s *session) handleBfEntryInviteResponse(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 5 {
		return true
	}
	r := protocol.NewReader(payload)
	battleID, err := r.ReadU32()
	if err != nil {
		return true
	}
	accepted, err := r.ReadU8()
	if err != nil {
		return true
	}

	if accepted != 0 {
		if s.server != nil && battleID == WGBattleID {
			s.server.acceptWGWarInvite(ctx, s)
		}
	} else if s.server != nil && battleID == WGBattleID && s.player.Zone == WGZoneID {
		// HandleBfEntryInviteResponse decline arm (BattlefieldHandler.cpp:151):
		// a decliner still inside the zone is kicked from the battlefield.
		// KickPosition (BattlefieldWG.cpp:435): 5728.117, 2714.346, 697.733 on
		// the WG map.
		s.teleportTo(WGMapID, 5728.117, 2714.346, 697.733, 0)
	}
	s.debug("battlefield entry invite response", "battle", battleID, "accepted", accepted)
	return true
}

// handleBfQueueInviteResponse processes CMSG_BATTLEFIELD_MGR_QUEUE_INVITE_RESPONSE (0x4E2).
// Reference: WorldSession::HandleBfQueueInviteResponse.
func (s *session) handleBfQueueInviteResponse(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 5 {
		return true
	}
	r := protocol.NewReader(payload)
	battleID, _ := r.ReadU32()
	accepted, _ := r.ReadU8()

	if accepted != 0 && s.server != nil && battleID == WGBattleID {
		// Battlefield::PlayerAcceptInviteToQueue (Battlefield.cpp:366): insert
		// the player into the queue, then answer with SendBfQueueInviteResponse
		// (BattlefieldHandler.cpp:73) — u32 battleId, u32 zoneId, u8(1
		// accepted), u8(1 not-full), u8(1 warmup) = 11 bytes.
		wg := s.server.getOrCreateWGState()
		wg.mu.Lock()
		if wg.PlayersInQueue == nil {
			wg.PlayersInQueue = make(map[uint64]uint32)
		}
		wg.PlayersInQueue[s.playerGUID] = teamForRace(s.player.Race)
		wg.mu.Unlock()
		buf := protocol.NewBuffer(11)
		buf.WriteU32(battleID)
		buf.WriteU32(WGZoneID)
		buf.WriteU8(1)
		buf.WriteU8(1)
		buf.WriteU8(1)
		_ = s.write(uint16(protocol.OpcodeSMSG_BATTLEFIELD_MGR_QUEUE_REQUEST_RESPONSE), buf.Bytes(), true)
	}

	s.debug("battlefield queue invite response", "battle", battleID, "accepted", accepted)
	return true
}

// handleBfQueueExitRequest processes CMSG_BATTLEFIELD_MGR_EXIT_REQUEST (0x4E7).
// Reference: WorldSession::HandleBfQueueExitRequest (BattlefieldHandler.cpp:173).
func (s *session) handleBfQueueExitRequest(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	battleID, _ := r.ReadU32()

	// Battlefield::AskToLeaveQueue (Battlefield.cpp:374): erase from the
	// queue. C++ sends no packet here — the old fabricated
	// SMSG_BATTLEFIELD_MGR_EJECTED reply (also a wrong 9-byte shape; C++'s
	// SendBfLeaveMessage is 7 bytes) is dropped.
	if s.server != nil && battleID == WGBattleID {
		wg := s.server.getOrCreateWGState()
		wg.mu.Lock()
		delete(wg.PlayersInQueue, s.playerGUID)
		wg.mu.Unlock()
	}
	s.debug("battlefield exit request", "battle", battleID)
	return true
}

// luaBattlegroundID mirrors Player::GetBattlegroundId/GetBattlegroundTypeId
// (Player.h:1908-1909): the m_bgData pair SetBattlegroundId writes, read
// back verbatim — the getters never consult the manager, so the stored
// pair answers through STATUS_WAIT_LEAVE (Battleground.cpp:918 clears it
// only on leave; Player.cpp:17603 restores it on login) and for a stale
// saved id exactly as C++ does. The old reconstruction from the live
// arena roster / entered slot read (0, 0) for the whole WaitLeave window
// and returned the arena's map-specific type instead of BATTLEGROUND_AA
// and the RB resolved type instead of BATTLEGROUND_RB. Queued,
// invited-but-not-entered, or absent players read (0, 0) =
// BATTLEGROUND_TYPE_NONE, since the port accept is the only non-zero
// writer. InArena keeps its own roster test (lua_player.go); only the
// id/type pair lives here.
func (s *session) luaBattlegroundID() (uint32, uint32) {
	if s == nil {
		return 0, 0
	}
	return s.bgData.InstanceID, s.bgData.TypeID
}

// isInvitedForBattlegroundInstance is
// Player::IsInvitedForBattlegroundInstance (Player.cpp:23639-23645): any
// queue slot — active or not — whose invite holds this instance id. No
// Active filter: a never-invited slot carries InstanceID 0 exactly like
// C++'s zeroed invitedToInstance, so the instanceId == 0 quirk (always
// true) is preserved, though no caller passes 0 — the sole C++ caller
// passes GetBattlegroundId() under an InBattleground() guard
// (MovementHandler.cpp:124).
func (s *session) isInvitedForBattlegroundInstance(instanceID uint32) bool {
	if s == nil {
		return false
	}
	for i := range s.bgQueues {
		if s.bgQueues[i].InstanceID == instanceID {
			return true
		}
	}
	return false
}

// inArena is Player::InArena (Player.cpp:23647-23654).
func (s *session) inArena() bool {
	bg := s.liveBattleground()
	return bg != nil && bg.arena
}

// battlegroundEnded reports a player in a match that has finished: only triggered casts go through then (Spell.cpp:5229-5235).
func (s *session) battlegroundEnded() bool {
	bg := s.liveBattleground()
	return bg != nil && bg.view.Load().Status == BGStatusWaitLeave
}

// handleLeaveBattlefield is WorldSession::HandleBattlefieldLeaveOpcode (BattleGroundHandler.cpp:528-544).
func (s *session) handleLeaveBattlefield(payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 || s.liveBattleground() == nil || s.isInCombat() && !s.battlegroundEnded() {
		return true
	}
	s.leaveBattleground(true)
	return true
}

// leaveBattleground posts Player::LeaveBattleground for a player in a match.
func (s *session) leaveBattleground(teleportToEntryPoint bool) {
	s.inBattleground(func(ctx context.Context, _ *battleground) {
		s.server.bgManager.leaveBattleground(ctx, s, teleportToEntryPoint)
	})
}

// bgAFKIdleSpellID is the Idle debuff cast by Player::ReportedAfkBy
// (Player.cpp:22539). honorAuraInactiveID (commands_honor.go) is the
// Inactive twin (Battleground.h:139).
const bgAFKIdleSpellID = 43680

// handleReportPvPAfk processes CMSG_REPORT_PVP_AFK (0x3E4).
// Reference: WorldSession::HandleReportPvPAFK (BattleGroundHandler.cpp:795) and Player::ReportedAfkBy (Player.cpp:22524).
// updateAfkReportWindows is the world-tick twin of Player::UpdateAfkReport
// (Player.cpp:20715-20721): the 15-reports-per-5-minutes window re-arms on
// the first tick at or after expiry (timer <= currTime), whether or not any
// report happens — a report-anchored lazy reset alone lets a window span
// two C++ windows and block reports C++ allows.
func (s *Server) updateAfkReportWindows(now time.Time) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		sess.writeMu.Lock()
		if sess.afkReportWindowEnd.IsZero() || !now.Before(sess.afkReportWindowEnd) {
			sess.afkReportWindowEnd = now.Add(5 * time.Minute)
			sess.afkReportedCount = 0
		}
		sess.writeMu.Unlock()
	}
}

func (s *session) handleReportPvPAfk(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// BattleGroundHandler.cpp:798: `recvData >> playerGuid` reads eight raw bytes (ObjectGuid.cpp:76).
	r := protocol.NewReader(payload)
	targetGUID, err := r.ReadU64()
	if err != nil {
		return true
	}

	if s.server == nil {
		return true
	}
	targetSess := s.server.findSessionByGUID(targetGUID)
	if targetSess == nil || targetSess.player == nil {
		return true
	}

	bg := s.liveBattleground()
	if bg == nil || bg != targetSess.liveBattleground() || sessionTeam(s) != sessionTeam(targetSess) || bg.view.Load().Status != BGStatusInProgress {
		return true
	}

	// Player::CanReportAfkDueToLimit (Player.cpp:22514-22521): a player can complain
	// about 15 people per 5 minutes. The window resets on a 5-minute timer
	// (Player::UpdateAfkReport, Player.cpp:20715-20721), owned by the world
	// tick (updateAfkReportWindows); the lazy check here is only a backstop
	// for a session whose tick sweep has not run yet.
	// The budget is consumed only for a fresh, non-debuffed report: C++ short-circuits
	// CanReportAfkDueToLimit() after the duplicate/aura arms (Player.cpp:22532), so
	// duplicate or already-debuffed reports cost the reporter nothing.
	now := time.Now()
	s.writeMu.Lock()
	if s.afkReportWindowEnd.IsZero() || !now.Before(s.afkReportWindowEnd) {
		s.afkReportWindowEnd = now.Add(5 * time.Minute)
		s.afkReportedCount = 0
	}
	s.writeMu.Unlock()

	// Player::ReportedAfkBy (Player.cpp:22531-22542): no duplicate reporters, and no
	// report against a target already carrying Idle (43680) or Inactive (43681). On
	// reaching CONFIG_BATTLEGROUND_REPORT_AFK reporters the Idle debuff is
	// cast and the reporter set is cleared. The load-time fallback (World.cpp:1196-1203:
	// out-of-range resets to 3) is re-applied here so a Config built without
	// Default/setter (zero value) still needs 3 reports, never 0.
	reportAFKThreshold := s.server.Config.BattlegroundReportAFK
	if reportAFKThreshold < 1 || reportAFKThreshold > 9 {
		reportAFKThreshold = 3
	}
	targetSess.writeMu.Lock()
	if targetSess.afkReporters == nil {
		targetSess.afkReporters = make(map[uint64]struct{})
	}
	_, dup := targetSess.afkReporters[s.playerGUID]
	fresh := !dup && !targetSess.hasAura(bgAFKIdleSpellID) && !targetSess.hasAura(honorAuraInactiveID)
	existing := len(targetSess.afkReporters)
	targetSess.writeMu.Unlock()

	allowed := false
	if fresh {
		s.writeMu.Lock()
		allowed = s.afkReportedCount < 15
		s.afkReportedCount++
		s.writeMu.Unlock()
	}

	reportCount := existing
	if fresh && allowed {
		targetSess.writeMu.Lock()
		targetSess.afkReporters[s.playerGUID] = struct{}{}
		reportCount = len(targetSess.afkReporters)
		if reportCount >= reportAFKThreshold {
			targetSess.afkReporters = make(map[uint64]struct{})
		}
		targetSess.writeMu.Unlock()
	}

	s.debug("reported player for pvp afk", "account", s.accountName, "target", targetGUID, "reports", reportCount)
	if reportCount >= reportAFKThreshold {
		targetSess.castSpellDirect(ctx, bgAFKIdleSpellID, targetGUID)
	}
	return true
}

// handleBattlegroundPlayerPositions processes MSG_BATTLEGROUND_PLAYER_POSITIONS (0x2E9).
// Reference: WorldSession::HandleBattlegroundPlayerPositionsOpcode (BattlegroundHandler.cpp:262).
func (s *session) handleBattlegroundPlayerPositions(ctx context.Context, payload []byte) bool {
	// STATUS_LOGGEDIN (Opcodes.cpp:876): pre-player packets are dropped with the
	// connection open (WorldSession.cpp:427-432), never closed.
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// Reference BattlegroundHandler.cpp:266-268:
	// Only respond if player is inside a battleground or arena instance/map.
	// The C++ gate is Battleground* bg = _player->GetBattleground(); if (!bg)
	// return — a player merely standing on a battleground map (GM teleport,
	// entry-point edge) with no live instance gets silence, where the old
	// map-only gate answered the flag-carrier packet. GetBattleground() is
	// null until the port accept sets the instance id (Player.cpp:23546).
	if s.bgData.InstanceID == 0 {
		return true
	}
	switch s.player.Map {
	case 30, 489, 529, 566, 607, 628, 559, 562, 572, 617, 618:
		// Reference BattleGroundHandler.cpp:274-286:
		// The two flag-picker queries run in order: GetFlagPickerGUID(TEAM_ALLIANCE)
		// then GetFlagPickerGUID(TEAM_HORDE), each counted only when the player is
		// still in the world (== ObjectAccessor::FindPlayer non-null). WSG answers
		// per team (BattlegroundWS.h:211); EOTS ignores the team arg and returns the
		// single flag keeper for both queries (BattlegroundEY.h:392), so the same
		// carrier is sent twice — matching the C++ wire output.
		var flagCarriers []*session
		if s.server != nil {
			if bg := s.liveBattleground(); bg != nil {
				for _, keeper := range bg.view.Load().FlagKeepers {
					if carrier := s.server.findSessionByGUID(keeper); keeper != 0 && carrier != nil {
						flagCarriers = append(flagCarriers, carrier)
					}
				}
			}
		}

		// Reference BattleGroundHandler.cpp:288-294:
		// numPlayerPositions is hardcoded 0 — the per-player guid/x/y loop is
		// commented out in C++; player positions are never sent.
		buf := protocol.NewBuffer(8 + len(flagCarriers)*16)
		buf.WriteU32(0)                         // numPlayerPositions
		buf.WriteU32(uint32(len(flagCarriers))) // flagCarrierCount
		for _, carrier := range flagCarriers {
			buf.WriteU64(carrier.playerGUID)
			buf.WriteF32(carrier.player.X)
			buf.WriteF32(carrier.player.Y)
		}
		_ = s.write(uint16(protocol.OpcodeMSG_BATTLEGROUND_PLAYER_POSITIONS), buf.Bytes(), true)
	}
	return true
}

// spellRecentlyDroppedFlag is SPELL_RECENTLY_DROPPED_FLAG (42792): the
// still-has-recently-held-flag debuff that blocks battleground object use
// (Player::CanUseBattlegroundObject, Player.cpp:24706).
const spellRecentlyDroppedFlag = 42792

// canUseBattlegroundObject mirrors Player::CanUseBattlegroundObject
// (Player.cpp:24691-24708). With a null gameobject target the faction check
// is skipped (the C++ null comment); otherwise the GO's live faction must
// be friendly to the caster's faction template
// (FactionTemplateEntry::IsFriendlyTo, DBCStructure.h:697-709), and the
// caster must not be damage-immune, must not carry the recently-dropped-flag
// debuff, and must be alive. Missing DBC rows skip their check, matching
// C++'s null-pointer passes.
func (s *session) canUseBattlegroundObject(goGUID uint64) bool {
	if s == nil || s.player == nil || s.server == nil {
		return true // unknown-data-is-permissive (terrain.go convention)
	}
	if goGUID != 0 && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && s.server.Data != nil {
		entry := uint32((goGUID >> 24) & 0xFFFFFF)
		spawnID := uint32(goGUID & 0xFFFFFF)
		var faction int64
		// The GO's live faction is GameObject::GetFaction, the
		// GAMEOBJECT_FACTION field GameObject::Create sets from
		// GetGameObjectOverride (GameObject.cpp:333-336): the
		// gameobject_overrides row when one exists, the template addon
		// otherwise (GameObject.cpp:876-884; GameObjectTemplateAddon
		// extends GameObjectOverride, GameObjectData.h:632). The addon
		// alone is wrong when an override row sets a different faction.
		err := s.server.WorldStore.DB.QueryRowContext(context.Background(),
			"SELECT COALESCE(ov.faction, ta.faction, 0) FROM gameobject_template AS t LEFT JOIN gameobject_template_addon AS ta ON ta.entry = t.entry LEFT JOIN gameobject_overrides AS ov ON ov.spawnId = ? WHERE t.entry = ? LIMIT 1", spawnID, entry).Scan(&faction)
		if err != nil {
			// Schemas without gameobject_overrides (ObjectMgr.cpp:7755)
			// fall back to the addon-only read.
			err = s.server.WorldStore.DB.QueryRowContext(context.Background(),
				"SELECT COALESCE(faction, 0) FROM gameobject_template_addon WHERE entry = ? LIMIT 1", entry).Scan(&faction)
		}
		if err == nil && faction != 0 {
			playerFaction := s.effectiveFactionTemplate(s.player.Race)
			playerTpl, pfound, perr := s.server.Data.FactionTemplate(playerFaction)
			goTpl, gfound, gerr := s.server.Data.FactionTemplate(uint32(faction))
			if pfound && gfound && perr == nil && gerr == nil {
				// FactionTemplateEntry::IsFriendlyTo (DBCStructure.h:697-709)
				// is a pure template friend/enemy-list and group check —
				// no reputation term, unlike the GetReactionTo-style
				// isFriendlyFaction helper.
				if !factionTemplateFriendlyTo(playerTpl, goTpl) {
					return false
				}
			}
		}
	}
	if s.isTotalImmune() {
		return false
	}
	if s.hasAura(spellRecentlyDroppedFlag) {
		return false
	}
	return s.player.Health > 0
}
