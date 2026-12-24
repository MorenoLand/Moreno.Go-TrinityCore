package world

import (
	"maps"
	"slices"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// bgScoreKey identifies one battleground instance's score table, mirroring
// Battleground::PlayerScores (Battleground.h). Arena matches keep their own
// ArenaPlayerScore table (battleground_arena.go), so this store covers
// non-arena battlegrounds only.
type bgScoreKey struct {
	MapID      uint32
	InstanceID uint32
}

// bgPlayerScore mirrors BattlegroundScore (BattlegroundScore.h): the six base
// fields every score row carries, plus the objectives fields of the six C++
// subclasses (BattlegroundWS/EY/AB/IC/AV/SA headers). The fields coexist
// union-style; only the instance's own subclass block is serialized, so a WS
// row never emits AV fields. AV MinesCaptured is never credited to a player
// (BattlegroundAV::HandleKillUnit only changes the mine owner) and stays zero.
type bgPlayerScore struct {
	KillingBlows   uint32
	Deaths         uint32
	HonorableKills uint32
	BonusHonor     uint32
	DamageDone     uint32
	HealingDone    uint32

	FlagCaptures         uint32 // WS + EY
	FlagReturns          uint32 // WS
	BasesAssaulted       uint32 // AB + IC
	BasesDefended        uint32 // AB + IC
	GraveyardsAssaulted  uint32 // AV
	GraveyardsDefended   uint32 // AV
	TowersAssaulted      uint32 // AV
	TowersDefended       uint32 // AV
	MinesCaptured        uint32 // AV
	DemolishersDestroyed uint32 // SA
	GatesDestroyed       uint32 // SA (SCORE_DESTROYED_WALL)
	ArenaTeam            uint8  // arena: the player's PvP team id
}

// addBGScore is Battleground::UpdatePlayerScore (Battleground.cpp:1223) for the
// damage, healing and bonus honor kinds; a player without a row is skipped.
func (s *Server) addBGScore(sess *session, add func(*bgPlayerScore)) {
	if bg := sess.liveBattleground(); bg != nil {
		s.updateBGScoreRow(bgScoreKey{MapID: bg.mapID, InstanceID: bg.instanceID}, sess.playerGUID, add)
	}
}

// deleteBGScoreRow ports the per-player score deletion of
// Battleground::RemovePlayerAtLeave (Battleground.cpp:833-837): the leaver's
// row leaves the instance's PlayerScores, so a later MSG_PVP_LOG_DATA build
// omits them. Callers hold no objectsMu.
func (s *Server) deleteBGScoreRow(mapID, instanceID uint32, playerGUID uint64) {
	if s == nil {
		return
	}
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	key := bgScoreKey{MapID: mapID, InstanceID: instanceID}
	table := s.bgScores[key]
	if table == nil {
		return
	}
	delete(table, playerGUID)
	if len(table) == 0 {
		delete(s.bgScores, key)
	}
}

// bgKillPlayerScores snapshots one instance's score table for the non-arena
// MSG_PVP_LOG_DATA builder (buildNonArenaPvPLogDataPacket). The copy keeps
// callers off the live rows.
func (s *Server) bgKillPlayerScores(mapID, instanceID uint32) map[uint64]bgPlayerScore {
	if s == nil {
		return nil
	}
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	table := s.bgScores[bgScoreKey{MapID: mapID, InstanceID: instanceID}]
	if len(table) == 0 {
		return nil
	}
	out := make(map[uint64]bgPlayerScore, len(table))
	for guid, score := range table {
		if score != nil {
			out[guid] = *score
		}
	}
	return out
}

func sortedScoreGUIDs(scores map[uint64]bgPlayerScore) []uint64 {
	return slices.Sorted(maps.Keys(scores))
}

// buildNonArenaPvPLogDataPacket ports Battleground::BuildPvPLogDataPacket
// (Battleground.cpp:1196-1221) for the non-arena arm: type byte 0, the
// ended/winner block, the row count, then one BattlegroundScore::AppendToPacket
// row per score (Battleground.cpp:44-55: guid, killing blows, honorable kills,
// deaths, bonus honor, damage done, healing done, then the subclass
// objectives block). Rows sort by GUID ascending: C++ PlayerScores is
// std::map<uint32, BattlegroundScore*> (Battleground.h:339), keyed by GUID
// counter, and Go GUIDs share the counter in their low bits.
func (s *Server) buildNonArenaPvPLogDataPacket(mapID, instanceID, bgTypeID uint32) []byte {
	table := s.bgKillPlayerScores(mapID, instanceID)
	guids := sortedScoreGUIDs(table)

	ended, winner := false, uint8(0)
	if bg := s.bgManager.battleground(instanceID); bg != nil {
		view := bg.view.Load()
		ended, winner = view.Status == BGStatusWaitLeave, view.Winner
	}
	buf := protocol.NewBuffer(3 + 4 + len(guids)*40)
	buf.WriteU8(0) // type: battleground
	if ended {
		buf.WriteU8(1) // bg ended
		buf.WriteU8(winner)
	} else {
		buf.WriteU8(0) // bg not ended
	}
	buf.WriteU32(uint32(len(guids)))
	for _, guid := range guids {
		score := table[guid]
		buf.WriteU64(guid)
		buf.WriteU32(score.KillingBlows)
		buf.WriteU32(score.HonorableKills)
		buf.WriteU32(score.Deaths)
		buf.WriteU32(score.BonusHonor)
		buf.WriteU32(score.DamageDone)
		buf.WriteU32(score.HealingDone)
		switch bgTypeID {
		case 1: // AV: BattlegroundAVScore::BuildObjectivesBlock, 5 objectives
			buf.WriteU32(5)
			buf.WriteU32(score.GraveyardsAssaulted)
			buf.WriteU32(score.GraveyardsDefended)
			buf.WriteU32(score.TowersAssaulted)
			buf.WriteU32(score.TowersDefended)
			buf.WriteU32(score.MinesCaptured)
		case 2: // WS: BattlegroundWGScore::BuildObjectivesBlock, 2 objectives
			buf.WriteU32(2)
			buf.WriteU32(score.FlagCaptures)
			buf.WriteU32(score.FlagReturns)
		case 3: // AB: BattlegroundABScore::BuildObjectivesBlock, 2 objectives
			buf.WriteU32(2)
			buf.WriteU32(score.BasesAssaulted)
			buf.WriteU32(score.BasesDefended)
		case 7: // EY: BattlegroundEYScore::BuildObjectivesBlock, 1 objective
			buf.WriteU32(1)
			buf.WriteU32(score.FlagCaptures)
		case 9: // SA: BattlegroundSAScore::BuildObjectivesBlock, 2 objectives
			buf.WriteU32(2)
			buf.WriteU32(score.DemolishersDestroyed)
			buf.WriteU32(score.GatesDestroyed)
		case 30: // IC: BattlegroundICScore::BuildObjectivesBlock, 2 objectives
			buf.WriteU32(2)
			buf.WriteU32(score.BasesAssaulted)
			buf.WriteU32(score.BasesDefended)
		}
	}
	return buf.Bytes()
}
