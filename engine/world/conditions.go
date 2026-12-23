package world

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// gameEvent mirrors the world `game_event` scheduling columns used by
// TrinityCore GameEventMgr::CheckOneGameEvent.
type gameEvent struct {
	Entry      int64
	Start      int64
	End        int64
	Occurrence int64 // minutes
	Length     int64 // minutes
	Holiday    int64
	WorldEvent int64
}

const gameEventStateNormal = 0

// gameEventStateInternal is GAMEEVENT_INTERNAL (GameEventMgr.h:40): like
// NORMAL it takes the StartEvent branch that writes the worldstate, and
// it is never handled by the update loop.
const gameEventStateInternal = 5

// activeGameEvents computes the currently active event set the way
// GameEventMgr does: NORMAL rows are active inside their schedule window,
// world-event rows per the CheckOneGameEvent state arms (CONDITIONS and
// NEXTPHASE active, FINISHED and INTERNAL inactive, INACTIVE only when its
// prerequisites are met — game_event_conditions.go).
func (s *Server) activeGameEventSets(ctx context.Context) (map[int64]struct{}, map[int64]struct{}, map[int64]int64) {
	active := make(map[int64]struct{})
	holidays := make(map[int64]struct{})
	holidayByEvent := make(map[int64]int64)
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return active, holidays, holidayByEvent
	}
	now := time.Now().Unix()
	query := "SELECT eventEntry, COALESCE(UNIX_TIMESTAMP(start_time), 0), COALESCE(UNIX_TIMESTAMP(end_time), 0), occurence, length, holiday, world_event FROM game_event"
	if s.WorldStore.Backend == database.BackendSQLite {
		query = "SELECT eventEntry, CAST(strftime('%s', start_time) AS INTEGER), CAST(strftime('%s', end_time) AS INTEGER), occurence, length, holiday, world_event FROM game_event"
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, query)
	if err != nil {
		return active, holidays, holidayByEvent
	}
	defer rows.Close()
	var events []gameEvent
	for rows.Next() {
		var event gameEvent
		if err := rows.Scan(&event.Entry, &event.Start, &event.End, &event.Occurrence, &event.Length, &event.Holiday, &event.WorldEvent); err != nil {
			continue
		}
		events = append(events, event)
		holidayByEvent[event.Entry] = event.Holiday
	}
	// World-event rows resolve their state from `game_event_save` (the
	// condition machine, game_event_conditions.go); their active test is
	// the CheckOneGameEvent state arms, not the schedule window.
	saves := s.loadGameEventSaves(ctx)
	prereqs := s.loadGameEventPrerequisites(ctx)
	states := make(map[int64]int64, len(events))
	nextstarts := make(map[int64]int64, len(events))
	for _, event := range events {
		state, nextstart := worldGameEventState(event.WorldEvent, event.Entry, saves)
		states[event.Entry] = state
		nextstarts[event.Entry] = nextstart
	}
	for _, event := range events {
		if event.WorldEvent != gameEventStateNormal && event.WorldEvent != gameEventStateInternal {
			if checkOneWorldGameEvent(states[event.Entry], nextstarts[event.Entry], prereqs[event.Entry], states, nextstarts, now) {
				active[event.Entry] = struct{}{}
				// IsHolidayActive (GameEventMgr.cpp:1847) reads the holiday
				// of EVERY active event, world events included — a world
				// event with a holiday id contributes here, not just
				// NORMAL schedule-window rows (strip-105 caveat 2).
				if event.Holiday > 0 {
					holidays[event.Holiday] = struct{}{}
				}
			}
			continue
		}
		if event.WorldEvent == gameEventStateInternal {
			// GAMEEVENT_INTERNAL is never handled by the update loop
			// (CheckOneGameEvent returns false).
			continue
		}
		if event.Length <= 0 {
			continue
		}
		if event.Start >= now || now >= event.End {
			continue
		}
		elapsed := (now - event.Start) / 60
		if event.Occurrence > 0 && elapsed%(event.Occurrence) >= event.Length {
			continue
		}
		active[event.Entry] = struct{}{}
		if event.Holiday > 0 {
			holidays[event.Holiday] = struct{}{}
		}
	}
	return active, holidays, holidayByEvent
}

func (s *Server) activeGameEvents(ctx context.Context) map[int64]struct{} {
	active, _, _ := s.activeGameEventSets(ctx)
	return active
}

type gameEventCache struct {
	mu             sync.RWMutex
	events         map[int64]struct{}
	holidays       map[int64]struct{}
	holidayByEvent map[int64]int64
	refreshed      time.Time
}

var eventCache gameEventCache

// cachedActiveGameEvents refreshes the active event set at most once a
// minute; TrinityCore re-evaluates on its GameEvent update interval.
func (s *Server) cachedActiveGameEvents(ctx context.Context) map[int64]struct{} {
	eventCache.mu.RLock()
	fresh := time.Since(eventCache.refreshed) < time.Minute
	events := eventCache.events
	eventCache.mu.RUnlock()
	if fresh {
		return s.withGameEventOverrides(events)
	}
	active, holidays, byEvent := s.activeGameEventSets(ctx)
	eventCache.mu.Lock()
	eventCache.events = active
	eventCache.holidays = holidays
	eventCache.holidayByEvent = byEvent
	eventCache.refreshed = time.Now()
	eventCache.mu.Unlock()
	return s.withGameEventOverrides(active)
}

// withGameEventOverrides copies the schedule-derived active set and applies
// the Lua Start/StopGameEvent overrides: forced-active ids join,
// forced-inactive ids leave. The copy keeps callers from mutating the
// shared cache, and overrides apply on the cached path too, so a Lua call
// is visible to the next world-tick hook diff without waiting out the
// one-minute schedule refresh.
func (s *Server) withGameEventOverrides(base map[int64]struct{}) map[int64]struct{} {
	out := make(map[int64]struct{}, len(base))
	for id := range base {
		out[id] = struct{}{}
	}
	s.gameEventOverrideMu.Lock()
	defer s.gameEventOverrideMu.Unlock()
	for id, active := range s.gameEventOverrides {
		if active {
			out[id] = struct{}{}
		} else {
			delete(out, id)
		}
	}
	return out
}

// gameEventSchedule is one in-memory start/end rewrite from a forced
// StartEvent/StopEvent (GameEventMgr.cpp:134-152/185-232): C++ mutates
// the loaded GameEventData, never the DB row, so the rewrite lives in
// memory beside the overrides and loadGameEventDataMap applies it.
type gameEventSchedule struct {
	start int64
	end   int64
}

// applyGameEventScheduleRewrite ports the `overwrite` leg of
// GameEventMgr::StartEvent/StopEvent (GameEventMgr.cpp:141-147 and
// :192-195): on start, a NORMAL/INTERNAL event's start becomes now and
// its end becomes start + length when the end no longer follows the
// start; on stop, a NORMAL/INTERNAL event's start becomes now -
// length*MINUTE with the same end rule. The `+ length` end form is
// verbatim C++ — GameEventData.length is minutes (GameEventMgr.h:68,
// loaded raw at :264) yet both end lines add it unscaled, while the
// stop start line scales it (length * MINUTE, :198) and
// CheckOneGameEvent/NextCheck scale it too (:54/:108-110) — the
// asymmetry is upstream, not a porting slip. World-event rows
// (state > INTERNAL) take no schedule rewrite on either leg: start
// runs the conditions branch instead (startGameEventWorld,
// game_event_conditions.go), and stop runs the condition-reset +
// game_event_save delete leg (stopGameEventWorld).
func (s *Server) applyGameEventScheduleRewrite(ctx context.Context, eventID int64, start bool) {
	if s == nil {
		return
	}
	data := s.loadGameEventDataMap(ctx)
	ev, ok := data[eventID]
	if !ok {
		return
	}
	if ev.WorldEvent != gameEventStateNormal && ev.WorldEvent != gameEventStateInternal {
		return
	}
	now := time.Now().Unix()
	var rewritten gameEventSchedule
	if start {
		rewritten.start = now
		rewritten.end = ev.End
		if rewritten.end <= rewritten.start {
			rewritten.end = rewritten.start + ev.Length
		}
	} else {
		rewritten.start = now - ev.Length*60
		rewritten.end = ev.End
		if rewritten.end <= rewritten.start {
			rewritten.end = rewritten.start + ev.Length
		}
	}
	s.gameEventScheduleMu.Lock()
	defer s.gameEventScheduleMu.Unlock()
	if s.gameEventScheduleRewrites == nil {
		s.gameEventScheduleRewrites = make(map[int64]gameEventSchedule)
	}
	s.gameEventScheduleRewrites[eventID] = rewritten
}

// setGameEventOverride records a Lua StartGameEvent (active) or
// StopGameEvent (inactive) override. GameEventMgr::StartEvent/StopEvent
// (GameEventMgr.cpp:134/185) reduce, for GAMEEVENT_NORMAL events, to
// AddActiveEvent/RemoveActiveEvent plus the start/stop hook fire, and the
// 34/35 hook leg already diffs this cached set on the world tick; the
// ApplyNewEvent/UnApplyEvent legs (spawn application via the query-time
// event clause, model/equip and vendor rows; announce and worldstate
// writes) run on the same tick transition in applyGameEventTransition.
// DELTA: an override persists until the opposite call — a forced-active
// event is not expired by its schedule window and a forced-inactive one
// does not rejoin at its next occurrence. (The overwrite schedule
// rewrite itself is ported: applyGameEventScheduleRewrite, called from
// luaGameEventControl when force is set.)
func (s *Server) setGameEventOverride(eventID int64, active bool) {
	s.gameEventOverrideMu.Lock()
	defer s.gameEventOverrideMu.Unlock()
	if s.gameEventOverrides == nil {
		s.gameEventOverrides = make(map[int64]bool)
	}
	s.gameEventOverrides[eventID] = active
}

// cachedActiveGameHolidays mirrors IsHolidayActive (GameEventMgr.cpp:1847):
// the holidays of every event in the live active list. Deriving from
// cachedActiveGameEvents (not the raw cached holidays set) means Lua
// Start/StopGameEvent overrides apply here too — a forced-active holiday
// event counts and a forced-inactive one drops, exactly as C++ reads
// m_ActiveEvents — and world-event holidays contribute via U2.
func (s *Server) cachedActiveGameHolidays(ctx context.Context) map[int64]struct{} {
	events := s.cachedActiveGameEvents(ctx)
	eventCache.mu.RLock()
	byEvent := eventCache.holidayByEvent
	eventCache.mu.RUnlock()
	holidays := make(map[int64]struct{}, len(events))
	for id := range events {
		if h, ok := byEvent[id]; ok && h > 0 {
			holidays[h] = struct{}{}
		}
	}
	return holidays
}

// gameEventFull extends gameEvent with the description and announce
// columns so the event command arms can render the GameEventDataMap the
// way cs_event.cpp does (GameEventData.description plus the schedule
// columns) and ApplyNewEvent can gate its world text
// (GameEventMgr.cpp:1182-1188). isValid mirrors GameEventData::isValid
// (GameEventMgr.h:77): length > 0 || state > GAMEEVENT_NORMAL.
type gameEventFull struct {
	gameEvent
	Description string
	Announce    int64
}

// isValid mirrors GameEventData::isValid.
func (e gameEventFull) isValid() bool {
	return e.Length > 0 || e.WorldEvent > gameEventStateNormal
}

// loadGameEventDataMap loads the full `game_event` rows (eventEntry to
// GameEventData) the way GameEventMgr::LoadFromDB does; the world_event column
// is the GameEventState stored in GameEventData.state.
func (s *Server) loadGameEventDataMap(ctx context.Context) map[int64]gameEventFull {
	data := make(map[int64]gameEventFull)
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return data
	}
	query := "SELECT eventEntry, COALESCE(UNIX_TIMESTAMP(start_time), 0), COALESCE(UNIX_TIMESTAMP(end_time), 0), occurence, length, holiday, world_event, description, announce FROM game_event"
	if s.WorldStore.Backend == database.BackendSQLite {
		query = "SELECT eventEntry, CAST(strftime('%s', start_time) AS INTEGER), CAST(strftime('%s', end_time) AS INTEGER), occurence, length, holiday, world_event, description, announce FROM game_event"
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, query)
	if err != nil {
		return data
	}
	defer rows.Close()
	for rows.Next() {
		var event gameEventFull
		if err := rows.Scan(&event.Entry, &event.Start, &event.End, &event.Occurrence, &event.Length, &event.Holiday, &event.WorldEvent, &event.Description, &event.Announce); err != nil {
			continue
		}
		if event.Entry == 0 {
			// GameEventMgr.cpp:250-254: event entry 0 is reserved and
			// rejected at load.
			continue
		}
		if rw, ok := s.gameEventScheduleRewrite(event.Entry); ok {
			event.Start, event.End = rw.start, rw.end
		}
		data[event.Entry] = event
	}
	return data
}

// gameEventScheduleRewrite reads one forced start/end rewrite (see
// applyGameEventScheduleRewrite); the zero value reports absent.
func (s *Server) gameEventScheduleRewrite(eventID int64) (gameEventSchedule, bool) {
	s.gameEventScheduleMu.Lock()
	defer s.gameEventScheduleMu.Unlock()
	rw, ok := s.gameEventScheduleRewrites[eventID]
	return rw, ok
}

// conditionRow is one `conditions` row; rows sharing an ElseGroup are AND'ed
// while distinct ElseGroups OR together, exactly like ConditionMgr.
// ErrorType/ErrorTextId feed the spell-cast conditions failure mapping
// (Spell.cpp:5340-5348); loaders that don't need them leave them zero.
type conditionRow struct {
	ElseGroup       int64
	ConditionType   int64
	ConditionTarget int64
	Value1          int64
	Value2          int64
	Value3          int64
	Negative        bool
	ErrorType       int64
	ErrorTextId     int64
}

const conditionSourceGossipMenuOption = 15

const conditionSourceSpellCast = 17 // CONDITION_SOURCE_TYPE_SPELL (ConditionMgr.h:140)

const conditionSourceSpellImplicitTarget = 13 // CONDITION_SOURCE_TYPE_SPELL_IMPLICIT_TARGET (ConditionMgr.h:136)

const conditionSourceSpellClickEvent = 18 // CONDITION_SOURCE_TYPE_SPELL_CLICK_EVENT (ConditionMgr.h:141)

const conditionSourceVehicleSpell = 21 // CONDITION_SOURCE_TYPE_VEHICLE_SPELL (ConditionMgr.h:144)

// Object type bits from the C++ TypeMask enum (ObjectGuid.h:48-56).
// isType (Object.h:91) tests (mask & m_objectType) != 0 with the mask
// truncated to uint16. m_objectType accumulates OBJECT (Object.cpp:71) |
// UNIT (Unit.cpp:311) plus PLAYER (Player.cpp:186), so a player tests as
// 0x0019 and a creature as 0x0009 (matching creatureTypeMask).
const (
	typeMaskUnit   uint16 = 0x0008
	typeMaskPlayer uint16 = 0x0010

	playerObjectTypeMask   uint16 = 0x0001 | typeMaskUnit | typeMaskPlayer
	creatureObjectTypeMask uint16 = 0x0001 | typeMaskUnit

	// MAX_PET_TYPE from the PetType enum (PetDefines.h:29-34): SUMMON_PET 0,
	// HUNTER_PET 1, MAX_PET_TYPE 4. CONDITION_PET_TYPE rows whose Value1 mask
	// reaches bit 4 are skipped at load (ConditionMgr.cpp:2355-2362).
	maxPetType uint8 = 4

	// UnitState bits from the UnitState enum (Unit.h:212-244). Only the
	// bits carried by UNIT_STATE_ALL_STATE_SUPPORTED pass the
	// CONDITION_UNIT_STATE IsValid arm (ConditionMgr.cpp:2297-2304); rows
	// with no supported bit are skipped at load, mirrored as fail-closed.
	unitStateDied              uint32 = 0x00000001
	unitStateMeleeAttacking    uint32 = 0x00000002
	unitStateCharmed           uint32 = 0x00000004
	unitStateStunned           uint32 = 0x00000008
	unitStateFleeing           uint32 = 0x00000080
	unitStateInFlight          uint32 = 0x00000100
	unitStateRoot              uint32 = 0x00000400
	unitStateConfused          uint32 = 0x00000800
	unitStateCasting           uint32 = 0x00008000
	unitStateMove              uint32 = 0x00100000
	unitStateAllStateSupported uint32 = 0x0037FFFF
)

// loadImplicitTargetConditions fetches the `conditions` rows attached to a
// loadImplicitTargetConditionRows is the Server-level twin of
// (*session).loadImplicitTargetConditions: the implicit-target condition
// rows for a spell's implicit targets (SourceEntry = spell id, SourceGroup =
// effect mask). TARGET_CHECK_ENTRY targets (7/8/38/40/46/60) resolve their
// entry filter from these rows; a missing table or query error degrades to
// no rows, matching C++ behavior with no ImplicitTargetConditions. The
// session loader delegates here so the query stays single-sourced.
func (s *Server) loadImplicitTargetConditionRows(ctx context.Context, spellID uint32, effectMask uint32) []conditionRow {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || effectMask == 0 {
		return nil
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId = ? AND SourceEntry = ? AND (SourceGroup & ?) <> 0 ORDER BY ElseGroup", conditionSourceSpellImplicitTarget, spellID, effectMask)
	if err != nil {
		return nil
	}
	defer rows.Close()
	result := make([]conditionRow, 0, 2)
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
			return nil
		}
		result = append(result, row)
	}
	return result
}

// loadImplicitTargetConditions is the session-rooted entry point: the
// implicit-target condition rows for a spell, delegating to the
// Server-level twin.
func (s *session) loadImplicitTargetConditions(ctx context.Context, spellID uint32, effectMask uint32) []conditionRow {
	if s == nil || s.server == nil {
		return nil
	}
	return s.server.loadImplicitTargetConditionRows(ctx, spellID, effectMask)
}

// loadSpellCastConditionRows is the Server-level twin of
// (*session).loadSpellCastConditions: the NotGrouped spell-cast condition
// rows (CONDITION_SOURCE_TYPE_SPELL, ConditionMgr.cpp:978-991) for a spell.
// The session loader delegates here so the creature-caster path shares the
// single query. A missing table or query error degrades to no rows, matching
// C++ behavior with no conditions (IsObjectMeetingNotGroupedConditions
// returns true when no entry exists for the source type).
func (s *Server) loadSpellCastConditionRows(ctx context.Context, spellID uint32) []conditionRow {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition, ErrorType, ErrorTextId FROM conditions WHERE SourceTypeOrReferenceId = ? AND SourceEntry = ? ORDER BY ElseGroup", conditionSourceSpellCast, spellID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	result := make([]conditionRow, 0, 2)
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative, &row.ErrorType, &row.ErrorTextId); err != nil {
			return nil
		}
		result = append(result, row)
	}
	return result
}

// loadSpellCastConditions fetches the `conditions` rows attached to a
// spell's cast itself (SourceEntry = spell id; no SourceGroup filter —
// this is the NotGrouped variant, ConditionMgr.cpp:978-991).
func (s *session) loadSpellCastConditions(ctx context.Context, spellID uint32) []conditionRow {
	if s == nil || s.server == nil {
		return nil
	}
	return s.server.loadSpellCastConditionRows(ctx, spellID)
}

// checkSpellCastConditions mirrors the CheckCast conditions block
// (Spell.cpp:5337-5348): sConditionMgr->IsObjectMeetingNotGroupedConditions
// (CONDITION_SOURCE_TYPE_SPELL, spell id, ConditionSourceInfo(caster,
// object target)). Unlike evalConditionGroups this does NOT break out of
// a failing group: C++ IsObjectMeetToConditionList evaluates every row
// (ConditionMgr.cpp:883-926) and Condition::Meets overwrites
// mLastFailedCondition on each failure (ConditionMgr.cpp:593), so the
// last-failed condition is the last failing row in scan order. Condition
// target 0 is the caster (the session player); target 1 is the wire
// object target, passed as the creature context of evalCondition —
// player/gameobject targets have no Go resolution there, so target-1
// conditions against them degrade to unmet (documented delta). Reference
// rows (ConditionTypeOrReference < 0) have no Go model (no
// ConditionReferenceStore); they are skipped. Returns the
// SPELL_FAILED_* result and, for SPELL_FAILED_CUSTOM_ERROR, the
// ErrorTextId carried as the extended packet param.
func (s *session) checkSpellCastConditions(ctx context.Context, spellID uint32, target protocol.SpellTargetData) (uint8, uint32) {
	rows := s.loadSpellCastConditions(ctx, spellID)
	if len(rows) == 0 {
		return 0, 0
	}
	var creatureEntry uint32
	var creatureGUID uint64
	// A gameobject guid carries the GO bit of the unit wire mask, but
	// its low 24 bits + entry would resolve through the motion lookup's
	// reconstruction leg to an unrelated creature; GO targets keep the
	// documented unmet degradation (creatureEntry/creatureGUID stay 0).
	if target.Flags&protocol.SpellTargetFlagUnitWireMask != 0 && target.UnitGUID != 0 && uint16(target.UnitGUID>>48) != 0xF110 {
		creatureGUID = target.UnitGUID
		if s.server != nil {
			s.server.motionMu.Lock()
			motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, target.UnitGUID)
			s.server.motionMu.Unlock()
			if motion != nil {
				creatureEntry = motion.Entry
			}
		}
	}
	groupMet := make(map[int64]bool)
	var lastFailed *conditionRow
	for i := range rows {
		row := &rows[i]
		met, known := groupMet[row.ElseGroup]
		if known && !met {
			continue
		}
		if !known {
			groupMet[row.ElseGroup] = true
		}
		if row.ConditionType < 0 {
			continue
		}
		ok, err := s.evalCondition(ctx, *row, creatureEntry, creatureGUID)
		if err != nil {
			ok = false
		}
		if row.Negative {
			ok = !ok
		}
		if !ok {
			groupMet[row.ElseGroup] = false
			lastFailed = row
		}
	}
	for _, met := range groupMet {
		if met {
			return 0, 0
		}
	}
	if lastFailed != nil && lastFailed.ErrorType != 0 {
		if lastFailed.ErrorType == int64(spellFailedCustomError) {
			return spellFailedCustomError, uint32(lastFailed.ErrorTextId)
		}
		return uint8(lastFailed.ErrorType), 0
	}
	if lastFailed == nil || lastFailed.ConditionTarget == 0 {
		return spellFailedCasterAurastate, 0
	}
	return spellFailedBadTargets, 0
}

// creatureConditionTarget is a resolved ConditionTarget endpoint for the
// creature-caster conditions path: the casting creature (target 0), the
// explicit unit target (target 1 — a player session when one is online,
// else the creature motion under that GUID), or nothing (target 2 and
// unresolvable targets, per the C++ null-target arm,
// ConditionMgr.cpp:133-138).
type creatureConditionTarget struct {
	motion *creatureMotion
	sess   *session
	// goTarget marks a gameobject object target (ConditionMgr.cpp:133-138
	// carries it as target 1, not null): unit arms fail on it via the
	// null ToUnit arm, while CONDITION_NONE still meets.
	goTarget bool
	// peerGUID is the creature a player endpoint sees as condition target 1.
	peerGUID uint64
}

// checkCreatureSpellCastConditions mirrors the Spell::CheckCast conditions
// block (Spell.cpp:5337-5348) for the creature-caster path: the
// ConditionSourceInfo is (caster creature, m_targets.GetObjectTarget()).
// The explicit target is the cast's targetGUID: a player session when one is
// online, else the creature motion under that GUID, else absent (the C++
// null arm). The group scan mirrors
// ConditionMgr::IsObjectMeetToConditionList (ConditionMgr.cpp:883-926) the
// same way the player-path checkSpellCastConditions does: every row in a
// live group is evaluated (no early break), a failing row kills its group,
// and one surviving group passes the whole set. A failed set fizzles the
// cast — the caster has no client, so the ErrorType/custom-error arms have
// no consumer (C++ only sets m_customError to build the fail packet).
func (s *Server) checkCreatureSpellCastConditions(ctx context.Context, m *creatureMotion, spellID uint32, targetGUID uint64) bool {
	if s == nil || m == nil {
		return true
	}
	rows := s.loadSpellCastConditionRows(ctx, spellID)
	if len(rows) == 0 {
		return true
	}
	resolve := func(target int64) (creatureConditionTarget, bool) {
		switch target {
		case 0:
			return creatureConditionTarget{motion: m}, true
		case 1:
			if targetGUID == 0 {
				return creatureConditionTarget{}, false
			}
			// A gameobject guid is not a unit target, but the conditions
			// block is not inside the unit-target block (Spell.cpp:5337
			// runs ahead of 5370), so C++ evaluates it against the GO
			// object itself — never against an unrelated creature sharing
			// the GO guid's low 24 bits and entry, which the motion
			// lookup's reconstruction leg would otherwise return.
			if uint16(targetGUID>>48) == 0xF110 {
				return creatureConditionTarget{goTarget: true}, true
			}
			if targetGUID == m.GUID {
				return creatureConditionTarget{motion: m}, true
			}
			if sess := s.findSessionByGUID(targetGUID); sess != nil && sess.player != nil {
				return creatureConditionTarget{sess: sess}, true
			}
			if cm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); cm != nil {
				return creatureConditionTarget{motion: cm}, true
			}
			return creatureConditionTarget{}, false
		default:
			return creatureConditionTarget{}, false
		}
	}
	return s.meetConditionRows(ctx, rows, resolve)
}

// meetConditionRows is ConditionMgr::IsObjectMeetToConditionList (ConditionMgr.cpp:883-926) over resolved ConditionTarget endpoints.
func (s *Server) meetConditionRows(ctx context.Context, rows []conditionRow, resolve func(int64) (creatureConditionTarget, bool)) bool {
	groupMet := make(map[int64]bool)
	for i := range rows {
		row := &rows[i]
		met, known := groupMet[row.ElseGroup]
		if known && !met {
			continue
		}
		if !known {
			groupMet[row.ElseGroup] = true
		}
		if row.ConditionType < 0 {
			// Reference rows: no ConditionReferenceStore model, skipped
			// like the player path.
			continue
		}
		tgt, ok := resolve(row.ConditionTarget)
		if !ok {
			groupMet[row.ElseGroup] = false
			continue
		}
		got, err := s.evalCreatureConditionTarget(ctx, *row, tgt)
		if err != nil {
			got = false
		}
		if row.Negative {
			got = !got
		}
		if !got {
			groupMet[row.ElseGroup] = false
		}
	}
	for _, met := range groupMet {
		if met {
			return true
		}
	}
	return false
}

// evalCreatureConditionTarget evaluates one condition row against a resolved
// ConditionTarget endpoint on the creature-caster path, pre-NegativeCondition
// (the caller flips, matching Condition::Meets, ConditionMgr.cpp:592-597).
// Creature endpoints carry only the condition types C++ evaluates through
// Unit/WorldObject arms without a Player (ConditionMgr.cpp:146-456): NONE,
// AURA, ZONEID, WORLD_STATE, ACTIVE_EVENT, INSTANCE_INFO, MAPID, AREAID,
// CREATURE_TYPE, PHASEMASK, LEVEL, NEAR_CREATURE, NEAR_GAMEOBJECT,
// OBJECT_ENTRY_GUID, TYPE_MASK, ALIVE, HP_VAL, HP_PCT. The player-only
// arms (object->ToPlayer() is null for a creature — CONDITION_ITEM,
// ITEM_EQUIPPED, REPUTATION_RANK, TEAM, SKILL, the quest family, SPELL,
// DAILY_QUEST_DONE, PET_TYPE, TAXI, QUESTSTATE, QUEST_OBJECTIVE_PROGRESS,
// GAMEMASTER, ACHIEVEMENT, TITLE and the rest) fail on a creature endpoint,
// like C++ (condMeets stays false). Player endpoints
// delegate to the session evaluator with the row re-targeted at 0,
// preserving the exact player-path semantics (including its fail-closed
// unmodeled types).
func (s *Server) evalCreatureConditionTarget(ctx context.Context, row conditionRow, tgt creatureConditionTarget) (bool, error) {
	if tgt.sess != nil {
		row.ConditionTarget = 0
		return tgt.sess.evalCondition(ctx, row, 0, tgt.peerGUID)
	}
	m := tgt.motion
	if m == nil {
		// A gameobject target without a live record still meets CONDITION_NONE.
		return tgt.goTarget && row.ConditionType == 0, nil
	}
	s.motionMu.Lock()
	mapID, instanceID, x, y, z, phase, reach := m.Map, m.InstanceID, m.X, m.Y, m.Z, luaRangePhase(m.PhaseMask), float64(m.combatReachOrDefault())
	s.motionMu.Unlock()
	typeID, typeMask := uint32(3), creatureObjectTypeMask
	if tgt.goTarget {
		typeID, typeMask, reach = 5, 0x0021, 0
	}
	switch row.ConditionType {
	case 0: // CONDITION_NONE
		return true, nil
	case 4: // CONDITION_ZONEID
		zoneID, _ := s.zoneAndAreaID(mapID, x, y, z, 0)
		return zoneID == uint32(row.Value1), nil
	case 11: // CONDITION_WORLD_STATE
		return uint64(row.Value2) == s.getWorldState(uint32(row.Value1)), nil
	case 12: // CONDITION_ACTIVE_EVENT
		_, active := s.cachedActiveGameEvents(ctx)[row.Value1]
		return active, nil
	case 13: // CONDITION_INSTANCE_INFO: boss states only, like the player path
		return row.Value3 == 2 && s.instanceBossState(mapID, instanceID, uint32(row.Value1)) == uint8(row.Value2), nil
	case 22: // CONDITION_MAPID
		return mapID == uint32(row.Value1), nil
	case 23: // CONDITION_AREAID
		_, areaID := s.zoneAndAreaID(mapID, x, y, z, 0)
		return areaID == uint32(row.Value1), nil
	case 26: // CONDITION_PHASEMASK
		return phase&uint32(row.Value1) != 0, nil
	case 29: // CONDITION_NEAR_CREATURE
		return s.nearestCreatureEntryInRange(mapID, instanceID, uint32(row.Value1), float32(row.Value2), x, y, z, reach, phase, m.GUID, row.Value3 == 0), nil
	case 30: // CONDITION_NEAR_GAMEOBJECT
		return s.nearestGameObjectEntryInRange(ctx, mapID, instanceID, uint32(row.Value1), float32(row.Value2), x, y, z, reach, phase), nil
	case 31: // CONDITION_OBJECT_ENTRY_GUID
		return typeID == uint32(row.Value1) && (row.Value2 == 0 || m.Entry == uint32(row.Value2)) && (row.Value3 == 0 || uint32(m.GUID&0xFFFFFF) == uint32(row.Value3)), nil
	case 32: // CONDITION_TYPE_MASK
		return uint16(row.Value1)&typeMask != 0, nil
	}
	if tgt.goTarget {
		return false, nil
	}
	switch row.ConditionType {
	case 1: // CONDITION_AURA — ConditionMgr.cpp:149: the creature target's
		// HasAuraEffect(Value1, Value2), via the live creature-aura record.
		if s == nil {
			return false, nil
		}
		return s.creatureHasAuraEffectIndex(creatureAuraKeyForMotion(m), uint32(row.Value1), int(row.Value2)), nil
	case 24: // CONDITION_CREATURE_TYPE
		return int64(uint8(m.CreatureType)) == row.Value1, nil
	case 27: // CONDITION_LEVEL (ConditionMgr.cpp:338-340: CompareValues(Value2, level, Value1))
		return compareValues(int(row.Value2), int64(m.Level), row.Value1), nil
	case 36: // CONDITION_ALIVE (ConditionMgr.cpp:443-446: unit->IsAlive())
		return m.Health > 0, nil
	case 37: // CONDITION_HP_VAL (ConditionMgr.cpp:447-451: CompareValues(Value2, health, Value1))
		return compareValues(int(row.Value2), int64(m.Health), row.Value1), nil
	case 38: // CONDITION_HP_PCT (ConditionMgr.cpp:452-456: health*100/maxHealth; integer form matches the player path's case 38)
		if m.MaxHealth == 0 {
			return false, nil
		}
		return compareValues(int(row.Value2), int64(m.Health*100/m.MaxHealth), row.Value1), nil
	default:
		return false, nil
	}
}

// loadGossipMenuConditions fetches conditions attached to a gossip menu title
// row (SourceType 14: SourceGroup = MenuID, SourceEntry = TextID; see
// ConditionMgr::addToGossipMenus, ConditionMgr.cpp:1368).
func (s *session) loadGossipMenuConditions(ctx context.Context, menuID, textID uint32) ([]conditionRow, error) {
	rows, err := s.server.WorldStore.DB.QueryContext(ctx,
		"SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId = 14 AND SourceGroup = ? AND SourceEntry = ?",
		menuID, textID)
	if err != nil {
		if missingTable(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	result := make([]conditionRow, 0, 4)
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// evalConditionGroups evaluates the ElseGroup clause set; empty sets pass (no
// conditions attached).
func (s *session) evalConditionGroups(ctx context.Context, conditions []conditionRow, eval func(context.Context, conditionRow) (bool, error)) (bool, error) {
	if len(conditions) == 0 {
		return true, nil
	}
	groups := make(map[int64][]conditionRow)
	for _, row := range conditions {
		groups[row.ElseGroup] = append(groups[row.ElseGroup], row)
	}
	for _, group := range groups {
		met := true
		for _, row := range group {
			ok, err := eval(ctx, row)
			if err != nil {
				return false, err
			}
			if row.Negative {
				ok = !ok
			}
			if !ok {
				met = false
				break
			}
		}
		if met {
			return true, nil
		}
	}
	return false, nil
}

// meetSpellClickConditions mirrors ConditionMgr::IsObjectMeetingSpellClickConditions
// (ConditionMgr.cpp:1008): `conditions` rows for source type 18 keyed on the
// spell-click entry (SourceGroup) and spell id (SourceEntry) must evaluate
// with the player as condition target 0 and the clicked unit as target 1.
// A missing row set passes; a missing table degrades to pass, other query
// errors fail closed like the gossip/vendor condition arms.
func (s *session) meetSpellClickConditions(ctx context.Context, clickEntry, spellID uint32, creatureGUID uint64) (bool, error) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true, nil
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx,
		"SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId = ? AND SourceGroup = ? AND SourceEntry = ? ORDER BY ElseGroup",
		conditionSourceSpellClickEvent, clickEntry, spellID)
	if err != nil {
		if missingTable(err) {
			return true, nil
		}
		return false, err
	}
	defer rows.Close()
	var conditions []conditionRow
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
			return false, err
		}
		conditions = append(conditions, row)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return s.evalConditionGroups(ctx, conditions, func(ctx context.Context, row conditionRow) (bool, error) {
		return s.evalCondition(ctx, row, clickEntry, creatureGUID)
	})
}

// meetVehicleSpellConditions mirrors ConditionMgr::IsObjectMeetingVehicleSpellConditions
// (ConditionMgr.cpp:1039-1053): `conditions` rows for source type 21 keyed on the
// vehicle entry (SourceGroup) and spell id (SourceEntry) must evaluate with the
// player as condition target 0 and the vehicle as target 1. A missing row set
// passes; a missing table degrades to pass, other query errors fail closed like
// the spell-click arm.
func (s *session) meetVehicleSpellConditions(ctx context.Context, vehicleEntry, spellID uint32, vehicleGUID uint64) (bool, error) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true, nil
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx,
		"SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId = ? AND SourceGroup = ? AND SourceEntry = ? ORDER BY ElseGroup",
		conditionSourceVehicleSpell, vehicleEntry, spellID)
	if err != nil {
		if missingTable(err) {
			return true, nil
		}
		return false, err
	}
	defer rows.Close()
	var conditions []conditionRow
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
			return false, err
		}
		conditions = append(conditions, row)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return s.evalConditionGroups(ctx, conditions, func(ctx context.Context, row conditionRow) (bool, error) {
		return s.evalCondition(ctx, row, vehicleEntry, vehicleGUID)
	})
}

// meetGossipMenuConditions mirrors the Conditions arm of Player::GetGossipTextId
// (Player.cpp:14722): a gossip_menu title row applies only when its attached
// conditions pass.
func (s *session) meetGossipMenuConditions(ctx context.Context, menuID, textID, creatureEntry uint32, creatureGUID uint64) (bool, error) {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true, nil
	}
	conditions, err := s.loadGossipMenuConditions(ctx, menuID, textID)
	if err != nil {
		return false, err
	}
	return s.evalConditionGroups(ctx, conditions, func(ctx context.Context, row conditionRow) (bool, error) {
		return s.evalCondition(ctx, row, creatureEntry, creatureGUID)
	})
}

// loadGossipOptionConditions fetches conditions attached to a gossip menu
// option (SourceType 15: SourceGroup = MenuID, SourceEntry = OptionID).
func (s *session) loadGossipOptionConditions(ctx context.Context, menuID, optionID uint32) ([]conditionRow, error) {
	rows, err := s.server.WorldStore.DB.QueryContext(ctx,
		"SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId IN (14, 15) AND SourceGroup = ? AND SourceEntry = ?",
		menuID, optionID)
	if err != nil {
		if missingTable(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	result := make([]conditionRow, 0, 4)
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *session) loadQuestConditions(ctx context.Context, questID uint32) ([]conditionRow, error) {
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId = 19 AND SourceEntry = ? ORDER BY ElseGroup", questID)
	if err != nil {
		if missingTable(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	result := make([]conditionRow, 0, 4)
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *session) meetQuestConditions(ctx context.Context, questID uint32) (bool, error) {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true, nil
	}
	conditions, err := s.loadQuestConditions(ctx, questID)
	if err != nil {
		return false, err
	}
	if len(conditions) == 0 {
		return true, nil
	}
	groups := make(map[int64][]conditionRow)
	for _, row := range conditions {
		groups[row.ElseGroup] = append(groups[row.ElseGroup], row)
	}
	for _, group := range groups {
		met := true
		for _, row := range group {
			ok, err := s.evalQuestCondition(ctx, row)
			if err != nil {
				return false, err
			}
			if row.Negative {
				ok = !ok
			}
			if !ok {
				met = false
				break
			}
		}
		if met {
			return true, nil
		}
	}
	return false, nil
}

func (s *session) evalQuestCondition(ctx context.Context, row conditionRow) (bool, error) {
	ok, err := s.evalCondition(ctx, row, 0, 0)
	if err != nil {
		return false, err
	}
	if !ok && !isImplementedConditionType(row.ConditionType) {
		return true, nil
	}
	return ok, nil
}

func isImplementedConditionType(condType int64) bool {
	switch condType {
	case 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39, 40, 42, 43, 44, 45, 46, 47, 48, 49, 50:
		return true
	default:
		return false
	}
}

// drunkenStateByValue ports Player::GetDrunkenstateByValue (Player.cpp:988-997)
// and the DrunkenState enum (Player.h:323-326): 0 sober, 1 tipsy, 2 drunk, 3 smashed.
func drunkenStateByValue(value uint16) uint32 {
	if value >= 90 {
		return 3
	}
	if value >= 50 {
		return 2
	}
	if value > 0 {
		return 1
	}
	return 0
}

// meetGossipOptionConditions evaluates the ElseGroup clause set; empty sets
// pass (no conditions attached).
func (s *session) meetGossipOptionConditions(ctx context.Context, menuID, optionID uint32, creatureEntry uint32, creatureGUID uint64) (bool, error) {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true, nil
	}
	conditions, err := s.loadGossipOptionConditions(ctx, menuID, optionID)
	if err != nil {
		return false, err
	}
	return s.evalConditionGroups(ctx, conditions, func(ctx context.Context, row conditionRow) (bool, error) {
		return s.evalCondition(ctx, row, creatureEntry, creatureGUID)
	})
}

func (s *session) meetVendorItemConditions(ctx context.Context, creatureEntry, itemEntry uint32, vendorGUID uint64) (bool, error) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true, nil
	}
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId = 23 AND SourceGroup = ? AND SourceEntry = ? ORDER BY ElseGroup", creatureEntry, itemEntry)
	if err != nil {
		if missingTable(err) {
			return true, nil
		}
		return false, err
	}
	defer rows.Close()
	conditions := make([]conditionRow, 0, 4)
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
			return false, err
		}
		conditions = append(conditions, row)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(conditions) == 0 {
		return true, nil
	}
	groups := make(map[int64][]conditionRow)
	for _, row := range conditions {
		groups[row.ElseGroup] = append(groups[row.ElseGroup], row)
	}
	for _, group := range groups {
		met := true
		for _, row := range group {
			ok, err := s.evalCondition(ctx, row, creatureEntry, vendorGUID)
			if err != nil {
				return false, err
			}
			if row.Negative {
				ok = !ok
			}
			if !ok {
				met = false
				break
			}
		}
		if met {
			return true, nil
		}
	}
	return false, nil
}

// evalCondition mirrors Condition::Meets for the types the gossip option
// data actually uses; unimplemented types report not-met so hidden options
// stay hidden, matching conservative TC behavior.
func (s *session) evalCondition(ctx context.Context, row conditionRow, creatureEntry uint32, creatureGUID uint64) (bool, error) {
	cdb := func() *sql.DB {
		if s.server.CharactersStore == nil {
			return nil
		}
		return s.server.CharactersStore.DB
	}
	count := func(query string, args ...any) int64 {
		db := cdb()
		if db == nil {
			return 0
		}
		var n int64
		_ = db.QueryRowContext(ctx, query, args...).Scan(&n)
		return n
	}
	switch row.ConditionType {
	case 0: // CONDITION_NONE
		return true, nil
	case 1: // CONDITION_AURA
		// ConditionMgr.cpp:149: HasAuraEffect(Value1, Value2) — the
		// effect index is part of the gate, not just presence. A live
		// record answers from its EffectMask; a presence-only record
		// (e.g. a learned passive, which C++ applies via
		// HandlePassiveSpellLearn but Go records without a live aura)
		// keeps the old presence answer, since its mask is unknowable.
		if aura, ok := s.activeAuras[uint32(row.Value1)]; ok && aura != nil {
			if aura.Stopped {
				return false, nil
			}
			idx := int(row.Value2)
			if idx < 0 || idx >= len(aura.Amounts) {
				return false, nil
			}
			return aura.EffectMask&(1<<uint(idx)) != 0, nil
		}
		if s.auras == nil {
			return false, nil
		}
		_, ok := s.auras[uint32(row.Value1)]
		return ok, nil
	case 2: // CONDITION_ITEM
		// ConditionMgr.cpp:152-165: HasItemCount(Value1, Value2, checkBank)
		// with checkBank = Value3 != 0 — bank rows count only then.
		if row.Value3 != 0 {
			total := count(`SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory ci
				JOIN item_instance ii ON ii.guid = ci.item
				WHERE ci.guid = ? AND ii.itemEntry = ?`, s.playerGUID, row.Value1)
			return total >= row.Value2, nil
		}
		total := count(`SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory ci
			JOIN item_instance ii ON ii.guid = ci.item
			WHERE ci.guid = ? AND ii.itemEntry = ? AND ((ci.bag = 0 AND ((ci.slot >= 0 AND ci.slot < ?) OR (ci.slot >= ? AND ci.slot < ?))) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))`, s.playerGUID, row.Value1, invSlotItemEnd, invSlotKeyringStart, currencyTokenSlotEnd, s.playerGUID, invSlotBagStart, invSlotBagEnd)
		return total >= row.Value2, nil
	case 3: // CONDITION_ITEM_EQUIPPED
		// ConditionMgr.cpp:168-177: HasItemOrGemWithIdEquipped(Value1, 1) —
		// equipped by entry, or socketed as a gem. Go's bag key for the top
		// level is 0, not the C++ INVENTORY_SLOT_BAG_0 byte 255.
		return s.socketGemClashesEquipped(ctx, uint32(row.Value1), 255), nil
	case 4: // CONDITION_ZONEID
		return s.player != nil && uint32(row.Value1) == s.player.Zone, nil
	case 5: // CONDITION_REPUTATION_RANK (rank mask, HATED=0 .. EXALTED=7)
		if s.player == nil || !s.spellFactionEntryExists(uint32(row.Value1)) {
			return false, nil
		}
		return uint32(row.Value2)&(1<<reputationRank(int64(s.reputationStanding(uint32(row.Value1))))) != 0, nil
	case 6: // CONDITION_TEAM (469 Alliance, 67 Horde)
		if s.player == nil {
			return false, nil
		}
		alliance := s.playerAlliance()
		if row.Value1 == 469 {
			return alliance, nil
		} else if row.Value1 == 67 {
			return !alliance, nil
		}
		return false, nil
	case 7: // CONDITION_SKILL
		// ConditionMgr.cpp:254: HasSkill plus GetBaseSkillValue (the
		// stored value plus the permanent bonus) against Value2.
		if s.player != nil {
			return s.playerHasSkill(uint32(row.Value1)) && int64(s.baseSkillValue(uint32(row.Value1))) >= row.Value2, nil
		}
		var value int64
		db := cdb()
		if db == nil {
			return false, nil
		}
		_ = db.QueryRowContext(ctx, "SELECT value FROM character_skills WHERE guid = ? AND skill = ?", s.playerGUID, row.Value1).Scan(&value)
		return value >= row.Value2, nil
	case 8: // CONDITION_QUESTREWARDED
		n := count("SELECT COUNT(1) FROM character_queststatus_rewarded WHERE guid = ? AND quest = ?", s.playerGUID, row.Value1)
		return n > 0, nil
	case 9: // CONDITION_QUESTTAKEN
		status, _ := s.characterQuestStatus(ctx, uint32(row.Value1))
		return status == questStatusIncomplete || status == questStatusComplete, nil
	case 10: // CONDITION_DRUNKENSTATE
		if s.player == nil {
			return false, nil
		}
		return drunkenStateByValue(s.player.DrunkenState) >= uint32(row.Value1), nil
	case 11: // CONDITION_WORLD_STATE (ConditionMgr.cpp:456-460)
		return uint64(row.Value2) == s.server.getWorldState(uint32(row.Value1)), nil
	case 12: // CONDITION_ACTIVE_EVENT
		active := s.server.cachedActiveGameEvents(ctx)
		_, ok := active[row.Value1]
		return ok, nil
	case 13: // CONDITION_INSTANCE_INFO (ConditionMgr.cpp:293-318)
		// Value3 selects the instance-info kind (ConditionMgr.h:167-170):
		// DATA 0, GUID_DATA 1, BOSS_STATE 2, DATA64 3. Only BOSS_STATE
		// has a Go reader (instanceBossState); the other kinds have no
		// instance-data model and fail closed, as do rows evaluated
		// outside a dungeon (C++ requires map->IsDungeon() and a
		// non-nil instance script — a map with no stored boss states
		// reads TO_BE_DECIDED, which never equals a DONE row). The
		// condition target is the vehicle (target 1 of
		// ConditionSourceInfo(player, vehicle)), which shares the
		// player's map and instance.
		if s.player == nil || s.server == nil {
			return false, nil
		}
		if row.Value3 != 2 {
			return false, nil
		}
		return s.server.instanceBossState(s.player.Map, s.player.InstanceID, uint32(row.Value1)) == uint8(row.Value2), nil
	case 14: // CONDITION_QUEST_NONE
		status, _ := s.characterQuestStatus(ctx, uint32(row.Value1))
		rewarded := count("SELECT COUNT(1) FROM character_queststatus_rewarded WHERE guid = ? AND quest = ?", s.playerGUID, row.Value1)
		return status == 0 && rewarded == 0, nil
	case 15: // CONDITION_CLASS (bitmask: 1<<(class-1))
		if s.player == nil || s.player.Class == 0 {
			return false, nil
		}
		return (1<<(s.player.Class-1))&uint32(row.Value1) != 0, nil
	case 16: // CONDITION_RACE (bitmask: 1<<(race-1))
		if s.player == nil || s.player.Race == 0 {
			return false, nil
		}
		return (1<<(s.player.Race-1))&uint32(row.Value1) != 0, nil
	case 19: // CONDITION_SPAWNMASK
		return s.player != nil && uint32(row.Value1)&1 != 0, nil
	case 20: // CONDITION_GENDER
		return s.player != nil && uint32(row.Value1) == uint32(s.player.Gender), nil
	case 21: // CONDITION_UNIT_STATE (ConditionMgr.cpp:477-482:
		// condMeets = object->ToUnit() && unit->HasUnitState(ConditionValue1),
		// the UnitState enum at Unit.h:212-244. C++ IsValid skips the row at
		// load when no bit of Value1 is in UNIT_STATE_ALL_STATE_SUPPORTED
		// (ConditionMgr.cpp:2297-2304); mirror that as fail-closed. The
		// object resolves via conditionTargetUnit (the ToUnit arm);
		// an unresolvable target fails closed.
		if uint32(row.Value1)&unitStateAllStateSupported == 0 {
			return false, nil
		}
		unit, ok := s.conditionTargetUnit(row.ConditionTarget, creatureGUID)
		if !ok {
			return false, nil
		}
		var state uint32
		if unit.isPlayer {
			// UNIT_STATE_MELEE_ATTACKING is set when the unit attacks
			// (Unit.cpp:5693/5723); Go's live source is the session attack
			// target.
			if s.attackTarget != 0 && !s.meleeAttackSuppressed {
				state |= unitStateMeleeAttacking
			}
			if s.hasAuraType(spellAuraCharm) { // same source as CONDITION_CHARMED (44)
				state |= unitStateCharmed
			}
			if s.hasAuraType(spellAuraModStun) { // SpellAuraEffects HandleAuraModStun arm
				state |= unitStateStunned
			}
			if s.hasAuraType(spellAuraModFear) { // SpellAuraEffects HandleAuraModFear arm
				state |= unitStateFleeing
			}
			if s.inFlight { // same source as CONDITION_TAXI (46)
				state |= unitStateInFlight
			}
			if s.rooted { // UNIT_STATE_ROOT
				state |= unitStateRoot
			}
			if s.hasAuraType(spellAuraModConfuse) { // SpellAuraEffects HandleAuraModConfuse arm
				state |= unitStateConfused
			}
			if s.activeCast != nil { // UNIT_STATE_CASTING
				state |= unitStateCasting
			}
			if s.isMoving { // UNIT_STATE_MOVE
				state |= unitStateMove
			}
			// Deliberately unset: DIED (no feign-death aura type in Go),
			// ATTACK_PLAYER (contested-PvP only, Player.cpp:20731-20744; no
			// Go contested-PvP model), DISTRACTED/ISOLATED/POSSESSED and the
			// movement-generator states (ROAMING/CHASE/FOCUSING/FOLLOW/
			// CHARGING/JUMPING/ROTATING/EVADE and the *_MOVE arms — no Go
			// movement-generator state model).
		} else {
			if s.server == nil || creatureGUID == 0 {
				return false, nil
			}
			s.server.motionMu.Lock()
			motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, creatureGUID)
			s.server.motionMu.Unlock()
			if motion == nil {
				return false, nil
			}
			if motion.TargetGUID != 0 && !motion.MeleeAttackSuppressed {
				state |= unitStateMeleeAttacking
			}
			if motion.Charmed {
				state |= unitStateCharmed
			}
			// No Go aura model on creature motions and no contested-PvP
			// model; the remaining states stay unset (documented above).
		}
		return state&uint32(row.Value1) != 0, nil
	case 22: // CONDITION_MAPID
		return s.player != nil && uint32(row.Value1) == s.player.Map, nil
	case 23: // CONDITION_AREAID
		return s.player != nil && uint32(row.Value1) == s.areaID, nil
	case 24: // CONDITION_CREATURE_TYPE
		if s.server.WorldStore == nil || creatureEntry == 0 {
			return false, nil
		}
		var ctype int64
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT type FROM creature_template WHERE entry = ?", creatureEntry).Scan(&ctype)
		return int64(uint8(ctype)) == row.Value1, nil // template type is uint8 (ObjectMgr.cpp:562)
	case 25: // CONDITION_SPELL
		n := count("SELECT COUNT(1) FROM character_spell WHERE guid = ? AND spell = ?", s.playerGUID, row.Value1)
		return n > 0, nil
	case 26: // CONDITION_PHASEMASK
		return s.player != nil && uint32(row.Value1)&1 != 0, nil
	case 27: // CONDITION_LEVEL
		if s.player == nil {
			return false, nil
		}
		return compareValues(int(row.Value2), int64(s.player.Level), row.Value1), nil
	case 28: // CONDITION_QUEST_COMPLETE (complete but not rewarded)
		status, _ := s.characterQuestStatus(ctx, uint32(row.Value1))
		rewarded := count("SELECT COUNT(1) FROM character_queststatus_rewarded WHERE guid = ? AND quest = ?", s.playerGUID, row.Value1)
		return status == questStatusComplete && rewarded == 0, nil
	case 29: // CONDITION_NEAR_CREATURE (ConditionMgr.cpp:348-351:
		// condMeets = object->FindNearestCreature(ConditionValue1,
		// (float)ConditionValue2, bool(!ConditionValue3)) != nullptr. C++
		// IsValid rejects the row at load when the creature template is
		// missing (2095-2103); mirror that as fail-closed. The search
		// origin resolves via conditionTargetPos; an unavailable position
		// fails closed, like the C++ null arm.
		if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return false, nil
		}
		var templateExists int
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM creature_template WHERE entry = ?", uint32(row.Value1)).Scan(&templateExists); err != nil {
			return false, nil
		}
		ox, oy, oz, oReach, ok := s.conditionTargetPosReach(row.ConditionTarget, creatureGUID)
		if !ok {
			return false, nil
		}
		excludeGUID := s.playerGUID
		originPhase := s.currentPlayerPhaseMask()
		if row.ConditionTarget == 1 {
			excludeGUID = creatureGUID
			s.server.motionMu.Lock()
			if m := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, creatureGUID); m != nil {
				originPhase = m.PhaseMask
			}
			s.server.motionMu.Unlock()
		}
		return s.nearestCreatureEntryInRange(uint32(row.Value1), float32(row.Value2), ox, oy, oz, oReach, originPhase, excludeGUID, row.Value3 == 0), nil
	case 30: // CONDITION_NEAR_GAMEOBJECT (ConditionMgr.cpp:353-356:
		// condMeets = object->FindNearestGameObject(ConditionValue1,
		// (float)ConditionValue2) != nullptr, spawnedOnly defaulting to
		// true). C++ IsValid rejects the row at load when the gameobject
		// template is missing (2104-2111); mirror that as fail-closed. The
		// search origin resolves via conditionTargetPos; an unavailable
		// position fails closed, like the C++ null arm.
		if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return false, nil
		}
		var goTemplateExists int
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM gameobject_template WHERE entry = ?", uint32(row.Value1)).Scan(&goTemplateExists); err != nil {
			return false, nil
		}
		ox, oy, oz, oReach, ok := s.conditionTargetPosReach(row.ConditionTarget, creatureGUID)
		if !ok {
			return false, nil
		}
		originPhase := s.currentPlayerPhaseMask()
		if row.ConditionTarget == 1 {
			s.server.motionMu.Lock()
			if m := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, creatureGUID); m != nil {
				originPhase = m.PhaseMask
			}
			s.server.motionMu.Unlock()
		}
		return s.nearestGameObjectEntryInRange(ctx, uint32(row.Value1), float32(row.Value2), ox, oy, oz, oReach, originPhase), nil
	case 31: // CONDITION_OBJECT_ENTRY_GUID (ConditionMgr.cpp:358-380: type id
		// must match, then the entry matches unless Value2 is 0, then the
		// spawn id matches when Value3 is set)
		// C++ IsValid rejects the row at load for dangling template/data
		// references (2113-2160); mirror those as fail-closed. The condition
		// object is the ConditionTarget endpoint (ConditionMgr.cpp:130-138):
		// target 0 is the player (TYPEID_PLAYER = 4, ObjectGuid.h:38 — Player
		// never sets OBJECT_FIELD_ENTRY, so its entry reads 0), target 1 the
		// gossip/vendor creature (TYPEID_UNIT = 3) resolved through the
		// motion registry; anything else or an unresolvable target fails
		// closed, matching the C++ null-target arm. The creature's spawn id
		// is the low 24 bits of its motion key: the spawn DB guid for world
		// creatures (creatureWorldGUID, creatures.go:376), the pet number
		// for pets (makePetGUID, pets.go:108) — exactly C++ GetSpawnId()
		// (Creature.h:87; Pet.cpp sets m_spawnId = guidlow). Go serves no
		// gameobject condition object, so TYPEID_GAMEOBJECT (5) rows fail
		// the type check, C++-exact in these contexts (the gameobject-data
		// IsValid arm stays unmodeled for the same reason).
		if s == nil || s.player == nil {
			return false, nil
		}
		if uint32(row.Value1) == 3 { // TYPEID_UNIT
			if row.Value2 != 0 || row.Value3 != 0 {
				if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
					return false, nil
				}
				if row.Value2 != 0 {
					var templateExists int
					if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM creature_template WHERE entry = ?", uint32(row.Value2)).Scan(&templateExists); err != nil {
						return false, nil
					}
				}
				if row.Value3 != 0 {
					var dataEntry uint32
					if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", uint32(row.Value3)).Scan(&dataEntry); err != nil {
						return false, nil
					}
					if row.Value2 != 0 && dataEntry != uint32(row.Value2) {
						return false, nil
					}
				}
			}
		}
		var typeID, entry, spawnID uint32
		switch row.ConditionTarget {
		case 0:
			typeID = 4 // TYPEID_PLAYER (ObjectGuid.h:38)
		case 1:
			if s.server == nil || creatureGUID == 0 {
				return false, nil
			}
			s.server.motionMu.Lock()
			motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, creatureGUID)
			s.server.motionMu.Unlock()
			if motion == nil {
				return false, nil
			}
			typeID = 3 // TYPEID_UNIT (ObjectGuid.h:37)
			entry = motion.Entry
			spawnID = uint32(motion.GUID & 0xFFFFFF)
		default:
			return false, nil
		}
		if typeID != uint32(row.Value1) {
			return false, nil
		}
		meets := row.Value2 == 0 || entry == uint32(row.Value2)
		if row.Value3 != 0 && typeID == 3 { // TYPEID_UNIT; other type ids ignore Value3 (default arm)
			meets = meets && spawnID == uint32(row.Value3)
		}
		return meets, nil
	case 32: // CONDITION_TYPE_MASK (ConditionMgr.cpp:381-385: object->isType(ConditionValue1))
		// The condition object is the ConditionTarget entry of the target list
		// (Condition::Meets, ConditionMgr.cpp:130-138); a missing target fails
		// closed. Target 0 is the player in every context evalCondition serves
		// (quest conditions: Player.cpp:15906/16337; gossip: Player.cpp:14392
		// and 14722 pass the player first); target 1 is the gossip/vendor
		// creature when one is involved, absent otherwise.
		var objectType uint16
		switch row.ConditionTarget {
		case 0:
			objectType = playerObjectTypeMask
		case 1:
			if creatureEntry == 0 {
				return false, nil
			}
			objectType = creatureObjectTypeMask
		default:
			return false, nil
		}
		return uint16(row.Value1)&objectType != 0, nil
	case 33: // CONDITION_RELATION_TO (ConditionMgr.cpp:386-420)
		// C++ IsValid rejects the row at load when Value1 >= max targets,
		// Value1 == ConditionTarget, or Value2 >= RELATION_MAX (2185-2202);
		// mirror that as fail-closed. Go serves targets {0,1} like the
		// 32/35 units, and a missing target (or a non-unit one) leaves
		// condMeets false, like the C++ null/ToUnit arms.
		if row.Value1 < 0 || row.Value1 > 1 || row.Value1 == row.ConditionTarget ||
			row.Value2 < 0 || row.Value2 > 5 {
			return false, nil
		}
		u1, ok := s.conditionTargetUnit(row.ConditionTarget, creatureGUID)
		if !ok {
			return false, nil
		}
		u2, ok := s.conditionTargetUnit(row.Value1, creatureGUID)
		if !ok {
			return false, nil
		}
		return s.relationToMeets(ctx, u1, u2, uint32(row.Value2)), nil
	case 34: // CONDITION_REACTION_TO (ConditionMgr.cpp:421-430:
		// condMeets = ((1 << unit->GetReactionTo(toUnit)) & ConditionValue2)
		// != 0, unit the ConditionTarget endpoint and toUnit the Value1
		// endpoint. C++ IsValid rejects the row at load when Value1 >= max
		// targets, Value1 == ConditionTarget, or Value2 == 0 (2204-2222);
		// mirror that as fail-closed. A missing target or a non-unit
		// endpoint leaves condMeets false, like the C++ null/ToUnit arms.
		if row.Value1 < 0 || row.Value1 > 1 || row.Value1 == row.ConditionTarget || row.Value2 == 0 {
			return false, nil
		}
		u1, ok := s.conditionTargetUnit(row.ConditionTarget, creatureGUID)
		if !ok {
			return false, nil
		}
		u2, ok := s.conditionTargetUnit(row.Value1, creatureGUID)
		if !ok {
			return false, nil
		}
		return (uint64(1)<<s.reactionRankTo(u1, u2))&uint64(row.Value2) != 0, nil
	case 35: // CONDITION_DISTANCE_TO (ConditionMgr.cpp:432-437:
		// condMeets = CompareValues(ComparisionType(Value3),
		// object->GetDistance(toObject), float(Value2)), with toObject the
		// ConditionValue1 target). C++ IsValid rejects the row at load when
		// Value1 >= max targets, Value1 == ConditionTarget, or Value3 >=
		// COMP_TYPE_MAX (2223-2238); mirror that as fail-closed. A missing
		// target leaves condMeets false, like the C++ null arm.
		if row.Value1 < 0 || row.Value1 > 1 || row.Value1 == row.ConditionTarget ||
			row.Value3 < 0 || row.Value3 >= 6 {
			return false, nil
		}
		ox, oy, oz, oReach, ok := s.conditionTargetPosReach(row.ConditionTarget, creatureGUID)
		if !ok {
			return false, nil
		}
		tx, ty, tz, tReach, ok := s.conditionTargetPosReach(row.Value1, creatureGUID)
		if !ok {
			return false, nil
		}
		// object->GetDistance(toObject): both reaches, clamped.
		return compareValuesFloat(row.Value3, float32(adjustedDistance3D(distance3D(ox, oy, oz, tx, ty, tz), oReach, tReach)), float32(row.Value2)), nil
	case 17: // CONDITION_ACHIEVEMENT
		// ConditionMgr.cpp:200-208: the condition target player must have
		// earned ConditionValue1 (Player::HasAchieved reads
		// m_completedAchievements). The C++ NPCBot always-true fork does
		// not apply here: this evaluator's target 0 is always the
		// session player.
		if row.Value1 <= 0 {
			return false, nil
		}
		_, has := s.earnedAchievements[uint32(row.Value1)]
		return has, nil
	case 18: // CONDITION_TITLE
		return true, nil
	case 36: // CONDITION_ALIVE
		return s.player != nil && s.player.Health > 0, nil
	case 37: // CONDITION_HP_VAL
		if s.player == nil {
			return false, nil
		}
		return compareValues(int(row.Value2), int64(s.player.Health), row.Value1), nil
	case 38: // CONDITION_HP_PCT
		if s.player == nil || s.player.MaxHealth == 0 {
			return false, nil
		}
		return compareValues(int(row.Value2), int64(s.player.Health*100/s.player.MaxHealth), row.Value1), nil
	case 39: // CONDITION_REALM_ACHIEVEMENT
		return s.realmAchievementCompleted(ctx, uint32(row.Value1)), nil
	case 40: // CONDITION_IN_WATER
		return s.isSwimming, nil
	case 42: // CONDITION_STAND_STATE (ConditionMgr.cpp:503-513): Value1
		// 0 = exact stand-state match; else Value2 0 = IsStandState,
		// Value2 1 = IsSitState, anything else false. Object may be
		// any unit (ConditionTarget player or creature).
		unit, ok := s.conditionTargetUnit(row.ConditionTarget, creatureGUID)
		if !ok {
			return false, nil
		}
		if row.Value1 == 0 {
			return int64(unit.standState) == row.Value2, nil
		}
		switch row.Value2 {
		case 0:
			return unitIsStandState(unit.standState), nil
		case 1:
			return unitIsSitState(unit.standState), nil
		}
		return false, nil
	case 43: // CONDITION_DAILY_QUEST_DONE (ConditionMgr.cpp:518:
		// condMeets = player->IsDailyQuestDone(ConditionValue1))
		return s.isDailyQuestDone(ctx, uint32(row.Value1)), nil
	case 44: // CONDITION_CHARMED
		return s.hasAuraType(spellAuraCharm), nil
	case 45: // CONDITION_PET_TYPE (ConditionMgr.cpp:527-533: (1 << pet->getPetType()) & ConditionValue1)
		if row.Value1 >= 1<<maxPetType { // C++ skips such rows at load; fail closed
			return false, nil
		}
		unit, ok := s.conditionTargetUnit(row.ConditionTarget, creatureGUID)
		if !ok || !unit.isPlayer { // object->ToPlayer() null arm
			return false, nil
		}
		petType, ok := s.activePetType()
		if !ok { // player->GetPet() null arm
			return false, nil
		}
		return (int64(1)<<petType)&row.Value1 != 0, nil
	case 46: // CONDITION_TAXI
		return s.inFlight, nil
	case 47: // CONDITION_QUESTSTATE (1 none, 2 complete, 8 in progress, 32 failed, 64 rewarded)
		status, _ := s.characterQuestStatus(ctx, uint32(row.Value1))
		var bit uint32
		switch status {
		case questStatusComplete:
			bit = 2
		case questStatusIncomplete:
			bit = 8
		}
		if bit == 0 {
			bit = 1
		}
		rewarded := count("SELECT COUNT(1) FROM character_queststatus_rewarded WHERE guid = ? AND quest = ?", s.playerGUID, row.Value1)
		if rewarded > 0 {
			return uint32(row.Value2)&64 != 0, nil
		}
		return uint32(row.Value2)&bit != 0, nil
	case 48: // CONDITION_QUEST_OBJECTIVE_PROGRESS
		if s.player == nil {
			return false, nil
		}
		for slot := 0; slot < playerQuestLogSlots; slot++ {
			entry := s.player.QuestLog[slot]
			if entry.QuestID != uint32(row.Value1) {
				continue
			}
			counter := row.Value2
			if counter < 0 || counter >= int64(len(entry.Counters)) {
				return false, nil
			}
			return entry.Counters[counter] == uint16(row.Value3), nil
		}
		return false, nil
	case 49: // CONDITION_DIFFICULTY_ID
		if s.player == nil {
			return false, nil
		}
		difficulty, _ := s.loginInstanceDifficulty(ctx, *s.player)
		return difficulty == uint32(row.Value1), nil
	case 50: // CONDITION_GAMEMASTER (ConditionMgr.cpp:573-580):
		// Value1==1 is Player::CanBeGameMaster, which is
		// HasPermission(RBAC_PERM_COMMAND_GM) (Player.cpp:2499-2502), not
		// a security-level test; Value1==0 is Player::IsGameMaster, the
		// GM-on extra flag alone (Player.h:959).
		if s.player == nil {
			return false, nil
		}
		if row.Value1 == 1 {
			return s.commandAllowed(ctx, permissionCommandGM), nil
		}
		return s.player.ExtraFlags&playerExtraGMOn != 0, nil
	default:
		return false, nil
	}
}

// nearestCreatureEntryInRange ports WorldObject::FindNearestCreature
// (Object.cpp:2149-2156) with the
// NearestCreatureEntryWithLiveStateInObjectRangeCheck terms
// (GridNotifiers.h:1329-1353): same map and instance, matching entry, the
// alive arm against the Go death model (Health > 0 is C++ ALIVE; Health ==
// 0 while still registered is the lingering JUST_DIED/CORPSE corpse, the
// registry prune being C++ DEAD removal), the search origin excluded by
// GUID, and 3D distance within radius (C++ IsWithinDistInMap). Reports
// whether any creature qualifies.
func (s *session) nearestCreatureEntryInRange(entry uint32, radius float32, x, y, z float32, originReach float64, originPhase uint32, excludeGUID uint64, alive bool) bool {
	if s == nil || s.server == nil || s.player == nil {
		return false
	}
	return s.server.nearestCreatureEntryInRange(s.player.Map, s.player.InstanceID, entry, radius, x, y, z, originReach, originPhase, excludeGUID, alive)
}

// nearestCreatureEntryInRange is the map-level scan behind the session form.
func (s *Server) nearestCreatureEntryInRange(mapID, instanceID, entry uint32, radius, x, y, z float32, originReach float64, originPhase uint32, excludeGUID uint64, alive bool) bool {
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	for _, motion := range s.motionMapLocked(mapID, instanceID) {
		if motion == nil || motion.Map != mapID || motion.InstanceID != instanceID {
			continue
		}
		if motion.Entry != entry || motion.GUID == excludeGUID {
			continue
		}
		if !motion.matchesLiveState(alive) || luaRangePhase(motion.PhaseMask)&luaRangePhase(originPhase) == 0 {
			continue
		}
		// IsWithinDistInMap: raw 3D strictly under radius + both combat
		// reaches (Object.cpp:1147-1164, Position.h:146).
		if distance3D(x, y, z, motion.X, motion.Y, motion.Z) >= float64(radius)+originReach+float64(motion.combatReachOrDefault()) {
			continue
		}
		return true
	}
	return false
}

// nearestCreatureEntryGUIDInRange is the GUID-returning twin of
// nearestCreatureEntryInRange (same WorldObject::FindNearestCreature
// terms): same map and instance, matching entry, the alive arm against
// the Go death model, the search origin excluded by GUID, and 3D distance
// within radius. Returns the GUID of the NEAREST qualifying creature —
// C++ FindNearestCreature returns the nearest, not the first in grid
// order — so the scan tracks the minimum distance instead of stopping
// at the first match.
func (s *session) nearestCreatureEntryGUIDInRange(entry uint32, radius float32, x, y, z float32, originReach float64, originPhase uint32, excludeGUID uint64, alive bool) (uint64, bool) {
	if s == nil || s.server == nil || s.player == nil {
		return 0, false
	}
	srv := s.server
	srv.motionMu.Lock()
	defer srv.motionMu.Unlock()
	var bestGUID uint64
	bestDist := float64(radius)
	found := false
	for _, motion := range srv.motionMapLocked(s.player.Map, s.player.InstanceID) {
		if motion == nil || motion.Map != s.player.Map || motion.InstanceID != s.player.InstanceID {
			continue
		}
		if motion.Entry != entry || motion.GUID == excludeGUID {
			continue
		}
		if !motion.matchesLiveState(alive) || luaRangePhase(motion.PhaseMask)&luaRangePhase(originPhase) == 0 {
			continue
		}
		// Winner by GetDistance (raw minus both reaches, floored at 0,
		// Object.cpp:1169-1173) under the shrinking i_range, strictly.
		// The entry gate is IsWithinDistInMap (raw < radius + reaches),
		// so radius 0 still matches raw < reachSum (adj 0) — the
		// adj < bestDist test alone would drop it (bestDist starts at
		// radius); the found flag keeps the first such match (ties
		// keep the first grid-visited, strict <).
		raw := distance3D(x, y, z, motion.X, motion.Y, motion.Z)
		if raw >= float64(radius)+originReach+float64(motion.combatReachOrDefault()) {
			continue
		}
		adj := raw - originReach - float64(motion.combatReachOrDefault())
		if adj < 0 {
			adj = 0
		}
		if !found || adj < bestDist {
			bestDist = adj
			bestGUID = motion.GUID
			found = true
		}
	}
	return bestGUID, found
}

// nearestGameObjectEntryInRange ports WorldObject::FindNearestGameObject
// (Object.cpp:2158-2166) with the NearestGameObjectEntryInObjectRangeCheck
// terms (GridNotifiers.h:736-760): same map and instance, matching entry,
// the spawned-only arm (spawnedOnly defaults to true at the condition call
// site), and 3D distance within radius (C++ IsWithinDistInMap). The checker's
// grid sweep is Go's runtime-plus-static container scan: registry entries
// are spawned by construction (despawned runtime gameobjects are deleted
// from the registry, hidden ones skipped by the scan), while static DB rows
// have no respawn-state model and are treated as in-grid, matching the
// spell-target scan's semantics. The checker's GUID self-exclusion is
// vacuous here — the search origin is always the player or a gossip/vendor
// creature while gameobject GUIDs carry the 0xF110 high part, so they can
// never collide. The InSamePhase leg rides the scan's phaseMask
// (IsWithinDistInMap, Object.cpp:1238-1241). Reports whether any
// gameobject qualifies.
func (s *session) nearestGameObjectEntryInRange(ctx context.Context, entry uint32, radius float32, x, y, z float32, originReach float64, originPhase uint32) bool {
	if s == nil || s.player == nil || s.server == nil {
		return false
	}
	return s.server.nearestGameObjectEntryInRange(ctx, s.player.Map, s.player.InstanceID, entry, radius, x, y, z, originReach, originPhase)
}

// nearestGameObjectEntryInRange is the map-level scan behind the session form.
func (s *Server) nearestGameObjectEntryInRange(ctx context.Context, mapID, instanceID, entry uint32, radius, x, y, z float32, originReach float64, originPhase uint32) bool {
	found := false
	s.scanNearbyGameObjectsAtServer(ctx, mapID, instanceID, x, y, radius+float32(originReach), func(g nearbyGameObject) {
		if found || g.entry != entry || luaRangePhase(g.phaseMask)&luaRangePhase(originPhase) == 0 {
			return
		}
		// IsWithinDistInMap with GO combat reach 0: raw strictly under
		// radius + origin reach (Object.cpp:1147-1164).
		if distance3D(x, y, z, g.x, g.y, g.z) >= float64(radius)+originReach {
			return
		}
		found = true
	})
	return found
}

// conditionTargetPos resolves a ConditionTarget index to a world position.
// Target 0 is the player in every context evalCondition serves; target 1 is
// the gossip/vendor creature, resolved through the creature motion registry
// by instance GUID. Any other target — or one whose position is unavailable
// — fails closed, matching the C++ null-target arm of CONDITION_DISTANCE_TO
// (ConditionMgr.cpp:432-437: toObject null leaves condMeets false).
// conditionTargetPosReach is conditionTargetPos plus the endpoint's
// combat reach, for CONDITION_DISTANCE_TO's GetDistance leg.
func (s *session) conditionTargetPosReach(target int64, creatureGUID uint64) (x, y, z float32, reach float64, ok bool) {
	if s == nil || s.player == nil {
		return 0, 0, 0, 0, false
	}
	switch target {
	case 0:
		return s.player.X, s.player.Y, s.player.Z, float64(s.player.CombatReach), true
	case 1:
		if s.server == nil || creatureGUID == 0 {
			return 0, 0, 0, 0, false
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, creatureGUID)
		s.server.motionMu.Unlock()
		if motion == nil {
			return 0, 0, 0, 0, false
		}
		return motion.X, motion.Y, motion.Z, float64(motion.CombatReach), true
	default:
		return 0, 0, 0, 0, false
	}
}

func (s *session) conditionTargetPos(target int64, creatureGUID uint64) (x, y, z float32, ok bool) {
	if s == nil || s.player == nil {
		return 0, 0, 0, false
	}
	switch target {
	case 0:
		return s.player.X, s.player.Y, s.player.Z, true
	case 1:
		if s.server == nil || creatureGUID == 0 {
			return 0, 0, 0, false
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, creatureGUID)
		s.server.motionMu.Unlock()
		if motion == nil {
			return 0, 0, 0, false
		}
		return motion.X, motion.Y, motion.Z, true
	default:
		return 0, 0, 0, false
	}
}

// conditionUnit is the Go rendering of a Unit endpoint of a condition
// target, for the arms that need ToUnit() on both object and toObject
// (CONDITION_RELATION_TO, ConditionMgr.cpp:386-420). Target 0 is the player;
// target 1 is the gossip/vendor creature, resolved through the creature
// motion registry by instance GUID like conditionTargetPos. Anything else —
// or an unresolvable target — fails closed, matching the C++ null-target arm.
type conditionUnit struct {
	isPlayer    bool
	guid        uint64
	ownerGUID   uint64 // UNIT_FIELD_SUMMONEDBY; players never carry one (Unit.h:1147)
	charmed     bool
	charmerGUID uint64
	faction     uint32 // faction template id; creatures only
	entry       uint32 // creature entry; 0 for the player
	vehicleBase uint64 // VehicleGUID stamp: player.VehicleGUID / motion.VehicleGUID
	standState  uint8  // UNIT_FIELD_BYTES_1 stand byte (CONDITION_STAND_STATE)
}

func (s *session) conditionTargetUnit(target int64, creatureGUID uint64) (conditionUnit, bool) {
	if s == nil || s.player == nil {
		return conditionUnit{}, false
	}
	switch target {
	case 0:
		return conditionUnit{isPlayer: true, guid: s.playerGUID, charmed: s.player.CharmerGUID != 0, charmerGUID: s.player.CharmerGUID, vehicleBase: s.player.VehicleGUID, standState: s.player.StandState}, true
	case 1:
		if s.server == nil || creatureGUID == 0 {
			return conditionUnit{}, false
		}
		if creatureGUID == s.playerGUID {
			return s.conditionTargetUnit(0, creatureGUID)
		}
		if other := s.server.findSessionByGUID(creatureGUID); other != nil {
			return other.conditionTargetUnit(0, creatureGUID)
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, creatureGUID)
		s.server.motionMu.Unlock()
		if motion == nil {
			return conditionUnit{}, false
		}
		return conditionUnit{
			guid:        creatureGUID,
			ownerGUID:   motionOwnerGUID(motion),
			charmed:     motion.Charmed,
			charmerGUID: motion.CharmerGUID,
			faction:     motion.Faction,
			entry:       motion.Entry,
			vehicleBase: motion.VehicleGUID,
			standState:  motion.StandState,
		}, true
	default:
		return conditionUnit{}, false
	}
}

// activePetType resolves the player's current pet to its PetType (the
// character_pet.PetType value Go stores on the pet motion at register time),
// the Pet::getPetType() source for CONDITION_PET_TYPE
// (ConditionMgr.cpp:527-533). A dismissed pet (PetGUID 0) or one whose motion
// is gone fails closed, matching the C++ GetPet() null arm.
func (s *session) activePetType() (uint8, bool) {
	if s == nil || s.player == nil || s.server == nil || s.player.PetGUID == 0 {
		return 0, false
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID)
	s.server.motionMu.Unlock()
	if motion == nil || motion.PetID == 0 {
		return 0, false
	}
	return motion.PetType, true
}

// charmerOrOwnerOrSelfGUID ports the identity resolution inside
// Unit::IsInPartyWith/IsInRaidWith via WorldObject::GetCharmerOrOwnerOrSelf
// (Object.cpp:2218-2225) and Unit::GetCharmerOrOwner (Unit.h:1175:
// IsCharmed() ? GetCharmer() : GetOwner(), else self). The C++ null-charmer
// fallback to self is not distinguished: a set charmer GUID resolves to the
// charmer, which is the live player session in every context evalCondition
// serves.
func charmerOrOwnerOrSelfGUID(u conditionUnit) uint64 {
	if u.charmed && u.charmerGUID != 0 {
		return u.charmerGUID
	}
	if !u.charmed && u.ownerGUID != 0 {
		return u.ownerGUID
	}
	return u.guid
}

// relationToMeets ports the CONDITION_RELATION_TO arms
// (ConditionMgr.cpp:386-420) over the two resolved unit endpoints.
func (s *session) relationToMeets(ctx context.Context, u1, u2 conditionUnit, relation uint32) bool {
	switch relation {
	case 0: // RELATION_SELF: unit == toUnit
		return u1.isPlayer == u2.isPlayer && u1.guid == u2.guid
	case 1, 2: // RELATION_IN_PARTY / RELATION_IN_RAID_OR_PARTY
		// Unit::IsInPartyWith (Unit.cpp:12126) / IsInRaidWith
		// (Unit.cpp:12155) via unitInGroupWith: charmer/owner-or-self
		// resolution on both sides (a groupmate's pet, a charmed
		// player), same subgroup for party vs same group for raid,
		// the TREAT_AS_RAID_UNIT cross arm, and the same-faction
		// creature arm.
		if s.server == nil {
			return false
		}
		return s.server.unitInGroupWith(s.player.Map, s.player.InstanceID, u1.guid, u2.guid, relation == 2)
	case 3: // RELATION_OWNED_BY: unit->GetOwnerGUID() == toUnit->GetGUID()
		return u1.ownerGUID != 0 && u1.ownerGUID == u2.guid
	case 4: // RELATION_PASSENGER_OF: unit->IsOnVehicle(toUnit)
		// (Unit.cpp:12074-12077: m_vehicle && m_vehicle == vehicle->GetVehicleKit();
		// the kit belongs to the vehicle base, which Go tracks as the
		// player's vehicle GUID)
		return u1.vehicleBase != 0 && u1.vehicleBase == u2.guid
	case 5: // RELATION_CREATED_BY: unit->GetCreatorGUID() == toUnit->GetGUID()
		// (Unit.h:1149: UNIT_FIELD_CREATEDBY; no Go model — players never
		// carry one and creature creators are untracked)
		return false
	default:
		return false
	}
}

// reactionRankTo ports WorldObject::GetReactionTo (Object.cpp:2708-2793)
// for the player/creature endpoint pairs Go condition contexts serve,
// returning the full ReputationRank (SharedDefines.h:209-220: HATED 0,
// HOSTILE 1, UNFRIENDLY 2, NEUTRAL 3, FRIENDLY 4, HONORED 5, REVERED 6,
// EXALTED 7). Self and charmer/owner-or-self identity are always friendly;
// the forced-reputation arm (SPELL_AURA_FORCE_REACTION) runs in the
// directional helpers; the duel/group/FFA_PVP player-controlled arms and the
// UNIT_FLAG2_IGNORE_REPUTATION check cannot fire here — endpoints are
// always player (0) versus creature (1), and Go models no creature FFA or
// ignore-reputation state.
func (s *session) reactionRankTo(u, toUnit conditionUnit) uint32 {
	if charmerOrOwnerOrSelfGUID(u) == charmerOrOwnerOrSelfGUID(toUnit) {
		return 4 // REP_FRIENDLY
	}
	var creature conditionUnit
	switch {
	case !u.isPlayer:
		creature = u
	case !toUnit.isPlayer:
		creature = toUnit
	default:
		return 4 // REP_FRIENDLY
	}
	player := playerPos{
		Race:        s.player.Race,
		Class:       s.player.Class,
		Reputations: playerReputationMap(s.player.Reputations),
		Sess:        s,
	}
	if s.server != nil {
		player.FactionTemplate = s.effectiveFactionTemplate(s.player.Race)
	}
	if u.isPlayer {
		return s.playerToCreatureRank(player, creature)
	}
	return s.creatureToPlayerRank(creature.faction, player)
}

// playerToCreatureRank ports the player->creature arms of
// WorldObject::GetReactionTo (Object.cpp:2737-2790): the reputation branch
// is hostile only when at war (else friendly), and non-reputation factions
// fall through to the faction-template terms. The contested-guard term
// fires in this direction only for a player-controlled creature (the
// player-controlled branch, Object.cpp:2763-2785, inside the reputation
// arm): against a wild guard the reaction falls through to
// GetFactionReactionTo, whose contested check reads the reacting
// template against the target's affecting player — creature->player
// only (Object.cpp:2806-2809).
func (s *session) playerToCreatureRank(player playerPos, creature conditionUnit) uint32 {
	tpl, found := s.factionTemplateEntry(creature.faction)
	if !found {
		return s.fallbackReactionRank(creature.faction, player.Race)
	}
	// Forced rank (Object.cpp:2720-2727): the reacting player's
	// SPELL_AURA_FORCE_REACTION rank against the target faction
	// decides before every other arm.
	if player.Sess != nil {
		if rank, forced := player.Sess.forcedReactionRank(tpl.Faction); forced {
			return rank
		}
	}
	// The contested/at-war binary (Object.cpp:2763-2785) runs only
	// when BOTH units are player-controlled; against a wild creature
	// the reaction falls through to GetFactionReactionTo with the
	// player's template as the reacting side (Object.cpp:2790).
	controlled := procActorIsPlayerGUID(creature.ownerGUID) || procActorIsPlayerGUID(creature.charmerGUID)
	if controlled {
		if rep, ok, err := s.server.Data.Reputation(tpl.Faction, player.Race, player.Class); err == nil && ok && rep.ReputationList >= 0 {
			if tpl.Flags&0x00001000 != 0 && player.Sess != nil && player.Sess.contestedPvPActive(time.Now()) { // FACTION_TEMPLATE_FLAG_CONTESTED_GUARD (DBCEnums.h:320)
				return 1 // REP_HOSTILE
			}
			if saved, has := player.Reputations[tpl.Faction]; has && saved.Flags&factionFlagAtWar != 0 {
				return 1 // REP_HOSTILE
			}
			return 4 // REP_FRIENDLY
		}
	}
	playerTpl, found := s.factionTemplateEntry(player.FactionTemplate)
	if !found {
		return 3 // REP_NEUTRAL — null reacting template (Object.cpp:2797-2799)
	}
	return s.factionTemplateCommonRank(playerTpl, tpl)
}

// creatureToPlayerRank ports the creature->player direction, which is the
// GetFactionReactionTo tail (Object.cpp:2795-2842): the CvP arm reads the
// player's actual standing rank and clamps it down to neutral at war, the
// contested-guard arm fires before the template terms, and the common
// faction check decides hostile/friendly/neutral.
func (s *session) creatureToPlayerRank(creatureFaction uint32, player playerPos) uint32 {
	tpl, found := s.factionTemplateEntry(creatureFaction)
	if !found {
		return 3 // REP_NEUTRAL — null faction template entry (Object.cpp:2797-2799)
	}
	// Forced rank (Object.cpp:2728-2733): with no affecting player on
	// the creature side, the target player's forced rank against the
	// creature faction decides before the GetFactionReactionTo tail.
	if player.Sess != nil {
		if rank, forced := player.Sess.forcedReactionRank(tpl.Faction); forced {
			return rank
		}
	}
	if tpl.Flags&0x00001000 != 0 && player.Sess != nil && player.Sess.contestedPvPActive(time.Now()) { // FACTION_TEMPLATE_FLAG_CONTESTED_GUARD (DBCEnums.h:320)
		return 1 // REP_HOSTILE
	}
	if rep, ok, err := s.server.Data.Reputation(tpl.Faction, player.Race, player.Class); err == nil && ok && rep.ReputationList >= 0 {
		standing := int64(rep.BaseStanding)
		atWar := false
		if saved, has := player.Reputations[tpl.Faction]; has {
			standing = int64(totalReputationStanding(saved))
			atWar = saved.Flags&factionFlagAtWar != 0
		}
		rank := reputationRank(standing)
		if atWar && rank > 3 {
			rank = 3 // CvP clamp: std::min(REP_NEUTRAL, repRank) (Object.cpp:2821-2822)
		}
		return rank
	}
	playerTpl, found := s.factionTemplateEntry(player.FactionTemplate)
	if !found {
		return 3 // REP_NEUTRAL — null target template (Object.cpp:2800-2803)
	}
	return s.factionTemplateCommonRank(tpl, playerTpl)
}

// factionTemplateEntry looks up a FactionTemplate row, failing closed to the
// fallback path when the data store is unavailable.
func (s *session) factionTemplateEntry(faction uint32) (wotlk.FactionTemplate, bool) {
	if s.server == nil || s.server.Data == nil || faction == 0 {
		return wotlk.FactionTemplate{}, false
	}
	tpl, found, err := s.server.Data.FactionTemplate(faction)
	if err != nil || !found {
		return wotlk.FactionTemplate{}, false
	}
	return tpl, true
}

// factionTemplateCommonRank ports the common faction based check tail of
// WorldObject::GetFactionReactionTo (Object.cpp:2826-2842) using
// FactionTemplateEntry::IsHostileTo/IsFriendlyTo (DBCStructure.h:697-722).
func (s *session) factionTemplateCommonRank(fromTpl, toTpl wotlk.FactionTemplate) uint32 {
	if factionTemplateHostileTo(fromTpl, toTpl) {
		return 1 // REP_HOSTILE
	}
	if factionTemplateFriendlyTo(fromTpl, toTpl) || factionTemplateFriendlyTo(toTpl, fromTpl) {
		return 4 // REP_FRIENDLY
	}
	if fromTpl.Flags&0x00002000 != 0 { // FACTION_TEMPLATE_FLAG_HOSTILE_BY_DEFAULT (DBCEnums.h:321)
		return 1 // REP_HOSTILE
	}
	return 3 // REP_NEUTRAL
}

// factionTemplateHostileTo ports FactionTemplateEntry::IsHostileTo
// (DBCStructure.h:710-722).
func factionTemplateHostileTo(a, b wotlk.FactionTemplate) bool {
	if b.Faction != 0 {
		for _, enemy := range a.Enemies {
			if enemy != 0 && enemy == b.Faction {
				return true
			}
		}
		for _, friend := range a.Friends {
			if friend != 0 && friend == b.Faction {
				return false
			}
		}
	}
	return a.EnemyGroup&b.FactionGroup != 0
}

// factionTemplateFriendlyTo ports FactionTemplateEntry::IsFriendlyTo
// (DBCStructure.h:697-709).
func factionTemplateFriendlyTo(a, b wotlk.FactionTemplate) bool {
	if b.Faction != 0 {
		for _, enemy := range a.Enemies {
			if enemy != 0 && enemy == b.Faction {
				return false
			}
		}
		for _, friend := range a.Friends {
			if friend != 0 && friend == b.Faction {
				return true
			}
		}
	}
	return a.FriendGroup&b.FactionGroup != 0 || a.FactionGroup&b.FriendGroup != 0
}

// fallbackReactionRank degrades the rank to the same fallback terms the
// hostile/friendly faction helpers use when DBC data is unavailable.
func (s *session) fallbackReactionRank(creatureFaction uint32, playerRace uint8) uint32 {
	if s.server != nil && s.server.isHostileFaction(creatureFaction, playerPos{Race: playerRace}) {
		return 1 // REP_HOSTILE
	}
	if isFriendlyFactionFallback(creatureFaction, playerRace) {
		return 4 // REP_FRIENDLY
	}
	return 3 // REP_NEUTRAL
}

// compareValuesFloat ports the float instantiation of TrinityCore
// CompareValues (Util.h:516), used by CONDITION_DISTANCE_TO against
// WorldObject::GetDistance and float(Value2).
func compareValuesFloat(compType int64, a, b float32) bool {
	switch compType {
	case 0:
		return a == b
	case 1:
		return a > b
	case 2:
		return a < b
	case 3:
		return a >= b
	case 4:
		return a <= b
	default:
		return false
	}
}

// compareValues ports TrinityCore CompareValues (COMP_TYPE_*).
func compareValues(compType int, a, b int64) bool {
	switch compType {
	case 0:
		return a == b
	case 1:
		return a > b
	case 2:
		return a < b
	case 3:
		return a >= b
	case 4:
		return a <= b
	default:
		return false
	}
}

// reputationRank converts a standing value to the ReputationRank bit index
// used by rank masks (HATED=0, HOSTILE=1, UNFRIENDLY=2, NEUTRAL=3,
// FRIENDLY=4, HONORED=5, REVERED=6, EXALTED=7).
// reputationRank mirrors ReputationMgr::ReputationToRank
// (ReputationMgr.cpp:34-44): PointsInRank[7] is 1000 and Reputation_Cap is
// 42999, so exalted starts at 42000 — not 42999.
func reputationRank(standing int64) uint32 {
	switch {
	case standing >= 42000:
		return 7
	case standing >= 21000:
		return 6
	case standing >= 9000:
		return 5
	case standing >= 3000:
		return 4
	case standing >= 0:
		return 3
	case standing >= -3000:
		return 2
	case standing >= -6000:
		return 1
	default:
		return 0
	}
}

// activeEventList returns the cached active event ids as a slice.
func (s *Server) activeEventList(ctx context.Context) []int64 {
	active := s.cachedActiveGameEvents(ctx)
	list := make([]int64, 0, len(active))
	for entry := range active {
		list = append(list, entry)
	}
	return list
}

// gameEventSpawnClause builds the SQL fragment and args filtering event
// spawns (GameEventMgr::GameEventSpawn/Unspawn, GameEventMgr.cpp:1281-1420):
// an untagged row always shows, a positive entry shows only while its
// event is active, and a negative entry shows only while its event is NOT
// active. The old form ANDed the positive arm with a negative arm that
// degenerated to `column IS NULL` (the active set never holds negative
// ids, so its placeholder list was always empty): every tagged row was
// hidden whenever any event was active, and negative-tagged rows were
// hidden even with no event active. A guid with two passing tag rows
// yields two joined rows; the bulk sweep loops dedupe by guid.
func gameEventSpawnClause(column string, active []int64, args *[]any) string {
	placeholders := ""
	var ids []any
	for _, entry := range active {
		if entry <= 0 {
			continue
		}
		if placeholders != "" {
			placeholders += ", "
		}
		placeholders += "?"
		ids = append(ids, entry)
	}
	clause := "(" + column + " IS NULL OR " + column + " = 0"
	if placeholders != "" {
		clause += " OR " + column + " IN (" + placeholders + ")"
		clause += " OR (" + column + " < 0 AND -" + column + " NOT IN (" + placeholders + "))"
		*args = append(*args, ids...)
		*args = append(*args, ids...)
	} else {
		clause += " OR " + column + " < 0"
	}
	return clause + ")"
}

// gameEventNPCFlagJoin returns a COALESCE-able sum of event npc flags that
// apply to a spawn while their events run (game_event_npcflag).
func (s *Server) gameEventNPCFlagClause(ctx context.Context, args *[]any) (string, bool) {
	active := s.activeEventList(ctx)
	if len(active) == 0 {
		return "0", false
	}
	placeholders := ""
	for i, entry := range active {
		if i > 0 {
			placeholders += ", "
		}
		placeholders += "?"
		*args = append(*args, entry)
	}
	return "(SELECT COALESCE(SUM(nf.npcflag), 0) FROM game_event_npcflag nf WHERE nf.guid = c.guid AND nf.eventEntry IN (" + placeholders + "))", true
}

// gameEventModelEquipOverride is one game_event_model_equip row for an
// active event with its equipment items resolved (GameEventMgr::
// ChangeEquipOrModel, GameEventMgr.cpp:1422-1479; load
// GameEventMgr.cpp:501-545): equipment_id 0 clears the three virtual
// item slots (Creature::LoadEquipment(0), Creature.cpp:1798-1807), and a
// positive equipment_id with no creature_equip_template row drops the
// whole row at load, so the fetch excludes it.
type gameEventModelEquipOverride struct {
	modelID     uint32
	equipmentID uint32
	item1       uint32
	item2       uint32
	item3       uint32
}

// gameEventModelEquipOverrides loads the active events' model/equipment
// changes keyed by creature guid, lowest event first when two active
// events change the same guid (C++ applies in activation order; Go has
// no activation order, so the choice is deterministic rather than exact).
func (s *Server) gameEventModelEquipOverrides(ctx context.Context, active []int64) map[uint32]gameEventModelEquipOverride {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || len(active) == 0 {
		return nil
	}
	placeholders := ""
	args := make([]any, 0, len(active))
	for _, entry := range active {
		if entry <= 0 {
			continue
		}
		if placeholders != "" {
			placeholders += ", "
		}
		placeholders += "?"
		args = append(args, entry)
	}
	if placeholders == "" {
		return nil
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT gem.guid, gem.modelid, gem.equipment_id, COALESCE(eq.ItemID1, 0), COALESCE(eq.ItemID2, 0), COALESCE(eq.ItemID3, 0) FROM game_event_model_equip gem JOIN creature c ON c.guid = gem.guid LEFT JOIN creature_equip_template eq ON eq.CreatureID = c.id AND eq.ID = gem.equipment_id WHERE gem.eventEntry IN (`+placeholders+`) AND (gem.equipment_id = 0 OR eq.CreatureID IS NOT NULL) ORDER BY gem.eventEntry`, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	overrides := make(map[uint32]gameEventModelEquipOverride)
	for rows.Next() {
		var guid, modelID, equipmentID, item1, item2, item3 int64
		if err := rows.Scan(&guid, &modelID, &equipmentID, &item1, &item2, &item3); err != nil {
			continue
		}
		if _, dup := overrides[uint32(guid)]; dup {
			continue
		}
		overrides[uint32(guid)] = gameEventModelEquipOverride{modelID: uint32(modelID), equipmentID: uint32(equipmentID), item1: uint32(item1), item2: uint32(item2), item3: uint32(item3)}
	}
	return overrides
}
