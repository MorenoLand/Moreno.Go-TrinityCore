package world

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Eye of the Storm (EotS) Constants mirroring TrinityCore BattlegroundEY.h / BattlegroundEY.cpp.
const (
	EOTSMapID uint32 = 566

	EOTSTowerMage      uint32 = 0
	EOTSTowerDraenei   uint32 = 1
	EOTSTowerBloodElf  uint32 = 2
	EOTSTowerFelReaver uint32 = 3
	EOTSTowerMax       uint32 = 4

	EOTSTowerStateNeutral            uint32 = 0
	EOTSTowerStateControlledAlliance uint32 = 1
	EOTSTowerStateControlledHorde    uint32 = 2

	EOTSFlagStateAtCenter uint32 = 1
	EOTSFlagStateCarried  uint32 = 2
	EOTSFlagStateDropped  uint32 = 3

	EOTSFlagCenterEntry  uint32 = 184141
	EOTSFlagDroppedEntry uint32 = 184142

	EOTSSpellNetherstormFlag uint32 = 34976

	// Objective ID credited by BattlegroundEY::UpdatePlayerScore on
	// SCORE_FLAG_CAPTURES (BattlegroundEY.cpp:825-827; BattlegroundEY.h:246)
	// into ACHIEVEMENT_CRITERIA_TYPE_BG_OBJECTIVE_CAPTURE. The credit lands
	// in EventPlayerCapturedFlag, with the flag capture — not on tower
	// captures.
	EOTSObjectiveCaptureFlag uint32 = 183

	EOTSMaxResources uint32 = 1600

	// World States
	EOTSWorldStateAllianceResources uint32 = 2749
	EOTSWorldStateHordeResources    uint32 = 2750
	EOTSWorldStateMaxResources      uint32 = 2751
	EOTSWorldStateBasesAlliance     uint32 = 2752
	EOTSWorldStateBasesHorde        uint32 = 2753
	EOTSWorldStateFlagState         uint32 = 2757
	EOTSWorldStateFlagStateAlliance uint32 = 2769
	EOTSWorldStateFlagStateHorde    uint32 = 2770
)

// Flag lifecycle timings from BattlegroundEY.h / BattlegroundEY.cpp:
// BG_EY_FLAG_RESPAWN_TIME = 8s drives both the post-capture respawn
// (EventPlayerCapturedFlag) and the dropped-flag return
// (EventPlayerDroppedFlag's m_FlagsTimer arm).
const EOTSFlagRespawnTime = 8 * time.Second

// PostUpdateImpl resource-tick cadence: BG_EY_FPOINTS_TICK_TIME = 2s
// (BattlegroundEY.h:29).
const eotsPointTickIntervalMs int64 = 2000

// Honor-score tic threshold: BG_EY_NotEYWeekendHonorTicks = 260
// (BattlegroundEY.h:220), the non-weekend Startup value; Go has no
// BG-weekend model (established convention).
const eotsNotWeekendHonorTics uint32 = 260

// Per-team flag-state values broadcast on 2769/2770
// (BG_EY_FLAG_STATE_*, BattlegroundEY.h:231-234).
const (
	eotsFlagStateWaitRespawn uint32 = 1
	eotsFlagStateOnPlayer    uint32 = 2
)

var eotsTowerNames = [EOTSTowerMax]string{
	"Mage Tower",
	"Draenei Ruins",
	"Blood Elf Tower",
	"Fel Reaver Ruins",
}

// Tower WorldState icons:
// Index in eotsTowerWorldStates: 0=Neutral, 1=ControlledAlliance, 2=ControlledHorde.
// Per C++ BattlegroundEY.h:60-79 and FillInitialWorldStates (BattlegroundEY.cpp:846-866).
var eotsTowerWorldStates = [EOTSTowerMax][3]uint32{
	{2728, 2730, 2729}, // Mage Tower
	{2731, 2732, 2733}, // Draenei Ruins
	{2722, 2723, 2724}, // Blood Elf Tower
	{2725, 2726, 2727}, // Fel Reaver Ruins
}

// Banner GameObject entries:
// Neutral: 184080..184083
// Alliance: 184084..184087
// Horde: 184088..184091
func getEOTSBannerEntry(towerID uint32, state uint32) uint32 {
	if towerID >= EOTSTowerMax {
		return 0
	}
	switch state {
	case EOTSTowerStateNeutral:
		return 184080 + towerID
	case EOTSTowerStateControlledAlliance:
		return 184084 + towerID
	case EOTSTowerStateControlledHorde:
		return 184088 + towerID
	default:
		return 0
	}
}

// Flag capture points based on number of towers controlled (TrinityCore BattlegroundEY.cpp:780):
// 1 tower: 75 pts, 2 towers: 85 pts, 3 towers: 100 pts, 4 towers: 500 pts
var eotsFlagCapturePoints = [5]uint32{0, 75, 85, 100, 500}

// Continuous points per second based on number of towers controlled (TrinityCore BattlegroundEY.cpp:115):
// 0: 0, 1: 1, 2: 2, 3: 5, 4: 10
var eotsTowerTickPoints = [5]uint32{0, 1, 2, 5, 10}

type eotsTowerState struct {
	TowerID     uint32
	State       uint32
	BannerGUID  uint64
	BannerEntry uint32
	X, Y, Z     float32
}

type eotsBattlegroundState struct {
	mu                  sync.Mutex
	MapID               uint32
	AllianceResources   uint32
	HordeResources      uint32
	MaxResources        uint32
	AllianceTowersCount uint32
	HordeTowersCount    uint32
	Towers              [EOTSTowerMax]eotsTowerState
	FlagState           uint32
	FlagCarrierGUID     uint64
	FlagCenterGUID      uint64
	FlagDroppedGUID     uint64
	FlagReturnTimer     *time.Timer
	FlagRespawnTimer    *time.Timer
	PointTickAccumMs    int64     // m_PointAddingTimer countdown (PostUpdateImpl arm)
	HonorTicsAccum      [2]uint32 // m_HonorScoreTics per team (AddPoints arm)
	Winner              int8      // -1 = ongoing, 0 = Alliance, 1 = Horde
	EndedAt             time.Time // EndBattleground time for the _ProcessLeave auto-remove (Battleground.cpp:506-528, TIME_TO_AUTOREMOVE = 120s)
	MatchStartTime      time.Time // Go form of C++ m_StartTime (Battleground.cpp:222, accumulated elapsed): armed at state creation, since Go has no StartBattleground/STATUS_IN_PROGRESS transition for this map; the restore slot anchors its elapsed clock here instead of the login time.
	PrematureCountDown  bool      // == m_PrematureCountDown (Battleground.cpp:359): a roster-collapse countdown is armed
	PrematureTimerMs    int64     // == m_PrematureCountDownTimer: ms left on the premature-finish countdown
	CenterX             float32
	CenterY             float32
	CenterZ             float32
	AllianceAccumMs     int64
	HordeAccumMs        int64
}

// EOTSGraveyardIDs mirrors m_CapturingPointTypes[].GraveyardId
// (BattlegroundEY.h:345) in Go tower order: Mage Tower, Draenei Ruins, Blood
// Elf Tower, Fel Reaver Ruins.
var eotsGraveyardIDs = [EOTSTowerMax]uint32{1108, 1107, 1106, 1105}

// closestEYGraveyard mirrors BattlegroundEY::GetClosestGraveyard
// (BattlegroundEY.cpp:872-916): the per-team main grave seeds the minimum 3D
// distance, and every tower the team owns under control replaces it when
// strictly closer. Go collapses C++'s capture-progress point states into the
// controlled states, so a tower mid-capture still counts for its previous
// owner until the flip. A false return lets the generic zone path run (C++
// returns null when the main grave is missing; Go falls back the same way).
func (s *Server) closestEYGraveyard(x, y, z float32, team uint32) (wotlk.WorldSafeLoc, bool) {
	var controlled uint32
	var mainID uint32
	switch team {
	case teamAlliance:
		controlled, mainID = EOTSTowerStateControlledAlliance, 1103
	case teamHorde:
		controlled, mainID = EOTSTowerStateControlledHorde, 1104
	default:
		return wotlk.WorldSafeLoc{}, false
	}
	if s == nil || s.Data == nil {
		return wotlk.WorldSafeLoc{}, false
	}
	eots := s.getOrCreateEOTSState(EOTSMapID)
	if eots == nil {
		return wotlk.WorldSafeLoc{}, false
	}
	eots.mu.Lock()
	states := make([]uint32, EOTSTowerMax)
	for i := uint32(0); i < EOTSTowerMax; i++ {
		states[i] = eots.Towers[i].State
	}
	eots.mu.Unlock()
	best, found, err := s.Data.WorldSafeLoc(mainID)
	if err != nil || !found {
		return wotlk.WorldSafeLoc{}, false
	}
	bestDist := (best.X-x)*(best.X-x) + (best.Y-y)*(best.Y-y) + (best.Z-z)*(best.Z-z)
	for i := uint32(0); i < EOTSTowerMax; i++ {
		if states[i] != controlled {
			continue
		}
		loc, ok, err := s.Data.WorldSafeLoc(eotsGraveyardIDs[i])
		if err != nil || !ok {
			continue
		}
		if dist := (loc.X-x)*(loc.X-x) + (loc.Y-y)*(loc.Y-y) + (loc.Z-z)*(loc.Z-z); dist < bestDist {
			best, bestDist = loc, dist
		}
	}
	return best, true
}

func isEOTSGameObject(entry uint32) bool {
	if entry == EOTSFlagCenterEntry || entry == EOTSFlagDroppedEntry {
		return true
	}
	// Banners 184080..184091
	if entry >= 184080 && entry <= 184091 {
		return true
	}
	return false
}

func getEOTSTowerIDFromBannerEntry(entry uint32) (towerID uint32, ok bool) {
	if entry >= 184080 && entry <= 184083 {
		return entry - 184080, true
	}
	if entry >= 184084 && entry <= 184087 {
		return entry - 184084, true
	}
	if entry >= 184088 && entry <= 184091 {
		return entry - 184088, true
	}
	return 0, false
}

func (s *Server) getOrCreateEOTSState(mapID uint32) *eotsBattlegroundState {
	if s == nil {
		return nil
	}
	s.eotsMu.Lock()
	created := false
	defer func() {
		if created {
			s.triggerBGEvent(mapID, scripting.BGEventOnCreate)
		}
	}()
	defer s.eotsMu.Unlock()
	if s.eotsState == nil {
		s.eotsState = make(map[uint32]*eotsBattlegroundState)
	}
	state, ok := s.eotsState[mapID]
	if !ok {
		created = true
		state = &eotsBattlegroundState{
			MapID:          mapID,
			MaxResources:   EOTSMaxResources,
			FlagState:      EOTSFlagStateAtCenter,
			Winner:         -1,
			MatchStartTime: time.Now(),
			CenterX:        2174.0,
			CenterY:        1569.0,
			CenterZ:        1160.0,
		}
		// Initialize the 4 towers
		towerCoords := [EOTSTowerMax][3]float32{
			{2228.4, 1330.4, 1199.0}, // Mage Tower
			{2167.3, 1332.6, 1200.0}, // Draenei Ruins
			{2135.0, 1775.0, 1188.0}, // Blood Elf Tower
			{2284.0, 1731.0, 1189.0}, // Fel Reaver Ruins
		}
		for i := uint32(0); i < EOTSTowerMax; i++ {
			state.Towers[i] = eotsTowerState{
				TowerID:     i,
				State:       EOTSTowerStateNeutral,
				BannerEntry: getEOTSBannerEntry(i, EOTSTowerStateNeutral),
				X:           towerCoords[i][0],
				Y:           towerCoords[i][1],
				Z:           towerCoords[i][2],
			}
		}
		s.eotsState[mapID] = state
	}
	return state
}

// resetEOTSStateForNewMatch is the Go form of the CreateNewBattleground +
// Reset() pair (BattlegroundMgr.cpp:412, BattlegroundEY.cpp:533-560,
// Battleground.cpp:935-938) for the successor-reuse case: C++ hands every
// match a fresh BG object, while Go reuses one per-map state, so a successor
// match arriving in the previous match's WaitLeave window inherits the ended
// fields instead - Winner >= 0 gates every tower click and the resource
// tick, tower owners and resources from the old match, and a flag stuck
// OnPlayer/OnGround (the end arm stops the flag timers but never respawns
// it). Runs at formation (first fresh accept, see
// rearmNonArenaBGMatchStartTimeOnFirstAccept), never at the end arms. The
// caller's eots.mu is held. Tower banner GUIDs are dynamic (spawned on
// capture), so the ended match's banners despawn; the center flag is a
// static object, so it is unhidden like WSG's base flags, and a dropped
// flag despawns since a successor spawns its own on drop.
func (s *Server) resetEOTSStateForNewMatch(eots *eotsBattlegroundState) {
	if eots.FlagRespawnTimer != nil {
		eots.FlagRespawnTimer.Stop()
		eots.FlagRespawnTimer = nil
	}
	if eots.FlagReturnTimer != nil {
		eots.FlagReturnTimer.Stop()
		eots.FlagReturnTimer = nil
	}
	for i := range eots.Towers {
		if eots.Towers[i].BannerGUID != 0 {
			s.despawnDynamicGameObject(eots.Towers[i].BannerGUID)
		}
		eots.Towers[i] = eotsTowerState{
			TowerID:     uint32(i),
			State:       EOTSTowerStateNeutral,
			BannerEntry: getEOTSBannerEntry(uint32(i), EOTSTowerStateNeutral),
			X:           eots.Towers[i].X,
			Y:           eots.Towers[i].Y,
			Z:           eots.Towers[i].Z,
		}
	}
	eots.AllianceResources = 0
	eots.HordeResources = 0
	eots.AllianceTowersCount = 0
	eots.HordeTowersCount = 0
	eots.FlagState = EOTSFlagStateAtCenter
	eots.FlagCarrierGUID = 0
	if eots.FlagCenterGUID != 0 {
		s.setGameObjectHidden(eots.FlagCenterGUID, false)
	}
	if eots.FlagDroppedGUID != 0 {
		s.despawnDynamicGameObject(eots.FlagDroppedGUID)
		eots.FlagDroppedGUID = 0
	}
	eots.PointTickAccumMs = 0
	eots.HonorTicsAccum = [2]uint32{}
	eots.Winner = -1
	eots.EndedAt = time.Time{}
	eots.PrematureCountDown = false
	eots.PrematureTimerMs = 0
	eots.AllianceAccumMs = 0
	eots.HordeAccumMs = 0
}

// deleteEOTSState removes the per-map EotS state once no BG player remains
// on the map (deleteBattlegroundStateOnEmpty). The flag respawn/return
// timers stop under eots.mu before the delete so no armed callback fires
// on the orphan; the delete only lands if the entry is still this state.
// Registry and state locks are never held together here, for the same
// reason as deleteWSGState.
func (s *Server) deleteEOTSState(mapID uint32) {
	if s == nil {
		return
	}
	s.eotsMu.RLock()
	eots := s.eotsState[mapID]
	s.eotsMu.RUnlock()
	if eots == nil {
		return
	}
	eots.mu.Lock()
	if eots.FlagRespawnTimer != nil {
		eots.FlagRespawnTimer.Stop()
		eots.FlagRespawnTimer = nil
	}
	if eots.FlagReturnTimer != nil {
		eots.FlagReturnTimer.Stop()
		eots.FlagReturnTimer = nil
	}
	eots.mu.Unlock()
	s.eotsMu.Lock()
	destroyed := s.eotsState[mapID] == eots
	if destroyed {
		delete(s.eotsState, mapID)
	}
	s.eotsMu.Unlock()
	if destroyed {
		s.triggerBGEvent(mapID, scripting.BGEventOnPreDestroy)
	}
}

// canCaptureTowerPoint mirrors Player::CanCaptureTowerPoint
// (Player.cpp:24710-24715): not stealthed, not invisible, alive.
// C++ gates BattlegroundEY::CheckSomeoneJoinedPoint /
// CheckSomeoneLeftPoint on it (BattlegroundEY.cpp:183/226); Go's
// proximity-capture model is itself unported, so this gates the
// click-to-flip tower arm below — the only tower capture path Go has.
func (s *session) canCaptureTowerPoint() bool {
	if s == nil || s.player == nil {
		return false
	}
	return !s.hasAuraType(spellAuraStealth) && !s.hasAuraType(spellAuraInvisibility) && !s.isDeadOrGhost()
}

func (s *Server) handleEOTSGameObjectUse(ctx context.Context, sess *session, guid uint64, entry uint32) bool {
	if s == nil || sess == nil || sess.player == nil {
		return true
	}
	eots := s.getOrCreateEOTSState(sess.player.Map)
	if eots == nil {
		return true
	}

	eots.mu.Lock()
	defer eots.mu.Unlock()

	if eots.Winner >= 0 {
		return true // Match ended
	}

	// BattlegroundEY::HandleAreaTrigger (BattlegroundEY.cpp:395): dead
	// players cannot trigger flag captures ("hack code, must be removed
	// later" in C++; the gate still stands in-tree).
	if sess.isDeadOrGhost() {
		return true
	}

	team := teamForRace(sess.player.Race) // 0 = Alliance, 1 = Horde

	// 1. Center Flag Pickup
	if entry == EOTSFlagCenterEntry {
		if eots.FlagState != EOTSFlagStateAtCenter {
			return true
		}
		// Range check to center
		if distance3D(sess.player.X, sess.player.Y, sess.player.Z, eots.CenterX, eots.CenterY, eots.CenterZ) > 10.0 {
			return true
		}

		eots.FlagState = EOTSFlagStateCarried
		eots.FlagCarrierGUID = sess.playerGUID
		if eots.FlagCenterGUID != 0 {
			s.setGameObjectHidden(eots.FlagCenterGUID, true)
		}

		sess.applyAura(EOTSSpellNetherstormFlag)
		// Reference: BattlegroundEY::EventPlayerClickedOnFlag
		// (BattlegroundEY.cpp:642) removes ENTER_PVP_COMBAT auras on pickup
		// and flags the picker's team worldstate ON_PLAYER.
		sess.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
		s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagState, EOTSFlagStateCarried)
		if team == 0 {
			s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagStateAlliance, eotsFlagStateOnPlayer)
		} else {
			s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagStateHorde, eotsFlagStateOnPlayer)
		}

		teamName := "Alliance"
		if team == 1 {
			teamName = "Horde"
		}
		s.broadcastBattlegroundMessage(eots.MapID, fmt.Sprintf("%s has taken the Netherstorm Flag for the %s!", sess.player.Name, teamName))
		return true
	}

	// 2. Dropped Flag Pickup
	if entry == EOTSFlagDroppedEntry {
		if eots.FlagState != EOTSFlagStateDropped {
			return true
		}
		// Stop return timer
		if eots.FlagReturnTimer != nil {
			eots.FlagReturnTimer.Stop()
			eots.FlagReturnTimer = nil
		}
		s.despawnDynamicGameObject(eots.FlagDroppedGUID)
		eots.FlagDroppedGUID = 0

		eots.FlagState = EOTSFlagStateCarried
		eots.FlagCarrierGUID = sess.playerGUID
		sess.applyAura(EOTSSpellNetherstormFlag)
		// Same EventPlayerClickedOnFlag arm as the center pickup:
		// ENTER_PVP_COMBAT strip + picker's team flag-state.
		sess.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
		s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagState, EOTSFlagStateCarried)
		if team == 0 {
			s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagStateAlliance, eotsFlagStateOnPlayer)
		} else {
			s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagStateHorde, eotsFlagStateOnPlayer)
		}

		teamName := "Alliance"
		if team == 1 {
			teamName = "Horde"
		}
		s.broadcastBattlegroundMessage(eots.MapID, fmt.Sprintf("%s has picked up the Netherstorm Flag for the %s!", sess.player.Name, teamName))
		return true
	}

	// 3. Tower Banner interaction
	towerID, ok := getEOTSTowerIDFromBannerEntry(entry)
	if !ok || towerID >= EOTSTowerMax {
		return true
	}

	tower := &eots.Towers[towerID]
	if distance3D(sess.player.X, sess.player.Y, sess.player.Z, tower.X, tower.Y, tower.Z) > 10.0 {
		return true
	}

	// Player::CanCaptureTowerPoint (Player.cpp:24710-24715): a stealthed
	// or invisible player cannot capture a tower point (BattlegroundEY
	// gates CheckSomeoneJoinedPoint/CheckSomeoneLeftPoint on it,
	// BattlegroundEY.cpp:183/226); the alive leg rides the isDeadOrGhost
	// gate at the top of this handler.
	if !sess.canCaptureTowerPoint() {
		return true
	}

	// BattlegroundEY::EventPlayerClickedOnFlag (BattlegroundEY.cpp:642-670)
	// is flag pickup only — no capture arm: clicking a controlled tower's
	// banner while carrying the flag does nothing in C++. Captures run
	// through HandleAreaTrigger 4476/4514/4516/4518
	// (handleEOTSFlagCaptureTrigger).

	// Otherwise, capturing or contesting the tower:
	if team == 0 { // Alliance claims/assaults tower
		if tower.State != EOTSTowerStateControlledAlliance {
			if tower.State == EOTSTowerStateControlledHorde && eots.HordeTowersCount > 0 {
				eots.HordeTowersCount--
				s.broadcastWorldState(eots.MapID, EOTSWorldStateBasesHorde, eots.HordeTowersCount)
			}
			tower.State = EOTSTowerStateControlledAlliance
			eots.AllianceTowersCount++
			s.broadcastWorldState(eots.MapID, EOTSWorldStateBasesAlliance, eots.AllianceTowersCount)
			s.updateEOTSTowerBanner(eots, towerID)
			s.updateEOTSTowerWorldStates(eots, towerID)
			s.broadcastBattlegroundMessage(eots.MapID, fmt.Sprintf("The Alliance has captured the %s!", eotsTowerNames[towerID]))
		}
	} else { // Horde claims/assaults tower
		if tower.State != EOTSTowerStateControlledHorde {
			if tower.State == EOTSTowerStateControlledAlliance && eots.AllianceTowersCount > 0 {
				eots.AllianceTowersCount--
				s.broadcastWorldState(eots.MapID, EOTSWorldStateBasesAlliance, eots.AllianceTowersCount)
			}
			tower.State = EOTSTowerStateControlledHorde
			eots.HordeTowersCount++
			s.broadcastWorldState(eots.MapID, EOTSWorldStateBasesHorde, eots.HordeTowersCount)
			s.updateEOTSTowerBanner(eots, towerID)
			s.updateEOTSTowerWorldStates(eots, towerID)
			s.broadcastBattlegroundMessage(eots.MapID, fmt.Sprintf("The Horde has captured the %s!", eotsTowerNames[towerID]))
		}
	}

	return true
}

func (s *Server) captureEOTSFlag(eots *eotsBattlegroundState, sess *session, team uint32) {
	// BattlegroundEY::UpdatePlayerScore(SCORE_FLAG_CAPTURES)
	// (BattlegroundEY.cpp:825-827) -> EY_OBJECTIVE_CAPTURE_FLAG (183).
	s.creditBGObjectiveCapture(sess.playerGUID, EOTSObjectiveCaptureFlag)
	s.addBGObjectiveScore(sess, func(score *bgPlayerScore) { score.FlagCaptures++ })
	sess.removeAura(EOTSSpellNetherstormFlag)
	// Reference: BattlegroundEY::EventPlayerCapturedFlag
	// (BattlegroundEY.cpp:784) strips ENTER_PVP_COMBAT auras on capture too.
	sess.removeAurasWithInterruptFlags(auraInterruptFlagEnterPvPCombat)
	eots.FlagCarrierGUID = 0
	eots.FlagState = EOTSFlagStateAtCenter

	towersHeld := eots.AllianceTowersCount
	if team == 1 {
		towersHeld = eots.HordeTowersCount
	}
	if towersHeld > 4 {
		towersHeld = 4
	}

	// Reference: EventPlayerCapturedFlag awards AddPoints(team,
	// BG_EY_FlagPoints[m_TeamPointsCount-1]) when the team holds a tower.
	s.addEOTSResources(eots, team, eotsFlagCapturePoints[towersHeld])

	teamName := "Alliance"
	if team == 1 {
		teamName = "Horde"
	}

	s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagState, EOTSFlagStateAtCenter)
	s.broadcastBattlegroundMessage(eots.MapID, fmt.Sprintf("%s captured the Netherstorm Flag for the %s (+%d resources)!", sess.player.Name, teamName, eotsFlagCapturePoints[towersHeld]))

	// Respawn central flag after BG_EY_FLAG_RESPAWN_TIME (8s)
	if eots.FlagRespawnTimer != nil {
		eots.FlagRespawnTimer.Stop()
	}
	eots.FlagRespawnTimer = time.AfterFunc(EOTSFlagRespawnTime, func() {
		eots.mu.Lock()
		defer eots.mu.Unlock()
		// Battle-over gate: a fire landing after EndBattleground must not
		// unhide the flag or broadcast into the finished battle (defense for
		// a fire racing the Stop at victory).
		if eots.Winner >= 0 {
			return
		}
		if eots.FlagCenterGUID != 0 {
			s.setGameObjectHidden(eots.FlagCenterGUID, false)
		}
		s.broadcastBattlegroundMessage(eots.MapID, "The Netherstorm Flag has reset!")
	})
}

// eotsTowerForCaptureTrigger maps a flag-capture area trigger to its tower
// (BattlegroundEY.h:107-110): 4476 Blood Elf, 4514 Fel Reaver, 4516 Mage
// Tower, 4518 Draenei Ruins.
func eotsTowerForCaptureTrigger(triggerID uint32) (uint32, bool) {
	switch triggerID {
	case 4476:
		return EOTSTowerBloodElf, true
	case 4514:
		return EOTSTowerFelReaver, true
	case 4516:
		return EOTSTowerMage, true
	case 4518:
		return EOTSTowerDraenei, true
	}
	return 0, false
}

// handleEOTSFlagCaptureTrigger runs BattlegroundEY::HandleAreaTrigger
// (BattlegroundEY.cpp:391-434) for the four point triggers: a living flag
// carrier entering a point their team controls captures — the walk-in path
// the tower-banner GO-click arm never covered. The caller holds no lock;
// this takes eots.mu like handleEOTSGameObjectUse.
func (s *Server) handleEOTSFlagCaptureTrigger(sess *session, triggerID uint32) {
	if s == nil || sess == nil || sess.player == nil {
		return
	}
	towerID, ok := eotsTowerForCaptureTrigger(triggerID)
	if !ok {
		return
	}
	eots := s.getOrCreateEOTSState(sess.player.Map)
	if eots == nil {
		return
	}
	eots.mu.Lock()
	defer eots.mu.Unlock()
	if eots.Winner >= 0 {
		return
	}
	// BattlegroundEY::HandleAreaTrigger (BattlegroundEY.cpp:395): dead
	// players cannot trigger flag captures.
	if sess.isDeadOrGhost() {
		return
	}
	team := teamForRace(sess.player.Race)
	tower := &eots.Towers[towerID]
	if eots.FlagState == EOTSFlagStateCarried && eots.FlagCarrierGUID == sess.playerGUID {
		isControlledByTeam := (team == 0 && tower.State == EOTSTowerStateControlledAlliance) ||
			(team == 1 && tower.State == EOTSTowerStateControlledHorde)
		if isControlledByTeam {
			s.captureEOTSFlag(eots, sess, team)
		}
	}
}

// handleEOTSPlayerDeath drops the flag if the dying player is carrying it.
func (s *Server) handleEOTSPlayerDeath(sess *session, bgMapID uint32) {
	if s == nil || sess == nil || sess.player == nil {
		return
	}
	mapID := bgMapID
	if mapID == 0 {
		mapID = sess.player.Map
	}
	if mapID != EOTSMapID {
		return
	}
	s.eotsMu.RLock()
	eots := s.eotsState[mapID]
	s.eotsMu.RUnlock()
	if eots == nil {
		return
	}

	eots.mu.Lock()
	defer eots.mu.Unlock()

	if eots.FlagCarrierGUID == sess.playerGUID {
		s.dropEOTSFlag(eots, sess)
	}
}

// carriedEOTSMap returns the EOTS map on which guid carries the flag, or 0.
// VehicleJoinEvent::Execute (Vehicle.cpp:846-848) gates the flag drop on
// player->GetBattleground(), never on the player's map, so a sim flag
// carrier standing off the BG map must still resolve its BG state here.
func (s *Server) carriedEOTSMap(guid uint64) uint32 {
	if s == nil || guid == 0 {
		return 0
	}
	s.eotsMu.RLock()
	snapshot := make(map[uint32]*eotsBattlegroundState, len(s.eotsState))
	for mapID, eots := range s.eotsState {
		snapshot[mapID] = eots
	}
	s.eotsMu.RUnlock()
	for mapID, eots := range snapshot {
		if eots == nil {
			continue
		}
		eots.mu.Lock()
		carries := eots.FlagCarrierGUID == guid
		eots.mu.Unlock()
		if carries {
			return mapID
		}
	}
	return 0
}

// handleEOTSPlayerLeave drops the flag if a leaving player is carrying it.
func (s *Server) handleEOTSPlayerLeave(sess *session, bgMapID uint32) {
	if s == nil || sess == nil || sess.player == nil {
		return
	}
	mapID := bgMapID
	if mapID == 0 {
		mapID = sess.player.Map
	}
	if mapID != EOTSMapID {
		return
	}
	s.eotsMu.RLock()
	eots := s.eotsState[mapID]
	s.eotsMu.RUnlock()
	if eots == nil {
		return
	}

	eots.mu.Lock()
	defer eots.mu.Unlock()

	if eots.FlagCarrierGUID == sess.playerGUID {
		s.dropEOTSFlag(eots, sess)
	}
}

func (s *Server) dropEOTSFlag(eots *eotsBattlegroundState, sess *session) {
	sess.removeAura(EOTSSpellNetherstormFlag)
	eots.FlagCarrierGUID = 0
	eots.FlagState = EOTSFlagStateDropped

	droppedLow := s.nextDynamicGameObjectLowGUID()
	droppedGUID := gameObjectGUID(droppedLow, EOTSFlagDroppedEntry)
	eots.FlagDroppedGUID = droppedGUID

	s.spawnDynamicGameObject(&dynamicGameObjectState{
		GUID:           droppedGUID,
		LowGUID:        droppedLow,
		Entry:          EOTSFlagDroppedEntry,
		Map:            eots.MapID,
		X:              sess.player.X,
		Y:              sess.player.Y,
		Z:              sess.player.Z,
		State:          GameObjectStateReady,
		Type:           GameObjectTypeFlagDrop,
		DisplayID:      EOTSFlagDroppedEntry,
		Size:           1.0,
		IsRuntimeSpawn: true,
	})

	s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagState, EOTSFlagStateDropped)
	// Reference: BattlegroundEY::EventPlayerDroppedFlag (BattlegroundEY.cpp:607)
	// resets both per-team flag-state worldstates to WAIT_RESPAWN.
	s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagStateAlliance, eotsFlagStateWaitRespawn)
	s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagStateHorde, eotsFlagStateWaitRespawn)
	s.broadcastBattlegroundMessage(eots.MapID, fmt.Sprintf("The Netherstorm Flag was dropped by %s!", sess.player.Name))

	if eots.FlagReturnTimer != nil {
		eots.FlagReturnTimer.Stop()
	}
	// Dropped-flag return also runs on BG_EY_FLAG_RESPAWN_TIME (8s).
	eots.FlagReturnTimer = time.AfterFunc(EOTSFlagRespawnTime, func() {
		eots.mu.Lock()
		defer eots.mu.Unlock()
		// Battle-over gate: same defense as the respawn-timer gate above.
		if eots.Winner >= 0 {
			return
		}
		if eots.FlagState == EOTSFlagStateDropped {
			s.despawnDynamicGameObject(eots.FlagDroppedGUID)
			eots.FlagDroppedGUID = 0
			eots.FlagState = EOTSFlagStateAtCenter
			if eots.FlagCenterGUID != 0 {
				s.setGameObjectHidden(eots.FlagCenterGUID, false)
			}
			s.broadcastWorldState(eots.MapID, EOTSWorldStateFlagState, EOTSFlagStateAtCenter)
			s.broadcastBattlegroundMessage(eots.MapID, "The Netherstorm Flag has reset to the center!")
		}
	})
}

func (s *Server) updateEOTSTowerBanner(eots *eotsBattlegroundState, towerID uint32) {
	if towerID >= EOTSTowerMax {
		return
	}
	tower := &eots.Towers[towerID]
	newEntry := getEOTSBannerEntry(towerID, tower.State)
	if newEntry == 0 {
		return
	}

	if tower.BannerGUID != 0 {
		s.despawnDynamicGameObject(tower.BannerGUID)
	}

	lowGUID := s.nextDynamicGameObjectLowGUID()
	newGUID := gameObjectGUID(lowGUID, newEntry)
	tower.BannerGUID = newGUID
	tower.BannerEntry = newEntry

	s.spawnDynamicGameObject(&dynamicGameObjectState{
		GUID:           newGUID,
		LowGUID:        lowGUID,
		Entry:          newEntry,
		Map:            eots.MapID,
		X:              tower.X,
		Y:              tower.Y,
		Z:              tower.Z,
		Orientation:    0,
		State:          GameObjectStateReady,
		Type:           GameObjectTypeGoober,
		DisplayID:      newEntry,
		Size:           1.0,
		IsRuntimeSpawn: true,
	})
}

func (s *Server) updateEOTSTowerWorldStates(eots *eotsBattlegroundState, towerID uint32) {
	if towerID >= EOTSTowerMax {
		return
	}
	tower := &eots.Towers[towerID]
	// Send 1 for active state icon, 0 for others
	for st := uint32(0); st < 3; st++ {
		val := uint32(0)
		if st == tower.State {
			val = 1
		}
		s.broadcastWorldState(eots.MapID, eotsTowerWorldStates[towerID][st], val)
	}
}

// sendEOTSInitWorldStatesTo serializes the live Eye of the Storm world states into
// SMSG_INIT_WORLD_STATES. Reference: BattlegroundEY::FillInitialWorldStates
// (BattlegroundEY.cpp:834-874): team point (tower) counts (2753/2752), the
// conflict/unk states (2742-2735, always 0), the per-tower control triples,
// the netherstorm flag state (2757: 1 while the flag is on its base), the
// top-stats visibility (2770/2769), the live team resources (2750/2749),
// and the constants 2565=142, 2720/2719/2718=0, 3085=379. Go models tower
// ownership as neutral/controlled only (no C++ contested flashing states),
// so UNCONTROL == state==Neutral and each CONTROL == state==that team.
func (s *Server) sendEOTSInitWorldStatesTo(sess *session) {
	if sess == nil || sess.player == nil {
		return
	}
	eots := s.getOrCreateEOTSState(sess.player.Map)
	if eots == nil {
		return
	}
	eots.mu.Lock()
	defer eots.mu.Unlock()

	towerOwned := func(towerID, state uint32) int32 {
		if eots.Towers[towerID].State == state {
			return 1
		}
		return 0
	}
	flagShown := int32(0)
	if eots.FlagState == EOTSFlagStateAtCenter {
		flagShown = 1
	}

	worldStates := [][2]int32{
		{int32(EOTSWorldStateBasesHorde), int32(eots.HordeTowersCount)},
		{int32(EOTSWorldStateBasesAlliance), int32(eots.AllianceTowersCount)},
		{2742, 0},
		{2741, 0},
		{2740, 0},
		{2739, 0},
		{2738, 0},
		{2737, 0},
		{2736, 0},
		{2735, 0},
		{2733, towerOwned(EOTSTowerDraenei, EOTSTowerStateControlledHorde)},
		{2732, towerOwned(EOTSTowerDraenei, EOTSTowerStateControlledAlliance)},
		{2731, towerOwned(EOTSTowerDraenei, EOTSTowerStateNeutral)},
		{2730, towerOwned(EOTSTowerMage, EOTSTowerStateControlledAlliance)},
		{2729, towerOwned(EOTSTowerMage, EOTSTowerStateControlledHorde)},
		{2728, towerOwned(EOTSTowerMage, EOTSTowerStateNeutral)},
		{2727, towerOwned(EOTSTowerFelReaver, EOTSTowerStateControlledHorde)},
		{2726, towerOwned(EOTSTowerFelReaver, EOTSTowerStateControlledAlliance)},
		{2725, towerOwned(EOTSTowerFelReaver, EOTSTowerStateNeutral)},
		{2724, towerOwned(EOTSTowerBloodElf, EOTSTowerStateControlledHorde)},
		{2723, towerOwned(EOTSTowerBloodElf, EOTSTowerStateControlledAlliance)},
		{2722, towerOwned(EOTSTowerBloodElf, EOTSTowerStateNeutral)},
		{int32(EOTSWorldStateFlagState), flagShown},
		{int32(EOTSWorldStateFlagStateHorde), 1},
		{int32(EOTSWorldStateFlagStateAlliance), 1},
		{int32(EOTSWorldStateHordeResources), int32(eots.HordeResources)},
		{int32(EOTSWorldStateAllianceResources), int32(eots.AllianceResources)},
		{2565, 142},
		{2720, 0},
		{2719, 0},
		{2718, 0},
		{3085, 379},
	}

	packet := protocol.NewBuffer(16 + len(worldStates)*8)
	packet.WriteI32(int32(sess.player.Map))
	packet.WriteI32(int32(sess.player.Zone))
	packet.WriteI32(0)
	packet.WriteU16(uint16(len(worldStates)))
	for _, ws := range worldStates {
		packet.WriteI32(ws[0])
		packet.WriteI32(ws[1])
	}
	_ = sess.write(uint16(protocol.OpcodeSMSG_INIT_WORLD_STATES), packet.Bytes(), true)
}

// TickResources advances continuous resource generation for elapsed milliseconds.
// Mirrors TrinityCore BattlegroundEY::PostUpdateImpl (BattlegroundEY.cpp:80-92):
// m_PointAddingTimer counts down by diff and the AddPoints arms fire every
// BG_EY_FPOINTS_TICK_TIME (2s). Wired from the world tick via updateEOTSBattles.
func (s *Server) TickEOTSResources(eots *eotsBattlegroundState, elapsedMs int64) {
	if eots == nil {
		return
	}
	eots.mu.Lock()
	defer eots.mu.Unlock()

	if eots.Winner >= 0 {
		return
	}

	eots.PointTickAccumMs -= elapsedMs
	if eots.PointTickAccumMs > 0 {
		return
	}
	eots.PointTickAccumMs = eotsPointTickIntervalMs

	if eots.AllianceTowersCount > 0 && eots.AllianceTowersCount <= 4 {
		s.addEOTSResources(eots, 0, eotsTowerTickPoints[eots.AllianceTowersCount])
	}
	if eots.HordeTowersCount > 0 && eots.HordeTowersCount <= 4 {
		s.addEOTSResources(eots, 1, eotsTowerTickPoints[eots.HordeTowersCount])
	}
}

// addEOTSResources mirrors BattlegroundEY::AddPoints (BattlegroundEY.cpp:144):
// score add, honor-score tic banking against m_HonorTics (GetBonusHonorFromKill(1)
// per team when the non-weekend 260-point threshold is reached), then the
// UpdateTeamScore arm (1600 clamp, EndBattleground on reaching max, resource
// worldstate). eots.mu is held by the caller.
func (s *Server) addEOTSResources(eots *eotsBattlegroundState, team uint32, points uint32) {
	var resources *uint32
	var honorTics *uint32
	var wsID uint32
	if team == 0 {
		resources = &eots.AllianceResources
		honorTics = &eots.HonorTicsAccum[0]
		wsID = EOTSWorldStateAllianceResources
	} else {
		resources = &eots.HordeResources
		honorTics = &eots.HonorTicsAccum[1]
		wsID = EOTSWorldStateHordeResources
	}

	*resources += points
	*honorTics += points
	if *honorTics >= eotsNotWeekendHonorTics {
		*honorTics -= eotsNotWeekendHonorTics
		s.rewardBGEndHonor(eots.MapID, team, 1)
	}

	if *resources >= eots.MaxResources {
		*resources = eots.MaxResources
		if eots.Winner < 0 {
			eots.Winner = int8(team)
			eots.EndedAt = time.Now()
			s.markBGSlotsWaitLeave(eots.MapID)
			// Reference: Battleground::EndBattleground (Battleground.cpp:667)
			// sets the winner and the instance leaves STATUS_IN_PROGRESS, so
			// the m_FlagsTimer arm (BattlegroundEY PostUpdateImpl) never ticks
			// again. Go models the flag respawn/return windows as
			// time.AfterFunc, so stop both armed timers here under the
			// caller's eots.mu (the lock is also held by both timer
			// callbacks, so Stop never races a running callback).
			if eots.FlagRespawnTimer != nil {
				eots.FlagRespawnTimer.Stop()
				eots.FlagRespawnTimer = nil
			}
			if eots.FlagReturnTimer != nil {
				eots.FlagReturnTimer.Stop()
				eots.FlagReturnTimer = nil
			}
			s.announceEOTSVictory(eots.MapID, team)
			s.triggerBGEvent(eots.MapID, scripting.BGEventOnEnd, team)
		}
	}
	s.broadcastWorldState(eots.MapID, wsID, *resources)
}

// sweepEOTSFelReaverFlagCapture is the Fel Reaver arm of
// BattlegroundEY::UpdatePointStatuses (BattlegroundEY.cpp:289-292), run from
// PostUpdateImpl's tower-cap check every BG_EY_FPOINTS_TICK_TIME (2s): the
// Fel Reaver capture trigger (4514) is covered by a bigger area trigger and
// never fires client-side, so a flag carrier standing within 3.0 yards of
// the point (2044.0, 1729.729, 1190.03) captures when their team owns the
// tower. The area-trigger path (handleEOTSFlagCaptureTrigger) covers the
// client-fired case; this sweep is the fallback for when it never fires.
// It runs on the 1s updateEOTSBattles cadence; the capture clears the
// carrier, so the denser tick is idempotent. eots.mu is held throughout,
// like handleEOTSFlagCaptureTrigger's captureEOTSFlag call.
func (s *Server) sweepEOTSFelReaverFlagCapture(eots *eotsBattlegroundState) {
	if s == nil || eots == nil {
		return
	}
	eots.mu.Lock()
	defer eots.mu.Unlock()
	if eots.Winner >= 0 || eots.FlagState != EOTSFlagStateCarried || eots.FlagCarrierGUID == 0 {
		return
	}
	carrier := s.findSessionByGUID(eots.FlagCarrierGUID)
	if carrier == nil || carrier.player == nil || carrier.player.Map != eots.MapID {
		return
	}
	// BattlegroundEY::HandleAreaTrigger (BattlegroundEY.cpp:395): dead
	// players cannot trigger flag captures.
	if carrier.isDeadOrGhost() {
		return
	}
	team := teamForRace(carrier.player.Race)
	tower := &eots.Towers[EOTSTowerFelReaver]
	controlledByTeam := (team == 0 && tower.State == EOTSTowerStateControlledAlliance) ||
		(team == 1 && tower.State == EOTSTowerStateControlledHorde)
	if !controlledByTeam {
		return
	}
	if pointDistance(distance3D(carrier.player.X, carrier.player.Y, carrier.player.Z, 2044.0, 1729.729, 1190.03), float64(carrier.player.CombatReach)) >= 3.0 { // BattlegroundEY.cpp:290 player->GetDistance(point) < 3
		return
	}
	s.captureEOTSFlag(eots, carrier, team)
}

// updateEOTSBattles ticks every live EotS state, driving the resource point tick
// (BattlegroundEY::PostUpdateImpl's m_PointAddingTimer arm). BattlegroundMgr::Update
// (BattlegroundMgr.cpp:94) sweeps all running instances with bg->Update(diff)
// every BATTLEGROUND_OBJECTIVE_UPDATE_INTERVAL (BattlegroundMgr.h:38 = 1000ms);
// the 1s gate here mirrors that cadence, like updateArenaBattles/updateAVBattles.
func (s *Server) updateEOTSBattles(now time.Time) {
	if s == nil {
		return
	}
	if !s.eotsTickLast.IsZero() && now.Sub(s.eotsTickLast) < time.Second {
		return
	}
	var elapsedMs int64 = 1000
	if !s.eotsTickLast.IsZero() {
		elapsedMs = now.Sub(s.eotsTickLast).Milliseconds()
	}
	s.eotsTickLast = now
	s.eotsMu.RLock()
	battles := make([]*eotsBattlegroundState, 0, len(s.eotsState))
	for _, eots := range s.eotsState {
		battles = append(battles, eots)
	}
	s.eotsMu.RUnlock()
	for _, eots := range battles {
		s.TickEOTSResources(eots, elapsedMs)
		s.sweepEOTSFelReaverFlagCapture(eots)
	}
}

func (s *Server) announceEOTSVictory(mapID uint32, winningTeam uint32) {
	teamName := "Alliance"
	if winningTeam == 1 {
		teamName = "Horde"
	}
	msg := fmt.Sprintf("The %s wins!", teamName)
	s.broadcastBattlegroundMessage(mapID, msg)
	// Reference: BattlegroundEY::EndBattleground (BattlegroundEY.cpp:316): the
	// winning team gets GetBonusHonorFromKill(1), then BOTH teams get the
	// completion honor, ahead of Battleground::EndBattleground.
	s.rewardBGEndHonor(mapID, winningTeam, 1)
	s.rewardBGEndHonor(mapID, 0, 1)
	s.rewardBGEndHonor(mapID, 1, 1)
	bgStatsID := s.creditBattlegroundWin(mapID, winningTeam)
	s.endBattlegroundRoster(mapID, 7, bgStatsID, winningTeam)
}

func (s *Server) getEOTSFlagCarriers(mapID uint32) []*session {
	if s == nil || mapID != EOTSMapID {
		return nil
	}
	s.eotsMu.RLock()
	eots := s.eotsState[mapID]
	s.eotsMu.RUnlock()
	if eots == nil {
		return nil
	}

	eots.mu.Lock()
	defer eots.mu.Unlock()

	var carriers []*session
	if eots.FlagCarrierGUID != 0 {
		if sess := s.findSessionByGUID(eots.FlagCarrierGUID); sess != nil {
			carriers = append(carriers, sess)
		}
	}
	return carriers
}

// eotsPrematureWinner is the score-compare leg of BattlegroundEY::GetPrematureWinner
// (BattlegroundEY.cpp:935-942): the team ahead on victory points wins a premature
// finish. Team ids match the rest of the Go EotS model (0 = alliance, 1 = horde).
// The tie fallthrough in C++ calls Battleground::GetPrematureWinner
// (Battleground.cpp:344-352), the min-players-per-team roster check — wired in
// updateBattlegroundPrematureFinish as bgBasePrematureWinner on the live
// roster counts, so a tie reports the roster winner or a draw, never no
// winner.
func eotsPrematureWinner(eots *eotsBattlegroundState) (uint32, bool) {
	if eots == nil {
		return 0, false
	}
	if eots.AllianceResources > eots.HordeResources {
		return 0, true
	}
	if eots.HordeResources > eots.AllianceResources {
		return 1, true
	}
	return 0, false
}
