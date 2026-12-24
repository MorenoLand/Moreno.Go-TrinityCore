-- Isle of Conquest — Lua port of
-- src/server/scripts/Northrend/IsleOfConquest/isle_of_conquest.cpp.
-- spell_ioc_seaforium_blast_credit lives with the building damage
-- effect in Go.

-- C++ spell_ioc_parachute_ic_AuraScript::HandleTriggerSpell
-- (isle_of_conquest.cpp:189-203, aura 66656 SPELL_PARACHUTE,
-- BattlegroundIC.h:709): PreventDefaultAction; a player target
-- whose fallTime exceeds 2000ms and who is not on a transport
-- casts the parachute (66657 SPELL_PARACHUTE_IC) triggered on
-- itself. GetFallTime is the new player bridge (lua_player.go —
-- Player::m_movementInfo.fallTime, the client-reported ms since
-- the fall started, mirrored by the session's lastFallTime);
-- GetTransport is the new player bridge (lua_player.go —
-- Player::GetTransport, nil when not riding). Returns true, the
-- PreventDefaultAction twin, so the Go default trigger cast does
-- not also fire. Load()'s caster-is-player gate is unmodeled —
-- the aura only exists on players.
local SPELL_PARACHUTE = 66656
local SPELL_PARACHUTE_IC = 66657

local function parachuteTick(event, aura, target)
    if target:GetFallTime() > 2000 and target:GetTransport() == nil then
        target:CastSpell(target, SPELL_PARACHUTE_IC, true)
    end
    return true
end

RegisterAuraEvent(SPELL_PARACHUTE, 1, parachuteTick)

-- npc_four_car_garage (isle_of_conquest.cpp:36-79): boarding a siege vehicle credits its achievement.
local DRIVING_CREDITS = { [34775] = 68365, [34802] = 68363, [35273] = 68363, [35069] = 68364, [34776] = 68364, [34793] = 68362 }

local function garageBoarded(event, vehicle, passenger)
    local spell = DRIVING_CREDITS[vehicle:GetEntry()]
    if spell ~= nil and passenger ~= nil then
        vehicle:CastSpell(passenger, spell, true)
    end
end

RegisterVehicleEvent(5, garageBoarded)

-- npc_ioc_gunship_captain (isle_of_conquest.cpp:92-139): the captain at the hangar calls the team aboard and leaves.
local ACTION_GUNSHIP_READY = 1
local SPELL_SIMPLE_TELEPORT = 12980
local SPELL_TELEPORT_VISUAL_ONLY = 51347
local SAY_ONBOARD = 0

local function captainAction(event, creature, action)
    if action ~= ACTION_GUNSHIP_READY then
        return
    end
    creature:CastSpell(creature, SPELL_SIMPLE_TELEPORT)
    CreateLuaEvent(function()
        creature:Talk(SAY_ONBOARD)
        creature:CastSpell(creature, SPELL_TELEPORT_VISUAL_ONLY)
        CreateLuaEvent(function() creature:DespawnOrUnsummon(0) end, 1000)
    end, 3000)
end

RegisterCreatureEvent(34960, 38, captainAction)
RegisterCreatureEvent(35003, 38, captainAction)

-- spell_ioc_gunship_portal (isle_of_conquest.cpp:142-180): the player lands beside the trigger on the gunship.
local function gunshipPortalHit(event, spell, hitTarget, effectIndex)
    local caster = spell:GetCaster()
    if effectIndex == 0 and caster ~= nil and caster:GetObjectType() == "Player" and hitTarget ~= nil and hitTarget:GetObjectType() == "Creature" then
        caster:NearTeleport(hitTarget:GetX(), hitTarget:GetY(), hitTarget:GetZ(), hitTarget:GetO())
    end
end

RegisterSpellEvent(66630, 5, gunshipPortalHit)
RegisterSpellEvent(66637, 5, gunshipPortalHit)

-- spell_ioc_launch (isle_of_conquest.cpp:211-276): the glaive thrower hurls its passenger to the target 2.5 seconds later.
local SPELL_LAUNCH_NO_FALLING_DAMAGE = 66251

local function launchAfterHit(event, spell, hitTarget)
    local caster = spell:GetCaster()
    local x, y, z = spell:GetExplTargetDest()
    if caster == nil or caster:GetObjectType() ~= "Creature" or x == nil or hitTarget == nil or hitTarget:GetObjectType() ~= "Player" then
        return
    end
    local guid = hitTarget:GetGUID()
    CreateLuaEvent(function()
        local player = GetPlayerByGUID(guid)
        if player == nil or player:GetVehicle() == nil then
            return
        end
        player:AddAura(SPELL_LAUNCH_NO_FALLING_DAMAGE, player)
        local dx, dy = player:GetX() - x, player:GetY() - y
        local distance = math.sqrt(dx * dx + dy * dy)
        player:ExitVehicle()
        player:MoveJump(x, y, z, distance, 10.0)
    end, 2500)
end

RegisterSpellEvent(66218, 3, launchAfterHit)
