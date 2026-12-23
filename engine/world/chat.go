package world

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	chatSystem         = 0x00
	chatSay            = 0x01
	chatParty          = 0x02
	chatRaid           = 0x03
	chatGuild          = 0x04
	chatOfficer        = 0x05
	chatYell           = 0x06
	chatWhisper        = 0x07
	chatEmote          = 0x0A
	chatChannel        = 0x11
	chatWhisperInform  = 0x09
	chatAFK            = 0x17
	chatDND            = 0x18
	chatIgnored        = 0x19
	chatRaidLeader     = 0x27
	chatRaidWarning    = 0x28
	chatBattleground   = 0x2C
	chatBattleLeader   = 0x2D
	chatPartyLeader    = 0x33
	chatAchievement    = 0x30 // CHAT_MSG_ACHIEVEMENT (SharedDefines.h:3210)
	chatGuildAchieve   = 0x31 // CHAT_MSG_GUILD_ACHIEVEMENT (SharedDefines.h:3211)
	maxChatMessageType = 0x34
	languageUniversal  = uint32(0)
	languageAddon      = ^uint32(0)
)

// Default AFK/DND auto-reply messages: the enUS trinity_string defaults
// (LANG_PLAYER_AFK_DEFAULT=710 "AFK", LANG_PLAYER_DND_DEFAULT=709 "DND").
// Go carries enUS text only, so the defaults are hardcoded like other
// untranslated trinity_string references.
const (
	autoReplyAFKDefault = "AFK"
	autoReplyDNDDefault = "DND"
)

func (s *session) handleSetSelection(payload []byte) bool {
	if !s.playerLoaded {
		return true
	}
	b := protocol.NewReader(payload)
	selection, err := b.ReadU64()
	if err != nil {
		s.debug("selection rejected", "account", s.accountName, "error", err)
		return true
	}
	s.selection = selection
	if s.player != nil {
		s.player.Selection = selection
		s.sendPlayerUpdate()
	}
	return true
}

func (s *session) handleMessageChat(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		s.debug("chat ignored", "account", s.accountName, "reason", "player not loaded")
		return true
	}
	now := time.Now().Unix()
	if s.muteTime > 0 && s.muteTime <= now {
		s.muteTime = 0
		if s.server != nil && s.server.AuthStore != nil && s.server.AuthStore.DB != nil && s.accountID != 0 {
			// Player::Update (Player.cpp:1085-1094): expiry clears the session
			// mute AND the login row, including reason/by (LOGIN_UPD_MUTE_TIME
			// with mutetime=0, mutereason="", muteby="").
			_, _ = s.server.AuthStore.DB.ExecContext(ctx, "UPDATE account SET mutetime = 0, mutereason = '', muteby = '' WHERE id = ?", s.accountID)
		}
	}
	b := protocol.NewReader(payload)
	typeID, err := b.ReadU32()
	if err != nil {
		s.debug("chat rejected", "account", s.accountName, "reason", "malformed type", "error", err)
		return true
	}
	language, err := b.ReadU32()
	if err != nil {
		s.debug("chat rejected", "account", s.accountName, "reason", "malformed language", "error", err)
		return true
	}
	s.debug("chat packet received", "account", s.accountName, "guid", s.playerGUID, "character", s.player.Name, "type", typeID, "language", language)
	if typeID >= maxChatMessageType {
		s.debug("chat rejected", "account", s.accountName, "reason", "invalid message type", "type", typeID)
		return true
	}
	// Reference: ChatHandler.cpp:59-186 — the type/language gates run
	// before the message is read, so a doubly-invalid packet answers
	// unknown-language / mute, never malformed-message: the to/channel/msg
	// parse lives after the 1852 silence gate below.
	// Reference: ChatHandler.cpp:116-139 — the LANG_ADDON type gate and the
	// CONFIG_ADDON_CHANNEL disabled check run before every other arm (the
	// mute/speak-time legs, the 1852 GM-silence gate, the warden response):
	// an addon message with a disallowed type or with addon channel disabled
	// is dropped here, before any silence notification can fire.
	if language == languageAddon && !addonChatType(typeID) {
		s.debug("chat rejected", "account", s.accountName, "reason", "invalid addon language type", "type", typeID)
		return true
	}
	if language == languageAddon && (s.server == nil || !s.server.Config.AddonChannel) {
		s.debug("chat rejected", "account", s.accountName, "reason", "addon channel disabled")
		return true
	}
	// C++ (ChatHandler.cpp:68-116): the universal-language gate, the language
	// description lookup, and the skill/aura gate all run before the mute and
	// speak-time legs and before command parsing, and they apply to AFK/DND
	// too except for the universal gate itself: AFK/DND in universal pass,
	// but AFK/DND in an unknown or unlearned language do not. LANG_UNIVERSAL
	// has a description with skill 0 (ObjectMgr.cpp lang_description), so it
	// counts as known here once the universal gate above has passed it.
	if language != languageAddon {
		if language == languageUniversal && typeID != chatAFK && typeID != chatDND {
			s.sendNotification("Unknown language")
			s.debug("chat rejected", "account", s.accountName, "reason", "universal language")
			return true
		}
		skill, known := languageSkill(language)
		if language == languageUniversal {
			known, skill = true, 0
		}
		if !known {
			s.sendNotification("Unknown language")
			s.debug("chat rejected", "account", s.accountName, "reason", "unknown language", "language", language)
			return true
		}
		if skill != 0 && !s.hasLanguageSkill(skill) && !s.hasLanguageAura(language) {
			s.sendNotification("You don't know that language")
			s.debug("chat rejected", "account", s.accountName, "reason", "language not learned", "language", language, "skill", skill)
			return true
		}
	}
	// C++ (ChatHandler.cpp:179-193): the mute gate, speak-time update, and
	// GM-silence aura gate all run before the warden response and command
	// parsing; addon messages are exempt from flood control. A muted player
	// therefore cannot run chat commands.
	if language != languageAddon && s.muteTime > now {
		remaining := s.muteTime - now
		if remaining < 1 {
			remaining = 1
		}
		// Reference: WorldSession::HandleMessagechatOpcode (ChatHandler.cpp:196-202)
		// — the muted notification is LANG_WAIT_BEFORE_SPEAKING (705) with a
		// secsToTimeString ShortText duration, not raw seconds.
		s.sendNotification(fmt.Sprintf("You must wait %s before speaking again.", secsToTimeStringShort(uint64(remaining))))
		s.debug("chat rejected", "account", s.accountName, "reason", "account muted", "mute_until", s.muteTime)
		return true
	}
	if language != languageAddon && typeID != chatAFK && typeID != chatDND {
		s.updateSpeakTime(ctx)
	}
	if typeID != chatWhisper && s.hasAura(1852) {
		s.sendNotification(fmt.Sprintf("Silence is ON for %s", s.player.Name))
		s.debug("chat rejected", "account", s.accountName, "reason", "GM silence aura", "spell", 1852)
		return true
	}
	// C++ (ChatHandler.cpp:196-224): to/channel/msg are read only after
	// the gates above — type bound, universal/language/skill, addon-type,
	// addon-channel config, mute, speak-time, 1852 silence — so a packet
	// that is both gated and malformed answers the gate, never
	// malformed-message.
	var targetName, channel, message string
	switch uint8(typeID) {
	case chatWhisper:
		targetName, err = b.ReadCString()
		if err == nil {
			message, err = b.ReadCString()
		}
	case chatChannel:
		channel, err = b.ReadCString()
		if err == nil {
			message, err = b.ReadCString()
		}
	default:
		message, err = b.ReadCString()
	}
	if err != nil {
		s.debug("chat rejected", "account", s.accountName, "reason", "malformed message", "error", err)
		return true
	}
	s.debug("chat request parsed", "account", s.accountName, "type", typeID, "language", language, "size", len(payload))
	// C++ (ChatHandler.cpp:228-232): the message is parsed after the silence
	// gate, and over-255-byte messages drop there — after a mute or silence
	// notification has already fired, not before it.
	if len(message) > 255 {
		s.debug("chat rejected", "account", s.accountName, "reason", "message too long")
		return true
	}
	// Reference: WorldSession::HandleMessagechatOpcode (ChatHandler.cpp:228-232) —
	// the warden Lua-check response arm runs only for guild-targeted addon
	// messages; a "_TW\t" response on any other channel is not a check
	// response.
	if typeID == chatGuild && language == languageAddon && s.warden != nil && s.warden.processLuaCheckResponse(message) {
		s.debug("chat rejected", "account", s.accountName, "reason", "warden check response")
		return true
	}
	// C++ (ChatHandler.cpp:240-248): no chat commands in AFK/DND autoreply, and
	// the message can be empty there; elsewhere an empty message returns before
	// any command is attempted (so the addon console never sees "").
	if message == "" && typeID != chatAFK && typeID != chatDND {
		s.debug("chat rejected", "account", s.accountName, "reason", "empty message")
		return true
	}
	// Reference: ChatHandler::ParseCommands (Chat.cpp:168-189) +
	// _ParseCommands (Chat.cpp:147-166) — a command is attempted only when the
	// message has at least two characters, the first is '.' or '!', the second
	// differs from the first (so ".." and "!!" stay chat text), and the second
	// is not the command delimiter (space, so ". " stays chat text). A matched
	// command consumes the message; an unmatched one fires the Eluna
	// PLAYER_EVENT_ON_COMMAND hook (ChatCommand.cpp:315, which may consume it)
	// and otherwise sends LANG_CMD_INVALID (entry 6, "Invalid command: %s") to
	// sessions holding RBAC_PERM_COMMANDS_NOTIFY_COMMAND_NOT_FOUND_ERROR,
	// while sessions without the permission fall through to chat delivery
	// (_ParseCommands returns false).
	if typeID != chatAFK && typeID != chatDND && language != languageAddon && isChatCommandAttempt(message) {
		command := strings.TrimSpace(message[1:])
		if s.executeCommand(ctx, command) {
			return true
		}
		if s.server.Features != nil && s.server.Features.Scripts != nil {
			values, hookErr := s.triggerPlayerEventValues(ctx, scripting.PlayerEventCommand, s.luaPlayer(), command)
			if hookErr != nil {
				s.debug("lua command hook failed", "account", s.accountName, "error", hookErr)
			}
			if luaCancelled(values) {
				s.debug("chat rejected", "account", s.accountName, "reason", "lua command hook cancelled")
				return true
			}
		}
		if s.commandNotFoundNotified(ctx) {
			s.sendSysMessage("Invalid command: " + command)
			return true
		}
		// Unknown command without the notify permission: falls through to
		// chat delivery.
	}
	// Reference: WorldSession::HandleMessagechatOpcode (ChatHandler.cpp:239-248) —
	// LANG_ADDON messages framed as "TrinityCore\t" are the remote admin console
	// (AddonChannelCommandHandler::ParseCommands); they run before the whisper
	// target lookup and consume the message.
	if language == languageAddon && s.parseAddonChannelCommand(ctx, message) {
		return true
	}
	// C++ (ChatHandler.cpp:253-271): message validity checks run after command
	// parsing, on the text that will actually be delivered — a command
	// containing a control character executes in C++; cutting or aborting first
	// would wrongly swallow it. Cut at the first newline or carriage return
	// (drop when the message starts with one), abort on nasty (ASCII control,
	// tab allowed) characters, then collapse multiple spaces into one when
	// ChatFakeMessagePreventing is set (World.cpp:1161, default false).
	if language != languageAddon {
		if pos := strings.IndexAny(message, "\r\n"); pos == 0 {
			s.debug("chat rejected", "account", s.accountName, "reason", "leading newline")
			return true
		} else if pos > 0 {
			message = message[:pos]
		}
		if strings.IndexFunc(message, func(r rune) bool { return r < 32 && r != '\t' }) >= 0 {
			s.debug("chat rejected", "account", s.accountName, "reason", "invalid characters")
			return true
		}
		if s.server != nil && s.server.Config.ChatFakeMessagePreventing {
			message = collapseChatSpaces(message)
		}
		// Reference: WorldSession::HandleMessagechatOpcode (ChatHandler.cpp:279)
		// — hyperlink validation runs on the final message text for every
		// non-addon chat type (no GM exemption in C++); an invalid link
		// drops the message and may kick the sender per
		// ChatStrictLinkChecking.Kick.
		if !s.validateHyperlinksAndMaybeKick(ctx, message) {
			s.debug("chat rejected", "account", s.accountName, "reason", "invalid hyperlink")
			return true
		}
	}
	if s.player != nil && s.server != nil {
		required := uint32(0)
		skipLevelRequirement := false
		switch uint8(typeID) {
		case chatSay:
			required = s.server.Config.ChatSayLevelReq
		case chatEmote:
			required = s.server.Config.ChatEmoteLevelReq
		case chatYell:
			required = s.server.Config.ChatYellLevelReq
		case chatChannel:
			required = s.server.Config.ChatChannelLevelReq
			if required > 0 && s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
				var permissionErr error
				skipLevelRequirement, permissionErr = accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionSkipCheckChatChannelReq)
				if permissionErr != nil {
					s.debug("chat channel level permission lookup failed", "account", s.accountName, "error", permissionErr)
					skipLevelRequirement = false
				}
			}
		}
		if (typeID == chatSay || typeID == chatEmote || typeID == chatYell) && s.isDeadOrGhost() {
			s.debug("chat rejected", "account", s.accountName, "reason", "player dead", "type", typeID)
			return true
		}
		if required > 0 && uint32(s.player.Level) < required && !skipLevelRequirement {
			message := "You cannot write to channels until you become level %d."
			if typeID != chatChannel {
				message = "You cannot say, yell or emote until you become level %d."
			}
			s.sendNotification(fmt.Sprintf(message, required))
			s.debug("chat rejected", "account", s.accountName, "reason", "level requirement", "type", typeID, "required", required, "level", s.player.Level)
			return true
		}
	}
	// Reference: the non-addon branch of WorldSession::HandleMessagechatOpcode
	// (ChatHandler.cpp:179-181) — a player in .gm on mode sends in the
	// universal language regardless of spell effects or typed language. The
	// gmChat/.gm chat flag only feeds the SMSG_GM_MESSAGECHAT opcode and the
	// GM tag byte (ChatHandler::BuildChatPacket, Chat.cpp:271-297), never the
	// language. (The old universal-to-faction fallback block here was dead
	// code: the validation above already rejects every universal non-AFK/DND
	// message before this point.)
	if language != languageAddon && chatGMMode(s) {
		language = languageUniversal
	}
	if language != languageAddon && typeID != chatAFK && typeID != chatDND {
		if modifiedLanguage, ok := s.chatLanguageModifier(); ok {
			language = modifiedLanguage
		} else if s.twoSideChat {
			language = languageUniversal
		} else {
			// Reference: ChatHandler.cpp:155-175 — without the
			// RBAC_PERM_TWO_SIDE_INTERACTION_CHAT permission, party, raid
			// and guild chat still go out universal when the matching
			// two-side interaction setting is on.
			switch typeID {
			case chatParty, chatPartyLeader, chatRaid, chatRaidLeader, chatRaidWarning:
				if s.server.Config.AllowTwoSideInteractionGroup {
					language = languageUniversal
				}
			case chatGuild, chatOfficer:
				if s.server.Config.AllowTwoSideInteractionGuild {
					language = languageUniversal
				}
			}
		}
	}
	if typeID == chatWhisper && language != languageAddon {
		language = languageUniversal
	}
	if typeID == chatEmote {
		language = languageUniversal
	}
	// Reference: ChatHandler.cpp:140-177 — the pre-hook language rewrite has
	// no CHAT_MSG_CHANNEL case, so the typed language reaches OnPlayerChat;
	// the universal rewrite for channel chat lives only at send time in
	// Channel::Say (Channel.cpp:679-690), ported in broadcastChat. The
	// RBAC_PERM_TWO_SIDE_INTERACTION_CHANNEL permission (id 26) gates
	// channel member operations, never the language.
	// Reference: the CHAT_MSG_GUILD/CHAT_MSG_OFFICER arms of
	// WorldSession::HandleMessagechatOpcode (ChatHandler.cpp:425-451) — the
	// guild-presence gate wraps the chat hook, while the rank-rights gate lives
	// inside Guild::BroadcastToGuild (Guild.cpp:2135) and runs after the hook.
	// The rights check therefore moves below with the other post-hook gates.
	if (typeID == chatGuild || typeID == chatOfficer) && s.player.GuildID == 0 {
		s.debug("chat rejected", "account", s.accountName, "reason", "no guild", "type", typeID)
		return true
	}
	// Reference: WorldSession::HandleMessagechatOpcode (ChatHandler.cpp:575-625) —
	// CHAT_MSG_AFK/CHAT_MSG_DND never broadcast a chat message; they toggle the
	// AFK/DND player flags and update the auto-reply message. The toggle runs
	// before the chat hook (mirroring OnPlayerChat-after-toggle in C++), and the
	// whole AFK arm is gated on !IsInCombat() while the DND arm has no combat gate.
	if typeID == chatAFK || typeID == chatDND {
		if typeID == chatAFK && s.isInCombat() {
			s.debug("chat rejected", "account", s.accountName, "reason", "AFK while in combat", "type", typeID)
			return true
		}
		if typeID == chatAFK {
			s.toggleChatAFK(ctx, message)
		} else {
			s.toggleChatDND(message)
		}
		s.firePlayerChatHook(ctx, typeID, language, message, targetName)
		return true
	}
	// Eluna routes whisper/group/guild/channel chat to dedicated player
	// events (Hooks.h:19-22) instead of the generic event 18 — the early
	// generic fire is skipped for those types (LANG_ADDON still goes
	// through the addon hook here, exactly like C++).
	if subEvent := chatSubEvent(typeID); subEvent == 0 || language == languageAddon {
		cancelled, rewritten := s.firePlayerChatHook(ctx, typeID, language, message, targetName)
		if cancelled {
			return true
		}
		message = rewritten
	}
	var receiver *session
	if typeID == chatWhisper {
		receiver = s.server.findSessionByName(targetName)
		if receiver == nil {
			s.debug("chat rejected", "account", s.accountName, "reason", "whisper target missing")
			s.sendChatPlayerNotFound(targetName)
			return true
		}
		// Reference: the CHAT_MSG_WHISPER arm (ChatHandler.cpp:354-386) — a
		// receiver who does not accept whispers and holds
		// RBAC_PERM_CAN_FILTER_WHISPERS (RBAC.h:36; the Go analog is .gm-on
		// mode, chatGMMode) is invisible to senders outside the whitelist,
		// exactly like a missing player. The level and faction checks are
		// skipped when the sender is already whitelisted or the receiver is
		// a GM accepting whispers; the silence-aura check runs after the
		// faction check (ChatHandler.cpp:388-393).
		if language != languageAddon && !receiver.acceptsWhispers() && chatGMMode(receiver) && !receiver.inWhisperWhiteList(s.playerGUID) {
			s.debug("chat rejected", "account", s.accountName, "reason", "whisper not accepted", "receiver", receiver.playerGUID)
			s.sendChatPlayerNotFound(targetName)
			return true
		}
		if !receiver.inWhisperWhiteList(s.playerGUID) && !receiver.isGameMasterAcceptingWhispers() {
			if !chatGMMode(s) && s.player != nil && uint32(s.player.Level) < s.server.Config.ChatWhisperLevelReq {
				s.sendNotification(fmt.Sprintf("You cannot whisper until you become level %d.", s.server.Config.ChatWhisperLevelReq))
				s.debug("chat rejected", "account", s.accountName, "reason", "whisper level requirement", "required", s.server.Config.ChatWhisperLevelReq, "level", s.player.Level)
				return true
			}
			if !s.twoSideChat && s.playerAlliance() != receiver.playerAlliance() {
				s.debug("chat rejected", "account", s.accountName, "reason", "whisper wrong faction", "receiver", receiver.playerGUID)
				s.sendChatWrongFaction()
				return true
			}
		}
		if s.hasAura(1852) && !chatGMMode(receiver) {
			s.sendNotification(fmt.Sprintf("Silence is ON for %s", s.player.Name))
			s.debug("chat rejected", "account", s.accountName, "reason", "GM silence aura", "spell", 1852, "receiver", receiver.playerGUID)
			return true
		}
		// Reference: ChatHandler.cpp:384-386 — a GM whispering a
		// below-level receiver, or a GM with whispers off whispering
		// anyone, auto-whitelists the receiver for future whispers.
		if receiver.player != nil && (uint32(receiver.player.Level) < s.server.Config.ChatWhisperLevelReq ||
			(chatGMMode(s) && !s.acceptsWhispers() && !s.inWhisperWhiteList(receiver.playerGUID))) {
			s.addWhisperWhiteList(receiver.playerGUID)
		}
	}
	// Reference: the CHAT_MSG_GUILD/OFFICER arms (ChatHandler.cpp:421-453) only
	// reach the hooks when the sender has a guild; guildless senders are
	// dropped before any hook fires. The speak-rights gate itself lives inside
	// Guild::BroadcastToGuild (Guild.cpp:2133-2145), AFTER the hooks
	// (ChatHandler.cpp:427-433, :444-450), so it runs below, after the
	// sub-event hook block. The same holds for the channel mute check, which
	// lives inside Channel::Say after the hooks (Channel.cpp:679-716).
	if (typeID == chatGuild || typeID == chatOfficer) && (s.player == nil || s.player.GuildID == 0) {
		s.debug("chat rejected", "account", s.accountName, "reason", "no guild", "type", typeID)
		return true
	}
	chatAllowed, chatGroupID := s.resolveGroupChat(uint8(typeID))
	if !chatAllowed {
		s.debug("chat rejected", "account", s.accountName, "reason", "group chat gate", "type", typeID)
		return true
	}
	// Reference: the CHAT_MSG_CHANNEL arm (ChatHandler.cpp:529-547) resolves the
	// channel with ChannelMgr::GetChannelForPlayerByNamePart — a
	// case-insensitive prefix over the sender's joined channels — and silently
	// drops the message when nothing matches.
	channelName := channel
	if typeID == chatChannel {
		_, resolved, ok := s.server.resolveChannelNamePart(s, channel)
		if !ok {
			s.debug("chat rejected", "account", s.accountName, "reason", "channel name not resolved", "channel", channel)
			return true
		}
		channelName = resolved
	}
	if typeID == chatChannel && !s.server.isChannelMember(s, channelName) {
		s.debug("chat rejected", "account", s.accountName, "reason", "channel membership", "channel", channelName)
		return s.sendChannelNotify(channelNotMemberNotice, channelName, nil) == nil
	}
	// Reference Channel::Say (Channel.cpp:679-716): the muted check runs
	// inside Say, after the chat hooks — so it runs below, after the
	// sub-event hook block.
	// Eluna's dedicated chat events (Hooks.h:19-22) fire after the
	// type-specific gates above — C++ (ChatHandler.cpp) resolves the
	// receiver/group/guild/channel and runs the permission gates before the
	// hook, which fires immediately before the message is sent. Each event
	// carries its routing extra: receiver player (19), group (20), guild
	// (21), channel id (22). Each event consumes the Eluna two-return
	// contract (PlayerHooks.cpp): a false first return cancels, a string
	// second return rewrites the broadcast message.
	if subEvent := chatSubEvent(typeID); subEvent != 0 && language != languageAddon {
		var extra any
		switch subEvent {
		case scripting.PlayerEventWhisper:
			extra = luaPlayerOrNil(receiver)
		case scripting.PlayerEventGroupChat:
			extra = groupLuaObject(s.server, s.server.findGroupByID(chatGroupID))
		case scripting.PlayerEventGuildChat:
			extra = s.luaGuildObject(ctx, s.player.GuildID)
		case scripting.PlayerEventChannelChat:
			extra = s.server.channelIDFor(s, channelName)
		}
		pairs, hookErr := s.triggerPlayerEventValues2(ctx, subEvent, s.luaPlayer(), message, typeID, language, extra)
		if hookErr != nil {
			s.debug("lua chat sub-event hook failed", "account", s.accountName, "event", subEvent, "error", hookErr)
		}
		cancelled, rewritten := applyChatHookResults(pairs, message)
		if cancelled {
			s.debug("chat rejected", "account", s.accountName, "reason", "lua hook cancelled", "type", typeID)
			return true
		}
		message = rewritten
	}
	// Reference: Guild::BroadcastToGuild (Guild.cpp:2138-2145) gates the
	// sender's speak rights (GR_RIGHT_GCHATSPEAK/GR_RIGHT_OFFCHATSPEAK) AFTER
	// the OnPlayerChat/Eluna hooks (ChatHandler.cpp:421-433, :438-450) — the
	// hook fires even for a rights-less sender, then the message is dropped.
	if (typeID == chatGuild || typeID == chatOfficer) && !s.guildChatSpeakAllowed(typeID == chatOfficer) {
		s.debug("chat rejected", "account", s.accountName, "reason", "guild rights", "type", typeID)
		return true
	}
	// Reference Channel::Say (Channel.cpp:679-716): muted members receive
	// CHAT_MUTED_NOTICE and the message is not delivered — after the hooks.
	if typeID == chatChannel && s.server.isChannelMuted(s, channelName) {
		s.debug("chat rejected", "account", s.accountName, "reason", "channel muted", "channel", channelName)
		return s.sendChannelNotify(channelMutedNotice, channelName, nil) == nil
	}
	s.server.broadcastChat(s, receiver, uint8(typeID), language, message, channelName, chatGroupID)
	if typeID == chatWhisper && receiver != nil && language != languageAddon {
		// Reference: Player::Whisper (Player.cpp:21038-21044) — a non-GM
		// sender who does not accept whispers auto-enables it on the
		// first whisper to a non-GM, with the LANG_COMMAND_WHISPERON
		// sysmessage.
		if s.player != nil && !s.acceptsWhispers() && !chatGMMode(s) && !chatGMMode(receiver) {
			s.player.ExtraFlags |= playerExtraAcceptWhispers
			s.persistExtraFlags()
			s.sendSysMessage("Whisper accepting on.") // LANG_COMMAND_WHISPERON
		}
		s.announceChatAutoReply(receiver)
	}
	s.debug("chat accepted", "account", s.accountName, "type", typeID, "gm_chat", s.gmChat)
	return true
}

// updateExpiredMutes mirrors the mute-expiry arm of Player::Update
// (Player.cpp:1085-1094): a session whose mute has expired clears the
// session mute AND the login row (LOGIN_UPD_MUTE_TIME with mutetime 0,
// empty reason/by) on the player update tick, instead of lingering until
// the player next chats. The handleMessageChat clear above stays as the
// backstop for sessions the tick has not swept yet.
func (s *Server) updateExpiredMutes(ctx context.Context) {
	if s == nil || s.AuthStore == nil || s.AuthStore.DB == nil {
		return
	}
	now := time.Now().Unix()
	s.sessionsMu.RLock()
	var expired []*session
	for sess := range s.sessions {
		if sess != nil && sess.muteTime > 0 && sess.muteTime <= now {
			expired = append(expired, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range expired {
		sess.muteTime = 0
		if sess.accountID != 0 {
			_, _ = s.AuthStore.DB.ExecContext(ctx, "UPDATE account SET mutetime = 0, mutereason = '', muteby = '' WHERE id = ?", sess.accountID)
		}
	}
}

// chatSubEvent maps the chat types Eluna routes to dedicated player events
// (Hooks.h:19-22) — whisper, group, guild, channel — returning 0 for the
// types that stay on the generic PLAYER_EVENT_ON_CHAT (18). The type sets
// mirror the ChatHandler.cpp arms: PARTY/PARTY_LEADER/RAID/RAID_LEADER/
// RAID_WARNING/BATTLEGROUND/BATTLEGROUND_LEADER -> 20, GUILD/OFFICER -> 21,
// CHANNEL -> 22, WHISPER -> 19.
func chatSubEvent(typeID uint32) int {
	switch typeID {
	case chatWhisper:
		return scripting.PlayerEventWhisper
	case chatParty, chatPartyLeader, chatRaid, chatRaidLeader, chatRaidWarning, chatBattleground, chatBattleLeader:
		return scripting.PlayerEventGroupChat
	case chatGuild, chatOfficer:
		return scripting.PlayerEventGuildChat
	case chatChannel:
		return scripting.PlayerEventChannelChat
	}
	return 0
}

// firePlayerChatHook fires the PlayerEventChat Lua hook (the sScriptMgr::OnPlayerChat
// + Eluna OnChat analog) and reports whether a script cancelled the chat
// and the message after handler rewrites. C++ Eluna::OnChat
// (PlayerHooks.cpp:394-422) reads two returns per handler: a false first
// return cancels, a string second return rewrites the message (each
// handler still sees the original pushed message, since C++ never
// ReplaceArguments it, so the last rewriting handler in fire order wins).
// Addon-language messages never reach the chat hook: C++ Eluna::OnChat routes
// LANG_ADDON to Eluna::OnAddonMessage instead, so they fire the addon hook below.
func (s *session) firePlayerChatHook(ctx context.Context, typeID uint32, language uint32, message string, targetName string) (bool, string) {
	if language == languageAddon {
		return s.fireAddonMessageHook(ctx, typeID, message, targetName), message
	}
	if s.server.Features == nil || s.server.Features.Scripts == nil {
		return false, message
	}
	pairs, hookErr := s.triggerPlayerEventValues2(ctx, scripting.PlayerEventChat, s.luaPlayer(), message, typeID, language)
	if hookErr != nil {
		s.debug("lua chat hook failed", "account", s.accountName, "error", hookErr)
	}
	cancelled, rewritten := applyChatHookResults(pairs, message)
	if cancelled {
		s.debug("chat rejected", "account", s.accountName, "reason", "lua hook cancelled", "type", typeID)
		return true, message
	}
	return false, rewritten
}

// applyChatHookResults folds Eluna OnChat two-return results: a boolean
// false first return from any handler cancels, and a string (or numeric,
// per C++ lua_isstring) second return rewrites the message, last writer wins.
func applyChatHookResults(pairs [][]any, message string) (bool, string) {
	cancelled := false
	for _, pair := range pairs {
		if len(pair) > 0 {
			if b, ok := pair[0].(bool); ok && !b {
				cancelled = true
			}
		}
		if len(pair) > 1 {
			switch v := pair[1].(type) {
			case string:
				message = v
			case float64:
				message = strconv.FormatFloat(v, 'f', -1, 64)
			}
		}
	}
	return cancelled, message
}

// fireAddonMessageHook fires the Eluna ADDON_EVENT_ON_MESSAGE server hook
// (ServerEvents 30, LuaEngine/Hooks.h:130) for LANG_ADDON chat and reports
// whether a script cancelled the message. C++ (Eluna::OnAddonMessage,
// ServerHooks.cpp:33-64) splits the message on the first '\t' into prefix
// and content (no tab: prefix is the whole message, content empty) and
// passes (event, sender, type, prefix, msg, target), where target is the
// whisper receiver's player, and nil for guild/party/raid/battleground
// targets — Go has no Lua guild/group objects, and addon messages to
// channels are rejected by addonChatType before this point. A boolean false
// from any handler cancels the message, mirroring CallAllFunctionsBool;
// unlike OnChat there is no message rewrite. For addon whispers to a
// missing player the hook does not fire at all: C++ sends the
// player-not-found notice and returns before OnChat (ChatHandler.cpp:355-359),
// and the Go whisper arm below does the same.
func (s *session) fireAddonMessageHook(ctx context.Context, typeID uint32, message string, targetName string) bool {
	if s.server.Features == nil || s.server.Features.Scripts == nil {
		return false
	}
	prefix := message
	// Reference: Eluna::OnAddonMessage (LuaEngine/ServerHooks.cpp:33-64) — with
	// no '\t' delimiter the content argument is pushed as Lua nil, not "".
	var content any
	if i := strings.IndexByte(message, '\t'); i >= 0 {
		prefix, content = message[:i], message[i+1:]
	}
	var target any
	if typeID == chatWhisper {
		receiver := s.server.findSessionByName(targetName)
		if receiver == nil {
			return false
		}
		if player := receiver.luaPlayer(); player != nil {
			target = player
		}
	}
	values, hookErr := s.server.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventAddonMessage, s.luaPlayer(), typeID, prefix, content, target)
	if hookErr != nil {
		s.debug("lua addon message hook failed", "account", s.accountName, "error", hookErr)
	}
	if luaCancelled(values) {
		s.debug("chat rejected", "account", s.accountName, "reason", "lua addon hook cancelled", "type", typeID)
		return true
	}
	return false
}

// parseAddonChannelCommand mirrors AddonChannelCommandHandler::ParseCommands
// (Chat.cpp:860-899): LANG_ADDON messages framed as "TrinityCore\t<op><echo4>"
// are the TrinityCore remote admin console protocol. 'p' is a ping, answered
// with an 'a' ack whisper; 'h'/'i' execute a chat command with 'o'/'f' result
// framing and sysmessage output routed through the framed whisper protocol
// (the SendSysMessage override, Chat.cpp:938-957). Like C++ this runs BEFORE
// the whisper target lookup, so it fires even when the whisper target name is
// invalid. IsHumanReadable ('h' vs 'i') has no Go analog — no command output
// varies on it — so it is parsed and ignored. Returns true when the message
// was consumed as an addon console frame.
func (s *session) parseAddonChannelCommand(ctx context.Context, msg string) bool {
	if len(msg) < 17 || !strings.HasPrefix(msg, "TrinityCore\t") {
		return false
	}
	opcode := msg[12]
	copy(s.addonCmdEcho[:], msg[13:17])
	s.addonCmdHadAck = false
	s.addonCmdFailed = false
	s.addonCmdActive = true
	defer func() { s.addonCmdActive = false }()
	switch opcode {
	case 'p': // p Ping
		s.sendAddonChannelAck()
		return true
	case 'h', 'i': // h Issue human-readable command / i Issue command
		if len(msg) <= 17 || msg[17] == 0 {
			return false
		}
		// Reference: AddonChannelCommandHandler::ParseCommands (Chat.cpp:872-896) —
		// the raw remainder feeds _ParseCommands verbatim: no '.'/'!' prefix is
		// stripped (TryExecuteCommand takes it as-is, so a prefixed command from
		// the console answers Invalid exactly like C++), and an unmatched command
		// always answers "Invalid command" + 'f' — the _ParseCommands permission
		// arm is bypassed because the console path re-sends the Invalid reply
		// unconditionally.
		cmd := msg[17:]
		if s.executeCommand(ctx, cmd) {
			if !s.addonCmdHadAck {
				s.sendAddonChannelAck()
			}
			if s.addonCmdFailed {
				s.sendAddonChannelFailed()
			} else {
				s.sendAddonChannelOK()
			}
		} else {
			s.sendAddonChannelSysMessage("Invalid command: " + cmd)
			s.sendAddonChannelFailed()
		}
		return true
	default:
		return false
	}
}

// isChatCommandAttempt mirrors the prefix gate of ChatHandler::ParseCommands
// (Chat.cpp:168-189): '.' or '!' prefix, at least two characters, the second
// character neither repeats the prefix (so ".."/"!!" stay chat text) nor is the
// command delimiter ' ' (so ". "/"! " stay chat text).
func isChatCommandAttempt(message string) bool {
	if len(message) < 2 {
		return false
	}
	prefix := message[0]
	if prefix != '.' && prefix != '!' {
		return false
	}
	return message[1] != prefix && message[1] != ' '
}

// commandNotFoundNotified mirrors the HasPermission gate in
// ChatHandler::_ParseCommands (Chat.cpp:157-159), with a security-level fallback
// when the auth store is unavailable (players never see the notice).
func (s *session) commandNotFoundNotified(ctx context.Context) bool {
	if s == nil {
		return false
	}
	if s.server == nil || s.server.AuthStore == nil || s.server.AuthStore.DB == nil {
		return s.security > 0
	}
	has, err := accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionCommandsNotifyCommandNotFoundError)
	if err != nil {
		return s.security > 0
	}
	return has
}

// addonCommandNotFoundNotified mirrors the HasPermission gate in
// ChatHandler::_ParseCommands (Chat.cpp:159), with a security-level fallback
// when the auth store is unavailable (players never see the notice).
func (s *session) addonCommandNotFoundNotified(ctx context.Context) bool {
	return s.commandNotFoundNotified(ctx)
}

// sendAddonChannelReply mirrors AddonChannelCommandHandler::Send
// (Chat.cpp:902-907): a CHAT_MSG_WHISPER/LANG_ADDON packet from the player to
// themselves.
func (s *session) sendAddonChannelReply(body string) {
	if s == nil || s.server == nil || s.player == nil {
		return
	}
	s.server.broadcastChat(s, s, chatWhisper, languageAddon, body, "", 0)
}

// sendAddonChannelAck mirrors AddonChannelCommandHandler::SendAck
// (Chat.cpp:909-917): "TrinityCore\ta" + the 4 echo bytes.
func (s *session) sendAddonChannelAck() {
	s.sendAddonChannelReply("TrinityCore\ta" + string(s.addonCmdEcho[:]))
	s.addonCmdHadAck = true
}

// sendAddonChannelOK mirrors AddonChannelCommandHandler::SendOK (Chat.cpp:919-926).
func (s *session) sendAddonChannelOK() {
	s.sendAddonChannelReply("TrinityCore\to" + string(s.addonCmdEcho[:]))
}

// sendAddonChannelFailed mirrors AddonChannelCommandHandler::SendFailed
// (Chat.cpp:928-936).
func (s *session) sendAddonChannelFailed() {
	s.sendAddonChannelReply("TrinityCore\tf" + string(s.addonCmdEcho[:]))
}

// sendAddonChannelSysMessage mirrors AddonChannelCommandHandler::SendSysMessage
// (Chat.cpp:938-957): ack first if none was sent, escape '|' as '||', split on
// newlines, and send each line as "TrinityCore\tm" + echo + line.
func (s *session) sendAddonChannelSysMessage(msg string) {
	if !s.addonCmdHadAck {
		s.sendAddonChannelAck()
	}
	body := strings.ReplaceAll(msg, "|", "||")
	for _, line := range strings.Split(body, "\n") {
		s.sendAddonChannelReply("TrinityCore\tm" + string(s.addonCmdEcho[:]) + line)
	}
}

// toggleChatAFK mirrors the CHAT_MSG_AFK arm of WorldSession::HandleMessagechatOpcode
// (ChatHandler.cpp:575-601): when already AFK, an empty message removes AFK and a
// non-empty one updates the auto-reply message; when not AFK, the auto-reply is set
// (defaulting to the trinity_string 710 text) and any DND flag is cleared first.
func (s *session) toggleChatAFK(ctx context.Context, message string) {
	if s.player == nil {
		return
	}
	if s.player.PlayerFlags&playerFlagAFK != 0 {
		if message == "" {
			s.setPlayerAFK(false)
		} else {
			s.autoReplyMsg = message
		}
		return
	}
	if message == "" {
		s.autoReplyMsg = autoReplyAFKDefault
	} else {
		s.autoReplyMsg = message
	}
	if s.player.PlayerFlags&playerFlagDND != 0 {
		s.setPlayerDND(false)
	}
	s.setPlayerAFK(true)
	// Player::ToggleAFK (Player.cpp:1641-1644): going AFK inside a live
	// battleground (non-arena, non-GM) leaves it at once:
	// InBattleground() && !InArena(). InArena is the live arena roster
	// (inArena) — a player inside an arena who also holds a non-arena
	// queue entry stays, where the old slot-only test left them. The
	// non-arena slot test stays as the "in a live non-arena BG" leg: a
	// GM who .appeared into an arena holds the id with no roster and
	// no slot, and C++ keeps them (GetBattleground() resolves), so the
	// roster exemption alone must not become a leave. A merely queued
	// player keeps their invite: the invite carries no instance id
	// (GetBattleground() null, Player.cpp:23546). The funnel runs the
	// deserter arms for an InProgress slot, matching LeaveBattleground.
	if !sessionIsGameMaster(s) && s.bgData.InstanceID != 0 && !s.inArena() {
		for i := range s.bgQueues {
			if e := &s.bgQueues[i]; e.Active && !e.IsArena {
				s.handleLeaveBattlefield(ctx, nil, false, false)
				break
			}
		}
	}
}

// toggleChatDND mirrors the CHAT_MSG_DND arm of WorldSession::HandleMessagechatOpcode
// (ChatHandler.cpp:603-625): symmetric to toggleChatAFK with the trinity_string
// 709 default and no combat gate.
func (s *session) toggleChatDND(message string) {
	if s.player == nil {
		return
	}
	if s.player.PlayerFlags&playerFlagDND != 0 {
		if message == "" {
			s.setPlayerDND(false)
		} else {
			s.autoReplyMsg = message
		}
		return
	}
	if message == "" {
		s.autoReplyMsg = autoReplyDNDDefault
	} else {
		s.autoReplyMsg = message
	}
	if s.player.PlayerFlags&playerFlagAFK != 0 {
		s.setPlayerAFK(false)
	}
	s.setPlayerDND(true)
}

// setPlayerAFK mirrors the flag half of Player::ToggleAFK
// (Player.cpp:1628-1635): toggles the PLAYER_FLAGS_AFK bit and pushes the
// update to the client. The battleground-leave half (Player.cpp:1641-1644)
// lives in toggleChatAFK, the only ON transition, not here: the WG
// accept path clears AFK on join and must not leave the war.
func (s *session) setPlayerAFK(on bool) {
	if s.player == nil {
		return
	}
	if on {
		s.player.PlayerFlags |= playerFlagAFK
	} else {
		s.player.PlayerFlags &^= playerFlagAFK
	}
	s.sendPlayerUpdate()
}

// setPlayerDND mirrors Player::ToggleDND (Player.cpp:1637-1640).
func (s *session) setPlayerDND(on bool) {
	if s.player == nil {
		return
	}
	if on {
		s.player.PlayerFlags |= playerFlagDND
	} else {
		s.player.PlayerFlags &^= playerFlagDND
	}
	s.sendPlayerUpdate()
}

// announceChatAutoReply mirrors the AFK/DND auto-reply announcement at the end
// of Player::Whisper (Player.cpp:21050-21054): the target's auto-reply message
// is sent to the whispering player as a system chat message (CHAT_MSG_SYSTEM),
// not a notification.
func (s *session) announceChatAutoReply(target *session) {
	if s == nil || target == nil || target.player == nil {
		return
	}
	if target.player.PlayerFlags&playerFlagAFK != 0 {
		// LANG_PLAYER_AFK (708).
		s.sendSysMessage(fmt.Sprintf("%s is AFK: %s", target.player.Name, target.autoReplyMsg))
	} else if target.player.PlayerFlags&playerFlagDND != 0 {
		// LANG_PLAYER_DND (707).
		s.sendSysMessage(fmt.Sprintf("%s is DND: %s", target.player.Name, target.autoReplyMsg))
	}
}

func addonChatType(typeID uint32) bool {
	switch uint8(typeID) {
	case chatParty, chatRaid, chatGuild, chatWhisper, chatBattleground:
		return true
	default:
		return false
	}
}

func chatGMMode(s *session) bool {
	return s != nil && s.player != nil && s.player.ExtraFlags&playerExtraGMOn != 0
}

// acceptsWhispers mirrors Player::isAcceptWhispers (Player.h:957): the
// playerExtraAcceptWhispers bit (0x0004), persisted in characters.extra_flags.
func (s *session) acceptsWhispers() bool {
	return s != nil && s.player != nil && s.player.ExtraFlags&playerExtraAcceptWhispers != 0
}

// isGameMasterAcceptingWhispers mirrors Player::IsGameMasterAcceptingWhispers
// (Player.h:960).
func (s *session) isGameMasterAcceptingWhispers() bool {
	return chatGMMode(s) && s.acceptsWhispers()
}

// inWhisperWhiteList mirrors Player::IsInWhisperWhiteList (Player.cpp:26826).
func (s *session) inWhisperWhiteList(guid uint64) bool {
	if s == nil || s.whisperWhiteList == nil {
		return false
	}
	_, ok := s.whisperWhiteList[guid]
	return ok
}

// addWhisperWhiteList mirrors Player::AddWhisperWhiteList (Player.h:2162).
func (s *session) addWhisperWhiteList(guid uint64) {
	if s == nil {
		return
	}
	if s.whisperWhiteList == nil {
		s.whisperWhiteList = make(map[uint64]struct{})
	}
	s.whisperWhiteList[guid] = struct{}{}
}

// removeWhisperWhiteList mirrors Player::RemoveFromWhisperWhiteList
// (Player.h:2164).
func (s *session) removeWhisperWhiteList(guid uint64) {
	if s == nil || s.whisperWhiteList == nil {
		return
	}
	delete(s.whisperWhiteList, guid)
}

func languageSkill(language uint32) (uint16, bool) {
	switch language {
	case 1:
		return 109, true
	case 2:
		return 113, true
	case 3:
		return 115, true
	case 6:
		return 111, true
	case 7:
		return 98, true
	case 8:
		return 139, true
	case 9:
		return 140, true
	case 10:
		return 137, true
	case 11:
		return 138, true
	case 12:
		return 141, true
	case 13:
		return 313, true
	case 14:
		return 315, true
	case 33:
		return 673, true
	case 35:
		return 759, true
	case 36, 37, 38:
		return 0, true
	default:
		return 0, false
	}
}

func (s *session) hasLanguageSkill(skill uint16) bool {
	for _, value := range s.player.Skills {
		if value.Skill == skill {
			return true
		}
	}
	return false
}

func (s *session) hasLanguageAura(language uint32) bool {
	if s == nil {
		return false
	}
	s.castMu.Lock()
	spellIDs := make([]uint32, 0, len(s.auras))
	for spellID := range s.auras {
		spellIDs = append(spellIDs, spellID)
	}
	for _, aura := range s.activeAuras {
		if aura != nil && aura.AuraType == 244 && uint32(aura.MiscValue) == language {
			s.castMu.Unlock()
			return true
		}
	}
	s.castMu.Unlock()
	if s.server == nil || s.server.Data == nil {
		return false
	}
	for _, spellID := range spellIDs {
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		for _, effect := range spell.Effects {
			if effect.Aura == 244 && uint32(effect.MiscValue) == language {
				return true
			}
		}
	}
	return false
}

func (s *session) chatLanguageModifier() (uint32, bool) {
	if s == nil {
		return 0, false
	}
	s.castMu.Lock()
	spellIDs := make([]uint32, 0, len(s.auras))
	for spellID := range s.auras {
		spellIDs = append(spellIDs, spellID)
	}
	for _, aura := range s.activeAuras {
		if aura != nil && aura.AuraType == 75 {
			language := uint32(aura.MiscValue)
			s.castMu.Unlock()
			return language, true
		}
	}
	s.castMu.Unlock()
	if s.server == nil || s.server.Data == nil {
		return 0, false
	}
	for _, spellID := range spellIDs {
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		for _, effect := range spell.Effects {
			if effect.Aura == 75 {
				return uint32(effect.MiscValue), true
			}
		}
	}
	return 0, false
}

// skipChatSpamCheck mirrors the HasPermission gate in Player::UpdateSpeakTime
// (Player.cpp:20513-20515). C++ keys the exemption on the RBAC permission
// alone — there is no .gm-on carve-out — so an unavailable auth store or a
// failed permission lookup exempts nobody; a security-level fallback here
// would flood-exempt GM accounts C++ flood-checks.
func (s *session) skipChatSpamCheck(ctx context.Context) bool {
	if s == nil {
		return false
	}
	if s.server == nil || s.server.AuthStore == nil || s.server.AuthStore.DB == nil {
		return false
	}
	has, err := accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionSkipCheckChatSpam)
	if err != nil {
		return false
	}
	return has
}

func (s *session) updateSpeakTime(ctx context.Context) {
	if s.skipChatSpamCheck(ctx) || s.server == nil {
		return
	}
	now := time.Now().Unix()
	if s.speakTime > now {
		if s.server.Config.ChatFloodMessageCount == 0 {
			return
		}
		s.speakCount++
		if s.speakCount >= s.server.Config.ChatFloodMessageCount {
			newMute := now + int64(s.server.Config.ChatFloodMuteTime)
			if s.muteTime < newMute {
				s.muteTime = newMute
			}
			s.speakCount = 0
			s.debug("chat flood mute applied", "account", s.accountName, "mute_until", s.muteTime)
		}
	} else {
		s.speakCount = 1
	}
	s.speakTime = now + int64(s.server.Config.ChatFloodMessageDelay)
}

// collapseChatSpaces mirrors the CONFIG_CHAT_FAKE_MESSAGE_PREVENTING arm in
// WorldSession::HandleMessagechatOpcode (ChatHandler.cpp:268-271): when set,
// std::unique collapses every run of spaces in the delivered message into one.
func collapseChatSpaces(s string) string {
	if strings.Index(s, "  ") < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			if prevSpace {
				continue
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func (s *session) guildChatSpeakAllowed(officer bool) bool {
	if s == nil || s.player == nil || s.player.GuildID == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return s != nil && s.player != nil && s.player.GuildID != 0
	}
	var rights int64
	if err := s.server.CharactersStore.DB.QueryRowContext(context.Background(), `SELECT COALESCE(gr.rights, 0)
		FROM guild_member gm LEFT JOIN guild_rank gr ON gr.guildid = gm.guildid AND gr.rid = gm.rank
		WHERE gm.guildid = ? AND gm.guid = ? LIMIT 1`, s.player.GuildID, s.playerGUID).Scan(&rights); err != nil {
		return false
	}
	required := int64(0x02)
	if officer {
		required = 0x08
	}
	return rights&required == required
}

func (s *Server) guildChatListenAllowed(target *session, officer bool) bool {
	if target == nil || target.player == nil || target.player.GuildID == 0 || s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return target != nil && target.player != nil && target.player.GuildID != 0
	}
	var rights int64
	if err := s.CharactersStore.DB.QueryRowContext(context.Background(), `SELECT COALESCE(gr.rights, 0)
		FROM guild_member gm LEFT JOIN guild_rank gr ON gr.guildid = gm.guildid AND gr.rid = gm.rank
		WHERE gm.guildid = ? AND gm.guid = ? LIMIT 1`, target.player.GuildID, target.playerGUID).Scan(&rights); err != nil {
		return false
	}
	required := int64(0x01)
	if officer {
		required = 0x04
	}
	return rights&required == required
}

// resolveGroupChat mirrors the group-resolution gates of the
// CHAT_MSG_PARTY/PARTY_LEADER/RAID/RAID_LEADER/RAID_WARNING arms of
// WorldSession::HandleMessagechatOpcode (ChatHandler.cpp:395-528) and returns
// the group the message is routed to. Non-group chat types always pass with no
// target. The party/party-leader/raid/raid-leader arms resolve
// Player::GetOriginalGroup() first: when the sender is in a battleground the
// message goes to the pre-BG group with none of the BG/raid-type exclusions
// (the leader check still applies for PARTY_LEADER on that path; the
// RAID_LEADER arm only checks it on the fallback path — ChatHandler.cpp:483).
// RAID_WARNING and the BATTLEGROUND arms resolve the current group only.
func (s *session) resolveGroupChat(chatType uint8) (allowed bool, targetGroupID uint64) {
	switch chatType {
	case chatParty, chatPartyLeader, chatRaid, chatRaidLeader, chatRaidWarning, chatBattleground, chatBattleLeader:
	default:
		return true, 0
	}
	if s == nil || s.server == nil {
		return false, 0
	}
	// Reference: Group::isBGGroup (Group.cpp:2466) keys on the m_bgGroup
	// back-pointer — set by SetBattlegroundGroup from
	// Battleground::SetBgRaid — not on the GROUPTYPE_BG bit, which the
	// formation path never assigns.
	switch chatType {
	case chatParty, chatPartyLeader:
		// C++ (ChatHandler.cpp:395-408): the original group takes precedence;
		// only the fallback through the current group applies the
		// battleground exclusion.
		if s.originalGroupID != 0 {
			original := s.server.findGroupByID(s.originalGroupID)
			if original == nil {
				return false, 0
			}
			return chatType != chatPartyLeader || original.isLeader(s.playerGUID), s.originalGroupID
		}
		if s.groupID == 0 {
			return false, 0
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil || group.isBGGroup() {
			return false, 0
		}
		return chatType != chatPartyLeader || group.isLeader(s.playerGUID), s.groupID
	case chatRaid, chatRaidLeader:
		// C++ (ChatHandler.cpp:440-491): same original-group precedence; the
		// fallback requires a non-BG raid group, and RAID_LEADER adds the
		// leader check only on the fallback path.
		if s.originalGroupID != 0 {
			if original := s.server.findGroupByID(s.originalGroupID); original != nil {
				return true, s.originalGroupID
			}
			return false, 0
		}
		if s.groupID == 0 {
			return false, 0
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil || group.isBGGroup() || !group.IsRaid {
			return false, 0
		}
		return chatType != chatRaidLeader || group.isLeader(s.playerGUID), s.groupID
	case chatRaidWarning:
		// C++ (ChatHandler.cpp:493-511): resolves GetGroup() only — no
		// original-group arm; the group must be a raid group (or
		// CONFIG_CHAT_PARTY_RAID_WARNINGS), never a battleground group, and
		// the sender must be leader or assistant.
		if s.groupID == 0 {
			return false, 0
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil || group.isBGGroup() || !(group.IsRaid || s.server.Config.ChatPartyRaidWarnings) {
			return false, 0
		}
		return group.isLeaderOrAssistant(s.playerGUID), s.groupID
	case chatBattleground:
		// Reference: the CHAT_MSG_BATTLEGROUND arm (ChatHandler.cpp:512-529)
		// — "battleground raid is always in Player->GetGroup(), never in
		// GetOriginalGroup()": the sender's current group must be a
		// battleground group.
		if s.groupID == 0 {
			return false, 0
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil {
			return false, 0
		}
		return group.isBGGroup(), s.groupID
	case chatBattleLeader:
		// Reference: the CHAT_MSG_BATTLEGROUND_LEADER arm
		// (ChatHandler.cpp:530-551) adds the group-leader gate.
		if s.groupID == 0 {
			return false, 0
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil || !group.isBGGroup() {
			return false, 0
		}
		return group.isLeader(s.playerGUID), s.groupID
	}
	return false, 0
}

func (s *Server) chatIgnoredBy(targetGUID, sourceGUID uint64) bool {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return false
	}
	var flags int64
	if err := s.CharactersStore.DB.QueryRowContext(context.Background(), "SELECT flags FROM character_social WHERE guid = ? AND friend = ? LIMIT 1", targetGUID, sourceGUID).Scan(&flags); err != nil {
		return false
	}
	return uint64(flags)&uint64(socialFlagIgnored) != 0
}

func luaCancelled(values []any) bool {
	for _, value := range values {
		if cancelled, ok := value.(bool); ok && !cancelled {
			return true
		}
	}
	return false
}

func (s *Server) findSessionByName(name string) *session {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for value := range s.sessions {
		if value.worldReady.Load() && value.player != nil && strings.EqualFold(value.player.Name, name) {
			return value
		}
	}
	return nil
}

func (s *Server) findSessionByGUID(guid uint64) *session {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for value := range s.sessions {
		if value.worldReady.Load() && value.player != nil && value.player.GUID == guid {
			return value
		}
	}
	return nil
}

// findSessionByPetGUID mirrors the C++ EffectLearnSpell/EffectLearnPetSpell
// pet arms (SpellEffects.cpp:2411-2415, 3119-3127): the teach arm applies to
// ANY pet unit target — Unit::ToPet is not owner-gated — so a pet owned by
// another online player resolves to that owner's session and teaches through
// the owner's pet path (Pet::learnSpell + SavePetToDB + PetSpellInitialize).
func (s *Server) findSessionByPetGUID(petGUID uint64) *session {
	if petGUID>>48 != 0xF140 {
		return nil
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for value := range s.sessions {
		if value.worldReady.Load() && value.player != nil && value.player.PetGUID == petGUID {
			return value
		}
	}
	return nil
}

func (s *Server) broadcastChat(source, receiver *session, chatType uint8, language uint32, message, channel string, chatGroupID uint64) {
	if source == nil || source.player == nil {
		return
	}
	// Reference: Guild::BroadcastToGuild (Guild.cpp:2138) — guild and officer
	// chat always go out in LANG_UNIVERSAL unless they are addon messages; the
	// sender's typed language never reaches the wire. The chat hook still sees
	// the typed language (it fires before this point in handleMessageChat).
	if (chatType == chatGuild || chatType == chatOfficer) && language != languageAddon {
		language = languageUniversal
	}
	// Reference: Channel::Say (Channel.cpp:684-686) — with
	// AllowTwoSide.Interaction.Channel on, channel messages go out in
	// LANG_UNIVERSAL (no addon exception in the C++ arm).
	if chatType == chatChannel && s.Config.AllowTwoSideInteractionChannel {
		language = languageUniversal
	}
	// Party/raid chat is group-scoped (ChatHandler.cpp:395-528); the group was
	// resolved by resolveGroupChat (original-group-first for party/raid), so
	// the per-target filter below uses the resolved group, not the session's
	// current (possibly battleground) group.
	var chatGroup *groupState
	if chatType == chatParty || chatType == chatPartyLeader || chatType == chatRaid || chatType == chatRaidLeader || chatType == chatRaidWarning || chatType == chatBattleground || chatType == chatBattleLeader {
		chatGroup = s.findGroupByID(chatGroupID)
	}
	// Reference: the CHAT_MSG_PARTY/PARTY_LEADER arm calls
	// group->BroadcastPacket(&data, false, group->GetMemberGroup(senderGUID)),
	// so party chat reaches only the sender's own subgroup (a 5-man party is
	// all subgroup 0, so delivery there is unchanged).
	var senderSubGroup uint8
	senderSubGroupKnown := false
	if chatGroup != nil && (chatType == chatParty || chatType == chatPartyLeader) {
		senderSubGroup, senderSubGroupKnown = chatGroup.memberSubGroup(source.playerGUID)
	}
	s.sessionsMu.RLock()
	targets := make([]*session, 0, len(s.sessions))
	channelTargets := s.channelMembers(source, channel)
	for value := range s.sessions {
		if !value.authed || !value.worldReady.Load() || value.player == nil {
			continue
		}
		if receiver != nil {
			if language == languageAddon {
				if value != receiver {
					continue
				}
			} else if value != source && value != receiver {
				continue
			}
		} else if chatType == chatChannel {
			if _, ok := channelTargets[value]; !ok {
				continue
			}
			// Reference: Channel::Say (Channel.cpp) - SendToAll skips
			// listeners that ignored the speaker unless the speaker is a
			// channel moderator.
			if value != source && !s.isChannelModerator(source, channel) && s.chatIgnoredBy(value.playerGUID, source.playerGUID) {
				continue
			}
		} else if chatType == chatSay || chatType == chatYell || chatType == chatEmote {
			// Reference: Player::Say/Yell/TextEmote (Player.cpp:20975-21019) —
			// SendMessageToSetInRange with CONFIG_LISTEN_RANGE_SAY/YELL/TEXTEMOTE.
			if value.player.Map != source.player.Map || value.player.InstanceID != source.player.InstanceID {
				continue
			}
			// MessageDistDeliverer phase leg (GridNotifiers.cpp:258):
			// a disjoint-phase listener never receives the packet.
			if source.currentPlayerPhaseMask()&value.currentPlayerPhaseMask() == 0 {
				continue
			}
			var listenRange float64
			switch chatType {
			case chatSay:
				listenRange = s.Config.ChatListenRangeSay
			case chatYell:
				listenRange = s.Config.ChatListenRangeYell
			default:
				listenRange = s.Config.ChatListenRangeTextEmote
			}
			// Deliverer distance is 2D (GetExactDist2dSq,
			// GridNotifiers.cpp:261).
			if listenRange > 0 && distance2D(source.player.X, source.player.Y, value.player.X, value.player.Y) > listenRange {
				continue
			}
			// Reference: Player::TextEmote passes ownTeamOnly =
			// !HasPermission(RBAC_PERM_TWO_SIDE_INTERACTION_CHAT), and
			// the deliverer team is the source's GetTeam() (m_team), so
			// a SetFactionForRace override flips it.
			if chatType == chatEmote && !source.twoSideChat && effectiveTeamFor(value.player) != effectiveTeamFor(source.player) {
				continue
			}
		} else if chatType == chatParty || chatType == chatPartyLeader {
			// C++ (ChatHandler.cpp:395-408): party chat broadcasts through the
			// resolved group object, whose member list still holds players
			// stashed into a battleground raid (setBGGroupStash only swaps
			// the session's current group) — filtering on the session's
			// current groupID dropped every in-BG member, including the
			// sender's own echo.
			if chatGroup == nil {
				continue
			}
			if _, ok := chatGroup.memberSubGroup(value.playerGUID); !ok {
				continue
			}
			if senderSubGroupKnown {
				if sub, ok := chatGroup.memberSubGroup(value.playerGUID); !ok || sub != senderSubGroup {
					continue
				}
			}
		} else if chatType == chatRaid || chatType == chatRaidLeader || chatType == chatRaidWarning {
			// Reference: the CHAT_MSG_RAID/RAID_LEADER/RAID_WARNING arms
			// broadcast to the group only (ChatHandler.cpp:470-528) — the
			// raid-group / leader / assistant gates already ran in
			// resolveGroupChat before broadcast.
			if chatGroup == nil {
				continue
			}
			if _, ok := chatGroup.memberSubGroup(value.playerGUID); !ok {
				continue
			}
		} else if chatType == chatBattleground || chatType == chatBattleLeader {
			// Reference: the CHAT_MSG_BATTLEGROUND/BATTLEGROUND_LEADER arms
			// (ChatHandler.cpp:517-551) broadcast to the whole group with no
			// subgroup restriction; the BG-group / leader gates already ran
			// in resolveGroupChat before broadcast.
			if chatGroup == nil {
				continue
			}
			if _, ok := chatGroup.memberSubGroup(value.playerGUID); !ok {
				continue
			}
		} else if chatType == chatGuild || chatType == chatOfficer {
			if source.player.GuildID == 0 || value.player.GuildID != source.player.GuildID {
				continue
			}
			if !s.guildChatListenAllowed(value, chatType == chatOfficer) {
				continue
			}
			if s.chatIgnoredBy(value.playerGUID, source.playerGUID) {
				continue
			}
		} else if value.player.Map != source.player.Map {
			continue
		}
		targets = append(targets, value)
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		receiverGUID := uint64(0)
		switch chatType {
		case chatSay, chatYell, chatEmote, chatChannel:
			receiverGUID = source.playerGUID
		}
		outType, senderGUID := chatType, source.playerGUID
		if receiver != nil {
			if target == receiver {
				receiverGUID = source.playerGUID
			} else {
				outType, senderGUID, receiverGUID = chatWhisperInform, receiver.playerGUID, receiver.playerGUID
			}
		}
		// Reference: ChatHandler.cpp:271-297 — the WorldObject* overload
		// derives tag, SMSG_GM_MESSAGECHAT opcode, and sender name from its
		// sender argument; Player::Whisper (Player.cpp:21040) passes the
		// TARGET for CHAT_MSG_WHISPER_INFORM, so the echo's GM fields come
		// from the receiver, not from the source.
		fieldSource := source
		if receiver != nil && target != receiver {
			fieldSource = receiver
		}
		tag := fieldSource.chatTag()
		isGM := fieldSource.gmMessage
		opcode := uint16(protocol.OpcodeSMSG_MESSAGECHAT)
		senderName := ""
		if isGM && fieldSource.player != nil {
			opcode = uint16(protocol.OpcodeSMSG_GM_MESSAGECHAT)
			senderName = fieldSource.player.Name
		}
		payload := protocol.BuildChatMessageWithOptions(outType, language, senderGUID, receiverGUID, message, channel, isGM, senderName, tag)
		if err := target.write(opcode, payload, true); err != nil {
			target.debug("chat delivery failed", "account", target.accountName, "error", err)
		}
	}
	// Reference: Player::Whisper (Player.cpp:21035-21041) — the
	// CHAT_MSG_WHISPER_INFORM echo is sent to the sender unconditionally
	// (except for addon messages); when whispering yourself the target
	// loop above only delivers the CHAT_MSG_WHISPER packet, so the inform
	// is sent here to match.
	if chatType == chatWhisper && language != languageAddon && receiver != nil && receiver == source {
		op := uint16(protocol.OpcodeSMSG_MESSAGECHAT)
		senderName := ""
		if source.gmMessage && source.player != nil {
			op = uint16(protocol.OpcodeSMSG_GM_MESSAGECHAT)
			senderName = source.player.Name
		}
		payload := protocol.BuildChatMessageWithOptions(chatWhisperInform, language, source.playerGUID, source.playerGUID, message, channel, source.gmMessage, senderName, source.chatTag())
		_ = source.write(op, payload, true)
	}
}

func (s *session) chatTag() uint8 {
	if s.player == nil {
		return 0
	}
	// Reference: Player::GetChatTag (Player.cpp:1642-1654) — CHAT_TAG_GM (0x04)
	// is stamped only when isGMChat() (PLAYER_EXTRA_GM_CHAT, the `.gm chat`
	// toggle), never for a merely visible GM (`.gm on` / PLAYER_FLAGS_GM).
	// CHAT_TAG_DEV (0x10) is stamped when IsDeveloper() holds
	// (PLAYER_FLAGS_DEVELOPER, 0x8000, Player.h:955).
	var tag uint8
	if s.player.ExtraFlags&playerExtraGMChat != 0 || s.gmChat {
		tag |= 0x04
	}
	if s.player.PlayerFlags&playerFlagDND != 0 {
		tag |= 0x02
	}
	if s.player.PlayerFlags&playerFlagAFK != 0 {
		tag |= 0x01
	}
	if s.player.PlayerFlags&playerFlagDeveloper != 0 {
		tag |= 0x10
	}
	return tag
}

// sendChatPlayerNotFound mirrors WorldSession::SendPlayerNotFoundNotice
// (ChatHandler.cpp:768): SMSG_CHAT_PLAYER_NOT_FOUND carrying the name.
func (s *session) sendChatPlayerNotFound(name string) {
	buf := protocol.NewBuffer(len(name) + 1)
	buf.WriteCString(name)
	_ = s.write(uint16(protocol.OpcodeSMSG_CHAT_PLAYER_NOT_FOUND), buf.Bytes(), true)
}

// sendChatWrongFaction mirrors WorldSession::SendWrongFactionNotice
// (ChatHandler.cpp:781): empty SMSG_CHAT_WRONG_FACTION.
func (s *session) sendChatWrongFaction() {
	_ = s.write(uint16(protocol.OpcodeSMSG_CHAT_WRONG_FACTION), []byte{}, true)
}

// handleChatIgnored processes CMSG_CHAT_IGNORED (0x225).
// Reference: WorldSession::HandleChatIgnoredOpcode (ChatHandler.cpp:745).
func (s *session) handleChatIgnored(payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	b := protocol.NewReader(payload)
	targetGUID, err := b.ReadU64()
	if err != nil {
		return true
	}
	_, err = b.ReadU8() // unk (spam reporting flag in reference)
	if err != nil {
		return true
	}
	targetSess := s.server.findSessionByGUID(targetGUID)
	if targetSess == nil || !targetSess.worldReady.Load() || targetSess.player == nil {
		return true
	}
	opcode := uint16(protocol.OpcodeSMSG_MESSAGECHAT)
	senderName := ""
	if s.gmMessage {
		opcode = uint16(protocol.OpcodeSMSG_GM_MESSAGECHAT)
		senderName = s.player.Name
	}
	msg := protocol.BuildChatMessageWithOptions(chatIgnored, languageUniversal, s.playerGUID, s.playerGUID, s.player.Name, "", s.gmMessage, senderName, s.chatTag())
	_ = targetSess.write(opcode, msg, true)
	return true
}
