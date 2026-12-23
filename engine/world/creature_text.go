package world

import (
	"context"
	"database/sql"
	"math/rand"
	"sync"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// CreatureText matches the schema of world database `creature_text`.
// Reference: TrinityCore CreatureTextMgr.h / CreatureTextMgr.cpp.
type CreatureText struct {
	CreatureID  uint32
	GroupID     uint8
	ID          uint8
	Text        string
	Type        uint8
	Language    uint8
	Probability float32
	Emote       uint32
	Duration    uint32
	Sound       uint32
	// TextRange is the row's broadcast range (CreatureTextEntry.TextRange,
	// CreatureTextMgr.h:55; TEXT_RANGE_NORMAL=0, AREA=1, ZONE=2, MAP=3,
	// WORLD=4 at :33-40). DB default 0.
	TextRange uint8
	// BroadcastTextID names the broadcast_text row whose gendered and localized wording replaces Text.
	BroadcastTextID uint32
}

type creatureTextMgr struct {
	mu    sync.RWMutex
	texts map[uint32]map[uint8][]CreatureText
	// repeat carries Creature::m_textRepeat (Creature.h): the text ids
	// already said per creature and group, so SendChat cycles a group
	// without repeating until every id has been said (CreatureTextMgr
	// .cpp:229-243, Creature.cpp:3389-3416). Keyed by the creature's
	// runtime GUID, so the cycle survives a respawn like the C++
	// per-object state. Guarded by mu.
	repeat map[creatureTextRepeatKey][]uint8
}

// creatureTextRepeatKey identifies one creature's repeat cycle for one
// text group (Creature::m_textRepeat is keyed by textGroup per creature).
type creatureTextRepeatKey struct {
	MapID      uint32
	InstanceID uint32
	GUID       uint64
	Entry      uint32
	Group      uint8
}

func newCreatureTextMgr() *creatureTextMgr {
	return &creatureTextMgr{
		texts:  make(map[uint32]map[uint8][]CreatureText),
		repeat: make(map[creatureTextRepeatKey][]uint8),
	}
}

func (s *Server) loadCreatureTexts(ctx context.Context, creatureID uint32) map[uint8][]CreatureText {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || creatureID == 0 {
		return nil
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT CreatureID, GroupID, ID, COALESCE(Text, ''), Type, Language, Probability, Emote, Duration, Sound, BroadcastTextId, TextRange FROM creature_text WHERE CreatureID = ? ORDER BY GroupID, ID", creatureID)
	if err != nil {
		s.warnCreatureText("load failed", creatureID, err)
		return nil
	}
	defer rows.Close()

	groups := make(map[uint8][]CreatureText)
	for rows.Next() {
		var t CreatureText
		if err := rows.Scan(&t.CreatureID, &t.GroupID, &t.ID, &t.Text, &t.Type, &t.Language, &t.Probability, &t.Emote, &t.Duration, &t.Sound, &t.BroadcastTextID, &t.TextRange); err != nil {
			s.warnCreatureText("bad row", creatureID, err)
			continue
		}
		// CreatureTextMgr.cpp:160-163 clamps rows with an out-of-range
		// TextRange back to TEXT_RANGE_NORMAL at DB load (TEXT_RANGE_WORLD=4).
		if t.TextRange > textRangeWorld {
			t.TextRange = textRangeNormal
		}
		if t.Sound != 0 && s.Data != nil && !s.Data.SoundExists(t.Sound) {
			t.Sound = 0
		}
		groups[t.GroupID] = append(groups[t.GroupID], t)
	}
	return groups
}

// creatureTextGroups loads (and caches) the creature_text groups for one
// entry, the shared load behind broadcastCreatureTalk and
// broadcastCreatureTalkAsPlayer.
func (s *Server) creatureTextGroups(ctx context.Context, entry uint32) map[uint8][]CreatureText {
	if s == nil || entry == 0 {
		return nil
	}
	if s.creatureTextMgr == nil {
		s.creatureTextMgr = newCreatureTextMgr()
	}

	s.creatureTextMgr.mu.RLock()
	groups, found := s.creatureTextMgr.texts[entry]
	s.creatureTextMgr.mu.RUnlock()

	if !found {
		loaded := s.loadCreatureTexts(ctx, entry)
		s.creatureTextMgr.mu.Lock()
		if s.creatureTextMgr.texts == nil {
			s.creatureTextMgr.texts = make(map[uint32]map[uint8][]CreatureText)
		}
		s.creatureTextMgr.texts[entry] = loaded
		groups = loaded
		s.creatureTextMgr.mu.Unlock()
	}
	return groups
}

// pickCreatureTextRow is the CreatureTextMgr::SendChat selection leg
// (CreatureTextMgr.cpp:229-246, 275): rows already said in this group
// are excluded until the group is exhausted, then the cycle resets
// (ClearTextRepeatGroup) and the full group is eligible again; the
// pick is weighted by Probability
// (Trinity::Containers::SelectRandomWeightedContainerElement), falling
// back to uniform when every weight is zero. The said id is recorded
// on selection, like C++ line 275 (SetTextRepeatId, which appends
// only a new id).
func (mgr *creatureTextMgr) pickCreatureTextRow(key creatureTextRepeatKey, list []CreatureText) CreatureText {
	if len(list) == 0 {
		return CreatureText{}
	}
	if mgr == nil {
		return list[0]
	}
	pool := list
	mgr.mu.Lock()
	said := mgr.repeat[key]
	if len(said) > 0 {
		filtered := make([]CreatureText, 0, len(list))
		for _, t := range list {
			duplicate := false
			for _, id := range said {
				if id == t.ID {
					duplicate = true
					break
				}
			}
			if !duplicate {
				filtered = append(filtered, t)
			}
		}
		if len(filtered) > 0 {
			pool = filtered
		} else {
			delete(mgr.repeat, key)
		}
	}
	total := float32(0)
	for _, t := range pool {
		total += t.Probability
	}
	var chosen CreatureText
	if total <= 0 {
		chosen = pool[rand.Intn(len(pool))]
	} else {
		roll := rand.Float32() * total
		chosen = pool[len(pool)-1]
		for _, t := range pool {
			roll -= t.Probability
			if roll <= 0 {
				chosen = t
				break
			}
		}
	}
	if mgr.repeat == nil {
		mgr.repeat = make(map[creatureTextRepeatKey][]uint8)
	}
	recorded := mgr.repeat[key]
	present := false
	for _, id := range recorded {
		if id == chosen.ID {
			present = true
			break
		}
	}
	if !present {
		mgr.repeat[key] = append(recorded, chosen.ID)
	}
	mgr.mu.Unlock()
	return chosen
}

// CreatureTextRange (CreatureTextMgr.h:33-40).
const (
	textRangeNormal uint8 = iota
	textRangeArea
	textRangeZone
	textRangeMap
	textRangeWorld
)

// Monster chat types (SharedDefines.h ChatMsg).
const (
	chatMonsterSay     uint8 = 0x0C
	chatMonsterParty   uint8 = 0x0D
	chatMonsterYell    uint8 = 0x0E
	chatMonsterWhisper uint8 = 0x0F
	chatMonsterEmote   uint8 = 0x10
	chatRaidBossEmote  uint8 = 0x29
)

func (s *Server) warnCreatureText(message string, entry uint32, err error) {
	if s.Logger != nil {
		s.Logger.Warn("creature_text: "+message, "entry", entry, "err", err)
	}
}

// speechOrigin is the unit a creature text packet spreads from.
type speechOrigin struct {
	mapID, instanceID, phase uint32
	x, y, z                  float32
	reach                    float64
}

// creatureSpeech is one CreatureTextMgr::SendChat call; player is srcPlr, who then speaks the creature's line.
type creatureSpeech struct {
	source            *creatureMotion
	mapID, instanceID uint32
	guid              uint64
	entry             uint32
	name              string
	group             uint8
	whisperTarget     uint64
	player            *session
}

// broadcastCreatureTalk emits sound, emote, and chat message matching TrinityCore CreatureTextMgr::SendChat.
func (s *Server) broadcastCreatureTalk(ctx context.Context, mapID, instanceID uint32, creatureGUID uint64, entry uint32, creatureName string, groupID uint8, whisperTarget uint64) {
	if s == nil {
		return
	}
	s.sendCreatureText(ctx, creatureSpeech{source: s.findCreatureMotion(mapID, instanceID, creatureGUID), mapID: mapID, instanceID: instanceID, guid: creatureGUID, entry: entry, name: creatureName, group: groupID, whisperTarget: whisperTarget})
}

// broadcastCreatureTalkAsPlayer is the SIMPLE_TALK (84) player leg
// (SmartScript.cpp:316-319): the target player says me's creature_text
// group — SendChat with srcPlr = the player.
func (s *Server) broadcastCreatureTalkAsPlayer(ctx context.Context, motion *creatureMotion, playerGUID uint64, groupID uint8, whisperTarget uint64) {
	if s == nil || motion == nil {
		return
	}
	if sess := s.findSessionByGUID(playerGUID); sess != nil && sess.player != nil {
		s.sendCreatureText(ctx, creatureSpeech{source: motion, mapID: motion.Map, instanceID: motion.InstanceID, guid: motion.GUID, entry: motion.Entry, name: motion.Name, group: groupID, whisperTarget: whisperTarget, player: sess})
	}
}

// sendCreatureText is CreatureTextMgr::SendChat (CreatureTextMgr.cpp:209-277): the sound plays from the creature, the emote and the line come from the speaker.
func (s *Server) sendCreatureText(ctx context.Context, speech creatureSpeech) {
	if s == nil || speech.entry == 0 {
		return
	}
	list := s.creatureTextGroups(ctx, speech.entry)[speech.group]
	if len(list) == 0 {
		s.debug("creature text not found", "entry", speech.entry, "group", speech.group)
		return
	}
	chosen := s.creatureTextMgr.pickCreatureTextRow(creatureTextRepeatKey{MapID: speech.mapID, InstanceID: speech.instanceID, GUID: speech.guid, Entry: speech.entry, Group: speech.group}, list)
	var source, speaker *speechOrigin
	var gender uint8
	if motion := speech.source; motion != nil {
		s.motionMu.Lock()
		source = &speechOrigin{mapID: motion.Map, instanceID: motion.InstanceID, phase: motion.PhaseMask, x: motion.X, y: motion.Y, z: motion.Z, reach: float64(motion.CombatReach)}
		gender = s.motionGender(motion)
		s.motionMu.Unlock()
	}
	senderGUID, speaker := speech.guid, source
	if speech.player != nil {
		player := speech.player.player
		speaker = &speechOrigin{mapID: player.Map, instanceID: player.InstanceID, phase: speech.player.currentPlayerPhaseMask(), x: player.X, y: player.Y, z: player.Z, reach: float64(player.CombatReach)}
		senderGUID, gender = speech.player.playerGUID, player.Gender
		if player.DisplayGenderKnown {
			gender = player.DisplayGender
		}
		if source == nil {
			source = speaker
		}
	}
	if chosen.Sound > 0 {
		sound := protocol.NewBuffer(4)
		sound.WriteU32(chosen.Sound)
		if receivers, near := s.creatureTextReceivers(source, speech, chosen); near && source != nil {
			s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_PLAY_SOUND), sound.Bytes(), source.mapID, source.instanceID, source.x, source.y, source.z, s.creatureTextDistance(chosen.Type), source.phase)
		} else {
			for _, receiver := range receivers {
				_ = receiver.write(uint16(protocol.OpcodeSMSG_PLAY_SOUND), sound.Bytes(), true)
			}
		}
	}
	if chosen.Emote > 0 && speaker != nil {
		emote := protocol.NewBuffer(12)
		emote.WriteU32(chosen.Emote)
		emote.WriteU64(senderGUID)
		visibility := s.visibilityRangeForMap(speaker.mapID)
		if speech.player == nil {
			visibility = s.creatureVisibilityRange(speaker.mapID, speech.source.FarVisible, speech.source.VisibilityDistType)
		}
		s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_EMOTE), emote.Bytes(), speaker.mapID, speaker.instanceID, speaker.x, speaker.y, speaker.z, visibility, speaker.phase)
	}
	var row broadcastTextRow
	broadcast := false
	if chosen.BroadcastTextID != 0 {
		row, broadcast = s.lookupBroadcastText(ctx, chosen.BroadcastTextID)
	}
	build := func(locale uint8, target uint64) []byte {
		text, name := chosen.Text, speech.name
		if broadcast {
			text = s.broadcastTextGetText(ctx, chosen.BroadcastTextID, row, locale, gender)
		} else if locale != 0 && int(locale) < len(localeNames) {
			var localized sql.NullString
			if s.WorldStore.DB.QueryRowContext(ctx, "SELECT Text FROM creature_text_locale WHERE CreatureID = ? AND GroupID = ? AND ID = ? AND Locale = ?", chosen.CreatureID, chosen.GroupID, chosen.ID, localeNames[locale]).Scan(&localized) == nil && localized.String != "" {
				text = localized.String
			}
		}
		tag := uint8(0)
		if speech.player != nil {
			name, tag = speech.player.player.Name, speech.player.chatTag()
		} else {
			name = s.creatureNameForLocale(ctx, speech.entry, name, locale)
		}
		if !monsterChatType(chosen.Type) {
			return protocol.BuildChatMessageWithOptions(chosen.Type, uint32(chosen.Language), senderGUID, target, text, "", false, "", tag)
		}
		receiverName, writeReceiverName := s.monsterChatReceiver(ctx, speech.mapID, speech.instanceID, target, locale)
		packet := protocol.BuildMonsterChatMessageTo(chosen.Type, uint32(chosen.Language), senderGUID, name, target, receiverName, writeReceiverName, text)
		packet[len(packet)-1] = tag
		return packet
	}
	receivers, near := s.creatureTextReceivers(speaker, speech, chosen)
	if near {
		if speaker != nil {
			s.unitTalkFanout(uint16(protocol.OpcodeSMSG_MESSAGECHAT), speaker.mapID, speaker.instanceID, speaker.x, speaker.y, speaker.z, speaker.phase, s.creatureTextDistance(chosen.Type), speaker.reach, func(locale uint8) []byte { return build(locale, speech.whisperTarget) })
		}
		return
	}
	for _, receiver := range receivers {
		target := speech.whisperTarget
		if chosen.Type == chatMonsterWhisper || chosen.Type == chatRaidBossWhisper {
			target = receiver.playerGUID
		}
		_ = receiver.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), build(receiver.locale, target), true)
	}
}

func monsterChatType(chatType uint8) bool {
	switch chatType {
	case chatMonsterSay, chatMonsterParty, chatMonsterYell, chatMonsterWhisper, chatMonsterEmote, chatRaidBossEmote, chatRaidBossWhisper:
		return true
	}
	return false
}

// creatureTextDistance is CreatureTextMgr::GetRangeForChatType (CreatureTextMgr.cpp:279-297).
func (s *Server) creatureTextDistance(chatType uint8) float64 {
	switch chatType {
	case chatMonsterYell:
		return s.Config.ChatListenRangeYell
	case chatMonsterEmote, chatRaidBossEmote:
		return s.Config.ChatListenRangeTextEmote
	}
	return s.Config.ChatListenRangeSay
}

// creatureTextReceivers picks the audience of a text by chat type and range (CreatureTextMgr.cpp:307-390); near means everyone within the chat type's distance.
func (s *Server) creatureTextReceivers(origin *speechOrigin, speech creatureSpeech, chosen CreatureText) (receivers []*session, near bool) {
	var target *session
	if speech.whisperTarget != 0 {
		target = s.findSessionByGUID(speech.whisperTarget)
	}
	switch {
	case chosen.Type == chatMonsterParty:
		if target != nil {
			receivers = s.getGroupSessions(target.groupID)
		}
		return receivers, false
	case (chosen.Type == chatMonsterWhisper || chosen.Type == chatRaidBossWhisper) && chosen.TextRange == textRangeNormal:
		if target != nil && target.player != nil {
			receivers = append(receivers, target)
		}
		return receivers, false
	case chosen.TextRange == textRangeNormal:
		return nil, true
	case origin == nil && chosen.TextRange != textRangeWorld:
		return nil, false
	}
	var zoneID, areaID uint32
	if chosen.TextRange == textRangeArea || chosen.TextRange == textRangeZone {
		zoneID, areaID = s.zoneAndAreaID(origin.mapID, origin.x, origin.y, origin.z, 0)
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for sess := range s.sessions {
		if !sess.authed || !sess.worldReady.Load() || sess.player == nil {
			continue
		}
		if chosen.TextRange != textRangeWorld && (sess.player.Map != origin.mapID || sess.player.InstanceID != origin.instanceID) {
			continue
		}
		if chosen.TextRange == textRangeArea && sess.areaID != areaID || chosen.TextRange == textRangeZone && sess.player.Zone != zoneID {
			continue
		}
		receivers = append(receivers, sess)
	}
	return receivers, false
}
