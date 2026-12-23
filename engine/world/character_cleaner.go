package world

import (
	"context"
	"strconv"
	"strings"
)

const (
	worldStateCleaningFlags = 20004
	cleanAchievements       = 0x1
	cleanSkills             = 0x2
	cleanSpells             = 0x4
	cleanTalents            = 0x8
	cleanQuestStatus        = 0x10
)

// cleanCharacterDatabase is CharacterDatabaseCleaner::CleanDatabase (CharacterDatabaseCleaner.cpp:28-70).
func (s *Server) cleanCharacterDatabase(ctx context.Context) {
	if !s.Config.CleanCharacterDB || s.Data == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	// The checks trust the client data, so a missing or empty table must never read as "every id is unknown".
	for _, table := range []string{"Achievement_Criteria", "SkillLine", "Spell", "Talent"} {
		if file, err := s.Data.File(table); err != nil || file.Records() == 0 {
			if s.Logger != nil {
				s.Logger.Error("character database cleaning skipped: client data missing", "table", table)
			}
			return
		}
	}
	db := s.CharactersStore.DB
	var flags uint32
	if err := db.QueryRowContext(ctx, "SELECT value FROM worldstates WHERE entry = ?", worldStateCleaningFlags).Scan(&flags); err != nil {
		return
	}
	if flags&cleanAchievements != 0 {
		s.deleteUnknownRows(ctx, "criteria", "character_achievement_progress", s.Data.AchievementCriteriaExists)
	}
	if flags&cleanSkills != 0 {
		s.deleteUnknownRows(ctx, "skill", "character_skills", s.Data.SkillLineExists)
	}
	if flags&cleanSpells != 0 {
		s.deleteUnknownRows(ctx, "spell", "character_spell", func(id uint32) bool {
			_, found, err := s.Data.Spell(id)
			_, _, talent := s.Data.TalentBySpell(id)
			return err != nil || found && !talent
		})
	}
	if flags&cleanTalents != 0 {
		_, _ = db.ExecContext(ctx, "DELETE FROM character_talent WHERE talentGroup > ?", maxTalentSpecs)
		s.deleteUnknownRows(ctx, "spell", "character_talent", func(id uint32) bool { _, _, talent := s.Data.TalentBySpell(id); return talent })
	}
	if flags&cleanQuestStatus != 0 {
		_, _ = db.ExecContext(ctx, "DELETE FROM character_queststatus WHERE status = 0")
	}
	_, _ = db.ExecContext(ctx, "UPDATE worldstates SET value = ? WHERE entry = ?", flags&s.Config.PersistentCharacterCleanFlags, worldStateCleaningFlags)
}

// deleteUnknownRows is CharacterDatabaseCleaner::CheckUnique: rows whose id the client data no longer has are dropped.
func (s *Server) deleteUnknownRows(ctx context.Context, column, table string, known func(uint32) bool) {
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT DISTINCT "+column+" FROM "+table)
	if err != nil {
		return
	}
	var unknown []string
	for rows.Next() {
		var id uint32
		if rows.Scan(&id) == nil && !known(id) {
			unknown = append(unknown, strconv.FormatUint(uint64(id), 10))
		}
	}
	rows.Close()
	if len(unknown) != 0 {
		_, _ = s.CharactersStore.DB.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+column+" IN ("+strings.Join(unknown, ",")+")")
	}
}
