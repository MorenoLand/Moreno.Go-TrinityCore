package world

import (
	"context"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// VehicleSeatAddon represents orientation and exit position offsets from vehicle_seat_addon table.
// Reference: TrinityCore VehicleDefines.h:76-89.
type VehicleSeatAddon struct {
	SeatEntry             uint32
	SeatOrientationOffset float32
	ExitParamX            float32
	ExitParamY            float32
	ExitParamZ            float32
	ExitParamO            float32
	ExitParameter         uint8 // 0=None, 1=Offset, 2=Dest
}

// vehicleAccessorySummon translates a vehicle accessory row's DB
// summontype/summontimer pair into the summon funnel's 0-based scheme:
// the DB value is the C++ TempSummonType enum verbatim (ObjectMgr.cpp:
// 3556,3611; Vehicle.cpp:400 casts it straight through), so 1-8 shift
// down by one and an out-of-range value (0 or >8) takes the C++
// TempSummon::Update default arm (TemporarySummon.cpp:174-177) as a
// zero-timer timed despawn at spawn, the summon-group row precedent.
func vehicleAccessorySummon(acc VehicleAccessory) (uint8, uint32) {
	if acc.SummonType >= 1 && acc.SummonType <= 8 {
		return acc.SummonType - 1, acc.SummonTime
	}
	return uint8(tempSummonTimedDespawn), 0
}

// VehicleAccessory represents an NPC mounted to a vehicle seat.
// Reference: TrinityCore VehicleDefines.h:105-114.
type VehicleAccessory struct {
	AccessoryEntry uint32
	SeatID         int8
	IsMinion       bool
	SummonType     uint8
	SummonTime     uint32
}

// PassengerInfo stores passenger data in a vehicle seat.
// Reference: TrinityCore VehicleDefines.h:64-74.
type PassengerInfo struct {
	GUID           uint64
	IsUnselectable bool
}

// Reset clears passenger information from the seat.
func (p *PassengerInfo) Reset() {
	p.GUID = 0
	p.IsUnselectable = false
}

// VehicleSeat represents a single seat on a vehicle kit.
// Reference: TrinityCore VehicleDefines.h:91-103.
type VehicleSeat struct {
	SeatInfo  *wotlk.VehicleSeatEntry
	SeatAddon *VehicleSeatAddon
	Passenger PassengerInfo
}

// IsEmpty returns true if no passenger is currently occupying the seat.
func (s *VehicleSeat) IsEmpty() bool {
	return s.Passenger.GUID == 0
}

// VehicleKit manages seats, passengers, and accessories for a vehicle unit.
// Reference: TrinityCore Vehicle.h / Vehicle.cpp.
type VehicleKit struct {
	mu            sync.RWMutex
	VehicleGUID   uint64
	VehicleID     uint32
	CreatureEntry uint32
	IsPlayer      bool
	VehicleInfo   *wotlk.VehicleEntry
	// BaseMovementFlags2 is the Vehicle::InitMovementInfoForBase
	// (Vehicle.cpp:617-631) twin: the Vehicle.dbc Flags mapped onto
	// MovementFlags2 at kit creation (the Vehicle ctor calls
	// InitMovementInfoForBase, Vehicle.cpp:57). Set once in
	// createVehicleKit; read by the base's movement-info consumers
	// (player create block, creature teleport twin). Set from the DBC
	// flags in hand at creation, like the VehicleInfo rows above, so
	// readers take no extra lock.
	// RESIDUAL (persistence): C++ ORs these bits into the base's
	// m_movementInfo.flags2 (InitMovementInfoForBase, Vehicle.cpp:617-631)
	// and RemoveVehicleKit never clears them, so they outlive the kit on
	// the unit. Go stores them on the kit only, so they die with it; the
	// base motion/session movement-info fields that would persist them
	// live outside vehicle.go.
	BaseMovementFlags2   uint16
	Seats                map[int8]*VehicleSeat
	UsableSeatNum        uint32
	Accessories          []VehicleAccessory
	InstalledAccessories []uint64
	AccessoriesInstalled bool // install latch: the spawn InstallAllAccessories attempt runs once per kit; the evade Reset(true) reinstall bypasses it (resetVehicleKitOnReachHome, minion rows only)
	InstallEventFired    bool // install latch: VEHICLE_EVENT_ON_INSTALL fired once per kit, on the first passenger sync (Creature::AddToWorld Install twin)
	// uninstalling is Vehicle::Uninstall's STATUS_UNINSTALLING
	// (Vehicle.cpp:108-118): set when the kit leaves the server maps,
	// before the passenger exit sweep runs. C++ is single-threaded,
	// so the status checks in AddPassenger (:428-429) and
	// InstallAccessory (:388-389) are the only guard; Go's map delete
	// alone leaves a stale kit pointer boardable after the sweep
	// snapshotted its seats. Guarded by mu.
	uninstalling         bool
	LastShootPos         [3]float32
	X, Y, Z, Orientation float32
	// movementInfo is the driven vehicle's m_movementInfo
	// (MovementHandler.cpp:389, MiscHandler.cpp:1398): the acked flags /
	// time / wholesale packet of the vehicle mover, kept off the driver's
	// session store so player-scoped readers keep the frozen pre-boarding
	// flags. Guarded by mu.
	movementInfo    movementInfo
	movementInfoSet bool
}

// setPosition records the vehicle base's canonical world position.
// Reference: Unit::UpdatePosition (Unit.cpp:13395-13424) — the driven
// vehicle is the mover, so its packets drive the base's position.
func (v *VehicleKit) setPosition(x, y, z, o float32) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.X, v.Y, v.Z, v.Orientation = x, y, z, o
}

// setMovementInfo stores a wholesale movement packet on the vehicle kit
// (MovementHandler.cpp:389: mover->m_movementInfo = movementInfo).
func (v *VehicleKit) setMovementInfo(info movementInfo) {
	if v == nil {
		return
	}
	if info.Transport != nil {
		transport := *info.Transport
		info.Transport = &transport
	}
	v.mu.Lock()
	v.movementInfo, v.movementInfoSet = info, true
	v.mu.Unlock()
}

// movementInfoSnapshot returns the kit's stored movement info, if any.
// Read by exitVehicle for the Vehicle::RemovePassenger transport arm
// (Vehicle.cpp:525-528).
func (v *VehicleKit) movementInfoSnapshot() (movementInfo, bool) {
	if v == nil {
		return movementInfo{}, false
	}
	v.mu.RLock()
	info, exists := v.movementInfo, v.movementInfoSet
	v.mu.RUnlock()
	if info.Transport != nil {
		transport := *info.Transport
		info.Transport = &transport
	}
	return info, exists
}

// setMovementFlags replaces only the flags of the stored movement info
// (MiscHandler.cpp:1398 copies flags, not the whole packet).
func (v *VehicleKit) setMovementFlags(flags uint32) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.movementInfo.Flags = flags
	v.movementInfoSet = true
	v.mu.Unlock()
}

// addMovementInfoTime advances the stored movement time
// (MovementHandler.cpp:651: mover->m_movementInfo.time += timeSkipped).
func (v *VehicleKit) addMovementInfoTime(delta uint32) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.movementInfo.Time += delta
	v.movementInfoSet = true
	v.mu.Unlock()
}

type vehicleKitKey struct {
	MapID, InstanceID uint32
	GUID              uint64
}

// HasEmptySeat checks if the specified seat exists and is vacant.
// Reference: Vehicle::HasEmptySeat (Vehicle.cpp:275-281).
func (v *VehicleKit) HasEmptySeat(seatID int8) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	seat, ok := v.Seats[seatID]
	if !ok {
		return false
	}
	return seat.IsEmpty()
}

// GetPassenger returns the GUID of the passenger on the specified seat, or 0 if vacant.
// Reference: Vehicle::GetPassenger (Vehicle.cpp:296-303).
func (v *VehicleKit) GetPassenger(seatID int8) uint64 {
	v.mu.RLock()
	defer v.mu.RUnlock()
	seat, ok := v.Seats[seatID]
	if !ok {
		return 0
	}
	return seat.Passenger.GUID
}

// GetSeatForPassenger locates the seat and metadata for the given passenger GUID.
// Reference: Vehicle::GetSeatForPassenger (Vehicle.cpp:646-653).
// The scan runs in seat-id order, the C++ SeatMap (std::map) order:
// a GUID duplicated across seats by a stale entry resolves to the
// lowest seat, where a Go map range would pick at random.
func (v *VehicleKit) GetSeatForPassenger(passengerGUID uint64) (int8, *wotlk.VehicleSeatEntry, *VehicleSeatAddon) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	ids := make([]int8, 0, len(v.Seats))
	for id := range v.Seats {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if s := v.Seats[id]; s != nil && !s.IsEmpty() && s.Passenger.GUID == passengerGUID {
			return id, s.SeatInfo, s.SeatAddon
		}
	}
	return -1, nil, nil
}

// GetSeatAddonForSeatOfPassenger returns seat addon data for a passenger.
// Reference: Vehicle::GetSeatAddonForSeatOfPassenger (Vehicle.cpp:360-367).
// Seat-id order, as GetSeatForPassenger above.
func (v *VehicleKit) GetSeatAddonForSeatOfPassenger(passengerGUID uint64) *VehicleSeatAddon {
	v.mu.RLock()
	defer v.mu.RUnlock()
	ids := make([]int8, 0, len(v.Seats))
	for id := range v.Seats {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if s := v.Seats[id]; s != nil && !s.IsEmpty() && s.Passenger.GUID == passengerGUID {
			return s.SeatAddon
		}
	}
	return nil
}

// vehiclePassengerLive is the ObjectAccessor::GetUnit half of
// Vehicle::GetPassenger (Vehicle.cpp:296-303): the seat GUID counts
// as a passenger only while the unit is in the base's map/instance.
// A stale seat (passenger left without an exit leg) reads empty to
// C++ callers gating on GetPassenger, where the raw GUID would keep
// the seat occupied forever.
func (s *Server) vehiclePassengerLive(mapID, instanceID uint32, passengerGUID uint64) bool {
	if s == nil || passengerGUID == 0 {
		return false
	}
	if sess := s.findSessionByGUID(passengerGUID); sess != nil && sess.player != nil {
		return sess.player.Map == mapID && sess.player.InstanceID == instanceID
	}
	return s.findCreatureMotion(mapID, instanceID, passengerGUID) != nil
}

// vehicleSeatAddonForPassenger returns the seat addon for a passenger seated on
// the given vehicle base, across every kit registered under the base GUID. A
// passenger seated in a seat with no addon row reads nil, the ExitParamNone
// equivalent. The caller captures this BEFORE RemovePassenger: after removal the
// seat is empty and the lookup finds nothing.
// Reference: Unit::_ExitVehicle (Unit.cpp:13193) + Vehicle::GetSeatAddonForSeatOfPassenger (Vehicle.cpp:360-367).
func (s *Server) vehicleSeatAddonForPassenger(vehicleGUID, passengerGUID uint64) *VehicleSeatAddon {
	if s == nil || vehicleGUID == 0 || passengerGUID == 0 {
		return nil
	}
	for _, loc := range s.findVehicleKits(vehicleGUID) {
		if loc.kit == nil {
			continue
		}
		if _, seatInfo, addon := loc.kit.GetSeatForPassenger(passengerGUID); seatInfo != nil {
			return addon
		}
	}
	return nil
}

// GetAvailableSeatCount returns the number of vacant seats usable by players.
// Reference: Vehicle::GetAvailableSeatCount (Vehicle.cpp:689-698).
func (v *VehicleKit) GetAvailableSeatCount() uint8 {
	v.mu.RLock()
	defer v.mu.RUnlock()
	// Vehicle::GetAvailableSeatCount (Vehicle.cpp:685-700): the
	// !HasPendingEventForSeat conjunct is vacuously true — see the
	// GetNextEmptySeat note; boarding is synchronous in Go.
	count := uint8(0)
	for _, s := range v.Seats {
		if s.IsEmpty() && s.SeatInfo != nil && (s.SeatInfo.CanEnterOrExit() || s.SeatInfo.IsUsableByOverride()) {
			count++
		}
	}
	return count
}

// GetNextEmptySeat finds the next or previous empty seat from currSeatID.
// Reference: Vehicle::GetNextEmptySeat (Vehicle.cpp:319-345).
func (v *VehicleKit) GetNextEmptySeat(currSeatID int8, forward bool) (int8, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if len(v.Seats) == 0 {
		return -1, false
	}
	// Vehicle::GetNextEmptySeat (Vehicle.cpp:319-345) walks the SeatMap
	// (std::map, ascending seat id) from the current seat, wrapping at
	// the ends, and returns end at once when the current seat is absent
	// from the map. The old index-modulo walk assumed dense 0..n-1 keys,
	// so a kit whose Vehicle.dbc row skips a SeatIDs slot (createVehicleKit
	// `continue`s on a 0 id) never reached seats past the gap, and it
	// never returned the start seat itself when empty and enterable.
	// HasPendingEventForSeat (Vehicle.cpp:947) is always false here:
	// C++ tracks it in _pendingJoinEvents, the async VehicleJoinEvent
	// queue AddPassenger feeds (Vehicle.cpp:442-460), but Go boards
	// synchronously — every AddPassenger caller assigns the seat under
	// v.mu at call time, and the debug board's JoinEvent twin
	// (commands_debug.go) only replays the Execute legs inline. With
	// no pending queue the !HasPendingEventForSeat conjuncts at the
	// three C++ call sites (GetNextEmptySeat :325, AddPassenger :450,
	// GetAvailableSeatCount :694) are vacuously true, so the IsEmpty +
	// enterable scans already match C++ exactly.
	keys := make([]int8, 0, len(v.Seats))
	for id := range v.Seats {
		keys = append(keys, id)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	start := -1
	for i, id := range keys {
		if id == currSeatID {
			start = i
			break
		}
	}
	if start < 0 {
		return -1, false
	}
	step := 1
	if !forward {
		step = -1
	}
	cur := start
	for {
		s := v.Seats[keys[cur]]
		if s != nil && s.IsEmpty() && s.SeatInfo != nil && (s.SeatInfo.CanEnterOrExit() || s.SeatInfo.IsUsableByOverride()) {
			return keys[cur], true
		}
		cur = (cur + step + len(keys)) % len(keys)
		if cur == start {
			return -1, false
		}
	}
}

// sortedSeatIDsLocked returns the seat ids in ascending order, the
// C++ SeatMap (std::map) iteration order. Caller holds v.mu.
func (v *VehicleKit) sortedSeatIDsLocked() []int8 {
	ids := make([]int8, 0, len(v.Seats))
	for id := range v.Seats {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// hasSeat reports whether seatID exists on the kit, the
// Seats.find(seatId) != Seats.end() leg of Vehicle::AddPassenger
// (Vehicle.cpp:464-469): a specific-seat board onto a missing seat
// aborts before any passenger exits.
func (v *VehicleKit) hasSeat(seatID int8) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	_, ok := v.Seats[seatID]
	return ok
}

// firstEmptyEnterableSeat is the seatId < 0 scan of
// Vehicle::AddPassenger (Vehicle.cpp:448-460): the lowest empty seat
// that CanEnterOrExit or IsUsableByOverride, resolved BEFORE the
// passenger exits its current seat — the JoinEvent boards the seat
// chosen here even when the exit frees a lower one.
func (v *VehicleKit) firstEmptyEnterableSeat() (int8, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, id := range v.sortedSeatIDsLocked() {
		if s := v.Seats[id]; s != nil && s.IsEmpty() && s.SeatInfo != nil && (s.SeatInfo.CanEnterOrExit() || s.SeatInfo.IsUsableByOverride()) {
			return id, true
		}
	}
	return -1, false
}

// isUninstalling reports whether the kit is being uninstalled
// (Vehicle::Uninstall, Vehicle.cpp:118 sets STATUS_UNINSTALLING
// before RemoveAllPassengers). A board racing the removal reads it
// through AddPassenger / the install sites below.
func (v *VehicleKit) isUninstalling() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.uninstalling
}

// AddPassenger attempts to board a passenger onto the vehicle at seatID (-1 for first available).
// Reference: Vehicle::AddPassenger (Vehicle.cpp:426-484).
func (v *VehicleKit) AddPassenger(passengerGUID uint64, seatID int8, wasUnselectable bool) (assignedSeat int8, seatInfo *wotlk.VehicleSeatEntry, ok bool) {
	if passengerGUID == 0 {
		return -1, nil, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	// Vehicle::AddPassenger (Vehicle.cpp:428-434): no boarding while
	// the vehicle is uninstalling — the status check runs before the
	// already-seated scan, as in C++. A same-seat re-entry on a kit
	// mid-removal fails here instead of re-running the JoinEvent legs
	// on a detached kit; the exit sweep ejects the passenger.
	if v.uninstalling {
		return -1, nil, false
	}

	// If already in vehicle, return current seat. Seat-id order, the
	// C++ SeatMap order: a GUID duplicated across seats by a stale
	// entry resolves to the lowest seat, where a Go map range would
	// pick at random (the GetSeatForPassenger rule above). Callers
	// that ride Vehicle::AddPassenger directly must exit a seated
	// passenger first (VehicleJoinEvent::Execute, Vehicle.cpp:813-815);
	// this return is the same-seat no-op backstop
	// (Unit::_EnterVehicle, Unit.cpp:13095-13096), not a re-board.
	for _, id := range v.sortedSeatIDsLocked() {
		if s := v.Seats[id]; s != nil && s.Passenger.GUID == passengerGUID {
			return id, s.SeatInfo, true
		}
	}

	if seatID < 0 {
		// Vehicle::AddPassenger (Vehicle.cpp:453-460) scans the SeatMap in
		// key order for the first empty enterable seat; the old 0..len-1
		// scan missed seats past a skipped SeatIDs slot, same gap as
		// GetNextEmptySeat above.
		keys := make([]int8, 0, len(v.Seats))
		for id := range v.Seats {
			keys = append(keys, id)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		for _, id := range keys {
			s := v.Seats[id]
			if s != nil && s.IsEmpty() && s.SeatInfo != nil && (s.SeatInfo.CanEnterOrExit() || s.SeatInfo.IsUsableByOverride()) {
				seatID = id
				break
			}
		}
		if seatID < 0 {
			return -1, nil, false
		}
	}

	seat, exists := v.Seats[seatID]
	if !exists || !seat.IsEmpty() {
		return -1, nil, false
	}

	// Vehicle::RemovePassenger (Vehicle.cpp:928-930): the exit leg needs to
	// know whether the passenger carried UNIT_FLAG_NOT_SELECTABLE before
	// boarding, so the pre-boarding state is recorded here.
	seat.Passenger = PassengerInfo{GUID: passengerGUID, IsUnselectable: wasUnselectable}
	if seat.SeatInfo != nil && seat.SeatInfo.CanEnterOrExit() && v.UsableSeatNum > 0 {
		v.UsableSeatNum--
	}
	return seatID, seat.SeatInfo, true
}

// RemovePassenger removes the passenger from the vehicle kit.
// Reference: Vehicle::RemovePassenger (Vehicle.cpp:498-543).
func (v *VehicleKit) RemovePassenger(passengerGUID uint64) (seatID int8, seatInfo *wotlk.VehicleSeatEntry, wasUnselectable bool, ok bool) {
	// GUID 0 is every empty seat's Passenger.Guid: without the guard
	// a zero removal matched the first empty seat and incremented
	// UsableSeatNum for a passenger who never boarded. C++
	// GetSeatIteratorForPassenger (Vehicle.cpp:668-676) matches on a
	// live unit's GUID, never 0.
	if passengerGUID == 0 {
		return -1, nil, false, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, id := range v.sortedSeatIDsLocked() {
		s := v.Seats[id]
		if s != nil && s.Passenger.GUID == passengerGUID {
			// C++ finds the seat iterator before resetting the passenger;
			// the recorded pre-boarding unselectable state rides back out
			// so the exit leg can restore it exactly (Vehicle.cpp:928-930).
			wasUnselectable = s.Passenger.IsUnselectable
			s.Passenger.Reset()
			if s.SeatInfo != nil && s.SeatInfo.CanEnterOrExit() {
				v.UsableSeatNum++
			}
			return id, s.SeatInfo, wasUnselectable, true
		}
	}
	return -1, nil, false, false
}

// SwitchSeat moves a passenger to newSeatID, validating CanSwitchFromSeat.
// Reference: VehicleHandler.cpp:64-123.
func (v *VehicleKit) SwitchSeat(passengerGUID uint64, newSeatID int8) (assignedSeat int8, seatInfo *wotlk.VehicleSeatEntry, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	currSeatID := int8(-1)
	var currSeat *VehicleSeat
	for id, s := range v.Seats {
		if s.Passenger.GUID == passengerGUID {
			currSeatID = id
			currSeat = s
			break
		}
	}
	if currSeat == nil {
		return -1, nil, false
	}

	if currSeat.SeatInfo != nil && !currSeat.SeatInfo.CanSwitchFromSeat() {
		return currSeatID, currSeat.SeatInfo, false
	}

	destSeat, exists := v.Seats[newSeatID]
	if !exists || !destSeat.IsEmpty() {
		return currSeatID, currSeat.SeatInfo, false
	}

	// Unit::ChangeSeat (Unit.cpp:13133-13170) re-applies the ride aura on
	// the new seat, which runs RemovePassenger + AddPassenger — so the
	// usable-seat count moves when the switch crosses the
	// CanEnterOrExit boundary: leaving a usable seat frees one,
	// taking a usable seat consumes one.
	if currSeat.SeatInfo != nil && destSeat.SeatInfo != nil {
		if currSeat.SeatInfo.CanEnterOrExit() && !destSeat.SeatInfo.CanEnterOrExit() {
			v.UsableSeatNum++
		} else if !currSeat.SeatInfo.CanEnterOrExit() && destSeat.SeatInfo.CanEnterOrExit() {
			if v.UsableSeatNum > 0 {
				v.UsableSeatNum--
			}
		}
	}

	destSeat.Passenger = currSeat.Passenger
	currSeat.Passenger.Reset()

	return newSeatID, destSeat.SeatInfo, true
}

// passengerWasUnselectable returns the pre-boarding UNIT_FLAG_NOT_SELECTABLE
// state AddPassenger recorded for the passenger (Vehicle.cpp:822),
// which Vehicle::RemovePassenger (Vehicle.cpp:512-514) consults when
// deciding whether the flag clears on exit. SwitchSeat carries the
// passenger record — IsUnselectable included — to the new seat, so the
// stored value survives a switch.
func (v *VehicleKit) passengerWasUnselectable(passengerGUID uint64) bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, s := range v.Seats {
		if s.Passenger.GUID == passengerGUID {
			return s.Passenger.IsUnselectable
		}
	}
	return false
}

// IsVehicleInUse returns true if any passenger is currently boarded.
// Reference: Vehicle::IsVehicleInUse (Vehicle.cpp:590-597).
func (v *VehicleKit) IsVehicleInUse() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, s := range v.Seats {
		if !s.IsEmpty() {
			return true
		}
	}
	return false
}

// IsControllable returns true if any seat on the vehicle has CanControl flag.
// Reference: Vehicle::IsControllableVehicle (Vehicle.cpp:599-606).
func (v *VehicleKit) IsControllable() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, s := range v.Seats {
		if s.SeatInfo != nil && s.SeatInfo.CanControl() {
			return true
		}
	}
	return false
}

// CharmerGUID returns the GUID of the vehicle's controlling passenger: the
// occupant of a CAN_CONTROL seat (VehicleJoinEvent::Execute,
// Vehicle.cpp:871-881 grants CHARM_TYPE_VEHICLE on boarding such a seat when
// the base is a creature). This is the Go twin of Unit::GetCharmer for the
// vehicle-mounted duel leg (Unit.cpp:841).
func (v *VehicleKit) CharmerGUID() uint64 {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, seat := range v.Seats {
		if seat.SeatInfo != nil && seat.SeatInfo.CanControl() && seat.Passenger.GUID != 0 {
			return seat.Passenger.GUID
		}
	}
	return 0
}

// CalculatePassengerPosition transforms transport offsets into global coordinates.
// Reference: TransportBase::CalculatePassengerPosition (VehicleDefines.h:134-143).
func CalculatePassengerPosition(transX, transY, transZ, transO float32, inX, inY, inZ, inO float32) (outX, outY, outZ, outO float32) {
	cosO := float32(math.Cos(float64(transO)))
	sinO := float32(math.Sin(float64(transO)))
	outX = transX + inX*cosO - inY*sinO
	outY = transY + inY*cosO + inX*sinO
	outZ = transZ + inZ
	outO = normalizeOrientation(transO + inO)
	return
}

// CalculatePassengerOffset transforms global coordinates into local transport offsets.
// Reference: TransportBase::CalculatePassengerOffset (VehicleDefines.h:145-156).
func CalculatePassengerOffset(transX, transY, transZ, transO float32, globalX, globalY, globalZ, globalO float32) (outX, outY, outZ, outO float32) {
	outO = normalizeOrientation(globalO - transO)
	z := globalZ - transZ
	y := globalY - transY
	x := globalX - transX
	cosO := float32(math.Cos(float64(transO)))
	sinO := float32(math.Sin(float64(transO)))
	tanO := float32(math.Tan(float64(transO)))
	denom := cosO + sinO*tanO
	if math.Abs(float64(denom)) > 1e-6 {
		outY = (y - x*tanO) / denom
		outX = (x + y*tanO) / denom
	} else {
		outX = x*cosO + y*sinO
		outY = y*cosO - x*sinO
	}
	outZ = z
	return
}

// triggerVehicleEvent dispatches an Eluna VEHICLE_EVENT_* hook
// (RegisterVehicleEvent) as (event, vehicle, ...args), mirroring
// Eluna::VehicleHooks (VehicleHooks.cpp) via ScriptMgr::OnInstall /
// OnUninstall / OnAddPassenger / OnRemovePassenger / OnInstallAccessory.
// C++ pushes a Vehicle userdata; Go has no Vehicle object type, so the
// vehicle argument is the base creature object. A nil vehicle object means
// no handler can see the base, so the event does not fire — C++ always
// has a live base. These hooks never cancel: the C++ call sites use
// CallAllFunctions, not the Bool form. Callers fire only for creature
// bases (Vehicle.cpp gates every fire on TYPEID_UNIT); player bases
// never fire.
func (srv *Server) triggerVehicleEvent(event int, vehicle *scripting.Object, args ...any) {
	if srv == nil || vehicle == nil || srv.Features == nil || srv.Features.Scripts == nil {
		return
	}
	if _, err := srv.Features.Scripts.TriggerVehicleEvent(context.Background(), event, append([]any{vehicle}, args...)...); err != nil {
		srv.debug("lua vehicle event failed", "event", event, "error", err)
	}
}

// vehicleBaseMovementFlags2 maps Vehicle.dbc Flags onto the MovementFlags2
// bits Vehicle::InitMovementInfoForBase (Vehicle.cpp:617-631) ORs into the
// base's m_movementInfo.flags2. The mapping is NOT 1:1 — note the cross:
// VEHICLE_FLAG_ALLOW_PITCHING (0x10) sets MOVEMENTFLAG2_ALWAYS_ALLOW_PITCHING
// (0x20), while VEHICLE_FLAG_FULLSPEEDPITCHING (0x20) sets
// MOVEMENTFLAG2_FULL_SPEED_PITCHING (0x10) (VehicleDefines.h:39-43,
// UnitDefines.h:273-278). The wotlk VehicleFlag constants already carry the
// DBC values (engine/data/wotlk/vehicle.go:17-21).
func vehicleBaseMovementFlags2(vehicleFlags uint32) uint16 {
	var flags2 uint16
	if vehicleFlags&wotlk.VehicleFlagNoStrafe != 0 {
		flags2 |= movement2NoStrafe
	}
	if vehicleFlags&wotlk.VehicleFlagNoJumping != 0 {
		flags2 |= movement2NoJumping
	}
	if vehicleFlags&wotlk.VehicleFlagFullSpeedTurning != 0 {
		flags2 |= movement2FullSpeedTurning
	}
	if vehicleFlags&wotlk.VehicleFlagAllowPitching != 0 {
		flags2 |= movement2AlwaysAllowPitching
	}
	if vehicleFlags&wotlk.VehicleFlagFullSpeedPitching != 0 {
		flags2 |= movement2FullSpeedPitching
	}
	return flags2
}

// createVehicleKit initializes a VehicleKit for a given GUID, caching seats and accessories.
// Reference: Unit::CreateVehicleKit (Unit.cpp:12047-12057) & Vehicle::Vehicle (Vehicle.cpp:36-58).
// A missing Vehicle.dbc row (id 0, no DBC store, lookup miss/error) is
// C++'s return false: no kit is registered and nil returns, so callers
// must nil-check. A DBC row whose seats are all absent/unresolvable
// still creates a kit, with zero seats and UsableSeatNum 0, as the
// Vehicle ctor does — there is no fabricated fallback seat set.
func (s *Server) createVehicleKit(mapID, instanceID uint32, vehicleGUID uint64, vehicleID uint32, creatureEntry uint32, isPlayer bool) *VehicleKit {
	if s == nil || vehicleID == 0 || s.Data == nil {
		return nil
	}
	vehEntry, ok, err := s.Data.Vehicle(vehicleID)
	if err != nil || !ok {
		return nil
	}
	s.vehicleMu.Lock()
	defer s.vehicleMu.Unlock()

	key := vehicleKitKey{MapID: mapID, InstanceID: instanceID, GUID: vehicleGUID}

	// A base that already carries a kit keeps it. C++ CreateVehicleKit
	// (Unit.cpp:12053) overwrites m_vehicleKit and leaks the old
	// Vehicle with its passengers still seated in it; Go passengers
	// resolve their base GUID to whatever kit the maps hold, so
	// clobbering here would strand their VehicleGUID stamps on a
	// fresh empty kit (seats vacant, exit legs finding nothing). The
	// guarded call sites (Mount, login restore, debug summon) already
	// skip creation when a kit exists, and the Lua CreateVehicleKit
	// twin removes the old kit first; returning the existing kit
	// extends that twin to the unguarded sites (SetVehicle aura
	// re-apply, fresh-motion materialization over a surviving kit).
	// The scan mirrors getVehicleKit's resolution: same instance on
	// any map, plus the player GUID map.
	if existing := s.instanceVehicleKits[key]; existing != nil {
		return existing
	}
	if existing := s.vehicleKits[vehicleGUID]; existing != nil {
		return existing
	}
	for k, existing := range s.instanceVehicleKits {
		if k.GUID == vehicleGUID && k.InstanceID == instanceID && existing != nil {
			return existing
		}
	}

	kit := &VehicleKit{
		VehicleGUID:   vehicleGUID,
		VehicleID:     vehicleID,
		CreatureEntry: creatureEntry,
		IsPlayer:      isPlayer,
		VehicleInfo:   &vehEntry,
		Seats:         make(map[int8]*VehicleSeat),
		// Vehicle::InitMovementInfoForBase (Vehicle.cpp:617-631),
		// called from the Vehicle ctor (Vehicle.cpp:57): mapped
		// here, before the kit is published in the server maps
		// below, so a concurrent create-block/teleport reader
		// never observes the zero value. Stored on the kit, not
		// written into the base's motion/session store: the
		// creature-materialization call sites run under motionMu,
		// which a motion-store write would need to re-take, and
		// the base's movement-info consumers OR the bits in at
		// read time.
		BaseMovementFlags2: vehicleBaseMovementFlags2(vehEntry.Flags),
	}

	for seatIdx := int8(0); seatIdx < wotlk.MaxVehicleSeats; seatIdx++ {
		seatDBCID := vehEntry.SeatIDs[seatIdx]
		if seatDBCID == 0 {
			continue
		}
		if seatEntry, ok, err := s.Data.VehicleSeat(seatDBCID); err == nil && ok {
			var addon *VehicleSeatAddon
			if s.vehicleSeatAddons != nil {
				addon = s.vehicleSeatAddons[seatDBCID]
			}
			kit.Seats[seatIdx] = &VehicleSeat{
				SeatInfo:  &seatEntry,
				SeatAddon: addon,
			}
			if seatEntry.CanEnterOrExit() {
				kit.UsableSeatNum++
			}
		}
	}

	if s.vehicleAccessories != nil && creatureEntry != 0 {
		if accs, ok := s.vehicleAccessories[creatureEntry]; ok {
			kit.Accessories = append(kit.Accessories, accs...)
		}
	}

	if isPlayer {
		if s.vehicleKits == nil {
			s.vehicleKits = make(map[uint64]*VehicleKit)
		}
		if s.instanceVehicleKits == nil {
			s.instanceVehicleKits = make(map[vehicleKitKey]*VehicleKit)
		}
		s.vehicleKits[vehicleGUID] = kit
		s.instanceVehicleKits[key] = kit
	} else {
		if s.instanceVehicleKits == nil {
			s.instanceVehicleKits = make(map[vehicleKitKey]*VehicleKit)
		}
		s.instanceVehicleKits[key] = kit
	}
	return kit
}

func (s *Server) getVehicleKit(mapID, instanceID uint32, vehicleGUID uint64) *VehicleKit {
	if s == nil {
		return nil
	}
	s.vehicleMu.RLock()
	defer s.vehicleMu.RUnlock()
	if kit := s.instanceVehicleKits[vehicleKitKey{MapID: mapID, InstanceID: instanceID, GUID: vehicleGUID}]; kit != nil {
		return kit
	}
	// Map fallback: the kit is keyed by its creation map, but
	// GetVehicleCreatureBase/GetVehicle (Unit.cpp:12100-12124) carry no
	// map gate — a base that crossed maps with its passengers (GO
	// transport sailing, teleport) or a reader keying on the passenger's
	// current map (vehicleCreatureEntry) missed the kit and read the
	// rider as vehicle-less. Player-base kits live in the GUID map;
	// creature kits fall back to the same instance on any map. The
	// instance must still match: the same DB spawn GUID legitimately
	// carries one kit per instance, and crossing instances would
	// resolve a stranger's vehicle.
	if kit := s.vehicleKits[vehicleGUID]; kit != nil {
		return kit
	}
	for key, kit := range s.instanceVehicleKits {
		if key.GUID == vehicleGUID && key.InstanceID == instanceID {
			return kit
		}
	}
	return nil
}

// despawnPlayerVehicleCreatureBase is BattlefieldWG::OnPlayerLeaveWar's
// vehicle leg (BattlefieldWG.cpp:1100-1101): leaving the war despawns
// the creature vehicle the player is riding (GetVehicleCreatureBase —
// a player base is not despawned, ToCreature() nulls it). The caller
// owns the !PlayerLogout gate and the leave-war ordering; this helper
// only resolves and despawns. Returns true when a vehicle despawned.
func (s *Server) despawnPlayerVehicleCreatureBase(ctx context.Context, sess *session) bool {
	if s == nil || sess == nil || sess.player == nil || sess.player.VehicleGUID == 0 {
		return false
	}
	kit := s.getVehicleKit(sess.player.Map, sess.player.InstanceID, sess.player.VehicleGUID)
	if kit == nil || kit.IsPlayer {
		return false
	}
	baseGUID := sess.player.VehicleGUID
	mapID, instanceID := sess.player.Map, sess.player.InstanceID
	if motion := s.findCreatureMotion(mapID, instanceID, baseGUID); motion != nil {
		mapID, instanceID = motion.Map, motion.InstanceID
	}
	s.despawnCreatureMotion(ctx, mapID, instanceID, baseGUID)
	return true
}

// setPlayerVehicleNPCFlag mirrors the player half of the Vehicle NPC-flag
// lifecycle (Vehicle.cpp:52-55 ctor, :508-509 RemovePassenger, :825-832
// VehicleJoinEvent::Execute, Unit.cpp:12070-12071 RemoveVehicleKit): a
// player base carries UNIT_NPC_FLAG_PLAYER_VEHICLE exactly while a usable
// (CanEnterOrExit) seat is free. A nil kit means the kit is gone, so the
// flag clears. The bit lives on playerState.NPCFlags and rides the create
// block (buildPlayerUpdateForRecipient) and the values update pushed here
// to self and observers on change — UNIT_NPC_FLAGS is DYNAMIC
// (UpdateFields.h), so C++ sends it to every viewer (Object.cpp:481-498
// _fieldNotifyFlags leg). Call with neither playerStateMu nor vehicleMu held.
func (s *session) setPlayerVehicleNPCFlag(kit *VehicleKit) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	usable := false
	if kit != nil {
		kit.mu.RLock()
		usable = kit.UsableSeatNum > 0
		kit.mu.RUnlock()
	}
	s.playerStateMu.Lock()
	changed := false
	if usable {
		if s.player.NPCFlags&unitNPCFlagPlayerVehicle == 0 {
			s.player.NPCFlags |= unitNPCFlagPlayerVehicle
			changed = true
		}
	} else {
		if s.player.NPCFlags&unitNPCFlagPlayerVehicle != 0 {
			s.player.NPCFlags &^= unitNPCFlagPlayerVehicle
			changed = true
		}
	}
	flags := s.player.NPCFlags
	s.playerStateMu.Unlock()
	if !changed {
		return
	}
	packet, err := s.server.buildPlayerValuesUpdate(s.playerGUID, map[int]uint32{unitFieldNPCFlags: flags})
	if err != nil {
		return
	}
	_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
	s.server.broadcastPlayerValuesUpdateFromSession(s, map[int]uint32{unitFieldNPCFlags: flags})
}

// syncVehicleBaseNPCFlag mirrors the Vehicle NPC-flag lifecycle for a
// creature base (Vehicle.cpp:52-55 ctor, :508-509 RemovePassenger,
// :825-832 VehicleJoinEvent::Execute): the base carries
// UNIT_NPC_FLAG_SPELLCLICK exactly while a usable (CanEnterOrExit) seat
// is free — the client shows the spell-click cursor only then. Boarding
// the last usable seat clears it; freeing one sets it again. The write
// latches NPCFlagsKnown (the Lua SetFlag precedent) so the spawn rebuild
// keeps the live value instead of re-affirming the template, and the
// change broadcasts like any SetFlag. A player base carries
// UNIT_NPC_FLAG_PLAYER_VEHICLE the same way in C++; that half rides the
// session (playerState.NPCFlags via setPlayerVehicleNPCFlag) since players
// have no creature motion. A missing base motion and no session is a
// no-op. Callers run it after a board/unseat that may move
// UsableSeatNum across zero; it is idempotent, so no caller needs to
// pre-check the transition. Call with neither motionMu nor vehicleMu
// held: the kit lookup resolves a base whose kit is keyed on another
// map (a teleported base) through the findVehicleKits fallback.
func (s *Server) syncVehicleBaseNPCFlag(mapID, instanceID uint32, baseGUID uint64) {
	if s == nil || baseGUID == 0 {
		return
	}
	kit := s.getVehicleKit(mapID, instanceID, baseGUID)
	kitMapID, kitInstanceID := mapID, instanceID
	if kit == nil {
		for _, loc := range s.findVehicleKits(baseGUID) {
			kit = loc.kit
			kitMapID, kitInstanceID = loc.key.MapID, loc.key.InstanceID
			break
		}
		if kit == nil {
			// No kit: a player base drops the flag (Unit::RemoveVehicleKit,
			// Unit.cpp:12070-12071); a creature base has no motion to clear
			// through here.
			if sess := s.findSessionByGUID(baseGUID); sess != nil {
				sess.setPlayerVehicleNPCFlag(nil)
			}
			return
		}
	}
	if kit.isUninstalling() {
		// Vehicle::Uninstall is mid-sweep: RemovePassenger's flag restore
		// (Vehicle.cpp:508-509) is immediately undone by
		// RemoveVehicleKit's clear (Unit.cpp:12072), which
		// removeVehicleKitWithBase runs directly after the sweep — a
		// sync here would only re-set SPELLCLICK/PLAYER_VEHICLE on a
		// base whose kit is going away.
		return
	}
	kit.mu.RLock()
	usable := kit.UsableSeatNum > 0
	kit.mu.RUnlock()
	base := s.findCreatureMotion(kitMapID, kitInstanceID, baseGUID)
	if base == nil {
		// Player base: the creature motion lookup misses, so the
		// UNIT_NPC_FLAG_PLAYER_VEHICLE half rides the session instead.
		if sess := s.findSessionByGUID(baseGUID); sess != nil {
			sess.setPlayerVehicleNPCFlag(kit)
		}
		return
	}
	s.motionMu.Lock()
	changed := false
	if usable {
		if base.NPCFlags&unitNPCFlagSpellclick == 0 {
			base.NPCFlags |= unitNPCFlagSpellclick
			changed = true
		}
	} else {
		if base.NPCFlags&unitNPCFlagSpellclick != 0 {
			base.NPCFlags &^= unitNPCFlagSpellclick
			changed = true
		}
	}
	var flags uint32
	if changed {
		base.NPCFlagsKnown = true
		flags = base.NPCFlags
	}
	s.motionMu.Unlock()
	if changed {
		s.broadcastCreatureValuesUpdateInInstance(kitMapID, kitInstanceID, baseGUID, map[int]uint32{unitFieldNPCFlags: flags})
	}
}

// applyVehicleCtorNPCFlag mirrors the Vehicle ctor flag arm
// (Vehicle.cpp:52-55) for a base whose kit was just created at spawn:
// the base carries UNIT_NPC_FLAG_SPELLCLICK exactly while a usable
// (CanEnterOrExit) seat is free, overwriting the template value. The
// spawn materialization callers hold motionMu, so the flag is set
// directly on the fresh motion instead of through
// syncVehicleBaseNPCFlag; the spawn create-block is built from these
// fields afterwards. NPCFlagsKnown latches the ctor value the way the
// sync helper latches the live one.
func (s *Server) applyVehicleCtorNPCFlag(motion *creatureMotion, kit *VehicleKit) {
	if motion == nil || kit == nil {
		return
	}
	kit.mu.RLock()
	usable := kit.UsableSeatNum > 0
	kit.mu.RUnlock()
	if usable {
		motion.NPCFlags |= unitNPCFlagSpellclick
	} else {
		motion.NPCFlags &^= unitNPCFlagSpellclick
	}
	motion.NPCFlagsKnown = true
}

// applyVehicleDisplayPower mirrors the vehicle leg of
// Unit::UpdateDisplayPower (Unit.cpp:5593-5601), called from
// Creature::CreateFromProto (Creature.cpp:1656-1658) after a
// successful CreateVehicleKit: a PowerDisplay.dbc entry sets the
// display power to its ActualType; without one a rogue-class base
// shows energy and every other class keeps mana. Go has no
// PowerDisplay store, so a nonzero PowerDisplayID leaves the mana
// default (residual); the no-entry leg is exact — SetPowerType
// (Unit.cpp:5523-5566) only re-derives max/current power, and a
// creature's create-energy is 0 (Unit.cpp:365), so the energy
// pools stay at their zero values. Callers hold motionMu.
func applyVehicleDisplayPower(motion *creatureMotion, kit *VehicleKit) {
	if motion == nil || kit == nil || kit.VehicleInfo == nil {
		return
	}
	if kit.VehicleInfo.PowerDisplayID == 0 && motion.UnitClass == 4 {
		motion.PowerType = 3 // POWER_ENERGY
	}
}

// applyVehicleImmunities mirrors Vehicle::ApplyAllImmunities
// (Vehicle.cpp:160-223): the immunity + root arms of Vehicle::Reset.
// Every vehicle base is immune to the knockback effects; a mechanical
// non-boss base additionally takes the heal/dispel effect rows, the
// periodic-heal / school-immunity / unattackable / absorb /
// damage-shield / split-damage / resistance / stat / damage-taken state
// rows, and the banish / shield / immune-shield mechanic rows — all
// granted by spell 0, so addCreatureSpellImmuneRow dedupes re-application.
// The rows land in the ScriptSpellImmune store the creature per-effect
// eval consults (immunity.go creatureImmuneToSpellEffect: IMMUNITY_EFFECT,
// IMMUNITY_MECHANIC, IMMUNITY_STATE); the mechanical heal row overlaps
// the template arm (Creature.cpp:2336-2341) and is applied anyway,
// matching C++ order. Fixed-position vehicles (cannons) and the hardcoded
// cannon entries root the base via ScriptRooted, the SetControlled
// (UNIT_STATE_ROOT) twin; the siege-vehicle ids root and take the
// slow-aura immunity, while the salvaged ids drop the damage-taken row
// the mechanical arm just added (apply=false).
// Callers are the Reset fire sites: AIM_Initialize
// (Creature.cpp:1085, AddToWorld — both modes) at kit creation, the
// JustAppeared tick (Creature.cpp:699-704, compat mode only) via
// fireCreatureSpawned, and the HomeMovementGenerator finalize via
// resetVehicleKitOnReachHome (Vehicle::Reset(true)). No compat gate on
// the re-apply: C++ gates the JustAppeared Reset on compat mode only
// because non-compat respawns rebuild the object (AIM_Initialize
// re-applies); Go reuses the motion, so the re-apply runs for both
// modes — the rows dedupe and the root is re-armed after the
// JustRespawned clear. The InstallAllAccessories half of Reset is not
// repeated here: at first spawn no passengers exist yet and the install
// rides the step sync (syncCreatureVehiclePassengers), on evade it
// rides resetVehicleKitOnReachHome, and on respawn
// resetVehicleKitOnRespawn ejects and reinstalls fresh. The OnReset script
// hook has no Eluna event (VehicleEvents 3 is UNUSED) and no C++
// VehicleScript implementor, so it is vacuous.
func (s *Server) applyVehicleImmunities(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	guid, mapID, instanceID := motion.GUID, motion.Map, motion.InstanceID
	entry, creatureType, typeFlags := motion.Entry, motion.CreatureType, motion.TypeFlags
	s.motionMu.Unlock()
	kit := s.getVehicleKit(mapID, instanceID, guid)
	if kit == nil {
		return
	}
	key := creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid}
	add := func(op, immType uint32) {
		s.addCreatureSpellImmuneRow(key, op, immType, 0)
	}
	add(immunityOpEffect, spellEffectKnockBack)
	add(immunityOpEffect, spellEffectKnockBackDest)
	if creatureType == creatureTypeMechanical && (typeFlags&creatureTypeFlagBossMob == 0 || motionIsPet(motion)) {
		add(immunityOpEffect, spellEffectHeal)
		add(immunityOpEffect, spellEffectHealPct)
		add(immunityOpEffect, spellEffectDispel)
		add(immunityOpState, spellAuraPeriodicHeal)
		add(immunityOpState, spellAuraSchoolImmunity)
		add(immunityOpState, spellAuraModUnattackable)
		add(immunityOpState, SpellAuraSchoolAbsorb)
		add(immunityOpMechanic, mechanicBanish)
		add(immunityOpMechanic, mechanicShield)
		add(immunityOpMechanic, mechanicImmuneShield)
		add(immunityOpState, spellAuraDamageShield)
		add(immunityOpState, spellAuraSplitDamagePct)
		add(immunityOpState, spellAuraModResistance)
		add(immunityOpState, spellAuraModStat)
		add(immunityOpState, spellAuraModDamagePercentTaken)
	}
	rooted := entry == 30236 || entry == 39759
	if kit.VehicleInfo != nil {
		if kit.VehicleInfo.Flags&wotlk.VehicleFlagFixedPosition != 0 {
			rooted = true
		}
		switch kit.VehicleInfo.ID {
		case 160, 244, 510, 452, 543:
			rooted = true
			add(immunityOpState, spellAuraModDecreaseSpeed)
		case 335, 336, 338:
			s.removeCreatureSpellImmuneRows(key, immunityOpState, spellAuraModDamagePercentTaken, 0)
		}
	}
	if rooted {
		s.motionMu.Lock()
		motion.ScriptRooted = true
		motion.MoveRootBitCleared = false
		s.motionMu.Unlock()
	}
}

// resetVehicleKitOnReachHome mirrors the Vehicle::Reset(true) leg of
// HomeMovementGenerator<Creature>::DoFinalize (HomeMovementGenerator.cpp:139-151):
// SetSpawnHealth and LoadCreaturesAddon run ahead of it (the evade arms
// restore health at evade start; the addon auras re-apply via
// reapplyCreatureAddonAuras), then
// Reset(true) re-applies ApplyAllImmunities and, while the base is alive,
// InstallAllAccessories(true) — MINION accessories only, with NO
// RemoveAllPassengers first (Vehicle.cpp:84-100: the removal runs only
// for player bases or !evading). The OnReset script hook is vacuous
// (VehicleEvents OnReset has no C++ implementors; Hooks.h 3 UNUSED), so
// nothing fires for it. Called at every Go DoFinalize twin: the three
// evade-home arms, the script MoveHome spline landing (MoveTargetedHome
// launches the same generator), and the critter flee-expiry failed
// launch — all finalize through the same C++ body. A base with no kit
// is a no-op: getVehicleKit returns nil and the call returns.
func (s *Server) resetVehicleKitOnReachHome(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	kit := s.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID)
	if kit == nil {
		return
	}
	s.applyVehicleImmunities(motion)
	if motion.Health <= 0 {
		return
	}
	s.reinstallVehicleMinionAccessories(ctx, motion, kit)
}

// reinstallVehicleMinionAccessories bridges Vehicle::InstallAllAccessories(true)
// (Vehicle.cpp:84-100) for the evade leg: only IsMinion rows reinstall, and
// the once-per-kit AccessoriesInstalled latch does NOT gate it — the latch
// guards the spawn install (installVehicleAccessoriesFromOrigin), while C++
// re-runs InstallAllAccessories on every evade. The latch is neither
// consulted nor set here, so a later first passenger sync still installs
// the non-minion rows. Per minion row (Vehicle.cpp:386-412): TempSummon
// at the base position, UNIT_MASK_ACCESSORY, then the HandleSpellClick
// twin boards it — and Vehicle::AddPassenger (Vehicle.cpp:471-478) ejects
// the seat's current occupant first when the seat is occupied, through
// the full _ExitVehicle twin (exit position, fall, tail: a
// UNIT_MASK_ACCESSORY minion unsummons 2s later while the base is alive,
// Unit.cpp:13258-13265), and the fresh summon boards in its place. A
// player seated on a minion seat is ejected through the session
// exitVehicle leg, as in C++. A missing seat aborts the board like the
// spawn install (the VehicleJoinEvent::Abort twin despawns the fresh summon).
func (s *Server) reinstallVehicleMinionAccessories(ctx context.Context, motion *creatureMotion, kit *VehicleKit) {
	if s == nil || motion == nil || kit == nil {
		return
	}
	var minions []VehicleAccessory
	for _, acc := range s.vehicleAccessoryList(kit, vehicleSpawnID(motion)) {
		if acc.IsMinion {
			minions = append(minions, acc)
		}
	}
	if len(minions) == 0 {
		return
	}
	origin := s.summonOriginFromMotion(motion)
	baseGUID := motion.GUID
	for _, acc := range minions {
		// Vehicle::InstallAccessory (Vehicle.cpp:388-395) refuses
		// to install while the vehicle is uninstalling — before
		// summoning, so no accessory exists to strand. The
		// AddPassenger refusal below is the backstop for a
		// removal landing mid-row.
		if kit.isUninstalling() {
			continue
		}
		accType, accTime := vehicleAccessorySummon(acc)
		summoned := s.summonTempCreature(ctx, origin, acc.AccessoryEntry, motion.X, motion.Y, motion.Z, motion.Orientation, accType, accTime)
		if summoned == nil {
			continue
		}
		// Vehicle::AddPassenger (Vehicle.cpp:471-478) kicks the occupant
		// off an occupied target seat before the new passenger boards,
		// via the full _ExitVehicle twin: the bare kit.RemovePassenger
		// this replaces bypassed the relocate/fall legs
		// (Unit.cpp:13215-13249) and the tail, leaving the ejected
		// minion at its stale seat-offset position in the air. A player
		// on a minion seat is ejected the same way (the session exit
		// leg), as in C++.
		s.ejectVehicleSeatOccupant(ctx, motion.Map, motion.InstanceID, kit, baseGUID, acc.SeatID, summoned.GUID)
		wasUnselectable := summoned.UnitFlags&0x02000000 != 0
		assigned, seatInfo, ok := kit.AddPassenger(summoned.GUID, acc.SeatID, wasUnselectable)
		if !ok {
			// VehicleJoinEvent::Abort (Vehicle.cpp:943-944)
			// despawns only UNIT_MASK_ACCESSORY passengers —
			// InstallAccessory sets the mask for minions only
			// (Vehicle.cpp:403-404), so a non-minion accessory
			// that fails to board stays summoned.
			if acc.IsMinion {
				s.expireTempSummonGuardian(ctx, summoned)
			}
			continue
		}
		s.motionMu.Lock()
		summoned.VehicleGUID = baseGUID
		summoned.VehicleSeat = assigned
		summoned.VehicleAccessoryMinion = acc.IsMinion
		summoned.Moving = false
		s.motionMu.Unlock()
		// VehicleJoinEvent::Execute (Vehicle.cpp:855-856): a seat
		// carrying VEHICLE_SEAT_FLAG_PASSENGER_NOT_SELECTABLE sets
		// UNIT_FLAG_NOT_SELECTABLE on the passenger.
		s.setCreatureVehicleNotSelectable(summoned, seatInfo)
		kit.mu.Lock()
		kit.InstalledAccessories = append(kit.InstalledAccessories, summoned.GUID)
		kit.mu.Unlock()
		// VehicleJoinEvent::Execute (Vehicle.cpp:895-896): every
		// creature the passenger threatens gains the vehicle base on
		// its threat list with the passenger's threat value, ahead
		// of the AI PassengerBoarded / OnAddPassenger hooks below.
		// VehicleJoinEvent::Execute (Vehicle.cpp:883): the board
		// breaks the passenger's target for everyone in range.
		// VehicleJoinEvent::Execute (Vehicle.cpp:836-837): the board
		// interrupts the passenger's non-melee casts and strips its
		// mount aura, ahead of the clear-target below.
		s.interruptBoardingCreaturePassenger(summoned)
		s.sendPassengerClearTarget(origin.Map, origin.InstanceID, summoned.GUID, summoned.X, summoned.Y, summoned.Z, summoned.PhaseMask, s.creatureVisibilityRange(origin.Map, summoned.FarVisible, summoned.VisibilityDistType))
		// VehicleJoinEvent::Execute (Vehicle.cpp:884, :887-892): the
		// board roots the passenger and runs the seat-offset spline
		// with the transport-enter flag, ahead of the threat
		// transfer below.
		_, _, seatAddon := kit.GetSeatForPassenger(summoned.GUID)
		// VehicleJoinEvent::Execute (Vehicle.cpp:865-869): the board
		// stamps the passenger's transport with the seat offsets.
		s.motionMu.Lock()
		stampCreatureVehicleTransport(summoned, baseGUID, assigned, seatInfo, seatAddon)
		s.motionMu.Unlock()
		s.rootAndSplineBoardingCreaturePassenger(summoned, baseGUID, seatInfo, seatAddon, motion.X, motion.Y, motion.Z, motion.Orientation, true)
		s.transferPassengerThreatToVehicleBase(origin.Map, origin.InstanceID, summoned.GUID, baseGUID)
		// VehicleJoinEvent::Execute (Vehicle.cpp:825-832): taking
		// the last usable seat clears the base's spell-click flag
		// before the hooks below, not after the whole install loop.
		s.syncVehicleBaseNPCFlag(origin.Map, origin.InstanceID, baseGUID)
		if base := s.findCreatureMotion(origin.Map, origin.InstanceID, baseGUID); base != nil {
			// VehicleJoinEvent::Execute (Vehicle.cpp:900-902): the
			// AI PassengerBoarded(true) call precedes the
			// OnAddPassenger script hook.
			s.smartPassengerBoarded(ctx, base, summoned.GUID, assigned, true)
			s.triggerVehicleEvent(scripting.VehicleEventOnAddPassenger, s.luaMotionCreature(base), s.luaMotionCreature(summoned), assigned)
			if acc.IsMinion {
				s.triggerVehicleEvent(scripting.VehicleEventOnInstallAccessory, s.luaMotionCreature(base), s.luaMotionCreature(summoned))
			}
		}
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:825-832): installing the
	// accessories may take the last usable seat — the base's
	// spell-click flag follows the final count, not the template.
	// A player base syncs its UNIT_NPC_FLAG_PLAYER_VEHICLE half through
	// its session in the helper.
	s.syncVehicleBaseNPCFlag(origin.Map, origin.InstanceID, baseGUID)
}

func (s *Server) removeVehicleKit(mapID, instanceID uint32, vehicleGUID uint64) {
	s.removeVehicleKitWithBase(mapID, instanceID, vehicleGUID, nil)
}

// findVehicleBaseMotion resolves a vehicle base's creature motion for
// the Uninstall hook fires: the kit key first, then the same instance
// on any map. C++ always holds the live base object (Vehicle::_me),
// but a base that teleported after kit creation leaves the kit keyed
// on the origin map while its motion lives elsewhere, and the exact-
// key lookup then silently drops OnUninstall/OnRemovePassenger. The
// instance must still match, as in getVehicleKit's fallback.
func (s *Server) findVehicleBaseMotion(mapID, instanceID uint32, vehicleGUID uint64) *creatureMotion {
	if s == nil || vehicleGUID == 0 {
		return nil
	}
	if motion := s.findCreatureMotion(mapID, instanceID, vehicleGUID); motion != nil {
		return motion
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	for key, motions := range s.instanceCreatureMotion {
		if key.InstanceID != instanceID {
			continue
		}
		if motion := motions[vehicleGUID]; motion != nil && motion.InstanceID == instanceID {
			return motion
		}
	}
	return nil
}

// removeVehicleKitWithBase is removeVehicleKit for a base whose motion
// is already deleted (despawnCreatureMotion, pruneCreatureMotion,
// despawnVehicleMotion). C++ still fires OnRemovePassenger there:
// Unit::RemoveFromWorld drops the kit while the base is still in the
// world (Unit.cpp:9789, before WorldObject::RemoveFromWorld), so the
// departing motion stands in for the base object the hook fires on.
func (s *Server) removeVehicleKitWithBase(mapID, instanceID uint32, vehicleGUID uint64, base *creatureMotion) {
	if s == nil {
		return
	}
	key := vehicleKitKey{MapID: mapID, InstanceID: instanceID, GUID: vehicleGUID}
	s.vehicleMu.Lock()
	kit := s.instanceVehicleKits[key]
	if kit == nil {
		s.vehicleMu.Unlock()
		// Unit::RemoveVehicleKit (Unit.cpp:12059-12062) no-ops without
		// a kit: no Uninstall, no OnUninstall, and the NPC flags are
		// NOT cleared — a kit-less base keeps whatever SPELLCLICK /
		// PLAYER_VEHICLE bit it carries.
		return
	}
	// Vehicle::Uninstall (Vehicle.cpp:108-118) sets STATUS_UNINSTALLING
	// before RemoveAllPassengers runs and refuses a recursive uninstall.
	// The flag doubles as the removal claim: the kit stays registered
	// through the passenger sweep below (the aura-strip exit legs and
	// exitVehicle resolve it through findVehicleKits, as C++ resolves
	// m_vehicleKit until RemoveVehicleKit deletes it), so a second
	// removal racing on another goroutine must not sweep twice.
	// Lock order is vehicleMu before the kit's mu: no VehicleKit method
	// takes vehicleMu, and no caller holds the kit's mu across a server
	// call, so the order never inverts.
	kit.mu.Lock()
	already := kit.uninstalling
	kit.uninstalling = true
	kit.mu.Unlock()
	s.vehicleMu.Unlock()
	if already {
		return
	}
	if kit.IsPlayer {
		// A player base has no creature motion: a departing motion
		// passed for a player kit can only be a caller mixup, and
		// the departing-base arm would fire OnRemovePassenger on
		// that creature and skip the session aura strip. C++
		// Uninstall's TYPEID_UNIT gates keep player bases on the
		// live-base path; normalize to it.
		base = nil
	}
	// Vehicle::Uninstall (Vehicle.cpp:120) -> RemoveAllPassengers
	// (Vehicle.cpp:231-257): the CONTROL_VEHICLE auras on the base go
	// first and their remove legs exit the aura-boarded passengers;
	// the sweep then exits whoever is still seated (aura-less Lua /
	// spell-click boards). base is the departing motion on despawn /
	// prune kit-drops, nil for a live base.
	if base == nil {
		s.stripVehicleControlAuras(mapID, instanceID, vehicleGUID)
		s.exitCreatureVehiclePassengers(mapID, instanceID, kit, false, base)
	} else {
		// Departing base: the sweep runs first so its departing-base
		// arm fires OnRemovePassenger on the departing motion — the
		// aura strip's exitVehicle leg resolves no base motion and
		// would free the seat with no ev6. The strip afterwards drops
		// the ride/dummy auras; its remove legs no-op on the already
		// cleared VehicleGUID stamps.
		s.exitCreatureVehiclePassengers(mapID, instanceID, kit, false, base)
		s.stripVehicleControlAuras(mapID, instanceID, vehicleGUID)
	}
	// Vehicle::~Vehicle (Vehicle.cpp:60-65) asserts every seat is
	// empty once Uninstall has run. The sweep above is a snapshot
	// and its live-base player arm delegates to exitVehicle, which
	// early-returns on an unstamped passenger (VehicleGUID already
	// 0) without freeing the seat — enforce the invariant here:
	// any seat still occupied is force-cleared, with the
	// OnRemovePassenger fire the exit leg skipped, so the kit
	// never deregisters occupied.
	for _, guid := range kit.seatedPassengerGUIDs() {
		seatID, _, _, ok := kit.RemovePassenger(guid)
		if !ok || kit.IsPlayer {
			continue
		}
		baseMotion := s.findVehicleBaseMotion(mapID, instanceID, vehicleGUID)
		if baseMotion == nil {
			baseMotion = base
		}
		if baseMotion == nil {
			continue
		}
		s.smartPassengerBoarded(context.Background(), baseMotion, guid, seatID, false)
		if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
			s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.luaMotionCreature(baseMotion), sess.luaPlayer())
		} else if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
			s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.luaMotionCreature(baseMotion), s.luaMotionCreature(motion))
		}
	}
	// Vehicle::Uninstall (Vehicle.cpp:122-124) fires OnUninstall for
	// creature bases after RemoveAllPassengers; a player base stays
	// silent per the TYPEID_UNIT gate. The departing motion stands in
	// for the base object on despawn/prune, as C++ fires the hook
	// while the base is still in the world.
	if !kit.IsPlayer {
		baseMotion := s.findVehicleBaseMotion(mapID, instanceID, vehicleGUID)
		if baseMotion == nil {
			baseMotion = base
		}
		if baseMotion != nil {
			s.triggerVehicleEvent(scripting.VehicleEventOnUninstall, s.luaMotionCreature(baseMotion))
		}
	}
	// Deregister only now, and only if the maps still hold THIS kit: a
	// createVehicleKit racing the sweep may have registered a fresh
	// kit under the same GUID, which this removal must not delete.
	s.vehicleMu.Lock()
	if s.instanceVehicleKits[key] == kit {
		delete(s.instanceVehicleKits, key)
	}
	if s.vehicleKits[vehicleGUID] == kit {
		delete(s.vehicleKits, vehicleGUID)
	}
	s.vehicleMu.Unlock()
	// Unit::RemoveVehicleKit (Unit.cpp:12072) clears
	// UNIT_NPC_FLAG_SPELLCLICK | UNIT_NPC_FLAG_PLAYER_VEHICLE on the
	// base, whichever kind it is. A live creature base clears on its
	// motion with a broadcast; a departing base's motion clears
	// silently (it already left the world). The player half clears
	// through the session.
	if sess := s.findSessionByGUID(vehicleGUID); sess != nil && sess.player != nil {
		sess.setPlayerVehicleNPCFlag(nil)
	}
	liveBase := s.findCreatureMotion(mapID, instanceID, vehicleGUID)
	clearBase := liveBase
	if clearBase == nil {
		clearBase = base
	}
	if clearBase != nil {
		s.motionMu.Lock()
		changed := clearBase.NPCFlags&(unitNPCFlagSpellclick|unitNPCFlagPlayerVehicle) != 0
		clearBase.NPCFlags &^= unitNPCFlagSpellclick | unitNPCFlagPlayerVehicle
		if changed {
			clearBase.NPCFlagsKnown = true
		}
		flags := clearBase.NPCFlags
		s.motionMu.Unlock()
		if changed && liveBase != nil {
			s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, vehicleGUID, map[int]uint32{unitFieldNPCFlags: flags})
		}
	}
}

// stripVehicleControlAuras is the Vehicle::RemoveAllPassengers
// (Vehicle.cpp:231-257) aura leg: passengers always cast a
// SPELL_AURA_CONTROL_VEHICLE aura on the base, and removing every such
// aura exits them through its remove leg (SpellAuraEffects.cpp:
// 2987-3008). A player base holds the auras on its session, a creature
// base on its aura key — both equivalents exist
// (session.removeAurasByType, Server.removeCreatureAurasByType). The
// caller sweeps the kit afterwards for passengers boarded without the
// aura, whom the strip cannot reach.
func (s *Server) stripVehicleControlAuras(mapID, instanceID uint32, baseGUID uint64) {
	if s == nil || baseGUID == 0 {
		return
	}
	if bs := s.findSessionByGUID(baseGUID); bs != nil && bs.player != nil {
		bs.removeAurasByType(spellAuraControlVehicle)
		return
	}
	s.removeCreatureAurasByType(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: baseGUID}, spellAuraControlVehicle)
}

// vehicleKitLocation pairs a kit with the instance key it lives under.
// A kit is normally keyed on its base's current map/instance, but a
// player base that far-teleports leaves its kit keyed on the origin
// map/instance: teleportTo exits the teleporter as passenger only, it
// never re-keys the teleporter's own kit. The GUID scan below is the
// twin of C++'s m_vehicleKit, which lives on the unit, not on a map
// bucket, so a same-map lookup at logout misses the origin-keyed kit.
type vehicleKitLocation struct {
	key vehicleKitKey
	kit *VehicleKit
}

// findVehicleKits returns every kit registered under vehicleGUID, in
// (map, instance) key order. Normally exactly one; a teleported base
// plus a relogin recreation can leave a stale origin-keyed kit beside
// the live one, and logout must drop both, not just the current-key
// one.
func (s *Server) findVehicleKits(vehicleGUID uint64) []vehicleKitLocation {
	if s == nil || vehicleGUID == 0 {
		return nil
	}
	s.vehicleMu.RLock()
	defer s.vehicleMu.RUnlock()
	var found []vehicleKitLocation
	for key, kit := range s.instanceVehicleKits {
		if key.GUID == vehicleGUID && kit != nil {
			found = append(found, vehicleKitLocation{key: key, kit: kit})
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].key.MapID != found[j].key.MapID {
			return found[i].key.MapID < found[j].key.MapID
		}
		return found[i].key.InstanceID < found[j].key.InstanceID
	})
	return found
}

// conditionSourceCreatureTemplateVehicle is
// CONDITION_SOURCE_TYPE_CREATURE_TEMPLATE_VEHICLE (ConditionMgr.h:139). It
// cannot carry a SourceGroup (ConditionMgr.cpp:950), so its rows are keyed
// on SourceEntry = creature entry alone, and it offers two targets
// (Condition.cpp:794): 0 = the passenger player, 1 = the vehicle.
const conditionSourceCreatureTemplateVehicle = 16

// vehicleHasConditions bridges VehicleAI::LoadConditions
// (CombatAI.cpp:308-311): HasConditionsForNotGroupedEntry for the
// vehicle's entry. A missing table or query error reads as no conditions.
func (s *Server) vehicleHasConditions(ctx context.Context, entry uint32) bool {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || entry == 0 {
		return false
	}
	var one int
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM conditions WHERE SourceTypeOrReferenceId = ? AND SourceEntry = ? LIMIT 1", conditionSourceCreatureTemplateVehicle, entry).Scan(&one); err != nil {
		return false
	}
	return true
}

// loadVehicleConditionRows loads the entry's vehicle-condition rows for
// meetVehicleConditions. A missing table or query error yields no rows,
// which evaluate as met (the check retries next second).
func (s *Server) loadVehicleConditionRows(ctx context.Context, entry uint32) []conditionRow {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx,
		"SELECT ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId = ? AND SourceEntry = ? ORDER BY ElseGroup",
		conditionSourceCreatureTemplateVehicle, entry)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var conditions []conditionRow
	for rows.Next() {
		var row conditionRow
		if err := rows.Scan(&row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
			return nil
		}
		conditions = append(conditions, row)
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return conditions
}

// meetVehicleConditions bridges VehicleAI::CheckConditions'
// IsObjectMeetingNotGroupedConditions (CombatAI.cpp:326,
// ConditionMgr.cpp:993): the passenger session evaluates the entry's rows
// with target 0 = the passenger and target 1 = the vehicle creature, the
// same target mapping as meetSpellClickConditions.
func (s *session) meetVehicleConditions(ctx context.Context, entry uint32, vehicleGUID uint64) (bool, error) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true, nil
	}
	rows := s.server.loadVehicleConditionRows(ctx, entry)
	return s.evalConditionGroups(ctx, rows, func(ctx context.Context, row conditionRow) (bool, error) {
		return s.evalCondition(ctx, row, entry, vehicleGUID)
	})
}

// vehiclePassengerSeat is one occupied vehicle seat with its passenger.
type vehiclePassengerSeat struct {
	seat int8
	guid uint64
}

// seatedPassengerSeats returns the occupied seats with their passenger
// GUIDs in seat-id order, the seat-aware twin of seatedPassengerGUIDs
// (SMART_TARGET_VEHICLE_PASSENGER needs the seat id for its seatMask).
func (v *VehicleKit) seatedPassengerSeats() []vehiclePassengerSeat {
	if v == nil {
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	ids := make([]int8, 0, len(v.Seats))
	for id := range v.Seats {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var out []vehiclePassengerSeat
	for _, id := range ids {
		if seat := v.Seats[id]; seat != nil && seat.Passenger.GUID != 0 {
			out = append(out, vehiclePassengerSeat{seat: id, guid: seat.Passenger.GUID})
		}
	}
	return out
}

// seatedPassengerGUIDs returns the GUIDs of seated passengers in seat-id
// order, the deterministic twin of VehicleAI::CheckConditions' seat scan
// (CombatAI.cpp:320-338 iterates Vehicle::Seats; the C++ order is
// unspecified, Go fixes seat order so the first failing passenger is
// stable). It reads the passenger GUIDs directly under the kit read lock
// rather than via IsEmpty, which would re-acquire it.
func (v *VehicleKit) seatedPassengerGUIDs() []uint64 {
	if v == nil {
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	ids := make([]int8, 0, len(v.Seats))
	for id := range v.Seats {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var guids []uint64
	for _, id := range ids {
		if seat := v.Seats[id]; seat != nil && seat.Passenger.GUID != 0 {
			guids = append(guids, seat.Passenger.GUID)
		}
	}
	return guids
}

// despawnVehicleMotion bridges the VehicleAI::UpdateAI dismiss expiry
// (CombatAI.cpp:285-292: DespawnOrUnsummon): the motion leaves the world
// immediately with a destroy broadcast and the remove hook, and its kit is
// dropped so a respawn builds a fresh one. A DB-spawned vehicle respawns
// on its normal delay; a summoned one is gone, mirroring the Lua
// Creature::DespawnOrUnsummon bridge.
func (s *Server) despawnVehicleMotion(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	motions := s.motionMapLocked(motion.Map, motion.InstanceID)
	m, ok := motions[motion.GUID]
	if !ok {
		s.motionMu.Unlock()
		return
	}
	delete(motions, motion.GUID)
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	maxHealth := m.MaxHealth
	isTempSummon, ownerGUID := m.IsTempSummon, m.OwnerGUID
	x, y, z := m.X, m.Y, m.Z
	s.motionMu.Unlock()
	// CleanupBeforeRemoveFromMap (Unit.cpp:9826-9829) cancels a
	// cast in flight before RemoveFromWorld, ahead of destroy.
	s.interruptCreatureCastsOnRemove(m)
	// Unit::RemoveVehicleKit -> Vehicle::Uninstall (Vehicle.cpp:120-124):
	// removeVehicleKitWithBase runs RemoveAllPassengers and fires
	// OnUninstall on the departing motion after the ev6 sweep, in C++
	// order, and no-ops entirely when no kit exists.
	s.removeVehicleKitWithBase(mapID, instanceID, guid, m)
	destroyBuf := protocol.NewBuffer(9)
	destroyBuf.WriteU64(guid)
	destroyBuf.WriteU8(0)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_DESTROY_OBJECT), destroyBuf.Bytes(), mapID, instanceID, x, y, z, m.PhaseMask)
	// DespawnOrUnsummon on a TempSummon runs UnSummon
	// (TemporarySummon.cpp:274-284) FIRST, firing
	// SummonedCreatureDespawn on the summoner creature's AI;
	// the Eluna twin is event 20 on the summoner (the
	// expireTempSummonGuardian precedent). The dismiss leg has no
	// spawn-source gate in C++ — VehicleAI::UpdateAI calls
	// DespawnOrUnsummon on any vehicle creature, so a summoned
	// vehicle (AIName VehicleAI or kit-held, isVehicleAI has no
	// DB-only gate) reaches this leg; pets report IsTempSummon
	// false and player owners resolve to no creature motion.
	// MotionMu is released above, as fireCreatureSummoned requires.
	if isTempSummon {
		if ownerMotion := s.findCreatureMotion(mapID, instanceID, ownerGUID); ownerMotion != nil {
			s.fireCreatureSummoned(ctx, ownerMotion, scripting.CreatureEventOnSummonedCreatureDespawn, m)
			s.smartSummonDespawned(ctx, ownerMotion, m)
		}
	}
	// Eluna WORLD_EVENT_ON_DELETE_CREATURE (31): this function is the
	// VehicleAI dismiss-expiry DespawnOrUnsummon bridge (see its header
	// comment), so the vehicle creature's delete queues here too. The
	// helper fires 31 then the RemoveFromWorld leg 37, in C++ order
	// (previously this leg fired 37 before 31).
	s.fireServerDeleteCreature(ctx, m)
	if maxHealth == 0 {
		maxHealth = 1
	}
	dbGUID := uint32(guid & 0x00FFFFFF)
	dbSpawned := false
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		var one int
		dbSpawned = s.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM creature WHERE guid = ?", dbGUID).Scan(&one) == nil
	}
	if !dbSpawned {
		return
	}
	if instanceID == 0 {
		_, _ = s.WorldStore.DB.ExecContext(ctx, "UPDATE creature SET curhealth = 0 WHERE guid = ?", dbGUID)
		s.scheduleCreatureRespawn(ctx, dbGUID, maxHealth, time.Now())
	} else {
		s.scheduleInstanceCreatureRespawn(ctx, combatTarget{GUID: guid, Map: mapID, InstanceID: instanceID, X: x, Y: y, Z: z, MaxHealth: maxHealth}, maxHealth, time.Now())
	}
}

// loadVehicleSeatAddons queries vehicle_seat_addon from world database.
// Reference: ObjectMgr::LoadVehicleSeatAddon (ObjectMgr.cpp:3630).
// The store clears first (the C++ reload leg), so a reload never
// merges stale rows into the fresh set; the reload caller need not
// nil the map itself.
func (s *Server) loadVehicleSeatAddons(ctx context.Context) {
	if s == nil {
		return
	}
	s.vehicleMu.Lock()
	s.vehicleSeatAddons = make(map[uint32]*VehicleSeatAddon)
	s.vehicleMu.Unlock()
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT SeatEntry, SeatOrientation, ExitParamX, ExitParamY, ExitParamZ, ExitParamO, ExitParamValue FROM vehicle_seat_addon")
	if err != nil {
		return
	}
	defer rows.Close()

	addons := make(map[uint32]*VehicleSeatAddon)
	for rows.Next() {
		var addon VehicleSeatAddon
		var paramVal int
		if err := rows.Scan(&addon.SeatEntry, &addon.SeatOrientationOffset, &addon.ExitParamX, &addon.ExitParamY, &addon.ExitParamZ, &addon.ExitParamO, &paramVal); err == nil {
			addon.ExitParameter = uint8(paramVal)
			addons[addon.SeatEntry] = &addon
		}
	}
	s.vehicleMu.Lock()
	s.vehicleSeatAddons = addons
	s.vehicleMu.Unlock()
}

// vehicleGUIDAccessoryStores holds the vehicle_accessory (GUID-keyed)
// rows per Server: ObjectMgr::_vehicleAccessoryStore
// (ObjectMgr.cpp:3586-3627), keyed by creature spawn id. The Server
// struct carries only the template store (vehicleAccessories), so the
// GUID store lives here keyed by server pointer; each map is guarded
// by that server's vehicleMu, like the template store.
var vehicleGUIDAccessoryStores sync.Map // *Server -> map[uint32][]VehicleAccessory

// loadVehicleAccessories queries vehicle_template_accessory and
// vehicle_accessory from the world database.
// Reference: ObjectMgr::LoadVehicleTemplateAccessories
// (ObjectMgr.cpp:3536-3584) and ObjectMgr::LoadVehicleAccessories
// (ObjectMgr.cpp:3586-3627). Both stores clear first (the C++
// "needed for reload case" leg), so a reload replaces rather than
// merges, and the reload caller need not nil the maps itself. A
// missing table reads as zero rows, as in C++.
func (s *Server) loadVehicleAccessories(ctx context.Context) {
	if s == nil {
		return
	}
	s.vehicleMu.Lock()
	s.vehicleAccessories = make(map[uint32][]VehicleAccessory)
	vehicleGUIDAccessoryStores.Delete(s)
	s.vehicleMu.Unlock()
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	template := make(map[uint32][]VehicleAccessory)
	if rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT entry, accessory_entry, seat_id, minion, summontype, summontimer FROM vehicle_template_accessory"); err == nil {
		for rows.Next() {
			var entry, accEntry, timer uint32
			var seatID int8
			var minion bool
			var summonType uint8
			if err := rows.Scan(&entry, &accEntry, &seatID, &minion, &summonType, &timer); err == nil {
				template[entry] = append(template[entry], VehicleAccessory{
					AccessoryEntry: accEntry,
					SeatID:         seatID,
					IsMinion:       minion,
					SummonType:     summonType,
					SummonTime:     timer,
				})
			}
		}
		rows.Close()
	}
	byGUID := make(map[uint32][]VehicleAccessory)
	if rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT guid, accessory_entry, seat_id, minion, summontype, summontimer FROM vehicle_accessory"); err == nil {
		for rows.Next() {
			var spawnID, accEntry, timer uint32
			var seatID int8
			var minion bool
			var summonType uint8
			if err := rows.Scan(&spawnID, &accEntry, &seatID, &minion, &summonType, &timer); err == nil {
				byGUID[spawnID] = append(byGUID[spawnID], VehicleAccessory{
					AccessoryEntry: accEntry,
					SeatID:         seatID,
					IsMinion:       minion,
					SummonType:     summonType,
					SummonTime:     timer,
				})
			}
		}
		rows.Close()
	}
	s.vehicleMu.Lock()
	s.vehicleAccessories = template
	vehicleGUIDAccessoryStores.Store(s, byGUID)
	s.vehicleMu.Unlock()
}

// vehicleAccessoryList resolves the accessory rows to install for a
// kit at install time: ObjectMgr::GetVehicleAccessoryList
// (ObjectMgr.cpp:10233-10249) prefers the GUID-based vehicle_accessory
// list for a creature base with a spawn id, and falls back to the
// entry-based vehicle_template_accessory list otherwise (a player base
// never takes the GUID list). Resolution is live against the loaded
// stores, so a reload between kit creation and install is honored;
// the kit's creation-time entry copy is only the fallback when the
// template store was never loaded.
func (s *Server) vehicleAccessoryList(kit *VehicleKit, spawnID uint32) []VehicleAccessory {
	if s == nil || kit == nil {
		return nil
	}
	s.vehicleMu.RLock()
	defer s.vehicleMu.RUnlock()
	if spawnID != 0 && !kit.IsPlayer {
		if raw, ok := vehicleGUIDAccessoryStores.Load(s); ok {
			if rows, ok := raw.(map[uint32][]VehicleAccessory)[spawnID]; ok {
				return append([]VehicleAccessory(nil), rows...)
			}
		}
	}
	if s.vehicleAccessories != nil {
		return append([]VehicleAccessory(nil), s.vehicleAccessories[kit.CreatureEntry]...)
	}
	kit.mu.RLock()
	defer kit.mu.RUnlock()
	return append([]VehicleAccessory(nil), kit.Accessories...)
}

// vehicleSpawnID is the Creature::GetSpawnId twin for accessory
// resolution: the DB spawn guid (low GUID bits) for a DB-spawned
// motion, 0 for summons/pets, whose C++ spawn id is likewise 0.
func vehicleSpawnID(motion *creatureMotion) uint32 {
	if motion == nil || !motion.SpawnKnown {
		return 0
	}
	return uint32(motion.GUID & 0x00FFFFFF)
}

// installVehicleAccessories bridges Vehicle::InstallAllAccessories
// (Vehicle.cpp:84-100) for the non-evading case: Creature::AIM_Initialize
// (Creature.cpp:1085) and LoadResetScript call Vehicle::Reset, which
// installs every template accessory at spawn. Go kits copy the
// vehicle_template_accessory rows as data only, so this runs on the
// first passenger sync for the base: the step paths all funnel through
// sync, and summoning needs motionMu, which the kit-creation sites
// hold while the sync callers do not. Per accessory (Vehicle.cpp:386-412):
// TempSummon at the base position via the summonTempCreature twin,
// UNIT_MASK_ACCESSORY for minions, then the HandleSpellClick twin:
// kit.AddPassenger seats the motion (the player-only enterVehicle
// cannot board creatures), and this sync's own relocate fan-out below
// moves it onto the seat offsets. An occupied target seat ejects its
// occupant first (Vehicle.cpp:471-478, the ejectVehicleSeatOccupant
// twin): C++ clears passengers before the spawn install
// (Vehicle.cpp:86-87), but Go installs a tick after spawn, when a
// player may already have boarded the accessory's seat, so the
// AddPassenger eject leg is live here. A failed board
// despawns the just-summoned accessory (the VehicleJoinEvent::Abort
// twin). The row list resolves at install time through
// vehicleAccessoryList (GUID rows preferred, ObjectMgr.cpp:10233-10244).
func (s *Server) installVehicleAccessories(ctx context.Context, motion *creatureMotion, kit *VehicleKit) {
	if s == nil || motion == nil || kit == nil {
		return
	}
	// Vehicle::Reset (Vehicle.cpp:145-146) installs only while the
	// base IsAlive. The step caller is health-gated, but the
	// Lua-board and teleport syncs are not: a base killed before
	// its first sync (or dead-spawned) must not take accessories
	// on the corpse, and the latch stays unset so a later alive
	// sync installs.
	if motion.Health <= 0 {
		return
	}
	s.installVehicleAccessoriesFromOrigin(ctx, s.summonOriginFromMotion(motion), motion.GUID, vehicleSpawnID(motion), motion.X, motion.Y, motion.Z, motion.Orientation, kit)
}

// installVehicleAccessoriesFromOrigin is the shared InstallAllAccessories
// (Vehicle.cpp:84-100) body for a base of either kind: the latch, the
// per-accessory TempSummon + AddPassenger + seat bookkeeping, and the
// failed-board despawn are identical; only the origin differs. The
// creature caller passes a motion snapshot, the player caller a session
// snapshot, because a player base has no creatureMotion.
func (s *Server) installVehicleAccessoriesFromOrigin(ctx context.Context, origin tempSummonOrigin, baseGUID uint64, spawnID uint32, x, y, z, o float32, kit *VehicleKit) {
	if s == nil || kit == nil {
		return
	}
	// GetVehicleAccessoryList resolves at install time
	// (ObjectMgr.cpp:10233-10249): GUID rows for this spawn win over
	// the entry rows the kit copied at creation.
	accessories := s.vehicleAccessoryList(kit, spawnID)
	kit.mu.Lock()
	if kit.AccessoriesInstalled || len(accessories) == 0 {
		kit.mu.Unlock()
		return
	}
	kit.AccessoriesInstalled = true
	kit.mu.Unlock()
	for _, acc := range accessories {
		// Vehicle::InstallAccessory (Vehicle.cpp:388-395) refuses
		// to install while the vehicle is uninstalling — before
		// summoning, so no accessory exists to strand. The
		// AddPassenger refusal below is the backstop for a
		// removal landing mid-row.
		if kit.isUninstalling() {
			continue
		}
		accType, accTime := vehicleAccessorySummon(acc)
		summoned := s.summonTempCreature(ctx, origin, acc.AccessoryEntry, x, y, z, o, accType, accTime)
		if summoned == nil {
			continue
		}
		// Vehicle::AddPassenger (Vehicle.cpp:471-478) kicks the occupant
		// off an occupied target seat before the new passenger boards,
		// via the full _ExitVehicle twin: the spawn install runs a tick
		// after spawn, when a player may already have boarded the
		// accessory's seat, and without the eject the kit board fails
		// and the fresh summon despawns below. A player on the seat
		// exits through the session exitVehicle leg, as in C++. The
		// player-base mount install shares this body with a fresh kit,
		// so the eject no-ops there.
		s.ejectVehicleSeatOccupant(ctx, origin.Map, origin.InstanceID, kit, baseGUID, acc.SeatID, summoned.GUID)
		wasUnselectable := summoned.UnitFlags&0x02000000 != 0
		assigned, seatInfo, ok := kit.AddPassenger(summoned.GUID, acc.SeatID, wasUnselectable)
		if !ok {
			// VehicleJoinEvent::Abort (Vehicle.cpp:943-944)
			// despawns only UNIT_MASK_ACCESSORY passengers —
			// InstallAccessory sets the mask for minions only
			// (Vehicle.cpp:403-404), so a non-minion accessory
			// that fails to board stays summoned.
			if acc.IsMinion {
				s.expireTempSummonGuardian(ctx, summoned)
			}
			continue
		}
		s.motionMu.Lock()
		summoned.VehicleGUID = baseGUID
		summoned.VehicleSeat = assigned
		summoned.VehicleAccessoryMinion = acc.IsMinion
		summoned.Moving = false
		s.motionMu.Unlock()
		// VehicleJoinEvent::Execute (Vehicle.cpp:855-856): a seat
		// carrying VEHICLE_SEAT_FLAG_PASSENGER_NOT_SELECTABLE sets
		// UNIT_FLAG_NOT_SELECTABLE on the passenger.
		s.setCreatureVehicleNotSelectable(summoned, seatInfo)
		kit.mu.Lock()
		kit.InstalledAccessories = append(kit.InstalledAccessories, summoned.GUID)
		kit.mu.Unlock()
		// Vehicle::AddPassenger (Vehicle.cpp:899-906) fires OnAddPassenger
		// for creature bases, then OnInstallAccessory when the passenger
		// carries UNIT_MASK_ACCESSORY — which InstallAccessory sets only
		// for minions (Vehicle.cpp:404). The player-base install path
		// shares this body, so the base-motion gate keeps it silent
		// there, matching the C++ TYPEID_UNIT gate.
		// VehicleJoinEvent::Execute (Vehicle.cpp:895-896): every
		// creature the passenger threatens gains the vehicle base on
		// its threat list with the passenger's threat value, ahead
		// of the AI PassengerBoarded / OnAddPassenger hooks below.
		// VehicleJoinEvent::Execute (Vehicle.cpp:883): the board
		// breaks the passenger's target for everyone in range.
		// VehicleJoinEvent::Execute (Vehicle.cpp:836-837): the board
		// interrupts the passenger's non-melee casts and strips its
		// mount aura, ahead of the clear-target below.
		s.interruptBoardingCreaturePassenger(summoned)
		s.sendPassengerClearTarget(origin.Map, origin.InstanceID, summoned.GUID, summoned.X, summoned.Y, summoned.Z, summoned.PhaseMask, s.creatureVisibilityRange(origin.Map, summoned.FarVisible, summoned.VisibilityDistType))
		// VehicleJoinEvent::Execute (Vehicle.cpp:884, :887-892): the
		// board roots the passenger and runs the seat-offset spline
		// with the transport-enter flag, ahead of the threat
		// transfer below.
		_, _, seatAddon := kit.GetSeatForPassenger(summoned.GUID)
		// VehicleJoinEvent::Execute (Vehicle.cpp:865-869): the board
		// stamps the passenger's transport with the seat offsets.
		s.motionMu.Lock()
		stampCreatureVehicleTransport(summoned, baseGUID, assigned, seatInfo, seatAddon)
		s.motionMu.Unlock()
		s.rootAndSplineBoardingCreaturePassenger(summoned, baseGUID, seatInfo, seatAddon, x, y, z, o, true)
		s.transferPassengerThreatToVehicleBase(origin.Map, origin.InstanceID, summoned.GUID, baseGUID)
		// VehicleJoinEvent::Execute (Vehicle.cpp:825-832): taking
		// the last usable seat clears the base's spell-click flag
		// before the hooks below, not after the whole install loop.
		s.syncVehicleBaseNPCFlag(origin.Map, origin.InstanceID, baseGUID)
		if base := s.findCreatureMotion(origin.Map, origin.InstanceID, baseGUID); base != nil {
			// VehicleJoinEvent::Execute (Vehicle.cpp:900-902): the
			// AI PassengerBoarded(true) call precedes the
			// OnAddPassenger script hook.
			s.smartPassengerBoarded(ctx, base, summoned.GUID, assigned, true)
			s.triggerVehicleEvent(scripting.VehicleEventOnAddPassenger, s.luaMotionCreature(base), s.luaMotionCreature(summoned), assigned)
			if acc.IsMinion {
				s.triggerVehicleEvent(scripting.VehicleEventOnInstallAccessory, s.luaMotionCreature(base), s.luaMotionCreature(summoned))
			}
		}
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:825-832): installing the
	// accessories may take the last usable seat — the base's
	// spell-click flag follows the final count, not the template.
	// A player base syncs its UNIT_NPC_FLAG_PLAYER_VEHICLE half through
	// its session in the helper.
	s.syncVehicleBaseNPCFlag(origin.Map, origin.InstanceID, baseGUID)
}

// installPlayerVehicleAccessories bridges Vehicle::InstallAllAccessories
// (Vehicle.cpp:84-100) for a player mount base, the Unit::Mount tail
// (Unit.cpp:8334): the kit was just created with the mount creature
// entry, so its template accessories are the mount entry's rows. The
// install runs at Mount time, not on a later sync — the kit is fresh,
// so C++'s RemoveAllPassengers first is vacuous here, unlike the
// creature path's tick-after-spawn skip. The relocate fan-out below
// seats the accessories on their offsets at once (the creature sync's
// own fan-out twin); later player moves relocate them through
// movement.go's base-GUID arm. Seated-AI suppression and kit-drop fate
// ride the shared gates: the stepCreatureMotion VehicleGUID gate and
// removeVehicleKit's exitCreatureVehiclePassengers.
// unsummonEjectedVehicleAccessory bridges the Unit::_ExitVehicle
// (Unit.cpp:13258-13265) fate for an ejected minion accessory: the
// control-aura removal behind RemoveAllPassengers (respawn Reset) and the
// AddPassenger seat-eject (evade reinstall) both run _ExitVehicle, and a
// UNIT_MASK_ACCESSORY minion exits with UnSummon(2000) while the base is
// alive — the "Approximation" delay in C++. Non-minion passengers stay in
// the world. The timer is identity-safe: expireTempSummonGuardian no-ops
// when the motion already left the map.
func (s *Server) unsummonEjectedVehicleAccessory(motion *creatureMotion, wasAccessoryMinion bool) {
	if s == nil || motion == nil || !wasAccessoryMinion {
		return
	}
	time.AfterFunc(2*time.Second, func() {
		s.expireTempSummonGuardian(context.Background(), motion)
	})
}

// resetVehicleKitOnRespawn bridges the respawn Vehicle::Reset
// (ApplyAllImmunities, then the InstallAllAccessories(false) half;
// Creature::Respawn re-inits the AI;
// AIM_Initialize (Creature.cpp:1085) / JustAppeared tick (Creature.cpp:699-704)
// run Reset, which first removes all passengers then installs every template
// accessory). InstallAllAccessories(false) (Vehicle.cpp:84-100) ejects EVERY
// passenger first — RemoveAllPassengers runs for !evading, removing the
// control-vehicle aura — then summons a fresh TempSummon per row with full
// SummonTime and boards it. It replaces the missing-only refill (781fae1d),
// which diverged on still-seated accessories: C++ gives them a fresh GUID +
// full SummonTime and ejects a live player still seated on the respawned base
// (Go never ejected them at death), while the refill kept the stale accessory
// + remaining timer and left the player riding. The eject leg follows the
// evade reinstall's RemovePassenger pattern for creatures, with the
// Unit::_ExitVehicle (Unit.cpp:13215-13249) exit-position + fall legs —
// the ejected creature relocates to the base position (+ seat addon)
// and falls on a SetFall spline when airborne — and the
// (Unit.cpp:13258-13265) fate for minion accessories:
// the aura removal behind RemoveAllPassengers runs _ExitVehicle, and a
// UNIT_MASK_ACCESSORY minion unsummons (UnSummon(2000)) while the base is
// alive — only non-minion passengers stay in the world. The player leg
// rides the session exitVehicle (control release, duel forfeit,
// exit position, and the VehicleAI::OnCharmed dismiss arm via RemoveCharmedBy
// — Vehicle.cpp:518 + CombatAI.cpp:295). The latch is set, not consulted:
// C++ re-runs InstallAllAccessories on every respawn, so the step sync must
// not re-install afterwards. Called only from the respawn scheduler (kill.go
// world + instance paths), never from fireCreatureSpawned — first spawn
// installs through the step sync.
func (s *Server) resetVehicleKitOnRespawn(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	kit := s.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID)
	if kit == nil {
		return
	}
	// Vehicle::Reset (Vehicle.cpp:137-148) applies immunities first,
	// unconditionally, and only then InstallAllAccessories while
	// alive — the fireCreatureSpawned re-apply runs after this eject/
	// reinstall, so arm them here in C++ order (rows dedupe, the root
	// re-arms; the later re-apply is a no-op).
	s.applyVehicleImmunities(motion)
	if motion.Health <= 0 {
		return
	}
	// No early return on an empty accessory list: InstallAllAccessories
	// (Vehicle.cpp:86-87) removes all passengers on every respawn
	// regardless of whether any rows install after — the eject below is
	// the RemoveAllPassengers half, and the reinstall loop no-ops on an
	// empty list.
	accessories := s.vehicleAccessoryList(kit, vehicleSpawnID(motion))
	kit.mu.Lock()
	kit.AccessoriesInstalled = true
	kit.mu.Unlock()
	// Vehicle::InstallAllAccessories(false) (Vehicle.cpp:86-87):
	// RemoveAllPassengers first — every seated passenger leaves before
	// any row reinstalls. The CONTROL_VEHICLE aura strip
	// (Vehicle.cpp:253) exits the aura-boarded passengers through
	// their remove legs; the loop below sweeps the aura-less
	// remainder (Lua/spell-click boards) with the same exit legs.
	s.stripVehicleControlAuras(motion.Map, motion.InstanceID, motion.GUID)
	for _, guid := range kit.seatedPassengerGUIDs() {
		if sess := s.findSessionByGUID(guid); sess != nil {
			sess.exitVehicle(ctx)
			// A stale seat (the passenger's VehicleGUID already 0)
			// makes exitVehicle a no-op; C++ RemoveAllPassengers
			// clears the seat regardless, so drop the bookkeeping
			// entry — and fire OnRemovePassenger here, since the
			// exit leg fires it only when it removes the seat itself.
			if seatID, seatInfo, wasUnselectable, ok := kit.RemovePassenger(guid); ok {
				// Vehicle::RemovePassenger (Vehicle.cpp:512-514,
				// :517-518, :533): the stale-seat exit never ran the
				// session arm, so the flag restore, charm drop, and
				// parachute run here, ahead of the hooks.
				sess.applyVehicleSeatNotSelectable(seatInfo, nil, wasUnselectable)
				if seatInfo != nil && seatInfo.CanControl() && !kit.IsPlayer {
					sess.clearVehicleCharmState(ctx, kit.VehicleGUID)
					sess.sendClientControl(kit.VehicleGUID, false)
					sess.sendVehiclePetSpells(ctx, 0, 0, nil)
					sess.sendPlayerUpdate()
				}
				sess.castVehicleExitParachute(ctx, kit.VehicleGUID)
				if base := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.GUID); base != nil {
					// Vehicle::RemovePassenger (Vehicle.cpp:536-539):
					// the AI PassengerBoarded(false) call precedes
					// the OnRemovePassenger script hook.
					s.smartPassengerBoarded(ctx, base, guid, seatID, false)
					s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.luaMotionCreature(base), sess.luaPlayer())
				}
			}
			continue
		}
		occupantMotion := s.findCreatureMotion(motion.Map, motion.InstanceID, guid)
		// Unit::_ExitVehicle (Unit.cpp:13215-13234): the exit position is
		// the vehicle base position with the passenger's orientation,
		// then the ModifyVehiclePassengerExitPos override, then the seat
		// addon's Offset/Dest transform — captured BEFORE the seat frees
		// below (Unit.cpp:13193): after RemovePassenger the addon lookup
		// finds nothing. The old leg left the ejected passenger at its
		// stale seat-offset position; C++ relocates it to the exit
		// position on every eject, respawn included.
		var exitX, exitY, exitZ, exitO float32
		if occupantMotion != nil {
			exitX, exitY, exitZ, exitO = s.creatureVehicleExitPosition(motion.GUID, occupantMotion, motion)
		}
		seatID, seatInfo, wasUnselectable, seatOK := kit.RemovePassenger(guid)
		// Vehicle::RemovePassenger (Vehicle.cpp:512-514, :533): the
		// NOT_SELECTABLE flag restores and a flying passenger is
		// handed the parachute spell, ahead of the hooks below.
		s.clearCreatureVehicleNotSelectable(occupantMotion, seatInfo, wasUnselectable)
		s.castCreatureVehicleExitParachute(ctx, motion.GUID, occupantMotion)
		if seatOK {
			s.smartPassengerBoarded(ctx, motion, guid, seatID, false)
		}
		if occupantMotion == nil {
			continue
		}
		wasAccessoryMinion := occupantMotion.VehicleAccessoryMinion
		if seatOK {
			s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.luaMotionCreature(motion), s.luaMotionCreature(occupantMotion))
		}
		// The exit position lands here, before the fall below, so the
		// fall spline launches from it (Unit.cpp:13238-13249), as in the
		// death/kit-drop twin (exitCreatureVehiclePassengers).
		s.motionMu.Lock()
		occupantMotion.X, occupantMotion.Y, occupantMotion.Z, occupantMotion.Orientation = exitX, exitY, exitZ, exitO
		phase := occupantMotion.PhaseMask
		occupantMotion.VehicleGUID = 0
		occupantMotion.VehicleSeat = -1
		occupantMotion.VehicleAccessoryMinion = false
		occupantMotion.Moving = false
		s.motionMu.Unlock()
		// Vehicle::RemovePassenger (Vehicle.cpp:518-529): the
		// transport leg runs here, after the seat frees and
		// before the fall below.
		s.inheritOrResetCreatureVehicleTransport(motion.Map, motion.InstanceID, occupantMotion, motion.GUID)
		// Unit::_ExitVehicle (Unit.cpp:13238-13249): a ground creature
		// ejected mid-air falls to the ground on a SetFall spline
		// instead of hanging at the exit position in the air. The fall
		// launches before the 2s unsummon below (:13265), as in C++.
		// The launch lifts the dead refusal: C++ _ExitVehicle falls a
		// corpse (MotionMaster.cpp:919-955 has no dead gate), and the
		// shared helper runs the JUST_DIED leg on a dead passenger.
		// Without a fall the move to the exit position rides the
		// teleport broadcast, as in the Lua ExitVehicle arm.
		if !s.fallAfterVehicleExitAllowDead(motion.Map, motion.InstanceID, motion.GUID, occupantMotion, true) {
			_, nearby := buildTeleportMovementPackets(guid, movementInfo{Time: s.gameTimeMilliseconds(), X: exitX, Y: exitY, Z: exitZ, Orientation: exitO})
			s.broadcastCreatureTeleportMovement(motion.Map, motion.InstanceID, guid, exitX, exitY, exitZ, exitX, exitY, nearby, phase)
		}
		s.unsummonEjectedVehicleAccessory(occupantMotion, wasAccessoryMinion)
	}
	origin := s.summonOriginFromMotion(motion)
	baseGUID := motion.GUID
	for _, acc := range accessories {
		// Vehicle::InstallAccessory (Vehicle.cpp:388-395) refuses
		// to install while the vehicle is uninstalling — before
		// summoning, so no accessory exists to strand. The
		// AddPassenger refusal below is the backstop for a
		// removal landing mid-row.
		if kit.isUninstalling() {
			continue
		}
		accType, accTime := vehicleAccessorySummon(acc)
		summoned := s.summonTempCreature(ctx, origin, acc.AccessoryEntry, motion.X, motion.Y, motion.Z, motion.Orientation, accType, accTime)
		if summoned == nil {
			continue
		}
		// Vehicle::AddPassenger (Vehicle.cpp:471-478) ejects the
		// seat's occupant before the fresh summon boards — the
		// respawn sweep above cleared the old passengers, but a
		// duplicate accessory row on one seat still meets the
		// first row's summon here, as at the evade/spawn installs.
		s.ejectVehicleSeatOccupant(ctx, motion.Map, motion.InstanceID, kit, baseGUID, acc.SeatID, summoned.GUID)
		wasUnselectable := summoned.UnitFlags&0x02000000 != 0
		assigned, seatInfo, ok := kit.AddPassenger(summoned.GUID, acc.SeatID, wasUnselectable)
		if !ok {
			// VehicleJoinEvent::Abort (Vehicle.cpp:943-944)
			// despawns only UNIT_MASK_ACCESSORY passengers —
			// InstallAccessory sets the mask for minions only
			// (Vehicle.cpp:403-404), so a non-minion accessory
			// that fails to board stays summoned.
			if acc.IsMinion {
				s.expireTempSummonGuardian(ctx, summoned)
			}
			continue
		}
		s.motionMu.Lock()
		summoned.VehicleGUID = baseGUID
		summoned.VehicleSeat = assigned
		summoned.VehicleAccessoryMinion = acc.IsMinion
		summoned.Moving = false
		s.motionMu.Unlock()
		// VehicleJoinEvent::Execute (Vehicle.cpp:855-856): a seat
		// carrying VEHICLE_SEAT_FLAG_PASSENGER_NOT_SELECTABLE sets
		// UNIT_FLAG_NOT_SELECTABLE on the passenger.
		s.setCreatureVehicleNotSelectable(summoned, seatInfo)
		_, _, seatAddon := kit.GetSeatForPassenger(summoned.GUID)
		// VehicleJoinEvent::Execute (Vehicle.cpp:865-869): the board
		// stamps the passenger's transport with the seat offsets.
		s.motionMu.Lock()
		stampCreatureVehicleTransport(summoned, baseGUID, assigned, seatInfo, seatAddon)
		s.motionMu.Unlock()
		kit.mu.Lock()
		kit.InstalledAccessories = append(kit.InstalledAccessories, summoned.GUID)
		kit.mu.Unlock()
		// VehicleJoinEvent::Execute (Vehicle.cpp:895-896): every
		// creature the passenger threatens gains the vehicle base on
		// its threat list with the passenger's threat value, ahead
		// of the AI PassengerBoarded / OnAddPassenger hooks below.
		// VehicleJoinEvent::Execute (Vehicle.cpp:883): the board
		// breaks the passenger's target for everyone in range.
		// VehicleJoinEvent::Execute (Vehicle.cpp:836-837, :884,
		// :887-892): interrupt + mount strip and the root +
		// transport-enter spline — the evade/spawn install legs
		// this respawn copy lacked, so a respawned accessory was
		// never rooted.
		s.interruptBoardingCreaturePassenger(summoned)
		s.sendPassengerClearTarget(origin.Map, origin.InstanceID, summoned.GUID, summoned.X, summoned.Y, summoned.Z, summoned.PhaseMask, s.creatureVisibilityRange(origin.Map, summoned.FarVisible, summoned.VisibilityDistType))
		s.rootAndSplineBoardingCreaturePassenger(summoned, baseGUID, seatInfo, seatAddon, motion.X, motion.Y, motion.Z, motion.Orientation, true)
		s.transferPassengerThreatToVehicleBase(origin.Map, origin.InstanceID, summoned.GUID, baseGUID)
		// VehicleJoinEvent::Execute (Vehicle.cpp:825-832): taking
		// the last usable seat clears the base's spell-click flag
		// before the hooks below, not after the whole install loop.
		s.syncVehicleBaseNPCFlag(origin.Map, origin.InstanceID, baseGUID)
		if base := s.findCreatureMotion(origin.Map, origin.InstanceID, baseGUID); base != nil {
			// VehicleJoinEvent::Execute (Vehicle.cpp:900-902): the
			// AI PassengerBoarded(true) call precedes the
			// OnAddPassenger script hook.
			s.smartPassengerBoarded(ctx, base, summoned.GUID, assigned, true)
			s.triggerVehicleEvent(scripting.VehicleEventOnAddPassenger, s.luaMotionCreature(base), s.luaMotionCreature(summoned), assigned)
			if acc.IsMinion {
				s.triggerVehicleEvent(scripting.VehicleEventOnInstallAccessory, s.luaMotionCreature(base), s.luaMotionCreature(summoned))
			}
		}
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:825-832): installing the
	// accessories may take the last usable seat — the base's
	// spell-click flag follows the final count, not the template.
	// A player base syncs its UNIT_NPC_FLAG_PLAYER_VEHICLE half through
	// its session in the helper.
	s.syncVehicleBaseNPCFlag(origin.Map, origin.InstanceID, baseGUID)
}

func (s *Server) installPlayerVehicleAccessories(ctx context.Context, sess *session, kit *VehicleKit) {
	if s == nil || sess == nil || sess.player == nil || kit == nil {
		return
	}
	origin := tempSummonOrigin{Map: sess.player.Map, InstanceID: sess.player.InstanceID, GUID: sess.playerGUID, X: sess.player.X, Y: sess.player.Y, Z: sess.player.Z, O: sess.player.Orientation}
	s.installVehicleAccessoriesFromOrigin(ctx, origin, sess.playerGUID, 0, sess.player.X, sess.player.Y, sess.player.Z, sess.player.Orientation, kit)
	kit.setPosition(sess.player.X, sess.player.Y, sess.player.Z, sess.player.Orientation)
	s.relocatePassengers(sess.player.Map, sess.player.InstanceID, sess.playerGUID, sess.player.X, sess.player.Y, sess.player.Z, sess.player.Orientation)
}

// removeCreatureVehicleSeat mirrors the Unit::setDeathState ExitVehicle
// leg (Unit.cpp:8915-8916) for a dying creature passenger: C++ runs the
// FULL _ExitVehicle, not a plain unseat — ExitVehicle removes the
// SPELL_AURA_CONTROL_VEHICLE aura and the remove leg runs
// caster->_ExitVehicle() (SpellAuraEffects.cpp:3000), which frees the
// seat (Vehicle::RemovePassenger, Vehicle.cpp:497-543: seat reset :515,
// OnRemovePassenger :539), relocates to the exit position (base
// position + ModifyVehiclePassengerExitPos + seat addon, Unit.cpp:
// 13215-13234), and falls to the ground on a SetFall spline when the
// passenger cannot fly (Unit.cpp:13238-13249). The SmartAI
// passenger-boarded (false) event rides the hook, and a player base
// stays silent per the C++ TYPEID_UNIT gate. The _ExitVehicle TAIL
// (Unit.cpp:13251-13266) runs in its live-base accessory half only:
// a minion accessory unsummons (UnSummon(2000)) when the base is alive.
// The dead-base half (setDeathState(JUST_DIED) on the passenger) is
// NOT run here — the passenger is already dying, and Go's
// applyCreatureDeathState would re-fire the JustDied hooks, where
// C++'s re-entrant setDeathState is a no-op in effect on an
// already-JUST_DIED unit. The minion-base half (DespawnOrUnsummon(1ms)
// on a base owned by the exiting passenger) stays out: a dying
// passenger owning its own minion vehicle base has no in-tree
// precedent. Returns false when the creature was
// not seated in the named base's kit — the seat may already be gone
// when a death sweep re-enters through applyCreatureDeathState, and
// the fire must not double. A base that teleported away keys its kit
// under another map, so every kit for the base GUID is swept, not just
// the passenger's own map.
// removeDepartingCreatureVehicleSeat unseats a creature passenger that
// is itself leaving the world (despawnCreatureMotion, pruneCreatureMotion).
// Unit::RemoveFromWorld (Unit.cpp:9798) runs ExitVehicle() before the
// object leaves the world, so Vehicle::RemovePassenger fires its hooks
// there: the AI PassengerBoarded(false) call and OnRemovePassenger
// (Vehicle.cpp:536-539), gated only on a creature base — neither is
// gated on the passenger's or the base's IsInWorld. The despawn/prune
// paths only dropped the departing unit's OWN kit (its base side),
// leaving the passenger's seat occupied on its live base with no hook
// fires — the base-side twin (removeVehicleKitWithBase, departingBase)
// already covers the reverse. The departing motion stands in for the
// passenger object, as the departing base does for the kit-drop. No
// movement tail runs here: the _ExitVehicle relocate/fall legs are
// unobservable once the destroy packet goes out, and broadcasting them
// for a deleted object would be noise. The parachute leg
// (Vehicle.cpp:533) is likewise skipped — its cast targets a unit
// mid-RemoveFromWorld.
func (s *Server) removeDepartingCreatureVehicleSeat(ctx context.Context, mapID, instanceID uint32, passenger *creatureMotion) {
	if s == nil || passenger == nil || passenger.VehicleGUID == 0 {
		return
	}
	baseGUID := passenger.VehicleGUID
	for _, loc := range s.findVehicleKits(baseGUID) {
		baseMotion := s.findCreatureMotion(loc.key.MapID, loc.key.InstanceID, baseGUID)
		seatID, _, _, ok := loc.kit.RemovePassenger(passenger.GUID)
		if !ok {
			continue
		}
		// Vehicle::RemovePassenger (Vehicle.cpp:508-509): freeing a
		// usable seat restores the live base's spell-click flag —
		// the departing passenger is gone, the base is not.
		s.syncVehicleBaseNPCFlag(loc.key.MapID, loc.key.InstanceID, baseGUID)
		if baseMotion != nil {
			// Vehicle::RemovePassenger (Vehicle.cpp:536-539): the
			// AI PassengerBoarded(false) call precedes the
			// OnRemovePassenger script hook.
			s.smartPassengerBoarded(ctx, baseMotion, passenger.GUID, seatID, false)
			s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.luaMotionCreature(baseMotion), s.luaMotionCreature(passenger))
		}
	}
}

// propagatePlayerPhaseToVehicleRoot mirrors the vehicle leg of
// Player::SetPhaseMask (Player.cpp:22809-22810): a player's phase-mask
// change propagates to the root of the vehicle chain they ride, so the
// base stays in the rider's phase. HandlePhase reaches it through
// player->SetPhaseMask(newPhase, false) (SpellAuraEffects.cpp:1604);
// the GM and .modify phase paths reach it through SetGameMaster / the
// override slot (Player.cpp:2456). The walk climbs creature bases via
// their VehicleGUID (nested vehicles); the write lands in the runtime
// 261-phase override map — the lever Go's visibility actually reads
// (creatureEffectivePhaseMask, creaturePhaseOverrideGUIDs) — not
// motion.PhaseMask, which the creature queries never consult. The climb
// follows the session/motion VehicleGUID stamps regardless of kit
// presence, through player intermediate bases. The entry
// is deliberately never cleared on unseat: C++ never resets the base's
// phase either, and the base's own 261 recompute overwrites the key
// when its own phase next changes. A player root keeps its derived
// phase — Go has no stored player phase mask to write, and forcing an
// override would outlive the ride; only a creature root is written.
// The climb is capped:
// the board cycle guards (Unit.cpp:12074-12077) forbid a loop, but a
// corrupted chain must not hang a packet handler the way C++'s
// unbounded GetVehicleRoot loop would.
type phaseVisitKey struct {
	MapID      uint32
	InstanceID uint32
	GUID       uint64
}

func (s *Server) propagatePlayerPhaseToVehicleRoot(sess *session, update bool, visited map[phaseVisitKey]struct{}) {
	if s == nil || sess == nil || sess.player == nil || sess.player.VehicleGUID == 0 {
		return
	}
	// Unit::GetVehicleRoot (Unit.cpp:12084-12100) climbs GetVehicleBase
	// links, which are the passengers' vehicle stamps — not kit
	// presence: a base whose kit was dropped or keyed on another map
	// still links the chain, and a player intermediate base links it
	// through its own session stamp. Only a creature root takes the
	// phase write; a player root keeps its derived phase.
	if visited == nil {
		visited = map[phaseVisitKey]struct{}{{sess.player.Map, sess.player.InstanceID, sess.playerGUID}: {}}
	}
	mask := sess.currentPlayerPhaseMask()
	guid := sess.player.VehicleGUID
	for i := 0; guid != 0 && i < 64; i++ {
		if baseSess := s.findSessionByGUID(guid); baseSess != nil && baseSess.player != nil {
			if baseSess.player.VehicleGUID == 0 {
				// Player root: Player::SetPhaseMask(mask, update)
				// (Player.cpp:22809-22810).
				s.miscSetPhaseMaskVisited(baseSess, mask, update, visited)
				return
			}
			guid = baseSess.player.VehicleGUID
			continue
		}
		base := s.findCreatureMotion(sess.player.Map, sess.player.InstanceID, guid)
		if base == nil {
			for _, loc := range s.findVehicleKits(guid) {
				if m := s.findCreatureMotion(loc.key.MapID, loc.key.InstanceID, guid); m != nil {
					base = m
					break
				}
			}
		}
		if base == nil {
			// Last resort: any instance's motion for this GUID (the
			// base teleported without its kit re-keying). Instance
			// copies share a GUID, so this only runs when the
			// passenger-map and kit-key lookups both missed.
			s.motionMu.Lock()
			for _, motions := range s.instanceCreatureMotion {
				if m := motions[guid]; m != nil {
					base = m
					break
				}
			}
			s.motionMu.Unlock()
		}
		if base == nil {
			return
		}
		s.motionMu.Lock()
		next := base.VehicleGUID
		s.motionMu.Unlock()
		if next == 0 {
			// Creature root: Creature::SetPhaseMask(mask, update)
			// (Creature.cpp:656-672) — full twin, not an override-only
			// write: controlled/summon propagation, aura strip,
			// passengers and the visibility tail all run.
			s.setCreaturePhaseMaskVisited(base, mask, update, visited)
			return
		}
		guid = next
	}
}

// playerPhaseMaskLegs runs the Unit::SetPhaseMask(mask, false) legs for
// a player whose derived mask just flipped without a stored-mask write
// (HandlePhase 261 apply/remove, SetGameMaster on/off —
// SpellAuraEffects.cpp:1604/1617, Player.cpp:2456/2471): controlled
// units and summon slots take the new mask (update=true per child), the
// single-target aura strip runs, and the vehicle root takes
// SetPhaseMask(mask, false). The caller's own UpdateObjectVisibility
// tail stays at the call site, as in C++.
func (s *Server) playerPhaseMaskLegs(sess *session) {
	if s == nil || sess == nil || sess.player == nil {
		return
	}
	mask := sess.currentPlayerPhaseMask()
	visited := map[phaseVisitKey]struct{}{{sess.player.Map, sess.player.InstanceID, sess.playerGUID}: {}}
	s.propagateUnitPhaseMask(sess.playerGUID, sess.player.Map, sess.player.InstanceID, mask, visited)
	s.removeNotOwnSingleTargetAuras(sess.playerGUID, sess.player.Map, sess.player.InstanceID, mask)
	s.propagatePlayerPhaseToVehicleRoot(sess, false, visited)
}

// setCreaturePhaseMask mirrors Creature::SetPhaseMask
// (Creature.cpp:656-668): a no-op mask change neither rewrites the slot
// nor propagates; otherwise the slot is written and every seated
// passenger gets the same mask through its own SetPhaseMask (a player
// passenger through the Player::SetPhaseMask twin, a creature passenger
// recursively, so a nested vehicle base re-propagates to its own seats).
// Go keeps the phase in two levers — the stored motion.PhaseMask and the
// runtime 261-phase override map the visibility reads prefer
// (creatureEffectivePhaseMask) — so both are written; the base's own 261
// recompute overwrites the override key when its own phase next changes,
// the same way the player-side twin relies on it. The visited set caps
// the climb: the board guards forbid a seat cycle, but a corrupted chain
// must not recurse forever the way C++'s unbounded loop would.
func (s *Server) setCreaturePhaseMask(motion *creatureMotion, mask uint32, update bool) {
	if s == nil || motion == nil {
		return
	}
	s.setCreaturePhaseMaskVisited(motion, mask, update, map[phaseVisitKey]struct{}{})
}

func (s *Server) setCreaturePhaseMaskVisited(motion *creatureMotion, mask uint32, update bool, visited map[phaseVisitKey]struct{}) {
	if s == nil || motion == nil || visited == nil {
		return
	}
	s.motionMu.Lock()
	guid, mapID, instanceID := motion.GUID, motion.Map, motion.InstanceID
	x, y := motion.X, motion.Y
	s.motionMu.Unlock()
	visitKey := phaseVisitKey{mapID, instanceID, guid}
	if _, ok := visited[visitKey]; ok {
		return
	}
	visited[visitKey] = struct{}{}
	// Same-mask early return on the effective (stored) mask alone
	// (Unit.cpp:12466-12467): a 261 override already at the target mask
	// returns even when the spawn row differs.
	if s.creatureEffectivePhaseMask(motion) == mask {
		return
	}
	s.motionMu.Lock()
	motion.PhaseMask = mask
	motion.PhaseMaskKnown = true
	s.motionMu.Unlock()
	key := creatureAuraKeyForMotion(motion)
	s.auraMu.Lock()
	if s.creaturePhaseOverride == nil {
		s.creaturePhaseOverride = make(map[creatureAuraKey]uint32)
	}
	s.creaturePhaseOverride[key] = mask
	s.auraMu.Unlock()
	// Unit::SetPhaseMask (Unit.cpp:12474-12485) runs inside the creature
	// twin before the vehicle passenger leg: controlled units and summon
	// slots take the mask, then single-target auras from casters out of
	// the new phase drop.
	s.propagateUnitPhaseMask(guid, mapID, instanceID, mask, visited)
	s.removeNotOwnSingleTargetAuras(guid, mapID, instanceID, mask)
	kit := s.getVehicleKit(mapID, instanceID, guid)
	if kit == nil {
		if update {
			s.updateUnitVisibility(context.Background(), mapID, instanceID, guid, x, y, true)
		}
		return
	}
	kit.mu.RLock()
	guids := make([]uint64, 0, len(kit.Seats))
	for _, seat := range kit.Seats {
		if seat != nil && seat.Passenger.GUID != 0 {
			guids = append(guids, seat.Passenger.GUID)
		}
	}
	kit.mu.RUnlock()
	for _, passengerGUID := range guids {
		if sess := s.findSessionByGUID(passengerGUID); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
			s.miscSetPhaseMaskVisited(sess, mask, update, visited)
			continue
		}
		if passenger := s.findCreatureMotion(mapID, instanceID, passengerGUID); passenger != nil {
			s.setCreaturePhaseMaskVisited(passenger, mask, update, visited)
		}
	}
	// Creature::SetPhaseMask tail (Creature.cpp:670-671): own
	// UpdateObjectVisibility() — forced by default (Unit.h:1456) —
	// after the passengers, when update is true.
	if update {
		s.updateUnitVisibility(context.Background(), mapID, instanceID, guid, x, y, true)
	}
}

// propagateUnitPhaseMask mirrors the IsInWorld controlled/summon legs of
// Unit::SetPhaseMask (Unit.cpp:12474-12485): every unit this unit controls
// takes the same mask through its own SetPhaseMask (update=true — each
// twin marks its own UpdateObjectVisibility tail). m_Controlled is the minion set
// (Unit::SetMinion, Unit.cpp:6052) plus the charmed set
// (Unit::SetCharmerGUID, Unit.cpp:6240); Go reads both off the motion map
// (OwnerGUID / CharmerGUID), plus the pet slot
// (m_SummonSlot[SUMMON_SLOT_PET]) and the totem slots
// (SUMMON_SLOT_TOTEM_FIRE..AIR, SharedDefines.h:3326-3330) off the session
// or the motion. The visited set is shared with the caller: the pet sits
// in both the controlled set and the summon slot, and C++'s same-mask
// early return makes the second call a no-op there. Blocked legs: a
// charmed player (sessions carry no CharmerGUID), the MINIPET/QUEST
// summon slots (no Go model), and the npcbot UpdatePhaseForBots leg (no
// npcbot).
func (s *Server) propagateUnitPhaseMask(unitGUID uint64, mapID, instanceID uint32, mask uint32, visited map[phaseVisitKey]struct{}) {
	if s == nil || unitGUID == 0 || visited == nil {
		return
	}
	var guids []uint64
	if sess := s.findSessionByGUID(unitGUID); sess != nil && sess.player != nil {
		if sess.player.PetGUID != 0 {
			guids = append(guids, sess.player.PetGUID)
		}
		for _, totemGUID := range sess.player.TotemSlots {
			if totemGUID != 0 {
				guids = append(guids, totemGUID)
			}
		}
	} else if motion := s.findCreatureMotion(mapID, instanceID, unitGUID); motion != nil {
		s.motionMu.Lock()
		petGUID := motion.PetGUID
		s.motionMu.Unlock()
		if petGUID != 0 {
			guids = append(guids, petGUID)
		}
	}
	s.motionMu.Lock()
	for _, other := range s.motionMapLocked(mapID, instanceID) {
		if other != nil && (other.OwnerGUID == unitGUID || other.CharmerGUID == unitGUID) {
			guids = append(guids, other.GUID)
		}
	}
	s.motionMu.Unlock()
	for _, guid := range guids {
		// Controlled/summon children always take update=true
		// (Unit.cpp:12476, :12486), whatever the parent's flag.
		if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
			s.miscSetPhaseMaskVisited(sess, mask, true, visited)
			continue
		}
		if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
			s.setCreaturePhaseMaskVisited(motion, mask, true, visited)
		}
	}
}

// unitPhaseOverlaps is the InSamePhase(uint32) twin (Object.h:324:
// (GetPhaseMask() & phasemask) != 0) for a unit resolved by GUID on one
// map/instance. A caster that resolves nowhere — logged out, despawned,
// or on another map — reads as not in phase, matching C++
// Aura::GetCaster() returning null there.
func (s *Server) unitPhaseOverlaps(guid uint64, phase, mapID, instanceID uint32) bool {
	if s == nil || guid == 0 || phase == 0 {
		return false
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
		return sess.currentPlayerPhaseMask()&phase != 0
	}
	if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		return s.creatureEffectivePhaseMask(motion)&phase != 0
	}
	return false
}

// removeNotOwnSingleTargetAuras mirrors Unit::RemoveNotOwnSingleTargetAuras
// (Unit.cpp:4099-4137) for a unit that just changed phase. Loop one drops
// the unit's own single-target auras cast by someone else when the new
// phase is 0 or the caster is out of it; loop two drops single-target
// auras this unit cast on others whose owner is out of the new phase.
// Player records come from the session's activeAuras (CasterGUID +
// SingleTarget on the record); creature records from activeCreatureAuras
// under auraMu. The presence-only creatureAuras map carries neither a
// caster nor a single-target flag, so auras recorded only there are left
// alone — they cannot be proven foreign. Every map is snapshotted under
// its lock and the phase test and removal run after the unlock, so no
// lock order inverts against the motionMu -> auraMu readers.
func (s *Server) removeNotOwnSingleTargetAuras(unitGUID uint64, mapID, instanceID uint32, newPhase uint32) {
	if s == nil || unitGUID == 0 {
		return
	}
	type ownedAura struct {
		spellID    uint32
		casterGUID uint64
	}
	if sess := s.findSessionByGUID(unitGUID); sess != nil && sess.player != nil {
		sess.castMu.Lock()
		var owned []ownedAura
		for spellID, aura := range sess.activeAuras {
			if aura != nil && !aura.Stopped && aura.SingleTarget && aura.CasterGUID != unitGUID {
				owned = append(owned, ownedAura{spellID, aura.CasterGUID})
			}
		}
		sess.castMu.Unlock()
		for _, aura := range owned {
			if newPhase == 0 || !s.unitPhaseOverlaps(aura.casterGUID, newPhase, mapID, instanceID) {
				sess.removeAura(aura.spellID)
			}
		}
	} else if motion := s.findCreatureMotion(mapID, instanceID, unitGUID); motion != nil {
		key := creatureAuraKeyForMotion(motion)
		s.auraMu.Lock()
		var owned []ownedAura
		for spellID, aura := range s.activeCreatureAuras[key] {
			if aura != nil && !aura.Stopped && aura.SingleTarget && aura.CasterGUID != unitGUID {
				owned = append(owned, ownedAura{spellID, aura.CasterGUID})
			}
		}
		s.auraMu.Unlock()
		for _, aura := range owned {
			if newPhase == 0 || !s.unitPhaseOverlaps(aura.casterGUID, newPhase, mapID, instanceID) {
				s.removeCreatureAura(key, aura.spellID)
			}
		}
	}
	s.sessionsMu.RLock()
	var players []*session
	for sess := range s.sessions {
		if sess != nil && sess.player != nil && sess.playerGUID != unitGUID {
			players = append(players, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range players {
		sess.castMu.Lock()
		var drop []uint32
		for spellID, aura := range sess.activeAuras {
			if aura != nil && !aura.Stopped && aura.SingleTarget && aura.CasterGUID == unitGUID {
				drop = append(drop, spellID)
			}
		}
		phase := sess.currentPlayerPhaseMask()
		sess.castMu.Unlock()
		if phase&newPhase != 0 {
			continue
		}
		for _, spellID := range drop {
			sess.removeAura(spellID)
		}
	}
	s.auraMu.Lock()
	type creatureDrop struct {
		key     creatureAuraKey
		spellID uint32
	}
	var creatureDrops []creatureDrop
	for key, auras := range s.activeCreatureAuras {
		if key.GUID == unitGUID {
			continue
		}
		for spellID, aura := range auras {
			if aura != nil && !aura.Stopped && aura.SingleTarget && aura.CasterGUID == unitGUID {
				creatureDrops = append(creatureDrops, creatureDrop{key, spellID})
			}
		}
	}
	s.auraMu.Unlock()
	for _, d := range creatureDrops {
		phase := uint32(0)
		if motion := s.findCreatureMotion(d.key.Map, d.key.InstanceID, d.key.GUID); motion != nil {
			phase = s.creatureEffectivePhaseMask(motion)
		}
		if phase&newPhase == 0 {
			s.removeCreatureAura(d.key, d.spellID)
		}
	}
}

// setCreatureVehicleNotSelectable mirrors the VehicleJoinEvent::Execute
// NOT_SELECTABLE leg (Vehicle.cpp:855-856) for a creature passenger: a
// seat carrying VEHICLE_SEAT_FLAG_PASSENGER_NOT_SELECTABLE sets
// UNIT_FLAG_NOT_SELECTABLE on the passenger. The player board
// (enterVehicle) already sets it; the creature boards (Lua AddPassenger,
// the accessory installs, the 236 aura-apply leg via
// luaVehicleAddPassenger) never did, so a seated creature stayed
// selectable. The flag rides the values-update broadcast, as other
// creature UnitFlags changes do.
func (s *Server) setCreatureVehicleNotSelectable(motion *creatureMotion, seatInfo *wotlk.VehicleSeatEntry) {
	if s == nil || motion == nil || seatInfo == nil || !seatInfo.HasFlag(wotlk.VehicleSeatFlagPassengerNotSelectable) {
		return
	}
	s.motionMu.Lock()
	motion.UnitFlags |= 0x02000000 // UNIT_FLAG_NOT_SELECTABLE
	flags := motion.UnitFlags
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{unitFieldFlags: flags})
}

// clearCreatureVehicleNotSelectable mirrors Vehicle::RemovePassenger
// (Vehicle.cpp:512-514): the flag clears only when the seat carried it
// and the passenger did not carry it before boarding (the IsUnselectable
// recorded by AddPassenger). The player exit (exitVehicle) already
// restores it; the creature exits never did.
func (s *Server) clearCreatureVehicleNotSelectable(motion *creatureMotion, seatInfo *wotlk.VehicleSeatEntry, wasUnselectable bool) {
	if s == nil || motion == nil || seatInfo == nil || wasUnselectable || !seatInfo.HasFlag(wotlk.VehicleSeatFlagPassengerNotSelectable) {
		return
	}
	s.motionMu.Lock()
	motion.UnitFlags &^= 0x02000000 // UNIT_FLAG_NOT_SELECTABLE
	flags := motion.UnitFlags
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{unitFieldFlags: flags})
}

func (s *Server) removeCreatureVehicleSeat(ctx context.Context, mapID, instanceID uint32, passengerGUID, baseGUID uint64) bool {
	if s == nil || passengerGUID == 0 || baseGUID == 0 {
		return false
	}
	removed := false
	var exitMotion *creatureMotion
	var exitX, exitY, exitZ, exitO float32
	var exitMapID, exitInstanceID, exitPhase uint32
	// tailBase is the first base motion the sweep resolves, for the
	// _ExitVehicle tail's live-base test below; a base that never
	// resolves (despawned, kit already dropped) leaves the tail to the
	// kit-drop sweep, which already ran it.
	var tailBase *creatureMotion
	for _, loc := range s.findVehicleKits(baseGUID) {
		baseMotion := s.findCreatureMotion(loc.key.MapID, loc.key.InstanceID, baseGUID)
		if tailBase == nil {
			tailBase = baseMotion
		}
		passengerMotion := s.findCreatureMotion(loc.key.MapID, loc.key.InstanceID, passengerGUID)
		// Unit::_ExitVehicle (Unit.cpp:13193): the seat addon is read
		// BEFORE RemovePassenger — after removal the seat is empty
		// and the lookup finds nothing — so the exit position is
		// captured here, ahead of the seat free below.
		var px, py, pz, po float32
		if passengerMotion != nil {
			px, py, pz, po = s.creatureVehicleExitPosition(baseGUID, passengerMotion, baseMotion)
		}
		seatID, seatInfo, wasUnselectable, ok := loc.kit.RemovePassenger(passengerGUID)
		if !ok {
			continue
		}
		removed = true
		// Vehicle::RemovePassenger order (Vehicle.cpp:508-539):
		// NPC-flag restore, NOT_SELECTABLE restore, transport leg,
		// parachute, then the hooks below. The sync/transport legs
		// used to run after the whole sweep, so a hook handler
		// observed the stale flag and transport stamp.
		s.syncVehicleBaseNPCFlag(loc.key.MapID, loc.key.InstanceID, baseGUID)
		s.clearCreatureVehicleNotSelectable(passengerMotion, seatInfo, wasUnselectable)
		if passengerMotion != nil {
			s.inheritOrResetCreatureVehicleTransport(loc.key.MapID, loc.key.InstanceID, passengerMotion, baseGUID)
		}
		s.castCreatureVehicleExitParachute(ctx, baseGUID, passengerMotion)
		if baseMotion != nil {
			// Vehicle::RemovePassenger (Vehicle.cpp:536-539): the
			// AI PassengerBoarded(false) call precedes the
			// OnRemovePassenger script hook.
			s.smartPassengerBoarded(ctx, baseMotion, passengerGUID, seatID, false)
			if passengerMotion != nil {
				s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.luaMotionCreature(baseMotion), s.luaMotionCreature(passengerMotion))
			}
		}
		if exitMotion == nil && passengerMotion != nil {
			exitMotion = passengerMotion
			exitX, exitY, exitZ, exitO = px, py, pz, po
			s.motionMu.Lock()
			exitMapID, exitInstanceID, exitPhase = passengerMotion.Map, passengerMotion.InstanceID, passengerMotion.PhaseMask
			s.motionMu.Unlock()
		}
	}
	if removed {
		if motion := s.findCreatureMotion(mapID, instanceID, passengerGUID); motion != nil {
			s.motionMu.Lock()
			motion.VehicleGUID = 0
			motion.VehicleSeat = -1
			motion.Moving = false
			s.motionMu.Unlock()
		}
		// Unit::_ExitVehicle (Unit.cpp:13202-13210): the seat freed
		// above, the board root clears unless a MOD_ROOT aura or the
		// movement template holds it, and exactly one
		// SMSG_SPLINE_MOVE_UNROOT goes out — via SetRooted for a
		// non-stunned passenger, via the _ExitVehicle arm when
		// stunned — ahead of the exit-position relocate below, as in C++.
		s.unrootExitingCreaturePassenger(exitMotion)
		if exitMotion != nil {
			// Unit::_ExitVehicle (Unit.cpp:13215-13249): the dying
			// passenger relocates to the exit position (base position
			// + ModifyVehiclePassengerExitPos + seat addon, captured
			// above) and, when it cannot fly and the exit Z plus the
			// base's collision height is above the ground, falls to
			// it on a SetFall spline (EVENT_VEHICLE_EXIT) instead of
			// hanging at the seat-offset position in mid-air. Without
			// a fall the move rides the teleport broadcast, as in the
			// Lua ExitVehicle arm. The launch lifts the Go-side dead
			// refusal: MotionMaster::MoveFall has no dead gate
			// (MotionMaster.cpp:919-955).
			s.motionMu.Lock()
			exitMotion.VehicleGUID = 0
			exitMotion.VehicleSeat = -1
			exitMotion.Moving = false
			exitMotion.X, exitMotion.Y, exitMotion.Z, exitMotion.Orientation = exitX, exitY, exitZ, exitO
			s.motionMu.Unlock()
			if !s.fallAfterVehicleExitAllowDead(exitMapID, exitInstanceID, baseGUID, exitMotion, true) {
				_, nearby := buildTeleportMovementPackets(passengerGUID, movementInfo{Time: s.gameTimeMilliseconds(), X: exitX, Y: exitY, Z: exitZ, Orientation: exitO})
				s.broadcastCreatureTeleportMovement(exitMapID, exitInstanceID, passengerGUID, exitX, exitY, exitZ, exitX, exitY, nearby, exitPhase)
			}
		}
		// Unit::_ExitVehicle tail (Unit.cpp:13254-13256): a minion
		// vehicle base owned by the exiting passenger despawns 1ms
		// after the exit. The Lua ExitVehicle arm and the session
		// exitVehicle run this leg through exitVehicleTail; this
		// server-side unseat is the third _ExitVehicle caller and
		// carried only the accessory half below.
		if exitMotion != nil && tailBase != nil && tailBase.IsMinion && tailBase.OwnerGUID == passengerGUID {
			bmap, binst, bguid := tailBase.Map, tailBase.InstanceID, tailBase.GUID
			time.AfterFunc(time.Millisecond, func() {
				s.despawnCreatureMotion(context.Background(), bmap, binst, bguid)
			})
		}
		if exitMotion != nil && exitMotion.VehicleAccessoryMinion {
			// Unit::_ExitVehicle tail (Unit.cpp:13258-13266): a minion
			// accessory unsummons (UnSummon(2000)) when the base is
			// alive — the 2s delayed expiry, shared with the
			// evade-reinstall and respawn eject paths. The dead-base
			// branch is skipped per the header: the passenger is
			// already dying. Base liveness mirrors exitVehicleTail's
			// dead test (Health 0 or a non-ALIVE DeathState; a player
			// base via its session); an unresolvable base skips the
			// tail — its kit-drop already ran it through
			// exitCreatureVehiclePassengers.
			baseDead := false
			baseKnown := false
			if tailBase != nil {
				baseDead = tailBase.Health == 0 || tailBase.DeathState != creatureDeathAlive
				baseKnown = true
			} else if baseSess := s.findSessionByGUID(baseGUID); baseSess != nil && baseSess.player != nil {
				baseDead = baseSess.player.Health == 0
				baseKnown = true
			}
			if baseKnown && !baseDead {
				s.unsummonEjectedVehicleAccessory(exitMotion, true)
			}
		}
	}
	return removed
}

// exitDeadPlayerBasePassengers mirrors Vehicle::RemoveAllPassengers
// (Vehicle.cpp:231-257) for a dying player base: every passenger casts a
// SPELL_AURA_CONTROL_VEHICLE aura on the base (Vehicle.cpp:256-257) and
// RemoveAllAurasOnDeath strips it (Unit.cpp:4353-4372), whose remove leg
// (SpellAuraEffects.cpp:2987-3008) runs caster->_ExitVehicle() — but Go
// models no ride aura for creature passengers and a player passenger
// may board aura-less through Lua, so the kit is swept explicitly after
// the death aura strip: player passengers ride the session exitVehicle,
// creature passengers ride exitCreatureVehiclePassengers with
// baseJustDied=true (the base is JUST_DIED while the strip runs,
// Unit.cpp:8903/8921). A player base fires no OnRemovePassenger per the
// C++ TYPEID_UNIT gate — the creature helper skips the fire when no base
// motion exists.
func (s *Server) exitDeadPlayerBasePassengers(ctx context.Context, mapID, instanceID uint32, playerGUID uint64) {
	if s == nil || playerGUID == 0 {
		return
	}
	kit := s.getVehicleKit(mapID, instanceID, playerGUID)
	if kit == nil {
		return
	}
	// Vehicle::RemoveAllPassengers (Vehicle.cpp:253): the
	// CONTROL_VEHICLE auras on the base go first; any the death strip
	// already took make this a no-op, and the sweep below exits the
	// aura-less remainder.
	s.stripVehicleControlAuras(mapID, instanceID, playerGUID)
	for _, pg := range kit.seatedPassengerGUIDs() {
		if ps := s.findSessionByGUID(pg); ps != nil && ps.player != nil {
			ps.exitVehicle(ctx)
		}
	}
	s.exitCreatureVehiclePassengers(mapID, instanceID, kit, true, nil)
}

// fallAfterVehicleExitAllowDead mirrors the Unit::_ExitVehicle fall leg
// (Unit.cpp:13238-13249) for a creature passenger leaving a base through
// the server-side eject paths: a creature that cannot fly falls from the
// exit position to the ground on a SetFall spline (EVENT_VEHICLE_EXIT,
// id 1008) when the exit Z plus the base's collision height is above the
// water-or-ground level, reusing the Lua ExitVehicle leg's helpers. It
// reports whether a fall spline launched, so the caller can broadcast the
// exit-position teleport when no fall runs, as the Lua ExitVehicle arm
// does. allowDead lifts the Go-side Health==0 refusal in the launch:
// the dying-passenger leg (Unit::setDeathState, Unit.cpp:8915-8916)
// passes true because the JUST_DIED _ExitVehicle fall launches
// (MotionMaster::MoveFall has no dead gate, MotionMaster.cpp:919-955),
// and the eject/kit-drop callers pass true too — C++ _ExitVehicle falls
// a seated corpse, and the lift is harmless when none is seated: the
// kill funnels unseat a dying passenger at death time (session via
// kill.go onCreatureKilled, the rest via clearCreatureDeathState).
// Root/stun/not-move-aura and drop <0.1 still refuse, as in C++.
func (s *Server) fallAfterVehicleExitAllowDead(mapID, instanceID uint32, baseGUID uint64, motion *creatureMotion, allowDead bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	x, y, z := motion.X, motion.Y, motion.Z
	canFly := motion.CanFly || motion.Flying
	s.motionMu.Unlock()
	if canFly {
		return false
	}
	height := z + s.vehicleBaseCollisionHeight(mapID, instanceID, baseGUID)
	level, ground := s.mapWaterOrGroundLevel(mapID, x, y, height, terrainDefaultCollisionHeight)
	if level > terrainInvalidHeight && height > level {
		return s.launchCreatureFallSplineAllowDead(motion, x, y, ground, movementInformVehicleExit, allowDead)
	}
	return false
}

// creatureVehicleExitPosition resolves a creature passenger's exit
// position for the server-side eject: the vehicle BASE position with the
// passenger's orientation, then the ModifyVehiclePassengerExitPos
// override, then the seat addon's Offset/Dest transform.
// Reference: Unit::_ExitVehicle (Unit.cpp:13215-13234). The Lua
// ExitVehicle arm (lua_creature_events.go) runs the same three legs; the
// player arm (applyVehicleExitPosition) is session-bound and
// player-base-only, so the creature leg mirrors the Lua arm here and
// shares its addon math (applyVehicleSeatExitAddon). The base is the
// motion the caller already resolved — live, or the departing motion a
// despawn/prune kit-drop stands in with (removeVehicleKitWithBase):
// C++ drops the kit while the base is still in the world
// (Unit.cpp:9789), so the departing motion's last position is the exit
// source there. The addon is read before the caller frees the seat:
// after RemovePassenger the lookup finds nothing (Unit.cpp:13193). A base that does not resolve on the
// passenger's map/instance keeps the passenger's own position, which
// the passenger sync keeps at the base while seated.
func (s *Server) creatureVehicleExitPosition(baseGUID uint64, motion, baseMotion *creatureMotion) (x, y, z, o float32) {
	if s == nil || motion == nil {
		return 0, 0, 0, 0
	}
	s.motionMu.Lock()
	x, y, z, o = motion.X, motion.Y, motion.Z, motion.Orientation
	entry := motion.Entry
	guid := motion.GUID
	if baseMotion != nil {
		x, y, z = baseMotion.X, baseMotion.Y, baseMotion.Z
	}
	s.motionMu.Unlock()
	if baseMotion == nil {
		if baseSess := s.findSessionByGUID(baseGUID); baseSess != nil && baseSess.player != nil {
			x, y, z = baseSess.player.X, baseSess.player.Y, baseSess.player.Z
		}
	}
	if exit, ok := vehiclePassengerExitPosOverrides[entry]; ok {
		x, y, z, o = exit[0], exit[1], exit[2], exit[3]
	}
	return applyVehicleSeatExitAddon(x, y, z, o, s.vehicleSeatAddonForPassenger(baseGUID, guid))
}

// exitCreatureVehiclePassengers bridges the Unit::_ExitVehicle
// exit-position (Unit.cpp:13215-13234) and tail (Unit.cpp:13252-13266)
// legs for creature passengers leaving a base: a
// minion accessory (UNIT_MASK_ACCESSORY) dies with a just-died base
// (Unit.cpp:13261-13262) or unsummons 2000ms after the exit when the
// base is alive or a corpse (Unit.cpp:13265), the exitVehicleTail
// twin, while a non-minion accessory simply unseats and stays in the
// world at the exit position. baseJustDied is true only
// for the death-time eject (clearCreatureAurasOnDeath, the
// RemoveAllAurasOnDeath twin, which runs while the base is still
// JUST_DIED); kit drops (removeVehicleKit, the RemoveFromWorld
// twin) always pass false — a dead base there is CORPSE, never
// JUST_DIED (Creature.cpp:2115 promotes after the strip). The base
// motion cannot tell the phases apart — Health 0 reads dead in
// both — so the caller passes the phase. Player seats are
// untouched: the player eject/logout arms own those sessions.
func (s *Server) exitCreatureVehiclePassengers(mapID, instanceID uint32, kit *VehicleKit, baseJustDied bool, departingBase *creatureMotion) {
	if s == nil || kit == nil {
		return
	}
	// Vehicle::Uninstall (Vehicle.cpp:123) removes all passengers before
	// OnUninstall fires, and each RemovePassenger fires OnRemovePassenger
	// for creature bases (Vehicle.cpp:538-539); a player base stays silent
	// per the C++ TYPEID_UNIT gate, so a nil base object skips the fire.
	// departingBase is the base motion when it was already deleted
	// (despawn/prune kit-drop): the live lookup misses, so the departing
	// motion stands in for the base object, as C++ fires the hook while
	// the base is still in the world.
	var vehicleObj *scripting.Object
	var baseMotion *creatureMotion
	if base := s.findVehicleBaseMotion(mapID, instanceID, kit.VehicleGUID); base != nil {
		baseMotion = base
		vehicleObj = s.luaMotionCreature(base)
	} else if departingBase != nil {
		baseMotion = departingBase
		vehicleObj = s.luaMotionCreature(departingBase)
	}
	for _, guid := range kit.seatedPassengerGUIDs() {
		if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
			// A live base's players eject through the session arm
			// (exitVehicle fires ev6 itself while the base motion
			// still resolves) — including the no-aura boardings
			// (Lua Vehicle:AddPassenger) the death aura strip
			// never reaches: RemoveAllPassengers (Vehicle.cpp:
			// 231-257) removes CONTROL_VEHICLE auras, but a
			// passenger with no 236 aura has nothing to strip, so
			// skipping here stranded them seated on a dead base
			// with no ev6. The 236-boarded are already out by the
			// time this sweep runs (the strip's remove leg exits
			// them first), so this is a no-op for them, not a
			// second fire. A departing base's players have no
			// other eject — the kit-drop is their _ExitVehicle, so
			// the seat frees first (Vehicle.cpp:518), ev6 fires on
			// the departing base (:538-539), and the session tail
			// runs with its own fire arm no-op'd (seat gone, kit
			// deregistered, base motion deleted).
			if departingBase == nil {
				sess.exitVehicle(context.Background())
				continue
			}
			seatID, seatInfo, wasUnselectable, ok := kit.RemovePassenger(guid)
			if !ok {
				continue
			}
			// Vehicle::RemovePassenger (Vehicle.cpp:512-514, :517-518,
			// :533): the kit-drop is the passenger's _ExitVehicle,
			// but the session tail below no-ops its own RemovePassenger
			// legs (seat gone, kit deregistered, base motion deleted),
			// so the flag restore, charm drop, and parachute run here,
			// ahead of the hooks.
			sess.applyVehicleSeatNotSelectable(seatInfo, nil, wasUnselectable)
			if seatInfo != nil && seatInfo.CanControl() && !kit.IsPlayer {
				sess.clearVehicleCharmState(context.Background(), kit.VehicleGUID)
				sess.sendClientControl(kit.VehicleGUID, false)
				sess.sendVehiclePetSpells(context.Background(), 0, 0, nil)
			}
			sess.castVehicleExitParachute(context.Background(), kit.VehicleGUID)
			if vehicleObj != nil {
				// Vehicle::RemovePassenger (Vehicle.cpp:536-539):
				// the AI PassengerBoarded(false) call precedes the
				// OnRemovePassenger script hook.
				s.smartPassengerBoarded(context.Background(), baseMotion, guid, seatID, false)
				s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, vehicleObj, sess.luaPlayer())
			}
			sess.exitVehicle(context.Background())
			continue
		}
		motion := s.findCreatureMotion(mapID, instanceID, guid)
		if motion == nil {
			// Passenger resolves to neither session nor motion (a
			// stale seat: the unit left the world without an exit
			// leg). C++ RemoveAllPassengers still clears the seat —
			// the aura strip reaches the caster object regardless —
			// so free the bookkeeping entry instead of leaving the
			// seat occupied forever; there are no VehicleGUID stamps
			// left to clear and no passenger object for ev6, but the
			// SmartAI passenger-removed event needs only the GUID.
			if seatID, _, _, ok := kit.RemovePassenger(guid); ok {
				if s.Logger != nil {
					s.Logger.Error("stale vehicle seat passenger has no unit", "baseGUID", kit.VehicleGUID, "seat", seatID, "passengerGUID", guid)
				}
				if baseMotion != nil {
					s.smartPassengerBoarded(context.Background(), baseMotion, guid, seatID, false)
				}
			}
			continue
		}
		// Unit::_ExitVehicle (Unit.cpp:13215-13234): the exit position
		// is the vehicle base position with the passenger's
		// orientation, then the ModifyVehiclePassengerExitPos
		// override, then the seat addon's Offset/Dest transform.
		// Captured BEFORE the seat frees below (Unit.cpp:13193):
		// after RemovePassenger the addon lookup finds nothing.
		// Until now the passenger kept its last relocated
		// (seat-offset) position and orientation through the eject.
		exitX, exitY, exitZ, exitO := s.creatureVehicleExitPosition(kit.VehicleGUID, motion, baseMotion)
		// Unit::_ExitVehicle (Unit.cpp:13196) frees the seat first —
		// Vehicle::RemovePassenger resets it (Vehicle.cpp:518)
		// before the OnRemovePassenger hook (:538-539) — so a kit
		// that survives the exit (a dead base's kit, dropped only at
		// RemoveFromWorld) does not keep listing the departed
		// passenger; the resetVehicleKitOnRespawn twin already drops
		// stale seats the same way.
		seatID, seatInfo, wasUnselectable, seatOK := kit.RemovePassenger(guid)
		// Vehicle::RemovePassenger (Vehicle.cpp:512-514, :533): the
		// NOT_SELECTABLE flag restores and a flying passenger is
		// handed the parachute spell, ahead of the hooks below.
		s.clearCreatureVehicleNotSelectable(motion, seatInfo, wasUnselectable)
		s.castCreatureVehicleExitParachute(context.Background(), kit.VehicleGUID, motion)
		if vehicleObj != nil && seatOK {
			// Vehicle::RemovePassenger (Vehicle.cpp:536-539): the
			// AI PassengerBoarded(false) call precedes the
			// OnRemovePassenger script hook. A seat already freed
			// fires nothing: C++ asserts the seat exists, and the
			// kit-drop sweep already fired ev6 for it.
			s.smartPassengerBoarded(context.Background(), baseMotion, guid, seatID, false)
			s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, vehicleObj, s.luaMotionCreature(motion))
		}
		// Unit::_ExitVehicle (Unit.cpp:13202-13210): the seat freed
		// above, the board root clears unless a MOD_ROOT aura or the
		// movement template holds it, and exactly one
		// SMSG_SPLINE_MOVE_UNROOT goes out — via SetRooted for a
		// non-stunned passenger, via the _ExitVehicle arm when
		// stunned — ahead of the exit-position relocate below, as in C++.
		s.unrootExitingCreaturePassenger(motion)
		// The exit position lands here, before the tail below, so the
		// fall spline launches from it (Unit.cpp:13238-13249) and the
		// corpse of a just-died accessory rests at it (:13261-13262).
		s.motionMu.Lock()
		motion.X, motion.Y, motion.Z, motion.Orientation = exitX, exitY, exitZ, exitO
		phase := motion.PhaseMask
		s.motionMu.Unlock()
		if motion.VehicleAccessoryMinion {
			// Unit::_ExitVehicle (Unit.cpp:13258-13266): a minion
			// accessory dies with a JUST_DIED base and unsummons
			// (UnSummon(2000)) on any other exit. The two call
			// sites observe different phases: the death-time eject
			// runs while the base is still JUST_DIED —
			// Unit::setDeathState sets JUST_DIED before the strip
			// (Unit.cpp:8903/8921), and Creature::setDeathState
			// promotes to CORPSE only after (Creature.cpp:2115) —
			// so baseJustDied is true there and the accessory
			// dies. A kit drop always observes CORPSE or a live
			// base, so baseJustDied is false and the accessory
			// takes the 2s unsummon.
			if baseJustDied {
				// No fall spline here: C++ launches it in _ExitVehicle
				// (Unit.cpp:13238-13249) and the JUST_DIED arm then
				// clears the motion master (Unit.cpp:8927-8940), so the
				// spline never runs — the corpse stays at the exit
				// position. The move there rides the teleport
				// broadcast, as in the Lua ExitVehicle arm.
				_, nearby := buildTeleportMovementPackets(guid, movementInfo{Time: s.gameTimeMilliseconds(), X: exitX, Y: exitY, Z: exitZ, Orientation: exitO})
				s.broadcastCreatureTeleportMovement(mapID, instanceID, guid, exitX, exitY, exitZ, exitX, exitY, nearby, phase)
				s.applyCreatureDeathState(context.Background(), motion, creatureDeathJustDied)
			} else {
				// The kit is dropped, so the passenger has exited:
				// unseat now and let the unsummon ride the 2s delay
				// instead of expiring at once.
				s.motionMu.Lock()
				motion.VehicleGUID = 0
				motion.VehicleSeat = -1
				motion.Moving = false
				s.motionMu.Unlock()
				// Vehicle::RemovePassenger (Vehicle.cpp:518-529): the
				// transport leg runs here, after the seat frees and
				// before the fall below.
				s.inheritOrResetCreatureVehicleTransport(mapID, instanceID, motion, kit.VehicleGUID)
				// Unit::_ExitVehicle (Unit.cpp:13238-13249): the fall
				// spline launches before the 2s unsummon, as in C++,
				// so the accessory falls for its remaining lifetime.
				// The launch lifts the dead refusal (see the
				// fallAfterVehicleExitAllowDead twin): C++ _ExitVehicle
				// falls a seated corpse. Without a fall the move to the
				// exit position rides the teleport broadcast, as in the
				// Lua ExitVehicle arm.
				if !s.fallAfterVehicleExitAllowDead(mapID, instanceID, kit.VehicleGUID, motion, true) {
					_, nearby := buildTeleportMovementPackets(guid, movementInfo{Time: s.gameTimeMilliseconds(), X: exitX, Y: exitY, Z: exitZ, Orientation: exitO})
					s.broadcastCreatureTeleportMovement(mapID, instanceID, guid, exitX, exitY, exitZ, exitX, exitY, nearby, phase)
				}
				s.unsummonEjectedVehicleAccessory(motion, true)
			}
			continue
		}
		s.motionMu.Lock()
		motion.VehicleGUID = 0
		motion.VehicleSeat = -1
		motion.Moving = false
		s.motionMu.Unlock()
		// Vehicle::RemovePassenger (Vehicle.cpp:518-529): the
		// transport leg runs here, after the seat frees and
		// before the fall below.
		s.inheritOrResetCreatureVehicleTransport(mapID, instanceID, motion, kit.VehicleGUID)
		// Unit::_ExitVehicle (Unit.cpp:13238-13249): a ground creature
		// ejected mid-air falls to the ground on a SetFall spline
		// instead of hanging at the exit position in the air. The
		// launch lifts the dead refusal (see the
		// fallAfterVehicleExitAllowDead twin): C++ _ExitVehicle falls
		// a seated corpse. Without a fall the move to the exit
		// position rides the teleport broadcast, as in the Lua
		// ExitVehicle arm.
		if !s.fallAfterVehicleExitAllowDead(mapID, instanceID, kit.VehicleGUID, motion, true) {
			_, nearby := buildTeleportMovementPackets(guid, movementInfo{Time: s.gameTimeMilliseconds(), X: exitX, Y: exitY, Z: exitZ, Orientation: exitO})
			s.broadcastCreatureTeleportMovement(mapID, instanceID, guid, exitX, exitY, exitZ, exitX, exitY, nearby, phase)
		}
	}
	// Vehicle NPC-flag lifecycle (Vehicle.cpp:508-509, :825-832): the
	// sweep freed every usable seat, so the base's spell-click flag is
	// restored; a departing base resolves to no motion and no-ops.
	// While the kit is uninstalling the sync itself refuses, so the
	// kit-drop sweep cannot restore a flag RemoveVehicleKit is about
	// to clear (Unit.cpp:12072).
	s.syncVehicleBaseNPCFlag(mapID, instanceID, kit.VehicleGUID)
}

// syncCreatureVehiclePassengers moves a creature base's passengers with it.
// Reference: Map::CreatureRelocation (Map.cpp:1136) and
// Map::MoveAllCreaturesInMoveList (Map.cpp:1294) — every creature
// relocation fans out through Vehicle::RelocatePassengers
// (Vehicle.cpp:554-578), and Unit::UpdateOrientation/UpdateHeight do
// the same for turn/height-only moves (Unit.cpp:13438-13446). The
// player-packet path already does this (movement.go), but creature
// bases move server-side (AI step, Lua Teleport, spell teleport) and
// no creaturemotion path called relocatePassengers, so a passenger's
// server coordinates stayed at the boarding point while the base
// wandered, chased, or teleported away. The kit's canonical position
// tracks the motion for the same reason: createVehicleKit never seeds
// it, and only the player-packet path called setPosition, so a
// creature base's kit sat at 0,0,0. Transport-riding bases stay out:
// their passengers relocate through the transport arm (transports.go).
// A base riding a vehicle keeps syncing: its TransportGUID is the
// stamped vehicle base (VehicleJoinEvent :865-869), not a real transport.
func (s *Server) syncCreatureVehiclePassengers(motion *creatureMotion) {
	if s == nil || motion == nil || (motion.TransportGUID != 0 && motion.VehicleGUID == 0) {
		return
	}
	kit := s.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID)
	if kit == nil {
		return
	}
	// Vehicle::Install (Vehicle.cpp:78-82) fires OnInstall when a creature
	// base enters the world; Go kits materialize without an AddToWorld
	// twin, so the first passenger sync — which every vehicle base's step
	// path funnels through, after motionMu is released — fires it once.
	// C++ order is AIM_Initialize -> Reset -> InstallAllAccessories
	// (Creature.cpp:1084-1085) before Install (Creature.cpp:297-298), so
	// the accessories install first and OnInstall observes them seated;
	// the latch is claimed before the install so a concurrent sync
	// cannot double-fire.
	fireInstall := false
	kit.mu.Lock()
	if !kit.InstallEventFired {
		kit.InstallEventFired = true
		fireInstall = true
	}
	kit.mu.Unlock()
	s.installVehicleAccessories(context.Background(), motion, kit)
	if fireInstall {
		s.triggerVehicleEvent(scripting.VehicleEventOnInstall, s.luaMotionCreature(motion))
	}
	kit.setPosition(motion.X, motion.Y, motion.Z, motion.Orientation)
	s.relocatePassengers(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.Orientation)
}

// relocatePassengers updates global coordinates for all passengers on vehicle.
// Reference: Vehicle::RelocatePassengers (Vehicle.cpp:554-578).
// The C++ fan-out does not stop at coordinates: each passenger's
// UpdatePosition runs Map::PlayerRelocation (Map.cpp:1086-1112), which
// sends UpdatePositionData and refreshes object visibility, and the
// passenger's own position tick then picks up zone/area (the 1s
// ZONE_UPDATE_INTERVAL timer, Player.cpp:1218-1242) and area exploration
// (Player::UpdatePosition, Player.cpp:6472-6480). Go has no per-tick
// player update, so the follow-ups ride here: zone/area (throttled to
// 1s inside updateZoneAndArea, matching the C++ interval), duel bounds
// (the driver arm in movement.go already runs both for the mover), and
// the >30-unit nearby-object stream (the mover arm in movement.go and
// the transport arm in transports.go both stream at that threshold;
// vehicle passengers are excluded from the mover stream, so without
// this a carried passenger's own client never learns the new
// neighbourhood). The mover's own arms still run after this call and
// are idempotent under the throttle, so a driver seated on its own
// vehicle is not double-processed.
func (s *Server) relocatePassengers(mapID, instanceID uint32, vehicleGUID uint64, transX, transY, transZ, transO float32) {
	s.relocatePassengersVisited(mapID, instanceID, vehicleGUID, transX, transY, transZ, transO, map[uint64]bool{})
}

// relocatePassengersVisited is relocatePassengers with the cycle guard
// the nested fan-out needs: a passenger that is itself a vehicle base
// relocates its own passengers from its new position
// (Map::PlayerRelocation / CreatureRelocation re-fan-out,
// Map.cpp:1094-1095, :1135-1136), and a stale seat cycle must not
// recurse forever where C++'s boarding guards made it unreachable.
func (s *Server) relocatePassengersVisited(mapID, instanceID uint32, vehicleGUID uint64, transX, transY, transZ, transO float32, visited map[uint64]bool) {
	if s == nil || vehicleGUID == 0 || visited[vehicleGUID] {
		return
	}
	visited[vehicleGUID] = true
	kit := s.getVehicleKit(mapID, instanceID, vehicleGUID)
	if kit == nil {
		return
	}

	// Snapshot in seat-id order (the C++ SeatMap walk,
	// Vehicle.cpp:562) before any UpdatePosition runs
	// (Vehicle.cpp:558-576), carrying the seat attachment as the
	// fallback offset only.
	kit.mu.RLock()
	type passPos struct {
		guid             uint64
		attX, attY, attZ float32
		attO             float32
	}
	var passengers []passPos
	for _, id := range kit.sortedSeatIDsLocked() {
		seat := kit.Seats[id]
		if seat == nil || seat.IsEmpty() {
			continue
		}
		pp := passPos{guid: seat.Passenger.GUID}
		if seat.SeatInfo != nil {
			pp.attX = seat.SeatInfo.AttachmentOffsetX
			pp.attY = seat.SeatInfo.AttachmentOffsetY
			pp.attZ = seat.SeatInfo.AttachmentOffsetZ
		}
		if seat.SeatAddon != nil {
			pp.attO = seat.SeatAddon.SeatOrientationOffset
		}
		passengers = append(passengers, pp)
	}
	kit.mu.RUnlock()

	for _, pp := range passengers {
		// Vehicle::RelocatePassengers (Vehicle.cpp:564-571) resolves
		// the passenger on the base's map (ObjectAccessor::GetUnit)
		// and transforms the passenger's LIVE transport position
		// (m_movementInfo.transport.pos), not the seat attachment:
		// a passenger who turned or shifted in the seat keeps that
		// offset instead of snapping back to the attachment on
		// every base move. The attachment is the fallback when the
		// transport stamp does not name this base (a seat stamped
		// before the transport fields existed).
		var x, y, z, o float32
		moved := false
		if sess := s.findSessionByGUID(pp.guid); sess != nil && sess.player != nil {
			if sess.player.Map != mapID || sess.player.InstanceID != instanceID {
				continue
			}
			offX, offY, offZ, offO := pp.attX, pp.attY, pp.attZ, pp.attO
			if sess.player.TransportGUID == vehicleGUID {
				offX, offY, offZ, offO = sess.player.TransportX, sess.player.TransportY, sess.player.TransportZ, sess.player.TransportO
			}
			x, y, z, o = CalculatePassengerPosition(transX, transY, transZ, transO, offX, offY, offZ, offO)
			sess.player.X, sess.player.Y, sess.player.Z, sess.player.Orientation = x, y, z, o
			moved = true
			if sess.worldReady.Load() {
				sess.updateZoneAndArea(context.Background(), false)
				sess.checkDuelBounds()
				dx := float64(x - sess.lastStreamX)
				dy := float64(y - sess.lastStreamY)
				if dx*dx+dy*dy > 30*30 {
					sess.streamNearbyObjects(context.Background())
				}
			}
		} else if motion := s.findCreatureMotion(mapID, instanceID, pp.guid); motion != nil {
			offX, offY, offZ, offO := pp.attX, pp.attY, pp.attZ, pp.attO
			s.motionMu.Lock()
			if motion.TransportGUID == vehicleGUID {
				offX, offY, offZ, offO = motion.TransportX, motion.TransportY, motion.TransportZ, motion.TransportO
			}
			s.motionMu.Unlock()
			x, y, z, o = CalculatePassengerPosition(transX, transY, transZ, transO, offX, offY, offZ, offO)
			s.relocateCreaturePassenger(mapID, instanceID, pp.guid, x, y, z, o)
			moved = true
		}
		if moved {
			s.relocatePassengersVisited(mapID, instanceID, pp.guid, x, y, z, o, visited)
		}
	}
}

// relocateCreaturePassenger moves a creature passenger with its base.
// Reference: Vehicle::RelocatePassengers (Vehicle.cpp:554-578) resolves
// every seat through ObjectAccessor::GetUnit, not players only, so a
// creature passenger's UpdatePosition follows the base; accessories
// and Lua-boarded creatures ride this arm on every base move.
// Creatures carry no zone/duel/stream state, so only the coords move,
// plus a MonsterMoveStop at the new position (the
// instantaneous-reposition twin the Lua Teleport bridge uses) so nearby
// clients learn the new spot. Locking: findSessionByGUID releases
// sessionsMu before this runs, and motionMu is released before the
// broadcast takes sessionsMu, so the two locks never nest.
func (s *Server) relocateCreaturePassenger(mapID, instanceID uint32, guid uint64, x, y, z, o float32) {
	if s == nil {
		return
	}
	s.motionMu.Lock()
	motion := s.findCreatureMotionLocked(mapID, instanceID, guid)
	if motion == nil {
		s.motionMu.Unlock()
		return
	}
	motion.X, motion.Y, motion.Z, motion.Orientation = x, y, z, o
	phase := motion.PhaseMask
	transportGUID := motion.TransportGUID
	s.motionMu.Unlock()
	s.broadcastMonsterMoveStopInInstance(mapID, instanceID, guid, x, y, z, phase, transportGUID)
}

// sendPlayerVehicleData broadcasts SMSG_PLAYER_VEHICLE_DATA (0x4A7).
// Reference: Unit.cpp:8325-8328 & SpellAuraEffects.cpp:5026-5029.
func (s *session) sendPlayerVehicleData(vehicleID uint32) {
	if s == nil || s.player == nil {
		return
	}
	buf := protocol.NewBuffer(12)
	buf.WritePackedGUID(s.playerGUID)
	buf.WriteU32(vehicleID)
	_ = s.write(uint16(protocol.OpcodeSMSG_PLAYER_VEHICLE_DATA), buf.Bytes(), true)
	if s.server != nil {
		s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_PLAYER_VEHICLE_DATA), buf.Bytes())
	}
}

// sendClientControl sends SMSG_CLIENT_CONTROL_UPDATE (0x159).
// Reference: Player::SetClientControl (Player.cpp:24256-24260).
func (s *session) sendClientControl(targetGUID uint64, allowMove bool) {
	if s == nil || s.conn == nil {
		return
	}
	buf := protocol.NewBuffer(10)
	buf.WritePackedGUID(targetGUID)
	if allowMove {
		buf.WriteU8(1)
	} else {
		buf.WriteU8(0)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_CLIENT_CONTROL_UPDATE), buf.Bytes(), true)
}

// sendVehiclePetSpells generates SMSG_PET_SPELLS (0x179) with vehicle action bar.
// Reference: Player::VehicleSpellInitialize (Player.cpp:21183-21224).
func (s *session) sendVehiclePetSpells(ctx context.Context, vehicleGUID uint64, vehicleEntry uint32, spells []uint32) {
	if s == nil || s.conn == nil {
		return
	}
	if vehicleGUID == 0 {
		buf := protocol.NewBuffer(8)
		buf.WriteU64(0)
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
		return
	}

	buf := protocol.NewBuffer(64)
	buf.WriteU64(vehicleGUID)
	buf.WriteU16(0) // pet family (0 for all vehicles)
	// Duration (Player.cpp:21188): temp-summon timer for summoned vehicles;
	// Go has no summon-timer model on vehicle kits, and non-summoned vehicle
	// bases carry 0 in C++ too.
	buf.WriteU32(0)
	// React state (Player.cpp:21190): vehicle->GetReactState(), live from
	// the base motion when known (SetReactState can move it off the
	// REACT_AGGRESSIVE default, Creature::InitializeReactState).
	vehicleMotion := s.findCreatureMotion(vehicleGUID)
	reactState := uint8(2) // REACT_AGGRESSIVE
	if vehicleMotion != nil && vehicleMotion.ReactStateKnown {
		reactState = vehicleMotion.ReactState
	}
	buf.WriteU8(reactState)
	buf.WriteU8(0)      // command state
	buf.WriteU16(0x800) // disableActions (0x800 for all vehicles)

	// Player.cpp:21193-21208: the bar carries MAX_CREATURE_SPELLS (8)
	// creature spells packed with MAKE_UNIT_ACTION_BUTTON(spellId, i+8); the
	// last two of the 10 slots are always zero. Spells past index 7 never
	// reach the client in C++. An empty/invalid slot still carries the i+8
	// type byte (the u16(0)/u8(0)/u8(i+8) miss arm), not a bare zero; the
	// condition-fail arm shares that shape; the vehicle-spell condition
	// gate (ConditionMgr.cpp:1039-1053) sends that same miss arm for a
	// spell whose conditions fail — TDB 26091 carries 5
	// SourceTypeOrReferenceId 21 rows (Oculus drake spells
	// 49592/50253/50344 gated on Urom DONE via CONDITION_INSTANCE_INFO,
	// ICC abomination 71516 gated on item 49888 equipped), so the gate
	// is a real gap, not vacuous.
	for i := 0; i < 10; i++ {
		if i < 8 && i < len(spells) && spells[i] > 0 {
			if meets, err := s.meetVehicleSpellConditions(ctx, vehicleEntry, spells[i], vehicleGUID); err != nil || !meets {
				buf.WriteU32(uint32(i+8) << 24)
				continue
			}
			// Player.cpp:21210-21211: a passive vehicle spell is cast
			// on the vehicle itself, triggered, on every (re)send —
			// after the condition gate, like the charm path.
			if vehicleMotion != nil && s.server != nil && s.server.Data != nil {
				if spell, found, err := s.server.Data.Spell(spells[i]); err == nil && found && spell.Attributes&spellAttributePassive != 0 {
					s.server.castCreatureSpellTriggered(ctx, vehicleMotion, spells[i], vehicleGUID)
				}
			}
			buf.WriteU32(spells[i] | (uint32(i+8) << 24))
		} else if i < 8 {
			buf.WriteU32(uint32(i+8) << 24)
		} else {
			buf.WriteU32(0)
		}
	}

	buf.WriteU8(0) // extra spells count
	// Player.cpp:21222 writes vehicle->GetSpellHistory()->WritePacket<Pet>
	// here: the live cooldown count + per-entry (spell, category,
	// cooldown, category cooldown) in SpellHistory.cpp:203-237's shape
	// — the same tail the pet twin (sendPetSpells, pets.go) writes from
	// the motion's cooldown maps. The vehicle base is a creature motion,
	// so its history lives in SpellCooldowns / SpellCooldownCategories /
	// SpellCooldownCategoryEnds, pruned first like every creature
	// cooldown read. No live motion (or no player position) reads as
	// zero cooldowns, the old hardcoded shape.
	type vehicleCooldown struct {
		spell, category  uint32
		end, categoryEnd time.Time
	}
	cooldowns := make([]vehicleCooldown, 0)
	if s.player != nil && s.server != nil {
		now := time.Now()
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, vehicleGUID); motion != nil {
			s.server.pruneCreatureSpellCooldowns(motion, now)
			for spellID, end := range motion.SpellCooldowns {
				categoryID := motion.SpellCooldownCategories[spellID]
				cooldowns = append(cooldowns, vehicleCooldown{spell: spellID, category: categoryID, end: end, categoryEnd: motion.SpellCooldownCategoryEnds[spellID]})
			}
		}
		s.server.motionMu.Unlock()
		sort.Slice(cooldowns, func(i, j int) bool { return cooldowns[i].spell < cooldowns[j].spell })
		buf.WriteU8(uint8(len(cooldowns)))
		for _, cooldown := range cooldowns {
			buf.WriteU32(cooldown.spell)
			buf.WriteU16(uint16(cooldown.category))
			cooldownMs := petCooldownMilliseconds(cooldown.end, now)
			categoryMs := petCooldownMilliseconds(cooldown.categoryEnd, now)
			if cooldownMs == 0 {
				buf.WriteU32(0)
				buf.WriteU32(0)
			} else if categoryMs > 0 {
				buf.WriteU32(0)
				buf.WriteU32(categoryMs)
			} else {
				buf.WriteU32(cooldownMs)
				buf.WriteU32(0)
			}
		}
	} else {
		buf.WriteU8(0) // cooldowns count
	}

	_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
}

const (
	charmActCommand  uint8 = 0x07 // ACT_COMMAND (Unit.h: ActiveStates)
	charmActReaction uint8 = 0x06 // ACT_REACTION
	charmActDisabled uint8 = 0x81 // ACT_DISABLED
	charmActEnabled  uint8 = 0xC1 // ACT_ENABLED
	charmActPassive  uint8 = 0x01 // ACT_PASSIVE
)

// buildCharmActionBar is the CharmInfo::InitPetActionBar +
// InitCharmCreateSpells fold shared by sendCharmPetSpells and the
// charmed-creature set-action seed: the default command/reaction bar with
// the creature's own spells (MAX_SPELL_CHARM = 4) folded into the middle
// spell slots via AddSpellToActionBar (Unit.cpp:10053). It returns the bar
// and the _charmspells addlist (Player.cpp:21263-21271). autocast holds
// the motion's toggled-on autocast spells (CharmInfo::ToggleCreatureAutocast,
// Unit.cpp:10104): their addlist entries stay ACT_ENABLED on re-send.
func buildCharmActionBar(spells []uint32, spellFn func(uint32) (wotlk.Spell, bool), autocast map[uint32]bool, firstChain func(uint32) uint32) ([10]uint32, []uint32) {
	bar := [10]uint32{0x07000002, 0x07000001, 0x07000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x06000002, 0x06000001, 0x06000000}
	var charmSpells []uint32
	n := len(spells)
	if n > 4 {
		n = 4
	}
	for x := 0; x < n; x++ {
		spellID := spells[x]
		if spellID == 0 {
			continue
		}
		spell, found := spellFn(spellID)
		if !found {
			// No DBC row: CharmInfo::InitCharmCreateSpells still records the
			// charm spell as ACT_DISABLED and skips the action bar.
			charmSpells = append(charmSpells, spellID|(uint32(charmActDisabled)<<24))
			continue
		}
		if spell.Attributes&spellAttributePassive != 0 {
			charmSpells = append(charmSpells, spellID|(uint32(charmActPassive)<<24))
			continue
		}
		newState := charmActPassive
		if spell.AttributesEx&spellAttr1UnautocastableByPet == 0 { // SpellInfo::IsAutocastable (SpellInfo.cpp:1101)
			if spellNeedsExplicitUnitTarget(spell) {
				newState = charmActEnabled
			} else {
				newState = charmActDisabled
			}
		}
		// InitCharmCreateSpells flips the _charmspells addlist entry to
		// ACT_ENABLED for autocastable + explicit-target spells
		// (ToggleCreatureAutocast, Unit.cpp:10043); a later toggle
		// flips it either way (Unit.cpp:10104-10112), so when the
		// caller passes the live autocast set the addlist mirrors it
		// exactly — an explicit-target spell the player toggled off
		// reads ACT_DISABLED, not the initial ACT_ENABLED. A nil set
		// (no live motion) keeps the initial-state rule. The bar slot
		// itself carries newState.
		addState := charmActDisabled
		if autocast != nil {
			if autocast[spellID] {
				addState = charmActEnabled
			}
		} else if newState == charmActEnabled {
			addState = charmActEnabled
		}
		charmSpells = append(charmSpells, spellID|(uint32(addState)<<24))
		// AddSpellToActionBar (Unit.cpp:10053-10082): a new rank of a
		// chain already on the bar swaps the action in place, keeping
		// the slot type; else the first empty spell-type slot (the
		// middle four; IsActionBarForSpell admits
		// ACT_DISABLED/ENABLED/PASSIVE, Unit.h:594).
		placed := false
		if firstChain != nil {
			if first := firstChain(spellID); first != 0 {
				for j := 3; j < 7; j++ {
					if action := bar[j] & 0x00FFFFFF; action != 0 && firstChain(action) == first {
						bar[j] = spellID | (bar[j] & 0xFF000000)
						placed = true
						break
					}
				}
			}
		}
		if placed {
			continue
		}
		for j := 3; j < 7; j++ {
			if bar[j]&0x00FFFFFF == 0 {
				bar[j] = spellID | (uint32(newState) << 24)
				break
			}
		}
	}
	return bar, charmSpells
}

// charmAutocastSet indexes a motion's toggled-on autocast spells for
// the _charmspells addlist rebuild (CharmInfo::ToggleCreatureAutocast,
// Unit.cpp:10104).
func charmAutocastSet(motion *creatureMotion) map[uint32]bool {
	if motion == nil {
		return nil
	}
	set := make(map[uint32]bool, len(motion.AutocastSpells))
	for _, spellID := range motion.AutocastSpells {
		set[spellID] = true
	}
	return set
}

// buildPossessActionBar is the CharmInfo::InitEmptyActionBar +
// InitPossessCreateSpells fold (Unit.cpp:9967-10001): the attack command
// at slot 0, then the creature's own spells (MAX_CREATURE_SPELLS = 8) as
// ACT_PASSIVE — AddSpellToActionBar skips the COMMAND slot 0 and fills
// the first empty spell-type slot from preferredSlot = i % 10, so spell
// i lands at slot i+1. Passive spells are cast at possess time, never
// bar-added (Unit.cpp:9989-9991), and unknown spell ids are skipped
// (Unit.cpp:9988). The five no-InitEmptyActionBar entries (23575
// Mindless Abomination, 24783 Trained Rock Falcon, 27664/40281 Crashin'
// Thrashin' Racer, 28511 Eye of Acherus — Unit.cpp:9976-9984) keep the
// CharmInfo default bar (every slot ACT_DISABLED, action 0 —
// UnitActionBarEntry default ctor, Unit.h:587), so their spells land
// from slot 0 with no attack command.
func buildPossessActionBar(entry uint32, spells []uint32, spellFn func(uint32) (wotlk.Spell, bool), firstChain func(uint32) uint32) [10]uint32 {
	bar := [10]uint32{0x07000002, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000}
	switch entry {
	case 23575, 24783, 27664, 40281, 28511:
		for i := range bar {
			bar[i] = 0x81000000
		}
	}
	n := len(spells)
	if n > 8 {
		n = 8
	}
	for x := 0; x < n; x++ {
		spellID := spells[x]
		if spellID == 0 {
			continue
		}
		spell, found := spellFn(spellID)
		if !found {
			continue
		}
		if spell.Attributes&spellAttributePassive != 0 {
			continue
		}
		// AddSpellToActionBar (Unit.cpp:10053-10082): a new rank of a
		// chain already on the bar swaps the action in place, keeping
		// the slot type; else the first empty spell-type slot from
		// preferredSlot = x % 10.
		placed := false
		if firstChain != nil {
			first := firstChain(spellID)
			if first != 0 {
				for i := 0; i < 10; i++ {
					if !petSpellActionType(uint8(bar[i] >> 24)) {
						continue
					}
					if action := bar[i] & 0x00FFFFFF; action != 0 && firstChain(action) == first {
						bar[i] = spellID | (bar[i] & 0xFF000000)
						placed = true
						break
					}
				}
			}
		}
		if placed {
			continue
		}
		for i := 0; i < 10; i++ {
			j := (x + i) % 10
			if bar[j]&0x00FFFFFF == 0 && petSpellActionType(uint8(bar[j]>>24)) {
				bar[j] = spellID | (uint32(charmActPassive) << 24)
				break
			}
		}
	}
	return bar
}

// charmedActionBarSeed returns the bar a charm/possess re-send would
// carry for a wild creature: a player-rearranged bar when one is stored,
// else the freshly built bar for the creature's current charm type.
func (s *Server) charmedActionBarSeed(motion *creatureMotion) [10]uint32 {
	if motion == nil {
		return [10]uint32{}
	}
	if motion.CharmActionBarSet {
		return motion.CharmActionBar
	}
	// The builders iterate the fixed m_spells[] positionally
	// (Unit.cpp:9986, :10013); motion.Spells is the compacting load, so
	// a gapped template would shift preferred slots left of the bar
	// that was sent.
	indexedSpells := s.loadCreatureSpellsIndexed(context.Background(), motion.Entry)
	if motion.Possessed {
		return buildPossessActionBar(motion.Entry, indexedSpells[:], func(id uint32) (wotlk.Spell, bool) {
			if s == nil || s.Data == nil {
				return wotlk.Spell{}, false
			}
			spell, found, err := s.Data.Spell(id)
			if err != nil {
				return wotlk.Spell{}, false
			}
			return spell, found
		}, s.getFirstSpellInChain)
	}
	bar, _ := buildCharmActionBar(indexedSpells[:], func(id uint32) (wotlk.Spell, bool) {
		if s == nil || s.Data == nil {
			return wotlk.Spell{}, false
		}
		spell, found, err := s.Data.Spell(id)
		if err != nil {
			return wotlk.Spell{}, false
		}
		return spell, found
	}, charmAutocastSet(motion), s.getFirstSpellInChain)
	return bar
}

// initControllableGuardianCharmSpells is Guardian::InitStats'
// InitCharmCreateSpells leg (TemporarySummon.cpp:422-427): a
// controllable guardian with a player owner materializes its
// charm-shaped bar (InitPetActionBar + first MAX_SPELL_CHARM template
// spells), _charmspells list and explicit-target autocast seed at
// summon, and casts its passive charm spells triggered. Without it a
// first possess rebuilt the empty-bar shape (SetCharmedBy skips
// InitPossessCreateSpells when a CharmInfo exists, Unit.cpp:
// 11862-11868) and the guardian never autocast. The stored bar rides
// the charm/possess sends via CharmActionBarSet and survives uncharm
// with the rest of the guardian CharmInfo.
func (s *Server) initControllableGuardianCharmSpells(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	indexed := s.loadCreatureSpellsIndexed(ctx, motion.Entry)
	bar, _ := buildCharmActionBar(indexed[:], func(id uint32) (wotlk.Spell, bool) {
		if s.Data == nil {
			return wotlk.Spell{}, false
		}
		spell, found, err := s.Data.Spell(id)
		if err != nil {
			return wotlk.Spell{}, false
		}
		return spell, found
	}, nil, s.getFirstSpellInChain)
	var seed, passives []uint32
	if s.Data != nil {
		for x := 0; x < 4; x++ {
			spellID := indexed[x]
			if spellID == 0 {
				continue
			}
			spell, found, err := s.Data.Spell(spellID)
			if err != nil || !found {
				continue
			}
			if spell.Attributes&spellAttributePassive != 0 {
				passives = append(passives, spellID)
			} else if spell.AttributesEx&spellAttr1UnautocastableByPet == 0 &&
				spellNeedsExplicitUnitTarget(spell) {
				seed = append(seed, spellID)
			}
		}
	}
	s.motionMu.Lock()
	motion.CharmActionBar = bar
	motion.CharmActionBarSet = true
	motion.CharmSpellIDs = [4]uint32{indexed[0], indexed[1], indexed[2], indexed[3]}
	for _, spellID := range seed {
		known := false
		for _, sp := range motion.AutocastSpells {
			if sp == spellID {
				known = true
				break
			}
		}
		if !known {
			motion.AutocastSpells = append(motion.AutocastSpells, spellID)
		}
	}
	s.motionMu.Unlock()
	for _, spellID := range passives {
		s.castCreatureSpellTriggered(ctx, motion, spellID, motion.GUID)
	}
}

// setCharmedActionBarSpellState mirrors CharmInfo::SetSpellAutocast
// (Unit.cpp:10160): the bar slot carrying the spell flips to
// ACT_ENABLED/ACT_DISABLED. A toggle with no stored bar materializes
// the override from the current built bar, because C++ mutates live
// CharmInfo state — the next charm/possess re-send carries the flip
// even when the player never dragged a button.
func (s *Server) setCharmedActionBarSpellState(mapID, instanceID uint32, guid uint64, spellID uint32, enabled bool) {
	if s == nil || guid == 0 || spellID == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	motion := s.findCreatureMotionLocked(mapID, instanceID, guid)
	if motion == nil || !motion.Charmed || motionIsPet(motion) {
		return
	}
	bar := s.charmedActionBarSeed(motion)
	newType := uint32(charmActDisabled)
	if enabled {
		newType = uint32(charmActEnabled)
	}
	flipped := false
	for i := 0; i < 10 && !flipped; i++ {
		// IsActionBarForSpell (Unit.h:594) admits ACT_DISABLED/ENABLED/
		// PASSIVE; a command/reaction slot carrying the same action id
		// is not a spell button and must not flip.
		if bar[i]&0x00FFFFFF != spellID {
			continue
		}
		switch bar[i] >> 24 {
		case uint32(charmActEnabled), uint32(charmActDisabled), uint32(charmActPassive):
			bar[i] = spellID | (newType << 24)
			flipped = true
		}
	}
	// SetSpellAutocast with no matching slot is a no-op in C++
	// (Unit.cpp:10160-10170); materializing the seed anyway would
	// freeze the current bar shape as a player-rearranged override —
	// a guardian toggled under possess would keep the possess bar
	// into its next charm send.
	if flipped {
		motion.CharmActionBar = bar
		motion.CharmActionBarSet = true
	}
}

func (s *session) sendCharmPetSpells(creatureGUID uint64, spells []uint32, reactState, commandState uint8) {
	if s == nil || s.conn == nil || creatureGUID == 0 {
		return
	}
	buf := protocol.NewBuffer(64)
	buf.WriteU64(creatureGUID)
	buf.WriteU16(0)
	buf.WriteU32(0)
	buf.WriteU8(reactState)
	buf.WriteU8(commandState)
	buf.WriteU16(0)
	// Player::CharmSpellInitialize (Player.cpp:21226-21277): the bar starts as
	// the default pet command bar (CharmInfo::InitPetActionBar, Unit.cpp:9942 —
	// attack/follow/stay as ACT_COMMAND, four empty spell slots, three
	// reactions), then CharmInfo::InitCharmCreateSpells (Unit.cpp:10003) folds
	// the creature's own spells (MAX_SPELL_CHARM = 4) into the middle spell
	// slots via AddSpellToActionBar (Unit.cpp:10053).
	bar, charmSpells := buildCharmActionBar(spells, func(id uint32) (wotlk.Spell, bool) {
		if s.server == nil || s.server.Data == nil {
			return wotlk.Spell{}, false
		}
		spell, found, err := s.server.Data.Spell(id)
		if err != nil {
			return wotlk.Spell{}, false
		}
		return spell, found
	}, charmAutocastSet(s.findCreatureMotion(creatureGUID)), s.server.getFirstSpellInChain)
	// A player-rearranged bar (HandlePetSetAction SetActionBar on the
	// CharmInfo) replaces the rebuilt bar wholesale; the addlist above
	// still derives from the creature's spells, as C++ keeps _charmspells
	// apart from the action bar.
	if m := s.findCreatureMotion(creatureGUID); m != nil && m.CharmActionBarSet {
		bar = m.CharmActionBar
	}
	for i := 0; i < 10; i++ {
		buf.WriteU32(bar[i])
	}
	// The addlist: charm spells carrying an action, packed
	// (Player.cpp:21263-21271).
	buf.WriteU8(uint8(len(charmSpells)))
	for _, packed := range charmSpells {
		buf.WriteU32(packed)
	}
	buf.WriteU8(0) // cooldowns count
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
}

// sendCharmPetActionBar sends the charm bar for a PET target: like the
// possess arm, C++ Unit::SetCharmedBy skips InitCharmCreateSpells for pets,
// so Player::CharmSpellInitialize (Player.cpp:21226) sends the pet's stored
// action bar via CharmInfo::BuildActionBar. The _charmspells addlist stays
// zero for a pet (the ctor banks all four entries action-less and only
// InitCharmCreateSpells fills them), so the packet carries the stored bar
// plus zero addlist and cooldown counts under the live react/command bytes.
func (s *session) sendCharmPetActionBar(ctx context.Context, creatureGUID uint64, petID uint32, reactState, commandState uint8) {
	if s == nil || s.conn == nil || creatureGUID == 0 {
		return
	}
	buf := protocol.NewBuffer(64)
	buf.WriteU64(creatureGUID)
	buf.WriteU16(0)
	buf.WriteU32(0)
	buf.WriteU8(reactState)
	buf.WriteU8(commandState)
	buf.WriteU16(0)
	bar := s.petActionBarSlots(ctx, petID)
	for i := 0; i < 10; i++ {
		buf.WriteU32(bar[i])
	}
	buf.WriteU8(0) // spells count
	buf.WriteU8(0) // cooldowns count
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
}

// sendPossessPetSpells generates SMSG_PET_SPELLS (0x179) with the possess
// action bar — Player::PossessSpellInitialize (Player.cpp:21147-21171):
// GUID, u16 0, u32 0, u32 0 (react/command/disable all zero, unlike the
// charm bar's live react/command bytes), then CharmInfo::BuildActionBar,
// then zero spell and cooldown counts (no addlist, unlike charm).
// The bar is CharmInfo::InitEmptyActionBar plus InitPossessCreateSpells
// (Unit.cpp:9967-10001): the attack command at slot 0, then the
// creature's own spells (MAX_CREATURE_SPELLS = 8) as ACT_PASSIVE —
// AddSpellToActionBar skips the COMMAND slot 0 and fills the first empty
// spell-type slot from preferredSlot = i % 10. The five
// no-InitEmptyActionBar entries (23575/24783/27664/40281/28511) keep the
// CharmInfo default bar (all ACT_DISABLED) with spells from slot 0 and
// no attack command (buildPossessActionBar).
// sendPossessPetActionBar sends the possess bar for a PET target: C++
// Unit::SetCharmedBy (Unit.cpp:11862-11868) skips InitPossessCreateSpells
// for pets (their CharmInfo already exists), so Player::PossessSpellInitialize
// (Player.cpp:21147) sends the pet's stored action bar via
// CharmInfo::BuildActionBar — the same slots PetSpellInitialize sends —
// under the possess header (zero family/duration/react/command) with zero
// spell and cooldown counts (no addlist, unlike PetSpellInitialize). The
// spell-list sendPossessPetSpells below is the non-pet arm only: it would
// rebuild a pet's bar from creature_template_spell order at slots 1..8,
// wiping the follow/stay commands, the reactions, the abdata layout and
// the per-spell active states.
func (s *session) sendPossessPetActionBar(ctx context.Context, creatureGUID uint64, petID uint32) {
	if s == nil || s.conn == nil || creatureGUID == 0 {
		return
	}
	buf := protocol.NewBuffer(64)
	buf.WriteU64(creatureGUID)
	buf.WriteU16(0)
	buf.WriteU32(0)
	buf.WriteU32(0)
	bar := s.petActionBarSlots(ctx, petID)
	for i := 0; i < 10; i++ {
		buf.WriteU32(bar[i])
	}
	buf.WriteU8(0) // spells count
	buf.WriteU8(0) // cooldowns count
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
}

func (s *session) sendPossessPetSpells(creatureGUID uint64, spells []uint32) {
	if s == nil || s.conn == nil || creatureGUID == 0 {
		return
	}
	buf := protocol.NewBuffer(64)
	buf.WriteU64(creatureGUID)
	buf.WriteU16(0)
	buf.WriteU32(0)
	buf.WriteU32(0)
	possessEntry := uint32(0)
	if m := s.findCreatureMotion(creatureGUID); m != nil {
		possessEntry = m.Entry
	}
	bar := buildPossessActionBar(possessEntry, spells, func(id uint32) (wotlk.Spell, bool) {
		if s.server == nil || s.server.Data == nil {
			return wotlk.Spell{}, false
		}
		spell, found, err := s.server.Data.Spell(id)
		if err != nil {
			return wotlk.Spell{}, false
		}
		return spell, found
	}, s.server.getFirstSpellInChain)
	// A player-rearranged bar replaces the rebuilt bar wholesale, as in
	// the charm send above.
	if m := s.findCreatureMotion(creatureGUID); m != nil && m.CharmActionBarSet {
		bar = m.CharmActionBar
	}
	for i := 0; i < 10; i++ {
		buf.WriteU32(bar[i])
	}
	buf.WriteU8(0) // spells count
	buf.WriteU8(0) // cooldowns count
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
}

// sendCancelExpectedRideVehicleAura sends SMSG_ON_CANCEL_EXPECTED_RIDE_VEHICLE_AURA (0x49D).
// Reference: Unit.cpp:8330-8331.
func (s *session) sendCancelExpectedRideVehicleAura() {
	if s == nil || s.conn == nil {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ON_CANCEL_EXPECTED_RIDE_VEHICLE_AURA), nil, true)
}

// dropBattlegroundFlagIfCarried drops carried flag upon entering a vehicle.
// Reference: VehicleJoinEvent::Execute (Vehicle.cpp:846-848).
func (s *session) dropBattlegroundFlagIfCarried() {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	if wsgMap := s.server.carriedWSGMap(s.playerGUID); wsgMap != 0 {
		s.server.handleWSGPlayerLeave(s, wsgMap)
	} else if s.player.Map == WSGMapID {
		s.server.handleWSGPlayerLeave(s, WSGMapID)
	}
	if eotsMap := s.server.carriedEOTSMap(s.playerGUID); eotsMap != 0 {
		s.server.handleEOTSPlayerLeave(s, eotsMap)
	} else if s.player.Map == EOTSMapID {
		s.server.handleEOTSPlayerLeave(s, EOTSMapID)
	}
}

// sendPassengerClearTarget ports Unit::SendClearTarget
// (Unit.cpp:13574-13579) for a boarded passenger
// (VehicleJoinEvent::Execute, Vehicle.cpp:883): SMSG_BREAK_TARGET with
// the passenger's packed GUID, broadcast to every session in range on
// the passenger's map/instance — SendMessageToSet, not the hostile-only
// ForceDeselect fan-out. A 0 phase reads as PHASEMASK_NORMAL (the Go
// unset convention; C++ phasemask 0 would match nobody). The fan-out
// never sends to the passenger itself (MessageDistDeliverer never
// delivers to self, GridNotifiers.h:139-143) and the range is the
// passenger's GetVisibilityRange (Object.cpp:1534-1542: creature
// override / far-visible / map range via creatureVisibilityRange;
// player passengers pass 0 for the map range), 2D
// (GridNotifiers.cpp:261) — not a fixed 100.0 3D radius. The
// HaveAtClient / seer / shared-vision recipient legs
// (GridNotifiers.h:145, GridNotifiers.cpp:261-275) have no Go model.
func (s *Server) sendPassengerClearTarget(mapID, instanceID uint32, passengerGUID uint64, x, y, z float32, phase uint32, visibilityRange float64) {
	if s == nil || passengerGUID == 0 {
		return
	}
	if phase == 0 {
		phase = 1
	}
	breakPkt := protocol.NewBuffer(9)
	breakPkt.WritePackedGUID(passengerGUID)
	if visibilityRange <= 0 {
		visibilityRange = s.visibilityRangeForMap(mapID)
	}
	if visibilityRange <= 0 {
		visibilityRange = 100.0
	}
	s.sessionsMu.RLock()
	targets := make([]*session, 0, len(s.sessions))
	for target := range s.sessions {
		if target == nil || !target.authed || !target.worldReady.Load() || target.player == nil ||
			target.player.Map != mapID || target.player.InstanceID != instanceID {
			continue
		}
		if target.playerGUID == passengerGUID {
			continue
		}
		if distance2D(target.player.X, target.player.Y, x, y) > visibilityRange {
			continue
		}
		targets = append(targets, target)
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		if phase&target.currentPlayerPhaseMask() == 0 {
			continue
		}
		_ = target.write(uint16(protocol.OpcodeSMSG_BREAK_TARGET), breakPkt.Bytes(), true)
	}
}

// sendCreatureSplineMoveRoot broadcasts SMSG_SPLINE_MOVE_ROOT for a
// creature passenger — the Unit::SetRooted(true) sender (Unit.cpp:11649-
// 11680: a creature roots with SMSG_SPLINE_MOVE_ROOT, a player with
// SMSG_FORCE_MOVE_ROOT), the packet half of the
// VehicleJoinEvent::Execute board root (Vehicle.cpp:884).
func (s *Server) sendCreatureSplineMoveRoot(mapID, instanceID uint32, guid uint64, x, y, z float32, phase uint32) {
	if s == nil || guid == 0 {
		return
	}
	if phase == 0 {
		phase = 1
	}
	pkt := protocol.NewBuffer(9)
	pkt.WritePackedGUID(guid)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPLINE_MOVE_ROOT), pkt.Bytes(), mapID, instanceID, x, y, z, phase)
}

// sendCreatureSplineMoveUnroot broadcasts SMSG_SPLINE_MOVE_UNROOT for a
// creature passenger — the Unit::SetRooted(false) sender (Unit.cpp:11649-
// 11680), the packet half of the Unit::_ExitVehicle unroot leg
// (Unit.cpp:13202-13210).
func (s *Server) sendCreatureSplineMoveUnroot(mapID, instanceID uint32, guid uint64, x, y, z float32, phase uint32) {
	if s == nil || guid == 0 {
		return
	}
	if phase == 0 {
		phase = 1
	}
	pkt := protocol.NewBuffer(9)
	pkt.WritePackedGUID(guid)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_SPLINE_MOVE_UNROOT), pkt.Bytes(), mapID, instanceID, x, y, z, phase)
}

// interruptBoardingCreaturePassenger runs the VehicleJoinEvent::Execute
// interrupt legs (Vehicle.cpp:836-837) for a creature passenger that just
// seated: InterruptNonMeleeSpells(false) plus the SPELL_AURA_MOUNTED
// strip. The interrupt twin runs under motionMu (the SetStunned twin's
// contract in lua_creature_events.go); its packets go out after the
// unlock, as there.
func (s *Server) interruptBoardingCreaturePassenger(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	interrupted := s.interruptCreatureNonMeleeCasts(motion)
	s.motionMu.Unlock()
	for _, arm := range interrupted {
		s.sendCreatureInterruptPackets(motion, arm)
	}
	s.removeCreatureAurasByType(creatureAuraKeyForMotion(motion), spellAuraMounted)
}

// stampCreatureVehicleTransport runs the VehicleJoinEvent::Execute
// transport stamp (Vehicle.cpp:865-869) for a creature passenger that
// just seated: MOVEMENTFLAG_ONTRANSPORT with the seat attachment
// offsets, the seat addon's orientation offset, the assigned seat, and
// the base GUID. The player twin is the enterVehicle stamp; a creature
// board without it leaves TransportGUID 0 while VehicleGUID is set, so
// the movement packets and the exit inherit leg cannot tell the
// passenger rides anything. Caller holds motionMu.
func stampCreatureVehicleTransport(motion *creatureMotion, baseGUID uint64, seat int8, seatInfo *wotlk.VehicleSeatEntry, addon *VehicleSeatAddon) {
	if motion == nil || seatInfo == nil {
		return
	}
	o := float32(0)
	if addon != nil {
		o = addon.SeatOrientationOffset
	}
	motion.TransportGUID = baseGUID
	motion.TransportX, motion.TransportY, motion.TransportZ = seatInfo.AttachmentOffsetX, seatInfo.AttachmentOffsetY, seatInfo.AttachmentOffsetZ
	motion.TransportO = o
	motion.TransportSeat = seat
}

// inheritOrResetCreatureVehicleTransport runs the Vehicle::RemovePassenger
// transport leg (Vehicle.cpp:518-529) for a creature passenger leaving a
// vehicle: a base that itself rides a transport hands the passenger the
// base's transport (GUID + offsets + seat), otherwise the passenger's
// transport resets (TransportInfo::Reset: seat -1, MovementInfo.h:40).
// A base seated on another vehicle carries its seat stamp, which is
// inherited verbatim. A base riding a real MO transport carries no
// offsets on its motion, so the inherit resolves the base's
// GetTransport (creatureTransportGUID, transports.go — MO-only, never
// the vehicle) and recomputes the base's transport-frame offset from
// its world position, seat -1 (a standing passenger's seat); the old
// reset dropped the passenger off a transport C++ keeps it aboard.
// A base whose transport resolves to nothing resets instead of keeping
// the exited vehicle's stale stamp — a stale GUID would park the
// creature behind the stepCreatureMotion transport gate forever.
// Runs after the seat frees, before the OnRemovePassenger hooks, as in
// C++. Call with no motionMu held: the base snapshot locks briefly and
// the transport resolution locks internally.
func (s *Server) inheritOrResetCreatureVehicleTransport(mapID, instanceID uint32, motion *creatureMotion, baseGUID uint64) {
	if s == nil || motion == nil {
		return
	}
	var inheritGUID uint64
	var ix, iy, iz, io float32
	iseat := int8(-1)
	var baseX, baseY, baseZ, baseO float32
	haveBasePos := false
	if baseGUID != 0 {
		if base := s.findCreatureMotion(mapID, instanceID, baseGUID); base != nil {
			s.motionMu.Lock()
			baseX, baseY, baseZ, baseO, haveBasePos = base.X, base.Y, base.Z, base.Orientation, true
			if base.TransportGUID != 0 && base.VehicleGUID != 0 {
				inheritGUID, ix, iy, iz, io, iseat = base.TransportGUID, base.TransportX, base.TransportY, base.TransportZ, base.TransportO, base.TransportSeat
			}
			s.motionMu.Unlock()
		} else if baseSess := s.findSessionByGUID(baseGUID); baseSess != nil && baseSess.player != nil {
			baseX, baseY, baseZ, baseO, haveBasePos = baseSess.player.X, baseSess.player.Y, baseSess.player.Z, baseSess.player.Orientation, true
		}
		if inheritGUID == 0 {
			if moGUID := s.creatureTransportGUID(mapID, instanceID, baseGUID, 0); moGUID != 0 {
				inheritGUID = moGUID
				if haveBasePos {
					if tx, ty, tz, to, ok := s.transportBasePosition(mapID, instanceID, moGUID); ok {
						ix, iy, iz, io = CalculatePassengerOffset(tx, ty, tz, to, baseX, baseY, baseZ, baseO)
					}
				}
			}
		}
	}
	s.motionMu.Lock()
	if inheritGUID != 0 {
		motion.TransportGUID, motion.TransportX, motion.TransportY, motion.TransportZ, motion.TransportO, motion.TransportSeat = inheritGUID, ix, iy, iz, io, iseat
	} else {
		motion.TransportGUID, motion.TransportX, motion.TransportY, motion.TransportZ, motion.TransportO, motion.TransportSeat = 0, 0, 0, 0, 0, -1
	}
	s.motionMu.Unlock()
}

// inheritOrResetPlayerVehicleTransport is the player twin of
// inheritOrResetCreatureVehicleTransport (Vehicle::RemovePassenger,
// Vehicle.cpp:518-529): leaving a vehicle that itself rides a
// transport hands the passenger the base's transport, leaving one
// that rides nothing resets it (seat -1, MovementInfo.h:40). The
// base's transport is its stored m_movementInfo (the kit snapshot,
// acked from the driver's packets) — or, when the driver never moved,
// the base motion's stamped transport (a vehicle passenger's seat
// offsets, VehicleJoinEvent :865-869). A base on a real MO transport
// with neither snapshot nor stamp previously vetoed the reset and
// left the passenger's TransportGUID as the stale vehicle base GUID
// with seat offsets; now the base's GetTransport
// (creatureTransportGUID — MO-only, the playerTransportGUID semantics
// for the base) stamps the real transport GUID, the base's
// transport-frame offset recomputed from its world position, seat
// -1. A base whose transport resolves to nothing resets. Call with
// neither motionMu nor sessionsMu held: the resolution locks
// internally.
func (s *session) inheritOrResetPlayerVehicleTransport(kit *VehicleKit, baseGUID uint64) {
	if s == nil || s.player == nil || s.server == nil || kit == nil {
		return
	}
	baseOnTransport := false
	var baseTransport *transportMovement
	var baseX, baseY, baseZ, baseO float32
	haveBasePos := false
	if snap, ok := kit.movementInfoSnapshot(); ok && snap.Transport != nil && snap.Transport.GUID != 0 {
		baseTransport = snap.Transport
		baseOnTransport = true
	}
	if !baseOnTransport {
		if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, baseGUID); motion != nil {
			s.server.motionMu.Lock()
			baseX, baseY, baseZ, baseO, haveBasePos = motion.X, motion.Y, motion.Z, motion.Orientation, true
			if motion.TransportGUID != 0 {
				baseOnTransport = true
				if motion.VehicleGUID != 0 {
					baseTransport = &transportMovement{GUID: motion.TransportGUID, X: motion.TransportX, Y: motion.TransportY, Z: motion.TransportZ, Orientation: motion.TransportO, Seat: motion.TransportSeat}
				}
			}
			s.server.motionMu.Unlock()
		} else if baseSess := s.server.findSessionByGUID(baseGUID); baseSess != nil && baseSess.player != nil {
			baseX, baseY, baseZ, baseO, haveBasePos = baseSess.player.X, baseSess.player.Y, baseSess.player.Z, baseSess.player.Orientation, true
			if baseSess.player.TransportGUID != 0 {
				baseOnTransport = true
			}
		}
	}
	if baseTransport != nil {
		s.player.TransportGUID = baseTransport.GUID
		s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = baseTransport.X, baseTransport.Y, baseTransport.Z, baseTransport.Orientation
		s.player.TransportSeat = baseTransport.Seat
		return
	}
	if baseOnTransport {
		if moGUID := s.server.creatureTransportGUID(s.player.Map, s.player.InstanceID, baseGUID, 0); moGUID != 0 {
			s.player.TransportGUID = moGUID
			if haveBasePos {
				if tx, ty, tz, to, ok := s.server.transportBasePosition(s.player.Map, s.player.InstanceID, moGUID); ok {
					s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = CalculatePassengerOffset(tx, ty, tz, to, baseX, baseY, baseZ, baseO)
				}
			}
			s.player.TransportSeat = -1
			return
		}
	}
	s.player.TransportGUID = 0
	s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = 0, 0, 0, 0
	s.player.TransportSeat = -1
}

// rootAndSplineBoardingCreaturePassenger runs the VehicleJoinEvent::Execute
// root and board-spline legs (Vehicle.cpp:884, :887-892) for a creature
// passenger that just seated, after the clear-target (:883) and before the
// threat transfer (:895-896): SetControlled(true, UNIT_STATE_ROOT)
// through the dispatch (unit_control.go) -- the mask bit and
// ScriptRooted latch, StopMoving, SMSG_SPLINE_MOVE_ROOT and the
// m_rootTimes apply leg (Unit::SetRooted, Unit.cpp:11649-11680),
// all skipped while stunned exactly as C++ skips the body -- then
// the MoveTo spline to the seat-offset position with the
// transport-enter flag, SMSG_MONSTER_MOVE_TRANSPORT via the base
// GUID as the packet's transport arg. The server snaps the
// passenger to the seat position at launch (the atomic-spline model, as
// in the home leg); the following relocate's MonsterMoveStop is the
// spline's terminator. A base whose position cannot be resolved skips
// the spline but still roots: the root has no position dependency.
func (s *Server) rootAndSplineBoardingCreaturePassenger(motion *creatureMotion, baseGUID uint64, seatInfo *wotlk.VehicleSeatEntry, addon *VehicleSeatAddon, baseX, baseY, baseZ, baseO float32, hasBase bool) {
	if s == nil || motion == nil {
		return
	}
	s.setControlledCreature(motion, true, unitStateRoot)
	s.motionMu.Lock()
	mapID, instanceID := motion.Map, motion.InstanceID
	// Read after the dispatch: its StopMoving leg halts an in-flight
	// spline at the interpolated point, the board spline's start.
	startX, startY, startZ, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	s.motionMu.Unlock()
	if !hasBase || seatInfo == nil {
		return
	}
	attO := float32(0)
	if addon != nil {
		attO = addon.SeatOrientationOffset
	}
	destX, destY, destZ, destO := CalculatePassengerPosition(baseX, baseY, baseZ, baseO, seatInfo.AttachmentOffsetX, seatInfo.AttachmentOffsetY, seatInfo.AttachmentOffsetZ, attO)
	if speed := creatureSplineVelocityExplicit(motion, false); speed >= 0.001 {
		duration := splineDurationMs(float64(distance3D(startX, startY, startZ, destX, destY, destZ)), speed)
		s.broadcastMonsterMoveInInstance(mapID, instanceID, motion.GUID, startX, startY, startZ, destX, destY, destZ, duration, false, destO, true, phase, baseGUID)
	}
	s.motionMu.Lock()
	motion.X, motion.Y, motion.Z, motion.Orientation = destX, destY, destZ, destO
	s.motionMu.Unlock()
}

// unrootExitingCreaturePassenger runs the Unit::_ExitVehicle unroot leg
// (Unit.cpp:13202-13210) for a creature passenger leaving a vehicle:
// SetControlled(false, UNIT_STATE_ROOT) through the dispatch
// (unit_control.go) clears the board root unless a
// SPELL_AURA_MOD_ROOT aura holds it or the movement template roots
// the creature (Unit.cpp:11532-11535), with the m_rootTimes unroot
// increment and ApplyControlStatesIfNeeded riding the dispatch;
// the exit then sends SMSG_SPLINE_MOVE_UNROOT whenever the root
// movement flag survives SetRooted -- SetRooted(false) sends it
// and clears the flag for a non-stunned creature
// (Unit.cpp:11683-11696), while a stunned creature or an
// aura/template-held root keeps the flag and the _ExitVehicle arm
// sends it instead, so exactly one packet goes out either way.
// The board leg (rootAndSplineBoardingCreaturePassenger,
// Vehicle.cpp:884) is its pair; a passenger that never took the
// board root clears nothing and sends nothing. Callers run it
// after the seat frees, as _ExitVehicle does: RemovePassenger
// clears m_vehicle before SetControlled (Unit.cpp:13196, :13202),
// so a caller that has not yet stamped VehicleGUID=0 gets the
// stamp held aside for the dispatch's vehicle guard and restored
// after -- the caller's own clear still lands where it always did.
func (s *Server) unrootExitingCreaturePassenger(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	wasRooted := motion.ScriptRooted
	mapID, instanceID := motion.Map, motion.InstanceID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	vehicleGUID, vehicleSeat := motion.VehicleGUID, motion.VehicleSeat
	motion.VehicleGUID, motion.VehicleSeat = 0, 0
	s.motionMu.Unlock()
	if !wasRooted {
		s.motionMu.Lock()
		motion.VehicleGUID, motion.VehicleSeat = vehicleGUID, vehicleSeat
		s.motionMu.Unlock()
		return
	}
	s.setControlledCreature(motion, false, unitStateRoot)
	s.motionMu.Lock()
	stillRooted := motion.ScriptRooted
	motion.VehicleGUID, motion.VehicleSeat = vehicleGUID, vehicleSeat
	s.motionMu.Unlock()
	if stillRooted || s.creatureUnitStateHas(motion, unitStateStunned) {
		s.sendCreatureSplineMoveUnroot(mapID, instanceID, motion.GUID, x, y, z, phase)
	}
}

// removeVehicleControlAuraFromBase strips SPELL_AURA_CONTROL_VEHICLE
// auras cast by the passenger from a vehicle base — the
// VehicleJoinEvent::Abort leg (Vehicle.cpp:937) for a failed board. A
// player base holds the aura on its session, a creature base on its
// aura key.
func (s *Server) removeVehicleControlAuraFromBase(mapID, instanceID uint32, baseGUID, casterGUID uint64) {
	if s == nil || baseGUID == 0 {
		return
	}
	if bs := s.findSessionByGUID(baseGUID); bs != nil && bs.player != nil {
		bs.removeAurasByTypeFromCaster(spellAuraControlVehicle, casterGUID)
		return
	}
	s.removeCreatureAurasByTypeFromCaster(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: baseGUID}, spellAuraControlVehicle, casterGUID)
}

// removeVehicleControlAuraFromBaseExcept strips SPELL_AURA_CONTROL_VEHICLE
// auras cast by the passenger from a vehicle base except the named spell —
// the Unit::_EnterVehicle seat-change arm (Unit.cpp:13100), which clears
// the rider's older ride auras when a new one boards, sparing the aura
// being applied. A player base holds the aura on its session, a creature
// base on its aura key.
func (s *Server) removeVehicleControlAuraFromBaseExcept(mapID, instanceID uint32, baseGUID, casterGUID uint64, exceptSpellID uint32) {
	if s == nil || baseGUID == 0 {
		return
	}
	if bs := s.findSessionByGUID(baseGUID); bs != nil && bs.player != nil {
		bs.removeAurasByTypeFromCasterExcept(spellAuraControlVehicle, casterGUID, exceptSpellID)
		return
	}
	s.removeCreatureAurasByTypeFromCasterExcept(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: baseGUID}, spellAuraControlVehicle, casterGUID, exceptSpellID)
}

// stopPlayerCharmOnVehicleBoard mirrors the Player::StopCastingCharm
// leg of VehicleJoinEvent::Execute (Vehicle.cpp:849;
// Player.cpp:20940-20967): boarding a vehicle releases every unit the
// player currently charms. Unit::RemoveCharmAuras (Unit.cpp:6525-6531)
// strips the charm auras from the charmed unit, and their remove legs
// uncharm it; a charm with no aura row left (debug/Lua charm) still
// uncharms via SetCharm(charm, false) (:20960-20966). The IsGhouled
// leg has no Go model (RemoveGhoul has no analog, death.go) and a
// puppet carries no per-motion marker, so it takes the uncharm path
// instead of UnSummon; a charmed player target has no Go charm model
// either (checkCharmCast). The charmed-vehicle ExitVehicle leg is a
// no-op here: the _EnterVehicle exit-first arm above already seated
// the player out of any previous vehicle. The base being (re)boarded
// is excluded by GUID: on a seat switch its vehicle charm
// (setVehicleCharmState) is still live when the JoinEvent legs run,
// and in C++ RemovePassenger's RemoveCharmedBy has already released
// it before StopCastingCharm reads GetCharmed — the scan must only
// catch a separately mind-controlled unit.
func (s *session) stopPlayerCharmOnVehicleBoard(ctx context.Context, baseGUID uint64) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	s.server.motionMu.Lock()
	var charmed []creatureAuraKey
	for _, motion := range s.server.motionMapLocked(s.player.Map, s.player.InstanceID) {
		if motion != nil && motion.GUID != baseGUID && motion.Charmed && motion.CharmerGUID == s.playerGUID {
			charmed = append(charmed, creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID})
		}
	}
	s.server.motionMu.Unlock()
	for _, key := range charmed {
		// RemoveCharmAuras is all-caster (Unit.cpp:6525-6531): a
		// charm aura from another caster on the unit the player
		// controls comes off too, not just the player's own.
		for _, auraType := range charmAuraTypes {
			s.server.removeCreatureAurasByType(key, auraType)
		}
		if m := s.server.findCreatureMotion(key.Map, key.InstanceID, key.GUID); m != nil && m.Charmed && m.CharmerGUID == s.playerGUID {
			s.server.uncharmCreature(key, s.playerGUID)
		}
		// StopCastingCharm -> SetClientControl(self) removes the
		// possess viewpoint (Player.cpp:24261-24269); without this
		// the PLAYER_FARSIGHT slot stays occupied after boarding.
		if s.removeViewpoint(key.GUID) {
			s.sendPlayerUpdate()
		}
	}
}

// setVehicleCharmState is the CHARM_TYPE_VEHICLE arm of
// Unit::SetCharmedBy (Unit.cpp:11785-11924) for a player passenger
// taking a CAN_CONTROL seat on a creature base (VehicleJoinEvent::
// Execute, Vehicle.cpp:871-881): the base becomes charmed by the
// passenger — CharmerGUID/Charmed, UNIT_FLAG_POSSESSED, the charmer's
// faction and PvP byte, UNIT_FLAG_PLAYER_CONTROLLED (SetCharm,
// Unit.cpp:6211-6245) — with the pre-charm faction/flags/walk banked
// in the Charm* motion fields for the exit restore. It deliberately
// does NOT run the generic charm legs vehicle charm skips in C++: no
// CharmInfo init (Unit.cpp:11862-11868), no OwnerGUID change, no
// react/command reset, and Possessed stays false (that marker is
// CHARM_TYPE_POSSESS; vehicle sets only the POSSESSED flag, never
// UNIT_STATE_POSSESSED). The CastStop/CombatStop head
// (Unit.cpp:11798-11799) and the charmer-side UNIT_FIELD_CHARM write
// (player.CharmedGUID) do run. A player base never reaches here:
// both C++ charm legs gate on a creature base (Vehicle.cpp:871-876,
// :517-518), so there is no player-base charmer state to set — the
// session carries no CharmerGUID field and none is needed for the
// vehicle arm. An already-charmed base keeps its charmer:
// SetCharmedBy refuses (Unit.cpp:11794-11799, GetCharmerGUID already
// set) and returns false, and the JoinEvent then Aborts
// (Vehicle.cpp:877-881) — callers run that Abort twin on a false
// return instead of sending the client-control/vehicle-bar packets.
// A base motion that no longer resolves is the same failure (C++
// asserts the base in world at Execute, Vehicle.cpp:792-793).
func (s *session) setVehicleCharmState(ctx context.Context, baseGUID uint64) bool {
	if s == nil || s.server == nil || s.player == nil || baseGUID == 0 {
		return false
	}
	srv := s.server
	motion := srv.findCreatureMotion(s.player.Map, s.player.InstanceID, baseGUID)
	if motion == nil {
		for _, loc := range srv.findVehicleKits(baseGUID) {
			if m := srv.findCreatureMotion(loc.key.MapID, loc.key.InstanceID, baseGUID); m != nil {
				motion = m
				break
			}
		}
	}
	if motion == nil {
		return false
	}
	srv.motionMu.Lock()
	if motion.Charmed && motion.CharmerGUID != s.playerGUID {
		srv.motionMu.Unlock()
		return false
	}
	already := motion.Charmed && motion.CharmerGUID == s.playerGUID
	if !already {
		motion.CharmUnitFlags = motion.UnitFlags
		motion.CharmFaction = motion.Faction
		motion.CharmFactionKnown = motion.FactionKnown
		motion.CharmUnitFlagsKnown = motion.UnitFlagsKnown
		motion.CharmWasWalking = motion.Walking
		motion.CharmOwnerGUID = motion.OwnerGUID
	}
	motion.CharmerGUID = s.playerGUID
	motion.Charmed = true
	motion.UnitFlags |= unitFlagPossessed | unitFlagPlayerControlled
	motion.UnitFlagsKnown = true
	motion.ControlledByPlayer = true
	motion.Faction = s.effectiveFactionTemplate(s.player.Race)
	motion.FactionKnown = true
	motion.PVPFlags = s.player.PVPFlags
	motion.PVPFlagsKnown = true
	// SetCharmedBy head (Unit.cpp:11798-11799): CastStop, then
	// CombatStop — the base leaves combat as the driver takes over.
	interrupted := srv.interruptCreatureNonMeleeCasts(motion)
	if len(interrupted) == 0 {
		motion.CastingUntil = time.Time{}
		srv.cancelPendingCreatureCast(motion)
	}
	motion.InCombat = false
	motion.TargetGUID = 0
	motion.CannotReachTarget = false
	motion.CannotReachSince = time.Time{}
	motion.Moving = false
	if motion.ThreatMgr != nil {
		motion.ThreatMgr.ClearThreat()
	}
	// SetCharm (Unit.cpp:6233-6237): a walking charmed unit runs.
	walkFlipped := false
	if motion.Walking {
		motion.Walking = false
		syncCreatureMovementInfoFlag(motion, movementWalking, false)
		walkFlipped = true
	}
	mapID, instanceID := motion.Map, motion.InstanceID
	flags, faction := motion.UnitFlags, motion.Faction
	bytes2 := uint32(motion.SheathState) | uint32(motion.PVPFlags)<<8 | uint32(motion.ShapeshiftForm)<<24
	srv.motionMu.Unlock()
	for _, arm := range interrupted {
		srv.sendCreatureInterruptPackets(motion, arm)
	}
	srv.removeThreatVictimFromAllLists(mapID, instanceID, baseGUID)
	srv.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, baseGUID, map[int]uint32{
		unitFieldFlags: flags, unitFieldFaction: faction,
		unitFieldCharmedBy: uint32(s.playerGUID), unitFieldCharmedBy + 1: uint32(s.playerGUID >> 32),
		unitFieldBytes2: bytes2,
	})
	if s.player.CharmedGUID != baseGUID {
		s.player.CharmedGUID = baseGUID
	}
	if walkFlipped {
		srv.broadcastCreatureSplineMove(mapID, instanceID, motion.X, motion.Y, baseGUID, protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE, motion.PhaseMask)
		srv.sendMovementFlagUpdate(motion, false)
	}
	if !already {
		srv.smartOnCharmed(ctx, motion, true)
	}
	return true
}

// clearVehicleCharmState is the CHARM_TYPE_VEHICLE arm of
// Unit::RemoveCharmedBy (Unit.cpp:11927-12026) for a player passenger
// leaving a CAN_CONTROL seat on a creature base (Vehicle::
// RemovePassenger, Vehicle.cpp:517-518): CastStop/CombatStop, faction
// restore from the banked pre-charm value, SetCharm(false)'s
// PLAYER_CONTROLLED/PvP recompute from the owner (Unit.cpp:
// 6254-6274), UNIT_FLAG_POSSESSED removal, and the charmer-side
// UNIT_FIELD_CHARM clear. It deliberately does NOT call
// uncharmCreature: that funnel's engage/evade tails, LastCharmerGUID
// stamp (explicitly skipped for vehicles, Unit.cpp:11960-11962 — the
// vehicle must not attack its exiting passenger), CharmInfo delete,
// and react restore are generic-charm legs the vehicle arm never
// runs. Client-control and action-bar packets stay with the callers,
// as they already send them.
func (s *session) clearVehicleCharmState(ctx context.Context, baseGUID uint64) {
	if s == nil || s.server == nil || s.player == nil || baseGUID == 0 {
		return
	}
	srv := s.server
	if s.player.CharmedGUID == baseGUID {
		s.player.CharmedGUID = 0
	}
	motion := srv.findCreatureMotion(s.player.Map, s.player.InstanceID, baseGUID)
	if motion == nil {
		for _, loc := range srv.findVehicleKits(baseGUID) {
			if m := srv.findCreatureMotion(loc.key.MapID, loc.key.InstanceID, baseGUID); m != nil {
				motion = m
				break
			}
		}
	}
	if motion == nil {
		return
	}
	srv.motionMu.Lock()
	if !motion.Charmed || motion.CharmerGUID != s.playerGUID {
		srv.motionMu.Unlock()
		return
	}
	motion.Charmed = false
	motion.CharmerGUID = 0
	motion.UnitFlags &^= unitFlagPossessed
	motion.Faction = motion.CharmFaction
	motion.FactionKnown = motion.CharmFactionKnown
	motion.UnitFlagsKnown = motion.CharmUnitFlagsKnown || motion.UnitFlags != motion.CharmUnitFlags
	ownerGUID := motion.OwnerGUID
	// RemoveCharmedBy head (Unit.cpp:11946-11947): CastStop, then
	// CombatStop.
	interrupted := srv.interruptCreatureNonMeleeCasts(motion)
	if len(interrupted) == 0 {
		motion.CastingUntil = time.Time{}
		srv.cancelPendingCreatureCast(motion)
	}
	motion.InCombat = false
	motion.TargetGUID = 0
	motion.CannotReachTarget = false
	motion.CannotReachSince = time.Time{}
	motion.Moving = false
	if motion.ThreatMgr != nil {
		motion.ThreatMgr.ClearThreat()
	}
	// SetCharm(false) walk restore (Unit.cpp:6275-6279).
	walkRestored := false
	if motion.Walking != motion.CharmWasWalking {
		motion.Walking = motion.CharmWasWalking
		syncCreatureMovementInfoFlag(motion, movementWalking, motion.Walking)
		walkRestored = true
	}
	motion.CharmUnitFlags = 0
	motion.CharmFaction = 0
	motion.CharmWasWalking = false
	motion.CharmOwnerGUID = 0
	motion.CharmFactionKnown = false
	motion.CharmUnitFlagsKnown = false
	mapID, instanceID := motion.Map, motion.InstanceID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	srv.motionMu.Unlock()
	// SetCharm(false) (Unit.cpp:6261-6274): PLAYER_CONTROLLED,
	// m_ControlledByPlayer and the PvP byte follow a player owner,
	// else clear.
	ownerSession := srv.findSessionByGUID(ownerGUID)
	srv.motionMu.Lock()
	if ownerSession != nil && ownerSession.player != nil {
		motion.UnitFlags |= unitFlagPlayerControlled
		motion.ControlledByPlayer = true
		motion.PVPFlags = ownerSession.player.PVPFlags
	} else {
		motion.UnitFlags &^= unitFlagPlayerControlled
		motion.ControlledByPlayer = false
		motion.PVPFlags = 0
	}
	motion.PVPFlagsKnown = true
	flags, faction := motion.UnitFlags, motion.Faction
	bytes2 := uint32(motion.SheathState) | uint32(motion.PVPFlags)<<8 | uint32(motion.ShapeshiftForm)<<24
	srv.motionMu.Unlock()
	for _, arm := range interrupted {
		srv.sendCreatureInterruptPackets(motion, arm)
	}
	srv.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, baseGUID, map[int]uint32{
		unitFieldFlags: flags, unitFieldFaction: faction,
		unitFieldCharmedBy: 0, unitFieldCharmedBy + 1: 0,
		unitFieldBytes2: bytes2,
	})
	srv.removeThreatVictimFromAllLists(mapID, instanceID, baseGUID)
	srv.broadcastThreatClearInInstance(mapID, instanceID, x, y, z, baseGUID, phase)
	if walkRestored {
		opcode := protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE
		if motion.Walking {
			opcode = protocol.OpcodeSMSG_SPLINE_MOVE_SET_WALK_MODE
		}
		srv.broadcastCreatureSplineMove(mapID, instanceID, x, y, baseGUID, opcode, phase)
		srv.sendMovementFlagUpdate(motion, true)
	}
	srv.smartOnCharmed(ctx, motion, false)
}

// enterVehicle places the session's player into the specified vehicle and seat.
// Reference: Unit::_EnterVehicle (Unit.cpp:8320) & VehicleJoinEvent::Execute (Vehicle.cpp:790-910).
func (s *session) enterVehicle(ctx context.Context, vehicleGUID uint64, seatID int8) {
	if s == nil || s.player == nil {
		return
	}

	// Unit::_EnterVehicle (Unit.cpp:13095-13096): a same-vehicle
	// same-seat re-entry keeps the seat — AddPassenger returns the
	// current seat and no JoinEvent fires, so the Execute-only legs
	// below (charm/bind-sight stops) must not run for it. Captured
	// before the exit-first arm below can mutate the seat.
	sameSeatReentry := s.player.VehicleGUID == vehicleGUID && seatID >= 0 && seatID == s.player.VehicleSeat

	// VehicleJoinEvent::Execute (Vehicle.cpp:808-813): a passenger
	// that died before the board aborts instead of seating.
	if s.player.Health == 0 {
		return
	}

	// Unit::_EnterVehicle (Unit.cpp:13089): a passenger that IS the
	// vehicle base — its own kit is the target vehicle — or whose
	// vehicle the base already rides never boards. GetVehicleKit()
	// is null for a non-base, so both legs need the passenger's own
	// kit; vehicle->GetBase()->IsOnVehicle(this) (Unit.cpp:12074-12077)
	// is the base seated in that kit, of either kind.
	if s.server != nil {
		if ownKit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.playerGUID); ownKit != nil {
			if vehicleGUID == s.playerGUID {
				return
			}
			if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, vehicleGUID); motion != nil && motion.VehicleGUID == s.playerGUID {
				return
			} else if baseSess := s.server.findSessionByGUID(vehicleGUID); baseSess != nil && baseSess.player != nil && baseSess.player.VehicleGUID == s.playerGUID {
				return
			}
		}
	}

	// No arena gate here: Unit::_EnterVehicle (Unit.cpp:13080-13131)
	// has none — the arena refusal is HandleEnterPlayerVehicle's
	// (VehicleHandler.cpp:143-144, gated in handlePlayerVehicleEnter),
	// so aura/spellclick/debug boards onto player vehicles in arena
	// still board, as in C++.

	// Unit::_EnterVehicle (Unit.cpp:13088-13101): boarding a different
	// vehicle exits the current one first through ExitVehicle() — the
	// ride aura strips from the old base and its remove leg runs
	// _ExitVehicle — instead of unseating directly, which would leave
	// the stale ride aura on the old base and the dummy aura on the
	// caster. A seat with no ride aura (Lua/debug board) keeps the
	// direct exit as its fallback. A same-vehicle re-entry on a
	// different seat exits first too, but its :13100 strip already ran
	// in the aura-apply callers (spells.go, except the aura being
	// applied), so the branch below only fires for aura-less seats and
	// keeps the direct exit. Same-seat re-entry keeps the seat
	// (Unit.cpp:13095-13096).
	if s.player.VehicleGUID != 0 && s.player.VehicleGUID != vehicleGUID {
		oldVehGUID := s.player.VehicleGUID
		if s.server != nil {
			s.server.removeVehicleControlAuraFromBase(s.player.Map, s.player.InstanceID, oldVehGUID, s.playerGUID)
		}
		if s.player.VehicleGUID != 0 {
			s.exitVehicle(ctx)
		}
	} else if s.player.VehicleGUID == vehicleGUID && !(seatID >= 0 && seatID == s.player.VehicleSeat) {
		// Same vehicle, any other seat request — including
		// seatId < 0: _EnterVehicle's else arm (Unit.cpp:13097-13101)
		// strips the old ride aura, whose unapply exits, before
		// AddPassenger scans. The old seatID >= 0 gate left a
		// seatId < 0 re-board seated, so kit.AddPassenger returned
		// the current seat and the whole JoinEvent tail re-ran on
		// it (threat re-transfer, OnAddPassenger re-fire) instead
		// of moving to the first empty enterable seat.
		s.exitVehicle(ctx)
	}

	// Unit::_EnterVehicle (Unit.cpp:13103-13107): a player boarding a
	// player-base vehicle while in combat never boards — the ride aura is
	// stripped from the base and the board aborts. Same-seat re-entry
	// returns before the gate (Unit.cpp:13095-13096), so the gate only
	// runs when the board would actually move the passenger; a
	// different-vehicle or different-seat board already exited above,
	// matching the C++ order where the exit precedes the gate.
	if !(s.player.VehicleGUID == vehicleGUID && seatID >= 0 && seatID == s.player.VehicleSeat) {
		if s.server != nil {
			if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, vehicleGUID); kit != nil && kit.IsPlayer && s.isInCombat() {
				s.server.removeVehicleControlAuraFromBase(s.player.Map, s.player.InstanceID, vehicleGUID, s.playerGUID)
				return
			}
		}
	}

	// Unit::_EnterVehicle (Unit.cpp:13095-13096): same vehicle, same seat
	// — the board is a no-op return before any JoinEvent is scheduled, so
	// none of the Execute legs run: no threat transfer (an additive
	// AddThreat — re-running it would stack the passenger's threat onto
	// the base again), no OnAddPassenger hook re-fire, no cast interrupt,
	// no pet unsummon, no cancel packet. AddPassenger below would no-op
	// into the current seat and the tail would re-run the whole JoinEvent.
	if sameSeatReentry {
		return
	}

	actualSeat := seatID
	charmFailed := false
	playerVehicleID := uint32(0)
	var boardHookBase *creatureMotion
	var seatInfo *wotlk.VehicleSeatEntry
	var seatAddon *VehicleSeatAddon
	if s.server != nil {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, vehicleGUID); kit != nil {
			// Unit::_EnterVehicle (Unit.cpp:13109-13115): a player
			// boarding a creature-base vehicle that is part of a
			// formation removes the base from its formation before
			// AddPassenger; a player base (mount kit) never carries
			// one. Runs before the seat eject below, as in C++.
			if !kit.IsPlayer {
				if base := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, vehicleGUID); base != nil {
					s.server.removeFormationMember(ctx, base)
				}
			}
			// Vehicle::AddPassenger (Vehicle.cpp:471-478): boarding a
			// specific occupied seat ejects its current occupant first,
			// of either kind — a creature occupant blocks the board
			// outright without the eject, the same leg the Lua
			// AddPassenger and debug boards ride. Skipped on a
			// same-vehicle re-entry: the board no-ops into the
			// current seat, so there is no seat to take.
			if seatID >= 0 && s.player.VehicleGUID != vehicleGUID {
				s.server.ejectVehicleSeatOccupant(ctx, s.player.Map, s.player.InstanceID, kit, vehicleGUID, seatID, s.playerGUID)
			}
			// Unit::_EnterVehicle (Unit.cpp:13124-13127): a
			// fixed-position vehicle (cannons; entries 30236/39759
			// hardcoded) roots the passenger BEFORE AddPassenger,
			// so a failed board leaves the passenger rooted (the
			// Abort aura strip's _ExitVehicle early-returns on
			// !m_vehicle and never unroots). Success re-roots via
			// the JoinEvent leg below.
			if kit.CreatureEntry == 30236 || kit.CreatureEntry == 39759 || (kit.VehicleInfo != nil && kit.VehicleInfo.Flags&wotlk.VehicleFlagFixedPosition != 0) {
				s.setRooted(true)
			}
			wasUnselectable := s.player.UnitFlags&0x02000000 != 0 // UNIT_FLAG_NOT_SELECTABLE
			assigned, si, ok := kit.AddPassenger(s.playerGUID, seatID, wasUnselectable)
			if !ok {
				// VehicleJoinEvent::Abort (Vehicle.cpp:937): a failed
				// board strips the control-vehicle aura from the base.
				s.server.removeVehicleControlAuraFromBase(s.player.Map, s.player.InstanceID, vehicleGUID, s.playerGUID)
				return
			}
			if !sameSeatReentry {
				// VehicleJoinEvent::Execute (Vehicle.cpp:837, :846-848):
				// the board strips the passenger's mounted aura and
				// drops a carried battleground flag — but only once
				// the board succeeds. AddPassenger schedules the
				// JoinEvent; a failed board aborts it instead (Abort
				// strips only the control aura), and a same-seat
				// re-entry never schedules one (Unit.cpp:13095-13096).
				// Dropping before the board lost the flag — and the
				// mount display — on a failed board.
				s.player.MountDisplayID = 0
				s.dropBattlegroundFlagIfCarried()
			}
			actualSeat = assigned
			seatInfo = si
			// VehicleJoinEvent::Execute (Vehicle.cpp:820-822): the
			// passenger's vehicle/seat stamp lands before every
			// other Execute leg, so hooks and packets below
			// observe a seated passenger.
			s.player.VehicleGUID = vehicleGUID
			s.player.VehicleSeat = assigned
			_, _, seatAddon = kit.GetSeatForPassenger(s.playerGUID)
			if kit.IsPlayer {
				playerVehicleID = kit.VehicleID
			}
			if seatInfo != nil {
				// VehicleJoinEvent::Execute (Vehicle.cpp:871-876): the
				// board charms only on a creature base — a player
				// kit never charms its passenger.
				if seatInfo.CanControl() && !kit.IsPlayer {
					// VehicleJoinEvent::Execute (Vehicle.cpp:871-881):
					// SetCharmedBy(CHARM_TYPE_VEHICLE) — the base
					// charm state lands before the client-control
					// and vehicle-bar packets it sends in C++. A
					// refusal (base already charmed) Aborts the
					// JoinEvent: no control packets, and the tail
					// below strips the ride aura instead of
					// rooting/hooking the passenger.
					if s.setVehicleCharmState(ctx, vehicleGUID) {
						s.sendClientControl(vehicleGUID, true)
						indexedSpells := s.server.loadCreatureSpellsIndexed(context.Background(), kit.CreatureEntry)
						s.sendVehiclePetSpells(ctx, vehicleGUID, kit.CreatureEntry, indexedSpells[:])
					} else {
						charmFailed = true
					}
				}
				if seatInfo.HasFlag(wotlk.VehicleSeatFlagPassengerNotSelectable) {
					s.player.UnitFlags |= 0x02000000 // UNIT_FLAG_NOT_SELECTABLE
				}
			}
			// VehicleJoinEvent::Execute (Vehicle.cpp:895-896): every
			// creature the passenger threatens gains the vehicle base
			// on its threat list with the passenger's threat value,
			// ahead of the AI PassengerBoarded / OnAddPassenger hooks
			// below. Runs for a player base too — C++ transfers to
			// Target->GetBase() regardless of its type.
			// VehicleJoinEvent::Execute (Vehicle.cpp:883): the board
			// breaks the passenger's target for everyone in range.
			if !charmFailed {
				s.server.sendPassengerClearTarget(s.player.Map, s.player.InstanceID, s.playerGUID, s.player.X, s.player.Y, s.player.Z, s.currentPlayerPhaseMask(), 0)
				s.server.transferPassengerThreatToVehicleBase(s.player.Map, s.player.InstanceID, s.playerGUID, vehicleGUID)
			}
			// VehicleJoinEvent::Execute (Vehicle.cpp:897-906): the
			// PassengerBoarded / OnAddPassenger hooks run LAST,
			// after the interrupt, pet, transport-stamp and root
			// legs below — captured here, fired at the tail.
			// Creature bases only; player bases (mount kits) stay
			// silent per the C++ TYPEID_UNIT gate.
			if !kit.IsPlayer && !charmFailed {
				boardHookBase = s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, vehicleGUID)
			}
			// VehicleJoinEvent::Execute (Vehicle.cpp:825-832): boarding
			// the last usable seat clears the base's spell-click flag;
			// the helper no-ops for a player base (no creature motion,
			// no UNIT_NPC_FLAGS field in Go).
			s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, vehicleGUID)
		}
	}

	// VehicleAI::OnCharmed (CombatAI.cpp:295-306), charmed branch: a
	// vehicle in use again is no longer marked for dismiss, so a
	// re-boarding passenger clears the timer armed by exitVehicle.
	if s.server != nil {
		if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, vehicleGUID); motion != nil && s.server.isVehicleAI(motion) {
			motion.VehicleDismiss = false
			motion.VehicleDismissAt = time.Time{}
		}
	}

	// VehicleJoinEvent::Execute (Vehicle.cpp:836-837): boarding interrupts the
	// passenger's non-melee spells, and (Vehicle.cpp:837) strips mounted
	// auras; (Vehicle.cpp:849-850) the board stops the player's charm and
	// bind-sight — a mind-controlled unit is released, a farsight/possess
	// viewpoint is dropped — ahead of the pet unsummon below; the pet is
	// temporarily unsummoned unless the seat carries
	// VEHICLE_SEAT_FLAG_B_KEEP_PET (Vehicle.cpp:852-853).
	s.interruptCurrentCast()
	s.interruptCurrentChannel()
	s.clearOtherMountedAuras(0)
	if !sameSeatReentry {
		s.stopCastingBindSight()
		s.stopPlayerCharmOnVehicleBoard(ctx, vehicleGUID)
	}
	if seatInfo == nil || !seatInfo.HasFlag(wotlk.VehicleSeatFlagBKeepPet) {
		s.temporarilyUnsummonPet(ctx)
	}

	s.player.VehicleGUID = vehicleGUID
	s.player.VehicleSeat = actualSeat
	// VehicleJoinEvent::Execute (Vehicle.cpp:865-869): the board stamps
	// the passenger's movement info with the transport seat offsets
	// (time 0, the assigned seat, the base GUID). The create block
	// carries it (movementInfoForCreate, movement.go:1482-1493:
	// MOVEMENTFLAG_ONTRANSPORT plus the GUID, offsets and seat), and
	// the exit leg resets it (the inherit-or-reset arm in exitVehicle)
	// or the next client movement ack overwrites it
	// (movement.go:964-985).
	if seatInfo != nil {
		s.player.TransportGUID = vehicleGUID
		s.player.TransportX, s.player.TransportY, s.player.TransportZ = seatInfo.AttachmentOffsetX, seatInfo.AttachmentOffsetY, seatInfo.AttachmentOffsetZ
		s.player.TransportO = 0
		if seatAddon != nil {
			s.player.TransportO = seatAddon.SeatOrientationOffset
		}
		s.player.TransportSeat = actualSeat
	}
	if charmFailed {
		// VehicleJoinEvent::Abort (Vehicle.cpp:923-945) on the
		// SetCharmedBy refusal above: the pre-charm Execute legs
		// (interrupt/mount strip, charm/bind-sight stop, pet
		// unsummon, transport stamp) already ran, as in C++; the
		// Abort strips the passenger's CONTROL_VEHICLE auras from
		// the base, whose remove leg exits the passenger, and the
		// clear-target/root/spline/threat/hook legs after the
		// charm point never run. The cancel-expected-ride packet
		// is a pre-charm leg (Vehicle.cpp:851), so it still sends.
		s.sendCancelExpectedRideVehicleAura()
		if s.server != nil {
			s.server.removeVehicleControlAuraFromBase(s.player.Map, s.player.InstanceID, vehicleGUID, s.playerGUID)
		}
		if s.player.VehicleGUID == vehicleGUID {
			s.exitVehicle(ctx)
		}
		s.sendPlayerMountUpdate()
		s.sendPlayerUpdate()
		return
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:881): the board roots the
	// passenger (SetControlled(true, UNIT_STATE_ROOT), SMSG_FORCE_ROOT).
	s.setRooted(true)
	if boardHookBase != nil && s.server != nil {
		// VehicleJoinEvent::Execute (Vehicle.cpp:900-902): the AI
		// PassengerBoarded(true) call precedes the OnAddPassenger
		// script hook.
		s.server.smartPassengerBoarded(ctx, boardHookBase, s.playerGUID, actualSeat, true)
		s.server.triggerVehicleEvent(scripting.VehicleEventOnAddPassenger, s.server.luaMotionCreature(boardHookBase), s.luaPlayer(), actualSeat)
	}
	if playerVehicleID != 0 {
		s.sendPlayerVehicleData(playerVehicleID)
	}
	s.sendCancelExpectedRideVehicleAura()
	s.sendPlayerMountUpdate()
	s.sendPlayerUpdate()
}

// exitVehicleTail ports the Unit::_ExitVehicle tail (Unit.cpp:13251-13266),
// shared by the player session exit (exitVehicle below) and the creature
// ExitVehicle arm (lua_creature_events.go): after the MoveTo spline the
// tail runs for BOTH passenger kinds — only the resummon is player-gated
// (Unit.cpp:13251-13252, already ported as resummonTemporaryPet), so the
// minion and accessory legs below take the passenger GUID, not a session.
func (s *Server) exitVehicleTail(ctx context.Context, mapID, instanceID uint32, baseGUID, passengerGUID uint64) {
	if s == nil || baseGUID == 0 || passengerGUID == 0 {
		return
	}
	base := s.findCreatureMotion(mapID, instanceID, baseGUID)
	// Unit::_ExitVehicle (Unit.cpp:13254-13256): a minion vehicle base
	// owned by the exiting unit despawns 1ms after the exit. IsMinion is
	// the UNIT_MASK_MINION bit (creaturemotion.go); OwnerGUID is the
	// Minion::GetOwner twin — summonTempCreature stamps the summoner GUID
	// (lua_creature_events.go) — and the TYPEID_UNIT gate rides the
	// creature-motion lookup: a player base resolves to no motion and
	// skips the leg, as in C++. DespawnOrUnsummon(1ms)
	// (Creature.cpp:2271-2276) runs UnSummon on a TempSummon and
	// ForcedDespawn otherwise; both end at despawnCreatureMotion
	// (lua_creature_events.go), so the 1ms delay rides time.AfterFunc
	// like creature:Despawn(ms).
	if base != nil && base.IsMinion && base.OwnerGUID == passengerGUID {
		bmap, binst, bguid := base.Map, base.InstanceID, base.GUID
		time.AfterFunc(time.Millisecond, func() {
			s.despawnCreatureMotion(context.Background(), bmap, binst, bguid)
		})
	}
	// Unit::_ExitVehicle (Unit.cpp:13258-13266): an accessory passenger
	// dies with a just-died base, else unsummons after 2000ms. The
	// UNIT_MASK_ACCESSORY bit is the passenger motion's
	// VehicleAccessoryMinion (Vehicle.cpp:404 — InstallAccessory sets it
	// for minion accessories only), so a player passenger never carries
	// it and this leg is a no-op on the player path by construction.
	passenger := s.findCreatureMotion(mapID, instanceID, passengerGUID)
	if passenger == nil || !passenger.VehicleAccessoryMinion {
		return
	}
	// C++ reads the base's getDeathState() == JUST_DIED, but Go never
	// stores JUST_DIED — applyCreatureDeathState promotes it to CORPSE
	// at once (creaturemotion.go) — so the observable twin of a just-died
	// base is a dead base: Health 0 or a non-ALIVE DeathState.
	// A player base has no motion; its Health read is the same dead test.
	baseDead := false
	if base != nil {
		baseDead = base.Health == 0 || base.DeathState != creatureDeathAlive
	} else if baseSess := s.findSessionByGUID(baseGUID); baseSess != nil && baseSess.player != nil {
		baseDead = baseSess.player.Health == 0
	}
	if baseDead {
		// Unit.cpp:13261-13262: setDeathState(JUST_DIED) — the
		// applyCreatureDeathState twin, which runs the Creature
		// JUST_DIED arm and promotes to CORPSE.
		s.applyCreatureDeathState(ctx, passenger, creatureDeathJustDied)
	} else {
		// Unit.cpp:13265: ToTempSummon()->UnSummon(2000) — the
		// unsummonEjectedVehicleAccessory twin (2s delayed expiry),
		// shared with the evade-reinstall and respawn eject paths.
		s.unsummonEjectedVehicleAccessory(passenger, true)
	}
}

// ejectVehicleSeatOccupant ejects the occupant of one specific seat via
// the full Unit::_ExitVehicle twin (Unit.cpp:13191-13266), shared by
// every AddPassenger caller that boards a specific seat:
// Vehicle::AddPassenger (Vehicle.cpp:471-478) ejects the seat's current
// occupant first — passenger->ExitVehicle() — before the new passenger
// boards, for a passenger of EITHER kind. The kit allocator cannot do
// it (no server handle), so the eject lives here and the callers run it
// before kit.AddPassenger, the same order as C++ (eject at AddPassenger
// time, the VehicleJoinEvent boards after). A player occupant exits
// through the session exitVehicle (duel forfeit, control release, exit
// position, tail); a creature occupant exits through the Lua ExitVehicle
// no-arg twin (lua_creature_events.go): exit position captured BEFORE
// the seat frees (Unit.cpp:13193), kit removal with ev6, fall-or-
// teleport, then exitVehicleTail. A stale seat — a GUID with neither
// session nor motion — frees the seat with the SmartAI
// passenger-removed event only, the reinstall twin. C++ would ASSERT
// on the missing unit (Vehicle.cpp:476; Errors.h WPAssert aborts, a
// PERFORMANCE_PROFILING build compiles it out and the null deref
// crashes instead) — the abort stays out, a stale seat is a
// bookkeeping bug, not a reason to kill the server, but the ASSERT's
// observability leg is ported: the violation is logged with the seat
// context before degrading to the seat free. Callers skip the
// call when the incoming passenger is already seated on this base: the
// board no-ops into its current seat, so there is no seat to take.
// exceptGUID is the incoming passenger; re-boarding its own seat is
// not an eject.
func (s *Server) ejectVehicleSeatOccupant(ctx context.Context, mapID, instanceID uint32, kit *VehicleKit, baseGUID uint64, seatID int8, exceptGUID uint64) {
	if s == nil || kit == nil || baseGUID == 0 || seatID < 0 {
		return
	}
	occupant := kit.GetPassenger(seatID)
	if occupant == 0 || occupant == exceptGUID {
		return
	}
	if occSess := s.findSessionByGUID(occupant); occSess != nil {
		// Vehicle::AddPassenger (Vehicle.cpp:471-478) ejects the
		// seat's occupant through ExitVehicle() — the ride aura
		// strips from the base first and its remove leg runs
		// _ExitVehicle — instead of unseating directly, which would
		// leave the stale ride aura on the base and the dummy aura
		// on the caster. A seat with no ride aura (Lua/debug board)
		// keeps the direct exit as its fallback.
		s.removeVehicleControlAuraFromBase(mapID, instanceID, baseGUID, occupant)
		if occSess.player != nil && occSess.player.VehicleGUID != 0 {
			occSess.exitVehicle(ctx)
		}
		return
	}
	occMotion := s.findCreatureMotion(mapID, instanceID, occupant)
	if occMotion == nil {
		// Vehicle::AddPassenger (Vehicle.cpp:471-478): C++ ASSERTs
		// the occupant resolves to a unit before ejecting it; the
		// abort stays out (see the function header), but the
		// violation is logged with the seat context before
		// degrading to the seat free.
		if s.Logger != nil {
			s.Logger.Error("stale vehicle seat occupant has no unit", "baseGUID", baseGUID, "seat", seatID, "occupantGUID", occupant)
		}
		freedSeat, _, _, _ := kit.RemovePassenger(occupant)
		if base := s.findCreatureMotion(mapID, instanceID, baseGUID); base != nil {
			s.smartPassengerBoarded(ctx, base, occupant, freedSeat, false)
		}
		return
	}
	// Vehicle::AddPassenger (Vehicle.cpp:471-478) ejects the seat's
	// occupant through ExitVehicle() — the ride aura strips from the
	// base first and its remove leg runs _ExitVehicle through
	// removeCreatureVehicleSeat — instead of unseating directly. A
	// strip-unseated occupant already rode the exit position,
	// fall-or-teleport and tail legs inside that path, so only the
	// passenger-list sync remains; a seat with no ride aura
	// (Lua/debug board) keeps the direct _ExitVehicle twin below as
	// its fallback.
	s.removeVehicleControlAuraFromBase(mapID, instanceID, baseGUID, occupant)
	s.motionMu.Lock()
	stillSeated := false
	if m, ok := s.motionMapLocked(mapID, instanceID)[occupant]; ok && m != nil && m.VehicleGUID == baseGUID {
		stillSeated = true
	}
	s.motionMu.Unlock()
	if !stillSeated {
		s.syncCreatureVehiclePassengers(occMotion)
		return
	}
	// Unit::_ExitVehicle (Unit.cpp:13215-13234): the exit position is
	// the vehicle base position with the passenger's orientation, then
	// the ModifyVehiclePassengerExitPos override, then the seat addon's
	// Offset/Dest transform — captured BEFORE the seat frees below
	// (Unit.cpp:13193), via the creatureVehicleExitPosition twin.
	baseMotion := s.findCreatureMotion(mapID, instanceID, baseGUID)
	exitX, exitY, exitZ, exitO := s.creatureVehicleExitPosition(baseGUID, occMotion, baseMotion)
	phase := uint32(0)
	s.motionMu.Lock()
	phase = occMotion.PhaseMask
	s.motionMu.Unlock()
	s.luaVehicleRemovePassenger(ctx, &luaVehicleRef{server: s, mapID: mapID, instanceID: instanceID, baseGUID: baseGUID}, occupant)
	s.motionMu.Lock()
	m2, m2ok := s.motionMapLocked(mapID, instanceID)[occupant]
	canFly := false
	if m2ok {
		m2.X, m2.Y, m2.Z, m2.Orientation = exitX, exitY, exitZ, exitO
		m2.Moving = false
		canFly = m2.CanFly || m2.Flying
	}
	s.motionMu.Unlock()
	// Unit::_ExitVehicle (Unit.cpp:13238-13249): the fall-or-teleport
	// twin from the Lua ExitVehicle arm (lua_creature_events.go).
	falling := false
	if m2ok && !canFly {
		height := exitZ + s.vehicleBaseCollisionHeight(mapID, instanceID, baseGUID)
		level, ground := s.mapWaterOrGroundLevel(mapID, exitX, exitY, height, terrainDefaultCollisionHeight)
		if level > terrainInvalidHeight && height > level {
			falling = s.launchCreatureFallSpline(m2, exitX, exitY, ground, movementInformVehicleExit)
		}
	}
	if !falling {
		_, nearby := buildTeleportMovementPackets(occupant, movementInfo{Time: s.gameTimeMilliseconds(), X: exitX, Y: exitY, Z: exitZ, Orientation: exitO})
		s.broadcastCreatureTeleportMovement(mapID, instanceID, occupant, exitX, exitY, exitZ, exitX, exitY, nearby, phase)
	}
	s.syncCreatureVehiclePassengers(occMotion)
	// Unit::_ExitVehicle tail (Unit.cpp:13251-13266), shared with the
	// player path via exitVehicleTail.
	s.exitVehicleTail(ctx, mapID, instanceID, baseGUID, occupant)
}

// exitVehicle removes the session's player from their current vehicle.
// Reference: Unit::_ExitVehicle (Unit.cpp:8365) & Vehicle::RemovePassenger (Vehicle.cpp:498-543).
func (s *session) exitVehicle(ctx context.Context) {
	if s == nil || s.player == nil || s.player.VehicleGUID == 0 {
		return
	}

	oldVehGUID := s.player.VehicleGUID
	playerVehicleID := uint32(0)
	var seatAddon *VehicleSeatAddon
	seatedOnOtherMap := false
	if s.server != nil {
		kits := s.server.findVehicleKits(oldVehGUID)
		// The seat addon and control handling ride the kit the
		// passenger is actually seated in, preferring the
		// passenger's own map/instance key; a kit keyed elsewhere
		// (a base that teleported away) still seats the passenger,
		// so its seat is removed below even though the same-map
		// lookup the old code used missed it entirely.
		// The old same-map lookup sent the vehicle-data clear for a
		// player kit even when the passenger was not seated in it
		// (stale VehicleGUID); keep that arm keyed the same way.
		for _, loc := range kits {
			if loc.key.MapID == s.player.Map && loc.key.InstanceID == s.player.InstanceID && loc.kit.IsPlayer {
				playerVehicleID = loc.kit.VehicleID
				break
			}
		}
		var primary *VehicleKit
		primarySameKey := false
		for _, loc := range kits {
			if _, seatInfo, _ := loc.kit.GetSeatForPassenger(s.playerGUID); seatInfo == nil {
				continue
			}
			if loc.key.MapID == s.player.Map && loc.key.InstanceID == s.player.InstanceID {
				primary = loc.kit
				primarySameKey = true
				break
			}
			if primary == nil {
				primary = loc.kit
			}
		}
		if primary != nil {
			if primary.IsPlayer && playerVehicleID == 0 {
				playerVehicleID = primary.VehicleID
			}
			// Unit::_ExitVehicle (Unit.cpp:13193): the seat addon is
			// captured BEFORE RemovePassenger — after removal the seat is
			// empty and the lookup finds nothing.
			seatAddon = primary.GetSeatAddonForSeatOfPassenger(s.playerGUID)
			seatedOnOtherMap = !primarySameKey
		}
		var seatInfo *wotlk.VehicleSeatEntry
		var seatID int8
		wasUnselectable := false
		for _, loc := range kits {
			removedSeat, si, wu, ok := loc.kit.RemovePassenger(s.playerGUID)
			if ok && loc.kit == primary {
				seatID, seatInfo, wasUnselectable = removedSeat, si, wu
			}
		}
		// Vehicle::RemovePassenger (Vehicle.cpp:508-509): freeing a
		// usable seat restores the base's spell-click flag.
		s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, oldVehGUID)
		if seatInfo != nil {
			// Vehicle::RemovePassenger (Vehicle.cpp:517-518): the
			// charm drops only off a creature base — a player kit
			// never charmed, so there is nothing to release.
			if seatInfo.CanControl() && primary != nil && !primary.IsPlayer {
				// Vehicle::RemovePassenger (Vehicle.cpp:517-518):
				// RemoveCharmedBy's vehicle arm clears the base
				// charm state ahead of the client-control packets.
				s.clearVehicleCharmState(ctx, oldVehGUID)
				s.sendClientControl(oldVehGUID, false)
				// Unit::RemoveCharmedBy CHARM_TYPE_VEHICLE
				// (Unit.cpp:11975-11976): leaving the vehicle also
				// hands client control back to the charmer — the
				// control(false) on the vehicle alone left the
				// passenger's own control unrestored on the wire.
				s.sendClientControl(s.playerGUID, true)
				s.sendVehiclePetSpells(ctx, 0, 0, nil)
			}
			// Vehicle::RemovePassenger (Vehicle.cpp:928-930): the
			// NOT_SELECTABLE flag is only cleared when the passenger
			// did not carry it before boarding.
			if seatInfo.HasFlag(wotlk.VehicleSeatFlagPassengerNotSelectable) && !wasUnselectable {
				s.player.UnitFlags &^= 0x02000000
			}
		}
		// Vehicle::RemovePassenger (Vehicle.cpp:518-529) transport
		// inherit-or-reset leg.
		if primary != nil {
			s.inheritOrResetPlayerVehicleTransport(primary, oldVehGUID)
		} else if moGUID := s.server.playerTransportGUID(s.player); moGUID != 0 {
			// No kit seats the passenger (stale VehicleGUID): the
			// board stamp still names the vehicle as TransportGUID.
			// The base's GetTransport (playerTransportGUID, MO-only)
			// is the only transport the passenger can still ride;
			// stamp it with a standing seat instead of the stale
			// vehicle GUID.
			s.player.TransportGUID = moGUID
			s.player.TransportSeat = -1
		} else {
			s.player.TransportGUID = 0
			s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = 0, 0, 0, 0
			s.player.TransportSeat = -1
		}
		// Vehicle::RemovePassenger (Vehicle.cpp:533): a flying
		// passenger is handed the parachute spell as a triggered
		// cast from the base.
		s.castVehicleExitParachute(ctx, oldVehGUID)
		// Vehicle::RemovePassenger (Vehicle.cpp:535-539): the AI
		// PassengerBoarded(false) and OnRemovePassenger hooks run
		// LAST in the removal — after the NPC-flag restore, the
		// charm drop, the NOT_SELECTABLE restore, the transport
		// leg and the parachute — for creature bases only;
		// seatInfo is set exactly when the primary-kit removal
		// succeeded. The old position fired them before the charm
		// and flag legs, so a handler observed state C++ had
		// already cleared.
		if primary != nil && !primary.IsPlayer && seatInfo != nil {
			if base := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, oldVehGUID); base != nil {
				s.server.smartPassengerBoarded(ctx, base, s.playerGUID, seatID, false)
				s.server.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.server.luaMotionCreature(base), s.luaPlayer())
			}
		}
	}

	// Unit::_ExitVehicle (Unit.cpp:13199-13200): a player leaving a vehicle
	// mid-mounted-duel forfeits it — DuelComplete(DUEL_FLED), partner as
	// winner — matching the out-of-bounds fled arm's endDuel(false,
	// duelPartner, true) call. Runs after RemovePassenger above, as in C++.
	if s.duelPartner != 0 && s.duelMounted {
		s.endDuel(false, s.duelPartner, true)
	}

	// Unit::_ExitVehicle (Unit.cpp:13202): SetControlled(false, ROOT)
	// runs before the exit position is computed — the unroot packet
	// precedes the exit spline launch (:13246). VehicleJoinEvent::Execute
	// (Vehicle.cpp:881) roots the passenger on board; the exit clears
	// it — unless a MOD_ROOT aura holds the root, where
	// SetControlled early-returns (Unit.cpp:11537-11543) with no
	// unroot packet and the ROOT state retained.
	if !s.hasAuraType(spellAuraModRoot) {
		s.setRooted(false)
	}

	// VehicleAI::OnCharmed (CombatAI.cpp:295-306): when the last passenger
	// leaves a conditioned vehicle that is no longer in use and no longer
	// charmed, the vehicle is marked for dismiss. The charm state cleared
	// above (clearVehicleCharmState) plus the freed seat are exactly the
	// OnCharmed inputs; the 5s timer is armed here and consumed by the
	// vehicle step, and boarding again clears it (enterVehicle).
	if s.server != nil && oldVehGUID != 0 {
		kits := s.server.findVehicleKits(oldVehGUID)
		inUse := false
		motionMap, motionInstance := s.player.Map, s.player.InstanceID
		for _, loc := range kits {
			if loc.kit.IsVehicleInUse() {
				inUse = true
			}
			if loc.key.MapID == s.player.Map && loc.key.InstanceID == s.player.InstanceID {
				motionMap, motionInstance = loc.key.MapID, loc.key.InstanceID
			}
		}
		if len(kits) > 0 && !inUse {
			if motion := s.server.findCreatureMotion(motionMap, motionInstance, oldVehGUID); motion != nil && s.server.isVehicleAI(motion) && s.server.vehicleHasConditions(ctx, motion.Entry) {
				motion.VehicleDismiss = true
				motion.VehicleDismissAt = time.Now().Add(5 * time.Second)
			}
		}
	}

	// Unit::_ExitVehicle (Unit.cpp:13207): the fall baseline resets to
	// the exit position.
	s.lastFallZ = s.player.Z
	s.lastFallTime = 0

	// Unit::_ExitVehicle (Unit.cpp:13215-13234): the exit position is the
	// vehicle base position with the passenger's orientation, then the
	// seat addon's Offset/Dest arms. A passenger seated in a kit keyed
	// on another map/instance keeps its own coordinates: the base
	// position on that other map is not a position on the passenger's
	// map, so applying it would strand the passenger at foreign
	// coordinates on its own map.
	// A far-teleport-pending passenger's coords are its teleport
	// destination, folded in at initiation (commands.go) — C++ keeps the
	// pending destination apart from position (m_teleport_dest,
	// Player.cpp:1796; the ack moves to GetTeleportDest(),
	// MovementHandler.cpp:55), so _ExitVehicle's exit position never
	// clobbers it. The other-map skip above covers a kit keyed on the
	// origin map; this covers a passenger re-boarded onto a
	// destination-map kit while pending, where the kit key matches and
	// the exit position would otherwise overwrite the destination the
	// ack still has to land on.
	if !seatedOnOtherMap && !s.farTeleportPending {
		// Unit::_ExitVehicle (Unit.cpp:13246-13249): the exit is a
		// MoveSplineInit::MoveTo to the exit position at height =
		// exitZ + base collision height, with SetFacing and
		// SetTransportExit — the launchPlayerExitVehicleSpline leg.
		// A failed launch (dead player, sub-0.001 speed) falls back
		// to the instant snap, preserving the old behavior.
		exitX, exitY, exitZ, exitO := s.vehicleExitPosition(oldVehGUID, seatAddon)
		exitHeight := exitZ
		if s.server != nil {
			exitHeight += s.server.vehicleBaseCollisionHeight(s.player.Map, s.player.InstanceID, oldVehGUID)
		}
		if !s.launchPlayerExitVehicleSpline(exitX, exitY, exitHeight, exitO) {
			s.applyVehicleExitPosition(oldVehGUID, seatAddon)
		}
	}

	// Unit::_ExitVehicle (Unit.cpp:13251-13252): a temporarily-unsummoned
	// pet is resummoned after the MoveTo spline launch (:13246-13249),
	// so it runs after the exit position above, not before it.
	s.resummonTemporaryPet(ctx)

	// Unit::_ExitVehicle tail (Unit.cpp:13254-13266): the tail follows the
	// MoveTo spline launch (:13246-13249), so it runs after the exit
	// position above, not before it. A minion vehicle base owned by the
	// exiting player despawns 1ms after the exit; the accessory legs
	// cannot fire for a player passenger (a player never carries
	// UNIT_MASK_ACCESSORY) and ride the same helper for the creature
	// ExitVehicle arm, which calls it once on its own path.
	s.server.exitVehicleTail(ctx, s.player.Map, s.player.InstanceID, oldVehGUID, s.playerGUID)

	s.player.VehicleGUID = 0
	s.player.VehicleSeat = -1
	if playerVehicleID != 0 {
		s.sendPlayerVehicleData(0)
	}
	s.sendPlayerUpdate()
}

// ejectVehiclePassengersAtMapLeave mirrors the far-teleport map-leave in
// Player::TeleportTo (Player.cpp:1855-1860): oldmap->RemovePlayerFromMap ->
// Player::RemoveFromWorld (Player.cpp:1992) -> Unit::RemoveFromWorld
// (Unit.cpp:9789) -> RemoveVehicleKit -> Uninstall -> RemoveAllPassengers
// (Vehicle.cpp:253), which removes CONTROL_VEHICLE auras on the base and
// whose unapply exits each passenger. The near branch has no
// RemovePlayerFromMap, so it never runs this. Go has no RemoveFromWorld
// step, so the caller runs this in the far branch BEFORE the Map/coords
// overwrite, while the base still stands on the origin map: exit positions
// read the base session's current coords (applyVehicleExitPosition), so
// an ack-time eject would strand passengers at destination coords on the
// origin map. A kit already dropped (chained teleport, logout drain) reads
// as no kits and no 236 auras, so the helper is a safe no-op there.
func (s *session) ejectVehiclePassengersAtMapLeave(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	// Vehicle::RemoveAllPassengers order: the 236 auras on the base go
	// first, and their remove tails exit the aura-boarded passengers;
	// the snapshot-then-remove shape mirrors
	// removeAurasWithInterruptFlags (movement.go).
	var controlSpells []uint32
	s.castMu.Lock()
	var snapshot []*activeAura
	for _, aura := range s.activeAuras {
		if aura != nil {
			snapshot = append(snapshot, aura)
		}
	}
	s.castMu.Unlock()
	for _, aura := range snapshot {
		if s.activeAuraHasEffect(aura, spellAuraControlVehicle) {
			controlSpells = append(controlSpells, aura.SpellID)
		}
	}
	for _, spellID := range controlSpells {
		s.removeAura(spellID)
	}
	// Packet/spell-click boardings carry no aura, so any passenger still
	// seated after the aura sweep exits directly; the GUID scan covers a
	// kit keyed on the origin map, not just the base's current key.
	for _, loc := range s.server.findVehicleKits(s.playerGUID) {
		for _, pg := range loc.kit.seatedPassengerGUIDs() {
			if pg == s.playerGUID {
				continue
			}
			if ps := s.server.findSessionByGUID(pg); ps != nil && ps.player != nil {
				ps.exitVehicle(ctx)
			}
		}
		s.server.removeVehicleKit(loc.key.MapID, loc.key.InstanceID, s.playerGUID)
	}
}

// releaseVehicleStateAtLogout mirrors Unit::RemoveFromWorld
// (Unit.cpp:9786-9802): a leaving vehicle base drops its kit first
// (RemoveVehicleKit -> Uninstall -> RemoveAllPassengers), then a leaving
// passenger exits (ExitVehicle). It runs after the logout save, matching
// C++ SaveToDB-before-RemovePlayerFromMap, so the saved position is the
// riding position, not the exit position. The passenger arm deliberately
// does NOT call exitVehicle: a full exit would resummon a
// temporarily-unsummoned pet into a discarded session (spawnPet) and send
// control/update packets to a departing client, while the seat release
// itself is the only durable effect — the logger's player object is
// discarded below. A 236-boarded logger is already freed before this runs
// by the leave-world sweep (the base's remove tail exits the caster), so
// this arm covers the packet/spell-click boardings that carry no aura.
func (s *session) releaseVehicleStateAtLogout(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	// A base that far-teleported before logging out left its kit keyed
	// on the origin map/instance, so the base's current key misses it
	// and the origin kit — ghost seats and all — would survive the
	// session discard. The GUID scan finds every kit for the base,
	// ejects its seated passengers from each, and drops each kit under
	// its own key; a kit on the current key is the normal case and
	// behaves exactly as before.
	for _, loc := range s.server.findVehicleKits(s.playerGUID) {
		for _, pg := range loc.kit.seatedPassengerGUIDs() {
			if pg == s.playerGUID {
				continue
			}
			if ps := s.server.findSessionByGUID(pg); ps != nil && ps.player != nil {
				ps.exitVehicle(ctx)
			}
		}
		s.server.removeVehicleKit(loc.key.MapID, loc.key.InstanceID, s.playerGUID)
	}
	if s.player.VehicleGUID != 0 {
		vehGUID := s.player.VehicleGUID
		// The logger-as-passenger arm is GUID-scoped for the mirror
		// case: a logger drained from a pending far teleport carries
		// the destination map with the origin instance, which misses
		// the origin-keyed kit under the logger's own key. The
		// conditioned-vehicle dismiss motion lookup rides the kit's
		// own key for the same reason.
		kits := s.server.findVehicleKits(vehGUID)
		vehicleFired := false
		for _, loc := range kits {
			if seatID, removedSeatInfo, _, ok := loc.kit.RemovePassenger(s.playerGUID); ok {
				if removedSeatInfo != nil && removedSeatInfo.CanControl() && !loc.kit.IsPlayer {
					// RemovePassenger's RemoveCharmedBy leg
					// (Vehicle.cpp:517-518): the base must not stay
					// charmed by a departed passenger. No packets —
					// the session is being discarded.
					s.clearVehicleCharmState(ctx, vehGUID)
				}
				// Vehicle::RemovePassenger (Vehicle.cpp:508-509):
				// freeing a usable seat restores the base's NPC flag
				// for either base kind — SPELLCLICK on a creature,
				// PLAYER_VEHICLE on a player base, whose flag the
				// creature-only gate below never restored.
				s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, vehGUID)
				if !vehicleFired && !loc.kit.IsPlayer {
					// Logout removal is still a Vehicle::RemovePassenger
					// fire for creature bases (Vehicle.cpp:538-539); the
					// first successful removal fires once, matching the
					// single C++ vehicle the passenger sat in.
					if base := s.server.findCreatureMotion(loc.key.MapID, loc.key.InstanceID, vehGUID); base != nil {
						// Vehicle::RemovePassenger (Vehicle.cpp:536-539):
						// the AI PassengerBoarded(false) call precedes
						// the OnRemovePassenger script hook.
						s.server.smartPassengerBoarded(ctx, base, s.playerGUID, seatID, false)
						s.server.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.server.luaMotionCreature(base), s.luaPlayer())
						vehicleFired = true
					}
				}
			}
		}
		if len(kits) > 0 {
			inUse := false
			motionMap, motionInstance := kits[0].key.MapID, kits[0].key.InstanceID
			for _, loc := range kits {
				if loc.kit.IsVehicleInUse() {
					inUse = true
				}
				if loc.key.MapID == s.player.Map && loc.key.InstanceID == s.player.InstanceID {
					motionMap, motionInstance = loc.key.MapID, loc.key.InstanceID
				}
			}
			if !inUse {
				if motion := s.server.findCreatureMotion(motionMap, motionInstance, vehGUID); motion != nil && s.server.isVehicleAI(motion) && s.server.vehicleHasConditions(ctx, motion.Entry) {
					motion.VehicleDismiss = true
					motion.VehicleDismissAt = time.Now().Add(5 * time.Second)
				}
			}
		}
		s.player.VehicleGUID = 0
		s.player.VehicleSeat = -1
	}
}

// applyVehicleSeatExitAddon applies a seat addon's exit parameters to an exit
// position whose orientation is the passenger's: Offset rotates the addon XYZO
// by that orientation (Position::RelocateOffset, Position.cpp:36-42), Dest
// replaces the position outright, None leaves it alone.
// Reference: Unit::_ExitVehicle (Unit.cpp:13229-13234).
func applyVehicleSeatExitAddon(x, y, z, o float32, addon *VehicleSeatAddon) (float32, float32, float32, float32) {
	if addon == nil {
		return x, y, z, o
	}
	switch addon.ExitParameter {
	case wotlk.VehicleExitParamOffset:
		// Position::RelocateOffset (Position.cpp:36-42): sin(O+PI) is -sin(O).
		cosO := float32(math.Cos(float64(o)))
		sinO := float32(math.Sin(float64(o)))
		x += addon.ExitParamX*cosO - addon.ExitParamY*sinO
		y += addon.ExitParamY*cosO + addon.ExitParamX*sinO
		z += addon.ExitParamZ
		o = normalizeOrientation(o + addon.ExitParamO)
	case wotlk.VehicleExitParamDest:
		x, y, z, o = addon.ExitParamX, addon.ExitParamY, addon.ExitParamZ, addon.ExitParamO
	}
	return x, y, z, o
}

// vehicleExitPosition resolves the passenger's exit coordinates without
// writing them: the vehicle base position with the passenger's
// orientation, then the seat addon's Offset/Dest arms.
// Reference: Unit::_ExitVehicle (Unit.cpp:13215-13234).
func (s *session) vehicleExitPosition(vehicleGUID uint64, addon *VehicleSeatAddon) (float32, float32, float32, float32) {
	if s == nil || s.player == nil {
		return 0, 0, 0, 0
	}
	baseX, baseY, baseZ := s.player.X, s.player.Y, s.player.Z
	if s.server != nil {
		// Unit::_ExitVehicle (Unit.cpp:13222): the exit position is
		// the vehicle BASE position — a creature base resolves
		// through the motion registry, not only a player base
		// through its session; the passenger's own seat-offset
		// position is only the unresolvable-base fallback.
		if base := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, vehicleGUID); base != nil {
			s.server.motionMu.Lock()
			baseX, baseY, baseZ = base.X, base.Y, base.Z
			s.server.motionMu.Unlock()
		} else if baseSess := s.server.findSessionByGUID(vehicleGUID); baseSess != nil && baseSess.player != nil {
			baseX, baseY, baseZ = baseSess.player.X, baseSess.player.Y, baseSess.player.Z
		}
	}
	o := s.player.Orientation
	return applyVehicleSeatExitAddon(baseX, baseY, baseZ, o, addon)
}

// applyVehicleExitPosition resolves the passenger's exit coordinates.
// Reference: Unit::_ExitVehicle (Unit.cpp:13215-13234).
func (s *session) applyVehicleExitPosition(vehicleGUID uint64, addon *VehicleSeatAddon) {
	if s == nil || s.player == nil {
		return
	}
	x, y, z, o := s.vehicleExitPosition(vehicleGUID, addon)
	s.player.X, s.player.Y, s.player.Z, s.player.Orientation = x, y, z, o
}

// castVehicleExitParachute mirrors the flyable-vehicle leg of
// Vehicle::RemovePassenger (Vehicle.cpp:533): a flying passenger is handed
// the parachute spell (VEHICLE_SPELL_PARACHUTE, 45472) as a triggered cast
// from the vehicle base. The flying check is Unit::IsFlying (Unit.h:1644) —
// FLYING or DISABLE_GRAVITY on the passenger's movement info, the same
// predicate player:IsFlying reads. The cast rides the triggered funnel, so
// it lands as the slow-fall aura (SPELL_AURA_FEATHER_FALL) once the 45472
// row is seeded; the seed DBC carries no 45472 row today, so the funnel
// fails closed until the seed axis resumes.
func (s *session) castVehicleExitParachute(ctx context.Context, baseGUID uint64) {
	if s == nil || s.player == nil || s.server == nil || baseGUID == 0 {
		return
	}
	mi, ok := s.lastMovementInfoSnapshot()
	if !ok || mi.Flags&(movementFlying|movementDisableGravity) == 0 {
		return
	}
	if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, baseGUID); motion != nil {
		s.server.castCreatureSpellTriggered(ctx, motion, wotlk.VehicleSpellParachute, s.playerGUID)
		return
	}
	if baseSess := s.server.findSessionByGUID(baseGUID); baseSess != nil && baseSess.player != nil {
		baseSess.castSpellDirect(ctx, wotlk.VehicleSpellParachute, s.playerGUID)
		return
	}
	s.castSpellDirect(ctx, wotlk.VehicleSpellParachute, s.playerGUID)
}

// castCreatureVehicleExitParachute is the creature-passenger twin of
// castVehicleExitParachute: Vehicle::RemovePassenger (Vehicle.cpp:533)
// hands a flying passenger the parachute spell (VEHICLE_SPELL_PARACHUTE,
// 45472) as a triggered cast from the vehicle base. The flying check is
// Unit::IsFlying (Unit.h:1644) — MOVEMENTFLAG_FLYING or
// MOVEMENTFLAG_DISABLE_GRAVITY on the passenger's movement info, the
// kill.go wasFlying twin — not the template CanFly capability: a
// grounded flight-capable creature is not flying, and a
// gravity-disabled one is. The cast rides the triggered funnel, so it lands as the
// slow-fall aura once the 45472 row is seeded; the seed DBC carries no
// 45472 row today, so the funnel fails closed until the seed axis
// resumes — the same dormancy as the player leg.
func (s *Server) castCreatureVehicleExitParachute(ctx context.Context, baseGUID uint64, passenger *creatureMotion) {
	if s == nil || baseGUID == 0 || passenger == nil {
		return
	}
	if !passenger.GravityDisabled && passenger.MoveFlagsRaw&movementFlying == 0 &&
		!(passenger.MovementInfoSet && passenger.MovementInfo.Flags&movementFlying != 0) {
		return
	}
	if motion := s.findCreatureMotion(passenger.Map, passenger.InstanceID, baseGUID); motion != nil {
		s.castCreatureSpellTriggered(ctx, motion, wotlk.VehicleSpellParachute, passenger.GUID)
		return
	}
	if baseSess := s.findSessionByGUID(baseGUID); baseSess != nil && baseSess.player != nil {
		baseSess.castSpellDirect(ctx, wotlk.VehicleSpellParachute, passenger.GUID)
		return
	}
}

// applyControlVehicleSeatChange runs the literal C++ ChangeAmount seat
// switch (AuraEffect::ChangeAmount, SpellAuraEffects.cpp:662-683) for a
// SPELL_AURA_CONTROL_VEHICLE re-cast merge: the unapply leg removes the
// passenger from the kit first - Vehicle::RemovePassenger only, no
// _ExitVehicle (SpellAuraEffects.cpp:3002) - and the apply leg re-boards
// through Unit::_EnterVehicle (Unit.cpp:13088-13130) into
// Vehicle::AddPassenger (Vehicle.cpp:426-484). That is NOT the
// Unit::ChangeSeat model strips 51-52 used (resolveChangeSeatID +
// SwitchSeat): a specific occupied seat EJECTS its occupant
// (Vehicle.cpp:471-478, the ejectVehicleSeatOccupant twin) instead of
// refusing, and a merged amount of 0 (seat -1) scans lowest-first from
// the SeatMap head (Vehicle.cpp:453-460, inside AddPassenger) instead
// of stepping forward from the current seat. ChangeSeat's refuse /
// next-forward rules belong to the CMSG path only, where ChangeSeat
// pre-validates the seat before ChangeAmount runs (Unit.cpp:13144-13146).
// Same-seat merges are no-ops (Unit.cpp:13095-13096); a re-board that
// fails leaves the passenger off the vehicle - the unapply already
// fired - so the stamps clear and only the remove hooks have run.
func (s *session) applyControlVehicleSeatChange(ctx context.Context, baseGUID uint64, newSeat int8) {
	if s == nil || s.server == nil || s.player == nil || baseGUID == 0 {
		return
	}
	if s.player.VehicleGUID != baseGUID {
		return
	}
	kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, baseGUID)
	if kit == nil {
		return
	}
	oldSeat := s.player.VehicleSeat
	if newSeat >= 0 && newSeat == oldSeat {
		return
	}
	_, oldSeatInfo, wasUnselectable, removed := kit.RemovePassenger(s.playerGUID)
	if !removed {
		return
	}
	// Vehicle::RemovePassenger (Vehicle.cpp:517-518): the unapply
	// drops the vehicle charm when the old seat could control, before
	// the re-board's JoinEvent legs (StopCastingCharm must not see
	// the base as the player's charm).
	if oldSeatInfo != nil && oldSeatInfo.CanControl() && !kit.IsPlayer {
		s.clearVehicleCharmState(ctx, baseGUID)
	}
	// Vehicle::RemovePassenger (Vehicle.cpp:512-514): the unapply
	// restores the NOT_SELECTABLE flag when the old seat carried it
	// and the passenger did not before boarding.
	s.applyVehicleSeatNotSelectable(oldSeatInfo, nil, wasUnselectable)
	// Vehicle::RemovePassenger (Vehicle.cpp:533): the unapply leg hands
	// a flying passenger the parachute spell before the remove hooks
	// below, as in C++.
	s.castVehicleExitParachute(ctx, baseGUID)
	s.fireVehicleSeatRemove(ctx, kit, oldSeat)
	if newSeat >= 0 {
		s.server.ejectVehicleSeatOccupant(ctx, s.player.Map, s.player.InstanceID, kit, baseGUID, newSeat, s.playerGUID)
	}
	assigned, seatInfo, ok := kit.AddPassenger(s.playerGUID, newSeat, wasUnselectable)
	if !ok {
		// A failed re-board leaves the passenger off the vehicle, so
		// the stamps clear and the transport follows
		// Vehicle::RemovePassenger (Vehicle.cpp:518-529) — the
		// exitVehicle arm's inherit-or-reset helper, on this kit.
		s.inheritOrResetPlayerVehicleTransport(kit, baseGUID)
		s.player.VehicleGUID = 0
		s.player.VehicleSeat = -1
		if oldSeatInfo != nil && oldSeatInfo.CanControl() && !kit.IsPlayer {
			// RemoveCharmedBy's packet legs (Unit.cpp:11974-11978):
			// the failed re-board still released control above.
			s.sendClientControl(kit.VehicleGUID, false)
			s.sendClientControl(s.playerGUID, true)
			s.sendVehiclePetSpells(ctx, 0, 0, nil)
		}
		s.sendPlayerUpdate()
		s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, baseGUID)
		return
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:855-856): the re-board
	// sets UNIT_FLAG_NOT_SELECTABLE when the new seat carries it.
	s.applyVehicleSeatNotSelectable(nil, seatInfo, wasUnselectable)
	s.player.VehicleSeat = assigned
	// VehicleJoinEvent::Execute (Vehicle.cpp:836-853, :865-869): the
	// re-board runs the full Execute legs again — see
	// applyVehicleSeatSwitchExecuteLegs.
	s.applyVehicleSeatSwitchExecuteLegs(ctx, kit, baseGUID, assigned, seatInfo)
	// Vehicle::RemovePassenger (Vehicle.cpp:517-518) and
	// VehicleJoinEvent::Execute (Vehicle.cpp:871-876): the charm legs
	// fire only on a creature base — a player kit never charms.
	if seatInfo != nil && !kit.IsPlayer && seatInfo.CanControl() {
		if !s.setVehicleCharmState(ctx, kit.VehicleGUID) {
			// VehicleJoinEvent::Abort (Vehicle.cpp:877-881,
			// :923-945): the re-board's SetCharmedBy refused
			// (base already charmed), so the ride aura strips
			// and its remove leg exits the passenger instead
			// of the control packets/hooks below.
			if s.server != nil {
				s.server.removeVehicleControlAuraFromBase(s.player.Map, s.player.InstanceID, kit.VehicleGUID, s.playerGUID)
			}
			if s.player.VehicleGUID == kit.VehicleGUID {
				s.exitVehicle(ctx)
			}
			s.sendPlayerUpdate()
			return
		}
		s.sendClientControl(kit.VehicleGUID, true)
		indexedSpells := s.server.loadCreatureSpellsIndexed(ctx, kit.CreatureEntry)
		s.sendVehiclePetSpells(ctx, kit.VehicleGUID, kit.CreatureEntry, indexedSpells[:])
	} else if oldSeatInfo != nil && !kit.IsPlayer && oldSeatInfo.CanControl() {
		// Vehicle::RemovePassenger (Vehicle.cpp:517-518) drops the
		// charm when the old seat could control and the new seat
		// cannot; the JoinEvent re-charms only on a control seat.
		s.sendClientControl(kit.VehicleGUID, false)
		// Unit::RemoveCharmedBy CHARM_TYPE_VEHICLE (Unit.cpp:11975-11976):
		// SetClientControl(vehicle, false) then SetClientControl(charmer,
		// true) — the seat-switch path owed the self-restore packet too.
		s.sendClientControl(s.playerGUID, true)
		s.sendVehiclePetSpells(ctx, 0, 0, nil)
	}
	s.fireVehicleSeatAdd(ctx, kit, assigned)
	s.sendPlayerUpdate()
	s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
}

// applyCreatureControlVehicleSeatChange is the creature-passenger twin of
// applyControlVehicleSeatChange: the same literal ChangeAmount path
// (RemovePassenger + _EnterVehicle/AddPassenger, eject-on-occupied,
// -1 lowest-first; SpellAuraEffects.cpp:662-683, Vehicle.cpp:453-460,
// :471-478). The CanControl leg is absent by C++ design: the JoinEvent
// charm arm only fires for a player passenger on a creature base
// (Vehicle.cpp:871-876), so a creature passenger takes no control. A
// failed re-board leaves the creature off the vehicle with only the
// remove hooks fired, then runs the RemovePassenger transport leg
// (inherit-or-reset, Vehicle.cpp:518-529); a successful re-board
// re-stamps the transport with the new seat's offsets
// (VehicleJoinEvent, Vehicle.cpp:865-869).
func (s *Server) applyCreatureControlVehicleSeatChange(ctx context.Context, mapID, instanceID uint32, baseGUID, casterGUID uint64, newSeat int8) {
	if s == nil || baseGUID == 0 || casterGUID == 0 {
		return
	}
	motion := s.findCreatureMotion(mapID, instanceID, casterGUID)
	if motion == nil || motion.VehicleGUID != baseGUID {
		return
	}
	kit := s.getVehicleKit(mapID, instanceID, baseGUID)
	if kit == nil {
		return
	}
	oldSeat := motion.VehicleSeat
	if newSeat >= 0 && newSeat == oldSeat {
		return
	}
	_, oldSeatInfo, wasUnselectable, removed := kit.RemovePassenger(casterGUID)
	if !removed {
		return
	}
	// Vehicle::RemovePassenger (Vehicle.cpp:512-514, :533): the unapply
	// restores the NOT_SELECTABLE flag and hands a flying passenger
	// the parachute spell, ahead of the remove hooks.
	s.clearCreatureVehicleNotSelectable(motion, oldSeatInfo, wasUnselectable)
	s.castCreatureVehicleExitParachute(ctx, baseGUID, motion)
	s.fireCreatureVehicleSeatRemove(ctx, mapID, instanceID, kit, baseGUID, casterGUID, oldSeat)
	if newSeat >= 0 {
		s.ejectVehicleSeatOccupant(ctx, mapID, instanceID, kit, baseGUID, newSeat, casterGUID)
	}
	assigned, seatInfo, ok := kit.AddPassenger(casterGUID, newSeat, wasUnselectable)
	if !ok {
		s.motionMu.Lock()
		motion.VehicleGUID = 0
		motion.VehicleSeat = -1
		s.motionMu.Unlock()
		// Vehicle::RemovePassenger (Vehicle.cpp:518-529): the
		// failed re-board leaves the creature off the vehicle,
		// so the transport leg runs here.
		s.inheritOrResetCreatureVehicleTransport(mapID, instanceID, motion, baseGUID)
		s.syncVehicleBaseNPCFlag(mapID, instanceID, baseGUID)
		return
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:836-837): the re-board
	// interrupts the passenger's non-melee spells and strips mounted
	// auras, ahead of the NOT_SELECTABLE leg below.
	s.interruptBoardingCreaturePassenger(motion)
	// VehicleJoinEvent::Execute (Vehicle.cpp:855-856): the re-board
	// sets UNIT_FLAG_NOT_SELECTABLE when the new seat carries it.
	s.setCreatureVehicleNotSelectable(motion, seatInfo)
	s.motionMu.Lock()
	motion.VehicleSeat = assigned
	s.motionMu.Unlock()
	// The re-board is a new JoinEvent (Unit::ChangeSeat,
	// Unit.cpp:13133-13170), so the transport re-stamps
	// with the new seat's offsets (Vehicle.cpp:865-869).
	_, seatInfo, seatAddon := kit.GetSeatForPassenger(casterGUID)
	s.motionMu.Lock()
	stampCreatureVehicleTransport(motion, baseGUID, assigned, seatInfo, seatAddon)
	s.motionMu.Unlock()
	s.fireCreatureVehicleSeatAdd(ctx, mapID, instanceID, kit, baseGUID, casterGUID, assigned)
	s.syncVehicleBaseNPCFlag(mapID, instanceID, baseGUID)
}

// fireVehicleSeatRemove fires the Vehicle::RemovePassenger hook half of
// a seat switch: the AI PassengerBoarded(false) call precedes the
// OnRemovePassenger script hook (Vehicle.cpp:536-539). A player base
// stays silent per the TYPEID_UNIT gate: it resolves to no creature
// motion. Split from fireVehicleSeatSwitch so the ChangeAmount merge
// arm can fire it right after the unapply RemovePassenger, before the
// eject and the re-board (AuraEffect::ChangeAmount,
// SpellAuraEffects.cpp:662-683).
func (s *session) fireVehicleSeatRemove(ctx context.Context, kit *VehicleKit, oldSeat int8) {
	if s == nil || s.server == nil || s.player == nil || kit == nil || kit.IsPlayer {
		return
	}
	base := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
	if base == nil {
		return
	}
	s.server.smartPassengerBoarded(ctx, base, s.playerGUID, oldSeat, false)
	s.server.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.server.luaMotionCreature(base), s.luaPlayer())
}

// fireVehicleSeatAdd fires the Vehicle::AddPassenger hook half of a seat
// switch, the VehicleJoinEvent::Execute legs
// (Vehicle.cpp:883, :895-896, :900-902): the re-board breaks the
// passenger's target for everyone in range, transfers the passenger's
// threat to the base, then the AI PassengerBoarded(true) call and the
// OnAddPassenger script hook.
func (s *session) fireVehicleSeatAdd(ctx context.Context, kit *VehicleKit, newSeat int8) {
	if s == nil || s.server == nil || s.player == nil || kit == nil || kit.IsPlayer {
		return
	}
	base := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
	if base == nil {
		return
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:895-896): the seat change
	// re-boards through a new JoinEvent (Unit::ChangeSeat,
	// Unit.cpp:13133-13170), so the threat transfer runs again ahead of
	// the AI PassengerBoarded / OnAddPassenger hooks - the base gains
	// the passenger's threat value a second time, as in C++.
	// VehicleJoinEvent::Execute (Vehicle.cpp:883): the re-board breaks
	// the passenger's target for everyone in range.
	s.server.sendPassengerClearTarget(s.player.Map, s.player.InstanceID, s.playerGUID, s.player.X, s.player.Y, s.player.Z, s.currentPlayerPhaseMask(), 0)
	s.server.transferPassengerThreatToVehicleBase(s.player.Map, s.player.InstanceID, s.playerGUID, s.player.VehicleGUID)
	s.server.smartPassengerBoarded(ctx, base, s.playerGUID, newSeat, true)
	s.server.triggerVehicleEvent(scripting.VehicleEventOnAddPassenger, s.server.luaMotionCreature(base), s.luaPlayer(), newSeat)
}

// fireVehicleSeatSwitch fires the Vehicle::RemovePassenger /
// Vehicle::AddPassenger hook pair for a seat switch, the combined call
// the CMSG ChangeSeat path rides: ChangeSeat pre-validates the seat
// (Unit.cpp:13144-13146) and ChangeAmount runs the pair
// (SpellAuraEffects.cpp:662-683). The merge arm calls the halves
// separately instead, so the remove hooks fire before the eject.

// applyVehicleSeatSwitchExecuteLegs runs the VehicleJoinEvent::Execute
// player legs that fire again on a seat switch (Vehicle.cpp:836-853,
// :865-869). A switch is a new board: Unit::ChangeSeat
// (Unit.cpp:13133-13170) re-applies the ride aura, whose ChangeAmount
// unapply removes the passenger from the old seat and whose re-apply
// re-boards through AddPassenger (AuraEffect::ChangeAmount,
// SpellAuraEffects.cpp:662-683), so Execute runs again — the re-board
// interrupts the passenger's non-melee spells, strips mounted auras,
// stops charm and bind-sight casting, sends the cancel-expected-ride
// packet, and temporarily unsummons the pet unless the new seat keeps
// it, and re-stamps the transport with the new seat's offsets and seat
// id. The packet SwitchSeat paths moved only the seat record, so the
// transport offsets, cast state, and pet stayed on the old seat's
// board. The charm grant, clear-target, threat transfer, and
// PassengerBoarded/OnAddPassenger hooks already run at the call sites
// (sendVehicleSeatControlChange / fireVehicleSeatSwitch) and stay
// there; the root is already held from the first board, and the
// battleground flag was already dropped there.
func (s *session) applyVehicleSeatSwitchExecuteLegs(ctx context.Context, kit *VehicleKit, baseGUID uint64, assignedSeat int8, seatInfo *wotlk.VehicleSeatEntry) {
	if s == nil || s.player == nil || kit == nil || baseGUID == 0 {
		return
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:836-837): the re-board
	// interrupts non-melee spells and strips mounted auras.
	s.interruptCurrentCast()
	s.interruptCurrentChannel()
	s.clearOtherMountedAuras(0)
	// VehicleJoinEvent::Execute (Vehicle.cpp:849-850): the re-board
	// stops charm and bind-sight casting.
	s.stopCastingBindSight()
	s.stopPlayerCharmOnVehicleBoard(ctx, baseGUID)
	// VehicleJoinEvent::Execute (Vehicle.cpp:851): the re-board sends
	// the cancel-expected-ride packet again.
	s.sendCancelExpectedRideVehicleAura()
	// VehicleJoinEvent::Execute (Vehicle.cpp:852-853): the pet is
	// temporarily unsummoned unless the new seat keeps it.
	if seatInfo == nil || !seatInfo.HasFlag(wotlk.VehicleSeatFlagBKeepPet) {
		s.temporarilyUnsummonPet(ctx)
	}
	// VehicleJoinEvent::Execute (Vehicle.cpp:865-869): the re-board
	// re-stamps the transport with the new seat's offsets and seat id.
	s.player.TransportGUID = baseGUID
	if seatInfo != nil {
		s.player.TransportX, s.player.TransportY, s.player.TransportZ = seatInfo.AttachmentOffsetX, seatInfo.AttachmentOffsetY, seatInfo.AttachmentOffsetZ
	}
	s.player.TransportO = 0
	if _, _, seatAddon := kit.GetSeatForPassenger(s.playerGUID); seatAddon != nil {
		s.player.TransportO = seatAddon.SeatOrientationOffset
	}
	s.player.TransportSeat = assignedSeat
}

func (s *session) fireVehicleSeatSwitch(ctx context.Context, kit *VehicleKit, oldSeat, newSeat int8) {
	if oldSeat == newSeat {
		return
	}
	s.fireVehicleSeatRemove(ctx, kit, oldSeat)
	s.fireVehicleSeatAdd(ctx, kit, newSeat)
}

// sendVehicleSeatControlChange runs the charm half of a CMSG seat switch:
// Unit::ChangeSeat (Unit.cpp:13133-13170) re-applies the ride aura, whose
// ChangeAmount unapply leg drops the charm when the old seat could control
// (Vehicle::RemovePassenger, Vehicle.cpp:517-518) and whose re-board
// re-charms only on a control seat (VehicleJoinEvent::Execute,
// Vehicle.cpp:871-876). A switch onto a control seat grants control; a
// switch off one releases it and clears the vehicle action bar. Both
// C++ legs gate the charm on the base being a creature (TYPEID_UNIT)
// with a player passenger on a CAN_CONTROL seat — a player base never
// charms (Vehicle.cpp:517-518, :871-876) — so a player kit stays silent
// here; the session passenger is a player by construction and
// CanControl is checked per leg below.
func (s *session) sendVehicleSeatControlChange(ctx context.Context, kit *VehicleKit, oldSeatInfo, newSeatInfo *wotlk.VehicleSeatEntry) {
	if s == nil || kit == nil || kit.IsPlayer {
		return
	}
	if newSeatInfo != nil && newSeatInfo.CanControl() {
		if !s.setVehicleCharmState(ctx, kit.VehicleGUID) {
			// SetCharmedBy refused (base already charmed,
			// Unit.cpp:11794-11799): C++ Aborts the JoinEvent
			// and strips the ride aura (Vehicle.cpp:877-881);
			// the packet switch already moved the seat record
			// and its callers fire the switch hooks after, so
			// only the control packets/bar are suppressed here
			// — the full Abort on this path stays residual.
			return
		}
		s.sendClientControl(kit.VehicleGUID, true)
		indexedSpells := s.server.loadCreatureSpellsIndexed(ctx, kit.CreatureEntry)
		s.sendVehiclePetSpells(ctx, kit.VehicleGUID, kit.CreatureEntry, indexedSpells[:])
	} else if oldSeatInfo != nil && oldSeatInfo.CanControl() {
		s.clearVehicleCharmState(ctx, kit.VehicleGUID)
		s.sendClientControl(kit.VehicleGUID, false)
		s.sendClientControl(s.playerGUID, true)
		s.sendVehiclePetSpells(ctx, 0, 0, nil)
	}
}

// fireCreatureVehicleSeatRemove is the creature-passenger twin of
// fireVehicleSeatRemove: the Vehicle::RemovePassenger hook half of a
// creature seat switch (Vehicle.cpp:536-539). A player base stays silent
// per the TYPEID_UNIT gate: it resolves to no creature motion.
func (s *Server) fireCreatureVehicleSeatRemove(ctx context.Context, mapID, instanceID uint32, kit *VehicleKit, baseGUID, passengerGUID uint64, oldSeat int8) {
	if s == nil || kit == nil || kit.IsPlayer {
		return
	}
	base := s.findCreatureMotion(mapID, instanceID, baseGUID)
	if base == nil {
		return
	}
	passenger := s.findCreatureMotion(mapID, instanceID, passengerGUID)
	if passenger == nil {
		return
	}
	s.smartPassengerBoarded(ctx, base, passengerGUID, oldSeat, false)
	s.triggerVehicleEvent(scripting.VehicleEventOnRemovePassenger, s.luaMotionCreature(base), s.luaMotionCreature(passenger))
}

// fireCreatureVehicleSeatAdd is the creature-passenger twin of
// fireVehicleSeatAdd: the Vehicle::AddPassenger (JoinEvent::Execute)
// hook half of a creature seat switch
// (Vehicle.cpp:883, :895-896, :900-902).
func (s *Server) fireCreatureVehicleSeatAdd(ctx context.Context, mapID, instanceID uint32, kit *VehicleKit, baseGUID, passengerGUID uint64, newSeat int8) {
	if s == nil || kit == nil || kit.IsPlayer {
		return
	}
	base := s.findCreatureMotion(mapID, instanceID, baseGUID)
	if base == nil {
		return
	}
	passenger := s.findCreatureMotion(mapID, instanceID, passengerGUID)
	if passenger == nil {
		return
	}
	s.sendPassengerClearTarget(mapID, instanceID, passengerGUID, passenger.X, passenger.Y, passenger.Z, passenger.PhaseMask, s.creatureVisibilityRange(mapID, passenger.FarVisible, passenger.VisibilityDistType))
	// VehicleJoinEvent::Execute (Vehicle.cpp:884, :887-892): the
	// re-board roots the passenger and runs the seat-offset spline,
	// between the clear-target (:883) and the threat transfer
	// (:895-896) below. The root re-assert is a no-op across the
	// switch (the ChangeAmount unapply never unroots); the spline
	// is the real leg — the twin re-stamped only transport offsets,
	// leaving motion.X/Y/Z on the old seat.
	_, seatInfo, seatAddon := kit.GetSeatForPassenger(passengerGUID)
	s.rootAndSplineBoardingCreaturePassenger(passenger, baseGUID, seatInfo, seatAddon, base.X, base.Y, base.Z, base.Orientation, true)
	s.transferPassengerThreatToVehicleBase(mapID, instanceID, passengerGUID, baseGUID)
	s.smartPassengerBoarded(ctx, base, passengerGUID, newSeat, true)
	s.triggerVehicleEvent(scripting.VehicleEventOnAddPassenger, s.luaMotionCreature(base), s.luaMotionCreature(passenger), newSeat)
	// VehicleJoinEvent::Execute (Vehicle.cpp:905-906): the board
	// fires OnInstallAccessory when the passenger carries
	// UNIT_MASK_ACCESSORY — InstallAccessory sets it only for
	// minions (Vehicle.cpp:404), so the stored minion flag gates
	// here, as on the first-board install path.
	if passenger.VehicleAccessoryMinion {
		s.triggerVehicleEvent(scripting.VehicleEventOnInstallAccessory, s.luaMotionCreature(base), s.luaMotionCreature(passenger))
	}
}

// handleChangeSeatsOnControlledVehicle processes CMSG_CHANGE_SEATS_ON_CONTROLLED_VEHICLE (0x49B).
// Reference: WorldSession::HandleChangeSeatsOnControlledVehicle (VehicleHandler.cpp:52-127).
// Packet layout: packed vehicle GUID, MovementInfo, packed accessory GUID, int8 seat id.
func (s *session) handleChangeSeatsOnControlledVehicle(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) == 0 {
		return true
	}
	b := protocol.NewReader(payload)
	vehGUID, err := b.ReadPackedGUID()
	if err != nil {
		return true
	}
	// vehicle_base->m_movementInfo = movementInfo (VehicleHandler.cpp:87):
	// stored on the base's mover store before the seat/guid validation
	// below, as in C++ — a creature base's motion store, a player
	// base's session store (the kit's IsPlayer flag discriminates).
	// Stored as parsed (client time), matching C++'s direct assignment
	// rather than the generic path's clock-rewritten store.
	info, err := readMovementInfo(b)
	if err != nil {
		return true
	}
	info.Flags = s.sanitizeMovementFlags(info.Flags)
	if s.server != nil {
		baseIsPlayer := false
		for _, loc := range s.server.findVehicleKits(vehGUID) {
			if loc.kit != nil && loc.kit.IsPlayer {
				baseIsPlayer = true
			}
		}
		if baseIsPlayer {
			if baseSess := s.server.findSessionByGUID(vehGUID); baseSess != nil {
				baseSess.setLastMovementInfo(info)
			}
		} else {
			s.server.setCreatureMovementInfo(s.player.Map, s.player.InstanceID, vehGUID, info)
		}
	}
	accessory, err := b.ReadPackedGUID()
	if err != nil {
		return true
	}
	seatByte, err := b.ReadU8()
	if err != nil {
		return true
	}
	seatID := int8(seatByte)

	// if (vehicle_base->GetGUID() != guid) return (VehicleHandler.cpp:116-117).
	if s.player.VehicleGUID == 0 || vehGUID != s.player.VehicleGUID {
		return true
	}

	// Accessory arm (VehicleHandler.cpp:100-104): boarding a seat on another
	// unit's vehicle via Unit::HandleSpellClick(GetPlayer(), seatId).
	if accessory != 0 {
		if s.server != nil {
			if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
				// The CanSwitchFromSeat pre-gate (VehicleHandler.cpp:63-64)
				// applies to the accessory arm too.
				_, seatInfo, _ := kit.GetSeatForPassenger(s.playerGUID)
				if seatInfo != nil && seatInfo.CanSwitchFromSeat() {
					if targetKit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, accessory); targetKit != nil && targetKit.HasEmptySeat(seatID) {
						s.spellClickEnterVehicleSeat(ctx, accessory, seatID)
					}
				}
			}
		}
		return true
	}

	// ChangeSeat(-1, seatId > 0): previous/next empty seat (VehicleHandler.cpp:99).
	// The CanSwitchFromSeat pre-gate (VehicleHandler.cpp:63-64) lives inside
	// VehicleKit.SwitchSeat.
	next := seatID > 0
	if s.server != nil {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
			_, oldSeatInfo, _ := kit.GetSeatForPassenger(s.playerGUID)
			if nextSeat, ok := kit.GetNextEmptySeat(s.player.VehicleSeat, next); ok {
				if assigned, seatInfo, switched := kit.SwitchSeat(s.playerGUID, nextSeat); switched {
					oldSeat := s.player.VehicleSeat
					s.player.VehicleSeat = assigned
					s.server.setControlVehicleAuraAmount(s.player.Map, s.player.InstanceID, kit.VehicleGUID, s.playerGUID, int32(assigned)+1)
					s.applyVehicleSeatSwitchExecuteLegs(ctx, kit, kit.VehicleGUID, assigned, seatInfo)
					s.sendVehicleSeatControlChange(ctx, kit, oldSeatInfo, seatInfo)
					// Unit::ChangeSeat (Unit.cpp:13133-13170) re-applies the
					// ride aura on the new seat (ChangeAmount), so the old
					// seat's NOT_SELECTABLE flag restores and the new
					// seat's sets (Vehicle.cpp:512-514, :855-856).
					s.applyVehicleSeatNotSelectable(oldSeatInfo, seatInfo, kit.passengerWasUnselectable(s.playerGUID))
					// Vehicle::RemovePassenger (Vehicle.cpp:533): the
					// ChangeAmount unapply behind the switch hands a
					// flying passenger the parachute spell.
					s.castVehicleExitParachute(ctx, kit.VehicleGUID)
					s.fireVehicleSeatSwitch(ctx, kit, oldSeat, assigned)
					s.sendPlayerUpdate()
					// A switch across the CanEnterOrExit boundary moves
					// UsableSeatNum (see SwitchSeat); the base's
					// spell-click flag follows it.
					s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
				}
			}
			return true
		}
	}

	// No vehicle kit (VehicleHandler.cpp:56-60): C++ silently drops when the
	// vehicle base is unavailable — the old VehicleSeat++/-- fallback was an
	// invented state mutation with no C++ counterpart.
	return true
}

// handleControllerEjectPassenger processes CMSG_CONTROLLER_EJECT_PASSENGER (0x4A9).
// Reference: WorldSession::HandleEjectPassenger (VehicleHandler.cpp:151-188).
// The ejected GUID is a RAW 8-byte read (VehicleHandler.cpp:159: `data >> guid`
// — ObjectGuid.cpp:76-80 raw semantics, not ReadAsPacked), so Go reads it with
// ReadU64; the old ReadPackedGUID misparsed every eject request.
func (s *session) handleControllerEjectPassenger(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) == 0 {
		return true
	}
	r := protocol.NewReader(payload)
	passGUID, err := r.ReadU64()
	if err != nil || passGUID == 0 {
		return true
	}

	if s.server == nil {
		return true
	}
	// VehicleHandler.cpp:157: the ejector must carry a vehicle kit of their own
	// (Unit::GetVehicleKit returns m_vehicleKit — the kit of a unit that IS a
	// vehicle base, not of a mere passenger). A controlling passenger riding
	// somebody else's vehicle cannot eject in C++; the old code let any
	// CanControl-seat passenger eject.
	kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.playerGUID)
	if kit == nil {
		return true
	}
	// The ejected unit must ride this same vehicle (VehicleHandler.cpp:169).
	// Creature passengers have no Go model (AddPassenger is player-only), so
	// only player sessions are ejectable here.
	passSess := s.server.findSessionByGUID(passGUID)
	if passSess == nil || passSess.player.Map != s.player.Map || passSess.player.InstanceID != s.player.InstanceID || passSess.player.VehicleGUID != s.playerGUID {
		return true
	}
	_, passengerSeat, _ := kit.GetSeatForPassenger(passGUID)
	if passengerSeat == nil || !passengerSeat.IsEjectable() {
		return true
	}
	passSess.exitVehicle(ctx)
	return true
}

// controlsVehicle reports whether the session's player is the controller of
// the vehicle they ride: the Go bridge for the GetCharmedGUID() gate
// (VehicleHandler.cpp:33-38). The CHARM_TYPE_VEHICLE charm is granted on
// boarding a seat carrying the CAN_CONTROL flag, but only when the vehicle
// base is a creature (VehicleJoinEvent::Execute, Vehicle.cpp:871-881 —
// SetCharmedBy is gated on GetTypeId() == TYPEID_UNIT). A player vehicle
// base never charms its controller, so its dismiss packet dies at the C++
// gate the same way.

// moverGUID returns the GUID the client's movement packets carry: the
// vehicle GUID while driving a control seat (mover =
// _player->GetUnitBeingMoved(), MovementHandler.cpp:261), else the player.
func (s *session) moverGUID() uint64 {
	if s == nil || s.player == nil {
		return 0
	}
	if s.controlsVehicle() {
		return s.player.VehicleGUID
	}
	return s.playerGUID
}

// possessedCreatureGUID resolves Unit::GetUnitBeingMoved for a possessing
// player (Player::SetClientControl -> SetMovedUnit, Player.cpp:24239-24272):
// CHARM_TYPE_POSSESS hands the client control of the possessed unit, so its
// knockback acks carry the creature GUID, not the player GUID. Plain charm
// never calls SetClientControl, so only Possessed motions qualify; an
// ambiguous pair returns 0 and callers fail closed, mirroring
// charmedCreatureGUID. It intentionally does NOT feed moverGUID: the
// item/object/spell mover gates assume self-movement, and widening them to
// possessed creatures is a separate unit.
func (s *session) possessedCreatureGUID() uint64 {
	if s == nil || s.server == nil || s.player == nil {
		return 0
	}
	s.server.motionMu.Lock()
	defer s.server.motionMu.Unlock()
	var found uint64
	for _, motion := range s.server.motionMapLocked(s.player.Map, s.player.InstanceID) {
		if motion != nil && motion.Charmed && motion.Possessed && motion.CharmerGUID == s.playerGUID {
			if found != 0 {
				return 0
			}
			found = motion.GUID
		}
	}
	return found
}

func (s *session) controlsVehicle() bool {
	if s == nil || s.player == nil || s.server == nil || s.player.VehicleGUID == 0 {
		return false
	}
	kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
	if kit == nil || kit.IsPlayer {
		return false
	}
	_, seatInfo, _ := kit.GetSeatForPassenger(s.playerGUID)
	return seatInfo != nil && seatInfo.CanControl()
}

// handleDismissControlledVehicle processes CMSG_DISMISS_CONTROLLED_VEHICLE (0x46D).
// Reference: WorldSession::HandleDismissControlledVehicle (VehicleHandler.cpp:27-50).
// Packet layout: packed charmed-vehicle GUID, MovementInfo.
func (s *session) handleDismissControlledVehicle(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// The GetCharmedGUID() gate (VehicleHandler.cpp:33-38) runs before any
	// packet read: a packet from a non-charming player is rfinish'd out and
	// never reaches ExitVehicle. The Go bridge is the control-seat check — a
	// passenger on a non-control seat (or anyone off a vehicle) is dropped
	// the same way.
	if !s.controlsVehicle() {
		return true
	}
	if len(payload) > 0 {
		b := protocol.NewReader(payload)
		if guid, err := b.ReadPackedGUID(); err == nil {
			// _player->m_movementInfo = mi (VehicleHandler.cpp:47), before
			// ExitVehicle — so Unit::IsFalling reads the dismissed info's
			// FALLING/FALLING_FAR flags until the next movement packet.
			// The info runs the same ReadMovementInfo sanitize the
			// knockback/not-active-mover arms apply before it is stored.
			if info, err := readMovementInfo(b); err == nil {
				info.GUID = guid
				info.Flags = s.sanitizeMovementFlags(info.Flags)
				s.setLastMovementInfo(info)
				s.isFalling = info.Flags&movementFalling != 0
				s.isFallingFar = info.Flags&movementFallingFar != 0
			}
		}
	}
	// Unit::ExitVehicle (Unit.cpp:13165-13182): the exit strips the
	// ride aura from the base, whose unapply runs _ExitVehicle. The
	// strip runs first so the aura is gone when the passenger leaves;
	// the direct exit below is the aura-less-board fallback — a
	// passenger seated without a ride aura (Lua AddPassenger) still
	// exits, and a second exitVehicle no-ops on the cleared VehicleGUID.
	if s.server != nil && s.player.VehicleGUID != 0 {
		s.server.removeVehicleControlAuraFromBase(s.player.Map, s.player.InstanceID, s.player.VehicleGUID, s.playerGUID)
	}
	s.exitVehicle(ctx)
	return true
}

// handlePlayerVehicleEnter processes CMSG_PLAYER_VEHICLE_ENTER (0x4A8).
// Reference: WorldSession::HandleEnterPlayerVehicle (VehicleHandler.cpp:129-149).
func (s *session) handlePlayerVehicleEnter(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) == 0 {
		return true
	}
	r := protocol.NewReader(payload)
	// VehicleHandler.cpp:132 reads the player GUID raw (`data >> guid` —
	// ObjectGuid.cpp:76-80 raw 8-byte semantics, not ReadAsPacked), so Go
	// reads it with ReadU64; the old ReadPackedGUID misparsed the packet and
	// player-vehicle entry never fired.
	vehGUID, err := r.ReadU64()
	if err != nil || vehGUID == 0 {
		return true
	}
	if s.server == nil || IsArenaMap(s.player.Map) || s.server.findArenaStateForPlayer(s.playerGUID) != nil {
		return true
	}
	target := s.server.findSessionByGUID(vehGUID)
	if !playerVehicleEntryAllowed(s, target) {
		return true
	}
	kit := s.server.getVehicleKit(target.player.Map, target.player.InstanceID, vehGUID)
	if kit == nil || !kit.IsPlayer {
		return true
	}
	// Unit::EnterVehicle (Unit.cpp:13073-13078): boarding a player
	// vehicle casts the ride spell (VEHICLE_SPELL_RIDE_HARDCODED,
	// 46598) triggered with bp0 = seatId+1 = 0, whose apply leg boards
	// at amount-1 = -1; the direct enterVehicle call skipped the ride
	// aura the board rides on.
	s.castSpellDirectWithBasePoints(ctx, wotlk.VehicleSpellRideHardcoded, vehGUID, []int32{0})
	return true
}

func playerVehicleEntryAllowed(player, target *session) bool {
	if player == nil || target == nil || player.player == nil || target.player == nil || player != target && (player.groupID == 0 || player.groupID != target.groupID) {
		return false
	}
	if player.player.Map != target.player.Map || player.player.InstanceID != target.player.InstanceID {
		return false
	}
	// VehicleHandler.cpp:141: IsWithinDistInMap(_player,
	// INTERACTION_DISTANCE) — both combat reaches fold into the
	// bound and the test is strict < (Object.cpp:1238-1241,
	// Position.h:146-148).
	interactionDistance := 5.0 + float64(miscPlayerCombatReach(player.player)) + float64(miscPlayerCombatReach(target.player))
	return distance3D(player.player.X, player.player.Y, player.player.Z, target.player.X, target.player.Y, target.player.Z) < interactionDistance
}

// handleRequestVehicleExit processes CMSG_REQUEST_VEHICLE_EXIT (0x476).
// Reference: WorldSession::HandleRequestVehicleExit (VehicleHandler.cpp:190-205).
func (s *session) handleRequestVehicleExit(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	if s.server != nil && s.player.VehicleGUID != 0 {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
			_, seatInfo, _ := kit.GetSeatForPassenger(s.playerGUID)
			if seatInfo != nil && !seatInfo.CanEnterOrExit() {
				return true
			}
		}
	}
	// Unit::ExitVehicle (Unit.cpp:13165-13182): the exit strips the
	// ride aura from the base, whose unapply runs _ExitVehicle. The
	// strip runs first so the aura is gone when the passenger leaves;
	// the direct exit below is the aura-less-board fallback — a
	// passenger seated without a ride aura (Lua AddPassenger) still
	// exits, and a second exitVehicle no-ops on the cleared VehicleGUID.
	if s.server != nil && s.player.VehicleGUID != 0 {
		s.server.removeVehicleControlAuraFromBase(s.player.Map, s.player.InstanceID, s.player.VehicleGUID, s.playerGUID)
	}
	s.exitVehicle(ctx)
	return true
}

// setControlVehicleAuraAmount is the stored-amount leg of
// AuraEffect::ChangeAmount (SpellAuraEffects.cpp:662-695) for the
// CMSG seat switches: Unit::ChangeSeat (Unit.cpp:13162) writes
// seat+1 into the ride aura's CONTROL_VEHICLE effect amount, so a
// later merge comparison / GetAmount reads the current seat, not
// the boarding seat. Aura-less boards no-op. The base holds the
// aura on its session (player base) or aura key (creature base).
func (s *Server) setControlVehicleAuraAmount(mapID, instanceID uint32, baseGUID, casterGUID uint64, amount int32) {
	if s == nil || baseGUID == 0 {
		return
	}
	var auras []*activeAura
	if bs := s.findSessionByGUID(baseGUID); bs != nil && bs.player != nil {
		bs.castMu.Lock()
		for _, aura := range bs.activeAuras {
			if aura != nil {
				auras = append(auras, aura)
			}
		}
		bs.castMu.Unlock()
	} else {
		s.auraMu.Lock()
		for _, aura := range s.activeCreatureAuras[creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: baseGUID}] {
			if aura != nil {
				auras = append(auras, aura)
			}
		}
		s.auraMu.Unlock()
	}
	for _, aura := range auras {
		if aura.CasterGUID != casterGUID || !s.auraHasEffectType(aura, spellAuraControlVehicle) {
			continue
		}
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if index < len(aura.Amounts) && effect.Aura == spellAuraControlVehicle {
						aura.Amounts[index] = amount
					}
				}
				continue
			}
		}
		aura.Amounts[0] = amount
	}
}

// handleRequestVehicleNextSeat processes CMSG_REQUEST_VEHICLE_NEXT_SEAT (0x478).
// Reference: WorldSession::HandleChangeSeatsOnControlledVehicle (VehicleHandler.cpp:77).
func (s *session) handleRequestVehicleNextSeat(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	if s.server != nil && s.player.VehicleGUID != 0 {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
			_, oldSeatInfo, _ := kit.GetSeatForPassenger(s.playerGUID)
			if nextSeat, ok := kit.GetNextEmptySeat(s.player.VehicleSeat, true); ok {
				if assigned, seatInfo, switched := kit.SwitchSeat(s.playerGUID, nextSeat); switched {
					oldSeat := s.player.VehicleSeat
					s.player.VehicleSeat = assigned
					s.server.setControlVehicleAuraAmount(s.player.Map, s.player.InstanceID, kit.VehicleGUID, s.playerGUID, int32(assigned)+1)
					s.applyVehicleSeatSwitchExecuteLegs(ctx, kit, kit.VehicleGUID, assigned, seatInfo)
					s.sendVehicleSeatControlChange(ctx, kit, oldSeatInfo, seatInfo)
					// Unit::ChangeSeat (Unit.cpp:13133-13170) re-applies the
					// ride aura on the new seat (ChangeAmount), so the old
					// seat's NOT_SELECTABLE flag restores and the new
					// seat's sets (Vehicle.cpp:512-514, :855-856).
					s.applyVehicleSeatNotSelectable(oldSeatInfo, seatInfo, kit.passengerWasUnselectable(s.playerGUID))
					// Vehicle::RemovePassenger (Vehicle.cpp:533): the
					// ChangeAmount unapply behind the switch hands a
					// flying passenger the parachute spell.
					s.castVehicleExitParachute(ctx, kit.VehicleGUID)
					s.fireVehicleSeatSwitch(ctx, kit, oldSeat, assigned)
					s.sendPlayerUpdate()
					// A switch across the CanEnterOrExit boundary moves
					// UsableSeatNum (see SwitchSeat); the base's
					// spell-click flag follows it.
					s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
				}
			}
			return true
		}
	}
	// VehicleHandler.cpp:56-60: no vehicle base -> rfinish + return, no
	// seat mutation and no update sent.
	return true
}

// handleRequestVehiclePrevSeat processes CMSG_REQUEST_VEHICLE_PREV_SEAT (0x477).
// Reference: WorldSession::HandleChangeSeatsOnControlledVehicle (VehicleHandler.cpp:74).
func (s *session) handleRequestVehiclePrevSeat(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	if s.server != nil && s.player.VehicleGUID != 0 {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
			_, oldSeatInfo, _ := kit.GetSeatForPassenger(s.playerGUID)
			if prevSeat, ok := kit.GetNextEmptySeat(s.player.VehicleSeat, false); ok {
				if assigned, seatInfo, switched := kit.SwitchSeat(s.playerGUID, prevSeat); switched {
					oldSeat := s.player.VehicleSeat
					s.player.VehicleSeat = assigned
					s.server.setControlVehicleAuraAmount(s.player.Map, s.player.InstanceID, kit.VehicleGUID, s.playerGUID, int32(assigned)+1)
					s.applyVehicleSeatSwitchExecuteLegs(ctx, kit, kit.VehicleGUID, assigned, seatInfo)
					s.sendVehicleSeatControlChange(ctx, kit, oldSeatInfo, seatInfo)
					// Unit::ChangeSeat (Unit.cpp:13133-13170) re-applies the
					// ride aura on the new seat (ChangeAmount), so the old
					// seat's NOT_SELECTABLE flag restores and the new
					// seat's sets (Vehicle.cpp:512-514, :855-856).
					s.applyVehicleSeatNotSelectable(oldSeatInfo, seatInfo, kit.passengerWasUnselectable(s.playerGUID))
					// Vehicle::RemovePassenger (Vehicle.cpp:533): the
					// ChangeAmount unapply behind the switch hands a
					// flying passenger the parachute spell.
					s.castVehicleExitParachute(ctx, kit.VehicleGUID)
					s.fireVehicleSeatSwitch(ctx, kit, oldSeat, assigned)
					s.sendPlayerUpdate()
					// A switch across the CanEnterOrExit boundary moves
					// UsableSeatNum (see SwitchSeat); the base's
					// spell-click flag follows it.
					s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
				}
			}
			return true
		}
	}
	// VehicleHandler.cpp:56-60: no vehicle base -> rfinish + return, no
	// seat mutation and no update sent.
	return true
}

// handleRequestVehicleSwitchSeat processes CMSG_REQUEST_VEHICLE_SWITCH_SEAT (0x479).
// Reference: WorldSession::HandleChangeSeatsOnControlledVehicle (VehicleHandler.cpp:108-123).
// applyVehicleSeatNotSelectable runs the NOT_SELECTABLE legs of a seat
// change (Unit::ChangeSeat, Unit.cpp:13133-13170, via ChangeAmount): the
// unapply's RemovePassenger restores the flag (Vehicle.cpp:512-514) and
// the re-board's JoinEvent sets it (Vehicle.cpp:855-856). Either half
// may be nil when only the other leg runs.
func (s *session) applyVehicleSeatNotSelectable(oldSeatInfo, seatInfo *wotlk.VehicleSeatEntry, wasUnselectable bool) {
	if s == nil || s.player == nil {
		return
	}
	if oldSeatInfo != nil && oldSeatInfo.HasFlag(wotlk.VehicleSeatFlagPassengerNotSelectable) && !wasUnselectable {
		s.player.UnitFlags &^= 0x02000000 // UNIT_FLAG_NOT_SELECTABLE
	}
	if seatInfo != nil && seatInfo.HasFlag(wotlk.VehicleSeatFlagPassengerNotSelectable) {
		s.player.UnitFlags |= 0x02000000 // UNIT_FLAG_NOT_SELECTABLE
	}
}

func (s *session) handleRequestVehicleSwitchSeat(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 1 {
		return true
	}
	var seat int8
	// Packet layout is a packed vehicle GUID followed by the int8 seat id
	// (VehicleHandler.cpp:111-114: `recvData >> guid.ReadAsPacked()` then
	// `recvData >> seatId`).
	r := protocol.NewReader(payload)
	vehGUID, err := r.ReadPackedGUID()
	if err != nil {
		return true
	}
	if sByte, err := r.ReadU8(); err == nil {
		seat = int8(sByte)
	} else {
		return true
	}

	// VehicleHandler.cpp:54-59: with no vehicle base the whole packet is
	// dropped (rfinish) — never a seat assignment.
	if s.player.VehicleGUID == 0 {
		return true
	}
	// VehicleHandler.cpp:108-121: when the packet names a different vehicle
	// base, C++ boards the named unit's vehicle through
	// Unit::HandleSpellClick(GetPlayer(), seatId).
	if vehGUID != s.player.VehicleGUID {
		if s.server != nil {
			if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
				// CanSwitchFromSeat pre-gate (VehicleHandler.cpp:63-64).
				_, seatInfo, _ := kit.GetSeatForPassenger(s.playerGUID)
				if seatInfo != nil && seatInfo.CanSwitchFromSeat() {
					if targetKit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, vehGUID); targetKit != nil && targetKit.HasEmptySeat(seat) {
						s.spellClickEnterVehicleSeat(ctx, vehGUID, seat)
					}
				}
			}
		}
		return true
	}

	if s.server != nil {
		if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil {
			_, oldSeatInfo, _ := kit.GetSeatForPassenger(s.playerGUID)
			// Unit::ChangeSeat (Unit.cpp:13142): ANY negative seatId
			// means GetNextEmptySeat(current, next=true), not only -1.
			if seat < 0 {
				nextSeat, ok := kit.GetNextEmptySeat(s.player.VehicleSeat, true)
				if !ok {
					return true
				}
				seat = nextSeat
			}
			if assigned, seatInfo, switched := kit.SwitchSeat(s.playerGUID, seat); switched {
				oldSeat := s.player.VehicleSeat
				s.player.VehicleSeat = assigned
				s.applyVehicleSeatSwitchExecuteLegs(ctx, kit, kit.VehicleGUID, assigned, seatInfo)
				s.sendVehicleSeatControlChange(ctx, kit, oldSeatInfo, seatInfo)
				// Unit::ChangeSeat (Unit.cpp:13133-13170) re-applies the
				// ride aura on the new seat (ChangeAmount), so the old
				// seat's NOT_SELECTABLE flag restores and the new
				// seat's sets (Vehicle.cpp:512-514, :855-856).
				s.applyVehicleSeatNotSelectable(oldSeatInfo, seatInfo, kit.passengerWasUnselectable(s.playerGUID))
				// Vehicle::RemovePassenger (Vehicle.cpp:533): the
				// ChangeAmount unapply behind the switch hands a
				// flying passenger the parachute spell.
				s.castVehicleExitParachute(ctx, kit.VehicleGUID)
				s.fireVehicleSeatSwitch(ctx, kit, oldSeat, assigned)
				s.sendPlayerUpdate()
				// A switch across the CanEnterOrExit boundary moves
				// UsableSeatNum (see SwitchSeat); the base's
				// spell-click flag follows it.
				s.server.syncVehicleBaseNPCFlag(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
			}
			return true
		}
	}

	// Unit::ChangeSeat (Unit.cpp:13135-13136): with no vehicle kit the change
	// is a no-op — never a seat assignment.
	return true
}

// spellClickEnterVehicleSeat mirrors the seatId arm of Unit::HandleSpellClick
// (Unit.cpp:12982-13045): the vehicle seat-change handlers board the player
// onto a seat of another unit's vehicle through its npc_spellclick_spells
// rows (VehicleHandler.cpp:100-104, 118-121). The caller runs the
// HasEmptySeat gate; the seat amount rides the spell cast as
// SPELLVALUE_BASE_POINT0+i = seatId+1 on the CONTROL_VEHICLE effect
// (Unit.cpp:13029-13031), and the aura apply leg boards the caster at
// amount-1 (spells.go HandleAuraControlVehicle leg).
func (s *session) spellClickEnterVehicleSeat(ctx context.Context, vehUnitGUID uint64, seatID int8) {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, vehUnitGUID)
	// Unit::HandleSpellClick (Unit.cpp:12985): the click entry is the kit's
	// creature entry; entry 0 has no npc_spellclick_spells rows, matching the
	// C++ empty-bounds no-op.
	if kit == nil || kit.CreatureEntry == 0 {
		return
	}
	clickEntry := kit.CreatureEntry

	// SpellClickInfo::IsFitToRequirements (ObjectMgr.cpp:194-224).
	// userType >= SPELL_CLICK_USER_MAX (4) is NOT skipped at load —
	// ObjectMgr.cpp:8320-8330 logs the row but still inserts it, and the
	// default arm passes it as ANY. FRIEND is IsFriendlyTo, and
	// RAID/PARTY test real group membership against the summoner
	// through GetCharmerOrOwnerOrSelf; the pet arm hits the this==unit
	// case so every userType passes.
	isPet := s.player.PetGUID != 0 && vehUnitGUID == s.player.PetGUID
	motion := s.findCreatureMotion(vehUnitGUID)

	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT spell_id, cast_flags, user_type FROM npc_spellclick_spells WHERE npc_entry = ?", clickEntry)
	if err != nil {
		return
	}
	defer rows.Close()

	type spellClick struct {
		spellID   uint32
		castFlags uint8
		userType  uint8
	}
	var clicks []spellClick
	for rows.Next() {
		var sp, cf, ut uint32
		if err := rows.Scan(&sp, &cf, &ut); err == nil && sp > 0 {
			clicks = append(clicks, spellClick{spellID: sp, castFlags: uint8(cf), userType: uint8(ut)})
		}
	}

	haveData := s.server.Data != nil
	// Unit::HandleSpellClick (Unit.cpp:12984,13065-13070): handled is
	// set once a row's cast runs; the AI OnSpellClick hook fires after
	// the loop either way. The seat arm previously tracked neither.
	handled := false
	for _, click := range clicks {
		// RAID (2) and PARTY (3) are distinct arms resolving against
		// the clickee's summoner (spellClickFitsUserType,
		// ObjectMgr.cpp:194-224); the pet arm passes every userType
		// (summoner is the clicker) and a missing motion keeps the
		// stale-kit pass this site always had.
		if !isPet && motion != nil && !s.spellClickFitsUserType(motion, vehUnitGUID, 0, uint32(click.userType)) {
			continue
		}
		// ConditionMgr::IsObjectMeetingSpellClickConditions
		// (ConditionMgr.cpp:1008).
		if meets, err := s.meetSpellClickConditions(ctx, clickEntry, click.spellID, vehUnitGUID); err != nil || !meets {
			continue
		}
		// Seat arm (Unit.cpp:13006-13024): the spell must carry a
		// SPELL_AURA_CONTROL_VEHICLE effect — C++ logs a sql error and
		// continues otherwise.
		if !haveData {
			continue
		}
		spell, found, err := s.server.Data.Spell(click.spellID)
		if err != nil || !found || len(spell.Effects) == 0 {
			continue
		}
		effIndex := -1
		for i, eff := range spell.Effects {
			if eff.Aura == spellAuraControlVehicle {
				effIndex = i
				break
			}
		}
		if effIndex < 0 {
			continue
		}
		targetGUID := vehUnitGUID
		if click.castFlags&0x02 != 0 { // NPC_CLICK_CAST_TARGET_CLICKER
			targetGUID = s.playerGUID
		}
		if click.castFlags&0x01 == 0 {
			// NPC_CLICK_CAST_CASTER_CLICKER unset: the clicked creature
			// casts (Unit.cpp:12999), seat amount on the CONTROL_VEHICLE
			// effect only (Unit.cpp:13029-13031). Caster==target boards
			// the creature onto its own kit's seat via the aura leg;
			// target==clicker boards it onto the clicker's kit. The old
			// skip claimed AddPassenger was player-only — stale:
			// creature ride-aura legs board creatures today
			// (spells.go creature-caster CONTROL_VEHICLE apply).
			if motion != nil {
				s.server.castCreatureSpellInternalWithBasePoints(ctx, motion, click.spellID, targetGUID, true, map[int]int32{effIndex: int32(seatID) + 1}, nil, false, 0, 0)
				handled = true
			}
			continue
		}
		// Only effect effIndex is overridden; the other base points ride
		// the inverse of the funnel's DieSides adjustment
		// (castSpellDirectWithOverrides, Spell.cpp:7871-7877) so they land
		// back on their DBC values.
		bp := make([]int32, len(spell.Effects))
		for j, e := range spell.Effects {
			bp[j] = e.BasePoints
			if e.DieSides != 0 {
				bp[j]++
			}
		}
		bp[effIndex] = int32(seatID) + 1
		if spell.Effects[effIndex].DieSides != 0 {
			bp[effIndex]++
		}
		// Unit::HandleSpellClick (Unit.cpp:13001,13029-13031): the seat
		// cast's original caster is the clicked unit's owner under
		// NPC_CLICK_CAST_ORIG_CASTER_OWNER (0x04, SharedDefines.h:725),
		// else the clicker; an empty owner GUID falls back to the caster
		// at Spell::prepare (Spell.cpp:565-568). It rides the pending
		// original-caster slot into castSpellDirectWithOverrides, whose
		// in-cast slot feeds the Prayer of Mending T9 2P leg — the only
		// live reader. The TRIGGERED_IGNORE_CASTER_MOUNTED_OR_ON_VEHICLE
		// wrapper C++ passes on this cast is vacuous in Go: the direct
		// funnel skips the client CheckCast gauntlet (mounted gate
		// spells.go:3816, vehicle gate spells.go:3166), so both gates
		// are already bypassed. The not-in-map leg (Unit.cpp:13032-13044:
		// Aura::TryRefreshStackOrCreate) is unreachable here — the
		// callers are live packet handlers on a loaded session — and
		// the InstallAccessory caller never reaches this twin at all:
		// Go boards accessories directly via kit.AddPassenger.
		origCasterGUID := s.playerGUID
		if click.castFlags&0x04 != 0 && motion != nil && motion.OwnerGUID != 0 {
			origCasterGUID = motion.OwnerGUID
		}
		if origCasterGUID != s.playerGUID {
			s.triggeredByAuraCasterGUID = origCasterGUID
		}
		s.castSpellDirectWithBasePoints(ctx, click.spellID, targetGUID, bp)
		handled = true
	}
	// Unit::HandleSpellClick (Unit.cpp:13069-13070): OnSpellClick
	// after every row, handled as tracked above; SmartAI gated on
	// handled inside its twin.
	if motion != nil {
		s.server.fireCreatureSpellClick(ctx, motion, s.luaPlayer(), handled)
		s.server.smartSpellClick(ctx, motion, s.playerGUID, handled)
	}
}
