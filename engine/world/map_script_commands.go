package world

import (
	"context"
	"log"
	"math"
	"math/rand"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// eScriptFlags bits (ObjectMgr.h:212-231) for the MapScripts.cpp:529-941 commands.
const (
	sfKillCreditRewardGroup     uint32 = 0x1
	sfRemoveAuraReverse         uint32 = 0x1
	sfCastSpellSourceToTarget   uint32 = 0
	sfCastSpellSourceToSource   uint32 = 1
	sfCastSpellTargetToTarget   uint32 = 2
	sfCastSpellTargetToSource   uint32 = 3
	sfCastSpellSearchCreature   uint32 = 4
	sfCastSpellTriggered        int32  = 0x1
	sfPlaySoundTargetPlayer     uint32 = 0x1
	sfPlaySoundDistanceSound    uint32 = 0x2
	sfOrientationFaceTarget     uint32 = 0x1
	scriptMovementRandom        uint32 = 1
	scriptMovementWaypoint      uint32 = 2
	scriptRespawnMinimumSeconds int32  = 5
	summonTimedOrDeadDespawn    uint8  = 0
)

// scriptObjectPlacement is the position, combat reach and phase a WorldObject arm reads; ok is false for items and stateless transports.
type scriptObjectPlacement struct {
	x, y, z, o float32
	reach      float32
	phase      uint32
}

func (s *Server) scriptObjectPlacement(obj *scriptObject) (scriptObjectPlacement, bool) {
	switch {
	case obj == nil:
		return scriptObjectPlacement{}, false
	case obj.sess != nil && obj.sess.player != nil:
		p := obj.sess.player
		return scriptObjectPlacement{x: p.X, y: p.Y, z: p.Z, o: p.Orientation, reach: p.CombatReach, phase: obj.sess.currentPlayerPhaseMask()}, true
	case obj.motion != nil:
		phase := s.creatureEffectivePhaseMask(obj.motion)
		s.motionMu.Lock()
		defer s.motionMu.Unlock()
		x, y, z := creatureSplinePosition(obj.motion, time.Now())
		return scriptObjectPlacement{x: x, y: y, z: z, o: obj.motion.Orientation, reach: obj.motion.combatReachOrDefault(), phase: phase}, true
	case obj.goState != nil:
		s.objectsMu.RLock()
		defer s.objectsMu.RUnlock()
		st := obj.goState
		return scriptObjectPlacement{x: st.X, y: st.Y, z: st.Z, o: st.Orientation, phase: st.PhaseMask}, true
	case obj.typeID == scriptTypeIDCorpse:
		return scriptObjectPlacement{x: obj.corpseX, y: obj.corpseY, z: obj.corpseZ, phase: obj.corpsePhase}, true
	}
	return scriptObjectPlacement{}, false
}

// scriptCommandQuestExplored is SCRIPT_COMMAND_QUEST_EXPLORED (MapScripts.cpp:529-587).
func (s *Server) scriptCommandQuestExplored(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	if source == nil {
		log.Printf("scripts: %s source object is NULL.", info.debugInfo())
		return
	}
	if target == nil {
		log.Printf("scripts: %s target object is NULL.", info.debugInfo())
		return
	}
	supported := func(o *scriptObject) bool { return o.isUnit() || o.typeID == scriptTypeIDGameObject }
	var player *session
	var worldObject *scriptObject
	switch {
	case target.sess != nil:
		if !supported(source) {
			log.Printf("scripts: %s source is not unit, gameobject or player %d, skipping.", info.debugInfo(), source.guid)
			return
		}
		player, worldObject = target.sess, source
	case source.sess != nil:
		if !supported(target) {
			log.Printf("scripts: %s target is not unit, gameobject or player %d, skipping.", info.debugInfo(), target.guid)
			return
		}
		player, worldObject = source.sess, target
	default:
		log.Printf("scripts: %s neither source nor target is player (source: %d; target: %d), skipping.", info.debugInfo(), source.guid, target.guid)
		return
	}
	questID, distance := info.nData[0], info.nData[1]
	if s.scriptCreatureAliveOrOther(worldObject) && (distance == 0 || s.scriptObjectWithinDistInMap(worldObject, scriptPlayerObject(player), float32(distance))) {
		player.areaExploredOrEventHappens(ctx, questID)
		return
	}
	player.failQuest(ctx, questID)
}

// scriptCreatureAliveOrOther is the TYPEID_UNIT-only IsAlive gate (MapScripts.cpp:580): players and gameobjects always pass.
func (s *Server) scriptCreatureAliveOrOther(obj *scriptObject) bool {
	if obj.motion == nil {
		return true
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	return obj.motion.matchesLiveState(true)
}

// scriptObjectWithinDistInMap is WorldObject::IsWithinDistInMap: same map, instance and phase, 3D distance widened by both combat reaches.
func (s *Server) scriptObjectWithinDistInMap(a, b *scriptObject, distance float32) bool {
	pa, okA := s.scriptObjectPlacement(a)
	pb, okB := s.scriptObjectPlacement(b)
	if !okA || !okB || a.mapID != b.mapID || a.instanceID != b.instanceID || luaRangePhase(pa.phase)&luaRangePhase(pb.phase) == 0 {
		return false
	}
	return distance3D(pa.x, pa.y, pa.z, pb.x, pb.y, pb.z) < float64(distance+pa.reach+pb.reach)
}

// scriptCommandKillCredit is SCRIPT_COMMAND_KILL_CREDIT (MapScripts.cpp:589-598).
func (s *Server) scriptCommandKillCredit(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	sess := getScriptPlayerSourceOrTarget(source, target, info)
	if sess == nil {
		return
	}
	if info.nData[1]&sfKillCreditRewardGroup != 0 {
		s.smartRewardPlayerAndGroupAtEvent(ctx, sess, info.nData[0])
		return
	}
	sess.grantKillCreditMonster(ctx, info.nData[0], 0)
}

// scriptCommandRespawnGameObject is SCRIPT_COMMAND_RESPAWN_GAMEOBJECT (MapScripts.cpp:600-637).
func (s *Server) scriptCommandRespawnGameObject(source *scriptObject, info *scriptInfo) {
	spawnID := info.nData[0]
	if spawnID == 0 {
		log.Printf("scripts: %s gameobject guid (datalong) is not specified.", info.debugInfo())
		return
	}
	summoner := getScriptWorldObject(source, true, info)
	if summoner == nil {
		return
	}
	st := s.findScriptGameObject(summoner.mapID, summoner.instanceID, spawnID)
	if st == nil {
		log.Printf("scripts: %s gameobject was not found (guid: %d).", info.debugInfo(), spawnID)
		return
	}
	switch st.Type {
	case GameObjectTypeFishingNode, GameObjectTypeDoor, GameObjectTypeButton, GameObjectTypeTrap:
		log.Printf("scripts: %s can not be used with gameobject of type %d (guid: %d).", info.debugInfo(), st.Type, spawnID)
		return
	}
	s.objectsMu.RLock()
	noRespawnDelay := st.RespawnDelaySet && st.RespawnDelaySec == 0
	s.objectsMu.RUnlock()
	if noRespawnDelay || !s.isGameObjectHiddenInInstance(st.Map, st.InstanceID, st.GUID) {
		return
	}
	delay := max(scriptRespawnMinimumSeconds, int32(info.nData[1]))
	s.setGameObjectLootState(st.Map, st.InstanceID, st.GUID, goLootStateReady, 0)
	s.setGameObjectRespawnDelay(st.Map, st.InstanceID, st.GUID, delay)
	if s.gameObjectAwaitingTemporarySpawn(st.Map, st.InstanceID, st.GUID) {
		s.showTemporaryGameObject(st, time.Duration(delay)*time.Second)
		return
	}
	s.scheduleGameObjectRespawn(st)
}

// scriptCommandTempSummon is SCRIPT_COMMAND_TEMP_SUMMON_CREATURE (MapScripts.cpp:639-658).
func (s *Server) scriptCommandTempSummon(ctx context.Context, source *scriptObject, info *scriptInfo) {
	summoner := getScriptWorldObject(source, true, info)
	if summoner == nil {
		return
	}
	entry := info.nData[0]
	if entry == 0 {
		log.Printf("scripts: %s creature entry (datalong) is not specified.", info.debugInfo())
		return
	}
	if s.summonTempCreature(ctx, s.scriptSummonOrigin(summoner), entry, info.fData[0], info.fData[1], info.fData[2], info.fData[3], summonTimedOrDeadDespawn, info.nData[1]) == nil {
		log.Printf("scripts: %s creature was not spawned (entry: %d).", info.debugInfo(), entry)
	}
}

// scriptSummonOrigin builds the summoner snapshot for the float SummonCreature overload (Object.cpp:2056-2063), close-point fallbacks included.
func (s *Server) scriptSummonOrigin(obj *scriptObject) tempSummonOrigin {
	if obj.motion != nil {
		origin := s.summonOriginFromMotion(obj.motion)
		origin.ClosePointFallback = true
		return origin
	}
	origin := tempSummonOrigin{Map: obj.mapID, InstanceID: obj.instanceID, GUID: obj.guid, ClosePointFallback: true}
	if p, ok := s.scriptObjectPlacement(obj); ok {
		origin.X, origin.Y, origin.Z, origin.O, origin.Reach = p.x, p.y, p.z, p.o, float64(p.reach)
		origin.Phase, origin.HasPhase = p.phase, true
	}
	return origin
}

// scriptCommandActivateObject is SCRIPT_COMMAND_ACTIVATE_OBJECT (MapScripts.cpp:665-686).
func (s *Server) scriptCommandActivateObject(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	unit := getScriptUnit(source, true, info)
	if unit == nil {
		return
	}
	if target == nil {
		log.Printf("scripts: %s target object is NULL.", info.debugInfo())
		return
	}
	if target.typeID != scriptTypeIDGameObject {
		log.Printf("scripts: %s target object is not gameobject %d, skipping.", info.debugInfo(), target.guid)
		return
	}
	if unit.sess != nil {
		unit.sess.activateGameObjectUse(ctx, target.guid)
		return
	}
	s.serverActivateGameObjectUse(ctx, unit.motion, target.guid)
}

// scriptCommandRemoveAura is SCRIPT_COMMAND_REMOVE_AURA (MapScripts.cpp:688-695).
func (s *Server) scriptCommandRemoveAura(source, target *scriptObject, info *scriptInfo) {
	reverse := info.nData[1]&sfRemoveAuraReverse != 0
	obj := target
	if reverse {
		obj = source
	}
	unit := getScriptUnit(obj, reverse, info)
	if unit == nil {
		return
	}
	if unit.sess != nil {
		unit.sess.removeAura(info.nData[0])
		return
	}
	s.removeCreatureAura(creatureAuraKeyForMotion(unit.motion), info.nData[0])
}

// scriptCommandCastSpell is SCRIPT_COMMAND_CAST_SPELL (MapScripts.cpp:697-749).
func (s *Server) scriptCommandCastSpell(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	if source == nil && target == nil {
		log.Printf("scripts: %s source and target objects are NULL.", info.debugInfo())
		return
	}
	spellID, flags, creatureEntry := info.nData[0], info.nData[1], info.dataInt()
	worldSource := source
	if !source.isWorldObject() {
		worldSource = nil
	}
	var caster, victim *scriptObject
	switch flags {
	case sfCastSpellSourceToTarget:
		caster, victim = worldSource, target
	case sfCastSpellSourceToSource:
		caster, victim = worldSource, worldSource
	case sfCastSpellTargetToTarget:
		caster, victim = target, target
	case sfCastSpellTargetToSource:
		caster, victim = target, worldSource
	case sfCastSpellSearchCreature:
		caster = worldSource
		if caster != nil {
			entry := creatureEntry
			if entry < 0 {
				entry = -entry
			}
			victim = scriptCreatureObject(s.findNearestScriptCreature(caster, uint32(entry), info.fData[0]))
		}
	}
	if caster == nil {
		log.Printf("scripts: %s no source worldobject found for spell %d", info.debugInfo(), spellID)
		return
	}
	if victim == nil {
		log.Printf("scripts: %s no target worldobject found for spell %d", info.debugInfo(), spellID)
		return
	}
	triggered := creatureEntry&sfCastSpellTriggered != 0
	if flags == sfCastSpellSearchCreature {
		triggered = creatureEntry < 0
	}
	if caster.sess != nil {
		if triggered {
			caster.sess.castSpellDirect(ctx, spellID, victim.guid)
		} else {
			caster.sess.castPlayerSpellNormal(ctx, spellID, victim.guid, nil)
		}
		return
	}
	motion := caster.motion
	if caster.goState != nil {
		motion = s.syntheticGOMotion(caster.goState.Map, caster.goState.InstanceID, caster.goState.GUID)
	}
	if motion == nil {
		return
	}
	if triggered {
		s.castCreatureSpellTriggered(ctx, motion, spellID, victim.guid)
	} else {
		s.castCreatureSpell(ctx, motion, spellID, victim.guid)
	}
}

// findNearestScriptCreature is WorldObject::FindNearestCreature(entry, range, alive=true) for any script WorldObject.
func (s *Server) findNearestScriptCreature(origin *scriptObject, entry uint32, distance float32) *creatureMotion {
	p, ok := s.scriptObjectPlacement(origin)
	if !ok {
		return nil
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	var best *creatureMotion
	limit := float64(distance)
	now := time.Now()
	for _, m := range s.motionMapLocked(origin.mapID, origin.instanceID) {
		if m == nil || m.GUID == origin.guid || m.Entry != entry || !m.matchesLiveState(true) || luaRangePhase(m.PhaseMask)&luaRangePhase(p.phase) == 0 {
			continue
		}
		x, y, z := creatureSplinePosition(m, now)
		reach := float64(p.reach + m.combatReachOrDefault())
		raw := distance3D(p.x, p.y, p.z, x, y, z)
		if raw >= limit+reach {
			continue
		}
		best, limit = m, math.Max(raw-reach, 0)
	}
	return best
}

// scriptCommandPlaySound is SCRIPT_COMMAND_PLAY_SOUND (MapScripts.cpp:751-771): only a NULL target aborts, so a non-player target falls back to the broadcast.
func (s *Server) scriptCommandPlaySound(source, target *scriptObject, info *scriptInfo) {
	object := getScriptWorldObject(source, true, info)
	if object == nil {
		return
	}
	var player *session
	if info.nData[1]&sfPlaySoundTargetPlayer != 0 {
		player = getScriptPlayer(target, false, info)
		if target == nil {
			return
		}
	}
	opcode, payload := uint16(protocol.OpcodeSMSG_PLAY_SOUND), buildPlaySound(info.nData[0])
	if info.nData[1]&sfPlaySoundDistanceSound != 0 {
		opcode, payload = uint16(protocol.OpcodeSMSG_PLAY_OBJECT_SOUND), buildPlayObjectSound(info.nData[0], object.guid)
	}
	if player != nil {
		_ = player.write(opcode, payload, true)
		return
	}
	s.scriptSendMessageToSet(object, opcode, payload)
}

// scriptSendMessageToSet is WorldObject::SendMessageToSet(data, true) for a resolved script object.
func (s *Server) scriptSendMessageToSet(obj *scriptObject, opcode uint16, payload []byte) {
	switch {
	case obj.sess != nil:
		_ = obj.sess.write(opcode, payload, true)
		s.broadcastToVisibleSetFromSession(obj.sess, opcode, payload)
		return
	case obj.goState != nil:
		s.broadcastToVisibleSetForGameObject(opcode, payload, obj.goState.Map, obj.goState.InstanceID, obj.goState.GUID)
		return
	}
	p, ok := s.scriptObjectPlacement(obj)
	if !ok {
		return
	}
	farVisible, distType := false, uint8(0)
	if obj.motion != nil {
		s.motionMu.Lock()
		farVisible, distType = obj.motion.FarVisible, obj.motion.VisibilityDistType
		s.motionMu.Unlock()
	}
	s.broadcastToSetWithinFromPhase(opcode, payload, obj.mapID, obj.instanceID, p.x, p.y, p.z, s.creatureVisibilityRange(obj.mapID, farVisible, distType), p.phase)
}

// scriptCommandCreateItem is SCRIPT_COMMAND_CREATE_ITEM (MapScripts.cpp:773-787); LoadScripts drops zero-amount rows, so they store nothing here.
func (s *Server) scriptCommandCreateItem(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	receiver := getScriptPlayerSourceOrTarget(source, target, info)
	entry, amount := info.nData[0], info.nData[1]
	if receiver == nil || amount == 0 {
		return
	}
	if msg := receiver.canStoreNewItem(ctx, receiver.playerGUID, entry, amount); msg != equipErrOk {
		receiver.sendEquipErrorForItem(ctx, msg, entry)
		return
	}
	res, err := receiver.storeOrStackItem(ctx, receiver.playerGUID, entry, amount)
	if err != nil || res == nil {
		return
	}
	_ = receiver.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), buildItemPushResult(receiver.playerGUID, res.ClientBag, pushResultSlot(res), entry, amount, res.InventoryCount, res.IsStack, false, true, true), true)
	_ = receiver.sendInventoryItems(ctx)
	receiver.sendPlayerUpdate()
}

// scriptCommandDespawnSelf is SCRIPT_COMMAND_DESPAWN_SELF (MapScripts.cpp:789-795): creature first, then gameobject, target before source.
func (s *Server) scriptCommandDespawnSelf(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	delay := time.Duration(info.nData[0]) * time.Millisecond
	if motion := getScriptCreatureSourceOrTarget(source, target, info, true); motion != nil {
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		if delay == 0 {
			s.despawnCreatureMotionForced(ctx, mapID, instanceID, guid)
			return
		}
		time.AfterFunc(delay, func() {
			if s.findCreatureMotion(mapID, instanceID, guid) == motion {
				s.despawnCreatureMotionForced(context.Background(), mapID, instanceID, guid)
			}
		})
		return
	}
	if st := getScriptGameObjectSourceOrTarget(source, target, info, true); st != nil {
		s.despawnOrUnsummonGameObject(st, delay)
	}
}

// scriptCommandLoadPath is SCRIPT_COMMAND_LOAD_PATH (MapScripts.cpp:797-806); players have no waypoint generator model.
func (s *Server) scriptCommandLoadPath(ctx context.Context, source *scriptObject, info *scriptInfo) {
	unit := getScriptUnit(source, true, info)
	if unit == nil {
		return
	}
	pathID := info.nData[0]
	if len(s.loadWaypoints(ctx, pathID)) == 0 {
		log.Printf("scripts: %s source object has an invalid path (%d), skipping.", info.debugInfo(), pathID)
		return
	}
	if unit.motion != nil {
		s.startCreaturePath(ctx, unit.motion, pathID, info.nData[1] != 0)
	}
}

// scriptCommandCallScript is SCRIPT_COMMAND_CALLSCRIPT_TO_UNIT (MapScripts.cpp:808-851): the held script lock leaves the new rows queued.
func (s *Server) scriptCommandCallScript(ctx context.Context, mapID, instanceID uint32, info *scriptInfo) {
	spawnID, scriptID, typ := info.nData[0], info.nData[1], scriptsType(info.nData[2])
	if spawnID == 0 {
		log.Printf("scripts: %s creature entry is not specified, skipping.", info.debugInfo())
		return
	}
	if scriptID == 0 {
		log.Printf("scripts: %s script id is not specified, skipping.", info.debugInfo())
		return
	}
	creature := s.creatureBySpawnID(mapID, instanceID, spawnID)
	if creature == nil {
		log.Printf("scripts: %s target was not found (entry: %d)", info.debugInfo(), spawnID)
		return
	}
	if typ.tableName() == "" {
		log.Printf("scripts: %s unknown scriptmap (%d) specified, skipping.", info.debugInfo(), typ)
		return
	}
	s.scriptsStart(ctx, mapID, instanceID, typ, scriptID, scriptCreatureObject(creature), nil)
}

// creatureBySpawnID is the _creatureBySpawnIdStore lookup: a living creature wins, else any match; pets and summons carry no spawn id.
func (s *Server) creatureBySpawnID(mapID, instanceID, spawnID uint32) *creatureMotion {
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	var fallback *creatureMotion
	for _, m := range s.motionMapLocked(mapID, instanceID) {
		if m == nil || m.IsTempSummon || motionIsPet(m) || uint32(m.GUID&0x00FFFFFF) != spawnID {
			continue
		}
		if m.Health > 0 {
			return m
		}
		fallback = m
	}
	return fallback
}

// scriptCommandKill is SCRIPT_COMMAND_KILL (MapScripts.cpp:853-867).
func (s *Server) scriptCommandKill(ctx context.Context, source, target *scriptObject, info *scriptInfo) {
	motion := getScriptCreatureSourceOrTarget(source, target, info, false)
	if motion == nil {
		return
	}
	s.motionMu.Lock()
	dead, guid := motion.Health == 0, motion.GUID
	s.motionMu.Unlock()
	if dead {
		log.Printf("scripts: %s creature is already dead %d", info.debugInfo(), guid)
		return
	}
	s.applyCreatureDeathState(ctx, motion, creatureDeathJustDied)
	if info.dataInt() == 1 {
		s.removeCreatureCorpseNow(ctx, motion)
	}
}

// scriptCommandOrientation is SCRIPT_COMMAND_ORIENTATION (MapScripts.cpp:869-885).
func (s *Server) scriptCommandOrientation(source, target *scriptObject, info *scriptInfo) {
	unit := getScriptUnit(source, true, info)
	if unit == nil {
		return
	}
	if info.nData[0]&sfOrientationFaceTarget == 0 {
		if unit.sess != nil {
			unit.sess.setPlayerFacing(info.fData[3])
		} else {
			s.creatureSetFacingTo(unit.motion, info.fData[3], true)
		}
		return
	}
	faced := getScriptUnit(target, false, info)
	if faced == nil {
		return
	}
	p, ok := s.scriptObjectPlacement(faced)
	if !ok {
		return
	}
	if unit.sess != nil {
		unit.sess.setPlayerFacing(float32(math.Atan2(float64(p.y-unit.sess.player.Y), float64(p.x-unit.sess.player.X))))
		return
	}
	s.creatureSetFacingToObject(unit.motion, p.x, p.y, true)
}

// loadCreatureEquipment is Creature::LoadEquipment(id) with force false (Creature.cpp:1791-1817): id 0 and unknown rows change nothing.
func (s *Server) loadCreatureEquipment(ctx context.Context, motion *creatureMotion, id int8) {
	if id == 0 {
		return
	}
	items, ok := s.smartEquipmentInfo(ctx, motion.Entry, id)
	if !ok {
		return
	}
	updates := make(map[int]uint32, len(items))
	s.motionMu.Lock()
	for i, item := range items {
		motion.VirtualItems[i] = item
		updates[unitVirtualItemSlotID+i] = item
	}
	motion.VirtualItemsKnown = true
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, updates)
}

// sendMovieStart is Player::SendMovieStart (Player.cpp:6529-6535).
func (s *session) sendMovieStart(movieID uint32) {
	s.player.Movie = movieID
	packet := protocol.NewBuffer(4)
	packet.WriteU32(movieID)
	_ = s.write(uint16(protocol.OpcodeSMSG_TRIGGER_MOVIE), packet.Bytes(), true)
}

// scriptCommandMovement is SCRIPT_COMMAND_MOVEMENT (MapScripts.cpp:911-930); false is the C++ `return` for a dead creature, which leaves the entry queued.
func (s *Server) scriptCommandMovement(ctx context.Context, source *scriptObject, info *scriptInfo) bool {
	motion := getScriptCreature(source, true, info)
	if motion == nil {
		return true
	}
	s.motionMu.Lock()
	alive := motion.Health > 0
	s.motionMu.Unlock()
	if !alive {
		return false
	}
	s.creatureMoveIdle(motion)
	switch info.nData[0] {
	case scriptMovementRandom:
		s.creatureMoveRandom(motion, float64(info.nData[1]))
	case scriptMovementWaypoint:
		s.startCreaturePath(ctx, motion, uint32(info.dataInt()), false)
	}
	return true
}

// creatureMoveIdle is MotionMaster::MoveIdle: the default-slot generator becomes idle, halting the creature only when no active generator is stacked.
func (s *Server) creatureMoveIdle(motion *creatureMotion) {
	s.motionMu.Lock()
	active, replaced := defaultReplaceActive(motion), motion.MoveType != 0
	motion.MoveType = 0
	motion.WaypointInterrupted = false
	motion.PathStarted = false
	stop, clearWalk := active && motion.Moving, active && replaced && motion.Walking
	if clearWalk {
		motion.Walking = false
		syncCreatureMovementInfoFlag(motion, movementWalking, false)
	}
	if stop {
		motion.X, motion.Y, motion.Z = creatureSplinePosition(motion, time.Now())
		motion.Moving = false
		motion.ScriptUnitState &^= unitStateRoamingMove
	}
	mapID, instanceID, guid, phase, transportGUID := motion.Map, motion.InstanceID, motion.GUID, motion.PhaseMask, motion.TransportGUID
	x, y, z := motion.X, motion.Y, motion.Z
	s.motionMu.Unlock()
	if clearWalk {
		s.broadcastCreatureSplineMove(mapID, instanceID, x, y, guid, protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE, phase)
	}
	if stop {
		s.broadcastMonsterMoveStopInInstance(mapID, instanceID, guid, x, y, z, phase, transportGUID)
	}
}

// creatureMoveRandom is MotionMaster::MoveRandom: wandering restarts around the current position (RandomMovementGenerator.cpp:72-93), distance 0 keeping the creature's own radius.
func (s *Server) creatureMoveRandom(motion *creatureMotion, distance float64) {
	s.creatureMoveIdle(motion)
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	now := time.Now()
	if distance != 0 {
		motion.Wander = distance
	}
	motion.WanderRefX, motion.WanderRefY, motion.WanderRefZ = creatureSplinePosition(motion, now)
	motion.WanderSteps = 2 + rand.Intn(9)
	motion.WaitUntil = now
	motion.MoveType = 1
}
