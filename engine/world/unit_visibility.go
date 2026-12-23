package world

import (
	"context"
	"math"
	"math/rand/v2"
	"time"
)

// visibilityDirtyEntry is one deferred Unit::UpdateObjectVisibility mark:
// the unit's map/instance and position at mark time, for the forced
// fan-out the drain runs.
type visibilityDirtyEntry struct {
	mapID, instanceID uint32
	x, y              float32
}

// updateUnitVisibility mirrors Unit::UpdateObjectVisibility
// (Unit.cpp:12497-12509). Non-forced only marks the unit dirty — the C++
// AddToNotify(NOTIFY_VISIBILITY_CHANGED) flag, consumed by the next grid
// visit there and by the next updateActiveCreatures pass here
// (drainVisibilityDirty). Forced runs the fan-out immediately: the
// VisibleChangesNotifier leg (Object.cpp:3543, send create/destroy
// updates to nearby players) plus the AIRelocationNotifier leg
// (Unit.cpp:12506-12508, re-run MoveInLineOfSight for nearby creatures).
func (s *Server) updateUnitVisibility(ctx context.Context, mapID, instanceID uint32, guid uint64, x, y float32, forced bool) {
	if s == nil {
		return
	}
	if !forced {
		s.visibilityDirtyMu.Lock()
		if s.visibilityDirty == nil {
			s.visibilityDirty = make(map[uint64]visibilityDirtyEntry)
		}
		s.visibilityDirty[guid] = visibilityDirtyEntry{mapID: mapID, instanceID: instanceID, x: x, y: y}
		s.visibilityDirtyMu.Unlock()
		return
	}
	s.updateUnitVisibilityForced(ctx, mapID, instanceID, guid, x, y)
}

// updateUnitVisibilityForced runs the forced arm of
// Unit::UpdateObjectVisibility immediately for the unit at (x, y).
func (s *Server) updateUnitVisibilityForced(ctx context.Context, mapID, instanceID uint32, guid uint64, x, y float32) {
	if s == nil {
		return
	}
	// VisibleChangesNotifier leg (Object.cpp:3543-3548): nearby
	// observers re-evaluate this object — a phase-disjoint observer
	// gets the destroy (CanNeverSee, Object.cpp:1659-1662), an
	// intersecting one re-streams its neighbourhood (additive create
	// for a newly-visible creature/GO, and the phased player's own
	// UpdateVisibilityForPlayer re-stream). Go keeps no persistent
	// per-player creature/GO created-set, so the destroy is sent
	// without a HaveAtClient gate (client no-op when absent).
	if phase, known := s.visibilityObjectPhase(mapID, instanceID, guid); known {
		// The notifier visits within the object's GetVisibilityRange
		// (Object.cpp:3546, :1534-1542): far-visible/override radius
		// for creatures and gameobjects, map range otherwise.
		visRange := s.visibilityRangeForMap(mapID)
		if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
			visRange = s.creatureVisibilityRange(mapID, m.FarVisible, m.VisibilityDistType)
		} else if uint16(guid>>48) == 0xF110 {
			visRange = s.gameObjectVisibilityRange(mapID, instanceID, guid)
		}
		s.sessionsMu.RLock()
		type observer struct {
			sess           *session
			guid, farsight uint64
			px, py         float32
		}
		var candidates []observer
		for sess := range s.sessions {
			if sess.authed && sess.worldReady.Load() && sess.player != nil &&
				sess.player.Map == mapID && sess.player.InstanceID == instanceID {
				candidates = append(candidates, observer{sess, sess.player.GUID, sess.player.SeerGUID, sess.player.X, sess.player.Y})
			}
		}
		s.sessionsMu.RUnlock()
		// Shared-vision/farsight viewers qualify on their viewpoint as
		// well as their body (VisibleChangesNotifier shared-vision
		// legs, GridNotifiers.cpp:88-126): body-or-seer union.
		var observers []*session
		for _, cand := range candidates {
			if math.Hypot(float64(cand.px-x), float64(cand.py-y)) <= visRange {
				observers = append(observers, cand.sess)
				continue
			}
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, cand.guid, cand.farsight); ok &&
				math.Hypot(float64(vx-x), float64(vy-y)) <= visRange {
				observers = append(observers, cand.sess)
			}
		}
		for _, obs := range observers {
			if obs.playerGUID != guid && phase&obs.currentPlayerPhaseMask() == 0 {
				obs.sendDestroyObject(guid, false)
				obs.removeVisiblePlayers([]uint64{guid})
				continue
			}
			obs.streamNearbyObjects(ctx)
		}
	}
	s.refreshPlayerVisibility()
	players := s.snapshotPlayerPositions()
	if len(players) == 0 {
		return
	}
	s.relocateVisibilityMIOS(ctx, mapID, instanceID, x, y, players, time.Now())
}

// visibilityNotifyBucket is one NGrid twin for the relocation-notify
// timer: Map::ProcessRelocationNotifies (Map.cpp:930-1005) runs per
// ACTIVE grid on its PeriodicTimer, and ResetNotifier clears the
// NOTIFY_VISIBILITY_CHANGED flags of creatures/players in that grid's
// marked cells only. Go has no grids; marks bucket by map/instance and
// SIZE_OF_GRIDS (533.3333) coordinates, each bucket carrying the
// PeriodicTimer expiry (initial irand(0,1000), NGrid.cpp:21-26).
type visibilityNotifyBucket struct {
	mapID, instanceID uint32
	gx, gy            int32
}

func visibilityNotifyBucketFor(e visibilityDirtyEntry) visibilityNotifyBucket {
	return visibilityNotifyBucket{e.mapID, e.instanceID,
		int32(math.Floor(float64(e.x) / goSizeOfGrids)),
		int32(math.Floor(float64(e.y) / goSizeOfGrids))}
}

// visibilityNotifyPeriodForMap is m_VisibilityNotifyPeriod by map type
// (Map.cpp:308-313, InstanceMap :3820-3825, BattlegroundMap
// :4323-4328; World.cpp:1288-1290, defaults 1000, unclamped). A
// non-positive configured period fires every drain, as C++ TReset
// (expire += max(period, diff), Timer.h:182) does.
func (s *Server) visibilityNotifyPeriodForMap(mapID uint32) int64 {
	period := s.Config.VisibilityNotifyPeriodContinents
	key := "Visibility.Notify.Period.OnContinents"
	if s.Data != nil {
		if entry, found, err := s.Data.Map(mapID); err == nil && found {
			switch entry.InstanceType {
			case 1, 2:
				period = s.Config.VisibilityNotifyPeriodInstances
				key = "Visibility.Notify.Period.InInstances"
			case 3, 4:
				period = s.Config.VisibilityNotifyPeriodBGArenas
				key = "Visibility.Notify.Period.InBGArenas"
			}
		}
	}
	if period <= 0 && !s.Config.SeenKey(key) {
		// Zero-value config (unloaded/test servers) reads as the C++
		// default; an explicitly configured 0/negative period is
		// unclamped in C++ (World.cpp:1288-1290) and fires every drain.
		return 1000
	}
	return int64(period)
}

// drainVisibilityDirty is Map::ProcessRelocationNotifies +
// ResetNotifier (Map.cpp:918-1005): each bucket's timer advances by
// the elapsed diff (TUpdate); buckets whose timer passed consume
// their marks (DelayedUnitRelocation twin: reciprocal player
// create/destroy via refreshPlayerVisibility, creature/GO creates for
// stationary observers via streamNearbyObjects, MIOS per mark) and
// reset by max(period, diff) preserving overshoot (TReset). Marks in
// unpassed buckets persist, as flags in unmarked cells do. Called
// from updateActiveCreatures on the world tick; with no players
// online the marks persist (Map.cpp:904-905 gate).
func (s *Server) drainVisibilityDirty(ctx context.Context) {
	if s == nil {
		return
	}
	now := time.Now()
	s.visibilityDirtyMu.Lock()
	if len(s.visibilityDirty) == 0 {
		s.visibilityNotifyLast = now
		s.visibilityDirtyMu.Unlock()
		return
	}
	players := s.snapshotPlayerPositions()
	if len(players) == 0 {
		s.visibilityNotifyLast = now
		s.visibilityDirtyMu.Unlock()
		return
	}
	var diff int64
	if !s.visibilityNotifyLast.IsZero() {
		diff = now.Sub(s.visibilityNotifyLast).Milliseconds()
	}
	s.visibilityNotifyLast = now
	if s.visibilityNotifyExpire == nil {
		s.visibilityNotifyExpire = make(map[visibilityNotifyBucket]int64)
	}
	buckets := make(map[visibilityNotifyBucket][]uint64)
	for guid, e := range s.visibilityDirty {
		b := visibilityNotifyBucketFor(e)
		buckets[b] = append(buckets[b], guid)
	}
	var due []visibilityDirtyEntry
	for b, guids := range buckets {
		expire, known := s.visibilityNotifyExpire[b]
		if !known {
			expire = int64(rand.IntN(1001))
		}
		expire -= diff
		if expire > 0 {
			s.visibilityNotifyExpire[b] = expire
			continue
		}
		period := s.visibilityNotifyPeriodForMap(b.mapID)
		if diff > period {
			period = diff
		}
		s.visibilityNotifyExpire[b] = expire + period
		for _, guid := range guids {
			due = append(due, s.visibilityDirty[guid])
			delete(s.visibilityDirty, guid)
		}
	}
	s.visibilityDirtyMu.Unlock()
	if len(due) == 0 {
		return
	}
	s.refreshPlayerVisibility()
	// DelayedUnitRelocation creature/player legs: stationary
	// observers within visibility range of a consumed mark re-stream
	// their neighbourhood (additive creates; creature/GO range-out
	// destroys need a per-session created-set Go does not keep).
	streamed := make(map[*session]struct{})
	for _, e := range due {
		visRange := s.visibilityRangeForMap(e.mapID)
		for _, p := range players {
			if p.Sess == nil || p.Map != e.mapID || p.InstanceID != e.instanceID {
				continue
			}
			if _, done := streamed[p.Sess]; done {
				continue
			}
			if math.Hypot(float64(p.X-e.x), float64(p.Y-e.y)) <= visRange {
				streamed[p.Sess] = struct{}{}
				p.Sess.streamNearbyObjects(ctx)
			}
		}
	}
	for _, e := range due {
		s.relocateVisibilityMIOS(ctx, e.mapID, e.instanceID, e.x, e.y, players, now)
	}
}

// relocateVisibilityMIOS is the AIRelocationNotifier leg of
// Unit::UpdateObjectVisibility (Unit.cpp:12506-12508): re-run
// MoveInLineOfSight for creature motions within visibility range of
// (x, y), via the per-tick proximity step.
func (s *Server) relocateVisibilityMIOS(ctx context.Context, mapID, instanceID uint32, x, y float32, players []playerPos, now time.Time) {
	if s == nil || len(players) == 0 {
		return
	}
	visRange := float32(s.visibilityRangeForMap(mapID))
	if visRange <= 0 {
		visRange = 100.0
	}
	s.motionMu.Lock()
	motions := make([]*creatureMotion, 0)
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m == nil {
			continue
		}
		if math.Hypot(float64(m.X-x), float64(m.Y-y)) <= float64(visRange) {
			motions = append(motions, m)
		}
	}
	s.motionMu.Unlock()
	for _, m := range motions {
		s.stepCreatureMoveInLOSProximity(ctx, m, players, now)
	}
}

// snapshotPlayerPositions is the online-player snapshot updateActiveCreatures
// builds for the creature sweep: every world-ready session with its
// position, GM/dead flags, faction template and reputations.
func (s *Server) snapshotPlayerPositions() []playerPos {
	if s == nil {
		return nil
	}
	var players []playerPos
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil {
			isGM := (sess.player.ExtraFlags&playerExtraGMOn != 0) || (sess.player.PlayerFlags&playerFlagGM != 0)
			// Phase-anywhere rides on GM_ON; serverside-hidden visibility
			// rides on the GM visibility detect (see creatures.go) — a GM
			// after `.gm visible on` keeps phase-anywhere but loses hidden.
			seesHidden := sess.gmVisibilityDetect >= secGameMaster
			isDead := (sess.player.Health == 0 && sess.player.MaxHealth > 0) || sess.player.PlayerFlags&playerFlagGhost != 0
			players = append(players, playerPos{
				Map:             sess.player.Map,
				InstanceID:      sess.player.InstanceID,
				X:               sess.player.X,
				Y:               sess.player.Y,
				Z:               sess.player.Z,
				GUID:            sess.playerGUID,
				Race:            sess.player.Race,
				Class:           sess.player.Class,
				Level:           sess.player.Level,
				IsGM:            isGM,
				SeesHidden:      seesHidden,
				IsDead:          isDead,
				FactionTemplate: sess.effectiveFactionTemplate(sess.player.Race),
				Reputations:     playerReputationMap(sess.player.Reputations),
				Sess:            sess,
			})
		}
	}
	s.sessionsMu.RUnlock()
	return players
}

// visibilityObjectPhase resolves the stored phase mask of the object
// an UpdateObjectVisibility fan-out is about: a player session's
// derived mask, a creature motion's effective mask, or a gameobject
// state's mask. known=false when no live object resolves (the
// fan-out then keeps the player-visibility rebuild only).
func (s *Server) visibilityObjectPhase(mapID, instanceID uint32, guid uint64) (uint32, bool) {
	if s == nil || guid == 0 {
		return 0, false
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return sess.currentPlayerPhaseMask(), true
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		return s.creatureEffectivePhaseMask(m), true
	}
	if _, _, _, phase, ok := s.gameObjectPositionInInstance(mapID, instanceID, guid); ok {
		if phase == 0 {
			phase = 1
		}
		return phase, true
	}
	return 0, false
}
