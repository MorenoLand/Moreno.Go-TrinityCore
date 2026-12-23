package world

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"regexp"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
)

const (
	worldStateArenaDistributionTime uint32 = 20001
	worldStateCalendarCleanupTime   uint32 = 20009
	calendarOldEventsAge                   = 30 * 86400
	langDistArenaPointsStart               = 741
	langDistArenaPointsOnlineStart         = 742
	langDistArenaPointsOnlineEnd           = 743
	langDistArenaPointsTeamStart           = 744
	langDistArenaPointsTeamEnd             = 745
	langDistArenaPointsEnd                 = 746
	langAutoBroadcast                      = 11000
	worldServerRevision                    = "MorenoCore"
)

// printfIntegerVerb finds the %u and %i verbs of a trinity_string text, with their flags and width.
var printfIntegerVerb = regexp.MustCompile(`%%|%[-+ #0]*\d*[ui]`)

// worldJobs holds the World::Update interval timers (World.cpp:2100-2120).
type worldJobs struct {
	uptime, logCleanup, autoBroadcast, oldCharacters, arenaCheck time.Duration
	nextCalendarCleanup, nextArenaDistribution                   int64
	maxPlayers                                                   int
}

// startWorldJobs runs the one-time queries of World::SetInitialWorldSettings.
func (s *Server) startWorldJobs(ctx context.Context) {
	now := time.Now().Unix()
	if s.AuthStore != nil && s.AuthStore.DB != nil {
		realmType := s.Config.GameType
		if realmType == 16 {
			realmType = 1
		}
		_, _ = s.AuthStore.DB.ExecContext(ctx, "UPDATE realmlist SET icon = ?, timezone = ? WHERE id = ?", realmType, s.Config.RealmZone, s.RealmID)
		_, _ = s.AuthStore.DB.ExecContext(ctx, "INSERT INTO uptime (realmid, starttime, uptime, revision) VALUES (?, ?, 0, ?)", s.RealmID, applicationStartTime.Unix(), worldServerRevision)
		_, _ = s.AuthStore.DB.ExecContext(ctx, "DELETE FROM ip_banned WHERE unbandate <= ? AND unbandate <> bandate", now)
	}
	if s.Config.CharDeleteKeepDays != 0 {
		s.deleteOldCharacters(ctx, s.Config.CharDeleteKeepDays)
	}
	next := localHourTimestamp(now, uint8(s.Config.CalendarDeleteOldEventsHour))
	stored := int64(s.getWorldState(worldStateCalendarCleanupTime))
	if stored < now {
		next -= 86400
	}
	s.jobs.nextCalendarCleanup = next
	if stored == 0 {
		s.setWorldState(ctx, worldStateCalendarCleanupTime, uint64(next))
	}
	if s.Config.ArenaAutoDistributePoints && s.Config.ArenaSeasonInProgress {
		s.jobs.nextArenaDistribution = max(int64(s.getWorldState(worldStateArenaDistributionTime)), now)
	}
}

// updateWorldJobs runs the periodic database and broadcast legs of World::Update (World.cpp:2361-2494).
func (s *Server) updateWorldJobs(ctx context.Context, now time.Time, diff time.Duration) {
	jobs := &s.jobs
	jobs.maxPlayers = max(jobs.maxPlayers, s.activeSessionCount())
	if now.Unix() > jobs.nextCalendarCleanup {
		jobs.nextCalendarCleanup += 86400
		s.setWorldState(ctx, worldStateCalendarCleanupTime, uint64(jobs.nextCalendarCleanup))
		s.deleteOldCalendarEvents(ctx, now.Unix()-calendarOldEventsAge)
	}
	if jobTimerPassed(&jobs.uptime, diff, time.Duration(s.Config.UptimeUpdateInterval)*time.Minute) && s.AuthStore != nil {
		_, _ = s.AuthStore.ExecStatement(ctx, "LOGIN_UPD_UPTIME_PLAYERS", int64(time.Since(applicationStartTime)/time.Second), jobs.maxPlayers, s.RealmID, applicationStartTime.Unix())
	}
	if s.Config.LogDBClearTime > 0 && jobTimerPassed(&jobs.logCleanup, diff, time.Duration(s.Config.LogDBClearInterval)*time.Minute) && s.AuthStore != nil {
		_, _ = s.AuthStore.ExecStatement(ctx, "LOGIN_DEL_OLD_LOGS", s.Config.LogDBClearTime, now.Unix(), s.RealmID)
	}
	if s.Config.AutoBroadcast && jobTimerPassed(&jobs.autoBroadcast, diff, time.Duration(s.Config.AutoBroadcastInterval)*time.Millisecond) {
		s.sendAutoBroadcast(ctx)
	}
	if jobTimerPassed(&jobs.oldCharacters, diff, 24*time.Hour) && s.Config.CharDeleteKeepDays != 0 {
		s.deleteOldCharacters(ctx, s.Config.CharDeleteKeepDays)
	}
	if s.Config.ArenaAutoDistributePoints {
		s.updateArenaDistribution(ctx, now.Unix(), diff)
	}
}

// jobTimerPassed advances an IntervalTimer and resets it once the interval has passed.
func jobTimerPassed(timer *time.Duration, diff, interval time.Duration) bool {
	if *timer += diff; *timer < interval {
		return false
	}
	*timer = 0
	return true
}

// activeSessionCount is World::GetActiveSessionCount: authenticated sessions outside the login queue.
func (s *Server) activeSessionCount() int {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	count := 0
	for sess := range s.sessions {
		if sess.authed && !sess.inQueue {
			count++
		}
	}
	return count
}

// updateArenaDistribution is the automatic distribution leg of BattlegroundMgr::Update (BattlegroundMgr.cpp:167-186).
func (s *Server) updateArenaDistribution(ctx context.Context, now int64, diff time.Duration) {
	if s.jobs.arenaCheck >= diff {
		s.jobs.arenaCheck -= diff
		return
	}
	if now > s.jobs.nextArenaDistribution {
		_, _ = s.distributeArenaPoints(ctx)
		last := int64(s.getWorldState(worldStateArenaDistributionTime))
		if last == 0 {
			last = s.jobs.nextArenaDistribution
		}
		s.jobs.nextArenaDistribution = last + 86400*int64(s.Config.ArenaAutoDistributeInterval)
		s.setWorldState(ctx, worldStateArenaDistributionTime, uint64(s.jobs.nextArenaDistribution))
	}
	s.jobs.arenaCheck = 10 * time.Minute
}

// distributeArenaPoints is ArenaTeamMgr::DistributeArenaPoints with its world announcements (ArenaTeamMgr.cpp:138-190).
func (s *Server) distributeArenaPoints(ctx context.Context) (uint32, error) {
	s.sendWorldString(ctx, langDistArenaPointsStart)
	s.sendWorldString(ctx, langDistArenaPointsOnlineStart)
	total, err := s.FlushWeeklyArenaPoints(ctx)
	if err != nil {
		return 0, err
	}
	for _, id := range []uint32{langDistArenaPointsOnlineEnd, langDistArenaPointsTeamStart, langDistArenaPointsTeamEnd, langDistArenaPointsEnd} {
		s.sendWorldString(ctx, id)
	}
	return total, nil
}

// sendWorldString is World::SendWorldText for one trinity_string entry.
func (s *Server) sendWorldString(ctx context.Context, entry uint32, args ...any) {
	if text, ok := s.loadTrinityString(ctx, entry, args...); ok {
		s.sendGlobalSysMessage(ctx, text)
	}
}

// loadTrinityString reads one trinity_string text and formats its printf arguments.
func (s *Server) loadTrinityString(ctx context.Context, entry uint32, args ...any) (string, bool) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return "", false
	}
	var text string
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT content_default FROM trinity_string WHERE entry = ?", entry).Scan(&text); err != nil || text == "" {
		return "", false
	}
	if len(args) != 0 {
		text = fmt.Sprintf(printfIntegerVerb.ReplaceAllStringFunc(text, func(verb string) string {
			if verb == "%%" {
				return verb
			}
			return verb[:len(verb)-1] + "d"
		}), args...)
	}
	return text, true
}

// trinityString is ObjectMgr::GetTrinityString plus formatting; a missing row reads "<error>".
func (s *Server) trinityString(ctx context.Context, entry uint32, args ...any) string {
	if text, ok := s.loadTrinityString(ctx, entry, args...); ok {
		return text
	}
	return "<error>"
}

// sendSysString is ChatHandler::PSendSysMessage for one trinity_string entry.
func (s *session) sendSysString(ctx context.Context, entry uint32, args ...any) {
	s.sendSysMessage(s.server.trinityString(ctx, entry, args...))
}

// sendAutoBroadcast is World::SendAutoBroadcast (World.cpp:3143-3200).
func (s *Server) sendAutoBroadcast(ctx context.Context) {
	if s.AuthStore == nil || s.AuthStore.DB == nil {
		return
	}
	rows, err := s.AuthStore.QueryStatement(ctx, "LOGIN_SEL_AUTOBROADCAST", s.RealmID)
	if err != nil {
		return
	}
	var texts []string
	var weights []uint32
	total := uint32(0)
	for rows.Next() {
		var id, weight uint32
		var text string
		if rows.Scan(&id, &weight, &text) == nil {
			texts, weights, total = append(texts, text), append(weights, weight), total+weight
		}
	}
	rows.Close()
	if len(texts) == 0 {
		return
	}
	message := texts[rand.IntN(len(texts))]
	if total != 0 {
		roll := rand.Uint32N(total)
		for i, weight := range weights {
			if roll < weight {
				message = texts[i]
				break
			}
			roll -= weight
		}
	}
	if s.Config.AutoBroadcastCenter == 0 || s.Config.AutoBroadcastCenter == 2 {
		s.sendWorldString(ctx, langAutoBroadcast, message)
	}
	if s.Config.AutoBroadcastCenter == 1 || s.Config.AutoBroadcastCenter == 2 {
		s.broadcastNotificationAll(message)
	}
}

// deleteOldCalendarEvents is CalendarMgr::DeleteOldEvents (CalendarMgr.cpp:365-376).
func (s *Server) deleteOldCalendarEvents(ctx context.Context, before int64) {
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT id FROM calendar_events WHERE eventtime < ?", before)
	if err != nil {
		return
	}
	var events []uint64
	for rows.Next() {
		var id uint64
		if rows.Scan(&id) == nil {
			events = append(events, id)
		}
	}
	rows.Close()
	for _, id := range events {
		(&session{server: s}).calendarRemoveEventFully(ctx, s.CharactersStore.DB, id, 0)
	}
}

// deleteOldCharacters is Player::DeleteOldCharacters (Player.cpp:4585-4603).
func (s *Server) deleteOldCharacters(ctx context.Context, keepDays uint32) {
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	rows, err := s.CharactersStore.QueryStatement(ctx, database.StatementID("CHAR_SEL_CHAR_OLD_CHARS"), time.Now().Unix()-int64(keepDays)*86400)
	if err != nil {
		return
	}
	type oldCharacter struct {
		guid    uint64
		account sql.NullInt64
	}
	var old []oldCharacter
	for rows.Next() {
		var row oldCharacter
		if rows.Scan(&row.guid, &row.account) == nil {
			old = append(old, row)
		}
	}
	rows.Close()
	remover := &session{server: s}
	for _, row := range old {
		remover.deleteCharacterFromDB(ctx, row.guid, uint32(row.account.Int64))
		remover.refreshRealmCharacterCount(ctx, uint32(row.account.Int64))
	}
}
