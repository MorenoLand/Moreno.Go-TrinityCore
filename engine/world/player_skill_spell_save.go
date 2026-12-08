package world

import (
	"context"
	"database/sql"
)

// savePlayerGlyphs mirrors Player::_SaveGlyphs (Player.cpp:26171-26193):
// DELETE all glyph rows, then one INSERT per spec 0..TalentGroupsCount-1
// with all 6 slots (zeros included). Go writes glyphs through immediately
// at socket/remove time, so this is the save-time full sync in the
// savePlayerSpells style; it also heals in-memory-only clears from
// loadGlyphAuras (player_auras.go), which zero invalid glyphs without a
// DB write, and rewrites non-active-spec rows no socket/remove path touches.
func (s *session) savePlayerGlyphs(ctx context.Context, tx *sql.Tx, state *playerState) error {
	if s == nil || tx == nil || state == nil || s.server == nil || s.server.CharactersStore == nil {
		return nil
	}
	if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_DEL_CHAR_GLYPHS", state.GUID); err != nil {
		return err
	}
	specs := int(state.TalentGroupsCount)
	if specs > len(state.Glyphs) {
		specs = len(state.Glyphs)
	}
	for spec := 0; spec < specs; spec++ {
		glyphs := make([]any, 0, 8)
		glyphs = append(glyphs, state.GUID, uint8(spec))
		for i := 0; i < len(state.Glyphs[spec]); i++ {
			glyphs = append(glyphs, state.Glyphs[spec][i])
		}
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_CHAR_GLYPHS", glyphs...); err != nil {
			return err
		}
	}
	return nil
}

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
