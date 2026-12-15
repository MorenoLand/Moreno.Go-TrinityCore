package protocol

func BuildChatMessage(chatType uint8, language uint32, senderGUID, receiverGUID uint64, message, channel string) []byte {
	return BuildChatMessageWithOptions(chatType, language, senderGUID, receiverGUID, message, channel, false, "", 0)
}

func BuildChatMessageWithOptions(chatType uint8, language uint32, senderGUID, receiverGUID uint64, message, channel string, gmMessage bool, senderName string, chatTag uint8) []byte {
	packet := NewBuffer(48 + len(message) + len(channel))
	packet.WriteU8(chatType)
	packet.WriteU32(language)
	packet.WriteU64(senderGUID)
	packet.WriteU32(0)
	if gmMessage {
		packet.WriteU32(uint32(len(senderName) + 1))
		packet.WriteCString(senderName)
	}
	if chatType == 0x11 {
		packet.WriteCString(channel)
	}
	packet.WriteU64(receiverGUID)
	packet.WriteU32(uint32(len(message) + 1))
	packet.WriteCString(message)
	packet.WriteU8(chatTag)
	return packet.Bytes()
}

func BuildSystemChatMessage(message string) []byte {
	return BuildChatMessage(0, 0, 0, 0, message, "")
}

// BuildAchievementChatMessage builds an SMSG_MESSAGECHAT payload for
// CHAT_MSG_ACHIEVEMENT (0x30) / CHAT_MSG_GUILD_ACHIEVEMENT (0x31).
// Reference: TrinityCore Chat.cpp:203-265 — the achievement arms write the
// receiver GUID (0) with no sender name, then the message, chat tag, and
// the trailing achievement id the client renders as the achievement link.
func BuildAchievementChatMessage(chatType uint8, language uint32, senderGUID uint64, message string, chatTag uint8, achievementID uint32) []byte {
	packet := NewBuffer(48 + len(message))
	packet.WriteU8(chatType)
	packet.WriteU32(language)
	packet.WriteU64(senderGUID)
	packet.WriteU32(0)
	packet.WriteU64(0)
	packet.WriteU32(uint32(len(message) + 1))
	packet.WriteCString(message)
	packet.WriteU8(chatTag)
	packet.WriteU32(achievementID)
	return packet.Bytes()
}

// BuildChatServerMessage builds an SMSG_CHAT_SERVER_MESSAGE payload:
// int32 MessageID followed by the string parameter, mirroring
// WorldPackets::Chat::ChatServerMessage::Write (ChatPackets.cpp:33-39).
// World::SendServerMessage (World.cpp:3074) only fills StringParam when
// MessageID <= SERVER_MSG_STRING (World.h:45-52; SERVER_MSG_STRING = 3).
func BuildChatServerMessage(messageID int32, stringParam string) []byte {
	packet := NewBuffer(4 + len(stringParam) + 1)
	packet.WriteI32(messageID)
	packet.WriteCString(stringParam)
	return packet.Bytes()
}

// BuildAreaTriggerMessage builds an SMSG_AREA_TRIGGER_MESSAGE payload:
// uint32 length (strlen+1) followed by the NUL-terminated text, mirroring
// WorldSession::SendAreaTriggerMessage (MiscHandler.cpp:628).
func BuildAreaTriggerMessage(message string) []byte {
	packet := NewBuffer(4 + len(message) + 1)
	packet.WriteU32(uint32(len(message) + 1))
	packet.WriteCString(message)
	return packet.Bytes()
}

// BuildMonsterChatMessage builds an SMSG_MESSAGECHAT payload for monster speech
// (say, yell, whisper, emote, boss emote).
// Reference: TrinityCore Chat.cpp:203-220.
func BuildMonsterChatMessage(chatType uint8, language uint32, senderGUID uint64, senderName, message string) []byte {
	return BuildMonsterChatMessageTo(chatType, language, senderGUID, senderName, 0, "", false, message)
}

// BuildMonsterChatMessageTo is BuildMonsterChatMessage with the
// ChatHandler::BuildChatPacket monster-arm receiver leg (Chat.cpp:
// 203-220): the receiver GUID always rides the packet, and the
// receiver name (length+1 + cstring) follows it only when the receiver
// is neither a player nor a pet — the caller resolves that rule into
// writeReceiverName (an empty creature name still writes the field).
func BuildMonsterChatMessageTo(chatType uint8, language uint32, senderGUID uint64, senderName string, receiverGUID uint64, receiverName string, writeReceiverName bool, message string) []byte {
	packet := NewBuffer(48 + len(senderName) + len(receiverName) + len(message))
	packet.WriteU8(chatType)
	packet.WriteU32(language)
	packet.WriteU64(senderGUID)
	packet.WriteU32(0)
	packet.WriteU32(uint32(len(senderName) + 1))
	packet.WriteCString(senderName)
	packet.WriteU64(receiverGUID)
	if writeReceiverName {
		packet.WriteU32(uint32(len(receiverName) + 1))
		packet.WriteCString(receiverName)
	}
	packet.WriteU32(uint32(len(message) + 1))
	packet.WriteCString(message)
	packet.WriteU8(0)
	return packet.Bytes()
}
