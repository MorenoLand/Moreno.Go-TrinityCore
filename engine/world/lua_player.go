package world

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

func (s *Server) luaPlayers() []*scripting.Object {
	s.sessionsMu.RLock()
	players := make([]*scripting.Object, 0, len(s.sessions))
	for value := range s.sessions {
		if value.worldReady.Load() {
			if player := value.luaPlayer(); player != nil {
				players = append(players, player)
			}
		}
	}
	s.sessionsMu.RUnlock()
	return players
}

func (s *session) triggerPlayerEvent(ctx context.Context, event int, args ...any) {
	_, _ = s.triggerPlayerEventValues(ctx, event, args...)
}

func (s *session) triggerPlayerEventValues(ctx context.Context, event int, args ...any) ([]any, error) {
	if s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return nil, nil
	}
	values, err := s.server.Features.Scripts.TriggerPlayerEvent(ctx, event, append([]any{event}, args...)...)
	if err != nil {
		s.debug("lua player event failed", "account", s.accountName, "event", event, "error", err)
	}
	return values, err
}

func (s *session) triggerPlayerEventValues2(ctx context.Context, event int, args ...any) ([][]any, error) {
	if s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return nil, nil
	}
	values, err := s.server.Features.Scripts.TriggerPlayerEvent2(ctx, event, append([]any{event}, args...)...)
	if err != nil {
		s.debug("lua player event failed", "account", s.accountName, "event", event, "error", err)
	}
	return values, err
}

func (s *Server) findPlayer(guid uint64) *scripting.Object {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for value := range s.sessions {
		if value.worldReady.Load() && value.playerGUID == guid {
			return value.luaPlayer()
		}
	}
	return nil
}

// luaPlayerOrNil is the nil-session-safe twin of luaPlayer: a missing
// session yields nil, the Eluna::Push((Player*)nullptr) = nil twin.
func luaPlayerOrNil(s *session) *scripting.Object {
	if s == nil {
		return nil
	}
	return s.luaPlayer()
}

// playerHoverHeightFold applies the Unit::SetHover hover-height Z fold
// (Unit.cpp:13789-13803) for a player whose HOVER slot already flipped:
// on enable the Z rises by 1 (UNIT_FIELD_HOVERHEIGHT 1.0, Player.cpp:546,
// 17459) when it sits less than that height above the floor; on disable
// it drops by the same height, floored at the floor, then clamped through
// the UpdateAllowedPositionZ twin below. No alive gate: the C++ leg runs
// when (!isDying() || GetTypeId() != TYPEID_UNIT), always true for a
// player. A failed floor lookup leaves newZ at Z - hoverHeight and the
// clamp no-ops, matching C++ with an INVALID floor.
func (s *session) playerHoverHeightFold(enable bool) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	state := s.player
	const hoverHeight = float32(1)
	mapID := state.Map
	x, y, z := state.X, state.Y, state.Z
	if enable {
		// Unit::SetHover enable leg (Unit.cpp:13789-13792): no need to
		// check height on ascent — raise only when the current Z sits
		// less than hoverHeight above the floor (the GetFloorZ twin:
		// mapStaticFloorZ first, mapHeight fallback, the strip-34
		// creature arm's pattern). A failed floor lookup skips the
		// raise, matching C++ where an INVALID floor leaves Z - floorZ
		// above the height.
		floorZ, ok := s.server.worldObjectFloorZ(mapID, x, y, z, s.playerLiquidCollisionHeight())
		if ok && z-floorZ < hoverHeight {
			state.Z = z + hoverHeight
			s.playerUpdateHeightPassengers()
		}
	} else {
		// Unit::SetHover disable leg (Unit.cpp:13795-13802): drop by
		// hoverHeight, floored at the floor, then the
		// UpdateAllowedPositionZ twin below — which reads the already
		// cleared HOVER flag, so its hover offset is 0, as in C++
		// (flag cleared at :13795, clamp at :13800). A failed floor
		// lookup leaves newZ at Z - hoverHeight and the clamp
		// no-ops, matching C++ with an INVALID floor.
		newZ := z - hoverHeight
		floorZ, ok := s.server.worldObjectFloorZ(mapID, x, y, z, s.playerLiquidCollisionHeight())
		if ok && floorZ > newZ {
			newZ = floorZ
		}
		// UpdateAllowedPositionZ (Object.cpp:1458-1511) in the
		// updateAllowedPositionZForMotion shape (terrain.go):
		// the HOVER flag is already cleared, so the hover
		// offset is 0; a transport skips the clamp
		// (Object.cpp:1460-1467). Flyers floor at ground
		// (runtimeCanFly is the CAN_FLY-flag twin,
		// Player.h:2172). The transport skip reads GetTransport
		// (the MO transport only): a vehicle rider's stamp names
		// the vehicle and still clamps. CanSwim
		// (Unit.cpp:13318-13330) denies on UNIT_FLAG_CANNOT_SWIM
		// ahead of the PLAYER_CONTROLLED arm, so a cannot-swim
		// player takes the walker snap-to-ground, not the
		// water-or-ground clamp.
		if s.server.playerTransportGUID(state) == 0 {
			if s.runtimeCanFly {
				if ground, ok := s.server.worldObjectMapHeight(mapID, x, y, newZ, s.playerLiquidCollisionHeight(), true, terrainDefaultHeightSearch); ok && newZ < ground {
					newZ = ground
				}
			} else if playerCanSwim(state.UnitFlags, state.UnitFlags2) {
				if maxZ, ground := s.server.mapWaterOrGroundLevel(mapID, x, y, newZ, s.playerLiquidCollisionHeight()); maxZ > terrainInvalidHeight {
					if newZ > maxZ {
						newZ = maxZ
					} else if newZ < ground {
						newZ = ground
					}
				}
			} else if ground, ok := s.server.worldObjectMapHeight(mapID, x, y, newZ, s.playerLiquidCollisionHeight(), true, terrainDefaultHeightSearch); ok && ground > terrainInvalidHeight {
				newZ = ground
			}
		}
		state.Z = newZ
		s.playerUpdateHeightPassengers()
	}
}

// playerUpdateHeightPassengers is the vehicle leg of
// Unit::UpdateHeight (Unit.cpp:13442-13447): a player vehicle base
// changing height relocates its passengers to the new Z. No kit, no-op.
func (s *session) playerUpdateHeightPassengers() {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	s.server.relocatePassengers(s.player.Map, s.player.InstanceID, s.playerGUID, s.player.X, s.player.Y, s.player.Z, s.player.Orientation)
}

// luaTransportObject builds the minimal Transport Lua object for a
// transport GUID (any GUID form), or nil when no spawn resolves.
// EnableMovement is Transport::EnableMovement (Transport.cpp:
// 563-569), the canBeStopped-gated _pendingStop latch the gunship /
// HoR scripts drive (boss_icecrown_gunship_battle.cpp:778,
// halls_of_reflection.cpp:1150).
func (s *Server) luaTransportObject(guid uint64) any {
	if s == nil || guid == 0 {
		return nil
	}
	spawn, attached := s.transportSpawnForGUID(guid)
	if !attached {
		return nil
	}
	transportMethods := map[string]scripting.ObjectMethod{}
	transportMethods["GetObjectType"] = luaNoArgs(func() any { return "Transport" })
	transportMethods["GetEntry"] = luaNoArgs(func() any { return spawn.Entry })
	transportMethods["EnableMovement"] = func(_ context.Context, args []any) ([]any, error) {
		s.enableTransportMovement(guid, luaOptionalBoolArg(args, 0, true))
		return nil, nil
	}
	return &scripting.Object{Type: "Transport", Fields: map[string]any{"GUID": guid, "Entry": spawn.Entry}, Methods: transportMethods}
}

func (s *session) luaPlayer() *scripting.Object {
	if !s.playerLoaded || s.player == nil {
		return nil
	}
	state := s.player
	powerType := playerPowerType(state)
	fields := map[string]any{"Name": state.Name, "GUID": state.GUID, "GUIDLow": uint32(state.GUID), "MapId": state.Map, "InstanceId": state.InstanceID, "Level": state.Level, "Race": state.Race, "Class": state.Class, "Gender": state.Gender, "Team": teamForRace(state.Race), "IsGM": s.security > 0, "InWorld": true, "X": state.X, "Y": state.Y, "Z": state.Z, "Orientation": state.Orientation, "Zone": state.Zone, "Health": state.Health, "MaxHealth": state.MaxHealth, "Power": state.Powers[powerType], "MaxPower": state.MaxPowers[powerType], "PowerType": powerType, "InCombat": s.attackTarget != 0 || state.UnitFlags&unitFlagInCombat != 0, "CombatReach": miscPlayerCombatReach(state), "PhaseMask": s.currentPlayerPhaseMask()}
	methods := map[string]scripting.ObjectMethod{}
	methods["GetName"] = luaNoArgs(func() any { return state.Name })
	// SetName is Unit::SetName (UnitMethods.h:1501, Object.h:338):
	// the Eluna empty-name gate and a memory-only write to the live
	// player state (no DB write, matching C++). GetName above already
	// reads state.Name live, so the new name reads back; DELTA:
	// the object's Fields["Name"] snapshot and already-sent query
	// responses keep the old name.
	methods["SetName"] = func(_ context.Context, args []any) ([]any, error) {
		name, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		if len(name) == 0 {
			return nil, nil
		}
		state.Name = name
		return nil, nil
	}
	methods["GetGUID"] = luaNoArgs(func() any { return state.GUID })
	methods["GetGUIDLow"] = luaNoArgs(func() any { return uint32(state.GUID) })
	methods["GetMapId"] = luaNoArgs(func() any { return state.Map })
	methods["GetInstanceId"] = luaNoArgs(func() any { return state.InstanceID })
	// GetPhaseMask/SetPhaseMask are WorldObject::GetPhaseMask/SetPhaseMask
	// (WorldObjectMethods.h:55-61) with virtual dispatch to
	// Player::SetPhaseMask: the derived mask read (currentPlayerPhaseMask)
	// and the miscSetPhaseMask twin write (override slot, propagation,
	// strip, vehicle root, forced tail when update, default true).
	methods["GetPhaseMask"] = luaNoArgs(func() any { return s.currentPlayerPhaseMask() })
	methods["SetPhaseMask"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("SetPhaseMask requires a phase mask")
		}
		mask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		miscSetPhaseMask(s, mask, luaOptionalBoolArg(args, 1, true))
		return nil, nil
	}
	// GetContactPoint is WorldObject::GetContactPoint (Object.cpp:3334-3338)
	// via luaContactPoint (lua_objects.go): this player is the target,
	// args[0] the searcher, args[1] the optional distance (felmyst's
	// GetContactPoint(me, 70) breath point).
	methods["GetContactPoint"] = func(_ context.Context, args []any) ([]any, error) {
		var hover float32
		if s.hasAuraType(spellAuraHover) {
			hover = 1.0
		}
		return luaContactPoint(s.server, state.Map, state.InstanceID, state.X, state.Y, state.Z, miscPlayerCombatReach(state), hover, args)
	}
	// GetNearPosition is WorldObject::GetNearPosition (Object.cpp:3313-3318)
	// via luaNearPosition (lua_objects.go).
	methods["GetNearPosition"] = func(_ context.Context, args []any) ([]any, error) {
		src := newPlayerPathSource(s)
		return luaNearPosition(s.server, state.Map, state.X, state.Y, state.Z, state.Orientation, src.pathCollisionHeight(), src.pathHoverOffset(), args)
	}
	// GetRandomNearPosition is WorldObject::GetRandomNearPosition
	// (Object.cpp:3327-3332) via luaRandomNearPosition (lua_objects.go).
	methods["GetRandomNearPosition"] = func(_ context.Context, args []any) ([]any, error) {
		src := newPlayerPathSource(s)
		return luaRandomNearPosition(s.server, state.Map, state.X, state.Y, state.Z, state.Orientation, src.pathCollisionHeight(), src.pathHoverOffset(), args)
	}
	// GetMap is WorldObject::GetMap: the DBC-backed Map object for the
	// player's map/instance (NewMapObject + mapLive, the same
	// builder behind the creature surface and the instance hooks' map
	// argument). Nil when the server store is unavailable.
	methods["GetMap"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil || s.server.Data == nil {
			return []any{nil}, nil
		}
		return []any{scripting.NewMapObject(state.Map, state.InstanceID, s.server.mapLive(state.Map, state.InstanceID))}, nil
	}
	// SendEncounterUnit(frameType, unit, param1, param2) is the player
	// twin of the handler-creature bridge (lua_creature_events.go): it
	// bridges InstanceScript::SendEncounterUnit (InstanceScript.cpp:
	// 703-736) over sendEncounterUnit (instance_encounter_frame.go)
	// for the player's instance. frameType is the EncounterFrame enum
	// (InstanceScript.h:57-64); unit defaults to the player and an
	// explicit nil unit sends nothing for the GUID-carrying types,
	// C++-exact; param1 and param2 are optional uint8s defaulting to
	// 0. Backs the halion leave-twilight-realm UNK7 leg
	// (boss_halion.cpp:1648-1654), whose aura target is a player.
	methods["SendEncounterUnit"] = func(_ context.Context, args []any) ([]any, error) {
		if s.server == nil {
			return nil, nil
		}
		frameType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		unitGUID := state.GUID
		if len(args) > 1 && args[1] != nil {
			unitGUID = luaObjectGUID(args[1])
		}
		var param1, param2 uint8
		if len(args) > 2 {
			p1, err := luaUint32Arg(args, 2)
			if err != nil {
				return nil, err
			}
			param1 = uint8(p1)
		}
		if len(args) > 3 {
			p2, err := luaUint32Arg(args, 3)
			if err != nil {
				return nil, err
			}
			param2 = uint8(p2)
		}
		s.server.sendEncounterUnit(state.Map, state.InstanceID, unitGUID, frameType, param1, param2)
		return nil, nil
	}
	// GetZoneId/GetAreaId are WorldObject::GetZoneId()/GetAreaId() via
	// Map::GetZoneAndAreaId (Map.cpp:2641): the area id resolves from the
	// player's map + position and the zone id is the area's ParentAreaID
	// when set. The Go twin is Server.zoneAndAreaID (terrain.go), the
	// same resolution the creature surface (lua_creature_events.go) and
	// the gameobject surface (lua_objects.go) use. Both return 0 when
	// the server or the position cannot be resolved. Backs the World
	// item_scripts only-for-flight gates (item_scripts.cpp:52-75).
	methods["GetZoneId"] = luaNoArgs(func() any {
		if s.server == nil {
			return uint32(0)
		}
		zoneID, _ := s.server.zoneAndAreaID(state.Map, state.X, state.Y, state.Z, 0)
		return zoneID
	})
	methods["GetAreaId"] = luaNoArgs(func() any {
		if s.server == nil {
			return uint32(0)
		}
		_, areaID := s.server.zoneAndAreaID(state.Map, state.X, state.Y, state.Z, 0)
		return areaID
	})
	methods["GetObjectType"] = luaNoArgs(func() any { return "Player" })
	methods["GetZ"] = luaNoArgs(func() any { return state.Z })
	methods["GetLevel"] = luaNoArgs(func() any { return state.Level })
	// GetShapeshiftForm is Unit::GetShapeshiftForm (Unit.h): the
	// player's current shapeshift form (SpellAuraDefines.h:409-438 —
	// FORM_NONE 0, FORM_CAT 1, FORM_TREE 2, FORM_BEAR 5,
	// FORM_DIREBEAR 8, FORM_MOONKIN 31), read live from the player
	// state. Backs the druid forms-trinket CheckProc gate
	// (spell_druid.cpp:367-385).
	methods["GetShapeshiftForm"] = luaNoArgs(func() any { return uint32(state.ShapeshiftForm) })
	// IsInFeralForm is Unit::IsInFeralForm (Unit.cpp:9164-9168): cat,
	// bear or direbear form.
	methods["IsInFeralForm"] = luaNoArgs(func() any { return state.isInFeralForm() })
	methods["GetRace"] = luaNoArgs(func() any { return state.Race })
	methods["GetClass"] = luaNoArgs(func() any { return state.Class })
	// GetClassMask/GetRaceMask are Unit::GetClassMask/GetRaceMask
	// (Unit.h:849/852). IsArmorer/IsBanker/IsBattleMaster/IsGuildMaster/
	// IsTabardDesigner are the Unit.h:1011-1019 UNIT_NPC_FLAGS reads
	// (REPAIR 0x1000, BANKER 0x20000, BATTLEMASTER 0x100000, PETITIONER
	// 0x40000, TABARDDESIGNER 0x80000); players carry no NPC flags, so
	// all read false. IsPvPFlagged is Unit::IsPvP (Unit.h:914), the
	// UNIT_FIELD_BYTES_2 PvP byte flag, the player PVPFlags bit in Go.
	methods["GetClassMask"] = luaNoArgs(func() any { return unitClassRaceMask(uint32(state.Class)) })
	methods["GetRaceMask"] = luaNoArgs(func() any { return unitClassRaceMask(uint32(state.Race)) })
	// GetClassAsString/GetRaceAsString are Unit::GetClassAsString/
	// GetRaceAsString (UnitMethods.h:1152/1195): ChrClasses/ChrRaces
	// Name[locale] for the player's class/race, nil on a missing row.
	methods["GetClassAsString"] = func(_ context.Context, args []any) ([]any, error) {
		locale, err := dbcLocaleArg(args)
		if err != nil {
			return nil, err
		}
		name, err := s.server.dbcLocaleName("ChrClasses", uint32(state.Class), 4, locale)
		if err != nil {
			return nil, err
		}
		return []any{name}, nil
	}
	methods["GetRaceAsString"] = func(_ context.Context, args []any) ([]any, error) {
		locale, err := dbcLocaleArg(args)
		if err != nil {
			return nil, err
		}
		name, err := s.server.dbcLocaleName("ChrRaces", uint32(state.Race), 14, locale)
		if err != nil {
			return nil, err
		}
		return []any{name}, nil
	}
	// GetControllerGUID/GetControllerGUIDS are Unit::GetCharmerOrOwnerGUID
	// (Unit.h:1170) and WorldObject::GetCharmerOrOwnerOrOwnGUID
	// (Object.cpp:2196): charmer else owner, else the unit's own GUID.
	// Charmer slot (UNIT_FIELD_CHARMEDBY) first, else the owner slot
	// (UNIT_FIELD_SUMMONEDBY, state.SummonedByGUID — an owned but
	// uncharmed player resolves to its owner, Object.cpp:2196-2201);
	// the S form falls back to the own GUID.
	methods["GetControllerGUID"] = luaNoArgs(func() any {
		if state.CharmerGUID != 0 {
			return state.CharmerGUID
		}
		return state.SummonedByGUID
	})
	methods["GetControllerGUIDS"] = luaNoArgs(func() any {
		if state.CharmerGUID != 0 {
			return state.CharmerGUID
		}
		if state.SummonedByGUID != 0 {
			return state.SummonedByGUID
		}
		return state.GUID
	})
	// GetBaseSpellPower is Unit::GetBaseSpellPower (UnitMethods.h:743):
	// the PLAYER_FIELD_MOD_DAMAGE_DONE_POS + school field. C++ writes
	// that field only for schools HOLY..SHADOW
	// (Player::UpdateSpellDamageAndHealingBonus, StatSystem.cpp): POS
	// is SpellBaseDamageBonusDone(1<<school) minus the NEG field, the
	// sum of negative MOD_DAMAGE_DONE amounts for the school — so the
	// Go twin folds the live aura pipeline the same way. School 0
	// (NORMAL) is never rewritten after the creation reset, so it
	// reads 0; school >= MAX_SPELL_SCHOOL (7) returns nothing in C++
	// (return 1 with no push), which Go renders as one nil value.
	// Creatures carry no player fields, so their surfaces read 0.
	methods["GetBaseSpellPower"] = func(_ context.Context, args []any) ([]any, error) {
		school, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if school >= 7 {
			return []any{nil}, nil
		}
		if school == 0 {
			return []any{uint32(0)}, nil
		}
		mask := uint32(1) << school
		base := s.spellBaseDamageBonusDone(mask)
		neg := int32(0)
		for _, amt := range s.auraTypeModifiersByMiscMask(spellAuraModDamageDone, mask) {
			if amt < 0 {
				neg += amt
			}
		}
		return []any{uint32(base - neg)}, nil
	}
	// GetSpellBaseDamageBonusDone is Unit::SpellBaseDamageBonusDone
	// (Unit.cpp:7134-7166): the school-gated MOD_DAMAGE_DONE total plus
	// the player-only base-spellpower, of-stat-percent and
	// of-attack-power legs, via spellBaseDamageBonusDone (spells.go).
	// Unlike GetBaseSpellPower above — the
	// PLAYER_FIELD_MOD_DAMAGE_DONE_POS field, which strips negative
	// MOD_DAMAGE_DONE amounts — this keeps them, matching the C++ call
	// the Seal of Righteousness arm makes.
	methods["GetSpellBaseDamageBonusDone"] = func(_ context.Context, args []any) ([]any, error) {
		schoolMask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.spellBaseDamageBonusDone(schoolMask)}, nil
	}
	// CalculateSpellDamage(spellID[, effectIndex[, baseAmount]]) is
	// WorldObject::CalculateSpellDamage (Object.cpp:2271-2274) for an
	// explicit spell: SpellEffectInfo::CalcValue(caster, &baseAmount)
	// (SpellInfo.cpp:402-440) via the calcSpellDamageForBase twin
	// (lua_aura.go). The base defaults to the DBC BasePoints of the
	// effect, the C++ no-pointer overload's shape; an unknown spell
	// reads the given base, else 0. The caster level is this player's
	// level. Backs the demonic empowerment voidwalker leg
	// (spell_warlock.cpp:460-465): the caster prices the voidwalker
	// buff's EFFECT_0, then CountPctFromMaxHealth turns it into the
	// BP0 of the triggered cast.
	methods["CalculateSpellDamage"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{int32(0)}, nil
		}
		targetSpell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		index := 0
		if len(args) > 1 && args[1] != nil {
			v, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			index = int(v)
		}
		if index < 0 {
			return []any{int32(0)}, nil
		}
		baseAmount := int32(0)
		baseGiven := false
		if len(args) > 2 && args[2] != nil {
			v, err := luaInt64Arg(args, 2)
			if err != nil {
				return nil, err
			}
			baseAmount = int32(v)
			baseGiven = true
		}
		if !baseGiven && s.server != nil && s.server.Data != nil {
			if sp, found, err := s.server.Data.Spell(targetSpell); err == nil && found && index < len(sp.Effects) {
				baseAmount = sp.Effects[index].BasePoints
			}
		}
		return []any{calcSpellDamageForBase(s.server, targetSpell, index, baseAmount, uint32(state.Level), s.sessionComboPoints(0), s)}, nil
	}
	methods["IsArmorer"] = luaNoArgs(func() any { return false })
	methods["IsBanker"] = luaNoArgs(func() any { return false })
	methods["IsBattleMaster"] = luaNoArgs(func() any { return false })
	methods["IsGuildMaster"] = luaNoArgs(func() any { return false })
	methods["IsTabardDesigner"] = luaNoArgs(func() any { return false })
	methods["IsGossip"] = luaNoArgs(func() any { return false })
	methods["IsQuestGiver"] = luaNoArgs(func() any { return false })
	methods["IsVendor"] = luaNoArgs(func() any { return false })
	methods["IsTrainer"] = luaNoArgs(func() any { return false })
	methods["IsTaxi"] = luaNoArgs(func() any { return false })
	methods["IsSpiritHealer"] = luaNoArgs(func() any { return false })
	methods["IsSpiritGuide"] = luaNoArgs(func() any { return false })
	methods["IsSpiritService"] = luaNoArgs(func() any { return false })
	methods["IsInnkeeper"] = luaNoArgs(func() any { return false })
	methods["IsAuctioneer"] = luaNoArgs(func() any { return false })
	methods["IsServiceProvider"] = luaNoArgs(func() any { return false })
	methods["IsPvPFlagged"] = luaNoArgs(func() any { return state.PVPFlags&pvpFlagPvP != 0 })
	// IsAttackingPlayer is Unit::isAttackingPlayer (Unit.cpp:5849-5865):
	// the player's own UNIT_STATE_ATTACK_PLAYER (the contested-PvP flag,
	// threat.go SetContestedPvP twin, read without the expiry side
	// effect — the world tick's updateContestedPvP owns expiry, like
	// C++'s UpdateContestedPvP) or any controlled/summon-slot unit's,
	// via the shared downward walk in lua_worldobject_range.go.
	methods["IsAttackingPlayer"] = luaNoArgs(func() any {
		if s.server == nil {
			return s.contestedPvPActiveQuery(time.Now())
		}
		return s.server.creatureIsAttackingPlayer(state.Map, state.InstanceID, state.GUID)
	})
	// SendChatMessageToPlayer is UnitMethods::SendChatMessageToPlayer
	// (UnitMethods.h:2095-2113), shared with the creature surfaces in
	// lua_worldobject_range.go; the sender chat tag is the player's
	// GetChatTag value, like C++ BuildChatPacket's player-sender arm.
	methods["SendChatMessageToPlayer"] = func(_ context.Context, args []any) ([]any, error) {
		return s.server.luaSendChatMessageToPlayer(state.GUID, s.chatTag(), s.player.Name, args)
	}
	methods["GetGender"] = luaNoArgs(func() any {
		if state.DisplayGenderKnown {
			return state.DisplayGender
		}
		return state.Gender
	})
	// GetDisplayId is Unit::GetDisplayId (Unit.h): the UNIT_FIELD_DISPLAYID
	// read. Go computes the same value the update-values builder broadcasts
	// (player_state.go): race male/female display by gender, overridden by
	// the active transform display. Backs the maladaar stolen-soul and
	// kiljaeden sinister-reflection SetDisplayId arms.
	methods["GetDisplayId"] = luaNoArgs(func() any { return playerLuaDisplayID(s, state) })
	// GetNativeDisplayId is Unit::GetNativeDisplayId (Unit.h:1474):
	// the race male/female display, or the SetNativeDisplayId
	// override while set (playerLuaNativeDisplayID, shared with the
	// values builder).
	methods["GetNativeDisplayId"] = luaNoArgs(func() any { return playerLuaNativeDisplayID(s, state) })
	// SetNativeDisplayId is Unit::SetNativeDisplayId (Unit.h:1476):
	// the native field only, session-scoped like the faction/talent
	// overrides; the live display is untouched until DeMorph.
	methods["SetNativeDisplayId"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		state.NativeDisplayIDOverride = id
		state.NativeDisplayIDOverrideSet = true
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	// InitDisplayIds is Player::InitDisplayIds (Player.cpp:21815-21839):
	// the display and native display reset to the race male/female
	// display by gender (ChrRaces.dbc, the same row the values builder
	// reads). Go derives both from the race row, so the reset clears
	// the live transform display and the native override; a shapeshift
	// form display drops until the next shapeshift recalc, like DeMorph.
	methods["InitDisplayIds"] = func(_ context.Context, _ []any) ([]any, error) {
		state.TransformDisplayID = 0
		state.TransformDisplayIDSet = false
		state.DisplayGenderKnown = false
		state.NativeDisplayIDOverride = 0
		state.NativeDisplayIDOverrideSet = false
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	// DeMorph is Unit::DeMorph (Unit.cpp:3321-3323): SetDisplayId
	// of the native display. Go display reads the transform display
	// while set, else the race display, so DeMorph clears the
	// transform or, with a native override, points the transform at
	// it. A shapeshift form display is a transform too, so DeMorph
	// drops it until the next shapeshift recalc — that matches C++:
	// DeMorph sets the native display unconditionally, and the
	// shapeshift-aware restore is RestoreDisplayId (Unit.cpp:10609).
	methods["DeMorph"] = func(_ context.Context, _ []any) ([]any, error) {
		if state.NativeDisplayIDOverrideSet {
			state.TransformDisplayID = state.NativeDisplayIDOverride
			state.TransformDisplayIDSet = true
			s.setPlayerDisplayGender(context.Background(), state, state.NativeDisplayIDOverride)
		} else {
			state.TransformDisplayID = 0
			state.TransformDisplayIDSet = false
			state.DisplayGenderKnown = false
		}
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	// GetCreatureType is Unit::GetCreatureType (Unit.cpp:9124-9149)
	// for players: the shapeshift form's CreatureType while shifted
	// (SpellShapeshiftForm.dbc field 20, >0 only), else the race
	// CreatureType (ChrRaces.dbc field 8); a missing DBC row reads 0.
	methods["GetCreatureType"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server != nil && s.server.Data != nil {
			if shape, found, err := s.server.Data.ShapeshiftForm(uint32(state.ShapeshiftForm)); err == nil && found && shape.CreatureType > 0 {
				return []any{uint32(shape.CreatureType)}, nil
			}
		}
		if s.server != nil && s.server.Data != nil {
			if race, found, err := s.server.Data.Race(uint32(state.Race)); err == nil && found {
				return []any{race.CreatureType}, nil
			}
		}
		return []any{uint32(0)}, nil
	}
	// GetNativeGender is Player::GetNativeGender (Player.h:993): the
	// PLAYER_BYTES_3 gender byte. Go tracks a single gender
	// (characters.gender, the same field GetGender reads); no
	// display-gender transform is modeled, so native == current here.
	// Backs the outhouse bunny SetData arm (go_scripts.cpp:615-641).
	methods["GetNativeGender"] = luaNoArgs(func() any { return state.Gender })
	methods["GetDbcLocale"] = luaNoArgs(func() any { return uint32(0) })
	methods["GetPowerType"] = luaNoArgs(func() any { return playerPowerType(state) })
	methods["GetCoinage"] = luaNoArgs(func() any { return state.Money })
	methods["GetGuildId"] = luaNoArgs(func() any { return state.GuildID })
	// GetCorpse is Player::GetCorpse (PlayerMethods.h:1581-1588): the
	// player's resurrectable corpse object, or nil when the player has
	// none (never died, corpse reclaimed, or a BG/arena death whose corpse
	// Go never persists). The ghost/hasCorpse gate mirrors C++ m_corpse
	// lifetime: a non-bones resurrect despawns the visual but leaves the
	// row behind, so row-presence alone would return a corpse for a live
	// player.
	methods["GetCorpse"] = func(ctx context.Context, _ []any) ([]any, error) {
		if s.player == nil || (s.player.PlayerFlags&playerFlagGhost == 0 && !s.player.hasCorpse) {
			return []any{nil}, nil
		}
		corpse, ok := s.loadCorpseObject(ctx)
		if !ok {
			return []any{nil}, nil
		}
		return []any{s.luaCorpseObject(corpse)}, nil
	}
	// GetTeam/IsAlliance/IsHorde are Player::GetTeamId (Player.h:1759)
	// via effectiveTeamFor, the Go form of Player::TeamForRace
	// (Player.cpp:6619): ChrRaces BaseLanguage 7 = Alliance, 1 = Horde,
	// with a SetFactionForRace override standing in for the race.
	methods["GetTeam"] = luaNoArgs(func() any { return effectiveTeamFor(state) })
	methods["IsAlliance"] = luaNoArgs(func() any { return effectiveTeamFor(state) == 0 })
	methods["IsHorde"] = luaNoArgs(func() any { return effectiveTeamFor(state) == 1 })
	// IsInDisallowedMountForm is Unit::IsInDisallowedMountForm
	// (Unit.cpp:9170-9185) via isInDisallowedMountForm (spells.go): a
	// live form whose SpellShapeshiftForm.dbc flags lack 0x1 rejects,
	// as does a missing form row; the transform-spell carve-out and
	// display-ID arms are unbridged/vacuous per that helper. Backs the
	// flight-form CheckCast port (spell_druid.lua).
	methods["IsInDisallowedMountForm"] = luaNoArgs(func() any { return s.isInDisallowedMountForm() })
	// GetWGDefenderTeam is Battlefield::GetDefenderTeam for Wintergrasp
	// (Battlefield.h:274; BattlefieldWG.cpp:457 reads the persisted
	// WS_BATTLEFIELD_WG_DEFENDER world state, Alliance when unset): 0
	// Alliance / 1 Horde (TeamId, SharedDefines.h:793; WGTeamAlliance /
	// WGTeamHorde, battleground_wg.go:38-39). getOrCreateWGState mirrors
	// the always-registered C++ battlefield (BattlefieldMgr registers WG
	// at startup); a fresh state defaults to Alliance, the unset-world-
	// state value. Backs the WG defender-teleport CheckCast port
	// (spell_wintergrasp.lua).
	methods["GetWGDefenderTeam"] = luaNoArgs(func() any {
		if s.server == nil {
			return uint32(0)
		}
		wg := s.server.getOrCreateWGState()
		wg.mu.Lock()
		defer wg.mu.Unlock()
		return wg.DefenderTeam
	})
	// GetWGVehicleCounts is BattlefieldWG::GetData for the vehicle
	// counters (BattlefieldWG.h:94-97: BATTLEFIELD_WG_DATA_MAX_VEHICLE_A/H
	// and BATTLEFIELD_WG_DATA_VEHICLE_A/H): four return values, current
	// Horde, max Horde, current Alliance, max Alliance. The Go counts
	// live in wgBattlegroundState (battleground_wg.go:327-330); the max
	// counts are maintained by updateVehicleLimits from workshop
	// control, the current counts by the build paths. Backs the
	// demolisher-engineer CanBuild port (zone_wintergrasp.cpp:178-199).
	methods["GetWGVehicleCounts"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil {
			return []any{uint32(0), uint32(0), uint32(0), uint32(0)}, nil
		}
		wg := s.server.getOrCreateWGState()
		wg.mu.Lock()
		defer wg.mu.Unlock()
		return []any{wg.VehiclesHorde, wg.MaxVehiclesHorde, wg.VehiclesAlliance, wg.MaxVehiclesAlliance}, nil
	}
	// SetFactionForRace is Player::SetFactionForRace (Player.cpp:6636):
	// m_team + UNIT_FIELD_FACTIONTEMPLATE from the GIVEN race's
	// ChrRaces row (0 when the row is missing). Go stores the race
	// as a session-lifetime override: effectiveFactionTemplate and
	// effectiveTeamFor read it, and login recomputes from the player's
	// own race (Player.cpp:17517), so it does not persist. The
	// reputation arms and the TextEmote own-team filter read
	// effectiveTeamFor, so they follow the override; other team-gated
	// subsystems that call teamForRace(state.Race) directly (taxi, the
	// rest of chat) keep the race model.
	methods["SetFactionForRace"] = func(_ context.Context, args []any) ([]any, error) {
		race, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		state.FactionRaceOverride = uint8(race)
		state.FactionRaceOverrideSet = true
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	// IsInGuild is Player::GetGuildId() != 0 (PlayerMethods.h:400-404).
	methods["IsInGuild"] = luaNoArgs(func() any { return state.GuildID != 0 })
	// GetGuildRank is Player::GetRank (PlayerMethods.h:1152-1156), the
	// guild member rank the guild code maintains on the player state.
	methods["GetGuildRank"] = luaNoArgs(func() any { return state.GuildRank })
	// GetTotalPlayedTime is Player::GetTotalPlayedTime
	// (PlayerMethods.h:1524-1528), seconds, advanced on save.
	methods["GetTotalPlayedTime"] = luaNoArgs(func() any { return state.TotalPlayedTime })
	// IsAFK/IsDND are Player::isAFK/isDND (PlayerMethods.h:501-516), the
	// PLAYER_FLAGS bits (AFK 0x2, DND 0x4).
	methods["IsAFK"] = luaNoArgs(func() any { return state.PlayerFlags&playerFlagAFK != 0 })
	methods["IsDND"] = luaNoArgs(func() any { return state.PlayerFlags&playerFlagDND != 0 })
	// GetChatTag is Player::GetChatTag (PlayerMethods.h:1328-1332;
	// Player.cpp:1642-1654): the AFK/DND/GM/DEV bits of the chat.go tag
	// helper (DEV set when PLAYER_FLAGS_DEVELOPER is present).
	methods["GetChatTag"] = luaNoArgs(func() any { return s.chatTag() })
	// ToggleAFK/ToggleDND are Player::ToggleAFK/ToggleDND
	// (Player.cpp:1628-1640): the flag flip plus client update via the
	// chat helpers. The battleground-leave half of ToggleAFK is not in
	// the Lua path (same split as setPlayerAFK in chat.go).
	methods["ToggleAFK"] = func(_ context.Context, _ []any) ([]any, error) {
		s.setPlayerAFK(state.PlayerFlags&playerFlagAFK == 0)
		return []any{}, nil
	}
	methods["ToggleDND"] = func(_ context.Context, _ []any) ([]any, error) {
		s.setPlayerDND(state.PlayerFlags&playerFlagDND == 0)
		return []any{}, nil
	}
	// IsAcceptingWhispers/IsGMChat/IsGMVisible/IsTaxiCheater are the
	// Player::isAcceptWhispers/isGMChat/isGMVisible/isTaxiCheater
	// ExtraFlags tests (Player.h:957-967): ACCEPT_WHISPERS 0x4,
	// TAXICHEAT 0x8, GM_CHAT 0x20, GM_INVISIBLE 0x10 (inverted).
	methods["IsAcceptingWhispers"] = luaNoArgs(func() any { return state.ExtraFlags&playerExtraAcceptWhispers != 0 })
	methods["IsGMChat"] = luaNoArgs(func() any { return state.ExtraFlags&playerExtraGMChat != 0 })
	methods["IsGMVisible"] = luaNoArgs(func() any { return state.ExtraFlags&playerExtraGMInvisible == 0 })
	// IsVisible is Unit::IsVisible (Unit.cpp:8651-8654) on the player
	// store: SetGMVisible(false) writes the account security (> 0 for
	// any GM), SetGMVisible(true) SEC_PLAYER — the GMInvisible extra
	// flag is the same state.
	methods["IsVisible"] = luaNoArgs(func() any { return state.ExtraFlags&playerExtraGMInvisible == 0 })
	methods["IsTaxiCheater"] = luaNoArgs(func() any { return state.ExtraFlags&playerExtraTaxiCheat != 0 })
	// extraBool mirrors Eluna CHECKVAL<bool>(L, 2, true): an omitted
	// argument means true, a non-boolean argument is an error.
	extraBool := func(method string, args []any) (bool, error) {
		if len(args) == 0 {
			return true, nil
		}
		on, ok := args[0].(bool)
		if !ok {
			return false, fmt.Errorf("%s requires a boolean", method)
		}
		return on, nil
	}
	// SetSanctuary is UnitMethods::SetSanctuary (UnitMethods.h:1892-1908):
	// the UNIT_BYTE2_FLAG_SANCTUARY (0x08, UnitDefines.h:106) byte flag
	// on UNIT_FIELD_BYTES_2 byte 1 — Go's player PVPFlags byte, which
	// the update-values builder already folds into bytes2 — plus the
	// CombatStopWithPets() arm (UnitMethods.h:1901; CombatStop,
	// includingCast=false, mutualPvP=true, Unit.h:823): attack stop,
	// RemoveAllAttackers, in-combat clear, pet/controlled stop. The
	// creature surface carries the same arm on the motion PVPFlags slot
	// (lua_creature_events.go).
	methods["SetSanctuary"] = func(ctx context.Context, args []any) ([]any, error) {
		apply, err := extraBool("SetSanctuary", args)
		if err != nil {
			return nil, err
		}
		if apply {
			state.PVPFlags |= pvpFlagSanctuary
			// UnitMethods.h:1899-1900: CombatStop() then
			// CombatStopWithPets(), both includingCast=false. The second
			// call's self leg is mostly spent (no victim, no attackers,
			// out of combat); its observable remainder is the second
			// SMSG_CANCEL_COMBAT and the per-minion CombatStop leg, so
			// the twin is one combatStopWithPets plus the extra cancel.
			s.combatStopWithPets(ctx, false)
			s.sendAttackSwingCancelAttack()
		} else {
			state.PVPFlags &^= pvpFlagSanctuary
		}
		s.sendPlayerUpdate()
		return nil, nil
	}
	// ClearInCombat is Unit::ClearInCombat (UnitMethods.h:2521-2524,
	// Unit.h:1052) -> CombatManager::EndAllCombat: the player twin
	// clears the UNIT_FLAG_IN_COMBAT bit and removes the player as a
	// victim from every creature threat list on the map/instance
	// (RemoveMeFromThreatLists). C++ clears no attack state here, so
	// attackTarget is untouched. DELTA: Go's player IsInCombat ORs
	// attackTarget, so while the player is still attacking it keeps
	// reading true after this call; the flag itself is cleared, and
	// a non-attacking flagged player leaves combat. The per-ref
	// both-sides flag update and the Eluna OnPlayerLeaveCombat hook
	// have no twin here. The Eluna OnPlayerLeaveCombat hook fires from
	// markPlayerOutOfCombat above (the flag transition), not from the
	// per-ref teardown.
	methods["ClearInCombat"] = func(ctx context.Context, _ []any) ([]any, error) {
		markPlayerOutOfCombat(ctx, s)
		s.server.removeThreatVictimFromAllLists(state.Map, state.InstanceID, state.GUID)
		s.sendPlayerUpdate()
		return nil, nil
	}
	// SetFFA is UnitMethods::SetFFA (UnitMethods.h:1851-1890, TRINITY
	// leg) for players as Units: the FFA_PVP byte flag on the player
	// PVPFlags byte (folded into bytes2 by the update-values builder;
	// SetByteFlag/RemoveByteFlag, so the player's PvP bit survives)
	// plus the controlled-unit fan-out — whole-byte overwrite on
	// apply, bit-only clear on remove, over the m_Controlled
	// enumeration on every map (fanOutFFAFlagToControlledUnits, the
	// UpdatePvPState FFA arm's twin; the flat owner-graph fan-out
	// this replaces swept pure TempSummons/npcbots, missed a charmed
	// minion's original owner, and never left the current map). The
	// PlayerMethods SetFFA twin is excluded in this fork
	// (PlayerMethods.h:2086, !TRINITY guard).
	methods["SetFFA"] = func(_ context.Context, args []any) ([]any, error) {
		apply, err := extraBool("SetFFA", args)
		if err != nil {
			return nil, err
		}
		if apply {
			state.PVPFlags |= pvpFlagFFA
		} else {
			state.PVPFlags &^= pvpFlagFFA
		}
		s.fanOutFFAFlagToControlledUnits(apply)
		s.sendPlayerUpdate()
		return nil, nil
	}
	// SetPvP is UnitMethods::SetPvP (UnitMethods.h:1466-1474) for players
	// as Units: Unit::SetPvP (Unit.cpp:12254) sets or clears only the
	// PvP byte flag — no pvpEnd timer, no contested-flag change (those
	// belong to Player::UpdatePvP, a separate path) — and fans the state
	// out to controlled units (Player::SetPvP, Player.cpp:22189-22194),
	// which setPvPFlag does.
	methods["SetPvP"] = func(_ context.Context, args []any) ([]any, error) {
		apply, err := extraBool("SetPvP", args)
		if err != nil {
			return nil, err
		}
		s.setPvPFlag(apply)
		s.sendPlayerUpdate()
		return nil, nil
	}
	// GetStat is UnitMethods::GetStat (UnitMethods.h:726-734) for players
	// as Units: Unit::GetStat (Unit.h:858) reads UNIT_FIELD_STAT0+stat,
	// which the update-values builder fills from state.Stats, so this
	// reads the same source. stat >= MAX_STATS (5) reads nil.
	methods["GetStat"] = func(_ context.Context, args []any) ([]any, error) {
		stat, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if stat >= 5 {
			return []any{nil}, nil
		}
		return []any{float64(state.Stats[stat])}, nil
	}
	// GetCreatorGUID is UnitMethods::GetCreatorGUID (UnitMethods.h:633-638)
	// for players as Units: the UNIT_FIELD_CREATEDBY value, 0 = Empty
	// (the C++ player default, Player.cpp:17901).
	methods["GetCreatorGUID"] = luaNoArgs(func() any { return state.CreatedByGUID })
	// SetCreatorGUID is UnitMethods::SetCreatorGUID (UnitMethods.h:1790-1797)
	// for players as Units: writes UNIT_FIELD_CREATEDBY, emitted by the
	// update-values builder on the next update.
	methods["SetCreatorGUID"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		state.CreatedByGUID = guid
		s.sendPlayerUpdate()
		return nil, nil
	}
	// SetAcceptWhispers/SetGMChat/SetTaxiCheat are the Player:: bit
	// flips (Player.h:958/964/966); the GM-chat setter also keeps the
	// session gmChat flag in step, the .gm chat command twin
	// (commands.go). Persistence follows persistExtraFlags.
	methods["SetAcceptWhispers"] = func(_ context.Context, args []any) ([]any, error) {
		on, err := extraBool("SetAcceptWhispers", args)
		if err != nil {
			return nil, err
		}
		if on {
			state.ExtraFlags |= playerExtraAcceptWhispers
		} else {
			state.ExtraFlags &^= playerExtraAcceptWhispers
		}
		s.persistExtraFlags()
		return []any{}, nil
	}
	methods["SetGMChat"] = func(_ context.Context, args []any) ([]any, error) {
		on, err := extraBool("SetGMChat", args)
		if err != nil {
			return nil, err
		}
		s.gmChat = on
		if on {
			state.ExtraFlags |= playerExtraGMChat
		} else {
			state.ExtraFlags &^= playerExtraGMChat
		}
		s.persistExtraFlags()
		return []any{}, nil
	}
	methods["SetTaxiCheat"] = func(_ context.Context, args []any) ([]any, error) {
		on, err := extraBool("SetTaxiCheat", args)
		if err != nil {
			return nil, err
		}
		if on {
			state.ExtraFlags |= playerExtraTaxiCheat
		} else {
			state.ExtraFlags &^= playerExtraTaxiCheat
		}
		s.persistExtraFlags()
		return []any{}, nil
	}
	// SetGameMaster is Player::SetGameMaster (Player.cpp:2439-2498)
	// via the .gm command twin (commands.go): the GM_ON bit plus the
	// PLAYER_FLAGS GM bit, the visibility-detect flip, persist, and
	// the client/visibility refresh, plus the ResetContestedPvP and
	// CombatStopWithPets legs. The faction, phase-anywhere, FFA-byte
	// and pet-faction legs are the documented gm-on gap shared with
	// the command twin.
	methods["SetGameMaster"] = func(ctx context.Context, args []any) ([]any, error) {
		on, err := extraBool("SetGameMaster", args)
		if err != nil {
			return nil, err
		}
		if on {
			state.ExtraFlags |= playerExtraGMOn
			state.PlayerFlags |= playerFlagGM
			// Player::SetGameMaster(true) (Player.cpp:2452-2454):
			// ResetContestedPvP, then CombatStopWithPets().
			s.resetContestedPvP()
			s.combatStopWithPets(ctx, false)
			s.gmVisibilityDetect = s.security
		} else {
			state.ExtraFlags &^= playerExtraGMOn
			state.PlayerFlags &^= playerFlagGM
			s.gmVisibilityDetect = 0
		}
		s.updateWorldReadyGM()
		s.persistExtraFlags()
		s.sendPlayerUpdate()
		s.refreshNearbyObjects(ctx)
		// Player::SetGameMaster (Player.cpp:2496) ends with
		// UpdateObjectVisibility() — the non-forced mark, drained by the
		// next updateActiveCreatures pass; the self re-scan above is only
		// the UpdateVisibilityForPlayer half.
		s.server.updateUnitVisibility(ctx, state.Map, state.InstanceID, s.playerGUID, state.X, state.Y, false)
		return []any{}, nil
	}
	// SetGMVisible is Player::SetGMVisible (Player.cpp:2504-2523) via
	// the .gm visible command twin (commands.go): the invisible-bit
	// flip plus the GM visual aura, with the off arm also clearing
	// accept-whispers and turning GM mode on per C++. Channel
	// invisibility needs no per-channel action: the channel code
	// reads the invisible bit live. The SetGameMaster engine legs
	// above are the same documented gap.
	methods["SetGMVisible"] = func(ctx context.Context, args []any) ([]any, error) {
		on, err := extraBool("SetGMVisible", args)
		if err != nil {
			return nil, err
		}
		if on {
			// Player::SetGMVisible(true) leaves the detect side untouched
			// (Player.cpp:2504-2510); only SetGameMaster writes it.
			state.ExtraFlags &^= playerExtraGMInvisible
			if s.hasAura(gmVisualAura) {
				s.removeAura(gmVisualAura)
			}
		} else {
			state.ExtraFlags |= playerExtraGMInvisible
			state.ExtraFlags &^= playerExtraAcceptWhispers
			state.ExtraFlags |= playerExtraGMOn
			state.PlayerFlags |= playerFlagGM
			s.applyAuraWithDuration(gmVisualAura, 0)
			s.gmVisibilityDetect = s.security
			// Player::SetGMVisible(false) calls SetGameMaster(true)
			// (Player.cpp:2504-2523), which calls ResetContestedPvP()
			// (Player.cpp:2452) unconditionally on the GM-on arm, and
			// whose tail is UpdateObjectVisibility() (:2496) — the
			// non-forced mark, drained by the next updateActiveCreatures
			// pass.
			s.resetContestedPvP()
			s.combatStopWithPets(ctx, false)
			s.server.updateUnitVisibility(ctx, state.Map, state.InstanceID, s.playerGUID, state.X, state.Y, false)
		}
		s.updateWorldReadyGM()
		s.persistExtraFlags()
		s.sendPlayerUpdate()
		s.refreshNearbyObjects(ctx)
		return []any{}, nil
	}
	// HasAtLoginFlag/SetAtLoginFlag are Player::HasAtLoginFlag/
	// SetAtLoginFlag (Player.h:2025-2026): a plain bit test / OR on
	// m_atLoginFlags. The setter persists immediately (UPDATE
	// characters at_login, the characters.go:1376 shape) like the
	// other Lua setters; C++ itself only saves at the next SaveToDB.
	methods["HasAtLoginFlag"] = func(_ context.Context, args []any) ([]any, error) {
		flag, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{state.AtLogin&flag != 0}, nil
	}
	methods["SetAtLoginFlag"] = func(ctx context.Context, args []any) ([]any, error) {
		flag, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		state.AtLogin |= flag
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET at_login = ? WHERE guid = ?", state.AtLogin, s.playerGUID)
		}
		return []any{}, nil
	}
	// HasTitle/SetKnownTitle/UnsetKnownTitle are Player::HasTitle/
	// SetTitle (Player.cpp:24799-24841) behind the CharTitles DBC
	// lookup (PlayerMethods.h:144-149/2052/3295). An unknown title
	// id pushes nil (the C++ lookup miss pushes nothing) and the
	// setters no-op; id 0 counts as unknown even though the Go
	// store reports it found with an empty row. MAX_TITLE_INDEX
	// is 3*64 = 192 (Player.h:410-411): a known title above it
	// reads false, and MaskID 192 (word offset 6, past the six
	// KnownTitles words) reads false rather than the out-of-range
	// field C++ would touch. The already-known add / unknown
	// remove arms return before any broadcast, exactly like C++;
	// on a real bit change sendTitleEarned sends SMSG_TITLE_EARNED
	// and persistTitles writes the row and broadcasts the fields.
	// ChosenTitle is untouched on both arms: C++ SetTitle never
	// moves it (load-time validation resets a stale chosen title).
	titleMask := func(id uint32) (uint32, bool) {
		if id == 0 || s.server == nil || s.server.Data == nil {
			return 0, false
		}
		title, found, err := s.server.Data.CharTitle(id)
		if err != nil || !found {
			return 0, false
		}
		return title.MaskID, true
	}
	methods["HasTitle"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		maskID, ok := titleMask(id)
		if !ok {
			return []any{nil}, nil
		}
		if maskID > 192 {
			return []any{false}, nil
		}
		idx := maskID / 32
		if int(idx) >= len(state.KnownTitles) {
			return []any{false}, nil
		}
		return []any{state.KnownTitles[idx]&(uint32(1)<<(maskID%32)) != 0}, nil
	}
	methods["SetKnownTitle"] = func(ctx context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		maskID, ok := titleMask(id)
		if !ok || maskID > 192 {
			return []any{}, nil
		}
		idx := maskID / 32
		if int(idx) >= len(state.KnownTitles) {
			return []any{}, nil
		}
		bit := uint32(1) << (maskID % 32)
		if state.KnownTitles[idx]&bit != 0 {
			return []any{}, nil
		}
		state.KnownTitles[idx] |= bit
		s.sendTitleEarned(maskID, true)
		if s.server != nil && s.server.CharactersStore != nil {
			s.persistTitles(ctx, s)
		}
		return []any{}, nil
	}
	methods["UnsetKnownTitle"] = func(ctx context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		maskID, ok := titleMask(id)
		if !ok || maskID > 192 {
			return []any{}, nil
		}
		idx := maskID / 32
		if int(idx) >= len(state.KnownTitles) {
			return []any{}, nil
		}
		bit := uint32(1) << (maskID % 32)
		if state.KnownTitles[idx]&bit == 0 {
			return []any{}, nil
		}
		state.KnownTitles[idx] &^= bit
		s.sendTitleEarned(maskID, false)
		if s.server != nil && s.server.CharactersStore != nil {
			s.persistTitles(ctx, s)
		}
		return []any{}, nil
	}
	// GetSpecsCount/GetActiveSpec are Player::GetSpecsCount/
	// GetActiveSpec (Player.h:1459-1461): m_specsCount and
	// m_activeSpec, the dual-spec index pair (0/1), not talent
	// tab ids. Go reads TalentGroupsCount/ActiveTalentGroup, the
	// same fields the characters save/load round-trips.
	methods["GetSpecsCount"] = luaNoArgs(func() any { return state.TalentGroupsCount })
	methods["GetActiveSpec"] = luaNoArgs(func() any { return state.ActiveTalentGroup })
	// GetDifficulty is Player::GetDifficulty (Player.h:1576): the
	// raid difficulty when isRaid (omitted means true, the Eluna
	// CHECKVAL default) else the dungeon difficulty.
	methods["GetDifficulty"] = func(_ context.Context, args []any) ([]any, error) {
		isRaid, err := extraBool("GetDifficulty", args)
		if err != nil {
			return nil, err
		}
		if isRaid {
			return []any{state.RaidDifficulty}, nil
		}
		return []any{state.DungeonDifficulty}, nil
	}
	// GetShieldBlockValue is Player::GetShieldBlockValue
	// (Player.cpp:5426-5430) via the session fold in
	// aura_shieldblock.go: max(0, (flat + str*0.5 - 10) * pct).
	methods["GetShieldBlockValue"] = luaNoArgs(func() any { return s.getShieldBlockValue() })
	// GetHealthBonusFromStamina/GetManaBonusFromIntellect are
	// Player::GetHealthBonusFromStamina/GetManaBonusFromIntellect
	// (StatSystem.cpp:286-303): min(20, stat) + (stat-20)*10 for
	// stamina, *15 for intellect, over the total stats (Stats[2]
	// stamina, Stats[3] intellect, the effectiveMaxHealth precedent).
	methods["GetHealthBonusFromStamina"] = luaNoArgs(func() any {
		if len(state.Stats) <= 2 {
			return float64(0)
		}
		return float64(staminaHealthBonus(state.Stats[2]))
	})
	methods["GetManaBonusFromIntellect"] = luaNoArgs(func() any {
		if len(state.Stats) <= 3 {
			return float64(0)
		}
		intellect := float64(state.Stats[3])
		base := math.Min(20, intellect)
		return base + (intellect-base)*15
	})
	// IsImmuneToDamage is Player::isTotalImmune (Player.cpp:24785):
	// any SPELL_AURA_SCHOOL_IMMUNITY effect whose misc OR covers a
	// school, via the session fold in immunity.go.
	methods["IsImmuneToDamage"] = luaNoArgs(func() any { return s.isTotalImmune() })
	// IsFalling is Player::IsFalling (Player.h:920) via
	// PlayerMethods::IsFalling: the Z < m_lastFallZ test, which hides
	// the non-virtual Unit::IsFalling flag form for Player* callers.
	methods["IsFalling"] = luaNoArgs(func() any { return s.playerIsFalling() })
	// GetFallTime is Player::m_movementInfo.fallTime (Player.cpp:
	// UpdateFallInformationIfNeed, Player.cpp:25704-25708): the
	// client-reported milliseconds since the current fall started,
	// mirrored by the session's lastFallTime (movement.go).
	methods["GetFallTime"] = luaNoArgs(func() any { return s.lastFallTime })
	// CanSpeak is WorldSession::CanSpeak (WorldSession.cpp:723):
	// the mute deadline has passed. Go clears an expired mute
	// lazily in chat.go, so the comparison alone is exact.
	methods["CanSpeak"] = luaNoArgs(func() any { return !(s.muteTime > time.Now().Unix()) })
	// GetDbLocaleIndex is WorldSession::GetSessionDbLocaleIndex:
	// the session locale index from account.locale (0 = enUS).
	methods["GetDbLocaleIndex"] = luaNoArgs(func() any { return s.locale })
	// GetChampioningFaction is Player::GetChampioningFaction
	// (Player.h:2154): the m_ChampioningFaction field, set by a
	// tabard championing aura apply and cleared on remove
	// (SpellAuraEffects.cpp:4599). Go stores no field, so the
	// read scans the live championing auras in fixed spell order
	// (the kill-arm map/difficulty gates in reputation.go do not
	// apply to the field read); with several tabards C++ keeps
	// the last applied, this keeps the first in spell order.
	methods["GetChampioningFaction"] = luaNoArgs(func() any {
		for _, pair := range [][2]uint32{{57819, 1106}, {57820, 1098}, {57821, 1090}, {57822, 1091}} {
			if s.hasAura(pair[0]) {
				return pair[1]
			}
		}
		return uint32(0)
	})
	// GetPhaseMaskForSpawn is Player::GetPhaseMaskForSpawn
	// (Player.cpp:25279-25297): a non-GM reads the current phase
	// mask; a GM reads the first SPELL_AURA_PHASE aura's misc
	// value, else PHASEMASK_NORMAL; the result strips the normal
	// bit, falling back to it. Go has no stored base phase mask,
	// so the non-GM arm uses currentPlayerPhaseMask (phase-aura
	// OR, else 1) and the GM test mirrors it (PLAYER_FLAGS GM or
	// ExtraFlags GMOn).
	methods["GetPhaseMaskForSpawn"] = luaNoArgs(func() any {
		var phase uint32
		if state.PlayerFlags&playerFlagGM != 0 || state.ExtraFlags&playerExtraGMOn != 0 {
			phase = 1
			s.castMu.Lock()
			for _, aura := range s.activeAuras {
				if aura != nil && !aura.Stopped && aura.AuraType == spellAuraPhase {
					phase = uint32(aura.MiscValue)
					break
				}
			}
			s.castMu.Unlock()
		} else {
			phase = s.currentPlayerPhaseMask()
		}
		if stripped := phase &^ 1; stripped != 0 {
			return stripped
		}
		return uint32(1)
	})
	// Get/Set*Value and HasFlag/SetFlag/RemoveFlag are the
	// ObjectMethods.h indexed-value arms over the player slots
	// backed by the session twin; see lua_values.go.
	registerIndexedValueMethods(methods, playerIndexedValueBackend(s, state))
	// IsInGroup is Player::GetGroup() != nullptr; the session group id
	// is the Go group membership (0 = ungrouped).
	methods["IsInGroup"] = luaNoArgs(func() any { return s.groupID != 0 })
	// IsInRaidWith is Unit::IsInRaidWith (Unit.cpp:12155): whether the
	// other unit is in this unit's raid — same raid group for players,
	// owner identity for pets, same-faction creatures, and the
	// TREAT_AS_RAID_UNIT cross arm — via unitIsInRaidWith
	// (creature_explicit_target_faction.go). Backs the Circle of
	// Healing target filter (spell_priest.cpp:296-335).
	methods["IsInRaidWith"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return []any{false}, nil
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return []any{false}, nil
		}
		return []any{s.server.unitIsInRaidWith(s.player.Map, s.player.InstanceID, s.playerGUID, targetGUID)}, nil
	}
	// GetChannelObject is Unit::GetChannelObjectGuid (Unit.h:1359) as a
	// resolved unit object: the caster's live channel object
	// (UNIT_FIELD_CHANNEL_OBJECT), set by SendChannelStart
	// (Spell.cpp:4669-4690) and cleared at channel end (Spell.cpp:4650).
	// The Go twin is the session's activeChannel.ChannelObjectGUID
	// (commands.go builds the same field into update packets). It reads
	// the pre-cast channel at ev7 fire time — the fire site runs before
	// startChannel, exactly like C++ selecting targets before
	// SendChannelStart — so a fresh channeled cast reads nil here. A
	// GUID never crosses Lua (spellTargetList comment, lua_spell.go), so
	// the getter returns the resolved unit object (nil when no live
	// channel object), for targets:Remove. Backs the Mind Sear filter
	// (spell_priest.cpp:898-901).
	methods["GetChannelObject"] = luaNoArgs(func() any {
		s.castMu.Lock()
		channel := s.activeChannel
		s.castMu.Unlock()
		if channel == nil || channel.Stopped || channel.ChannelObjectGUID == 0 {
			return nil
		}
		if s.server == nil {
			return nil
		}
		return s.server.luaUnitObjectForGUID(s.player.Map, s.player.InstanceID, channel.ChannelObjectGUID)
	})
	// GetRestBonus/SetRestBonus are Player::GetRestBonus/SetRestBonus
	// (PlayerMethods.h:1317-1321, 1810-1816); the setter runs through
	// setRestBonus, the same clamp + rest-state update as the XP path.
	methods["GetRestBonus"] = luaNoArgs(func() any { return state.RestBonus })
	// IsRested is Player::IsRested (PlayerMethods.h:633-637):
	// GetRestBonus() > 0.0f over the same stored bonus.
	methods["IsRested"] = luaNoArgs(func() any { return state.RestBonus > 0 })
	// GetDrunkValue/SetDrunkValue are Player::GetDrunkValue/
	// SetDrunkValue (PlayerMethods.h:1002-1006, 1692-1699;
	// Player.h:1809; Player.cpp:999-1037): the PLAYER_BYTES_3
	// inebriation byte, Go's DrunkenState. The setter clamps at 100
	// and broadcasts via sendPlayerUpdate, the .modify drunk twin;
	// the fake-inebriate aura max, the CrossedInebriationThreshold
	// packet, and the sobering-timer reset have no Go model.
	methods["GetDrunkValue"] = luaNoArgs(func() any { return state.DrunkenState })
	methods["SetDrunkValue"] = func(_ context.Context, args []any) ([]any, error) {
		value, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		level := uint8(value)
		if level > 100 {
			level = 100
		}
		state.DrunkenState = uint16(level)
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	methods["SetRestBonus"] = func(ctx context.Context, args []any) ([]any, error) {
		bonus, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.setRestBonus(state, bonus, nextLevelXPFor(s.server, ctx, state.Level))
		return []any{}, nil
	}
	// GetXPRestBonus is Player::GetXPRestBonus (Player.cpp:9584-9595):
	// the rested bonus for xp, capped at xp, consumed from the bonus.
	methods["GetXPRestBonus"] = func(ctx context.Context, args []any) ([]any, error) {
		xp, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		rested := uint32(state.RestBonus)
		if rested > xp {
			rested = xp
		}
		s.setRestBonus(state, state.RestBonus-float32(rested), nextLevelXPFor(s.server, ctx, state.Level))
		return []any{rested}, nil
	}
	// SetSheath is Player::SetSheath (Player.cpp:9655-9682) via the
	// shared opcode helper: virtual-item slots from the equipped weapons,
	// then the sheath byte; states at or past MAX_SHEATH_STATE are
	// dropped silently, matching the Eluna guard (PlayerMethods.h:1680).
	methods["SetSheath"] = func(ctx context.Context, args []any) ([]any, error) {
		sheathed, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if sheathed >= maxSheathState {
			return []any{}, nil
		}
		s.applySheathState(ctx, sheathed)
		return []any{}, nil
	}
	// StartTaxi is PlayerMethods::StartTaxi (PlayerMethods.h): the path-id
	// overload of Player::ActivateTaxiPathTo, flying a DBC or
	// AddTaxiPath-registered path without the flightmaster interact or
	// taximask gates of the packet handler.
	methods["StartTaxi"] = func(ctx context.Context, args []any) ([]any, error) {
		pathID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.startTaxiByPathID(ctx, pathID)
		return []any{}, nil
	}
	// Say/Yell/Whisper/TextEmote are PlayerMethods (PlayerMethods.h:
	// 3064-3128): Player::Say/Yell/Whisper/TextEmote (Player.cpp:
	// 20975-21072) over the session's broadcastChat fan-out — the same
	// range + emote two-side gates the client chat path uses — with the
	// OnPlayerChat hook fired first (cancel drops, rewrite wins, per
	// firePlayerChatHook). Whisper forces LANG_UNIVERSAL unless
	// LANG_ADDON and announces the target's AFK/DND reply; a non-GM
	// sender who does not accept whispers auto-enables it on the first
	// whisper to a non-GM (Player.cpp:21045-21049, the client-typed twin
	// at chat.go:536-542). An offline receiver drops silently instead of
	// tripping the C++ ASSERT. The SendUnit* twins are the UnitMethods
	// registrations Eluna puts on the Player metatable too
	// (LuaFunctions.cpp:1356-1357): unit->Say/Yell/Whisper/TextEmote
	// dispatch to the Player overrides, so they bind the same arms —
	// SendUnitWhisper's bossWhisper and SendUnitEmote's receiver and
	// bossEmote are accepted and ignored, matching the Player
	// overrides, which ignore them.
	playerSay := func(chatType uint8) scripting.ObjectMethod {
		return func(ctx context.Context, args []any) ([]any, error) {
			if s.server == nil {
				return []any{}, nil
			}
			message, err := luaStringArg(args, 0)
			if err != nil {
				return nil, err
			}
			language, err := luaUint32Arg(args, 1)
			if err != nil {
				return nil, err
			}
			cancelled, rewritten := s.firePlayerChatHook(ctx, uint32(chatType), language, message, "")
			if cancelled {
				return []any{}, nil
			}
			s.server.broadcastChat(s, nil, chatType, language, rewritten, "", 0)
			return []any{}, nil
		}
	}
	methods["Say"] = playerSay(chatSay)
	methods["SendUnitSay"] = playerSay(chatSay)
	methods["Yell"] = playerSay(chatYell)
	methods["SendUnitYell"] = playerSay(chatYell)
	playerEmote := func(ctx context.Context, args []any) ([]any, error) {
		if s.server == nil {
			return []any{}, nil
		}
		message, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		cancelled, rewritten := s.firePlayerChatHook(ctx, uint32(chatEmote), languageUniversal, message, "")
		if cancelled {
			return []any{}, nil
		}
		s.server.broadcastChat(s, nil, chatEmote, languageUniversal, rewritten, "", 0)
		return []any{}, nil
	}
	methods["TextEmote"] = playerEmote
	methods["SendUnitEmote"] = playerEmote
	playerWhisper := func(ctx context.Context, args []any) ([]any, error) {
		if s.server == nil {
			return []any{}, nil
		}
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
		receiver := s.server.findSessionByGUID(receiverGUID)
		if receiver == nil || receiver.player == nil {
			return []any{}, nil
		}
		if language != languageAddon {
			language = languageUniversal
		}
		cancelled, rewritten := s.firePlayerChatHook(ctx, uint32(chatWhisper), language, message, receiver.player.Name)
		if cancelled {
			return []any{}, nil
		}
		s.server.broadcastChat(s, receiver, chatWhisper, language, rewritten, "", 0)
		if language != languageAddon {
			// Player::Whisper (Player.cpp:21045-21049): a non-GM sender
			// who does not accept whispers auto-enables it on the first
			// whisper to a non-GM, with the LANG_COMMAND_WHISPERON
			// sysmessage. Addon messages skip this (Player.cpp:21038).
			if s.player != nil && !s.acceptsWhispers() && !chatGMMode(s) && !chatGMMode(receiver) {
				s.player.ExtraFlags |= playerExtraAcceptWhispers
				s.persistExtraFlags()
				s.sendSysMessage("Whisper accepting on.") // LANG_COMMAND_WHISPERON
			}
			s.announceChatAutoReply(receiver)
		}
		return []any{}, nil
	}
	// WhisperText is Unit::Whisper(uint32 textId, Player* target,
	// bool isBossWhisper) (Unit.cpp:14103-14119) — the explicit
	// Unit:: arm C++ scripts reach past the Player::Whisper(textId)
	// override with (zone_zuldrak.cpp:1023 player->Unit::Whisper):
	// resolves the broadcast_text row by ID and sends a
	// CHAT_MSG_MONSTER_WHISPER (0x0F) or CHAT_MSG_RAID_BOSS_WHISPER
	// (0x2A) packet from this unit to the target player's session
	// only, LANG_UNIVERSAL, text localized by the target's locale
	// and the sender's gender (BroadcastText::GetText). A missing
	// row logs and drops; an offline receiver drops silently (the
	// C++ null-target arm). Unlike playerWhisper above, the
	// bossWhisper flag is honored: the Unit overload sends 0x2A.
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
		bossWhisper := false
		if len(args) > 2 {
			if boss, ok := args[2].(bool); ok {
				bossWhisper = boss
			}
		}
		if s.server == nil || s.player == nil {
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
		if bossWhisper {
			chatType = 0x2A
		}
		gender := s.player.Gender
		if s.player.DisplayGenderKnown {
			gender = s.player.DisplayGender
		}
		text := s.server.broadcastTextGetText(ctx, textID, row, receiver.locale, gender)
		packet := protocol.BuildMonsterChatMessageTo(chatType, languageUniversal, s.player.GUID, s.player.Name, receiverGUID, "", false, text)
		return nil, receiver.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packet, true)
	}
	// Talk/YellText/EmoteText are the Player::Say/Yell/TextEmote
	// (uint32 textId) overloads (Player.cpp:20985-21019) via
	// Unit::Talk(textId) (Unit.cpp:14074-14087): resolve the
	// broadcast_text row by ID and send it as CHAT_MSG_SAY (0x01) /
	// CHAT_MSG_YELL (0x06) / CHAT_MSG_EMOTE (0x0A) through the
	// PlayerDistWorker leg (unitTalkFanout: listen range plus both
	// combat reaches, the speaker included at distance 0), with the
	// row's LanguageID (BroadcastTextBuilder, ChatTextBuilder.cpp:
	// 25-29) and per-recipient BroadcastText::GetText(locale,
	// GetGender()) text. The creature twin is SayText/YellText/
	// EmoteText on the creature surfaces; player:Say takes a raw
	// string, so the brewfest barker bunny aura (43259-43262) speaks
	// through this bridge. Unlike the string TextEmote (which passes
	// ownTeamOnly through SendMessageToSetInRange), the textId
	// overloads go through Unit::Talk, which has no team filter —
	// all players in range hear them. The optional target argument
	// rides the packet as the receiver GUID (plus receiver name for
	// a non-player, non-pet target); these are non-monster chat
	// types, so BuildChatPacket writes no receiver name for them
	// (Chat.cpp:203-265 default arm) and only the GUID rides. A
	// missing row logs and drops (lookupBroadcastText). No chat hook
	// fires: scripted Talk is not player-typed chat.
	playerTalkText := func(chatType uint8, listenRange func() float64) scripting.ObjectMethod {
		return func(ctx context.Context, args []any) ([]any, error) {
			textID, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			if s.server == nil || s.player == nil {
				return []any{}, nil
			}
			row, ok := s.server.lookupBroadcastText(ctx, textID)
			if !ok {
				return []any{}, nil
			}
			var targetGUID uint64
			if len(args) > 1 {
				targetGUID = luaObjectGUID(args[1])
			}
			gender := s.player.Gender
			if s.player.DisplayGenderKnown {
				gender = s.player.DisplayGender
			}
			opcode := uint16(protocol.OpcodeSMSG_MESSAGECHAT)
			senderName := ""
			if s.gmMessage {
				opcode = uint16(protocol.OpcodeSMSG_GM_MESSAGECHAT)
				senderName = s.player.Name
			}
			s.server.unitTalkFanout(opcode, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s.currentPlayerPhaseMask(), listenRange(), float64(s.player.CombatReach), func(locale uint8) []byte {
				return protocol.BuildChatMessageWithOptions(chatType, row.language, s.player.GUID, targetGUID, s.server.broadcastTextGetText(ctx, textID, row, locale, gender), "", s.gmMessage, senderName, s.chatTag())
			})
			return []any{}, nil
		}
	}
	methods["Talk"] = playerTalkText(chatSay, func() float64 { return s.server.Config.ChatListenRangeSay })
	methods["YellText"] = playerTalkText(chatYell, func() float64 { return s.server.Config.ChatListenRangeYell })
	methods["EmoteText"] = playerTalkText(chatEmote, func() float64 { return s.server.Config.ChatListenRangeTextEmote })
	methods["Whisper"] = playerWhisper
	methods["SendUnitWhisper"] = playerWhisper
	methods["GetMaxHealth"] = luaNoArgs(func() any { return state.MaxHealth })
	// GetCreateMana is Unit::GetCreateMana (Unit.h:1353: UNIT_FIELD_BASE_MANA):
	// the energizeCreateMana twin (spells.go) — the player's base mana, else
	// max mana, else 100. Backs the empowered-fire HandleProc mana leg.
	methods["GetCreateMana"] = luaNoArgs(func() any { return energizeCreateMana(s) })
	// IsBaseRuneSlotsOnCooldown(runeType) is Player::IsBaseRuneSlotsOnCooldown
	// (Player.cpp:25021): true only when no base slot of the given rune type
	// (0 blood, 1 unholy, 2 frost, 3 death — runes.go) is ready, i.e. every
	// base slot of that type still has cooldown left. Backs the blade-barrier
	// CheckProc gate.
	methods["IsBaseRuneSlotsOnCooldown"] = func(_ context.Context, args []any) ([]any, error) {
		runeType, err := luaInt64Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if runeType < 0 || runeType > 3 {
			return nil, fmt.Errorf("IsBaseRuneSlotsOnCooldown requires a rune type 0-3, got %d", runeType)
		}
		if s.runes == nil {
			return []any{false}, nil
		}
		nowMs := time.Now().UnixMilli()
		for i := 0; i < maxRunes; i++ {
			if s.runes.base[i] == uint8(runeType) && s.runes.runeCooldownRemainingMs(i, nowMs) == 0 {
				return []any{false}, nil
			}
		}
		return []any{true}, nil
	}
	// GetSpellPowerCost(spellID) is SpellInfo::CalcPowerCost
	// (SpellInfo.cpp:3154-3242) for this player, the
	// calculateSpellPowerCost twin (spells.go): base + percentage
	// cost, the flat/pct school modifiers, the Shiv arm, the
	// SPELLMOD_COST fold, clamped at zero; the school comes from
	// the spell record, matching the C++ call sites that pass the
	// damage/heal info's school mask (the event spell's own
	// school). An unknown spell reads 0, the
	// GetSpellEffectCalcValue convention, so a port that casts
	// only on a nonzero cost never fires a bogus 0-cost energize.
	// Backs the burnout / master of elements / illumination /
	// thrill of the hunt HandleProc mana legs.
	methods["GetSpellPowerCost"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{uint32(0)}, nil
		}
		spellID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.server == nil || s.server.Data == nil {
			return []any{uint32(0)}, nil
		}
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found {
			return []any{uint32(0)}, nil
		}
		return []any{s.calculateSpellPowerCost(spell)}, nil
	}
	methods["GetHealth"] = luaNoArgs(func() any { return state.Health })
	// GetArmor is Unit::GetArmor (Unit.h:860: GetResistance(SPELL_SCHOOL_NORMAL)):
	// the Player::UpdateArmor result (player_state.go), the same value the
	// damage fold reads for player targets (combat.go). Backs the faction
	// champions melee UpdateThreat armor leg.
	methods["GetArmor"] = luaNoArgs(func() any { return state.Armor })
	// GetResistance is Unit::GetResistance(SpellSchools) (Unit.h:863:
	// UNIT_FIELD_RESISTANCES+school): the Player::UpdateResistances
	// result (player_state.go:2503), the same store the update-fields
	// broadcast reads. School is the SharedDefines.h enum (0 NORMAL,
	// 1 HOLY, 2 FIRE, 3 NATURE, 4 FROST, 5 SHADOW, 6 ARCANE). Backs
	// the sapphiron SpellHitTarget frost-resistance leg.
	methods["GetResistance"] = func(_ context.Context, args []any) ([]any, error) {
		school, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if school > 6 {
			return nil, fmt.Errorf("GetResistance requires a spell school 0-6, got %d", school)
		}
		if school == 0 {
			// UNIT_FIELD_RESISTANCES+0 is armor (GetArmor,
			// Unit.h:860); state.Resistances[0] is never seeded.
			return []any{state.Armor}, nil
		}
		return []any{state.Resistances[school]}, nil
	}
	methods["GetHealthPct"] = luaNoArgs(func() any {
		if state.MaxHealth == 0 {
			return float32(0)
		}
		return float32(state.Health) * 100 / float32(state.MaxHealth)
	})
	// HealthBelowPct/HealthAbovePct/CountPctFromCurHealth/
	// CountPctFromMaxHealth read the live player state, not the
	// construction-time Fields snapshot the generic fallback reads,
	// so a stored player object stays correct after damage/heals.
	for name, fn := range unitHealthPctMethods(func() (uint32, uint32) { return state.Health, state.MaxHealth }) {
		methods[name] = fn
	}
	methods["GetPower"] = func(_ context.Context, args []any) ([]any, error) {
		power, err := playerPowerIndex(args, state.Class)
		if err != nil {
			return nil, err
		}
		return []any{state.Powers[power]}, nil
	}
	methods["GetMaxPower"] = func(_ context.Context, args []any) ([]any, error) {
		power, err := playerPowerIndex(args, state.Class)
		if err != nil {
			return nil, err
		}
		return []any{state.MaxPowers[power]}, nil
	}
	methods["GetPowerPct"] = func(_ context.Context, args []any) ([]any, error) {
		power, err := playerPowerIndex(args, state.Class)
		if err != nil {
			return nil, err
		}
		if state.MaxPowers[power] == 0 {
			return []any{float32(0)}, nil
		}
		return []any{float32(state.Powers[power]) * 100 / float32(state.MaxPowers[power])}, nil
	}
	// GetTotalAttackPowerValue([attackType]) is Unit::GetTotalAttackPowerValue
	// (Unit.cpp:9507-9521) via totalAttackPowerValue (player_state.go):
	// RANGED_ATTACK (2) reads the ranged fields; every other type,
	// OFF_ATTACK (1) included, takes the C++ else branch to the melee
	// fields.
	methods["GetTotalAttackPowerValue"] = func(_ context.Context, args []any) ([]any, error) {
		attackType, err := luaOptionalUint32Arg(args, 0, 0)
		if err != nil {
			return nil, err
		}
		if attackType > 2 {
			return nil, fmt.Errorf("attack type %d is invalid", attackType)
		}
		return []any{s.totalAttackPowerValue(attackType == 2)}, nil
	}
	// GetMinDamage / GetMaxDamage / GetMinOffhandDamage /
	// GetMaxOffhandDamage are Unit::GetFloatValue(UNIT_FIELD_MINDAMAGE /
	// MAXDAMAGE / MINOFFHANDDAMAGE / MAXOFFHANDDAMAGE) (player_state.go
	// fields 70-73): the live weapon damage bounds the weapon-damage
	// legs read (player_state.go recomputes them from equipped weapons
	// on every gear/stat change). Backs the Deep Wounds average-weapon-
	// damage leg (spell_warrior.cpp:353-357), which reads the actor's
	// off-hand pair on OFF_ATTACK and the main-hand pair otherwise.
	methods["GetMinDamage"] = luaNoArgs(func() any { return state.MinDamage })
	methods["GetMaxDamage"] = luaNoArgs(func() any { return state.MaxDamage })
	methods["GetMinOffhandDamage"] = luaNoArgs(func() any { return state.MinOffhandDamage })
	methods["GetMaxOffhandDamage"] = luaNoArgs(func() any { return state.MaxOffhandDamage })
	// GetShieldBlockValue is Player::GetShieldBlockValue
	// (Player.cpp:5426-5430) via getShieldBlockValue
	// (aura_shieldblock.go): gear/enchant block value plus the
	// strength/20 fold and the aura-69/122 legs. Backs the Damage
	// Shield proc leg (spell_warrior.cpp:246-253), which takes a
	// percentage of the blocked amount.
	methods["GetShieldBlockValue"] = luaNoArgs(func() any { return s.getShieldBlockValue() })
	methods["GetGMRank"] = luaNoArgs(func() any { return s.security })
	methods["IsGM"] = luaNoArgs(func() any { return s.security > 0 })
	methods["IsInCombat"] = luaNoArgs(func() any { return s.attackTarget != 0 || state.UnitFlags&unitFlagInCombat != 0 })
	// CanTameExoticPets is Player::CanTameExoticPets (Player.h:1826):
	// game-master state or an active SPELL_AURA_ALLOW_TAME_PET_TYPE
	// aura. Twin of the session helper in spells.go, for the tame-beast
	// IsTameable(exotic) call (spell_hunter.cpp:1446).
	methods["CanTameExoticPets"] = luaNoArgs(func() any { return s.canTameExoticPets() })
	methods["IsAlive"] = luaNoArgs(func() any { return state.Health > 0 })
	// IsGuardian is Unit::IsGuardian (Unit.h:838 — the UNIT_MASK_GUARDIAN
	// bit of m_unitTypeMask): players never carry the bit (Player never
	// sets m_unitTypeMask; Unit ctor default UNIT_MASK_NONE), so this
	// always reads false — the twin of the creature surface's motion
	// flag, for aura arms that gate on the target being a guardian.
	methods["IsGuardian"] = luaNoArgs(func() any { return false })
	// GetGameObject is Unit::GetGameObject(spellId) (Unit.cpp:5199): the
	// owned gameobject summoned by that spell, or nil. Backs the
	// demonic-circle arms (spell_warlock.cpp:360-363, 403-407).
	methods["GetGameObject"] = func(lctx context.Context, args []any) ([]any, error) {
		spellID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		guid := s.server.gameObjectByOwnerSpell(s.playerGUID, spellID)
		if guid == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.serverLuaGameObject(lctx, guid)}, nil
	}
	// RemoveGameObject is Unit::RemoveGameObject(spellid, del)
	// (Unit.cpp:5263): despawns every listed gameobject of that spell
	// id; del=false unregisters only. Backs the demonic-circle remove
	// arm (spell_warlock.cpp:350-352).
	methods["RemoveGameObject"] = func(_ context.Context, args []any) ([]any, error) {
		spellID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		del := true
		if len(args) > 1 {
			if b, ok := args[1].(bool); ok {
				del = b
			}
		}
		s.server.removeGameObjectsByOwnerSpellDel(s.playerGUID, spellID, del)
		return nil, nil
	}
	// RemoveAllGameObjects is Unit::RemoveAllGameObjects
	// (Unit.cpp:5287): every listed gameobject is deleted.
	methods["RemoveAllGameObjects"] = func(_ context.Context, _ []any) ([]any, error) {
		s.server.removeAllGameObjectsByOwner(s.playerGUID)
		return nil, nil
	}
	// GetGameObjectByGUID is ObjectAccessor::GetGameObject (ObjectAccessor.h)
	// by packed GUID, the lookup the sapphiron icebolt remove arm needs
	// (boss_sapphiron.cpp:559-561): unlike GetGameObject above it is not
	// keyed on an owner spell, so it resolves runtime-spawned objects the
	// player summoned (serverLuaGameObject reads the dynamic registries
	// first, then the DB-saved rows). Nil when no such object is live.
	methods["GetGameObjectByGUID"] = func(lctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, err
		}
		if s.server == nil {
			return []any{nil}, nil
		}
		return []any{s.server.serverLuaGameObject(lctx, guid)}, nil
	}
	// ApplySpellImmune is Unit::ApplySpellImmune (Unit.cpp:8268) on the
	// player surface, the twin of the creature bridge: with apply=true
	// inserts (type, spellId) into m_spellImmune[op], with apply=false
	// removes the (type, spellId) rows. Ops (SharedDefines.h:1426): 0
	// EFFECT, 1 STATE, 2 SCHOOL, 3 DAMAGE, 4 DISPEL, 5 MECHANIC, 6 ID.
	// The rows live on the session (addPlayerSpellImmuneRow) and are
	// consulted by the player-target immunity chain in immunity.go at
	// their C++ positions. Backs the sapphiron icebolt apply/remove arms
	// (boss_sapphiron.cpp:551-552, 560-561: IMMUNITY_DAMAGE 3,
	// SPELL_SCHOOL_MASK_FROST 16).
	methods["ApplySpellImmune"] = func(_ context.Context, args []any) ([]any, error) {
		spellID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		op, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if op > 6 {
			return nil, fmt.Errorf("ApplySpellImmune supports ops 0-6, got %d", op)
		}
		immType, err := luaUint32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		apply := false
		if len(args) >= 4 {
			if b, ok := args[3].(bool); ok {
				apply = b
			}
		}
		if apply {
			s.addPlayerSpellImmuneRow(op, immType, spellID)
		} else {
			s.removePlayerSpellImmuneRows(op, immType, spellID)
		}
		return nil, nil
	}
	methods["IsDead"] = luaNoArgs(func() any { return state.Health == 0 })
	// IsDying is UnitMethods::IsDying (UnitMethods.h:316-324): Unit::isDying
	// (Unit.h:1141) reads m_deathState == JUST_DIED. For players that state
	// spans death until spirit release (Player::setDeathState, Player.cpp:
	// 1385-1423, promotes only at :4779 on release): Go's just-died window
	// is Health == 0 with the ghost flag clear — buildPlayerRepop (death.go)
	// sets the ghost flag and Health 1 on release, and killPlayer zeroes
	// Health at death (the Spirit of Redemption completion zeroes it when the
	// deferred JUST_DIED cascade lands, matching its C++ timing).
	methods["IsDying"] = luaNoArgs(func() any { return state.Health == 0 && state.PlayerFlags&playerFlagGhost == 0 })
	// IsInBack(target[, arc]) is WorldObject::isInBack(target, arc) =
	// !HasInArc(2*pi - arc, target) (Object.cpp:1417-1420) on the player
	// surface, twin of the creature bridge (lua_creature_events.go). Eluna's
	// arc defaults to pi. The target is a Lua object with X/Y/GUID fields
	// (e.g. the creature) or raw x, y numbers. Called on the victim object
	// it ports victim-perspective gates exactly: victim:IsInBack(creature)
	// == C++ victim->isInBack(me); the creature-surface form
	// creature:IsInBack(victim) is the reverse (victim behind the creature).
	methods["IsInBack"] = func(_ context.Context, args []any) ([]any, error) {
		var tx, ty float32
		var targetGUID uint64
		if len(args) == 0 {
			return nil, fmt.Errorf("target is required")
		}
		if obj, ok := args[0].(*scripting.Object); ok && obj != nil {
			fx, found := objectFloat32Field(obj, "X")
			if !found {
				return nil, fmt.Errorf("target is required")
			}
			fy, found := objectFloat32Field(obj, "Y")
			if !found {
				return nil, fmt.Errorf("target is required")
			}
			tx, ty = fx, fy
			targetGUID, _ = objectUint64Field(obj, "GUID")
		} else if len(args) >= 2 {
			x, err := luaFloat32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			y, err := luaFloat32Arg(args, 1)
			if err != nil {
				return nil, err
			}
			tx, ty = x, y
		} else {
			return nil, fmt.Errorf("target is required")
		}
		if targetGUID != 0 && targetGUID == state.GUID {
			return []any{false}, nil // self is always in the frontal arc, never behind it
		}
		arc := math.Pi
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
		return []any{!hasInArc(state.Orientation, state.X, state.Y, tx, ty, 2*math.Pi-arc)}, nil
	}
	// IsInFront(target[, arc]) is WorldObject::isInFront(target, arc) =
	// HasInArc(arc, target) (Object.cpp:1412-1415) on the player surface,
	// twin of the creature bridge (lua_objects.go) and the IsInBack method
	// above. Eluna's arc defaults to pi. Self is always in front
	// (Position.cpp:120). Backs the OnCheckCast front gates (holy shock,
	// penance, death coil), where the caster is the session player.
	methods["IsInFront"] = func(_ context.Context, args []any) ([]any, error) {
		var tx, ty float32
		var targetGUID uint64
		if len(args) == 0 {
			return nil, fmt.Errorf("target is required")
		}
		if obj, ok := args[0].(*scripting.Object); ok && obj != nil {
			fx, found := objectFloat32Field(obj, "X")
			if !found {
				return nil, fmt.Errorf("target is required")
			}
			fy, found := objectFloat32Field(obj, "Y")
			if !found {
				return nil, fmt.Errorf("target is required")
			}
			tx, ty = fx, fy
			targetGUID, _ = objectUint64Field(obj, "GUID")
		} else if len(args) >= 2 {
			x, err := luaFloat32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			y, err := luaFloat32Arg(args, 1)
			if err != nil {
				return nil, err
			}
			tx, ty = x, y
		} else {
			return nil, fmt.Errorf("target is required")
		}
		if targetGUID != 0 && targetGUID == state.GUID {
			return []any{true}, nil // Position::HasInArc: always have self in arc (Position.cpp:120)
		}
		arc := math.Pi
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
		return []any{hasInArc(state.Orientation, state.X, state.Y, tx, ty, arc)}, nil
	}
	// IsTargetableForAttack is Unit::isTargetableForAttack (Unit.h:1077,
	// Unit.cpp) for players: alive, no NON_ATTACKABLE (0x2) / NOT_SELECTABLE
	// (0x02000000) unit flags, not a GM (IsGameMaster =
	// PLAYER_EXTRA_GM_ON only, Player.h:959), not in flight
	// (UNIT_STATE_UNATTACKABLE == UNIT_STATE_IN_FLIGHT, Unit.h:249;
	// session.inFlight is the twin), and when checkFakeDeath (C++
	// default true) no feign-death (UNIT_STATE_DIED; Go's
	// unitFlag2FeignDeath twin). Ghosts are not alive (IsAlive =
	// deathState==ALIVE). Zuljin's claw-rage chain calls it on
	// player targets, where the alive-only fallback missed feigning hunters.
	methods["IsTargetableForAttack"] = func(_ context.Context, args []any) ([]any, error) {
		checkFakeDeath := true
		if len(args) > 0 {
			if b, ok := args[0].(bool); ok {
				checkFakeDeath = b
			}
		}
		if state.Health == 0 || s.isDeadOrGhost() {
			return []any{false}, nil
		}
		if state.UnitFlags&(unitFlagNonAttackable|unitFlagNotSelectable) != 0 {
			return []any{false}, nil
		}
		if sessionIsGameMasterOn(s) {
			return []any{false}, nil
		}
		if s.inFlight {
			return []any{false}, nil
		}
		if checkFakeDeath && state.UnitFlags2&unitFlag2FeignDeath != 0 {
			return []any{false}, nil
		}
		return []any{true}, nil
	}
	// IsFlying is Unit::IsFlying (Unit.h:1644): HasMovementFlag(FLYING |
	// DISABLE_GRAVITY) on the player's movement info. Go's twin is the
	// session's last client movement packet (lastMovementInfoSnapshot),
	// sanitized like C++ WorldSession validation (flying kept only with
	// a fly aura or GM security), so legitimate flyers keep the flag. A
	// player with no movement packet yet reads false, matching C++'s
	// zero-flag default. Taxi passengers read pre-boarding flags: Go
	// simulates taxi server-side with no spline model, so no in-flight
	// packet ever lands. Backs the air-force tripwire flying skip
	// (npcs_special.cpp:174).
	methods["IsFlying"] = luaNoArgs(func() any {
		if mi, ok := s.lastMovementInfoSnapshot(); ok {
			return mi.Flags&(movementFlying|movementDisableGravity) != 0
		}
		return false
	})
	// IsInFlight is Player::IsInFlight (Player.h): the motion master is
	// running FLIGHT_MOTION_TYPE, i.e. the player is on a taxi flight.
	// Go's twin is the live TaxiPath flag (achievements.go,
	// battleground_wg.go): a non-empty taxi path means the player is
	// mid-flight. Deliberately NOT IsFlying: taxi passengers read
	// pre-boarding movement flags (see IsFlying above), so IsFlying is
	// false mid-flight. Backs the World item_scripts only-for-flight
	// gate (item_scripts.cpp:73).
	methods["IsInFlight"] = luaNoArgs(func() any { return state.TaxiPath != "" })
	// IsHostileTo(target) is WorldObject::IsHostileTo (Object.cpp:2842-2845)
	// from the player side, via playerHostileToUnit: the target's faction
	// template id resolves from a creature object (its motion's faction) or
	// a player object (its effective faction template); a raw GUID resolves
	// the same way. A creature the player owns (pet/minion) reads not
	// hostile, matching the same-charmer-or-owner friendly arm.
	methods["IsHostileTo"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 || s.server == nil {
			return []any{false}, nil
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 || targetGUID == s.playerGUID {
			return []any{false}, nil
		}
		if tm := s.server.findCreatureMotion(state.Map, state.InstanceID, targetGUID); tm != nil {
			if creatureSameOwner(tm, s.playerGUID, nil, s) {
				return []any{false}, nil
			}
			return []any{!s.server.playerFriendlyToTarget(s, targetGUID) && s.server.playerHostileToUnit(s, tm.Faction)}, nil
		}
		if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
			// Player target: the both-controlled arms (duel/group/FFA,
			// Object.cpp:2744-2762) decide ahead of the template tail;
			// a forced rank against the target faction decides first.
			if s.server.Data != nil {
				if tpl, found, err := s.server.Data.FactionTemplate(ts.effectiveFactionTemplate(ts.player.Race)); err == nil && found {
					if rank, forced := s.forcedReactionRank(tpl.Faction); forced {
						return []any{rank <= 1}, nil
					}
				}
			}
			return []any{!s.playerReactionAlly(ts)}, nil
		}
		return []any{false}, nil
	}
	// IsInRaidWith(target) is Unit::IsInRaidWith (Unit.cpp:12155) from
	// the player side, via unitIsInRaidWith: self passes, a player
	// target compares the live group with no raid-flag check, a creature
	// target passes on TREAT_AS_RAID_UNIT. Backs the Circle of Healing
	// ev7 RaidCheck (spell_priest.cpp:310).
	methods["IsInRaidWith"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 || s.server == nil {
			return []any{false}, nil
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return []any{false}, nil
		}
		return []any{s.server.unitIsInRaidWith(state.Map, state.InstanceID, s.playerGUID, targetGUID)}, nil
	}
	// GetChannelObjectGuid is Unit::GetChannelObjectGuid (Unit.h:1359):
	// UNIT_FIELD_CHANNEL_OBJECT — the live channel's object GUID, nil
	// when no channel is running. Go reads the session's activeChannel
	// (the SendChannelStart twin, spells.go startChannel), cleared at
	// channel end (finishChannel/interrupt), matching C++
	// SendChannelUpdate(0) (Spell.cpp:4641-4651). The player-path ev7
	// fire site runs before startChannel (spells.go:13814 vs :14436),
	// so at filter time this reads the previous channel — empty after
	// a clean end, exactly like C++, where SelectSpellTargets (:3410)
	// precedes handle_immediate/SendChannelStart (:3493/:3585). Backs
	// the Mind Sear ev7 filter (spell_priest.cpp:889-915).
	methods["GetChannelObjectGuid"] = luaNoArgs(func() any {
		s.castMu.Lock()
		channel := s.activeChannel
		s.castMu.Unlock()
		if channel == nil || channel.Stopped || channel.ChannelObjectGUID == 0 {
			return nil
		}
		return channel.ChannelObjectGUID
	})
	methods["IsFullHealth"] = luaNoArgs(func() any { return state.MaxHealth > 0 && state.Health >= state.MaxHealth })
	methods["IsMounted"] = luaNoArgs(func() any { return s.isPlayerMounted() })
	methods["GetMountId"] = luaNoArgs(func() any { return state.MountDisplayID })
	methods["GetPetGUID"] = luaNoArgs(func() any { return state.PetGUID })
	// GetPet is Player::GetPet (Player.h): the player's pet from the
	// pet slot (state.PetGUID), resolved to its live creature object,
	// else nil. Unlike GetGuardianPet below it carries no IsGuardian
	// filter. Backs the aspect-of-the-beast OnRemove port
	// (spell_hunter.cpp:103-109).
	methods["GetPet"] = luaNoArgs(func() any {
		if state.PetGUID == 0 || s.server == nil {
			return nil
		}
		motion := s.server.findCreatureMotion(state.Map, state.InstanceID, state.PetGUID)
		if motion == nil {
			return nil
		}
		return s.server.luaMotionCreature(motion)
	})
	// GetCharmerGUID is Unit::GetCharmerGUID (Unit.h:1158):
	// UNIT_FIELD_CHARMEDBY, the playerState.CharmerGUID slot the
	// player-target charm twin (spells.go applyPlayerCharm) stamps.
	methods["GetCharmerGUID"] = luaNoArgs(func() any { return state.CharmerGUID })
	// GetCharmGUID is Unit::GetCharmedGUID (Unit.h:1161): the
	// UNIT_FIELD_CHARM slot (a charmed player is invisible to the
	// creature scan), falling back to the shared instance scan for a
	// motion charmed by this player.
	methods["GetCharmGUID"] = luaNoArgs(func() any {
		if state.CharmedGUID != 0 {
			return state.CharmedGUID
		}
		return s.server.unitCharmedGUID(state.Map, state.InstanceID, state.GUID)
	})
	// StopCastingCharm is Player::StopCastingCharm (Player.cpp:20940-20973),
	// via the session helper (spells.go): ghoul removal, puppet despawn,
	// vehicle exit, charm-aura removal, force-uncharm fallback.
	methods["StopCastingCharm"] = func(ctx context.Context, _ []any) ([]any, error) {
		if s == nil || s.player == nil || s.server == nil {
			return nil, nil
		}
		s.stopCastingCharm(ctx)
		return nil, nil
	}
	// StopCastingBindSight is Player::StopCastingBindSight (Player.cpp:24605-24616):
	// the BIND_SIGHT / MOD_POSSESS / MOD_POSSESS_PET auras cast by this player
	// leave the current viewpoint target. The session twin already exists
	// (stopCastingBindSight, spells.go:36170); this only exposes it to Lua.
	methods["StopCastingBindSight"] = func(_ context.Context, _ []any) ([]any, error) {
		s.stopCastingBindSight()
		return nil, nil
	}
	// GetCritterGUID is Unit::GetCritterGUID (Unit.h:1156):
	// UNIT_FIELD_CRITTER, the vanity-pet mirror on the player state.
	methods["GetCritterGUID"] = luaNoArgs(func() any { return state.CritterGUID })
	// SetCritterGUID is Unit::SetCritterGUID (UnitMethods.h:1908):
	// the UNIT_FIELD_CRITTER write; the values builder mirrors the
	// state field, so a player update propagates it.
	methods["SetCritterGUID"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		state.CritterGUID = guid
		s.sendPlayerUpdate()
		return nil, nil
	}
	// GetMinionGUID is Unit::GetMinionGUID (Unit.h:1151):
	// UNIT_FIELD_SUMMON. Go's player values builder writes the pet
	// GUID into that field, so this reads the pet slot. DELTA: a
	// guardian summoned before the pet sits earlier in C++'s
	// SUMMON list, where Go's single-slot model reads the pet.
	methods["GetMinionGUID"] = luaNoArgs(func() any { return state.PetGUID })
	// GetOwnerGUID is Unit::GetOwnerGUID (Unit.h:1147): the
	// UNIT_FIELD_SUMMONEDBY read, here the session-only
	// SummonedByGUID (the SetOwnerGUID write target); 0 is the
	// C++ default for a player never assigned an owner.
	methods["GetOwnerGUID"] = luaNoArgs(func() any { return state.SummonedByGUID })
	// SetOwnerGUID is Unit::SetOwnerGUID (UnitMethods.h:1449,
	// Unit.cpp:5971) via setPlayerOwnerGUID: equal-value early
	// return, sendPlayerUpdate propagation, and the UF_FLAG_OWNER
	// notify to a new owner player with this player at client.
	methods["SetOwnerGUID"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		s.setPlayerOwnerGUID(guid)
		return nil, nil
	}
	// SetPetGUID is Unit::SetPetGUID (UnitMethods.h:1806): the
	// m_SummonSlot[PET] write, which Go models as the player PetGUID
	// (the values builder mirrors it into UNIT_FIELD_SUMMON).
	// LuaFunctions.cpp:331 registers SetMinionGUID to this same
	// C++ function, so both keys share this closure. No pet
	// object is created or dismissed here, matching the C++ slot
	// write; the creature leg lives on the motion PetGUID slot
	// (lua_objects.go / lua_creature_events.go).
	setPetGUID := func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		state.PetGUID = guid
		s.sendPlayerUpdate()
		return nil, nil
	}
	methods["SetPetGUID"] = setPetGUID
	methods["SetMinionGUID"] = setPetGUID
	// HasSpellCooldown is PlayerMethods.h:217 (TRINITY arm): the
	// SpellHistory::HasCooldown twin in death.go — the per-spell entry,
	// then the DBC-category arm. The previous body compared the
	// seconds-based End against UnixMilli and so read false for every
	// live cooldown.
	methods["HasSpellCooldown"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.spellHasCooldown(spell)}, nil
	}
	// AddSpellCooldown is SpellHistory::AddCooldown
	// (SpellHistory.cpp:395-407): records a per-spell cooldown of
	// durationMs milliseconds, overwriting any live entry for the
	// spell (replaceSpellCooldownEntry's single-entry map semantics).
	// The cheat-death absorb leg writes the 1-minute 31231 cooldown
	// here because the 31231 cast itself carries no DBC cooldown.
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
		if s.player == nil || durationMs <= 0 {
			return nil, nil
		}
		s.replaceSpellCooldownEntry(spellCooldown{Spell: spell, End: time.Now().UnixMilli() + durationMs})
		return nil, nil
	}
	// GetUnitCriticalChanceAgainst is Unit::GetUnitCriticalChanceAgainst
	// (Unit.cpp:2901-2905): the attacker's crit-done chance against the
	// target unit, in percent. attackType is the WeaponAttackType
	// (0 base, 1 offhand, 2 ranged). The done arm is the stored
	// PLAYER_*_CRIT_PERCENTAGE field per attack type; the taken arms come
	// from critTakenBP; resilience reduces the done+flats base for player
	// victims directly and for creature victims through the owner's rating
	// (Unit::ApplyResilience, Unit.cpp:12342-12350 — a player attacker
	// always applies it, Player.h:1628). An unresolvable target reads 0.
	methods["GetUnitCriticalChanceAgainst"] = func(ctx context.Context, args []any) ([]any, error) {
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
		if targetGUID == 0 || s.server == nil || s.player == nil {
			return []any{float64(0)}, nil
		}
		ranged := attackType == uint32(protocol.RangedAttack)
		attType := protocol.WeaponAttackType(attackType)
		critBonusBP := s.storedCritBonusBP(attType)
		flatBP, weaponBP, isPlayerVictim, victimLevel, victimSess := s.server.critTakenBP(s.player.GUID, targetGUID, s.player.Map, s.player.InstanceID, ranged)
		critReductionBP := int32(0)
		resilCR := CombatRatingCritTakenMelee
		if ranged {
			resilCR = CombatRatingCritTakenRanged
		}
		if isPlayerVictim && victimSess != nil {
			resilBaseBP := int32(500) + critBonusBP + flatBP
			victimSess.applyResilienceToMeleeCritChance(true, resilCR, &resilBaseBP)
			critReductionBP = int32(500) + critBonusBP + flatBP - resilBaseBP
		} else if !isPlayerVictim {
			if vm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, targetGUID); vm != nil && s.server.creatureVictimTakesResilience(vm) {
				if ownerSess := s.server.ownerPlayerSessionOfMotion(vm); ownerSess != nil {
					resilBaseBP := int32(500) + critBonusBP + flatBP
					ownerSess.applyResilienceToMeleeCritChance(true, resilCR, &resilBaseBP)
					critReductionBP = int32(500) + critBonusBP + flatBP - resilBaseBP
				}
			}
		}
		var victimDefenseSkill uint32
		if isPlayerVictim && victimSess != nil {
			victimDefenseSkill = victimSess.defenseSkillValue(true)
		} else if !isPlayerVictim {
			// GetCreatureDefense (Creature.cpp:3716) bot-victim arm
			// of GetDefenseSkillValue (Unit.cpp:2650-2651).
			if vm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, targetGUID); vm != nil {
				victimDefenseSkill = s.server.creatureDefense(vm)
			}
		}
		targetControlled := isPlayerVictim
		if !targetControlled {
			if vm := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, targetGUID); vm != nil {
				targetControlled = creatureIsPlayerControlled(vm)
			}
		}
		bp := meleeCritChanceAgainstBP(s.player.Level, victimLevel, isPlayerVictim, critBonusBP, flatBP, weaponBP, critReductionBP, 0, victimDefenseSkill, s.weaponSkillValue(ctx, attType, targetControlled))
		return []any{float64(bp) / 100}, nil
	}
	// cooldownUpdate mirrors Eluna CHECKVAL<bool>(L, 3, true): an omitted
	// update argument means true, a non-boolean argument is an error.
	cooldownUpdate := func(method string, args []any) (bool, error) {
		if len(args) < 2 {
			return true, nil
		}
		update, ok := args[1].(bool)
		if !ok {
			return false, fmt.Errorf("%s requires a boolean update flag", method)
		}
		return update, nil
	}
	// GetSpellCooldownDelay is PlayerMethods.h:842 (TRINITY arm):
	// SpellHistory::GetRemainingCooldown in milliseconds, 0 for an
	// unknown spell (GetSpellInfo nil). The DBC-miss category is 0, so
	// the category arm stays silent without a DBC; a live spell entry
	// still answers, and entries only exist for DBC-known spells (the
	// DB load drops unknown rows), so the arms agree.
	methods["GetSpellCooldownDelay"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		var category uint32
		if s.server != nil && s.server.Data != nil {
			if spellInfo, found, spellErr := s.server.Data.Spell(spell); spellErr == nil && found {
				category = spellInfo.Category
			}
		}
		return []any{s.playerCooldownRemainingMs(spell, category)}, nil
	}
	// ResetSpellCooldown is PlayerMethods.h:3501 (TRINITY arm):
	// SpellHistory::ResetCooldown, silent when the spell holds no entry.
	methods["ResetSpellCooldown"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		update, err := cooldownUpdate("ResetSpellCooldown", args)
		if err != nil {
			return nil, err
		}
		s.resetPlayerCooldown(spell, update)
		return []any{}, nil
	}
	// ResetTypeCooldowns is PlayerMethods.h:3519 (TRINITY arm):
	// SpellHistory::ResetCooldowns over the predicate "spell's DBC
	// category == category", silent when nothing matches.
	methods["ResetTypeCooldowns"] = func(_ context.Context, args []any) ([]any, error) {
		category, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		update, err := cooldownUpdate("ResetTypeCooldowns", args)
		if err != nil {
			return nil, err
		}
		s.resetPlayerCooldownsByCategory(category, update)
		return []any{}, nil
	}
	// ResetAllCooldowns is PlayerMethods.h:3544 (TRINITY arm):
	// SpellHistory::ResetAllCooldowns — clears spell and category
	// cooldowns, touches neither school lockouts nor global cooldowns.
	// The Go list carries category ends on its entries, so clearing the
	// list clears both, matching clearPlayerCooldowns.
	methods["ResetAllCooldowns"] = func(_ context.Context, _ []any) ([]any, error) {
		s.clearPlayerCooldowns()
		return []any{}, nil
	}
	// IsInWater is Unit::IsInWater (Unit.cpp:3276-3279): the liquid
	// status IN_WATER|UNDER_WATER over all liquid types, not the client
	// swim flag — a wading player is in water without swimming, and a
	// swimming-flagged player over vmap-only water is not by the grid
	// leg. Same grid-leg limitation as IsUnderWater below.
	methods["IsInWater"] = luaNoArgs(func() any {
		if s == nil || s.player == nil || s.server == nil {
			return false
		}
		return s.server.mapIsInWater(s.player.Map, s.player.X, s.player.Y, s.player.Z)
	})
	// IsInAccessiblePlaceFor is Unit::IsInAccessiblePlaceFor
	// (UnitMethods.h:104, Unit.cpp:3268), the player-receiver twin
	// of the handler binding: receiver in water ? target CanSwim :
	// (target CanWalk || target CanFly), over the player coords like
	// IsInWater above. The target resolves through
	// accessiblePlaceTarget (CHECKOBJ<Creature> twin: a player,
	// bare-number, or unresolvable target errors, and a missing arg
	// errors). No player SetWaterWalk twin rides along: see the
	// detail file — the player leg is parked, not stubbed.
	methods["IsInAccessiblePlaceFor"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("IsInAccessiblePlaceFor requires a Creature target")
		}
		if s == nil || s.player == nil || s.server == nil {
			return []any{false}, nil
		}
		swim, walk, fly, err := s.server.accessiblePlaceTarget(args[0], s.player.Map, s.player.InstanceID)
		if err != nil {
			return nil, err
		}
		if s.server.mapIsInWater(s.player.Map, s.player.X, s.player.Y, s.player.Z) {
			return []any{swim}, nil
		}
		return []any{walk || fly}, nil
	}
	// SetWaterWalk is Unit::SetWaterWalk (UnitMethods.h:1822):
	// Unit::SetWaterWalking (Unit.cpp:13755) as overridden for
	// players by Player::SetWaterWalking (Player.cpp:26891) — the
	// SMSG_MOVE_WATER_WALK / SMSG_MOVE_LAND_WALK packet to self
	// plus the MSG_MOVE_WATER_WALK broadcast to the set, the exact
	// pair the water-walk aura legs already send. The C++ flag
	// lives on the unit's movement flags; Go keeps a session-only
	// WaterWalking slot on playerState (login recomputes from
	// auras only) and the sanitizeMovementFlags gate honors it,
	// so client movement packets carrying the flag survive while
	// the slot stands. No-op on unchanged, per the C++ early-out.
	// The slot is the single C++ flag: the aura legs route through
	// it (apply sets, remove clears — spells.go), so the no-op gate
	// reads live flag state. DELTA: a script false does not clear
	// the flag in the sanitize gate while a water-walk aura stands
	// (the aura leg re-asserts on its own packets).
	methods["SetWaterWalk"] = func(_ context.Context, args []any) ([]any, error) {
		enable := !(len(args) >= 1 && args[0] == false)
		if s == nil || s.player == nil {
			return nil, nil
		}
		if state.WaterWalking == enable {
			return nil, nil
		}
		state.WaterWalking = enable
		if enable {
			s.sendForcedMovement(uint16(protocol.OpcodeSMSG_MOVE_WATER_WALK))
			s.broadcastLoginMovementState(protocol.OpcodeMSG_MOVE_WATER_WALK, 0x10000000)
		} else {
			s.sendForcedMovement(uint16(protocol.OpcodeSMSG_MOVE_LAND_WALK))
			s.broadcastLoginMovementState(protocol.OpcodeMSG_MOVE_WATER_WALK, 0)
		}
		return nil, nil
	}
	// SetHover is Unit::SetHover (Unit.cpp:13779-13803) as overridden for
	// players by Player::SetHover (Player.cpp:26874-26891): the shared
	// hover-height Z fold (playerHoverHeightFold above), then
	// SMSG_MOVE_SET_HOVER / SMSG_MOVE_UNSET_HOVER
	// to self plus the MSG_MOVE_HOVER broadcast to the set — the exact pair
	// the hover-aura legs already send (spells.go). Players carry
	// UNIT_FIELD_HOVERHEIGHT 1.0 (Player.cpp:546, 17459; Go hard-codes the
	// same 1 in the update values), so the fold raises/drops Z by 1. The
	// animation-tier fold stays out: Player::SetHover never calls
	// SetAnimationTier (unlike Creature::SetHover, Creature.cpp:3111-3118).
	// Eluna exposes SetHover on Creature only (LuaFunctions.cpp:792,
	// CreatureMethods.h:1131); like the creature EnterVehicle arm, this is
	// a Go-surface bridge on the C++ Player method. The slot is the single
	// C++ flag: the aura legs route through it (apply sets and folds,
	// remove clears and folds — spells.go), so the no-op gate reads live
	// flag state. DELTA: C++ strips script-set hover from client movement
	// packets without an aura (WorldSession.cpp:967-968), Go honors the
	// slot instead, the WaterWalking exception's precedent.
	methods["SetHover"] = func(_ context.Context, args []any) ([]any, error) {
		// Eluna's creature SetHover defaults enable to true
		// (CreatureMethods.h:1133); the player twin keeps the
		// default and the lua_toboolean coercion.
		enable := !(len(args) >= 1 && args[0] == false)
		if s == nil || s.player == nil {
			return nil, nil
		}
		if state.Hovering == enable {
			return nil, nil
		}
		state.Hovering = enable
		s.playerHoverHeightFold(enable)
		if enable {
			s.sendForcedMovement(uint16(protocol.OpcodeSMSG_MOVE_SET_HOVER))
			s.broadcastLoginMovementState(protocol.OpcodeMSG_MOVE_HOVER, 0x40000000)
		} else {
			s.sendForcedMovement(uint16(protocol.OpcodeSMSG_MOVE_UNSET_HOVER))
			s.broadcastLoginMovementState(protocol.OpcodeMSG_MOVE_HOVER, 0)
		}
		return nil, nil
	}
	// SetStunned is Unit::SetControlled(apply, UNIT_STATE_STUNNED)
	// (UnitMethods.h:1920-1925, commented out in Eluna but exposed on
	// both creature surfaces) on a player receiver, through the
	// dispatch (unit_control.go): CastStop, UNIT_FLAG_STUNNED, target
	// clear/restore, the counted SMSG_FORCE_MOVE_ROOT/UNROOT, and the
	// MOD_STUN aura re-check on clear. Defaults to true like the
	// SetConfused/SetFeared twins.
	methods["SetStunned"] = func(_ context.Context, args []any) ([]any, error) {
		apply := true
		if len(args) >= 1 && args[0] != nil {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetStunned requires a boolean")
			}
			apply = b
		}
		s.setControlledPlayer(apply, unitStateStunned)
		return nil, nil
	}
	// SetConfused is Unit::SetConfused (UnitMethods.h, Unit.cpp:11734)
	// on a player receiver, through the SetControlled dispatch
	// (unit_control.go): CastStop, the stun gate, the attack-stop,
	// the UNIT_FLAG_CONFUSED + confused-generator leg and the
	// control/target leg (setPlayerConfusedFearedLeg).
	methods["SetConfused"] = func(_ context.Context, args []any) ([]any, error) {
		apply := true
		if len(args) >= 1 && args[0] != nil {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetConfused requires a boolean")
			}
			apply = b
		}
		s.setControlledPlayer(apply, unitStateConfused)
		return nil, nil
	}
	// SetFeared is Unit::SetFeared (UnitMethods.h, Unit.cpp:11700)
	// on a player receiver, through the SetControlled dispatch
	// (unit_control.go): CastStop, the stun/confuse gates, the
	// attack-stop, the UNIT_FLAG_FLEEING + flee-spline leg (fear-aura
	// caster else getAttackerForHelper, untimed with a fear aura else
	// the 7000ms timed leg) and the control/target leg
	// (setPlayerConfusedFearedLeg). The non-player MoveTargetedHome
	// clear leg does not apply to players.
	methods["SetFeared"] = func(_ context.Context, args []any) ([]any, error) {
		apply := true
		if len(args) >= 1 && args[0] != nil {
			b, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("SetFeared requires a boolean")
			}
			apply = b
		}
		s.setControlledPlayer(apply, unitStateFleeing)
		return nil, nil
	}
	// AddThreat is Unit::AddThreat (UnitMethods.h:2934, TRINITY arm):
	// unit->GetThreatManager().AddThreat(victim, threat, spell,
	// true, true) — the victim may be a player/creature object
	// or a raw GUID, a nil/unknown victim no-ops, and fewer
	// than 2 args no-op, mirroring the session-creature arm.
	// A player can never hold threat refs: ThreatManager::
	// CanHaveThreatList (ThreatManager.cpp:156-160) returns false
	// for non-creatures ("only creatures can have threat list"),
	// so AddThreat takes the !CanHaveThreatList leg
	// (ThreatManager.cpp:328-339) — no refs, only CombatManager::
	// SetInCombatWith(target). The old code lazily created a
	// NewThreatManager(nil) whose motionCanHaveThreatList(nil)
	// historical default is true, so it recorded phantom refs
	// C++ never creates while the combat-state leg was missing.
	// The Eluna spell argument's NO_THREAT / NO_INITIAL_AGGRO
	// gates are not carried, same as the handler twin.
	methods["AddThreat"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, nil
		}
		victimGUID := luaObjectGUID(args[0])
		if victimGUID == 0 {
			return nil, nil
		}
		// Parsed for arg validation (a non-numeric amount errors,
		// as before); the amount itself is discarded — a player
		// owner never records threat (see header).
		if _, err := luaFloat32Arg(args, 1); err != nil {
			return nil, err
		}
		if s == nil || s.player == nil {
			return nil, nil
		}
		markPlayerInCombat(ctx, s, victimGUID)
		return nil, nil
	}
	// IsUnderWater is LuaUnit::IsUnderWater (LuaFunctions.cpp:352) via
	// Unit::IsUnderWater (Unit.cpp:3281-3284): the unit's cached liquid
	// status over MAP_ALL_LIQUIDS, under water in lava or slime as well
	// as water and ocean. The Map::IsUnderWater twin (Map.cpp:2919-2922,
	// water and ocean only) is a different function and is not used here.
	// The client swimming flag alone cannot answer it — swimming covers
	// wading — so this reads the server liquid model; a missing tile or
	// a vmap-only water volume reads false, the grid-leg limitation.
	methods["IsUnderWater"] = luaNoArgs(func() any {
		if s == nil || s.player == nil || s.server == nil {
			return false
		}
		return s.server.mapUnitIsUnderWater(s.player.Map, s.player.X, s.player.Y, s.player.Z)
	})
	methods["IsMoving"] = luaNoArgs(func() any { return s.isMoving })
	// IsStopped is Unit::IsStopped (Unit.h:1557): !HasUnitState(
	// UNIT_STATE_MOVING). conditions.go maps s.isMoving to that
	// UNIT_STATE_MOVE bit, so this is its negation.
	methods["IsStopped"] = luaNoArgs(func() any { return !s.isMoving })
	// CanFly is Player::CanFly (Player.h:2172): HasMovementFlag(
	// MOVEMENTFLAG_CAN_FLY) on the player's movement info — the same
	// lastMovementInfo snapshot IsFlying reads above. The old
	// MountDisplayID proxy read true for any ground mount and false
	// for druid flight form / a fly aura with no mount display.
	methods["CanFly"] = luaNoArgs(func() any {
		if mi, ok := s.lastMovementInfoSnapshot(); ok {
			return mi.Flags&movementCanFly != 0
		}
		return false
	})
	// CanParry/CanBlock are Unit::CanParry/CanBlock (Player.h:1819-1821):
	// the m_canParry/m_canBlock flags Go tracks on playerState and
	// already reads for the melee-outcome arms.
	methods["CanParry"] = luaNoArgs(func() any { return state.CanParry })
	methods["CanBlock"] = luaNoArgs(func() any { return state.CanBlock })
	// CanTitanGrip is Player::CanTitanGrip (Player.h:1823): the
	// m_canTitanGrip flag, set by the SPELL_EFFECT_TITAN_GRIP arm
	// (SpellEffects.cpp:5408) and cleared on talent reset
	// (Player.cpp:3887). Go keeps no such flag; the talent spell
	// (46917) known-check is the in-tree proxy the equip arms use.
	methods["CanTitanGrip"] = luaNoArgs(func() any { return playerHasSpell(state, 46917) })
	// CanShareQuest is Player::CanShareQuest (PlayerMethods.h:235-242;
	// Player.cpp:16145) via the quest_details.go helper: sharable flag
	// plus an active status row plus the pool-active arm, which answers
	// QUEST_PARTY_MSG_CANT_BE_SHARED_TODAY to the sharer when the pooled
	// quest is not currently active.
	methods["CanShareQuest"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.server == nil {
			return []any{false}, nil
		}
		return []any{s.canShareQuest(ctx, entry)}, nil
	}
	// CanUninviteFromGroup is Player::CanUninviteFromGroup
	// (PlayerMethods.h:263-269; Player.cpp:24420): the Eluna binding
	// passes no member, so the leader-target arm is vacuous. Non-LFG
	// groups need leader-or-assistant standing and no live
	// battleground; LFG groups read false — the kick-vote/kicks-left
	// legs have no Go model.
	methods["CanUninviteFromGroup"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.groupID == 0 || s.server == nil {
			return []any{false}, nil
		}
		g := s.server.findGroupByID(s.groupID)
		if g == nil || g.IsLFG {
			return []any{false}, nil
		}
		if !g.isLeaderOrAssistant(s.playerGUID) {
			return []any{false}, nil
		}
		id, _ := s.luaBattlegroundID()
		return []any{id == 0}, nil
	}
	// CanUseItem is Player::CanUseItem (PlayerMethods.h:194-210): an
	// Item object takes the Item* arm (dead gate with the
	// not_loading=true default, bound-to-another-owner denial, then
	// the template arms), an entry takes the template arm (level gate
	// plus the same template arms, no dead gate). Both delegate to
	// canUseItemResult, the handleUseItem twin, so the AX1/AX2
	// skill-max side effects and the OnCanUseItem hook fire as in C++.
	methods["CanUseItem"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		var entry uint32
		isObject := false
		if obj, ok := args[0].(*scripting.Object); ok && obj != nil {
			isObject = true
			entryValue, ok := objectUint32Field(obj, "Entry")
			if !ok {
				return []any{false}, nil
			}
			entry = entryValue
			if guid, ok := objectUint64Field(obj, "GUID"); ok && guid != 0 && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				var ownerGUID int64
				high := uint64(0x4000) << 48
				if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT owner_guid FROM item_instance WHERE guid = ? OR guid = ? LIMIT 1", guid, guid|high).Scan(&ownerGUID); err == nil && ownerGUID > 0 && uint64(ownerGUID) != s.playerGUID {
					return []any{false}, nil
				}
			}
		} else {
			value, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			entry = value
		}
		if isObject && state.Health == 0 {
			return []any{false}, nil
		}
		data, err := s.loadItemQueryData(ctx, entry)
		if err != nil || data.Entry == 0 {
			return []any{false}, nil
		}
		if uint32(state.Level) < data.RequiredLevel {
			return []any{false}, nil
		}
		var spellIDs [5]int64
		for i := range spellIDs {
			spellIDs[i] = int64(data.Spells[i].ID)
		}
		result := s.canUseItemResult(ctx, entry, data.Class, data.SubClass, data.Flags2, int64(data.AllowableClass), int64(data.AllowableRace), data.RequiredSkill, data.RequiredSkillRank, data.RequiredSpell, data.HolidayID, data.Quality, data.RequiredReputationFaction, data.RequiredReputationRank, spellIDs)
		return []any{result == equipErrOk}, nil
	}
	methods["HasSpell"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		for _, known := range state.Spells {
			if known.ID == spell && known.Active && !known.Disabled {
				return []any{true}, nil
			}
		}
		return []any{false}, nil
	}
	methods["HasDiscoveredAllSpells"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{hasDiscoveredAllSpells(state, spell)}, nil
	}
	// HasDiscoveredAnySpell is HasDiscoveredAnySpell
	// (SkillDiscovery.cpp:210-222), the first-time gate of the
	// Northrend Inscription Research leg (spell_generic.cpp:2826).
	methods["HasDiscoveredAnySpell"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{hasDiscoveredAnySpell(state, spell)}, nil
	}
	// GetExplicitDiscoverySpell is GetExplicitDiscoverySpell
	// (SkillDiscovery.cpp:158-193), the weighted roll over the
	// reqSpell's undiscovered entries (skill_discovery.go).
	methods["GetExplicitDiscoverySpell"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.getExplicitDiscoverySpell(spell)}, nil
	}
	methods["HasSkill"] = func(_ context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		for _, known := range state.Skills {
			if uint32(known.Skill) == skill {
				return []any{true}, nil
			}
		}
		return []any{false}, nil
	}
	// GetSkillValue is Player::GetSkillValue (Player.cpp:6240): the stored
	// value plus the temp and permanent bonuses, clamped at 0, and 0 when
	// the skill is absent. playerSkillTotalValue carries the fold: the
	// stored Bonus plus the live talent (98) aura bonus is the permanent
	// term, the live temp (30) aura bonus the temporary term.
	methods["GetSkillValue"] = func(_ context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{uint32(s.playerSkillTotalValue(skill))}, nil
	}
	findPlayerSkill := func(skill uint32) int {
		if skill == 0 {
			return -1
		}
		for index, known := range state.Skills {
			if uint32(known.Skill) == skill {
				return index
			}
		}
		return -1
	}
	skillPermBonus := func(skill uint32) int32 {
		perm := int32(0)
		if index := findPlayerSkill(skill); index >= 0 {
			perm = int32(int16(state.Skills[index].Bonus))
		}
		_, talent := s.skillAuraBonus(skill)
		return perm + talent
	}
	skillTempBonus := func(skill uint32) int32 {
		temp, _ := s.skillAuraBonus(skill)
		return temp
	}
	persistPlayerSkill := func(ctx context.Context, sk playerSkill) {
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return
		}
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, ?, ?)", state.GUID, sk.Skill, sk.Value, sk.Max)
	}
	removePlayerSkillRow := func(ctx context.Context, skill uint32) {
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return
		}
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_skills WHERE guid = ? AND skill = ?", state.GUID, skill)
	}
	advancePlayerSkill := func(ctx context.Context, index int, step uint32) {
		known := &state.Skills[index]
		if known.Max == 0 || known.Value == 0 || known.Value >= known.Max {
			return
		}
		oldVal := known.Value
		if newVal := uint32(known.Value) + step; newVal > uint32(known.Max) {
			known.Value = known.Max
		} else {
			known.Value = uint16(newVal)
		}
		persistPlayerSkill(ctx, *known)
		// Player::UpdateSkill (Player.cpp:5770): a gain flips enchantments
		// whose RequiredSkillRank the new value reaches, after the value
		// lands (up-only — UpdateSkill never lowers a value).
		if s.updateSkillEnchantments(ctx, known.Skill, oldVal, known.Value) {
			s.syncEquipmentCache(ctx)
		}
		s.setAchievementCriteria(criteriaTypeReachSkillLevel, uint32(known.Skill), s.baseSkillValue(uint32(known.Skill)))
	}
	// GetPureSkillValue is Player::GetPureSkillValue (Player.cpp:6300):
	// the stored value with no bonus fold, 0 for skill 0 or an absent skill.
	methods["GetPureSkillValue"] = func(_ context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if index := findPlayerSkill(skill); index >= 0 {
			return []any{uint32(state.Skills[index].Value)}, nil
		}
		return []any{uint32(0)}, nil
	}
	// GetBaseSkillValue is Player::GetBaseSkillValue (Player.cpp:6286): the
	// stored value plus the permanent bonus only, clamped at 0.
	methods["GetBaseSkillValue"] = func(_ context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if index := findPlayerSkill(skill); index >= 0 {
			if total := int32(state.Skills[index].Value) + skillPermBonus(skill); total > 0 {
				return []any{uint32(total)}, nil
			}
		}
		return []any{uint32(0)}, nil
	}
	// GetMaxSkillValue is Player::GetMaxSkillValue (Player.cpp:6257): the
	// stored max plus both bonuses, clamped at 0.
	methods["GetMaxSkillValue"] = func(_ context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if index := findPlayerSkill(skill); index >= 0 {
			if total := int32(state.Skills[index].Max) + skillTempBonus(skill) + skillPermBonus(skill); total > 0 {
				return []any{uint32(total)}, nil
			}
		}
		return []any{uint32(0)}, nil
	}
	// GetPureMaxSkillValue is Player::GetPureMaxSkillValue (Player.cpp:6274):
	// the stored max with no bonus fold.
	methods["GetPureMaxSkillValue"] = func(_ context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if index := findPlayerSkill(skill); index >= 0 {
			return []any{uint32(state.Skills[index].Max)}, nil
		}
		return []any{uint32(0)}, nil
	}
	// GetSkillTempBonusValue is Player::GetSkillTempBonusValue
	// (Player.cpp:6324): the live temp (30) aura bonus, 0 when absent.
	methods["GetSkillTempBonusValue"] = func(_ context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if findPlayerSkill(skill) < 0 {
			return []any{int32(0)}, nil
		}
		return []any{skillTempBonus(skill)}, nil
	}
	// GetSkillPermBonusValue is Player::GetSkillPermBonusValue
	// (Player.cpp:6312): the stored permanent bonus plus the live talent
	// (98) aura bonus, 0 when absent.
	methods["GetSkillPermBonusValue"] = func(_ context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if findPlayerSkill(skill) < 0 {
			return []any{int32(0)}, nil
		}
		return []any{skillPermBonus(skill)}, nil
	}
	// SetSkill is Player::SetSkill (Player.cpp:6114) under the TRINITY arg
	// order (id, step, currVal, maxVal) of PlayerMethods.h:1718. A zero id
	// is a no-op; a zero currVal on a known skill removes it (row deleted,
	// live bonus maps cleared, first-rank spells unlearned via the
	// SkillLineAbility cascade); a nonzero currVal on an unknown skill
	// adds it when a SkillLine row exists and a slot is free, re-applying
	// live skill bonuses the way the C++ add arm does. The
	// UpdateSkillEnchantments leg runs through updateSkillEnchantments
	// (Player.cpp:14273), down before the value lands and up after.
	methods["SetSkill"] = func(ctx context.Context, args []any) ([]any, error) {
		skillArg := func(index int) (uint16, error) {
			value, err := luaUint32Arg(args, index)
			if err != nil {
				return 0, err
			}
			if value > math.MaxUint16 {
				return 0, fmt.Errorf("argument %d must be uint16", index+1)
			}
			return uint16(value), nil
		}
		id, err := skillArg(0)
		if err != nil {
			return nil, err
		}
		step, err := skillArg(1)
		if err != nil {
			return nil, err
		}
		currVal, err := skillArg(2)
		if err != nil {
			return nil, err
		}
		maxVal, err := skillArg(3)
		if err != nil {
			return nil, err
		}
		if id == 0 {
			return []any{}, nil
		}
		if index := findPlayerSkill(uint32(id)); index >= 0 {
			if currVal == 0 {
				// Player::SetSkill remove arm (Player.cpp:6147):
				// enchantments needing this skill flip before it is cleared.
				crossed := s.updateSkillEnchantments(ctx, id, state.Skills[index].Value, 0)
				state.Skills = append(state.Skills[:index], state.Skills[index+1:]...)
				delete(s.skillTempBonus, uint32(id))
				delete(s.skillTalentBonus, uint32(id))
				removePlayerSkillRow(ctx, uint32(id))
				if crossed {
					s.syncEquipmentCache(ctx)
				}
				if s.server != nil && s.server.Data != nil {
					if abilities, ok, aerr := s.server.Data.SkillLineAbilitiesForSkill(uint32(id)); aerr == nil && ok {
						visited := make(map[uint32]bool)
						for _, ab := range abilities {
							s.removeSpell(ctx, s.server.getFirstSpellInChain(ab.Spell), true, visited)
						}
					}
				}
				return []any{}, nil
			}
			oldVal := state.Skills[index].Value
			crossed := false
			// Player::SetSkill (Player.cpp:6130-6140): a skill going down
			// flips enchantments before the new value lands, up after.
			if currVal < oldVal {
				crossed = s.updateSkillEnchantments(ctx, id, oldVal, currVal)
			}
			state.Skills[index].Step = step
			state.Skills[index].Value = currVal
			state.Skills[index].Max = maxVal
			persistPlayerSkill(ctx, state.Skills[index])
			if currVal > oldVal {
				crossed = s.updateSkillEnchantments(ctx, id, oldVal, currVal)
			}
			if crossed {
				s.syncEquipmentCache(ctx)
			}
			s.learnSkillRewardedSpells(ctx, uint32(id), uint32(currVal))
			s.setAchievementCriteria(criteriaTypeReachSkillLevel, uint32(id), s.baseSkillValue(uint32(id)))
			s.setAchievementCriteria(criteriaTypeLearnSkillLevel, uint32(id), uint32(maxVal))
			return []any{}, nil
		}
		if currVal == 0 {
			return []any{}, nil
		}
		if s.server != nil && s.server.Data != nil {
			if _, found, err := s.server.Data.SkillLineCategory(uint32(id)); err == nil && !found {
				return []any{}, nil
			}
		}
		if len(state.Skills) >= playerMaxSkills {
			return []any{}, nil
		}
		state.Skills = append(state.Skills, playerSkill{Skill: id, Step: step, Value: currVal, Max: maxVal})
		persistPlayerSkill(ctx, state.Skills[len(state.Skills)-1])
		s.reapplySkillBonusAuras(uint32(id))
		// Player::SetSkill add arm (Player.cpp:6183): a new skill flips
		// enchantments from curr 0 to the new value, after the value lands.
		if s.updateSkillEnchantments(ctx, id, 0, currVal) {
			s.syncEquipmentCache(ctx)
		}
		s.learnSkillRewardedSpells(ctx, uint32(id), uint32(currVal))
		s.setAchievementCriteria(criteriaTypeReachSkillLevel, uint32(id), s.baseSkillValue(uint32(id)))
		s.setAchievementCriteria(criteriaTypeLearnSkillLevel, uint32(id), uint32(maxVal))
		return []any{}, nil
	}
	// AdvanceSkill is PlayerMethods.h:3354: a zero id or step is a no-op,
	// and an unknown skill is a no-op, matching Player::HasSkill's
	// presence gate. The advance itself
	// is Player::UpdateSkill (Player.cpp:5743), capped at the max; the
	// enchantment leg runs through updateSkillEnchantments
	// (Player.cpp:5770) when the gain crosses a RequiredSkillRank.
	methods["AdvanceSkill"] = func(ctx context.Context, args []any) ([]any, error) {
		skill, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		step, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if skill == 0 || step == 0 {
			return []any{}, nil
		}
		if index := findPlayerSkill(skill); index >= 0 {
			advancePlayerSkill(ctx, index, step)
		}
		return []any{}, nil
	}
	// AdvanceAllSkills is PlayerMethods.h:3319: a zero step is a no-op;
	// every known skill advances by UpdateSkill except language (10) and
	// generic (12) SkillLine categories (SharedDefines.h:3084/3086).
	// Without a DBC the language range type is the fallback skip.
	methods["AdvanceAllSkills"] = func(ctx context.Context, args []any) ([]any, error) {
		step, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if step == 0 {
			return []any{}, nil
		}
		for index := range state.Skills {
			skill := state.Skills[index].Skill
			if s.server != nil && s.server.Data != nil {
				if cat, found, err := s.server.Data.SkillLineCategory(uint32(skill)); err == nil && found && (cat == 10 || cat == 12) {
					continue
				}
			} else if s.skillRangeType(state.Race, state.Class, skill) == wotlk.SkillRangeLanguage {
				continue
			}
			advancePlayerSkill(ctx, index, step)
		}
		return []any{}, nil
	}
	// AdvanceSkillsToMax is PlayerMethods.h:3306 under TRINITY:
	// Player::UpdateWeaponsSkillsToMaxSkillsForLevel (Player.cpp:6087)
	// sets every non-profession, non-riding skill with max > 1 to its max.
	// A defense value change refreshes the defense bonuses
	// (UpdateDefenseBonusesMod, Player.cpp:6108-6109) via the rebuild.
	methods["AdvanceSkillsToMax"] = func(ctx context.Context, args []any) ([]any, error) {
		if s.maximizeWeaponSkillsToMax(ctx, state) {
			_ = s.calculatePlayerStats(ctx, state)
			s.sendPlayerUpdate()
		}
		return []any{}, nil
	}
	// GetItemCount(itemId[, includeBank]) is Player::GetItemCount
	// (Player.cpp:9914-9957): the default includeBank=false counts carried
	// slots only (equipment/backpack 0..38, keyring/currency-token 86..149,
	// equipped-bag contents); includeBank=true adds the bank slots 39..73
	// and bank-bag contents. HasItem(itemId[, count[, checkBank]]) is the
	// Player::HasItemCount (Player.cpp:10239) twin with the same bank term.
	// HasItemCount skips items locked in the trade accept window
	// (Player.cpp:10245); GetItemCount has no such arm (Player.cpp:9914),
	// so only the HasItem path passes skipTrade.
	itemCount := func(item uint32, includeBank, skipTrade bool) (uint32, error) {
		count := int64(0)
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return uint32(0), nil
		}
		query := `SELECT COALESCE(SUM(ii.count), 0) FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? AND ii.itemEntry = ?`
		if !includeBank {
			query += ` AND ((ci.bag = 0 AND ((ci.slot >= 0 AND ci.slot < ?) OR (ci.slot >= ? AND ci.slot < ?))) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))`
		}
		if !skipTrade {
			var err error
			if includeBank {
				err = s.server.CharactersStore.DB.QueryRow(query, state.GUID, item).Scan(&count)
			} else {
				err = s.server.CharactersStore.DB.QueryRow(query, state.GUID, item, invSlotItemEnd, invSlotKeyringStart, currencyTokenSlotEnd, state.GUID, invSlotBagStart, invSlotBagEnd).Scan(&count)
			}
			if isMissingTableError(err) {
				return uint32(0), nil
			}
			if count < 0 {
				count = 0
			}
			return uint32(count), err
		}
		rowQuery := `SELECT ci.item, ii.count FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? AND ii.itemEntry = ?`
		args := []any{state.GUID, item}
		if !includeBank {
			rowQuery += ` AND ((ci.bag = 0 AND ((ci.slot >= 0 AND ci.slot < ?) OR (ci.slot >= ? AND ci.slot < ?))) OR ci.bag IN (SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot >= ? AND slot < ?))`
			args = append(args, invSlotItemEnd, invSlotKeyringStart, currencyTokenSlotEnd, state.GUID, invSlotBagStart, invSlotBagEnd)
		}
		rows, err := s.server.CharactersStore.DB.Query(rowQuery, args...)
		if err != nil {
			if isMissingTableError(err) {
				return uint32(0), nil
			}
			return uint32(0), err
		}
		defer rows.Close()
		for rows.Next() {
			var guid, n int64
			if rows.Scan(&guid, &n) != nil {
				continue
			}
			if s.server.itemInTrade(uint64(guid)) {
				continue
			}
			count += n
		}
		if count < 0 {
			count = 0
		}
		return uint32(count), rows.Err()
	}
	methods["GetItemCount"] = func(_ context.Context, args []any) ([]any, error) {
		item, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		includeBank := false
		if len(args) > 1 {
			if b, ok := args[1].(bool); ok {
				includeBank = b
			}
		}
		count, err := itemCount(item, includeBank, false)
		return []any{count}, err
	}
	methods["HasItem"] = func(_ context.Context, args []any) ([]any, error) {
		item, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		required := uint32(1)
		if len(args) > 1 {
			required, err = luaUint32Arg(args, 1)
			if err != nil {
				return nil, err
			}
		}
		includeBank := false
		if len(args) > 2 {
			if b, ok := args[2].(bool); ok {
				includeBank = b
			}
		}
		count, err := itemCount(item, includeBank, true)
		if err != nil {
			return nil, err
		}
		return []any{count >= required}, nil
	}
	// DestroyItemCount(entry, count[, update]) is the
	// Player::DestroyItemCount twin (Player.cpp:12727): it walks the
	// player's stacks of the entry in C++ scan order, destroying whole
	// stacks through DestroyItem and trimming the stack that covers
	// the remainder, and returns C++'s remcount — the whole-stack
	// subtotal, which under-reports the trim in the partial branch.
	// The update flag mirrors C++'s send-update leg: a live inventory
	// refresh is pushed only when it is true.
	methods["DestroyItemCount"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("DestroyItemCount requires an item entry and a count")
		}
		item, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		count, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		update := true
		if len(args) > 2 {
			if b, ok := args[2].(bool); ok {
				update = b
			}
		}
		destroyed := s.destroyItemCountByEntry(ctx, s.playerGUID, item, count, update, false)
		return []any{destroyed}, nil
	}
	// AddItem(entry[, count]) is Player::AddItem (PlayerMethods.h:3424-3458):
	// CanStoreNewItem (NULL_BAG/NULL_SLOT, partial-count reduction) then
	// StoreNewItem + SendNewItem, returning the stored item or nil. Go
	// stores through storeOrStackItem (the .additem twin): an unknown
	// template reads nil, and a full inventory reads nil — Go stores
	// all-or-nothing where C++ stores the fitting part (the .additem
	// command shares this delta). New stacks carry randomPropertyId 0
	// where C++ rolls GenerateItemRandomPropertyId. The quest-item
	// adjust fires inside storeOrStackItem; the SMSG_ITEM_PUSH_RESULT
	// below is the SendNewItem twin, followed by the usual refresh.
	methods["AddItem"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		count := uint32(1)
		if len(args) > 1 {
			if c, err := luaUint32Arg(args, 1); err != nil {
				return nil, err
			} else {
				count = c
			}
		}
		if count == 0 {
			return []any{nil}, nil
		}
		if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return []any{nil}, nil
		}
		var exists uint32
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT entry FROM item_template WHERE entry = ? LIMIT 1", entry).Scan(&exists); err != nil || exists == 0 {
			return []any{nil}, nil
		}
		res, err := s.storeOrStackItem(ctx, state.GUID, entry, count)
		if err != nil || res == nil || res.ItemGUID == 0 {
			return []any{nil}, nil
		}
		slotForPush := pushResultSlot(res)
		// PlayerMethods.h:2856/3444 (AddItem): SendNewItem(item, count,
		// received=true, created=false) — chat defaults true.
		_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), buildItemPushResult(s.playerGUID, res.ClientBag, slotForPush, entry, count, res.InventoryCount, res.IsStack, true, false, true), true)
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
		if obj := s.sessionLuaItem(ctx, res.ItemGUID); obj != nil {
			return []any{obj}, nil
		}
		return []any{nil}, nil
	}
	// RemoveItem(item|entry, count) is Player::RemoveItem
	// (PlayerMethods.h:3461-3481): the entry arm is
	// DestroyItemCount(entry, count, true), the item arm is
	// DestroyItemCount(item, count, true) with the Eluna-object
	// invalidation when the whole stack goes. Go has no object
	// invalidation on the scripting surface, so a destroyed item's
	// object re-reads its row and finds nothing. The entry arm reuses
	// destroyItemCountByEntry, the shared DestroyItemCount walk; the item
	// arm mirrors its full/partial split for the single stack. An item
	// owned by another player, a missing row, or a count of 0 is a
	// silent no-op.
	methods["RemoveItem"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		count, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if obj, ok := args[0].(*scripting.Object); ok && obj != nil {
			if _, hasEntry := objectUint32Field(obj, "Entry"); !hasEntry {
				return nil, fmt.Errorf("argument 1 must be an item")
			}
			guid, _ := objectUint64Field(obj, "GUID")
			if guid == 0 || count == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
				return nil, nil
			}
			db := s.server.CharactersStore.DB
			high := uint64(0x4000) << 48
			var entry, instCount uint32
			var ownerGUID int64
			if err := db.QueryRowContext(ctx, "SELECT itemEntry, `count`, owner_guid FROM item_instance WHERE guid = ? OR guid = ? LIMIT 1", guid, guid|high).Scan(&entry, &instCount, &ownerGUID); err != nil || entry == 0 || ownerGUID <= 0 || uint64(ownerGUID) != s.playerGUID {
				return nil, nil
			}
			if instCount <= count {
				s.fireItemRemoveHook(ctx, guid)
				_, _ = db.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND (item = ? OR item = ?)", s.playerGUID, guid, guid|high)
				_, _ = db.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ? OR guid = ?", guid, guid|high)
				s.adjustQuestItemCount(ctx, entry, instCount, false)
				s.applyItemObtainSpells(ctx, entry, 0, false)
				s.despawnItem(guid)
			} else {
				_, _ = db.ExecContext(ctx, "UPDATE item_instance SET `count` = `count` - ? WHERE guid = ? OR guid = ?", count, guid, guid|high)
				s.adjustQuestItemCount(ctx, entry, count, false)
			}
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
			return nil, nil
		}
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.destroyItemCountByEntry(ctx, s.playerGUID, entry, count, true, false)
		return nil, nil
	}
	// EquipItem(item|entry, slot) is Player::EquipItem (PlayerMethods.h:3204-3243):
	// slots >= INVENTORY_SLOT_BAG_END (23) read nil; the entry arm
	// creates a fresh item (Item::CreateItem, count 1), runs
	// CanEquipItem(slot, dest, item, swap=false) — whose not_loading
	// default is true (Player.h:1091), so the stunned/combat/casting
	// block never runs on this path — then EquipItem(dest) plus
	// AutoUnequipOffhandIfNeed, and (entry arm only)
	// ItemAddedQuestCheck and the receive-epic criteria. The item arm
	// removes the item from its bag first. Go models the CanEquipItem
	// legs it has: slot fit (itemFitsEquipmentSlot, with its
	// dual-wield/titan-grip/offhand-2H legs; bag slots via
	// isSlotValidForItem), the CanUseItem template arms (CanEquipItem
	// funnels through CanUseItem), bind-owner and loot-generated
	// denials, occupied-dest denial (swap=false), the source unequip
	// legs, and the 2H-mainhand offhand move. Unmodeled, shared with
	// the deferred CanEquipItem model: unique-equipped,
	// CanTakeMoreSimilarItems, quiver-only-one, scaling-stat caps,
	// and item-set/_ApplyItemMods stat application (Go's equip funnel
	// applies none of these either). A failed equip returns nil; the
	// entry arm stages its fresh item in a free backpack slot first,
	// so a full backpack fails it where C++ equips straight into the
	// empty dest.
	methods["EquipItem"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		slotValue, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if slotValue >= uint32(invSlotBagEnd) {
			return []any{nil}, nil
		}
		slot := uint8(slotValue)
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return []any{nil}, nil
		}
		db := s.server.CharactersStore.DB
		high := uint64(0x4000) << 48
		var itemGUID uint64
		var entry uint32
		entryArm := false
		var srcBagKey, srcSlot int64
		srcHasRow := false
		if obj, ok := args[0].(*scripting.Object); ok && obj != nil {
			if _, hasEntry := objectUint32Field(obj, "Entry"); !hasEntry {
				return nil, fmt.Errorf("argument 1 must be an item")
			}
			guid, _ := objectUint64Field(obj, "GUID")
			if guid == 0 {
				return []any{nil}, nil
			}
			itemGUID = guid
			var instCount uint32
			var ownerGUID int64
			if err := db.QueryRowContext(ctx, "SELECT itemEntry, `count`, owner_guid FROM item_instance WHERE guid = ? OR guid = ? LIMIT 1", guid, guid|high).Scan(&entry, &instCount, &ownerGUID); err != nil || entry == 0 || ownerGUID <= 0 || uint64(ownerGUID) != s.playerGUID {
				return []any{nil}, nil
			}
			_ = instCount
			if s.server.containerLootGenerated(guid) {
				return []any{nil}, nil
			}
			if err := db.QueryRowContext(ctx, "SELECT bag, slot FROM character_inventory WHERE guid = ? AND (item = ? OR item = ?) LIMIT 1", s.playerGUID, guid, guid|high).Scan(&srcBagKey, &srcSlot); err != nil {
				return []any{nil}, nil
			}
			srcHasRow = true
			if srcBagKey == 0 && srcSlot == int64(slot) {
				return []any{nil}, nil
			}
		} else {
			entry, err = luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			entryArm = true
		}
		data, err := s.loadItemQueryData(ctx, entry)
		if err != nil || data.Entry == 0 {
			return []any{nil}, nil
		}
		fits := false
		if slot >= uint8(invSlotBagStart) {
			fits = s.isSlotValidForItem(uint8(data.InventoryType), slot)
		} else {
			var equipped map[int64]itemQueryData
			if slot == uint8(equipSlotOffhand) {
				var mhItem int64
				if err := db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = 15 AND item != 0 LIMIT 1", s.playerGUID).Scan(&mhItem); err == nil && mhItem != 0 {
					var mhEntry int64
					if err := db.QueryRowContext(ctx, "SELECT itemEntry FROM item_instance WHERE guid = ?", mhItem).Scan(&mhEntry); err == nil && mhEntry != 0 {
						if mhData, err := s.loadItemQueryData(ctx, uint32(mhEntry)); err == nil && mhData.Entry != 0 {
							equipped = map[int64]itemQueryData{15: mhData}
						}
					}
				}
			}
			fits = itemFitsEquipmentSlot(state, equipped, data, int64(slot))
		}
		if !fits {
			return []any{nil}, nil
		}
		if uint32(state.Level) < data.RequiredLevel {
			return []any{nil}, nil
		}
		var spellIDs [5]int64
		for i := range spellIDs {
			spellIDs[i] = int64(data.Spells[i].ID)
		}
		if result := s.canUseItemResult(ctx, entry, data.Class, data.SubClass, data.Flags2, int64(data.AllowableClass), int64(data.AllowableRace), data.RequiredSkill, data.RequiredSkillRank, data.RequiredSpell, data.HolidayID, data.Quality, data.RequiredReputationFaction, data.RequiredReputationRank, spellIDs); result != equipErrOk {
			return []any{nil}, nil
		}
		var dstItemGUID int64
		_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? AND item != 0 LIMIT 1", s.playerGUID, slot).Scan(&dstItemGUID)
		if dstItemGUID != 0 {
			return []any{nil}, nil
		}
		if srcHasRow && srcBagKey == 0 && (srcSlot < int64(equipSlotEnd) || (srcSlot >= int64(invSlotBagStart) && srcSlot < int64(invSlotBagEnd)) || (srcSlot >= 67 && srcSlot <= 73)) {
			if msg := s.canUnequipLegs(ctx, int64(itemGUID), int64(entry)); msg != equipErrOk {
				return []any{nil}, nil
			}
			if !(slot >= uint8(invSlotBagStart) && slot < uint8(invSlotBagEnd)) && s.itemIsNonemptyBag(ctx, itemGUID) {
				return []any{nil}, nil
			}
		}
		var offhandGUID int64
		offhandMove := false
		if slot == uint8(equipSlotMainhand) && data.InventoryType == 17 {
			_ = db.QueryRowContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? AND item != 0 LIMIT 1", s.playerGUID, equipSlotOffhand).Scan(&offhandGUID)
			offhandMove = offhandGUID != 0
		}
		if entryArm {
			stageSlot, ok := s.findFreeBackpackSlot(ctx)
			if !ok {
				return []any{nil}, nil
			}
			newDuration, newCharges, maxDurability := s.server.itemTemplateCreateSeed(ctx, entry)
			var baseGUID int64
			if reserved, ok := s.server.generateItemGUIDRange(1); ok {
				baseGUID = int64(reserved)
			} else {
				_ = db.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) FROM item_instance").Scan(&baseGUID)
			}
			if baseGUID < 0 {
				baseGUID = 0
			}
			itemGUID = uint64(baseGUID) + 1
			if _, err := db.ExecContext(ctx, `INSERT INTO item_instance
				(guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text)
				VALUES (?, ?, ?, 0, ?, ?, ?, 0, '', 0, ?, 0, '')`,
				itemGUID, entry, s.playerGUID, 1, newDuration, newCharges, maxDurability); err != nil {
				return []any{nil}, nil
			}
			if _, err := db.ExecContext(ctx, "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)", s.playerGUID, 0, stageSlot, itemGUID); err != nil {
				_, _ = db.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID)
				return []any{nil}, nil
			}
			srcBagKey, srcSlot = 0, int64(stageSlot)
		}
		if offhandMove {
			freeSlot, ok := s.findFreeBackpackSlot(ctx)
			if !ok {
				if entryArm {
					_, _ = db.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", s.playerGUID, itemGUID)
					_, _ = db.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", itemGUID)
				}
				return []any{nil}, nil
			}
			_, _ = db.ExecContext(ctx, "UPDATE character_inventory SET bag = 0, slot = ? WHERE guid = ? AND item = ?", freeSlot, s.playerGUID, offhandGUID)
		}
		if entryArm {
			s.adjustQuestItemCount(ctx, entry, 1, true)
			s.updateAchievementCriteria(criteriaTypeReceiveEpicItem, entry, 1)
		}
		s.swapInventoryCoordinates(ctx, int64(itemGUID), srcBagKey, srcSlot, 0, 0, int64(slot))
		s.syncEquipmentCache(ctx)
		_ = s.sendInventoryItems(ctx)
		s.sendPlayerUpdate()
		s.updateAchievementCriteria(criteriaTypeEquipItem, entry, 1)
		if data.Quality >= 5 {
			s.updateAchievementCriteriaWithItemEntry(criteriaTypeEquipEpicItem, uint32(slot), 1, entry)
		}
		s.fireEquipHook(ctx, int64(itemGUID), 255, slot)
		s.sendEquippedItemTimeUpdate(ctx, int64(itemGUID))
		if obj := s.sessionLuaItem(ctx, itemGUID); obj != nil {
			return []any{obj}, nil
		}
		return []any{nil}, nil
	}
	// CanEquipItem(item|entry, slot) is Player::CanEquipItem
	// (PlayerMethods.h:3254-3289): slots >= EQUIPMENT_SLOT_END (19) read
	// false before any lookup, like the Eluna early return. The entry arm
	// runs the CanEquipNewItem feasibility core (canEquipItemEntry, shared
	// with the vendor buy path); the item arm resolves the entry from the
	// owned item_instance row and runs the same core with the item itself
	// excluded from the max-count, occupied-slot and unique-equipped legs,
	// plus the EquipItem ownership and loot-generated denials. The
	// not_loading in-game arms and the SSD/ItemLimitCategory/socketed-gem
	// terms stay unmodeled, shared with the deferred CanEquipItem model
	// the EquipItem comment names; a missing store or unowned item reads
	// false, never an error, except a non-item object argument.
	methods["CanEquipItem"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		slotValue, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if slotValue >= uint32(equipmentSlotEnd) {
			return []any{false}, nil
		}
		var entry uint32
		var excludeGUID uint64
		if obj, ok := args[0].(*scripting.Object); ok && obj != nil {
			if _, hasEntry := objectUint32Field(obj, "Entry"); !hasEntry {
				return nil, fmt.Errorf("argument 1 must be an item")
			}
			guid, _ := objectUint64Field(obj, "GUID")
			if guid == 0 {
				return []any{false}, nil
			}
			if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
				return []any{false}, nil
			}
			db := s.server.CharactersStore.DB
			high := uint64(0x4000) << 48
			var ownerGUID int64
			if err := db.QueryRowContext(ctx, "SELECT itemEntry, owner_guid FROM item_instance WHERE guid = ? OR guid = ? LIMIT 1", guid, guid|high).Scan(&entry, &ownerGUID); err != nil || entry == 0 || ownerGUID <= 0 || uint64(ownerGUID) != s.playerGUID {
				return []any{false}, nil
			}
			if s.server.containerLootGenerated(guid) {
				return []any{false}, nil
			}
			excludeGUID = guid
		} else {
			entry, err = luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
		}
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return []any{false}, nil
		}
		return []any{s.canEquipItemEntry(ctx, entry, uint8(slotValue), excludeGUID) == equipErrOk}, nil
	}
	methods["HasAura"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		_, ok := s.auras[spell]
		return []any{ok}, nil
	}
	// HasAuraType(auraType) is Unit::HasAuraType (Unit.cpp): whether the
	// player carries any aura of the given SPELL_AURA_* type
	// (SpellAuraDefines.h), live or presence-only — the session twin
	// folds activeAuras plus the DBC-backed presence set, like
	// hasAuraType. Backs OnCheckCast handlers such as the skyguard
	// fly-mount check (SPELL_AURA_FLY=201,
	// SPELL_AURA_MOD_INCREASE_MOUNTED_FLIGHT_SPEED=207).
	methods["HasAuraType"] = func(_ context.Context, args []any) ([]any, error) {
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.hasAuraType(auraType)}, nil
	}
	// HasAuraTypeWithCaster(auraType, casterGUID) is
	// Unit::HasAuraTypeWithCaster (Unit.cpp:4672-4677): whether any live
	// effect of the type was cast by the given caster. Strict equality,
	// no empty-caster wildcard — C++ compares caster ==
	// eff->GetCasterGUID() directly.
	methods["HasAuraTypeWithCaster"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return []any{false}, nil
		}
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		casterGUID, err := luaInt64Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if casterGUID < 0 {
			return []any{false}, nil
		}
		return []any{s.hasAuraTypeWithCaster(auraType, uint64(casterGUID))}, nil
	}
	// HasAuraTypeWithMiscvalue(auraType, miscValue) is
	// Unit::HasAuraTypeWithMiscvalue (Unit.cpp:4680-4686): whether any
	// live effect of the type carries the given misc value.
	methods["HasAuraTypeWithMiscvalue"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return []any{false}, nil
		}
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		miscValue, err := luaInt64Arg(args, 1)
		if err != nil {
			return nil, err
		}
		return []any{s.hasAuraTypeWithMiscValue(auraType, int32(miscValue))}, nil
	}
	// GetTotalAuraModifier(auraType) is Unit::GetTotalAuraModifier
	// (Unit.cpp:4917): the same-effect-gated sum of live amounts of the
	// given SPELL_AURA_* type, via the session twin. Backs proc arms
	// such as Seal of Righteousness (21084, spell_paladin.cpp:2082-2136),
	// whose 25742 damage scales off the Holy spellpower modifier.
	methods["GetTotalAuraModifier"] = func(_ context.Context, args []any) ([]any, error) {
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.getTotalAuraModifier(auraType)}, nil
	}
	// GetTotalAuraModifierByMiscMask(auraType, miscMask) is
	// Unit::GetTotalAuraModifierByMiscMask (Unit.cpp:4937): the same
	// predicate with the MiscValue-overlap gate, via the session
	// auraTypeModifiersByMiscMask fold.
	methods["GetTotalAuraModifierByMiscMask"] = func(_ context.Context, args []any) ([]any, error) {
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		miscMask, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		var total int32
		for _, amount := range s.auraTypeModifiersByMiscMask(auraType, miscMask) {
			total += amount
		}
		return []any{total}, nil
	}
	// GetMaxPositiveAuraModifier(auraType) is
	// Unit::GetMaxPositiveAuraModifier (Unit.cpp:4927): the largest live
	// amount of the given SPELL_AURA_* type, floored at 0, via the
	// session twin. No stack-rule arm in the C++ max fold.
	methods["GetMaxPositiveAuraModifier"] = func(_ context.Context, args []any) ([]any, error) {
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.maxPositiveAuraModifier(auraType)}, nil
	}
	// GetMaxNegativeAuraModifier(auraType) is
	// Unit::GetMaxNegativeAuraModifier (Unit.cpp:4932): the most-negative
	// live amount of the given SPELL_AURA_* type, capped at 0, via the
	// session twin.
	methods["GetMaxNegativeAuraModifier"] = func(_ context.Context, args []any) ([]any, error) {
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.maxNegativeAuraModifier(auraType)}, nil
	}
	// GetAttackTime(attackType) is Unit::GetAttackTime (Unit.cpp:8609-8613):
	// UNIT_FIELD_BASEATTACKTIME[att] / m_modAttackSpeedPct[att]. The
	// field and the modifier scale together (ApplyAttackTimePercentMod,
	// Unit.cpp:10847-10864), so the quotient is the pristine base time
	// the session stores: AttackTime (0, BASE_ATTACK), OffhandAttackTime
	// (1, OFF_ATTACK), RangedAttackTime (2, RANGED_ATTACK), in ms.
	methods["GetAttackTime"] = func(_ context.Context, args []any) ([]any, error) {
		attackType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.player == nil {
			return []any{uint32(0)}, nil
		}
		switch attackType {
		case 0:
			return []any{s.player.AttackTime}, nil
		case 1:
			return []any{s.player.OffhandAttackTime}, nil
		case 2:
			return []any{s.player.RangedAttackTime}, nil
		default:
			return nil, fmt.Errorf("GetAttackTime: invalid attack type %d", attackType)
		}
	}
	// HasOffhandWeapon is Unit::haveOffhandWeapon (Unit.cpp): whether
	// the player has an offhand weapon equipped, the session twin in
	// combat.go (HasOffhandWeapon, maintained by calculatePlayerStats
	// from the slot-16 item).
	// Backs the Threat of Thassarian offhand gate
	// (spell_dk.cpp:2456-2458), which a DB item-slot read can only
	// approximate (shields and off-hand frills share slot 16).
	methods["HasOffhandWeapon"] = func(_ context.Context, args []any) ([]any, error) {
		return []any{s.haveOffhandWeapon()}, nil
	}
	// RemoveAurasWithMechanic(mask[, mode[, except]]) is
	// Unit::RemoveAurasWithMechanic (Unit.cpp:4217-4232): removes every
	// applied aura whose GetAllEffectsMechanicMask intersects the mask.
	// The optional mode (0-5, AURA_REMOVE_BY_*; default BY_DEFAULT) is
	// passed through to each removal — Shattering Throw and Divine
	// Purpose remove with BY_ENEMY_SPELL (3) — and the optional
	// except keeps one spell's aura (Unit.h:1268). Backs AfterHit
	// ports such as Mana Burn (8129), which strips FEAR and
	// POLYMORPH auras from the hit target.
	methods["RemoveAurasWithMechanic"] = func(_ context.Context, args []any) ([]any, error) {
		mask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mode := auraRemoveByDefault
		var except uint32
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
		if len(args) > 2 && args[2] != nil {
			except, err = luaUint32Arg(args, 2)
			if err != nil {
				return nil, err
			}
		}
		s.removeAurasWithMechanicWithMode(mask, mode, except)
		return nil, nil
	}
	// RemoveAurasDueToSpell(spellId[, casterGUID]) is
	// Unit::RemoveAurasDueToSpell (Unit.cpp:3903) for players: drops the
	// spell's aura, keeping only the named caster's when a caster GUID is
	// passed (0/absent keeps the unfiltered behavior), via the session
	// removeAuraFromCaster path. Backs the salanar MIOS realm-of-shadows
	// strip (chapter1.cpp:827) and the gothik-adjacent eye-of-acherus
	// arms (chapter1.cpp:449-450).
	methods["RemoveAurasDueToSpell"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		var casterGUID uint64
		if len(args) >= 2 {
			casterGUID = luaObjectGUID(args[1])
		}
		s.removeAuraFromCaster(spell, casterGUID)
		return nil, nil
	}
	// IsFriendlyTo(target) is WorldObject::IsFriendlyTo
	// (Object.cpp:2847-2850) on the player surface, via the
	// playerFriendlyToTarget twin (creature_explicit_target_faction.go):
	// player targets resolve through playerReactionAlly (self/duel/
	// group/alliance/FFA), creature targets through the reputation +
	// template tail, the caster's own pet through the charmer/owner
	// arm. Unresolvable targets read not friendly, like the creature
	// surface. Backs the OnCheckCast front gates (holy shock, penance,
	// death coil).
	methods["IsFriendlyTo"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 || s.server == nil {
			return []any{false}, nil
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return []any{false}, nil
		}
		return []any{s.server.playerFriendlyToTarget(s, targetGUID)}, nil
	}
	// IsValidAttackTarget(target) is WorldObject::IsValidAttackTarget
	// (Object.cpp:2930) on the player surface, via the
	// playerExplicitAttackPasses twin: the hostility verdict only (the
	// dead/GM/untargetable/visibility/immunity arms are
	// outcome-equivalent or unmodeled, like the creature surface).
	// Unresolvable targets fail open, like the creature surface.
	methods["IsValidAttackTarget"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 || s.server == nil {
			return []any{false}, nil
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return []any{false}, nil
		}
		return []any{s.server.playerExplicitAttackPasses(s, targetGUID)}, nil
	}
	// GetAura is Unit::GetAura (UnitMethods.h, Unit.cpp GetAura(spellID)):
	// the engine record for the spell, or nil when absent. Presence-only
	// auras (s.auras without an activeAuras record) have no Aura object;
	// see lua_aura.go for the object surface and its deltas.
	methods["GetAura"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.activeAuras[spell] == nil {
			return []any{nil}, nil
		}
		ref := &luaAuraRef{server: s.server, spellID: spell, player: s, mapID: state.Map, instanceID: state.InstanceID}
		return []any{ref.luaAuraObject()}, nil
	}
	// GetAuraOfRankedSpell(spellID[, casterGUID]) is Unit::GetAuraOfRankedSpell
	// (Unit.cpp:4570-4586): the live aura object of any rank of the
	// queried spell, or nil when no rank is present. The amount-only
	// twin is GetAuraEffectOfRankedSpell; this is the object twin,
	// so SetDuration/SetMaxDuration can reach a ranked aura. Backs
	// the Cut to the Chase (51664) refresh arm
	// (spell_rogue.cpp:196-233): the C++ lookup is by family flag,
	// which matches any Slice and Dice rank, so the ranked chain
	// is the twin — GetAura(5171) alone would miss rank 2. The walk
	// is lowest-rank-first (getFirstSpellInChain/getNextSpellInChain,
	// the rankedAuraEffectAmount pattern): same-chain ranks can
	// coexist across casters, so map scan order is not the C++ order.
	// The optional caster GUID is the C++ empty-wildcard gate (0
	// matches any caster).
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
		if s.server == nil {
			return []any{nil}, nil
		}
		bySpell := make(map[uint32]*activeAura, len(s.activeAuras))
		for _, aura := range s.loadedAuras() {
			if aura == nil || aura.Stopped {
				continue
			}
			if _, ok := bySpell[aura.SpellID]; !ok {
				bySpell[aura.SpellID] = aura
			}
		}
		for rank := s.server.getFirstSpellInChain(spell); rank != 0; rank = s.server.getNextSpellInChain(rank) {
			aura, ok := bySpell[rank]
			if !ok {
				continue
			}
			if casterGUID != 0 && aura.CasterGUID != casterGUID {
				continue
			}
			ref := &luaAuraRef{server: s.server, spellID: aura.SpellID, player: s, mapID: state.Map, instanceID: state.InstanceID}
			return []any{ref.luaAuraObject()}, nil
		}
		return []any{nil}, nil
	}
	// GetDummyAuraEffect(family, iconID[, effIndex]) is
	// Unit::GetDummyAuraEffect (Unit.cpp:4540-4543 -> 4510-4522):
	// the live amount of the first DUMMY aura matching family+icon
	// at the effect index, or nil when the player carries none —
	// the nil return is the C++ null AuraEffect* twin, so a Lua
	// port gates with `if amount then` exactly like the C++
	// null-check. Default effect 0, the drain-soul glyph-leg
	// convention. Backs the Empowered Renew (139) and Earthen
	// Power (6474) periodic arms.
	methods["GetDummyAuraEffect"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return []any{nil}, nil
		}
		family, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		iconID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		effIndex := 0
		if len(args) > 2 && args[2] != nil {
			v, err := luaInt64Arg(args, 2)
			if err != nil {
				return nil, err
			}
			effIndex = int(v)
		}
		if amount, ok := s.dummyAuraAmountByIconEffIndex(family, iconID, effIndex); ok {
			return []any{amount}, nil
		}
		return []any{nil}, nil
	}
	// GetAuraEffect(spellID[, effIndex[, casterGUID]]) is Unit::GetAuraEffect
	// (Unit.cpp:4494-4496): the live amount of the named aura's
	// effect, cast by the given caster when a nonzero caster GUID
	// is passed (0 is the C++ empty-caster wildcard), or nil when
	// the player does not carry it — the C++ null AuraEffect*
	// twin. Default effect 0. Backs the Maelstrom Weapon (53817)
	// T10 4P bonus read.
	methods["GetAuraEffect"] = func(_ context.Context, args []any) ([]any, error) {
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
		aura := s.activeAuras[spell]
		if aura == nil || effIndex < 0 || effIndex >= len(aura.Amounts) || aura.EffectMask&(1<<uint(effIndex)) == 0 || (casterGUID != 0 && aura.CasterGUID != casterGUID) {
			return []any{nil}, nil
		}
		return []any{aura.Amounts[effIndex]}, nil
	}
	// HasAuraEffect(spellID[, effIndex[, casterGUID]]) is Unit::HasAuraEffect
	// (Unit.cpp:4630-4642): whether the player carries the named aura
	// with an effect at the given index (default 0) — the
	// GetAuraEffect nil twin above. The C++ caster-GUID filter
	// (third arg) is the empty-wildcard gate (Unit.cpp:4636): 0
	// matches any caster. Backs the spell_q12683_take_sputum_sample
	// gate (spell_quest.cpp:665).
	methods["HasAuraEffect"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{false}, nil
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
		aura := s.activeAuras[spell]
		if aura == nil || aura.Stopped || effIndex < 0 || effIndex >= len(aura.Amounts) || aura.EffectMask&(1<<uint(effIndex)) == 0 || (casterGUID != 0 && aura.CasterGUID != casterGUID) {
			return []any{false}, nil
		}
		return []any{true}, nil
	}
	// HasAuraWithMechanic(mechanicMask) is Unit::HasAuraWithMechanic
	// (Unit.cpp:4727-4740): whether the player carries any live aura
	// whose spell-level or applied-effect mechanic falls inside the
	// mask (1 << mechanic, SharedDefines.h; stun is 1 << 12 = 4096).
	// Backs the moonkin-form / primal-tenacity absorb gates
	// (spell_druid.cpp:966-970, 1128-1132), which pair the flag
	// check with the mechanic-aura check.
	methods["HasAuraWithMechanic"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return []any{false}, nil
		}
		mask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.targetHasAuraWithMechanic(ctx, s.playerGUID, mask)}, nil
	}
	// GetAuraEffectOfRankedSpell(spellID[, effIndex[, casterGUID]]) is
	// Unit::GetAuraEffectOfRankedSpell (Unit.cpp:4498-4508): the
	// live amount of the effect on any rank of the queried spell,
	// cast by the given caster when a nonzero caster GUID is passed
	// (0 is the C++ empty-caster wildcard), or nil when no rank is
	// present. Default effect 0. Backs the Storm, Earth and Fire
	// (6474) apply arm.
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
		if s.server == nil {
			return []any{nil}, nil
		}
		if amount, ok := s.server.rankedAuraEffectAmount(s.loadedAuras(), spell, effIndex, casterGUID); ok {
			return []any{amount}, nil
		}
		return []any{nil}, nil
	}
	// GetAuraEffectSpellIdByFamily(auraType, familyName, flag0, flag1,
	// flag2 [, casterGUID]) is the spell-id half of
	// Unit::GetAuraEffect(auraType, familyName, f0, f1, f2, casterGUID)
	// (Unit.cpp:4524-4545) for the player: the spell id of the first
	// live aura effect of the given type whose spell matches the
	// family name and flag96 mask, cast by the given caster when a
	// nonzero caster GUID is passed — or nil when no live effect
	// matches. Backs the thrill-of-the-hunt Explosive Shot leg
	// (spell_hunter.cpp:1538-1540), which needs the found effect's
	// spell for ManaCostPercentage + GetMaxTicks.
	methods["GetAuraEffectSpellIdByFamily"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 5 || s.server == nil {
			return []any{nil}, nil
		}
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		family, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		var flags [3]uint32
		for i := 0; i < 3; i++ {
			flags[i], err = luaUint32Arg(args, 2+i)
			if err != nil {
				return nil, err
			}
		}
		var casterGUID uint64
		if len(args) > 5 && args[5] != nil {
			v, err := luaInt64Arg(args, 5)
			if err != nil {
				return nil, err
			}
			if v > 0 {
				casterGUID = uint64(v)
			}
		}
		if spellID, ok := s.server.familyAuraEffectSpellID(s.victimAurasForLookup(ctx, s.playerGUID), auraType, family, flags[0], flags[1], flags[2], casterGUID); ok {
			return []any{spellID}, nil
		}
		return []any{nil}, nil
	}
	// GetAuraEffectByIcon(auraType, familyName, iconId[, effIndex])
	// is the icon-ID overload of Unit::GetAuraEffect
	// (Unit.cpp:4510-4524) for the player: the live aura object of
	// the first effect of the given type whose spell matches the
	// family name and icon id and carries no family flags, at
	// exactly the given effect index (default 0) — or nil when no
	// live effect matches. The object twin, not the amount: the
	// Execute leg needs the found effect's spell for its EFFECT_1
	// CalcValue (lua_aura.go GetSpellEffectCalcValue). Backs the
	// Execute Sudden Death rage-save leg
	// (spell_warrior.cpp:403-407).
	methods["GetAuraEffectByIcon"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 3 || s.server == nil {
			return []any{nil}, nil
		}
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		family, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		iconID, err := luaUint32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		effIndex := 0
		if len(args) > 3 && args[3] != nil {
			v, err := luaInt64Arg(args, 3)
			if err != nil {
				return nil, err
			}
			effIndex = int(v)
		}
		if spellID, ok := s.server.iconAuraEffectSpellID(s.victimAurasForLookup(ctx, s.playerGUID), auraType, family, iconID, effIndex); ok {
			ref := &luaAuraRef{server: s.server, spellID: spellID, player: s, mapID: state.Map, instanceID: state.InstanceID}
			return []any{ref.luaAuraObject()}, nil
		}
		return []any{nil}, nil
	}
	// IsImmunedToDamage is the mask overload of Unit::IsImmunedToDamage
	// (Unit.cpp:7800-7816) for players: the session isImmuneToDamage twin
	// (Divine Shield / Ice Block / Blessing of Protection hardcodes plus
	// the live aura-39/aura-40 misc folds). SPELL_SCHOOL_MASK_NORMAL = 1.
	methods["IsImmunedToDamage"] = func(_ context.Context, args []any) ([]any, error) {
		mask, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.isImmuneToDamage(mask)}, nil
	}
	// IsVehicle is Unit::IsVehicle (Unit.h:842) for players: the
	// UNIT_MASK_VEHICLE bit, set in CreateVehicleKit and cleared in
	// RemoveVehicleKit (Unit.cpp:12047-12070) — a live player vehicle
	// kit is the exact twin. A passenger has no own kit (the kit sits
	// on the vehicle creature), so passengers read false, as in C++.
	methods["IsVehicle"] = func(_ context.Context, _ []any) ([]any, error) {
		return []any{s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.playerGUID) != nil}, nil
	}
	// GetVehicleKit is Unit::GetVehicleKit (UnitMethods.h, registered in
	// LuaFunctions.cpp): the Vehicle object for the unit's own kit, or
	// nil when the unit is not a vehicle base.
	methods["GetVehicleKit"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil {
			return []any{nil}, nil
		}
		return []any{s.server.luaVehicleObject(s.player.Map, s.player.InstanceID, s.playerGUID)}, nil
	}
	// GetVehicle is Unit::GetVehicle (UnitMethods.h; commented out in
	// LuaFunctions.cpp, built here because the pilgrims a_serving_of /
	// on_plate arms ride it): the Vehicle object the unit rides, or
	// nil when not riding — the same body as IsOnVehicle below.
	methods["GetVehicle"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil || s.player.VehicleGUID == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.luaVehicleObject(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)}, nil
	}
	// GetVehicleBase is Unit::GetVehicleBase (UnitMethods.h): the base
	// unit the player rides, or nil — resolved through the unit-object
	// funnel (player sessions first, then motions).
	methods["GetVehicleBase"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil || s.player.VehicleGUID == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.luaUnitObjectForGUID(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)}, nil
	}
	// GetTransSeat is Unit::GetTransSeat (UnitMethods.h): the seat id
	// the player sits in on the ridden vehicle, or -1 when not riding
	// (Vehicle::GetSeatForPassenger returns -1, Vehicle.cpp:646-653).
	methods["GetTransSeat"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil || s.player.VehicleGUID == 0 {
			return []any{-1}, nil
		}
		kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)
		if kit == nil {
			return []any{-1}, nil
		}
		seat, _, _ := kit.GetSeatForPassenger(s.playerGUID)
		return []any{int(seat)}, nil
	}
	// GetAllMinionsByEntry(entry) is Unit::GetAllMinionsByEntry
	// (Unit.cpp:6184-6194): every summoned creature of entry owned by
	// this unit, in the same map+instance, as a Lua array of creature
	// objects (GUID-sorted; see minionsByEntry in pet_combat.go). Backs
	// the lich-pet aura proc (spell_generic.cpp:1893-1920), whose owner
	// is the player holding the aura.
	methods["GetAllMinionsByEntry"] = func(_ context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.server == nil {
			return []any{[]any{}}, nil
		}
		out := make([]any, 0)
		for _, m := range s.server.minionsByEntry(s.player.Map, s.player.InstanceID, s.playerGUID, entry) {
			out = append(out, s.server.luaMotionCreature(m))
		}
		return []any{out}, nil
	}
	// RemoveAllMinionsByEntry(entry) is Unit::RemoveAllMinionsByEntry
	// (Unit.cpp) for players: every IsSummon minion of this player
	// with the entry is despawned, GUID order (the minionsByEntry
	// order), via the shared despawnCreatureMotion path. Backs the
	// gothik ghoul-collect arm (chapter1.cpp:993-994), which clears
	// the player's ghost minions when quest 12698 completes.
	methods["RemoveAllMinionsByEntry"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.server == nil {
			return nil, nil
		}
		s.server.removeAllMinionsByEntry(ctx, s.player.Map, s.player.InstanceID, s.playerGUID, entry)
		return nil, nil
	}
	// GetControlledUnits is the Unit::m_Controlled iteration
	// (Unit.h:762): every creature owned by this player in the same
	// map+instance, as a Lua array of creature objects (GUID-sorted;
	// see controlledUnits in pet_combat.go). Backs the death-pact
	// CheckCast port (spell_dk.cpp:989-1002), whose Lua predicate
	// applies the alive / undead-type / owner / distance legs.
	methods["GetControlledUnits"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil {
			return []any{[]any{}}, nil
		}
		out := make([]any, 0)
		for _, m := range s.server.controlledUnits(s.player.Map, s.player.InstanceID, s.playerGUID) {
			out = append(out, s.server.luaMotionCreature(m))
		}
		return []any{out}, nil
	}
	// GetAttackers is Unit::getAttackers (Unit.h): the units with
	// this unit as victim, as a Lua array of unit objects
	// (GUID-sorted; see attackersOf in pet_combat.go). Backs the
	// righteous-defense CheckCast port (spell_paladin.cpp:1888-1906).
	methods["GetAttackers"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil {
			return []any{[]any{}}, nil
		}
		out := make([]any, 0)
		for _, guid := range s.server.attackersOf(s.player.Map, s.player.InstanceID, s.playerGUID) {
			if obj := s.server.luaUnitObjectForGUID(s.player.Map, s.player.InstanceID, guid); obj != nil {
				out = append(out, obj)
			}
		}
		return []any{out}, nil
	}
	// GetAttackerForHelper is Unit::getAttackerForHelper
	// (Unit.cpp:5627-5647); see attackerForHelper in pet_combat.go.
	methods["GetAttackerForHelper"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil {
			return []any{nil}, nil
		}
		guid := s.server.attackerForHelper(s.player.Map, s.player.InstanceID, s.playerGUID)
		if guid == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.luaUnitObjectForGUID(s.player.Map, s.player.InstanceID, guid)}, nil
	}
	// IsOnVehicle is Unit::IsOnVehicle (UnitMethods.h): despite the doc
	// claiming bool, the Trinity arm pushes GetVehicle(), the Vehicle
	// object the unit rides (nil when not riding), so the Go arm pushes
	// the vehicle object too and Lua truthiness matches.
	methods["IsOnVehicle"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil || s.player.VehicleGUID == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.luaVehicleObject(s.player.Map, s.player.InstanceID, s.player.VehicleGUID)}, nil
	}
	// ExitVehicle is Unit::ExitVehicle (UnitMethods.h): the
	// Unit::ExitVehicle aura-strip leg (Unit.cpp:13165-13182) runs
	// first — the ride aura leaves the base, whose unapply runs
	// _ExitVehicle — and the session exitVehicle leg (vehicle.go)
	// below is the aura-less-board fallback, so a passenger seated
	// without a ride aura still exits. The _ExitVehicle body
	// (Unit.cpp:13184-13266) — seat removal, control release, and the
	// OnRemovePassenger vehicle event for creature bases, plus the
	// tail (Unit.cpp:13251-13266): the temporarily-unsummoned pet
	// resummon and the minion-base 1ms despawn ride exitVehicleTail
	// there. A player who rides nothing no-ops there, like C++.
	// EnterVehicle is Unit::EnterVehicle (Unit.cpp:13073-13078):
	// cast VEHICLE_SPELL_RIDE_HARDCODED (46598) on the base with
	// bp0 = seatId+1 (seat defaults -1, first available); the aura
	// apply leg boards through _EnterVehicle. Script player-boards
	// (e.g. Ignis slag pot) had no twin — only the creature bridge
	// and the packet handler boarded players.
	methods["EnterVehicle"] = func(ctx context.Context, args []any) ([]any, error) {
		if s == nil || s.player == nil {
			return nil, nil
		}
		if len(args) < 1 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		vehicleGUID := luaObjectGUID(args[0])
		if vehicleGUID == 0 {
			return nil, fmt.Errorf("argument 1 must be a unit")
		}
		seat := int8(-1)
		if len(args) > 1 {
			var err error
			seat, err = luaVehicleSeatArg(args, 1)
			if err != nil {
				return nil, err
			}
		}
		s.castSpellDirectWithBasePoints(ctx, wotlk.VehicleSpellRideHardcoded, vehicleGUID, []int32{int32(seat) + 1})
		return nil, nil
	}
	methods["ExitVehicle"] = func(ctx context.Context, _ []any) ([]any, error) {
		if s != nil && s.server != nil && s.player != nil && s.player.VehicleGUID != 0 {
			s.server.removeVehicleControlAuraFromBase(s.player.Map, s.player.InstanceID, s.player.VehicleGUID, s.playerGUID)
		}
		s.exitVehicle(ctx)
		return nil, nil
	}
	// GetTransport is Player::GetTransport (Player.h): the transport
	// the player rides, or nil. Go tracks the ride in
	// playerState.TransportGUID (movement.go) and the spawn in the
	// transport registry; MO-transport GUIDs (0xF120/0x1FC0) resolve
	// no gameobject (instance_hooks.go), so the bridge returns a
	// minimal Transport object — truthy exactly when the player
	// rides — carrying the spawn entry and GUID. A ride whose spawn
	// is not in the registry reads nil, the same miss the
	// gameobject twin would return.
	methods["GetTransport"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server == nil || s.player == nil || s.player.TransportGUID == 0 {
			return []any{nil}, nil
		}
		guid := s.player.TransportGUID
		return []any{s.server.luaTransportObject(guid)}, nil
	}
	// AddAura(spell) is Unit::AddAura(spell, this) (Unit.cpp:12262):
	// DBC duration and the same-caster TryRefresh merge, not the
	// fixed 30-minute replace.
	methods["AddAura"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.unitAddAuraSelf(spell)
		return nil, nil
	}
	// SetAuraStack(spell, target, stack) is Unit::SetAuraStack
	// (Unit.cpp:12308); the self-target form is wired (a player caster
	// on another unit has no caster-attributed funnel yet).
	methods["SetAuraStack"] = func(_ context.Context, args []any) ([]any, error) {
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
		if targetGUID := luaObjectGUID(args[1]); targetGUID == 0 || targetGUID == s.playerGUID {
			s.unitSetAuraStackSelf(spell, stack)
		}
		return nil, nil
	}
	// CastSpell(target, spellId[, triggered]) is Unit::CastSpell on the
	// player caster: the session cast path (castSpellDirect, the
	// triggered pipeline — TRIGGERED_FULL_MASK, SpellDefines.h:155), the
	// player twin of the creature CastSpell bridge. A nil/unknown target
	// falls back to the caster itself (the terestian/akilzon self-cast
	// arms); a non-triggered flag still rides the session path, whose
	// power/cast-time legs are unmodeled exactly like the rest of Go's
	// fire-and-forget cast model. SPELL_EFFECT_SUMMON (28) has no
	// session-path executor yet, so summon-effect casts fire the
	// SMSG_SPELL_GO visual but spawn nothing.
	methods["CastSpell"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("CastSpell requires a target and a spell id")
		}
		spellID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			targetGUID = state.GUID
		}
		s.castSpellDirect(ctx, spellID, targetGUID)
		return nil, nil
	}
	// CastCustomSpell(target, spellId[, triggered[, bp0[, bp1[,
	// bp2[, castItem[, originalCaster]]]]]]) is Unit::CastSpell with
	// CastSpellExtraArgs (UnitMethods.h:2449-2480) on the triggered
	// player funnel: only the supplied base points override (sparse
	// map), the castItem GUID rides as the item-cast attribution, and
	// the originalCaster arg is accepted but unmodeled — Go's funnel
	// has no original-caster slot, so the cast attributes to the player.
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
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			targetGUID = state.GUID
		}
		triggered := false
		if len(args) >= 3 {
			if b, ok := args[2].(bool); ok {
				triggered = b
			}
		}
		_ = triggered
		var castItemGUID uint64
		if len(args) >= 7 {
			castItemGUID = luaObjectGUID(args[6])
		}
		s.castSpellDirectWithOverrides(ctx, spellID, targetGUID, false, basePoints, castItemGUID, nil, 0)
		return nil, nil
	}
	// CastSpellWithRadiusMod(target, spellId, triggered, radiusMod) is
	// Unit::CastSpell with CastSpellExtraArgs carrying AddSpellMod(
	// SPELLVALUE_RADIUS_MOD, radiusMod) (Spell.cpp:7881: RadiusMod =
	// value/10000; applied at Spell.cpp:1194/1284 as radius *=
	// RadiusMod) on the player funnel: the session cast path
	// (castSpellDirectWithOverrides), the player twin of the creature
	// CastSpellWithRadiusMod bridge. The radiusMod arg is the raw C++
	// int32 mod value (10000 = 1.0x, unchanged radius); a non-positive
	// mod leaves the radius unmodified. A nil/unknown target falls
	// back to the caster itself (the terestian/akilzon self-cast
	// arms); the triggered arg is accepted but unmodeled — the player
	// funnel is triggered-only (CastCustomSpell precedent).
	methods["CastSpellWithRadiusMod"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 4 {
			return nil, fmt.Errorf("CastSpellWithRadiusMod requires a target, a spell id, triggered and a radius mod")
		}
		spellID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		triggered := false
		if b, ok := args[2].(bool); ok {
			triggered = b
		}
		_ = triggered
		mod, err := luaInt64Arg(args, 3)
		if err != nil {
			return nil, err
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			targetGUID = state.GUID
		}
		s.castSpellDirectWithOverrides(ctx, spellID, targetGUID, false, nil, 0, nil, float32(mod)/10000)
		return nil, nil
	}
	// CastSpellWithMaxTargets(target, spellId, triggered, maxTargets) is
	// Unit::CastSpell with CastSpellExtraArgs carrying AddSpellMod(
	// SPELLVALUE_MAX_TARGETS, maxTargets) (Spell.cpp:7883-7885: the
	// per-cast MaxAffectedTargets override, SpellInfo.cpp:853 default,
	// Spell.cpp:1207/1293 RandomResize cap) on the player funnel: the
	// session cast path (castSpellDirectWithOverrides), the player twin
	// of the creature CastSpellWithMaxTargets bridge. A non-positive
	// maxTargets leaves the DBC cap unmodified. The value rides the
	// pending field (the pendingLaunchCritChance precedent) so the
	// funnel signature stays untouched. A nil/unknown target falls
	// back to the caster itself (the terestian/akilzon self-cast
	// arms); the triggered arg is accepted but unmodeled — the player
	// funnel is triggered-only (CastCustomSpell precedent).
	methods["CastSpellWithMaxTargets"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 4 {
			return nil, fmt.Errorf("CastSpellWithMaxTargets requires a target, a spell id, triggered and a max targets value")
		}
		spellID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		triggered := false
		if b, ok := args[2].(bool); ok {
			triggered = b
		}
		_ = triggered
		maxTargets, err := luaInt64Arg(args, 3)
		if err != nil {
			return nil, err
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			targetGUID = state.GUID
		}
		s.pendingMaxTargets = int32(maxTargets)
		s.castSpellDirectWithOverrides(ctx, spellID, targetGUID, false, nil, 0, nil, 0)
		return nil, nil
	}
	// CastSpellAoF(x, y, z, spellId[, triggered]) is Unit::CastSpell at
	// a Position (UnitMethods.h:2493-2514) on the player funnel: the
	// coordinates seed the funnel's explicit destination (InitExplicit
	// Targets, Spell.cpp:700-712), kept for dest-explicit spells. Like
	// the existing player CastSpell, both triggered values ride the
	// triggered funnel — Go has no server-initiated cast-bar path for
	// players — so a non-triggered AoF still skips power/cast-time.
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
		dest := protocol.SpellTargetLocation{X: x, Y: y, Z: z}
		s.castSpellDirectWithOverrides(ctx, spellID, 0, false, nil, 0, &dest, 0)
		return nil, nil
	}
	// InterruptSpell(spellType[, delayed]) is Unit::InterruptSpell
	// (UnitMethods.h:2547-2570, Unit.cpp:3140-3172): MELEE is a no-op
	// (no melee spell slot), GENERIC cancels the cast-bar cast
	// (Executing gate inside), CHANNELED cancels the live channel,
	// AUTOREPEAT clears the auto-repeat slot with its cancel packet.
	// The delayed arg is moot — Go's cast has no DELAYED state.
	methods["InterruptSpell"] = func(_ context.Context, args []any) ([]any, error) {
		spellType, err := luaCastSpellTypeArg(args, 0)
		if err != nil {
			return nil, err
		}
		switch spellType {
		case 1:
			s.interruptCurrentCast()
		case 2:
			s.interruptCurrentChannel()
		case 3:
			s.cancelAutoRepeatOnInterrupt()
		}
		return nil, nil
	}
	// Attack(target[, meleeAttack]) is Unit::Attack
	// (UnitMethods.h:22-27, Unit.cpp:5650-5760) on the player attacker:
	// the gates (self/dead/mounted/GM/evading victim, unattackable
	// strip), the same-victim no-op, and the new-victim engage tail
	// live in luaUnitAttack (lua_unit_combat.go); a missing or
	// non-unit target errors, an unresolvable one (despawned creature,
	// offline player) reads false like a failed gate.
	methods["Attack"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("Attack requires a target")
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return nil, fmt.Errorf("Attack requires a target unit")
		}
		meleeAttack := luaOptionalBoolArg(args, 1, false)
		return []any{luaUnitAttack(ctx, luaUnitPlayerRef(s), targetGUID, meleeAttack)}, nil
	}
	// DealDamage(target, damage[, durabilityloss[, school[, spell]]])
	// is Unit::DealDamage (UnitMethods.h:2724-2857) on the player
	// attacker: flat damage for school 7, armor + absorb + resist for
	// a set school without a spell, the spell-info gate + spell log
	// for a set school with a spell, all through luaUnitDealDamage.
	// school > 7 is an arg error (Eluna's "valid SpellSchool
	// expected"); an unknown spell leg returns silently.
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
		luaUnitDealDamage(ctx, luaUnitPlayerRef(s), targetGUID, damage, durabilityLoss, school, spellID)
		return nil, nil
	}
	// DealHeal(target, spell, amount[, critical]) is Unit::DealHeal
	// (UnitMethods.h:2863-2892, Unit::HealBySpell Unit.cpp:6561) on
	// the player healer, through luaUnitDealHeal: unknown spells
	// return silently.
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
		luaUnitDealHeal(ctx, luaUnitPlayerRef(s), targetGUID, spellID, amount, critical)
		return nil, nil
	}
	// AttackStop is Unit::AttackStop (Unit.cpp:5763): the current
	// attack target is dropped and SMSG_ATTACK_STOP goes to the
	// visible set (the SetSanctuary twin's stop arm), returning
	// whether the player was attacking. Threat is untouched — C++
	// keeps the threat list — and the client selection is untouched:
	// the Go Attack twin never sets it.
	methods["AttackStop"] = func(_ context.Context, _ []any) ([]any, error) {
		victim := s.attackTarget
		if victim == 0 {
			return []any{false}, nil
		}
		s.attackTarget = 0
		// Unit::AttackStop (Unit.cpp:5778) interrupts CURRENT_MELEE_SPELL —
		// the queued on-next-swing spell never lands after a stop (the
		// opcode path already cancels it; see handleAttackStop).
		s.cancelNextSwingSpell()
		_ = s.sendAttackStop(victim, false)
		return []any{true}, nil
	}
	// GetVictim is Unit::GetVictim (UnitMethods.h:759): the player's
	// current attack target, resolved like the session-creature
	// twin (player session first, then the session-creature
	// constructor), nil when not attacking or unresolvable.
	methods["GetVictim"] = func(ctx context.Context, _ []any) ([]any, error) {
		if s.attackTarget == 0 {
			return []any{nil}, nil
		}
		if player := s.server.findPlayer(s.attackTarget); player != nil {
			return []any{player}, nil
		}
		if creature := s.luaCreature(ctx, s.attackTarget); creature != nil {
			return []any{creature}, nil
		}
		return []any{nil}, nil
	}
	// SelectNearbyTarget([exclude[, dist]]) is Unit::SelectNearbyTarget
	// (Unit.cpp:10811-10840, Unit.h:826: exclude defaults to nullptr,
	// dist to NOMINAL_MELEE_RANGE 5.0f, ObjectDefines.h:42) over the
	// session twin (procs.go selectNearbyTarget): a uniform random
	// alive unfriendly unit in range (neutrals count), minus the
	// current victim and the exclude, minus non-LoS targets, totems,
	// spirit services and critters, with no attackable filter; nil
	// when nothing qualifies. Backs the Sweeping Strikes
	// (spell_warrior.cpp:981) and Blade Flurry (spell_rogue.cpp:79)
	// CheckProc ports, whose actor is the aura holder on this surface.
	methods["SelectNearbyTarget"] = func(ctx context.Context, args []any) ([]any, error) {
		var excludeGUID uint64
		if len(args) > 0 && args[0] != nil {
			excludeGUID = luaObjectGUID(args[0])
		}
		dist, err := luaOptionalFloat32Arg(args, 1, 5)
		if err != nil {
			return nil, err
		}
		guid, ok := s.selectNearbyTarget(ctx, excludeGUID, dist)
		if !ok || s.server == nil {
			return []any{nil}, nil
		}
		return []any{s.server.luaUnitObjectForGUID(state.Map, state.InstanceID, guid)}, nil
	}
	// GetOwner is WorldObject::GetOwner (Object.cpp:2203-2206,
	// UnitMethods.h:596): ObjectAccessor::GetUnit on the
	// UNIT_FIELD_SUMMONEDBY read (state.SummonedByGUID, the
	// SetOwnerGUID write target) — the owner unit (player or
	// creature) on the SAME map/instance, nil cross-map/unowned/gone.
	methods["GetOwner"] = luaNoArgs(func() any {
		if state.SummonedByGUID == 0 {
			return nil
		}
		return s.server.luaUnitObjectForGUIDSameMap(state.Map, state.InstanceID, state.SummonedByGUID)
	})
	// GetTotem(slot) is the m_SummonSlot totem-slot read (Unit.h): Go's
	// TotemSlots are 0..3 (Fire/Earth/Water/Air, totems.go), where C++
	// SUMMON_SLOT_TOTEM_FIRE..AIR are 1..4 (PET is 0). A live totem
	// resolves to its creature object; an empty slot, or a despawned
	// totem, reads nil. The totem-slot bridge the spell_shaman.lua header
	// called missing (sentry totem, totemic mastery).
	methods["GetTotem"] = func(_ context.Context, args []any) ([]any, error) {
		slot, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if slot >= 4 || state.TotemSlots[slot] == 0 || s.server == nil {
			return []any{nil}, nil
		}
		if obj := s.server.luaUnitObjectForGUID(state.Map, state.InstanceID, state.TotemSlots[slot]); obj != nil {
			return []any{obj}, nil
		}
		return []any{nil}, nil
	}
	// GetGuardianPet is Unit::GetGuardianPet (Unit.cpp:6023-6036): the
	// m_SummonSlot[SUMMON_SLOT_PET] creature when it carries
	// UNIT_MASK_GUARDIAN (the motion IsGuardian flag), else nil. A
	// despawned or non-guardian pet reads nil (the GetTotem
	// precedent); unlike C++, a stale PetGUID is not cleared. Backs
	// the masters-call DoCheckCast port (spell_hunter.cpp:838-869).
	methods["GetGuardianPet"] = luaNoArgs(func() any {
		if state.PetGUID == 0 || s.server == nil {
			return nil
		}
		motion := s.server.findCreatureMotion(state.Map, state.InstanceID, state.PetGUID)
		if motion == nil || !motion.IsGuardian {
			return nil
		}
		return s.server.luaMotionCreature(motion)
	})
	// GetSpellMaxRangeForTarget is WorldObject::GetSpellMaxRangeForTarget
	// (Object.cpp:2277-2303) via spellRangeBounds (Spell::GetMinMaxRange,
	// Spell.cpp:6584-6630): the DBC range pair selected by caster-vs-target
	// hostility plus the combat-reach, SPELLMOD_RANGE and moving-target
	// terms — the same inputs validateSpellRange passes, so the Lua read
	// matches the engine's own range gate. Backs the fire-nova CheckCast
	// port (spell_shaman.cpp:626-641). An unknown spell or range row, or
	// an unresolvable target, reads nil and the caller passes through
	// like the engine's unresolvable-target arm.
	methods["GetSpellMaxRangeForTarget"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("GetSpellMaxRangeForTarget requires a target and a spell id")
		}
		targetGUID := luaObjectGUID(args[0])
		if s.server == nil || s.server.Data == nil {
			return []any{nil}, nil
		}
		spellID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		spell, ok, err := s.server.Data.Spell(spellID)
		if err != nil || !ok {
			return []any{nil}, nil
		}
		rangeEntry, ok, _ := s.server.Data.SpellRange(spell.RangeIndex)
		if !ok {
			return []any{float64(0)}, nil
		}
		if targetGUID == 0 {
			return []any{float64(rangeEntry.MaxFriendly)}, nil
		}
		tgt, ok := s.getCombatTarget(ctx, targetGUID)
		if !ok {
			return []any{float64(rangeEntry.MaxFriendly)}, nil
		}
		if s.spellRangeTargetHostile(targetGUID, tgt) {
			return []any{float64(rangeEntry.MaxHostile)}, nil
		}
		return []any{float64(rangeEntry.MaxFriendly)}, nil
	}
	// IsCharmed is Unit::IsCharmed (UnitMethods.h:376): the
	// UNIT_FIELD_CHARMEDBY read (playerState.CharmerGUID).
	methods["IsCharmed"] = luaNoArgs(func() any { return state.CharmerGUID != 0 })
	// GetFaction is Unit::GetFaction (UnitMethods.h:1222): the
	// UNIT_FIELD_FACTIONTEMPLATE read, which sendPlayerUpdate
	// already broadcasts from the same source — the live faction
	// aura, else a SetFaction/SetFactionForRace override, else the
	// race row.
	methods["GetFaction"] = luaNoArgs(func() any { return s.effectiveFactionTemplate(state.Race) })
	// SetFaction is Unit::SetFaction (UnitMethods.h:1553): the
	// UNIT_FIELD_FACTIONTEMPLATE write, stored as the session-only
	// FactionOverride (player_state.go) so GetFaction reads it back
	// and sendPlayerUpdate broadcasts it. A direct override beats a
	// SetFactionForRace override; a live faction aura still wins.
	methods["SetFaction"] = func(_ context.Context, args []any) ([]any, error) {
		faction, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		state.FactionOverride = faction
		state.FactionOverrideSet = true
		s.sendPlayerUpdate()
		return nil, nil
	}
	// Mount is Unit::Mount (Unit.cpp:8310) through playerMount
	// (taxi.go): the UNIT_FIELD_MOUNTDISPLAYID write under C++'s
	// `if (mount)` gate, the flag/collision update, the pet and
	// charmed-NPC legs, and the AURA_INTERRUPT_FLAG_MOUNT strip; the
	// vehicle-kit leg is N/A (Eluna passes no vehicle id).
	methods["Mount"] = func(ctx context.Context, args []any) ([]any, error) {
		displayID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.playerMount(ctx, displayID)
		return nil, nil
	}
	// Dismount is LuaUnit::Dismount (UnitMethods.h:2020-2028): the
	// IsMounted early return, Unit::Dismount's legs through
	// playerDismount (display/flag clear, SMSG_DISMOUNT, vehicle-kit
	// drop, NOT_MOUNTED strip, pet/charm legs), then
	// RemoveAurasByType(SPELL_AURA_MOUNTED).
	methods["Dismount"] = func(_ context.Context, _ []any) ([]any, error) {
		if !s.isPlayerMounted() {
			return nil, nil
		}
		s.playerDismount()
		for _, aura := range s.loadedAuras() {
			if aura != nil && s.server.auraHasEffectType(aura, spellAuraMounted) {
				s.removeAura(aura.SpellID)
			}
		}
		return nil, nil
	}
	// SetDisplayId is Unit::SetDisplayId (UnitMethods.h:1742): the
	// UNIT_FIELD_DISPLAYID write. Go reads the live display from
	// the transform slot (playerLuaDisplayID), so the write lands
	// there and sendPlayerUpdate broadcasts it; DeMorph clears it.
	// DELTA: a 0 display reads back as the race display, not 0 —
	// 0 is the transform-unset sentinel.
	methods["SetDisplayId"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		state.TransformDisplayID = id
		state.TransformDisplayIDSet = true
		s.setPlayerDisplayGender(context.Background(), state, id)
		s.sendPlayerUpdate()
		return nil, nil
	}
	// SetLevel is Unit::SetLevel (UnitMethods.h:1569) for players:
	// Player::GiveLevel (Player.cpp) as a single jump, not the
	// stepwise XP-gain path — the level write, the stat rebuild
	// (UpdateAllStats), the talent reset (InitTalentForLevel drops
	// the script override, the applyLevelUp leg), the skill-max
	// bump, one SMSG_LEVELUP_INFO (the applyLevelUp packet shape),
	// one level-reward mail on increase, and the level-changed
	// hook. Eluna zeroes XP after GiveLevel even on a same-level
	// call. DELTA: levels clamp to defaultMaxPlayerLevel (the
	// handleCharacterLevel cap — Go models no higher levels) and
	// the glyph/taxi-init legs have no Go bridge.
	methods["SetLevel"] = func(ctx context.Context, args []any) ([]any, error) {
		level, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if level < 1 {
			return nil, fmt.Errorf("SetLevel requires a level of at least 1")
		}
		if level > defaultMaxPlayerLevel {
			level = defaultMaxPlayerLevel
		}
		oldLevel := state.Level
		state.XP = 0
		if level != uint32(oldLevel) {
			oldHP, oldMana := state.MaxHealth, state.MaxPowers[0]
			oldStats := state.Stats
			state.Level = uint8(level)
			state.FreeTalentPointsOverrideSet = false
			_ = s.calculatePlayerStats(ctx, state)
			for i := range state.Skills {
				maxSkill := uint16(state.Level) * 5
				if state.Skills[i].Max < maxSkill && state.Skills[i].Max > 0 {
					state.Skills[i].Max = maxSkill
				}
			}
			healthDelta := uint32(0)
			if state.MaxHealth > oldHP {
				healthDelta = state.MaxHealth - oldHP
			}
			manaDelta := uint32(0)
			if state.MaxPowers[0] > oldMana {
				manaDelta = state.MaxPowers[0] - oldMana
			}
			levelPacket := protocol.NewBuffer(56)
			levelPacket.WriteU32(uint32(state.Level))
			levelPacket.WriteU32(healthDelta)
			levelPacket.WriteU32(manaDelta)
			for i := 1; i < 7; i++ {
				levelPacket.WriteU32(0)
			}
			for i := 0; i < 5; i++ {
				statDelta := uint32(0)
				if state.Stats[i] > oldStats[i] {
					statDelta = state.Stats[i] - oldStats[i]
				}
				levelPacket.WriteU32(statDelta)
			}
			_ = s.write(uint16(protocol.OpcodeSMSG_LEVELUP_INFO), levelPacket.Bytes(), true)
			if level > uint32(oldLevel) {
				s.sendLevelUpMail(ctx, state.Level)
			}
			if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET level = ?, xp = ? WHERE guid = ?", state.Level, state.XP, s.playerGUID)
			}
			s.fireLevelChangedHook(ctx, oldLevel)
		}
		s.sendPlayerUpdate()
		return nil, nil
	}
	// SetMaxHealth is Unit::SetMaxHealth (UnitMethods.h:1605): the
	// UNIT_FIELD_MAXHEALTH write, with the 0-to-1 clamp and the
	// current-health clamp of the handler twin, broadcast through
	// sendPlayerUpdate (which sends the aura-modulated max).
	methods["SetMaxHealth"] = func(_ context.Context, args []any) ([]any, error) {
		maxHealth, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if maxHealth == 0 {
			maxHealth = 1
		}
		state.MaxHealth = maxHealth
		if state.Health > maxHealth {
			state.Health = playerSetHealthGuard(state.Health, state.PlayerFlags&playerFlagGhost != 0, maxHealth)
		}
		s.sendPlayerUpdate()
		return nil, nil
	}
	// SetPower is Unit::SetPower (Unit.cpp:9616) via Eluna
	// (UnitMethods.h:1632): (amount, type = -1). The -1 leg is the
	// PowerSelectorHelper current-power read (playerPowerType, the
	// form-aware type — not GetPower's class default); the unchanged
	// early-return precedes the clamp (Unit.cpp:9618-9623), and the
	// write broadcasts via sendPlayerUpdate + SMSG_POWER_UPDATE to
	// self and the visible set (Unit.cpp:9625-9629).
	methods["SetPower"] = func(_ context.Context, args []any) ([]any, error) {
		amt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		power := int(playerPowerType(state))
		if len(args) >= 2 && args[1] != nil {
			value, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if value < -1 || value >= 7 {
				return nil, fmt.Errorf("power type %d is invalid", value)
			}
			if value >= 0 {
				power = int(value)
			}
		}
		if state.Powers[power] == amt {
			return nil, nil
		}
		if amt > state.MaxPowers[power] {
			amt = state.MaxPowers[power]
		}
		state.Powers[power] = amt
		s.sendPlayerUpdate()
		s.sendPlayerPowerUpdate(uint32(power), amt)
		return nil, nil
	}
	// ModifyPower is Unit::ModifyPower (UnitMethods.h:1662):
	// (delta, type = -1), the same current-power default as
	// SetPower, clamped to 0..max like the handler twin. C++ pushes
	// no return value, so this returns none (the handler twin's
	// returned signed gain is a handler-side extra).
	methods["ModifyPower"] = func(_ context.Context, args []any) ([]any, error) {
		delta, err := luaInt64Arg(args, 0)
		if err != nil {
			return nil, err
		}
		power := int(playerPowerType(state))
		if len(args) >= 2 && args[1] != nil {
			value, err := luaInt64Arg(args, 1)
			if err != nil {
				return nil, err
			}
			if value < -1 || value >= 7 {
				return nil, fmt.Errorf("power type %d is invalid", value)
			}
			if value >= 0 {
				power = int(value)
			}
		}
		next := int64(state.Powers[power]) + delta
		if next < 0 {
			next = 0
		}
		if next > int64(state.MaxPowers[power]) {
			next = int64(state.MaxPowers[power])
		}
		changed := uint32(next) != state.Powers[power]
		state.Powers[power] = uint32(next)
		if changed {
			s.sendPlayerUpdate()
			s.sendPlayerPowerUpdate(uint32(power), uint32(next))
		}
		return nil, nil
	}
	// EnergizeBySpell is Unit::EnergizeBySpell (Unit.cpp:6584-6596)
	// self-form: (spellId, amount, powerType) — the Restoration
	// PeriodicTick shape (target->EnergizeBySpell(target, GetId(),
	// mana, POWER_MANA), spell_generic.cpp:2902), so caster and
	// victim are both this player. An unknown spell id is a no-op
	// (the GetSpellInfo null leg, Unit.cpp:6586). C++ order: the
	// energize log goes out BEFORE ModifyPower (SendEnergizeSpellLog,
	// :6592-6593 "needs to be called after sending spell log"), the
	// power apply clamps (applySpellEnergize/adjustSpellPower), and
	// the threat forward (amount/2, ignoreModifiers=true) rides
	// distributeHealingThreat last — the energizeBySpellTail legs
	// split around the apply to keep that order.
	methods["EnergizeBySpell"] = func(ctx context.Context, args []any) ([]any, error) {
		spellID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		amount, err := luaInt32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		powerType, err := luaUint32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		if powerType >= 7 {
			return nil, fmt.Errorf("power type %d is invalid", powerType)
		}
		if s.server == nil || s.server.Data == nil {
			return nil, nil
		}
		if _, found, err := s.server.Data.Spell(spellID); err != nil || !found {
			return nil, nil
		}
		logPkt := buildSpellEnergizeLog(s.playerGUID, s.playerGUID, spellID, powerType, amount)
		_ = s.write(uint16(protocol.OpcodeSMSG_SPELLENERGIZELOG), logPkt, true)
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELLENERGIZELOG), logPkt, state.Map, state.InstanceID, state.X, state.Y, state.Z, s)
		s.applySpellEnergize(ctx, s.playerGUID, int32(powerType), amount)
		if amount > 0 {
			s.server.distributeHealingThreat(ctx, s.playerGUID, s.playerGUID, uint32(amount), true, spellID)
		}
		return nil, nil
	}
	// SetMaxPower is Unit::SetMaxPower (Unit.cpp:9654-9678) via Eluna
	// (UnitMethods.h:1692): (type = -1, amount). A nil type reads the
	// current power; a missing amount errors, matching C++'s
	// required third argument. When the new max drops below the current
	// power, SetPower clamps the current down (Unit.cpp:9676-9677).
	// Powers 0-6 are valid; runic power (6) is a real player power.
	methods["SetMaxPower"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("SetMaxPower requires a power type and amount")
		}
		power := int(playerPowerType(state))
		if args[0] != nil {
			value, err := luaInt64Arg(args, 0)
			if err != nil {
				return nil, err
			}
			if value < -1 || value >= 7 {
				return nil, fmt.Errorf("power type %d is invalid", value)
			}
			if value >= 0 {
				power = int(value)
			}
		}
		amt, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		state.MaxPowers[power] = amt
		clamped := false
		if state.Powers[power] > amt {
			state.Powers[power] = amt
			clamped = true
		}
		s.sendPlayerUpdate()
		if clamped {
			s.sendPlayerPowerUpdate(uint32(power), amt)
		}
		return nil, nil
	}
	// SetPowerType is Unit::SetPowerType (Unit.cpp:5523-5569) via
	// Eluna (UnitMethods.h:1721): the early return on an unchanged
	// type, then a session-only PowerTypeOverride read back by
	// playerPowerType (and therefore by GetPowerType, SetPower's
	// -1 default and sendPlayerUpdate), the FactionOverride
	// precedent. The max legs follow GetCreatePowerValue
	// (Unit.cpp:9679-9701): ENERGY 100, RAGE/RUNIC 1000,
	// FOCUS/HAPPINESS/RUNE 0; MANA keeps its banked max (Player::
	// UpdateMaxPower's intellect/modifier recompute is unmodeled).
	// The current-power legs follow the C++ switch: RAGE resets to
	// 0, FOCUS fills to its max (0), every other type keeps its own
	// stored value, clamped to the new max (SetMaxPower,
	// Unit.cpp:9675-9676). A shapeshift form change clears the override
	// (C++ UpdateDisplayPower re-derives the type).
	methods["SetPowerType"] = func(_ context.Context, args []any) ([]any, error) {
		value, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if value >= 7 {
			return nil, fmt.Errorf("power type %d is invalid", value)
		}
		power := int(value)
		if int(playerPowerType(state)) == power {
			return nil, nil
		}
		state.PowerTypeOverride = uint8(power)
		state.PowerTypeOverrideSet = true
		switch power {
		case 3: // POWER_ENERGY
			state.MaxPowers[power] = 100
		case 1: // POWER_RAGE
			state.MaxPowers[power] = 1000
			state.Powers[power] = 0
		case 2: // POWER_FOCUS
			state.MaxPowers[power] = 0
			state.Powers[power] = 0
		case 4: // POWER_HAPPINESS
			state.MaxPowers[power] = 0
		case 5: // POWER_RUNE
			state.MaxPowers[power] = 0
		case 6: // POWER_RUNIC_POWER
			state.MaxPowers[power] = 1000
		}
		if state.Powers[power] > state.MaxPowers[power] {
			state.Powers[power] = state.MaxPowers[power]
		}
		s.sendPlayerUpdate()
		return nil, nil
	}
	// SetRooted is Unit::SetRooted (UnitMethods.h:1932-1941):
	// SetControlled(apply, UNIT_STATE_ROOT), defaulting to true
	// like C++'s default argument, through the dispatch
	// (unit_control.go): the ROOT state bit, the stunned skip on
	// apply (the bit still sets; ApplyControlStatesIfNeeded installs
	// the body when the stun leaves), and the MOD_ROOT aura / vehicle
	// re-checks on clear. The rootedByScript marker is set ahead of
	// the dispatch so a script root applied while stunned survives
	// the stun's unroot leg (setStunnedPlayer's gate); the dispatch
	// remove clears the marker with the bit.
	methods["SetRooted"] = func(_ context.Context, args []any) ([]any, error) {
		apply := luaOptionalBoolArg(args, 0, true)
		if apply {
			s.rootedByScript = true
		}
		s.setControlledPlayer(apply, unitStateRoot)
		return nil, nil
	}
	// RemoveAllAuras is Unit::RemoveAllAuras (Unit.cpp:4282): every
	// live player aura removed through the removeAura funnel, plus
	// the owned half via the leave-world sweep (talents and racials
	// are not Go auras, so the Eluna caution about them does not
	// apply here). C++ re-sweeps up to 50 times for auras re-applied
	// by their own remove handlers; removeAllPlayerAuras does the
	// same.
	methods["RemoveAllAuras"] = func(_ context.Context, _ []any) ([]any, error) {
		s.removeAllPlayerAuras()
		return nil, nil
	}
	// Kill is Unit::Kill (UnitMethods.h:2899, Unit.cpp:11153): the
	// killer is this player, the target is the argument — not a
	// self-kill primitive. C++ sets JUST_DIED directly after the
	// reward/proc legs, never through DealDamage, so the twin
	// follows the in-tree lethal paths per victim kind. A player
	// victim takes the combat.go lethal sequence (health zeroed,
	// update sent, gated honorable-kill credit, killPlayer as the
	// death-state tail with the caller's durability-loss flag, then
	// the PvP kill hook); an already-dead victim is the C++ early
	// return. A creature victim takes the DealDamage funnel at its
	// full current health, which runs the lethal creature-death
	// chain (tap, lootable flag, onCreatureKilled, kill hook).
	// DELTA: the creature leg can be soaked by absorb shields where
	// C++ Kill ignores them — the handler twin's insta-kill takes a
	// creatureMotion killer, which a player cannot supply.
	methods["Kill"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("Kill requires a target")
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 {
			return nil, fmt.Errorf("Kill requires a target unit")
		}
		durLoss := luaOptionalBoolArg(args, 1, true)
		if victimSess := s.server.findSessionByGUID(targetGUID); victimSess != nil && victimSess.player != nil {
			if victimSess.player.Health == 0 {
				return nil, nil
			}
			victimSess.player.Health = 0
			victimSess.sendPlayerUpdate()
			s.server.creditHonorableKill(s, victimSess)
			victimSess.killPlayer(ctx, s, true, durLoss)
			s.server.firePVPKillHook(ctx, s, victimSess)
			// Eluna CREATURE_EVENT_ON_TARGET_DIED (3) + SmartAI KILL:
			// C++ Unit::Kill pet arm — attacker is the player, so only
			// the attacker's live pet gets KilledUnit(victim)
			// (Unit.cpp:11324-11335), like the melee/spell sites.
			if pet := s.livePetMotion(); pet != nil {
				s.server.fireCreatureTargetDied(ctx, pet, victimSess.luaPlayer())
				s.server.smartKilledUnit(ctx, pet, victimSess.playerGUID)
			}
			return nil, nil
		}
		ref, ok := s.server.luaUnitRef(targetGUID, state.Map, state.InstanceID)
		if !ok {
			return nil, nil
		}
		if ref.snapshot().health == 0 {
			return nil, nil
		}
		luaUnitDealDamage(ctx, luaUnitPlayerRef(s), targetGUID, ref.snapshot().health, durLoss, 7, 0)
		return nil, nil
	}
	// GetCurrentSpell(spellType) is Unit::GetCurrentSpell
	// (UnitMethods.h:785-792): the live Spell object for the slot, nil
	// when empty. GENERIC reads the cast-bar cast, CHANNELED the live
	// channel, AUTOREPEAT the auto-repeat spell, MELEE nil.
	methods["GetCurrentSpell"] = func(_ context.Context, args []any) ([]any, error) {
		spellType, err := luaCastSpellTypeArg(args, 0)
		if err != nil {
			return nil, err
		}
		s.castMu.Lock()
		active := s.activeCast
		channel := s.activeChannel
		autoRepeat := s.autoRepeatSpell
		autoTarget := s.autoRepeatTarget
		s.castMu.Unlock()
		var spellID uint32
		var castTimeMs int32
		var targetGUID uint64
		switch spellType {
		case 1:
			if active == nil || active.Cancelled {
				return []any{nil}, nil
			}
			spellID, castTimeMs, targetGUID = active.SpellID, int32(active.CastTimeMs), active.Target.UnitGUID
		case 2:
			if channel == nil || channel.Stopped {
				return []any{nil}, nil
			}
			spellID, targetGUID = channel.SpellID, channel.TargetGUID
			// Unit::GetCurrentSpellCastTime (Unit.cpp:3235-3240) returns
			// the frozen m_casttime — the modded value stamped at
			// startChannel — not the raw DBC base. Triggered channels
			// pass 0 to startChannel, so the DBC base is the fallback
			// there (C++ still calc's a cast time for them).
			castTimeMs = int32(channel.CastTimeMs)
			if castTimeMs == 0 && s.server != nil {
				castTimeMs = int32(s.server.aiSpellCastTimeMs(channel.Spell))
			}
		case 3:
			if autoRepeat == 0 {
				return []any{nil}, nil
			}
			spellID, targetGUID = autoRepeat, autoTarget
		default:
			return []any{nil}, nil
		}
		if s.server == nil || s.server.Data == nil {
			return []any{nil}, nil
		}
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found {
			return []any{nil}, nil
		}
		return []any{s.luaSpellObject(spellObjectParams{spell: spell, castTimeMs: castTimeMs, targetGUID: targetGUID})}, nil
	}
	// SendCastResult(spellID, result) is the Spell::SendCastResult twin
	// (Spell.cpp): SMSG_CAST_FAILED with castID 0 for this player, the
	// spell id, and the result's extended payload. Backs the soulwell
	// already-has-stone arm (go_scripts.cpp:553-556,
	// SPELL_FAILED_TOO_MANY_OF_ITEM = 129, SharedDefines.h:1111).
	methods["SendCastResult"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("SendCastResult requires a spell id and a result")
		}
		spellID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		result, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		s.sendCastResult(ctx, spellID, uint8(result))
		return nil, nil
	}
	// SendEquipError(err, item) is Player::SendEquipError (Player.cpp):
	// SMSG_INVENTORY_CHANGE_FAILURE with the InventoryResult code and
	// the item GUID (ItemDefines.h). The item argument is the Lua item
	// object (its GUID field) or a raw GUID; a missing item sends the
	// code with a zero GUID. Backs the World item_scripts
	// only-for-flight block (item_scripts.cpp:76,
	// EQUIP_ERR_CANT_DO_RIGHT_NOW = 39, ItemDefines.h:65). Note the
	// engine's OnUse tail sends EQUIP_ERR_NONE (59) itself whenever a
	// Lua handler blocks the use (items.go), the Eluna::OnUse tail twin
	// — the script's own 39 is sent first, exactly as in C++.
	methods["SendEquipError"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("SendEquipError requires an error code and an item")
		}
		errCode, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.sendEquipError(uint8(errCode), luaObjectGUID(args[1]))
		return nil, nil
	}
	// GetSpellEffectItemType(spellID, effectIndex) is the
	// sSpellMgr->GetSpellInfo(spell)->Effects[i].ItemType read: the DBC
	// Spell.dbc effect row's created-item entry, 0 when the spell or the
	// effect index is missing. Backs the soulwell _stoneId derivation
	// (go_scripts.cpp:534, EFFECT_0).
	methods["GetSpellEffectItemType"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("GetSpellEffectItemType requires a spell id and an effect index")
		}
		spellID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		index, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if s.server == nil || s.server.Data == nil {
			return []any{uint32(0)}, nil
		}
		spell, ok, err := s.server.Data.Spell(spellID)
		if err != nil || !ok || int(index) >= len(spell.Effects) {
			return []any{uint32(0)}, nil
		}
		return []any{spell.Effects[index].ItemType}, nil
	}
	// RemoveAura(spell[, mode]) is Unit::RemoveAurasDueToSpell
	// (Unit.cpp:3910): the optional mode is the AuraRemoveMode
	// (SpellAuraDefines.h:61-69) the removal carries — 4 is
	// AURA_REMOVE_BY_EXPIRE, which the halion-marks OnRemove leg
	// gates on. Omitted, it removes with AURA_REMOVE_BY_DEFAULT,
	// the pre-existing behaviour.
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
		s.removeAuraWithMode(spell, mode)
		return nil, nil
	}
	// RemoveAuraFromStack(spellId[, casterGUID]) is Unit::RemoveAuraFromStack
	// (Unit.cpp:3919) for players: the session twin of the handler-creature
	// method (lua_creature_events.go). The caster GUID is honored — a
	// mismatched caster leaves the aura untouched and reports not gone.
	// Backs the gaseous bloat periodic arm
	// (boss_professor_putricide.cpp:815-826).
	methods["RemoveAuraFromStack"] = func(_ context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		var casterGUID uint64
		if len(args) >= 2 {
			casterGUID = luaObjectGUID(args[1])
		}
		return []any{s.removePlayerAuraFromStack(spell, casterGUID)}, nil
	}
	// RemoveAurasByType is Unit::RemoveAurasByType (Unit.cpp:4067) for
	// players: every live engine-applied aura whose stored AuraType
	// matches is removed via the session removeAurasByType funnel
	// (spells.go), the player twin of the handler-creature method
	// (lua_creature_events.go). Backs the Vanish apply arm
	// (spell_rogue.cpp:1188, SPELL_AURA_MOD_STALKED).
	methods["RemoveAurasByType"] = func(_ context.Context, args []any) ([]any, error) {
		auraType, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.removeAurasByType(auraType)
		return nil, nil
	}
	// RemoveMovementImpairingAuras is Unit::RemoveMovementImpairingAuras
	// (Unit.cpp:4193-4213): withRoot=true also drops root-mechanic auras,
	// withRoot=false drops snare-mechanic auras only (Demonic Circle:
	// Teleport 48020 passes false). The per-effect snare amount-zeroing
	// leg has no model — same documented residual as the session helper.
	methods["RemoveMovementImpairingAuras"] = func(ctx context.Context, args []any) ([]any, error) {
		withRoot := false
		if len(args) >= 1 {
			if b, ok := args[0].(bool); ok {
				withRoot = b
			}
		}
		s.removeTargetMovementImpairingAuras(ctx, s.playerGUID, withRoot)
		return nil, nil
	}
	methods["SetCoinage"] = func(ctx context.Context, args []any) ([]any, error) {
		money, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		state.Money = money
		_, err = s.server.CharactersStore.DB.Exec("UPDATE characters SET money = ? WHERE guid = ?", money, state.GUID)
		s.questMoneyChanged(ctx)
		return nil, err
	}
	methods["ModifyMoney"] = func(ctx context.Context, args []any) ([]any, error) {
		delta, err := luaInt64Arg(args, 0)
		if err != nil {
			return nil, err
		}
		// Eluna Player:ModifyMoney is Player::ModifyMoney (Player.cpp:22821):
		// the money-change hook runs first and may rewrite the delta, and
		// a gain past MAX_MONEY_AMOUNT fails instead of clamping.
		clamped := delta
		if clamped > math.MaxInt32 {
			clamped = math.MaxInt32
		} else if clamped < math.MinInt32 {
			clamped = math.MinInt32
		}
		ok := s.modifyPlayerMoney(ctx, int32(clamped))
		_, err = s.server.CharactersStore.DB.Exec("UPDATE characters SET money = ? WHERE guid = ?", state.Money, state.GUID)
		s.questMoneyChanged(ctx)
		// Eluna Player:ModifyMoney is Player::ModifyMoney, whose SetMoney
		// leg fires HIGHEST_GOLD_VALUE_OWNED on the new balance as a
		// max-raise (PROGRESS_HIGHEST, AchievementMgr.cpp:1042-1043);
		// on a rejected gain ModifyMoney never reaches SetMoney, so the
		// criteria fires only on success.
		if ok {
			s.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, state.Money)
		}
		return []any{ok}, err
	}
	// Player:GetHonorPoints/GetArenaPoints/SetHonorPoints/SetArenaPoints/
	// ModifyHonorPoints/ModifyArenaPoints (PlayerMethods.h:806-821,
	// 1933-1948, 2160-2178; Player.cpp:7051-7091). The getters read the
	// PLAYER_FIELD_HONOR_CURRENCY / PLAYER_FIELD_ARENA_CURRENCY twins
	// (TotalHonorPoints / ArenaPoints, the same fields the values-update
	// builder broadcasts). The setters cap at CONFIG_MAX_HONOR_POINTS /
	// CONFIG_MAX_ARENA_POINTS and add the known currency when the capped
	// value is nonzero; the modifiers floor at 0 and then run the setter,
	// so the cap applies to them too. Persistence follows the SetCoinage /
	// .modify precedent (immediate characters UPDATE + values-update
	// broadcast); C++ persists via the player save instead, so a crash
	// between the Lua call and the next save loses nothing here that C++
	// would have kept.
	setHonorPoints := func(value uint32) {
		maxPoints := uint32(75000)
		if s.server != nil && s.server.Config.MaxHonorPoints > 0 {
			maxPoints = s.server.Config.MaxHonorPoints
		}
		if value > maxPoints {
			value = maxPoints
		}
		state.TotalHonorPoints = value
		if value > 0 {
			s.addKnownCurrency(state, itemHonorPointsID)
		}
	}
	setArenaPoints := func(value uint32) {
		maxPoints := uint32(10000)
		if s.server != nil && s.server.Config.MaxArenaPoints > 0 {
			maxPoints = s.server.Config.MaxArenaPoints
		}
		if value > maxPoints {
			value = maxPoints
		}
		state.ArenaPoints = value
		if value > 0 {
			s.addKnownCurrency(state, itemArenaPointsID)
		}
	}
	methods["GetHonorPoints"] = luaNoArgs(func() any { return state.TotalHonorPoints })
	methods["GetArenaPoints"] = luaNoArgs(func() any { return state.ArenaPoints })
	methods["SetHonorPoints"] = func(ctx context.Context, args []any) ([]any, error) {
		value, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		setHonorPoints(value)
		s.persistHonorFields(ctx)
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	methods["SetArenaPoints"] = func(ctx context.Context, args []any) ([]any, error) {
		value, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		setArenaPoints(value)
		if chars := s.server.CharactersStore; chars != nil && chars.DB != nil {
			_, _ = chars.DB.ExecContext(ctx, "UPDATE characters SET arenaPoints = ? WHERE guid = ?", state.ArenaPoints, state.GUID)
		}
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	methods["ModifyHonorPoints"] = func(ctx context.Context, args []any) ([]any, error) {
		delta, err := luaInt64Arg(args, 0)
		if err != nil || delta > math.MaxInt32 || delta < math.MinInt32 {
			if err == nil {
				err = fmt.Errorf("argument 1 must be int32")
			}
			return nil, err
		}
		value := int64(state.TotalHonorPoints) + delta
		if value < 0 {
			value = 0
		}
		setHonorPoints(uint32(value))
		s.persistHonorFields(ctx)
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	methods["ModifyArenaPoints"] = func(ctx context.Context, args []any) ([]any, error) {
		delta, err := luaInt64Arg(args, 0)
		if err != nil || delta > math.MaxInt32 || delta < math.MinInt32 {
			if err == nil {
				err = fmt.Errorf("argument 1 must be int32")
			}
			return nil, err
		}
		s.modifyArenaPoints(ctx, int32(delta))
		return []any{}, nil
	}
	// Player:GetLifetimeKills/AddLifetimeKills (PlayerMethods.h:1491-1496,
	// 3409-3415): the PLAYER_FIELD_LIFETIME_HONORABLE_KILLS twin is
	// TotalKills (player_state.go values builder). AddLifetimeKills adds
	// with uint32 wrap, like the C++ uint32 addition; neither arm touches
	// today/yesterday kills.
	methods["GetLifetimeKills"] = luaNoArgs(func() any { return state.TotalKills })
	methods["AddLifetimeKills"] = func(ctx context.Context, args []any) ([]any, error) {
		value, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		state.TotalKills += value
		s.persistHonorFields(ctx)
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	// Player:SetLifetimeKills/RemoveLifetimeKills (PlayerMethods.h:2001-2007,
	// 3485-3494): the TotalKills write and the clamped subtraction, both
	// persisted via persistHonorFields like AddLifetimeKills.
	methods["SetLifetimeKills"] = func(ctx context.Context, args []any) ([]any, error) {
		value, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		state.TotalKills = value
		s.persistHonorFields(ctx)
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	methods["RemoveLifetimeKills"] = func(ctx context.Context, args []any) ([]any, error) {
		value, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if value > state.TotalKills {
			value = state.TotalKills
		}
		state.TotalKills -= value
		s.persistHonorFields(ctx)
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	// Player:SetGuildRank (PlayerMethods.h:1745-1754; Player.h:1559):
	// the plain rank-field write, no-op when guildless. C++
	// SetRank writes only PLAYER_GUILDRANK, persisting at the next
	// SaveToDB, so this arm sets the state field and refreshes the
	// client without touching guild_member.
	methods["SetGuildRank"] = func(_ context.Context, args []any) ([]any, error) {
		rank, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if rank > math.MaxUint8 {
			return nil, fmt.Errorf("argument 1 must be uint8")
		}
		if state.GuildID == 0 {
			return []any{}, nil
		}
		state.GuildRank = uint8(rank)
		s.sendPlayerUpdate()
		return []any{}, nil
	}
	// Player:SetPvPDeath (PlayerMethods.h:1836-1842): the s.pvpDeath
	// flag Unit::Kill reads for the corpse-reclaim and durability
	// legs, default true like CHECKVAL<bool>(L, 2, true).
	methods["SetPvPDeath"] = func(_ context.Context, args []any) ([]any, error) {
		on, err := extraBool("SetPvPDeath", args)
		if err != nil {
			return nil, err
		}
		s.pvpDeath = on
		return []any{}, nil
	}
	// Player:SetBindPoint (PlayerMethods.h:2029-2045; Player.cpp:17342):
	// the homebind field write plus UPDATE character_homebind, the
	// C++ CHAR_UPD_PLAYER_HOMEBIND twin. No bind-point packet: C++
	// SetHomebind sends none (SendBindPointUpdate belongs to the
	// innkeeper/spell paths, already bridged there).
	methods["SetBindPoint"] = func(ctx context.Context, args []any) ([]any, error) {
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
		mapID, err := luaUint32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		areaID, err := luaUint32Arg(args, 4)
		if err != nil {
			return nil, err
		}
		state.HomebindMap = mapID
		state.HomebindZone = areaID
		state.HomebindX = x
		state.HomebindY = y
		state.HomebindZ = z
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_homebind SET mapId = ?, zoneId = ?, posX = ?, posY = ?, posZ = ? WHERE guid = ?",
				mapID, areaID, x, y, z, s.playerGUID)
		}
		return []any{}, nil
	}
	// Player:SaveToDB (PlayerMethods.h:2185-2193): the .save command
	// twin, savePlayerState(ctx, 1, false) — online, not a logout save.
	methods["SaveToDB"] = func(ctx context.Context, _ []any) ([]any, error) {
		_ = s.savePlayerState(ctx, 1, false)
		return []any{}, nil
	}
	// Player:SummonPlayer (PlayerMethods.h:2200-2218; Player.cpp:23801):
	// sendSummonRequest over the summoner's live position, with the
	// summoner's zone when it is a live player and the target's zone
	// otherwise. The pending-request and 23445-aura gates live in
	// sendSummonRequest itself.
	methods["SummonPlayer"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("summoner is required")
		}
		summonerGUID := luaObjectGUID(args[0])
		if summonerGUID == 0 {
			return nil, fmt.Errorf("summoner is required")
		}
		zoneID := state.Zone
		if s.server != nil {
			if summonerSess := s.server.findSessionByGUID(summonerGUID); summonerSess != nil && summonerSess.player != nil {
				zoneID = summonerSess.player.Zone
			}
		}
		s.sendSummonRequest(summonerGUID, zoneID)
		return []any{}, nil
	}
	// Player:LogoutPlayer (PlayerMethods.h:2398-2405;
	// WorldSession.cpp:496): the session logout. DELTA: Go's
	// completeLogout always saves, so save=false still persists —
	// there is no m_playerSave gate on the Go logout path.
	methods["LogoutPlayer"] = func(_ context.Context, args []any) ([]any, error) {
		if _, err := extraBool("LogoutPlayer", args); err != nil {
			return nil, err
		}
		s.logout()
		return []any{}, nil
	}
	// Player:KillPlayer (PlayerMethods.h:2630-2634; Player.cpp:4770):
	// the death-state arm. Go's killPlayer is the Unit::Kill tail and
	// no-ops above zero health, so health is zeroed first — the
	// .damage command precedent — then the tail runs with no killer,
	// no PvP-death flag, and no durability loss.
	methods["KillPlayer"] = func(ctx context.Context, _ []any) ([]any, error) {
		if state.Health > 0 {
			state.Health = 0
			s.sendPlayerUpdate()
		}
		s.killPlayer(ctx, nil, false, false)
		return []any{}, nil
	}
	// Player:KickPlayer (PlayerMethods.h:3657-3664;
	// WorldSession.cpp:648): the socket-close kick via kickSession,
	// the luaKickPlayer twin for the self session.
	methods["KickPlayer"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.server != nil {
			s.server.kickSession(s)
		}
		return []any{}, nil
	}
	// Player:ResurrectPlayer (PlayerMethods.h:3729-3737;
	// Player.cpp:4682) plus the Lua arm's SpawnCorpseBones call: the
	// percent is C++ 100-scale, so it is divided by 100 for the Go
	// fraction arm, and toBones=true converts the corpse to bones.
	// The bones arm's triggerSave leg is the SaveToDB call after.
	methods["ResurrectPlayer"] = func(ctx context.Context, args []any) ([]any, error) {
		percent := float32(100)
		if len(args) > 0 {
			value, err := luaFloat32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			percent = value
		}
		sickness := false
		if len(args) > 1 {
			value, ok := args[1].(bool)
			if !ok {
				return nil, fmt.Errorf("argument 2 must be boolean")
			}
			sickness = value
		}
		s.resurrectPlayerWithBones(ctx, percent/100, true, sickness)
		_ = s.savePlayerState(ctx, 1, false)
		return []any{}, nil
	}
	// Player:SpawnBones (PlayerMethods.h:3924-3929;
	// Player.cpp:4872): convertCorpseToBones plus the triggerSave
	// leg, the .revive command shape.
	methods["SpawnBones"] = func(ctx context.Context, _ []any) ([]any, error) {
		s.spawnCorpseBones(ctx)
		_ = s.savePlayerState(ctx, 1, false)
		return []any{}, nil
	}
	// Player:GetReputationRank (PlayerMethods.h:989-997;
	// Player.cpp:6644-6648, ReputationMgr.cpp:119-135): rank of the
	// standing, where an unknown faction reads standing 0 and therefore
	// NEUTRAL (3) in both trees — the shared reputationStanding helper
	// already returns 0 for unlisted factions.
	methods["GetReputationRank"] = func(_ context.Context, args []any) ([]any, error) {
		faction, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{reputationRank(int64(s.reputationStanding(faction)))}, nil
	}
	// Player:SetReputation (PlayerMethods.h:1778-1785): the absolute
	// standing write — see setReputationStanding for the clamp, hook,
	// visibility, and spillover-parked semantics.
	methods["SetReputation"] = func(ctx context.Context, args []any) ([]any, error) {
		faction, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		value, err := luaInt64Arg(args, 1)
		if err != nil || value > math.MaxInt32 || value < math.MinInt32 {
			if err == nil {
				err = fmt.Errorf("argument 2 must be int32")
			}
			return nil, err
		}
		s.setReputationStanding(ctx, faction, int32(value))
		return []any{}, nil
	}
	// Player:GetBattlegroundId/GetBattlegroundTypeId (PlayerMethods.h:
	// 958-977; Player.h:1908-1909) read the m_bgData pair via
	// luaBattlegroundID; outside a battleground both read 0.
	methods["GetBattlegroundId"] = luaNoArgs(func() any {
		id, _ := s.luaBattlegroundID()
		return id
	})
	methods["GetBattlegroundTypeId"] = luaNoArgs(func() any {
		_, typeID := s.luaBattlegroundID()
		return typeID
	})
	// InArena/InBattleground/InBattlegroundQueue are Player::InArena/
	// InBattleground/InBattlegroundQueue (PlayerMethods.h:660-684;
	// Player.h:1906; Player.cpp:23647-23654, 23554-23562): InArena is
	// a live arena roster, InBattleground is the same entered pair
	// GetBattlegroundId reads (bgInstanceID != 0 in C++), and
	// InBattlegroundQueue is any active queue slot (Player.cpp:23554-23562):
	// the queue id is NOT removed on join — RemoveBattlegroundQueueId runs
	// only on leaving (Battleground.cpp:892) — so an entered slot (Status
	// InProgress) still counts as queued, same as inBattlegroundQueue.
	methods["InArena"] = luaNoArgs(func() any {
		return s.server != nil && s.server.findArenaStateForPlayer(s.playerGUID) != nil
	})
	methods["InBattleground"] = luaNoArgs(func() any {
		id, _ := s.luaBattlegroundID()
		return id != 0
	})
	methods["InBattlegroundQueue"] = luaNoArgs(func() any {
		return s.inBattlegroundQueue()
	})
	// Player:IsInArenaTeam (PlayerMethods.h:430-436; Player.h:1571;
	// ArenaTeam.h:114): the argument is a SLOT index, not a team type —
	// type >= MAX_ARENA_SLOT (3) reads false, and the slot's team id
	// (ArenaTeamInfo base + 0, the values-builder twin kept current by
	// loadArenaTeamInfo and the live set/clear slot helpers) decides.
	methods["IsInArenaTeam"] = func(_ context.Context, args []any) ([]any, error) {
		slot, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if slot >= 3 {
			return []any{false}, nil
		}
		return []any{state.ArenaTeamInfo[slot*7] != 0}, nil
	}
	methods["SetGender"] = func(_ context.Context, args []any) ([]any, error) {
		gender, err := luaUint32Arg(args, 0)
		if err != nil || gender > 1 {
			if err == nil {
				err = fmt.Errorf("gender must be 0 or 1")
			}
			return nil, err
		}
		state.Gender = uint8(gender)
		_, err = s.server.CharactersStore.DB.Exec("UPDATE characters SET gender = ? WHERE guid = ?", state.Gender, state.GUID)
		return nil, err
	}
	methods["SetHealth"] = func(_ context.Context, args []any) ([]any, error) {
		health, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		ghost := state.PlayerFlags&playerFlagGhost != 0
		health = playerSetHealthGuard(state.Health, ghost, health)
		// C++ clamps to the aura-inclusive UNIT_FIELD_MAXHEALTH
		// (Unit.cpp:9564-9568), and the DEAD-player forced 1 is
		// unconditional — no clamp on the guard-forced arms.
		if !ghost && state.Health > 0 {
			if maxHealth := s.effectiveMaxHealth(); health > maxHealth {
				health = maxHealth
			}
		}
		state.Health = health
		_, err = s.server.CharactersStore.DB.Exec("UPDATE characters SET health = ? WHERE guid = ?", health, state.GUID)
		if err == nil {
			s.sendPlayerUpdate()
		}
		return nil, err
	}
	// SetStandState is Unit::SetStandState (Unit.cpp:10557-10569):
	// SetByteValue(UNIT_FIELD_BYTES_1, stand-state byte) + the
	// SMSG_STANDSTATE_UPDATE send to the player + values-update broadcast
	// (emote.go handleStandStateChange twin); a stand state (IsStandState:
	// not a sit state, SLEEP, or KNEEL — so STAND, DEAD, SUBMERGED) breaks
	// NOT_SEATED-interrupt auras. Validated 0-9 like the creature twin
	// (lua_creature_events.go:1621). Backs the frostblade-shrine sit arm
	// (go_scripts.cpp:739-753).
	methods["SetStandState"] = func(_ context.Context, args []any) ([]any, error) {
		st, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if st > 9 {
			return nil, fmt.Errorf("SetStandState requires a UNIT_STAND_STATE 0-9, got %d", st)
		}
		s.setStandState(uint8(st))
		return nil, nil
	}
	// GetStandState is Unit::GetStandState (Unit.h:921): the
	// UNIT_FIELD_BYTES_1 stand-state byte SetStandState writes.
	methods["GetStandState"] = luaNoArgs(func() any { return state.StandState })
	// IsStandState is Unit::IsStandState (Unit.cpp:10551-10555),
	// shared predicate unitIsStandState (lua_creature_events.go).
	methods["IsStandState"] = luaNoArgs(func() any { return unitIsStandState(state.StandState) })
	// IsSitState is Unit::IsSitState (Unit.cpp:10542-10549),
	// shared predicate unitIsSitState (lua_creature_events.go).
	methods["IsSitState"] = luaNoArgs(func() any { return unitIsSitState(state.StandState) })
	// IsPolymorphed is Unit::IsPolymorphed (Unit.cpp:10572-10584),
	// the session isPolymorphed twin (shapeshift.go).
	methods["IsPolymorphed"] = luaNoArgs(func() any { return s.isPolymorphed() })
	// IsRooted is Unit::IsRooted (UnitMethods.h:69-84, Trinity arm):
	// UNIT_STATE_ROOT or MOVEMENTFLAG_ROOT. Go's twin folds the state
	// mask, the rooted slot (the movement-flag leg: setRootedPlayer /
	// login root-aura scan) and a live MOD_ROOT aura, so a root held
	// only by an aura or only by the script mask still reads true.
	methods["IsRooted"] = luaNoArgs(func() any {
		return s.rooted || s.playerUnitStateHas(unitStateRoot)
	})
	// IsStunned is Unit::IsStunned over the STUNNED state: the mask
	// bit (SetStunned), a live MOD_STUN aura, or the UNIT_FLAG_STUNNED
	// the SetStunned body writes — the creature surfaces' read twin.
	methods["IsStunned"] = luaNoArgs(func() any {
		return s.playerUnitStateHas(unitStateStunned) ||
			(s.player != nil && s.player.UnitFlags&unitFlagStunned != 0)
	})
	// LearnSpell is Player::LearnSpell (Player.cpp:3661-3666) via the
	// session learnSpell path (trainers.go): the DB row, the
	// in-memory spell list, the supercede handling and the learned
	// packet. The in-memory sync is load-bearing for the
	// profession-research triple learn (spell_generic.cpp:2826-2834):
	// each GetExplicitDiscoverySpell roll must exclude the spell the
	// previous roll just taught.
	methods["LearnSpell"] = func(ctx context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.learnSpell(ctx, spell)
		return nil, nil
	}
	methods["RemoveSpell"] = func(ctx context.Context, args []any) ([]any, error) {
		spell, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		_, err = s.server.CharactersStore.DB.Exec("DELETE FROM character_spell WHERE guid = ? AND spell = ?", state.GUID, spell)
		if s.hasAura(spell) {
			s.removeAura(spell)
		}
		s.removeOwnerPetAurasForSpell(ctx, spell)
		return nil, err
	}
	methods["HasQuest"] = func(_ context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		var count int64
		err = s.server.CharactersStore.DB.QueryRow("SELECT COUNT(1) FROM character_queststatus WHERE guid = ? AND quest = ?", state.GUID, quest).Scan(&count)
		if isMissingTableError(err) {
			return []any{false}, nil
		}
		return []any{err == nil && count > 0}, err
	}
	// GetQuestStatus is Player::GetQuestStatus (Player.cpp:16131-16143)
	// via the session characterQuestStatus twin (quests.go): NONE 0,
	// COMPLETE 1, INCOMPLETE 3, FAILED 5, REWARDED 6 (QuestDef.h:101-109).
	methods["GetQuestStatus"] = func(lctx context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return []any{int64(0)}, nil
		}
		status, _ := s.characterQuestStatus(lctx, quest)
		return []any{status}, nil
	}
	// GetQuestRewardStatus is Player::GetQuestRewardStatus
	// (Player.cpp:16115-16128): for a non-seasonal, non-repeatable quest
	// it is IsQuestRewarded (Player.cpp:22854), the rewarded-set membership.
	// It reads through isQuestRewarded, not the raw rewarded row, because
	// C++ checks IsQuestRewarded independently of the active status map
	// and the set drops DF/daily/plain-repeatable rows at load
	// (_LoadQuestStatusRewarded, Player.cpp:18789-18818). The seasonal leg
	// (!SatisfyQuestSeasonal) is unmodeled: a seasonal quest reports its
	// rewarded-row membership here.
	methods["GetQuestRewardStatus"] = func(_ context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return []any{false}, nil
		}
		return []any{s.isQuestRewarded(context.Background(), quest)}, nil
	}
	methods["CompleteQuest"] = func(_ context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		_, err = s.server.CharactersStore.DB.Exec("UPDATE character_queststatus SET status = 1 WHERE guid = ? AND quest = ?", state.GUID, quest)
		if isMissingTableError(err) {
			return nil, nil
		}
		return nil, err
	}
	// CanCompleteQuest is Player::CanCompleteQuest (Player.cpp:14970-15040)
	// via the elunaCanCompleteQuest twin below: the rewarded gate, the
	// auto-complete arm, then the INCOMPLETE objective checks against the
	// stored status row (not live inventory — C++ reads q_status.ItemCount,
	// while the accept-path canCompleteQuest twin reads live counts).
	methods["CanCompleteQuest"] = func(lctx context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return []any{false}, nil
		}
		return []any{s.elunaCanCompleteQuest(lctx, quest)}, nil
	}
	// GetQuestLevel is Player::GetQuestLevel (Player.h:1207): the quest
	// template level when positive, else the player level. The Eluna
	// argument is a Quest object, so its ID is resolved to a signed
	// template level first; the object's Level field is only the
	// no-DB fallback, re-signed so a wrapped negative level still falls
	// back to the player level instead of reading as a huge uint32.
	methods["GetQuestLevel"] = func(lctx context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("GetQuestLevel requires a quest")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("GetQuestLevel requires a quest")
		}
		questID, ok := objectUint32Field(obj, "ID")
		if !ok {
			return nil, fmt.Errorf("GetQuestLevel requires a quest")
		}
		var playerLevel int64
		if state != nil {
			playerLevel = int64(state.Level)
		}
		if s != nil && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			var level int64
			if err := s.server.WorldStore.DB.QueryRowContext(lctx, "SELECT COALESCE(QuestLevel, 0) FROM quest_template WHERE ID = ?", questID).Scan(&level); err == nil {
				if level > 0 {
					return []any{level}, nil
				}
				return []any{playerLevel}, nil
			}
		}
		if levelField, ok := objectUint32Field(obj, "Level"); ok {
			if level := int64(int32(levelField)); level > 0 {
				return []any{level}, nil
			}
		}
		return []any{playerLevel}, nil
	}
	// GetReqKillOrCastCurrentCount is Player::GetReqKillOrCastCurrentCount
	// (Player.cpp:16397-16411): the stored CreatureOrGOCount for the first
	// objective slot whose RequiredNpcOrGo equals the entry, else 0. No
	// status filter: C++ returns the count for any recorded status.
	methods["GetReqKillOrCastCurrentCount"] = func(lctx context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		entry, err := luaInt32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return []any{int64(0)}, nil
		}
		data, ok := s.luaQuestObjectives(lctx, quest)
		if !ok {
			return []any{int64(0)}, nil
		}
		row := s.luaQuestStatusRow(lctx, quest)
		if !row.found {
			return []any{int64(0)}, nil
		}
		for index := range data.RequiredNpcOrGo {
			if data.RequiredNpcOrGo[index] == entry {
				return []any{int64(row.counters[index])}, nil
			}
		}
		return []any{int64(0)}, nil
	}
	// HasQuestForGO is Player::HasQuestForGO (Player.cpp:23725-23757):
	// an INCOMPLETE quest in the log whose RequiredNpcOrGo slot is the
	// negated GO entry with an unmet count. The raid-group hide arm
	// (raid group + quest not allowed in raid + not in battleground) is
	// unmodeled: the Go group model exposes no raid/difficulty gate on
	// this path, so in non-raid play the arm is a no-op anyway.
	methods["HasQuestForGO"] = func(lctx context.Context, args []any) ([]any, error) {
		entry, err := luaInt32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.hasQuestForGO(lctx, entry)}, nil
	}
	// HasQuestForItem is Player::HasQuestForItem (Player.cpp:16945-17000)
	// with the Eluna defaults excludeQuestId 0 and turnIn false: an
	// INCOMPLETE quest in the log whose required-item count is unmet, or
	// whose source item (ItemDrop) is still droppable — unique items by
	// MaxCount, others by ItemDropQuantity or the stack size — against
	// the inventory-plus-bank count. The raid-group hide arm is unmodeled
	// for the same reason as HasQuestForGO.
	methods["HasQuestForItem"] = func(lctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return []any{false}, nil
		}
		for _, questID := range s.luaQuestLogIDs(lctx) {
			row := s.luaQuestStatusRow(lctx, questID)
			if !row.found || row.status != questStatusIncomplete {
				continue
			}
			data, ok := s.luaQuestObjectives(lctx, questID)
			if !ok {
				continue
			}
			for index := range data.RequiredItemID {
				if data.RequiredItemID[index] == entry && int64(row.itemCounts[index]) < int64(data.RequiredItemCount[index]) {
					return []any{true}, nil
				}
			}
			for index := range data.ItemDrop {
				if data.ItemDrop[index] != entry {
					continue
				}
				if s.luaQuestSourceItemDroppable(lctx, questID, index, entry) {
					return []any{true}, nil
				}
			}
		}
		return []any{false}, nil
	}
	// SetQuestStatus is Player::SetQuestStatus (Player.cpp:16166-16180)
	// with update true: a status at or above MAX_QUEST_STATUS (7) is a
	// no-op, a missing template writes no row, otherwise the status is
	// written preserving the objective counts, then SendQuestUpdate and
	// the OnQuestStatusChange hook run. Unlike IncompleteQuest it does
	// not touch the log slot's complete flag — C++ SetQuestStatus
	// doesn't either.
	methods["SetQuestStatus"] = func(lctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		status, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if status >= 7 || s == nil {
			return nil, nil
		}
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && !characterQuestTemplateExists(lctx, s.server.WorldStore.DB, entry) {
			s.sendQuestUpdate(lctx, entry)
			s.triggerPlayerEvent(lctx, scripting.PlayerEventQuestStatusChange, s.luaPlayer(), entry)
			return nil, nil
		}
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			cdb := s.server.CharactersStore.DB
			res, err := cdb.ExecContext(lctx, "UPDATE character_queststatus SET status = ? WHERE guid = ? AND quest = ?", status, s.playerGUID, entry)
			if err == nil {
				if affected, affErr := res.RowsAffected(); affErr == nil && affected == 0 {
					_, _ = cdb.ExecContext(lctx, "INSERT INTO character_queststatus (guid, quest, status) VALUES (?, ?, ?)", s.playerGUID, entry, status)
				}
			}
		}
		s.sendQuestUpdate(lctx, entry)
		s.triggerPlayerEvent(lctx, scripting.PlayerEventQuestStatusChange, s.luaPlayer(), entry)
		return nil, nil
	}
	// IncompleteQuest is Player::IncompleteQuest (Player.cpp:15320-15329)
	// via the session incompleteQuest twin (quest_details.go): the
	// status drops back to INCOMPLETE and the log slot's complete flag
	// clears. A zero quest id is a no-op in C++.
	methods["IncompleteQuest"] = func(lctx context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if quest != 0 && s != nil {
			s.incompleteQuest(lctx, quest)
		}
		return nil, nil
	}
	// AddQuest is LuaPlayer::AddQuest (PlayerMethods.h:2953-3011): a
	// missing template or an item-start quest (any item_template row
	// with StartQuest equal to the entry) is a no-op; otherwise
	// CanAddQuest (log space + source-item storability, the session
	// canAddQuest twin) gates AddQuestAndCheckCompletion, which the
	// session addQuestToPlayer twin already performs end to end with a
	// nil giver (no questgiver hooks, matching the Eluna NULL giver).
	// The completion check after it runs the Eluna stored-count variant
	// so a quest the accept-path twin left incomplete on live-inventory
	// grounds still completes when the stored counts satisfy C++.
	methods["AddQuest"] = func(lctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return nil, nil
		}
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			if !characterQuestTemplateExists(lctx, s.server.WorldStore.DB, entry) {
				return nil, nil
			}
			var itemEntry int64
			if err := s.server.WorldStore.DB.QueryRowContext(lctx, "SELECT entry FROM item_template WHERE StartQuest = ? LIMIT 1", entry).Scan(&itemEntry); err == nil {
				return nil, nil
			}
		}
		if !s.canAddQuest(lctx, entry, true) {
			return nil, nil
		}
		s.addQuestToPlayer(lctx, entry, 0)
		if s.elunaCanCompleteQuest(lctx, entry) {
			s.completeQuest(lctx, entry)
		}
		return nil, nil
	}
	// RemoveQuest is LuaPlayer::RemoveQuest (PlayerMethods.h:3013-3061):
	// a missing template is a no-op; otherwise every log slot holding
	// the entry is cleared with TakeQuestSourceItem, then
	// RemoveActiveQuest (status row delete, no quest update) and
	// RemoveRewardedQuest (rewarded row delete, seasonal erase, quest
	// update + hook) run. The PvP-flag recompute arm has no Go twin on
	// the remove path (the accept path forces it via applyZoneState).
	// The seasonal erase deletes the character_queststatus_seasonal
	// cooldown row: the C++ runtime set is that table itself
	// (_LoadSeasonalQuestStatus loads it, _SaveSeasonalQuests rewrites
	// it), so preserving the row would keep the quest rewarded.
	methods["RemoveQuest"] = func(lctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return nil, nil
		}
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && !characterQuestTemplateExists(lctx, s.server.WorldStore.DB, entry) {
			return nil, nil
		}
		if s.player != nil {
			for slot := 0; slot < playerQuestLogSlots; slot++ {
				if s.player.QuestLog[slot].QuestID == entry {
					s.player.QuestLog[slot] = questLogEntry{}
					s.sendPlayerQuestLogUpdate(slot)
					s.takeQuestSourceItem(lctx, entry, false)
				}
			}
		}
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(lctx, "DELETE FROM character_queststatus WHERE guid = ? AND quest = ?", s.playerGUID, entry)
			_, _ = s.server.CharactersStore.DB.ExecContext(lctx, "DELETE FROM character_queststatus_rewarded WHERE guid = ? AND quest = ?", s.playerGUID, entry)
		}
		s.removeSeasonalQuestRecord(lctx, entry)
		s.sendQuestUpdate(lctx, entry)
		s.triggerPlayerEvent(lctx, scripting.PlayerEventQuestStatusChange, s.luaPlayer(), entry)
		return nil, nil
	}
	// FailQuest mirrors Player::FailQuest (Player.cpp:15529-15577) via the
	// session failQuest twin (quest_details.go): only an INCOMPLETE quest
	// (or a COMPLETE timed quest with COMPLETED_AT_START) transitions;
	// anything else is a no-op, so a wrong raid-size quest id is harmless.
	methods["FailQuest"] = func(lctx context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s != nil {
			s.failQuest(lctx, quest)
		}
		return nil, nil
	}
	// AreaExploredOrEventHappens mirrors Player::AreaExploredOrEventHappens
	// (Player.cpp:16503-16527) via the session areaExploredOrEventHappens
	// twin (quests.go): the explored flip plus the CanCompleteQuest-gated
	// completion, so a quest whose objectives are not yet done is NOT
	// completed by this call.
	methods["AreaExploredOrEventHappens"] = func(lctx context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s != nil {
			s.areaExploredOrEventHappens(lctx, quest)
		}
		return nil, nil
	}
	// KilledMonsterCredit runs Player::KilledMonsterCredit
	// (Player.cpp:16636) via the session grantKillCreditMonster twin
	// (kill.go): timed achievement, KILL_CREATURE criteria, then the quest
	// loop. targetGUID 0 matches the C++ pRewardSource arm (real_entry ==
	// entry when the creature GUID is empty).
	methods["KilledMonsterCredit"] = func(lctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s != nil {
			s.grantKillCreditMonster(lctx, entry, 0)
		}
		return nil, nil
	}
	// TalkedToCreature is Player::TalkedToCreature
	// (PlayerMethods.h:2742-2750, Player.cpp:16802) via the session
	// talkedToCreature twin (quests.go): the creature argument is
	// required like Eluna's CHECKOBJ, and its GUID rides the quest
	// update packet; a non-creature object still credits by entry, since
	// C++ only reads the creature's GUID, never its entry.
	methods["TalkedToCreature"] = func(lctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if len(args) < 2 {
			return nil, fmt.Errorf("TalkedToCreature requires a creature")
		}
		obj, ok := args[1].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("TalkedToCreature requires a creature")
		}
		guid, _ := objectUint64Field(obj, "GUID")
		if s != nil {
			s.talkedToCreature(lctx, entry, guid)
		}
		return nil, nil
	}
	// GroupEventHappens is Player::GroupEventHappens
	// (PlayerMethods.h:2770-2778, Player.cpp:16527) via the session
	// groupEventHappens twin (quests.go): the world-object argument is
	// required like Eluna's CHECKOBJ and anchors the group reward
	// distance test.
	methods["GroupEventHappens"] = func(lctx context.Context, args []any) ([]any, error) {
		quest, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if len(args) < 2 {
			return nil, fmt.Errorf("GroupEventHappens requires a worldobject")
		}
		obj, ok := args[1].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("GroupEventHappens requires a worldobject")
		}
		if s != nil {
			s.groupEventHappens(lctx, quest, obj)
		}
		return nil, nil
	}
	// RewardQuest is LuaPlayer::RewardQuest (PlayerMethods.h:2247-2261):
	// a missing template or a quest whose status is not COMPLETE is a
	// silent no-op; otherwise the full Player::RewardQuest grant path
	// runs with no choice item and announce=true — the .quest reward
	// command twin (commands_quest.go), giver 0 so no chain quest or
	// giver-status packet rides along, matching the GM path. The
	// command's quest-disabled gate is not applied: the Eluna arm has
	// none. The commit's claimed-window gate can still refuse a
	// daily/weekly already claimed in its window, silently like the
	// template/status gates.
	methods["RewardQuest"] = func(lctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return nil, nil
		}
		st, err := s.characterQuestStatus(lctx, entry)
		if err != nil || st != questStatusComplete {
			return nil, nil
		}
		view, err := s.loadQuestRewardView(lctx, entry)
		if err != nil {
			return nil, nil
		}
		grants, destroyedGUIDs, err := s.commitQuestReward(lctx, view, 0)
		if err != nil {
			return nil, nil
		}
		s.applyQuestRewardGrants(lctx, view, entry, 0, 0, grants, destroyedGUIDs, true)
		return nil, nil
	}
	methods["SendBroadcastMessage"] = s.luaMessageMethod()
	methods["SendAreaTriggerMessage"] = s.luaMessageMethod()
	methods["SendNotification"] = s.luaMessageMethod()
	methods["Teleport"] = func(lctx context.Context, args []any) ([]any, error) {
		if len(args) < 5 {
			return nil, fmt.Errorf("Teleport requires map and position")
		}
		mapID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		position := make([]float32, 4)
		for index := range position {
			value, valueErr := luaFloat32Arg(args, index+1)
			if valueErr != nil {
				return nil, valueErr
			}
			position[index] = value
		}
		state.Map, state.X, state.Y, state.Z, state.Orientation = mapID, position[0], position[1], position[2], normalizeOrientation(position[3])
		packet := protocol.NewBuffer(20)
		packet.WriteU32(state.Map)
		packet.WriteF32(state.X)
		packet.WriteF32(state.Y)
		packet.WriteF32(state.Z)
		packet.WriteF32(state.Orientation)
		if err := s.write(uint16(protocol.OpcodeSMSG_NEW_WORLD), packet.Bytes(), true); err != nil {
			return nil, err
		}
		// Player::TeleportTo (Player.cpp:1878): SendSavedInstances follows
		// SMSG_NEW_WORLD on a far teleport.
		s.sendSavedInstances(lctx)
		return nil, nil
	}
	// TeleportNear is the same-map arm of Teleport: it runs the
	// near-teleport path (movement.go nearTeleportMove — the Go analog of
	// the same-map Player::TeleportTo branch used by ScriptedAI's
	// DoTeleportPlayer) instead of the far-transfer SMSG_NEW_WORLD above.
	// Same-map script teleports (e.g. Jin'do's EVENT_TELEPORT) must not
	// trigger a loading screen.
	methods["TeleportNear"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 4 {
			return nil, fmt.Errorf("TeleportNear requires position")
		}
		position := make([]float32, 4)
		for index := range position {
			value, valueErr := luaFloat32Arg(args, index)
			if valueErr != nil {
				return nil, valueErr
			}
			position[index] = value
		}
		// Player::TeleportTo (Player.cpp:1703-1716) leaves the vehicle
		// and then the transport before any teleport branch — both
		// ahead of the delayed-teleport save, so the detach is
		// immediate even when nearTeleportMove defers. exitVehicle's
		// inherit leg can re-stamp a GO transport the vehicle rode;
		// the RemovePassenger arm below clears that stamp too, where
		// before only the ack cleared it and the transport tick kept
		// relocating the player in between. Seat resets to the
		// MovementInfo default -1 (TransportInfo::Reset,
		// MovementInfo.h:40), not 0.
		s.exitVehicle(context.Background())
		s.player.TransportGUID = 0
		s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO = 0, 0, 0, 0
		s.player.TransportSeat = -1
		s.nearTeleportMove(position[0], position[1], position[2], position[3], false, false)
		return nil, nil
	}
	// NearTeleport is Unit::NearTeleport (UnitMethods.h:2690) for
	// players: NearTeleportTo's player arm (Unit.cpp:13332-13338) is
	// the same-map TeleportTo with TELE_TO_NOT_LEAVE_TRANSPORT |
	// NOT_LEAVE_COMBAT | NOT_UNSUMMON_PET. TeleportTo still exits the
	// vehicle first (Player.cpp:1703-1704, inside nearTeleportMove's
	// exitVehicle arm after the validity gates; the exit inherit leg
	// hands back a GO transport the vehicle rode), but the transport
	// itself is kept — nearTeleportMove recomputes the destination
	// offset against the direct transport. Aliasing TeleportNear
	// detached the passenger in the packet and at the ack, the
	// DoTeleportPlayer leg, not this one.
	methods["NearTeleport"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 4 {
			return nil, fmt.Errorf("NearTeleport requires position")
		}
		position := make([]float32, 4)
		for index := range position {
			value, valueErr := luaFloat32Arg(args, index)
			if valueErr != nil {
				return nil, valueErr
			}
			position[index] = value
		}
		s.nearTeleportMove(position[0], position[1], position[2], position[3], true, true)
		return nil, nil
	}
	// GetSpeed is UnitMethods::GetSpeed (UnitMethods.h:1392-1404) for
	// players: Unit::GetSpeed (Unit.cpp:8811-8814) = rate *
	// playerBaseMoveSpeed[type]. Go's movementSpeeds() (movement_speed.go)
	// is that product already folded: the aura-derived absolute speeds,
	// shadowed by any live GM/script rate override (gmSpeedOverride).
	// All 9 UnitMoveType indices resolve here. A type >=
	// MAX_MOVE_TYPE (9) errors, mirroring
	// C++'s luaL_argerror "valid UnitMoveType expected".
	methods["GetSpeed"] = func(_ context.Context, args []any) ([]any, error) {
		mt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if mt >= 9 {
			return nil, fmt.Errorf("GetSpeed requires a valid UnitMoveType, got %d", mt)
		}
		return []any{s.movementSpeeds()[mt]}, nil
	}
	// GetSpeedRate is Unit::GetSpeedRate (Unit.h:1543): the
	// m_speed_rate multiplier for a move type. Go stores no separate
	// rate field: movementSpeeds() (movement_speed.go) is already the
	// rate * playerBaseMoveSpeed product (Unit::GetSpeed,
	// Unit.cpp:8811-8814), so the rate is the quotient. A type >=
	// MAX_MOVE_TYPE (9) errors, mirroring the GetSpeed gate. Backs
	// the pony-mount-check arm (spell_generic.cpp:4095-4102), which
	// copies the owner's run rate onto the pony.
	methods["GetSpeedRate"] = func(_ context.Context, args []any) ([]any, error) {
		mt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if mt >= 9 {
			return nil, fmt.Errorf("GetSpeedRate requires a valid UnitMoveType, got %d", mt)
		}
		return []any{s.movementSpeeds()[mt] / (playerBaseMoveSpeed[mt] * s.moveSpeedRateConfig())}, nil
	}
	// GetMovementType is UnitMethods::GetMovementType
	// (UnitMethods.h:1430-1444) for players: client-driven movement
	// aside, the observable generators are the in-flight script spline
	// (lua_player_spline.go stamp, POINT/FLEEING/EFFECT while it runs),
	// the taxi flight path (the IN_FLIGHT leg of the HasUnitState
	// trio), and the armed script-move slots (CONFUSED/CHASE/FOLLOW,
	// stepped by the world tick — a paused chase still reports
	// CHASE, the HasLostTarget arm); anything else reads IDLE. The
	// halt quartet below rides the script-mask leg instead and never
	// clears the stamp, mirroring the creature stopCreatureMotion twin.
	methods["GetMovementType"] = func(_ context.Context, _ []any) ([]any, error) {
		if moveType, ok := s.playerScriptMoveTypeNow(); ok {
			return []any{moveType}, nil
		}
		if s.player != nil && s.player.TaxiPath != "" {
			return []any{uint32(movementGeneratorFlight)}, nil
		}
		if moveType := s.playerScriptMovementType(); moveType != 0 {
			return []any{moveType}, nil
		}
		return []any{uint32(movementGeneratorIdle)}, nil
	}
	// playerMoveHaltMask is the UNIT_STATE_MOVING composite (Unit.h:250):
	// ROAMING_MOVE | CONFUSED_MOVE | FLEEING_MOVE | CHASE_MOVE |
	// FOLLOW_MOVE | FOLLOW_FORMATION_MOVE. It is the bit set C++
	// StopMoving clears and the MotionMaster::Clear legs drop with
	// their generators.
	playerMoveHaltMask := uint32(unitStateRoamingMove | unitStateConfusedMove | unitStateFleeingMove | unitStateChaseMove | unitStateFollowMove | unitStateFollowFormationMove)
	// MoveStop is UnitMethods::MoveStop (UnitMethods.h:2131-2136) =
	// Unit::StopMoving (Unit.cpp:10499-10511): ClearUnitState(
	// UNIT_STATE_MOVING) plus a spline Stop when a spline is active.
	// The spline leg is vacuous here: Go has no player spline outside
	// the generator-driven taxi flight, and StopMoving never removes
	// generators, so the flight is untouched. The state leg rides the
	// HasUnitState trio's script mask (playerUnitStateClear, the
	// ClearUnitState twin): live aura-derived _MOVE bits persist, per
	// that trio's contract, and C++'s raw m_state clear dropping them
	// until the generator re-arms is the documented edge delta.
	methods["MoveStop"] = func(_ context.Context, _ []any) ([]any, error) {
		s.playerUnitStateClear(playerMoveHaltMask)
		return nil, nil
	}
	// MoveClear and MoveExpire are UnitMethods::MoveClear/MoveExpire
	// (UnitMethods.h:2142-2172, Trinity arm) = MotionMaster::Clear() =
	// DirectClear -> Pop(true) -> Delete(active=true) -> the active
	// generator's Finalize(owner, active=true) (MotionMaster.cpp:1097,
	// 1218). Outside a flight the binding drops the armed script-move
	// slots (MoveChase / MoveFollow / MoveConfused, the generator
	// stack Go now models) plus the MoveStop mask leg. Inside a flight the
	// active generator is the taxi flight, and its Finalize is
	// FlightPathMovementGenerator::DoFinalize
	// (FlightPathMovementGenerator.cpp:150-176): the destination id is
	// captured before the destinations clear (endTaxiFlight, the
	// GetTaxiDestination twin), the flight ends (TaxiPath clear,
	// dismount, benchmark clear, pending timers die on the
	// flight-pointer check), then StopMoving (the mask leg above) and
	// TeleportTo(node continent, node pos, owner orientation) with
	// SetFallInformation(0, node Z). The teleport half rides
	// teleportTo (the TeleportTo twin) with an explicit fall-info tail;
	// a missing node or invalid location ends the flight with no
	// teleport, matching C++'s conditional on the node lookup — the
	// destinations clear runs before that lookup in both. DELTA:
	// DoFinalize also clears UNIT_FLAG_REMOVE_CLIENT_CONTROL, which
	// Go flights never set (only charm does, and charm owns its
	// clear), so that flag leg is not carried: a charm-during-flight
	// edge case, not a flight leg.
	methods["MoveClear"] = func(_ context.Context, _ []any) ([]any, error) {
		s.playerUnitStateClear(playerMoveHaltMask)
		s.clearPlayerScriptMoveSlots()
		if s.player == nil {
			return nil, nil
		}
		dest, ok := s.endTaxiFlight()
		if !ok || s.server == nil || s.server.Data == nil {
			return nil, nil
		}
		node, found, err := s.server.Data.TaxiNode(dest)
		if err != nil || !found {
			return nil, nil
		}
		ori := s.player.Orientation
		if !s.validTrinityMapLocation(uint32(node.ContinentID), node.X, node.Y, node.Z, ori) {
			return nil, nil
		}
		if s.teleportTo(uint32(node.ContinentID), node.X, node.Y, node.Z, ori) {
			s.lastFallZ, s.lastFallTime = node.Z, 0
		}
		return nil, nil
	}
	methods["MoveExpire"] = methods["MoveClear"]
	// MoveIdle is UnitMethods::MoveIdle (UnitMethods.h:2174-2178) =
	// MotionMaster::MoveIdle(), which only fills MOTION_SLOT_DEFAULT
	// (autofilled with IDLE when empty, MotionMaster.h:134) and never
	// touches the active slot. The player default slot is already
	// idle (GetMovementType above reads IDLE outside taxi) and the
	// taxi generator sits in the active slot, so the binding is an
	// exact no-op: no mask write, since MoveIdle clears no other
	// slot's state.
	methods["MoveIdle"] = func(_ context.Context, _ []any) ([]any, error) {
		return nil, nil
	}
	// MoveRandom is UnitMethods::MoveRandom (UnitMethods.h:2185-2199) =
	// MotionMaster::MoveRandom, which adds the wander generator only
	// for TYPEID_UNIT (MotionMaster.cpp:575-582) — for players the
	// call is a silent no-op. The radius arg is still validated, the
	// Eluna CHECKVAL leg (creature MoveRandom precedent).
	methods["MoveRandom"] = func(_ context.Context, args []any) ([]any, error) {
		if _, err := luaFloat32Arg(args, 0); err != nil {
			return nil, err
		}
		return nil, nil
	}
	// MoveHome is UnitMethods::MoveHome (UnitMethods.h:2201-2205) =
	// MotionMaster::MoveTargetedHome, which returns after an error log
	// for non-creatures (MotionMaster.cpp:551-557: ToCreature nil) —
	// for players the observable effect is nil, so the binding is an
	// exact no-op like MoveIdle above (the C++ log line has no
	// script-visible twin).
	methods["MoveHome"] = func(_ context.Context, _ []any) ([]any, error) {
		return nil, nil
	}
	// MoveTo is UnitMethods::MoveTo (UnitMethods.h:2267-2283) =
	// MotionMaster::MovePoint(id, x, y, z, genPath) (MotionMaster.cpp:635),
	// via the shared player script-spline launch (lua_player_spline.go).
	// The id is accepted but unrecorded: its arrival arm is Eluna
	// MovementInform (POINT_MOTION_TYPE), which Go never registered (no
	// event 28 in scripting/runtime.go), so no hook can observe it.
	// genPath is accepted and ignored — Go has no PathGenerator, so the
	// spline is straight-line like every other script launch.
	methods["MoveTo"] = func(_ context.Context, args []any) ([]any, error) {
		if _, err := luaUint32Arg(args, 0); err != nil {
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
		s.clearPlayerScriptMoveSlots()
		s.launchPlayerScriptSpline(x, y, z, false, movementGeneratorPoint)
		return nil, nil
	}
	// MoveJump is UnitMethods::MoveJump (UnitMethods.h:2293-2310) =
	// MotionMaster::MoveJump(pos, speedXY, speedZ, id) (MotionMaster.cpp:780-824),
	// via the player parabolic launch (lua_player_spline.go). The Eluna
	// 4th arg drives horizontal speed and the 5th drives the vertical
	// profile — the C++ param order, not the Eluna doc names (see the
	// creature leg). The id is accepted but unrecorded (event 28
	// unregistered, as in MoveTo above).
	methods["MoveJump"] = func(_ context.Context, args []any) ([]any, error) {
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
		zSpeed, err := luaFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		maxHeight, err := luaFloat32Arg(args, 4)
		if err != nil {
			return nil, err
		}
		if len(args) >= 6 {
			if _, err := luaUint32Arg(args, 5); err != nil {
				return nil, err
			}
		}
		s.clearPlayerScriptMoveSlots()
		s.launchPlayerJumpSpline(x, y, z, zSpeed, maxHeight)
		return nil, nil
	}
	// KnockBackFrom is Unit::KnockbackFrom (Unit.cpp:12510-12544) player
	// arm: SMSG_MOVE_KNOCK_BACK away from (x, y) at speedXY/speedZ plus
	// the fly re-enable leg (sendPlayerKnockBackFrom). Go extension —
	// Eluna has no KnockBack bridge; the warhead detonate script
	// (zone_grizzly_hills.cpp:1025) is the caller. No root/stun gate or
	// interrupt: those belong to Spell::EffectKnockBack, not this unit.
	methods["KnockBackFrom"] = func(_ context.Context, args []any) ([]any, error) {
		x, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		y, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		speedXY, err := luaFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		speedZ, err := luaFloat32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		if s.server != nil && s.player != nil {
			s.server.sendPlayerKnockBackFrom(s, s.playerGUID, float64(s.player.X), float64(s.player.Y), float64(x), float64(y), speedXY, speedZ)
		}
		return nil, nil
	}
	// MoveFleeing is UnitMethods::MoveFleeing (UnitMethods.h:2254-2260) =
	// MotionMaster::MoveFleeing(target, time) (MotionMaster.cpp:618-633),
	// via the player script-spline launch (lua_player_spline.go). A
	// positive time stamps TIMED_FLEEING, zero stamps FLEEING, matching
	// the MotionMaster arms (:626-629); the single 24yd spline is the
	// creature-flee delta (C++ repaths continuously, Go launches once).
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
		if s == nil || s.player == nil {
			return nil, nil
		}
		moveType := uint32(movementGeneratorFleeing)
		if durationMs != 0 {
			moveType = movementGeneratorTimedFleeing
		}
		destX, destY, destZ := playerFleeDestination(s.player.X, s.player.Y, s.player.Z, tx, ty)
		s.clearPlayerScriptMoveSlots()
		s.launchPlayerScriptSpline(destX, destY, destZ, false, moveType)
		return nil, nil
	}
	// MoveChase is UnitMethods::MoveChase (UnitMethods.h:2230-2238) =
	// MotionMaster::MoveChase (MotionMaster.cpp:594-601): arms the
	// player chase slot (lua_player_spline.go), stepped by the
	// world tick. The target is a WorldObject (CHECKOBJ<Unit> in
	// C++; a raw GUID is accepted, the creature binding's
	// luaObjectGUID twin); a self-target, a missing target, or a
	// target with no position is a silent no-op, matching
	// MotionMaster's target == owner / null ignore. Dist and
	// angle default 0 (CHECKVAL), the creature binding's arg
	// shape. Arming chase clears follow and confused (one ACTIVE
	// slot); the tick's HasLostTarget pause and stop-ring math
	// live in stepPlayerChase.
	methods["MoveChase"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("MoveChase requires a target")
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 || targetGUID == s.playerGUID {
			return nil, nil
		}
		var dist, angle float32
		if len(args) >= 2 {
			var err error
			if dist, err = luaFloat32Arg(args, 1); err != nil {
				return nil, err
			}
		}
		if len(args) >= 3 {
			var err error
			if angle, err = luaFloat32Arg(args, 2); err != nil {
				return nil, err
			}
		}
		s.playerFollowTargetGUID = 0
		s.playerFollowDist = 0
		s.playerFollowAngle = 0
		s.playerConfused = false
		s.playerConfusedWaitUntil = time.Time{}
		s.playerChaseTargetGUID = targetGUID
		s.playerChaseDist = dist
		s.playerChaseAngle = angle
		return nil, nil
	}
	// MoveFollow is UnitMethods::MoveFollow (UnitMethods.h:2214-2221)
	// = MotionMaster::MoveFollow (MotionMaster.cpp:584-591): arms
	// the player follow slot (lua_player_spline.go), stepped by
	// the world tick, with the same target / arg shape and
	// ACTIVE-slot clearing as MoveChase above.
	methods["MoveFollow"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("MoveFollow requires a target")
		}
		targetGUID := luaObjectGUID(args[0])
		if targetGUID == 0 || targetGUID == s.playerGUID {
			return nil, nil
		}
		var dist, angle float32
		if len(args) >= 2 {
			var err error
			if dist, err = luaFloat32Arg(args, 1); err != nil {
				return nil, err
			}
		}
		if len(args) >= 3 {
			var err error
			if angle, err = luaFloat32Arg(args, 2); err != nil {
				return nil, err
			}
		}
		s.playerChaseTargetGUID = 0
		s.playerChaseDist = 0
		s.playerChaseAngle = 0
		s.playerConfused = false
		s.playerConfusedWaitUntil = time.Time{}
		s.playerFollowTargetGUID = targetGUID
		s.playerFollowDist = dist
		s.playerFollowAngle = angle
		return nil, nil
	}
	// MoveConfused is UnitMethods::MoveConfused (UnitMethods.h:2242-2248)
	// = MotionMaster::MoveConfused (MotionMaster.cpp:604-616, the
	// Player arm): arms the player confused slot
	// (lua_player_spline.go), stepped by the world tick's hop
	// chain, clearing chase and follow (one ACTIVE slot), without
	// the SetControlled side effects (no CastStop, no attack stop,
	// no target clear). The generator's DoInitialize still sets
	// UNIT_FLAG_CONFUSED (ConfusedMovementGenerator.cpp:52) and
	// returns first on a dead owner (:48-52).
	methods["MoveConfused"] = func(_ context.Context, _ []any) ([]any, error) {
		if s.player == nil || s.player.Health == 0 {
			return nil, nil
		}
		s.playerChaseTargetGUID = 0
		s.playerChaseDist = 0
		s.playerChaseAngle = 0
		s.playerFollowTargetGUID = 0
		s.playerFollowDist = 0
		s.playerFollowAngle = 0
		s.player.UnitFlags |= unitFlagConfused
		s.playerConfused = true
		s.playerConfusedWaitUntil = time.Time{}
		s.sendPlayerUpdate()
		return nil, nil
	}
	// SetSpeed is UnitMethods::SetSpeed (UnitMethods.h:1532-1546) for
	// players: the Trinity arm calls SetSpeedRate(type, rate) directly
	// (the forced flag is voided in C++), so this rides setGMSpeedRate
	// (movement_speed.go), the Unit::SetSpeedRate twin: the no-op-on-
	// unchanged gate, the forced-speed-change ACK registration, and the
	// SMSG_FORCE_*_SPEED_CHANGE to self plus MSG_MOVE_SET_*_SPEED to
	// nearby. A rate <= 0 STORES 0, exactly like C++: Unit::SetSpeedRate
	// clamps a negative rate to 0 and stores it (Unit.cpp:8823-8830),
	// and the stored 0 stays a live override — gmSpeedRatesKnown marks
	// it so movementSpeeds() returns 0 instead of falling back to the
	// aura speed — until the next aura-driven recompute clears it, as
	// C++ UpdateSpeed overwriting m_speed_rate does.
	// The pet propagation (Unit.cpp:8854-8856, out-of-combat only)
	// rides setGMSpeedRate.
	methods["SetSpeed"] = func(_ context.Context, args []any) ([]any, error) {
		mt, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if mt >= 9 {
			return nil, fmt.Errorf("SetSpeed requires a valid UnitMoveType, got %d", mt)
		}
		rate, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if rate <= 0 {
			s.setGMSpeedRate(int(mt), 0)
			return nil, nil
		}
		s.setGMSpeedRate(int(mt), rate)
		return nil, nil
	}
	// SetSpeedRate is the same rate-form bridge the creature surface
	// exposes; Eluna binds only SetSpeed, but scripts calling the C++
	// name directly get the identical arm.
	methods["SetSpeedRate"] = methods["SetSpeed"]
	// applyPlayerFacing is the shared SetFacing/SetFacingToObject tail:
	// C++ Unit::SetFacingTo (Unit.cpp:13669) launches an in-place
	// MoveTo+SetFacing spline, but Go has no player spline, so the twin
	// writes state.Orientation and replays the current position with the
	// new facing as a MSG_MOVE_HEARTBEAT to self and the visible set —
	// the heartbeat replay for server-driven player movement. Ungated
	// like C++ (force defaults true, Unit.h:1135-1136); ori wraps to
	// [0, 2pi) like MoveSplineInit::SetFacing. DELTA: the packet is a
	// heartbeat replay, not SMSG_MONSTER_MOVE, and no spline installs.
	applyPlayerFacing := func(ori float32) {
		s.player.Orientation = normalizeOrientation(ori)
		info := s.movementInfoForCreate(*s.player)
		packet := protocol.NewBuffer(96)
		writeMovementInfo(packet, info)
		_ = s.write(uint16(protocol.OpcodeMSG_MOVE_HEARTBEAT), packet.Bytes(), true)
		if s.server != nil {
			s.server.broadcastMovement(uint16(protocol.OpcodeMSG_MOVE_HEARTBEAT), packet.Bytes(), info, s)
		}
	}
	// SetFacing is UnitMethods::SetFacing (UnitMethods.h:1766-1771) for
	// players: SetFacingTo(o) verbatim, via applyPlayerFacing above.
	methods["SetFacing"] = func(_ context.Context, args []any) ([]any, error) {
		ori, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		applyPlayerFacing(ori)
		return nil, nil
	}
	// SetFacingTo is the C++ Unit::SetFacingTo name, aliased to SetFacing
	// like the creature surface does.
	methods["SetFacingTo"] = methods["SetFacing"]
	// SetFacingToObject is UnitMethods::SetFacingToObject
	// (UnitMethods.h:1778-1783) for players: Unit::SetFacingToObject
	// computes the absolute angle to the target (Unit.cpp:13685, the
	// GetAbsoluteAngle twin: atan2 normalized to [0, 2pi)) and turns in
	// place, so this resolves the target's X/Y through the object fields
	// (creature/player/GO objects all carry them) and rides the same
	// heartbeat tail. An argument without X/Y fields errors (the Eluna
	// CHECKOBJ leg).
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
		angle := float32(math.Atan2(float64(ty-s.player.Y), float64(tx-s.player.X)))
		if angle < 0 {
			angle += 2 * math.Pi
		}
		applyPlayerFacing(angle)
		return nil, nil
	}
	methods["Mute"] = func(_ context.Context, args []any) ([]any, error) {
		seconds, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		muteTime := time.Now().Unix() + int64(seconds)
		_, err = s.server.AuthStore.DB.Exec("UPDATE account SET mutetime = ? WHERE id = ?", muteTime, s.accountID)
		s.muteTime = muteTime
		return nil, err
	}
	methods["GetSelection"] = func(ctx context.Context, _ []any) ([]any, error) {
		if s.selection == 0 {
			return []any{nil}, nil
		}
		if player := s.server.findPlayer(s.selection); player != nil {
			return []any{player}, nil
		}
		if creature := s.luaCreature(ctx, s.selection); creature != nil {
			return []any{creature}, nil
		}
		if object := s.luaGameObject(ctx, s.selection); object != nil {
			return []any{object}, nil
		}
		return []any{nil}, nil
	}
	// GetScale is Object::GetScale (ObjectMethods.h:134; Object.h:87):
	// GetFloatValue(OBJECT_FIELD_SCALE_X), which the player
	// indexed-value backend reads as s.scale while set, else the
	// aura-folded native scale (lua_values.go). It mirrors that read
	// exactly, so GetScale and GetFloatValue(OBJECT_FIELD_SCALE_X)
	// never disagree. SetScale below still broadcasts nothing; the
	// indexed-value SetFloatValue path is the broadcasting writer.
	methods["GetScale"] = luaNoArgs(func() any {
		if s.scale != 0 {
			return float64(s.scale)
		}
		return float64(s.auraObjectScale())
	})
	methods["SetScale"] = func(_ context.Context, args []any) ([]any, error) {
		value, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.scale = value
		s.sendPlayerUpdate()
		return nil, nil
	}
	methods["EmoteState"] = func(_ context.Context, args []any) ([]any, error) {
		value, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.emoteState = value
		return nil, nil
	}
	methods["SetPlayerLock"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("SetPlayerLock requires a boolean")
		}
		value, ok := args[0].(bool)
		if !ok {
			return nil, fmt.Errorf("SetPlayerLock requires a boolean")
		}
		s.playerLocked = value
		// Eluna Player:SetPlayerLock (PlayerMethods.h:1649-1654):
		// lock sets UNIT_FLAG_PACIFIED|UNIT_FLAG_SILENCED and takes
		// client control (SetClientControl(player, 0)); unlock clears
		// the flags and restores it. The unlock leg honours the
		// SetClientControl FLEEING/CONFUSED override
		// (Player.cpp:24252-24253): a feared or confused player stays
		// uncontrolled until the last such aura clears.
		if s.player != nil {
			if value {
				s.player.UnitFlags |= unitFlagPacified | unitFlagSilenced
			} else {
				s.player.UnitFlags &^= unitFlagPacified | unitFlagSilenced
			}
			s.sendPlayerUpdate()
		}
		allowMove := !value
		if allowMove && (s.hasAuraType(spellAuraModFear) || s.hasAuraType(spellAuraModConfuse)) {
			allowMove = false
		}
		s.sendClientControl(s.playerGUID, allowMove)
		return nil, nil
	}
	methods["GossipComplete"] = s.luaGossipComplete
	methods["GossipClearMenu"] = s.luaGossipClearMenu
	methods["GossipMenuAddItem"] = s.luaGossipMenuAddItem
	methods["GossipSendMenu"] = s.luaGossipSendMenu
	// GetGossipTextId is Player::GetGossipTextId (PlayerMethods.h:1405-1410;
	// Player.cpp:14703-14727): the gossip_menu TextID for the source's
	// default menu, DEFAULT_GOSSIP_MESSAGE (0x00FFFFFF) when the source
	// has no menu or no row's conditions pass. The menu scan is the
	// shared loadGossipMenuTitleID arm (gossip.go); the default menu
	// comes from the creature object's GossipMenuID field (or a
	// creature_template lookup for event-surface objects, which carry
	// no such field) and, for gameobjects, from the questgiver/goober
	// template arm (Player.cpp:14729-14739). A non-creature/non-GO
	// source reads the default, matching the C++ default arm (menu 0);
	// a missing or non-object arg errors like Eluna's CHECKOBJ.
	methods["GetGossipTextId"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("worldobject is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("worldobject is required")
		}
		entry, ok := objectUint32Field(obj, "Entry")
		if !ok {
			return nil, fmt.Errorf("worldobject is required")
		}
		guid, _ := objectUint64Field(obj, "GUID")
		var menuID uint32
		switch obj.Type {
		case "Creature":
			if id, ok := objectUint32Field(obj, "GossipMenuID"); ok {
				menuID = id
			} else if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
				var gossipMenuID int64
				if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT gossip_menu_id FROM creature_template WHERE entry = ?", entry).Scan(&gossipMenuID); err == nil {
					menuID = uint32(gossipMenuID)
				}
			}
		case "GameObject":
			var goType int64
			if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
				_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT type FROM gameobject_template WHERE entry = ?", entry).Scan(&goType)
			}
			menuID = s.gameObjectDefaultGossipMenuID(ctx, entry, uint8(goType))
		default:
			return []any{uint32(0x00FFFFFF)}, nil
		}
		textID, err := s.loadGossipMenuTitleID(ctx, menuID, entry, guid)
		if err != nil {
			return nil, err
		}
		return []any{textID}, nil
	}
	// NpcBot hire-state queries for the botgiver Lua port
	// (lua_scripts/world/botgiver.lua, port of script_bot_giver in
	// src/server/game/AI/NpcBots/botgiver.cpp). The gossip-hire flow is the
	// only C++ caller of BotMgr::AddBot(bot, takeMoney=true); the paid-hire
	// entry point it drives is NPCBotManager.Recruit.
	npcBots := func() *NPCBotManager {
		if s == nil || s.server == nil || s.server.Features == nil {
			return nil
		}
		return s.server.Features.NPCBots
	}
	methods["IsNpcBotEnabled"] = luaNoArgs(func() any {
		mgr := npcBots()
		return mgr != nil && mgr.Config().Enable
	})
	methods["GetNpcBotsCount"] = luaNoArgs(func() any {
		mgr := npcBots()
		if mgr == nil {
			return uint32(0)
		}
		return uint32(mgr.CountByOwner(uint32(s.playerGUID)))
	})
	methods["GetMaxNpcBots"] = luaNoArgs(func() any {
		mgr := npcBots()
		if mgr == nil {
			return uint32(0)
		}
		return mgr.MaxNPCBots()
	})
	methods["IsNpcBotClassEnabled"] = func(_ context.Context, args []any) ([]any, error) {
		class, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mgr := npcBots()
		if mgr == nil {
			return []any{false}, nil
		}
		return []any{mgr.IsClassEnabled(uint8(class))}, nil
	}
	methods["GetMaxNpcBotsPerClass"] = luaNoArgs(func() any {
		mgr := npcBots()
		if mgr == nil {
			return uint32(0)
		}
		return mgr.MaxNPCBotsPerClass()
	})
	methods["GetNpcBotClassCount"] = func(_ context.Context, args []any) ([]any, error) {
		class, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mgr := npcBots()
		if mgr == nil {
			return []any{uint32(0)}, nil
		}
		return []any{mgr.ClassBotCount(uint32(s.playerGUID), uint8(class))}, nil
	}
	// GetFreeNpcBotCount(class) / GetFreeNpcBot(class, index) expose the
	// hireable bots of one class == the botgiver HIRE_CLASS menu loop over
	// _existingBots; names come from creature_template. Index-based (rather
	// than a table) because the Lua value pusher only handles scalars.
	methods["GetFreeNpcBotCount"] = func(_ context.Context, args []any) ([]any, error) {
		class, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mgr := npcBots()
		if mgr == nil {
			return []any{uint32(0)}, nil
		}
		return []any{uint32(len(mgr.FreeBotEntries(uint8(class))))}, nil
	}
	methods["GetFreeNpcBot"] = func(ctx context.Context, args []any) ([]any, error) {
		class, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		index, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		mgr := npcBots()
		if mgr == nil {
			return []any{uint32(0), ""}, nil
		}
		entries := mgr.FreeBotEntries(uint8(class))
		if int(index) >= len(entries) {
			return []any{uint32(0), ""}, nil
		}
		entry := entries[index]
		return []any{entry, s.npcbotTemplateName(ctx, entry)}, nil
	}
	// GetNpcBotName(entry) resolves a bot entry to its creature_template
	// name == Creature::GetName() for the HIRE_ENTRY busy whisper.
	methods["GetNpcBotName"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.npcbotTemplateName(ctx, entry)}, nil
	}
	// GetNpcBotClass(entry) is bot_ai::_botclass for the per-bot hire
	// menu (lua_scripts/world/bothire.lua, port of the bot_ai.cpp
	// free-bot hire arms at :5279-5336 + :7202-7270): 0 when the entry
	// is not a known bot.
	methods["GetNpcBotClass"] = func(_ context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mgr := npcBots()
		if mgr == nil {
			return []any{uint32(0)}, nil
		}
		extras, ok := mgr.Extras(entry)
		if !ok {
			return []any{uint32(0)}, nil
		}
		return []any{uint32(extras.Class)}, nil
	}
	// GetNpcBotOwnerGuid(entry) is bot_ai::_ownerGuid (the owner
	// character's counter, 0 == free == bot_ai::IAmFree, bot_ai.cpp:10552)
	// for the per-bot hire menu's outer player-guid/owner gate.
	methods["GetNpcBotOwnerGuid"] = func(_ context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mgr := npcBots()
		if mgr == nil {
			return []any{uint32(0)}, nil
		}
		data, ok := mgr.Get(entry)
		if !ok {
			return []any{uint32(0)}, nil
		}
		return []any{data.Owner}, nil
	}
	// GetNpcBotCost(level, class) is BotMgr::GetNpcBotCost
	// (botmgr.cpp:1014), the hire price shown in the botgiver HIRE menu
	// labels and re-checked in the HIRE_CLASS arm.
	methods["GetNpcBotCost"] = func(_ context.Context, args []any) ([]any, error) {
		level, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		class, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		mgr := npcBots()
		if mgr == nil {
			return []any{uint64(0)}, nil
		}
		return []any{mgr.HireCost(uint8(level), uint8(class))}, nil
	}
	// RecruitNpcBot(entry) is the botgiver HIRE_ENTRY arm's paid hire:
	// NPCBotManager.Recruit == BotMgr::AddBot(bot, takeMoney=true), the
	// takeMoney=true path the gossip-hire arms always take (bot_ai.cpp:343
	// SetBotOwner pre-filters owned bots in both gossip arms, so the
	// takeMoney=false case never reaches AddBot from gossip). Returns the
	// BotAssignResult code (BotAddSuccess == 0x100 on success).
	methods["RecruitNpcBot"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		mgr := npcBots()
		if mgr == nil {
			return []any{uint16(BotAddDisabled)}, nil
		}
		result, err := mgr.Recruit(ctx, uint32(s.playerGUID), entry)
		if err != nil {
			return nil, err
		}
		return []any{uint16(result)}, nil
	}
	methods["SetBinding"] = func(_ context.Context, _ []any) ([]any, error) { return nil, nil }
	methods["SetNotRefundable"] = func(_ context.Context, _ []any) ([]any, error) { return nil, nil }
	// IsCasting is UnitMethods::IsCasting (UnitMethods.h:546-554, Trinity):
	// HasUnitState(UNIT_STATE_CASTING). Go's cast state is s.activeCast
	// plus the channel: Unit::SetCurrentCastSpell adds UNIT_STATE_CASTING
	// for channeled spells too (Unit.cpp:3107), and it persists through
	// the channel.
	methods["IsCasting"] = func(_ context.Context, _ []any) ([]any, error) {
		s.castMu.Lock()
		casting := s.activeCast != nil || (s.activeChannel != nil && !s.activeChannel.Stopped)
		s.castMu.Unlock()
		return []any{casting}, nil
	}
	// HasUnitState is UnitMethods::HasUnitState (UnitMethods.h:562-573,
	// Trinity): Unit::HasUnitState, the (m_state & f) != 0 any-bit read.
	// The live leg plus the session script mask live in lua_unit_state.go.
	methods["HasUnitState"] = func(_ context.Context, args []any) ([]any, error) {
		state, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.playerUnitStateHas(state)}, nil
	}
	// AddUnitState is UnitMethods::AddUnitState (UnitMethods.h:2651-2662):
	// Unit::AddUnitState, the m_state |= f write. Mask-only on the
	// player (lua_unit_state.go header: no live slot is written).
	methods["AddUnitState"] = func(_ context.Context, args []any) ([]any, error) {
		state, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.playerUnitStateAdd(state)
		return nil, nil
	}
	// ClearUnitState is UnitMethods::ClearUnitState (UnitMethods.h:2668-2681):
	// Unit::ClearUnitState, the m_state &= ~f write. Mask-only on the
	// player; a live-held leg still reads true (lua_unit_state.go).
	methods["ClearUnitState"] = func(_ context.Context, args []any) ([]any, error) {
		state, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		s.playerUnitStateClear(state)
		return nil, nil
	}
	// StopSpellCast is UnitMethods::StopSpellCast (UnitMethods.h:2532-2537):
	// Unit::CastStop (Unit.cpp:980-985) interrupts every current non-melee
	// spell except except_spellid; the Eluna arg defaults to 0. The loop
	// covers CURRENT_GENERIC_SPELL, CURRENT_CHANNELED_SPELL and
	// CURRENT_AUTOREPEAT_SPELL (InterruptSpell, Unit.cpp:3140-3172) — the
	// channel and autorepeat legs ride the same except gate (a matching
	// spell ID is left running), mirroring the silence-prevention
	// twin's three-slot snapshot (spells.go:35836).
	methods["StopSpellCast"] = func(_ context.Context, args []any) ([]any, error) {
		var spellID uint32
		if len(args) > 0 {
			id, err := luaUint32Arg(args, 0)
			if err != nil {
				return nil, err
			}
			spellID = id
		}
		s.castMu.Lock()
		cur := s.activeCast
		channel := s.activeChannel
		repeatSpell := s.autoRepeatSpell
		s.castMu.Unlock()
		if cur != nil && (spellID == 0 || cur.SpellID != spellID) {
			s.interruptCurrentCast()
		}
		if channel != nil && !channel.Stopped && (spellID == 0 || channel.SpellID != spellID) {
			s.interruptCurrentChannel()
		}
		if repeatSpell != 0 && repeatSpell != spellID {
			s.cancelAutoRepeatOnInterrupt()
		}
		return nil, nil
	}
	// PerformEmote is UnitMethods::PerformEmote (UnitMethods.h:2041-2049):
	// Unit::HandleEmoteCommand sends SMSG_EMOTE (u32 emote + u64 guid) via
	// SendMessageToSet — self write plus visibility-set fan-out skipping self.
	methods["PerformEmote"] = func(_ context.Context, args []any) ([]any, error) {
		emote, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		pkt := protocol.NewBuffer(12)
		pkt.WriteU32(emote)
		pkt.WriteU64(s.playerGUID)
		if err := s.write(uint16(protocol.OpcodeSMSG_EMOTE), pkt.Bytes(), true); err != nil {
			return nil, err
		}
		s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_EMOTE), pkt.Bytes())
		return nil, nil
	}
	// ClearThreatList is UnitMethods::ClearThreatList
	// (UnitMethods.h:1992-1999): ThreatManager::ClearAllThreat. Go has no
	// per-player threat manager, so the player leg is a no-op; the
	// creature object carries the real arm (lua_objects.go).
	methods["ClearThreatList"] = func(_ context.Context, _ []any) ([]any, error) { return nil, nil }
	// Eluna combo-point methods (PlayerMethods.h:1201-1226, 2715-2733).
	// GetComboPoints is the no-arg Unit::GetComboPoints overload
	// (Unit.h:1579): the banked count regardless of target. GetComboTarget
	// is the TRINITY arm (player->GetComboTarget()): the banked unit as a
	// Lua object, nil when nothing is banked. ClearComboPoints is
	// Unit::ClearComboPoints (Unit.cpp:10674-10687) via the gated
	// session clear (retain-aura strip inside, after the no-target
	// early return).
	methods["AddComboPoints"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 2 {
			return nil, fmt.Errorf("AddComboPoints requires a target and a count")
		}
		object, ok := args[0].(*scripting.Object)
		if !ok || object == nil {
			return nil, fmt.Errorf("AddComboPoints requires a unit target")
		}
		targetGUID, ok := objectUint64Field(object, "GUID")
		if !ok || targetGUID == 0 {
			return nil, fmt.Errorf("AddComboPoints requires a unit target")
		}
		count, err := luaInt64Arg(args, 1)
		if err != nil || count < math.MinInt8 || count > math.MaxInt8 {
			return nil, fmt.Errorf("AddComboPoints count must be int8")
		}
		s.addSessionComboPoints(targetGUID, int8(count))
		return nil, nil
	}
	methods["ClearComboPoints"] = func(_ context.Context, _ []any) ([]any, error) {
		s.clearSessionComboPoints()
		return nil, nil
	}
	// Duel-reset methods for duel_reset.cpp's DuelResetScript (the Lua
	// port subscribes to PlayerEventDuelStart/PlayerEventDuelEnd). The
	// ResetDuelCooldowns / ResetDuelHealthMana config gates live inside
	// the session methods (engine/world/duel_reset.go); the scripting
	// runtime has no world-config bridge.
	methods["SaveDuelCooldownState"] = func(_ context.Context, _ []any) ([]any, error) {
		s.saveDuelCooldownState()
		return nil, nil
	}
	methods["ResetDuelSpellCooldowns"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) < 1 {
			return nil, fmt.Errorf("ResetDuelSpellCooldowns requires the onStart flag")
		}
		onStart, ok := args[0].(bool)
		if !ok {
			return nil, fmt.Errorf("ResetDuelSpellCooldowns requires a boolean onStart flag")
		}
		s.resetDuelSpellCooldowns(onStart)
		return nil, nil
	}
	methods["RestoreDuelCooldownState"] = func(_ context.Context, _ []any) ([]any, error) {
		s.restoreDuelCooldownState()
		return nil, nil
	}
	methods["SaveDuelHealth"] = func(_ context.Context, _ []any) ([]any, error) {
		s.saveDuelHealth()
		return nil, nil
	}
	methods["RestoreDuelHealth"] = func(_ context.Context, _ []any) ([]any, error) {
		s.restoreDuelHealth()
		return nil, nil
	}
	methods["SaveDuelMana"] = func(_ context.Context, _ []any) ([]any, error) {
		s.saveDuelMana()
		return nil, nil
	}
	methods["RestoreDuelMana"] = func(_ context.Context, _ []any) ([]any, error) {
		s.restoreDuelMana()
		return nil, nil
	}
	methods["ResetAllPowers"] = func(_ context.Context, _ []any) ([]any, error) {
		s.resetAllPowers()
		return nil, nil
	}
	methods["GetComboPoints"] = luaNoArgs(func() any { return s.sessionComboPoints(0) })
	methods["GetComboTarget"] = func(ctx context.Context, _ []any) ([]any, error) {
		if s.comboTargetGUID == 0 {
			return []any{nil}, nil
		}
		if player := s.server.findPlayer(s.comboTargetGUID); player != nil {
			return []any{player}, nil
		}
		if creature := s.luaCreature(ctx, s.comboTargetGUID); creature != nil {
			return []any{creature}, nil
		}
		return []any{nil}, nil
	}
	// Eluna session/account methods (PlayerMethods.h:862-866, 1495-1519,
	// 1550-1579). GetLatency is WorldSession::GetLatency in ms; the account
	// id/name are the login values; GetPlayerIP is
	// WorldSession::GetRemoteAddress (no port).
	methods["GetLatency"] = luaNoArgs(func() any { return s.latency.Load() })
	methods["GetAccountId"] = luaNoArgs(func() any { return s.accountID })
	methods["GetAccountName"] = luaNoArgs(func() any { return s.accountName })
	methods["GetPlayerIP"] = luaNoArgs(func() any { return s.remoteIP() })
	// Eluna time/talent/reputation/guild methods (PlayerMethods.h:1002,
	// 1155-1167, 1169-1199, 1508-1516, 1227-1232). GetLevelPlayedTime is
	// flushed like Player::Update's m_Played_time accumulation so the read
	// is current. GetInGameTime returns the login-time server-uptime value
	// (CharacterHandler.cpp:856), not played time. GetFreeTalentPoints is
	// the PLAYER_CHARACTER_POINTS1 twin. GetGuildName pushes nil for the
	// guildless, like the C++ early return.
	methods["GetLevelPlayedTime"] = luaNoArgs(func() any {
		s.updatePlayedTime(time.Now())
		return state.LevelPlayedTime
	})
	methods["GetInGameTime"] = luaNoArgs(func() any { return s.loginGameTimeMS })
	methods["GetFreeTalentPoints"] = luaNoArgs(func() any { return freeTalentPoints(state, s.talentRate()) })
	// Eluna Player talent methods (PlayerMethods.h:32-48, 2107-2116,
	// 2653-2686, 3705-3719; Player.cpp:3957-4087, 4171-4175, 9612-9630,
	// 25460-25559). HasTalent resolves the spell to its talent rank via
	// TalentBySpell and compares against the learned rank for that spec:
	// the C++ map is keyed by spell, so a different rank of the same
	// talent reads false. Spec >= 2 (MAX_TALENT_SPECS) reads nil, the
	// Eluna early return. The active spec reads the in-memory map; any
	// other spec reads its stored rows via loadTalentsForGroup.
	// LearnTalent runs the shared learn arm and always resends the
	// talent frame, then fires event 39 on success (the C++ learn path
	// fires OnLearnTalents only after a successful learn). ResetTalents
	// defaults no_cost to true like CHECKVAL<bool>(L, 2, true); event 17
	// fires on entry (ScriptMgr::OnPlayerTalentsReset runs before the
	// no-talents early return), and the frame is resent exactly once:
	// resetTalents already sends on success, so the binding sends only
	// on its false paths. ResetTalentsCost reads the escalating ladder
	// (resetTalentsCost). ResetPetTalents runs the shared hunter-pet arm
	// and resends the pet frame exactly once the same way.
	// SetFreeTalentPoints is Player::SetFreeTalentPoints
	// (Player.cpp:4087): the PLAYER_CHARACTER_POINTS1 write plus the
	// talents-frame resend, with the OnFreeTalentPointsChanged hook
	// (event 16) fired from the set itself. Go stores the value as a
	// session-lifetime override honored by both freeTalentPoints
	// twins; learn decrements it by the gated cost, reset and
	// level-up clear it (Player.cpp:4064, GiveLevel:2745), and login
	// recomputes from level minus spent (InitTalentForLevel), so it
	// does not persist.
	methods["SetFreeTalentPoints"] = func(ctx context.Context, args []any) ([]any, error) {
		points, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		// The override write + event-16 fire live in the shared
		// setFreeTalentPointsOverride (skills.go), matching
		// Player::SetFreeTalentPoints (Player.cpp:4087-4090).
		s.setFreeTalentPointsOverride(ctx, points)
		_ = s.sendTalentsInfo(false)
		return []any{}, nil
	}
	methods["HasTalent"] = func(_ context.Context, args []any) ([]any, error) {
		spellID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		spec, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if spec >= 2 {
			return []any{nil}, nil
		}
		if s.server == nil || s.server.Data == nil {
			return []any{false}, nil
		}
		talentID, rank, ok := s.server.Data.TalentBySpell(spellID)
		if !ok {
			return []any{false}, nil
		}
		talents := state.Talents
		if uint8(spec) != state.ActiveTalentGroup {
			talents = s.loadTalentsForGroup(uint8(spec))
		}
		learned, has := talents[talentID]
		return []any{has && learned == rank}, nil
	}
	methods["LearnTalent"] = func(ctx context.Context, args []any) ([]any, error) {
		talentID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		rank, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		// The OnLearnTalents fire lives inside the shared learnTalent
		// (skills.go), which covers this binding and both client opcode
		// paths, matching Player::LearnTalent (Player.cpp:25559).
		s.learnTalent(ctx, talentID, rank)
		_ = s.sendTalentsInfo(false)
		return nil, nil
	}
	methods["ResetTalents"] = func(ctx context.Context, args []any) ([]any, error) {
		noCost := true
		if len(args) > 0 {
			if b, ok := args[0].(bool); ok {
				noCost = b
			}
		}
		// The OnTalentsReset fire lives inside the shared resetTalents
		// (skills.go), which covers this binding, the at-login reset,
		// the .reset talents command and the talent-wipe confirm,
		// matching Player::ResetTalents (Player.cpp:3992).
		if !s.resetTalents(ctx, noCost) {
			_ = s.sendTalentsInfo(false)
		}
		return nil, nil
	}
	methods["ResetTalentsCost"] = luaNoArgs(func() any { return s.resetTalentsCost() })
	methods["ResetPetTalents"] = func(ctx context.Context, _ []any) ([]any, error) {
		if !s.resetActivePetTalents(ctx) {
			_ = s.sendTalentsInfo(true)
		}
		return nil, nil
	}
	// Eluna Player achievement methods (PlayerMethods.h:55-64, 2068-2076,
	// 2124-2131; Player.cpp:25430-25432, 25455-25458; AchievementMgr.cpp:486-508,
	// 1629-1632). HasAchieved is a plain earned-map lookup with no DBC gate
	// (C++ HasAchieved reads m_completedAchievements only). SetAchievement
	// no-ops on a DBC miss (the C++ LookupEntry guard) and otherwise runs
	// the shared complete arm, which itself no-ops on already-earned and
	// counter achievements; the DBC gate also keeps a nil-server session
	// from reaching completeAchievement's server dereference.
	// ResetAchievements runs the shared reset arm; its CheckAll re-fill leg
	// stays out (see resetAchievements).
	methods["HasAchieved"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		_, has := s.earnedAchievements[id]
		return []any{has}, nil
	}
	methods["SetAchievement"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.knownAchievement(id) {
			s.completeAchievement(id)
		}
		return nil, nil
	}
	methods["ResetAchievements"] = func(ctx context.Context, _ []any) ([]any, error) {
		s.resetAchievements(ctx)
		return nil, nil
	}
	// ResetAchievementCriteria is Player::ResetAchievementCriteria
	// (AchievementMgr.cpp:510-533) on the player surface: resets the
	// progress of every criteria whose requirement slot carries exactly
	// (condition, assetID). The optional third argument is C++
	// evenIfCriteriaComplete (default false); the algalon supermassive-fail
	// arm passes true, resetting already-completed criteria. Backs the
	// algalon supermassive-fail arm (boss_algalon_the_observer.cpp:1230-1234:
	// condition ACHIEVEMENT_CRITERIA_CONDITION_NO_SPELL_HIT 9, asset = the
	// spell id), carried on the caster-side SpellHitTarget leg (event 15).
	methods["ResetAchievementCriteria"] = func(_ context.Context, args []any) ([]any, error) {
		condition, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		assetID, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		evenIfComplete := false
		if len(args) > 2 && args[2] != nil {
			if v, err := luaUint32Arg(args, 2); err == nil && v != 0 {
				evenIfComplete = true
			}
		}
		s.resetAchievementCriteriaByCondition(condition, assetID, evenIfComplete)
		return nil, nil
	}
	methods["GetReputation"] = func(_ context.Context, args []any) ([]any, error) {
		faction, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.reputationStanding(faction)}, nil
	}
	methods["GetGuildName"] = func(ctx context.Context, _ []any) ([]any, error) {
		if state.GuildID == 0 {
			return []any{nil}, nil
		}
		return []any{s.server.getGuildName(ctx, state.GuildID)}, nil
	}
	// Eluna Player:GetGuild/GetGroup (PlayerMethods.h:1535/1546). GetGuild
	// pushes the player's live Guild object, nil when guildless like
	// Eluna::Push((Guild*)nullptr); GetGroup pushes the live Group object,
	// nil when the player is not in a group.
	methods["GetGuild"] = func(ctx context.Context, _ []any) ([]any, error) {
		var out any
		if guild := s.luaGuildObject(ctx, state.GuildID); guild != nil {
			out = guild
		}
		return []any{out}, nil
	}
	methods["GetGroup"] = func(_ context.Context, _ []any) ([]any, error) {
		var out any
		if s.groupID != 0 {
			if group := groupLuaObject(s.server, s.server.findGroupByID(s.groupID)); group != nil {
				out = group
			}
		}
		return []any{out}, nil
	}
	// GetGroupInvite is Player::GetGroupInvite (PlayerMethods.h:933-937;
	// Player.h:2083): the Group the player is invited to, nil when no
	// invite is pending. Go stores the pending invite as the inviter's
	// GUID (pendingGroupLeader), not a Group object, so the group is
	// resolved the way the accept path does (group.go): the inviter's
	// live group, else a group the inviter leads (a zoning/offline
	// leader's created group), else nil. An invite from a groupless
	// inviter has no Go group yet — C++ materializes an uncreated
	// Group there, Go creates it only on accept — so it reads nil.
	methods["GetGroupInvite"] = func(_ context.Context, _ []any) ([]any, error) {
		var out any
		if s.pendingGroupLeader != 0 && s.server != nil {
			var g *groupState
			if leader := s.server.findSessionByGUID(s.pendingGroupLeader); leader != nil && leader.groupID != 0 {
				g = s.server.findGroupByID(leader.groupID)
			}
			if g == nil {
				s.server.groupsMu.RLock()
				for _, grp := range s.server.groups {
					if grp.LeaderGUID == s.pendingGroupLeader {
						g = grp
						break
					}
				}
				s.server.groupsMu.RUnlock()
			}
			if group := groupLuaObject(s.server, g); group != nil {
				out = group
			}
		}
		return []any{out}, nil
	}
	// luaGroupInviteTarget resolves a Player object argument to its live
	// session, the CHECKOBJ<Player> twin shared by GroupInvite and
	// GroupCreate: only a live session can hold a group or a pending
	// invite, so an unresolvable argument errors like the sibling
	// player-argument methods instead of reading a nil group.
	luaGroupInviteTarget := func(args []any) (*session, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("player is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("player is required")
		}
		guid, ok := objectUint64Field(obj, "GUID")
		if !ok || guid == 0 || s.server == nil {
			return nil, fmt.Errorf("player is required")
		}
		invited := s.server.findSessionByGUID(guid)
		if invited == nil || invited.player == nil {
			return nil, fmt.Errorf("player is required")
		}
		return invited, nil
	}
	// luaInviteGroup resolves the group an invite goes into (the
	// GroupInvite arm of PlayerMethods.h:3968-3972): the caller's group,
	// with a BG group substituted by the original group stashed by
	// SetBattlegroundOrBattlefieldRaid, or nil when the caller is
	// groupless or rides a BG raid with no original.
	luaInviteGroup := func() *groupState {
		if s.groupID == 0 || s.server == nil {
			return nil
		}
		g := s.server.findGroupByID(s.groupID)
		if g != nil && g.isBGGroup() {
			if s.originalGroupID == 0 {
				return nil
			}
			return s.server.findGroupByID(s.originalGroupID)
		}
		return g
	}
	// GetNextRandomRaidMember is Player::GetNextRandomRaidMember
	// (PlayerMethods.h:909-916; Player.cpp:24394-24417): a random group
	// member other than the caller, within radius by IsWithinDistInMap
	// (Object.cpp:1238-1240: same map, phase overlap, 3D distance plus
	// both combat reaches), skipping invisibility-aura holders and
	// hostiles (the C++ comment's duel arm included: a duel opponent
	// with both DuelTeam values set reads hostile; controlled-by-enemy
	// has no Go member model, members are players only). Nil when
	// ungrouped or when no member passes. Go's roster is online-only,
	// so offline slots never resolve, matching the C++ map iteration.
	methods["GetNextRandomRaidMember"] = func(_ context.Context, args []any) ([]any, error) {
		radius, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.groupID == 0 || s.server == nil || s.player == nil {
			return []any{nil}, nil
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil {
			return []any{nil}, nil
		}
		s.server.groupsMu.RLock()
		memberGUIDs := make([]uint64, 0, len(group.Members))
		for _, m := range group.Members {
			memberGUIDs = append(memberGUIDs, m.GUID)
		}
		s.server.groupsMu.RUnlock()
		ownReach := float64(s.player.CombatReach)
		if ownReach <= 0 {
			ownReach = 1.5
		}
		ownPhase := luaRangePhase(s.currentPlayerPhaseMask())
		var near []*session
		for _, guid := range memberGUIDs {
			if guid == s.playerGUID {
				continue
			}
			cand := s.server.findSessionByGUID(guid)
			if cand == nil || cand.player == nil {
				continue
			}
			if cand.player.Map != s.player.Map || cand.player.InstanceID != s.player.InstanceID {
				continue
			}
			if luaRangePhase(cand.currentPlayerPhaseMask())&ownPhase == 0 {
				continue
			}
			candReach := float64(cand.player.CombatReach)
			if candReach <= 0 {
				candReach = 1.5
			}
			dx := float64(cand.player.X - s.player.X)
			dy := float64(cand.player.Y - s.player.Y)
			dz := float64(cand.player.Z - s.player.Z)
			if math.Sqrt(dx*dx+dy*dy+dz*dz) > float64(radius)+ownReach+candReach {
				continue
			}
			if cand.hasAuraType(spellAuraInvisibility) {
				continue
			}
			if s.server.playerHostileToUnit(s, cand.effectiveFactionTemplate(cand.player.Race)) {
				continue
			}
			if s.duelPartner == guid && s.player.DuelTeam != 0 && cand.player.DuelTeam != 0 {
				continue
			}
			near = append(near, cand)
		}
		if len(near) == 0 {
			return []any{nil}, nil
		}
		return []any{luaPlayerOrNil(near[rand.Intn(len(near))])}, nil
	}
	// GroupInvite is Player::GroupInvite (PlayerMethods.h:3948-4010):
	// false when the invited player already holds a group or a pending
	// invite (the Lua pre-check, stricter than Group::AddInvite's BG
	// arm); otherwise an invite into the caller's group when one
	// resolves (full groups refuse, like Group::IsFull), or a leader
	// invite for a new group when none does (which fails while the
	// caller holds a pending invite, the AddLeaderInvite arm). Success
	// sends SMSG_GROUP_INVITE to the invited player and fires
	// GROUP_EVENT_ON_MEMBER_INVITE: once for the invitee with an
	// existing group, twice for a groupless inviter (leader, then
	// invitee, over the packet path's ephemeral group object, whose
	// leader the C++ AddLeaderInvite arm supplies). The ephemeral
	// object is event-only: GetGroupInvite still reads nil for a
	// groupless inviter, since no group is stored until accept.
	methods["GroupInvite"] = func(ctx context.Context, args []any) ([]any, error) {
		invited, err := luaGroupInviteTarget(args)
		if err != nil {
			return nil, err
		}
		if invited.groupID != 0 || invited.pendingGroupLeader != 0 {
			return []any{false}, nil
		}
		group := luaInviteGroup()
		if group != nil {
			if s.server.groupSlotFull(ctx, group) {
				return []any{false}, nil
			}
			s.server.groupsMu.Lock()
			invited.pendingGroupLeader = s.playerGUID
			groupObj := groupLuaObject(s.server, group)
			s.server.groupsMu.Unlock()
			_ = invited.write(uint16(protocol.OpcodeSMSG_GROUP_INVITE), buildGroupInvite(1, s.player.Name), true)
			s.server.triggerGroupEvent(scripting.GroupEventOnMemberInvite, groupObj, invited.playerGUID)
			return []any{true}, nil
		}
		if s.pendingGroupLeader != 0 {
			return []any{false}, nil
		}
		invited.pendingGroupLeader = s.playerGUID
		ephemeral := scripting.NewGroupObject(groupGUID(0), scripting.GroupLive{
			Load: func() (scripting.GroupSnapshot, bool) {
				return scripting.GroupSnapshot{
					LeaderGUID: s.playerGUID,
					Members:    []scripting.GroupMemberLive{{GUID: s.playerGUID}},
				}, true
			},
			Players: s.server.luaPlayers,
		})
		s.server.triggerGroupEvent(scripting.GroupEventOnMemberInvite, ephemeral, s.playerGUID)
		s.server.triggerGroupEvent(scripting.GroupEventOnMemberInvite, ephemeral, invited.playerGUID)
		if s.server.Features != nil && s.server.Features.LFG != nil &&
			s.server.Features.LFG.GetOptions()&(LFGOptionEnableDungeonFinder|LFGOptionEnableRaidBrowser) != 0 {
			if s.server.Features.LFG.Leave(s.playerGUID) {
				_ = s.sendLFGUpdatePlayer(LFGUpdateRemovedFromQueue, LFGQueueEntry{GUID: s.playerGUID, State: LFGStateNone})
			} else if prop := s.server.Features.LFG.DeclineProposalForPlayer(s.playerGUID); prop != nil {
				s.server.sendLFGProposalDeclined(prop)
			}
		}
		_ = invited.write(uint16(protocol.OpcodeSMSG_GROUP_INVITE), buildGroupInvite(1, s.player.Name), true)
		return []any{true}, nil
	}
	// GroupCreate is Player::GroupCreate (PlayerMethods.h:4012-4063):
	// nil when the caller or the invited player already holds a group;
	// each side's pending invite is withdrawn first (UninviteFromGroup,
	// whose created-group disband arm has no Go target: a pending
	// invite into a created group leaves that group's member count
	// untouched). The group is created at once, the accept path's
	// creation shape (leader difficulties, group-loot defaults, DB rows
	// when a store is present, leader flag), then the invited player
	// joins as a party member with a list broadcast, the LFG-leave and
	// member-add event of the accept path's AddMember arm.
	methods["GroupCreate"] = func(ctx context.Context, args []any) ([]any, error) {
		invited, err := luaGroupInviteTarget(args)
		if err != nil {
			return nil, err
		}
		if s.groupID != 0 || invited.groupID != 0 {
			return []any{nil}, nil
		}
		srv := s.server
		srv.groupsMu.Lock()
		s.pendingGroupLeader = 0
		invited.pendingGroupLeader = 0
		g := &groupState{
			ID:            newGroupID(),
			LeaderGUID:    s.playerGUID,
			LootMethod:    3,
			LootThreshold: 2,
			LooterGUID:    s.playerGUID,
			DungeonDiff:   s.player.DungeonDifficulty,
			RaidDiff:      s.player.RaidDifficulty,
		}
		g.Members = append(g.Members, groupMember{GUID: s.playerGUID, Name: s.player.Name})
		refreshGroupMaxEnchantingLevel(srv, g)
		srv.groups[g.ID] = g
		s.groupID = g.ID
		if srv.CharactersStore != nil && srv.CharactersStore.DB != nil {
			var nextID int64
			if err := srv.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) + 1 FROM `groups`").Scan(&nextID); err == nil && nextID > 0 {
				if _, err := srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_INS_GROUP"), uint32(nextID), s.playerGUID, g.LootMethod, g.LooterGUID, g.LootThreshold, 0, 0, 0, 0, 0, 0, 0, 0, g.GroupType, g.DungeonDiff, g.RaidDiff, g.MasterLooter); err == nil {
					g.DBID = uint32(nextID)
					_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_INS_GROUP_MEMBER"), g.DBID, s.playerGUID, 0, 0, 0)
				}
			}
		}
		g.Members = append(g.Members, groupMember{GUID: invited.playerGUID, Name: invited.player.Name})
		refreshGroupMaxEnchantingLevel(srv, g)
		invited.groupID = g.ID
		groupObj := groupLuaObject(srv, g)
		srv.groupsMu.Unlock()
		if g.DBID != 0 && srv.CharactersStore != nil && srv.CharactersStore.DB != nil {
			_, _ = srv.CharactersStore.ExecStatement(ctx, database.StatementID("CHAR_INS_GROUP_MEMBER"), g.DBID, invited.playerGUID, 0, 0, 0)
		}
		s.player.PlayerFlags = UpdatePlayerGroupLeaderFlag(s.player.PlayerFlags, true)
		s.sendPlayerUpdate()
		invited.instanceValid = invited.checkInstanceValidity(ctx, g)
		if srv.Features != nil && srv.Features.LFG != nil && srv.Features.LFG.GetOptions()&(LFGOptionEnableDungeonFinder|LFGOptionEnableRaidBrowser) != 0 && srv.Features.LFG.Leave(invited.playerGUID) {
			_ = invited.sendLFGUpdatePlayer(LFGUpdateRemovedFromQueue, LFGQueueEntry{GUID: invited.playerGUID, State: LFGStateNone})
		}
		srv.broadcastGroupList(g)
		now := time.Now()
		invited.groupStatsSnapshot = invited.currentGroupStatsChanged(ctx)
		invited.groupStatsInit = true
		invited.groupStatsDue = now.Add(5 * time.Second)
		full := invited.groupStatsSnapshot
		full.UpdateFlags = protocol.GroupUpdateFullMask
		srv.sendGroupStatsToOutOfRange(invited, protocol.BuildPartyMemberStatsChanged(full))
		srv.triggerGroupEvent(scripting.GroupEventOnMemberAdd, groupObj, invited.playerGUID)
		return []any{groupObj}, nil
	}
	// RemoveFromGroup is Player::RemoveFromGroup (PlayerMethods.h:2639-2647;
	// Player.h:1555): the no-group arm is a silent no-op, otherwise the
	// default-method removal shared with the GM .group remove command,
	// including its disband tail and member-remove event.
	methods["RemoveFromGroup"] = func(ctx context.Context, _ []any) ([]any, error) {
		if s.groupID == 0 || s.server == nil {
			return []any{}, nil
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil {
			return []any{}, nil
		}
		s.removeFromGroup(ctx, group, s, groupRemoveMethodDefault)
		return []any{}, nil
	}
	// GetSubGroup is Player::GetSubGroup (PlayerMethods.h:922-926;
	// Player.h:2089): the member's subgroup in the session group,
	// 0 when ungrouped or not a member (the Group::GetMemberGroup
	// miss arm).
	methods["GetSubGroup"] = luaNoArgs(func() any {
		if s.groupID == 0 || s.server == nil {
			return uint8(0)
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil {
			return uint8(0)
		}
		sub, ok := group.memberSubGroup(s.playerGUID)
		if !ok {
			return uint8(0)
		}
		return sub
	})
	// GetOriginalGroup/GetOriginalSubGroup are Player::GetOriginalGroup/
	// GetOriginalSubGroup (PlayerMethods.h:886-900; Player.h:2100-2102):
	// the group stashed by SetBattlegroundOrBattlefieldRaid while the
	// player rides a BG raid, and its subgroup. Go keeps them as
	// originalGroupID/originalSubGroup (battleground_group.go); both
	// read nil/0 outside a BG raid, and the restore path clears them.
	methods["GetOriginalGroup"] = func(_ context.Context, _ []any) ([]any, error) {
		var out any
		if s.originalGroupID != 0 && s.server != nil {
			if group := groupLuaObject(s.server, s.server.findGroupByID(s.originalGroupID)); group != nil {
				out = group
			}
		}
		return []any{out}, nil
	}
	methods["GetOriginalSubGroup"] = luaNoArgs(func() any {
		// An unlinked original-group ref defaults its subgroup to 0
		// (GroupReference.h); a stale value must not leak once the stash clears.
		if s.originalGroupID == 0 {
			return uint8(0)
		}
		return s.originalSubGroup
	})
	// IsInSameRaidWith is Player::IsInSameRaidWith (Player.cpp:2543):
	// the same player, or two players in the same non-nil group. The
	// Go twin is sameRaidGroup (gameobjects.go): Go has no raid/party
	// distinction, so a shared non-zero groupID is the raid test.
	// Backs the soulwell gossip gate (go_scripts.cpp:538-564).
	methods["IsInSameRaidWith"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("player is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("player is required")
		}
		otherGUID, ok := objectUint64Field(obj, "GUID")
		if !ok || otherGUID == 0 {
			return []any{false}, nil
		}
		if otherGUID == state.GUID {
			return []any{true}, nil
		}
		other := s.server.findSessionByGUID(otherGUID)
		return []any{sameRaidGroup(s, other)}, nil
	}
	// IsInSameGroupWith is Player::IsInSameGroupWith (PlayerMethods.h:555-559;
	// Player.cpp:2536-2540): the same player, or two players in the same
	// group in the same subgroup (Group::SameSubGroup). Go has no raid/
	// party distinction, so the subgroup equality is the whole delta
	// from IsInSameRaidWith above.
	methods["IsInSameGroupWith"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("player is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("player is required")
		}
		otherGUID, ok := objectUint64Field(obj, "GUID")
		if !ok || otherGUID == 0 {
			return []any{false}, nil
		}
		if otherGUID == state.GUID {
			return []any{true}, nil
		}
		other := s.server.findSessionByGUID(otherGUID)
		if other == nil || s.groupID == 0 || s.groupID != other.groupID {
			return []any{false}, nil
		}
		group := s.server.findGroupByID(s.groupID)
		if group == nil {
			return []any{false}, nil
		}
		sub, ok := group.memberSubGroup(s.playerGUID)
		if !ok {
			return []any{false}, nil
		}
		otherSub, ok := group.memberSubGroup(otherGUID)
		return []any{ok && sub == otherSub}, nil
	}
	// IsGroupVisibleFor is Player::IsGroupVisibleFor (Player.cpp:2525-2534):
	// the CONFIG_GROUP_VISIBILITY switch (Visibility.GroupMode, default 1
	// same-raid) via the stealth.go twin; a missing or non-object
	// argument errors like Eluna's CHECKOBJ, and a GUID with no live
	// session reads false.
	methods["IsGroupVisibleFor"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("player is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("player is required")
		}
		otherGUID, ok := objectUint64Field(obj, "GUID")
		if !ok || otherGUID == 0 {
			return []any{false}, nil
		}
		if otherGUID == state.GUID {
			return []any{true}, nil
		}
		other := s.server.findSessionByGUID(otherGUID)
		if other == nil {
			return []any{false}, nil
		}
		return []any{s.server.isGroupVisibleFor(s, other)}, nil
	}
	// IsVisibleForPlayer is Player::IsVisibleGloballyFor
	// (PlayerMethods.h:582-588, Player.cpp:22599): note the direction —
	// C++ asks whether the CALLER is visible to the argument player, not
	// whether the caller sees the argument, so the Go twin runs with
	// the argument as viewer and the caller as target (social.go). A
	// missing or non-object argument errors like Eluna's CHECKOBJ; a
	// GUID with no live session reads false, and the caller's own GUID
	// reads true without a lookup, matching the twin's self arm.
	methods["IsVisibleForPlayer"] = func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("player is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("player is required")
		}
		otherGUID, ok := objectUint64Field(obj, "GUID")
		if !ok || otherGUID == 0 {
			return []any{false}, nil
		}
		if otherGUID == state.GUID {
			return []any{true}, nil
		}
		other := s.server.findSessionByGUID(otherGUID)
		if other == nil {
			return []any{false}, nil
		}
		return []any{isVisibleGloballyFor(other, s)}, nil
	}
	// IsHonorOrXPTarget is Player::isHonorOrXPTarget
	// (PlayerMethods.h:568-574, Player.cpp:24064-24083): the victim
	// level must clear the caller's gray level — a nonzero
	// MinCreatureScaledXpRatio lets gray-level victims pass
	// (Player.cpp:24070), the same reading the death path uses.
	// Creature victims additionally fail as live
	// totems (isTotemGUID) or critters (creature_template.type 8, the
	// live-motion CreatureType twin); player victims take the gray
	// gate only; NPCBot/NPCBot-pet victims pass before the critter/totem
	// exclusion (Player.cpp:24076-24077). A missing
	// or non-unit argument errors like Eluna's CHECKOBJ<Unit>.
	methods["IsHonorOrXPTarget"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("unit is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("unit is required")
		}
		if obj.Type != "Player" && obj.Type != "Creature" {
			return nil, fmt.Errorf("unit is required")
		}
		victimLevel, ok := objectUint32Field(obj, "Level")
		if !ok {
			return []any{false}, nil
		}
		if victimLevel <= grayLevel(uint32(state.Level)) && creatureScaledXPRatio(s.server) == 0 {
			return []any{false}, nil
		}
		if obj.Type == "Creature" {
			entry, hasEntry := objectUint32Field(obj, "Entry")
			// Player::isHonorOrXPTarget (Player.cpp:24076-24077):
			// NPCBot and NPCBot-pet victims count as XP/honor targets
			// before the critter/totem exclusion
			// (Creature::IsNPCBotOrPet, Creature.cpp:3555-3558:
			// flags_extra NPCBOT/NPCBOT_PET).
			if hasEntry {
				if flagsExtra, ok := s.npcTemplateGate(ctx, entry); ok && flagsExtra&npcbotCreatureFlagMask != 0 {
					return []any{true}, nil
				}
			}
			guid, _ := objectUint64Field(obj, "GUID")
			if s.server != nil && s.server.isTotemGUID(guid) {
				return []any{false}, nil
			}
			if hasEntry && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
				var creatureType int64
				if err := s.server.WorldStore.DB.QueryRow("SELECT COALESCE(type, 0) FROM creature_template WHERE entry = ?", entry).Scan(&creatureType); err == nil && uint32(creatureType) == creatureTypeCritter {
					return []any{false}, nil
				}
			}
		}
		return []any{true}, nil
	}
	// Eluna WorldObject sound methods (WorldObjectMethods.h:1161-1242) —
	// replaces the old no-op PlayDirectSound stub.
	luaWorldObjectSoundMethods(s.server, s, s.playerGUID, methods)
	luaUnitVisualMethods(s.server, s.playerGUID, methods)
	// SetVisibleItemEnchantment ports the visual-only enchant write of the
	// custom weapon-visual scripts
	// (src/server/scripts/Custom/cs_npc_weapon_visual.cpp,
	// TrintyRetardsAI::SetVisual, and the denveous_stuff item script):
	// player->SetUInt16Value(PLAYER_VISIBLE_ITEM_1_ENCHANTMENT + (slot * 2),
	// 0, visual). The low uint16 of the enchantment update word is the
	// permanent enchant the client renders as the weapon glow; the high
	// uint16 (temporary enchant) is preserved, matching SetUInt16Value's
	// word write. slot is the equipment slot (EQUIPMENT_SLOT_MAINHAND = 15,
	// EQUIPMENT_SLOT_OFFHAND = 16); the update is ephemeral like the C++
	// field write — a relog rebuilds the word from item_instance
	// enchantments. Returns true when the visual was applied.
	methods["SetVisibleItemEnchantment"] = func(lctx context.Context, args []any) ([]any, error) {
		if s.player == nil {
			return []any{false}, nil
		}
		slot, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		visual, err := luaUint32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if slot >= uint32(playerVisibleItemCount) {
			return []any{false}, nil
		}
		pairs := strings.Fields(s.player.Equipment)
		base := int(slot) * 2
		var itemID, enchant uint64
		if base < len(pairs) {
			itemID, _ = strconv.ParseUint(pairs[base], 10, 32)
			if base+1 < len(pairs) {
				enchant, _ = strconv.ParseUint(pairs[base+1], 10, 32)
			}
		}
		if itemID == 0 {
			// C++: ChatHandler(player->GetSession()).PSendSysMessage("Equip
			// an item in that slot in order to change the look.")
			_ = s.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), protocol.BuildSystemChatMessage("Equip an item in that slot in order to change the look."), true)
			return []any{false}, nil
		}
		// C++ SetVisual subclass gate, a raw SubClass compare with no class
		// check (ItemTemplate.h:349-369, 400-401) — so armor 5/6 reject the
		// same way as weapon polearm/2h-mace 5/6:
		// shield 6, buckler 5, bow 2, gun 3, obsolete 9, exotic 11,
		// exotic2 12, misc 14, thrown 16, spear 17, crossbow 18, wand 19,
		// fishing pole 20.
		if data, dataErr := s.loadItemQueryData(lctx, uint32(itemID)); dataErr == nil {
			switch data.SubClass {
			case 2, 3, 5, 6, 9, 11, 12, 14, 16, 17, 18, 19, 20:
				return []any{false}, nil
			}
		}
		newEnchant := (uint32(enchant) & 0xFFFF0000) | (uint32(visual) & 0xFFFF)
		if newEnchant != uint32(enchant) {
			padded := make([]string, base+2)
			copy(padded, pairs)
			for i := len(pairs); i < base+2; i++ {
				padded[i] = "0"
			}
			padded[base] = strconv.FormatUint(itemID, 10)
			padded[base+1] = strconv.FormatUint(uint64(newEnchant), 10)
			s.player.Equipment = strings.Join(padded, " ") + " "
		}
		fields := map[int]uint32{
			int(playerVisibleItemStart) + int(slot)*2:     uint32(itemID),
			int(playerVisibleItemStart) + int(slot)*2 + 1: newEnchant,
		}
		if packet, perr := s.server.buildPlayerValuesUpdate(s.playerGUID, fields); perr == nil && packet != nil {
			_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
		s.server.broadcastPlayerValuesUpdateFromSession(s, fields)
		return []any{true}, nil
	}
	methods["GetItemByPos"] = func(_ context.Context, _ []any) ([]any, error) { return []any{nil}, nil }
	// GetItemByEntry/GetItemByGUID/GetEquippedItemBySlot are
	// Player::GetItemByEntry/GetItemByGuid/GetEquippedItemBySlot
	// (PlayerMethods.h:1301-1305, 1376-1403; Player.cpp:9994-10016,
	// 12979-13006). ByEntry scans inventory only — backpack, keyring,
	// equipped-bag contents, then equipment + equipped bags — and
	// never bank, despite the Eluna doc claiming otherwise; ByGuid
	// scans inventory + bank and needs no order (GUIDs are unique);
	// BySlot reads bag-0 slot < EQUIPMENT_SLOT_END (19), wider
	// slots read nil. All three resolve through sessionLuaItem, so
	// the returned object carries the instance/template surface;
	// a missing store, missing row, or query error reads nil, the
	// sessionLuaItem convention (the GetItemByPos stub stays as-is).
	methods["GetItemByEntry"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return []any{nil}, nil
		}
		item, _, _, _, ok := s.getItemByEntry(ctx, state.GUID, entry)
		if !ok {
			return []any{nil}, nil
		}
		if obj := s.sessionLuaItem(ctx, item); obj != nil {
			return []any{obj}, nil
		}
		return []any{nil}, nil
	}
	methods["GetItemByGUID"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("argument 1 is required")
		}
		guid, err := luaUint64(args[0])
		if err != nil {
			return nil, fmt.Errorf("argument 1 must be uint64")
		}
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return []any{nil}, nil
		}
		high := uint64(0x4000) << 48
		var item int64
		err = s.server.CharactersStore.DB.QueryRowContext(ctx,
			`SELECT item FROM character_inventory WHERE guid = ? AND item != 0 AND (item = ? OR item = ? OR item = ?) LIMIT 1`,
			state.GUID, guid, guid|high, guid&^high).Scan(&item)
		if err != nil || item == 0 {
			return []any{nil}, nil
		}
		if obj := s.sessionLuaItem(ctx, uint64(item)); obj != nil {
			return []any{obj}, nil
		}
		return []any{nil}, nil
	}
	methods["GetEquippedItemBySlot"] = func(ctx context.Context, args []any) ([]any, error) {
		slotValue, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		slot := uint8(slotValue)
		if slot >= 19 {
			return []any{nil}, nil
		}
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return []any{nil}, nil
		}
		var item int64
		err = s.server.CharactersStore.DB.QueryRowContext(ctx,
			`SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? AND item != 0 LIMIT 1`,
			state.GUID, slot).Scan(&item)
		if err != nil || item == 0 {
			return []any{nil}, nil
		}
		if obj := s.sessionLuaItem(ctx, uint64(item)); obj != nil {
			return []any{obj}, nil
		}
		return []any{nil}, nil
	}
	// DurabilityLoss/DurabilityPointsLoss/DurabilityLossAll/
	// DurabilityPointsLossAll/DurabilityPointLossForEquipSlot/
	// DurabilityRepair/DurabilityRepairAll are Player::Durability*
	// (PlayerMethods.h:2514-2625; Player.cpp:4890-5101) over the
	// items.go durability model: the batch pairs reuse
	// durabilityLossAll/durabilityPointsLossAll, the single-item
	// pair uses durabilityLoss/durabilityPointsLoss, the equip-slot
	// loss is a 1-point loss on the bag-0 slot item (out-of-range
	// slots are a silent no-op, the binding's gate), and the
	// repairs use durabilityRepairByPos/durabilityRepairAll with
	// the C++ (bag<<8)|slot position encoding. Zero live Lua
	// callers — engine-correctness. Arg notes: DurabilityRepair's
	// discountMod has no C++ default (CHECKVAL without one), so a
	// missing value errors like other required Go args, while
	// RepairAll's discountMod defaults to 1 per its binding;
	// guildBank defaults false on both.
	methods["DurabilityLoss"] = func(ctx context.Context, args []any) ([]any, error) {
		itemGUID, err := luaItemGUIDArg(args, 0)
		if err != nil {
			return nil, err
		}
		percent, err := luaGenericFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if itemGUID != 0 {
			s.durabilityLoss(ctx, itemGUID, float64(percent))
		}
		return nil, nil
	}
	methods["DurabilityPointsLoss"] = func(ctx context.Context, args []any) ([]any, error) {
		itemGUID, err := luaItemGUIDArg(args, 0)
		if err != nil {
			return nil, err
		}
		points, err := luaInt32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if itemGUID != 0 {
			s.durabilityPointsLoss(ctx, itemGUID, points)
		}
		return nil, nil
	}
	methods["DurabilityLossAll"] = func(ctx context.Context, args []any) ([]any, error) {
		percent, err := luaGenericFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		inventory := true
		if len(args) > 1 {
			if b, ok := args[1].(bool); ok {
				inventory = b
			}
		}
		s.durabilityLossAll(ctx, float64(percent), inventory)
		return nil, nil
	}
	methods["DurabilityPointsLossAll"] = func(ctx context.Context, args []any) ([]any, error) {
		points, err := luaInt32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		inventory := true
		if len(args) > 1 {
			if b, ok := args[1].(bool); ok {
				inventory = b
			}
		}
		s.durabilityPointsLossAll(ctx, points, inventory)
		return nil, nil
	}
	methods["DurabilityPointLossForEquipSlot"] = func(ctx context.Context, args []any) ([]any, error) {
		slotValue, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if slotValue >= uint32(equipSlotEnd) {
			return nil, nil
		}
		if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return nil, nil
		}
		var itemGUID int64
		err = s.server.CharactersStore.DB.QueryRowContext(ctx,
			`SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot = ? AND item != 0 LIMIT 1`,
			s.playerGUID, slotValue).Scan(&itemGUID)
		if err != nil || itemGUID == 0 {
			return nil, nil
		}
		s.durabilityPointsLoss(ctx, uint64(itemGUID), 1)
		return nil, nil
	}
	methods["DurabilityRepair"] = func(ctx context.Context, args []any) ([]any, error) {
		pos, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if pos > math.MaxUint16 {
			return nil, fmt.Errorf("argument 1 must be uint16")
		}
		cost := true
		if len(args) > 1 {
			if b, ok := args[1].(bool); ok {
				cost = b
			}
		}
		discountMod, err := luaGenericFloat32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		guildBank := false
		if len(args) > 3 {
			if b, ok := args[3].(bool); ok {
				guildBank = b
			}
		}
		price, repaired := s.durabilityRepairByPos(ctx, uint16(pos), cost, float64(discountMod), guildBank)
		if repaired {
			_ = s.sendInventoryItems(ctx)
			s.sendPlayerUpdate()
		}
		return []any{price}, nil
	}
	methods["DurabilityRepairAll"] = func(ctx context.Context, args []any) ([]any, error) {
		cost := true
		if len(args) > 0 {
			if b, ok := args[0].(bool); ok {
				cost = b
			}
		}
		discountMod := float64(1)
		if len(args) > 1 {
			if value, err := luaGenericFloat32Arg(args, 1); err == nil {
				discountMod = float64(value)
			}
		}
		guildBank := false
		if len(args) > 2 {
			if b, ok := args[2].(bool); ok {
				guildBank = b
			}
		}
		return []any{s.durabilityRepairAll(ctx, cost, discountMod, guildBank)}, nil
	}
	// Eluna nearest/in-range family (WorldObjectMethods.h, see
	// lua_worldobject_range.go): replaces the old range-only
	// GetNearestGameObject bridge (2D metric, no entry/hostile args,
	// zero Lua callers) with the Eluna (range, entry, hostile) form
	// plus GetNearestPlayer/GetNearestCreature/GetPlayersInRange/
	// GetCreaturesInRange/GetGameObjectsInRange/GetNearObject/
	// GetNearObjects, registered from the player surface.
	for name, fn := range luaRangeMethods(s.server, s.luaRangeOriginForPlayer) {
		methods[name] = fn
	}
	// GetFriendlyUnitsInRange/GetUnfriendlyUnitsInRange are the Unit
	// in-range pair (UnitMethods.h:1255/1296); see
	// luaUnitFriendlyMethods in lua_worldobject_range.go.
	for name, fn := range luaUnitFriendlyMethods(s.server, s.luaRangeOriginForPlayer) {
		methods[name] = fn
	}
	// WorldObject timed events (WorldObjectMethods.h:867-919); see
	// luaWorldObjectEventMethods in lua_worldobject_events.go. The
	// owner re-resolves through the live session player, so a logged
	// out player's timers are dropped at fire time.
	for name, fn := range luaWorldObjectEventMethods(s.server, state.GUID, func(ctx context.Context) (any, bool) {
		obj := s.luaPlayer()
		if obj == nil {
			return nil, false
		}
		return obj, true
	}) {
		methods[name] = fn
	}
	// FindNearestCreature(entry, dist[, alive]) is the player-surface twin of the
	// creature bridge (lua_creature_events.go:2435): the nearest
	// creature of entry within dist yards (3D gate with both combat
	// reaches added, winner by reach-adjusted distance) on the player's
	// map+instance; nil when none. The optional third arg is the C++
	// alive parameter (default true): false matches only dead creatures
	// (IsAlive() == alive, GridNotifiers.h:1340),
	// which the demon-broiled-surprise CheckCast needs (a dead
	// Abyssal Flamebringer within 10yd). Backs the area-trigger
	// dedup arms (at_scent_larkorwi, at_sentry_point, at_brewfest).
	methods["FindNearestCreature"] = func(_ context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		dist32, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		alive := luaOptionalBoolArg(args, 2, true)
		if s.server == nil || dist32 < 0 {
			return []any{nil}, nil
		}
		srcReach := float64(state.CombatReach)
		if srcReach <= 0 {
			srcReach = 1.5
		}
		dist := float64(dist32)
		s.server.motionMu.Lock()
		var best *creatureMotion
		bestAdj := dist
		for _, m := range s.server.motionMapLocked(state.Map, state.InstanceID) {
			if m.Entry != entry || !m.matchesLiveState(alive) || luaRangePhase(m.PhaseMask)&luaRangePhase(s.currentPlayerPhaseMask()) == 0 {
				continue
			}
			dx := float64(m.X - state.X)
			dy := float64(m.Y - state.Y)
			dz := float64(m.Z - state.Z)
			candReach := float64(m.combatReachOrDefault())
			if d := math.Sqrt(dx*dx + dy*dy + dz*dz); d < dist+srcReach+candReach {
				adj := d - srcReach - candReach
				if adj < 0 {
					adj = 0
				}
				if best == nil || adj < bestAdj {
					best, bestAdj = m, adj
				}
			}
		}
		s.server.motionMu.Unlock()
		if best == nil {
			return []any{nil}, nil
		}
		return []any{s.server.luaMotionCreature(best)}, nil
	}
	// FindNearestGameObject is the player-surface twin of the creature
	// bridge (WorldObject::FindNearestGameObject, Object.cpp): the
	// nearest gameobject of entry within dist yards of the player (3D,
	// via Server.nearestGameObjectByEntry, the same lookup the creature
	// and gameobject surfaces use). Nil when none is in range. Backs
	// the World item_scripts DEHTA trap-smasher scan
	// (item_scripts.cpp:216-225).
	methods["FindNearestGameObject"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		dist32, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		if s.server == nil || dist32 < 0 {
			return []any{nil}, nil
		}
		return []any{s.server.nearestGameObjectByEntry(ctx, state.Map, state.InstanceID, state.X, state.Y, state.Z, entry, dist32, state.CombatReach, s.currentPlayerPhaseMask(), state.GUID)}, nil
	}
	// GetChannelName/GetChannelFlags resolve the numeric channel id the
	// PLAYER_EVENT_ON_CHANNEL_CHAT (22) hook carries back to the channel
	// the speaker is a member of (Server.channelForSpeakerByID): the
	// Channel::GetChannelName / GetFlags twin. Flags use the C++
	// CHANNEL_FLAG_* bits (Channel.h: TRADE 0x04, GENERAL 0x10, CITY
	// 0x20, LFG 0x40). Both return nil when the id cannot be resolved.
	// Backs the ChatLogScript channel arm (chat_log.cpp:142-155).
	methods["GetChannelName"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.server == nil {
			return []any{nil}, nil
		}
		name, _, ok := s.server.channelForSpeakerByID(s, id)
		if !ok {
			return []any{nil}, nil
		}
		return []any{name}, nil
	}
	methods["GetChannelFlags"] = func(_ context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.server == nil {
			return []any{nil}, nil
		}
		_, flags, ok := s.server.channelForSpeakerByID(s, id)
		if !ok {
			return []any{nil}, nil
		}
		return []any{flags}, nil
	}
	// SummonCreature is the player-surface twin of the creature bridge
	// (WorldObject::SummonCreature, Object.cpp:2059-2062 fallbacks via
	// the shared summonTempCreature funnel): same (entry, x, y, z, o,
	// summonType, despawnTimer-ms) signature, same 0-7 type scheme,
	// unknown entries return nil. No event-19 fire: players carry no
	// creature AI to receive JustSummoned.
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
		if s.server == nil {
			return []any{nil}, nil
		}
		origin := tempSummonOrigin{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID, X: state.X, Y: state.Y, Z: state.Z, O: state.Orientation, Reach: float64(state.CombatReach), ClosePointFallback: true}
		summoned := s.server.summonTempCreature(ctx, origin, entry, x, y, z, o, uint8(summonType), despawnMs)
		if summoned == nil {
			return []any{nil}, nil
		}
		return []any{s.server.luaMotionCreature(summoned)}, nil
	}
	// SummonTrigger(x, y, z, ang, despawnMs) is
	// WorldObject::SummonTrigger (Object.cpp:2107-2124) on the player
	// surface: WORLD_TRIGGER (12999), despawnMs 0 = DEAD_DESPAWN else
	// TIMED_DESPAWN, player faction+level stamped.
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
		if s.server == nil {
			return []any{nil}, nil
		}
		origin := tempSummonOrigin{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID, X: state.X, Y: state.Y, Z: state.Z, O: state.Orientation, Reach: float64(state.CombatReach)}
		summoned := s.server.summonTrigger(ctx, origin, x, y, z, ang, despawnMs, s.effectiveFactionTemplate(state.Race), uint32(state.Level), true)
		if summoned == nil {
			return []any{nil}, nil
		}
		return []any{s.server.luaMotionCreature(summoned)}, nil
	}
	// SpawnCreature is WorldObject::SpawnCreature (WorldObjectMethods.h),
	// the Eluna 1-8 spawn-type twin of SummonCreature; the shared
	// spawnCreatureFromOrigin funnel (lua_creature_events.go) documents
	// the type translation and the seconds-to-milliseconds despawn
	// conversion. The player summoner carries no creature AI, so no
	// event-19 fire runs, matching the player SummonCreature twin.
	methods["SpawnCreature"] = func(ctx context.Context, args []any) ([]any, error) {
		if s.server == nil {
			return []any{nil}, nil
		}
		origin := tempSummonOrigin{Map: state.Map, InstanceID: state.InstanceID, GUID: state.GUID, X: state.X, Y: state.Y, Z: state.Z, O: state.Orientation, Reach: float64(state.CombatReach)}
		summoned, err := s.server.spawnCreatureFromOrigin(ctx, origin, args)
		if err != nil {
			return nil, err
		}
		if summoned == nil {
			return []any{nil}, nil
		}
		return []any{s.server.luaMotionCreature(summoned)}, nil
	}
	// SummonGameObject is WorldObject::SummonGameObject
	// (Object.cpp:2065-2096) on the player surface, the twin of the
	// creature bridge: spawns a runtime gameobject of the given entry
	// at (x, y, z, o) on the player's map/instance and returns its
	// packed GUID. Eluna CreatureMethods::SummonGameObject signature
	// (entry, x, y, z, o, respawnTime); respawnTime is seconds,
	// default 0. A missing template logs and returns nil. All-zero
	// coords fall back to a close point 2*combatReach in facing
	// direction at the summoner (Object.cpp:2095-2099 -> GetClosePoint
	// -> GetNearPoint2D; collision/ground folds unmodeled). The summon
	// type is the C++ default GO_SUMMON_TIMED_OR_CORPSE_DESPAWN; a
	// player summon is always listed/spawnedByDefault, so respawnTime
	// expiry refreshes instead of despawning (GameObject.cpp:552-627;
	// armSummonGameObjectRespawn), 0 arms no timer.
	// The summoner-GO tracking leg (Unit::AddGameObject, Unit.cpp) has
	// no Lua-visible effect — Go carries OwnerGUID on the dyn state,
	// which is what the instance hooks and rituals read. Backs the
	// sapphiron icebolt arm (boss_sapphiron.cpp:567-572).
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
		if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return []any{nil}, nil
		}
		tmpl, err := gobjectTemplateByEntry(ctx, s.server.WorldStore.DB, entry)
		if err != nil || tmpl == nil {
			return []any{nil}, nil
		}
		// GameObject::Create rejects MO_TRANSPORT and type >= MAX
		// (GameObject.cpp:301-319).
		if tmpl.goType == GameObjectTypeMOTransport || tmpl.goType > GameObjectTypeTrapDoor {
			return []any{nil}, nil
		}
		mapID, instanceID, ownerGUID := state.Map, state.InstanceID, state.GUID
		phaseMask := s.currentPlayerPhaseMask()
		sx, sy, sz, so := state.X, state.Y, state.Z, state.Orientation
		reach := float64(state.CombatReach)
		if x == 0 && y == 0 && z == 0 {
			// GetClosePoint LoS sweep, the creature-surface twin.
			x, y = s.server.sweepNearPointLOS(mapID, sx, sy, sz, float32(2*reach), so)
			z, o = sz, so
		}
		lowGUID := s.server.nextDynamicGameObjectLowGUID()
		newGUID := gameObjectGUID(lowGUID, entry)
		size := tmpl.size
		if size <= 0 {
			size = 1.0
		}
		rx, ry, rz, rw := gobjectQuatFromEulerZYX(float64(o), 0, 0)
		dyn := &dynamicGameObjectState{GUID: newGUID, LowGUID: lowGUID, Entry: entry, OwnerGUID: ownerGUID, OwnerListed: true, Map: mapID, InstanceID: instanceID, X: x, Y: y, Z: z, Orientation: o, State: GameObjectStateReady, AnimProgress: summonGOAnimProgress(tmpl.goType), Type: tmpl.goType, DisplayID: tmpl.displayID, Size: size, ParentRotation: [4]float32{0, 0, 0, 1}, LocalRotation: [4]float32{rx, ry, rz, rw}, PhaseMask: phaseMask, IsRuntimeSpawn: true}
		s.server.armSummonGameObjectRespawn(dyn, respawnSecs)
		s.server.spawnDynamicGameObject(dyn)
		return []any{newGUID}, nil
	}

	// luaSendMenuObjectGUID resolves the WorldObject argument shared by
	// the window-send methods below, the CHECKOBJ<WorldObject> twin:
	// only an object carrying a GUID opens a window, anything else
	// errors like the sibling player-argument methods.
	luaSendMenuObjectGUID := func(args []any) (uint64, error) {
		if len(args) == 0 {
			return 0, fmt.Errorf("argument 1 is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return 0, fmt.Errorf("argument 1 must be a world object")
		}
		guid, _ := objectUint64Field(obj, "GUID")
		if guid == 0 {
			return 0, fmt.Errorf("argument 1 must be a world object")
		}
		return guid, nil
	}
	// SendShowBank is WorldSession::SendShowBank (BankHandler.cpp:183-188):
	// latch the banker GUID (m_currentBankerGUID) and send SMSG_SHOW_BANK
	// carrying only that GUID. Unlike the banker-activate opcode path it
	// carries no interactability gate.
	methods["SendShowBank"] = func(ctx context.Context, args []any) ([]any, error) {
		guid, err := luaSendMenuObjectGUID(args)
		if err != nil {
			return nil, err
		}
		s.currentBankerGUID = guid
		bank := protocol.NewBuffer(8)
		bank.WriteU64(guid)
		_ = s.write(uint16(protocol.OpcodeSMSG_SHOW_BANK), bank.Bytes(), true)
		return []any{}, nil
	}
	// SendTabardVendorActivate is WorldSession::SendTabardVendorActivate
	// (NPCHandler.cpp:77-82): MSG_TABARDVENDOR_ACTIVATE carrying the
	// object's GUID, no gate.
	methods["SendTabardVendorActivate"] = func(ctx context.Context, args []any) ([]any, error) {
		guid, err := luaSendMenuObjectGUID(args)
		if err != nil {
			return nil, err
		}
		tabard := protocol.NewBuffer(8)
		tabard.WriteU64(guid)
		_ = s.write(uint16(protocol.OpcodeMSG_TABARDVENDOR_ACTIVATE), tabard.Bytes(), true)
		return []any{}, nil
	}
	// SendListInventory is WorldSession::SendListInventory
	// (ItemHandler.cpp:611-618): the vendor-list arm, whose interact
	// failure answers SMSG_SELL_ITEM with SELL_ERR_CANT_FIND_VENDOR.
	methods["SendListInventory"] = func(ctx context.Context, args []any) ([]any, error) {
		guid, err := luaSendMenuObjectGUID(args)
		if err != nil {
			return nil, err
		}
		s.sendVendorList(ctx, guid)
		return []any{}, nil
	}
	// SendTrainerList is WorldSession::SendTrainerList
	// (NPCHandler.cpp:103-115): the trainer-list arm, whose missing
	// trainer row silently sends nothing.
	methods["SendTrainerList"] = func(ctx context.Context, args []any) ([]any, error) {
		guid, err := luaSendMenuObjectGUID(args)
		if err != nil {
			return nil, err
		}
		s.sendTrainerList(ctx, guid)
		return []any{}, nil
	}
	// SendTaxiMenu is WorldSession::SendTaxiMenu (TaxiHandler.cpp:103-131):
	// the flightmaster menu arm, gated on the flightmaster flag and a
	// resolvable current node.
	methods["SendTaxiMenu"] = func(ctx context.Context, args []any) ([]any, error) {
		guid, err := luaSendMenuObjectGUID(args)
		if err != nil {
			return nil, err
		}
		s.sendTaxiMenu(ctx, guid)
		return []any{}, nil
	}
	// SendAuctionMenu is WorldSession::SendAuctionHello
	// (AuctionHouseHandler.cpp:59-75) via the shared arm: the level
	// requirement gate fires first, and the house id is the auctioneer's
	// house-entry lookup (GetAuctionHouseEntry(unit->GetFaction()), :67).
	methods["SendAuctionMenu"] = func(ctx context.Context, args []any) ([]any, error) {
		guid, err := luaSendMenuObjectGUID(args)
		if err != nil {
			return nil, err
		}
		s.sendAuctionHelloPacket(ctx, guid)
		return []any{}, nil
	}
	// SendShowMailBox is WorldSession::SendShowMailBox
	// (NPCHandler.cpp:84-89): SMSG_SHOW_MAILBOX carrying only the
	// postmaster GUID, defaulting to the player's own GUID like the
	// Eluna CHECKVAL default.
	methods["SendShowMailBox"] = func(ctx context.Context, args []any) ([]any, error) {
		guid := s.playerGUID
		if len(args) > 0 {
			value, err := luaUint64(args[0])
			if err != nil {
				return nil, fmt.Errorf("argument 1 must be uint64")
			}
			guid = value
		}
		mailbox := protocol.NewBuffer(8)
		mailbox.WriteU64(guid)
		_ = s.write(uint16(protocol.OpcodeSMSG_SHOW_MAILBOX), mailbox.Bytes(), true)
		return []any{}, nil
	}
	// SendCinematicStart is Player::SendCinematicStart
	// (Player.cpp:6519-6526): SMSG_TRIGGER_CINEMATIC carrying the
	// sequence id. DELTA: the C++ arm also activates the sequence's
	// first camera on the cinematic manager, which has no Go model.
	methods["SendCinematicStart"] = func(ctx context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		packet := protocol.NewBuffer(4)
		packet.WriteU32(id)
		_ = s.write(uint16(protocol.OpcodeSMSG_TRIGGER_CINEMATIC), packet.Bytes(), true)
		return []any{}, nil
	}
	// SendMovieStart is Player::SendMovieStart (Player.cpp:6529-6535):
	// SetMovie plus SMSG_TRIGGER_MOVIE carrying the movie id.
	methods["SendMovieStart"] = func(ctx context.Context, args []any) ([]any, error) {
		id, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if s.player != nil {
			s.player.Movie = id
		}
		packet := protocol.NewBuffer(4)
		packet.WriteU32(id)
		_ = s.write(uint16(protocol.OpcodeSMSG_TRIGGER_MOVIE), packet.Bytes(), true)
		return []any{}, nil
	}
	// SendSpiritResurrect is WorldSession::SendSpiritResurrect
	// (NPCHandler.cpp:219-241): resurrect at half health with sickness,
	// lose a quarter durability, convert the corpse to bones, then
	// teleport to the corpse's nearest graveyard when it differs from
	// the ghost's nearest graveyard. The resurrect arm's toBones leg
	// covers the bones conversion; the explicit call after durability
	// keeps the C++ order and is a no-op by then.
	methods["SendSpiritResurrect"] = func(ctx context.Context, _ []any) ([]any, error) {
		s.resurrectPlayerWithBones(ctx, 0.5, true, true)
		s.durabilityLossAll(ctx, 0.25, true)
		s.spawnCorpseBones(ctx)
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil && s.player != nil {
			var corpseMap int64
			var corpseX, corpseY, corpseZ float64
			if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT mapId, posX, posY, posZ FROM corpse WHERE guid = ? AND corpseType <> ?", s.playerGUID, corpseTypeBones).Scan(&corpseMap, &corpseX, &corpseY, &corpseZ); err == nil {
				team := teamForRace(s.player.Race)
				corpseGrave, corpseOK := s.server.closestGraveyard(ctx, float32(corpseX), float32(corpseY), float32(corpseZ), uint32(corpseMap), s.player.Zone, team)
				ghostGrave, ghostOK := s.server.closestGraveyard(ctx, s.player.X, s.player.Y, s.player.Z, s.player.Map, s.player.Zone, team)
				if corpseOK && ghostOK && corpseGrave.ID != ghostGrave.ID {
					s.teleportTo(corpseGrave.MapID, corpseGrave.X, corpseGrave.Y, corpseGrave.Z, s.player.Orientation)
				}
			}
		}
		return []any{}, nil
	}
	// SendAddonMessage is PlayerMethods.h:3626-3650: an SMSG_MESSAGECHAT
	// with the caller's channel, LANG_ADDON (-1), the sender and
	// receiver GUIDs, and the prefix-tab-message body, delivered to the
	// receiver's session only.
	methods["SendAddonMessage"] = func(ctx context.Context, args []any) ([]any, error) {
		prefix, err := luaStringArg(args, 0)
		if err != nil {
			return nil, err
		}
		message, err := luaStringArg(args, 1)
		if err != nil {
			return nil, err
		}
		channel, err := luaUint32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		if channel > 255 {
			return nil, fmt.Errorf("argument 3 must be uint8")
		}
		receiver, err := luaGroupInviteTarget(args[3:])
		if err != nil {
			return nil, err
		}
		fullmsg := prefix + "\t" + message
		packet := protocol.NewBuffer(len(fullmsg) + 32)
		packet.WriteU8(uint8(channel))
		packet.WriteI32(-1)
		packet.WriteU64(s.playerGUID)
		packet.WriteU32(0)
		packet.WriteU64(receiver.playerGUID)
		packet.WriteU32(uint32(len(fullmsg)) + 1)
		packet.WriteCString(fullmsg)
		packet.WriteU8(0)
		_ = receiver.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packet.Bytes(), true)
		return []any{}, nil
	}
	// SendGuildInvite is Guild::HandleInviteMember (Guild.cpp:1464-1512)
	// via the shared opcode handler: the invitee's name drives the
	// same guild, ignore, faction, already-guilded, already-invited
	// and rank-right gates, then the SMSG_GUILD_INVITE packet.
	methods["SendGuildInvite"] = func(ctx context.Context, args []any) ([]any, error) {
		invited, err := luaGroupInviteTarget(args)
		if err != nil {
			return nil, err
		}
		if invited.player == nil {
			return nil, fmt.Errorf("player is required")
		}
		payload := protocol.NewBuffer(len(invited.player.Name) + 1)
		payload.WriteCString(invited.player.Name)
		s.handleGuildInvite(ctx, payload.Bytes())
		return []any{}, nil
	}
	// SendQuestTemplate is PlayerMethods.h:3908-3921: the quest-details
	// window for a quest template, auto-launched by default
	// (activateAccept defaults true and rides the packet's AutoLaunched
	// byte, GossipDef.cpp:410). A missing template silently sends
	// nothing, like the C++ early return.
	methods["SendQuestTemplate"] = func(ctx context.Context, args []any) ([]any, error) {
		questID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		activateAccept := true
		if len(args) > 1 && args[1] != nil {
			value, ok := args[1].(bool)
			if !ok {
				return nil, fmt.Errorf("argument 2 must be boolean")
			}
			activateAccept = value
		}
		data, err := s.loadQuestDetailData(ctx, questID)
		if err != nil {
			return []any{}, nil
		}
		s.sendQuestGiverQuestDetails(ctx, s.playerGUID, data, activateAccept)
		return []any{}, nil
	}
	// GossipSendPOI is PlayerMethods.h:3856-3874: SMSG_GOSSIP_POI with
	// flags, x, y, icon, data and the icon text, in the C++ field order.
	methods["GossipSendPOI"] = func(ctx context.Context, args []any) ([]any, error) {
		x, err := luaFloat32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		y, err := luaFloat32Arg(args, 1)
		if err != nil {
			return nil, err
		}
		icon, err := luaUint32Arg(args, 2)
		if err != nil {
			return nil, err
		}
		flags, err := luaUint32Arg(args, 3)
		if err != nil {
			return nil, err
		}
		data, err := luaUint32Arg(args, 4)
		if err != nil {
			return nil, err
		}
		iconText, err := luaStringArg(args, 5)
		if err != nil {
			return nil, err
		}
		packet := protocol.NewBuffer(len(iconText) + 21)
		packet.WriteU32(flags)
		packet.WriteF32(x)
		packet.WriteF32(y)
		packet.WriteU32(icon)
		packet.WriteU32(data)
		packet.WriteCString(iconText)
		_ = s.write(uint16(protocol.OpcodeSMSG_GOSSIP_POI), packet.Bytes(), true)
		return []any{}, nil
	}
	// SendPacket is Player::SendPacket (PlayerMethods.h:3599-3615): the
	// CreatePacket-built WorldPacket goes to the player's session when
	// selfOnly (default true); otherwise it fans out via SendMessageToSet
	// (broadcastToNearby excludes the source, so the self write plus the
	// fan-out matches the C++ self=true leg). A non-packet arg errors
	// like Eluna's CHECKOBJ; an opcode above uint16 errors instead of
	// silently truncating to another opcode.
	methods["SendPacket"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("packet is required")
		}
		pkt, ok := args[0].(*scripting.Packet)
		if !ok || pkt == nil {
			return nil, fmt.Errorf("packet must be a WorldPacket")
		}
		if pkt.Opcode > math.MaxUint16 {
			return nil, fmt.Errorf("packet opcode must fit uint16")
		}
		selfOnly := true
		if len(args) > 1 && args[1] != nil {
			value, ok := args[1].(bool)
			if !ok {
				return nil, fmt.Errorf("argument 2 must be boolean")
			}
			selfOnly = value
		}
		opcode := uint16(pkt.Opcode)
		if !selfOnly && s.server != nil {
			s.server.broadcastToNearby(opcode, pkt.Data, s)
		}
		_ = s.write(opcode, pkt.Data, true)
		return []any{}, nil
	}
	// GossipAddQuests is Player::GossipAddQuests (PlayerMethods.h:3885-3900):
	// a questgiver-flagged creature or QUESTGIVER-type gameobject stages
	// its quest menu into the pending gossip menu (PrepareQuestMenu,
	// Player.cpp:14748-14803), which clears the previous quest list
	// first and rebuilds it from the starter/ender relations via the
	// shared loadCreatureQuestMenu / loadGameObjectQuestMenu arms. A
	// non-questgiver source, or one that does not resolve, stages
	// nothing and leaves the pending menu untouched, matching the C++
	// early return before ClearMenu. The creature flag reads the
	// object's NPCFlags field, falling back to creature_template.npcflag
	// for event-surface objects, which carry no such field (the
	// GetGossipTextId fallback pattern). Missing player or stores
	// silently stage nothing, like RewardQuest's nil guard.
	methods["GossipAddQuests"] = func(ctx context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("worldobject is required")
		}
		obj, ok := args[0].(*scripting.Object)
		if !ok || obj == nil {
			return nil, fmt.Errorf("worldobject is required")
		}
		entry, ok := objectUint32Field(obj, "Entry")
		if !ok {
			return nil, fmt.Errorf("worldobject is required")
		}
		if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
			return []any{}, nil
		}
		var quests []gossipQuestItem
		var err error
		switch obj.Type {
		case "Creature":
			flags, hasFlags := objectUint32Field(obj, "NPCFlags")
			if !hasFlags {
				var npcflag int64
				if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT npcflag FROM creature_template WHERE entry = ?", entry).Scan(&npcflag); err == nil {
					flags = uint32(npcflag)
				}
			}
			if flags&npcFlagQuestgiver == 0 {
				return []any{}, nil
			}
			quests, err = s.loadCreatureQuestMenu(ctx, entry, s.player.Level)
		case "GameObject":
			var goType int64
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT type FROM gameobject_template WHERE entry = ?", entry).Scan(&goType)
			if goType != 2 {
				return []any{}, nil
			}
			quests, err = s.loadGameObjectQuestMenu(ctx, entry, s.player.Level)
		default:
			return []any{}, nil
		}
		if err != nil {
			return nil, err
		}
		if s.gossip == nil {
			s.gossip = &gossipMenuState{Items: make(map[uint32]gossipMenuItem)}
		}
		s.gossip.Quests = quests
		return []any{}, nil
	}
	// UnbindInstance is Player::UnbindInstance (PlayerMethods.h:2427-2440;
	// Player.cpp:19099-19115): the named map's bind at the given
	// difficulty (default 0, silent no-op at or above MAX_DIFFICULTY 4,
	// DBCEnums.h:296) is dropped via the shared unbind arm. Unlike
	// UnbindAllInstances it does NOT skip the player's current map:
	// the Eluna arm unbinds exactly the named map.
	methods["UnbindInstance"] = func(ctx context.Context, args []any) ([]any, error) {
		mapID, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		difficulty := uint32(0)
		if len(args) > 1 && args[1] != nil {
			difficulty, err = luaUint32Arg(args, 1)
			if err != nil {
				return nil, err
			}
		}
		if difficulty >= 4 {
			return []any{}, nil
		}
		s.unbindInstanceBinds(ctx, func(b instanceBindRow) bool {
			return b.mapID == mapID && uint32(b.difficulty) == difficulty
		})
		return []any{}, nil
	}
	// UnbindAllInstances is Player::UnbindAllInstances
	// (PlayerMethods.h:2446-2485): every bind except the one for the
	// map the player currently is in is dropped via the shared unbind
	// arm, difficulties 0..3 like the C++ MAX_DIFFICULTY loop.
	methods["UnbindAllInstances"] = func(ctx context.Context, args []any) ([]any, error) {
		if s == nil || s.player == nil {
			return []any{}, nil
		}
		current := s.player.Map
		s.unbindInstanceBinds(ctx, func(b instanceBindRow) bool {
			return b.mapID != current
		})
		return []any{}, nil
	}
	// GiveXP is Player::GiveXP (Player.cpp:2642-2656) via the shared
	// grant arm: the dead, NO_XP_GAIN and loot-recipient gates, rested
	// and recruit-a-friend bonuses, SMSG_LOG_XPGAIN and level-ups. The
	// victim is optional; a nil victim grants non-kill XP.
	methods["GiveXP"] = func(ctx context.Context, args []any) ([]any, error) {
		xp, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		var victimGUID uint64
		if len(args) > 1 {
			if obj, ok := args[1].(*scripting.Object); ok && obj != nil {
				victimGUID, _ = objectUint64Field(obj, "GUID")
			}
		}
		s.grantXPWithVictim(ctx, xp, victimGUID)
		return []any{}, nil
	}
	// LeaveBattleground is Player::LeaveBattleground
	// (PlayerMethods.h:2493-2501): the voluntary-leave funnel, which
	// teleports to the entry point unless teleToEntryPoint is false.
	methods["LeaveBattleground"] = func(ctx context.Context, args []any) ([]any, error) {
		tele := true
		if len(args) > 0 {
			value, ok := args[0].(bool)
			if !ok {
				return nil, fmt.Errorf("argument 1 must be boolean")
			}
			tele = value
		}
		s.handleLeaveBattlefield(ctx, nil, false, !tele)
		return []any{}, nil
	}
	// RemoveFromBattlegroundRaid is
	// Player::RemoveFromBattlegroundOrBattlefieldRaid
	// (Player.cpp:24486-24505): unlink the BG raid and re-link the
	// stashed original group when one exists.
	methods["RemoveFromBattlegroundRaid"] = func(ctx context.Context, _ []any) ([]any, error) {
		if s.server != nil {
			s.server.removePlayerFromBGRaid(s)
		}
		return []any{}, nil
	}

	return &scripting.Object{Type: "Player", Fields: fields, Methods: methods}
}

func (s *session) triggerMapEntryEvent(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return
	}
	mapObject := scripting.NewMapObject(s.player.Map, s.player.InstanceID, s.server.mapLive(s.player.Map, s.player.InstanceID))
	// MAP_EVENT_ON_CREATE (17) fires from the Map ctor
	// (Map.cpp:306, ServerHooks.cpp:324-329); Go has no ctor moment,
	// so it fires once per (map, instance) at first player entry,
	// ahead of the enter event. MAP_EVENT_ON_DESTROY (18) fires
	// from unloadInstanceRuntimeState when a reset unloads the copy.
	s.server.instanceAdmissionMu.Lock()
	if s.server.mapCreated == nil {
		s.server.mapCreated = make(map[instanceAdmissionKey]struct{})
	}
	key := instanceAdmissionKey{MapID: s.player.Map, InstanceID: s.player.InstanceID}
	_, created := s.server.mapCreated[key]
	if !created {
		s.server.mapCreated[key] = struct{}{}
	}
	s.server.instanceAdmissionMu.Unlock()
	if !created {
		if _, err := s.server.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventMapCreate, mapObject); err != nil {
			s.debug("lua map create event failed", "map", s.player.Map, "instance", s.player.InstanceID, "error", err)
		}
	}
	if _, err := s.server.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventMapPlayerEnter, mapObject, s.luaPlayer()); err != nil {
		s.debug("lua map entry event failed", "map", s.player.Map, "instance", s.player.InstanceID, "error", err)
	}
}

// triggerMapLeaveEvent dispatches Eluna MAP_EVENT_ON_PLAYER_LEAVE (22) as
// (event, map, player), fired from Map::RemovePlayerFromMap (Maps/Map.cpp:1011)
// via ScriptMgr::OnPlayerLeaveMap. The map argument is the map being left, so
// far-teleport callers pass the origin pair and logout callers pass the live
// pair; the entry twin takes the destination from the live player instead.
func (s *session) triggerMapLeaveEvent(ctx context.Context, mapID, instanceID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return
	}
	mapObject := scripting.NewMapObject(mapID, instanceID, s.server.mapLive(mapID, instanceID))
	if _, err := s.server.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventMapPlayerLeave, mapObject, s.luaPlayer()); err != nil {
		s.debug("lua map leave event failed", "map", mapID, "instance", instanceID, "error", err)
	}
}

func (s *session) luaMessageMethod() scripting.ObjectMethod {
	return func(_ context.Context, args []any) ([]any, error) {
		if len(args) == 0 {
			return nil, fmt.Errorf("message is required")
		}
		message, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("message must be a string")
		}
		return nil, s.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), protocol.BuildSystemChatMessage(message), true)
	}
}

// unitClassRaceMask is Unit::GetClassMask/GetRaceMask (Unit.h:849/852):
// 1 << (value - 1). A zero value reads 0 here: the creature race byte
// is never set by Creature::InitEntry (which sets only the class, from
// template unit_class, Creature.cpp:494), and the C++ shift of a wrapped
// uint8 is undefined, so Go saturates instead of replicating it. Values
// above 32 also read 0.
func unitClassRaceMask(value uint32) uint32 {
	if value == 0 || value > 32 {
		return 0
	}
	return 1 << (value - 1)
}

// dbcLocaleArg is the optional locale argument of the Eluna name
// getters (UnitMethods.h:1152/1195): CHECKVAL with DEFAULT_LOCALE, so a
// missing argument reads enUS (0).
func dbcLocaleArg(args []any) (uint32, error) {
	if len(args) == 0 {
		return 0, nil
	}
	return luaUint32Arg(args, 0)
}

// dbcLocaleName is Unit::GetClassAsString/GetRaceAsString
// (UnitMethods.h:1152/1195): the ChrClasses/ChrRaces Name[locale] string.
// ChrClasses Name columns are DBC fields 4-19 and ChrRaces Name columns
// are fields 14-29 (DBCStructure.h:388/431); locales above ruRU (8)
// error like C++'s luaL_argerror, matching the LocaleConstant enum
// (Common.h: TOTAL_LOCALES = 9). A missing row, file, or store reads
// nil, like C++ pushing nothing for a failed LookupEntry.
func (srv *Server) dbcLocaleName(file string, id uint32, nameField int, locale uint32) (any, error) {
	if locale >= 9 {
		return nil, fmt.Errorf("argument 1 must be a valid LocaleConstant")
	}
	if srv == nil || srv.Data == nil {
		return nil, nil
	}
	dbcFile, err := srv.Data.File(file)
	if err != nil || dbcFile == nil {
		return nil, nil
	}
	record, ok := dbcFile.Find(id)
	if !ok {
		return nil, nil
	}
	name, err := record.String(nameField + int(locale))
	if err != nil {
		return nil, nil
	}
	return name, nil
}

// unitControllerGUID is Unit::GetCharmerOrOwnerGUID (Unit.h:1170):
// the charmer GUID when charmed, else the owner GUID.
func unitControllerGUID(charmed bool, charmerGUID, ownerGUID uint64) uint64 {
	if charmed {
		return charmerGUID
	}
	return ownerGUID
}

func luaNoArgs(value func() any) scripting.ObjectMethod {
	return func(_ context.Context, _ []any) ([]any, error) { return []any{value()}, nil }
}

func playerPowerIndex(args []any, class uint8) (int, error) {
	power := uint32(classPowerType(class))
	if len(args) > 0 && args[0] != nil {
		value, err := luaInt64Arg(args, 0)
		if err != nil {
			return 0, err
		}
		if value < -1 || value >= 7 {
			return 0, fmt.Errorf("power type %d is invalid", value)
		}
		if value >= 0 {
			power = uint32(value)
		}
	}
	if power >= 7 {
		return 0, fmt.Errorf("power type %d is invalid", power)
	}
	return int(power), nil
}

// luaItemGUIDArg resolves an Eluna Item object argument to its instance
// GUID, the CHECKOBJ<Item> twin: a non-item argument errors, while an
// item object without a GUID reads 0 so callers can take the C++ nil-item
// no-op arm.
func luaItemGUIDArg(args []any, index int) (uint64, error) {
	if index >= len(args) {
		return 0, fmt.Errorf("argument %d is required", index+1)
	}
	obj, ok := args[index].(*scripting.Object)
	if !ok || obj == nil {
		return 0, fmt.Errorf("argument %d must be an item", index+1)
	}
	guid, ok := objectUint64Field(obj, "GUID")
	if !ok {
		return 0, fmt.Errorf("argument %d must be an item", index+1)
	}
	return guid, nil
}

func luaUint32Arg(args []any, index int) (uint32, error) {
	if index >= len(args) {
		return 0, fmt.Errorf("argument %d is required", index+1)
	}
	value, err := luaUint64(args[index])
	if err != nil || value > math.MaxUint32 {
		return 0, fmt.Errorf("argument %d must be uint32", index+1)
	}
	return uint32(value), nil
}

// luaQuestStatusRowData is one recorded quest status row for the Eluna
// quest-helper methods: the DB character_queststatus row when readable,
// else the in-memory quest log slot (whose State maps 1 to COMPLETE,
// 2 to FAILED, anything else to INCOMPLETE).
type luaQuestStatusRowData struct {
	found       bool
	status      int64
	counters    [questObjectivesCount]uint16
	itemCounts  [questItemObjectivesCount]uint16
	playerCount uint16
	explored    bool
	timer       uint32
}

// hasQuestForGO is the session twin behind the HasQuestForGO bridge
// above, shared with ActivateToQuest (gameobjects.go).
func (s *session) hasQuestForGO(ctx context.Context, entry int32) bool {
	if s == nil {
		return false
	}
	for _, questID := range s.luaQuestLogIDs(ctx) {
		row := s.luaQuestStatusRow(ctx, questID)
		if !row.found || row.status != questStatusIncomplete {
			continue
		}
		data, ok := s.luaQuestObjectives(ctx, questID)
		if !ok {
			continue
		}
		for index := range data.RequiredNpcOrGo {
			if data.RequiredNpcOrGo[index] >= 0 {
				continue
			}
			if -entry == data.RequiredNpcOrGo[index] && int64(row.counters[index]) < int64(data.RequiredNpcOrGoCount[index]) {
				return true
			}
		}
	}
	return false
}

func (s *session) luaQuestStatusRow(ctx context.Context, questID uint32) luaQuestStatusRowData {
	if s != nil && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var status, explored, timer, mob1, mob2, mob3, mob4, item1, item2, item3, item4, item5, item6, playerCount int64
		err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT status, explored, timer, mobcount1, mobcount2, mobcount3, mobcount4, itemcount1, itemcount2, itemcount3, itemcount4, itemcount5, itemcount6, playercount FROM character_queststatus WHERE guid = ? AND quest = ?`, s.playerGUID, questID).Scan(&status, &explored, &timer, &mob1, &mob2, &mob3, &mob4, &item1, &item2, &item3, &item4, &item5, &item6, &playerCount)
		if err == nil {
			return luaQuestStatusRowData{found: true, status: status, counters: [questObjectivesCount]uint16{uint16(mob1), uint16(mob2), uint16(mob3), uint16(mob4)}, itemCounts: [questItemObjectivesCount]uint16{uint16(item1), uint16(item2), uint16(item3), uint16(item4), uint16(item5), uint16(item6)}, playerCount: uint16(playerCount), explored: explored != 0, timer: uint32(timer)}
		}
	}
	if s != nil && s.player != nil {
		for slot := 0; slot < playerQuestLogSlots; slot++ {
			entry := s.player.QuestLog[slot]
			if entry.QuestID != questID {
				continue
			}
			status := int64(questStatusIncomplete)
			if entry.State == questCompleteStateFlag(questStatusComplete) {
				status = questStatusComplete
			} else if entry.State == questCompleteStateFlag(questStatusFailed) {
				status = questStatusFailed
			}
			return luaQuestStatusRowData{found: true, status: status, counters: entry.Counters, itemCounts: entry.ItemCounts, playerCount: entry.PlayerCount, explored: entry.Explored, timer: entry.Timer}
		}
	}
	return luaQuestStatusRowData{}
}

// luaQuestLogIDs lists the quest ids in the player's quest log in slot
// order (the C++ GetQuestSlotQuestId iteration the HasQuestFor* methods
// scan); without a player state it falls back to the recorded status
// rows, which the callers filter by status anyway.
func (s *session) luaQuestLogIDs(ctx context.Context) []uint32 {
	if s != nil && s.player != nil {
		ids := make([]uint32, 0, playerQuestLogSlots)
		for slot := 0; slot < playerQuestLogSlots; slot++ {
			if questID := s.player.QuestLog[slot].QuestID; questID != 0 {
				ids = append(ids, questID)
			}
		}
		return ids
	}
	if s != nil && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT quest FROM character_queststatus WHERE guid = ? ORDER BY quest", s.playerGUID)
		if err == nil {
			defer rows.Close()
			ids := make([]uint32, 0)
			for rows.Next() {
				var questID int64
				if err := rows.Scan(&questID); err == nil && questID > 0 {
					ids = append(ids, uint32(questID))
				}
			}
			return ids
		}
	}
	return nil
}

// luaQuestObjectives loads the objective columns of a quest template;
// a load failure reads as no objectives (the callers then report no
// match), which is the safe direction for a minimal-schema template.
func (s *session) luaQuestObjectives(ctx context.Context, questID uint32) (questQueryData, bool) {
	data, err := s.loadQuestQueryData(ctx, questID)
	if err != nil {
		return questQueryData{}, false
	}
	return data, true
}

// luaQuestSourceItemDroppable is the source-item (ItemDrop) arm of
// Player::HasQuestForItem: a unique item is droppable while the
// inventory-plus-bank count is below MaxCount, otherwise the custom
// ItemDropQuantity, otherwise the stack size.
func (s *session) luaQuestSourceItemDroppable(ctx context.Context, questID uint32, index int, entry uint32) bool {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var maxCount, stackable int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MaxCount, 0), COALESCE(Stackable, 0) FROM item_template WHERE entry = ?", entry).Scan(&maxCount, &stackable); err != nil {
		return false
	}
	owned, err := s.questInventoryItemCount(ctx, s.playerGUID, entry, true)
	if err != nil {
		return false
	}
	if maxCount != 0 && int64(owned) < maxCount {
		return true
	}
	stackable = int64(itemMaxStackSize(stackable))
	var quantities [questObjectivesCount]int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(ItemDropQuantity1, 0), COALESCE(ItemDropQuantity2, 0), COALESCE(ItemDropQuantity3, 0), COALESCE(ItemDropQuantity4, 0) FROM quest_template WHERE ID = ?", questID).Scan(&quantities[0], &quantities[1], &quantities[2], &quantities[3]); err == nil && index >= 0 && index < len(quantities) {
		if quantities[index] != 0 {
			return int64(owned) < quantities[index]
		}
	}
	return int64(owned) < stackable
}

// elunaCanCompleteQuest mirrors Player::CanCompleteQuest
// (Player.cpp:14970-15040) in Eluna order: a missing template reads
// false, the rewarded gate uses GetQuestRewardStatus (repeatable quests
// never report rewarded, seasonal quests report their cooldown — the
// session getQuestRewardStatus twin), the auto-complete arm fires only
// for quests with no recorded status and a passing CanTakeQuest, and
// the INCOMPLETE objective checks read the stored status row: deliver
// item counts, kill/cast/speak-to counts (the computed-flag arms are
// count-gated, so the per-slot checks subsume them), player kills, the
// exploration flag, the timed expiry, required money, and the first
// reputation objective. It deliberately differs from the accept-path
// canCompleteQuest twin, which reads live inventory counts for the
// deliver arm and blocks on any rewarded row.
func (s *session) elunaCanCompleteQuest(ctx context.Context, questID uint32) bool {
	if questID == 0 || s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	wdb := s.server.WorldStore.DB
	var flags, reqNpc1, reqNpc2, reqNpc3, reqNpc4, reqNpcCount1, reqNpcCount2, reqNpcCount3, reqNpcCount4 int64
	var reqItem1, reqItem2, reqItem3, reqItem4, reqItem5, reqItem6 int64
	var reqItemCount1, reqItemCount2, reqItemCount3, reqItemCount4, reqItemCount5, reqItemCount6 int64
	var reqMoney, repFaction, repValue, requiredPlayerKills int64
	err := wdb.QueryRowContext(ctx, `SELECT Flags,
		RequiredNpcOrGo1, RequiredNpcOrGo2, RequiredNpcOrGo3, RequiredNpcOrGo4,
		RequiredNpcOrGoCount1, RequiredNpcOrGoCount2, RequiredNpcOrGoCount3, RequiredNpcOrGoCount4,
		RequiredItemId1, RequiredItemId2, RequiredItemId3, RequiredItemId4, RequiredItemId5, RequiredItemId6,
		RequiredItemCount1, RequiredItemCount2, RequiredItemCount3, RequiredItemCount4, RequiredItemCount5, RequiredItemCount6,
		COALESCE(RewOrReqMoney, 0), COALESCE(RepObjectiveFaction, 0), COALESCE(RepObjectiveValue, 0),
		COALESCE(RequiredPlayerKills, 0)
		FROM quest_template WHERE ID = ?`, questID).Scan(&flags,
		&reqNpc1, &reqNpc2, &reqNpc3, &reqNpc4,
		&reqNpcCount1, &reqNpcCount2, &reqNpcCount3, &reqNpcCount4,
		&reqItem1, &reqItem2, &reqItem3, &reqItem4, &reqItem5, &reqItem6,
		&reqItemCount1, &reqItemCount2, &reqItemCount3, &reqItemCount4, &reqItemCount5, &reqItemCount6,
		&reqMoney, &repFaction, &repValue, &requiredPlayerKills)
	if err != nil {
		if err2 := wdb.QueryRowContext(ctx, "SELECT Flags FROM quest_template WHERE ID = ?", questID).Scan(&flags); err2 != nil {
			return false
		}
	}
	if s.getQuestRewardStatus(ctx, questID) {
		return false
	}
	row := s.luaQuestStatusRow(ctx, questID)
	inLog := row.found
	if !inLog {
		for slot := 0; slot < playerQuestLogSlots; slot++ {
			if s.player.QuestLog[slot].QuestID == questID {
				inLog = true
				break
			}
		}
	}
	if !inLog {
		if s.questIsAutoComplete(ctx, questID, uint32(flags)) {
			if canTake, takeErr := s.canTakeQuest(ctx, questID); takeErr == nil && canTake {
				return true
			}
		}
		return false
	}
	if row.status != questStatusIncomplete {
		return false
	}
	reqItemCounts := [questItemObjectivesCount]int64{reqItemCount1, reqItemCount2, reqItemCount3, reqItemCount4, reqItemCount5, reqItemCount6}
	for index := range reqItemCounts {
		if reqItemCounts[index] != 0 && int64(row.itemCounts[index]) < reqItemCounts[index] {
			return false
		}
	}
	reqNpcs := [questObjectivesCount]int64{reqNpc1, reqNpc2, reqNpc3, reqNpc4}
	reqNpcCounts := [questObjectivesCount]int64{reqNpcCount1, reqNpcCount2, reqNpcCount3, reqNpcCount4}
	for index := range reqNpcs {
		if reqNpcs[index] != 0 && reqNpcCounts[index] != 0 && int64(row.counters[index]) < reqNpcCounts[index] {
			return false
		}
	}
	if requiredPlayerKills != 0 && int64(row.playerCount) < requiredPlayerKills {
		return false
	}
	var specialFlags int64
	_ = wdb.QueryRowContext(ctx, "SELECT COALESCE(SpecialFlags, 0) FROM quest_template_addon WHERE ID = ?", questID).Scan(&specialFlags)
	if specialFlags&questSpecialExplorationOrEvent != 0 && !row.explored {
		return false
	}
	if specialFlags&questSpecialFlagsTimed != 0 && row.timer <= uint32(time.Now().Unix()) {
		return false
	}
	if reqMoney < 0 && int64(s.player.Money) < -reqMoney {
		return false
	}
	if repFaction > 0 && int64(s.reputationStanding(uint32(repFaction))) < repValue {
		return false
	}
	return true
}

func luaStringArg(args []any, index int) (string, error) {
	if index >= len(args) {
		return "", fmt.Errorf("argument %d is required", index+1)
	}
	message, ok := args[index].(string)
	if !ok {
		return "", fmt.Errorf("argument %d must be a string", index+1)
	}
	return message, nil
}

func luaUint64(value any) (uint64, error) {
	switch value := value.(type) {
	case scripting.UInt64:
		return uint64(value), nil
	case scripting.Int64:
		if value >= 0 {
			return uint64(value), nil
		}
	case uint8:
		return uint64(value), nil
	case uint16:
		return uint64(value), nil
	case uint32:
		return uint64(value), nil
	case uint64:
		return value, nil
	case int:
		if value >= 0 {
			return uint64(value), nil
		}
	case int64:
		if value >= 0 {
			return uint64(value), nil
		}
	case float64:
		if value >= 0 && value <= math.MaxUint64 && value == math.Trunc(value) {
			return uint64(value), nil
		}
	case float32:
		if value >= 0 && value == float32(math.Trunc(float64(value))) {
			return uint64(value), nil
		}
	case string:
		return strconv.ParseUint(value, 10, 64)
	}
	return 0, fmt.Errorf("value is not unsigned")
}

func luaInt64Arg(args []any, index int) (int64, error) {
	if index >= len(args) {
		return 0, fmt.Errorf("argument %d is required", index+1)
	}
	switch value := args[index].(type) {
	case int:
		return int64(value), nil
	case int64:
		return value, nil
	case float64:
		if value >= math.MinInt64 && value <= math.MaxInt64 && value == math.Trunc(value) {
			return int64(value), nil
		}
	case string:
		return strconv.ParseInt(value, 10, 64)
	}
	return 0, fmt.Errorf("argument %d must be int64", index+1)
}

func luaFloat32Arg(args []any, index int) (float32, error) {
	if index >= len(args) {
		return 0, fmt.Errorf("argument %d is required", index+1)
	}
	var value float64
	switch current := args[index].(type) {
	case float64:
		value = current
	case float32:
		value = float64(current)
	case int:
		value = float64(current)
	case int64:
		value = float64(current)
	default:
		return 0, fmt.Errorf("argument %d must be number", index+1)
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) > maxPositionCoordinate {
		return 0, fmt.Errorf("argument %d is outside position limits", index+1)
	}
	return float32(value), nil
}

func isMissingTableError(err error) bool {
	if err == nil {
		return false
	}
	value := strings.ToLower(err.Error())
	return strings.Contains(value, "no such table") || strings.Contains(value, "doesn't exist") || strings.Contains(value, "unknown table")
}
