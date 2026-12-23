package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

type worldportInstanceSelection struct {
	MapID                  uint32
	InstanceID             uint32
	Difficulty             uint32
	CreateSave             bool
	BindPlayer             bool
	BindGroup              bool
	GroupDBID              uint32
	GroupPermanent         bool
	UnbindPlayerInstanceID uint32
	Reserved               bool
	RestoreSoloBind        bool
	RestoreSoloPermanent   bool
	RestoreGroupBind       bool
}

type instanceAdmissionKey struct {
	MapID      uint32
	InstanceID uint32
}

func (s *session) resolveWorldportInstance(ctx context.Context, state playerState, entry wotlk.MapEntry) (worldportInstanceSelection, bool, error) {
	selection := worldportInstanceSelection{MapID: state.Map}
	if entry.IsBattleground() || entry.IsBattleArena() {
		if s.bgData.InstanceID == 0 {
			return selection, false, nil
		}
		selection.InstanceID = s.bgData.InstanceID
		return selection, true, nil
	}
	if !entry.IsDungeon() {
		return selection, true, nil
	}
	if s.server == nil || s.server.Data == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return selection, false, errors.New("instance map resolution requires loaded stores")
	}
	playerDifficulty := uint32(state.DungeonDifficulty)
	if entry.IsRaid() {
		playerDifficulty = uint32(state.RaidDifficulty)
	}
	_, playerDifficulty, found, err := s.server.Data.DownscaledMapDifficulty(state.Map, playerDifficulty)
	if err != nil {
		return selection, false, fmt.Errorf("map %d player difficulty lookup failed: %w", state.Map, err)
	}
	if !found {
		return selection, false, nil
	}
	var instanceTemplate uint32
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT map FROM instance_template WHERE map = ?", state.Map).Scan(&instanceTemplate); errors.Is(err, sql.ErrNoRows) || err != nil && missingTable(err) {
		return selection, false, nil
	} else if err != nil {
		return selection, false, err
	}
	var characterInstanceID, characterDifficulty, characterPermanent int64
	err = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT i.id, i.difficulty, ci.permanent FROM character_instance AS ci
		JOIN instance AS i ON i.id = ci.instance WHERE ci.guid = ? AND i.map = ? AND i.difficulty = ? AND ci.extendState <> 0 LIMIT 1`, state.GUID, state.Map, playerDifficulty).Scan(&characterInstanceID, &characterDifficulty, &characterPermanent)
	characterBound := err == nil && characterInstanceID > 0 && characterInstanceID <= int64(^uint32(0))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return selection, false, err
	}
	if characterBound && characterPermanent != 0 {
		selection.InstanceID, selection.Difficulty = uint32(characterInstanceID), uint32(characterDifficulty)
		selection.RestoreSoloBind, selection.RestoreSoloPermanent = true, true
		return selection, true, nil
	}
	group := s.server.findGroupByID(s.groupID)
	canBindGroup := group != nil && group.DBID != 0 && !group.isBGGroup()
	groupDBID := uint32(0)
	groupDifficulty := playerDifficulty
	if group != nil {
		groupDBID = group.DBID
		groupDifficulty = uint32(group.DungeonDiff)
		if entry.IsRaid() {
			groupDifficulty = uint32(group.RaidDiff)
		}
		if _, downscaled, groupModeFound, modeErr := s.server.Data.DownscaledMapDifficulty(state.Map, groupDifficulty); modeErr == nil && groupModeFound {
			groupDifficulty = downscaled
		}
	}
	if s.initialLoginPending && state.InstanceID != 0 {
		var savedMap, savedDifficulty int64
		err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT map, difficulty FROM instance WHERE id = ?", state.InstanceID).Scan(&savedMap, &savedDifficulty)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return selection, false, err
		}
		active := s.hasActiveWorldportInstance(state.Map, state.InstanceID)
		boundMismatch := characterBound && characterInstanceID != int64(state.InstanceID)
		groupBoundMismatch := false
		if !boundMismatch && canBindGroup {
			var loginGroupInstanceID int64
			groupErr := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT i.id FROM group_instance AS gi
				JOIN instance AS i ON i.id = gi.instance WHERE gi.guid = ? AND i.map = ? AND i.difficulty = ? LIMIT 1`, groupDBID, state.Map, groupDifficulty).Scan(&loginGroupInstanceID)
			if groupErr != nil && !errors.Is(groupErr, sql.ErrNoRows) {
				return selection, false, groupErr
			}
			groupBoundMismatch = groupErr == nil && loginGroupInstanceID != int64(state.InstanceID)
		}
		// A permanent bind to the saved instance keeps it even with no peers:
		// _LoadBoundInstances loads binds with no extendState filter and
		// re-creates the save from the surviving row (Player.cpp:18987), so
		// CreateInstanceForPlayer takes the bind's save path (MapInstanced.cpp)
		// instead of the login-instance block. The characterBound query above
		// filters extendState <> 0, which a global reset demotes to 0 for
		// permanent binds (CHAR_UPD_EXPIRE_CHAR_INSTANCE_BY_MAP_DIFF), so
		// check permanence without the extendState filter here.
		permanentSavedBind := false
		if !boundMismatch && !groupBoundMismatch {
			var permanentSaved int64
			permErr := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ci.permanent FROM character_instance AS ci
				JOIN instance AS i ON i.id = ci.instance WHERE ci.guid = ? AND i.map = ? AND i.difficulty = ? AND ci.instance = ? AND ci.permanent <> 0 LIMIT 1`, state.GUID, state.Map, playerDifficulty, state.InstanceID).Scan(&permanentSaved)
			if permErr == nil {
				permanentSavedBind = true
			} else if !errors.Is(permErr, sql.ErrNoRows) {
				return selection, false, permErr
			}
		}
		if savedMap == int64(state.Map) && !boundMismatch && !groupBoundMismatch && ((characterBound && characterInstanceID == int64(state.InstanceID)) || permanentSavedBind || active) {
			selection.InstanceID, selection.Difficulty = state.InstanceID, uint32(savedDifficulty)
			selection.GroupPermanent, err = s.groupInstancePermanent(ctx, selection)
			if err != nil {
				return selection, false, err
			}
			return selection, true, nil
		}
		if errors.Is(err, sql.ErrNoRows) && !boundMismatch && !groupBoundMismatch && active {
			selection.InstanceID, selection.Difficulty = state.InstanceID, playerDifficulty
			return selection, true, nil
		}
		if !boundMismatch && !groupBoundMismatch {
			return selection, false, nil
		}
		// MapInstanced::CreateInstanceForPlayer (MapInstanced.cpp:155-161):
		// at login the selection is the saved instance only — the
		// group/solo/fresh selection below is the teleport-ack path, and
		// InstanceMap::Add rejects a login whose binds disagree with it
		// (Map.cpp:3903-3945: permanent solo bind to another save, a solo
		// bind to another save while grouped, or the group bound
		// elsewhere) — so a mismatch falls back to homebind instead of
		// taking the group or solo instance. The one exception is a
		// non-permanent solo-bind mismatch with no group while the saved
		// map is still loaded (FindInstanceMap hit): Add's solo arm is
		// only an ASSERT there (Map.cpp:3955-3960), so the player enters
		// the saved instance.
		if groupBoundMismatch || (boundMismatch && group != nil) {
			return selection, false, nil
		}
		if boundMismatch && characterPermanent == 0 && group == nil && active && ((err == nil && savedMap == int64(state.Map)) || errors.Is(err, sql.ErrNoRows)) {
			difficulty := playerDifficulty
			if err == nil {
				difficulty = uint32(savedDifficulty)
			}
			selection.InstanceID, selection.Difficulty = state.InstanceID, difficulty
			return selection, true, nil
		}
		return selection, false, nil
	}
	var groupInstanceID, groupBoundDifficulty, groupPermanent int64
	groupBound := false
	if canBindGroup {
		err = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT i.id, i.difficulty, gi.permanent FROM group_instance AS gi
			JOIN instance AS i ON i.id = gi.instance WHERE gi.guid = ? AND i.map = ? AND i.difficulty = ? LIMIT 1`, groupDBID, state.Map, groupDifficulty).Scan(&groupInstanceID, &groupBoundDifficulty, &groupPermanent)
		groupBound = err == nil && groupInstanceID > 0 && groupInstanceID <= int64(^uint32(0))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return selection, false, err
		}
	}
	if groupBound {
		selection.InstanceID, selection.Difficulty, selection.GroupPermanent = uint32(groupInstanceID), uint32(groupBoundDifficulty), groupPermanent != 0
		selection.GroupDBID, selection.RestoreGroupBind = groupDBID, true
		// MapInstanced::CreateInstanceForPlayer (MapInstanced.cpp:163-174):
		// taking the group bind unbinds the solo save ("solo saves should
		// be reset when entering a group's instance") — the UnbindPlayer
		// twin above, not a rejection: InstanceMap::Add's solo-bind
		// mismatch arm (Map.cpp:3910-3925) can only fire for a bind the
		// selection did not already unbind, which the ack path never
		// reaches. A permanent bind a global reset demoted to extendState
		// 0 is invisible to the characterBound query above, but C++
		// UnbindInstance (Player.cpp:19093-19119) deletes the row
		// unconditionally when the group bind is taken, so look it up
		// without the extendState filter here as well.
		if characterBound {
			selection.UnbindPlayerInstanceID = uint32(characterInstanceID)
		} else {
			var demotedInstanceID int64
			demotedErr := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ci.instance FROM character_instance AS ci
				JOIN instance AS i ON i.id = ci.instance WHERE ci.guid = ? AND i.map = ? AND i.difficulty = ? LIMIT 1`, state.GUID, state.Map, playerDifficulty).Scan(&demotedInstanceID)
			if demotedErr == nil && demotedInstanceID > 0 && demotedInstanceID <= int64(^uint32(0)) {
				selection.UnbindPlayerInstanceID = uint32(demotedInstanceID)
			} else if demotedErr != nil && !errors.Is(demotedErr, sql.ErrNoRows) {
				return selection, false, demotedErr
			}
		}
		return selection, true, nil
	}
	if characterBound {
		selection.InstanceID, selection.Difficulty = uint32(characterInstanceID), uint32(characterDifficulty)
		selection.RestoreSoloBind = true
		if canBindGroup {
			selection.BindGroup, selection.GroupDBID = true, groupDBID
		}
		return selection, true, nil
	}
	newDifficulty := playerDifficulty
	if group != nil {
		newDifficulty = groupDifficulty
	}
	instanceID, err := s.server.reserveWorldportInstanceID(ctx, s.bgData.InstanceID)
	if err != nil {
		return selection, false, err
	}
	selection.InstanceID, selection.Difficulty, selection.CreateSave, selection.Reserved = instanceID, newDifficulty, true, true
	if canBindGroup {
		selection.BindGroup, selection.GroupDBID = true, groupDBID
	} else if group == nil {
		selection.BindPlayer = true
	}
	// A grouped player whose group cannot bind (BG/BF group:
	// Group::BindToInstance returns null, Group.cpp:2336) gets no
	// bind at all in InstanceMap::AddPlayerToMap's group arm
	// (Map.cpp:3910-3953) — the solo BindToInstance leg is the
	// groupless arm only.
	return selection, true, nil
}

func (s *session) groupInstancePermanent(ctx context.Context, selection worldportInstanceSelection) (bool, error) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || selection.InstanceID == 0 {
		return false, nil
	}
	group := s.server.findGroupByID(s.groupID)
	if group == nil || group.DBID == 0 {
		return false, nil
	}
	var permanent int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT gi.permanent FROM group_instance AS gi JOIN instance AS i ON i.id = gi.instance
		WHERE gi.guid = ? AND i.id = ? AND i.map = ? AND i.difficulty = ? LIMIT 1`, group.DBID, selection.InstanceID, selection.MapID, selection.Difficulty).Scan(&permanent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return permanent != 0, nil
}

func (s *Server) reserveWorldportInstanceID(ctx context.Context, avoid uint32) (uint32, error) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return 0, errors.New("instance ID allocation requires a character database")
	}
	// Live instances are not in the instance table once a global reset deletes
	// their rows, but their IDs stay allocated in C++: _ResetOrWarnAll never
	// frees the MapManager bitmap, so GenerateInstanceId never reissues a
	// loaded map's ID (MapManager.cpp:350-371, freed only on unload/reset of
	// that map itself). Go has no loaded-map registry, so a DB-only scan
	// could reissue a reset instance's ID to a fresh mint and merge the new
	// player into the peers' bucket (worldInstance key, admission count,
	// visibility). Exclude every ID a session currently holds or is
	// mid-teleport into: worldInstance is only committed at admission, but
	// player.InstanceID is assigned at selection (characters.go:1673).
	live := make(map[uint32]struct{})
	if s != nil {
		s.sessionsMu.RLock()
		for peer := range s.sessions {
			if peer == nil {
				continue
			}
			if v := peer.worldInstance.Load(); v != 0 {
				live[uint32(v)] = struct{}{}
			}
			if peer.player != nil && peer.player.InstanceID != 0 {
				live[peer.player.InstanceID] = struct{}{}
			}
		}
		s.sessionsMu.RUnlock()
	}
	used := make(map[uint32]struct{})
	for id := range live {
		used[id] = struct{}{}
	}
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT id FROM instance ORDER BY id")
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil && id > 0 && id <= int64(^uint32(0)) {
			used[uint32(id)] = struct{}{}
		}
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return 0, rowsErr
	}
	if avoid != 0 {
		used[avoid] = struct{}{}
	}
	if bgRows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT instanceId FROM character_battleground_data WHERE instanceId > 0"); err == nil {
		for bgRows.Next() {
			var id int64
			if bgRows.Scan(&id) == nil && id > 0 && id <= int64(^uint32(0)) {
				used[uint32(id)] = struct{}{}
			}
		}
		bgErr := bgRows.Err()
		bgRows.Close()
		if bgErr != nil {
			return 0, bgErr
		}
	} else if !missingTable(err) {
		return 0, err
	}
	s.instanceIDMu.Lock()
	defer s.instanceIDMu.Unlock()
	if s.reservedInstanceIDs == nil {
		s.reservedInstanceIDs = make(map[uint32]struct{})
	}
	for candidate := uint64(1); candidate < uint64(^uint32(0)); candidate++ {
		id := uint32(candidate)
		if _, exists := used[id]; exists {
			continue
		}
		if _, exists := s.reservedInstanceIDs[id]; exists {
			continue
		}
		s.reservedInstanceIDs[id] = struct{}{}
		return id, nil
	}
	return 0, errors.New("instance ID space exhausted")
}

func (s *Server) releaseWorldportInstanceID(instanceID uint32) {
	if s == nil || instanceID == 0 {
		return
	}
	s.instanceIDMu.Lock()
	delete(s.reservedInstanceIDs, instanceID)
	s.instanceIDMu.Unlock()
}

func (s *session) hasActiveWorldportInstance(mapID, instanceID uint32) bool {
	if s == nil || s.server == nil || instanceID == 0 {
		return false
	}
	s.server.sessionsMu.RLock()
	defer s.server.sessionsMu.RUnlock()
	target := uint64(mapID)<<32 | uint64(instanceID)
	for peer := range s.server.sessions {
		if peer == nil || peer == s || !peer.worldReady.Load() {
			continue
		}
		if peer.worldInstance.Load() == target {
			return true
		}
	}
	return false
}

func (s *session) worldportInstanceHasRoom(selection worldportInstanceSelection, entry wotlk.MapEntry) bool {
	if !entry.IsDungeon() || s.isMapAdmissionGM() {
		return true
	}
	difficulty, found, err := s.server.Data.MapDifficulty(entry.ID, selection.Difficulty)
	if err != nil {
		return false
	}
	maxPlayers := entry.MaxPlayers
	if found && difficulty.MaxPlayers != 0 {
		maxPlayers = difficulty.MaxPlayers
	}
	key := instanceAdmissionKey{MapID: entry.ID, InstanceID: selection.InstanceID}
	target := uint64(key.MapID)<<32 | uint64(key.InstanceID)
	s.server.instanceAdmissionMu.Lock()
	defer s.server.instanceAdmissionMu.Unlock()
	players := uint32(0)
	players += s.server.pendingInstanceAdmissions[key]
	countNpcBots := s.server.Config.NPCBots.LimitDungeon && entry.IsDungeon() && !entry.IsRaid() || s.server.Config.NPCBots.LimitRaid && entry.IsRaid()
	var occupants []*session
	s.server.sessionsMu.RLock()
	for peer := range s.server.sessions {
		if peer == s || peer == nil || !peer.worldReady.Load() || peer.worldReadyGM.Load() || peer.worldInstance.Load() != target {
			continue
		}
		occupants = append(occupants, peer)
	}
	s.server.sessionsMu.RUnlock()
	for _, peer := range occupants {
		players += s.server.instanceOccupantCount(peer, countNpcBots)
	}
	if players >= maxPlayers {
		return false
	}
	if s.server.pendingInstanceAdmissions == nil {
		s.server.pendingInstanceAdmissions = make(map[instanceAdmissionKey]uint32)
	}
	s.server.pendingInstanceAdmissions[key]++
	return true
}

func (s *session) worldportInstanceAtCapacity(selection worldportInstanceSelection, entry wotlk.MapEntry) bool {
	if !entry.IsDungeon() || s.isMapAdmissionGM() {
		return false
	}
	difficulty, found, err := s.server.Data.MapDifficulty(entry.ID, selection.Difficulty)
	if err != nil {
		return true
	}
	maxPlayers := entry.MaxPlayers
	if found && difficulty.MaxPlayers != 0 {
		maxPlayers = difficulty.MaxPlayers
	}
	key := instanceAdmissionKey{MapID: entry.ID, InstanceID: selection.InstanceID}
	target := uint64(key.MapID)<<32 | uint64(key.InstanceID)
	s.server.instanceAdmissionMu.Lock()
	defer s.server.instanceAdmissionMu.Unlock()
	players := s.server.pendingInstanceAdmissions[key]
	countNpcBots := s.server.Config.NPCBots.LimitDungeon && entry.IsDungeon() && !entry.IsRaid() || s.server.Config.NPCBots.LimitRaid && entry.IsRaid()
	var occupants []*session
	s.server.sessionsMu.RLock()
	for peer := range s.server.sessions {
		if peer == s || peer == nil || !peer.worldReady.Load() || peer.worldReadyGM.Load() || peer.worldInstance.Load() != target {
			continue
		}
		occupants = append(occupants, peer)
	}
	s.server.sessionsMu.RUnlock()
	for _, peer := range occupants {
		players += s.server.instanceOccupantCount(peer, countNpcBots)
	}
	return players >= maxPlayers
}

func (s *Server) releaseWorldportAdmission(key instanceAdmissionKey) {
	if s == nil {
		return
	}
	s.instanceAdmissionMu.Lock()
	if s.pendingInstanceAdmissions[key] <= 1 {
		delete(s.pendingInstanceAdmissions, key)
	} else {
		s.pendingInstanceAdmissions[key]--
	}
	s.instanceAdmissionMu.Unlock()
}

func (s *session) commitWorldportAdmission(selection worldportInstanceSelection, reserved bool) {
	if s == nil || s.server == nil {
		return
	}
	s.server.instanceAdmissionMu.Lock()
	if reserved {
		key := instanceAdmissionKey{MapID: selection.MapID, InstanceID: selection.InstanceID}
		if s.server.pendingInstanceAdmissions[key] <= 1 {
			delete(s.server.pendingInstanceAdmissions, key)
		} else {
			s.server.pendingInstanceAdmissions[key]--
		}
	}
	s.worldInstance.Store(uint64(selection.MapID)<<32 | uint64(selection.InstanceID))
	s.worldReadyGM.Store(s.isMapAdmissionGM())
	s.worldReady.Store(true)
	s.server.instanceAdmissionMu.Unlock()
}

func (s *session) updateWorldReadyGM() {
	if s != nil && s.worldReady.Load() {
		s.worldReadyGM.Store(s.isMapAdmissionGM())
	}
}

func (s *session) sendWorldportGroupLockWarning(ctx context.Context, selection worldportInstanceSelection) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || !selection.GroupPermanent {
		return
	}
	var encounterMask int64
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT completedEncounters FROM instance WHERE id = ?", selection.InstanceID).Scan(&encounterMask)
	s.sendInstanceLockWarningQuery(60000, uint32(encounterMask), 0)
	s.setPendingBind(uint64(selection.InstanceID), selection.MapID, selection.Difficulty, 60000)
}

func (s *Server) beginInstanceEncounter(motion *creatureMotion, state *playerState) {
	if s == nil || motion == nil || motion.BossAI == nil || state == nil || state.InstanceID == 0 || s.Data == nil {
		return
	}
	entry, found, err := s.Data.Map(motion.Map)
	if err != nil || !found || !entry.IsRaid() {
		return
	}
	motion.EncounterMapID, motion.EncounterInstanceID = motion.Map, state.InstanceID
	s.setInstanceEncounter(motion.EncounterMapID, motion.EncounterInstanceID, motion.GUID, true)
}

func (s *Server) clearInstanceEncounter(motion *creatureMotion) {
	if s == nil || motion == nil || motion.EncounterInstanceID == 0 {
		return
	}
	s.setInstanceEncounter(motion.EncounterMapID, motion.EncounterInstanceID, motion.GUID, false)
	motion.EncounterMapID, motion.EncounterInstanceID = 0, 0
}

func (s *Server) setInstanceEncounter(mapID, instanceID uint32, creatureGUID uint64, active bool) {
	if s == nil || instanceID == 0 || creatureGUID == 0 {
		return
	}
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	s.instanceAdmissionMu.Lock()
	if active {
		if s.instanceEncounters == nil {
			s.instanceEncounters = make(map[instanceAdmissionKey]map[uint64]struct{})
		}
		if s.instanceEncounters[key] == nil {
			s.instanceEncounters[key] = make(map[uint64]struct{})
		}
		s.instanceEncounters[key][creatureGUID] = struct{}{}
	} else if encounters := s.instanceEncounters[key]; encounters != nil {
		delete(encounters, creatureGUID)
		if len(encounters) == 0 {
			delete(s.instanceEncounters, key)
		}
	}
	s.instanceAdmissionMu.Unlock()
}

func (s *Server) instanceEncounterInProgress(mapID, instanceID uint32) bool {
	if s == nil || instanceID == 0 {
		return false
	}
	s.instanceAdmissionMu.Lock()
	inProgress := len(s.instanceEncounters[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}]) != 0
	s.instanceAdmissionMu.Unlock()
	return inProgress
}

func (s *session) persistWorldportInstance(ctx context.Context, selection worldportInstanceSelection) error {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || selection.InstanceID == 0 {
		return errors.New("worldport instance persistence requires an instance and character database")
	}
	tx, err := s.server.CharactersStore.Begin(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if selection.CreateSave {
		resetTime := uint64(0)
		if entry, found, mapErr := s.server.Data.Map(selection.MapID); mapErr != nil || !found {
			return fmt.Errorf("worldport instance map %d disappeared before save: %v", selection.MapID, mapErr)
		} else if !entry.IsRaid() && selection.Difficulty == 0 {
			resetTime = uint64(time.Now().Unix() + 2*60*60)
		}
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_INSTANCE_SAVE", selection.InstanceID, selection.MapID, resetTime, uint8(selection.Difficulty), uint32(0), ""); err != nil {
			return err
		}
	}
	if selection.UnbindPlayerInstanceID != 0 {
		// Player::UnbindInstance (Player.cpp:19099-19119) deletes the row
		// regardless of permanence (a permanent bind only adds a calendar
		// lockout removal, which Go has no arm for), so no permanent
		// filter: a demoted permanent bind resolved by the group-bound
		// leg must actually go.
		if _, err := tx.ExecContext(ctx, "DELETE FROM character_instance WHERE guid = ? AND instance = ?", s.playerGUID, selection.UnbindPlayerInstanceID); err != nil {
			return err
		}
	}
	if selection.BindGroup {
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_REP_GROUP_INSTANCE", selection.GroupDBID, selection.InstanceID, false); err != nil {
			return err
		}
	}
	if selection.BindPlayer {
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_CHAR_INSTANCE", s.playerGUID, selection.InstanceID, false, uint8(1)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ensureWorldportInstanceSave is the InstanceMap::Add get-or-create
// analog (Map.cpp:3887-3892) for kept selections: resolve read the row
// and binds, but the per-save sweep can delete them in the window
// between resolve and the player.InstanceID assignment (the sweep's
// occupancy test cannot see the acking session yet), and a kept
// selection carries no persist flags, so nothing recreates them. Run
// after the assignment, when the sweep already counts this session as
// a live player and skips the save, so a recreated row is stable.
// Fresh selections skip this: their row is created by persist itself.
// A solo bind the persist step deliberately unbound (group-bound
// takeover) is never restored; selections with no bind provenance
// (login-kept active-only) recreate the row only, as C++ entry
// creates the save before any bind leg.
func (s *session) ensureWorldportInstanceSave(ctx context.Context, selection worldportInstanceSelection, entry wotlk.MapEntry) error {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || selection.InstanceID == 0 {
		return nil
	}
	tx, err := s.server.CharactersStore.Begin(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var rowID int64
	err = tx.QueryRowContext(ctx, "SELECT id FROM instance WHERE id = ?", selection.InstanceID).Scan(&rowID)
	if err == nil {
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	resetTime := uint64(0)
	if !entry.IsRaid() && selection.Difficulty == 0 {
		resetTime = uint64(time.Now().Unix() + 2*60*60)
	}
	if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_INSTANCE_SAVE", selection.InstanceID, selection.MapID, resetTime, uint8(selection.Difficulty), uint32(0), ""); err != nil {
		return err
	}
	if selection.RestoreSoloBind && selection.UnbindPlayerInstanceID == 0 {
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_CHAR_INSTANCE", s.playerGUID, selection.InstanceID, selection.RestoreSoloPermanent, uint8(1)); err != nil {
			return err
		}
	}
	if selection.RestoreGroupBind && selection.GroupDBID != 0 {
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_REP_GROUP_INSTANCE", selection.GroupDBID, selection.InstanceID, selection.GroupPermanent); err != nil {
			return err
		}
	}
	return tx.Commit()
}
