package world

import (
	"context"
	"math"
	"math/rand"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// spellHasCreatureDestTarget reports whether any active effect carries a
// dest-family implicit target that the creature path resolves: the
// caster-dest family (SelectImplicitCasterDestTargets, Spell.cpp:1312-1424),
// the target-dest family (SelectImplicitTargetDestTargets, 1433-1462), the
// dest-dest family (SelectImplicitDestDestTargets, 1464-1499), and the traj
// target (SelectImplicitTrajTargets, 1626 — seed only, see below), and the
// channel destinations (SelectImplicitChannelTargets, Spell.cpp:980-1032).
func spellHasCreatureDestTarget(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if isCasterDestTarget(eff.ImplicitTargetA) || isCasterDestTarget(eff.ImplicitTargetB) ||
			isTargetDestTarget(eff.ImplicitTargetA) || isTargetDestTarget(eff.ImplicitTargetB) ||
			isDestDestTarget(eff.ImplicitTargetA) || isDestDestTarget(eff.ImplicitTargetB) ||
			eff.ImplicitTargetA == implicitTargetDestTraj || eff.ImplicitTargetB == implicitTargetDestTraj ||
			eff.ImplicitTargetA == implicitTargetDestChannelTarget || eff.ImplicitTargetB == implicitTargetDestChannelTarget ||
			eff.ImplicitTargetA == implicitTargetDestChannelCaster || eff.ImplicitTargetB == implicitTargetDestChannelCaster ||
			eff.ImplicitTargetA == implicitTargetDestNearbyEntry || (eff.ImplicitTargetB == implicitTargetDestNearbyEntry && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB)) {
			return true
		}
	}
	return false
}

// resolveCreatureSpellDestination mirrors the dest-family arms of
// Spell::SelectEffectImplicitTargets (Spell.cpp:900-975) for a creature
// caster, anchored on the motion instead of the session: the caster-dest
// arms resolve from the motion's position and orientation, the target-dest
// arms from the explicit unit target's position, and the dest-dest arms
// offset the running destination. Creature casts carry no client
// destination, so the seed is the motion position — the CheckDst fallback
// (Spell.cpp:6523) that C++ applies before the traj and dest-dest arms
// (Spell.cpp:920, 1470), and SendSpellGo writes m_targets into the packet
// (Spell.cpp:4338), so the resolved destination rides the GO packet the
// same way.
//
// Later effects overwrite earlier ones and each effect's A arm runs before
// its B arm, matching the player path and the C++ per-effect order.
// ok is false when the spell carries no bridgeable dest-family target and
// its explicit mask needs no DEST_LOCATION; a no-dest-family spell whose
// mask needs DEST_LOCATION returns the InitExplicit seed below.
// destFailed is true when a 46 arm found no match.
//
// TARGET_DEST_TRAJ (89) runs through the shared Server trajectory core
// when the caller supplies one (resolveCreatureSpellDestinationWithTraj):
// SelectImplicitTrajTargets early-returns on m_speed == 0 (Spell.h:198,
// HasTraj), and creature AI casts never set a trajectory (Unit::CastSpell
// builds default targets), so the twin/inline wrapper passes zero and
// keeps the seed-only behavior; only client pet casts carry speed and
// elevation. Documented no-bridge: TARGET_DEST_CASTER_FISHING (39,
// player bobber model). The 76/106 channel destinations resolve against
// the motion's channel state (creatureChannelDest, stamped by the
// twin/inline/pet cast paths at channel start); without a live channel
// the arm leaves the running destination, as C++'s null-channel return
// does, and a channel-only spell with no live channel keeps the
// pre-change no-dest result (see the end-gate below).
//
// TARGET_DEST_NEARBY_ENTRY (46) resolves per effect through
// creatureEntryNearbyDestPosition below: each effect scans with its own
// ImplicitTargetConditions list (Spell.cpp:1066) and a no-match on any
// 46 arm fails the cast (Spell.cpp:1111, SendCastResult
// SPELL_FAILED_BAD_IMPLICIT_TARGETS plus finish(false)), reported via
// the destFailed return so call sites abort before the GO packet — not
// the seed-dest fallback the target-dest arms use without a resolvable
// unit target.
// creatureDestTraj carries the trajectory input for one creature cast:
// the client packet's speed/elevation (SpellCastTargets m_speed /
// m_elevation), an optional client source location, and an optional
// destination seed. The seed defaults to the caster position (CheckDst,
// Spell.cpp:6523); a client pet cast seeds it from the client destination
// instead, since C++ InitExplicitTargets installs the client destination
// before the implicit arms run — but only when the spell's explicit mask
// needs DEST_LOCATION (Spell.cpp:716 RemoveDst drops it otherwise, and
// the resolver gates the seed on spellExplicitDestLocationNeeded).
type creatureDestTraj struct {
	Speed, Elevation    float32
	HasSrc              bool
	SrcX, SrcY, SrcZ    float32
	HasSeed             bool
	SeedX, SeedY, SeedZ float32
	// HasSeedTarget/SeedTargetGUID pin the InitExplicit seed anchor to
	// the pre-redirect object target: InitExplicitTargets (Spell.cpp:700-712)
	// runs at prepare time, before SelectExplicitTargets redirects the unit
	// target (Spell.cpp:724-757), so the seed reads the ORIGINAL target
	// while the target-dest arms anchor on the redirected one. Redirect
	// re-resolution call sites set these; all other callers leave them zero
	// and the seed anchors on targetGUID as before.
	HasSeedTarget  bool
	SeedTargetGUID uint64
}

// creatureDestSnapshot is one effect's Spell::m_destTargets slot
// (Spell.cpp:630, 789): the running destination as it stood after that
// effect's own A/B arms — a dest-family effect later in the list does NOT
// retroactively move an earlier effect's slot, and an effect with no dest
// arm inherits the running destination from earlier effects (or the
// explicit client destination on the pet path, via the traj seed).
// Indexed by effect position; Has is false for skipped (Effect == 0)
// effects and for effects before any dest arm ran.
type creatureDestSnapshot struct {
	Has     bool
	X, Y, Z float32
}

// creatureAreaArmTimeDestSnapshot is the creature-path twin of
// areaArmTimeDestSnapshot (target_dest_targets.go): the running
// destination at the moment an area-category leg on (effIndex, slotIndex)
// runs in C++'s per-effect SelectSpellTargets loop (Spell.cpp:758-779) —
// SelectImplicitAreaTargets reads m_targets.GetDstPos() at arm time
// (Spell.cpp:1275-1282), not the spell-final destination, so a dest arm
// in a later slot of the same effect or in a later effect must not
// recenter an already-selected area leg. A B-slot leg's arm-time dest is
// its own effect's snapshot (the area arm never moves the dest), while
// an A-slot leg's is the nearest stamped snapshot before it — hasDst
// never resets in the resolver loop, so the nearest stamped snapshot is
// the latest dest state. With no earlier stamp the running dest is the
// InitExplicit seed (seeded) or unset.
func creatureAreaArmTimeDestSnapshot(snapshots []creatureDestSnapshot, seedX, seedY, seedZ float32, seeded bool, effIndex, slotIndex int) creatureDestSnapshot {
	if slotIndex == 1 {
		if effIndex >= 0 && effIndex < len(snapshots) && snapshots[effIndex].Has {
			return snapshots[effIndex]
		}
		return creatureDestSnapshot{}
	}
	for j := effIndex - 1; j >= 0; j-- {
		if j < len(snapshots) && snapshots[j].Has {
			return snapshots[j]
		}
	}
	if seeded {
		return creatureDestSnapshot{Has: true, X: seedX, Y: seedY, Z: seedZ}
	}
	return creatureDestSnapshot{}
}

// creatureInitExplicitSeed is the creature-path twin of
// sessionInitExplicitSeed: the InitExplicit seed (Spell.cpp:700-712) for
// a spell whose explicit mask needs DEST_LOCATION — the explicit object
// target's position (creatureDestAnchor), else the caster position. It
// feeds only the arm-time fallback above: when the mask needs a dest,
// the resolver stamps every pre-dest-arm slot with this seed anyway, so
// the fallback fires only when the snapshots carry no stamp at all
// (nil snapshots from the resolver's early return, or a mask that needs
// no dest) — the seed anchor (pre- vs post-redirect target) is
// unobservable there.
func (s *Server) creatureInitExplicitSeed(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64) (float32, float32, float32, bool) {
	if s == nil || m == nil || !spellExplicitDestLocationNeeded(spell) {
		return 0, 0, 0, false
	}
	if x, y, z, _, ok := s.creatureDestAnchor(ctx, m, targetGUID); ok {
		return x, y, z, true
	}
	return m.X, m.Y, m.Z, true
}

// creatureAreaLegCenters maps each DEST leg's effect to its arm-time
// destination for the per-leg creature helpers (entry 8, GO 52), the
// creature twin of the session clientAreaLegCenters closure: a present
// entry centers that leg, a present-but-unstamped entry leaves it on
// the caster default, and a missing entry keeps the spell-final dest
// (the helper's nil-center behavior).
func creatureAreaLegCenters(spell wotlk.Spell, snapshots []creatureDestSnapshot, seedX, seedY, seedZ float32, seeded bool, isLeg func(uint32) bool, isDest func(uint32) bool) map[int]creatureDestSnapshot {
	centers := make(map[int]creatureDestSnapshot)
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		var legTarget uint32
		var legSlot int
		switch {
		case isLeg(eff.ImplicitTargetA):
			legTarget, legSlot = eff.ImplicitTargetA, 0
		case isLeg(eff.ImplicitTargetB) && !implicitTargetBlocksSecondSlot(eff.ImplicitTargetA):
			legTarget, legSlot = eff.ImplicitTargetB, 1
		default:
			continue
		}
		if isDest(legTarget) {
			centers[i] = creatureAreaArmTimeDestSnapshot(snapshots, seedX, seedY, seedZ, seeded, i, legSlot)
		}
	}
	return centers
}

// creatureFirstDestAreaCenter returns the arm-time destination of the
// first DEST-centered leg of a single-center creature sweep (enemy 16,
// friendly 31/34), the creature twin of the session
// clientFirstAreaLegTarget's dest-first search. found is false when the
// spell carries no such leg, in which case the caller keeps the
// spell-final destination (the previous behavior); when found but the
// arm-time snapshot is unstamped, has is false and the caller passes
// hasDest=false so the sweep centers on the caster, not the final dest.
func creatureFirstDestAreaCenter(spell wotlk.Spell, snapshots []creatureDestSnapshot, seedX, seedY, seedZ float32, seeded bool, isLeg func(uint32) bool, isDest func(uint32) bool) (float32, float32, float32, bool, bool) {
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		for slot, targetType := range []uint32{eff.ImplicitTargetA, eff.ImplicitTargetB} {
			if slot == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
				continue
			}
			if !isLeg(targetType) || !isDest(targetType) {
				continue
			}
			arm := creatureAreaArmTimeDestSnapshot(snapshots, seedX, seedY, seedZ, seeded, i, slot)
			return arm.X, arm.Y, arm.Z, arm.Has, true
		}
	}
	return 0, 0, 0, false, false
}

// persistentAreaAuraDest returns the m_destTargets slot of the LAST
// effect-27 in the spell (Spell::EffectPersistentAA, SpellEffects.cpp:1738,
// handles only the last one; Spell::HandleEffects, Spell.cpp:5159, hands
// each effect its own slot). Has is false when the slot carries no
// destination, and the caller falls back to the caster position — the
// slot's Spell.cpp:630 caster init.
func persistentAreaAuraDest(spell wotlk.Spell, snapshots []creatureDestSnapshot) (bool, float32, float32, float32) {
	idx := -1
	for i, eff := range spell.Effects {
		if eff.Effect == spellEffectPersistentAreaAura {
			idx = i
		}
	}
	if idx < 0 || idx >= len(snapshots) || !snapshots[idx].Has {
		return false, 0, 0, 0
	}
	snap := snapshots[idx]
	return true, snap.X, snap.Y, snap.Z
}

// creatureEffectDestTarget returns the SpellTargetData an effect's HIT arm
// must see: its own m_destTargets slot (Spell.cpp:5159), not the spell-final
// destination stamped into spellTarget. It mirrors sessionEffectDestTarget
// on the session path: a stamped slot carries the slot; an unstamped slot
// with a final destination carries the caster position (the Spell.cpp:630
// slot init); with no destination at all the flag is cleared so the helper
// falls to its caster-position leg.
func creatureEffectDestTarget(base protocol.SpellTargetData, m *creatureMotion, effIndex int, snapshots []creatureDestSnapshot) protocol.SpellTargetData {
	if effIndex >= 0 && effIndex < len(snapshots) && snapshots[effIndex].Has {
		base.Flags |= protocol.SpellTargetFlagDestLocation
		base.Destination = protocol.SpellTargetLocation{X: snapshots[effIndex].X, Y: snapshots[effIndex].Y, Z: snapshots[effIndex].Z}
		return base
	}
	if base.Flags&protocol.SpellTargetFlagDestLocation != 0 {
		base.Destination = protocol.SpellTargetLocation{X: m.X, Y: m.Y, Z: m.Z}
		return base
	}
	base.Flags &^= protocol.SpellTargetFlagDestLocation
	return base
}

// creatureDestAnchor resolves the SelectImplicitTargetDestTargets anchor
// (Spell.cpp:1433-1436) for one object guid: a unit via the threat-position
// lookup, else a gameobject via the live state or the static DB row plus
// its orientation (mirroring the player leg); an unresolvable guid keeps
// the seed fallback the target-dest arm documents. The target-dest arms
// and the InitExplicit seed share this anchor except on redirect
// re-resolution, where the seed takes the pre-redirect guid's anchor.
func (s *Server) creatureDestAnchor(ctx context.Context, m *creatureMotion, guid uint64) (float32, float32, float32, float32, bool) {
	if guid == 0 {
		return 0, 0, 0, 0, false
	}
	if ux, uy, uz, _, _, found := s.aiThreatUnitPos(m, guid, nil, true); found {
		return ux, uy, uz, s.creatureDestTargetOrientation(m, guid), true
	}
	if uint16(guid>>48) == 0xF110 {
		if st := s.gameObjectState(m.Map, m.InstanceID, guid); st != nil {
			return st.X, st.Y, st.Z, st.Orientation, true
		}
		if gx, gy, gz, ok := s.gameObjectAnchorPosition(ctx, guid, m.Map, m.InstanceID); ok {
			var ori float64
			if s.WorldStore != nil && s.WorldStore.DB != nil {
				_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT orientation FROM gameobject WHERE guid = ?", uint32(guid&0xFFFFFF)).Scan(&ori)
			}
			return gx, gy, gz, float32(ori), true
		}
	}
	return 0, 0, 0, 0, false
}

func (s *Server) resolveCreatureSpellDestination(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64) (float32, float32, float32, bool, bool) {
	x, y, z, hasDest, destFailed, _ := s.resolveCreatureSpellDestinationSnapshots(ctx, m, spell, targetGUID)
	return x, y, z, hasDest, destFailed
}

func (s *Server) resolveCreatureSpellDestinationSnapshots(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64) (float32, float32, float32, bool, bool, []creatureDestSnapshot) {
	return s.resolveCreatureSpellDestinationWithTrajSnapshots(ctx, m, spell, targetGUID, creatureDestTraj{})
}

func (s *Server) resolveCreatureSpellDestinationWithTraj(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64, traj creatureDestTraj) (float32, float32, float32, bool, bool) {
	x, y, z, hasDest, destFailed, _ := s.resolveCreatureSpellDestinationWithTrajSnapshots(ctx, m, spell, targetGUID, traj)
	return x, y, z, hasDest, destFailed
}

func (s *Server) resolveCreatureSpellDestinationWithTrajSnapshots(ctx context.Context, m *creatureMotion, spell wotlk.Spell, targetGUID uint64, traj creatureDestTraj) (float32, float32, float32, bool, bool, []creatureDestSnapshot) {
	if s == nil || m == nil {
		return 0, 0, 0, false, false, nil
	}
	if !spellHasCreatureDestTarget(spell) && !spellExplicitDestLocationNeeded(spell) {
		return 0, 0, 0, false, false, nil
	}
	// Spell::InitExplicitTargets (Spell.cpp:716): when the spell's explicit
	// mask needs no DEST_LOCATION the client destination is removed, so a
	// traj seed survives only when the mask needs it — otherwise the
	// running destination starts at the caster and a dest-dest/traj arm's
	// CheckDst (Spell.cpp:6523) falls back to the caster, not the dropped
	// packet point. The no-dest-family branch below needs no gate: the
	// early return above already requires the mask to need DEST_LOCATION.
	trajSeedKept := traj.HasSeed && spellExplicitDestLocationNeeded(spell)
	x, y, z := m.X, m.Y, m.Z
	if trajSeedKept {
		x, y, z = traj.SeedX, traj.SeedY, traj.SeedZ
	}
	combatReach := m.CombatReach
	if combatReach <= 0 {
		combatReach = 1.5
	}
	// SpellInfo.cpp:551-574: CalcRadius(m_caster) folds SPELLMOD_RADIUS
	// through GetSpellModOwner (Object.cpp:2246-2261) — a pet or totem
	// caster resolves to its owner player's session; wild creatures fold
	// nothing.
	var modRadius func(float32) float32
	if modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID); modOwner != nil {
		modRadius = func(r float32) float32 {
			return float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(r)))
		}
	}
	// SelectImplicitTargetDestTargets anchors on the wire object target
	// (Spell.cpp:1433-1436); on this path that is the explicit object
	// target (Unit::CastSpell sets it before _cast) — a unit via the
	// threat-position lookup, a gameobject via the GO anchor leg below.
	unitX, unitY, unitZ, unitO, hasUnitTarget := s.creatureDestAnchor(ctx, m, targetGUID)
	// The InitExplicit seed anchor is the target-dest anchor above, except
	// on redirect re-resolution, where it stays on the pre-redirect target
	// (see the creatureDestTraj seed-target comment): the target-dest arms
	// below keep anchoring on targetGUID, only the seed moves.
	seedUnitX, seedUnitY, seedUnitZ, seedHasUnitTarget := unitX, unitY, unitZ, hasUnitTarget
	if traj.HasSeedTarget {
		seedUnitX, seedUnitY, seedUnitZ, _, seedHasUnitTarget = s.creatureDestAnchor(ctx, m, traj.SeedTargetGUID)
	}
	// No dest-family arm runs for this spell, but the explicit mask needs
	// DEST_LOCATION, so InitExplicitTargets left HasDst set (Spell.cpp:700-712)
	// and AddDestTarget stamps every non-empty effect's slot with it
	// (Spell.cpp:789; empty effects are skipped, :765-767): the client
	// destination when the traj seed carries one (Spell.cpp:702), else the
	// explicit object target's position resolved above, else the motion
	// position. Without this branch the early return above discarded the
	// seed, the GO packet carried no destination, and summon/DynObj effects
	// fell back to the caster position instead of the seed.
	if !spellHasCreatureDestTarget(spell) {
		seedX, seedY, seedZ := m.X, m.Y, m.Z
		if traj.HasSeed {
			seedX, seedY, seedZ = traj.SeedX, traj.SeedY, traj.SeedZ
		} else if seedHasUnitTarget {
			seedX, seedY, seedZ = seedUnitX, seedUnitY, seedUnitZ
		}
		snapshots := make([]creatureDestSnapshot, len(spell.Effects))
		for i, eff := range spell.Effects {
			if eff.Effect == 0 {
				continue
			}
			snapshots[i] = creatureDestSnapshot{Has: true, X: seedX, Y: seedY, Z: seedZ}
		}
		return seedX, seedY, seedZ, true, false, snapshots
	}
	// Spell::InitExplicitTargets (Spell.cpp:700-712): when the spell's
	// explicit mask needs DEST_LOCATION and no traj seed is present (a
	// client destination beats the seed, Spell.cpp:702), the running
	// destination starts at the seed — the explicit object target's
	// position resolved above, else the motion position — so effects
	// before the first dest arm stamp the seed, not the caster.
	seedApplied := false
	if !traj.HasSeed && spellExplicitDestLocationNeeded(spell) {
		seedApplied = true
		if seedHasUnitTarget {
			x, y, z = seedUnitX, seedUnitY, seedUnitZ
		}
	}
	// TARGET_DEST_NEARBY_ENTRY (46) scans per effect in the loop below:
	// each effect's own ImplicitTargetConditions list (Spell.cpp:1066)
	// gates its scan, cached across the effect's two slots. C++ merges
	// effects sharing one conditions pointer into a single selection
	// (Spell.cpp:885-900); rescanning an identical list yields the
	// identical nearest position, so the per-effect scan is
	// outcome-equivalent there and exact where the lists differ.
	scannedEff := -1
	var nearbyX, nearbyY, nearbyZ float32
	nearbyFound := false
	// otherDest marks a non-channel dest arm having run (any outcome —
	// the existing seed fallback for an unresolvable target-dest arm
	// included); channelResolved marks a channel arm having actually
	// set the destination. A spell carrying only channel targets with no
	// live channel must keep the pre-change no-dest result, so the
	// end-gate below returns false unless either flag is set.
	otherDest, channelResolved := false, false
	// seenSrcCaster tracks whether a TARGET_SRC_CASTER (22) arm has
	// already run at an earlier (effect, slot) in SelectSpellTargets
	// order (Spell.cpp:758-779: effects in index order, TargetA
	// before TargetB), mirroring the session resolver: the 22 arm
	// re-sets m_src to the live caster (Spell.cpp:930-936), so a traj
	// arm after it reads the live motion, while a traj arm before it
	// reads the pre-22 src. Only the pet client path stamps a src
	// (petDestTrajOptions); twin/inline/redirect callers pass no src
	// and already read the live motion either way, so the gate is a
	// no-op for them. Pet casts resolve synchronously in the packet
	// handler, so no Read-seed gap exists on this path: a pre-22
	// no-packet-src traj arm reads the live motion, which is the
	// packet-Read-time caster position C++ seeded.
	seenSrcCaster := false
	snapshots := make([]creatureDestSnapshot, len(spell.Effects))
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
				otherDest = true
				src := newCreaturePathSource(s, m)
				casterX, casterY, casterZ := src.pathPosition()
				x, y, z = resolveCasterDestPosition(s, src, s.Data, targetType, eff.RadiusIndex, m.Level, casterX, casterY, casterZ, m.Orientation, combatReach, modRadius)
				// SpellScript OnDestinationTargetSelect RelocateOffset leg
				// (spell_prince_taldaram_flame_sphere_summon,
				// boss_prince_taldaram.cpp:496-501): the EFFECT_0
				// TARGET_DEST_CASTER destination rises 5.5 yards, so the
				// flame spheres spawn above the boss. Same hardcoded-leg
				// style as the player-path 55368/59303/12601 offsets
				// (target_dest_targets.go); the snapshot carries it into
				// creatureEffectSummonType. The oculus call-drake leg
				// (oculus.cpp:424-428) has the same shape: 49345/49461/
				// 49462 raise the EFFECT_0 TARGET_DEST_CASTER_FRONT
				// destination 12 yards.
				if effIndex == 0 && targetType == implicitTargetDestCaster &&
					(spell.ID == 55895 || spell.ID == 59511 || spell.ID == 59512) {
					z += 5.5
				}
				if effIndex == 0 && targetType == implicitTargetDestCasterFront &&
					(spell.ID == 49345 || spell.ID == 49461 || spell.ID == 49462) {
					z += 12
				}
			case isTargetDestTarget(targetType):
				otherDest = true
				// C++ asserts a non-null object target here
				// (Spell.cpp:1434); without a resolvable unit target Go
				// keeps the current destination, the same fallback the
				// player path documents.
				if !hasUnitTarget {
					continue
				}
				x, y, z = resolveTargetDestPosition(s, pathSourceForDestTarget(s, m.Map, m.InstanceID, targetGUID, unitX, unitY, unitZ), s.Data, targetType, eff.RadiusIndex, unitX, unitY, unitZ, unitO)
			case isDestDestTarget(targetType):
				otherDest = true
				if nx, ny, nz, changed := resolveDestDestPosition(s, newCreaturePathSource(s, m), s.Data, targetType, eff.RadiusIndex, m.Level, x, y, z, m.Orientation, modRadius); changed {
					x, y, z = nx, ny, nz
				}
			case targetType == implicitTargetDestTraj:
				otherDest = true
				// Spell::SelectImplicitTrajTargets (Spell.cpp:1626) runs
				// in per-effect order like the other dest arms, shortening
				// the running destination to the first missile-body
				// collision; the core early-returns on speed 0, so the
				// twin/inline zero input keeps the seed untouched.
				srcX, srcY, srcZ := m.X, m.Y, m.Z
				if traj.HasSrc && !seenSrcCaster {
					srcX, srcY, srcZ = traj.SrcX, traj.SrcY, traj.SrcZ
				}
				if nx, ny, nz, changed := s.resolveTrajDestinationForCaster(ctx, trajCasterFromMotion(m), spell, eff, traj.Speed, traj.Elevation, srcX, srcY, srcZ, x, y, z); changed {
					x, y, z = nx, ny, nz
				}
			case targetType == implicitTargetDestChannelTarget:
				// Spell::SelectImplicitChannelTargets (Spell.cpp:980-1032)
				// for 76: the channeled spell's own destination first,
				// else the channel-object target's position. Without a
				// live channel C++ logs and sets nothing, so the running
				// destination stands and channelResolved stays false.
				if cx, cy, cz, ok := s.creatureChannelDest(ctx, m); ok {
					x, y, z, channelResolved = cx, cy, cz, true
				}
			case targetType == implicitTargetDestChannelCaster:
				// Spell.cpp:1025: the channeled spell's caster position,
				// which for a creature cast is the motion itself.
				if s.creatureChannelLive(m) {
					x, y, z, channelResolved = m.X, m.Y, m.Z, true
				}
			case targetType == implicitTargetDestNearbyEntry:
				otherDest = true
				// A B-slot 46 behind a NEARBY/CONE/AREA A slot never selects
				// (Spell.cpp:866-900 processed-slot rule); without this guard
				// the arm re-scanned and could fail a cast C++ never fails.
				if slotIndex == 1 && implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
					continue
				}
				if effIndex != scannedEff {
					nearbyX, nearbyY, nearbyZ, nearbyFound = s.creatureEntryNearbyDestPosition(ctx, m, spell, effIndex)
					scannedEff = effIndex
				}
				if nearbyFound {
					x, y, z = nearbyX, nearbyY, nearbyZ
				} else {
					return x, y, z, true, true, nil
				}
			}
		}
		// Spell.cpp:789 AddDestTarget after each effect: snapshot the
		// running destination for this effect's slot now, before any
		// later effect's dest arm can move it.
		snapshots[effIndex] = creatureDestSnapshot{Has: trajSeedKept || seedApplied || otherDest || channelResolved, X: x, Y: y, Z: z}
	}
	if !otherDest && !channelResolved && !seedApplied {
		return 0, 0, 0, false, false, snapshots
	}
	return x, y, z, true, false, snapshots
}

// creatureChannelLive reports whether the motion holds a live channeled
// spell (Spell::SelectImplicitChannelTargets, Spell.cpp:985-991: the null
// gate is m_originalCaster->GetCurrentSpell(CURRENT_CHANNELED_SPELL)).
// Go creature casts always have originalCaster == caster, so the
// motion's own channel state is the right anchor; a cross-caster channel
// (an aura on another unit triggering the spell) has no Go model, the
// same limitation as the player path's session-anchored channel.
func (s *Server) creatureChannelLive(m *creatureMotion) bool {
	return m != nil && m.ChannelSpellID != 0 && time.Now().Before(m.ChannelUntil)
}

// creatureChannelDest resolves the 76 arm of
// Spell::SelectImplicitChannelTargets (Spell.cpp:1005-1021): the channeled
// spell's own destination when it has one, else the channel-object
// target's position (units via the threat-position lookup, static
// gameobjects via their DB row, the player channel twin's legs). ok is
// false with no live channel, no channel target, or an unresolvable one.
func (s *Server) creatureChannelDest(ctx context.Context, m *creatureMotion) (float32, float32, float32, bool) {
	if !s.creatureChannelLive(m) {
		return 0, 0, 0, false
	}
	if m.ChannelHasDest {
		return m.ChannelDestX, m.ChannelDestY, m.ChannelDestZ, true
	}
	if m.ChannelTargetGUID == 0 {
		return 0, 0, 0, false
	}
	if m.ChannelTargetGUID == m.GUID {
		return m.X, m.Y, m.Z, true
	}
	if ux, uy, uz, _, _, found := s.aiThreatUnitPos(m, m.ChannelTargetGUID, nil, true); found {
		return ux, uy, uz, true
	}
	if uint16(m.ChannelTargetGUID>>48) == 0xF110 && s.WorldStore != nil && s.WorldStore.DB != nil {
		var goMap int64
		var gx, gy, gz float64
		if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT map, position_x, position_y, position_z FROM gameobject WHERE guid = ?", uint32(m.ChannelTargetGUID&0xFFFFFF)).Scan(&goMap, &gx, &gy, &gz); err == nil && uint32(goMap) == m.Map {
			return float32(gx), float32(gy), float32(gz), true
		}
	}
	return 0, 0, 0, false
}

// spellHasUnitChannelTarget reports whether any active effect carries a
// TARGET_UNIT_CHANNEL_TARGET (77) implicit target on either slot.
func spellHasUnitChannelTarget(spell wotlk.Spell) bool {
	for _, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
		if eff.ImplicitTargetA == implicitTargetUnitChannelTarget || eff.ImplicitTargetB == implicitTargetUnitChannelTarget {
			return true
		}
	}
	return false
}

// creatureChannelUnitTarget returns the motion's live channel-object GUID
// for the 77 arm of Spell::SelectImplicitChannelTargets (Spell.cpp:996-1004):
// the unit resolved from the original caster's channel object, added only
// while a live channel exists (creatureChannelLive). A gameobject channel
// object is excluded (C++ GetUnit returns null for it). Callers gate on the
// spell carrying a 77 target and on the spell not itself being channeled:
// a channeled spell's own 77 effects resolve against its own channel
// object, which is not stamped until after selection, so a previous
// channel's target would fabricate one.
func (s *Server) creatureChannelUnitTarget(m *creatureMotion) (uint64, bool) {
	if !s.creatureChannelLive(m) || m.ChannelTargetGUID == 0 {
		return 0, false
	}
	if uint16(m.ChannelTargetGUID>>48) == 0xF110 {
		return 0, false
	}
	return m.ChannelTargetGUID, true
}

// stampCreatureChannel records a successfully cast channeled spell's
// channel state on the motion (Spell::SendChannelStart, Spell.cpp:4669-
// 4690: the channel object is the caster when the channel spell has a
// destination, else its object target). Callers pass the final resolved
// destination and the channel expiry; an infinite (-1) duration stamps
// nothing, since the caller never computes an expiry for it. Triggered
// channel casts stamp too (Unit::CastSpell arms CURRENT_CHANNELED_SPELL
// with no triggered gate, per the twin's channel comment).
func stampCreatureChannel(m *creatureMotion, spellID uint32, channelTargetGUID uint64, hasDest bool, destX, destY, destZ float32, until time.Time) {
	if m == nil || spellID == 0 || until.IsZero() {
		return
	}
	m.ChannelSpellID = spellID
	m.ChannelTargetGUID = channelTargetGUID
	m.ChannelHasDest = hasDest
	m.ChannelDestX, m.ChannelDestY, m.ChannelDestZ = destX, destY, destZ
	m.ChannelUntil = until
	m.ChannelHitTargets = nil
}

// creatureDestTargetOrientation returns the orientation of the explicit
// target for target-dest anchoring: the non-trivial arms move the
// destination along the target's orientation
// (target->MovePositionToFirstCollision, Spell.cpp:1456).
func (s *Server) creatureDestTargetOrientation(m *creatureMotion, targetGUID uint64) float32 {
	if sess := s.findSessionByGUID(targetGUID); sess != nil && sess.player != nil {
		return sess.player.Orientation
	}
	if m == nil {
		return 0
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if mm := s.motionMapLocked(m.Map, m.InstanceID); mm != nil {
		if tm, ok := mm[targetGUID]; ok && tm != nil {
			return tm.Orientation
		}
	}
	return 0
}

// creatureEntryNearbyObjectRange mirrors the TARGET_CHECK_ENTRY arm of
// Spell::SelectImplicitNearbyTargets (Spell.cpp:1052) for a creature caster:
// range = GetMaxRange(IsPositive()), folded through SPELLMOD_RANGE via the
// mod-owner session (SpellInfo.cpp:3060-3072, Object.cpp:2246-2268) — the
// pet/totem owner's session, nil for wild casters (the creature-area
// geometry precedent).
func (s *Server) creatureEntryNearbyObjectRange(m *creatureMotion, spell wotlk.Spell) float64 {
	if s == nil || s.Data == nil || m == nil {
		return 0
	}
	rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex)
	if err != nil || !ok {
		return 0
	}
	maxRange := spellDBCMaxRange(spellIsPositive(spell), rangeEntry)
	if modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID); modOwner != nil {
		maxRange = modOwner.applySpellModFloat(spell, spellModRange, maxRange)
	}
	return maxRange
}

// creatureEntryNearbyDestPosition ports the DEST half of
// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036) for
// TARGET_DEST_NEARBY_ENTRY (46) for a creature caster, mirroring the session
// twin spellEntryNearbyDestPosition: the destination becomes the position of
// the nearest world object within GetMaxRange(IsPositive()) passing
// SpellInfo::CheckTarget and the effect's own implicit-target conditions
// (Spell.cpp:1066: Effects[effIndex].ImplicitTargetConditions, loaded by
// the single-effect mask — never the union over all 46 effects, whose
// ElseGroup rows would AND together across effects).
// Candidates are player sessions, creature motions (the caster motion
// itself included — C++ visits the caster's own grid cell, and the session
// twin likewise includes the casting session), static DB creature spawns
// without motions (joining every instance of the map, the area-sweep
// precedent), and gameobjects (runtime + static rows). The ENTRY faction
// switch has no case (Spell.cpp:8316), so only the CheckTarget terms gate
// units: alive unless the spell allows dead targets (SpellInfo.cpp:1715),
// not combat-disabled (spellTargetUnitBlocked, assist=false like the
// session twin); corpses have no Go model and never match. With no
// conditions for this effect and RequiresSpellFocus set, the focus
// object's position is used (Spell.cpp:1085). No match returns false.
func (s *Server) creatureEntryNearbyDestPosition(ctx context.Context, m *creatureMotion, spell wotlk.Spell, effIndex int) (float32, float32, float32, bool) {
	if s == nil || m == nil {
		return 0, 0, 0, false
	}
	maxRange := s.creatureEntryNearbyObjectRange(m, spell)
	if maxRange <= 0 {
		return 0, 0, 0, false
	}
	condRows := s.loadImplicitTargetConditionRows(ctx, spell.ID, 1<<uint(effIndex))
	if len(condRows) == 0 && spell.RequiresSpellFocus != 0 {
		if x, y, z, ok := s.motionSpellFocusPosition(ctx, m, spell); ok {
			return x, y, z, true
		}
		return 0, 0, 0, false
	}
	allowPlayers, allowCreatures, allowGO := implicitTargetEntryObjectMask(condRows, true, true, true)
	// Spell::GetSearcherTypeMask (Spell.cpp:1836-1842): the DEST base mask
	// narrows to PLAYER|CORPSE under SPELL_ATTR3_ONLY_TARGET_PLAYERS /
	// SPELL_ATTR3_ONLY_TARGET_GHOSTS, so creature and gameobject candidates
	// drop out (corpses have no Go model).
	if spellSearchPlayersOnly(spell) {
		allowCreatures, allowGO = false, false
	}
	allowDead := spellAllowsDeadTarget(spell)
	bestX, bestY, bestZ := float32(0), float32(0), float32(0)
	bestDist := maxRange
	found := false
	consider := func(x, y, z, reach float32) {
		// WorldObjectSpellNearbyTargetCheck (Spell.cpp:8396):
		// candidate-reach GetDistance, clamped (Object.cpp:1175);
		// strict less-than, shrinking. GO candidates reach 0.
		dist := pointDistance(distance3D(x, y, z, m.X, m.Y, m.Z), float64(reach))
		if dist < bestDist {
			bestDist, bestX, bestY, bestZ = dist, x, y, z
			found = true
		}
	}
	if allowPlayers || allowCreatures {
		s.sessionsMu.RLock()
		for targetSession := range s.sessions {
			if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil {
				continue
			}
			p := targetSession.player
			if p.Map != m.Map || p.InstanceID != m.InstanceID || !allowPlayers {
				continue
			}
			if p.Health == 0 && !allowDead {
				continue
			}
			if spellTargetUnitBlocked(spell, p.UnitFlags, 0, false) {
				continue
			}
			if !implicitEntryConditionsMet(condRows, true, 0, 0) {
				continue
			}
			consider(p.X, p.Y, p.Z, p.CombatReach)
		}
		s.sessionsMu.RUnlock()
	}
	if allowCreatures {
		s.motionMu.Lock()
		motionMap := s.motionMapLocked(m.Map, m.InstanceID)
		candidates := make([]*creatureMotion, 0, len(motionMap))
		motionGUIDs := make(map[uint64]struct{}, len(motionMap))
		for _, cand := range motionMap {
			if cand != nil {
				candidates = append(candidates, cand)
				motionGUIDs[cand.GUID] = struct{}{}
			}
		}
		s.motionMu.Unlock()
		for _, cand := range candidates {
			if cand.Map != m.Map || cand.InstanceID != m.InstanceID {
				continue
			}
			if cand.Health == 0 && !allowDead {
				continue
			}
			if spellTargetUnitBlocked(spell, cand.UnitFlags, cand.FlagsExtra, false) {
				continue
			}
			if !implicitEntryConditionsMet(condRows, false, cand.Entry, uint32(cand.GUID&0xFFFFFF)) {
				continue
			}
			consider(cand.X, cand.Y, cand.Z, cand.CombatReach)
		}
		if s.WorldStore != nil && s.WorldStore.DB != nil {
			rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, m.Map, float64(m.X)-maxRange, float64(m.X)+maxRange, float64(m.Y)-maxRange, float64(m.Y)+maxRange)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var low, entry, rowMap, unitFlags, flagsExtra, health int64
					var x, y, z float64
					if rows.Scan(&low, &entry, &rowMap, &x, &y, &z, &unitFlags, &flagsExtra, &health) != nil {
						continue
					}
					guid := creatureWorldGUID(uint32(low), uint32(entry))
					if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
						continue
					}
					if uint32(rowMap) != m.Map {
						continue
					}
					if health <= 0 && !allowDead {
						continue
					}
					if spellTargetUnitBlocked(spell, uint32(unitFlags), uint32(flagsExtra), false) {
						continue
					}
					if !implicitEntryConditionsMet(condRows, false, uint32(entry), uint32(low)) {
						continue
					}
					consider(float32(x), float32(y), float32(z), s.loadCreatureStats(ctx, uint32(entry)).CombatReach)
				}
			}
		}
	}
	if allowGO {
		s.scanNearbyGameObjectsAtServer(ctx, m.Map, m.InstanceID, m.X, m.Y, float32(maxRange), func(g nearbyGameObject) {
			if !implicitEntryGOConditionsMet(condRows, g.entry, g.spawnLow) {
				return
			}
			consider(g.x, g.y, g.z, 0)
		})
	}
	if !found {
		return 0, 0, 0, false
	}
	return bestX, bestY, bestZ, true
}

// creatureEntryNearbyTarget ports the UNIT half of
// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036) for
// TARGET_UNIT_NEARBY_ENTRY (38) for a creature caster, mirroring the
// session twin spellEntryNearbyTarget: the single nearest unit within
// GetMaxRange(IsPositive()) passing SpellInfo::CheckTarget and the FIRST
// 38 effect's implicit-target conditions (Spell.cpp:885-900 merge model,
// as for the session twin; later effects with different lists select
// separately in C++, a multi-target residual Go's single-target list
// cannot carry). The faction switch in WorldObjectSpellTargetCheck
// (Spell.cpp:8316) has no TARGET_CHECK_ENTRY case, so only the CheckTarget
// terms apply: alive unless the spell allows dead targets
// (SpellInfo.cpp:1715), not combat-disabled. There is no focus fallback
// for UNIT (the Spell.cpp:1065 emergency case covers GOBJ and DEST only).
// Candidates are player sessions, creature motions (the caster motion
// itself included — C++ visits the caster's own grid cell, as in the 46
// twin) and static DB creature spawns without motions. Distance is
// GetDistance (Object.cpp:1175): 3D distance minus the candidate's combat
// reach, floored at 0 — static spawns carry their model reach. The pick then
// takes the session twin's CheckEffectTarget LOS gate
// (implicitUnitTargetLOSPassesForMotion, Spell.cpp:2098/7395): a
// LOS-blocked pick fails instead of rescanning, the session precedent.
// No match returns false and the caller fails the cast with
// SPELL_FAILED_BAD_IMPLICIT_TARGETS (Spell.cpp:1111).
func (s *Server) creatureEntryNearbyTarget(ctx context.Context, m *creatureMotion, spell wotlk.Spell) (uint64, bool) {
	if s == nil || m == nil {
		return 0, false
	}
	maxRange := s.creatureEntryNearbyObjectRange(m, spell)
	if maxRange <= 0 {
		return 0, false
	}
	condRows := s.loadImplicitTargetConditionRows(ctx, spell.ID, firstEntryImplicitEffectMask(spell, implicitTargetNearbyEntry))
	allowPlayers, allowCreatures := implicitTargetEntryMask(condRows)
	// Spell::GetSearcherTypeMask (Spell.cpp:1836-1842): the UNIT base mask
	// narrows to PLAYER|CORPSE under SPELL_ATTR3_ONLY_TARGET_PLAYERS /
	// SPELL_ATTR3_ONLY_TARGET_GHOSTS, so creature candidates drop out
	// (corpses have no Go model).
	if spellSearchPlayersOnly(spell) {
		allowCreatures = false
	}
	allowDead := spellAllowsDeadTarget(spell)
	bestGUID := uint64(0)
	bestDist := maxRange
	var bestX, bestY, bestZ float32
	consider := func(guid uint64, x, y, z, reach float32) {
		dist := float64(distance3D(x, y, z, m.X, m.Y, m.Z)) - float64(reach)
		if dist < 0 {
			dist = 0
		}
		// WorldObjectSpellNearbyTargetCheck (Spell.cpp:8388): strict
		// less-than, shrinking to the nearest match.
		if dist < bestDist {
			bestDist, bestGUID, bestX, bestY, bestZ = dist, guid, x, y, z
		}
	}
	if allowPlayers {
		s.sessionsMu.RLock()
		for targetSession := range s.sessions {
			if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil {
				continue
			}
			p := targetSession.player
			if p.Map != m.Map || p.InstanceID != m.InstanceID {
				continue
			}
			if p.Health == 0 && !allowDead {
				continue
			}
			if spellTargetUnitBlocked(spell, p.UnitFlags, 0, false) {
				continue
			}
			if !implicitEntryConditionsMet(condRows, true, 0, 0) {
				continue
			}
			consider(targetSession.playerGUID, p.X, p.Y, p.Z, p.CombatReach)
		}
		s.sessionsMu.RUnlock()
	}
	if allowCreatures {
		s.motionMu.Lock()
		motionMap := s.motionMapLocked(m.Map, m.InstanceID)
		candidates := make([]*creatureMotion, 0, len(motionMap))
		motionGUIDs := make(map[uint64]struct{}, len(motionMap))
		for _, cand := range motionMap {
			if cand != nil {
				candidates = append(candidates, cand)
				motionGUIDs[cand.GUID] = struct{}{}
			}
		}
		s.motionMu.Unlock()
		for _, cand := range candidates {
			if cand.Map != m.Map || cand.InstanceID != m.InstanceID {
				continue
			}
			if cand.Health == 0 && !allowDead {
				continue
			}
			if spellTargetUnitBlocked(spell, cand.UnitFlags, cand.FlagsExtra, false) {
				continue
			}
			if !implicitEntryConditionsMet(condRows, false, cand.Entry, uint32(cand.GUID&0xFFFFFF)) {
				continue
			}
			consider(cand.GUID, cand.X, cand.Y, cand.Z, cand.CombatReach)
		}
		if s.WorldStore != nil && s.WorldStore.DB != nil {
			rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, m.Map, float64(m.X)-maxRange, float64(m.X)+maxRange, float64(m.Y)-maxRange, float64(m.Y)+maxRange)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var low, entry, rowMap, unitFlags, flagsExtra, health int64
					var x, y, z float64
					if rows.Scan(&low, &entry, &rowMap, &x, &y, &z, &unitFlags, &flagsExtra, &health) != nil {
						continue
					}
					guid := creatureWorldGUID(uint32(low), uint32(entry))
					if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
						continue
					}
					if uint32(rowMap) != m.Map {
						continue
					}
					if health <= 0 && !allowDead {
						continue
					}
					if spellTargetUnitBlocked(spell, uint32(unitFlags), uint32(flagsExtra), false) {
						continue
					}
					if !implicitEntryConditionsMet(condRows, false, uint32(entry), uint32(low)) {
						continue
					}
					consider(guid, float32(x), float32(y), float32(z), s.loadCreatureStats(ctx, uint32(entry)).CombatReach)
				}
			}
		}
	}
	if bestGUID == 0 {
		return 0, false
	}
	if !s.implicitUnitTargetLOSPassesForMotion(spell, m, bestGUID, bestX, bestY, bestZ) {
		return 0, false
	}
	return bestGUID, true
}

// creatureEntryNearbyGOTarget ports the GOBJ half of
// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036) for
// TARGET_GAMEOBJECT_NEARBY_ENTRY (40) for a creature caster, mirroring the
// session twin spellEntryNearbyGOTarget: the single nearest gameobject
// within GetMaxRange(IsPositive()) passing the FIRST 40 effect's
// implicit-target conditions (Spell.cpp:885-900 merge model).
// SpellInfo::CheckTarget is always valid for gameobjects
// (SpellInfo.cpp:1707), so only range and the entry conditions gate the
// search. The emergency fallback (Spell.cpp:1065): with no conditions and
// RequiresSpellFocus set, the focus object is the target. No match
// returns false and the caller fails the cast with
// SPELL_FAILED_BAD_IMPLICIT_TARGETS (Spell.cpp:1111).
func (s *Server) creatureEntryNearbyGOTarget(ctx context.Context, m *creatureMotion, spell wotlk.Spell) (uint64, bool) {
	if s == nil || m == nil {
		return 0, false
	}
	maxRange := s.creatureEntryNearbyObjectRange(m, spell)
	if maxRange <= 0 {
		return 0, false
	}
	condRows := s.loadImplicitTargetConditionRows(ctx, spell.ID, firstEntryImplicitEffectMask(spell, implicitTargetGONearbyEntry))
	if len(condRows) == 0 && spell.RequiresSpellFocus != 0 {
		// Spell.cpp:1071: focus object or cast failure.
		if guid, _, _, _, ok := s.motionSpellFocusObject(ctx, m, spell); ok {
			return guid, true
		}
		return 0, false
	}
	_, _, allowGO := implicitTargetEntryObjectMask(condRows, false, false, true)
	if !allowGO {
		return 0, false
	}
	// Spell::GetSearcherTypeMask (Spell.cpp:1809-1842): the GOBJ base mask
	// narrows to zero under SPELL_ATTR3_ONLY_TARGET_PLAYERS /
	// SPELL_ATTR3_ONLY_TARGET_GHOSTS, so the search contributes nothing.
	if spellSearchPlayersOnly(spell) {
		return 0, false
	}
	bestGUID := uint64(0)
	bestDist := maxRange
	s.scanNearbyGameObjectsAtServer(ctx, m.Map, m.InstanceID, m.X, m.Y, float32(maxRange), func(g nearbyGameObject) {
		if !implicitEntryGOConditionsMet(condRows, g.entry, g.spawnLow) {
			return
		}
		dist := float64(distance3D(g.x, g.y, g.z, m.X, m.Y, m.Z))
		// WorldObjectSpellNearbyTargetCheck (Spell.cpp:8388): strict
		// less-than, shrinking to the nearest match.
		if dist < bestDist {
			bestDist, bestGUID = dist, g.guid
		}
	})
	if bestGUID == 0 {
		return 0, false
	}
	return bestGUID, true
}

// creatureHostileNearbyTarget ports the UNIT half of
// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036) for
// TARGET_UNIT_NEARBY_ENEMY (2) for a creature caster, mirroring the
// session twin spellHostileNearbyTarget: the single nearest hostile unit
// within GetMaxRange(false) — the spell's hostile max range, folded through
// SPELLMOD_RANGE via the mod-owner session (SpellInfo.cpp:3070-3072) —
// passing SpellInfo::CheckTarget and TARGET_CHECK_ENEMY (Spell.cpp:8323-8328:
// totem rejection + IsValidAttackTarget). The caster itself never selects
// (IsValidAttackTarget fails for self). Players gate on isAttackableFaction
// (the area-enemy twin's gate) and creatures on factionTemplatesHostile
// (the creature-vs-creature verdict, except player-owned candidates under a
// player-owned caster, which take the GetReactionTo arms via
// chainCreatureAttackHostile, the chain twin, and under a wild caster,
// which take the owner's at-war verdict via wildCasterAttackHostile); static DB spawns without motions join
// via the template-faction query (the area-enemy twin's leg). Distance is
// GetDistance (Object.cpp:1175): 3D distance minus the candidate's combat
// reach, floored at 0, strict less-than shrinking to the nearest match
// (WorldObjectSpellNearbyTargetCheck, Spell.cpp:8388). The pick takes the
// session twin's CheckEffectTarget LOS gate
// (implicitUnitTargetLOSPassesForMotion, Spell.cpp:2098/7395): a LOS-blocked
// pick fails instead of rescanning. No match returns false and the caller
// fails the cast with SPELL_FAILED_BAD_IMPLICIT_TARGETS (Spell.cpp:1111).
// The ImplicitTargetConditions arm (base WorldObjectSpellTargetCheck
// tail, Spell.cpp:8380-8387) is wired through the entry-subset evaluator
// (implicitEntryConditionsMet, the session twin's arm): candidates failing
// the first selecting effect's CONDITION_OBJECT_ENTRY_GUID rows never
// shrink the nearest range, matching WorldObjectSpellNearbyTargetCheck
// (Spell.cpp:8394-8399). Non-entry condition types have no candidate-side
// Go evaluation and are skipped (the shared entry/chain-twin gap).
func (s *Server) creatureHostileNearbyTarget(ctx context.Context, m *creatureMotion, spell wotlk.Spell) (uint64, bool) {
	if s == nil || m == nil || s.Data == nil {
		return 0, false
	}
	rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex)
	if err != nil || !ok || rangeEntry.MaxHostile <= 0 {
		return 0, false
	}
	maxRange := spellDBCMaxRange(false, rangeEntry)
	if modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID); modOwner != nil {
		maxRange = modOwner.applySpellModFloat(spell, spellModRange, maxRange)
	}
	if maxRange <= 0 {
		return 0, false
	}
	// Spell.cpp:1066: the selecting effect's ImplicitTargetConditions,
	// first selecting effect's list under Go's one-target-per-spell model
	// (the 38 first-effect model, the session twin's arm).
	condRows := s.loadImplicitTargetConditionRows(ctx, spell.ID, firstEntryImplicitEffectMask(spell, implicitTargetNearbyEnemy))
	playersOnly := spellSearchPlayersOnly(spell)
	bestGUID := uint64(0)
	bestDist := maxRange
	var bestX, bestY, bestZ float32
	consider := func(guid uint64, x, y, z, reach float32) {
		dist := float64(distance3D(x, y, z, m.X, m.Y, m.Z)) - float64(reach)
		if dist < 0 {
			dist = 0
		}
		if dist < bestDist {
			bestDist, bestGUID, bestX, bestY, bestZ = dist, guid, x, y, z
		}
	}
	casterOwner := s.creatureAffectingPlayerSession(m)
	s.sessionsMu.RLock()
	for targetSession := range s.sessions {
		if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil {
			continue
		}
		p := targetSession.player
		if p.Map != m.Map || p.InstanceID != m.InstanceID || p.Health == 0 {
			continue
		}
		if sessionIsGameMasterOn(targetSession) {
			continue
		}
		if spellTargetUnitBlocked(spell, p.UnitFlags, 0, false) {
			continue
		}
		if !implicitEntryConditionsMet(condRows, true, 0, 0) {
			continue
		}
		candidate := playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: targetSession.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, FactionTemplate: targetSession.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: targetSession}
		if !chainPlayerAttackHostile(casterOwner, targetSession, s.isAttackableFaction(m.Faction, candidate)) {
			continue
		}
		consider(targetSession.playerGUID, p.X, p.Y, p.Z, p.CombatReach)
	}
	s.sessionsMu.RUnlock()
	if !playersOnly {
		s.motionMu.Lock()
		motionMap := s.motionMapLocked(m.Map, m.InstanceID)
		candidates := make([]*creatureMotion, 0, len(motionMap))
		motionGUIDs := make(map[uint64]struct{}, len(motionMap))
		for _, cand := range motionMap {
			if cand != nil {
				candidates = append(candidates, cand)
				motionGUIDs[cand.GUID] = struct{}{}
			}
		}
		s.motionMu.Unlock()
		for _, cand := range candidates {
			if cand.GUID == m.GUID || cand.Map != m.Map || cand.InstanceID != m.InstanceID || cand.Health == 0 {
				continue
			}
			if s.isTotemGUID(cand.GUID) || spellTargetUnitBlocked(spell, cand.UnitFlags, cand.FlagsExtra, false) {
				continue
			}
			if !implicitEntryConditionsMet(condRows, false, cand.Entry, uint32(cand.GUID&0xFFFFFF)) {
				continue
			}
			hostile := s.factionTemplatesHostile(m.Faction, cand.Faction)
			candOwner := cand.OwnerGUID
			if candOwner == 0 {
				candOwner = cand.CharmOwnerGUID
			}
			if casterOwner != nil {
				hostile = chainCreatureAttackHostile(casterOwner, candOwner, cand.UnitFlags, hostile)
			} else {
				hostile = s.wildCasterAttackHostile(m.Faction, candOwner, cand.UnitFlags, hostile)
			}
			if !hostile {
				continue
			}
			consider(cand.GUID, cand.X, cand.Y, cand.Z, cand.CombatReach)
		}
		if s.WorldStore != nil && s.WorldStore.DB != nil {
			rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, m.Map, float64(m.X)-maxRange, float64(m.X)+maxRange, float64(m.Y)-maxRange, float64(m.Y)+maxRange)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var low, entry, rowMap, faction, unitFlags, flagsExtra, health int64
					var x, y, z float64
					if rows.Scan(&low, &entry, &rowMap, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health) != nil {
						continue
					}
					guid := creatureWorldGUID(uint32(low), uint32(entry))
					if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
						continue
					}
					if guid == m.GUID || uint32(rowMap) != m.Map || health <= 0 {
						continue
					}
					if s.isTotemGUID(guid) || spellTargetUnitBlocked(spell, uint32(unitFlags), uint32(flagsExtra), false) {
						continue
					}
					if !implicitEntryConditionsMet(condRows, false, uint32(entry), uint32(low)) {
						continue
					}
					if !s.factionTemplatesHostile(m.Faction, uint32(faction)) {
						continue
					}
					consider(guid, float32(x), float32(y), float32(z), s.loadCreatureStats(ctx, uint32(entry)).CombatReach)
				}
			}
		}
	}
	if bestGUID == 0 {
		return 0, false
	}
	if !s.implicitUnitTargetLOSPassesForMotion(spell, m, bestGUID, bestX, bestY, bestZ) {
		return 0, false
	}
	return bestGUID, true
}

// creatureFriendlyNearbyTarget ports Spell::SelectImplicitNearbyTargets
// (Spell.cpp:1036) + Spell::SearchNearbyTarget (Spell.cpp:1869) for
// TARGET_UNIT_NEARBY_PARTY (3) / TARGET_UNIT_NEARBY_ALLY (4) /
// TARGET_UNIT_NEARBY_RAID (58) for a creature caster: the single nearest
// unit within GetMaxRange(true) passing IsValidAssistTarget
// (Object.cpp:3087: alive, not combat-disabled, non-hostile, never a GM
// except the caster itself) and the party/raid scope of
// Unit::IsInPartyWith / Unit::IsInRaidWith (Unit.cpp:12126/12155) for
// the 3/58 legs. The caster itself is a candidate (assist-to-self, and
// IsInPartyWith/IsInRaidWith return true for self), so it wins at
// distance 0 whenever it passes. The ImplicitTargetConditions arm (base
// WorldObjectSpellTargetCheck tail, Spell.cpp:8380-8387) is wired through
// the entry-subset evaluator (implicitEntryConditionsMet) on the first
// selecting effect's rows, the session twin's arm; a failing nearer
// candidate never shrinks the nearest range (Spell.cpp:8394-8399).
// Party/raid scope is Unit::IsInPartyWith / IsInRaidWith
// (Unit.cpp:12126/12155) via unitInGroupWith for live candidates:
// both sides resolve through charmer-or-owner-or-self, player-player
// compares subgroup (party) vs group (raid), a player-creature pair
// passes on TREAT_AS_RAID_UNIT in either direction for both legs, and
// a creature-creature pair on equal faction. Static DB spawns have no
// live endpoint for unitInGroupWith, so they take the snapshot form
// of the same arms (creature_area_targets.go precedent): TREAT against
// a player-resolved caster endpoint, same faction against a
// creature-resolved one. Totem motions
// are refused (TARGET_CHECK_ALLY/PARTY/RAID reject totems, Spell.cpp:8333).
// The player gate is the assist gate (isHostileFaction, the session
// twin's allyOf), not the attack gate: IsValidAssistTarget refuses only
// when BOTH reactions are hostile (Object.cpp:3087 tail), and the CvP
// reaction clamps to neutral at war (Object.cpp:2817-2823), so an at-war
// player with non-hostile standing stays eligible; isAttackableFaction
// wrongly excluded such players via its at-war term.
// No match returns false and the caller fails the cast
// (Spell.cpp:1111).
func (s *Server) creatureFriendlyNearbyTarget(ctx context.Context, m *creatureMotion, spell wotlk.Spell) (uint64, bool) {
	if s == nil || m == nil || s.Data == nil {
		return 0, false
	}
	rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex)
	if err != nil || !ok || rangeEntry.MaxFriendly <= 0 {
		return 0, false
	}
	maxRange := spellDBCMaxRange(true, rangeEntry)
	if modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID); modOwner != nil {
		maxRange = modOwner.applySpellModFloat(spell, spellModRange, maxRange)
	}
	if maxRange <= 0 {
		return 0, false
	}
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
	condRows := s.loadImplicitTargetConditionRows(ctx, spell.ID, firstFriendlyNearbyEffectMask(spell))
	// Party/raid scope (Unit.cpp:12126/12155): live candidates delegate
	// to unitInGroupWith — TARGET_UNIT_NEARBY_PARTY is IsInPartyWith
	// (same subgroup), TARGET_UNIT_NEARBY_RAID is IsInRaidWith (same
	// group), and the TREAT_AS_RAID_UNIT cross arm passes for both.
	// Static DB spawns are not live endpoints, so they take the
	// snapshot form against the caster's resolved endpoint: TREAT
	// when the caster resolves to a player, equal faction when it
	// resolves to a creature (the creature_area_targets.go static
	// fallback). scopeOK must not run under sessionsMu/motionMu:
	// unitInGroupWith locks both internally.
	_, wantAlly := checks[friendlyCheckAlly]
	_, wantParty := checks[friendlyCheckParty]
	_, wantRaid := checks[friendlyCheckRaid]
	scopeOK := func(guid uint64) bool {
		return wantAlly ||
			(wantParty && s.unitInGroupWith(m.Map, m.InstanceID, m.GUID, guid, false)) ||
			(wantRaid && s.unitInGroupWith(m.Map, m.InstanceID, m.GUID, guid, true))
	}
	_, casterEndpointPlayer, casterEndpointMotion := s.groupWithEndpoint(m.Map, m.InstanceID, m.GUID)
	staticScopeOK := func(faction, typeFlags uint32) bool {
		if wantAlly {
			return true
		}
		if !wantParty && !wantRaid {
			return false
		}
		if casterEndpointPlayer != nil {
			return typeFlags&creatureTypeFlagTreatAsRaidUnit != 0
		}
		return casterEndpointMotion != nil && faction == casterEndpointMotion.Faction
	}
	playersOnly := spellSearchPlayersOnly(spell)
	bestGUID := uint64(0)
	bestDist := maxRange
	var bestX, bestY, bestZ float32
	consider := func(guid uint64, x, y, z, reach float32) {
		dist := float64(distance3D(x, y, z, m.X, m.Y, m.Z)) - float64(reach)
		if dist < 0 {
			dist = 0
		}
		if dist < bestDist {
			bestDist, bestGUID, bestX, bestY, bestZ = dist, guid, x, y, z
		}
	}
	// Player candidates collect under sessionsMu and scope-filter
	// after it drops: unitInGroupWith re-takes sessionsMu.RLock via
	// findSessionByGUID, and a recursive RLock can deadlock behind a
	// queued writer.
	type playerCandidate struct {
		guid           uint64
		x, y, z, reach float32
	}
	var playerCandidates []playerCandidate
	s.sessionsMu.RLock()
	for targetSession := range s.sessions {
		if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil {
			continue
		}
		p := targetSession.player
		if p.Map != m.Map || p.InstanceID != m.InstanceID || p.Health == 0 {
			continue
		}
		if sessionIsGameMasterOn(targetSession) {
			continue
		}
		if spellTargetUnitBlockedCaster(spell, p.UnitFlags, 0, true, m.UnitFlags&unitFlagPlayerControlled != 0) {
			continue
		}
		candidate := playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: targetSession.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, FactionTemplate: targetSession.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: targetSession}
		if s.isHostileFaction(m.Faction, candidate) {
			continue
		}
		if !implicitEntryConditionsMet(condRows, true, 0, 0) {
			continue
		}
		playerCandidates = append(playerCandidates, playerCandidate{guid: targetSession.playerGUID, x: p.X, y: p.Y, z: p.Z, reach: p.CombatReach})
	}
	s.sessionsMu.RUnlock()
	for _, cand := range playerCandidates {
		if !scopeOK(cand.guid) {
			continue
		}
		consider(cand.guid, cand.x, cand.y, cand.z, cand.reach)
	}
	if !playersOnly {
		s.motionMu.Lock()
		motionMap := s.motionMapLocked(m.Map, m.InstanceID)
		candidates := make([]*creatureMotion, 0, len(motionMap))
		motionGUIDs := make(map[uint64]struct{}, len(motionMap))
		for _, cand := range motionMap {
			if cand != nil {
				candidates = append(candidates, cand)
				motionGUIDs[cand.GUID] = struct{}{}
			}
		}
		s.motionMu.Unlock()
		for _, cand := range candidates {
			if cand.Map != m.Map || cand.InstanceID != m.InstanceID || cand.Health == 0 {
				continue
			}
			if s.isTotemGUID(cand.GUID) || spellTargetUnitBlockedCaster(spell, cand.UnitFlags, cand.FlagsExtra, true, m.UnitFlags&unitFlagPlayerControlled != 0) {
				continue
			}
			if !implicitEntryConditionsMet(condRows, false, cand.Entry, uint32(cand.GUID&0xFFFFFF)) {
				continue
			}
			if s.factionTemplatesHostile(m.Faction, cand.Faction) {
				continue
			}
			if !scopeOK(cand.GUID) {
				continue
			}
			consider(cand.GUID, cand.X, cand.Y, cand.Z, cand.CombatReach)
		}
		if s.WorldStore != nil && s.WorldStore.DB != nil {
			rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth, COALESCE(t.type_flags, 0) FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, m.Map, float64(m.X)-maxRange, float64(m.X)+maxRange, float64(m.Y)-maxRange, float64(m.Y)+maxRange)
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var low, entry, rowMap, faction, unitFlags, flagsExtra, health, typeFlags int64
					var x, y, z float64
					if rows.Scan(&low, &entry, &rowMap, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health, &typeFlags) != nil {
						continue
					}
					guid := creatureWorldGUID(uint32(low), uint32(entry))
					if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
						continue
					}
					if uint32(rowMap) != m.Map || health <= 0 {
						continue
					}
					if s.isTotemGUID(guid) || spellTargetUnitBlockedCaster(spell, uint32(unitFlags), uint32(flagsExtra), true, m.UnitFlags&unitFlagPlayerControlled != 0) {
						continue
					}
					if !implicitEntryConditionsMet(condRows, false, uint32(entry), uint32(low)) {
						continue
					}
					if s.factionTemplatesHostile(m.Faction, uint32(faction)) {
						continue
					}
					if !staticScopeOK(uint32(faction), uint32(typeFlags)) {
						continue
					}
					consider(guid, float32(x), float32(y), float32(z), s.loadCreatureStats(ctx, uint32(entry)).CombatReach)
				}
			}
		}
	}
	if bestGUID == 0 {
		return 0, false
	}
	if !s.implicitUnitTargetLOSPassesForMotion(spell, m, bestGUID, bestX, bestY, bestZ) {
		return 0, false
	}
	return bestGUID, true
}

// creatureFriendlyConeTargets ports Spell::SelectImplicitConeTargets
// (Spell.cpp:1176) for TARGET_UNIT_CONE_ALLY (59) / TARGET_UNIT_CONE_ENTRY
// (60) for a creature caster, mirroring the session twin
// spellFriendlyConeTargets: coneAngle M_PI/2 (Spell.cpp:8432), the cylinder
// range test (2D + |dz|, Spell.cpp:8409), the caster always in its own cone
// (Position::HasInArc, Position.cpp:120), and per-selecting-effect radius
// (CalcRadius, SpellInfo.cpp:551-574, SPELLMOD_RADIUS via the mod owner;
// zero-radius fallback per effect via GetMaxRange(IsPositiveEffect),
// Spell.cpp:1192). 59 uses TARGET_CHECK_ALLY, 60 uses TARGET_CHECK_ENTRY;
// the first selecting effect's ImplicitTargetConditions filter their own
// leg only through the entry-subset evaluator (firstFriendlyConeEffect,
// the session twin's arm); a 60 leg with no rows still selects any valid
// unit in the cone (nil _condSrcInfo, Spell.cpp:8377-8378). A B-slot 59/60
// behind a NEARBY/CONE/AREA A slot never selects (Spell.cpp:866-900).
// Ally leg gates mirror the creature friendly-nearby twin
// (IsValidAssistTarget, Object.cpp:3087: alive, assist flag arm,
// non-hostile, GM refused, totem refused per Spell.cpp:8333); the entry
// leg carries no totem exclusion and no faction gate (ENTRY has no
// faction-switch case, Spell.cpp:8316; session twin precedent). Every
// candidate needs line of sight from the caster (Spell.cpp:7483-7492, the
// motion LOS twin; the caster itself is exempt). MaxTargets caps the
// merged list (Spell.cpp:1207-1211, RandomResize; no aura term — no motion
// aura model, the entry-area twin's convention).
func (s *Server) creatureFriendlyConeTargets(ctx context.Context, m *creatureMotion, spell wotlk.Spell) ([]uint64, map[uint64]uint8) {
	if s == nil || m == nil || s.Data == nil {
		return nil, nil
	}
	modOwner := s.spellModOwnerSession(m.Map, m.InstanceID, m.GUID)
	var maxRangePositive, maxRangeNegative float32
	if rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
		maxRangePositive = float32(spellDBCMaxRange(true, rangeEntry))
		maxRangeNegative = float32(spellDBCMaxRange(false, rangeEntry))
		if modOwner != nil {
			maxRangePositive = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangePositive)))
			maxRangeNegative = float32(modOwner.applySpellModFloat(spell, spellModRange, float64(maxRangeNegative)))
		}
	}
	radius := float32(0)
	checks := make(map[uint8]struct{})
	for i, eff := range spell.Effects {
		if eff.Effect == 0 {
			continue
		}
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
		if value, ok, err := s.Data.SpellRadius(eff.RadiusIndex, uint32(m.Level)); err == nil && ok && value > 0 {
			if modOwner != nil {
				value = float32(modOwner.applySpellModFloat(spell, spellModRadius, float64(value)))
			}
			if value > radius {
				radius = value
			}
		} else {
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
		return nil, nil
	}
	condMask, firstConeTarget := firstFriendlyConeEffect(spell)
	condRows := s.loadImplicitTargetConditionRows(ctx, spell.ID, condMask)
	backCone := len(spell.SpellVisual) > 0 && spell.SpellVisual[0] == 3879
	_, wantAlly := checks[friendlyCheckAlly]
	_, wantEntry := checks[friendlyCheckEntry]
	targets := make([]uint64, 0)
	seen := make(map[uint64]struct{})
	legBits := make(map[uint64]uint8)
	accept := func(guid uint64, x, y, z float32, unitFlags, flagsExtra uint32, health uint32, hostile, totem, isPlayer, isGM bool, entry, spawnLow uint32) {
		if guid == 0 || health == 0 || spellTargetUnitBlockedCaster(spell, unitFlags, flagsExtra, true, m.UnitFlags&unitFlagPlayerControlled != 0) {
			return
		}
		dx, dy := float64(x-m.X), float64(y-m.Y)
		if dx*dx+dy*dy >= float64(radius*radius) || math.Abs(float64(z-m.Z)) > float64(radius) {
			return
		}
		if guid != m.GUID {
			if backCone {
				if hasInArc(m.Orientation, m.X, m.Y, x, y, 2*math.Pi-math.Pi/2) {
					return
				}
			} else if !hasInArc(m.Orientation, m.X, m.Y, x, y, math.Pi/2) {
				return
			}
		}
		condMet := implicitEntryConditionsMet(condRows, isPlayer, entry, spawnLow)
		passEntry := wantEntry && (firstConeTarget != implicitTargetConeEntry || condMet)
		passAlly := false
		if wantAlly && (firstConeTarget != implicitTargetConeAlly || condMet) {
			// TARGET_CHECK_ALLY rejects totems (Spell.cpp:8333) and GMs
			// (Object.cpp:3104; the caster is a creature, so no self
			// exemption applies); TARGET_CHECK_ENTRY carries neither
			// exclusion, so both gates sit on the ally path only.
			passAlly = !hostile && !isGM && !totem
		}
		if !passEntry && !passAlly {
			return
		}
		if !s.implicitUnitTargetLOSPassesForMotion(spell, m, guid, x, y, z) {
			return
		}
		if _, dup := seen[guid]; dup {
			return
		}
		seen[guid] = struct{}{}
		targets = append(targets, guid)
		// Per-leg bits for the pet path's check-gated legs (the
		// petAreaAllyCheck family): a target selected by both legs
		// carries both bits, so each effect's leg sees only its own.
		var bits uint8
		if passEntry {
			bits |= petAreaAllyCheckConeEntry
		}
		if passAlly {
			bits |= petAreaAllyCheckConeAlly
		}
		legBits[guid] = bits
	}
	playersOnly := spellSearchPlayersOnly(spell)
	s.sessionsMu.RLock()
	for targetSession := range s.sessions {
		if targetSession == nil || !targetSession.authed || !targetSession.worldReady.Load() || targetSession.player == nil {
			continue
		}
		p := targetSession.player
		if p.Map != m.Map || p.InstanceID != m.InstanceID {
			continue
		}
		candidate := playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: targetSession.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, FactionTemplate: targetSession.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: targetSession}
		accept(targetSession.playerGUID, p.X, p.Y, p.Z, p.UnitFlags, 0, p.Health, s.isAttackableFaction(m.Faction, candidate), s.isTotemGUID(targetSession.playerGUID), true, sessionIsGameMasterOn(targetSession), 0, 0)
	}
	s.sessionsMu.RUnlock()
	if !playersOnly {
		s.motionMu.Lock()
		motionMap := s.motionMapLocked(m.Map, m.InstanceID)
		candidates := make([]*creatureMotion, 0, len(motionMap))
		motionGUIDs := make(map[uint64]struct{}, len(motionMap))
		for _, cand := range motionMap {
			if cand != nil {
				candidates = append(candidates, cand)
				motionGUIDs[cand.GUID] = struct{}{}
			}
		}
		s.motionMu.Unlock()
		for _, cand := range candidates {
			if cand.Map != m.Map || cand.InstanceID != m.InstanceID {
				continue
			}
			accept(cand.GUID, cand.X, cand.Y, cand.Z, cand.UnitFlags, cand.FlagsExtra, cand.Health, s.factionTemplatesHostile(m.Faction, cand.Faction), s.isTotemGUID(cand.GUID), false, false, cand.Entry, uint32(cand.GUID&0xFFFFFF))
		}
		if s.WorldStore != nil && s.WorldStore.DB != nil {
			rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.map, c.position_x, c.position_y, c.position_z, COALESCE(t.faction, 0), COALESCE(t.unit_flags, 0), COALESCE(t.flags_extra, 0), c.curhealth FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?`, m.Map, float64(m.X)-float64(radius), float64(m.X)+float64(radius), float64(m.Y)-float64(radius), float64(m.Y)+float64(radius))
			if err == nil {
				defer rows.Close()
				for rows.Next() {
					var low, entry, rowMap, faction, unitFlags, flagsExtra, health int64
					var x, y, z float64
					if rows.Scan(&low, &entry, &rowMap, &x, &y, &z, &faction, &unitFlags, &flagsExtra, &health) != nil {
						continue
					}
					guid := creatureWorldGUID(uint32(low), uint32(entry))
					if _, hasMotion := motionGUIDs[guid]; hasMotion || s.spawnPooledOut(spawnTypeCreature, guid) {
						continue
					}
					if uint32(rowMap) != m.Map {
						continue
					}
					accept(guid, float32(x), float32(y), float32(z), uint32(unitFlags), uint32(flagsExtra), uint32(health), s.factionTemplatesHostile(m.Faction, uint32(faction)), s.isTotemGUID(guid), false, false, uint32(entry), uint32(low))
				}
			}
		}
	}
	maxTargets := spell.MaxTargets
	maxTargets += uint32(creatureTotalAuraModifierByAffectMask(s, creatureAuraKeyForMotion(m), spellAuraModMaxAffectedTargets, spell))
	if maxTargets > 0 && uint32(len(targets)) > maxTargets {
		rand.Shuffle(len(targets), func(a, b int) { targets[a], targets[b] = targets[b], targets[a] })
		targets = targets[:maxTargets]
		kept := make(map[uint64]struct{}, len(targets))
		for _, guid := range targets {
			kept[guid] = struct{}{}
		}
		for guid := range legBits {
			if _, ok := kept[guid]; !ok {
				delete(legBits, guid)
			}
		}
	}
	return s.filterCantTargetCrowdControlled(spell, m.Map, m.InstanceID, targets, 0), legBits
}
