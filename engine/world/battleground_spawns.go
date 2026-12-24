package world

import (
	"context"
	"math"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

const (
	bgCreatureHonorTrigger     uint32 = 12999
	bgCreatureRespawnDelay     uint32 = 300
	bgHonorTriggerFactionA     uint32 = 84
	bgHonorTriggerFactionH     uint32 = 83
	bgSpellHonorableDefender25 uint32 = 68652
	bgSpellQuestReward4Bases   uint32 = 24061
	bgSpellQuestReward5Bases   uint32 = 24064
)

// bgTeams maps a team index to its team.
var bgTeams = [2]uint32{teamAlliance, teamHorde}

// bgCreatureSpawn is what a battleground creature needs to come back after its death.
type bgCreatureSpawn struct {
	entry, faction, respawnDelay uint32
	position                     [4]float32
	respawnAt                    time.Time
}

// addCreature is Battleground::AddCreature (Battleground.cpp:1433-1487).
func (bg *battleground) addCreature(ctx context.Context, slot int, entry uint32, position [4]float32) *creatureMotion {
	bg.delCreature(ctx, slot)
	bg.creatureSpawns[slot] = &bgCreatureSpawn{entry: entry, position: position, respawnDelay: bgCreatureRespawnDelay}
	return bg.summonCreature(ctx, slot)
}

func (bg *battleground) summonCreature(ctx context.Context, slot int) *creatureMotion {
	s, spawn := bg.server, bg.creatureSpawns[slot]
	x, y, z, o := spawn.position[0], spawn.position[1], spawn.position[2], spawn.position[3]
	motion := s.summonTempCreature(ctx, tempSummonOrigin{Map: bg.mapID, InstanceID: bg.instanceID, X: x, Y: y, Z: z, O: o, Phase: 1, HasPhase: true, SuppressSummonHooks: true, InitStats: func(m *creatureMotion) {
		if spawn.faction != 0 {
			s.motionMu.Lock()
			m.Faction, m.FactionKnown = spawn.faction, true
			s.motionMu.Unlock()
		}
	}}, spawn.entry, x, y, z, o, tempSummonManualDespawn, 0)
	if motion == nil {
		if s.Logger != nil {
			s.Logger.Error("battleground creature could not be created", "entry", spawn.entry, "map", bg.mapID, "instance", bg.instanceID)
		}
		delete(bg.creatureSpawns, slot)
		return nil
	}
	bg.creatures[slot], spawn.respawnAt = motion.GUID, time.Time{}
	return motion
}

// creature is Battleground::GetBGCreature (Battleground.cpp:1401).
func (bg *battleground) creature(slot int) *creatureMotion {
	if bg.creatures[slot] == 0 {
		return nil
	}
	return bg.server.findCreatureMotion(bg.mapID, bg.instanceID, bg.creatures[slot])
}

func (bg *battleground) creatureDead(slot int) bool {
	motion := bg.creature(slot)
	if motion == nil {
		return true
	}
	bg.server.motionMu.Lock()
	defer bg.server.motionMu.Unlock()
	return motion.Health == 0
}

// respawnCreature is Creature::Respawn (Creature.cpp:2119) for a creature of the match: it returns to its spawn point with the faction it was given.
func (bg *battleground) respawnCreature(ctx context.Context, slot int) {
	spawn := bg.creatureSpawns[slot]
	if spawn == nil {
		return
	}
	bg.delCreature(ctx, slot)
	bg.creatureSpawns[slot] = spawn
	bg.summonCreature(ctx, slot)
}

// updateCreatures respawns the dead creatures whose corpse and respawn delays have both run out (Creature.cpp:760-810).
func (bg *battleground) updateCreatures(ctx context.Context) {
	now := time.Now()
	for slot, spawn := range bg.creatureSpawns {
		switch {
		case !bg.creatureDead(slot):
			spawn.respawnAt = time.Time{}
		case spawn.respawnAt.IsZero():
			spawn.respawnAt = now.Add(time.Duration(bg.server.creatureCorpseDelaySeconds(ctx, spawn.entry)+spawn.respawnDelay) * time.Second)
		case !now.Before(spawn.respawnAt):
			bg.respawnCreature(ctx, slot)
		}
	}
}

func (bg *battleground) setCreatureFaction(slot int, faction uint32) {
	if spawn := bg.creatureSpawns[slot]; spawn != nil {
		spawn.faction = faction
	}
	motion := bg.creature(slot)
	if motion == nil {
		return
	}
	bg.server.motionMu.Lock()
	motion.Faction, motion.FactionKnown = faction, true
	bg.server.motionMu.Unlock()
	bg.server.broadcastCreatureValuesUpdateInInstance(bg.mapID, bg.instanceID, motion.GUID, map[int]uint32{unitFieldFaction: faction})
}

// setCreatureFlags sets or clears unit flags on top of the template ones.
func (bg *battleground) setCreatureFlags(slot int, flags uint32, set bool) {
	motion := bg.creature(slot)
	if motion == nil {
		return
	}
	template := bg.server.loadCreatureStats(context.Background(), motion.Entry).UnitFlags
	bg.server.motionMu.Lock()
	if !motion.UnitFlagsKnown {
		motion.UnitFlags, motion.UnitFlagsKnown = motion.UnitFlags|template, true
	}
	bg.server.motionMu.Unlock()
	bg.server.updateCreatureUnitFlag(motion, flags, set)
}

func (bg *battleground) creatureTalk(ctx context.Context, slot int, group uint8) {
	if motion := bg.creature(slot); motion != nil {
		bg.server.broadcastCreatureTalk(ctx, bg.mapID, bg.instanceID, motion.GUID, motion.Entry, "", group, 0)
	}
}

func (bg *battleground) creatureDoAction(ctx context.Context, slot int, action int32) {
	s, motion := bg.server, bg.creature(slot)
	if motion == nil || s.Features == nil || s.Features.Scripts == nil {
		return
	}
	creature := s.luaMotionCreature(motion)
	if creature == nil {
		return
	}
	args := []any{scripting.CreatureEventOnDoAction, creature, action}
	_, _ = s.Features.Scripts.TriggerCreatureEvent(ctx, motion.Entry, scripting.CreatureEventOnDoAction, args...)
	_, _ = s.Features.Scripts.TriggerUniqueCreatureEvent(ctx, motion.GUID, motion.InstanceID, scripting.CreatureEventOnDoAction, args...)
}

// nearestCreatureTalk is WorldObject::FindNearestCreature with SendChatMessage: the closest living creature of an entry speaks.
func (bg *battleground) nearestCreatureTalk(ctx context.Context, entry uint32, position [4]float32, reach float64, group uint8, target uint64) {
	s := bg.server
	guid := uint64(0)
	s.motionMu.Lock()
	for _, motion := range s.motionMapLocked(bg.mapID, bg.instanceID) {
		if motion.Entry != entry || motion.Health == 0 {
			continue
		}
		if d := distance3D(position[0], position[1], position[2], motion.X, motion.Y, motion.Z); d <= reach {
			guid, reach = motion.GUID, d
		}
	}
	s.motionMu.Unlock()
	if guid != 0 {
		s.broadcastCreatureTalk(ctx, bg.mapID, bg.instanceID, guid, entry, "", group, target)
	}
}

// addHonorTrigger puts up the invisible creature whose aura raises the honor of the defenders around it.
func (bg *battleground) addHonorTrigger(ctx context.Context, slot int, position [4]float32, team int, spellID uint32) {
	if bg.creatures[slot] == 0 && bg.addCreature(ctx, slot, bgCreatureHonorTrigger, position) == nil {
		return
	}
	bg.setCreatureFaction(slot, [2]uint32{bgHonorTriggerFactionA, bgHonorTriggerFactionH}[team])
	if motion := bg.creature(slot); motion != nil {
		bg.server.castCreatureSpell(ctx, motion, spellID, motion.GUID)
	}
}

func (bg *battleground) setObjectFaction(slot int, faction uint32) {
	s, guid := bg.server, bg.objects[slot].guid
	s.objectsMu.Lock()
	object := s.gameObjectStateLocked(bg.mapID, bg.instanceID, guid)
	if object != nil {
		object.Faction = faction
	}
	s.objectsMu.Unlock()
	if object != nil {
		s.broadcastGameObjectValuesUpdateInInstance(bg.mapID, bg.instanceID, guid, map[int]uint32{gameObjectFaction: faction})
	}
}

func (bg *battleground) setObjectFlag(slot int, flag uint32, set bool) {
	bg.server.applyGameObjectFlag(bg.mapID, bg.instanceID, bg.objects[slot].guid, flag, set)
}

// objectSlot is Battleground::GetObjectType (Battleground.cpp:1650).
func (bg *battleground) objectSlot(guid uint64) int {
	for slot := range bg.objects {
		if guid != 0 && bg.objects[slot].guid == guid {
			return slot
		}
	}
	return -1
}

func (bg *battleground) setObjectParentRotation(slot int, rotation [4]float32) {
	s, guid := bg.server, bg.objects[slot].guid
	s.objectsMu.Lock()
	object := s.gameObjectStateLocked(bg.mapID, bg.instanceID, guid)
	if object != nil {
		object.ParentRotation = rotation
	}
	s.objectsMu.Unlock()
	if object == nil {
		return
	}
	fields := make(map[int]uint32, len(rotation))
	for i, value := range rotation {
		fields[gameObjectParentRotation+i] = math.Float32bits(value)
	}
	s.broadcastGameObjectValuesUpdateInInstance(bg.mapID, bg.instanceID, guid, fields)
}

// playerBehind is Unit::GetCharmerOrOwnerPlayerOrPlayerItself for a unit of the match.
func (bg *battleground) playerBehind(guid uint64) *session {
	if sess := bg.findPlayer(guid); sess != nil {
		return sess
	}
	return bg.server.charmerOrOwnerSession(bg.server.findCreatureMotion(bg.mapID, bg.instanceID, guid))
}

// battlegroundOn posts f with the match that runs on a map instance.
func (s *Server) battlegroundOn(mapID, instanceID uint32, f func(ctx context.Context, bg *battleground)) {
	bg := s.bgManager.battleground(instanceID)
	if bg == nil || bg.mapID != mapID {
		return
	}
	s.bgManager.post(func(ctx context.Context) {
		if s.bgManager.battleground(instanceID) == bg {
			f(ctx, bg)
		}
	})
}

// creatureTemplateVehicleID is CreatureTemplate::VehicleId.
func (s *Server) creatureTemplateVehicleID(ctx context.Context, entry uint32) (vehicleID uint32) {
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(VehicleId, 0) FROM creature_template WHERE entry = ?", entry).Scan(&vehicleID)
	}
	return vehicleID
}
