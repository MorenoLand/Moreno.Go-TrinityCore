package world

import (
	"context"
	"math"
	"sync"
	"time"
)

// wgTeamFactions is WintergraspFaction (BattlefieldWG.cpp:65).
var wgTeamFactions = [3]uint32{1732, 1735, 35}

// wgTowerIDs maps a tower building to its tower id (BattlefieldWG.cpp:1558-1581).
var wgTowerIDs = map[uint32]uint8{
	WGGameObjectKeepTower1: WGTowerKeepNW, WGGameObjectKeepTower2: WGTowerKeepSW, WGGameObjectKeepTower3: WGTowerKeepSE, WGGameObjectKeepTower4: WGTowerKeepNE,
	WGGameObjectTowerShadowsight: WGTowerShadowsight, WGGameObjectTowerWintersEdge: WGTowerWintersEdge, WGGameObjectTowerFlamewatch: WGTowerFlamewatch,
}

// wgTowerTexts holds the damaged and destroyed warnings of each tower id (TowerData, BattlefieldWG.cpp:150-159).
var wgTowerTexts = [WGMaxTowers][2]uint8{{7, 8}, {35, 36}, {9, 10}, {33, 34}, {5, 6}, {1, 2}, {3, 4}}

// wgNPCRespawnSeconds is the default Creature::m_respawnDelay (Creature.cpp:257).
const wgNPCRespawnSeconds uint32 = 300

// wgNPC is a battlefield creature; while hidden (Battlefield::HideNpc) it has no live spawn.
type wgNPC struct {
	mu      sync.Mutex
	entry   uint32
	pos     [4]float32
	faction uint32
	guid    uint64
	shown   bool
	diedAt  time.Time
}

// wgBuilding is BfWGGameObjectBuilding; its table row shares its index in wgBuildingSpawns.
type wgBuilding struct {
	guid       uint64
	team       uint32
	state      uint8
	tower      int
	objects    [2][]uint64
	guards     [2][]*wgNPC
	cannons    []*wgNPC
	topCannons []*wgNPC
}

// wgCapturePoint is WintergraspCapturePoint.
type wgCapturePoint struct {
	*capturePoint
	team     uint32
	workshop uint8
}

func (b *wgBuilding) texts() (texts [2]uint8, ok bool) {
	if b.tower < 0 {
		return texts, false
	}
	return wgTowerTexts[b.tower], true
}

// allCannons lists the bottom cannons, then the top ones.
func (b *wgBuilding) allCannons() []*wgNPC {
	return append(append([]*wgNPC(nil), b.cannons...), b.topCannons...)
}

// buildingTeam is the _teamControl choice of BfWGGameObjectBuilding::Init and Rebuild: southern towers belong to the attacker.
func (wg *wgBattlegroundState) buildingTeam(i int) uint32 {
	if wgBuildingSpawns[i].kind == wgKindTower {
		return wg.AttackerTeam()
	}
	return wg.DefenderTeam
}

// initWGBuildings is the state leg of BfWGGameObjectBuilding::Init (BattlefieldWG.cpp:1510-1554).
func (s *Server) initWGBuildings(wg *wgBattlegroundState) {
	for i := range wg.Buildings {
		b := &wg.Buildings[i]
		b.team, b.state, b.tower = wg.buildingTeam(i), uint8(s.getWorldState(wgBuildingSpawns[i].worldState)), -1
		if tower, ok := wgTowerIDs[wgBuildingSpawns[i].entry]; ok {
			b.tower = int(tower)
		}
	}
}

// setupWGObjects is the spawning leg of BattlefieldWG::SetupBattlefield (BattlefieldWG.cpp:502-545). It runs before the first tick.
func (s *Server) setupWGObjects(ctx context.Context) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	wg := s.getOrCreateWGState()
	wg.captures = &outdoorPvPManager{server: s}
	attacker, defender := wg.AttackerTeam(), wg.DefenderTeam
	npc := func(entry uint32, pos [4]float32) *wgNPC {
		n := &wgNPC{entry: entry, pos: pos}
		wg.npcs = append(wg.npcs, n)
		return n
	}
	for _, pos := range wgWallCannons {
		wg.wallCannons = append(wg.wallCannons, npc(WGCreatureTowerCannon, pos))
	}
	for i := range wg.Buildings {
		b, spawn := &wg.Buildings[i], &wgBuildingSpawns[i]
		if b.guid = s.spawnWGObject(ctx, spawn.entry, spawn.pos, spawn.rot); b.guid == 0 {
			continue
		}
		switch b.state {
		case WGBuildingStateNeutralIntact, WGBuildingStateHordeIntact, WGBuildingStateAllianceIntact:
			s.setDestructibleBuildingState(ctx, WGMapID, 0, b.guid, goDestructibleRebuilding, true, 0)
		case WGBuildingStateNeutralDamaged, WGBuildingStateHordeDamaged, WGBuildingStateAllianceDamaged:
			s.setDestructibleBuildingState(ctx, WGMapID, 0, b.guid, goDestructibleDamaged, false, 0)
		case WGBuildingStateNeutralDestroyed, WGBuildingStateHordeDestroyed, WGBuildingStateAllianceDestroyed:
			s.setDestructibleBuildingState(ctx, WGMapID, 0, b.guid, goDestructibleDestroyed, false, 0)
		}
		if spawn.entry == WGGameObjectVaultGate {
			wg.collisionWall = s.nearestWGSpawn(ctx, WGGameObjectKeepCollisionWall, spawn.pos, 50)
			if !wg.Enabled {
				s.setDestructibleBuildingState(ctx, WGMapID, 0, b.guid, goDestructibleDestroyed, false, 0)
			}
		}
		if b.tower < 0 {
			continue
		}
		if b.tower >= int(WGTowerShadowsight) {
			south := b.tower - int(WGTowerShadowsight)
			for _, object := range wgTowerObjects[south] {
				b.objects[WGTeamHorde] = append(b.objects[WGTeamHorde], s.spawnWGObject(ctx, object.horde, object.pos, object.rot))
				b.objects[WGTeamAlliance] = append(b.objects[WGTeamAlliance], s.spawnWGObject(ctx, object.alliance, object.pos, object.rot))
			}
			for _, guard := range wgTowerGuards[south] {
				b.guards[WGTeamHorde] = append(b.guards[WGTeamHorde], npc(guard.horde, guard.pos))
				b.guards[WGTeamAlliance] = append(b.guards[WGTeamAlliance], npc(guard.alliance, guard.pos))
			}
		}
		for _, pos := range wgTowerCannons[b.tower][0] {
			b.cannons = append(b.cannons, npc(WGCreatureTowerCannon, pos))
		}
		for _, pos := range wgTowerCannons[b.tower][1] {
			b.topCannons = append(b.topCannons, npc(WGCreatureTowerCannon, pos))
		}
		s.updateWGTowerSide(ctx, b, attacker, defender)
	}
	for _, portal := range wgDefenderPortals {
		wg.portals[WGTeamAlliance] = append(wg.portals[WGTeamAlliance], s.spawnWGObject(ctx, portal.alliance, portal.pos, portal.rot))
		wg.portals[WGTeamHorde] = append(wg.portals[WGTeamHorde], s.spawnWGObject(ctx, portal.horde, portal.pos, portal.rot))
	}
	s.updateWGPortals(wg, defender)
	// BattlefieldWG::OnGameObjectCreate (BattlefieldWG.cpp:926-960).
	for i := range wg.Workshops {
		ws := &wg.Workshops[i]
		if ws.BannerEntry == 0 {
			continue
		}
		object := s.materializeStaticGameObjectState(WGMapID, 0, s.nearestWGSpawn(ctx, ws.BannerEntry, [4]float32{}, 0))
		if object == nil {
			continue
		}
		point := &wgCapturePoint{capturePoint: wg.captures.bindCapturePoint(ctx, object), team: attacker, workshop: ws.ID}
		if point.value, point.state = -point.maxValue, objectiveHorde; attacker == WGTeamAlliance {
			point.value, point.state = point.maxValue, objectiveAlliance
		}
		wg.points = append(wg.points, point)
	}
}

// nearestWGSpawn finds the spawn of a gameobject entry closest to pos; radius 0 searches the whole map.
func (s *Server) nearestWGSpawn(ctx context.Context, entry uint32, pos [4]float32, radius float64) uint64 {
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT guid, position_x, position_y, position_z FROM gameobject WHERE id = ? AND map = ?", entry, WGMapID)
	if err != nil {
		return 0
	}
	defer rows.Close()
	best, bestDist := uint64(0), math.Inf(1)
	for rows.Next() {
		var spawnID int64
		var x, y, z float32
		if rows.Scan(&spawnID, &x, &y, &z) != nil {
			continue
		}
		if dist := distance3D(x, y, z, pos[0], pos[1], pos[2]); dist < bestDist && (radius == 0 || dist <= radius) {
			best, bestDist = gameObjectGUID(uint32(spawnID), entry), dist
		}
	}
	return best
}

// spawnWGObject is Battlefield::SpawnGameObject (Battlefield.cpp:809-833).
func (s *Server) spawnWGObject(ctx context.Context, entry uint32, pos, rot [4]float32) uint64 {
	object := s.getOrCreateWGState().captures.newObject(ctx, outdoorObject{entry: entry, mapID: WGMapID, x: pos[0], y: pos[1], z: pos[2], o: pos[3], rotation: rot})
	if object == nil {
		if s.Logger != nil {
			s.Logger.Error("battlefield gameobject template not found", "entry", entry)
		}
		return 0
	}
	object.AnimProgress, object.Active, object.FarVisible = 255, true, true
	s.spawnDynamicGameObject(object)
	return object.GUID
}

// showWGObjects is SetRespawnTime with RESPAWN_IMMEDIATELY or RESPAWN_ONE_DAY on battlefield gameobjects.
func (s *Server) showWGObjects(guids []uint64, shown bool) {
	for _, guid := range guids {
		if guid == 0 || s.isGameObjectHiddenInInstance(WGMapID, 0, guid) != shown {
			continue
		}
		s.setGameObjectHidden(guid, !shown)
		if !shown {
			s.broadcastDestroyObjectInstanceWide(WGMapID, 0, guid)
			continue
		}
		s.objectsMu.RLock()
		var object dynamicGameObjectState
		live := s.gameObjectStateLocked(WGMapID, 0, guid)
		if live != nil {
			object = *live
		}
		s.objectsMu.RUnlock()
		if live != nil {
			s.broadcastGameObjectCreateForState(&object)
		}
	}
}

func (s *Server) updateWGPortals(wg *wgBattlegroundState, defender uint32) {
	s.showWGObjects(wg.portals[1-defender], false)
	s.showWGObjects(wg.portals[defender], true)
}

// setWGObjectFaction is GameObject::SetFaction.
func (s *Server) setWGObjectFaction(guid uint64, faction uint32) {
	s.objectsMu.Lock()
	object := s.gameObjectStateLocked(WGMapID, 0, guid)
	if object != nil {
		object.Faction = faction
	}
	s.objectsMu.Unlock()
	if object != nil {
		s.broadcastGameObjectValuesUpdateInInstance(WGMapID, 0, guid, map[int]uint32{gameObjectFaction: faction})
	}
}

// showWGNPC is Battlefield::ShowNpc (Battlefield.cpp:486-502) for an aggressive creature; faction 0 keeps the template one.
func (s *Server) showWGNPC(ctx context.Context, npc *wgNPC, faction uint32) {
	npc.mu.Lock()
	npc.shown, npc.faction, npc.diedAt = true, faction, time.Time{}
	guid := npc.guid
	npc.mu.Unlock()
	if motion := s.findCreatureMotion(WGMapID, 0, guid); guid != 0 && motion != nil {
		s.motionMu.Lock()
		alive := motion.Health > 0
		if alive && faction != 0 {
			motion.Faction, motion.FactionKnown = faction, true
		}
		s.motionMu.Unlock()
		if alive {
			if faction != 0 {
				s.broadcastCreatureValuesUpdateInInstance(WGMapID, 0, guid, map[int]uint32{unitFieldFaction: faction})
			}
			return
		}
		s.despawnCreatureMotion(ctx, WGMapID, 0, guid)
	}
	motion := s.summonTempCreature(ctx, tempSummonOrigin{Map: WGMapID, Phase: 1, HasPhase: true, InitStats: func(m *creatureMotion) {
		s.motionMu.Lock()
		defer s.motionMu.Unlock()
		m.FarVisible = true
		if faction != 0 {
			m.Faction, m.FactionKnown = faction, true
		}
	}}, npc.entry, npc.pos[0], npc.pos[1], npc.pos[2], npc.pos[3], uint8(tempSummonCorpseTimedDespawn), s.creatureCorpseDelaySeconds(ctx, npc.entry)*1000)
	if motion == nil {
		if s.Logger != nil {
			s.Logger.Error("could not spawn a battlefield creature", "entry", npc.entry)
		}
		return
	}
	npc.mu.Lock()
	shown := npc.shown && npc.guid == guid
	if shown {
		npc.guid = motion.GUID
	}
	npc.mu.Unlock()
	if !shown {
		s.despawnCreatureMotion(ctx, WGMapID, 0, motion.GUID)
	}
}

// hideWGNPC is Battlefield::HideNpc (Battlefield.cpp:476-484).
func (s *Server) hideWGNPC(ctx context.Context, npc *wgNPC) {
	npc.mu.Lock()
	guid := npc.guid
	npc.shown, npc.guid = false, 0
	npc.mu.Unlock()
	if guid != 0 {
		s.despawnCreatureMotion(ctx, WGMapID, 0, guid)
	}
}

// respawnWGNPCs brings slain battlefield creatures back after their corpse and respawn delays.
func (s *Server) respawnWGNPCs(ctx context.Context, wg *wgBattlegroundState) {
	now := time.Now()
	for _, npc := range wg.npcs {
		npc.mu.Lock()
		shown, guid, faction, diedAt := npc.shown, npc.guid, npc.faction, npc.diedAt
		npc.mu.Unlock()
		if !shown || guid == 0 {
			continue
		}
		alive := false
		if motion := s.findCreatureMotion(WGMapID, 0, guid); motion != nil {
			s.motionMu.Lock()
			alive = motion.Health > 0
			s.motionMu.Unlock()
		}
		switch {
		case alive:
		case diedAt.IsZero():
			npc.mu.Lock()
			npc.diedAt = now
			npc.mu.Unlock()
		case now.Sub(diedAt) >= time.Duration(wgNPCRespawnSeconds+s.creatureCorpseDelaySeconds(ctx, npc.entry))*time.Second:
			s.showWGNPC(ctx, npc, faction)
		}
	}
}

// updateWGTowerSide is BfWGGameObjectBuilding::UpdateCreatureAndGo (BattlefieldWG.cpp:1660-1688): a southern tower carries the attacker's guards and banners.
func (s *Server) updateWGTowerSide(ctx context.Context, b *wgBuilding, attacker, defender uint32) {
	for _, npc := range b.guards[defender] {
		s.hideWGNPC(ctx, npc)
	}
	for _, npc := range b.guards[attacker] {
		s.showWGNPC(ctx, npc, 0)
	}
	s.showWGObjects(b.objects[defender], false)
	s.showWGObjects(b.objects[attacker], true)
}

// raiseWGObjects is the object leg of BattlefieldWG::OnBattleStart (BattlefieldWG.cpp:567-601).
func (s *Server) raiseWGObjects(ctx context.Context, wg *wgBattlegroundState, attacker, defender uint32) {
	if wg.captures == nil {
		return
	}
	if relic := s.spawnWGObject(ctx, WGGameObjectTitanRelic, wgRelicPosition, wgRelicRotation); relic != 0 {
		s.setWGObjectFaction(relic, wgTeamFactions[attacker])
		s.applyGameObjectFlag(WGMapID, 0, relic, goFlagInUse|goFlagNotSelectable, true)
		wg.mu.Lock()
		wg.relicGUID = relic
		wg.mu.Unlock()
	}
	for _, cannon := range wg.wallCannons {
		s.showWGNPC(ctx, cannon, wgTeamFactions[defender])
	}
	for i := range wg.Buildings {
		b := &wg.Buildings[i]
		if b.guid != 0 {
			s.setDestructibleBuildingState(ctx, WGMapID, 0, b.guid, goDestructibleRebuilding, true, 0)
			if wgBuildingSpawns[i].entry == WGGameObjectVaultGate && wg.collisionWall != 0 {
				s.setGameObjectStateInInstance(WGMapID, 0, wg.collisionWall, GameObjectStateActive)
			}
			s.updateWGTowerSide(ctx, b, attacker, defender)
			s.setWGObjectFaction(b.guid, wgTeamFactions[b.team])
		}
		faction := wgTeamFactions[defender]
		if wgBuildingSpawns[i].kind == wgKindTower {
			faction = wgTeamFactions[attacker]
		}
		for _, cannon := range b.allCannons() {
			s.showWGNPC(ctx, cannon, faction)
		}
	}
}

// lowerWGObjects is the object leg of BattlefieldWG::OnBattleEnd (BattlefieldWG.cpp:653-706); defender is the winner.
func (s *Server) lowerWGObjects(ctx context.Context, wg *wgBattlegroundState, relic uint64, defender uint32) {
	if wg.captures == nil {
		return
	}
	if relic != 0 {
		s.despawnDynamicGameObjectInInstance(WGMapID, 0, relic)
	}
	if wg.collisionWall != 0 {
		s.setGameObjectStateInInstance(WGMapID, 0, wg.collisionWall, GameObjectStateReady)
	}
	for _, cannon := range wg.wallCannons {
		s.hideWGNPC(ctx, cannon)
	}
	s.updateWGPortals(wg, defender)
}

// wgProcessEvent is BattlefieldWG::ProcessEvent (BattlefieldWG.cpp:1247-1281).
func (s *Server) wgProcessEvent(ctx context.Context, guid uint64, eventID uint32) {
	wg := s.getOrCreateWGState()
	entry := uint32(guid>>24) & 0xFFFFFF
	tpl, building := s.destructibleBuildingTemplate(ctx, entry)
	wg.mu.Lock()
	if !wg.IsActive {
		wg.mu.Unlock()
		return
	}
	if entry == WGGameObjectTitanRelic {
		breached := wg.RelicInteractible
		wg.mu.Unlock()
		if breached {
			s.EndWGBattle(false)
		}
		return
	}
	defer wg.mu.Unlock()
	if !building {
		return
	}
	for i := range wg.Buildings {
		if b := &wg.Buildings[i]; b.guid == guid {
			switch eventID {
			case tpl.DamagedEvent:
				s.damageWGBuilding(ctx, wg, i)
			case tpl.DestroyedEvent:
				s.destroyWGBuilding(ctx, wg, i)
			}
			return
		}
	}
}

// damageWGBuilding is BfWGGameObjectBuilding::Damaged (BattlefieldWG.cpp:1453-1475). Caller holds wg.mu.
func (s *Server) damageWGBuilding(ctx context.Context, wg *wgBattlegroundState, i int) {
	b := &wg.Buildings[i]
	b.state = WGBuildingStateAllianceDamaged - uint8(b.team*3)
	s.updateWGWorldState(wgBuildingSpawns[i].worldState, uint32(b.state))
	texts, tower := b.texts()
	wg.mu.later(func() {
		if tower {
			s.sendWGWarning(ctx, texts[0])
		}
		for _, cannon := range b.topCannons {
			s.hideWGNPC(ctx, cannon)
		}
	})
}

// destroyWGBuilding is BfWGGameObjectBuilding::Destroyed (BattlefieldWG.cpp:1477-1509). Caller holds wg.mu.
func (s *Server) destroyWGBuilding(ctx context.Context, wg *wgBattlegroundState, i int) {
	b, spawn := &wg.Buildings[i], &wgBuildingSpawns[i]
	b.state = WGBuildingStateAllianceDestroyed - uint8(b.team*3)
	s.updateWGWorldState(spawn.worldState, uint32(b.state))
	if texts, tower := b.texts(); tower {
		wg.mu.later(func() { s.sendWGWarning(ctx, texts[1]) })
	}
	switch spawn.kind {
	case wgKindTower, wgKindKeepTower:
		s.countDestroyedWGTower(ctx, wg, b.team)
	case wgKindLastDoor:
		wg.RelicInteractible = true
		relic := wg.relicGUID
		wg.mu.later(func() {
			if wg.collisionWall != 0 {
				s.setGameObjectStateInInstance(WGMapID, 0, wg.collisionWall, GameObjectStateActive)
			}
			if relic != 0 {
				s.applyGameObjectFlag(WGMapID, 0, relic, goFlagInUse|goFlagNotSelectable, false)
			} else if s.Logger != nil {
				s.Logger.Error("battlefield relic not found")
			}
		})
	}
	// BattlefieldWG::BrokenWallOrTower (BattlefieldWG.cpp:1189-1201).
	if b.team != wg.DefenderTeam {
		return
	}
	attackers := s.wgSessions(wgTeamRoster(wg.PlayersInWar, wg.AttackerTeam()))
	wg.mu.later(func() {
		for _, sess := range attackers {
			if sess.player.Map == WGMapID && pointDistance(math.Hypot(float64(sess.player.X-spawn.pos[0]), float64(sess.player.Y-spawn.pos[1])), float64(sess.player.CombatReach)) < 50 {
				sess.creditQuestMonsterCredit(ctx, WGQuestCreditDefendSiege, 0)
			}
		}
	})
}

// countDestroyedWGTower is BattlefieldWG::UpdatedDestroyedTowerCount (BattlefieldWG.cpp:1204-1245). Caller holds wg.mu.
func (s *Server) countDestroyedWGTower(ctx context.Context, wg *wgBattlegroundState, team uint32) {
	if team != wg.AttackerTeam() {
		return
	}
	wg.BrokenSouthTowers++
	attackers, defenders := s.wgSessions(wgTeamRoster(wg.PlayersInWar, team)), s.wgSessions(wgTeamRoster(wg.PlayersInWar, wg.DefenderTeam))
	wg.mu.later(func() {
		for _, sess := range attackers {
			s.setWGTowerControlStacks(sess, wgTowerControlStacks(sess)-1)
		}
		for _, sess := range defenders {
			s.setWGTowerControlStacks(sess, wgTowerControlStacks(sess)+1)
			sess.creditQuestMonsterCredit(ctx, WGQuestCreditTowersDestroyed, 0)
			sess.completeAchievement(WGAchievementTowerDestroy)
		}
	})
	if wg.BrokenSouthTowers == 3 {
		wg.Timer = max(wg.Timer-WGSouthTowerTimePenalty, 0)
		wg.EndTime = time.Now().Add(wg.Timer)
		wg.mu.later(s.broadcastWGInitWorldStates)
	}
}

// giveWGWorkshop is WintergraspWorkshop::GiveControlTo (BattlefieldWG.cpp:1778-1828). Caller holds wg.mu.
func (s *Server) giveWGWorkshop(ctx context.Context, wg *wgBattlegroundState, id uint8, team uint32, init bool) {
	ws := &wg.Workshops[id]
	warn := func(group uint8) { wg.mu.later(func() { s.sendWGWarning(ctx, group) }) }
	if team == WGTeamNeutral {
		if ws.TeamControl == WGTeamAlliance {
			warn(ws.HordeAttackText)
		} else {
			warn(ws.AllianceAttackText)
		}
	} else {
		ws.State = WGBuildingStateAllianceIntact - uint8(team*3)
		s.updateWGWorldState(ws.WorldState, uint32(ws.State))
		if !init && team == WGTeamAlliance {
			warn(ws.AllianceCaptureText)
		} else if !init {
			warn(ws.HordeCaptureText)
		}
		if id < WGWorkshopKeepWest {
			s.giveWGGraveyard(wg, id, team)
		}
		ws.TeamControl = team
	}
	if !init {
		s.updateWGCounterVehicle(wg, false)
	}
}

// giveWGGraveyard is BfGraveyard::GiveControlTo (Battlefield.cpp:738-743). Caller holds wg.mu.
func (s *Server) giveWGGraveyard(wg *wgBattlegroundState, gy uint8, team uint32) {
	wg.Graveyards[gy].TeamControl = team
	if queued := wg.queuedDeadAtGraveyard(gy); len(queued) != 0 {
		wg.mu.later(func() { s.relocateWGDeadPlayers(queued) })
	}
}

// updateWGCounterVehicle is BattlefieldWG::UpdateCounterVehicle and UpdateVehicleCountWG (BattlefieldWG.cpp:630-650, 1292-1299). Caller holds wg.mu.
func (s *Server) updateWGCounterVehicle(wg *wgBattlegroundState, init bool) {
	if init {
		wg.VehiclesAlliance, wg.VehiclesHorde = 0, 0
	}
	wg.updateVehicleLimits()
	s.updateWGWorldState(WGWorldStateVehicleH, wg.VehiclesHorde)
	s.updateWGWorldState(WGWorldStateMaxVehicleH, wg.MaxVehiclesHorde)
	s.updateWGWorldState(WGWorldStateVehicleA, wg.VehiclesAlliance)
	s.updateWGWorldState(WGWorldStateMaxVehicleA, wg.MaxVehiclesAlliance)
}

// updateWGCapturePoints is the capture point leg of Battlefield::Update (Battlefield.cpp:187-189). Call without wg.mu.
func (s *Server) updateWGCapturePoints(ctx context.Context, wg *wgBattlegroundState, delta time.Duration) {
	if len(wg.points) == 0 {
		return
	}
	s.sessionsMu.RLock()
	var sessions []*session
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Map == WGMapID {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, point := range wg.points {
		var present []outdoorPvPVisitor
		for _, sess := range sessions {
			if point.inRange(sess) && sess.isOutdoorPvPActive() {
				present = append(present, outdoorPvPVisitor{sess: sess, team: effectiveTeamFor(sess.player)})
			}
		}
		wg.captures.apply(func() {
			if !point.update(present, uint32(delta/time.Millisecond)) {
				return
			}
			team := WGTeamNeutral
			switch point.state {
			case objectiveAlliance:
				team = WGTeamAlliance
			case objectiveHorde:
				team = WGTeamHorde
			}
			if team == point.team {
				return
			}
			point.team = team
			wg.captures.queue(func() {
				wg.mu.Lock()
				defer wg.mu.Unlock()
				s.giveWGWorkshop(ctx, wg, point.workshop, team, false)
			})
		})
	}
}

// leaveWGCapturePoints is the capture point leg of Battlefield::HandlePlayerLeaveZone (Battlefield.cpp:123-124).
func (s *Server) leaveWGCapturePoints(wg *wgBattlegroundState, sess *session) {
	if wg.captures == nil {
		return
	}
	wg.captures.apply(func() {
		for _, point := range wg.points {
			point.playerLeave(sess)
		}
	})
}

// objectWorldStates lists the building and workshop states in spawn order. Caller holds wg.mu.
func (wg *wgBattlegroundState) objectWorldStates() [][2]int32 {
	states := make([][2]int32, 0, len(wg.Buildings)+len(wgWorkshopOrder))
	for i := range wg.Buildings {
		states = append(states, [2]int32{int32(wgBuildingSpawns[i].worldState), int32(wg.Buildings[i].state)})
	}
	for _, id := range wgWorkshopOrder {
		states = append(states, [2]int32{int32(wg.Workshops[id].WorldState), int32(wg.Workshops[id].State)})
	}
	return states
}
