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
// (MotionMaster()->Initialize()); _formed flips with the arm. The
// replacing default generator stops a member mid-leg.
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
	var stopped []*creatureMotion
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
			if m.Moving && (m.ScriptMoveType == 0 || creatureDefaultLeg(m)) && !m.Evading && !creatureIsEngaged(m) && !m.InCombat {
				stopped = append(stopped, m)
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
	for _, m := range stopped {
		s.stopCreatureSpline(m)
	}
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
	listed := make(map[*creatureMotion]bool, len(candidates))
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
		}
		if !s.isVehicleAI(member) && member.AIName != "CasterAI" {
			s.scheduleAISpellEvents(member, time.Now())
		}
		engaged = append(engaged, member)
		listed[member] = true
	}
	s.motionMu.Unlock()
	for _, member := range engaged {
		if listed[member] {
			if member.BossAI != nil {
				member.BossAI.OnAggro(ctx, s, member, targetGUID)
			}
			if member.AIName == "CasterAI" && !s.isVehicleAI(member) {
				s.scheduleCasterAISpellEvents(ctx, member, member.TargetGUID, time.Now(), nil, true)
			}
		}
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
	var stopped []*creatureMotion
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
		// re-plans on the member's next update.
		if member == nil || member.Health == 0 || creatureIsEngaged(member) {
			continue
		}
		if !member.FormationActive && member.Moving && (member.ScriptMoveType == 0 || creatureDefaultLeg(member)) {
			stopped = append(stopped, member)
		}
		member.FormationActive = true
		member.FormationIdle = false
		member.FormationLeadGUID = motion.GUID
		member.FormationDist = row.dist
		member.FormationAngle = row.angle + float32(math.Pi)
		member.FormationPoint1 = row.point1
		member.FormationPoint2 = row.point2
		member.FormationLeaderMoveEnds, member.FormationNextCheck = time.Time{}, time.Time{}
		member.FormationLeaderX, member.FormationLeaderY, member.FormationLeaderZ, member.FormationLeaderO = 0, 0, 0, 0
		member.FormationPredicted = false
	}
	s.motionMu.Unlock()
	for _, member := range stopped {
		s.stopCreatureSpline(member)
	}
}

// creatureFormationOwnsSpline reports a formation leg, whose launch, stop and
// landing all belong to stepFormationMember.
func creatureFormationOwnsSpline(motion *creatureMotion, now time.Time) bool {
	return motion.Moving && motion.ScriptMoveType == movementGeneratorFormation && motion.FormationActive && !creatureIsEngaged(motion) && !motion.InCombat && !motion.Evading && !motion.Fleeing && !motion.Confused && !motion.SeekAssistPending && motion.SplineChain == nil && !now.Before(motion.FleeingUntil)
}

// stepFormationMember is FormationMovementGenerator::DoUpdate
// (FormationMovementGenerator.cpp:66-136). The generator sits in the DEFAULT
// slot, so the member's own wander/waypoint legs stay suppressed; without a
// leader it holds in place.
func (s *Server) stepFormationMember(ctx context.Context, motion *creatureMotion, now time.Time) {
	finalized := motion.Moving && !now.Before(motion.MoveEnds)
	leader := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.FormationLeadGUID)
	if leader == nil {
		if finalized {
			s.stopCreatureSpline(motion)
		}
		return
	}
	leaderMoving := leader.Moving && now.Before(leader.MoveEnds)
	sameSpline := leader.MoveEnds.Equal(motion.FormationLeaderMoveEnds)
	// A NOT_MOVE member, or one whose leader finished the predicted spline, stops.
	if s.scriptMoveBlockedByState(motion, now) || (!leaderMoving && sameSpline && motion.FormationPredicted) {
		s.stopCreatureSpline(motion)
		motion.FormationNextCheck = time.Time{}
		motion.FormationPredicted = false
		return
	}
	if motion.Moving && !finalized {
		motion.HomeX, motion.HomeY, motion.HomeZ = creatureSplinePosition(motion, now)
		motion.HomeO = creatureSplineHeading(motion, now)
	}
	// A new leader spline relaunches the member without touching the interval.
	if leaderMoving && !sameSpline {
		if waypoint := leader.LastWaypointID & 0xFF; motion.FormationPoint1 != 0 && (waypoint == motion.FormationPoint1 || waypoint == motion.FormationPoint2) {
			motion.FormationAngle = float32(2*math.Pi) - motion.FormationAngle
		}
		s.launchFormationLeg(motion, leader, now)
		motion.FormationLeaderMoveEnds = leader.MoveEnds
		return
	}
	if !now.Before(motion.FormationNextCheck) {
		motion.FormationNextCheck = now.Add(1200 * time.Millisecond)
		x, y, z := creatureSplinePosition(leader, now)
		if !positionFuzzyEq(x, motion.FormationLeaderX) || !positionFuzzyEq(y, motion.FormationLeaderY) || !positionFuzzyEq(z, motion.FormationLeaderZ) || !positionFuzzyEq(creatureSplineHeading(leader, now), motion.FormationLeaderO) {
			s.launchFormationLeg(motion, leader, now)
			return
		}
	}
	// The member arrived before a new launch: align with the leader and inform.
	if finalized {
		s.stopCreatureSpline(motion)
		s.creatureSetFacingTo(motion, creatureSplineHeading(leader, now), false)
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorFormation), 0)
		s.smartMovementInform(ctx, motion, movementGeneratorFormation, 0)
	}
}

// launchFormationLeg is FormationMovementGenerator::LaunchMovement
// (FormationMovementGenerator.cpp:138-196): the slot sits around the leader, or
// around the point a moving leader reaches in 1.65s, with a catch-up speed.
func (s *Server) launchFormationLeg(motion, leader *creatureMotion, now time.Time) {
	leaderX, leaderY, leaderZ := creatureSplinePosition(leader, now)
	heading := creatureSplineHeading(leader, now)
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	source := newCreaturePathSource(s, leader)
	leaderMoving := leader.Moving && now.Before(leader.MoveEnds)
	destX, destY, destZ, velocity := leaderX, leaderY, leaderZ, float32(0)
	if leaderMoving {
		velocity = leader.MoveVelocity
		destX, destY, destZ = s.movePositionToFirstCollision(source, destX, destY, destZ, heading, velocity*1.65, 0)
	}
	destX, destY, destZ = s.movePositionToFirstCollision(source, destX, destY, destZ, heading, motion.FormationDist, motion.FormationAngle)
	if velocity > 0 {
		velocity *= min(float32(distance3D(fromX, fromY, fromZ, destX, destY, destZ))/(velocity*1.65), 1.5)
	}
	if velocity == 0 {
		velocity = leader.Speed
		if velocity <= 0 && !leader.SpeedBankKnown[moveTypeWalk] {
			velocity = creatureBaseWalkSpeed
		}
	}
	motion.FormationPredicted = leaderMoving
	motion.FormationLeaderX, motion.FormationLeaderY, motion.FormationLeaderZ, motion.FormationLeaderO = leaderX, leaderY, leaderZ, heading
	points := []pathVec{{fromX, fromY, fromZ}, {destX, destY, destZ}}
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	if path.CalculatePath(destX, destY, destZ, false) && path.PathType()&pathfindNopath == 0 && len(path.PathPoints()) >= 2 {
		points = path.PathPoints()
	}
	s.launchCreaturePolySpline(motion, points, motion.Walking, movementGeneratorFormation, 0, false, velocity, now, velocity)
}
