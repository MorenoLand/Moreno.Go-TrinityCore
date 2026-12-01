package world

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
)

func (s *session) savePlayerAuras(ctx context.Context, tx *sql.Tx, state *playerState) error {
	if s == nil || tx == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.Data == nil {
		return nil
	}
	now := time.Now()
	s.castMu.Lock()
	auras := make([]activeAura, 0, len(s.activeAuras))
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped || aura.TargetGUID != state.GUID {
			continue
		}
		snapshot := *aura
		advanceAuraDuration(&snapshot, now)
		auras = append(auras, snapshot)
	}
	s.castMu.Unlock()
	sort.Slice(auras, func(i, j int) bool {
		if auras[i].Slot != auras[j].Slot {
			return auras[i].Slot < auras[j].Slot
		}
		return auras[i].SpellID < auras[j].SpellID
	})
	unreadable, maxDurations, err := unreadableAuraRows(ctx, tx, state.GUID)
	if err != nil && !isMissingAuraTableError(err) {
		return err
	}
	if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_DEL_CHAR_AURA", state.GUID); err != nil {
		if errorsMissingAuraTable(err) {
			return nil
		}
		return err
	}
	for _, row := range unreadable {
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_AURA", row[:]...); err != nil {
			return err
		}
	}
	for _, aura := range auras {
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		// Player::_SaveAuras (Player.cpp:19929-19945) writes
		// GetMaxDuration() / GetDuration(): the uncompressed max and
		// the live remaining, so the max is computed before the
		// saveability check — CanBeSaved's item-cast arm keys on
		// permanence (IsPermanent, SpellAuras.h:152), not on a zero
		// live duration.
		maxDuration := int64(aura.DurationMs)
		if aura.DurationMs == 0 {
			key := auraSaveKey{spell: aura.SpellID, caster: aura.CasterGUID, item: aura.ItemGUID}
			if saved, ok := maxDurations[key]; ok {
				maxDuration = saved
			} else {
				level := uint32(aura.StoredCasterLevel)
				if level == 0 {
					level = uint32(aura.CasterLevel)
				}
				if level == 0 {
					level = uint32(state.Level)
				}
				duration, found, durationErr := s.server.Data.SpellDuration(spell.DurationIndex, level)
				if durationErr != nil {
					return durationErr
				}
				if found {
					maxDuration = int64(duration)
				}
			}
		} else if spell.AttributesEx5&spellAttr5HasteAffectDuration != 0 {
			// Aura::CalcMaxDuration (SpellAuras.cpp:871-886) has no
			// haste leg: the compression auraEffectParams folds into
			// DurationMs (Spell.cpp:2888-2891) applies to m_duration
			// only. Recompute the max from the DBC, or a reloaded aura
			// would pin the compressed value as its max.
			if recomputed, ok, err := s.auraMaxDurationUncompressed(spell, &aura, state.Map, state.InstanceID, auraSaveLevel(&aura, uint32(state.Level))); err != nil {
				return err
			} else if ok {
				maxDuration = recomputed
			}
		}
		// Aura::GetDuration() is the live remaining, -1 only for a
		// permanent aura; a 0-duration aura saves remainTime 0, not -1.
		remaining := int64(aura.RemainingMs)
		if maxDuration == -1 {
			remaining = -1
		}
		saveable, err := s.canSavePlayerAura(state.GUID, &aura, spell, maxDuration == -1)
		if err != nil {
			return err
		}
		if !saveable || (aura.DurationMs > 0 && aura.RemainingMs == 0) {
			continue
		}
		stackCount := aura.StackCount
		if stackCount == 0 {
			stackCount = 1
		}
		_, err = s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_INS_AURA", state.GUID, auraGUIDDatabaseValue(s.server.CharactersStore.Backend, aura.CasterGUID), auraGUIDDatabaseValue(s.server.CharactersStore.Backend, aura.ItemGUID), aura.SpellID, aura.EffectMask, aura.RecalculateMask, stackCount, aura.Amounts[0], aura.Amounts[1], aura.Amounts[2], aura.BaseAmounts[0], aura.BaseAmounts[1], aura.BaseAmounts[2], maxDuration, remaining, aura.RemainingCharges, aura.CritChance, aura.ApplyResilience)
		if err != nil {
			return err
		}
	}
	return nil
}

func auraGUIDDatabaseValue(backend database.Backend, guid uint64) any {
	if backend == database.BackendSQLite && guid > uint64(^uint64(0)>>1) {
		return []byte(strconv.FormatUint(guid, 10))
	}
	return guid
}

type auraSaveKey struct {
	spell  uint32
	caster uint64
	item   uint64
}

// auraSaveLevel resolves the caster level a duration lookup reads:
// the stored creation level first, then the live caster level, then the
// owner's — the same order the saved-max fallback below uses.
func auraSaveLevel(aura *activeAura, ownerLevel uint32) uint32 {
	level := uint32(aura.StoredCasterLevel)
	if level == 0 {
		level = uint32(aura.CasterLevel)
	}
	if level == 0 {
		level = ownerLevel
	}
	return level
}

// auraMaxDurationUncompressed mirrors the max-duration half of
// Aura::CalcMaxDuration (SpellAuras.cpp:871-886): the DBC duration
// folded through the caster's SPELLMOD_DURATION mods, with no haste
// leg. ok is false when the DBC duration is unavailable and the caller
// keeps its own value; a -1 DBC entry (permanent) is returned as-is.
func (s *session) auraMaxDurationUncompressed(spell wotlk.Spell, aura *activeAura, mapID, instanceID, level uint32) (int64, bool, error) {
	if s == nil || s.server == nil || s.server.Data == nil || aura == nil {
		return 0, false, nil
	}
	duration, found, err := s.server.Data.SpellDuration(spell.DurationIndex, level)
	if err != nil {
		return 0, false, err
	}
	if !found {
		return 0, false, nil
	}
	if duration > 0 {
		if modOwner := s.server.spellModOwnerSession(mapID, instanceID, aura.CasterGUID); modOwner != nil {
			if modded := modOwner.applySpellMod(spell, spellModDuration, int32(duration)); modded > 0 {
				duration = modded
			} else {
				duration = 0
			}
		}
	}
	return int64(duration), true, nil
}

func unreadableAuraRows(ctx context.Context, tx *sql.Tx, guid uint64) ([][18]any, map[auraSaveKey]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT guid, casterGuid, itemGuid, spell, effectMask, recalculateMask, stackCount, amount0, amount1, amount2, base_amount0, base_amount1, base_amount2, maxDuration, remainTime, remainCharges, critChance, applyResilience FROM character_aura WHERE guid = ?`, guid)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var unreadable [][18]any
	maxDurations := make(map[auraSaveKey]int64)
	for rows.Next() {
		var row [18]any
		destinations := make([]any, len(row))
		for index := range row {
			destinations[index] = &row[index]
		}
		if err := rows.Scan(destinations...); err != nil {
			return nil, nil, err
		}
		spell, spellOK := auraUint32(row[3])
		caster, casterOK := ParseAuraGUID(row[1])
		item, itemOK := ParseAuraGUID(row[2])
		maxDuration, durationOK := auraInt64(row[13])
		if spellOK && casterOK && itemOK && durationOK {
			maxDurations[auraSaveKey{spell: spell, caster: caster, item: item}] = maxDuration
		}
		if !auraGUIDValueReadable(row[1]) || !auraGUIDValueReadable(row[2]) {
			unreadable = append(unreadable, row)
		}
	}
	return unreadable, maxDurations, rows.Err()
}

func auraGUIDValueReadable(value any) bool {
	_, ok := ParseAuraGUID(value)
	return ok
}

func ParseAuraGUID(value any) (uint64, bool) {
	switch value := value.(type) {
	case int64:
		return uint64(value), value >= 0
	case int32:
		return uint64(value), value >= 0
	case uint64:
		return value, true
	case uint32:
		return uint64(value), true
	case []byte:
		parsed, err := strconv.ParseUint(strings.TrimSpace(string(value)), 10, 64)
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
		return parsed, err == nil
	case float64:
		if value < 0 || value > float64(1<<53-1) || math.Trunc(value) != value {
			return 0, false
		}
		return uint64(value), true
	case float32:
		number := float64(value)
		if number < 0 || number > float64(1<<24-1) || math.Trunc(number) != number {
			return 0, false
		}
		return uint64(number), true
	default:
		return 0, false
	}
}

func auraUint32(value any) (uint32, bool) {
	parsed, ok := auraInt64(value)
	return uint32(parsed), ok && parsed >= 0 && parsed <= math.MaxUint32
}

func auraInt64(value any) (int64, bool) {
	switch value := value.(type) {
	case int64:
		return value, true
	case int32:
		return int64(value), true
	case uint64:
		return int64(value), value <= math.MaxInt64
	case uint32:
		return int64(value), true
	case float64:
		return int64(value), math.Trunc(value) == value && value >= float64(math.MinInt64) && value <= float64(math.MaxInt64)
	case float32:
		number := float64(value)
		return int64(number), math.Trunc(number) == number && number >= float64(math.MinInt64) && number <= float64(math.MaxInt64)
	case []byte:
		parsed, err := strconv.ParseInt(strings.TrimSpace(string(value)), 10, 64)
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func isMissingAuraTableError(err error) bool {
	if err == nil {
		return false
	}
	value := strings.ToLower(err.Error())
	return strings.Contains(value, "no such table") || strings.Contains(value, "doesn't exist") || strings.Contains(value, "unknown table")
}

func (s *session) canSavePlayerAura(ownerGUID uint64, aura *activeAura, spell wotlk.Spell, permanent bool) (bool, error) {
	if aura == nil || aura.EffectMask == 0 || spell.Attributes&spellAttributePassive != 0 || isChanneledSpell(spell) {
		return false, nil
	}
	if s.server.getSpellCustomAttr(spell.ID)&0x00400000 != 0 {
		return false, nil
	}
	liquid, err := s.server.Data.IsLiquidAuraSpell(spell.ID)
	if err != nil {
		return false, err
	}
	if liquid {
		return false, nil
	}
	switch spell.ID {
	case 44413, 40075, 55849, 73822, 73828:
		return false, nil
	}
	if aura.CasterGUID != ownerGUID {
		if aura.SingleTarget || isSingleTargetAuraSpell(spell) {
			return false, nil
		}
		for _, effect := range spell.Effects {
			if effect.Effect != 0 && (isAreaAuraEffect(effect.Effect) || isAreaAuraTarget(effect.ImplicitTargetA) || isAreaAuraTarget(effect.ImplicitTargetB)) {
				return false, nil
			}
		}
	}
	for index, effect := range spell.Effects {
		if aura.EffectMask&(1<<uint(index)) == 0 {
			continue
		}
		switch effect.Aura {
		case 1, 2, 6, 128, 177, 236, 249, 292:
			return false, nil
		}
	}
	// Aura::CanBeSaved (SpellAuras.cpp:1171-1176): a charge-using aura
	// with no charges left is dropped — the m_isUsingCharges flag
	// decides, not the static DBC ProcCharges, so a SetCharges(0) aura
	// (SetCharges, SpellAuras.cpp:941-949) still saves — and an
	// item-cast permanent aura is dropped, recast on login if needed.
	// DurationMs == 0 alone is not permanence: no-duration-entry and
	// spellmod-reduced auras have GetMaxDuration() 0, not -1.
	if aura.UsingCharges && aura.RemainingCharges == 0 {
		return false, nil
	}
	if aura.ItemGUID != 0 && permanent {
		return false, nil
	}
	return true, nil
}

func isSingleTargetAuraSpell(spell wotlk.Spell) bool {
	if spell.AttributesEx5&0x00000020 != 0 {
		return true
	}
	if spell.SpellFamilyName != 10 {
		return false
	}
	if spell.SpellFamilyFlags[1]&0x26000C00 != 0 || spell.SpellFamilyFlags[0]&0x0A000000 != 0 || spell.SpellFamilyFlags[0]&0x00002190 != 0 {
		return false
	}
	return spell.ID == 20184 || spell.ID == 20185 || spell.ID == 20186
}

func isSingleTargetAuraSpellID(data *wotlk.Store, spellID uint32) bool {
	if data == nil {
		return false
	}
	spell, found, err := data.Spell(spellID)
	return err == nil && found && isSingleTargetAuraSpell(spell)
}

func (s *session) startPlayerAuraDurations() {
	if s == nil {
		return
	}
	now := time.Now()
	s.castMu.Lock()
	for _, aura := range s.activeAuras {
		if aura != nil && aura.DurationMs > 0 && aura.DurationUpdatedAt.IsZero() {
			aura.DurationUpdatedAt = now
		}
	}
	s.castMu.Unlock()
}

func advanceAuraDuration(aura *activeAura, now time.Time) {
	if aura == nil || aura.DurationMs == 0 || aura.RemainingMs == 0 {
		return
	}
	if aura.DurationUpdatedAt.IsZero() {
		aura.DurationUpdatedAt = now
		return
	}
	elapsed := now.Sub(aura.DurationUpdatedAt).Milliseconds()
	if elapsed <= 0 {
		return
	}
	if elapsed >= int64(aura.RemainingMs) {
		aura.RemainingMs = 0
	} else {
		aura.RemainingMs -= uint32(elapsed)
	}
	aura.DurationUpdatedAt = now
}

func isAreaAuraEffect(effect uint32) bool {
	switch effect {
	case 35, 65, 119, 128, 129, 143:
		return true
	default:
		return false
	}
}

func isAreaAuraTarget(target uint32) bool {
	switch target {
	case 7, 8, 15, 16, 20, 24, 30, 31, 33, 34, 37, 51, 52, 54, 56, 59, 60, 61, 93, 104, 108:
		return true
	default:
		return false
	}
}

func setAuraEffectPersistence(aura *activeAura, spell wotlk.Spell, effect wotlk.SpellEffect, amount uint32) {
	if aura == nil {
		return
	}
	for index, candidate := range spell.Effects {
		if candidate != effect {
			continue
		}
		mask := uint8(1 << uint(index))
		aura.EffectMask |= mask
		aura.Amounts[index] = int32(amount)
		aura.BaseAmounts[index] = candidate.BasePoints
		if auraEffectCanBeRecalculated(candidate.Aura) {
			aura.RecalculateMask |= mask
		} else {
			aura.RecalculateMask &^= mask
		}
		return
	}
}

func auraEffectCanBeRecalculated(auraType uint32) bool {
	switch auraType {
	case spellAuraConfuse, spellAuraFear, spellAuraStun, spellAuraRoot, 56, 69, 97:
		return false
	default:
		return true
	}
}
