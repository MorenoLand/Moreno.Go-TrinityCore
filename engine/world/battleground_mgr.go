package world

import (
	"context"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/dbc"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// BattlegroundMgr pure arms, ported from
// src/server/game/Battlegrounds/BattlegroundMgr.cpp. These are the scheduler
// packing and client-instance-id arms that do not need live BG instances.
//
// NOT ported (unported dependencies): BattlegroundMgr::Update's queue-drain
// arm (BattlegroundMgr.cpp:128-144 — decodes the packed ids back into
// BattlegroundQueue::BattlegroundQueueUpdate calls, which need live BG
// instances per the 05:10 run entry); AddToBGFreeSlotQueue /
// RemoveFromBGFreeSlotQueue (BattlegroundMgr.cpp:999-1013 — push_front and
// erase-by-instance-id over BGFreeSlotQueueContainer, which holds live
// Battleground* and has no Go store); GetBattlegroundThroughClientInstance
// (BattlegroundMgr.cpp:259-266 — bgDataStore lookup by client instance id,
// same missing store); the SendPacketToTeam delivery sites of the
// player joined/left builders below (Battleground.cpp:911, 1000 — the
// instance roster has no Go twin; the builders are ported, the fan-out is
// not).

// bgQueueScheduleID is the Go form of the packing arm of
// BattlegroundMgr::ScheduleQueueUpdate (BattlegroundMgr.cpp:844-852):
// scheduleId = (mmr << 32) | (arenaType << 24) | (queueType << 16) |
// (bgType << 8) | bracket.
func bgQueueScheduleID(arenaMatchmakerRating uint32, arenaType, bgQueueTypeId, bgTypeId, bracketID uint8) uint64 {
	return (uint64(arenaMatchmakerRating) << 32) | (uint64(arenaType) << 24) |
		(uint64(bgQueueTypeId) << 16) | (uint64(bgTypeId) << 8) | uint64(bracketID)
}

// enqueueBGQueueUpdateScheduler is the Go form of the dedup-push arm of
// BattlegroundMgr::ScheduleQueueUpdate (BattlegroundMgr.cpp:849-850):
// appends id only if it is not already scheduled.
func enqueueBGQueueUpdateScheduler(scheduler []uint64, id uint64) []uint64 {
	for _, existing := range scheduler {
		if existing == id {
			return scheduler
		}
	}
	return append(scheduler, id)
}

// claimClientVisibleInstanceID is the Go form of
// BattlegroundMgr::CreateClientVisibleInstanceId
// (BattlegroundMgr.cpp:325-348): arenas have no client instance id (0); the
// ordered used-set is gap-scanned for the lowest free positive id and the
// chosen id is inserted. C++ quirk, ported exactly: when a gap is found the
// break leaves lastId one below the gap and the final ++lastId lands on the
// first in-use id above the gap, so a set like {1,3} yields 3 rather than 2
// (the insert then no-ops); the gap is only honoured when the used ids form
// a clean 1..N prefix, e.g. {1,2} -> 3.
func claimClientVisibleInstanceID(used []uint32, isArena bool) (uint32, []uint32) {
	if isArena {
		return 0, used
	}
	var lastID uint32
	for _, id := range used {
		lastID++
		if lastID != id {
			break
		}
		lastID = id
	}
	lastID++
	out := append([]uint32(nil), used...)
	i := sort.Search(len(out), func(i int) bool { return out[i] >= lastID })
	if i >= len(out) || out[i] != lastID {
		out = append(out, 0)
		copy(out[i+1:], out[i:])
		out[i] = lastID
	}
	return lastID, out
}

// bgClientIDKey is the Go form of the (bgTypeId, bracket) key of
// BattlegroundMgr::m_ClientBattlegroundIds (BattlegroundMgr.cpp:325):
// client-visible ids are unique per battleground type and bracket.
type bgClientIDKey struct {
	bgTypeID  uint32
	bracketID uint8
}

// claimBGClientInstanceID is the Go form of
// BattlegroundMgr::CreateClientVisibleInstanceId
// (BattlegroundMgr.cpp:325-348) for the simulated queue pop: the
// claimed id is stored per (queued type, bracket) via
// claimClientVisibleInstanceID, and the sim-internal-id share map
// returns the same id to every member of one group pop. Arenas never
// claim (CreateClientVisibleInstanceId returns 0 for arena types);
// the caller passes the queued type, not a random-BG resolution,
// matching CreateNewBattleground's originalBgTypeId argument.
func (s *Server) claimBGClientInstanceID(bgTypeID uint32, bracketID uint8, instanceID uint32) uint32 {
	if s == nil || instanceID == 0 {
		return 0
	}
	s.bgClientIDsMu.Lock()
	defer s.bgClientIDsMu.Unlock()
	if id, ok := s.bgClientIDByInstance[instanceID]; ok {
		return id
	}
	key := bgClientIDKey{bgTypeID: bgTypeID, bracketID: bracketID}
	used := s.bgClientIDs[key]
	id, used := claimClientVisibleInstanceID(used, false)
	if s.bgClientIDs == nil {
		s.bgClientIDs = make(map[bgClientIDKey][]uint32)
	}
	s.bgClientIDs[key] = used
	if s.bgClientIDByInstance == nil {
		s.bgClientIDByInstance = make(map[uint32]uint32)
	}
	s.bgClientIDByInstance[instanceID] = id
	return id
}

// mintBGInstanceID mints a sim-internal battleground/arena instance id:
// the wall-clock second when no id has been minted in that second yet,
// otherwise one past the last mint, so two pops in the same second never
// share an id (C++ GenerateInstanceId is unique per live battleground,
// while a bare unix second merged same-second pops onto one claim, one
// arena state, and one score key). Group pops still share: they mint once
// and pass the same id to every member. A nil server keeps the old
// wall-clock fallback.
// peekBGClientInstanceID reads the pop-claimed display id for a sim-internal
// instance id without claiming one: a restore must never mint a fresh id
// the rest of the match does not share.
func (s *Server) peekBGClientInstanceID(instanceID uint32) uint32 {
	if s == nil || instanceID == 0 {
		return 0
	}
	s.bgClientIDsMu.Lock()
	defer s.bgClientIDsMu.Unlock()
	return s.bgClientIDByInstance[instanceID]
}

func (s *Server) mintBGInstanceID() uint32 {
	if s == nil {
		return uint32(time.Now().Unix())
	}
	s.bgClientIDsMu.Lock()
	defer s.bgClientIDsMu.Unlock()
	now := uint32(time.Now().Unix())
	if s.bgInstanceIDSeq < now {
		s.bgInstanceIDSeq = now
	} else {
		s.bgInstanceIDSeq++
	}
	return s.bgInstanceIDSeq
}

// pvpDifficultyBracketRow is the Go form of GetBattlegroundBracketByLevel
// (DBCStores.cpp:832-854) over a PvPDifficulty.dbc file: fields are
// MapID 1, RangeIndex 2, MinLevel 3, MaxLevel 4, Difficulty 5
// (DBCStructure.h:1177-1187). Difficulty rides along because
// MapInstanced::CreateBattleground (MapInstanced.cpp:255-262) freezes
// the bracket row's Difficulty as the BattlegroundMap spawn mode.
// The first row for the map whose range contains the level wins; a level
// above every row for the map falls back to that map's highest-MaxLevel
// row; no row with MinLevel <= level means no bracket. A nil file reads
// as no bracket. The row's own Min/MaxLevel ride along because C++
// SetBracket (Battleground.cpp:1789-1793) stores them as the instance's
// m_LevelMin/m_LevelMax, so the banked range backs GetMinLevel/
// GetMaxLevel on later hook fires.
func pvpDifficultyBracketRow(file *dbc.File, mapID, level uint32) (rangeIndex, minLevel, maxLevel, difficulty uint32, ok bool) {
	if file == nil {
		return 0, 0, 0, 0, false
	}
	var maxEntry, maxMin, maxMax, maxDifficulty uint32
	foundMax := false
	for i := 0; i < file.Records(); i++ {
		rec, err := file.Record(i)
		if err != nil {
			continue
		}
		rowMap, err := rec.Uint32(1)
		if err != nil || rowMap != mapID {
			continue
		}
		rowMin, err := rec.Uint32(3)
		if err != nil || rowMin > level {
			continue
		}
		rowMax, err := rec.Uint32(4)
		if err != nil {
			continue
		}
		if rowMax >= level {
			rangeIndex, err := rec.Uint32(2)
			if err != nil {
				continue
			}
			rowDifficulty, _ := rec.Uint32(5)
			return rangeIndex, rowMin, rowMax, rowDifficulty, true
		}
		if !foundMax || rowMax > maxMax {
			rangeIndex, err := rec.Uint32(2)
			if err != nil {
				continue
			}
			rowDifficulty, _ := rec.Uint32(5)
			maxEntry, maxMin, maxMax, maxDifficulty, foundMax = rangeIndex, rowMin, rowMax, rowDifficulty, true
		}
	}
	return maxEntry, maxMin, maxMax, maxDifficulty, foundMax
}

// pvpDifficultyBracketID is the RangeIndex-only projection of
// pvpDifficultyBracketRow.
func pvpDifficultyBracketID(file *dbc.File, mapID, level uint32) (uint32, bool) {
	rangeIndex, _, _, _, ok := pvpDifficultyBracketRow(file, mapID, level)
	return rangeIndex, ok
}

// bgInviteBracket resolves the bracket the queue-pop simulation banks
// for a battleground instance: the PvPDifficulty row for the instance
// map and the popping player's level when the DBC is readable, else
// Go's bgBracketIndex for that level (the same value the client-id
// claim already uses) with no range, else the C++ ctor default 0 with
// no range. A fallback bracket carries no range on purpose: the
// bgBracketIndex grouping is shifted against the DBC rows, so resolving
// a range for it could hand the snapshot another bracket's levels.
func (s *Server) bgInviteBracket(mapID, level uint32) (bracketID, minLevel, maxLevel, spawnMode uint32, hasRange bool) {
	if s != nil && s.Data != nil {
		if file, err := s.Data.File("PvPDifficulty"); err == nil {
			if id, min, max, difficulty, ok := pvpDifficultyBracketRow(file, mapID, level); ok {
				return id, min, max, difficulty, true
			}
		}
	}
	// No DBC row: CreateBattleground's null bracketEntry arm reads
	// REGULAR_DIFFICULTY (0) as the spawn mode.
	if idx := bgBracketIndex(level); idx >= 0 {
		return uint32(idx), 0, 0, 0, false
	}
	return 0, 0, 0, 0, false
}

// bgInviteBracketID is the RangeIndex-only projection of bgInviteBracket.
func (s *Server) bgInviteBracketID(mapID, level uint32) uint32 {
	bracketID, _, _, _, _ := s.bgInviteBracket(mapID, level)
	return bracketID
}

// bgBracketRange is a PvPDifficulty row's level range, the values C++
// SetBracket stores as the instance's m_LevelMin/m_LevelMax.
type bgBracketRange struct {
	min uint32
	max uint32
}

// bankBGBracket records a popped instance's bracket: by instance id when
// one is known (arena states are per-instance), and by map when one is
// known (non-arena states are per-map singletons). A zero key banks
// nothing on that axis. When hasRange, the row's level range banks on
// the same axes, so a later hook fire reads the instance's levels
// instead of the template's overall range; without a range the range
// maps keep no entry and the snapshot falls back to the template.
// Nil-safe.
func (s *Server) bankBGBracket(mapID, instanceID, bracketID, minLevel, maxLevel, spawnMode uint32, hasRange bool) {
	if s == nil {
		return
	}
	s.bgBracketMu.Lock()
	defer s.bgBracketMu.Unlock()
	if mapID != 0 {
		if s.bgBracketByMap == nil {
			s.bgBracketByMap = make(map[uint32]uint32)
		}
		s.bgBracketByMap[mapID] = bracketID
		if s.bgSpawnModeByMap == nil {
			s.bgSpawnModeByMap = make(map[uint32]uint32)
		}
		s.bgSpawnModeByMap[mapID] = spawnMode
		if hasRange {
			if s.bgBracketRangeByMap == nil {
				s.bgBracketRangeByMap = make(map[uint32]bgBracketRange)
			}
			s.bgBracketRangeByMap[mapID] = bgBracketRange{min: minLevel, max: maxLevel}
		}
	}
	if instanceID != 0 {
		if s.bgBracketByInstance == nil {
			s.bgBracketByInstance = make(map[uint32]uint32)
		}
		s.bgBracketByInstance[instanceID] = bracketID
		if s.bgSpawnModeByInstance == nil {
			s.bgSpawnModeByInstance = make(map[uint32]uint32)
		}
		s.bgSpawnModeByInstance[instanceID] = spawnMode
		if hasRange {
			if s.bgBracketRangeByInstance == nil {
				s.bgBracketRangeByInstance = make(map[uint32]bgBracketRange)
			}
			s.bgBracketRangeByInstance[instanceID] = bgBracketRange{min: minLevel, max: maxLevel}
		}
	}
}

// bgSpawnModeFor reads a banked BattlegroundMap spawn mode with the
// same instance-first-then-map precedence as bgBracketFor; absent
// reads REGULAR_DIFFICULTY, CreateBattleground's null-bracket arm
// (MapInstanced.cpp:258-262). Nil-safe.
func (s *Server) bgSpawnModeFor(mapID, instanceID uint32) uint32 {
	if s == nil {
		return 0
	}
	s.bgBracketMu.Lock()
	defer s.bgBracketMu.Unlock()
	if instanceID != 0 {
		if spawnMode, ok := s.bgSpawnModeByInstance[instanceID]; ok {
			return spawnMode
		}
	}
	return s.bgSpawnModeByMap[mapID]
}

// bgBracketRangeFor reads a banked level range for a hook fire with the
// same instance-first-then-map precedence as bgBracketFor: a range
// entry exists only when the pop banked one, so a range-less pop falls
// through to the map entry or reports absent, and the snapshot keeps
// the template levels. Nil-safe.
func (s *Server) bgBracketRangeFor(mapID, instanceID uint32) (minLevel, maxLevel uint32, ok bool) {
	if s == nil {
		return 0, 0, false
	}
	s.bgBracketMu.Lock()
	defer s.bgBracketMu.Unlock()
	if instanceID != 0 {
		if r, ok := s.bgBracketRangeByInstance[instanceID]; ok {
			return r.min, r.max, true
		}
	}
	if r, ok := s.bgBracketRangeByMap[mapID]; ok {
		return r.min, r.max, true
	}
	return 0, 0, false
}

// bgBracketFor reads a banked bracket for a hook fire: the instance entry
// first (arena fires carry a real instance id), then the map entry
// (non-arena fires carry instance 0), else the C++ ctor default 0.
// Nil-safe.
func (s *Server) bgBracketFor(mapID, instanceID uint32) uint32 {
	if s == nil {
		return 0
	}
	s.bgBracketMu.Lock()
	defer s.bgBracketMu.Unlock()
	if instanceID != 0 {
		if bracketID, ok := s.bgBracketByInstance[instanceID]; ok {
			return bracketID
		}
	}
	if bracketID, ok := s.bgBracketByMap[mapID]; ok {
		return bracketID
	}
	return 0
}

// bgClientInstanceIDs is the Go form of the list-packet read arm of
// BattlegroundMgr::BuildBattlegroundListPacket (BattlegroundMgr.cpp:680-698):
// the claimed client ids for (bgTypeId, bracketId), copied under the claim
// lock in the set's sorted order. The caller keeps the arena count at 0:
// arenas claim no ids (CreateClientVisibleInstanceId returns 0 for them).
func (s *Server) bgClientInstanceIDs(bgTypeID uint32, bracketID uint8) []uint32 {
	if s == nil {
		return nil
	}
	s.bgClientIDsMu.Lock()
	defer s.bgClientIDsMu.Unlock()
	used := s.bgClientIDs[bgClientIDKey{bgTypeID: bgTypeID, bracketID: bracketID}]
	if len(used) == 0 {
		return nil
	}
	return append([]uint32(nil), used...)
}

// buildPlayerLeftBattlegroundPacket is the Go form of
// BattlegroundMgr::BuildPlayerLeftBattlegroundPacket
// (BattlegroundMgr.cpp:247-251): SMSG_BATTLEGROUND_PLAYER_LEFT carrying the
// leaver's guid.
func buildPlayerLeftBattlegroundPacket(guid uint64) []byte {
	buf := protocol.NewBuffer(8)
	buf.WriteU64(guid)
	return buf.Bytes()
}

// buildPlayerJoinedBattlegroundPacket is the Go form of
// BattlegroundMgr::BuildPlayerJoinedBattlegroundPacket
// (BattlegroundMgr.cpp:253-257): SMSG_BATTLEGROUND_PLAYER_JOINED carrying
// the joiner's guid.
func buildPlayerJoinedBattlegroundPacket(guid uint64) []byte {
	buf := protocol.NewBuffer(8)
	buf.WriteU64(guid)
	return buf.Bytes()
}

// BattlegroundMgr instance-lifecycle arms, ported from
// src/server/game/Battlegrounds/BattlegroundMgr.cpp. CreateNewBattleground
// (BattlegroundMgr.cpp:351-440) resolves the queued type through
// GetRandomBG, copies the BG template via the per-type switch, then runs the
// setup sequence: SetBracket, SetInstanceID (sMapMgr->GenerateInstanceId),
// SetClientInstanceID (CreateClientVisibleInstanceId, ported above),
// Reset -> SetStatus(STATUS_WAIT_JOIN), SetArenaType, SetTypeID(original),
// SetRandomTypeID(resolved), SetRated, SetRandom, and the arena max-players
// arm below. AddBattleground (BattlegroundMgr.cpp:1015-1019) and
// RemoveBattleground (BattlegroundMgr.cpp:1021-1024) are container ops over
// bgDataStore[typeId].m_Battlegrounds[instanceId]; all three need live BG
// instances plus the template store, and none has a Go twin.
//
// NOT ported: the GetBattlegroundTemplate registry lookup and template-copy
// switch (BattlegroundMgr.cpp:355-408); the CreateNewBattleground call site
// of GetRandomBG (BattlegroundMgr.cpp:353 — the GetRandomBG pick itself is
// ported below as getRandomBG); the Set*/Reset wiring chain
// (BattlegroundMgr.cpp:417-422); the
// start-location and script-id arms of LoadBattlegroundTemplates
// (BattlegroundMgr.cpp:518-571 — AllianceStartLoc/HordeStartLoc resolved
// through WorldSafeLocs.dbc, ScriptName through the script registry) and
// the CreateBattleground template-init wiring (BattlegroundMgr.cpp:444-503
// — map id, locale name, start positions, level range, script id). The
// row-read, gating, and validation arms of LoadBattlegroundTemplates are
// ported below as loadBattlegroundTemplates; the per-map registry
// (_battlegroundMapTemplates) has no Go twin, battlegroundTypeForMap covers
// the map->type direction instead.

// arenaMaxPlayersPerTeam is the Go form of the arena max-players arm of
// BattlegroundMgr::CreateNewBattleground (BattlegroundMgr.cpp:424-438):
// 2v2/3v3/5v5 set maxPlayersPerTeam to 2/3/5, and SetMaxPlayers is called
// with perTeam * 2.
func arenaMaxPlayersPerTeam(arenaType uint8) uint32 {
	switch arenaType {
	case ArenaType2v2:
		return 2
	case ArenaType3v3:
		return 3
	case ArenaType5v5:
		return 5
	}
	return 0
}

// bgInstanceIsRandom is the Go form of the random-flag arm of
// BattlegroundMgr::CreateNewBattleground (BattlegroundMgr.cpp:415): a new
// instance is random when the resolved type differs from the queued
// (original) type and the BG is not an arena. A zero resolved type means
// the queue was never resolved (non-random queues leave it 0), which is
// not random — the bare resolved != original test would misread it.
func bgInstanceIsRandom(resolvedBgTypeID, originalBgTypeID uint32, isArena bool) bool {
	return resolvedBgTypeID != 0 && resolvedBgTypeID != originalBgTypeID && !isArena
}

// weightedRandomIndex is the Go form of the selection kernel behind
// Trinity::Containers::SelectRandomWeightedContainerElement
// (src/common/Utilities/Containers.h:136-141) and urandweighted
// (src/common/Utilities/Random.cpp:87-91 — std::discrete_distribution over
// the weight array): index i is picked with probability w_i / sum. The
// caller supplies the uniform [0,1) roll, matching the seeded
// RandomEngine draw in C++. getRandomBG uses it over the BattlemasterEntry
// MapID list with each candidate's Weight.

func weightedRandomIndex(weights []float64, roll float64) int {
	sum := 0.0
	for _, w := range weights {
		sum += w
	}
	pick := roll * sum
	for i, w := range weights {
		pick -= w
		if pick < 0 {
			return i
		}
	}
	return len(weights) - 1
}

// getRandomBG is the Go form of BattlegroundMgr::GetRandomBG
// (BattlegroundMgr.cpp:968-992): the queued type's template must exist in
// the loaded store (GetBattlegroundTemplateByTypeId), then each MapID of
// its BattlemasterList.dbc entry (fields 1-8, DBCStructure.h:295-303, -1
// terminates the list) resolves through battlegroundTypeForMap +
// bgTemplateForType, the GetBattlegroundTemplateByMapId direction — only
// maps with a loaded template row contribute, with that row's Weight —
// and weightedRandomIndex picks over the candidates. No template, no DBC
// entry, or no candidate returns BATTLEGROUND_TYPE_NONE. The caller
// supplies the uniform [0,1) roll, the weightedRandomIndex convention.
// The random queue picks only among battlegrounds that have a zone.
func (s *Server) getRandomBG(ctx context.Context, bgTypeID uint32, roll float64) uint32 {
	if s == nil || s.bgTemplateForType(ctx, bgTypeID) == nil {
		return battlegroundTypeNone
	}
	if s.Data == nil {
		return battlegroundTypeNone
	}
	file, err := s.Data.File("BattlemasterList")
	if err != nil {
		return battlegroundTypeNone
	}
	rec, found := file.Find(bgTypeID)
	if !found {
		return battlegroundTypeNone
	}
	var ids []uint32
	var weights []float64
	for field := 1; field <= 8; field++ {
		mapID, err := rec.Int32(field)
		if err != nil || mapID == -1 {
			break
		}
		candidateType, _, _, ok := battlegroundTypeForMap(uint32(mapID))
		if !ok {
			continue
		}
		tmpl := s.bgTemplateForType(ctx, candidateType)
		if tmpl == nil || !bgHasZone(candidateType) {
			continue
		}
		ids = append(ids, candidateType)
		weights = append(weights, float64(tmpl.weight))
	}
	if len(ids) == 0 {
		return battlegroundTypeNone
	}
	return ids[weightedRandomIndex(weights, roll)]
}

// bgTemplate is the Go form of BattlegroundTemplate (BattlegroundMgr.h):
// the battleground_template row with the map and name of its
// BattlemasterList.dbc entry. battlegroundTypeForMap serves the
// map->type direction.
type bgTemplate struct {
	id, mapID         uint32
	name              string
	start             [2][4]float32
	maxStartDistSq    float32
	minPlayersPerTeam uint32
	maxPlayersPerTeam uint32
	minLevel          uint8
	maxLevel          uint8
	weight            uint8
}

// loadBattlegroundTemplates mirrors BattlegroundMgr::LoadBattlegroundTemplates
// (BattlegroundMgr.cpp:518-571): one load, keyed by bg type id, clearing
// and refilling the store as C++ does. Rows are skipped exactly as in C++:
// DisableMgr-disabled types, types with no BattlemasterList.dbc entry,
// MaxPlayersPerTeam == 0 or MinPlayersPerTeam > MaxPlayersPerTeam, and
// MinLevel == 0 or MaxLevel == 0 or MinLevel > MaxLevel. A nil world DB
// leaves the store unloaded so a later caller retries; a query failure
// loads an empty store, the C++ empty-table shape.
func (s *Server) loadBattlegroundTemplates(ctx context.Context) {
	if s == nil {
		return
	}
	s.bgTemplatesMu.Lock()
	defer s.bgTemplatesMu.Unlock()
	if s.bgTemplatesLoaded {
		return
	}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	s.bgTemplatesLoaded = true
	templates := make(map[uint32]*bgTemplate)
	s.bgTemplates = templates
	rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT ID, MinPlayersPerTeam, MaxPlayersPerTeam, MinLvl, MaxLvl, Weight, AllianceStartLoc, AllianceStartO, HordeStartLoc, HordeStartO, StartMaxDist FROM battleground_template`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id, minPlayers, maxPlayers, minLvl, maxLvl, weight uint32
		var starts [2]uint32
		var startO [2]float32
		var maxDist float32
		if err := rows.Scan(&id, &minPlayers, &maxPlayers, &minLvl, &maxLvl, &weight, &starts[0], &startO[0], &starts[1], &startO[1], &maxDist); err != nil {
			continue
		}
		var one int
		if err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT 1 FROM disables WHERE sourceType = ? AND entry = ?`, disableTypeBattleground, id).Scan(&one); err == nil {
			continue
		}
		if !s.battlegroundTemplateHasBattlemasterEntry(id) {
			continue
		}
		if maxPlayers == 0 || minPlayers > maxPlayers {
			if s.Logger != nil {
				s.Logger.Error("skipping battleground_template row with bad player counts", "id", id, "minPlayersPerTeam", minPlayers, "maxPlayersPerTeam", maxPlayers)
			}
			continue
		}
		if minLvl == 0 || maxLvl == 0 || minLvl > maxLvl {
			if s.Logger != nil {
				s.Logger.Error("skipping battleground_template row with bad level range", "id", id, "minLevel", minLvl, "maxLevel", maxLvl)
			}
			continue
		}
		template := &bgTemplate{id: id, minPlayersPerTeam: minPlayers, maxPlayersPerTeam: maxPlayers, minLevel: uint8(minLvl), maxLevel: uint8(maxLvl), weight: uint8(weight), maxStartDistSq: maxDist * maxDist}
		if id != battlegroundAA && id != battlegroundRB {
			valid := true
			for team, start := range starts {
				loc, found, err := s.Data.WorldSafeLoc(start)
				if valid = err == nil && found; !valid {
					if s.Logger != nil {
						s.Logger.Error("skipping battleground_template row with a missing start location", "id", id, "worldSafeLoc", start)
					}
					break
				}
				template.start[team] = [4]float32{loc.X, loc.Y, loc.Z, startO[team]}
			}
			if !valid {
				continue
			}
		}
		if file, err := s.Data.File("BattlemasterList"); err == nil {
			if rec, found := file.Find(id); found {
				template.mapID, _ = rec.Uint32(1)
				template.name, _ = rec.String(11)
			}
		}
		templates[id] = template
	}
}

// bgTemplateForType returns the loaded battleground_template row for a BG
// type id, or nil when the store holds no row for it (unseeded table,
// loader-skipped row, or no world DB). It lazy-loads the store, so
// callers (including bgPrematureMinPlayers) never query the table per call:
// in C++ every reader goes through the loaded _battlegroundTemplates map
// (BattlegroundMgr::GetBattlegroundTemplate), never a fresh DB read.
func (s *Server) bgTemplateForType(ctx context.Context, bgTypeID uint32) *bgTemplate {
	if s == nil {
		return nil
	}
	s.loadBattlegroundTemplates(ctx)
	s.bgTemplatesMu.Lock()
	defer s.bgTemplatesMu.Unlock()
	return s.bgTemplates[bgTypeID]
}

// invalidateBattlegroundTemplates drops the loaded store so the next
// bgTemplateForType lookup reloads it: the Go twin of C++'s
// `reload battleground_template` (cs_reload.cpp: HandleReloadBattlegroundTemplateCommand
// re-runs LoadBattlegroundTemplates). Without it the load-once store would
// keep serving pre-reload rows after a reload command.
func (s *Server) invalidateBattlegroundTemplates() {
	if s == nil {
		return
	}
	s.bgTemplatesMu.Lock()
	defer s.bgTemplatesMu.Unlock()
	s.bgTemplatesLoaded = false
	s.bgTemplates = nil
}

// battlegroundTemplateHasBattlemasterEntry mirrors the BattlemasterList.dbc
// gate of LoadBattlegroundTemplates (BattlegroundMgr.cpp:535-541): a row
// whose type has no BattlemasterList entry is not created. It shares the
// battlemasterBGType lookup shape (BattlemasterList file + Find), without
// the battlemaster_entry table hop, since the template row already carries
// the type id.
func (s *Server) battlegroundTemplateHasBattlemasterEntry(bgTypeID uint32) bool {
	if s == nil || s.Data == nil {
		return false
	}
	file, err := s.Data.File("BattlemasterList")
	if err != nil {
		return false
	}
	_, found := file.Find(bgTypeID)
	return found
}
