package world

import (
	"context"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	packetSpoofKick = 1
	packetSpoofBan  = 2
)

type packetCounter struct {
	second int64
	count  uint32
}

// allowPacket mirrors DosProtection::EvaluateOpcode (WorldSession.cpp:1368-1420): it counts an opcode per second and applies PacketSpoof.Policy above the limit; false means the session was kicked.
func (s *session) allowPacket(ctx context.Context, opcode uint32, now time.Time) bool {
	limit := s.server.maxPacketsPerSecond(opcode)
	if limit == 0 {
		return true
	}
	counter := s.packetCounters[opcode]
	if counter == nil {
		if s.packetCounters == nil {
			s.packetCounters = make(map[uint32]*packetCounter)
		}
		counter = &packetCounter{}
		s.packetCounters[opcode] = counter
	}
	if counter.second != now.Unix() {
		counter.second, counter.count = now.Unix(), 0
	}
	counter.count++
	if counter.count <= limit {
		return true
	}
	if s.server.Logger != nil {
		s.server.Logger.Warn("packet flood", "account", s.accountID, "ip", s.remoteIP(), "ping", s.latency.Load(), "opcode", opcodeName(opcode), "count", counter.count)
	}
	switch s.server.Config.PacketSpoofPolicy {
	case packetSpoofKick:
	case packetSpoofBan:
		nameOrIP := s.accountName
		if s.server.Config.PacketSpoofBanMode == banModeIP {
			nameOrIP = s.remoteIP()
		}
		s.server.banAccount(ctx, int(s.server.Config.PacketSpoofBanMode), nameOrIP, s.server.Config.PacketSpoofBanDuration, "DOS (Packet Flooding/Spoofing", "Server: AutoDOS")
	default:
		return true
	}
	s.server.kickSession(s)
	return false
}

// maxPacketsPerSecond mirrors DosProtection::GetMaxPacketCounterAllowed (WorldSession.cpp:1423-1676); 0 means no limit.
func (s *Server) maxPacketsPerSecond(opcode uint32) uint32 {
	switch protocol.Opcode(opcode) {
	case protocol.OpcodeCMSG_PLAYER_LOGIN,
		protocol.OpcodeCMSG_NAME_QUERY,
		protocol.OpcodeCMSG_PET_NAME_QUERY,
		protocol.OpcodeCMSG_NPC_TEXT_QUERY,
		protocol.OpcodeCMSG_ATTACK_STOP,
		protocol.OpcodeCMSG_QUERY_QUESTS_COMPLETED,
		protocol.OpcodeCMSG_QUERY_TIME,
		protocol.OpcodeCMSG_CORPSE_MAP_POSITION_QUERY,
		protocol.OpcodeCMSG_MOVE_TIME_SKIPPED,
		protocol.OpcodeMSG_QUERY_NEXT_MAIL_TIME,
		protocol.OpcodeCMSG_SET_SHEATHED,
		protocol.OpcodeMSG_RAID_TARGET_UPDATE,
		protocol.OpcodeCMSG_PLAYER_LOGOUT,
		protocol.OpcodeCMSG_LOGOUT_REQUEST,
		protocol.OpcodeCMSG_PET_RENAME,
		protocol.OpcodeCMSG_QUESTGIVER_CANCEL,
		protocol.OpcodeCMSG_QUESTGIVER_REQUEST_REWARD,
		protocol.OpcodeCMSG_COMPLETE_CINEMATIC,
		protocol.OpcodeCMSG_BANKER_ACTIVATE,
		protocol.OpcodeCMSG_BUY_BANK_SLOT,
		protocol.OpcodeCMSG_OPT_OUT_OF_LOOT,
		protocol.OpcodeCMSG_DUEL_ACCEPTED,
		protocol.OpcodeCMSG_DUEL_CANCELLED,
		protocol.OpcodeCMSG_CALENDAR_COMPLAIN,
		protocol.OpcodeCMSG_QUEST_QUERY,
		protocol.OpcodeCMSG_ITEM_QUERY_SINGLE,
		protocol.OpcodeCMSG_ITEM_NAME_QUERY,
		protocol.OpcodeCMSG_GAMEOBJECT_QUERY,
		protocol.OpcodeCMSG_CREATURE_QUERY,
		protocol.OpcodeCMSG_QUESTGIVER_STATUS_QUERY,
		protocol.OpcodeCMSG_GUILD_QUERY,
		protocol.OpcodeCMSG_ARENA_TEAM_QUERY,
		protocol.OpcodeCMSG_TAXINODE_STATUS_QUERY,
		protocol.OpcodeCMSG_TAXIQUERYAVAILABLENODES,
		protocol.OpcodeCMSG_QUESTGIVER_QUERY_QUEST,
		protocol.OpcodeCMSG_PAGE_TEXT_QUERY,
		protocol.OpcodeMSG_QUERY_GUILD_BANK_TEXT,
		protocol.OpcodeMSG_CORPSE_QUERY,
		protocol.OpcodeMSG_MOVE_SET_FACING,
		protocol.OpcodeCMSG_REQUEST_PARTY_MEMBER_STATS,
		protocol.OpcodeCMSG_QUESTGIVER_COMPLETE_QUEST,
		protocol.OpcodeCMSG_SET_ACTION_BUTTON,
		protocol.OpcodeCMSG_RESET_INSTANCES,
		protocol.OpcodeCMSG_HEARTH_AND_RESURRECT,
		protocol.OpcodeCMSG_TOGGLE_PVP,
		protocol.OpcodeCMSG_PET_ABANDON,
		protocol.OpcodeCMSG_ACTIVATETAXIEXPRESS,
		protocol.OpcodeCMSG_ACTIVATETAXI,
		protocol.OpcodeCMSG_SELF_RES,
		protocol.OpcodeCMSG_UNLEARN_SKILL,
		protocol.OpcodeCMSG_EQUIPMENT_SET_SAVE,
		protocol.OpcodeCMSG_DELETEEQUIPMENT_SET,
		protocol.OpcodeCMSG_DISMISS_CRITTER,
		protocol.OpcodeCMSG_REPOP_REQUEST,
		protocol.OpcodeCMSG_GROUP_INVITE,
		protocol.OpcodeCMSG_GROUP_DECLINE,
		protocol.OpcodeCMSG_GROUP_ACCEPT,
		protocol.OpcodeCMSG_GROUP_UNINVITE_GUID,
		protocol.OpcodeCMSG_GROUP_UNINVITE,
		protocol.OpcodeCMSG_GROUP_DISBAND,
		protocol.OpcodeCMSG_BATTLEMASTER_JOIN_ARENA,
		protocol.OpcodeCMSG_LEAVE_BATTLEFIELD,
		protocol.OpcodeMSG_GUILD_BANK_LOG_QUERY,
		protocol.OpcodeCMSG_LOGOUT_CANCEL,
		protocol.OpcodeCMSG_REALM_SPLIT,
		protocol.OpcodeCMSG_ALTER_APPEARANCE,
		protocol.OpcodeCMSG_QUEST_CONFIRM_ACCEPT,
		protocol.OpcodeMSG_GUILD_EVENT_LOG_QUERY,
		protocol.OpcodeCMSG_READY_FOR_ACCOUNT_DATA_TIMES,
		protocol.OpcodeCMSG_QUESTGIVER_STATUS_MULTIPLE_QUERY,
		protocol.OpcodeCMSG_BEGIN_TRADE,
		protocol.OpcodeCMSG_INITIATE_TRADE,
		protocol.OpcodeCMSG_MESSAGECHAT,
		protocol.OpcodeCMSG_INSPECT,
		protocol.OpcodeCMSG_AREA_SPIRIT_HEALER_QUERY,
		protocol.OpcodeCMSG_STANDSTATECHANGE,
		protocol.OpcodeMSG_RANDOM_ROLL,
		protocol.OpcodeCMSG_TIME_SYNC_RESP,
		protocol.OpcodeCMSG_TRAINER_BUY_SPELL,
		protocol.OpcodeCMSG_FORCE_RUN_SPEED_CHANGE_ACK,
		protocol.OpcodeCMSG_FORCE_SWIM_SPEED_CHANGE_ACK,
		protocol.OpcodeCMSG_FORCE_SWIM_BACK_SPEED_CHANGE_ACK,
		protocol.OpcodeCMSG_FORCE_RUN_BACK_SPEED_CHANGE_ACK,
		protocol.OpcodeCMSG_FORCE_FLIGHT_SPEED_CHANGE_ACK,
		protocol.OpcodeCMSG_FORCE_FLIGHT_BACK_SPEED_CHANGE_ACK,
		protocol.OpcodeCMSG_FORCE_WALK_SPEED_CHANGE_ACK,
		protocol.OpcodeCMSG_FORCE_TURN_RATE_CHANGE_ACK,
		protocol.OpcodeCMSG_FORCE_PITCH_RATE_CHANGE_ACK:
		return 0
	case protocol.OpcodeCMSG_QUESTGIVER_ACCEPT_QUEST,
		protocol.OpcodeCMSG_QUESTLOG_REMOVE_QUEST,
		protocol.OpcodeCMSG_QUESTGIVER_CHOOSE_REWARD,
		protocol.OpcodeCMSG_CONTACT_LIST,
		protocol.OpcodeCMSG_LEARN_PREVIEW_TALENTS,
		protocol.OpcodeCMSG_AUTOBANK_ITEM,
		protocol.OpcodeCMSG_AUTOSTORE_BANK_ITEM,
		protocol.OpcodeCMSG_WHO,
		protocol.OpcodeCMSG_PLAYER_VEHICLE_ENTER,
		protocol.OpcodeCMSG_LEARN_PREVIEW_TALENTS_PET,
		protocol.OpcodeMSG_MOVE_HEARTBEAT:
		return 200
	case protocol.OpcodeCMSG_GUILD_SET_PUBLIC_NOTE,
		protocol.OpcodeCMSG_GUILD_SET_OFFICER_NOTE,
		protocol.OpcodeCMSG_SET_CONTACT_NOTES,
		protocol.OpcodeCMSG_CALENDAR_GET_CALENDAR,
		protocol.OpcodeCMSG_GUILD_BANK_QUERY_TAB,
		protocol.OpcodeCMSG_QUERY_INSPECT_ACHIEVEMENTS,
		protocol.OpcodeCMSG_GAMEOBJ_REPORT_USE,
		protocol.OpcodeCMSG_GAMEOBJ_USE,
		protocol.OpcodeMSG_PETITION_DECLINE:
		return 50
	case protocol.OpcodeCMSG_QUEST_POI_QUERY:
		return 25
	case protocol.OpcodeCMSG_GM_REPORT_LAG,
		protocol.OpcodeCMSG_SPELLCLICK,
		protocol.OpcodeCMSG_REMOVE_GLYPH,
		protocol.OpcodeCMSG_DISMISS_CONTROLLED_VEHICLE:
		return 20
	case protocol.OpcodeCMSG_PETITION_SIGN,
		protocol.OpcodeCMSG_TURN_IN_PETITION,
		protocol.OpcodeCMSG_GROUP_CHANGE_SUB_GROUP,
		protocol.OpcodeCMSG_PETITION_QUERY,
		protocol.OpcodeCMSG_CHAR_RACE_CHANGE,
		protocol.OpcodeCMSG_CHAR_CUSTOMIZE,
		protocol.OpcodeCMSG_CHAR_FACTION_CHANGE,
		protocol.OpcodeCMSG_CHAR_DELETE,
		protocol.OpcodeCMSG_DEL_FRIEND,
		protocol.OpcodeCMSG_ADD_FRIEND,
		protocol.OpcodeCMSG_CHAR_RENAME,
		protocol.OpcodeCMSG_GMSURVEY_SUBMIT,
		protocol.OpcodeCMSG_BUG,
		protocol.OpcodeCMSG_GROUP_SET_LEADER,
		protocol.OpcodeCMSG_GROUP_RAID_CONVERT,
		protocol.OpcodeCMSG_GROUP_ASSISTANT_LEADER,
		protocol.OpcodeCMSG_PETITION_BUY,
		protocol.OpcodeCMSG_CHANGE_SEATS_ON_CONTROLLED_VEHICLE,
		protocol.OpcodeCMSG_REQUEST_VEHICLE_PREV_SEAT,
		protocol.OpcodeCMSG_REQUEST_VEHICLE_NEXT_SEAT,
		protocol.OpcodeCMSG_REQUEST_VEHICLE_SWITCH_SEAT,
		protocol.OpcodeCMSG_REQUEST_VEHICLE_EXIT,
		protocol.OpcodeCMSG_CONTROLLER_EJECT_PASSENGER,
		protocol.OpcodeCMSG_ITEM_REFUND,
		protocol.OpcodeCMSG_SOCKET_GEMS,
		protocol.OpcodeCMSG_WRAP_ITEM,
		protocol.OpcodeCMSG_REPORT_PVP_AFK:
		return 10
	case protocol.OpcodeCMSG_CHAR_CREATE,
		protocol.OpcodeCMSG_CHAR_ENUM,
		protocol.OpcodeCMSG_GMTICKET_CREATE,
		protocol.OpcodeCMSG_GMTICKET_UPDATETEXT,
		protocol.OpcodeCMSG_GMTICKET_DELETETICKET,
		protocol.OpcodeCMSG_GMRESPONSE_RESOLVE,
		protocol.OpcodeCMSG_CALENDAR_ADD_EVENT,
		protocol.OpcodeCMSG_CALENDAR_UPDATE_EVENT,
		protocol.OpcodeCMSG_CALENDAR_REMOVE_EVENT,
		protocol.OpcodeCMSG_CALENDAR_COPY_EVENT,
		protocol.OpcodeCMSG_CALENDAR_EVENT_INVITE,
		protocol.OpcodeCMSG_CALENDAR_EVENT_SIGNUP,
		protocol.OpcodeCMSG_CALENDAR_EVENT_RSVP,
		protocol.OpcodeCMSG_CALENDAR_EVENT_REMOVE_INVITE,
		protocol.OpcodeCMSG_CALENDAR_EVENT_MODERATOR_STATUS,
		protocol.OpcodeCMSG_ARENA_TEAM_INVITE,
		protocol.OpcodeCMSG_ARENA_TEAM_ACCEPT,
		protocol.OpcodeCMSG_ARENA_TEAM_DECLINE,
		protocol.OpcodeCMSG_ARENA_TEAM_LEAVE,
		protocol.OpcodeCMSG_ARENA_TEAM_DISBAND,
		protocol.OpcodeCMSG_ARENA_TEAM_REMOVE,
		protocol.OpcodeCMSG_ARENA_TEAM_LEADER,
		protocol.OpcodeCMSG_LOOT_METHOD,
		protocol.OpcodeCMSG_GUILD_INVITE,
		protocol.OpcodeCMSG_GUILD_ACCEPT,
		protocol.OpcodeCMSG_GUILD_DECLINE,
		protocol.OpcodeCMSG_GUILD_LEAVE,
		protocol.OpcodeCMSG_GUILD_DISBAND,
		protocol.OpcodeCMSG_GUILD_LEADER,
		protocol.OpcodeCMSG_GUILD_MOTD,
		protocol.OpcodeCMSG_GUILD_RANK,
		protocol.OpcodeCMSG_GUILD_ADD_RANK,
		protocol.OpcodeCMSG_GUILD_DEL_RANK,
		protocol.OpcodeCMSG_GUILD_INFO_TEXT,
		protocol.OpcodeCMSG_GUILD_BANK_DEPOSIT_MONEY,
		protocol.OpcodeCMSG_GUILD_BANK_WITHDRAW_MONEY,
		protocol.OpcodeCMSG_GUILD_BANK_BUY_TAB,
		protocol.OpcodeCMSG_GUILD_BANK_UPDATE_TAB,
		protocol.OpcodeCMSG_SET_GUILD_BANK_TEXT,
		protocol.OpcodeMSG_SAVE_GUILD_EMBLEM,
		protocol.OpcodeMSG_PETITION_RENAME,
		protocol.OpcodeMSG_TALENT_WIPE_CONFIRM,
		protocol.OpcodeMSG_SET_DUNGEON_DIFFICULTY,
		protocol.OpcodeMSG_SET_RAID_DIFFICULTY,
		protocol.OpcodeMSG_PARTY_ASSIGNMENT,
		protocol.OpcodeMSG_RAID_READY_CHECK:
		return 3
	case protocol.OpcodeCMSG_ITEM_REFUND_INFO:
		return 150
	case protocol.OpcodeCMSG_GET_MIRRORIMAGE_DATA:
		if s.Config.NPCBots.InfoPacketsLimit > -1 {
			return uint32(s.Config.NPCBots.InfoPacketsLimit)
		}
		return 100
	}
	return 100
}
