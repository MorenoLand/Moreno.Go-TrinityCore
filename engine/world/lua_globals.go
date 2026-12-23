package world

import (
	"context"
	"fmt"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// luaGameEventIDs is the GameEventProvider behind the Eluna
// GetActiveGameEvents / IsGameEventActive globals: the cached active event
// set (conditions.go, refreshed at most once a minute), ascending like the
// C++ GameEventMgr::ActiveEvents std::set iteration order.
func (s *Server) luaGameEventIDs() []uint32 {
	if s == nil {
		return nil
	}
	active := s.cachedActiveGameEvents(context.Background())
	ids := make([]uint32, 0, len(active))
	for id := range active {
		ids = append(ids, uint32(id))
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// luaGameEventControl is the GameEventControlProvider behind the Eluna
// StartGameEvent / StopGameEvent globals (GlobalMethods.h:2602/2617):
// (eventId, force = false), no return. It adds the event to or removes it
// from the active set (game_event_schedule.go); the world-tick 34/35 hook diff
// then fires the transition, and IsGameEventActive / GetActiveGameEvents
// read the same set. With force set it also applies the C++
// `overwrite` schedule rewrite (GameEventMgr.cpp:141-147/192-195);
// without force the schedule is untouched, as in C++, and the next event
// update follows it again.
func (s *Server) luaGameEventControl(eventID uint32, start, force bool) {
	if s == nil {
		return
	}
	// World-event rows take the StartEvent/StopEvent world branches
	// (GameEventMgr.cpp:153-181/185-232, game_event_conditions.go): the
	// start flips INACTIVE to CONDITIONS, checks the conditions and
	// saves; the stop resets the conditions and drops the save rows.
	// The active set changes at once, like C++ AddActiveEvent and
	// RemoveActiveEvent.
	ctx := context.Background()
	s.cachedActiveGameEvents(ctx)
	if start {
		s.startGameEventWorld(ctx, eventID, force)
	} else {
		s.stopGameEventWorld(ctx, eventID, force)
	}
	s.setActiveGameEvent(int64(eventID), start)
	if force {
		s.applyGameEventScheduleRewrite(context.Background(), int64(eventID), start)
	}
}

// luaMapByID is the MapProvider behind the Eluna GetMapById global:
// MapMgr::FindMap (MapManager.cpp:133-143). Nil when the map row is
// missing or without a data store; a non-instanceable map resolves only
// at instanceId 0, an instanceable map only at a generated instance id
// (never 0). Go has no per-instance map registry to check a nonzero
// instance id against, so an unknown instance still yields the map
// object (an empty-but-loaded C++ instance is indistinguishable from a
// never-created one here).
func (s *Server) luaMapByID(mapID, instanceID uint32) *scripting.Object {
	if s == nil || s.Data == nil {
		return nil
	}
	entry, found, err := s.Data.Map(mapID)
	if err != nil || !found {
		return nil
	}
	if entry.Instanceable() != (instanceID != 0) {
		return nil
	}
	return scripting.NewMapObject(mapID, instanceID, s.mapLive(mapID, instanceID))
}

// luaWorldMessage is the WorldMessageProvider behind the Eluna
// SendWorldMessage global: World::SendServerMessage(SERVER_MSG_STRING,
// message) (World.cpp:3074), bridged by broadcastServerMessageAll with the
// raw message, not the .announce LANG_SYSTEMMESSAGE wrap.
func (s *Server) luaWorldMessage(message string) {
	if s == nil {
		return
	}
	s.broadcastServerMessageAll(serverMessageString, message)
}

// luaAreaName is the AreaNameProvider behind the Eluna GetAreaName
// global: the AreaTable.dbc name for the id, unknown ids read not-found
// (the C++ sAreaTableStore null arm).
func (s *Server) luaAreaName(id uint32) (string, bool) {
	if s == nil || s.Data == nil {
		return "", false
	}
	area, found, err := s.Data.Area(id)
	if err != nil || !found {
		return "", false
	}
	return area.Name, true
}

// luaSpellFamilyFlags is the SpellFamilyFlagsProvider behind the
// MorenoCore GetSpellFamilyFlags global: the Spell.dbc
// SpellFamilyFlags word for the spell id (0 for an unknown spell or
// an out-of-range index), the SpellInfo::SpellFamilyFlags read the
// creature SpellHit (ev14) gate needs — the DBC fields the wotlk
// store already loads (store.go:1056-1058).
func (s *Server) luaSpellFamilyFlags(spellID, index uint32) uint32 {
	if s == nil || s.Data == nil || index >= 3 {
		return 0
	}
	spell, found, err := s.Data.Spell(spellID)
	if err != nil || !found {
		return 0
	}
	return spell.SpellFamilyFlags[index]
}

// luaSpellFamilyName is the SpellFamilyNameProvider behind the
// MorenoCore GetSpellFamilyName global: the Spell.dbc
// SpellFamilyName word for the spell id (0 for an unknown spell),
// the SpellInfo::SpellFamilyName read the deadly-poison enchant loop
// needs (spell_rogue.cpp:337, SPELLFAMILY_ROGUE = 8).
func (s *Server) luaSpellFamilyName(spellID uint32) uint32 {
	if s == nil || s.Data == nil {
		return 0
	}
	spell, found, err := s.Data.Spell(spellID)
	if err != nil || !found {
		return 0
	}
	return spell.SpellFamilyName
}

// luaSpellDispelType is the SpellDispelTypeProvider behind the
// MorenoCore GetSpellDispelType global: the Spell.dbc DispelType word
// for the spell id (0 for an unknown spell), the SpellInfo::Dispel
// read the deadly-poison enchant loop needs (spell_rogue.cpp:337,
// DISPEL_POISON = 4).
func (s *Server) luaSpellDispelType(spellID uint32) uint32 {
	if s == nil || s.Data == nil {
		return 0
	}
	spell, found, err := s.Data.Spell(spellID)
	if err != nil || !found {
		return 0
	}
	return spell.DispelType
}

// luaSpellPositive is the SpellPositiveProvider behind the MorenoCore
// IsPositiveSpell global: the SpellInfo::IsPositive read for a spell
// id, the positive/negative gate the deadly-poison enchant loop needs
// (spell_rogue.cpp:345-349). An unknown spell reads false, so a port
// that casts only on a known-positive spell never fires a bogus cast.
func (s *Server) luaSpellPositive(spellID uint32) bool {
	if s == nil || s.Data == nil {
		return false
	}
	spell, found, err := s.Data.Spell(spellID)
	if err != nil || !found {
		return false
	}
	return spellIsPositive(spell)
}

// luaSpellItemEnchantmentEffect is the SpellItemEnchantmentProvider
// behind the MorenoCore GetSpellItemEnchantmentEffect global: the
// SpellItemEnchantment.dbc Effect/EffectArg pair for an enchantment id
// at an effect index (0-2), the read the deadly-poison AfterHit arm
// needs (spell_rogue.cpp:318-326). An unknown enchantment or an
// out-of-range index reads (0, 0), the ITEM_ENCHANTMENT_TYPE_NONE
// pair, so the caller's combat-spell gate skips it.
func (s *Server) luaSpellItemEnchantmentEffect(enchantID, index uint32) (uint32, uint32) {
	if s == nil || s.Data == nil || index >= 3 {
		return 0, 0
	}
	entry, found, err := s.Data.SpellItemEnchantment(enchantID)
	if err != nil || !found {
		return 0, 0
	}
	return entry.Effects[index], entry.EffectArg[index]
}

// luaAddTaxiPath is the TaxiPathProvider behind the Eluna AddTaxiPath
// global: it registers the waypoints in the DBC store's taxi overlay and
// returns the used path id. Without a data store there is nowhere to
// register, so the call reads 0.
func (s *Server) luaAddTaxiPath(args scripting.TaxiPathArgs) uint32 {
	if s == nil || s.Data == nil {
		return 0
	}
	waypoints := make([]wotlk.TaxiPathWaypoint, len(args.Waypoints))
	for i, waypoint := range args.Waypoints {
		waypoints[i] = wotlk.TaxiPathWaypoint{
			MapID: waypoint.MapID,
			X:     waypoint.X,
			Y:     waypoint.Y,
			Z:     waypoint.Z,
			Flags: waypoint.Flags,
			Delay: waypoint.Delay,
		}
	}
	return s.Data.RegisterTaxiPath(args.PathID, waypoints, args.MountA, args.MountH, args.Price)
}

// luaSpawnMask is the SaveToDB spawnMask for a PerformIngameSpawn saved
// arm: 1 << map spawn mode, where the Go instance table's difficulty is
// the spawn mode; non-instance maps and missing rows read mode 0.
func (s *Server) luaSpawnMask(instanceID uint32) uint32 {
	if instanceID == 0 || s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return 1
	}
	var difficulty int64
	if err := s.CharactersStore.DB.QueryRowContext(context.Background(),
		"SELECT difficulty FROM instance WHERE id = ?", instanceID).Scan(&difficulty); err != nil || difficulty < 0 || difficulty > 30 {
		return 1
	}
	return 1 << uint(difficulty)
}

// luaPerformIngameSpawn is the SpawnProvider behind the Eluna
// PerformIngameSpawn global (GlobalMethods.h, Trinity branch). The map
// check is the FindMap nullptr arm (the luaMapByID row check; Go has no
// per-instance map registry, so an unknown instance still spawns into
// the map's instance bucket). Creature unsaved reuses summonTempCreature
// with the Map::SummonCreature duration semantics: durorresptime is
// milliseconds straight into the InitStats timer, and the type override
// after the summon is TIMED_OR_DEAD_DESPAWN (0) when it is positive,
// MANUAL_DESPAWN (7) otherwise. Creature saved mirrors the .npc add row
// (MAX(guid)+1, spawntimesecs 120) with the caller's phase and the
// instance spawn mask, then materializes a live motion like
// LoadFromDB + map->Add; the Trinity saved arm has no ForcedDespawn, so
// durorresptime is ignored there. Gameobject saved mirrors the .gobject
// add row with the caller's phase and durorresptime as spawntimesecs
// (SetRespawnTime takes seconds on this arm); gameobject unsaved mirrors
// the SummonGameObject dynamic spawn with durorresptime seconds as the
// despawn timer. DELTAS: the Trinity displayId DBC check on the
// gameobject arm has no Go counterpart (the SummonGameObject path skips
// it too), so only a missing template reads nil; a saved gameobject is
// broadcast like a fresh .gobject add rather than waiting for grid load.
func (s *Server) luaPerformIngameSpawn(args scripting.SpawnArgs) *scripting.Object {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || s.Data == nil {
		return nil
	}
	if _, found, err := s.Data.Map(args.MapID); err != nil || !found {
		return nil
	}
	// Map::AddToMap rejects invalid coordinates and the caller
	// deletes the object (Map.cpp:651-655): a script spawn at
	// out-of-bounds coords persists no row, motion, or state.
	if !validTrinityMapCoordinates(args.X, args.Y, args.Z, args.O) {
		return nil
	}
	ctx := context.Background()
	switch args.SpawnType {
	case 1:
		var exists int64
		if err := s.WorldStore.DB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM creature_template WHERE entry = ?", args.Entry).Scan(&exists); err != nil || exists == 0 {
			return nil
		}
		if args.Save {
			return s.luaSpawnSavedCreature(ctx, args)
		}
		summonType := uint8(7)
		if args.DurOrRespawnTime > 0 {
			summonType = 0
		}
		origin := tempSummonOrigin{Map: args.MapID, InstanceID: args.InstanceID,
			X: args.X, Y: args.Y, Z: args.Z, O: args.O, Phase: args.Phase, HasPhase: true}
		motion := s.summonTempCreature(ctx, origin, args.Entry, args.X, args.Y, args.Z, args.O, summonType, args.DurOrRespawnTime)
		if motion == nil {
			return nil
		}
		return s.luaMotionCreature(motion)
	case 2:
		tmpl, err := gobjectTemplateByEntry(ctx, s.WorldStore.DB, args.Entry)
		if err != nil || tmpl == nil {
			return nil
		}
		if args.Save {
			return s.luaSpawnSavedGameObject(ctx, args, tmpl)
		}
		return s.luaSpawnRuntimeGameObject(args, tmpl)
	default:
		return nil
	}
}

// luaSpawnSavedCreature is the PerformIngameSpawn creature-save arm.
func (s *Server) luaSpawnSavedCreature(ctx context.Context, args scripting.SpawnArgs) *scripting.Object {
	var guid uint32
	if err := s.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(guid), 0) + 1 FROM creature").Scan(&guid); err != nil {
		return nil
	}
	if _, err := s.WorldStore.DB.ExecContext(ctx,
		"INSERT INTO creature (guid, id, map, spawnMask, phaseMask, position_x, position_y, position_z, orientation, spawntimesecs, MovementType) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 120, 0)",
		guid, args.Entry, args.MapID, s.luaSpawnMask(args.InstanceID), args.Phase, args.X, args.Y, args.Z, args.O); err != nil {
		return nil
	}
	motion := s.materializeSavedCreatureSpawn(ctx, guid, args.Entry, args.MapID, args.InstanceID, args.Phase, args.X, args.Y, args.Z, args.O)
	if motion == nil {
		return nil
	}
	return s.luaMotionCreature(motion)
}

// materializeSavedCreatureSpawn is the LoadFromDB(addToMap=true) live
// leg shared by the PerformIngameSpawn creature-save arm and .npc add
// (cs_npc.cpp:165-173): motion materialization plus the immediate
// create broadcast to the visible set, instead of waiting for the
// next streaming sweep.
func (s *Server) materializeSavedCreatureSpawn(ctx context.Context, guid, entry, mapID, instanceID, phase uint32, x, y, z, o float32) *creatureMotion {
	var walkSpeed, runSpeed float64 = 1.0, 1.14286
	_ = s.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COALESCE(speed_walk, 1), COALESCE(speed_run, 1.14286) FROM creature_template WHERE entry = ?",
		entry).Scan(&walkSpeed, &runSpeed)
	motion := s.motionFor(ctx, guid, entry, mapID, instanceID, x, y, z, o, 0, 0, float32(walkSpeed), float32(runSpeed), 0)
	if motion == nil {
		return nil
	}
	s.motionMu.Lock()
	motion.PhaseMask = phase
	s.motionMu.Unlock()
	stats := s.loadCreatureStats(ctx, entry)
	spawn := creatureSpawn{
		GUID: guid, RawGUID: motion.GUID, Entry: entry, Map: mapID,
		X: x, Y: y, Z: z, Orientation: o, PhaseMask: phase,
		Model: stats.Model, Faction: motion.Faction, NPCFlags: stats.NPCFlags,
		UnitFlags: stats.UnitFlags, Level: stats.Level,
		Health: stats.Health, MaxHealth: stats.MaxHealth,
		Scale: stats.Scale, Mana: stats.Mana,
		FlagsExtra: stats.FlagsExtra, TypeFlags: stats.TypeFlags,
		WalkSpeed: normalizeTemplateWalkRate(float32(walkSpeed)), RunSpeed: normalizeTemplateRunRate(float32(runSpeed)),
	}
	s.applyCreatureMotionToSpawn(playerState{Map: mapID, InstanceID: instanceID}, &spawn)
	s.broadcastCreatureCreateToVisibleSetBuilt(mapID, instanceID, spawn.X, spawn.Y, spawn.Z, &spawn, nil,
		func(observer *session) (uint16, []byte) {
			return creatureCreatePacketForObserver(ctx, spawn, observer, true)
		})
	return motion
}

// luaSpawnSavedGameObject is the PerformIngameSpawn gameobject-save arm.
func (s *Server) luaSpawnSavedGameObject(ctx context.Context, args scripting.SpawnArgs, tmpl *gobjectTemplateRow) *scripting.Object {
	rotX, rotY, rotZ, rotW := gobjectQuatFromEulerZYX(float64(args.O), 0, 0)
	res, err := s.WorldStore.DB.ExecContext(ctx, `INSERT INTO gameobject (id, map, spawnMask, phaseMask, position_x, position_y, position_z, orientation, rotation0, rotation1, rotation2, rotation3, spawntimesecs, animprogress, state)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 255, 1)`,
		args.Entry, args.MapID, s.luaSpawnMask(args.InstanceID), args.Phase, args.X, args.Y, args.Z, args.O, rotX, rotY, rotZ, rotW, args.DurOrRespawnTime)
	if err != nil {
		return nil
	}
	spawnID, _ := res.LastInsertId()
	size := tmpl.size
	if size <= 0 {
		size = 1.0
	}
	spawn := gameObjectSpawn{
		GUID: uint32(spawnID), Entry: args.Entry, Map: args.MapID,
		X: args.X, Y: args.Y, Z: args.Z, Orientation: args.O,
		RotationX: rotX, RotationY: rotY, RotationZ: rotZ, RotationW: rotW,
		State: GameObjectStateReady, Type: tmpl.goType, DisplayID: tmpl.displayID,
		Size: size, ParentRotation: [4]float32{0, 0, 0, 1}, PhaseMask: args.Phase,
	}
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(buildGameObjectUpdate(spawn, true))
	if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil && packet != nil {
		s.broadcastGameObjectCreateToVisibleSetAt(packet.Opcode, packet.Payload.Bytes(), args.MapID, args.InstanceID, args.X, args.Y, args.Z, args.Phase)
	}
	state, ok := s.loadLuaGameObject(ctx, uint32(spawnID), args.Entry)
	if !ok {
		return nil
	}
	state.InstanceID = args.InstanceID
	return s.luaGameObjectObject(state)
}

// luaSpawnRuntimeGameObject is the PerformIngameSpawn gameobject-unsaved
// arm: the SummonGameObject dynamic spawn on the caller's map, instance,
// and phase, with durorresptime seconds as the despawn timer.
func (s *Server) luaSpawnRuntimeGameObject(args scripting.SpawnArgs, tmpl *gobjectTemplateRow) *scripting.Object {
	lowGUID := s.nextDynamicGameObjectLowGUID()
	newGUID := gameObjectGUID(lowGUID, args.Entry)
	size := tmpl.size
	if size <= 0 {
		size = 1.0
	}
	rx, ry, rz, rw := gobjectQuatFromEulerZYX(float64(args.O), 0, 0)
	dyn := &dynamicGameObjectState{GUID: newGUID, LowGUID: lowGUID, Entry: args.Entry, NotSpawnedByDefault: true, Map: args.MapID, InstanceID: args.InstanceID, X: args.X, Y: args.Y, Z: args.Z, Orientation: args.O, State: GameObjectStateReady, AnimProgress: summonGOAnimProgress(tmpl.goType), Type: tmpl.goType, DisplayID: tmpl.displayID, Size: size, ParentRotation: [4]float32{0, 0, 0, 1}, LocalRotation: [4]float32{rx, ry, rz, rw}, PhaseMask: args.Phase, IsRuntimeSpawn: true}
	// Ownerless dynamic spawn: expiry despawns (chest/goober
	// restock exception inside armSummonGameObjectRespawn).
	s.armSummonGameObjectRespawn(dyn, args.DurOrRespawnTime)
	s.spawnDynamicGameObject(dyn)
	state := luaGameObjectState{GUID: newGUID, LowGUID: lowGUID, Entry: args.Entry, DisplayID: tmpl.displayID, Name: tmpl.name, Map: args.MapID, InstanceID: args.InstanceID, X: args.X, Y: args.Y, Z: args.Z, Orientation: args.O, Type: uint32(tmpl.goType), GoState: 1, LootState: 1, PhaseMask: args.Phase}
	return s.luaGameObjectObject(state)
}

// luaSendMail is the SendMailProvider behind the Eluna SendMail global
// (GlobalMethods.h): MailDraft::SendMailTo with MAIL_NORMAL, the caller's
// stationery, MAIL_CHECK_MASK_NONE, and deliver_time = now + delay. The
// item pairs are validated before anything is written (the C++
// luaL_error arms abort before the transaction commits, so a bad pair
// persists nothing either way): unknown entries and out-of-MaxCount
// amounts error, mirroring Item::CreateItem + the MaxCount gate. Items
// are minted like the recovered-item mail (generateItemGUID +
// item_instance with the template Duration, owner = receiver). Expiry
// is the SendMailTo rule via mailSendExpireDelay: COD 3 days, else a
// game-master sender 90 days, else 30 days, counted from delivery. The
// receiver row is written whether or not the character is online (the
// Eluna overload skips the receiver-existence gate); an online receiver
// gets the usual arrival notify. Without a store the call is a no-op,
// like the other provider-less globals.
func (s *Server) luaSendMail(args scripting.SendMailArgs) error {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return nil
	}
	ctx := context.Background()
	type mintedItem struct {
		entry  uint32
		amount uint32
	}
	minted := make([]mintedItem, 0, len(args.Items))
	for _, pair := range args.Items {
		var maxCount int64
		if err := s.WorldStore.DB.QueryRowContext(ctx,
			"SELECT COALESCE(maxcount, 0) FROM item_template WHERE entry = ?", pair.Entry).Scan(&maxCount); err != nil {
			return fmt.Errorf("Item entry %d does not exist", pair.Entry)
		}
		if pair.Amount < 1 || (maxCount > 0 && int64(pair.Amount) > maxCount) {
			return fmt.Errorf("Item entry %d has invalid amount %d", pair.Entry, pair.Amount)
		}
		minted = append(minted, mintedItem{entry: pair.Entry, amount: pair.Amount})
	}
	now := time.Now().Unix()
	deliver := now + int64(args.Delay)
	senderGM := false
	if sess := s.findSessionByGUID(uint64(args.SenderLow)); sess != nil {
		senderGM = sessionIsGameMaster(sess)
	}
	expire := deliver + mailSendExpireDelay(senderGM, args.COD)
	nextMailID := s.generateMailID()
	hasItems := 0
	if len(minted) > 0 {
		hasItems = 1
	}
	if _, err := s.CharactersStore.DB.ExecContext(ctx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
		VALUES (?, 0, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`,
		nextMailID, args.Stationery, args.SenderLow, args.ReceiverLow, args.Subject, args.Text, hasItems, expire, deliver, args.Money, args.COD); err != nil {
		return err
	}
	for _, item := range minted {
		nextItemGUID := int64(s.generateItemGUID())
		if nextItemGUID <= 0 {
			continue
		}
		mailDuration, mailCharges, mailDurability := s.itemTemplateCreateSeed(ctx, item.entry)
		if _, err := s.CharactersStore.DB.ExecContext(ctx,
			"INSERT INTO item_instance (guid, itemEntry, owner_guid, count, duration, charges, durability) VALUES (?, ?, ?, ?, ?, ?, ?)",
			nextItemGUID, item.entry, args.ReceiverLow, item.amount, mailDuration, mailCharges, mailDurability); err != nil {
			continue
		}
		_, _ = s.CharactersStore.DB.ExecContext(ctx,
			"INSERT INTO mail_items (mail_id, item_guid, receiver) VALUES (?, ?, ?)",
			nextMailID, nextItemGUID, args.ReceiverLow)
	}
	s.notifyMailAvailable(uint64(args.ReceiverLow))
	return nil
}

// luaAddVendorItem is the VendorAddProvider behind the Eluna
// AddVendorItem global (GlobalMethods.h, Trinity branch): the
// ObjectMgr::IsVendorItemValid gates in C++ order (creature template,
// vendor flag, item template, ExtendedCost DBC row, maxcount/incrtime
// coherence, duplicate (item, ExtendedCost) pair), then the
// WORLD_INS_NPC_VENDOR insert (entry, item, maxcount, incrtime,
// extendedcost, no slot — the C++ statement likewise omits it). A failed
// gate reads a silent no-op like the C++ return-0 arm. Go loads vendor
// rows from the DB on every list/buy call, so the insert is immediately
// visible with no cache to refresh.
func (s *Server) luaAddVendorItem(entry, item uint32, maxCount int32, incrTime, extCost uint32) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || s.Data == nil {
		return
	}
	ctx := context.Background()
	var npcFlag uint32
	if err := s.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COALESCE(npcflag, 0) FROM creature_template WHERE entry = ?", entry).Scan(&npcFlag); err != nil || npcFlag&unitNPCFlagVendor == 0 {
		return
	}
	var exists int64
	if err := s.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM item_template WHERE entry = ?", item).Scan(&exists); err != nil || exists == 0 {
		return
	}
	if extCost != 0 {
		if _, found, err := s.Data.ItemExtendedCost(extCost); err != nil || !found {
			return
		}
	}
	if (maxCount > 0 && incrTime == 0) || (maxCount == 0 && incrTime > 0) {
		return
	}
	if s.vendorItemCostPairPresent(ctx, entry, item, extCost) {
		return
	}
	if _, err := s.WorldStore.DB.ExecContext(ctx,
		"INSERT INTO npc_vendor (entry, item, maxcount, incrtime, extendedcost) VALUES (?, ?, ?, ?, ?)",
		entry, item, maxCount, incrTime, extCost); err == nil {
		s.clearVendorItemRemoved(entry, item, extCost)
	}
}

// luaVendorRemoveItem is the VendorRemoveProvider behind the Eluna
// VendorRemoveItem global: the C++ template-missing arm is an error the
// runtime turns into the "valid CreatureEntry expected" argerror, and the
// WORLD_DEL_NPC_VENDOR delete removes every row for (entry, item),
// matching the C++ statement (not just one ExtendedCost variant).
func (s *Server) luaVendorRemoveItem(entry, item uint32) error {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	ctx := context.Background()
	var exists int64
	if err := s.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM creature_template WHERE entry = ?", entry).Scan(&exists); err != nil || exists == 0 {
		return fmt.Errorf("valid CreatureEntry expected")
	}
	s.removeVendorItemLive(ctx, entry, item)
	return nil
}

// luaVendorRemoveAllItems is the VendorRemoveAllProvider behind the Eluna
// VendorRemoveAllItems global (GlobalMethods.h:1923-1941): the C++ loop
// copies the vendor list and RemoveVendorItem's each listed item by
// (entry, item) — an empty list returns before any DB delete, so rows
// C++ dropped at load persist. No template check exists on this arm.
func (s *Server) luaVendorRemoveAllItems(entry uint32) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	ctx := context.Background()
	seen := make(map[uint32]bool)
	for _, r := range s.expandedVendorRows(ctx, entry) {
		if !seen[uint32(r.item)] {
			seen[uint32(r.item)] = true
			s.removeVendorItemLive(ctx, entry, uint32(r.item))
		}
	}
}

// luaKickPlayer is the KickProvider behind the Eluna Kick global:
// WorldSession::KickPlayer on the session for the player's GUID, the
// socket close + session-map removal of the command kick path. An
// unknown GUID no-ops.
func (s *Server) luaKickPlayer(playerGUID uint64) {
	if s == nil {
		return
	}
	if sess := s.findSessionByGUID(playerGUID); sess != nil {
		s.kickSession(sess)
	}
}

// luaBan is the BanProvider behind the Eluna Ban global: the C++
// validation arms (account upper-latin, character normalize, IP shape)
// run first, then World::BanAccount via the shared server ban core. The
// result maps BanReturn to the Eluna ints (0 success, 1 syntax, 2 not
// found, 3 longer/existing ban).
func (s *Server) luaBan(args scripting.BanArgs) (int, string) {
	if s == nil {
		return 0, ""
	}
	nameOrIP := args.NameOrIP
	switch args.Mode {
	case banModeAccount:
		if !utf8.ValidString(nameOrIP) {
			return 0, "invalid account name"
		}
		nameOrIP = upperOnlyLatin(nameOrIP)
	case banModeCharacter:
		if nameOrIP == "" || !utf8.ValidString(nameOrIP) {
			return 0, "invalid character name"
		}
		nameOrIP = normalizePlayerName(nameOrIP)
	case banModeIP:
		if !isBanIPAddress(nameOrIP) {
			return 0, "invalid ip"
		}
	}
	switch s.banAccount(context.Background(), args.Mode, nameOrIP, args.Duration, args.Reason, args.WhoBanned) {
	case banSuccess:
		return 0, ""
	case banNotFound:
		return 2, ""
	case banExists:
		return 3, ""
	default:
		return 1, ""
	}
}

// luaSaveAllPlayers is the SaveAllPlayersProvider behind the Eluna
// SaveAllPlayers global: ObjectAccessor::SaveAllPlayers, the same
// snapshot-and-save loop as the .saveall command minus its permission
// gate and message.
func (s *Server) luaSaveAllPlayers() {
	if s == nil {
		return
	}
	ctx := context.Background()
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		_ = sess.savePlayerState(ctx, 1, false)
	}
}
