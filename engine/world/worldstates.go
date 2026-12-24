package world

import (
	"context"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// loadWorldStates ports World::LoadWorldStates (World.cpp:3498-3519): the
// server-wide worldstate map is hydrated from the `worldstates` character
// table at startup; a missing or empty table degrades to an empty map,
// matching the C++ "Loaded 0 world states" arm.
func (s *Server) loadWorldStates(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT entry, value FROM worldstates")
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("failed to load world states", "error", err)
		}
		return
	}
	defer rows.Close()
	loaded := make(map[uint32]uint64)
	for rows.Next() {
		var entry uint32
		var value uint32
		if err := rows.Scan(&entry, &value); err != nil {
			continue
		}
		loaded[entry] = uint64(value)
	}
	s.worldstatesMu.Lock()
	s.worldstates = loaded
	s.worldstatesMu.Unlock()
}

// getWorldState ports World::getWorldState (World.cpp:3563-3568): an
// unknown index reads as 0.
func (s *Server) getWorldState(index uint32) uint64 {
	if s == nil {
		return 0
	}
	s.worldstatesMu.RLock()
	defer s.worldstatesMu.RUnlock()
	return s.worldstates[index]
}

// setWorldState ports World::setWorldState (World.cpp:3533-3560): the write
// is skipped when the value is unchanged, otherwise the `worldstates` row is
// updated or inserted and the in-memory map follows; the DB write is done
// under the lock so concurrent writers cannot double-insert a new index.
// Like the C++ setUInt32 calls, the persisted value is truncated to 32 bits.
func (s *Server) setWorldState(ctx context.Context, index uint32, value uint64) {
	if s == nil {
		return
	}
	s.worldstatesMu.Lock()
	defer s.worldstatesMu.Unlock()
	if current, ok := s.worldstates[index]; ok && current == value {
		return
	}
	_, exists := s.worldstates[index]
	if s.worldstates == nil {
		s.worldstates = make(map[uint32]uint64)
	}
	s.worldstates[index] = value
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	if exists {
		_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_UPD_WORLDSTATE", uint32(value), index)
	} else {
		_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_INS_WORLDSTATE", index, uint32(value))
	}
}

// sendWorldState is Player::SendUpdateWorldState.
func (s *session) sendWorldState(variableID, value uint32) {
	if s == nil {
		return
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU32(variableID)
	buf.WriteU32(value)
	_ = s.write(uint16(protocol.OpcodeSMSG_UPDATE_WORLD_STATE), buf.Bytes(), true)
}

// sendBGWeekendWorldStates mirrors Player::SendBGWeekendWorldStates
// (Player.cpp:9555-9568): every BattlemasterList.dbc row carrying a
// HolidayWorldState (field 29, DBCStructure.h:304) gets an
// SMSG_UPDATE_WORLD_STATE of 1 while its battleground's Call to Arms
// weekend holiday is active, 0 otherwise. The weekend test is the
// existing isBGWeekend (BattlegroundMgr::IsBGWeekend,
// BattlegroundMgr.cpp:963-965); rows are walked by record index and the
// battleground type read from field 0, which covers every loaded row
// exactly like the C++ 1..GetNumRows() LookupEntry walk (DBCStore.h:93:
// GetNumRows is the max-ID+1 index-table size).
func (s *session) sendBGWeekendWorldStates(ctx context.Context) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	file, err := s.server.Data.File("BattlemasterList")
	if err != nil {
		return
	}
	for idx := 0; idx < file.Records(); idx++ {
		rec, err := file.Record(idx)
		if err != nil {
			continue
		}
		worldState, err := rec.Uint32(29)
		if err != nil || worldState == 0 {
			continue
		}
		bgTypeID, err := rec.Uint32(0)
		if err != nil {
			continue
		}
		var value uint32
		if s.server.isBGWeekend(ctx, bgTypeID) {
			value = 1
		}
		s.sendWorldState(worldState, value)
	}
}

// sendBattlefieldWorldStates mirrors Player::SendBattlefieldWorldStates
// (Player.cpp:9570-9582): on every init-world-states send, every player
// — not just players standing in Wintergrasp — gets the Wintergrasp
// active state (3801: 0 in wartime, 1 in peacetime) and the
// time-to-next-battle clock (4354: GameTime plus the peacetime timer in
// seconds, GameTime alone in wartime). The gate is Wintergrasp.Enable
// itself, not the flag .bf enable toggles; the WG live sender covers the
// same two states for players inside the zone, with identical values.
func (s *session) sendBattlefieldWorldStates() {
	if s == nil || s.server == nil || !s.server.Config.WintergraspEnable {
		return
	}
	wg := s.server.getOrCreateWGState()
	wg.mu.Lock()
	var active uint32 = 1
	var timer uint32
	if wg.IsActive {
		active = 0
	} else {
		timer = uint32(wg.Timer.Seconds())
	}
	wg.mu.Unlock()
	s.sendWorldState(WGWorldStateActive, active)
	s.sendWorldState(WGWorldStateClock2, uint32(time.Now().Unix())+timer)
}

func initialZoneWorldStates(zone uint32) [][2]int32 {
	switch zone {
	case 3277:
		return [][2]int32{{1581, 0}, {1582, 0}, {1545, 0}, {1546, 0}, {1547, 2}, {1601, 3}, {2338, 1}, {2339, 1}}
	case 139:
		return [][2]int32{{2426, 0}, {2327, 0}, {2328, 0}, {2427, 50}, {2428, 50}, {2355, 1}, {2374, 0}, {2375, 0}, {2376, 0}, {2377, 0}, {2378, 0}, {2379, 0}, {2354, 0}, {2356, 0}, {2357, 0}, {2358, 0}, {2359, 0}, {2360, 0}, {2361, 1}, {2352, 1}, {2362, 0}, {2363, 0}, {2364, 0}, {2365, 0}, {2372, 0}, {2373, 0}, {2353, 1}, {2366, 0}, {2368, 0}, {2369, 0}, {2370, 0}, {2371, 0}}
	case 1377:
		return [][2]int32{{2313, 0}, {2314, 0}, {2317, 0}, {2322, 0}, {2323, 0}, {2324, 0}, {2325, 0}}
	case 3483:
		return [][2]int32{{2490, 1}, {2489, 1}, {2485, 0}, {2484, 1}, {2483, 0}, {2482, 0}, {2481, 1}, {2480, 0}, {2478, 0}, {2476, 0}, {2475, 100}, {2474, 50}, {2473, 0}, {2472, 0}, {2471, 0}, {2470, 1}}
	case 3518:
		return [][2]int32{{2503, 0}, {2502, 0}, {2493, 0}, {2491, 0}, {2495, 0}, {2494, 0}, {2497, 0}, {2762, 0}, {2662, 0}, {2663, 0}, {2664, 0}, {2760, 0}, {2670, 0}, {2668, 0}, {2669, 0}, {2761, 0}, {2667, 0}, {2665, 0}, {2666, 0}, {2763, 0}, {2659, 0}, {2660, 0}, {2661, 0}, {2671, 0}, {2676, 0}, {2677, 0}, {2672, 0}, {2673, 0}}
	case 3519:
		return [][2]int32{{2625, 0}, {2624, 20}, {2623, 0}, {2622, 0}, {2621, 5}, {2620, 0}, {2696, 0}, {2695, 0}, {2694, 0}, {2693, 0}, {2692, 0}, {2691, 0}, {2690, 0}, {2689, 0}, {2688, 0}, {2687, 0}, {2686, 0}, {2685, 0}, {2684, 0}, {2683, 0}, {2682, 0}, {2681, 0}, {2512, 5}, {2510, 0}, {2509, 0}, {2508, 0}, {2768, 0}, {2767, 1}}
	case 3521:
		return [][2]int32{{2529, 0}, {2528, 0}, {2527, 0}, {2653, 1}, {2652, 0}, {2651, 1}, {2650, 0}, {2649, 1}, {2648, 0}, {2647, 0}, {2646, 0}, {2645, 1}, {2644, 0}, {2535, 0}, {2534, 0}, {2533, 0}, {2560, 0}, {2559, 1}, {2558, 0}, {2557, 0}, {2556, 1}, {2555, 0}, {2658, 0}, {2657, 1}, {2656, 1}, {2655, 0}}
	case 3698:
		return [][2]int32{{2575, 0}, {2576, 0}, {2577, 0}}
	case 3702:
		return [][2]int32{{2544, 0}, {2545, 0}, {2547, 0}}
	case 3968:
		return [][2]int32{{3000, 0}, {3001, 0}, {3002, 0}}
	case 4378, 4406:
		return [][2]int32{{3601, 0}, {3600, 0}, {3610, 0}}
	case 4384:
		return [][2]int32{{3849, 0}, {3638, 0}, {3623, 0}, {3620, 0}, {3617, 0}, {3614, 0}, {3571, 0}, {3565, 0}, {3564, 0}, {3561, 0}, {3560, 0}, {3559, 0}, {3637, 0}, {3636, 0}, {3635, 0}, {3634, 0}, {3633, 0}, {3632, 0}, {3631, 0}, {3630, 0}, {3629, 0}, {3628, 0}, {3627, 0}, {3626, 0}}
	case 4710:
		return [][2]int32{{4221, 1}, {4222, 1}, {4226, 300}, {4227, 300}, {4322, 1}, {4321, 1}, {4320, 1}, {4323, 1}, {4324, 1}, {4325, 1}, {4317, 1}, {4301, 1}, {4296, 1}, {4306, 1}, {4311, 1}, {4294, 1}, {4243, 1}, {4345, 1}}
	case 4987:
		return [][2]int32{{5049, 50}, {5050, 50}, {5051, 0}}
	case 4812:
		return [][2]int32{{4903, 0}, {4904, 30}, {4940, 0}, {4941, 50}, {4942, 50}}
	case 4100:
		return [][2]int32{{3479, 0}, {3480, 0}, {3504, 0}, {3931, 25}, {3932, 0}}
	case 4228:
		return [][2]int32{{3524, 0}, {3486, 0}}
	case 4273:
		return [][2]int32{{4132, 0}, {4131, 0}}
	case 4415:
		return [][2]int32{{3816, 0}, {3815, 100}, {3810, 0}}
	case 4820:
		return [][2]int32{{4884, 0}, {4882, 0}}
	default:
		return nil
	}
}
