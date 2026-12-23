package world

import (
	"context"
	"math"
	"math/rand"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	implicitTargetNearbyEnemy         uint32 = 2  // TARGET_UNIT_NEARBY_ENEMY (SharedDefines.h:1443)
	implicitTargetNearbyParty         uint32 = 3  // TARGET_UNIT_NEARBY_PARTY (SharedDefines.h:1443)
	implicitTargetNearbyAlly          uint32 = 4  // TARGET_UNIT_NEARBY_ALLY
	implicitTargetLastTargetAreaParty uint32 = 37 // TARGET_UNIT_LASTTARGET_AREA_PARTY
	implicitTargetNearbyRaid          uint32 = 58 // TARGET_UNIT_NEARBY_RAID
	implicitTargetConeAlly            uint32 = 59 // TARGET_UNIT_CONE_ALLY
	implicitTargetConeEntry           uint32 = 60 // TARGET_UNIT_CONE_ENTRY
	implicitTargetTargetAreaRaidClass uint32 = 61 // TARGET_UNIT_TARGET_AREA_RAID_CLASS
)

const (
	// friendlyCheckAlly/Party/Raid live in friendly_area_targets.go (0/1/2).
	friendlyCheckRaidClass uint8 = 3
	friendlyCheckEntry     uint8 = 4
)

// isFriendlyNearbyTargetType reports the SpellImplicitTargetInfo values
// (SpellInfo.cpp:218-330) that Spell::SelectImplicitNearbyTargets
// (Spell.cpp:1036) resolves with TARGET_CHECK_PARTY/ALLY/RAID.
func isFriendlyNearbyTargetType(target uint32) bool {
	switch target {
	case implicitTargetNearbyParty, implicitTargetNearbyAlly, implicitTargetNearbyRaid:
		return true
	default:
		return false
	}
}

// isRefCenteredAreaTargetType reports the SpellImplicitTargetInfo values
// (SpellInfo.cpp:218-330) that Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) resolves with a non-caster reference: 37
// TARGET_UNIT_LASTTARGET_AREA_PARTY (TARGET_REFERENCE_TYPE_LAST,
// TARGET_CHECK_PARTY) and 61 TARGET_UNIT_TARGET_AREA_RAID_CLASS
// (TARGET_REFERENCE_TYPE_TARGET, TARGET_CHECK_RAID_CLASS). Both carry
// TARGET_SELECT_CATEGORY_AREA, so SpellEffectInfo::IsTargetingArea
// (SpellInfo.cpp:380-383) counts them, and their per-effect list is the
// ref-centered selection, not the caster-centered friendly-area list.
func isRefCenteredAreaTargetType(target uint32) bool {
	switch target {
	case implicitTargetLastTargetAreaParty, implicitTargetTargetAreaRaidClass:
		return true
	default:
		return false
	}
}

// hasRefCenteredAreaEffect reports whether any active effect of the spell uses a
// ref-centered area implicit target (37/61), mirroring hasFriendlyAreaEffect's
// second-slot skip: a 37/61 effect of a spell that also carries a friendly-area
// effect needs its own ref-centered list, not the caster-centered one.
func hasRefCenteredAreaEffect(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if isRefCenteredAreaTargetType(eff.ImplicitTargetA) || (isRefCenteredAreaTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return true
		}
	}
	return false
}

// isFriendlyConeTargetType reports the values Spell::SelectImplicitConeTargets
// (Spell.cpp:1176) resolves with TARGET_CHECK_ALLY/ENTRY.
func isFriendlyConeTargetType(target uint32) bool {
	switch target {
	case implicitTargetConeAlly, implicitTargetConeEntry:
		return true
	default:
		return false
	}
}

func isFriendlyNearbySpell(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if isFriendlyNearbyTargetType(eff.ImplicitTargetA) || (isFriendlyNearbyTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return true
		}
	}
	return false
}

// firstFriendlyNearbyEffectMask returns the single-effect mask of the
// lowest-index effect carrying 3/4/58 on a selecting slot, the friendly
// counterpart of firstEntryImplicitEffectMask (Spell.cpp:1066: the
// selecting effect's ImplicitTargetConditions; the 38 first-effect model
// under Go's one-target-per-spell nearby pick).
func firstFriendlyNearbyEffectMask(spell wotlk.Spell) uint32 {
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if isFriendlyNearbyTargetType(eff.ImplicitTargetA) || (isFriendlyNearbyTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return 1 << uint(i)
		}
	}
	return 0
}

// isHostileNearbySpell reports the spells Spell::SelectImplicitNearbyTargets
// (Spell.cpp:1036) resolves with TARGET_CHECK_ENEMY: any effect carrying
// TARGET_UNIT_NEARBY_ENEMY (2) on a selecting slot. A B-slot 2 behind a
// NEARBY/CONE/AREA A slot never selects (Spell.cpp:866-900 processed-slot
// rule, the friendly-nearby/cone gating above); previously the B slot was
// read ungated, so such a spell took the hostile-nearby branch even though
// C++ never runs the 2 selection for that effect.
func isHostileNearbySpell(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == implicitTargetNearbyEnemy || (eff.ImplicitTargetB == implicitTargetNearbyEnemy && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return true
		}
	}
	return false
}

// spellHostileNearbyTarget ports Spell::SelectImplicitNearbyTargets
// (Spell.cpp:1036) + Spell::SearchNearbyTarget (Spell.cpp:1869) for
// TARGET_UNIT_NEARBY_ENEMY (2): the single nearest hostile unit within
// GetMaxRange(false) — the spell's hostile max range — passing
// SpellInfo::CheckTarget and TARGET_CHECK_ENEMY (Spell.cpp:8323-8328:
// totem rejection + IsValidAttackTarget, proxied by isAttackableFaction
// for creatures and the alliance split for players, like the area-enemy
// path). GM players are refused (Object.cpp:2946-2947), matching the
// creature twin. The nearby check is a 3D distance with strict less-than,
// shrinking to the nearest match (WorldObjectSpellNearbyTargetCheck,
// Spell.cpp:8389-8399). The caster fails its own IsValidAttackTarget, so
// it is never selected. No match returns false and the caller fails the
// cast with SPELL_FAILED_BAD_IMPLICIT_TARGETS (SharedDefines.h:993;
// Spell.cpp:1111). The ImplicitTargetConditions arm (base
// WorldObjectSpellTargetCheck tail, Spell.cpp:8380-8387) is wired through
// the entry-subset evaluator (implicitEntryConditionsMet): candidates
// failing the first selecting effect's CONDITION_OBJECT_ENTRY_GUID rows
// never shrink the nearest range, matching WorldObjectSpellNearbyTargetCheck
// (Spell.cpp:8394-8399), which shrinks only on a passing target.
// Non-entry condition types have no candidate-side Go evaluation and are
// skipped (the shared entry/chain-twin gap); corpse-type candidates have
// no Go model.
func (s *session) spellHostileNearbyTarget(ctx context.Context, spell wotlk.Spell) (uint64, bool) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 0, false
	}
	// WorldObject::IsValidAttackTarget (Object.cpp:2977): a UBER-flagged
	// player attacker cannot attack, so the TARGET_CHECK_ENEMY search
	// selects nothing and the cast fails (Spell.cpp:1111).
	if sessionIsUber(s) {
		return 0, false
	}
	rangeEntry, ok, err := s.server.Data.SpellRange(spell.RangeIndex)
	if err != nil || !ok || rangeEntry.MaxHostile <= 0 {
		return 0, false
	}
	maxRange := float64(rangeEntry.MaxHostile)
	// SelectImplicitNearbyTargets (Spell.cpp:1047-1057) ranges the search
	// with GetMaxRange(positive, m_caster, this), which folds SPELLMOD_RANGE
	// (SpellInfo.cpp:3070-3072).
	maxRange = s.applySpellModFloat(spell, spellModRange, maxRange)
	// SelectImplicitNearbyTargets (Spell.cpp:1066) passes the selecting
	// effect's ImplicitTargetConditions into the nearby check; Go carries
	// one target per spell, so the first selecting effect's list applies
	// (the 38 first-effect model). A missing table or empty list loads
	// no rows and passes every candidate, matching C++ no-conditions.
	condRows := s.loadImplicitTargetConditions(ctx, spell.ID, firstEntryImplicitEffectMask(spell, implicitTargetNearbyEnemy))
	player := playerPos{Map: s.player.Map, InstanceID: s.player.InstanceID, X: s.player.X, Y: s.player.Y, Z: s.player.Z, GUID: s.playerGUID, Race: s.player.Race, Class: s.player.Class, Level: s.player.Level, FactionTemplate: s.effectiveFactionTemplate(s.player.Race), Reputations: playerReputationMap(s.player.Reputations), Sess: s}
	bestGUID := uint64(0)
	bestDist := maxRange
	var bestX, bestY, bestZ float32
	s.friendlyScanCandidates(ctx, s.player.X, s.player.Y, float32(maxRange), spell, func(c friendlyCandidate) {
		if c.guid == s.playerGUID || c.mapID != player.Map || c.instanceID != player.InstanceID ||
			c.health == 0 || spellTargetUnitBlocked(spell, c.unitFlags, c.flagsExtra, false) ||
			s.server.isTotemGUID(c.guid) {
			return
		}
		if c.isPlayer {
			// WorldObject::IsValidAttackTarget (Object.cpp:2946-2947):
			// can't attack GMs. Caster self is already excluded by the
			// guid check above, so no self exemption applies here.
			if c.isGM {
				return
			}
			if c.reactionAlly {
				return
			}
		} else if !s.server.isAttackableFaction(c.faction, player) {
			return
		}
		// Base WorldObjectSpellTargetCheck tail (Spell.cpp:8380-8387):
		// a candidate failing the effect's conditions never becomes the
		// nearest pick and never shrinks the search range, so a farther
		// passing candidate still wins. Spawn low mirrors the entry twin
		// (entry_targets.go): the low 24 bits of the creature GUID.
		spawnLow := uint32(0)
		if !c.isPlayer {
			spawnLow = uint32(c.guid & 0xFFFFFF)
		}
		if !implicitEntryConditionsMet(condRows, c.isPlayer, c.entry, spawnLow) {
			return
		}
		// WorldObjectSpellNearbyTargetCheck (Spell.cpp:8394): strict
		// less-than, shrinking to the nearest match. GetDistance (Object.cpp:1175)
		// subtracts the candidate's combat reach and floors at 0.
		dist := float64(distance3D(c.x, c.y, c.z, s.player.X, s.player.Y, s.player.Z)) - float64(c.reach)
		if dist < 0 {
			dist = 0
		}
		if dist < bestDist {
			bestDist = dist
			bestGUID = c.guid
			bestX, bestY, bestZ = c.x, c.y, c.z
		}
	})
	if bestGUID == 0 {
		return 0, false
	}
	// Spell::CheckEffectTarget (Spell.cpp:1130: AddUnitTarget with
	// checkIfValid=true) drops a nearby unit target without line of sight
	// to the caster; an empty result fails the cast with
	// SPELL_FAILED_BAD_IMPLICIT_TARGETS (Spell.cpp:794).
	if !s.implicitUnitTargetLOSPasses(spell, bestGUID, bestX, bestY, bestZ) {
		return 0, false
	}
	return bestGUID, true
}

func isFriendlyConeSpell(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if isFriendlyConeTargetType(eff.ImplicitTargetA) || (isFriendlyConeTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return true
		}
	}
	return false
}

// firstFriendlyConeEffect returns the single-effect mask and target value
// of the lowest-index effect carrying 59/60 on a selecting slot
// (Spell.cpp:1176: the selecting effect's ImplicitTargetConditions; the
// 38 first-effect model). The target matters because the cone carries a
// list, not one pick: the first effect's rows filter only its own leg —
// a 59-first spell's rows must not filter the 60 leg, and vice versa.
func firstFriendlyConeEffect(spell wotlk.Spell) (uint32, uint32) {
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		switch {
		case isFriendlyConeTargetType(eff.ImplicitTargetA):
			return 1 << uint(i), eff.ImplicitTargetA
		case isFriendlyConeTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB):
			return 1 << uint(i), eff.ImplicitTargetB
		}
	}
	return 0, 0
}

func isFriendlyLastTargetAreaSpell(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == implicitTargetLastTargetAreaParty || eff.ImplicitTargetB == implicitTargetLastTargetAreaParty {
			return true
		}
	}
	return false
}

func isFriendlyTargetAreaRaidClassSpell(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == implicitTargetTargetAreaRaidClass || eff.ImplicitTargetB == implicitTargetTargetAreaRaidClass {
			return true
		}
	}
	return false
}

// friendlyCandidate is one plausible unit for friendly implicit selection.
type friendlyCandidate struct {
	guid          uint64
	mapID         uint32
	instanceID    uint32
	x, y, z       float32
	unitFlags     uint32
	flagsExtra    uint32
	health        uint32
	faction       uint32 // creatures: template faction
	typeFlags     uint32 // creatures: template type_flags (PvC TREAT_AS_RAID_UNIT/CAN_ASSIST gate)
	reactionAlly  bool   // players: GetReactionTo player-player reaction (duel/group/FFA arms, not raw faction alliance)
	assistBlocked bool   // players: IsValidAssistTarget PvP tail (dueling, FFA-from-outside, sanctuary-PvP); self exempt
	class         uint8  // players only; 0 = unknown (creatures)
	isPlayer      bool
	isGM          bool    // players: IsGameMaster (Object.cpp:3104)
	ownerGUID     uint64  // creatures: charmer/owner resolution (Unit.cpp:12126)
	pvpFlagged    bool    // creatures: Unit::IsPvP over motion.PVPFlags (PvC assist exemption, Object.cpp:3179)
	entry         uint32  // creatures: template entry (0 for players)
	reach         float32 // combat reach: GetDistance(Position) minus this, floored 0
}

// friendlyScanCandidates visits every plausible unit once: motion creatures,
// online players, then static creature rows inside the center/radius box.
func (s *session) friendlyScanCandidates(ctx context.Context, cx, cy, radius float32, spell wotlk.Spell, visit func(friendlyCandidate)) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	mapID, instanceID := s.player.Map, s.player.InstanceID
	// Spell::GetSearcherTypeMask (Spell.cpp:1836-1842):
	// SPELL_ATTR3_ONLY_TARGET_PLAYERS / SPELL_ATTR3_ONLY_TARGET_GHOSTS drop
	// the CREATURE container, so the motion and DB sweeps below contribute
	// nothing for such spells.
	playersOnly := spellSearchPlayersOnly(spell)
	s.server.motionMu.Lock()
	motionMap := s.server.motionMapLocked(mapID, instanceID)
	motions := make([]*creatureMotion, 0, len(motionMap))
	for _, motion := range motionMap {
		if motion != nil {
			motions = append(motions, motion)
		}
	}
	s.server.motionMu.Unlock()
	motionGUIDs := make(map[uint64]struct{}, len(motions))
	for _, motion := range motions {
		if playersOnly {
			continue
		}
		motionGUIDs[motion.GUID] = struct{}{}
		owner := motion.OwnerGUID
		if owner == 0 {
			owner = motion.CharmOwnerGUID
		}
		visit(friendlyCandidate{guid: motion.GUID, mapID: motion.Map, instanceID: motion.InstanceID,
			x: motion.X, y: motion.Y, z: motion.Z, unitFlags: motion.UnitFlags, flagsExtra: motion.FlagsExtra,
			health: motion.Health, faction: motion.Faction, typeFlags: motion.TypeFlags, ownerGUID: owner, entry: motion.Entry,
			pvpFlagged: motion.PVPFlags&pvpFlagPvP != 0, reach: motion.CombatReach})
	}
	s.server.sessionsMu.RLock()
	for targetSession := range s.server.sessions {
		if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil {
			continue
		}
		p := targetSession.player
		visit(friendlyCandidate{guid: targetSession.playerGUID, mapID: p.Map, instanceID: p.InstanceID,
			x: p.X, y: p.Y, z: p.Z, unitFlags: p.UnitFlags, health: p.Health,
			reactionAlly: s.playerReactionAlly(targetSession), class: p.Class, isPlayer: true,
			assistBlocked: s.explicitTargetAssistPvPBlocked(targetSession),
			isGM:          sessionIsGameMasterOn(targetSession), reach: p.CombatReach})
	}
	s.server.sessionsMu.RUnlock()
	if playersOnly {
		return
	}
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		rows, err := s.server.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth, COALESCE(cmi.CombatReach, 0), COALESCE(t.type_flags, 0) FROM creature AS c JOIN creature_template AS t ON t.entry = c.id LEFT JOIN creature_model_info cmi ON t.modelid1 = cmi.DisplayID WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, mapID, float64(cx-radius), float64(cx+radius), float64(cy-radius), float64(cy+radius))
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var low, entry, rowMap, faction, unitFlags, flagsExtra, health, typeFlags int64
				var x, y, z, reach float64
				if rows.Scan(&low, &entry, &rowMap, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health, &reach, &typeFlags) == nil {
					guid := creatureWorldGUID(uint32(low), uint32(entry))
					if _, hasMotion := motionGUIDs[guid]; !hasMotion && !s.server.spawnPooledOut(spawnTypeCreature, guid) {
						visit(friendlyCandidate{guid: guid, mapID: uint32(rowMap), instanceID: instanceID,
							x: float32(x), y: float32(y), z: float32(z), unitFlags: uint32(unitFlags),
							flagsExtra: uint32(flagsExtra), health: uint32(health), faction: uint32(faction), typeFlags: uint32(typeFlags), entry: uint32(entry),
							reach: s.server.loadCreatureStats(ctx, uint32(entry)).CombatReach}) // scaled model reach, like the motion leg (Creature.cpp:3206)
					}
				}
			}
		}
	}
}

// friendlyAssistOK mirrors the ally terms of WorldObject::IsValidAssistTarget
// (Object.cpp:3087) used by TARGET_CHECK_ALLY/PARTY/RAID/RAID_CLASS: alive,
// not combat-disabled, non-hostile, and never a GM (Object.cpp:3104; the
// self arm at :3087 precedes it, so the caster itself is exempt).
// Visibility and vehicle terms have no Go infra. Totem rejection is NOT
// part of IsValidAssistTarget in C++ either: WorldObjectSpellTargetCheck
// rejects totems in the TARGET_CHECK_ALLY/PARTY/RAID arms (Spell.cpp:8345/
// 8354/8371) before calling IsValidAssistTarget, so each session call site
// gates on Server.isTotemGUID (live player totems, registered as motions)
// instead — nearby below, cone ally leg, ref-centered area leg, area accept.
func (s *session) friendlyAssistOK(spell wotlk.Spell, c friendlyCandidate, caster playerPos, allyOf func(faction uint32) bool) bool {
	if c.mapID != caster.Map || c.instanceID != caster.InstanceID {
		return false
	}
	// IsValidAssistTarget self arm (Object.cpp:3092-3094) returns true
	// before the dead/flag/immune/GM arms.
	if caster.GUID != 0 && c.guid == caster.GUID {
		return true
	}
	if c.health == 0 || spellTargetUnitBlocked(spell, c.unitFlags, c.flagsExtra, true) {
		return false
	}
	if c.isPlayer && c.isGM && c.guid != caster.GUID {
		return false
	}
	if c.isPlayer {
		if c.assistBlocked {
			return false
		}
		return c.reactionAlly
	}
	// IsValidAssistTarget PvP case (Object.cpp:3153-3171): a creature
	// candidate carrying UNIT_FLAG_PLAYER_CONTROLLED (pets/charmed, flag
	// set at creation/charm) takes the PvP case, not the PvC case, so
	// its ally gate is the resolving owner's reaction (same owner/duel/
	// group/FFA, GetReactionTo Object.cpp:2744-2762), exact for the
	// both-reactions rule (Object.cpp:3149) because every arm is
	// symmetric, plus the portable assist PvP block (dueling-someone-
	// else, FFA-from-outside; sanctuary out, no creature sanctuary
	// byte). The block precedes the decided-friendly return: a group-
	// mate's pet whose owner is dueling someone else is still refused.
	// An owner session that cannot resolve keeps the faction gate: the
	// flag itself, not resolvability, selects the PvP case. Wild
	// candidates (flag unset) take the PvC gate below instead.
	if s.server != nil && c.unitFlags&unitFlagPlayerControlled != 0 && c.ownerGUID != 0 {
		if ownerSess := s.server.findSessionByGUID(c.ownerGUID); ownerSess != nil {
			if playerOwnedCreatureAssistPvPBlocked(s, ownerSess) {
				return false
			}
			if reactionAlly, decided := playerOwnedCreatureReactionAlly(s, ownerSess); decided {
				return reactionAlly
			}
		}
	}
	// IsValidAssistTarget PvC arm (Object.cpp:3178-3183): the session
	// caster is a player, so a creature candidate without
	// UNIT_FLAG_PLAYER_CONTROLLED is wild and passes only with
	// TREAT_AS_RAID_UNIT/CAN_ASSIST, unless the spell carries
	// ASSIST_IGNORE_IMMUNE_FLAG, or when the target IsPvP
	// (Object.cpp:3179, c.pvpFlagged). Player-controlled candidates
	// take the PvP case above, not this gate.
	if c.unitFlags&unitFlagPlayerControlled == 0 && !c.pvpFlagged &&
		spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag == 0 &&
		c.typeFlags&(creatureTypeFlagTreatAsRaidUnit|creatureTypeFlagCanAssist) == 0 {
		return false
	}
	return allyOf(c.faction)
}

// friendlyRefererScope carries the party/raid membership testers and class of
// the referer unit for LAST/TARGET-reference selection, mirroring
// Unit::IsInPartyWith (Unit.cpp:12126) and Unit::IsInRaidWith (Unit.cpp:12155).
type friendlyRefererScope struct {
	inParty  func(c friendlyCandidate) bool
	inRaid   func(c friendlyCandidate) bool
	class    uint8
	isPlayer bool
}

func groupMembershipSnapshot(server *Server, groupID uint64, guid uint64) (subGroup uint8, party, raid map[uint64]struct{}, inGroup bool) {
	if server == nil || groupID == 0 {
		return 0, nil, nil, false
	}
	server.groupsMu.RLock()
	g := server.groups[groupID]
	if g == nil {
		server.groupsMu.RUnlock()
		return 0, nil, nil, false
	}
	members := append([]groupMember(nil), g.Members...)
	server.groupsMu.RUnlock()
	for _, m := range members {
		if m.GUID == guid {
			subGroup = m.SubGroup
			inGroup = true
			break
		}
	}
	if !inGroup {
		return 0, nil, nil, false
	}
	party = make(map[uint64]struct{}, len(members))
	raid = make(map[uint64]struct{}, len(members))
	for _, m := range members {
		raid[m.GUID] = struct{}{}
		if m.SubGroup == subGroup {
			party[m.GUID] = struct{}{}
		}
	}
	return subGroup, party, raid, true
}

// playerGroupScope builds party/raid testers for a player referer (or a
// creature referer resolving to that player): a live candidate delegates
// to unitInGroupWith (Unit.cpp:12126/12155 — charmer/owner resolution,
// TREAT_AS_RAID_UNIT, subgroup vs group), while a static DB candidate
// with no live unit falls back to the group snapshot plus the
// TREAT_AS_RAID_UNIT arm its type_flags carry.
func playerGroupScope(server *Server, mapID, instanceID uint32, refererGUID uint64, partyMembers, raidMembers map[uint64]struct{}, inGroup bool, class uint8) friendlyRefererScope {
	scope := friendlyRefererScope{class: class, isPlayer: true}
	memberOf := func(set map[uint64]struct{}, c friendlyCandidate) bool {
		if c.guid == refererGUID {
			return true
		}
		if !c.isPlayer && c.typeFlags&creatureTypeFlagTreatAsRaidUnit != 0 &&
			(c.ownerGUID == 0 || !procActorIsPlayerGUID(c.ownerGUID)) {
			return true
		}
		if !inGroup {
			return false
		}
		if c.isPlayer {
			_, ok := set[c.guid]
			return ok
		}
		if c.ownerGUID == 0 {
			return false
		}
		_, ok := set[c.ownerGUID]
		return ok
	}
	live := func(c friendlyCandidate) bool {
		if server == nil {
			return false
		}
		if ts := server.findSessionByGUID(c.guid); ts != nil && ts.player != nil {
			return true
		}
		return server.findCreatureMotion(mapID, instanceID, c.guid) != nil
	}
	scope.inParty = func(c friendlyCandidate) bool {
		if live(c) {
			return server.unitInGroupWith(mapID, instanceID, refererGUID, c.guid, false)
		}
		return memberOf(partyMembers, c)
	}
	scope.inRaid = func(c friendlyCandidate) bool {
		if live(c) {
			return server.unitInGroupWith(mapID, instanceID, refererGUID, c.guid, true)
		}
		return memberOf(raidMembers, c)
	}
	return scope
}

// friendlyRefererScope resolves the party/raid scope for a referer unit. Player
// referers use their own group snapshot (61's raid test is relative to the
// target, not the caster); creature referers resolve through their owner, and
// ownerless creatures fall back to the C++ unit-unit branch (same faction,
// Unit.cpp:12126).
func (s *session) friendlyRefererScope(refererGUID uint64) friendlyRefererScope {
	if s == nil || s.server == nil || s.player == nil {
		return friendlyRefererScope{}
	}
	if refererGUID == s.playerGUID {
		_, party, raid, inGroup := groupMembershipSnapshot(s.server, s.groupID, s.playerGUID)
		return playerGroupScope(s.server, s.player.Map, s.player.InstanceID, refererGUID, party, raid, inGroup, s.player.Class)
	}
	if refererSession := s.server.findSessionByGUID(refererGUID); refererSession != nil && refererSession.player != nil {
		_, party, raid, inGroup := groupMembershipSnapshot(s.server, refererSession.groupID, refererGUID)
		return playerGroupScope(s.server, refererSession.player.Map, refererSession.player.InstanceID, refererGUID, party, raid, inGroup, refererSession.player.Class)
	}
	if motion := s.findCreatureMotion(refererGUID); motion != nil {
		return s.server.motionChainRefererScope(motion, refererGUID)
	}
	return friendlyRefererScope{}
}

// friendlyReferer resolves the center unit for LAST/TARGET-reference area
// selection (Spell.cpp:1227): its position and party/raid scope.
type friendlyReferer struct {
	x, y, z float32
	scope   friendlyRefererScope
	found   bool
}

func (s *session) friendlyReferer(ctx context.Context, guid uint64) friendlyReferer {
	if guid == 0 {
		return friendlyReferer{}
	}
	tgt, ok := s.getCombatTarget(ctx, guid)
	if !ok {
		return friendlyReferer{}
	}
	return friendlyReferer{x: tgt.X, y: tgt.Y, z: tgt.Z, scope: s.friendlyRefererScope(guid), found: true}
}

// spellFriendlyNearbyTarget ports Spell::SelectImplicitNearbyTargets
// (Spell.cpp:1036) + SearchNearbyTarget (Spell.cpp:1869) for 3/4/58: the
// single nearest unit within GetMaxRange(true) (Spell.dbc range, friendly
// side) passing the check. The caster itself is a candidate (WorldObject::
// IsValidAssistTarget, Object.cpp:3087: "can assist to self", and
// Unit::IsInPartyWith/IsInRaidWith return true for self), so it wins at
// distance 0 whenever it passes. No match -> SPELL_FAILED_BAD_IMPLICIT_TARGETS
// (SharedDefines.h:993) and the cast fails (Spell.cpp:1111). The
// ImplicitTargetConditions arm (base WorldObjectSpellTargetCheck tail,
// Spell.cpp:8380-8387, which runs for ALLY/PARTY/RAID as well as ENTRY)
// is wired through the entry-subset evaluator
// (implicitEntryConditionsMet): candidates failing the first selecting
// effect's CONDITION_OBJECT_ENTRY_GUID rows never shrink the nearest
// range, matching WorldObjectSpellNearbyTargetCheck (Spell.cpp:8394-8399).
// Non-entry condition types have no candidate-side Go evaluation and are
// skipped (the shared entry/chain-twin gap).
func (s *session) spellFriendlyNearbyTarget(ctx context.Context, spell wotlk.Spell, target protocol.SpellTargetData) (uint64, bool) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 0, false
	}
	rangeEntry, ok, err := s.server.Data.SpellRange(spell.RangeIndex)
	if err != nil || !ok || rangeEntry.MaxFriendly <= 0 {
		return 0, false
	}
	maxRange := float64(rangeEntry.MaxFriendly)
	// SelectImplicitNearbyTargets (Spell.cpp:1047-1057) ranges the search
	// with GetMaxRange(positive, m_caster, this), which folds SPELLMOD_RANGE
	// (SpellInfo.cpp:3070-3072).
	maxRange = s.applySpellModFloat(spell, spellModRange, maxRange)
	checks := make(map[uint8]struct{})
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for slot, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if slot == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
				continue
			}
			switch targetType {
			case implicitTargetNearbyParty:
				checks[friendlyCheckParty] = struct{}{}
			case implicitTargetNearbyAlly:
				checks[friendlyCheckAlly] = struct{}{}
			case implicitTargetNearbyRaid:
				checks[friendlyCheckRaid] = struct{}{}
			}
		}
	}
	if len(checks) == 0 {
		return 0, false
	}
	// Spell.cpp:1066: the selecting effect's ImplicitTargetConditions;
	// first selecting effect's list under Go's one-target-per-spell model.
	condRows := s.loadImplicitTargetConditions(ctx, spell.ID, firstFriendlyNearbyEffectMask(spell))
	caster := playerPos{Map: s.player.Map, InstanceID: s.player.InstanceID, X: s.player.X, Y: s.player.Y, Z: s.player.Z, GUID: s.playerGUID, Race: s.player.Race, Class: s.player.Class, Level: s.player.Level, FactionTemplate: s.effectiveFactionTemplate(s.player.Race), Reputations: playerReputationMap(s.player.Reputations), Sess: s}
	allyOf := func(faction uint32) bool { return !s.server.isHostileFaction(faction, caster) }
	scope := s.friendlyRefererScope(s.playerGUID)
	bestGUID := uint64(0)
	bestDist := maxRange
	var bestX, bestY, bestZ float32
	s.friendlyScanCandidates(ctx, s.player.X, s.player.Y, float32(maxRange), spell, func(c friendlyCandidate) {
		// TARGET_CHECK_ALLY/PARTY/RAID all reject totems (Spell.cpp:8345/
		// 8354/8371); the gate sits before the nearest-shrink step, so a
		// nearer totem never blocks a farther passing candidate.
		if s.server.isTotemGUID(c.guid) || !s.friendlyAssistOK(spell, c, caster, allyOf) {
			return
		}
		_, wantAlly := checks[friendlyCheckAlly]
		_, wantParty := checks[friendlyCheckParty]
		_, wantRaid := checks[friendlyCheckRaid]
		if !((wantAlly) || (wantParty && scope.inParty(c)) || (wantRaid && scope.inRaid(c))) {
			return
		}
		// Base WorldObjectSpellTargetCheck tail (Spell.cpp:8380-8387):
		// a candidate failing the effect's conditions never becomes the
		// nearest pick and never shrinks the search range. Spawn low
		// mirrors the entry twin: the low 24 bits of the creature GUID.
		spawnLow := uint32(0)
		if !c.isPlayer {
			spawnLow = uint32(c.guid & 0xFFFFFF)
		}
		if !implicitEntryConditionsMet(condRows, c.isPlayer, c.entry, spawnLow) {
			return
		}
		// WorldObjectSpellNearbyTargetCheck (Spell.cpp:8394): strict less-than,
		// shrinking to the nearest match. GetDistance (Object.cpp:1175)
		// subtracts the candidate's combat reach and floors at 0.
		dist := float64(distance3D(c.x, c.y, c.z, s.player.X, s.player.Y, s.player.Z)) - float64(c.reach)
		if dist < 0 {
			dist = 0
		}
		if dist < bestDist {
			bestDist = dist
			bestGUID = c.guid
			bestX, bestY, bestZ = c.x, c.y, c.z
		}
	})
	if bestGUID == 0 {
		return 0, false
	}
	// Spell::CheckEffectTarget (Spell.cpp:1130: AddUnitTarget with
	// checkIfValid=true) drops a nearby unit target without line of sight
	// to the caster; an empty result fails the cast with
	// SPELL_FAILED_BAD_IMPLICIT_TARGETS (Spell.cpp:794).
	if !s.implicitUnitTargetLOSPasses(spell, bestGUID, bestX, bestY, bestZ) {
		return 0, false
	}
	return bestGUID, true
}

// spellFriendlyConeTargets ports Spell::SelectImplicitConeTargets
// (Spell.cpp:1176) for 59/60: coneAngle = M_PI/2 (WorldObjectSpellConeTargetCheck,
// Spell.cpp:8432), the C++ cylinder range test (2D + |dz|, Spell.cpp:8409),
// and the caster always in its own cone (Position::HasInArc, Position.cpp:120:
// "always have self in arc"). 59 uses TARGET_CHECK_ALLY; 60 uses
// TARGET_CHECK_ENTRY. Both legs pass through the base
// WorldObjectSpellTargetCheck tail (Spell.cpp:8380-8387), so the first
// selecting effect's ImplicitTargetConditions filter their own leg
// through the entry-subset evaluator (implicitEntryConditionsMet); a 60
// leg with no rows still selects any valid unit in the cone (nil
// _condSrcInfo, Spell.cpp:8377-8378), and non-entry condition types are
// skipped (the shared entry/chain-twin gap).
// A B-slot 59/60 behind a NEARBY/CONE/AREA A slot never selects
// (Spell.cpp:866-900 processed-slot rule); only selecting effects
// contribute checks and radius.
func (s *session) spellFriendlyConeTargets(ctx context.Context, spell wotlk.Spell, target protocol.SpellTargetData) []uint64 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return nil
	}
	radius := float32(0)
	checks := make(map[uint8]struct{})
	// Spell.cpp:1192: zero-radius fallback to the spell's max range — per
	// effect via GetMaxRange(IsPositiveEffect(effIndex)); the caster
	// overload of GetMaxRange folds SPELLMOD_RANGE (SpellInfo.cpp:3060-3072).
	var maxRangePositive, maxRangeNegative float32
	if rangeEntry, ok, err := s.server.Data.SpellRange(spell.RangeIndex); err == nil && ok {
		maxRangePositive = float32(s.applySpellModFloat(spell, spellModRange, spellDBCMaxRange(true, rangeEntry)))
		maxRangeNegative = float32(s.applySpellModFloat(spell, spellModRange, spellDBCMaxRange(false, rangeEntry)))
	}
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		// Spell.cpp:866-900: a B-slot 59/60 claim never runs when the
		// A slot already consumed the effect's processed slot
		// (NEARBY/CONE/AREA A), so only the selecting slot's check —
		// and only selecting effects' radii — feed the cone.
		var coneTarget uint32
		switch {
		case isFriendlyConeTargetType(eff.ImplicitTargetA):
			coneTarget = eff.ImplicitTargetA
		case isFriendlyConeTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB):
			coneTarget = eff.ImplicitTargetB
		default:
			continue
		}
		switch coneTarget {
		case implicitTargetConeAlly:
			checks[friendlyCheckAlly] = struct{}{}
		case implicitTargetConeEntry:
			checks[friendlyCheckEntry] = struct{}{}
		}
		if value, ok, err := s.server.Data.SpellRadius(eff.RadiusIndex, uint32(s.player.Level)); err == nil && ok && value > 0 {
			// SpellEffectInfo::CalcRadius (SpellInfo.cpp:551-574): the DBC
			// radius folds SPELLMOD_RADIUS via the mod owner.
			value = float32(s.applySpellModFloat(spell, spellModRadius, float64(value)))
			if value > radius {
				radius = value
			}
		} else {
			// Spell.cpp:1192: zero-radius fallback — per effect.
			effMaxRange := maxRangeNegative
			if spell.IsPositiveEffect(i) {
				effMaxRange = maxRangePositive
			}
			if effMaxRange > radius {
				radius = effMaxRange
			}
		}
	}
	// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped radius
	// multiplier folds into the max after the CalcRadius/range-fallback
	// arm — a positive multiplier preserves the max, so folding the
	// final max equals folding each per-effect radius.
	radius = applyCastRadiusMod(spell, radius)
	if radius <= 0 || len(checks) == 0 {
		return nil
	}
	// Spell.cpp:1176: the selecting effect's ImplicitTargetConditions;
	// first selecting effect's list, applied to its own leg only (see
	// firstFriendlyConeEffect).
	condMask, firstConeTarget := firstFriendlyConeEffect(spell)
	condRows := s.loadImplicitTargetConditions(ctx, spell.ID, condMask)
	// WorldObjectSpellConeTargetCheck::operator() (Spell.cpp:8432): CU_CONE_BACK
	// (set in SpellMgr.cpp:2840 when SpellVisual[0] == 3879) keeps targets in
	// the back cone (WorldObject::isInBack, Object.cpp:1417:
	// !HasInArc(2*pi - arc)); the cone angle itself is the hardcoded M_PI/2
	// (SelectImplicitConeTargets, Spell.cpp:1188).
	backCone := len(spell.SpellVisual) > 0 && spell.SpellVisual[0] == 3879
	caster := playerPos{Map: s.player.Map, InstanceID: s.player.InstanceID, X: s.player.X, Y: s.player.Y, Z: s.player.Z, GUID: s.playerGUID, Race: s.player.Race, Class: s.player.Class, Level: s.player.Level, FactionTemplate: s.effectiveFactionTemplate(s.player.Race), Reputations: playerReputationMap(s.player.Reputations), Sess: s}
	allyOf := func(faction uint32) bool { return !s.server.isHostileFaction(faction, caster) }
	targets := make([]uint64, 0)
	seen := make(map[uint64]struct{})
	s.friendlyScanCandidates(ctx, s.player.X, s.player.Y, radius, spell, func(c friendlyCandidate) {
		if c.guid == 0 || c.mapID != caster.Map || c.instanceID != caster.InstanceID || c.health == 0 || spellTargetUnitBlocked(spell, c.unitFlags, c.flagsExtra, true) {
			return
		}
		dx, dy := float64(c.x-s.player.X), float64(c.y-s.player.Y)
		if dx*dx+dy*dy >= float64(radius*radius) || math.Abs(float64(c.z-s.player.Z)) > float64(radius) {
			return
		}
		if c.guid != s.playerGUID {
			if backCone {
				// WorldObject::isInBack (Object.cpp:1417): !HasInArc(2*pi - arc, target).
				if hasInArc(s.player.Orientation, s.player.X, s.player.Y, c.x, c.y, 2*math.Pi-math.Pi/2) {
					return
				}
			} else if !hasInArc(s.player.Orientation, s.player.X, s.player.Y, c.x, c.y, math.Pi/2) {
				return
			}
		}
		_, wantAlly := checks[friendlyCheckAlly]
		_, wantEntry := checks[friendlyCheckEntry]
		// Base WorldObjectSpellTargetCheck tail (Spell.cpp:8380-8387):
		// the first selecting effect's conditions filter its own leg
		// only; the other leg keeps its unconditioned selection. Spawn
		// low mirrors the entry twin: the low 24 bits of the creature GUID.
		spawnLow := uint32(0)
		if !c.isPlayer {
			spawnLow = uint32(c.guid & 0xFFFFFF)
		}
		condMet := implicitEntryConditionsMet(condRows, c.isPlayer, c.entry, spawnLow)
		pass := wantEntry && (firstConeTarget != implicitTargetConeEntry || condMet)
		if !pass && wantAlly && (firstConeTarget != implicitTargetConeAlly || condMet) {
			// TARGET_CHECK_ALLY rejects totems (Spell.cpp:8333); TARGET_CHECK_ENTRY
			// (target 60) carries no such exclusion, so the gate sits on the ally path only.
			pass = s.friendlyAssistOK(spell, c, caster, allyOf) && !s.server.isTotemGUID(c.guid)
		}
		if !pass {
			return
		}
		// Spell::CheckEffectTarget default arm (Spell.cpp:7483-7492): cone
		// selection passes losPosition == nullptr, so every cone candidate
		// needs line of sight from the caster.
		if !s.implicitUnitTargetLOSPasses(spell, c.guid, c.x, c.y, c.z) {
			return
		}
		if _, ok := seen[c.guid]; ok {
			return
		}
		seen[c.guid] = struct{}{}
		targets = append(targets, c.guid)
	})
	if maxTargets := spell.MaxTargets; maxTargets > 0 && uint32(len(targets)) > maxTargets {
		// Spell.cpp:1196 — cap to MaxAffectedTargets plus
		// SPELL_AURA_MOD_MAX_AFFECTED_TARGETS aura modifiers, then
		// Trinity::Containers::RandomResize.
		maxTargets += uint32(s.totalAuraModifierByAffectMask(spellAuraModMaxAffectedTargets, spell))
		if uint32(len(targets)) > maxTargets {
			rand.Shuffle(len(targets), func(a, b int) { targets[a], targets[b] = targets[b], targets[a] })
			targets = targets[:maxTargets]
		}
	}
	return s.server.filterCantTargetCrowdControlled(spell, s.player.Map, s.player.InstanceID, targets, target.UnitGUID)
}

// spellFriendlyRefCenteredAreaTargets ports Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) for the non-caster reference types: 37
// TARGET_UNIT_LASTTARGET_AREA_PARTY (TARGET_REFERENCE_TYPE_LAST, centered on
// the last target added for the effect — Go's single shared hit list has no
// per-effect history, so the incoming seed's last entry, i.e. the explicit
// unit target, is the referer) and 61 TARGET_UNIT_TARGET_AREA_RAID_CLASS
// (TARGET_REFERENCE_TYPE_TARGET, centered on the explicit unit target;
// Prayer of Mending). 61 additionally requires the candidate's class to
// match the referer's (fallthrough to TARGET_CHECK_RAID, Spell.cpp:8349);
// creature classes are unknown in Go (0), noted below.
func (s *session) spellFriendlyRefCenteredAreaTargets(ctx context.Context, spell wotlk.Spell, target protocol.SpellTargetData, seed []uint64) []uint64 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return nil
	}
	type centeredSelection struct {
		check       uint8
		refererGUID uint64
	}
	selections := make([]centeredSelection, 0, 2)
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for _, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			switch targetType {
			case implicitTargetLastTargetAreaParty:
				refererGUID := uint64(0)
				if len(seed) > 0 {
					refererGUID = seed[len(seed)-1]
				}
				selections = append(selections, centeredSelection{check: friendlyCheckParty, refererGUID: refererGUID})
			case implicitTargetTargetAreaRaidClass:
				if target.Flags&protocol.SpellTargetFlagUnitWireMask != 0 && target.UnitGUID != 0 {
					selections = append(selections, centeredSelection{check: friendlyCheckRaidClass, refererGUID: target.UnitGUID})
				}
			}
		}
	}
	if len(selections) == 0 {
		return nil
	}
	radius := float32(0)
	// Spell.cpp:1282: zero-radius fallback to the spell's max range — per
	// effect via GetMaxRange(IsPositiveEffect(effIndex)); the caster
	// overload of GetMaxRange folds SPELLMOD_RANGE (SpellInfo.cpp:3060-3072).
	var maxRangePositive, maxRangeNegative float32
	if rangeEntry, ok, err := s.server.Data.SpellRange(spell.RangeIndex); err == nil && ok {
		maxRangePositive = float32(s.applySpellModFloat(spell, spellModRange, spellDBCMaxRange(true, rangeEntry)))
		maxRangeNegative = float32(s.applySpellModFloat(spell, spellModRange, spellDBCMaxRange(false, rangeEntry)))
	}
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if value, ok, err := s.server.Data.SpellRadius(eff.RadiusIndex, uint32(s.player.Level)); err == nil && ok && value > 0 {
			// SpellEffectInfo::CalcRadius (SpellInfo.cpp:551-574): the DBC
			// radius folds SPELLMOD_RADIUS via the mod owner.
			value = float32(s.applySpellModFloat(spell, spellModRadius, float64(value)))
			if value > radius {
				radius = value
			}
		} else {
			// Spell.cpp:1282: zero-radius fallback — per effect.
			effMaxRange := maxRangeNegative
			if spell.IsPositiveEffect(i) {
				effMaxRange = maxRangePositive
			}
			if effMaxRange > radius {
				radius = effMaxRange
			}
		}
	}
	// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped radius
	// multiplier folds into the max after the CalcRadius/range-fallback
	// arm — a positive multiplier preserves the max, so folding the
	// final max equals folding each per-effect radius.
	radius = applyCastRadiusMod(spell, radius)
	if radius <= 0 {
		return nil
	}
	caster := playerPos{Map: s.player.Map, InstanceID: s.player.InstanceID, X: s.player.X, Y: s.player.Y, Z: s.player.Z, GUID: s.playerGUID, Race: s.player.Race, Class: s.player.Class, Level: s.player.Level, FactionTemplate: s.effectiveFactionTemplate(s.player.Race), Reputations: playerReputationMap(s.player.Reputations), Sess: s}
	allyOf := func(faction uint32) bool { return !s.server.isHostileFaction(faction, caster) }
	targets := make([]uint64, 0)
	seen := make(map[uint64]struct{})
	for _, sel := range selections {
		referer := s.friendlyReferer(ctx, sel.refererGUID)
		if !referer.found {
			continue
		}
		s.friendlyScanCandidates(ctx, referer.x, referer.y, radius, spell, func(c friendlyCandidate) {
			// TARGET_CHECK_PARTY and TARGET_CHECK_RAID_CLASS both reject totems
			// (Spell.cpp:8342/8354).
			if c.guid == 0 || c.mapID != caster.Map || c.instanceID != caster.InstanceID || s.server.isTotemGUID(c.guid) {
				return
			}
			if !s.friendlyAssistOK(spell, c, caster, allyOf) {
				return
			}
			switch sel.check {
			case friendlyCheckParty:
				if !referer.scope.inParty(c) {
					return
				}
			case friendlyCheckRaidClass:
				// Spell.cpp:8349: refUnit->GetClass() != unitTarget->GetClass()
				// rejects; creature classes are unknown in Go (0), so a
				// creature only matches a classless referer.
				if c.class != referer.scope.class {
					return
				}
				if !referer.scope.inRaid(c) {
					return
				}
			}
			dx, dy := float64(c.x-referer.x), float64(c.y-referer.y)
			if dx*dx+dy*dy >= float64(radius*radius) || math.Abs(float64(c.z-referer.z)) > float64(radius) {
				return
			}
			// Spell::CheckEffectTarget default arm (Spell.cpp:7479-7481):
			// area selection passes losPosition == center (the referer
			// here), so every candidate needs line of sight from the
			// referer.
			if !s.implicitAreaTargetLOSPasses(spell, c.x, c.y, c.z, referer.x, referer.y, referer.z) {
				return
			}
			if _, ok := seen[c.guid]; ok {
				return
			}
			seen[c.guid] = struct{}{}
			targets = append(targets, c.guid)
		})
	}
	if maxTargets := spell.MaxTargets; maxTargets > 0 {
		maxTargets += uint32(s.totalAuraModifierByAffectMask(spellAuraModMaxAffectedTargets, spell))
		if uint32(len(targets)) > maxTargets {
			rand.Shuffle(len(targets), func(a, b int) { targets[a], targets[b] = targets[b], targets[a] })
			targets = targets[:maxTargets]
		}
	}
	return targets
}
