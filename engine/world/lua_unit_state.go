package world

import (
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// The Eluna trio HasUnitState / AddUnitState / ClearUnitState
// (UnitMethods.h:562-684) is a direct read / OR / AND-NOT over
// Unit::m_state, so HasUnitState reports true when ANY requested bit is
// present (Unit.h:831: (m_state & f) != 0), and Add/Clear are pure bit
// ops with no SetControlled side effects. Go has no m_state mask, so
// the trio is split: a live leg read from the engine model below, plus
// a script mask (motion.ScriptUnitState, session.scriptUnitState)
// holding bits AddUnitState wrote for states with no live model.
// HasUnitState ORs both halves, so a script-written bit reads back true
// exactly like C++; the live half keeps engine-driven states honest (a
// real cast reads CASTING without any script write, a root aura reads
// ROOT). ClearUnitState clears the script half and, for ROOT on
// creatures, the ScriptRooted gate slot (the C++ single-bit
// convergence: SetRooted and AddUnitState(ROOT) write the same bit).
// It cannot clear a live-held leg — a real cast, an aura, an engaged
// melee swing, a running spline — which parallels the C++ SetControlled
// clear guards (Unit.cpp:11502-11540, clear returns early while the
// aura holds the state); scripts needing a real clear use
// InterruptNonMeleeSpells, aura removal, or AttackStop instead. Player
// AddUnitState(ROOT) is mask-only on purpose: the player rooted slot
// drives SMSG_FORCE_MOVE packets C++ AddUnitState never sends; SetRooted
// is the behavior arm. The _MOVE legs read the live generator legs
// only, never the mask: a script-written CONFUSED bit without a moving
// spline is not a confused movement generator.
//
// UNIT_STATE_* bit values (Unit.h:209-241, Trinity). Ten bits already
// live in conditions.go (Died, MeleeAttacking, Charmed, Stunned, Fleeing,
// InFlight, Root, Confused, Casting, Move) for the CONDITION_UNIT_STATE
// arm; the rest are defined here so the trio covers the full enum.
const (
	unitStateRoaming             = 0x00000010
	unitStateChase               = 0x00000020
	unitStateFocusing            = 0x00000040
	unitStateFollow              = 0x00000200
	unitStateDistracted          = 0x00001000
	unitStateIsolated            = 0x00002000
	unitStateAttackPlayer        = 0x00004000
	unitStatePossessed           = 0x00010000
	unitStateCharging            = 0x00020000
	unitStateJumping             = 0x00040000
	unitStateFollowFormation     = 0x00080000
	unitStateRotating            = 0x00200000
	unitStateEvade               = 0x00400000
	unitStateRoamingMove         = 0x00800000
	unitStateConfusedMove        = 0x01000000
	unitStateFleeingMove         = 0x02000000
	unitStateChaseMove           = 0x04000000
	unitStateFollowMove          = 0x08000000
	unitStateIgnorePathfinding   = 0x10000000
	unitStateFollowFormationMove = 0x20000000
	// unitStateAllErasable is UNIT_STATE_ALL_ERASABLE (Unit.h:258):
	// ALL_STATE_SUPPORTED (Unit.h:243-247) minus IGNORE_PATHFINDING.
	// FOLLOW_FORMATION (0x80000) is supported-list-excluded and the
	// _MOVE bits are included, so this is not a contiguous mask.
	unitStateAllErasable = 0x2FF7FFFF
	// unitStateCannotTurn is UNIT_STATE_CANNOT_TURN (Unit.h:255):
	// LOST_CONTROL | ROTATING | FOCUSING, i.e. CONFUSED | STUNNED |
	// FLEEING | POSSESSED | JUMPING | CHARGING | ROTATING | FOCUSING.
	// FOCUSING reads from the script mask (the spell-focus arm writes
	// it); ROTATING / JUMPING / CHARGING ride the RotateUntil /
	// JumpUntil / ChargeUntil spline windows.
	unitStateCannotTurn = unitStateConfused | unitStateStunned | unitStateFleeing | unitStatePossessed | unitStateJumping | unitStateCharging | unitStateRotating | unitStateFocusing
)

// unitStateFacts is the live-model half of the m_state mask, gathered
// by each surface under its own locks. Unlisted states have no live
// leg and read from the script mask only:
//   - DIED (fake-death aura): no feign-death model on either surface.
//   - ROAMING / FOLLOW / FOLLOW_MOVE / ROAMING_MOVE: no live generator
//     tracking; motion.MoveType is the spawn template (1 random,
//     2 waypoint), not the running generator, and ChaseTX/TY/TZ/TO are
//     a Known-guarded last-position record (reset on pause, MoveChase
//     install, and speed change), so CHASE and CHASE_MOVE are
//     mask-only too — the record alone cannot say a chase is live.
//   - FOCUSING / ISOLATED / IGNORE_PATHFINDING: no live model on
//     either surface (FOCUSING rides the script mask the spell-focus
//     arm writes).
//   - ATTACK_PLAYER (contested PvP, Player.cpp:20727 SetContestedPvP):
//     no contested-PvP model; mapping it to "victim is a player" would
//     misreport ordinary PvE aggro, which never sets it in C++.
//   - IN_FLIGHT on creatures: player-only flight mode; the creature
//     Flying flag is a movement flag, not a taxi.
//   - Player MOVE / EVADE / DISTRACTED / CHASE / FOLLOW_FORMATION and
//     their _MOVE legs: player movement is client-driven, with no
//     server generator state to read.
type unitStateFacts struct {
	Casting             bool
	Rooted              bool
	Stunned             bool
	Confused            bool
	Fleeing             bool
	MeleeAttacking      bool
	Charmed             bool
	Possessed           bool
	Distracted          bool
	Moving              bool
	Rotating            bool
	Jumping             bool
	Charging            bool
	Evading             bool
	InFlight            bool
	FollowFormationMove bool
}

// unitStateLiveMask folds live facts into m_state bits. The _MOVE legs
// pair the live state with the running spline, never the script mask.
func unitStateLiveMask(f unitStateFacts) uint32 {
	var mask uint32
	if f.Casting {
		mask |= unitStateCasting
	}
	if f.Rooted {
		mask |= unitStateRoot
	}
	if f.Stunned {
		mask |= unitStateStunned
	}
	if f.Confused {
		mask |= unitStateConfused
	}
	if f.Fleeing {
		mask |= unitStateFleeing
	}
	if f.MeleeAttacking {
		mask |= unitStateMeleeAttacking
	}
	if f.Charmed {
		mask |= unitStateCharmed
	}
	if f.Possessed {
		mask |= unitStatePossessed
	}
	if f.Distracted {
		mask |= unitStateDistracted
	}
	if f.Moving {
		mask |= unitStateMove
	}
	if f.Rotating {
		mask |= unitStateRotating
	}
	if f.Jumping {
		mask |= unitStateJumping
	}
	if f.Charging {
		mask |= unitStateCharging
	}
	if f.Evading {
		mask |= unitStateEvade
	}
	if f.InFlight {
		mask |= unitStateInFlight
	}
	if f.Fleeing && f.Moving {
		mask |= unitStateFleeingMove
	}
	if f.Confused && f.Moving {
		mask |= unitStateConfusedMove
	}
	if f.FollowFormationMove {
		mask |= unitStateFollowFormationMove
	}
	return mask
}

// creatureUnitStateHas is the creature half of HasUnitState. Aura reads
// lock auraMu internally and release before motionMu is taken, so no
// lock order is nested. The live legs: CASTING from the CastingUntil
// window the combat tick gates on (the pending-inline window stamps
// CastingUntil at schedule, so no second read is needed); ROOT from
// ScriptRooted or a MOD_ROOT aura; STUNNED / CONFUSED / FLEEING from
// their MOD_* auras (the victimIsControlled 5/7/12 set) plus the
// FleeingUntil / Fleeing legs for the timed and untimed fear
// generators and the Confused latch for the script confused
// generator; MELEE_ATTACKING from the engaged combat pair
// (Unit::Attack, Unit.cpp:5691-5723, sets it on melee engage); CHARMED
// from MOD_CHARM / MOD_AOE_CHARM; POSSESSED from motion.Possessed
// (the CHARM_TYPE_POSSESS marker, Unit.cpp:11886 AddUnitState) or a
// live MOD_POSSESS aura — the marker covers possess-pet (aura 128,
// which sets no MOD_POSSESS aura) and the aura covers a creature-cast
// MOD_POSSESS charm-fallback that never took the possess arm;
// DISTRACTED from the EffectDistract hold; MOVE / EVADE from the
// spline and evade flags; FOLLOW_FORMATION from the formation pull.
func (s *Server) creatureUnitStateHas(m *creatureMotion, requested uint32) bool {
	if s == nil || m == nil {
		return false
	}
	key := creatureAuraKeyForMotion(m)
	stunned := s.creatureHasAuraType(key, spellAuraModStun)
	confused := s.creatureHasAuraType(key, spellAuraModConfuse)
	feared := s.creatureHasAuraType(key, spellAuraModFear)
	rootedAura := s.creatureHasAuraType(key, spellAuraModRoot)
	charmed := s.creatureHasAuraType(key, spellAuraCharm) || s.creatureHasAuraType(key, spellAuraAoeCharm)
	possessedAura := s.creatureHasAuraType(key, spellAuraModPossess)
	now := time.Now()
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	facts := unitStateFacts{
		Casting:             now.Before(m.CastingUntil),
		Rooted:              m.ScriptRooted || rootedAura,
		Stunned:             stunned || m.ScriptStunned,
		Confused:            confused || m.Confused,
		Fleeing:             feared || now.Before(m.FleeingUntil) || m.Fleeing,
		MeleeAttacking:      m.TargetGUID != 0 && !m.MeleeAttackSuppressed,
		Charmed:             charmed,
		Possessed:           m.Possessed || possessedAura,
		Distracted:          now.Before(m.DistractedUntil),
		Moving:              m.Moving,
		Rotating:            !m.RotateUntil.IsZero() && now.Before(m.RotateUntil),
		Jumping:             now.Before(m.JumpUntil),
		Charging:            now.Before(m.ChargeUntil),
		Evading:             m.Evading,
		FollowFormationMove: m.FormationActive && m.Moving && m.ScriptMoveType == movementGeneratorFormation,
	}
	return (unitStateLiveMask(facts)|m.ScriptUnitState)&requested != 0
}

// creatureCannotTurn is the Unit::SetInFront gate (Unit.cpp:13663-13667):
// HasUnitState(UNIT_STATE_CANNOT_TURN).
func (s *Server) creatureCannotTurn(m *creatureMotion) bool {
	return s.creatureUnitStateHas(m, unitStateCannotTurn)
}

// creatureUnitStateAdd is the creature half of AddUnitState: a pure
// mask OR, plus the ROOT gate slot (see the file header: the C++
// single-bit convergence for SetRooted / AddUnitState(ROOT)).
func (s *Server) creatureUnitStateAdd(m *creatureMotion, add uint32) {
	if s == nil || m == nil {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	m.ScriptUnitState |= add
	if add&unitStateRoot != 0 {
		m.ScriptRooted = true
		m.MoveRootBitCleared = false
	}
	if add&unitStateStunned != 0 {
		m.ScriptStunned = true
	}
}

// creatureUnitStateClear is the creature half of ClearUnitState: a pure
// mask AND-NOT, plus the ROOT gate slot clear.
func (s *Server) creatureUnitStateClear(m *creatureMotion, clear uint32) {
	if s == nil || m == nil {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	m.ScriptUnitState &^= clear
	if clear&unitStateRoot != 0 {
		m.ScriptRooted = false
	}
	if clear&unitStateStunned != 0 {
		m.ScriptStunned = false
	}
}

// playerUnitStateLive is the player half of the live leg: CASTING from
// s.activeCast (the IsCasting twin); ROOT from the session rooted slot
// or a MOD_ROOT aura; STUNNED / CONFUSED / FLEEING / CHARMED /
// POSSESSED from their MOD_* auras (no player-charmer model exists
// to derive it from — a possessed player carries no motion marker,
// so the aura read is the only leg; carried); MELEE_ATTACKING from the session
// attack target; IN_FLIGHT from the live TaxiPath flag (the in-tree
// flight gate combat.go uses); MOVE from the in-flight script spline
// stamp (Unit::_ExitVehicle, Unit.cpp:13204, AddUnitState(UNIT_STATE_MOVE)
// ahead of the exit spline launch — any MoveSpline sets it, so the
// charge / jump / script-Move legs ride the same stamp). The session
// has no formation, evade, or distract state, so those legs stay
// mask-only. IsStopped / IsMoving deliberately stay ack-driven
// (lua_player.go): C++ Unit::isMoving reads movement flags, not the
// state bit, and IsStopped reads only the generator *_MOVE bits
// (Unit.h:1557, :250), never the plain MOVE bit.
func (s *session) playerUnitStateLive() uint32 {
	if s == nil {
		return 0
	}
	s.castMu.Lock()
	// Unit::SetCurrentCastSpell adds UNIT_STATE_CASTING for channeled
	// spells too (Unit.cpp:3107), and it persists through the channel.
	casting := s.activeCast != nil || (s.activeChannel != nil && !s.activeChannel.Stopped)
	s.castMu.Unlock()
	_, scriptMoving := s.playerScriptMoveTypeNow()
	facts := unitStateFacts{
		Casting:        casting,
		Rooted:         s.rooted || s.hasAuraType(spellAuraModRoot),
		Stunned:        s.hasAuraType(spellAuraModStun),
		Confused:       s.hasAuraType(spellAuraModConfuse),
		Fleeing:        s.hasAuraType(spellAuraModFear),
		MeleeAttacking: s.attackTarget != 0 && !s.meleeAttackSuppressed,
		Charmed:        s.hasAuraType(spellAuraCharm) || s.hasAuraType(spellAuraAoeCharm),
		Possessed:      s.hasAuraType(spellAuraModPossess),
		Moving:         scriptMoving,
		InFlight:       s.player != nil && s.player.TaxiPath != "",
	}
	return unitStateLiveMask(facts)
}

// playerUnitStateHas / playerUnitStateAdd / playerUnitStateClear are the
// player halves of the trio; Add/Clear touch only the session mask
// (see the file header for why player ROOT writes no live slot).
func (s *session) playerUnitStateHas(requested uint32) bool {
	if s == nil {
		return false
	}
	return (s.playerUnitStateLive()|s.scriptUnitState)&requested != 0
}

func (s *session) playerUnitStateAdd(add uint32) {
	if s == nil {
		return
	}
	s.scriptUnitState |= add
}

func (s *session) playerUnitStateClear(clear uint32) {
	if s == nil {
		return
	}
	s.scriptUnitState &^= clear
}

// unitStateCanFreeMoveMask is the HasUnitState mask of
// Unit::CanFreeMove (Unit.cpp:9533-9537).
const unitStateCanFreeMoveMask = unitStateConfused | unitStateFleeing | unitStateInFlight |
	unitStateRoot | unitStateStunned | unitStateDistracted

// canFreeMoveGUID is Unit::CanFreeMove (Unit.cpp:9533-9537) for a
// target GUID: no CONFUSED/FLEEING/IN_FLIGHT/ROOT/STUNNED/DISTRACTED
// state and an empty owner GUID (UNIT_FIELD_SUMMONEDBY, Unit.h:1147 —
// pets/minions/spell-summons always fail). Unresolvable GUIDs (GOs,
// corpses) pass: CheckTarget only runs the arm on unit targets.
func (s *Server) canFreeMoveGUID(mapID, instanceID uint32, guid uint64) bool {
	if s == nil || guid == 0 {
		return true
	}
	if ts := s.findSessionByGUID(guid); ts != nil && ts.player != nil {
		return !ts.playerUnitStateHas(unitStateCanFreeMoveMask) && ts.player.SummonedByGUID == 0
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		return !s.creatureUnitStateHas(m, unitStateCanFreeMoveMask) && m.OwnerGUID == 0
	}
	return true
}

// filterCantTargetCrowdControlled is the implicit-target arm of
// SpellInfo::CheckTarget (SpellInfo.cpp:1718-1720): a
// SPELL_ATTR6_CANT_TARGET_CROWD_CONTROLLED spell's implicit
// (chain/area/cone/entry) targets must CanFreeMove. keepGUID is the
// explicit unit target, whose own leg runs implicit=false and is
// exempt. Session collectors apply this at their return (after their
// internal MaxAffectedTargets cap — C++ caps after the check, a
// residual ordering delta); creature wrappers filter before the cap.
func (s *Server) filterCantTargetCrowdControlled(spell wotlk.Spell, mapID, instanceID uint32, targets []uint64, keepGUID uint64) []uint64 {
	if s == nil || spell.AttributesEx6&spellAttr6CantTargetCrowdControlled == 0 || len(targets) == 0 {
		return targets
	}
	kept := targets[:0]
	for _, guid := range targets {
		if guid == keepGUID || s.canFreeMoveGUID(mapID, instanceID, guid) {
			kept = append(kept, guid)
		}
	}
	return kept
}

// filterCantTargetCrowdControlledPlayers is the []*playerPos twin.
func (s *Server) filterCantTargetCrowdControlledPlayers(spell wotlk.Spell, mapID, instanceID uint32, targets []*playerPos, keepGUID uint64) []*playerPos {
	if s == nil || spell.AttributesEx6&spellAttr6CantTargetCrowdControlled == 0 || len(targets) == 0 {
		return targets
	}
	kept := targets[:0]
	for _, hit := range targets {
		if hit == nil || hit.GUID == keepGUID || s.canFreeMoveGUID(mapID, instanceID, hit.GUID) {
			kept = append(kept, hit)
		}
	}
	return kept
}
