package world

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

func (s *session) loadPlayerAuras(ctx context.Context, state *playerState) error {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	fullState := true
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT casterGuid, itemGuid, spell, effectMask, recalculateMask, stackCount,
		amount0, amount1, amount2, base_amount0, base_amount1, base_amount2, maxDuration, remainTime, remainCharges, critChance, applyResilience
		FROM character_aura WHERE guid = ? ORDER BY spell`, state.GUID)
	if err != nil {
		if errorsMissingAuraTable(err) {
			fullState = false
			rows, err = s.server.CharactersStore.DB.QueryContext(ctx, `SELECT casterGuid, itemGuid, spell, effectMask, stackCount,
				amount0, maxDuration, remainTime, remainCharges FROM character_aura WHERE guid = ? ORDER BY spell`, state.GUID)
			if err != nil {
				if errorsMissingAuraTable(err) {
					return nil
				}
				return err
			}
		} else {
			return err
		}
	}
	defer rows.Close()
	// Player-aura load runs in two phases, like loadPetAuras: the row
	// scan below resolves each aura's caster level through the live
	// session/motion (motionMu) and takes no castMu, so a
	// creature-caster row can no longer nest motionMu under castMu.
	// Only the map inserts in the second phase below run under castMu,
	// in row order, with Slot assigned at insert. state is the
	// caller-local load state (not yet published as s.player), so its
	// folds run in the scan phase; s.rooted is only ever set here, so
	// the scan collects it and the insert phase applies it.
	seen := make(map[uint32]struct{})
	var pending []*activeAura
	rooted := false
	state.FakeInebriation = 0
	offlineMs := int64(0)
	if state.LogoutTime > 0 && time.Now().Unix() > state.LogoutTime {
		offlineMs = (time.Now().Unix() - state.LogoutTime) * 1000
	}
	var periodic []*activeAura
	for rows.Next() {
		var casterValue, itemValue any
		var spellID, effectMask, recalculateMask, stackCount, maxDuration, remainTime, remainCharges int64
		var amounts, baseAmounts [3]int64
		var critChance float64
		var applyResilience bool
		var scanErr error
		if fullState {
			scanErr = rows.Scan(&casterValue, &itemValue, &spellID, &effectMask, &recalculateMask, &stackCount, &amounts[0], &amounts[1], &amounts[2], &baseAmounts[0], &baseAmounts[1], &baseAmounts[2], &maxDuration, &remainTime, &remainCharges, &critChance, &applyResilience)
		} else {
			scanErr = rows.Scan(&casterValue, &itemValue, &spellID, &effectMask, &stackCount, &amounts[0], &maxDuration, &remainTime, &remainCharges)
		}
		if scanErr != nil {
			continue
		}
		casterGUID, casterOK := uint64(0), casterValue == nil
		if casterValue != nil {
			casterGUID, casterOK = ParseAuraGUID(casterValue)
		}
		itemGUID, itemOK := uint64(0), itemValue == nil
		if itemValue != nil {
			itemGUID, itemOK = ParseAuraGUID(itemValue)
		}
		if !casterOK || !itemOK {
			continue
		}
		if spellID <= 0 || effectMask <= 0 || effectMask&^int64(0x07) != 0 || (remainTime == 0 || remainTime < -1) || spellID > int64(^uint32(0)) || len(pending) >= 255 {
			continue
		}
		id := uint32(spellID)
		if casterGUID == 0 {
			casterGUID = state.GUID
		}
		if _, exists := seen[id]; exists {
			continue
		}
		procCharges := uint32(0)
		var loadedSpell wotlk.Spell
		hasLoadedSpell := false
		if s.server.Data != nil {
			spell, found, spellErr := s.server.Data.Spell(id)
			if spellErr != nil || !found {
				continue
			}
			if spell.Attributes&spellAttributePassive != 0 || isChanneledSpell(spell) {
				continue
			}
			// Player::LoadFromDB's alive-player tail (Player.cpp:18017-18020)
			// via Unit::RemoveAllAurasRequiringDeadTarget (Unit.cpp:4376-4391):
			// a living player drops non-passive ghost-only auras
			// (SPELL_ATTR3_ONLY_TARGET_GHOSTS). Passive spells are already
			// skipped above, so every loaded spell is eligible; a zero saved
			// health loads as dead (Player.cpp:18011-18012) and keeps them.
			if state.Health > 0 && spell.AttributesEx3&spellAttr3OnlyTargetGhosts != 0 {
				continue
			}
			// LoadFromDB tail (Player.cpp:18011-18020) +
			// Unit::RemoveAllAurasOnDeath (Unit.cpp:4353-4374): a corpse login
			// strips every non-passive, non-death-persistent aura. Passive
			// auras are skipped above, so only the death-persistent check
			// remains. Health is the saved health (loadOptionalPlayerState
			// runs before this load); a released-ghost login (saved health 1
			// + ghost flag) is not covered here — the death-time strip
			// already removed its non-persistent auras before the logout save.
			if state.Health == 0 && !spellDeathPersistent(s.server.Data, id) {
				continue
			}
			loadedSpell, hasLoadedSpell = spell, true
			procCharges = spell.ProcCharges
			switch id {
			case 44413, 40075, 55849, 73822, 73828:
				continue
			}
			// Aura::CanBeSaved (SpellAuras.cpp:1175-1176) re-checked on
			// load: only an item-cast PERMANENT aura is dropped — a
			// maxDuration of 0 (no duration entry) still loads.
			if itemGUID != 0 && maxDuration == -1 {
				continue
			}
			unsavable := false
			for index, effect := range spell.Effects {
				if effectMask&(1<<uint(index)) == 0 {
					continue
				}
				switch effect.Aura {
				case 1, 2, 6, 128, 177, 236, 249, 292:
					unsavable = true
				}
			}
			if unsavable {
				continue
			}
		}
		casterLevel := s.auraStoredCasterLevel(casterGUID, loadedSpell)
		aura := &activeAura{SpellID: id, CasterGUID: casterGUID, TargetGUID: state.GUID, ItemGUID: itemGUID, EffectMask: uint8(effectMask) & 0x07, RecalculateMask: uint8(recalculateMask), CritChance: float32(critChance), ApplyResilience: applyResilience, Positive: true, CasterLevel: casterLevel, StoredCasterLevel: casterLevel}
		for index := range amounts {
			aura.Amounts[index] = int32(amounts[index])
			aura.BaseAmounts[index] = int32(baseAmounts[index])
		}
		if maxDuration > 0 {
			aura.DurationMs = clampAuraDuration(maxDuration)
		}
		if remainTime > 0 {
			aura.RemainingMs = clampAuraDuration(remainTime)
		}
		if stackCount > 0 {
			aura.StackCount = uint8(stackCount)
		}
		aura.RemainingCharges = normalizeAuraRemainingCharges(procCharges, remainCharges)
		// Aura::SetLoadedState (SpellAuras.cpp:1238-1243): the loaded
		// charge count re-derives m_isUsingCharges.
		aura.UsingCharges = aura.RemainingCharges != 0
		if hasLoadedSpell {
			canSave, saveErr := s.canSavePlayerAura(state.GUID, aura, loadedSpell, maxDuration == -1)
			if saveErr != nil || !canSave {
				continue
			}
		}
		if s.server.Data != nil {
			if spell, found, _ := s.server.Data.Spell(id); found {
				aura.DispelType = spell.DispelType
				aura.Mechanic = spell.Mechanic
				aura.SchoolMask = spell.SchoolMask
				aura.AuraInterruptFlags = spell.AuraInterruptFlags
				selectedEffect := -1
				for index, effect := range spell.Effects {
					if effect.Effect == 0 || effect.Aura == 0 || effectMask&(1<<uint(index)) == 0 {
						continue
					}
					if selectedEffect < 0 || effect.Aura == spellAuraMounted {
						selectedEffect = index
					}
					if effect.Aura == spellAuraMounted {
						break
					}
				}
				if selectedEffect >= 0 {
					effect := spell.Effects[selectedEffect]
					aura.AuraType = effect.Aura
					aura.MiscValue = effect.MiscValue
					if aura.Amounts[selectedEffect] > 0 {
						aura.Amount = uint32(aura.Amounts[selectedEffect])
					}
					if effect.AuraPeriod > 0 {
						aura.PeriodMs = effect.AuraPeriod
					}
					if aura.Amount == 0 && effect.BasePoints >= 0 {
						aura.Amount = uint32(effect.BasePoints)
					}
				}
				if mountMask, mountMisc, mountAmounts, mountBaseAmounts, mountedFlight := mountedFlightAuraEffects(spell); mountedFlight && aura.EffectMask&mountMask != 0 {
					storedMask := aura.EffectMask
					aura.EffectMask |= mountMask
					aura.AuraType, aura.MiscValue = spellAuraMounted, mountMisc
					aura.RecalculateMask &^= mountMask
					for index, effect := range spell.Effects {
						bit := uint8(1 << uint(index))
						if mountMask&bit == 0 {
							continue
						}
						if storedMask&bit == 0 {
							aura.Amounts[index], aura.BaseAmounts[index] = mountAmounts[index], mountBaseAmounts[index]
						}
						if auraEffectCanBeRecalculated(effect.Aura) {
							aura.RecalculateMask |= bit
						}
						if effect.Aura == spellAuraMounted {
							aura.Amount = uint32(aura.Amounts[index])
						}
					}
				}
				if hasLoadedSpell {
					// AuraApplication::_InitFlags (SpellAuras.cpp:127-146): the
					// client Positive flag keys on the masked effects'
					// CU_NEGATIVE bits, not on the selected effect's aura type.
					aura.Positive = true
					for index := range loadedSpell.Effects {
						if aura.EffectMask&(1<<uint(index)) != 0 && !loadedSpell.IsPositiveEffect(index) {
							aura.Positive = false
							break
						}
					}
				} else {
					aura.Positive = !isHarmfulAura(aura.AuraType)
				}
				if aura.AuraType == spellAuraMounted {
					aura.DurationMs = 0
					aura.RemainingMs = 0
					aura.StackCount = 1
					aura.RemainingCharges = 0
				}
				if aura.AuraType == spellAuraFakeInebriation {
					state.FakeInebriation += aura.Amount
				}
				if aura.AuraType == spellAuraStealth {
					state.StandFlags |= unitStandFlagCreep
					state.AuraVision |= playerAuraVisionStealth
				}
				if aura.AuraType == spellAuraInvisibility {
					state.AuraVision |= playerAuraVisionInvis
				}
				if aura.AuraType == spellAuraTrackStealthed {
					state.PlayerFieldBytes |= playerFieldByteTrackStealthed
				}
				if aura.AuraType == spellAuraStun || aura.AuraType == spellAuraRoot {
					rooted = true
					if aura.AuraType == spellAuraStun {
						state.UnitFlags |= unitFlagStunned
					}
				}
				if aura.AuraType == spellAuraConfuse {
					state.UnitFlags |= unitFlagConfused
				}
				if aura.AuraType == spellAuraFear {
					state.UnitFlags |= unitFlagFleeing
				}
				aura.StackAmount = spell.StackAmount
				aura.HideDuration = spell.AttributesEx5&0x00000400 != 0
			}
		}
		fadesWhileOffline := false
		resSicknessSpellID := s.resSicknessSpellID(state.Race)
		if s.server.Data != nil {
			if spell, found, _ := s.server.Data.Spell(id); found {
				fadesWhileOffline = spell.AttributesEx4&0x00000004 != 0
			}
		}
		// Player::_LoadAuras (Player.cpp:18227-18235): the fade test is
		// `remaintime != -1 && ((!IsPositive() && id != resSickness) ||
		// FADES_WHILE_LOGGED_OUT)`; IsPositive() is the spell-level CU_NEGATIVE
		// mask (SpellInfo.cpp:1205-1208), and the res-sickness exemption applies
		// to the negativity disjunct only. RemainingMs > 0 already covers
		// remaintime != -1 (a permanent aura loads with RemainingMs 0).
		if aura.RemainingMs > 0 && offlineMs > 0 && ((hasLoadedSpell && !spellIsPositive(loadedSpell) && id != resSicknessSpellID) || fadesWhileOffline) {
			// Player.cpp:18231 uses whole-second division: drop when
			// floor(remain/1000) <= offline seconds.
			if int64(aura.RemainingMs)/1000 <= offlineMs/1000 {
				continue
			}
			aura.RemainingMs -= uint32(offlineMs)
		}
		if aura.DurationMs > 0 && aura.RemainingMs > aura.DurationMs {
			aura.RemainingMs = aura.DurationMs
		}
		if id == 8326 || id == 20584 {
			state.PlayerFlags |= playerFlagGhost
		}
		// AuraEffect::HandleAuraModSchoolImmunity apply leg
		// (SpellAuraEffects.cpp:3191-3192): a restored 39 effect sets
		// UNIT_FLAG_IMMUNE, like the live funnels. Placed here, after
		// every continue that can still drop the row (offline fade), so
		// only auras that actually land set the bit. The bit is a fold over live 39 auras, so it is
		// order-independent across the restore rows — unlike the dispel
		// and flag-aura strip arms, which C++ runs per aura at its own
		// _AddAura position and therefore cannot be swept after the
		// load (a flag aura restored after the immunity aura survives
		// in C++). state flows into s.player below, so no unit-flags
		// packet is needed at login.
		if s.server.Data != nil {
			if spell, found, _ := s.server.Data.Spell(id); found {
				for index, effect := range spell.Effects {
					if effectMask&(1<<uint(index)) != 0 && effect.Aura == spellAuraSchoolImmunity {
						state.UnitFlags |= unitFlagImmune
						break
					}
				}
			}
		}
		// AuraEffect::HandleArenaPreparation apply leg
		// (SpellAuraEffects.cpp:4271-4278), same fold as the immunity
		// leg above: the live apply path sets UNIT_FLAG_PREPARATION,
		// but the restore path built the aura record without it, so a
		// WaitJoin arena relogger regained spell 32727 from
		// character_aura yet failed the canNoReagentCast flag check
		// and broadcast no preparation flag. Only auras that actually
		// land reach here, and the remove leg clears the bit when no
		// 215 aura remains, so the fold is exact.
		if s.server.Data != nil {
			if spell, found, _ := s.server.Data.Spell(id); found {
				for index, effect := range spell.Effects {
					if effectMask&(1<<uint(index)) != 0 && effect.Aura == spellAuraArenaPreparation {
						state.UnitFlags |= unitFlagPreparation
						break
					}
					if effectMask&(1<<uint(index)) != 0 && effect.Aura == spellAuraModFaction {
						// AuraEffect::HandleAuraModFaction apply leg
						// (SpellAuraEffects.cpp:4815-4819): a 243 effect clears
						// UNIT_FLAG_PLAYER_CONTROLLED on a player target, so a
						// DB-restored flag aura must clear the bit seeded at
						// load, like the live apply leg clears it.
						state.UnitFlags &^= unitFlagPlayerControlled
						break
					}
				}
			}
		}
		// Aura::SetLoadedState (SpellAuras.cpp:1238-1258) recalculates every
		// loaded effect whose RecalculateMask bit is set, from the base amount
		// via CalculateAmount(caster) — before _LoadInventory, i.e. with base
		// stats only, so no live SpellPower applies here. Mirrors
		// recalculateLiveAuraAmounts (dispel.go:2340) with spellpower 0 and
		// the stored caster level.
		if hasLoadedSpell && aura.RecalculateMask != 0 {
			primaryIdx := -1
			for i, eff := range loadedSpell.Effects {
				if aura.EffectMask&(1<<uint(i)) == 0 {
					continue
				}
				if eff.Aura == aura.AuraType {
					primaryIdx = i
				}
			}
			for i, eff := range loadedSpell.Effects {
				if aura.EffectMask&(1<<uint(i)) == 0 || aura.RecalculateMask&(1<<uint(i)) == 0 {
					continue
				}
				recomputed := eff.CalcValueForBase(loadedSpell, aura.BaseAmounts[i], uint32(casterLevel))
				aura.Amounts[i] = recomputed
				if i == primaryIdx {
					aura.Amount = uint32(recomputed)
				}
			}
		}
		seen[id] = struct{}{}
		pending = append(pending, aura)
		if aura.PeriodMs > 0 && (aura.RemainingMs > 0 || aura.DurationMs == 0) {
			periodic = append(periodic, aura)
		}
	}
	rowErr := rows.Err()
	s.castMu.Lock()
	s.auras = make(map[uint32]struct{})
	s.auraSlots = make(map[uint32]uint8)
	s.activeAuras = make(map[uint32]*activeAura)
	// A fresh Player object in C++ has no RestoreFaction history, so a
	// DB-restored 243 aura forces its faction on load. The session object
	// outlives a Player lifetime (one connection, many characters), and
	// the live remove leg sets factionNativeAfterRemove; without this
	// reset a relogger whose session previously removed any 243 aura
	// would keep its race faction despite the restored record.
	s.factionNativeAfterRemove = false
	if rooted {
		s.rooted = true
	}
	for _, aura := range pending {
		aura.Slot = s.firstFreePlayerAuraSlot()
		s.auras[aura.SpellID] = struct{}{}
		s.auraSlots[aura.SpellID] = aura.Slot
		s.activeAuras[aura.SpellID] = aura
	}
	s.castMu.Unlock()
	if rowErr != nil {
		return rowErr
	}
	for _, aura := range periodic {
		s.schedulePlayerPeriodicTick(aura, aura.PeriodMs)
	}
	for _, aura := range s.loadedAuras() {
		if aura.DurationMs > 0 && aura.RemainingMs > 0 {
			aura.Timer = time.AfterFunc(time.Duration(aura.RemainingMs)*time.Millisecond, func(spellID uint32) func() {
				return func() { s.expirePlayerAura(spellID) }
			}(aura.SpellID))
		}
		s.addOwnerPetAuraEffects(ctx, aura.SpellID, aura.EffectMask)
	}
	return nil
}

// firstFreePlayerAuraSlot mirrors the AuraApplication::_Init slot search
// (SpellAuras.cpp:69-78) for the load paths: the first free visible-aura
// slot in 0..MAX_AURAS-1 (255, SpellAuraDefines.h:28) among the session's
// live auras; the live apply paths scan the same range over auraSlots.
// Returns 255 when no slot is free —
// the C++ no-slot sentinel. Caller must hold castMu.
func (s *session) firstFreePlayerAuraSlot() uint8 {
	used := make(map[uint8]bool, len(s.activeAuras))
	for _, aura := range s.activeAuras {
		if aura != nil {
			used[aura.Slot] = true
		}
	}
	for slot := 0; slot < 256; slot++ {
		if !used[uint8(slot)] {
			return uint8(slot)
		}
	}
	return 255
}

func normalizeAuraRemainingCharges(procCharges uint32, savedCharges int64) uint8 {
	if procCharges == 0 {
		return 0
	}
	if savedCharges <= 0 {
		return uint8(procCharges)
	}
	return uint8(savedCharges)
}

func (s *session) loadGlyphAuras(state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.Data == nil {
		return
	}
	s.castMu.Lock()
	if s.auras == nil {
		s.auras = make(map[uint32]struct{})
	}
	if s.auraSlots == nil {
		s.auraSlots = make(map[uint32]uint8)
	}
	if s.activeAuras == nil {
		s.activeAuras = make(map[uint32]*activeAura)
	}
	for index, glyphID := range state.Glyphs[state.ActiveTalentGroup] {
		if glyphID == 0 {
			continue
		}
		glyph, found, err := s.server.Data.GlyphProperties(uint32(glyphID))
		if err != nil || !found {
			state.Glyphs[state.ActiveTalentGroup][index] = 0
			continue
		}
		slotType, slotFound, slotErr := s.server.Data.GlyphSlotType(state.GlyphSlots[index])
		if slotErr != nil || !slotFound || slotType != glyph.GlyphSlotFlags {
			state.Glyphs[state.ActiveTalentGroup][index] = 0
			continue
		}
		spell, found, err := s.server.Data.Spell(glyph.SpellID)
		if err != nil || !found {
			continue
		}
		// LoadFromDB tail (Player.cpp:18011-18020) + Unit::RemoveAllAurasOnDeath
		// (Unit.cpp:4353-4374): a corpse login strips every non-passive,
		// non-death-persistent aura, including glyph auras (_LoadGlyphAuras
		// runs before the tail). The glyph itself stays set.
		if state.Health == 0 && !spellDeathPersistent(s.server.Data, glyph.SpellID) && !spellIsPassive(s.server.Data, glyph.SpellID) {
			continue
		}
		// AuraEffect::HandleAuraModSchoolImmunity apply leg
		// (SpellAuraEffects.cpp:3191-3192): C++ lands glyph auras via
		// CastSpell (Player::_LoadGlyphAuras), so any 39 effect sets
		// UNIT_FLAG_IMMUNE even though this synthesis bypasses the
		// live apply funnel. The fold scans every effect, not just
		// the first one the record below keeps, and runs before the
		// duplicate skip because C++ casts unconditionally.
		for _, effect := range spell.Effects {
			if effect.Aura == spellAuraSchoolImmunity {
				state.UnitFlags |= unitFlagImmune
				break
			}
		}
		if _, exists := s.activeAuras[glyph.SpellID]; exists {
			continue
		}
		// Player::_LoadGlyphAuras casts the glyph aura fresh, so
		// Aura::CanApplyResilience is !IsVehicle() && GetOwnerGUID().IsPlayer()
		// (Unit.cpp:12333-12336) — and LoadFromDB clears UNIT_FIELD_SUMMONEDBY
		// (Player.cpp:17893) with nothing re-setting it before the glyph cast,
		// so the value is false at login.
		aura := &activeAura{SpellID: glyph.SpellID, CasterGUID: state.GUID, TargetGUID: state.GUID, Slot: s.firstFreePlayerAuraSlot(), Positive: true, CasterLevel: state.Level, StoredCasterLevel: state.Level}
		for index, effect := range spell.Effects {
			if effect.Effect == 0 || effect.Aura == 0 {
				continue
			}
			// The record keeps the first effect's type/amounts, but C++
			// lands the glyph aura via CastSpell, so every aura effect is
			// live and the mask must cover them all for per-effect folds.
			aura.EffectMask |= 1 << uint(index)
			if aura.AuraType != 0 {
				continue
			}
			aura.AuraType = effect.Aura
			aura.MiscValue = effect.MiscValue
			if effect.BasePoints >= 0 {
				aura.Amount = uint32(effect.BasePoints)
			}
			aura.PeriodMs = effect.AuraPeriod
			aura.StackAmount = spell.StackAmount
			aura.HideDuration = spell.AttributesEx5&0x00000400 != 0
		}
		// AuraApplication::_InitFlags (SpellAuras.cpp:127-146): a self-cast
		// glyph aura is negative iff any masked effect carries
		// CU_NEGATIVE_EFF — the spell-level positivity rule, not the first
		// effect's aura type.
		aura.Positive = true
		for index := range spell.Effects {
			if aura.EffectMask&(1<<uint(index)) != 0 && !spell.IsPositiveEffect(index) {
				aura.Positive = false
				break
			}
		}
		if aura.AuraType == 0 {
			continue
		}
		if aura.EffectMask == 0 {
			aura.EffectMask = 0x01
		}
		s.auras[glyph.SpellID] = struct{}{}
		s.auraSlots[glyph.SpellID] = aura.Slot
		s.activeAuras[glyph.SpellID] = aura
	}
	s.castMu.Unlock()
}

func errorsMissingAuraTable(err error) bool {
	value := strings.ToLower(err.Error())
	return sql.ErrNoRows == err || strings.Contains(value, "no such table") || strings.Contains(value, "no such column") || strings.Contains(value, "unknown column")
}

func clampAuraDuration(value int64) uint32 {
	if value <= 0 {
		return 0
	}
	if value > int64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(value)
}

func (s *session) loadedAuras() []*activeAura {
	s.castMu.Lock()
	result := make([]*activeAura, 0, len(s.activeAuras))
	for _, aura := range s.activeAuras {
		result = append(result, aura)
	}
	s.castMu.Unlock()
	sort.Slice(result, func(i, j int) bool { return result[i].Slot < result[j].Slot })
	return result
}

func (s *session) sendLoadedAuras() {
	s.sendAurasForTarget(s.playerGUID, s)
}

// clientVisibleAura gates the SMSG_AURA_UPDATE_ALL path
// (Player::SendAurasForTarget, Player.cpp:23426, iterates the whole
// visible-aura map): slots run 0..MAX_AURAS-1 (255). The 64-cap belongs
// to the group-stats mask only (MAX_AURAS_GROUP_UPDATE).
func clientVisibleAura(aura *activeAura) bool {
	return aura != nil && !aura.Stopped && aura.EffectMask != 0 && aura.Slot < 255
}

func auraUpdateRecords(auras []*activeAura) []protocol.AuraUpdateRecord {
	records := make([]protocol.AuraUpdateRecord, 0, len(auras))
	for _, aura := range auras {
		if !clientVisibleAura(aura) {
			continue
		}
		stackCount := aura.StackCount
		if aura.StackAmount == 0 {
			stackCount = aura.RemainingCharges
		}
		if stackCount == 0 {
			stackCount = 1
		}
		maxDuration, duration := aura.DurationMs, aura.RemainingMs
		if aura.HideDuration {
			maxDuration, duration = 0, 0
		}
		records = append(records, protocol.AuraUpdateRecord{CasterGUID: aura.CasterGUID, Slot: aura.Slot, SpellID: aura.SpellID, EffectMask: aura.EffectMask, Positive: aura.Positive, MaxDurationMs: maxDuration, DurationMs: duration, CasterLevel: aura.StoredCasterLevel, StackCount: stackCount})
	}
	return records
}

func (s *session) sendAurasForTarget(targetGUID uint64, target *session) {
	if s == nil || target == nil || targetGUID == 0 {
		return
	}
	records := auraUpdateRecords(target.loadedAuras())
	if len(records) == 0 {
		if target.player != nil && target.player.Health > 0 && target.attackTarget != 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(target.playerGUID, target.attackTarget), true)
		}
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_AURA_UPDATE_ALL), protocol.BuildAuraUpdateAll(targetGUID, records), true)
	if target.player != nil && target.player.Health > 0 && target.attackTarget != 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(target.playerGUID, target.attackTarget), true)
	}
}

func (s *session) sendVisiblePlayerAuras(guids []uint64) {
	if s == nil || s.server == nil {
		return
	}
	for _, guid := range guids {
		if target := s.server.findSessionByGUID(guid); target != nil {
			s.sendAurasForTarget(guid, target)
		}
	}
}

func (s *session) sendVisibleCreatureAuras(state playerState) {
	if s == nil || s.server == nil || s.player == nil {
		return
	}
	type auraTarget struct {
		key   creatureAuraKey
		auras []*activeAura
		x, y  float32
	}
	s.server.auraMu.Lock()
	targets := make([]auraTarget, 0, len(s.server.activeCreatureAuras))
	for key, auraMap := range s.server.activeCreatureAuras {
		if key.Map != state.Map || key.InstanceID != state.InstanceID {
			continue
		}
		if len(auraMap) == 0 {
			continue
		}
		auras := make([]*activeAura, 0, len(auraMap))
		for _, aura := range auraMap {
			if aura != nil && !aura.Stopped {
				auras = append(auras, aura)
			}
		}
		// Unit::GetVisibleAuras is a slot-ordered map (Unit.h:1461), so
		// the packet rides slot order like the player twin's
		// loadedAuras; map iteration alone is nondeterministic.
		sort.Slice(auras, func(i, j int) bool { return auras[i].Slot < auras[j].Slot })
		if len(auras) > 0 {
			targets = append(targets, auraTarget{key: key, auras: auras})
		}
	}
	s.server.auraMu.Unlock()
	s.server.motionMu.Lock()
	for index := range targets {
		motion := s.server.findCreatureMotionLocked(targets[index].key.Map, targets[index].key.InstanceID, targets[index].key.GUID)
		if motion != nil && motion.Map == state.Map {
			targets[index].x, targets[index].y = motion.X, motion.Y
		} else {
			targets[index].key.GUID = 0
		}
	}
	s.server.motionMu.Unlock()
	// SendInitialVisiblePackets (Player.cpp:22736) has no distance test of
	// its own — visibility was already decided by CanSeeOrDetect, whose
	// range is per-map (visibilityRangeForMap: 100 continents, 170
	// instances, 533 BG/arenas), so the sweep pairs auras out to the same
	// range; the flat continents distance left instance/BG creatures
	// visible past 100 yd with a create but no aura/attack-start pairing.
	distance := s.server.visibilityRangeForMap(state.Map)
	for _, target := range targets {
		if target.key.GUID == 0 || math.Hypot(float64(target.x-state.X), float64(target.y-state.Y)) > distance {
			continue
		}
		records := auraUpdateRecords(target.auras)
		if len(records) > 0 {
			_ = s.write(uint16(protocol.OpcodeSMSG_AURA_UPDATE_ALL), protocol.BuildAuraUpdateAll(target.key.GUID, records), true)
		}
	}
	// SendInitialVisiblePackets attack-start leg (Player.cpp) for the
	// sweep path: the aura scan above covers only aura-bearing
	// creatures, but an attacking creature with no auras needs
	// SMSG_ATTACK_START just the same, and engage-time broadcasts reach
	// only the visible set at engage time. Same distance gate as the
	// aura leg; collected under motionMu, written after it drops.
	type attackingMotion struct {
		guid, victim uint64
	}
	var attackers []attackingMotion
	s.server.motionMu.Lock()
	for _, motion := range s.server.motionMapLocked(state.Map, state.InstanceID) {
		if motion == nil || motion.Health == 0 || motion.TargetGUID == 0 {
			continue
		}
		if math.Hypot(float64(motion.X-state.X), float64(motion.Y-state.Y)) > distance {
			continue
		}
		attackers = append(attackers, attackingMotion{guid: motion.GUID, victim: motion.TargetGUID})
	}
	s.server.motionMu.Unlock()
	for _, attacker := range attackers {
		_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(attacker.guid, attacker.victim), true)
	}
}

// sendCreatureAurasForTarget is the single-creature twin of
// sendVisibleCreatureAuras, for a create the observer just received:
// Player::UpdateVisibilityOf sends SendInitialVisiblePackets (Player.cpp:
// SendAurasForTarget, SMSG_AURA_UPDATE_ALL) for every unit that becomes
// visible, creature or player, so a broadcast create must pair the
// creature's pre-existing auras — apply-time SMSG_AURA_UPDATE broadcasts
// reach only observers who already had the creature, and the observer's
// own login/worldport sweep never re-runs when the creature arrives.
// A creature with no active auras sends nothing; the lookup key is the
// world GUID the create block itself carries. The SendInitialVisiblePackets
// attack-start leg (Player.cpp: SendAurasForTarget, then SMSG_ATTACK_START
// when the unit is alive, melee-attacking, and has a victim) rides here
// too, sent regardless of aura records as on the player twin
// sendAurasForTarget: engage-time broadcasts reach only the visible set
// at engage time, so a late observer would otherwise see the attacker
// idle. The Go melee-attacking source is motion.TargetGUID (the
// conditions.go unit-state leg); the victim gate is the GUID itself, as
// C++ requires GetVictim() non-null but does not require the victim
// alive. A filter spawn with no creature GUID (pet creates) skips both
// legs, as before.
func (s *session) sendCreatureAurasForTarget(mapID, instanceID uint32, creatureGUID uint64) {
	if s == nil || s.server == nil || creatureGUID == 0 {
		return
	}
	s.server.auraMu.Lock()
	auraMap := s.server.activeCreatureAuras[creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: creatureGUID}]
	auras := make([]*activeAura, 0, len(auraMap))
	for _, aura := range auraMap {
		if aura != nil && !aura.Stopped {
			auras = append(auras, aura)
		}
	}
	s.server.auraMu.Unlock()
	// Slot order, as in sendVisibleCreatureAuras: C++ iterates the
	// slot-ordered visible-aura map.
	sort.Slice(auras, func(i, j int) bool { return auras[i].Slot < auras[j].Slot })
	records := auraUpdateRecords(auras)
	if len(records) > 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_AURA_UPDATE_ALL), protocol.BuildAuraUpdateAll(creatureGUID, records), true)
	}
	if motion := s.server.findCreatureMotion(mapID, instanceID, creatureGUID); motion != nil && motion.Health > 0 && motion.TargetGUID != 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(creatureGUID, motion.TargetGUID), true)
	}
}

// removeAurasWithAttribute mirrors Unit::RemoveAurasWithAttribute (Unit.cpp):
// drop every applied aura whose spell Attributes carry any of flags, using
// default removal mode. C++ iterates m_appliedAuras; Go's session aura map is
// the player analog (one row per spell ID).
func (s *session) removeAurasWithAttribute(flags uint32) {
	if s == nil || s.server == nil || s.server.Data == nil {
		return
	}
	var doomed []uint32
	s.castMu.Lock()
	if s.activeAuras != nil {
		for spellID := range s.activeAuras {
			spell, found, err := s.server.Data.Spell(spellID)
			if err != nil || !found {
				continue
			}
			if spell.Attributes&flags != 0 {
				doomed = append(doomed, spellID)
			}
		}
	}
	s.castMu.Unlock()
	for _, spellID := range doomed {
		s.removeAura(spellID)
	}
}
