package world

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type learnedSpell struct {
	ID        uint32
	Active    bool
	Disabled  bool
	Dependent bool
	// Temporary mirrors PLAYERSPELL_TEMPORARY (Player.cpp:3609-3628):
	// form preset spells granted by AddTemporarySpell live only in
	// memory while the form is active and are never written to
	// character_spell.
	Temporary bool
}

func boolToInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}

type spellCooldown struct {
	Spell    uint32
	Item     uint32
	Category uint32
	// End/CategoryEnd are Unix milliseconds (SpellHistory.h:52-55:
	// CooldownEnd/CategoryEnd are Clock::time_points; WritePacket
	// serializes them as millisecond durations, SpellHistory.cpp:243).
	// The DB stays second-granular (to_time_t on save, from_time_t
	// on load), so loadSpellCooldowns multiplies by 1000 and both
	// save paths divide by 1000.
	End         int64
	CategoryEnd int64
	// OnHold mirrors SpellHistory::CooldownEntry::OnHold
	// (SpellHistory.h:56): an infinity (+1 month) cooldown parked by
	// StartCooldown(..., onHold=true) for cooldown-started-on-event
	// spells while their aura/minion/gameobject is active. It blocks
	// recast like any entry but is excluded from the DB save
	// (SpellHistory.cpp:130) and is released by SendCooldownEvent when
	// the aura/minion/object goes away.
	OnHold bool
}

func (s *session) loadPlayerPacketsState(ctx context.Context, state *playerState) error {
	spells, err := s.loadLearnedSpells(ctx, state.GUID, state.Race, state.Class, state.Level)
	if err != nil {
		return err
	}
	actions, err := s.loadActionButtons(ctx, state.GUID, spells, state.ActiveTalentGroup)
	if err != nil {
		return err
	}
	cooldowns, err := s.loadSpellCooldowns(ctx, state.GUID)
	if err != nil {
		return err
	}
	state.Spells, state.Actions, state.Cooldowns = spells, actions, cooldowns
	return nil
}

func (s *session) resetSpellsAtLogin(ctx context.Context) error {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	previous := append([]learnedSpell(nil), s.player.Spells...)
	cdb := s.server.CharactersStore.DB
	if _, err := cdb.ExecContext(ctx, "DELETE FROM character_spell WHERE guid = ?", s.playerGUID); err != nil && !missingTable(err) {
		return err
	}
	for _, spell := range previous {
		if spell.ID == 0 {
			continue
		}
		packet := protocol.NewBuffer(4)
		packet.WriteU32(spell.ID)
		if err := s.write(uint16(protocol.OpcodeSMSG_REMOVED_SPELL), packet.Bytes(), true); err != nil {
			return err
		}
		// Player::RemoveSpell (Player.cpp:3742-3750) removes the owned
		// auras and pet auras of each removed spell.
		s.removeAura(spell.ID)
		s.removeOwnerPetAurasForSpell(ctx, spell.ID)
	}
	spells, err := s.loadLearnedSpells(ctx, s.playerGUID, s.player.Race, s.player.Class, s.player.Level)
	if err != nil {
		return err
	}
	// Player::ResetSpells (Player.cpp:23157-23213): after re-learning defaults
	// it re-learns quest-rewarded spells via LearnQuestRewardedSpells(). The
	// -1 arm fires here (the player is online, auras are live) while login
	// restore skips it.
	// Talent spells are NOT re-granted: C++ RemoveSpell (Player.cpp:3752-3757)
	// refunds the talent points of every removed talent spell (giveTalentPoints
	// is true for non-disabled spells) while leaving the m_talents rows in place
	// (the removal code at Player.cpp:26368-26371 is commented out), so the
	// spells are gone and the points come back. Go derives free talent points
	// from the Talents map, which is loaded from character_talent, so the
	// refund is the delete-rows + clear-map port: the rows go (both specs —
	// ResetSpells removes both specs' talent spells from m_spells), the
	// in-memory map is cleared, and the override is dropped so the derived
	// level total reads back, mirroring resetTalents. The C++ ghost frame
	// (HasTalent reads the surviving m_talents rows, Player.cpp:4171-4175)
	// is a TC quirk, not ported: keeping the rows would re-spend the points
	// at the next login and block re-learning the same talents.
	if _, err := cdb.ExecContext(ctx, "DELETE FROM character_talent WHERE guid = ?", s.playerGUID); err == nil {
		s.player.Talents = make(map[uint32]uint8)
		s.player.FreeTalentPointsOverrideSet = false
		s.fireTalentPointsChanged(ctx)
	}
	// Player::ResetSpells (Player.cpp:23208) re-learns default skills;
	// RemoveSpell can zero spell-tied skills (Player.cpp:3770-3780) and
	// the re-grant restores any default skill the player is missing.
	s.relearnDefaultSkills(ctx)
	if rows, qerr := cdb.QueryContext(ctx, "SELECT quest FROM character_queststatus_rewarded WHERE guid = ? AND active = 1", s.playerGUID); qerr == nil {
		var questIDs []uint32
		for rows.Next() {
			var questID uint32
			if rows.Scan(&questID) == nil && questID != 0 {
				questIDs = append(questIDs, questID)
			}
		}
		_ = rows.Close()
		for _, questID := range questIDs {
			// Player::LearnQuestRewardedSpells() (Player.cpp:23352-23366)
			// iterates m_RewardedQuests only — quests whose counters can
			// increase (QuestDef.cpp:369-373). Daily / dungeon-finder /
			// plain-repeatable rows are dropped at load, so their taught
			// spells stay lost after a reset instead of being re-taught.
			if state, serr := s.loadQuestRewardPersistenceState(ctx, questID); serr != nil || !state.Rewarded {
				continue
			}
			teach, removeAuraOf := s.learnQuestRewardedSpellSpells(ctx, questID, spells)
			if removeAuraOf != 0 {
				s.removeAura(removeAuraOf)
			}
			for _, spellID := range teach {
				if hasLearnedSpell(spells, spellID) {
					continue
				}
				spells = append(spells, learnedSpell{ID: spellID, Active: true})
				_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, 1, 0)", s.playerGUID, spellID)
			}
		}
	}
	s.player.Spells = spells
	for _, spell := range spells {
		if !spell.Active || spell.Disabled {
			continue
		}
		packet := protocol.NewBuffer(6)
		packet.WriteU32(spell.ID)
		packet.WriteU16(0)
		if err := s.write(uint16(protocol.OpcodeSMSG_LEARNED_SPELL), packet.Bytes(), true); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) loadLearnedSpells(ctx context.Context, guid uint64, race, class, level uint8) ([]learnedSpell, error) {
	defaults := defaultRacialSpells(race)
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return defaults, nil
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT spell, active, disabled FROM character_spell WHERE guid = ? ORDER BY spell", guid)
	if err != nil {
		return defaults, nil
	}
	result := make([]learnedSpell, 0)
	var unknown []uint32
	for rows.Next() {
		var spell, active, disabled int64
		if err := rows.Scan(&spell, &active, &disabled); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if spell <= 0 || spell > int64(^uint32(0)) {
			continue
		}
		spellID := uint32(spell)
		if s.server.Data != nil {
			if _, found, spellErr := s.server.Data.Spell(spellID); spellErr != nil || !found {
				// Player::AddSpell (Player.cpp:3266-3272) deletes a spell
				// that does not exist from every character's spell and
				// talent rows at load; the Go load drops only this
				// character's rows, and only on a definitive miss (a
				// store error skips without deleting).
				s.debug("unknown persisted spell skipped", "guid", guid, "spell", spellID)
				if spellErr == nil {
					unknown = append(unknown, spellID)
				}
				continue
			}
		}
		result = append(result, learnedSpell{ID: spellID, Active: active != 0, Disabled: disabled != 0})
	}
	_ = rows.Close()
	for _, spellID := range unknown {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_spell WHERE guid = ? AND spell = ?", guid, spellID)
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_talent WHERE guid = ? AND spell = ?", guid, spellID)
	}

	for _, def := range defaults {
		found := false
		for _, sp := range result {
			if sp.ID == def.ID {
				found = true
				break
			}
		}
		if !found {
			result = append(result, def)
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, 1, 0)", guid, def.ID)
		}
	}
	// If player has few spells, ensure custom starter spells from playercreateinfo_spell_custom are also learned (if PlayerStart.AllSpells enabled)
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && s.server.Config.PlayerStartAllSpells {
		raceMask, classMask := playerCreateMask(race), playerCreateMask(class)
		crows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT Spell FROM playercreateinfo_spell_custom WHERE (racemask = 0 OR (racemask & ?) <> 0) AND (classmask = 0 OR (classmask & ?) <> 0)", raceMask, classMask)
		if err == nil {
			defer crows.Close()
			for crows.Next() {
				var customSpell int64
				if err := crows.Scan(&customSpell); err == nil && customSpell > 0 {
					id := uint32(customSpell)
					if s.server.Data != nil {
						if _, found, spellErr := s.server.Data.Spell(id); spellErr != nil || !found {
							continue
						}
					}
					found := false
					for i := range result {
						if result[i].ID == id {
							// Player::LearnCustomSpells (Player.cpp:23213-23231)
							// learns custom spells with dependent=true, and
							// _SaveSpells (Player.cpp:20421-20422) never
							// persists dependent spells: they are re-granted
							// fresh each login. Mark rows persisted by the
							// old non-dependent grant dependent too, so the
							// next save drops them.
							result[i].Dependent = true
							found = true
							break
						}
					}
					if !found {
						result = append(result, learnedSpell{ID: id, Active: true, Dependent: true})
					}
				}
			}
		}
	}
	if s.server != nil && s.server.Data != nil {
		for index := 0; index < len(result); index++ {
			spell := result[index]
			if _, _, talent := s.server.Data.TalentBySpell(spell.ID); talent {
				continue
			}
			previous := s.server.getPrevSpellInChain(spell.ID)
			for previous != 0 {
				if _, found, spellErr := s.server.Data.Spell(previous); spellErr != nil || !found {
					break
				}
				foundIndex := -1
				for existing := range result {
					if result[existing].ID == previous {
						foundIndex = existing
						break
					}
				}
				if foundIndex < 0 {
					result = append(result, learnedSpell{ID: previous, Active: spell.Active, Disabled: spell.Disabled, Dependent: true})
					_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, ?, ?)", guid, previous, boolToInt(spell.Active), boolToInt(spell.Disabled))
				} else {
					result[foundIndex].Active, result[foundIndex].Disabled, result[foundIndex].Dependent = spell.Active, spell.Disabled, true
					_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_spell SET active = ?, disabled = ? WHERE guid = ? AND spell = ?", boolToInt(spell.Active), boolToInt(spell.Disabled), guid, previous)
				}
				if _, _, talent := s.server.Data.TalentBySpell(previous); talent {
					break
				}
				previous = s.server.getPrevSpellInChain(previous)
			}
		}
	}
	if s.server != nil && s.server.Data != nil {
		selectedTalentSpell := make(map[uint32]uint32)
		selectedTalentRank := make(map[uint32]uint8)
		for _, spell := range result {
			if talentID, rank, found := s.server.Data.TalentBySpell(spell.ID); found && (selectedTalentSpell[talentID] == 0 || rank > selectedTalentRank[talentID]) {
				selectedTalentSpell[talentID], selectedTalentRank[talentID] = spell.ID, rank
			}
		}
		filtered := make([]learnedSpell, 0, len(result))
		for _, spell := range result {
			if talentID, _, found := s.server.Data.TalentBySpell(spell.ID); found && selectedTalentSpell[talentID] != spell.ID {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_spell WHERE guid = ? AND spell = ?", guid, spell.ID)
				continue
			}
			filtered = append(filtered, spell)
		}
		result = filtered
		for index := range result {
			if !result[index].Active || result[index].Disabled {
				continue
			}
			stackable, found, err := s.server.Data.SpellStackableWithRanks(result[index].ID)
			if err != nil {
				return nil, err
			}
			if !found || stackable {
				continue
			}
			seenRanks := map[uint32]struct{}{result[index].ID: {}}
			for previous := s.server.getPrevSpellInChain(result[index].ID); previous != 0; previous = s.server.getPrevSpellInChain(previous) {
				if _, seen := seenRanks[previous]; seen {
					break
				}
				seenRanks[previous] = struct{}{}
				for previousIndex := range result {
					if result[previousIndex].ID == previous && result[previousIndex].Active && !result[previousIndex].Disabled {
						result[previousIndex].Active = false
						_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_spell SET active = 0 WHERE guid = ? AND spell = ?", guid, previous)
						break
					}
				}
			}
		}
	}
	return result, nil
}

func (s *session) loadFirstLoginCastSpellIDs(ctx context.Context, race, class uint8) []uint32 {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil
	}
	raceMask, classMask := playerCreateMask(race), playerCreateMask(class)
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT spell FROM playercreateinfo_cast_spell WHERE (raceMask = 0 OR (raceMask & ?) <> 0) AND (classMask = 0 OR (classMask & ?) <> 0) ORDER BY spell", raceMask, classMask)
	if err != nil {
		return nil
	}
	defer rows.Close()
	result := make([]uint32, 0)
	for rows.Next() {
		var spellID int64
		if err := rows.Scan(&spellID); err == nil && spellID > 0 && spellID <= int64(^uint32(0)) {
			result = append(result, uint32(spellID))
		}
	}
	return result
}

func playerCreateMask(id uint8) uint32 {
	if id == 0 || id > 32 {
		return 0
	}
	return uint32(1) << (id - 1)
}

func defaultRacialSpells(race uint8) []learnedSpell {
	spells := make([]learnedSpell, 0, 4)
	spells = append(spells, learnedSpell{ID: 6603, Active: true})
	switch race {
	case 1:
		spells = append(spells, learnedSpell{ID: 668, Active: true})
	case 2:
		spells = append(spells, learnedSpell{ID: 669, Active: true})
	case 3:
		spells = append(spells, learnedSpell{ID: 668, Active: true}, learnedSpell{ID: 672, Active: true})
	case 4:
		spells = append(spells, learnedSpell{ID: 668, Active: true}, learnedSpell{ID: 671, Active: true})
	case 5:
		spells = append(spells, learnedSpell{ID: 669, Active: true}, learnedSpell{ID: 17737, Active: true})
	case 6:
		spells = append(spells, learnedSpell{ID: 669, Active: true}, learnedSpell{ID: 670, Active: true})
	case 7:
		spells = append(spells, learnedSpell{ID: 668, Active: true}, learnedSpell{ID: 7340, Active: true})
	case 8:
		spells = append(spells, learnedSpell{ID: 669, Active: true}, learnedSpell{ID: 7341, Active: true})
	case 10:
		spells = append(spells, learnedSpell{ID: 669, Active: true}, learnedSpell{ID: 813, Active: true})
	case 11:
		spells = append(spells, learnedSpell{ID: 668, Active: true}, learnedSpell{ID: 29932, Active: true})
	default:
		spells = append(spells, learnedSpell{ID: 668, Active: true})
	}
	return spells
}

func isLanguageSpell(spellID uint32) bool {
	switch spellID {
	case 668, 669, 670, 671, 672, 813, 7340, 7341, 17737, 29932:
		return true
	}
	return false
}

func (s *session) loadActionButtons(ctx context.Context, guid uint64, spells []learnedSpell, spec uint8) ([144]uint32, error) {
	var result [144]uint32
	knownSpells := make(map[uint32]struct{}, len(spells))
	for _, spell := range spells {
		if !spell.Disabled {
			knownSpells[spell.ID] = struct{}{}
		}
	}
	validAction := func(action, kind int64) bool {
		if action < 0 || action >= 0x01000000 || kind < 0 || kind > 255 {
			return false
		}
		switch uint8(kind) {
		case 0:
			if _, ok := knownSpells[uint32(action)]; !ok {
				return false
			}
			if s.server.Data == nil {
				return true
			}
			_, found, err := s.server.Data.Spell(uint32(action))
			return err == nil && found
		case 1, 0x20, 0x40, 0x41:
			return true
		case 0x80:
			if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
				return true
			}
			var found int64
			err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM item_template WHERE entry = ? LIMIT 1", action).Scan(&found)
			return err == nil && found != 0
		default:
			return false
		}
	}
	// Player::LoadActions (Player.cpp:26422-26438) binds m_activeSpec, the
	// in-memory spec already switched; the spec is a parameter, not a
	// subquery on characters.activeTalentGroup, so a failed UPDATE in
	// activateSpec cannot load the old spec's buttons.
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT button, action, type FROM character_action WHERE guid = ? AND spec = ? ORDER BY button", guid, spec)
	if err != nil {
		if missingTable(err) || isMissingColumn(err) {
			return result, nil
		}
		return result, err
	}
	var invalid []int64
	for rows.Next() {
		var button, action, kind int64
		if err := rows.Scan(&button, &action, &kind); err != nil {
			return result, err
		}
		if button >= 0 && button < int64(len(result)) && validAction(action, kind) {
			result[button] = uint32(action) | uint32(kind)<<24
			continue
		}
		invalid = append(invalid, button)
		s.debug("invalid action button skipped", "guid", guid, "button", button, "action", action, "type", kind)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return result, err
	}
	rows.Close()
	// Player::_LoadActions (Player.cpp:18156-18183) marks an invalid button
	// ACTIONBUTTON_DELETED and _SaveActions deletes the row at the next
	// save; Go persists eagerly, so the stale row is deleted here.
	for _, button := range invalid {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_action WHERE guid = ? AND button = ? AND spec = ?", guid, button, spec)
	}
	return result, nil
}

func (s *session) loadSpellCooldowns(ctx context.Context, guid uint64) ([]spellCooldown, error) {
	now := time.Now().Unix()
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT spell, item, categoryId, time, categoryEnd FROM character_spell_cooldown WHERE guid = ? AND time > ? ORDER BY spell", guid, now)
	if err != nil {
		if missingTable(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	result := make([]spellCooldown, 0)
	for rows.Next() {
		var spell, item, category, end, categoryEnd int64
		if err := rows.Scan(&spell, &item, &category, &end, &categoryEnd); err != nil {
			return nil, err
		}
		// SpellHistory::PersistenceHelper<Player>::ReadCooldown (SpellHistory.cpp:44):
		// rows for spell IDs with no SpellInfo are dropped, never restored.
		if s.server != nil && s.server.Data != nil {
			if _, found, spellErr := s.server.Data.Spell(uint32(spell)); spellErr != nil || !found {
				continue
			}
		}
		result = append(result, spellCooldown{Spell: uint32(spell), Item: uint32(item), Category: uint32(category), End: end * 1000, CategoryEnd: categoryEnd * 1000})
	}
	return result, rows.Err()
}

func buildInitialSpells(state playerState) []byte {
	spells := append([]learnedSpell(nil), state.Spells...)
	sort.Slice(spells, func(i, j int) bool { return spells[i].ID < spells[j].ID })
	packet := protocol.NewBuffer(8 + len(spells)*6 + len(state.Cooldowns)*16)
	packet.WriteU8(0)
	count := 0
	for _, spell := range spells {
		if spell.Active && !spell.Disabled {
			count++
		}
	}
	packet.WriteU16(uint16(count))
	for _, spell := range spells {
		if spell.Active && !spell.Disabled {
			packet.WriteU32(spell.ID)
			packet.WriteU16(0)
		}
	}
	now := time.Now().UnixMilli()
	cooldowns := append([]spellCooldown(nil), state.Cooldowns...)
	sort.Slice(cooldowns, func(i, j int) bool { return cooldowns[i].Spell < cooldowns[j].Spell })
	packet.WriteU16(uint16(len(cooldowns)))
	for _, cooldown := range cooldowns {
		packet.WriteU32(cooldown.Spell)
		packet.WriteU16(uint16(cooldown.Item))
		packet.WriteU16(uint16(cooldown.Category))
		if cooldown.End >= now+15*24*60*60*1000 {
			packet.WriteU32(1)
			packet.WriteU32(0x80000000)
			continue
		}
		cooldownTime := remainingMilliseconds(cooldown.End, now)
		categoryTime := remainingMilliseconds(cooldown.CategoryEnd, now)
		if cooldownTime == 0 {
			packet.WriteU32(0)
			packet.WriteU32(0)
		} else if cooldown.CategoryEnd >= now {
			packet.WriteU32(0)
			packet.WriteU32(categoryTime)
		} else {
			packet.WriteU32(cooldownTime)
			packet.WriteU32(0)
		}
	}
	return packet.Bytes()
}

func (s *session) buildUnlearnSpells(ctx context.Context, state playerState) []byte {
	// Player::HasSpell (Player.cpp:4164-4169): present, not removed, not
	// disabled — active is NOT required, so a learned-but-inactive next
	// rank (superseded by a still-higher rank) still counts.
	known := make(map[uint32]struct{}, len(state.Spells))
	inactive := make([]uint32, 0)
	for _, spell := range state.Spells {
		if spell.Disabled {
			continue
		}
		known[spell.ID] = struct{}{}
		if !spell.Active {
			inactive = append(inactive, spell.ID)
		}
	}
	nextRanks := make(map[uint32]uint32)
	if s != nil && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		if rows, err := s.server.WorldStore.DB.QueryContext(ctx, `SELECT r1.spell_id, r2.spell_id
			FROM spell_ranks AS r1 JOIN spell_ranks AS r2
			ON r1.first_spell_id = r2.first_spell_id AND r2.rank = r1.rank + 1`); err == nil {
			for rows.Next() {
				var current, next uint32
				if rows.Scan(&current, &next) == nil {
					nextRanks[current] = next
				}
			}
			rows.Close()
		}
	}
	result := make([]uint32, 0, len(inactive))
	for _, spellID := range inactive {
		if s != nil && s.server != nil && s.server.Data != nil {
			abilities, found, err := s.server.Data.SkillLineAbilities(spellID)
			if err != nil || !found || len(abilities) == 0 {
				continue
			}
			superseded := false
			for _, ability := range abilities {
				if ability.SupercededBySpell != 0 {
					superseded = true
					break
				}
			}
			if superseded {
				continue
			}
		}
		next, ok := nextRanks[spellID]
		if !ok {
			next = s.nextTalentRankSpell(spellID)
			if next == 0 {
				continue
			}
		}
		if _, ok := known[next]; !ok {
			continue
		}
		result = append(result, spellID)
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	packet := protocol.NewBuffer(4 + len(result)*4)
	packet.WriteU32(uint32(len(result)))
	for _, spellID := range result {
		packet.WriteU32(spellID)
	}
	return packet.Bytes()
}

// nextTalentRankSpell is the DBC half of SpellMgr::GetNextSpellInChain
// (SpellMgr.cpp:260-267): LoadSpellTalentRanks (SpellMgr.cpp:800-856)
// chains talent ranks through Talent.dbc SpellRank columns, and
// LoadSpellRanks overwrites those entries, so the talent chain only
// answers when the spell_ranks lookup misses.
func (s *session) nextTalentRankSpell(spellID uint32) uint32 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	talentID, rank, found := s.server.Data.TalentBySpell(spellID)
	if !found || rank >= 4 {
		return 0
	}
	entry, ok, err := s.server.Data.Talent(talentID)
	if err != nil || !ok {
		return 0
	}
	return entry.SpellRank[rank+1]
}

func buildActionButtons(actions [144]uint32) []byte {
	packet := protocol.NewBuffer(1 + len(actions)*4)
	packet.WriteU8(1)
	for _, action := range actions {
		packet.WriteU32(action)
	}
	return packet.Bytes()
}

func remainingMilliseconds(end, now int64) uint32 {
	if end <= now {
		return 0
	}
	remaining := end - now
	if remaining > int64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(remaining)
}

func missingTable(err error) bool {
	return errors.Is(err, sql.ErrNoRows) || strings.Contains(strings.ToLower(err.Error()), "no such table")
}
