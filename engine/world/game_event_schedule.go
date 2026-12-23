package world

import (
	"context"
	"slices"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
)

const (
	maxGameEventCheckDelay = 86400
	holidayYearMinutes     = 12 * 30 * 24 * 60 // YEAR / MINUTE (Common.h:68-69)
	holidayWeekMinutes     = 7 * 24 * 60
)

// holidayEntry is one Holidays.dbc row (DBCStructure.h:864) with its `holiday_dates` rows applied.
type holidayEntry struct {
	ID            uint32
	Durations     [10]uint32
	Dates         [26]uint32
	Region        uint32
	Looping       uint32
	CalendarFlags [10]uint32
	Texture       string
	Priority      uint32
	FilterType    int32
}

// holidayTable is sHolidaysStore plus GameEventMgr::modifiedHolidays, the sorted changed ids.
type holidayTable struct {
	entries  map[uint32]*holidayEntry
	modified []uint32
}

// loadHolidays reads Holidays.dbc and ports GameEventMgr::LoadHolidayDates (GameEventMgr.cpp:965-1011), once.
func (s *Server) loadHolidays(ctx context.Context) *holidayTable {
	if s == nil {
		return &holidayTable{}
	}
	s.holidayMu.Lock()
	defer s.holidayMu.Unlock()
	if s.holidays != nil {
		return s.holidays
	}
	table := &holidayTable{entries: make(map[uint32]*holidayEntry)}
	if s.Data == nil {
		return table
	}
	file, err := s.Data.File("Holidays")
	if err != nil {
		return table
	}
	for idx := 0; idx < file.Records(); idx++ {
		rec, err := file.Record(idx)
		if err != nil {
			continue
		}
		entry := &holidayEntry{}
		entry.ID, _ = rec.Uint32(0)
		for i := range entry.Durations {
			entry.Durations[i], _ = rec.Uint32(1 + i)
		}
		for i := range entry.Dates {
			entry.Dates[i], _ = rec.Uint32(11 + i)
		}
		entry.Region, _ = rec.Uint32(37)
		entry.Looping, _ = rec.Uint32(38)
		for i := range entry.CalendarFlags {
			entry.CalendarFlags[i], _ = rec.Uint32(39 + i)
		}
		entry.Texture, _ = rec.String(51)
		entry.Priority, _ = rec.Uint32(52)
		entry.FilterType, _ = rec.Int32(53)
		table.entries[entry.ID] = entry
	}
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT id, date_id, date_value, holiday_duration FROM holiday_dates")
		if err != nil {
			return table
		}
		defer rows.Close()
		for rows.Next() {
			var id, dateID, date, duration uint32
			if rows.Scan(&id, &dateID, &date, &duration) != nil {
				continue
			}
			entry := table.entries[id]
			if entry == nil {
				s.gameEventError("holiday_dates entry has invalid holiday id", "holiday", id)
				continue
			}
			if dateID >= uint32(len(entry.Dates)) {
				s.gameEventError("holiday_dates entry has out of range date_id", "holiday", id, "date_id", dateID)
				continue
			}
			entry.Dates[dateID] = date
			if duration != 0 {
				entry.Durations[0] = duration
			}
			if at, found := slices.BinarySearch(table.modified, id); !found {
				table.modified = slices.Insert(table.modified, at, id)
			}
		}
	}
	s.holidays = table
	return table
}

func (s *Server) gameEventError(message string, args ...any) {
	if s.Logger != nil {
		s.Logger.Error(message, args...)
	}
}

// setHolidayEventTime ports GameEventMgr::SetHolidayEventTime (GameEventMgr.cpp:1756-1842): the stage's
// length, repeat interval and next start come from the holiday instead of the `game_event` row.
func setHolidayEventTime(event *gameEventFull, holiday *holidayEntry, now time.Time) {
	stage := event.HolidayStage - 1
	event.Length = int64(holiday.Durations[stage]) * 60
	var stageOffset int64
	for _, hours := range holiday.Durations[:stage] {
		stageOffset += int64(hours) * 3600
	}
	switch holiday.FilterType {
	case -1:
		event.Occurrence = holidayYearMinutes
	case 0:
		event.Occurrence = holidayWeekMinutes
	}
	if holiday.Looping != 0 {
		event.Occurrence = 0
		for i := 0; i < len(holiday.Durations) && holiday.Durations[i] != 0; i++ {
			event.Occurrence += int64(holiday.Durations[i]) * 60
		}
	}
	singleDate := holiday.Dates[0]>>24&0x1F == 31
	for _, date := range holiday.Dates {
		if date == 0 {
			return
		}
		startIn := func(year int) int64 {
			return time.Date(year, time.Month(date>>20&0xF)+1, int(date>>14&0x3F)+1, int(date>>6&0x1F), int(date&0x3F), 0, 0, time.Local).Unix()
		}
		year := int(date>>24&0x1F) + 2000
		if singleDate {
			year = now.Local().Year() - 1
		}
		if start := startIn(year); now.Unix() < start+event.Length*60 {
			event.Start = start + stageOffset
			return
		}
		if singleDate {
			event.Start = startIn(year+1) + stageOffset
			return
		}
	}
}

// localTimestamp turns a DATETIME read as UTC seconds into the server-local time UNIX_TIMESTAMP returns.
func localTimestamp(seconds int64) int64 {
	if seconds == 0 {
		return 0
	}
	t := time.Unix(seconds, 0).UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.Local).Unix()
}

// gameEventTable loads the `game_event` rows once, holiday times applied, like the first leg of
// GameEventMgr::LoadFromDB (GameEventMgr.cpp:234-303). The returned map is never changed.
func (s *Server) gameEventTable(ctx context.Context) map[int64]gameEventFull {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	s.gameEventTableMu.Lock()
	defer s.gameEventTableMu.Unlock()
	if s.gameEvents != nil {
		return s.gameEvents
	}
	holidays := s.loadHolidays(ctx)
	sqlite := s.WorldStore.Backend == database.BackendSQLite
	start, end := "UNIX_TIMESTAMP(start_time)", "UNIX_TIMESTAMP(end_time)"
	if sqlite {
		start, end = "CAST(strftime('%s', start_time) AS INTEGER)", "CAST(strftime('%s', end_time) AS INTEGER)"
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT eventEntry, COALESCE("+start+", 0), COALESCE("+end+", 0), occurence, length, holiday, holidayStage, COALESCE(description, ''), world_event, COALESCE(announce, 0) FROM game_event")
	if err != nil {
		return nil
	}
	defer rows.Close()
	events := make(map[int64]gameEventFull)
	now := time.Now()
	for rows.Next() {
		var event gameEventFull
		if err := rows.Scan(&event.Entry, &event.Start, &event.End, &event.Occurrence, &event.Length, &event.Holiday, &event.HolidayStage, &event.Description, &event.WorldEvent, &event.Announce); err != nil {
			s.gameEventError("game event row skipped", "error", err)
			continue
		}
		if sqlite {
			event.Start, event.End = localTimestamp(event.Start), localTimestamp(event.End)
		}
		if event.Entry == 0 {
			s.gameEventError("`game_event`: game event entry 0 is reserved and can't be used.")
			continue
		}
		if event.Length == 0 && event.WorldEvent == gameEventStateNormal {
			s.gameEventError("`game_event`: game event is not a world event and has length = 0, thus cannot be used.", "event", event.Entry)
		} else if event.Holiday != 0 && s.Data != nil {
			holiday := holidays.entries[uint32(event.Holiday)]
			switch {
			case holiday == nil:
				s.gameEventError("`game_event`: game event contains nonexisting holiday id", "event", event.Entry, "holiday", event.Holiday)
				event.Holiday = 0
			case event.HolidayStage > int64(len(holiday.Durations)):
				s.gameEventError("`game_event`: game event has out of range holidayStage", "event", event.Entry, "stage", event.HolidayStage)
				event.HolidayStage = 0
			case event.HolidayStage == 0:
			case holiday.Dates[0] == 0 || holiday.Durations[0] == 0:
				s.gameEventError("Missing date or duration for holiday", "holiday", event.Holiday)
			default:
				setHolidayEventTime(&event, holiday, now)
			}
		}
		events[event.Entry] = event
	}
	if rows.Err() != nil {
		return events
	}
	s.gameEvents = events
	return events
}

// checkOneGameEvent ports GameEventMgr::CheckOneGameEvent (GameEventMgr.cpp:43-82).
func checkOneGameEvent(event gameEventFull, prereqs []int64, states, nextstarts map[int64]int64, now int64) bool {
	if event.WorldEvent != gameEventStateNormal {
		return checkOneWorldGameEvent(event.State, event.NextStart, prereqs, states, nextstarts, now)
	}
	if event.Start >= now || now >= event.End {
		return false
	}
	occurrence := event.Occurrence * 60
	return event.Length > 0 && (occurrence <= 0 || (now-event.Start)%occurrence < event.Length*60)
}

// refreshActiveGameEvents is the activation part of GameEventMgr::Update (GameEventMgr.cpp:1086-1160):
// it re-evaluates every event, clears the world state of the inactive ones and schedules the next check.
func (s *Server) refreshActiveGameEvents(ctx context.Context) {
	data := s.loadGameEventDataMap(ctx)
	states, nextstarts := make(map[int64]int64, len(data)), make(map[int64]int64, len(data))
	var prereqs map[int64][]int64
	for id, event := range data {
		states[id], nextstarts[id] = event.State, event.NextStart
		if event.State == gameEventStateWorldInactive && prereqs == nil {
			prereqs = s.loadGameEventPrerequisites(ctx)
		}
	}
	now := time.Now()
	active, delay := make(map[int64]struct{}), int64(maxGameEventCheckDelay)
	for id, event := range data {
		if checkOneGameEvent(event, prereqs[id], states, nextstarts, now.Unix()) {
			active[id] = struct{}{}
		} else {
			s.setWorldState(ctx, uint32(id), 0)
		}
		delay = min(delay, gameEventNextCheck(event, now.Unix()))
	}
	s.activeGameEventMu.Lock()
	s.activeGameEvents = active
	s.nextGameEventUpdate = now.Add(time.Duration(delay+1) * time.Second)
	s.activeGameEventMu.Unlock()
}

// cachedActiveGameEvents is GameEventMgr::GetActiveEventList. The first call runs
// GameEventMgr::StartSystem; the returned set is replaced on change, never modified.
func (s *Server) cachedActiveGameEvents(ctx context.Context) map[int64]struct{} {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	s.activeGameEventMu.RLock()
	active := s.activeGameEvents
	s.activeGameEventMu.RUnlock()
	if active != nil {
		return active
	}
	s.gameEventStartMu.Lock()
	defer s.gameEventStartMu.Unlock()
	s.activeGameEventMu.RLock()
	active = s.activeGameEvents
	s.activeGameEventMu.RUnlock()
	if active == nil {
		s.refreshActiveGameEvents(ctx)
		s.startArenaSeason(ctx)
	}
	s.activeGameEventMu.RLock()
	defer s.activeGameEventMu.RUnlock()
	return s.activeGameEvents
}

// startArenaSeason ports GameEventMgr::StartArenaSeason (GameEventMgr.cpp:1062-1084).
func (s *Server) startArenaSeason(ctx context.Context) {
	season := s.Config.ArenaSeasonID
	var eventID int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT eventEntry FROM game_event_arena_seasons WHERE season = ?", season).Scan(&eventID); err != nil {
		s.gameEventError("ArenaSeason must be an existing Arena Season.", "season", season)
		return
	}
	if _, ok := s.gameEventTable(ctx)[eventID]; !ok {
		s.gameEventError("EventEntry for ArenaSeason does not exist.", "event", eventID, "season", season)
		return
	}
	s.setActiveGameEvent(eventID, true)
	s.applyGameEventScheduleRewrite(ctx, eventID, true)
}

// setActiveGameEvent is GameEventMgr::AddActiveEvent and RemoveActiveEvent (GameEventMgr.h:155-156).
func (s *Server) setActiveGameEvent(eventID int64, active bool) {
	s.activeGameEventMu.Lock()
	defer s.activeGameEventMu.Unlock()
	next := make(map[int64]struct{}, len(s.activeGameEvents)+1)
	for id := range s.activeGameEvents {
		next[id] = struct{}{}
	}
	if active {
		next[eventID] = struct{}{}
	} else {
		delete(next, eventID)
	}
	s.activeGameEvents = next
}

// forceGameEventUpdate is World::ForceGameEventUpdate (World.cpp:2581-2587): the next world tick re-evaluates the events.
func (s *Server) forceGameEventUpdate() {
	s.activeGameEventMu.Lock()
	s.nextGameEventUpdate = time.Time{}
	s.activeGameEventMu.Unlock()
}

// updateGameEvents runs GameEventMgr::Update when its timer passed (World.cpp:2525-2533).
func (s *Server) updateGameEvents(ctx context.Context) {
	s.cachedActiveGameEvents(ctx)
	s.activeGameEventMu.RLock()
	due := !time.Now().Before(s.nextGameEventUpdate)
	s.activeGameEventMu.RUnlock()
	if !due {
		return
	}
	forced := s.updateWorldGameEvents(ctx)
	s.refreshActiveGameEvents(ctx)
	if forced {
		s.forceGameEventUpdate()
	}
}

// cachedActiveGameHolidays lists the holidays of the active events for IsHolidayActive (GameEventMgr.cpp:1844-1857).
func (s *Server) cachedActiveGameHolidays(ctx context.Context) map[int64]struct{} {
	holidays := make(map[int64]struct{})
	events := s.gameEventTable(ctx)
	for id := range s.cachedActiveGameEvents(ctx) {
		if holiday := events[id].Holiday; holiday > 0 {
			holidays[holiday] = struct{}{}
		}
	}
	return holidays
}

// updateHolidayWorldState ports GameEventMgr::UpdateWorldStates (GameEventMgr.cpp:1595-1614): a Call to
// Arms start or stop sets the battleground's holiday world state for everyone online.
func (s *Server) updateHolidayWorldState(holiday int64, active bool) {
	if holiday == 0 || s.Data == nil {
		return
	}
	for _, bgTypeID := range []uint32{1, 2, 3, 7, 9, 30} {
		if bgWeekendHolidayID(bgTypeID) != holiday {
			continue
		}
		file, err := s.Data.File("BattlemasterList")
		if err != nil {
			return
		}
		rec, ok := file.Find(bgTypeID)
		if !ok {
			return
		}
		worldState, _ := rec.Uint32(29)
		if worldState == 0 {
			return
		}
		var value uint32
		if active {
			value = 1
		}
		s.sessionsMu.RLock()
		sessions := make([]*session, 0, len(s.sessions))
		for sess := range s.sessions {
			if sess != nil && sess.player != nil && sess.worldReady.Load() {
				sessions = append(sessions, sess)
			}
		}
		s.sessionsMu.RUnlock()
		for _, sess := range sessions {
			sess.sendWorldState(worldState, value)
		}
		return
	}
}

// gameEventQuest is one `game_event_creature_quest` or `game_event_gameobject_quest` row.
type gameEventQuest struct {
	event        int64
	entry, quest uint32
}

// gameEventQuests loads the quest givers that only start a quest while its event runs
// (GameEventMgr::LoadFromDB, GameEventMgr.cpp:568-645), keyed by the starter table they extend.
func (s *Server) gameEventQuests(ctx context.Context, starterTable string) []gameEventQuest {
	table := map[string]string{"creature_queststarter": "game_event_creature_quest", "gameobject_queststarter": "game_event_gameobject_quest"}[starterTable]
	if table == "" || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	s.gameEventQuestMu.Lock()
	defer s.gameEventQuestMu.Unlock()
	if quests, ok := s.gameEventQuestRows[table]; ok {
		return quests
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT eventEntry, id, quest FROM "+table+" ORDER BY eventEntry, id, quest")
	if err != nil {
		return nil
	}
	defer rows.Close()
	quests := []gameEventQuest{}
	for rows.Next() {
		var row gameEventQuest
		if rows.Scan(&row.event, &row.entry, &row.quest) == nil {
			quests = append(quests, row)
		}
	}
	if rows.Err() != nil {
		return quests
	}
	if s.gameEventQuestRows == nil {
		s.gameEventQuestRows = make(map[string][]gameEventQuest)
	}
	s.gameEventQuestRows[table] = quests
	return quests
}

// questRelationIDs lists the quests of a giver: the relation table plus the quests of the running
// events (GameEventMgr::UpdateEventQuests, GameEventMgr.cpp:1540-1592).
func (s *Server) questRelationIDs(ctx context.Context, table string, entry uint32) ([]uint32, error) {
	ids, err := loadQuestRelationIDs(ctx, s.WorldStore.DB, table, entry)
	if err != nil {
		return nil, err
	}
	var active map[int64]struct{}
	for _, row := range s.gameEventQuests(ctx, table) {
		if row.entry != entry {
			continue
		}
		if active == nil {
			active = s.cachedActiveGameEvents(ctx)
		}
		if _, ok := active[row.event]; ok && !slices.Contains(ids, row.quest) {
			ids = append(ids, row.quest)
		}
	}
	return ids, nil
}

// hasQuestRelation reports whether the giver is related to the quest, running events included.
func (s *Server) hasQuestRelation(ctx context.Context, table string, entry, questID uint32) bool {
	if questRelationExists(ctx, s.WorldStore.DB, table, entry, questID) {
		return true
	}
	for _, row := range s.gameEventQuests(ctx, table) {
		if row.entry == entry && row.quest == questID {
			if _, ok := s.cachedActiveGameEvents(ctx)[row.event]; ok {
				return true
			}
		}
	}
	return false
}
