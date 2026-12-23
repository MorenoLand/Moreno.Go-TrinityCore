// Package world: gobject command script.
//
// This file ports AddSC_gobject_commandscript (cs_gobject.cpp, SIXTEENTH of the
// 39 Commands groups in cs_script_loader.cpp: decl 34 / call 79). The whole
// 630-line file is one `gobject_commandscript` class whose table registers 13
// entries: activate, delete, info, move, near, target, turn, spawngroup,
// despawngroup (both owned by HandleNpcSpawnGroup/HandleNpcDespawnGroup in
// cs_npc.cpp:1356/1397 but registered here too), "add temp", "add",
// "set phase", "set state". The old handleCmdGObject stub in commands.go
// ("GameObject command %s accepted.") is replaced by this sub-dispatcher.
//
// LANG texts are inlined from TDB enUS (the tree carries no trinity_string
// seed); the LANG id is cited on each message.
package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// handleCmdGObject mirrors gobject_commandscript::GetCommands (cs_gobject.cpp:58):
// per-arm RBAC gates (RBAC.h:256-267, 725-726) and Trinity per-level prefix
// matching, including the two-level "add temp" / "set phase" / "set state"
// nested commands. The tree registers only the first level ("add", "set"):
// multi-word child names break resolve's prefix canonicalization (a bare
// "set" token ambiguates "set phase"/"set state", and "set ownership"-style
// names never match per-word), so the handler owns the second level itself.
// The bool reports C++ handler success: RBAC denial returns false silently
// so dispatchCommand shows the node's help listing; paths that print a
// message return true.
func (s *session) handleCmdGObject(ctx context.Context, args []string) bool {
	const syntax = "Syntax: .gobject activate <guid> | .gobject add <entry> [spawntime] | .gobject add temp <entry> [spawntime] | .gobject delete <guid> | .gobject info [guid] <entry|guid> | .gobject move <guid> [x y z] | .gobject near [dist] | .gobject target [entry|name] | .gobject turn <guid> [oz] [oy] [ox] | .gobject spawngroup <groupId> [force] [ignorerespawn] | .gobject despawngroup <groupId> [removerespawntime] | .gobject set phase <guid> <phaseMask> | .gobject set state <guid> <type> [state]"
	if len(args) == 0 {
		s.sendSysMessage(syntax)
		return true
	}
	if s.player == nil {
		s.sendSysMessage("You must be in game to use that command.")
		return true
	}
	needArgs := func(n int) bool {
		if len(args) < n+1 {
			s.sendSysMessage(syntax)
			return false
		}
		return true
	}
	switch sub := strings.ToLower(args[0]); sub {
	case "activate":
		if !s.commandAllowed(ctx, permissionCommandGObjectActivate) {
			return false
		}
		if !needArgs(1) {
			return true
		}
		return s.handleGObjectActivate(ctx, args[1:])
	case "delete":
		if !s.commandAllowed(ctx, permissionCommandGObjectDelete) {
			return false
		}
		if !needArgs(1) {
			return true
		}
		return s.handleGObjectDelete(ctx, args[1:])
	case "info":
		if !s.commandAllowed(ctx, permissionCommandGObjectInfo) {
			return false
		}
		if !needArgs(1) {
			return true
		}
		return s.handleGObjectInfo(ctx, args[1:])
	case "move":
		if !s.commandAllowed(ctx, permissionCommandGObjectMove) {
			return false
		}
		if !needArgs(1) {
			return true
		}
		return s.handleGObjectMove(ctx, args[1:])
	case "near":
		if !s.commandAllowed(ctx, permissionCommandGObjectNear) {
			return false
		}
		return s.handleGObjectNear(ctx, args[1:])
	case "target":
		if !s.commandAllowed(ctx, permissionCommandGObjectTarget) {
			return false
		}
		return s.handleGObjectTarget(ctx, args[1:])
	case "turn":
		if !s.commandAllowed(ctx, permissionCommandGObjectTurn) {
			return false
		}
		if !needArgs(1) {
			return true
		}
		return s.handleGObjectTurn(ctx, args[1:])
	case "spawngroup":
		if !s.commandAllowed(ctx, permissionCommandGObjectSpawnGroup) {
			return false
		}
		if !needArgs(1) {
			return true
		}
		return s.handleGObjectSpawnGroup(ctx, args[1:])
	case "despawngroup":
		if !s.commandAllowed(ctx, permissionCommandGObjectDespawnGroup) {
			return false
		}
		if !needArgs(1) {
			return true
		}
		return s.handleGObjectDespawnGroup(ctx, args[1:])
	case "add":
		if len(args) > 1 && strings.HasPrefix("temp", strings.ToLower(args[1])) {
			if !s.commandAllowed(ctx, permissionCommandGObjectAddTemp) {
				return false
			}
			return s.handleGObjectAddTemp(ctx, args[2:])
		}
		if !s.commandAllowed(ctx, permissionCommandGObjectAdd) {
			return false
		}
		if !needArgs(1) {
			return true
		}
		return s.handleGObjectAdd(ctx, args[1:])
	case "set":
		if !needArgs(2) {
			return true
		}
		switch lvl := strings.ToLower(args[1]); {
		case strings.HasPrefix("phase", lvl):
			if !s.commandAllowed(ctx, permissionCommandGObjectSetPhase) {
				return false
			}
			return s.handleGObjectSetPhase(ctx, args[2:])
		case strings.HasPrefix("state", lvl):
			if !s.commandAllowed(ctx, permissionCommandGObjectSetState) {
				return false
			}
			return s.handleGObjectSetState(ctx, args[2:])
		default:
			s.sendSysMessage(syntax)
		}
	default:
		s.sendSysMessage(syntax)
	}
	return true
}

// gobjectSpawnRow is the DB-facing subset of the gameobject table columns the
// gobject arms read or write.
type gobjectSpawnRow struct {
	guid                   uint32
	entry                  uint32
	mapID                  uint32
	x, y, z                float32
	orientation            float32
	rot0, rot1, rot2, rot3 float32
	phaseMask              uint32
	state                  uint8
	animProgress           uint8
	spawnSecs              int64
}

// gobjectSpawnByGUID mirrors ChatHandler::GetObjectFromPlayerMapByDbGuid for
// the command layer: it loads the spawn row and rejects anything not on the
// player's map (the C++ lookup returns null for cross-map spawns).
func (s *session) gobjectSpawnByGUID(ctx context.Context, db *sql.DB, spawnID uint32) (*gobjectSpawnRow, bool) {
	var row gobjectSpawnRow
	err := db.QueryRowContext(ctx, `SELECT guid, id, map, position_x, position_y, position_z, orientation, rotation0, rotation1, rotation2, rotation3, phaseMask, state, animprogress, spawntimesecs FROM gameobject WHERE guid = ?`, spawnID).
		Scan(&row.guid, &row.entry, &row.mapID, &row.x, &row.y, &row.z, &row.orientation, &row.rot0, &row.rot1, &row.rot2, &row.rot3, &row.phaseMask, &row.state, &row.animProgress, &row.spawnSecs)
	if errors.Is(err, sql.ErrNoRows) {
		s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %d) could not be found.", spawnID)) // LANG_COMMAND_OBJNOTFOUND (273)
		return nil, false
	}
	if err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject lookup error: %v", err))
		return nil, false
	}
	if row.mapID != s.player.Map {
		s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %d) could not be found.", spawnID)) // LANG_COMMAND_OBJNOTFOUND (273)
		return nil, false
	}
	return &row, true
}

// gobjectSpawnRowByGUID mirrors gobjectSpawnByGUID without the same-map
// gate: C++ DeleteFromDB and the info spawn-data lookup apply to any map
// (cs_gobject.cpp:301, 454); only the live-object arms need the player's
// map. No-row still reports LANG_COMMAND_OBJNOTFOUND (273).
func (s *session) gobjectSpawnRowByGUID(ctx context.Context, db *sql.DB, spawnID uint32) (*gobjectSpawnRow, bool) {
	var row gobjectSpawnRow
	err := db.QueryRowContext(ctx, `SELECT guid, id, map, position_x, position_y, position_z, orientation, rotation0, rotation1, rotation2, rotation3, phaseMask, state, animprogress, spawntimesecs FROM gameobject WHERE guid = ?`, spawnID).
		Scan(&row.guid, &row.entry, &row.mapID, &row.x, &row.y, &row.z, &row.orientation, &row.rot0, &row.rot1, &row.rot2, &row.rot3, &row.phaseMask, &row.state, &row.animProgress, &row.spawnSecs)
	if errors.Is(err, sql.ErrNoRows) {
		s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %d) could not be found.", spawnID)) // LANG_COMMAND_OBJNOTFOUND (273)
		return nil, false
	}
	if err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject lookup error: %v", err))
		return nil, false
	}
	return &row, true
}

// gobjectTemplateRow mirrors the gameobject_template columns the arms need.
type gobjectTemplateRow struct {
	entry     uint32
	goType    uint8
	displayID uint32
	name      string
	size      float32
	aiName    string
	script    string
	data1     uint32
}

func gobjectTemplateByEntry(ctx context.Context, db *sql.DB, entry uint32) (*gobjectTemplateRow, error) {
	var t gobjectTemplateRow
	err := db.QueryRowContext(ctx, `SELECT entry, type, displayId, name, size, COALESCE(AIName, ''), COALESCE(ScriptName, ''), COALESCE(data1, 0) FROM gameobject_template WHERE entry = ?`, entry).
		Scan(&t.entry, &t.goType, &t.displayID, &t.name, &t.size, &t.aiName, &t.script, &t.data1)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// parseGObjectEntry mirrors the GameObjectEntry variant (cs_gobject.cpp:51):
// a hyperlink |Hgameobject_entry:id| or a bare entry id. C++
// ParseSingleHyperlink (Hyperlinks.cpp:34-60) requires the |c<8 hex> color
// prefix, so it is stripped when present; the numeric leg is base-0
// (StringTo<uint32>, StringConvert.h:43-69) like every other uint32 arg.
func parseGObjectEntry(arg string) (uint32, bool) {
	arg = stripGObjectLinkColor(arg)
	if strings.HasPrefix(arg, "|Hgameobject_entry:") {
		rest := strings.TrimPrefix(arg, "|Hgameobject_entry:")
		if i := strings.Index(rest, "|"); i >= 0 {
			rest = rest[:i]
		}
		return parseCommandUint32(rest)
	}
	return parseCommandUint32(arg)
}

// stripGObjectLinkColor drops the optional |c<8 hex> color prefix C++
// hyperlinks carry (Hyperlinks.cpp:34-60); a bare |H...| link is unchanged.
func stripGObjectLinkColor(arg string) string {
	if len(arg) > 10 && strings.HasPrefix(arg, "|c") && strings.HasPrefix(arg[10:], "|H") {
		return arg[10:]
	}
	return arg
}

// parseGObjectSpawnID mirrors the GameObjectSpawnId variant
// (cs_gobject.cpp:50): a hyperlink |Hgameobject:guid| or a bare spawn id.
// The guid arms previously parsed numerics only, so a shift-clicked GO link
// fell through to OBJNOTFOUND where C++ resolves it to the spawn.
func parseGObjectSpawnID(arg string) (uint32, bool) {
	arg = stripGObjectLinkColor(arg)
	if strings.HasPrefix(arg, "|Hgameobject:") {
		rest := strings.TrimPrefix(arg, "|Hgameobject:")
		if i := strings.Index(rest, "|"); i >= 0 {
			rest = rest[:i]
		}
		return parseCommandUint32(rest)
	}
	return parseCommandUint32(arg)
}

// gobjectQuatFromEulerZYX mirrors QuaternionData::fromEulerAnglesZYX
// (cs_gobject.cpp:139, 165).
func gobjectQuatFromEulerZYX(yaw, pitch, roll float64) (x, y, z, w float32) {
	cy, sy := math.Cos(yaw/2), math.Sin(yaw/2)
	cp, sp := math.Cos(pitch/2), math.Sin(pitch/2)
	cr, sr := math.Cos(roll/2), math.Sin(roll/2)
	return float32(sr*cp*cy - cr*sp*sy),
		float32(cr*sp*cy + sr*cp*sy),
		float32(cr*cp*sy - sr*sp*cy),
		float32(cr*cp*cy + sr*sp*sy)
}

// gobjectEulerFromQuat mirrors QuaternionData::toEulerAnglesZYX
// (cs_gobject.cpp:565).
func gobjectEulerFromQuat(x, y, z, w float32) (yaw, pitch, roll float32) {
	fx, fy, fz, fw := float64(x), float64(y), float64(z), float64(w)
	yaw = float32(math.Atan2(2*(fw*fz+fx*fy), 1-2*(fy*fy+fz*fz)))
	sinp := 2 * (fw*fy - fz*fx)
	if sinp > 1 {
		sinp = 1
	} else if sinp < -1 {
		sinp = -1
	}
	pitch = float32(math.Asin(sinp))
	roll = float32(math.Atan2(2*(fw*fx+fy*fz), 1-2*(fx*fx+fy*fy)))
	return yaw, pitch, roll
}

// quaternionIsUnit mirrors QuaternionData::isUnit (GameObject.cpp:96-99):
// |x^2+y^2+z^2+w^2-1| < 1e-5 in float arithmetic. The two C++ callers are
// the load-time validations: a non-unit gameobject rotation defaults to
// the orientation-only quaternion (ObjectMgr.cpp:2518-2522) and a non-unit
// gameobject_addon parent rotation defaults to identity
// (ObjectMgr.cpp:1385-1389).
func quaternionIsUnit(x, y, z, w float32) bool {
	return math.Abs(float64(x*x+y*y+z*z+w*w-1.0)) < 1e-5
}

// validatedGameObjectRotation applies the ObjectMgr.cpp:2518-2522 load
// rule to a DB rotation: non-unit quaternions are replaced by
// fromEulerAnglesZYX(orientation, 0, 0).
func validatedGameObjectRotation(x, y, z, w, orientation float32) (float32, float32, float32, float32) {
	if quaternionIsUnit(x, y, z, w) {
		return x, y, z, w
	}
	return gobjectQuatFromEulerZYX(float64(orientation), 0, 0)
}

// validatedParentRotation applies the ObjectMgr.cpp:1385-1389 load rule
// to a gameobject_addon parent rotation: non-unit quaternions reset to
// the QuaternionData default (identity).
func validatedParentRotation(rotation [4]float32) [4]float32 {
	if quaternionIsUnit(rotation[0], rotation[1], rotation[2], rotation[3]) {
		return rotation
	}
	return [4]float32{0, 0, 0, 1}
}

// gobjectRefreshSpawn mirrors the C++ Delete()+LoadFromDB() respawn trick
// (cs_gobject.cpp:351-361, 396-406): the 3.3.5a client caches deleted objects,
// so the object is despawned and re-broadcast as a fresh create block.
// The re-broadcast runs the CanNeverSee phase leg on the DB row's
// phaseMask (LoadFromDB with addToWorld runs UpdateObjectVisibilityOnCreate);
// the preceding despawn stays broad so old-phase seers who saw the object
// still receive it, and a never-seen despawn is a client no-op.
// No nil-player fallback: command dispatch guarantees a loaded player
// (handleMessageChat gates on playerLoaded && player != nil, and packets
// dispatch sequentially per session with player nilled only on logout),
// so the gated create is the only arm.
func (s *session) gobjectRefreshSpawn(ctx context.Context, db *sql.DB, spawnID uint32) {
	row, ok := s.gobjectSpawnByGUID(ctx, db, spawnID)
	if !ok {
		return
	}
	packed := gameObjectGUID(row.guid, row.entry)
	s.server.broadcastGameObjectDespawn(row.mapID, packed)
	tmpl, err := gobjectTemplateByEntry(ctx, db, row.entry)
	if err != nil {
		return
	}
	// LoadFromDB's Create carries the full row: state/animprogress
	// from the spawn row (animprogress through the Create switch),
	// flags/faction from the override/addon join, parent rotation
	// from gameobject_addon, NODESPAWN derivation on top. The old
	// skeleton re-broadcast READY/anim 0/no flags after add/move/
	// turn/set-phase until the next grid sweep.
	var flags, faction, data3, data4, data5, data11 int64
	var pr0, pr1, pr2, pr3 float64
	refreshQuery := func(overrideJoin, flagsExpr, factionExpr string) string {
		return `SELECT ` + flagsExpr + `, ` + factionExpr + `,
			COALESCE(ga.parent_rotation0, 0), COALESCE(ga.parent_rotation1, 0), COALESCE(ga.parent_rotation2, 0), COALESCE(ga.parent_rotation3, 1),
			COALESCE(t.data3, 0), COALESCE(t.data4, 0), COALESCE(t.data5, 0), COALESCE(t.data11, 0)
			FROM gameobject AS g
			JOIN gameobject_template AS t ON t.entry = g.id
			LEFT JOIN gameobject_template_addon AS ta ON ta.entry = g.id
			` + overrideJoin + `
			LEFT JOIN gameobject_addon AS ga ON ga.guid = g.guid
			WHERE g.guid = ? LIMIT 1`
	}
	scan := func(query string) error {
		return db.QueryRowContext(ctx, query, row.guid).Scan(&flags, &faction, &pr0, &pr1, &pr2, &pr3, &data3, &data4, &data5, &data11)
	}
	if err := scan(refreshQuery("LEFT JOIN gameobject_overrides AS ov ON ov.spawnId = g.guid", "COALESCE(ov.flags, ta.flags, 0)", "COALESCE(ov.faction, ta.faction, 0)")); err != nil {
		_ = scan(refreshQuery("", "COALESCE(ta.flags, 0)", "COALESCE(ta.faction, 0)"))
	}
	animProgress := row.animProgress
	switch tmpl.goType {
	case GameObjectTypeTrap, GameObjectTypeFishingNode:
		animProgress = 0
	case GameObjectTypeDestructibleBuilding:
		animProgress = 255
	}
	if gameObjectLoadNoDespawn(tmpl.goType, row.spawnSecs, data3, data4, data5, data11) {
		flags |= int64(goFlagNoDespawn)
	}
	rotX, rotY, rotZ, rotW := validatedGameObjectRotation(row.rot0, row.rot1, row.rot2, row.rot3, row.orientation)
	spawn := gameObjectSpawn{
		GUID:           row.guid,
		Entry:          row.entry,
		Map:            row.mapID,
		X:              row.x,
		Y:              row.y,
		Z:              row.z,
		Orientation:    row.orientation,
		RotationX:      rotX,
		RotationY:      rotY,
		RotationZ:      rotZ,
		RotationW:      rotW,
		State:          row.state,
		AnimProgress:   animProgress,
		Type:           tmpl.goType,
		DisplayID:      tmpl.displayID,
		Size:           tmpl.size,
		Flags:          uint32(flags),
		Faction:        uint32(faction),
		PhaseMask:      row.phaseMask,
		ParentRotation: validatedParentRotation([4]float32{float32(pr0), float32(pr1), float32(pr2), float32(pr3)}),
	}
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(buildGameObjectUpdate(spawn, true))
	if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil && packet != nil {
		s.server.broadcastGameObjectCreateToVisibleSetAt(packet.Opcode, packet.Payload.Bytes(), row.mapID, s.player.InstanceID, row.x, row.y, row.z, row.phaseMask)
	}
}

// handleGObjectActivate mirrors HandleGameObjectActivateCommand
// (cs_gobject.cpp:84): the spawn must exist on the player's map
// (LANG_COMMAND_OBJNOTFOUND = 273 otherwise). The live object is materialized
// through the dynamic-state registry (the same path handleGameObjectUse takes
// for player clicks) and flipped to GO_READY.
// Fidelity gap: GameObject::UseDoorOrButton (door auto-close timing from the
// template, button press/loot-window packets) has no Go bridge beyond the
// state flip pushed by broadcastGameObjectResetState.
func (s *session) handleGObjectActivate(ctx context.Context, args []string) bool {
	if len(args) != 1 {
		s.sendSysMessage("Syntax: .gobject activate <guid>")
		return true
	}
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	spawnID, parseOK := parseGObjectSpawnID(args[0])
	if !parseOK {
		s.sendSysMessage("Syntax: .gobject activate <guid>")
		return true
	}
	if spawnID == 0 {
		s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %s) could not be found.", args[0])) // LANG_COMMAND_OBJNOTFOUND (273)
		return true
	}
	row, ok := s.gobjectSpawnByGUID(ctx, db, uint32(spawnID))
	if !ok {
		return true
	}
	dyn, err := s.server.getOrLoadGameObjectState(ctx, gameObjectGUID(row.guid, row.entry), row.guid, row.entry, row.mapID, s.player.InstanceID)
	if err != nil || dyn == nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %d) could not be found.", row.guid)) // LANG_COMMAND_OBJNOTFOUND (273)
		return true
	}
	s.server.setGameObjectState(dyn.GUID, GameObjectStateReady)
	s.server.broadcastGameObjectResetState(row.mapID, dyn.GUID)
	s.sendSysMessage("Object activated!")
	return true
}

// handleGObjectDelete mirrors HandleGameObjectDeleteCommand
// (cs_gobject.cpp:301): an owner-attached live spawn is despawned first
// (the C++ owner->RemoveGameObject path; a non-player owner blocks the delete
// with LANG_COMMAND_DELOBJREFERCREATURE = 274), then GameObject::DeleteFromDB
// (LANG_COMMAND_DELOBJMESSAGE = 275, LANG_COMMAND_OBJNOTFOUND = 273).
func (s *session) handleGObjectDelete(ctx context.Context, args []string) bool {
	if len(args) != 1 {
		s.sendSysMessage("Syntax: .gobject delete <guid>")
		return true
	}
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	spawnID, parseOK := parseGObjectSpawnID(args[0])
	if !parseOK {
		s.sendSysMessage("Syntax: .gobject delete <guid>")
		return true
	}
	if spawnID == 0 {
		s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %s) could not be found.", args[0])) // LANG_COMMAND_OBJNOTFOUND (273)
		return true
	}
	// C++ DeleteFromDB runs regardless of the live lookup (cs_gobject.cpp:301),
	// so a cross-map DB row deletes too; only the owner gate needs the live
	// object on the player's map.
	row, ok := s.gobjectSpawnRowByGUID(ctx, db, uint32(spawnID))
	if !ok {
		return true
	}
	packed := gameObjectGUID(row.guid, row.entry)
	if dyn := s.server.gameObjectState(row.mapID, s.player.InstanceID, packed); dyn != nil && dyn.OwnerGUID != 0 {
		// C++ blocks only when the owner is missing or not a player
		// (cs_gobject.cpp:309-320); another player's GO deletes fine.
		if s.server.playerSessionForGUID(dyn.OwnerGUID) == nil {
			s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %d) is in use by another object (GUID low %d).", row.guid, uint32(dyn.OwnerGUID))) // LANG_COMMAND_DELOBJREFERCREATURE (274)
			return true
		}
		s.server.despawnDynamicGameObject(packed)
	}
	s.server.broadcastGameObjectDespawn(row.mapID, packed)
	res, err := db.ExecContext(ctx, "DELETE FROM gameobject WHERE guid = ?", row.guid)
	if err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject delete error: %v", err))
		return true
	}
	if n, _ := res.RowsAffected(); n == 0 {
		s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %d) could not be found.", row.guid)) // LANG_COMMAND_OBJNOTFOUND (273)
		return true
	}
	s.sendSysMessage(fmt.Sprintf("Gameobject (GUID: %d) removed", row.guid)) // LANG_COMMAND_DELOBJMESSAGE (275)
	return true
}

// handleGObjectInfo mirrors HandleGameObjectInfoCommand (cs_gobject.cpp:454):
// "info [guid] <entry|guid>" — the bare-number form is an entry (the C++
// Variant resolves a bare uint32 to the entry alternative); the guid form
// loads the spawn row for location/rotation lines.
func (s *session) handleGObjectInfo(ctx context.Context, args []string) bool {
	if len(args) > 2 {
		s.sendSysMessage("Syntax: .gobject info [guid] <entry|guid>")
		return true
	}
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	var entry uint32
	var spawn *gobjectSpawnRow
	// The spawn-data lookup has no map gate in C++ (cs_gobject.cpp:454-500):
	// cross-map guids still print their DB-backed info lines.
	if strings.HasPrefix(stripGObjectLinkColor(args[0]), "|Hgameobject:") {
		spawnID, ok := parseGObjectSpawnID(args[0])
		if !ok {
			s.sendSysMessage("Syntax: .gobject info [guid] <entry|guid>")
			return true
		}
		var spawnOK bool
		spawn, spawnOK = s.gobjectSpawnRowByGUID(ctx, db, spawnID)
		if !spawnOK {
			return true
		}
		entry = spawn.entry
	} else if strings.ToLower(args[0]) == "guid" {
		// EXACT_SEQUENCE("guid") (ChatCommandTags.h:93-106): the full token
		// must equal "guid"; abbreviated "g"/"gu"/"gui" do not match.
		if len(args) < 2 {
			s.sendSysMessage("Syntax: .gobject info [guid] <entry|guid>")
			return true
		}
		spawnID, ok := parseGObjectSpawnID(args[1])
		if !ok {
			s.sendSysMessage("Syntax: .gobject info [guid] <entry|guid>")
			return true
		}
		var spawnOK bool
		spawn, spawnOK = s.gobjectSpawnRowByGUID(ctx, db, spawnID)
		if !spawnOK {
			return true
		}
		entry = spawn.entry
	} else {
		var ok bool
		entry, ok = parseGObjectEntry(args[0])
		if !ok {
			s.sendSysMessage("Syntax: .gobject info [guid] <entry|guid>")
			return true
		}
		if entry == 0 {
			s.sendSysMessage(fmt.Sprintf("Gameobject (Entry: %s) does not exist.", args[0])) // LANG_GAMEOBJECT_NOT_EXIST (522)
			return true
		}
	}
	tmpl, err := gobjectTemplateByEntry(ctx, db, entry)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.sendSysMessage(fmt.Sprintf("Gameobject (Entry: %d) does not exist.", entry)) // LANG_GAMEOBJECT_NOT_EXIST (522)
			return true
		}
		s.sendSysMessage(fmt.Sprintf("Gameobject lookup error: %v", err))
		return true
	}
	lootID := uint32(0)
	if tmpl.goType == GameObjectTypeChest || tmpl.goType == GameObjectTypeFishingHole {
		lootID = tmpl.data1
	}
	if spawn != nil {
		s.sendSysMessage(fmt.Sprintf("SpawnID: %d Position: %f %f %f", spawn.guid, spawn.x, spawn.y, spawn.z)) // LANG_SPAWNINFO_SPAWNID_LOCATION (5073)
		yaw, pitch, roll := gobjectEulerFromQuat(spawn.rot0, spawn.rot1, spawn.rot2, spawn.rot3)
		s.sendSysMessage(fmt.Sprintf("Rotation: %f %f %f", yaw, pitch, roll)) // LANG_SPAWNINFO_ROTATION (5074)
		var flags, faction int64
		// C++ prints LANG_GOINFO_ADDON whenever an override/addon exists
		// (cs_gobject.cpp:549-552), even when both values are zero.
		if err := db.QueryRowContext(ctx, "SELECT COALESCE(flags, 0), COALESCE(faction, 0) FROM gameobject_template_addon WHERE entry = ?", entry).Scan(&flags, &faction); err == nil {
			s.sendSysMessage(fmt.Sprintf("Faction: %d Flags: %d", faction, flags)) // LANG_GOINFO_ADDON (85)
		}
	}
	s.sendSysMessage(fmt.Sprintf("Entry: %d", tmpl.entry))        // LANG_GOINFO_ENTRY (5024)
	s.sendSysMessage(fmt.Sprintf("Type: %d", tmpl.goType))        // LANG_GOINFO_TYPE (5025)
	s.sendSysMessage(fmt.Sprintf("LootID: %d", lootID))          // LANG_GOINFO_LOOTID (5028)
	s.sendSysMessage(fmt.Sprintf("DisplayID: %d", tmpl.displayID)) // LANG_GOINFO_DISPLAYID (5026)
	s.sendSysMessage(fmt.Sprintf("Name: %s", tmpl.name))          // LANG_GOINFO_NAME (5027)
	s.sendSysMessage(fmt.Sprintf("Size: %f", tmpl.size))          // LANG_GOINFO_SIZE (84)
	s.sendSysMessage(fmt.Sprintf("AIName: %s ScriptName: %s", tmpl.aiName, tmpl.script)) // LANG_OBJECTINFO_AIINFO (5031)
	// Fidelity gaps: LANG_GOINFO_MODEL (86, GameObjectDisplayInfo.dbc has no Go
	// bridge), LANG_OBJECTINFO_AITYPE (5083, no GameObjectAI model),
	// LANG_SPAWNINFO_GROUP_ID (5070) / LANG_SPAWNINFO_COMPATIBILITY_MODE (5071)
	// (no spawn-group / respawn-compatibility model).
	return true
}

// syncLiveGameObjectRelocation writes a .gobject move/turn relocation
// through to the live records: C++ Relocates the live object before
// SaveToDB + Delete/LoadFromDB (cs_gobject.cpp:349-361, :396-406), so
// a materialized dynamic state (served by gameObjectPositionInInstance
// and Lua snapshots) and a transport passenger's static local row must
// not keep the pre-move coordinates after the DB row changes.
func (s *Server) syncLiveGameObjectRelocation(spawnID, entry uint32, x, y, z, orientation float32, rot [4]float32) {
	if s == nil {
		return
	}
	packed := gameObjectGUID(spawnID, entry)
	s.objectsMu.Lock()
	apply := func(st *dynamicGameObjectState) {
		if st != nil {
			st.X, st.Y, st.Z, st.Orientation = x, y, z, orientation
			st.LocalRotation = rot
		}
	}
	apply(s.dynamicGameObjects[packed])
	for _, states := range s.instanceGameObjects {
		apply(states[packed])
	}
	s.objectsMu.Unlock()
	s.transportMu.Lock()
	for _, transport := range s.transports {
		if transport == nil {
			continue
		}
		for i := range transport.StaticObjects {
			if transport.StaticObjects[i].GUID == spawnID {
				transport.StaticObjects[i].X, transport.StaticObjects[i].Y, transport.StaticObjects[i].Z = x, y, z
				transport.StaticObjects[i].Orientation = orientation
				transport.StaticObjects[i].RotationX, transport.StaticObjects[i].RotationY = rot[0], rot[1]
				transport.StaticObjects[i].RotationZ, transport.StaticObjects[i].RotationW = rot[2], rot[3]
			}
		}
	}
	s.transportMu.Unlock()
}

// handleGObjectMove mirrors HandleGameObjectMoveCommand (cs_gobject.cpp:372):
// explicit xyz or the player's position, then SaveToDB plus the delete/reload
// respawn trick (here: despawn + fresh create broadcast).
func (s *session) handleGObjectMove(ctx context.Context, args []string) bool {
	// C++ xyz is Optional<array<float,3>> (cs_gobject.cpp:372): exactly 0 or
	// 3 coords; a partial xyz fails parsing instead of falling back to the
	// player's position.
	if len(args) != 1 && len(args) != 4 {
		s.sendSysMessage("Syntax: .gobject move <guid> [x y z]")
		return true
	}
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	spawnID, parseOK := parseGObjectSpawnID(args[0])
	if !parseOK {
		s.sendSysMessage("Syntax: .gobject move <guid> [x y z]")
		return true
	}
	if spawnID == 0 {
		// Variant operator! is !value (ChatCommandTags.h:283): guid 0 fails
		// inside the handler (cs_gobject.cpp:373) with no message.
		return false
	}
	row, ok := s.gobjectSpawnByGUID(ctx, db, uint32(spawnID))
	if !ok {
		return true
	}
	x, y, z := s.player.X, s.player.Y, s.player.Z
	if len(args) == 4 {
		coords := make([]float32, 3)
		for i := 0; i < 3; i++ {
			v, ok := parseCommandFloat(args[1+i])
			if !ok {
				s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE (115)
				return true
			}
			coords[i] = float32(v)
		}
		x, y, z = coords[0], coords[1], coords[2]
		// MapManager::IsValidMapCoord (cs_gobject.cpp:386-392) gates
		// only the explicit-xyz arm; the player-position arm is
		// ungated. LANG_INVALID_TARGET_COORD (263).
		if !s.validTrinityMapLocation(row.mapID, x, y, z, row.orientation) {
			s.sendSysMessage(fmt.Sprintf("You cannot teleport to given coordinates (%.2f, %.2f, map %d).", x, y, row.mapID))
			return true
		}
	}
	if _, err := db.ExecContext(ctx, "UPDATE gameobject SET position_x = ?, position_y = ?, position_z = ? WHERE guid = ?", x, y, z, row.guid); err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject move error: %v", err))
		return true
	}
	s.server.syncLiveGameObjectRelocation(row.guid, row.entry, x, y, z, row.orientation,
		[4]float32{row.rot0, row.rot1, row.rot2, row.rot3})
	s.gobjectRefreshSpawn(ctx, db, row.guid)
	tmpl, _ := gobjectTemplateByEntry(ctx, db, row.entry)
	name := ""
	if tmpl != nil {
		name = tmpl.name
	}
	// C++ passes (spawnId, name, spawnId) (cs_gobject.cpp:405).
	s.sendSysMessage(fmt.Sprintf("Move object (GUID: %d Name: %s Entry: %d)", row.guid, name, row.guid)) // LANG_COMMAND_MOVEOBJMESSAGE (277)
	return true
}

// handleGObjectNear mirrors HandleGameObjectNearCommand (cs_gobject.cpp:429):
// WORLD_SEL_GAMEOBJECT_NEAREST against the gameobject table ordered by
// distance, default radius 10 (LANG_GO_LIST_CHAT = 517 per row,
// LANG_COMMAND_NEAROBJMESSAGE = 581 summary).
func (s *session) handleGObjectNear(ctx context.Context, args []string) bool {
	if len(args) > 1 {
		s.sendSysMessage("Syntax: .gobject near [dist]")
		return true
	}
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	distance := 10.0
	if len(args) > 0 {
		// C++ squares the distance in SQL (cs_gobject.cpp:429-438), so a
		// negative radius behaves like its absolute value.
		v, ok := parseCommandFloat(args[0])
		if !ok {
			s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE (115)
			return true
		}
		distance = v
	}
	rows, err := db.QueryContext(ctx, `SELECT g.guid, g.id, g.position_x, g.position_y, g.position_z, g.map, t.name,
		((g.position_x - ?) * (g.position_x - ?) + (g.position_y - ?) * (g.position_y - ?) + (g.position_z - ?) * (g.position_z - ?)) AS dist2
		FROM gameobject AS g JOIN gameobject_template AS t ON t.entry = g.id
		WHERE g.map = ? AND ((g.position_x - ?) * (g.position_x - ?) + (g.position_y - ?) * (g.position_y - ?) + (g.position_z - ?) * (g.position_z - ?)) <= ?
		ORDER BY dist2`,
		s.player.X, s.player.X, s.player.Y, s.player.Y, s.player.Z, s.player.Z,
		s.player.Map,
		s.player.X, s.player.X, s.player.Y, s.player.Y, s.player.Z, s.player.Z, distance*distance)
	if err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject lookup error: %v", err))
		return true
	}
	defer rows.Close()
	var count uint32
	for rows.Next() {
		var guid, entry uint32
		var x, y, z float32
		var mapID uint32
		var name string
		var dist2 float64
		if err := rows.Scan(&guid, &entry, &x, &y, &z, &mapID, &name, &dist2); err != nil {
			continue
		}
		s.sendSysMessage(fmt.Sprintf("%d - |cffffffff|Hgameobject:%d|h[%s]|h|r [%f, %f, %f] Map: %d (%s %s)", guid, guid, name, x, y, z, mapID, "", "")) // LANG_GO_LIST_CHAT (517)
		count++
	}
	s.sendSysMessage(fmt.Sprintf("Search in %d found %d gameobjects.", int(distance), count)) // LANG_COMMAND_NEAROBJMESSAGE (581)
	return true
}

// handleGObjectTarget mirrors HandleGameObjectTargetCommand (cs_gobject.cpp:187):
// nearest spawn by entry id, by template-name substring, or (bare form) the
// nearest spawns filtered to active game events. The first spawn its pool
// has picked, or that has no pool, is taken. The live-respawn lines are
// emitted only when a dynamic state exists for the spawn.
// The detail line is LANG_GAMEOBJECT_DETAIL (524); empty results give
// LANG_COMMAND_TARGETOBJNOTFOUND (266); the event clause mirrors the C++
// eventFilter ("eventEntry IS NULL OR eventEntry IN (<active>)").
func (s *session) handleGObjectTarget(ctx context.Context, args []string) bool {
	if len(args) > 1 {
		s.sendSysMessage("Syntax: .gobject target [entry|name]")
		return true
	}
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	distExpr := "((g.position_x - ?) * (g.position_x - ?) + (g.position_y - ?) * (g.position_y - ?) + (g.position_z - ?) * (g.position_z - ?))"
	type targetRow struct {
		guid, entry uint32
		x, y, z, o  float32
		mapID       uint32
		phase       uint32
	}
	runQuery := func(query string, qargs ...any) []targetRow {
		rows, err := db.QueryContext(ctx, query, qargs...)
		if err != nil {
			return nil
		}
		defer rows.Close()
		var out []targetRow
		for rows.Next() {
			var r targetRow
			if err := rows.Scan(&r.guid, &r.entry, &r.x, &r.y, &r.z, &r.o, &r.mapID, &r.phase); err != nil {
				continue
			}
			out = append(out, r)
		}
		return out
	}
	base := "SELECT g.guid, g.id, g.position_x, g.position_y, g.position_z, g.orientation, g.map, g.phaseMask FROM gameobject AS g "
	px, py, pz := float64(s.player.X), float64(s.player.Y), float64(s.player.Z)
	var found []targetRow
	switch {
	case len(args) == 0:
		eventClause := "AND (geg.eventEntry IS NULL"
		active := s.server.activeEventList(ctx)
		if len(active) > 0 {
			ids := make([]string, len(active))
			for i, id := range active {
				ids[i] = strconv.FormatInt(id, 10)
			}
			eventClause += " OR geg.eventEntry IN (" + strings.Join(ids, ",") + "))"
		} else {
			eventClause += ")"
		}
		found = runQuery(base+"LEFT OUTER JOIN game_event_gameobject AS geg ON geg.guid = g.guid WHERE g.map = ? "+eventClause+" ORDER BY "+distExpr+" ASC LIMIT 10",
			px, px, py, py, pz, pz, s.player.Map)
	case func() bool { _, ok := parseGObjectEntry(args[0]); return ok }():
		entry, _ := parseGObjectEntry(args[0])
		found = runQuery(base+"WHERE g.map = ? AND g.id = ? ORDER BY "+distExpr+" ASC LIMIT 1",
			px, px, py, py, pz, pz, s.player.Map, entry)
	default:
		// The C++ passes the name straight into LIKE '%<name>%', so user
		// % and _ keep their SQL wildcard meaning; a bound parameter needs
		// no EscapeString.
		found = runQuery("SELECT g.guid, g.id, g.position_x, g.position_y, g.position_z, g.orientation, g.map, g.phaseMask FROM gameobject AS g LEFT JOIN gameobject_template AS t ON t.entry = g.id WHERE g.map = ? AND t.name LIKE ? ORDER BY "+distExpr+" ASC LIMIT 1",
			s.player.Map, "%"+args[0]+"%", px, px, py, py, pz, pz)
	}
	if len(found) == 0 {
		s.sendSysMessage("Cannot find any gameobject.") // LANG_COMMAND_TARGETOBJNOTFOUND (266)
		return true
	}
	picked := 0
	for picked < len(found)-1 && s.server.spawnPooledOut(spawnTypeGameObject, gameObjectGUID(found[picked].guid, found[picked].entry)) {
		picked++
	}
	r := found[picked]
	if s.server.spawnPooledOut(spawnTypeGameObject, gameObjectGUID(r.guid, r.entry)) {
		s.sendSysMessage(fmt.Sprintf("Gameobject (Entry: %d) does not exist.", r.entry))
		return true
	}
	tmpl, err := gobjectTemplateByEntry(ctx, db, r.entry)
	if err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject (Entry: %d) does not exist.", r.entry)) // LANG_GAMEOBJECT_NOT_EXIST (522)
		return true
	}
	s.sendSysMessage(fmt.Sprintf("GUID: %d Name: %s SpawnId: %d Entry: %d Position: %f %f %f Map: %d Orientation: %f Phase: %d",
		r.guid, tmpl.name, r.guid, r.entry, r.x, r.y, r.z, r.mapID, r.o, r.phase)) // LANG_GAMEOBJECT_DETAIL (524)
	if dyn := s.server.gameObjectState(r.mapID, s.player.InstanceID, gameObjectGUID(r.guid, r.entry)); dyn != nil {
		s.sendSysMessage(fmt.Sprintf("Default respawn: %s Current respawn: %s",
			secsToTimeStringShort(0), secsToTimeStringShort(0))) // LANG_COMMAND_RAWPAWNTIMES (582)
	}
	// Fidelity gap: live respawn timers (the dynamic state carries no respawn-delay model), so the
	// respawn line reports zeros when a live state exists at all.
	return true
}

// handleGObjectTurn mirrors HandleGameObjectTurnCommand (cs_gobject.cpp:333):
// oz defaults to the player's orientation, oy/ox default to 0; the rotation is
// stored via SetLocalRotationAngles semantics (Euler ZYX -> quaternion columns)
// plus SaveToDB, then the delete/reload respawn trick.
func (s *session) handleGObjectTurn(ctx context.Context, args []string) bool {
	if len(args) > 4 {
		s.sendSysMessage("Syntax: .gobject turn <guid> [oz] [oy] [ox]")
		return true
	}
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	spawnID, parseOK := parseGObjectSpawnID(args[0])
	if !parseOK {
		s.sendSysMessage("Syntax: .gobject turn <guid> [oz] [oy] [ox]")
		return true
	}
	if spawnID == 0 {
		// Variant operator! is !value (ChatCommandTags.h:283): guid 0 fails
		// inside the handler (cs_gobject.cpp:334) with no message.
		return false
	}
	row, ok := s.gobjectSpawnByGUID(ctx, db, uint32(spawnID))
	if !ok {
		return true
	}
	oz := float64(s.player.Orientation)
	oy, ox := 0.0, 0.0
	vals := []*float64{&oz, &oy, &ox}
	for i := 0; i < len(vals) && i+1 < len(args); i++ {
		v, ok := parseCommandFloat(args[1+i])
		if !ok {
			s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE (115)
			return true
		}
		*vals[i] = v
	}
	rotX, rotY, rotZ, rotW := gobjectQuatFromEulerZYX(oz, oy, ox)
	if _, err := db.ExecContext(ctx, "UPDATE gameobject SET orientation = ?, rotation0 = ?, rotation1 = ?, rotation2 = ?, rotation3 = ? WHERE guid = ?",
		float32(oz), rotX, rotY, rotZ, rotW, row.guid); err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject turn error: %v", err))
		return true
	}
	s.server.syncLiveGameObjectRelocation(row.guid, row.entry, row.x, row.y, row.z, float32(oz),
		[4]float32{rotX, rotY, rotZ, rotW})
	s.gobjectRefreshSpawn(ctx, db, row.guid)
	tmpl, _ := gobjectTemplateByEntry(ctx, db, row.entry)
	name := ""
	if tmpl != nil {
		name = tmpl.name
	}
	// C++ passes (spawnId, name, spawnId) (cs_gobject.cpp:360).
	s.sendSysMessage(fmt.Sprintf("Turn object (GUID: %d Name: %s Entry: %d)", row.guid, name, row.guid)) // LANG_COMMAND_TURNOBJMESSAGE (276)
	return true
}

// handleGObjectAdd mirrors HandleGameObjectAddCommand (cs_gobject.cpp:106):
// template validation (LANG_GAMEOBJECT_NOT_EXIST = 522), spawn at the
// player's position/orientation, SaveToDB(mapId, 1<<GetSpawnMode(),
// GetPhaseMaskForSpawn()) (cs_gobject.cpp:160), then the delete/reload
// trick so the object is live. A negative spawntime routes through
// SetRespawnTime (<= 0 zeroes the delay, GameObject.cpp:1330-1336), so
// the stored spawntimesecs clamps at 0.
// Fidelity gaps: the GameObjectDisplayInfo.dbc validity check (no DBC bridge)
// and AddGameobjectToGrid (no server-side grid model).
func (s *session) handleGObjectAdd(ctx context.Context, args []string) bool {
	if len(args) > 2 {
		s.sendSysMessage("Syntax: .gobject add <entry> [spawntime]")
		return true
	}
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	entry, ok := parseGObjectEntry(args[0])
	if !ok {
		s.sendSysMessage("Syntax: .gobject add <entry> [spawntime]")
		return true
	}
	if entry == 0 {
		// Variant operator! is !value (ChatCommandTags.h:283): entry 0
		// fails inside the handler (cs_gobject.cpp:107) with no message.
		return false
	}
	tmpl, err := gobjectTemplateByEntry(ctx, db, entry)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.sendSysMessage(fmt.Sprintf("Gameobject (Entry: %d) does not exist.", entry)) // LANG_GAMEOBJECT_NOT_EXIST (522)
			return true
		}
		s.sendSysMessage(fmt.Sprintf("Gameobject lookup error: %v", err))
		return true
	}
	var spawnTimeSecs int64
	if len(args) > 1 {
		// C++ spawnTimeSecs is Optional<int32>, base-0 (StringConvert.h:43-69).
		v, ok := parseCppBase0Int(args[1])
		if !ok || v < -2147483648 || v > 2147483647 {
			s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE (115)
			return true
		}
		spawnTimeSecs = v
	}
	if spawnTimeSecs < 0 {
		spawnTimeSecs = 0
	}
	rotX, rotY, rotZ, rotW := gobjectQuatFromEulerZYX(float64(s.player.Orientation), 0, 0)
	res, err := db.ExecContext(ctx, `INSERT INTO gameobject (id, map, spawnMask, phaseMask, position_x, position_y, position_z, orientation, rotation0, rotation1, rotation2, rotation3, spawntimesecs, animprogress, state)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 255, 1)`,
		entry, s.player.Map, 1<<s.playerSpawnMode(), s.playerPhaseMaskForSpawn(), s.player.X, s.player.Y, s.player.Z, s.player.Orientation, rotX, rotY, rotZ, rotW, spawnTimeSecs)
	if err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject add error: %v", err))
		return true
	}
	spawnID, _ := res.LastInsertId()
	s.gobjectRefreshSpawn(ctx, db, uint32(spawnID))
	s.sendSysMessage(fmt.Sprintf("Add gameobject (Entry: %d Name: %s SpawnId: %d) at (%f, %f, %f)", entry, tmpl.name, spawnID, s.player.X, s.player.Y, s.player.Z)) // LANG_GAMEOBJECT_ADD (525)
	return true
}

// handleGObjectAddTemp mirrors HandleGameObjectAddTempCommand (cs_gobject.cpp:168):
// Player::SummonGameObject via the dynamic-spawn registry, default 300s.
// Fidelity gap: the auto-despawn timer is a Go time.AfterFunc rather than the
// engine's respawn scheduler.
func (s *session) handleGObjectAddTemp(ctx context.Context, args []string) bool {
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	if len(args) == 0 || len(args) > 2 {
		s.sendSysMessage("Syntax: .gobject add temp <entry> [spawntime]")
		return true
	}
	entry, ok := parseGObjectEntry(args[0])
	if !ok {
		s.sendSysMessage("Syntax: .gobject add temp <entry> [spawntime]")
		return true
	}
	if entry == 0 {
		s.sendSysMessage(fmt.Sprintf("Gameobject (Entry: %s) does not exist.", args[0])) // LANG_GAMEOBJECT_NOT_EXIST (522)
		return true
	}
	tmpl, err := gobjectTemplateByEntry(ctx, db, entry)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.sendSysMessage(fmt.Sprintf("Gameobject (Entry: %d) does not exist.", entry)) // LANG_GAMEOBJECT_NOT_EXIST (522)
			return true
		}
		s.sendSysMessage(fmt.Sprintf("Gameobject lookup error: %v", err))
		return true
	}
	rotX, rotY, rotZ, rotW := gobjectQuatFromEulerZYX(float64(s.player.Orientation), 0, 0)
	spawnSecs := int64(300)
	if len(args) > 1 {
		// C++ spawntime is Optional<uint64>, base-0 (StringConvert.h:43-69);
		// from_chars rejects '-' for unsigned types.
		v, ok := parseCommandUint64(args[1])
		if !ok {
			s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE (115)
			return true
		}
		spawnSecs = int64(v)
	}
	lowGUID := s.server.nextDynamicGameObjectLowGUID()
	size := tmpl.size
	if size <= 0 {
		size = 1.0
	}
	dyn := &dynamicGameObjectState{
		GUID:           gameObjectGUID(lowGUID, entry),
		LowGUID:        lowGUID,
		Entry:          entry,
		OwnerGUID:      s.playerGUID, // cs_gobject.cpp:181 player->SummonGameObject: listed, deleted at logout
		OwnerListed:    true,
		Map:            s.player.Map,
		InstanceID:     s.player.InstanceID,
		X:              s.player.X,
		Y:              s.player.Y,
		Z:              s.player.Z,
		Orientation:    s.player.Orientation,
		State:          GameObjectStateReady,
		AnimProgress:   summonGOAnimProgress(tmpl.goType), // Create animprogress 255 (Object.cpp:2079)
		Type:           tmpl.goType,
		DisplayID:      tmpl.displayID,
		Size:           size,
		ParentRotation: [4]float32{0, 0, 0, 1},
		LocalRotation:  [4]float32{rotX, rotY, rotZ, rotW},
		PhaseMask:      s.currentPlayerPhaseMask(), // GetPhaseMask (Object.cpp:2079)
		IsRuntimeSpawn: true,
	}
	// Listed summon: expiry refreshes, never despawns; spawntime 0
	// arms no timer (armSummonGameObjectRespawn).
	if spawnSecs > 0 {
		s.server.armSummonGameObjectRespawn(dyn, uint32(spawnSecs))
	}
	s.server.spawnDynamicGameObject(dyn)
	return true
}

// handleGObjectSetPhase mirrors HandleGameObjectSetPhaseCommand
// (cs_gobject.cpp:412): zero phaseMask is rejected (LANG_BAD_VALUE = 115),
// then SetPhaseMask(true) + SaveToDB (the phase is persisted and the spawn
// re-broadcast).
func (s *session) handleGObjectSetPhase(ctx context.Context, args []string) bool {
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	if len(args) != 2 {
		s.sendSysMessage("Syntax: .gobject set phase <guid> <phaseMask>")
		return true
	}
	spawnID, parseOK := parseGObjectSpawnID(args[0])
	if !parseOK {
		s.sendSysMessage("Syntax: .gobject set phase <guid> <phaseMask>")
		return true
	}
	if spawnID == 0 {
		// Variant operator! is !value (ChatCommandTags.h:283): guid 0 fails
		// inside the handler (cs_gobject.cpp:430) with no message.
		return false
	}
	row, ok := s.gobjectSpawnByGUID(ctx, db, uint32(spawnID))
	if !ok {
		return true
	}
	phaseMask, ok := parseCommandUint32(args[1])
	if !ok || phaseMask == 0 {
		s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE (115)
		return true
	}
	if _, err := db.ExecContext(ctx, "UPDATE gameobject SET phaseMask = ? WHERE guid = ?", uint32(phaseMask), row.guid); err != nil {
		s.sendSysMessage(fmt.Sprintf("Gameobject set phase error: %v", err))
		return true
	}
	s.gobjectRefreshSpawn(ctx, db, row.guid)
	return true
}

// handleGObjectSetState mirrors HandleGameObjectSetStateCommand
// (cs_gobject.cpp:589): -1 despawns with the despawn animation, -2 fails
// silently (C++ returns false with no message), 0-3 set GAMEOBJECT_BYTES_1
// byte <type> (0 state, 1 type, 2 artkit, 3 animprogress), 4 broadcasts
// SMSG_GAMEOBJECT_CUSTOM_ANIM. Non-state bytes ride the bytes1 values
// update; the state byte keeps the reset-state broadcast + hook path.
func (s *session) handleGObjectSetState(ctx context.Context, args []string) bool {
	db := s.goWorldDB()
	if db == nil {
		s.sendSysMessage("Database not available.")
		return true
	}
	if len(args) < 2 || len(args) > 3 {
		s.sendSysMessage("Syntax: .gobject set state <guid> <type> [state]")
		return true
	}
	spawnID, parseOK := parseGObjectSpawnID(args[0])
	if !parseOK {
		s.sendSysMessage("Syntax: .gobject set state <guid> <type> [state]")
		return true
	}
	if spawnID == 0 {
		// Variant operator! is !value (ChatCommandTags.h:283): guid 0 fails
		// inside the handler (cs_gobject.cpp:590) with no message.
		return false
	}
	row, ok := s.gobjectSpawnByGUID(ctx, db, uint32(spawnID))
	if !ok {
		return true
	}
	// C++ objectType is int32, base-0 (StringConvert.h:43-69).
	objectType64, ok := parseCppBase0Int(args[1])
	if !ok || objectType64 < -2147483648 || objectType64 > 2147483647 {
		s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE (115)
		return true
	}
	objectType := int32(objectType64)
	packed := gameObjectGUID(row.guid, row.entry)
	if objectType < 0 {
		if objectType == -1 {
			s.server.broadcastGameObjectDespawn(row.mapID, packed)
			return true
		}
		if objectType == -2 {
			// C++ returns false with no message (cs_gobject.cpp:605-608);
			// the dispatcher shows the command help.
			return false
		}
		return true
	}
	if len(args) < 3 {
		// C++ returns false with no message when no state is given
		// (cs_gobject.cpp:610).
		return false
	}
	objectState, ok := parseCommandUint32(args[2])
	if !ok {
		s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE (115)
		return true
	}
	applied := false
	if objectType == 4 {
		s.server.broadcastGameObjectCustomAnim(row.mapID, packed, uint32(objectState))
		applied = true
	} else if objectType < 4 {
		// All four GAMEOBJECT_BYTES_1 bytes go through SetByteValue
		// (cs_gobject.cpp:615-617), which sends a plain field update with
		// no hook and no SMSG_GAMEOBJECT_RESET_STATE; byte 0 is the state
		// byte, not a state reset.
		if dyn, err := s.server.getOrLoadGameObjectState(ctx, packed, row.guid, row.entry, row.mapID, s.player.InstanceID); err == nil && dyn != nil {
			s.server.setGameObjectByte1(row.mapID, s.player.InstanceID, packed, int(objectType), uint8(objectState))
			s.server.broadcastGameObjectBytes1InInstance(row.mapID, s.player.InstanceID, packed)
			applied = true
		}
	} else {
		// C++ prints the message for type > 4 too (no branch applies).
		applied = true
	}
	if applied {
		s.sendSysMessage(fmt.Sprintf("Set gobject type %d state %d", objectType, objectState))
	}
	return true
}

// handleGObjectSpawnGroup runs HandleNpcSpawnGroup (cs_npc.cpp:1356, shared
// by the gobject table) on the spawn-group manager; same messages as the
// npc arm.
func (s *session) handleGObjectSpawnGroup(ctx context.Context, args []string) bool {
	groupID, force, ignoreRespawn, ok := parseSpawnGroupArgs(args, true)
	if len(args) == 0 {
		// C++ returns false with no message on empty opts (cs_npc.cpp:1358).
		return false
	}
	if !ok {
		s.sendSysMessage("Syntax: .gobject spawngroup <groupId> [force] [ignorerespawn]")
		return true
	}
	if s.server == nil {
		return true
	}
	db := s.npcWorldDB()
	if db == nil {
		return true
	}
	count, valid := s.server.spawnGroupSpawn(ctx, db, s.player.Map, s.player.InstanceID, groupID, ignoreRespawn, force)
	if !valid {
		s.sendSysMessage(fmt.Sprintf("Spawn group %d is not valid.", groupID))
		return true
	}
	s.sendSysMessage(fmt.Sprintf("Spawned %d objects.", count))
	return true
}

// handleGObjectDespawnGroup runs HandleNpcDespawnGroup (cs_npc.cpp:1397,
// shared by the gobject table) on the spawn-group manager.
func (s *session) handleGObjectDespawnGroup(ctx context.Context, args []string) bool {
	groupID, removeRespawnTime, _, ok := parseSpawnGroupArgs(args, false)
	if len(args) == 0 {
		// C++ returns false with no message on empty opts (cs_npc.cpp:1399).
		return false
	}
	if !ok {
		s.sendSysMessage("Syntax: .gobject despawngroup <groupId> [removerespawntime]")
		return true
	}
	if s.server == nil {
		return true
	}
	db := s.npcWorldDB()
	if db == nil {
		return true
	}
	count, valid := s.server.spawnGroupDespawn(ctx, db, s.player.Map, s.player.InstanceID, groupID, removeRespawnTime)
	if !valid {
		s.sendSysMessage(fmt.Sprintf("Spawn group %d is not valid.", groupID))
		return true
	}
	s.sendSysMessage(fmt.Sprintf("Despawned a total of %d objects.", count))
	return true
}
