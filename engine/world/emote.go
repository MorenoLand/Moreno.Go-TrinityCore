package world

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

func (s *session) handleStandStateChange(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	reader := protocol.NewReader(payload)
	state, err := reader.ReadU32()
	// HandleStandStateChangeOpcode (MiscHandler.cpp:537-546): the gate is
	// STAND(0)/SIT(1)/SLEEP(3)/KNEEL(8) — not 0..3. SIT_CHAIR(2) is rejected
	// (chairs are set server-side) while KNEEL(8) is accepted.
	switch {
	case err != nil:
		return true
	case state == 0 || state == 1 || state == 3 || state == 8:
	default:
		return true
	}
	s.player.StandState = uint8(state)
	// Reference: Unit::SetStandState (Unit.cpp:10557-10569). A stand
	// state (Unit::IsStandState, Unit.cpp:10551-10555 — of the four
	// client-sendable states only STAND counts) breaks auras flagged
	// AURA_INTERRUPT_FLAG_NOT_SEATED (food/drink).
	if unitIsStandState(uint8(state)) {
		s.removeAurasWithInterruptFlags(auraInterruptFlagNotSeated)
	}
	// SetByteValue(UNIT_FIELD_BYTES_1, UNIT_BYTES_1_OFFSET_STAND_STATE, state)
	// touches only the stand-state byte; the stand flags in byte 2 are
	// preserved. C++ sends SMSG_STANDSTATE_UPDATE directly to the player
	// (Unit.cpp:10564-10568); the byte value reaches other clients through
	// the normal values-update flow.
	merged := uint32(state) | uint32(s.player.StandFlags)<<16
	buf := protocol.NewBuffer(1)
	buf.WriteU8(uint8(state))
	_ = s.write(uint16(protocol.OpcodeSMSG_STANDSTATE_UPDATE), buf.Bytes(), true)
	s.server.broadcastPlayerValuesUpdateFromSession(s, map[int]uint32{unitFieldBytes1: merged})
	s.debug("stand state changed", "account", s.accountName, "state", state)
	return true
}

// standPlayerUp is the player half of Unit::SetStandState(STAND)
// (Unit.cpp:10557-10569) gated on !IsStandState (Unit.cpp:10551-10555,
// so DEAD/SUBMERGED states are left alone): clears the stand byte,
// strips NOT_SEATED auras, sends SMSG_STANDSTATE_UPDATE to the player
// and the bytes1 values update to observers. Returns true when the
// player was stood up.
func (s *session) standPlayerUp() bool {
	if s == nil || s.player == nil || unitIsStandState(s.player.StandState) {
		return false
	}
	s.player.StandState = 0
	s.removeAurasWithInterruptFlags(auraInterruptFlagNotSeated)
	buf := protocol.NewBuffer(1)
	buf.WriteU8(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_STANDSTATE_UPDATE), buf.Bytes(), true)
	if s.server != nil {
		merged := uint32(s.player.StandFlags) << 16
		s.server.broadcastPlayerValuesUpdateFromSession(s, map[int]uint32{unitFieldBytes1: merged})
	}
	s.sendPlayerUpdate()
	return true
}

func (s *session) handleEmote(ctx context.Context, payload []byte) bool {
	// ChatHandler.cpp:644 (HandleEmoteOpcode): the gate is !IsAlive() ||
	// HasUnitState(UNIT_STATE_DIED) — a feign-deathing player has full
	// health, so the DIED-state twin (the feign-death aura) must ride
	// alongside the health gate.
	if !s.playerLoaded || s.player == nil || len(payload) < 4 || s.player.Health == 0 || s.hasAuraType(spellAuraFeignDeath) {
		return true
	}
	reader := protocol.NewReader(payload)
	emote, err := reader.ReadU32()
	// Reference: WorldSession::HandleEmoteOpcode (ChatHandler.cpp:631-637) —
	// the client hardcodes only EMOTE_ONESHOT_NONE (0) and EMOTE_ONESHOT_WAVE
	// (3); 17 is EMOTE_ONESHOT_KISS and is not a valid CMSG_EMOTE id.
	if err != nil || (emote != 0 && emote != 3) {
		return true
	}
	// C++ (ChatHandler.cpp:636-647): Eluna PLAYER_EVENT_ON_EMOTE (23) fires
	// from ScriptMgr::OnPlayerEmote before the native HandleEmoteCommand; the
	// hook is void (CallAllFunctions) and cannot cancel.
	s.triggerPlayerEvent(ctx, scripting.PlayerEventEmote, s.luaPlayer(), emote)
	packet := protocol.NewBuffer(12)
	packet.WriteU32(emote)
	packet.WriteU64(s.playerGUID)
	// Unit::HandleEmoteCommand (Unit.cpp:1610-1616) sends through
	// SendMessageToSet (Object.cpp:1808-1811), which limits delivery to
	// GetVisibilityRange — not the whole map+instance. The self leg goes out
	// directly (SendMessageToSet self=true); the set fan-out excludes the
	// source and applies the phase, seer and 3D-distance gates.
	_ = s.write(uint16(protocol.OpcodeSMSG_EMOTE), packet.Bytes(), true)
	s.server.broadcastToSetWithin(uint16(protocol.OpcodeSMSG_EMOTE), packet.Bytes(), s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s.server.visibilityRangeForMap(s.player.Map), s)
	s.debug("emote sent", "account", s.accountName, "emote", emote)
	return true
}

func (s *session) handleTextEmote(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.player.Health == 0 || len(payload) < 16 || s.server.Data == nil {
		return true
	}
	// C++ (ChatHandler.cpp:683-693): text emotes are muted like chat, with
	// the LANG_WAIT_BEFORE_SPEAKING notification (705, secsToTimeString
	// ShortText duration).
	if now := time.Now().Unix(); s.muteTime > now {
		s.sendNotification(fmt.Sprintf("You must wait %s before speaking again.", secsToTimeStringShort(uint64(s.muteTime-now))))
		s.debug("text emote rejected", "account", s.accountName, "reason", "account muted")
		return true
	}
	reader := protocol.NewReader(payload)
	textEmote, err := reader.ReadU32()
	if err != nil {
		return true
	}
	emoteNum, err := reader.ReadU32()
	if err != nil {
		return true
	}
	targetGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	// C++ (ChatHandler.cpp:699): Eluna PLAYER_EVENT_ON_TEXT_EMOTE (24) fires
	// from ScriptMgr::OnPlayerTextEmote right after the payload read, before
	// the EmotesText lookup; the hook is void (CallAllFunctions).
	s.triggerPlayerEvent(ctx, scripting.PlayerEventTextEmote, s.luaPlayer(), textEmote, emoteNum, targetGUID)
	file, err := s.server.Data.File("EmotesText")
	if err != nil {
		return true
	}
	entry, found := file.Find(textEmote)
	if !found {
		return true
	}
	// Reference: WorldSession::HandleTextEmoteOpcode (ChatHandler.cpp:736-738)
	// — the ACHIEVEMENT_CRITERIA_TYPE_DO_EMOTE update runs after the text
	// emote broadcast (it also runs only when the EmotesText lookup succeeds;
	// C++ returns early on an invalid text emote id before the criteria
	// update). The quantity stays 1: Go's additive progress model has no
	// SET-type analog, and the C++ quantity 0 is ignored there (C++ sets the
	// counter to 1 via miscValue1 != 0 in AchievementMgr.cpp).
	visualEmote, err := entry.Uint32(2)
	if err != nil {
		return true
	}
	// Reference: WorldSession::HandleTextEmoteOpcode (ChatHandler.cpp:700-719)
	// — the state emotes (SLEEP=12, SIT=13, KNEEL=68) and NONE=0 skip
	// HandleEmoteCommand entirely; the default arm skips the visual
	// SMSG_EMOTE for "dead" entities (feign death included, :719). The early
	// !IsAlive() gate (:683) passes a feign-deathing player (IsAlive stays
	// true), so the DIED-state arm is the live check here; the text-emote
	// broadcast below still goes out.
	sendVisual := false
	switch visualEmote {
	case 12, 13, 68:
	default:
		if !s.hasAuraType(spellAuraFeignDeath) {
			sendVisual = visualEmote != 0
		}
	}
	// Reference: ChatHandler.cpp:660-682 (EmoteChatBuilder) — the target
	// name is resolved per recipient with GetNameForLocaleIdx, so each
	// client sees the creature name in its own locale. The base name and
	// entry resolve once here; the per-recipient packet is built in the
	// broadcast loop below. Player targets have no locale table: their
	// name is locale-independent, matching GetNameForLocaleIdx on players.
	targetName := ""
	targetEntry := uint32(0)
	targetIsCreature := false
	if targetGUID != 0 && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		entryID := uint32((targetGUID >> 24) & 0x00FFFFFF)
		var name sql.NullString
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT name FROM creature_template WHERE entry = ?", entryID).Scan(&name)
		if name.Valid {
			targetName = name.String
			targetEntry = entryID
			targetIsCreature = true
		}
		if targetGUID>>48 == 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT name FROM characters WHERE guid = ?", uint32(targetGUID&0x00FFFFFF)).Scan(&name)
			if name.Valid {
				targetName = name.String
				targetIsCreature = false
			}
		}
	}
	buildTextEmotePacket := func(name string) []byte {
		packet := protocol.NewBuffer(32 + len(name) + 1)
		packet.WriteU64(s.playerGUID)
		packet.WriteU32(textEmote)
		packet.WriteU32(emoteNum)
		packet.WriteU32(uint32(len(name)))
		if len(name) > 1 {
			packet.WriteCString(name)
		} else {
			packet.WriteU8(0)
		}
		return packet.Bytes()
	}

	var visPacket []byte
	if sendVisual {
		buf := protocol.NewBuffer(12)
		buf.WriteU32(visualEmote)
		buf.WriteU64(s.playerGUID)
		visPacket = buf.Bytes()
	}

	// Reference: WorldSession::HandleTextEmoteOpcode (ChatHandler.cpp:718-723)
	// — the text emote packet goes to the sender's cell visit with
	// CONFIG_LISTEN_RANGE_TEXTEMOTE, not to the whole map (unlike the oneshot
	// CMSG_EMOTE path, which is map-wide via SendMessageToSet).
	listenRange := float64(40)
	if s.server != nil && s.server.Config.ChatListenRangeTextEmote > 0 {
		listenRange = s.server.Config.ChatListenRangeTextEmote
	}
	s.server.sessionsMu.RLock()
	for member := range s.server.sessions {
		if !member.worldReady.Load() || member.player == nil || member.player.Map != s.player.Map || member.player.InstanceID != s.player.InstanceID {
			continue
		}
		if distance3D(s.player.X, s.player.Y, s.player.Z, member.player.X, member.player.Y, member.player.Z) > listenRange {
			continue
		}
		// EmoteChatBuilder localizes the target name per recipient
		// (ChatHandler.cpp:660-682): a creature target resolves through
		// creature_template_locale in the recipient's locale, falling
		// back to the base name when no row exists, exactly like
		// GetNameForLocaleIdx.
		name := targetName
		if targetIsCreature && member.locale != 0 && int(member.locale) < len(localeNames) && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			var locName sql.NullString
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Name FROM creature_template_locale WHERE entry = ? AND locale = ?", targetEntry, localeNames[member.locale]).Scan(&locName); err == nil && locName.Valid && locName.String != "" {
				name = locName.String
			}
		}
		_ = member.write(uint16(protocol.OpcodeSMSG_TEXT_EMOTE), buildTextEmotePacket(name), true)
		if len(visPacket) > 0 {
			_ = member.write(uint16(protocol.OpcodeSMSG_EMOTE), visPacket, true)
		}
	}
	s.server.sessionsMu.RUnlock()
	s.updateAchievementCriteria(criteriaTypeDoEmote, textEmote, 1)
	// Eluna CREATURE_EVENT_ON_RECEIVE_EMOTE (8): ChatHandler.cpp:740-742
	// fires Creature::ReceiveEmote -> AI()->ReceiveEmote(player, text_emote)
	// after the achievement criteria update. C++ resolves the target with
	// ObjectAccessor::GetUnit and only
	// fires for TYPEID_UNIT targets with an AI; the Go twin resolves a live
	// creature motion. The boolean gates only ScriptedAI::ReceiveEmote, an
	// empty base (CreatureAI.h:168) — a provable no-op — so the veto is not
	// consumed. Fires after the session read lock is released: hook handlers
	// re-enter the session set.
	if targetGUID != 0 && s.server != nil {
		if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, targetGUID); motion != nil {
			s.server.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReceiveEmote, s.luaPlayer(), textEmote)
			s.server.smartReceiveEmote(ctx, motion, s.playerGUID, textEmote)
			s.server.petReceiveEmote(motion, s.playerGUID, textEmote)
		}
	}
	return true
}
