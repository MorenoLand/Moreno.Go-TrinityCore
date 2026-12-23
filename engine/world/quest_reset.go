package world

import (
	"context"
	"time"
)

// checkQuestResetTimes ports World::CheckQuestResetTimes
// (World.cpp:3335-3345): the world tick runs it on every update, and a
// missing (0) next-reset worldstate fires immediately — the same
// self-healing C++ gets from InitQuestResetTimes plus the startup check
// (World.cpp:2192-2193).
func (s *Server) checkQuestResetTimes(ctx context.Context, now time.Time) {
	if s == nil {
		return
	}
	if next := int64(s.getWorldState(worldStateDailyQuestResetTime)); next <= now.Unix() {
		s.resetDailyQuests(ctx, now)
	}
	// World::Update (World.cpp:2355-2358) checks the BG reset time on
	// every update alongside the quest resets.
	if next := int64(s.getWorldState(worldStateBgDailyResetTime)); next <= now.Unix() {
		s.resetRandomBG(ctx, now)
	}
	if next := int64(s.getWorldState(worldStateWeeklyQuestResetTime)); next <= now.Unix() {
		s.resetWeeklyQuests(ctx, now)
	}
	if next := int64(s.getWorldState(worldStateMonthlyQuestResetTime)); next <= now.Unix() {
		s.resetMonthlyQuests(ctx, now)
	}
}

// questResetTimeHour reads CONFIG_DAILY_QUEST_RESET_TIME_HOUR; 3 when
// the server is absent (the World.cpp:982 default).
func (s *Server) questResetTimeHour() uint32 {
	if s == nil {
		return 3
	}
	return s.Config.DailyQuestResetTimeHour
}

// resetQuestSessions collects the online sessions whose in-memory quest
// state a reset leg clears, mirroring World::Reset*Quests' session loop
// (World.cpp:3245-3247 and kin).
func (s *Server) resetQuestSessions() []*session {
	if s == nil {
		return nil
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	targets := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess != nil && sess.player != nil {
			targets = append(targets, sess)
		}
	}
	return targets
}

// resetDailyQuests ports World::ResetDailyQuests (World.cpp:3239-3261):
// the character_queststatus_daily table is emptied, online sessions
// clear their in-memory daily state, and the next reset time is stored
// as a world state after the daily quest pools are redrawn.
// ResetDailyQuestStatus (Player.cpp:23504-23514) also clears the
// dungeon-finder daily set.
func (s *Server) resetDailyQuests(ctx context.Context, now time.Time) time.Time {
	if s != nil && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_queststatus_daily")
	}
	for _, sess := range s.resetQuestSessions() {
		sess.player.DailyQuests = [playerDailyQuestsCount]uint32{}
		sess.player.DungeonFinderQuests = make(map[uint32]struct{})
		sess.player.LastDailyQuestTime = 0
	}
	s.changeQuestPools(ctx, questPoolDaily)
	next := nextDailyQuestResetTime(now, s.questResetTimeHour())
	if s != nil {
		s.setWorldState(ctx, worldStateDailyQuestResetTime, uint64(next.Unix()))
	}
	return next
}

// resetWeeklyQuests ports World::ResetWeeklyQuests (World.cpp:3275-3297):
// the character_queststatus_weekly table is emptied, online sessions
// clear their in-memory weekly set, and the next reset time is stored
// as a world state after the weekly quest pools are redrawn.
func (s *Server) resetWeeklyQuests(ctx context.Context, now time.Time) time.Time {
	if s != nil && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_queststatus_weekly")
	}
	for _, sess := range s.resetQuestSessions() {
		sess.player.WeeklyQuests = make(map[uint32]struct{})
	}
	s.changeQuestPools(ctx, questPoolWeekly)
	next := nextWeeklyQuestResetTime(now, s.questResetTimeHour(), int(s.Config.WeeklyQuestResetWDay))
	if s != nil {
		s.setWorldState(ctx, worldStateWeeklyQuestResetTime, uint64(next.Unix()))
	}
	return next
}

// resetMonthlyQuests ports World::ResetMonthlyQuests (World.cpp:3311-3333):
// the character_queststatus_monthly table is emptied, online sessions
// clear their in-memory monthly set, and the next reset time is stored
// as a world state after the monthly quest pools are redrawn.
func (s *Server) resetMonthlyQuests(ctx context.Context, now time.Time) time.Time {
	if s != nil && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_queststatus_monthly")
	}
	for _, sess := range s.resetQuestSessions() {
		sess.player.MonthlyQuests = make(map[uint32]struct{})
	}
	s.changeQuestPools(ctx, questPoolMonthly)
	next := nextMonthlyQuestResetTime(now, s.questResetTimeHour())
	if s != nil {
		s.setWorldState(ctx, worldStateMonthlyQuestResetTime, uint64(next.Unix()))
	}
	return next
}

// resetEventSeasonalQuests ports World::ResetEventSeasonalQuests
// (World.cpp:3419-3431): the event's seasonal rows are deleted and
// online sessions drop the event's in-memory set
// (Player::ResetSeasonalQuestStatus, Player.cpp:23526-23534).
func (s *Server) resetEventSeasonalQuests(ctx context.Context, eventID uint32) {
	if s != nil && s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_queststatus_seasonal WHERE event = ?", eventID)
	}
	for _, sess := range s.resetQuestSessions() {
		delete(sess.player.SeasonalQuests, eventID)
	}
}
