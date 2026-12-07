package world

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Death Knight rune constants.
// C++ owners: Player.h:263-288 (RuneType, RuneInfo, MAX_RUNES),
// Player.h:2117-2127 (GetCurrentRune/GetRuneCooldown/SetRuneCooldown),
// SharedDefines.h:300-301 (POWER_RUNE/POWER_RUNIC_POWER).
const (
	runeBlood  = 0
	runeUnholy = 1
	runeFrost  = 2
	runeDeath  = 3

	maxRunes           = 6
	runeBaseCooldownMs = 10000 // RUNE_BASE_COOLDOWN (Player.h:263)
	runeMissCooldownMs = 1500  // RUNE_MISS_COOLDOWN (Player.h:264), applied when the spell misses

	powerRune       = 5 // POWER_RUNE (SharedDefines.h:300)
	powerRunicPower = 6 // POWER_RUNIC_POWER (SharedDefines.h:301)

	classDeathKnight = 6

	spellEmpowerRuneWeapon uint32 = 47568 // Empower Rune Weapon (SpellEffects.cpp:5350)
	spellBloodTap          uint32 = 45529 // Blood Tap (spell_dk.cpp:3091)
)

// dkRuneState mirrors Player::m_runes (Player.h:286): per-slot base and
// current rune types plus the cooldown end timestamp (Unix ms). Rune
// cooldowns are session-transient like in C++; they reset on login.
// graceStartMs is the m_runeGraceCooldown window (Player.cpp:1334-1344,
// 24855-24869): the Unix-ms moment the slot's current ready stretch began;
// -1 means no window (C++ 0xFFFFFFFF: init and exit-combat states). While a
// rune sits ready, grace banks up to 2500ms, and an in-combat spend shaves
// the banked grace off the new cooldown.
// lastGraceMs is m_lastRuneGraceTimers (Player.cpp:24865): the grace shaved
// off the last in-combat spend; its reader is the death-rune proc
// (spell_dk.cpp:1096), which converts only a rune spent with exactly that
// shave. convertAuras is RuneInfo::ConvertAuras (Player.h:281): the set of
// converting aura effects per slot, keyed by (spellID, effectIndex) — the
// finest identity Go's one-aura-per-spellID model (server.go:712) supports
// for C++'s AuraEffect const* pointers.
type dkRuneState struct {
	base          [maxRunes]uint8
	current       [maxRunes]uint8
	cooldownEndMs [maxRunes]int64
	graceStartMs  [maxRunes]int64
	lastGraceMs   [maxRunes]int64
	lastUsed      uint8
	convertAuras  [maxRunes]map[runeConvertSource]struct{}
}

// runeConvertSource identifies one converting aura effect: the Go analogue
// of an AuraEffect const* stored in RuneInfo::ConvertAuras.
type runeConvertSource struct {
	spellID uint32
	effect  int
}

// runeConvertSentinel is the InitRunes nullptr twin (Player.cpp:25013):
// every slot's set starts holding it, so it reads non-empty until the first
// hit-spend purges it (RestoreBaseRune, Player.cpp:24904-24922). A real
// source never has spellID 0.
var runeConvertSentinel = runeConvertSource{}

// dkLoginCurrentRuneTypes resolves the Death Knight's CURRENT rune layout at login:
// {blood, blood, unholy, unholy, frost, frost} adjusted by learned
// SPELL_AURA_CONVERT_RUNE passives (Blood of the North / Reaping /
// Death Rune Mastery). C++ keeps base runes fixed (SetBaseRune runs only in
// Player::InitRunes, Player.cpp:25008) and converts the CURRENT runes when
// the passive auras apply (HandleAuraConvertRune, SpellAuraEffects.cpp:4847),
// so this feeds current[] only; base[] stays the fixed layout and a spent
// death rune reverts to its true base (RestoreBaseRune, Player.cpp:24904).
// The second return is the per-slot converting-aura source for each
// conversion — the AddRuneByAuraEffect record (Player.cpp:24887-24891) —
// without which a hit-spend's RestoreBaseRune purge could never reach the
// passive aura's whole-aura removal leg (Player.cpp:24934-24949).
// It runs on every player update build for the regen values and at init.
func (s *session) dkLoginCurrentRuneTypes() ([maxRunes]uint8, [maxRunes][]runeConvertSource) {
	runeTypes := [maxRunes]uint8{runeBlood, runeBlood, runeUnholy, runeUnholy, runeFrost, runeFrost}
	spells := append([]learnedSpell(nil), s.player.Spells...)
	sort.Slice(spells, func(i, j int) bool { return spells[i].ID < spells[j].ID })
	passiveSpells := make([]wotlk.Spell, 0)
	if s.server != nil && s.server.Data != nil {
		for _, learned := range spells {
			if !learned.Active || learned.Disabled {
				continue
			}
			spell, found, err := s.server.Data.Spell(learned.ID)
			if err != nil || !found || spell.Attributes&spellAttributePassive == 0 {
				continue
			}
			passiveSpells = append(passiveSpells, spell)
		}
	}
	return resolveDeathKnightRuneTypes(runeTypes, passiveSpells)
}

// initRunes initializes the rune state for a Death Knight at login.
// Player::InitRunes (Player.cpp:24995-25014): base runes are the fixed slot
// layout and never change afterwards (SetBaseRune has no other caller);
// SPELL_AURA_CONVERT_RUNE passives convert the CURRENT runes when their
// auras apply (HandleAuraConvertRune, SpellAuraEffects.cpp:4847-4875), which
// at login — all runes ready — is the dkLoginCurrentRuneTypes fold, with
// each conversion's source recorded in the slot's convert-aura set, as
// AddRuneByAuraEffect (Player.cpp:24887-24891) records it at apply time.
// A spent death rune therefore reverts to its true base on a hit
// (RestoreBaseRune, Player.cpp:24904-24922), instead of staying death forever.
func (s *session) initRunes() {
	if s.player == nil || s.player.Class != classDeathKnight {
		return
	}
	base := [maxRunes]uint8{runeBlood, runeBlood, runeUnholy, runeUnholy, runeFrost, runeFrost}
	current, sources := s.dkLoginCurrentRuneTypes()
	rs := &dkRuneState{base: base, current: current}
	for i := range rs.graceStartMs {
		rs.graceStartMs[i] = -1
		rs.convertAuras[i] = map[runeConvertSource]struct{}{runeConvertSentinel: {}}
		for _, src := range sources[i] {
			rs.convertAuras[i][src] = struct{}{}
		}
	}
	s.runes = rs
}

// runeGraceMs mirrors the m_runeGraceCooldown accumulation
// (Player.cpp:1334-1344): grace banks while the rune sits ready, capped at
// 2500ms. -1 is the C++ 0xFFFFFFFF no-window state (init / exit combat).
func (rs *dkRuneState) runeGraceMs(i int, nowMs int64) int64 {
	if rs == nil || i < 0 || i >= maxRunes || rs.graceStartMs[i] < 0 {
		return 0
	}
	grace := nowMs - rs.graceStartMs[i]
	if grace < 0 {
		return 0
	}
	if grace > 2500 {
		return 2500
	}
	return grace
}

// runeCooldownRemainingMs returns the remaining cooldown of a rune slot in
// milliseconds, mirroring Player::GetRuneCooldown (Player.h:2120).
func (rs *dkRuneState) runeCooldownRemainingMs(index int, nowMs int64) int64 {
	remaining := rs.cooldownEndMs[index] - nowMs
	if remaining < 0 {
		return 0
	}
	return remaining
}

// runeBaseCooldownMsForSlot mirrors Player::GetRuneBaseCooldown
// (Player.cpp:24840): RUNE_BASE_COOLDOWN reduced by live
// SPELL_AURA_MOD_POWER_REGEN_PERCENT (110) effects whose MiscValue is
// POWER_RUNE and whose MiscValueB names the slot's base rune type, in
// C++ uint32 arithmetic (cooldown * (100 - amount) / 100 per aura).
func (s *session) runeBaseCooldownMsForSlot(index int) int64 {
	cooldown := int64(runeBaseCooldownMs)
	if s == nil || s.player == nil || s.runes == nil || index < 0 || index >= maxRunes ||
		s.server == nil || s.server.Data == nil {
		return cooldown
	}
	base := int32(s.runes.base[index])
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for i, effect := range spell.Effects {
			if i >= len(aura.Amounts) || aura.EffectMask&(1<<uint(i)) == 0 {
				continue
			}
			if effect.Aura != spellAuraModPowerRegenPct || effect.MiscValue != powerRune || effect.MiscValueB != base {
				continue
			}
			cooldown = cooldown * (100 - int64(aura.Amounts[i])) / 100
		}
	}
	return cooldown
}

// updatePlayerRuneRegenValues mirrors Player::UpdateRuneRegen
// (StatSystem.cpp:937-956): PLAYER_RUNE_REGEN_1 + rune holds 1000 / cooldown,
// where cooldown is the base cooldown of the first slot whose base rune is
// that type. It runs on every player update build, so the C++ trigger
// (HandleModPowerRegen, SpellAuraEffects.cpp:3625-3628 — MOD_POWER_REGEN
// auras with misc POWER_RUNE applying/removing) needs no separate hook.
func (s *session) updatePlayerRuneRegenValues(values []uint32) {
	if s == nil || s.player == nil || s.player.Class != classDeathKnight || s.runes == nil {
		return
	}
	for runeType := 0; runeType < runeDeath; runeType++ {
		cooldown := int64(0)
		for i := 0; i < maxRunes; i++ {
			if int(s.runes.base[i]) == runeType {
				cooldown = s.runeBaseCooldownMsForSlot(i)
				break
			}
		}
		if cooldown <= 0 {
			continue
		}
		values[playerRuneRegenStart+runeType] = math.Float32bits(float32(1000.0 / float64(cooldown)))
	}
	// Player::InitRunes (Player.cpp:25013-25014) sets all four regen slots
	// to 0.1f, and UpdateRuneRegen (StatSystem.cpp:937-956) returns early
	// for RUNE_DEATH — no base slot is death, so its cooldown stays 0 —
	// leaving the death slot at its 0.1f init value permanently.
	values[playerRuneRegenStart+runeDeath] = math.Float32bits(0.1)
}

// checkRuneCost mirrors Spell::CheckRuneCost (Spell.cpp:4918-4954): it
// verifies the Death Knight has enough ready runes for the spell's
// SpellRuneCost entry. Returns false when the cast must fail with
// SPELL_FAILED_NO_POWER (85). Death runes act as wildcards; rune costs are
// satisfied from matching current-type runes first, exactly like C++.
func (s *session) checkRuneCost(spell wotlk.Spell, nowMs int64) bool {
	if spell.PowerType != powerRune || spell.RuneCostID == 0 {
		return true
	}
	if s.player == nil || s.player.Class != classDeathKnight {
		return true
	}
	if s.server == nil || s.server.Data == nil {
		return true
	}
	cost, found, err := s.server.Data.SpellRuneCost(spell.RuneCostID)
	if err != nil || !found {
		return true
	}
	// SpellRuneCost.dbc columns 1-3 are [0] Blood [1] Unholy [2] Frost
	// (DBCStructure.h:1591), matching the RuneType enum order 0,1,2.
	if cost.RuneCost[0] == 0 && cost.RuneCost[1] == 0 && cost.RuneCost[2] == 0 {
		return true
	}
	var runeCost [4]int32
	for i := 0; i < runeDeath; i++ {
		// Spell::CheckRuneCost (Spell.cpp:4928-4932): SPELLMOD_COST folds
		// per rune type through the mod owner (the player caster here).
		runeCost[i] = s.applySpellMod(spell, spellModCost, int32(cost.RuneCost[i]))
	}
	runeCost[runeDeath] = maxRunes // calculated later
	rs := s.runes
	if rs == nil {
		// No state yet (login still in flight): C++ runes start ready.
		return true
	}
	for i := 0; i < maxRunes; i++ {
		cur := rs.current[i]
		if rs.runeCooldownRemainingMs(i, nowMs) == 0 && runeCost[cur] > 0 {
			runeCost[cur]--
		}
	}
	for i := 0; i < runeDeath; i++ {
		if runeCost[i] > 0 {
			runeCost[runeDeath] += runeCost[i]
		}
	}
	return runeCost[runeDeath] <= maxRunes
}

// takeRunePower mirrors Spell::TakeRunePower (Spell.cpp:4956-5039): it
// spends the runes for a cast Death Knight spell, in C++ order:
// matching current-type runes first, then death runes whose base type
// matches a leftover cost, then any remaining death rune. Death runes
// revert to their base type on a hit (RestoreBaseRune) and keep the death
// type on a miss. On a hit the spell's RunicPower gain is granted.
// It returns the rune-ready mask from before the spend, mirroring the
// m_runesState = player->GetRunesState() capture at Spell.cpp:4966 (0 when
// the spend is skipped, since C++ captures the state only past the same
// early returns); Spell::SendSpellGo writes it as RuneData.Start.
func (s *session) takeRunePower(ctx context.Context, spell wotlk.Spell, didHit bool, nowMs int64) (uint8, []uint32) {
	if s.player == nil || s.player.Class != classDeathKnight {
		return 0, nil
	}
	if s.server == nil || s.server.Data == nil {
		return 0, nil
	}
	runeCostData, found, err := s.server.Data.SpellRuneCost(spell.RuneCostID)
	if err != nil || !found {
		return 0, nil
	}
	noRuneCost := runeCostData.RuneCost[0] == 0 && runeCostData.RuneCost[1] == 0 && runeCostData.RuneCost[2] == 0
	if noRuneCost && runeCostData.RunicPower == 0 {
		return 0, nil
	}
	if s.runes == nil {
		s.initRunes()
	}
	rs := s.runes
	if rs == nil {
		return 0, nil
	}
	maskBefore := s.runeReadyMask(nowMs)
	var removeAuras []uint32
	setRuneCooldown := func(i int) {
		cd := s.runeBaseCooldownMsForSlot(i)
		if !didHit {
			cd = runeMissCooldownMs
		}
		// Player::SetRuneCooldown grace arm (Player.cpp:24855-24869): a rune
		// spent in combat shaves the banked grace — up to 2.5s accumulated
		// while the rune sat ready — off the new cooldown, and the grace
		// window restarts when the rune becomes ready again. Out-of-combat
		// spends leave the window untouched (C++ arms it only inside
		// casted && IsInCombat). SetLastRuneGraceTimer stores the shave
		// uncapped by the cooldown (lessCd, min(2500, grace)); its reader
		// is the death-rune proc check (spell_dk.cpp:1096), unported.
		if s.player.UnitFlags&unitFlagInCombat != 0 {
			if rs.graceStartMs[i] >= 0 && cd > 0 {
				grace := rs.runeGraceMs(i, nowMs)
				rs.lastGraceMs[i] = grace
				if grace > cd {
					grace = cd
				}
				cd -= grace
			}
			rs.graceStartMs[i] = nowMs + cd
		}
		rs.cooldownEndMs[i] = nowMs + cd
	}
	var runeCost [4]int32
	for i := 0; i < runeDeath; i++ {
		// Spell::TakeRunePower (Spell.cpp:4971-4974): same SPELLMOD_COST
		// fold as the check arm — the spend mirrors the check's modded cost.
		runeCost[i] = s.applySpellMod(spell, spellModCost, int32(runeCostData.RuneCost[i]))
	}
	runeCost[runeDeath] = 0 // calculated later
	for i := 0; i < maxRunes; i++ {
		cur := rs.current[i]
		if rs.runeCooldownRemainingMs(i, nowMs) == 0 && runeCost[cur] > 0 {
			setRuneCooldown(i)
			rs.lastUsed = cur
			runeCost[cur]--
		}
	}
	// Find a death rune where the base rune matches the one we need.
	runeCost[runeDeath] = runeCost[runeBlood] + runeCost[runeUnholy] + runeCost[runeFrost]
	if runeCost[runeDeath] > 0 {
		for i := 0; i < maxRunes; i++ {
			cur := rs.current[i]
			base := rs.base[i]
			if rs.runeCooldownRemainingMs(i, nowMs) == 0 && cur == runeDeath && runeCost[base] > 0 {
				setRuneCooldown(i)
				rs.lastUsed = cur
				runeCost[base]--
				runeCost[cur]--
				if didHit {
					removeAuras = append(removeAuras, s.restoreBaseRune(i)...)
				}
				if runeCost[runeDeath] == 0 {
					break
				}
			}
		}
	}
	// Grab any death rune for whatever cost is left.
	if runeCost[runeDeath] > 0 {
		for i := 0; i < maxRunes; i++ {
			cur := rs.current[i]
			if rs.runeCooldownRemainingMs(i, nowMs) == 0 && cur == runeDeath {
				setRuneCooldown(i)
				rs.lastUsed = cur
				runeCost[cur]--
				if didHit {
					removeAuras = append(removeAuras, s.restoreBaseRune(i)...)
				}
				if runeCost[runeDeath] == 0 {
					break
				}
			}
		}
	}
	// Runic power is only gained on a hit; RATE_POWER_RUNICPOWER_INCOME
	// defaults to 1.0 in C++ and Go has no rate config (noted gap).
	if didHit && runeCostData.RunicPower > 0 {
		s.adjustSpellPower(ctx, s.playerGUID, powerRunicPower, int64(runeCostData.RunicPower))
	}
	return maskBefore, removeAuras
}

// runeReadyMask mirrors Player::GetRunesState (Player.h:2117): bit i is set
// when rune slot i has no cooldown remaining.
func (s *session) runeReadyMask(nowMs int64) uint8 {
	if s == nil || s.runes == nil {
		return 0
	}
	var mask uint8
	for i := 0; i < maxRunes; i++ {
		if s.runes.runeCooldownRemainingMs(i, nowMs) == 0 {
			mask |= 1 << uint(i)
		}
	}
	return mask
}

// sendRuneCooldownUpdate mirrors the per-rune cooldown byte of
// Player::ResyncRunes (Player.cpp:24962): 255 means ready, 0 means a full
// base-cooldown remaining.
func (s *session) sendRuneCooldownUpdate() {
	if s.player == nil || s.player.Class != classDeathKnight || s.runes == nil {
		return
	}
	nowMs := time.Now().UnixMilli()
	buf := protocol.NewBuffer(16)
	buf.WriteU32(maxRunes)
	for i := 0; i < maxRunes; i++ {
		buf.WriteU8(s.runes.current[i])
		remaining := s.runes.runeCooldownRemainingMs(i, nowMs)
		buf.WriteU8(uint8(255) - uint8(remaining*255/runeBaseCooldownMs))
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_RESYNC_RUNES), buf.Bytes(), true)
}

// setRuneConvertAura mirrors Player::SetRuneConvertAura
// (Player.cpp:24877): record that src converts this slot.
func (rs *dkRuneState) setRuneConvertAura(index int, src runeConvertSource) {
	if rs == nil || index < 0 || index >= maxRunes {
		return
	}
	if rs.convertAuras[index] == nil {
		rs.convertAuras[index] = make(map[runeConvertSource]struct{})
	}
	rs.convertAuras[index][src] = struct{}{}
}

// removeRuneConvertAura mirrors Player::RemoveRuneConvertAura
// (Player.cpp:24882): forget that src converts this slot.
func (rs *dkRuneState) removeRuneConvertAura(index int, src runeConvertSource) {
	if rs == nil || index < 0 || index >= maxRunes {
		return
	}
	delete(rs.convertAuras[index], src)
}

// sendConvertRune mirrors Player::ConvertRune's packet leg
// (Player.cpp:24952-24960): SMSG_CONVERT_RUNE, 2 bytes (index, newType).
func (s *session) sendConvertRune(index, newType uint8) {
	if s.player == nil || s.player.Class != classDeathKnight {
		return
	}
	buf := protocol.NewBuffer(2)
	buf.WriteU8(index)
	buf.WriteU8(newType)
	_ = s.write(uint16(protocol.OpcodeSMSG_CONVERT_RUNE), buf.Bytes(), true)
}

// restoreBaseRune mirrors Player::RestoreBaseRune (Player.cpp:24904-24950).
// It purges the spent slot's convert-aura set (the nil sentinel, and passive
// auras — passive SPELL_AURA_CONVERT_RUNE ones go to the removal list),
// keeps the rune converted while a non-passive converter remains, else
// reverts it to its base type. Whole-aura removal is deferred to the caller
// (returned spellIDs): the removal leg re-enters the convert-aura machinery
// and must run outside the spend loops.
func (s *session) restoreBaseRune(index int) []uint32 {
	if s == nil || s.runes == nil || index < 0 || index >= maxRunes {
		return nil
	}
	rs := s.runes
	var removeList []runeConvertSource
	for src := range rs.convertAuras[index] {
		if src == runeConvertSentinel {
			delete(rs.convertAuras[index], src)
			continue
		}
		if s.server == nil || s.server.Data == nil {
			continue
		}
		spell, found, err := s.server.Data.Spell(src.spellID)
		if err != nil || !found || spell.Attributes&spellAttributePassive == 0 {
			continue
		}
		delete(rs.convertAuras[index], src)
		if src.effect < len(spell.Effects) && spell.Effects[src.effect].Aura == spellAuraConvertRune {
			removeList = append(removeList, src)
		}
	}
	if len(rs.convertAuras[index]) > 0 {
		return nil
	}
	rs.current[index] = rs.base[index]
	s.sendConvertRune(uint8(index), rs.base[index])
	var removeAuras []uint32
	for _, src := range removeList {
		convertsOther := false
		for i := 0; i < maxRunes; i++ {
			if _, ok := rs.convertAuras[i][src]; ok {
				convertsOther = true
				break
			}
		}
		if !convertsOther {
			removeAuras = append(removeAuras, src.spellID)
		}
	}
	return removeAuras
}

// handleEffectActivateRune mirrors Spell::EffectActivateRune
// (SpellEffects.cpp:5318-5360): on a Death Knight caster, runes of the
// effect's MiscValue type with a cooldown remaining have their cooldowns
// zeroed (damage of them, 1 when damage is 0); then the Empower Rune
// Weapon sweep zeros the cooldowns on every frost-base rune, running once
// for effIndex 0. Player::SetRuneCooldown always calls ResyncRunes
// (Player.cpp:24855-24881), so the rune bytes are pushed after any change.
// C++ runs this at SPELL_EFFECT_HANDLE_LAUNCH; Go has no launch-phase
// dispatch, so the caster arm runs once per cast.
func (s *session) handleEffectActivateRune(spell wotlk.Spell, eff wotlk.SpellEffect, effectIndex int) {
	if s == nil || s.player == nil || s.player.Class != classDeathKnight || s.runes == nil {
		return // SpellEffects.cpp:5323-5328: TYPEID_PLAYER + CLASS_DEATH_KNIGHT gates
	}
	nowMs := time.Now().UnixMilli()
	rs := s.runes
	count := eff.CalcValueForLevel(spell, uint32(s.player.Level))
	if count == 0 {
		count = 1
	}
	changed := false
	runeType := uint8(eff.MiscValue)
	for j := 0; j < maxRunes && count > 0; j++ {
		// SpellEffects.cpp:5340-5345: rune on cooldown and of the
		// MiscValue current type -> SetRuneCooldown(j, 0).
		if rs.runeCooldownRemainingMs(j, nowMs) > 0 && rs.current[j] == runeType {
			rs.cooldownEndMs[j] = 0
			// The rune became ready now: a grace window banked from the
			// spend-time ready estimate restarts here — C++'s timer resumes
			// accumulating once the rune is actually ready.
			if rs.graceStartMs[j] > nowMs {
				rs.graceStartMs[j] = nowMs
			}
			count--
			changed = true
		}
	}
	// SpellEffects.cpp:5348-5359: Empower Rune Weapon frost-base sweep,
	// once per cast ("Need to do this just once").
	if spell.ID == spellEmpowerRuneWeapon && effectIndex == 0 {
		for i := 0; i < maxRunes; i++ {
			if rs.runeCooldownRemainingMs(i, nowMs) > 0 && rs.base[i] == runeFrost {
				rs.cooldownEndMs[i] = 0
				if rs.graceStartMs[i] > nowMs {
					rs.graceStartMs[i] = nowMs
				}
				changed = true
			}
		}
	}
	if changed {
		s.sendRuneCooldownUpdate()
	}
}

// bloodTapHandleEffect mirrors spell_dk_blood_tap_SpellScript::HandleEffect
// (spell_dk.cpp:3149-3191): the OnEffectLaunch arm of EFFECT_0
// (SPELL_EFFECT_ACTIVATE_RUNE) with PreventHitDefaultEffect, so the generic
// EffectActivateRune leg never runs for this spell. It resets the blood-rune
// cooldown the script picks — the shorter-cooldown one when both are down,
// the down one when only one is — and records the rune the aura must
// convert to death: the reset rune when both blood slots currently share a
// type, else the blood rune among them. The C++ spell->SetRuneState snapshot
// has no Go twin: it only feeds SendSpellGo's RuneData.Start, and Go skips
// the rune-list block for spells carrying a CONVERT_RUNE aura (spells.go).
func (s *session) bloodTapHandleEffect() {
	if s == nil || s.player == nil || s.player.Class != classDeathKnight || s.runes == nil {
		return
	}
	nowMs := time.Now().UnixMilli()
	rs := s.runes
	cd0 := rs.runeCooldownRemainingMs(0, nowMs)
	cd1 := rs.runeCooldownRemainingMs(1, nowMs)
	var resetIndex uint8
	if cd1 == 0 {
		resetIndex = 0
	} else if cd0 == 0 || cd1 < cd0 {
		resetIndex = 1
	} else {
		resetIndex = 0
	}
	// Player::SetRuneCooldown(resetIndex, 0) (Player.cpp:24855): the rune
	// becomes ready; the grace window restarts like the generic
	// activate-rune arm's reset.
	rs.cooldownEndMs[resetIndex] = 0
	if rs.graceStartMs[resetIndex] > nowMs {
		rs.graceStartMs[resetIndex] = nowMs
	}
	if rs.current[0] == rs.current[1] {
		s.bloodTapRuneIndex = resetIndex
	} else if rs.current[0] == runeBlood {
		s.bloodTapRuneIndex = 0
	} else {
		s.bloodTapRuneIndex = 1
	}
	s.bloodTapRuneIndexSet = true
	s.sendRuneCooldownUpdate()
}

// bloodTapApplyConvertRune mirrors spell_dk_blood_tap_AuraScript::HandleApply
// (spell_dk.cpp:3113-3126): the OnEffectApply arm of EFFECT_1
// (SPELL_AURA_CONVERT_RUNE) with PreventDefaultAction, so the generic
// convert-rune leg never runs for this spell. It converts exactly the slot
// the launch arm picked to a death rune (Player::AddRuneByAuraEffect,
// Player.cpp:24887-24891 — no cooldown check, unlike the generic leg's
// ready-only first-fit). The remove leg is the generic
// removeConvertRuneAura: the converted slot's base is blood and its current
// is death, so it reverts when no other blood→death source remains.
func (s *session) bloodTapApplyConvertRune(index uint8) {
	if s == nil || s.player == nil || s.player.Class != classDeathKnight || s.runes == nil {
		return
	}
	if index >= maxRunes {
		return
	}
	// Player::AddRuneByAuraEffect (Player.cpp:24887-24891): record the
	// converting aura (EFFECT_1, SPELL_AURA_CONVERT_RUNE) before converting.
	s.runes.setRuneConvertAura(int(index), runeConvertSource{spellID: spellBloodTap, effect: 1})
	s.runes.current[index] = runeDeath
	s.sendConvertRune(index, runeDeath)
	s.sendRuneCooldownUpdate()
}

// applyConvertRuneAura mirrors AuraEffect::HandleAuraConvertRune's apply leg
// (SpellAuraEffects.cpp:4847-4875) through Player::AddRuneByAuraEffect
// (Player.cpp:24887-24891): up to amount runes whose CURRENT type is the
// effect's MiscValue and which are not on cooldown convert to MiscValueB,
// each recorded in the slot's convert-aura set before converting. The
// DK-class gate mirrors the ToPlayer/CLASS_DEATH_KNIGHT checks. Each
// conversion sends SMSG_CONVERT_RUNE (Player::ConvertRune,
// Player.cpp:24952); the ResyncRunes push below carries the same
// current-type state again, as before.
func (s *session) applyConvertRuneAura(spellID uint32, effectIndex int, eff wotlk.SpellEffect, amount uint32) {
	if s == nil || s.player == nil || s.player.Class != classDeathKnight || s.runes == nil {
		return
	}
	nowMs := time.Now().UnixMilli()
	rs := s.runes
	remaining := amount
	from, to := uint8(eff.MiscValue), uint8(eff.MiscValueB)
	changed := false
	src := runeConvertSource{spellID: spellID, effect: effectIndex}
	for i := 0; i < maxRunes && remaining > 0; i++ {
		if rs.current[i] != from || rs.runeCooldownRemainingMs(i, nowMs) > 0 {
			continue
		}
		rs.setRuneConvertAura(i, src)
		rs.current[i] = to
		s.sendConvertRune(uint8(i), to)
		remaining--
		changed = true
	}
	if changed {
		s.sendRuneCooldownUpdate()
	}
}

// removeConvertRuneAura mirrors Player::RemoveRunesByAuraEffect
// (Player.cpp:24893-24901): the aura's effect is erased from every slot's
// convert-aura set, and a slot whose set is now empty reverts to its base
// type. The per-slot set emptiness is the revert condition — not a global
// same-(from,to) scan — so a second converter on another slot does not
// block this slot's revert, and a slot still holding the InitRunes sentinel
// does not revert until its first hit-spend purges it.
func (s *session) removeConvertRuneAura(spellID uint32) {
	if s == nil || s.player == nil || s.player.Class != classDeathKnight || s.runes == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	rs := s.runes
	changed := false
	for effIndex, eff := range spell.Effects {
		if eff.Aura != spellAuraConvertRune {
			continue
		}
		src := runeConvertSource{spellID: spellID, effect: effIndex}
		for i := 0; i < maxRunes; i++ {
			rs.removeRuneConvertAura(i, src)
			if len(rs.convertAuras[i]) == 0 {
				if rs.current[i] != rs.base[i] {
					rs.current[i] = rs.base[i]
					changed = true
				}
				s.sendConvertRune(uint8(i), rs.base[i])
			}
		}
	}
	if changed {
		s.sendRuneCooldownUpdate()
	}
}
