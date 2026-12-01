package world

import (
	"context"
	"database/sql"
)

// savePlayerSpells mirrors Player::_SaveSpells (Player.cpp:20407-20444). Go
// writes spell learns through immediately at the mutation sites, so there is
// no dirty-state machine to flush; this is the save-time full sync in the
// savePlayerSpellCooldowns style (DELETE all + re-INSERT the live rows),
// which also heals any in-memory-only drift. The C++ arms are preserved:
// dependent spells are never inserted (Player.cpp:20421) and temporary
// (form preset) spells are never persisted.
func (s *session) savePlayerSpells(ctx context.Context, tx *sql.Tx, state *playerState) error {
	if s == nil || tx == nil || state == nil || s.server == nil || s.server.CharactersStore == nil {
		return nil
	}
	if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_DEL_CHAR_SPELL", state.GUID); err != nil {
		return err
	}
	for _, spell := range state.Spells {
		if spell.ID == 0 || spell.Dependent || spell.Temporary {
			continue
		}
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_CHAR_SPELL", state.GUID, spell.ID, boolToInt(spell.Active), boolToInt(spell.Disabled)); err != nil {
			return err
		}
	}
	return nil
}

// savePlayerSkills mirrors Player::_SaveSkills (Player.cpp:20351-20404). As
// with spells, Go writes skill mutations through immediately and carries no
// SKILL_NEW/CHANGED/DELETED state, so the save is a full sync (DELETE all +
// re-INSERT the live rows). This also persists the Lua SetLevel max-skill
// bump (lua_player.go), which previously lived in memory only until some
// other skill write landed.
func (s *session) savePlayerSkills(ctx context.Context, tx *sql.Tx, state *playerState) error {
	if s == nil || tx == nil || state == nil || s.server == nil || s.server.CharactersStore == nil {
		return nil
	}
	if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_DEL_CHAR_SKILLS", state.GUID); err != nil {
		return err
	}
	for _, skill := range state.Skills {
		if skill.Skill == 0 {
			continue
		}
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_CHAR_SKILLS", state.GUID, skill.Skill, skill.Value, skill.Max); err != nil {
			return err
		}
	}
	return nil
}
