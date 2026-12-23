package world

import (
	"context"
	"math"
	"math/rand"
	"sort"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	implicitTargetCasterAreaParty uint32 = 20 // TARGET_UNIT_CASTER_AREA_PARTY (SharedDefines.h:1466)
	implicitTargetSrcAreaAlly     uint32 = 30 // TARGET_UNIT_SRC_AREA_ALLY
	implicitTargetDestAreaAlly    uint32 = 31 // TARGET_UNIT_DEST_AREA_ALLY
	implicitTargetSrcAreaParty    uint32 = 33 // TARGET_UNIT_SRC_AREA_PARTY
	implicitTargetDestAreaParty   uint32 = 34 // TARGET_UNIT_DEST_AREA_PARTY
	implicitTargetCasterAreaRaid  uint32 = 56 // TARGET_UNIT_CASTER_AREA_RAID
)

const (
	friendlyCheckAlly uint8 = iota
	friendlyCheckParty
	friendlyCheckRaid
)

// isFriendlyAreaTargetType reports the SpellImplicitTargetInfo values
// (SpellInfo.cpp:218-330) that Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) resolves with TARGET_CHECK_PARTY/ALLY/RAID.
func isFriendlyAreaTargetType(target uint32) bool {
	switch target {
	case implicitTargetCasterAreaParty,
		implicitTargetSrcAreaAlly, implicitTargetDestAreaAlly,
		implicitTargetSrcAreaParty, implicitTargetDestAreaParty,
		implicitTargetCasterAreaRaid:
		return true
	default:
		return false
	}
}

const (
	implicitTargetUnitTargetEnemy     uint32 = 6  // TARGET_UNIT_TARGET_ENEMY
	implicitTargetUnitTargetAlly      uint32 = 21 // TARGET_UNIT_TARGET_ALLY
	implicitTargetUnitTargetAny       uint32 = 25 // TARGET_UNIT_TARGET_ANY
	implicitTargetUnitTargetParty     uint32 = 35 // TARGET_UNIT_TARGET_PARTY
	implicitTargetUnitTargetChainheal uint32 = 45 // TARGET_UNIT_TARGET_CHAINHEAL_ALLY
	implicitTargetUnitTargetRaid      uint32 = 57 // TARGET_UNIT_TARGET_RAID
	implicitTargetUnitTargetMinipet   uint32 = 90 // TARGET_UNIT_TARGET_MINIPET
	implicitTargetUnitTargetPassenger uint32 = 95 // TARGET_UNIT_TARGET_PASSENGER
)

// isExplicitUnitTargetType reports the SpellImplicitTargetInfo values
// (SpellInfo.cpp:218-330) that Spell::SelectImplicitTargetObjectTargets
// (Spell.cpp:1558) resolves to the cast's explicit unit target: the
// TARGET_OBJECT_TYPE_UNIT + TARGET_REFERENCE_TYPE_TARGET + DEFAULT
// category rows. Such an effect's bit lands on the explicit target's
// TargetInfo (AddUnitTarget, Spell.cpp:2095), so when the explicit
// target is the caster, the caster takes the effect.
// isTargetObjectExplicitUnitTargetType reports the subset of
// isExplicitUnitTargetType rows that Spell::SelectImplicitTargetObjectTargets
// (Spell.cpp:1558) resolves to the cast's explicit unit target: the
// TARGET_OBJECT_TYPE_UNIT + TARGET_REFERENCE_TYPE_TARGET + DEFAULT
// category rows (6/21/25/35/45/57/90/95). 61 is TARGET-reference too, but
// its category is AREA, so its selection runs SelectImplicitAreaTargets
// centered on the explicit target instead of joining the target itself;
// it stays out of this join.
func isTargetObjectExplicitUnitTargetType(target uint32) bool {
	switch target {
	case implicitTargetUnitTargetEnemy,
		implicitTargetUnitTargetAlly, implicitTargetUnitTargetAny,
		implicitTargetUnitTargetParty, implicitTargetUnitTargetChainheal,
		implicitTargetUnitTargetRaid, implicitTargetUnitTargetMinipet,
		implicitTargetUnitTargetPassenger:
		return true
	default:
		return false
	}
}

func isExplicitUnitTargetType(target uint32) bool {
	switch target {
	case implicitTargetUnitTargetEnemy,
		implicitTargetUnitTargetAlly, implicitTargetUnitTargetAny,
		implicitTargetUnitTargetParty, implicitTargetUnitTargetChainheal,
		implicitTargetUnitTargetRaid, implicitTargetUnitTargetMinipet,
		implicitTargetUnitTargetPassenger:
		return true
	default:
		return false
	}
}

func isFriendlyAreaSpell(spell wotlk.Spell) bool {
	if isHarmfulSpell(spell) {
		return false
	}
	return hasFriendlyAreaEffect(spell)
}

// hasFriendlyAreaEffect reports whether any active effect of the spell uses a
// friendly-area implicit target (20/30/31/33/34/56). Unlike
// isFriendlyAreaSpell it does not exclude harmful spells: C++ selects targets
// per effect (Spell::SelectImplicitAreaTargets, Spell.cpp:1227), so the
// friendly-area effect of a harmful spell (Holy Nova 15237, Divine Storm
// 53385) has its own ally list while the spell's other effects sweep enemies.
func hasFriendlyAreaEffect(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if isFriendlyAreaTargetType(eff.ImplicitTargetA) || (isFriendlyAreaTargetType(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return true
		}
	}
	return false
}

// hasAreaAuraAllyEffect reports whether any active effect of the spell is an
// area-aura RAID (65) or FRIEND (128) effect: those carry tgtA=1
// TARGET_UNIT_CASTER, so no friendly-area implicit target ever folds a leg
// for them — UnitAura::FillTargetMap (SpellAuras.cpp:2696-2701) selects them
// by TARGET_CHECK_RAID / TARGET_CHECK_ALLY around the caster instead. The
// pet path folds them as effect-id legs in creatureAIAreaAllyLegGroups.
func hasAreaAuraAllyEffect(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.Effect == spellEffectApplyAreaAuraRaid || eff.Effect == spellEffectApplyAreaAuraFriend {
			return true
		}
	}
	return false
}

// friendlyAreaCheck maps an implicit target value to its TARGET_CHECK_*
// selection type (SpellImplicitTargetInfo::_data, SpellInfo.cpp:218).
func friendlyAreaCheck(targetType uint32) uint8 {
	switch targetType {
	case implicitTargetCasterAreaParty, implicitTargetSrcAreaParty, implicitTargetDestAreaParty:
		return friendlyCheckParty
	case implicitTargetCasterAreaRaid:
		return friendlyCheckRaid
	default: // 30, 31
		return friendlyCheckAlly
	}
}

// friendlyAreaDestCentered reports the TARGET_REFERENCE_TYPE_DEST values
// (31, 34): the area centers on the spell destination. SRC-reference values
// (30, 33) have no Go src-position tracking and default to the caster, the
// same heuristic Go applies to TARGET_SRC_CASTER (22).
func friendlyAreaDestCentered(targetType uint32) bool {
	return targetType == implicitTargetDestAreaAlly || targetType == implicitTargetDestAreaParty
}

// friendlyAreaLegGroup is one leg family of a friendly area sweep: C++
// selects each effect's targets separately (Spell::SelectImplicitAreaTargets,
// Spell.cpp:1227) and unions the lists via AddUnitTarget effectMask, so a
// spell mixing a SRC-area leg (30/33, caster center) with a DEST-area leg
// (31/34, destination center) needs one geometry per family, not one merged
// sweep. CASTER-reference legs (20/56) ride the SRC family (caster center,
// Spell.cpp:1267). A candidate passes when any group accepts it: cylinder
// within that group's radius, line of sight from that group's center, and
// membership in one of that group's TARGET_CHECK_* selections. Each
// group's radius is the max over that family's legs.
type friendlyAreaLegGroup struct {
	radius                    float32
	centerX, centerY, centerZ float32
	checks                    map[uint8]struct{}
}

// friendlyGroupSnapshot copies the caster's group membership: subgroup of the
// caster and the GUIDs sharing it (party), plus every member GUID (raid).
// Mirrors Player::IsInSameGroupWith (Player.cpp:2536: same group AND same
// subgroup) and Player::IsInSameRaidWith (Player.cpp:2543: same group).
func (s *session) friendlyGroupSnapshot() (subGroup uint8, party, raid map[uint64]struct{}, inGroup bool) {
	if s == nil {
		return 0, nil, nil, false
	}
	return groupMembershipSnapshot(s.server, s.groupID, s.playerGUID)
}

// spellFriendlyAreaTargets ports Spell::SelectImplicitAreaTargets
// (Spell.cpp:1227) for the friendly TARGET_CHECK_PARTY/ALLY/RAID values
// 20/30/31/33/34/56, resolved through SearchAreaTargets +
// WorldObjectSpellTargetCheck::operator() (Spell.cpp:8316).
//
// Ally test (TARGET_CHECK_ALLY): WorldObject::IsValidAssistTarget
// (Object.cpp:3087) — approximated as alive, not combat-disabled, and
// non-hostile: same alliance for players, !isHostileFaction for creatures.
// The PvC arm (Object.cpp:3178-3183) additionally gates wild creature
// candidates on TREAT_AS_RAID_UNIT/CAN_ASSIST, unless the spell carries
// ASSIST_IGNORE_IMMUNE_FLAG; player-controlled candidates take the PvP
// case instead — the resolving owner's duel/group/FFA reaction ahead of
// the faction gate, plus the portable assist PvP block.
// TARGET_CHECK_PARTY additionally requires Unit::IsInPartyWith
// (Unit.cpp:12126): self, same-subgroup group members, creatures owned by
// them (charmer/owner resolution), or a wild TREAT_AS_RAID_UNIT creature.
// TARGET_CHECK_RAID requires Unit::IsInRaidWith (Unit.cpp:12155): same
// group regardless of subgroup, with the same TREAT arm.
// Range uses the C++ cylinder test (2D dist + |dz| <= radius, Spell.cpp:8409),
// and the CheckEffectTarget default arm (Spell.cpp:7479-7481) gates every
// candidate on line of sight from the area center (AddUnitTarget with
// losPosition = center, Spell.cpp:1303 — the arm runs before the
// checkIfValid gate, so checkIfValid = false does not exempt it). The
// MaxTargets cap mirrors the enemy-area path (Spell.cpp:1293:
// MOD_MAX_AFFECTED_TARGETS aura modifier + RandomResize).
func (s *session) spellFriendlyAreaTargets(ctx context.Context, spell wotlk.Spell, target protocol.SpellTargetData) []uint64 {
	if !isFriendlyAreaSpell(spell) {
		return nil
	}
	return s.spellFriendlyAreaTargetsUnchecked(ctx, spell, target)
}

// spellFriendlyAreaTargetsUnchecked runs the friendly-area selection without
// the isFriendlyAreaSpell gate. C++ resolves each effect's target list
// separately (Spell::SelectSpellTargets, Spell.cpp:758-779), so a harmful
// spell can carry a friendly-area effect — Holy Nova 15237 (enemy-area damage
// + party-area heal), Divine Storm 53385 — and that effect needs its own ally
// selection even though the spell as a whole sweeps enemies.
func (s *session) spellFriendlyAreaTargetsUnchecked(ctx context.Context, spell wotlk.Spell, target protocol.SpellTargetData) []uint64 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return nil
	}
	// Spell.cpp:1282: zero-radius fallback to the spell's max range — per
	// effect via GetMaxRange(IsPositiveEffect(effIndex)); the caster
	// overload of GetMaxRange folds SPELLMOD_RANGE (SpellInfo.cpp:3060-3072).
	var maxRangePositive, maxRangeNegative float32
	if rangeEntry, ok, err := s.server.Data.SpellRange(spell.RangeIndex); err == nil && ok {
		maxRangePositive = float32(s.applySpellModFloat(spell, spellModRange, spellDBCMaxRange(true, rangeEntry)))
		maxRangeNegative = float32(s.applySpellModFloat(spell, spellModRange, spellDBCMaxRange(false, rangeEntry)))
	}
	var srcRadius, destRadius float32
	srcChecks := make(map[uint8]struct{})
	destChecks := make(map[uint8]struct{})
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		// Each effect's legs share that effect's radius (C++ calls
		// SelectImplicitAreaTargets once per effect leg with the
		// effect's CalcRadius), so the radius folds into a family
		// only when the effect carries a leg of that family — a
		// non-area effect's radius never inflates either family.
		var legRadius float32
		if value, ok, err := s.server.Data.SpellRadius(eff.RadiusIndex, uint32(s.player.Level)); err == nil && ok && value > 0 {
			// SpellEffectInfo::CalcRadius (SpellInfo.cpp:551-574): the DBC
			// radius folds SPELLMOD_RADIUS via the mod owner.
			legRadius = float32(s.applySpellModFloat(spell, spellModRadius, float64(value)))
		} else {
			// Spell.cpp:1282: zero-radius fallback — per effect.
			legRadius = maxRangeNegative
			if spell.IsPositiveEffect(i) {
				legRadius = maxRangePositive
			}
		}
		// SPELLVALUE_RADIUS_MOD (Spell.cpp:1194/1284): the cast-scoped
		// radius multiplier folds in after the CalcRadius/range-fallback arm.
		legRadius = applyCastRadiusMod(spell, legRadius)
		for slot, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if slot == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
				continue
			}
			if !isFriendlyAreaTargetType(targetType) {
				continue
			}
			if friendlyAreaDestCentered(targetType) {
				if legRadius > destRadius {
					destRadius = legRadius
				}
				destChecks[friendlyAreaCheck(targetType)] = struct{}{}
			} else {
				if legRadius > srcRadius {
					srcRadius = legRadius
				}
				srcChecks[friendlyAreaCheck(targetType)] = struct{}{}
			}
		}
	}
	destX, destY, destZ := s.player.X, s.player.Y, s.player.Z
	if len(destChecks) > 0 && target.Flags&protocol.SpellTargetFlagDestLocation != 0 {
		destX, destY, destZ = target.Destination.X, target.Destination.Y, target.Destination.Z
	} else if len(destChecks) > 0 && target.Flags&protocol.SpellTargetFlagUnitWireMask != 0 && target.UnitGUID != 0 {
		// Spell.cpp:1258 CheckDst: an explicit unit target becomes the
		// destination for DEST-reference area selection.
		if destination, ok := s.getCombatTarget(ctx, target.UnitGUID); ok {
			destX, destY, destZ = destination.X, destination.Y, destination.Z
		}
	}
	groups := make([]friendlyAreaLegGroup, 0, 2)
	if len(srcChecks) > 0 {
		groups = append(groups, friendlyAreaLegGroup{radius: srcRadius, centerX: s.player.X, centerY: s.player.Y, centerZ: s.player.Z, checks: srcChecks})
	}
	if len(destChecks) > 0 {
		groups = append(groups, friendlyAreaLegGroup{radius: destRadius, centerX: destX, centerY: destY, centerZ: destZ, checks: destChecks})
	}
	maxRadius := float32(0)
	for _, g := range groups {
		if g.radius > maxRadius {
			maxRadius = g.radius
		}
	}
	if len(groups) == 0 || maxRadius <= 0 {
		return nil
	}
	caster := playerPos{Map: s.player.Map, InstanceID: s.player.InstanceID, X: s.player.X, Y: s.player.Y, Z: s.player.Z, GUID: s.playerGUID, Race: s.player.Race, Class: s.player.Class, Level: s.player.Level, FactionTemplate: s.effectiveFactionTemplate(s.player.Race), Reputations: playerReputationMap(s.player.Reputations), Sess: s}
	allyOf := func(faction uint32) bool { return !s.server.isHostileFaction(faction, caster) }
	// Party/raid membership is Unit::IsInPartyWith/IsInRaidWith
	// (Unit.cpp:12126/12155) via unitInGroupWith: same subgroup vs
	// same group, charmer/owner resolution, and the
	// TREAT_AS_RAID_UNIT cross arm for wild creatures.
	inParty := func(guid uint64) bool {
		return s.server.unitInGroupWith(caster.Map, caster.InstanceID, s.playerGUID, guid, false)
	}
	inRaid := func(guid uint64) bool {
		return s.server.unitInGroupWith(caster.Map, caster.InstanceID, s.playerGUID, guid, true)
	}

	targets := make([]uint64, 0)
	seen := make(map[uint64]struct{})
	accept := func(guid uint64, mapID, instanceID uint32, x, y, z, reach float32, unitFlags, flagsExtra, health uint32, ally, party, raid bool) {
		// WorldObjectSpellTargetCheck::operator() (Spell.cpp:8316): TARGET_CHECK_ALLY,
		// TARGET_CHECK_PARTY and TARGET_CHECK_RAID all reject totems
		// (Spell.cpp:8333/8342/8354).
		if guid == 0 || mapID != caster.Map || instanceID != caster.InstanceID {
			return
		}
		// IsValidAssistTarget self arm (Object.cpp:3092-3094) precedes
		// the dead/flag/immune arms; the group/radius/LOS legs below
		// still decide membership.
		if guid != s.playerGUID && (health == 0 || spellTargetUnitBlocked(spell, unitFlags, flagsExtra, true) || s.server.isTotemGUID(guid)) {
			return
		}
		if _, ok := seen[guid]; ok {
			return
		}
		// A candidate passes when any leg family accepts it: cylinder
		// within that group's radius, line of sight from that group's
		// center (Spell::CheckEffectTarget default arm, Spell.cpp:7479-7481),
		// and membership in one of that group's TARGET_CHECK_* selections.
		accepted := false
		for _, g := range groups {
			if !inSpellCylinder(x, y, z, reach, g.centerX, g.centerY, g.centerZ, g.radius) {
				continue
			}
			if !s.implicitAreaTargetLOSPasses(spell, x, y, z, g.centerX, g.centerY, g.centerZ) {
				continue
			}
			_, wantAlly := g.checks[friendlyCheckAlly]
			_, wantParty := g.checks[friendlyCheckParty]
			_, wantRaid := g.checks[friendlyCheckRaid]
			if (wantAlly && ally) || (wantParty && party) || (wantRaid && raid) {
				accepted = true
				break
			}
		}
		if !accepted {
			return
		}
		seen[guid] = struct{}{}
		targets = append(targets, guid)
	}

	s.server.motionMu.Lock()
	motionMap := s.server.motionMapLocked(caster.Map, caster.InstanceID)
	motions := make([]*creatureMotion, 0, len(motionMap))
	for _, motion := range motionMap {
		if motion != nil {
			motions = append(motions, motion)
		}
	}
	s.server.motionMu.Unlock()
	motionGUIDs := make(map[uint64]struct{}, len(motions))
	// Spell::GetSearcherTypeMask (Spell.cpp:1836-1842):
	// SPELL_ATTR3_ONLY_TARGET_PLAYERS / SPELL_ATTR3_ONLY_TARGET_GHOSTS drop
	// the CREATURE container, so the motion and DB sweeps contribute nothing.
	playersOnly := spellSearchPlayersOnly(spell)
	for _, motion := range motions {
		if playersOnly {
			continue
		}
		motionGUIDs[motion.GUID] = struct{}{}
		// IsValidAssistTarget PvC arm (Object.cpp:3178-3183): the caster
		// is a player, so a creature candidate without
		// UNIT_FLAG_PLAYER_CONTROLLED is wild and passes only with
		// TREAT_AS_RAID_UNIT/CAN_ASSIST, unless the spell carries
		// ASSIST_IGNORE_IMMUNE_FLAG. Player-controlled candidates
		// (pets/charmed, flag set at creation/charm) take the PvP case
		// instead, not this gate: their ally gate is the resolving
		// owner's reaction (same owner/duel/group/FFA, GetReactionTo
		// Object.cpp:2744-2762), exact for the both-reactions rule
		// (Object.cpp:3149) because every arm is symmetric, plus the
		// portable assist PvP block (Object.cpp:3160-3171, sanctuary
		// term out: motion carries no sanctuary byte). An owner
		// session that cannot resolve keeps the faction gate: the
		// flag itself, not owner resolvability, selects the PvP case
		// here. A target IsPvP (motion.PVPFlags) is exempt from the
		// PvC gate (Object.cpp:3179), like the explicit twin.
		if (motion.UnitFlags&unitFlagPlayerControlled) == 0 && motion.PVPFlags&pvpFlagPvP == 0 &&
			spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag == 0 &&
			(motion.TypeFlags&(creatureTypeFlagTreatAsRaidUnit|creatureTypeFlagCanAssist)) == 0 {
			continue
		}
		ally := allyOf(motion.Faction)
		if motion.UnitFlags&unitFlagPlayerControlled != 0 {
			if candOwnerSess := s.server.creatureAffectingPlayerSession(motion); candOwnerSess != nil {
				if reactionAlly, decided := playerOwnedCreatureReactionAlly(s, candOwnerSess); decided {
					if !reactionAlly {
						continue
					}
					ally = true
				}
				if playerOwnedCreatureAssistPvPBlocked(s, candOwnerSess) {
					continue
				}
			}
		}
		accept(motion.GUID, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.CombatReach,
			motion.UnitFlags, motion.FlagsExtra, motion.Health,
			ally, inParty(motion.GUID), inRaid(motion.GUID))
	}

	var targetSessions []*session
	s.server.sessionsMu.RLock()
	for targetSession := range s.server.sessions {
		if targetSession != nil && targetSession.authed && targetSession.worldReady.Load() && targetSession.player != nil && targetSession.player.Health != 0 {
			targetSessions = append(targetSessions, targetSession)
		}
	}
	s.server.sessionsMu.RUnlock()
	for _, targetSession := range targetSessions {
		// WorldObject::IsValidAssistTarget (Object.cpp:3104): a GM
		// player can never be assisted, so GM sessions never join
		// the area-ally sweep (sessionIsGameMasterOn twin); the self
		// arm (Object.cpp:3087) precedes it, so the caster itself
		// is exempt.
		if targetSession.playerGUID != s.playerGUID && sessionIsGameMasterOn(targetSession) {
			continue
		}
		// TARGET_CHECK_ALLY/PARTY/RAID all run IsValidAssistTarget first
		// (Spell.cpp:8344-8371), so the PvP tail (dueling, FFA-from-outside,
		// sanctuary-PvP) blocks every leg family, not just the ally leg;
		// self is exempt (explicitTargetAssistPvPBlocked returns false).
		if s.explicitTargetAssistPvPBlocked(targetSession) {
			continue
		}
		p := targetSession.player
		accept(targetSession.playerGUID, p.Map, p.InstanceID, p.X, p.Y, p.Z, playerCombatReachOrDefault(p.CombatReach),
			p.UnitFlags, 0, p.Health,
			s.playerReactionAlly(targetSession), inParty(targetSession.playerGUID), inRaid(targetSession.playerGUID))
	}

	// The CREATURE container is dropped by the GetSearcherTypeMask attribute arm above.
	// The static-scan box is the union box over the leg groups, so DB
	// candidates near a dest center are not missed when the SRC group is
	// the wider one, and vice versa.
	if !playersOnly && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		minX, maxX, minY, maxY := float64(groups[0].centerX-groups[0].radius), float64(groups[0].centerX+groups[0].radius), float64(groups[0].centerY-groups[0].radius), float64(groups[0].centerY+groups[0].radius)
		for _, g := range groups[1:] {
			minX = math.Min(minX, float64(g.centerX-g.radius))
			maxX = math.Max(maxX, float64(g.centerX+g.radius))
			minY = math.Min(minY, float64(g.centerY-g.radius))
			maxY = math.Max(maxY, float64(g.centerY+g.radius))
		}
		rows, err := s.server.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth, COALESCE(t.type_flags, 0) FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, caster.Map, minX-unitSearchMargin, maxX+unitSearchMargin, minY-unitSearchMargin, maxY+unitSearchMargin)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var low, entry, mapID, faction, unitFlags, flagsExtra, health, typeFlags int64
				var x, y, z float64
				if rows.Scan(&low, &entry, &mapID, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health, &typeFlags) == nil {
					guid := creatureWorldGUID(uint32(low), uint32(entry))
					if _, hasMotion := motionGUIDs[guid]; !hasMotion && !s.server.spawnPooledOut(spawnTypeCreature, guid) {
						// Static spawns have no owner tracking, so they
						// are wild for the PvC arm (Object.cpp:3178-3183)
						// and pass only with TREAT_AS_RAID_UNIT/CAN_ASSIST,
						// unless the spell ignores the immune flag.
						if spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag == 0 &&
							(uint32(typeFlags)&(creatureTypeFlagTreatAsRaidUnit|creatureTypeFlagCanAssist)) == 0 {
							continue
						}
						// Static spawns have no owner tracking, so they
						// are wild: party/raid membership is the
						// TREAT_AS_RAID_UNIT cross arm alone
						// (Unit.cpp:12126/12155).
						ally := allyOf(uint32(faction))
						treat := uint32(typeFlags)&creatureTypeFlagTreatAsRaidUnit != 0
						accept(guid, uint32(mapID), caster.InstanceID, float32(x), float32(y), float32(z), s.server.loadCreatureStats(ctx, uint32(entry)).CombatReach,
							uint32(unitFlags), uint32(flagsExtra), uint32(health), ally, treat, treat)
					}
				}
			}
		}
	}
	if spell.ID == 54968 {
		// spell_pal_glyph_of_holy_light::FilterTargets
		// (spell_paladin.cpp:858-867): the script hook fires inside
		// SelectImplicitAreaTargets ahead of the MaxAffectedTargets cap
		// (Spell.cpp:1290-1300), so the filter runs here, before the
		// generic RandomResize cap below.
		targets = s.glyphOfHolyLightFilterTargets(spell, targets)
	}
	if spell.ID == 64844 {
		// spell_pri_divine_hymn::FilterTargets
		// (spell_priest.cpp:400-412): the script hook fires inside
		// SelectImplicitAreaTargets ahead of the MaxAffectedTargets cap
		// (Spell.cpp:1290-1300), so the filter runs here, before the
		// generic RandomResize cap below.
		targets = s.divineHymnFilterTargets(spell, targets)
	}
	if spell.ID == 64904 {
		// spell_pri_hymn_of_hope::FilterTargets
		// (spell_priest.cpp:576-590): the script hook fires inside
		// SelectImplicitAreaTargets ahead of the MaxAffectedTargets cap
		// (Spell.cpp:1290-1300), so the filter runs here, before the
		// generic RandomResize cap below, like the 64844 leg above.
		targets = s.hymnOfHopeFilterTargets(spell, targets)
	}
	if maxTargets := spell.MaxTargets; maxTargets > 0 {
		// Spell.cpp:1293 — cap to MaxAffectedTargets plus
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

// glyphOfHolyLightFilterTargets mirrors
// spell_pal_glyph_of_holy_light::FilterTargets (spell_paladin.cpp:858-867):
// the caster leaves the DEST_AREA_ALLY list, and when the list still exceeds
// MaxAffectedTargets it is sorted lowest-health-first
// (Trinity::HealthPctOrderPred) and resized. The sort is stable, matching
// the C++ list sort; MaxTargets 0 keeps the list whole (the generic cap
// below guards the same way). DORMANT until Spell.dbc ships the 54968
// record.
func (s *session) glyphOfHolyLightFilterTargets(spell wotlk.Spell, targets []uint64) []uint64 {
	kept := targets[:0]
	for _, guid := range targets {
		if guid != s.playerGUID {
			kept = append(kept, guid)
		}
	}
	targets = kept
	if maxTargets := spell.MaxTargets; maxTargets > 0 && uint32(len(targets)) > maxTargets {
		sort.SliceStable(targets, func(a, b int) bool {
			return s.glyphOfHolyLightTargetHealthPct(targets[a]) < s.glyphOfHolyLightTargetHealthPct(targets[b])
		})
		targets = targets[:maxTargets]
	}
	return targets
}

// divineHymnFilterTargets mirrors
// spell_pri_divine_hymn::FilterTargets (spell_priest.cpp:400-412):
// RaidCheck drops every target not in raid with the caster (the caster
// itself always passes), then when the list still exceeds 3 it is sorted
// lowest-health-first (Trinity::HealthPctOrderPred) and resized to 3.
// The raid test rides friendlyRefererScope's inRaid, so creatures owned
// by raid members pass like C++'s owner resolution, and a solo caster
// keeps only itself. The sort reuses the glyphOfHolyLight health reader.
// The 3 is the C++ hardcoded maxTargets, not the DBC MaxTargets the
// generic cap below applies after. DORMANT until Spell.dbc ships the
// 64844 record.
func (s *session) divineHymnFilterTargets(spell wotlk.Spell, targets []uint64) []uint64 {
	scope := s.friendlyRefererScope(s.playerGUID)
	if scope.inRaid == nil {
		return targets
	}
	kept := targets[:0]
	for _, guid := range targets {
		cand := friendlyCandidate{guid: guid}
		if ts := s.server.findSessionByGUID(guid); ts != nil && ts.player != nil {
			cand.isPlayer = true
		} else if m := s.findCreatureMotion(guid); m != nil {
			cand.ownerGUID = m.OwnerGUID
			if cand.ownerGUID == 0 {
				cand.ownerGUID = m.CharmOwnerGUID
			}
		}
		if scope.inRaid(cand) {
			kept = append(kept, guid)
		}
	}
	targets = kept
	if len(targets) > 3 {
		sort.SliceStable(targets, func(a, b int) bool {
			return s.glyphOfHolyLightTargetHealthPct(targets[a]) < s.glyphOfHolyLightTargetHealthPct(targets[b])
		})
		targets = targets[:3]
	}
	return targets
}

// hymnOfHopeFilterTargets mirrors
// spell_pri_hymn_of_hope::FilterTargets (spell_priest.cpp:576-590):
// PowerCheck drops every target whose power type is not mana, RaidCheck
// drops every target not in raid with the caster (the caster itself
// always passes), then when the list still exceeds 3 it is sorted
// lowest-mana-pct-first (Trinity::PowerPctOrderPred, ascending) and
// resized to 3. The raid test rides friendlyRefererScope's inRaid like
// the 64844 leg, and the mana-pct sort reuses the same stable-sort shape
// as the 64844 health sort. The 3 is the C++ hardcoded maxTargets, not
// the DBC MaxTargets the generic cap below applies after. No creature
// per-spell filter dispatch exists (the 64844 precedent), so this is the
// player path only. DORMANT until Spell.dbc ships the 64904 record.
func (s *session) hymnOfHopeFilterTargets(spell wotlk.Spell, targets []uint64) []uint64 {
	scope := s.friendlyRefererScope(s.playerGUID)
	if scope.inRaid == nil {
		return targets
	}
	kept := targets[:0]
	for _, guid := range targets {
		cand := friendlyCandidate{guid: guid}
		if ts := s.server.findSessionByGUID(guid); ts != nil && ts.player != nil {
			cand.isPlayer = true
		} else if m := s.findCreatureMotion(guid); m != nil {
			cand.ownerGUID = m.OwnerGUID
			if cand.ownerGUID == 0 {
				cand.ownerGUID = m.CharmOwnerGUID
			}
		}
		if !scope.inRaid(cand) {
			continue
		}
		if _, ok := s.hymnOfHopeTargetManaPct(guid); !ok {
			continue
		}
		kept = append(kept, guid)
	}
	targets = kept
	if len(targets) > 3 {
		sort.SliceStable(targets, func(a, b int) bool {
			pctA, _ := s.hymnOfHopeTargetManaPct(targets[a])
			pctB, _ := s.hymnOfHopeTargetManaPct(targets[b])
			return pctA < pctB
		})
		targets = targets[:3]
	}
	return targets
}

// hymnOfHopeTargetManaPct returns the target's mana fraction for the Hymn
// of Hope sort, and whether the target has a mana power type at all
// (C++ PowerCheck(POWER_MANA): only mana users survive the filter).
// Player mana rides the session-player precedent (Powers[0] over the
// effective max); creature mana reads under motionMu, the DRW-leg
// precedent (procs.go). An unresolvable target or a non-mana power type
// reads not-ok and drops out of the list.
func (s *session) hymnOfHopeTargetManaPct(guid uint64) (float64, bool) {
	if s == nil || s.server == nil {
		return 1, false
	}
	if ts := s.server.findSessionByGUID(guid); ts != nil && ts.player != nil {
		if playerPowerType(ts.player) != 0 { // POWER_MANA (SharedDefines.h:1186)
			return 1, false
		}
		maxMana := ts.effectiveMaxPower(0)
		if maxMana == 0 {
			return 1, false
		}
		return float64(ts.player.Powers[0]) / float64(maxMana), true
	}
	if m := s.findCreatureMotion(guid); m != nil {
		s.server.motionMu.Lock()
		powerType, mana, maxMana := m.PowerType, m.Mana, m.MaxMana
		s.server.motionMu.Unlock()
		if powerType != 0 || maxMana == 0 { // POWER_MANA (SharedDefines.h:1186)
			return 1, false
		}
		return float64(mana) / float64(maxMana), true
	}
	return 1, false
}

// glyphOfHolyLightTargetHealthPct returns the target's health fraction for
// the Glyph of Holy Light sort. An unresolvable target sorts last (1.0),
// like a full-health unit; the caster never reaches the sort (removed
// first). Player health reads ride the session-player precedent; creature
// health reads under motionMu, the DRW-leg precedent (procs.go).
func (s *session) glyphOfHolyLightTargetHealthPct(guid uint64) float64 {
	if s == nil || s.server == nil {
		return 1
	}
	if ts := s.server.findSessionByGUID(guid); ts != nil && ts.player != nil && ts.player.MaxHealth > 0 {
		return float64(ts.player.Health) / float64(ts.player.MaxHealth)
	}
	if m := s.findCreatureMotion(guid); m != nil {
		s.server.motionMu.Lock()
		health, maxHealth := m.Health, m.MaxHealth
		s.server.motionMu.Unlock()
		if maxHealth > 0 {
			return float64(health) / float64(maxHealth)
		}
	}
	return 1
}
