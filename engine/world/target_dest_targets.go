package world

import (
	"context"
	"math"
	"math/rand/v2"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	implicitTargetDestTargetEnemy  uint32 = 53 // TARGET_DEST_TARGET_ENEMY (SharedDefines.h:1489)
	implicitTargetDestTargetAny    uint32 = 63 // TARGET_DEST_TARGET_ANY (SharedDefines.h:1499)
	implicitTargetDestTargetFront  uint32 = 64 // TARGET_DEST_TARGET_FRONT (SharedDefines.h:1500)
	implicitTargetDestTargetBack   uint32 = 65
	implicitTargetDestTargetRight  uint32 = 66
	implicitTargetDestTargetLeft   uint32 = 67
	implicitTargetDestTargetFRight uint32 = 68
	implicitTargetDestTargetBRight uint32 = 69
	implicitTargetDestTargetBLeft  uint32 = 70
	implicitTargetDestTargetFLeft  uint32 = 71
	implicitTargetDestTargetRandom uint32 = 74 // TARGET_DEST_TARGET_RANDOM (SharedDefines.h:1510)
	implicitTargetDestTargetRadius uint32 = 75 // TARGET_DEST_TARGET_RADIUS (SharedDefines.h:1511)

	implicitTargetDestDynobjEnemy uint32 = 28 // TARGET_DEST_DYNOBJ_ENEMY (SharedDefines.h:1464)
	implicitTargetDestDynobjAlly  uint32 = 29 // TARGET_DEST_DYNOBJ_ALLY (SharedDefines.h:1465)
	implicitTargetDestDestFront   uint32 = 78 // TARGET_DEST_DEST_FRONT (SharedDefines.h:1514)
	implicitTargetDestDestBack    uint32 = 79
	implicitTargetDestDestRight   uint32 = 80
	implicitTargetDestDestLeft    uint32 = 81
	implicitTargetDestDestFRight  uint32 = 82
	implicitTargetDestDestBRight  uint32 = 83
	implicitTargetDestDestBLeft   uint32 = 84
	implicitTargetDestDestFLeft   uint32 = 85
	implicitTargetDestDestRandom  uint32 = 86 // TARGET_DEST_DEST_RANDOM (SharedDefines.h:1520)
	implicitTargetDestDest        uint32 = 87 // TARGET_DEST_DEST (SharedDefines.h:1521)
	implicitTargetDestDynobjNone  uint32 = 88 // TARGET_DEST_DYNOBJ_NONE (SharedDefines.h:1522)
	implicitTargetDestDestRadius  uint32 = 91 // TARGET_DEST_DEST_RADIUS (SharedDefines.h:1524)
)

// isTargetDestTarget reports TARGET_REFERENCE_TYPE_TARGET dest values:
// SelectImplicitTargetDestTargets (Spell.cpp:1433).
func isTargetDestTarget(target uint32) bool {
	switch target {
	case implicitTargetDestTargetEnemy, implicitTargetDestTargetAny,
		implicitTargetDestTargetFront, implicitTargetDestTargetBack,
		implicitTargetDestTargetRight, implicitTargetDestTargetLeft,
		implicitTargetDestTargetFRight, implicitTargetDestTargetBRight,
		implicitTargetDestTargetBLeft, implicitTargetDestTargetFLeft,
		implicitTargetDestTargetRandom, implicitTargetDestTargetRadius:
		return true
	}
	return false
}

// isDestDestTarget reports TARGET_REFERENCE_TYPE_DEST dest values:
// SelectImplicitDestDestTargets (Spell.cpp:1464).
func isDestDestTarget(target uint32) bool {
	switch target {
	case implicitTargetDestDynobjEnemy, implicitTargetDestDynobjAlly,
		implicitTargetDestDestFront, implicitTargetDestDestBack,
		implicitTargetDestDestRight, implicitTargetDestDestLeft,
		implicitTargetDestDestFRight, implicitTargetDestDestBRight,
		implicitTargetDestDestBLeft, implicitTargetDestDestFLeft,
		implicitTargetDestDestRandom, implicitTargetDestDest,
		implicitTargetDestDynobjNone, implicitTargetDestDestRadius:
		return true
	}
	return false
}

// destDirectionAngle mirrors SpellImplicitTargetInfo::CalcDirectionAngle
// (SpellInfo.cpp:102-124) for the target-dest and dest-dest families. The
// directional values share the same static DirectionType rows as the
// caster-dest family, so they delegate to casterDestDirectionAngle; the
// random/radius values carry TARGET_DIR_RANDOM.
func destDirectionAngle(target uint32) float32 {
	switch target {
	case implicitTargetDestTargetFront, implicitTargetDestDestFront:
		return casterDestDirectionAngle(implicitTargetDestCasterFront)
	case implicitTargetDestTargetBack, implicitTargetDestDestBack:
		return casterDestDirectionAngle(implicitTargetDestCasterBack)
	case implicitTargetDestTargetRight, implicitTargetDestDestRight:
		return casterDestDirectionAngle(implicitTargetDestCasterRight)
	case implicitTargetDestTargetLeft, implicitTargetDestDestLeft:
		return casterDestDirectionAngle(implicitTargetDestCasterLeft)
	case implicitTargetDestTargetFRight, implicitTargetDestDestFRight:
		return casterDestDirectionAngle(implicitTargetDestCasterFrontRight)
	case implicitTargetDestTargetBRight, implicitTargetDestDestBRight:
		return casterDestDirectionAngle(implicitTargetDestCasterBackRight)
	case implicitTargetDestTargetBLeft, implicitTargetDestDestBLeft:
		return casterDestDirectionAngle(implicitTargetDestCasterBackLeft)
	case implicitTargetDestTargetFLeft, implicitTargetDestDestFLeft:
		return casterDestDirectionAngle(implicitTargetDestCasterFrontLeft)
	case implicitTargetDestTargetRandom, implicitTargetDestTargetRadius,
		implicitTargetDestDestRandom, implicitTargetDestDestRadius:
		return rand.Float32() * 2 * float32(math.Pi)
	default:
		return 0
	}
}

// resolveTargetDestPosition mirrors Spell::SelectImplicitTargetDestTargets
// (Spell.cpp:1433-1462): 53/63 keep the target position; otherwise the
// target position moved by CalcRadius(nullptr) along CalcDirectionAngle (74
// scales the distance by rand_norm, 75 uses a random angle). There is no
// combat-reach floor on this path, and the angle is relative to the target's
// orientation (target->MovePositionToFirstCollision, Object.cpp:3386 —
// movePositionToFirstCollision, terrain.go; nil server/source keeps the
// plain offset).
func resolveTargetDestPosition(srv *Server, src pathGeneratorSource, store *wotlk.Store, target uint32, radiusIndex uint32, tx, ty, tz, tOrientation float32) (float32, float32, float32) {
	if target == implicitTargetDestTargetEnemy || target == implicitTargetDestTargetAny {
		return tx, ty, tz
	}
	radius := float32(0)
	if store != nil {
		// CalcRadius(nullptr): base radius only, no per-level or max terms (SpellInfo.cpp:551-574).
		if value, ok, err := store.SpellRadius(radiusIndex, 0); err == nil && ok {
			radius = value
		}
	}
	dist := radius
	if target == implicitTargetDestTargetRandom {
		dist *= rand.Float32()
	}
	if srv != nil && src != nil {
		return srv.movePositionToFirstCollision(src, tx, ty, tz, tOrientation, dist, destDirectionAngle(target))
	}
	angle := destDirectionAngle(target) + tOrientation
	return tx + dist*float32(math.Cos(float64(angle))), ty + dist*float32(math.Sin(float64(angle))), tz
}

// resolveDestDestPosition mirrors Spell::SelectImplicitDestDestTargets
// (Spell.cpp:1464-1499): 28/29/87/88 leave the destination unchanged (the
// C++ early return); otherwise the current destination moved by
// CalcRadius(m_caster) along CalcDirectionAngle (86 scales the distance by
// rand_norm, 91 uses a random angle). The angle is relative to the caster's
// orientation (m_caster->MovePositionToFirstCollision, Object.cpp:3386 —
// movePositionToFirstCollision, terrain.go; the ray still starts at the
// caster snapshot, as in C++), the start position is the current
// destination, and there is no combat-reach floor. changed reports whether
// the destination was modified.
func resolveDestDestPosition(srv *Server, src pathGeneratorSource, store *wotlk.Store, target uint32, radiusIndex uint32, level uint32, dx, dy, dz, cOrientation float32, modRadius func(float32) float32) (float32, float32, float32, bool) {
	switch target {
	case implicitTargetDestDynobjEnemy, implicitTargetDestDynobjAlly,
		implicitTargetDestDest, implicitTargetDestDynobjNone:
		return dx, dy, dz, false
	}
	radius := float32(0)
	if store != nil {
		if value, ok, err := store.SpellRadius(radiusIndex, level); err == nil && ok {
			radius = value
		}
	}
	// SpellInfo.cpp:560-563: CalcRadius folds SPELLMOD_RADIUS through the
	// caster's spell-mod owner after the per-level/max clamp.
	if modRadius != nil {
		radius = modRadius(radius)
	}
	dist := radius
	if target == implicitTargetDestDestRandom {
		dist *= rand.Float32()
	}
	if srv != nil && src != nil {
		nx, ny, nz := srv.movePositionToFirstCollision(src, dx, dy, dz, cOrientation, dist, destDirectionAngle(target))
		return nx, ny, nz, true
	}
	angle := destDirectionAngle(target) + cOrientation
	return dx + dist*float32(math.Cos(float64(angle))), dy + dist*float32(math.Sin(float64(angle))), dz, true
}

// pathSourceForDestTarget snapshots the unit a target-dest arm moves
// from (target->MovePositionToFirstCollision): a live player session
// or creature motion resolves its real snapshot; anything else (a
// gameobject anchor, an unregistered motion) gets a generic walker
// snapshot at the anchor so the raycast/ground legs still run.
func pathSourceForDestTarget(srv *Server, mapID, instanceID uint32, guid uint64, x, y, z float32) pathGeneratorSource {
	if srv == nil {
		return nil
	}
	if sess := srv.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return newPlayerPathSource(sess)
	}
	if m := srv.findCreatureMotion(mapID, instanceID, guid); m != nil {
		srv.motionMu.Lock()
		src := newCreaturePathSource(srv, m)
		srv.motionMu.Unlock()
		return src
	}
	return &pathSourceSnapshot{
		x: x, y: y, z: z, mapID: mapID, instanceID: instanceID, phaseMask: 1,
		walk: true, swim: true, unitSwim: true,
		collisionHeight: terrainDefaultCollisionHeight, combatReach: 1.5,
	}
}

// spellHasCasterDestTarget reports whether any active effect carries a
// caster-dest implicit target (SelectImplicitCasterDestTargets,
// Spell.cpp:1312).
func spellHasCasterDestTarget(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if isCasterDestTarget(eff.ImplicitTargetA) || isCasterDestTarget(eff.ImplicitTargetB) {
			return true
		}
	}
	return false
}

// spellHasDestFamilyTarget reports whether any active effect carries a
// target-dest or dest-dest implicit target.
func spellHasDestFamilyTarget(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if isTargetDestTarget(eff.ImplicitTargetA) || isTargetDestTarget(eff.ImplicitTargetB) ||
			isDestDestTarget(eff.ImplicitTargetA) || isDestDestTarget(eff.ImplicitTargetB) {
			return true
		}
	}
	return false
}

// sessionDestSnapshot is one effect's Spell::m_destTargets slot
// (Spell.cpp:630, 789) on the session path: the running destination as it
// stood after that effect's own A/B arms — a dest-family effect later in
// the list does NOT retroactively move an earlier effect's slot, and an
// effect with no dest arm inherits the running destination from earlier
// effects (or the packet destination). Indexed by effect position; Has is
// false for skipped (Effect == 0) effects and for effects before any dest
// was present (no packet dest and no dest arm yet).
type sessionDestSnapshot struct {
	Has     bool
	X, Y, Z float32
}

// sessionDestSnapshotAt returns one effect's m_destTargets slot (Spell.cpp:789):
// the stamped snapshot when the resolver stamped one for that effect, the
// zero snapshot otherwise. The effect-28 summon arms use it to spawn at the
// effect's destination (SpellEffects.cpp:2194-2405) instead of the caster.
func sessionDestSnapshotAt(snapshots []sessionDestSnapshot, effIndex int) sessionDestSnapshot {
	if effIndex >= 0 && effIndex < len(snapshots) {
		return snapshots[effIndex]
	}
	return sessionDestSnapshot{}
}

// sessionEffectDestTarget returns the SpellTargetData an effect's HIT arm
// must see: its own m_destTargets slot (Spell.cpp:5159), not the
// spell-final destination resolveImplicitSpellDestination returns. A stamped
// slot carries the slot; an unstamped slot with a final destination carries
// the caster position (the Spell.cpp:630 slot init — C++'s m_targets.HasDst
// gate passes at handle time, so the arm uses the slot, not the close
// point); with no destination at all the flag is cleared so the helper
// falls to its close-point leg, matching the current no-dest behavior.
func sessionEffectDestTarget(base protocol.SpellTargetData, cx, cy, cz float32, effIndex int, snapshots []sessionDestSnapshot) protocol.SpellTargetData {
	if effIndex >= 0 && effIndex < len(snapshots) && snapshots[effIndex].Has {
		base.Flags |= protocol.SpellTargetFlagDestLocation
		base.Destination = protocol.SpellTargetLocation{X: snapshots[effIndex].X, Y: snapshots[effIndex].Y, Z: snapshots[effIndex].Z}
		return base
	}
	if base.Flags&protocol.SpellTargetFlagDestLocation != 0 {
		base.Destination = protocol.SpellTargetLocation{X: cx, Y: cy, Z: cz}
		return base
	}
	base.Flags &^= protocol.SpellTargetFlagDestLocation
	return base
}

// areaArmTimeDestSnapshot is the running destination at the moment an
// area-category leg on (effIndex, slotIndex) runs in C++'s per-effect
// SelectSpellTargets loop (Spell.cpp:758-779): SelectImplicitAreaTargets
// reads m_targets.GetDstPos() at arm time (Spell.cpp:1275-1282), not the
// spell-final destination, so a dest arm in a later slot of the same
// effect or in a later effect must not recenter an already-selected area
// leg. The resolver's per-effect snapshots (Spell.cpp:789 AddDestTarget)
// carry the running destination after each effect: a B-slot leg's
// arm-time dest is its own effect's snapshot (the area arm never moves
// the dest), while an A-slot leg's is the nearest stamped snapshot
// before it — hasDst never resets in the resolver loop, so the nearest
// stamped snapshot is the latest dest state. With no earlier stamp the
// running dest is the InitExplicit seed (seeded) or unset.
func areaArmTimeDestSnapshot(snapshots []sessionDestSnapshot, seedX, seedY, seedZ float32, seeded bool, effIndex, slotIndex int) sessionDestSnapshot {
	if slotIndex == 1 {
		if effIndex >= 0 && effIndex < len(snapshots) && snapshots[effIndex].Has {
			return snapshots[effIndex]
		}
		return sessionDestSnapshot{}
	}
	for j := effIndex - 1; j >= 0; j-- {
		if j < len(snapshots) && snapshots[j].Has {
			return snapshots[j]
		}
	}
	if seeded {
		return sessionDestSnapshot{Has: true, X: seedX, Y: seedY, Z: seedZ}
	}
	return sessionDestSnapshot{}
}

// sessionPersistentAreaAuraTarget returns the SpellTargetData
// spawnPersistentAreaAura must see: the LAST effect-27's own slot
// (SpellEffects.cpp:1738 handles only the last one; Spell.cpp:5159 hands
// each effect its own slot). An unstamped last-27 slot with a final
// destination centers on the caster position (the Spell.cpp:630 slot init);
// with no destination at all the base passes through unchanged so the
// unit-wire fallback inside spawnPersistentAreaAura still runs.
func sessionPersistentAreaAuraTarget(base protocol.SpellTargetData, cx, cy, cz float32, spell wotlk.Spell, snapshots []sessionDestSnapshot) protocol.SpellTargetData {
	idx := -1
	for i, eff := range spell.Effects {
		if eff.Effect == spellEffectPersistentAreaAura {
			idx = i
		}
	}
	if idx < 0 {
		return base
	}
	return sessionEffectDestTarget(base, cx, cy, cz, idx, snapshots)
}

// resolveImplicitSpellDestination mirrors the destination half of
// Spell::SelectSpellTargets (Spell.cpp:758-794) for the target-dest and
// dest-dest families, the caster-dest family (SelectImplicitCasterDestTargets,
// Spell.cpp:1312), TARGET_DEST_CASTER_FISHING (39, Spell.cpp:1359), the 89
// traj destination, the 76/106 channel destinations, and
// TARGET_DEST_NEARBY_ENTRY (46, the DEST half of
// Spell::SelectImplicitNearbyTargets, Spell.cpp:1036): it starts from the
// client-supplied destination (falling back to the caster position, like
// CheckDst in Spell.cpp:6523) and applies the per-effect resolutions in
// effect order — target-dest replaces the destination with the
// unit-target-derived position (Spell.cpp:1433), dest-dest offsets the
// current destination (Spell.cpp:1464), 46 sets it to the nearest
// entry-matched object's position. The result is written back into target
// with the dest-location flag so the area-selection and persistent-area read
// sites consume it through their existing client-dest branches. It runs once
// at cast time; the dynamic-aura tick path reuses those read sites with an
// already resolved destination and must not re-apply the offsets. failReason
// is 0 on success and the SPELL_FAILED_* code the cast must report otherwise
// (BAD_IMPLICIT_TARGETS for a 46 arm with no object, NOT_HERE / TOO_SHALLOW
// for the fishing 39 arm).
func (s *session) resolveImplicitSpellDestination(ctx context.Context, spell wotlk.Spell, spellID uint32, target protocol.SpellTargetData) (protocol.SpellTargetData, bool) {
	resolved, _, failReason := s.resolveImplicitSpellDestinationWithSnapshots(ctx, spell, spellID, target, 0)
	return resolved, failReason == 0
}

// sessionInitExplicitSeed mirrors the destination seed of
// Spell::InitExplicitTargets (Spell.cpp:700-712): when the spell's explicit
// mask needs DEST_LOCATION and the packet carries no destination, m_targets
// dst is seeded from the ORIGINAL packet object target — not the adopted
// unit the gauntlet mirrors into the target slot (a selection/self fallback
// seeds the caster, while a mask-removed wire object still seeds its own
// position, since the seed reads the untouched targets parameter) — else
// from the caster. A corpse wire target has no Go model and an
// unresolvable object falls back to the caster, like the other anchor
// fallbacks. seeded is false when the mask needs no destination; callers
// apply the seed only when no packet destination was sent, since a packet
// destination beats the seed (Spell.cpp:702).
func (s *session) sessionInitExplicitSeed(ctx context.Context, spell wotlk.Spell, wireObjectGUID uint64) (float32, float32, float32, bool) {
	if s == nil || s.player == nil || s.server == nil || !spellExplicitDestLocationNeeded(spell) {
		return 0, 0, 0, false
	}
	if wireObjectGUID != 0 {
		if uint16(wireObjectGUID>>48) == 0xF110 {
			if st := s.server.gameObjectState(s.player.Map, s.player.InstanceID, wireObjectGUID); st != nil {
				return st.X, st.Y, st.Z, true
			}
			if gx, gy, gz, ok := s.server.gameObjectAnchorPosition(ctx, wireObjectGUID, s.player.Map, s.player.InstanceID); ok {
				return gx, gy, gz, true
			}
		} else if resolved, ok := s.getCombatTarget(ctx, wireObjectGUID); ok {
			return resolved.X, resolved.Y, resolved.Z, true
		}
	}
	return s.player.X, s.player.Y, s.player.Z, true
}

// resolveImplicitSpellDestinationWithSnapshots is resolveImplicitSpellDestination
// plus the per-effect m_destTargets slots (Spell.cpp:630, 789): snapshots[i]
// is the running destination after effect i's own A/B arms. The single-target
// return is unchanged; callers that hand a destination to a HIT arm use the
// slot, never the spell-final destination.
func (s *session) resolveImplicitSpellDestinationWithSnapshots(ctx context.Context, spell wotlk.Spell, spellID uint32, target protocol.SpellTargetData, wireObjectGUID uint64) (protocol.SpellTargetData, []sessionDestSnapshot, uint8) {
	if s == nil || s.player == nil || s.server == nil || (!spellHasDestFamilyTarget(spell) && !spellHasCasterDestTarget(spell) && !spellHasFishingDestTarget(spell) && !spellHasTrajTarget(spell) && !spellHasChannelDestTarget(spell) && !spellHasDestNearbyEntryTarget(spell)) {
		// No dest-family target: every slot stamps the packet destination
		// when one was sent (C++ AddDestTarget fires per effect while
		// HasDst holds). With no packet destination, a spell whose
		// explicit mask needs DEST_LOCATION still stamps the
		// InitExplicit seed (Spell.cpp:700-712, 789) — a summon or DynObj
		// effect before any dest arm centers on the seed, not the
		// caster position the unstamped fallback would give.
		snapshots := make([]sessionDestSnapshot, len(spell.Effects))
		// Spell::InitExplicitTargets (Spell.cpp:716): when the mask needs
		// no DEST_LOCATION the packet destination is removed, so it stamps
		// no slot here either — the slots stay unstamped and the returned
		// target drops the flag, matching m_targets after RemoveDst. The
		// GO packet mask (spellGoPacketTarget) and the HasDst gates of the
		// summon/knockback HIT arms (SpellEffects.cpp:4231/4552) read that
		// flag, so a surviving packet flag would misroute them; a kept
		// packet destination or an InitExplicit seed sets the flag and the
		// returned destination, like SetDst does. RemoveDst clears only the
		// mask, so the position field is left stale when the flag drops.
		dstKept := target.Flags&protocol.SpellTargetFlagDestLocation != 0 && spellExplicitDestLocationNeeded(spell)
		seedX, seedY, seedZ, seeded := float32(0), float32(0), float32(0), false
		if !dstKept {
			seedX, seedY, seedZ, seeded = s.sessionInitExplicitSeed(ctx, spell, wireObjectGUID)
		}
		if dstKept {
			for i := range snapshots {
				snapshots[i] = sessionDestSnapshot{Has: true, X: target.Destination.X, Y: target.Destination.Y, Z: target.Destination.Z}
			}
		} else if seeded {
			for i := range snapshots {
				snapshots[i] = sessionDestSnapshot{Has: true, X: seedX, Y: seedY, Z: seedZ}
			}
			target.Flags |= protocol.SpellTargetFlagDestLocation
			target.Destination = protocol.SpellTargetLocation{X: seedX, Y: seedY, Z: seedZ}
		} else {
			target.Flags &^= protocol.SpellTargetFlagDestLocation
		}
		// A kept packet dest keeps its transport association for the
		// UpdatePointers twins. The InitExplicit seed is SetDst(*unit)
		// (Spell.cpp:700-712), so it carries the seed unit's
		// GetTransGUID + trans offset, not just the xyz
		// sessionInitExplicitSeed returns: stamp it here so an
		// instant cast's delayed arrival re-derives the dest as the
		// vehicle/transport moves, like the cast-bar stamp in
		// spells.go. A dropped dest carries no association.
		if seeded && !dstKept {
			s.stampSeedDestTransport(&target, wireObjectGUID)
		} else if !dstKept {
			target.DestTransportGUID = 0
			target.DestTransportOffset = [3]float32{}
		}
		return s.finalizeSrcTarget(spell, target, target.Flags&protocol.SpellTargetFlagSourceLocation != 0), snapshots, 0
	}
	casterX, casterY, casterZ, casterO := s.castPosition(ctx)
	x, y, z := casterX, casterY, casterZ
	packetHasDst := target.Flags&protocol.SpellTargetFlagDestLocation != 0
	packetHasSrc := target.Flags&protocol.SpellTargetFlagSourceLocation != 0
	// Spell::InitExplicitTargets (Spell.cpp:716): when the mask needs no
	// DEST_LOCATION the packet destination is removed, so the running
	// destination starts at the caster and pre-arm slots stay unstamped —
	// a dest-dest/traj arm's CheckDst (Spell.cpp:6523) falls back to the
	// caster, not the dropped packet point. Dest arms below re-set HasDst
	// via SetDst, so post-arm slots are unaffected by the gate.
	packetHasDstKept := packetHasDst && spellExplicitDestLocationNeeded(spell)
	seedX, seedY, seedZ, seedApplied := float32(0), float32(0), float32(0), false
	if !packetHasDst {
		seedX, seedY, seedZ, seedApplied = s.sessionInitExplicitSeed(ctx, spell, wireObjectGUID)
	}
	if packetHasDstKept {
		x, y, z = target.Destination.X, target.Destination.Y, target.Destination.Z
	} else if seedApplied {
		// Spell::InitExplicitTargets (Spell.cpp:700-712): the running
		// destination starts at the seed, so a dest-dest arm that leaves
		// the destination unchanged (28/29/87/88) and every effect
		// before the first dest arm see the seed, not the caster.
		x, y, z = seedX, seedY, seedZ
		// SetDst(*unit) also seeds the transport GUID + offset
		// (SpellDestination(WorldObject), Spell.cpp:89-94): stamp it
		// so destOpKeep keeps the association for the delayed-arrival
		// re-derivation and destOpShift re-derives the offset from
		// it; a destOpReset arm still clears it below.
		s.stampSeedDestTransport(&target, wireObjectGUID)
	}
	var unitTarget combatTarget
	hasUnitTarget := false
	// Spell::InitExplicitTargets (Spell.cpp:668-678): a wire object target
	// whose type the spell's explicit mask does not need is removed before
	// the implicit arms run, so the 53/63/64-71/74/75 arm never anchors on
	// it — the fits-mask gate rides here as well as in the cast-completion
	// explicit block.
	if target.Flags&protocol.SpellTargetFlagUnitWireMask != 0 && target.UnitGUID != 0 && explicitWireTargetFitsMask(spell, target) {
		// A GO guid must never reach getCombatTarget: its DB leg matches
		// the low 24 bits against the creature table and would anchor the
		// destination on an unrelated creature — the same collision the
		// charge/teleport/leap-back arms already guard.
		if uint16(target.UnitGUID>>48) != 0xF110 {
			if resolved, ok := s.getCombatTarget(ctx, target.UnitGUID); ok {
				unitTarget, hasUnitTarget = resolved, true
			}
		}
	}
	// Spell::SelectImplicitTargetDestTargets (Spell.cpp:1433) anchors on
	// GetObjectTarget — any WorldObject, not just units — so a GO wire
	// target anchors the destination at the gameobject's position when the
	// spell's explicit mask takes gameobjects (C++ InitExplicitTargets,
	// Spell.cpp:668-678, drops a GO target otherwise). The position comes
	// from the GO anchor helper, never the creature DB leg; the live state
	// also carries the orientation the offset dest types need, while a
	// static row falls back to its DB orientation.
	if !hasUnitTarget && target.UnitGUID != 0 && uint16(target.UnitGUID>>48) == 0xF110 && spellExplicitObjectTargetMask(spell)&(targetFlagGameObject|targetFlagGameObjectItem) != 0 {
		if st := s.server.gameObjectState(s.player.Map, s.player.InstanceID, target.UnitGUID); st != nil {
			unitTarget, hasUnitTarget = combatTarget{GUID: target.UnitGUID, Map: s.player.Map, InstanceID: s.player.InstanceID, X: st.X, Y: st.Y, Z: st.Z, Orientation: st.Orientation}, true
		} else if gx, gy, gz, ok := s.server.gameObjectAnchorPosition(ctx, target.UnitGUID, s.player.Map, s.player.InstanceID); ok {
			var ori float64
			if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
				_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT orientation FROM gameobject WHERE guid = ?", uint32(target.UnitGUID&0xFFFFFF)).Scan(&ori)
			}
			unitTarget, hasUnitTarget = combatTarget{GUID: target.UnitGUID, Map: s.player.Map, InstanceID: s.player.InstanceID, X: gx, Y: gy, Z: gz, Orientation: float32(ori)}, true
		}
	}
	snapshots := make([]sessionDestSnapshot, len(spell.Effects))
	hasDst := packetHasDstKept || seedApplied
	// destOp tracks what the implicit dest arms did to the packet dest, so
	// the transport offset stays valid: keep (no arm moved the dest), reset
	// (a SetDst arm replaced it with a world position, Spell.cpp:1430/1461
	// — the transport association dies with the packet dest), shift (a ModDst
	// arm moved the running dest, Spell.cpp:1497/1705 — the association
	// survives with the offset re-derived from the final world position).
	const (
		destOpKeep = iota
		destOpReset
		destOpShift
	)
	destOp := destOpKeep
	// seenSrcCaster tracks whether a TARGET_SRC_CASTER (22) arm has
	// already run at an earlier (effect, slot) in SelectSpellTargets
	// order (Spell.cpp:758-779: effects in index order, TargetA
	// before TargetB): the 22 arm re-sets m_src to the live caster
	// (Spell.cpp:930-936), so a traj arm after it reads the live
	// caster, while a traj arm before it reads the pre-22 src (packet
	// src else the Read/prepare-time seed, Spell.cpp:1635).
	seenSrcCaster := false
	for effIndex, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for slotIndex, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if targetType == 22 {
				seenSrcCaster = true
			}
			switch {
			case isCasterDestTarget(targetType):
				// Spell::SelectImplicitCasterDestTargets (Spell.cpp:1312-1424):
				// caster-dest implicit targets (18/32/41-44/47-50/55/72/73)
				// set the spell destination from the caster-relative position
				// on every cast — C++ m_targets.SetDst at the end of the
				// function, not just for totem summons (the totem path in
				// totems.go predates this general resolution). The
				// destination starts from the caster's position
				// (dest(*m_caster), Spell.cpp:1314), ignoring any
				// client-supplied dest; like the other families, later
				// effects overwrite earlier ones. The script
				// DestinationTargetSelect handlers are the documented
				// no-bridge leg (no ScriptMgr model).
				combatReach := s.player.CombatReach
				if combatReach <= 0 {
					combatReach = 1.5
				}
				// SpellInfo.cpp:551-574: CalcRadius(m_caster) folds SPELLMOD_RADIUS
				// through the player's spell-mod owner; resolveTargetDestPosition
				// stays unfolded (C++ passes nullptr).
				modRadius := func(r float32) float32 {
					return float32(s.applySpellModFloat(spell, spellModRadius, float64(r)))
				}
				x, y, z = resolveCasterDestPosition(s.server, newPlayerPathSource(s), s.server.Data, targetType, eff.RadiusIndex, uint32(s.player.Level), casterX, casterY, casterZ, casterO, combatReach, modRadius)
				hasDst = true
				destOp = destOpReset
				// SpellScript OnDestinationTargetSelect RelocateOffset
				// legs (spell_quest.cpp): 55368 Summon Stefan and 59303
				// Summon Frost Wyrm raise the EFFECT_0
				// TARGET_DEST_CASTER_BACK destination 20 yards, and
				// 12601 Second Chances raises the EFFECT_0
				// TARGET_DEST_CASTER destination 2.5 yards — the script
				// handler rewrites m_targets dst, so the running
				// destination (and this effect's snapshot) carries the
				// offset like the C++ RelocateOffset. The effect-28
				// summon arms pass their slot through handleSummonPet
				// (sessionDestSnapshotAt) so the spawn lands at the
				// destination; the oculus call-drake leg below
				// (oculus.cpp:424-428) has the same shape:
				// 49345/49461/49462 raise the EFFECT_0
				// TARGET_DEST_CASTER_FRONT destination 12 yards.
				if effIndex == 0 {
					switch {
					case (spellID == 55368 || spellID == 59303) && targetType == implicitTargetDestCasterBack:
						z += 20
					case spellID == 12601 && targetType == implicitTargetDestCaster:
						z += 2.5
					case (spellID == 49345 || spellID == 49461 || spellID == 49462) && targetType == implicitTargetDestCasterFront:
						z += 12
					case spellID == 48681 && targetType == implicitTargetDestCasterSummon:
						// spell_q12308_escape_from_silverbrook_summon_worgen::ModDest
						// (spell_quest.cpp:2283-2290): the EFFECT_0
						// TARGET_DEST_CASTER_SUMMON destination moves to the
						// caster's near position at CalcRadius, angle
						// frand(0.75, 1.25) * pi — MovePosition adds the
						// caster orientation inside MovePosition (Object.cpp:3340,
						// movePosition terrain.go: ground/floor nearer-pick, >6 step-back).
						// Distinct from the 48682 dummy leg (a5affd0d),
						// which casts this spell; this is the spell's own
						// destination leg.
						dist := float32(0)
						if s.server.Data != nil {
							if value, ok, err := s.server.Data.SpellRadius(eff.RadiusIndex, uint32(s.player.Level)); err == nil && ok {
								dist = value
							}
						}
						dist = modRadius(dist)
						angle := (0.75 + rand.Float32()*0.5) * float32(math.Pi)
						src := newPlayerPathSource(s)
						x, y, z = s.server.movePosition(s.player.Map, s.player.X, s.player.Y, s.player.Z, s.player.Orientation, dist, angle, src.pathCollisionHeight(), src.pathHoverOffset())
					}
				}
			case targetType == implicitTargetDestCasterFishing:
				// Spell::SelectImplicitCasterDestTargets (Spell.cpp:1359-1389):
				// TARGET_DEST_CASTER_FISHING (39) — the bobber point resolves
				// server-side, overwriting any client-supplied destination
				// (the pre-strip client-dest gate). The liquid-level arms
				// fail the cast (Spell.cpp:1367-1382): NOT_HERE with no
				// water at the point, TOO_SHALLOW under 0.75 of water.
				var failReason uint8
				x, y, z, failReason = s.fishingDestPoint(spell)
				if failReason != 0 {
					return target, nil, failReason
				}
				hasDst = true
				destOp = destOpReset
			case isTargetDestTarget(targetType):
				// C++ asserts a non-null object target here; without a
				// resolvable unit target Go keeps the current destination.
				if !hasUnitTarget {
					continue
				}
				x, y, z = resolveTargetDestPosition(s.server, pathSourceForDestTarget(s.server, unitTarget.Map, unitTarget.InstanceID, unitTarget.GUID, unitTarget.X, unitTarget.Y, unitTarget.Z), s.server.Data, targetType, eff.RadiusIndex, unitTarget.X, unitTarget.Y, unitTarget.Z, unitTarget.Orientation)
				hasDst = true
				destOp = destOpReset
			case isDestDestTarget(targetType):
				// Spell::SelectImplicitDestDestTargets (Spell.cpp:1464):
				// CheckDst runs before the switch, so the arm sets HasDst
				// even for the unchanged 28/29/87/88 legs (ModDst runs only
				// for the offset legs) — this effect's slot and every later
				// effect's slot stamp the CheckDst caster position when
				// nothing else set one.
				hasDst = true
				// SpellInfo.cpp:551-574: CalcRadius(m_caster) folds SPELLMOD_RADIUS
				// through the player's spell-mod owner.
				modRadius := func(r float32) float32 {
					return float32(s.applySpellModFloat(spell, spellModRadius, float64(r)))
				}
				nx, ny, nz, changed := resolveDestDestPosition(s.server, newPlayerPathSource(s), s.server.Data, targetType, eff.RadiusIndex, uint32(s.player.Level), x, y, z, s.player.Orientation, modRadius)
				if changed {
					x, y, z = nx, ny, nz
					destOp = destOpShift
				}
			case targetType == implicitTargetDestTraj:
				// Spell::SelectImplicitTrajTargets (Spell.cpp:1626):
				// shorten the destination to the first missile-body
				// collision along the ballistic trajectory. The TRAJ
				// dispatch runs CheckDst first (Spell.cpp:918-923), so
				// the arm stamps a destination even when it shortens
				// nothing — and even when HasTraj is false, as on the
				// triggered funnel where the wire carries no speed
				// (Spell.h:198, m_speed != 0). The running destination
				// is already the caster position when nothing else set
				// one, so stamping it here is exactly CheckDst, not a
				// new destination; without it a traj-only effect left
				// its slot unstamped and the final flag cleared, while
				// C++ hands the HIT arms the caster position. When a
				// 22 arm already ran, m_src is the live caster
				// at selection time, so the stamped packet/Read src
				// must not feed the arm: pass a copy with both src
				// legs cleared and let the arm fall through to the
				// live caster position.
				hasDst = true
				trajTarget := target
				if seenSrcCaster {
					trajTarget.Flags &^= protocol.SpellTargetFlagSourceLocation
					trajTarget.HasReadSrc = false
				}
				if nx, ny, nz, changed := s.resolveTrajDestination(ctx, spell, eff, trajTarget, x, y, z); changed {
					x, y, z = nx, ny, nz
					destOp = destOpShift
				}
			case targetType == implicitTargetDestChannelTarget || targetType == implicitTargetDestChannelCaster:
				// Spell::SelectImplicitChannelTargets (Spell.cpp:980-1032):
				// resolve the destination from the live channel. The
				// client-cast path breaks any prior channel at cast start
				// (mirroring C++ SetCurrentCastSpell in Spell::prepare, which
				// runs before SelectSpellTargets in _cast), so the C++ null
				// gate means nothing resolves here in practice.
				if nx, ny, nz, ok := s.channelDestForSpell(ctx, spell); ok {
					x, y, z = nx, ny, nz
					hasDst = true
					destOp = destOpReset
				}
			case targetType == implicitTargetDestNearbyEntry:
				// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036):
				// TARGET_DEST_NEARBY_ENTRY (46) — the destination becomes the
				// nearest entry-matched object's position; no match fails the
				// cast (Spell.cpp:1111), and without conditions for this
				// effect a RequiresSpellFocus spell uses the focus
				// object's position. The scan is per effect
				// (Spell.cpp:1066), so a later effect's 46 arm re-scans
				// with its own conditions and overwrites the destination.
				// A B-slot 46 behind a NEARBY/CONE/AREA A slot never selects
				// (Spell.cpp:866-900 processed-slot rule) and must not fail
				// the cast here.
				if slotIndex == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
					continue
				}
				if nx, ny, nz, ok := s.spellEntryNearbyDestPosition(ctx, spell, spellID, effIndex); ok {
					x, y, z = nx, ny, nz
					hasDst = true
					destOp = destOpReset
				} else {
					return target, nil, spellFailedBadImplicitTargets
				}
			}
		}
		if hasDst {
			snapshots[effIndex] = sessionDestSnapshot{Has: true, X: x, Y: y, Z: z}
		}
	}
	// The returned flag is m_targets.HasDst after selection, not "a
	// dest-family spell ran": with no kept packet destination, no seed,
	// and no arm setting it (target-dest with no resolvable object,
	// traj with no shortening, channel with no live channel), C++
	// leaves the mask clear — the GO packet carries no destination, the
	// channeled BAD_IMPLICIT_TARGETS check (Spell.cpp:794) sees !HasDst,
	// and the summon/knockback HIT arms (SpellEffects.cpp:4231/4552)
	// take their !HasDst legs (close point / no knockback) instead of
	// the slot's caster position. RemoveDst clears only the mask, so
	// the position field is left stale when the flag drops; every
	// consumer gates on the flag.
	if hasDst {
		target.Flags |= protocol.SpellTargetFlagDestLocation
		target.Destination = protocol.SpellTargetLocation{X: x, Y: y, Z: z}
	} else {
		target.Flags &^= protocol.SpellTargetFlagDestLocation
		// No dest at all drops the transport association with the flag.
		destOp = destOpReset
	}
	// Apply the transport-offset consequence of the arms above: a SetDst
	// arm replaced the packet dest with a world position (no transport
	// association survives), a ModDst arm shifted the running dest (the
	// association survives with the offset re-derived from the final world
	// position at the transport's current position, SpellDestination::Relocate,
	// Spell.cpp:94-100). A transport that no longer resolves drops the
	// association, leaving the final world dest fixed.
	switch destOp {
	case destOpReset:
		target.DestTransportGUID = 0
		target.DestTransportOffset = [3]float32{}
	case destOpShift:
		// The dest transport GUID is a GetTransGUID value
		// (Spell.cpp:150/:167 seed it from the caster), so it may
		// name a vehicle base, not only an MO transport; resolving
		// only MO spawns dropped the association for a dest set
		// from a vehicle seat.
		if baseX, baseY, baseZ, baseO, ok := s.server.transportBasePosition(s.player.Map, s.player.InstanceID, target.DestTransportGUID); ok {
			ox, oy, oz, _ := CalculatePassengerOffset(baseX, baseY, baseZ, baseO, x, y, z, 0)
			target.DestTransportOffset = [3]float32{ox, oy, oz}
		} else {
			target.DestTransportGUID = 0
			target.DestTransportOffset = [3]float32{}
		}
	}
	return s.finalizeSrcTarget(spell, target, packetHasSrc), snapshots, 0
}

// finalizeSessionSrcTarget mirrors the SOURCE_LOCATION half of
// Spell::InitExplicitTargets (Spell.cpp:720-727) plus the implicit
// TARGET_SRC_CASTER arm (Spell.cpp:930-936) for a resolver-returned or
// GO-packet target: the final HasSrc is the mask need OR the 22 arm. A
// packet source survives only when the mask needs it — RemoveSrc clears
// the flag otherwise, and the position field is left stale when the flag
// drops, as with the destination. A needed-but-absent source is set to
// the caster (InitExplicit SetSrc), and the 22 arm always re-sets the
// source to the caster, overwriting a kept packet source. The traj arms
// do NOT take this gate: they read the source position unconditionally
// (Spell.cpp:1635 GetSrcPos, no HasSrc check) and CheckSrc is dead code
// (zero call sites), so a dropped packet source still seeds the
// trajectory — unlike the destination, where CheckDst (Spell.cpp:6523)
// resets the running destination to the caster before the dest-dest and
// traj arms run.
func finalizeSessionSrcTarget(spell wotlk.Spell, target protocol.SpellTargetData, packetHasSrc bool, casterX, casterY, casterZ float32) protocol.SpellTargetData {
	if spellHasImplicitSrcCasterTarget(spell) {
		target.Flags |= protocol.SpellTargetFlagSourceLocation
		target.Source = protocol.SpellTargetLocation{X: casterX, Y: casterY, Z: casterZ}
		// The 22 arm replaces the packet src with the caster position
		// (SetSrc, Spell.cpp:930-936): the packet src's transport
		// association dies with it, so a later UpdatePointers twin
		// must not re-derive the caster src from the packet offset.
		// SetSrc(*caster) re-seeds the caster's own GetTransGUID +
		// offset in its place — the session wrapper finalizeSrcTarget
		// stamps that leg; this free function has no caster state and
		// only clears the packet association.
		target.SrcTransportGUID = 0
		target.SrcTransportOffset = [3]float32{}
		return target
	}
	if spellExplicitSourceLocationNeeded(spell) {
		target.Flags |= protocol.SpellTargetFlagSourceLocation
		if !packetHasSrc {
			target.Source = protocol.SpellTargetLocation{X: casterX, Y: casterY, Z: casterZ}
		}
		return target
	}
	target.Flags &^= protocol.SpellTargetFlagSourceLocation
	return target
}

// finalizeSrcTarget is finalizeSessionSrcTarget plus the transport
// leg of SetSrc(*caster): SpellDestination(WorldObject)
// (Spell.cpp:89-94) seeds GetTransGUID + the trans offset beside the
// position, so the UpdatePointers twins re-derive the src as the
// vehicle/transport moves. Both SetSrc sites take it — the implicit
// TARGET_SRC_CASTER arm (Spell.cpp:930-936, always, overwriting a
// kept packet src and any prepare-time stamp) and the InitExplicit
// seed (Spell.cpp:724-727, only when the packet carried no src; a
// cast-bar stamp already set the flag and the association at prepare
// and must not be re-seeded live). playerTransGUID is GetTransGUID
// (vehicle base first, transports.go); the offset is the movement-info
// transport offset the stamp carries.
func (s *session) finalizeSrcTarget(spell wotlk.Spell, target protocol.SpellTargetData, packetHasSrc bool) protocol.SpellTargetData {
	out := finalizeSessionSrcTarget(spell, target, packetHasSrc, s.player.X, s.player.Y, s.player.Z)
	if spellHasImplicitSrcCasterTarget(spell) || (spellExplicitSourceLocationNeeded(spell) && !packetHasSrc) {
		out.SrcTransportGUID = playerTransGUID(s.player)
		out.SrcTransportOffset = [3]float32{s.player.TransportX, s.player.TransportY, s.player.TransportZ}
	}
	return out
}

// stampSeedDestTransport stamps the InitExplicit SetDst transport leg
// (seedDestTransport, spells.go) for an instant-cast seed, skipping a
// gameobject wire target: sessionInitExplicitSeed seeds a resolved
// GO's position, but seedDestTransport falls back to the caster for a
// GO, which would attach the GO point to the caster's vehicle/
// transport and move it at delayed arrival. C++ seeds the GO's own
// GetTransGUID + transport offset (Spell.cpp:89-94,
// Object.cpp:3640-3646): a transport-passenger GO tracks its
// transport, any other GO keeps a fixed world point.
func (s *session) stampSeedDestTransport(target *protocol.SpellTargetData, wireObjectGUID uint64) {
	if wireObjectGUID != 0 && uint16(wireObjectGUID>>48) == 0xF110 {
		target.DestTransportGUID = 0
		target.DestTransportOffset = [3]float32{}
		if s != nil && s.server != nil {
			s.server.transportMu.Lock()
			for _, transport := range s.server.transports {
				for _, passenger := range transport.passengerObjects() {
					if gameObjectGUID(passenger.GUID, passenger.Entry) == wireObjectGUID {
						target.DestTransportGUID = passenger.TransportGUID
						target.DestTransportOffset = [3]float32{passenger.TransportX, passenger.TransportY, passenger.TransportZ}
					}
				}
			}
			s.server.transportMu.Unlock()
		}
		return
	}
	s.seedDestTransport(target, wireObjectGUID)
}

// startSrcTarget mirrors ONLY the SOURCE_LOCATION half of
// Spell::InitExplicitTargets (Spell.cpp:720-727) for an SMSG_SPELL_START
// build: SendSpellStart runs inside Spell::prepare (Spell.cpp:3194),
// after InitExplicitTargets (Spell.cpp:3039) but before SelectSpellTargets,
// so the implicit TARGET_SRC_CASTER arm (Spell.cpp:930-936) has NOT run
// yet and must not be applied here — unlike finalizeSessionSrcTarget,
// which serves the post-selection GO packet. A packet source survives
// only when the explicit mask needs SOURCE_LOCATION (RemoveSrc clears
// the flag otherwise, leaving the position field stale); a needed-but-
// absent source is set to the caster (InitExplicit SetSrc). The returned
// copy leaves the caller's target untouched, so the finish/queue/traj
// flows keep the raw packet target.
func startSrcTarget(spell wotlk.Spell, target protocol.SpellTargetData, packetHasSrc bool, casterX, casterY, casterZ float32) protocol.SpellTargetData {
	if spellExplicitSourceLocationNeeded(spell) {
		target.Flags |= protocol.SpellTargetFlagSourceLocation
		if !packetHasSrc {
			target.Source = protocol.SpellTargetLocation{X: casterX, Y: casterY, Z: casterZ}
		}
		return target
	}
	target.Flags &^= protocol.SpellTargetFlagSourceLocation
	return target
}

// startDestTarget mirrors ONLY the DEST_LOCATION half of
// Spell::InitExplicitTargets (Spell.cpp:700-716) for an SMSG_SPELL_START
// build: SendSpellStart runs inside Spell::prepare (Spell.cpp:3194),
// after InitExplicitTargets (Spell.cpp:3039) but before SelectSpellTargets,
// so no implicit dest arm has run yet and the dest-dest/traj arms must not
// be applied here — unlike the resolver, which folds them into the running
// destination. A packet destination survives only when the explicit mask
// needs DEST_LOCATION (RemoveDst clears the flag otherwise, leaving the
// position field stale); a needed-but-absent destination is seeded from
// the ORIGINAL packet object target (wireObjectGUID, captured at packet
// parse before the gauntlet rewrites target) else the caster (InitExplicit
// SetDst). The packet flag itself is the parse-time flag: the gauntlet may
// rewrite target.Flags wholesale before START, so callers pass the captured
// packetHasDst, never the live flag. The returned copy leaves the caller's
// target untouched, so the finish/queue/traj flows keep the raw packet
// target.
func (s *session) startDestTarget(ctx context.Context, spell wotlk.Spell, target protocol.SpellTargetData, packetHasDst bool, wireObjectGUID uint64) protocol.SpellTargetData {
	if !spellExplicitDestLocationNeeded(spell) {
		target.Flags &^= protocol.SpellTargetFlagDestLocation
		return target
	}
	target.Flags |= protocol.SpellTargetFlagDestLocation
	if !packetHasDst {
		if x, y, z, ok := s.sessionInitExplicitSeed(ctx, spell, wireObjectGUID); ok {
			target.Destination = protocol.SpellTargetLocation{X: x, Y: y, Z: z}
		}
	}
	return target
}
