package world

import (
	"context"
	"math"
	"time"
)

const (
	trapCell              float32 = 64
	trapReachMargin       float32 = 5
	trapBombArming                = 10 * time.Second
	trapDefaultRearm              = 4 * time.Second
	creatureTypeCompanion         = 12 // CREATURE_TYPE_NON_COMBAT_PET
	trapKindReusable      uint32  = 0
	trapKindSingleUse     uint32  = 1
	trapKindBomb          uint32  = 2
)

// castOrigin is a cast whose C++ m_caster is a gameobject while its original caster is the session player.
type castOrigin struct {
	GUID       uint64
	X, Y, Z, O float32
}

type castOriginKey struct{}

func castOriginFrom(ctx context.Context) *castOrigin {
	if ctx == nil {
		return nil
	}
	origin, _ := ctx.Value(castOriginKey{}).(*castOrigin)
	return origin
}

// castPosition is m_caster's position: the casting object's when there is one, else the player's.
func (s *session) castPosition(ctx context.Context) (x, y, z, o float32) {
	if origin := castOriginFrom(ctx); origin != nil {
		return origin.X, origin.Y, origin.Z, origin.O
	}
	return s.player.X, s.player.Y, s.player.Z, s.player.Orientation
}

// castUnitGUID is m_caster's GUID on the wire.
func (s *session) castUnitGUID(ctx context.Context) uint64 {
	if origin := castOriginFrom(ctx); origin != nil {
		return origin.GUID
	}
	return s.playerGUID
}

type trapTemplate struct {
	level, spell, kind uint32
	radius             float32 // 0 = nothing sets it off by coming near
	rearm, startDelay  time.Duration
	buff               bool // a battleground buff: no diameter and a 3 second cooldown
}

// trapTemplateFrom reads the GAMEOBJECT_TYPE_TRAP data and the activation radius of GameObject::Update (GameObject.cpp:651-663).
func trapTemplateFrom(data [24]uint32) trapTemplate {
	tpl := trapTemplate{level: data[1], spell: data[3], kind: data[4], radius: float32(data[2]) / 2, rearm: trapDefaultRearm, startDelay: time.Duration(data[7]) * time.Second}
	if data[5] != 0 {
		tpl.rearm = time.Duration(data[5]) * time.Second
	}
	if data[2] == 0 && data[5] == 3 {
		tpl.radius, tpl.buff = 3, true
	}
	return tpl
}

// linkedTrapEntry is GameObjectTemplate::GetLinkedGameObjectEntry (GameObjectData.h:523-533).
func linkedTrapEntry(goType uint8, data [24]uint32) uint32 {
	switch goType {
	case GameObjectTypeButton:
		return data[3]
	case GameObjectTypeChest:
		return data[7]
	case GameObjectTypeSpellFocus:
		return data[2]
	case GameObjectTypeGoober:
		return data[12]
	}
	return 0
}

// staticTrap is a trap of a database spawn: the spawn itself, or the linked trap created with it when linked is set.
type staticTrap struct {
	guid       uint64
	entry      uint32
	linked     bool
	x, y, z, o float32
	phase      uint32
	events     []int64
	tpl        trapTemplate
}

type trapCellKey struct {
	mapID  uint32
	cx, cy int32
}

type linkedTrapKey struct {
	instanceID uint32
	trap       *staticTrap
}

// trapField holds the database traps by grid cell and is used only by the world tick.
type trapField struct {
	loaded    bool
	cells     map[trapCellKey][]*staticTrap
	readyAt   map[linkedTrapKey]time.Time
	templates map[uint32]trapTemplate
}

func trapCellCoord(v float32) int32 { return int32(math.Floor(float64(v / trapCell))) }

func (s *Server) loadStaticTraps(ctx context.Context) {
	f := &s.traps
	f.loaded, f.cells, f.readyAt, f.templates = true, map[trapCellKey][]*staticTrap{}, map[linkedTrapKey]time.Time{}, map[uint32]trapTemplate{}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	events := map[uint32][]int64{}
	if rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT guid, eventEntry FROM game_event_gameobject"); err == nil {
		for rows.Next() {
			var guid, event int64
			if rows.Scan(&guid, &event) == nil {
				events[uint32(guid)] = append(events[uint32(guid)], event)
			}
		}
		rows.Close()
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT g.guid, g.id, g.map, g.position_x, g.position_y, g.position_z, g.orientation, COALESCE(g.phaseMask, 0), t.type, tr.entry,
		COALESCE(tr.Data1, 0), COALESCE(tr.Data2, 0), COALESCE(tr.Data3, 0), COALESCE(tr.Data4, 0), COALESCE(tr.Data5, 0), COALESCE(tr.Data7, 0)
		FROM gameobject AS g JOIN gameobject_template AS t ON t.entry = g.id
		JOIN gameobject_template AS tr ON tr.type = 6 AND tr.entry = CASE t.type WHEN 6 THEN t.entry WHEN 1 THEN t.Data3 WHEN 3 THEN t.Data7 WHEN 8 THEN t.Data2 WHEN 10 THEN t.Data12 ELSE 0 END
		WHERE (g.spawnMask = 0 OR (g.spawnMask & 1) <> 0) AND (tr.Data2 > 0 OR tr.Data5 = 3 OR tr.Data4 = 2)`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var low, id, mapID, phase, goType, entry int64
		var x, y, z, o float64
		var data [24]uint32
		if rows.Scan(&low, &id, &mapID, &x, &y, &z, &o, &phase, &goType, &entry, &data[1], &data[2], &data[3], &data[4], &data[5], &data[7]) != nil {
			continue
		}
		trap := &staticTrap{guid: gameObjectGUID(uint32(low), uint32(id)), entry: uint32(entry), linked: goType != int64(GameObjectTypeTrap), x: float32(x), y: float32(y), z: float32(z), o: float32(o), phase: uint32(phase), events: events[uint32(low)], tpl: trapTemplateFrom(data)}
		reach := trap.tpl.radius + trapReachMargin
		if trap.tpl.kind == trapKindBomb {
			reach = float32(s.gridActivationRange(uint32(mapID)))
		}
		for cx := trapCellCoord(trap.x - reach); cx <= trapCellCoord(trap.x+reach); cx++ {
			for cy := trapCellCoord(trap.y - reach); cy <= trapCellCoord(trap.y+reach); cy++ {
				key := trapCellKey{uint32(mapID), cx, cy}
				f.cells[key] = append(f.cells[key], trap)
			}
		}
	}
}

func (s *Server) trapTemplate(ctx context.Context, entry uint32) trapTemplate {
	tpl, ok := s.traps.templates[entry]
	if !ok {
		tpl = trapTemplateFrom(s.loadGameObjectTemplateData(ctx, entry))
		s.traps.templates[entry] = tpl
	}
	return tpl
}

// eventsSpawn reports whether a spawn tagged with these game events is in the world.
func eventsSpawn(events []int64, active func() map[int64]bool) bool {
	if len(events) == 0 {
		return true
	}
	for _, event := range events {
		if event == 0 || (event > 0 && active()[event]) || (event < 0 && !active()[-event]) {
			return true
		}
	}
	return false
}

func phasesMeet(a, b uint32) bool { return max(a, 1)&max(b, 1) != 0 }

// updateGameObjectTraps is the trap part of GameObject::Update (GameObject.cpp:456-769): arming, the search for whoever sets it off, the cast, the cooldown and the removal of single-use traps.
func (s *Server) updateGameObjectTraps(ctx context.Context, now time.Time) {
	if s == nil {
		return
	}
	if !s.traps.loaded {
		s.loadStaticTraps(ctx)
	}
	var players []*session
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil {
			players = append(players, sess)
		}
	}
	s.sessionsMu.RUnlock()
	var activeSet map[int64]bool
	active := func() map[int64]bool {
		if activeSet == nil {
			activeSet = map[int64]bool{}
			for _, event := range s.activeEventList(ctx) {
				activeSet[event] = true
			}
		}
		return activeSet
	}
	for _, sess := range players {
		p := sess.player
		mapID, instanceID := p.Map, p.InstanceID
		for _, trap := range s.traps.cells[trapCellKey{mapID, trapCellCoord(p.X), trapCellCoord(p.Y)}] {
			bomb := trap.tpl.kind == trapKindBomb
			if !bomb && !trapReaches(trap.x, trap.y, trap.z, trap.tpl.radius, sess) || !phasesMeet(trap.phase, sess.currentPlayerPhaseMask()) || !eventsSpawn(trap.events, active) || s.isGameObjectHiddenInInstance(mapID, instanceID, trap.guid) {
				continue
			}
			if !trap.linked {
				if s.gameObjectState(mapID, instanceID, trap.guid) == nil {
					s.materializeStaticGameObjectState(mapID, instanceID, trap.guid)
				}
				continue
			}
			key := linkedTrapKey{instanceID, trap}
			if bomb || now.Before(s.traps.readyAt[key]) {
				continue
			}
			s.traps.readyAt[key] = now.Add(trap.tpl.rearm)
			m := &creatureMotion{GUID: trap.guid, Entry: trap.entry, Map: mapID, InstanceID: instanceID, X: trap.x, Y: trap.y, Z: trap.z, Orientation: trap.o, PhaseMask: trap.phase, AIName: "SmartAI", BaseIsGameObject: true}
			s.castTrapSpell(ctx, m, trap.tpl, sess.playerGUID, uint32(p.Level))
		}
	}
	for _, st := range s.liveTraps() {
		s.updateLiveTrap(ctx, st, players, now)
	}
}

func trapReaches(x, y, z, radius float32, sess *session) bool {
	return radius > 0 && !sess.isDeadOrGhost() && distance3D(x, y, z, sess.player.X, sess.player.Y, sess.player.Z) < float64(radius+playerCombatReachOrDefault(sess.player.CombatReach))
}

func (s *Server) liveTraps() []dynamicGameObjectState {
	var traps []dynamicGameObjectState
	s.objectsMu.RLock()
	defer s.objectsMu.RUnlock()
	for _, st := range s.dynamicGameObjects {
		if st != nil && st.Type == GameObjectTypeTrap && !st.Hidden {
			traps = append(traps, *st)
		}
	}
	for _, objects := range s.instanceGameObjects {
		for _, st := range objects {
			if st != nil && st.Type == GameObjectTypeTrap && !st.Hidden {
				traps = append(traps, *st)
			}
		}
	}
	return traps
}

func (s *Server) updateLiveTrap(ctx context.Context, st dynamicGameObjectState, players []*session, now time.Time) {
	tpl := s.trapTemplate(ctx, st.Entry)
	if (tpl.radius <= 0 && tpl.kind != trapKindBomb) || s.isGameObjectHiddenInInstance(st.Map, st.InstanceID, st.GUID) {
		return
	}
	var owner *session
	var ownerMotion *creatureMotion
	if st.OwnerGUID != 0 {
		if owner = s.findSessionByGUID(st.OwnerGUID); owner != nil && (owner.player == nil || owner.player.Map != st.Map || owner.player.InstanceID != st.InstanceID) {
			owner = nil
		}
		if owner == nil {
			ownerMotion = s.findCreatureMotion(st.Map, st.InstanceID, st.OwnerGUID)
		}
	}
	readyAt := st.TrapReadyAt
	if !st.TrapArmed {
		if tpl.kind == trapKindBomb {
			readyAt = now.Add(trapBombArming)
		} else if (owner != nil && owner.isInCombat()) || (ownerMotion != nil && ownerMotion.InCombat) {
			readyAt = now.Add(tpl.startDelay)
		}
		s.setTrapReady(st, true, readyAt)
	}
	if now.Before(readyAt) {
		return
	}
	var target uint64
	var level uint32
	if tpl.kind != trapKindBomb {
		if target, level = s.trapTarget(ctx, st, tpl.radius, owner, ownerMotion, players); target == 0 {
			return
		}
	}
	s.setGameObjectLootState(st.Map, st.InstanceID, st.GUID, goLootStateActivated, target)
	if tpl.spell != 0 && owner != nil {
		owner.castSpellDirectWithOverrides(context.WithValue(ctx, castOriginKey{}, &castOrigin{GUID: st.GUID, X: st.X, Y: st.Y, Z: st.Z, O: st.Orientation}), tpl.spell, target, false, nil, 0, nil, 0)
	} else if m := s.syntheticGOMotion(st.Map, st.InstanceID, st.GUID); m != nil {
		s.castTrapSpell(ctx, m, tpl, target, level)
	}
	s.setTrapReady(st, true, now.Add(tpl.rearm))
	if tpl.buff {
		if sess := s.findSessionByGUID(target); sess != nil {
			defer sess.inBattleground(func(_ context.Context, bg *battleground) { bg.triggerBuff(st.GUID) })
		}
	}
	if tpl.kind == trapKindReusable {
		s.setGameObjectLootState(st.Map, st.InstanceID, st.GUID, goLootStateReady, 0)
		return
	}
	s.setGameObjectLootState(st.Map, st.InstanceID, st.GUID, goLootStateJustDeactivated, 0)
	if st.OwnerGUID != 0 || st.SpellID != 0 {
		s.despawnDynamicGameObjectInInstance(st.Map, st.InstanceID, st.GUID)
	} else if live := s.gameObjectState(st.Map, st.InstanceID, st.GUID); live != nil && !live.IsRuntimeSpawn && live.RespawnDelaySec != 0 {
		s.setTrapReady(st, false, time.Time{})
		s.setGameObjectHiddenInInstance(st.Map, st.InstanceID, st.GUID, true)
		s.broadcastGameObjectDespawnInInstance(st.Map, st.InstanceID, st.GUID)
		s.scheduleGameObjectRespawn(live)
	}
}

func (s *Server) setTrapReady(st dynamicGameObjectState, armed bool, readyAt time.Time) {
	s.objectsMu.Lock()
	if live := s.gameObjectStateLocked(st.Map, st.InstanceID, st.GUID); live != nil {
		live.TrapArmed, live.TrapReadyAt = armed, readyAt
	}
	s.objectsMu.Unlock()
}

// trapTarget is who sets the trap off: the nearest unit its owner can attack, or any living player for a trap without an owner (GameObject.cpp:665-685).
func (s *Server) trapTarget(ctx context.Context, st dynamicGameObjectState, radius float32, owner *session, ownerMotion *creatureMotion, players []*session) (uint64, uint32) {
	owned := owner != nil || ownerMotion != nil
	attackable := func(guid uint64) bool {
		if owner != nil {
			return owner.ownerAttackTargetValid(ctx, guid)
		}
		return ownerMotion.GUID != guid && s.creatureHostileToTarget(ownerMotion, guid)
	}
	var target uint64
	var level uint32
	nearest := math.MaxFloat64
	for _, sess := range players {
		if sess.player.Map != st.Map || sess.player.InstanceID != st.InstanceID || !trapReaches(st.X, st.Y, st.Z, radius, sess) || !phasesMeet(st.PhaseMask, sess.currentPlayerPhaseMask()) {
			continue
		}
		if !owned {
			return sess.playerGUID, uint32(sess.player.Level)
		}
		if d := distance3D(st.X, st.Y, st.Z, sess.player.X, sess.player.Y, sess.player.Z) - float64(playerCombatReachOrDefault(sess.player.CombatReach)); d < nearest && attackable(sess.playerGUID) {
			target, level, nearest = sess.playerGUID, uint32(sess.player.Level), d
		}
	}
	if !owned {
		return 0, 0
	}
	type unit struct {
		guid  uint64
		level uint32
		dist  float64
	}
	var units []unit
	now := time.Now()
	s.motionMu.Lock()
	for _, m := range s.motionMapLocked(st.Map, st.InstanceID) {
		if m == nil || m.Health == 0 || m.CreatureType == creatureTypeCompanion || !phasesMeet(st.PhaseMask, m.PhaseMask) {
			continue
		}
		x, y, z := creatureSplinePosition(m, now)
		if d := distance3D(st.X, st.Y, st.Z, x, y, z) - float64(m.combatReachOrDefault()); d < float64(radius) {
			units = append(units, unit{m.GUID, m.Level, d})
		}
	}
	s.motionMu.Unlock()
	for _, u := range units {
		if u.dist < nearest && !s.isTotemGUID(u.guid) && attackable(u.guid) {
			target, level, nearest = u.guid, u.level, u.dist
		}
	}
	return target, level
}

// castTrapSpell casts with the trap as caster; an ownerless trap uses its own level or the target's (GameObject.cpp:1305-1319).
func (s *Server) castTrapSpell(ctx context.Context, m *creatureMotion, tpl trapTemplate, target uint64, level uint32) {
	if tpl.spell == 0 {
		return
	}
	if m.OwnerGUID == 0 {
		if m.Level = tpl.level; m.Level == 0 {
			m.Level = level
		}
		m.LevelKnown = m.Level > 0
	}
	s.castCreatureSpell(ctx, m, tpl.spell, target)
}

// spawnLinkedTrap creates the trap a new object brings with it (GameObject.cpp:409-420).
func (s *Server) spawnLinkedTrap(dyn *dynamicGameObjectState) {
	entry := linkedTrapEntry(dyn.Type, s.loadGameObjectTemplateData(context.Background(), dyn.Entry))
	if entry == 0 {
		return
	}
	tmpl, err := gobjectTemplateByEntry(context.Background(), s.WorldStore.DB, entry)
	if err != nil || tmpl == nil {
		return
	}
	size := tmpl.size
	if size <= 0 {
		size = 1
	}
	low := s.nextDynamicGameObjectLowGUID()
	trap := &dynamicGameObjectState{GUID: gameObjectGUID(low, entry), LowGUID: low, Entry: entry, Map: dyn.Map, InstanceID: dyn.InstanceID, X: dyn.X, Y: dyn.Y, Z: dyn.Z, Orientation: dyn.Orientation, State: GameObjectStateReady, Type: tmpl.goType, DisplayID: tmpl.displayID, Size: size, ParentRotation: [4]float32{0, 0, 0, 1}, PhaseMask: dyn.PhaseMask, IsRuntimeSpawn: true}
	s.objectsMu.Lock()
	dyn.LinkedTrapGUID = trap.GUID
	s.objectsMu.Unlock()
	s.spawnDynamicGameObject(trap)
}

// stampLinkedTrap gives a summoned object's linked trap the creating spell and, when set, the owner, and returns its GUID.
func (s *Server) stampLinkedTrap(dyn *dynamicGameObjectState, ownerGUID uint64) uint64 {
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	trap := s.gameObjectStateLocked(dyn.Map, dyn.InstanceID, dyn.LinkedTrapGUID)
	if dyn.LinkedTrapGUID == 0 || trap == nil {
		return 0
	}
	trap.OwnerGUID, trap.SpellID = ownerGUID, dyn.SpellID
	return trap.GUID
}
