package world

import (
	"context"
	"fmt"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

// wgQueueMenuWindow is the time before a battle in which the queue officers accept players (zone_wintergrasp.cpp:300-315).
const wgQueueMenuWindow = 15 * time.Minute

// wgVehicleCreated is the vehicle arm of BattlefieldWG::OnCreatureCreate (BattlefieldWG.cpp:835-891).
func (s *Server) wgVehicleCreated(ctx context.Context, vehicle *creatureMotion) {
	if vehicle.Map != WGMapID {
		return
	}
	switch vehicle.Entry {
	case WGCreatureSiegeEngineAlliance, WGCreatureSiegeEngineHorde, WGCreatureCatapult, WGCreatureDemolisher:
	default:
		return
	}
	if zoneID, _ := s.zoneAndAreaID(vehicle.Map, vehicle.X, vehicle.Y, vehicle.Z, 0); zoneID != WGZoneID {
		return
	}
	creator := s.findSessionByGUID(vehicle.OwnerGUID)
	wg := s.getOrCreateWGState()
	wg.mu.Lock()
	if !wg.IsActive {
		wg.mu.Unlock()
		return
	}
	accepted, flag := creator != nil && creator.player != nil, WGSpellAllianceFlag
	if accepted {
		team, count, limit := effectiveTeamFor(creator.player), &wg.VehiclesAlliance, wg.MaxVehiclesAlliance
		if team == WGTeamHorde {
			count, limit, flag = &wg.VehiclesHorde, wg.MaxVehiclesHorde, WGSpellHordeFlag
		}
		if accepted = *count < limit; accepted {
			*count++
			wg.Vehicles[vehicle.GUID] = team
			s.updateWGVehicleCount(wg)
		}
	}
	wg.mu.Unlock()
	if !accepted {
		s.despawnCreatureMotion(ctx, vehicle.Map, vehicle.InstanceID, vehicle.GUID)
		return
	}
	s.unitAddAuraToCreature(ctx, vehicle, vehicle.GUID, flag)
	s.castCreatureSpellTriggered(ctx, vehicle, WGSpellGrabPassenger, creator.playerGUID)
}

// updateWGVehicleCount is BattlefieldWG::UpdateVehicleCountWG (BattlefieldWG.cpp:1293-1299). Caller holds wg.mu.
func (s *Server) updateWGVehicleCount(wg *wgBattlegroundState) {
	s.updateWGWorldState(WGWorldStateVehicleH, wg.VehiclesHorde)
	s.updateWGWorldState(WGWorldStateMaxVehicleH, wg.MaxVehiclesHorde)
	s.updateWGWorldState(WGWorldStateVehicleA, wg.VehiclesAlliance)
	s.updateWGWorldState(WGWorldStateMaxVehicleA, wg.MaxVehiclesAlliance)
}

// conditionScriptPasses is ScriptMgr::OnConditionCheck for the Wintergrasp owner conditions (zone_wintergrasp.cpp:593-624).
func (s *Server) conditionScriptPasses(script string) bool {
	owner := WGTeamAlliance
	switch script {
	case "condition_is_wintergrasp_alliance":
	case "condition_is_wintergrasp_horde":
		owner = WGTeamHorde
	default:
		return true
	}
	wg := s.getOrCreateWGState()
	wg.mu.Lock()
	defer wg.mu.Unlock()
	return wg.Enabled && wg.DefenderTeam == owner
}

// tenacityHealingSpell is the EFFECT_2 value of a Tenacity aura (zone_wintergrasp.cpp:547-590).
func (s *Server) tenacityHealingSpell(spellID uint32) uint32 {
	if s == nil || s.Data == nil {
		return 0
	}
	spell, found, err := s.Data.Spell(spellID)
	if err != nil || !found {
		return 0
	}
	return uint32(max(spell.Effects[2].CalcValue(), 0))
}

// tenacityPeriodicTick is spell_wintergrasp_tenacity_refresh::Refresh on a player.
func (s *session) tenacityPeriodicTick(aura *activeAura) {
	if triggered := s.server.tenacityHealingSpell(aura.SpellID); triggered != 0 {
		amount := aura.Amounts[0]
		s.castSpellDirectWithBasePoints(context.Background(), triggered, s.playerGUID, []int32{amount, amount})
	}
	s.refreshPlayerAuraDuration(aura.SpellID)
}

// refreshCreatureAuraDuration is the creature form of refreshPlayerAuraDuration.
func (s *Server) refreshCreatureAuraDuration(key creatureAuraKey, spellID uint32) {
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	aura := s.activeCreatureAuras[key][spellID]
	if aura == nil || aura.Stopped {
		return
	}
	aura.RemainingMs, aura.DurationUpdatedAt = aura.DurationMs, time.Now()
	if aura.Timer != nil {
		aura.Timer.Stop()
		aura.Timer = nil
	}
	if aura.DurationMs > 0 && aura.DurationMs < 18000000 {
		aura.Timer = time.AfterFunc(time.Duration(aura.DurationMs)*time.Millisecond, func() { s.removeCreatureAuraWithMode(key, spellID, auraRemoveByExpire) })
	}
}

// addWintergraspLuaMethods bridges the battlefield calls of npc_wg_queue and npc_wg_spirit_guide (zone_wintergrasp.cpp:204-350).
func (s *session) addWintergraspLuaMethods(methods map[string]scripting.ObjectMethod) {
	methods["GetWGBattleTimer"] = func(context.Context, []any) ([]any, error) {
		wg := s.server.getOrCreateWGState()
		wg.mu.Lock()
		defer wg.mu.Unlock()
		return []any{wg.IsActive, uint32(wg.Timer / time.Second)}, nil
	}
	methods["SendWGQueueTimer"] = func(context.Context, []any) ([]any, error) {
		wg := s.server.getOrCreateWGState()
		wg.mu.Lock()
		timer := wg.Timer
		wg.mu.Unlock()
		s.sendWorldState(WGWorldStateClock2, uint32(time.Now().Unix())+uint32(timer/time.Second))
		return nil, nil
	}
	methods["GetTrinityString"] = func(ctx context.Context, args []any) ([]any, error) {
		entry, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		return []any{s.server.trinityString(ctx, entry)}, nil
	}
	methods["InviteToWG"] = func(context.Context, []any) ([]any, error) {
		wg, team := s.server.getOrCreateWGState(), effectiveTeamFor(s.player)
		wg.mu.Lock()
		defer wg.mu.Unlock()
		if wg.IsActive {
			s.server.inviteWGPlayerToWar(wg, s, team)
		} else if wg.Timer < wgQueueMenuWindow {
			s.server.inviteWGPlayerToQueue(wg, s, team)
		}
		return nil, nil
	}
	methods["GetWGGraveyards"] = func(ctx context.Context, _ []any) ([]any, error) {
		wg, team := s.server.getOrCreateWGState(), effectiveTeamFor(s.player)
		wg.mu.Lock()
		graves := wg.Graveyards
		wg.mu.Unlock()
		var owned []any
		for i, grave := range graves {
			if grave.TeamControl == team {
				owned = append(owned, uint32(i), s.server.trinityString(ctx, grave.GossipTextID))
			}
		}
		return owned, nil
	}
	methods["TeleportToWGGraveyard"] = func(_ context.Context, args []any) ([]any, error) {
		index, err := luaUint32Arg(args, 0)
		if err != nil {
			return nil, err
		}
		if index >= WGMaxGraveyards {
			return nil, fmt.Errorf("graveyard %d does not exist", index)
		}
		wg := s.server.getOrCreateWGState()
		wg.mu.Lock()
		grave := wg.Graveyards[index]
		wg.mu.Unlock()
		if grave.TeamControl != effectiveTeamFor(s.player) || s.server.Data == nil {
			return nil, nil
		}
		if loc, found, err := s.server.Data.WorldSafeLoc(grave.SafeLocID); err == nil && found {
			s.teleportTo(loc.MapID, loc.X, loc.Y, loc.Z, 0)
		}
		return nil, nil
	}
}
