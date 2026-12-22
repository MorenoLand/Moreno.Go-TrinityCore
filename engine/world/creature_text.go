package world

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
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
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT CreatureID, GroupID, ID, Text, Type, Language, Probability, Emote, Duration, Sound, TextRange FROM creature_text WHERE CreatureID = ? ORDER BY GroupID, ID", creatureID)
	withRange := true
	if err != nil && isMissingColumn(err) {
		// DBs missing the TextRange column (CreatureTextEntry.TextRange,
		// CreatureTextMgr.h:55): fall back to the range-less load; rows keep
		// TextRange 0 (TEXT_RANGE_NORMAL, the DB default).
		rows, err = s.WorldStore.DB.QueryContext(ctx, "SELECT CreatureID, GroupID, ID, Text, Type, Language, Probability, Emote, Duration, Sound FROM creature_text WHERE CreatureID = ? ORDER BY GroupID, ID", creatureID)
		withRange = false
	}
	if err != nil {
		return nil
	}
	defer rows.Close()

	groups := make(map[uint8][]CreatureText)
	for rows.Next() {
		var t CreatureText
		var p float64
		var scanErr error
		if withRange {
			scanErr = rows.Scan(&t.CreatureID, &t.GroupID, &t.ID, &t.Text, &t.Type, &t.Language, &p, &t.Emote, &t.Duration, &t.Sound, &t.TextRange)
		} else {
			scanErr = rows.Scan(&t.CreatureID, &t.GroupID, &t.ID, &t.Text, &t.Type, &t.Language, &p, &t.Emote, &t.Duration, &t.Sound)
		}
		if scanErr == nil {
			t.Probability = float32(p)
			// CreatureTextMgr.cpp:160-163 clamps rows with an out-of-range
			// TextRange back to TEXT_RANGE_NORMAL at DB load (TEXT_RANGE_WORLD=4).
			if t.TextRange > 4 {
				t.TextRange = 0
			}
			groups[t.GroupID] = append(groups[t.GroupID], t)
		}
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

// broadcastCreatureTalk emits sound, emote, and chat message matching TrinityCore CreatureTextMgr::SendChat.
func (s *Server) broadcastCreatureTalk(ctx context.Context, mapID, instanceID uint32, creatureGUID uint64, entry uint32, creatureName string, groupID uint8, whisperTarget uint64) {
	s.broadcastCreatureTalkRepeat(ctx, mapID, instanceID, creatureGUID, creatureGUID, entry, creatureName, groupID, whisperTarget)
}

// broadcastCreatureTalkRepeat is broadcastCreatureTalk with the
// m_textRepeat cycle keyed on repeatGUID instead of the sender:
// SendChat's repeat state lives on the source creature
// (Creature.cpp:3389-3416) even when srcPlr makes the packet carry
// a player (CreatureTextMgr.cpp:229-275), so a shared source with
// per-player senders (the WG stalker) cycles once for everyone.
func (s *Server) broadcastCreatureTalkRepeat(ctx context.Context, mapID, instanceID uint32, creatureGUID, repeatGUID uint64, entry uint32, creatureName string, groupID uint8, whisperTarget uint64) {
	if s == nil || entry == 0 {
		return
	}
	groups := s.creatureTextGroups(ctx, entry)
	if groups == nil {
		return
	}
	list := groups[groupID]
	if len(list) == 0 {
		return
	}

	chosen := s.creatureTextMgr.pickCreatureTextRow(creatureTextRepeatKey{MapID: mapID, InstanceID: instanceID, GUID: repeatGUID, Entry: entry, Group: groupID}, list)

	msg := chosen.Text
	if strings.Contains(msg, "%s") {
		msg = fmt.Sprintf(msg, creatureName)
	}

	chatType := chosen.Type
	if chatType == 0 {
		chatType = 12 // CHAT_MSG_MONSTER_SAY
	}
	// CreatureAI::Talk(id, target) -> CreatureTextMgr::SendChat(source, id,
	// whisperTarget): for CHAT_MSG_MONSTER_WHISPER (0x0F) / RAID_BOSS_WHISPER
	// (0x2A) with TEXT_RANGE_NORMAL the chat packet and the sound go to the
	// whisper target only (CreatureTextMgrImpl.h:87, CreatureTextMgr.cpp:306).
	// Non-player whisper targets drop the message, like C++.
	// The whisper drop applies only when the row's effective range is
	// TEXT_RANGE_NORMAL: SendChat replaces the passed range with the row's
	// TextRange (CreatureTextMgr.cpp:251-252; CreatureAI::Talk always passes
	// TEXT_RANGE_NORMAL, CreatureAI.cpp:48-51), and both the sound leg
	// (CreatureTextMgr.cpp:322-331) and the chat leg
	// (CreatureTextMgrImpl.h:106-115) drop a null/non-player whisper target
	// only under TEXT_RANGE_NORMAL. A whisper row with AREA/ZONE/MAP/WORLD
	// range falls through to the range broadcast like any other row.
	whispered := (chatType == 0x0F || chatType == 0x2A) && chosen.TextRange == 0
	var whisperSess *session
	if whispered {
		if whisperTarget != 0 {
			whisperSess = s.findSessionByGUID(whisperTarget)
		}
		if whisperSess == nil || whisperSess.player == nil {
			whisperSess = nil
		}
	}

	// TEXT_RANGE_NORMAL legs fan out by listen distance, not by map:
	// SendChatPacket / SendNonChatPacket fall through to PlayerDistWorker /
	// SendMessageToSetInRange with GetRangeForChatType (CreatureTextMgr.cpp
	// :285-290, :382; CreatureTextMgrImpl.h:170-173): MONSTER_YELL the yell
	// range, emote types the text-emote range, everything else the
	// say range (CreatureTextMgr::GetRangeForChatType). AREA/ZONE/MAP rows now fan out
	// instance-wide (MAP is exact; AREA/ZONE over-deliver, bounded to the
	// instance — Go models no per-player area/zone for those legs). WORLD
	// rows keep the world-wide fan-out (exact). MONSTER_PARTY rows keep it
	// too: C++ sends those to the whisper target's group, which this path
	// cannot address and which may span maps. A creature with no motion
	// entry keeps the instance-wide fan-out rather than dropping the row.
	motion := s.findCreatureMotion(mapID, instanceID, creatureGUID)
	listenDist := s.Config.ChatListenRangeSay
	switch chatType {
	case 0x0E: // CHAT_MSG_MONSTER_YELL
		listenDist = s.Config.ChatListenRangeYell
	case 0x10, 0x29: // CHAT_MSG_MONSTER_EMOTE / CHAT_MSG_RAID_BOSS_EMOTE
		listenDist = s.Config.ChatListenRangeTextEmote
	}

	// 1. Play Sound
	if chosen.Sound > 0 && (!whispered || whisperSess != nil) {
		soundPkt := protocol.NewBuffer(4)
		soundPkt.WriteU32(chosen.Sound)
		if whispered {
			_ = whisperSess.write(uint16(protocol.OpcodeSMSG_PLAY_SOUND), soundPkt.Bytes(), true)
		} else if chosen.TextRange == 0 && motion != nil {
			s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_PLAY_SOUND), soundPkt.Bytes(), mapID, instanceID, motion.X, motion.Y, motion.Z, listenDist, motion.PhaseMask)
		} else if chosen.TextRange == 4 {
			s.broadcastToNearby(uint16(protocol.OpcodeSMSG_PLAY_SOUND), soundPkt.Bytes(), nil)
		} else {
			s.broadcastToInstance(mapID, instanceID, uint16(protocol.OpcodeSMSG_PLAY_SOUND), soundPkt.Bytes(), nil)
		}
	}

	// 2. Play Emote
	if chosen.Emote > 0 {
		emotePkt := protocol.NewBuffer(12)
		emotePkt.WriteU32(chosen.Emote)
		emotePkt.WriteU64(creatureGUID)
		// CreatureTextMgr::SendEmote takes no whisper target (HandleEmoteCommand
		// fans out via SendMessageToSet, i.e. the visibility set), so the emote
		// stays broadcast on the whisper arm, even when the chat message itself
		// was dropped.
		if motion != nil {
			s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_EMOTE), emotePkt.Bytes(), mapID, instanceID, motion.X, motion.Y, motion.Z, s.creatureVisibilityRange(mapID, motion.FarVisible, motion.VisibilityDistType), motion.PhaseMask)
		} else {
			s.broadcastToInstance(mapID, instanceID, uint16(protocol.OpcodeSMSG_EMOTE), emotePkt.Bytes(), nil)
		}
	}

	// 3. Broadcast chat message
	if whispered && whisperSess == nil {
		return
	}
	receiverName, writeReceiverName := s.monsterChatReceiver(ctx, mapID, instanceID, whisperTarget, 0)
	chatPkt := protocol.BuildMonsterChatMessageTo(chatType, uint32(chosen.Language), creatureGUID, creatureName, whisperTarget, receiverName, writeReceiverName, msg)
	if whispered {
		_ = whisperSess.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), chatPkt, true)
		return
	}
	if chosen.TextRange == 0 && chatType != 0x0D && motion != nil { // not MONSTER_PARTY
		s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_MESSAGECHAT), chatPkt, mapID, instanceID, motion.X, motion.Y, motion.Z, listenDist, motion.PhaseMask)
	} else if chosen.TextRange == 4 || chatType == 0x0D {
		s.broadcastToNearby(uint16(protocol.OpcodeSMSG_MESSAGECHAT), chatPkt, nil)
	} else {
		s.broadcastToInstance(mapID, instanceID, uint16(protocol.OpcodeSMSG_MESSAGECHAT), chatPkt, nil)
	}
}

// broadcastCreatureTalkAsPlayer is the SIMPLE_TALK (84) player leg
// (SmartScript.cpp:316-319): the target player says me's creature_text
// group — SendChat with srcPlr = the player, so the packet carries the
// player's GUID/name and fans out around the player (SendChatPacket's
// default arm, CreatureTextMgrImpl.h:87-118), while the sound still plays
// from me and the emote from the player. The whisper target is the last
// invoker when it is a player; a whisper-type row with a non-player
// whisper target sends no chat (like C++), though the emote still plays.
func (s *Server) broadcastCreatureTalkAsPlayer(ctx context.Context, motion *creatureMotion, playerGUID uint64, groupID uint8, whisperTarget uint64) {
	if s == nil || motion == nil {
		return
	}
	sess := s.findSessionByGUID(playerGUID)
	if sess == nil || sess.player == nil {
		return
	}
	groups := s.creatureTextGroups(ctx, motion.Entry)
	if groups == nil {
		return
	}
	list := groups[groupID]
	if len(list) == 0 {
		return
	}
	chosen := s.creatureTextMgr.pickCreatureTextRow(creatureTextRepeatKey{MapID: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID, Entry: motion.Entry, Group: groupID}, list)
	msg := chosen.Text
	if strings.Contains(msg, "%s") {
		msg = fmt.Sprintf(msg, sess.player.Name)
	}
	chatType := chosen.Type
	if chatType == 0 {
		chatType = 12 // CHAT_MSG_MONSTER_SAY
	}
	listenDist := s.Config.ChatListenRangeSay
	switch chatType {
	case 0x0E: // CHAT_MSG_MONSTER_YELL
		listenDist = s.Config.ChatListenRangeYell
	case 0x10, 0x29: // CHAT_MSG_MONSTER_EMOTE / CHAT_MSG_RAID_BOSS_EMOTE
		listenDist = s.Config.ChatListenRangeTextEmote
	}
	whispered := (chatType == 0x0F || chatType == 0x2A) && chosen.TextRange == 0
	var whisperSess *session
	if whispered {
		if whisperTarget != 0 {
			whisperSess = s.findSessionByGUID(whisperTarget)
		}
		if whisperSess == nil || whisperSess.player == nil {
			whisperSess = nil
		}
	}

	// 1. Play Sound (from me, like C++ SendSound(source = the creature))
	if chosen.Sound > 0 && (!whispered || whisperSess != nil) {
		soundPkt := protocol.NewBuffer(4)
		soundPkt.WriteU32(chosen.Sound)
		if whispered {
			_ = whisperSess.write(uint16(protocol.OpcodeSMSG_PLAY_SOUND), soundPkt.Bytes(), true)
		} else if chosen.TextRange == 0 {
			s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_PLAY_SOUND), soundPkt.Bytes(), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, listenDist, motion.PhaseMask)
		} else if chosen.TextRange == 4 {
			s.broadcastToNearby(uint16(protocol.OpcodeSMSG_PLAY_SOUND), soundPkt.Bytes(), nil)
		} else {
			s.broadcastToInstance(motion.Map, motion.InstanceID, uint16(protocol.OpcodeSMSG_PLAY_SOUND), soundPkt.Bytes(), nil)
		}
	}

	// 2. Play Emote (from the player, like C++ SendEmote(finalSource))
	if chosen.Emote > 0 {
		emotePkt := protocol.NewBuffer(12)
		emotePkt.WriteU32(chosen.Emote)
		emotePkt.WriteU64(playerGUID)
		s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_EMOTE), emotePkt.Bytes(), sess.player.Map, sess.player.InstanceID, sess.player.X, sess.player.Y, sess.player.Z, s.visibilityRangeForMap(sess.player.Map), sess.currentPlayerPhaseMask())
	}

	// 3. Broadcast chat message (sender = the player)
	if whispered && whisperSess == nil {
		return
	}
	receiverName, writeReceiverName := s.monsterChatReceiver(ctx, motion.Map, motion.InstanceID, whisperTarget, 0)
	chatPkt := protocol.BuildMonsterChatMessageTo(chatType, uint32(chosen.Language), playerGUID, sess.player.Name, whisperTarget, receiverName, writeReceiverName, msg)
	if whispered {
		_ = whisperSess.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), chatPkt, true)
		return
	}
	if chosen.TextRange == 0 && chatType != 0x0D { // not MONSTER_PARTY
		s.broadcastToSetWithinFromPhase(uint16(protocol.OpcodeSMSG_MESSAGECHAT), chatPkt, sess.player.Map, sess.player.InstanceID, sess.player.X, sess.player.Y, sess.player.Z, listenDist, sess.currentPlayerPhaseMask())
	} else if chosen.TextRange == 4 || chatType == 0x0D {
		s.broadcastToNearby(uint16(protocol.OpcodeSMSG_MESSAGECHAT), chatPkt, nil)
	} else {
		s.broadcastToInstance(sess.player.Map, sess.player.InstanceID, uint16(protocol.OpcodeSMSG_MESSAGECHAT), chatPkt, nil)
	}
}
