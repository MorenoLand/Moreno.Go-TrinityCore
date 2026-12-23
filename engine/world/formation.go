package world

import (
	"context"
	"math"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// This file bridges the creature formation system: FormationMgr /
// CreatureGroup (src/server/game/Entities/Creature/CreatureGroups.cpp) and
// FormationMovementGenerator
// (src/server/game/Movement/MovementGenerators/FormationMovementGenerator.cpp).
// creature_formations rows previously had a write path only (the
// WORLD_INS_CREATURE_FORMATION statement); nothing ever read them.

const flagIdleInFormation = 0x200   // GroupAIFlags::FLAG_IDLE_IN_FORMATION (CreatureGroups.h): member follows the leader when pathing idly
const flagMembersAssistLeader = 0x1 // GroupAIFlags::FLAG_MEMBERS_ASSIST_LEADER (CreatureGroups.h): members engage when the leader engages
const flagLeaderAssistsMember = 0x2 // GroupAIFlags::FLAG_LEADER_ASSISTS_MEMBER (CreatureGroups.h): the leader engages when a member engages

// formationGroupKey scopes CreatureGroup::_formed to one map instance:
// the C++ group lives in Map::CreatureGroupHolder (CreatureGroups.cpp:
// 44-68), so the same leader spawn in two instances forms independently.
type formationGroupKey struct {
	mapID, instanceID, leaderLow uint32
}

type formationRow struct {
	leaderGUID uint32
	dist       float32
	angle      float32
	groupAI    uint32
	point1     uint32
	point2     uint32
}

// ensureFormationsLoaded mirrors FormationMgr::LoadCreatureFormations
// (CreatureGroups.cpp:101-135): SELECT leaderGUID, memberGUID, dist, angle,
// groupAI, point_1, point_2 FROM creature_formations ORDER BY leaderGUID.
// Runs once; a missing table or missing point_1/point_2 columns falls back
// to the 5-column shape rather than failing the motion tick.
func (s *Server) ensureFormationsLoaded(ctx context.Context) {
	s.formationMu.RLock()
	if s.formationLoaded {
		s.formationMu.RUnlock()
		return
	}
	s.formationMu.RUnlock()

	s.formationMu.Lock()
	defer s.formationMu.Unlock()
	if s.formationLoaded {
		return
	}
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		// Not loaded yet: C++ loads once at World startup
		// (World.cpp:2011) with the DB up; a nil store here is a
		// startup-order artifact, so retry on the next use instead
		// of latching formations off for the process.
		return
	}
	s.formationLoaded = true
	s.formationRows = make(map[uint32]formationRow)
	s.formationLeaders = make(map[uint32][]uint32)
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT leaderGUID, memberGUID, dist, angle, groupAI, point_1, point_2 FROM creature_formations ORDER BY leaderGUID")
	wide := true
	if err != nil {
		wide = false
		rows, err = s.WorldStore.DB.QueryContext(ctx, "SELECT leaderGUID, memberGUID, dist, angle, groupAI FROM creature_formations ORDER BY leaderGUID")
		if err != nil {
			if s.Logger != nil {
				s.Logger.Info(">>  Loaded 0 creatures in formations. DB table `creature_formations` is empty!")
			}
			return
		}
	}
	defer rows.Close()
	// LoadCreatureFormations (CreatureGroups.cpp:131-142): rows naming
	// a leader or member spawn id with no creature spawn data are
	// rejected. The spawn-id set is the GetCreatureData twin.
	spawnIDs := make(map[uint32]bool)
	if spawnRows, spawnErr := s.WorldStore.DB.QueryContext(ctx, "SELECT guid FROM creature"); spawnErr == nil {
		for spawnRows.Next() {
			var guid uint64
			if spawnRows.Scan(&guid) == nil {
				spawnIDs[uint32(guid)] = true
			}
		}
		spawnRows.Close()
	}
	count := 0
	for rows.Next() {
		var leaderGUID, memberGUID, groupAI, point1, point2 uint64
		var dist, angle float64
		var scanErr error
		if wide {
			scanErr = rows.Scan(&leaderGUID, &memberGUID, &dist, &angle, &groupAI, &point1, &point2)
		} else {
			scanErr = rows.Scan(&leaderGUID, &memberGUID, &dist, &angle, &groupAI)
		}
		if scanErr != nil {
			continue
		}
		low := uint32(memberGUID)
		if len(spawnIDs) > 0 && !spawnIDs[uint32(leaderGUID)] {
			if s.Logger != nil {
				s.Logger.Error("creature_formations table leader guid incorrect (not exist)", "leaderGUID", leaderGUID)
			}
			continue
		}
		if len(spawnIDs) > 0 && !spawnIDs[low] {
			if s.Logger != nil {
				s.Logger.Error("creature_formations table member guid incorrect (not exist)", "memberGUID", memberGUID)
			}
			continue
		}
		// LoadCreatureFormations (CreatureGroups.cpp:122-125): a leader
		// row carries no dist/angle of its own, and a member angle is
		// stored in degrees and read in radians. point_1/point_2 are
		// GetUInt16 (:128).
		followDist, followAngle := float32(dist), float32(angle)
		if uint32(leaderGUID) == low {
			followDist, followAngle = 0, 0
		} else {
			followAngle = float32(angle * math.Pi / 180)
		}
		// _creatureGroupMap.emplace (CreatureGroups.cpp:146): a
		// duplicate memberGUID keeps the FIRST row (ORDER BY
		// leaderGUID); later rows neither overwrite nor join a
		// second leader's roster. The count still includes them
		// (:147), like C++.
		if _, dup := s.formationRows[low]; !dup {
			s.formationRows[low] = formationRow{leaderGUID: uint32(leaderGUID), dist: followDist, angle: followAngle, groupAI: uint32(groupAI), point1: uint32(uint16(point1)), point2: uint32(uint16(point2))}
			s.formationLeaders[uint32(leaderGUID)] = append(s.formationLeaders[uint32(leaderGUID)], low)
		}
		count++
	}
	// LoadCreatureFormations (CreatureGroups.cpp:148-162): a leader with
	// no row of its own carries no formation — every row naming it drops,
	// and its roster key goes with it.
	for low, row := range s.formationRows {
		if _, ok := s.formationRows[row.leaderGUID]; !ok {
			delete(s.formationRows, low)
		}
	}
	for leader := range s.formationLeaders {
		if _, ok := s.formationRows[leader]; !ok {
			delete(s.formationLeaders, leader)
		}
	}
	if s.Logger != nil {
		s.Logger.Info("Loaded creatures in formations", "count", count)
	}
}

func (s *Server) formationRowFor(memberLow uint32) (formationRow, bool) {
	s.formationMu.RLock()
	defer s.formationMu.RUnlock()
	row, ok := s.formationRows[memberLow]
	return row, ok
}

// addFormationRow mirrors FormationMgr::AddFormationMember
// (CreatureGroups.cpp:179-190): _creatureGroupMap.emplace keeps any
// existing row for the member (the command's new leader is ignored
// live when the member already has a row), and the roster gains the
// member at most once.
func (s *Server) addFormationRow(memberLow uint32, row formationRow) {
	s.formationMu.Lock()
	defer s.formationMu.Unlock()
	if s.formationRows == nil {
		s.formationRows = make(map[uint32]formationRow)
		s.formationLeaders = make(map[uint32][]uint32)
	}
	if _, ok := s.formationRows[memberLow]; ok {
		return
	}
	s.formationRows[memberLow] = row
	for _, low := range s.formationLeaders[row.leaderGUID] {
		if low == memberLow {
			return
		}
	}
	s.formationLeaders[row.leaderGUID] = append(s.formationLeaders[row.leaderGUID], memberLow)
}

// formationRosterContains reports live group membership: the member low
// is on the leader's roster (CreatureGroup::_members). The info row
// alone does not prove membership — RemoveMember never touches the
// info map (CreatureGroups.cpp:217-223).
func (s *Server) formationRosterContains(leaderLow, memberLow uint32) bool {
	s.formationMu.RLock()
	defer s.formationMu.RUnlock()
	for _, low := range s.formationLeaders[leaderLow] {
		if low == memberLow {
			return true
		}
	}
	return false
}

// loadFormationRow restores one creature_formations row by member spawn id
// (FormationMgr::LoadCreatureFormations, CreatureGroups.cpp:101-135, single-row
// form) for a member the bulk loader never saw — a command-added row
// inserted after the load, or a row the loader's spawn validation
// skipped while the spawn table was unreadable. Loaded like
// ensureFormationsLoaded — degrees to radians, leader rows zeroed,
// orphan leaders refused — with the same narrow-table fallback when
// point_1/point_2 are absent.
func (s *Server) loadFormationRow(ctx context.Context, memberLow uint32) (formationRow, bool) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return formationRow{}, false
	}
	var leaderGUID, groupAI, point1, point2 uint64
	var dist, angle float64
	err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT leaderGUID, dist, angle, groupAI, point_1, point_2 FROM creature_formations WHERE memberGUID = ? ORDER BY leaderGUID", memberLow).Scan(&leaderGUID, &dist, &angle, &groupAI, &point1, &point2)
	if err != nil {
		err = s.WorldStore.DB.QueryRowContext(ctx, "SELECT leaderGUID, dist, angle, groupAI FROM creature_formations WHERE memberGUID = ? ORDER BY leaderGUID", memberLow).Scan(&leaderGUID, &dist, &angle, &groupAI)
		if err != nil {
			return formationRow{}, false
		}
	}
	// Same loader legs as ensureFormationsLoaded (CreatureGroups.cpp:
	// 122-125, 148-162): degrees to radians, leader rows zeroed, and a
	// member of a leader with no row of its own loads nothing. The
	// orphan check reads the DB, not the in-memory map, so a member
	// still re-adds while its leader is boarded out of the group.
	followDist, followAngle := float32(dist), float32(angle)
	if uint32(leaderGUID) == memberLow {
		followDist, followAngle = 0, 0
	} else {
		followAngle = float32(angle * math.Pi / 180)
	}
	var leaderSelf int
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM creature_formations WHERE leaderGUID = ? AND memberGUID = ?", leaderGUID, leaderGUID).Scan(&leaderSelf); err != nil || leaderSelf == 0 {
		return formationRow{}, false
	}
	// GetCreatureData validation (CreatureGroups.cpp:131-142): the
	// single-row reload refuses spawns the bulk loader would reject.
	var spawnCount int
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM creature WHERE guid IN (?, ?)", leaderGUID, memberLow).Scan(&spawnCount); err == nil {
		want := 2
		if uint32(leaderGUID) == memberLow {
			want = 1
		}
		if spawnCount < want {
			return formationRow{}, false
		}
	}
	return formationRow{leaderGUID: uint32(leaderGUID), dist: followDist, angle: followAngle, groupAI: uint32(groupAI), point1: uint32(uint16(point1)), point2: uint32(uint16(point2))}, true
}

// searchFormation mirrors Creature::SearchFormation (Creature.cpp:340-351),
// called from Creature::AddToWorld (:295): a creature with a DB spawn id
// re-joins its formation group on (re)spawn. The join is
// FormationMgr::AddCreatureToGroup (CreatureGroups.cpp:41-83): the row's
// leader group gains the member, or a new group forms. Temp summons never
// carry a spawn id (IsSummon gate, :341-342): the flag is stamped only after
// motionFor returns (lua_creature_events.go:179), so the dynamic-low floor
// is the operative guard here — summon lows start at 2000000
// (totems.go nextDynamicCreatureLowGUID), below which DB spawn ids live
// (creaturemotion.go:8772 states the same split). A roster listing already
// present (dynamic-spawn dedup, CreatureGroups.cpp:52-64) is not duplicated,
// and no per-motion state is set: the member only moves when the leader
// pulls it (LeaderStartedMoving).
func (s *Server) searchFormation(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil || motion.IsTempSummon {
		return
	}
	memberLow := uint32(motion.GUID & 0x00FFFFFF)
	if memberLow == 0 || memberLow >= 2000000 {
		return
	}
	s.ensureFormationsLoaded(ctx)
	row, ok := s.formationRowFor(memberLow)
	if !ok {
		var loaded bool
		row, loaded = s.loadFormationRow(ctx, memberLow)
		if !loaded {
			return
		}
	}
	s.formationMu.Lock()
	defer s.formationMu.Unlock()
	if _, ok := s.formationRows[memberLow]; !ok {
		s.formationRows[memberLow] = row
	}
	members := s.formationLeaders[row.leaderGUID]
	for _, low := range members {
		if low == memberLow {
			return
		}
	}
	s.formationLeaders[row.leaderGUID] = append(members, memberLow)
}

// isLiveFormationLeader reports whether the spawn low still belongs to a
// formation as its leader: the info row exists, names this low as leader,
// and the live roster still lists it. C++'s m_formation pointer plus
// CreatureGroup::IsLeader (Creature.cpp:354-359, :361-369) in one test; a
// leader boarded out of its group (strip 56 removeFormationMember) fails the
// roster leg even though its cached info row survives (and U4 restores it on
// respawn, when membership legitimately returns).
func (s *Server) isLiveFormationLeader(leaderLow uint32) bool {
	// IsLeader is pointer equality (CreatureGroups.h): a leader whose
	// own info row names a different leader (nested formation) still
	// leads its group — the loader purge only checks row presence
	// (CreatureGroups.cpp:150), never self-naming.
	if _, ok := s.formationRowFor(leaderLow); !ok {
		return false
	}
	s.formationMu.RLock()
	defer s.formationMu.RUnlock()
	for _, low := range s.formationLeaders[leaderLow] {
		if low == leaderLow {
			return true
		}
	}
	return false
}

// formationIsFormed reports CreatureGroup::_formed for a leader low
// (CreatureGroups.cpp:262-278): set by FormationReset(false) on the
// leader's Motion_Initialize, cleared by FormationReset(true) when the
// leader dies.
func (s *Server) formationIsFormed(mapID, instanceID, leaderLow uint32) bool {
	s.formationMu.RLock()
	defer s.formationMu.RUnlock()
	return s.formationFormed != nil && s.formationFormed[formationGroupKey{mapID, instanceID, leaderLow}]
}

// formationReset mirrors CreatureGroup::FormationReset
// (CreatureGroups.cpp:262-278), reached from Creature::Motion_Initialize
// (Creature.cpp:1089-1098, dismiss=false) and from
// Creature::setDeathState JUST_DIED (Creature.cpp:2104-2107,
// dismiss=true). Every live non-leader roster member either waits idle
// for the leader's order (MoveIdle) or resumes its default movement
// (MotionMaster()->Initialize()); _formed flips with the arm. Members
// mid-leg keep the in-flight atomic spline — C++ cancels the generator
// outright, which the atomic-spline model cannot express (the same
// documented delta as the leader-dead arm in stepFormationMember);
// the hold or release applies once the leg arrives.
func (s *Server) formationReset(ctx context.Context, mapID, instanceID uint32, leaderGUID uint64, dismiss bool) {
	if s == nil || leaderGUID == 0 {
		return
	}
	leaderLow := uint32(leaderGUID & 0x00FFFFFF)
	if !s.isLiveFormationLeader(leaderLow) {
		return
	}
	s.ensureFormationsLoaded(ctx)
	s.formationMu.RLock()
	memberLows := append([]uint32(nil), s.formationLeaders[leaderLow]...)
	s.formationMu.RUnlock()
	s.formationMu.Lock()
	if s.formationFormed == nil {
		s.formationFormed = make(map[formationGroupKey]bool)
	}
	if dismiss {
		delete(s.formationFormed, formationGroupKey{mapID, instanceID, leaderLow})
	} else {
		s.formationFormed[formationGroupKey{mapID, instanceID, leaderLow}] = true
	}
	s.formationMu.Unlock()
	s.motionMu.Lock()
	motions := s.motionMapLocked(mapID, instanceID)
	for _, low := range memberLows {
		if low == leaderLow {
			continue
		}
		for guid, m := range motions {
			if uint32(guid&0x00FFFFFF) != low {
				continue
			}
			if m == nil || m.Health == 0 {
				break
			}
			m.FormationActive = false
			if dismiss {
				m.FormationIdle = false
				m.FormationLeadGUID = 0
			} else {
				m.FormationIdle = true
				m.FormationLeadGUID = leaderGUID
			}
			break
		}
	}
	s.motionMu.Unlock()
}

// formationMotionInitialize mirrors Creature::Motion_Initialize
// (Creature.cpp:1089-1098), reached from AIM_Create (:1066) on spawn
// and from setDeathState JUST_RESPAWNED (:2150) on respawn: a formation
// leader's init idles its live members and forms the group, while a
// non-leader member of an already-formed group waits idle for the
// leader's order instead of starting its default movement. A member
// whose group was never formed (leader dead or never spawned) starts
// its default movement, as in C++.
func (s *Server) formationMotionInitialize(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil || motion.IsTempSummon {
		return
	}
	memberLow := uint32(motion.GUID & 0x00FFFFFF)
	if memberLow == 0 || memberLow >= 2000000 {
		return
	}
	s.ensureFormationsLoaded(ctx)
	row, ok := s.formationRowFor(memberLow)
	if !ok {
		return
	}
	if memberLow == row.leaderGUID {
		s.formationReset(ctx, motion.Map, motion.InstanceID, motion.GUID, false)
		return
	}
	// A member removed from its group (vehicle boarding) has no
	// m_formation in C++: Motion_Initialize runs the default
	// movement, never the idle hold. The info row survives removal,
	// so membership is the roster leg.
	if !s.formationRosterContains(row.leaderGUID, memberLow) {
		s.motionMu.Lock()
		motion.FormationActive = false
		motion.FormationIdle = false
		motion.FormationLeadGUID = 0
		s.motionMu.Unlock()
		return
	}
	if !s.formationIsFormed(motion.Map, motion.InstanceID, row.leaderGUID) {
		// Not formed (leader dead or never spawned): C++ runs
		// MotionMaster()->Initialize() — a stale idle hold from
		// before the member's death (FormationReset skips dead
		// members) must not survive the respawn.
		s.motionMu.Lock()
		motion.FormationActive = false
		motion.FormationIdle = false
		motion.FormationLeadGUID = 0
		s.motionMu.Unlock()
		return
	}
	var leaderGUID uint64
	s.motionMu.Lock()
	for guid, m := range s.motionMapLocked(motion.Map, motion.InstanceID) {
		if uint32(guid&0x00FFFFFF) == row.leaderGUID && m != nil {
			leaderGUID = m.GUID
			break
		}
	}
	// MoveIdle wait-for-order: a stale FormationActive from before
	// the death would formation-follow immediately instead.
	motion.FormationActive = false
	motion.FormationIdle = true
	motion.FormationLeadGUID = leaderGUID
	s.motionMu.Unlock()
}

// removeFormationMember mirrors CreatureGroup::RemoveMember
// (CreatureGroups.cpp:217-223), reached from Unit::_EnterVehicle
// (Unit.cpp:13109-13115): a player boarding a creature-base vehicle
// that is part of a formation removes the base from its formation —
// the member leaves the group and its formation pointer clears, so
// it no longer assists the leader or follows it. The remaining
// members keep their rows: C++ nulls only the leader pointer when
// the removed member is the leader, and MemberEngagingTarget still
// runs over the members left in the group. Runtime-only, matching
// C++ (the DB row stays; a respawn re-adds through
// FormationMgr::AddCreatureToGroup).
func (s *Server) removeFormationMember(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.ensureFormationsLoaded(ctx)
	memberLow := uint32(motion.GUID & 0x00FFFFFF)
	s.formationMu.Lock()
	row, ok := s.formationRows[memberLow]
	if !ok {
		s.formationMu.Unlock()
		return
	}
	// RemoveMember (CreatureGroups.cpp:217-223) never touches the
	// FormationMgr info map: the row stays, so a respawn re-joins the
	// original group through SearchFormation and a command re-add
	// emplaces nothing. Only live roster membership ends.
	members := s.formationLeaders[row.leaderGUID]
	kept := members[:0]
	for _, low := range members {
		if low != memberLow {
			kept = append(kept, low)
		}
	}
	if len(kept) == 0 {
		delete(s.formationLeaders, row.leaderGUID)
		// The group object dies with its last member
		// (FormationMgr::RemoveCreatureFromGroup, CreatureGroups.cpp:
		// 79-94): a later respawn forms a fresh unformed group. The
		// roster is global by leader low, so every instance's
		// formed latch for the leader goes with it.
		for key := range s.formationFormed {
			if key.leaderLow == row.leaderGUID {
				delete(s.formationFormed, key)
			}
		}
	} else {
		s.formationLeaders[row.leaderGUID] = kept
	}
	s.formationMu.Unlock()
	// Creature::SetFormation(nullptr) twin: the live formation state
	// clears so the step tick stops pulling the base into formation
	// movement (stepFormationMember keys off FormationLeadGUID) and
	// the idle hold cannot suppress its movement forever — no leader
	// pull or dismiss will ever reach a removed member.
	s.motionMu.Lock()
	motion.FormationActive = false
	motion.FormationIdle = false
	motion.FormationLeadGUID = 0
	s.motionMu.Unlock()
}

// memberEngagingTarget bridges CreatureGroup::MemberEngagingTarget
// (CreatureGroups.cpp:226-260), reached via Creature::AtEngage
// (Creature.cpp:3431-3453) on a fresh engagement. When a formation
// member engages a target, live formation members assist per the
// engager row's GroupAI: FLAG_MEMBERS_ASSIST_LEADER (0x1) makes
// members engage when the leader engages; FLAG_LEADER_ASSISTS_MEMBER
// (0x2) makes the leader engage when a member engages
// (FLAG_MEMBERS_ASSIST_MEMBER, 0x3, is both). The target is any Unit
// in C++ — player, creature, pet, or vehicle base. Each assist is
// Unit::EngageWithTarget (Unit.cpp:8429-8438): a zero-threat seed
// (list-less members take plain SetInCombatWith), and a freshly
// engaged member runs its own AtEngage + JustEngagedWith legs.
// Assisted engages never cascade: C++'s _engaging guard
// (CreatureGroups.cpp:229-231) blocks the recursive
// MemberEngagingTarget, and this loop never recurses. An
// already-engaged member only gains the threat entry — no retarget,
// no attack-start broadcast (victim reselection keeps its victim).
func (s *Server) memberEngagingTarget(ctx context.Context, motion *creatureMotion, targetGUID uint64) {
	if s == nil || motion == nil || targetGUID == 0 {
		return
	}
	// A trigger runs NullCreatureAI, whose JustStartedThreateningMe /
	// JustEnteredCombat are empty (PassiveAI.h:57-58): it never
	// AtEngages, so it never calls MemberEngagingTarget.
	if motion.FlagsExtra&creatureFlagExtraTrigger != 0 {
		return
	}
	s.ensureFormationsLoaded(ctx)
	memberLow := uint32(motion.GUID & 0x00FFFFFF)
	row, ok := s.formationRowFor(memberLow)
	if !ok || row.groupAI == 0 {
		return
	}
	leaderLow := row.leaderGUID
	// AtEngage gates on GetFormation(): an engager removed from its
	// group (vehicle boarding) assists nobody, info row or not.
	if !s.formationRosterContains(leaderLow, memberLow) {
		return
	}
	if memberLow == leaderLow {
		if row.groupAI&flagMembersAssistLeader == 0 {
			return
		}
	} else if row.groupAI&flagLeaderAssistsMember == 0 {
		return
	}
	// Resolve the target Unit: a player session or a creature motion
	// on the engager's map instance, alive either way.
	targetSess := s.findSessionByGUID(targetGUID)
	var targetVM *creatureMotion
	if targetSess != nil && targetSess.player != nil {
		if targetSess.player.Health == 0 || targetSess.player.Map != motion.Map || targetSess.player.InstanceID != motion.InstanceID {
			return
		}
	} else {
		targetSess = nil
		targetVM = s.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID)
		if targetVM == nil || targetVM.Health == 0 {
			return
		}
	}
	s.formationMu.RLock()
	memberLows := append([]uint32(nil), s.formationLeaders[leaderLow]...)
	s.formationMu.RUnlock()
	// Collect candidate motions first: the IsValidAttackTarget
	// friendly leg (engageFriendly) must run outside motionMu.
	var candidates []*creatureMotion
	s.motionMu.Lock()
	motions := s.motionMapLocked(motion.Map, motion.InstanceID)
	for _, low := range memberLows {
		var member *creatureMotion
		for guid, m := range motions {
			if uint32(guid&0x00FFFFFF) == low {
				member = m
				break
			}
		}
		if member == nil || member == motion || member.Health == 0 {
			continue
		}
		isLeader := low == leaderLow
		if !((!isLeader && row.groupAI&flagMembersAssistLeader != 0) || (isLeader && row.groupAI&flagLeaderAssistsMember != 0)) {
			continue
		}
		candidates = append(candidates, member)
	}
	s.motionMu.Unlock()
	friendly := make(map[*creatureMotion]bool, len(candidates))
	for _, member := range candidates {
		friendly[member] = s.engageFriendly(member, targetSess, targetVM)
	}
	var engaged []*creatureMotion
	s.motionMu.Lock()
	for _, member := range candidates {
		if member.Health == 0 {
			continue
		}
		// IsValidAttackTarget (Object.cpp:2930-3085) legs with Go
		// models: raid-unit members never attack (:3055-3057), a
		// creature target's non-attackable flag set, and the
		// friendly-either-way leg via engageFriendly below (outside
		// the lock it cannot run, so it is precomputed per member
		// in the friendly map). Stealth/phase/sanctuary legs stay
		// residual; CanBeginCombat inside creatureAddThreat covers
		// dead/GM/phase/evading/NO_COMBAT.
		if member.TypeFlags&creatureTypeFlagTreatAsRaidUnit != 0 || friendly[member] {
			continue
		}
		if targetVM != nil && targetVM.UnitFlags&(unitFlagNotSelectable|unitFlagNonAttackable|unitFlagTaxiFlight|unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 {
			continue
		}
		if member.ThreatMgr == nil {
			member.ThreatMgr = NewThreatManager(member)
		}
		fresh := !member.Engaged
		s.creatureAddThreat(member, targetGUID, 0.0, true, targetSess, targetVM)
		if !member.ThreatMgr.HasThreatEntry(targetGUID) {
			// EngageWithTarget's list-less arm (Unit.cpp:8437):
			// plain SetInCombatWith, with JustEnteredCombat for
			// pet/possessed AIs. A refused CanBeginCombat pair
			// (friendly/GM/dead) also lands here with no entry —
			// the friendly pre-filter already removed those, and
			// a list-less member is the remaining shape.
			if motionCanHaveThreatList(member) || member.Evading || (targetSess != nil && sessionIsGameMasterOn(targetSess)) {
				continue
			}
			if fresh {
				creatureAtEngage(member)
			}
			member.InCombat = true
			if fresh {
				engaged = append(engaged, member)
			}
			continue
		}
		if !fresh {
			// Already engaged: the 0-threat entry is the whole
			// assist (Unit.cpp:8434-8435).
			continue
		}
		creatureAtEngage(member)
		if member.BossAI == nil {
			member.BossAI = getBossAIForCreature(member, member.ScriptName)
		}
		victim := member.ThreatMgr.GetCurrentVictim()
		if victim == 0 {
			victim = targetGUID
		}
		member.TargetGUID = victim
		member.InCombat = true
		member.Moving = false
		if member.BossAI != nil {
			if targetSess != nil {
				s.beginInstanceEncounter(member, targetSess.player)
			}
			member.Active = true
			member.BossAI.OnAggro(ctx, s, member, targetGUID)
		}
		if !s.isVehicleAI(member) {
			if member.AIName == "CasterAI" {
				s.scheduleCasterAISpellEvents(ctx, member, member.TargetGUID, time.Now(), nil, false)
			} else {
				s.scheduleAISpellEvents(member, time.Now())
			}
		}
		engaged = append(engaged, member)
	}
	s.motionMu.Unlock()
	for _, member := range engaged {
		// JustEngagedWith legs (Creature.cpp:3450): Lua enter-combat,
		// AICOND_AGGRO spells, SmartAI interrupt + aggro event — the
		// same set triggerCreatureAggro fires for the engager. The
		// assisted member's own formation leg is the _engaging
		// recursion C++ blocks, so it does not fire here.
		if targetSess != nil {
			markPlayerInCombat(ctx, targetSess, member.GUID)
		}
		// CreatureAI::UpdateVictim (CreatureAI.cpp:251-257): only a
		// non-passive member's AI calls AttackStart, the sole sender
		// of SMSG_ATTACK_START and the AI_REACTION_HOSTILE reaction.
		// EngageWithTarget sends neither — a passive member engages
		// silently and must not broadcast attack packets.
		if !isCreaturePassive(member) {
			s.broadcastAIReactionInInstance(motion.Map, motion.InstanceID, member.GUID, 2)
			startPkt := buildAttackStart(member.GUID, targetGUID)
			if targetSess != nil {
				_ = targetSess.write(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, true)
				s.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, motion.Map, motion.InstanceID, member.X, member.Y, member.Z, targetSess)
			} else {
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, motion.Map, motion.InstanceID, member.X, member.Y, member.Z, member.PhaseMask)
			}
		}
		var target any
		if targetSess != nil {
			target = targetSess.luaPlayer()
		} else if found := s.findPlayer(targetGUID); found != nil {
			target = found
		}
		s.fireCreatureLuaEvent(ctx, member, scripting.CreatureEventOnEnterCombat, target)
		if !s.isVehicleAI(member) {
			s.castAggroConditionSpells(ctx, member, targetGUID)
			if member.AIName == "SmartAI" {
				for _, arm := range s.interruptCreatureNonMeleeCasts(member) {
					s.sendCreatureInterruptPackets(member, arm)
				}
				s.smartProcessEvents(ctx, member, smartEventAggro, targetGUID, 0, 0)
			}
		}
	}
	if targetSess != nil && len(engaged) > 0 {
		targetSess.sendPlayerUpdate()
	}
}

// canFormationLeaderStartMoving mirrors CreatureGroup::CanLeaderStartMoving
// (CreatureGroups.cpp:298-308) via Creature::IsFormationLeaderMoveAllowed
// (Creature.cpp:372-378): a formation leader may start its waypoint leg only
// when no other alive group member is engaged (CreatureAI::IsEngaged —
// Go's InCombat) or returning home (Creature::IsReturningHome,
// Creature.cpp:332-338: current generator is HOME_MOTION_TYPE — a script
// spline in flight stamps its type, so script MoveHome counts and an
// evading creature under a script point spline does not). The C++
// gate sits in WaypointMovementGenerator::DoUpdate
// (WaypointMovementGenerator.cpp:273), before the waypoint index advances,
// so a blocked leader retries the same node on the next tick.
func (s *Server) canFormationLeaderStartMoving(ctx context.Context, motion *creatureMotion) bool {
	s.ensureFormationsLoaded(ctx)
	leaderLow := uint32(motion.GUID & 0x00FFFFFF)
	// WaypointMovementGenerator::StartMove (WaypointMovementGenerator.cpp:273):
	// the move-allowed gate is consulted only for a formation leader
	// (owner->IsFormationLeader() && !owner->IsFormationLeaderMoveAllowed());
	// a creature with no formation — or a leader boarded out of its group
	// (strip 56 removeFormationMember clears m_formation) — moves freely.
	// The stale roster still lists the other members, so without this guard
	// a removed leader's waypoint leg stays blocked by ex-members.
	if !s.isLiveFormationLeader(leaderLow) {
		return true
	}
	s.formationMu.RLock()
	memberLows := append([]uint32(nil), s.formationLeaders[leaderLow]...)
	s.formationMu.RUnlock()
	if len(memberLows) == 0 {
		return true
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	motions := s.motionMapLocked(motion.Map, motion.InstanceID)
	for _, memberLow := range memberLows {
		for guid, m := range motions {
			if m == motion || uint32(guid&0x00FFFFFF) != memberLow {
				continue
			}
			returningHome := m.Evading
			if m.Moving && time.Now().Before(m.MoveEnds) && m.ScriptMoveType != 0 {
				returningHome = m.ScriptMoveType == movementGeneratorHome
			}
			// A deferred script move is already the current
			// generator in C++ (MoveHome/MovePoint install at
			// once; only the spline launch defers): a pending
			// home leg blocks the leader, a pending point leg
			// (escort return) does not.
			if m.PendingScriptMove {
				returningHome = m.PendingScriptMoveType == movementGeneratorHome
			}
			if m.Health > 0 && (creatureIsEngaged(m) || returningHome) {
				return false
			}
			break
		}
	}
	return true
}

// formationLeaderStartedMoving mirrors CreatureGroup::LeaderStartedMoving
// (CreatureGroups.cpp:279-295): the leader pulls FLAG_IDLE_IN_FORMATION
// members into formation movement on its idle-path legs, with
// (FollowAngle + pi) per the C++ comment.
func (s *Server) formationLeaderStartedMoving(ctx context.Context, motion *creatureMotion, now time.Time) {
	s.ensureFormationsLoaded(ctx)
	// Creature::SignalFormationMovement (Creature.cpp:361-369): the pull
	// fires only when the mover still belongs to a formation AND is its
	// leader — the m_formation and IsLeader early returns. A leader
	// boarded out of its group (strip 56 removeFormationMember) pulls
	// nobody: the cached info row alone does not prove membership (C++'s
	// FormationMgr info map is never mutated by RemoveMember), so the
	// live roster must still list the leader low under its own leader id.
	leaderLow := uint32(motion.GUID & 0x00FFFFFF)
	if !s.isLiveFormationLeader(leaderLow) {
		return
	}
	s.formationMu.RLock()
	memberLows := append([]uint32(nil), s.formationLeaders[leaderLow]...)
	rows := make(map[uint32]formationRow, len(memberLows))
	for _, low := range memberLows {
		if r, ok := s.formationRows[low]; ok {
			rows[low] = r
		}
	}
	s.formationMu.RUnlock()
	if len(memberLows) == 0 {
		return
	}
	s.motionMu.Lock()
	motions := s.motionMapLocked(motion.Map, motion.InstanceID)
	var pendingMoves []*pendingFormationMove
	for _, low := range memberLows {
		row, ok := rows[low]
		if !ok || row.groupAI&flagIdleInFormation == 0 {
			continue
		}
		var member *creatureMotion
		for guid, m := range motions {
			if uint32(guid&0x00FFFFFF) == low && m != motion {
				member = m
				break
			}
		}
		// IsEngaged is the AI latch (Creature.cpp:3424-3429), not
		// InCombat: an engaged-but-out-of-combat member is skipped.
		// There is no already-in-formation skip in effect in C++:
		// MoveFormation lands in the DEFAULT slot, which never sets
		// UNIT_STATE_FOLLOW_FORMATION, so every signal replaces the
		// member's formation generator — angle/dist/points re-stamp
		// from the row (undoing the waypoint flip) and the move
		// re-plans below.
		if member == nil || member.Health == 0 || creatureIsEngaged(member) {
			continue
		}
		member.FormationActive = true
		member.FormationIdle = false
		member.FormationLeadGUID = motion.GUID
		member.FormationDist = row.dist
		member.FormationAngle = row.angle + float32(math.Pi)
		member.FormationPoint1 = row.point1
		member.FormationPoint2 = row.point2
		member.FormationLeaderMoveEnds = motion.MoveEnds
		member.FormationLeaderX, member.FormationLeaderY = motion.X, motion.Y
		member.FormationLeaderZ, member.FormationLeaderO = motion.Z, motion.Orientation
		member.FormationNextCheck = now.Add(1200 * time.Millisecond)
		if pending := s.planFormationLeg(member, motion, now); pending != nil {
			pendingMoves = append(pendingMoves, pending)
		}
	}
	s.motionMu.Unlock()
	for _, pending := range pendingMoves {
		s.broadcastPendingFormationMove(pending)
	}
}

// stepFormationMember runs one FormationMovementGenerator::DoUpdate tick for
// a member pulled into formation. It returns true when the member's own
// wander/waypoint legs stay suppressed for this tick. The C++ generator
// replaces the member's movement generator outright, so while active the
// member never runs its own legs; combat still takes precedence (the C++
// chase generator is pushed over the formation generator, and
// LeaderStartedMoving skips engaged members).
func (s *Server) stepFormationMember(ctx context.Context, motion *creatureMotion, now time.Time) bool {
	leader := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.FormationLeadGUID)
	if leader == nil || leader.Health == 0 {
		// C++ finalizes the generator when the leader is gone; Go falls back
		// to the member's own legs (no idle-hold model).
		motion.FormationActive = false
		return false
	}
	leaderMoving := leader.Moving && now.Before(leader.MoveEnds)
	// DoUpdate: the leader's spline finalized on the predicted spline — stop
	// the member and align facing with the leader (FormationMovementGenerator
	// .cpp:134: MovementInform(owner) on the member-spline-finalized arm —
	// AI()->MovementInform(FORMATION_MOTION_TYPE, 0), Eluna
	// CREATURE_EVENT_ON_MOVEMENT_INFORM (28)). The DoFinalize arm (:215)
	// is dead code in C++ too (DoInitialize never sets INFORM_ENABLED),
	// so only this Update arm informs. FormationPredicted clears here,
	// so the inform fires once per predicted move.
	if !leaderMoving && motion.FormationPredicted && !motion.FormationLeaderMoveEnds.IsZero() && leader.MoveEnds == motion.FormationLeaderMoveEnds {
		motion.Moving = false
		motion.Orientation = leader.Orientation
		motion.FormationPredicted = false
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorFormation), 0)
		s.smartMovementInform(ctx, motion, movementGeneratorFormation, 0)
		return true
	}
	// DoUpdate: the leader launched a new spline — relaunch the member. The
	// waypoint flip (2pi - angle when the leader's current waypoint is one of
	// the member's LeaderWaypointIDs) rides here.
	if leaderMoving && leader.MoveEnds != motion.FormationLeaderMoveEnds {
		if motion.FormationPoint1 != 0 && leader.MoveType == 2 && len(leader.Points) > 0 {
			arrived := (leader.NextIdx - 1 + len(leader.Points)) % len(leader.Points)
			if uint32(arrived) == motion.FormationPoint1 || uint32(arrived) == motion.FormationPoint2 {
				motion.FormationAngle = float32(2*math.Pi) - motion.FormationAngle
			}
		}
		s.launchFormationLeg(motion, leader, now)
		return true
	}
	// DoUpdate: FORMATION_MOVEMENT_INTERVAL (1200ms) re-check — relaunch when
	// the leader's position changed since the last check. The comparison is
	// the full position (FormationMovementGenerator.cpp:122, Position::
	// operator==, Position.cpp:28-34), so a leader turning in place or
	// changing height relaunches members too — the slot destination is
	// oriented off the leader's facing.
	if now.Before(motion.FormationNextCheck) {
		return true
	}
	motion.FormationNextCheck = now.Add(1200 * time.Millisecond)
	// Position::operator== is per-component G3D::fuzzyEq
	// (Position.cpp:28-34), not exact inequality.
	if !positionFuzzyEq(leader.X, motion.FormationLeaderX) || !positionFuzzyEq(leader.Y, motion.FormationLeaderY) || !positionFuzzyEq(leader.Z, motion.FormationLeaderZ) || !positionFuzzyEq(leader.Orientation, motion.FormationLeaderO) {
		s.launchFormationLeg(motion, leader, now)
	}
	return true
}

// launchFormationLeg mirrors FormationMovementGenerator::LaunchMovement
// (FormationMovementGenerator.cpp:140-183). The member's destination is the
// formation slot: the leader's position offset by (dist, angle+heading),
// where heading is the leader's travel heading while it moves
// (DoUpdate's relativeAngle = leader.GetRelativeAngle(spline destination),
// which MovePositionToFirstCollision re-adds the orientation to) and the
// leader's orientation while it stands still (relativeAngle stays 0 and
// MovePositionToFirstCollision adds the orientation, Object.cpp:3386-3390).
// C++ predicts the leader's position 1.65s
// ahead (the sniffed 1650ms spline duration); Go's atomic splines already
// jump the leader to its leg destination at launch, so the server-side
// leader position IS the predicted position and no extra prediction is
// applied. Catchup: while the leader moves, member velocity = leader
// velocity * min(slotDist/(leaderVel*1.65), 1.5); a stationary leader's
// member walks at the leader's walk speed with no mod, and the Launch cap
// (MoveSplineInit.cpp:122) binds either way. The member faces the leader's
// orientation at launch; C++ sets it at spline end (documented timing
// delta — Go has no mid-leg update hook). The slot
// offset runs through MovePositionToFirstCollision (the
// movePositionToFirstCollision twin) on the leader, as C++'s second
// call (:170/:184); the first (travel prediction) call is subsumed
// by the atomic leader position above.
// pendingFormationMove carries a formation leg's monster-move broadcast,
// deferred until the caller's motionMu span ends: the broadcast filters
// recipients through currentPlayerPhaseMask, which takes each recipient's
// castMu, so broadcasting inside formationLeaderStartedMoving's motionMu
// span nests motionMu->castMu.
type pendingFormationMove struct {
	mapID, instanceID                        uint32
	guid                                     uint64
	fromX, fromY, fromZ, destX, destY, destZ float32
	duration                                 uint32
	facing                                   float32
	phase                                    uint32
	transportGUID                            uint64
	// points carries a routed CalculatePath poly (3+ points) for the
	// multi-point broadcast; nil keeps the direct single segment.
	points []pathVec
}

func (s *Server) launchFormationLeg(motion, leader *creatureMotion, now time.Time) {
	if pending := s.planFormationLeg(motion, leader, now); pending != nil {
		s.broadcastPendingFormationMove(pending)
	}
}

// broadcastPendingFormationMove flushes a planned formation leg: a routed
// poly rides the multi-point writer, a direct leg the single-point writer
// (the member faces the leader's orientation for the whole leg, as the
// direct arm already did).
func (s *Server) broadcastPendingFormationMove(pending *pendingFormationMove) {
	if s == nil || pending == nil {
		return
	}
	if pending.points != nil {
		s.broadcastMonsterMoveMultiInInstance(pending.mapID, pending.instanceID, pending.guid, pending.fromX, pending.fromY, pending.fromZ, pending.points, pending.duration, false, pending.facing, true, pending.phase, pending.transportGUID, false, animTierNone)
		return
	}
	s.broadcastMonsterMoveInInstance(pending.mapID, pending.instanceID, pending.guid, pending.fromX, pending.fromY, pending.fromZ, pending.destX, pending.destY, pending.destZ, pending.duration, false, pending.facing, true, pending.phase, pending.transportGUID)
}

// planFormationLeg is launchFormationLeg's motion-state half: it computes
// the formation slot destination and records the leg on the member, but
// returns the broadcast for the caller to flush after its motionMu span
// instead of broadcasting inside it.
func (s *Server) planFormationLeg(motion, leader *creatureMotion, now time.Time) *pendingFormationMove {
	leaderMoving := leader.Moving && now.Before(leader.MoveEnds)
	var frame float32
	vel := leader.Speed
	if vel <= 0 && !leader.SpeedBankKnown[moveTypeWalk] {
		vel = creatureBaseWalkSpeed
	}
	if leaderMoving {
		frame = leader.MoveHeading
		if leader.MoveVelocity > 0 {
			vel = leader.MoveVelocity
		}
	} else {
		// Stationary leader: relativeAngle stays 0 and
		// MovePositionToFirstCollision adds the leader's orientation
		// (Object.cpp:3386-3390), so the slot sits at angle+orientation.
		frame = leader.Orientation
	}
	// The twin adds the leader orientation (Object.cpp:3388), so the
	// angle handed over is FormationAngle + relativeAngle, where
	// relativeAngle = frame - orientation (0 stationary, the travel
	// heading relative to facing while moving).
	destX, destY, destZ := s.movePositionToFirstCollision(newCreaturePathSource(s, leader), leader.X, leader.Y, leader.Z, leader.Orientation, motion.FormationDist, motion.FormationAngle+frame-leader.Orientation)
	// GetExactDist (FormationMovementGenerator.cpp:165) is 3D, like the
	// waypoint launcher's distance3D leg length (Spline.cpp:152-156).
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	slotDist := distance3D(fromX, fromY, fromZ, destX, destY, destZ)
	if slotDist < 0.5 {
		motion.FormationLeaderX, motion.FormationLeaderY = leader.X, leader.Y
		motion.FormationLeaderZ, motion.FormationLeaderO = leader.Z, leader.Orientation
		motion.FormationLeaderMoveEnds = leader.MoveEnds
		motion.FormationPredicted = leaderMoving
		return nil
	}
	// The catchup mod lives inside LaunchMovement's moving branch only
	// (FormationMovementGenerator.cpp:149-166); a stationary leader's
	// velocity falls through to GetSpeed(MOVE_WALK) with no mod, so the
	// member walks at the leader's walk speed (vel above) instead of up
	// to 1.5x it.
	memberVel := vel
	if leaderMoving {
		velMod := slotDist / float64(vel*1.65)
		if velMod > 1.5 {
			velMod = 1.5
		}
		memberVel = float32(float64(vel) * velMod)
	}
	// MoveSplineInit::Launch caps every SetVelocity spline
	// (MoveSplineInit.cpp:122); the formation init is no exception.
	memberVel = capSplineVelocity(memberVel, motion.RunSpeed)
	if memberVel <= 0 {
		memberVel = vel
	}
	// FormationMovementGenerator::LaunchMovement
	// (FormationMovementGenerator.cpp:192-193): init.MoveTo runs
	// CalculatePath with the MoveTo default generatePath=true
	// (MoveSplineInit.cpp:245-256), falling back to the direct leg
	// below on failure or PATHFIND_NOPATH — MoveTo rejects only
	// NOPATH. No path-length limit. A routed poly (3+ points) rides
	// the multi-point broadcast; a 2-point shortcut is geometrically
	// the direct leg, so it keeps the pending single segment. The
	// path runs here, inside the plan, so the broadcast stays deferred:
	// planFormationLeg runs under motionMu in the
	// formationLeaderStartedMoving path, and CalculatePath takes no
	// motionMu (lock-free source snapshot).
	var polyPoints []pathVec
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	if ok := path.CalculatePath(destX, destY, destZ, false); ok && path.PathType()&pathfindNopath == 0 {
		if points := path.PathPoints(); len(points) > 2 {
			polyPoints = points
			polyPoints[0] = pathVec{fromX, fromY, fromZ}
		}
	}
	duration := splineDurationMs(slotDist, memberVel)
	if polyPoints != nil {
		duration = splineDurationMs(float64(splinePathLength(polyPoints)), memberVel)
		last := polyPoints[len(polyPoints)-1]
		destX, destY, destZ = last.X, last.Y, last.Z
	}
	heading := float32(math.Atan2(float64(destY-fromY), float64(destX-fromX)))
	pending := &pendingFormationMove{mapID: motion.Map, instanceID: motion.InstanceID, guid: motion.GUID, fromX: fromX, fromY: fromY, fromZ: fromZ, destX: destX, destY: destY, destZ: destZ, duration: duration, facing: leader.Orientation, phase: motion.PhaseMask, transportGUID: creatureTransGUID(motion), points: polyPoints}
	stampCreatureDirectSpline(motion, destX, destY, destZ, memberVel, now)
	motion.ScriptMovePath = polyPoints
	// FormationMovementGenerator::DoUpdate (FormationMovementGenerator.cpp:91):
	// while the member spline is in flight the home position tracks the
	// member's current position, so an evade after formation movement
	// returns to the last formation position instead of spawn. The
	// atomic model snaps to the launch destination, so the destination
	// is the in-flight position — the waypoint twin of this arm
	// (creaturemotion.go:13998-14015) does the same, and HomeO carries
	// the member's CURRENT orientation (SetHomePosition(x,y,z,o)), not
	// the leader's (the member takes the leader's orientation at spline
	// end, per the documented delta in this function).
	motion.HomeX, motion.HomeY, motion.HomeZ = destX, destY, destZ
	motion.HomeO = motion.Orientation
	motion.MoveEnds = now.Add(time.Duration(duration) * time.Millisecond)
	motion.WaitUntil = motion.MoveEnds
	motion.MoveHeading = heading
	motion.ScriptMoveExplicitSpeed = 0
	motion.FormationPredicted = leaderMoving
	motion.FormationLeaderMoveEnds = leader.MoveEnds
	motion.FormationLeaderX, motion.FormationLeaderY = leader.X, leader.Y
	motion.FormationLeaderZ, motion.FormationLeaderO = leader.Z, leader.Orientation
	motion.FormationNextCheck = now.Add(1200 * time.Millisecond)
	return pending
}
