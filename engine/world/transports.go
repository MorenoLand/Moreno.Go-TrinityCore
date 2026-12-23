package world

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type continentTransport struct {
	Spawn          gameObjectSpawn
	Name           string
	TransportMapID uint32
	// InstanceID binds the transport to one instance (TransportMgr::
	// CreateTransport, TransportMgr.cpp:366-426, map != nullptr arm):
	// 0 is a continent transport, visible on the whole map; nonzero is
	// an instance transport, visible only to that instance's players.
	InstanceID      uint32
	PathID          uint32
	Path            *TransportTrajectory
	PathProgress    uint32
	StaticCreatures []creatureSpawn
	StaticObjects   []gameObjectSpawn
	LastUpdate      time.Time
	// CanBeStopped is the template moTransport.canBeStopped
	// (gameobject_template.data8, GameObjectData.h:242): it seeds the
	// Create GoState (Transport.cpp:95) and gates EnableMovement
	// (:563-569) and the Update ACTIVE arm (:178-179).
	CanBeStopped bool
	// PendingStop is the Transport::_pendingStop latch
	// (EnableMovement(false), Transport.cpp:563-569): advance keeps
	// stepping until the next stop frame, then freezes with
	// PathProgress snapped to the frame's ArriveTime and GoState
	// READY (:153-164); clearing it resumes through the stop window
	// so the departure event fires at DepartureTime.
	PendingStop bool
	// smart is the transport's SmartGameObjectAI script state
	// (smartStateForTransport): the MO_TRANSPORT rows (GO_EVENT_INFORM
	// 71 on the node arrival/departure events) hang off the transport
	// record itself, since transports carry no dynamic gameobject
	// record. Guarded by transportMu, like the rest of the struct.
	smart *smartScriptState
}

type continentTransportMovement struct {
	OldSpawn   gameObjectSpawn
	Spawn      gameObjectSpawn
	Passengers []creatureSpawn
	// InstanceID is the moved transport's instance binding (0 for a
	// continent transport): the broadcast fan-out below only streams
	// the movement to sessions in the same instance.
	InstanceID uint32
	// Teleported is set when the progress window crossed a same-map
	// teleport frame (TransportTrajectory.crossedSameMapTeleport):
	// passengers snap with the transport instead of riding the
	// segment, and the broadcast must send them a teleport packet
	// rather than silently rewriting their coordinates.
	Teleported bool
}

func (s *Server) loadContinentTransports(ctx context.Context) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || s.Data == nil {
		return
	}
	// Transport::Create reads the template addon only
	// (Transport.cpp:70,86-89): GetGameObjectOverride checks
	// m_spawnId first (GameObject.cpp:876-885), but Transport never
	// sets it, so a gameobject_overrides row keyed to a transport
	// GUID is ignored by C++ and must not win here either. Scale is
	// verbatim goinfo->size (:91), no sanitization.
	transportLoadQuery := func(withData6 bool) string {
		data6 := "COALESCE(gt.data6, 0)"
		if !withData6 {
			data6 = "0"
		}
		return "SELECT tr.guid, tr.entry, COALESCE(gt.name, ''), COALESCE(gt.data0, 0), COALESCE(gt.data1, 0), COALESCE(gt.data2, 0), " + data6 + ", COALESCE(gt.displayId, 0), COALESCE(gt.size, 0), COALESCE(gt.data8, 0), COALESCE(ta.flags, 0), COALESCE(ta.faction, 0) FROM transports AS tr JOIN gameobject_template AS gt ON gt.entry = tr.entry LEFT JOIN gameobject_template_addon AS ta ON ta.entry = gt.entry WHERE gt.type = 15 ORDER BY tr.guid"
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, transportLoadQuery(true))
	if err != nil && isMissingColumn(err) {
		rows, err = s.WorldStore.DB.QueryContext(ctx, transportLoadQuery(false))
	}
	if err != nil {
		if !missingTable(err) && s.Logger != nil {
			s.Logger.Warn("continent transport load failed", "error", err)
		}
		return
	}
	defer rows.Close()
	loaded := 0
	now := time.Now()
	for rows.Next() {
		var guid, entry, pathID, transportMapID, displayID, canBeStopped, flags, faction int64
		var name string
		var speed, acceleration, size float64
		if err := rows.Scan(&guid, &entry, &name, &pathID, &speed, &acceleration, &transportMapID, &displayID, &size, &canBeStopped, &flags, &faction); err != nil || guid < 0 || entry <= 0 || pathID <= 0 {
			continue
		}
		if guid == 0 {
			// CreateTransport generates a Mo_Transport GUID when the
			// transports row carries 0 (TransportMgr.cpp:398).
			generated := s.generateInstanceTransportGUID(ctx)
			if generated == 0 {
				continue
			}
			guid = int64(generated)
		}
		points, err := s.Data.TaxiPathPoints(uint32(pathID))
		path, pathErr := NewTransportTrajectory(points, float32(speed), float32(acceleration))
		if err != nil || pathErr != nil {
			if s.Logger != nil {
				if err == nil {
					err = pathErr
				}
				s.Logger.Warn("continent transport route unavailable", "entry", entry, "path", pathID, "error", err)
			}
			continue
		}
		// C++ SpawnContinentTransports skips templates whose path stays on a
		// single instanceable map (GeneratePath mapsUsed/inInstance,
		// TransportMgr.cpp); those are created per instance instead. A map
		// lookup failure leaves the row loaded, as before.
		instanceOnly := false
		if mapsUsed := transportPathMapsUsed(points); len(mapsUsed) == 1 {
			for mapID := range mapsUsed {
				if mapEntry, found, err := s.Data.Map(mapID); err == nil && found && mapEntry.Instanceable() {
					instanceOnly = true
				}
			}
		}
		if instanceOnly {
			if s.Logger != nil {
				s.Logger.Warn("continent transport skipped: instance transport", "entry", entry, "path", pathID)
			}
			continue
		}
		mapID, x, y, z, orientation := path.Position(0)
		if !validMovementPosition(x, y, z, orientation) {
			// Transport::Create IsPositionValid gate (:53-58).
			if s.Logger != nil {
				s.Logger.Warn("continent transport not created: invalid start position", "guid", guid, "entry", entry, "x", x, "y", y)
			}
			continue
		}
		state := uint8(1)
		if canBeStopped != 0 {
			state = 0
		}
		transport := &continentTransport{CanBeStopped: canBeStopped != 0, Spawn: gameObjectSpawn{GUID: uint32(guid), Entry: uint32(entry), Map: mapID, X: x, Y: y, Z: z, Orientation: orientation, State: state, AnimProgress: 255, Type: GameObjectTypeMOTransport, DisplayID: uint32(displayID), Size: float32(size), Flags: uint32(flags), Faction: uint32(faction), RotationW: 1, ParentRotation: [4]float32{0, 0, 0, 1}}, Name: name, TransportMapID: uint32(transportMapID), PathID: uint32(pathID), Path: path, LastUpdate: now}
		s.loadTransportPassengers(ctx, transport)
		transport.updatePosition()
		if s.Logger != nil {
			s.Logger.Debug("transport passengers loaded", "transport_guid", transportGUID(transport.Spawn.GUID), "entry", transport.Spawn.Entry, "map", transport.Spawn.Map, "transport_map_id", transport.TransportMapID, "path_id", transport.PathID, "creature_count", len(transport.StaticCreatures), "object_count", len(transport.StaticObjects))
		}
		s.transportMu.Lock()
		if s.transports == nil {
			s.transports = make(map[uint32]*continentTransport)
		}
		s.transports[transport.Spawn.GUID] = transport
		s.transportMu.Unlock()
		s.relocateTransportCreatureMotions(ctx, transport.passengerCreatures())
		loaded++
	}
	if err := rows.Err(); err != nil && s.Logger != nil {
		s.Logger.Warn("continent transport load truncated", "error", err)
	}
	if s.Logger != nil {
		s.Logger.Info("continent transports loaded", "count", loaded)
	}
}

// createInstanceTransport is the TransportMgr::CreateTransport
// (TransportMgr.cpp:366-426) instance arm: a transport built from its
// gameobject_template row alone (no `transports`-table row, which only
// ever holds continent transports) and bound to one instance map.
// The template's path must stay on a single instanceable map —
// GeneratePath's inInstance (TransportMgr.cpp:190-193) and
// CreateTransport's MapEntry.Instanceable() guard (:406-415) — and
// that map must be the instance map passed in. Creation is idempotent
// per (entry, instance): the gunship scripts guard on the stored GUID
// (instance_icecrown_citadel.cpp:1035-1042,
// instance_halls_of_reflection.cpp:382), and Go keeps no per-instance
// script state, so a second create for the same entry in the same
// instance returns the existing transport instead of a duplicate.
func (s *Server) createInstanceTransport(ctx context.Context, entry, mapID, instanceID uint32) *continentTransport {
	if s == nil || entry == 0 || mapID == 0 || instanceID == 0 || s.WorldStore == nil || s.WorldStore.DB == nil || s.Data == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.transportMu.Lock()
	for _, existing := range s.transports {
		if existing != nil && existing.InstanceID == instanceID && existing.Spawn.Entry == entry {
			s.transportMu.Unlock()
			return existing
		}
	}
	s.transportMu.Unlock()
	var name string
	var pathID, transportMapID, displayID, canBeStopped, flags, faction int64
	var speed, acceleration, size float64
	err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(gt.name, ''), COALESCE(gt.data0, 0), COALESCE(gt.data1, 0), COALESCE(gt.data2, 0), COALESCE(gt.data6, 0), COALESCE(gt.displayId, 0), COALESCE(gt.size, 0), COALESCE(gt.data8, 0), COALESCE(ta.flags, 0), COALESCE(ta.faction, 0) FROM gameobject_template AS gt LEFT JOIN gameobject_template_addon AS ta ON ta.entry = gt.entry WHERE gt.entry = ? AND gt.type = 15`, entry).Scan(&name, &pathID, &speed, &acceleration, &transportMapID, &displayID, &size, &canBeStopped, &flags, &faction)
	if err != nil && isMissingColumn(err) {
		err = s.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(gt.name, ''), COALESCE(gt.data0, 0), COALESCE(gt.data1, 0), COALESCE(gt.data2, 0), 0, COALESCE(gt.displayId, 0), COALESCE(gt.size, 0), COALESCE(gt.data8, 0), COALESCE(ta.flags, 0), COALESCE(ta.faction, 0) FROM gameobject_template AS gt LEFT JOIN gameobject_template_addon AS ta ON ta.entry = gt.entry WHERE gt.entry = ? AND gt.type = 15`, entry).Scan(&name, &pathID, &speed, &acceleration, &transportMapID, &displayID, &size, &canBeStopped, &flags, &faction)
	}
	if err != nil || pathID <= 0 {
		if s.Logger != nil {
			s.Logger.Warn("instance transport template unavailable", "entry", entry, "map", mapID, "instance", instanceID, "error", err)
		}
		return nil
	}
	points, err := s.Data.TaxiPathPoints(uint32(pathID))
	path, pathErr := NewTransportTrajectory(points, float32(speed), float32(acceleration))
	if err != nil || pathErr != nil {
		if s.Logger != nil {
			if err == nil {
				err = pathErr
			}
			s.Logger.Warn("instance transport route unavailable", "entry", entry, "path", pathID, "error", err)
		}
		return nil
	}
	if mapsUsed := transportPathMapsUsed(points); len(mapsUsed) != 1 {
		return nil
	} else {
		for usedMapID := range mapsUsed {
			if usedMapID != mapID {
				return nil
			}
			if mapEntry, found, mapErr := s.Data.Map(usedMapID); mapErr != nil || !found || !mapEntry.Instanceable() {
				return nil
			}
		}
	}
	startMap, x, y, z, orientation := path.Position(0)
	if startMap != mapID || !validMovementPosition(x, y, z, orientation) {
		// Transport::Create IsPositionValid gate (:53-58).
		return nil
	}
	guid := s.generateInstanceTransportGUID(ctx)
	if guid == 0 {
		return nil
	}
	state := uint8(1)
	if canBeStopped != 0 {
		state = 0
	}
	transport := &continentTransport{CanBeStopped: canBeStopped != 0, Spawn: gameObjectSpawn{GUID: guid, Entry: entry, Map: startMap, X: x, Y: y, Z: z, Orientation: orientation, State: state, AnimProgress: 255, Type: GameObjectTypeMOTransport, DisplayID: uint32(displayID), Size: float32(size), Flags: uint32(flags), Faction: uint32(faction), RotationW: 1, ParentRotation: [4]float32{0, 0, 0, 1}}, Name: name, TransportMapID: uint32(transportMapID), InstanceID: instanceID, PathID: uint32(pathID), Path: path, LastUpdate: time.Now()}
	s.loadTransportPassengers(ctx, transport)
	transport.updatePosition()
	s.transportMu.Lock()
	for _, existing := range s.transports {
		if existing != nil && existing.InstanceID == instanceID && existing.Spawn.Entry == entry {
			s.transportMu.Unlock()
			return existing
		}
	}
	if s.transports == nil {
		s.transports = make(map[uint32]*continentTransport)
	}
	s.transports[guid] = transport
	s.transportMu.Unlock()
	s.relocateTransportCreatureMotions(ctx, transport.passengerCreatures())
	// Map::AddToMap(Transport) broadcasts the create block to every
	// player already on the map who is not a passenger
	// (Map.cpp:700-713); without it a player already inside the
	// instance only ever receives movement updates for an unknown
	// GUID. The entering player is not worldReady yet and receives
	// the transport through SendInitTransports instead, so no
	// duplicate create.
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess == nil || sess.player == nil || !sess.worldReady.Load() {
			continue
		}
		if sess.player.Map != mapID || sess.player.InstanceID != instanceID {
			continue
		}
		if sess.player.TransportGUID == transportGUID(guid) || sess.player.TransportGUID == uint64(guid) {
			continue
		}
		updates := protocol.NewUpdateData()
		updates.AddUpdateBlock(buildTransportGameObjectUpdate(transport.Spawn, protocol.UpdateCreateObject))
		if packet, err := updates.BuildPacket(sess.compressionLevel()); err == nil {
			_ = sess.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
	}
	s.sessionsMu.RUnlock()
	return transport
}

// createInstanceTransports is the CreateInstanceTransports
// (TransportMgr.cpp:459-469) sweep: every MO_TRANSPORT template whose
// path stays on this instanceable map gets its per-instance transport.
// In this C++ tree the sweep itself is never called — the live creation
// points are the ICC/HoR instance and gunship-battle scripts — but Go
// has no Lua CreateTransport bridge, so instance entry is the closest
// creation moment: the transports exist before the entering player
// streams the map. Entries whose path is not instance-only on this map
// are skipped by createInstanceTransport's guard.
func (s *Server) createInstanceTransports(ctx context.Context, mapID, instanceID uint32) {
	if s == nil || mapID == 0 || instanceID == 0 || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT entry FROM gameobject_template WHERE type = 15 ORDER BY entry ASC`)
	if err != nil {
		if !missingTable(err) && s.Logger != nil {
			s.Logger.Warn("instance transport lookup failed", "map", mapID, "instance", instanceID, "error", err)
		}
		return
	}
	defer rows.Close()
	for rows.Next() {
		var entry int64
		if rows.Scan(&entry) != nil || entry <= 0 {
			continue
		}
		s.createInstanceTransport(ctx, uint32(entry), mapID, instanceID)
	}
	if err := rows.Err(); err != nil && s.Logger != nil {
		s.Logger.Warn("instance transport lookup truncated", "map", mapID, "instance", instanceID, "error", err)
	}
}

// generateInstanceTransportGUID mirrors
// ObjectGuidGenerator<HighGuid::Mo_Transport>::Generate
// (ObjectGuid.h:300-309): a fresh low GUID above every `transports`
// row and every live transport, from the in-memory counter seeded
// once, like generateItemGUID. Instance transports have no DB row,
// so the counter — not MAX(guid) per call — keeps concurrent
// instance entries from colliding.
func (s *Server) generateInstanceTransportGUID(ctx context.Context) uint32 {
	s.instanceTransportGUIDMu.Lock()
	defer s.instanceTransportGUIDMu.Unlock()
	if !s.instanceTransportGUIDReady {
		s.instanceTransportGUIDReady = true
		next := uint32(1)
		if s.WorldStore != nil && s.WorldStore.DB != nil {
			if ctx == nil {
				ctx = context.Background()
			}
			var maxDB int64
			if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) FROM transports").Scan(&maxDB); err == nil && maxDB > 0 && maxDB < int64(^uint32(0)) {
				next = uint32(maxDB) + 1
			}
		}
		s.transportMu.Lock()
		for guid := range s.transports {
			if guid >= next {
				next = guid + 1
			}
		}
		s.transportMu.Unlock()
		s.instanceTransportGUIDNext = next
	}
	if s.instanceTransportGUIDNext == 0 || s.instanceTransportGUIDNext >= 0xFFFFFFFE {
		if s.Logger != nil {
			s.Logger.Error("object: instance transport GUID counter overflow, cannot generate new transport GUIDs")
		}
		return 0
	}
	guid := s.instanceTransportGUIDNext
	s.instanceTransportGUIDNext++
	return guid
}

// transportInstanceMatches reports whether the transport behind
// guid may carry a passenger from instanceID: continent transports
// (InstanceID 0) match any, instance transports only their own.
func (s *Server) transportInstanceMatches(guid uint64, instanceID uint32) bool {
	if s == nil {
		return false
	}
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	for _, transport := range s.transports {
		if transport == nil {
			continue
		}
		if guid == uint64(transport.Spawn.GUID) || guid == transportGUID(transport.Spawn.GUID) || guid == gameObjectGUID(transport.Spawn.GUID, transport.Spawn.Entry) {
			return transport.InstanceID == 0 || transport.InstanceID == instanceID
		}
	}
	return false
}

func (s *Server) transportSpawnForGUID(guid uint64) (gameObjectSpawn, bool) {
	if s == nil {
		return gameObjectSpawn{}, false
	}
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	for _, transport := range s.transports {
		if transport == nil {
			continue
		}
		rawGUID := transportGUID(transport.Spawn.GUID)
		if guid == uint64(transport.Spawn.GUID) || guid == rawGUID || guid == gameObjectGUID(transport.Spawn.GUID, transport.Spawn.Entry) {
			return transport.Spawn, true
		}
	}
	return gameObjectSpawn{}, false
}

// playerTransGUID is Unit::GetTransGUID (Unit.cpp:12109-12117) for a
// player: the vehicle base GUID while seated, else the transport GUID,
// else 0. Go stamps TransportGUID with the vehicle base at board
// (VehicleJoinEvent, Vehicle.cpp:865-869), so the two fields usually
// agree while seated; the VehicleGUID-first read keeps the answer
// right when the stamp is missing or stale (a seatInfo-less board, a
// teleport ack that cleared the stamp). This is NOT GetTransport: a
// vehicle rider's trans GUID is the vehicle, never the MO transport
// the vehicle itself may ride.
func playerTransGUID(state *playerState) uint64 {
	if state == nil {
		return 0
	}
	if state.VehicleGUID != 0 {
		return state.VehicleGUID
	}
	return state.TransportGUID
}

// creatureTransGUID is Unit::GetTransGUID (Unit.cpp:12109-12117) for a
// creature motion, the playerTransGUID twin. Pure field read: the
// caller holds motionMu or owns the snapshot, as with the other
// motion-field reads.
func creatureTransGUID(motion *creatureMotion) uint64 {
	if motion == nil {
		return 0
	}
	if motion.VehicleGUID != 0 {
		return motion.VehicleGUID
	}
	return motion.TransportGUID
}

// resolveTransportGUID is WorldObject::GetTransport (Object.h:518,
// m_transport) in GUID form: the MO transport the unit is a passenger
// of, or 0. Boarding a vehicle does not clear m_transport in C++
// (VehicleJoinEvent stamps only the movement info, Vehicle.cpp:
// 865-869), so a rider who boarded from a transport deck still reads
// that transport here even though GetTransGUID reads the vehicle. Go
// overwrites TransportGUID with the vehicle base at board, losing the
// underlying transport, so the seated arm recovers it through the
// base chain: the base's own GetTransport, recursively. The unseated
// arm accepts only a GUID that resolves to a live MO transport spawn,
// so a stale vehicle stamp left by an exit leg reads as no transport,
// as C++'s cleared m_transport does. A rider put into a seat without
// ever being a transport passenger (a spell ride from off the deck)
// reads the base's transport here where C++ reads null — the Go model
// cannot tell the two boardings apart. Depth-capped against vehicle
// cycles. Takes no motionMu: the base lookups lock internally, so
// callers must not hold motionMu.
func (s *Server) resolveTransportGUID(mapID, instanceID uint32, vehicleGUID, stampedGUID uint64, depth int) uint64 {
	if s == nil || depth > 8 {
		return 0
	}
	if vehicleGUID == 0 {
		if stampedGUID == 0 {
			return 0
		}
		if spawn, ok := s.transportSpawnForGUID(stampedGUID); ok {
			return transportGUID(spawn.GUID)
		}
		return 0
	}
	if base := s.findCreatureMotion(mapID, instanceID, vehicleGUID); base != nil {
		s.motionMu.Lock()
		baseVehicle, baseTransport := base.VehicleGUID, base.TransportGUID
		s.motionMu.Unlock()
		return s.resolveTransportGUID(mapID, instanceID, baseVehicle, baseTransport, depth+1)
	}
	if baseSess := s.findSessionByGUID(vehicleGUID); baseSess != nil && baseSess.player != nil {
		return s.resolveTransportGUID(mapID, instanceID, baseSess.player.VehicleGUID, baseSess.player.TransportGUID, depth+1)
	}
	return 0
}

// playerTransportGUID is GetTransport for a player (see
// resolveTransportGUID): the MO transport GUID or 0, never the
// vehicle base. The death, dark-water, save and dynobj legs gate on
// this, not on the conflated TransportGUID field.
func (s *Server) playerTransportGUID(state *playerState) uint64 {
	if state == nil {
		return 0
	}
	return s.resolveTransportGUID(state.Map, state.InstanceID, state.VehicleGUID, state.TransportGUID, 0)
}

// creatureTransportGUID is GetTransport for a creature, from a
// motionMu snapshot of the motion's vehicle/transport stamps.
func (s *Server) creatureTransportGUID(mapID, instanceID uint32, vehicleGUID, stampedGUID uint64) uint64 {
	return s.resolveTransportGUID(mapID, instanceID, vehicleGUID, stampedGUID, 0)
}

// directTransport is Unit::GetDirectTransport (Unit.cpp:12119-12124):
// the TransportBase the unit directly rides — the vehicle while
// seated, else the MO transport, else none. GUID is the base's GUID
// (the GetTransGUID value), Vehicle distinguishes the two
// TransportBase kinds, X/Y/Z/Orientation is the base's current world
// position (the CalculatePassengerPosition/Offset frame), and Seat is
// the movement-info transport seat (the vehicle seat while seated,
// the standing-passenger seat otherwise, -1 by C++ default,
// MovementInfo.h:40).
type directTransport struct {
	GUID        uint64
	Vehicle     bool
	X           float32
	Y           float32
	Z           float32
	Orientation float32
	Seat        int8
}

// calculatePassengerPosition is TransportBase::CalculatePassengerPosition
// (VehicleDefines.h:134-143) against this direct transport's frame:
// transport-frame offsets to world coordinates.
func (d directTransport) calculatePassengerPosition(x, y, z, o float32) (float32, float32, float32, float32) {
	return CalculatePassengerPosition(d.X, d.Y, d.Z, d.Orientation, x, y, z, o)
}

// calculatePassengerOffset is TransportBase::CalculatePassengerOffset
// (VehicleDefines.h:145-156) against this direct transport's frame:
// world coordinates to transport-frame offsets.
func (d directTransport) calculatePassengerOffset(x, y, z, o float32) (float32, float32, float32, float32) {
	return CalculatePassengerOffset(d.X, d.Y, d.Z, d.Orientation, x, y, z, o)
}

// transportBasePosition resolves a TransportBase GUID — an MO
// transport spawn, a creature vehicle base, or a player vehicle
// base — to its current world position. It is the frame lookup
// behind the direct-transport helpers and the spell-destination
// transport association, whose GUID is a GetTransGUID value and so
// may name a vehicle, not only an MO transport. Takes no motionMu.
func (s *Server) transportBasePosition(mapID, instanceID uint32, guid uint64) (float32, float32, float32, float32, bool) {
	if s == nil || guid == 0 {
		return 0, 0, 0, 0, false
	}
	if spawn, ok := s.transportSpawnForGUID(guid); ok {
		return spawn.X, spawn.Y, spawn.Z, spawn.Orientation, true
	}
	if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		s.motionMu.Lock()
		x, y, z, o := motion.X, motion.Y, motion.Z, motion.Orientation
		s.motionMu.Unlock()
		return x, y, z, o, true
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		return sess.player.X, sess.player.Y, sess.player.Z, sess.player.Orientation, true
	}
	return 0, 0, 0, 0, false
}

// playerDirectTransport is GetDirectTransport for a player. The bool
// reports whether the base position resolved; GUID, Vehicle and Seat
// are filled whenever the player rides anything, so a caller that
// only needs the identity (the teleport packet's transport leg) can
// use them even when the frame lookup fails.
func (s *Server) playerDirectTransport(state *playerState) (directTransport, bool) {
	if state == nil {
		return directTransport{}, false
	}
	if state.VehicleGUID != 0 {
		direct := directTransport{GUID: state.VehicleGUID, Vehicle: true, Seat: state.VehicleSeat}
		x, y, z, o, ok := s.transportBasePosition(state.Map, state.InstanceID, state.VehicleGUID)
		direct.X, direct.Y, direct.Z, direct.Orientation = x, y, z, o
		return direct, ok
	}
	if state.TransportGUID == 0 {
		return directTransport{}, false
	}
	spawn, ok := s.transportSpawnForGUID(state.TransportGUID)
	if !ok {
		return directTransport{}, false
	}
	return directTransport{GUID: transportGUID(spawn.GUID), X: spawn.X, Y: spawn.Y, Z: spawn.Z, Orientation: spawn.Orientation, Seat: state.TransportSeat}, true
}

// creatureDirectTransport is GetDirectTransport for a creature, from
// a motionMu snapshot of the motion's vehicle/transport stamps and
// seat. The bool reports whether the base position resolved, as in
// playerDirectTransport.
func (s *Server) creatureDirectTransport(mapID, instanceID uint32, vehicleGUID, stampedGUID uint64, seat int8) (directTransport, bool) {
	if vehicleGUID != 0 {
		direct := directTransport{GUID: vehicleGUID, Vehicle: true, Seat: seat}
		x, y, z, o, ok := s.transportBasePosition(mapID, instanceID, vehicleGUID)
		direct.X, direct.Y, direct.Z, direct.Orientation = x, y, z, o
		return direct, ok
	}
	if stampedGUID == 0 {
		return directTransport{}, false
	}
	spawn, ok := s.transportSpawnForGUID(stampedGUID)
	if !ok {
		return directTransport{}, false
	}
	return directTransport{GUID: transportGUID(spawn.GUID), X: spawn.X, Y: spawn.Y, Z: spawn.Z, Orientation: spawn.Orientation, Seat: seat}, true
}

// transportPassengerHomeOrientation is Creature::GetTransportHomePosition's
// orientation (Creature.h:302) for a static MO-transport passenger:
// the transport-frame spawn orientation stamped by
// Transport::CreateNPCPassenger (Transport.cpp:323) and
// Transport::SummonPassenger (:486), kept on the transport's static
// passenger row. A creature with no row on the transport (a vehicle
// rider, a dynamic passenger) reports false; its C++ transport home
// is whatever an earlier transport leg left, defaulting to 0.
func (s *Server) transportPassengerHomeOrientation(transportGUIDValue, creatureGUID uint64) (float32, bool) {
	if s == nil || transportGUIDValue == 0 || creatureGUID == 0 {
		return 0, false
	}
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	for _, transport := range s.transports {
		if transport == nil {
			continue
		}
		if transportGUIDValue != uint64(transport.Spawn.GUID) && transportGUIDValue != transportGUID(transport.Spawn.GUID) && transportGUIDValue != gameObjectGUID(transport.Spawn.GUID, transport.Spawn.Entry) {
			continue
		}
		for _, passenger := range transport.StaticCreatures {
			guid := passenger.RawGUID
			if guid == 0 {
				guid = creatureWorldGUID(passenger.GUID, passenger.Entry)
			}
			if guid == creatureGUID {
				return passenger.TransportO, true
			}
		}
		return 0, false
	}
	return 0, false
}

func (s *Server) loadTransportPassengers(ctx context.Context, transport *continentTransport) bool {
	if s == nil || transport == nil || transport.TransportMapID == 0 || s.WorldStore == nil || s.WorldStore.DB == nil {
		return false
	}
	// CreateNPCPassenger/CreateGOPassenger respawn gates
	// (Transport.cpp:302-303,350-351): a passenger whose respawn
	// time is still pending is not recreated. Creature records
	// carry the DB map (the template transport-map id); DB rows
	// may carry either that or the continent map the transport
	// sailed on when the passenger died, so both match.
	respawning := make(map[uint32]struct{})
	respawningGO := make(map[uint32]struct{})
	now := time.Now()
	s.motionMu.Lock()
	for guid, respawn := range s.creatureRespawns {
		if respawn.Map == transport.TransportMapID && respawn.InstanceID == transport.InstanceID && respawn.At.After(now) {
			respawning[guid] = struct{}{}
		}
	}
	for _, respawns := range s.instanceCreatureRespawns {
		for guid, respawn := range respawns {
			if respawn.Map == transport.TransportMapID && respawn.InstanceID == transport.InstanceID && respawn.At.After(now) {
				respawning[guid] = struct{}{}
			}
		}
	}
	s.motionMu.Unlock()
	if s.CharactersStore != nil && s.CharactersStore.DB != nil {
		rows, err := s.CharactersStore.DB.QueryContext(ctx, `SELECT type, spawnId FROM respawn WHERE type IN (0, 1) AND mapId IN (?, ?) AND instanceId = ? AND respawnTime > ?`, transport.TransportMapID, transport.Spawn.Map, transport.InstanceID, now.Unix())
		if err == nil {
			for rows.Next() {
				var respawnType int64
				var guid uint32
				if rows.Scan(&respawnType, &guid) == nil {
					if respawnType == 1 {
						respawningGO[guid] = struct{}{}
					} else {
						respawning[guid] = struct{}{}
					}
				}
			}
			rows.Close()
		}
	}
	// LoadStaticPassengers (Transport.cpp:533-552) reads the grid
	// store (GetMapObjectGuids(mapID, GetSpawnMode())), which
	// AddCreatureToGrid/AddGameobjectToGrid populate only for rows
	// whose spawnMask carries the spawn-mode bit and that are not
	// game-event or pool managed (ObjectMgr.cpp:2089,2239-2240,
	// 2385,2545-2546). Strict bit test: mask 0 is never gridded.
	spawnModeBit := uint32(1) << s.spellDifficultyMode(transport.Spawn.Map, transport.InstanceID)
	creatures, err := s.WorldStore.DB.QueryContext(ctx, `SELECT c.guid, c.id, c.position_x, c.position_y, c.position_z, c.orientation,
		COALESCE(NULLIF(c.modelid, 0), NULLIF(t.modelid1, 0), 1), t.faction, t.npcflag, t.unit_flags, t.dynamicflags,
		t.maxlevel, c.curhealth, t.RegenHealth, c.curmana, t.scale, t.HoverHeight, t.speed_walk, t.speed_run, t.BaseAttackTime, t.RangeAttackTime,
		COALESCE(ca.mount, cta.mount, 0), COALESCE(ca.bytes1, cta.bytes1, 0), COALESCE(ca.bytes2, cta.bytes2, 0), COALESCE(ca.emote, cta.emote, 0),
		COALESCE(eq.ItemID1, 0), COALESCE(eq.ItemID2, 0), COALESCE(eq.ItemID3, 0),
		COALESCE(t.flags_extra, 0), COALESCE(t.type_flags, 0), c.phaseMask, COALESCE(c.equipment_id, 0)
		FROM creature AS c JOIN creature_template AS t ON t.entry = c.id
		LEFT JOIN creature_addon AS ca ON ca.guid = c.guid
		LEFT JOIN creature_template_addon AS cta ON cta.entry = c.id
		LEFT JOIN creature_equip_template AS eq ON eq.CreatureID = c.id AND c.equipment_id != 0 AND eq.ID = c.equipment_id
		LEFT JOIN game_event_creature AS gec ON gec.guid = c.guid
		LEFT JOIN pool_members AS pm ON pm.type = 0 AND pm.spawnId = c.guid
		WHERE c.map = ? AND (c.spawnMask & ?) <> 0 AND gec.guid IS NULL AND pm.spawnId IS NULL ORDER BY c.guid`, transport.TransportMapID, spawnModeBit)
	creaturesLoaded := err == nil
	if err == nil {
		for creatures.Next() {
			var spawn creatureSpawn
			var guid, entry, model, faction, npcFlags, unitFlags, dynamicFlags, level, health, regenerateHealth, mana, attackTime, rangedAttack, mount, bytes1, bytes2, emote, item1, item2, item3, flagsExtra, typeFlags, phaseMask, equipmentID int64
			var x, y, z, orientation, scale, hoverHeight, walkSpeed, runSpeed float64
			if creatures.Scan(&guid, &entry, &x, &y, &z, &orientation, &model, &faction, &npcFlags, &unitFlags, &dynamicFlags, &level, &health, &regenerateHealth, &mana, &scale, &hoverHeight, &walkSpeed, &runSpeed, &attackTime, &rangedAttack, &mount, &bytes1, &bytes2, &emote, &item1, &item2, &item3, &flagsExtra, &typeFlags, &phaseMask, &equipmentID) != nil {
				continue
			}
			if _, waitingRespawn := respawning[uint32(guid)]; waitingRespawn {
				continue
			}
			spawn = creatureSpawn{GUID: uint32(guid), Entry: uint32(entry), Map: transport.TransportMapID, X: float32(x), Y: float32(y), Z: float32(z), Orientation: float32(orientation), Model: uint32(model), Faction: uint32(faction), NPCFlags: uint32(npcFlags), UnitFlags: uint32(unitFlags), DynamicFlags: uint32(dynamicFlags), Level: uint32(level), Health: uint32(health), RegenerateHealth: regenerateHealth != 0, Mana: uint32(mana), Scale: float32(scale), HoverHeight: float32(hoverHeight), WalkSpeed: float32(walkSpeed), RunSpeed: float32(runSpeed), AttackTime: uint32(attackTime), RangedAttack: uint32(rangedAttack), Mount: uint32(mount), Bytes1: uint32(bytes1), Bytes2: uint32(bytes2), Emote: uint32(emote), Item1: uint32(item1), Item2: uint32(item2), Item3: uint32(item3), EquipmentID: int32(equipmentID), FlagsExtra: uint32(flagsExtra), TypeFlags: uint32(typeFlags), PhaseMask: uint32(phaseMask)}
			s.resolveRandomEquipment(ctx, &spawn)
			spawn.TransportGUID = transportGUID(transport.Spawn.GUID)
			spawn.TransportX, spawn.TransportY, spawn.TransportZ, spawn.TransportO = spawn.X, spawn.Y, spawn.Z, spawn.Orientation
			transport.StaticCreatures = append(transport.StaticCreatures, spawn)
		}
		creatures.Close()
	}
	objects, err := s.WorldStore.DB.QueryContext(ctx, `SELECT g.guid, g.id, g.position_x, g.position_y, g.position_z, g.orientation, g.rotation0, g.rotation1, g.rotation2, g.rotation3,
		g.state, g.animprogress, t.type, t.displayId, t.size, COALESCE(ta.flags, 0), COALESCE(ta.faction, 0), COALESCE(ta.artkit0, 0),
		COALESCE(ga.parent_rotation0, 0), COALESCE(ga.parent_rotation1, 0), COALESCE(ga.parent_rotation2, 0), COALESCE(ga.parent_rotation3, 1), g.phaseMask
		FROM gameobject AS g JOIN gameobject_template AS t ON t.entry = g.id
		LEFT JOIN gameobject_template_addon AS ta ON ta.entry = g.id
		LEFT JOIN gameobject_addon AS ga ON ga.guid = g.guid
		LEFT JOIN game_event_gameobject AS geg ON geg.guid = g.guid
		LEFT JOIN pool_members AS pm ON pm.type = 1 AND pm.spawnId = g.guid
		WHERE g.map = ? AND (g.spawnMask & ?) <> 0 AND geg.guid IS NULL AND pm.spawnId IS NULL ORDER BY g.guid`, transport.TransportMapID, spawnModeBit)
	objectsLoaded := err == nil
	if err == nil {
		for objects.Next() {
			var spawn gameObjectSpawn
			var guid, entry, state, animProgress, objectType, displayID, flags, faction, artKit, phaseMask int64
			var x, y, z, orientation, rotationX, rotationY, rotationZ, rotationW, size, parentRotation0, parentRotation1, parentRotation2, parentRotation3 float64
			if objects.Scan(&guid, &entry, &x, &y, &z, &orientation, &rotationX, &rotationY, &rotationZ, &rotationW, &state, &animProgress, &objectType, &displayID, &size, &flags, &faction, &artKit, &parentRotation0, &parentRotation1, &parentRotation2, &parentRotation3, &phaseMask) != nil {
				continue
			}
			if _, waitingRespawn := respawningGO[uint32(guid)]; waitingRespawn {
				continue
			}
			spawn = gameObjectSpawn{GUID: uint32(guid), Entry: uint32(entry), Map: transport.TransportMapID, X: float32(x), Y: float32(y), Z: float32(z), Orientation: float32(orientation), State: uint8(state), AnimProgress: uint8(animProgress), Type: uint8(objectType), DisplayID: uint32(displayID), Size: float32(size), Flags: uint32(flags), Faction: uint32(faction), ArtKit: uint8(artKit), ParentRotation: validatedParentRotation([4]float32{float32(parentRotation0), float32(parentRotation1), float32(parentRotation2), float32(parentRotation3)}), PhaseMask: uint32(phaseMask)}
			spawn.RotationX, spawn.RotationY, spawn.RotationZ, spawn.RotationW = validatedGameObjectRotation(float32(rotationX), float32(rotationY), float32(rotationZ), float32(rotationW), spawn.Orientation)
			transport.StaticObjects = append(transport.StaticObjects, spawn)
		}
		objects.Close()
	}
	return creaturesLoaded && objectsLoaded
}

func (s *Server) reloadTransportPassengers(ctx context.Context, guid uint32) ([]creatureSpawn, bool) {
	if s == nil {
		return nil, false
	}
	s.transportMu.Lock()
	current := s.transports[guid]
	if current == nil {
		s.transportMu.Unlock()
		return nil, false
	}
	replacement := *current
	replacement.StaticCreatures = nil
	replacement.StaticObjects = nil
	s.transportMu.Unlock()
	if !s.loadTransportPassengers(ctx, &replacement) {
		return nil, false
	}
	replacement.updatePosition()
	if s.Logger != nil {
		s.Logger.Debug("transport passengers reloaded", "transport_guid", transportGUID(replacement.Spawn.GUID), "entry", replacement.Spawn.Entry, "map", replacement.Spawn.Map, "transport_map_id", replacement.TransportMapID, "path_id", replacement.PathID, "path_progress", replacement.PathProgress, "creature_count", len(replacement.StaticCreatures), "object_count", len(replacement.StaticObjects))
	}
	s.transportMu.Lock()
	current = s.transports[guid]
	if current == nil || current.Spawn.Map != replacement.Spawn.Map || current.PathProgress != replacement.PathProgress {
		s.transportMu.Unlock()
		return nil, false
	}
	current.StaticCreatures = replacement.StaticCreatures
	current.StaticObjects = replacement.StaticObjects
	passengers := current.passengerCreatures()
	s.transportMu.Unlock()
	return passengers, true
}

// reviveTransportPassengerRespawn revives a transport passenger whose respawn
// came due: scheduleCreatureRespawn stores the DB map (the template
// transport-map id), but the passenger motion lives on the transport's
// current continent map, so the direct lookup in processCreatureRespawns
// misses and the motion would stay dead until the next map change. A live
// dead motion is revived in place (its position stays under
// relocateTransportCreatureMotions: the respawn coordinates are
// transport-frame offsets, not world coordinates); a missing motion means
// a map-change reload skipped the passenger while respawning, so the
// passengers reload and the next tick re-materializes it.
func (s *Server) reviveTransportPassengerRespawn(ctx context.Context, respawn creatureRespawn) (*creatureMotion, uint32) {
	if s == nil || respawn.GUID == 0 || respawn.Entry == 0 || respawn.Map == 0 {
		return nil, 0
	}
	rawGUID := creatureWorldGUID(respawn.GUID, respawn.Entry)
	s.transportMu.Lock()
	var transport *continentTransport
	for _, candidate := range s.transports {
		if candidate != nil && candidate.TransportMapID == respawn.Map {
			transport = candidate
			break
		}
	}
	s.transportMu.Unlock()
	if transport == nil {
		return nil, 0
	}
	s.motionMu.Lock()
	if m := s.findCreatureMotionLocked(transport.Spawn.Map, transport.InstanceID, rawGUID); m != nil {
		m.Health = respawn.Health
		m.MaxHealth = respawn.Health
		m.BaseMaxHealth = respawn.Health
		m.InCombat, m.TargetGUID, m.Moving = false, 0, false
		m.Looted = false
		m.TapPlayerGUID, m.TapGroupID = 0, 0
		m.PlayerDamageReq = respawn.Health / 2
		s.motionMu.Unlock()
		return m, transport.Spawn.Map
	}
	s.motionMu.Unlock()
	if passengers, ok := s.reloadTransportPassengers(ctx, transport.Spawn.GUID); ok {
		s.relocateTransportCreatureMotions(ctx, passengers)
		s.motionMu.Lock()
		m := s.findCreatureMotionLocked(transport.Spawn.Map, transport.InstanceID, rawGUID)
		s.motionMu.Unlock()
		if m != nil {
			return m, transport.Spawn.Map
		}
	}
	return nil, 0
}

// transportNodeFire is one collected Transport::DoEventIfAny fire
// (Transport.cpp:748-755): a node arrival/departure event id, with the
// map the trajectory reports at that progress. Collected under
// transportMu and dispatched after it is released — SmartAI actions
// take motionMu, and the transport lock must never be held under them.
type transportNodeFire struct {
	guid       uint64
	mapID      uint32
	instanceID uint32
	eventID    uint32
}

// enableMovement is Transport::EnableMovement (Transport.cpp:
// 563-569): a pure _pendingStop latch, gated on canBeStopped; the
// freeze/resume itself happens in advance at the stop frame.
func (t *continentTransport) enableMovement(enabled bool) {
	if t == nil || !t.CanBeStopped {
		return
	}
	t.PendingStop = !enabled
}

// enableTransportMovement resolves a transport by any of its GUID
// forms and applies EnableMovement under transportMu.
func (s *Server) enableTransportMovement(guid uint64, enabled bool) {
	if s == nil || guid == 0 {
		return
	}
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	for _, candidate := range s.transports {
		if candidate == nil {
			continue
		}
		if guid == uint64(candidate.Spawn.GUID) || guid == transportGUID(candidate.Spawn.GUID) || guid == gameObjectGUID(candidate.Spawn.GUID, candidate.Spawn.Entry) {
			candidate.enableMovement(enabled)
			return
		}
	}
}

func (t *continentTransport) updatePosition() {
	if t == nil || t.Path == nil {
		return
	}
	t.Spawn.Map, t.Spawn.X, t.Spawn.Y, t.Spawn.Z, t.Spawn.Orientation = t.Path.Position(t.PathProgress)
	t.Spawn.TransportProgress = t.PathProgress
	t.Spawn.TransportPeriod = t.Path.Period()
}

// pendingStopSnap finds the stop-frame arrival a pending stop
// freezes at (Transport::Update :153-164): the first stop window
// [arrival, departure) the progress window (old, candidate] enters,
// or the window old already sits in (C++ snaps back to ArriveTime
// even mid-stop). ok=false when no stop window is reached.
func (t *continentTransport) pendingStopSnap(old, candidate uint32) (uint32, bool) {
	period := t.Path.Period()
	best := uint32(0)
	found := false
	for i := range t.Path.frames {
		frame := &t.Path.frames[i]
		if frame.point.Flags != 2 || frame.departure <= frame.arrival {
			continue
		}
		// Occurrences of this window at or after old's period.
		base := old - old%period
		for _, start := range []uint32{base, base + period} {
			arrive, depart := start+frame.arrival, start+frame.departure
			if old >= arrive && old < depart {
				return arrive, true
			}
			if arrive > old && arrive <= candidate && (!found || arrive < best) {
				best, found = arrive, true
			}
		}
	}
	return best, found
}

func (t *continentTransport) advance(now time.Time) (bool, []transportNodeFire, bool) {
	if t == nil || t.Path == nil || t.Path.Period() == 0 {
		return false, nil, false
	}
	if t.LastUpdate.IsZero() {
		t.LastUpdate = now
		t.updatePosition()
		return false, nil, false
	}
	delta := now.Sub(t.LastUpdate).Milliseconds()
	t.LastUpdate = now
	if delta <= 0 {
		return false, nil, false
	}
	oldProgress := t.PathProgress
	candidate := oldProgress + uint32(delta)
	if t.PendingStop && t.CanBeStopped {
		// Transport::Update pending-stop arm (:133,153-164):
		// progress advances until the stop frame, then freezes
		// snapped to ArriveTime with GoState READY. Frozen ticks
		// do not advance (IsMoving false, _pendingStop set).
		if snap, ok := t.pendingStopSnap(oldProgress, candidate); ok {
			if snap == oldProgress && t.Spawn.State == GameObjectStateReady {
				// MoveToNextWaypoint re-arm (Transport.cpp:571-581):
				// the frame-0 arrival is untriggered on the first
				// Update even when a pending stop freezes the
				// transport at progress 0 before any advance.
				if oldProgress == 0 {
					var zero []transportNodeFire
					for i := range t.Path.frames {
						if t.Path.frames[i].arrival == 0 && t.Path.frames[i].point.ArrivalEventID != 0 {
							zero = append(zero, transportNodeFire{guid: transportGUID(t.Spawn.GUID), mapID: t.Spawn.Map, instanceID: t.InstanceID, eventID: t.Path.frames[i].point.ArrivalEventID})
						}
					}
					if len(zero) > 0 {
						return false, zero, false
					}
				}
				return false, nil, false
			}
			t.PathProgress = snap
			t.Spawn.State = GameObjectStateReady
			t.updatePosition()
			var events []transportNodeFire
			if snap > oldProgress {
				events = t.crossedNodeEvents(oldProgress, snap)
			}
			// A snap-back (EnableMovement(false) mid-stop) moves
			// progress backwards; crossedSameMapTeleport would
			// read that as a period wrap and spuriously teleport
			// passengers. Events already carry the snap>old guard.
			return true, events, snap > oldProgress && t.Path.crossedSameMapTeleport(oldProgress, snap)
		}
	}
	t.PathProgress = candidate
	if t.CanBeStopped {
		// Departure arm (:178-179): ACTIVE while not waiting at a
		// pending stop. A resumed transport keeps READY through
		// the rest of its stop window; a normal stop never left
		// ACTIVE, so the READY+in-window test only matches the
		// resumed case.
		timer := candidate % t.Path.Period()
		waiting := false
		if t.Spawn.State == GameObjectStateReady {
			for i := range t.Path.frames {
				frame := &t.Path.frames[i]
				if frame.point.Flags == 2 && timer >= frame.arrival && timer < frame.departure {
					waiting = true
					break
				}
			}
		}
		if !waiting {
			t.Spawn.State = GameObjectStateActive
		}
	}
	t.updatePosition()
	return true, t.crossedNodeEvents(oldProgress, t.PathProgress), t.Path.crossedSameMapTeleport(oldProgress, t.PathProgress)
}

// crossedNodeEvents is the Transport::DoEventIfAny leg (Transport.cpp:
// 149/:170): the node arrival/departure event ids whose frame times
// fall in (oldProgress, newProgress] modulo the route period. Stop
// frames (Flags 2) carry distinct arrival/departure times;
// pass-through frames share one time and fire both ids at once, in
// C++ order (arrival, then departure). A tick is ~100ms against a
// period of minutes, so at most one period boundary can fall in the
// window.
func (t *continentTransport) crossedNodeEvents(oldProgress, newProgress uint32) []transportNodeFire {
	if t == nil || t.Path == nil || t.Path.Period() == 0 || newProgress <= oldProgress {
		return nil
	}
	period := t.Path.Period()
	// A window of a full period or more crosses every frame time
	// once (the C++ frame walk fires each current frame's events
	// once on its way to the timer frame); shorter windows use the
	// modulo crossing test. Fires sort by their offset into the
	// window so a period wrap emits in C++ frame-walk (chronological)
	// order, arrival before departure at equal times.
	fullPeriod := newProgress-oldProgress >= period
	oldMod := oldProgress % period
	newMod := newProgress % period
	crossed := func(at uint32) bool {
		if fullPeriod {
			return true
		}
		// Transport::Update (Transport.cpp:149-175) fires the frame-0
		// arrival on the first tick: GeneratePath sets
		// keyFrames[0].ArriveTime = 0 (TransportMgr.cpp:325) and the
		// first Update runs with timer 0. PathProgress starts at 0 and
		// only grows, so the first advance is the only window whose
		// old progress is 0 — a 0-time event belongs to it and to no
		// later window, which requires at > oldMod.
		if oldProgress == 0 && at == 0 {
			return true
		}
		if newMod >= oldMod {
			return at > oldMod && at <= newMod
		}
		return at > oldMod || at <= newMod
	}
	offset := func(at uint32) uint32 {
		if at > oldMod {
			return at - oldMod
		}
		return at + period - oldMod
	}
	type timedFire struct {
		off  uint32
		dep  bool
		fire transportNodeFire
	}
	guid := transportGUID(t.Spawn.GUID)
	var timed []timedFire
	for i := range t.Path.frames {
		frame := &t.Path.frames[i]
		if frame.point.ArrivalEventID != 0 && crossed(frame.arrival) {
			mapID, _, _, _, _ := t.Path.Position(frame.arrival)
			timed = append(timed, timedFire{offset(frame.arrival), false, transportNodeFire{guid: guid, mapID: mapID, instanceID: t.InstanceID, eventID: frame.point.ArrivalEventID}})
		}
		if frame.point.DepartureEventID != 0 && crossed(frame.departure) {
			mapID, _, _, _, _ := t.Path.Position(frame.departure)
			timed = append(timed, timedFire{offset(frame.departure), true, transportNodeFire{guid: guid, mapID: mapID, instanceID: t.InstanceID, eventID: frame.point.DepartureEventID}})
		}
	}
	sort.SliceStable(timed, func(i, j int) bool {
		if timed[i].off != timed[j].off {
			return timed[i].off < timed[j].off
		}
		return !timed[i].dep && timed[j].dep
	})
	out := make([]transportNodeFire, 0, len(timed))
	for _, tf := range timed {
		out = append(out, tf.fire)
	}
	return out
}

func (s *Server) updateContinentTransports(now time.Time) {
	if s == nil {
		return
	}
	changes := make([]continentTransportMovement, 0)
	nodeFires := make([]transportNodeFire, 0)
	s.transportMu.Lock()
	for _, transport := range s.transports {
		if transport == nil {
			continue
		}
		oldSpawn := transport.Spawn
		moved, events, teleported := transport.advance(now)
		if moved {
			changes = append(changes, continentTransportMovement{OldSpawn: oldSpawn, Spawn: transport.Spawn, Passengers: transport.passengerCreatures(), InstanceID: transport.InstanceID, Teleported: teleported})
		}
		nodeFires = append(nodeFires, events...)
	}
	s.transportMu.Unlock()
	for _, change := range changes {
		if change.OldSpawn.Map != change.Spawn.Map {
			s.unloadTransportCreatureMotions(change.OldSpawn.Map, transportGUID(change.Spawn.GUID), change.Passengers)
			if passengers, ok := s.reloadTransportPassengers(context.Background(), change.Spawn.GUID); ok {
				change.Passengers = passengers
			}
		}
		s.relocateTransportCreatureMotions(context.Background(), change.Passengers)
		s.broadcastTransportMovement(change)
	}
	// Transport::DoEventIfAny (Transport.cpp:748-755): the node
	// arrival/departure events crossed by the advance inform the
	// transport's SmartAI (GO_EVENT_INFORM, 71) — the Thundercaller /
	// Iron Eagle / Purple Princess / Cloudkisser / Mighty Wind / Zephyr
	// TALK + timed-list rows. Fired after transportMu is released:
	// SmartAI actions take motionMu.
	for _, fire := range nodeFires {
		s.gameObjectEventInform(context.Background(), fire.mapID, fire.instanceID, fire.guid, fire.eventID, 0)
	}
	s.teleportStrandedTransportPassengers()
	s.expireTransportSummons(now)
}

func (s *Server) nearbyTransportSpawns(state playerState, distance float64) []gameObjectSpawn {
	if s == nil {
		return nil
	}
	result := make([]gameObjectSpawn, 0)
	s.transportMu.Lock()
	for _, transport := range s.transports {
		if transport == nil || transport.Spawn.Map != state.Map || (transport.InstanceID != 0 && transport.InstanceID != state.InstanceID) || math.Hypot(float64(transport.Spawn.X-state.X), float64(transport.Spawn.Y-state.Y)) > distance {
			continue
		}
		result = append(result, transport.Spawn)
	}
	s.transportMu.Unlock()
	return result
}

func (s *Server) attachedTransportSnapshot(state playerState) (continentTransport, bool) {
	if s == nil {
		return continentTransport{}, false
	}
	// GetTransport, not the raw stamp: a vehicle rider's
	// TransportGUID names its vehicle, but the rider is still a
	// passenger of the transport under the vehicle.
	attachedGUID := s.playerTransportGUID(&state)
	if attachedGUID == 0 {
		return continentTransport{}, false
	}
	var transport continentTransport
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	for _, candidate := range s.transports {
		if candidate == nil || (attachedGUID != uint64(candidate.Spawn.GUID) && attachedGUID != transportGUID(candidate.Spawn.GUID) && attachedGUID != gameObjectGUID(candidate.Spawn.GUID, candidate.Spawn.Entry)) {
			continue
		}
		transport = *candidate
		transport.StaticCreatures = append([]creatureSpawn(nil), candidate.StaticCreatures...)
		transport.StaticObjects = append([]gameObjectSpawn(nil), candidate.StaticObjects...)
		return transport, true
	}
	return continentTransport{}, false
}

func (s *session) markTransportPassengerVisible(guid, transportGUID uint64) bool {
	if s == nil || guid == 0 || transportGUID == 0 {
		return false
	}
	s.visibleTransportPassengersMu.Lock()
	defer s.visibleTransportPassengersMu.Unlock()
	if s.visibleTransportPassengers == nil {
		s.visibleTransportPassengers = make(map[uint64]uint64)
	}
	if _, found := s.visibleTransportPassengers[guid]; found {
		return false
	}
	s.visibleTransportPassengers[guid] = transportGUID
	return true
}

func (s *session) clearTransportPassengerVisible(guid, transportGUID uint64) bool {
	if s == nil || guid == 0 || transportGUID == 0 {
		return false
	}
	s.visibleTransportPassengersMu.Lock()
	defer s.visibleTransportPassengersMu.Unlock()
	if s.visibleTransportPassengers[guid] != transportGUID {
		return false
	}
	delete(s.visibleTransportPassengers, guid)
	return true
}

func (s *session) clearTransportPassengerVisibility(transportGUID uint64) []uint64 {
	if s == nil || transportGUID == 0 {
		return nil
	}
	s.visibleTransportPassengersMu.Lock()
	defer s.visibleTransportPassengersMu.Unlock()
	guids := make([]uint64, 0)
	for guid, parent := range s.visibleTransportPassengers {
		if parent == transportGUID {
			guids = append(guids, guid)
			delete(s.visibleTransportPassengers, guid)
		}
	}
	sort.Slice(guids, func(i, j int) bool { return guids[i] < guids[j] })
	return guids
}

func (s *session) resetTransportPassengerVisibility() {
	if s == nil {
		return
	}
	s.visibleTransportPassengersMu.Lock()
	s.visibleTransportPassengers = nil
	s.visibleTransportPassengersMu.Unlock()
}

// sendRemoveTransports is Map::SendRemoveTransports (Map.cpp:2985-2996)
// from RemovePlayerFromMap (:1017): an out-of-range update block for
// every transport on the origin map except the player's own. The own
// transport resolves through GetTransport (playerTransportGUID): a
// vehicle rider's TransportGUID stamp names the vehicle, not the MO
// transport under it, so the raw stamp alone would out-of-range the
// rider's own transport.
func (s *session) sendRemoveTransports(mapID, instanceID uint32) {
	if s == nil || s.server == nil || s.player == nil {
		return
	}
	ownGUID := s.server.playerTransportGUID(s.player)
	updates := protocol.NewUpdateData()
	count := 0
	s.server.transportMu.Lock()
	for _, transport := range s.server.transports {
		if transport == nil || transport.Spawn.Map != mapID ||
			(transport.InstanceID != 0 && transport.InstanceID != instanceID) {
			continue
		}
		rawGUID := transportGUID(transport.Spawn.GUID)
		if rawGUID == s.player.TransportGUID || rawGUID == ownGUID ||
			uint64(transport.Spawn.GUID) == ownGUID ||
			gameObjectGUID(transport.Spawn.GUID, transport.Spawn.Entry) == ownGUID {
			continue
		}
		updates.AddOutOfRangeGUID(rawGUID)
		count++
	}
	s.server.transportMu.Unlock()
	if count == 0 {
		return
	}
	if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil && packet != nil {
		_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
	}
}

// pruneVisibleTransportPlayers drops the given GUIDs from the observer's
// visiblePlayers set and returns only the ones actually marked, so the
// caller sends out-of-range destroys exactly for players the client
// holds — the visiblePlayers twin of clearTransportPassengerVisible.
func (s *session) pruneVisibleTransportPlayers(guids []uint64) []uint64 {
	if s == nil || len(guids) == 0 {
		return nil
	}
	s.visiblePlayersMu.Lock()
	defer s.visiblePlayersMu.Unlock()
	removed := make([]uint64, 0, len(guids))
	for _, guid := range guids {
		if guid == 0 {
			continue
		}
		if _, ok := s.visiblePlayers[guid]; !ok {
			continue
		}
		delete(s.visiblePlayers, guid)
		removed = append(removed, guid)
	}
	return removed
}

// transportPlayerPassengerGUIDs returns the sorted GUIDs of one
// transport's player passengers, using the same classification the
// same-map refresh fan-out marks visiblePlayers with: direct passengers
// (TransportGUID == transport GUID in either form) plus vehicle riders
// whose vehicle is a transport passenger creature or a direct-passenger
// driver. The caller holds no session lock; the scan takes sessionsMu.
// Membership in the observer's visiblePlayers is the only further gate,
// so unmarked, teleport-pending, or cross-map passengers are harmless
// inclusions — they simply prune nothing.
func (s *Server) transportPlayerPassengerGUIDs(rawGUID uint64, spawnGUID uint32, creaturePassengerGUIDs map[uint64]struct{}) []uint64 {
	if s == nil || rawGUID == 0 {
		return nil
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	direct := make(map[uint64]struct{})
	for sess := range s.sessions {
		if sess == nil || sess.player == nil {
			continue
		}
		if sess.player.TransportGUID == rawGUID || sess.player.TransportGUID == uint64(spawnGUID) {
			direct[sess.player.GUID] = struct{}{}
		}
	}
	guids := make([]uint64, 0, len(direct))
	for guid := range direct {
		guids = append(guids, guid)
	}
	for sess := range s.sessions {
		if sess == nil || sess.player == nil || sess.player.VehicleGUID == 0 {
			continue
		}
		if _, ok := direct[sess.player.GUID]; ok {
			continue
		}
		if _, ok := creaturePassengerGUIDs[sess.player.VehicleGUID]; ok {
			guids = append(guids, sess.player.GUID)
			continue
		}
		if _, ok := direct[sess.player.VehicleGUID]; ok {
			guids = append(guids, sess.player.GUID)
		}
	}
	sort.Slice(guids, func(i, j int) bool { return guids[i] < guids[j] })
	return guids
}

func (s *Server) updateTransportPassengerVisibility(ctx context.Context, observer *session, transport continentTransport) {
	if s == nil || observer == nil || observer.player == nil {
		return
	}
	transportGUID := transportGUID(transport.Spawn.GUID)
	distance := s.visibilityRangeForMap(transport.Spawn.Map)
	if observer.player.Map != transport.Spawn.Map {
		guids := observer.clearTransportPassengerVisibility(transportGUID)
		// Same gap as the cross-map broadcast arm: the branch cleared
		// creature/GO passenger marks but left player passengers the
		// same-map fan-out had marked visible, so a departed player
		// stayed rendered until the observer's own sweep. A player on
		// another map than the observer is out of range by itself.
		creaturePassengerGUIDs := make(map[uint64]struct{}, len(transport.StaticCreatures))
		for _, passenger := range transport.passengerCreatures() {
			guid := passenger.RawGUID
			if guid == 0 {
				guid = creatureWorldGUID(passenger.GUID, passenger.Entry)
			}
			creaturePassengerGUIDs[guid] = struct{}{}
		}
		playerGUIDs := observer.pruneVisibleTransportPlayers(s.transportPlayerPassengerGUIDs(transportGUID, transport.Spawn.GUID, creaturePassengerGUIDs))
		if len(guids) == 0 && len(playerGUIDs) == 0 {
			return
		}
		updates := protocol.NewUpdateData()
		for _, guid := range guids {
			updates.AddOutOfRangeGUID(guid)
		}
		for _, guid := range playerGUIDs {
			updates.AddOutOfRangeGUID(guid)
		}
		if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil && packet != nil {
			_ = observer.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
		return
	}
	updates := protocol.NewUpdateData()
	seesHidden := observer.gmVisibilityDetect >= secGameMaster
	// Seer distance leg (CanSeeOrDetect GetViewpoint leg,
	// Object.cpp:1618, as on the creature-create helper): a bound
	// observer receives a transport passenger when the viewpoint sits
	// near the transport, not only when the observer's body does.
	// Unresolvable viewpoints fail open to the body coords. Resolved
	// after sessionsMu drops: the lookup takes motionMu and sessionsMu
	// itself, and the refresh loop runs lock-free.
	cx, cy := observer.player.X, observer.player.Y
	if vx, vy, _, ok := s.seerDeliveryPosition(transport.Spawn.Map, observer.player.InstanceID, observer.player.GUID, observer.player.FarsightGUID); ok {
		cx, cy = vx, vy
	}
	isGhost := observer.player.Health > 0 && observer.player.PlayerFlags&playerFlagGhost != 0
	creatureGUIDs := make([]uint64, 0, len(transport.StaticCreatures))
	creaturePositions := make([]string, 0, len(transport.StaticCreatures))
	objectGUIDs := make([]uint64, 0, len(transport.StaticObjects))
	removedGUIDs := make([]uint64, 0)
	for _, passenger := range transport.passengerCreatures() {
		guid := passenger.RawGUID
		if guid == 0 {
			guid = creatureWorldGUID(passenger.GUID, passenger.Entry)
		}
		if !validMovementPosition(passenger.X, passenger.Y, passenger.Z, passenger.Orientation) || distance <= 0 || passenger.Map != observer.player.Map || math.Hypot(float64(passenger.X-cx), float64(passenger.Y-cy)) > distance {
			if observer.clearTransportPassengerVisible(guid, transportGUID) {
				updates.AddOutOfRangeGUID(guid)
				removedGUIDs = append(removedGUIDs, guid)
			}
			continue
		}
		if s.creatureCorpseRemoved(passenger.GUID, observer.player.Map, 0) {
			if observer.clearTransportPassengerVisible(guid, transportGUID) {
				updates.AddOutOfRangeGUID(guid)
				removedGUIDs = append(removedGUIDs, guid)
			}
			continue
		}
		passengerPhase := passenger.PhaseMask
		if passengerPhase == 0 {
			passengerPhase = 1
		}
		if passengerPhase&observer.currentPlayerPhaseMask() == 0 {
			if observer.clearTransportPassengerVisible(guid, transportGUID) {
				updates.AddOutOfRangeGUID(guid)
				removedGUIDs = append(removedGUIDs, guid)
			}
			continue
		}
		if isGhost && !seesHidden && !s.creatureVisibleToGhostSeer(*observer.player, &passenger) {
			if observer.clearTransportPassengerVisible(guid, transportGUID) {
				updates.AddOutOfRangeGUID(guid)
				removedGUIDs = append(removedGUIDs, guid)
			}
			continue
		}
		if !observer.markTransportPassengerVisible(guid, transportGUID) {
			continue
		}
		creatureGUIDs = append(creatureGUIDs, guid)
		creaturePositions = append(creaturePositions, fmt.Sprintf("%d@%.2f,%.2f,%.2f/%.2f,%.2f,%.2f,%.2f", guid, passenger.X, passenger.Y, passenger.Z, passenger.TransportX, passenger.TransportY, passenger.TransportZ, passenger.TransportO))
		stats := s.loadCreatureStats(ctx, passenger.Entry)
		passenger.BoundingRadius, passenger.CombatReach, passenger.MaxHealth = stats.BoundingRadius, stats.CombatReach, stats.MaxHealth
		passenger.Health = creatureSpawnHealth(passenger.RegenerateHealth, passenger.Health, stats.MaxHealth, s.creatureRankHealthMod(stats.Rank))
		s.applyCreatureMotionToSpawn(*observer.player, &passenger)
		updates.AddUpdateBlock(buildCreatureUpdate(ctx, passenger, observer, false))
	}
	for _, passenger := range transport.passengerObjects() {
		guid := gameObjectGUID(passenger.GUID, passenger.Entry)
		// GameObjectRelocation's UpdateObjectVisibility(false)
		// (Map.cpp:1170) runs VisibleChangesNotifier over the GO's
		// own GetVisibilityRange (Object.cpp:1534-1542, :3546): the
		// Large/Infinite override wins over the map range, and
		// transport/destructible-building GOs are always visible
		// (GameObject.cpp:1272), as on the DB sweep.
		passengerRange := s.gameObjectVisibilityRangeForState(passenger.Map, passenger.Entry, passenger.Type, false)
		if passengerRange <= 0 {
			passengerRange = distance
		}
		if !validMovementPosition(passenger.X, passenger.Y, passenger.Z, passenger.Orientation) || passengerRange <= 0 || passenger.Map != observer.player.Map || (passenger.Type != GameObjectTypeTransport && passenger.Type != GameObjectTypeDestructibleBuilding && math.Hypot(float64(passenger.X-cx), float64(passenger.Y-cy)) > passengerRange) {
			if observer.clearTransportPassengerVisible(guid, transportGUID) {
				updates.AddOutOfRangeGUID(guid)
				removedGUIDs = append(removedGUIDs, guid)
			}
			continue
		}
		passengerPhase := passenger.PhaseMask
		if passengerPhase == 0 {
			passengerPhase = 1
		}
		if passengerPhase&observer.currentPlayerPhaseMask() == 0 {
			if observer.clearTransportPassengerVisible(guid, transportGUID) {
				updates.AddOutOfRangeGUID(guid)
				removedGUIDs = append(removedGUIDs, guid)
			}
			continue
		}
		if !observer.markTransportPassengerVisible(guid, transportGUID) {
			continue
		}
		objectGUIDs = append(objectGUIDs, guid)
		updates.AddUpdateBlock(buildGameObjectUpdate(passenger, false))
	}
	// Player passengers (same arrival gap as the creature/GO loop):
	// C++ re-visits every player around m_seer on its own update
	// (Player::UpdateVisibilityForPlayer, Player.cpp:22794-22799) while
	// Transport::UpdatePassengerPositions (Transport.cpp:692-744)
	// relocates player passengers via PlayerRelocation, so a stationary
	// observer sees a sailing boat's players arrive. Go has no per-tick
	// observer sweep — the sweep runs only on the observer's own
	// movement, spells, or login/worldport — so the transport refresh
	// is the arrival trigger. Mirror the creature/GO loop: seer-gated
	// distance (same cx, cy), canSeePlayer gate (phase, GM-invisible,
	// stealth/detect legs), create-only for newly visible passengers,
	// out-of-range prune for departed ones, visiblePlayers marked so
	// the sweep never double-creates. Direct passengers (TransportGUID
	// == transport GUID) plus vehicle riders whose vehicle is itself a
	// transport passenger (a creature passenger GUID, or a direct
	// passenger driver GUID); teleport-pending passengers are skipped,
	// their positions are pre-move and the worldport broadcast covers
	// their arrival. Runs only on a positive map sight range, as the
	// sweep early-returns on a non-positive range. The canSeePlayer and
	// distance verdicts are taken under sessionsMu, as the sweep does.
	playerGUIDs := make([]uint64, 0)
	playerRemovedGUIDs := make([]uint64, 0)
	if playerDistance := s.visibilityRangeForMap(observer.player.Map); playerDistance > 0 {
		type transportPlayerPassenger struct {
			state       playerState
			runtime     *session
			partyMember bool
			inRange     bool
		}
		creaturePassengerGUIDs := make(map[uint64]struct{}, len(transport.StaticCreatures))
		for _, passenger := range transport.passengerCreatures() {
			guid := passenger.RawGUID
			if guid == 0 {
				guid = creatureWorldGUID(passenger.GUID, passenger.Entry)
			}
			creaturePassengerGUIDs[guid] = struct{}{}
		}
		candidates := make([]transportPlayerPassenger, 0)
		s.sessionsMu.RLock()
		for sess := range s.sessions {
			if sess == nil || !sess.worldReady.Load() || sess.player == nil || sess.player.GUID == observer.player.GUID || sess.player.Map != observer.player.Map || sess.player.InstanceID != observer.player.InstanceID || sess.nearTeleportPending || sess.farTeleportPending {
				continue
			}
			inRange := canSeePlayer(observer, sess) && math.Hypot(float64(sess.player.X-cx), float64(sess.player.Y-cy)) <= playerDistance
			candidates = append(candidates, transportPlayerPassenger{state: *sess.player, runtime: sess, partyMember: observer.groupID != 0 && sess.groupID == observer.groupID, inRange: inRange})
		}
		s.sessionsMu.RUnlock()
		directGUIDs := make(map[uint64]struct{}, len(candidates))
		for _, passenger := range candidates {
			if passenger.state.TransportGUID == transportGUID || passenger.state.TransportGUID == uint64(transport.Spawn.GUID) {
				directGUIDs[passenger.state.GUID] = struct{}{}
			}
		}
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].state.GUID < candidates[j].state.GUID })
		observerState := *observer.player
		for _, passenger := range candidates {
			_, direct := directGUIDs[passenger.state.GUID]
			if !direct && s.playerTransportGUID(&passenger.state) != transportGUID {
				if _, ok := creaturePassengerGUIDs[passenger.state.VehicleGUID]; !ok {
					if _, ok := directGUIDs[passenger.state.VehicleGUID]; !ok {
						continue
					}
				}
			}
			if !passenger.inRange {
				observer.visiblePlayersMu.Lock()
				_, visible := observer.visiblePlayers[passenger.state.GUID]
				observer.visiblePlayersMu.Unlock()
				if visible {
					observer.removeVisiblePlayers([]uint64{passenger.state.GUID})
					updates.AddOutOfRangeGUID(passenger.state.GUID)
					playerRemovedGUIDs = append(playerRemovedGUIDs, passenger.state.GUID)
				}
				continue
			}
			observer.visiblePlayersMu.Lock()
			_, visible := observer.visiblePlayers[passenger.state.GUID]
			observer.visiblePlayersMu.Unlock()
			if visible {
				continue
			}
			packet, err := s.buildPlayerUpdateForRecipient(passenger.state, false, passenger.partyMember, passenger.runtime, &observerState)
			if err != nil || packet == nil {
				continue
			}
			var body []byte
			if packet.Opcode == uint16(protocol.OpcodeSMSG_UPDATE_OBJECT) {
				body = packet.Payload.Bytes()
			} else {
				body, err = protocol.DecompressUpdatePayload(packet.Payload.Bytes())
			}
			if err != nil || len(body) < 4 {
				continue
			}
			reader := protocol.NewReader(body)
			blockCount, err := reader.ReadU32()
			if err != nil || blockCount == 0 {
				continue
			}
			block, err := reader.Read(reader.Remaining())
			if err != nil {
				continue
			}
			observer.visiblePlayersMu.Lock()
			if observer.visiblePlayers == nil {
				observer.visiblePlayers = make(map[uint64]struct{})
			}
			if _, ok := observer.visiblePlayers[passenger.state.GUID]; ok {
				observer.visiblePlayersMu.Unlock()
				continue
			}
			observer.visiblePlayers[passenger.state.GUID] = struct{}{}
			observer.visiblePlayersMu.Unlock()
			updates.AddUpdateBlock(block)
			playerGUIDs = append(playerGUIDs, passenger.state.GUID)
		}
	}
	if !updates.HasData() {
		return
	}
	rollbackVisibility := func() {
		for _, guid := range creatureGUIDs {
			observer.clearTransportPassengerVisible(guid, transportGUID)
		}
		for _, guid := range objectGUIDs {
			observer.clearTransportPassengerVisible(guid, transportGUID)
		}
		for _, guid := range removedGUIDs {
			observer.markTransportPassengerVisible(guid, transportGUID)
		}
		for _, guid := range playerGUIDs {
			observer.removeVisiblePlayers([]uint64{guid})
		}
		observer.markVisiblePlayers(playerRemovedGUIDs)
	}
	packet, err := updates.BuildPacket(s.compressionLevel())
	if err != nil || packet == nil {
		rollbackVisibility()
		if err != nil {
			observer.debug("transport passenger update build failed", "player_guid", observer.playerGUID, "transport_guid", transportGUID, "error", err)
		}
		return
	}
	sent, err := observer.writeWithStatus(packet.Opcode, packet.Payload.Bytes(), true)
	if err != nil || !sent {
		rollbackVisibility()
		if err != nil {
			observer.debug("transport passenger update write failed", "player_guid", observer.playerGUID, "transport_guid", transportGUID, "creature_guids", creatureGUIDs, "object_guids", objectGUIDs, "removed_guids", removedGUIDs, "player_guids", playerGUIDs, "player_removed_guids", playerRemovedGUIDs, "error", err)
		}
		return
	}
	// Create-time aura pairing for the newly marked passengers only
	// (Player::UpdateVisibilityOf -> SendInitialVisiblePackets,
	// Player.cpp: the unit's pre-existing auras ride the visibility
	// change, not a later sweep): the merged packet above carried the
	// creates, so the aura packets follow it, after the write proved
	// good — a failed write rolled the marks back, and pairing then
	// would leave auras without a create. Removed GUIDs ride
	// out-of-range destroys and need no pairing; creature GUIDs are
	// the world GUIDs the create blocks carried, player GUIDs resolve
	// through the passenger sessions as sendVisiblePlayerAuras does.
	for _, guid := range creatureGUIDs {
		observer.sendCreatureAurasForTarget(observer.player.Map, observer.player.InstanceID, guid)
	}
	for _, guid := range playerGUIDs {
		if target := s.findSessionByGUID(guid); target != nil {
			observer.sendAurasForTarget(guid, target)
		}
	}
	observer.debug("transport passengers streamed", "player_guid", observer.playerGUID, "player_map", observer.player.Map, "player_x", observer.player.X, "player_y", observer.player.Y, "player_z", observer.player.Z, "transport_guid", transportGUID, "transport_map", transport.Spawn.Map, "transport_x", transport.Spawn.X, "transport_y", transport.Spawn.Y, "transport_z", transport.Spawn.Z, "transport_orientation", transport.Spawn.Orientation, "path_progress", transport.PathProgress, "creature_guids", creatureGUIDs, "creature_positions", creaturePositions, "object_guids", objectGUIDs, "removed_guids", removedGUIDs, "player_guids", playerGUIDs, "player_removed_guids", playerRemovedGUIDs, "write_bytes", len(packet.Payload.Bytes()))
}

func (s *Server) buildAttachedTransportUpdate(ctx context.Context, state playerState) (*protocol.Packet, error) {
	transport, found := s.attachedTransportSnapshot(state)
	if !found {
		return nil, nil
	}
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(buildTransportGameObjectUpdate(transport.Spawn, protocol.UpdateCreateObject))
	return updates.BuildPacket(s.compressionLevel())
}

func (s *Server) buildAttachedTransportPassengerUpdates(ctx context.Context, state playerState, observer *session) (*protocol.Packet, error) {
	transport, found := s.attachedTransportSnapshot(state)
	if !found {
		return nil, nil
	}
	updates := protocol.NewUpdateData()
	for _, passenger := range transport.passengerCreatures() {
		guid := passenger.RawGUID
		if guid == 0 {
			guid = creatureWorldGUID(passenger.GUID, passenger.Entry)
		}
		passengerPhase := passenger.PhaseMask
		if passengerPhase == 0 {
			passengerPhase = 1
		}
		if observer != nil && observer.player != nil && passengerPhase&observer.currentPlayerPhaseMask() == 0 {
			continue
		}
		if observer != nil && observer.player != nil && observer.player.Health > 0 && observer.player.PlayerFlags&playerFlagGhost != 0 && observer.gmVisibilityDetect == 0 && !s.creatureVisibleToGhostSeer(*observer.player, &passenger) {
			continue
		}
		if observer != nil && !observer.markTransportPassengerVisible(guid, transportGUID(transport.Spawn.GUID)) {
			continue
		}
		stats := s.loadCreatureStats(ctx, passenger.Entry)
		passenger.BoundingRadius, passenger.CombatReach, passenger.MaxHealth = stats.BoundingRadius, stats.CombatReach, stats.MaxHealth
		passenger.Health = creatureSpawnHealth(passenger.RegenerateHealth, passenger.Health, stats.MaxHealth, s.creatureRankHealthMod(stats.Rank))
		s.applyCreatureMotionToSpawn(state, &passenger)
		updates.AddUpdateBlock(buildCreatureUpdate(ctx, passenger, observer, false))
	}
	for _, passenger := range transport.passengerObjects() {
		passengerPhase := passenger.PhaseMask
		if passengerPhase == 0 {
			passengerPhase = 1
		}
		if observer != nil && observer.player != nil && passengerPhase&observer.currentPlayerPhaseMask() == 0 {
			continue
		}
		if observer != nil && !observer.markTransportPassengerVisible(gameObjectGUID(passenger.GUID, passenger.Entry), transportGUID(transport.Spawn.GUID)) {
			continue
		}
		updates.AddUpdateBlock(buildGameObjectUpdate(passenger, false))
	}
	if !updates.HasData() {
		return nil, nil
	}
	return updates.BuildPacket(s.compressionLevel())
}

func (s *Server) buildAttachedTransportPlayerUpdates(state playerState, exclude uint64, observer *session) (*protocol.Packet, []uint64, error) {
	transport, found := s.attachedTransportSnapshot(state)
	if !found {
		return nil, nil, nil
	}
	rawGUID := transportGUID(transport.Spawn.GUID)
	players := make([]playerState, 0)
	runtimeSessions := make(map[uint64]*session)
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess == nil || !sess.worldReady.Load() || sess.player == nil || sess.player.GUID == exclude || sess.player.Map != state.Map || sess.player.InstanceID != state.InstanceID {
			continue
		}
		players = append(players, *sess.player)
		runtimeSessions[sess.player.GUID] = sess
	}
	s.sessionsMu.RUnlock()
	// GetTransport membership: direct passengers plus vehicle riders
	// whose base chain reaches this transport. Resolved after
	// sessionsMu drops — the chain lookup takes it again.
	passengers := players[:0]
	for _, passenger := range players {
		if passenger.TransportGUID == rawGUID || passenger.TransportGUID == uint64(transport.Spawn.GUID) || s.playerTransportGUID(&passenger) == rawGUID {
			passengers = append(passengers, passenger)
		}
	}
	players = passengers
	sort.Slice(players, func(i, j int) bool { return players[i].GUID < players[j].GUID })
	packets := make([]*protocol.Packet, 0, len(players))
	guids := make([]uint64, 0, len(players))
	for _, passenger := range players {
		runtime := runtimeSessions[passenger.GUID]
		if observer != nil && runtime != nil && !canSeePlayer(observer, runtime) {
			continue
		}
		partyMember := observer != nil && observer.groupID != 0 && runtime != nil && runtime.groupID == observer.groupID
		recipient := state
		packet, err := s.buildPlayerUpdateForRecipient(passenger, false, partyMember, runtime, &recipient)
		if err != nil {
			return nil, nil, err
		}
		if packet != nil {
			packets = append(packets, packet)
			guids = append(guids, passenger.GUID)
		}
	}
	if len(packets) == 0 {
		return nil, nil, nil
	}
	packet, err := protocol.MergeUpdatePackets(s.compressionLevel(), packets...)
	return packet, guids, err
}

func (s *Server) buildMapTransportUpdates(state playerState, exclude uint64) (*protocol.Packet, error) {
	if s == nil {
		return nil, nil
	}
	// Map::SendInitTransports (Map.cpp:2972-2983) skips the player's
	// own transport by GetTransport identity; the caller's exclude is
	// the raw TransportGUID stamp, which names the vehicle for a
	// rider, so resolve the MO transport through playerTransportGUID
	// as well or the rider gets a duplicate create for its own deck.
	ownGUID := s.playerTransportGUID(&state)
	spawns := make([]gameObjectSpawn, 0)
	s.transportMu.Lock()
	for _, transport := range s.transports {
		if transport == nil || transport.Spawn.Map != state.Map || (transport.InstanceID != 0 && transport.InstanceID != state.InstanceID) {
			continue
		}
		rawGUID := transportGUID(transport.Spawn.GUID)
		if rawGUID == exclude || rawGUID == ownGUID ||
			uint64(transport.Spawn.GUID) == ownGUID ||
			gameObjectGUID(transport.Spawn.GUID, transport.Spawn.Entry) == ownGUID {
			continue
		}
		spawns = append(spawns, transport.Spawn)
	}
	s.transportMu.Unlock()
	sort.Slice(spawns, func(i, j int) bool {
		return transportGUID(spawns[i].GUID) < transportGUID(spawns[j].GUID)
	})
	if len(spawns) == 0 {
		return nil, nil
	}
	updates := protocol.NewUpdateData()
	for _, spawn := range spawns {
		updates.AddUpdateBlock(buildTransportGameObjectUpdate(spawn, protocol.UpdateCreateObject))
	}
	return updates.BuildPacket(s.compressionLevel())
}

func (t *continentTransport) passengerCreatures() []creatureSpawn {
	if t == nil {
		return nil
	}
	result := make([]creatureSpawn, 0, len(t.StaticCreatures))
	for _, local := range t.StaticCreatures {
		spawn := local
		spawn.TransportGUID = transportGUID(t.Spawn.GUID)
		spawn.Map = t.Spawn.Map
		spawn.InstanceID = t.InstanceID
		spawn.X, spawn.Y, spawn.Z, spawn.Orientation = CalculatePassengerPosition(t.Spawn.X, t.Spawn.Y, t.Spawn.Z, t.Spawn.Orientation, local.TransportX, local.TransportY, local.TransportZ, local.TransportO)
		result = append(result, spawn)
	}
	return result
}

// summonTransportPassenger is the Transport::SummonPassenger twin
// (Transport.cpp:390-506): a temporary creature summoned onto the
// transport at the given offsets. The offsets convert to world
// coordinates via CalculatePassengerPosition (TransportBase), the
// creature carries the transport GUID with the offsets stored
// (SetTransport / m_movementInfo.transport.pos), its home is the
// world position (SetHomePosition) with the transport home the
// offsets (SetTransportHomePosition), and it ignores pathfinding
// (UNIT_STATE_IGNORE_PATHFINDING, stamped by
// relocateTransportCreatureMotions). The spawn joins
// StaticCreatures, so the passenger sweep keeps it riding;
// expireTransportSummons drives the timed-family expiry the
// DB-row sweep cannot reach (summonedMotionsInRange excludes
// transport passengers). summonType/duration are the C++
// TempSummonType/duration pair (InitStats lifetime stamping
// mirrors summonTempCreature); in-tree C++ callers pass
// properties/summoner/spellId/vehId null/0 (Battleground.cpp:1455
// MANUAL_DESPAWN, gunship battle CORPSE_TIMED/TIMED), so the mask
// classes, summoner phase/faction and vehId legs stay out until a
// caller needs them. Unknown entries and a transport with no map
// (FindMap null) return nil. No live caller yet.
func (s *Server) summonTransportPassenger(ctx context.Context, transport *continentTransport, entry uint32, offsetX, offsetY, offsetZ, offsetO float32, summonType uint8, durationMs uint32) *creatureMotion {
	if s == nil || transport == nil || entry == 0 || transport.Spawn.Map == 0 || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	// Callers pass the C++ TempSummonType (1-8); the stored type and
	// the timed-family legs below use the funnel's 0-based scheme.
	if summonType >= 1 && summonType <= 8 {
		summonType--
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var faction int64
	if err := s.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COALESCE(faction, 0) FROM creature_template WHERE entry = ?", entry).Scan(&faction); err != nil {
		return nil
	}
	var walkSpeed, runSpeed float64 = 1.0, 1.14286
	_ = s.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COALESCE(speed_walk, 1), COALESCE(speed_run, 1) FROM creature_template WHERE entry = ?",
		entry).Scan(&walkSpeed, &runSpeed)
	stats := s.loadCreatureStats(ctx, entry)
	worldX, worldY, worldZ, worldO := CalculatePassengerPosition(transport.Spawn.X, transport.Spawn.Y, transport.Spawn.Z, transport.Spawn.Orientation, offsetX, offsetY, offsetZ, offsetO)
	spawn := creatureSpawn{
		GUID:          s.nextDynamicCreatureLowGUID(),
		Entry:         entry,
		Map:           transport.Spawn.Map,
		InstanceID:    transport.InstanceID,
		X:             worldX,
		Y:             worldY,
		Z:             worldZ,
		Orientation:   worldO,
		Model:         stats.Model,
		Faction:       uint32(faction),
		NPCFlags:      stats.NPCFlags,
		UnitFlags:     stats.UnitFlags,
		Level:         stats.Level,
		Health:        stats.Health,
		MaxHealth:     stats.MaxHealth,
		Scale:         stats.Scale,
		Mana:          stats.Mana,
		FlagsExtra:    stats.FlagsExtra,
		TypeFlags:     stats.TypeFlags,
		TransportGUID: transportGUID(transport.Spawn.GUID),
		TransportX:    offsetX,
		TransportY:    offsetY,
		TransportZ:    offsetZ,
		TransportO:    offsetO,
		WalkSpeed:     float32(walkSpeed),
		RunSpeed:      float32(runSpeed),
		PhaseMask:     1,
	}
	s.transportMu.Lock()
	transport.StaticCreatures = append(transport.StaticCreatures, spawn)
	s.transportMu.Unlock()
	s.relocateTransportCreatureMotions(ctx, []creatureSpawn{spawn})
	s.motionMu.Lock()
	motion := s.motionMapLocked(spawn.Map, spawn.InstanceID)[creatureWorldGUID(spawn.GUID, spawn.Entry)]
	if motion != nil {
		motion.IsTempSummon = true
		motion.TempSummonType = summonType
		// InitStats lifetime (TemporarySummon.cpp:168-183), as in
		// summonTempCreature: timed family arms at spawn (zero
		// duration expires on the first tick), CORPSE_TIMED
		// carries the duration for the death leg.
		if durationMs > 0 || summonType <= 3 {
			motion.TempSummonLifetime = time.Duration(durationMs) * time.Millisecond
			if summonType <= 3 {
				motion.TempSummonExpiresAt = time.Now().Add(motion.TempSummonLifetime)
			}
		}
	}
	s.motionMu.Unlock()
	if motion == nil {
		// Create/AddToMap failure arm (:455-459,496-500): C++
		// deletes the summon and inserts nothing — roll the row
		// back out of StaticCreatures.
		s.transportMu.Lock()
		for i := range transport.StaticCreatures {
			if transport.StaticCreatures[i].GUID == spawn.GUID {
				transport.StaticCreatures = append(transport.StaticCreatures[:i], transport.StaticCreatures[i+1:]...)
				break
			}
		}
		s.transportMu.Unlock()
		return nil
	}
	return motion
}

// expireTransportSummons unsummons timed-family transport
// passengers whose lifetime elapsed (TempSummon::Update expiry):
// the row leaves StaticCreatures and the motion despawns. Runs
// from updateContinentTransports after transportMu is released.
func (s *Server) expireTransportSummons(now time.Time) {
	type expired struct {
		transport *continentTransport
		spawn     creatureSpawn
	}
	var due []expired
	s.transportMu.Lock()
	for _, transport := range s.transports {
		if transport == nil {
			continue
		}
		for _, spawn := range transport.StaticCreatures {
			if spawn.GUID >= 2000000 {
				due = append(due, expired{transport, spawn})
			}
		}
	}
	s.transportMu.Unlock()
	for _, e := range due {
		s.motionMu.Lock()
		motion := s.motionMapLocked(e.spawn.Map, e.transport.InstanceID)[creatureWorldGUID(e.spawn.GUID, e.spawn.Entry)]
		elapsed := motion != nil && motion.IsTempSummon && motion.TempSummonType <= 3 && !motion.TempSummonExpiresAt.IsZero() && !now.Before(motion.TempSummonExpiresAt)
		s.motionMu.Unlock()
		if !elapsed {
			continue
		}
		s.transportMu.Lock()
		for i := range e.transport.StaticCreatures {
			if e.transport.StaticCreatures[i].GUID == e.spawn.GUID {
				e.transport.StaticCreatures = append(e.transport.StaticCreatures[:i], e.transport.StaticCreatures[i+1:]...)
				break
			}
		}
		s.transportMu.Unlock()
		s.despawnCreatureMotion(context.Background(), e.spawn.Map, e.transport.InstanceID, creatureWorldGUID(e.spawn.GUID, e.spawn.Entry))
	}
}

// removeInstanceTransports is the Transport::CleanupsBeforeDelete
// twin (:109-119) for instance transports whose instance is gone:
// static passenger motions unload, player transport stamps drain
// (RemovePassenger, with the fall reset), and the transport leaves
// s.transports so a recycled instance id creates fresh instead of
// resurrecting stale progress. Continent transports live to
// shutdown in C++ too and are untouched.
func (s *Server) removeInstanceTransports(instanceID uint32) {
	if s == nil || instanceID == 0 {
		return
	}
	var removed []*continentTransport
	s.transportMu.Lock()
	for guid, transport := range s.transports {
		if transport != nil && transport.InstanceID == instanceID {
			removed = append(removed, transport)
			delete(s.transports, guid)
		}
	}
	s.transportMu.Unlock()
	for _, transport := range removed {
		s.unloadTransportCreatureMotions(transport.Spawn.Map, transportGUID(transport.Spawn.GUID), transport.passengerCreatures())
	}
	if len(removed) == 0 {
		return
	}
	// RemoveFromMap<Transport> (Map.cpp:1055-1065): every player on
	// the map except the transport's own passengers gets the
	// out-of-range block; passengers are excluded (their detach
	// below owns their client state).
	for _, transport := range removed {
		rawGUID := transportGUID(transport.Spawn.GUID)
		updates := protocol.NewUpdateData()
		updates.AddOutOfRangeGUID(rawGUID)
		packet, err := updates.BuildPacket(s.compressionLevel())
		if err != nil || packet == nil {
			continue
		}
		s.sessionsMu.RLock()
		for sess := range s.sessions {
			if sess == nil || !sess.authed || !sess.worldReady.Load() || sess.player == nil ||
				sess.player.Map != transport.Spawn.Map || sess.player.InstanceID != instanceID ||
				sess.player.TransportGUID == rawGUID {
				continue
			}
			_ = sess.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
		s.sessionsMu.RUnlock()
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for sess := range s.sessions {
		if sess == nil || sess.player == nil || sess.player.TransportGUID == 0 {
			continue
		}
		for _, transport := range removed {
			if sess.player.TransportGUID == transportGUID(transport.Spawn.GUID) {
				sess.player.TransportGUID = 0
				sess.player.TransportX, sess.player.TransportY, sess.player.TransportZ, sess.player.TransportO = 0, 0, 0, 0
				sess.player.TransportSeat = -1
				sess.lastFallZ, sess.lastFallTime = sess.player.Z, 0
			}
		}
	}
}

func (t *continentTransport) passengerObjects() []gameObjectSpawn {
	if t == nil {
		return nil
	}
	result := make([]gameObjectSpawn, 0, len(t.StaticObjects))
	for _, local := range t.StaticObjects {
		spawn := local
		spawn.TransportGUID = transportGUID(t.Spawn.GUID)
		spawn.TransportX, spawn.TransportY, spawn.TransportZ, spawn.TransportO = local.X, local.Y, local.Z, local.Orientation
		spawn.Map = t.Spawn.Map
		spawn.X, spawn.Y, spawn.Z, spawn.Orientation = CalculatePassengerPosition(t.Spawn.X, t.Spawn.Y, t.Spawn.Z, t.Spawn.Orientation, local.X, local.Y, local.Z, local.Orientation)
		result = append(result, spawn)
	}
	return result
}

func (s *Server) nearbyTransportCreaturePassengers(state playerState, distance float64) []creatureSpawn {
	result := make([]creatureSpawn, 0)
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	for _, transport := range s.transports {
		if transport == nil {
			continue
		}
		for _, passenger := range transport.passengerCreatures() {
			if distance <= 0 || passenger.Map != state.Map || (transport.InstanceID != 0 && transport.InstanceID != state.InstanceID) || math.Hypot(float64(passenger.X-state.X), float64(passenger.Y-state.Y)) > distance {
				continue
			}
			if s.creatureCorpseRemoved(passenger.GUID, state.Map, 0) {
				continue
			}
			result = append(result, passenger)
		}
	}
	return result
}

func (s *Server) nearbyTransportObjectPassengers(state playerState, distance float64) []gameObjectSpawn {
	result := make([]gameObjectSpawn, 0)
	s.transportMu.Lock()
	defer s.transportMu.Unlock()
	for _, transport := range s.transports {
		if transport == nil {
			continue
		}
		for _, passenger := range transport.passengerObjects() {
			if distance <= 0 || passenger.Map != state.Map || (transport.InstanceID != 0 && transport.InstanceID != state.InstanceID) || math.Hypot(float64(passenger.X-state.X), float64(passenger.Y-state.Y)) > distance {
				continue
			}
			result = append(result, passenger)
		}
	}
	return result
}

func (s *Server) broadcastTransportMovement(change continentTransportMovement) {
	if s == nil {
		return
	}
	rawGUID := transportGUID(change.Spawn.GUID)
	// Departing player passengers, collected before the loop mutates
	// anything: the cross-map out-of-range arms below must prune
	// exactly the visiblePlayers marks the same-map fan-out created,
	// and the loop's own iteration order cannot supply the full set.
	var departedPlayerGUIDs []uint64
	if change.OldSpawn.Map != change.Spawn.Map {
		creaturePassengerGUIDs := make(map[uint64]struct{}, len(change.Passengers))
		for _, passenger := range change.Passengers {
			guid := passenger.RawGUID
			if guid == 0 {
				guid = creatureWorldGUID(passenger.GUID, passenger.Entry)
			}
			creaturePassengerGUIDs[guid] = struct{}{}
		}
		departedPlayerGUIDs = s.transportPlayerPassengerGUIDs(rawGUID, change.Spawn.GUID, creaturePassengerGUIDs)
	}
	transport, hasPassengers := s.attachedTransportSnapshot(playerState{TransportGUID: rawGUID})
	if hasPassengers {
		transport.Spawn = change.Spawn
	}
	type passengerTeleport struct {
		session    *session
		x, y, z, o float32
	}
	teleports := make([]passengerTeleport, 0)
	sameMapTeleports := make([]passengerTeleport, 0)
	vehicleCrossTeleports := make([]passengerTeleport, 0)
	pendingVehicleRiders := make([]*session, 0)
	refresh := make([]*session, 0)
	stream := make([]*session, 0)
	vehicleRiders := make([]*session, 0)
	// Same-map vehicle riders on this transport, collected before the
	// loop takes sessionsMu: a steady-state rider's TransportGUID
	// stamp names its vehicle, not the transport, so the direct arm
	// below never matches it and the rider was left at its boarding
	// coords while the transport (and its vehicle) moved on. C++
	// keeps the rider in the transport passenger set
	// (GetTransport survives boarding) and UpdatePassengerPositions
	// skips it for the vehicle's RelocatePassengers
	// (Transport.cpp:724-727); playerTransportGUID recovers that
	// membership through the base chain. The chain lookup takes
	// sessionsMu itself, so it cannot run inside the loop.
	sameMapRiderGUIDs := make(map[uint64]struct{})
	if change.OldSpawn.Map == change.Spawn.Map {
		s.sessionsMu.RLock()
		var riderCandidates []*session
		for sess := range s.sessions {
			if sess != nil && sess.player != nil && sess.player.VehicleGUID != 0 {
				riderCandidates = append(riderCandidates, sess)
			}
		}
		s.sessionsMu.RUnlock()
		for _, sess := range riderCandidates {
			if s.playerTransportGUID(sess.player) == rawGUID {
				sameMapRiderGUIDs[sess.player.GUID] = struct{}{}
			}
		}
	}
	var listeners []*session
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess.authed && sess.worldReady.Load() && sess.player != nil {
			listeners = append(listeners, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range listeners {
		// An instance transport's movement streams only to its own
		// instance; passengers match by TransportGUID above and are
		// unaffected — their InstanceID is the transport's by
		// construction.
		sameInstance := change.InstanceID == 0 || sess.player.InstanceID == change.InstanceID
		if _, isRider := sameMapRiderGUIDs[sess.player.GUID]; isRider && !sess.nearTeleportPending && !sess.farTeleportPending {
			// Vehicle rider on this transport (collected above):
			// defer to the post-loop vehicle relocation, exactly
			// the UpdatePassengerPositions skip; the update block
			// below still runs.
			vehicleRiders = append(vehicleRiders, sess)
		} else if sess.player.TransportGUID == rawGUID && change.OldSpawn.Map == change.Spawn.Map && sess.player.Map == change.Spawn.Map && ((!sess.nearTeleportPending && !sess.farTeleportPending) || (change.Teleported && sess.player.VehicleGUID == 0)) {
			// UpdatePassengerPositions map gate (Transport.cpp:
			// 698-699): a passenger still on another map (missed
			// the cross-map tick) is never coordinate-rewritten
			// here; teleportStrandedTransportPassengers re-drives
			// it. TeleportTransport's same-map arm (:627-642) has
			// no IsBeingTeleported gate, so a pending direct
			// passenger still gets the teleport packet; the
			// silent-relocate arm keeps the pending skip.
			// Transport::UpdatePassengerPositions (Transport.cpp:724-727)
			// skips vehicle riders: the vehicle is relocated as a
			// transport passenger and RelocatePassengers moves its
			// riders from seat offsets. A direct relocation here would
			// place the rider at stale boarding offsets instead of the
			// seat, so riders defer to the post-loop vehicle
			// relocation below; the update block below still runs.
			if sess.player.VehicleGUID != 0 {
				vehicleRiders = append(vehicleRiders, sess)
			} else if change.Teleported {
				// Transport::TeleportTransport, same-map branch
				// (Transport.cpp:625-652): a teleport frame relocates
				// passengers with TeleportTo(..., NOT_LEAVE_TRANSPORT |
				// NOT_LEAVE_COMBAT | NOT_UNSUMMON_PET |
				// TRANSPORT_TELEPORT) — MSG_MOVE_TELEPORT_ACK, not a
				// silent coordinate rewrite. The vehicle-rider skip
				// above is C++'s GetVehicleBase arm (:633-636): riders
				// relocate with the vehicle below. A failed teleport
				// leaves the session un-pending (validity gates return
				// before setting it), so the next tick's direct arm
				// resyncs it; C++ likewise ignores TeleportTo's return
				// here, so there is no detach leg.
				x, y, z, o := CalculatePassengerPosition(change.Spawn.X, change.Spawn.Y, change.Spawn.Z, change.Spawn.Orientation, sess.player.TransportX, sess.player.TransportY, sess.player.TransportZ, sess.player.TransportO)
				sameMapTeleports = append(sameMapTeleports, passengerTeleport{session: sess, x: x, y: y, z: z, o: o})
			} else {
				x, y, z, o := CalculatePassengerPosition(change.Spawn.X, change.Spawn.Y, change.Spawn.Z, change.Spawn.Orientation, sess.player.TransportX, sess.player.TransportY, sess.player.TransportZ, sess.player.TransportO)
				sess.player.X, sess.player.Y, sess.player.Z, sess.player.Orientation = x, y, z, o
				// Transport::UpdatePassengerPositions (Transport.cpp:724-727):
				// teleporting passengers are skipped, and the tick resets the
				// passenger's fall info to the relocated position so a later
				// FALL_LAND measures from here, not from the boarding position.
				sess.lastFallZ, sess.lastFallTime = z, 0
				// PlayerRelocation (Transport.cpp:727) zone/area +
				// duel-bounds legs, mirroring relocatePassengers.
				sess.updateZoneAndArea(context.Background(), false)
				sess.checkDuelBounds()
				dx, dy := float64(x-sess.lastStreamX), float64(y-sess.lastStreamY)
				if dx*dx+dy*dy > 30*30 {
					stream = append(stream, sess)
				}
			}
		} else if sess.player.TransportGUID == rawGUID && change.OldSpawn.Map != change.Spawn.Map {
			x, y, z, o := CalculatePassengerPosition(change.Spawn.X, change.Spawn.Y, change.Spawn.Z, change.Spawn.Orientation, sess.player.TransportX, sess.player.TransportY, sess.player.TransportZ, sess.player.TransportO)
			teleports = append(teleports, passengerTeleport{session: sess, x: x, y: y, z: z, o: o})
			continue
		} else if change.OldSpawn.Map != change.Spawn.Map && sess.player.Map == change.OldSpawn.Map && sess.player.VehicleGUID != 0 && sess.player.TransportGUID == sess.player.VehicleGUID && !sess.nearTeleportPending && !sess.farTeleportPending {
			// Transport::DelayedTeleportTransport (Transport.cpp:650-691)
			// teleports every player in the passenger set across the map
			// change with no vehicle skip: TeleportTo exits the vehicle
			// first (Player.cpp:1703-1704) and NOT_LEAVE_TRANSPORT keeps
			// the rider a transport passenger. A steady-state rider
			// reports the vehicle as its transport (movement.go), so the
			// direct arm above never matches it; without this arm the
			// rider is left on the origin map while its vehicle creature
			// reloads onto the new map. The dest keeps the rider's exact
			// placement relative to the vehicle: the vehicle world
			// position on the origin map comes from the old spawn plus
			// the vehicle's transport-frame offsets, and the rider's
			// offset from it rotates by the vehicle's orientation change
			// onto the new map. A rider whose vehicle is not a reloading
			// transport passenger falls through to the out-of-range arm
			// below, as before.
			matched := false
			for _, passenger := range change.Passengers {
				vehicleGUID := passenger.RawGUID
				if vehicleGUID == 0 {
					vehicleGUID = creatureWorldGUID(passenger.GUID, passenger.Entry)
				}
				if vehicleGUID != sess.player.VehicleGUID {
					continue
				}
				vehOldX, vehOldY, vehOldZ, vehOldO := CalculatePassengerPosition(change.OldSpawn.X, change.OldSpawn.Y, change.OldSpawn.Z, change.OldSpawn.Orientation, passenger.TransportX, passenger.TransportY, passenger.TransportZ, passenger.TransportO)
				dx, dy, dz := sess.player.X-vehOldX, sess.player.Y-vehOldY, sess.player.Z-vehOldZ
				dO := normalizeOrientation(passenger.Orientation - vehOldO)
				cosO, sinO := float32(math.Cos(float64(dO))), float32(math.Sin(float64(dO)))
				x := passenger.X + dx*cosO - dy*sinO
				y := passenger.Y + dx*sinO + dy*cosO
				z := passenger.Z + dz
				o := normalizeOrientation(sess.player.Orientation + dO)
				vehicleCrossTeleports = append(vehicleCrossTeleports, passengerTeleport{session: sess, x: x, y: y, z: z, o: o})
				matched = true
				break
			}
			if matched {
				continue
			}
			// Not a reloading creature vehicle: the rider may be on a
			// player vehicle whose driver crosses on this same broadcast
			// via the direct arm. Map iteration order means the driver's
			// dest may not be collected yet, so resolution runs post-loop
			// below; the out-of-range arm is skipped here and re-applied
			// post-loop only if the driver does not resolve.
			pendingVehicleRiders = append(pendingVehicleRiders, sess)
			continue
		}
		if change.OldSpawn.Map != change.Spawn.Map && sameInstance && sess.player.Map == change.OldSpawn.Map {
			updates := protocol.NewUpdateData()
			updates.AddOutOfRangeGUID(rawGUID)
			for _, guid := range sess.clearTransportPassengerVisibility(rawGUID) {
				updates.AddOutOfRangeGUID(guid)
			}
			for _, guid := range sess.pruneVisibleTransportPlayers(departedPlayerGUIDs) {
				updates.AddOutOfRangeGUID(guid)
			}
			if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil {
				_ = sess.write(packet.Opcode, packet.Payload.Bytes(), true)
			}
			continue
		}
		if sess.player.Map != change.Spawn.Map || !sameInstance {
			continue
		}
		updates := protocol.NewUpdateData()
		if change.OldSpawn.Map == change.Spawn.Map {
			updates.AddUpdateBlock(buildGameObjectMovementUpdate(change.Spawn))
		} else {
			updates.AddUpdateBlock(buildTransportGameObjectUpdate(change.Spawn, protocol.UpdateCreateObject))
		}
		if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil {
			_ = sess.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
		if hasPassengers {
			refresh = append(refresh, sess)
		}
	}
	// Pending player-vehicle riders (arm above): resolve each against its
	// driver's direct-arm dest, which is collected by now while the
	// driver's old position is still intact (the teleports below have not
	// run). The dest keeps the rider's exact placement relative to the
	// driver, rotated by the driver's orientation change, exactly as the
	// creature-vehicle arm does. A rider whose driver is not a player
	// vehicle crossing on this broadcast keeps the out-of-range treatment
	// the loop skipped, unchanged from before.
	for _, sess := range pendingVehicleRiders {
		if sess == nil || sess.player == nil || sess.player.Map != change.OldSpawn.Map || sess.nearTeleportPending || sess.farTeleportPending {
			continue
		}
		driver := s.findSessionByGUID(sess.player.VehicleGUID)
		if driver == nil || driver.player == nil {
			continue
		}
		kit := s.getVehicleKit(driver.player.Map, driver.player.InstanceID, sess.player.VehicleGUID)
		if kit == nil || !kit.IsPlayer {
			continue
		}
		var dest *passengerTeleport
		for i := range teleports {
			if teleports[i].session == driver {
				dest = &teleports[i]
				break
			}
		}
		if dest == nil {
			continue
		}
		dx, dy, dz := sess.player.X-driver.player.X, sess.player.Y-driver.player.Y, sess.player.Z-driver.player.Z
		dO := normalizeOrientation(dest.o - driver.player.Orientation)
		cosO, sinO := float32(math.Cos(float64(dO))), float32(math.Sin(float64(dO)))
		x := dest.x + dx*cosO - dy*sinO
		y := dest.y + dx*sinO + dy*cosO
		z := dest.z + dz
		o := normalizeOrientation(sess.player.Orientation + dO)
		vehicleCrossTeleports = append(vehicleCrossTeleports, passengerTeleport{session: sess, x: x, y: y, z: z, o: o})
	}
	for _, sess := range pendingVehicleRiders {
		if sess == nil || sess.player == nil {
			continue
		}
		resolved := false
		for _, passenger := range vehicleCrossTeleports {
			if passenger.session == sess {
				resolved = true
				break
			}
		}
		if resolved {
			continue
		}
		updates := protocol.NewUpdateData()
		updates.AddOutOfRangeGUID(rawGUID)
		for _, guid := range sess.clearTransportPassengerVisibility(rawGUID) {
			updates.AddOutOfRangeGUID(guid)
		}
		for _, guid := range sess.pruneVisibleTransportPlayers(departedPlayerGUIDs) {
			updates.AddOutOfRangeGUID(guid)
		}
		if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil {
			_ = sess.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
	}
	failedDirect := make(map[uint64]struct{})
	for _, passenger := range teleports {
		if passenger.session == nil || passenger.session.player == nil {
			continue
		}
		passenger.session.resetTransportPassengerVisibility()
		if !passenger.session.teleportToStayOnTransport(change.Spawn.Map, passenger.x, passenger.y, passenger.z, passenger.o, true, false, false) {
			failedDirect[passenger.session.playerGUID] = struct{}{}
			// DelayedTeleportTransport (Transport.cpp:676) removes a
			// passenger whose TeleportTo fails; without this the
			// session keeps a TransportGUID pointing at a transport
			// now on another map, and no later tick re-teleports
			// it (the cross-map arm only fires on a map change).
			// Same detach shape as the vehicle-cross arm below.
			passenger.session.player.TransportGUID = 0
			passenger.session.player.TransportX, passenger.session.player.TransportY, passenger.session.player.TransportZ, passenger.session.player.TransportO = 0, 0, 0, 0
			passenger.session.player.TransportSeat = -1 // TransportInfo::Reset (MovementInfo.h:40)
			passenger.session.lastFallZ, passenger.session.lastFallTime = passenger.session.player.Z, 0
		}
	}
	// Same-map teleport-frame passengers (arm above): the near branch
	// of teleportToOptions sends MSG_MOVE_TELEPORT_ACK and the client's
	// ack applies the destination, as in C++ (Player.cpp:1763-1764).
	for _, passenger := range sameMapTeleports {
		if passenger.session == nil || passenger.session.player == nil {
			continue
		}
		passenger.session.teleportToStayOnTransport(change.Spawn.Map, passenger.x, passenger.y, passenger.z, passenger.o, true, true, true)
	}
	// Cross-map steady-state vehicle riders (arm above): teleportToOptions
	// exits the vehicle (Player.cpp:1703-1704) and, with stayOnTransport,
	// keeps the stored attachment — but the rider's stored attachment is
	// the vehicle, not the transport, so it is rewritten to the transport
	// GUID with transport-frame offsets first: otherwise the far branch
	// sends TRANSFER_PENDING without the transport and the ack cannot
	// re-attach (buildAttachedTransportUpdate resolves TransportGUID
	// against the transport spawns), and the rider's stale vehicle seat
	// would leak into the new map's movement packet. The seat becomes -1,
	// the standing-passenger value (movement-packet boarding). A failed teleport
	// detaches the rider, mirroring DelayedTeleportTransport's
	// RemovePassenger on a failed TeleportTo (Transport.cpp:676).
	for _, passenger := range vehicleCrossTeleports {
		if passenger.session == nil || passenger.session.player == nil {
			continue
		}
		if _, driverFailed := failedDirect[passenger.session.player.VehicleGUID]; driverFailed {
			// The rider's driver was a direct-arm passenger whose
			// teleport failed and detached above; the rider was
			// pre-resolved against that driver's dest, so teleporting
			// it would strand it alone on the new map while its
			// driver stays on the origin map. It keeps the
			// out-of-range treatment the pending arm deferred.
			updates := protocol.NewUpdateData()
			updates.AddOutOfRangeGUID(rawGUID)
			for _, guid := range passenger.session.clearTransportPassengerVisibility(rawGUID) {
				updates.AddOutOfRangeGUID(guid)
			}
			for _, guid := range passenger.session.pruneVisibleTransportPlayers(departedPlayerGUIDs) {
				updates.AddOutOfRangeGUID(guid)
			}
			if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil {
				_ = passenger.session.write(packet.Opcode, packet.Payload.Bytes(), true)
			}
			continue
		}
		passenger.session.resetTransportPassengerVisibility()
		passenger.session.player.TransportGUID = rawGUID
		passenger.session.player.TransportX, passenger.session.player.TransportY, passenger.session.player.TransportZ, passenger.session.player.TransportO = CalculatePassengerOffset(change.Spawn.X, change.Spawn.Y, change.Spawn.Z, change.Spawn.Orientation, passenger.x, passenger.y, passenger.z, passenger.o)
		passenger.session.player.TransportSeat = -1
		if !passenger.session.teleportToStayOnTransport(change.Spawn.Map, passenger.x, passenger.y, passenger.z, passenger.o, true, false, false) {
			passenger.session.player.TransportGUID = 0
			passenger.session.player.TransportX, passenger.session.player.TransportY, passenger.session.player.TransportZ, passenger.session.player.TransportO = 0, 0, 0, 0
			passenger.session.player.TransportSeat = -1 // TransportInfo::Reset (MovementInfo.h:40)
			passenger.session.lastFallZ, passenger.session.lastFallTime = passenger.session.player.Z, 0
		}
	}
	// Deferred vehicle riders (same-map arm above): relocate through the
	// vehicle from its fresh world position plus seat offsets, as
	// Vehicle::RelocatePassengers does after the transport relocates the
	// vehicle passenger. Creature vehicles resolve via their motion
	// (relocated earlier in updateContinentTransports); player vehicles
	// resolve via the driver session. If neither resolves, fall back to
	// the direct transport-offset relocation, never strand the rider.
	for _, sess := range vehicleRiders {
		if sess == nil || sess.player == nil || sess.player.VehicleGUID == 0 || s.playerTransportGUID(sess.player) != rawGUID || sess.nearTeleportPending || sess.farTeleportPending {
			continue
		}
		relocated := false
		if motion := s.findCreatureMotion(sess.player.Map, sess.player.InstanceID, sess.player.VehicleGUID); motion != nil {
			// Transport-riding bases skip the creature sync, so this arm
			// is their only kit-position sync (movement.go walking arm
			// twin): the kit tracks the motion, not its creation coords.
			if kit := s.getVehicleKit(sess.player.Map, sess.player.InstanceID, sess.player.VehicleGUID); kit != nil {
				kit.setPosition(motion.X, motion.Y, motion.Z, motion.Orientation)
			}
			s.relocatePassengers(sess.player.Map, sess.player.InstanceID, sess.player.VehicleGUID, motion.X, motion.Y, motion.Z, motion.Orientation)
			relocated = true
		} else if driver := s.findSessionByGUID(sess.player.VehicleGUID); driver != nil && driver.player != nil && s.getVehicleKit(sess.player.Map, sess.player.InstanceID, sess.player.VehicleGUID) != nil {
			if kit := s.getVehicleKit(sess.player.Map, sess.player.InstanceID, sess.player.VehicleGUID); kit != nil {
				kit.setPosition(driver.player.X, driver.player.Y, driver.player.Z, driver.player.Orientation)
			}
			s.relocatePassengers(sess.player.Map, sess.player.InstanceID, sess.player.VehicleGUID, driver.player.X, driver.player.Y, driver.player.Z, driver.player.Orientation)
			relocated = true
		}
		if !relocated {
			x, y, z, o := CalculatePassengerPosition(change.Spawn.X, change.Spawn.Y, change.Spawn.Z, change.Spawn.Orientation, sess.player.TransportX, sess.player.TransportY, sess.player.TransportZ, sess.player.TransportO)
			sess.player.X, sess.player.Y, sess.player.Z, sess.player.Orientation = x, y, z, o
			sess.lastFallZ, sess.lastFallTime = z, 0
		}
		dx, dy := float64(sess.player.X-sess.lastStreamX), float64(sess.player.Y-sess.lastStreamY)
		if dx*dx+dy*dy > 30*30 {
			sess.streamNearbyObjects(context.Background())
		}
	}
	for _, sess := range refresh {
		s.updateTransportPassengerVisibility(context.Background(), sess, transport)
	}
	for _, sess := range stream {
		sess.streamNearbyObjects(context.Background())
	}
}

// teleportStrandedTransportPassengers is the DelayedTeleportTransport
// latch (Transport.cpp:650-690, _delayedTeleport): the cross-map arm
// in broadcastTransportMovement fires only on the map-change tick and
// only for worldReady, non-pending sessions, so a passenger who was
// logging in or mid-teleport that tick was never re-driven and (with
// the UpdatePassengerPositions map gate) would strand on the origin
// map with a live transport stamp. C++ processes the whole passenger
// set when the latch runs regardless of per-passenger state; this
// sweep re-drives any direct passenger whose transport now sails
// another map, every tick, until it lands or detaches. Far-pending
// sessions are left alone (their ack completes the crossing or the
// next sweep catches them); a failed TeleportTo detaches with the
// RemovePassenger fall reset (Transport.cpp:677-678,294).
func (s *Server) teleportStrandedTransportPassengers() {
	if s == nil {
		return
	}
	type stranded struct {
		sess  *session
		spawn gameObjectSpawn
	}
	var list []stranded
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess == nil || !sess.authed || !sess.worldReady.Load() || sess.player == nil || sess.farTeleportPending {
			continue
		}
		if sess.player.TransportGUID == 0 || sess.player.TransportGUID == sess.player.VehicleGUID {
			continue
		}
		spawn, ok := s.transportSpawnForGUID(sess.player.TransportGUID)
		if !ok || spawn.Map == sess.player.Map {
			continue
		}
		list = append(list, stranded{sess, spawn})
	}
	s.sessionsMu.RUnlock()
	for _, item := range list {
		sess, spawn := item.sess, item.spawn
		if sess.player == nil || sess.player.Map == spawn.Map || sess.farTeleportPending {
			continue
		}
		x, y, z, o := CalculatePassengerPosition(spawn.X, spawn.Y, spawn.Z, spawn.Orientation, sess.player.TransportX, sess.player.TransportY, sess.player.TransportZ, sess.player.TransportO)
		sess.resetTransportPassengerVisibility()
		if !sess.teleportToStayOnTransport(spawn.Map, x, y, z, o, true, false, false) {
			sess.player.TransportGUID = 0
			sess.player.TransportX, sess.player.TransportY, sess.player.TransportZ, sess.player.TransportO = 0, 0, 0, 0
			sess.player.TransportSeat = -1
			sess.lastFallZ, sess.lastFallTime = sess.player.Z, 0
		}
	}
}
