package world

import (
	"context"
	"database/sql"
	"log"
)

// Shared Unit::Talk/Say/Yell/TextEmote/Whisper legs (Unit.cpp:
// 14040-14119, both the string and broadcast_text overload sets):
// the BroadcastText row lookup + BroadcastText::GetText selection,
// the BuildChatPacket monster-arm receiver resolution, and the
// PlayerDistWorker + LocalizedPacketDo fan-out.

// broadcastTextRow is one broadcast_text row's chat-relevant columns.
type broadcastTextRow struct {
	text     string
	text1    string
	language uint32
}

// lookupBroadcastText is sObjectMgr->GetBroadcastText(textId): a
// missing row reports ok=false and the caller drops the message
// (the C++ log-and-return arm; the log line rides here so every
// caller keeps it). An existing row with empty text is NOT a miss:
// C++ still sends the empty message.
func (s *Server) lookupBroadcastText(ctx context.Context, textID uint32) (broadcastTextRow, bool) {
	var row broadcastTextRow
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return row, false
	}
	var text, text1 sql.NullString
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT Text, Text1, LanguageID FROM broadcast_text WHERE ID = ?", textID).Scan(&text, &text1, &row.language); err != nil {
		log.Printf("WorldObject::MonsterText: `broadcast_text` (ID: %d) was not found", textID)
		return row, false
	}
	row.text, row.text1 = text.String, text1.String
	return row, true
}

// getText is BroadcastText::GetText(locale, gender) (ObjectMgr.h:
// 516-531) over the broadcast_text_locale table: a female/none
// sender takes Text1 when the enUS Text1 is non-empty (localized
// Text1 when present, else enUS Text1), otherwise Text (localized
// when present, else enUS). The gossip resolveGossipMenuText
// precedent, factored for the talk paths.
func (s *Server) broadcastTextGetText(ctx context.Context, textID uint32, row broadcastTextRow, locale uint8, gender uint8) string {
	var locText, locText1 sql.NullString
	if s != nil && s.WorldStore != nil && s.WorldStore.DB != nil && locale != 0 && int(locale) < len(localeNames) {
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT Text, Text1 FROM broadcast_text_locale WHERE ID = ? AND locale = ?", textID, localeNames[locale]).Scan(&locText, &locText1)
	}
	if (gender == 1 || gender == 2) && row.text1 != "" {
		if locText1.Valid && locText1.String != "" {
			return locText1.String
		}
		return row.text1
	}
	if locText.Valid && locText.String != "" {
		return locText.String
	}
	return row.text
}

// creatureNameForLocale is WorldObject::GetNameForLocaleIdx for a
// creature sender/receiver: the creature_template_locale Name for
// the recipient's locale, falling back to the enUS name (the
// queries.go creature-query precedent).
func (s *Server) creatureNameForLocale(ctx context.Context, entry uint32, base string, locale uint8) string {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || entry == 0 || locale == 0 || int(locale) >= len(localeNames) {
		return base
	}
	var locName sql.NullString
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT Name FROM creature_template_locale WHERE entry = ? AND locale = ?", entry, localeNames[locale]).Scan(&locName); err == nil && locName.Valid && locName.String != "" {
		return locName.String
	}
	return base
}

// monsterChatReceiver resolves the BuildChatPacket monster-arm
// receiver leg (Chat.cpp:214-220) for a target GUID: the receiver
// name field is written only for a non-player, non-pet receiver.
// Player GUIDs carry a zero high word and pet GUIDs 0xF140 (the
// boss_ai.go GUID precedent); a creature receiver's name resolves
// from its live motion in the sender's map/instance, localized for
// the recipient. An unresolvable creature receiver still writes the
// (empty) name field so the packet stays parseable.
func (s *Server) monsterChatReceiver(ctx context.Context, mapID, instanceID uint32, receiverGUID uint64, locale uint8) (string, bool) {
	if receiverGUID == 0 {
		return "", false
	}
	high := uint16(receiverGUID >> 48)
	if high == 0 || high == 0xF140 {
		return "", false
	}
	if motion := s.findCreatureMotion(mapID, instanceID, receiverGUID); motion != nil {
		s.motionMu.Lock()
		name, entry := motion.Name, motion.Entry
		s.motionMu.Unlock()
		return s.creatureNameForLocale(ctx, entry, name, locale), true
	}
	return "", true
}

// unitTalkFanout is Unit::Talk's delivery leg: PlayerDistWorker
// over Cell::VisitWorldObjects with a LocalizedPacketDo builder
// (Unit.cpp:14042-14045). Recipients are players on the same
// map/instance in the same phase whose IsWithinDist(sender,
// textRange) holds — 3D distance strictly below textRange plus
// both combat reaches (Object.cpp:1147-1167, Position.h:146-148),
// measured at the player's own position (no seer substitution).
// The packet is built per recipient locale and cached per locale,
// the LocalizedPacketDo cache shape. senderReach is the speaker's
// combat reach; a recipient's own reach pads their side.
func (s *Server) unitTalkFanout(opcode uint16, mapID, instanceID uint32, x, y, z float32, phase uint32, textRange, senderReach float64, packetFor func(locale uint8) []byte) {
	if s == nil {
		return
	}
	if phase == 0 {
		phase = 1
	}
	type recipient struct {
		sess  *session
		x     float32
		y     float32
		z     float32
		reach float64
	}
	s.sessionsMu.RLock()
	targets := make([]recipient, 0, len(s.sessions))
	for target := range s.sessions {
		if !target.authed || !target.worldReady.Load() || target.player == nil {
			continue
		}
		if target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, recipient{sess: target, x: target.player.X, y: target.player.Y, z: target.player.Z, reach: float64(target.player.CombatReach)})
	}
	s.sessionsMu.RUnlock()
	cache := make(map[uint8][]byte)
	for _, target := range targets {
		if phase&target.sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		if distance3D(target.x, target.y, target.z, x, y, z) >= textRange+senderReach+target.reach {
			continue
		}
		packet, ok := cache[target.sess.locale]
		if !ok {
			packet = packetFor(target.sess.locale)
			cache[target.sess.locale] = packet
		}
		_ = target.sess.write(opcode, packet, true)
	}
}
