package world

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// ThreatManager manages a creature's threat table and victim selection heuristics.
// Reference: TrinityCore ThreatManager.h / ThreatManager.cpp.
type ThreatManager struct {
	mu             sync.Mutex
	ownerGUID      uint64
	currentVictim  uint64
	entries        map[uint64]float32
	lastClientSync time.Time
	// ownerCanHaveThreatList caches ThreatManager::CanHaveThreatList
	// (ThreatManager.cpp:156-179) for the owner at construction, mirroring
	// C++'s _ownerCanHaveThreatList (ThreatManager.cpp:196). Pets, totems,
	// triggers and player-summoned minions/guardians never create threat
	// refs — ThreatManager::AddThreat's !CanHaveThreatList() early leg
	// (ThreatManager.cpp:328-339) keeps combat state only.
	ownerCanHaveThreatList bool
	// updateTimerMs counts down to the next ThreatManager::Update
	// (ThreatManager.cpp:199-209, THREAT_UPDATE_INTERVAL = 1000ms).
	updateTimerMs int64
	// fixateGUID mirrors _fixateRef (ThreatManager.cpp:494-511): the
	// script-fixated victim, always preferred by victim selection.
	fixateGUID uint64
	// tauntExpiry mirrors the per-reference taunt state maintained by
	// ThreatManager::TauntUpdate (ThreatManager.cpp:439-458): victim GUID
	// -> taunt-aura expiry. A zero expiry means the aura carries no
	// duration and the state lives until the aura is removed.
	tauntExpiry map[uint64]time.Time
	// tauntOrder mirrors TauntUpdate's incrementing state (:439-458):
	// victim GUID -> taunt-application sequence. TauntUpdate assigns
	// TAUNT_STATE_TAUNT (2), then state++ per MOD_TAUNT aura effect in
	// application order, keyed by caster GUID — so the most recently
	// applied taunt carries the highest state and sorts first in
	// CompareReferencesLT (:593-601). A flat 2 ties simultaneous
	// taunters on threat.
	tauntOrder map[uint64]uint64
	// tauntSeq is the monotonic counter feeding tauntOrder.
	tauntSeq uint64
	// detauntExpiry mirrors the per-reference detaunt state maintained by
	// ThreatManager::TauntUpdate (ThreatManager.cpp:439-458) via
	// ThreatReference::UpdateTauntState (ThreatManager.cpp:125-129):
	// victim GUID -> detaunt-aura expiry. A zero expiry means the aura
	// carries no duration and the state lives until the aura is removed.
	// Per-reference: the state dies with the ref — RemoveThreat and
	// ClearThreat purge it like tauntExpiry (PurgeThreatListRef,
	// ThreatManager.cpp:801-811; ClearAllThreat, :483-492) — so a
	// re-added victim starts at NONE instead of sorting DETAUNT forever
	// on a stale zero expiry. Read through tauntStateLocked, which lets
	// a live taunt win over a live detaunt exactly like C++ (the demotion
	// only fires for a state below TAUNT).
	detauntExpiry map[uint64]time.Time
	// tempMods mirrors ThreatReference::_tempModifier (ThreatManager.h:299):
	// the additive-constant from SPELL_AURA_MOD_TOTAL_THREAT (aura 103)
	// effects on the victim, summed by ThreatManager::UpdateMyTempModifiers
	// (ThreatManager.cpp:699-718). entries holds the _baseAmount; every
	// threat read compares max(base + tempMods[victim], 0), the
	// ThreatReference::GetThreat floor (ThreatManager.h:260). Like C++ the
	// map only covers victims with an existing entry — a new entry starts
	// at 0 and picks the modifier up on the next aura apply/remove/change.
	tempMods map[uint64]int32
	// suppressed mirrors ThreatReference ONLINE_STATE_SUPPRESSED for the
	// school-immunity apply path (ThreatManager::EvaluateSuppressed,
	// ThreatManager.cpp:290-304): victims marked here sort below online
	// victims in victim selection (CompareReferencesLT state precedence,
	// ThreatManager.cpp:593-601) and are picked when no online victim
	// remains. The stored flag persists through a taunt: ShouldBeSuppressed
	// exempts taunting victims (:112-115), but no EvaluateSuppressed call
	// ever touches a ref on this list for a taunt — EvaluateSuppressed
	// iterates _threatenedByMe (ThreatManager.h:219), the owner as a victim
	// on other lists — so a suppressed ref stays suppressed until AddThreat
	// :386 promotes it (evaluateThreatVictimState, which re-evaluates
	// ShouldBeSuppressed for the resolved victim). The set is refreshed
	// wholesale on the combat step tick by threatSuppressedSet
	// (SetSuppressedSet), which re-evaluates ShouldBeSuppressed per victim
	// — immunity to the owner's melee school, any confuse aura, any
	// breakable stun — and preserves the stored flag for taunted victims
	// instead of clearing it. The refresh is suppress-only for a ref that
	// was online on the previous tick: a lapsed condition promotes only
	// at AddThreat :386 (evaluateThreatVictimState) or on a taunt-aura
	// change on the victim (tauntSuppressedTail) — C++ has no
	// timer-based promotion — except on the offline-to-online return,
	// where ThreatReference::UpdateOffline (ThreatManager.cpp:64-80)
	// recomputes the state and the refresh promotes with it. A condition
	// observed while the victim taunts is recorded in suppressDeferred
	// instead, so the refresh does not re-suppress on the tick after the
	// taunt lapses (see threatSuppressedSet). The offline leg is
	// modeled below, fed only by callers that evaluate a ShouldBeOffline
	// arm with motion context (see SetOfflineSet).
	suppressed map[uint64]bool
	// suppressDeferred records, per victim, that a ShouldBeSuppressed
	// condition (immunity, confuse, breakable stun) was observed while
	// the victim was taunting this owner. C++ consumes such an arrival
	// without effect — the aura-apply EvaluateSuppressed(false)
	// (ThreatManager.cpp:290-304) reads ShouldBeSuppressed false for a
	// taunting victim (:112-115) — and no later event re-evaluates the
	// ref until the next suppress-triggering aura apply on the victim,
	// so the victim stays ONLINE after the taunt lapses even though the
	// condition persists. The combat-tick wholesale refresh would
	// otherwise re-suppress on the tick after the taunt lapses, so a
	// set bit holds the ref online until the condition is observed
	// absent (its aura expired — a later fresh apply suppresses again)
	// or the immunity-apply hook (SuppressVictim) fires. A set bit
	// implies an online ref: it is dropped whenever the ref is
	// suppressed, promoted, or purged.
	suppressDeferred map[uint64]bool
	// offline mirrors ThreatReference ONLINE_STATE_OFFLINE
	// (ThreatManager.h:256): victims whose ShouldBeOffline arm
	// currently fails. Pure data like suppressed — the manager never
	// evaluates visibility itself; the combat tick refreshes this set
	// from the phase arm (threatPhaseOfflineSet) unioned with the
	// CanDetect detect arms (threatDetectOfflineSet), the P3 arms
	// (threatAcceptableOfflineSet, threatAttackOfflineSet,
	// threatFlagsOfflineSet) and the CanSeeOrDetect head arms
	// (threatHeadOfflineSet), and later legs add their own arms to
	// that union. A victim absent here is online.
	offline map[uint64]bool
	// needClientUpdate mirrors ThreatManager::_needClientUpdate
	// (set at ThreatManager.cpp:49/61/141/793, consumed at 522-525):
	// any threat value change that does not switch the victim (AddThreat,
	// ScaleThreat, taunt-state swap, new threat ref) marks the list dirty,
	// and the next Update tick consumes it (SMSG_THREAT_UPDATE when the
	// victim is unchanged, SMSG_HIGHEST_THREAT_UPDATE when it switched).
	needClientUpdate bool
	// redirectRegistry mirrors ThreatManager::_redirectRegistry
	// (ThreatManager.h): (spellId, victim) -> pct, populated by
	// SPELL_EFFECT_REDIRECT_THREAT (Spell::EffectRedirectThreat,
	// SpellEffects.cpp:5411-5421) on the casting unit's manager and
	// cleared when the registering spell's aura is removed
	// (ThreatManager::UnregisterRedirectThreat, ThreatManager.cpp:727-753).
	// The session side carries the same model on the player
	// (redirectThreatRegistry, server.go:848-860); this is the creature
	// twin — the 4286b500 effect parity census noted RedirectThreat as
	// "genuinely caster-agnostic but no creature-side model/consumer
	// in-tree (session-only registries)".
	redirectRegistry map[uint32]map[uint64]uint32
	// redirectInfo mirrors ThreatManager::_redirectInfo
	// (ThreatManager.cpp:829-845): the flattened, percent-capped view of
	// the registry, rebuilt by UpdateRedirectInfo on every register /
	// unregister. Read through redirectInfoSnapshot, which copies under
	// tm.mu.
	redirectInfo []redirectThreatTarget
}

// motionCanHaveThreatList mirrors ThreatManager::CanHaveThreatList
// (ThreatManager.cpp:156-179) leg by leg: only creatures keep a list;
// pets (motionIsPet, the IsPet twin), totems (motion.IsTotem, the
// Unit::IsTotem twin — Totem.cpp:34 stamps UNIT_MASK_TOTEM on the Totem
// class, so every totem motion carries it) and triggers
// (creatureFlagExtraTrigger, the CREATURE_FLAG_EXTRA_TRIGGER twin) do
// not; and a TempSummon loses its list ONLY when it carries the MINION or
// GUARDIAN mask AND its summoner is a player. Go stamps both mask bits
// (IsGuardian + IsMinion, summonPropertiesMasks — the Map::SummonCreature
// rule, Object.cpp:1897-1947); the minion-only shapes (VEHICLE control,
// PUPPET control, MINIPET title) close the earlier residual that left
// them list-holding. The summoner is read off CreatedByGUID — the stable
// TempSummon creator stamp — not OwnerGUID: charm overwrites OwnerGUID with the
// charmer (creaturemotion.go:3491, restored :3579), so an OwnerGUID test
// wrongly excluded every creature-summoned add and every plain
// TempSummon (mask SUMMON keeps its list for any summoner), while the
// old Charmed carve-out is subsumed by the structural rule — a charmed
// pet is still excluded by PetID, a charmed player-summoned guardian by
// its creator, and a charmed wild creature keeps its list, all as C++.
func motionCanHaveThreatList(motion *creatureMotion) bool {
	if motion == nil {
		return true
	}
	if motionIsPet(motion) {
		return false
	}
	if motion.IsTotem {
		return false
	}
	if motion.FlagsExtra&creatureFlagExtraTrigger != 0 {
		return false
	}
	if motion.IsTempSummon && (motion.IsGuardian || motion.IsMinion) && motion.CreatedByGUID != 0 && uint16(motion.CreatedByGUID>>48) == 0 {
		return false
	}
	return true
}

// NewThreatManager initializes a ThreatManager for a creature motion,
// caching the owner's CanHaveThreatList answer like C++'s Initialize()
// (ThreatManager.cpp:194-197). A nil motion keeps the historical default.
func NewThreatManager(motion *creatureMotion) *ThreatManager {
	var ownerGUID uint64
	if motion != nil {
		ownerGUID = motion.GUID
	}
	return &ThreatManager{
		ownerGUID:              ownerGUID,
		ownerCanHaveThreatList: motionCanHaveThreatList(motion),
		updateTimerMs:          threatUpdateIntervalMs,
		entries:                make(map[uint64]float32),
		tauntExpiry:            make(map[uint64]time.Time),
		tauntOrder:             make(map[uint64]uint64),
		tempMods:               make(map[uint64]int32),
		offline:                make(map[uint64]bool),
	}
}

// effectiveThreatLocked returns the victim's effective threat —
// ThreatReference::GetThreat (ThreatManager.h:260): the base amount plus
// the SPELL_AURA_MOD_TOTAL_THREAT temp modifier, floored at zero. The
// modifier is an additive constant per victim (all of the victim's refs on
// this list share it — ThreatManager::UpdateMyTempModifiers sets every
// _threatenedByMe ref to the same mod), so it re-ranks victims only via
// the floor. Callers hold tm.mu.
func (tm *ThreatManager) effectiveThreatLocked(victim uint64) float32 {
	threat := tm.entries[victim] + float32(tm.tempMods[victim])
	if threat < 0 {
		return 0
	}
	return threat
}

// SetTempModifier sets the victim's SPELL_AURA_MOD_TOTAL_THREAT additive
// modifier (ThreatReference::_tempModifier). Mirrors
// ThreatManager::UpdateMyTempModifiers (ThreatManager.cpp:699-718): it runs
// only over existing refs, so a victim with no entry keeps the constructor
// default 0 until an aura apply/remove/change recomputes it. C++ re-heapifies
// the sorted list on change (HeapNotifyIncreased/Decreased); Go's Update tick
// re-runs reselectVictimLocked every second, which is the same cadence as
// C++'s UpdateVictim-driven ReselectVictim, so no eager switch is needed.
func (tm *ThreatManager) SetTempModifier(victim uint64, mod int32) {
	if victim == 0 {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if _, ok := tm.entries[victim]; !ok {
		return
	}
	if mod == 0 {
		delete(tm.tempMods, victim)
		return
	}
	tm.tempMods[victim] = mod
}

// HasThreatEntry reports whether victim has a threat reference on this list,
// the ThreatManager::IsThreatenedBy twin (ThreatManager.h): the reference
// set, not the value, is the engaged test — a Unit::EngageWithTarget seed
// (0.0f) creates the entry, so GetThreat alone cannot tell a seeded entry
// from an absent victim (both read 0).
func (tm *ThreatManager) HasThreatEntry(victim uint64) bool {
	if tm == nil || victim == 0 {
		return false
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	_, ok := tm.entries[victim]
	return ok
}

// RegisterRedirectThreat mirrors ThreatManager::RegisterRedirectThreat
// (ThreatManager.cpp:727-731): (spellId, victim) -> pct on this manager's
// registry, followed by the UpdateRedirectInfo flatten. The session twin
// is registerRedirectThreat (spell_threat.go:24).
func (tm *ThreatManager) RegisterRedirectThreat(spellID uint32, victimGUID uint64, pct uint32) {
	if tm == nil || victimGUID == 0 || pct == 0 {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.redirectRegistry == nil {
		tm.redirectRegistry = make(map[uint32]map[uint64]uint32)
	}
	victims := tm.redirectRegistry[spellID]
	if victims == nil {
		victims = make(map[uint64]uint32)
		tm.redirectRegistry[spellID] = victims
	}
	victims[victimGUID] = pct
	tm.flattenRedirectInfoLocked()
}

// UnregisterRedirectThreat mirrors ThreatManager::UnregisterRedirectThreat
// (uint32) (ThreatManager.cpp:733-740): drops every victim under a spell
// id. The session twin is unregisterRedirectThreat (spell_threat.go:44).
func (tm *ThreatManager) UnregisterRedirectThreat(spellID uint32) {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.redirectRegistry == nil {
		return
	}
	delete(tm.redirectRegistry, spellID)
	tm.flattenRedirectInfoLocked()
}

// UnregisterRedirectThreatVictim mirrors
// ThreatManager::UnregisterRedirectThreat(uint32, ObjectGuid)
// (ThreatManager.cpp:742-753): drops one victim under a spell id, e.g. the
// Vigilance (50720) aura remove unregistering (59665, warrior) from the
// vigilance target's manager (spell_warrior.cpp:1128). The session twin is
// unregisterRedirectThreatVictim (spell_threat.go:66).
func (tm *ThreatManager) UnregisterRedirectThreatVictim(spellID uint32, victimGUID uint64) {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	victims, ok := tm.redirectRegistry[spellID]
	if !ok {
		return
	}
	delete(victims, victimGUID)
	if len(victims) == 0 {
		delete(tm.redirectRegistry, spellID)
	}
	tm.flattenRedirectInfoLocked()
}

// flattenRedirectInfoLocked mirrors ThreatManager::UpdateRedirectInfo
// (ThreatManager.cpp:829-845): every (spell, victim) pair contributes
// min(100-total, pct), the total capped at 100. C++ iterates std::map
// (key-sorted); Go sorts by spell id then victim for determinism. The
// session twin is flattenRedirectThreatInfoLocked (spell_threat.go:87).
// Caller holds tm.mu.
func (tm *ThreatManager) flattenRedirectInfoLocked() {
	tm.redirectInfo = tm.redirectInfo[:0]
	if len(tm.redirectRegistry) == 0 {
		return
	}
	spellIDs := make([]uint32, 0, len(tm.redirectRegistry))
	for spellID := range tm.redirectRegistry {
		spellIDs = append(spellIDs, spellID)
	}
	sort.Slice(spellIDs, func(i, j int) bool { return spellIDs[i] < spellIDs[j] })
	var total uint32
	for _, spellID := range spellIDs {
		victims := tm.redirectRegistry[spellID]
		guids := make([]uint64, 0, len(victims))
		for guid := range victims {
			guids = append(guids, guid)
		}
		sort.Slice(guids, func(i, j int) bool { return guids[i] < guids[j] })
		for _, guid := range guids {
			thisPct := victims[guid]
			if total < 100 && thisPct > 100-total {
				thisPct = 100 - total
			}
			if thisPct == 0 {
				continue
			}
			tm.redirectInfo = append(tm.redirectInfo, redirectThreatTarget{spellID: spellID, victim: guid, pct: thisPct})
			total += thisPct
			if total == 100 {
				return
			}
		}
	}
}

// redirectInfoSnapshot returns a copy of the flattened redirect info
// under tm.mu, for consumption outside the manager lock (the split in
// creatureAddThreatWithRedirect resolves victims and adds shares after
// the copy, like the session splitThreatRedirects).
func (tm *ThreatManager) redirectInfoSnapshot() []redirectThreatTarget {
	if tm == nil {
		return nil
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	info := make([]redirectThreatTarget, len(tm.redirectInfo))
	copy(info, tm.redirectInfo)
	return info
}

// OwnerCanHaveThreatList reports the cached ThreatManager::CanHaveThreatList
// answer for the owner. Damage funnels consult it before consuming redirect
// registries or switching victims: C++ runs those arms inside AddThreat,
// after the !CanHaveThreatList() early return (ThreatManager.cpp:328-339).
func (tm *ThreatManager) OwnerCanHaveThreatList() bool {
	if tm == nil {
		return true
	}
	return tm.ownerCanHaveThreatList
}

// FixateTarget mirrors ThreatManager::FixateTarget (ThreatManager.cpp:494-506):
// a script-fixated victim already on the threat list becomes the preferred
// victim; a zero or unknown victim clears the fixate.
func (tm *ThreatManager) FixateTarget(victim uint64) {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if victim != 0 {
		if _, ok := tm.entries[victim]; ok {
			tm.fixateGUID = victim
			return
		}
	}
	tm.fixateGUID = 0
}

// GetFixateTarget mirrors ThreatManager::GetFixateTarget (ThreatManager.cpp:508-513).
func (tm *ThreatManager) GetFixateTarget() uint64 {
	if tm == nil {
		return 0
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.fixateGUID
}

// ApplyTaunt records a MOD_TAUNT aura apply on the owner by the given caster,
// the Go half of AuraEffect::HandleModTaunt -> ThreatManager::TauntUpdate
// (SpellAuraEffects.cpp:2772-2781, ThreatManager.cpp:439-458). C++ keys the
// taunt state per threat reference and rebuilds it from the owner's live
// MOD_TAUNT aura effects; Go keys it per victim GUID with the aura's expiry,
// which the Update tick re-evaluates. The EvaluateSuppressed(true) tail of
// TauntUpdate (:459) iterates _threatenedByMe — the owner as a victim on
// OTHER lists (ThreatManager.h:219) — and it never touches a ref on the
// owner's own list: a suppressed ref stays suppressed through a taunt
// until AddThreat :386 promotes it (evaluateThreatVictimState), a taunt
// aura is applied to or removed from the victim (tauntSuppressedTail),
// or the ref returns from offline. The tick refresh preserves the
// stored flag for taunted victims (threatSuppressedSet).
// A non-positive duration means the aura carries no duration: the state lives
// until the aura is removed.
func (tm *ThreatManager) ApplyTaunt(victim uint64, durationMs uint32) {
	if tm == nil || victim == 0 {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.tauntExpiry == nil {
		tm.tauntExpiry = make(map[uint64]time.Time)
	}
	if tm.tauntOrder == nil {
		tm.tauntOrder = make(map[uint64]uint64)
	}
	if durationMs > 0 {
		tm.tauntExpiry[victim] = time.Now().Add(time.Duration(durationMs) * time.Millisecond)
	} else {
		tm.tauntExpiry[victim] = time.Time{}
	}
	// TauntUpdate (ThreatManager.cpp:439-458) assigns TAUNT_STATE_TAUNT,
	// then state++ per MOD_TAUNT aura effect in application order — the
	// most recently applied taunt sorts first. A re-apply (new aura)
	// takes a fresh sequence, matching C++'s per-effect map overwrite.
	tm.tauntSeq++
	tm.tauntOrder[victim] = tm.tauntSeq
	// The taunt-state swap marks the client list dirty
	// (ThreatReference::UpdateTauntState, ThreatManager.cpp:141).
	tm.needClientUpdate = true
}

// ClearTaunt drops one caster's taunt state, the remove arm of
// AuraEffect::HandleModTaunt -> ThreatManager::TauntUpdate.
func (tm *ThreatManager) ClearTaunt(victim uint64) {
	if tm == nil || victim == 0 {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	delete(tm.tauntExpiry, victim)
	delete(tm.tauntOrder, victim)
	// The taunt-state clear marks the client list dirty
	// (ThreatReference::UpdateTauntState, ThreatManager.cpp:141).
	tm.needClientUpdate = true
}

// Taunt-state levels for ThreatReference::_taunted
// (ThreatManager.h:255): TAUNT > NONE > DETAUNT in CompareReferencesLT
// (ThreatManager.cpp:601-602).
const (
	tauntStateDetaunt = 0
	tauntStateNone    = 1
	tauntStateTaunt   = 2
)

// ApplyDetaunt records a MOD_DETAUNT aura apply on the owner's list, the
// detaunt half of AuraEffect::HandleModDetaunt ->
// ThreatManager::TauntUpdate (SpellAuraEffects.cpp:2785-2797,
// ThreatManager.cpp:439-458): ThreatReference::UpdateTauntState
// (ThreatManager.cpp:125-129) demotes a ref to DETAUNT when the victim
// carries a MOD_DETAUNT aura cast by the owner. A taunted victim stays
// TAUNT: the demotion only fires for a state below TAUNT, resolved at
// read time by tauntStateLocked. Like ApplyTaunt the state is keyed per
// victim GUID with the aura's expiry and lives until the aura is
// removed; a ref created after the aura applied reads the stored state,
// where C++ starts a new ref at NONE until the next TauntUpdate — the
// same accepted divergence as the taunt model.
func (tm *ThreatManager) ApplyDetaunt(victim uint64, durationMs uint32) {
	if tm == nil || victim == 0 {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.detauntExpiry == nil {
		tm.detauntExpiry = make(map[uint64]time.Time)
	}
	if durationMs > 0 {
		tm.detauntExpiry[victim] = time.Now().Add(time.Duration(durationMs) * time.Millisecond)
	} else {
		tm.detauntExpiry[victim] = time.Time{}
	}
	// The taunt-state swap marks the client list dirty
	// (ThreatReference::UpdateTauntState, ThreatManager.cpp:141).
	tm.needClientUpdate = true
}

// ClearDetaunt drops one victim's detaunt state, the remove arm of
// AuraEffect::HandleModDetaunt -> ThreatManager::TauntUpdate.
func (tm *ThreatManager) ClearDetaunt(victim uint64) {
	if tm == nil || victim == 0 {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	delete(tm.detauntExpiry, victim)
	// The taunt-state clear marks the client list dirty
	// (ThreatReference::UpdateTauntState, ThreatManager.cpp:141).
	tm.needClientUpdate = true
}

// isDetauntedLocked reports whether the victim holds a live detaunt
// state, lazily expiring elapsed auras. Callers hold tm.mu.
func (tm *ThreatManager) isDetauntedLocked(victim uint64) bool {
	exp, ok := tm.detauntExpiry[victim]
	if !ok {
		return false
	}
	if !exp.IsZero() && time.Now().After(exp) {
		delete(tm.detauntExpiry, victim)
		return false
	}
	return true
}

// IsDetaunted reports whether the victim holds a live detaunt state.
func (tm *ThreatManager) IsDetaunted(victim uint64) bool {
	if tm == nil || victim == 0 {
		return false
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.isDetauntedLocked(victim)
}

// tauntStateLocked returns the victim's CompareReferencesLT taunt-state
// level: TAUNT (2) plus its TauntUpdate application sequence when a live
// MOD_TAUNT aura names it — the most recently applied taunt sorts first
// (ThreatManager.cpp:439-458, 593-601) — DETAUNT (0) when a live
// MOD_DETAUNT aura from the owner names it and no taunt does, NONE (1)
// otherwise. A taunt with no recorded sequence reads plain TAUNT (2).
// Callers hold tm.mu.
func (tm *ThreatManager) tauntStateLocked(victim uint64) int {
	if tm.isTauntedLocked(victim) {
		return tauntStateTaunt + int(tm.tauntOrder[victim])
	}
	if tm.isDetauntedLocked(victim) {
		return tauntStateDetaunt
	}
	return tauntStateNone
}

// applyCreatureTaunt bridges a MOD_TAUNT aura apply on a creature into its
// threat manager's taunt state (AuraEffect::HandleModTaunt,
// SpellAuraEffects.cpp:2772-2781 -> ThreatManager::TauntUpdate,
// ThreatManager.cpp:439-458). A creature with no threat manager is a no-op,
// matching C++ (TauntUpdate over an empty threat list records nothing).
// The TauntUpdate :459 tail runs after the state write
// (tauntSuppressedTail). The tail — but not the state write — is
// gated on CanHaveThreatList, mirroring HandleModTaunt's early return
// (SpellAuraEffects.cpp:2779): pets, totems and player-summoned
// minions/guardians have no threat list, so a taunt aura on them runs
// no tail — without the gate the tail would promote a pet's refs on
// other lists where C++ leaves them suppressed. The state write stays
// ungated: tauntExpiry doubles as the creature-wide MOD_TAUNT-aura
// signal for the leash leg (HasAnyTaunt, Creature.cpp:2589), which
// C++ reads off the aura itself, not the threat manager. Charmed
// creatures keep their lists and pass the gate.
func (s *Server) applyCreatureTaunt(key creatureAuraKey, casterGUID uint64, durationMs uint32) {
	if s == nil || key.GUID == 0 || casterGUID == 0 {
		return
	}
	motion := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if motion == nil || motion.ThreatMgr == nil {
		return
	}
	motion.ThreatMgr.ApplyTaunt(casterGUID, durationMs)
	if motionCanHaveThreatList(motion) {
		s.tauntSuppressedTail(key, motion)
	}
}

// clearCreatureTaunt bridges a MOD_TAUNT aura removal into the threat
// manager, the remove arm of AuraEffect::HandleModTaunt. The TauntUpdate
// :459 tail runs after the state clear (tauntSuppressedTail): a taunt
// aura expiring on the victim re-evaluates its refs on other lists too.
func (s *Server) clearCreatureTaunt(key creatureAuraKey, casterGUID uint64) {
	if s == nil || key.GUID == 0 || casterGUID == 0 {
		return
	}
	motion := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if motion == nil || motion.ThreatMgr == nil {
		return
	}
	motion.ThreatMgr.ClearTaunt(casterGUID)
	if motionCanHaveThreatList(motion) {
		s.tauntSuppressedTail(key, motion)
	}
}

// applyCreatureDetaunt bridges a MOD_DETAUNT aura apply into the AURA
// CASTER's threat manager, the Go half of AuraEffect::HandleModDetaunt
// (SpellAuraEffects.cpp:2785-2797 -> ThreatManager::TauntUpdate,
// ThreatManager.cpp:439-458). The owner is the caster, the victim the
// aura target: each ref whose victim carries a MOD_DETAUNT aura cast by
// the owner demotes to DETAUNT (ThreatReference::UpdateTauntState,
// ThreatManager.cpp:125-129). C++ early-returns when the caster cannot
// have a threat list (:2794), so the whole update — state write and
// :459 tail — is gated on motionCanHaveThreatList; unlike the taunt
// write there is no leash consumer of detaunt state, so no ungated leg.
// A player caster resolves to no motion and no-ops: it has no threat
// list, and the :459 tail is a provable no-op for it — a MOD_DETAUNT
// aura is not a ShouldBeSuppressed leg (ThreatManager.cpp:112-121), so
// no ref on any other list changes state on this trigger;
// lapsed-condition promotion for player casters rides AddThreat :386,
// the offline return, or a taunt-aura change, as for every other
// non-taunt trigger. The tail runs for a creature caster keyed on the
// caster as a victim on other lists, mirroring applyCreatureTaunt.
func (s *Server) applyCreatureDetaunt(mapID, instanceID uint32, casterGUID, victimGUID uint64, durationMs uint32) {
	if s == nil || casterGUID == 0 || victimGUID == 0 {
		return
	}
	motion := s.findCreatureMotion(mapID, instanceID, casterGUID)
	if motion == nil || motion.ThreatMgr == nil {
		return
	}
	if !motionCanHaveThreatList(motion) {
		return
	}
	motion.ThreatMgr.ApplyDetaunt(victimGUID, durationMs)
	s.tauntSuppressedTail(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: casterGUID}, motion)
}

// clearCreatureDetaunt bridges a MOD_DETAUNT aura removal, the remove
// arm of AuraEffect::HandleModDetaunt: the victim's ref returns to NONE
// (or TAUNT, when a live MOD_TAUNT aura still names it — resolved at
// read time by tauntStateLocked).
func (s *Server) clearCreatureDetaunt(mapID, instanceID uint32, casterGUID, victimGUID uint64) {
	if s == nil || casterGUID == 0 || victimGUID == 0 {
		return
	}
	motion := s.findCreatureMotion(mapID, instanceID, casterGUID)
	if motion == nil || motion.ThreatMgr == nil {
		return
	}
	if !motionCanHaveThreatList(motion) {
		return
	}
	motion.ThreatMgr.ClearDetaunt(victimGUID)
	s.tauntSuppressedTail(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: casterGUID}, motion)
}

// tauntSuppressedTail runs the EvaluateSuppressed(true) tail of
// ThreatManager::TauntUpdate (ThreatManager.cpp:439-459, :290-304): when
// a taunt aura on the victim is applied or removed, the victim's refs as
// a victim on OTHER lists are re-evaluated — a suppressed ref whose
// victim no longer ShouldBeSuppressed promotes to ONLINE, and an online
// ref that now ShouldBeSuppressed suppresses. This is the promotion the
// suppress-only tick refresh cannot do (tick 180): a lapsed condition,
// or a taunt state gained on another list, promotes here, at AddThreat
// :386 (evaluateThreatVictimState), or on the offline return — never on
// the timer. No victim->owners reverse index is maintained: Go has no
// _threatenedByMe (ThreatManager.h:219) — entries are installed and
// purged at dozens of AddThreat/RemoveThreat/clear sites under mixed
// lock order, so a maintained index would be a second source of truth
// with lock-order risk for a narrow tail. The owner set is the
// motion-map sweep the threat fan-outs already use
// (suppressThreatForSchoolImmuneVictim /
// suppressThreatForControlledVictim): snapshot the map/instance
// motions under motionMu, then evaluate each owner outside it, so the
// tail takes motionMu only for the snapshot and tm.mu/auraMu
// sequentially per owner. Offline refs are skipped — C++ checks
// IsOnline()/IsSuppressed(), and an offline ref is neither. The
// detaunt half calls this too, keyed on the aura caster
// (applyCreatureDetaunt/clearCreatureDetaunt): a MOD_DETAUNT apply or
// remove runs the caster's TauntUpdate, whose :459 tail is this sweep.
func (s *Server) tauntSuppressedTail(key creatureAuraKey, victim *creatureMotion) {
	if s == nil || victim == nil || key.GUID == 0 {
		return
	}
	s.motionMu.Lock()
	motions := make([]*creatureMotion, 0, len(s.motionMapLocked(key.Map, key.InstanceID)))
	for _, m := range s.motionMapLocked(key.Map, key.InstanceID) {
		if m != nil {
			motions = append(motions, m)
		}
	}
	s.motionMu.Unlock()
	for _, m := range motions {
		if m == nil || m.GUID == key.GUID || m.ThreatMgr == nil {
			continue
		}
		// _threatenedByMe refs can only exist on threat-list-capable
		// creatures (ThreatManager.cpp:156-179); owned pet/summon
		// motions never hold one, but charmed creatures keep theirs.
		if !motionCanHaveThreatList(m) {
			continue
		}
		if !m.ThreatMgr.HasVictim(key.GUID) {
			continue
		}
		if m.ThreatMgr.IsOffline(key.GUID) {
			continue
		}
		if m.ThreatMgr.IsSuppressed(key.GUID) {
			if !s.threatVictimSuppressed(m, key.GUID, nil, victim) {
				m.ThreatMgr.PromoteSuppressedVictim(key.GUID)
			}
			continue
		}
		if s.threatVictimSuppressed(m, key.GUID, nil, victim) {
			m.ThreatMgr.SuppressVictim(key.GUID)
		}
	}
}

// isSuppressedLocked reports whether the victim's reference is suppressed
// on this list: a pure stored-flag read of ThreatReference::IsSuppressed
// (ThreatManager.h:263, _online == ONLINE_STATE_SUPPRESSED). The taunt
// exemption of ShouldBeSuppressed (ThreatManager.cpp:112-115) lives in
// the evaluators, not in this read — no EvaluateSuppressed call ever
// touches a ref on this list for a taunt on the OWNER (it iterates
// _threatenedByMe, ThreatManager.h:219; the TauntUpdate :459 tail runs it
// on the taunted victim's manager), so a suppressed ref stays suppressed
// through a taunt until AddThreat :386 promotes it
// (evaluateThreatVictimState) or a taunt aura change on the victim runs
// the tail (tauntSuppressedTail). Callers hold tm.mu.
func (tm *ThreatManager) isSuppressedLocked(victim uint64) bool {
	return tm.suppressed[victim]
}

// SuppressVictim marks the victim's reference suppressed on this list,
// the per-list half of ThreatManager::EvaluateSuppressed
// (ThreatManager.cpp:290-304) as called from
// AuraEffect::HandleAuraModSchoolImmunity apply
// (SpellAuraEffects.cpp:3192), AuraEffect::HandleAuraModDmgImmunity
// apply (:3212), and the HandleModConfuse /
// HandleAuraModStun applies (:2812/:2834, via
// suppressThreatForControlledVictim). Only an existing entry is marked;
// the current victim switches on the next Update tick, matching C++
// UpdateVictim cadence (no eager reselect here). A victim that meets no
// ShouldBeSuppressed leg on the attacker's list is never marked — the
// caller gates on the immunity, confuse or breakable-stun leg. A taunting
// victim is not marked either — C++'s aura-apply EvaluateSuppressed
// reads ShouldBeSuppressed false for a taunter — but the arrival is
// recorded in suppressDeferred so the tick refresh holds the ref
// online past the taunt; a fresh apply on a non-taunting victim
// clears any deferral (see threatSuppressedSet).
func (tm *ThreatManager) SuppressVictim(victim uint64) {
	if tm == nil || victim == 0 {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if _, ok := tm.entries[victim]; !ok {
		return
	}
	if tm.isTauntedLocked(victim) {
		// A suppress condition arriving mid-taunt is consumed without
		// effect in C++ (ShouldBeSuppressed :112-115) — record the
		// deferral so the tick refresh does not suppress on the tick
		// after the taunt lapses. A stored suppressed flag needs no
		// deferral: AddThreat :386 owns its promotion.
		if !tm.isSuppressedLocked(victim) {
			if tm.suppressDeferred == nil {
				tm.suppressDeferred = make(map[uint64]bool)
			}
			tm.suppressDeferred[victim] = true
		}
		return
	}
	// A fresh apply on a non-taunting victim is a suppress-triggering
	// event: it ends any deferral from a condition gained during an
	// earlier taunt.
	delete(tm.suppressDeferred, victim)
	if tm.suppressed == nil {
		tm.suppressed = make(map[uint64]bool)
	}
	if !tm.suppressed[victim] {
		tm.suppressed[victim] = true
		tm.needClientUpdate = true
	}
}

// isOfflineLocked reports whether the victim's reference is offline.
// Unlike suppressed, taunt does not rescue an offline victim:
// ShouldBeOffline (ThreatManager.cpp:101-110) carries no taunt
// exception. Callers hold tm.mu.
func (tm *ThreatManager) isOfflineLocked(victim uint64) bool {
	return tm.offline[victim]
}

// IsOffline reports whether the victim is currently flagged offline on
// this list. Callers outside tm.mu (the combat tick's switch-to-0 arm)
// use it to tell an offline-driven null reselect from a suppressed one.
func (tm *ThreatManager) IsOffline(victim uint64) bool {
	if tm == nil || victim == 0 {
		return false
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.offline[victim]
}

// IsSuppressed reports whether the victim's reference is suppressed on
// this list, the stored-flag read of ThreatReference::IsSuppressed
// (ThreatManager.h:263). A taunted victim with a stored suppressed flag
// still reads suppressed: the ShouldBeSuppressed taunt exemption
// (ThreatManager.cpp:112-115) only makes the evaluators return false,
// so the :386 promotion in evaluateThreatVictimState fires on the next
// threat the victim causes.
func (tm *ThreatManager) IsSuppressed(victim uint64) bool {
	if tm == nil || victim == 0 {
		return false
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.isSuppressedLocked(victim)
}

// IsSuppressDeferred reports whether the victim's reference carries a
// mid-taunt suppress deferral (see suppressDeferred): a condition was
// observed while the victim taunted this owner, so the tick refresh
// holds the ref online until the condition lapses or a
// suppress-triggering aura apply fires.
func (tm *ThreatManager) IsSuppressDeferred(victim uint64) bool {
	if tm == nil || victim == 0 {
		return false
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.suppressDeferred[victim]
}

// PromoteSuppressedVictim clears the suppressed flag on an existing entry,
// the synchronous promotion of ThreatManager::AddThreat
// (ThreatManager.cpp:379-393): a suppressed ref whose victim no longer
// ShouldBeSuppressed goes ONLINE and its amount lands. Entry-gated like
// SuppressVictim; Go sorts the threat list on read, so there is no heap
// to notify (HeapNotifyIncreased), and the client list carries suppressed
// refs, so no client update is marked here — the following AddThreat
// marks it on a nonzero add.
func (tm *ThreatManager) PromoteSuppressedVictim(victim uint64) {
	if tm == nil || victim == 0 {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if _, ok := tm.entries[victim]; !ok {
		return
	}
	delete(tm.suppressed, victim)
	delete(tm.suppressDeferred, victim)
}

// EntryGUIDs returns a snapshot of the entry GUIDs, for callers that
// evaluate a ShouldBeOffline arm per victim (the combat tick's phase
// evaluator). Callers hold no tm.mu across the evaluation.
func (tm *ThreatManager) EntryGUIDs() []uint64 {
	if tm == nil {
		return nil
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	guids := make([]uint64, 0, len(tm.entries))
	for guid := range tm.entries {
		guids = append(guids, guid)
	}
	return guids
}

// SetOfflineSet replaces the offline flag set wholesale with the
// caller's fresh evaluation. Unknown GUIDs are dropped: a victim with
// no entry cannot be a pick, and a stale flag must not survive the
// victim's re-phase. Like SuppressVictim this marks no client update:
// the broadcast sites read the filtered SortedEntriesAvailable on the
// next tick, so dirtying here would broadcast an unchanged list.
func (tm *ThreatManager) SetOfflineSet(off map[uint64]bool) {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	next := make(map[uint64]bool, len(off))
	for guid := range off {
		if _, ok := tm.entries[guid]; ok {
			next[guid] = true
		}
	}
	tm.offline = next
}

// SetSuppressedSet replaces the suppressed flag set wholesale with the
// caller's fresh evaluation (threatSuppressedSet, refreshed on the
// combat step tick), and replaces the suppressDeferred set with the
// caller's fresh deferral evaluation in the same lock step, so the
// two maps can never disagree across a tick. Unknown GUIDs are
// dropped like SetOfflineSet. A victim absent here is online: its
// amounts accrue again and it sorts as online in victim selection.
// Like SetOfflineSet this marks no client update: the broadcast sites
// read the filtered SortedEntriesAvailable on the next tick.
func (tm *ThreatManager) SetSuppressedSet(sup, deferred map[uint64]bool) {
	if tm == nil {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	next := make(map[uint64]bool, len(sup))
	for guid := range sup {
		if _, ok := tm.entries[guid]; ok {
			next[guid] = true
		}
	}
	tm.suppressed = next
	nextDef := make(map[uint64]bool, len(deferred))
	for guid := range deferred {
		if _, ok := tm.entries[guid]; ok {
			nextDef[guid] = true
		}
	}
	tm.suppressDeferred = nextDef
}

// SeedNewVictimState stores a caller-evaluated offline/suppressed state
// for a victim with no entry yet, so the next AddThreat gates the first
// amount the way C++'s synchronous UpdateOffline does
// (ThreatManager.cpp:402-407). Pure data: the caller evaluated the state
// (see creatureAddThreat); the manager never evaluates visibility itself.
// A seed for a victim that already has an entry is a no-op — the combat
// tick refresh owns those flags — and a seed for a victim that never gets
// an entry is dropped by the next entry-gated SetOfflineSet /
// SetSuppressedSet refresh.
func (tm *ThreatManager) SeedNewVictimState(victim uint64, offline, suppressed bool) {
	if tm == nil || victim == 0 || (!offline && !suppressed) {
		return
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if _, ok := tm.entries[victim]; ok {
		return
	}
	if offline {
		tm.offline[victim] = true
	}
	if suppressed {
		if tm.suppressed == nil {
			tm.suppressed = make(map[uint64]bool)
		}
		tm.suppressed[victim] = true
	}
}

// threatPhaseOfflineSet runs the CanNeverSee phase arm of
// ThreatReference::ShouldBeOffline (ThreatManager.cpp:101-110, via
// Object.cpp CanNeverSee) over the owner's threat entries: a victim
// on a disjoint phase — or a foreign map/instance, via the NeverSees
// helpers' map arm — is offline. It reuses the scan's phase helpers
// (effective phase incl. the runtime 261 override, GM anywhere pass),
// so the threat leg cannot drift from the sight-scan gate. Victims
// that resolve to neither a player row nor a live motion stay online:
// C++ holds a live Unit for every ref, and Go drops logged-out /
// cross-map / dead victims on the death/logout/evade paths instead
// of flagging them here.
func (s *Server) threatPhaseOfflineSet(motion *creatureMotion, players []playerPos) map[uint64]bool {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return nil
	}
	byGUID := make(map[uint64]*session, len(players))
	for i := range players {
		if players[i].Sess != nil {
			byGUID[players[i].GUID] = players[i].Sess
		}
	}
	off := make(map[uint64]bool)
	for _, guid := range motion.ThreatMgr.EntryGUIDs() {
		if sess := byGUID[guid]; sess != nil && sess.player != nil {
			if s.spellGateCreatureNeverSeesPlayer(motion, sess) {
				off[guid] = true
			}
			continue
		}
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); vm != nil {
			if s.spellGateCreatureNeverSeesCreature(motion, vm) {
				off[guid] = true
			}
		}
	}
	return off
}

// threatDetectOfflineSet runs the CanDetect detect arms of
// ThreatReference::ShouldBeOffline (ThreatManager.cpp:101-110, via
// Object.cpp CanDetect :1664-1790, checkAlert=false) over the owner's
// threat entries: stalked-by-seer (Unit.cpp:8640), then the
// invisibility sums (:1688-1717), then stealth (:1719-1790). The seer
// is the CanDetect seer (canDetectSeerFor): a controlled owner judges
// through its charmer-or-owner (Object.cpp:1672-1676), and
// CanHaveThreatList (ThreatManager.cpp:156-179) excludes pets,
// totems and player-summoned minions but NOT charmed world creatures,
// so a mind-controlled threat owner judges through its charming
// player. The GuardAI CanSeeAlways arm (GuardAI.cpp:45-50, reached
// via the CanSeeOrDetect head :1581) rides on top: IsEngagedBy is
// IsThreatenedBy for a threat-list owner (Unit.h:1032), and every
// evaluated victim holds an entry, so a guard owner always sees a
// player-controlled victim — a player victim directly, a creature
// victim whose charmer-or-owner resolves to a player session. The
// scan helpers' TargetGUID guard proxy is NOT reused: it covers only
// the current target, while every entry victim is engaged.
// Unresolvable victims stay online, as in the phase evaluator.
func (s *Server) threatDetectOfflineSet(motion *creatureMotion, players []playerPos) map[uint64]bool {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return nil
	}
	byGUID := make(map[uint64]*session, len(players))
	for i := range players {
		if players[i].Sess != nil {
			byGUID[players[i].GUID] = players[i].Sess
		}
	}
	seer := s.canDetectSeerFor(motion)
	guard := motion.FlagsExtra&creatureFlagExtraGuard != 0
	off := make(map[uint64]bool)
	for _, guid := range motion.ThreatMgr.EntryGUIDs() {
		if sess := byGUID[guid]; sess != nil && sess.player != nil {
			if guard {
				continue
			}
			if seer.guid != 0 && sess.hasStalkedAuraFrom(seer.guid) {
				continue
			}
			if !s.seerCanDetectInvisibilityOfPlayer(seer, sess) || !s.seerCanDetectStealthOfPlayer(seer, sess) {
				off[guid] = true
			}
			continue
		}
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); vm != nil {
			if guard {
				if cg := creatureCharmerOrOwnerGUID(vm); cg != 0 {
					if cs := s.findSessionByGUID(cg); cs != nil && cs.player != nil {
						continue
					}
				}
			}
			if !s.creatureSightCanDetectCreature(motion, vm) {
				off[guid] = true
			}
		}
	}
	return off
}

// threatVehicleBlocked is the vehicle leg of Creature::_IsTargetAcceptable
// (Creature.cpp:2512) in the sight scan's form: an owner seated on a
// vehicle never accepts its own vehicle, nor a vehicle its own vehicle
// is seated on (nested vehicles), as a threat victim.
func (s *Server) threatVehicleBlocked(motion *creatureMotion, victimGUID uint64) bool {
	return s.vehicleBlocksVictim(motion, victimGUID, s.findCreatureMotion)
}

// threatVehicleBlockedLocked is threatVehicleBlocked for callers holding motionMu.
func (s *Server) threatVehicleBlockedLocked(motion *creatureMotion, victimGUID uint64) bool {
	return s.vehicleBlocksVictim(motion, victimGUID, s.findCreatureMotionLocked)
}

func (s *Server) vehicleBlocksVictim(motion *creatureMotion, victimGUID uint64, findMotion func(mapID, instanceID uint32, guid uint64) *creatureMotion) bool {
	if motion == nil || motion.VehicleGUID == 0 {
		return false
	}
	if motion.VehicleGUID == victimGUID {
		return true
	}
	// Nested leg: m_vehicle->GetBase()->IsOnVehicle(target) — the
	// base's own vehicle stamp, whether the base is a creature
	// motion or a player session.
	if base := findMotion(motion.Map, motion.InstanceID, motion.VehicleGUID); base != nil {
		return base.VehicleGUID == victimGUID
	}
	if baseSess := s.findSessionByGUID(motion.VehicleGUID); baseSess != nil && baseSess.player != nil {
		return baseSess.player.VehicleGUID == victimGUID
	}
	return false
}

// threatAcceptableOfflineSet runs the _IsTargetAcceptable arm of
// ThreatReference::ShouldBeOffline (ThreatManager.cpp:101-110, via
// Creature.cpp:2508-2536) over the owner's threat entries, in C++
// order: friendly, targetable, vehicle, died. The engaged/hostile tail
// passes for live entries (IsEngagedBy is IsThreatenedBy for a list
// owner), so it takes no code; only a turn — a faction or friendly
// flip, a targetability flag, a vehicle seat, a death — offlines.
// Targetable is isTargetableForAttack(false) (Unit.cpp:8504): the
// NON_ATTACKABLE/NOT_SELECTABLE flags plus the player GM arm; the
// UNIT_STATE_UNATTACKABLE arm has no Go model and is vacuous here.
// The died leg covers real deaths (whose entries the death paths
// should already have dropped) and feign death: feign zeroes threat
// but keeps the entry (ScaleThreat 0), so a feigning victim offlines
// for every owner except a guard (IsGuard + FEIGN_DEATH arm, guard bit
// 0x8000 per CreatureData.h:52). Creature victims carry no feign
// model beyond the generic aura store, which the same check reads.
func (s *Server) threatAcceptableOfflineSet(motion *creatureMotion, players []playerPos) map[uint64]bool {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return nil
	}
	byGUID := make(map[uint64]playerPos, len(players))
	for i := range players {
		byGUID[players[i].GUID] = players[i]
	}
	guard := motion.FlagsExtra&creatureFlagExtraGuard != 0
	off := make(map[uint64]bool)
	for _, guid := range motion.ThreatMgr.EntryGUIDs() {
		if s.creatureFriendlyToTarget(motion, guid) {
			off[guid] = true
			continue
		}
		// The owner's own vehicle is never an acceptable victim
		// (_IsTargetAcceptable, Creature.cpp:2512) — the direct arm
		// needs no victim state, so it is fed here for unresolvable
		// victims too; the nested-vehicle arm stays inside
		// threatVehicleBlocked's resolved branches.
		if motion.VehicleGUID != 0 && motion.VehicleGUID == guid {
			off[guid] = true
			continue
		}
		if row, ok := byGUID[guid]; ok && row.Sess != nil && row.Sess.player != nil {
			if row.Sess.player.UnitFlags&(unitFlagNonAttackable|unitFlagNotSelectable) != 0 || row.IsGM {
				off[guid] = true
				continue
			}
			if s.threatVehicleBlocked(motion, guid) {
				off[guid] = true
				continue
			}
			if row.IsDead || (row.Sess.hasAuraType(spellAuraFeignDeath) && !guard) {
				off[guid] = true
			}
			continue
		}
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); vm != nil {
			if vm.UnitFlags&(unitFlagNonAttackable|unitFlagNotSelectable) != 0 {
				off[guid] = true
				continue
			}
			if s.threatVehicleBlocked(motion, guid) {
				off[guid] = true
				continue
			}
			if vm.Health == 0 || (s.creatureHasAuraType(creatureAuraKeyForMotion(vm), spellAuraFeignDeath) && !guard) {
				off[guid] = true
			}
		}
	}
	return off
}

// threatHomeDistanceOK is the home-distance gate of CanCreatureAttack
// for a threat victim: the scan mirror (creatureSightHomeDistanceOK)
// skips player-charmed/owned callers outright, but C++ then measures
// from the charming/owning player (Creature.cpp:2601-2603), so that
// arm is computed here when the charmer-or-owner resolves to a player
// on this map's tick list; every other caller rides the mirror
// (dungeon, world-boss, recent-damage and taunt skips, creature-owner
// position, home fallback). An owner player missing from the tick
// list fails open, as for unresolvable victims everywhere in this
// evaluator family.
func (s *Server) threatHomeDistanceOK(motion *creatureMotion, players []playerPos, victimX, victimY, victimZ, victimReach float32) bool {
	if motion == nil {
		return false
	}
	if ownerGUID := creatureCharmerOrOwnerGUID(motion); ownerGUID != 0 {
		if sess := s.findSessionByGUID(ownerGUID); sess != nil && sess.player != nil {
			for i := range players {
				if players[i].GUID == ownerGUID && players[i].Sess != nil {
					limit := float32(s.visibilityRangeForMap(motion.Map))
					if limit > 133.3333 {
						limit = 133.3333
					}
					ownerReach := sess.player.CombatReach
					if ownerReach <= 0 {
						ownerReach = 1.5
					}
					limit += ownerReach + victimReach
					return float32(distance3D(players[i].X, players[i].Y, players[i].Z, victimX, victimY, victimZ)) <= limit
				}
			}
			return true
		}
	}
	return s.creatureSightHomeDistanceOK(motion, victimX, victimY, victimZ, victimReach)
}

// threatAttackOfflineSet runs the CanCreatureAttack arm of
// ThreatReference::ShouldBeOffline (ThreatManager.cpp:101-110, via
// Creature.cpp:2560-2608) over the owner's threat entries, in C++
// order: valid target, accessible place, AI attack, evade, home
// distance. IsInMap is resolver-guaranteed (player rows and creature
// motions come from this map/instance), so it takes no code. The
// valid-target leg reuses the sight-scan twins (IsValidAttackTarget's
// flag set and immune pairings); the BossAI boundary leg of
// CanAIAttack rides creatureBossBoundaryOK, as in the sight scan; the
// turret band reuses
// turretCanAIAttack, with a playerPos shim for creature victims the
// way the creature-victim scan builds one. Owner evade rides the
// motion Evading flag and victim evade the victim motion's, the same
// flags the assist-party evade leg already reads.
func (s *Server) threatAttackOfflineSet(motion *creatureMotion, players []playerPos) map[uint64]bool {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return nil
	}
	byGUID := make(map[uint64]playerPos, len(players))
	for i := range players {
		byGUID[players[i].GUID] = players[i]
	}
	off := make(map[uint64]bool)
	// Owner evade offlines every victim, including unresolvable ones:
	// CanCreatureAttack fails for the owner itself in evade mode
	// (Creature.cpp:2589-2591, "we cannot attack in evade mode"), so
	// the arm needs no victim state and is hoisted ahead of the loop
	// instead of living inside the resolved-victim branches.
	if motion.Evading {
		for _, guid := range motion.ThreatMgr.EntryGUIDs() {
			off[guid] = true
		}
		return off
	}
	for _, guid := range motion.ThreatMgr.EntryGUIDs() {
		if row, ok := byGUID[guid]; ok && row.Sess != nil && row.Sess.player != nil {
			victimReach := row.Sess.player.CombatReach
			if victimReach <= 0 {
				victimReach = 1.5
			}
			if playerSightVictimBlocked(motion, row.Sess.player.UnitFlags, row.Sess.player.UnitFlags&unitFlagPlayerControlled != 0) {
				off[guid] = true
				continue
			}
			if !s.creatureSightAccessiblePlaceOK(motion, row.X, row.Y, row.Z) {
				off[guid] = true
				continue
			}
			if !s.turretCanAIAttack(motion, row, float32(distance3D(motion.X, motion.Y, motion.Z, row.X, row.Y, row.Z))) {
				off[guid] = true
				continue
			}
			if !creatureBossBoundaryOK(motion, row.X, row.Y, row.Z) {
				off[guid] = true
				continue
			}
			if !s.threatHomeDistanceOK(motion, players, row.X, row.Y, row.Z, victimReach) {
				off[guid] = true
			}
			continue
		}
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); vm != nil {
			if creatureSightVictimBlocked(motion, vm) {
				off[guid] = true
				continue
			}
			if !s.creatureSightAccessiblePlaceOK(motion, vm.X, vm.Y, vm.Z) {
				off[guid] = true
				continue
			}
			shim := playerPos{Map: vm.Map, InstanceID: vm.InstanceID, GUID: vm.GUID, X: vm.X, Y: vm.Y, Z: vm.Z}
			if !s.turretCanAIAttack(motion, shim, float32(distance3D(motion.X, motion.Y, motion.Z, vm.X, vm.Y, vm.Z))) {
				off[guid] = true
				continue
			}
			if !creatureBossBoundaryOK(motion, vm.X, vm.Y, vm.Z) {
				off[guid] = true
				continue
			}
			if vm.Evading {
				off[guid] = true
				continue
			}
			if !s.threatHomeDistanceOK(motion, players, vm.X, vm.Y, vm.Z, vm.CombatReach) {
				off[guid] = true
			}
		}
	}
	return off
}

// threatFlagsOfflineSet runs the FlagsAllowFighting arms of
// ThreatReference::ShouldBeOffline (ThreatManager.cpp:101-110, via
// :84-99) over the owner's threat entries, both directions. The four
// immune pairings duplicate the IsValidAttackTarget leg of the attack
// evaluator; the trigger arms are the new content: a trigger owner
// fights nothing, and a trigger victim is fought by nothing.
func (s *Server) threatFlagsOfflineSet(motion *creatureMotion, players []playerPos) map[uint64]bool {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return nil
	}
	byGUID := make(map[uint64]playerPos, len(players))
	for i := range players {
		byGUID[players[i].GUID] = players[i]
	}
	ownerPC := motion.UnitFlags&unitFlagPlayerControlled != 0
	off := make(map[uint64]bool)
	for _, guid := range motion.ThreatMgr.EntryGUIDs() {
		if motion.FlagsExtra&creatureFlagExtraTrigger != 0 {
			off[guid] = true
			continue
		}
		var victimFlags uint32
		var victimPC, victimTrigger bool
		if row, ok := byGUID[guid]; ok && row.Sess != nil && row.Sess.player != nil {
			victimFlags = row.Sess.player.UnitFlags
			victimPC = victimFlags&unitFlagPlayerControlled != 0
		} else if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); vm != nil {
			victimFlags = vm.UnitFlags
			victimPC = victimFlags&unitFlagPlayerControlled != 0
			victimTrigger = vm.FlagsExtra&creatureFlagExtraTrigger != 0
		} else {
			continue
		}
		if victimTrigger {
			off[guid] = true
			continue
		}
		if victimPC && motion.UnitFlags&unitFlagImmuneToPC != 0 {
			off[guid] = true
			continue
		}
		if !victimPC && motion.UnitFlags&unitFlagImmuneToNPC != 0 {
			off[guid] = true
			continue
		}
		if ownerPC && victimFlags&unitFlagImmuneToPC != 0 {
			off[guid] = true
			continue
		}
		if !ownerPC && victimFlags&unitFlagImmuneToNPC != 0 {
			off[guid] = true
		}
	}
	return off
}

// threatHeadOfflineSet runs the CanSeeOrDetect head arms of
// ThreatReference::ShouldBeOffline that the phase and detect
// evaluators do not cover, and reports the always-visible exemptions
// to them. It returns ghost-adds and detect-exemptions:
//   - ghost: creature victims via creatureSightGhostBlocked, judged
//     by the owner's own bits (the leg sits in CanSeeOrDetect, not
//     CanDetect, so no controller routing). Player victims need no
//     leg: ghost players resolve dead, and the died leg offlines
//     them already.
//   - always-visible (IsAlwaysVisibleFor, Unit.cpp:8615-8621): a
//     victim the owner charms-or-owns is visible to the owner ahead
//     of the GM, ghost and CanDetect arms, so its detect flag is
//     exempt — but NOT its phase flag (CanNeverSee precedes
//     always-visible) and NOT any P3 flag (separate ShouldBeOffline
//     OR arms). Player victims have no Go charmer model, so only
//     creature victims are exempted here.
//   - GM: covered by the acceptable leg's isTargetableForAttack GM
//     arm (Unit.cpp:8504), which offlines GM victims regardless of
//     the CanSeeOrDetect GM leg's detect-side outcome.
//   - despawn: vacuous — creatureInvisibleDueToDespawn requires
//     Health 0, which the died leg already offlines, and temp
//     summons/pets/vehicles never carry a corpse-removal record.
//   - IsNeverVisible: player logout/loading legs only; a logged-out
//     victim's entry drops on the logout path, not here.
func (s *Server) threatHeadOfflineSet(motion *creatureMotion) (map[uint64]bool, map[uint64]bool) {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return nil, nil
	}
	add := make(map[uint64]bool)
	exempt := make(map[uint64]bool)
	for _, guid := range motion.ThreatMgr.EntryGUIDs() {
		if guid == motion.GUID {
			exempt[guid] = true
			continue
		}
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); vm != nil {
			if creatureCharmerOrOwnerGUID(vm) == motion.GUID {
				exempt[guid] = true
				continue
			}
			if creatureSightGhostBlocked(motion, vm) {
				add[guid] = true
			}
		}
	}
	return add, exempt
}

// threatSuppressedSet runs the ShouldBeSuppressed arms of
// ThreatReference::ShouldBeOffline's sibling state
// (ThreatManager.cpp:112-121, via EvaluateSuppressed :290-304) over
// the owner's threat entries: immune to the owner's melee damage
// school (Go models melee damage at NORMAL school throughout, so the
// caller gate is the NORMAL-school damage immunity, as in
// SuppressVictim), any confuse aura (HasAuraType SPELL_AURA_MOD_
// CONFUSE), any breakable-by-damage stun (HasBreakableByDamageAuraType
// SPELL_AURA_MOD_STUN, Unit.cpp:663-671). An offline victim is never
// suppressed either — EvaluateSuppressed only promotes IsOnline refs
// (:292-296) and the two states share the single _online field — so the
// offline set computed first on the tick is passed in and skipped. A
// taunted victim keeps its stored state instead of being re-evaluated:
// ShouldBeSuppressed exempts taunting victims (:112-115), but no
// EvaluateSuppressed call ever touches a ref on this list for a taunt
// (it iterates _threatenedByMe, ThreatManager.h:219; the TauntUpdate
// :459 tail runs it on the owner's manager), so a suppressed victim
// stays suppressed through the taunt until AddThreat :386 promotes it
// and an online victim is not suppressed by a condition gained
// mid-taunt. The second map is the suppressDeferred set (see the
// ThreatManager field): a condition present while the victim taunts
// is recorded there, and the refresh holds that ref online after the
// taunt lapses — C++ keeps it online until the next suppress-triggering
// event, and the tick cannot see aura applies, so the bit clears only
// when the condition is observed absent (its aura expired, and a later
// fresh apply suppresses again) or when a suppress-triggering
// apply hook (SuppressVictim) fires. A stored suppressed flag drops the bit: the
// deferral is moot once the ref is actually suppressed. Residual
// wholesale-refresh approximation (closed tick 179): a fresh
// confuse/stun/immunity aura applied while a condition of the same
// leg is already present re-suppresses in C++ — the apply runs
// EvaluateSuppressed(false) on the victim's manager — and Go now
// matches: all four EvaluateSuppressed callers fan out through
// SuppressVictim (confuse/stun tick 178, school immunity tick 171,
// damage immunity tick 179), so a fresh triggering apply on a
// non-taunting victim suppresses and clears the deferral. Root has
// no EvaluateSuppressed call in C++ and no ShouldBeSuppressed leg,
// so it fans out nothing. wasOffline is the stored offline set from
// before this tick's SetOfflineSet, so the refresh can tell an
// offline-to-online return — where ThreatReference::UpdateOffline
// (ThreatManager.cpp:64-80) recomputes the state and the refresh
// promotes with it — from a plain online ref, for which the refresh
// is suppress-only: a non-taunted victim whose condition expires
// stays suppressed until it causes threat (AddThreat :386,
// evaluateThreatVictimState) or a taunt aura is applied to or removed
// from the victim (TauntUpdate's EvaluateSuppressed(true) tail, :459,
// ported as tauntSuppressedTail over the motion-map sweep), because
// C++ promotes on no timer.
func (s *Server) threatSuppressedSet(motion *creatureMotion, players []playerPos, offline map[uint64]bool, wasOffline map[uint64]bool) (map[uint64]bool, map[uint64]bool) {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return nil, nil
	}
	byGUID := make(map[uint64]*session, len(players))
	for i := range players {
		if players[i].Sess != nil {
			byGUID[players[i].GUID] = players[i].Sess
		}
	}
	// conditionPresent evaluates the ShouldBeSuppressed legs for one
	// victim. resolved is false when neither a session nor a motion
	// could be found, so a lapsed condition cannot be told apart from
	// an absent victim and a deferral is carried through instead of
	// cleared.
	conditionPresent := func(guid uint64) (bool, bool) {
		if sess := byGUID[guid]; sess != nil && sess.player != nil {
			if sess.isImmuneToDamage(spellSchoolMaskNormal) {
				return true, true
			}
			if sess.hasAuraType(spellAuraModConfuse) {
				return true, true
			}
			sess.castMu.Lock()
			stun := breakableStunAuraPresent(sess.activeAuras)
			sess.castMu.Unlock()
			return stun, true
		}
		if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); vm != nil {
			key := creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: guid}
			if creatureImmuneToDamage(s, key, spellSchoolMaskNormal) {
				return true, true
			}
			if s.creatureHasLiveAuraEffectType(key, spellAuraModConfuse) {
				return true, true
			}
			s.auraMu.Lock()
			stun := breakableStunAuraPresent(s.activeCreatureAuras[key])
			s.auraMu.Unlock()
			return stun, true
		}
		return false, false
	}
	sup := make(map[uint64]bool)
	def := make(map[uint64]bool)
	for _, guid := range motion.ThreatMgr.EntryGUIDs() {
		if offline[guid] {
			// The legs cannot be evaluated while the victim is out
			// of phase — carry any deferral through the offline
			// window instead of clearing it on no evidence.
			if motion.ThreatMgr.IsSuppressDeferred(guid) {
				def[guid] = true
			}
			continue
		}
		deferred := motion.ThreatMgr.IsSuppressDeferred(guid)
		cond, resolved := conditionPresent(guid)
		if motion.ThreatMgr.IsTaunted(guid) {
			// Preserve the stored flag: a taunt neither suppresses
			// an online victim nor promotes a suppressed one on
			// this list (see the header comment), so re-evaluating
			// the legs here would invent both transitions. A
			// condition present during the taunt is recorded in
			// the deferred set instead.
			if motion.ThreatMgr.IsSuppressed(guid) {
				sup[guid] = true
			} else if cond || (!resolved && deferred) {
				def[guid] = true
			}
			continue
		}
		if deferred && !motion.ThreatMgr.IsSuppressed(guid) {
			// The condition arrived during a taunt and was consumed
			// without effect in C++: hold the ref online until the
			// condition is observed absent (its aura expired) or a
			// suppress-triggering aura apply fires (SuppressVictim
			// clears the bit). An unresolvable victim cannot prove
			// a lapse, so its deferral is carried through. The
			// offline-to-online return is the exception: C++
			// UpdateOffline recomputes the state
			// (ThreatManager.cpp:64-80) and the deferral does not
			// survive it, so a resolved still-present condition
			// falls through to the fresh evaluation below.
			if cond && resolved && wasOffline[guid] {
				// Fall through to the fresh evaluation.
			} else {
				if cond || !resolved {
					def[guid] = true
				}
				continue
			}
		}
		if cond {
			sup[guid] = true
		} else if wasOffline[guid] {
			// Returning from offline: C++ UpdateOffline recomputes
			// the state (ThreatManager.cpp:64-80), so the lapsed
			// condition promotes the ref to ONLINE here.
		} else if motion.ThreatMgr.IsSuppressed(guid) {
			// The condition lapsed while the ref was online: C++
			// promotes only at AddThreat :386
			// (evaluateThreatVictimState) or TauntUpdate's
			// EvaluateSuppressed(true) (:459, unported — no
			// reverse index), never on a timer, so the stored
			// flag is carried through the refresh.
			sup[guid] = true
		}
	}
	return sup, def
}

// threatVictimOffline evaluates ThreatReference::ShouldBeOffline
// (ThreatManager.cpp:101-110) for a single victim the caller already
// resolved: sess for a player victim, vm for a creature victim (exactly
// one non-nil). It runs the same legs the combat-tick union runs
// (threatPhaseOfflineSet, threatDetectOfflineSet, threatHeadOfflineSet,
// threatAcceptableOfflineSet, threatAttackOfflineSet,
// threatFlagsOfflineSet), in C++ order, so a first amount added through
// creatureAddThreat gates exactly like the C++ AddThreat synchronous
// UpdateOffline leg (:402-407).
// It never resolves the victim itself: AddThreat runs under motionMu on
// the damage paths (combat.go:1518, spell_threat.go:129), so no
// findCreatureMotion call may happen here, and creatureFriendlyToTarget
// is not reused for the same reason — the friendly leg reads the
// resolved victim's faction row directly. The only map lookups are
// findSessionByGUID (sessionsMu, the same lookup the spell paths already
// perform) for the owner's charmer/owner session in the seer, phase and
// detect arms; the seer's creature-charmer leg and the nested-vehicle
// arm stay tick-only. The suppressed state is NOT evaluated here —
// the sibling threatVictimSuppressed runs it, so the two states seed
// independently and offline wins (C++ UpdateOffline sets one _online
// field). Unresolvable victims stay online for the victim-dependent
// arms, as in the set builders; the owner-state arms (own vehicle,
// owner evade, owner trigger) still apply to them below.
func (s *Server) threatVictimOffline(motion *creatureMotion, victimGUID uint64, sess *session, vm *creatureMotion) bool {
	if s == nil || motion == nil || victimGUID == 0 {
		return false
	}
	guard := motion.FlagsExtra&creatureFlagExtraGuard != 0
	if sess != nil && sess.player != nil {
		// Phase arm (CanNeverSee head).
		if s.spellGateCreatureNeverSeesPlayer(motion, sess) {
			return true
		}
		// Detect arms (CanDetect, checkAlert=false): the seer is the
		// CanDetect seer with the session leg only — a creature charmer
		// falls back to the owner motion, and the tick refresh judges
		// through it. A guard owner always sees a player victim.
		if !guard {
			seer := canDetectSeer{guid: motion.GUID, motion: motion}
			if cg := creatureCharmerOrOwnerGUID(motion); cg != 0 && cg != motion.GUID {
				if cs := s.findSessionByGUID(cg); cs != nil && cs.player != nil {
					seer = canDetectSeer{guid: cg, sess: cs}
				}
			}
			if seer.guid == 0 || !sess.hasStalkedAuraFrom(seer.guid) {
				if !s.seerCanDetectInvisibilityOfPlayer(seer, sess) || !s.seerCanDetectStealthOfPlayer(seer, sess) {
					return true
				}
			}
		}
		// Head arms: player victims need no ghost leg (ghost players
		// resolve dead, and the died leg below offlines them); the GM
		// leg is covered by the acceptable arm.
		// Acceptable arm (Creature.cpp:2508-2536): friendly, targetable,
		// vehicle, died.
		if s.isFriendlyFaction(motion.Faction, playerPos{FactionTemplate: sess.effectiveFactionTemplate(sess.player.Race), Race: sess.player.Race, Class: sess.player.Class, Sess: sess, Reputations: playerReputationMap(sess.player.Reputations)}) {
			return true
		}
		isGM := sess.player.ExtraFlags&playerExtraGMOn != 0 || sess.player.PlayerFlags&playerFlagGM != 0
		if sess.player.UnitFlags&(unitFlagNonAttackable|unitFlagNotSelectable) != 0 || isGM {
			return true
		}
		if s.threatVehicleBlockedLocked(motion, victimGUID) {
			return true
		}
		isDead := sess.player.Health == 0 && sess.player.MaxHealth > 0 || sess.player.PlayerFlags&playerFlagGhost != 0
		if isDead || (sess.hasAuraType(spellAuraFeignDeath) && !guard) {
			return true
		}
		// Attack arm (Creature.cpp:2560-2608): valid target, accessible
		// place, turret band, evade, home distance (mirror, charmer/
		// owner arm included via creatureSightHomeDistanceOK).
		if playerSightVictimBlocked(motion, sess.player.UnitFlags, sess.player.UnitFlags&unitFlagPlayerControlled != 0) {
			return true
		}
		if !s.creatureSightAccessiblePlaceOK(motion, sess.player.X, sess.player.Y, sess.player.Z) {
			return true
		}
		victimReach := sess.player.CombatReach
		if victimReach <= 0 {
			victimReach = 1.5
		}
		row := playerPos{Map: motion.Map, InstanceID: motion.InstanceID, GUID: victimGUID, X: sess.player.X, Y: sess.player.Y, Z: sess.player.Z, Sess: sess}
		if !s.turretCanReachTarget(motion, row, float32(distance3D(motion.X, motion.Y, motion.Z, sess.player.X, sess.player.Y, sess.player.Z)), s.findCreatureMotionLocked) {
			return true
		}
		if motion.Evading {
			return true
		}
		if !s.creatureWithinHomeDistance(motion, sess.player.X, sess.player.Y, sess.player.Z, victimReach, s.findCreatureMotionLocked) {
			return true
		}
		// BossAI boundary (CanCreatureAttack, Creature.cpp:2571-2574
		// via BossAI::CanAIAttack, ScriptedCreature.cpp:591-594):
		// the ThreatManager victim-validity check
		// (ThreatManager.cpp:105) runs the same CanCreatureAttack.
		if !creatureBossBoundaryOK(motion, sess.player.X, sess.player.Y, sess.player.Z) {
			return true
		}
		// Flags arms (ThreatManager.cpp:84-99), both directions.
		victimFlags := sess.player.UnitFlags
		victimPC := victimFlags&unitFlagPlayerControlled != 0
		ownerPC := motion.UnitFlags&unitFlagPlayerControlled != 0
		if motion.FlagsExtra&creatureFlagExtraTrigger != 0 {
			return true
		}
		if victimPC && motion.UnitFlags&unitFlagImmuneToPC != 0 {
			return true
		}
		if !victimPC && motion.UnitFlags&unitFlagImmuneToNPC != 0 {
			return true
		}
		if ownerPC && victimFlags&unitFlagImmuneToPC != 0 {
			return true
		}
		if !ownerPC && victimFlags&unitFlagImmuneToNPC != 0 {
			return true
		}
		return false
	}
	if vm == nil {
		// Unresolvable victim: no victim state to judge, so the
		// victim-dependent arms stay online — but the owner-state
		// arms of ShouldBeOffline still apply (C++ evaluates them
		// against the real victim object; Go feeds them from the
		// owner alone): the owner's own vehicle
		// (_IsTargetAcceptable, Creature.cpp:2512), owner evade
		// (CanCreatureAttack, Creature.cpp:2589-2591) and the
		// owner-trigger leg (FlagsAllowFighting,
		// ThreatManager.cpp:84-86).
		if s.threatVehicleBlockedLocked(motion, victimGUID) {
			return true
		}
		if motion.Evading {
			return true
		}
		if motion.FlagsExtra&creatureFlagExtraTrigger != 0 {
			return true
		}
		return false
	}
	// Phase arm (CanNeverSee head).
	if s.spellGateCreatureNeverSeesCreature(motion, vm) {
		return true
	}
	// Detect arms (CanDetect, checkAlert=false). A guard owner sees a
	// creature victim whose charmer-or-owner resolves to a player session.
	detectExempt := creatureCharmerOrOwnerGUID(vm) == motion.GUID
	if guard {
		if cg := creatureCharmerOrOwnerGUID(vm); cg != 0 {
			if cs := s.findSessionByGUID(cg); cs != nil && cs.player != nil {
				detectExempt = true
			}
		}
	}
	if !detectExempt && !s.creatureSightCanDetectCreatureLocked(motion, vm) {
		return true
	}
	// Head arms: the owner's own charmed/owned victims are always
	// visible (detect only — phase already ran above); ghost-only
	// victims are blocked by the owner's own bits.
	if victimGUID != motion.GUID && creatureCharmerOrOwnerGUID(vm) != motion.GUID {
		if creatureSightGhostBlocked(motion, vm) {
			return true
		}
	}
	// Acceptable arm (Creature.cpp:2508-2536): friendly, targetable,
	// vehicle, died.
	if s.isFriendlyFaction(motion.Faction, playerPos{FactionTemplate: vm.Faction}) {
		return true
	}
	if vm.UnitFlags&(unitFlagNonAttackable|unitFlagNotSelectable) != 0 {
		return true
	}
	if s.threatVehicleBlockedLocked(motion, victimGUID) {
		return true
	}
	if vm.Health == 0 || (s.creatureHasAuraType(creatureAuraKeyForMotion(vm), spellAuraFeignDeath) && !guard) {
		return true
	}
	// Attack arm (Creature.cpp:2560-2608): valid target, accessible
	// place, evade, home distance (mirror). The turret band stays
	// tick-only for creature victims: turretCanAIAttack resolves the
	// victim's CombatReach through the motion map.
	if creatureSightVictimBlocked(motion, vm) {
		return true
	}
	if !s.creatureSightAccessiblePlaceOK(motion, vm.X, vm.Y, vm.Z) {
		return true
	}
	if motion.Evading || vm.Evading {
		return true
	}
	if !s.creatureWithinHomeDistance(motion, vm.X, vm.Y, vm.Z, vm.CombatReach, s.findCreatureMotionLocked) {
		return true
	}
	// BossAI boundary (CanCreatureAttack, Creature.cpp:2571-2574
	// via BossAI::CanAIAttack, ScriptedCreature.cpp:591-594):
	// the ThreatManager victim-validity check
	// (ThreatManager.cpp:105) runs the same CanCreatureAttack.
	if !creatureBossBoundaryOK(motion, vm.X, vm.Y, vm.Z) {
		return true
	}
	// Flags arms (ThreatManager.cpp:84-99), both directions.
	victimFlags := vm.UnitFlags
	victimPC := victimFlags&unitFlagPlayerControlled != 0
	victimTrigger := vm.FlagsExtra&creatureFlagExtraTrigger != 0
	ownerPC := motion.UnitFlags&unitFlagPlayerControlled != 0
	if motion.FlagsExtra&creatureFlagExtraTrigger != 0 {
		return true
	}
	if victimTrigger {
		return true
	}
	if victimPC && motion.UnitFlags&unitFlagImmuneToPC != 0 {
		return true
	}
	if !victimPC && motion.UnitFlags&unitFlagImmuneToNPC != 0 {
		return true
	}
	if ownerPC && victimFlags&unitFlagImmuneToPC != 0 {
		return true
	}
	if !ownerPC && victimFlags&unitFlagImmuneToNPC != 0 {
		return true
	}
	return false
}

// creatureAddThreat adds threat to a creature owner's list with the C++
// AddThreat new-victim leg (ThreatManager.cpp:402-407): a victim that
// ShouldBeOffline at first contact creates the entry with zero threat
// and never becomes the current victim. The caller supplies the
// already-resolved victim (sess for a player, vm for a creature); the
// state legs run synchronously in evaluateThreatVictimState, with motion
// context, never inside tm.mu and never through the motion map (see
// threatVictimOffline). Sites that cannot resolve the victim keep raw
// AddThreat and the one-tick window.

// threatVictimSuppressed evaluates ThreatReference::ShouldBeSuppressed
// (ThreatManager.cpp:112-121) for a single victim the caller already
// resolved: sess for a player, vm for a creature (exactly one non-nil).
// It runs the same legs the combat-tick refresh runs
// (threatSuppressedSet) — immunity to the owner's melee damage school,
// any confuse aura, any breakable-by-damage stun — so creatureAddThreat
// can seed a suppressed new victim the way C++'s synchronous
// UpdateOffline does (ThreatManager.cpp:64-80, :402-407): a suppressed
// new victim's first amount is dropped through the IsOnline gate, and
// the entry still installs (IsAvailable includes SUPPRESSED,
// ThreatManager.h:263). A taunted victim is never suppressed
// (:112-115), and an offline victim is never suppressed either — the
// caller checks offline first and seeds only one state, since the two
// share C++'s single _online field. It never resolves the victim
// itself: the creature immunity leg reads the resolved motion's script
// rows and template entry directly
// (creatureImmuneToDamageResolved), because AddThreat runs under
// motionMu on the damage paths and the map-resolving
// creatureImmuneToDamage would deadlock. Unresolvable victims stay
// unsuppressed, as in the set builders.
func (s *Server) threatVictimSuppressed(motion *creatureMotion, victimGUID uint64, sess *session, vm *creatureMotion) bool {
	if s == nil || motion == nil || motion.ThreatMgr == nil || victimGUID == 0 {
		return false
	}
	if motion.ThreatMgr.IsTaunted(victimGUID) {
		return false
	}
	if sess != nil && sess.player != nil {
		if sess.isImmuneToDamage(spellSchoolMaskNormal) {
			return true
		}
		if sess.hasAuraType(spellAuraModConfuse) {
			return true
		}
		sess.castMu.Lock()
		stun := breakableStunAuraPresent(sess.activeAuras)
		sess.castMu.Unlock()
		return stun
	}
	if vm != nil {
		key := creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: victimGUID}
		if creatureImmuneToDamageResolved(s, key, vm, spellSchoolMaskNormal) {
			return true
		}
		if s.creatureHasLiveAuraEffectType(key, spellAuraModConfuse) {
			return true
		}
		s.auraMu.Lock()
		stun := breakableStunAuraPresent(s.activeCreatureAuras[key])
		s.auraMu.Unlock()
		return stun
	}
	return false
}

// evaluateThreatVictimState runs the synchronous AddThreat state legs
// (ThreatManager.cpp:379-407) for the resolved victim ahead of a threat
// add: a new victim is seeded offline or suppressed (:402-407), and an
// existing suppressed ref is promoted to ONLINE when its victim no longer
// ShouldBeSuppressed (:379-393). The caller supplies the already-resolved
// victim (sess for a player, vm for a creature); the evaluator runs the
// offline/suppressed legs synchronously here, with motion context, never
// inside tm.mu and never through the motion map (see threatVictimOffline).
// An offline ref never promotes (C++ carries one _online field, so a
// suppressed ref is never offline), and an unresolvable victim stays
// tick-only: threatVictimSuppressed reads false with neither sess nor vm,
// and seeding or promoting on that would invent a state the tick refresh
// would not. creatureAddThreat and the threat-match wrapper share it, so
// both AddThreat entry points gate the same way.
func (s *Server) evaluateThreatVictimState(motion *creatureMotion, victimGUID uint64, sess *session, vm *creatureMotion) {
	if motion == nil || motion.ThreatMgr == nil || victimGUID == 0 {
		return
	}
	if !motion.ThreatMgr.HasThreatEntry(victimGUID) {
		if s.threatVictimOffline(motion, victimGUID, sess, vm) {
			motion.ThreatMgr.SeedNewVictimState(victimGUID, true, false)
		} else if s.threatVictimSuppressed(motion, victimGUID, sess, vm) {
			motion.ThreatMgr.SeedNewVictimState(victimGUID, false, true)
		}
		return
	}
	if motion.ThreatMgr.IsOffline(victimGUID) || !motion.ThreatMgr.IsSuppressed(victimGUID) || (sess == nil && vm == nil) {
		return
	}
	if !s.threatVictimSuppressed(motion, victimGUID, sess, vm) {
		motion.ThreatMgr.PromoteSuppressedVictim(victimGUID)
	}
}

// matchUnitThreatToHighestThreat runs
// ThreatManager::MatchUnitThreatToHighestThreat
// (ThreatManager.cpp:419-437) with the AddThreat entry legs: the C++
// delta runs through AddThreat (:379-410), so an offline or
// still-suppressed victim's delta is dropped through the IsOnline gate,
// and a no-longer-suppressed victim is promoted synchronously (:386)
// ahead of it. The caller supplies the already-resolved victim (sess
// for a player, vm for a creature).
func (s *Server) matchUnitThreatToHighestThreat(motion *creatureMotion, victimGUID uint64, sess *session, vm *creatureMotion) (switched bool, newVictim uint64) {
	if motion == nil || motion.ThreatMgr == nil {
		return false, 0
	}
	s.evaluateThreatVictimState(motion, victimGUID, sess, vm)
	return motion.ThreatMgr.MatchUnitThreatToHighestThreat(victimGUID)
}

func (s *Server) creatureAddThreat(motion *creatureMotion, victimGUID uint64, amount float32, inMelee bool, sess *session, vm *creatureMotion) (switched bool, newVictim uint64) {
	return s.creatureAddThreatWithRedirect(motion, victimGUID, amount, inMelee, sess, vm, false)
}

// creatureAddThreatWithRedirect is the redirect-aware threat add. With
// ignoreRedirects=false it runs the redirect leg of
// ThreatManager::AddThreat (ThreatManager.cpp:344-373) for a creature
// attacker: the attacker's own redirect registry (vm.ThreatMgr, populated
// by the creature EffectRedirectThreat leg) splits part of the amount onto
// the redirect victims before the remainder lands on the attacker's own
// entry. ignoreRedirects=true is the C++ nested AddThreat(redirTarget,
// amountRedirected, spell, true, true) arm: a redirected share never
// redirects again. A player attacker (sess != nil) takes no creature split
// here — the session splitThreatRedirects already consumed its registry at
// the call site. A zero or negative amount skips the split (the :348
// amount > 0.0f gate) and adds plain, like C++.
//
// The vehicle-base leg (ThreatManager.cpp:319-325) runs ahead of the
// registry split, like C++: while riding a vehicle all threat goes to the
// vehicle base, not the pilot — the full amount recurses onto the base
// (same ignoreRedirects), a minion accessory (UNIT_MASK_ACCESSORY,
// vm.VehicleAccessoryMinion) takes nothing at all, and a non-accessory
// pilot still takes a zero add so the ref exists (C++ amount = 0.0f).
// The base resolves from the caller's already-resolved victim state only
// (sess.player.VehicleGUID / vm.VehicleGUID) — never through the motion
// map, per the deadlock rule in splitCreatureThreatRedirects — so a
// nested vehicle (base seated on a further base) stops after one level,
// and the recursive base add carries vm=nil.
// creatureFlagExtraNoCombat is CREATURE_FLAG_EXTRA_NO_COMBAT
// (CreatureData.h:50): the creature is not allowed to enter combat;
// Creature::SetIgnoringCombat reads it (Creature.cpp:640).
const creatureFlagExtraNoCombat uint32 = 0x00002000

// canBeginCombatWith is CombatManager::CanBeginCombat
// (CombatManager.cpp:31-65), the SetInCombatWith validity gate
// ThreatManager::AddThreat requires before creating a combat reference
// (ThreatManager.cpp:379-381). It runs on already-resolved state only —
// the motion, the player session, or the creature victim motion — never
// through the motion map (creatureAddThreat has no motionMu contract,
// and triggerCreatureAggro calls it while holding the lock). An
// existing threat ref exempts the pair: SetInCombatWith returns true
// for a pair already in combat. Legs Go cannot check stay out: in-flight
// has no player model, and friendliness is gated upstream by the engage
// call sites (no in-tree AddThreat caller passes a friendly victim).
// A nil ThreatMgr means no existing ref, not a refusal — the gate runs
// ahead of the manager's creation in triggerCreatureAggro.
func (s *Server) canBeginCombatWith(motion *creatureMotion, victimGUID uint64, sess *session, vm *creatureMotion) bool {
	if motion == nil {
		return false
	}
	if motion.ThreatMgr != nil && motion.ThreatMgr.HasThreatEntry(victimGUID) {
		return true
	}
	// CombatManager::CanBeginCombat (CombatManager.cpp:34-35): the two
	// units need to be different — a unit can never begin combat with
	// itself, so a self add takes no threat even when every other leg
	// passes. The vehicle-base recursion already skips a base that IS
	// the list owner (see creatureAddThreatWithRedirect); this is the
	// direct self-add leg, reached e.g. by a redirect or assist share
	// whose victim resolves to the list owner itself.
	if motion.GUID == victimGUID {
		return false
	}
	if motion.Health == 0 || motion.Evading || motion.FlagsExtra&creatureFlagExtraNoCombat != 0 {
		return false
	}
	mPhase := motion.PhaseMask
	if mPhase == 0 {
		mPhase = 1
	}
	if sess != nil {
		if sess.player == nil || sess.isDeadOrGhost() || sessionIsGameMasterOn(sess) {
			return false
		}
		if sess.player.Map != motion.Map || sess.currentPlayerPhaseMask()&mPhase == 0 {
			return false
		}
	} else if vm != nil {
		if vm.Health == 0 || vm.Evading || vm.FlagsExtra&creatureFlagExtraNoCombat != 0 {
			return false
		}
		if vm.Map != motion.Map {
			return false
		}
		vPhase := vm.PhaseMask
		if vPhase == 0 {
			vPhase = 1
		}
		if vPhase&mPhase == 0 {
			return false
		}
	}
	// Attacker-side GM (CanBeginCombat's playerA leg): a creature owned
	// or charmed by a GM player never begins combat. The charmer wins
	// over the owner, matching GetCharmerOrOwnerPlayerOrPlayerItself.
	ownerGUID := motion.CharmerGUID
	if ownerGUID == 0 {
		ownerGUID = motion.OwnerGUID
	}
	if ownerGUID != 0 {
		if os := s.findSessionByGUID(ownerGUID); os != nil && sessionIsGameMasterOn(os) {
			return false
		}
	}
	return true
}

func (s *Server) creatureAddThreatWithRedirect(motion *creatureMotion, victimGUID uint64, amount float32, inMelee bool, sess *session, vm *creatureMotion, ignoreRedirects bool) (switched bool, newVictim uint64) {
	if motion == nil || motion.ThreatMgr == nil {
		return false, 0
	}
	// ThreatManager::AddThreat (ThreatManager.cpp:379-381) requires
	// SetInCombatWith success before creating a combat reference, so a
	// NO_COMBAT / dead / evading / cross-phase / GM pair takes no threat
	// here — the live case is a NO_COMBAT quest creature engaging from
	// the assist radius. An already-listed victim passes (see
	// canBeginCombatWith).
	if !s.canBeginCombatWith(motion, victimGUID, sess, vm) {
		return false, motion.ThreatMgr.GetCurrentVictim()
	}
	baseSwitched, baseVictim := false, uint64(0)
	if baseGUID, accessory := s.threatVehicleBaseGUID(sess, vm); baseGUID != 0 {
		// ThreatManager::AddThreat (ThreatManager.cpp:319-325) recurses
		// onto the vehicle base; a base that IS the list owner adds
		// nothing — C++ drops it at the SetInCombatWith(self) gate
		// (:380) — while the pilot's zero add below still runs.
		if baseGUID != motion.GUID {
			baseSwitched, baseVictim = s.creatureAddThreatWithRedirect(motion, baseGUID, amount, inMelee, nil, nil, ignoreRedirects)
		}
		if accessory {
			if baseSwitched {
				return true, baseVictim
			}
			return false, motion.ThreatMgr.GetCurrentVictim()
		}
		amount = 0
	}
	tailSwitched, tailVictim, tailRan := false, uint64(0), false
	if !ignoreRedirects && sess == nil && vm != nil && vm.ThreatMgr != nil && amount > 0 && motion.ThreatMgr.OwnerCanHaveThreatList() {
		if info := vm.ThreatMgr.redirectInfoSnapshot(); len(info) > 0 {
			tailSwitched, tailVictim = s.splitCreatureThreatRedirects(motion, victimGUID, amount, inMelee, sess, vm, info)
			tailRan = true
		}
	}
	if !tailRan {
		s.evaluateThreatVictimState(motion, victimGUID, sess, vm)
		tailSwitched, tailVictim = motion.ThreatMgr.AddThreat(victimGUID, amount, inMelee)
	}
	if tailSwitched {
		return true, tailVictim
	}
	if baseSwitched {
		return true, tailVictim
	}
	return false, tailVictim
}

// threatVehicleBaseGUID resolves the C++ Unit::GetVehicleBase() leg for a
// threat victim from the caller's already-resolved victim state: a player
// victim rides the session's VehicleGUID stamp, a creature victim rides
// vm.VehicleGUID. The accessory bit is the UNIT_MASK_ACCESSORY twin
// (Vehicle.cpp:404 — InstallAccessory sets it for minions only);
// players are never accessories. Returns base 0 when the victim rides
// nothing or cannot be resolved (never through the motion map).
func (s *Server) threatVehicleBaseGUID(sess *session, vm *creatureMotion) (base uint64, accessory bool) {
	if sess != nil && sess.player != nil && sess.player.VehicleGUID != 0 {
		return sess.player.VehicleGUID, false
	}
	if vm != nil && vm.VehicleGUID != 0 {
		return vm.VehicleGUID, vm.VehicleAccessoryMinion
	}
	return 0, false
}

// transferPassengerThreatToVehicleBase ports the threat-transfer leg of
// VehicleJoinEvent::Execute (Vehicle.cpp:895-896): every creature the
// passenger threatens gains the vehicle base on its threat list with the
// passenger's current threat value, via ThreatManager::AddThreat with
// spell nil and ignoreModifiers / ignoreRedirects
// (ThreatManager.cpp:308, :344-373 skipped). The scan is the
// _threatenedByMe reverse-list twin: Go keeps no reverse index, so it
// rebuilds the list from the forward lists the way debugThreatenedByMe
// does (commands_debug.go:1390) — the amount is
// ThreatReference::GetThreat (ThreatManager.h:260), the base plus temp
// modifier floored at zero, which DebugEntries reports as
// effectiveThreatLocked. The add runs through
// creatureAddThreatWithRedirect with ignoreRedirects=true, so the
// vehicle-base leg (ThreatManager.cpp:319-325) still applies when the
// base itself rides a vehicle. An owner that IS the base takes nothing:
// C++ drops the add at the SetInCombatWith(self) gate
// (CombatManager::CanBeginCombat a==b, CombatManager.cpp:34-36) —
// except the nested-vehicle recursion for that owner, which this skip
// also drops (the base's vehicle never gains the amount from its own
// list; vanishingly rare, nested base threatening its own passenger).
// Runs before the AI PassengerBoarded / OnAddPassenger hooks at every
// board site, matching the C++ order (:895-896 before :898-905); a seat
// switch re-runs it through the new JoinEvent C++ schedules
// (Unit::ChangeSeat, Unit.cpp:13133-13170), so the base gains the
// amount a second time there, as in C++.
func (s *Server) transferPassengerThreatToVehicleBase(mapID, instanceID uint32, passengerGUID, baseGUID uint64) {
	if s == nil || passengerGUID == 0 || baseGUID == 0 || passengerGUID == baseGUID {
		return
	}
	type threatenedBy struct {
		ownerGUID uint64
		mapID     uint32
		instance  uint32
		threat    float32
	}
	var owners []threatenedBy
	s.motionMu.Lock()
	for key, motions := range s.instanceCreatureMotion {
		for _, m := range motions {
			if m == nil || m.ThreatMgr == nil || m.GUID == baseGUID {
				continue
			}
			for _, e := range m.ThreatMgr.DebugEntries() {
				if e.victimGUID == passengerGUID {
					owners = append(owners, threatenedBy{m.GUID, key.MapID, key.InstanceID, e.threat})
					break
				}
			}
		}
	}
	s.motionMu.Unlock()
	if len(owners) == 0 {
		return
	}
	// Resolve the base once: a player base rides its session, a creature
	// base its motion — the vehicle-base leg's victim state.
	var baseSess *session
	var baseMotion *creatureMotion
	if bs := s.findSessionByGUID(baseGUID); bs != nil && bs.player != nil {
		baseSess = bs
	} else {
		baseMotion = s.findCreatureMotion(mapID, instanceID, baseGUID)
	}
	for _, o := range owners {
		owner := s.findCreatureMotion(o.mapID, o.instance, o.ownerGUID)
		if owner == nil {
			continue
		}
		inMelee := false
		if baseSess != nil && baseSess.player != nil {
			inMelee = inMeleeThreatRange(owner.CombatReach, baseSess.player.CombatReach, distance3D(owner.X, owner.Y, owner.Z, baseSess.player.X, baseSess.player.Y, baseSess.player.Z))
		} else if baseMotion != nil {
			inMelee = inMeleeThreatRange(owner.CombatReach, baseMotion.CombatReach, distance3D(owner.X, owner.Y, owner.Z, baseMotion.X, baseMotion.Y, baseMotion.Z))
		}
		s.motionMu.Lock()
		s.creatureAddThreatWithRedirect(owner, baseGUID, o.threat, inMelee, baseSess, baseMotion, true)
		s.motionMu.Unlock()
	}
}

// splitCreatureThreatRedirects mirrors the redirect leg of
// ThreatManager::AddThreat (ThreatManager.cpp:344-373) for threat a
// creature attacker generates on motion's list — the creature twin of
// session splitThreatRedirects (spell_threat.go:120). Each flattened entry
// whose victim resolves takes CalculatePct(origAmount, pct) of the
// ORIGINAL amount onto the victim's own entry (the recursive AddThreat
// (redirTarget, amountRedirected, spell, true, true): no threat
// modifiers, no nested redirect — the share add runs through
// creatureAddThreatWithRedirect with ignoreRedirects=true).
// Victim lookup is the threat-list entry first (C++
// _myThreatListEntries), then the world (C++ ObjectAccessor): a player
// victim resolves via findSessionByGUID; a creature victim resolves only
// when it already holds an entry on this list — the motion map is
// deliberately not consulted here (evaluateThreatVictimState's "never
// through the motion map" rule: creatureAddThreat has no motionMu
// contract, and the self-locking lookup would deadlock under the tail
// helpers that call in holding motionMu). A victim that resolves nowhere
// keeps its share with the caster (the C++ `if (redirTarget)` gate only
// subtracts on resolution). For a list-resolved creature victim the share
// add reuses the original add's inMelee flag: the victim's position is
// unavailable without the motion map, and the flag only feeds the 110% /
// 130% switch gate. Returns the remainder for the caster's own entry,
// plus whether any add switched the victim and the resulting victim.
func (s *Server) splitCreatureThreatRedirects(motion *creatureMotion, attackerGUID uint64, amount float32, inMelee bool, sess *session, vm *creatureMotion, info []redirectThreatTarget) (switched bool, newVictim uint64) {
	remaining := amount
	for _, r := range info {
		share := amount * float32(r.pct) / 100.0
		if share <= 0 {
			continue
		}
		var victimSess *session
		shareInMelee := inMelee
		if ts := s.findSessionByGUID(r.victim); ts != nil && ts.player != nil {
			victimSess = ts
			dist := distance3D(motion.X, motion.Y, motion.Z, ts.player.X, ts.player.Y, ts.player.Z)
			shareInMelee = inMeleeThreatRange(motion.CombatReach, ts.player.CombatReach, dist)
		} else if !motion.ThreatMgr.HasThreatEntry(r.victim) {
			continue
		}
		if sw, nv := s.creatureAddThreatWithRedirect(motion, r.victim, share, shareInMelee, victimSess, nil, true); sw {
			switched, newVictim = true, nv
		}
		remaining -= share
	}
	s.evaluateThreatVictimState(motion, attackerGUID, sess, vm)
	if sw, nv := motion.ThreatMgr.AddThreat(attackerGUID, remaining, inMelee); sw {
		switched, newVictim = true, nv
	}
	if !switched {
		newVictim = motion.ThreatMgr.GetCurrentVictim()
	}
	return switched, newVictim
}

// isTauntedLocked reports whether the victim holds a live taunt state,
// lazily expiring elapsed auras. Callers hold tm.mu.
func (tm *ThreatManager) isTauntedLocked(victim uint64) bool {
	exp, ok := tm.tauntExpiry[victim]
	if !ok {
		return false
	}
	if !exp.IsZero() && time.Now().After(exp) {
		delete(tm.tauntExpiry, victim)
		delete(tm.tauntOrder, victim)
		return false
	}
	return true
}

// IsTaunted reports whether the victim holds a live taunt state, the
// HasAuraType(SPELL_AURA_MOD_TAUNT) leg of Creature::CanCreatureAttack
// (Creature.cpp:2589-2595) as seen through the bridged taunt-state model.
func (tm *ThreatManager) IsTaunted(victim uint64) bool {
	if tm == nil || victim == 0 {
		return false
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.isTauntedLocked(victim)
}

// HasAnyTaunt reports whether ANY live taunt state exists on the creature,
// the creature-wide HasAuraType(SPELL_AURA_MOD_TAUNT) leg of
// Creature::CanCreatureAttack (Creature.cpp:2589): the C++ check is on the
// creature, not on the victim, so a taunt from one attacker suppresses the
// leash for every victim. Lazily expires elapsed auras the same way
// isTauntedLocked does.
func (tm *ThreatManager) HasAnyTaunt() bool {
	if tm == nil {
		return false
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	now := time.Now()
	for victim, exp := range tm.tauntExpiry {
		if exp.IsZero() || now.Before(exp) {
			return true
		}
		delete(tm.tauntExpiry, victim)
	}
	return false
}

// threatUpdateIntervalMs mirrors THREAT_UPDATE_INTERVAL (ThreatManager.h:86).
const threatUpdateIntervalMs = 1000

// Update mirrors ThreatManager::Update (ThreatManager.cpp:199-209): every
// THREAT_UPDATE_INTERVAL ms of accumulated combat time it re-runs victim
// selection (UpdateVictim -> ReselectVictim, ThreatManager.cpp:516-585).
// The tick is the only C++ path that re-gates the whole list, so it catches
// current-victim threat decay, taunt-aura expiry, and fixate changes that no
// add revisits — AddThreat never reselects. inMelee classifies a candidate the way
// _owner->IsWithinMeleeRange does per candidate; a nil predicate treats every
// candidate as ranged (conservative: only the 130% gate can switch).
// Returns switched=true when the current victim changed.
func (tm *ThreatManager) Update(elapsedMs int64, inMelee func(uint64) bool) (switched bool, newVictim uint64, dirty bool) {
	if tm == nil {
		return false, 0, false
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	if !tm.ownerCanHaveThreatList || len(tm.entries) == 0 {
		return false, tm.currentVictim, false
	}
	tm.updateTimerMs -= elapsedMs
	if tm.updateTimerMs > 0 {
		return false, tm.currentVictim, false
	}
	tm.updateTimerMs = threatUpdateIntervalMs

	// TauntUpdate's EvaluateSuppressed(true) tail (:459) iterates
	// _threatenedByMe (owner-as-victim on other lists) and never touches
	// a ref on this list; Go re-evaluates taunt expiries here, and the
	// suppressed flag refreshes on the combat tick via SetSuppressedSet
	// (which preserves the stored flag for taunted victims).
	now := time.Now()
	for victim, exp := range tm.tauntExpiry {
		if !exp.IsZero() && now.After(exp) {
			delete(tm.tauntExpiry, victim)
		}
	}

	newVictim = tm.reselectVictimLocked(inMelee)
	// ThreatManager::UpdateVictim (ThreatManager.cpp:522-525): the dirty
	// flag is consumed on the same cadence tick — broadcast
	// SMSG_HIGHEST_THREAT_UPDATE on a switch, SMSG_THREAT_UPDATE when the
	// victim is unchanged but the list moved since the last tick.
	dirty = tm.needClientUpdate
	tm.needClientUpdate = false
	if newVictim != tm.currentVictim {
		tm.currentVictim = newVictim
		return true, newVictim, dirty
	}
	return false, tm.currentVictim, dirty
}

// reselectVictimLocked mirrors ThreatManager::ReselectVictim
// (ThreatManager.cpp:531-585) with the CompareReferencesLT comparator
// (593-601). Callers hold tm.mu. Offline refs are skipped before the
// comparator (ReselectVictim:537 UpdateOffline pass, 546-549 highest-
// unavailable null); only the arms callers feed (phase, via the combat
// tick) can flag a ref offline — death/evade removal still covers the
// dead leg, and unfed arms stay online. Suppressed refs stay in the
// run: IsAvailable includes SUPPRESSED, so a suppressed fixate is
// preferred, a suppressed highest is picked when no online ref
// remains, and the comparator's online-state precedence decides the
// dance — an online candidate beats a suppressed old victim at any
// threat. The taunt precedence is TAUNT > NONE > DETAUNT
// (tauntStateLocked); among equal states the 110%/130% + melee
// dance is exact, including the sorted-walk early-outs.
func (tm *ThreatManager) reselectVictimLocked(inMelee func(uint64) bool) uint64 {
	if len(tm.entries) == 0 {
		return 0
	}
	// Fixated target is always preferred (ReselectVictim:540-541); a stale
	// fixate whose entry is gone falls through like !IsAvailable(), as
	// does an offline fixate. A suppressed fixate stays preferred:
	// IsAvailable includes SUPPRESSED (ThreatManager.h:263).
	if tm.fixateGUID != 0 {
		if _, ok := tm.entries[tm.fixateGUID]; ok && !tm.isOfflineLocked(tm.fixateGUID) {
			return tm.fixateGUID
		}
		// An offline fixate is skipped but survives (ReselectVictim:540-541):
		// _fixateRef is cleared only by FixateTarget(nullptr) (:494-506)
		// or by purging its reference (:801-811) — both already ported
		// (FixateTarget, RemoveThreat). When the victim comes back
		// online this arm returns it again; nothing re-applies it.
	}

	type candidate struct {
		guid       uint64
		threat     float32
		tauntState int
		suppressed bool
	}
	cands := make([]candidate, 0, len(tm.entries))
	for guid := range tm.entries {
		if tm.isOfflineLocked(guid) {
			continue
		}
		cands = append(cands, candidate{guid: guid, threat: tm.effectiveThreatLocked(guid), tauntState: tm.tauntStateLocked(guid), suppressed: tm.isSuppressedLocked(guid)})
	}
	// C++ returns null when the highest reference is unavailable
	// (ReselectVictim:553-554) — with every entry offline there is no
	// candidate at all; every entry suppressed still picks the
	// suppressed highest, since IsAvailable includes SUPPRESSED.
	if len(cands) == 0 {
		return 0
	}
	// Offline refs never reach the comparator: ReselectVictim:546-549
	// returns null when the highest ref is unavailable, and the
	// per-ref UpdateOffline pass (:537) runs before any pick. The
	// flag set covers only the arms callers currently feed (phase);
	// unfed arms stay online, they are not silently treated as offline.
	// Comparator order is CompareReferencesLT (ThreatManager.cpp:593-601):
	// online-state precedence (ONLINE > SUPPRESSED), then taunt-state
	// precedence (TAUNT > NONE > DETAUNT), then threat descending — the
	// heap order ReselectVictim walks.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].suppressed != cands[j].suppressed {
			return !cands[i].suppressed
		}
		if cands[i].tauntState != cands[j].tauntState {
			return cands[i].tauntState > cands[j].tauntState
		}
		return cands[i].threat > cands[j].threat
	})

	old := tm.currentVictim
	if _, ok := tm.entries[old]; !ok {
		old = 0
	}
	// Only an offline old victim is nulled (ReselectVictim:546-548);
	// a suppressed old victim stays in the dance.
	if tm.isOfflineLocked(old) {
		old = 0
	}
	highest := cands[0]
	// If we have no old victim, or the old victim is still highest, it wins.
	if old == 0 || highest.guid == old {
		return highest.guid
	}
	oldSuppressed := tm.isSuppressedLocked(old)
	oldTauntState := tm.tauntStateLocked(old)
	oldThreat := tm.effectiveThreatLocked(old)
	// The 110%/130% + melee dance runs through CompareReferencesLT:
	// state precedence first (an online candidate beats a suppressed
	// old victim at any threat), then taunt, then threat*weight.
	if !tm.compareRefsLTLocked(oldSuppressed, oldTauntState, oldThreat, highest.suppressed, highest.tauntState, highest.threat, 1.1) {
		return old
	}
	if tm.compareRefsLTLocked(oldSuppressed, oldTauntState, oldThreat, highest.suppressed, highest.tauntState, highest.threat, 1.3) {
		return highest.guid
	}
	// Between 110% and 130% it needs melee range.
	if inMelee != nil && inMelee(highest.guid) {
		return highest.guid
	}
	// The highest is ranged and below 130%: walk the sorted list for a
	// melee candidate above 110% beneath it.
	for _, c := range cands[1:] {
		if c.guid == old {
			return old
		}
		if !tm.compareRefsLTLocked(oldSuppressed, oldTauntState, oldThreat, c.suppressed, c.tauntState, c.threat, 1.1) {
			return old
		}
		if inMelee != nil && inMelee(c.guid) {
			return c.guid
		}
	}
	// C++ ABORTs here ("manager desync"); Go keeps the old victim.
	return old
}

// compareRefsLTLocked mirrors ThreatManager::CompareReferencesLT
// (ThreatManager.cpp:593-601): true when the old victim is LOWER than
// the candidate — online-state precedence (ONLINE > SUPPRESSED), then
// taunt-state precedence (TAUNT > NONE > DETAUNT, tauntStateLocked
// levels), then oldThreat*weight < candidate threat. Callers hold tm.mu.
func (tm *ThreatManager) compareRefsLTLocked(oldSuppressed bool, oldTauntState int, oldThreat float32, candSuppressed bool, candTauntState int, candThreat, weight float32) bool {
	if oldSuppressed != candSuppressed {
		return oldSuppressed
	}
	if oldTauntState != candTauntState {
		return oldTauntState < candTauntState
	}
	return oldThreat*weight < candThreat
}

// AddThreat adds threat for a victim. Target switching never happens
// here — C++ AddThreat never reselects (ThreatManager.cpp:379-410);
// selection rides the 1s Update tick (UpdateVictim->ReselectVictim),
// or installs immediately only when there is no current victim.
// Reference: TrinityCore ThreatManager::AddThreat (ThreatManager.cpp:308-410) /
// ReselectVictim (531-585) / CompareReferencesLT (593-601) / UpdateVictim (516-528).
// The 110%/130% switch gate matches C++ exactly, including the strict-greater
// boundary (CompareReferencesLT uses `<`, so equal threat never switches):
// a candidate breaks the current victim at >110% only in melee range,
// otherwise it needs >130% — evaluated on the Update tick, not the add.
// No eager switch: an add only lands the amount; a 115% ranged add C++
// would keep loses if the old victim's threat rises before the tick, and
// the tick's reselectVictimLocked runs the full ReselectVictim, sorted
// walk included (a ranged top below 130% does not block a melee candidate
// above 110% beneath it).
// Bridged: ThreatReference::AddThreat negative amounts reduce the entry
// floored at 0 (ThreatManager.cpp:40-41); a zero add on an existing entry is a
// no-op, but on a NEW victim it still creates the entry and runs the victim
// leg (ThreatManager.cpp:308-410) — the EngageWithTarget 0.0f seed
// (Unit.cpp:8429-8438) registers the acquirer with zero threat. A decrease
// never clears the 110%/130% switch gate — the tick's reselect compares
// GetThreat (base plus the temp modifier, floored). The melee test runs
// on the Update tick (reselectVictimLocked's inMelee callback,
// combat-reach-based via inMeleeThreatRange, Unit::IsWithinMeleeRange ->
// GetMeleeRange, Unit.cpp:599-618), matching the C++ per-candidate test
// positionally; the inMelee argument here is retained for the call sites
// and no longer gates anything inside the add.
// Documented deltas: the offline amount gate reads the stored flag
// (SetOfflineSet, refreshed on the combat step tick), so an amount
// arriving between ticks gates on state up to one tick stale — the
// same shape as C++, whose existing-ref leg gates on the state last
// refreshed by ReselectVictim's UpdateOffline pass (ThreatManager.cpp:
// 537). A NEW victim's first amount is gated synchronously only at
// call sites that evaluate it ahead of the call (creatureAddThreat /
// SeedNewVictimState, ThreatManager.cpp:402-407); unseeded callers keep
// the one-tick window, with the flag landing on the next combat tick.
// A suppressed existing ref receives no amount (C++
// IsOnline gate :390): the stored flag refreshes on the combat step
// tick via threatSuppressedSet (suppress-only for refs that were
// online — a lapsed condition promotes only at AddThreat :386), and
// creatureAddThreat promotes a no-longer-suppressed ref synchronously
// ahead of this call (ThreatManager.cpp:379-393), so the gate below
// only fires for raw AddThreat callers and unresolvable victims,
// which stay suppressed until a resolving creatureAddThreat
// promotes them. A NEW victim's first amount is gated on a seeded suppressed
// flag the same way, evaluated at add time by threatVictimSuppressed
// (creatureAddThreat, C++ :402-407). Unfed
// ShouldBeOffline arms stay online; DETAUNT
// (SPELL_AURA_MOD_DETAUNT) is modeled per reference (detauntExpiry,
// tauntStateLocked) and sorts below NONE in CompareReferencesLT;
// ProcessAIUpdates/JustStartedThreateningMe (boss hooks ride the new-victim
// broadcast instead). FixateTarget and the taunt-state model are bridged:
// the Update tick runs the full ReselectVictim every second, honoring
// fixate preference and taunt precedence; AddThreat installs only on an
// empty current victim and never switches eagerly.
// Out of scope for this unit: the threat-redirect registry itself is
// bridged on the session (spell_threat.go: redirectThreatRegistry,
// consumed by splitThreatRedirects at every AddThreat site whose C++ call
// leaves ignoreRedirects=false). The vehicle-base leg of C++ AddThreat
// (ThreatManager.cpp:319-325) rides creatureAddThreatWithRedirect above,
// ahead of the registry split. getThreatMultiplier covers stance/aura
// SPELL_AURA_MOD_THREAT; the CalculateModifiedThreat spell-mod leg
// (SPELLMOD_THREAT) is bridged on the HandleThreatSpells cast-threat path
// (spell_threat.go: handleSpellInitialThreat).
func (tm *ThreatManager) AddThreat(victim uint64, amount float32, inMelee bool) (switched bool, newVictim uint64) {
	if victim == 0 {
		return false, tm.currentVictim
	}
	// ThreatManager::AddThreat (ThreatManager.cpp:328-339): a unit that
	// cannot have a threat list (pets, totems, triggers, player-summoned
	// minions/guardians) never creates threat refs — combat state only,
	// which the callers' engagement path already maintains. The redirect
	// consumption below is likewise skipped: in C++ it runs inside AddThreat
	// after this early return, so callers must also guard the redirect arm
	// (see OwnerCanHaveThreatList).
	if !tm.ownerCanHaveThreatList {
		return false, tm.currentVictim
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	// ThreatManager::AddThreat (ThreatManager.cpp:308-410): the new-target leg
	// creates the ThreatReference and applies the amount through
	// ThreatReference::AddThreat even when the amount is 0 — Unit::EngageWithTarget
	// seeds 0.0f (Unit.cpp:8429-8438), and the zero add still registers the entry
	// and runs the victim leg. ThreatReference::AddThreat (ThreatManager.cpp:40-41)
	// no-ops on 0 and floors negatives at 0.
	oldThreat, exists := tm.entries[victim]
	var newThreat float32
	if !exists {
		if amount < 0 {
			amount = 0
		}
		newThreat = amount
		// ThreatManager::AddThreat (ThreatManager.cpp:402-407): the
		// new ref runs UpdateOffline synchronously and the amount lands
		// only through the IsOnline gate. A victim the caller evaluated
		// offline or suppressed ahead of this call carries a seeded flag
		// (SeedNewVictimState), so its entry is created with zero threat;
		// unseeded callers never have a flag here — SetOfflineSet /
		// SetSuppressedSet drop unknown GUIDs — so the gates below are
		// vacuous for them and the first amount lands on the next
		// combat-tick refresh at most one step tick later.
		if tm.isOfflineLocked(victim) || tm.isSuppressedLocked(victim) {
			newThreat = 0
		}
		tm.entries[victim] = newThreat
		// ThreatManager::PutThreatListRef (ThreatManager.cpp:793) marks
		// the client list dirty on every new ref.
		tm.needClientUpdate = true
		// With no current victim the new ref installs through
		// UpdateVictim (C++ :402-410 + :516-528): ReselectVictim
		// picks the comparator-highest available ref — fixate first,
		// then online/taunt/threat order — which need not be the
		// adding victim when another entry outranks it. An offline
		// new victim never installs: the reselect returns null over
		// an unavailable ref (or another available ref). A suppressed
		// new victim is available and installs like an online one
		// (IsAvailable includes SUPPRESSED, ThreatManager.h:263).
		// With a current victim C++ runs ProcessAIUpdates only (no
		// re-selection) — the 1s Update tick reselects.
		if tm.currentVictim == 0 {
			tm.currentVictim = tm.reselectVictimLocked(nil)
			return false, tm.currentVictim
		}
		return false, tm.currentVictim
	} else {
		// ThreatReference::AddThreat: zero is a no-op on an existing entry;
		// negatives reduce, floored at zero. A decrease never clears the
		// 110%/130% switch gate for the adding victim. The switch gate
		// compares GetThreat — base plus the temp modifier, floored.
		if amount == 0 {
			return false, tm.currentVictim
		}
		// ThreatManager::AddThreat (ThreatManager.cpp:379-393): an
		// existing ref that is offline receives no amount — the
		// IsOnline gate on the stored state. The entry survives and
		// no victim leg runs.
		if tm.isOfflineLocked(victim) {
			return false, tm.currentVictim
		}
		// ThreatManager::AddThreat (ThreatManager.cpp:379-393): an
		// existing ref that is suppressed receives no amount either
		// — the same IsOnline gate on the stored state, refreshed on
		// the combat step tick by threatSuppressedSet (suppress-only
		// for refs that were online — a lapsed condition promotes
		// only at AddThreat :386). C++ promotes a no-longer-suppressed
		// ref synchronously here (:386) and adds the amount;
		// creatureAddThreat does the same ahead of this call for
		// resolved victims, so this gate only fires for raw AddThreat
		// callers and unresolvable victims, which stay suppressed
		// until a resolving creatureAddThreat promotes them. A new victim's first amount IS
		// gated: C++ creates the ref through UpdateOffline (:402-407)
		// and adds through IsOnline, and Go seeds the suppressed flag
		// for it in creatureAddThreat (threatVictimSuppressed).
		if tm.isSuppressedLocked(victim) {
			return false, tm.currentVictim
		}
		// ThreatReference::AddThreat (ThreatManager.cpp:49) marks the
		// client list dirty on every nonzero add.
		tm.needClientUpdate = true
		newThreat = oldThreat + amount
		if newThreat < 0 {
			newThreat = 0
		}
		tm.entries[victim] = newThreat
		// ThreatManager::AddThreat (ThreatManager.cpp:379-393): an
		// existing ref takes the amount and returns — no
		// re-selection. Selection waits for the 1s Update tick.
		return false, tm.currentVictim
	}
}

// SetThreat sets absolute threat for a victim (e.g. taunt).
func (tm *ThreatManager) SetThreat(victim uint64, amount float32) (switched bool, newVictim uint64) {
	if victim == 0 {
		return false, tm.currentVictim
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	// SetThreat is a Go-only direct write (C++ has no ThreatManager::SetThreat);
	// the write marks the client list dirty the way every nonzero C++
	// threat write does (ThreatReference::AddThreat, ThreatManager.cpp:49).
	tm.entries[victim] = amount
	tm.needClientUpdate = true
	if tm.currentVictim == 0 || tm.effectiveThreatLocked(victim) > tm.effectiveThreatLocked(tm.currentVictim) {
		tm.currentVictim = victim
		return true, victim
	}
	return false, tm.currentVictim
}

// MatchUnitThreatToHighestThreat sets the victim's threat equal to the highest threat currently on the creature.
// Reference: TrinityCore ThreatManager::MatchUnitThreatToHighestThreat (ThreatManager.cpp:419-437).
// The "highest" is the heap's top (CompareReferencesLT, ThreatManager.cpp:593-601):
// online-state precedence first (ONLINE > SUPPRESSED), then taunt-state
// precedence, then effective threat descending — with the taunt-skip leg
// (ThreatManager.cpp:424-429): a taunting highest yields to a next
// available ref with strictly more threat. Offline refs are skipped
// (the highest-unavailable early return, :424-429).
// The delta runs through the AddThreat entry legs
// (ThreatManager.cpp:379-410) with ignoreModifiers/ignoreRedirects, which
// keeps the redirect registry untouched: a missing entry is created
// (PutThreatListRef, ThreatManager.cpp:793, marks the client list dirty),
// then ThreatReference::AddThreat (ThreatManager.cpp:38-47) applies the delta
// through the IsOnline gate — an offline or still-suppressed victim's delta
// is dropped, and a no-longer-suppressed victim was promoted synchronously
// ahead of this call (evaluateThreatVictimState, :386), so the gate below
// reads the evaluated state for resolved victims and the stored flag for
// unresolvable ones. A zero delta is a no-op with no dirty mark, negatives
// floor at 0.
// Victim selection is the AddThreat legs verbatim: with a current victim the
// existing-entry leg selects nothing (the new-entry leg runs ProcessAIUpdates
// hooks only) — the 1s Update tick reselects, where the taunt-state
// precedence (ReselectVictim, ThreatManager.cpp:540-585) promotes the taunter
// while its bridged MOD_TAUNT state lives, so the victim switches on the tick
// exactly like C++ rather than inside the taunt. Only a missing current
// victim reselects immediately (UpdateVictim, ThreatManager.cpp:516-528).
func (tm *ThreatManager) MatchUnitThreatToHighestThreat(victim uint64) (switched bool, newVictim uint64) {
	if victim == 0 {
		return false, tm.currentVictim
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	// ThreatManager::MatchUnitThreatToHighestThreat (ThreatManager.cpp:419-437)
	// returns early on an empty list — no seed, no victim change.
	if len(tm.entries) == 0 {
		return false, tm.currentVictim
	}

	type candidate struct {
		guid       uint64
		threat     float32
		tauntState int
		suppressed bool
	}
	cands := make([]candidate, 0, len(tm.entries))
	for guid := range tm.entries {
		if tm.isOfflineLocked(guid) {
			continue
		}
		cands = append(cands, candidate{guid: guid, threat: tm.effectiveThreatLocked(guid), tauntState: tm.tauntStateLocked(guid), suppressed: tm.isSuppressedLocked(guid)})
	}
	// C++ returns early when the highest ref is unavailable
	// (ThreatManager.cpp:424-429): with every ref offline there is no
	// highest to match to, so the taunt matches nothing.
	if len(cands) == 0 {
		return false, tm.currentVictim
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].suppressed != cands[j].suppressed {
			return !cands[i].suppressed
		}
		if cands[i].tauntState != cands[j].tauntState {
			return cands[i].tauntState > cands[j].tauntState
		}
		return cands[i].threat > cands[j].threat
	})
	highest := cands[0]
	// The taunt-skip leg (ThreatManager.cpp:424-429): a taunting highest
	// yields to the next available ref with strictly more threat.
	// IsTaunting() is _taunted >= TAUNT_STATE_TAUNT (ThreatManager.h:267),
	// so any sequenced taunt state qualifies, not just flat TAUNT (2).
	if highest.tauntState >= tauntStateTaunt && len(cands) > 1 && cands[1].threat > highest.threat {
		highest = cands[1]
	}

	delta := highest.threat - tm.effectiveThreatLocked(victim)
	if _, ok := tm.entries[victim]; !ok {
		// PutThreatListRef (ThreatManager.cpp:793) marks the client list
		// dirty on every new ref — even when the delta below no-ops.
		tm.entries[victim] = 0
		tm.needClientUpdate = true
	}
	// ThreatReference::AddThreat (ThreatManager.cpp:38-47): a zero delta is
	// a no-op with no dirty mark; a negative delta floors the base at 0;
	// any nonzero write marks the client list dirty (ThreatManager.cpp:49).
	// The IsOnline gate (ThreatManager.cpp:379-393) drops the delta for an
	// offline or still-suppressed victim — the entry still installs at 0
	// for a new victim, matching C++'s create-then-gate order.
	if delta != 0 && !tm.isOfflineLocked(victim) && !tm.isSuppressedLocked(victim) {
		newThreat := tm.entries[victim] + delta
		if newThreat < 0 {
			newThreat = 0
		}
		tm.entries[victim] = newThreat
		tm.needClientUpdate = true
	}
	// Victim selection (ThreatManager.cpp:379-410): the AddThreat route
	// reselects only when there is no current victim; with one, the
	// victim stays until the Update tick's taunt-precedence reselect.
	if tm.currentVictim == 0 {
		if nv := tm.reselectVictimLocked(nil); nv != 0 && nv != tm.currentVictim {
			tm.currentVictim = nv
			return true, nv
		}
	}
	return false, tm.currentVictim
}

// RemoveThreat removes a victim from the threat table and re-evaluates the top
// victim through ReselectVictim (ThreatManager.cpp:531-585, reached via
// ClearThreat's UpdateVictim leg): taunt precedence first, then threat, with
// the fixated victim preferred — not a raw effective-threat max, which
// ignored both taunt state and fixate.
func (tm *ThreatManager) RemoveThreat(victim uint64) (switched bool, newVictim uint64) {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	delete(tm.entries, victim)
	delete(tm.tempMods, victim)
	// A re-added victim starts ONLINE (new ref, ThreatManager.cpp:402-404);
	// stale suppressed/deferred flags must not survive the purge.
	delete(tm.suppressed, victim)
	delete(tm.suppressDeferred, victim)
	// ThreatManager.cpp:809-810: purging the fixated reference clears the
	// fixate; the victim's taunt state dies with its reference.
	if tm.fixateGUID == victim {
		tm.fixateGUID = 0
	}
	delete(tm.tauntExpiry, victim)
	delete(tm.tauntOrder, victim)
	// ThreatManager.cpp:801-811 (PurgeThreatListRef): the detaunt state
	// dies with the reference, like the taunt state above.
	delete(tm.detauntExpiry, victim)
	delete(tm.offline, victim)
	if tm.currentVictim == victim {
		tm.currentVictim = 0
		tm.currentVictim = tm.reselectVictimLocked(nil)
		return true, tm.currentVictim
	}
	return false, tm.currentVictim
}

// ScaleThreat multiplies a victim's threat entry by factor.
// Reference: ThreatReference::ScaleThreat (ThreatManager.cpp:52-61) no-ops on a
// factor of 1 and clamps negative factors at 0; ThreatManager::ScaleThreat
// (ThreatManager.cpp:412-417) only touches an existing entry, so a victim with
// no entry is a no-op. C++ selects no victim here — reselect happens only in
// UpdateVictim on the 1s tick — so the returned victim is always the current
// one and the tick broadcasts any switch; the old eager max-pick ignored
// taunt precedence, fixate and the 110%/130% gates.
func (tm *ThreatManager) ScaleThreat(victim uint64, factor float32) (switched bool, newVictim uint64) {
	if victim == 0 || factor == 1 {
		return false, tm.currentVictim
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()

	threat, ok := tm.entries[victim]
	if !ok {
		return false, tm.currentVictim
	}
	if factor < 0 {
		factor = 0
	}
	tm.entries[victim] = threat * factor
	// ThreatReference::ScaleThreat (ThreatManager.cpp:61) marks the client
	// list dirty (the factor==1 early leg above is the C++ no-op).
	tm.needClientUpdate = true
	return false, tm.currentVictim
}

// handleEffectModifyThreatPercent processes SPELL_EFFECT_MODIFY_THREAT_PERCENT (125).
// Reference: Spell::EffectModifyThreatPercent (SpellEffects.cpp:4915) runs at
// SPELL_EFFECT_HANDLE_HIT_TARGET per unit target:
// unitTarget->GetThreatManager().ModifyThreatByPercent(unitCaster, damage),
// where ModifyThreatByPercent (ThreatManager.h:143) no-ops on percent 0 and
// scales by 0.01*(100+percent). The CanHaveThreatList gate
// (ThreatManager.cpp:156-179) skips pets, totems, triggers and
// player-summoned minions/guardians; charmed creatures keep their lists,
// so they are not skipped — ScaleThreat only touches an existing entry,
// so the gate is outcome-equivalent to C++'s unguarded call.
func (s *session) handleEffectModifyThreatPercent(ctx context.Context, spell wotlk.Spell, eff wotlk.SpellEffect, hitTargets []uint64) {
	if s == nil || s.server == nil || s.player == nil {
		return
	}
	damage := eff.CalcValueForLevel(spell, uint32(s.player.Level))
	if damage == 0 {
		return
	}
	factor := float32(0.01 * float64(100+damage))
	for _, targetGUID := range hitTargets {
		if targetGUID == 0 {
			continue
		}
		if s.server.isTotemGUID(targetGUID) {
			continue
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, targetGUID)
		if motion == nil || motion.Evading || !motionCanHaveThreatList(motion) || motion.ThreatMgr == nil {
			s.server.motionMu.Unlock()
			continue
		}
		tm := motion.ThreatMgr
		s.server.motionMu.Unlock()

		// ScaleThreat selects no victim (ThreatManager.cpp:412-417); the
		// 1s Update tick reselects and broadcasts any switch.
		tm.ScaleThreat(s.playerGUID, factor)
	}
	_ = ctx
}

// HasVictim reports whether victim holds an entry in the threat table.
// Used by the RemoveMeFromThreatLists bridge (ThreatManager.cpp:690-697):
// removal tests entry existence, not a positive value.
func (tm *ThreatManager) HasVictim(victim uint64) bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()

	_, ok := tm.entries[victim]
	return ok
}

// ResetThreat zeroes every threat value while keeping the entries, so the
// owner keeps its victim list and does not evade. It mirrors TC's
// ThreatReference::ScaleThreat(0.0f), which scales only _baseAmount — the Go
// entries map holds _baseAmount (tempMods mirrors _tempModifier), so temp
// modifiers, the current victim and taunt state are left untouched.
// Reference: TrinityCore ThreatManager::ResetAllThreat via
// ScriptedAI::ResetThreatList.
func (tm *ThreatManager) ResetThreat() {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	for guid := range tm.entries {
		tm.entries[guid] = 0
	}
}

// ClearThreat wipes the threat table on evade or death.
// Reference: TrinityCore ThreatManager::ClearAllThreat.
func (tm *ThreatManager) ClearThreat() {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.entries = make(map[uint64]float32)
	tm.tempMods = make(map[uint64]int32)
	tm.suppressed = make(map[uint64]bool)
	tm.offline = make(map[uint64]bool)
	tm.currentVictim = 0
	tm.fixateGUID = 0
	tm.tauntExpiry = make(map[uint64]time.Time)
	tm.tauntOrder = make(map[uint64]uint64)
	// ThreatManager.cpp:483-492 (ClearAllThreat): every reference is
	// freed, so the per-reference detaunt state dies with them.
	tm.detauntExpiry = make(map[uint64]time.Time)
}

// GetCurrentVictim returns the current primary threat target.
// Reference: TrinityCore ThreatManager::GetCurrentVictim
// (ThreatManager.cpp:210-217), which re-runs UpdateVictim when the current
// reference went offline — Go re-selects when the current victim no longer
// holds an entry, or when it is flagged offline (phase arm fed by the
// combat tick; unfed arms stay online). Suppressed state still has no
// reselect here: a suppressed current victim is kept, matching C++
// IsAvailable. Entries are removed explicitly on death/evade.
func (tm *ThreatManager) GetCurrentVictim() uint64 {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if tm.currentVictim != 0 {
		if _, ok := tm.entries[tm.currentVictim]; !ok {
			tm.currentVictim = tm.reselectVictimLocked(nil)
		} else if tm.isOfflineLocked(tm.currentVictim) {
			tm.currentVictim = tm.reselectVictimLocked(nil)
		}
	}
	return tm.currentVictim
}

// GetThreat returns the threat value for a victim.
// ThreatReference::GetThreat (ThreatManager.h:260): the base amount plus the
// SPELL_AURA_MOD_TOTAL_THREAT temp modifier, floored at zero.
func (tm *ThreatManager) GetThreat(victim uint64) float32 {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.effectiveThreatLocked(victim)
}

// IsEmpty returns true if there are no targets threatening the creature.
func (tm *ThreatManager) IsEmpty() bool {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return len(tm.entries) == 0
}

// SortedEntries returns protocol-ready ThreatEntry slice sorted descending by threat.
// It is the raw list: every entry, including offline and suppressed refs —
// the GetThreatList/GetThreatenedByMeList iteration C++ non-pick consumers
// use (CreatureMethods::GetAITargets, GetAITargetsCount; membership checks).
// Broadcasts and target picks use SortedEntriesAvailable instead.
func (tm *ThreatManager) SortedEntries() []protocol.ThreatEntry {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.sortedEntriesLocked(false)
}

// SortedEntriesAvailable returns the threat-desc entries with offline refs
// removed: the SendThreatListToClients rule (ThreatManager.cpp:770-787 —
// !IsAvailable refs are skipped, suppressed refs included) and the
// SelectTargetList rule (UnitAI.h — offline refs skipped in both the
// sorted and unsorted builds). Only broadcast sites and target picks
// call this; raw iterators keep SortedEntries.
func (tm *ThreatManager) SortedEntriesAvailable() []protocol.ThreatEntry {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.sortedEntriesLocked(true)
}

// sortedEntriesLocked builds the threat-desc protocol list; availableOnly
// drops offline refs. Callers hold tm.mu.
func (tm *ThreatManager) sortedEntriesLocked(availableOnly bool) []protocol.ThreatEntry {
	list := make([]protocol.ThreatEntry, 0, len(tm.entries))
	for guid := range tm.entries {
		if availableOnly && tm.isOfflineLocked(guid) {
			continue
		}
		// Client threat packets carry GetThreat (ThreatManager.cpp:212-213
		// SendThreatListToClients) — base plus the temp modifier.
		threat := tm.effectiveThreatLocked(guid)
		list = append(list, protocol.ThreatEntry{
			VictimGUID: guid,
			Threat:     uint32(threat * 100),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].Threat > list[j].Threat
	})
	return list
}

// threatDebugEntry is one sorted threat-list row for the ".debug threat"
// report (cs_debug.cpp:769): the effective threat plus the live taunt,
// suppressed and offline markers of the C++ row text.
type threatDebugEntry struct {
	victimGUID uint64
	threat     float32
	taunted    bool
	detaunted  bool
	suppressed bool
	offline    bool
}

// DebugEntries returns the threat list sorted descending by effective
// threat, the GetSortedThreatList order of HandleDebugThreatListCommand.
// The detaunt marker reads the stored detaunt state; the offline marker
// reads the stored flag set.
func (tm *ThreatManager) DebugEntries() []threatDebugEntry {
	if tm == nil {
		return nil
	}
	tm.mu.Lock()
	defer tm.mu.Unlock()
	list := make([]threatDebugEntry, 0, len(tm.entries))
	for guid := range tm.entries {
		list = append(list, threatDebugEntry{
			victimGUID: guid,
			threat:     tm.effectiveThreatLocked(guid),
			taunted:    tm.isTauntedLocked(guid),
			detaunted:  tm.isDetauntedLocked(guid),
			suppressed: tm.isSuppressedLocked(guid),
			offline:    tm.isOfflineLocked(guid),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].threat > list[j].threat
	})
	return list
}

// Threat broadcast helpers
// broadcastThreatUpdateInInstance fans SMSG_THREAT_UPDATE out to the
// visibility set around the threat owner (ThreatManager::SendThreatListToClients,
// ThreatManager.cpp:770-788: _owner->SendMessageToSet(&data, false)); the
// phase leg keys on the owner's motion phase (GridNotifiers.cpp:253-274),
// threaded from the caller — resolving it here would risk motionMu deadlock
// at lock-holding callers. A 0 phase reads as PHASEMASK_NORMAL.
func (s *Server) broadcastThreatUpdateInInstance(mapID, instanceID uint32, x, y, z float32, creatureGUID uint64, list []protocol.ThreatEntry, phase uint32) {
	payload := protocol.BuildThreatUpdate(creatureGUID, list)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_THREAT_UPDATE), payload, mapID, instanceID, x, y, z, phase)
}

func (s *Server) broadcastHighestThreatUpdateInInstance(mapID, instanceID uint32, x, y, z float32, creatureGUID, highestGUID uint64, list []protocol.ThreatEntry, phase uint32) {
	payload := protocol.BuildHighestThreatUpdate(creatureGUID, highestGUID, list)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_HIGHEST_THREAT_UPDATE), payload, mapID, instanceID, x, y, z, phase)
}

// pendingAttackStart is a victim-switch SMSG_ATTACK_START captured under
// motionMu: the visible-set broadcast reads motionMu through its seer
// lookup, so it must run after the lock drops (the taunt/twin precedent).
// CreatureAI::UpdateVictim (CreatureAI.cpp:240-260) AttackStarts a
// differing SelectVictim on the non-passive leg; a switch made outside the
// step tick is captured here and flushed after unlock, since the tick's own
// broadcast only covers its reselect. AddThreat never switches — its victim
// changes ride the tick. Zero creature/victim entries are skipped.
type pendingAttackStart struct {
	creature, victim  uint64
	mapID, instanceID uint32
	x, y, z           float32
	phase             uint32
}

func (s *Server) broadcastPendingAttackStarts(pending ...pendingAttackStart) {
	if s == nil {
		return
	}
	for _, p := range pending {
		if p.creature == 0 || p.victim == 0 {
			continue
		}
		// Unit::Attack (Unit.cpp:5736): the switch Attack sends
		// AI_REACTION_HOSTILE ahead of SMSG_ATTACK_START, gated on
		// !IsControlledByPlayer && !IsNPCBotOrPet. A motion that no
		// longer resolves keeps the packet pair.
		if m := s.findCreatureMotion(p.mapID, p.instanceID, p.creature); m == nil || (!creatureAttackControlledByPlayer(m) && !motionIsPet(m)) {
			s.broadcastAIReactionAt(p.mapID, p.instanceID, p.creature, 2, p.x, p.y, p.z, p.phase)
		}
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(p.creature, p.victim), p.mapID, p.instanceID, p.x, p.y, p.z, p.phase)
	}
}

// pendingHighestThreatUpdate is a victim-switch SMSG_HIGHEST_THREAT_UPDATE
// captured under motionMu: like pendingAttackStart, the visible-set
// broadcast reads motionMu through its seer lookup, so it must run after
// the lock drops. Zero creature entries are skipped.
type pendingHighestThreatUpdate struct {
	creature, highest uint64
	mapID, instanceID uint32
	x, y, z           float32
	list              []protocol.ThreatEntry
	phase             uint32
}

func (s *Server) broadcastPendingHighestThreatUpdates(pending ...pendingHighestThreatUpdate) {
	if s == nil {
		return
	}
	for _, p := range pending {
		if p.creature == 0 {
			continue
		}
		s.broadcastHighestThreatUpdateInInstance(p.mapID, p.instanceID, p.x, p.y, p.z, p.creature, p.highest, p.list, p.phase)
	}
}

// pendingThreatClear is a SMSG_THREAT_CLEAR captured under motionMu: like
// pendingHighestThreatUpdate, the visible-set broadcast reads motionMu
// through its seer lookup, so it must run after the lock drops. Zero
// creature entries are skipped.
type pendingThreatClear struct {
	creature          uint64
	mapID, instanceID uint32
	x, y, z           float32
	phase             uint32
}

func (s *Server) broadcastPendingThreatClears(pending ...pendingThreatClear) {
	if s == nil {
		return
	}
	for _, p := range pending {
		if p.creature == 0 {
			continue
		}
		s.broadcastThreatClearInInstance(p.mapID, p.instanceID, p.x, p.y, p.z, p.creature, p.phase)
	}
}

// sumThreatTempModifier sums the SPELL_AURA_MOD_TOTAL_THREAT (aura 103)
// effect amounts over a unit's active auras — the mod computed by
// ThreatManager::UpdateMyTempModifiers (ThreatManager.cpp:699-704). The
// per-effect amounts ride aura.Amounts aligned with the spell's effect
// indices, the same alignment activeAuraHasEffect uses for its type check.
func sumThreatTempModifier(data *wotlk.Store, auras map[uint32]*activeAura) int32 {
	if data == nil {
		return 0
	}
	var mod int32
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if index >= len(aura.Amounts) {
				break
			}
			if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == spellAuraModTotalThreat {
				mod += aura.Amounts[index]
			}
		}
	}
	return mod
}

// threatTempModifierForUnit computes the unit's current
// SPELL_AURA_MOD_TOTAL_THREAT additive modifier. Player casters resolve
// through their session's activeAuras (castMu); creature casters through the
// server's activeCreatureAuras (auraMu).
func (s *Server) threatTempModifierForUnit(unitGUID uint64, mapID, instanceID uint32) int32 {
	if s == nil || unitGUID == 0 {
		return 0
	}
	if sess := s.findSessionByGUID(unitGUID); sess != nil {
		sess.castMu.Lock()
		defer sess.castMu.Unlock()
		return sumThreatTempModifier(s.Data, sess.activeAuras)
	}
	motion := s.findCreatureMotion(mapID, instanceID, unitGUID)
	if motion == nil {
		return 0
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	return sumThreatTempModifier(s.Data, s.activeCreatureAuras[creatureAuraKeyForMotion(motion)])
}

// refreshThreatTempModifier recomputes the unit's SPELL_AURA_MOD_TOTAL_THREAT
// additive modifier and pushes it onto every creature threat list holding the
// unit — the Go analog of AuraEffect::HandleAuraModTotalThreat
// (SpellAuraEffects.cpp:2746-2772) driving
// ThreatManager::UpdateMyTempModifiers (ThreatManager.cpp:699-718) over the
// caster's _threatenedByMe refs. C++ fires the handler on 103-aura
// apply/change-amount with a player target and updates the AURA CASTER's
// manager, so callers pass the caster GUID, not the target's. Like C++ the
// push touches only existing entries (new refs start at 0) and does not
// switch victims eagerly — the 1s Update tick reselects on the new values.
func (s *Server) refreshThreatTempModifier(mapID, instanceID uint32, unitGUID uint64) {
	if s == nil || unitGUID == 0 {
		return
	}
	mod := s.threatTempModifierForUnit(unitGUID, mapID, instanceID)
	var managers []*ThreatManager
	s.motionMu.Lock()
	for _, motion := range s.motionMapLocked(mapID, instanceID) {
		if motion == nil || motion.ThreatMgr == nil {
			continue
		}
		if motion.ThreatMgr.HasVictim(unitGUID) {
			managers = append(managers, motion.ThreatMgr)
		}
	}
	s.motionMu.Unlock()
	for _, tm := range managers {
		tm.SetTempModifier(unitGUID, mod)
	}
}

func (s *Server) broadcastThreatRemoveInInstance(mapID, instanceID uint32, x, y, z float32, creatureGUID, victimGUID uint64, phase uint32) {
	payload := protocol.BuildThreatRemove(creatureGUID, victimGUID)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_THREAT_REMOVE), payload, mapID, instanceID, x, y, z, phase)
}

// removeThreatVictimFromAllLists drops victimGUID from every other unit's
// threat table on the map/instance.
// Reference: TrinityCore ThreatManager::RemoveMeFromThreatLists
// (ThreatManager.cpp:690-697), reached on evade via CombatStop(true) ->
// CombatManager::EndAllPvECombat (CombatManager.cpp:344-350) and on death
// via Unit::setDeathState -> CombatStop (Unit.cpp:8901-8907) — the
// setDeathState pairing of RemoveMeFromThreatLists (the dead unit as
// victim in everyone else's table) with ClearAllThreat (the dead unit's
// own table). Per-victim removal sends SMSG_THREAT_REMOVE
// (SendRemoveToClients, ThreatManager.cpp:477) and re-evaluates the top
// victim (RemoveThreat / UpdateVictim).
func (s *Server) removeThreatVictimFromAllLists(mapID, instanceID uint32, victimGUID uint64) {
	if s == nil || victimGUID == 0 {
		return
	}
	var owners []uint64
	s.motionMu.Lock()
	for guid, motion := range s.motionMapLocked(mapID, instanceID) {
		if guid == victimGUID || motion == nil || motion.ThreatMgr == nil {
			continue
		}
		if motion.ThreatMgr.HasVictim(victimGUID) {
			owners = append(owners, guid)
		}
	}
	s.motionMu.Unlock()
	for _, ownerGUID := range owners {
		motion := s.findCreatureMotion(mapID, instanceID, ownerGUID)
		if motion == nil || motion.ThreatMgr == nil {
			continue
		}
		motion.ThreatMgr.RemoveThreat(victimGUID)
		s.broadcastThreatRemoveInInstance(mapID, instanceID, motion.X, motion.Y, motion.Z, ownerGUID, victimGUID, motion.PhaseMask)
	}
}

// threatVictimIsPlayerControlled reports whether victimGUID carries
// UNIT_FLAG_PLAYER_CONTROLLED (0x8) — the raw flag test
// SetImmuneToPC/NPC run on the other unit (Unit.cpp:8463/8486). The
// flag alone decides: a MOD_FACTION player with the flag cleared
// reads NPC, a pet whose flag was script-cleared reads NPC.
// Unresolvable GUIDs read as wild creatures.
func (s *Server) threatVictimIsPlayerControlled(mapID, instanceID uint32, victimGUID uint64) bool {
	if sess := s.findSessionByGUID(victimGUID); sess != nil && sess.player != nil {
		return sess.player.UnitFlags&unitFlagPlayerControlled != 0
	}
	if motion := s.findCreatureMotion(mapID, instanceID, victimGUID); motion != nil {
		s.motionMu.Lock()
		pc := motion.UnitFlags&unitFlagPlayerControlled != 0
		s.motionMu.Unlock()
		return pc
	}
	return false
}

// engageFriendly is the IsFriendlyTo leg of CombatManager::
// CanBeginCombat (CombatManager.cpp:57-58) for an engage pair:
// friendly either way refuses; neutral passes.
func (s *Server) engageFriendly(motion *creatureMotion, sess *session, vm *creatureMotion) bool {
	if sess != nil && sess.player != nil {
		return s.isFriendlyFaction(motion.Faction, s.creatureExplicitTargetPlayerPos(sess))
	}
	if vm != nil {
		// CombatManager.cpp:57 checks both directions; the template
		// reaction is asymmetric (hostile-first / HOSTILE_BY_DEFAULT
		// read the reacting side), so the reverse leg can differ.
		return s.creatureTemplateFriendlyTo(motion.Faction, vm.Faction) || s.creatureTemplateFriendlyTo(vm.Faction, motion.Faction)
	}
	return false
}

// engageWithTargetBare is Unit::EngageWithTarget (Unit.cpp:8429-8438)
// without the AttackStart funnel: CanHaveThreatList seeds 0.0f threat,
// otherwise plain SetInCombatWith (both sides enter combat). Used for
// passive and list-less (pet/totem/minion) engagers. No ATTACK_START
// fires, but AtEngage does: a passive engager's threat seed runs
// JustStartedThreateningMe (CreatureAI.h:124 — PassiveAI does not
// override it) and a list-less engager's combat entry runs
// JustEnteredCombat (CreatureAI.cpp:208-212); only NullCreatureAI
// (trigger) suppresses both. The victim side engages only when
// list-less, by the same JustEnteredCombat leg.
func (s *Server) engageWithTargetBare(ctx context.Context, motion *creatureMotion, targetGUID uint64) {
	if s == nil || motion == nil || targetGUID == 0 || targetGUID == motion.GUID {
		return
	}
	sess := s.findSessionByGUID(targetGUID)
	var vm *creatureMotion
	if sess == nil {
		vm = s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID)
		if vm == nil {
			return
		}
	} else if sess.player == nil || sess.player.Map != motion.Map || sess.player.InstanceID != motion.InstanceID {
		return
	}
	if s.engageFriendly(motion, sess, vm) {
		return
	}
	s.motionMu.Lock()
	if motion.Health == 0 || motion.Evading || !s.canBeginCombatWith(motion, targetGUID, sess, vm) {
		s.motionMu.Unlock()
		return
	}
	if motionCanHaveThreatList(motion) {
		if motion.ThreatMgr == nil {
			motion.ThreatMgr = NewThreatManager(motion)
		}
		s.creatureAddThreat(motion, targetGUID, 0.0, true, sess, vm)
	}
	freshEngage := !motion.Engaged
	if !motion.InCombat {
		creatureAtEngage(motion)
	}
	motion.InCombat = true
	if vm != nil {
		if !vm.InCombat && !motionCanHaveThreatList(vm) {
			creatureAtEngage(vm)
		}
		vm.InCombat = true
	}
	s.motionMu.Unlock()
	// Creature::AtEngage's formation leg (Creature.cpp:3451-3452)
	// fires on the fresh engagement.
	if freshEngage {
		s.memberEngagingTarget(ctx, motion, targetGUID)
	}
	if sess != nil {
		markPlayerInCombat(ctx, sess, motion.GUID)
		sess.sendPlayerUpdate()
	}
}

// validateAttackersForImmune is the immune-apply arm of
// Unit::ValidateAttackersAndOwnTarget (Unit.cpp:5791-5807), called by
// SetImmuneToAll/PC/NPC after the flag lands and before the combat-end
// leg (Unit.cpp:8445/8458/8481) — including keepCombat/passive, where
// nothing else ends the attack. An attacker for whom this unit is now
// immune-invalid (PC immunity vs a player-controlled attacker, NPC
// immunity vs a non-player-controlled one; IsValidAttackTarget's
// immune legs, Object.cpp) AttackStops: victim dropped, assistance
// latch reset, SMSG_ATTACK_STOP, visual clear, queued melee spell
// cancelled for players. The own-victim leg drops this unit's victim
// when that victim is immune to this unit's control class. Threat is
// untouched here; the endCombat legs own it.
func (s *Server) validateAttackersForImmune(mapID, instanceID uint32, guid uint64, immunePC, immuneNPC bool) {
	if s == nil || guid == 0 {
		return
	}
	invalidFor := func(attackerGUID uint64) bool {
		pc := s.threatVictimIsPlayerControlled(mapID, instanceID, attackerGUID)
		return (immunePC && pc) || (immuneNPC && !pc)
	}
	for _, attackerGUID := range s.attackersOf(mapID, instanceID, guid) {
		if !invalidFor(attackerGUID) {
			continue
		}
		if sess := s.findSessionByGUID(attackerGUID); sess != nil && sess.player != nil {
			if sess.attackTarget != guid {
				continue
			}
			sess.attackTarget = 0
			sess.meleeAttackSuppressed = false
			sess.cancelNextSwingSpell()
			_ = sess.sendAttackStop(guid, false)
			continue
		}
		m := s.findCreatureMotion(mapID, instanceID, attackerGUID)
		if m == nil {
			continue
		}
		s.motionMu.Lock()
		if m.TargetGUID != guid {
			s.motionMu.Unlock()
			continue
		}
		m.TargetGUID = 0
		m.MeleeAttackSuppressed = false
		m.AlreadyCallAssistance = false
		s.motionMu.Unlock()
		s.broadcastToVisibleSetForCreature(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(attackerGUID, guid, false), mapID, instanceID, attackerGUID)
		s.clearCreatureVisualTarget(m)
	}
	// Own victim leg.
	m := s.findCreatureMotion(mapID, instanceID, guid)
	if m == nil {
		return
	}
	s.motionMu.Lock()
	victim := m.TargetGUID
	s.motionMu.Unlock()
	if victim == 0 {
		return
	}
	victimImmunePC, victimImmuneNPC := false, false
	if vm := s.findCreatureMotion(mapID, instanceID, victim); vm != nil {
		s.motionMu.Lock()
		victimImmunePC = vm.UnitFlags&0x100 != 0
		victimImmuneNPC = vm.UnitFlags&0x200 != 0
		s.motionMu.Unlock()
	}
	selfPC := s.threatVictimIsPlayerControlled(mapID, instanceID, guid)
	victimPC := s.threatVictimIsPlayerControlled(mapID, instanceID, victim)
	// IsValidAttackTarget's reciprocal immune legs (Object.cpp:
	// 2993-3002): the flag just set on self invalidates the own
	// victim by the victim's class, exactly like the victim's own
	// immune flags invalidate by self's class.
	if (victimImmunePC && selfPC) || (victimImmuneNPC && !selfPC) ||
		(immunePC && victimPC) || (immuneNPC && !victimPC) {
		s.motionMu.Lock()
		if m.TargetGUID == victim {
			// Reseat to the surviving threat victim (UpdateVictim
			// after AttackStop); 0 when the table is empty or the
			// top is the dropped victim itself.
			next := uint64(0)
			if m.ThreatMgr != nil {
				if top := m.ThreatMgr.GetCurrentVictim(); top != victim {
					next = top
				}
			}
			m.TargetGUID = next
			m.MeleeAttackSuppressed = false
			m.AlreadyCallAssistance = false
			s.motionMu.Unlock()
			s.broadcastToVisibleSetForCreature(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(guid, victim, false), mapID, instanceID, guid)
			if next == 0 {
				s.clearCreatureVisualTarget(m)
			}
			return
		}
		s.motionMu.Unlock()
	}
}

// endImmuneCombat ends the creature's combat refs against player-controlled
// (wantPC) or non-player-controlled (!wantPC) others — the
// Unit::SetImmuneToPC / SetImmuneToNPC combat-end leg (Unit.cpp:8453-8497):
// only refs whose other has (PC) / lacks (NPC) UNIT_FLAG_PLAYER_CONTROLLED
// end; the rest stay, so this is NOT the full ClearThreat of
// SetImmuneToAll. Own-table entries drop with a threat-remove broadcast;
// the creature also drops as victim from matching owners' tables (the
// CombatReference twin: ending the ref ends combat for both sides).
// InCombat clears only once the own table is empty — surviving refs keep
// the creature in combat. The ValidateAttackersAndOwnTarget arm runs
// ahead of this leg in the bridges (validateAttackersForImmune).
// combatExitFlipIfNoPartners is the UpdateOwnerCombatState
// true->false flip (CombatManager.cpp:393-418) after a combat-end
// teardown: no surviving partners -> IN_COMBAT clears, AtExitCombat
// LEAVE_COMBAT aura strip, JustExitedCombat (ev2) for creatures,
// markPlayerOutOfCombat for players.
func (s *Server) combatExitFlipIfNoPartners(ctx context.Context, mapID, instanceID uint32, guid uint64, force ...bool) {
	if s == nil || guid == 0 || len(s.combatRefPartners(mapID, instanceID, guid)) > 0 {
		return
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		markPlayerOutOfCombat(ctx, sess)
		sess.sendPlayerUpdate()
		return
	}
	m := s.findCreatureMotion(mapID, instanceID, guid)
	if m == nil {
		return
	}
	s.motionMu.Lock()
	was := m.InCombat || (len(force) > 0 && force[0])
	m.InCombat = false
	s.motionMu.Unlock()
	if was {
		s.removeCreatureAurasWithInterruptFlags(m, auraInterruptFlagLeaveCombat)
		s.fireCreatureLuaEvent(ctx, m, scripting.CreatureEventOnLeaveCombat)
	}
}

func (s *Server) endImmuneCombat(ctx context.Context, mapID, instanceID uint32, motion *creatureMotion, wantPC bool, x, y, z float32, phase uint32) {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return
	}
	guid := motion.GUID
	var ended []uint64
	for _, entry := range motion.ThreatMgr.SortedEntries() {
		if s.threatVictimIsPlayerControlled(mapID, instanceID, entry.VictimGUID) != wantPC {
			continue
		}
		ended = append(ended, entry.VictimGUID)
		motion.ThreatMgr.RemoveThreat(entry.VictimGUID)
		s.broadcastThreatRemoveInInstance(mapID, instanceID, x, y, z, guid, entry.VictimGUID, phase)
	}
	var owners []uint64
	s.motionMu.Lock()
	for ownerGUID, owner := range s.motionMapLocked(mapID, instanceID) {
		if ownerGUID == guid || owner == nil || owner.ThreatMgr == nil {
			continue
		}
		if (owner.UnitFlags&unitFlagPlayerControlled != 0) != wantPC {
			continue
		}
		if owner.ThreatMgr.HasVictim(guid) {
			owners = append(owners, ownerGUID)
		}
	}
	s.motionMu.Unlock()
	for _, ownerGUID := range owners {
		owner := s.findCreatureMotion(mapID, instanceID, ownerGUID)
		if owner == nil || owner.ThreatMgr == nil {
			continue
		}
		owner.ThreatMgr.RemoveThreat(guid)
		s.broadcastThreatRemoveInInstance(mapID, instanceID, owner.X, owner.Y, owner.Z, ownerGUID, guid, owner.PhaseMask)
	}
	if motion.ThreatMgr.IsEmpty() {
		s.motionMu.Lock()
		motion.InCombat = false
		s.motionMu.Unlock()
	}
	// EndCombat exit flips, both sides (CombatManager.cpp:67-103).
	s.combatExitFlipIfNoPartners(ctx, mapID, instanceID, guid)
	for _, other := range ended {
		s.combatExitFlipIfNoPartners(ctx, mapID, instanceID, other)
	}
	for _, ownerGUID := range owners {
		s.combatExitFlipIfNoPartners(ctx, mapID, instanceID, ownerGUID)
	}
}

// stopPlayerCombat mirrors the combat half of Unit::CombatStop (Unit.cpp:5809-5825)
// reached on logout via Unit::CleanupBeforeRemoveFromMap (Unit.cpp:9845) and on
// teleport via Player::TeleportTo (Player.cpp:1753 same-map unless
// TELE_TO_NOT_LEAVE_COMBAT, 1803 far-teleport unconditional): drop the player as a
// victim from every creature/pet threat table on the map/instance
// (ThreatManager::RemoveMeFromThreatLists, ThreatManager.cpp:690-697, via
// CombatManager::EndAllPvECombat, CombatManager.cpp:344-350) and stop the player's
// own attack (AttackStop + SMSG_ATTACK_STOP), and stop every attacker of the
// player (RemoveAllAttackers, Unit.cpp:5815 via removeCreatureAttackers —
// creature attackers drop their victim with SMSG_ATTACK_STOP, assistance
// latch reset and visual-target clear; player attackers drop attackTarget
// and their queued melee spell). The ClearAllThreat leg is vacuous —
// Go players carry no ThreatMgr; the PvP suppression leg has
// no Go model outside sanctuary handling. No Go teleportTo caller maps to a
// TELE_TO_NOT_LEAVE_COMBAT (Player.h:666) site — blink/GO/transport/boss-mechanic
// teleports have no Go analog routing through teleportTo — so the stop is
// unconditional here, matching C++ for every Go caller (incl. Hearthstone, whose
// TELE_TO_SPELL still drops combat at Player.cpp:1753). The exit leg also
// carries CombatManager::UpdateOwnerCombatState (CombatManager.cpp): the
// in-combat flag clears and Unit::AtExitCombat (Unit.cpp:8964) strips
// AURA_INTERRUPT_FLAG_LEAVE_COMBAT auras, both gated on the flag being set
// (C++ runs AtExitCombat only on an actual combat-state flip).
func (s *session) stopPlayerCombat(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	s.server.removeThreatVictimFromAllLists(s.player.Map, s.player.InstanceID, s.playerGUID)
	if s.attackTarget != 0 {
		victim := s.attackTarget
		s.attackTarget = 0
		s.meleeAttackSuppressed = false
		_ = s.sendAttackStop(victim, false)
	}
	// Unit::CombatStop (Unit.cpp:5815): RemoveAllAttackers. The stopped
	// creature attackers are stashed for the sanctuary/feign evade leg
	// (evadeCreaturesTargeting), which runs right after this twin and
	// can no longer find them by TargetGUID.
	s.stoppedAttackers = s.server.removeCreatureAttackers(s.player.Map, s.player.InstanceID, s.playerGUID)
	// CombatManager::UpdateOwnerCombatState (CombatManager.cpp) exit leg:
	// leaving combat clears UNIT_FLAG_IN_COMBAT and runs Unit::AtExitCombat
	// (Unit.cpp:8964) — the LEAVE_COMBAT aura strip now lives in
	// markPlayerOutOfCombat, the central flip gate. The flag itself is
	// the flip gate — C++ only runs AtExitCombat when the combat state
	// actually changes (combatState != IsInCombat()), so a non-combat
	// logout/teleport strips nothing. AtDisengage is a no-op virtual
	// (Unit.h:1792).
	if s.player.UnitFlags&unitFlagInCombat != 0 {
		markPlayerOutOfCombat(ctx, s)
		s.sendPlayerUpdate()
	}
	// Unit::AttackStop (Unit.cpp:5774-5778) interrupts CURRENT_MELEE_SPELL:
	// a queued on-next-swing spell does not survive leaving combat.
	s.cancelNextSwingSpell()
}

// evadeCreaturesTargeting is the evade half of the sanctuary/feign
// CombatStop twins: every creature in the map/instance that was targeting
// the given unit drops combat through the evade path (attack-stop +
// threat-clear broadcasts, state reset). All callers run stopPlayerCombat
// first, whose RemoveAllAttackers leg already cleared TargetGUID, so the
// stopped-attacker stash it leaves on the target session names the set;
// creatures still targeting the unit (engaged after the stop) join it.
func (s *Server) evadeCreaturesTargeting(ctx context.Context, mapID, instanceID uint32, targetGUID uint64) {
	if s == nil || targetGUID == 0 {
		return
	}
	stopped := make(map[uint64]struct{})
	if sess := s.findSessionByGUID(targetGUID); sess != nil {
		for _, guid := range sess.stoppedAttackers {
			stopped[guid] = struct{}{}
		}
		sess.stoppedAttackers = nil
	}
	var guids []uint64
	s.motionMu.Lock()
	for guid, motion := range s.motionMapLocked(mapID, instanceID) {
		if motion == nil || !motion.InCombat {
			continue
		}
		if _, wasAttacker := stopped[guid]; !wasAttacker && motion.TargetGUID != targetGUID {
			continue
		}
		guids = append(guids, guid)
	}
	s.motionMu.Unlock()
	now := time.Now()
	for _, guid := range guids {
		s.motionMu.Lock()
		motion := s.findCreatureMotionLocked(mapID, instanceID, guid)
		if motion == nil || !motion.InCombat {
			s.motionMu.Unlock()
			continue
		}
		s.motionMu.Unlock()
		s.triggerCreatureEvade(ctx, motion, now)
	}
}

// removeCreatureAttackers mirrors the RemoveAllAttackers half of
// Unit::CombatStop (Unit.cpp:5815, 5867-5878): every attacker of the given
// creature stops attacking it. Creature attackers (motion.TargetGUID ==
// guid, pets included — pets ride the motion map) drop their victim and
// get SMSG_ATTACK_STOP for the (attacker, victim) pair plus the visual
// target clear, and the per-engagement assistance latch resets
// (Unit::AttackStop, Unit.cpp:5783: SetNoCallAssistance(false)); the
// sticky Lua-Reset latch (motion.NoCallAssistance) survives, per its
// field comment. Player attackers get the session-side attack stop
// (sendAttackStop + attackTarget clear, the damage_shield death
// precedent). Attackers keep their own threat tables and InCombat here
// — the EndAllPvECombat legs (own-table clear, RemoveMeFromThreatLists)
// are the CombatStop caller's job, not this helper's, so
// RemoveAllAttackers stays usable on its own (freya's own JustDied calls
// it without CombatStop).
func (s *Server) removeCreatureAttackers(mapID, instanceID uint32, guid uint64) []uint64 {
	if s == nil || guid == 0 {
		return nil
	}
	// Unit::SendMeleeAttackStop (Unit.cpp:2402-2410): the NowDead flag is
	// set by the caller that knows the victim died (the Unit ctor arm sets
	// it from isDead(), Unit.cpp:11508/:11517) — derive it once here from
	// the victim's live health, so creature and player deaths both name it
	// on every stop this helper emits.
	nowDead := false
	if vs := s.findSessionByGUID(guid); vs != nil && vs.player != nil {
		nowDead = vs.player.Health == 0
	} else if vm := s.findCreatureMotion(mapID, instanceID, guid); vm != nil {
		nowDead = vm.Health == 0
	}
	var attackers []uint64
	s.motionMu.Lock()
	for mGUID, m := range s.motionMapLocked(mapID, instanceID) {
		if m == nil || m.TargetGUID != guid {
			continue
		}
		attackers = append(attackers, mGUID)
	}
	s.motionMu.Unlock()
	var stopped []uint64
	for _, attackerGUID := range attackers {
		s.motionMu.Lock()
		m := s.findCreatureMotionLocked(mapID, instanceID, attackerGUID)
		if m == nil || m.TargetGUID != guid {
			s.motionMu.Unlock()
			continue
		}
		stopped = append(stopped, attackerGUID)
		m.TargetGUID = 0
		m.MeleeAttackSuppressed = false
		m.AlreadyCallAssistance = false
		s.motionMu.Unlock()
		stopPkt := buildAttackStop(attackerGUID, guid, nowDead)
		s.broadcastToVisibleSetForCreature(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, mapID, instanceID, attackerGUID)
		if fresh := s.findCreatureMotion(mapID, instanceID, attackerGUID); fresh != nil {
			s.clearCreatureVisualTarget(fresh)
		}
	}
	s.sessionsMu.RLock()
	var players []*session
	for sess := range s.sessions {
		if sess == nil || !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID || sess.attackTarget != guid {
			continue
		}
		players = append(players, sess)
	}
	s.sessionsMu.RUnlock()
	for _, sess := range players {
		if sess.attackTarget != guid {
			continue
		}
		_ = sess.sendAttackStop(guid, nowDead)
		sess.attackTarget = 0
		sess.meleeAttackSuppressed = false
		// AttackStop interrupts CURRENT_MELEE_SPELL (Unit.cpp:5778).
		sess.cancelNextSwingSpell()
	}
	return stopped
}

// zeroThreatOnAllLists mirrors the dungeon/non-player arm of
// Spell::EffectSanctuary (SpellEffects.cpp:3767-3770): every threat list in
// the map/instance carrying the unit scales its entry to 0
// (ThreatReference::ScaleThreat, ThreatManager.cpp:52-61 — the entry stays,
// the value zeroes); the victim reselect surfaces on the 1s Update tick
// (ThreatManager::UpdateVictim), which broadcasts the switch.
func (s *Server) zeroThreatOnAllLists(mapID, instanceID uint32, targetGUID uint64) {
	if s == nil || targetGUID == 0 {
		return
	}
	var owners []uint64
	s.motionMu.Lock()
	for guid, motion := range s.motionMapLocked(mapID, instanceID) {
		if motion == nil || motion.ThreatMgr == nil {
			continue
		}
		if motion.ThreatMgr.HasVictim(targetGUID) {
			owners = append(owners, guid)
		}
	}
	s.motionMu.Unlock()
	for _, ownerGUID := range owners {
		motion := s.findCreatureMotion(mapID, instanceID, ownerGUID)
		if motion == nil || motion.ThreatMgr == nil {
			continue
		}
		// ScaleThreat selects no victim (ThreatManager.cpp:412-417); the
		// 1s Update tick reselects and broadcasts any switch.
		motion.ThreatMgr.ScaleThreat(targetGUID, 0)
	}
}

func (s *Server) broadcastThreatClearInInstance(mapID, instanceID uint32, x, y, z float32, creatureGUID uint64, phase uint32) {
	payload := protocol.BuildThreatClear(creatureGUID)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_THREAT_CLEAR), payload, mapID, instanceID, x, y, z, phase)
}

// getThreatMultiplier calculates the session's current threat multiplier based on active stances and auras.
// Reference: TrinityCore Unit::GetTotalAuraMultiplierByMiscMask(SPELL_AURA_MOD_THREAT, mask).
func (s *session) getThreatMultiplier(schoolMask uint32) float32 {
	if s == nil || s.player == nil {
		return 1.0
	}
	mult := float32(1.0)
	// Generic SPELL_AURA_MOD_THREAT (AuraType 10) — mirrors
	// Unit::GetTotalAuraMultiplierByMiscMask (Unit.cpp:4947-4956): the
	// same-effect-gated per-effect amounts whose MiscValue school mask
	// overlaps the queried school mask multiply in (AddPct per effect).
	// Read before the stance loop: the gated fold snapshots via loadedAuras,
	// which takes castMu. No 0.1 floor — C++'s
	// ThreatManager::CalculateModifiedThreat (ThreatManager.cpp:606-659) has
	// none.
	for _, amount := range s.auraTypeModifiersByMiscMask(10, schoolMask) {
		mult *= 1.0 + float32(amount)/100.0
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()

	for _, a := range s.activeAuras {
		if a == nil || a.Stopped {
			continue
		}
		// Aura-10 records are folded above (per effect, gated); skip them
		// here so Righteous Fury is not double-counted.
		if a.AuraType == 10 {
			continue
		}
		// Hardcoded spell-ID threat modifiers for spells whose 3.3.5a DBC
		// carries no SPELL_AURA_MOD_THREAT effect of its own (verified per
		// spell against the 3.3.5a Spell.dbc). The SameEffectStackRule
		// spell-group refinement (Unit.cpp:4871-4880) stays unmodeled — Go
		// has no spell-group model.
		switch a.SpellID {
		case 71: // Warrior: Defensive Stance (+45% threat)
			// The +45% lives on the separate 7376 (Defensive Stance Passive,
			// aura-10 MiscValue=127 amount 45), which Go never applies — the
			// hardcoded x1.45 replicates its exact net effect.
			mult *= 1.45
		case 5487, 9634: // Druid: Bear Form / Dire Bear Form (+30% threat)
			// No aura-10 effect on the stance spells in the 3.3.5a DBC; a
			// possible separate threat passive is unverified for 3.3.5a, so
			// the x1.30 stands as the approximation (revisit if 21178 or a
			// 3.3.5a equivalent is confirmed).
			mult *= 1.30
		case 1038: // Paladin: Hand of Salvation (-20% threat)
			// No aura-10 effect (per-tick -2% total-threat via triggered
			// casts, unmodeled); x0.80 approximates the 10s cumulative
			// (-2%/tick compounds to ~0.817).
			mult *= 0.80
		}
		// Removed: 2457/2458 Battle/Berserker Stance (x0.80) — TBC-era
		// deviation with no 3.3.5a DBC threat effect; C++ gives 1.0.
		// Removed: 25780 Righteous Fury — double-applied with the generic
		// arm; now handled exactly by the MiscValue-gated arm above.
	}
	return mult
}

// creatureThreatMultiplier mirrors getThreatMultiplier for a creature
// attacker: ThreatManager::CalculateModifiedThreat (ThreatManager.cpp:606-659)
// takes the attacker as its unit argument, so the school multipliers come
// from the attacker's own SPELL_AURA_MOD_THREAT (aura 10) auras, gated on
// the MiscValue school mask exactly like the player twin. Creature
// attackers carry no player stances, so the hardcoded stance arms of the
// player twin do not apply here; like the player twin there is no 0.1 floor
// (C++ has none).
func (s *Server) creatureThreatMultiplier(mapID, instanceID uint32, guid uint64, schoolMask uint32) float32 {
	if s == nil {
		return 1.0
	}
	mult := float32(1.0)
	key := creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid}
	for _, amount := range creatureAuraModifiersByMiscMask(s, key, 10, schoolMask) {
		mult *= 1.0 + float32(amount)/100.0
	}
	return mult
}

// isTauntSpell returns true if the spell is a Taunt ability.
// Reference: TrinityCore SPELL_EFFECT_ATTACK_ME (114) and SPELL_AURA_MOD_TAUNT (11).
func isTauntSpell(spellID uint32) bool {
	switch spellID {
	case 355, // Warrior: Taunt
		694,   // Warrior: Mocking Blow
		1161,  // Warrior: Challenging Shout
		6795,  // Druid: Growl
		5209,  // Druid: Challenging Roar
		56222, // Death Knight: Dark Command
		62124, // Paladin: Hand of Reckoning
		31789: // Paladin: Righteous Defense
		return true
	}
	return false
}

// handleEffectTaunt processes SPELL_EFFECT_ATTACK_ME (114) and Taunt spells against creature targets.
// Reference: TrinityCore Spell::EffectTaunt (SpellEffects.cpp:3131-3169).
func (s *session) handleEffectTaunt(ctx context.Context, targetGUID uint64, spellID uint32) {
	if s == nil || s.server == nil || targetGUID == 0 {
		return
	}
	// Spell::EffectTaunt (SpellEffects.cpp:3141-3143): totems are not valid
	// taunt targets (the DONT_REPORT cast result is silent). Checked before
	// motionMu: the totem lifecycle takes totemMu -> motionMu, so acquiring
	// them in the reverse order here would deadlock.
	if s.server.isTotemGUID(targetGUID) {
		return
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, targetGUID)
	// Spell::EffectTaunt (SpellEffects.cpp:3147-3149): Hand of Reckoning
	// (62124) casts triggered 67485 on non-player targets that are not
	// already targeting the caster, before the threat-list gate. The flag is
	// captured here and the cast runs below without motionMu held:
	// castSpellDirect re-enters the spell pipeline, whose initial-threat leg
	// (handleSpellInitialThreat) takes motionMu — holding it across the cast
	// would deadlock.
	horDamage := spellID == 62124 && motion != nil && !motion.Evading && motion.TargetGUID != s.playerGUID
	s.server.motionMu.Unlock()

	if horDamage && s.server.findSessionByGUID(targetGUID) == nil {
		s.castSpellDirect(ctx, 67485, targetGUID)
	}

	var switchStart pendingAttackStart
	var switchHighest pendingHighestThreatUpdate
	s.server.motionMu.Lock()
	defer func() {
		s.server.broadcastPendingHighestThreatUpdates(switchHighest)
		s.server.broadcastPendingAttackStarts(switchStart)
	}()
	defer s.server.motionMu.Unlock()

	motion = s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, targetGUID)
	if motion == nil || motion.Evading {
		return
	}
	// Spell::EffectTaunt (SpellEffects.cpp:3153-3157): entities that cannot
	// have a threat list (ThreatManager::CanHaveThreatList,
	// ThreatManager.cpp:156-179 — pets, totems, triggers, player-summoned
	// minions/guardians) reject the taunt silently. Charmed creatures keep
	// their lists, so they are not rejected.
	if !motionCanHaveThreatList(motion) {
		return
	}
	if motion.ThreatMgr == nil {
		motion.ThreatMgr = NewThreatManager(motion)
	}
	// Spell::EffectTaunt (SpellEffects.cpp:3155-3159): taunting a target
	// already attacking the caster is a silent no-op.
	if motion.ThreatMgr.GetCurrentVictim() == s.playerGUID {
		return
	}
	// Spell::EffectTaunt (SpellEffects.cpp:3160-3163) matches threat only
	// on a non-empty list: an empty-list taunt engages nothing in C++
	// (MatchUnitThreatToHighestThreat returns before AddThreat), so the
	// combat set below rides the pre-match list state — a current victim
	// is set exactly when the list is non-empty (ThreatManager installs
	// one on the first ref and clears it with the list).
	hadThreat := motion.ThreatMgr.GetCurrentVictim() != 0
	switched, newVictim := s.server.matchUnitThreatToHighestThreat(motion, s.playerGUID, s, nil)
	if switched || newVictim != motion.TargetGUID {
		motion.TargetGUID = newVictim
		entries := motion.ThreatMgr.SortedEntriesAvailable()
		switchHighest = pendingHighestThreatUpdate{creature: motion.GUID, highest: newVictim, mapID: motion.Map, instanceID: motion.InstanceID, x: motion.X, y: motion.Y, z: motion.Z, list: entries, phase: motion.PhaseMask}
		if !isCreaturePassive(motion) {
			switchStart = pendingAttackStart{creature: motion.GUID, victim: newVictim, mapID: motion.Map, instanceID: motion.InstanceID, x: motion.X, y: motion.Y, z: motion.Z, phase: motion.PhaseMask}
		}
	}
	if hadThreat {
		motion.InCombat = true
		motion.Moving = true
	}
}

// distributeHealingThreat calculates and splits healing threat among all creatures
// currently in combat with the healer or the heal target.
// Formula mirrors TrinityCore Unit::SendHealSpellLog and Unit::DoAttack (Unit.cpp:6550-6580):
// Base threat = effectiveHeal * 0.5 * healerThreatMultiplier.
// Threat is divided equally by the number of engaged creatures.
func (s *Server) distributeHealingThreat(ctx context.Context, healerGUID, targetGUID uint64, effectiveHeal uint32, ignoreModifiers bool, spellID uint32) {
	if s == nil || healerGUID == 0 || effectiveHeal == 0 {
		return
	}

	// ThreatManager::ForwardThreatForAssistingMe step 1
	// (ThreatManager.cpp:664-665): a SPELL_ATTR1_NO_THREAT spell generates no
	// assist threat at all.
	if spellHasNoThreatAttr(s.Data, spellID) {
		return
	}

	healerSess := s.findSessionByGUID(healerGUID)
	if healerSess == nil || healerSess.player == nil {
		return
	}

	// ThreatManager::AddThreat / ForwardThreatForAssistingMe take an
	// ignoreModifiers flag: energize gains (mana leech, innervate-style
	// obs-mod-power ticks) pass true, heal paths pass false. A heal
	// forward folds CalculateModifiedThreat (ThreatManager.cpp:606-659)
	// once — spell_threat-row pctMod, the assistant's SPELLMOD_THREAT
	// spell mods, then the assistant's school multiplier for the SPELL's
	// school mask — the same order as damageThreatAmountWithModFold and
	// the Spell.cpp:5139 forward-assist arm; the per-recipient adds in
	// distributeHealingThreatLocked fold nothing further. The old
	// hardcoded Holy mask mis-folded Nature heals (druid/shaman) against
	// school-gated MOD_THREAT auras, and the pctMod/spellmod legs were
	// missing entirely.
	totalThreat := float32(effectiveHeal) * 0.5
	if !ignoreModifiers {
		t := float64(totalThreat)
		schoolMask := uint32(2) // Holy/Healing school mask = 2, the fallback for an unknown spell record
		if s.Data != nil && spellID != 0 {
			if sp, found, err := s.Data.Spell(spellID); err == nil && found {
				if entry, ok := s.loadSpellThreatEntry(ctx, spellID); ok && entry.pctMod != 1.0 {
					t *= float64(entry.pctMod)
				}
				t = healerSess.applySpellModFloat(sp, spellModThreat, t)
				schoolMask = uint32(sp.SchoolMask)
			}
		}
		totalThreat = float32(t) * healerSess.getThreatMultiplier(schoolMask)
	}
	if totalThreat <= 0 {
		return
	}

	s.distributeHealingThreatLocked(healerSess, healerSess.player.Map, healerSess.player.InstanceID,
		healerSess.player.X, healerSess.player.Y, healerSess.player.Z, healerSess.player.CombatReach,
		healerGUID, targetGUID, totalThreat)

	if healerSess.player.UnitFlags&unitFlagInCombat == 0 {
		markPlayerInCombat(ctx, healerSess, 0)
		healerSess.sendPlayerUpdate()
	}
}

// distributeCreatureHealingThreat runs the same ForwardThreatForAssistingMe
// distribution for a creature healer (SpellAuraEffects.cpp:5411-5412 fires for
// creature casters too). With ignoreModifiers=false the forward folds
// CalculateModifiedThreat (ThreatManager.cpp:606-659) once — spell_threat-row
// pctMod, the mod owner's SPELLMOD_THREAT spell mods (pet/totem caster ->
// owner player; wild caster -> nil, the C++ null path), then the caster
// creature's school multiplier for the spell's school — the same order as
// the player twin; energize/obs-mod-power forwards pass true and fold
// nothing. There is no in-combat flag leg for creature healers.
func (s *Server) distributeCreatureHealingThreat(ctx context.Context, mapID, instanceID uint32, healerGUID, targetGUID uint64, effectiveHeal uint32, spellID uint32, ignoreModifiers bool) {
	if s == nil || healerGUID == 0 || effectiveHeal == 0 {
		return
	}

	// ThreatManager::ForwardThreatForAssistingMe step 1
	// (ThreatManager.cpp:664-665): a SPELL_ATTR1_NO_THREAT spell generates no
	// assist threat at all.
	if spellHasNoThreatAttr(s.Data, spellID) {
		return
	}
	s.motionMu.Lock()
	healer := s.findCreatureMotionLocked(mapID, instanceID, healerGUID)
	// SpellAuraEffects.cpp:5576 — the threat forward fires for any
	// non-null caster (if (caster)); a dead creature caster still
	// forwards, so there is no alive gate here.
	if healer == nil {
		s.motionMu.Unlock()
		return
	}
	hx, hy, hz, hReach := healer.X, healer.Y, healer.Z, healer.CombatReach
	s.motionMu.Unlock()
	totalThreat := float32(effectiveHeal) * 0.5
	if !ignoreModifiers {
		t := float64(totalThreat)
		if s.Data != nil && spellID != 0 {
			if sp, found, err := s.Data.Spell(spellID); err == nil && found {
				if entry, ok := s.loadSpellThreatEntry(ctx, spellID); ok && entry.pctMod != 1.0 {
					t *= float64(entry.pctMod)
				}
				if modOwner := s.spellModOwnerSession(mapID, instanceID, healerGUID); modOwner != nil {
					t = modOwner.applySpellModFloat(sp, spellModThreat, t)
				}
				totalThreat = float32(t) * s.creatureThreatMultiplier(mapID, instanceID, healerGUID, uint32(sp.SchoolMask))
			}
		}
	}
	s.distributeHealingThreatLocked(nil, mapID, instanceID, hx, hy, hz, hReach, healerGUID, targetGUID, totalThreat)
}

// forwardPetAssistThreat runs the Spell::PreprocessSpellHit friendly-assist
// arm (Spell.cpp:2761-2765) for a pet cast: a hit on a friendly in-combat
// target by a spell with initial aggro forwards 0.0 threat from the original
// caster to every creature threatening the target, and a player-controlled
// original caster inherits the target's combat states. The Go pet path
// carries no originalCaster distinct from the caster (direct casts default
// it to the caster, Spell.cpp:566-568, and EffectTriggerSpell builds its
// Spell without an originalCaster argument, SpellEffects.cpp:2884), so the
// pet motion is the assistant. The 0.0 forward reuses
// distributeHealingThreatLocked: a zero total splits to zero shares and the
// per-recipient AddThreat still creates the threat ref and engages combat
// (ThreatManager.cpp:308-410), which is the arm's whole effect — unlike the
// heal forward, there is no zero-amount early return here. The inherit leg
// has no per-pair CombatManager model in Go (the player path's
// forwardInitialAssistThreatLocked uses the same flag approximation), so it
// sets the pet's InCombat flag; the forward's own AddThreats engage the pet
// with each creature recipient, and the InheritCombatStatesFrom immunity
// legs (CombatManager.cpp:270-290, IsImmuneToPC/NPC) have no Go model and
// are not replicated. The forward runs even when the inherit gate is off
// (a non-player-controlled caster still forwards; C++: "for creature v
// creature combat, the threat forward does it for us"). Caller holds no
// locks; the friendly and in-combat reads lock internally like the heal
// forward's snapshot, so no motionMu is held across them.
func (s *Server) forwardPetAssistThreat(caster *creatureMotion, targetGUID uint64, spell wotlk.Spell) {
	if s == nil || caster == nil || caster.GUID == 0 || targetGUID == 0 || targetGUID == caster.GUID {
		return
	}
	// SpellInfo::HasInitialAggro (SpellInfo.cpp:1261): NO_THREAT or
	// NO_INITIAL_AGGRO spells never reach the arm.
	if !spellHasInitialThreat(spell) {
		return
	}
	// The arm lives in the friendly branch of PreprocessSpellHit: a valid
	// attack target takes the interrupt-flags leg instead, never this one.
	if !s.creatureFriendlyToTarget(caster, targetGUID) {
		return
	}
	// unit->IsInCombat(): player targets read the session flag/attack
	// target, creature targets the motion flag — the unitInCombatLocked
	// shape without holding motionMu across the friendly read above.
	// C++ threat refs are map-local, so a player target on another
	// map/instance is not a hit target here.
	targetInCombat := false
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		if ts.player.Map == caster.Map && ts.player.InstanceID == caster.InstanceID {
			targetInCombat = ts.attackTarget != 0 || ts.player.UnitFlags&unitFlagInCombat != 0
		}
	} else if tm := s.findCreatureMotion(caster.Map, caster.InstanceID, targetGUID); tm != nil {
		targetInCombat = tm.InCombat
	}
	if !targetInCombat {
		return
	}
	s.motionMu.Lock()
	motion := s.findCreatureMotionLocked(caster.Map, caster.InstanceID, caster.GUID)
	if motion == nil {
		s.motionMu.Unlock()
		return
	}
	cx, cy, cz, cReach := motion.X, motion.Y, motion.Z, motion.CombatReach
	playerControlled := motion.UnitFlags&unitFlagPlayerControlled != 0
	// CombatManager::InheritCombatStatesFrom (CombatManager.cpp:270-290),
	// gated on the original caster's PLAYER_CONTROLLED flag: true pets
	// and player-charmed motions carry it, so the pet enters combat with
	// the target's attackers; the flag approximation stands in for the
	// per-pair refs Go does not model.
	if playerControlled {
		motion.InCombat = true
	}
	s.motionMu.Unlock()
	s.distributeHealingThreatLocked(nil, caster.Map, caster.InstanceID, cx, cy, cz, cReach, caster.GUID, targetGUID, 0)
}

// flagPetAssistContestedPvP runs the Spell::PreprocessSpellHit contested-PvP
// arm (Spell.cpp:2752-2757) for a pet cast: a hit on a friendly target
// carrying UNIT_STATE_ATTACK_PLAYER flags the caster's charmer/owner player
// contested (SetContestedPvP) and PvP-flagged (UpdatePvP(true)). Unlike the
// 2761 forward above it, this arm is NOT gated on initial aggro, so it runs
// its own path in the same per-target loop. Go has no per-unit
// ATTACK_PLAYER flag; the session flag+timer pair is its model
// (SetContestedPvP sets both together, ResetContestedPvP clears both,
// Player.cpp:20725-20766): a player target reads contestedPvPActive, and a
// creature target reads the flag through its charmer/owner session —
// SetContestedPvP fans ATTACK_PLAYER out to the player's controlled units,
// so a controlled creature of a contested player carries it, while a wild
// creature (no charmer, no owner session) never does. The caster-side player
// is the session running the cast (owner for true pets, charmer for
// possessed wild, matching GetCharmerOrOwnerPlayerOrPlayerItself). The
// guard-relocation notifier has no Go twin (contested-guard hostility reads
// contestedPvPActive live), and SetPvP's controlled-unit fan-out runs
// through setPvPFlag (Player::SetPvP, Player.cpp:22189-22194). The caster==target gate
// is the PreprocessSpellHit outer gate (Spell.cpp:2737): it drops self-hits
// and landed-reflect retargets (Spell.cpp:2350) alike, matching the 2761
// forward's gate above — the pet loop routes reflected targets to the pet
// GUID with no self skip of its own, so the gate lives here.
func (s *Server) flagPetAssistContestedPvP(owner *session, caster *creatureMotion, targetGUID uint64) {
	if s == nil || owner == nil || owner.player == nil || caster == nil || caster.GUID == 0 || targetGUID == 0 || targetGUID == caster.GUID {
		return
	}
	// The arm lives in the friendly branch of PreprocessSpellHit.
	if !s.creatureFriendlyToTarget(caster, targetGUID) {
		return
	}
	now := time.Now()
	targetAttackPlayer := false
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		if ts.player.Map == caster.Map && ts.player.InstanceID == caster.InstanceID {
			targetAttackPlayer = ts.contestedPvPActive(now)
		}
	} else if tm := s.findCreatureMotion(caster.Map, caster.InstanceID, targetGUID); tm != nil {
		for _, guid := range []uint64{tm.CharmerGUID, tm.OwnerGUID} {
			if guid == 0 {
				continue
			}
			if os := s.findSessionByGUID(guid); os != nil && os.player != nil && os.player.Map == caster.Map && os.player.InstanceID == caster.InstanceID {
				targetAttackPlayer = os.contestedPvPActive(now)
				break
			}
		}
	}
	if !targetAttackPlayer {
		return
	}
	// Player::SetContestedPvP (Player.cpp:20725-20747): the 30s timer
	// refreshes unconditionally, the flag sets once.
	// Player::UpdatePvP(true) (Player.cpp:22196-22210): SetPvP(true) with
	// EndTimer = now, so the 5-minute toggle-off countdown runs from
	// this hit.
	changed := owner.player.PlayerFlags&playerFlagContestedPVP == 0 || owner.player.PVPFlags&pvpFlagPvP == 0
	owner.player.PlayerFlags |= playerFlagContestedPVP
	owner.contestedPVPEnd = now.Add(30 * time.Second)
	owner.setPvPFlag(true)
	owner.pvpEnd = now
	if changed {
		owner.sendPlayerUpdate()
	}
}

// flagCreatureAssistContestedPvP runs the Spell::PreprocessSpellHit
// contested-PvP arm (Spell.cpp:2752-2757) for a boss_ai creature cast: a
// hit on a friendly target carrying UNIT_STATE_ATTACK_PLAYER flags the
// caster's charmer/owner player contested (SetContestedPvP) and PvP-flagged
// (UpdatePvP(true)). GetCharmerOrOwnerPlayerOrPlayerItself
// (Object.cpp:2226-2233, Unit.h:1170) resolves to the charmer's player when
// charmed, else the owner's player, and to nil for a wild creature (ToPlayer
// on a creature) or a creature-owned creature (a non-player GUID fails
// IsPlayer) — so wild and creature-owned casters take no leg. The
// caster-side session must be online on the caster's map/instance, the
// map-local session model the target read already uses. The FFA arm
// (Object.cpp GetReactionTo: both player-controlled units FFA-flagged read
// HOSTILE) is corrected here: the shared creatureFriendlyToTarget gate
// carries no FFA term, so an FFA caster-side player against an FFA player
// target skips the leg. The m_caster != unit gate lives in the call-site
// loop (self-casts and landed reflects retarget to the caster). The flag
// application itself rides flagPetAssistContestedPvP: a pet motion casting
// through the creature path resolves to the same owner session, and the
// set is idempotent (the packet fires only on a newly set bit), so an
// overlap with the pet path's own call site only refreshes the timer.
func (s *Server) flagCreatureAssistContestedPvP(caster *creatureMotion, targetGUID uint64) {
	if s == nil || caster == nil || caster.GUID == 0 || targetGUID == 0 {
		return
	}
	ownerGUID := caster.CharmerGUID
	if ownerGUID == 0 {
		ownerGUID = caster.OwnerGUID
	}
	if ownerGUID == 0 {
		return
	}
	owner := s.findSessionByGUID(ownerGUID)
	if owner == nil || owner.player == nil || owner.player.Map != caster.Map || owner.player.InstanceID != caster.InstanceID {
		return
	}
	if owner.player.PVPFlags&pvpFlagFFA != 0 {
		if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil && ts.player.PVPFlags&pvpFlagFFA != 0 {
			return
		}
	}
	s.flagPetAssistContestedPvP(owner, caster, targetGUID)
}

// forwardCreatureAssistThreat runs the Spell::PreprocessSpellHit
// friendly-assist forward (Spell.cpp:2761-2765) for a boss_ai creature
// cast: a hit on a friendly in-combat target by a spell with initial aggro
// forwards 0.0 threat from the original caster to every creature
// threatening the target, and a player-controlled original caster inherits
// the target's combat states. Go creature casts carry no originalCaster
// distinct from the caster (Spell ctor defaults it to the caster when no
// originalCasterGUID is supplied, Spell.cpp:565-575, and trigger builds
// pass none), so the motion itself is the assistant and its own
// PLAYER_CONTROLLED flag is the inherit gate (charm sets it,
// creaturemotion.go) — exactly the pet helper's model, reused here. The
// FFA correction mirrors flagCreatureAssistContestedPvP above: the shared
// creatureFriendlyToTarget gate carries no FFA term, so an FFA caster-side
// player against an FFA player target skips the leg, keeping both arms of
// the creature loop in agreement on the same target. The m_caster != unit
// gate lives in the call-site loop (self-casts and landed reflects
// retarget to the caster). A pet motion casting through the creature path
// as well as the pet path double-fires idempotently (0.0 adds, flag set).
func (s *Server) forwardCreatureAssistThreat(caster *creatureMotion, targetGUID uint64, spell wotlk.Spell) {
	if s == nil || caster == nil || caster.GUID == 0 || targetGUID == 0 {
		return
	}
	ownerGUID := caster.CharmerGUID
	if ownerGUID == 0 {
		ownerGUID = caster.OwnerGUID
	}
	if ownerGUID != 0 {
		if owner := s.findSessionByGUID(ownerGUID); owner != nil && owner.player != nil && owner.player.Map == caster.Map && owner.player.InstanceID == caster.InstanceID && owner.player.PVPFlags&pvpFlagFFA != 0 {
			if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil && ts.player.PVPFlags&pvpFlagFFA != 0 {
				return
			}
		}
	}
	s.forwardPetAssistThreat(caster, targetGUID, spell)
}

// flagPlayerAssistContestedPvP runs the Spell::PreprocessSpellHit
// contested-PvP arm (Spell.cpp:2752-2757) for a player cast: a hit on a
// friendly target carrying UNIT_STATE_ATTACK_PLAYER flags the caster
// contested (SetContestedPvP) and PvP-flagged (UpdatePvP(true)).
// GetCharmerOrOwnerPlayerOrPlayerItself is the player itself here, so
// the caster side is this session. The arm has no initial-aggro,
// positivity, or Speed gate: it fires for any spell hit, which is why
// callers run it from the PreprocessTarget position ahead of the effect
// loops, over live hit targets only (misses carry no _spellHitTarget,
// Spell.cpp:2347-2351; a clean reflect retargets to the caster, dropped
// by the self gate). The friendly gate is isFriendlyLaunchTarget, the
// established PreprocessSpellHit-arm twin (breakHitBySpellAuras
// precedent); its same-raid cross-faction and forced-rank arms are
// unmodeled there, so those targets read non-friendly here too. FFA is
// corrected in this helper: both players FFA-flagged read HOSTILE in
// C++ (Object.cpp GetReactionTo), not friendly. The target
// ATTACK_PLAYER read reuses the pet helper's model: a player target
// reads its own contested flag+timer, a creature target reads it
// through its charmer/owner session, a wild creature never carries it.
func (s *session) flagPlayerAssistContestedPvP(ctx context.Context, targetGUID uint64) {
	if s == nil || s.server == nil || s.player == nil || targetGUID == 0 || targetGUID == s.playerGUID {
		return
	}
	if !s.isFriendlyLaunchTarget(ctx, targetGUID) {
		return
	}
	now := time.Now()
	targetAttackPlayer := false
	if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		if ts.player.Map == s.player.Map && ts.player.InstanceID == s.player.InstanceID {
			if s.player.PVPFlags&pvpFlagFFA != 0 && ts.player.PVPFlags&pvpFlagFFA != 0 {
				return
			}
			targetAttackPlayer = ts.contestedPvPActive(now)
		}
	} else if tm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, targetGUID); tm != nil {
		for _, guid := range []uint64{tm.CharmerGUID, tm.OwnerGUID} {
			if guid == 0 {
				continue
			}
			if os := s.server.findSessionByGUID(guid); os != nil && os.player != nil && os.player.Map == s.player.Map && os.player.InstanceID == s.player.InstanceID {
				targetAttackPlayer = os.contestedPvPActive(now)
				break
			}
		}
	}
	if !targetAttackPlayer {
		return
	}
	// Player::SetContestedPvP (Player.cpp:20725-20747): the 30s timer
	// refreshes unconditionally, the flag sets once.
	// Player::UpdatePvP(true) (Player.cpp:22196-22210): SetPvP(true) with
	// EndTimer = now, so the 5-minute toggle-off countdown runs from
	// this hit.
	changed := s.player.PlayerFlags&playerFlagContestedPVP == 0 || s.player.PVPFlags&pvpFlagPvP == 0
	s.player.PlayerFlags |= playerFlagContestedPVP
	s.contestedPVPEnd = now.Add(30 * time.Second)
	s.setPvPFlag(true)
	s.pvpEnd = now
	if changed {
		s.sendPlayerUpdate()
	}
}

// ownerPlayerForGUID resolves GetCharmerOrOwnerPlayerOrPlayerItself
// (Object.cpp:2226-2233, Unit.h:1170) for a GUID on a map/instance: a live
// player session first, else a creature motion's charmer, else its owner.
// Nil for a wild creature or a creature-owned creature, and for a player
// session on another map/instance (the map-local session model the assist
// helpers use).
func (s *Server) ownerPlayerForGUID(guid uint64, mapID, instanceID uint32) *session {
	if s == nil || guid == 0 {
		return nil
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
		// A player charmed by a player resolves to the charmer
		// (charmer-or-owner GUID IsPlayer -> GetPlayer), not itself;
		// charmed by a creature, the ToPlayer leg keeps self.
		if charmer := sess.player.CharmerGUID; charmer != 0 && uint16(charmer>>48) == 0 {
			if cs := s.findSessionByGUID(charmer); cs != nil && cs.player != nil && cs.player.Map == mapID && cs.player.InstanceID == instanceID {
				return cs
			}
			return nil
		}
		// Owned but uncharmed: the owner GUID is the pick
		// (Unit.h:1170); player-typed owner resolves (no self
		// fallback), creature owner keeps the ToPlayer self leg.
		if sess.player.CharmerGUID == 0 {
			if owner := sess.player.SummonedByGUID; owner != 0 && uint16(owner>>48) == 0 {
				if os := s.findSessionByGUID(owner); os != nil && os.player != nil && os.player.Map == mapID && os.player.InstanceID == instanceID {
					return os
				}
				return nil
			}
		}
		return sess
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		// Single pick (Unit.h:1170): charmer while charmed, else
		// owner; only a player-typed pick resolves (a creature
		// charmer with a player owner reads nil, Object.cpp:2226).
		if ownerGUID := creatureCharmerOrOwnerGUID(m); ownerGUID != 0 && uint16(ownerGUID>>48) == 0 {
			if sess := s.findSessionByGUID(ownerGUID); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
				return sess
			}
		}
	}
	return nil
}

// flagTargetAttackedContestedPvP runs the Unit::AtTargetAttacked PvP arm
// (Unit.cpp:8983-8990) for a landed hostile hit: whenever BOTH sides are
// player-owned and not duelling, the attacker's owner-player is flagged PvP
// (UpdatePvP(true)) and contested (SetContestedPvP) and loses its
// ENTER_PVP_COMBAT-flagged auras. Unlike the narrower arms — the _enablePVP
// leg (spells.go), which needs an already-PvP-flagged target, and the
// ATTACK_PLAYER assist legs in this file — this arm has no target-flag
// precondition: the first hostile hit flags. The duel skip mirrors C++
// (myPlayerOwner->duel->Opponent == targetPlayerOwner) via the
// chain_targets duel pattern (both DuelTeam != 0). The set is idempotent
// (the packet fires only on a newly set bit), so overlap with the narrower
// arms only refreshes the timers.
func (s *Server) flagTargetAttackedContestedPvP(attackerGUID, targetGUID uint64, mapID, instanceID uint32) {
	if s == nil || attackerGUID == 0 || targetGUID == 0 || attackerGUID == targetGUID {
		return
	}
	attackerOwner := s.ownerPlayerForGUID(attackerGUID, mapID, instanceID)
	targetOwner := s.ownerPlayerForGUID(targetGUID, mapID, instanceID)
	if attackerOwner == nil || attackerOwner.player == nil || targetOwner == nil || targetOwner.player == nil {
		return
	}
	if attackerOwner.duelPartner != 0 && attackerOwner.duelPartner == targetOwner.playerGUID && attackerOwner.player.DuelTeam != 0 && targetOwner.player.DuelTeam != 0 {
		return
	}
	// Player::SetContestedPvP (Player.cpp:20725-20747): the 30s timer
	// refreshes unconditionally, the flag sets once.
	// Player::UpdatePvP(true) (Player.cpp:22196-22210): SetPvP(true) with
	// EndTimer = now, so the 5-minute toggle-off countdown runs from
	// this hit.
	now := time.Now()
	changed := attackerOwner.player.PlayerFlags&playerFlagContestedPVP == 0 || attackerOwner.player.PVPFlags&pvpFlagPvP == 0
	attackerOwner.player.PlayerFlags |= playerFlagContestedPVP
	attackerOwner.contestedPVPEnd = now.Add(30 * time.Second)
	attackerOwner.setPvPFlag(true)
	attackerOwner.pvpEnd = now
	// Unit::AtTargetAttacked (Unit.cpp:8990): the attacker's owner-player
	// loses ENTER_PVP_COMBAT-flagged auras on the hit.
	attackerOwner.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
	if changed {
		attackerOwner.sendPlayerUpdate()
	}
}

// distributeHealingThreatLocked fans totalThreat out to every engaged creature
// on the map. healerSess is the player healer's session (nil for creature
// healers, which never register threat redirects). Callers hold no locks.
func (s *Server) distributeHealingThreatLocked(healerSess *session, mapID, instanceID uint32, healerX, healerY, healerZ, healerReach float32, healerGUID, targetGUID uint64, totalThreat float32) {
	s.motionMu.Lock()
	var pending []pendingAttackStart
	var pendingHighest []pendingHighestThreatUpdate
	// Defers run LIFO, so this flush (registered first) runs after the
	// unlock below: the visible-set broadcast reads motionMu through
	// its seer lookup and must not run under the lock.
	defer func() {
		s.broadcastPendingHighestThreatUpdates(pendingHighest...)
		s.broadcastPendingAttackStarts(pending...)
	}()
	defer s.motionMu.Unlock()

	var engaged, controlled []*creatureMotion
	now := time.Now()
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m == nil || m.Health == 0 || !m.InCombat || m.Evading {
			continue
		}
		// ThreatManager::ForwardThreatForAssistingMe (ThreatManager.cpp:662-688):
		// the recipient set is the assisted unit's _threatenedByMe — the
		// creatures that threaten it — not every creature engaged with the
		// assistant. C++ iterates ALL _threatenedByMe pairs with no
		// threat-value filter: zero-threat refs are recipients too (AddThreat
		// creates the ref even at 0, ThreatManager.cpp:308-410; negatives
		// floor at 0 keeping the entry). Go approximates that set as
		// creatures whose current target is the assisted unit or that hold
		// a threat-table entry (HasVictim tests entry existence, not a
		// positive value) for it. Combat-end ref cleanup
		// (CombatManager.cpp:68-73,347) is approximated by the in-combat /
		// alive / non-evading gates.
		isEngaged := false
		if m.TargetGUID == targetGUID {
			isEngaged = true
		} else if m.ThreatMgr != nil && targetGUID != 0 && m.ThreatMgr.HasVictim(targetGUID) {
			isEngaged = true
		}
		if !isEngaged {
			continue
		}
		// ThreatManager::ForwardThreatForAssistingMe (ThreatManager.cpp:666-672):
		// recipients under UNIT_STATE_CONTROLLED (Unit.h:251 — CONFUSED |
		// STUNNED | FLEEING; fear lands here via the fleeing leg) take a
		// zero add — engagement without threat — and are excluded from the
		// even-split denominator. Go reads the CC state from the
		// creature's live confuse/stun/fear auras plus the fleeing timer.
		key := creatureAuraKey{Map: m.Map, InstanceID: m.InstanceID, GUID: m.GUID}
		if (!m.FleeingUntil.IsZero() && now.Before(m.FleeingUntil)) ||
			s.creatureHasAuraType(key, spellAuraModConfuse) ||
			s.creatureHasAuraType(key, spellAuraModStun) ||
			s.creatureHasAuraType(key, spellAuraModFear) {
			controlled = append(controlled, m)
			continue
		}
		engaged = append(engaged, m)
	}

	if len(engaged) == 0 && len(controlled) == 0 {
		return
	}

	var healerMotion *creatureMotion
	if healerSess == nil {
		healerMotion = s.findCreatureMotionLocked(mapID, instanceID, healerGUID)
	}
	addAssistThreat := func(m *creatureMotion, amount float32) {
		if m.ThreatMgr == nil {
			m.ThreatMgr = NewThreatManager(m)
		}
		dist := distance3D(healerX, healerY, healerZ, m.X, m.Y, m.Z)
		inMelee := inMeleeThreatRange(m.CombatReach, healerReach, dist)
		// The per-recipient AddThreat runs the redirect leg against the
		// assistant's registry (ThreatManager.cpp:344-373, ignoreRedirects
		// stays false on the ForwardThreatForAssistingMe adds); the nil
		// session guard inside splitThreatRedirects covers creature healers,
		// which never register redirects.
		share, rSwitched, rVictim := healerSess.splitThreatRedirects(m, amount)
		switched, newVictim := s.creatureAddThreat(m, healerGUID, share, inMelee, healerSess, healerMotion)
		if rSwitched {
			switched, newVictim = true, rVictim
		}
		if switched && newVictim != m.TargetGUID {
			m.TargetGUID = newVictim
			entries := m.ThreatMgr.SortedEntriesAvailable()
			pendingHighest = append(pendingHighest, pendingHighestThreatUpdate{creature: m.GUID, highest: newVictim, mapID: m.Map, instanceID: m.InstanceID, x: m.X, y: m.Y, z: m.Z, list: entries, phase: m.PhaseMask})
			if !isCreaturePassive(m) {
				pending = append(pending, pendingAttackStart{creature: m.GUID, victim: newVictim, mapID: m.Map, instanceID: m.InstanceID, x: m.X, y: m.Y, z: m.Z, phase: m.PhaseMask})
			}
		}
		m.Moving = true
	}

	if len(engaged) > 0 {
		threatPerCreature := totalThreat / float32(len(engaged))
		for _, m := range engaged {
			addAssistThreat(m, threatPerCreature)
		}
	}
	// The controlled leg mirrors C++'s AddThreat(assistant, 0.0f, spell,
	// true): the zero add registers the threat ref and engages combat
	// (ThreatManager.cpp:308-410) without adding threat.
	for _, m := range controlled {
		addAssistThreat(m, 0)
	}
}
