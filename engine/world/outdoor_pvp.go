package world

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// outdoorPvPUpdateInterval is OUTDOORPVP_OBJECTIVE_UPDATE_INTERVAL (OutdoorPvPMgr.h:21).
const outdoorPvPUpdateInterval = time.Second

type objectiveState uint8

const (
	objectiveNeutral objectiveState = iota
	objectiveAlliance
	objectiveHorde
	objectiveNeutralAllianceChallenge
	objectiveNeutralHordeChallenge
	objectiveAllianceHordeChallenge
	objectiveHordeAllianceChallenge
)

// outdoorObject is go_type (OutdoorPvP.h:54-60).
type outdoorObject struct {
	entry, mapID uint32
	x, y, z, o   float32
	rotation     [4]float32
}

// outdoorCreature is a creature_type with the GUID of its live spawn (OutdoorPvP.h:62-67).
type outdoorCreature struct {
	entry, mapID uint32
	x, y, z, o   float32
	guid         uint64
	missing      bool
}

// outdoorPvPZone is the virtual surface of OutdoorPvP. The manager calls every method but setup with its lock held; packets, casts and object changes go through queue.
type outdoorPvPZone interface {
	base() *outdoorPvP
	setup(ctx context.Context) bool
	playerEnterZone(ctx context.Context, sess *session)
	playerLeaveZone(ctx context.Context, sess *session)
	update(ctx context.Context, diff uint32, present [][]outdoorPvPVisitor) bool
	worldStates() [][2]int32
	playerKill(ctx context.Context, killer, victim *session)
	areaTrigger(ctx context.Context, sess *session, triggerID uint32) bool
	dropFlag(ctx context.Context, sess *session, spellID uint32) bool
	customSpell(ctx context.Context, sess *session, spellID uint32, object *dynamicGameObjectState, active bool) bool
	openObject(ctx context.Context, sess *session, guid uint64) bool
	canTalkTo(sess *session, creatureGUID uint64) bool
	gossipOption(ctx context.Context, sess *session, creatureGUID uint64) bool
}

// outdoorPvPPoint is the virtual surface of OPvPCapturePoint.
type outdoorPvPPoint interface {
	base() *capturePoint
	canUpdate() bool
	changeState(ctx context.Context)
	worldStates() [][2]int32
}

// outdoorPvPVisitor is a player who counts for a capture point.
type outdoorPvPVisitor struct {
	sess *session
	team uint32
	bots uint32
}

// outdoorPvPManager is OutdoorPvPMgr. zones and byZone are fixed once init returns.
type outdoorPvPManager struct {
	server *Server
	mu     sync.Mutex
	zones  []outdoorPvPZone
	byZone map[uint32]outdoorPvPZone
	timer  time.Duration
	queued []func()
}

type outdoorPvP struct {
	mgr     *outdoorPvPManager
	zoneIDs []uint32
	players [2]map[uint64]struct{}
	points  []outdoorPvPPoint
	objects map[uint64]struct{}
}

type capturePoint struct {
	mgr                          *outdoorPvPManager
	object                       *dynamicGameObjectState
	radius                       float32
	displayField, sliderField    uint32
	neutralField, neutralPercent uint32
	maxValue, minValue, maxSpeed float32
	value                        float32
	state, oldState              objectiveState
	active                       [2]map[uint64]struct{}
}

func newOutdoorPvP(mgr *outdoorPvPManager, zoneIDs ...uint32) *outdoorPvP {
	return &outdoorPvP{mgr: mgr, zoneIDs: zoneIDs, players: [2]map[uint64]struct{}{{}, {}}, objects: map[uint64]struct{}{}}
}

func (z *outdoorPvP) base() *outdoorPvP { return z }

func (p *capturePoint) base() *capturePoint { return p }

func (p *capturePoint) canUpdate() bool { return true }

// outdoorPvPScripts maps outdoorpvp_template.ScriptName to its zone (OutdoorPvPScriptLoader.cpp).
var outdoorPvPScripts = map[string]func(*outdoorPvPManager) outdoorPvPZone{
	"outdoorpvp_ep": newPlaguelandsPvP,
	"outdoorpvp_hp": newHellfirePvP,
	"outdoorpvp_na": newNagrandPvP,
	"outdoorpvp_tf": newTerokkarPvP,
	"outdoorpvp_si": newSilithusPvP,
	"outdoorpvp_zm": newZangarmarshPvP,
}

// initOutdoorPvP is OutdoorPvPMgr::InitOutdoorPvP (OutdoorPvPMgr.cpp:52-117). It runs before the first tick and the first login.
func (s *Server) initOutdoorPvP(ctx context.Context) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	m := &outdoorPvPManager{server: s, byZone: make(map[uint32]outdoorPvPZone)}
	s.outdoorPvP = m
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT TypeId, COALESCE(ScriptName, '') FROM outdoorpvp_template WHERE TypeId NOT IN (SELECT entry FROM disables WHERE sourceType = ?)", disableTypeOutdoorPvP)
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("failed to load outdoor PvP definitions", "error", err)
		}
		return
	}
	var scripts [maxOutdoorPVPTypes]string
	count := 0
	for rows.Next() {
		var typeID int64
		var script string
		if err := rows.Scan(&typeID, &script); err != nil {
			continue
		}
		if typeID < 0 || typeID >= maxOutdoorPVPTypes {
			if s.Logger != nil {
				s.Logger.Error("invalid outdoor PvP type in outdoorpvp_template, skipped", "type", typeID)
			}
			continue
		}
		scripts[typeID] = script
		count++
	}
	rows.Close()
	if count == 0 {
		return
	}
	for typeID := 1; typeID < maxOutdoorPVPTypes; typeID++ {
		create := outdoorPvPScripts[scripts[typeID]]
		if create == nil {
			if s.Logger != nil {
				s.Logger.Error("outdoor PvP type has no zone script", "type", typeID, "script", scripts[typeID])
			}
			continue
		}
		zone := create(m)
		if !zone.setup(ctx) {
			if s.Logger != nil {
				s.Logger.Error("outdoor PvP setup failed", "type", typeID)
			}
			continue
		}
		for _, zoneID := range zone.base().zoneIDs {
			m.byZone[zoneID] = zone
		}
		m.zones = append(m.zones, zone)
	}
	if s.Logger != nil {
		s.Logger.Info("loaded outdoor PvP definitions", "count", count)
	}
}

// zoneFor is GetOutdoorPvPToZoneId.
func (m *outdoorPvPManager) zoneFor(zoneID uint32) outdoorPvPZone {
	if m == nil {
		return nil
	}
	return m.byZone[zoneID]
}

// apply runs fn under the lock, then everything it queued outside it.
func (m *outdoorPvPManager) apply(fn func()) {
	m.mu.Lock()
	fn()
	queued := m.queued
	m.queued = nil
	m.mu.Unlock()
	for _, run := range queued {
		run()
	}
}

func (m *outdoorPvPManager) queue(run func()) { m.queued = append(m.queued, run) }

// player is ObjectAccessor::FindPlayer.
func (m *outdoorPvPManager) player(guid uint64) *session {
	if sess := m.server.findSessionByGUID(guid); sess != nil && sess.player != nil && sess.worldReady.Load() {
		return sess
	}
	return nil
}

// each queues run for every listed player who is still in the world.
func (m *outdoorPvPManager) each(guids map[uint64]struct{}, run func(*session)) {
	for guid := range guids {
		m.queue(func() {
			if sess := m.player(guid); sess != nil {
				run(sess)
			}
		})
	}
}

func (m *outdoorPvPManager) setArtKit(object *dynamicGameObjectState, kit uint8) {
	if object != nil {
		m.queue(func() { m.server.setGameObjectArtKit(object.Map, object.InstanceID, object.GUID, kit) })
	}
}

// spawnObject is ObjectMgr::AddGameObjectData (ObjectMgr.cpp:2275-2320).
func (m *outdoorPvPManager) spawnObject(ctx context.Context, object outdoorObject) *dynamicGameObjectState {
	dyn := m.newObject(ctx, object)
	if dyn != nil {
		m.server.spawnDynamicGameObject(dyn)
	}
	return dyn
}

// addObject is OPvPCapturePoint::AddObject (OutdoorPvP.cpp:120-129).
func (z *outdoorPvP) addObject(ctx context.Context, object outdoorObject) *dynamicGameObjectState {
	dyn := z.mgr.spawnObject(ctx, object)
	if dyn != nil {
		z.objects[dyn.GUID] = struct{}{}
	}
	return dyn
}

// removeObject is OPvPCapturePoint::DelObject (OutdoorPvP.cpp:181-191).
func (z *outdoorPvP) removeObject(object *dynamicGameObjectState) {
	if object != nil {
		delete(z.objects, object.GUID)
		z.mgr.queue(func() { z.mgr.server.despawnDynamicGameObjectInInstance(object.Map, object.InstanceID, object.GUID) })
	}
}

// replaceObject is DelObject followed by AddObject.
func (z *outdoorPvP) replaceObject(ctx context.Context, old *dynamicGameObjectState, object outdoorObject) *dynamicGameObjectState {
	m := z.mgr
	z.removeObject(old)
	dyn := m.newObject(ctx, object)
	if dyn != nil {
		z.objects[dyn.GUID] = struct{}{}
		m.queue(func() { m.server.spawnDynamicGameObject(dyn) })
	}
	return dyn
}

// keepCreature is OPvPCapturePoint::AddCreature (OutdoorPvP.cpp:131-140) with the grid load and zero respawn delay its spawn data gives: it spawns the creature whenever the map has none.
func (m *outdoorPvPManager) keepCreature(ctx context.Context, creature *outdoorCreature) {
	if creature.missing {
		return
	}
	guid := creature.guid
	m.queue(func() {
		if guid != 0 && m.server.findCreatureMotion(creature.mapID, 0, guid) != nil {
			return
		}
		m.summon(ctx, creature)
	})
}

// spawnCreature queues OPvPCapturePoint::AddCreature for a creature that never respawns.
func (m *outdoorPvPManager) spawnCreature(ctx context.Context, creature *outdoorCreature) {
	m.queue(func() { m.summon(ctx, creature) })
}

// summon runs outside the lock; the corpse stays for the creature's own decay time.
func (m *outdoorPvPManager) summon(ctx context.Context, creature *outdoorCreature) {
	decay := m.server.creatureCorpseDelaySeconds(ctx, creature.entry) * 1000
	motion := m.server.summonTempCreature(ctx, tempSummonOrigin{Map: creature.mapID, Phase: 1, HasPhase: true}, creature.entry, creature.x, creature.y, creature.z, creature.o, uint8(tempSummonCorpseTimedDespawn), decay)
	m.apply(func() {
		if creature.missing = motion == nil; motion != nil {
			creature.guid = motion.GUID
		}
	})
}

// removeCreature is OPvPCapturePoint::DelCreature (OutdoorPvP.cpp:166-179).
func (m *outdoorPvPManager) removeCreature(ctx context.Context, creature outdoorCreature) {
	if creature.guid != 0 {
		m.queue(func() { m.server.despawnCreatureMotion(ctx, creature.mapID, 0, creature.guid) })
	}
}

// aliveCreatures counts the living among guids. It runs outside the lock.
func (m *outdoorPvPManager) aliveCreatures(mapID uint32, guids []uint64) (alive uint32) {
	m.server.motionMu.Lock()
	defer m.server.motionMu.Unlock()
	for _, guid := range guids {
		if motion := m.server.findCreatureMotionLocked(mapID, 0, guid); motion != nil && motion.Health != 0 {
			alive++
		}
	}
	return alive
}

func (m *outdoorPvPManager) newObject(ctx context.Context, object outdoorObject) *dynamicGameObjectState {
	s := m.server
	tmpl, err := gobjectTemplateByEntry(ctx, s.WorldStore.DB, object.entry)
	if err != nil || tmpl == nil {
		return nil
	}
	size, artKit := tmpl.size, uint8(0)
	if size <= 0 {
		size = 1
	}
	if tmpl.goType == GameObjectTypeCapturePoint {
		artKit = 21
	}
	low := s.nextDynamicGameObjectLowGUID()
	return &dynamicGameObjectState{GUID: gameObjectGUID(low, object.entry), LowGUID: low, Entry: object.entry, ScriptName: tmpl.script, Map: object.mapID, X: object.x, Y: object.y, Z: object.z, Orientation: object.o, State: GameObjectStateReady, AnimProgress: 100, ArtKit: artKit, Type: tmpl.goType, DisplayID: tmpl.displayID, Size: size, Flags: s.gameObjectTemplateAddonFlags(object.entry), Faction: s.gameObjectTemplateAddonFaction(object.entry), Data1: tmpl.data1, ParentRotation: [4]float32{0, 0, 0, 1}, LocalRotation: object.rotation, PhaseMask: 1, IsRuntimeSpawn: true}
}

// newCapturePoint is OPvPCapturePoint::SetCapturePointData (OutdoorPvP.cpp:152-181).
func (m *outdoorPvPManager) newCapturePoint(ctx context.Context, object outdoorObject) *capturePoint {
	if tmpl, err := gobjectTemplateByEntry(ctx, m.server.WorldStore.DB, object.entry); err != nil || tmpl == nil || tmpl.goType != GameObjectTypeCapturePoint {
		if m.server.Logger != nil {
			m.server.Logger.Error("outdoor PvP gameobject is not a capture point", "entry", object.entry)
		}
		return m.bindCapturePoint(ctx, nil)
	}
	return m.bindCapturePoint(ctx, m.spawnObject(ctx, object))
}

// bindCapturePoint reads the template of a spawned banner; BfCapturePoint::SetCapturePointData (Battlefield.cpp:893-918) reads the same fields.
func (m *outdoorPvPManager) bindCapturePoint(ctx context.Context, object *dynamicGameObjectState) *capturePoint {
	p := &capturePoint{mgr: m, object: object, active: [2]map[uint64]struct{}{{}, {}}}
	if object == nil {
		return p
	}
	data := m.server.loadGameObjectTemplateData(ctx, object.Entry)
	minTime := data[16]
	if minTime == 0 {
		minTime = 60
	}
	p.radius, p.displayField, p.sliderField, p.neutralPercent, p.neutralField = float32(data[0]), data[2], data[3], data[12], data[13]
	p.maxValue = float32(data[17])
	p.maxSpeed = p.maxValue / float32(minTime)
	p.minValue = p.maxValue * float32(p.neutralPercent) / 100
	return p
}

// isOutdoorPvPActive is Player::IsOutdoorPvPActive (Player.cpp:7323-7326).
func (s *session) isOutdoorPvPActive() bool {
	if s.isDeadOrGhost() || s.player.PVPFlags&pvpFlagPvP == 0 || s.isInFlight() || s.hasAuraType(spellAuraModInvisibility) || s.hasAuraType(spellAuraModStealth) {
		return false
	}
	info, ok := s.lastMovementInfoSnapshot()
	return !ok || info.Flags&movementFlying == 0
}

// handleOutdoorPvPEnterZone is OutdoorPvPMgr::HandlePlayerEnterZone (OutdoorPvPMgr.cpp:124-135).
func (s *session) handleOutdoorPvPEnterZone(ctx context.Context, zoneID uint32) {
	m := s.server.outdoorPvP
	zone := m.zoneFor(zoneID)
	if zone == nil {
		return
	}
	m.apply(func() {
		if !zone.base().hasPlayer(s) {
			zone.playerEnterZone(ctx, s)
		}
	})
}

// handleOutdoorPvPLeaveZone is OutdoorPvPMgr::HandlePlayerLeaveZone (OutdoorPvPMgr.cpp:137-149).
func (s *session) handleOutdoorPvPLeaveZone(ctx context.Context, zoneID uint32) {
	m := s.server.outdoorPvP
	zone := m.zoneFor(zoneID)
	if zone == nil {
		return
	}
	m.apply(func() {
		if zone.base().hasPlayer(s) {
			zone.playerLeaveZone(ctx, s)
		}
	})
}

func (z *outdoorPvP) hasPlayer(sess *session) bool {
	_, ok := z.players[effectiveTeamFor(sess.player)][sess.playerGUID]
	return ok
}

func (z *outdoorPvP) enter(sess *session) {
	z.players[effectiveTeamFor(sess.player)][sess.playerGUID] = struct{}{}
}

// leave is OutdoorPvP::HandlePlayerLeaveZone (OutdoorPvP.cpp:270-281); cleared lists the zone's world states, skipped on logout.
func (z *outdoorPvP) leave(sess *session, cleared []uint32) {
	for _, point := range z.points {
		point.base().playerLeave(sess)
	}
	if !sess.logoutHook {
		z.mgr.queue(func() {
			for _, field := range cleared {
				sess.sendWorldState(field, 0)
			}
		})
	}
	delete(z.players[effectiveTeamFor(sess.player)], sess.playerGUID)
}

func (z *outdoorPvP) sendUpdateWorldState(field, value uint32) {
	for _, team := range z.players {
		z.mgr.each(team, func(sess *session) { sess.sendWorldState(field, value) })
	}
}

// teamCast and teamRemoveAura are the two arms of OutdoorPvP::TeamCastSpell (OutdoorPvP.cpp:597-611).
func (z *outdoorPvP) teamCast(ctx context.Context, team, spellID uint32) {
	z.mgr.each(z.players[team], func(sess *session) { sess.castSpellDirect(ctx, spellID, sess.playerGUID) })
}

func (z *outdoorPvP) teamRemoveAura(team, spellID uint32) {
	z.mgr.each(z.players[team], func(sess *session) { sess.removeAura(spellID) })
}

// sendDefenseMessage is OutdoorPvP::SendDefenseMessage (OutdoorPvP.cpp:657-673): the broadcast text in each player's language, to players in the zone itself.
func (z *outdoorPvP) sendDefenseMessage(ctx context.Context, zoneID, textID uint32) {
	server := z.mgr.server
	var row broadcastTextRow
	z.mgr.queue(func() { row, _ = server.lookupBroadcastText(ctx, textID) })
	for _, team := range z.players {
		z.mgr.each(team, func(sess *session) {
			if sess.player.Zone != zoneID {
				return
			}
			text := server.broadcastTextGetText(ctx, textID, row, sess.locale, 0)
			packet := protocol.NewBuffer(9 + len(text))
			packet.WriteU32(zoneID)
			packet.WriteU32(uint32(len(text)))
			packet.WriteCString(text)
			_ = sess.write(uint16(protocol.OpcodeSMSG_DEFENSE_MESSAGE), packet.Bytes(), true)
		})
	}
}

// playerKill, areaTrigger, dropFlag and customSpell are the OutdoorPvP defaults (OutdoorPvP.cpp:510-594).
func (z *outdoorPvP) playerKill(context.Context, *session, *session) {}

func (z *outdoorPvP) areaTrigger(context.Context, *session, uint32) bool { return false }

func (z *outdoorPvP) dropFlag(context.Context, *session, uint32) bool { return false }

func (z *outdoorPvP) customSpell(_ context.Context, _ *session, _ uint32, _ *dynamicGameObjectState, active bool) bool {
	return active && len(z.points) != 0
}

// openObject is OutdoorPvP::HandleOpenGo (OutdoorPvP.cpp:518-576): every object the zone added counts as handled.
func (z *outdoorPvP) openObject(_ context.Context, _ *session, guid uint64) bool {
	_, ok := z.objects[guid]
	return ok
}

func (z *outdoorPvP) canTalkTo(*session, uint64) bool { return false }

func (z *outdoorPvP) gossipOption(context.Context, *session, uint64) bool { return false }

// updatePoints is OutdoorPvP::Update (OutdoorPvP.cpp:285-294).
func (z *outdoorPvP) updatePoints(ctx context.Context, diff uint32, present [][]outdoorPvPVisitor) bool {
	changed := false
	for i, point := range z.points {
		if point.canUpdate() && point.base().update(present[i], diff) {
			point.changeState(ctx)
			changed = true
		}
	}
	return changed
}

func (z *outdoorPvP) insideObjective(sess *session) bool {
	for _, point := range z.points {
		if _, ok := point.base().active[effectiveTeamFor(sess.player)][sess.playerGUID]; ok {
			return true
		}
	}
	return false
}

// updateOutdoorPvP is OutdoorPvPMgr::Update (OutdoorPvPMgr.cpp:158-167).
func (s *Server) updateOutdoorPvP(ctx context.Context, diff time.Duration) {
	m := s.outdoorPvP
	if m == nil || len(m.zones) == 0 {
		return
	}
	if m.timer += diff; m.timer <= outdoorPvPUpdateInterval {
		return
	}
	elapsed := uint32(m.timer.Milliseconds())
	m.timer = 0
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, zone := range m.zones {
		points := zone.base().points
		present := make([][]outdoorPvPVisitor, len(points))
		for i, point := range points {
			for _, sess := range sessions {
				if point.base().inRange(sess) && sess.isOutdoorPvPActive() {
					present[i] = append(present[i], outdoorPvPVisitor{sess: sess, team: effectiveTeamFor(sess.player), bots: uint32(s.runtimeNpcBotCountByOwner(sess.playerGUID))})
				}
			}
		}
		m.apply(func() { zone.update(ctx, elapsed, present) })
	}
}

// inRange is IsWithinDistInMap against the capture point's radius.
func (p *capturePoint) inRange(sess *session) bool {
	state := sess.player
	return p.object != nil && state.Map == p.object.Map && state.InstanceID == p.object.InstanceID && sess.currentPlayerPhaseMask()&p.object.PhaseMask != 0 && distance3D(state.X, state.Y, state.Z, p.object.X, p.object.Y, p.object.Z) < float64(p.radius+state.CombatReach)
}

func (p *capturePoint) sliderPercent() uint32 {
	return uint32(math.Ceil(float64((p.value + p.maxValue) / (2 * p.maxValue) * 100)))
}

// playerEnter is OPvPCapturePoint::HandlePlayerEnter (OutdoorPvP.cpp:58-67).
func (p *capturePoint) playerEnter(sess *session) {
	percent := p.sliderPercent()
	p.mgr.queue(func() {
		sess.sendWorldState(p.displayField, 1)
		sess.sendWorldState(p.sliderField, percent)
		sess.sendWorldState(p.neutralField, p.neutralPercent)
	})
	p.active[effectiveTeamFor(sess.player)][sess.playerGUID] = struct{}{}
}

// playerLeave is OPvPCapturePoint::HandlePlayerLeave (OutdoorPvP.cpp:69-74).
func (p *capturePoint) playerLeave(sess *session) {
	if p.object != nil {
		p.mgr.queue(func() { sess.sendWorldState(p.displayField, 0) })
	}
	delete(p.active[effectiveTeamFor(sess.player)], sess.playerGUID)
}

// objectiveComplete is OPvPCapturePoint::SendObjectiveComplete (OutdoorPvP.cpp:437-458).
func (p *capturePoint) objectiveComplete(ctx context.Context, creditEntry uint32) {
	switch p.state {
	case objectiveAlliance:
		p.mgr.each(p.active[0], func(sess *session) { sess.grantKillCreditMonster(ctx, creditEntry, 0) })
	case objectiveHorde:
		p.mgr.each(p.active[1], func(sess *session) { sess.grantKillCreditMonster(ctx, creditEntry, 0) })
	}
}

// update is OPvPCapturePoint::Update (OutdoorPvP.cpp:296-416); it reports a state change, which the caller hands to changeState.
func (p *capturePoint) update(present []outdoorPvPVisitor, diff uint32) bool {
	if p.object == nil {
		return false
	}
	here := make(map[uint64]outdoorPvPVisitor, len(present))
	for _, visitor := range present {
		here[visitor.sess.playerGUID] = visitor
	}
	for team := range p.active {
		for guid := range p.active[team] {
			if _, ok := here[guid]; ok {
				continue
			}
			delete(p.active[team], guid)
			if sess := p.mgr.player(guid); sess != nil {
				p.playerLeave(sess)
			}
		}
	}
	for _, visitor := range present {
		if _, ok := p.active[visitor.team][visitor.sess.playerGUID]; !ok {
			p.playerEnter(visitor.sess)
		}
	}
	change := (float32(len(p.active[0])) - float32(len(p.active[1]))) * float32(diff) / 1000
	if change == 0 {
		return false
	}
	var bots [2]uint32
	for team := range p.active {
		for guid := range p.active[team] {
			bots[team] += here[guid].bots
		}
	}
	change += 0.5 * (float32(bots[0]) - float32(bots[1])) * float32(diff) / 1000
	maxChange, allianceChallenge := p.maxSpeed*float32(diff), change >= 0
	if allianceChallenge {
		if p.state == objectiveAlliance && p.value >= p.maxValue {
			return false
		}
		change = min(change, maxChange)
	} else {
		if p.state == objectiveHorde && p.value <= -p.maxValue {
			return false
		}
		change = max(change, -maxChange)
	}
	oldValue := p.value
	p.oldState = p.state
	p.value += change
	switch {
	case p.value < -p.minValue:
		p.value, p.state = max(p.value, -p.maxValue), objectiveHorde
	case p.value > p.minValue:
		p.value, p.state = min(p.value, p.maxValue), objectiveAlliance
	case oldValue*p.value <= 0:
		p.state = objectiveNeutralHordeChallenge
		if allianceChallenge {
			p.state = objectiveNeutralAllianceChallenge
		}
	case allianceChallenge && (p.oldState == objectiveHorde || p.oldState == objectiveNeutralHordeChallenge):
		p.state = objectiveHordeAllianceChallenge
	case !allianceChallenge && (p.oldState == objectiveAlliance || p.oldState == objectiveNeutralAllianceChallenge):
		p.state = objectiveAllianceHordeChallenge
	}
	if p.value != oldValue {
		percent := p.sliderPercent()
		for _, team := range p.active {
			p.mgr.each(team, func(sess *session) {
				sess.sendWorldState(p.displayField, 1)
				sess.sendWorldState(p.sliderField, percent)
				sess.sendWorldState(p.neutralField, p.neutralPercent)
			})
		}
	}
	return p.oldState != p.state
}

// handleOutdoorPvPKill is OutdoorPvP::HandleKill (OutdoorPvP.cpp:460-489) for a slain player; no zone acts on creature kills.
func (s *Server) handleOutdoorPvPKill(ctx context.Context, killer, victim *session) {
	if killer == nil || killer == victim || killer.player == nil {
		return
	}
	zone := s.outdoorPvP.zoneFor(killer.player.Zone)
	if zone == nil {
		return
	}
	candidates := []*session{killer}
	if group := s.getGroup(killer.groupID); group != nil {
		s.groupsMu.RLock()
		members := append([]groupMember(nil), group.Members...)
		s.groupsMu.RUnlock()
		candidates = candidates[:0]
		target := combatTarget{GUID: victim.playerGUID, Map: victim.player.Map, InstanceID: victim.player.InstanceID, X: victim.player.X, Y: victim.player.Y, Z: victim.player.Z, CombatReach: victim.player.CombatReach}
		for _, member := range members {
			if sess := s.findSessionByGUID(member.GUID); sess != nil && s.atGroupKillRewardDistance(sess, target, false, target.InstanceID) {
				candidates = append(candidates, sess)
			}
		}
	}
	var active []*session
	for _, sess := range candidates {
		if sess.isOutdoorPvPActive() {
			active = append(active, sess)
		}
	}
	s.outdoorPvP.apply(func() {
		for _, sess := range active {
			if zone.base().insideObjective(sess) {
				zone.playerKill(ctx, sess, victim)
			}
		}
	})
}

// outdoorPvPAreaTrigger is the GetOutdoorPvP()->HandleAreaTrigger arm of MiscHandler.cpp:701-703.
func (s *session) outdoorPvPAreaTrigger(ctx context.Context, triggerID uint32) (handled bool) {
	if zone := s.server.outdoorPvP.zoneFor(s.player.Zone); zone != nil {
		s.server.outdoorPvP.apply(func() { handled = zone.areaTrigger(ctx, s, triggerID) })
	}
	return handled
}

// outdoorPvPDropFlag is OutdoorPvPMgr::HandleDropFlag, reached from the flag-aura removal arm of HandleAuraModEffectImmunity (SpellAuraEffects.cpp:3130-3139).
func (s *session) outdoorPvPDropFlag(ctx context.Context, spellID uint32) {
	m := s.server.outdoorPvP
	if m == nil || s.player == nil || s.bgData.InstanceID != 0 {
		return
	}
	m.apply(func() {
		for _, zone := range m.zones {
			if zone.dropFlag(ctx, s, spellID) {
				return
			}
		}
	})
}

// outdoorPvPCustomSpell is OutdoorPvPMgr::HandleCustomSpell (OutdoorPvPMgr.cpp:169-178).
func (s *session) outdoorPvPCustomSpell(ctx context.Context, spellID uint32, object *dynamicGameObjectState) (handled bool) {
	m := s.server.outdoorPvP
	if m == nil {
		return false
	}
	active := s.isOutdoorPvPActive()
	m.apply(func() {
		handled = slices.ContainsFunc(m.zones, func(zone outdoorPvPZone) bool { return zone.customSpell(ctx, s, spellID, object, active) })
	})
	return handled
}

// outdoorPvPAny runs hook over the zones until one takes it.
func (s *session) outdoorPvPAny(hook func(outdoorPvPZone) bool) (handled bool) {
	m := s.server.outdoorPvP
	if m == nil || s.player == nil {
		return false
	}
	m.apply(func() { handled = slices.ContainsFunc(m.zones, hook) })
	return handled
}

// outdoorPvPOpenObject, outdoorPvPCanTalkTo and outdoorPvPGossipOption are OutdoorPvPMgr::HandleOpenGo, CanTalkTo and HandleGossipOption (OutdoorPvPMgr.cpp:180-215).
func (s *session) outdoorPvPOpenObject(ctx context.Context, guid uint64) bool {
	return s.outdoorPvPAny(func(zone outdoorPvPZone) bool { return zone.openObject(ctx, s, guid) })
}

func (s *session) outdoorPvPCanTalkTo(creatureGUID uint64) bool {
	return s.outdoorPvPAny(func(zone outdoorPvPZone) bool { return zone.canTalkTo(s, creatureGUID) })
}

func (s *session) outdoorPvPGossipOption(ctx context.Context, creatureGUID uint64) {
	s.outdoorPvPAny(func(zone outdoorPvPZone) bool { return zone.gossipOption(ctx, s, creatureGUID) })
}

// outdoorPvPWorldStates is the FillInitialWorldStates leg of Player::SendInitWorldStates; nil keeps the zone's default block.
func (s *Server) outdoorPvPWorldStates(zoneID uint32) [][2]int32 {
	zone := s.outdoorPvP.zoneFor(zoneID)
	if zone == nil || zone.base().zoneIDs[0] != zoneID {
		return nil
	}
	s.outdoorPvP.mu.Lock()
	defer s.outdoorPvP.mu.Unlock()
	return zone.worldStates()
}
