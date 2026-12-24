package world

import (
	"context"
	"fmt"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// inProgressNonArenaBG mirrors Battleground::GetStatus() == STATUS_IN_PROGRESS
// for the queue-driven BG model: the player's queue slot for this map is
// active and in progress. A player standing on the map without such a slot
// (GM teleport, post-match WaitLeave) is not in a running battleground, as
// in C++ where HandleAreaTrigger only runs on the player's Battleground
// (MiscHandler.cpp:697-700).
func (s *session) inProgressNonArenaBG(mapID uint32) bool {
	for i := range s.bgQueues {
		e := &s.bgQueues[i]
		if e.Active && !e.IsArena && e.Status == BGStatusInProgress && e.MapID == mapID {
			return true
		}
	}
	return false
}

// handleAreaTrigger processes CMSG_AREATRIGGER (0x0B4).
// Reference: WorldSession::HandleAreaTriggerOpcode (MiscHandler.cpp:645-780).
func (s *session) handleAreaTrigger(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	triggerID, err := r.ReadU32()
	if err != nil {
		// Truncated packet: WorldSession::Update catches ByteBufferException and
		// skips the packet (WorldSession.cpp:425-432) — drop, conn open.
		return true
	}

	// 1. In-flight check: players in flight ignore area triggers
	// Reference: MiscHandler.cpp:653-658
	if s.isInFlight() {
		s.debug("areatrigger ignored: player in flight", "account", s.accountName, "trigger", triggerID)
		return true
	}

	// 2. DBC Radius & Oriented Bounding Box Validation
	// Reference: MiscHandler.cpp:660-673 and Player::IsInAreaTriggerRadius (Player.cpp:2417).
	// Unknown trigger IDs are ignored before any arm runs (MiscHandler.cpp:660-665).
	if s.server == nil || s.server.Data == nil {
		return true
	}
	atEntry, found, err := s.server.Data.AreaTrigger(triggerID)
	if err != nil || !found {
		s.debug("areatrigger ignored: unknown trigger", "account", s.accountName, "trigger", triggerID)
		return true
	}
	if !atEntry.IsInAreaTriggerRadius(s.player.Map, s.player.X, s.player.Y, s.player.Z, s.player.CombatReach) {
		s.debug("areatrigger ignored: out of radius", "account", s.accountName, "trigger", triggerID)
		return true
	}

	// 2b. Debug area-trigger reporting
	// Reference: MiscHandler.cpp:675 — isDebugAreaTriggers (toggled by
	// .debug areatriggers, cs_debug.cpp:432) reports the reached trigger id
	// (LANG_DEBUG_AREATRIGGER_REACHED, 1204; unseeded in-tree, so plain
	// prose like the other unseeded LANG_* notices).
	if s.player.debugAreaTriggers {
		s.sendSysMessage(fmt.Sprintf("Area Trigger Reached: %d", triggerID))
	}

	// 2c. Script hook arm
	// Reference: ScriptMgr::OnAreaTrigger (ScriptMgr.cpp:1702-1713) +
	// MiscHandler.cpp:677-679: Eluna runs first, and a Lua true return
	// makes ScriptMgr return false — the native script is skipped and
	// the quest/tavern/BG arms below CONTINUE (CallAllFunctionsBool,
	// ServerHooks.cpp:115-125, ORs handler returns). Otherwise the
	// trigger's native AreaTriggerScript runs: SmartTrigger
	// (SmartAI.cpp:1118-1138) fires its SMART_EVENT_AREATRIGGER
	// rows and returns true, vetoing the arms below; an unbound
	// trigger or a dead player returns false and the arms run.
	luaTrue := false
	if s.server != nil && s.server.Features != nil && s.server.Features.Scripts != nil {
		values, _ := s.server.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventAreaTrigger, s.luaPlayer(), triggerID)
		for _, value := range values {
			if veto, ok := value.(bool); ok && veto {
				luaTrue = true
				break
			}
		}
	}
	if !luaTrue && s.server.smartFireAreaTrigger(ctx, s, triggerID) {
		return true
	}
	if !luaTrue && s.handleAncientLeafAreaTrigger(ctx, triggerID) {
		return true
	}

	wdb := s.server.WorldStore.DB
	if wdb == nil {
		return true
	}

	// 3. Area explored / Quest objective completion
	// Reference: MiscHandler.cpp:681-685 (sObjectMgr->GetQuestForAreaTrigger):
	// the whole arm sits under player->IsAlive() — a dead player touching
	// a trigger does not complete quest objectives.
	var questID uint32
	if err := wdb.QueryRowContext(ctx, "SELECT quest FROM areatrigger_involvedrelation WHERE id = ?", triggerID).Scan(&questID); err == nil && questID != 0 && !s.isDeadOrGhost() {
		status, _ := s.characterQuestStatus(ctx, questID)
		if status == questStatusIncomplete {
			// Player::AreaExploredOrEventHappens (Player.cpp:16503): the
			// explore objective flips the quest's Explored flag and
			// broadcasts SMSG_QUESTUPDATE_COMPLETE
			// (Player.cpp:17003-17009); the quest completes only when
			// CanCompleteQuest passes (all objectives done).
			s.areaExploredOrEventHappens(ctx, questID)
		}
	}

	// 4. Tavern / Inn resting trigger
	// Reference: MiscHandler.cpp:686-695 (sObjectMgr->IsTavernAreaTrigger)
	var tavernID uint32
	if err := wdb.QueryRowContext(ctx, "SELECT id FROM areatrigger_tavern WHERE id = ?", triggerID).Scan(&tavernID); err == nil && tavernID != 0 {
		s.innTriggerID = triggerID
		s.restFlagMask |= restFlagInTavern
		s.setRestingFlag(s.player, true)
		// WorldSession::HandleAreaTriggerOpcode (MiscHandler.cpp:686-695):
		// inn rest clears the FFA PvP byte flag on FFA realms.
		if s.server.Config.GameType == 16 && s.player.PVPFlags&pvpFlagFFA != 0 {
			s.player.PVPFlags &^= pvpFlagFFA
		}
		s.sendPlayerUpdate()
		return true
	}

	// 4b. Battleground area-trigger arm
	// Reference: MiscHandler.cpp:697-700 — runs after the tavern return, does not
	// return itself (execution continues to the teleport arm). Battleground::
	// HandleAreaTrigger is empty, so only arena map scripts have trigger arms.
	if arena := s.server.findArenaStateForPlayer(s.playerGUID); arena != nil {
		arena.mu.RLock()
		inProgress := arena.Status == ArenaStatusInProgress
		arena.mu.RUnlock()
		if inProgress {
			s.handleArenaAreaTrigger(triggerID, arena)
		}
	}

	// 4c. Arathi Basin exit portals
	// Reference: BattlegroundAB::HandleAreaTrigger (BattlegroundAB.cpp:259-270):
	// 3948 is the alliance exit, 3949 the horde exit; the wrong team gets the
	// portal message instead of leaving. The remaining trigger set in that
	// switch (3866/3867/3868/3869/3870/4020/4021/4674) is commented out in C++
	// and falls through to the empty Battleground::HandleAreaTrigger — no
	// arms to port. BattlegroundAB::HandleAreaTrigger (BattlegroundAB.cpp:236-237)
	// returns unless the battleground is STATUS_IN_PROGRESS; the gate is the
	// queue-slot check (inProgressNonArenaBG) — Go's AB state has no
	// start/stop lifecycle of its own.
	if s.player.Map == ABMapID && s.inProgressNonArenaBG(ABMapID) && (triggerID == 3948 || triggerID == 3949) {
		allianceExit := triggerID == 3948
		if teamForRace(s.player.Race) == 0 && allianceExit || teamForRace(s.player.Race) == 1 && !allianceExit {
			s.handleLeaveBattlefield(ctx, nil, false, false)
		} else {
			teamName := "Alliance"
			if !allianceExit {
				teamName = "Horde"
			}
			_ = s.write(uint16(protocol.OpcodeSMSG_AREA_TRIGGER_MESSAGE),
				protocol.BuildAreaTriggerMessage("Only The "+teamName+" can use that portal"), true)
		}
	}
	// 4d. Alterac Valley exit portals
	// Reference: BattlegroundAV::HandleAreaTrigger (BattlegroundAV.cpp:508-535):
	// 95/2608 is the alliance exit, 2606 the horde exit; the wrong team gets
	// the portal message instead of leaving. 3326-3331 are C++ no-ops — no arms
	// to port. BattlegroundAV::HandleAreaTrigger (BattlegroundAV.cpp:506-507)
	// returns unless the battleground is STATUS_IN_PROGRESS; gated the same
	// way as the AB arm above.
	if s.player.Map == AVMapID && s.inProgressNonArenaBG(AVMapID) && (triggerID == 95 || triggerID == 2608 || triggerID == 2606) {
		allianceExit := triggerID != 2606
		if teamForRace(s.player.Race) == 0 && allianceExit || teamForRace(s.player.Race) == 1 && !allianceExit {
			s.handleLeaveBattlefield(ctx, nil, false, false)
		} else {
			teamName := "Alliance"
			if !allianceExit {
				teamName = "Horde"
			}
			_ = s.write(uint16(protocol.OpcodeSMSG_AREA_TRIGGER_MESSAGE),
				protocol.BuildAreaTriggerMessage("Only The "+teamName+" can use that portal"), true)
		}
	}
	// 4e. Isle of Conquest back-door achievement
	// Reference: BattlegroundIC::HandleAreaTrigger (BattlegroundIC.cpp:270-291):
	// 5555 (Horde, at the Alliance keep) / 5535 (Alliance, at the Horde keep)
	// credit the Back Door Job achievement when none of the enemy's three gates
	// is destroyed. Like the arms above, this does not return: execution
	// continues to the teleport arm below.
	if s.player.Map == ICMapID && (triggerID == ICAreaTriggerBackDoorHorde || triggerID == ICAreaTriggerBackDoorAlliance) {
		s.server.handleICBackDoorTrigger(s, triggerID)
	}
	// 4f. Eye of the Storm / Warsong Gulch flag-capture triggers
	// Reference: BattlegroundEY::HandleAreaTrigger (BattlegroundEY.cpp:391-434)
	// and BattlegroundWS::HandleAreaTrigger (BattlegroundWS.cpp:618-660) —
	// the walk-in capture path: a flag carrier entering a controlled point
	// (EotS) or their own flag room (WSG) captures, where the GO-click arms
	// never fired. Like the arms above, this does not return: execution
	// continues to the teleport arm below.
	if s.player.Map == EOTSMapID {
		switch triggerID {
		case 4476, 4514, 4516, 4518:
			s.server.handleEOTSFlagCaptureTrigger(s, triggerID)
		}
	}
	s.inBattleground(func(ctx context.Context, bg *battleground) {
		if bg.status == BGStatusInProgress {
			bg.zone.handleAreaTrigger(ctx, s, triggerID)
		}
	})

	// Like the arena arm above (MiscHandler.cpp:697-700), the BG arm does not
	// return: execution continues to the teleport arm below.

	// 4g. Outdoor PvP arm (MiscHandler.cpp:701-703): a zone that takes the
	// trigger ends the handling.
	if s.outdoorPvPAreaTrigger(ctx, triggerID) {
		return true
	}

	// 5. Teleport trigger
	// Reference: MiscHandler.cpp:705-779 (areatrigger_teleport)
	var targetMap int64
	var targetX, targetY, targetZ, targetOri float64
	if err := wdb.QueryRowContext(ctx, "SELECT target_map, target_position_x, target_position_y, target_position_z, target_orientation FROM areatrigger_teleport WHERE id = ?", triggerID).Scan(&targetMap, &targetX, &targetY, &targetZ, &targetOri); err == nil {
		if uint32(targetMap) != s.player.Map {
			check := s.playerCannotEnterMap(ctx, uint32(targetMap))
			if check.Reason != mapEntryAllowed {
				s.sendAreaTriggerEntryFailure(ctx, uint32(targetMap), check)
				return true
			}
			// MiscHandler.cpp:766-768: an LFG-group member standing in a
			// dungeon is redirected to the battleground entry point instead
			// of the trigger target. An invalid entry point (the
			// MAPID_INVALID leg of Player::TeleportToBGEntryPoint,
			// Player.cpp:1896-1906) falls through to the normal teleport.
			if g := s.server.findGroupByID(s.groupID); g != nil && g.IsLFG && s.hasBattlegroundEntryPoint() {
				if mapEntry, found, mapErr := s.server.Data.Map(s.player.Map); mapErr == nil && found && mapEntry.IsDungeon() {
					s.teleportToBGEntryPoint()
					return true
				}
			}
		}
		// MiscHandler.cpp:790: the areatrigger target teleport carries
		// TELE_TO_NOT_LEAVE_TRANSPORT, so a passenger keeps the transport
		// across the trigger (the LFG battleground redirect above is the
		// plain TeleportToBGEntryPoint leg and stays a plain teleport).
		s.teleportToStayOnTransport(uint32(targetMap), float32(targetX), float32(targetY), float32(targetZ), float32(targetOri), true, false, false)
		return true
	}

	s.debug("areatrigger handled", "account", s.accountName, "trigger", triggerID)
	return true
}

// handleAncientLeafAreaTrigger is at_ancient_leaf (zone_felwood.cpp:52-72),
// the sole Map::SummonCreatureGroup caller: bound through
// areatrigger_scripts like the SmartTrigger rows, it summons the ancients
// group (CREATURE_GROUP_ANCIENTS 1) on the player's map when quest 7632
// (Ancient Leaf) is complete or rewarded, unless Vartrus/Stoma/Hastat is
// already within 50 yards — that already-spawned arm is the only true
// return (vetoing the quest/tavern arms below, MiscHandler.cpp:678-679);
// GM-mode and dead players return false, and the summon arm itself also
// returns false so the remaining arms still run.
func (s *session) handleAncientLeafAreaTrigger(ctx context.Context, triggerID uint32) bool {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.player == nil {
		return false
	}
	var bound int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM areatrigger_scripts WHERE entry = ? AND ScriptName = 'at_ancient_leaf'", triggerID).Scan(&bound); err != nil || bound == 0 {
		return false
	}
	if sessionIsGameMasterOn(s) || s.isDeadOrGhost() {
		return false
	}
	status, _ := s.characterQuestStatus(ctx, 7632)
	if status != questStatusComplete && status != questStatusRewarded {
		return false
	}
	s.server.motionMu.Lock()
	for _, motion := range s.server.motionMapLocked(s.player.Map, s.player.InstanceID) {
		if motion.Entry != 14524 && motion.Entry != 14525 && motion.Entry != 14526 {
			continue
		}
		dx, dy, dz := float64(motion.X-s.player.X), float64(motion.Y-s.player.Y), float64(motion.Z-s.player.Z)
		if dx*dx+dy*dy+dz*dz <= 50*50 {
			s.server.motionMu.Unlock()
			return true
		}
	}
	s.server.motionMu.Unlock()
	s.server.summonMapCreatureGroup(ctx, s.player.Map, s.player.InstanceID, 1)
	return false
}
