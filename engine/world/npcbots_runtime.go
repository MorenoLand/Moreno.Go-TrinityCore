package world

const npcBotMirrorImageBlademaster uint32 = 70552

type NpcBotRuntimeState struct {
	GUID      uint64
	OwnerGUID uint64
	Entry     uint32
	PetID     uint32
}

func ResolveNpcBotRuntimeCount(ownerGUID uint64, entries map[uint32]struct{}, runtime []NpcBotRuntimeState) uint8 {
	seen := make(map[uint64]struct{}, len(runtime))
	var count uint8
	for _, bot := range runtime {
		if bot.GUID == 0 || bot.OwnerGUID != ownerGUID || bot.PetID != 0 || bot.Entry == npcBotMirrorImageBlademaster {
			continue
		}
		if _, ok := entries[bot.Entry]; !ok {
			continue
		}
		if _, ok := seen[bot.GUID]; ok {
			continue
		}
		seen[bot.GUID] = struct{}{}
		if count < ^uint8(0) {
			count++
		}
	}
	return count
}

func (s *Server) runtimeNpcBotCountByOwner(ownerGUID uint64) uint8 {
	if s == nil || ownerGUID == 0 || s.Features == nil || s.Features.NPCBots == nil {
		return 0
	}
	return s.runtimeNpcBotCountForSession(s.findSessionByGUID(ownerGUID))
}

func (s *Server) runtimeNpcBotCountForSession(owner *session) uint8 {
	if s == nil || owner == nil || owner.player == nil || s.Features == nil || s.Features.NPCBots == nil {
		return 0
	}
	s.motionMu.Lock()
	runtime := make([]NpcBotRuntimeState, 0)
	for _, motion := range s.motionMapLocked(owner.player.Map, owner.player.InstanceID) {
		if motion != nil && motion.OwnerGUID == owner.playerGUID && motion.PetID == 0 {
			runtime = append(runtime, NpcBotRuntimeState{GUID: motion.GUID, OwnerGUID: motion.OwnerGUID, Entry: motion.Entry, PetID: motion.PetID})
		}
	}
	s.motionMu.Unlock()
	entries := make(map[uint32]struct{})
	for _, bot := range runtime {
		if _, ok := s.Features.NPCBots.Extras(bot.Entry); ok {
			entries[bot.Entry] = struct{}{}
		}
	}
	return ResolveNpcBotRuntimeCount(owner.playerGUID, entries, runtime)
}

// npcBotLimitBots mirrors BotMgr::LimitBots (botmgr.cpp:379-387): bots
// count as players only on limit-configured non-raid dungeons and raids.
func (s *Server) npcBotLimitBots(mapID uint32) bool {
	if s == nil || s.Data == nil {
		return false
	}
	entry, found, err := s.Data.Map(mapID)
	if err != nil || !found {
		return false
	}
	return s.Config.NPCBots.LimitDungeon && entry.IsDungeon() && !entry.IsRaid() ||
		s.Config.NPCBots.LimitRaid && entry.IsRaid()
}

// playersCountExceptGMs mirrors Map::GetPlayersCountExceptGMs
// (Map.cpp:3649-3671): non-GM (PLAYER_EXTRA_GM_ON) worldReady players on
// the (map, instance) pair, plus each such player's in-world non-temp
// bots when BotMgr::LimitBots(map) holds. The bot leg rides
// runtimeNpcBotCountForSession (owner-scoped motions on the same pair,
// mirror-image temp bot excluded).
func (s *Server) playersCountExceptGMs(mapID, instanceID uint32) uint32 {
	if s == nil {
		return 0
	}
	var owners []*session
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Map == mapID &&
			sess.player.InstanceID == instanceID && sess.player.ExtraFlags&playerExtraGMOn == 0 {
			owners = append(owners, sess)
		}
	}
	s.sessionsMu.RUnlock()
	count := uint32(len(owners))
	if s.npcBotLimitBots(mapID) {
		for _, owner := range owners {
			count += uint32(s.runtimeNpcBotCountForSession(owner))
		}
	}
	return count
}

func (s *Server) instanceOccupantCount(owner *session, countNpcBots bool) uint32 {
	if owner == nil {
		return 0
	}
	count := uint32(1)
	if countNpcBots {
		count += uint32(s.runtimeNpcBotCountForSession(owner))
	}
	return count
}

// updatePvPForBots mirrors BotMgr::UpdatePvPForBots (botmgr.cpp:1134-1142):
// every bot the player owns takes the owner's whole UNIT_FIELD_BYTES_2
// byte 1, as does each bot's pet (SetByteValue, not a bit flag). It runs
// from the Player::UpdatePvP twins via setPvPFlag; the Lua SetPvP path
// rides along (C++ UnitMethods::SetPvP would not sync bots there, but the
// next UpdatePvP re-syncs them anyway, so the only effect is an earlier
// copy of the same byte).
func (s *session) updatePvPForBots() {
	if s == nil || s.player == nil || s.server == nil || s.server.Features == nil || s.server.Features.NPCBots == nil {
		return
	}
	pvpFlags := s.player.PVPFlags
	botGUIDs := make([]uint64, 0, 4)
	s.server.motionMu.Lock()
	defer s.server.motionMu.Unlock()
	// BotMgr walks its _bots pointers with no map/instance gate, so
	// every motion map is scanned. The mirror-image blademaster is a
	// temp summon, never a _bots entry (the ResolveNpcBotRuntimeCount
	// exclusion), so it takes no copy either.
	for _, motions := range s.server.instanceCreatureMotion {
		for _, motion := range motions {
			if motion == nil || motion.OwnerGUID != s.playerGUID || motion.PetID != 0 || motion.Entry == npcBotMirrorImageBlademaster {
				continue
			}
			if _, ok := s.server.Features.NPCBots.Extras(motion.Entry); !ok {
				continue
			}
			motion.PVPFlags = pvpFlags
			motion.PVPFlagsKnown = true
			botGUIDs = append(botGUIDs, motion.GUID)
		}
	}
	if len(botGUIDs) == 0 {
		return
	}
	// GetBotsPet is the bot's pet only: a plain TempSummon the bot
	// summoned (wild/ally shape, no Minion mask) keeps its own byte,
	// so the pet leg requires a Minion shape. DELTA: a bot guardian
	// summon that is not its pet also matches the shape test and
	// syncs here where C++ leaves it stale.
	for _, motions := range s.server.instanceCreatureMotion {
		for _, motion := range motions {
			if motion == nil || !motionIsMinionShape(motion) {
				continue
			}
			for _, botGUID := range botGUIDs {
				if motion.OwnerGUID == botGUID {
					motion.PVPFlags = pvpFlags
					motion.PVPFlagsKnown = true
					break
				}
			}
		}
	}
}
