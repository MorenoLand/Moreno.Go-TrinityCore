package world

import (
	"context"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	maxTalentsCount   uint32 = 150
	maxTalentRank     uint32 = 5
	maxTalentSpecs    uint8  = 2
	maxGlyphSlotIndex uint8  = 6
)

// freeTalentPoints mirrors Player::GetFreeTalentPoints (Player.cpp:25462),
// which reads PLAYER_CHARACTER_POINTS1 as written by SetFreeTalentPoints
// from CalculateTalentsPoints (Player.cpp:25147) minus spent ranks —
// including the death-knight Ebon-Hold arm (map 609, any level:
// level-55 + quest bonus above 55, quest bonus only below, capped at
// level-9) and the Rate.Talent multiplier. It delegates to the
// package-level function so the session value, the update mask, and the
// Eluna GetFreeTalentPoints bridge all read the identical total.
func (s *session) freeTalentPoints() uint32 {
	return freeTalentPoints(s.player, s.talentRate())
}

// talentRate mirrors the Rate.Talent read behind
// Player::CalculateTalentsPoints (World.cpp:591-595, default 1.0, negative
// clamped to 1.0); a zero value — an unconfigured Config — also reads as
// 1.0, matching the creature-rate helpers' <= 0 guard (combat.go).
func (s *session) talentRate() float64 {
	if s == nil || s.server == nil {
		return 1
	}
	if rate := s.server.Config.RateTalent; rate > 0 {
		return rate
	}
	return 1
}

// setFreeTalentPointsOverride mirrors Player::SetFreeTalentPoints
// (Player.cpp:4087-4090): the points write plus the
// OnFreeTalentPointsChanged hook (event 16), fired from the set itself —
// so every SetFreeTalentPoints-equivalent write fires, not just the Lua
// binding. Callers: the Lua SetFreeTalentPoints binding, .learn all
// talents (cs_learn.cpp:225) and .modify talentpoints (cs_modify.cpp:356).
func (s *session) setFreeTalentPointsOverride(ctx context.Context, points uint32) {
	if s.player == nil {
		return
	}
	s.player.FreeTalentPointsOverride = points
	s.player.FreeTalentPointsOverrideSet = true
	s.triggerPlayerEvent(ctx, scripting.PlayerEventTalentChange, s.luaPlayer(), points)
}

// fireTalentPointsChanged fires PLAYER_EVENT_ON_TALENT_CHANGE (16) with
// the current free-talent total, mirroring the Player::SetFreeTalentPoints
// call C++ makes at the end of LearnTalent (:25557), ResetTalents
// (:4002/:4064) and InitTalentForLevel (GiveLevel, :2833; LoadFromDB,
// :17979). The value is read through freeTalentPoints so override and
// derived paths agree.
func (s *session) fireTalentPointsChanged(ctx context.Context) {
	if s.player == nil {
		return
	}
	s.triggerPlayerEvent(ctx, scripting.PlayerEventTalentChange, s.luaPlayer(), s.freeTalentPoints())
}

// learnTalent mirrors Player::LearnTalent (Player.cpp:25460), in C++ check
// order: talent row, tab row, class-mask anti-cheat, known-rank, free points,
// prerequisite talent, tier points, spell row, already-known.
func (s *session) learnTalent(ctx context.Context, talentID, requestedRank uint32) bool {
	if s.player == nil || requestedRank >= maxTalentRank {
		return false
	}
	if s.server == nil || s.server.Data == nil {
		return false
	}
	tEntry, ok, err := s.server.Data.Talent(talentID)
	if err != nil || !ok {
		return false
	}
	tabEntry, ok, err := s.server.Data.TalentTab(tEntry.TabID)
	if err != nil || !ok {
		return false
	}
	// C++: "prevent learn talent for different class (cheating)"
	if playerCreateMask(s.player.Class)&tabEntry.ClassMask == 0 {
		return false
	}
	if s.player.Talents == nil {
		s.player.Talents = make(map[uint32]uint8)
	}
	// C++ derives the current rank from the live spell set, not the stored
	// Talents map (Player.cpp:25479-25487): scan SpellRank high to low for
	// a known rank spell. A rank spell learned or removed outside
	// learnTalent (e.g. .learn/.unlearn, a load inconsistency) must be
	// seen here, exactly as C++ HasSpell sees it.
	var curMaxRank uint32 // 1-based count of the highest known rank, 0 = none
	for rank := maxTalentRank; rank > 0; rank-- {
		if spell := tEntry.SpellRank[rank-1]; spell != 0 && playerHasSpell(s.player, spell) {
			curMaxRank = rank
			break
		}
	}
	if curMaxRank >= requestedRank+1 {
		return false
	}
	neededPoints := requestedRank + 1 - curMaxRank
	if s.freeTalentPoints() < neededPoints {
		return false
	}
	// PrereqTalent arm (Player.cpp:25497-25510): some rank at or above the
	// required rank of the prerequisite talent must be known.
	if tEntry.PrereqTalent > 0 {
		// Player.cpp:25499: the prereq is enforced only when the dependency
		// row exists; a missing row is ignored, not fatal.
		if depEntry, ok, depErr := s.server.Data.Talent(tEntry.PrereqTalent); depErr == nil && ok {
			hasEnoughRank := false
			for rank := tEntry.PrereqRank; rank < maxTalentRank; rank++ {
				if depEntry.SpellRank[rank] != 0 && playerHasSpell(s.player, depEntry.SpellRank[rank]) {
					hasEnoughRank = true
					break
				}
			}
			if !hasEnoughRank {
				return false
			}
		}
	}
	// Tier arm (Player.cpp:25512-25526): the tree must already hold
	// TierID*MAX_TALENT_RANK spent points (rank+1 per known rank spell).
	if tEntry.TierID > 0 {
		treeTalents, treeErr := s.server.Data.TalentsByTab(tEntry.TabID)
		if treeErr != nil {
			return false
		}
		var spentPoints uint32
		for _, treeTalent := range treeTalents {
			for rank := uint32(0); rank < maxTalentRank; rank++ {
				if spell := treeTalent.SpellRank[rank]; spell != 0 && playerHasSpell(s.player, spell) {
					spentPoints += rank + 1
				}
			}
		}
		if spentPoints < tEntry.TierID*maxTalentRank {
			return false
		}
	}

	var oldSpellID uint32
	if curMaxRank > 0 && curMaxRank-1 < uint32(len(tEntry.SpellRank)) {
		oldSpellID = tEntry.SpellRank[curMaxRank-1]
	}

	var spellID uint32
	if requestedRank < uint32(len(tEntry.SpellRank)) {
		spellID = tEntry.SpellRank[requestedRank]
	}
	if spellID == 0 {
		s.debug("learn talent failed: null spell id", "talent", talentID, "rank", requestedRank)
		return false
	}
	// Player::AddTalent (Player.cpp:3171-3199): a rank spell with no spell
	// row fails validation and is never learned.
	if _, sok, serr := s.server.Data.Spell(spellID); serr != nil || !sok {
		s.debug("learn talent failed: invalid spell", "spell", spellID)
		return false
	}
	// C++: "already known"
	if playerHasSpell(s.player, spellID) {
		return false
	}

	s.player.Talents[talentID] = uint8(requestedRank)
	// Player::LearnTalent (Player.cpp:25556) re-derives the free count
	// after the learn: a script-set override drops by the same
	// neededPoints the gate charged, saturating at zero.
	if s.player.FreeTalentPointsOverrideSet {
		if s.player.FreeTalentPointsOverride > neededPoints {
			s.player.FreeTalentPointsOverride -= neededPoints
		} else {
			s.player.FreeTalentPointsOverride = 0
		}
	}

	// Player::LearnTalent -> AddSpell (Player.cpp:3404-3418): every other
	// rank of the talent leaves the in-memory spell set with its auras and
	// owner-pet auras stripped, and the new rank's spell enters it. The
	// same-session prereq/tier arms read it via playerHasSpell.
	// RemoveSpell's early return (Player.cpp:3703) skips a disabled row
	// only when the disabled flag is set, so a rank learned with
	// disabled=false removes disabled old ranks too: gate on
	// hasLearnedSpell, not playerHasSpell.
	for _, rankSpell := range tEntry.SpellRank {
		if rankSpell == 0 || rankSpell == spellID || !s.hasLearnedSpell(rankSpell) {
			continue
		}
		if s.hasAura(rankSpell) {
			s.removeAura(rankSpell)
		}
		s.removeOwnerPetAurasForSpell(ctx, rankSpell)
		for i := range s.player.Spells {
			if s.player.Spells[i].ID == rankSpell {
				s.player.Spells = append(s.player.Spells[:i], s.player.Spells[i+1:]...)
				break
			}
		}
	}
	// AddSpell's disabled_case (Player.cpp:3382, 3405) re-enables a
	// disabled row in place instead of inserting a second row: drop any
	// existing entry for the new spell before appending the active one,
	// or a re-learned disabled talent spell would live twice in the set.
	for i := range s.player.Spells {
		if s.player.Spells[i].ID == spellID {
			s.player.Spells = append(s.player.Spells[:i], s.player.Spells[i+1:]...)
			break
		}
	}
	s.player.Spells = append(s.player.Spells, learnedSpell{ID: spellID, Active: true})

	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB
		if oldSpellID > 0 {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_talent WHERE guid = ? AND spell = ? AND talentGroup = ?", s.playerGUID, oldSpellID, s.player.ActiveTalentGroup)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_spell WHERE guid = ? AND spell = ?", s.playerGUID, oldSpellID)
		}
		_, _ = cdb.ExecContext(ctx, "INSERT INTO character_talent (guid, spell, talentGroup) VALUES (?, ?, ?)", s.playerGUID, spellID, s.player.ActiveTalentGroup)
		_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, 1, 0)", s.playerGUID, spellID)
		s.learnOwnerPetAuraSources(ctx, spellID)
		s.updateAchievementCriteria(criteriaTypeLearnSpell, spellID, 1)
	}
	// Player::LearnSpell (Player.cpp:3675-3680): SMSG_LEARNED_SPELL with the
	// spell id and a uint16 zero.
	learnedPkt := protocol.NewBuffer(6)
	learnedPkt.WriteU32(spellID)
	learnedPkt.WriteU16(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_LEARNED_SPELL), learnedPkt.Bytes(), true)
	// Player::LearnTalent calls SetFreeTalentPoints (Player.cpp:25557)
	// before firing OnLearnTalents (:25559) — the recompute fires event
	// 16 with the new total, ahead of the event-39 fire below.
	s.fireTalentPointsChanged(ctx)
	// Player::LearnTalent fires OnLearnTalents (Player.cpp:25559) at the
	// end of a successful learn — (event, player, talentId, talentRank,
	// spellid) per PlayerHooks.cpp:32. Firing here, inside the shared
	// learn, covers the Lua binding and both client opcode paths
	// (CMSG_LEARN_TALENT / CMSG_LEARN_PREVIEW_TALENTS), matching C++.
	s.triggerPlayerEvent(ctx, scripting.PlayerEventLearnTalents, s.luaPlayer(), talentID, requestedRank, spellID)
	s.debug("learned talent", "talent", talentID, "spell", spellID, "rank", requestedRank)
	return true
}

func (s *session) loadTalentsForGroup(group uint8) map[uint32]uint8 {
	talents := make(map[uint32]uint8)
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return talents
	}
	cdb := s.server.CharactersStore.DB
	rows, err := cdb.Query("SELECT spell FROM character_talent WHERE guid = ? AND talentGroup = ?", s.playerGUID, group)
	if err != nil {
		return talents
	}
	defer rows.Close()
	for rows.Next() {
		var spellID int64
		if err := rows.Scan(&spellID); err == nil && spellID > 0 {
			var tid uint32
			var r uint8
			var found bool
			if s.server.Data != nil {
				tid, r, found = s.server.Data.TalentBySpell(uint32(spellID))
			}
			if found && r > talents[tid] {
				// C++ scans SpellRank descending and keeps the max known
				// rank (Player.cpp:25805-25814); a stale second-rank row
				// must not downgrade the packet.
				talents[tid] = r
			}
		}
	}
	return talents
}

// petTalentTabID resolves the single talent tree a live pet's family may
// spend in: Player::BuildPetTalentsInfoData (Player.cpp:25859-25870,
// 25903-25905) takes the first TalentTab.dbc row (ascending ID) whose
// PetTalentMask carries the family's PetTalentType bit. It reports false
// when the template is missing or the family has no talent tree, in
// which case the packet carries count 0.
func (s *session) petTalentTabID(entry uint32) (uint32, bool) {
	if s == nil || s.server == nil || entry == 0 || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil {
		return 0, false
	}
	var family int64
	if err := s.server.WorldStore.DB.QueryRow("SELECT COALESCE(family, 0) FROM creature_template WHERE entry = ?", entry).Scan(&family); err != nil || family <= 0 {
		return 0, false
	}
	petTalentType, famOK, famErr := s.server.Data.CreatureFamilyPetTalentType(uint32(family))
	if famErr != nil || !famOK || petTalentType < 0 {
		return 0, false
	}
	tabID, tabOK, tabErr := s.server.Data.FirstPetTalentTab(petTalentType)
	if tabErr != nil || !tabOK {
		return 0, false
	}
	return tabID, true
}

// sendTalentsInfo mirrors Player::SendTalentsInfoData (Player.cpp:25909).
func (s *session) sendTalentsInfo(pet bool) error {
	buf := protocol.NewBuffer(64)
	if pet {
		buf.WriteU8(1)
		// Player::BuildPetTalentsInfoData (Player.cpp:25847-25849): with
		// no live pet the packet carries the 0/0 placeholders.
		if s.player == nil || s.player.PetGUID == 0 {
			buf.WriteU32(0)
			buf.WriteU8(0)
			return s.write(uint16(protocol.OpcodeSMSG_TALENTS_INFO), buf.Bytes(), true)
		}
		motion := s.controlledPetMotion(s.player.PetGUID)
		// Player.cpp:25851-25853: unspent is the live pet byte, patched
		// before the template/family checks — a bad-template or
		// bad-family pet still sends its live unspent with count 0.
		// The byte is max minus the TalentSpellCost sum over the pet's
		// full spell list (Pet.cpp:1475-1483 maintains it that way), and
		// the pet_spell rows are that list: the live motion's Spells
		// only ever holds in-session learns, so petFreeTalentPoints
		// would undercount used points for a reloaded pet.
		unspentPoints := uint32(0)
		learned := make(map[uint32]uint8)
		entry := uint32(0)
		if motion != nil {
			entry = motion.Entry
		}
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			var petID, dbEntry, level int64
			if err := s.server.CharactersStore.DB.QueryRow("SELECT id, entry, level FROM character_pet WHERE owner = ? AND slot = 0", s.playerGUID).Scan(&petID, &dbEntry, &level); err == nil && petID != 0 {
				if entry == 0 && dbEntry > 0 {
					entry = uint32(dbEntry)
				}
				rows, qErr := s.server.CharactersStore.DB.Query("SELECT spell FROM pet_spell WHERE guid = ?", petID)
				if qErr == nil {
					defer rows.Close()
					maxPoints := s.petMaxTalentPointsForLevel(uint32(level))
					usedPoints := uint32(0)
					for rows.Next() {
						var spID int64
						if rows.Scan(&spID) == nil && s.server.Data != nil {
							if tID, rank, ok := s.server.Data.TalentBySpell(uint32(spID)); ok && rank > learned[tID] {
								learned[tID] = rank
							}
						}
					}
					for _, rank := range learned {
						usedPoints += uint32(rank + 1)
					}
					if maxPoints > usedPoints {
						unspentPoints = maxPoints - usedPoints
					}
				}
			}
		}
		// A GM-set free-points override on the live pet reads back verbatim
		// (Pet::GetFreeTalentPoints returns the UNIT_FIELD_BYTES_1 byte the
		// GM overwrote, Pet.h:137) even when the DB-derived count above
		// differs — the byte, not the recomputation, is what the frame sends.
		if motion != nil && motion.PetFreeTalentPointsOverrideSet {
			unspentPoints = motion.PetFreeTalentPointsOverride
		}
		// Player.cpp:25855-25861, 25864-25870, 25903-25905: the template
		// and family gates run after the unspent patch, and only the
		// first PetTalentMask-matching tab's talents are listed.
		talentIDs := make([]uint32, 0, len(learned))
		if tabID, tabOK := s.petTalentTabID(entry); tabOK && s.server != nil && s.server.Data != nil {
			for tid := range learned {
				if tEntry, ok, err := s.server.Data.Talent(tid); err == nil && ok && tEntry.TabID == tabID {
					talentIDs = append(talentIDs, tid)
				}
			}
		}
		sort.Slice(talentIDs, func(i, j int) bool { return talentIDs[i] < talentIDs[j] })
		buf.WriteU32(unspentPoints)
		buf.WriteU8(uint8(len(talentIDs)))
		for _, tid := range talentIDs {
			buf.WriteU32(tid)
			buf.WriteU8(learned[tid])
		}
		return s.write(uint16(protocol.OpcodeSMSG_TALENTS_INFO), buf.Bytes(), true)
	}

	buf.WriteU8(0)
	buf.WriteU32(s.freeTalentPoints())
	// Player::BuildPlayerTalentsInfoData (Player.cpp:25776-25779): a zero
	// spec count sends the header only, and more than MAX_TALENT_SPECS
	// clamps to 2.
	specsCount := s.player.TalentGroupsCount
	if specsCount > maxTalentSpecs {
		specsCount = maxTalentSpecs
	}
	buf.WriteU8(specsCount)
	buf.WriteU8(s.player.ActiveTalentGroup)

	for spec := uint8(0); spec < specsCount; spec++ {
		talents := s.player.Talents
		if spec != s.player.ActiveTalentGroup {
			talents = s.loadTalentsForGroup(spec)
		}
		talentIDs := make([]uint32, 0, len(talents))
		for tid := range talents {
			talentIDs = append(talentIDs, tid)
		}
		sort.Slice(talentIDs, func(i, j int) bool { return talentIDs[i] < talentIDs[j] })
		buf.WriteU8(uint8(len(talentIDs)))
		for _, tid := range talentIDs {
			rank := talents[tid]
			buf.WriteU32(tid)
			buf.WriteU8(rank)
		}
		buf.WriteU8(maxGlyphSlotIndex)
		for i := uint8(0); i < maxGlyphSlotIndex; i++ {
			glyphID := uint16(0)
			if int(spec) < len(s.player.Glyphs) && int(i) < len(s.player.Glyphs[spec]) {
				glyphID = s.player.Glyphs[spec][i]
			}
			buf.WriteU16(glyphID)
		}
	}
	return s.write(uint16(protocol.OpcodeSMSG_TALENTS_INFO), buf.Bytes(), true)
}

func ResolveDeathKnightRuneTypes(initial [6]uint8, spells []wotlk.Spell) [6]uint8 {
	types, _ := resolveDeathKnightRuneTypes(initial, spells)
	return types
}

// resolveDeathKnightRuneTypes is the ResolveDeathKnightRuneTypes walk with
// per-slot attribution: sources[i] holds the (spellID, effectIndex) pair
// that converted slot i, so the caller can record the converting aura in
// the slot's convert-aura set — the AddRuneByAuraEffect half
// (Player.cpp:24887-24891) of the login fold, not just the ConvertRune half.
func resolveDeathKnightRuneTypes(initial [6]uint8, spells []wotlk.Spell) ([6]uint8, [6][]runeConvertSource) {
	var sources [6][]runeConvertSource
	for _, spell := range spells {
		if spell.Attributes&spellAttributePassive == 0 {
			continue
		}
		for effIndex, effect := range spell.Effects {
			if effect.Effect == 0 || effect.Aura != spellAuraConvertRune {
				continue
			}
			remaining := uint32(effect.BasePoints)
			for index, runeType := range initial {
				if remaining == 0 {
					break
				}
				if runeType == uint8(effect.MiscValue) {
					initial[index] = uint8(effect.MiscValueB)
					sources[index] = append(sources[index], runeConvertSource{spellID: spell.ID, effect: effIndex})
					remaining--
				}
			}
		}
	}
	return initial, sources
}

func (s *session) sendResyncRunes() error {
	if s.player == nil || s.player.Class != classDeathKnight {
		return nil
	}
	if s.runes == nil {
		s.initRunes()
	}
	s.sendRuneCooldownUpdate()
	return nil
}

// handleLearnTalent processes CMSG_LEARN_TALENT (0x251).
// Reference: WorldSession::HandleLearnTalentOpcode (SkillHandler.cpp:27).
func (s *session) handleLearnTalent(ctx context.Context, payload []byte) bool {
	// STATUS_LOGGEDIN (Opcodes.cpp:724): the reference logs and drops the
	// packet when no player is logged in — the connection stays open.
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	// WorldSession.cpp:427-432: a truncated packet throws and is skipped
	// with the connection kept; Go drops the same way (return true).
	talentID, err := r.ReadU32()
	if err != nil {
		return true
	}
	requestedRank, err := r.ReadU32()
	if err != nil {
		return true
	}

	s.learnTalent(ctx, talentID, requestedRank)
	_ = s.sendTalentsInfo(false)
	return true
}

// handleLearnPreviewTalents processes CMSG_LEARN_PREVIEW_TALENTS (0x4C1).
// Reference: WorldSession::HandleLearnPreviewTalents (SkillHandler.cpp:36).
func (s *session) handleLearnPreviewTalents(ctx context.Context, payload []byte) bool {
	// STATUS_LOGGEDIN (Opcodes.cpp:1348): drop, never close.
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	// Truncation drops per WorldSession.cpp:427-432, like handleLearnTalent.
	talentsCount, err := r.ReadU32()
	if err != nil {
		return true
	}

	for i := uint32(0); i < talentsCount && i < maxTalentsCount; i++ {
		talentID, err := r.ReadU32()
		if err != nil {
			return true
		}
		talentRank, err := r.ReadU32()
		if err != nil {
			return true
		}
		s.learnTalent(ctx, talentID, talentRank)
	}

	_ = s.sendTalentsInfo(false)
	return true
}

// handleUnlearnSkill processes CMSG_UNLEARN_SKILL (0x202).
// Reference: WorldSession::HandleUnlearnSkillOpcode (SkillHandler.cpp:93).
func (s *session) handleUnlearnSkill(ctx context.Context, payload []byte) bool {
	// STATUS_LOGGEDIN (Opcodes.cpp:645): the reference logs and drops the
	// packet when no player is logged in (WorldSession.cpp:
	// LogUnexpectedOpcode arm) — the connection stays open.
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	skillID, err := r.ReadU32()
	if err != nil {
		return true
	}

	// SkillHandler.cpp:99: the skill must exist in SkillRaceClassInfo for this
	// race/class and carry SKILL_FLAG_UNLEARNABLE; anything else is a silent
	// return. Fail closed when the DBC is unavailable, matching C++'s null
	// rcEntry arm.
	if s.server == nil || s.server.Data == nil {
		return true
	}
	rcEntry, found, rcErr := s.server.Data.SkillRaceClassInfo(skillID, s.player.Race, s.player.Class)
	if rcErr != nil || !found || rcEntry.Flags&wotlk.SkillFlagUnlearnable == 0 {
		return true
	}

	// Player::SetSkill remove arm (Player.cpp:6123): when the skill is not
	// known the whole path is a silent no-op — no spell unlearning, no DB
	// delete.
	known := false
	var currValue uint16
	for _, sk := range s.player.Skills {
		if uint32(sk.Skill) == skillID {
			known = true
			currValue = sk.Value
			break
		}
	}
	if !known {
		return true
	}

	// Player::SetSkill remove arm (Player.cpp:6147): enchantments needing
	// this skill flip before the skill is cleared (new value 0).
	crossed := s.updateSkillEnchantments(ctx, uint16(skillID), currValue, 0)

	newSkills := make([]playerSkill, 0, len(s.player.Skills))
	for _, sk := range s.player.Skills {
		if uint32(sk.Skill) != skillID {
			newSkills = append(newSkills, sk)
		}
	}
	s.player.Skills = newSkills

	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_skills WHERE guid = ? AND skill = ?", s.playerGUID, skillID)
	}
	if crossed {
		s.syncEquipmentCache(ctx)
	}

	// Player::SetSkill remove arm (Player.cpp:6144-6164): unlearn the
	// first-rank spell of every SkillLineAbility row for the skill via
	// the full RemoveSpell cascade (Player.cpp:3699): higher-rank,
	// spells-requiring-spell, SpellLearnSkill, and spell_learn_spell
	// legs, with the RemoveSpell defaults (disabled=false,
	// learn_low_rank=true; the prev arm is vacuous for first-rank
	// spells). The UpdateSkillEnchantments leg already ran above, before
	// the skill was cleared. One visited map spans the loop: a
	// spell already dropped by an earlier row's cascade is a no-op
	// on re-entry, as in C++'s re-search guard.
	if s.server != nil && s.server.Data != nil {
		if abilities, aok, aerr := s.server.Data.SkillLineAbilitiesForSkill(skillID); aerr == nil && aok {
			visited := make(map[uint32]bool)
			for _, ab := range abilities {
				s.removeSpell(ctx, s.server.getFirstSpellInChain(ab.Spell), true, visited)
			}
		}
	}

	s.sendPlayerUpdate()
	return true
}

const (
	goldUnit uint32 = 10000
	monthSec        = 30 * 24 * 3600
)

// resetTalentsCost mirrors Player::ResetTalentsCost (Player.cpp:3957): the
// first reset costs 1 gold, then 5, then 10, afterwards increments of 5 gold
// up to a 50 gold cap, decaying 5 gold per month down to a 10 gold floor.
// sendTalentWipeConfirm mirrors Player::SendTalentWipeConfirm
// (Player.cpp:9605): the prompt carries the trainer GUID and the same
// escalating ResetTalentsCost the confirm handler charges, zeroed by the
// NoResetTalentsCost custom switch (Player.cpp:9607).
func (s *session) sendTalentWipeConfirm(casterGUID uint64) bool {
	if s == nil || s.player == nil {
		return false
	}
	wipeBuf := protocol.NewBuffer(12)
	wipeBuf.WriteU64(casterGUID)
	wipeCost := s.resetTalentsCost()
	if s.server != nil && s.server.Config.NoResetTalentsCost {
		wipeCost = 0
	}
	wipeBuf.WriteU32(wipeCost)
	return s.write(uint16(protocol.OpcodeMSG_TALENT_WIPE_CONFIRM), wipeBuf.Bytes(), true) == nil
}

func (s *session) resetTalentsCost() uint32 {
	if s.player == nil {
		return goldUnit
	}
	if s.player.ResetTalentsCost < goldUnit {
		return goldUnit
	}
	if s.player.ResetTalentsCost < 5*goldUnit {
		return 5 * goldUnit
	}
	if s.player.ResetTalentsCost < 10*goldUnit {
		return 10 * goldUnit
	}
	months := (uint32(time.Now().Unix()) - s.player.ResetTalentsTime) / monthSec
	if months > 0 {
		decay := int64(5*goldUnit) * int64(months)
		newCost := int64(s.player.ResetTalentsCost) - decay
		floor := int64(10 * goldUnit)
		if newCost < floor {
			return 10 * goldUnit
		}
		return uint32(newCost)
	}
	newCost := s.player.ResetTalentsCost + 5*goldUnit
	if newCost > 50*goldUnit {
		newCost = 50 * goldUnit
	}
	return newCost
}

// resetTalents mirrors Player::ResetTalents (Player.cpp:3990): remove every
// learned talent spell for the active talent group, refund the full point
// pool, charge the escalating cost (unless free), persist the new cost state,
// and refresh the talent panel. Returns false when the player cannot afford
// the reset.
func (s *session) resetTalents(ctx context.Context, free bool) bool {
	if s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	// Player::ResetTalents fires OnPlayerTalentsReset (Player.cpp:3992)
	// as its first statement — before the no-talents-spent and cost
	// arms — so the hook fires on every reset call, even a no-op one.
	// Firing here, inside the shared reset, covers the Lua binding, the
	// at-login reset, the .reset talents command and the talent-wipe
	// confirm, matching C++.
	s.triggerPlayerEvent(ctx, scripting.PlayerEventTalentReset, s.luaPlayer(), free)
	// Player::ResetTalents (Player.cpp:3994-3996): the at-login flag is
	// cleared on entry, before the no-talents-spent arm.
	if s.player.AtLogin&uint32(atLoginResetTalents) != 0 {
		s.player.AtLogin &^= uint32(atLoginResetTalents)
		if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET at_login = at_login & ~4 WHERE guid = ?", s.playerGUID); err != nil {
			s.debug("talent reset at-login flag persistence failed", "account", s.accountName, "error", err)
		}
	}
	if len(s.player.Talents) == 0 {
		// Player.cpp:4000-4004: no talents spent -> false, but the
		// SetFreeTalentPoints(talentPointsForLevel) on that arm still
		// runs, so a script-set override is dropped (the derived
		// value with zero spent is the level total either way).
		s.player.FreeTalentPointsOverrideSet = false
		// Player.cpp:4002: SetFreeTalentPoints(talentPointsForLevel)
		// fires event 16 even on this false arm.
		s.fireTalentPointsChanged(ctx)
		return false
	}
	cost := uint32(0)
	// Player::ResetTalents (Player.cpp:4008): the escalating cost is skipped
	// when the reset is free OR the NoResetTalentsCost custom switch is on
	// (World.cpp:1408, default false).
	if !free && !s.server.Config.NoResetTalentsCost {
		cost = s.resetTalentsCost()
		if s.player.Money < cost {
			// Player::ResetTalents (Player.cpp:4013): SendBuyError(
			// BUY_ERR_NOT_ENOUGHT_MONEY, nullptr, 0, 0) before returning
			// false; the opcode handler then sends the (0,0)
			// MSG_TALENT_WIPE_CONFIRM reply.
			_ = s.write(uint16(protocol.OpcodeSMSG_BUY_FAILED), buildBuyFailed(0, 0, buyErrNotEnoughMoney), true)
			return false
		}
	}

	// Player::ResetTalents (Player.cpp:4019): the pet is dismissed before
	// talents are unlearned (RemovePet(nullptr, PET_SAVE_NOT_IN_SLOT, true)).
	s.removePet(ctx, petSaveNotInSlot, true)

	// Player::ResetTalents unlearns every known rank spell of every class
	// talent via RemoveSpell (Player.cpp:4019-4053): the spell row is dropped
	// (persisted by _SaveSpells) and its auras stripped, and the search arm
	// (Player.cpp:4045-4047) also unlearns spells a talent teaches through
	// SPELL_EFFECT_LEARN_SPELL trigger effects.
	for talentID := range s.player.Talents {
		if s.server.Data == nil {
			continue
		}
		tEntry, ok, err := s.server.Data.Talent(talentID)
		if err != nil || !ok {
			continue
		}
		for ri := len(tEntry.SpellRank) - 1; ri >= 0; ri-- {
			spellID := tEntry.SpellRank[ri]
			if spellID == 0 || !s.hasLearnedSpell(spellID) {
				continue
			}
			s.unlearnSpell(ctx, spellID)
			if info, iok, ierr := s.server.Data.Spell(spellID); ierr == nil && iok {
				for i := range info.Effects {
					if info.Effects[i].Effect == spellEffectLearnSpell && info.Effects[i].TriggerSpell != 0 {
						s.unlearnSpell(ctx, info.Effects[i].TriggerSpell)
					}
				}
			}
		}
	}

	s.player.Talents = make(map[uint32]uint8)
	// Player.cpp:4064: the reset ends with
	// SetFreeTalentPoints(talentPointsForLevel), so the override is
	// dropped and the derived level total reads back.
	s.player.FreeTalentPointsOverrideSet = false
	// The :4064 SetFreeTalentPoints fires event 16 with that total.
	s.fireTalentPointsChanged(ctx)
	cdb := s.server.CharactersStore.DB
	if _, err := cdb.ExecContext(ctx, "DELETE FROM character_talent WHERE guid = ? AND talentGroup = ?", s.playerGUID, s.player.ActiveTalentGroup); err != nil {
		s.debug("talent reset persistence failed", "account", s.accountName, "error", err)
	}
	if !free {
		if cost > 0 {
			s.modifyPlayerMoney(ctx, -int32(cost))
			s.questMoneyChanged(ctx)
		}
		s.player.ResetTalentsCost = cost
		s.player.ResetTalentsTime = uint32(time.Now().Unix())
		// Player::ResetTalents (Player.cpp:4061-4066): the gold-spent and
		// talent-reset achievement criteria fire when the reset is not free,
		// even when the charged cost is zero (NoResetTalentsCost config) —
		// free resets (at-login, GM command) update neither.
		s.updateAchievementCriteria(criteriaTypeGoldSpentForTalents, 0, cost)
		s.updateAchievementCriteria(criteriaTypeTalentResets, 0, 1)
	}
	if _, err := cdb.ExecContext(ctx, "UPDATE characters SET resettalents_cost = ?, resettalents_time = ?, money = ? WHERE guid = ?", s.player.ResetTalentsCost, s.player.ResetTalentsTime, s.player.Money, s.playerGUID); err != nil {
		s.debug("talent reset cost persistence failed", "account", s.accountName, "error", err)
	}
	s.sendPlayerUpdate()
	_ = s.sendTalentsInfo(false)
	s.debug("talents reset", "account", s.accountName, "cost", cost, "free", free)
	return true
}
