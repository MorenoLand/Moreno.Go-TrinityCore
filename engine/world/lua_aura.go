package world

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

// luaAuraRef is the live handle behind a Lua Aura object (AuraMethods.h).
// It re-resolves the record on every call instead of holding the
// *activeAura pointer: a removed aura reads as gone (nil/0/-1) and its
// writes no-op, matching Eluna's Invalidate-on-Remove without a
// dedicated invalidation flag. The player side reads the session's
// activeAuras unlocked, the HasAura bridge precedent in lua_player.go
// (s.auras reads are likewise unlocked from Lua); the creature side
// takes auraMu, the lua_creature_events.go HasAura/GetStackAmount
// precedent. GetAura only ever builds this ref from an engine record
// (session.activeAuras / server.activeCreatureAuras): presence-only
// auras — the Lua AddAura sets (player s.auras, creature creatureAuras)
// — carry no record and GetAura returns nil for them, the same class
// as the creature unit-level GetDuration/GetStackAmount 0-reads.
type luaAuraRef struct {
	server      *Server
	spellID     uint32
	player      *session
	creatureKey creatureAuraKey
	mapID       uint32
	instanceID  uint32
	// snapshot is the removed record the OnRemove hook hands out: the
	// aura is already erased from the live maps when the hook fires, so
	// resolve() returns this instead of a nil lookup and the handler
	// still reads the removed aura's last values (caster, amounts,
	// tick count). Only the remove hook sets it; writes through it land
	// on the detached record and are inert.
	snapshot *activeAura
	// pending is the not-yet-applied record the OnCheckAreaTarget hook
	// hands out: the aura has no live record on the candidate target
	// (that is what the hook is deciding), so resolve() returns this
	// instead of a live lookup — a live lookup would find a same-spell
	// aura from another caster and report the wrong caster. Only the
	// check hook sets it; GetCasterGUID/GetCaster read the incoming
	// caster, amount/duration reads are 0, and GetOwner reads nil
	// (the C++ owner is the dynobj).
	pending *activeAura
	// removeMode is the AuraRemoveMode (SpellAuraDefines.h:61-69) the
	// aura was removed with, carried so the OnRemove hook can gate on
	// it like GetTargetApplication()->GetRemoveMode(). Only the remove
	// hook sets it; apply/periodic refs read 0 (AURA_REMOVE_NONE), the
	// C++ AuraApplication default outside a removal.
	removeMode auraRemoveMode
}

func (r *luaAuraRef) resolve() *activeAura {
	if r == nil {
		return nil
	}
	if r.pending != nil {
		return r.pending
	}
	if r.snapshot != nil {
		return r.snapshot
	}
	if r.player != nil {
		return r.player.activeAuras[r.spellID]
	}
	if r.server == nil {
		return nil
	}
	r.server.auraMu.Lock()
	defer r.server.auraMu.Unlock()
	return r.server.activeCreatureAuras[r.creatureKey][r.spellID]
}

// auraRemainingMs is the live remaining duration in ms, the
// lua_creature_events.go GetDuration pattern (RemainingMs at last
// refresh minus elapsed since DurationUpdatedAt). Permanent auras
// (DurationMs 0, no expiry timer) read -1, the SpellInfo::GetDuration
// infinite convention the lua_spell.go GetDuration leg already uses,
// not the unit-level GetDuration 0-read.
func auraRemainingMs(aura *activeAura) int32 {
	if aura == nil {
		return 0
	}
	if aura.DurationMs == 0 {
		return -1
	}
	remaining := int64(aura.RemainingMs)
	if !aura.DurationUpdatedAt.IsZero() {
		if elapsed := time.Since(aura.DurationUpdatedAt).Milliseconds(); elapsed > 0 {
			remaining -= elapsed
		}
	}
	if remaining < 0 {
		remaining = 0
	}
	return int32(remaining)
}

// rearmAuraTimer stops the record's expiry timer and arms a fresh one
// for durationMs, following each side's own apply convention: the
// player load/apply legs arm only for 0 < duration < 18000000
// (player_auras.go load, applyAuraFromCaster) and the creature
// armExpiry leg arms only under the same cap (boss_ai.go). The
// player callback is expirePlayerAura (the load-path timed expiry,
// with its final-aligned-tick leg); the creature callback is
// removeCreatureAuraWithMode with auraRemoveByExpire, the armExpiry
// twin exactly. A duration of 0 stops the timer and zeroes the
// remaining: Go has no Aura::Update sweep to expire it on the next
// tick, so a 0-duration record lingers until removed, documented
// rather than papered over with a synchronous remove (C++ SetDuration
// does not remove synchronously either).
func (r *luaAuraRef) rearmAuraTimer(aura *activeAura, durationMs uint32) {
	if aura == nil {
		return
	}
	if aura.Timer != nil {
		aura.Timer.Stop()
		aura.Timer = nil
	}
	if durationMs == 0 || durationMs >= 18000000 {
		return
	}
	if r.player != nil {
		spellID := r.spellID
		owner := r.player
		aura.Timer = time.AfterFunc(time.Duration(durationMs)*time.Millisecond, func() {
			owner.expirePlayerAura(spellID)
		})
		return
	}
	if r.server != nil {
		key := r.creatureKey
		spellID := r.spellID
		aura.Timer = time.AfterFunc(time.Duration(durationMs)*time.Millisecond, func() {
			r.server.removeCreatureAuraWithMode(key, spellID, auraRemoveByExpire)
		})
	}
}

func (r *luaAuraRef) casterLevel(aura *activeAura) uint32 {
	if aura == nil {
		return 0
	}
	if r.server != nil && aura.CasterGUID != 0 {
		if obj := r.server.luaUnitObjectForGUID(r.mapID, r.instanceID, aura.CasterGUID); obj != nil {
			if unit, ok := obj.(*scripting.Object); ok && unit != nil {
				if level, ok := unit.Fields["Level"]; ok {
					switch level := level.(type) {
					case uint32:
						return level
					case uint8:
						return uint32(level)
					}
				}
			}
		}
	}
	// The C++ leg (Aura::GetCaster()->GetLevel()) has no fallback for
	// an unresolvable caster; Go falls back to the record's stored
	// caster level (Aura::_casterInfo.Level, SpellAuras.cpp:445-451)
	// rather than returning 0 for an offline caster's aura.
	return uint32(aura.StoredCasterLevel)
}

func (r *luaAuraRef) ownerObject() any {
	if r == nil {
		return nil
	}
	if r.player != nil {
		return r.player.luaPlayer()
	}
	if r.server == nil {
		return nil
	}
	if motion := r.server.findCreatureMotion(r.mapID, r.instanceID, r.creatureKey.GUID); motion != nil {
		return r.server.luaMotionCreature(motion)
	}
	return nil
}

// auraRemoveModeArg parses the optional remove-mode arg (the Remove
// method's 0-5 validation, SpellAuraDefines.h:61-69 twin), defaulting
// to auraRemoveByDefault, the C++ DropCharge/ModCharges default
// (SpellAuras.h:158-159).
func auraRemoveModeArg(args []any, index int) (auraRemoveMode, error) {
	mode := auraRemoveByDefault
	if len(args) > index && args[index] != nil {
		v, err := luaInt64Arg(args, index)
		if err != nil {
			return mode, err
		}
		if v < 0 || v > 5 {
			return mode, fmt.Errorf("invalid aura remove mode")
		}
		mode = auraRemoveMode(v)
	}
	return mode, nil
}

// modAuraCharges is Aura::ModCharges (SpellAuras.cpp:964-985): adds
// num to the live charge count and reports whether the aura was
// removed. No-op (false) when the aura uses no charges: Go carries no
// m_isUsingCharges flag, so "using charges" is the DBC max
// (calcAuraMaxCharges, the CalcMaxCharges twin) above zero, or a live
// RemainingCharges above zero (a record loaded with saved charges
// while the DBC is unloaded). A positive num clamps at the max (the
// DBC max when known, else the live count — charges never grow
// without DBC data); a count at or below zero removes the aura with
// the given mode and reports true. The creature side mutates under
// auraMu and removes after unlocking (the remove funnel takes auraMu
// itself); the player side is unlocked from Lua (the file-header
// precedent).
func (r *luaAuraRef) modAuraCharges(num int32, mode auraRemoveMode) bool {
	if r == nil {
		return false
	}
	maxCharges := uint8(0)
	if r.server != nil && r.server.Data != nil {
		if sp, found, err := r.server.Data.Spell(r.spellID); err == nil && found {
			if aura := r.resolve(); aura != nil {
				maxCharges = r.server.calcAuraMaxCharges(sp, r.mapID, r.instanceID, aura.CasterGUID)
			}
		}
	}
	if r.server != nil && r.player == nil {
		r.server.auraMu.Lock()
		aura := r.server.activeCreatureAuras[r.creatureKey][r.spellID]
		if aura == nil {
			r.server.auraMu.Unlock()
			return false
		}
		max := maxCharges
		if max == 0 {
			max = aura.RemainingCharges
		}
		if max == 0 {
			r.server.auraMu.Unlock()
			return false
		}
		charges := int32(aura.RemainingCharges) + num
		if num > 0 && charges > int32(max) {
			charges = int32(max)
		}
		if charges <= 0 {
			r.server.auraMu.Unlock()
			r.server.removeCreatureAuraWithMode(r.creatureKey, r.spellID, mode)
			return true
		}
		aura.RemainingCharges = uint8(charges)
		r.server.auraMu.Unlock()
		return false
	}
	aura := r.resolve()
	if aura == nil {
		return false
	}
	max := maxCharges
	if max == 0 {
		max = aura.RemainingCharges
	}
	if max == 0 {
		return false
	}
	charges := int32(aura.RemainingCharges) + num
	if num > 0 && charges > int32(max) {
		charges = int32(max)
	}
	if charges <= 0 {
		if r.player != nil {
			r.player.removeAuraWithMode(r.spellID, mode)
		} else if r.server != nil {
			r.server.removeCreatureAuraWithMode(r.creatureKey, r.spellID, mode)
		}
		return true
	}
	aura.RemainingCharges = uint8(charges)
	return false
}

// luaAuraObject builds the Eluna Aura object (AuraMethods.h, all 12
// methods) plus the AuraEffect periodic reads the RegisterAuraEvent
// hook needs: GetTickNumber/GetTotalTicks/GetAmount are C++
// AuraEffect methods (SpellAuraEffects.h:79-80, SpellAuraEffects.cpp:
// 525-550), surfaced on the Aura object because the hook fires once
// per aura tick and Go holds one TickCount/Amounts record per aura
// (all periodic effects of one aura tick in the same Update pass, so
// the per-effect counters agree). SetDuration/SetMaxDuration/
// SetStackAmount/Remove are the live mutations: SetDuration rewrites the remaining + re-arms the
// expiry timer (a field-only write would leave the old timer firing
// at the old deadline); SetMaxDuration rewrites DurationMs only, so
// a later refresh picks the new max up, exactly as Eluna documents;
// SetStackAmount writes the live stack counter (StackCount; the wire
// read is auraWireStackCount, since a DBC StackAmount of 0 means the
// count rides RemainingCharges) and rescales amounts via
// rescaleAuraAmountsByStack (SpellAuras.cpp:1008), refreshing the
// duration when the new count reaches or exceeds the old one, per
// Eluna's SetStackAmount doc; Remove runs the side's plain remove
// funnel (removeAura / removeCreatureAura, both auraRemoveByDefault,
// the Aura::Remove() default), so linked-aura and stat-fold remove
// arms run exactly as for Unit::RemoveAura. GetCharges/SetCharges/
// ModCharges/DropCharge are Aura::GetCharges/SetCharges/ModCharges/
// DropCharge (SpellAuras.h:154-159, SpellAuras.cpp:941-985) on the
// live RemainingCharges counter; GetScriptValue/SetScriptValue are the
// per-aura script store (the AuraScript member-variable twin).
// calcSpellDamageForBase is the shared WorldObject::CalculateSpellDamage
// (Object.cpp:2271-2274) twin: SpellEffectInfo::CalcValue via
// CalcValueForBase (store.go), with the unknown-spell identity fallback
// (no DBC row means no DieSides or level leg, so CalcValue is the base
// points). The spell-mod/combo folds of the C++ tail are omitted, the
// same approximation dispel.go uses.
func calcSpellDamageForBase(server *Server, spellID uint32, index int, baseAmount int32, casterLevel uint32, comboPoints uint8, modOwner *session) int32 {
	if server == nil || server.Data == nil || index < 0 {
		return baseAmount
	}
	sp, found, err := server.Data.Spell(spellID)
	if err != nil || !found || index >= len(sp.Effects) {
		return baseAmount
	}
	value := float64(sp.Effects[index].CalcValueForBase(sp, baseAmount, casterLevel))
	if comboPoints > 0 && sp.Effects[index].PointsPerCombo != 0 {
		value += float64(comboPoints) * float64(sp.Effects[index].PointsPerCombo)
	}
	if modOwner != nil {
		value = modOwner.applyEffectModifiers(sp, index, value)
	}
	return int32(value)
}

func (r *luaAuraRef) luaAuraObject() *scripting.Object {
	if r == nil {
		return nil
	}
	spellID := r.spellID
	methods := map[string]scripting.ObjectMethod{}
	methods["GetObjectType"] = luaNoArgs(func() any { return "Aura" })
	methods["GetAuraId"] = luaNoArgs(func() any { return spellID })
	methods["GetCasterGUID"] = luaNoArgs(func() any {
		if aura := r.resolve(); aura != nil {
			return aura.CasterGUID
		}
		return uint64(0)
	})
	methods["GetCaster"] = luaNoArgs(func() any {
		aura := r.resolve()
		if aura == nil || aura.CasterGUID == 0 || r.server == nil {
			return nil
		}
		return r.server.luaUnitObjectForGUID(r.mapID, r.instanceID, aura.CasterGUID)
	})
	methods["GetCasterLevel"] = luaNoArgs(func() any { return r.casterLevel(r.resolve()) })
	methods["GetDuration"] = luaNoArgs(func() any { return auraRemainingMs(r.resolve()) })
	methods["GetMaxDuration"] = luaNoArgs(func() any {
		aura := r.resolve()
		if aura == nil {
			return int32(0)
		}
		if aura.DurationMs == 0 {
			return int32(-1)
		}
		return int32(aura.DurationMs)
	})
	// GetSpellMaxDuration([spellID]) is SpellInfo::GetMaxDuration
	// (SpellInfo.cpp:3084-3089): the MaxDuration column of
	// SpellDuration.dbc for the given spell, no per-level scaling.
	// Reads the loaded Spell.dbc record for the given spell, not
	// this aura's spell. An unknown spell (no Spell.dbc) reads 0, the
	// GetTriggerSpell convention. Default this aura's spell. Backs
	// the Cut to the Chase (51664) refresh arm
	// (spell_rogue.cpp:196-233), which reads the spell-info max, not
	// the live aura's DurationMs, and the Infusion of Light (53569)
	// HoT divisor leg (spell_paladin.cpp:1379-1382), which reads the
	// Flash of Light proc HoT's (66922) max duration.
	methods["GetSpellMaxDuration"] = func(_ context.Context, args []any) ([]any, error) {
		targetSpell := spellID
		if len(args) > 0 && args[0] != nil {
			v, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			targetSpell = v
		}
		if r.server == nil || r.server.Data == nil {
			return []any{int32(0)}, nil
		}
		sp, found, err := r.server.Data.Spell(targetSpell)
		if err != nil || !found {
			return []any{int32(0)}, nil
		}
		maxDur, ok, err := r.server.Data.SpellMaxDuration(sp.DurationIndex)
		if err != nil || !ok {
			return []any{int32(0)}, nil
		}
		return []any{int32(maxDur)}, nil
	}
	methods["GetStackAmount"] = luaNoArgs(func() any { return uint32(auraWireStackCount(r.resolve())) })
	// GetTickNumber is AuraEffect::GetTickNumber (SpellAuraEffects.h),
	// the _ticksDone counter: both periodic-tick executors increment
	// TickCount before the hook fires (spells.go), so the first tick
	// already reads 1, like C++ (SpellAuraEffects.cpp:827-830). A
	// removed aura reads 0.
	methods["GetTickNumber"] = luaNoArgs(func() any {
		if aura := r.resolve(); aura != nil {
			return aura.TickCount
		}
		return uint32(0)
	})
	// GetRemoveMode is AuraApplication::GetRemoveMode
	// (SpellAuras.h): the AuraRemoveMode the aura was removed with
	// (SpellAuraDefines.h:61-69: NONE 0, DEFAULT 1, CANCEL 2,
	// ENEMY_SPELL 3, EXPIRE 4, DEATH 5 — the Go auraRemoveMode iota
	// in spells.go carries the same values in the same order, so the
	// read is a plain int cast, not a translation table). Only the
	// OnRemove hook's snapshot carries a real mode; apply/periodic
	// refs read 0.
	methods["GetRemoveMode"] = luaNoArgs(func() any { return int(r.removeMode) })
	// GetTotalTicks is AuraEffect::GetTotalTicks
	// (SpellAuraEffects.cpp:540-550): 0 when the aura has no amplitude
	// or is permanent, else maxDuration/amplitude, +1 when the spell
	// carries SPELL_ATTR5_START_PERIODIC_AT_APPLY. An unknown spell
	// record reads the +1 leg as 0 rather than failing the call.
	methods["GetTotalTicks"] = luaNoArgs(func() any {
		aura := r.resolve()
		if aura == nil || aura.PeriodMs == 0 || aura.DurationMs == 0 {
			return uint32(0)
		}
		total := aura.DurationMs / aura.PeriodMs
		if r.server != nil && r.server.Data != nil {
			if sp, found, err := r.server.Data.Spell(spellID); err == nil && found {
				if sp.AttributesEx5&spellAttr5StartPeriodicAtApply != 0 {
					total++
				}
			}
		}
		return total
	})
	// GetSpellFamilyName is SpellInfo::SpellFamilyName for the aura's spell
	// (SharedDefines.h SpellFamilyNames; 0 when the spell record is
	// unknown). Backs the Gift of Naaru CalcAmount leg
	// (spell_generic.cpp:1814-1853), which keys the heal formula on the
	// casting spell's family.
	methods["GetSpellFamilyName"] = luaNoArgs(func() any {
		if r.server == nil || r.server.Data == nil {
			return uint32(0)
		}
		if sp, found, err := r.server.Data.Spell(spellID); err == nil && found {
			return sp.SpellFamilyName
		}
		return uint32(0)
	})
	// GetSchoolMask is SpellInfo::GetSchoolMask for the aura's spell: the
	// school mask the aura was applied with, 0 when the record is gone.
	// Backs the same Gift of Naaru leg, which prices
	// SpellBaseDamageBonusDone on the spell's school.
	methods["GetSchoolMask"] = luaNoArgs(func() any {
		aura := r.resolve()
		if aura == nil {
			return uint32(0)
		}
		return aura.SchoolMask
	})
	// GetAmount([effectIndex]) is AuraEffect::GetAmount: the live
	// effect amount (Amounts, rescaled by stack), defaulting to effect
	// 0. An out-of-range index or a removed aura reads 0.
	methods["GetAmount"] = func(_ context.Context, args []any) ([]any, error) {
		index := 0
		if len(args) > 0 && args[0] != nil {
			v, err := luaInt64Arg(args, 0)
			if err != nil {
				return nil, err
			}
			index = int(v)
		}
		aura := r.resolve()
		if aura == nil || index < 0 || index >= len(aura.Amounts) {
			return []any{int32(0)}, nil
		}
		return []any{aura.Amounts[index]}, nil
	}
	// GetBaseAmount([effectIndex]) is AuraEffect::GetBaseAmount: the
	// stored base amount (BaseAmounts, the CalcValue input at apply
	// time), defaulting to effect 0. An out-of-range index or a
	// removed aura reads 0, the GetAmount convention. Backs the
	// sniper-training countdown (spell_hunter.cpp:1374-1375, 1391,
	// 1401), which re-derives the amount from the base each tick via
	// CalculateSpellDamage.
	methods["GetBaseAmount"] = func(_ context.Context, args []any) ([]any, error) {
		index := 0
		if len(args) > 0 && args[0] != nil {
			v, err := luaInt64Arg(args, 0)
			if err != nil {
				return nil, err
			}
			index = int(v)
		}
		aura := r.resolve()
		if aura == nil || index < 0 || index >= len(aura.BaseAmounts) {
			return []any{int32(0)}, nil
		}
		return []any{aura.BaseAmounts[index]}, nil
	}
	// GetTriggerSpell([effectIndex]) is SpellInfo::Effects[eff].
	// TriggerSpell (SpellInfo.h, the DBC trigger of a
	// PERIODIC_TRIGGER_SPELL effect): the spell id the Go default
	// case 23/227 cast would fire. Reads the loaded Spell.dbc record
	// for this aura's spell; an unknown spell, an out-of-range
	// index, or a removed aura reads 0, so a Lua port that casts
	// only when the id is nonzero never fires a bogus 0-id cast.
	// Default effect 0, the C++ GetEffIndex() twin for the
	// single-effect auras this bridge serves.
	methods["GetTriggerSpell"] = func(_ context.Context, args []any) ([]any, error) {
		index := 0
		if len(args) > 0 && args[0] != nil {
			v, err := luaInt64Arg(args, 0)
			if err != nil {
				return nil, err
			}
			index = int(v)
		}
		if r.server == nil || r.server.Data == nil || index < 0 {
			return []any{uint32(0)}, nil
		}
		sp, found, err := r.server.Data.Spell(spellID)
		if err != nil || !found || index >= len(sp.Effects) {
			return []any{uint32(0)}, nil
		}
		return []any{sp.Effects[index].TriggerSpell}, nil
	}
	// GetSpellEffectCalcValue(spellID[, effectIndex]) is
	// SpellInfo::Effects[eff].CalcValue() (SpellInfo.cpp:402-440,
	// the no-caster overload): the DBC base points plus the DieSides
	// roll, with no level scaling (caster is null, so
	// RealPointsPerLevel never applies). Reads the loaded Spell.dbc
	// record for the given spell, not this aura's spell, so a handler
	// can price another spell's effect — the blood-queen pact
	// damage leg (boss_blood_queen_lana_thel.cpp:740-741). An unknown
	// spell, a missing id, or an out-of-range index reads 0, the
	// GetTriggerSpell convention, so a port that casts only on a
	// nonzero value never fires a bogus 0-id cast.
	methods["GetSpellEffectCalcValue"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{int32(0)}, nil
		}
		targetSpell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		index := 0
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			index = int(v)
		}
		if r.server == nil || r.server.Data == nil || index < 0 {
			return []any{int32(0)}, nil
		}
		sp, found, err := r.server.Data.Spell(targetSpell)
		if err != nil || !found || index >= len(sp.Effects) {
			return []any{int32(0)}, nil
		}
		return []any{sp.Effects[index].CalcValue()}, nil
	}
	// CalculateSpellDamage([effectIndex[, baseAmount]]) is
	// WorldObject::CalculateSpellDamage (Object.cpp:2271-2274) for
	// this aura's own spell: SpellEffectInfo::CalcValue(caster,
	// &baseAmount) (SpellInfo.cpp:402-440) — the DBC base points plus
	// the RealPointsPerLevel level scaling and the DieSides roll, via
	// the CalcValueForBase twin (store.go). The base defaults to
	// GetBaseAmount(index) when omitted, the C++ caller's &baseAmount
	// shape. The caster level is the aura's live caster level, else
	// the stored apply-time level (casterLevel). An unknown spell, an
	// out-of-range index, or a removed aura returns the base amount:
	// with no DBC row there is no DieSides or level leg to apply, so
	// CalcValue is the identity on the base points. DELTA: the Go
	// twin omits the combo-point and ApplyEffectModifiers (spell-mod)
	// folds of the C++ tail, the same approximation dispel.go uses.
	// Backs the sniper-training countdown
	// (spell_hunter.cpp:1375, 1392-1393, 1402-1403) and the demonic
	// empowerment voidwalker leg (spell_warlock.cpp:460).
	methods["CalculateSpellDamage"] = func(_ context.Context, args []any) ([]any, error) {
		index := 0
		if len(args) > 0 && args[0] != nil {
			v, err := luaInt64Arg(args, 0)
			if err != nil {
				return nil, err
			}
			index = int(v)
		}
		aura := r.resolve()
		if aura == nil || index < 0 || index >= len(aura.BaseAmounts) {
			return []any{int32(0)}, nil
		}
		baseAmount := aura.BaseAmounts[index]
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			baseAmount = int32(v)
		}
		if r.server == nil || r.server.Data == nil {
			return []any{baseAmount}, nil
		}
		var comboPoints uint8
		var modOwner *session
		if r.server != nil && aura.CasterGUID != 0 {
			if caster := r.server.findSessionByGUID(aura.CasterGUID); caster != nil && caster.player != nil {
				comboPoints = caster.sessionComboPoints(0)
				modOwner = caster
			} else if motion := r.server.findCreatureMotion(r.mapID, r.instanceID, aura.CasterGUID); motion != nil {
				if motion.comboPoints > 0 {
					comboPoints = uint8(motion.comboPoints)
				}
				modOwner = r.server.spellModOwnerSessionForMotion(motion)
			}
		}
		return []any{calcSpellDamageForBase(r.server, spellID, index, baseAmount, r.casterLevel(aura), comboPoints, modOwner)}, nil
	}
	// GetSpellStackAmount(spellID) is SpellInfo::StackAmount
	// (Spell.dbc field 49 = CumulativeAura, DBCStructure.h:1440):
	// the max stack count of the given spell. Reads the loaded
	// Spell.dbc record for the given spell, not this aura's spell.
	// An unknown spell reads 0, the GetTriggerSpell convention —
	// the choking-vines handler (spell_generic.cpp:968-974) gates
	// its wound cast on GetStackAmount() == StackAmount, so a 0
	// read never fires the cast. Default this aura's spell.
	methods["GetSpellStackAmount"] = func(_ context.Context, args []any) ([]any, error) {
		targetSpell := spellID
		if len(args) > 0 && args[0] != nil {
			v, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			targetSpell = v
		}
		if r.server == nil || r.server.Data == nil {
			return []any{uint32(0)}, nil
		}
		sp, found, err := r.server.Data.Spell(targetSpell)
		if err != nil || !found {
			return []any{uint32(0)}, nil
		}
		return []any{sp.StackAmount}, nil
	}
	// GetSpellMaxTicks(spellID) is SpellInfo::GetMaxTicks
	// (SpellInfo.cpp, duration/amplitude over the periodic effects):
	// the tick count of the given spell. Reads the loaded Spell.dbc
	// record for the given spell, not this aura's spell. An unknown
	// spell reads 0, the GetTriggerSpell convention — the
	// piercing-shots handler (spell_hunter.cpp:1091-1105) divides the
	// bleed by it, so a 0 read never fires the cast. Default this
	// aura's spell.
	methods["GetSpellMaxTicks"] = func(_ context.Context, args []any) ([]any, error) {
		targetSpell := spellID
		if len(args) > 0 && args[0] != nil {
			v, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			targetSpell = v
		}
		if r.server == nil || r.server.Data == nil {
			return []any{uint32(0)}, nil
		}
		sp, found, err := r.server.Data.Spell(targetSpell)
		if err != nil || !found {
			return []any{uint32(0)}, nil
		}
		return []any{r.server.serverSpellMaxTicks(sp)}, nil
	}
	// GetSpellManaCostPercentage(spellID) is the
	// SpellInfo::ManaCostPercentage read for the given spell: the
	// DBC ManaCostPct column. Reads the loaded Spell.dbc record
	// for the given spell, not this aura's spell. An unknown spell
	// reads 0, the GetSpellMaxTicks convention. Default this
	// aura's spell. Backs the thrill-of-the-hunt Explosive Shot
	// leg (spell_hunter.cpp:1541-1544).
	methods["GetSpellManaCostPercentage"] = func(_ context.Context, args []any) ([]any, error) {
		targetSpell := spellID
		if len(args) > 0 && args[0] != nil {
			v, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			targetSpell = v
		}
		if r.server == nil || r.server.Data == nil {
			return []any{uint32(0)}, nil
		}
		sp, found, err := r.server.Data.Spell(targetSpell)
		if err != nil || !found {
			return []any{uint32(0)}, nil
		}
		return []any{sp.ManaCostPct}, nil
	}
	// GetSpellWithRank(firstSpellID[, rank]) is sSpellMgr->GetSpellWithRank
	// (SpellMgr.cpp): the spell id of the given rank in
	// firstSpellID's chain, or 0 when the chain has no such rank. The
	// rank defaults to this aura's own spell rank (SpellInfo::GetRank via the
	// spell_ranks world table, spells.go spellRank) — the
	// improved-blizzard leg (spell_mage.cpp:484-488) casts the
	// rank-matched Chilled on the proc target; an explicit rank serves
	// arms keyed off another spell's rank, e.g. illumination
	// (spell_paladin.cpp:1164-1165) resolving the Holy Shock rank from
	// the proc event's heal spell rank. An unknown rank reads
	// 0, the GetTriggerSpell convention, so a port that casts only on
	// a nonzero id never fires a bogus 0-id cast.
	methods["GetSpellWithRank"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{uint32(0)}, nil
		}
		firstSpell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if r.server == nil {
			return []any{uint32(0)}, nil
		}
		rank := r.server.spellRank(spellID)
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if v > 0 {
				rank = uint8(v)
			}
		}
		return []any{r.server.spellWithRank(firstSpell, rank)}, nil
	}
	// GetRank is SpellInfo::GetRank (SpellInfo.cpp) via the
	// spell_ranks world table (spells.go spellRank): the 1-based rank
	// of this aura's spell within its first-rank chain, or 0 when the
	// spell has no rank row. The ignite leg (spell_mage.cpp:1071)
	// scales the dot by 8 * rank; a 0 read means no DBC rank data,
	// so a port that gates on a nonzero rank never fires a bogus
	// 0-damage cast.
	methods["GetRank"] = luaNoArgs(func() any {
		if r.server == nil {
			return uint8(0)
		}
		return r.server.spellRank(spellID)
	})
	// GetSpellEffectIsEffect(spellID, effectIndex) is
	// SpellInfo::Effects[eff].IsEffect() (SpellInfo.h: the effect
	// slot carries a real effect when Effect != SPELL_EFFECT_NONE):
	// whether the given spell's effect slot is populated. Reads the
	// loaded Spell.dbc record for the given spell. An unknown spell
	// or an out-of-range index reads false — the
	// remove-on-full-health handler (spell_generic.cpp:2955-2969)
	// treats a missing slot as no effect, matching the C++
	// onlyEffect gate.
	methods["GetSpellEffectIsEffect"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return []any{false}, nil
		}
		targetSpell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		index, err := luaInt64Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if r.server == nil || r.server.Data == nil || index < 0 {
			return []any{false}, nil
		}
		sp, found, err := r.server.Data.Spell(targetSpell)
		if err != nil || !found || int(index) >= len(sp.Effects) {
			return []any{false}, nil
		}
		return []any{sp.Effects[index].Effect != 0}, nil
	}
	// GetSpellEffectMiscValue(spellID, effectIndex) is
	// SpellInfo::Effects[eff].MiscValue (Spell.dbc, the
	// AuraEffect::GetMiscValue twin): the per-effect misc value a
	// C++ handler reads off another aura's effect — the drain-soul
	// glyph leg (spell_warlock.cpp:557-559) rolls against the
	// MiscValue of the glyph aura's EFFECT_0. Reads the loaded
	// Spell.dbc record for the given spell; an unknown spell or an
	// out-of-range index reads 0, the GetTriggerSpell convention.
	methods["GetSpellEffectMiscValue"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{int32(0)}, nil
		}
		targetSpell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		index := 0
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			index = int(v)
		}
		if r.server == nil || r.server.Data == nil || index < 0 {
			return []any{int32(0)}, nil
		}
		sp, found, err := r.server.Data.Spell(targetSpell)
		if err != nil || !found || index >= len(sp.Effects) {
			return []any{int32(0)}, nil
		}
		return []any{sp.Effects[index].MiscValue}, nil
	}
	// GetProcChance is SpellInfo::ProcChance (Spell.dbc field 35,
	// DBCStructure.h:1425): the roll_chance_i percent a C++
	// periodic handler gates on. An unknown spell or a removed aura
	// reads 0, so the gate never fires without DBC data.
	methods["GetProcChance"] = luaNoArgs(func() any {
		if r.server == nil || r.server.Data == nil {
			return uint32(0)
		}
		sp, found, err := r.server.Data.Spell(spellID)
		if err != nil || !found {
			return uint32(0)
		}
		return sp.ProcChance
	})
	methods["GetOwner"] = luaNoArgs(func() any { return r.ownerObject() })
	methods["SetDuration"] = func(_ context.Context, args []any) ([]any, error) {
		duration, err := luaInt64Arg(args, 0)
		if err != nil {
			return nil, err
		}
		aura := r.resolve()
		if aura == nil {
			return nil, nil
		}
		if duration <= 0 {
			if r.server != nil && r.player == nil {
				r.server.auraMu.Lock()
				aura.RemainingMs = 0
				aura.DurationUpdatedAt = time.Now()
				r.rearmAuraTimer(aura, 0)
				r.server.auraMu.Unlock()
			} else {
				aura.RemainingMs = 0
				aura.DurationUpdatedAt = time.Now()
				r.rearmAuraTimer(aura, 0)
			}
			return nil, nil
		}
		if r.server != nil && r.player == nil {
			r.server.auraMu.Lock()
			aura.RemainingMs = uint32(duration)
			aura.DurationUpdatedAt = time.Now()
			r.rearmAuraTimer(aura, uint32(duration))
			r.server.auraMu.Unlock()
		} else {
			aura.RemainingMs = uint32(duration)
			aura.DurationUpdatedAt = time.Now()
			r.rearmAuraTimer(aura, uint32(duration))
		}
		return nil, nil
	}
	methods["SetMaxDuration"] = func(_ context.Context, args []any) ([]any, error) {
		duration, err := luaInt64Arg(args, 0)
		if err != nil {
			return nil, err
		}
		aura := r.resolve()
		if aura == nil {
			return nil, nil
		}
		if duration < 0 {
			duration = 0
		}
		if r.server != nil && r.player == nil {
			r.server.auraMu.Lock()
			aura.DurationMs = uint32(duration)
			r.server.auraMu.Unlock()
		} else {
			aura.DurationMs = uint32(duration)
		}
		return nil, nil
	}
	methods["SetStackAmount"] = func(_ context.Context, args []any) ([]any, error) {
		amount, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		// C++ takes uint8: truncate, the CHECKVAL<uint8> value width.
		newCount := uint8(amount)
		if r.server != nil && r.player == nil {
			r.server.auraMu.Lock()
			defer r.server.auraMu.Unlock()
			aura := r.server.activeCreatureAuras[r.creatureKey][r.spellID]
			if aura == nil {
				return nil, nil
			}
			oldCount := uint32(auraWireStackCount(aura))
			aura.StackCount = newCount
			rescaleAuraAmountsByStack(aura, oldCount, uint32(newCount))
			if uint32(newCount) >= oldCount && aura.DurationMs > 0 {
				aura.RemainingMs = aura.DurationMs
				aura.DurationUpdatedAt = time.Now()
				r.rearmAuraTimer(aura, aura.DurationMs)
			}
			return nil, nil
		}
		aura := r.resolve()
		if aura == nil {
			return nil, nil
		}
		oldCount := uint32(auraWireStackCount(aura))
		aura.StackCount = newCount
		rescaleAuraAmountsByStack(aura, oldCount, uint32(newCount))
		if uint32(newCount) >= oldCount && aura.DurationMs > 0 {
			aura.RemainingMs = aura.DurationMs
			aura.DurationUpdatedAt = time.Now()
			r.rearmAuraTimer(aura, aura.DurationMs)
		}
		return nil, nil
	}
	// Remove([mode]) is Aura::Remove(mode): drops this aura, recording
	// the remove mode the OnRemove handlers read via GetRemoveMode.
	// No argument keeps the old mode-blind call (auraRemoveByDefault);
	// mode is the AuraRemoveMode iota (None 0, Default 1, Cancel 2,
	// EnemySpell 3, Expire 4, Death 5 — spells.go:34384, the
	// SpellAuraDefines.h:61-69 twin). The kalecgos
	// curse-of-boundless-agony OnApply cancel needs mode 2 so the
	// already-ported ev3 handler's CANCEL guard sees it.
	methods["Remove"] = func(_ context.Context, args []any) ([]any, error) {
		mode := auraRemoveByDefault
		if len(args) > 0 && args[0] != nil {
			v, err := luaInt64Arg(args, 0)
			if err != nil {
				return nil, err
			}
			if v < 0 || v > 5 {
				return nil, fmt.Errorf("invalid aura remove mode")
			}
			mode = auraRemoveMode(v)
		}
		// AURA_REMOVE_NONE is construction-only (spells.go:39862): C++
		// UnitAura::Remove funnels through RemoveOwnedAura(Aura*), which
		// logs and returns on AURA_REMOVE_NONE (Unit.cpp:3722-3726) — the
		// aura stays. The spellId funnels (RemoveAurasDueToSpell) carry
		// no such guard, so this guard lives here, on the Aura::Remove
		// twin only, not in the funnels.
		if mode == auraRemoveByNone {
			return nil, nil
		}
		// A snapshot/pending ref names an aura that is already removed
		// (OnRemove hook) or not yet applied (OnCheckAreaTarget): C++
		// RemoveAura(Aura*) returns on IsRemoved (Unit.cpp:3825), and
		// the pointer-overload identity guard (Unit.cpp:3806) forbids a
		// stale ref from killing a fresh re-application of the same
		// spell. Removing by spellID here would do exactly that.
		if r.snapshot != nil || r.pending != nil {
			return nil, nil
		}
		if r.player != nil {
			r.player.removeAuraWithMode(r.spellID, mode)
			return nil, nil
		}
		if r.server != nil {
			r.server.removeCreatureAuraWithMode(r.creatureKey, r.spellID, mode)
		}
		return nil, nil
	}
	// GetCharges is Aura::GetCharges (SpellAuras.h:154): the live
	// proc-charge count (m_procCharges), 0 when the aura uses no
	// charges (infinite). Reads RemainingCharges, the counter the
	// proc loops decrement (the PrepareProcToTrigger twin).
	methods["GetCharges"] = luaNoArgs(func() any {
		if aura := r.resolve(); aura != nil {
			return uint32(aura.RemainingCharges)
		}
		return uint32(0)
	})
	// SetCharges(charges) is Aura::SetCharges (SpellAuras.cpp:941-949):
	// writes the live proc-charge count directly, with no clamp and no
	// removal — a 0 write stops the aura using charges, the
	// m_isUsingCharges twin the charge gates derive. C++ takes uint8:
	// truncate, the SetStackAmount value-width precedent.
	methods["SetCharges"] = func(_ context.Context, args []any) ([]any, error) {
		charges, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if r.server != nil && r.player == nil {
			r.server.auraMu.Lock()
			defer r.server.auraMu.Unlock()
			aura := r.server.activeCreatureAuras[r.creatureKey][r.spellID]
			if aura == nil {
				return nil, nil
			}
			aura.RemainingCharges = uint8(charges)
			// Aura::SetCharges (SpellAuras.cpp:941-949): the write
			// re-derives m_isUsingCharges — a 0 write stops the aura
			// using charges, so CanBeSaved still saves it.
			aura.UsingCharges = charges != 0
			return nil, nil
		}
		aura := r.resolve()
		if aura == nil {
			return nil, nil
		}
		aura.RemainingCharges = uint8(charges)
		// Aura::SetCharges (SpellAuras.cpp:941-949): see above.
		aura.UsingCharges = charges != 0
		return nil, nil
	}
	// ModCharges(num[, mode]) is Aura::ModCharges
	// (SpellAuras.cpp:964-985), returning whether the aura was
	// removed; DropCharge([mode]) is Aura::DropCharge
	// (SpellAuras.h:159), ModCharges(-1, mode) — the one-charge drop
	// a proc handler calls when its latch is spent, e.g. the
	// lightwell_renew arm (spell_priest.cpp:824-827) dropping with
	// AURA_REMOVE_BY_ENEMY_SPELL (3). Mode defaults to
	// AURA_REMOVE_BY_DEFAULT (1); 0-5 validated like Remove.
	methods["ModCharges"] = func(_ context.Context, args []any) ([]any, error) {
		num, err := luaInt64Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mode, err := auraRemoveModeArg(args, 1)
		if err != nil {
			return nil, err
		}
		return []any{r.modAuraCharges(int32(num), mode)}, nil
	}
	methods["DropCharge"] = func(_ context.Context, args []any) ([]any, error) {
		mode, err := auraRemoveModeArg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{r.modAuraCharges(-1, mode)}, nil
	}
	// GetScriptValue(key) / SetScriptValue(key, value) are the
	// per-aura script store: the Go twin of the member variables
	// AuraScripts keep per aura instance (e.g.
	// spell_pri_lightwell_renew's _remainingAmount,
	// spell_priest.cpp:841). A fresh application starts empty; a
	// merge/refresh keeps the stored values (the OnApply fresh-only
	// delta). An unset key reads 0; writes to a removed aura land on
	// the detached snapshot and are inert (the file-header
	// convention).
	methods["GetScriptValue"] = func(_ context.Context, args []any) ([]any, error) {
		key, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		aura := r.resolve()
		if aura == nil || aura.ScriptValues == nil {
			return []any{int64(0)}, nil
		}
		return []any{aura.ScriptValues[key]}, nil
	}
	methods["SetScriptValue"] = func(_ context.Context, args []any) ([]any, error) {
		key, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		value, err := luaInt64Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if r.server != nil && r.player == nil {
			r.server.auraMu.Lock()
			defer r.server.auraMu.Unlock()
			aura := r.server.activeCreatureAuras[r.creatureKey][r.spellID]
			if aura == nil {
				return nil, nil
			}
			if aura.ScriptValues == nil {
				aura.ScriptValues = make(map[string]int64)
			}
			aura.ScriptValues[key] = value
			return nil, nil
		}
		aura := r.resolve()
		if aura == nil {
			return nil, nil
		}
		if aura.ScriptValues == nil {
			aura.ScriptValues = make(map[string]int64)
		}
		aura.ScriptValues[key] = value
		return nil, nil
	}
	// SetAmount(amount[, effectIndex]) is AuraEffect::SetAmount: writes
	// the live effect amount — Amounts[index] plus the effect-0
	// Amount the damage/heal ticks read, the rescaleAuraAmountsByStack
	// twin — and the write side of GetAmount. The kalecgos
	// curse-of-boundless-agony periodic-update doubling needs it
	// (boss_kalecgos.cpp:772-776). Default effect 0; an out-of-range
	// index is a silent no-op, the GetAmount read convention.
	methods["SetAmount"] = func(_ context.Context, args []any) ([]any, error) {
		amount, err := luaInt64Arg(args, 0)
		if err != nil {
			return nil, err
		}
		index := 0
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			index = int(v)
		}
		if index < 0 || index >= 3 {
			return nil, nil
		}
		if r.server != nil && r.player == nil {
			r.server.auraMu.Lock()
			defer r.server.auraMu.Unlock()
			aura := r.server.activeCreatureAuras[r.creatureKey][r.spellID]
			if aura == nil {
				return nil, nil
			}
			aura.Amounts[index] = int32(amount)
			if index == 0 {
				aura.Amount = uint32(amount)
			}
			return nil, nil
		}
		aura := r.resolve()
		if aura == nil {
			return nil, nil
		}
		aura.Amounts[index] = int32(amount)
		if index == 0 {
			aura.Amount = uint32(amount)
		}
		return nil, nil
	}
	// RecalculateAmountOfEffects() is Aura::RecalculateAmountOfEffects
	// (SpellAuras.cpp:1271-1278): every recalculable effect recomputes
	// its amount from the caster's live stats (SpellAuraEffects.h:68-69).
	// Player-backed auras run the session recalc; creature-backed
	// auras are a no-op — no creature-side CalcValue recalc infra
	// exists yet (the Saurfang blood-power leg stays out on this).
	// A snapshot/pending ref is inert by construction (the resolve
	// returns a detached record, never the live aura).
	methods["RecalculateAmountOfEffects"] = func(_ context.Context, args []any) ([]any, error) {
		if r.player == nil || r.snapshot != nil || r.pending != nil {
			return nil, nil
		}
		r.player.recalculateLiveAuraAmounts(r.spellID)
		return nil, nil
	}
	return &scripting.Object{Type: "Aura", Fields: map[string]any{"Entry": spellID}, Methods: methods}
}

// rankedAuraEffectAmount is Unit::GetAuraEffectOfRankedSpell
// (Unit.cpp:4498-4508): the first aura in the chain of the queried
// spell — GetFirstSpellInChain/GetNextSpellInChain, lowest rank
// first — carrying the effect index and cast by the given caster
// (0 is the C++ empty-caster wildcard), or false when no chain
// member is present. A rank present without the effect index is
// skipped for the next rank, like the per-rank GetAuraEffect call.
// Auras of one chain never coexist (same-chain applications
// replace), so the walk and the old first-rank grouping agree
// wherever one rank is present; the walk is kept because it is
// the C++ order. The caller passes a snapshot slice: the player
// side uses loadedAuras, the creature side a copy taken under
// auraMu, so a concurrent map write cannot fault the scan.
func (s *Server) rankedAuraEffectAmount(auras []*activeAura, spellID uint32, effIndex int, casterGUID uint64) (int32, bool) {
	if s == nil || effIndex < 0 {
		return 0, false
	}
	bySpell := make(map[uint32]*activeAura, len(auras))
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		if _, ok := bySpell[aura.SpellID]; !ok {
			bySpell[aura.SpellID] = aura
		}
	}
	for rank := s.getFirstSpellInChain(spellID); rank != 0; rank = s.getNextSpellInChain(rank) {
		aura, ok := bySpell[rank]
		if !ok {
			continue
		}
		if casterGUID != 0 && aura.CasterGUID != casterGUID {
			continue
		}
		if effIndex >= len(aura.Amounts) || aura.EffectMask&(1<<uint(effIndex)) == 0 {
			continue
		}
		return aura.Amounts[effIndex], true
	}
	return 0, false
}

// creatureDummyAuraAmountByIconEffIndex is the creature-side twin
// of session.dummyAuraAmountByIconEffIndex (spell_stats.go:1223):
// Unit::GetDummyAuraEffect(family, icon, effIndex)
// (Unit.cpp:4540-4543 -> 4510-4522) over the motion's engine auras —
// the first live DUMMY aura whose spell matches family+icon (with
// no family flags set) at exactly the given effect index.
func (s *Server) creatureDummyAuraAmountByIconEffIndex(key creatureAuraKey, family, iconID uint32, effIndex int) (int32, bool) {
	if s == nil || s.Data == nil || effIndex < 0 {
		return 0, false
	}
	s.auraMu.Lock()
	auras := make([]*activeAura, 0, len(s.activeCreatureAuras[key]))
	for _, aura := range s.activeCreatureAuras[key] {
		auras = append(auras, aura)
	}
	s.auraMu.Unlock()
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found || auraSpell.SpellFamilyName != family || auraSpell.SpellIconID != iconID {
			continue
		}
		if auraSpell.SpellFamilyFlags[0] != 0 || auraSpell.SpellFamilyFlags[1] != 0 || auraSpell.SpellFamilyFlags[2] != 0 {
			continue
		}
		if effIndex >= len(aura.Amounts) || effIndex >= len(auraSpell.Effects) || aura.EffectMask&(1<<uint(effIndex)) == 0 {
			continue
		}
		eff := auraSpell.Effects[effIndex]
		if !spellEffectIsAuraEffect(eff) || eff.Aura != spellAuraDummy {
			continue
		}
		amount := aura.Amounts[effIndex]
		if amount == 0 {
			amount = eff.BasePoints
		}
		return amount, true
	}
	return 0, false
}

// fireAuraPeriodicTick dispatches the RegisterAuraEvent hook for the aura's
// spell (AuraEventOnPeriodic, args (event, aura, target)) and reports
// whether any handler returned boolean true. That is the Go model of
// Aura::CallScriptEffectPeriodicHandlers (SpellAuras.cpp:2341-2361): a
// true return is AuraScript PreventDefaultAction(), and the caller skips
// the default tick — the channel re-face and the whole PeriodicTick switch
// (SpellAuraEffects.cpp:868-872). The hook fires for every periodic aura
// type, like C++; Lua errors are logged by the runtime, never propagated.
func (s *Server) fireAuraPeriodicTick(ctx context.Context, aura *activeAura, auraObj *scripting.Object, target any) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || aura == nil || auraObj == nil {
		return false
	}
	results, _ := s.Features.Scripts.TriggerAuraEvent(ctx, aura.SpellID, scripting.AuraEventOnPeriodic, scripting.AuraEventOnPeriodic, auraObj, target)
	return luaHookVeto(results)
}

// fireAuraApply dispatches the RegisterAuraEvent OnApply hook for a
// freshly applied aura (args (event, aura, target)). Notification-only:
// returns are ignored, there is no PreventDefault model for apply (see
// the AuraEvents contract in runtime.go).
func (s *Server) fireAuraApply(ctx context.Context, spellID uint32, auraObj *scripting.Object, target any) {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || auraObj == nil {
		return
	}
	_, _ = s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventOnApply, scripting.AuraEventOnApply, auraObj, target)
}

// hasAuraRemoveHook reports whether any RegisterAuraEvent(...,
// OnRemove, ...) handler is registered for the spell, so the remove
// funnels can fire the hook before the CONTROL_VEHICLE default leg
// only when a handler could run (the hasAuraBeforeDispelHook twin).
func (s *Server) hasAuraRemoveHook(spellID uint32) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil {
		return false
	}
	return s.Features.Scripts.HasHook("aura:"+strconv.FormatUint(uint64(spellID), 10), scripting.AuraEventOnRemove)
}

// fireAuraRemove dispatches the RegisterAuraEvent OnRemove hook for a
// removed aura (args (event, aura, target)) and reports whether any
// handler returned boolean true. That is the Go model of AuraScript
// PreventDefaultAction() in an OnEffectRemove handler:
// AuraEffect::HandleEffect (SpellAuraEffects.cpp:727-744) calls the
// script remove handlers BEFORE the default effect handler and skips
// the default when prevented, while AfterEffectRemove handlers run
// after it — Go fires ev3 once per removal, so the pre-leg fire in
// the remove funnels carries the veto and the AfterEffectRemove legs
// ported on ev3 run in the same single fire (their bodies never
// depend on the default leg). The aura object reads the removed
// record's snapshot.
func (s *Server) fireAuraRemove(ctx context.Context, spellID uint32, auraObj *scripting.Object, target any) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || auraObj == nil {
		return false
	}
	results, _ := s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventOnRemove, scripting.AuraEventOnRemove, auraObj, target)
	return luaHookVeto(results)
}

// fireAuraChangeAmount dispatches the RegisterAuraEvent OnChangeAmount hook
// for an aura whose stack count rose on a merge re-cast (args (event, aura,
// target)). Notification-only like fireAuraApply: the AURA_EFFECT_HANDLE_
// CHANGE_AMOUNT handlers run after the stack is stored, and there is no
// PreventDefault model for amount changes.
func (s *Server) fireAuraChangeAmount(ctx context.Context, spellID uint32, auraObj *scripting.Object, target any) {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || auraObj == nil {
		return
	}
	_, _ = s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventOnChangeAmount, scripting.AuraEventOnChangeAmount, auraObj, target)
}

// hasAuraCalcAmountHook reports whether any RegisterAuraEvent(...,
// OnEffectCalcAmount, ...) handler is registered for the spell, so the
// apply funnels can skip the per-effect Lua dispatch when no handler
// could fire.
func (s *Server) hasAuraCalcAmountHook(spellID uint32) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil {
		return false
	}
	return s.Features.Scripts.HasHook("aura:"+strconv.FormatUint(uint64(spellID), 10), scripting.AuraEventOnEffectCalcAmount)
}

// fireAuraCalcAmount dispatches the RegisterAuraEvent OnEffectCalcAmount
// hook for one freshly applied aura effect (args (event, aura, target,
// effectIndex)). It mirrors AuraScript::DoEffectCalcAmount
// (AuraEffect::CalculateAmount, SpellAuraEffects.cpp:425-539), which C++
// runs per effect while the aura is created, before the OnApply handlers
// and the default effect arms. Notification-only: the handler reads the
// DBC base with aura:GetAmount(effectIndex) and rewrites it with
// aura:SetAmount(amount, effectIndex); the fire sites run it after the
// record is stored, so both methods resolve the live amounts.
func (s *Server) fireAuraCalcAmount(ctx context.Context, spellID uint32, auraObj *scripting.Object, target any, effectIndex int) {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || auraObj == nil {
		return
	}
	_, _ = s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventOnEffectCalcAmount, scripting.AuraEventOnEffectCalcAmount, auraObj, target, effectIndex)
}

// fireAuraDispel dispatches the RegisterAuraEvent OnDispel hook for a
// dispelled aura (args (event, aura, target, dispeller)). Notification-only
// like fireAuraApply: the C++ AfterDispel handlers run after the dispel
// resolves and cannot veto it, and the dispeller is already fixed by the
// time the hook fires.
func (s *Server) fireAuraDispel(ctx context.Context, spellID uint32, auraObj *scripting.Object, target any, dispeller any) {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || auraObj == nil {
		return
	}
	_, _ = s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventOnDispel, scripting.AuraEventOnDispel, auraObj, target, dispeller)
}

// hasAuraBeforeDispelHook reports whether any RegisterAuraEvent(...,
// OnBeforeDispel, ...) handler is registered for the spell, so the
// dispel funnels can skip the before-dispel fire when no handler could
// run (the hasAuraProcHook twin).
func (s *Server) hasAuraBeforeDispelHook(spellID uint32) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil {
		return false
	}
	return s.Features.Scripts.HasHook("aura:"+strconv.FormatUint(uint64(spellID), 10), scripting.AuraEventOnBeforeDispel)
}

// fireAuraBeforeDispel dispatches the RegisterAuraEvent OnBeforeDispel
// hook for an aura about to be dispelled (args (event, aura, target,
// dispeller)) and reports whether any handler returned boolean true.
// That is the Go model of DispelInfo::SetRemovedCharges(0) in an
// AuraScript BeforeDispel handler: the caller skips the charge/stack
// decrement for that dispel application, matching C++
// (Unit::RemoveAurasDueToSpellByDispel, Unit.cpp:3936-3967, calls
// CallScriptDispel before ModCharges/ModStackAmount and
// CallScriptAfterDispel after). The hook fires from the snapshot taken
// before the decrement, so the aura object still resolves GetCaster.
// Lua errors are logged by the runtime, never propagated.
func (s *Server) fireAuraBeforeDispel(ctx context.Context, spellID uint32, auraObj *scripting.Object, target any, dispeller any) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || auraObj == nil {
		return false
	}
	results, _ := s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventOnBeforeDispel, scripting.AuraEventOnBeforeDispel, auraObj, target, dispeller)
	return luaHookVeto(results)
}

// hasAuraProcHook reports whether any RegisterAuraEvent(..., OnProc, ...)
// handler is registered for the spell, so the proc loop can skip building
// the aura/actor objects when no handler could run (Runtime.HasHook twin
// of the Eluna Bindings::HasBindingsFor gate).
func (s *Server) hasAuraProcHook(spellID uint32) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil {
		return false
	}
	return s.Features.Scripts.HasHook("aura:"+strconv.FormatUint(uint64(spellID), 10), scripting.AuraEventOnProc)
}

// procEventObject builds the Lua proc-event object forwarded as the
// seventh OnProc arg (ProcEventInfo, Unit.h:465-500): GetSpellId /
// GetSpellIconId read the event spell (0 when the event carries none —
// melee/kill events, Unit.cpp:258-288: GetSpellInfo falls back to the
// damage/heal info, which Go never threads, so a nil event spell reads
// 0 here); GetSpellFamilyFlags(index) reads the event spell's
// SpellFamilyFlags (0 when the event carries none, or the index is out
// of range); GetRank reads SpellInfo::GetRank (SpellInfo.cpp:3251-3255:
// the chain rank, 1 when the spell has no chain entry — Go spellRank
// returns 0 there, so the method folds 0 to 1; 0 only when the event
// carries no spell at all). IsRankOf(spellId) mirrors
// SpellInfo::IsRankOf (SpellInfo.cpp:3323-3326): the event spell and
// the given spell share a first-rank spell (Go spellFirstRank, the
// spell_ranks world table; an unchained spell is its own first rank,
// so with no rank row it is true only for the same id); false when
// the event carries no spell. GetSchoolMask reads ev.schoolMask, which every construction
// site fills with the event spell's school (0 falls back to 1, the
// physical mask) or the melee/damage school, matching C++
// GetSchoolMask; GetTypeMask / GetSpellTypeMask / GetSpellPhaseMask /
// GetHitMask read the raw proc masks; GetDamage / GetHeal /
// GetEffectiveHeal read the event's damage and heal amounts (the
// DamageInfo/HealInfo twins — absorb/resist/block/overkill have no Go
// model, proc events carry no DamageInfo breakdown); GetAttackType
// reads ev.attackType, the DamageInfo weapon attack type (BASE_ATTACK
// 0 / OFF_ATTACK 1 / RANGED_ATTACK 2 — only the melee done-side site
// threads it, other events read BASE_ATTACK); GetActor /
// GetActionTarget / GetProcTarget read the resolved unit objects (the
// action target via procActionTargetGUID, procs.go); IsTriggered reads
// ev.triggered. The object is a snapshot: the unit objects resolve
// live, like the positional args.
func (s *Server) procEventObject(ev procEventInfo, holderGUID, triggerTargetGUID uint64, mapID, instanceID uint32) *scripting.Object {
	spellID := uint32(0)
	iconID := uint32(0)
	var familyFlags [3]uint32
	rank := uint8(0)
	var mechanicMask uint32
	if ev.eventSpell != nil {
		spellID = ev.eventSpell.ID
		iconID = ev.eventSpell.SpellIconID
		familyFlags = ev.eventSpell.SpellFamilyFlags
		rank = s.spellRank(spellID)
		if rank == 0 {
			rank = 1
		}
		if ev.eventSpell.Mechanic != 0 && ev.eventSpell.Mechanic < 32 {
			mechanicMask |= uint32(1) << ev.eventSpell.Mechanic
		}
		for _, eff := range ev.eventSpell.Effects {
			if eff.Effect != 0 && eff.Mechanic != 0 && eff.Mechanic < 32 {
				mechanicMask |= uint32(1) << eff.Mechanic
			}
		}
	}
	actor := s.luaUnitObjectForGUID(mapID, instanceID, ev.actorGUID)
	actionTarget := s.luaUnitObjectForGUID(mapID, instanceID, procActionTargetGUID(ev.actorGUID, holderGUID, triggerTargetGUID))
	procTarget := s.luaUnitObjectForGUID(mapID, instanceID, triggerTargetGUID)
	methods := map[string]scripting.ObjectMethod{
		"GetObjectType":  luaNoArgs(func() any { return "ProcEvent" }),
		"GetSpellId":     luaNoArgs(func() any { return spellID }),
		"GetSpellIconId": luaNoArgs(func() any { return iconID }),
		// GetSpellFamilyName reads the event spell's SpellFamilyName
		// (SharedDefines.h SpellFamilyNames; 0 when the event carries
		// no spell). Backs the black-magic CheckProc gate
		// (spell_generic.cpp:532-566), which keys on SPELLFAMILY_DRUID.
		// GetAllEffectsMechanicMask is SpellInfo::
		// GetAllEffectsMechanicMask (SpellInfo.cpp:1893-1902): the
		// spell-level mechanic plus every populated effect's mechanic,
		// ORed as (1 << mechanic) bits; 0 when the event carries no
		// spell. Backs the Second Wind CheckProc gate
		// (spell_warrior.cpp:865-872), which keys on MECHANIC_ROOT (7)
		// or MECHANIC_STUN (12).
		"GetSpellFamilyName": luaNoArgs(func() any {
			if ev.eventSpell == nil {
				return uint32(0)
			}
			return ev.eventSpell.SpellFamilyName
		}),
		"GetAllEffectsMechanicMask": luaNoArgs(func() any { return mechanicMask }),
		"GetSpellFamilyFlags": func(_ context.Context, args []any) ([]any, error) {
			index := uint32(0)
			if len(args) > 0 && args[0] != nil {
				v, err := luaUint32Arg(args, 0)
				if err != nil {
					return nil, err
				}
				index = v
			}
			if index >= uint32(len(familyFlags)) {
				return []any{uint32(0)}, nil
			}
			return []any{familyFlags[index]}, nil
		},
		"GetRank": luaNoArgs(func() any { return rank }),
		"IsRankOf": func(_ context.Context, args []any) ([]any, error) {
			if ev.eventSpell == nil || len(args) == 0 || args[0] == nil {
				return []any{false}, nil
			}
			id, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			return []any{s.spellFirstRank(spellID) == s.spellFirstRank(id)}, nil
		},
		"GetSchoolMask":     luaNoArgs(func() any { return ev.schoolMask }),
		"GetTypeMask":       luaNoArgs(func() any { return ev.typeMask }),
		"GetSpellTypeMask":  luaNoArgs(func() any { return ev.spellTypeMask }),
		"GetSpellPhaseMask": luaNoArgs(func() any { return ev.spellPhaseMask }),
		"GetHitMask":        luaNoArgs(func() any { return ev.hitMask }),
		"GetDamage":         luaNoArgs(func() any { return ev.damage }),
		"GetAttackType":     luaNoArgs(func() any { return uint32(ev.attackType) }),
		"GetHeal":           luaNoArgs(func() any { return ev.heal }),
		"GetEffectiveHeal":  luaNoArgs(func() any { return ev.effectiveHeal }),
		"GetActor":          luaNoArgs(func() any { return actor }),
		"GetActionTarget":   luaNoArgs(func() any { return actionTarget }),
		"GetProcTarget":     luaNoArgs(func() any { return procTarget }),
		"IsTriggered":       luaNoArgs(func() any { return ev.triggered }),
	}
	return &scripting.Object{Type: "ProcEvent", Fields: map[string]any{"SpellId": spellID}, Methods: methods}
}

// fireAuraProc dispatches the RegisterAuraEvent OnProc hook for one
// eligible proc effect (args (event, aura, target, actor, procTarget,
// damage, procEvent, effectIndex); target is the aura holder, actor the proc actor, procTarget
// the proc target, damage the proc event's damage, procEvent the
// ProcEventInfo object above; effectIndex is the 0-based index of the
// eligible effect that fired, the AuraEffectProcFn effect the script
// registered on — a handler ignores other indices, so a multi-effect
// aura's counter arm cannot double-fire) and reports whether
// any handler returned boolean true. That is the Go model of AuraScript
// PreventDefaultAction() in an OnEffectProc handler: the caller skips
// the effect's default leg. The hook fires after the proc gates and
// charge/cooldown consumption, like C++ (PrepareProcToTrigger runs
// before TriggerProcOnEvent), so a veto never refunds a spent charge.
// Lua errors are logged by the runtime, never propagated.
func (s *Server) fireAuraProc(ctx context.Context, aura *activeAura, auraObj *scripting.Object, target any, actor any, procTarget any, damage uint32, procEvent *scripting.Object, effectIndex int) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || aura == nil || auraObj == nil {
		return false
	}
	results, _ := s.Features.Scripts.TriggerAuraEvent(ctx, aura.SpellID, scripting.AuraEventOnProc, scripting.AuraEventOnProc, auraObj, target, actor, procTarget, damage, procEvent, effectIndex)
	return luaHookVeto(results)
}

// hasAuraCheckAreaTargetHook reports whether any RegisterAuraEvent(...,
// OnCheckAreaTarget, ...) handler is registered for the spell, so the
// dynobj apply sites can skip building the pending aura/target objects
// when no handler could run (the hasAuraProcHook twin).
func (s *Server) hasAuraCheckAreaTargetHook(spellID uint32) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil {
		return false
	}
	return s.Features.Scripts.HasHook("aura:"+strconv.FormatUint(uint64(spellID), 10), scripting.AuraEventOnCheckAreaTarget)
}

// hasAuraAbsorbHook reports whether any RegisterAuraEvent(...,
// OnEffectAbsorb, ...) handler is registered for the spell, so the
// absorb loops can defer the aura to the post-lock hook pass only
// when a handler could run (the hasAuraProcHook twin).
func (s *Server) hasAuraAbsorbHook(spellID uint32) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil {
		return false
	}
	return s.Features.Scripts.HasHook("aura:"+strconv.FormatUint(uint64(spellID), 10), scripting.AuraEventOnEffectAbsorb)
}

// fireAuraAbsorb dispatches the RegisterAuraEvent OnEffectAbsorb hook
// for one school-absorb aura (args (event, aura, target, damage,
// absorbAmount); damage is the remaining damage at the aura's turn,
// absorbAmount the pool candidate) and returns the absorb amount to
// apply plus whether any handler vetoed. That is the Go model of
// AuraEffect::CallScriptEffectAbsorbHandlers (Unit.cpp:1897-1903): a
// numeric first return rewrites the amount (the first numeric return
// wins; out-of-range or negative values are ignored, mirroring
// lua_isnumber/CHECKVAL<uint32> in the damage-taken twin), boolean
// true is PreventDefaultAction (the aura absorbs nothing this hit),
// and nil keeps the pool candidate. The caller clamps the returned
// amount to the running remaining damage and the live pool. Lua
// errors are logged by the runtime, never propagated.
func (s *Server) fireAuraAbsorb(ctx context.Context, spellID uint32, auraObj *scripting.Object, target any, damage uint32, absorbAmount uint32) (uint32, bool) {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || auraObj == nil {
		return absorbAmount, false
	}
	results, _ := s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventOnEffectAbsorb, scripting.AuraEventOnEffectAbsorb, auraObj, target, damage, absorbAmount)
	amount := absorbAmount
	rewritten := false
	for _, result := range results {
		if blocked, ok := result.(bool); ok && blocked {
			return 0, true
		}
		if !rewritten {
			if n, ok := result.(float64); ok && n >= 0 && n <= 4294967295 {
				amount = uint32(n)
				rewritten = true
			}
		}
	}
	return amount, false
}

// hasAuraAfterAbsorbHook reports whether any RegisterAuraEvent(...,
// AfterEffectAbsorb, ...) handler is registered for the spell, so the
// absorb loops can record the aura for the post-lock after pass only
// when a handler could run (the hasAuraAbsorbHook twin).
func (s *Server) hasAuraAfterAbsorbHook(spellID uint32) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil {
		return false
	}
	return s.Features.Scripts.HasHook("aura:"+strconv.FormatUint(uint64(spellID), 10), scripting.AuraEventAfterEffectAbsorb)
}

// fireAuraAfterAbsorb dispatches the RegisterAuraEvent AfterEffectAbsorb
// hook for one school-absorb aura (args (event, aura, target, damage,
// absorbAmount); damage is the remaining damage after this aura's
// absorb, absorbAmount the amount this aura actually absorbed this
// hit) and ignores returns — C++ AfterEffectAbsorb handlers return
// void (Unit.cpp:1909-1912). Lua errors are logged by the runtime,
// never propagated.
func (s *Server) fireAuraAfterAbsorb(ctx context.Context, spellID uint32, auraObj *scripting.Object, target any, damage uint32, absorbAmount uint32) {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || auraObj == nil {
		return
	}
	_, _ = s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventAfterEffectAbsorb, scripting.AuraEventAfterEffectAbsorb, auraObj, target, damage, absorbAmount)
}

// fireAuraCheckAreaTarget dispatches the RegisterAuraEvent
// OnCheckAreaTarget hook for a candidate dynobj-aura target (args
// (event, aura, target)) and reports whether the aura may be applied.
// That is the Go model of Aura::CallScriptCheckAreaTargetHandlers
// (SpellAuras.cpp:2233-2248): the C++ results are ANDed, so any handler
// returning boolean false rejects the target; a handler returning true
// or nothing passes it. A rejected target is not added to the dynobj's
// holder map, so the next target-map pass re-checks it, like C++
// (Aura::UpdateTargetMap re-evaluates candidates every pass). No hook
// registered, or an unresolvable target object, passes the target.
func (s *Server) fireAuraCheckAreaTarget(ctx context.Context, spellID uint32, casterGUID uint64, mapID, instanceID uint32, targetGUID uint64) bool {
	if s == nil || s.Features == nil || s.Features.Scripts == nil || !s.hasAuraCheckAreaTargetHook(spellID) {
		return true
	}
	target := s.luaUnitObjectForGUID(mapID, instanceID, targetGUID)
	if target == nil {
		return true
	}
	ref := &luaAuraRef{server: s, spellID: spellID, mapID: mapID, instanceID: instanceID, pending: &activeAura{CasterGUID: casterGUID}}
	results, _ := s.Features.Scripts.TriggerAuraEvent(ctx, spellID, scripting.AuraEventOnCheckAreaTarget, scripting.AuraEventOnCheckAreaTarget, ref.luaAuraObject(), target)
	for _, result := range results {
		if blocked, ok := result.(bool); ok && !blocked {
			return false
		}
	}
	return true
}

// dispelAuraSnapshot copies the aura record a dispel is about to
// decrement, so the OnDispel hook's aura object still resolves GetCaster
// and the amounts after a full removal erases the live record
// (Unit::RemoveAurasDueToSpellByDispel, Unit.cpp:3936-3967, calls the
// AfterDispel hook after ModCharges/ModStackAmount). A nil session reads
// the creature-aura map under auraMu; a non-nil session reads the
// target's activeAuras under its castMu. Returns nil when no live
// record exists (already gone, e.g. a concurrent expiry).
func (s *Server) dispelAuraSnapshot(ts *session, key creatureAuraKey, spellID uint32) *activeAura {
	if ts != nil {
		ts.castMu.Lock()
		defer ts.castMu.Unlock()
		if aura := ts.activeAuras[spellID]; aura != nil {
			snap := *aura
			return &snap
		}
		return nil
	}
	if s == nil {
		return nil
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	if auras := s.activeCreatureAuras[key]; auras != nil {
		if aura := auras[spellID]; aura != nil {
			snap := *aura
			return &snap
		}
	}
	return nil
}

// dispelAuraRef builds the luaAuraRef for the OnDispel hook from a
// snapshot captured before the charge decrement (see
// dispelAuraSnapshot). The snapshot is what resolve() returns, so the
// handler reads the dispelled aura's last values even when the live
// record is gone.
func (s *Server) dispelAuraRef(ts *session, key creatureAuraKey, spellID uint32, snap *activeAura, mapID, instanceID uint32) *luaAuraRef {
	if ts != nil {
		return &luaAuraRef{server: s, spellID: spellID, player: ts, mapID: mapID, instanceID: instanceID, snapshot: snap}
	}
	return &luaAuraRef{server: s, spellID: spellID, creatureKey: key, mapID: mapID, instanceID: instanceID, snapshot: snap}
}
