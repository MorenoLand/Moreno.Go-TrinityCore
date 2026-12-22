package world

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocoltrace"
)

func ReplayCharacterLogin(ctx context.Context, server *Server, guid uint64) (protocoltrace.Trace, error) {
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, nil)
}

func ReplayCharacterLoginWithSharedQuest(ctx context.Context, server *Server, guid uint64, questID uint32, senderGUID uint64) (protocoltrace.Trace, error) {
	if questID == 0 || senderGUID == 0 || senderGUID == guid {
		return protocoltrace.Trace{}, errors.New("shared-quest login replay requires a quest ID and distinct sharer GUID")
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, nil, replayLoginOptions{sharedQuestID: questID, sharedQuestSender: senderGUID})
}

func ReplayCharacterQuestRewardTwice(ctx context.Context, server *Server, guid uint64, questID uint32) (protocoltrace.Trace, error) {
	if questID == 0 {
		return protocoltrace.Trace{}, errors.New("quest reward guard replay requires a quest ID")
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, questID, false, nil)
}

func ReplayCharacterPetCritter(ctx context.Context, server *Server, guid uint64) (protocoltrace.Trace, error) {
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, true, nil)
}

func ReplayCharacterFarTeleport(ctx context.Context, server *Server, guid uint64, mapID uint32, x, y, z, orientation float32) (protocoltrace.Trace, error) {
	if server == nil || server.Data == nil {
		return protocoltrace.Trace{}, errors.New("far-teleport replay requires loaded world data")
	}
	if _, found, err := server.Data.Map(mapID); err != nil || !found {
		return protocoltrace.Trace{}, fmt.Errorf("far-teleport replay map %d is unavailable: %v", mapID, err)
	}
	target := &replayTeleportTarget{Map: mapID, X: x, Y: y, Z: z, Orientation: orientation}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, target)
}

func ReplayCharacterNearTeleport(ctx context.Context, server *Server, guid uint64, mapID uint32, x, y, z, orientation float32) (protocoltrace.Trace, error) {
	if server == nil || server.Data == nil || !validTrinityMapCoordinates(x, y, z, orientation) {
		return protocoltrace.Trace{}, errors.New("near-teleport replay requires loaded world data and valid coordinates")
	}
	if _, found, err := server.Data.Map(mapID); err != nil || !found {
		return protocoltrace.Trace{}, fmt.Errorf("near-teleport replay map %d is unavailable: %v", mapID, err)
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, &replayTeleportTarget{Map: mapID, X: x, Y: y, Z: z, Orientation: orientation, SameMap: true})
}

func ReplayCharacterPairLogin(ctx context.Context, server *Server, firstGUID, secondGUID uint64) (protocoltrace.Trace, error) {
	if server == nil || server.CharactersStore == nil || server.CharactersStore.DB == nil || firstGUID == 0 || secondGUID == 0 || firstGUID == secondGUID {
		return protocoltrace.Trace{}, errors.New("paired login replay requires two distinct characters and a character database")
	}
	server.sessionsMu.RLock()
	activeSessions := len(server.sessions)
	server.sessionsMu.RUnlock()
	if activeSessions != 0 || server.TraceRecorder != nil {
		return protocoltrace.Trace{}, errors.New("paired login replay requires an isolated server instance")
	}
	first, err := newReplayCharacterSession(ctx, server, firstGUID)
	if err != nil {
		return protocoltrace.Trace{}, err
	}
	second, err := newReplayCharacterSession(ctx, server, secondGUID)
	if err != nil {
		return protocoltrace.Trace{}, err
	}
	if first.accountID == second.accountID {
		return protocoltrace.Trace{}, errors.New("paired login replay characters belong to the same account")
	}
	recorder := protocoltrace.NewRecorder("morenocore-in-process-paired-login-replay")
	first.traceStatePrefix = fmt.Sprintf("recipient-guid=%d", firstGUID)
	second.traceStatePrefix = fmt.Sprintf("recipient-guid=%d", secondGUID)
	server.TraceRecorder = recorder
	defer func() { server.TraceRecorder = nil }()
	server.sessionsMu.Lock()
	server.sessions[first] = struct{}{}
	server.sessions[second] = struct{}{}
	server.sessionsMu.Unlock()
	defer func() {
		server.sessionsMu.Lock()
		delete(server.sessions, first)
		delete(server.sessions, second)
		server.sessionsMu.Unlock()
	}()
	defer func() {
		if first.playerLoaded {
			_ = first.completeLogout(ctx)
		}
		if second.playerLoaded {
			_ = second.completeLogout(ctx)
		}
	}()
	login := func(sess *session) error {
		packet := protocol.NewBuffer(8)
		packet.WriteU64(sess.playerGUID)
		recorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeCMSG_PLAYER_LOGIN), packet.Bytes(), "paired-character-login")
		if !sess.handlePlayerLogin(ctx, packet.Bytes()) {
			return fmt.Errorf("character login handler rejected GUID %d", sess.playerGUID)
		}
		if !sess.playerLoaded || !sess.worldReady.Load() || sess.player == nil || sess.player.GUID != sess.playerGUID {
			return fmt.Errorf("character GUID %d did not reach the world-ready boundary", sess.playerGUID)
		}
		return nil
	}
	if server.findSessionByGUID(secondGUID) != nil {
		return recorder.Snapshot(), errors.New("second character became visible before its login began")
	}
	if err := login(first); err != nil {
		return recorder.Snapshot(), err
	}
	var secondGroupID uint64
	sameGroup := server.CharactersStore.DB.QueryRowContext(ctx, "SELECT guid FROM group_member WHERE memberGuid = ? LIMIT 1", secondGUID).Scan(&secondGroupID) == nil && first.groupID != 0 && first.groupID == secondGroupID
	if sameGroup {
		firstTrace := recorder.Snapshot()
		firstCreateIndex, err := loginSelfCreateIndex(firstTrace, first)
		if err != nil {
			return recorder.Snapshot(), err
		}
		firstRoster, err := groupListMemberStatus(firstTrace, first, secondGUID, firstCreateIndex+1)
		if err != nil {
			return recorder.Snapshot(), err
		}
		if firstRoster&uint8(memberStatusOnline) != 0 {
			return recorder.Snapshot(), errors.New("unlogged group peer appeared online in the first member roster")
		}
		if groupListIndex(firstTrace, second, 0) >= 0 {
			return recorder.Snapshot(), errors.New("group roster was sent to the peer before its player create")
		}
	}
	if server.findSessionByGUID(secondGUID) != nil {
		return recorder.Snapshot(), errors.New("second character became visible before its create update")
	}
	if err := login(second); err != nil {
		return recorder.Snapshot(), err
	}
	if server.findSessionByGUID(firstGUID) != first || server.findSessionByGUID(secondGUID) != second {
		return recorder.Snapshot(), errors.New("both mapped characters were not available after paired login")
	}
	if err := validateWorldReadyFanout(server, second); err != nil {
		return recorder.Snapshot(), err
	}
	if sameGroup {
		if second.groupID != first.groupID {
			return recorder.Snapshot(), fmt.Errorf("paired characters loaded different groups: %d != %d", first.groupID, second.groupID)
		}
		pairedTrace := recorder.Snapshot()
		secondCreateIndex, err := loginSelfCreateIndex(pairedTrace, second)
		if err != nil {
			return recorder.Snapshot(), err
		}
		if status, err := groupListMemberStatus(pairedTrace, first, secondGUID, secondCreateIndex+1); err != nil || status&uint8(memberStatusOnline) == 0 {
			return recorder.Snapshot(), fmt.Errorf("existing member roster did not show the newly mapped peer online: status=%#x err=%v", status, err)
		}
		if status, err := groupListMemberStatus(pairedTrace, second, firstGUID, secondCreateIndex+1); err != nil || status&uint8(memberStatusOnline) == 0 {
			return recorder.Snapshot(), fmt.Errorf("new member roster did not show its connected peer online: status=%#x err=%v", status, err)
		}
		if err := replayPartyMemberStats(ctx, recorder, first, secondGUID, second); err != nil {
			return recorder.Snapshot(), err
		}
	}
	if err := second.completeLogout(ctx); err != nil {
		return recorder.Snapshot(), fmt.Errorf("complete second character logout: %w", err)
	}
	if sameGroup {
		if err := replayPartyMemberStats(ctx, recorder, first, secondGUID, nil); err != nil {
			return recorder.Snapshot(), err
		}
	}
	if err := first.completeLogout(ctx); err != nil {
		return recorder.Snapshot(), fmt.Errorf("complete first character logout: %w", err)
	}
	return recorder.Snapshot(), nil
}

func loginSelfCreateIndex(trace protocoltrace.Trace, sess *session) (int, error) {
	if sess == nil || len(sess.loginCreateBlock) == 0 {
		return -1, errors.New("paired login has no captured self-create block")
	}
	for index, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.State != sess.traceStatePrefix && !strings.HasPrefix(event.State, sess.traceStatePrefix+" ") || event.Opcode != uint32(protocol.OpcodeSMSG_UPDATE_OBJECT) && event.Opcode != uint32(protocol.OpcodeSMSG_COMPRESSED_UPDATE_OBJECT) {
			continue
		}
		payload, err := base64.StdEncoding.DecodeString(event.Payload)
		if err != nil {
			return -1, err
		}
		if event.Opcode == uint32(protocol.OpcodeSMSG_COMPRESSED_UPDATE_OBJECT) {
			payload, err = protocol.DecompressUpdatePayload(payload)
			if err != nil {
				return -1, err
			}
		}
		if bytes.Contains(payload, sess.loginCreateBlock) {
			return index, nil
		}
	}
	return -1, fmt.Errorf("paired login trace has no self create update for GUID %d", sess.playerGUID)
}

func groupListIndex(trace protocoltrace.Trace, sess *session, start int) int {
	if sess == nil {
		return -1
	}
	for index := start; index < len(trace.Events); index++ {
		event := trace.Events[index]
		if event.Direction == protocoltrace.ServerToClient && event.Opcode == uint32(protocol.OpcodeSMSG_GROUP_LIST) && (event.State == sess.traceStatePrefix || strings.HasPrefix(event.State, sess.traceStatePrefix+" ")) {
			return index
		}
	}
	return -1
}

func groupListMemberStatus(trace protocoltrace.Trace, sess *session, memberGUID uint64, start int) (uint8, error) {
	index := groupListIndex(trace, sess, start)
	if index < 0 {
		return 0, fmt.Errorf("group list was not sent to GUID %d after event %d", sess.playerGUID, start)
	}
	payload, err := base64.StdEncoding.DecodeString(trace.Events[index].Payload)
	if err != nil {
		return 0, err
	}
	reader := protocol.NewReader(payload)
	groupType, err := reader.ReadU8()
	if err != nil {
		return 0, err
	}
	for range 3 {
		if _, err := reader.ReadU8(); err != nil {
			return 0, err
		}
	}
	if groupType&0x08 != 0 {
		if _, err := reader.ReadU8(); err != nil {
			return 0, err
		}
		if _, err := reader.ReadU32(); err != nil {
			return 0, err
		}
	}
	if _, err := reader.ReadU64(); err != nil {
		return 0, err
	}
	if _, err := reader.ReadU32(); err != nil {
		return 0, err
	}
	memberCount, err := reader.ReadU32()
	if err != nil {
		return 0, err
	}
	group := sess.server.findGroupByID(sess.groupID)
	if group == nil || int(memberCount) != len(group.Members)-1 {
		return 0, fmt.Errorf("group list member count=%d differs from loaded group", memberCount)
	}
	status, memberFound := uint8(0), false
	for member := uint32(0); member < memberCount; member++ {
		if _, err := reader.ReadCString(); err != nil {
			return 0, err
		}
		guid, err := reader.ReadU64()
		if err != nil {
			return 0, err
		}
		memberStatus, err := reader.ReadU8()
		if err != nil {
			return 0, err
		}
		for field := 0; field < 3; field++ {
			if _, err := reader.ReadU8(); err != nil {
				return 0, err
			}
		}
		if guid == memberGUID {
			status, memberFound = memberStatus, true
		}
	}
	if !memberFound {
		return 0, fmt.Errorf("group list for GUID %d omits peer GUID %d", sess.playerGUID, memberGUID)
	}
	if _, err := reader.ReadU64(); err != nil {
		return 0, err
	}
	if memberCount > 0 {
		if _, err := reader.ReadU8(); err != nil {
			return 0, err
		}
		if _, err := reader.ReadU64(); err != nil {
			return 0, err
		}
		for field := 0; field < 4; field++ {
			if _, err := reader.ReadU8(); err != nil {
				return 0, err
			}
		}
	}
	if reader.Remaining() != 0 {
		return 0, fmt.Errorf("group list has %d trailing bytes", reader.Remaining())
	}
	return status, nil
}

func replayPartyMemberStats(ctx context.Context, recorder *protocoltrace.Recorder, requester *session, targetGUID uint64, target *session) error {
	if requester == nil || requester.player == nil || requester.server == nil || recorder == nil || targetGUID == 0 {
		return errors.New("party-member-stats replay requires a logged-in requester and trace")
	}
	request := protocol.NewBuffer(8)
	request.WriteU64(targetGUID)
	recorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeCMSG_REQUEST_PARTY_MEMBER_STATS), request.Bytes(), "paired-party-member-stats")
	eventStart := len(recorder.Snapshot().Events)
	if !requester.handleRequestPartyMemberStats(ctx, request.Bytes()) {
		return errors.New("party-member-stats handler rejected a valid request")
	}
	events := recorder.Snapshot().Events
	var response []byte
	responses := 0
	for _, event := range events[eventStart:] {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_PARTY_MEMBER_STATS_FULL) {
			continue
		}
		var err error
		response, err = base64.StdEncoding.DecodeString(event.Payload)
		if err != nil {
			return err
		}
		responses++
	}
	if responses != 1 {
		return fmt.Errorf("party-member-stats responses=%d, want 1", responses)
	}
	var expected []byte
	if target == nil || target.player == nil {
		expected = protocol.BuildPartyMemberStatsFull(protocol.PartyMemberStatsFull{GUID: targetGUID, UpdateFlags: groupUpdateFlagStatus, Status: memberStatusOffline})
	} else {
		expected = protocol.BuildPartyMemberStatsFull(partyMemberStatsReplayState(ctx, requester, target))
	}
	if string(response) != string(expected) {
		return fmt.Errorf("SMSG_PARTY_MEMBER_STATS_FULL differs from live member state for GUID %d", targetGUID)
	}
	return nil
}

func partyMemberStatsReplayState(ctx context.Context, requester, target *session) protocol.PartyMemberStatsFull {
	tp := target.player
	powerType := playerPowerType(tp)
	flags := groupUpdateFlagStatus | groupUpdateFlagCurHP | groupUpdateFlagMaxHP | groupUpdateFlagCurPower | groupUpdateFlagMaxPower | groupUpdateFlagLevel | groupUpdateFlagZone | groupUpdateFlagPosition | groupUpdateFlagAuras | groupUpdateFlagPetName | groupUpdateFlagPetModel | groupUpdateFlagPetAuras
	if powerType != 0 {
		flags |= groupUpdateFlagPowerType
	}
	pet := requester.groupPetStats(ctx, target)
	if pet.guid != 0 {
		flags |= groupUpdateFlagPetGUID | groupUpdateFlagPetCurHP | groupUpdateFlagPetMaxHP | groupUpdateFlagPetPower | groupUpdateFlagPetCurPower | groupUpdateFlagPetMaxPower
	}
	status := uint16(memberStatusOnline)
	if tp.Health == 0 {
		if tp.PlayerFlags&playerFlagGhost != 0 {
			status |= memberStatusGhost
		} else {
			status |= memberStatusDead
		}
	}
	// MEMBER_STATUS_PVP reads IsPvP() (GroupHandler.cpp:759-760), the
	// unit PvP byte — not PLAYER_FLAGS bit 0x02. The group.go twins
	// already read PVPFlags; this replay copy had drifted.
	if tp.PVPFlags&0x01 != 0 {
		status |= memberStatusPvP
	}
	if tp.PVPFlags&0x04 != 0 {
		status |= memberStatusPvPFFA
	}
	if tp.PlayerFlags&playerFlagAFK != 0 {
		status |= memberStatusAFK
	}
	if tp.PlayerFlags&playerFlagDND != 0 {
		status |= memberStatusDND
	}
	currentPower, maximumPower := uint16(0), uint16(0)
	if int(powerType) < len(tp.Powers) {
		currentPower, maximumPower = uint16(tp.Powers[powerType]), uint16(tp.MaxPowers[powerType])
	}
	var vehicleSeat uint32
	if tp.VehicleGUID != 0 {
		if kit := requester.server.getVehicleKit(tp.Map, tp.InstanceID, tp.VehicleGUID); kit != nil {
			if _, seat, _ := kit.GetSeatForPassenger(target.playerGUID); seat != nil {
				flags |= groupUpdateFlagVehicleSeat
				vehicleSeat = seat.ID
			}
		}
	}
	auraMask, auras := groupAuraEntries(target.loadedAuras(), target.playerGUID)
	return protocol.PartyMemberStatsFull{GUID: target.playerGUID, UpdateFlags: flags, Status: status, Health: tp.Health, MaximumHealth: tp.MaxHealth, PowerType: powerType, CurrentPower: currentPower, MaximumPower: maximumPower, Level: uint16(tp.Level), Zone: uint16(tp.Zone), X: uint16(tp.X), Y: uint16(tp.Y), AuraMask: auraMask, Auras: auras, PetGUID: pet.guid, PetName: pet.name, PetModelID: pet.model, PetHealth: pet.health, PetMaximumHealth: pet.maxHealth, PetPowerType: pet.powerType, PetCurrentPower: pet.currentPower, PetMaximumPower: pet.maxPower, PetAuraMask: pet.auraMask, PetAuras: pet.auras, VehicleSeatID: vehicleSeat}
}

func ReplayCharacterLFGTeleport(ctx context.Context, server *Server, guid uint64, dungeonID uint32) (protocoltrace.Trace, error) {
	if dungeonID == 0 {
		return protocoltrace.Trace{}, errors.New("LFG teleport replay requires a dungeon ID")
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, 0, dungeonID, 0, 0, 0, false, nil)
}

func ReplayCharacterInstanceEntry(ctx context.Context, server *Server, guid uint64, mapID, instanceID uint32) (protocoltrace.Trace, error) {
	if mapID == 0 || instanceID == 0 {
		return protocoltrace.Trace{}, errors.New("instance-entry replay requires a dungeon map and instance ID")
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, 0, 0, mapID, instanceID, 0, false, nil)
}

func ReplayCharacterPetCooldown(ctx context.Context, server *Server, guid uint64, spellID uint32) (protocoltrace.Trace, error) {
	if spellID == 0 {
		return protocoltrace.Trace{}, errors.New("pet cooldown replay requires a spell ID")
	}
	return replayCharacterLogin(ctx, server, guid, spellID, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, nil)
}

func ReplayCharacterPetPower(ctx context.Context, server *Server, guid uint64, spellID uint32) (protocoltrace.Trace, error) {
	if spellID == 0 {
		return protocoltrace.Trace{}, errors.New("pet power replay requires a spell ID")
	}
	return replayCharacterLogin(ctx, server, guid, 0, spellID, 0, 0, 0, 0, 0, 0, 0, 0, 0, false, nil)
}

func ReplayCharacterPetXP(ctx context.Context, server *Server, guid uint64, earnedXP uint32) (protocoltrace.Trace, error) {
	if earnedXP == 0 {
		return protocoltrace.Trace{}, errors.New("pet XP replay requires an XP award")
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, earnedXP, 0, 0, 0, 0, 0, 0, 0, 0, false, nil)
}

func ReplayCharacterPetFeed(ctx context.Context, server *Server, guid uint64, feedSpell uint32, foodItemGUID uint64) (protocoltrace.Trace, error) {
	if feedSpell == 0 || foodItemGUID == 0 {
		return protocoltrace.Trace{}, errors.New("pet feed replay requires a spell and item GUID")
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, feedSpell, foodItemGUID, 0, 0, 0, 0, 0, 0, false, nil)
}

func ReplayCharacterPetAura(ctx context.Context, server *Server, guid uint64, ownerSpellID uint32) (protocoltrace.Trace, error) {
	if ownerSpellID == 0 {
		return protocoltrace.Trace{}, errors.New("owner pet-aura replay requires a source spell ID")
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, ownerSpellID, 0, 0, 0, 0, 0, false, nil)
}

func ReplayCharacterPetFocusAura(ctx context.Context, server *Server, guid uint64, spellID uint32) (protocoltrace.Trace, error) {
	if spellID == 0 {
		return protocoltrace.Trace{}, errors.New("pet focus-aura replay requires a DBC spell ID")
	}
	return replayCharacterLogin(ctx, server, guid, 0, 0, 0, 0, 0, 0, spellID, 0, 0, 0, 0, false, nil)
}

func validateWorldReadyFanout(server *Server, source *session) error {
	if server == nil || source == nil || source.player == nil || server.TraceRecorder == nil || !source.worldReady.Load() {
		return errors.New("world-ready fanout replay requires a mapped source session and trace recorder")
	}
	petitionDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return fmt.Errorf("open petition replay database: %w", err)
	}
	defer petitionDB.Close()
	if _, err := petitionDB.Exec("CREATE TABLE petition (ownerguid INTEGER, petitionguid INTEGER PRIMARY KEY, name TEXT, type INTEGER)"); err != nil {
		return fmt.Errorf("create petition replay schema: %w", err)
	}
	if _, err := petitionDB.Exec("CREATE TABLE petition_sign (petitionguid INTEGER, playerguid INTEGER)"); err != nil {
		return fmt.Errorf("create petition signature replay schema: %w", err)
	}
	fanoutServer := &Server{Config: server.Config, sessions: make(map[*session]struct{}), TraceRecorder: protocoltrace.NewRecorder("morenocore-world-ready-fanout")}
	fanoutServer.CharactersStore = &database.Store{Backend: database.BackendSQLite, DB: petitionDB}
	guid := source.playerGUID ^ (uint64(1) << 63)
	if guid == 0 || guid == source.playerGUID {
		guid = source.playerGUID + 1
	}
	senderGUID := guid ^ (uint64(1) << 62)
	sourcePeer := &session{server: fanoutServer, authed: true, playerLoaded: true, playerGUID: source.playerGUID, player: &playerState{GUID: source.playerGUID, Map: source.player.Map, InstanceID: source.player.InstanceID, Name: "WorldReadyReplaySource"}}
	sourcePeer.worldReady.Store(true)
	peer := &session{server: fanoutServer, authed: true, playerLoaded: true, playerGUID: guid, player: &playerState{GUID: guid, Map: source.player.Map, InstanceID: source.player.InstanceID, Name: "WorldReadyReplayPeer"}}
	petitionPeerGUID := guid ^ (uint64(1) << 61)
	petitionPeer := &session{server: fanoutServer, authed: true, playerLoaded: true, playerGUID: petitionPeerGUID, player: &playerState{GUID: petitionPeerGUID, Map: source.player.Map + 1, InstanceID: source.player.InstanceID, Name: "WorldReadyPetitionPeer"}}
	groupID := uint64(uint32(source.playerGUID) + 1)
	if groupID == 0 {
		groupID = 1
	}
	guildID := uint32(1)
	if source.player.GuildID != 1 {
		guildID = source.player.GuildID ^ (uint32(1) << 31)
		if guildID == 0 {
			guildID = 1
		}
	}
	peer.groupID, peer.player.GuildID = groupID, guildID
	sender := &session{server: fanoutServer, authed: true, playerLoaded: true, playerGUID: senderGUID, groupID: groupID, player: &playerState{GUID: senderGUID, Map: source.player.Map, InstanceID: source.player.InstanceID, Name: "WorldReadyReplaySender", GuildID: guildID}}
	// SendPetitionSigns (PetitionsHandler.cpp:243-248) drops the signs when
	// the OFFERER is in a guild, so the petition offer is driven by a
	// guildless session; the C++ offer path does not require the offerer to
	// own the petition row.
	petitionOfferer := &session{server: fanoutServer, authed: true, playerLoaded: true, playerGUID: senderGUID, player: &playerState{GUID: senderGUID, Map: source.player.Map, InstanceID: source.player.InstanceID, Name: "WorldReadyPetitionOfferer"}}
	group := &groupState{ID: groupID, LeaderGUID: senderGUID, Members: []groupMember{{GUID: senderGUID, Name: sender.player.Name}, {GUID: guid, Name: peer.player.Name}}}
	petitionGUID := uint64(0x7ffffffe)
	if _, err := petitionDB.Exec("INSERT INTO petition (ownerguid, petitionguid, name, type) VALUES (?, ?, ?, ?)", int64(senderGUID), int64(petitionGUID), "WorldReadyReplayGuild", 9); err != nil {
		return fmt.Errorf("insert petition replay row: %w", err)
	}
	if _, err := petitionDB.Exec("INSERT INTO petition_sign (petitionguid, playerguid) VALUES (?, ?)", int64(petitionGUID), int64(petitionPeerGUID)); err != nil {
		return fmt.Errorf("insert petition signature replay row: %w", err)
	}
	petitionPayload := protocol.NewBuffer(20)
	petitionPayload.WriteU32(0)
	petitionPayload.WriteU64(petitionGUID)
	petitionPayload.WriteU64(petitionPeerGUID)
	fanoutServer.sessionsMu.Lock()
	fanoutServer.sessions[sourcePeer] = struct{}{}
	fanoutServer.sessions[peer] = struct{}{}
	fanoutServer.sessions[petitionPeer] = struct{}{}
	fanoutServer.sessions[sender] = struct{}{}
	fanoutServer.sessionsMu.Unlock()
	defer func() {
		fanoutServer.sessionsMu.Lock()
		delete(fanoutServer.sessions, sourcePeer)
		delete(fanoutServer.sessions, peer)
		delete(fanoutServer.sessions, petitionPeer)
		delete(fanoutServer.sessions, sender)
		fanoutServer.sessionsMu.Unlock()
	}()
	if fanoutServer.findSessionByGUID(guid) != nil || fanoutServer.findSessionByName(peer.player.Name) != nil {
		return errors.New("pre-create peer leaked through online-session lookup")
	}
	countOpcode := func(opcode protocol.Opcode) int {
		count := 0
		for _, event := range fanoutServer.TraceRecorder.Snapshot().Events {
			if event.Direction == protocoltrace.ServerToClient && event.Opcode == uint32(opcode) {
				count++
			}
		}
		return count
	}
	beforeAttack, beforeGroup, beforeGuild, beforePetition := countOpcode(protocol.OpcodeSMSG_ATTACK_START), countOpcode(protocol.OpcodeSMSG_GROUP_LIST), countOpcode(protocol.OpcodeSMSG_GUILD_EVENT), countOpcode(protocol.OpcodeSMSG_PETITION_SHOW_SIGNATURES)
	fanoutServer.broadcastToNearby(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(source.playerGUID, guid), sourcePeer)
	fanoutServer.broadcastGroupList(group)
	sender.broadcastGuildMemberLogin()
	petitionOfferer.handleOfferPetition(context.Background(), petitionPayload.Bytes())
	if got := countOpcode(protocol.OpcodeSMSG_ATTACK_START); got != beforeAttack {
		return fmt.Errorf("world-ready fanout sent attack-start to pre-create session: count %d -> %d", beforeAttack, got)
	}
	if got := countOpcode(protocol.OpcodeSMSG_GROUP_LIST); got != beforeGroup {
		return fmt.Errorf("world-ready fanout sent group-list to pre-create session: count %d -> %d", beforeGroup, got)
	}
	if got := countOpcode(protocol.OpcodeSMSG_GUILD_EVENT); got != beforeGuild {
		return fmt.Errorf("world-ready fanout sent guild event to pre-create session: count %d -> %d", beforeGuild, got)
	}
	if got := countOpcode(protocol.OpcodeSMSG_PETITION_SHOW_SIGNATURES); got != beforePetition {
		return fmt.Errorf("world-ready fanout sent petition signatures to pre-create session: count %d -> %d", beforePetition, got)
	}
	peer.worldReady.Store(true)
	petitionPeer.worldReady.Store(true)
	if fanoutServer.findSessionByGUID(guid) != peer || fanoutServer.findSessionByName(peer.player.Name) != peer {
		return errors.New("mapped peer was not available through online-session lookup")
	}
	fanoutServer.broadcastToNearby(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(source.playerGUID, guid), sourcePeer)
	fanoutServer.broadcastGroupList(group)
	sender.broadcastGuildMemberLogin()
	petitionOfferer.handleOfferPetition(context.Background(), petitionPayload.Bytes())
	if got := countOpcode(protocol.OpcodeSMSG_ATTACK_START); got != beforeAttack+1 {
		return fmt.Errorf("world-ready fanout did not reach the mapped peer: attack-start count %d -> %d", beforeAttack, got)
	}
	if got := countOpcode(protocol.OpcodeSMSG_GROUP_LIST); got != beforeGroup+1 {
		return fmt.Errorf("world-ready fanout did not reach the mapped peer: group-list count %d -> %d", beforeGroup, got)
	}
	if got := countOpcode(protocol.OpcodeSMSG_GUILD_EVENT); got != beforeGuild+1 {
		return fmt.Errorf("world-ready fanout did not reach the mapped peer: guild-event count %d -> %d", beforeGuild, got)
	}
	if got := countOpcode(protocol.OpcodeSMSG_PETITION_SHOW_SIGNATURES); got != beforePetition+1 {
		return fmt.Errorf("world-ready fanout did not reach the mapped peer: petition-signature count %d -> %d", beforePetition, got)
	}
	missingPetition := protocol.NewBuffer(20)
	missingPetition.WriteU32(0)
	missingPetition.WriteU64(petitionGUID + 1)
	missingPetition.WriteU64(petitionPeerGUID)
	petitionOfferer.handleOfferPetition(context.Background(), missingPetition.Bytes())
	if got := countOpcode(protocol.OpcodeSMSG_PETITION_SHOW_SIGNATURES); got != beforePetition+1 {
		return fmt.Errorf("petition replay emitted signatures for a missing petition: count %d -> %d", beforePetition+1, got)
	}
	return nil
}

func newReplayCharacterSession(ctx context.Context, server *Server, guid uint64) (*session, error) {
	var accountID int64
	if err := server.CharactersStore.DB.QueryRowContext(ctx, "SELECT account FROM characters WHERE guid = ?", guid).Scan(&accountID); err != nil || accountID <= 0 || accountID > int64(^uint32(0)) {
		return nil, errors.New("login replay character was not found")
	}
	sess := &session{server: server, authed: true, accountID: uint32(accountID), playerGUID: guid, legitimate: map[uint64]struct{}{guid: {}}, characterNames: make(map[uint64]enumCharacter), auras: make(map[uint32]struct{}), auraSlots: make(map[uint32]uint8), channels: make(map[string]struct{}), scale: 1, breathTimer: -1, fatigueTimer: -1, schoolLockouts: make(map[uint32]int64)}
	if server.AuthStore != nil && server.AuthStore.DB != nil {
		var security int64
		if server.AuthStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(SecurityLevel), 0) FROM account_access WHERE AccountID = ? AND RealmID IN (-1, ?)", accountID, server.RealmID).Scan(&security) == nil && security > 0 && security <= 255 {
			sess.security = uint8(security)
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionTwoSideWhoList); err == nil {
			sess.twoSideWhoList = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionWhoSeeAllSecurityLevels); err == nil {
			sess.whoSeeAllSecurityLevels = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionTwoSideAddFriend); err == nil {
			sess.twoSideAddFriend = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionAllowGMFriend); err == nil {
			sess.allowGMFriend = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionSkipCheckCharacterCreationReservedName); err == nil {
			sess.skipReservedNameCheck = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionSkipCheckCharacterCreationTeammask); err == nil {
			sess.skipCharCreateTeammask = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionSkipCheckCharacterCreationRacemask); err == nil {
			sess.skipCharCreateRacemask = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionSkipCheckCharacterCreationClassmask); err == nil {
			sess.skipCharCreateClassmask = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionSkipCheckCharacterCreationDeathKnight); err == nil {
			sess.skipCharCreateDeathKnight = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionJoinNormalBG); err == nil {
			sess.canJoinNormalBG = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionJoinRandomBG); err == nil {
			sess.canJoinRandomBG = permission
		}
		if permission, err := accountHasPermission(ctx, server.AuthStore.DB, sess.accountID, server.RealmID, sess.security, permissionJoinArenas); err == nil {
			sess.canJoinArenas = permission
		}
	}
	return sess, nil
}

type replayTeleportTarget struct {
	Map         uint32
	X           float32
	Y           float32
	Z           float32
	Orientation float32
	SameMap     bool
}

type replayLoginOptions struct {
	sharedQuestID     uint32
	sharedQuestSender uint64
}

func validateSharedQuestPetPacketOrder(trace protocoltrace.Trace, playerGUID, petGUID uint64, questID uint32, senderGUID uint64, expectedDetails []byte) error {
	if playerGUID == 0 || petGUID == 0 || questID == 0 || senderGUID == 0 || senderGUID == playerGUID {
		return errors.New("shared-quest/pet packet check requires distinct player and sender GUIDs, pet GUID, and quest ID")
	}
	questDetailsIndex := -1
	for index, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_QUEST_GIVER_QUEST_DETAILS) {
			continue
		}
		payload, err := trace.Payload(event)
		if err != nil {
			return err
		}
		reader := protocol.NewReader(payload)
		giverGUID, err := reader.ReadU64()
		if err != nil {
			return fmt.Errorf("quest details giver GUID: %w", err)
		}
		informGUID, err := reader.ReadU64()
		if err != nil {
			return fmt.Errorf("quest details sharer GUID: %w", err)
		}
		reportedQuestID, err := reader.ReadU32()
		if err != nil {
			return fmt.Errorf("quest details quest ID: %w", err)
		}
		if reportedQuestID != questID {
			continue
		}
		if giverGUID != playerGUID || informGUID != senderGUID {
			return fmt.Errorf("quest details giver=%d sharer=%d, want giver=%d sharer=%d", giverGUID, informGUID, playerGUID, senderGUID)
		}
		if string(payload) != string(expectedDetails) {
			return fmt.Errorf("shared quest %d details payload differs from the saved quest/DBC detail data", questID)
		}
		questDetailsIndex = index
		break
	}
	if questDetailsIndex < 0 {
		return fmt.Errorf("quest details for quest %d were not sent", questID)
	}
	for index, event := range trace.Events {
		if index <= questDetailsIndex || event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_PET_SPELLS) {
			continue
		}
		payload, err := trace.Payload(event)
		if err != nil {
			return err
		}
		reader := protocol.NewReader(payload)
		reportedPetGUID, err := reader.ReadU64()
		if err != nil {
			return fmt.Errorf("pet-spells GUID: %w", err)
		}
		if reportedPetGUID == petGUID {
			return nil
		}
	}
	return fmt.Errorf("active pet %d did not receive SMSG_PET_SPELLS after quest %d details", petGUID, questID)
}

func (s *session) validateSavedInventoryDurationPayloads(ctx context.Context, trace protocoltrace.Trace) error {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return errors.New("inventory duration validation requires a logged-in player and character database")
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.bag,ci.slot,ii.guid,COALESCE(ii.duration,0),COALESCE(ii.enchantments,'')
		FROM character_inventory ci JOIN item_instance ii ON ii.guid=ci.item WHERE ci.guid=? ORDER BY ci.bag,ci.slot`, s.playerGUID)
	if err != nil {
		if missingTable(err) || isMissingColumn(err) {
			return nil
		}
		return err
	}
	expectedItems, expectedEnchants := make(map[string]int), make(map[string]int)
	toUint32 := func(value int64) uint32 {
		if value <= 0 {
			return 0
		}
		if value > int64(^uint32(0)) {
			return ^uint32(0)
		}
		return uint32(value)
	}
	for rows.Next() {
		var bag, slot, itemGUID, duration int64
		var enchantments string
		if err := rows.Scan(&bag, &slot, &itemGUID, &duration, &enchantments); err != nil {
			rows.Close()
			return err
		}
		if bag == 0 && slot >= 74 && slot <= 85 {
			continue
		}
		fullGUID := uint64(itemGUID) | (uint64(0x4000) << 48)
		if duration > 0 {
			payload := protocol.BuildItemTimeUpdate(fullGUID, toUint32(duration))
			expectedItems[string(payload)]++
		}
		values := make([]uint32, 36)
		tokens := strings.Fields(enchantments)
		for index, token := range tokens {
			if index >= len(values) {
				break
			}
			value, parseErr := strconv.ParseUint(token, 10, 32)
			if parseErr == nil {
				values[index] = uint32(value)
			}
		}
		for slot := 0; slot < 12; slot++ {
			enchantID, enchantDuration := values[slot*3], values[slot*3+1]
			if ShouldTrackItemEnchantmentDuration(bag, int64(slot), enchantID, enchantDuration) {
				payload := protocol.BuildItemEnchantTimeUpdate(s.playerGUID, fullGUID, uint32(slot), enchantDuration/1000)
				expectedEnchants[string(payload)]++
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_ITEM_TIME_UPDATE) && event.Opcode != uint32(protocol.OpcodeSMSG_ITEM_ENCHANT_TIME_UPDATE) {
			continue
		}
		payload, err := trace.Payload(event)
		if err != nil {
			return err
		}
		key, expected := string(payload), expectedItems
		if event.Opcode == uint32(protocol.OpcodeSMSG_ITEM_ENCHANT_TIME_UPDATE) {
			expected = expectedEnchants
		}
		if expected[key] == 0 {
			return fmt.Errorf("%s payload has no matching saved inventory duration", opcodeName(event.Opcode))
		}
		expected[key]--
	}
	for payload, count := range expectedItems {
		if count != 0 {
			return fmt.Errorf("missing SMSG_ITEM_TIME_UPDATE payload count=%d bytes=%x", count, []byte(payload))
		}
	}
	for payload, count := range expectedEnchants {
		if count != 0 {
			return fmt.Errorf("missing SMSG_ITEM_ENCHANT_TIME_UPDATE payload count=%d bytes=%x", count, []byte(payload))
		}
	}
	return nil
}

func (s *session) validateSavedPetSpellPayload(ctx context.Context, trace protocoltrace.Trace, petGUID uint64) error {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || petGUID == 0 || petGUID != s.player.PetGUID {
		return errors.New("saved pet-spells validation requires the active pet and character database")
	}
	petID := s.activePetNumber()
	var entry, petType, reactState int64
	var actionBarData string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT entry, COALESCE(PetType, 0), COALESCE(Reactstate, 1), COALESCE(abdata, '') FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID).Scan(&entry, &petType, &reactState, &actionBarData); err != nil {
		return err
	}
	var family, creatureType int64
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT family FROM creature_template WHERE entry = ?", entry).Scan(&family)
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT type FROM creature_template WHERE entry = ?", entry).Scan(&creatureType)
	}
	var payload []byte
	for _, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_PET_SPELLS) {
			continue
		}
		data, err := trace.Payload(event)
		if err != nil {
			return err
		}
		reader := protocol.NewReader(data)
		reportedGUID, err := reader.ReadU64()
		if err == nil && reportedGUID == petGUID {
			payload = data
			break
		}
	}
	if payload == nil {
		return fmt.Errorf("active pet %d has no SMSG_PET_SPELLS payload", petGUID)
	}
	reader := protocol.NewReader(payload)
	reportedGUID, _ := reader.ReadU64()
	reportedFamily, err := reader.ReadU16()
	if err != nil {
		return err
	}
	duration, err := reader.ReadU32()
	if err != nil {
		return err
	}
	react, err := reader.ReadU8()
	if err != nil {
		return err
	}
	command, err := reader.ReadU8()
	if err != nil {
		return err
	}
	flags, err := reader.ReadU16()
	if err != nil {
		return err
	}
	if reportedGUID != petGUID || reportedFamily != uint16(family) || duration != 0 || react != uint8(reactState) || command != 1 || flags != 0 {
		return fmt.Errorf("active pet spell header guid/family/duration/react/command/flags=%d/%d/%d/%d/%d/%#x differs from saved pet/template", reportedGUID, reportedFamily, duration, react, command, flags)
	}
	actionBarSlots := [10]uint32{0x07000002, 0x07000001, 0x07000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x06000002, 0x06000001, 0x06000000}
	if actionBarData != "" {
		tokens := strings.Fields(actionBarData)
		if len(tokens) == 20 {
			for index := 0; index < 10; index++ {
				typ, typeErr := strconv.ParseUint(tokens[index*2], 10, 8)
				value, valueErr := strconv.ParseUint(tokens[index*2+1], 10, 32)
				if typeErr == nil && valueErr == nil {
					actionBarSlots[index] = makePetActionSlot(uint8(typ), uint32(value))
				}
			}
		}
	}
	for index := range actionBarSlots {
		actionBarSlots[index] = s.normalizePetActionBarSlot(actionBarSlots[index])
	}
	type petSpell struct {
		id      uint32
		active  uint8
		passive bool
	}
	spells := make([]petSpell, 0)
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT spell, active FROM pet_spell WHERE guid = ? ORDER BY spell", petID)
	if err == nil {
		for rows.Next() {
			var id, active int64
			if rows.Scan(&id, &active) != nil || id <= 0 || id > int64(^uint32(0)) {
				continue
			}
			passive := false
			if s.server.Data != nil {
				if spell, found, spellErr := s.server.Data.Spell(uint32(id)); spellErr == nil && !found {
					continue
				} else if spellErr == nil && found && spell.Attributes&petSpellPassive != 0 {
					passive = true
				}
			}
			spells = append(spells, petSpell{id: uint32(id), active: uint8(active), passive: passive})
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			return rowsErr
		}
	}
	for _, spell := range spells {
		if spell.passive {
			continue
		}
		placed := false
		if s.server != nil {
			first := s.server.getFirstSpellInChain(spell.id)
			for slot := 0; slot < 10; slot++ {
				if !petSpellActionType(uint8(actionBarSlots[slot] >> 24)) {
					continue
				}
				if action := actionBarSlots[slot] & 0x00FFFFFF; action != 0 && s.server.getFirstSpellInChain(action) == first {
					actionBarSlots[slot] = makePetActionSlot(uint8(actionBarSlots[slot]>>24), spell.id)
					placed = true
					break
				}
			}
		}
		if placed {
			continue
		}
		for slot := 0; slot < 10; slot++ {
			if actionBarSlots[slot]&0x00FFFFFF == 0 && petSpellActionType(uint8(actionBarSlots[slot]>>24)) {
				actionBarSlots[slot] = makePetActionSlot(petSpellActiveByte(spell.active), spell.id)
				break
			}
		}
	}
	for index, want := range actionBarSlots {
		got, err := reader.ReadU32()
		if err != nil || got != want {
			return fmt.Errorf("active pet action-bar slot %d=%#x, want %#x (err=%v)", index, got, want, err)
		}
	}
	permanent := petType == int64(petTypeHunter) || petType == int64(petTypeSummon) && (s.player.Class == 9 && uint32(creatureType) == creatureTypeDemon || s.player.Class == 6 && uint32(creatureType) == creatureTypeUndead)
	wantSpellCount := 0
	if permanent {
		wantSpellCount = len(spells)
	}
	spellCount, err := reader.ReadU8()
	if err != nil || int(spellCount) != wantSpellCount {
		return fmt.Errorf("active pet additional-spell count=%d, want %d (err=%v)", spellCount, wantSpellCount, err)
	}
	for index := 0; index < wantSpellCount; index++ {
		got, err := reader.ReadU32()
		want := spells[index].id | uint32(spells[index].active)<<24
		if err != nil || got != want {
			return fmt.Errorf("active pet additional spell %d=%#x, want %#x (err=%v)", index, got, want, err)
		}
	}
	type petCooldown struct {
		spell, category  uint32
		end, categoryEnd time.Time
	}
	cooldowns := make([]petCooldown, 0)
	now := time.Now()
	s.server.motionMu.Lock()
	if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID); motion != nil {
		for spell, end := range motion.SpellCooldowns {
			cooldowns = append(cooldowns, petCooldown{spell: spell, category: motion.SpellCooldownCategories[spell], end: end, categoryEnd: motion.SpellCooldownCategoryEnds[spell]})
		}
	}
	s.server.motionMu.Unlock()
	sort.Slice(cooldowns, func(i, j int) bool { return cooldowns[i].spell < cooldowns[j].spell })
	cooldownCount, err := reader.ReadU8()
	if err != nil || int(cooldownCount) != len(cooldowns) {
		return fmt.Errorf("active pet cooldown count=%d, want %d (err=%v)", cooldownCount, len(cooldowns), err)
	}
	for index, want := range cooldowns {
		spell, err := reader.ReadU32()
		if err != nil {
			return err
		}
		category, err := reader.ReadU16()
		if err != nil {
			return err
		}
		spellMS, err := reader.ReadU32()
		if err != nil {
			return err
		}
		categoryMS, err := reader.ReadU32()
		if err != nil {
			return err
		}
		wantSpellMS := petCooldownMilliseconds(want.end, now)
		wantCategoryMS := petCooldownMilliseconds(want.categoryEnd, now)
		if wantSpellMS == 0 {
			wantCategoryMS = 0
		} else if wantCategoryMS > 0 {
			wantSpellMS = 0
		} else {
			wantCategoryMS = 0
		}
		if spell != want.spell || category != uint16(want.category) || math.Abs(float64(int64(spellMS)-int64(wantSpellMS))) > 2000 || math.Abs(float64(int64(categoryMS)-int64(wantCategoryMS))) > 2000 {
			return fmt.Errorf("active pet cooldown %d=(%d,%d,%d,%d), want (%d,%d,%d,%d)", index, spell, category, spellMS, categoryMS, want.spell, want.category, wantSpellMS, wantCategoryMS)
		}
	}
	if reader.Remaining() != 0 {
		return fmt.Errorf("active pet spell payload has %d trailing bytes", reader.Remaining())
	}
	return nil
}

func (s *session) validateLoginMovementAuraPackets(trace protocoltrace.Trace) error {
	if s == nil || s.player == nil {
		return nil
	}
	const (
		auraRoot  uint32 = 26
		auraStun  uint32 = 12
		auraWater uint32 = 104
		auraFall  uint32 = 105
		auraHover uint32 = 106
	)
	want := map[uint32]bool{}
	rooted, stunned, compound := false, false, false
	for _, aura := range s.loadedAuras() {
		rooted = rooted || s.loginAuraHasEffectType(aura, auraRoot)
		stunned = stunned || s.loginAuraHasEffectType(aura, auraStun)
		for _, auraType := range []uint32{auraWater, auraFall, auraHover} {
			if s.loginAuraHasEffectType(aura, auraType) {
				opcode := map[uint32]uint32{auraWater: uint32(protocol.OpcodeSMSG_MOVE_WATER_WALK), auraFall: uint32(protocol.OpcodeSMSG_MOVE_FEATHER_FALL), auraHover: uint32(protocol.OpcodeSMSG_MOVE_SET_HOVER)}[auraType]
				want[opcode] = true
				compound = true
			}
		}
	}
	if s.hasActiveFlightCapability() {
		want[uint32(protocol.OpcodeSMSG_MOVE_SET_CAN_FLY)] = true
		want[uint32(protocol.OpcodeSMSG_FORCE_FLIGHT_SPEED_CHANGE)] = true
	}
	if stunned {
		want[uint32(protocol.OpcodeSMSG_FORCE_MOVE_ROOT)] = true
	}
	if rooted || compound {
		want[uint32(protocol.OpcodeSMSG_MULTIPLE_MOVES)] = true
	}
	counts := make(map[uint32]int)
	for _, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient {
			continue
		}
		if s.traceStatePrefix != "" && event.State != s.traceStatePrefix && !strings.HasPrefix(event.State, s.traceStatePrefix+" ") {
			continue
		}
		if event.Opcode == uint32(protocol.OpcodeSMSG_QUESTGIVER_STATUS_MULTIPLE) {
			break
		}
		switch event.Opcode {
		case uint32(protocol.OpcodeSMSG_MOVE_WATER_WALK), uint32(protocol.OpcodeSMSG_MOVE_FEATHER_FALL), uint32(protocol.OpcodeSMSG_MOVE_SET_HOVER), uint32(protocol.OpcodeSMSG_MOVE_SET_CAN_FLY), uint32(protocol.OpcodeSMSG_FORCE_FLIGHT_SPEED_CHANGE), uint32(protocol.OpcodeSMSG_FORCE_MOVE_ROOT), uint32(protocol.OpcodeSMSG_MULTIPLE_MOVES):
			counts[event.Opcode]++
		}
	}
	for opcode, count := range counts {
		if !want[opcode] || count != 1 {
			return fmt.Errorf("login movement packet %s count=%d is unexpected", opcodeName(opcode), count)
		}
	}
	for opcode := range want {
		if counts[opcode] != 1 {
			return fmt.Errorf("login movement packet %s count=%d, want 1 from saved aura effects", opcodeName(opcode), counts[opcode])
		}
	}
	return nil
}

func replayCharacterLogin(ctx context.Context, server *Server, guid uint64, petCooldownSpell, petPowerSpell, petXPAward, petFeedSpell uint32, petFoodGUID uint64, petAuraSourceSpell, petFocusAuraSpell, lfgDungeonID, instanceEntryMapID, instanceEntryID, rewardedQuestID uint32, critterPetReplay bool, farTeleportTarget *replayTeleportTarget, options ...replayLoginOptions) (protocoltrace.Trace, error) {
	if server == nil || server.CharactersStore == nil || server.CharactersStore.DB == nil || guid == 0 {
		return protocoltrace.Trace{}, errors.New("login replay requires a server and character database")
	}
	server.sessionsMu.RLock()
	activeSessions := len(server.sessions)
	server.sessionsMu.RUnlock()
	if activeSessions != 0 || server.TraceRecorder != nil {
		return protocoltrace.Trace{}, errors.New("login replay requires an isolated server instance")
	}
	session, err := newReplayCharacterSession(ctx, server, guid)
	if err != nil {
		return protocoltrace.Trace{}, err
	}
	if len(options) > 1 {
		return protocoltrace.Trace{}, errors.New("login replay accepts at most one override")
	}
	if len(options) == 1 {
		if options[0].sharedQuestID == 0 || options[0].sharedQuestSender == 0 || options[0].sharedQuestSender == guid {
			return protocoltrace.Trace{}, errors.New("shared-quest login replay requires a quest ID and distinct sharer GUID")
		}
		session.sharingQuestID, session.sharingQuestSender = options[0].sharedQuestID, options[0].sharedQuestSender
	}
	recorder := protocoltrace.NewRecorder("morenocore-in-process-login-replay")
	server.TraceRecorder = recorder
	defer func() { server.TraceRecorder = nil }()
	server.sessionsMu.Lock()
	server.sessions[session] = struct{}{}
	server.sessionsMu.Unlock()
	defer func() {
		server.sessionsMu.Lock()
		delete(server.sessions, session)
		server.sessionsMu.Unlock()
	}()
	packet := protocol.NewBuffer(8)
	packet.WriteU64(guid)
	recorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeCMSG_PLAYER_LOGIN), packet.Bytes(), "isolated-character-login")
	if !session.handlePlayerLogin(ctx, packet.Bytes()) {
		return recorder.Snapshot(), errors.New("character login handler rejected the replay")
	}
	if err := session.validateSavedInventoryDurationPayloads(ctx, recorder.Snapshot()); err != nil {
		session.logout()
		return recorder.Snapshot(), err
	}
	if err := session.validateLoginMovementAuraPackets(recorder.Snapshot()); err != nil {
		session.logout()
		return recorder.Snapshot(), err
	}
	if len(options) == 1 {
		petGUID := uint64(0)
		if session.player != nil {
			petGUID = session.player.PetGUID
		}
		questDetails, err := session.loadQuestDetailData(ctx, options[0].sharedQuestID)
		if err != nil {
			return recorder.Snapshot(), err
		}
		expectedDetails := buildQuestGiverDetails(questDetails, guid, options[0].sharedQuestSender, true)
		if err := validateSharedQuestPetPacketOrder(recorder.Snapshot(), guid, petGUID, options[0].sharedQuestID, options[0].sharedQuestSender, expectedDetails); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
		if err := session.validateSavedPetSpellPayload(ctx, recorder.Snapshot(), petGUID); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
	}
	if err := validateWorldReadyFanout(server, session); err != nil {
		session.logout()
		return recorder.Snapshot(), err
	}
	if rewardedQuestID != 0 {
		if err := session.replayQuestRewardTwice(ctx, rewardedQuestID); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
	}
	if critterPetReplay {
		if err := session.validateCritterPetLoginReplay(ctx); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
	}
	if farTeleportTarget != nil {
		var teleportErr error
		if farTeleportTarget.SameMap {
			teleportErr = session.replayNearTeleport(ctx, *farTeleportTarget)
		} else {
			teleportErr = session.replayFarTeleport(ctx, *farTeleportTarget)
		}
		if teleportErr != nil {
			session.logout()
			return recorder.Snapshot(), teleportErr
		}
	}
	if petAuraSourceSpell != 0 {
		if err := session.validateOwnerPetAuraReplay(ctx, petAuraSourceSpell); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
		session.applyAuraWithDuration(petAuraSourceSpell, 0)
		if err := session.validateOwnerPetAuraReplay(ctx, petAuraSourceSpell); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
		if err := session.replayOwnerPetAuraChange(ctx, petAuraSourceSpell); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
		session.removeAura(petAuraSourceSpell)
		if err := session.validateOwnerPetAuraRemoval(ctx, petAuraSourceSpell); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
	}
	if petFocusAuraSpell != 0 {
		if err := session.replayPetFocusAura(ctx, petFocusAuraSpell); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
	}
	if lfgDungeonID != 0 {
		if session.player == nil {
			session.logout()
			return recorder.Snapshot(), errors.New("LFG teleport replay requires an active player")
		}
		before := *session.player
		wasDungeon := false
		if server.Data != nil {
			if mapInfo, found, err := server.Data.Map(before.Map); err == nil && found {
				wasDungeon = mapInfo.IsDungeon()
			}
		}
		_, _, _, wasBattlefield := battlegroundTypeForMap(before.Map)
		wasTaxiing := before.TaxiPath != ""
		teleportTraceStart := len(recorder.Snapshot().Events)
		session.teleportToLFGDungeon(lfgDungeonID, true) // opcode path: entrance-only (LFGMgr.cpp:1550)
		if !wasDungeon && !wasBattlefield && !wasTaxiing && (session.bgData.JoinMap != before.Map || session.bgData.JoinX != before.X || session.bgData.JoinY != before.Y || session.bgData.JoinZ != before.Z || session.bgData.JoinO != before.Orientation) {
			session.logout()
			return recorder.Snapshot(), fmt.Errorf("LFG return point map=%d position=(%v,%v,%v,%v), want map=%d position=(%v,%v,%v,%v)", session.bgData.JoinMap, session.bgData.JoinX, session.bgData.JoinY, session.bgData.JoinZ, session.bgData.JoinO, before.Map, before.X, before.Y, before.Z, before.Orientation)
		}
		if !session.farTeleportPending || session.player.Map == before.Map {
			session.logout()
			return recorder.Snapshot(), errors.New("LFG replay did not enter the source far-teleport path")
		}
		teleportEvents := recorder.Snapshot().Events
		transferPendingIndex, newWorldIndex := -1, -1
		for index := teleportTraceStart; index < len(teleportEvents); index++ {
			event := teleportEvents[index]
			if event.Direction != protocoltrace.ServerToClient {
				continue
			}
			if event.Opcode == uint32(protocol.OpcodeSMSG_TRANSFER_PENDING) && transferPendingIndex < 0 {
				transferPendingIndex = index
			}
			if event.Opcode == uint32(protocol.OpcodeSMSG_NEW_WORLD) && newWorldIndex < 0 {
				newWorldIndex = index
			}
		}
		if transferPendingIndex < 0 || newWorldIndex <= transferPendingIndex {
			session.logout()
			return recorder.Snapshot(), errors.New("far teleport did not send TRANSFER_PENDING before NEW_WORLD")
		}
		worldportAckIndex := len(teleportEvents)
		recorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeMSG_MOVE_WORLDPORT_ACK), nil, "in-process-worldport-ack")
		if !session.completeWorldPort(ctx) || !session.worldReady.Load() || session.farTeleportPending {
			session.logout()
			return recorder.Snapshot(), errors.New("far teleport did not reconstruct the character after WORLDPORT_ACK")
		}
		teleportEvents = recorder.Snapshot().Events
		spellIndex, createIndex, worldStatesIndex := -1, -1, -1
		for index := worldportAckIndex + 1; index < len(teleportEvents); index++ {
			event := teleportEvents[index]
			if event.Direction != protocoltrace.ServerToClient {
				continue
			}
			if spellIndex < 0 && event.Opcode == uint32(protocol.OpcodeSMSG_INITIAL_SPELLS) {
				spellIndex = index
			}
			if createIndex < 0 && (event.Opcode == uint32(protocol.OpcodeSMSG_UPDATE_OBJECT) || event.Opcode == uint32(protocol.OpcodeSMSG_COMPRESSED_UPDATE_OBJECT)) {
				createIndex = index
			}
			if worldStatesIndex < 0 && event.Opcode == uint32(protocol.OpcodeSMSG_INIT_WORLD_STATES) {
				worldStatesIndex = index
			}
		}
		if spellIndex < 0 || createIndex <= spellIndex || worldStatesIndex <= createIndex {
			session.logout()
			return recorder.Snapshot(), errors.New("far teleport did not send source pre-map state, create update, and post-map world states in order")
		}
	}
	if instanceEntryID != 0 {
		if session.player == nil {
			session.logout()
			return recorder.Snapshot(), errors.New("instance-entry replay requires an active player")
		}
		oldMap, oldInstanceID := session.player.Map, session.player.InstanceID
		session.player.Map, session.player.InstanceID = instanceEntryMapID, instanceEntryID
		enteredAt := time.Now()
		session.recordInstanceEnterTime(ctx, enteredAt)
		session.player.Map, session.player.InstanceID = oldMap, oldInstanceID
		if session.instanceLockTimes[instanceEntryID] != enteredAt.Unix()+3600 {
			session.logout()
			return recorder.Snapshot(), fmt.Errorf("instance-entry replay release time=%d, want %d", session.instanceLockTimes[instanceEntryID], enteredAt.Unix()+3600)
		}
	}
	if petCooldownSpell != 0 {
		if session.player == nil || session.player.PetGUID == 0 {
			session.logout()
			return recorder.Snapshot(), errors.New("pet cooldown replay requires an active pet")
		}
		if session.player.PetGUID>>48 != 0xF140 || uint32(session.player.PetGUID>>24&0x00FFFFFF) != session.player.PetNumber || uint32(session.player.PetGUID&0x00FFFFFF) == 0 {
			session.logout()
			return recorder.Snapshot(), errors.New("pet runtime GUID does not contain the saved pet number and map counter")
		}
		motion, motionFound := session.petMotionForCast(session.player.PetGUID)
		if !motionFound || !session.petKnowsSpell(ctx, motion, petCooldownSpell) {
			session.logout()
			return recorder.Snapshot(), errors.New("pet cooldown replay pet motion or known spell was not restored")
		}
		spell, spellFound, spellErr := server.Data.Spell(petCooldownSpell)
		if spellErr != nil || !spellFound || spell.Attributes&spellAttributePassive != 0 || motion.GUID != session.player.PetGUID || isHarmfulSpell(spell) && !isSelfCastOnly(spell) {
			session.logout()
			return recorder.Snapshot(), errors.New("pet cooldown replay spell cannot target the current pet")
		}
		if spell.Category == 0 {
			session.logout()
			return recorder.Snapshot(), errors.New("pet cooldown replay spell has no DBC category")
		}
		categoryID := spell.Category
		server.motionMu.Lock()
		categoryEnd := motion.SpellCategoryCooldowns[categoryID]
		server.motionMu.Unlock()
		if !categoryEnd.After(time.Now()) {
			session.logout()
			return recorder.Snapshot(), errors.New("pet category cooldown was not restored from the database")
		}
		if !petSpellPacketHasCategoryCooldown(recorder.Snapshot(), session.player.PetGUID, categoryID) {
			session.logout()
			return recorder.Snapshot(), errors.New("pet cooldown was missing from the live SMSG_PET_SPELLS packet")
		}
		cast := protocol.NewBuffer(24)
		cast.WriteU64(session.player.PetGUID)
		cast.WriteU8(1)
		cast.WriteU32(petCooldownSpell)
		cast.WriteU8(0)
		cast.WriteU32(protocol.SpellTargetFlagUnit)
		cast.WritePackedGUID(session.player.PetGUID)
		target, targetErr := protocol.ReadSpellTargetData(protocol.NewReader(cast.Bytes()[14:]))
		if targetErr != nil || target.UnitGUID != session.player.PetGUID {
			session.logout()
			return recorder.Snapshot(), errors.New("pet cooldown replay target did not encode the current pet GUID")
		}
		recorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeCMSG_PET_CAST_SPELL), cast.Bytes(), "pet-category-cooldown-check")
		if !session.handlePetCastSpell(ctx, cast.Bytes()) {
			session.logout()
			return recorder.Snapshot(), errors.New("pet cooldown cast handler rejected the replay")
		}
		trace := recorder.Snapshot()
		categoryExpiryMatches := petCooldownExpiryClearsCategory(server, motion, petCooldownSpell, categoryID)
		session.logout()
		if !petCastFailedNotReady(trace, petCooldownSpell) {
			return trace, errors.New("pet cast did not return SPELL_FAILED_NOT_READY for the persisted cooldown")
		}
		if !categoryExpiryMatches {
			return trace, errors.New("expired pet spell cooldown retained its category lock")
		}
		return trace, nil
	}
	if petPowerSpell != 0 {
		if session.player == nil || session.player.PetGUID == 0 {
			session.logout()
			return recorder.Snapshot(), errors.New("pet power replay requires an active pet")
		}
		motion, motionFound := session.petMotionForCast(session.player.PetGUID)
		spell, spellFound, spellErr := server.Data.Spell(petPowerSpell)
		if !motionFound || spellErr != nil || !spellFound || !session.petKnowsSpell(ctx, motion, petPowerSpell) || spell.PowerType >= 7 || spell.PowerType == petPowerTypeHealth {
			session.logout()
			return recorder.Snapshot(), errors.New("pet power replay pet motion, known spell, or supported power type was not restored")
		}
		server.motionMu.Lock()
		_, maximum, _, validPower, _ := petSpellPowerState(motion, spell.PowerType)
		server.motionMu.Unlock()
		cost := ResolvePetSpellPowerCost(spell, maximum, motion.MaxHealth)
		if !validPower || cost == 0 || cost >= maximum {
			session.logout()
			return recorder.Snapshot(), errors.New("pet power replay spell has no affordable DBC resource cost")
		}
		server.motionMu.Lock()
		originalPower := motion.Powers[spell.PowerType]
		originalMana := motion.Mana
		originalLastSpell := motion.LastSpell
		originalSpellCooldowns := make(map[uint32]time.Time, len(motion.SpellCooldowns))
		for id, value := range motion.SpellCooldowns {
			originalSpellCooldowns[id] = value
		}
		originalCategoryCooldowns := make(map[uint32]time.Time, len(motion.SpellCategoryCooldowns))
		for id, value := range motion.SpellCategoryCooldowns {
			originalCategoryCooldowns[id] = value
		}
		originalCooldownCategories := make(map[uint32]uint32, len(motion.SpellCooldownCategories))
		for id, value := range motion.SpellCooldownCategories {
			originalCooldownCategories[id] = value
		}
		originalCategoryEnds := make(map[uint32]time.Time, len(motion.SpellCooldownCategoryEnds))
		for id, value := range motion.SpellCooldownCategoryEnds {
			originalCategoryEnds[id] = value
		}
		motion.Powers[spell.PowerType] = cost - 1
		if spell.PowerType == 0 {
			motion.Mana = cost - 1
		}
		server.motionMu.Unlock()
		if session.checkPetSpellPower(motion, spell, 0, false) {
			server.motionMu.Lock()
			motion.Powers[spell.PowerType], motion.Mana, motion.LastSpell = originalPower, originalMana, originalLastSpell
			motion.SpellCooldowns, motion.SpellCategoryCooldowns = originalSpellCooldowns, originalCategoryCooldowns
			motion.SpellCooldownCategories, motion.SpellCooldownCategoryEnds = originalCooldownCategories, originalCategoryEnds
			server.motionMu.Unlock()
			session.logout()
			return recorder.Snapshot(), errors.New("pet power replay accepted a cast with insufficient resource")
		}
		server.motionMu.Lock()
		motion.Powers[spell.PowerType] = maximum
		if spell.PowerType == 0 {
			motion.Mana = maximum
		}
		server.motionMu.Unlock()
		spell.Effects = [3]wotlk.SpellEffect{}
		target := protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnit, UnitGUID: motion.GUID}
		if !session.executePetSpell(ctx, motion, spell, 0, target) {
			server.motionMu.Lock()
			motion.Powers[spell.PowerType], motion.Mana, motion.LastSpell = originalPower, originalMana, originalLastSpell
			motion.SpellCooldowns, motion.SpellCategoryCooldowns = originalSpellCooldowns, originalCategoryCooldowns
			motion.SpellCooldownCategories, motion.SpellCooldownCategoryEnds = originalCooldownCategories, originalCategoryEnds
			server.motionMu.Unlock()
			session.logout()
			return recorder.Snapshot(), errors.New("pet power replay spell executor rejected the cast")
		}
		trace := recorder.Snapshot()
		expectedPower := maximum - cost
		server.motionMu.Lock()
		actualPower := motion.Powers[spell.PowerType]
		motion.Powers[spell.PowerType], motion.Mana, motion.LastSpell = originalPower, originalMana, originalLastSpell
		motion.SpellCooldowns, motion.SpellCategoryCooldowns = originalSpellCooldowns, originalCategoryCooldowns
		motion.SpellCooldownCategories, motion.SpellCooldownCategoryEnds = originalCooldownCategories, originalCategoryEnds
		server.motionMu.Unlock()
		session.logout()
		if actualPower != expectedPower || !petSpellGoPowerMatches(trace, petPowerSpell, motion.GUID, expectedPower) || !petCastFailedWithResult(trace, petPowerSpell, petSpellFailedNoPower) {
			return trace, fmt.Errorf("pet resource replay state=%d want=%d; spell-go power or no-power rejection mismatch", actualPower, expectedPower)
		}
		return trace, nil
	}
	if petXPAward != 0 {
		if session.player == nil || session.player.PetGUID == 0 {
			session.logout()
			return recorder.Snapshot(), errors.New("pet XP replay requires an active pet")
		}
		server.motionMu.Lock()
		motion := server.findCreatureMotionLocked(session.player.Map, session.player.InstanceID, session.player.PetGUID)
		if motion == nil || motion.PetType != 1 || motion.Health == 0 {
			server.motionMu.Unlock()
			session.logout()
			return recorder.Snapshot(), errors.New("pet XP replay requires a living hunter pet")
		}
		petID, oldLevel, oldXP, currentNextXP := motion.PetID, motion.Level, motion.Experience, motion.PetNextLevelXP
		server.motionMu.Unlock()
		maxLevel := server.Config.MaxPlayerLevel
		if ownerLevel := uint32(session.player.Level); ownerLevel < maxLevel {
			maxLevel = ownerLevel
		}
		xpForLevel := make([]uint32, len(xpCurve))
		copy(xpForLevel, xpCurve[:])
		for level := uint32(1); level < uint32(len(xpForLevel)); level++ {
			xpForLevel[level] = server.xpForLevel(ctx, level)
		}
		expectedLevel, expectedXP, _ := AdvanceHunterPetExperience(oldLevel, oldXP, petXPAward, maxLevel, currentNextXP, xpForLevel)
		eventsBefore := len(recorder.Snapshot().Events)
		session.giveHunterPetXP(ctx, petXPAward)
		trace := recorder.Snapshot()
		server.motionMu.Lock()
		actualLevel, actualXP := motion.Level, motion.Experience
		server.motionMu.Unlock()
		updatedPet := false
		for _, event := range trace.Events[eventsBefore:] {
			if event.Direction == protocoltrace.ServerToClient && event.Opcode == uint32(protocol.OpcodeSMSG_UPDATE_OBJECT) {
				updatedPet = true
				break
			}
		}
		session.logout()
		var savedLevel, savedXP int64
		if err := server.CharactersStore.DB.QueryRowContext(ctx, "SELECT level, exp FROM character_pet WHERE id = ? AND owner = ?", petID, guid).Scan(&savedLevel, &savedXP); err != nil {
			return recorder.Snapshot(), err
		}
		if expectedLevel == oldLevel && expectedXP == oldXP || actualLevel != expectedLevel || actualXP != expectedXP || uint32(savedLevel) != expectedLevel || uint32(savedXP) != expectedXP || !updatedPet {
			return recorder.Snapshot(), fmt.Errorf("pet XP replay mismatch expected=(%d,%d) actual=(%d,%d) saved=(%d,%d) update=%t", expectedLevel, expectedXP, actualLevel, actualXP, savedLevel, savedXP, updatedPet)
		}
		return recorder.Snapshot(), nil
	}
	if petFeedSpell != 0 {
		spell, found, err := server.Data.Spell(petFeedSpell)
		if err != nil || !found || !session.hasActiveSpell(petFeedSpell) {
			session.logout()
			return recorder.Snapshot(), errors.New("pet feed replay spell was not loaded and learned")
		}
		var feedEffect *wotlk.SpellEffect
		for index := range spell.Effects {
			if spell.Effects[index].Effect == 101 {
				feedEffect = &spell.Effects[index]
				break
			}
		}
		if feedEffect == nil || feedEffect.TriggerSpell == 0 {
			session.logout()
			return recorder.Snapshot(), errors.New("pet feed replay spell has no feed effect or triggered spell")
		}
		var originalItemCount int64
		if err := server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT count FROM item_instance WHERE guid = ?), 0)", int64(petFoodGUID)).Scan(&originalItemCount); err != nil || originalItemCount <= 0 {
			session.logout()
			return recorder.Snapshot(), errors.New("pet feed replay food item was not present")
		}
		beforeFeed, failure := session.checkPetFood(ctx, petFoodGUID)
		if failure != 0 {
			session.logout()
			return recorder.Snapshot(), fmt.Errorf("pet feed fixture rejected with source cast result %d", failure)
		}
		server.motionMu.Lock()
		motion := server.findCreatureMotionLocked(session.player.Map, session.player.InstanceID, beforeFeed.PetGUID)
		if motion == nil || motion.Health == 0 {
			server.motionMu.Unlock()
			session.logout()
			return recorder.Snapshot(), errors.New("pet feed replay requires a living pet")
		}
		beforeHappiness := motion.Happiness
		beforePetType, beforePetID, beforePowerType := motion.PetType, motion.PetID, motion.PowerType
		beforeMaxHappiness := motion.MaxPowers[4]
		petGUID := motion.GUID
		server.motionMu.Unlock()
		cast := protocol.NewBuffer(32)
		cast.WriteU8(1)
		cast.WriteU32(petFeedSpell)
		cast.WriteU8(0)
		protocol.WriteSpellTargetData(cast, protocol.SpellTargetData{Flags: protocol.SpellTargetFlagItemWireMask, ItemGUID: petFoodGUID})
		recorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeCMSG_CAST_SPELL), cast.Bytes(), "pet-feed-item-target")
		if !session.handleCastSpell(ctx, cast.Bytes()) {
			session.logout()
			return recorder.Snapshot(), errors.New("pet feed cast handler rejected the replay packet")
		}
		server.motionMu.Lock()
		castMotion := server.findCreatureMotionLocked(session.player.Map, session.player.InstanceID, petGUID)
		castPetType, castPetID, castMaxHappiness := uint8(0), uint32(0), uint32(0)
		if castMotion != nil {
			castPetType, castPetID, castMaxHappiness = castMotion.PetType, castMotion.PetID, castMotion.MaxPowers[4]
		}
		server.motionMu.Unlock()
		deadline := time.Now().Add(2 * time.Second)
		var aura *activeAura
		for aura == nil && time.Now().Before(deadline) {
			server.auraMu.Lock()
			aura = server.activeCreatureAuras[creatureAuraKeyForMotion(castMotion)][feedEffect.TriggerSpell]
			if aura != nil && aura.TickTimer != nil {
				aura.TickTimer.Stop()
				aura.TickTimer = nil
			}
			server.auraMu.Unlock()
			if aura == nil {
				time.Sleep(10 * time.Millisecond)
			}
		}
		if aura == nil || aura.AuraType != 24 || aura.MiscValue != 4 || aura.Amount != beforeFeed.Benefit {
			session.logout()
			return recorder.Snapshot(), errors.New("pet feed triggered happiness aura did not match the DBC benefit")
		}
		if !session.executePeriodicTickOnCreature(aura) {
			session.logout()
			return recorder.Snapshot(), errors.New("pet feed happiness aura tick was rejected")
		}
		trace := recorder.Snapshot()
		server.motionMu.Lock()
		motion = server.findCreatureMotionLocked(session.player.Map, session.player.InstanceID, petGUID)
		afterHappiness := uint32(0)
		afterPower, maxHappiness := uint32(0), uint32(0)
		afterPetType, afterPetID, afterPowerType := uint8(0), uint32(0), uint32(0)
		if motion != nil {
			afterHappiness = motion.Happiness
			afterPower, maxHappiness = motion.Powers[4], motion.MaxPowers[4]
			afterPetType, afterPetID, afterPowerType = motion.PetType, motion.PetID, motion.PowerType
		}
		server.motionMu.Unlock()
		var remainingCount, remainingInventoryRows int64
		if err := server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE((SELECT count FROM item_instance WHERE guid = ?), 0)", int64(petFoodGUID)).Scan(&remainingCount); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
		if err := server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_inventory WHERE guid = ? AND item = ?", guid, int64(petFoodGUID)).Scan(&remainingInventoryRows); err != nil {
			session.logout()
			return recorder.Snapshot(), err
		}
		session.logout()
		var savedHappiness int64
		if err := server.CharactersStore.DB.QueryRowContext(ctx, "SELECT curhappiness FROM character_pet WHERE id = ? AND owner = ?", beforeFeed.PetID, guid).Scan(&savedHappiness); err != nil {
			return recorder.Snapshot(), err
		}
		updatedPacket := false
		spellLogPacket := false
		for _, event := range trace.Events {
			if event.Direction != protocoltrace.ServerToClient {
				continue
			}
			if event.Opcode == uint32(protocol.OpcodeSMSG_UPDATE_OBJECT) {
				updatedPacket = true
			}
			if event.Opcode == uint32(protocol.OpcodeSMSG_SPELLLOGEXECUTE) {
				spellLogPacket = true
			}
		}
		expectedRemainingCount := originalItemCount - 1
		expectedInventoryRows := int64(1)
		if expectedRemainingCount == 0 {
			expectedInventoryRows = 0
		}
		if afterHappiness != beforeHappiness+beforeFeed.Benefit || uint32(savedHappiness) != afterHappiness || remainingCount != expectedRemainingCount || remainingInventoryRows != expectedInventoryRows || !updatedPacket || !spellLogPacket {
			return trace, fmt.Errorf("pet feed replay mismatch happiness=%d->%d power=%d/%d pet-before=(type:%d id:%d power:%d max-happiness:%d) pet-after-cast=(type:%d id:%d max-happiness:%d) pet-after-tick=(type:%d id:%d power:%d) aura=(target:%d type:%d misc:%d amount:%d) saved=%d item-count=%d->%d inventory-rows=%d update=%t spell-log=%t", beforeHappiness, afterHappiness, afterPower, maxHappiness, beforePetType, beforePetID, beforePowerType, beforeMaxHappiness, castPetType, castPetID, castMaxHappiness, afterPetType, afterPetID, afterPowerType, aura.TargetGUID, aura.AuraType, aura.MiscValue, aura.Amount, savedHappiness, originalItemCount, remainingCount, remainingInventoryRows, updatedPacket, spellLogPacket)
		}
		return trace, nil
	}
	if err := session.completeLogout(ctx); err != nil {
		return recorder.Snapshot(), fmt.Errorf("complete character logout: %w", err)
	}
	return recorder.Snapshot(), nil
}

func (s *session) validateCritterPetLoginReplay(ctx context.Context) error {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.player == nil {
		return errors.New("critter pet replay requires an active login session")
	}
	var petID, entry int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT id, entry FROM character_pet WHERE owner = ? AND slot = 0", s.playerGUID).Scan(&petID, &entry); err != nil {
		return fmt.Errorf("read active critter pet replay row: %w", err)
	}
	var creatureType int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT type FROM creature_template WHERE entry = ?", entry).Scan(&creatureType); err != nil {
		return fmt.Errorf("read critter pet replay template: %w", err)
	}
	if uint32(creatureType) != creatureTypeCritter {
		return fmt.Errorf("pet %d template type=%d, want critter type %d", petID, creatureType, creatureTypeCritter)
	}
	if s.player.PetGUID != 0 || s.player.PetNumber != 0 {
		return errors.New("critter login populated controlled-pet owner fields")
	}
	for _, event := range s.server.TraceRecorder.Snapshot().Events {
		if event.Direction == protocoltrace.ServerToClient && event.Opcode == uint32(protocol.OpcodeSMSG_PET_SPELLS) {
			return errors.New("critter login sent a controlled-pet spell bar")
		}
	}
	return nil
}

func (s *session) replayNearTeleport(ctx context.Context, target replayTeleportTarget) error {
	if s == nil || s.server == nil || s.server.TraceRecorder == nil || s.player == nil || target.Map != s.player.Map || !validTrinityMapCoordinates(target.X, target.Y, target.Z, target.Orientation) {
		return errors.New("near-teleport replay requires a valid same-map destination")
	}
	if s.player.TransportGUID != 0 {
		return errors.New("near-teleport replay requires a passenger-free starting state")
	}
	old := *s.player
	start := len(s.server.TraceRecorder.Snapshot().Events)
	if !s.teleportTo(target.Map, target.X, target.Y, target.Z, target.Orientation) {
		return errors.New("near teleport request was rejected")
	}
	if !s.nearTeleportPending || s.player.X != old.X || s.player.Y != old.Y || s.player.Z != old.Z || s.player.Orientation != old.Orientation {
		return errors.New("near teleport committed before client acknowledgement")
	}
	move := protocol.NewBuffer(64)
	writeMovementInfo(move, movementInfo{GUID: s.playerGUID, Flags: movementForward, Time: 1, X: target.X + 1, Y: target.Y, Z: target.Z, Orientation: target.Orientation})
	s.server.TraceRecorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeMSG_MOVE_HEARTBEAT), move.Bytes(), "near-teleport-movement-before-ack")
	if !s.handleMovement(ctx, uint32(protocol.OpcodeMSG_MOVE_HEARTBEAT), move.Bytes()) || !s.nearTeleportPending || s.player.X != old.X || s.player.Y != old.Y {
		return errors.New("movement changed player state while near teleport ACK was pending")
	}
	events := s.server.TraceRecorder.Snapshot().Events
	selfIndex := -1
	for index := start; index < len(events); index++ {
		if events[index].Direction == protocoltrace.ServerToClient && events[index].Opcode == uint32(protocol.OpcodeMSG_MOVE_TELEPORT_ACK) {
			selfIndex = index
			break
		}
	}
	if selfIndex < 0 {
		return errors.New("near teleport did not send a self MSG_MOVE_TELEPORT_ACK")
	}
	payload, err := base64.StdEncoding.DecodeString(events[selfIndex].Payload)
	if err != nil {
		return err
	}
	b := protocol.NewReader(payload)
	guid, err := b.ReadPackedGUID()
	if err != nil || guid != s.playerGUID {
		return fmt.Errorf("near teleport ACK GUID=%d, want %d (err=%v)", guid, s.playerGUID, err)
	}
	sequence, err := b.ReadU32()
	if err != nil || sequence != 0 {
		return fmt.Errorf("near teleport ACK sequence=%d, want 0 (err=%v)", sequence, err)
	}
	movement, err := readMovementInfo(b)
	if err != nil || movement.X != target.X || movement.Y != target.Y || movement.Z != target.Z || movement.Orientation != target.Orientation {
		return fmt.Errorf("near teleport movement=%+v, want destination %+v (err=%v)", movement, target, err)
	}
	wrongAck := protocol.NewBuffer(16)
	wrongAck.WritePackedGUID(s.playerGUID ^ 1)
	wrongAck.WriteU32(0)
	wrongAck.WriteU32(0)
	s.server.TraceRecorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeMSG_MOVE_TELEPORT_ACK), wrongAck.Bytes(), "near-teleport-wrong-guid-ack")
	if !s.handleMoveTeleportAck(ctx, wrongAck.Bytes()) || !s.nearTeleportPending || s.player.X != old.X || s.player.Y != old.Y {
		return errors.New("near teleport accepted an ACK from a different player GUID")
	}
	ack := protocol.NewBuffer(16)
	ack.WritePackedGUID(s.playerGUID)
	ack.WriteU32(0)
	ack.WriteU32(0)
	s.server.TraceRecorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeMSG_MOVE_TELEPORT_ACK), ack.Bytes(), "near-teleport-ack")
	if !s.handleMoveTeleportAck(ctx, ack.Bytes()) || s.nearTeleportPending || s.player.X != target.X || s.player.Y != target.Y || s.player.Z != target.Z || s.player.Orientation != target.Orientation {
		return errors.New("matching near-teleport ACK did not commit the destination")
	}
	var savedMap uint32
	var savedX, savedY, savedZ, savedOrientation float32
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT map, position_x, position_y, position_z, orientation FROM characters WHERE guid = ?", s.playerGUID).Scan(&savedMap, &savedX, &savedY, &savedZ, &savedOrientation); err != nil {
		return err
	}
	if savedMap != target.Map || savedX != target.X || savedY != target.Y || savedZ != target.Z || savedOrientation != target.Orientation {
		return fmt.Errorf("saved near-teleport location %d (%.3f,%.3f,%.3f,%.3f) does not match destination", savedMap, savedX, savedY, savedZ, savedOrientation)
	}
	return nil
}

func (s *session) replayFarTeleport(ctx context.Context, target replayTeleportTarget) error {
	if s == nil || s.server == nil || s.server.TraceRecorder == nil || s.player == nil || target.Map == s.player.Map || !validMovementPosition(target.X, target.Y, target.Z, target.Orientation) {
		return errors.New("far-teleport replay requires a valid cross-map destination")
	}
	if s.player.TransportGUID != 0 {
		return errors.New("far-teleport replay requires a passenger-free starting state")
	}
	petGUIDBefore, petNumberBefore := s.player.PetGUID, s.activePetNumber()
	petMapBefore, petInstanceBefore := s.player.Map, s.player.InstanceID
	start := len(s.server.TraceRecorder.Snapshot().Events)
	if !s.teleportTo(target.Map, target.X, target.Y, target.Z, target.Orientation) {
		return errors.New("far teleport request was rejected")
	}
	if !s.farTeleportPending || s.player.Map != target.Map {
		return errors.New("cross-map teleport did not enter far-transfer state")
	}
	petResummonNumber := s.temporaryUnsummonedPetNumber
	if petGUIDBefore != 0 && (s.player.PetGUID != 0 || s.server.findCreatureMotion(petMapBefore, petInstanceBefore, petGUIDBefore) != nil) {
		return errors.New("far teleport did not temporarily remove the active pet from the source map")
	}
	if petResummonNumber != 0 && petResummonNumber != petNumberBefore {
		return fmt.Errorf("far teleport queued pet number %d, want %d", petResummonNumber, petNumberBefore)
	}
	events := s.server.TraceRecorder.Snapshot().Events
	transferIndex, worldIndex := -1, -1
	for index := start; index < len(events); index++ {
		event := events[index]
		if event.Direction != protocoltrace.ServerToClient {
			continue
		}
		if event.Opcode == uint32(protocol.OpcodeSMSG_TRANSFER_PENDING) && transferIndex < 0 {
			transferIndex = index
		}
		if event.Opcode == uint32(protocol.OpcodeSMSG_NEW_WORLD) && worldIndex < 0 {
			worldIndex = index
		}
	}
	if transferIndex < 0 || worldIndex <= transferIndex {
		return errors.New("far transfer did not send TRANSFER_PENDING before NEW_WORLD")
	}
	worldPayload, err := base64.StdEncoding.DecodeString(events[worldIndex].Payload)
	if err != nil {
		return err
	}
	worldReader := protocol.NewReader(worldPayload)
	worldMap, err := worldReader.ReadU32()
	if err != nil || worldMap != target.Map {
		return fmt.Errorf("SMSG_NEW_WORLD map=%d, want %d (err=%v)", worldMap, target.Map, err)
	}
	for _, expected := range []float32{target.X, target.Y, target.Z, target.Orientation} {
		actual, readErr := worldReader.ReadF32()
		if readErr != nil || actual != expected {
			return fmt.Errorf("SMSG_NEW_WORLD position=%v, want %v (err=%v)", actual, expected, readErr)
		}
	}
	if worldReader.Remaining() != 0 {
		return fmt.Errorf("SMSG_NEW_WORLD has %d trailing bytes", worldReader.Remaining())
	}
	s.server.TraceRecorder.Record(protocoltrace.ClientToServer, uint32(protocol.OpcodeMSG_MOVE_WORLDPORT_ACK), nil, "in-process-worldport-ack")
	ackIndex := len(s.server.TraceRecorder.Snapshot().Events) - 1
	if !s.completeWorldPort(ctx) || !s.worldReady.Load() || s.farTeleportPending || s.player.Map != target.Map || s.player.X != target.X || s.player.Y != target.Y || s.player.Z != target.Z || s.player.Orientation != target.Orientation {
		return errors.New("WORLDPORT_ACK did not reconstruct the player on the destination map")
	}
	if petResummonNumber != 0 {
		if s.activePetNumber() != petResummonNumber || s.player.PetGUID == 0 || s.temporaryUnsummonedPetNumber != 0 {
			return fmt.Errorf("WORLDPORT_ACK did not restore pet %d", petResummonNumber)
		}
		motion := s.server.findCreatureMotion(target.Map, s.player.InstanceID, s.player.PetGUID)
		if motion == nil || motion.OwnerGUID != s.playerGUID || motion.PetID != petResummonNumber || s.server.findCreatureMotion(petMapBefore, petInstanceBefore, petGUIDBefore) != nil {
			return fmt.Errorf("WORLDPORT_ACK pet runtime scope mismatch: new=%+v old=%+v", motion, s.server.findCreatureMotion(petMapBefore, petInstanceBefore, petGUIDBefore))
		}
	}
	events = s.server.TraceRecorder.Snapshot().Events
	spellIndex, createIndex, worldStatesIndex, timeSyncIndex, loginEffectIndex, petSpellsIndex, loginEffectCount := -1, -1, -1, -1, -1, -1, 0
	for index := ackIndex + 1; index < len(events); index++ {
		event := events[index]
		if event.Direction != protocoltrace.ServerToClient {
			continue
		}
		if spellIndex < 0 && event.Opcode == uint32(protocol.OpcodeSMSG_INITIAL_SPELLS) {
			spellIndex = index
		}
		if createIndex < 0 && (event.Opcode == uint32(protocol.OpcodeSMSG_UPDATE_OBJECT) || event.Opcode == uint32(protocol.OpcodeSMSG_COMPRESSED_UPDATE_OBJECT)) {
			createIndex = index
		}
		if petSpellsIndex < 0 && event.Opcode == uint32(protocol.OpcodeSMSG_PET_SPELLS) {
			petSpellsIndex = index
		}
		if worldStatesIndex < 0 && event.Opcode == uint32(protocol.OpcodeSMSG_INIT_WORLD_STATES) {
			worldStatesIndex = index
		}
		if timeSyncIndex < 0 && event.Opcode == uint32(protocol.OpcodeSMSG_TIME_SYNC_REQ) {
			timeSyncIndex = index
		}
		if event.Opcode == uint32(protocol.OpcodeSMSG_SPELL_GO) {
			payload, err := base64.StdEncoding.DecodeString(event.Payload)
			if err != nil {
				return err
			}
			reader := protocol.NewReader(payload)
			casterGUID, err := reader.ReadPackedGUID()
			if err != nil {
				return err
			}
			if _, err := reader.ReadPackedGUID(); err != nil {
				return err
			}
			if _, err := reader.ReadU8(); err != nil {
				return err
			}
			spellID, err := reader.ReadU32()
			if err != nil {
				return err
			}
			if spellID == 836 && casterGUID == s.playerGUID {
				loginEffectCount++
				loginEffectIndex = index
			}
		}
	}
	if spellIndex <= ackIndex || createIndex <= spellIndex || worldStatesIndex <= createIndex || timeSyncIndex <= worldStatesIndex || loginEffectCount != 1 || loginEffectIndex <= timeSyncIndex {
		return errors.New("far-transfer login reconstruction packet order differs from source")
	}
	if petResummonNumber != 0 && petSpellsIndex <= ackIndex {
		return fmt.Errorf("WORLDPORT_ACK did not send pet spells for restored pet %d", petResummonNumber)
	}
	return nil
}

func (s *session) replayQuestRewardTwice(ctx context.Context, questID uint32) error {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.TraceRecorder == nil || questID == 0 {
		return errors.New("quest reward replay requires an isolated logged-in session")
	}
	state, err := s.loadQuestRewardPersistenceState(ctx, questID)
	if err != nil {
		return fmt.Errorf("load quest reward persistence state: %w", err)
	}
	if !state.Rewarded {
		return fmt.Errorf("quest %d does not use a permanent rewarded status", questID)
	}
	view, err := s.loadQuestRewardView(ctx, questID)
	if err != nil {
		return fmt.Errorf("load quest reward replay data: %w", err)
	}
	if len(view.RequiredItems) != 0 {
		return fmt.Errorf("quest %d requires items and is not suitable for the isolated reward replay", questID)
	}
	var giverEntry uint32
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature_questender WHERE quest = ? ORDER BY id LIMIT 1", questID).Scan(&giverEntry); err != nil {
		return fmt.Errorf("quest %d has no creature quest ender for replay: %w", questID, err)
	}
	if giverEntry == 0 {
		return fmt.Errorf("quest %d has a zero creature quest ender", questID)
	}
	giverGUID := uint64(giverEntry) << 24
	if _, found := s.questGiverEnder(ctx, giverGUID, questID); !found {
		return fmt.Errorf("quest %d creature ender %d did not resolve", questID, giverEntry)
	}
	complete := protocol.NewBuffer(12)
	complete.WriteU64(giverGUID)
	complete.WriteU32(questID)
	if !s.handleQuestgiverCompleteQuest(ctx, complete.Bytes()) {
		return fmt.Errorf("quest %d complete request was rejected", questID)
	}
	events := s.server.TraceRecorder.Snapshot().Events
	offerReward := false
	for _, event := range events {
		if event.Direction != protocoltrace.ServerToClient {
			continue
		}
		offerReward = offerReward || event.Opcode == uint32(protocol.OpcodeSMSG_QUEST_GIVER_OFFER_REWARD_MESSAGE)
	}
	if !offerReward {
		return fmt.Errorf("completed quest %d did not offer its first reward", questID)
	}
	choose := protocol.NewBuffer(16)
	choose.WriteU64(giverGUID)
	choose.WriteU32(questID)
	choose.WriteU32(0)
	if !s.handleQuestgiverChooseReward(ctx, choose.Bytes()) {
		return fmt.Errorf("quest %d first reward choice was rejected", questID)
	}
	status, err := s.characterQuestStatus(ctx, questID)
	if err != nil || (status != 0 && status != questStatusRewarded) {
		return fmt.Errorf("quest %d remained active after reward: status=%d err=%v", questID, status, err)
	}
	for _, entry := range s.player.QuestLog {
		if entry.QuestID == questID {
			return fmt.Errorf("quest %d remained in the in-memory quest log after reward", questID)
		}
	}
	if !s.isQuestRewarded(ctx, questID) {
		return fmt.Errorf("quest %d did not persist its rewarded state after the first reward", questID)
	}
	readRewardState := func() ([4]int64, error) {
		var values [4]int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT money, xp, level FROM characters WHERE guid = ?", s.playerGUID).Scan(&values[0], &values[1], &values[2]); err != nil {
			return values, err
		}
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_inventory WHERE guid = ?", s.playerGUID).Scan(&values[3]); err != nil {
			return values, err
		}
		return values, nil
	}
	firstRewardState, err := readRewardState()
	if err != nil {
		return fmt.Errorf("read first quest reward state: %w", err)
	}
	eventStart := len(s.server.TraceRecorder.Snapshot().Events)
	if !s.handleQuestgiverCompleteQuest(ctx, complete.Bytes()) {
		return fmt.Errorf("quest %d reopened complete request was rejected", questID)
	}
	events = s.server.TraceRecorder.Snapshot().Events
	requestItems, offerReward := false, false
	for _, event := range events[eventStart:] {
		if event.Direction != protocoltrace.ServerToClient {
			continue
		}
		requestItems = requestItems || event.Opcode == uint32(protocol.OpcodeSMSG_QUESTGIVER_REQUEST_ITEMS)
		offerReward = offerReward || event.Opcode == uint32(protocol.OpcodeSMSG_QUEST_GIVER_OFFER_REWARD_MESSAGE)
	}
	if !requestItems || offerReward {
		return fmt.Errorf("quest %d re-opened with a reward offer after being claimed", questID)
	}
	request := protocol.NewBuffer(12)
	request.WriteU64(giverGUID)
	request.WriteU32(questID)
	eventStart = len(events)
	if !s.handleQuestgiverRequestReward(ctx, request.Bytes()) || !s.handleQuestgiverChooseReward(ctx, choose.Bytes()) {
		return fmt.Errorf("quest %d duplicate reward request was rejected by the handler", questID)
	}
	if len(s.server.TraceRecorder.Snapshot().Events) != eventStart {
		return fmt.Errorf("quest %d duplicate reward attempt emitted reward packets", questID)
	}
	secondRewardState, err := readRewardState()
	if err != nil {
		return fmt.Errorf("read repeated quest reward state: %w", err)
	}
	if firstRewardState != secondRewardState {
		return fmt.Errorf("quest %d changed reward state twice: first=%v second=%v", questID, firstRewardState, secondRewardState)
	}
	return nil
}

func (s *session) validateOwnerPetAuraReplay(ctx context.Context, ownerSpellID uint32) error {
	if s == nil || s.server == nil || s.server.Data == nil || s.player == nil || s.player.PetGUID == 0 {
		return errors.New("owner pet-aura replay requires an active pet")
	}
	ownerSpell, found, err := s.server.Data.Spell(ownerSpellID)
	if err != nil || !found {
		return errors.New("owner pet-aura replay source spell is missing from DBC")
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID)
	s.server.motionMu.Unlock()
	if motion == nil {
		return errors.New("owner pet-aura replay pet motion is missing")
	}
	validated := 0
	for index, effect := range ownerSpell.Effects {
		if effect.Effect != 3 && (effect.Effect != 6 || effect.Aura != 4) {
			continue
		}
		key := ownerPetAuraKey{SpellID: ownerSpellID, EffectIndex: uint8(index)}
		s.ownerPetAuraMu.Lock()
		source, sourceFound := s.ownerPetAuraSources[key]
		s.ownerPetAuraMu.Unlock()
		if !sourceFound {
			continue
		}
		auraSpellID := source.auraForPet(motion.Entry)
		if auraSpellID == 0 {
			continue
		}
		s.server.auraMu.Lock()
		petKey := creatureAuraKeyForMotion(motion)
		current := s.server.activeCreatureAuras[petKey][auraSpellID]
		var aura activeAura
		if current != nil {
			aura = *current
		}
		s.server.auraMu.Unlock()
		if current == nil || !aura.OwnerPetAura || aura.OwnerPetAuraSourceSpell != ownerSpellID || aura.OwnerPetAuraSourceEffect != uint8(index) {
			return fmt.Errorf("owner pet-aura replay missing derived spell %d for source %d effect %d", auraSpellID, ownerSpellID, index)
		}
		auraSpell, found, err := s.server.Data.Spell(auraSpellID)
		if err != nil || !found || aura.EffectMask != PetAuraEffectMask(auraSpell) {
			return fmt.Errorf("owner pet-aura replay spell %d has incomplete effect mask %d", auraSpellID, aura.EffectMask)
		}
		for effectIndex, effect := range auraSpell.Effects {
			if aura.EffectMask&(1<<uint(effectIndex)) == 0 {
				continue
			}
			if auraSpellID == 35696 && effectIndex == 0 {
				expected := ResolveOwnerPetAuraAmount(auraSpellID, uint8(effectIndex), effect.BasePoints, aura.OwnerPetAuraSourceDamage, motion.Stats)
				if aura.Amounts[effectIndex] != expected {
					return fmt.Errorf("owner pet-aura replay Demonic Knowledge amount=%d, want %d", aura.Amounts[effectIndex], expected)
				}
			} else {
				minValue, maxValue := effect.CalcValueRangeForLevel(auraSpell, uint32(motion.Level))
				if aura.Amounts[effectIndex] < minValue || aura.Amounts[effectIndex] > maxValue {
					return fmt.Errorf("owner pet-aura replay spell %d effect %d amount=%d, want range [%d,%d]", auraSpellID, effectIndex, aura.Amounts[effectIndex], minValue, maxValue)
				}
			}
			if aura.BaseAmounts[effectIndex] != effect.BasePoints {
				return fmt.Errorf("owner pet-aura replay spell %d effect %d base=%d, want %d", auraSpellID, effectIndex, aura.BaseAmounts[effectIndex], effect.BasePoints)
			}
		}
		validated++
	}
	if validated == 0 {
		return fmt.Errorf("owner pet-aura replay source spell %d mapped no aura to pet entry %d", ownerSpellID, motion.Entry)
	}
	return nil
}

func (s *session) validateOwnerPetAuraRemoval(ctx context.Context, ownerSpellID uint32) error {
	if s == nil || s.server == nil || s.player == nil || s.player.PetGUID == 0 {
		return errors.New("owner pet-aura removal replay requires an active pet")
	}
	motion, ok := s.petMotionForCast(s.player.PetGUID)
	if !ok {
		return errors.New("owner pet-aura removal replay pet motion is missing")
	}
	spell, found, err := s.server.Data.Spell(ownerSpellID)
	if err != nil || !found {
		return errors.New("owner pet-aura removal source spell is missing from DBC")
	}
	for index, effect := range spell.Effects {
		if effect.Effect != 3 && (effect.Effect != 6 || effect.Aura != 4) {
			continue
		}
		key := ownerPetAuraKey{SpellID: ownerSpellID, EffectIndex: uint8(index)}
		s.ownerPetAuraMu.Lock()
		_, sourceStillRegistered := s.ownerPetAuraSources[key]
		s.ownerPetAuraMu.Unlock()
		if sourceStillRegistered {
			return fmt.Errorf("owner pet-aura removal left source %d effect %d registered", ownerSpellID, index)
		}
		if source, found := s.readOwnerPetAuraSource(ctx, ownerSpellID, uint8(index)); found {
			if auraSpellID := source.auraForPet(motion.Entry); auraSpellID != 0 {
				s.server.auraMu.Lock()
				petKey := creatureAuraKeyForMotion(motion)
				aura := s.server.activeCreatureAuras[petKey][auraSpellID]
				stillActive := aura != nil && aura.OwnerPetAura && aura.OwnerPetAuraSourceSpell == ownerSpellID && aura.OwnerPetAuraSourceEffect == uint8(index)
				s.server.auraMu.Unlock()
				if stillActive {
					return fmt.Errorf("owner pet-aura removal left derived spell %d active", auraSpellID)
				}
			}
		}
	}
	return nil
}

func (s *session) replayOwnerPetAuraChange(ctx context.Context, ownerSpellID uint32) error {
	if s == nil || s.server == nil || s.player == nil || s.player.PetGUID == 0 {
		return errors.New("owner pet-aura change replay requires an active pet")
	}
	motion, ok := s.petMotionForCast(s.player.PetGUID)
	if !ok {
		return errors.New("owner pet-aura change replay pet motion is missing")
	}
	s.ownerPetAuraMu.Lock()
	changeSources := make(map[ownerPetAuraKey]ownerPetAuraSource)
	for key, source := range s.ownerPetAuraSources {
		if key.SpellID == ownerSpellID && source.RemoveOnChange {
			changeSources[key] = source
		}
	}
	s.ownerPetAuraMu.Unlock()
	if len(changeSources) == 0 {
		return nil
	}
	s.removeOwnerPetAuraSourcesOnPetChange(ctx, motion.GUID)
	s.applyOwnerPetAuras(ctx, motion.Entry, motion.GUID)
	for key, source := range changeSources {
		s.ownerPetAuraMu.Lock()
		_, sourceStillRegistered := s.ownerPetAuraSources[key]
		s.ownerPetAuraMu.Unlock()
		if sourceStillRegistered {
			return fmt.Errorf("owner pet-aura change retained source spell %d effect %d", key.SpellID, key.EffectIndex)
		}
		if auraSpellID := source.auraForPet(motion.Entry); auraSpellID != 0 {
			s.server.auraMu.Lock()
			petKey := creatureAuraKeyForMotion(motion)
			aura := s.server.activeCreatureAuras[petKey][auraSpellID]
			stillActive := aura != nil && aura.OwnerPetAura && aura.OwnerPetAuraSourceSpell == key.SpellID && aura.OwnerPetAuraSourceEffect == key.EffectIndex
			s.server.auraMu.Unlock()
			if stillActive {
				return fmt.Errorf("owner pet-aura change left derived spell %d active", auraSpellID)
			}
		}
	}
	return nil
}

func (s *session) replayPetFocusAura(ctx context.Context, spellID uint32) error {
	if s == nil || s.server == nil || s.player == nil || s.player.PetGUID == 0 || s.server.TraceRecorder == nil {
		return errors.New("pet focus-aura replay requires a traced login with an active pet")
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return fmt.Errorf("pet focus-aura replay spell %d is missing from DBC", spellID)
	}
	effectIndex := -1
	for index, effect := range spell.Effects {
		if effect.Effect != 0 && effect.Aura == 110 && effect.MiscValue == 2 {
			effectIndex = index
			break
		}
	}
	if effectIndex < 0 {
		return fmt.Errorf("pet focus-aura replay spell %d has no DBC Focus regeneration percent effect", spellID)
	}
	petGUID := s.player.PetGUID
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID)
	if motion == nil || motion.Health == 0 {
		s.server.motionMu.Unlock()
		return errors.New("pet focus-aura replay requires a living pet")
	}
	oldPowerType, oldPowers, oldMaxPowers := motion.PowerType, motion.Powers, motion.MaxPowers
	oldFlags, oldFocusTimer, oldRefreshed := motion.UnitFlags2, motion.FocusRegenTimer, motion.Refreshed
	motion.PowerType, motion.Powers[2], motion.MaxPowers[2] = 2, 0, 100
	motion.UnitFlags2 |= unitFlag2RegeneratePower
	motion.FocusRegenTimer = petFocusRegenInterval
	s.server.motionMu.Unlock()
	s.server.auraMu.Lock()
	if s.server.activeCreatureAuras == nil {
		s.server.activeCreatureAuras = make(map[creatureAuraKey]map[uint32]*activeAura)
	}
	petKey := creatureAuraKeyForMotion(motion)
	if s.server.activeCreatureAuras[petKey] == nil {
		s.server.activeCreatureAuras[petKey] = make(map[uint32]*activeAura)
	}
	previousAura := s.server.activeCreatureAuras[petKey][spellID]
	effect := spell.Effects[effectIndex]
	mask := uint8(1 << uint(effectIndex))
	aura := &activeAura{SpellID: spellID, AuraType: effect.Aura, EffectMask: mask, CasterGUID: petGUID, TargetGUID: petGUID, TargetKey: petKey, MiscValue: effect.MiscValue, Amount: 50, Positive: true, StackCount: 1, ApplySeq: s.server.nextAuraApplySeq()}
	aura.Amounts[effectIndex], aura.BaseAmounts[effectIndex] = 50, effect.BasePoints
	s.server.activeCreatureAuras[petKey][spellID] = aura
	s.server.auraMu.Unlock()
	defer func() {
		s.server.motionMu.Lock()
		motion.PowerType, motion.Powers, motion.MaxPowers = oldPowerType, oldPowers, oldMaxPowers
		motion.UnitFlags2, motion.FocusRegenTimer, motion.Refreshed = oldFlags, oldFocusTimer, oldRefreshed
		s.server.motionMu.Unlock()
		s.server.auraMu.Lock()
		if previousAura == nil {
			delete(s.server.activeCreatureAuras[petKey], spellID)
		} else {
			s.server.activeCreatureAuras[petKey][spellID] = previousAura
		}
		s.server.auraMu.Unlock()
	}()
	s.server.updatePetRuntime(ctx, time.Now(), petFocusRegenInterval)
	s.server.motionMu.Lock()
	actualPower := motion.Powers[2]
	s.server.motionMu.Unlock()
	if actualPower != 36 {
		return fmt.Errorf("pet focus aura tick=%d, want 36", actualPower)
	}
	packetFound := false
	trace := s.server.TraceRecorder.Snapshot()
	for _, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_POWER_UPDATE) {
			continue
		}
		payload, err := (protocoltrace.Trace{Events: []protocoltrace.Event{event}}).Payload(event)
		if err != nil {
			continue
		}
		reader := protocol.NewReader(payload)
		guid, guidErr := reader.ReadPackedGUID()
		powerType, typeErr := reader.ReadU8()
		power, powerErr := reader.ReadU32()
		if guidErr == nil && typeErr == nil && powerErr == nil && guid == petGUID && powerType == 2 && power == 36 {
			packetFound = true
			break
		}
	}
	if !packetFound {
		return errors.New("pet focus aura tick omitted the source SMSG_POWER_UPDATE")
	}
	return nil
}

func petCastFailedNotReady(trace protocoltrace.Trace, spellID uint32) bool {
	for _, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_PET_CAST_FAILED) {
			continue
		}
		payload, err := base64.StdEncoding.DecodeString(event.Payload)
		if err == nil && len(payload) >= 6 && binary.LittleEndian.Uint32(payload[1:5]) == spellID && payload[5] == spellFailedNotReady {
			return true
		}
	}
	return false
}

func petSpellPacketHasCategoryCooldown(trace protocoltrace.Trace, petGUID uint64, categoryID uint32) bool {
	for _, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_PET_SPELLS) {
			continue
		}
		payload, err := (protocoltrace.Trace{Events: []protocoltrace.Event{event}}).Payload(event)
		if err != nil {
			continue
		}
		reader := protocol.NewReader(payload)
		guid, err := reader.ReadU64()
		if err != nil || guid != petGUID {
			continue
		}
		if _, err := reader.Read(10); err != nil {
			continue
		}
		if _, err := reader.Read(10 * 4); err != nil {
			continue
		}
		spellCount, err := reader.ReadU8()
		if err != nil || uint64(spellCount)*4 > uint64(reader.Remaining()) {
			continue
		}
		if _, err := reader.Read(int(spellCount) * 4); err != nil {
			continue
		}
		cooldownCount, err := reader.ReadU8()
		if err != nil || uint64(cooldownCount)*14 > uint64(reader.Remaining()) {
			continue
		}
		for index := uint8(0); index < cooldownCount; index++ {
			if _, err := reader.ReadU32(); err != nil {
				break
			}
			category, err := reader.ReadU16()
			if err != nil {
				break
			}
			if _, err := reader.ReadU32(); err != nil {
				break
			}
			categoryMs, err := reader.ReadU32()
			if err == nil && uint32(category) == categoryID && categoryMs > 0 {
				return true
			}
		}
	}
	return false
}

func petCooldownExpiryClearsCategory(server *Server, motion *creatureMotion, spellID, categoryID uint32) bool {
	if server == nil || motion == nil || spellID == 0 || categoryID == 0 {
		return false
	}
	server.motionMu.Lock()
	defer server.motionMu.Unlock()
	spellCooldowns := make(map[uint32]time.Time, len(motion.SpellCooldowns))
	for id, end := range motion.SpellCooldowns {
		spellCooldowns[id] = end
	}
	categoryCooldowns := make(map[uint32]time.Time, len(motion.SpellCategoryCooldowns))
	for id, end := range motion.SpellCategoryCooldowns {
		categoryCooldowns[id] = end
	}
	spellCategories := make(map[uint32]uint32, len(motion.SpellCooldownCategories))
	for id, category := range motion.SpellCooldownCategories {
		spellCategories[id] = category
	}
	spellCategoryEnds := make(map[uint32]time.Time, len(motion.SpellCooldownCategoryEnds))
	for id, end := range motion.SpellCooldownCategoryEnds {
		spellCategoryEnds[id] = end
	}
	now := time.Now()
	if motion.SpellCooldowns == nil {
		motion.SpellCooldowns = make(map[uint32]time.Time)
	}
	if motion.SpellCategoryCooldowns == nil {
		motion.SpellCategoryCooldowns = make(map[uint32]time.Time)
	}
	if motion.SpellCooldownCategories == nil {
		motion.SpellCooldownCategories = make(map[uint32]uint32)
	}
	if motion.SpellCooldownCategoryEnds == nil {
		motion.SpellCooldownCategoryEnds = make(map[uint32]time.Time)
	}
	motion.SpellCooldowns[spellID] = now.Add(-time.Second)
	motion.SpellCategoryCooldowns[categoryID] = now.Add(time.Minute)
	motion.SpellCooldownCategories[spellID] = categoryID
	motion.SpellCooldownCategoryEnds[spellID] = now.Add(time.Minute)
	prunePetSpellCooldowns(motion, now)
	_, categoryStillActive := motion.SpellCategoryCooldowns[categoryID]
	motion.SpellCooldowns, motion.SpellCategoryCooldowns = spellCooldowns, categoryCooldowns
	motion.SpellCooldownCategories, motion.SpellCooldownCategoryEnds = spellCategories, spellCategoryEnds
	return !categoryStillActive
}

func petCastFailedWithResult(trace protocoltrace.Trace, spellID uint32, result uint8) bool {
	for _, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_PET_CAST_FAILED) {
			continue
		}
		payload, err := base64.StdEncoding.DecodeString(event.Payload)
		if err == nil && len(payload) >= 6 && binary.LittleEndian.Uint32(payload[1:5]) == spellID && payload[5] == result {
			return true
		}
	}
	return false
}

func petSpellGoPowerMatches(trace protocoltrace.Trace, spellID uint32, petGUID uint64, expectedPower uint32) bool {
	for _, event := range trace.Events {
		if event.Direction != protocoltrace.ServerToClient || event.Opcode != uint32(protocol.OpcodeSMSG_SPELL_GO) {
			continue
		}
		payload, err := base64.StdEncoding.DecodeString(event.Payload)
		if err != nil {
			continue
		}
		reader := protocol.NewReader(payload)
		caster, err := reader.ReadPackedGUID()
		if err != nil || caster != petGUID {
			continue
		}
		if _, err := reader.ReadPackedGUID(); err != nil {
			continue
		}
		if _, err := reader.ReadU8(); err != nil {
			continue
		}
		id, err := reader.ReadU32()
		if err != nil || id != spellID {
			continue
		}
		flags, err := reader.ReadU32()
		if err != nil || flags&protocol.SpellCastFlagPowerLeftSelf == 0 {
			continue
		}
		if _, err := reader.ReadU32(); err != nil {
			continue
		}
		hitCount, err := reader.ReadU8()
		if err != nil {
			continue
		}
		valid := true
		for range hitCount {
			if _, err := reader.ReadU64(); err != nil {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		missCount, err := reader.ReadU8()
		if err != nil || missCount != 0 {
			continue
		}
		if _, err := protocol.ReadSpellTargetData(reader); err != nil {
			continue
		}
		power, err := reader.ReadU32()
		if err == nil && power == expectedPower {
			return true
		}
	}
	return false
}
