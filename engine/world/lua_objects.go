package world

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type luaCreatureState struct {
	GUID         uint64
	Entry        uint32
	Name         string
	DisplayID    uint32
	Health       uint32
	MaxHealth    uint32
	Level        uint32
	GossipMenuID uint32
	NPCFlags     uint32
	Map          uint32
	InstanceID   uint32
	X            float32
	Y            float32
	Z            float32
	// Template reads backing the CreatureMethods stat surface (rank,
	// flags_extra, type_flags, family, AIName, RacialLeader, unit_flags are
	// static per entry, so the constructor snapshot is exact).
	Rank         uint32
	Class        uint32 // creature_template.unit_class, backs Lua Unit::GetClassMask
	FlagsExtra   uint32
	TypeFlags    uint32
	Family       uint32
	CreatureType uint32 // creature_template.type, backs Lua Unit::GetCreatureType
	UnitFlags    uint32
	AIName       string
	RacialLeader bool
}

type luaGameObjectState struct {
	GUID        uint64
	OwnerGUID   uint64
	LowGUID     uint32
	Entry       uint32
	DisplayID   uint32
	Size        float32
	Name        string
	Map         uint32
	InstanceID  uint32
	X           float32
	Y           float32
	Z           float32
	Orientation float32
	Type        uint32
	GoState     uint32
	LootState   uint32
	PhaseMask   uint32
}

// luaSoundTargetSession resolves the optional [Player] argument (args[1]) of
// the Eluna WorldObject sound methods (WorldObjectMethods.h:1161-1242): a
// player object with a live session gets the direct message; anything else
// (absent, non-player, or offline) falls through to the set broadcast, as
// C++ does for a null player.
func (srv *Server) luaSoundTargetSession(args []any) *session {
	if srv == nil || len(args) < 2 {
		return nil
	}
	object, ok := args[1].(*scripting.Object)
	if !ok || object == nil {
		return nil
	}
	guid, ok := objectUint64Field(object, "GUID")
	if !ok || guid == 0 {
		return nil
	}
	return srv.findSessionByGUID(guid)
}

// luaDeliverSound mirrors the delivery tail shared by LuaWorldObject::PlayMusic,
// PlayDirectSound and PlayDistanceSound (WorldObjectMethods.h:1161-1242): a
// resolved player target gets the direct write; otherwise the packet goes to
// the object's visible set — C++ SendMessageToSet(data, true), i.e. self plus
// visibility set (the sendSpellStart/sendSpellMiss convention: self write plus
// visibility-set fan-out skipping self; creatures and gameobjects have no session,
// so they broadcast with a nil source like the creature-text sound arm).
// The sSoundEntriesStore existence gate has no Go bridge (no SoundEntries.dbc
// model, same documented-blocked state as handleEffectPlaySound): an unknown
// id plays nothing client-side.
func (srv *Server) luaDeliverSound(self *session, sourceGUID uint64, opcode uint16, payload []byte, args []any, fallback *luaSoundFallback) error {
	if srv == nil {
		return nil
	}
	if target := srv.luaSoundTargetSession(args); target != nil {
		return target.write(opcode, payload, true)
	}
	if self != nil {
		if err := self.write(opcode, payload, true); err != nil {
			return err
		}
		srv.broadcastToVisibleSetFromSession(self, opcode, payload)
		return nil
	}
	if mapID, instanceID, x, y, z, phase, radius, ok := srv.luaSoundSourcePosition(sourceGUID); ok {
		// SendMessageToSet radius is the source's GetVisibilityRange
		// (Object.cpp:1534-1542), not the flat map range.
		srv.broadcastToSetWithinFromPhase(opcode, payload, mapID, instanceID, x, y, z, radius, phase)
		return nil
	}
	if fallback != nil {
		// Static gameobject source: no runtime state resolves, but the
		// registration snapshot carries its position/phase — the
		// SendMessageToSet fan-out from there, not a map-wide send.
		srv.broadcastToSetWithinFromPhase(opcode, payload, fallback.mapID, fallback.instanceID, fallback.x, fallback.y, fallback.z, srv.gameObjectVisibilityRange(fallback.mapID, fallback.instanceID, sourceGUID), fallback.phase)
	}
	// Unresolvable source (despawned): C++ SendMessageToSet is
	// IsInWorld-gated (Object.cpp:1808-1812) — send nothing.
	return nil
}

// luaSoundFallback is a sound source's registration-snapshot position,
// for sources with no live runtime state (static gameobjects).
type luaSoundFallback struct {
	mapID, instanceID uint32
	x, y, z           float32
	phase             uint32
}

// luaSoundSourcePosition resolves a nil-session sound source (creature or
// gameobject) to its live position, phase and GetVisibilityRange radius
// for the visibility-set fan-out: creature
// motions are scanned across instances (the handler surface carries no map),
// gameobject states across both dynamic maps. Static gameobjects live in no
// runtime map, so they report not-found and the caller falls back to the
// registration snapshot (luaSoundFallback).
func (srv *Server) luaSoundSourcePosition(sourceGUID uint64) (mapID, instanceID uint32, x, y, z float32, phase uint32, radius float64, ok bool) {
	if srv == nil || sourceGUID == 0 {
		return 0, 0, 0, 0, 0, 0, 0, false
	}
	srv.motionMu.Lock()
	var farVisible bool
	var distType uint8
	var srcMotion *creatureMotion
	for scope := range srv.instanceCreatureMotion {
		if m := srv.findCreatureMotionLocked(scope.MapID, scope.InstanceID, sourceGUID); m != nil {
			mapID, instanceID, x, y, z = m.Map, m.InstanceID, m.X, m.Y, m.Z
			farVisible, distType = m.FarVisible, m.VisibilityDistType
			srcMotion = m
			ok = true
			break
		}
	}
	srv.motionMu.Unlock()
	if srcMotion != nil {
		// The deliverer phase leg reads the stored mask
		// (GridNotifiers.cpp:253): the 261/SetPhaseMask override
		// wins over the spawn-row motion mask.
		phase = srv.creatureEffectivePhaseMask(srcMotion)
	}
	if ok {
		return mapID, instanceID, x, y, z, phase, srv.creatureVisibilityRange(mapID, farVisible, distType), true
	}
	srv.objectsMu.RLock()
	var st *dynamicGameObjectState
	if dyn := srv.dynamicGameObjects[sourceGUID]; dyn != nil {
		st = dyn
	} else {
		for _, byGUID := range srv.instanceGameObjects {
			if dyn := byGUID[sourceGUID]; dyn != nil {
				st = dyn
				break
			}
		}
	}
	if st == nil {
		srv.objectsMu.RUnlock()
		return 0, 0, 0, 0, 0, 0, 0, false
	}
	mapID, instanceID, x, y, z, phase = st.Map, st.InstanceID, st.X, st.Y, st.Z, st.PhaseMask
	srv.objectsMu.RUnlock()
	return mapID, instanceID, x, y, z, phase, srv.gameObjectVisibilityRange(mapID, instanceID, sourceGUID), true
}

// luaWorldObjectSoundMethods registers the three Eluna WorldObject sound
// methods on a Lua object: PlayMusic (SMSG_PLAY_MUSIC, u32 id),
// PlayDirectSound (SMSG_PLAY_SOUND, u32 id) and PlayDistanceSound
// (SMSG_PLAY_OBJECT_SOUND, u32 id + packed source GUID). sourceGUID is the
// WorldObject's GUID for the distance-sound packet; self is the source's
// session when it has one (players), nil for creatures and gameobjects.
func luaWorldObjectSoundMethods(srv *Server, self *session, sourceGUID uint64, methods map[string]scripting.ObjectMethod) {
	luaWorldObjectSoundMethodsAt(srv, self, sourceGUID, nil, methods)
}

func luaWorldObjectSoundMethodsAt(srv *Server, self *session, sourceGUID uint64, fallback *luaSoundFallback, methods map[string]scripting.ObjectMethod) {
	methods["PlayMusic"] = func(_ context.Context, args []any) ([]any, error) {
		musicID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		pkt := protocol.NewBuffer(4)
		pkt.WriteU32(musicID)
		return nil, srv.luaDeliverSound(self, sourceGUID, uint16(protocol.OpcodeSMSG_PLAY_MUSIC), pkt.Bytes(), args, fallback)
	}
	methods["PlayDirectSound"] = func(_ context.Context, args []any) ([]any, error) {
		soundID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return nil, srv.luaDeliverSound(self, sourceGUID, uint16(protocol.OpcodeSMSG_PLAY_SOUND), buildPlaySound(soundID), args, fallback)
	}
	methods["PlayDistanceSound"] = func(_ context.Context, args []any) ([]any, error) {
		soundID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return nil, srv.luaDeliverSound(self, sourceGUID, uint16(protocol.OpcodeSMSG_PLAY_OBJECT_SOUND), buildPlayObjectSound(soundID, sourceGUID), args, fallback)
	}
}

// luaNearPosition is the shared Eluna WorldObject::GetNearPosition
// (Object.cpp:3313-3318) bridge: args are (dist, angle), angle
// relative — MovePosition adds the object's orientation inside
// (movePosition, terrain.go), so a caller passing an absolute angle
// gets the C++ double-add verbatim.
func luaNearPosition(srv *Server, mapID uint32, x, y, z, orientation, collisionHeight, hoverOffset float32, args []any) ([]any, error) {
	dist, err := luaFloat32Arg(args, 0)
	if err != nil {
		return nil, err
	}
	angle, err := luaFloat32Arg(args, 1)
	if err != nil {
		return nil, err
	}
	px, py, pz := srv.movePosition(mapID, x, y, z, orientation, dist, angle, collisionHeight, hoverOffset)
	return []any{px, py, pz}, nil
}

// luaRandomNearPosition is the shared WorldObject::GetRandomNearPosition
// (Object.cpp:3327-3332) bridge: args are (radius); the point is
// MovePosition(pos, radius*rand_norm(), rand_norm()*2pi) — linear
// radius, orientation-relative angle, with MovePosition's invalid-
// coordinate rejection, ground/floor step-back, and normalize legs
// (movePosition, terrain.go).
func luaRandomNearPosition(srv *Server, mapID uint32, x, y, z, orientation, collisionHeight, hoverOffset float32, args []any) ([]any, error) {
	radius, err := luaFloat32Arg(args, 0)
	if err != nil {
		return nil, err
	}
	px, py, pz := srv.movePosition(mapID, x, y, z, orientation, radius*rand.Float32(), rand.Float32()*2*float32(math.Pi), collisionHeight, hoverOffset)
	return []any{px, py, pz}, nil
}

// luaContactPoint is the shared Eluna WorldObject::GetContactPoint
// (Object.cpp:3334-3338) bridge for the gameobject/creature/player
// surfaces: args[0] is the searcher object, args[1] the optional
// distance2d (default CONTACT_DISTANCE 0.5, ObjectDefines.h:23).
// The searcher's combat reach and hover offset resolve live
// (creature motion, player session, gameobject 0); an unresolvable
// searcher keeps the 1.5 UNIT_FIELD_COMBATREACH default and no
// z clamp. The point itself is contactPoint (terrain.go).
func luaContactPoint(srv *Server, mapID, instanceID uint32, tx, ty, tz, targetReach, targetHover float32, args []any) ([]any, error) {
	if len(args) < 1 {
		return nil, fmt.Errorf("GetContactPoint requires a WorldObject target")
	}
	searcher, ok := args[0].(*scripting.Object)
	if !ok || searcher == nil {
		return nil, fmt.Errorf("GetContactPoint requires a WorldObject target")
	}
	sx, ok := objectFloat32Field(searcher, "X")
	if !ok {
		return nil, fmt.Errorf("GetContactPoint requires a WorldObject target with a position")
	}
	sy, ok := objectFloat32Field(searcher, "Y")
	if !ok {
		return nil, fmt.Errorf("GetContactPoint requires a WorldObject target with a position")
	}
	dist := float32(0.5)
	if len(args) >= 2 && args[1] != nil {
		d, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		dist = d
	}
	reach := float32(1.5)
	var hover float32
	var src pathGeneratorSource
	guid := luaObjectGUID(searcher)
	switch searcher.Type {
	case "Creature":
		if guid != 0 {
			if motion := srv.findCreatureMotion(mapID, instanceID, guid); motion != nil {
				srv.motionMu.Lock()
				reach = motion.combatReachOrDefault()
				if motion.Hovering {
					hover = motion.HoverHeight
				}
				src = newCreaturePathSource(srv, motion)
				srv.motionMu.Unlock()
			}
		}
	case "Player":
		if sess := srv.findSessionByGUID(guid); sess != nil && sess.player != nil {
			reach = miscPlayerCombatReach(sess.player)
			if sess.hasAuraType(spellAuraHover) {
				hover = 1.0
			}
			src = newPlayerPathSource(sess)
		}
	case "GameObject":
		reach = 0
	}
	angle := float32(math.Atan2(float64(sy-ty), float64(sx-tx)))
	px, py, pz := srv.contactPoint(mapID, tx, ty, tz, targetReach, reach, dist, angle, targetHover-hover, src)
	return []any{px, py, pz}, nil
}

func (s *session) luaCreature(ctx context.Context, guid uint64) *scripting.Object {
	// ObjectAccessor::GetCreatureOrPetOrVehicle (ObjectAccessor.cpp:222):
	// creature (0xF130) and vehicle (0xF150, Creature.cpp:1640 — a
	// VehicleId template mints the vehicle high on the same creature
	// row) GUIDs resolve from the map's creature store. Pets (0xF140)
	// have no creature row and live only as motions; they resolve via
	// the motion map in mapWorldObject/luaUnitObjectForGUID, not here.
	if high := uint16(guid >> 48); high != 0xF130 && high != 0xF150 {
		return nil
	}
	low := uint32(guid & 0x00FFFFFF)
	entry := uint32((guid >> 24) & 0x00FFFFFF)
	var state luaCreatureState
	var displayID, gossipMenuID, npcFlags int64
	var selectArgs []any
	npcFlagExpr := "t.npcflag"
	if flagClause, ok := s.server.gameEventNPCFlagClause(ctx, &selectArgs); ok {
		npcFlagExpr = "(t.npcflag | " + flagClause + ")"
	}
	queryArgs := append(selectArgs, low, entry)
	var rank, flagsExtra, typeFlags, family, unitFlags, racialLeader, unitClass, creatureType int64
	var aiName string
	err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT c.guid, c.id, t.name, COALESCE(NULLIF(c.modelid, 0), t.modelid1), t.gossip_menu_id, "+npcFlagExpr+", t.rank, t.flags_extra, t.type_flags, t.unit_class, t.family, t.type, t.unit_flags, t.AIName, t.RacialLeader, c.map, c.position_x, c.position_y, c.position_z FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.guid = ? AND c.id = ?", queryArgs...).Scan(&state.GUID, &state.Entry, &state.Name, &displayID, &gossipMenuID, &npcFlags, &rank, &flagsExtra, &typeFlags, &unitClass, &family, &creatureType, &unitFlags, &aiName, &racialLeader, &state.Map, &state.X, &state.Y, &state.Z)
	if err != nil && missingTable(err) {
		err = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT c.guid, c.id, t.name, COALESCE(NULLIF(c.modelid, 0), t.modelid1), t.gossip_menu_id, t.npcflag, t.rank, t.flags_extra, t.type_flags, t.unit_class, t.family, t.type, t.unit_flags, t.AIName, t.RacialLeader, c.map, c.position_x, c.position_y, c.position_z FROM creature AS c JOIN creature_template AS t ON t.entry = c.id WHERE c.guid = ? AND c.id = ?", low, entry).Scan(&state.GUID, &state.Entry, &state.Name, &displayID, &gossipMenuID, &npcFlags, &rank, &flagsExtra, &typeFlags, &unitClass, &family, &creatureType, &unitFlags, &aiName, &racialLeader, &state.Map, &state.X, &state.Y, &state.Z)
	}
	if err != nil {
		if !errorsIsNoRows(err) {
			s.debug("lua creature lookup failed", "account", s.accountName, "guid", guid, "error", err)
		}
		return nil
	}
	if s.player == nil || state.Map != s.player.Map {
		return nil
	}
	// The DB spawn row above is the in-map creature store
	// (ObjectAccessor::GetCreatureOrPetOrVehicle resolves any in-map
	// creature, not only live-motion ones): a DB-spawned creature with
	// no motion record still resolves, with the spawn position and
	// template stats standing in for the live fields the motion would
	// carry. The instance is the player's, the luaGameObject twin's
	// shape (lua_objects.go:4144-4154). The motion, when it exists,
	// wins for the live fields exactly as before.
	state.GUID = guid
	state.InstanceID = s.player.InstanceID
	state.DisplayID = uint32(displayID)
	state.GossipMenuID, state.NPCFlags = uint32(gossipMenuID), uint32(npcFlags)
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(state.Map, s.player.InstanceID, guid)
	if motion == nil {
		s.server.motionMu.Unlock()
		st := s.server.loadCreatureStats(ctx, entry)
		state.Health, state.MaxHealth, state.Level = st.Health, st.MaxHealth, st.Level
	} else {
		if motion.Entry != entry {
			s.server.motionMu.Unlock()
			return nil
		}
		state.InstanceID = motion.InstanceID
		state.Health, state.MaxHealth, state.Level = motion.Health, motion.MaxHealth, motion.Level
		state.X, state.Y, state.Z = motion.X, motion.Y, motion.Z
		npcFlagsKnown, liveNPCFlags := motion.NPCFlagsKnown, motion.NPCFlags
		s.server.motionMu.Unlock()
		if npcFlagsKnown {
			// A Lua arm overrode the live NPC flags (event-surface SetNPCFlags /
			// SetFlag(82) / RemoveFlag(82)): the server-side hello gates
			// (gossip.go, quest_details.go, taxi.go) must see the live value,
			// not the DB-template snapshot, or e.g. a questgiver flag set on
			// Reset would still fail the quest-hello gate. Untouched creatures
			// keep the DB/game-event value above (a Lua override intentionally
			// replaces the game-event OR, matching C++ SetUInt32Value
			// semantics).
			state.NPCFlags = liveNPCFlags
		}
	}
	state.Rank, state.FlagsExtra, state.TypeFlags, state.Family, state.UnitFlags = uint32(rank), uint32(flagsExtra), uint32(typeFlags), uint32(family), uint32(unitFlags)
	state.CreatureType = uint32(uint8(creatureType)) // template type is uint8 (ObjectMgr.cpp:562)
	state.Class = uint32(unitClass)
	state.AIName, state.RacialLeader = aiName, racialLeader != 0
	methods := map[string]scripting.ObjectMethod{}
	// GetName is Unit::GetName (Object.h:338), the session-creature
	// twin of the handler binding: the live motion name wins when the
	// motion resolves (a handler SetName override reads back), else
	// the spawn name this snapshot was built from, mirroring the
	// GetNativeDisplayId overlay below.
	methods["GetName"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.motionMu.Lock()
			defer s.server.motionMu.Unlock()
			return motion.Name
		}
		return state.Name
	})
	// SetName is Unit::SetName (UnitMethods.h:1501, Object.h:338),
	// the session-creature twin of the handler binding: the Eluna
	// empty-name gate, a memory-only write to the live motion's Name
	// under motionMu, and a silent no-op when the motion no longer
	// resolves (no stored name is fabricated).
	methods["SetName"] = func(_ context.Context, args []any) ([]any, error) {
		name, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		if len(name) == 0 {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion == nil || motion.Entry != state.Entry {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		motion.Name = name
		s.server.motionMu.Unlock()
		return nil, nil
	}
	methods["GetEntry"] = luaNoArgs(func() any { return state.Entry })
	methods["GetDisplayId"] = luaNoArgs(func() any { return state.DisplayID })
	methods["GetGender"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.DisplayGender
		}
		return uint8(0)
	})
	// GetNativeDisplayId is Unit::GetNativeDisplayId (Unit.h:1474):
	// the live motion native when the motion is up (a handler
	// SetNativeDisplayId override wins), else the spawn model this
	// snapshot was built from. DELTA: this surface's GetDisplayId
	// already returns the spawn model, so a live morph is invisible
	// here until the motion overlay path serves it.
	methods["GetNativeDisplayId"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil && motion.NativeDisplayID != 0 {
			return motion.NativeDisplayID
		}
		return state.DisplayID
	})
	// SetNativeDisplayId is Unit::SetNativeDisplayId (Unit.h:1476)
	// through the motion lock, mirroring SetHealth's write-through
	// shape; a despawned motion is a silent no-op.
	methods["SetNativeDisplayId"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion == nil || motion.Entry != state.Entry {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		motion.NativeDisplayID = id
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		s.server.motionMu.Unlock()
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldNativeDisplayID: id})
		return nil, nil
	}
	// DeMorph is Unit::DeMorph (Unit.cpp:3321-3323) through the
	// shared display fold; the spawn model stands in for a zero
	// motion native.
	methods["DeMorph"] = func(ctx context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		native := motion.NativeDisplayID
		if native == 0 {
			native = state.DisplayID
		}
		if native == 0 {
			return nil, nil
		}
		s.server.setMotionDisplayID(ctx, motion, native)
		return nil, nil
	}
	// GetCreatureType is Unit::GetCreatureType (Unit.cpp:9124-9149)
	// for creatures: the template type snapshot.
	methods["GetCreatureType"] = luaNoArgs(func() any { return state.CreatureType })
	methods["GetGUID"] = luaNoArgs(func() any { return state.GUID })
	methods["GetGUIDLow"] = luaNoArgs(func() any { return uint32(state.GUID & 0x00FFFFFF) })
	methods["GetObjectType"] = luaNoArgs(func() any { return "Creature" })
	methods["GetHealth"] = luaNoArgs(func() any { return state.Health })
	methods["GetMaxHealth"] = luaNoArgs(func() any { return state.MaxHealth })
	methods["GetHealthPct"] = luaNoArgs(func() any {
		if state.MaxHealth == 0 {
			return float32(0)
		}
		return float32(state.Health) * 100 / float32(state.MaxHealth)
	})
	// HealthBelowPct/HealthAbovePct/CountPctFromCurHealth/
	// CountPctFromMaxHealth over the same construction snapshot
	// GetHealth/GetHealthPct read on this surface, replacing the
	// generic fallback's Fields read with builder-owned methods.
	for name, fn := range unitHealthPctMethods(func() (uint32, uint32) { return state.Health, state.MaxHealth }) {
		methods[name] = fn
	}
	methods["GetLevel"] = luaNoArgs(func() any { return state.Level })
	methods["IsDead"] = luaNoArgs(func() any { return state.Health == 0 })
	// IsDying is UnitMethods::IsDying (UnitMethods.h:316-324): Unit::isDying
	// (Unit.h:1141) reads m_deathState == JUST_DIED. For creatures that state
	// is unobservable from Lua: Creature::setDeathState (Creature.cpp:
	// 2057-2115) promotes JUST_DIED to CORPSE synchronously inside the same
	// call, before KilledUnit/JustDied hooks fire, so this always reads false.
	// The player leg (lua_player.go) reads the death-to-release window instead.
	methods["IsDying"] = luaNoArgs(func() any { return false })
	// MoveFleeing is UnitMethods::MoveFleeing (UnitMethods.h:2254-2260):
	// MotionMaster::MoveFleeing(target, time) (MotionMaster.cpp:618-633).
	// A nil/positionless target errors (the Eluna CHECKOBJ leg); a time of 0
	// arms the untimed generator leg, which flees until SetFeared(false)
	// clears it. A motion that no longer resolves is a no-op. The C++
	// generator's continuous repathing is a single 24yd spline here, the
	// critter-flee delta. The player surface stays out: player movement is
	// client-driven and Go has no player flee spline.
	methods["MoveFleeing"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("MoveFleeing requires a WorldObject target")
		}
		target, ok := args[0].(*scripting.Object)
		if !ok || target == nil {
			return nil, fmt.Errorf("MoveFleeing requires a WorldObject target")
		}
		tx, ok := objectFloat32Field(target, "X")
		if !ok {
			return nil, fmt.Errorf("MoveFleeing requires a WorldObject target with a position")
		}
		ty, ok := objectFloat32Field(target, "Y")
		if !ok {
			return nil, fmt.Errorf("MoveFleeing requires a WorldObject target with a position")
		}
		var durationMs uint32
		if len(args) >= 2 && args[1] != nil {
			d, err := luaUint32Arg(args, 1)
			if err != nil {
				return nil, err
			}
			durationMs = d
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			targetGUID, _ := objectUint64Field(target, "GUID")
			s.server.startCreatureFlee(motion, tx, ty, targetGUID, durationMs)
		}
		return nil, nil
	}
	// SetFeared is UnitMethods::SetFeared (UnitMethods.h:1964-1973) for
	// creatures: Unit::SetControlled(apply, UNIT_STATE_FLEEING) (Unit.cpp:
	// 11484-11564) via the dispatch (unit_control.go): the CastStop,
	// melee-attack stop and stun/confuse gates on apply, the fear-aura
	// re-check on clear. The player surface stays out (client control
	// + no player flee spline).
	methods["SetFeared"] = func(_ context.Context, args []any) ([]any, error) {
		apply := true
		if len(args) >= 1 {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetFeared requires a boolean")
			}
			apply = b
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.setControlledCreature(motion, apply, unitStateFleeing)
		}
		return nil, nil
	}
	// MoveTo is UnitMethods::MoveTo (UnitMethods.h:2267-2283), the
	// session-creature twin of the handler binding; a motion that no
	// longer resolves is a no-op.
	methods["MoveTo"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		x, err := luaGenericFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		y, err := luaGenericFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		z, err := luaGenericFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.launchCreatureScriptSpline(motion, x, y, z, false, movementGeneratorPoint, id, true)
		}
		return nil, nil
	}
	// MoveCloserAndStop is the session-creature twin of the handler
	// binding (MotionMaster::MoveCloserAndStop, MotionMaster.cpp:654-671);
	// a motion that no longer resolves is a no-op.
	methods["MoveCloserAndStop"] = func(ctx context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if len(args) < 2 {
			return nil, fmt.Errorf("MoveCloserAndStop requires a WorldObject target")
		}
		target, ok := args[1].(*scripting.Object)
		if !ok || target == nil {
			return nil, fmt.Errorf("MoveCloserAndStop requires a WorldObject target")
		}
		tx, ok := objectFloat32Field(target, "X")
		if !ok {
			return nil, fmt.Errorf("MoveCloserAndStop requires a WorldObject target with a position")
		}
		ty, ok := objectFloat32Field(target, "Y")
		if !ok {
			return nil, fmt.Errorf("MoveCloserAndStop requires a WorldObject target with a position")
		}
		tz, ok := objectFloat32Field(target, "Z")
		if !ok {
			return nil, fmt.Errorf("MoveCloserAndStop requires a WorldObject target with a position")
		}
		distance, err := luaGenericFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.launchCreatureMoveCloserAndStop(ctx, motion, id, tx, ty, tz, distance)
		}
		return nil, nil
	}
	// MoveRandom is UnitMethods::MoveRandom (UnitMethods.h:2178-2198),
	// the session-creature twin of the handler binding.
	methods["MoveRandom"] = func(_ context.Context, args []any) ([]any, error) {
		radius, err := luaGenericFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			if radius == 0 {
				s.server.motionMu.Lock()
				radius = float32(motion.Wander)
				s.server.motionMu.Unlock()
			}
			angle := rand.Float64() * 2 * math.Pi
			dist := rand.Float64() * float64(radius)
			s.server.motionMu.Lock()
			fromX, fromY, fromZ := motion.X, motion.Y, motion.Z
			s.server.motionMu.Unlock()
			s.server.launchCreatureScriptSpline(motion, fromX+float32(dist*math.Cos(angle)), fromY+float32(dist*math.Sin(angle)), fromZ, true, movementGeneratorRandom, 0, false)
		}
		return nil, nil
	}
	// MoveHome is UnitMethods::MoveHome (UnitMethods.h:2199-2206), the
	// session-creature twin of the handler binding.
	methods["MoveHome"] = func(_ context.Context, args []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.motionMu.Lock()
			owned := motion.CharmerGUID != 0 || motion.OwnerGUID != 0
			homeX, homeY, homeZ := motion.HomeX, motion.HomeY, motion.HomeZ
			s.server.motionMu.Unlock()
			if !owned {
				s.server.clearScriptChaseFollow(motion)
				s.server.clearCreatureFleeState(motion)
				s.server.launchCreatureScriptSpline(motion, homeX, homeY, homeZ, false, movementGeneratorHome, 0, true)
			}
		}
		return nil, nil
	}
	// MoveConfused is UnitMethods::MoveConfused (UnitMethods.h:2240-2248),
	// the session-creature twin of the handler binding: the
	// ConfusedMovementGenerator installs without the SetControlled
	// side effects, its DoInitialize returning first on a dead owner
	// (ConfusedMovementGenerator.cpp:48-52) and setting
	// UNIT_FLAG_CONFUSED (:52) ahead of the first hop.
	methods["MoveConfused"] = func(_ context.Context, args []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.motionMu.Lock()
			if motion.Health == 0 {
				s.server.motionMu.Unlock()
				return nil, nil
			}
			motion.Confused = true
			motion.ConfusedX, motion.ConfusedY, motion.ConfusedZ = motion.X, motion.Y, motion.Z
			motion.ConfusedOriginKnown = true
			s.server.motionMu.Unlock()
			s.server.updateCreatureUnitFlag(motion, unitFlagConfused, true)
			s.server.launchCreatureConfusedSpline(motion, time.Now())
		}
		return nil, nil
	}
	// SetConfused is UnitMethods::SetConfused (UnitMethods.h:1946-1958),
	// the session-creature twin of the handler binding:
	// Unit::SetControlled(apply, UNIT_STATE_CONFUSED) (Unit.cpp:11484-
	// 11564) via the dispatch (unit_control.go): the CastStop,
	// melee-attack stop and stun gate on apply, the confuse-aura
	// re-check on clear.
	methods["SetConfused"] = func(_ context.Context, args []any) ([]any, error) {
		apply := true
		if len(args) >= 1 {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetConfused requires a boolean")
			}
			apply = b
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.setControlledCreature(motion, apply, unitStateConfused)
		}
		return nil, nil
	}
	// MoveChase is UnitMethods::MoveChase (UnitMethods.h:2230-2238), the
	// session-creature twin of the handler binding; a motion that no
	// longer resolves is a no-op.
	methods["MoveChase"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("MoveChase requires a target")
		}
		targetGUID := luaObjectGUID(args[0])
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			if targetGUID == 0 || targetGUID == motion.GUID {
				return nil, nil
			}
			var dist, angle float32
			if len(args) >= 2 {
				var err error
				if dist, err = luaGenericFloat32Arg(args, 1); err != nil {
					return nil, err
				}
			}
			if len(args) >= 3 {
				var err error
				if angle, err = luaGenericFloat32Arg(args, 2); err != nil {
					return nil, err
				}
			}
			s.server.motionMu.Lock()
			motion.ScriptFollowTargetGUID = 0
			motion.ScriptFollowDist = 0
			motion.ScriptFollowAngle = 0
			motion.ScriptChaseTargetGUID = targetGUID
			motion.ScriptChaseDist = dist
			motion.ScriptChaseAngle = angle
			motion.ChaseTargetKnown = false
			// ChaseMovementGenerator::Initialize (ChaseMovementGenerator
			// .cpp:79-85) sets INFORM_ENABLED on every install (DirectAdd
			// removes the same-priority old generator, MotionMaster
			// .cpp:1187), so a fresh MoveChase re-arms the arrival
			// inform/face latches instead of inheriting a consumed pair.
			motion.ChaseInformed = false
			motion.ChaseArrived = false
			s.server.motionMu.Unlock()
		}
		return nil, nil
	}
	// MoveFollow is UnitMethods::MoveFollow (UnitMethods.h:2214-2221), the
	// session-creature twin of the handler binding; a motion that no
	// longer resolves is a no-op.
	methods["MoveFollow"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("MoveFollow requires a target")
		}
		targetGUID := luaObjectGUID(args[0])
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			if targetGUID == 0 || targetGUID == motion.GUID {
				return nil, nil
			}
			var dist, angle float32
			if len(args) >= 2 {
				var err error
				if dist, err = luaGenericFloat32Arg(args, 1); err != nil {
					return nil, err
				}
			}
			if len(args) >= 3 {
				var err error
				if angle, err = luaGenericFloat32Arg(args, 2); err != nil {
					return nil, err
				}
			}
			s.server.motionMu.Lock()
			motion.ScriptChaseTargetGUID = 0
			motion.ScriptChaseDist = 0
			motion.ScriptChaseAngle = 0
			motion.ScriptFollowTargetGUID = targetGUID
			motion.FollowLastTargetKnown = false
			motion.ScriptFollowDist = dist
			motion.ScriptFollowAngle = angle
			motion.ScriptFollowInformed = false
			s.server.motionMu.Unlock()
		}
		return nil, nil
	}
	// MoveJump is UnitMethods::MoveJump (UnitMethods.h:2293-2310), the
	// session-creature twin of the handler binding; a motion that no
	// longer resolves is a no-op.
	methods["MoveJump"] = func(_ context.Context, args []any) ([]any, error) {
		x, err := luaGenericFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		y, err := luaGenericFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		z, err := luaGenericFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		zSpeed, err := luaGenericFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		maxHeight, err := luaGenericFloat32Arg(args, 4)
		if err != nil {
			return nil, err
		}
		var id uint32
		if len(args) >= 6 {
			if id, err = luaUint32Arg(args, 5); err != nil {
				return nil, err
			}
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.launchCreatureJumpSpline(motion, x, y, z, zSpeed, maxHeight, id)
		}
		return nil, nil
	}
	// GetMovementType is UnitMethods::GetMovementType
	// (UnitMethods.h:1430-1444), the session-creature twin of the
	// handler binding; a motion that no longer resolves reads IDLE.
	methods["GetMovementType"] = func(_ context.Context, _ []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return []any{s.server.creatureMovementType(motion)}, nil
		}
		return []any{uint32(movementGeneratorIdle)}, nil
	}
	// CallAssistance is Creature::CallAssistance (Creature.cpp:2402-2425)
	// through the engine's callCreatureAssistance funnel, the
	// session-creature twin of the handler binding. A motion that no
	// longer resolves is a no-op.
	methods["CallAssistance"] = func(ctx context.Context, _ []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.callCreatureAssistance(ctx, motion)
		}
		return nil, nil
	}

	// CallForHelp is Creature::CallForHelp (Creature.cpp:2432-2456) via
	// the callCreatureForHelp funnel, the session-creature twin of the
	// handler binding; a motion that no longer resolves is a no-op.
	methods["CallForHelp"] = func(ctx context.Context, args []any) ([]any, error) {
		radius, err := luaGenericFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.callCreatureForHelp(ctx, motion, radius)
		}
		return nil, nil
	}
	// HasSearchedAssistance is Creature::HasSearchedAssistance
	// (Creature.h:248), the session-creature twin of the handler
	// binding; a motion that no longer resolves reads false.
	methods["HasSearchedAssistance"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.AlreadySearchedAssistance
		}
		return false
	})
	// SetNoSearchAssistance is Creature::SetNoSearchAssistance
	// (Creature.h:247) through the motion lock, mirroring
	// SetNativeDisplayId's write-through shape; a despawned motion is
	// a silent no-op. Omitted argument defaults true, the Eluna
	// CHECKVAL default.
	methods["SetNoSearchAssistance"] = func(_ context.Context, args []any) ([]any, error) {
		val := true
		if len(args) >= 1 {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetNoSearchAssistance requires a bool")
			}
			val = b
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion != nil && motion.Entry == state.Entry {
			motion.AlreadySearchedAssistance = val
		}
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// GetRespawnDelay is Creature::GetRespawnDelay (Creature.h:262),
	// the session-creature twin of the handler binding: the
	// SetRespawnDelay override while known, else the
	// creature.spawntimesecs DB row.
	methods["GetRespawnDelay"] = func(ctx context.Context, _ []any) ([]any, error) {
		return []any{s.server.creatureRespawnDelaySeconds(ctx, state.Map, state.InstanceID, state.GUID)}, nil
	}
	// SetRespawnDelay is Creature::SetRespawnDelay (Creature.h:263)
	// through the motion lock, mirroring SetNativeDisplayId's
	// write-through shape; a despawned motion is a silent no-op. It
	// writes no DB row, matching C++.
	methods["SetRespawnDelay"] = func(_ context.Context, args []any) ([]any, error) {
		delay, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion != nil && motion.Entry == state.Entry {
			motion.RespawnDelaySec = delay
			motion.RespawnDelayKnown = true
		}
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// CanAssistTo is Creature::CanAssistTo (CreatureMethods.h:76-88,
	// Creature.cpp:2458-2496) via creatureCanAssistTo, the
	// session-creature twin of the handler binding. A motion that no
	// longer resolves reads false; unresolvable friend/enemy
	// arguments error, the Eluna CHECKOBJ twin.
	methods["CanAssistTo"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("CanAssistTo requires a friend and an enemy Unit")
		}
		friend := s.server.resolveAssistParty(args[0], state.Map, state.InstanceID)
		if !friend.ok {
			return nil, fmt.Errorf("CanAssistTo requires a friend Unit")
		}
		enemy := s.server.resolveAssistParty(args[1], state.Map, state.InstanceID)
		if !enemy.ok {
			return nil, fmt.Errorf("CanAssistTo requires an enemy Unit")
		}
		checkfaction := true
		if len(args) >= 3 && args[2] != nil {
			b, ok := args[2].(bool)
			if !ok {
				return nil, fmt.Errorf("CanAssistTo requires a bool checkFaction")
			}
			checkfaction = b
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{false}, nil
		}
		s.server.motionMu.Lock()
		faction, nonAggressive, health, evading, inCombat, unitFlags, flagsExtra, ownerGUID, charmerGUID := motion.Faction, !creatureIsSightAggressive(motion), motion.Health, motion.Evading, motion.InCombat, motion.UnitFlags, motion.FlagsExtra, motion.OwnerGUID, motion.CharmerGUID
		s.server.motionMu.Unlock()
		return []any{s.server.creatureCanAssistTo(faction, nonAggressive, health, evading, inCombat, unitFlags, flagsExtra, ownerGUID, charmerGUID, friend, enemy, checkfaction)}, nil
	}
	// SelectNearestTarget([dist[, playerOnly]]) is
	// Creature::SelectNearestTarget (Creature.cpp:2362-2372), the
	// session-creature twin of the handler binding; a motion that no
	// longer resolves reads nil.
	methods["SelectNearestTarget"] = func(_ context.Context, args []any) ([]any, error) {
		var dist float32
		if len(args) >= 1 && args[0] != nil {
			d, err := luaGenericFloat32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			dist = d
		}
		playerOnly := luaOptionalBoolArg(args, 1, false)
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{nil}, nil
		}
		guid, isPlayer := s.server.selectNearestTarget(motion, dist, playerOnly)
		return []any{s.server.luaNearestTargetObject(motion, guid, isPlayer)}, nil
	}
	// SelectNearestTargetInAttackDistance([dist]) is
	// Creature::SelectNearestTargetInAttackDistance
	// (Creature.cpp:2375-2388), the session-creature twin of the
	// handler binding; a motion that no longer resolves reads nil.
	methods["SelectNearestTargetInAttackDistance"] = func(ctx context.Context, args []any) ([]any, error) {
		var dist float32
		if len(args) >= 1 && args[0] != nil {
			d, err := luaGenericFloat32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			dist = d
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{nil}, nil
		}
		guid, isPlayer := s.server.selectNearestTargetInAttackDistance(ctx, motion, dist)
		return []any{s.server.luaNearestTargetObject(motion, guid, isPlayer)}, nil
	}
	// CanSwim is Creature::CanSwim (Creature.h:105), the
	// session-creature twin of the handler binding: template Swim or
	// pet (nonzero OwnerGUID). A motion that no longer resolves reads
	// the C++ missing-row default (true), like the stat-less motions.
	methods["CanSwim"] = luaNoArgs(func() any {
		return creatureCanSwimMotion(s.luaCreatureMotion(state.GUID, state.Entry))
	})
	// CanWalk is Creature::CanWalk (Creature.h:104), the
	// session-creature twin of the handler binding: template Ground
	// != None. A motion that no longer resolves reads the C++
	// missing-row default (true).
	methods["CanWalk"] = luaNoArgs(func() any {
		return creatureCanWalkMotion(s.luaCreatureMotion(state.GUID, state.Entry))
	})
	// IsInAccessiblePlaceFor is Unit::IsInAccessiblePlaceFor
	// (UnitMethods.h:104, Unit.cpp:3268), the session-creature twin
	// of the handler binding: receiver in water ? target CanSwim :
	// (target CanWalk || target CanFly), over the builder's snapshot
	// coords like the session IsInWater below. The target resolves
	// through accessiblePlaceTarget (CHECKOBJ<Creature> twin); when no
	// live motion resolves on the receiver's map/instance, the
	// s.luaCreatureMotion fallback runs (same map/instance lookup —
	// it ignores the arg entry — so it resolves nothing the primary
	// lookup missed) and an unresolvable target still errors.
	methods["IsInAccessiblePlaceFor"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("IsInAccessiblePlaceFor requires a Creature target")
		}
		swim, walk, fly, err := s.server.accessiblePlaceTarget(args[0], state.Map, state.InstanceID)
		if err != nil {
			if obj, ok := args[0].(*scripting.Object); ok && obj != nil && obj.Type == "Creature" {
				if guid := luaObjectGUID(obj); guid != 0 && s.server.findSessionByGUID(guid) == nil {
					entry, _ := objectUint32Field(obj, "Entry")
					if motion := s.luaCreatureMotion(guid, entry); motion != nil {
						s.server.motionMu.Lock()
						swim, walk, fly = creatureCanSwimMotion(motion), creatureCanWalkMotion(motion), creatureCanFlyMotion(motion)
						s.server.motionMu.Unlock()
						err = nil
					}
				}
			}
			if err != nil {
				return nil, err
			}
		}
		if s.server.mapUnitIsInWater(state.Map, state.X, state.Y, state.Z) {
			return []any{swim}, nil
		}
		return []any{walk || fly}, nil
	}
	// SetWaterWalk is Unit::SetWaterWalk (UnitMethods.h:1822,
	// Unit.cpp:13755), the session-creature twin of the handler
	// binding: the C++ no-op-on-unchanged early-out, the motion
	// WaterWalking latch, and the SMSG_SPLINE_MOVE_WATER_WALK /
	// LAND_WALK broadcast. A motion that no longer resolves is a
	// silent no-op (SetNativeDisplayId precedent).
	methods["SetWaterWalk"] = func(_ context.Context, args []any) ([]any, error) {
		enable := !(len(args) >= 1 && args[0] == false)
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetWaterWalking(motion, enable)
		return nil, nil
	}
	// SetHover is Creature::SetHover (Creature.cpp:3105), the
	// session-creature twin of the handler binding, via the shared
	// creatureSetHover helper. Eluna defaults enable to true
	// (CreatureMethods.h:1133). A motion that no longer resolves is a
	// silent no-op (SetWaterWalk precedent above).
	methods["SetHover"] = func(_ context.Context, args []any) ([]any, error) {
		enable := !(len(args) >= 1 && args[0] == false)
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetHover(motion, enable)
		return nil, nil
	}
	// SetFeatherFall is Unit::SetFeatherFall (Unit.cpp:13767), the
	// session-creature twin of the handler binding, via the shared
	// creatureSetFeatherFall helper. A motion that no longer resolves
	// is a silent no-op (SetWaterWalk precedent above).
	methods["SetFeatherFall"] = func(_ context.Context, args []any) ([]any, error) {
		enable := !(len(args) >= 1 && args[0] == false)
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetFeatherFall(motion, enable)
		return nil, nil
	}
	// SetDisableGravity is Creature::SetDisableGravity
	// (Creature.cpp:3023), the session-creature twin of the handler
	// binding, via creatureSetDisableGravity. Eluna CHECKVAL<bool>
	// has no default: missing/nil reads false (enable gravity).
	methods["SetDisableGravity"] = func(_ context.Context, args []any) ([]any, error) {
		disable := len(args) >= 1 && args[0] != nil && args[0] != false
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetDisableGravity(motion, disable)
		return nil, nil
	}
	// SetCanFly is Creature::SetCanFly (Creature.cpp:3063), the
	// session-creature twin of the handler binding, via
	// creatureSetCanFly. Default true (SmartAI.h:185).
	methods["SetCanFly"] = func(_ context.Context, args []any) ([]any, error) {
		enable := !(len(args) >= 1 && args[0] == false)
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetCanFly(motion, enable)
		return nil, nil
	}
	// SetSwim is Creature::SetSwim (Creature.cpp:3049), the
	// session-creature twin of the handler binding, via
	// creatureSetSwim. Default true (SmartAI.h:189).
	methods["SetSwim"] = func(_ context.Context, args []any) ([]any, error) {
		enable := !(len(args) >= 1 && args[0] == false)
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetSwim(motion, enable)
		return nil, nil
	}
	// CanStartAttack is Creature::CanStartAttack (Creature.cpp:1960-2004),
	// the session-creature twin of the handler binding. A motion that
	// no longer resolves reads false; an unresolvable target errors,
	// the Eluna CHECKOBJ twin.
	methods["CanStartAttack"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("CanStartAttack requires a Unit target")
		}
		target := s.server.creatureAttackTargetResolve(args[0], state.Map, state.InstanceID)
		if !target.ok {
			return nil, fmt.Errorf("CanStartAttack requires a Unit target")
		}
		force := true
		if len(args) >= 2 && args[1] != nil {
			b, ok := args[1].(bool)
			if !ok {
				return nil, fmt.Errorf("CanStartAttack requires a bool force")
			}
			force = b
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{false}, nil
		}
		return []any{s.server.creatureCanStartAttack(ctx, motion, target, force)}, nil
	}
	// FleeToGetAssistance is Creature::DoFleeToGetAssistance
	// (Creature.cpp:1031-1052), the session-creature twin of the
	// handler binding; a motion that no longer resolves is a no-op.
	methods["FleeToGetAssistance"] = func(ctx context.Context, _ []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.creatureFleeToGetAssistance(ctx, motion)
		}
		return nil, nil
	}
	// GetScriptId is Creature::GetScriptId (Creature.cpp:2872-2879),
	// the session-creature twin of the handler binding. The session
	// builder only returns live motions, so the template ScriptName
	// always resolves; see the registry comment for the numbering
	// delta vs C++'s sorted-store indices.
	methods["GetScriptId"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return scriptIDForName(motion.ScriptName)
		}
		return uint32(0)
	})
	// SetDeathState is Creature::setDeathState (Creature.cpp:2057-2153
	// over Unit::setDeathState, Unit.cpp:8901-8960) via
	// applyCreatureDeathState, the session-creature twin of the handler
	// binding; a motion that no longer resolves is a no-op.
	methods["SetDeathState"] = func(ctx context.Context, args []any) ([]any, error) {
		st, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if st > 4 {
			return nil, fmt.Errorf("SetDeathState requires a DeathState 0-4, got %d", st)
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.applyCreatureDeathState(ctx, motion, uint8(st))
		}
		return nil, nil
	}
	// IsInWater/IsUnderWater are Unit::IsInWater/IsUnderWater
	// (Unit.cpp:3276-3284) via the full-terrain liquid status, over the
	// builder's live-motion snapshot coords like its other reads.
	// IsUnderWater reads the Unit version (MAP_ALL_LIQUIDS, lava and
	// slime included), not the Map::IsUnderWater water-and-ocean-only
	// twin.
	methods["IsInWater"] = luaNoArgs(func() any {
		if s == nil || s.server == nil {
			return false
		}
		return s.server.mapUnitIsInWater(state.Map, state.X, state.Y, state.Z)
	})
	methods["IsUnderWater"] = luaNoArgs(func() any {
		if s == nil || s.server == nil {
			return false
		}
		return s.server.mapUnitIsUnderWater(state.Map, state.X, state.Y, state.Z)
	})
	// GetCorpseDelay / RemoveCorpse are the session-bound twins of the
	// handler-creature bindings (lua_creature_events.go): the rank-mapped
	// corpse-decay delay — replaced by the SMART_ACTION_SET_CORPSE_DELAY
	// (116) override while the motion carries one — and the direct
	// Creature::RemoveCorpse port in kill.go (a motion that no longer
	// resolves is a no-op there).
	methods["GetCorpseDelay"] = func(ctx context.Context, _ []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.motionMu.Lock()
			override, set := motion.CorpseDelayOverride, motion.CorpseDelayOverrideSet
			s.server.motionMu.Unlock()
			if set {
				return []any{override}, nil
			}
		}
		return []any{s.server.creatureCorpseDelaySeconds(ctx, state.Entry)}, nil
	}
	methods["RemoveCorpse"] = func(ctx context.Context, _ []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.removeCreatureCorpseNow(ctx, motion)
		}
		return nil, nil
	}
	// GetVehicleKit / IsOnVehicle are the session-creature twins of the
	// motion-creature arms in lua_creature_events.go (UnitMethods.h).
	// GetVehicle, GetVehicleBase and GetTransSeat ride the same motion
	// stamp (VehicleGUID / VehicleSeat) the IsOnVehicle arm reads.
	methods["GetVehicleKit"] = func(_ context.Context, _ []any) ([]any, error) {
		return []any{s.server.luaVehicleObject(state.Map, state.InstanceID, state.GUID)}, nil
	}
	methods["IsOnVehicle"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || motion.VehicleGUID == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.luaVehicleObject(state.Map, state.InstanceID, motion.VehicleGUID)}, nil
	}
	methods["GetVehicle"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || motion.VehicleGUID == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.luaVehicleObject(state.Map, state.InstanceID, motion.VehicleGUID)}, nil
	}
	methods["GetVehicleBase"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || motion.VehicleGUID == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.luaUnitObjectForGUID(state.Map, state.InstanceID, motion.VehicleGUID)}, nil
	}
	methods["GetTransSeat"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || motion.VehicleGUID == 0 {
			return []any{-1}, nil
		}
		return []any{int(motion.VehicleSeat)}, nil
	}
	methods["IsFullHealth"] = luaNoArgs(func() any { return state.MaxHealth > 0 && state.Health >= state.MaxHealth })
	hasNPCFlag := func(flag uint32) scripting.ObjectMethod {
		return luaNoArgs(func() any { return state.NPCFlags&flag != 0 })
	}
	methods["IsGossip"] = hasNPCFlag(0x00000001)
	methods["IsQuestGiver"] = hasNPCFlag(0x00000002)
	methods["IsVendor"] = hasNPCFlag(0x00000080)
	methods["IsTrainer"] = hasNPCFlag(0x00000070)
	methods["IsTaxi"] = hasNPCFlag(0x00002000)
	methods["IsSpiritHealer"] = hasNPCFlag(0x00004000)
	methods["IsSpiritGuide"] = hasNPCFlag(0x00008000)
	methods["IsSpiritService"] = hasNPCFlag(0x0000C000)
	methods["IsInnkeeper"] = hasNPCFlag(0x00010000) // UNIT_NPC_FLAG_INNKEEPER (UnitDefines.h:202); was 0x1000 (REPAIR)
	methods["IsAuctioneer"] = hasNPCFlag(0x00200000)
	methods["IsArmorer"] = hasNPCFlag(0x00001000)
	methods["IsBanker"] = hasNPCFlag(0x00020000)
	methods["IsBattleMaster"] = hasNPCFlag(0x00100000)
	methods["IsGuildMaster"] = hasNPCFlag(0x00040000)
	methods["IsTabardDesigner"] = hasNPCFlag(0x00080000)
	// GetClassMask/GetRaceMask are Unit::GetClassMask/GetRaceMask
	// (Unit.h:849/852): class from template unit_class, race 0 (the
	// creature race byte Creature::InitEntry never sets). IsPvPFlagged
	// is Unit::IsPvP (Unit.h:914) over the live motion bytes2 byte 1;
	// a despawned motion reads false.
	methods["GetClassMask"] = luaNoArgs(func() any { return unitClassRaceMask(state.Class) })
	methods["GetRaceMask"] = luaNoArgs(func() any { return uint32(0) })
	methods["IsPvPFlagged"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return false
		}
		return motion.PVPFlags&pvpFlagPvP != 0
	})
	// GetClassAsString is Unit::GetClassAsString (UnitMethods.h:1152):
	// ChrClasses Name[locale] for the template unit_class, nil on a
	// missing row. GetRaceAsString reads nil: the creature race byte
	// Creature::InitEntry never sets, so the C++ ChrRaces lookup for
	// race 0 finds no row either. GetControllerGUID/GetControllerGUIDS
	// are Unit::GetCharmerOrOwnerGUID (Unit.h:1170) and
	// WorldObject::GetCharmerOrOwnerOrOwnGUID (Object.cpp:2196) over
	// the live motion's charmer/owner; a motion that no longer
	// resolves reads 0 / the snapshot GUID.
	methods["GetClassAsString"] = func(_ context.Context, args []any) ([]any, error) {
		locale, err := dbcLocaleArg(args)
		if err != nil {
			return nil, err
		}
		name, err := s.server.dbcLocaleName("ChrClasses", state.Class, 4, locale)
		if err != nil {
			return nil, err
		}
		return []any{name}, nil
	}
	methods["GetRaceAsString"] = luaNoArgs(func() any { return nil })
	methods["GetControllerGUID"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return uint64(0)
		}
		return unitControllerGUID(motion.Charmed, motion.CharmerGUID, motion.OwnerGUID)
	})
	// GetCharmerGUID is Unit::GetCharmerGUID (Unit.h:1158):
	// UNIT_FIELD_CHARMEDBY, the motion's charmer slot; a despawned
	// motion reads 0 like the controller twin.
	methods["GetCharmerGUID"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return uint64(0)
		}
		return motion.CharmerGUID
	})
	// GetCharmGUID is Unit::GetCharmedGUID (Unit.h:1161) via the
	// shared instance scan for a motion charmed by this creature.
	methods["GetCharmGUID"] = luaNoArgs(func() any {
		return s.server.unitCharmedGUID(state.Map, state.InstanceID, state.GUID)
	})
	// GetCritterGUID is Unit::GetCritterGUID (Unit.h:1156): the
	// motion's critter slot, 0 unless a script set one.
	methods["GetCritterGUID"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return uint64(0)
		}
		return motion.CritterGUID
	})
	// SetCritterGUID is Unit::SetCritterGUID (UnitMethods.h:1908):
	// the motion critter-slot write, mirroring SetNativeDisplayId's
	// write-through shape; a despawned motion is a silent no-op.
	// No values broadcast: Go carries no creature UNIT_FIELD_CRITTER
	// leg, unlike the native-display field.
	methods["SetCritterGUID"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion == nil || motion.Entry != state.Entry {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		motion.CritterGUID = guid
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// GetMinionGUID is LuaUnit::GetPetGUID (LuaFunctions.cpp:283
	// registers GetMinionGUID to it, not to Unit::GetMinionGUID):
	// the m_SummonSlot[PET] read, here the live motion's PetGUID;
	// a motion that no longer resolves reads 0, the empty slot.
	methods["GetMinionGUID"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.PetGUID
		}
		return uint64(0)
	})
	// GetPetGUID is Unit::GetPetGUID (UnitMethods.h:680): the
	// m_SummonSlot[PET] read, same slot as GetMinionGUID above.
	methods["GetPetGUID"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.PetGUID
		}
		return uint64(0)
	})
	// SetPetGUID is Unit::SetPetGUID (UnitMethods.h:1806): the
	// m_SummonSlot[PET] write. LuaFunctions.cpp:331 registers
	// SetMinionGUID to this same C++ function, so both keys share
	// this closure. No pet object is created or dismissed here,
	// matching the C++ slot write; a despawned motion is a
	// silent no-op.
	setPetGUID := func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion == nil || motion.Entry != state.Entry {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		motion.PetGUID = guid
		s.server.motionMu.Unlock()
		return nil, nil
	}
	methods["SetPetGUID"] = setPetGUID
	methods["SetMinionGUID"] = setPetGUID
	// GetOwnerGUID is Unit::GetOwnerGUID (Unit.h:1147): the
	// UNIT_FIELD_SUMMONEDBY read, here the live motion's OwnerGUID
	// (the SetOwnerGUID write target); a motion that no longer
	// resolves reads 0, the DB-spawn default.
	methods["GetOwnerGUID"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motionOwnerGUID(motion)
		}
		return uint64(0)
	})
	// IsStopped is Unit::IsStopped (Unit.h:1557): !HasUnitState(
	// UNIT_STATE_MOVING), here the motion's spline-active Moving
	// flag (set at launch, cleared at arrival); a motion that no
	// longer resolves is not moving, so it reads stopped.
	methods["IsStopped"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return !motion.Moving
		}
		return true
	})
	// SetOwnerGUID is Unit::SetOwnerGUID (Unit.cpp:5971) via
	// setCreatureOwnerGUID; a despawned motion is a silent no-op.
	methods["SetOwnerGUID"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || motion.Entry != state.Entry {
			return nil, nil
		}
		s.server.setCreatureOwnerGUID(motion, guid)
		return nil, nil
	}
	// GetBaseSpellPower is Unit::GetBaseSpellPower (UnitMethods.h:743):
	// the PLAYER_FIELD_MOD_DAMAGE_DONE_POS + school field, which
	// creatures do not carry, so it reads 0. The school arg is still
	// validated like C++'s CHECKVAL, and school >= MAX_SPELL_SCHOOL
	// (7) reads nil like the player twin.
	methods["GetBaseSpellPower"] = func(_ context.Context, args []any) ([]any, error) {
		school, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if school >= 7 {
			return []any{nil}, nil
		}
		return []any{uint32(0)}, nil
	}
	// NearTeleport is Unit::NearTeleport (UnitMethods.h:2690) for
	// session creatures: the NearTeleportTo creature arm
	// (Unit.cpp:13332-13346) via the shared creatureNearTeleportTo
	// twin. All four CHECKVALs are required, as in C++; a motion that
	// no longer resolves reads a no-op (the helper re-resolves).
	methods["NearTeleport"] = func(ctx context.Context, args []any) ([]any, error) {
		x, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		y, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		z, err := luaFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		o, err := luaFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		if s.server == nil {
			return nil, nil
		}
		motion := s.server.findCreatureMotion(state.Map, state.InstanceID, state.GUID)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureNearTeleportTo(ctx, motion, x, y, z, o)
		return nil, nil
	}
	// stopSessionCreatureMotion is the session-creature twin of the
	// handler StopMoving (Unit::StopMoving, Unit.cpp:10499-10511):
	// halt at the current position with the MonsterMoveStop
	// broadcast, no-op when not moving or when the motion no longer
	// resolves. MoveStop (UnitMethods.h:2131-2136), MoveClear and
	// MoveExpire (TRINITY MotionMaster::Clear(), UnitMethods.h:2142-2172)
	// and MoveIdle (UnitMethods.h:2174-2178) all collapse to it: Go
	// has no movement-generator stack and nothing resumes motion
	// after a halt, so the four are observationally identical here.
	// Threat, TargetGUID and InCombat are untouched by every leg.
	stopSessionCreatureMotion := func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion == nil || motion.Entry != state.Entry || !motion.Moving {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		phase := motion.PhaseMask
		transportGUID := motion.TransportGUID
		x, y, z := motion.X, motion.Y, motion.Z
		motion.Moving = false
		s.server.motionMu.Unlock()
		s.server.broadcastMonsterMoveStopInInstance(mapID, instanceID, guid, x, y, z, phase, transportGUID)
		return nil, nil
	}
	methods["MoveStop"] = stopSessionCreatureMotion
	methods["MoveClear"] = stopSessionCreatureMotion
	methods["MoveExpire"] = stopSessionCreatureMotion
	methods["MoveIdle"] = stopSessionCreatureMotion
	// ClearInCombat is Unit::ClearInCombat (UnitMethods.h:2521-2524,
	// Unit.h:1052) -> CombatManager::EndAllCombat: the session-creature
	// twin of the handler binding — flag clear, own threat wipe and
	// cross-list removal plus the threat-clear broadcast, with no
	// AttackStop, interrupt or target drop (C++ clears no attack
	// state here). A despawned motion is a silent no-op. DELTAS: the
	// per-ref both-sides flag update has no Go ref model, so
	// attackers keep a stale InCombat until their own teardown;
	// JustExitedCombat has no twin here.
	methods["ClearInCombat"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion == nil || motion.Entry != state.Entry {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		motion.InCombat = false
		if motion.ThreatMgr != nil {
			motion.ThreatMgr.ClearThreat()
		}
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
		s.server.motionMu.Unlock()
		s.server.removeThreatVictimFromAllLists(mapID, instanceID, guid)
		s.server.broadcastThreatClearInInstance(mapID, instanceID, x, y, z, guid, phase)
		return nil, nil
	}
	methods["GetControllerGUIDS"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return state.GUID
		}
		if controller := unitControllerGUID(motion.Charmed, motion.CharmerGUID, motion.OwnerGUID); controller != 0 {
			return controller
		}
		return state.GUID
	})
	methods["IsServiceProvider"] = luaNoArgs(func() any {
		// Live motion read (Unit.cpp:8420 mask 0x003FE090): a
		// held object must see later SetNPCFlags writes.
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.NPCFlags&0x003FE090 != 0
		}
		return state.NPCFlags&0x003FE090 != 0
	})
	// GetMountId is Unit::GetMountID (Unit.h:933): the
	// UNIT_FIELD_MOUNTDISPLAYID read over the live motion Mount slot;
	// a motion that no longer resolves reads 0.
	methods["GetMountId"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return uint32(0)
		}
		return motion.Mount
	})
	methods["IsInCombat"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		return motion != nil && motion.InCombat
	})
	methods["GetVictim"] = func(ctx context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || motion.TargetGUID == 0 {
			return []any{nil}, nil
		}
		if player := s.server.findPlayer(motion.TargetGUID); player != nil {
			return []any{player}, nil
		}
		if creature := s.luaCreature(ctx, motion.TargetGUID); creature != nil {
			return []any{creature}, nil
		}
		return []any{nil}, nil
	}
	// GetStandState/IsStandState are Unit::GetStandState (Unit.h:921)
	// and Unit::IsStandState (Unit.cpp:10551) over the live motion's
	// StandState, the handler twins' field (lua_creature_events.go);
	// a motion that no longer resolves reads the standing default.
	// The player surface already carries the same pair.
	methods["GetStandState"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return uint8(0)
		}
		return motion.StandState
	})
	methods["IsStandState"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return true
		}
		return unitIsStandState(motion.StandState)
	})
	// IsSitState is Unit::IsSitState (Unit.cpp:10542-10549) over the
	// live motion's StandState, the handler twin's predicate
	// (lua_creature_events.go); a motion that no longer resolves
	// reads the standing default.
	methods["IsSitState"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return false
		}
		return unitIsSitState(motion.StandState)
	})
	// IsMounted is Unit::IsMounted (Unit.cpp): the UNIT_FLAG_MOUNT
	// bit over the live motion flags, the handler twin's read; a
	// motion that no longer resolves falls back to the template
	// flags this snapshot was built from.
	methods["IsMounted"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return state.UnitFlags&0x08000000 != 0
		}
		return motion.UnitFlags&0x08000000 != 0
	})
	// IsRooted is Unit::IsRooted (UnitMethods.h, Trinity arm) over
	// the live motion's ScriptRooted slot, the handler twin's read;
	// a motion that no longer resolves reads false.
	methods["IsRooted"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		return motion != nil && motion.ScriptRooted
	})
	// IsStunned is Unit::IsStunned over the live motion's
	// ScriptStunned slot, the handler twin's read (IsRooted twin);
	// a motion that no longer resolves reads false.
	methods["IsStunned"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		return motion != nil && motion.ScriptStunned
	})
	// GetSpeed/GetSpeedRate are the session-creature twins of the
	// handler bindings (Unit.cpp:8811-8814 / Unit.h:1543), all 9
	// UnitMoveTypes over the live motion. A motion that no longer
	// resolves reads the bases / rate 1.0.
	methods["GetSpeed"] = func(_ context.Context, args []any) ([]any, error) {
		mt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if mt >= 9 {
			return nil, fmt.Errorf("GetSpeed requires a valid UnitMoveType, got %d", mt)
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{creatureBaseMoveSpeeds[mt]}, nil
		}
		return []any{s.server.creatureSpeedAbsolute(motion, int(mt))}, nil
	}
	methods["GetSpeedRate"] = func(_ context.Context, args []any) ([]any, error) {
		mt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if mt >= 9 {
			return nil, fmt.Errorf("GetSpeedRate requires a valid UnitMoveType, got %d", mt)
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{float32(1)}, nil
		}
		return []any{s.server.creatureSpeedRate(motion, int(mt))}, nil
	}
	// SetStandState is Unit::SetStandState (Unit.cpp:10557) over the
	// live motion's StandState + Known flag, the handler twin's
	// write (same 0-9 validation, same spawn-record overlay effect);
	// a motion that no longer resolves is a silent no-op, the
	// SetName precedent.
	methods["SetStandState"] = func(_ context.Context, args []any) ([]any, error) {
		st, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if st > 9 {
			return nil, fmt.Errorf("SetStandState requires a UNIT_STAND_STATE 0-9, got %d", st)
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetStandState(motion, uint8(st))
		return nil, nil
	}
	// SetSheath is Unit::SetSheath (Unit.h:903) over the live
	// motion's SheathState + Known flag, the handler twin's write
	// (same 0-2 validation, same spawn-record overlay effect).
	methods["SetSheath"] = func(_ context.Context, args []any) ([]any, error) {
		st, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if st > 2 {
			return nil, fmt.Errorf("SetSheath requires a SHEATH_STATE 0-2, got %d", st)
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion.SheathState = uint8(st)
		motion.SheathStateKnown = true
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// EmoteState is the Lua CreatureMethods::EmoteState
	// SetUInt32Value twin over the live motion's EmoteState + Known
	// flag, the handler twin's write (which broadcasts nothing).
	methods["EmoteState"] = func(_ context.Context, args []any) ([]any, error) {
		st, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion.EmoteState = st
		motion.EmoteStateKnown = true
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// SetRooted is Unit::SetControlled(apply, UNIT_STATE_ROOT)
	// (Unit.cpp:11484-11564) over the live motion, the handler twin's
	// write through the SetRooted body (unit_control.go): the root
	// packet and spline stop on apply, the stun-gated unroot on clear,
	// and the aura / vehicle / movement-template re-checks on clear.
	// The ROOT gate slot rides the dispatch (creatureUnitStateAdd).
	methods["SetRooted"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("SetRooted requires a bool, got no args")
		}
		rooted, ok := args[0].(bool)
		if !ok {
			return nil, fmt.Errorf("SetRooted requires a bool")
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.setControlledCreature(motion, rooted, unitStateRoot)
		return nil, nil
	}
	// SetStunned is Unit::SetControlled(apply, UNIT_STATE_STUNNED)
	// (Unit.cpp:11484-11564) over the live motion, the handler twin's
	// write through the SetStunned body (unit_control.go): the
	// UNIT_FLAG_STUNNED write, target clear/restore, spline stop,
	// SMSG_SPLINE_MOVE_ROOT/UNROOT, and the CastStop-on-apply leg.
	// The STUNNED gate slot rides the dispatch
	// (creatureUnitStateAdd).
	methods["SetStunned"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("SetStunned requires a bool, got no args")
		}
		stunned, ok := args[0].(bool)
		if !ok {
			return nil, fmt.Errorf("SetStunned requires a bool")
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.setControlledCreature(motion, stunned, unitStateStunned)
		return nil, nil
	}
	// Mount/Dismount are LuaUnit::Mount/Dismount (UnitMethods.h:2007/
	// 2020) through the shared creatureMount/creatureDismount
	// (lua_creature_events.go): display + UNIT_FLAG_MOUNT + interrupt
	// strips, SMSG_DISMOUNT on dismount, then the mounted-aura strip.
	methods["Mount"] = func(_ context.Context, args []any) ([]any, error) {
		displayID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureMount(motion, displayID)
		return nil, nil
	}
	methods["Dismount"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		mounted := motion.UnitFlags&unitFlagMount != 0
		s.server.motionMu.Unlock()
		if !mounted {
			return nil, nil
		}
		s.server.creatureDismount(motion)
		s.server.removeCreatureAurasByType(creatureAuraKeyForMotion(motion), spellAuraMounted)
		return nil, nil
	}
	// SetFacingTo/SetFacing/SetFacingToObject are the session-creature
	// twins of the handler bindings (UnitMethods.h:1766-1783): the
	// orientation slot write plus the in-place broadcastMonsterMove
	// turn packet. The broadcast arm is a pure Server method over the
	// session list (creatures.go:869), so it reaches every session
	// receiver from s.server exactly as from the handler surface.
	// force defaults true in C++ (Unit.h:1135-1136).
	methods["SetFacingTo"] = func(_ context.Context, args []any) ([]any, error) {
		ori, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetFacingTo(motion, ori, true)
		return nil, nil
	}
	methods["SetFacing"] = methods["SetFacingTo"]
	methods["SetFacingToObject"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("SetFacingToObject requires a WorldObject target")
		}
		target, ok := args[0].(*scripting.Object)
		if !ok || target == nil {
			return nil, fmt.Errorf("SetFacingToObject requires a WorldObject target")
		}
		tx, ok := objectFloat32Field(target, "X")
		if !ok {
			return nil, fmt.Errorf("SetFacingToObject requires a WorldObject target with a position")
		}
		ty, ok := objectFloat32Field(target, "Y")
		if !ok {
			return nil, fmt.Errorf("SetFacingToObject requires a WorldObject target with a position")
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetFacingToObject(motion, tx, ty, true)
		return nil, nil
	}
	// SetSpeed/SetSpeedRate/UpdateSpeed are the session-creature
	// twins of the handler bindings (UnitMethods.h:1532-1546 rate
	// form, all 9 UnitMoveTypes; Unit.cpp:8823 store-0; UpdateSpeed
	// overwrites the script slot for its type). A motion that no
	// longer resolves is a silent no-op.
	setSpeedRate := func(_ context.Context, args []any) ([]any, error) {
		mt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if mt >= 9 {
			return nil, fmt.Errorf("SetSpeedRate requires a valid UnitMoveType, got %d", mt)
		}
		rate, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.setCreatureSpeedRate(motion, int(mt), rate)
		return nil, nil
	}
	methods["SetSpeed"] = setSpeedRate
	methods["SetSpeedRate"] = setSpeedRate
	methods["UpdateSpeed"] = func(_ context.Context, args []any) ([]any, error) {
		mt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if mt >= 9 {
			return nil, fmt.Errorf("UpdateSpeed requires a valid UnitMoveType, got %d", mt)
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.updateCreatureSpeed(motion, int(mt))
		return nil, nil
	}
	// SetSanctuary is the session-creature twin of the handler binding
	// (UnitMethods.h:1892-1906): the PVPFlags sanctuary bit plus the
	// true-leg CombatStop() + CombatStopWithPets() teardown —
	// attack-stop broadcast, visual-target clear, LEAVE_COMBAT aura
	// strip on the flip, attacker removal, threat sweep, threat-clear
	// broadcast, and the per-minion CombatStop(false) leg — all Server
	// methods, reachable from s.server. The false leg only clears the
	// flag, per C++.
	methods["SetSanctuary"] = func(_ context.Context, args []any) ([]any, error) {
		apply := true
		if len(args) >= 1 {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetSanctuary requires a boolean")
			}
			apply = b
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		if apply {
			motion.PVPFlags |= pvpFlagSanctuary
		} else {
			motion.PVPFlags &^= pvpFlagSanctuary
		}
		motion.PVPFlagsKnown = true
		var victim uint64
		var mapID, instanceID uint32
		var guid uint64
		var x, y, z float32
		var phase uint32
		var wasInCombat bool
		if apply {
			victim = motion.TargetGUID
			wasInCombat = motion.InCombat
			motion.TargetGUID = 0
			motion.MeleeAttackSuppressed = false
			motion.AlreadyCallAssistance = false
			motion.AssistAt = time.Time{}
			motion.AssistVictim = 0
			motion.Assistants = nil
			motion.AssistQueue = nil
			motion.InCombat = false
			if motion.ThreatMgr != nil {
				motion.ThreatMgr.ClearThreat()
			}
			mapID, instanceID, guid = motion.Map, motion.InstanceID, motion.GUID
			x, y, z = motion.X, motion.Y, motion.Z
			phase = motion.PhaseMask
		}
		s.server.motionMu.Unlock()
		if apply {
			if victim != 0 {
				stopPkt := buildAttackStop(guid, victim, false)
				s.server.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, mapID, instanceID, x, y, z, phase)
			}
			s.server.clearCreatureVisualTarget(motion)
			if wasInCombat {
				s.server.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagLeaveCombat)
			}
			s.server.removeCreatureAttackers(mapID, instanceID, guid)
			s.server.removeThreatVictimFromAllLists(mapID, instanceID, guid)
			s.server.broadcastThreatClearInInstance(mapID, instanceID, x, y, z, guid, phase)
			s.server.stopControlledCreatureAttacks(mapID, instanceID, guid, false)
		}
		return nil, nil
	}
	// IsCharmed is the session-creature twin of the handler binding
	// (UnitMethods.h:376): the live motion Charmed flag, set by the
	// charm/uncharm twins, not the CharmerGUID snapshot.
	methods["IsCharmed"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return false
		}
		s.server.motionMu.Lock()
		defer s.server.motionMu.Unlock()
		return motion.Charmed
	})
	// IsPossessedByPlayer is the session-creature twin of the handler
	// binding (lua_creature_events.go): Unit::isPossessedByPlayer
	// (Unit.cpp:6405-6408) — UNIT_STATE_POSSESSED (motion.Possessed,
	// CHARM_TYPE_POSSESS only) with a player charmer. Narrower than
	// IsCharmed: priest Mind Control is a charm, not a possess.
	methods["IsPossessedByPlayer"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return false
		}
		s.server.motionMu.Lock()
		defer s.server.motionMu.Unlock()
		return motion.Possessed && procActorIsPlayerGUID(motion.CharmerGUID)
	})
	// GetFaction is the session-creature twin of the handler binding
	// (UnitMethods.h:1222): the live motion faction-template slot,
	// initialized from the template faction at spawn and rewritten
	// by the SetFaction twin below.
	methods["GetFaction"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return uint32(0)
		}
		s.server.motionMu.Lock()
		defer s.server.motionMu.Unlock()
		return motion.Faction
	})
	// SetFaction is the session-creature twin of the handler binding
	// (UnitMethods.h:1553): the motion faction slot plus the
	// UNIT_FIELD_FACTIONTEMPLATE broadcast, so faction-flip arms
	// take real effect at aggro and targeting time.
	methods["SetFaction"] = func(_ context.Context, args []any) ([]any, error) {
		faction, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion.Faction = faction
		motion.FactionKnown = true
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		s.server.motionMu.Unlock()
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
			map[int]uint32{unitFieldFaction: faction})
		return nil, nil
	}
	// AttackStop is Unit::AttackStop (Unit.cpp:5763) for session
	// creatures, following the player twin's C++-checked shape: the
	// current victim is dropped, AlreadyCallAssistance resets, the
	// SMSG_ATTACK_STOP packet goes to the instance, and the return
	// reports whether an attack was running. DELTA: the effective
	// handler binding (the later of its two definitions) keeps
	// TargetGUID and returns nil; this twin drops it, matching C++
	// and the player twin — the handler divergence is recorded, not
	// silently inherited.
	methods["AttackStop"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{false}, nil
		}
		s.server.motionMu.Lock()
		victim := motion.TargetGUID
		if victim == 0 {
			s.server.motionMu.Unlock()
			return []any{false}, nil
		}
		motion.TargetGUID = 0
		motion.MeleeAttackSuppressed = false
		motion.AlreadyCallAssistance = false
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
		s.server.motionMu.Unlock()
		stopPkt := buildAttackStop(guid, victim, false)
		s.server.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, mapID, instanceID, x, y, z, phase)
		s.server.clearCreatureVisualTarget(motion)
		return []any{true}, nil
	}
	// GetAttackers/GetAttackerForHelper session-creature twins of the
	// handler/player arms (Unit::getAttackers / getAttackerForHelper,
	// Unit.cpp:5627-5647).
	methods["GetAttackers"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return []any{[]any{}}, nil
		}
		out := make([]any, 0)
		for _, attackerGUID := range s.server.attackersOf(motion.Map, motion.InstanceID, motion.GUID) {
			if obj := s.server.luaUnitObjectForGUID(motion.Map, motion.InstanceID, attackerGUID); obj != nil {
				out = append(out, obj)
			}
		}
		return []any{out}, nil
	}
	methods["GetAttackerForHelper"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return []any{nil}, nil
		}
		guid := s.server.attackerForHelper(motion.Map, motion.InstanceID, motion.GUID)
		if guid == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.luaUnitObjectForGUID(motion.Map, motion.InstanceID, guid)}, nil
	}
	// SetDisplayId is the session-creature twin of the handler binding
	// (UnitMethods.h:1742, Creature.cpp:3216): the motion display slot
	// plus the model-info bounding-radius/combat-reach fold at the
	// live scale, broadcast as values updates.
	methods["SetDisplayId"] = func(ctx context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.setMotionDisplayID(ctx, motion, id)
		return nil, nil
	}

	// SetLevel is the session-creature twin of the handler binding
	// (UnitMethods.h:1569, Unit.cpp:9539): the UNIT_FIELD_LEVEL write
	// and broadcast; no stat recompute runs, creature stats come
	// from the template, not the level field. Eluna rejects levels
	// below 1 (UnitMethods.h:1573-1574).
	methods["SetLevel"] = func(_ context.Context, args []any) ([]any, error) {
		level, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if level < 1 || level > 255 {
			return nil, fmt.Errorf("SetLevel requires a level 1-255, got %d", level)
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion.Level = level
		motion.LevelKnown = true
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		s.server.motionMu.Unlock()
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
			map[int]uint32{unitFieldLevel: level})
		return nil, nil
	}
	// SetMaxHealth is the session-creature twin of the handler binding
	// (UnitMethods.h:1605): 0 clamps to 1, the current health clamps
	// down with it, both fields broadcast.
	methods["SetMaxHealth"] = func(_ context.Context, args []any) ([]any, error) {
		maxHealth, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if maxHealth == 0 {
			maxHealth = 1
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion.MaxHealth = maxHealth
		updates := map[int]uint32{unitFieldMaxHealth: maxHealth}
		if motion.Health > maxHealth {
			motion.Health = creatureSetHealthGuard(motion.DeathState, maxHealth)
			updates[unitFieldHealth] = motion.Health
		}
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		s.server.motionMu.Unlock()
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, updates)
		return nil, nil
	}
	// SetPower is Unit::SetPower (Unit.cpp:9616-9652) via Eluna
	// (UnitMethods.h:1632) for session creatures: (amount, type = -1
	// for the current power), domain 0-6. The unchanged early-return
	// precedes the clamp; the write broadcasts the update field and
	// SMSG_POWER_UPDATE.
	methods["SetPower"] = func(_ context.Context, args []any) ([]any, error) {
		amt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		power := motion.PowerType
		s.server.motionMu.Unlock()
		if len(args) >= 2 && args[1] != nil {
			value, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if value < -1 || value >= 7 {
				return nil, fmt.Errorf("power type %d is invalid", value)
			}
			if value >= 0 {
				power = uint32(value)
			}
		}
		if power >= 7 {
			power = 0
		}
		s.server.motionMu.Lock()
		if motion.Powers[power] == amt {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		if amt > motion.MaxPowers[power] {
			amt = motion.MaxPowers[power]
		}
		motion.Powers[power] = amt
		if power == 0 {
			motion.Mana = amt
		} else if power == 4 {
			motion.Happiness = amt
		}
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
		s.server.motionMu.Unlock()
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
			map[int]uint32{unitFieldPower1 + int(power): amt})
		s.server.sendCreaturePowerUpdate(mapID, instanceID, guid, x, y, z, phase, power, amt)
		return nil, nil
	}
	// GetTotalAttackPowerValue([attackType]) is Unit::GetTotalAttackPowerValue
	// (Unit.cpp:9507-9521) for session creatures: RANGED_ATTACK (2)
	// reads the ranged load fields (creatureRangedAttackPower, the
	// Guardian ranged early-return twin); BASE/OFF take the melee
	// fields — the guardian composition for pets/guardians, the wild
	// classlevelstats twin otherwise (combat.go:5035-5047 branch).
	methods["GetTotalAttackPowerValue"] = func(ctx context.Context, args []any) ([]any, error) {
		attackType, err := luaOptionalUint32Arg(args, 0, 0)
		if err != nil {
			return nil, err
		}
		if attackType > 2 {
			return nil, fmt.Errorf("attack type %d is invalid", attackType)
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{float64(0)}, nil
		}
		if attackType == 2 {
			return []any{s.server.creatureRangedAttackPower(ctx, motion)}, nil
		}
		if motion.IsGuardian || motionIsPet(motion) {
			owner := s.server.findSessionByGUID(motion.OwnerGUID)
			total, _, _, _ := s.server.petGuardianAttackPower(owner, motion)
			return []any{total}, nil
		}
		return []any{s.server.creatureBaseAttackPower(ctx, motion)}, nil
	}
	// ModifyPower is Unit::ModifyPower (UnitMethods.h:1662) for
	// session creatures: (delta, type = -1), clamped to 0..max, no
	// return value — C++-exact, like the player twin.
	methods["ModifyPower"] = func(_ context.Context, args []any) ([]any, error) {
		delta, err := luaInt64Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		power := motion.PowerType
		s.server.motionMu.Unlock()
		if len(args) >= 2 && args[1] != nil {
			value, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if value < -1 || value >= 7 {
				return nil, fmt.Errorf("power type %d is invalid", value)
			}
			if value >= 0 {
				power = uint32(value)
			}
		}
		if power >= 7 {
			power = 0
		}
		s.server.motionMu.Lock()
		next := int64(motion.Powers[power]) + delta
		if next < 0 {
			next = 0
		}
		if next > int64(motion.MaxPowers[power]) {
			next = int64(motion.MaxPowers[power])
		}
		changed := uint32(next) != motion.Powers[power]
		motion.Powers[power] = uint32(next)
		if power == 0 {
			motion.Mana = uint32(next)
		} else if power == 4 {
			motion.Happiness = uint32(next)
		}
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
		s.server.motionMu.Unlock()
		if changed {
			s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
				map[int]uint32{unitFieldPower1 + int(power): uint32(next)})
			s.server.sendCreaturePowerUpdate(mapID, instanceID, guid, x, y, z, phase, power, uint32(next))
		}
		return nil, nil
	}
	// SetMaxPower is Unit::SetMaxPower (Unit.cpp:9654-9678) for
	// session creatures: (type = -1, amount), nil type reading the
	// current power; when the new max drops below the current power,
	// SetPower clamps the current down (Unit.cpp:9676-9677).
	methods["SetMaxPower"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("SetMaxPower requires a power type and amount")
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		power := motion.PowerType
		s.server.motionMu.Unlock()
		if args[0] != nil {
			value, err := luaInt64Arg(args, 0)
			if err != nil {
				return nil, err
			}
			if value < -1 || value >= 7 {
				return nil, fmt.Errorf("power type %d is invalid", value)
			}
			if value >= 0 {
				power = uint32(value)
			}
		}
		if power >= 7 {
			power = 0
		}
		amt, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		s.server.motionMu.Lock()
		motion.MaxPowers[power] = amt
		updates := map[int]uint32{unitFieldMaxPower1 + int(power): amt}
		clamped := false
		if motion.Powers[power] > amt {
			motion.Powers[power] = amt
			clamped = true
			if power == 0 {
				motion.Mana = amt
			} else if power == 4 {
				motion.Happiness = amt
			}
			updates[unitFieldPower1+int(power)] = amt
		}
		if power == 0 {
			motion.MaxMana = amt
		}
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
		s.server.motionMu.Unlock()
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, updates)
		if clamped {
			s.server.sendCreaturePowerUpdate(mapID, instanceID, guid, x, y, z, phase, power, amt)
		}
		return nil, nil
	}
	// SetPowerType is Unit::SetPowerType (Unit.cpp:5523-5569) via
	// Eluna (UnitMethods.h:1721) for session creatures: the
	// handler twin's leg over the re-resolved motion (silent no-op
	// when gone), domain 0-6 like the handler twin.
	// The early return on an unchanged type, the
	// GetCreatePowerValue max legs (Unit.cpp:9679-9701: ENERGY
	// 100, RAGE 1000, FOCUS 100 / HAPPINESS 1050000 for hunter pets (0 otherwise),
	// RUNIC 1000, RUNE 0; MANA
	// keeps its banked spawn mana, Creature::UpdateMaxPower's
	// modifier legs unmodeled), and the current-power legs (RAGE
	// resets to 0, FOCUS fills to max, others keep their
	// own stored value) all mirror the handler twin.
	methods["SetPowerType"] = func(_ context.Context, args []any) ([]any, error) {
		powerType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if powerType >= 7 {
			return nil, fmt.Errorf("power type %d is invalid", powerType)
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		if motion.PowerType == powerType {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		motion.PowerType = powerType
		updates := map[int]uint32{}
		// UNIT_FIELD_BYTES_0 power-type byte (Unit.cpp:5528): broadcast
		// it, or nearby clients keep the old power-bar type until
		// recreate. Race/gender read 0 for creatures (pet precedent).
		updates[unitFieldBytes0] = motion.UnitClass<<8 | powerType<<24
		switch powerType {
		case 3: // POWER_ENERGY
			motion.MaxPowers[powerType] = 100
			motion.BaseMaxPowers[powerType] = 100
			updates[unitFieldMaxPower1+int(powerType)] = 100
		case 1: // POWER_RAGE
			motion.MaxPowers[powerType] = 1000
			motion.BaseMaxPowers[powerType] = 1000
			updates[unitFieldMaxPower1+int(powerType)] = 1000
			motion.Powers[powerType] = 0
			updates[unitFieldPower1+int(powerType)] = 0
		case 2: // POWER_FOCUS
			focusMax := getCreatePowerValue(2, motion.PetType == petTypeHunter, 0)
			motion.MaxPowers[powerType] = focusMax
			motion.BaseMaxPowers[powerType] = focusMax
			updates[unitFieldMaxPower1+int(powerType)] = focusMax
			motion.Powers[powerType] = focusMax
			updates[unitFieldPower1+int(powerType)] = focusMax
		case 4: // POWER_HAPPINESS
			happinessMax := getCreatePowerValue(4, motion.PetType == petTypeHunter, 0)
			motion.MaxPowers[powerType] = happinessMax
			motion.BaseMaxPowers[powerType] = happinessMax
			updates[unitFieldMaxPower1+int(powerType)] = happinessMax
		case 5: // POWER_RUNE
			motion.MaxPowers[powerType] = 0
			motion.BaseMaxPowers[powerType] = 0
			updates[unitFieldMaxPower1+int(powerType)] = 0
		case 6: // POWER_RUNIC_POWER
			motion.MaxPowers[powerType] = 1000
			motion.BaseMaxPowers[powerType] = 1000
			updates[unitFieldMaxPower1+int(powerType)] = 1000
		}
		// SetMaxPower clamps current down (Unit.cpp:9675-9676).
		if motion.Powers[powerType] > motion.MaxPowers[powerType] {
			motion.Powers[powerType] = motion.MaxPowers[powerType]
			updates[unitFieldPower1+int(powerType)] = motion.Powers[powerType]
		}
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		s.server.motionMu.Unlock()
		if len(updates) > 0 {
			s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, updates)
		}
		return nil, nil
	}
	// GetPowerType is Unit::GetPowerType for session creatures: the
	// live motion type, not the generic fallback's missing-field 0
	// (this builder's Fields carry no PowerType, so the fallback
	// always read 0 here); a motion that no longer resolves reads
	// 0. This readback is what lets a script verify a SetPowerType
	// call on the same object.
	methods["GetPowerType"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.motionMu.Lock()
			defer s.server.motionMu.Unlock()
			return motion.PowerType
		}
		return uint32(0)
	})
	// RemoveAllAuras is Unit::RemoveAllAuras (Unit.cpp:4282) for
	// session creatures: the full strip through the remove funnel
	// (removeAllCreatureAuras), over the motion's aura key.
	methods["RemoveAllAuras"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.removeAllCreatureAuras(creatureAuraKeyForMotion(motion))
		return nil, nil
	}
	// RemoveAllAurasExceptType(type1[, type2]) is
	// Unit::RemoveAllAurasExceptType (Unit.cpp:4397-4418) for session
	// creatures: the applied strip plus the owned loop, both with
	// AURA_REMOVE_BY_DEFAULT; the second type is optional (0 never
	// matches), mirroring the 1-type overload. The handler-creature
	// twin lives in lua_creature_events.go.
	methods["RemoveAllAurasExceptType"] = func(_ context.Context, args []any) ([]any, error) {
		type1, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		type2, err := luaOptionalUint32Arg(args, 1, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.removeCreatureAurasExceptTypes(creatureAuraKeyForMotion(motion), type1, type2)
		return nil, nil
	}
	// Kill is Unit::Kill (UnitMethods.h:2899, Unit.cpp:11153) for
	// session creatures: the killer is this creature, the target is
	// the argument — C++-exact, like the player twin, not the
	// handler twin's receiver-as-victim idiom. A player victim takes
	// the lethal sequence with the creature's charmer/owner session
	// as the reward player (nil for a wild creature: no honorable
	// credit, non-PvP death) plus the creature-killer branch arms
	// (TargetDied, KilledByCreature, KILL); a cross-map killer is
	// nulled (Unit.cpp:11159-11160) and credits nothing. An
	// already-dead victim is the C++ early return. A creature victim
	// takes the insta-kill
	// funnel, which fires the Died chain itself — no absorb soak,
	// unlike the player twin's DealDamage leg.
	methods["Kill"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("Kill requires a target")
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return nil, fmt.Errorf("Kill requires a target unit")
		}
		durLoss := luaOptionalBoolArg(args, 1, true)
		killer := s.luaCreatureMotion(state.GUID, state.Entry)
		if killer == nil {
			return nil, nil
		}
		if victimSess := s.server.findSessionByGUID(targetGUID); victimSess != nil && victimSess.player != nil {
			if victimSess.player.Health == 0 {
				return nil, nil
			}
			victimSess.player.Health = 0
			victimSess.sendPlayerUpdate()
			// Unit::Kill nulls a cross-map attacker
			// (Unit.cpp:11159-11160): no criteria, no reward player.
			var ownerSess *session
			if killer.Map == victimSess.player.Map && killer.InstanceID == victimSess.player.InstanceID {
				// Unit::Kill (Unit.cpp:11461): a creature killer
				// credits the KILLED_BY_CREATURE criteria ahead of
				// the kill, like the melee/spell sites, and its
				// charmer/owner is the reward player
				// (Unit.cpp:11164).
				victimSess.updateAchievementCriteria(criteriaTypeKilledByCreature, uint32((killer.GUID>>24)&0xFFFFFF), 1)
				ownerSess = s.server.charmerOrOwnerSession(killer)
			}
			victimSess.killPlayer(ctx, ownerSess, ownerSess != nil, durLoss)
			// Unit::Kill's PROC_FLAG_KILL leg (Unit.cpp:11283-11290) on
			// the creature killer's auras: killPlayer fires only the
			// player killer/victim proc legs (death.go). A cross-map
			// killer is nulled in C++ (Unit.cpp:11159-11160) and procs
			// nothing, matching the criteria gate above.
			if ownerSess != nil || (killer.Map == victimSess.player.Map && killer.InstanceID == victimSess.player.InstanceID) {
				s.server.fireCreatureMeleeAuraProcs(ctx, killer, targetGUID, procEventInfo{
					typeMask:       procFlagKill,
					spellTypeMask:  procSpellTypeMaskAll,
					spellPhaseMask: procSpellPhaseNone,
					hitMask:        procHitNone,
					actorGUID:      killer.GUID,
				})
			}
			// Unit::Kill player-victim branch arm (Unit.cpp:11359-11361):
			// the creature killer takes KilledUnit on the victim — the
			// Eluna TargetDied twin, the KilledByCreature player hook,
			// and the SmartAI KILL event (pet double dispatch included).
			s.server.fireCreatureTargetDied(ctx, killer, victimSess.luaPlayer())
			s.server.fireKilledByCreatureHook(ctx, killer, victimSess)
			s.server.smartKilledUnitPlayerVictim(ctx, killer, targetGUID)
			return nil, nil
		}
		s.server.creatureInstaKillVictim(ctx, killer, targetGUID)
		return nil, nil
	}
	methods["HasAura"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		key := creatureAuraKey{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID}
		s.server.auraMu.Lock()
		_, found := s.server.creatureAuras[key][spell]
		if !found {
			_, found = s.server.activeCreatureAuras[key][spell]
		}
		s.server.auraMu.Unlock()
		return []any{found}, nil
	}
	// HasAuraWithMechanic(mechanicMask) is Unit::HasAuraWithMechanic
	// (Unit.cpp:4727-4742) for session creatures: whether the creature
	// carries any live aura whose spell-level or applied-effect mechanic
	// falls inside the mask (1 << mechanic, SharedDefines.h; stun is
	// 1 << 12 = 4096). The handler-creature twin
	// (lua_creature_events.go:2510) and the player twin
	// (lua_player.go:3863) already expose it; this one keeps the
	// gossip/quest/target creature object at parity.
	methods["HasAuraWithMechanic"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{false}, nil
		}
		mask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.targetHasAuraWithMechanic(ctx, state.GUID, mask)}, nil
	}
	// GetAura is Unit::GetAura (UnitMethods.h) for session creatures:
	// the engine record for the spell, or nil when absent. The Lua
	// AddAura presence set (creatureAuras) carries no record, so a
	// Lua-added aura reads nil here, the motion-creature GetAura
	// convention; see lua_aura.go.
	methods["GetAura"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		key := creatureAuraKey{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID}
		s.server.auraMu.Lock()
		aura := s.server.activeCreatureAuras[key][spell]
		s.server.auraMu.Unlock()
		if aura == nil {
			return []any{nil}, nil
		}
		ref := &luaAuraRef{server: s.server, spellID: spell, creatureKey: key, mapID: state.Map, instanceID: state.InstanceID}
		return []any{ref.luaAuraObject()}, nil
	}
	// GetAuraOfRankedSpell(spellID[, casterGUID]) is
	// Unit::GetAuraOfRankedSpell (Unit.cpp:4570-4586) for session
	// creatures: the live aura object of any rank of the queried spell,
	// or nil when no rank is present. The player and handler-creature
	// surfaces had this bridge; the session-creature surface did not
	// (lua_objects.go carried GetAura only). Lowest-rank-first walk
	// with the C++ empty-caster wildcard, like the other surfaces.
	methods["GetAuraOfRankedSpell"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{nil}, nil
		}
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		var casterGUID uint64
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if v > 0 {
				casterGUID = uint64(v)
			}
		}
		key := creatureAuraKey{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID}
		s.server.auraMu.Lock()
		bySpell := make(map[uint32]*activeAura, len(s.server.activeCreatureAuras[key]))
		for _, aura := range s.server.activeCreatureAuras[key] {
			if aura == nil || aura.Stopped {
				continue
			}
			if _, ok := bySpell[aura.SpellID]; !ok {
				bySpell[aura.SpellID] = aura
			}
		}
		s.server.auraMu.Unlock()
		for rank := s.server.getFirstSpellInChain(spell); rank != 0; rank = s.server.getNextSpellInChain(rank) {
			aura, ok := bySpell[rank]
			if !ok {
				continue
			}
			if casterGUID != 0 && aura.CasterGUID != casterGUID {
				continue
			}
			ref := &luaAuraRef{server: s.server, spellID: aura.SpellID, creatureKey: key, mapID: state.Map, instanceID: state.InstanceID}
			return []any{ref.luaAuraObject()}, nil
		}
		return []any{nil}, nil
	}
	// GetAuraEffectOfRankedSpell(spellID[, effIndex[, casterGUID]]) is
	// Unit::GetAuraEffectOfRankedSpell (Unit.cpp:4498-4508) for session
	// creatures: the live amount of the effect on any rank of the
	// queried spell, or nil when no rank is present. Same surface gap
	// as GetAuraOfRankedSpell above; the amount twin rides the same
	// lowest-rank-first walk via rankedAuraEffectAmount.
	methods["GetAuraEffectOfRankedSpell"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{nil}, nil
		}
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		effIndex := 0
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			effIndex = int(v)
		}
		var casterGUID uint64
		if len(args) > 2 && args[2] != nil {
			v, err := luaInt64Arg(args, 2)
			if err != nil {
				return nil, err
			}
			if v > 0 {
				casterGUID = uint64(v)
			}
		}
		key := creatureAuraKey{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID}
		s.server.auraMu.Lock()
		auras := make([]*activeAura, 0, len(s.server.activeCreatureAuras[key]))
		for _, aura := range s.server.activeCreatureAuras[key] {
			auras = append(auras, aura)
		}
		s.server.auraMu.Unlock()
		if amount, ok := s.server.rankedAuraEffectAmount(auras, spell, effIndex, casterGUID); ok {
			return []any{amount}, nil
		}
		return []any{nil}, nil
	}
	// IsImmunedToDamage is the mask overload of Unit::IsImmunedToDamage
	// (Unit.cpp:7800-7816) for creatures: the creatureImmuneToDamage twin
	// (script-written IMMUNITY_SCHOOL / IMMUNITY_DAMAGE rows plus the live
	// aura-39/aura-40 misc folds). SPELL_SCHOOL_MASK_NORMAL = 1.
	methods["IsImmunedToDamage"] = func(_ context.Context, args []any) ([]any, error) {
		mask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		key := creatureAuraKey{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID}
		return []any{creatureImmuneToDamage(s.server, key, mask)}, nil
	}
	// RemoveAura(spell[, mode]) is the session-creature twin of the
	// player method: the optional AuraRemoveMode rides
	// removeCreatureAuraWithMode instead of the default-mode helper.
	methods["RemoveAura"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mode := auraRemoveByDefault
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if v < 0 || v > 5 {
				return nil, fmt.Errorf("invalid aura remove mode")
			}
			mode = auraRemoveMode(v)
		}
		s.server.removeCreatureAuraWithMode(creatureAuraKey{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID}, spell, mode)
		return nil, nil
	}
	methods["IsAlive"] = luaNoArgs(func() any { return state.Health > 0 })
	// AddAura(spell) is Unit::AddAura(spell, this) (Unit.cpp:12262):
	// the full apply funnel (dead/immunity gates, DBC duration,
	// same-caster merge), not a presence-only store.
	methods["AddAura"] = func(ctx context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if motion := s.server.findCreatureMotion(state.Map, state.InstanceID, state.GUID); motion != nil {
			s.server.unitAddAuraToCreature(ctx, motion, state.GUID, spell)
		}
		return nil, nil
	}
	// SetAuraStack(spell, target, stack) is Unit::SetAuraStack
	// (Unit.cpp:12308) on a creature target.
	methods["SetAuraStack"] = func(ctx context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if len(args) < 3 {
			return nil, nil
		}
		stack, err := luaUint32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		if motion := s.server.findCreatureMotion(state.Map, state.InstanceID, state.GUID); motion != nil {
			s.server.unitSetAuraStackCreature(ctx, motion, luaObjectGUID(args[1]), spell, stack)
		}
		return nil, nil
	}
	methods["SetHealth"] = func(_ context.Context, args []any) ([]any, error) {
		health, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion == nil || motion.Entry != state.Entry {
			s.server.motionMu.Unlock()
			return nil, nil
		}
		health = creatureSetHealthGuard(motion.DeathState, health)
		if health > motion.MaxHealth {
			health = motion.MaxHealth
		}
		motion.Health = health
		mapID, instanceID, liveGUID := motion.Map, motion.InstanceID, motion.GUID
		s.server.motionMu.Unlock()
		state.Health = health
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, liveGUID, map[int]uint32{unitFieldHealth: health})
		return nil, nil
	}
	// GetScale/SetScale are the session-creature twins of the
	// motion-creature arms (ObjectMethods.h:134/362): GetScale reads
	// the live scale twin (script override while known, else the
	// template base, else 1.0; a despawned motion reads 1.0) and
	// SetScale writes it through the same motion lock, clearing the
	// override on non-positive values and broadcasting the
	// aura-folded effective value exactly like the handler arm.
	methods["GetScale"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return float64(1)
		}
		if motion.ScriptScaleKnown {
			return float64(motion.ScriptScale)
		}
		if motion.BaseScale > 0 {
			return float64(motion.BaseScale)
		}
		return float64(1)
	})
	methods["SetScale"] = func(_ context.Context, args []any) ([]any, error) {
		scale, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		if scale <= 0 {
			s.server.motionMu.Lock()
			scale = motion.BaseScale
			s.server.motionMu.Unlock()
			if scale <= 0 {
				scale = 1
			}
		}
		s.server.creatureSetObjectScale(motion, scale)
		return nil, nil
	}
	methods["SendBroadcastMessage"] = s.luaMessageMethod()
	// sessionChatRange is the Unit::Talk fan-out (Unit.cpp:14040)
	// for the session-creature chat family below: a live motion is
	// re-resolved at call time and the packet fans out over its
	// coords/PhaseMask through unitTalkFanout (PlayerDistWorker:
	// listen range plus both combat reaches, per-recipient locale).
	// A motion that has since despawned leaves the object stale
	// (C++ would hold a dead Unit pointer); the call drops silently
	// rather than broadcasting from snapshot coords under a guessed
	// phase.
	sessionChatRange := func(ctx context.Context, chatType uint8, language uint32, message string, listenRange float64, targetGUID uint64) {
		if s == nil || s.server == nil {
			return
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return
		}
		s.server.motionMu.Lock()
		mapID, instanceID, x, y, z, phase := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask
		name, entry, reach := motion.Name, motion.Entry, float64(motion.CombatReach)
		s.server.motionMu.Unlock()
		s.server.unitTalkFanout(uint16(protocol.OpcodeSMSG_MESSAGECHAT), mapID, instanceID, x, y, z, phase, listenRange, reach, func(locale uint8) []byte {
			receiverName, writeReceiverName := s.server.monsterChatReceiver(ctx, mapID, instanceID, targetGUID, locale)
			return protocol.BuildMonsterChatMessageTo(chatType, language, state.GUID, s.server.creatureNameForLocale(ctx, entry, name, locale), targetGUID, receiverName, writeReceiverName, message)
		})
	}
	chatTargetArg := func(args []any, idx int) uint64 {
		if len(args) > idx {
			return luaObjectGUID(args[idx])
		}
		return 0
	}
	// Whisper(message) mirrors the botgiver's WhisperTo helper
	// (botgiver.cpp): me->Whisper(message, LANG_UNIVERSAL, player).
	// Sends SMSG_MESSAGECHAT with CHAT_MSG_MONSTER_WHISPER (0x0F,
	// SharedDefines.h:3177), LANG_UNIVERSAL (0), sender = creature
	// GUID/name, receiver = the gossiping (session) player's GUID,
	// direct to that player only (Unit::Whisper, Unit.cpp:14063).
	methods["Whisper"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("message is required")
		}
		message, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("message must be a string")
		}
		if s == nil || s.player == nil {
			return nil, nil
		}
		packet := protocol.BuildMonsterChatMessageTo(0x0F, 0, state.GUID, s.server.creatureNameForLocale(ctx, state.Entry, state.Name, s.locale), s.player.GUID, "", false, message)
		return nil, s.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packet, true)
	}
	// TextEmote(message[, target[, isBossEmote]]) is Unit::TextEmote
	// (Unit.cpp:14058): CHAT_MSG_MONSTER_EMOTE (0x10) or
	// CHAT_MSG_RAID_BOSS_EMOTE (0x29), LANG_UNIVERSAL, fanned out in
	// text-emote listen range through Unit::Talk — not just to the
	// gossiping player.
	methods["TextEmote"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("message is required")
		}
		message, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("message must be a string")
		}
		if s == nil || s.server == nil {
			return nil, nil
		}
		chatType := uint8(0x10)
		if len(args) > 2 {
			if bossEmote, ok := args[2].(bool); ok && bossEmote {
				chatType = 0x29
			}
		}
		sessionChatRange(ctx, chatType, languageUniversal, message, s.server.Config.ChatListenRangeTextEmote, chatTargetArg(args, 1))
		return nil, nil
	}
	// SendUnitSay/SendUnitYell/SendUnitWhisper/SendUnitEmote are the
	// UnitMethods twins of the handler-surface family in
	// lua_creature_events.go (UnitMethods.h:2320-2390, Unit.cpp:
	// 14048-14072), with the same arg shapes, chat types, listen
	// ranges, and receiver-GUID packet leg. Whisper's receiver with
	// no live session drops silently, the Unit::Whisper null-target
	// arm.
	methods["SendUnitSay"] = func(ctx context.Context, args []any) ([]any, error) {
		message, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		language, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if len(message) == 0 {
			return []any{}, nil
		}
		sessionChatRange(ctx, 0x0C, language, message, s.server.Config.ChatListenRangeSay, chatTargetArg(args, 2))
		return []any{}, nil
	}
	methods["SendUnitYell"] = func(ctx context.Context, args []any) ([]any, error) {
		message, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		language, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if len(message) == 0 {
			return []any{}, nil
		}
		sessionChatRange(ctx, 0x0E, language, message, s.server.Config.ChatListenRangeYell, chatTargetArg(args, 2))
		return []any{}, nil
	}
	methods["SendUnitEmote"] = func(ctx context.Context, args []any) ([]any, error) {
		message, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		if len(message) == 0 {
			return []any{}, nil
		}
		chatType := uint8(0x10)
		if len(args) > 2 {
			if bossEmote, ok := args[2].(bool); ok && bossEmote {
				chatType = 0x29
			}
		}
		sessionChatRange(ctx, chatType, languageUniversal, message, s.server.Config.ChatListenRangeTextEmote, chatTargetArg(args, 1))
		return []any{}, nil
	}
	methods["SendUnitWhisper"] = func(ctx context.Context, args []any) ([]any, error) {
		message, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		language, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if len(args) < 3 {
			return nil, fmt.Errorf("argument 3 is required")
		}
		receiverGUID := luaObjectGUID(args[2])
		if receiverGUID == 0 {
			return nil, fmt.Errorf("argument 3 must be a player")
		}
		if len(message) == 0 {
			return []any{}, nil
		}
		if s == nil || s.server == nil {
			return []any{}, nil
		}
		receiver := s.server.findSessionByGUID(receiverGUID)
		if receiver == nil || receiver.player == nil {
			return []any{}, nil
		}
		chatType := uint8(0x0F)
		if len(args) > 3 {
			if bossWhisper, ok := args[3].(bool); ok && bossWhisper {
				chatType = 0x2A
			}
		}
		packet := protocol.BuildMonsterChatMessageTo(chatType, language, state.GUID, s.server.creatureNameForLocale(ctx, state.Entry, state.Name, receiver.locale), receiverGUID, "", false, message)
		return nil, receiver.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packet, true)
	}
	// SayText/YellText/EmoteText/WhisperText are the session-creature
	// twins of the handler-surface Unit::Say/Yell/TextEmote/Whisper
	// broadcast_text overloads (lua_creature_events.go, Unit.cpp:
	// 14088-14119): row LanguageID + per-recipient
	// BroadcastText::GetText(locale, GetGender()) in listen range;
	// Whisper LANG_UNIVERSAL direct to the target only. A missing
	// broadcast_text row logs and drops (lookupBroadcastText).
	sessionTalkText := func(chatType uint8, listenRange float64, bossArgIdx int) func(ctx context.Context, args []any) ([]any, error) {
		return func(ctx context.Context, args []any) ([]any, error) {
			textID, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			if s == nil || s.server == nil {
				return []any{}, nil
			}
			row, ok := s.server.lookupBroadcastText(ctx, textID)
			if !ok {
				return []any{}, nil
			}
			if bossArgIdx >= 0 && len(args) > bossArgIdx {
				if boss, ok := args[bossArgIdx].(bool); ok && boss {
					chatType = 0x29
				}
			}
			targetGUID := chatTargetArg(args, 1)
			motion := s.luaCreatureMotion(state.GUID, state.Entry)
			if motion == nil {
				return []any{}, nil
			}
			s.server.motionMu.Lock()
			mapID, instanceID, x, y, z, phase := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask
			name, entry, reach, gender := motion.Name, motion.Entry, float64(motion.CombatReach), motion.DisplayGender
			s.server.motionMu.Unlock()
			s.server.unitTalkFanout(uint16(protocol.OpcodeSMSG_MESSAGECHAT), mapID, instanceID, x, y, z, phase, listenRange, reach, func(locale uint8) []byte {
				receiverName, writeReceiverName := s.server.monsterChatReceiver(ctx, mapID, instanceID, targetGUID, locale)
				return protocol.BuildMonsterChatMessageTo(chatType, row.language, state.GUID, s.server.creatureNameForLocale(ctx, entry, name, locale), targetGUID, receiverName, writeReceiverName, s.server.broadcastTextGetText(ctx, textID, row, locale, gender))
			})
			return []any{}, nil
		}
	}
	methods["SayText"] = sessionTalkText(0x0C, s.server.Config.ChatListenRangeSay, -1)
	methods["YellText"] = sessionTalkText(0x0E, s.server.Config.ChatListenRangeYell, -1)
	methods["EmoteText"] = sessionTalkText(0x10, s.server.Config.ChatListenRangeTextEmote, 2)
	methods["WhisperText"] = func(ctx context.Context, args []any) ([]any, error) {
		textID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if len(args) < 2 {
			return nil, fmt.Errorf("argument 2 is required")
		}
		receiverGUID := luaObjectGUID(args[1])
		if receiverGUID == 0 {
			return nil, fmt.Errorf("argument 2 must be a player")
		}
		if s == nil || s.server == nil {
			return []any{}, nil
		}
		receiver := s.server.findSessionByGUID(receiverGUID)
		if receiver == nil || receiver.player == nil {
			return []any{}, nil
		}
		row, ok := s.server.lookupBroadcastText(ctx, textID)
		if !ok {
			return []any{}, nil
		}
		chatType := uint8(0x0F)
		if len(args) > 2 {
			if boss, ok := args[2].(bool); ok && boss {
				chatType = 0x2A
			}
		}
		gender := uint8(0)
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.motionMu.Lock()
			gender = motion.DisplayGender
			s.server.motionMu.Unlock()
		}
		packet := protocol.BuildMonsterChatMessageTo(chatType, languageUniversal, state.GUID, s.server.creatureNameForLocale(ctx, state.Entry, state.Name, receiver.locale), receiverGUID, "", false, s.server.broadcastTextGetText(ctx, textID, row, receiver.locale, gender))
		return nil, receiver.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packet, true)
	}
	// IsCasting is UnitMethods::IsCasting (UnitMethods.h:546-554, Trinity):
	// HasUnitState(UNIT_STATE_CASTING). The session creature reads the
	// live cast window (motion.CastingUntil), the same gate the combat
	// tick uses; the player object carries its own arm (lua_player.go).
	methods["IsCasting"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return false
		}
		s.server.motionMu.Lock()
		defer s.server.motionMu.Unlock()
		return time.Now().Before(motion.CastingUntil)
	})
	// HasUnitState is UnitMethods::HasUnitState (UnitMethods.h:562-573,
	// Trinity): Unit::HasUnitState, the (m_state & f) != 0 any-bit read;
	// the session-creature twin of the handler binding
	// (lua_creature_events.go). Live leg plus motion script mask live
	// in lua_unit_state.go.
	methods["HasUnitState"] = func(_ context.Context, args []any) ([]any, error) {
		st, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return []any{false}, nil
		}
		return []any{s.server.creatureUnitStateHas(motion, st)}, nil
	}
	// AddUnitState is UnitMethods::AddUnitState (UnitMethods.h:2651-2662):
	// Unit::AddUnitState, the m_state |= f write; the ROOT bit also sets
	// the ScriptRooted gate slot (lua_unit_state.go header).
	methods["AddUnitState"] = func(_ context.Context, args []any) ([]any, error) {
		st, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		s.server.creatureUnitStateAdd(motion, st)
		return nil, nil
	}
	// ClearUnitState is UnitMethods::ClearUnitState (UnitMethods.h:2668-2681):
	// Unit::ClearUnitState, the m_state &= ~f write; the ROOT bit also
	// clears the ScriptRooted gate slot. A live-held leg still reads
	// true (lua_unit_state.go).
	methods["ClearUnitState"] = func(_ context.Context, args []any) ([]any, error) {
		st, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		s.server.creatureUnitStateClear(motion, st)
		return nil, nil
	}
	// CastSpell(target, spellId[, triggered]) is Unit::CastSpell
	// (UnitMethods.h:2411-2432) through the server's creature cast path,
	// the session-creature twin of the handler binding; a nil target
	// falls back to the motion's victim and is a no-op with none, and a
	// despawned motion is a silent no-op.
	methods["CastSpell"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("CastSpell requires a target and a spell id")
		}
		spellID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			s.server.motionMu.Lock()
			targetGUID = motion.TargetGUID
			s.server.motionMu.Unlock()
		}
		if targetGUID == 0 {
			return nil, nil
		}
		triggered := false
		if len(args) >= 3 {
			if b, ok := args[2].(bool); ok {
				triggered = b
			}
		}
		if triggered {
			s.server.castCreatureSpellTriggered(ctx, motion, spellID, targetGUID)
		} else {
			s.server.castCreatureSpell(ctx, motion, spellID, targetGUID)
		}
		return nil, nil
	}
	// CastCustomSpell is the session-creature twin of the handler
	// binding (UnitMethods.h:2449-2480): sparse base-point overrides
	// via the creature funnel; castItem/originalCaster accepted and
	// ignored, same unmodeled legs as the handler surface.
	methods["CastCustomSpell"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("CastCustomSpell requires a target and a spell id")
		}
		spellID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		basePoints, err := luaCastCustomBasePoints(args)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			s.server.motionMu.Lock()
			targetGUID = motion.TargetGUID
			s.server.motionMu.Unlock()
		}
		if targetGUID == 0 {
			return nil, nil
		}
		triggered := false
		if len(args) >= 3 {
			if b, ok := args[2].(bool); ok {
				triggered = b
			}
		}
		s.server.castCreatureSpellInternalWithBasePoints(ctx, motion, spellID, targetGUID, triggered, basePoints, nil, false, 0, 0)
		return nil, nil
	}
	// CastSpellAoF is the session-creature twin of the handler binding
	// (UnitMethods.h:2493-2514): explicit-destination cast, triggered
	// by default.
	methods["CastSpellAoF"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 4 {
			return nil, fmt.Errorf("CastSpellAoF requires x, y, z and a spell id")
		}
		x, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		y, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		z, err := luaFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		spellID, err := luaUint32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		triggered := true
		if len(args) >= 5 {
			if b, ok := args[4].(bool); ok {
				triggered = b
			}
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		dest := [3]float32{x, y, z}
		s.server.castCreatureSpellInternalWithBasePoints(ctx, motion, spellID, 0, triggered, nil, &dest, false, 0, 0)
		return nil, nil
	}
	// Attack(target[, meleeAttack]) is the session-creature twin of
	// the player binding (UnitMethods.h:22-27, Unit.cpp:5650-5760):
	// the shared luaUnitAttack gates and engage tail, over the live
	// motion; a despawned motion reads false, arg errors fire first.
	methods["Attack"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("Attack requires a target")
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return nil, fmt.Errorf("Attack requires a target unit")
		}
		meleeAttack := luaOptionalBoolArg(args, 1, false)
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return []any{false}, nil
		}
		return []any{luaUnitAttack(ctx, luaUnitCreatureRef(s.server, motion), targetGUID, meleeAttack)}, nil
	}
	// DealDamage(target, damage[, durabilityloss[, school[, spell]]])
	// is the session-creature twin of the player binding
	// (UnitMethods.h:2724-2857) through luaUnitDealDamage; a
	// despawned motion is a silent no-op, arg errors fire first.
	methods["DealDamage"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("DealDamage requires a target and damage")
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return nil, fmt.Errorf("DealDamage requires a target unit")
		}
		damage, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		durabilityLoss := luaOptionalBoolArg(args, 2, true)
		school := uint32(7)
		if len(args) >= 4 {
			school, err = luaUint32Arg(args, 3)
			if err != nil {
				return nil, err
			}
		}
		if school > 7 {
			return nil, fmt.Errorf("DealDamage requires a valid SpellSchool (0-7)")
		}
		var spellID uint32
		if len(args) >= 5 {
			spellID, err = luaUint32Arg(args, 4)
			if err != nil {
				return nil, err
			}
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		luaUnitDealDamage(ctx, luaUnitCreatureRef(s.server, motion), targetGUID, damage, durabilityLoss, school, spellID)
		return nil, nil
	}
	// DealHeal(target, spell, amount[, critical]) is the
	// session-creature twin of the player binding
	// (UnitMethods.h:2863-2892, Unit::HealBySpell Unit.cpp:6561)
	// through luaUnitDealHeal; a despawned motion is a silent no-op,
	// arg errors fire first.
	methods["DealHeal"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 3 {
			return nil, fmt.Errorf("DealHeal requires a target, a spell and an amount")
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return nil, fmt.Errorf("DealHeal requires a target unit")
		}
		spellID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		amount, err := luaUint32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		critical := luaOptionalBoolArg(args, 3, false)
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		luaUnitDealHeal(ctx, luaUnitCreatureRef(s.server, motion), targetGUID, spellID, amount, critical)
		return nil, nil
	}
	// StopSpellCast is UnitMethods::StopSpellCast (UnitMethods.h:2532-2537):
	// Unit::CastStop (Unit.cpp:980-985) interrupts every current
	// non-melee spell except except_spellid (default 0: all). The
	// single-arm interrupt helpers compose the except leg; MELEE has
	// no Go slot. The prior no-op stub predates the pending/channel
	// cast-state model.
	methods["StopSpellCast"] = func(_ context.Context, args []any) ([]any, error) {
		var spellID uint32
		if len(args) > 0 {
			id, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			spellID = id
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		var genericID uint32
		if motion.PendingInlineSpellID != 0 {
			genericID = motion.PendingInlineSpellID
		} else {
			genericID = motion.PendingCastSpellID
		}
		channelID := uint32(0)
		if s.server.creatureChannelLive(motion) {
			channelID = motion.ChannelSpellID
		}
		var interrupted []interruptedCreatureCast
		if genericID != 0 && genericID != spellID {
			interrupted = append(interrupted, s.server.interruptCreatureGenericCast(motion)...)
		}
		if channelID != 0 && channelID != spellID {
			interrupted = append(interrupted, s.server.interruptCreatureChannelCast(motion)...)
		}
		s.server.motionMu.Unlock()
		for _, arm := range interrupted {
			s.server.sendCreatureInterruptPackets(motion, arm)
		}
		return nil, nil
	}
	// InterruptSpell is the session-creature twin of the handler
	// binding (UnitMethods.h:2547-2570): single-slot interrupt, MELEE
	// and AUTOREPEAT no-ops, delayed arg moot (no DELAYED state).
	methods["InterruptSpell"] = func(_ context.Context, args []any) ([]any, error) {
		spellType, err := luaCastSpellTypeArg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		var interrupted []interruptedCreatureCast
		switch spellType {
		case 1:
			interrupted = s.server.interruptCreatureGenericCast(motion)
		case 2:
			interrupted = s.server.interruptCreatureChannelCast(motion)
		}
		s.server.motionMu.Unlock()
		for _, arm := range interrupted {
			s.server.sendCreatureInterruptPackets(motion, arm)
		}
		return nil, nil
	}
	// GetCurrentSpell is the session-creature twin of the handler
	// binding (UnitMethods.h:785-792).
	methods["GetCurrentSpell"] = func(_ context.Context, args []any) ([]any, error) {
		spellType, err := luaCastSpellTypeArg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return []any{nil}, nil
		}
		s.server.motionMu.Lock()
		spell := s.server.luaCreatureCurrentSpell(motion, spellType)
		s.server.motionMu.Unlock()
		return []any{spell}, nil
	}
	// InterruptNonMeleeSpells is Unit::InterruptNonMeleeSpells
	// (Unit.cpp:3212-3225): the session-creature twin of the handler
	// binding — cancels the pending generic cast and the live channel,
	// clearing the plain gate when no arm returns.
	methods["InterruptNonMeleeSpells"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		interrupted := s.server.interruptCreatureNonMeleeCasts(motion)
		if len(interrupted) == 0 {
			motion.CastingUntil = time.Time{}
			s.server.cancelPendingCreatureCast(motion)
		}
		s.server.motionMu.Unlock()
		for _, arm := range interrupted {
			s.server.sendCreatureInterruptPackets(motion, arm)
		}
		return nil, nil
	}
	// SendChatMessageToPlayer is UnitMethods::SendChatMessageToPlayer
	// (UnitMethods.h:2095-2113), shared in lua_worldobject_range.go;
	// creatures carry no chat tag, so the tag byte is 0.
	methods["SendChatMessageToPlayer"] = func(_ context.Context, args []any) ([]any, error) {
		return s.server.luaSendChatMessageToPlayer(state.GUID, 0, state.Name, args)
	}
	// IsAttackingPlayer is Unit::isAttackingPlayer (Unit.cpp:5849-5865),
	// shared in lua_worldobject_range.go; a motion that has since
	// despawned reads false, the stale-motion precedent of the
	// SendUnit* family above.
	methods["IsAttackingPlayer"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || s.server == nil {
			return []any{false}, nil
		}
		return []any{s.server.creatureIsAttackingPlayer(motion.Map, motion.InstanceID, motion.GUID)}, nil
	}
	// GetHomePosition is CreatureMethods::GetHomePosition
	// (CreatureMethods.h:630-644): x, y, z, o from the creature's HOME
	// position (Creature::GetHomePosition, Creature.h:296-297); the 4th
	// value is the home orientation, NOT the live facing.
	methods["GetHomePosition"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{float32(0), float32(0), float32(0), float32(0)}, nil
		}
		return []any{motion.HomeX, motion.HomeY, motion.HomeZ, motion.HomeO}, nil
	}
	// SetHomePosition is CreatureMethods::SetHomePosition
	// (CreatureMethods.h:655-669): Creature::SetHomePosition(x, y, z, o).
	methods["SetHomePosition"] = func(_ context.Context, args []any) ([]any, error) {
		x, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		y, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		z, err := luaFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		o, err := luaFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID); motion != nil {
			motion.HomeX, motion.HomeY, motion.HomeZ, motion.HomeO = x, y, z, normalizeOrientation(o)
		}
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// PerformEmote is UnitMethods::PerformEmote (UnitMethods.h:2041-2049):
	// Unit::HandleEmoteCommand sends SMSG_EMOTE (u32 emote + u64 guid) to
	// the visibility set; creatures broadcast with a nil source like the
	// creature-text arms.
	methods["PerformEmote"] = func(_ context.Context, args []any) ([]any, error) {
		emote, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		pkt := protocol.NewBuffer(12)
		pkt.WriteU32(emote)
		pkt.WriteU64(state.GUID)
		// HandleEmoteCommand fans out via SendMessageToSet (Unit.cpp),
		// i.e. the visibility set around the creature, not the whole map.
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			s.server.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_EMOTE), pkt.Bytes(), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
		} else {
			s.server.broadcastToNearby(uint16(protocol.OpcodeSMSG_EMOTE), pkt.Bytes(), nil)
		}
		return nil, nil
	}
	// ClearThreatList is UnitMethods::ClearThreatList
	// (UnitMethods.h:1992-1999): ThreatManager::ClearAllThreat via
	// Unit::GetThreatManager — Go's ClearThreat twin. WARNING: this WIPES
	// the threat table (evade semantics); it is NOT ScriptedAI::
	// ResetThreatList — use ResetAllThreat for that.
	methods["ClearThreatList"] = func(_ context.Context, _ []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil && motion.ThreatMgr != nil {
			motion.ThreatMgr.ClearThreat()
		}
		return nil, nil
	}
	// ClearComboPointHolders is the session-surface twin of the
	// handler-surface bridge (lua_creature_events.go):
	// Unit::ClearComboPointHolders (Unit.cpp:10722-10726).
	methods["ClearComboPointHolders"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server != nil {
			s.server.clearComboPointHoldersInScope(state.GUID, state.Map, state.InstanceID)
		}
		return nil, nil
	}
	// ResetAllThreat is the session-surface twin of the handler-surface
	// bridge (lua_creature_events.go): ThreatManager::ResetAllThreat —
	// zero threat values, keep entries, no evade. ScriptedAI::
	// ResetThreatList lowers to this, not to ClearAllThreat.
	methods["ResetAllThreat"] = func(_ context.Context, _ []any) ([]any, error) {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil && motion.ThreatMgr != nil {
			motion.ThreatMgr.ResetThreat()
		}
		return nil, nil
	}
	// GetThreat / ModifyThreatByPercent are the session-surface twins
	// of the handler-surface bridges (lua_creature_events.go):
	// ThreatManager::GetThreat and ModifyThreatByPercent
	// (ThreatManager.h:117,143).
	methods["GetThreat"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{float32(0)}, nil
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil && motion.ThreatMgr != nil {
			if victimGUID := luaObjectGUID(args[0]); victimGUID != 0 {
				return []any{motion.ThreatMgr.GetThreat(victimGUID)}, nil
			}
		}
		return []any{float32(0)}, nil
	}
	methods["ModifyThreatByPercent"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, nil
		}
		victimGUID := luaObjectGUID(args[0])
		if victimGUID == 0 {
			return nil, nil
		}
		pct, err := luaInt64Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if pct == 0 {
			return nil, nil
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil && motion.ThreatMgr != nil {
			motion.ThreatMgr.ScaleThreat(victimGUID, float32(0.01*float64(100+pct)))
		}
		return nil, nil
	}
	// AddThreat is the handler twin's arm (lua_creature_events.go,
	// ScriptedAI::AddThreat direction: this creature's list gains
	// the amount for the victim, UnitMethods.h:2934's Eluna shape
	// minus its spell argument) for session creatures: the victim
	// may be a creature/player object or a raw GUID, a nil/unknown
	// victim no-ops, and a motion that no longer resolves is a
	// silent no-op. The eager victim-switch sync (TargetGUID +
	// HIGHEST_THREAT_UPDATE + ATTACK_START broadcasts, gated on
	// wasInCombat and non-passive) mirrors the handler arm exactly;
	// the Eluna spell argument's NO_THREAT / NO_INITIAL_AGGRO gates
	// (ThreatManager.cpp:310-317) are not carried, same as the
	// handler twin.
	methods["AddThreat"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, nil
		}
		victimGUID := luaObjectGUID(args[0])
		if victimGUID == 0 {
			return nil, nil
		}
		amount, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		wasInCombat := motion.InCombat
		passive := isCreaturePassive(motion)
		var switched bool
		var newVictim uint64
		var entries []protocol.ThreatEntry
		var switchStart pendingAttackStart
		var mapID, instanceID uint32
		var x, y, z float32
		var phase uint32
		if motion.ThreatMgr != nil {
			victimSess := s.server.findSessionByGUID(victimGUID)
			var victimMotion *creatureMotion
			if victimSess == nil {
				victimMotion = s.server.findCreatureMotionLocked(motion.Map, motion.InstanceID, victimGUID)
			}
			switched, newVictim = s.server.creatureAddThreat(motion, victimGUID, amount, false, victimSess, victimMotion)
			if switched && newVictim != motion.TargetGUID {
				motion.TargetGUID = newVictim
				entries = motion.ThreatMgr.SortedEntriesAvailable()
				mapID, instanceID, x, y, z, phase = motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask
				if wasInCombat && !passive {
					switchStart = pendingAttackStart{creature: motion.GUID, victim: newVictim, mapID: mapID, instanceID: instanceID, x: x, y: y, z: z, phase: phase}
				}
			}
		}
		s.server.motionMu.Unlock()
		if entries != nil {
			s.server.broadcastHighestThreatUpdateInInstance(mapID, instanceID, x, y, z, motion.GUID, newVictim, entries, phase)
		}
		s.server.broadcastPendingAttackStarts(switchStart)
		return nil, nil
	}
	// luaAngleTarget resolves the target of the WorldObject angle methods
	// (WorldObjectMethods.h): either a WorldObject Lua object (player,
	// creature, gameobject — all carry X/Y fields) or raw x, y numbers
	// (the GetAngle(x, y) proto).
	luaAngleTarget := func(args []any) (x, y float32, guid uint64, ok bool) {
		if len(args) > 0 {
			if obj, isObj := args[0].(*scripting.Object); isObj && obj != nil {
				if fx, found := objectFloat32Field(obj, "X"); found {
					if fy, found := objectFloat32Field(obj, "Y"); found {
						g, _ := objectUint64Field(obj, "GUID")
						return fx, fy, g, true
					}
				}
				return 0, 0, 0, false
			}
		}
		if len(args) < 2 {
			return 0, 0, 0, false
		}
		x, err := luaFloat32Arg(args, 0)
		if err != nil {
			return 0, 0, 0, false
		}
		y, err = luaFloat32Arg(args, 1)
		if err != nil {
			return 0, 0, 0, false
		}
		return x, y, 0, true
	}
	// GetAngle is WorldObjectMethods::GetAngle (WorldObjectMethods.h:658-678,
	// Trinity arm): Position::GetAbsoluteAngle = NormalizeOrientation(
	// atan2(dy, dx)) (Position.h:126-131); orientation is ignored.
	methods["GetAngle"] = func(_ context.Context, args []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, fmt.Errorf("target is required")
		}
		tx, ty, _, ok := luaAngleTarget(args)
		if !ok {
			return nil, fmt.Errorf("target is required")
		}
		angle := normalizeOrientation(float32(math.Atan2(float64(ty-motion.Y), float64(tx-motion.X))))
		return []any{angle}, nil
	}
	// IsInFront is WorldObjectMethods::IsInFront (WorldObjectMethods.h:1117-1126):
	// WorldObject::isInFront(target, arc) = HasInArc(arc, target)
	// (Object.cpp:1412-1415); Eluna's arc defaults to pi.
	methods["IsInFront"] = func(_ context.Context, args []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, fmt.Errorf("target is required")
		}
		tx, ty, targetGUID, ok := luaAngleTarget(args)
		if !ok {
			return nil, fmt.Errorf("target is required")
		}
		if targetGUID != 0 && targetGUID == state.GUID {
			return []any{true}, nil // Position::HasInArc: always have self in arc (Position.cpp:120)
		}
		arc := float64(math.Pi)
		arcIdx := 1
		if _, isObj := args[0].(*scripting.Object); !isObj {
			arcIdx = 2 // raw x, y form: arc follows the coordinates
		}
		if len(args) > arcIdx {
			a, err := luaFloat32Arg(args, arcIdx)
			if err != nil {
				return nil, err
			}
			arc = float64(a)
		}
		return []any{hasInArc(motion.Orientation, motion.X, motion.Y, tx, ty, arc)}, nil
	}
	// IsInBack is WorldObjectMethods::IsInBack (WorldObjectMethods.h:1137-1146):
	// WorldObject::isInBack(target, arc) = !HasInArc(2*pi - arc, target)
	// (Object.cpp:1417-1420); Eluna's arc defaults to pi.
	methods["IsInBack"] = func(_ context.Context, args []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return nil, fmt.Errorf("target is required")
		}
		tx, ty, targetGUID, ok := luaAngleTarget(args)
		if !ok {
			return nil, fmt.Errorf("target is required")
		}
		if targetGUID != 0 && targetGUID == state.GUID {
			return []any{false}, nil // self is always in the frontal arc, never behind it
		}
		arc := float64(math.Pi)
		arcIdx := 1
		if _, isObj := args[0].(*scripting.Object); !isObj {
			arcIdx = 2 // raw x, y form: arc follows the coordinates
		}
		if len(args) > arcIdx {
			a, err := luaFloat32Arg(args, arcIdx)
			if err != nil {
				return nil, err
			}
			arc = float64(a)
		}
		return []any{!hasInArc(motion.Orientation, motion.X, motion.Y, tx, ty, 2*math.Pi-arc)}, nil
	}
	// GetRelativePoint is WorldObjectMethods::GetRelativePoint
	// (WorldObjectMethods.h:630-646): WorldObject::GetClosePoint(x, y, z,
	// 0, dist, relAngle) = GetNearPoint with absAngle = orientation +
	// relAngle at (combatReach + dist) (Object.cpp:3307-3311, 3272-3269).
	// The point takes the GetNearPoint LoS sweep (sweepNearPointLOS)
	// and the searcher=self UpdateAllowedPositionZ z clamp
	// (allowedPositionZ, terrain.go).
	methods["GetRelativePoint"] = func(_ context.Context, args []any) ([]any, error) {
		dist, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		rad, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{float32(0), float32(0), float32(0)}, nil
		}
		r := motion.CombatReach + dist
		a := motion.Orientation + rad
		sx, sy := s.server.sweepNearPointLOS(state.Map, motion.X, motion.Y, motion.Z, r, a)
		s.server.motionMu.Lock()
		src := newCreaturePathSource(s.server, motion)
		s.server.motionMu.Unlock()
		sz, _ := s.server.allowedPositionZ(src, sx, sy, motion.Z)
		return []any{sx, sy, sz}, nil
	}
	// GetNearPosition is WorldObject::GetNearPosition (Object.cpp:3313-3318)
	// via luaNearPosition, the session-creature twin of the handler binding.
	methods["GetNearPosition"] = func(_ context.Context, args []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{state.X, state.Y, state.Z}, nil
		}
		s.server.motionMu.Lock()
		src := newCreaturePathSource(s.server, motion)
		x, y, z, o := motion.X, motion.Y, motion.Z, motion.Orientation
		s.server.motionMu.Unlock()
		return luaNearPosition(s.server, state.Map, x, y, z, o, src.pathCollisionHeight(), src.pathHoverOffset(), args)
	}
	// GetRandomNearPosition is WorldObject::GetRandomNearPosition
	// (Object.cpp:3327-3332) via luaRandomNearPosition.
	methods["GetRandomNearPosition"] = func(_ context.Context, args []any) ([]any, error) {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{state.X, state.Y, state.Z}, nil
		}
		s.server.motionMu.Lock()
		src := newCreaturePathSource(s.server, motion)
		x, y, z, o := motion.X, motion.Y, motion.Z, motion.Orientation
		s.server.motionMu.Unlock()
		return luaRandomNearPosition(s.server, state.Map, x, y, z, o, src.pathCollisionHeight(), src.pathHoverOffset(), args)
	}
	// GetMap is WorldObjectMethods::GetMap: the DBC-backed Map object for
	// the creature's map/instance (NewMapObject + mapLive, the
	// same builder behind the instance hooks' map argument).
	methods["GetMap"] = func(_ context.Context, _ []any) ([]any, error) {
		return []any{scripting.NewMapObject(state.Map, state.InstanceID, s.server.mapLive(state.Map, state.InstanceID))}, nil
	}
	// IsElite is CreatureMethods::IsElite: Creature::isElite
	// (Creature.cpp:2344-2350) — rank neither NORMAL (0) nor RARE (4),
	// and not a pet. IsPet is the UNIT_MASK_PET bit (Unit.h:839), the
	// motionIsPet twin — a guardian/temp-summon/charmed elite with an
	// owner is still elite.
	methods["IsElite"] = luaNoArgs(func() any {
		if state.Rank == 0 || state.Rank == 4 {
			return false
		}
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motionIsPet(motion) {
			return false
		}
		return true
	})
	// IsWorldBoss is CreatureMethods::IsWorldBoss: Creature::isWorldBoss
	// (Creature.cpp:2353-2358) — type_flags & CREATURE_TYPE_FLAG_BOSS_MOB
	// (0x4, SharedDefines.h:2731), not a pet.
	methods["IsWorldBoss"] = luaNoArgs(func() any {
		if state.TypeFlags&0x4 == 0 {
			return false
		}
		// IsPet is the UNIT_MASK_PET bit (Unit.h:839), the motionIsPet
		// twin — a guardian/temp-summon/charmed boss-flag creature with
		// an owner is still a world boss (isElite precedent above).
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motionIsPet(motion) {
			return false
		}
		return true
	})
	// IsGuard / IsCivilian / IsTrigger are CreatureMethods.h:98/96/97:
	// Creature::IsGuard / IsCivilian / IsTrigger read flags_extra bits
	// CREATURE_FLAG_EXTRA_GUARD (0x8000) / CIVILIAN (0x2) / TRIGGER
	// (0x80) (CreatureData.h:38-52).
	methods["IsGuard"] = luaNoArgs(func() any { return state.FlagsExtra&0x8000 != 0 })
	methods["IsCivilian"] = luaNoArgs(func() any { return state.FlagsExtra&0x2 != 0 })
	methods["IsTrigger"] = luaNoArgs(func() any { return state.FlagsExtra&0x80 != 0 })
	// IsRacialLeader is CreatureMethods.h:95: GetCreatureTemplate()->RacialLeader.
	methods["IsRacialLeader"] = luaNoArgs(func() any { return state.RacialLeader })
	// GetCreatureFamily is CreatureMethods::GetCreatureFamily: the
	// creature_template.family enum (CreatureData.h:178).
	methods["GetCreatureFamily"] = luaNoArgs(func() any { return state.Family })
	// GetAIName is CreatureMethods::GetAIName (Creature.cpp:2862-2865):
	// the creature_template.AIName column, banked on the motion at spawn.
	methods["GetAIName"] = luaNoArgs(func() any { return state.AIName })
	// GetScriptName is CreatureMethods::GetScriptName (Creature.cpp:2867-2870):
	// the script name the motion was banked with at spawn (ScriptName).
	methods["GetScriptName"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.ScriptName
		}
		return ""
	})
	// GetWanderRadius is CreatureMethods::GetWanderRadius
	// (CreatureMethods.h:424-430, Trinity): Creature::GetWanderDistance —
	// the spawn wander distance, motion.Wander.
	methods["GetWanderRadius"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return float64(motion.Wander)
		}
		return float64(0)
	})
	// SetWanderRadius is CreatureMethods::SetWanderRadius
	// (CreatureMethods.h:1062-1072, Trinity): Creature::SetWanderDistance.
	methods["SetWanderRadius"] = func(_ context.Context, args []any) ([]any, error) {
		dist, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID); motion != nil {
			motion.Wander = float64(dist)
		}
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// GetWaypointPath is CreatureMethods::GetWaypointPath
	// (CreatureMethods.h:440-446, Trinity): the current waypoint path ID,
	// motion.PathID.
	methods["GetWaypointPath"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.PathID
		}
		return uint32(0)
	})
	// GetDefaultMovementType is CreatureMethods::GetDefaultMovementType:
	// m_defaultMovementType (Creature.h:110) — the spawn movement type,
	// motion.MoveType (1 random, 2 waypoint, 0 idle, MovementDefines.h:28-30).
	methods["GetDefaultMovementType"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.MoveType
		}
		return uint32(0)
	})
	// SetDefaultMovementType is Creature.h:110's setter — a pure field
	// write in C++, no generator switch.
	methods["SetDefaultMovementType"] = func(_ context.Context, args []any) ([]any, error) {
		moveType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID); motion != nil {
			motion.MoveType = moveType
		}
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// IsInEvadeMode is CreatureMethods::IsInEvadeMode: motion.Evading —
	// the creature is returning to its spawn position from combat.
	methods["IsInEvadeMode"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		return motion != nil && motion.Evading
	})
	// IsSummon is Unit::IsSummon (Unit.h:837 — UNIT_MASK_SUMMON):
	// the handler-surface twin lives in lua_creature_events.go; this
	// session binding reads the same creaturemotion IsTempSummon
	// flag, stamped only by the summon bridge.
	methods["IsSummon"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		return motion != nil && motion.IsTempSummon
	})
	// IsCritter is Unit::IsCritter (Unit.h:1022): the creature template
	// type is CREATURE_TYPE_CRITTER (SharedDefines.h:2668, 8). The
	// handler-surface twin lives in lua_creature_events.go; this session
	// binding reads the same creaturemotion CreatureType.
	methods["IsCritter"] = luaNoArgs(func() any {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		return motion != nil && motion.CreatureType == creatureTypeCritter
	})
	// IsTargetableForAttack is CreatureMethods::IsTargetableForAttack
	// (CreatureMethods.h:55-64): Unit::isTargetableForAttack(checkFakeDeath
	// = mustBeDead) (Unit.cpp:8504-8516) — alive, no NON_ATTACKABLE
	// (0x2) / NOT_SELECTABLE flag, no UNIT_STATE_UNATTACKABLE, and when
	// mustBeDead no UNIT_STATE_DIED (Go: the feign-death flag twin).
	// UNIT_STATE_UNATTACKABLE has no Go model, so that arm is vacuous here.
	// NOT_SELECTABLE (0x02000000) is modeled live (vehicle.go:818 sets it on
	// players; creaturemotion.go:4031 consults creature unitFlags) and
	// read here, the Unit::isTargetableForAttack twin
	// (Unit.cpp:8504-8516).
	methods["IsTargetableForAttack"] = func(_ context.Context, args []any) ([]any, error) {
		mustBeDead := false
		if len(args) > 0 {
			if b, ok := args[0].(bool); ok {
				mustBeDead = b
			}
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil || motion.Health == 0 {
			return []any{false}, nil
		}
		if motion.UnitFlags&(unitFlagNonAttackable|unitFlagNotSelectable) != 0 {
			return []any{false}, nil
		}
		if mustBeDead && motion.UnitFlags2&unitFlag2FeignDeath != 0 {
			return []any{false}, nil
		}
		return []any{true}, nil
	}
	// GetNPCFlags is CreatureMethods::GetNPCFlags
	// (CreatureMethods.h:861-865): GetUInt32Value(UNIT_NPC_FLAGS), read
	// from the motion's live NPCFlags (initialized from the template
	// npcflag at spawn).
	methods["GetNPCFlags"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.NPCFlags
		}
		return state.NPCFlags
	})
	// SetNPCFlags is CreatureMethods::SetNPCFlags
	// (CreatureMethods.h:909-915): SetUInt32Value(UNIT_NPC_FLAGS, flags) —
	// the motion field plus the values-update broadcast twin.
	methods["SetNPCFlags"] = func(_ context.Context, args []any) ([]any, error) {
		flags, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion != nil {
			motion.NPCFlags = flags
		}
		s.server.motionMu.Unlock()
		if motion != nil {
			s.server.broadcastCreatureValuesUpdateInInstance(state.Map, state.InstanceID, state.GUID, map[int]uint32{unitFieldNPCFlags: flags})
		}
		return nil, nil
	}
	// IsReputationGainDisabled is CreatureMethods::IsReputationGainDisabled:
	// Creature::IsReputationGainDisabled (Creature.h:321) reads the
	// DisableReputationGain field (default false, Creature.cpp:269).
	methods["IsReputationGainDisabled"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.DisableReputationGain
		}
		return false
	})
	// SetDisableReputationGain is Creature::SetDisableReputationGain
	// (Creature.h:320).
	methods["SetDisableReputationGain"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("disable is required")
		}
		disable, ok := args[0].(bool)
		if !ok {
			return nil, fmt.Errorf("disable must be a boolean")
		}
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID); motion != nil {
			motion.DisableReputationGain = disable
		}
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// CanAggro is CreatureMethods::CanAggro (CreatureMethods.h:138-147,
	// Trinity): !HasFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_IMMUNE_TO_NPC)
	// (Unit.h:1045 IsImmuneToNPC, 0x200, UnitDefines.h:133) — the live
	// motion.UnitFlags when banked, the unit_flags template snapshot
	// otherwise.
	methods["CanAggro"] = luaNoArgs(func() any {
		if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
			return motion.UnitFlags&unitFlagImmuneToNPC == 0
		}
		return state.UnitFlags&unitFlagImmuneToNPC == 0
	})
	// SetAggroEnabled is CreatureMethods::SetAggroEnabled
	// (CreatureMethods.h:1005-1018, Trinity): allow=true removes
	// UNIT_FLAG_IMMUNE_TO_NPC, allow=false sets it — the motion field plus
	// the values-update broadcast twin.
	methods["SetAggroEnabled"] = func(_ context.Context, args []any) ([]any, error) {
		allow := true
		if len(args) > 0 {
			var ok bool
			allow, ok = args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("allow must be a boolean")
			}
		}
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion != nil {
			if allow {
				motion.UnitFlags &^= unitFlagImmuneToNPC
			} else {
				motion.UnitFlags |= unitFlagImmuneToNPC
			}
			motion.UnitFlagsKnown = true
		}
		s.server.motionMu.Unlock()
		if motion != nil {
			s.server.broadcastCreatureValuesUpdateInInstance(state.Map, state.InstanceID, state.GUID, map[int]uint32{unitFieldFlags: motion.UnitFlags})
		}
		return nil, nil
	}
	// SetEquipmentSlots is CreatureMethods::SetEquipmentSlots
	// (CreatureMethods.h:982-994, Trinity): SetUInt32Value
	// (UNIT_VIRTUAL_ITEM_SLOT_ID + i, slot) for the three virtual item
	// slots (UpdateFields.h:116, Go index 56) — the values-update
	// broadcast is the SetUInt32Value twin. A slot passed as 0xFFFFFFFF
	// is left untouched, mirroring ScriptedAI::SetEquipmentSlots'
	// EQUIP_NO_CHANGE = -1 skip semantics (ScriptedCreature.h:226,
	// ScriptedCreature.cpp:473-477: slots < 0 are never written), since
	// Lua uint32 args cannot carry -1.
	methods["SetEquipmentSlots"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 3 {
			return nil, fmt.Errorf("main_hand, off_hand and ranged are required")
		}
		slots := make([]uint32, 3)
		for i := range slots {
			slot, err := luaUint32Arg(args, i)
			if err != nil {
				return nil, err
			}
			slots[i] = slot
		}
		updates := map[int]uint32{}
		for i, slot := range slots {
			if slot == 0xFFFFFFFF {
				continue
			}
			updates[unitVirtualItemSlotID+i] = slot
		}
		if len(updates) > 0 {
			// The live virtual-item slots feed creatureSpellAmmoData
			// (boss_ai.go): a scripted override replaces the DB row
			// for later casts, like C++ SetUInt32Value on the live
			// Unit fields.
			if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
				for i, slot := range slots {
					if slot == 0xFFFFFFFF {
						continue
					}
					motion.VirtualItems[i] = slot
				}
				motion.VirtualItemsKnown = true
			}
			s.server.broadcastCreatureValuesUpdateInInstance(state.Map, state.InstanceID, state.GUID, updates)
		}
		return nil, nil
	}
	// luaTapMotion resolves the creature motion for the tap/loot-recipient
	// methods below (Creature.cpp:1328-1355 SetLootRecipient state:
	// TapPlayerGUID/TapGroupID).
	luaTapMotion := func() *creatureMotion { return s.luaCreatureMotion(state.GUID, state.Entry) }
	// GetPhaseMask/SetPhaseMask are WorldObject::GetPhaseMask/SetPhaseMask
	// (WorldObjectMethods.h:55-61) with Creature dispatch, the
	// session-creature twin of the handler binding
	// (lua_creature_events.go): effective-mask read, setCreaturePhaseMask
	// write (propagation, strip, passengers, forced tail when update,
	// default true). A despawned motion reads PHASEMASK_NORMAL and
	// sets nothing.
	methods["GetPhaseMask"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil || s.server == nil {
			return []any{uint32(1)}, nil
		}
		return []any{s.server.creatureEffectivePhaseMask(motion)}, nil
	}
	methods["SetPhaseMask"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("SetPhaseMask requires a phase mask")
		}
		mask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if motion := luaTapMotion(); motion != nil && s.server != nil {
			s.server.setCreaturePhaseMask(motion, mask, luaOptionalBoolArg(args, 1, true))
		}
		return nil, nil
	}
	// GetContactPoint is WorldObject::GetContactPoint (Object.cpp:3334-3338)
	// via luaContactPoint, the session-creature twin of the handler
	// binding: this creature is the target, args[0] the searcher.
	methods["GetContactPoint"] = func(_ context.Context, args []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil || s.server == nil {
			return []any{state.X, state.Y, state.Z}, nil
		}
		s.server.motionMu.Lock()
		mapID, instanceID := motion.Map, motion.InstanceID
		x, y, z := motion.X, motion.Y, motion.Z
		reach := motion.combatReachOrDefault()
		var hover float32
		if motion.Hovering {
			hover = motion.HoverHeight
		}
		s.server.motionMu.Unlock()
		return luaContactPoint(s.server, mapID, instanceID, x, y, z, reach, hover, args)
	}
	// IsTappedBy is CreatureMethods::IsTappedBy
	// (CreatureMethods.h:104-113, Trinity): Creature::isTappedBy
	// (Creature.cpp:1362-1375) — the player GUID matches the loot
	// recipient, or the player is in the recipient group.
	methods["IsTappedBy"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("player is required")
		}
		target, ok := args[0].(*scripting.Object)
		if !ok || target == nil {
			return nil, fmt.Errorf("player is required")
		}
		playerGUID, ok := objectUint64Field(target, "GUID")
		if !ok || playerGUID == 0 {
			return nil, fmt.Errorf("player is required")
		}
		motion := luaTapMotion()
		if motion == nil {
			return []any{false}, nil
		}
		if playerGUID == motion.TapPlayerGUID {
			return []any{true}, nil
		}
		if motion.TapGroupID == 0 {
			return []any{false}, nil
		}
		if sess := s.server.findSessionByGUID(playerGUID); sess != nil && sess.groupID != 0 && sess.groupID == motion.TapGroupID {
			return []any{true}, nil
		}
		return []any{false}, nil
	}
	// HasLootRecipient is CreatureMethods::HasLootRecipient
	// (CreatureMethods.h:118-128, Trinity): Creature::hasLootRecipient
	// (Creature.h:218) — a loot recipient player or group is set.
	methods["HasLootRecipient"] = luaNoArgs(func() any {
		motion := luaTapMotion()
		return motion != nil && (motion.TapPlayerGUID != 0 || motion.TapGroupID != 0)
	})
	// SetLootRecipient is Creature::SetLootRecipient (Creature.cpp:1328-1355,
	// withGroup defaults true), the session-creature twin of the handler
	// binding (lua_creature_events.go): nil clears the recipient and sheds
	// LOOTABLE|TAPPED; a player sets TapPlayerGUID plus the player's group
	// when withGroup holds and the player has one (a groupless player
	// leaves the previous group untouched, Creature.cpp:1350-1352), else
	// clears the group; TAPPED is set with a broadcast. A pet/charmed
	// arg resolves through its charmer/owner player; a wild creature or
	// vehicle arg resolves to nil and stays a no-op.
	methods["SetLootRecipient"] = func(_ context.Context, args []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil {
			return nil, nil
		}
		withGroup := true
		if len(args) > 1 {
			if b, ok := args[1].(bool); ok {
				withGroup = b
			}
		}
		if len(args) == 0 || args[0] == nil {
			s.server.motionMu.Lock()
			motion.TapPlayerGUID, motion.TapGroupID = 0, 0
			motion.DynamicFlags &^= unitDynFlagTapped | unitDynFlagLootable
			dynFlags := motion.DynamicFlags
			mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
			s.server.motionMu.Unlock()
			s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldDynamicFlags: dynFlags})
			return nil, nil
		}
		playerGUID := luaObjectGUID(args[0])
		if playerGUID == 0 {
			return nil, nil
		}
		sess := s.server.findSessionByGUID(playerGUID)
		if sess == nil {
			if argMotion := s.server.findCreatureMotion(motion.Map, motion.InstanceID, playerGUID); argMotion != nil {
				sess = s.server.ownerPlayerSessionOfMotion(argMotion)
			}
			if sess == nil {
				return nil, nil
			}
			playerGUID = sess.playerGUID
		}
		s.server.motionMu.Lock()
		motion.TapPlayerGUID = playerGUID
		if withGroup {
			if sess.groupID != 0 {
				motion.TapGroupID = sess.groupID
			}
		} else {
			motion.TapGroupID = 0
		}
		motion.DynamicFlags |= unitDynFlagTapped
		dynFlags := motion.DynamicFlags
		mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
		s.server.motionMu.Unlock()
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldDynamicFlags: dynFlags})
		return nil, nil
	}
	// SaveToDB is CreatureMethods::SaveToDB (CreatureMethods.h:1255):
	// Creature::SaveToDB() (Creature.cpp:1374) via saveCreatureToDB, the
	// session-creature twin of the handler binding.
	methods["SaveToDB"] = func(ctx context.Context, _ []any) ([]any, error) {
		if motion := luaTapMotion(); motion != nil {
			s.server.saveCreatureToDB(ctx, motion)
		}
		return nil, nil
	}
	// GetLootRecipient is CreatureMethods::GetLootRecipient: the tapping
	// player object, nil when untapped (Eluna::Push((Player*)nullptr)).
	methods["GetLootRecipient"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil || motion.TapPlayerGUID == 0 {
			return []any{nil}, nil
		}
		if player := s.server.findPlayer(motion.TapPlayerGUID); player != nil {
			return []any{player}, nil
		}
		return []any{nil}, nil
	}
	// GetLootRecipientGroup is CreatureMethods::GetLootRecipientGroup:
	// the tapping group object, nil when the tap carries no group.
	methods["GetLootRecipientGroup"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil || motion.TapGroupID == 0 {
			return []any{nil}, nil
		}
		if g := groupLuaObject(s.server, s.server.findGroupByID(motion.TapGroupID)); g != nil {
			return []any{g}, nil
		}
		return []any{nil}, nil
	}
	// IsDamageEnoughForLootingAndReward is
	// CreatureMethods::IsDamageEnoughForLootingAndReward:
	// Creature::m_PlayerDamageReq at 0 (Creature.h:322-325), lowered by
	// every player-attributed hit.
	methods["IsDamageEnoughForLootingAndReward"] = luaNoArgs(func() any {
		motion := luaTapMotion()
		return motion != nil && motion.PlayerDamageReq == 0
	})
	// GetLootMode is CreatureMethods::GetLootMode (CreatureMethods.h:881-885):
	// Creature::GetLootMode (Creature.h:224) returns the m_LootMode bitmask.
	methods["GetLootMode"] = luaNoArgs(func() any {
		motion := luaTapMotion()
		if motion == nil {
			return uint32(lootModeDefault)
		}
		return uint32(motion.LootMode)
	})
	// HasLootMode is CreatureMethods::HasLootMode (CreatureMethods.h:395-401):
	// Creature::HasLootMode (Creature.h:225) tests (m_LootMode & lootMode) != 0.
	methods["HasLootMode"] = func(_ context.Context, args []any) ([]any, error) {
		mode, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := luaTapMotion()
		return []any{motion != nil && motion.LootMode&uint16(mode) != 0}, nil
	}
	// mutateLootMode applies fn to the live creature motion's LootMode bitmask
	// (Creature::m_LootMode, Creature.h:482) under the motion lock.
	mutateLootMode := func(fn func(*creatureMotion)) {
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID); motion != nil {
			fn(motion)
		}
		s.server.motionMu.Unlock()
	}
	// SetLootMode is CreatureMethods::SetLootMode (CreatureMethods.h:935-942):
	// Creature::SetLootMode (Creature.h:226) assigns m_LootMode.
	methods["SetLootMode"] = func(_ context.Context, args []any) ([]any, error) {
		mode, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mutateLootMode(func(motion *creatureMotion) { motion.LootMode = uint16(mode) })
		return nil, nil
	}
	// AddLootMode is CreatureMethods::AddLootMode (CreatureMethods.h:1318-1327):
	// Creature::AddLootMode (Creature.h:227) ORs the mode in.
	methods["AddLootMode"] = func(_ context.Context, args []any) ([]any, error) {
		mode, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mutateLootMode(func(motion *creatureMotion) { motion.LootMode |= uint16(mode) })
		return nil, nil
	}
	// RemoveLootMode is CreatureMethods::RemoveLootMode (CreatureMethods.h:1305-1316):
	// Creature::RemoveLootMode (Creature.h:228) clears the mode bits.
	methods["RemoveLootMode"] = func(_ context.Context, args []any) ([]any, error) {
		mode, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mutateLootMode(func(motion *creatureMotion) { motion.LootMode &^= uint16(mode) })
		return nil, nil
	}
	// ResetLootMode is CreatureMethods::ResetLootMode (CreatureMethods.h:1297-1301):
	// Creature::ResetLootMode (Creature.h:229) restores LOOT_MODE_DEFAULT.
	methods["ResetLootMode"] = func(_ context.Context, _ []any) ([]any, error) {
		mutateLootMode(func(motion *creatureMotion) { motion.LootMode = lootModeDefault })
		return nil, nil
	}
	// HasSpell is CreatureMethods::HasSpell (CreatureMethods.h:287-294):
	// Creature::HasSpell (Creature.cpp:2730-2733) scans the fixed
	// m_spells[MAX_CREATURE_SPELLS] array — Go's motion.Spells slice
	// (template spells with no SpellInfo were already zeroed at load,
	// ObjectMgr.cpp:1159-1164, matching loadCreatureSpells' DBC gate).
	// The zero padding is part of the array, so HasSpell(0) is true
	// whenever fewer than 8 slots are filled.
	methods["HasSpell"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := luaTapMotion()
		if motion == nil {
			return []any{false}, nil
		}
		if spell == 0 {
			return []any{len(motion.Spells) < 8}, nil
		}
		for _, id := range motion.Spells {
			if id == spell {
				return []any{true}, nil
			}
		}
		return []any{false}, nil
	}
	// luaCreatureCooldownEnds resolves a creature's cooldown ends for
	// spell, pruning expired entries first under motionMu
	// (SpellHistory::Update per-tick sweep, Unit.cpp:3018, via
	// pruneCreatureSpellCooldowns — the same point
	// creatureSpellHistoryReady prunes at): the spell's own end from
	// SpellCooldowns and its DBC category's end from
	// SpellCategoryCooldowns (the _categoryCooldowns twin,
	// last-setter-wins per recordCreatureSpellCooldown). The category
	// resolves from the DBC row, falling back to the recorded
	// SpellCooldownCategories entry when the spell has no DBC row —
	// the file's documented deviation (GetCreatureSpellCooldownDelay
	// comment) that the Go model tracks cooldowns without spell DBC
	// rows. No same-category scan is needed: the category-keyed map
	// already holds the last setter's end. The returned category is 0
	// when the motion no longer resolves or the spell has no category.
	luaCreatureCooldownEnds := func(spell uint32) (ownEnd, catEnd time.Time, ownOK, catOK bool, category uint32) {
		if s.server == nil {
			return time.Time{}, time.Time{}, false, false, 0
		}
		if s.server.Data != nil {
			if spellInfo, found, spellErr := s.server.Data.Spell(spell); spellErr == nil && found {
				category = spellInfo.Category
			}
		}
		now := time.Now()
		s.server.motionMu.Lock()
		defer s.server.motionMu.Unlock()
		motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID)
		if motion == nil {
			return time.Time{}, time.Time{}, false, false, 0
		}
		s.server.pruneCreatureSpellCooldowns(motion, now)
		ownEnd, ownOK = motion.SpellCooldowns[spell]
		if category == 0 {
			category = motion.SpellCooldownCategories[spell]
		}
		if category != 0 {
			catEnd, catOK = motion.SpellCategoryCooldowns[category]
		}
		return ownEnd, catEnd, ownOK, catOK, category
	}
	// HasSpellCooldown is CreatureMethods::HasSpellCooldown
	// (CreatureMethods.h:321-331, Trinity):
	// GetSpellHistory()->HasCooldown(spellId) — the spell's own entry
	// or its DBC category's entry (SpellHistory.cpp:473-487); the
	// prune inside luaCreatureCooldownEnds makes presence imply
	// unexpired, matching C++'s per-tick Update sweep.
	methods["HasSpellCooldown"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		_, _, ownOK, catOK, _ := luaCreatureCooldownEnds(spell)
		return []any{ownOK || catOK}, nil
	}
	// AddSpellCooldown is SpellHistory::AddCooldown
	// (SpellHistory.cpp:395-407) for creatures: the per-spell entry in
	// motion.SpellCooldowns, written under the motion lock like the
	// boss_ai.go cast path. The cheat-death npcbot leg writes the
	// 1-minute 31231 cooldown here.
	methods["AddSpellCooldown"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("AddSpellCooldown requires a spell id and a duration in milliseconds")
		}
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		durationMs, err := luaInt64Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if durationMs <= 0 || s.server == nil {
			return nil, nil
		}
		end := time.Now().Add(time.Duration(durationMs) * time.Millisecond)
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(state.Map, state.InstanceID, state.GUID); motion != nil {
			if motion.SpellCooldowns == nil {
				motion.SpellCooldowns = make(map[uint32]time.Time)
			}
			motion.SpellCooldowns[spell] = end
		}
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// GetUnitCriticalChanceAgainst is Unit::GetUnitCriticalChanceAgainst
	// (Unit.cpp:2901-2905) for creatures, in percent: the 5% base plus
	// SPELL_AURA_MOD_WEAPON_CRIT_PERCENT (52) and SPELL_AURA_MOD_CRIT_PCT
	// (290), gated on !CREATURE_FLAG_EXTRA_NO_CRIT (0x20000) — the
	// creaturemotion roll arm — against the critTakenBP victim arms.
	// Resilience applies when the creature attacker can apply it
	// (Unit::CanApplyResilience, Unit.cpp:12333: player-owned, not a
	// vehicle), reducing the done+flats base through the victim's — or
	// a creature victim's owner's — rating, the creaturemotion roll
	// convention. An unresolvable target reads 0.
	methods["GetUnitCriticalChanceAgainst"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("GetUnitCriticalChanceAgainst requires an attack type and a target")
		}
		attackType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if attackType > uint32(protocol.RangedAttack) {
			return nil, fmt.Errorf("GetUnitCriticalChanceAgainst requires attack type 0 (base), 1 (offhand) or 2 (ranged)")
		}
		targetGUID := luaObjectGUID(args[1])
		if targetGUID == 0 || s.server == nil {
			return []any{float64(0)}, nil
		}
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return []any{float64(0)}, nil
		}
		ranged := attackType == uint32(protocol.RangedAttack)
		attackerKey := creatureAuraKeyForMotion(motion)
		adjustBP := s.server.creatureAuraTypeSum(attackerKey, spellAuraModWeaponCritPercent)*100 +
			s.server.creatureAuraTypeSum(attackerKey, spellAuraModCritPct)*100 +
			s.server.creatureBotCritAdjustBP(motion)
		if motion.FlagsExtra&0x00020000 != 0 {
			adjustBP = -500
		}
		flatBP, weaponBP, isPlayerVictim, victimLevel, victimSess := s.server.critTakenBP(motion.GUID, targetGUID, motion.Map, motion.InstanceID, ranged)
		var victimDefenseSkill uint32
		if isPlayerVictim && victimSess != nil {
			victimDefenseSkill = victimSess.defenseSkillValue(false)
		} else if !isPlayerVictim {
			// GetCreatureDefense (Creature.cpp:3716) bot-victim arm
			// of GetDefenseSkillValue (Unit.cpp:2650-2651).
			if vm := s.server.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil {
				victimDefenseSkill = s.server.creatureDefense(vm)
			}
		}
		critReductionBP := int32(0)
		if s.server.creatureCasterCanApplyResilience(motion) {
			resilCR := CombatRatingCritTakenMelee
			if ranged {
				resilCR = CombatRatingCritTakenRanged
			}
			resilBaseBP := int32(500) + adjustBP + flatBP
			if isPlayerVictim && victimSess != nil {
				victimSess.applyResilienceToMeleeCritChance(true, resilCR, &resilBaseBP)
				critReductionBP = int32(500) + adjustBP + flatBP - resilBaseBP
			} else if !isPlayerVictim {
				if vm := s.server.findCreatureMotion(motion.Map, motion.InstanceID, targetGUID); vm != nil && s.server.creatureVictimTakesResilience(vm) {
					if ownerSess := s.server.ownerPlayerSessionOfMotion(vm); ownerSess != nil {
						ownerSess.applyResilienceToMeleeCritChance(true, resilCR, &resilBaseBP)
						critReductionBP = int32(500) + adjustBP + flatBP - resilBaseBP
					}
				}
			}
		}
		bp := meleeCritChanceAgainstBP(uint8(motion.Level), victimLevel, isPlayerVictim, 0, flatBP, weaponBP, critReductionBP, adjustBP, victimDefenseSkill, int32(motion.Level)*5)
		return []any{float64(bp) / 100}, nil
	}
	// GetCreatureSpellCooldownDelay is
	// CreatureMethods::GetCreatureSpellCooldownDelay
	// (CreatureMethods.h:590-605, Trinity):
	// GetSpellHistory()->GetRemainingCooldown, in milliseconds (0 when no
	// cooldown; the SpellInfo-exists gate has no Go twin — the Go model
	// tracks cooldowns without spell DBC rows). The own entry's End
	// answers first (SpellHistory.cpp:494-515); only a spell with no
	// own entry falls through to its DBC category's end.
	methods["GetCreatureSpellCooldownDelay"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		ownEnd, catEnd, ownOK, catOK, _ := luaCreatureCooldownEnds(spell)
		end, ok := ownEnd, ownOK
		if !ok {
			end, ok = catEnd, catOK
		}
		if !ok {
			return []any{uint32(0)}, nil
		}
		remaining := end.Sub(time.Now())
		if remaining < 0 {
			remaining = 0
		}
		return []any{uint32(remaining.Milliseconds())}, nil
	}
	// HasCategoryCooldown is CreatureMethods::HasCategoryCooldown
	// (CreatureMethods.h:260-279, Trinity): the spell has a nonzero
	// DBC category and is on cooldown — GetSpellHistory()->HasCooldown
	// (SpellHistory.cpp:473-487), own entry or category entry. The old
	// arm read only the spell's own end, so a category cooldown set by
	// a sibling spell answered false.
	methods["HasCategoryCooldown"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		_, _, ownOK, catOK, category := luaCreatureCooldownEnds(spell)
		return []any{category != 0 && (ownOK || catOK)}, nil
	}
	// GetAITargetsCount is CreatureMethods::GetAITargetsCount
	// (CreatureMethods.h:841-853, Trinity): the threatened-by-me list size.
	methods["GetAITargetsCount"] = luaNoArgs(func() any {
		motion := luaTapMotion()
		if motion == nil || motion.ThreatMgr == nil {
			return 0
		}
		return len(motion.ThreatMgr.SortedEntries())
	})
	// GetAITargets is CreatureMethods::GetAITargets
	// (CreatureMethods.h:807-839, Trinity): the threatened-by-me victims
	// as Unit objects (players first-resolved, then creatures).
	methods["GetAITargets"] = func(ctx context.Context, _ []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil || motion.ThreatMgr == nil {
			return []any{[]any{}}, nil
		}
		targets := []any{}
		for _, entry := range motion.ThreatMgr.SortedEntries() {
			if player := s.server.findPlayer(entry.VictimGUID); player != nil {
				targets = append(targets, player)
				continue
			}
			if creature := s.luaCreature(ctx, entry.VictimGUID); creature != nil {
				targets = append(targets, creature)
			}
		}
		return []any{targets}, nil
	}

	// GetAttackDistance is Creature::GetAttackDistance (Creature.cpp:2015-2058),
	// the session-creature twin of the handler binding; a motion that no
	// longer resolves reads 0.
	methods["GetAttackDistance"] = func(ctx context.Context, args []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil {
			return []any{float32(0)}, nil
		}
		targetLevel, targetDetected, _, ok := s.server.creatureDistanceTarget(args, motion.Map, motion.InstanceID)
		if !ok {
			return nil, fmt.Errorf("GetAttackDistance requires a Unit target")
		}
		return []any{s.server.creatureAttackDistance(ctx, motion, targetLevel, targetDetected)}, nil
	}
	// GetAggroRange is Creature::GetAggroRange (Creature.cpp:3130-3174),
	// the session-creature twin of the handler binding; non-pets read 0.
	methods["GetAggroRange"] = func(ctx context.Context, args []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil {
			return []any{float32(0)}, nil
		}
		targetLevel, targetDetected, targetMotion, ok := s.server.creatureDistanceTarget(args, motion.Map, motion.InstanceID)
		if !ok {
			return nil, fmt.Errorf("GetAggroRange requires a Unit target")
		}
		if !motionIsPet(motion) {
			return []any{float32(0)}, nil
		}
		ownDetect := s.server.creatureAuraTypeSum(creatureAuraKeyForMotion(motion), spellAuraModDetectRange)
		return []any{creatureAggroRange(motion, s.server.levelForTargetCreature(targetMotion, motion.Level, targetLevel), ownDetect, targetDetected)}, nil
	}
	// SelectVictim is Creature::SelectVictim (Creature.cpp:1194-1258),
	// the session-creature twin of the handler binding: threat-list
	// victim, else the pet getAttackerForHelper leg (petSelectNextTarget)
	// for a threat-less pet/summon.
	methods["SelectVictim"] = func(ctx context.Context, _ []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil {
			return []any{nil}, nil
		}
		var victimGUID uint64
		if motionCanHaveThreatList(motion) {
			if motion.ThreatMgr == nil {
				return []any{nil}, nil
			}
			victimGUID = motion.ThreatMgr.GetCurrentVictim()
		} else {
			// Creature::SelectVictim (Creature.cpp:1200-1220): a
			// threat-less pet/summon takes its attacker helper's
			// target via petSelectNextTarget (PetAI::SelectNextTarget).
			victimGUID = s.server.petSelectNextTarget(motion, motion.OwnerGUID)
		}
		if victimGUID == 0 {
			return []any{nil}, nil
		}
		if player := s.server.findPlayer(victimGUID); player != nil {
			if sess := s.server.findSessionByGUID(victimGUID); sess != nil && sess.player != nil && sess.player.Map == motion.Map && sess.player.InstanceID == motion.InstanceID && sess.player.Health > 0 {
				return []any{player}, nil
			}
			return []any{nil}, nil
		}
		if creature := s.luaCreature(ctx, victimGUID); creature != nil {
			if target := s.server.findCreatureMotion(motion.Map, motion.InstanceID, victimGUID); target != nil && target.Health > 0 {
				return []any{creature}, nil
			}
		}
		return []any{nil}, nil
	}
	// GetAITarget is CreatureMethods::GetAITarget (CreatureMethods.h:706-799,
	// Trinity), the session-creature twin of the handler binding.
	methods["GetAITarget"] = func(ctx context.Context, args []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil {
			return []any{nil}, nil
		}
		targetType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		playerOnly := false
		if len(args) >= 2 && args[1] != nil {
			b, ok := args[1].(bool)
			if !ok {
				return nil, fmt.Errorf("GetAITarget requires a bool playerOnly")
			}
			playerOnly = b
		}
		var position uint32
		if len(args) >= 3 && args[2] != nil {
			position, err = luaUint32Arg(args, 2)
			if err != nil {
				return nil, err
			}
		}
		var dist float32
		if len(args) >= 4 && args[3] != nil {
			dist, err = luaGenericFloat32Arg(args, 3)
			if err != nil {
				return nil, err
			}
		}
		var aura int32
		if len(args) >= 5 && args[4] != nil {
			aura, err = luaInt32Arg(args, 4)
			if err != nil {
				return nil, err
			}
		}
		guid, err := s.server.selectAIThreatTarget(motion, targetType, playerOnly, position, dist, aura)
		if err != nil {
			return nil, err
		}
		if guid == 0 {
			return []any{nil}, nil
		}
		if player := s.server.findPlayer(guid); player != nil {
			return []any{player}, nil
		}
		if creature := s.luaCreature(ctx, guid); creature != nil {
			return []any{creature}, nil
		}
		return []any{nil}, nil
	}
	// GetCurrentWaypointId is CreatureMethods::GetCurrentWaypointId
	// (CreatureMethods.h:452-458, Trinity), the session-creature twin of
	// the handler binding; a motion that no longer resolves reads 0.
	methods["GetCurrentWaypointId"] = luaNoArgs(func() any {
		motion := luaTapMotion()
		if motion == nil {
			return uint32(0)
		}
		return motion.LastWaypointID
	})
	// MoveWaypoint is CreatureMethods::MoveWaypoint (CreatureMethods.h:1196-1203),
	// the session-creature twin of the handler binding.
	methods["MoveWaypoint"] = func(ctx context.Context, _ []any) ([]any, error) {
		if motion := luaTapMotion(); motion != nil {
			s.server.startCreatureWaypoint(ctx, motion)
		}
		return nil, nil
	}
	// MovePath is MotionMaster::MovePath (MotionMaster.cpp:1016-1023),
	// the session-creature twin of the handler binding.
	methods["MovePath"] = func(ctx context.Context, args []any) ([]any, error) {
		pathID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		repeatable := false
		if len(args) >= 2 {
			b, ok := args[1].(bool)
			if !ok {
				return nil, fmt.Errorf("MovePath requires a bool repeatable")
			}
			repeatable = b
		}
		if motion := luaTapMotion(); motion != nil {
			s.server.startCreaturePath(ctx, motion, pathID, repeatable)
		}
		return nil, nil
	}
	// SetWalk is Creature::SetWalk (Creature.cpp:3012-3021), the
	// session-creature twin of the handler binding.
	methods["SetWalk"] = func(_ context.Context, args []any) ([]any, error) {
		// CHECKVAL<bool>(L, 2, true) twin: only literal false disables.
		enable := !(len(args) >= 1 && args[0] == false)
		motion := luaTapMotion()
		if motion == nil {
			return nil, nil
		}
		s.server.creatureSetWalk(motion, enable)
		return nil, nil
	}
	// SetFFA is UnitMethods::SetFFA (UnitMethods.h:1851-1890, TRINITY
	// leg), the session-creature twin of the handler binding: the
	// FFA_PVP byte flag on the motion PVPFlags slot plus the
	// controlled-unit fan-out (fanOutFFAFlagToControlled,
	// m_Controlled enumeration across all maps).
	methods["SetFFA"] = func(_ context.Context, args []any) ([]any, error) {
		apply := true
		if len(args) >= 1 {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetFFA requires a bool")
			}
			apply = b
		}
		motion := luaTapMotion()
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		if apply {
			motion.PVPFlags |= pvpFlagFFA
		} else {
			motion.PVPFlags &^= pvpFlagFFA
		}
		motion.PVPFlagsKnown = true
		s.server.motionMu.Unlock()
		s.server.fanOutFFAFlagToControlled(state.GUID, apply)
		return nil, nil
	}
	// SetPvP is UnitMethods::SetPvP (UnitMethods.h:1466-1474), the
	// session-creature twin of the handler binding: the PvP byte flag
	// only, no timer or contested-flag arm.
	methods["SetPvP"] = func(_ context.Context, args []any) ([]any, error) {
		apply := true
		if len(args) >= 1 {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetPvP requires a bool")
			}
			apply = b
		}
		motion := luaTapMotion()
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		if apply {
			motion.PVPFlags |= pvpFlagPvP
		} else {
			motion.PVPFlags &^= pvpFlagPvP
		}
		motion.PVPFlagsKnown = true
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// GetStat is UnitMethods::GetStat (UnitMethods.h:726-734), the
	// session-creature twin of the handler binding: the live motion
	// stats array, nil on a despawned motion or stat >= MAX_STATS (5).
	methods["GetStat"] = func(_ context.Context, args []any) ([]any, error) {
		stat, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if stat >= 5 {
			return []any{nil}, nil
		}
		motion := luaTapMotion()
		if motion == nil {
			return []any{nil}, nil
		}
		return []any{float64(motion.Stats[stat])}, nil
	}
	// GetCreatorGUID is UnitMethods::GetCreatorGUID (UnitMethods.h:633-638),
	// the session-creature twin of the handler binding: the live motion
	// UNIT_FIELD_CREATEDBY, 0 on a despawned motion.
	methods["GetCreatorGUID"] = func(_ context.Context, _ []any) ([]any, error) {
		motion := luaTapMotion()
		if motion == nil {
			return []any{uint64(0)}, nil
		}
		return []any{motion.CreatedByGUID}, nil
	}
	// SetCreatorGUID is UnitMethods::SetCreatorGUID (UnitMethods.h:1790-1797),
	// the session-creature twin of the handler binding; a despawned
	// motion is a silent no-op.
	methods["SetCreatorGUID"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		motion := luaTapMotion()
		if motion == nil {
			return nil, nil
		}
		s.server.motionMu.Lock()
		motion.CreatedByGUID = guid
		s.server.motionMu.Unlock()
		return nil, nil
	}
	// Eluna nearest/in-range family (WorldObjectMethods.h) over the
	// live motion, re-resolved at call time like the session SendUnit
	// arms: a motion that no longer resolves reads a srv-nil origin,
	// so nearest reads nil, lists read empty, and IsWithinLoS reads
	// false (the nil-player-origin convention in luaRangeOriginForPlayer).
	for name, fn := range luaRangeMethods(s.server, func() luaRangeOrigin {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return luaRangeOrigin{}
		}
		return s.server.luaRangeOriginForMotion(motion)
	}) {
		methods[name] = fn
	}
	// GetFriendlyUnitsInRange/GetUnfriendlyUnitsInRange are the Unit
	// in-range pair (UnitMethods.h:1255/1296); see
	// luaUnitFriendlyMethods in lua_worldobject_range.go.
	for name, fn := range luaUnitFriendlyMethods(s.server, func() luaRangeOrigin {
		motion := s.luaCreatureMotion(state.GUID, state.Entry)
		if motion == nil {
			return luaRangeOrigin{}
		}
		return s.server.luaRangeOriginForMotion(motion)
	}) {
		methods[name] = fn
	}
	// WorldObject timed events (WorldObjectMethods.h:867-919); see
	// luaWorldObjectEventMethods in lua_worldobject_events.go. The
	// owner re-resolves through the live motion, so a despawned
	// creature's timers are dropped at fire time.
	for name, fn := range luaWorldObjectEventMethods(s.server, state.GUID, func(ctx context.Context) (any, bool) {
		motion := luaTapMotion()
		if motion == nil {
			return nil, false
		}
		obj := s.server.luaMotionCreature(motion)
		if obj == nil {
			return nil, false
		}
		return obj, true
	}) {
		methods[name] = fn
	}
	// Eluna WorldObject sound methods (WorldObjectMethods.h:1161-1242).
	luaWorldObjectSoundMethods(s.server, nil, state.GUID, methods)
	luaUnitVisualMethods(s.server, state.GUID, methods)
	// Indexed values (ObjectMethods.h) delegate to the motion backend
	// when the motion resolves, else read the snapshot; see
	// sessionCreatureIndexedValueBackend in lua_values.go.
	registerIndexedValueMethods(methods, sessionCreatureIndexedValueBackend(s, state))
	fields := map[string]any{"Name": state.Name, "GUID": state.GUID, "Entry": state.Entry, "GossipMenuID": state.GossipMenuID, "NPCFlags": state.NPCFlags, "Map": state.Map, "MapId": state.Map, "InstanceId": state.InstanceID, "X": state.X, "Y": state.Y, "Z": state.Z, "Health": state.Health, "MaxHealth": state.MaxHealth, "Level": state.Level, "InWorld": true, "CombatReach": float32(1.5)}
	if motion := s.luaCreatureMotion(state.GUID, state.Entry); motion != nil {
		fields["CombatReach"] = motion.combatReachOrDefault()
		fields["PhaseMask"] = motion.PhaseMask
	}
	return &scripting.Object{Type: "Creature", Fields: fields, Methods: methods}
}

func (s *session) luaCreatureMotion(guid uint64, entry uint32) *creatureMotion {
	return s.findCreatureMotion(guid)
}

func (s *session) luaGameObject(ctx context.Context, guid uint64) *scripting.Object {
	if uint16(guid>>48) != 0xF110 {
		return nil
	}
	low := uint32(guid & 0x00FFFFFF)
	entry := uint32((guid >> 24) & 0x00FFFFFF)
	state, ok := s.server.loadLuaGameObject(ctx, low, entry)
	if !ok || s.player == nil || state.Map != s.player.Map {
		return nil
	}
	state.InstanceID = s.player.InstanceID
	if s.server.isGameObjectHiddenInInstance(state.Map, state.InstanceID, state.GUID) {
		return nil
	}
	return s.server.luaGameObjectObject(state)
}

func (srv *Server) loadLuaGameObject(ctx context.Context, low, entry uint32) (luaGameObjectState, bool) {
	var state luaGameObjectState
	var mapID int64
	var size float64
	if err := srv.WorldStore.DB.QueryRowContext(ctx, "SELECT g.guid, g.id, t.displayId, t.name, g.map, g.position_x, g.position_y, g.position_z, g.orientation, t.type, t.size, COALESCE(g.phaseMask, 0) FROM gameobject AS g JOIN gameobject_template AS t ON t.entry = g.id WHERE g.guid = ? AND g.id = ?", low, entry).Scan(&state.LowGUID, &state.Entry, &state.DisplayID, &state.Name, &mapID, &state.X, &state.Y, &state.Z, &state.Orientation, &state.Type, &size, &state.PhaseMask); err != nil {
		return state, false
	}
	state.Size = float32(size)
	state.Map, state.GUID = uint32(mapID), gameObjectGUID(state.LowGUID, state.Entry)
	state.GoState, state.LootState = 1, 1
	return state, true
}

func (srv *Server) luaGameObjectObject(state luaGameObjectState) *scripting.Object {
	var goObj *scripting.Object
	methods := map[string]scripting.ObjectMethod{}
	methods["GetName"] = luaNoArgs(func() any { return state.Name })
	methods["GetEntry"] = luaNoArgs(func() any { return state.Entry })
	// GetDisplayId is LuaGameObject::GetDisplayId
	// (GameObjectMethods.h:77): the GAMEOBJECT_DISPLAYID field, so a
	// live record's SetDisplayId/destructible swap wins over the
	// construction snapshot.
	methods["GetDisplayId"] = func(_ context.Context, _ []any) ([]any, error) {
		if dyn := srv.gameObjectState(state.Map, state.InstanceID, state.GUID); dyn != nil {
			return []any{dyn.DisplayID}, nil
		}
		return []any{state.DisplayID}, nil
	}
	methods["GetDBTableGUIDLow"] = luaNoArgs(func() any { return state.LowGUID })
	// GetGoState is LuaGameObject::GetGoState (GameObjectMethods.h):
	// GameObject::GetGoState. The snapshot state is only the spawn-time
	// value (loadLuaGameObject stamps GO_STATE_READY); a live dynamic
	// state wins, so a SetGoState/UseDoorOrButton on the same object
	// reads back the new state instead of the stale spawn snapshot.
	// A static DB spawn gains its live state on its first SetGoState
	// (materializeStaticGameObjectState); until then it keeps the
	// snapshot.
	methods["GetGoState"] = func(_ context.Context, _ []any) ([]any, error) {
		if dyn := srv.gameObjectState(state.Map, state.InstanceID, state.GUID); dyn != nil {
			return []any{uint32(dyn.State)}, nil
		}
		return []any{state.GoState}, nil
	}
	// GetLootState is LuaGameObject::GetLootState (GameObjectMethods.h):
	// GameObject::getLootState. A live record with a script-set loot
	// state wins (SetLootState below); otherwise the spawn snapshot
	// stands (GO_READY, the in-world value — C++ Create stamps
	// GO_NOT_READY but the Update arm flips it to READY on spawn,
	// GameObject.cpp:473/532-545).
	methods["GetLootState"] = func(_ context.Context, _ []any) ([]any, error) {
		if dyn := srv.gameObjectState(state.Map, state.InstanceID, state.GUID); dyn != nil && dyn.LootStateSet {
			return []any{uint32(dyn.LootState)}, nil
		}
		return []any{state.LootState}, nil
	}
	// GetGoType is GameObject::GetGoType (GameObject.h:160): the
	// template type (GAMEOBJECT_BYTES_1 byte 1), 0-50 per the
	// GameObjectType constants (gameobjects.go). DB-loaded GOs read
	// gameobject_template.type; runtime-spawned GOs carry dyn.Type.
	// Backs the goober gates in go_scripts.cpp:61-474 (gilded_brazier,
	// resonite_cask, blood_filled_orb, tablet_of_the_seven).
	methods["GetGoType"] = luaNoArgs(func() any { return state.Type })
	// GetScale is Object::GetScale (ObjectMethods.h:134; Object.h:87):
	// GameObject::Create stamps OBJECT_FIELD_SCALE_X from the
	// template size (GameObject.cpp:331), which loadLuaGameObject
	// already carries as state.Size. SetScale stays out: the GO
	// object is a DB snapshot with no live scale store to write
	// (the GetPhaseMask precedent in this builder).
	methods["GetScale"] = luaNoArgs(func() any {
		if record := srv.gameObjectState(state.Map, state.InstanceID, state.GUID); record != nil && record.Size > 0 {
			return float64(record.Size)
		}
		if state.Size > 0 {
			return float64(state.Size)
		}
		return float64(1)
	})
	// GetOwner is GameObject::GetOwner (Object.h:429 ->
	// WorldObject::GetOwner, Object.cpp:2203-2206):
	// ObjectAccessor::GetUnit on UNIT_FIELD_SUMMONEDBY — the owner
	// unit (player or creature) on the SAME map/instance, nil
	// cross-map/unowned/gone. DB spawns carry no owner in Go
	// (OwnerGUID 0); only runtime-spawned GOs populate it
	// (dynamicGameObjects / instanceGameObjects).
	// Backs the soulwell gossip gate (go_scripts.cpp:538-564).
	methods["GetOwner"] = func(_ context.Context, _ []any) ([]any, error) {
		if state.OwnerGUID == 0 {
			return []any{nil}, nil
		}
		if obj := srv.luaUnitObjectForGUIDSameMap(state.Map, state.InstanceID, state.OwnerGUID); obj != nil {
			return []any{obj}, nil
		}
		return []any{nil}, nil
	}
	// GetContactPoint is WorldObject::GetContactPoint (Object.cpp:3334-3338)
	// via luaContactPoint: searcher reach/hover live-resolved, optional
	// distance (default CONTACT_DISTANCE 0.5), hover correction, LoS
	// sweep, searcher UpdateAllowedPositionZ. A GameObject's own combat
	// reach is 0 (Object.h:313). Backs the scarlet courier stage
	// machine (chapter2.cpp:405-411).
	methods["GetContactPoint"] = func(_ context.Context, args []any) ([]any, error) {
		return luaContactPoint(srv, state.Map, state.InstanceID, state.X, state.Y, state.Z, 0, 0, args)
	}
	// GetNearPosition is WorldObject::GetNearPosition (Object.cpp:3313-3318)
	// via luaNearPosition; a GO is not a unit (collision/hover 0).
	methods["GetNearPosition"] = func(_ context.Context, args []any) ([]any, error) {
		return luaNearPosition(srv, state.Map, state.X, state.Y, state.Z, state.Orientation, 0, 0, args)
	}
	// GetRandomNearPosition is WorldObject::GetRandomNearPosition
	// (Object.cpp:3327-3332) via luaRandomNearPosition; a GO is not a
	// unit (collision/hover 0).
	methods["GetRandomNearPosition"] = func(_ context.Context, args []any) ([]any, error) {
		return luaRandomNearPosition(srv, state.Map, state.X, state.Y, state.Z, state.Orientation, 0, 0, args)
	}
	// AddUse/GetUseCount are GameObject::AddUse/GetUseCount
	// (GameObject.h:202-204): the soulwell charge counter. Static DB
	// spawns have no live state object, so AddUse is a no-op for them.
	methods["AddUse"] = luaNoArgs(func() any { srv.addGameObjectUse(state.GUID); return nil })
	methods["GetUseCount"] = luaNoArgs(func() any { return srv.gameObjectUseCount(state.GUID) })
	methods["IsSpawned"] = luaNoArgs(func() any { return !srv.isGameObjectHiddenInInstance(state.Map, state.InstanceID, state.GUID) })
	// IsActive is LuaGameObject::IsActive (GameObjectMethods.h):
	// WorldObject::isActiveObject (Object.h:501) reads m_isActive,
	// NOT the GO state — the old GoState==0 read mistook
	// GO_STATE_ACTIVE (an open door) for active-object status. C++
	// sets m_isActive true for GOs in Battlefield::SpawnGameObject
	// (Battlefield.cpp:827) and instance OnGameObjectCreate arms;
	// the banked flag (default false) is the whole model.
	methods["IsActive"] = luaNoArgs(func() any {
		if dyn := srv.gameObjectState(state.Map, state.InstanceID, state.GUID); dyn != nil {
			return dyn.Active
		}
		return false
	})
	// SetActive is WorldObject::setActive (Object.cpp:1011) for a GO:
	// the m_isActive latch only (no map active list for GOs in C++).
	// Backs the SSC console/bridge-part OnGameObjectCreate arms and
	// Battlefield::SpawnGameObject. Eluna has no such bridge; the
	// creature SetFarVisible precedent applies.
	methods["SetActive"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("SetActive requires a bool, got no args")
		}
		active, ok := args[0].(bool)
		if !ok {
			return nil, fmt.Errorf("SetActive requires a bool")
		}
		srv.setGameObjectActive(state.Map, state.InstanceID, state.GUID, active)
		return nil, nil
	}
	// SetFarVisible/IsFarVisible are WorldObject::SetFarVisible /
	// IsFarVisible (Object.cpp:1049-1055, Object.h:503) for a GO: the
	// m_isFarVisible latch the nearby-GO filter honors at
	// MAX_VISIBILITY_DISTANCE. No packet; the next visibility pass
	// picks it up, as in C++.
	methods["SetFarVisible"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("SetFarVisible requires a bool, got no args")
		}
		farVisible, ok := args[0].(bool)
		if !ok {
			return nil, fmt.Errorf("SetFarVisible requires a bool")
		}
		srv.setGameObjectFarVisible(state.Map, state.InstanceID, state.GUID, farVisible)
		return nil, nil
	}
	methods["IsFarVisible"] = luaNoArgs(func() any {
		return srv.gameObjectFarVisible(state.Map, state.InstanceID, state.GUID)
	})
	// GetLootRecipient/GetLootRecipientGroup are LuaGameObject's pair
	// (GameObjectMethods.h:133-159): GameObject::GetLootRecipient
	// (GameObject.cpp:2475) reads m_lootRecipient via
	// FindConnectedPlayer (offline reads nil), the group twin
	// (:2482) resolves m_lootRecipientGroup through the group
	// manager (disbanded reads nil). The fields are banked on the
	// live record by setGameObjectLootRecipient; the C++ writers
	// are the boss-cache unlocks (instance_icecrown_citadel.cpp:
	// 650/:911, instance_ulduar.cpp:675).
	methods["GetLootRecipient"] = func(_ context.Context, _ []any) ([]any, error) {
		playerGUID, _ := srv.gameObjectLootRecipient(state.Map, state.InstanceID, state.GUID)
		if playerGUID == 0 {
			return []any{nil}, nil
		}
		if player := srv.findPlayer(playerGUID); player != nil {
			return []any{player}, nil
		}
		return []any{nil}, nil
	}
	methods["GetLootRecipientGroup"] = func(_ context.Context, _ []any) ([]any, error) {
		_, groupID := srv.gameObjectLootRecipient(state.Map, state.InstanceID, state.GUID)
		if groupID == 0 {
			return []any{nil}, nil
		}
		if g := groupLuaObject(srv, srv.findGroupByID(groupID)); g != nil {
			return []any{g}, nil
		}
		return []any{nil}, nil
	}
	methods["GetGUID"] = luaNoArgs(func() any { return state.GUID })
	methods["GetGUIDLow"] = luaNoArgs(func() any { return state.LowGUID })
	methods["GetObjectType"] = luaNoArgs(func() any { return "GameObject" })
	methods["GetMapId"] = luaNoArgs(func() any { return state.Map })
	methods["GetX"] = luaNoArgs(func() any { return state.X })
	methods["GetY"] = luaNoArgs(func() any { return state.Y })
	methods["GetZ"] = luaNoArgs(func() any { return state.Z })
	// GetZoneId/GetAreaId are WorldObject::GetZoneId()/GetAreaId() via
	// Map::GetZoneAndAreaId (Map.cpp:2641), the same Server.zoneAndAreaID
	// twin the creature surface uses (lua_creature_events.go): the area
	// resolves from the GO's map + position and the zone is the area's
	// ParentAreaID when set. Backs the brewfest area dispatch
	// (go_scripts.cpp:931-1051) and the bells zone->soundId init
	// (:1282-1325). Both return 0 when the position cannot be resolved.
	methods["GetZoneId"] = func(_ context.Context, _ []any) ([]any, error) {
		zoneID, _ := srv.zoneAndAreaID(state.Map, state.X, state.Y, state.Z, 0)
		return []any{zoneID}, nil
	}
	methods["GetAreaId"] = func(_ context.Context, _ []any) ([]any, error) {
		_, areaID := srv.zoneAndAreaID(state.Map, state.X, state.Y, state.Z, 0)
		return []any{areaID}, nil
	}
	// GetPhaseMask/SetPhaseMask are WorldObject::GetPhaseMask/SetPhaseMask
	// (WorldObjectMethods.h:55-61): the gameobject state's stored phase
	// mask; the set materializes a static GO first (setGameObjectPhaseMask)
	// and runs the forced UpdateObjectVisibility fan-out when update
	// (default true). WorldObject::SetPhaseMask (Object.cpp:3480-3486)
	// has no same-mask early return (that is the Unit/Player override),
	// so an unchanged mask still refreshes visibility.
	methods["GetPhaseMask"] = func(_ context.Context, _ []any) ([]any, error) {
		if dyn := srv.gameObjectState(state.Map, state.InstanceID, state.GUID); dyn != nil {
			return []any{dyn.PhaseMask}, nil
		}
		return []any{state.PhaseMask}, nil
	}
	methods["SetPhaseMask"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("SetPhaseMask requires a phase mask")
		}
		mask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		srv.setGameObjectPhaseMask(state.Map, state.InstanceID, state.GUID, mask)
		state.PhaseMask = mask
		if luaOptionalBoolArg(args, 1, true) {
			srv.updateUnitVisibility(ctx, state.Map, state.InstanceID, state.GUID, state.X, state.Y, true)
		}
		return nil, nil
	}
	// GetMap is WorldObject::GetMap: the DBC-backed Map object for the
	// gameobject's map/instance (NewMapObject + mapLive, the same
	// builder behind the creature surface and the instance hooks' map
	// argument). Nil when the server store is unavailable.
	methods["GetMap"] = func(_ context.Context, _ []any) ([]any, error) {
		if srv.Data == nil {
			return []any{nil}, nil
		}
		return []any{scripting.NewMapObject(state.Map, state.InstanceID, srv.mapLive(state.Map, state.InstanceID))}, nil
	}
	// UpdateWorldState(fieldId, value) bridges InstanceScript::DoUpdateWorldState
	// (InstanceScript.cpp:555-567) for gameobjects, the twin of the
	// creature-surface method (lua_creature_events.go): it pushes
	// SMSG_UPDATE_WORLD_STATE to every player in the gameobject's
	// instance. Backs the Old Hillsbrad barrel counter
	// (instance_old_hillsbrad.cpp:140), whose sender is the go_barrel
	// GO gossip hook — no creature is in scope there.
	methods["UpdateWorldState"] = func(_ context.Context, args []any) ([]any, error) {
		fieldID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		value, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		srv.updateInstanceWorldState(state.Map, state.InstanceID, fieldID, value)
		return nil, nil
	}
	// IsHolidayActive is GameEventMgr::IsHolidayActive
	// (GameEventMgr.cpp:1847): true when any currently active game event
	// carries this holiday id, false for HOLIDAY_NONE. The Go twin reads
	// the cached active-holiday set (conditions.go, refreshed at most once
	// a minute). Backs the *_music holiday gates (go_scripts.cpp:931-1230).
	methods["IsHolidayActive"] = func(ctx context.Context, args []any) ([]any, error) {
		holiday, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if holiday == 0 {
			return []any{false}, nil
		}
		_, active := srv.cachedActiveGameHolidays(ctx)[int64(holiday)]
		return []any{active}, nil
	}
	// GetCreaturesInGrid(entry, dist) is
	// WorldObject::GetCreatureListWithEntryInGrid, the gameobject-surface
	// twin of the creature bridge (lua_creature_events.go): every creature
	// of entry within dist yards (2D, candidate combat reach added —
	// GridNotifiers.h; gameobjects carry no combat reach, so the source
	// reach is 0) in the same map+instance, as a Lua array of creature
	// objects (GUID-sorted for determinism). Backs the veil-skith cage
	// child search (go_scripts.cpp:691-709).
	methods["GetCreaturesInGrid"] = func(_ context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		dist32 := float32(250)
		if len(args) > 1 {
			var err error
			dist32, err = luaFloat32Arg(args, 1)
			if err != nil {
				return nil, err
			}
		}
		dist := float64(dist32)
		srv.motionMu.Lock()
		var matches []*creatureMotion
		for _, m := range srv.motionMapLocked(state.Map, state.InstanceID) {
			if entry != 0 && m.Entry != entry {
				continue
			}
			if luaRangePhase(m.PhaseMask)&luaRangePhase(state.PhaseMask) == 0 {
				continue
			}
			if !cellVisitContains(state.X, state.Y, 0, dist32, m.X, m.Y) {
				continue
			}
			dx := float64(m.X - state.X)
			dy := float64(m.Y - state.Y)
			d := math.Sqrt(dx*dx + dy*dy)
			limit := dist + float64(m.combatReachOrDefault())
			if dist == 0 || dist > 0 && d < limit || dist < 0 && d >= math.Abs(limit) {
				matches = append(matches, m)
			}
		}
		srv.motionMu.Unlock()
		sort.Slice(matches, func(i, j int) bool { return matches[i].GUID < matches[j].GUID })
		out := make([]any, 0, len(matches))
		for _, m := range matches {
			out = append(out, srv.luaMotionCreature(m))
		}
		return []any{out}, nil
	}
	// GetPlayerListInGrid(dist) is
	// WorldObject::GetPlayerListInGrid (Object.cpp:3236): every alive
	// player within dist yards (3D, player combat reach 1.5 added —
	// GridNotifiers.h AnyPlayerInObjectRangeCheck + Object.cpp
	// _IsWithinDist; gameobjects carry no combat reach, so the source
	// reach is 0) in the same map+instance, as a Lua array of player
	// objects (GUID-sorted for determinism). Alive = not dead-or-ghost
	// (death.go isDeadOrGhost twin; ghosts carry Health=1 in Go, so a
	// Health>0 check alone would wrongly include them). Backs the
	// brewfest SHATTRATH + midsummer per-player dispatch
	// (go_scripts.cpp:999, 1099).
	methods["GetPlayerListInGrid"] = func(_ context.Context, args []any) ([]any, error) {
		dist32, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		dist := float64(dist32)
		srv.sessionsMu.RLock()
		var matches []*session
		for sess := range srv.sessions {
			if !sess.worldReady.Load() || sess.player == nil {
				continue
			}
			if sess.player.Map != state.Map || sess.player.InstanceID != state.InstanceID {
				continue
			}
			if sess.isDeadOrGhost() {
				continue
			}
			if luaRangePhase(sess.currentPlayerPhaseMask())&luaRangePhase(state.PhaseMask) == 0 {
				continue
			}
			if !cellVisitContains(state.X, state.Y, 0, dist32, sess.player.X, sess.player.Y) {
				continue
			}
			dx := float64(sess.player.X - state.X)
			dy := float64(sess.player.Y - state.Y)
			dz := float64(sess.player.Z - state.Z)
			if d := math.Sqrt(dx*dx + dy*dy + dz*dz); d < math.Abs(dist+inspectCombatReach(sess.player)) {
				matches = append(matches, sess)
			}
		}
		srv.sessionsMu.RUnlock()
		sort.Slice(matches, func(i, j int) bool { return matches[i].playerGUID < matches[j].playerGUID })
		out := make([]any, 0, len(matches))
		for _, sess := range matches {
			if player := sess.luaPlayer(); player != nil {
				out = append(out, player)
			}
		}
		return []any{out}, nil
	}
	// FindNearestCreature(entry, dist[, alive]) is the gameobject-surface
	// twin of the player/creature bridges (WorldObject::FindNearestCreature):
	// the nearest creature of entry within dist yards (3D gate with
	// the candidate's combat reach added; gameobjects carry no combat
	// reach in the Go model, so the source reach is 0; winner by
	// reach-adjusted distance) on the GO's map+instance; nil when none.
	// Backs the ribbon-pole bunny search (go_scripts.cpp:817-826).
	methods["FindNearestCreature"] = func(_ context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		dist32, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if dist32 < 0 {
			return []any{nil}, nil
		}
		alive := luaOptionalBoolArg(args, 2, true)
		dist := float64(dist32)
		srv.motionMu.Lock()
		var best *creatureMotion
		bestAdj := dist
		for _, m := range srv.motionMapLocked(state.Map, state.InstanceID) {
			if m.Entry != entry || !m.matchesLiveState(alive) || luaRangePhase(m.PhaseMask)&luaRangePhase(state.PhaseMask) == 0 {
				continue
			}
			dx := float64(m.X - state.X)
			dy := float64(m.Y - state.Y)
			dz := float64(m.Z - state.Z)
			candReach := float64(m.combatReachOrDefault())
			if d := math.Sqrt(dx*dx + dy*dy + dz*dz); d < dist+candReach {
				adj := d - candReach
				if adj < 0 {
					adj = 0
				}
				if best == nil || adj < bestAdj {
					best, bestAdj = m, adj
				}
			}
		}
		srv.motionMu.Unlock()
		if best == nil {
			return []any{nil}, nil
		}
		return []any{srv.luaMotionCreature(best)}, nil
	}
	// FindNearestGameObject(entry, dist) is the gameobject-surface twin of
	// the creature bridge (WorldObject::FindNearestGameObject, Object.cpp):
	// the nearest gameobject of entry within dist yards (3D metric) in the
	// same map+instance; nil when none. DB spawns plus runtime GOs (see
	// nearestGameObjectByEntry). Backs the shadowforge-brazier golem-door
	// arm (blackrock_depths.cpp:51-69).
	methods["FindNearestGameObject"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		dist32, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if dist32 < 0 {
			return []any{nil}, nil
		}
		return []any{srv.nearestGameObjectByEntry(ctx, state.Map, state.InstanceID, state.X, state.Y, state.Z, entry, dist32, 0, state.PhaseMask, state.GUID)}, nil
	}
	// Eluna nearest/in-range family (WorldObjectMethods.h, see
	// lua_worldobject_range.go): registered from the gameobject
	// surface with the GO state as origin.
	for name, fn := range luaRangeMethods(srv, func() luaRangeOrigin { return srv.luaRangeOriginForGameObject(state) }) {
		methods[name] = fn
	}
	// SummonCreature is the gameobject-surface twin of the player bridge
	// (WorldObject::SummonCreature, Object.cpp:2059-2062 fallbacks via
	// the shared summonTempCreature funnel): same (entry, x, y, z, o,
	// summonType, despawnTimer-ms) signature, same 0-7 type scheme,
	// unknown entries return nil. The origin is the GO itself (gameobjects
	// carry no combat reach, so the 0,0,0,0 close point is the GO position
	// exactly, not the player close point the player twin computes).
	// Backs the resonite-cask summon leg (go_scripts.cpp:251-260) and
	// the ethereum stasis/prison GO-position summons (:218-230, :155-198).
	methods["SummonCreature"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		x, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		y, err := luaFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		z, err := luaFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		o, err := luaFloat32Arg(args, 4)
		if err != nil {
			return nil, err
		}
		summonType := uint32(7)
		if len(args) > 5 {
			if summonType, err = luaUint32Arg(args, 5); err != nil {
				return nil, err
			}
			if summonType > 7 {
				return nil, fmt.Errorf("SummonCreature summonType must be 0-7")
			}
		}
		var despawnMs uint32
		if len(args) > 6 {
			if despawnMs, err = luaUint32Arg(args, 6); err != nil {
				return nil, err
			}
		}
		origin := tempSummonOrigin{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID, X: state.X, Y: state.Y, Z: state.Z, O: state.Orientation, Reach: 0, Phase: state.PhaseMask, HasPhase: true, ClosePointFallback: true}
		summoned := srv.summonTempCreature(ctx, origin, entry, x, y, z, o, uint8(summonType), despawnMs)
		if summoned == nil {
			return []any{nil}, nil
		}
		return []any{srv.luaMotionCreature(summoned)}, nil
	}
	// SummonCreatureGroup is WorldObject::SummonCreatureGroup
	// (Object.cpp:2132-2151) on a gameobject base: the shared
	// summonCreatureGroup funnel keyed SUMMONER_TYPE_GAMEOBJECT,
	// returning the summoned creatures as a Lua array (the &list
	// sites). The synthetic base motion carries the GO entry/phase.
	methods["SummonCreatureGroup"] = func(ctx context.Context, args []any) ([]any, error) {
		groupID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		motion := &creatureMotion{GUID: state.GUID, Entry: state.Entry, Map: state.Map, InstanceID: state.InstanceID, X: state.X, Y: state.Y, Z: state.Z, Orientation: state.Orientation, PhaseMask: state.PhaseMask, BaseIsGameObject: true}
		out := []any{}
		for _, summoned := range srv.summonCreatureGroup(ctx, motion, groupID) {
			out = append(out, srv.luaMotionCreature(summoned))
		}
		return []any{out}, nil
	}
	// SummonTrigger(x, y, z, ang, despawnMs) is
	// WorldObject::SummonTrigger (Object.cpp:2107-2124) on a
	// gameobject base: WORLD_TRIGGER (12999), despawnMs 0 =
	// DEAD_DESPAWN else TIMED_DESPAWN, and NO faction/level stamp
	// (the C++ copy leg is player/unit only). Backs the gnomeregan
	// GO-base trigger arm.
	methods["SummonTrigger"] = func(ctx context.Context, args []any) ([]any, error) {
		x, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		y, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		z, err := luaFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		ang, err := luaFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		var despawnMs uint32
		if len(args) > 4 {
			if despawnMs, err = luaUint32Arg(args, 4); err != nil {
				return nil, err
			}
		}
		origin := tempSummonOrigin{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID, X: state.X, Y: state.Y, Z: state.Z, O: state.Orientation, Reach: 0, Phase: state.PhaseMask, HasPhase: true}
		summoned := srv.summonTrigger(ctx, origin, x, y, z, ang, despawnMs, 0, 0, false)
		if summoned == nil {
			return []any{nil}, nil
		}
		return []any{srv.luaMotionCreature(summoned)}, nil
	}
	// SpawnCreature is WorldObject::SpawnCreature (WorldObjectMethods.h),
	// the Eluna 1-8 spawn-type twin of SummonCreature; the shared
	// spawnCreatureFromOrigin funnel (lua_creature_events.go) documents
	// the type translation and the seconds-to-milliseconds despawn
	// conversion. Gameobjects carry no combat reach, so the close-point
	// fallback uses reach 0, matching the GO SummonCreature twin.
	methods["SpawnCreature"] = func(ctx context.Context, args []any) ([]any, error) {
		origin := tempSummonOrigin{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID, X: state.X, Y: state.Y, Z: state.Z, O: state.Orientation, Reach: 0}
		summoned, err := srv.spawnCreatureFromOrigin(ctx, origin, args)
		if err != nil {
			return nil, err
		}
		if summoned == nil {
			return []any{nil}, nil
		}
		return []any{srv.luaMotionCreature(summoned)}, nil
	}
	// SummonGameObject is WorldObject::SummonGameObject
	// (Object.cpp:2065-2105) on a gameobject base: same
	// (entry, x, y, z, o, respawnTime-seconds) signature as the
	// creature/player bridges, but a GO base is neither player nor
	// unit, so C++ takes the SetSpawnedByDefault(false) arm — no
	// owner stamp, not owner-listed. Gameobjects carry no combat
	// reach, so the all-zero close point is the GO position with the
	// GO orientation.
	methods["SummonGameObject"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		x, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		y, err := luaFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		z, err := luaFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		o, err := luaFloat32Arg(args, 4)
		if err != nil {
			return nil, err
		}
		respawnSecs := uint32(30) // Eluna default (WorldObjectMethods.h:717)
		if len(args) > 5 {
			if respawnSecs, err = luaUint32Arg(args, 5); err != nil {
				return nil, err
			}
		}
		if srv.WorldStore == nil || srv.WorldStore.DB == nil {
			return []any{nil}, nil
		}
		tmpl, err := gobjectTemplateByEntry(ctx, srv.WorldStore.DB, entry)
		if err != nil || tmpl == nil {
			return []any{nil}, nil
		}
		// GameObject::Create rejects MO_TRANSPORT and type >= MAX
		// (GameObject.cpp:301-319).
		if tmpl.goType == GameObjectTypeMOTransport || tmpl.goType > GameObjectTypeTrapDoor {
			return []any{nil}, nil
		}
		if x == 0 && y == 0 && z == 0 {
			x, y, z, o = state.X, state.Y, state.Z, state.Orientation
		}
		lowGUID := srv.nextDynamicGameObjectLowGUID()
		newGUID := gameObjectGUID(lowGUID, entry)
		size := tmpl.size
		if size <= 0 {
			size = 1.0
		}
		rx, ry, rz, rw := gobjectQuatFromEulerZYX(float64(o), 0, 0)
		dyn := &dynamicGameObjectState{GUID: newGUID, LowGUID: lowGUID, Entry: entry, NotSpawnedByDefault: true, Map: state.Map, InstanceID: state.InstanceID, X: x, Y: y, Z: z, Orientation: o, State: GameObjectStateReady, AnimProgress: summonGOAnimProgress(tmpl.goType), Type: tmpl.goType, DisplayID: tmpl.displayID, Size: size, ParentRotation: [4]float32{0, 0, 0, 1}, LocalRotation: [4]float32{rx, ry, rz, rw}, PhaseMask: state.PhaseMask, IsRuntimeSpawn: true}
		srv.armSummonGameObjectRespawn(dyn, respawnSecs)
		srv.spawnDynamicGameObject(dyn)
		return []any{newGUID}, nil
	}
	// RemoveFromOwner is Unit::RemoveGameObject(gameObj, false)
	// (Unit.cpp:5226) from the GO side: detach from the owner (slot,
	// aura-strip and cooldown-release legs included) without deleting
	// the object — the Headless Horseman pumpkin/soil arm.
	methods["RemoveFromOwner"] = func(_ context.Context, _ []any) ([]any, error) {
		srv.detachGameObjectFromOwner(state.GUID)
		return nil, nil
	}
	methods["RemoveFromWorld"] = func(ctx context.Context, args []any) ([]any, error) {
		// C++ GameObject::Delete removes the object outright; for a
		// runtime GO that means despawning it (destroy broadcast +
		// GO_EVENT_ON_REMOVE), while a static DB spawn has no live
		// state and is removed by hiding it in the instance.
		// LuaGameObject::RemoveFromWorld (GameObjectMethods.h) adds two
		// arms the old bridge ignored: an owner gate (a missing or
		// non-player owner returns without deleting, GameObject.cpp
		// RemoveFromWorld twin) and deleteFromDB (GameObject::DeleteFromDB
		// on the spawn id; synthetic runtime lows match no DB row, so
		// the DELETE is harmless for them). No-arg callers — all 7 live
		// Lua sites — take the unchanged path.
		if state.OwnerGUID != 0 && srv.findSessionByGUID(state.OwnerGUID) == nil {
			return nil, nil
		}
		deldb := false
		if len(args) > 0 {
			if b, ok := args[0].(bool); ok {
				deldb = b
			}
		}
		if deldb && srv.WorldStore != nil && srv.WorldStore.DB != nil {
			_, _ = srv.WorldStore.DB.ExecContext(ctx, "DELETE FROM gameobject WHERE guid = ?", state.LowGUID)
		}
		if srv.gameObjectState(state.Map, state.InstanceID, state.GUID) != nil {
			srv.despawnDynamicGameObjectInInstance(state.Map, state.InstanceID, state.GUID)
		} else {
			srv.setGameObjectHiddenInInstance(state.Map, state.InstanceID, state.GUID, true)
		}
		return nil, nil
	}
	// SetGoState is LuaGameObject::SetGoState
	// (GameObjectMethods.h:188-204): state defaults to 0
	// (GO_STATE_ACTIVE) and values above GO_STATE_DESTROYED
	// silently no-op.
	methods["SetGoState"] = func(_ context.Context, args []any) ([]any, error) {
		var value uint32
		if len(args) > 0 {
			v, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			value = v
		}
		if value > 2 {
			return nil, nil
		}
		srv.setGameObjectStateInInstance(state.Map, state.InstanceID, state.GUID, uint8(value))
		return nil, nil
	}
	// Use is LuaGameObject::Use (GameObjectMethods.h):
	// GameObject::Use (GameObject.cpp:1484) for a creature user. The
	// player-only legs (immunity, mounted, gossip hello) sit inside
	// `if (Player*)` and never run; the template-cooldown gate and the
	// type dispatch run through the Server-level twin
	// serverActivateGameObjectUse (instance_gameobjects.go:362), the
	// same twin the spell-effect Disturb/Open arm uses. The twin only
	// reads the user's map/instance, so the call carries a minimal
	// motion for this GO's map+instance. Backs the Valiance Keep
	// cannoneer's cannon arm (zone_borean_tundra.cpp:1436-1441).
	methods["Use"] = func(ctx context.Context, _ []any) ([]any, error) {
		srv.serverActivateGameObjectUse(ctx, &creatureMotion{Map: state.Map, InstanceID: state.InstanceID}, state.GUID)
		return nil, nil
	}
	// SetLootState is LuaGameObject::SetLootState (GameObjectMethods.h):
	// GameObject::SetLootState(state) — the single-arg Eluna arm (the
	// (state, unit) overload is internal; m_lootStateUnitGUID has no
	// Eluna reader). The write lands on the live record, materializing
	// a static spawn exactly like SetGoState, so a later object for the
	// same GO reads it back; the closure copy keeps the pre-materialize
	// read-back for objects without a live record. C++
	// GameObject::SetLootState fires OnLootStateChanged (GameObject.cpp:
	// 2380) unconditionally, so this method fires
	// GAMEOBJECT_EVENT_ON_LOOT_STATE_CHANGE (9) with (go, state) after
	// the write; returns are discarded by every C++ call site.
	methods["SetLootState"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("loot state is required")
		}
		value, err := luaUint32Arg(args, 0)
		if err != nil || value > 3 {
			if err == nil {
				err = fmt.Errorf("invalid loot state")
			}
			return nil, err
		}
		state.LootState = value
		// The setter dispatches Eluna 9 + SmartAI 70 (SetLootState order).
		srv.setGameObjectLootState(state.Map, state.InstanceID, state.GUID, uint8(value), 0)
		return nil, nil
	}
	// SetRespawnTime is LuaGameObject::SetRespawnTime
	// (GameObjectMethods.h): GameObject::SetRespawnTime(int32)
	// (GameObject.cpp:1330-1336) — respawn > 0 stores now+respawn as
	// m_respawnTime and respawn as m_respawnDelayTime, respawn <= 0
	// zeroes both. Go stores only the delay leg: the static-GO map
	// respawn tick that consumes m_respawnTime has no Go equivalent
	// (hidden GOs come back only via script/BG unhides and the
	// loot-release timer below), so the portal re-spawn arm
	// (obsidian_sanctum.cpp:309-312) stays parked. CONSUMERS of the
	// stored delay: the loot-release respawn timer (loot.go) and
	// SaveToDB's spawntimesecs, both of which read m_respawnDelayTime
	// in C++. The !spawnedByDefault visibility arm is a no-op for a
	// visible runtime GO, so it is not mirrored.
	methods["SetRespawnTime"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("respawn is required")
		}
		raw, err := luaInt64Arg(args, 0)
		if err != nil || raw > math.MaxInt32 || raw < math.MinInt32 {
			if err == nil {
				err = fmt.Errorf("respawn must be int32")
			}
			return nil, err
		}
		delay := int32(0)
		if raw > 0 {
			delay = int32(raw)
		}
		srv.setGameObjectRespawnDelay(state.Map, state.InstanceID, state.GUID, delay)
		return nil, nil
	}
	// SaveToDB is LuaGameObject::SaveToDB (GameObjectMethods.h):
	// GameObject::SaveToDB() (GameObject.cpp:983-995) — the no-arg
	// form requires existing GameObjectData for the spawn id; with
	// none (a runtime summon) it logs and writes nothing. The
	// spawn-id-generating form is the 3-arg overload, whose owners
	// are .gobject add / PerformIngameSpawn, not this bridge. The
	// row rewrite is DELETE + INSERT in one transaction
	// (GameObject.cpp:1026-1053) with spawntimesecs =
	// int32(m_respawnDelayTime) — always non-negative in the DB;
	// the signed spawnedByDefault form is in-memory only (:1017).
	// Rotation is m_localRotation (:1044-1047), not parent rotation.
	// No world DB means no-op, the Item SaveToDB precedent.
	methods["SaveToDB"] = func(ctx context.Context, _ []any) ([]any, error) {
		if srv.WorldStore == nil || srv.WorldStore.DB == nil {
			return nil, nil
		}
		db := srv.WorldStore.DB
		dyn := srv.gameObjectState(state.Map, state.InstanceID, state.GUID)
		x, y, z, o := state.X, state.Y, state.Z, state.Orientation
		goState := state.GoState
		phase := state.PhaseMask
		rot := [4]float32{0, 0, 0, 1}
		anim := 255
		spawnMask := 1
		spawnSecs := int64(0)
		rowExists := false
		if dyn != nil {
			x, y, z, o = dyn.X, dyn.Y, dyn.Z, dyn.Orientation
			goState = uint32(dyn.State)
			phase = dyn.PhaseMask
			rot = dynLocalRotation(dyn)
			anim = int(dyn.AnimProgress)
		}
		var rowMask, rowSecs, rowAnim int64
		var rowRot0, rowRot1, rowRot2, rowRot3 float64
		if err := db.QueryRowContext(ctx, `SELECT spawnMask, spawntimesecs, animprogress, rotation0, rotation1, rotation2, rotation3 FROM gameobject WHERE guid = ? AND id = ? LIMIT 1`, state.LowGUID, state.Entry).Scan(&rowMask, &rowSecs, &rowAnim, &rowRot0, &rowRot1, &rowRot2, &rowRot3); err == nil {
			rowExists = true
			spawnMask, spawnSecs = int(rowMask), rowSecs
			if dyn == nil {
				anim = int(rowAnim)
				rot = [4]float32{float32(rowRot0), float32(rowRot1), float32(rowRot2), float32(rowRot3)}
			}
		}
		if !rowExists {
			// No GameObjectData for this spawn id: logged no-op in
			// C++ (GameObject.cpp:987-992); a runtime GO is not
			// persisted by the no-arg form.
			return nil, nil
		}
		if dyn != nil && dyn.RespawnDelaySet {
			spawnSecs = int64(dyn.RespawnDelaySec)
		}
		if spawnSecs < 0 {
			spawnSecs = -spawnSecs
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `DELETE FROM gameobject WHERE guid = ?`, state.LowGUID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO gameobject (guid, id, map, spawnMask, phaseMask, position_x, position_y, position_z, orientation, rotation0, rotation1, rotation2, rotation3, spawntimesecs, animprogress, state) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			state.LowGUID, state.Entry, state.Map, spawnMask, phase, x, y, z, o, rot[0], rot[1], rot[2], rot[3], spawnSecs, anim, goState); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	// UseDoorOrButton is LuaGameObject::UseDoorOrButton
	// (GameObjectMethods.h): the delay arg defaults to 0, which falls back
	// to the template autoCloseTime (GameObject::UseDoorOrButton,
	// GameObject.cpp:1434).
	methods["UseDoorOrButton"] = func(_ context.Context, args []any) ([]any, error) {
		var delay uint32
		if len(args) > 0 {
			value, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			delay = value
		}
		srv.useDoorOrButton(state.Map, state.InstanceID, state.GUID, false, delay, 0)
		return nil, nil
	}
	// SendCustomAnim mirrors GameObject::SendCustomAnim (GameObject.cpp):
	// the SMSG_GAMEOBJECT_CUSTOM_ANIM broadcast for this GO's instance.
	methods["SendCustomAnim"] = func(_ context.Context, args []any) ([]any, error) {
		var anim uint32
		if len(args) > 0 {
			value, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			anim = value
		}
		srv.broadcastGameObjectCustomAnimInInstance(state.Map, state.InstanceID, state.GUID, anim)
		return nil, nil
	}
	// IsTransport is LuaGameObject::IsTransport (GameObjectMethods.h):
	// GameObject::IsTransport (GameObject.cpp) returns true for template
	// type TRANSPORT (11) or MO_TRANSPORT (15) (SharedDefines.h:1605/1609).
	methods["IsTransport"] = luaNoArgs(func() any {
		if dyn := srv.gameObjectState(state.Map, state.InstanceID, state.GUID); dyn != nil {
			return dyn.Type == GameObjectTypeTransport || dyn.Type == GameObjectTypeMOTransport
		}
		t := srv.gameObjectTemplateType(state.Entry)
		return t == GameObjectTypeTransport || t == GameObjectTypeMOTransport
	})
	// HasQuest is LuaGameObject::HasQuest (GameObjectMethods.h):
	// GameObject::hasQuest (GameObject.cpp:1197-1200) = the
	// gameobject-quest starter relation (ObjectMgr GetGOQuestRelations),
	// the GO twin of the creature HasQuest bridge (starter table only,
	// not starter-or-ender). No world DB reads false.
	methods["HasQuest"] = func(ctx context.Context, args []any) ([]any, error) {
		questID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if srv.WorldStore == nil || srv.WorldStore.DB == nil {
			return []any{false}, nil
		}
		return []any{questRelationExists(ctx, srv.WorldStore.DB, "gameobject_queststarter", state.Entry, questID) && srv.questPoolActive(ctx, questID)}, nil
	}
	methods["Despawn"] = func(_ context.Context, _ []any) ([]any, error) {
		srv.objectsMuLockGameObject(state.Map, state.InstanceID, state.GUID)
		return nil, nil
	}
	// Delete is GameObject::Delete (GameObject.cpp) for runtime-spawned
	// gameobjects: removes the dynamic object from its map/instance
	// registry (despawnDynamicGameObjectInInstance, the same twin the
	// SummonGameObject despawn timer uses), stopping its timers and
	// firing the despawn hook. Despawn above only hides the object;
	// Delete removes it. Saved (DB) gameobjects have no delete model
	// in Go and are untouched by this call. Backs the sapphiron
	// icebolt remove arm (boss_sapphiron.cpp:558-561).
	methods["Delete"] = func(_ context.Context, _ []any) ([]any, error) {
		srv.despawnDynamicGameObjectInInstance(state.Map, state.InstanceID, state.GUID)
		return nil, nil
	}
	methods["Respawn"] = func(_ context.Context, _ []any) ([]any, error) {
		srv.objectsMuUnlockGameObject(state.Map, state.InstanceID, state.GUID)
		return nil, nil
	}
	// Eluna WorldObject sound methods (WorldObjectMethods.h:1161-1242).
	// The snapshot fallback covers static gameobjects, which have no
	// runtime state for luaSoundSourcePosition to resolve.
	luaWorldObjectSoundMethodsAt(srv, nil, state.GUID, &luaSoundFallback{mapID: state.Map, instanceID: state.InstanceID, x: state.X, y: state.Y, z: state.Z, phase: state.PhaseMask}, methods)
	// WorldObject timed events (WorldObjectMethods.h:867-919); see
	// luaWorldObjectEventMethods in lua_worldobject_events.go. The
	// owner re-resolves from the DB row; a deleted row drops the
	// timer at fire time. DELTA: a statically spawned GO removed
	// from the world still resolves from its DB row, so its timers
	// keep firing where C++ would have destroyed the processor —
	// only dynamic (despawned) GOs drop.
	for name, fn := range luaWorldObjectEventMethods(srv, state.GUID, func(ctx context.Context) (any, bool) {
		loaded, ok := srv.loadLuaGameObject(ctx, state.LowGUID, state.Entry)
		if !ok {
			return nil, false
		}
		loaded.InstanceID = state.InstanceID
		if srv.isGameObjectHiddenInInstance(loaded.Map, loaded.InstanceID, loaded.GUID) {
			return nil, false
		}
		obj := srv.luaGameObjectObject(loaded)
		if obj == nil {
			return nil, false
		}
		return obj, true
	}) {
		methods[name] = fn
	}
	// Indexed values (ObjectMethods.h); see goIndexedValueBackend in
	// lua_values.go for the dyn/static read model and write rules.
	registerIndexedValueMethods(methods, goIndexedValueBackend(srv, state))
	goObj = &scripting.Object{Type: "GameObject", Fields: map[string]any{"Name": state.Name, "GUID": state.GUID, "Entry": state.Entry, "Map": state.Map, "MapId": state.Map, "InstanceId": state.InstanceID, "X": state.X, "Y": state.Y, "Z": state.Z, "Orientation": state.Orientation, "DisplayID": state.DisplayID, "GoState": state.GoState, "LootState": state.LootState, "InWorld": true, "PhaseMask": state.PhaseMask}, Methods: methods}
	return goObj
}

func (srv *Server) objectsMuLockGameObject(mapID, instanceID uint32, guid uint64) {
	srv.setGameObjectHiddenInInstance(mapID, instanceID, guid, true)
}
func (srv *Server) objectsMuUnlockGameObject(mapID, instanceID uint32, guid uint64) {
	srv.setGameObjectHiddenInInstance(mapID, instanceID, guid, false)
}

func (s *session) objectsMuLockGameObject(mapID, instanceID uint32, guid uint64) {
	s.server.objectsMuLockGameObject(mapID, instanceID, guid)
}
func (s *session) objectsMuUnlockGameObject(mapID, instanceID uint32, guid uint64) {
	s.server.objectsMuUnlockGameObject(mapID, instanceID, guid)
}

// nearestGameObjectByEntry is the entry-filtered, 3D twin of
// nearestGameObject for the creature surface's FindNearestGameObject:
// WorldObject::FindNearestGameObject (Object.cpp) searches the grid for the
// nearest gameobject of entry within range using the 3D distance metric.
// The search covers the static spawn table plus runtime GOs
// (SummonGameObject/spell/BG summons), which C++'s grid search also finds.
// Instance-hidden objects are skipped, matching the unfiltered twin.
// The checker legs (GridNotifiers.h:743-745): spawnedOnly (hidden skip),
// self GUID excluded, InSamePhase against originPhase (0 reads as
// PHASEMASK_NORMAL on both sides); static rows additionally take the
// spawnMask/game-event spawn gates, so event-only or difficulty-masked
// rows never count as spawned.
func (srv *Server) nearestGameObjectByEntry(ctx context.Context, mapID, instanceID uint32, x, y, z float32, entry uint32, distance, originReach float32, originPhase uint32, selfGUID uint64) *scripting.Object {
	if originPhase == 0 {
		originPhase = 1
	}
	samePhase := func(mask uint32) bool {
		if mask == 0 {
			mask = 1
		}
		return mask&originPhase != 0
	}
	// A hidden runtime GO duplicating a static row suppresses that
	// row (the smart scan's dynHidden twin, smart_ai.go): the C++
	// grid holds ONE object per GUID, unspawned when hidden.
	hiddenDyn := map[uint64]bool{}
	srv.objectsMu.RLock()
	for _, dyn := range srv.dynamicGameObjects {
		if dyn != nil && dyn.Hidden && dyn.Map == mapID && dyn.InstanceID == instanceID {
			hiddenDyn[dyn.GUID] = true
		}
	}
	for _, dyn := range srv.instanceGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}] {
		if dyn != nil && dyn.Hidden {
			hiddenDyn[dyn.GUID] = true
		}
	}
	srv.objectsMu.RUnlock()
	goArgs := make([]any, 0, 4)
	eventClause := gameEventSpawnClause("geg.eventEntry", srv.activeEventList(ctx), &goArgs)
	queryArgs := append([]any{mapID, entry, float64(x - distance - originReach), float64(x + distance + originReach), float64(y - distance - originReach), float64(y + distance + originReach)}, goArgs...)
	rows, err := srv.WorldStore.DB.QueryContext(ctx, "SELECT g.guid, g.id, t.displayId, t.name, g.position_x, g.position_y, g.position_z, g.orientation, COALESCE(g.phaseMask, 0) FROM gameobject AS g JOIN gameobject_template AS t ON t.entry = g.id LEFT JOIN game_event_gameobject AS geg ON geg.guid = g.guid WHERE g.map = ? AND g.id = ? AND g.position_x BETWEEN ? AND ? AND g.position_y BETWEEN ? AND ? AND (g.spawnMask = 0 OR (g.spawnMask & 1) <> 0) AND "+eventClause+" ORDER BY g.guid", queryArgs...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var nearest luaGameObjectState
	// GridNotifiers.h:743-745: gate IsWithinDistInMap(range) (raw <
	// range+originReach, GO reach 0), narrowing by GetDistance
	// (raw-originReach clamped). Range 0 still matches raw <
	// originReach (adjusted 0), so the gate is the raw test and the
	// winner test is found-or-strictly-nearer, not adjusted < range.
	nearestDistance := float64(distance)
	found := false
	for rows.Next() {
		var candidate luaGameObjectState
		if err := rows.Scan(&candidate.LowGUID, &candidate.Entry, &candidate.DisplayID, &candidate.Name, &candidate.X, &candidate.Y, &candidate.Z, &candidate.Orientation, &candidate.PhaseMask); err != nil {
			continue
		}
		candidate.Map = mapID
		candidate.InstanceID = instanceID
		candidate.GoState, candidate.LootState = 1, 1
		candidate.GUID = gameObjectGUID(candidate.LowGUID, candidate.Entry)
		if candidate.GUID == selfGUID || hiddenDyn[candidate.GUID] || !samePhase(candidate.PhaseMask) || srv.isGameObjectHiddenInInstance(candidate.Map, candidate.InstanceID, candidate.GUID) {
			continue
		}
		dx, dy, dz := float64(candidate.X-x), float64(candidate.Y-y), float64(candidate.Z-z)
		raw := math.Sqrt(dx*dx + dy*dy + dz*dz)
		if raw >= float64(distance)+float64(originReach) {
			continue
		}
		currentDistance := pointDistance(raw, float64(originReach))
		if !found || currentDistance < nearestDistance {
			nearest, nearestDistance, found = candidate, currentDistance, true
		}
	}
	// Runtime GOs live in the dynamic/instance stores, not the spawn table,
	// so they compete with the DB best on the same 3D metric. Snapshot
	// under objectsMu, then filter hidden after release
	// (isGameObjectHiddenInInstance takes the same lock).
	type dynCandidate struct {
		state    luaGameObjectState
		distance float32
	}
	var dynCandidates []dynCandidate
	srv.objectsMu.RLock()
	collectDyn := func(dyn *dynamicGameObjectState) {
		if dyn == nil || dyn.Hidden || dyn.GUID == selfGUID || !samePhase(dyn.PhaseMask) || dyn.Entry != entry || dyn.Map != mapID || dyn.InstanceID != instanceID {
			return
		}
		dx, dy, dz := float64(dyn.X-x), float64(dyn.Y-y), float64(dyn.Z-z)
		raw := math.Sqrt(dx*dx + dy*dy + dz*dz)
		if raw >= float64(distance)+float64(originReach) {
			return
		}
		currentDistance := float32(pointDistance(raw, float64(originReach)))
		dynCandidates = append(dynCandidates, dynCandidate{state: luaGameObjectState{GUID: dyn.GUID, LowGUID: dyn.LowGUID, Entry: dyn.Entry, DisplayID: dyn.DisplayID, Map: dyn.Map, InstanceID: dyn.InstanceID, X: dyn.X, Y: dyn.Y, Z: dyn.Z, Orientation: dyn.Orientation, Type: uint32(dyn.Type), GoState: uint32(dyn.State), LootState: 1, PhaseMask: dyn.PhaseMask}, distance: currentDistance})
	}
	for _, dyn := range srv.dynamicGameObjects {
		collectDyn(dyn)
	}
	for _, dyn := range srv.instanceGameObjects[instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}] {
		collectDyn(dyn)
	}
	srv.objectsMu.RUnlock()
	sort.Slice(dynCandidates, func(i, j int) bool { return dynCandidates[i].distance < dynCandidates[j].distance })
	for _, cand := range dynCandidates {
		if srv.isGameObjectHiddenInInstance(cand.state.Map, cand.state.InstanceID, cand.state.GUID) {
			continue
		}
		if !found || float64(cand.distance) < nearestDistance {
			return srv.luaGameObjectObject(cand.state)
		}
		break
	}
	if !found {
		return nil
	}
	return srv.luaGameObjectObject(nearest)
}

// gameObjectsInGridByEntry is the list twin of nearestGameObjectByEntry
// for the creature surface's GetGameObjectsInGrid:
// WorldObject::GetGameObjectListWithEntryInGrid (Object.cpp:3220, default
// range 250.0f): every gameobject of entry within range using the 2D
// metric (AllGameObjectsWithEntryInRange, GridNotifiers.h:1437-1454:
// IsWithinDist(go, range, false) — source combat reach added, GO reach
// 0, strict, phase-filtered; entry 0 wildcards). DB-spawn model only,
// instance-hidden skipped,
// GUID-sorted for determinism (the C++ grid-visit order is unspecified).
func (srv *Server) gameObjectsInGridByEntry(ctx context.Context, mapID, instanceID uint32, x, y, srcReach float32, srcPhase uint32, entry uint32, distance float32) []*scripting.Object {
	// AllGameObjectsWithEntryInRange (GridNotifiers.h:1437-1454): entry 0
	// is a wildcard; the metric is IsWithinDist(go, range, false) — 2D,
	// strict, source combat reach added (GO reach is 0); the searcher
	// pre-filters InSamePhase.
	range2d := distance + srcReach
	// The metric squares the bound (Position.h:143-144), so a negative
	// range matches inside |range+srcReach|; the SQL box only needs to
	// cover the visited cells (radius capped at SIZE_OF_GRIDS, plus
	// one cell of slack), the exact cell test runs per candidate.
	metricRadius := float32(math.Abs(float64(range2d)))
	boxRadius := metricRadius
	if boxRadius > 533.3333 {
		boxRadius = 533.3333
	}
	boxRadius += 533.3333 / 8
	entryClause := " AND g.id = ?"
	args := []any{mapID}
	if entry == 0 {
		entryClause = ""
	} else {
		args = append(args, entry)
	}
	args = append(args, float64(x-boxRadius), float64(x+boxRadius), float64(y-boxRadius), float64(y+boxRadius))
	rows, err := srv.WorldStore.DB.QueryContext(ctx, "SELECT g.guid, g.id, t.displayId, t.name, g.position_x, g.position_y, g.position_z, g.orientation, COALESCE(g.phaseMask, 0) FROM gameobject AS g JOIN gameobject_template AS t ON t.entry = g.id WHERE g.map = ?"+entryClause+" AND g.position_x BETWEEN ? AND ? AND g.position_y BETWEEN ? AND ? ORDER BY g.guid", args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var matches []luaGameObjectState
	for rows.Next() {
		var candidate luaGameObjectState
		if err := rows.Scan(&candidate.LowGUID, &candidate.Entry, &candidate.DisplayID, &candidate.Name, &candidate.X, &candidate.Y, &candidate.Z, &candidate.Orientation, &candidate.PhaseMask); err != nil {
			continue
		}
		candidate.Map = mapID
		candidate.InstanceID = instanceID
		candidate.GoState, candidate.LootState = 1, 1
		candidate.GUID = gameObjectGUID(candidate.LowGUID, candidate.Entry)
		if srv.isGameObjectHiddenInInstance(candidate.Map, candidate.InstanceID, candidate.GUID) {
			continue
		}
		if luaRangePhase(candidate.PhaseMask)&luaRangePhase(srcPhase) == 0 {
			continue
		}
		if !cellVisitContains(x, y, srcReach, distance, candidate.X, candidate.Y) {
			continue
		}
		if currentDistance := float32(math.Hypot(float64(candidate.X-x), float64(candidate.Y-y))); currentDistance < metricRadius {
			matches = append(matches, candidate)
		}
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].GUID < matches[j].GUID })
	out := make([]*scripting.Object, 0, len(matches))
	for _, m := range matches {
		out = append(out, srv.luaGameObjectObject(m))
	}
	return out
}

func (s *Server) isGameObjectHidden(guid uint64) bool {
	s.objectsMu.RLock()
	_, hidden := s.hiddenGameObjects[guid]
	s.objectsMu.RUnlock()
	return hidden
}

func errorsIsNoRows(err error) bool {
	return err == sql.ErrNoRows
}

func maxUint64(value int64, fallback int64) int64 {
	if value < fallback {
		return fallback
	}
	return value
}
