package world

import (
	"context"
	"math/rand"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	memberFlagAssistant        uint8  = 0x01
	memberFlagMainTank         uint8  = 0x02
	memberFlagMainAssist       uint8  = 0x04
	groupTypeBattleground      uint8  = 0x01
	groupTypeRaid              uint8  = 0x02
	groupTypeBattlegroundRaid  uint8  = 0x03
	groupUpdateFlagPetCurPower uint32 = protocol.GroupUpdateFlagPetCurrentPower
)

// groupState holds all state for a 5-man or raid group.
// Mirrors TrinityCore's Group class (Groups/Group.h).
type groupState struct {
	ID            uint64
	DBID          uint32
	LFGState      uint8
	LeaderGUID    uint64
	Members       []groupMember // ordered; first entry is leader
	LootMethod    uint8         // 0=Free, 1=RR, 2=MasterLoot, 3=GroupLoot, 4=NeedBeforeGreed
	MasterLooter  uint64
	LootThreshold uint8  // item quality threshold (default 2 = uncommon)
	LooterGUID    uint64 // current round-robin looter GUID
	DungeonDiff   uint8
	RaidDiff      uint8
	GroupType     uint8
	IsRaid        bool
	IsLFG         bool
	// bgRaidInstance mirrors Group::m_bgGroup (Groups/Group.h, Group.cpp:2466):
	// non-zero while this group is a battleground's per-team raid. C++
	// keys Group::isBGGroup() on the m_bgGroup back-pointer (set by
	// SetBattlegroundGroup from Battleground::SetBgRaid), NOT on the
	// GROUPTYPE_BG bit — the bit is never assigned on the formation path
	// (Group::Create's GROUPTYPE_BGRAID arm fires only because the
	// back-pointer is already set when SetBgRaid precedes Create).
	bgRaidInstance uint32
	// bgRaidTeam is the m_BgRaids slot index this group occupies
	// (0 alliance / 1 horde), so disband can unlink the exact slot like
	// Group::~Group (Group.cpp:73-82) does via SetBgRaid(team, nullptr).
	bgRaidTeam uint8
	// battlefield is Group::m_bfGroup (Group.cpp:2471, 2584).
	battlefield  bool
	LFGDungeonID uint32
	LFGKicksLeft uint8     // LfgGroupData::m_KicksLeft (LFGGroupData.h:28); reset to LFG_GROUP_MAX_KICKS on new LFG groups
	TargetIcons  [8]uint64 // raid target icons, index=icon, value=target GUID
	counter      uint32
	// leaderOfflineSince is the Group::m_isLeaderOffline /
	// m_leaderOfflineTimer twin (Group.cpp:101-148, 2739-2748): the
	// instant the leader logged out. Zero while the leader is online.
	// Group::Update only ticks the timer for NORMAL/RAID groups, so the
	// world tick skips BG groups; login clears it (CharacterHandler.cpp:865).
	leaderOfflineSince time.Time
	// MaxEnchantingLevel mirrors Group::m_maxEnchantingLevel: the highest
	// enchanting skill among members. Group::GroupLoot/NeedBeforeGreed gate
	// the disenchant roll option on m_maxEnchantingLevel >=
	// item->RequiredDisenchantSkill (Group.cpp:1146/1296).
	MaxEnchantingLevel uint16
}

// dungeonMapID mirrors the DBC lookup behind (*session).isDungeonMap for
// callers that only hold the Server.
func dungeonMapID(srv *Server, mapID uint32) bool {
	if srv != nil && srv.Data != nil {
		if m, ok, err := srv.Data.Map(mapID); ok && err == nil {
			return m.IsDungeon()
		}
	}
	// Fallback when DBC is not loaded (continents: 0 Eastern Kingdoms, 1 Kalimdor, 530 Outland, 571 Northrend)
	return mapID != 0 && mapID != 1 && mapID != 530 && mapID != 571
}

// instanceableMapID mirrors dungeonMapID for MapEntry::Instanceable
// (DBCStructure.h:1100): dungeons, raids, battlegrounds and arenas.
// The no-DBC fallback matches dungeonMapID (any non-continent map).
func instanceableMapID(srv *Server, mapID uint32) bool {
	if srv != nil && srv.Data != nil {
		if m, ok, err := srv.Data.Map(mapID); ok && err == nil {
			return m.Instanceable()
		}
	}
	return mapID != 0 && mapID != 1 && mapID != 530 && mapID != 571
}

// updateLooter mirrors Group::UpdateLooterGuid with ifneed=true
// (Group.cpp:1962-1994, ifneed arm at 1972-1978): keep the current looter
// while still at reward distance, else advance to the next in-range
// member. See rotateLooter for the shared mechanics and timing deltas.
func (g *groupState) updateLooter(srv *Server, mapID, instanceID uint32, x, y, z float32, srcReach float64) {
	g.rotateLooter(srv, mapID, instanceID, x, y, z, srcReach, true)
}

// advanceLooter is the ifneed=false arm of Group::UpdateLooterGuid
// (Group.cpp:1962-1994): it unconditionally advances the group's looter
// to the next in-range member. C++ runs it after every kill-time fill
// (Unit.cpp:11270-11271) and after every chest fill (Player.cpp:8603) so
// consecutive loots rotate even when the current looter is still valid;
// the ifneed arm alone would keep reusing the same looter while they
// stay near the corpses. Timing delta (same as updateLooter): C++ runs
// this at kill/fill time, Go at first loot open, so a loot that is never
// groupRewardAnchorPos mirrors the corpse anchor inside
// Player::IsAtGroupRewardDistance (Player.cpp:24165-24166): the distance is
// measured from the caller's corpse when the caller is dead, not from the
// ghost position. Every Group.cpp/Loot.cpp call site passes the group MEMBER
// as the caller (member->IsAtGroupRewardDistance(pLootedObject)), so the
// member's corpse anchors. The one exception is HandleLootMoneyOpcode
// (LootHandler.cpp:182), which passes the looter as the caller and anchors
// on the looter's corpse instead — handleLootMoney passes its own session.
func groupRewardAnchorPos(m *session) (float32, float32, float32) {
	if m != nil && m.player != nil {
		if m.isDeadOrGhost() && m.player.hasCorpse {
			return m.player.corpseX, m.player.corpseY, m.player.corpseZ
		}
		return m.player.X, m.player.Y, m.player.Z
	}
	return 0, 0, 0
}

// groupRewardAnchorReach is the combat reach of the anchor object
// groupRewardAnchorPos returns: the corpse (a WorldObject, reach 0,
// Object.h:313) while dead, else the member's own reach. C++
// IsAtGroupRewardDistance measures pRewardSource->GetDistance(player)
// with player swapped for the corpse (Player.cpp:24165-24172), so the
// dead arm subtracts no member reach.
func groupRewardAnchorReach(m *session) float64 {
	if m != nil && m.player != nil && !(m.isDeadOrGhost() && m.player.hasCorpse) {
		return float64(m.player.CombatReach)
	}
	return 0
}

// adjustedDistance3D is WorldObject::GetDistance(obj)
// (Object.cpp:1169-1173) over a raw exact 3D distance: subtract both
// combat reaches, clamp at 0.
func adjustedDistance3D(raw, reachA, reachB float64) float64 {
	if d := raw - reachA - reachB; d > 0 {
		return d
	}
	return 0
}

// pointDistance is WorldObject::GetDistance(Position) /
// GetDistance(x, y, z) / GetDistance2d(x, y) (Object.cpp:1175-1197)
// over a raw exact distance: subtract the OWN combat reach only,
// clamp at 0.
func pointDistance(raw, ownReach float64) float64 {
	if d := raw - ownReach; d > 0 {
		return d
	}
	return 0
}

// opened never advances the role.
func (g *groupState) advanceLooter(srv *Server, mapID, instanceID uint32, x, y, z float32, srcReach float64) {
	g.rotateLooter(srv, mapID, instanceID, x, y, z, srcReach, false)
}

// rotateLooter implements Group::UpdateLooterGuid (Group.cpp:1962-1994).
// With ifneed=true (the 08:54 strip's arm) the current looter keeps the
// role while they are still at Player::IsAtGroupRewardDistance
// (Player.cpp:24160) of the looted object (same map and instance,
// dungeon-always, else within MaxGroupXPDistance / CONFIG_GROUP_XP_DISTANCE,
// default 74) — the role advances only when the current looter left range
// or is gone, and clears when nobody is in range (Group.cpp:2017-2020).
// With ifneed=false the advance is unconditional. FREE_FOR_ALL never
// rotates (Group.cpp:1965-1966). Like the rest of the group state, the
// role is kept in memory only (no groups.looterGuid write).
func (g *groupState) rotateLooter(srv *Server, mapID, instanceID uint32, x, y, z float32, srcReach float64, ifneed bool) {
	if g.LootMethod == 0 || len(g.Members) == 0 {
		return
	}
	atRewardDistance := func(sess *session) bool {
		ax, ay, az := groupRewardAnchorPos(sess)
		return sess != nil && sess.player != nil && sess.player.Map == mapID &&
			sess.player.InstanceID == instanceID &&
			(dungeonMapID(srv, mapID) || adjustedDistance3D(distance3D(ax, ay, az, x, y, z), groupRewardAnchorReach(sess), srcReach) <= srv.Config.MaxGroupXPDistance)
	}
	// ifneed arm (Group.cpp:1972-1978): keep the current looter.
	if ifneed && atRewardDistance(srv.findSessionByGUID(g.LooterGUID)) {
		return
	}
	currIdx := -1
	for i, m := range g.Members {
		if m.GUID == g.LooterGUID {
			currIdx = i
			break
		}
	}
	for step := 1; step <= len(g.Members); step++ {
		idx := (currIdx + step) % len(g.Members)
		mGUID := g.Members[idx].GUID
		if atRewardDistance(srv.findSessionByGUID(mGUID)) {
			g.LooterGUID = mGUID
			return
		}
	}
	g.LooterGUID = 0
}

// isBGGroup mirrors Group::isBGGroup (Group.cpp:2466): it tests the
// battleground back-pointer, not the GROUPTYPE_BG bit.
func (g *groupState) isBGGroup() bool {
	return g != nil && g.bgRaidInstance != 0
}

// isBattleRaid is isBGGroup() || isBFGroup(), the raids that are never saved.
func (g *groupState) isBattleRaid() bool {
	return g != nil && (g.battlefield || g.bgRaidInstance != 0)
}

func (g *groupState) isLeader(guid uint64) bool {
	return g.LeaderGUID == guid
}

// refreshGroupMaxEnchantingLevel mirrors the m_maxEnchantingLevel maintenance
// in Group::AddMember (Group.cpp:556-557, raised on join) and
// Group::RemoveMember (Group.cpp:2411-2417, recomputed over members on leave).
func refreshGroupMaxEnchantingLevel(srv *Server, g *groupState) {
	var maxLvl uint16
	for _, m := range g.Members {
		if sess := srv.findSessionByGUID(m.GUID); sess != nil && sess.player != nil {
			if v := sess.playerSkillTotalValue(skillEnchanting); v > int32(maxLvl) {
				maxLvl = uint16(v)
			}
		}
	}
	g.MaxEnchantingLevel = maxLvl
}

func UpdatePlayerGroupLeaderFlag(flags uint32, leader bool) uint32 {
	if leader {
		return flags | playerFlagGroupLeader
	}
	return flags &^ playerFlagGroupLeader
}

func (g *groupState) isAssistant(guid uint64) bool {
	for _, m := range g.Members {
		if m.GUID == guid && (m.Flags&memberFlagAssistant != 0) {
			return true
		}
	}
	return false
}

func (g *groupState) isLeaderOrAssistant(guid uint64) bool {
	return g.isLeader(guid) || g.isAssistant(guid)
}

func (g *groupState) memberSubGroup(guid uint64) (uint8, bool) {
	for _, m := range g.Members {
		if m.GUID == guid {
			return m.SubGroup, true
		}
	}
	return 0, false
}

func (g *groupState) countInSubGroup(subGroup uint8) int {
	cnt := 0
	for _, m := range g.Members {
		if m.SubGroup == subGroup {
			cnt++
		}
	}
	return cnt
}

// groupMember mirrors Group::MemberSlot.
type groupMember struct {
	GUID     uint64
	Name     string
	SubGroup uint8 // 0-7 for raids, always 0 for 5-man
	Flags    uint8 // member flags (assistant etc)
	Roles    uint8 // LFG roles (unused at group level)
}

func (s *session) loadPlayerGroup(ctx context.Context, guid uint64) {
	if s != nil && s.player != nil {
		s.player.PlayerFlags = UpdatePlayerGroupLeaderFlag(s.player.PlayerFlags, false)
	}
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	db := s.server.CharactersStore.DB
	var dbGroupID int64
	if err := db.QueryRowContext(ctx, "SELECT guid FROM group_member WHERE memberGuid = ? LIMIT 1", guid).Scan(&dbGroupID); err != nil {
		return
	}
	g := s.server.findGroupByDBID(uint64(dbGroupID))
	if g == nil {
		g = s.server.loadGroupFromDB(ctx, dbGroupID)
	}
	if g == nil {
		return
	}
	s.groupID = g.ID
	// CharacterHandler.cpp:865: a logging-in leader stops the
	// leader-offline timer (Group::StopLeaderOfflineTimer).
	s.server.stopGroupLeaderOfflineTimer(g, guid)
	// LFGPlayerScript::OnLogin (LFGScripts.cpp:55-78): a group that
	// was already in memory does not re-seed its members (the seed
	// runs only on construction in loadGroupFromDB), so a member
	// whose live group changed while offline gets the desync repair
	// here, at login.
	s.repairLFGLoginDesync(g)
	if s.player != nil {
		s.player.PlayerFlags = UpdatePlayerGroupLeaderFlag(s.player.PlayerFlags, g.isLeader(guid))
		s.player.DungeonDifficulty = g.DungeonDiff
		s.player.RaidDifficulty = g.RaidDiff
	}
}

// loadGroupFromDB builds one persisted group into memory from its
// `groups` + group_member rows (Group::LoadGroupFromDB /
// LoadMemberFromDB, Group.cpp:230-293): leader, loot, icons, subgroup,
// flags, roles, difficulties, LFG state. It returns nil when the row
// is missing or fails the GroupMgr::LoadGroups gates (leader-deleted,
// fewer than 2 member rows), and registers the group in s.groups. The
// already-loaded group is returned as-is; the LFG per-member seed runs
// only on construction, so later logins do not re-seed members who
// have since left.
func (s *Server) loadGroupFromDB(ctx context.Context, dbGroupID int64) *groupState {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil || dbGroupID <= 0 {
		return nil
	}
	if group := s.findGroupByDBID(uint64(dbGroupID)); group != nil {
		return group
	}
	db := s.CharactersStore.DB
	var leaderGUID, lootMethod, looterGUID, lootThreshold, groupType, dungeonDiff, raidDiff, masterLooterGUID int64
	var icons [8]int64
	err := db.QueryRowContext(ctx, "SELECT leaderGuid, lootMethod, looterGuid, lootThreshold, icon1, icon2, icon3, icon4, icon5, icon6, icon7, icon8, groupType, difficulty, raidDifficulty, masterLooterGuid FROM `groups` WHERE guid = ?", dbGroupID).Scan(&leaderGUID, &lootMethod, &looterGUID, &lootThreshold, &icons[0], &icons[1], &icons[2], &icons[3], &icons[4], &icons[5], &icons[6], &icons[7], &groupType, &dungeonDiff, &raidDiff, &masterLooterGUID)
	if err != nil {
		return nil
	}
	// GroupMgr::LoadGroups (GroupMgr.cpp) deletes groups whose leader
	// does not exist in characters before loading any group; a
	// leader-deleted group never loads, so its surviving members log in
	// ungrouped and _LoadBoundInstances keeps their non-perm binds.
	// Without this gate Go loads the group and validateBoundInstances
	// deletes those binds (permanent == 0 && grouped). A query failure
	// fails closed to unloaded, matching the C++ delete.
	var leaderExists int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM characters WHERE guid = ?", leaderGUID).Scan(&leaderExists); err != nil || leaderExists == 0 {
		return nil
	}
	if dungeonDiff < 0 || dungeonDiff >= 3 {
		dungeonDiff = 0
	}
	if raidDiff < 0 || raidDiff >= 4 {
		raidDiff = 0
	}
	var lfgDungeonID, lfgState int64
	if uint8(groupType)&0x08 != 0 {
		_ = db.QueryRowContext(ctx, "SELECT dungeon, state FROM lfg_data WHERE guid = ?", dbGroupID).Scan(&lfgDungeonID, &lfgState)
	}
	rows, err := db.QueryContext(ctx, "SELECT gm.memberGuid, gm.memberFlags, gm.subgroup, gm.roles, c.name FROM group_member gm JOIN characters c ON c.guid = gm.memberGuid WHERE gm.guid = ? ORDER BY gm.memberGuid", dbGroupID)
	if err != nil {
		return nil
	}
	members := make([]groupMember, 0, maxGroupSize)
	for rows.Next() {
		var memberGUID, memberFlags, subgroup, roles int64
		var name string
		if err := rows.Scan(&memberGUID, &memberFlags, &subgroup, &roles, &name); err != nil || name == "" {
			continue
		}
		members = append(members, groupMember{GUID: uint64(memberGUID), Name: name, SubGroup: uint8(subgroup), Flags: uint8(memberFlags), Roles: uint8(roles)})
	}
	rows.Close()
	if len(members) < 2 {
		// GroupMgr::LoadGroups (GroupMgr.cpp) deletes groups with fewer
		// than 2 group_member ROWS, counting raw rows before ghost
		// members are stripped; a group whose rows survive that delete
		// still loads with one surviving member, and _LoadBoundInstances
		// then treats its player as grouped. Gate on the raw row count,
		// not the surviving-member count, so a ghost-member group still
		// attaches its survivor (a true 1-row group stays unloaded).
		var rawMembers int64
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM group_member WHERE guid = ?", dbGroupID).Scan(&rawMembers); err != nil || rawMembers < 2 {
			return nil
		}
	}
	runtimeID := int64(0)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM groups AS g WHERE g.guid <= ? AND g.guid IN (SELECT gm.guid FROM group_member gm JOIN characters c ON c.guid = gm.memberGuid GROUP BY gm.guid HAVING COUNT(*) > 1)`, dbGroupID).Scan(&runtimeID)
	if runtimeID <= 0 {
		runtimeID = int64(newGroupID())
	} else {
		reserveGroupID(uint64(runtimeID))
	}
	g := &groupState{ID: uint64(runtimeID), DBID: uint32(dbGroupID), LFGState: uint8(lfgState), LeaderGUID: uint64(leaderGUID), Members: members, LootMethod: uint8(lootMethod), LooterGUID: uint64(looterGUID), LootThreshold: uint8(lootThreshold), MasterLooter: uint64(masterLooterGUID), DungeonDiff: uint8(dungeonDiff), RaidDiff: uint8(raidDiff), GroupType: uint8(groupType), IsRaid: uint8(groupType)&0x02 != 0, IsLFG: uint8(groupType)&0x08 != 0, LFGDungeonID: uint32(lfgDungeonID)}
	if g.IsLFG {
		// C++ GroupsStore is in-memory only; a reloaded LFG group starts
		// with a fresh kick budget (LFGGroupData ctor: LFG_GROUP_MAX_KICKS).
		g.LFGKicksLeft = lfgGroupMaxKicks
	}
	for index, icon := range icons {
		g.TargetIcons[index] = uint64(icon)
	}
	s.groupsMu.Lock()
	if s.groups == nil {
		s.groups = make(map[uint64]*groupState)
	}
	s.groups[g.ID] = g
	s.groupsMu.Unlock()
	// Group::LoadMemberFromDB (Group.cpp:291) calls SetupGroupMember for
	// every loaded member; LFGMgr::_LoadFromDB (LFGMgr.cpp:76-97)
	// restores group LFG data only for DUNGEON/FINISHED rows, so only
	// those states seed per-member entries.
	if g.IsLFG && g.LFGDungeonID != 0 &&
		(g.LFGState == LFGStateDungeon || g.LFGState == LFGStateFinishedDungeon) &&
		s.Features != nil && s.Features.LFG != nil {
		for _, m := range members {
			s.Features.LFG.SetupGroupMember(m.GUID, g.LFGDungeonID, g.LFGState)
		}
	}
	return g
}

// loadGroups mirrors GroupMgr::LoadGroups (GroupMgr.cpp:128-254) at server
// startup: the consistency deletes run first — leaderless groups,
// groups with fewer than 2 members, orphan group_member / group_instance
// rows, members not in characters — then every surviving group loads
// into memory, so a group with all members offline exists before anyone
// logs in. Group_instance saves stay DB-backed in Go
// (instanceBindsForGroup reads them on demand); there is no in-memory
// BoundInstancesMap to fill.
func (s *Server) loadGroups(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	cdb := s.CharactersStore.DB
	_, _ = cdb.ExecContext(ctx, "DELETE FROM `groups` WHERE leaderGuid NOT IN (SELECT guid FROM characters)")
	_, _ = cdb.ExecContext(ctx, "DELETE FROM `groups` WHERE guid NOT IN (SELECT guid FROM group_member GROUP BY guid HAVING COUNT(guid) > 1)")
	_, _ = cdb.ExecContext(ctx, "DELETE FROM group_member WHERE guid NOT IN (SELECT guid FROM `groups`)")
	_, _ = cdb.ExecContext(ctx, "DELETE FROM group_instance WHERE guid NOT IN (SELECT guid FROM `groups`)")
	_, _ = cdb.ExecContext(ctx, "DELETE FROM group_member WHERE memberGuid NOT IN (SELECT guid FROM characters)")
	rows, err := cdb.QueryContext(ctx, "SELECT guid FROM `groups` ORDER BY guid ASC")
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		s.loadGroupFromDB(ctx, id)
	}
}

// stopGroupLeaderOfflineTimer mirrors Group::StopLeaderOfflineTimer
// (Group.cpp:2746-2748), run at login when the returning player is the
// group leader (CharacterHandler.cpp:865).
func (s *Server) stopGroupLeaderOfflineTimer(g *groupState, guid uint64) {
	if s == nil || g == nil || g.LeaderGUID != guid {
		return
	}
	s.groupsMu.Lock()
	if g.LeaderGUID == guid {
		g.leaderOfflineSince = time.Time{}
	}
	s.groupsMu.Unlock()
}

// buildEmptyGroupList builds the empty SMSG_GROUP_LIST a removed or
// disbanded player receives: Group::RemoveMember (Group.cpp:655-662) and
// Group::Disband (Group.cpp:898-905) write type byte 0x10, the group's
// counter, count 0 and leader GUID 0 — not the caller's own GUID, a zero
// counter, or the normal type byte.
func buildEmptyGroupList(g *groupState) []byte {
	var counter uint32
	var id uint64
	if g != nil {
		counter = atomic.LoadUint32(&g.counter)
		id = g.ID
	}
	b := protocol.NewBuffer(1 + 1 + 1 + 1 + 8 + 4 + 4 + 8)
	b.WriteU8(0x10)
	b.WriteU8(0)
	b.WriteU8(0)
	b.WriteU8(0)
	b.WriteU64(groupGUID(id))
	b.WriteU32(counter)
	b.WriteU32(0)
	b.WriteU64(0)
	return b.Bytes()
}

func (s *session) sendLoadedGroup() {
	if s == nil || s.server == nil || s.groupID == 0 {
		return
	}
	if group := s.server.findGroupByID(s.groupID); group != nil {
		// CharacterHandler.cpp:863: group->ResetMaxEnchantingLevel() on login.
		refreshGroupMaxEnchantingLevel(s.server, group)
		s.server.broadcastGroupList(group)
	}
}

// groupNextID is a monotonic group ID counter.
var groupNextID uint64 = 1

func newGroupID() uint64 {
	return atomic.AddUint64(&groupNextID, 1) - 1
}

func reserveGroupID(id uint64) {
	for {
		next := atomic.LoadUint64(&groupNextID)
		if next > id {
			return
		}
		if atomic.CompareAndSwapUint64(&groupNextID, next, id+1) {
			return
		}
	}
}

// PartyOperation enum, mirrors TrinityCore's PartyOperation.
const (
	partyOpInvite   uint32 = 0
	partyOpUninvite uint32 = 1
	partyOpLeave    uint32 = 2
)

// PartyResult enum, mirrors TrinityCore's PartyResult (SharedDefines.h:3739).
const (
	errPartyResultOK               uint32 = 0
	errBadPlayerNameS              uint32 = 1
	errTargetNotInGroup            uint32 = 2
	errTargetNotInInstanceS        uint32 = 3
	errGroupFull                   uint32 = 4
	errAlreadyInGroupS             uint32 = 5
	errNotInGroup                  uint32 = 6
	errNotLeader                   uint32 = 7
	errPlayerWrongFaction          uint32 = 8
	errIgnoringYouS                uint32 = 9
	errLfgPending                  uint32 = 12
	errInviteRestricted            uint32 = 13
	errPartyLFGBootLimit           uint32 = 20 // ERR_PARTY_LFG_BOOT_LIMIT
	errPartyLFGBootInProgress      uint32 = 22 // ERR_PARTY_LFG_BOOT_IN_PROGRESS
	errPartyLFGBootTooFewPlayers   uint32 = 23 // ERR_PARTY_LFG_BOOT_TOO_FEW_PLAYERS
	errPartyLFGBootInCombat        uint32 = 26 // ERR_PARTY_LFG_BOOT_IN_COMBAT
	errPartyLFGBootDungeonComplete uint32 = 28 // ERR_PARTY_LFG_BOOT_DUNGEON_COMPLETE
	errPartyLFGBootLootRolls       uint32 = 29 // ERR_PARTY_LFG_BOOT_LOOT_ROLLS
)

// MaxGroupSize (5-man). Raids can have up to 40.
const maxGroupSize = 5
const maxRaidSize = 40

// groupIsFull mirrors Group::IsFull (Group.cpp:2451-2453): raid groups fill
// at MAXRAIDSIZE (40), everything else at MAXGROUPSIZE (5).
func groupIsFull(g *groupState) bool {
	if g == nil {
		return false
	}
	if g.IsRaid {
		return len(g.Members) >= maxRaidSize
	}
	return len(g.Members) >= maxGroupSize
}

// groupSlotFull mirrors Group::IsFull (Group.cpp:2451-2453) for DB-persisted
// groups: m_memberSlots persists offline members, and so does Go's Members
// roster (logout keeps the slot), so len(Members) is already the C++ slot
// count for in-memory groups. For a DBID group the group_member rows are
// still the authoritative slot list (rows are added on join and deleted on
// leave); DBID-0 groups (runtime/BG/LFG) keep the runtime count, as before.
func (s *Server) groupSlotFull(ctx context.Context, g *groupState) bool {
	if g == nil {
		return false
	}
	count := len(g.Members)
	if g.DBID != 0 && s != nil && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		var n int64
		if err := s.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM group_member WHERE guid = ?", g.DBID).Scan(&n); err == nil {
			count = int(n)
		}
	}
	if g.IsRaid {
		return count >= maxRaidSize
	}
	return count >= maxGroupSize
}

// -----------------------------------------------------------------
// Wire helpers
// -----------------------------------------------------------------

// buildPartyCommandResult mirrors WorldSession::SendPartyResult.
// SMSG_PARTY_COMMAND_RESULT: uint32 operation, cstring member, uint32 result, uint32 val
func buildPartyCommandResult(operation uint32, member string, result uint32) []byte {
	b := protocol.NewBuffer(4 + len(member) + 1 + 4 + 4)
	b.WriteU32(operation)
	b.WriteCString(member)
	b.WriteU32(result)
	b.WriteU32(0) // LFD cooldown val
	return b.Bytes()
}

// buildGroupList sends SMSG_GROUP_LIST to a specific member, excluding themselves.
// Mirrors Group::SendUpdate (Group.cpp:1755).
// groupType: 0=party, 1=BG, 2=raid
func buildGroupList(srv *Server, g *groupState, forGUID uint64, counter uint32) []byte {
	// Find the member slot for the recipient.
	var slot *groupMember
	for i := range g.Members {
		if g.Members[i].GUID == forGUID {
			slot = &g.Members[i]
			break
		}
	}
	membersCount := len(g.Members) - 1 // exclude self
	if membersCount < 0 {
		membersCount = 0
	}

	groupType := g.GroupType
	if groupType == 0 && g.IsRaid {
		groupType = groupTypeRaid
	}
	if g.IsLFG {
		groupType |= 0x08
	}

	subGroup := uint8(0)
	flags := uint8(0)
	roles := uint8(0)
	if slot != nil {
		subGroup = slot.SubGroup
		flags = slot.Flags
		roles = slot.Roles
	}

	b := protocol.NewBuffer(64 + membersCount*24)
	b.WriteU8(groupType)
	b.WriteU8(subGroup)
	b.WriteU8(flags)
	b.WriteU8(roles)
	if groupType&0x08 != 0 {
		status := uint8(0)
		if g.LFGState == LFGStateFinishedDungeon {
			status = 2
		}
		b.WriteU8(status)
		b.WriteU32(g.LFGDungeonID)
	}
	b.WriteU64(groupGUID(g.ID))
	b.WriteU32(counter)
	b.WriteU32(uint32(membersCount))
	for _, m := range g.Members {
		if m.GUID == forGUID {
			continue
		}
		b.WriteCString(m.Name)
		b.WriteU64(m.GUID)
		status := uint8(0)
		if sess := srv.findSessionByGUID(m.GUID); sess != nil && sess.worldReady.Load() && sess.logoutAt.IsZero() {
			status = 1
		}
		if groupType == groupTypeBattleground || groupType == groupTypeBattlegroundRaid {
			status |= 0x02
		}
		b.WriteU8(status)
		b.WriteU8(m.SubGroup)
		b.WriteU8(m.Flags)
		b.WriteU8(m.Roles)
	}
	b.WriteU64(g.LeaderGUID)
	if membersCount > 0 {
		b.WriteU8(g.LootMethod)
		if g.LootMethod == 2 {
			b.WriteU64(g.MasterLooter)
		} else {
			b.WriteU64(0)
		}
		b.WriteU8(g.LootThreshold)
		b.WriteU8(g.DungeonDiff)
		b.WriteU8(g.RaidDiff)
		if g.RaidDiff >= 2 {
			b.WriteU8(1)
		} else {
			b.WriteU8(0)
		}
	}
	return b.Bytes()
}

func groupGUID(low uint64) uint64 {
	if low == 0 {
		return 0 // ObjectGuid ctor (ObjectGuid.h:131): zero counter is the empty GUID
	}
	return low | (uint64(0x1F50) << 48)
}

// buildGroupInvite builds SMSG_GROUP_INVITE sent to the invited player.
// flag: 1 = valid invite, 0 = already in group notification.
// Mirrors GroupHandler.cpp:149 and GroupHandler.cpp:207.
func buildGroupInvite(flag uint8, inviterName string) []byte {
	b := protocol.NewBuffer(2 + len(inviterName) + 8)
	b.WriteU8(flag)
	b.WriteCString(inviterName)
	b.WriteU32(0) // unk
	b.WriteU8(0)  // count
	b.WriteU32(0) // unk
	return b.Bytes()
}

// -----------------------------------------------------------------
// Server helpers
// -----------------------------------------------------------------

func (s *Server) findGroupByID(id uint64) *groupState {
	s.groupsMu.RLock()
	defer s.groupsMu.RUnlock()
	return s.groups[id]
}

// groupMemberOutOfRange mirrors the recipient filter in
// Group::UpdatePlayerOutOfRange (Group.cpp:1807-1819): a member receives the
// stat delta when it is not in the same map instance as the changed player
// (WorldObject::IsInMap compares map objects, so a different instance counts
// as out-of-range) or lies beyond the member's sight range. The check is a
// plain body-distance check, not the visibility notifier: IsWithinDist
// reads the member's own position (Object.cpp:1233-1235), so no seer leg
// applies here — a farsight-bound member is classified on its body, and
// its in-range values still arrive through the seer-gated update packets.
// IsWithinDist(..., false) is 2D (Object.cpp:1163-1166) and adds both
// combat reaches (Object.cpp:1149-1152, 1.5 each for players); the sight
// range is the map's visibility range (Object.cpp:1544-1556, the no-arg
// GetSightRange falls through to GetMap()->GetVisibilityRange), not a
// flat 100 yards — instance and battleground maps see further.
func (s *Server) groupMemberOutOfRange(owner, target *session) bool {
	if target == nil || target.player == nil || owner == nil || owner.player == nil {
		return false
	}
	if target.player.Map != owner.player.Map || target.player.InstanceID != owner.player.InstanceID {
		return true
	}
	sightRange := 100.0
	if s != nil {
		sightRange = s.visibilityRangeForMap(owner.player.Map)
	}
	memberReach := target.player.CombatReach
	if memberReach == 0 {
		memberReach = 1.5
	}
	ownerReach := owner.player.CombatReach
	if ownerReach == 0 {
		ownerReach = 1.5
	}
	// !IsWithinDist is >= at the bound: IsInDist2d is strict <
	// on the squared distance (Position.h:143), so a member
	// exactly at sightRange+reaches is out of range.
	return distance2D(target.player.X, target.player.Y,
		owner.player.X, owner.player.Y) >= sightRange+float64(memberReach+ownerReach)
}

// sendGroupStatsToOutOfRange mirrors Group::UpdatePlayerOutOfRange
// (Group.cpp:1807): an already-built SMSG_PARTY_MEMBER_STATS delta goes to
// every group member except the changed player that cannot see them.
func (s *Server) sendGroupStatsToOutOfRange(owner *session, packet []byte) {
	if s == nil || owner == nil || owner.groupID == 0 || len(packet) == 0 {
		return
	}
	s.groupsMu.RLock()
	group := s.groups[owner.groupID]
	var members []groupMember
	if group != nil {
		members = append([]groupMember(nil), group.Members...)
	}
	s.groupsMu.RUnlock()
	for _, member := range members {
		if member.GUID == owner.playerGUID {
			continue
		}
		target := s.findSessionByGUID(member.GUID)
		if !s.groupMemberOutOfRange(owner, target) {
			continue
		}
		_ = target.write(uint16(protocol.OpcodeSMSG_PARTY_MEMBER_STATS), packet, true)
	}
}

// currentGroupStatsChanged snapshots every value the SMSG_PARTY_MEMBER_STATS
// delta packet can carry, sourced exactly like the FULL answer in
// handleRequestPartyMemberStats (GroupHandler.cpp:920-1000).
func (s *session) currentGroupStatsChanged(ctx context.Context) protocol.PartyMemberStatsChanged {
	var cur protocol.PartyMemberStatsChanged
	if s == nil || s.player == nil {
		return cur
	}
	tp := s.player
	cur.GUID = s.playerGUID
	powerType := playerPowerType(tp)
	cur.PowerType = powerType
	if int(powerType) < len(tp.Powers) {
		cur.CurrentPower = uint16(tp.Powers[powerType])
		cur.MaximumPower = uint16(tp.MaxPowers[powerType])
	}
	cur.Health = tp.Health
	cur.MaximumHealth = tp.MaxHealth
	cur.Level = uint16(tp.Level)
	cur.Zone = uint16(tp.Zone)
	cur.X = uint16(tp.X)
	cur.Y = uint16(tp.Y)
	auraMask, auras := groupAuraEntries(s.loadedAuras(), s.playerGUID)
	cur.AuraMask = auraMask
	cur.Auras = auras
	pet := s.groupPetStats(ctx, s)
	cur.PetGUID = pet.guid
	cur.PetName = pet.name
	cur.PetModelID = pet.model
	cur.PetHealth = pet.health
	cur.PetMaximumHealth = pet.maxHealth
	cur.PetPowerType = pet.powerType
	cur.PetCurrentPower = pet.currentPower
	cur.PetMaximumPower = pet.maxPower
	cur.PetAuraMask = pet.auraMask
	cur.PetAuras = pet.auras
	if tp.VehicleGUID != 0 && s.server != nil {
		if kit := s.server.getVehicleKit(tp.Map, tp.InstanceID, tp.VehicleGUID); kit != nil {
			if _, seat, _ := kit.GetSeatForPassenger(s.playerGUID); seat != nil {
				cur.VehicleSeatID = seat.ID
			}
		}
	}
	cur.Status = memberStatusOnline
	if tp.Health == 0 {
		if tp.PlayerFlags&playerFlagGhost != 0 {
			cur.Status |= memberStatusGhost
		} else {
			cur.Status |= memberStatusDead
		}
	}
	if tp.PVPFlags&0x01 != 0 {
		cur.Status |= memberStatusPvP
	}
	if tp.PVPFlags&0x04 != 0 {
		cur.Status |= memberStatusPvPFFA
	}
	if tp.PlayerFlags&playerFlagAFK != 0 {
		cur.Status |= memberStatusAFK
	}
	if tp.PlayerFlags&playerFlagDND != 0 {
		cur.Status |= memberStatusDND
	}
	return cur
}

// groupStatsDeltaMask diffs the last pushed snapshot against the current
// values and returns the SMSG_PARTY_MEMBER_STATS update mask. STATUS and ZONE
// are deliberately excluded: no core C++ call site ever sets those flags
// (only the FULL request path carries them).
func groupStatsDeltaMask(prev, cur *protocol.PartyMemberStatsChanged) uint32 {
	var mask uint32
	if cur.Health != prev.Health {
		mask |= protocol.GroupUpdateFlagCurrentHealth
	}
	if cur.MaximumHealth != prev.MaximumHealth {
		mask |= protocol.GroupUpdateFlagMaximumHealth
	}
	if cur.PowerType != prev.PowerType {
		mask |= protocol.GroupUpdateFlagPowerType
	}
	if cur.CurrentPower != prev.CurrentPower {
		mask |= protocol.GroupUpdateFlagCurrentPower
	}
	if cur.MaximumPower != prev.MaximumPower {
		mask |= protocol.GroupUpdateFlagMaximumPower
	}
	if cur.Level != prev.Level {
		mask |= protocol.GroupUpdateFlagLevel
	}
	if cur.X != prev.X || cur.Y != prev.Y {
		mask |= protocol.GroupUpdateFlagPosition
	}
	if cur.AuraMask != prev.AuraMask || cur.Auras != prev.Auras {
		mask |= protocol.GroupUpdateFlagAuras
	}
	if cur.PetGUID != prev.PetGUID {
		mask |= protocol.GroupUpdateFlagPetGUID
	}
	if cur.PetName != prev.PetName {
		mask |= protocol.GroupUpdateFlagPetName
	}
	if cur.PetModelID != prev.PetModelID {
		mask |= protocol.GroupUpdateFlagPetModelID
	}
	if cur.PetHealth != prev.PetHealth {
		mask |= protocol.GroupUpdateFlagPetCurrentHealth
	}
	if cur.PetMaximumHealth != prev.PetMaximumHealth {
		mask |= protocol.GroupUpdateFlagPetMaximumHealth
	}
	if cur.PetPowerType != prev.PetPowerType {
		mask |= protocol.GroupUpdateFlagPetPowerType
	}
	if cur.PetCurrentPower != prev.PetCurrentPower {
		mask |= protocol.GroupUpdateFlagPetCurrentPower
	}
	if cur.PetMaximumPower != prev.PetMaximumPower {
		mask |= protocol.GroupUpdateFlagPetMaximumPower
	}
	if cur.PetAuraMask != prev.PetAuraMask || cur.PetAuras != prev.PetAuras {
		mask |= protocol.GroupUpdateFlagPetAuras
	}
	if cur.VehicleSeatID != prev.VehicleSeatID {
		mask |= protocol.GroupUpdateFlagVehicleSeat
	}
	return mask
}

// flushGroupMemberStats runs on the world tick and mirrors
// Player::SendUpdateToOutOfRangeGroupMembers (Player.cpp:23054) on
// Player::Update's 5s m_groupUpdateTimer (Player.cpp:1349-1354): each grouped
// player pushes accumulated stat deltas to the group members that cannot see
// them, then the mask resets.
func (s *Server) flushGroupMemberStats(ctx context.Context, now time.Time) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	grouped := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.playerLoaded && sess.player != nil && sess.groupID != 0 {
			grouped = append(grouped, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range grouped {
		sess.observeGroupAuraChanges()
		if !now.Before(sess.groupStatsDue) {
			sess.flushGroupMemberStatsOnce(ctx, now)
		}
	}
}

// observeGroupAuraChanges accumulates Unit::UpdateAuraForGroup
// (Unit.cpp:10974-10999) changed slots since the last observation: the
// grouped player's visible auras and the controlled pet's (SUMMON_PET /
// HUNTER_PET, Pet.h:53) when its owner is grouped. Slots >= 64 still set
// the group flag; the raid mask bit is slot&63, matching the compiled
// 1<<slot shift, and the entry loop caps at MAX_AURAS_GROUP_UPDATE.
func (s *session) observeGroupAuraChanges() {
	if s.server == nil || s.player == nil {
		return
	}
	cur := make(map[uint8]uint32)
	for _, aura := range s.loadedAuras() {
		if clientVisibleAura(aura) {
			cur[aura.Slot] = aura.SpellID
		}
	}
	petCur := make(map[uint8]uint32)
	if s.player.PetGUID != 0 {
		controlled := true
		if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, s.player.PetGUID); motion != nil {
			controlled = motion.PetType == petTypeSummon || motion.PetType == petTypeHunter
		}
		if controlled {
			s.server.auraMu.Lock()
			for _, aura := range s.server.activeCreatureAuras[creatureAuraKeyForPlayer(*s.player, s.player.PetGUID)] {
				if clientVisibleAura(aura) {
					petCur[aura.Slot] = aura.SpellID
				}
			}
			s.server.auraMu.Unlock()
		}
	}
	if !s.grpAuraSeenInit {
		s.grpAuraSeen, s.grpPetAuraSeen = cur, petCur
		s.grpAuraSeenInit = true
		return
	}
	accumulate := func(prev, next map[uint8]uint32, mask *uint64, pending *bool) {
		for slot, spellID := range next {
			if prev[slot] != spellID {
				*pending = true
				*mask |= uint64(1) << (slot & 63)
			}
		}
		for slot := range prev {
			if _, ok := next[slot]; !ok {
				*pending = true
				*mask |= uint64(1) << (slot & 63)
			}
		}
	}
	accumulate(s.grpAuraSeen, cur, &s.grpAuraPendMask, &s.grpAuraPend)
	accumulate(s.grpPetAuraSeen, petCur, &s.grpPetAuraPendMask, &s.grpPetAuraPend)
	s.grpAuraSeen, s.grpPetAuraSeen = cur, petCur
}

func (s *session) flushGroupMemberStatsOnce(ctx context.Context, now time.Time) {
	s.groupStatsDue = now.Add(5 * time.Second)
	if s.server == nil || s.player == nil {
		return
	}
	cur := s.currentGroupStatsChanged(ctx)
	if !s.groupStatsInit {
		s.groupStatsSnapshot = cur
		s.groupStatsInit = true
		s.grpAuraPendMask, s.grpPetAuraPendMask = 0, 0
		s.grpAuraPend, s.grpPetAuraPend = false, false
		return
	}
	mask := groupStatsDeltaMask(&s.groupStatsSnapshot, &cur)
	// The aura arms carry the accumulated changed-slot mask, not the
	// current mask: removed slots ride as spell-0 entries and a net-zero
	// apply+remove inside the window still sets the flag
	// (GroupHandler.cpp:812-823, 894-905).
	changedAuraMask := s.grpAuraPendMask
	changedPetAuraMask := s.grpPetAuraPendMask
	for slot := 0; slot < 64; slot++ {
		if s.groupStatsSnapshot.Auras[slot] != cur.Auras[slot] {
			changedAuraMask |= uint64(1) << uint(slot)
		}
		if s.groupStatsSnapshot.PetAuras[slot] != cur.PetAuras[slot] {
			changedPetAuraMask |= uint64(1) << uint(slot)
		}
	}
	if s.grpAuraPend || changedAuraMask != 0 {
		mask |= protocol.GroupUpdateFlagAuras
	}
	if s.grpPetAuraPend || changedPetAuraMask != 0 {
		mask |= protocol.GroupUpdateFlagPetAuras
	}
	s.grpAuraPendMask, s.grpPetAuraPendMask = 0, 0
	s.grpAuraPend, s.grpPetAuraPend = false, false
	if mask == 0 {
		return
	}
	s.groupStatsSnapshot = cur
	cur.AuraMask = changedAuraMask
	cur.PetAuraMask = changedPetAuraMask
	cur.UpdateFlags = mask
	s.server.sendGroupStatsToOutOfRange(s, protocol.BuildPartyMemberStatsChanged(cur))
}

func (s *Server) findGroupByDBID(id uint64) *groupState {
	s.groupsMu.RLock()
	defer s.groupsMu.RUnlock()
	for _, group := range s.groups {
		if group != nil && uint64(group.DBID) == id {
			return group
		}
	}
	return nil
}

func (s *Server) getGroup(id uint64) *groupState {
	return s.findGroupByID(id)
}

// removeSessionFromGroup detaches a logging-out session from its group
// WITHOUT removing the member: Group::RemoveMember is never called on
// logout (Group.cpp:565-749 runs only on explicit leave/kick), so the
// member slot stays in m_memberSlots, the group survives all-offline, no
// OnGroupRemoveMember/OnGroupDisband Lua events fire, and no leader is
// promoted. WorldSession::LogoutPlayer (WorldSession.cpp:600-607) instead
// sends the group update, recomputes the enchanting level, and — when the
// logging-out player is the leader — starts the 2-minute leader-offline
// timer (Group::StartLeaderOfflineTimer, Group.cpp:2739-2744); the world
// tick promotes a new leader only when that timer expires
// (updateGroupLeaderOfflineTimers). Relog reattaches through
// loadPlayerGroup, which clears the timer (CharacterHandler.cpp:865).
func (s *Server) removeSessionFromGroup(member *session) {
	if s == nil || member == nil || member.groupID == 0 {
		return
	}
	g := s.findGroupByID(member.groupID)
	if g == nil {
		member.groupID = 0
		member.pendingGroupLeader = 0
		return
	}
	s.groupsMu.Lock()
	inGroup := false
	for _, value := range g.Members {
		if value.GUID == member.playerGUID {
			inGroup = true
			break
		}
	}
	// WorldSession logout (WorldSession.cpp:604) recomputes
	// m_maxEnchantingLevel over the remaining online members; the full
	// recompute matches.
	refreshGroupMaxEnchantingLevel(s, g)
	if inGroup && g.LeaderGUID == member.playerGUID {
		g.leaderOfflineSince = time.Now()
	}
	member.groupID = 0
	member.pendingGroupLeader = 0
	s.groupsMu.Unlock()
	// Group::SendUpdate (WorldSession.cpp:602-603): the remaining members
	// see the leader go offline (status 0 in the list); nothing is sent to
	// the logging-out player.
	s.broadcastGroupList(g)
}

// updateGroupLeaderOfflineTimers mirrors GroupMgr::Update
// (GroupMgr.cpp:112-117) driving Group::Update (Group.cpp:101-148): a
// group whose leader has been offline for 2 minutes promotes a new leader
// via SelectNewPartyOrRaidLeader (Group.cpp:116-147) — the main assistant
// first in raids, else the first connected member — and sends the group
// update. With nobody connected the timer simply lapses with no promotion
// (C++ finds no newLeader and clears m_isLeaderOffline). BG groups never
// tick (Group.cpp:103 gates on GROUPTYPE_NORMAL/RAID).
func (s *Server) updateGroupLeaderOfflineTimers(now time.Time) {
	if s == nil {
		return
	}
	s.groupsMu.RLock()
	var due []*groupState
	for _, g := range s.groups {
		if g != nil && !g.leaderOfflineSince.IsZero() && !g.isBattleRaid() &&
			!now.Before(g.leaderOfflineSince.Add(2*time.Minute)) {
			due = append(due, g)
		}
	}
	s.groupsMu.RUnlock()
	for _, g := range due {
		s.groupsMu.Lock()
		if g.leaderOfflineSince.IsZero() {
			s.groupsMu.Unlock()
			continue
		}
		g.leaderOfflineSince = time.Time{}
		var candidate uint64
		if g.IsRaid {
			for _, m := range g.Members {
				if !g.isAssistant(m.GUID) {
					continue
				}
				if cs := s.findSessionByGUID(m.GUID); cs != nil && cs.player != nil {
					candidate = m.GUID
					break
				}
			}
		}
		if candidate == 0 {
			for _, m := range g.Members {
				if cs := s.findSessionByGUID(m.GUID); cs != nil && cs.player != nil {
					candidate = m.GUID
					break
				}
			}
		}
		s.groupsMu.Unlock()
		if candidate != 0 {
			// setGroupLeader runs the full Group::ChangeLeader arm and
			// broadcasts the updated list (Group::SelectNewPartyOrRaidLeader
			// calls ChangeLeader then SendUpdate, Group.cpp:141-143). With
			// nobody connected C++ finds no newLeader and sends nothing.
			s.setGroupLeader(g, candidate)
		}
	}
}

func (s *Server) broadcastGroupList(g *groupState) {
	// Snapshot the member sessions under RLock first: buildGroupList
	// resolves each other member via findSessionByGUID, which takes
	// sessionsMu.RLock, so building under this lock nests the read lock
	// and deadlocks whenever a writer is queued behind it.
	var targets []*session
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess.groupID == g.ID && sess.worldReady.Load() {
			targets = append(targets, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range targets {
		counter := atomic.AddUint32(&g.counter, 1) - 1
		pkt := buildGroupList(s, g, sess.playerGUID, counter)
		_ = sess.write(uint16(protocol.OpcodeSMSG_GROUP_LIST), pkt, true)
	}
	// Group::BroadcastGroupUpdate (Group.cpp:2393-2406) forces a
	// UNIT_FIELD_BYTES_2 + UNIT_FIELD_FACTIONTEMPLATE values update
	// for every member (ForceValuesUpdateAtIndex, Object.cpp:1795):
	// both fields are rebuilt per viewer under
	// AllowTwoSideInteractionGroup (Unit.cpp:13933-13955), so a
	// membership change must re-send them even though the stored
	// values did not change.
	for _, sess := range targets {
		if sess.player == nil {
			continue
		}
		fields := map[int]uint32{
			unitFieldBytes2:  uint32(sess.player.SheathState) | uint32(sess.player.PVPFlags)<<8 | uint32(sess.player.ShapeshiftForm)<<24,
			unitFieldFaction: sess.effectiveFactionTemplate(sess.player.Race),
		}
		if packet, err := s.buildPlayerValuesUpdate(sess.playerGUID, fields); err == nil && packet != nil {
			_ = sess.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
		s.broadcastPlayerValuesUpdateFromSession(sess, fields)
	}
}

func (s *Server) broadcastToGroup(groupID uint64, opcode uint16, payload []byte) {
	if groupID == 0 {
		return
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for sess := range s.sessions {
		if sess.groupID == groupID && sess.worldReady.Load() {
			_ = sess.write(opcode, payload, true)
		}
	}
}

func (s *Server) getGroupSessions(groupID uint64) []*session {
	if groupID == 0 {
		return nil
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	var list []*session
	for sess := range s.sessions {
		if sess.groupID == groupID {
			list = append(list, sess)
		}
	}
	return list
}

// -----------------------------------------------------------------
// Handlers
// -----------------------------------------------------------------

// effectiveInviteGroup mirrors the battleground arms of
// WorldSession::HandleGroupInviteOpcode (GroupHandler.cpp:137-148): a player
// whose current group is a battleground raid invites from — and is checked
// against — their original pre-BG group instead (Player::GetOriginalGroup).
// Nil when the player has no original group (groupless before the BG).
func (s *Server) effectiveInviteGroup(sess *session) *groupState {
	if s == nil || sess == nil || sess.groupID == 0 {
		return nil
	}
	g := s.findGroupByID(sess.groupID)
	if g == nil {
		return nil
	}
	if g.isBGGroup() {
		return s.findGroupByID(sess.originalGroupID)
	}
	return g
}

// handleGroupInvite processes CMSG_GROUP_INVITE (0x06E).
// TrinityCore: WorldSession::HandleGroupInviteOpcode.
func (s *session) handleGroupInvite(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	// Wire (GroupHandler.cpp:66-67): CString name then a skipped uint32. A
	// truncated packet throws in C++ and the handler drops it silently; only
	// a present-but-empty name answers ERR_BAD_PLAYER_NAME_S.
	memberName, err := r.ReadCString()
	if err != nil {
		return true
	}
	if _, err = r.ReadU32(); err != nil {
		return true
	}
	if memberName == "" {
		return s.sendPartyResult(partyOpInvite, memberName, errBadPlayerNameS)
	}

	// Can't invite yourself
	if toLower(memberName) == toLower(s.player.Name) {
		return s.sendPartyResult(partyOpInvite, memberName, errBadPlayerNameS)
	}

	invitedSess := s.server.findSessionByName(memberName)
	if invitedSess == nil || invitedSess.player == nil {
		return s.sendPartyResult(partyOpInvite, memberName, errBadPlayerNameS)
	}

	// Restrict invite to GMs (GroupHandler.cpp:96 — GM.AllowInvite, default false).
	// C++ gates on Player::IsGameMaster (Player.h:959, PLAYER_EXTRA_GM_ON),
	// not the account security level: a sec>0 player with GM mode off is
	// not a game master here, and a GM-on inviter is exempt even at sec 0.
	if !s.server.Config.GMAllowInvite && !chatGMMode(s) && chatGMMode(invitedSess) {
		return s.sendPartyResult(partyOpInvite, memberName, errBadPlayerNameS)
	}

	// Can't group with the opposite faction (AllowTwoSide.Interaction.Group, default false).
	// Same IsGameMaster form as the GM gate above (GroupHandler.cpp:103).
	if !chatGMMode(s) && !s.server.Config.AllowTwoSideInteractionGroup &&
		playerTeam(s.player.Race) != playerTeam(invitedSess.player.Race) {
		return s.sendPartyResult(partyOpInvite, memberName, errPlayerWrongFaction)
	}

	// Both inside different instances of the same map
	if s.player.InstanceID != 0 && invitedSess.player.InstanceID != 0 &&
		s.player.InstanceID != invitedSess.player.InstanceID && s.player.Map == invitedSess.player.Map {
		return s.sendPartyResult(partyOpInvite, memberName, errTargetNotInInstanceS)
	}

	// The invited player sits in an instance tuned to a different dungeon
	// difficulty (GroupHandler.cpp:130)
	if invitedSess.player.InstanceID != 0 && invitedSess.player.DungeonDifficulty != s.player.DungeonDifficulty {
		return s.sendPartyResult(partyOpInvite, memberName, errIgnoringYouS)
	}

	// The invited player ignored the inviter
	if s.server.chatIgnoredBy(invitedSess.playerGUID, s.playerGUID) {
		return s.sendPartyResult(partyOpInvite, memberName, errIgnoringYouS)
	}

	// Party level requirement (World.cpp:680, default 1), waived when the
	// invited player lists the inviter as a friend
	if !s.server.socialHasFriend(invitedSess.playerGUID, s.playerGUID) &&
		s.server.Config.PartyLevelReq > 0 && uint32(s.player.Level) < s.server.Config.PartyLevelReq {
		return s.sendPartyResult(partyOpInvite, memberName, errInviteRestricted)
	}

	// GroupHandler.cpp:137-148: a BG-raid member invites from (and is
	// checked against) their original pre-BG group, not the BG raid.
	inviterGroup := s.server.effectiveInviteGroup(s)
	inviteeGroup := s.server.effectiveInviteGroup(invitedSess)

	// Invited player already in a group or has a pending invite. C++ runs
	// this check (GroupHandler.cpp:149-168) BEFORE the inviter's own group
	// permission check, so a pending invitee inviting an already-grouped
	// player gets ALREADY_IN_GROUP, not the pending arm's silent drop.
	if inviteeGroup != nil || invitedSess.pendingGroupLeader != 0 {
		_ = s.sendPartyResult(partyOpInvite, memberName, errAlreadyInGroupS)
		if inviteeGroup != nil {
			_ = invitedSess.write(uint16(protocol.OpcodeSMSG_GROUP_INVITE), buildGroupInvite(0, s.player.Name), true)
		}
		return true
	}

	// The inviter is themselves only invited (GroupHandler.cpp:143-156): C++
	// invites into that pending group — silently dropped while it is
	// uncreated, ERR_NOT_LEADER once the inviter's inviter formed it. A BG
	// inviter with an original group is not in this arm: their group is the
	// original group, checked below.
	if inviterGroup == nil && s.pendingGroupLeader != 0 {
		if leaderSess := s.server.findSessionByGUID(s.pendingGroupLeader); leaderSess != nil && s.server.effectiveInviteGroup(leaderSess) != nil {
			return s.sendPartyResult(partyOpInvite, "", errNotLeader)
		}
		return true
	}

	// Inviting player must be leader or assistant if already in a group
	if inviterGroup != nil {
		g := inviterGroup
		if !g.isLeaderOrAssistant(s.playerGUID) {
			return s.sendPartyResult(partyOpInvite, "", errNotLeader)
		} else if s.server.groupSlotFull(ctx, g) {
			return s.sendPartyResult(partyOpInvite, "", errGroupFull)
		}
	}

	// Set the pending invite on the target player
	invitedSess.pendingGroupLeader = s.playerGUID

	// Eluna GROUP_EVENT_ON_MEMBER_INVITE (2): C++ Group::AddInvite fires
	// OnGroupInviteMember (Group.cpp:351). When the inviter has no group yet,
	// C++ builds an ephemeral Group and fires once for the leader (via
	// AddLeaderInvite) and once for the invitee; with an existing group it
	// fires only for the invitee.
	if inviterGroup != nil {
		s.server.triggerGroupEvent(scripting.GroupEventOnMemberInvite, groupLuaObject(s.server, inviterGroup), invitedSess.playerGUID)
	} else {
		ephemeral := scripting.NewGroupObject(groupGUID(0), scripting.GroupLive{
			Load: func() (scripting.GroupSnapshot, bool) {
				return scripting.GroupSnapshot{
					LeaderGUID: s.playerGUID,
					Members:    []scripting.GroupMemberLive{{GUID: s.playerGUID}},
				}, true
			},
			Players: s.server.luaPlayers,
		})
		s.server.triggerGroupEvent(scripting.GroupEventOnMemberInvite, ephemeral, s.playerGUID)
		s.server.triggerGroupEvent(scripting.GroupEventOnMemberInvite, ephemeral, invitedSess.playerGUID)
		// LFGGroupScript::OnInviteMember (LFGScripts.cpp:231-245): a queued
		// leader forming a new group via invite leaves the LFG queue.
		// LeaveLfg runs the full state switch, not just the QUEUED arm:
		// a leader mid-proposal is marked DENY and the proposal is
		// removed declined (LFGMgr.cpp:754-779), while a leader in any
		// other non-queued state is a no-op here.
		if s.server.Features != nil && s.server.Features.LFG != nil &&
			s.server.Features.LFG.GetOptions()&(LFGOptionEnableDungeonFinder|LFGOptionEnableRaidBrowser) != 0 {
			if s.server.Features.LFG.Leave(s.playerGUID) {
				_ = s.sendLFGUpdatePlayer(LFGUpdateRemovedFromQueue, LFGQueueEntry{GUID: s.playerGUID, State: LFGStateNone})
			} else if prop := s.server.Features.LFG.DeclineProposalForPlayer(s.playerGUID); prop != nil {
				s.server.sendLFGProposalDeclined(prop)
			}
		}
	}

	// Send SMSG_GROUP_INVITE to invited player
	_ = invitedSess.write(uint16(protocol.OpcodeSMSG_GROUP_INVITE), buildGroupInvite(1, s.player.Name), true)
	// Tell inviter that invite was sent OK
	return s.sendPartyResult(partyOpInvite, memberName, errPartyResultOK)
}

// handleGroupAccept processes CMSG_GROUP_ACCEPT (0x072).
// TrinityCore: WorldSession::HandleGroupAcceptOpcode.
func (s *session) handleGroupAccept(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.pendingGroupLeader == 0 {
		return true
	}
	// Wire (GroupHandler.cpp:221): the leading u32 is skipped, but a
	// truncated packet throws in C++ and the handler drops it silently.
	if len(payload) < 4 {
		return true
	}
	leaderGUID := s.pendingGroupLeader
	s.pendingGroupLeader = 0

	// Can't accept your own invite
	if leaderGUID == s.playerGUID {
		return true
	}

	leaderSess := s.server.findSessionByGUID(leaderGUID)

	srv := s.server
	var createdLeaderSess *session
	srv.groupsMu.Lock()

	var g *groupState
	if leaderSess != nil && leaderSess.groupID != 0 {
		// GroupHandler.cpp:137-148: a BG-raid leader's invite belongs to
		// their original pre-BG group, not the BG raid (direct map access:
		// groupsMu is held here, so no effectiveInviteGroup RLock). With
		// no original group the BG raid itself stays the target, as before:
		// the C++ ephemeral invite group has no Go model, and forming a
		// new group here would clobber the leader's BG-raid link.
		g = srv.groups[leaderSess.groupID]
		if g != nil && g.isBGGroup() {
			if og := srv.groups[leaderSess.originalGroupID]; og != nil {
				g = og
			}
		}
	}
	if g == nil {
		// C++ resolves the invite group off the invitee's pending invite
		// (Player::GetGroupInvite), not off the leader's session — a
		// zoning/offline leader still leaves the group and its IsFull arm
		// reachable (HandleGroupAcceptOpcode checks IsFull before the
		// leader-offline/not-created handling).
		for _, grp := range srv.groups {
			if grp.LeaderGUID == leaderGUID {
				g = grp
				break
			}
		}
	}

	if g == nil {
		// Forming a new group needs the leader present; joining an
		// existing group does not (HandleGroupAcceptOpcode)
		if leaderSess == nil || leaderSess.player == nil {
			srv.groupsMu.Unlock()
			// HandleGroupAcceptOpcode (GroupHandler.cpp:253-257): an
			// uncreated group with an absent leader drops ALL its
			// invites (Group::RemoveAllInvites), not just the
			// acceptor's — a later reconnect must not resurrect the
			// co-invitees' pending invites.
			srv.sessionsMu.Lock()
			for sess := range srv.sessions {
				if sess.pendingGroupLeader == leaderGUID {
					sess.pendingGroupLeader = 0
				}
			}
			srv.sessionsMu.Unlock()
			return true
		}
		// Create new group
		g = &groupState{
			ID:            newGroupID(),
			DBID:          0,
			LeaderGUID:    leaderGUID,
			LootMethod:    3, // Group Loot default in retail / TrinityCore
			LootThreshold: 2, // uncommon
			LooterGUID:    leaderGUID,
			// Group::Create (Group.cpp:187-188) copies the leader's
			// difficulties; DUNGEON_DIFFICULTY_NORMAL and
			// RAID_DIFFICULTY_10MAN_NORMAL are both 0.
			DungeonDiff: leaderSess.player.DungeonDifficulty,
			RaidDiff:    leaderSess.player.RaidDifficulty,
		}
		g.Members = append(g.Members, groupMember{GUID: leaderGUID, Name: leaderSess.player.Name})
		refreshGroupMaxEnchantingLevel(srv, g)
		srv.groups[g.ID] = g
		// Group::AddMember (Group.cpp:444-445): a leader riding a BG raid
		// re-points the stashed original group at the new group and stays
		// in the raid; the leader's slot is already in the new group's roster.
		if leaderSess.originalGroupID != 0 && leaderSess.groupID != 0 {
			if cur := srv.groups[leaderSess.groupID]; cur != nil && cur.isBattleRaid() {
				leaderSess.originalGroupID = g.ID
				leaderSess.originalSubGroup = 0
			} else {
				leaderSess.groupID = g.ID
			}
		} else {
			leaderSess.groupID = g.ID
		}
		// Group::Create (Group.cpp:187-224) stores the group row and
		// AddMember(leader) stores the leader row at creation; without
		// them a runtime group never reloads (loadPlayerGroup keys on
		// group_member) and its members vanish at restart. The id is
		// MAX+1 under groupsMu, matching the calendar/auction pattern;
		// a failed groups-row insert leaves DBID 0 and the group stays
		// runtime-only, like the BG/LFG DBID-0 paths.
		if srv.CharactersStore != nil && srv.CharactersStore.DB != nil {
			var nextID int64
			if err := srv.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) + 1 FROM `groups`").Scan(&nextID); err == nil && nextID > 0 {
				if _, err := srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_INS_GROUP"), uint32(nextID), leaderGUID, g.LootMethod, g.LooterGUID, g.LootThreshold, 0, 0, 0, 0, 0, 0, 0, 0, g.GroupType, g.DungeonDiff, g.RaidDiff, g.MasterLooter); err == nil {
					g.DBID = uint32(nextID)
					_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_INS_GROUP_MEMBER"), g.DBID, leaderGUID, 0, 0, 0)
				}
			}
		}
		// Group::Create (Group.cpp:224) copies the leader's permanent
		// instance binds to the group (ConvertLeaderInstancesToGroup,
		// switchLeader=false), including the non-raid-dungeon takeover leg.
		srv.convertLeaderInstancesToGroup(ctx, leaderGUID, g, false, leaderSess)
		// Group::Create (Group.cpp:158) sets PLAYER_FLAGS_GROUP_LEADER on
		// the leader at creation; the update packet goes out after the
		// group lock is released, like setGroupLeader.
		leaderSess.player.PlayerFlags = UpdatePlayerGroupLeaderFlag(leaderSess.player.PlayerFlags, true)
		createdLeaderSess = leaderSess
	}

	// Group::IsFull arm (HandleGroupAcceptOpcode:243-247) fires before the
	// not-created handling, including when the leader is offline. The slot
	// count is DB-backed for persisted groups (see groupSlotFull).
	if srv.groupSlotFull(ctx, g) {
		srv.groupsMu.Unlock()
		_ = s.sendPartyResult(partyOpInvite, "", errGroupFull)
		return true
	}

	// Group::AddMember subgroup placement (Group.cpp:404-422): raid joiners
	// land in the first subgroup with a free slot.
	subGroup := uint8(0)
	if g.IsRaid {
		placed := false
		for i := uint8(0); i < 8; i++ {
			if g.countInSubGroup(i) < maxGroupSize {
				subGroup = i
				placed = true
				break
			}
		}
		if !placed {
			// AddMember false arm: no free subgroup. Unreachable past the
			// IsFull gate (under 40 members a subgroup is always free);
			// kept as the C++-exact backstop.
			srv.groupsMu.Unlock()
			return true
		}
	}

	g.Members = append(g.Members, groupMember{GUID: s.playerGUID, Name: s.player.Name, SubGroup: subGroup})
	// Group::AddMember (Group.cpp:462-466): joining a NON-raid group clears
	// all target icons — party members may set icons (no raid gate in
	// parties), so stale raid icons would otherwise survive the join.
	// The clear itself broadcasts nothing; clients learn the empty list
	// on their next 0xFF icon-list query (Group::SendTargetIconList).
	if !g.IsRaid {
		for i := range g.TargetIcons {
			g.TargetIcons[i] = 0
		}
	}
	refreshGroupMaxEnchantingLevel(srv, g)
	// Group::AddMember (Group.cpp:444-445): a BG-raid rider accepting an
	// invite into a normal group re-points the stashed original group at
	// it and stays in the raid; the roster append above already lists
	// them in the new group.
	if s.originalGroupID != 0 && s.groupID != 0 && !g.isBattleRaid() {
		if cur := srv.groups[s.groupID]; cur != nil && cur.isBattleRaid() {
			s.originalGroupID = g.ID
			s.originalSubGroup = subGroup
		} else {
			s.groupID = g.ID
		}
	} else {
		s.groupID = g.ID
	}
	groupObj := groupLuaObject(s.server, g)
	srv.groupsMu.Unlock()
	// Group::AddMember (Group.cpp:465) inserts the member row for every
	// non-BG join; DBID 0 (BG raids, LFG groups by design) skips it.
	if g.DBID != 0 && srv.CharactersStore != nil && srv.CharactersStore.DB != nil {
		_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_INS_GROUP_MEMBER"), g.DBID, s.playerGUID, 0, subGroup, 0)
	}
	// Group::AddMember (Group.cpp:486-488): a non-leader joiner of a
	// non-BG group resets their own instances (both difficulties),
	// including raid/heroic instances they are not permanently bound to,
	// unless they are currently inside one of them. GROUP_JOIN sends no
	// SMSG_INSTANCE_RESET, so the reset map ids are discarded.
	if g.LeaderGUID != s.playerGUID && !g.isBattleRaid() {
		_ = s.resetCharacterBindsNotify(ctx, s.playerGUID, s.player.DungeonDifficulty, false, false, false)
		_ = s.resetCharacterBindsNotify(ctx, s.playerGUID, s.player.RaidDifficulty, false, true, false)
	}
	// Group::AddMember (Group.cpp:490-500): a non-leader joiner of a
	// non-BG group at level 70+ (LEVELREQUIREMENT_HEROIC, Map.h:260)
	// takes the group's difficulties, with a MSG_SET_*_DIFFICULTY echo
	// per changed difficulty.
	if g.LeaderGUID != s.playerGUID && !g.isBattleRaid() && s.player.Level >= 70 {
		if s.player.DungeonDifficulty != g.DungeonDiff {
			s.player.DungeonDifficulty = g.DungeonDiff
			s.sendDungeonDifficulty(g.DungeonDiff, true)
		}
		if s.player.RaidDifficulty != g.RaidDiff {
			s.player.RaidDifficulty = g.RaidDiff
			s.sendRaidDifficulty(g.RaidDiff, true)
		}
	}
	if createdLeaderSess != nil {
		createdLeaderSess.sendPlayerUpdate()
	}

	// Group::AddMember (Group.cpp:451): re-adding a player recomputes instance
	// validity — rejoining the same group inside a dungeon cancels a running
	// homebind countdown when the group is bound to this instance.
	s.instanceValid = s.checkInstanceValidity(ctx, g)

	// LFGGroupScript::OnAddMember (LFGScripts.cpp:143-181): a queued player
	// joining a group leaves the LFG queue. The per-group bookkeeping
	// (SetGroup/AddPlayerToGroup/SetLeader) has no Go counterpart — Go keeps
	// no per-group LFG data.
	if srv.Features != nil && srv.Features.LFG != nil &&
		srv.Features.LFG.GetOptions()&(LFGOptionEnableDungeonFinder|LFGOptionEnableRaidBrowser) != 0 &&
		srv.Features.LFG.Leave(s.playerGUID) {
		_ = s.sendLFGUpdatePlayer(LFGUpdateRemovedFromQueue, LFGQueueEntry{GUID: s.playerGUID, State: LFGStateNone})
	}

	// LFGGroupScript::OnAddMember second arm: a group in QUEUED state
	// leaves the queue when a member joins by invite. A mid-dungeon
	// group that re-queued restores its dungeon state instead of NONE
	// (LeaveLfg QUEUED arm, LFGMgr.cpp:726-748, OldState leg; Go's group
	// state never leaves DUNGEON on re-queue, so the group's own LFGState
	// is the restore state). The joiner is excluded: C++ runs the leave
	// arms before SetGroup/AddPlayerToGroup, so the joiner is not yet
	// group LFG membership.
	if srv.Features != nil && srv.Features.LFG != nil &&
		srv.Features.LFG.GetOptions()&(LFGOptionEnableDungeonFinder|LFGOptionEnableRaidBrowser) != 0 {
		restore := g.IsLFG && g.LFGDungeonID != 0 &&
			(g.LFGState == LFGStateDungeon || g.LFGState == LFGStateFinishedDungeon)
		if affected := srv.Features.LFG.LeaveQueuedGroup(g.ID, s.playerGUID, restore, g.LFGState); len(affected) > 0 {
			for _, guid := range affected {
				if ms := srv.findSessionByGUID(guid); ms != nil {
					_ = ms.sendLFGUpdateParty(LFGUpdateRemovedFromQueue, LFGQueueEntry{})
				}
			}
		}
	}

	srv.broadcastGroupList(g)
	// Group::AddMember (Group.cpp:504-505): the joiner seeds GROUP_UPDATE_FULL
	// on the update mask and pushes it to out-of-range members immediately —
	// party frames populate before the first 5s flush.
	s.pushFullGroupStats(ctx)
	// Eluna GROUP_EVENT_ON_MEMBER_ADD (1): C++ Group::AddMember fires
	// OnGroupAddMember after SendUpdate (Group.cpp:477). The leader joined via
	// AddLeaderInvite at invite time and never passes through AddMember, so
	// only the accepting member fires here.
	srv.triggerGroupEvent(scripting.GroupEventOnMemberAdd, groupObj, s.playerGUID)
	// Player::SetGroup (Player.cpp:22873-22885) ends with
	// UpdateObjectVisibility(false): the link change marks the joiner dirty
	// for the next visibility drain.
	if s.player != nil {
		srv.updateUnitVisibility(ctx, s.player.Map, s.player.InstanceID, s.playerGUID, s.player.X, s.player.Y, false)
	}
	return true
}

// pushFullGroupStats is the GROUP_UPDATE_FULL and UpdatePlayerOutOfRange pair of Group::AddMember (Group.cpp:504-505).
func (s *session) pushFullGroupStats(ctx context.Context) {
	s.groupStatsSnapshot = s.currentGroupStatsChanged(ctx)
	s.groupStatsInit = true
	s.groupStatsDue = time.Now().Add(5 * time.Second)
	full := s.groupStatsSnapshot
	full.UpdateFlags = protocol.GroupUpdateFullMask
	s.server.sendGroupStatsToOutOfRange(s, protocol.BuildPartyMemberStatsChanged(full))
}

// handleGroupDecline processes CMSG_GROUP_DECLINE (0x073).
// TrinityCore: WorldSession::HandleGroupDeclineOpcode.
func (s *session) handleGroupDecline(ctx context.Context, _ []byte) bool {
	if !s.playerLoaded || s.pendingGroupLeader == 0 {
		return true
	}
	leaderGUID := s.pendingGroupLeader
	s.pendingGroupLeader = 0

	// HandleGroupDeclineOpcode (GroupHandler.cpp:274-296) runs
	// UninviteFromGroup FIRST — the decline withdraws the invite and a
	// created group left with one member or fewer disbands — and only
	// then checks whether the leader is online for the SMSG_GROUP_DECLINE
	// notice. The old order returned early on an offline leader and
	// never ran the disband arm.
	var inviteGroup *groupState
	if leaderSess := s.server.findSessionByGUID(leaderGUID); leaderSess != nil && leaderSess.groupID != 0 {
		// GroupHandler.cpp:137-148 (G4): a BG-raid leader's invite belongs
		// to their original pre-BG group, not the BG raid; with no original
		// group the BG raid itself stays the target.
		inviteGroup = s.server.effectiveInviteGroup(leaderSess)
		if inviteGroup == nil {
			inviteGroup = s.server.findGroupByID(leaderSess.groupID)
		}
	} else {
		// Inviter offline: locate the group they lead by scan — the decline
		// only ever touches the inviter's own group (HandleGroupDeclineOpcode's
		// GetGroupInvite arm), never a group they merely belong to. A leader
		// holding both a BG raid and an original group invited from the
		// original, so prefer the non-BG group on a double match.
		s.server.groupsMu.RLock()
		for _, g := range s.server.groups {
			if g.LeaderGUID == leaderGUID && (inviteGroup == nil || (inviteGroup.isBGGroup() && !g.isBGGroup())) {
				inviteGroup = g
			}
		}
		s.server.groupsMu.RUnlock()
	}
	// Player::UninviteFromGroup (Player.cpp:2549-2563): a created group
	// left with one member or fewer disbands silently via Disband(true),
	// which skips SMSG_GROUP_DESTROYED. g.Members counts slots including
	// offline members (G41), matching GetMembersCount over m_memberSlots;
	// the uncreated-group arm needs no Go model (no ephemeral group
	// object: the pending invite was already cleared above).
	if inviteGroup != nil && len(inviteGroup.Members) <= 1 {
		s.server.disbandGroup(ctx, inviteGroup, true)
	}

	leaderSess := s.server.findSessionByGUID(leaderGUID)
	if leaderSess == nil || leaderSess.player == nil {
		return true
	}
	// SMSG_GROUP_DECLINE: player name cstring
	name := ""
	if s.player != nil {
		name = s.player.Name
	}
	b := protocol.NewBuffer(len(name) + 1)
	b.WriteCString(name)
	_ = leaderSess.write(uint16(protocol.OpcodeSMSG_GROUP_DECLINE), b.Bytes(), true)
	return true
}

// handleGroupUninvite processes CMSG_GROUP_UNINVITE (0x075) - by name.
// TrinityCore: WorldSession::HandleGroupUninviteOpcode.
func (s *session) handleGroupUninvite(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	name, err := r.ReadCString()
	if err != nil || name == "" || toLower(name) == toLower(s.player.Name) {
		return true
	}
	// Player::CanUninviteFromGroup (Player.cpp:24422-24424): no group
	// answers (PARTY_OP_UNINVITE, ERR_NOT_IN_GROUP).
	if s.groupID == 0 {
		return s.sendPartyResult(partyOpUninvite, "", errNotInGroup)
	}

	g := s.server.findGroupByID(s.groupID)
	if g != nil && g.IsLFG {
		// LFG groups: any member may open a kick vote — the LFG gates of
		// Player::CanUninviteFromGroup (Player.cpp:24426-24452) replace the
		// leader/battleground checks, and a passed gate starts a boot vote
		// (Group::RemoveMember returns early for LFG+KICK, Group.cpp:588)
		// instead of removing the member. The by-name path carries no
		// reason (GroupHandler.cpp:352-360).
		if res := s.canStartLFGBootVote(g); res != errPartyResultOK {
			return s.sendPartyResult(partyOpUninvite, "", res)
		}
		target := s.server.findSessionByName(name)
		if target == nil || !lfgBootTargetInGroup(g, target.playerGUID) {
			return s.sendPartyResult(partyOpUninvite, name, errTargetNotInGroup)
		}
		s.server.initLFGBoot(g, s.playerGUID, target.playerGUID, "")
		return true
	}
	if g == nil || !g.isLeaderOrAssistant(s.playerGUID) {
		return s.sendPartyResult(partyOpUninvite, "", errNotLeader)
	}

	// Player::CanUninviteFromGroup (Player.cpp:24457): no kicks from inside a
	// battleground
	if s.bgData.InstanceID != 0 {
		return s.sendPartyResult(partyOpUninvite, "", errInviteRestricted)
	}

	target := s.server.findSessionByName(name)
	if target == nil {
		// Group::GetMemberGUID (Group.cpp:2533) also matches offline members.
		return s.kickOfflineGroupMember(ctx, g, name, 0)
	}
	// HandleGroupUninviteOpcode (GroupHandler.cpp:352-360) checks group
	// membership before pending invites: only a member rides RemoveFromGroup;
	// a pending invite into this group is withdrawn instead, and anyone else
	// answers ERR_TARGET_NOT_IN_GROUP_S.
	if !groupHasMember(g, target.playerGUID) {
		if s.server.groupInviteeOf(target, g) {
			target.pendingGroupLeader = 0
			return true
		}
		return s.sendPartyResult(partyOpUninvite, name, errTargetNotInGroup)
	}
	return s.removeFromGroup(ctx, g, target, groupRemoveMethodKick)
}

// handleGroupUninviteGUID processes CMSG_GROUP_UNINVITE_GUID (0x076).
// TrinityCore: WorldSession::HandleGroupUninviteGuidOpcode.
func (s *session) handleGroupUninviteGUID(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	guid, err := r.ReadU64()
	if err != nil || guid == s.playerGUID {
		return true
	}
	// CMSG_GROUP_UNINVITE_GUID carries the kick reason after the guid
	// (GroupHandler.cpp:297); it rides into the boot proposal packet.
	reason, _ := r.ReadCString()
	// Player::CanUninviteFromGroup (Player.cpp:24422-24424): no group
	// answers (PARTY_OP_UNINVITE, ERR_NOT_IN_GROUP).
	if s.groupID == 0 {
		return s.sendPartyResult(partyOpUninvite, "", errNotInGroup)
	}

	g := s.server.findGroupByID(s.groupID)
	if g != nil && g.IsLFG {
		// LFG groups: any member may open a kick vote — the LFG gates of
		// Player::CanUninviteFromGroup (Player.cpp:24426-24452) replace the
		// leader/battleground checks, and a passed gate starts a boot vote
		// (Group::RemoveMember returns early for LFG+KICK, Group.cpp:588)
		// instead of removing the member.
		if res := s.canStartLFGBootVote(g); res != errPartyResultOK {
			return s.sendPartyResult(partyOpUninvite, "", res)
		}
		if !lfgBootTargetInGroup(g, guid) {
			return s.sendPartyResult(partyOpUninvite, "", errTargetNotInGroup)
		}
		s.server.initLFGBoot(g, s.playerGUID, guid, reason)
		return true
	}
	if g == nil || !g.isLeaderOrAssistant(s.playerGUID) {
		return s.sendPartyResult(partyOpUninvite, "", errNotLeader)
	}

	// Player::CanUninviteFromGroup (Player.cpp:24457): no kicks from inside a
	// battleground
	if s.bgData.InstanceID != 0 {
		return s.sendPartyResult(partyOpUninvite, "", errInviteRestricted)
	}

	target := s.server.findSessionByGUID(guid)
	if target == nil {
		// Group::IsMember (Group.cpp) also matches offline members.
		return s.kickOfflineGroupMember(ctx, g, "", guid)
	}
	if target.playerGUID == g.LeaderGUID {
		return s.sendPartyResult(partyOpUninvite, "", errNotLeader)
	}
	// HandleGroupUninviteGuidOpcode (GroupHandler.cpp:317-326) checks group
	// membership before pending invites: only a member rides RemoveFromGroup;
	// a pending invite into this group is withdrawn instead, and anyone else
	// answers ERR_TARGET_NOT_IN_GROUP_S.
	if !groupHasMember(g, target.playerGUID) {
		if s.server.groupInviteeOf(target, g) {
			target.pendingGroupLeader = 0
			return true
		}
		return s.sendPartyResult(partyOpUninvite, "", errTargetNotInGroup)
	}
	return s.removeFromGroup(ctx, g, target, groupRemoveMethodKick)
}

// groupHasMember reports whether guid holds a member slot in g.
func groupHasMember(g *groupState, guid uint64) bool {
	if g == nil {
		return false
	}
	for _, m := range g.Members {
		if m.GUID == guid {
			return true
		}
	}
	return false
}

// groupInviteeOf reports whether target holds a pending invite into g: the
// invite was issued by a session whose group is g. An invite issued while the
// inviter was groupless belongs to their ephemeral group, not g.
func (s *Server) groupInviteeOf(target *session, g *groupState) bool {
	if s == nil || target == nil || g == nil || target.pendingGroupLeader == 0 {
		return false
	}
	inviter := s.findSessionByGUID(target.pendingGroupLeader)
	return inviter != nil && inviter.groupID == g.ID
}

// kickOfflineGroupMember kicks an offline member of a DB-persisted group.
// Group::GetMemberGUID (Group.cpp:2533) and Group::IsMember match offline
// members in m_memberSlots and Player::RemoveFromGroup (Group.cpp:565-731)
// drops them: DB row delete, enchanting reevaluate, leader promotion, and a
// disband when fewer than 2 slots remain. Go's roster is online-only, so the
// group_member roster supplies the offline member; player-formed groups keep
// no offline roster (DBID 0) and answer ERR_TARGET_NOT_IN_GROUP_S. Exactly
// one of name/guid identifies the target.
func (s *session) kickOfflineGroupMember(ctx context.Context, g *groupState, name string, guid uint64) bool {
	srv := s.server
	if srv == nil || srv.CharactersStore == nil || srv.CharactersStore.DB == nil || g.DBID == 0 {
		return s.sendPartyResult(partyOpUninvite, name, errTargetNotInGroup)
	}
	db := srv.CharactersStore.DB
	var memberGUID uint64
	if guid != 0 {
		var one int64
		if err := db.QueryRowContext(ctx, `SELECT 1 FROM group_member WHERE guid = ? AND memberGuid = ? LIMIT 1`, g.DBID, guid).Scan(&one); err != nil {
			return s.sendPartyResult(partyOpUninvite, "", errTargetNotInGroup)
		}
		memberGUID = guid
	} else {
		var found int64
		if err := db.QueryRowContext(ctx, `SELECT gm.memberGuid FROM group_member gm JOIN characters c ON c.guid = gm.memberGuid WHERE gm.guid = ? AND c.name = ? LIMIT 1`, g.DBID, name).Scan(&found); err != nil {
			return s.sendPartyResult(partyOpUninvite, name, errTargetNotInGroup)
		}
		memberGUID = uint64(found)
	}
	// By-name vs by-GUID asymmetry (Player.cpp:24420-24457): the by-name
	// handler calls CanUninviteFromGroup() with the default empty guid, so
	// the leader-target block never fires and an offline leader is kicked
	// with promotion (Group.cpp:710-720); only the GUID path blocks leader
	// kicks. guid==0 identifies the by-name path here.
	isLeader := memberGUID == g.LeaderGUID
	if isLeader && guid != 0 {
		return s.sendPartyResult(partyOpUninvite, "", errNotLeader)
	}
	if _, err := srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_MEMBER"), memberGUID); err != nil {
		return s.sendPartyResult(partyOpUninvite, name, errTargetNotInGroup)
	}
	srv.groupsMu.Lock()
	groupObj := groupLuaObject(srv, g)
	// Group::RemoveMember (Group.cpp:676): an offline removal reevaluates
	// the enchanting level unconditionally. The slot itself drops too:
	// logout now keeps offline slots in the roster (Group.cpp:565-749),
	// so a kicked offline member must leave g.Members, not just the DB row.
	for i, m := range g.Members {
		if m.GUID == memberGUID {
			g.Members = append(g.Members[:i], g.Members[i+1:]...)
			break
		}
	}
	refreshGroupMaxEnchantingLevel(srv, g)
	// No group-buff strip here: Group::RemoveMember's strip
	// (Group.cpp:571-585) runs only when the removed player is connected
	// (FindConnectedPlayer + if (player)); an offline kick strips nothing.
	srv.groupsMu.Unlock()
	srv.triggerGroupEvent(scripting.GroupEventOnMemberRemove, groupObj, memberGUID, groupRemoveMethodKick)
	// Group::RemoveMember (Group.cpp:731): fewer than 2 slots left disbands.
	var remaining int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM group_member WHERE guid = ?`, g.DBID).Scan(&remaining); err == nil && remaining < 2 {
		srv.disbandGroup(ctx, g, false)
		return true
	}
	// Leader promotion mirrors removeGroupMemberByGUID: the first remaining
	// CONNECTED member is promoted via ChangeLeader; with no connected
	// candidate the leader GUID stays (C++ ChangeLeader finds nobody).
	if isLeader {
		for _, m := range g.Members {
			if cs := srv.findSessionByGUID(m.GUID); cs != nil && cs.player != nil {
				if srv.setGroupLeader(g, m.GUID) {
					return true
				}
				break
			}
		}
	}
	srv.broadcastGroupList(g)
	return true
}

// removeFromGroup removes target from the group, dissolving if the group
// goes to 1 member. method is the Eluna-visible RemoveMethod for
// GROUP_EVENT_ON_MEMBER_REMOVE (SharedDefines.h:3640-3643):
// GROUP_REMOVEMETHOD_KICK from the uninvite handlers (GroupHandler.cpp:323
// and :368 via Player::RemoveFromGroup), GROUP_REMOVEMETHOD_DEFAULT from the
// GM .group remove command (cs_group.cpp:284). C++ Group::RemoveMember fires
// OnGroupRemoveMember before the removal (Group.cpp:569) and OnGroupDisband
// when its tail disbands the group; the Lua group object is snapshotted at
// the C++ fire point and the hooks fire after the lock is released.
// removeFromGroup detaches an online member, mirroring Group::RemoveMember
// (Group.cpp:565-731): slot removal, enchanting reevaluate, loot-roll
// withdrawal, KICK-only SMSG_GROUP_UNINVITE, the empty SMSG_GROUP_LIST for the
// removed player, leader rotation via ChangeLeader, SendUpdate, and the
// disband tail (Disband runs with the removed member still in the slot list,
// so every connected member INCLUDING the removed one gets
// SMSG_GROUP_DESTROYED + an empty list).
func (s *session) removeFromGroup(ctx context.Context, g *groupState, target *session, method uint8) bool {
	srv := s.server
	srv.groupsMu.Lock()
	groupObj := groupLuaObject(s.server, g)
	wasLeader := target.playerGUID == g.LeaderGUID
	// Remove the target member
	for i, m := range g.Members {
		if m.GUID == target.playerGUID {
			g.Members = append(g.Members[:i], g.Members[i+1:]...)
			break
		}
	}
	refreshGroupMaxEnchantingLevel(srv, g)
	// Group::RemoveMember (Group.cpp:630-641): a BG-raid removal restores
	// the stashed original group (Player::RemoveFromBattlegroundOr-
	// BattlefieldRaid, Player.cpp:24496-24505); removing a BG rider from
	// their original group only clears the stash, keeping the raid link.
	// A plain removal detaches the player entirely.
	restored := detachGroupMemberLocked(srv, g, target)
	target.pendingGroupLeader = 0
	// Group::_homebindIfInstance (Group.cpp:2387-2391): group removal inside a
	// dungeon map marks the player's instance invalid, which starts the
	// homebind countdown (Player::UpdateHomebindTime).
	srv.homebindIfInstance(target)
	srv.onPlayerLeaveGroupRolls(target.playerGUID, g.ID)

	disbanded := len(g.Members) <= 1
	// Group::RemoveMember (Group.cpp:710-720): when the removed member was the
	// leader, the first remaining CONNECTED member is promoted via
	// ChangeLeader — same arm as the offline slot-drop path in
	// removeGroupMemberByGUID.
	var leaderCandidate uint64
	if wasLeader && !disbanded {
		for _, m := range g.Members {
			if cs := srv.findSessionByGUID(m.GUID); cs != nil && cs.player != nil {
				leaderCandidate = m.GUID
				break
			}
		}
	}
	// Disband walk covers the removed player too (RemoveMember else-arm).
	notifyGUIDs := make([]uint64, 0, len(g.Members)+1)
	notifyGUIDs = append(notifyGUIDs, target.playerGUID)
	for _, m := range g.Members {
		notifyGUIDs = append(notifyGUIDs, m.GUID)
	}
	// Group::RemoveMember (Group.cpp:571-585) strips group buffs both
	// directions (RemoveAllGroupBuffsFromCaster); the strip runs on the
	// snapshot of remaining members after unlock.
	stripGUIDs := make([]uint64, 0, len(g.Members))
	for _, m := range g.Members {
		stripGUIDs = append(stripGUIDs, m.GUID)
	}
	if disbanded {
		delete(srv.groups, g.ID)
	}
	srv.groupsMu.Unlock()

	// Group::RemoveMember (Group.cpp:571-585): the removed member's group
	// buffs on the remaining members come off, and the remaining members'
	// group buffs on the removed member come off.
	for _, guid := range stripGUIDs {
		if sess := srv.findSessionByGUID(guid); sess != nil {
			sess.removeAllGroupBuffsFromCaster(target.playerGUID)
			target.removeAllGroupBuffsFromCaster(guid)
		}
	}

	// LFGGroupScript::OnRemoveMember native arms (LFGScripts.cpp:183-228).
	srv.lfgGroupMemberRemoved(g, target, method)

	srv.triggerGroupEvent(scripting.GroupEventOnMemberRemove, groupObj, target.playerGUID, method)
	if disbanded {
		// Group::Disband (Group.cpp:859-907): SMSG_GROUP_DESTROYED + an empty
		// SMSG_GROUP_LIST for every connected member including the removed
		// one; SMSG_GROUP_UNINVITE never goes out on this path.
		for _, guid := range notifyGUIDs {
			if sess := srv.findSessionByGUID(guid); sess != nil {
				// Group::Disband (Group.cpp:859-876): a disbanding BG raid
				// restores each member to their stashed original group;
				// a disbanding original group only clears the stash of
				// members riding a BG raid, who keep the raid link.
				srv.groupsMu.RLock()
				detachGroupMemberLocked(srv, g, sess)
				srv.groupsMu.RUnlock()
				// Group::Disband (Group.cpp:878) calls SetGroup(nullptr) for
				// every member: each one gets the visibility-dirty tail
				// (Player::SetGroup, Player.cpp:22873-22885).
				if sess.player != nil {
					srv.updateUnitVisibility(ctx, sess.player.Map, sess.player.InstanceID, sess.playerGUID, sess.player.X, sess.player.Y, false)
				}
				// Group::Disband (Group.cpp:908): _homebindIfInstance runs
				// for every connected member, same as on single removal.
				srv.homebindIfInstance(sess)
				// A war raid of two removes the leaver first and disbands afterwards (Group.cpp:630, 731).
				if !g.battlefield || guid != target.playerGUID || len(g.Members) == 0 {
					_ = sess.write(uint16(protocol.OpcodeSMSG_GROUP_DESTROYED), nil, true)
				}
				if sess.groupID != 0 {
					sess.sendPostLeaveGroupList()
				} else {
					emptyList := buildEmptyGroupList(g)
					_ = sess.write(uint16(protocol.OpcodeSMSG_GROUP_LIST), emptyList, true)
				}
			}
		}
		// Group::RemoveAllInvites (Group.cpp:375-382) and the Disband DB tail
		// (Group.cpp:912-934): CHAR_DEL_GROUP_MEMBER_ALL, CHAR_DEL_GROUP,
		// CHAR_DEL_LFG_DATA.
		disbandSet := make(map[uint64]struct{}, len(notifyGUIDs))
		for _, guid := range notifyGUIDs {
			disbandSet[guid] = struct{}{}
		}
		srv.sessionsMu.Lock()
		for sess := range srv.sessions {
			if _, ok := disbandSet[sess.pendingGroupLeader]; ok {
				sess.pendingGroupLeader = 0
			}
		}
		srv.sessionsMu.Unlock()
		if srv.CharactersStore != nil && srv.CharactersStore.DB != nil {
			_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_MEMBER_ALL"), g.DBID)
			_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP"), g.DBID)
			srv.deleteDisbandedGroupInstanceBinds(ctx, g.DBID)
			_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_LFG_DATA"), g.DBID)
		}
		// LFGScripts::OnDisband (RemoveGroupData, LFGMgr.cpp:2010-2030):
		// the members still in the group when it dissolves drop to NONE
		// with a REMOVED send; the removed member already got the
		// OnRemoveMember arms above.
		remaining := make([]uint64, 0, len(g.Members))
		for _, m := range g.Members {
			remaining = append(remaining, m.GUID)
		}
		srv.lfgGroupDisbanded(g, remaining)
		srv.triggerGroupEvent(scripting.GroupEventOnDisband, groupObj)
		return true
	}

	// Group::RemoveMember (Group.cpp:656-662): the removed member's DB
	// row is deleted on the normal path; the disband tail above already
	// deleted every row. Runtime-formed groups (DBID 0) hold no rows, so
	// this is a no-op for them, as is the tail. Without it a kicked or
	// departed member of a DB-loaded group kept their row and reloaded
	// into the group at next login (loadPlayerGroup keys on the row).
	// The delete is skipped for BG raids (Group.cpp:667-673): the
	// removed player stays a member of their original group, so its row
	// must survive the raid removal.
	if !g.isBattleRaid() && srv.CharactersStore != nil && srv.CharactersStore.DB != nil {
		_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_MEMBER"), target.playerGUID)
	}

	// Group::RemoveMember (Group.cpp:632-640): the removed player gets
	// SMSG_GROUP_UNINVITE only on KICK/KICK_LFG; every removal (incl. LEAVE)
	// is followed by the empty SMSG_GROUP_LIST — unless the removal
	// restored a stashed original group, in which case the player gets
	// that group's list instead (the BG-leave path's sendPostLeaveGroupList).
	if method == groupRemoveMethodKick || method == groupRemoveMethodKickLFG {
		_ = target.write(uint16(protocol.OpcodeSMSG_GROUP_UNINVITE), nil, true)
	}
	if restored {
		target.sendPostLeaveGroupList()
	} else {
		emptyList := buildEmptyGroupList(g)
		_ = target.write(uint16(protocol.OpcodeSMSG_GROUP_LIST), emptyList, true)
	}

	if leaderCandidate != 0 {
		// setGroupLeader runs the full Group::ChangeLeader arm (old-leader
		// flag clear, new-leader flag set, assistant strip,
		// SMSG_GROUP_SET_LEADER) and broadcasts the updated list.
		if !srv.setGroupLeader(g, leaderCandidate) {
			srv.broadcastGroupList(g)
		}
	} else {
		srv.broadcastGroupList(g)
	}
	// Player::SetGroup (Player.cpp:22873-22885) ends with
	// UpdateObjectVisibility(false): the unlink marks the removed member
	// dirty for the next visibility drain.
	if target.player != nil {
		srv.updateUnitVisibility(ctx, target.player.Map, target.player.InstanceID, target.playerGUID, target.player.X, target.player.Y, false)
	}
	return true
}

// removeGroupMemberByGUID removes a member by guid, mirroring
// Group::RemoveMember (Group.cpp:564): online members ride the normal
// session detach path, offline members are dropped from the slot list.
// The member-row delete rides removeFromGroup (Group.cpp:656-662). The
// RemoveMethod reaches the Eluna event like the C++ sScriptMgr->OnGroupRemoveMember arm.
func (s *Server) removeGroupMemberByGUID(ctx context.Context, g *groupState, guid uint64, method uint8) {
	if sess := s.findSessionByGUID(guid); sess != nil {
		// removeFromGroup persists the member-row delete (Group.cpp:656-662)
		// on its normal path and the full tail on disband.
		sess.removeFromGroup(ctx, g, sess, method)
		return
	}
	s.groupsMu.Lock()
	groupObj := groupLuaObject(s, g)
	idx := -1
	for i, m := range g.Members {
		if m.GUID == guid {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.groupsMu.Unlock()
		return
	}
	g.Members = append(g.Members[:idx], g.Members[idx+1:]...)
	refreshGroupMaxEnchantingLevel(s, g)
	// removeFromGroup parity: the removed member leaves the group's loot
	// rolls on every removal, online or offline.
	s.onPlayerLeaveGroupRolls(guid, g.ID)
	disbanded := len(g.Members) <= 1
	var remaining []uint64
	if disbanded {
		// Dissolve like Group::RemoveMember does for a 1-member group.
		delete(s.groups, g.ID)
		remaining = make([]uint64, len(g.Members))
		for i, m := range g.Members {
			remaining[i] = m.GUID
		}
	}
	// C++ Group::RemoveMember (Group.cpp:710-720): when the removed member
	// was the leader, the first remaining CONNECTED member is promoted via
	// ChangeLeader — the offline slot-drop path runs the same arm as the
	// online removal in removeFromGroup. The full ChangeLeader path runs
	// after unlock.
	leaderWasRemoved := g.LeaderGUID == guid
	var leaderCandidate uint64
	if leaderWasRemoved && !disbanded {
		for _, m := range g.Members {
			if cs := s.findSessionByGUID(m.GUID); cs != nil && cs.player != nil {
				leaderCandidate = m.GUID
				break
			}
		}
	}
	// No group-buff strip here: Group::RemoveMember's strip
	// (Group.cpp:571-585) runs only when the removed player is connected;
	// this GUID path removes an offline member, so nothing is stripped.
	s.groupsMu.Unlock()
	if s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_MEMBER"), guid)
	}
	// Group::RemoveMember (Group.cpp:569) fires OnGroupRemoveMember before
	// any online check, so the offline victim runs the session-less LFG
	// subset here, ahead of the disband tail below (C++ RemoveMember
	// script precedes Disband's OnDisband, same as the online path).
	s.lfgGroupMemberRemovedOffline(g, guid, method)
	s.triggerGroupEvent(scripting.GroupEventOnMemberRemove, groupObj, guid, method)
	if disbanded {
		// Group::Disband (Group.cpp:859-934) via removeFromGroup's tail:
		// every connected remaining member is detached with
		// SMSG_GROUP_DESTROYED + an empty SMSG_GROUP_LIST and the
		// _homebindIfInstance arm. The old path left the survivor's
		// session groupID, client list, and DB rows behind: only the
		// kicked row was deleted, so the groups row, the survivor's
		// member row, and the LFG row survived a runtime disband.
		for _, rguid := range remaining {
			if sess := s.findSessionByGUID(rguid); sess != nil {
				sess.groupID = 0
				s.homebindIfInstance(sess)
				_ = sess.write(uint16(protocol.OpcodeSMSG_GROUP_DESTROYED), nil, true)
				emptyList := buildEmptyGroupList(g)
				_ = sess.write(uint16(protocol.OpcodeSMSG_GROUP_LIST), emptyList, true)
			}
		}
		// Group::RemoveAllInvites (Group.cpp:375-382).
		disbandSet := make(map[uint64]struct{}, len(remaining)+1)
		disbandSet[guid] = struct{}{}
		for _, rguid := range remaining {
			disbandSet[rguid] = struct{}{}
		}
		s.sessionsMu.Lock()
		for sess := range s.sessions {
			if _, ok := disbandSet[sess.pendingGroupLeader]; ok {
				sess.pendingGroupLeader = 0
			}
		}
		s.sessionsMu.Unlock()
		if s.CharactersStore != nil && s.CharactersStore.DB != nil {
			_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_MEMBER_ALL"), g.DBID)
			_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP"), g.DBID)
			s.deleteDisbandedGroupInstanceBinds(ctx, g.DBID)
			_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_LFG_DATA"), g.DBID)
		}
		// LFGScripts::OnDisband (RemoveGroupData, LFGMgr.cpp:2010-2030):
		// the online disband path runs this for the survivors; the
		// offline-kick disband previously skipped it, leaving survivors'
		// DUNGEON/FINISHED entries behind after the group dissolved.
		s.lfgGroupDisbanded(g, remaining)
		s.triggerGroupEvent(scripting.GroupEventOnDisband, groupObj)
		return
	}
	if leaderWasRemoved && leaderCandidate != 0 {
		if !s.setGroupLeader(g, leaderCandidate) {
			s.broadcastGroupList(g)
		}
	} else {
		s.broadcastGroupList(g)
	}
}

// handleGroupSetLeader processes CMSG_GROUP_SET_LEADER (0x078).
// TrinityCore: WorldSession::HandleGroupSetLeaderOpcode.
func (s *session) handleGroupSetLeader(_ context.Context, payload []byte) bool {
	if !s.playerLoaded || s.groupID == 0 {
		return true
	}
	r := protocol.NewReader(payload)
	guid, err := r.ReadU64()
	if err != nil {
		return true
	}

	srv := s.server
	srv.groupsMu.Lock()
	g := srv.groups[s.groupID]
	if g == nil || g.LeaderGUID != s.playerGUID {
		srv.groupsMu.Unlock()
		return true
	}
	srv.groupsMu.Unlock()
	return srv.setGroupLeader(g, guid)
}

// setGroupLeader changes the group leader, moving the new leader to the front
// of the member list, and broadcasts SMSG_GROUP_SET_LEADER plus the refreshed
// group list. The new leader must be a member (and, mirroring
// Group::ChangeLeader in Group.cpp:752, online). The instance-binding rewrite
// runs here too (Group.cpp:767-801): permanent binds for unentered instances
// drop, then the new leader's binds are copied to the group.
func (s *Server) setGroupLeader(g *groupState, guid uint64) bool {
	s.groupsMu.Lock()
	// Check target is a member
	found := false
	for _, m := range g.Members {
		if m.GUID == guid {
			found = true
			break
		}
	}
	// ChangeLeader refuses offline players
	newLeader := s.findSessionByGUID(guid)
	if !found || newLeader == nil || newLeader.player == nil {
		s.groupsMu.Unlock()
		return true
	}
	groupObj := groupLuaObject(s, g)
	oldLeader := g.LeaderGUID
	oldSess := s.findSessionByGUID(oldLeader)
	g.LeaderGUID = guid

	// Group::ChangeLeader (Group.cpp:752-819) does not reorder the member
	// slots, so the roster keeps its order and only the leader GUID changes.
	// Group::ChangeLeader (Group.cpp:813): the new leader loses assistant
	// status when promoted.
	for i := range g.Members {
		if g.Members[i].GUID == guid {
			g.Members[i].Flags &^= memberFlagAssistant
		}
	}
	s.groupsMu.Unlock()

	// Group::ChangeLeader (Group.cpp:767-801) rewrites the instance binds
	// for non-BG/non-BF groups before persisting the new leader: permanent
	// binds for instances nobody entered drop, then the new leader's binds
	// are copied to the group (ConvertLeaderInstancesToGroup, switchLeader).
	// ChangeLeader never touches m_isLeaderOffline (only Group::Update
	// clears it, Group.cpp:109, and StopLeaderOfflineTimer at login), so
	// the leader-offline timer is left alone here.
	if g.DBID != 0 && !g.isBattleRaid() && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		s.dropUnenteredGroupPermanentBinds(context.Background(), g)
		s.convertLeaderInstancesToGroup(context.Background(), guid, g, true, nil)
	}

	// Group::ChangeLeader (Group.cpp:767-801) persists the new leader for
	// non-BG/non-BF groups (CHAR_UPD_GROUP_LEADER).
	if g.DBID != 0 && !g.isBattleRaid() && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_, _ = s.CharactersStore.ExecStatement(context.Background(), database.StatementID("CHAR_UPD_GROUP_LEADER"), guid, g.DBID)
	}

	// Group::ChangeLeader (Group.cpp:806-809): the old leader loses
	// PLAYER_FLAGS_GROUP_LEADER (when connected) and the new leader gains it.
	if oldSess != nil && oldSess.player != nil && oldLeader != guid {
		oldSess.player.PlayerFlags = UpdatePlayerGroupLeaderFlag(oldSess.player.PlayerFlags, false)
		oldSess.sendPlayerUpdate()
	}
	newLeader.player.PlayerFlags = UpdatePlayerGroupLeaderFlag(newLeader.player.PlayerFlags, true)
	newLeader.sendPlayerUpdate()

	// Eluna GROUP_EVENT_ON_LEADER_CHANGE (4): C++ Group::ChangeLeader fires
	// OnGroupChangeLeader(newLeaderGuid, m_leaderGuid) after the member-slot
	// and offline checks (Group.cpp:765).
	s.triggerGroupEvent(scripting.GroupEventOnLeaderChange, groupObj, guid, oldLeader)

	// SMSG_GROUP_SET_LEADER: cstring name
	name := newLeader.player.Name
	b := protocol.NewBuffer(len(name) + 1)
	b.WriteCString(name)
	pkt := b.Bytes()
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess.groupID == g.ID {
			_ = sess.write(uint16(protocol.OpcodeSMSG_GROUP_SET_LEADER), pkt, true)
		}
	}
	s.sessionsMu.RUnlock()
	s.broadcastGroupList(g)
	return true
}

// instanceCopyHasOnlinePlayer is the Go analog of sMapMgr->FindMap
// returning a map for an instance id: Go has no loaded-map registry, so an
// instance copy counts as created while any connected session stands
// inside it (same approximation as instanceHasLivePlayers).
func (s *Server) instanceCopyHasOnlinePlayer(instanceID int64) bool {
	if s == nil || instanceID == 0 {
		return false
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for sess := range s.sessions {
		if sess != nil && sess.playerLoaded && sess.player != nil && int64(sess.player.InstanceID) == instanceID {
			return true
		}
	}
	return false
}

// dropUnenteredGroupPermanentBinds mirrors the first half of
// Group::ChangeLeader (Group.cpp:767-790): the group's permanent instance
// binds are dropped unless the instance copy already has a map created —
// a new leader who entered the instance keeps its bind (a new instance
// with another leader requires disbanding). Go reads "map created" as an
// online player standing inside that instance copy.
func (s *Server) dropUnenteredGroupPermanentBinds(ctx context.Context, g *groupState) {
	if s == nil || g == nil || g.DBID == 0 || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	rows, err := s.CharactersStore.DB.QueryContext(ctx, `SELECT gi.instance FROM group_instance AS gi WHERE gi.guid = ? AND gi.permanent != 0`, g.DBID)
	if err != nil {
		return
	}
	var instances []int64
	for rows.Next() {
		var instanceID int64
		if rows.Scan(&instanceID) == nil {
			instances = append(instances, instanceID)
		}
	}
	rows.Close()
	for _, instanceID := range instances {
		if s.instanceCopyHasOnlinePlayer(instanceID) {
			continue
		}
		_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_INSTANCE_PERM_BINDING"), g.DBID, uint32(instanceID))
	}
}

// convertLeaderInstancesToGroup mirrors Group::ConvertLeaderInstancesToGroup
// (Group.cpp:821-856): the leader's instance binds are copied to the group
// (CHAR_REP_GROUP_INSTANCE). With switchLeader=true (ChangeLeader,
// Group.cpp:794) a bind the group already holds at the same map/difficulty
// is not recopied, and the leader's non-permanent binds are removed from
// the leader (permanent binds stay). With switchLeader=false (Create,
// Group.cpp:219) the leader keeps every bind, and a leader standing in a
// non-raid dungeon whose instance save nobody is bound to lets the group
// take it over. Only unexpired binds (extendState != 0) are copied. BG
// groups hold no binds (Group::BindToInstance returns null for them,
// Group.cpp:2334-2338) and DBID-0 groups have no group_instance key, so
// both skip.
func (s *Server) convertLeaderInstancesToGroup(ctx context.Context, leaderGUID uint64, g *groupState, switchLeader bool, leaderSess *session) {
	if s == nil || g == nil || g.DBID == 0 || g.isBGGroup() || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	cdb := s.CharactersStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.instance, ci.permanent, ci.extendState, i.map, i.difficulty FROM character_instance AS ci JOIN instance AS i ON i.id = ci.instance WHERE ci.guid = ?`, leaderGUID)
	if err != nil {
		return
	}
	type leaderBind struct {
		instanceID  int64
		permanent   bool
		extendState int64
		mapID       int64
		difficulty  int64
	}
	var binds []leaderBind
	for rows.Next() {
		var b leaderBind
		var perm int64
		if rows.Scan(&b.instanceID, &perm, &b.extendState, &b.mapID, &b.difficulty) != nil {
			continue
		}
		b.permanent = perm != 0
		binds = append(binds, b)
	}
	rows.Close()
	for _, b := range binds {
		if b.extendState == 0 {
			continue
		}
		copyBind := true
		if switchLeader {
			var existing int64
			if err := cdb.QueryRowContext(ctx, `SELECT i.id FROM group_instance AS gi JOIN instance AS i ON i.id = gi.instance WHERE gi.guid = ? AND i.map = ? AND i.difficulty = ? LIMIT 1`, g.DBID, b.mapID, b.difficulty).Scan(&existing); err == nil {
				copyBind = false
			}
		}
		if copyBind {
			_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_REP_GROUP_INSTANCE"), g.DBID, uint32(b.instanceID), b.permanent)
		}
		if switchLeader && !b.permanent {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_instance WHERE guid = ? AND instance = ?", leaderGUID, b.instanceID)
		}
	}
	// Takeover leg (Group.cpp:842-855, Create only): a leader in a
	// non-raid dungeon map whose instance save has no group or player
	// bound to it lets the group take over the save as a non-permanent bind.
	if !switchLeader && leaderSess != nil && leaderSess.player != nil && leaderSess.player.InstanceID != 0 {
		mapID := leaderSess.player.Map
		if dungeonMapID(s, mapID) && !raidMapID(s, mapID) {
			var bound int64
			if err := cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_instance WHERE instance = ?", leaderSess.player.InstanceID).Scan(&bound); err == nil && bound == 0 {
				if err := cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM group_instance WHERE instance = ?", leaderSess.player.InstanceID).Scan(&bound); err == nil && bound == 0 {
					_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_REP_GROUP_INSTANCE"), g.DBID, leaderSess.player.InstanceID, false)
				}
			}
		}
	}
}

// deleteDisbandedGroupInstanceBinds runs the Group::Disband instance
// unbind (Group.cpp:929-930): ResetInstances(INSTANCE_RESET_GROUP_DISBAND)
// over the group's bound instances, both difficulties. Per bind
// (Group.cpp:2192-2290): a resettable save with no players inside is
// deleted outright (InstanceSave::DeleteFromDB — the instance,
// character_instance and group_instance rows for that instance); any
// other bind only loses its group_instance row. CanReset is false when
// a player is permanently bound to the save (Player::BindToInstance,
// Player.cpp:19172), so the save-level check reads permanent
// character_instance rows, not the group bind's own flag — a permanent
// group bind still unbinds, it just never deletes the save. The
// trailing DELETE BY guid is the backstop for group_instance rows whose
// instance row is already gone (the JOIN below drops them), and for the
// recycled-DBID hazard: a new group reuses MAX(groups.guid)+1, so a
// surviving row would bind the recycled DBID to the dead group's instance.
func (s *Server) deleteDisbandedGroupInstanceBinds(ctx context.Context, dbid uint32) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil || dbid == 0 {
		return
	}
	cdb := s.CharactersStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT i.map, i.id FROM group_instance AS gi JOIN instance AS i ON i.id = gi.instance WHERE gi.guid = ?`, dbid)
	if err == nil {
		type disbandBind struct {
			mapID, instanceID uint32
		}
		var binds []disbandBind
		for rows.Next() {
			var mapID, instanceID int64
			if err := rows.Scan(&mapID, &instanceID); err != nil || mapID <= 0 || instanceID <= 0 {
				continue
			}
			binds = append(binds, disbandBind{mapID: uint32(mapID), instanceID: uint32(instanceID)})
		}
		rows.Close()
		for _, b := range binds {
			// InstanceSave::CanReset (InstanceSaveMgr.h:115): set false
			// when a player is permanently bound to the save. A failed
			// lookup fails closed to non-resettable: only the group row
			// goes, never the save.
			var permBinds int64
			canReset := false
			if err := cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_instance WHERE instance = ? AND permanent = 1", b.instanceID).Scan(&permBinds); err == nil {
				canReset = permBinds == 0
			}
			// Group::ResetInstances (Group.cpp:2204-2213): an unloaded
			// map counts as empty; a loaded one is empty only with no
			// players inside. The GROUP_DISBAND arm skips the reset
			// attempt for non-resettable saves entirely and still
			// unbinds — only the group row goes.
			if canReset && !s.instanceHasLivePlayers(b.mapID, b.instanceID) {
				// Reset(GROUP_DISBAND) on the empty map sets
				// resetAfterUnload (Map.cpp:4112-4117): UnloadAll
				// deletes respawn/corpse data and the runtime state
				// before the save rows go.
				if dungeonMapID(s, b.mapID) {
					_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_DEL_CORPSES_FROM_MAP", b.mapID, b.instanceID)
					s.deleteRespawnRowsForInstance(ctx, b.mapID, b.instanceID)
					s.unloadInstanceRuntimeState(ctx, b.mapID, b.instanceID)
				}
				_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_INSTANCE_BY_INSTANCE"), b.instanceID)
				_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_CHAR_INSTANCE_BY_INSTANCE"), b.instanceID)
				_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_INSTANCE_BY_INSTANCE"), b.instanceID)
			} else {
				_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_INSTANCE_BY_INSTANCE"), b.instanceID)
			}
		}
	}
	_, _ = cdb.ExecContext(ctx, "DELETE FROM group_instance WHERE guid = ?", dbid)
}

// disbandGroup dissolves the whole group: every online member session is
// detached and notified, pending invites are withdrawn, the persisted
// member/leader/LFG rows are removed, and the in-memory group is dropped.
// Mirrors Group::Disband (Group.cpp:857-938) as used by
// HandleGroupDisbandCommand (cs_group.cpp:246). hideDestroy is the
// Disband(true) arm from Player::UninviteFromGroup (Player.cpp:2560):
// no SMSG_GROUP_DESTROYED when a declined invite drops a forming group to
// one member.
func (s *Server) disbandGroup(ctx context.Context, g *groupState, hideDestroy bool) {
	s.groupsMu.Lock()
	groupObj := groupLuaObject(s, g)
	members := make([]uint64, len(g.Members))
	memberSet := make(map[uint64]struct{}, len(g.Members))
	for i, m := range g.Members {
		members[i] = m.GUID
		memberSet[m.GUID] = struct{}{}
	}
	delete(s.groups, g.ID)
	s.groupsMu.Unlock()
	// Eluna GROUP_EVENT_ON_DISBAND (5): C++ Group::Disband fires
	// OnGroupDisband first, before the per-member detach (Group.cpp:859).
	s.triggerGroupEvent(scripting.GroupEventOnDisband, groupObj)
	// LFGScripts::OnDisband (RemoveGroupData, LFGMgr.cpp:2010-2030).
	s.lfgGroupDisbanded(g, members)
	// Group::RemoveAllInvites (Group.cpp:375-382): pendingGroupLeader points
	// at the inviter, so any invite issued by a member of the disbanded group
	// is withdrawn — accepting afterwards would otherwise form a new group
	// with the former leader, while C++ finds no invite (HandleGroupDeclineOpcode
	// returns early when GetGroupInvite is null).
	s.sessionsMu.Lock()
	for sess := range s.sessions {
		if _, ok := memberSet[sess.pendingGroupLeader]; ok {
			sess.pendingGroupLeader = 0
		}
	}
	s.sessionsMu.Unlock()
	for _, guid := range members {
		sess := s.findSessionByGUID(guid)
		if sess == nil {
			continue
		}
		// Group::Disband (Group.cpp:859-876): a disbanding BG raid restores
		// each member to their stashed original group; a disbanding
		// original group only clears the stash of members riding a BG
		// raid, who keep the raid link.
		s.groupsMu.RLock()
		detachGroupMemberLocked(s, g, sess)
		s.groupsMu.RUnlock()
		if !hideDestroy {
			_ = sess.write(uint16(protocol.OpcodeSMSG_GROUP_DESTROYED), nil, true)
		}
		// Group::Disband (Group.cpp:908): _homebindIfInstance runs for every
		// connected member, same as on single-member removal.
		s.homebindIfInstance(sess)
		if sess.groupID != 0 {
			sess.sendPostLeaveGroupList()
		} else {
			empty := buildEmptyGroupList(g)
			_ = sess.write(uint16(protocol.OpcodeSMSG_GROUP_LIST), empty, true)
		}
	}
	if s.CharactersStore != nil {
		if s.CharactersStore.DB != nil {
			_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP_MEMBER_ALL"), g.DBID)
			_, _ = s.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_DEL_GROUP"), g.DBID)
			s.deleteDisbandedGroupInstanceBinds(ctx, g.DBID)
			// CHAR_DEL_LFG_DATA (Group.cpp:932-934): the group's LFG row dies with it.
			_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM lfg_data WHERE guid = ?", g.DBID)
		}
	}
}

// handleGroupDisband processes CMSG_GROUP_DISBAND (0x07B).
// TrinityCore: WorldSession::HandleGroupDisbandOpcode.
func (s *session) handleGroupDisband(ctx context.Context, _ []byte) bool {
	if !s.playerLoaded {
		return true
	}
	// A pending invite the player initiated but never formed is the inviter's
	// cancelable group (HandleGroupDisbandOpcode's grpInvite arm): withdraw
	// every outstanding invite. An invitee's own disband is a silent no-op in
	// C++ — the invite is not withdrawn.
	// HandleGroupDisbandOpcode (GroupHandler.cpp:402-415) checks group-or-
	// invite existence first, then the battleground gate — so a groupless
	// invitee (or a player holding both incoming and outgoing invites)
	// still answers ERR_INVITE_RESTRICTED from inside a battleground.
	// hasOutgoingInvite is the Go shape of the player's own pending group
	// (they invited others while groupless); it is scanned regardless of
	// an incoming invite, unlike the old pending==0-only scan.
	hasOutgoingInvite := false
	if s.groupID == 0 {
		s.server.sessionsMu.RLock()
		for sess := range s.server.sessions {
			if sess.pendingGroupLeader == s.playerGUID {
				hasOutgoingInvite = true
				break
			}
		}
		s.server.sessionsMu.RUnlock()
	}
	if s.groupID == 0 && s.pendingGroupLeader == 0 && !hasOutgoingInvite {
		return true
	}

	// HandleGroupDisbandOpcode (GroupHandler.cpp:410): no disband from inside
	// a battleground — note the op is PARTY_OP_INVITE, not PARTY_OP_LEAVE
	if s.bgData.InstanceID != 0 {
		_ = s.sendPartyResult(partyOpInvite, "", errInviteRestricted)
		return true
	}

	// The pending-group cancel arm (GroupHandler.cpp:426-430) fires only
	// when the player LEADS their own pending group; a player who is
	// merely an invitee of another group (even while holding outgoing
	// invites of their own) gets no arm in C++, so no cancel here.
	if hasOutgoingInvite && s.pendingGroupLeader != 0 {
		return true
	}

	if hasOutgoingInvite {
		s.server.sessionsMu.RLock()
		for sess := range s.server.sessions {
			if sess.pendingGroupLeader == s.playerGUID {
				sess.pendingGroupLeader = 0
			}
		}
		s.server.sessionsMu.RUnlock()
		name := ""
		if s.player != nil {
			name = s.player.Name
		}
		_ = s.sendPartyResult(partyOpLeave, name, errPartyResultOK)
		return true
	}

	srv := s.server
	srv.groupsMu.Lock()
	g := srv.groups[s.groupID]
	if g == nil {
		s.groupID = 0
		srv.groupsMu.Unlock()
		return true
	}

	name := ""
	if s.player != nil {
		name = s.player.Name
	}

	// The C++ server never fires ACHIEVEMENT_CRITERIA_TYPE_LFG_ABANDON
	// (LFGMgr.cpp has no criteria updates outside FinishDungeon), so
	// leaving an LFG group grants nothing.
	// GroupHandler.cpp:421-425 — leader and non-leader arms both answer
	// PARTY_OP_LEAVE first, then ride Group::RemoveMember
	// (GROUP_REMOVEMETHOD_LEAVE); the tail disbands via Group::Disband
	// (Group.cpp:857) when the count drops to 1 or fewer.
	srv.groupsMu.Unlock()
	_ = s.sendPartyResult(partyOpLeave, name, errPartyResultOK)
	return s.removeFromGroup(ctx, g, s, groupRemoveMethodLeave)
}

// handleLootMethod processes CMSG_LOOT_METHOD (0x07A).
// TrinityCore: WorldSession::HandleLootMethodOpcode.
func (s *session) handleLootMethod(_ context.Context, payload []byte) bool {
	if !s.playerLoaded || s.groupID == 0 {
		return true
	}
	r := protocol.NewReader(payload)
	lootMethod, err := r.ReadU32()
	if err != nil {
		return true
	}
	masterLooter, err := r.ReadU64()
	if err != nil {
		return true
	}
	lootThreshold, err := r.ReadU32()
	if err != nil {
		return true
	}

	if lootMethod > 4 {
		return true
	}
	if lootThreshold < 2 || lootThreshold > 6 {
		return true
	}

	srv := s.server
	srv.groupsMu.Lock()
	g := srv.groups[s.groupID]
	if g == nil || g.LeaderGUID != s.playerGUID {
		srv.groupsMu.Unlock()
		return true
	}
	if g.IsLFG { // C++ HandleLootMethodOpcode: isLFGGroup() -> return
		srv.groupsMu.Unlock()
		return true
	}
	if lootMethod == 2 { // MASTER_LOOT: master looter must be a group member
		masterIsMember := false
		for _, m := range g.Members {
			if m.GUID == masterLooter {
				masterIsMember = true
				break
			}
		}
		if !masterIsMember {
			srv.groupsMu.Unlock()
			return true
		}
	}
	g.LootMethod = uint8(lootMethod)
	g.MasterLooter = masterLooter
	g.LootThreshold = uint8(lootThreshold)
	srv.groupsMu.Unlock()
	srv.broadcastGroupList(g)
	return true
}

// handleMinimapPing processes MSG_MINIMAP_PING (0x1D5).
// TrinityCore: WorldSession::HandleMinimapPingOpcode.
// Sends a map ping to all group members.
func (s *session) handleMinimapPing(_ context.Context, payload []byte) bool {
	if !s.playerLoaded || s.groupID == 0 {
		return true
	}
	r := protocol.NewReader(payload)
	x, err := r.ReadF32()
	if err != nil {
		return true
	}
	y, err := r.ReadF32()
	if err != nil {
		return true
	}

	buf := protocol.NewBuffer(16)
	buf.WriteU64(s.playerGUID)
	buf.WriteF32(x)
	buf.WriteF32(y)
	pkt := buf.Bytes()

	srv := s.server
	srv.sessionsMu.RLock()
	for sess := range srv.sessions {
		if sess.groupID == s.groupID && sess != s {
			_ = sess.write(uint16(protocol.OpcodeMSG_MINIMAP_PING), pkt, true)
		}
	}
	srv.sessionsMu.RUnlock()
	return true
}

// handleRaidTargetUpdate processes MSG_RAID_TARGET_UPDATE (0x321).
// TrinityCore: WorldSession::HandleRaidTargetUpdateOpcode.
func (s *session) handleRaidTargetUpdate(_ context.Context, payload []byte) bool {
	if !s.playerLoaded || s.groupID == 0 {
		return true
	}
	r := protocol.NewReader(payload)
	x, err := r.ReadU8()
	if err != nil {
		return true
	}

	srv := s.server
	srv.groupsMu.Lock()
	g := srv.groups[s.groupID]
	if g == nil {
		srv.groupsMu.Unlock()
		return true
	}

	if x == 0xFF {
		// Query — Group::SendTargetIconList: u8(1) then (u8 index, u64 guid)
		// per non-empty slot, sent to the requester only.
		var icons [8]uint64
		copy(icons[:], g.TargetIcons[:])
		srv.groupsMu.Unlock()
		b := protocol.NewBuffer(2 + 8*9)
		b.WriteU8(1)
		for i, iconGUID := range icons {
			if iconGUID == 0 {
				continue
			}
			b.WriteU8(uint8(i))
			b.WriteU64(iconGUID)
		}
		_ = s.write(uint16(protocol.OpcodeMSG_RAID_TARGET_UPDATE), b.Bytes(), true)
		return true
	}

	// Raid groups: leader or assistant only (GroupHandler.cpp).
	raidGateOK := !g.IsRaid || g.isLeaderOrAssistant(s.playerGUID)
	srv.groupsMu.Unlock()
	if !raidGateOK {
		return true
	}

	guid, err := r.ReadU64()
	if err != nil {
		return true
	}

	// Player targets must resolve to a connected, non-hostile player
	// (HandleRaidTargetUpdateOpcode's guid.IsPlayer() arm). IsPlayer() is
	// !IsEmpty() && GetHigh() == HighGuid::Player (ObjectGuid.h:171), so an
	// empty GUID skips the lookup arm entirely and proceeds to clear the icon
	// slot via Group::SetTargetIcon. HIGHGUID_PLAYER is 0, so clear high bits
	// mark a player GUID. Hostility is the playerTeam analog (FFA/duel edges
	// unmodeled).
	if guid != 0 && uint16(guid>>48) == 0 {
		target := srv.findSessionByGUID(guid)
		hostile := target == nil || target.player == nil || s.player == nil
		if !hostile {
			tTeam, sTeam := playerTeam(target.player.Race), playerTeam(s.player.Race)
			hostile = tTeam != 0 && sTeam != 0 && tTeam != sTeam
		}
		if hostile {
			return true
		}
	}

	srv.groupsMu.Lock()
	g = srv.groups[s.groupID]
	if g == nil || x >= targetIconCount {
		srv.groupsMu.Unlock()
		return true
	}
	// Group::SetTargetIcon: clear the GUID from any other slot first (each
	// clear broadcasts its own packet), then set and broadcast.
	type iconUpdate struct {
		icon uint8
		guid uint64
	}
	var updates []iconUpdate
	if guid != 0 {
		// Group::SetTargetIcon (Group.cpp:1690) clears every slot holding the
		// GUID — including the target slot itself — via the
		// SetTargetIcon(i, Empty, Empty) recursion, then sets slot x.
		for i := range g.TargetIcons {
			if g.TargetIcons[i] == guid {
				g.TargetIcons[i] = 0
				updates = append(updates, iconUpdate{uint8(i), 0})
			}
		}
	}
	g.TargetIcons[x] = guid
	updates = append(updates, iconUpdate{x, guid})
	srv.groupsMu.Unlock()
	for _, u := range updates {
		b := protocol.NewBuffer(18)
		b.WriteU8(0)
		// Clear packets broadcast through the SetTargetIcon(i, Empty, Empty)
		// recursion (Group.cpp:1696), so they carry who=0
		// (uint64(ObjectGuid::Empty), ObjectGuid.h:137); only the final set
		// names the setter.
		who := s.playerGUID
		if u.guid == 0 {
			who = 0
		}
		b.WriteU64(who)
		b.WriteU8(u.icon)
		b.WriteU64(u.guid)
		srv.broadcastToGroup(s.groupID, uint16(protocol.OpcodeMSG_RAID_TARGET_UPDATE), b.Bytes())
	}
	return true
}

// targetIconCount mirrors TARGETICONCOUNT (Group.h:45).
const targetIconCount = 8

// handleGroupRaidConvert processes CMSG_GROUP_RAID_CONVERT (0x28E).
// TrinityCore: WorldSession::HandleGroupRaidConvertOpcode.
func (s *session) handleGroupRaidConvert(ctx context.Context, _ []byte) bool {
	// STATUS_LOGGEDIN (Opcodes.cpp:785): the reference logs and drops the
	// packet when no player is logged in — the connection stays open.
	if !s.playerLoaded || s.groupID == 0 {
		return true
	}
	// HandleGroupRaidConvertOpcode (GroupHandler.cpp:578): no conversion
	// from inside a battleground
	if s.bgData.InstanceID != 0 {
		return true
	}
	srv := s.server
	srv.groupsMu.RLock()
	g := srv.groups[s.groupID]
	leader := g != nil && g.LeaderGUID == s.playerGUID
	memberCount := 0
	if g != nil {
		memberCount = len(g.Members)
	}
	srv.groupsMu.RUnlock()
	// GroupHandler.cpp:583-584 — conversion needs the leader and at least
	// two members.
	if !leader || memberCount < 2 {
		return true
	}
	// GroupHandler.cpp:587-588 — the party result goes to the client BEFORE
	// the conversion, and the conversion cannot fail (C++ Group::ConvertToRaid
	// returns void, Group.cpp:311): an already-raid group still gets
	// ERR_PARTY_RESULT_OK and re-runs the conversion instead of being
	// silently refused. The per-member UpdateVisibleGameobjectsOrSpellClicks
	// sweep stays unbridged (parked with the quest-GO refresh item).
	_ = s.sendPartyResult(partyOpInvite, "", errPartyResultOK)
	srv.convertGroupToRaid(ctx, g)
	return true
}

// handlePartyAssignment processes MSG_PARTY_ASSIGNMENT (0x38E).
// Sets main assist / main tank flags.
// TrinityCore: WorldSession::HandlePartyAssignmentOpcode.
func (s *session) handlePartyAssignment(ctx context.Context, payload []byte) bool {
	// STATUS_LOGGEDIN (Opcodes.cpp:876): the reference logs and drops the
	// packet when no player is logged in — the connection stays open.
	if !s.playerLoaded || s.groupID == 0 {
		return true
	}
	r := protocol.NewReader(payload)
	assignment, err := r.ReadU8()
	if err != nil {
		return true
	}
	applyByte, err := r.ReadU8()
	if err != nil {
		return true
	}
	guid, err := r.ReadU64()
	if err != nil {
		return true
	}
	apply := applyByte != 0

	srv := s.server
	srv.groupsMu.Lock()
	g := srv.groups[s.groupID]
	// HandlePartyAssignmentOpcode (GroupHandler.cpp:652) gates on leader-or-
	// assistant; the gate drops the packet without closing the connection.
	if g == nil || !g.isLeaderOrAssistant(s.playerGUID) {
		srv.groupsMu.Unlock()
		return true
	}
	// GroupAssignment (Group.h:79-80): GROUP_ASSIGN_MAINTANK = 0,
	// GROUP_ASSIGN_MAINASSIST = 1.
	const (
		assignMainTank   = 0
		assignMainAssist = 1
	)
	flag := uint8(0)
	switch assignment {
	case assignMainTank:
		flag = memberFlagMainTank
	case assignMainAssist:
		flag = memberFlagMainAssist
	}
	// Group::SetGroupMemberFlag (Group.cpp:2589) carries its own SendUpdate;
	// it applies only in raid groups for a member GUID.
	toggled := false
	var memberFlags uint8
	if flag != 0 {
		// GroupHandler.cpp:671-678 — the unique flag is cleared from all
		// members first, unconditionally (a no-op in non-raid groups).
		for i := range g.Members {
			g.Members[i].Flags &^= flag
		}
		if g.IsRaid {
			for i := range g.Members {
				if g.Members[i].GUID == guid {
					// Group.cpp:2602-2613 — uniqueness is re-enforced, then
					// the flag is toggled on the target member.
					for j := range g.Members {
						g.Members[j].Flags &^= flag
					}
					if apply {
						g.Members[i].Flags |= flag
					}
					memberFlags = g.Members[i].Flags
					toggled = true
					break
				}
			}
		}
	}
	srv.groupsMu.Unlock()
	if toggled {
		// Group::SetGroupMemberFlag (Group.cpp:2619) persists the toggled
		// flags to the DB (CHAR_UPD_GROUP_MEMBER_FLAG) before broadcasting.
		if srv.CharactersStore != nil && srv.CharactersStore.DB != nil {
			_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_UPD_GROUP_MEMBER_FLAG"), memberFlags, guid)
		}
		// Group.cpp:2623 — SetGroupMemberFlag broadcasts its own SendUpdate;
		// the handler's group->SendUpdate() (GroupHandler.cpp:684) follows,
		// so the raid-toggle path emits two SMSG_GROUP_LIST broadcasts.
		srv.broadcastGroupList(g)
	}
	// GroupHandler.cpp:684 — group->SendUpdate() is unconditional; it runs
	// even for unknown assignment values and non-raid groups.
	srv.broadcastGroupList(g)
	return true
}

// handleReadyCheck processes MSG_RAID_READY_CHECK (0x322).
// TrinityCore: WorldSession::HandleRaidReadyCheckOpcode (GroupHandler.cpp:687).
func (s *session) handleReadyCheck(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.groupID == 0 || s.server == nil {
		return true
	}
	srv := s.server
	srv.groupsMu.RLock()
	g := srv.groups[s.groupID]
	srv.groupsMu.RUnlock()
	if g == nil {
		return true
	}

	r := protocol.NewReader(payload)
	if len(payload) == 0 {
		// Request — must be leader or assistant
		if !g.isLeaderOrAssistant(s.playerGUID) {
			return true
		}
		b := protocol.NewBuffer(8)
		b.WriteU64(s.playerGUID)
		pkt := b.Bytes()
		srv.broadcastToGroup(s.groupID, uint16(protocol.OpcodeMSG_RAID_READY_CHECK), pkt)

		// Offline ready check — Group::OfflineReadyCheck (Group.cpp:1848) walks
		// m_memberSlots, which still holds offline members, and broadcasts
		// MSG_RAID_READY_CHECK_CONFIRM (guid, 0) to leaders/assistants for
		// every member with no connected session. The DB group_member roster
		// supplies the offline GUIDs (it is the slot list for persisted
		// groups, same rows g.Members is built from).
		srv.sessionsMu.RLock()
		connected := make(map[uint64]struct{}, len(srv.sessions))
		var leaders []*session
		for sess := range srv.sessions {
			if sess.worldReady.Load() && sess.player != nil {
				connected[sess.playerGUID] = struct{}{}
			}
			if sess.groupID == s.groupID && g.isLeaderOrAssistant(sess.playerGUID) {
				leaders = append(leaders, sess)
			}
		}
		srv.sessionsMu.RUnlock()
		sendNotReady := func(guid uint64) {
			bOffline := protocol.NewBuffer(9)
			bOffline.WriteU64(guid)
			bOffline.WriteU8(0) // 0 = not ready
			for _, sess := range leaders {
				_ = sess.write(uint16(protocol.OpcodeMSG_RAID_READY_CHECK_CONFIRM), bOffline.Bytes(), true)
			}
		}
		for _, m := range g.Members {
			if _, ok := connected[m.GUID]; !ok {
				sendNotReady(m.GUID)
			}
		}
		if srv.CharactersStore != nil && srv.CharactersStore.DB != nil && g.DBID != 0 {
			rows, err := srv.CharactersStore.DB.QueryContext(ctx, `SELECT memberGuid FROM group_member WHERE guid = ?`, g.DBID)
			if err == nil {
				inMembers := make(map[uint64]struct{}, len(g.Members))
				for _, m := range g.Members {
					inMembers[m.GUID] = struct{}{}
				}
				for rows.Next() {
					var memberGUID uint64
					if rows.Scan(&memberGUID) != nil {
						continue
					}
					if _, ok := inMembers[memberGUID]; ok {
						continue
					}
					if _, ok := connected[memberGUID]; !ok {
						sendNotReady(memberGUID)
					}
				}
				_ = rows.Close()
			}
		}
	} else {
		// Answer from a group member
		state, err := r.ReadU8()
		if err != nil {
			return true
		}
		b := protocol.NewBuffer(9)
		b.WriteU64(s.playerGUID)
		b.WriteU8(state)
		pkt := b.Bytes()
		// Broadcast the reply to leader and assistants (Group::BroadcastReadyCheck)
		srv.sessionsMu.RLock()
		for sess := range srv.sessions {
			if sess.groupID == s.groupID && g.isLeaderOrAssistant(sess.playerGUID) {
				_ = sess.write(uint16(protocol.OpcodeMSG_RAID_READY_CHECK_CONFIRM), pkt, true)
			}
		}
		srv.sessionsMu.RUnlock()
	}
	return true
}

// handleRaidReadyCheckFinished processes MSG_RAID_READY_CHECK_FINISHED (0x3C6).
// Reference: WorldSession::HandleRaidReadyCheckFinishedOpcode (GroupHandler.cpp:722)
// is a deliberate no-op (the whole body is commented out): the server never sends
// MSG_RAID_READY_CHECK_FINISHED — the client ends the check when it has received
// all MSG_RAID_READY_CHECK_CONFIRM replies. Broadcasting it here would end the
// ready-check display early, diverging from C++.
func (s *session) handleRaidReadyCheckFinished(_ context.Context, _ []byte) bool {
	return true
}

// sendPartyResult is a helper to write SMSG_PARTY_COMMAND_RESULT.
func (s *session) sendPartyResult(op uint32, member string, result uint32) bool {
	return s.write(uint16(protocol.OpcodeSMSG_PARTY_COMMAND_RESULT), buildPartyCommandResult(op, member, result), true) == nil
}

// toLower is a simple ASCII lowercase helper.
func toLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// randomRollMax is the maximum roll value (matching TrinityCore).
const randomRollMax = 10000

// handleRandomRoll processes MSG_RANDOM_ROLL.
// TrinityCore: WorldSession::HandleRandomRollOpcode.
func (s *session) handleRandomRoll(_ context.Context, payload []byte) bool {
	if !s.playerLoaded {
		return true
	}
	r := protocol.NewReader(payload)
	minimum, err := r.ReadU32()
	if err != nil {
		return true
	}
	maximum, err := r.ReadU32()
	if err != nil {
		return true
	}
	if minimum > maximum || maximum > randomRollMax {
		return true
	}
	s.doRandomRoll(minimum, maximum)
	return true
}

// doRandomRoll mirrors Player::DoRandomRoll (Player.cpp:27170-27187):
// an inclusive roll over [minimum, maximum], sent as MSG_RANDOM_ROLL
// (Min, Max, Result, Roller packed GUID) to the whole group, or to the
// roller alone when ungrouped. No chat message is involved — the client
// renders the roll line from the packet. Callers validate the range
// (HandleRandomRollOpcode, GroupHandler.cpp:527: minimum <= maximum <=
// 10000); rand.Intn(max-min+1) is inclusive on both ends, and
// min == max yields min, matching urand.
func (s *session) doRandomRoll(minimum, maximum uint32) uint32 {
	rolled := minimum + uint32(rand.Intn(int(maximum-minimum)+1))

	// MSG_RANDOM_ROLL reply: Min u32, Max u32, Result u32, Roller packed guid
	// (MiscPackets.cpp:174-179: operator<< on ObjectGuid packs it)
	b := protocol.NewBuffer(20)
	b.WriteU32(minimum)
	b.WriteU32(maximum)
	b.WriteU32(rolled)
	b.WritePackedGUID(s.playerGUID)
	pkt := b.Bytes()

	_ = s.write(uint16(protocol.OpcodeMSG_RANDOM_ROLL), pkt, true)
	// Broadcast to group members if in a group
	if s.groupID != 0 {
		srv := s.server
		srv.sessionsMu.RLock()
		for sess := range srv.sessions {
			if sess.groupID == s.groupID && sess != s {
				_ = sess.write(uint16(protocol.OpcodeMSG_RANDOM_ROLL), pkt, true)
			}
		}
		srv.sessionsMu.RUnlock()
	}
	return rolled
}

// handleGroupAssistantLeader processes CMSG_GROUP_ASSISTANT_LEADER (0x28F).
// Reference: WorldSession::HandleGroupAssistantLeaderOpcode (GroupHandler.cpp:633).
func (s *session) handleGroupAssistantLeader(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 9 || s.groupID == 0 || s.server == nil {
		return true
	}
	r := protocol.NewReader(payload)
	guid, err := r.ReadU64()
	if err != nil {
		return true
	}
	apply, err := r.ReadU8()
	if err != nil {
		return true
	}

	s.server.groupsMu.Lock()
	grp := s.server.groups[s.groupID]
	// HandleGroupAssistantLeaderOpcode (GroupHandler.cpp:633) gates on
	// leader; Group::SetGroupMemberFlag (Group.cpp: "Assistants, main
	// assistants and main tanks are only available in raid groups") refuses
	// the whole operation for non-raid groups — a 5-man party leader's
	// assistant promotion is silently ignored.
	if grp == nil || !grp.IsRaid || !grp.isLeader(s.playerGUID) {
		s.server.groupsMu.Unlock()
		return true
	}

	// C++-exact: Group::SetGroupMemberFlag finds the member slot and returns
	// silently for an unknown guid; a found member is toggled and the roster
	// rebroadcast unconditionally (SendUpdate runs after ToggleGroupMemberFlag
	// even for a no-op toggle).
	member := false
	var memberFlags uint8
	for i := range grp.Members {
		if grp.Members[i].GUID == guid {
			if apply != 0 {
				grp.Members[i].Flags |= memberFlagAssistant
			} else {
				grp.Members[i].Flags &^= memberFlagAssistant
			}
			memberFlags = grp.Members[i].Flags
			member = true
			break
		}
	}
	s.server.groupsMu.Unlock()

	if member {
		// Group::SetGroupMemberFlag (Group.cpp:2619) persists the flag to the
		// DB (CHAR_UPD_GROUP_MEMBER_FLAG) before the broadcast.
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_UPD_GROUP_MEMBER_FLAG"), memberFlags, guid)
		}
		s.server.broadcastGroupList(grp)
	}
	return true
}

// handleGroupChangeSubGroup processes CMSG_GROUP_CHANGE_SUB_GROUP (0x27E).
// Reference: WorldSession::HandleGroupChangeSubGroupOpcode (GroupHandler.cpp:600).
func (s *session) handleGroupChangeSubGroup(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 2 || s.groupID == 0 || s.server == nil {
		return true
	}
	r := protocol.NewReader(payload)
	name, err := r.ReadCString()
	if err != nil {
		return true
	}
	groupNr, err := r.ReadU8()
	if err != nil || groupNr >= 8 { // MAX_RAID_SUBGROUPS = 8
		return true
	}

	s.server.groupsMu.Lock()
	grp := s.server.groups[s.groupID]
	// HandleGroupChangeSubGroupOpcode (GroupHandler.cpp:594) gates on
	// leader-or-assistant; Group::HasFreeSlotSubGroup (Group.cpp:2565) needs
	// the raid subgroup counters, which only exist for raid groups
	// (_initRaidSubGroupsCounter runs in Group::Create/Load/ConvertToRaid
	// only when GROUPTYPE_RAID is set) — so a 5-man party is silently
	// refused here, and Group::ChangeMembersGroup's own isRaidGroup gate
	// (Group.cpp:1898) double-enforces it.
	if grp == nil || !grp.IsRaid || !grp.isLeaderOrAssistant(s.playerGUID) {
		s.server.groupsMu.Unlock()
		return true
	}
	bgRaid := grp.bgRaidInstance != 0

	// HasFreeSlotSubGroup counts m_subGroupsCounts, which includes offline
	// slots (Group.cpp:2565-2567); Go's Members roster is online-only, so
	// for a persisted group the row count is the slot count. DBID-0 and
	// BG-raid groups keep the runtime count.
	subCount := grp.countInSubGroup(groupNr)
	if !bgRaid && grp.DBID != 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var n int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM group_member WHERE guid = ? AND subgroup = ?", grp.DBID, groupNr).Scan(&n); err == nil {
			subCount = int(n)
		}
	}
	if subCount >= 5 {
		s.server.groupsMu.Unlock()
		return true
	}

	var found bool
	var movedGUID uint64
	for i := range grp.Members {
		if strings.EqualFold(grp.Members[i].Name, name) {
			if grp.Members[i].SubGroup != groupNr {
				grp.Members[i].SubGroup = groupNr
				movedGUID = grp.Members[i].GUID
				found = true
			}
			break
		}
	}
	// ChangeMembersGroup "allows setting sub groups both for online or
	// offline members" (Group.cpp:1898-1900), and the handler resolves an
	// offline target via the character cache (GroupHandler.cpp:622-627).
	// Go's roster is online-only, so an offline member is resolved from
	// the group_member rows instead; a same-subgroup target moves nothing
	// and broadcasts nothing, as in C++.
	var offFound bool
	var offGUID uint64
	if !found && !bgRaid && grp.DBID != 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT gm.memberGuid, gm.subgroup, c.name FROM group_member gm JOIN characters c ON c.guid = gm.memberGuid WHERE gm.guid = ?`, grp.DBID)
		if err == nil {
			for rows.Next() {
				var mg, sg int64
				var mn string
				if rows.Scan(&mg, &sg, &mn) != nil {
					continue
				}
				if strings.EqualFold(mn, name) {
					if uint8(sg) != groupNr {
						offFound = true
						offGUID = uint64(mg)
					}
					break
				}
			}
			rows.Close()
		}
	}
	s.server.groupsMu.Unlock()

	if found {
		if !bgRaid && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_UPD_GROUP_MEMBER_SUBGROUP"), groupNr, movedGUID)
		}
		s.server.broadcastGroupList(grp)
	} else if offFound {
		_, _ = s.server.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_UPD_GROUP_MEMBER_SUBGROUP"), groupNr, offGUID)
		s.server.broadcastGroupList(grp)
	}
	return true
}

// handleResetInstances processes CMSG_RESET_INSTANCES (0x31D).
// Reference: WorldSession::HandleResetInstancesOpcode (MiscHandler.cpp:1255).
func (s *session) handleResetInstances(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}

	if s.groupID != 0 && s.server != nil {
		grp := s.server.findGroupByID(s.groupID)
		if grp != nil {
			// C++ only the leader's call does anything.
			if grp.LeaderGUID != s.playerGUID {
				return true
			}
			// Group::ResetInstances (Group.cpp:2192) is a no-op for BG/BF groups.
			if grp.GroupType&0x01 != 0 {
				return true
			}
			// The handler calls only group->ResetInstances: the GROUP's binds
			// (group_instance) are reset, not each member's own binds.
			for _, r := range resettableBinds(s.server, s.instanceBindsForGroup(ctx, grp.DBID), grp.DungeonDiff, true, false) {
				if s.server.instanceHasLivePlayers(r.mapID, r.instanceID) {
					// Loaded map with players inside: the reset fails and the
					// bind is kept (Group::ResetInstances SendResetInstanceFailed
					// arm, Group.cpp:2229-2231). InstanceMap::Reset fails on
					// HavePlayers() for any player on the map (Map.cpp:4076),
					// not just group members, and notifies each player inside
					// to leave (Map.cpp:4078-4082).
					s.sendResetInstanceFailed(0, r.mapID)
					s.server.notifyInstanceResetFailed(r.mapID, r.instanceID)
					continue
				}
				if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
					_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM group_instance WHERE guid = ? AND instance = ? AND permanent = 0", grp.DBID, r.instanceID)
				}
				// Group::ResetInstances (Group.cpp:2206-2272): a reset that
				// empties the map unloads it — corpse rows go with the map
				// (Map::DeleteCorpseData, Map.cpp:4182) and offline members'
				// saved positions move to the instance-entrance graveyard
				// (:2256-2272). C++ fails the reset when any player is inside
				// (InstanceMap::Reset, Map.cpp:4076); the occupied arm above
				// already continued, so this instance is empty here.
				if s.isDungeonMap(r.mapID) && !s.server.instanceHasLivePlayers(r.mapID, r.instanceID) {
					s.deleteCorpseDataForMap(ctx, r.mapID, r.instanceID)
					s.server.deleteRespawnRowsForInstance(ctx, r.mapID, r.instanceID)
					s.server.unloadInstanceRuntimeState(ctx, r.mapID, r.instanceID)
					s.repositionOfflineGroupMembersToEntrance(ctx, grp, r.mapID)
				}
				s.sendGroupInstanceReset(grp, r.mapID)
			}
			return true
		}
	}

	// Solo player path: Player::ResetInstances(INSTANCE_RESET_ALL, false)
	// (Player.cpp:20648). A loaded instance with players inside fails its
	// reset (InstanceMap::Reset, Map.cpp:4076-4082): the bind is kept and
	// each player inside is notified to leave; SendResetInstanceSuccess
	// is sent per reset map.
	for _, mapID := range s.resetCharacterBinds(ctx, s.playerGUID, s.player.DungeonDifficulty, true, false) {
		resetBuf := protocol.NewBuffer(4)
		resetBuf.WriteU32(mapID)
		_ = s.write(uint16(protocol.OpcodeSMSG_INSTANCE_RESET), resetBuf.Bytes(), true)
	}
	return true
}

// raidMapID mirrors dungeonMapID for the DBC IsRaid() lookup.
func raidMapID(srv *Server, mapID uint32) bool {
	if srv != nil && srv.Data != nil {
		if m, ok, err := srv.Data.Map(mapID); ok && err == nil {
			return m.IsRaid()
		}
	}
	return false
}

// repositionOfflineGroupMembersToEntrance mirrors the offline-member arm of
// Group::ResetInstances (Group.cpp:2256-2272): every group member with no
// connected session has their characters row moved to the closest graveyard
// of the instance entrance (CHAR_UPD_CHARACTER_POSITION_BY_MAPID,
// CharacterDatabase.cpp:405). The zone column uses the graveyard map's root
// area — Go has no Zone2MapCoordinates bridge for sMapMgr->GetZoneId.
func (s *session) repositionOfflineGroupMembersToEntrance(ctx context.Context, grp *groupState, mapID uint32) {
	if s == nil || s.server == nil || s.player == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || grp == nil {
		return
	}
	entranceMap, ex, ey, ez, eo, ok := s.instanceGoBackTrigger(ctx, mapID)
	if !ok {
		return
	}
	grave, graveFound := s.server.closestGraveyard(ctx, ex, ey, ez, entranceMap, 0, playerTeam(s.player.Race))
	if !graveFound {
		return
	}
	zoneID := uint32(0)
	if s.server.Data != nil {
		if mapEntry, entryFound, err := s.server.Data.Map(grave.MapID); err == nil && entryFound {
			zoneID = s.server.rootAreaID(mapEntry.AreaTableID)
		}
	}
	for _, mem := range grp.Members {
		if s.server.findSessionByGUID(mem.GUID) != nil {
			continue
		}
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx,
			"UPDATE characters SET position_x = ?, position_y = ?, position_z = ?, orientation = ?, map = ?, zone = ?, trans_x = 0, trans_y = 0, trans_z = 0, transguid = 0, taxi_path = '', cinematic = 1 WHERE guid = ? AND map = ?",
			grave.X, grave.Y, grave.Z, eo, grave.MapID, zoneID, mem.GUID, mapID)
	}
}

// resettableBinds filters bind rows the way Player::ResetInstances /
// Group::ResetInstances iterate them (Player.cpp:20648, Group.cpp:2192):
// only binds at the current difficulty, only resettable (non-permanent)
// saves. Player.cpp:20654 / Group.cpp:2191 skip binds whose raid-ness
// mismatches the call's isRaid for every method: a dungeon difficulty
// change never touches raid binds and a raid difficulty change never
// touches dungeon binds. For INSTANCE_RESET_ALL (resetAll, always
// isRaid=false) C++ additionally skips everything when the difficulty is
// heroic (Player.cpp:20658-20667: "the reset all instances method can only
// reset normal maps").
func resettableBinds(srv *Server, rows []instanceBindRow, curDiff uint8, resetAll, isRaid bool) []instanceBindRow {
	var out []instanceBindRow
	for _, r := range rows {
		if r.difficulty != curDiff || r.permanent {
			continue
		}
		// Player.cpp:20654 / Group.cpp:2191 skip binds whose map id has no
		// DBC entry, before the raid-ness test.
		if srv != nil && srv.Data != nil {
			if _, ok, err := srv.Data.Map(r.mapID); err != nil || !ok {
				continue
			}
		}
		if raidMapID(srv, r.mapID) != isRaid {
			continue
		}
		if resetAll && curDiff == 1 { // DUNGEON_DIFFICULTY_HEROIC
			continue
		}
		out = append(out, r)
	}
	return out
}

// resetCharacterBinds mirrors the bind-reset core of Player::ResetInstances
// (Player.cpp:20648): every resettable bind of one character at curDiff is
// deleted from character_instance (corpse rows go with the maps) and the
// reset map ids are returned in DB order for the SendResetInstanceSuccess
// arms (Player.cpp:20674, :20686).
func (s *session) resetCharacterBinds(ctx context.Context, charGUID uint64, curDiff uint8, resetAll, isRaid bool) []uint32 {
	return s.resetCharacterBindsNotify(ctx, charGUID, curDiff, resetAll, isRaid, true)
}

// resetCharacterBindsNotify is resetCharacterBinds with the occupied-arm
// notify switchable: InstanceMap::Reset notifies occupants only for
// INSTANCE_RESET_ALL / INSTANCE_RESET_CHANGE_DIFFICULTY (Map.cpp:4078);
// INSTANCE_RESET_GROUP_JOIN arms unloadWhenEmpty silently, so the join
// path passes notifyOccupied=false.
func (s *session) resetCharacterBindsNotify(ctx context.Context, charGUID uint64, curDiff uint8, resetAll, isRaid, notifyOccupied bool) []uint32 {
	binds := resettableBinds(s.server, s.instanceBindsForCharacter(ctx, charGUID), curDiff, resetAll, isRaid)
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	cdb := s.server.CharactersStore.DB
	var out []uint32
	for _, r := range binds {
		// Player::ResetInstances (Player.cpp:20670-20676): a loaded map that
		// won't reset — players inside — keeps its bind, and
		// InstanceMap::Reset notifies each player inside to leave
		// (Map.cpp:4076-4082). Go models map presence by online players
		// in that instance copy (instanceHasLivePlayers).
		if s.server.instanceHasLivePlayers(r.mapID, r.instanceID) {
			if notifyOccupied {
				s.server.notifyInstanceResetFailed(r.mapID, r.instanceID)
			}
			continue
		}
		// A successful reset unloads the map and corpse rows go with it
		// (Map::DeleteCorpseData, Map.cpp:4182). No graveyard arm on the
		// solo path (Player.cpp:20648-20686).
		if s.isDungeonMap(r.mapID) {
			s.deleteCorpseDataForMap(ctx, r.mapID, r.instanceID)
			s.server.deleteRespawnRowsForInstance(ctx, r.mapID, r.instanceID)
			s.server.unloadInstanceRuntimeState(ctx, r.mapID, r.instanceID)
		}
		// InstanceSave::DeleteFromDB (InstanceSaveMgr.cpp:242-245): the
		// instance row goes with every character_instance and group_instance
		// row for that instance id, not just this player's bind.
		_, _ = cdb.ExecContext(ctx, "DELETE FROM instance WHERE id = ?", r.instanceID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_instance WHERE instance = ?", r.instanceID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM group_instance WHERE instance = ?", r.instanceID)
		out = append(out, r.mapID)
	}
	return out
}

// resetGroupBinds mirrors Group::ResetInstances (Group.cpp:2192) for the
// group's own binds at the group's current difficulty (raid or dungeon).
// It returns the reset map ids for the SendResetInstanceSuccess arms and the
// binds whose instance was occupied, for the SendResetInstanceFailed arm:
// on a difficulty change C++ unbinds even an occupied instance
// (Group.cpp:2238-2280, CHAR_DEL_GROUP_INSTANCE_BY_INSTANCE) but answers
// Failed(0) instead of Success.
func (s *session) resetGroupBinds(ctx context.Context, grp *groupState, isRaid bool) (reset []uint32, failed []instanceBindRow) {
	curDiff := grp.DungeonDiff
	if isRaid {
		curDiff = grp.RaidDiff
	}
	binds := resettableBinds(s.server, s.instanceBindsForGroup(ctx, grp.DBID), curDiff, false, isRaid)
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil, nil
	}
	cdb := s.server.CharactersStore.DB
	for _, r := range binds {
		if s.server.instanceHasLivePlayers(r.mapID, r.instanceID) {
			// Occupied: the group bind goes (Group.cpp:2273-2280) but the
			// instance save stays — no DeleteFromDB on this arm.
			_, _ = cdb.ExecContext(ctx, "DELETE FROM group_instance WHERE instance = ?", r.instanceID)
			failed = append(failed, r)
			continue
		}
		// Empty: InstanceMap::Reset's empty arm (Map.cpp:4112-4117)
		// sets resetAfterUnload, so UnloadAll deletes respawn and
		// corpse data with the runtime state; then
		// InstanceSave::DeleteFromDB (InstanceSaveMgr.cpp:242-245).
		if s.isDungeonMap(r.mapID) {
			s.deleteCorpseDataForMap(ctx, r.mapID, r.instanceID)
			s.server.deleteRespawnRowsForInstance(ctx, r.mapID, r.instanceID)
			s.server.unloadInstanceRuntimeState(ctx, r.mapID, r.instanceID)
		}
		_, _ = cdb.ExecContext(ctx, "DELETE FROM instance WHERE id = ?", r.instanceID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_instance WHERE instance = ?", r.instanceID)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM group_instance WHERE instance = ?", r.instanceID)
		reset = append(reset, r.mapID)
	}
	return reset, failed
}

// sendDungeonDifficulty mirrors Player::SendDungeonDifficulty
// (Player.cpp:20615): MSG_SET_DUNGEON_DIFFICULTY, u32 difficulty, u32 1,
// u32 isInGroup. C++ always sends it server->client (the MSG_ opcode is
// bidirectional).
func (s *session) sendDungeonDifficulty(difficulty uint8, isInGroup bool) {
	inGroup := uint32(0)
	if isInGroup {
		inGroup = 1
	}
	buf := protocol.NewBuffer(12)
	buf.WriteU32(uint32(difficulty))
	buf.WriteU32(1)
	buf.WriteU32(inGroup)
	_ = s.write(uint16(protocol.OpcodeMSG_SET_DUNGEON_DIFFICULTY), buf.Bytes(), true)
}

// sendRaidDifficulty mirrors Player::SendRaidDifficulty (Player.cpp:20625).
func (s *session) sendRaidDifficulty(difficulty uint8, isInGroup bool) {
	inGroup := uint32(0)
	if isInGroup {
		inGroup = 1
	}
	buf := protocol.NewBuffer(12)
	buf.WriteU32(uint32(difficulty))
	buf.WriteU32(1)
	buf.WriteU32(inGroup)
	_ = s.write(uint16(protocol.OpcodeMSG_SET_RAID_DIFFICULTY), buf.Bytes(), true)
}

// sendResetFailedNotify mirrors Player::SendResetFailedNotify
// (Player.cpp:20635-20640): SMSG_RESET_FAILED_NOTIFY, u32 map id, sent
// directly to one player inside an instance whose reset failed.
func (s *session) sendResetFailedNotify(mapID uint32) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(4)
	buf.WriteU32(mapID)
	_ = s.write(uint16(protocol.OpcodeSMSG_RESET_FAILED_NOTIFY), buf.Bytes(), true)
}

// sendResetInstanceFailed mirrors Player::SendResetInstanceFailed
// (Player.cpp:20698-20709): SMSG_INSTANCE_RESET_FAILED, u32 reason first
// then u32 map id, sent directly to the requester. Reason 0 is the only
// one C++ ever sends (players inside the instance).
func (s *session) sendResetInstanceFailed(reason, mapID uint32) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU32(reason)
	buf.WriteU32(mapID)
	_ = s.write(uint16(protocol.OpcodeSMSG_INSTANCE_RESET_FAILED), buf.Bytes(), true)
}

// sendGroupInstanceReset sends SMSG_INSTANCE_RESET to the requester, or to
// the whole group when InstancesResetAnnounce is on (Group.cpp:2221-2231).
func (s *session) sendGroupInstanceReset(grp *groupState, mapID uint32) {
	targets := []*session{s}
	if s.server.Config.InstancesResetAnnounce {
		targets = s.server.getGroupSessions(grp.ID)
	}
	for _, target := range targets {
		if target == nil || !target.playerLoaded {
			continue
		}
		buf := protocol.NewBuffer(4)
		buf.WriteU32(mapID)
		_ = target.write(uint16(protocol.OpcodeSMSG_INSTANCE_RESET), buf.Bytes(), true)
	}
}

// notifyInstanceResetFailed mirrors the notify arm of InstanceMap::Reset
// (Map.cpp:4076-4082): every player inside the instance is told to leave
// so it can be reset.
func (s *Server) notifyInstanceResetFailed(mapID, instanceID uint32) {
	for _, sess := range s.sessionsInInstance(mapID, instanceID) {
		sess.sendResetFailedNotify(mapID)
	}
}

// handleSetDungeonDifficulty processes MSG_SET_DUNGEON_DIFFICULTY (0x329).
// Reference: WorldSession::HandleSetDungeonDifficultyOpcode (MiscHandler.cpp:1268).
func (s *session) handleSetDungeonDifficulty(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	// len(payload) >= 4 is guarded above, so this read cannot fail; a
	// short read would drop the packet with the connection open
	// (WorldSession.cpp:432), never close it.
	mode, err := r.ReadU32()
	if err != nil {
		return true
	}
	// mode >= MAX_DUNGEON_DIFFICULTY (3: 0=Normal, 1=Heroic, 2=Epic,
	// DBCEnums.h:294) is silently dropped, never clamped
	// (MiscHandler.cpp:1275-1280).
	if mode >= 3 {
		return true
	}
	if uint8(mode) == s.player.DungeonDifficulty {
		return true
	}
	// Cannot change the difficulty from inside an instance.
	if s.isDungeonMap(s.player.Map) {
		return true
	}
	if s.groupID != 0 && s.server != nil {
		grp := s.server.findGroupByID(s.groupID)
		// Only the group leader's call does anything.
		if grp == nil || grp.LeaderGUID != s.playerGUID {
			return true
		}
		groupSessions := s.server.getGroupSessions(s.groupID)
		for _, memSess := range groupSessions {
			// == !groupGuy->IsInWorld() -> return.
			if memSess == nil || !memSess.playerLoaded || memSess.player == nil {
				return true
			}
			// == GetMap()->IsNonRaidDungeon() -> return.
			if s.isDungeonMap(memSess.player.Map) && !raidMapID(s.server, memSess.player.Map) {
				return true
			}
		}
		// Group::ResetInstances is a no-op for BG/BF groups
		// (Group.cpp:2179-2180), but the difficulty is set even then
		// (MiscHandler.cpp:1315-1316).
		if grp.GroupType&0x01 == 0 {
			// group->ResetInstances(INSTANCE_RESET_CHANGE_DIFFICULTY, false, _player):
			// an occupied instance answers Failed(0) instead (Group.cpp:2221).
			reset, failed := s.resetGroupBinds(ctx, grp, false)
			for _, mapID := range reset {
				s.sendGroupInstanceReset(grp, mapID)
			}
			for _, r := range failed {
				s.sendResetInstanceFailed(0, r.mapID)
				s.server.notifyInstanceResetFailed(r.mapID, r.instanceID)
			}
		}
		// group->SetDungeonDifficulty (Group.cpp:2116): the in-memory set
		// and the member echo run for every group type; only the DB
		// persist is skipped for BG/BF groups.
		s.server.groupsMu.Lock()
		grp.DungeonDiff = uint8(mode)
		s.server.groupsMu.Unlock()
		if grp.GroupType&0x01 == 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE `groups` SET difficulty = ? WHERE guid = ?", mode, grp.DBID)
		}
		for _, memSess := range groupSessions {
			if memSess == nil || !memSess.playerLoaded || memSess.player == nil {
				continue
			}
			memSess.player.DungeonDifficulty = uint8(mode)
			memSess.sendDungeonDifficulty(uint8(mode), true)
		}
		return true
	}
	// Solo path: _player->ResetInstances(INSTANCE_RESET_CHANGE_DIFFICULTY,
	// false) then SetDungeonDifficulty; C++ sends no difficulty echo back
	// on the solo path.
	for _, mapID := range s.resetCharacterBinds(ctx, s.playerGUID, s.player.DungeonDifficulty, false, false) {
		resetBuf := protocol.NewBuffer(4)
		resetBuf.WriteU32(mapID)
		_ = s.write(uint16(protocol.OpcodeSMSG_INSTANCE_RESET), resetBuf.Bytes(), true)
	}
	s.player.DungeonDifficulty = uint8(mode)
	return true
}

// handleSetRaidDifficulty processes MSG_SET_RAID_DIFFICULTY (0x4EB).
// Reference: WorldSession::HandleSetRaidDifficultyOpcode (MiscHandler.cpp:1327).
func (s *session) handleSetRaidDifficulty(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	// len(payload) >= 4 is guarded above, so this read cannot fail; a
	// short read would drop the packet with the connection open
	// (WorldSession.cpp:432), never close it.
	mode, err := r.ReadU32()
	if err != nil {
		return true
	}
	// mode >= MAX_RAID_DIFFICULTY (4: 0=10N, 1=25N, 2=10H, 3=25H,
	// DBCEnums.h:295) is silently dropped, never clamped
	// (MiscHandler.cpp:1334-1339).
	if mode >= 4 {
		return true
	}
	// Cannot change the difficulty from inside an instance (note: the raid
	// handler checks IsDungeon for the player, before the same-mode check).
	if s.isDungeonMap(s.player.Map) {
		return true
	}
	if uint8(mode) == s.player.RaidDifficulty {
		return true
	}
	if s.groupID != 0 && s.server != nil {
		grp := s.server.findGroupByID(s.groupID)
		// Only the group leader's call does anything.
		if grp == nil || grp.LeaderGUID != s.playerGUID {
			return true
		}
		groupSessions := s.server.getGroupSessions(s.groupID)
		for _, memSess := range groupSessions {
			// == !groupGuy->IsInWorld() -> return.
			if memSess == nil || !memSess.playerLoaded || memSess.player == nil {
				return true
			}
			// == GetMap()->IsRaid() -> return.
			if raidMapID(s.server, memSess.player.Map) {
				return true
			}
		}
		// Group::ResetInstances is a no-op for BG/BF groups
		// (Group.cpp:2179-2180), but the difficulty is set even then
		// (MiscHandler.cpp:1380-1381).
		if grp.GroupType&0x01 == 0 {
			// group->ResetInstances(INSTANCE_RESET_CHANGE_DIFFICULTY, true, _player):
			// an occupied instance answers Failed(0) instead (Group.cpp:2221).
			reset, failed := s.resetGroupBinds(ctx, grp, true)
			for _, mapID := range reset {
				s.sendGroupInstanceReset(grp, mapID)
			}
			for _, r := range failed {
				s.sendResetInstanceFailed(0, r.mapID)
				s.server.notifyInstanceResetFailed(r.mapID, r.instanceID)
			}
		}
		// group->SetRaidDifficulty (Group.cpp:2140): the in-memory set and
		// the member echo run for every group type; only the DB persist is
		// skipped for BG/BF groups.
		s.server.groupsMu.Lock()
		grp.RaidDiff = uint8(mode)
		s.server.groupsMu.Unlock()
		if grp.GroupType&0x01 == 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE `groups` SET raiddifficulty = ? WHERE guid = ?", mode, grp.DBID)
		}
		for _, memSess := range groupSessions {
			if memSess == nil || !memSess.playerLoaded || memSess.player == nil {
				continue
			}
			memSess.player.RaidDifficulty = uint8(mode)
			memSess.sendRaidDifficulty(uint8(mode), true)
		}
		return true
	}
	// Solo path: _player->ResetInstances(INSTANCE_RESET_CHANGE_DIFFICULTY,
	// true) then SetRaidDifficulty; C++ sends no difficulty echo back
	// on the solo path.
	for _, mapID := range s.resetCharacterBinds(ctx, s.playerGUID, s.player.RaidDifficulty, false, true) {
		resetBuf := protocol.NewBuffer(4)
		resetBuf.WriteU32(mapID)
		_ = s.write(uint16(protocol.OpcodeSMSG_INSTANCE_RESET), resetBuf.Bytes(), true)
	}
	s.player.RaidDifficulty = uint8(mode)
	return true
}

func (s *session) isDungeonMap(mapID uint32) bool {
	var srv *Server
	if s != nil {
		srv = s.server
	}
	return dungeonMapID(srv, mapID)
}

func (s *session) setPendingBind(instanceID uint64, mapID, diff, timer uint32) {
	if s == nil {
		return
	}
	s.pendingBindMu.Lock()
	s.pendingBindInstanceID = instanceID
	s.pendingBindMapID = mapID
	s.pendingBindDiff = diff
	s.pendingBindTimer = timer
	s.pendingBindMu.Unlock()
}

func (s *session) takePendingBind() (uint64, uint32, uint32, bool) {
	if s == nil {
		return 0, 0, 0, false
	}
	s.pendingBindMu.Lock()
	defer s.pendingBindMu.Unlock()
	if s.pendingBindInstanceID == 0 {
		return 0, 0, 0, false
	}
	instanceID, mapID, difficulty := s.pendingBindInstanceID, s.pendingBindMapID, s.pendingBindDiff
	s.pendingBindInstanceID, s.pendingBindMapID, s.pendingBindDiff, s.pendingBindTimer = 0, 0, 0, 0
	return instanceID, mapID, difficulty, true
}

// hasPendingBind mirrors Player::HasPendingBind (Player.h:2067) — a nonzero
// _pendingBindId means the instance-lock warning query is still outstanding.
func (s *session) hasPendingBind() bool {
	if s == nil {
		return false
	}
	s.pendingBindMu.Lock()
	defer s.pendingBindMu.Unlock()
	return s.pendingBindInstanceID != 0
}

func (s *Server) updatePendingInstanceBinds(ctx context.Context, elapsed time.Duration) {
	if s == nil || elapsed <= 0 {
		return
	}
	elapsedMs := uint32(elapsed / time.Millisecond)
	if elapsedMs == 0 {
		return
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess != nil {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		sess.pendingBindMu.Lock()
		instanceID := sess.pendingBindInstanceID
		if instanceID == 0 {
			sess.pendingBindMu.Unlock()
			continue
		}
		if !sess.playerLoaded || sess.player == nil {
			sess.pendingBindMu.Unlock()
			sess.setPendingBind(0, 0, 0, 0)
			continue
		}
		if elapsedMs < sess.pendingBindTimer {
			sess.pendingBindTimer -= elapsedMs
			sess.pendingBindMu.Unlock()
			continue
		}
		sess.pendingBindTimer = 0
		sess.pendingBindMu.Unlock()
		if uint64(sess.player.InstanceID) != instanceID {
			sess.setPendingBind(0, 0, 0, 0)
			continue
		}
		_ = sess.handleInstanceLockResponse(ctx, []byte{1})
	}
}

func (s *session) sendInstanceLockWarningQuery(timeRemainingMs, completedEncounterMask uint32, extend uint8) {
	buf := protocol.NewBuffer(9)
	buf.WriteU32(timeRemainingMs)
	buf.WriteU32(completedEncounterMask)
	buf.WriteU8(extend)
	_ = s.write(uint16(protocol.OpcodeSMSG_INSTANCE_LOCK_WARNING_QUERY), buf.Bytes(), true)
}

func (s *session) sendCalendarRaidLockout(mapID, difficulty uint32, resetTimeSec uint32, instanceID uint64, add bool) {
	currTime := time.Now()
	op := uint16(protocol.OpcodeSMSG_CALENDAR_RAID_LOCKOUT_REMOVED)
	cap := 20
	if add {
		op = uint16(protocol.OpcodeSMSG_CALENDAR_RAID_LOCKOUT_ADDED)
		cap = 24
	}
	buf := protocol.NewBuffer(cap)
	if add {
		buf.WritePackedTime(currTime)
	}
	buf.WriteU32(mapID)
	buf.WriteU32(difficulty)
	buf.WriteU32(resetTimeSec)
	buf.WriteU64(instanceID)
	_ = s.write(op, buf.Bytes(), true)
}

func (s *session) sendCalendarRaidLockoutUpdated(mapID, difficulty uint32, resetTimeSec uint32) {
	currTime := time.Now()
	buf := protocol.NewBuffer(20)
	buf.WritePackedTime(currTime)
	buf.WriteU32(mapID)
	buf.WriteU32(difficulty)
	buf.WriteU32(0) // time delta
	buf.WriteU32(resetTimeSec)
	_ = s.write(uint16(protocol.OpcodeSMSG_CALENDAR_RAID_LOCKOUT_UPDATED), buf.Bytes(), true)
}

// handleInstanceLockResponse processes CMSG_INSTANCE_LOCK_RESPONSE (0x13F).
// Reference: WorldSession::HandleInstanceLockResponse (MiscHandler.cpp:1525).
func (s *session) handleInstanceLockResponse(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 1 {
		return true
	}

	instanceID, mapID, difficulty, hasPendingBind := s.takePendingBind()
	if !hasPendingBind {
		return true
	}

	accept := payload[0]
	if accept != 0 {
		// Player::BindToInstance() (Player.cpp:19189-19196) sends
		// SMSG_INSTANCE_SAVE_CREATED only when the pending save still
		// exists — a save reset between the warning and the answer sends
		// nothing and binds nothing.
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			var saveID int64
			if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT id FROM instance WHERE id = ?", instanceID).Scan(&saveID); err != nil {
				return true
			}
		}

		buf := protocol.NewBuffer(4)
		buf.WriteU32(0)
		_ = s.write(uint16(protocol.OpcodeSMSG_INSTANCE_SAVE_CREATED), buf.Bytes(), true)

		if !s.isMapAdmissionGM() {
			var resetTime uint32 = 7 * 86400
			if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				cdb := s.server.CharactersStore.DB
				var rt int64
				if err := cdb.QueryRowContext(ctx, "SELECT resettime FROM instance WHERE id = ?", instanceID).Scan(&rt); err == nil {
					now := time.Now().Unix()
					if rt > now {
						resetTime = uint32(rt - now)
					}
				}
				// Player::BindToInstance(InstanceSave*, true, EXTEND_STATE_KEEP)
				// (Player.cpp:19121): for a new bind the KEEP flag resolves to
				// EXTEND_STATE_NORMAL (1); re-binding the SAME save keeps the
				// player's current extend state (an EXTENDED lockout stays
				// extended). The delete covers the whole map+difficulty: C++
				// keys m_boundInstances by map, so re-binding to a different
				// instance of the same map REPLACES the old row (CHAR_UPD_CHAR_INSTANCE)
				// instead of leaving a stale second row behind.
				var oldInstance, oldExtend int64
				keepState := int64(1)
				if err := cdb.QueryRowContext(ctx, `SELECT i.id, ci.extendState FROM character_instance ci JOIN instance i ON i.id = ci.instance
					WHERE ci.guid = ? AND i.map = ? AND i.difficulty = ? LIMIT 1`,
					s.playerGUID, mapID, difficulty).Scan(&oldInstance, &oldExtend); err == nil && oldInstance == int64(instanceID) {
					keepState = oldExtend
				}
				_, _ = cdb.ExecContext(ctx, "DELETE FROM character_instance WHERE guid = ? AND instance IN (SELECT id FROM instance WHERE map = ? AND difficulty = ?)", s.playerGUID, mapID, difficulty)
				_, _ = cdb.ExecContext(ctx, "INSERT INTO character_instance (guid, instance, permanent, extendState) VALUES (?, ?, 1, ?)", s.playerGUID, instanceID, keepState)
				// Eluna PLAYER_EVENT_ON_BIND_TO_INSTANCE (26): C++
				// Player::BindToInstance fires OnPlayerBindToInstance
				// (PlayerHooks.cpp) with (player, difficulty, mapid,
				// permanent) once the bind row lands; the GM arm above
				// writes no row, so it fires nothing. Returns are
				// discarded by every C++ call site.
				s.triggerPlayerEvent(ctx, scripting.PlayerEventBindToInstance, s.luaPlayer(), difficulty, mapID, true)
			}
			s.sendCalendarRaidLockout(mapID, difficulty, resetTime, instanceID, true)
		}
	} else {
		s.repopAtGraveyard(ctx)
	}

	return true
}

// handleSetSavedInstanceExtend processes CMSG_SET_SAVED_INSTANCE_EXTEND (0x292).
// Reference: WorldSession::HandleSetSavedInstanceExtend (CalendarHandler.cpp:786).
func (s *session) handleSetSavedInstanceExtend(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 9 {
		return true
	}
	r := protocol.NewReader(payload)
	mapID, err := r.ReadU32()
	if err != nil {
		return true
	}
	difficulty, err := r.ReadU32()
	if err != nil {
		return true
	}
	toggleExtend, err := r.ReadU8()
	if err != nil {
		return true
	}

	// Player::GetBoundInstance (Player.cpp:19067-19080) runs the requested
	// difficulty through GetDownscaledMapDifficultyData first and looks the
	// bind up under the DOWNSCALED difficulty — a map with a single mode
	// (e.g. a TBC raid with only difficulty 0) toggles its difficulty-0 bind
	// when the client sends difficulty 1, and a request whose difficulty
	// downscales to no MapDifficulty row at all finds no bind even if a
	// character_instance row exists at the raw difficulty. Previously Go
	// queried the raw difficulty, so single-mode binds never toggled and
	// no-DBC-row binds toggled wrongly. DBC-unavailable keeps the legacy
	// raw lookup rather than dropping the toggle.
	lookupDifficulty := difficulty
	if s.server != nil && s.server.Data != nil {
		if _, downscaled, found, dErr := s.server.Data.DownscaledMapDifficulty(mapID, difficulty); dErr == nil {
			if !found {
				return true
			}
			lookupDifficulty = downscaled
		}
	}
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB
		// CalendarHandler.cpp:793-800: GetBoundInstance(mapId, difficulty,
		// includeExpired = toggleExtend == 1) — the bind must exist and be
		// permanent, otherwise the toggle is a silent no-op.
		var curState, permanent int64
		err := cdb.QueryRowContext(ctx, `SELECT ci.extendState, ci.permanent 
			FROM character_instance ci JOIN instance i ON i.id = ci.instance 
			WHERE ci.guid = ? AND i.map = ? AND i.difficulty = ?`,
			s.playerGUID, mapID, lookupDifficulty).Scan(&curState, &permanent)
		if err != nil || permanent == 0 {
			return true
		}
		// CalendarHandler.cpp:793: GetBoundInstance(mapId, difficulty,
		// includeExpired = toggleExtend == 1) returns null for an
		// already-expired bind unless the toggle is exactly 1 — any other
		// value (including 2+) on an expired bind is a silent no-op, not a
		// resurrection of the bind to NORMAL.
		if toggleExtend != 1 && curState == 0 {
			return true
		}
		// CalendarHandler.cpp:802-806: !toggleExtend or an already-expired
		// bind resolves to EXTEND_STATE_NORMAL (1); toggling extend on from
		// NORMAL goes to EXTEND_STATE_EXTENDED (2). Note toggle-off is NORMAL,
		// not EXPIRED — the old code wrote 0 here, which made SendRaidInfo
		// report the lockout as expired.
		newState := int64(2)
		if toggleExtend == 0 || curState == 0 {
			newState = 1
		}
		_, _ = cdb.ExecContext(ctx, `UPDATE character_instance SET extendState = ?
			WHERE guid = ? AND instance IN (SELECT id FROM instance WHERE map = ? AND difficulty = ?)`,
			newState, s.playerGUID, mapID, lookupDifficulty)
		// The C++ handler ends here — BindToInstance writes the row and fires
		// OnPlayerBindToInstance (CalendarHandler.cpp:804, Player.cpp:19178);
		// it sends no calendar or raid packets (the
		// SendCalendarRaidLockoutUpdated call in the old code was Go-only
		// behavior with no C++ source).
		s.triggerPlayerEvent(ctx, scripting.PlayerEventBindToInstance, s.luaPlayer(), lookupDifficulty, mapID, true)
	}
	return true
}

const (
	groupUpdateFlagStatus      uint32 = protocol.GroupUpdateFlagStatus
	groupUpdateFlagCurHP       uint32 = protocol.GroupUpdateFlagCurrentHealth
	groupUpdateFlagMaxHP       uint32 = protocol.GroupUpdateFlagMaximumHealth
	groupUpdateFlagPowerType   uint32 = protocol.GroupUpdateFlagPowerType
	groupUpdateFlagCurPower    uint32 = protocol.GroupUpdateFlagCurrentPower
	groupUpdateFlagMaxPower    uint32 = protocol.GroupUpdateFlagMaximumPower
	groupUpdateFlagLevel       uint32 = protocol.GroupUpdateFlagLevel
	groupUpdateFlagZone        uint32 = protocol.GroupUpdateFlagZone
	groupUpdateFlagPosition    uint32 = protocol.GroupUpdateFlagPosition
	groupUpdateFlagAuras       uint32 = protocol.GroupUpdateFlagAuras
	groupUpdateFlagPetGUID     uint32 = protocol.GroupUpdateFlagPetGUID
	groupUpdateFlagPetName     uint32 = protocol.GroupUpdateFlagPetName
	groupUpdateFlagPetModel    uint32 = protocol.GroupUpdateFlagPetModelID
	groupUpdateFlagPetCurHP    uint32 = protocol.GroupUpdateFlagPetCurrentHealth
	groupUpdateFlagPetMaxHP    uint32 = protocol.GroupUpdateFlagPetMaximumHealth
	groupUpdateFlagPetPower    uint32 = protocol.GroupUpdateFlagPetPowerType
	groupUpdateFlagPetMaxPower uint32 = protocol.GroupUpdateFlagPetMaximumPower
	groupUpdateFlagPetAuras    uint32 = protocol.GroupUpdateFlagPetAuras
	groupUpdateFlagVehicleSeat uint32 = protocol.GroupUpdateFlagVehicleSeat
)

const (
	memberStatusOffline uint16 = 0x0000
	memberStatusOnline  uint16 = 0x0001
	memberStatusPvP     uint16 = 0x0002
	memberStatusDead    uint16 = 0x0004
	memberStatusGhost   uint16 = 0x0008
	memberStatusPvPFFA  uint16 = 0x0010
	// Group.h:59-67 — 0x0020 is MEMBER_STATUS_UNK3 (Lua map-position
	// calls), not AFK; MEMBER_STATUS_AFK = 0x0040, MEMBER_STATUS_DND =
	// 0x0080. The old values showed DND players as AFK and sent a
	// meaningless bit for AFK players on SMSG_PARTY_MEMBER_STATS_FULL.
	memberStatusAFK uint16 = 0x0040
	memberStatusDND uint16 = 0x0080
)

type groupAuraEntry = protocol.PartyMemberAura

type groupPetStats struct {
	guid         uint64
	name         string
	model        uint16
	health       uint32
	maxHealth    uint32
	powerType    uint8
	currentPower uint16
	maxPower     uint16
	auraMask     uint64
	auras        [64]groupAuraEntry
}

func groupAuraEntries(auras []*activeAura, targetGUID uint64) (uint64, [64]groupAuraEntry) {
	var mask uint64
	var entries [64]groupAuraEntry
	for _, aura := range auras {
		if !clientVisibleAura(aura) {
			continue
		}
		if aura.Slot >= 64 {
			// MAX_AURAS_GROUP_UPDATE (SpellAuraDefines.h:29): the raid
			// mask is 64 bits, so slots 64..254 never ride group stats.
			continue
		}
		flags := aura.EffectMask & 0x07
		if flags == 0 {
			flags = 0x01
		}
		if aura.CasterGUID == targetGUID {
			flags |= protocol.AuraFlagCaster
		}
		if aura.Positive {
			flags |= protocol.AuraFlagPositive
		} else {
			flags |= protocol.AuraFlagNegative
		}
		// No duration bit: party-member-stats packets write
		// AuraApplication::GetFlags() (SpellAuras.h:69, _flags from
		// _InitFlags), which never carries AFLAG_DURATION; that bit is
		// OR'd only into a local in AuraApplication::BuildUpdatePacket
		// (SpellAuras.cpp:237) for SMSG_AURA_UPDATE. A timed aura's
		// group-stats flag must stay 0x20-clear.
		entries[aura.Slot] = groupAuraEntry{SpellID: aura.SpellID, Flags: flags}
		mask |= uint64(1) << aura.Slot
	}
	return mask, entries
}

func (s *session) groupPetStats(ctx context.Context, target *session) groupPetStats {
	var result groupPetStats
	if s == nil || s.server == nil || target == nil || target.player == nil || target.player.PetGUID == 0 {
		return result
	}
	result.guid = target.player.PetGUID
	var entry, level, petType, health, mana, model int64
	petNumber := target.activePetNumber()
	if petNumber != 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT entry, level, COALESCE(PetType, 0), COALESCE(curhealth, 0), COALESCE(curmana, 0), COALESCE(modelid, 0), COALESCE(name, '') FROM character_pet WHERE id = ? AND owner = ?", petNumber, target.playerGUID).Scan(&entry, &level, &petType, &health, &mana, &model, &result.name)
	}
	hasMotion := false
	s.server.motionMu.Lock()
	if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, result.guid); motion != nil {
		hasMotion = true
		entry, level, health, petType = int64(motion.Entry), int64(motion.Level), int64(motion.Health), int64(motion.PetType)
		result.health, result.maxHealth = motion.Health, motion.MaxHealth
		if motion.DisplayIDKnown {
			// Pet::SetDisplayId group-model leg (Pet.cpp:2009-2011).
			model = int64(motion.DisplayID)
		}
		result.powerType = uint8(motion.PowerType)
		if motion.PowerType < uint32(len(motion.Powers)) {
			result.currentPower = uint16(motion.Powers[motion.PowerType])
			result.maxPower = uint16(motion.MaxPowers[motion.PowerType])
		}
	}
	s.server.motionMu.Unlock()
	result.model = uint16(model)
	if !hasMotion && health > 0 {
		result.health = uint32(health)
	}
	if !hasMotion && entry > 0 {
		_, maxHealth, _, maxMana := target.getPetStats(ctx, uint32(entry), uint32(maxUint32(uint32(level), 1)), uint8(petType), uint32(petNumber))
		result.maxHealth, result.maxPower = maxHealth, uint16(maxMana)
		if petType == int64(petTypeHunter) {
			result.powerType, result.maxPower = 2, uint16(petFocusMax)
		}
		// Pet::InitStatsForLevel (Pet.cpp:930-939): DK ghouls and risen
		// allies display POWER_ENERGY, full at summon (SetFullPower).
		if entry == 26125 || entry == 30230 {
			result.powerType, result.maxPower, result.currentPower = 3, uint16(petEnergyMax), uint16(petEnergyMax)
		} else {
			result.currentPower = uint16(mana)
		}
	}
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil && entry > 0 && (result.name == "" || result.model == 0) {
		var templateName string
		var displayID int64
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT name, COALESCE(NULLIF(modelid1, 0), NULLIF(modelid2, 0), NULLIF(modelid3, 0), NULLIF(modelid4, 0), 0) FROM creature_template WHERE entry = ?", entry).Scan(&templateName, &displayID)
		if result.name == "" {
			result.name = templateName
		}
		if result.model == 0 {
			result.model = uint16(displayID)
		}
	}
	var petAuras []*activeAura
	s.server.auraMu.Lock()
	for _, aura := range s.server.activeCreatureAuras[creatureAuraKeyForPlayer(*target.player, result.guid)] {
		if aura != nil {
			copy := *aura
			petAuras = append(petAuras, &copy)
		}
	}
	s.server.auraMu.Unlock()
	result.auraMask, result.auras = groupAuraEntries(petAuras, result.guid)
	return result
}

// handleRequestPartyMemberStats processes CMSG_REQUEST_PARTY_MEMBER_STATS (0x27F).
// Reference: WorldSession::HandleRequestPartyMemberStatsOpcode (GroupHandler.cpp:920),
// and GroupHandler::SendPartyMemberStats (GroupHandler.cpp:752).
func (s *session) handleRequestPartyMemberStats(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	r := protocol.NewReader(payload)
	targetGUID, _ := r.ReadU64()

	if s.server == nil {
		return true
	}

	targetSess := s.server.findSessionByGUID(targetGUID)
	if targetSess == nil || targetSess.player == nil {
		payload := protocol.BuildPartyMemberStatsFull(protocol.PartyMemberStatsFull{GUID: targetGUID, UpdateFlags: groupUpdateFlagStatus, Status: memberStatusOffline})
		_ = s.write(uint16(protocol.OpcodeSMSG_PARTY_MEMBER_STATS_FULL), payload, true)
		return true
	}

	tp := targetSess.player
	powerType := playerPowerType(tp)
	mask := groupUpdateFlagStatus | groupUpdateFlagCurHP | groupUpdateFlagMaxHP |
		groupUpdateFlagCurPower | groupUpdateFlagMaxPower |
		groupUpdateFlagLevel | groupUpdateFlagZone | groupUpdateFlagPosition |
		groupUpdateFlagAuras | groupUpdateFlagPetName | groupUpdateFlagPetModel | groupUpdateFlagPetAuras

	if powerType != 0 { // 0 = POWER_MANA
		mask |= groupUpdateFlagPowerType
	}
	pet := s.groupPetStats(ctx, targetSess)
	if pet.guid != 0 {
		mask |= groupUpdateFlagPetGUID | groupUpdateFlagPetCurHP | groupUpdateFlagPetMaxHP |
			groupUpdateFlagPetPower | groupUpdateFlagPetCurPower | groupUpdateFlagPetMaxPower
	}
	var vehicleSeat uint32
	if tp.VehicleGUID != 0 {
		if kit := s.server.getVehicleKit(tp.Map, tp.InstanceID, tp.VehicleGUID); kit != nil {
			if _, seat, _ := kit.GetSeatForPassenger(targetGUID); seat != nil {
				mask |= groupUpdateFlagVehicleSeat
				vehicleSeat = seat.ID
			}
		}
	}

	var status uint16 = memberStatusOnline
	if tp.Health == 0 {
		if tp.PlayerFlags&playerFlagGhost != 0 {
			status |= memberStatusGhost
		} else {
			status |= memberStatusDead
		}
	}
	if tp.PVPFlags&0x01 != 0 {
		status |= memberStatusPvP
	}
	if tp.PVPFlags&0x04 != 0 {
		status |= memberStatusPvPFFA
	}
	if tp.PlayerFlags&playerFlagAFK != 0 {
		status |= memberStatusAFK
	}
	if tp.PlayerFlags&playerFlagDND != 0 {
		status |= memberStatusDND
	}

	curPower := uint16(0)
	maxPower := uint16(0)
	if int(powerType) < len(tp.Powers) {
		curPower = uint16(tp.Powers[powerType])
		maxPower = uint16(tp.MaxPowers[powerType])
	}
	auraMask, auras := groupAuraEntries(targetSess.loadedAuras(), targetGUID)
	response := protocol.BuildPartyMemberStatsFull(protocol.PartyMemberStatsFull{GUID: targetGUID, UpdateFlags: mask, Status: status, Health: tp.Health, MaximumHealth: tp.MaxHealth, PowerType: powerType, CurrentPower: curPower, MaximumPower: maxPower, Level: uint16(tp.Level), Zone: uint16(tp.Zone), X: uint16(tp.X), Y: uint16(tp.Y), AuraMask: auraMask, Auras: auras, PetGUID: pet.guid, PetName: pet.name, PetModelID: pet.model, PetHealth: pet.health, PetMaximumHealth: pet.maxHealth, PetPowerType: pet.powerType, PetCurrentPower: pet.currentPower, PetMaximumPower: pet.maxPower, PetAuraMask: pet.auraMask, PetAuras: pet.auras, VehicleSeatID: vehicleSeat})
	return s.write(uint16(protocol.OpcodeSMSG_PARTY_MEMBER_STATS_FULL), response, true) == nil
}
