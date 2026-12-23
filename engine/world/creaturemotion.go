package world

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type playerPos struct {
	Map        uint32
	InstanceID uint32
	X          float32
	Y          float32
	Z          float32
	GUID       uint64
	Race       uint8
	Class      uint8
	Level      uint8
	IsGM       bool
	// SeesHidden mirrors the SERVERSIDE_VISIBILITY_GM detect arm
	// (Object.cpp:1622): false for a GM after `.gm visible on`, even though
	// IsGM stays true — hidden creatures stay out of the motion set.
	SeesHidden      bool
	IsDead          bool
	FactionTemplate uint32
	Reputations     map[uint32]playerReputation
	Sess            *session
	// Radius overrides the sweep-center activation range when > 0:
	// far-visit centers (Map.cpp:820-855) visit at the far unit's
	// GetGridActivationRange (sight distance, or map range when
	// active), not the player's map range.
	Radius float64
}

type creatureMotionSpawnKey struct {
	MapID      uint32
	InstanceID uint32
	GUID       uint32
}

// pendingCreatureAssist is one queued AssistDelayEvent
// (Creature.h:523-536): C++ queues a fresh event per CallAssistance
// call, so a flag reset + re-call inside the delay window fires both
// events, each with its own victim and assistant list.
type pendingCreatureAssist struct {
	at         time.Time
	victim     uint64
	assistants []uint64
}

// creatureMotion tracks live server-side creature movement state, the role
// TrinityCore's MotionMaster fills: home position (for random wander around
// spawn), current position, waypoint path/point and the next move deadline.
type creatureMotion struct {
	GUID                   uint64
	Entry                  uint32
	EntryOverride          bool // scripted Creature::UpdateEntry latch (Creature.cpp:552): motion re-seated on a new template; grid sweep must not recreate/re-affirm from the DB row while set (evade respawn clears it)
	Map                    uint32
	InstanceID             uint32
	TransportGUID          uint64
	TransportX             float32 // seat-offset transport position stamped on vehicle board (VehicleJoinEvent, Vehicle.cpp:865-869); valid only while TransportGUID != 0
	TransportY             float32
	TransportZ             float32
	TransportO             float32 // seat orientation offset (VehicleSeatAddon.SeatOrientationOffset, Vehicle.cpp:860-864)
	TransportSeat          int8    // seat id on TransportGUID's kit (VehicleJoinEvent, Vehicle.cpp:865-869)
	VehicleGUID            uint64  // base GUID while seated on a vehicle (Vehicle::AddPassenger seat); 0 = not seated
	VehicleSeat            int8    // seat id on VehicleGUID's kit; valid only while VehicleGUID != 0
	VehicleAccessoryMinion bool    // UNIT_MASK_ACCESSORY twin (Vehicle.cpp:404): set only for minion accessories, whose fate is bound to the vehicle
	HomeX                  float32
	HomeY                  float32
	HomeZ                  float32
	HomeO                  float32 // home orientation (C++ m_homePosition.GetOrientation()): spawn orientation, SetHomePosition o, or the waypoint end-of-path arm's owner orientation; returned as GetHomePosition's 4th value
	SpawnX                 float32 // C++ m_respawnPosition (CreatureData position): the EVADE action's SetHomePosition target; Home drifts via waypoints/SetHomePosition, Spawn never moves
	SpawnY                 float32
	SpawnZ                 float32
	SpawnO                 float32
	SpawnKnown             bool // set at DB-spawn attach; summons/pets/totems carry no spawn record
	X                      float32
	Y                      float32
	Z                      float32
	Orientation            float32
	Speed                  float32 // yd/s walk speed used for wander
	RunSpeed               float32 // yd/s run speed used for pursuit
	// SwimSpeed is the yd/s swim speed banked by refreshCreatureRunSpeed:
	// the MOVE_SWIM fold of Unit::UpdateSpeed (Unit.cpp:8694-8700,
	// 8744-8772) — strongest MOD_INCREASE_SWIM_SPEED (58), the template
	// speed_run, the 191 normalization cap, the 33 slow, the 305 floor.
	// Zero means unbanked; the velocity legs fall back to the unfolded
	// BaseRunRate * 4.722222 until the first refresh runs.
	SwimSpeed float32
	// FlightSpeed is the yd/s flight speed banked by
	// refreshCreatureRunSpeedMotion: the MOVE_FLIGHT fold of
	// Unit::UpdateSpeed (Unit.cpp:8700-8726, 8744-8810) — the aura fold
	// plus the minion follow borrow. Zero means unbanked, as for
	// SwimSpeed; the first refresh banks it and broadcasts
	// SMSG_SPLINE_SET_FLIGHT_SPEED (Unit::SetSpeedRate, Unit.cpp:8876-8880).
	FlightSpeed float32
	// Back/turn/pitch banks (yd/s, turn/pitch rad/s): the remaining
	// m_speed_rate slots banked by refreshCreatureRunSpeedMotion so a
	// script-set or slow-aura change diffs and broadcasts the matching
	// SMSG_SPLINE_SET_* packet (Unit::SetSpeedRate, Unit.cpp:8837-8880).
	RunBackSpeed    float32
	SwimBackSpeed   float32
	FlightBackSpeed float32
	TurnRateSpeed   float32
	PitchRateSpeed  float32
	// SpeedBankKnown distinguishes a banked 0 (script rate 0 or a 100%
	// slow: GetSpeed reads 0, Unit.cpp:8823) from an unbanked slot
	// (seeded at motion creation / first refresh, LOW13).
	SpeedBankKnown [9]bool
	// BaseWalkRate banks creature_template speed_walk (normalized,
	// ObjectMgr.cpp:1109-1113) like BaseRunRate; 0 = unset, read as 1.
	BaseWalkRate float32
	// BaseRunRate banks the creature_template speed_run rate feeding
	// refreshCreatureRunSpeed (the Unit::UpdateSpeed twin): the aura fold
	// multiplies this DB rate, so it must survive aura changes. Walk has
	// no bank — C++ UpdateSpeed returns early for MOVE_WALK, so the walk
	// speed never changes.
	BaseRunRate float32
	MoveType    uint32 // 1 random, 2 waypoint; 0 = IDLE_MOTION_TYPE (MovementDefines.h:28-30)
	Wander      float64
	// WanderSteps is the remaining _wanderSteps of RandomMovementGenerator
	// (RandomMovementGenerator.cpp:DoInitialize): the creature walks
	// urand(2,10) splines, then pauses urand(4,10) seconds after the last one.
	WanderSteps int

	Faction               uint32
	FactionKnown          bool   // set by the event-surface SetFaction bridge; gates the sweep re-affirm so a scripted faction survives until respawn (NPCFlagsKnown precedent)
	PhaseMask             uint32 // WorldObject::GetPhaseMask live value (Object.h:323): the spawn c.phaseMask row for DB creatures (updateActiveCreatures sweep), the summoner phase for temp summons and pets; 0 = unset, read as PHASEMASK_NORMAL (1) by the totem phase helper
	PhaseMaskKnown        bool   // set by the SetPhaseMask bridge / GM phase writes; gates the sweep re-affirm so a scripted phase survives until respawn (FactionKnown precedent)
	Level                 uint32
	LevelKnown            bool // set by an explicit level override (wp show on mimic, SetLevel in C++ is a live slot the sweep must not re-affirm from the template); mirrors the ReactStateKnown pattern below
	UnitFlags             uint32
	UnitFlagsKnown        bool // set by the event-surface SetFlag/RemoveFlag(59) bridges; gates the sweep re-affirm so scripted UNIT_FIELD_FLAGS survive until respawn (NPCFlagsKnown precedent)
	petCombatFlagSent     bool // last derived UNIT_FLAG_PET_IN_COMBAT value the tick reconciler (updatePetCombatFlags) pushed for this creature
	DynamicFlags          uint32
	TemplateDynamicFlags  uint32 // creature_template.dynamicflags, banked at sweep/UpdateEntry for the Creature::AtDisengage reset (Creature.cpp:3460-3461)
	Engaged               bool   // CreatureAI::_isEngaged (CreatureAI.h:105): set by creatureAtEngage on a fresh engage, cleared by creatureAtDisengage; survives CombatStop/ClearInCombat like C++ (only EngagementOver clears it)
	DynamicFlagsKnown     bool   // set by the SetFlag/RemoveFlag(79) bridges and the indexed SetUInt32Value(79) twin; gates the sweep re-affirm so scripted UNIT_DYNAMIC_FLAGS survive until respawn (FactionKnown precedent)
	FlagsExtra            uint32
	DualWieldOverride     bool // Creature::SetCanDualWield live slot (Creature.cpp:1785-1789, Unit::m_canDualWield); valid only while DualWieldOverrideSet — unset reads the template flags_extra USE_OFFHAND_ATTACK bit InitEntry/UpdateEntry seat it from (Creature.cpp:539/585)
	DualWieldOverrideSet  bool
	ControlledByPlayer    bool   // Unit::m_ControlledByPlayer (Unit.h:1168/1716) WITHOUT the UNIT_FLAG_PLAYER_CONTROLLED flag: TempSummon::InitStats (TemporarySummon.cpp:190-198) sets it for a trigger (flags_extra 0x80) temp summon with a first template spell (m_spells[0]) summoned by a player; charm (Unit.cpp:6219-6224) and SetMinion (Unit.cpp:6056-6057) set the flag alongside it, so they need no separate bit. Read only by the crush gate (RollMeleeOutcomeAgainst, Unit.cpp:2312)
	TypeFlags             uint32 // creature_template.type_flags (CreatureData.h:180); the BOSS_MOB bit (0x4, SharedDefines.h:2731) feeds Creature::isWorldBoss (Creature.cpp:2353) gates
	Rank                  uint32 // creature_template.rank (SharedDefines.h CreatureEliteType: 0 NORMAL, 4 RARE); feeds Creature::isElite (Creature.cpp:2344-2350), banked at spawn via loadCreatureStats
	UnitClass             uint32 // creature_template.unit_class: Creature::InitEntry SetClass (Creature.cpp:494); backs Lua Unit::GetClassMask; motions built without stats (pets, totems) read 0
	NPCFlags              uint32 // UNIT_NPC_FLAGS live value: Lua CreatureMethods::GetNPCFlags/SetNPCFlags (SetUInt32Value twin), init from template npcflag at spawn
	NPCFlagsKnown         bool   // set by the event-surface SetNPCFlags/SetFlag(82)/RemoveFlag(82) bridges; gates the motion->spawn overlay so untouched creatures keep the DB/game-event value
	DisableReputationGain bool   // Creature::DisableReputationGain (Creature.h:320-321, default false); Lua IsReputationGainDisabled/SetDisableReputationGain
	CanFly                bool
	MoveGround            uint32  // creature_template_movement.Ground via loadCreatureStats; 0=None, 1=Run, 2=Hover (CreatureData.h)
	MoveSwim              bool    // creature_template_movement.Swim via loadCreatureStats
	MoveChase             uint32  // creature_template_movement.Chase via loadCreatureStats; 0=Run, 1=CanWalk, 2=AlwaysWalk (CreatureData.h:96-100)
	MoveRandom            uint32  // creature_template_movement.Random via loadCreatureStats; 0=Walk, 1=CanRun, 2=AlwaysRun (CreatureData.h:103-108)
	MoveFlight            uint32  // creature_template_movement.Flight via loadCreatureStats; 0=None, 1=DisableGravity, 2=CanFly (CreatureData.h:87-94); feeds the per-tick UpdateMovementFlags fly leg
	MoveRooted            bool    // creature_template_movement.Rooted via loadCreatureStats (CreatureData.h:129 IsRooted, ObjectMgr.cpp:465 field 47); C++ default false; the animation-tier fold guard (Creature.cpp:3030/:3110 !GetMovementTemplate().IsRooted())
	HoverHeight           float32 // creature_template.HoverHeight via loadCreatureStats (C++ default 1.0); feeds the UpdateMovementFlags isInAir hover tolerance
	MechanicImmuneMask    uint32  // creature_template.MechanicImmuneMask via loadCreatureStats; bit (i-1) is mechanic immunity (Creature.cpp:2279-2313); feeds the 191 normalization cap in creatureRunSpeedRate (Unit.cpp:8755-8772)
	MoveKnown             bool    // set at the stats-backed creation sites; pets/totems built without stats read the C++ defaults instead
	ReactState            uint8
	ReactStateKnown       bool
	EmoteState            uint32 // UNIT_NPC_EMOTESTATE live value: Lua CreatureMethods::EmoteState (SetUInt32Value twin), init from template emote at spawn
	EmoteStateKnown       bool
	StandState            uint8 // UNIT_FIELD_BYTES_1 byte 0 live value: Lua CreatureMethods::SetStandState (Creature::SetStandState twin), init from template bytes1 at spawn
	StandStateKnown       bool
	bytes1Cache           uint32 // UNIT_FIELD_BYTES_1 template value (creature_addon/template_addon COALESCE), seeded lazily by standCreatureMotionUp; byte 0 is stale once StandStateKnown
	bytes1CacheKnown      bool
	SheathState           uint8 // UNIT_FIELD_BYTES_2 byte 0 live value: Lua CreatureMethods::SetSheath (Unit::SetSheath twin, Unit.h:903), init from template bytes2 at spawn
	SheathStateKnown      bool
	PVPFlags              uint8 // UNIT_FIELD_BYTES_2 byte 1 script override: Lua UnitMethods::SetSanctuary (SetByteFlag twin, UnitMethods.h:1898); folded over the template byte only while PVPFlagsKnown, so untouched creatures keep the DB value; only the sanctuary bit (0x08) is script-writable, the PvP/FFA bits are never set by scripts (the engine PvP/FFA fan-outs set them)
	PVPFlagsKnown         bool
	ShapeshiftForm        uint8  // UNIT_FIELD_BYTES_2 byte 3 live value: Unit::SetShapeshiftForm (Unit.cpp:9159-9162), written by the MOD_SHAPESHIFT aura apply/remove legs (applyCreatureShapeshiftAura / syncCreatureShapeshiftForm, shapeshift.go); addon bytes2 byte 3 is forced 0 at load (Creature.cpp:2668), so only a live aura sets it
	ShapeshiftFormKnown   bool   // latched once a shapeshift aura set/cleared the form, so the spawn overlay forces bytes2 into the update mask even after shifting back to FORM_NONE
	DisplayID             uint32 // UNIT_FIELD_DISPLAYID live value: Lua CreatureMethods::SetDisplayId (Unit::SetDisplayId twin, Unit.cpp:10601), init from template model at spawn
	DisplayGender         uint8  // UNIT_FIELD_BYTES_0 gender byte from SetDisplayId model info (Unit.cpp:10605-10606)
	DisplayGenderKnown    bool
	BoundingRadius        float32 // live UNIT_FIELD_BOUNDINGRADIUS from the SetDisplayId fold
	DisplayIDKnown        bool    // set by the event-surface SetDisplayId bridge; gates the motion->spawn overlay so untouched creatures keep the DB/game-event value
	NativeDisplayID       uint32  // UNIT_FIELD_NATIVEDISPLAYID live value: Lua UnitMethods::GetNativeDisplayId/SetNativeDisplayId (Unit.h:1474/1476), init from template model at spawn; DeMorph restores DisplayID to this value
	Mount                 uint32  // UNIT_FIELD_MOUNTDISPLAYID live value: Lua CreatureMethods::Mount/Dismount (Unit::Mount/Unit::Dismount twin), init from template mount at spawn
	MountKnown            bool
	ScriptRunRate         float32 // m_speed_rate[MOVE_RUN] script override: Lua CreatureMethods::SetSpeedRate (Unit::SetSpeedRate twin, Unit.cpp:8821), replaces the aura fold while known; rate is a multiplier on base move speed
	ScriptRunRateKnown    bool
	ScriptFlightRate      float32 // m_speed_rate[MOVE_FLIGHT] script override: Lua CreatureMethods::SetSpeedRate (Unit::SetSpeedRate twin, Unit.cpp:8821), multiplies the base flight speed while known; rate is a multiplier on base flight speed (7.0 yd/s)
	ScriptFlightRateKnown bool
	// ScriptSpeedRates/Known are the m_speed_rate script slots for the
	// remaining move types (walk/run-back/swim/swim-back/turn/
	// flight-back/pitch; Eluna SetSpeedRate accepts all 9). RUN and
	// FLIGHT keep their dedicated fields above; setCreatureSpeedRate
	// is the single writer and keeps both views in sync.
	ScriptSpeedRates      [9]float32
	ScriptSpeedRateKnown  [9]bool
	ScriptHidden          bool    // m_serverSideVisibility SERVERSIDE_VISIBILITY_GM arm script override: Lua CreatureMethods::SetVisible (Unit::SetVisible twin, Unit.cpp:8656); true = visible to GM seers only (SEC_GAMEMASTER), false = normal visibility (SEC_PLAYER); honored by the nearby-creature update filter, so script hide/unhide arms port with real effect
	FarVisible            bool    // m_isFarVisible script override: Lua CreatureMethods::SetFarVisible (WorldObject::SetFarVisible twin, Object.cpp:1049-1055); true = visible out to MAX_VISIBILITY_DISTANCE (Object.cpp:1521, GetVisibilityRange arm) instead of the map default; honored by the nearby-creature update filter, so script far-visible arms port with real effect
	SightDistance         float32 // Creature::m_SightDistance overwrite (GetSightRange creature leg, Object.cpp:1560): SmartAI SMART_ACTION_SET_SIGHT_DIST (121) sets it; ArcherAI/TurretAI ctors set it to spell[0] max range (CombatAI.cpp:196,242), read live in creatureSightRangeFor instead of stored; unset reads the MonsterSight config (Creature.cpp:271)
	SightDistanceSet      bool
	VisibilityDistType    uint8   // creature_addon / creature_template_addon visibilityDistanceType (Creature.cpp:2675-2676, Object.cpp:1063): the DB visibility override, 0 = Normal (no override); the GetVisibilityRange arm (Object.cpp:1534-1542) reads it ahead of FarVisible, so the spell-focus search and any motion-anchored range check use it; re-affirmed from the DB row on every motion sweep, like Faction (no Lua bridge mutates it)
	ScriptScale           float32 // OBJECT_FIELD_SCALE_X script override: Lua CreatureMethods::SetScale (Creature::SetObjectScale twin, Creature.cpp:3199), replaces the template base in the scale twin while known
	ScriptScaleKnown      bool
	ScriptRooted          bool                // UNIT_STATE_ROOT script override: Lua CreatureMethods::SetRooted (Unit::SetControlled twin, Unit.h:256 UNIT_STATE_NOT_MOVE leg); honored by the chase-pause and waypoint-launch gates, so feign-death / phase-change root arms (stalagg, feugen, thekal, kologarn) port with real effect
	ScriptStunned         bool                // UNIT_STATE_STUNNED script override: Lua CreatureMethods::SetStunned (Unit::SetControlled twin, Unit.h:214; Unit::SetStunned, Unit.cpp:11582); honored by the same NOT_MOVE gates as ScriptRooted (chase-pause, waypoint-launch, knockback, MoveFall), so stun-control arms (volazj Reset) port with real effect; the swing also stops while stunned — AttackerStateUpdate's head gate (Unit.cpp:2133-2134) returns on UNIT_STATE_CANNOT_AUTOATTACK, which includes STUNNED (Unit.h:251/253), even though DoMeleeAttackIfReady itself gates CASTING only (UnitAI.cpp:61-63)
	RootTimes             uint32              // Unit::m_rootTimes (Unit.cpp:11582-11680): the root/unroot packet counter, incremented on apply only while already nonzero; creatures send no counter in their spline root packets, but the counter is per-unit state C++ maintains regardless
	ScriptUnitState       uint32              // Unit::m_state script half for the Eluna Has/Add/ClearUnitState trio (lua_unit_state.go): bits AddUnitState wrote for states with no live leg; read by HasUnitState, never by engine gates
	NoCombatMovement      bool                // inverted _isCombatMovementAllowed: Lua CreatureMethods::SetCombatMovement (ScriptedAI::SetCombatMovement twin, ScriptedCreature.h:233); when true the AttackStart chase leg never launches, so ranged-AI bosses (alythess, murmur, kologarn, ...) stand and cast instead of chasing the victim to melee; zero value = chase allowed (C++ default true)
	NoMeleeAttack         bool                // boss-class custom UpdateAIs that never call DoMeleeAttackIfReady (UnitAI.cpp:61-83): Lua CreatureMethods::SetMeleeAttack; when true the engine-driven combat-tick swing below is suppressed, so muru / the twins / gothik / novos / sara / voice-of-yogg / rimefang / krosh / flame-leviathan / kalecgos-kj cast-only like C++ (julianne excluded: she swings via boss_julianneAI::UpdateAI); zero value = swing allowed (ScriptedAI/BossAI/SmartAI/CombatAI default)
	DamageMainhandPct     float64             // m_auraPctModifiersGroup[UNIT_MOD_DAMAGE_MAINHAND][TOTAL_PCT] live value (Unit.cpp:9237 ApplyStatPctModifier): Lua CreatureMethods::ApplyDamagePctModifier multiplies it by (1+pct/100); the engine-driven swing below scales the rolled weapon-damage base by it ahead of the flat/pct aura folds. Zero value = unset (the C++ group starts at 1.0); spell damage is untouched (the C++ mod covers weapon damage only)
	RegenHealthDisabled   bool                // inverted Creature::_regenerateHealthLock (Creature.h:520): Lua CreatureMethods::SetRegenerateHealth; zero value = regen enabled (the C++ default), honored by the regen tick
	GravityDisabled       bool                // MOVEMENTFLAG_DISABLE_GRAVITY live value: Lua CreatureMethods::SetDisableGravity (Creature::SetDisableGravity twin, Creature.cpp:3027); zero value = gravity enabled (the C++ default), broadcast leg only
	Hovering              bool                // MOVEMENTFLAG_HOVER live value: Lua CreatureMethods::SetHover (Creature::SetHover twin, Creature.cpp:3105); zero value = not hovering (the C++ default), broadcast leg only
	Flying                bool                // MOVEMENTFLAG_CAN_FLY live value: Lua CreatureMethods::SetCanFly (Creature::SetCanFly twin, Creature.cpp:3060); zero value = cannot fly (the C++ default), broadcast leg only
	Swimming              bool                // MOVEMENTFLAG_SWIMMING live value: Lua CreatureMethods::SetSwim (Unit::SetSwim twin, Unit.cpp:13728) plus the per-tick auto-set (Creature::UpdateMovementFlags swim leg); zero value = not swimming (the C++ default). Drives the swim branch of creatureSplineVelocity and the START/STOP_SWIM broadcast
	MovementInfo          movementInfo        // m_movementInfo twin (MovementHandler.cpp:389, MiscHandler.cpp:1398): acked flags / time / wholesale packet when this creature is the mover (possessed creature, driven vehicle base), kept off any session store; read by the creature Teleport twin (Unit::SendTeleportPacket, Unit.cpp:13353)
	MovementInfoSet       bool                // a stored packet exists; written under the server motionMu at the ack sites
	FeatherFalling        bool                // MOVEMENTFLAG_FALLING_SLOW live value: .debug moveflags SetFeatherFall twin (Unit.cpp:13767); zero value = normal fall (the C++ default), broadcast leg only
	Falling               bool                // MOVEMENTFLAG_FALLING live value: set by launchCreatureFallSpline (MotionMaster::MoveFall twin, MotionMaster.cpp:938), cleared by the UpdateMovementFlags fold when !isInAir (Creature.cpp:2813-2814) and by the fly/gravity-disable enable transitions (Unit.cpp:13720/:13748); the flag leg survives a mid-air supersede/stop, unlike the ScriptMoveFalling spline marker — together they are Unit::IsFalling (Unit.cpp:13313-13316)
	FallingFar            bool                // MOVEMENTFLAG_FALLING_FAR live value (Unit.cpp:13314): the second flag leg of Unit::IsFalling, folded into creatureIsFalling. MoveFall launches set FALLING only; FALLING_FAR arrives via possessed/driven movement acks (setCreatureMovementInfo/setCreatureMovementFlags sync the latch).
	MoveFlagsRaw          uint32              // unhandled movement-flag bits stored by .debug moveflags (cs_debug.cpp:1251): the SetUnitMovementFlags word minus the handled set; folded into the moveflags display, never read by engine gates
	MoveFlagsExtra        uint32              // MovementFlags2 extra flags stored by .debug moveflags (SetExtraUnitMovementFlags twin); display only
	MoveRootBitCleared    bool                // .debug moveflags wholesale overwrite (cs_debug.cpp:1290-1291) dropped the ROOT bit while the controlled state stands; the fold suppresses its derived ROOT bit until a root apply re-sets it
	DebugAuraStateMask    uint32              // .debug setaurastate override bits (Unit::ModifyAuraState twin): ORed into creatureAuraStateMask except the health-derived bits, which Unit::Update re-derives every tick
	AuraStatePrevMask     uint32              // pet aura-state mask at the last updateAuraStateTransitions tick; transitions fire the ModifyAuraState legs (Unit.cpp:5880)
	AuraStatePrevKnown    bool                // AuraStatePrevMask seeded (first tick after spawn fires no legs; spawn passive casts already ran)
	WaterWalking          bool                // MOVEMENTFLAG_WATERWALKING live value: Lua UnitMethods::SetWaterWalk (Unit::SetWaterWalking twin, Unit.cpp:13755); zero value = not water-walking (the C++ default), broadcast leg only
	CombatPulseDelaySecs  uint32              // Creature::m_combatPulseDelay (Creature.h:270): Lua CreatureMethods::SetCombatPulseDelay; zero = pulse disabled (the C++ default), delay in seconds
	CombatPulseTimer      time.Duration       // Creature::m_combatPulseTime remaining (ms); the C++ setter writes the raw secs value into this ms timer, so the first pulse fires on the next tick
	ScriptSpellImmune     map[uint64][]uint32 // m_spellImmune script rows: Lua CreatureMethods::ApplySpellImmune (Unit::ApplySpellImmune twin, Unit.cpp:8268); key (op<<32|type), value = granting spell ids (removal keys only, never consulted by the immunity evals); no client broadcast — immunity is server-side logic
	ScriptData            map[uint32]uint32   // CreatureAI::SetData store: Lua creature SetData/GetData (lua_creature_events.go); per-type slots, absent = 0; motion lifetime matches the C++ AI object lifetime (a respawned creature gets a fresh AI)
	ScriptTargetGUID      uint64              // UNIT_FIELD_TARGET script override: Lua CreatureMethods::SetTarget (Creature::SetTarget twin, Creature.cpp:3221) — the visual target GUID above the head; distinct from TargetGUID (the threat-manager combat victim)
	ScriptTargetKnown     bool                // set when Lua overrides the visual target via SetTarget
	MeleeAttackSuppressed bool                // !UNIT_STATE_MELEE_ATTACKING for TargetGUID (Unit::Attack meleeAttack=false, Unit.cpp:5686-5723); inverted so engine engages swing by default
	BaseScale             float32             // creature_template.scale: template base for the scale twin and GetScale, init at motion creation (loadCreatureStats)
	// CreatureType mirrors creature_template.type (8 = critter,
	// CritterAI::Permissible, PassiveAI.cpp:95-100).
	CreatureType uint32
	// AIName mirrors creature_template.AIName (TurretAI, CombatAI.cpp:231-265).
	AIName string
	// smart is the per-creature SmartAI runtime state (smart_ai.go); nil
	// unless AIName is SmartAI and the entry has smart_scripts rows.
	smart *smartScriptState
	// BaseIsGameObject marks a synthetic motion built for a gameobject
	// SmartAI (smartStateForGO): the base object is a GO, so SELF
	// targets resolve as gameobjects and GO-base-only legs (TALK's
	// me-as-talker, CAST from me) stay out, matching C++ where me is
	// null and go is the base (SmartScript.cpp:255-260).
	BaseIsGameObject bool
	// BaseIsAreaTrigger marks a synthetic motion built for an
	// areatrigger SmartTrigger script (smartFireAreaTrigger): the base
	// object is the triggering player
	// (SmartScript::GetBaseObjectOrPlayerTrigger, SmartScript.cpp:
	// 3636-3643), so SELF targets resolve as the player and
	// null-me legs (TALK's me-as-talker, CAST from me, SET_DATA's
	// me invoker, the creature-summoner faction/level copy) stay
	// out, matching C++ where me and go are both null for an
	// areatrigger script (SmartScript.cpp:3836-3864).
	BaseIsAreaTrigger bool
	// VehicleCondKnown / VehicleHasConditions cache VehicleAI::LoadConditions
	// (CombatAI.cpp:308-311: HasConditionsForNotGroupedEntry for
	// CONDITION_SOURCE_TYPE_CREATURE_TEMPLATE_VEHICLE, entry): resolved once
	// on the first vehicle step, since conditions only change on reload.
	VehicleCondKnown     bool
	VehicleHasConditions bool
	// VehicleCondCheckAt is the next VehicleAI::CheckConditions fire time
	// (CombatAI.cpp:313-342, VEHICLE_CONDITION_CHECK_TIME 1000ms); zero
	// means the check runs on the next vehicle step.
	VehicleCondCheckAt time.Time
	// VehicleDismiss / VehicleDismissAt are VehicleAI::_dismiss and
	// _dismissTimer (CombatAI.cpp:295-306, VEHICLE_DISMISS_TIME 5000ms):
	// armed when the last passenger exits a conditioned vehicle, cleared
	// when a passenger boards again; on expiry the step despawns the
	// motion (DespawnOrUnsummon).
	VehicleDismiss   bool
	VehicleDismissAt time.Time
	// FleeingUntil is the CritterAI flee timer (TimedFleeingMovementGenerator,
	// CONFIG_CREATURE_FAMILY_FLEE_DELAY 7000ms, Unit.cpp:11712): while in the
	// future the critter is fleeing and the step tick skips combat/wander;
	// on expiry it evades home (CritterAI::OnMovementGeneratorFinalized,
	// PassiveAI.cpp:81-86). Zero when not fleeing.
	FleeingUntil time.Time
	// JumpUntil is the MoveJump spline window (MotionMaster::MoveJump,
	// MotionMaster.cpp:785-824): the GenericMovementGenerator holds
	// UNIT_STATE_JUMPING for the spline's duration, so while in the
	// future the creature is jumping and the sight scans treat it as
	// SIGHTLESS (Unit.h:252/254). Zero when not jumping; set only by
	// launchCreatureJumpSpline, never refreshed by other spline launches.
	JumpUntil time.Time
	// ChargeUntil is the MoveCharge spline window (MotionMaster::
	// MoveCharge, MotionMaster.cpp:698-733): the PointMovementGenerator
	// holds UNIT_STATE_CHARGING for the spline's duration. Zero when
	// not charging; stamped from MoveEnds by the charge launches (the
	// spell prepath walk and the Lua MoveCharge bridge). The snap
	// fallbacks launch no spline and stamp nothing, like Go's model.
	ChargeUntil time.Time
	// Fleeing is the untimed FleeingMovementGenerator leg
	// (MotionMaster::MoveFleeing with time 0, MotionMaster.cpp:628-629):
	// the creature flees until the generator is removed (SetFeared(false))
	// instead of a timer expiry. The step tick skips combat/wander while
	// it is set, like a running FleeingUntil.
	Fleeing bool
	// FleeTargetGUID is the FleeingMovementGenerator::_fleeTargetGUID
	// (FleeingMovementGenerator.h, MotionMaster.cpp:618-633): the unit
	// the creature flees from. Re-resolved to its live position on every
	// re-path (GetPoint, FleeingMovementGenerator.cpp:191-228); 0 when
	// the flee was launched from a bare position, in which case re-paths
	// take GetPoint's target-gone random arm.
	FleeTargetGUID uint64
	// FleeNextAt is the FleeingMovementGenerator::_timer
	// (FleeingMovementGenerator.cpp:180, 250): the next re-path fire
	// time — traveltime + urand(800, 1500) after each launched leg,
	// 200ms after a failed LOS check, now on a NOT_MOVE launch refusal
	// (retry on the next tick). Zero when no flee leg is armed.
	FleeNextAt time.Time
	// FleeSpeedUpdatePending is MOVEMENTGENERATOR_FLAG_SPEED_UPDATE_PENDING
	// (MovementGenerator.h:35, 0x004) for the flee generator:
	// UnitSpeedChanged sets it (FleeingMovementGenerator.h:43) and
	// DoUpdate re-paths immediately while the spline is still in flight
	// (:88). Set on any run/swim speed change while fleeing;
	// consumed by repathCreatureFleeIfDue; cleared when a flee starts
	// or ends. No UNIT_STATE_SPEED_UPDATE_PENDING exists (the state
	// lives only as a movement-generator flag).
	FleeSpeedUpdatePending bool
	// ConfusedSpeedUpdatePending is MOVEMENTGENERATOR_FLAG_SPEED_UPDATE_PENDING
	// (MovementGenerator.h:35, 0x004) for the confused generator:
	// UnitSpeedChanged sets it (ConfusedMovementGenerator.h:40) and
	// DoUpdate re-paths immediately while the hop is still in flight
	// (:86-87). Set on a run/swim speed change while a confused hop
	// is in flight; consumed by repathCreatureSpeedPendingIfDue.
	ConfusedSpeedUpdatePending bool
	// RandomSpeedUpdatePending is MOVEMENTGENERATOR_FLAG_SPEED_UPDATE_PENDING
	// (MovementGenerator.h:35, 0x004) for the random generator:
	// UnitSpeedChanged sets it (RandomMovementGenerator.h:44) and
	// DoUpdate re-paths immediately while the wander leg is still in
	// flight (:215-216). Set on a run/swim speed change while a
	// wander leg is in flight; consumed by
	// repathCreatureSpeedPendingIfDue on a successful launch only
	// (SetRandomLocation clears TRANSITORY on success,
	// RandomMovementGenerator.cpp:152).
	RandomSpeedUpdatePending bool
	// WaypointSpeedUpdatePending is MOVEMENTGENERATOR_FLAG_SPEED_UPDATE_PENDING
	// (MovementGenerator.h:35, 0x004) for the waypoint generator:
	// UnitSpeedChanged sets it (WaypointMovementGenerator.h:42) and
	// DoUpdate relaunches the current node while the leg is still in
	// flight (:177-178). Set on a run/swim speed change while a
	// patrol leg is in flight; consumed by
	// repathCreatureSpeedPendingIfDue (the spline half is the
	// refresh rescale, the formation signal re-issues).
	WaypointSpeedUpdatePending bool
	// PointSpeedUpdatePending is MOVEMENTGENERATOR_FLAG_SPEED_UPDATE_PENDING
	// (MovementGenerator.h:35, 0x004) for the point generator:
	// UnitSpeedChanged sets it (PointMovementGenerator.h:40) and
	// DoUpdate re-launches the stored destination while the spline
	// is still in flight (:112-114). Set on a run/swim speed change
	// while a point spline is in flight; consumed by
	// repathCreatureSpeedPendingIfDue (the spline half is the
	// refresh rescale, the formation signal re-issues).
	PointSpeedUpdatePending bool
	// ScriptMoveType is the MovementGeneratorType (MovementDefines.h)
	// stamped by a script Move* launch: POINT 8, RANDOM 1, HOME 6,
	// CONFUSED 4, FOLLOW 14, EFFECT 16. GetMovementType reads it only while the spline is in
	// flight (Moving and now before MoveEnds); the prologue landing gate
	// reads it once more at MoveEnds to dispatch the MovementInform /
	// ReachHome arrival, then consumes the stamp.
	ScriptMoveType uint32
	// ScriptMovePointID is the MovePoint/MoveJump id stamped by a script
	// launch, the MovementInform id arg (PointMovementGenerator.cpp:163
	// passes _movementId). ScriptMoveDestX/Y/Z are the launch
	// destination: the landing gate fires the inform only when the
	// creature still sits on the stamped destination, so a spline
	// superseded mid-flight (evade, fear, a fresh Lua Move*) never
	// informs for a point it never reached.
	ScriptMovePointID uint32
	ScriptMoveDestX   float32
	ScriptMoveDestY   float32
	ScriptMoveDestZ   float32
	// ScriptMoveAnimTier is the MoveSpline animation tier stamped by a
	// script Move* launch (MoveSplineFlag::Animation, MoveSplineInit
	// SetAnimation): animTierGround/animTierHover/animTierFly, or
	// animTierNone when the spline carries no animation leg. Unit::
	// UpdateSplineMovement (Unit.cpp:526-533) applies it at arrival via
	// SetAnimationTier when the spline HasAnimation; a cyclic spline
	// never finalizes, so a chain link landing never applies it (the
	// landing gate skips chain splines). Stamped at launch, consumed
	// (cleared) at landing.
	ScriptMoveAnimTier int
	// ScriptMoveFinalOrient is PointMovementGenerator::_finalOrient
	// (PointMovementGenerator.cpp:33, :71-72): the landing-facing
	// applied at spline end (MoveSpline.cpp:46-50 final angle), never
	// at launch. No in-tree caller feeds it yet (Lua MoveTo and
	// SmartAI MovePoint carry no orientation arg) — the plumbing only.
	ScriptMoveFinalOrient      float32
	ScriptMoveFinalOrientKnown bool
	// ScriptMoveExplicitSpeed is the banked PointMovementGenerator::_speed
	// (PointMovementGenerator.h:53): the explicit per-leg velocity of a
	// MoveCharge or spline-chain link, capped like the launch speed; 0
	// means the leg inherits GetSpeed. C++ re-applies _speed on every
	// UnitSpeedChanged relaunch (PointMovementGenerator.cpp:120-121), so
	// a leg carrying one must not take the refresh rescale (see
	// refreshCreatureRunSpeedMotion). A Home leg banks its launch speed
	// here too, for the opposite C++ reason: Home has no
	// UnitSpeedChanged override (base no-op, MovementGenerator.h:64)
	// and never re-launches (HomeMovementGenerator.cpp:115-122), so its
	// spline keeps the launch velocity through a speed change. Stamped
	// by the shared launchers alongside ScriptMoveType, cleared by
	// every bypass launch and on landing.
	ScriptMoveExplicitSpeed float32
	// PendingScriptMove is the Point/Home script launch deferred by the
	// NOT_MOVE/casting gate in launchCreatureScriptSplineSpeed
	// (PointMovementGenerator::DoInitialize, PointMovementGenerator.cpp
	// :57-61; HomeMovementGenerator::SetTargetLocation,
	// HomeMovementGenerator.cpp:54-57): the launch recorded its full
	// arguments here instead of starting a spline, and the step tick
	// retries/finalizes it (retryPendingScriptMove). A Point record
	// re-launches once the state clears (PointMovementGenerator::DoUpdate
	// :112-129 re-launches an INTERRUPTED generator when the spline is
	// finalized); a Home record finalizes on the next tick instead of
	// re-launching (HomeMovementGenerator::DoUpdate :115-122 returns
	// false on INTERRUPTED, so DoFinalize fires JustReachedHome with the
	// creature in place). The stored speed is the pre-cap velocity the
	// launch resolved — MoveCharge's explicit speed survives the deferral,
	// while a wrapper launch's speed may go stale if a speed aura lands
	// mid-deferral (re-capped, not re-resolved, at retry). A fresh
	// script launch supersedes the record (MotionMaster takes a new
	// generator); evade and death clear it (MotionMaster::Clear /
	// generator finalize). Effect, Random, and SplineChain launches
	// never record: GenericMovementGenerator::Initialize launches
	// unconditionally, and Random's own gate lives in its wander leg.
	PendingScriptMove                 bool
	PendingScriptMoveType             uint32
	PendingScriptMovePointID          uint32
	PendingScriptMoveDestX            float32
	PendingScriptMoveDestY            float32
	PendingScriptMoveDestZ            float32
	PendingScriptMoveWalk             bool
	PendingScriptMoveSpeed            float32
	PendingScriptMoveExplicitSpeed    float32
	PendingScriptMoveAllowDead        bool
	PendingScriptMoveFinalOrient      float32
	PendingScriptMoveFinalOrientKnown bool
	// ScriptFollowInformed latches the once-per-follow MovementInform
	// (FOLLOW_MOTION_TYPE): FollowMovementGenerator clears its
	// INFORM_ENABLED flag after the first in-range inform
	// (FollowMovementGenerator.cpp:98-104), so the standing branch
	// fires once per MoveFollow assignment.
	ScriptFollowInformed bool
	// SplineChain is the live SplineChainMovementGenerator run
	// (spline_chain.go): the DB chain being walked, its next
	// link/point, and the msUntilNext wait between links. A fresh
	// non-chain script spline clears it (the generator is removed
	// when the MotionMaster takes a new one), so a superseded chain
	// never informs; nil when no chain is running.
	SplineChain *splineChainRun
	// SplineChainResume is the stored SplineChainResumeInfo
	// (spline_chain.go): the AI-side capture GetSplineChainResumeInfo
	// writes (npc_arthas.cpp, culling_of_stratholme.cpp) and
	// ResumeSplineChain consumes, cleared on resume. It is NOT
	// motion-master state: MotionMaster::Clear() removes the
	// generator but leaves the AI's info alone, so a fresh launch,
	// evade, or death never wipes it — only a re-capture (which
	// clears when no chain is active) or a resume does.
	SplineChainResume *splineChainResumeInfo
	// ScriptChaseTargetGUID/Dist/Angle are the MotionMaster::MoveChase
	// (MotionMaster.cpp:594-602) ACTIVE-slot ChaseMovementGenerator:
	// ChaseRange(dist) stop distance and ChaseAngle(angle, pi/4
	// tolerance). The slot is state, not a launch: ChaseMovementGenerator
	// pauses while HasLostTarget (owner victim != target), so the tick's
	// combat pursuit only honors it when the chase target IS the victim;
	// a chase to any other unit (or out of combat) moves nothing, but
	// GetMovementType still reports CHASE — the generator type survives
	// the pause in C++. MoveFollow clears it (same ACTIVE slot).
	ScriptChaseTargetGUID uint64
	ScriptChaseDist       float32
	ScriptChaseAngle      float32
	// ScriptFollowTargetGUID/Dist/Angle are the MotionMaster::MoveFollow
	// (MotionMaster.cpp:584-592) ACTIVE-slot FollowMovementGenerator:
	// the step tick repaths to the target's near point (range + both
	// combat reaches, ChaseAngle pi/4 tolerance) while the owner sits
	// outside range + FOLLOW_RANGE_TOLERANCE (1.0). MoveChase clears it.
	ScriptFollowTargetGUID uint64
	ScriptFollowDist       float32
	ScriptFollowAngle      float32
	// FollowLastTX/TY/TZ + FollowLastTargetKnown are the
	// FollowMovementGenerator::_lastTargetPosition
	// (FollowMovementGenerator.h:58, .cpp:115): the re-path block runs
	// only when the target moved at all (exact-equality test, no
	// distance threshold), so a stationary target leaves the in-flight
	// spline untouched. Reset on every MoveFollow assignment
	// (DoInitialize, :63), on the once-per-follow in-range inform
	// (:101), and on the NOT_MOVE/casting reset (:88, the
	// scriptMoveBlockedByState early return in stepScriptFollow).
	// A speed change resets it too (UnitSpeedChanged, .h:46).
	FollowLastTX, FollowLastTY, FollowLastTZ float32
	FollowLastTargetKnown                    bool
	// Confused is the ConfusedMovementGenerator leg
	// (MotionMaster::MoveConfused, Unit::SetConfused): while set, the
	// step tick launches short walk hops until SetConfused(false)
	// clears it; a live confuse aura blocks the clear per
	// Unit::SetControlled (Unit.cpp:11502-11540).
	Confused bool
	// ConfusedX/Y/Z is the ConfusedMovementGenerator::_x/_y/_z origin
	// snapshot (ConfusedMovementGenerator.cpp:56): every hop picks
	// its destination around the position where the generator
	// started, not the creature's live position. Banked at each
	// generator start (setCreatureConfused apply, MoveConfused);
	// ConfusedOriginKnown guards the zero value.
	ConfusedX           float32
	ConfusedY           float32
	ConfusedZ           float32
	ConfusedOriginKnown bool
	// WanderRefX/Y/Z is the RandomMovementGenerator::_reference
	// (RandomMovementGenerator.cpp:83): the wander centre snapshotted
	// at DoInitialize, which Home drifts away from on waypoint legs
	// (Home is rewritten to each launched node). Banked at motion
	// creation, the spawn position.
	WanderRefX float32
	WanderRefY float32
	WanderRefZ float32
	// CannotReachTarget / CannotReachSince are Creature::
	// m_cannotReachTarget + m_cannotReachTimer (Creature.h:468,
	// Creature.cpp:258, 3001-3010): SetCannotReachTarget sets the
	// flag and resets the timer on every change; Creature::Update
	// (Creature.cpp:924-930) evades with EVADE_REASON_NO_PATH once
	// the flag has held for CREATURE_NOPATH_EVADE_TIME (5s,
	// CreatureData.h:139), unless already evading or on a raid map.
	// The timer is a since-stamp: the tick compares elapsed time
	// instead of accumulating a per-update diff.
	CannotReachTarget bool
	CannotReachSince  time.Time
	AttackTime        uint32
	RangedAttackTime  uint32
	CombatReach       float32

	Armor       uint32
	Resistances [7]uint32
	MinDamage   float32
	MaxDamage   float32
	// MeleeDamageSchoolOverride is Creature::SetMeleeDamageSchool
	// (Creature.cpp:602 template seed, script overrides after): a
	// nonzero school mask replaces the template dmgschool mask in
	// creatureMeleeDamageSchoolMask. Zero reads the template.
	MeleeDamageSchoolOverride uint32

	Health    uint32
	MaxHealth uint32
	// DeathState is Unit::m_deathState (Unit.h:200-207): 0 ALIVE,
	// 1 JUST_DIED, 2 CORPSE, 3 DEAD, 4 JUST_RESPAWNED. Zero value is
	// ALIVE, the C++ spawn default; Lua CreatureMethods::SetDeathState
	// writes it through applyCreatureDeathState, which also runs the
	// JUST_DIED -> CORPSE and JUST_RESPAWNED -> ALIVE promotions
	// Creature::setDeathState performs (Creature.cpp:2057-2153), so a
	// stored JUST_DIED is never observable, matching C++.
	DeathState     uint8
	Mana           uint32
	MaxMana        uint32
	PowerType      uint32
	Powers         [7]uint32
	MaxPowers      [7]uint32
	Stats          [5]uint32
	PetID          uint32
	PetType        uint8
	PetNextLevelXP uint32

	// PetFreeTalentPointsOverride is the .modify talentpoints pet-leg
	// value (Pet::SetFreeTalentPoints, Pet.h:138): while
	// PetFreeTalentPointsOverrideSet, the pet's free talent points read
	// back as this value instead of the derived max-minus-used count,
	// mirroring the UNIT_FIELD_BYTES_1 pet-talents byte the GM overwrote.
	// The byte is recomputed in C++ (and the override dropped) when the
	// pet learns/unlearns a talent or its talents reset
	// (Pet::addSpell/removeSpell/resetTalents).
	PetFreeTalentPointsOverride    uint32
	PetFreeTalentPointsOverrideSet bool
	// KillCommandStacks is the pet-side half of the Kill Command (34026)
	// stack machinery: the 58914 dummy-aura stacks stamped at 34026 apply
	// (SpellAuraEffects.cpp:4367-4386) and consumed on the pet's attacks
	// (spell_hun_kill_command_pet::HandleProc, spell_hunter.cpp:677-690).
	// The hunter-side 34027 aura is unmodeled in Go.
	KillCommandStacks uint8
	// PetOwnerArmorBonus snapshots the 35% owner-armor leg folded into the
	// pet's armor (Guardian::UpdateArmor, StatSystem.cpp:1323-1324): the
	// offline-owner fallback when the live owner-armor resolution finds no
	// connected owner session. Refreshed at the pet stat-compute points
	// (summon, level-up, owner-stat change).
	PetOwnerArmorBonus float64
	UnitFlags2         uint32
	FocusRegenTimer    time.Duration
	PowerRegenTimer    time.Duration
	RegenTimer         time.Duration // Creature::m_regenTimer (Creature.cpp:263): 2s regen cadence; zero = unseeded, seeded lazily on first step
	LastManaUse        time.Time
	HappinessTimer     time.Duration
	Happiness          uint32
	Experience         uint32

	// ExpansionMaxLevel caches GetMaxLevelForExpansion(template expansion)
	// (SharedDefines.h:58: 0 -> 60, 1 -> 70, else 80); ExpansionMaxLevelEntry
	// is the entry it was resolved for, so an UpdateEntry re-seat re-resolves
	// instead of reusing a stale value. Unresolved reads 80, so the arm stays
	// inert without DB data (the sentry totem convention, totems.go).
	ExpansionMaxLevel      int32
	ExpansionMaxLevelEntry uint32

	TargetGUID uint64
	InCombat   bool
	// Active is WorldObject::isActiveObject (Object.h:501): m_isActive.
	// BossAI::_JustEngagedWith sets it (ScriptedCreature.cpp:541); cleared
	// on death (Creature::setDeathState JUST_DIED, Creature.cpp:2100) and
	// on home arrival (BossAI::_JustReachedHome, ScriptedCreature.cpp:524).
	// Active creatures keep their grids loaded and keep updating with no
	// players on the map (Map::Update visits m_activeNonPlayers' cells and
	// ProcessRelocationNotifies runs, Map.cpp:859-870/904), so their
	// creature-vs-creature sight-aggro scan still fires player-free.
	// Ordinary creatures never set it: their grids go idle without players.
	Active     bool
	LastAttack time.Time
	// LastOffhandAttack is the offhand twin of LastAttack for
	// CREATURE_FLAG_EXTRA_USE_OFFHAND_ATTACK creatures (Creature.cpp:539/
	// 585 SetCanDualWield; UnitAI.cpp:78-80 DoMeleeAttackIfReady fires the
	// offhand swing on its own timer). Seeded so the first offhand swing
	// lands 50% of the UNHASTED base attack time after engage (Unit::Attack,
	// Unit.cpp:5743-5744).
	LastOffhandAttack time.Time
	// swingState remembers the last swing interval so a haste change
	// mid-swing rescales the remaining time
	// (Unit::ApplyAttackTimePercentMod, Unit.cpp:10847-10864;
	// swingTimerState in melee_stats.go). Main and offhand carry
	// separate states: aura 9 scales BASE_ATTACK only
	// (SpellAuraEffects.cpp:3980), so the arms' intervals diverge.
	swingState        swingTimerState
	offhandSwingState swingTimerState
	// Boundary carries the instance LoadBossBoundaries polygons for this
	// boss (area_boundary.go; BossAI ctor SetBoundary,
	// ScriptedCreature.cpp:486-488). Empty for every other creature, so
	// the 2.5s room check stays inert — the C++ empty-boundary case.
	Boundary []areaBoundary
	// BoundaryCheckTime is Creature::m_boundaryCheckTime
	// (Creature.cpp:830-838): the countdown to the next CheckInRoom
	// while engaged; armed to 2.5s when a boundary is applied.
	BoundaryCheckTime time.Duration
	// AlreadyCallAssistance mirrors Creature::m_AlreadyCallAssistance
	// (Creature.cpp:2404): Unit::Attack (Unit.cpp:5737) fires
	// Creature::CallAssistance once per engagement; the flag resets on real
	// combat stop (Unit::AttackStop, Unit.cpp:5783 — bridged in
	// triggerCreatureEvade) and on death (onCreatureKilled).
	AlreadyCallAssistance bool
	// NoCallAssistance is the sticky half of Creature::SetNoCallAssistance
	// (Creature.h:246): a Lua Reset arm that sets the no-call latch must
	// survive the engine's combat-stop clear in triggerCreatureEvade,
	// because Go fires Lua event 23 ahead of that clear while C++ AI
	// Reset runs after CombatStop. The evade clear respects it; a plain
	// AttackStop still clears the per-engagement latch.
	NoCallAssistance bool
	// AlreadySearchedAssistance mirrors Creature::m_AlreadySearchedAssistance
	// (Creature.h:467): Lua CreatureMethods::HasSearchedAssistance /
	// SetNoSearchAssistance (Creature.h:247-248) writes it directly, so
	// true means the creature never searches for assistance and false
	// re-opens the search. Set by DoFleeToGetAssistance
	// (Creature.cpp:1047), cleared by setDeathState (Creature.cpp:2102)
	// and on respawn (a fresh C++ Creature starts false). Read by
	// MoveSplineInit::Launch (MoveSplineInit.cpp:118) as the 0.66
	// velocity multiplier, applied in creatureSplineVelocity.
	AlreadySearchedAssistance bool
	// RespawnDelaySec / RespawnDelayKnown mirror Creature::m_respawnDelay
	// (Creature.h:451) as written by Lua CreatureMethods::SetRespawnDelay
	// (Creature.h:263): the script override of the creature.spawntimesecs
	// value, consumed by scheduleCreatureRespawn /
	// scheduleInstanceCreatureRespawn at death. Valid only while Known;
	// cleared on respawn, when C++ re-inits the field from the DB row.
	RespawnDelaySec   uint32
	RespawnDelayKnown bool
	// AssistAt/AssistVictim/Assistants mirror the AssistDelayEvent queued by
	// Creature::CallAssistance (Creature.h:523-536, Creature.cpp:2402-2425):
	// after CONFIG_CREATURE_FAMILY_ASSISTANCE_DELAY the gathered assistants
	// re-check Creature::CanAssistTo and engage the victim. Fired from
	// stepCreatureMotion; cleared on evade and death.
	AssistAt          time.Time
	AssistVictim      uint64
	Assistants        []uint64
	AssistQueue       []pendingCreatureAssist
	SeekAssistPending bool // AssistanceMovementGenerator leg armed by creatureFleeToGetAssistance: the step tick fires the arrival arm when the seek spline lands
	// LastDamaged mirrors Creature::m_lastDamagedTime as stamped by the
	// evade arm of Unit::DealDamage (Unit.cpp:900-907): direct (melee,
	// ranged, spell-direct) hits with damage > 0 reset it to now +
	// MAX_AGGRO_RESET_TIME (10s, Unit.h:40); DoT ticks never stamp it.
	// Creature::CanCreatureAttack (Creature.cpp:2560-2603) skips the
	// home-distance check while it is fresh (or while the creature is
	// taunted) — except for world bosses (isWorldBoss, Creature.cpp:2353).
	LastDamaged time.Time
	// LastSanctuaryTime mirrors Unit::m_lastSanctuaryTime (Unit.h:1459),
	// stamped by Spell::EffectSanctuary (SpellEffects.cpp:3778): in-flight
	// (delayed) non-positive missiles launched at or before this time
	// fizzle on this creature (DoTargetSpellHit, Spell.cpp:2403). Game ms
	// from gameTimeMS; zero means no sanctuary recorded.
	LastSanctuaryTime uint32
	LastSpell         time.Time
	Spells            []uint32
	NextSpellIdx      int
	// SpellEventTimes is the per-spell event schedule for CombatAI/CasterAI
	// template-spell casts (CombatAI.cpp _events EventMap): each AICOND_COMBAT
	// template spell's next fire time. Armed at engage
	// (CombatAI::JustEngagedWith / CasterAI::JustEngagedWith), fired and
	// re-armed by the combat tick (CombatAI::UpdateAI / CasterAI::UpdateAI),
	// reset on evade (CombatAI::Reset).
	SpellEventTimes map[uint32]time.Time
	// CastingUntil bridges the UNIT_STATE_CASTING window set by
	// Unit::CastSpell for non-triggered casts: CombatAI::UpdateAI and
	// CasterAI::UpdateAI (CombatAI.cpp:97, 159) skip both the spell event
	// and the melee swing while it is armed. Stamped at cast start to
	// now + the DBC cast time; cleared by the CasterAI breakable-CC
	// interrupt arm and on evade (CreatureAI::_EnterEvadeMode ->
	// Unit::CombatStop(true) -> InterruptNonMeleeSpells(false), Unit.cpp
	// 5809-5812). Triggered casts never set it (Unit::CastSpell with
	// triggered=true skips UNIT_STATE_CASTING); the AICOND_DIE death cast
	// stamps it only on an already-dead motion, which the tick's
	// Health==0 gate never reaches. No SMSG_SPELL_START is modeled — Go
	// creature casts stay packet-only SPELL_GO; this field is the
	// scheduling gate only.
	CastingUntil time.Time
	// CastingMoveAllowed is the move-allowed-channel leg of
	// Creature::IsMovementPreventedByCasting (Creature.cpp:3360-3376):
	// a channeled spell whose info allows movement
	// (spellIsMoveAllowedChannel, SpellInfo.cpp:1229-1232) does not
	// prevent movement even while UNIT_STATE_CASTING holds. Stamped
	// alongside every CastingUntil write; consulted only while
	// now.Before(CastingUntil), so a stale value after an interrupt
	// clear is inert — every fresh stamp rewrites it. The spell-focus
	// leg (HasSpellFocus, :3368-3371) rides creatureHasSpellFocus
	// (creature_cast_deferral.go): _spellFocusInfo is set at the twin
	// deferral point and released at GO/cancel/death with the 1s delay
	// tail (Creature.cpp:3326); creatureMovementPreventedByCasting
	// consults it directly, so the focus leg closes the predicate.
	CastingMoveAllowed bool
	// ChannelStartAt is the instant the current channeled spell's
	// channel becomes active (Unit::IsMovementPreventedByCasting,
	// Unit.cpp:3249-3252: the move-allowed exemption needs
	// IsChannelActive(), and UNIT_CHANNEL_SPELL is set only by
	// SendChannelStart, after the cast timer — Spell.cpp:4690).
	// Stamped alongside CastingMoveAllowed at every channeled cast
	// stamp to now + the cast time (now at the post-GO channel stamp,
	// where the cast time already elapsed); the exemption in
	// creatureMovementPreventedByCasting applies only at/after it, so
	// a move-allowed channel still blocks movement during its lead-in.
	ChannelStartAt time.Time
	// PendingCastToken / PendingInline* carry the creature-cast deferral
	// queue (Spell::prepare, Spell.cpp:3174-3206): a non-triggered cast
	// with a nonzero cast time sends SMSG_SPELL_START at t0 and fires GO +
	// effects at t0+casttime. The twin path arms a time.AfterFunc holding
	// the token captured at schedule time; the fire callback re-looks-up
	// the motion and drops the cast when the motion is gone or dead, or
	// the token moved (a newer cast, an interrupt, an evade, or a combat
	// stop — all through cancelPendingCreatureCast). The inline victim
	// path is tick-driven instead: the combat tick stores the pending
	// spell + target + fire time and re-enters the victim body when the
	// time arrives. A motion holds at most one pending cast of either
	// kind: scheduling either cancels the other through the token.
	PendingCastToken uint64
	// PendingCastSpellID carries the twin deferral's in-flight spell so
	// EffectInterruptCast can gate on its InterruptFlags/PreventionType
	// (the inline twin is PendingInlineSpellID). Set at the twin schedule
	// point, cleared by cancelPendingCreatureCast and by the deferred-fire
	// callback once the window closes.
	PendingCastSpellID uint32
	// SpellFocus* carry Creature::_spellFocusInfo (Creature.h): the
	// in-flight cast's spell id, the pre-cast visual target +
	// orientation saved at SetSpellFocus, and the re-acquire deadline
	// armed by ReleaseSpellFocus (Creature.cpp:3229-3360). The deadline
	// is an absolute time, not C++'s millisecond countdown — equivalent
	// under the per-tick Update arm (Creature.cpp:824-829).
	SpellFocusSpellID       uint32
	SpellFocusTargetGUID    uint64
	SpellFocusOrientation   float32
	SpellFocusDelayUntil    time.Time
	PendingInlineSpellID    uint32
	PendingInlineTargetGUID uint64
	PendingInlineFireAt     time.Time
	// ChannelSpellID/ChannelTargetGUID/ChannelHasDest/ChannelDest*/ChannelUntil
	// carry the creature's live channeled spell (Spell::SendChannelStart,
	// Spell.cpp:4669-4690): the channel spell id, its channel object (the
	// caster when the channel spell has a destination, else its object
	// target, else the single nearby pick), the channel spell's resolved
	// destination, and the channel expiry (cast time + DBC duration, the
	// same window CastingUntil carries for channeled casts). A later cast
	// carrying a 76/106 channel-dest target resolves against this state in
	// resolveCreatureSpellDestination; an expired or absent channel leaves
	// the arm unresolved, as C++'s null GetCurrentSpell does. A channel
	// breaks through interruptCreatureCast (EffectInterruptCast's
	// ChannelInterruptFlags INTERRUPT bit + SILENCE prevention gate); the
	// standing gap is only the infinite-duration channel, which stamps no
	// state at all. ChannelHitTargets records the targets the live
	// channel spell's aura leg applied to (twin/inline HIT dispatch), so
	// a Spell::cancel CASTING-leg strip can remove exactly those auras
	// on interrupt; reset by stampCreatureChannel, cleared with the
	// channel stamp.
	ChannelSpellID            uint32
	ChannelTargetGUID         uint64
	ChannelHasDest            bool
	ChannelDestX              float32
	ChannelDestY              float32
	ChannelDestZ              float32
	ChannelUntil              time.Time
	ChannelHitTargets         []uint64
	SpellCooldowns            map[uint32]time.Time
	SpellCategoryCooldowns    map[uint32]time.Time
	SpellCooldownCategories   map[uint32]uint32
	SpellCooldownCategoryEnds map[uint32]time.Time
	// VirtualItems mirrors the UNIT_VIRTUAL_ITEM_SLOT_ID live values
	// (Object.cpp) feeding Spell::UpdateSpellCastDataAmmo's TYPEID_UNIT
	// branch (Spell.cpp:4437-4484): the three equipment slots from the
	// creature_equip_template row for this creature's equipment_id,
	// lazily loaded by creatureVirtualItems (boss_ai.go) and overwritten
	// by scripted SetEquipmentSlots. VirtualItemsKnown marks the load
	// done so a creature with no equipment row is not re-queried per
	// cast. Written plainly like the other cast-path motion stamps
	// (CastingUntil, PendingCastSpellID) — motionMu is not held on the
	// tick/cast path.
	VirtualItems      [3]uint32
	VirtualItemsKnown bool
	// GCDCooldowns mirrors SpellHistory::_globalCooldowns
	// (SpellHistory.cpp:585-600): the pet/charmed global cooldown keyed by
	// StartRecoveryCategory. Spell::TriggerGlobalCooldown (Spell.cpp:8232)
	// records it; the Spell::CheckPetCast GCD arm (Spell.cpp:6249-6252)
	// fails player-commanded pet casts with SPELL_FAILED_NOT_READY while
	// active. Only the commanded path reads it — the AI autocast paces at
	// 3s (pet_combat.go:603), which always dominates the 1-1.5s GCD.
	GCDCooldowns map[uint32]time.Time

	// diminishing is Unit::m_Diminishing (Unit.h:1821), guarded by
	// Server.auraMu; cleared on JUST_DIED (Unit.cpp:8928).
	diminishing diminishingStore

	ThreatMgr      *ThreatManager
	extraAttacks   uint32    // Unit::m_extraAttacks (Unit.h:802) — banked SPELL_EFFECT_ADD_EXTRA_ATTACKS swings, the creature twin of session.extraAttacks
	comboPoints    int8      // Unit::m_comboPoints (Unit.h:1580) — banked combo points from SPELL_EFFECT_ADD_COMBO_POINTS gains, the creature twin of session.comboPoints; the owner is notified via SMSG_PET_UPDATE_COMBO_POINTS (Unit::SendComboPoints, Unit.cpp:10702)
	comboTarget    uint64    // Unit::m_comboTarget — GUID the banked combo points sit on
	wolverineUntil time.Time // REACTIVE_WOLVERINE_BITE deadline (Unit.cpp:10337); expiry clears combo points
	BossAI         BossAI
	ScriptName     string
	// LastUsedScriptID is WorldObject::LastUsedScriptID (Object.h:511),
	// banked at load (Creature.cpp:651) and refreshed by the gossip
	// script-reload guard (MiscHandler.cpp:165-173). LastUsedScriptIDKnown
	// marks the banked value as initialized: motions built outside the
	// DB-spawn attach (summons, pets, totems) carry no load-time value, so
	// the guard initializes on first sight instead of tripping on the
	// zero value.
	LastUsedScriptID      uint32
	LastUsedScriptIDKnown bool
	Name                  string
	EncounterMapID        uint32
	EncounterInstanceID   uint32

	OwnerGUID           uint64
	CreatedByGUID       uint64    // UNIT_FIELD_CREATEDBY (Unit.h:1149): the summoner/owner GUID, script-settable via SetCreatorGUID; seeded by summonTempCreature from the summoner (TempSummon::InitStats, TemporarySummon.cpp:356), 0 = Empty otherwise
	CreatedBySpell      uint32    // UNIT_CREATED_BY_SPELL (Object.cpp:1982): the summoning spell id, 0 for non-spell summons
	ObjectSlots         [4]uint64 // Unit::m_ObjectSlot[4] (Unit.h): the GUIDs of the game objects summoned by SPELL_EFFECT_SUMMON_OBJECT_SLOT1-4 on this creature, mirroring the player ObjectSlots twin (player_state.go)
	CharmerGUID         uint64
	CritterGUID         uint64 // UNIT_FIELD_CRITTER mirror (Unit.h:1156): the vanity-critter GUID, script-settable via SetCritterGUID; creatures carry none unless a script sets one.
	PetGUID             uint64 // Unit::m_SummonSlot[SUMMON_SLOT_PET] (Unit.h:1153-1154): the pet-slot GUID, script-settable via SetPetGUID/SetMinionGUID; 0 = empty slot (the C++ default).
	Charmed             bool
	Possessed           bool // CHARM_TYPE_POSSESS marker: drives the uncharm POSSESSED-flag and charmer REMOVE_CLIENT_CONTROL arms (HandleModPossess, SpellAuraEffects.cpp:2866)
	CharmUnitFlags      uint32
	CharmFaction        uint32
	CharmOwnerGUID      uint64
	CharmFactionKnown   bool // pre-charm FactionKnown, restored on uncharm so a scripted faction survives the charm round-trip
	CharmUnitFlagsKnown bool // pre-charm UnitFlagsKnown, restored on uncharm
	// CharmOldReact saves the creature's ReactState at charm time so
	// uncharm restores it (CharmInfo::RestoreState, Unit.cpp:9936-9940:
	// the CharmInfo ctor banks _oldReactState and DeleteCharmInfo
	// restores it), falling back to PetReact when no ReactState was
	// ever assigned. PetReact mirrors the creature react-state
	// numbering (creatureReact* / PetReact* both 0/1/2).
	CharmOldReact uint8
	// CharmWasWalking banks the pre-charm walk flag for the uncharm
	// restore (Unit::SetCharm, Unit.cpp:6233-6237 / 6275-6279: a
	// charmed unit that was walking runs instead, and uncharm
	// restores the banked state with a movement-flag heartbeat).
	CharmWasWalking bool
	// CharmActionBar holds a player-rearranged action bar for a charmed
	// wild creature (WorldSession::HandlePetSetAction, PetHandler.cpp:460-600:
	// SetActionBar mutates the unit's CharmInfo in place). A pet persists
	// its bar in character_pet.abdata; a wild creature's CharmInfo is
	// transient — DeleteCharmInfo on uncharm (Unit.cpp:11926+) drops it —
	// so this lives on the motion only, is applied by the charm/possess
	// bar sends, and uncharmCreature clears it. CharmActionBarSet marks
	// a rearranged bar; the zero bar alone is not a valid sentinel
	// because a rearranged bar can legitimately hold empty spell slots.
	CharmActionBar    [10]uint32
	CharmActionBarSet bool
	// CharmInfoExists is the m_charmInfo != nullptr twin (Unit.cpp:9901
	// InitCharmInfo is idempotent, :11862-11868 SetCharmedBy skips Init
	// when one exists, :12012-12013 RemoveCharmedBy deletes it only for
	// non-guardians). Stamped at summon for pets and controllable
	// guardians (Pet.cpp:56, TemporarySummon.cpp:415), set when a fresh
	// charm creates one, cleared by the non-guardian uncharm delete.
	CharmInfoExists bool
	// CharmSpellIDs is the CharmInfo::_charmspells action list twin
	// (Unit.cpp:10013-10050): the first MAX_SPELL_CHARM template spells
	// InitCharmCreateSpells recorded, zero for empty slots. It is the
	// ToggleCreatureAutocast membership gate (Unit.cpp:10104-10112
	// flips only matching _charmspells entries) and stays zero for a
	// possess-initialized CharmInfo, whose _charmspells never fill.
	CharmSpellIDs [4]uint32
	// CharmPetNumber is the CharmInfo::_petnumber twin for a warlock's
	// enslaved demon (Unit.cpp:11895 SetPetNumber(GeneratePetNumber,
	// true)): stat-window display only, never a character_pet row, so
	// it lives apart from PetID (motionIsPet). Cleared on uncharm
	// (Unit.cpp:11994 SetPetNumber(0, true)).
	CharmPetNumber uint32
	// CharmOldUnitClass banks the UNIT_FIELD_BYTES_0 class byte across
	// the warlock-demon SetClass(CLASS_MAGE) (Unit.cpp:11892) for the
	// uncharm restore to the template class (Unit.cpp:11991).
	CharmOldUnitClass uint32
	PetCommand        uint8 // 0: stay, 1: follow, 2: attack
	PetReturning      bool  // CharmInfo::_isReturning twin (PetAI.cpp:392-402,
	// HandleReturnMovement COMMAND_FOLLOW arm): set when the owner
	// clicks follow while the pet is not already following, cleared
	// by the follow-arrival MovementInform arm (PetAI.cpp:465-475).
	// While set, CanAttack returns false for a follow command
	// (PetAI.cpp:514-515) and the aggressive auto-select is
	// suppressed (PetAI.cpp:351), so a returning pet does not
	// re-engage mid-return.
	// PetStayX/PetStayY/PetStayZ is the CharmInfo stay position twin
	// (PetHandler.cpp:161 SaveStayPosition, run on the COMMAND_STAY
	// click): the spline final destination at click time — Go
	// teleports motion positions to the spline destination on
	// launch, so the current position is that destination. PetAtStay
	// is CharmInfo::_isAtStay, set on the stay click and cleared
	// when the pet leaves stay (attack order, spell cast, follow
	// click); PetStaySet marks a recorded position (a stay click
	// happened and no follow click has superseded it).
	PetStayX, PetStayY, PetStayZ float32
	PetAtStay                    bool
	PetStaySet                   bool
	// TempSummonLifetime is the TempSummon::m_lifetime twin
	// (TemporarySummon.cpp:168-173, InitStats): the creating spell's
	// duration stamped at summon for temporary-duration guardians
	// (Spell::EffectSummonType, SpellEffects.cpp:2214-2215). Zero for
	// permanent pets, so the expiry sweep ignores them.
	TempSummonLifetime time.Duration
	// TempSummonExpiresAt is the wall-clock twin of TempSummon::m_timer
	// (TemporarySummon.cpp:66-170, Update): while the guardian is in
	// combat it resets to now + TempSummonLifetime (the
	// TEMPSUMMON_TIMED_DESPAWN_OUT_OF_COMBAT / TIMED_OR_CORPSE /
	// TIMED_OR_DEAD arms, TemporarySummon.cpp:91-106, 133-168); out of
	// combat the tick unsummons the guardian once now passes it
	// (TempSummon::UnSummon, TemporarySummon.cpp:250-304 — C++ TempSummons
	// are never saved, so the character_pet row is deleted on expiry).
	TempSummonExpiresAt time.Time
	// TempSummonType is the TempSummon::m_type twin (TemporarySummon.h):
	// 0 TIMED_OR_DEAD_DESPAWN, 1 TIMED_OR_CORPSE_DESPAWN, 2 TIMED_DESPAWN,
	// 3 TIMED_DESPAWN_OUT_OF_COMBAT, 4 CORPSE_DESPAWN, 5 CORPSE_TIMED_DESPAWN,
	// 6 DEAD_DESPAWN, 7 MANUAL_DESPAWN (the C++ default when unspecified).
	// The live tick honors the timer for types 0/1/2/3; dead summons run
	// checkDeadTempSummon: types 1/4 unsummon at corpse, type 5 runs its
	// duration from death, types 0/6 leave the corpse to the TTL prune
	// (the Go DEAD-state twin). Zero value is never a live state: the
	// summon bridge always stamps the type.
	TempSummonType uint8
	IsTempSummon   bool
	// IsTempSummon is the Unit::IsSummon twin (Unit.h:837 — the
	// UNIT_MASK_SUMMON bit, set on TempSummon objects only; pets carry
	// UNIT_MASK_PET instead, and DB-spawned creatures carry neither).
	// Stamped only by the summon bridge (summonTempCreature); spell-
	// effect summons have no Go producer, so no other path sets it.
	IsGuardian bool
	// IsGuardian is the Unit::IsGuardian twin (Unit.h:838 — the
	// UNIT_MASK_GUARDIAN bit of m_unitTypeMask, minted by
	// Map::SummonCreature's mask rule, Object.cpp:1897-1947). Stamped
	// by the spell-summon sites that resolve SummonProperties
	// (creatureEffectSummonType / creatureEffectSummonPet, via
	// summonPropertiesIsGuardian); the Lua SummonCreature funnel
	// leaves it false (C++ null-properties summons are
	// UNIT_MASK_SUMMON only); the pet path stamps it (Pet : Guardian,
	// Pet.cpp:43-57).
	// Read by Lua unit:IsGuardian on the creature surface; the player
	// surface always reads false (Player never sets m_unitTypeMask).
	IsMinion bool
	// IsPuppet is the UNIT_MASK_PUPPET bit of m_unitTypeMask, minted by
	// the SUMMON_CATEGORY_PUPPET summon arms (SpellEffects.cpp:2353-2359)
	// alongside the Minion bit. Read by stopCastingCharm
	// (Player::StopCastingCharm, Player.cpp:20940-20973): a charmed
	// puppet is UnSummoned (despawned), not uncharmed.
	IsPuppet bool
	// IsMinion is the UNIT_MASK_MINION bit of m_unitTypeMask, minted by
	// Map::SummonCreature's mask rule (Object.cpp:1897-1947) — C++ reads
	// it only through HasUnitTypeMask, there is no Unit::IsMinion twin.
	// every IsGuardian summon also carries it; the minion-only shapes are
	// VEHICLE control, PUPPET control and the MINIPET title. Stamped by
	// the same spell-summon sites as IsGuardian, via
	// summonPropertiesMasks; the Lua SummonCreature funnel leaves it
	// false (C++ null-properties summons are UNIT_MASK_SUMMON only);
	// the pet path stamps it (Pet : Guardian : Minion).
	IsTotem bool
	// IsTotem is the Unit::IsTotem twin (Unit.h:841 — the UNIT_MASK_TOTEM
	// bit of m_unitTypeMask, stamped by the Totem ctor, Totem.cpp:34).
	// Map::SummonCreature mints Totem objects for both SUMMON_TYPE_TOTEM
	// and SUMMON_TYPE_LIGHTWELL (Object.cpp:1897-1947), so both titles
	// stamp it at the spell-summon site; player-slot totems stamp it at
	// summonTotem / summonSessionNoSlotTotem. Read only by
	// motionCanHaveThreatList.

	// Looted mirrors Loot::isLooted (Loot.h:236 — gold == 0 && unlootedCount
	// == 0): set when the corpse's loot window fully empties, cleared on
	// respawn. Consulted by the skinning CheckCast gate (spells.go).
	Looted bool
	// PreDeathLooted stashes Looted across the kill-time reset for the
	// Unit::DealDamageNotPlayer arm (Unit.cpp:11376-11381): a creature
	// killed with its loot already fully taken (pickpocketed) runs
	// AllLootRemovedFromCorpse at death. Written by
	// recordCreatureKillLoot/onCreatureKilled, consumed (and cleared)
	// by the schedule functions when the respawn record is created.
	PreDeathLooted bool
	// LootMode mirrors Creature::m_LootMode (Creature.h:224/482 — the
	// bitmask of loot modes whose rows are lootable, default
	// LOOT_MODE_DEFAULT). Scripts change it via Set/Add/RemoveLootMode
	// (no Lua binding yet); the kill fill passes it to the template fill
	// and the money roll (Unit.cpp:11250/11257-11258).
	LootMode uint16
	// TapPlayerGUID/TapGroupID mirror Creature::SetLootRecipient
	// (Creature.cpp:1328-1355): the first player-attributed damager
	// (charmer/owner-resolved, so pet hits credit the owner) claims the
	// loot rights at first hit (Unit::DealDamage, Unit.cpp:872-876), not
	// at kill time; the UNIT_DYNFLAG_TAPPED flag rides with the tap and
	// the group half feeds the group loot-permission check.
	TapPlayerGUID uint64
	TapGroupID    uint64
	// EscortPlayerGUID is the ScriptedEscortAI escort-player twin
	// (ScriptedEscortAI.h:58): the player GUID set when an escort
	// starts, empty while no escort runs. CreatureAI::IsEscorted()
	// is false at base — only the escort AI sets it — so this field
	// is the IsEscorted() producer Go was missing; the waypoint
	// machine itself is unported, so the state is armed by the
	// StartEscort bridge and consumed by the respawn-block exemption
	// (Map.cpp:3066) and the engage home (Creature.cpp:3446).
	EscortPlayerGUID uint64
	// EscortPaused is the ScriptedEscortAI STATE_ESCORT_PAUSED twin
	// (ScriptedEscortAI.h:33, ScriptedEscortAI.cpp:353-372): a paused
	// escort does not continue with the next waypoint. Set by the
	// SetEscortPaused Lua bridge; the waypoint launch leg in
	// stepCreatureMotion is the observable arm. It clears with the
	// escort state (StopEscort, respawn) — the C++ escort AI object
	// dies with the escort, so a fresh escort starts unpaused.
	EscortPaused bool
	// FollowLeaderGUID / FollowState / FollowQuestID are the
	// FollowerAI twins (ScriptedFollowerAI.h:25-60): the leader GUID,
	// the STATE_FOLLOW_* bitmask (INPROGRESS 0x001, PAUSED 0x002,
	// COMPLETE 0x004, PREEVENT 0x008, POSTEVENT 0x010), and the quest
	// the follow is bound to. Armed by the StartFollow bridge and
	// consumed by HasFollowState / SetFollowPaused /
	// GetLeaderForFollower / SetFollowComplete; cleared with the
	// escort state on death/respawn — the C++ FollowerAI object dies
	// with the creature.
	FollowLeaderGUID uint64
	FollowState      uint32
	FollowQuestID    uint32
	// PlayerDamageReq mirrors Creature::m_PlayerDamageReq
	// (Creature.h:322-325): MaxHealth/2 at spawn, lowered by every
	// player-attributed hit (Creature::LowerPlayerDamageReq,
	// Creature.cpp:1577-1582, capped at the pre-hit health); kill
	// rewards require it at 0 (IsDamageEnoughForLootingAndReward).
	PlayerDamageReq uint32
	PetReact        uint8 // 0: passive, 1: defensive, 2: aggressive
	AutocastSpells  []uint32
	// ProcDeep is the creature-side Unit::m_procDeep (Unit.h:1729):
	// elevated while the motion's auras are evaluated for a proc event
	// (Unit::TriggerAurasProcOnEvent, Unit.cpp:10424-10448); a hit on a
	// proc-deep unit cannot trigger further procs (Unit::CanProc,
	// Unit.h:1609).
	ProcDeep int

	PathID  uint32
	Points  []waypointPoint
	NextIdx int
	// PathOneShot is the MovePath(pathId, false) twin
	// (MotionMaster.cpp:1016-1023, WaypointMovementGenerator.cpp:374-378):
	// a non-repeating path ends after its last node instead of looping.
	// False is the repeating default every existing patrol carries.
	PathOneShot bool
	// PathStarted marks a path run in progress: at least one node has
	// launched. It distinguishes the pre-first-node NextIdx==0 from the
	// post-last-node wrap the one-shot finalize keys on.
	PathStarted bool
	// WaypointInterrupted is the WaypointMovementGenerator INTERRUPTED
	// latch (MovementGenerator.h:36, 0x008): set when a NOT_MOVE /
	// casting-prevented block spans a waypoint leg's landing, so the
	// arrival event is deferred until the block clears instead of
	// firing mid-block (WaypointMovementGenerator.cpp:141-167).
	WaypointInterrupted bool
	LastWaypointID      uint32 // node id of the last waypoint arrival (Creature::_currentWaypointNodeInfo.first, WaypointMovementGenerator.cpp:264); 0 before the first arrival, the C++ (0,0) default
	Walking             bool   // persistent MOVEMENTFLAG_WALKING (Creature::SetWalk, Creature.cpp:3012); folded into creatureSplineVelocity, distinct from per-spline walk velocity

	Moving   bool
	Evading  bool
	MoveEnds time.Time
	// ScriptMoveFromX/Y/Z + ScriptMoveFromKnown + ScriptMoveParabolicAmp
	// are MoveSpline::ComputePosition's (MoveSpline.cpp:20-60) inputs for
	// the atomic-spline model: the launch origin of the in-flight spline,
	// so a mid-flight relaunch (MoveSplineInit::Launch,
	// MoveSplineInit.cpp:60-68) legs from the interpolated position
	// instead of the snapped destination. The parabolic amplitude is the
	// jump/knockback arc height (SetParabolic, MotionMaster.cpp:747,812),
	// 0 for linear splines. ScriptMovePath holds the corners of a routed
	// leg, nil on a straight one.
	ScriptMoveFromX, ScriptMoveFromY, ScriptMoveFromZ float32
	ScriptMoveFromKnown                               bool
	ScriptMovePath                                    []pathVec
	ScriptMoveParabolicAmp                            float32
	// ScriptMoveFalling marks a MoveFall spline (MotionMaster.cpp:919-955):
	// the Z profile is computeFallElevation, not the linear lerp, so
	// creatureSplinePosition reads the fall elevation while it is in
	// flight. Cleared with the other ScriptMove stamps on launch.
	ScriptMoveFalling bool
	// ChaseTX/TY/TZ/TO + ChaseTargetKnown are ChaseMovementGenerator's
	// _lastTargetPosition (ChaseMovementGenerator.h, an
	// Optional<Position>): the victim's position at the last chase
	// re-path evaluation. The chase re-paths whenever the target moves
	// (Position::operator==, Position.cpp:28-34, compares x, y, z and
	// orientation with G3D::fuzzyEq, so a victim turning in place
	// forces the re-path evaluation at ChaseMovementGenerator.cpp:154;
	// Go uses exact !=, matching the XYZ style strip 15 chose).
	// Known is false when no pursuit is armed; the coordinates are
	// stale then, never a (0, 0) sentinel — a victim standing at the
	// map origin is a real position.
	ChaseTX, ChaseTY, ChaseTZ, ChaseTO float32
	ChaseTargetKnown                   bool
	// ChaseArrived latches the once-per-arrival SetInFront
	// (ChaseMovementGenerator.cpp:127-151): the range-check and
	// spline-finalize arms face the target once, when INFORM_ENABLED
	// clears. The latch resets on every chase re-path launch, so a
	// fresh pursuit re-faces on its next arrival; a standing
	// in-range engage faces on the first swing-gate tick instead.
	// Unit::SetInFront's CANNOT_TURN gate (Unit.cpp:13663-13667) has
	// no Go model in chase.
	ChaseArrived bool
	// ChaseInformed latches the once-per-spline chase MovementInform
	// (ChaseMovementGenerator.cpp:128-151): the range-check arm fires
	// once (INFORM_ENABLED clears) and the spline-finalize arm fires
	// on every chase-spline finalize, but the finalize arm itself
	// clears INFORM_ENABLED, so a finalize inform suppresses the
	// range-check inform for the same spline. The latch resets on
	// every chase re-path launch, alongside ChaseArrived, so a fresh
	// pursuit informs on its next arrival; a standing in-range
	// engage informs on the first swing-gate tick instead.
	ChaseInformed bool
	// ChaseMutual records the mutual-chase state of the last chase
	// re-path evaluation (ChaseMovementGenerator.cpp:153-156,
	// _mutualChase): a flip forces a re-path evaluation even when
	// the victim has not moved.
	ChaseMutual bool
	// ChaseRangeCheckAt is the next RANGE_CHECK_INTERVAL evaluation of
	// the chase range-check arm (ChaseMovementGenerator.cpp:124-127,
	// _rangeCheckTimer, 100ms): the arm stops the spline early and
	// informs once the interpolated position is in range. Zero means
	// the first combat tick evaluates immediately; the arm restamps
	// it 100ms out on every evaluation, pass or fail, as C++ resets
	// the timer whenever it passes.
	ChaseRangeCheckAt time.Time
	WaitUntil         time.Time
	Refreshed         time.Time
	// DistractedUntil is the DistractMovementGenerator hold
	// (Spell::EffectDistract, SpellEffects.cpp:2547): the creature turned to
	// face the distraction and pauses wandering until this time. Zero when
	// not distracted.
	DistractedUntil time.Time
	// DistractedFromAssist marks a DistractedUntil hold started by the
	// assistance seek (AssistanceMovementGenerator, IdleMovementGenerator
	// .cpp:227-237) rather than the alert turn (DistractMovementGenerator,
	// :213-222): the assistance finalize flips the react state to
	// aggressive and does not re-face home, while the alert finalize
	// re-faces home and leaves the react state alone.
	DistractedFromAssist bool
	// CorpseDelayOverride / CorpseDelayOverrideSet are the SmartScript
	// SET_CORPSE_DELAY (116) twin: Creature::SetCorpseDelay
	// (Creature.h:93) writes m_corpseDelay, read at death
	// (Creature.cpp:2068/2080/2844) for the corpse-removal time. The
	// rank-mapped default still comes from creatureCorpseDelaySeconds;
	// the override replaces it at the two kill.go death paths and in
	// the GetCorpseDelay Lua reads. The Set flag exists because 0 is a
	// live value (TDB 26091: two rows set 0, corpse gone at once).
	CorpseDelayOverride    uint32
	CorpseDelayOverrideSet bool
	// EvadeDisabled is the SmartAI::_evadeDisabled twin
	// (SmartAI.cpp:34/753): SET via SMART_ACTION_DISABLE_EVADE (117),
	// it makes SmartAI::EnterEvadeMode fire SMART_EVENT_EVADE and
	// return before _EnterEvadeMode — no combat stop, no threat clear,
	// no home move. Read at the top of triggerCreatureEvade.
	EvadeDisabled bool
	// MovementPaused / MovementPausedUntil / MovementPausedSlot are the
	// Unit::PauseMovement (Unit.cpp:10514) twin behind
	// SMART_ACTION_PAUSE_MOVEMENT (127): the movement generator in the
	// slot pauses until MovementPausedUntil (the TIMED_PAUSED flag +
	// _nextMoveTime); a timer-0 action latches MovementPaused instead
	// (the PAUSED flag) until evade clears it (the MotionMaster::Clear
	// twin). Go has no per-slot generator stack, so the pause keys on
	// the tick's leg launches — slot 0 (DEFAULT, all 7 live rows) gates
	// the idle wander/waypoint launch, slot 1 (ACTIVE, zero live rows)
	// gates the follow leg and the chase re-path. Zero when not paused.
	// The timer-0 latch is unreachable from live rows: the C++ loader
	// rejects pauseTimer 0 (SmartScriptMgr.cpp:1524), so the two live
	// timer-0 rows (26811/26812) never execute in C++ either.
	MovementPaused      bool
	MovementPausedUntil time.Time
	MovementPausedSlot  uint8
	// RotateUntil / RotateID / RotateMaxMs / RotateLeft / RotateLast are the
	// RotateMovementGenerator state (IdleMovementGenerator.cpp:65-149):
	// MoveRotate(id, time, direction) turns in place at 2*pi/time rad per
	// ms, then finalizes as MovementInform(ROTATE_MOTION_TYPE=15, id).
	// Zero RotateUntil when not rotating.
	RotateUntil             time.Time
	RotateID                uint32
	RotateMaxMs             uint32
	RotateLeft              bool
	RotateLast              time.Time
	FormationLeadGUID       uint64    // leader world GUID once LeaderStartedMoving pulls this member into formation (CreatureGroups.cpp:280)
	FormationDist           float32   // formation slot distance (creature_formations.dist)
	FormationAngle          float32   // formation slot angle (FollowAngle + pi; LeaderStartedMoving inverts the DB angle)
	FormationPoint1         uint32    // leader waypoint id that mirrors the slot angle (creature_formations.point_1)
	FormationPoint2         uint32    // second leader waypoint id that mirrors the slot angle (creature_formations.point_2)
	FormationActive         bool      // member moves on the leader's spline rhythm; suppresses its own wander/waypoint legs
	FormationIdle           bool      // member waits for the leader's order (Creature::Motion_Initialize idle arm, Creature.cpp:1095-1098; FormationReset(false) sets it, FormationReset(true) clears it)
	FormationPredicted      bool      // _hasPredictedDestination: member launched against a moving leader
	FormationLeaderMoveEnds time.Time // leader MoveEnds of the spline the member last launched against (movespline GetId analog)
	FormationNextCheck      time.Time // next FORMATION_MOVEMENT_INTERVAL (1200ms) re-check
	FormationLeaderX        float32   // leader X at last re-check (DoUpdate's _lastLeaderPosition)
	FormationLeaderY        float32   // leader Y at last re-check
	FormationLeaderZ        float32   // leader Z at last re-check
	FormationLeaderO        float32   // leader orientation at last re-check (Position::operator==, Position.cpp:28-34, compares the full position, so a leader turning in place relaunches members — FormationMovementGenerator.cpp:122)
	MoveHeading             float32   // travel heading of the current leg, recorded at launch (FormationMovementGenerator's relativeAngle)
	MoveVelocity            float32   // speed of the current leg, recorded at launch (movespline Velocity analog for catchup)
	// BaseMaxHealth / BaseMaxPowers bank the aura-free maxima feeding the
	// creature health/power aura recompute — the GetCreateHealth /
	// GetCreatePowerValue legs of Creature::UpdateMaxHealth /
	// Creature::UpdateMaxPower (StatSystem.cpp:1024-1041). The 34/133/282
	// and 35/132 folds multiply this bank, so it must survive aura changes
	// (the BaseRunRate precedent). Set at spawn and at the stat-compute
	// points (respawn, autobalance rescale, the zero-max sweep fallbacks);
	// the trigger banks the stored max on first use for motions that
	// predate the fields (their stored max is aura-free — nothing folded
	// before this). Pets don't use it (their base recomputes from
	// pet_levelstats via getPetStats).
	BaseMaxHealth uint32
	BaseMaxPowers [7]uint32
	// PowerMaxRefolded marks power slots whose max has been through
	// the 35/132 aura refold: C++ Creature::UpdateMaxPower runs only
	// for the misc-gated slot a 35/132 aura touches (and on remove),
	// so an untouched slot keeps its spawn field (0 for rage/energy/
	// runic on wild creatures) instead of jumping to the
	// GetCreatePowerValue leg on an unrelated health-aura refold.
	PowerMaxRefolded [7]bool
}

type waypointPoint struct {
	Point       uint32
	X           float32
	Y           float32
	Z           float32
	Orientation float32
	MoveType    uint32
	Delay       uint32
}

// waypointMotionType mirrors WAYPOINT_MOTION_TYPE (MovementDefines.h:30),
// the type id Eluna::MovementInform reports for waypoint arrivals.
const waypointMotionType = 2

// motionTTL bounds how long idle state survives between nearby sweeps so a
// creature nobody observes stops consuming memory.
const motionTTL = 10 * time.Minute

const (
	creatureBaseWalkSpeed   = 2.5
	creatureBaseRunSpeed    = 7.0
	creatureBaseFlightSpeed = 7.0
	// creatureBaseSwimSpeed is baseMoveSpeed[MOVE_SWIM] (Unit.cpp:93):
	// the unmodified swim speed every creature spline starts from.
	creatureBaseSwimSpeed = 4.722222
)

// creatureTypeFlagBossMob is CREATURE_TYPE_FLAG_BOSS_MOB
// (SharedDefines.h:2731): the type_flags bit behind Creature::isWorldBoss
// (Creature.cpp:2353-2357).
const creatureTypeFlagBossMob = 0x4

// creatureBaseMoveSpeeds is baseMoveSpeed[MAX_MOVE_TYPE] (Unit.cpp:88-99),
// indexed by UnitMoveType (walk, run, runBack, swim, swimBack, turn,
// flight, flightBack, pitch).
var creatureBaseMoveSpeeds = [9]float32{2.5, 7.0, 4.5, 4.722222, 2.5, 3.141594, 7.0, 4.5, 3.14}

// splineSpeedOpcodes is the AI-controlled column of SetSpeedRate's
// moveTypeToOpcode table (Unit.cpp:8837-8847).
var splineSpeedOpcodes = [9]protocol.Opcode{
	protocol.OpcodeSMSG_SPLINE_SET_WALK_SPEED,
	protocol.OpcodeSMSG_SPLINE_SET_RUN_SPEED,
	protocol.OpcodeSMSG_SPLINE_SET_RUN_BACK_SPEED,
	protocol.OpcodeSMSG_SPLINE_SET_SWIM_SPEED,
	protocol.OpcodeSMSG_SPLINE_SET_SWIM_BACK_SPEED,
	protocol.OpcodeSMSG_SPLINE_SET_TURN_RATE,
	protocol.OpcodeSMSG_SPLINE_SET_FLIGHT_SPEED,
	protocol.OpcodeSMSG_SPLINE_SET_FLIGHT_BACK_SPEED,
	protocol.OpcodeSMSG_SPLINE_SET_PITCH_RATE,
}

// Script-slot clear masks for the UpdateSpeed twin: C++ UpdateSpeed
// recomputes (and so overwrites a script-set rate for) RUN, RUN_BACK,
// SWIM, SWIM_BACK, FLIGHT and FLIGHT_BACK; WALK returns early
// (Unit.cpp:8675) and TURN/PITCH are unsupported, so those script
// slots survive every aura recompute.
const (
	speedClearUpdateSpeed uint16 = 1<<moveTypeRun | 1<<moveTypeRunBack | 1<<moveTypeSwim | 1<<moveTypeSwimBack | 1<<moveTypeFlight | 1<<moveTypeFlightBack
	speedClearPetTick     uint16 = 1<<moveTypeRun | 1<<moveTypeFlight
)

// moveSpeedRateConfig is Rate.MoveSpeed (World.cpp:597-603): it scales
// playerBaseMoveSpeed only. A zero/unset config reads 1 (the Go zero
// value; C++ loads the 1.0 default), a negative reads 1 (World.cpp:598).
func (s *Server) moveSpeedRateConfig() float32 {
	if s == nil {
		return 1
	}
	if s.Config.RateMoveSpeedSet {
		return float32(s.Config.RateMoveSpeed) // explicit 0 stays 0 (World.cpp:598)
	}
	if s.Config.RateMoveSpeed <= 0 {
		return 1
	}
	return float32(s.Config.RateMoveSpeed)
}

func (s *session) moveSpeedRateConfig() float32 {
	if s == nil {
		return 1
	}
	return s.server.moveSpeedRateConfig()
}

// creatureSpeedBase is the GetSpeed/SetSpeed base table select
// (Unit.cpp:8813/8818): player-controlled creatures read
// playerBaseMoveSpeed (baseMoveSpeed scaled by Rate.MoveSpeed), all
// others baseMoveSpeed.
func (s *Server) creatureSpeedBase(motion *creatureMotion, mtype int) float32 {
	base := creatureBaseMoveSpeeds[mtype]
	if creatureIsPlayerControlled(motion) {
		base *= s.moveSpeedRateConfig()
	}
	return base
}

// scriptSpeedRate reads the m_speed_rate script slot for a move type,
// syncing the legacy RUN/FLIGHT fields.
func (motion *creatureMotion) scriptSpeedRate(mtype int) (float32, bool) {
	if motion == nil || mtype < 0 || mtype >= 9 {
		return 0, false
	}
	switch mtype {
	case moveTypeRun:
		if motion.ScriptRunRateKnown {
			return motion.ScriptRunRate, true
		}
	case moveTypeFlight:
		if motion.ScriptFlightRateKnown {
			return motion.ScriptFlightRate, true
		}
	}
	return motion.ScriptSpeedRates[mtype], motion.ScriptSpeedRateKnown[mtype]
}

func (motion *creatureMotion) setScriptSpeedRate(mtype int, rate float32) {
	motion.ScriptSpeedRates[mtype] = rate
	motion.ScriptSpeedRateKnown[mtype] = true
	switch mtype {
	case moveTypeRun:
		motion.ScriptRunRate, motion.ScriptRunRateKnown = rate, true
	case moveTypeFlight:
		motion.ScriptFlightRate, motion.ScriptFlightRateKnown = rate, true
	}
}

func (motion *creatureMotion) clearScriptSpeedRate(mtype int) {
	motion.ScriptSpeedRates[mtype] = 0
	motion.ScriptSpeedRateKnown[mtype] = false
	switch mtype {
	case moveTypeRun:
		motion.ScriptRunRate, motion.ScriptRunRateKnown = 0, false
	case moveTypeFlight:
		motion.ScriptFlightRate, motion.ScriptFlightRateKnown = 0, false
	}
}

// creatureSpeedBank reads/writes the banked absolute speed per type.
func (motion *creatureMotion) creatureSpeedBank(mtype int) float32 {
	switch mtype {
	case moveTypeWalk:
		return motion.Speed
	case moveTypeRun:
		return motion.RunSpeed
	case moveTypeRunBack:
		return motion.RunBackSpeed
	case moveTypeSwim:
		return motion.SwimSpeed
	case moveTypeSwimBack:
		return motion.SwimBackSpeed
	case moveTypeTurnRate:
		return motion.TurnRateSpeed
	case moveTypeFlight:
		return motion.FlightSpeed
	case moveTypeFlightBack:
		return motion.FlightBackSpeed
	case moveTypePitchRate:
		return motion.PitchRateSpeed
	}
	return 0
}

func (motion *creatureMotion) setCreatureSpeedBank(mtype int, speed float32) {
	switch mtype {
	case moveTypeWalk:
		motion.Speed = speed
	case moveTypeRun:
		motion.RunSpeed = speed
	case moveTypeRunBack:
		motion.RunBackSpeed = speed
	case moveTypeSwim:
		motion.SwimSpeed = speed
	case moveTypeSwimBack:
		motion.SwimBackSpeed = speed
	case moveTypeTurnRate:
		motion.TurnRateSpeed = speed
	case moveTypeFlight:
		motion.FlightSpeed = speed
	case moveTypeFlightBack:
		motion.FlightBackSpeed = speed
	case moveTypePitchRate:
		motion.PitchRateSpeed = speed
	}
	motion.SpeedBankKnown[mtype] = true
}

// seedCreatureSpeedBanks banks the C++ init rates (Unit.cpp:376
// m_speed_rate = 1.0; Creature::Initialize sets WALK/RUN from the
// template and SWIM/FLIGHT to 1.0, Creature.cpp:529-532) for any
// unbanked slot, so the first refresh diffs against the init value
// instead of a spurious 0. Existing nonzero banks are kept and marked
// known; a banked 0 (SpeedBankKnown) is never reseeded. Caller holds
// motionMu or owns the fresh motion.
func seedCreatureSpeedBanks(motion *creatureMotion) {
	if motion == nil {
		return
	}
	walkRate := normalizeTemplateWalkRate(motion.BaseWalkRate)
	if motion.BaseWalkRate == 0 && motion.Speed > 0 {
		walkRate = motion.Speed / creatureBaseWalkSpeed
	}
	runRate := motion.BaseRunRate
	if runRate == 0 && motion.RunSpeed > 0 {
		runRate = motion.RunSpeed / creatureBaseRunSpeed
	}
	init := [9]float32{
		walkRate * creatureBaseWalkSpeed,
		normalizeTemplateRunRate(runRate) * creatureBaseRunSpeed,
		creatureBaseMoveSpeeds[moveTypeRunBack],
		creatureBaseSwimSpeed,
		creatureBaseMoveSpeeds[moveTypeSwimBack],
		creatureBaseMoveSpeeds[moveTypeTurnRate],
		creatureBaseFlightSpeed,
		creatureBaseMoveSpeeds[moveTypeFlightBack],
		creatureBaseMoveSpeeds[moveTypePitchRate],
	}
	for mtype := 0; mtype < 9; mtype++ {
		if motion.SpeedBankKnown[mtype] {
			continue
		}
		if motion.creatureSpeedBank(mtype) == 0 {
			motion.setCreatureSpeedBank(mtype, init[mtype])
		} else {
			motion.SpeedBankKnown[mtype] = true
		}
	}
}

// creatureSpeedRate is Unit::GetSpeedRate (Unit.h:1543): the current
// m_speed_rate for a move type — the script slot while known, else the
// UpdateSpeed aura fold (RUN/SWIM/FLIGHT/backs), the template walk
// rate, or 1.0 for turn/pitch. A script 0 and a 100% slow both read 0.
func (s *Server) creatureSpeedRate(motion *creatureMotion, mtype int) float32 {
	if motion == nil || mtype < 0 || mtype >= 9 {
		return 1
	}
	if rate, known := motion.scriptSpeedRate(mtype); known {
		return rate
	}
	key := creatureAuraKeyForMotion(motion)
	switch mtype {
	case moveTypeWalk:
		if motion.SpeedBankKnown[moveTypeWalk] || motion.Speed != 0 {
			return motion.Speed / creatureBaseWalkSpeed
		}
		return normalizeTemplateWalkRate(motion.BaseWalkRate)
	case moveTypeRun:
		return s.creatureRunSpeedRate(key, motion)
	case moveTypeSwim:
		return s.creatureSwimSpeedRate(key, motion)
	case moveTypeFlight:
		return s.creatureFlightSpeedRate(key, motion)
	case moveTypeRunBack, moveTypeSwimBack, moveTypeFlightBack:
		return s.creatureBackSpeed(key, motion, mtype) / creatureBaseMoveSpeeds[mtype]
	case moveTypeTurnRate, moveTypePitchRate:
		if motion.SpeedBankKnown[mtype] {
			return motion.creatureSpeedBank(mtype) / creatureBaseMoveSpeeds[mtype]
		}
		return 1
	}
	return 1
}

// creatureSpeedAbsolute is Unit::GetSpeed (Unit.cpp:8811-8814).
func (s *Server) creatureSpeedAbsolute(motion *creatureMotion, mtype int) float32 {
	return s.creatureSpeedRate(motion, mtype) * s.creatureSpeedBase(motion, mtype)
}

// setCreatureSpeedRate is Unit::SetSpeedRate (Unit.cpp:8821-8880) for
// creatures, all 9 move types: clamp negative to 0 and store it (a
// stored 0 is a live speed-0 rate, not a clear), then refresh — the
// refresh's bank diff is the no-op-on-unchanged gate and broadcasts
// the matching spline (or player-mover) packet per changed type.
func (s *Server) setCreatureSpeedRate(motion *creatureMotion, mtype int, rate float32) {
	if s == nil || motion == nil || mtype < 0 || mtype >= 9 {
		return
	}
	if rate < 0 {
		rate = 0
	}
	s.motionMu.Lock()
	motion.setScriptSpeedRate(mtype, rate)
	s.motionMu.Unlock()
	s.refreshCreatureRunSpeedMotionFrom(motion, 0, 1<<uint(mtype))
}

// updateCreatureSpeed is Unit::UpdateSpeed (Unit.cpp:8666) for one
// move type: the aura fold recomputes and overwrites any script rate
// for that type. WALK returns early and TURN/PITCH are unsupported in
// C++, so those are no-ops.
func (s *Server) updateCreatureSpeed(motion *creatureMotion, mtype int) {
	if s == nil || motion == nil {
		return
	}
	switch mtype {
	case moveTypeRun, moveTypeRunBack, moveTypeSwim, moveTypeSwimBack, moveTypeFlight, moveTypeFlightBack:
		s.refreshCreatureRunSpeedMotionFrom(motion, 1<<uint(mtype), 1<<uint(mtype))
	}
}

// creatureSplineVelocity mirrors the velocity selection of
// MoveSplineInit::Launch (MoveSplineInit.cpp:106-124): without an explicit
// SetVelocity the spline runs at SelectSpeedType(unit movement flags), and
// the FLYING leg of SelectSpeedType (MoveSplineInit.cpp:30-38) never fires
// for creatures — MOVEMENTFLAG_FLYING is player-only
// (MOVEMENTFLAG_MASK_PLAYER_ONLY, UnitDefines.h:263; "creatures use
// disable_gravity", UnitDefines.h:243), and no code sets it on a creature,
// so a flying creature's waypoint/evade/pursuit/wander spline runs at
// GetSpeed(MOVE_RUN) = template speed_run * 7.0 (8.0 default), not the
// 1.0 * 7.0 flight speed (Creature::Initialize sets the flight rate to
// 1.0, Creature.cpp:532). A script-set MOVE_FLIGHT rate therefore never
// affects a launched spline; the MOVE_RUN rate already folds into
// motion.RunSpeed via SetSpeedRate. The WALKING leg selects MOVE_WALK.
// The SWIMMING leg selects MOVE_SWIM: Unit::UpdateSpeed (Unit.cpp:8694)
// folds only MOD_INCREASE_SWIM_SPEED (58) into the swim rate and then
// multiplies by the template speed_run (banked on BaseRunRate); the 191
// normalization cap, the 33 slow, and the 305 floor ride the same tail
// as RUN. The full fold lives in creatureSwimSpeedRate and is banked on
// motion.SwimSpeed by refreshCreatureRunSpeedMotion; the velocity legs
// below read the bank when it is set.
// AnimationTier (WaypointMovementGenerator.cpp:353-359), which rides
// the wire via broadcastMonsterMoveFlagsInInstance.
// The 0.66 searched-assistance multiplier (MoveSplineInit.cpp:118) is
// applied below: it folds over the selected speed for every spline,
// including swim, exactly like Launch's post-select arm.
func creatureSplineVelocity(motion *creatureMotion, walk bool) float32 {
	var speed float32
	if motion != nil && motion.Swimming {
		// Banked SwimSpeed carries the MOVE_SWIM aura fold
		// (creatureSwimSpeedRate); zero means no refresh has run yet,
		// so fall back to the unfolded template rate.
		if motion.SpeedBankKnown[moveTypeSwim] || motion.SwimSpeed > 0 {
			speed = motion.SwimSpeed
		} else {
			base := float32(1.0)
			if motion.BaseRunRate > 0 {
				base = motion.BaseRunRate
			}
			speed = base * creatureBaseSwimSpeed
		}
	} else if walk || (motion != nil && motion.Walking) {
		speed = motion.Speed
	} else {
		speed = motion.RunSpeed
	}
	if motion != nil && motion.AlreadySearchedAssistance {
		speed *= 0.66
	}
	return speed
}

// creatureSplineVelocityExplicit is the SetWalk(false) twin of
// creatureSplineVelocity (MoveSplineInit::Launch, MoveSplineInit.cpp:106-121):
// args.walk=false clears WALKING from moveFlagsForSpeed, so an explicit
// per-leg walk=false beats the persistent flag in both directions. The
// explicit-SetWalk sites (flee, home, waypoint RUN, chase Run, random
// AlwaysRun, chain walk=false, follow) use this form; Point-backed
// launches keep the inherit form, since Point/MovePoint generators never
// call SetWalk and correctly inherit the persistent flag.
func creatureSplineVelocityExplicit(motion *creatureMotion, walk bool) float32 {
	var speed float32
	if motion != nil && motion.Swimming {
		if motion.SpeedBankKnown[moveTypeSwim] || motion.SwimSpeed > 0 {
			speed = motion.SwimSpeed
		} else {
			base := float32(1.0)
			if motion.BaseRunRate > 0 {
				base = motion.BaseRunRate
			}
			speed = base * creatureBaseSwimSpeed
		}
	} else if walk {
		speed = motion.Speed
	} else {
		speed = motion.RunSpeed
	}
	if motion != nil && motion.AlreadySearchedAssistance {
		speed *= 0.66
	}
	return speed
}

// chaseWalk is the ChaseMovementGenerator walk leg
// (ChaseMovementGenerator.cpp:202-216): AlwaysWalk chases at walk speed,
// CanWalk follows the owner's MOVEMENTFLAG_WALKING (motion.Walking,
// Creature::SetWalk), Run never walks. Pets are excluded in C++
// (!cOwner->IsPet()); Go pets never reach the combat pursuit
// (updatePetMotion owns them), so the exclusion is vacuous here.
func chaseWalk(motion *creatureMotion) bool {
	if motion == nil {
		return false
	}
	switch motion.MoveChase {
	case 2: // AlwaysWalk
		return true
	case 1: // CanWalk
		return motion.Walking
	default:
		return false
	}
}

// chaseRangeBounds is the ChaseMovementGenerator::Update range math
// (ChaseMovementGenerator.cpp:117-120): hitboxSum is both combat
// reaches, meleeRange is the owner's GetMeleeRange twin
// (Unit.cpp:614-618, calcMeleeRange). A script chase carries a
// ChaseRange(dist) (MovementDefines.cpp:25): MinRange is 0 when the
// distance clears CONTACT_DISTANCE, MinTolerance and MaxTolerance are
// the distance itself, MaxRange adds CONTACT_DISTANCE. The plain
// chase has no range: minRange is CONTACT_DISTANCE alone (no hitbox
// added), minTarget is 0 plus hitboxSum, maxRange is the melee range
// (already includes hitboxes), maxTarget is CONTACT_DISTANCE plus
// hitboxSum.
func chaseRangeBounds(scriptChase bool, scriptDist, hitboxSum, meleeRange float32) (minRange, minTarget, maxRange, maxTarget float32) {
	if !scriptChase {
		return 0.5, hitboxSum, meleeRange, 0.5 + hitboxSum
	}
	if scriptDist > 0.5 {
		minRange = hitboxSum
	} else {
		minRange = scriptDist - 0.5 + hitboxSum
	}
	return minRange, scriptDist + hitboxSum, scriptDist + 0.5 + hitboxSum, scriptDist + hitboxSum
}

// chasePositionOkay is the static PositionOkay
// (ChaseMovementGenerator.cpp:42-53): the squared 3D distance
// (GetExactDistSq) sits inside the optional min/max bounds, the fixed
// angle — when present — holds the owner's relative bearing from the
// target inside the ChaseAngle tolerance (pi/4,
// MovementDefines.cpp: ChaseAngle::IsAngleOkay), and the owner has
// line of sight to the target (IsWithinLOSInMap, s.hasLineOfSight).
// A nil bound or angle skips that term, matching C++'s
// Optional<float> / Optional<ChaseAngle>. _movingTowards is constant
// true in this C++ version (ChaseMovementGenerator.h:55 declares the
// default and no site ever assigns it, verified tree-wide), so the
// range-check arm always calls with min absent and max at maxTarget.
func (s *Server) chasePositionOkay(motion *creatureMotion, ox, oy, oz float32, target *playerPos, targetOrient float32, minDist, maxDist, relAngle *float32) bool {
	if motion == nil || target == nil {
		return false
	}
	dx, dy, dz := ox-target.X, oy-target.Y, oz-target.Z
	distSq := dx*dx + dy*dy + dz*dz
	if minDist != nil && distSq < *minDist**minDist {
		return false
	}
	if maxDist != nil && distSq > *maxDist**maxDist {
		return false
	}
	if relAngle != nil {
		rel := normalizeScriptAngle(float32(math.Atan2(float64(oy-target.Y), float64(ox-target.X))) - targetOrient)
		angle := normalizeScriptAngle(*relAngle)
		diff := rel - angle
		if diff < 0 {
			diff = -diff
		}
		if diff > 2*math.Pi-diff {
			diff = 2*math.Pi - diff
		}
		if diff > math.Pi/4 {
			return false
		}
	}
	if s != nil && !s.hasLineOfSight(motion.Map, ox, oy, oz, target.X, target.Y, target.Z) {
		return false
	}
	return true
}

// chaseRangeCheck is the ChaseMovementGenerator range-check arm
// (ChaseMovementGenerator.cpp:124-139): every RANGE_CHECK_INTERVAL
// (100ms, _rangeCheckTimer) the generator asks whether the owner is
// already in range — PositionOkay with the _movingTowards bounds
// (min absent, max maxTarget) and the fixed angle suppressed on a
// mutual chase (:141) — and when INFORM_ENABLED and in range it
// clears the flag, drops the path, clears cannot-reach, stops moving,
// faces the target and informs once. The check runs on the
// interpolated spline position (creatureSplinePosition), so a chaser
// whose victim turns toward it stops its spline early instead of
// riding it to the end; a standing script-chase holder informs on
// first entering range instead of waiting for a spline finalize that
// never comes. The arm never runs while the chase is paused (the
// pause branch at :127-136 returns before the timer), while confused
// (the confused generator owns the slot), or once the inform latch
// is consumed.
func (s *Server) chaseRangeCheck(ctx context.Context, motion *creatureMotion, target *playerPos, victimMotion *creatureMotion, cReach, victimReach, contactDist float32, now time.Time) {
	if s == nil || motion == nil || target == nil || motion.Confused || motion.ChaseInformed {
		return
	}
	if !motion.ChaseRangeCheckAt.IsZero() && now.Before(motion.ChaseRangeCheckAt) {
		return
	}
	// C++ resets the timer whenever it passes, before the PositionOkay
	// test, so the next check lands 100ms out whether this one fires
	// or not.
	motion.ChaseRangeCheckAt = now.Add(100 * time.Millisecond)
	// The pause branch (:127-136) returns before the timer, so the arm
	// is gated on the same predicate: UNIT_STATE_NOT_MOVE (root | stun
	// | died | distracted), IsMovementPreventedByCasting, HasLostTarget
	// (a script chase slot armed on a non-victim), and the ACTIVE-slot
	// PauseMovement hold. Died rides the tick's Health gate and
	// distracted rides DistractedUntil above.
	lostTarget := motion.ScriptChaseTargetGUID != 0 && motion.ScriptChaseTargetGUID != motion.TargetGUID
	if motion.ScriptRooted || motion.ScriptStunned || motion.NoCombatMovement || s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion)) || creatureMovementPreventedByCasting(motion, now) || lostTarget || (motion.MovementPausedSlot == 1 && (motion.MovementPaused || now.Before(motion.MovementPausedUntil))) {
		return
	}
	scriptChase := motion.ScriptChaseTargetGUID != 0 && motion.ScriptChaseTargetGUID == motion.TargetGUID
	_, _, _, maxTarget := chaseRangeBounds(scriptChase, motion.ScriptChaseDist, cReach+victimReach, contactDist)
	targetOrient := float32(0)
	if target.Sess != nil && target.Sess.player != nil {
		targetOrient = target.Sess.player.Orientation
	} else if victimMotion != nil {
		targetOrient = victimMotion.Orientation
	}
	// IsMutualChase (ChaseMovementGenerator.cpp:30-39): the victim's
	// own current generator is a chase targeting the owner. A player
	// victim never runs a chase generator (victimMotion nil), so it
	// never counts as mutual.
	mutualChase := victimMotion != nil && (victimMotion.ScriptChaseTargetGUID == motion.GUID || (victimMotion.InCombat && victimMotion.TargetGUID == motion.GUID))
	var relAngle *float32
	if scriptChase && !mutualChase {
		relAngle = &motion.ScriptChaseAngle
	}
	ox, oy, oz := creatureSplinePosition(motion, now)
	if !s.chasePositionOkay(motion, ox, oy, oz, target, targetOrient, nil, &maxTarget, relAngle) {
		return
	}
	// In range: stop the spline (a no-op standing), clear the
	// cannot-reach flag, face the target once and inform once — the
	// ChaseArrived / ChaseInformed latches are the INFORM_ENABLED
	// twin shared with the landing-gate finalize arm.
	setCreatureCannotReachTarget(motion, false, now)
	if motion.Moving {
		s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.PhaseMask, motion.TransportGUID)
		motion.Moving = false
		motion.MoveEnds = time.Time{}
	}
	if !motion.ChaseArrived {
		motion.ChaseArrived = true
		faceAngle := float32(math.Atan2(float64(target.Y-oy), float64(target.X-ox)))
		if faceAngle < 0 {
			faceAngle += 2 * math.Pi
		}
		motion.Orientation = faceAngle
	}
	if !motion.ChaseInformed {
		motion.ChaseInformed = true
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorChase), uint32(target.GUID))
		s.smartMovementInform(ctx, motion, movementGeneratorChase, uint32(target.GUID))
	}
}

// randomWalk is the RandomMovementGenerator walk leg
// (RandomMovementGenerator.cpp:156-167): AlwaysRun wanders at run speed,
// CanRun follows the owner's walk flag, Walk always walks.
func randomWalk(motion *creatureMotion) bool {
	if motion == nil {
		return true
	}
	switch motion.MoveRandom {
	case 2: // AlwaysRun
		return false
	case 1: // CanRun
		return motion.Walking
	default:
		return true
	}
}

// capSplineVelocity mirrors the client speed cap in MoveSplineInit::Launch
// (MoveSplineInit.cpp:122-123): min(velocity, catmullrom||flying ? 50 :
// max(28, run*4)), applied unconditionally — including explicit SetVelocity
// splines, where the 0.66 searched-assistance multiplier does NOT apply
// (it sits inside the !HasVelocity branch, :106-121). Every launch through
// the choke points below runs the non-flying leg: chain links never set
// flying/cattmullrom (SplineChainMovementGenerator::SendPathSpline sets
// neither), jumps set only Parabolic (MotionMaster::MoveJump), and the one
// SetFly launch — MoveCirclePath's flying branch — takes the
// template-selected velocity, which never exceeds max(28, run*4) (it IS
// the run speed, and 4*run >= run). The cap therefore binds only on
// explicit velocities: a DB chain velocity or a Lua jump speed above
// max(28, run*4). Taxi flights ride their own launch (taxi.go) at
// PLAYER_FLIGHT_SPEED 32, under the flying 50 cap.
func capSplineVelocity(velocity, runSpeed float32) float32 {
	cap := float32(28.0)
	if runSpeed*4 > cap {
		cap = runSpeed * 4
	}
	if velocity > cap {
		return cap
	}
	return velocity
}

// splineDurationMs mirrors MoveSpline's duration computation
// (MoveSpline.cpp:104-114): CommonInitializer starts the clock at
// minimal_duration (1ms) and each segment adds trunc(segLength*1000/velocity).
// Go launches single-segment linear splines, so the duration is
// 1 + trunc(dist*1000/speed); C++ applies no per-generator floor (a
// zero-length spline becomes a 1ms spline, MoveSpline.cpp:145-149).
func splineDurationMs(dist float64, speed float32) uint32 {
	return 1 + uint32(dist*1000/float64(speed))
}

// splinePathLength is the summed segment length of a routed path.
func splinePathLength(path []pathVec) float32 {
	total := float32(0)
	for i := 1; i < len(path); i++ {
		total += path[i].sub(path[i-1]).length()
	}
	return total
}

// splinePathPoint is the point the given distance along a routed path
// (Spline::evaluate_percent on the current segment, MoveSpline.cpp:30-37).
func splinePathPoint(path []pathVec, travelled float32) pathVec {
	if travelled <= 0 {
		return path[0]
	}
	for i := 1; i < len(path); i++ {
		seg := path[i].sub(path[i-1])
		length := seg.length()
		if travelled < length {
			return path[i-1].add(seg.scale(travelled / length))
		}
		travelled -= length
	}
	return path[len(path)-1]
}

// stampCreatureDirectSpline stamps a straight leg that starts at the owner's
// live position (MoveSplineInit::Launch, MoveSplineInit.cpp:60-92) and returns
// that origin and the duration for the packet.
func stampCreatureDirectSpline(motion *creatureMotion, destX, destY, destZ, speed float32, now time.Time) (fromX, fromY, fromZ float32, duration uint32) {
	fromX, fromY, fromZ = creatureSplinePosition(motion, now)
	duration = splineDurationMs(float64(distance3D(fromX, fromY, fromZ, destX, destY, destZ)), speed)
	motion.ScriptMoveFromX, motion.ScriptMoveFromY, motion.ScriptMoveFromZ, motion.ScriptMoveFromKnown = fromX, fromY, fromZ, true
	motion.ScriptMovePath, motion.ScriptMoveParabolicAmp, motion.ScriptMoveFalling = nil, 0, false
	motion.X, motion.Y, motion.Z = destX, destY, destZ
	motion.Moving, motion.MoveVelocity = true, speed
	motion.MoveEnds = now.Add(time.Duration(duration) * time.Millisecond)
	return fromX, fromY, fromZ, duration
}

// creatureSplinePosition is MoveSpline::ComputePosition
// (MoveSpline.cpp:20-60) for the atomic-spline model: the creature's
// position along the in-flight spline at now. The server snaps to the
// launch destination, so the position is recovered from the stamped
// launch origin, the remaining time, and the current velocity: the
// remaining distance is MoveVelocity * time-to-MoveEnds and the
// travelled fraction is 1 - remaining/total, which stays exact across
// PropagateSpeedChange rescales (the rescale rewrites MoveEnds and
// MoveVelocity together, refreshCreatureRunSpeedMotion). The Z leg
// adds the parabolic arc (MoveSpline::computeParabolicElevation,
// MoveSpline.cpp:68-77: 4*amplitude*u*(1-u), peak amplitude at
// mid-flight) when the in-flight spline is a jump/knockback. A
// creature not mid-spline, or one whose leg was launched inline (no
// stamped origin), reads its stored position.
func creatureSplinePosition(motion *creatureMotion, now time.Time) (x, y, z float32) {
	if motion == nil {
		return 0, 0, 0
	}
	x, y, z = motion.X, motion.Y, motion.Z
	if !motion.Moving || !motion.ScriptMoveFromKnown || !now.Before(motion.MoveEnds) {
		return x, y, z
	}
	if n := len(motion.ScriptMovePath); n > 2 && motion.MoveVelocity > 0 && motion.ScriptMovePath[n-1] == (pathVec{x, y, z}) {
		remaining := float32(motion.MoveEnds.Sub(now).Seconds()) * motion.MoveVelocity
		p := splinePathPoint(motion.ScriptMovePath, splinePathLength(motion.ScriptMovePath)-remaining)
		return p.X, p.Y, p.Z
	}
	totalDist := distance3D(motion.ScriptMoveFromX, motion.ScriptMoveFromY, motion.ScriptMoveFromZ, motion.X, motion.Y, motion.Z)
	if totalDist <= 0 || motion.MoveVelocity <= 0 {
		return x, y, z
	}
	if motion.ScriptMoveFalling {
		// MoveSpline::computeFallElevation (MovementUtil.cpp:57-82):
		// the fall accelerates from rest, so the Z profile is not the
		// linear lerp — elapsed time is the total duration less the
		// remaining time, and the fallen distance comes off the launch
		// elevation. X/Y never move on a fall spline.
		totalDur := totalDist / float64(motion.MoveVelocity)
		elapsed := totalDur - float64(motion.MoveEnds.Sub(now))/float64(time.Second)
		if elapsed < 0 {
			elapsed = 0
		}
		return motion.ScriptMoveFromX, motion.ScriptMoveFromY, motion.ScriptMoveFromZ - computeFallElevation(float32(elapsed), false)
	}
	remaining := float64(motion.MoveEnds.Sub(now)) / float64(time.Second) * float64(motion.MoveVelocity)
	u := 1 - remaining/totalDist
	if u < 0 {
		u = 0
	}
	if u > 1 {
		u = 1
	}
	x = motion.ScriptMoveFromX + float32(float64(motion.X-motion.ScriptMoveFromX)*u)
	y = motion.ScriptMoveFromY + float32(float64(motion.Y-motion.ScriptMoveFromY)*u)
	z = motion.ScriptMoveFromZ + float32(float64(motion.Z-motion.ScriptMoveFromZ)*u)
	if motion.ScriptMoveParabolicAmp > 0 {
		z += 4 * motion.ScriptMoveParabolicAmp * float32(u*(1-u))
	}
	return x, y, z
}

// spellHasSpeedAura reports whether the spell carries any effect feeding
// Unit::UpdateSpeed (Unit.cpp:8666) for creatures: MOD_INCREASE_SPEED (31),
// MOD_DECREASE_SPEED (33), MOD_INCREASE_SWIM_SPEED (58),
// MOD_SPEED_ALWAYS (129), MOD_SPEED_NOT_STACK (171), or
// MOD_MINIMUM_SPEED (305).
// spellHasSpeedAura reports whether a spell carries any aura type the
// creature speed folds read: the unmounted run/swim arms (31/33/58/129/
// 171/305), the mounted MOVE_RUN arms (78/32/130/172, Unit::UpdateSpeed
// Unit.cpp:8683-8688 — a mount aura landing or leaving flips the fold
// branch), the 191 normalization cap (Unit.cpp:8763) and the flight
// family 206-211 (Unit.cpp:8702-8730).
func spellHasSpeedAura(spell wotlk.Spell) bool {
	for _, effect := range spell.Effects {
		switch effect.Aura {
		case spellAuraIncreaseSpeed, spellAuraDecreaseSpeed, spellAuraIncreaseSwimSpeed, spellAuraModSpeedAlways, spellAuraModSpeedNotStack, spellAuraMinimumSpeed,
			spellAuraMounted, spellAuraIncreaseMountedSpeed, spellAuraMountedSpeedAlways, spellAuraMountedSpeedNotStack,
			spellAuraUseNormalMovementSpeed, spellAuraIncreaseVehicleFlight, spellAuraMountedFlightSpeed,
			spellAuraIncreaseFlightSpeed, spellAuraMountedFlightSpeedAlways, spellAuraVehicleSpeedAlways, spellAuraFlightSpeedNotStack:
			return true
		}
	}
	return false
}

// creatureAuraAmountsByType collects the live per-effect amounts of one aura
// type across the creature's auras — the raw fold behind
// Unit::GetMaxPositiveAuraModifier / GetMaxNegativeAuraModifier /
// GetTotalAuraModifier (Unit.cpp), read off the stored per-effect amounts.
func (s *Server) creatureAuraAmountsByType(key creatureAuraKey, auraType uint32) []int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return nil
	}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	var out []int32
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != auraType {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			out = append(out, aura.Amounts[index])
		}
	}
	return out
}

// creatureSpeedAlwaysMultiplier mirrors the SPELL_AURA_MOD_SPEED_ALWAYS
// (129) leg of Unit::GetTotalAuraMultiplier (Unit.cpp:4858-4889): AddPct
// per aura — a product — with the same-effect-group highest-only arm
// (SpellMgr::AddSameEffectStackRuleSpellGroups, SpellMgr.cpp:404-435):
// among auras sharing an EXCLUSIVE_SAME_EFFECT group only the highest
// |amount| folds in. The gate reuses the statWinners precedent
// (aura_stats.go): a spell sits in at most one such group per aura type,
// as C++ asserts, and ties resolve to the earliest-applied record
// (Slot order), matching C++'s first-wins replace rule.
func (s *Server) creatureSpeedAlwaysMultiplier(key creatureAuraKey) float32 {
	return s.creatureSpeedAlwaysMultiplierFor(key, spellAuraModSpeedAlways)
}

// creatureSpeedAlwaysMultiplierFor is creatureSpeedAlwaysMultiplier for one
// always-multiplier aura type: 129 unmounted, 130 mounted (Unit.cpp:8686,
// same GetTotalAuraMultiplier leg, same same-effect-group gate).
func (s *Server) creatureSpeedAlwaysMultiplierFor(key creatureAuraKey, auraType uint32) float32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 1
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	sort.Slice(copies, func(i, j int) bool {
		if copies[i] == nil || copies[j] == nil {
			return copies[j] == nil
		}
		return copies[i].Slot < copies[j].Slot
	})
	var cands []statCandidate
	for order, aura := range copies {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != auraType {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			cands = append(cands, statCandidate{order: order, spellID: aura.SpellID, effectIndex: index, amount: aura.Amounts[index], firstRank: s.spellFirstRank(aura.SpellID)})
		}
	}
	mult := float32(1.0)
	for _, w := range statWinners(cands, s.petAuraStackGroups()) {
		mult *= 1 + float32(w.amount)/100
	}
	return mult
}

// creatureTotalAuraModifierFor is Unit::GetTotalAuraModifier
// (Unit.cpp:4831-4856) for one aura type on a creature: the sum over
// same-effect-group winners (highest |amount| per group), not a raw
// sum of every live effect.
func (s *Server) creatureTotalAuraModifierFor(key creatureAuraKey, auraType uint32) int32 {
	if s == nil || key.GUID == 0 || s.Data == nil {
		return 0
	}
	s.auraMu.Lock()
	auras := s.activeCreatureAuras[key]
	copies := make([]*activeAura, 0, len(auras))
	for _, aura := range auras {
		copies = append(copies, aura)
	}
	s.auraMu.Unlock()
	sort.Slice(copies, func(i, j int) bool {
		if copies[i] == nil || copies[j] == nil {
			return copies[j] == nil
		}
		return copies[i].Slot < copies[j].Slot
	})
	var cands []statCandidate
	for order, aura := range copies {
		if aura == nil || aura.Stopped {
			continue
		}
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Aura != auraType {
				continue
			}
			if index >= len(aura.Amounts) || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			cands = append(cands, statCandidate{order: order, spellID: aura.SpellID, effectIndex: index, amount: aura.Amounts[index], firstRank: s.spellFirstRank(aura.SpellID)})
		}
	}
	var total int32
	for _, w := range statWinners(cands, s.petAuraStackGroups()) {
		total += w.amount
	}
	return total
}

// creatureIsMounted mirrors the IsMounted() gate of Unit::UpdateSpeed's
// MOVE_RUN mounted branch (Unit.cpp:8683, Unit.h:932 UNIT_FLAG_MOUNT):
// the live flag mirror on the motion (set by the addon seed at spawn,
// the Lua Mount bridge and the SetFlag twin, read by the IsMounted
// bridge), or a live SPELL_AURA_MOUNTED (78) aura — C++ HandleAuraMounted sets the
// flag on apply, and the aura fallback covers the creature apply path
// if it has not mirrored it yet. Unit::Mount (Unit.cpp:8310-8318)
// writes the display AND the flag, so an addon-mounted creature
// carries the flag from spawn.
func (s *Server) creatureIsMounted(key creatureAuraKey, motion *creatureMotion) bool {
	if motion != nil && motion.UnitFlags&0x08000000 != 0 {
		return true
	}
	return len(s.creatureAuraAmountsByType(key, spellAuraMounted)) > 0
}

// creatureMinSpeedBase is the MOD_MINIMUM_SPEED (305) floor base in
// Unit::UpdateSpeed (Unit.cpp:8795-8806): 1.0f unless the unit is a
// non-player-owned, non-hunter-pet creature, which uses the template
// speed_run. GetOwnerGUID is UNIT_FIELD_SUMMONEDBY (Unit.h:1147), which
// charm never touches — so a charmed unit keeps its pre-charm owner
// (motion.CharmOwnerGUID), while Go's OwnerGUID is overwritten with the
// charmer on charm. The player-owner test is the GUID type
// (ObjectGuid::IsPlayer — HighGuid::Player, zero high word,
// procActorIsPlayerGUID), not session resolvability: a player-owned pet
// whose owner is offline still floors at 1.0, where the old live-session
// check wrongly returned the template speed_run.
func (s *Server) creatureMinSpeedBase(motion *creatureMotion, base float32) float32 {
	if motion == nil {
		return base
	}
	if motion.PetType == petTypeHunter {
		return 1.0
	}
	ownerGUID := motion.OwnerGUID
	if motion.Charmed {
		ownerGUID = motion.CharmOwnerGUID
	}
	if procActorIsPlayerGUID(ownerGUID) {
		return 1.0
	}
	return base
}

// creatureRunSpeedRate mirrors the MOVE_RUN arm of Unit::UpdateSpeed
// (Unit.cpp:8666-8809) for AI-driven creatures: main_speed_mod is the
// strongest MOD_INCREASE_SPEED (31); the rate starts at
// max(1+strongest MOD_SPEED_NOT_STACK (171), product MOD_SPEED_ALWAYS
// (129), same-effect-group gated); the strongest MOD_DECREASE_SPEED (33)
// applies after; the
// MOD_MINIMUM_SPEED (305) floor rides the template base rate — except
// for player-owned and hunter pets, where the floor base is 1.0
// (creatureMinSpeedBase, Unit.cpp:8795-8806). Mounted
// creatures take the mounted branch instead (Unit.cpp:8683-8688):
// strongest MOD_INCREASE_MOUNTED_SPEED (32), product
// MOD_MOUNTED_SPEED_ALWAYS (130, same-effect-group gated), strongest
// MOD_MOUNTED_SPEED_NOT_STACK (172) — the 191 cap, minion borrow, 33
// slow and 305 floor below stay shared. The creature
// template speed_run (banked on BaseRunRate) multiplies the rate, matching
// the `speed *= ToCreature()->GetCreatureTemplate()->speed_run` leg.
// MOVE_WALK returns early in C++ so walk is untouched; MOVE_SWIM folds
// in creatureSwimSpeedRate (banked on motion.SwimSpeed); MOVE_FLIGHT folds
// in creatureFlightSpeedRate (read live by GetSpeed(6); the refresh banks
// it on motion.FlightSpeed for the SMSG_SPLINE_SET_FLIGHT_SPEED gate, but
// no spline selects it); the minion follow catch-up arm rides
// minionFollowBorrow below.
func (s *Server) creatureRunSpeedRate(key creatureAuraKey, motion *creatureMotion) float32 {
	// A script-set rate replaces the aura fold outright: C++ keeps a
	// single m_speed_rate[MOVE_RUN] slot that SetSpeedRate writes raw and
	// UpdateSpeed recomputes from auras — the aura-driven refresh
	// (refreshCreatureRunSpeed) clears the slot first, the script-set
	// and idle-sweep refreshes keep it.
	if motion != nil {
		if rate, known := motion.scriptSpeedRate(moveTypeRun); known {
			return rate
		}
	}
	base := float32(1.0)
	if motion != nil && motion.BaseRunRate > 0 {
		base = motion.BaseRunRate
	}
	var mainMod int32
	mainAura, stackAura, nonStackAura := spellAuraIncreaseSpeed, spellAuraModSpeedAlways, spellAuraModSpeedNotStack
	if s.creatureIsMounted(key, motion) {
		mainAura, stackAura, nonStackAura = spellAuraIncreaseMountedSpeed, spellAuraMountedSpeedAlways, spellAuraMountedSpeedNotStack
	}
	for _, a := range s.creatureAuraAmountsByType(key, mainAura) {
		if a > mainMod {
			mainMod = a
		}
	}
	// GetTotalAuraMultiplier (Unit.cpp:4858-4889): AddPct per aura, a
	// product — not a sum — with the same-effect-group highest-only arm
	// folded in by creatureSpeedAlwaysMultiplier.
	stack := s.creatureSpeedAlwaysMultiplierFor(key, stackAura)
	nonStack := float32(1.0)
	for _, a := range s.creatureAuraAmountsByType(key, nonStackAura) {
		if v := float32(1.0) + float32(a)/100; v > nonStack {
			nonStack = v
		}
	}
	rate := nonStack
	if stack > rate {
		rate = stack
	}
	if mainMod > 0 {
		rate *= 1 + float32(mainMod)/100
	}
	rate *= base
	// Unit::UpdateSpeed MOVE_RUN (Unit.cpp:8755-8772): a 191
	// SPELL_AURA_USE_NORMAL_MOVEMENT_SPEED aura caps the rate at
	// normalization / baseMoveSpeed[MOVE_RUN] (creatureBaseRunSpeed 7.0),
	// unless the template MechanicImmuneMask carries SNARE (11) or DAZE
	// (27) immunity — bits (mech-1), i.e. 10 and 26.
	if motion != nil && motionTemplateMechanicImmuneMask(motion)&(1<<10|1<<26) == 0 {
		var norm int32
		for _, a := range s.creatureAuraAmountsByType(key, spellAuraUseNormalMovementSpeed) {
			if a > norm {
				norm = a
			}
		}
		if norm > 0 {
			if maxRate := float32(norm) / creatureBaseRunSpeed; rate > maxRate {
				rate = maxRate
			}
		}
	}
	var slow int32
	rate = s.minionFollowBorrow(rate, motion, false, false)
	for _, a := range s.creatureAuraAmountsByType(key, spellAuraDecreaseSpeed) {
		if a < slow {
			slow = a
		}
	}
	if slow < 0 {
		rate *= 1 + float32(slow)/100
	}
	var minMod int32
	for _, a := range s.creatureAuraAmountsByType(key, spellAuraMinimumSpeed) {
		if a > minMod {
			minMod = a
		}
	}
	if minMod > 0 {
		if minSpeed := s.creatureMinSpeedBase(motion, base) * float32(minMod) / 100; rate < minSpeed {
			rate = minSpeed
		}
	}
	if rate < 0 {
		rate = 0
	}
	return rate
}

// motionTemplateMechanicImmuneMask is the motion's template
// MechanicImmuneMask as Creature::LoadTemplateImmunities
// (Creature.cpp:2279-2313) leaves it in m_spellImmune: hunter pets
// inherit no template immunities (:2293), so their seated template
// mask reads as zero for the Unit::UpdateSpeed 191-cap gate.
func motionTemplateMechanicImmuneMask(motion *creatureMotion) uint32 {
	if motion == nil || (motion.OwnerGUID != 0 && motion.PetType == petTypeHunter) {
		return 0
	}
	return motion.MechanicImmuneMask
}

// creatureSwimSpeedRate mirrors the MOVE_SWIM arm of Unit::UpdateSpeed
// (Unit.cpp:8694-8700, 8744-8772, 8795-8810) for AI-driven creatures:
// strongest MOD_INCREASE_SWIM_SPEED (58) as the main mod, the template
// speed_run (BaseRunRate) multiplier, the 191 normalization cap against
// baseMoveSpeed[MOVE_SWIM] (4.722222) unless the template is SNARE/DAZE
// immune, then the shared tail — strongest MOD_DECREASE_SPEED (33) and
// the MOD_MINIMUM_SPEED (305) floor. The result is a rate; multiply by
// creatureBaseSwimSpeed for yd/s, as refreshCreatureRunSpeedMotion does.
func (s *Server) creatureSwimSpeedRate(key creatureAuraKey, motion *creatureMotion) float32 {
	if motion != nil {
		if rate, known := motion.scriptSpeedRate(moveTypeSwim); known {
			return rate
		}
	}
	base := float32(1.0)
	if motion != nil && motion.BaseRunRate > 0 {
		base = motion.BaseRunRate
	}
	var mainMod int32
	for _, a := range s.creatureAuraAmountsByType(key, spellAuraIncreaseSwimSpeed) {
		if a > mainMod {
			mainMod = a
		}
	}
	rate := float32(1.0)
	if mainMod > 0 {
		rate *= 1 + float32(mainMod)/100
	}
	rate *= base
	if motion != nil && motionTemplateMechanicImmuneMask(motion)&(1<<10|1<<26) == 0 {
		var norm int32
		for _, a := range s.creatureAuraAmountsByType(key, spellAuraUseNormalMovementSpeed) {
			if a > norm {
				norm = a
			}
		}
		if norm > 0 {
			if maxRate := float32(norm) / creatureBaseSwimSpeed; rate > maxRate {
				rate = maxRate
			}
		}
	}
	rate = s.minionFollowBorrow(rate, motion, true, false)
	var slow int32
	for _, a := range s.creatureAuraAmountsByType(key, spellAuraDecreaseSpeed) {
		if a < slow {
			slow = a
		}
	}
	if slow < 0 {
		rate *= 1 + float32(slow)/100
	}
	var minMod int32
	for _, a := range s.creatureAuraAmountsByType(key, spellAuraMinimumSpeed) {
		if a > minMod {
			minMod = a
		}
	}
	if minMod > 0 {
		if minSpeed := s.creatureMinSpeedBase(motion, base) * float32(minMod) / 100; rate < minSpeed {
			rate = minSpeed
		}
	}
	if rate < 0 {
		rate = 0
	}
	return rate
}

// creatureFlightSpeedRate mirrors the MOVE_FLIGHT arm of Unit::UpdateSpeed
// (Unit.cpp:8700-8726, 8744-8810) for AI-driven creatures: a
// player-controlled creature takes the strongest
// MOD_INCREASE_VEHICLE_FLIGHT_SPEED (206) of itself and its charmer with
// the MOD_VEHICLE_SPEED_ALWAYS (210) stack; mounted takes strongest
// MOD_INCREASE_MOUNTED_FLIGHT_SPEED (207) as the main mod with the
// product MOD_MOUNTED_FLIGHT_SPEED_ALWAYS (209, same-effect-group gated);
// other unmounted creatures sum
// MOD_INCREASE_FLIGHT_SPEED (208) + MOD_INCREASE_VEHICLE_FLIGHT_SPEED
// (206); both add strongest MOD_FLIGHT_SPEED_NOT_STACK (211) / 100 to the
// non-stack bonus; the rate is max(non-stack, stack) with the main mod
// folded in, times the template speed_run (BaseRunRate), then the shared
// tail — the 191 normalization cap against baseMoveSpeed[MOVE_FLIGHT]
// (creatureBaseFlightSpeed 7.0) unless the template is SNARE/DAZE immune,
// strongest MOD_DECREASE_SPEED (33), the MOD_MINIMUM_SPEED (305) floor. A
// script-set rate replaces the aura fold outright, as in
// creatureRunSpeedRate. The result is a rate; multiply by
// creatureBaseFlightSpeed for yd/s, as GetSpeed(6) does. The minion follow
// borrow (Unit.cpp:8774-8788) applies after the 191 cap and before the
// slow/min tail, as in the RUN and SWIM folds: a player owner reads
// speeds[MOVE_FLIGHT] / creatureBaseFlightSpeed, a creature owner its
// live creatureFlightSpeedRate — the motion.FlightSpeed bank is written
// only by the refresh for its broadcast gate (0 until the first refresh)
// and is not a rate the fold can trust, unlike banked RunSpeed/SwimSpeed,
// so the owner leg recurses through the depth-capped variant below (cap
// 2 borrow hops; C++ never recurses because GetSpeedRate reads banked
// rates).
// creatureCharmerVehicleFlightMod is the GetCharmer() half of the
// player-controlled vehicle-flight arm (Unit.cpp:8719-8722): the charmer's
// strongest MOD_INCREASE_VEHICLE_FLIGHT_SPEED (206) mod. The charmer is a
// player session (maxPositiveAuraModifier, the GetMaxPositiveAuraModifier
// twin) or a creature motion (same creature-side fold); no charmer, or a
// charmer with no 206 aura, contributes 0.
func (s *Server) creatureCharmerVehicleFlightMod(motion *creatureMotion) int32 {
	if s == nil || motion == nil || motion.CharmerGUID == 0 {
		return 0
	}
	if sess := s.findSessionByGUID(motion.CharmerGUID); sess != nil {
		return sess.maxPositiveAuraModifier(spellAuraIncreaseVehicleFlight)
	}
	if charmer := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.CharmerGUID); charmer != nil {
		var mod int32
		for _, a := range s.creatureAuraAmountsByType(creatureAuraKeyForMotion(charmer), spellAuraIncreaseVehicleFlight) {
			if a > mod {
				mod = a
			}
		}
		return mod
	}
	return 0
}

func (s *Server) creatureFlightSpeedRate(key creatureAuraKey, motion *creatureMotion) float32 {
	return s.creatureFlightSpeedRateDepth(key, motion, 0)
}

// creatureFlightSpeedRateDepth is creatureFlightSpeedRate with the borrow
// depth threaded through: depth counts minion-follow borrow hops already
// taken, so a minion whose owner is itself a minion borrows at most 2
// hops before the borrow leg is skipped (the owner rate is then the plain
// aura fold). C++ needs no such cap — GetSpeedRate reads banked rates —
// but the Go creature-owner leg reads the live rate, which would recurse
// without it.
func (s *Server) creatureFlightSpeedRateDepth(key creatureAuraKey, motion *creatureMotion, depth int) float32 {
	if motion != nil {
		if rate, known := motion.scriptSpeedRate(moveTypeFlight); known {
			return rate
		}
	}
	base := float32(1.0)
	if motion != nil && motion.BaseRunRate > 0 {
		base = motion.BaseRunRate
	}
	var mainMod int32
	var stack float32 = 1.0
	if motion != nil && creatureIsPlayerControlled(motion) {
		// Unit::UpdateSpeed MOVE_FLIGHT (Unit.cpp:8704,8711-8727): a
		// player-controlled creature uses the strongest
		// MOD_INCREASE_VEHICLE_FLIGHT_SPEED (206) of itself and its
		// charmer, with the MOD_VEHICLE_SPEED_ALWAYS (210) stack —
		// no 208 sum, no 209 stack.
		for _, a := range s.creatureAuraAmountsByType(key, spellAuraIncreaseVehicleFlight) {
			if a > mainMod {
				mainMod = a
			}
		}
		if ownerMod := s.creatureCharmerVehicleFlightMod(motion); ownerMod > mainMod {
			mainMod = ownerMod
		}
		stack = s.creatureSpeedAlwaysMultiplierFor(key, spellAuraVehicleSpeedAlways)
	} else if s.creatureIsMounted(key, motion) {
		for _, a := range s.creatureAuraAmountsByType(key, spellAuraMountedFlightSpeed) {
			if a > mainMod {
				mainMod = a
			}
		}
		stack = s.creatureSpeedAlwaysMultiplierFor(key, spellAuraMountedFlightSpeedAlways)
	} else {
		// GetTotalAuraModifier(208) + GetTotalAuraModifier(206)
		// (Unit.cpp:8726): each type folds through the same-effect-group
		// winner rule, not a raw sum.
		mainMod = s.creatureTotalAuraModifierFor(key, spellAuraIncreaseFlightSpeed) +
			s.creatureTotalAuraModifierFor(key, spellAuraIncreaseVehicleFlight)
	}
	nonStack := float32(1.0)
	for _, a := range s.creatureAuraAmountsByType(key, spellAuraFlightSpeedNotStack) {
		if v := float32(1.0) + float32(a)/100; v > nonStack {
			nonStack = v
		}
	}
	rate := nonStack
	if stack > rate {
		rate = stack
	}
	if mainMod != 0 {
		rate *= 1 + float32(mainMod)/100
	}
	rate *= base
	if motion != nil && motionTemplateMechanicImmuneMask(motion)&(1<<10|1<<26) == 0 {
		var norm int32
		for _, a := range s.creatureAuraAmountsByType(key, spellAuraUseNormalMovementSpeed) {
			if a > norm {
				norm = a
			}
		}
		if norm > 0 {
			if maxRate := float32(norm) / creatureBaseFlightSpeed; rate > maxRate {
				rate = maxRate
			}
		}
	}
	// Unit::UpdateSpeed minion follow arm (Unit.cpp:8774-8788), after the
	// 191 cap and before the slow/min tail, as in the RUN and SWIM folds.
	// Skipped past the depth cap: the owner leg below already consumed
	// the allowed borrow hops.
	if depth < 2 {
		rate = s.minionFollowBorrowDepth(rate, motion, false, true, depth)
	}
	var slow int32
	for _, a := range s.creatureAuraAmountsByType(key, spellAuraDecreaseSpeed) {
		if a < slow {
			slow = a
		}
	}
	if slow < 0 {
		rate *= 1 + float32(slow)/100
	}
	var minMod int32
	for _, a := range s.creatureAuraAmountsByType(key, spellAuraMinimumSpeed) {
		if a > minMod {
			minMod = a
		}
	}
	if minMod > 0 {
		if minSpeed := s.creatureMinSpeedBase(motion, base) * float32(minMod) / 100; rate < minSpeed {
			rate = minSpeed
		}
	}
	if rate < 0 {
		rate = 0
	}
	return rate
}

// minionFollowBorrow is the Unit::UpdateSpeed minion follow arm
// (Unit.cpp:8774-8788), shared by the RUN, SWIM, and FLIGHT folds: an
// out-of-combat minion in FOLLOW whose followed target is its owner (also
// out of combat) borrows the owner's rate for the move type when its own
// rate is lower or it is within 10 yd, scaled by
// clamp(0.75+(dist-PET_FOLLOW_DIST)*0.05, 1, 1.3). The FOLLOW slot in Go
// is ScriptFollowTargetGUID (stepScriptFollow / pet follow). The arm sits
// after the 191 cap and before the slow/min tail in C++, and so it does
// here — callers pass the post-cap rate. Exactly one of swim/flight may
// be set; neither means MOVE_RUN. depth counts borrow hops already taken
// and is threaded to the owner leg so the FLIGHT recursion (a creature
// owner has no banked flight rate) terminates — see
// creatureFlightSpeedRateDepth.
func (s *Server) minionFollowBorrow(rate float32, motion *creatureMotion, swim, flight bool) float32 {
	return s.minionFollowBorrowDepth(rate, motion, swim, flight, 0)
}

func (s *Server) minionFollowBorrowDepth(rate float32, motion *creatureMotion, swim, flight bool, depth int) float32 {
	// The FOLLOW slot is ScriptFollowTargetGUID (stepScriptFollow, armed
	// by .npc follow / DB followGUID spawns) or, for pets, PetCommandFollow
	// (updatePetMotion follows the owner under that command with no
	// ScriptFollowTargetGUID armed).
	if motion == nil || !motion.IsMinion || motion.InCombat || motion.OwnerGUID == 0 || (motion.ScriptFollowTargetGUID != motion.OwnerGUID && motion.PetCommand != PetCommandFollow) {
		return rate
	}
	ownerRate, ownerDist, ownerReach, ownerInCombat, ok := s.minionFollowOwnerRateDepth(motion, swim, flight, depth)
	if !ok || ownerInCombat {
		return rate
	}
	// Unit::UpdateSpeed (Unit.cpp:8784-8787): the raise-if only decides
	// whether the owner's rate replaces the minion's; the distance
	// factor multiplies after it either way. The raise leg is
	// IsWithinDist3d(followed, 10) (Object.cpp:1218: own reach only,
	// strict) and the factor reads GetDistance(followed)
	// (Object.cpp:1169: both reaches, clamped).
	if rate < ownerRate || float64(ownerDist) < 10.0+float64(motion.CombatReach) {
		rate = ownerRate
	}
	factor := float32(0.75 + (float32(adjustedDistance3D(float64(ownerDist), float64(motion.CombatReach), float64(ownerReach)))-petFollowDistanceDBC)*0.05)
	if factor < 1 {
		factor = 1
	}
	if factor > 1.3 {
		factor = 1.3
	}
	return rate * factor
}

// minionFollowBorrowBack is the back-type leg of the minion follow
// borrow: the owner rate is GetSpeedRate(back type) — a player owner
// reads movementSpeeds, a creature owner its own back fold (depth
// capped like the flight borrow).
func (s *Server) minionFollowBorrowBack(rate float32, motion *creatureMotion, moveType, depth int) float32 {
	if motion == nil || !motion.IsMinion || motion.InCombat || motion.OwnerGUID == 0 || depth > 2 ||
		(motion.ScriptFollowTargetGUID != motion.OwnerGUID && motion.PetCommand != PetCommandFollow) {
		return rate
	}
	var ownerRate, ownerDist, ownerReach float32
	var ownerInCombat, ok bool
	if sess := s.findSessionByGUID(motion.OwnerGUID); sess != nil && sess.player != nil {
		ownerRate = sess.movementSpeeds()[moveType] / creatureBaseMoveSpeeds[moveType]
		ownerDist = float32(distance3D(motion.X, motion.Y, motion.Z, sess.player.X, sess.player.Y, sess.player.Z))
		ownerReach = sess.player.CombatReach
		ownerInCombat = sess.player.UnitFlags&unitFlagInCombat != 0
		ok = true
	} else if cm := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.OwnerGUID); cm != nil {
		ownerRate = s.creatureBackSpeedDepth(creatureAuraKeyForMotion(cm), cm, moveType, depth+1) / creatureBaseMoveSpeeds[moveType]
		ownerDist = float32(distance3D(motion.X, motion.Y, motion.Z, cm.X, cm.Y, cm.Z))
		ownerReach = cm.CombatReach
		ownerInCombat = cm.InCombat
		ok = true
	}
	if !ok || ownerInCombat {
		return rate
	}
	if rate < ownerRate || float64(ownerDist) < 10.0+float64(motion.CombatReach) {
		rate = ownerRate
	}
	factor := float32(0.75 + (float32(adjustedDistance3D(float64(ownerDist), float64(motion.CombatReach), float64(ownerReach)))-petFollowDistanceDBC)*0.05)
	if factor < 1 {
		factor = 1
	}
	if factor > 1.3 {
		factor = 1.3
	}
	return rate * factor
}

// minionFollowOwnerRate resolves the followed owner's speed rate, distance,
// and combat state for the UpdateSpeed borrow: a player owner reads the
// session's live speed and UNIT_FLAG_IN_COMBAT, a creature owner its
// banked RunSpeed/SwimSpeed and motion.InCombat. Rates are GetSpeedRate
// values — yd/s divided by the move type's base speed. The FLIGHT leg
// has no banked owner rate the fold can trust (motion.FlightSpeed is
// written only by the refresh for its broadcast gate, 0 until the first
// refresh), so a creature owner reads its live
// creatureFlightSpeedRateDepth at depth+1 — the depth cap in that
// function bounds the recursion to 2 borrow hops. A player owner reads
// speeds[MOVE_FLIGHT] / creatureBaseFlightSpeed (movementSpeeds() already
// folds mountedFlightSpeed).
func (s *Server) minionFollowOwnerRate(motion *creatureMotion, swim, flight bool) (rate, dist, reach float32, inCombat, ok bool) {
	return s.minionFollowOwnerRateDepth(motion, swim, flight, 0)
}

func (s *Server) minionFollowOwnerRateDepth(motion *creatureMotion, swim, flight bool, depth int) (rate, dist, reach float32, inCombat, ok bool) {
	if s == nil || motion == nil || motion.OwnerGUID == 0 {
		return 0, 0, 0, false, false
	}
	if sess := s.findSessionByGUID(motion.OwnerGUID); sess != nil && sess.player != nil {
		speeds := sess.movementSpeeds()
		if flight {
			rate = speeds[moveTypeFlight] / creatureBaseFlightSpeed
		} else if swim {
			rate = speeds[moveTypeSwim] / creatureBaseSwimSpeed
		} else {
			rate = speeds[moveTypeRun] / creatureBaseRunSpeed
		}
		return rate, float32(distance3D(motion.X, motion.Y, motion.Z, sess.player.X, sess.player.Y, sess.player.Z)), sess.player.CombatReach, sess.player.UnitFlags&unitFlagInCombat != 0, true
	}
	if cm := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.OwnerGUID); cm != nil {
		if flight {
			rate = s.creatureFlightSpeedRateDepth(creatureAuraKeyForMotion(cm), cm, depth+1)
		} else if swim {
			speed := cm.SwimSpeed
			if speed <= 0 && !cm.SpeedBankKnown[moveTypeSwim] {
				base := float32(1.0)
				if cm.BaseRunRate > 0 {
					base = cm.BaseRunRate
				}
				speed = base * creatureBaseSwimSpeed
			}
			rate = speed / creatureBaseSwimSpeed
		} else {
			rate = cm.RunSpeed / creatureBaseRunSpeed
		}
		return rate, float32(distance3D(motion.X, motion.Y, motion.Z, cm.X, cm.Y, cm.Z)), cm.CombatReach, cm.InCombat, true
	}
	return 0, 0, 0, false, false
}

// refreshCreatureRunSpeed is the aura-driven Unit::UpdateSpeed twin:
// the fold overwrites script rates for the UpdateSpeed-supported types
// (speedClearUpdateSpeed) before recomputing, exactly as C++
// UpdateSpeed ends in SetSpeedRate over the single m_speed_rate slot.
func (s *Server) refreshCreatureRunSpeed(key creatureAuraKey, guid uint64) {
	s.refreshCreatureSpeedMask(key, guid, speedClearUpdateSpeed)
}

// refreshCreatureSpeedMask is refreshCreatureRunSpeed for an explicit
// UpdateSpeed type mask (the per-handler masks of
// speedAuraMoveMask): only masked types recompute, clear their
// script slot, and broadcast.
func (s *Server) refreshCreatureSpeedMask(key creatureAuraKey, guid uint64, mask uint16) {
	if s == nil || guid == 0 || mask == 0 {
		return
	}
	motion := s.findCreatureMotion(key.Map, key.InstanceID, guid)
	if motion == nil {
		return
	}
	s.refreshCreatureRunSpeedMotionFrom(motion, mask, mask)
}

// speedAuraMoveMask is the UpdateSpeed type set each speed-aura
// handler recomputes (SpellAuraEffects.cpp handler table + bodies
// :3012-3097): 31/32/129/130/171/172/305 -> RUN, 58 -> SWIM,
// 206-211 -> FLIGHT, 191 -> RUN/SWIM/FLIGHT, 33 -> all six. The
// mounted aura (78) itself recomputes nothing (HandleAuraMounted
// :2579); mount spells carry 32/207 for the speed legs.
func speedAuraMoveMask(spell wotlk.Spell) uint16 {
	var mask uint16
	for _, effect := range spell.Effects {
		switch effect.Aura {
		case spellAuraIncreaseSpeed, spellAuraIncreaseMountedSpeed, spellAuraModSpeedAlways,
			spellAuraMountedSpeedAlways, spellAuraModSpeedNotStack, spellAuraMountedSpeedNotStack,
			spellAuraMinimumSpeed:
			mask |= 1 << moveTypeRun
		case spellAuraDecreaseSpeed:
			mask |= speedClearUpdateSpeed
		case spellAuraIncreaseSwimSpeed:
			mask |= 1 << moveTypeSwim
		case spellAuraUseNormalMovementSpeed:
			mask |= 1<<moveTypeRun | 1<<moveTypeSwim | 1<<moveTypeFlight
		case spellAuraIncreaseVehicleFlight, spellAuraMountedFlightSpeed, spellAuraIncreaseFlightSpeed,
			spellAuraMountedFlightSpeedAlways, spellAuraVehicleSpeedAlways, spellAuraFlightSpeedNotStack:
			mask |= 1 << moveTypeFlight
		}
	}
	return mask
}

// pauseCreatureMovement is Unit::PauseMovement (Unit.cpp:10514-10524):
// slot >= 2 is invalid and no-ops (IsInvalidMovementSlot); otherwise the
// slot's generator pauses — timer > 0 until now+timer (TIMED_PAUSED),
// timer 0 indefinitely (PAUSED) — and a forced pause stops the current
// spline only when the paused slot is the current slot
// (MotionMaster::GetCurrentSlot: ACTIVE while chase/follow/evade/flee/
// confused or an in-flight script spline runs, else DEFAULT). Random
// generators overwrite a running pause with the new timer
// (RandomMovementGenerator::Pause); Waypoint generators no-op a timed
// re-pause while PAUSED (WaypointMovementGenerator::Pause) — Go keeps no
// per-generator model, so the Random overwrite is the shared behaviour.
func (s *Server) pauseCreatureMovement(motion *creatureMotion, timer uint32, slot uint8, forced bool) {
	if s == nil || motion == nil || slot >= 2 {
		return
	}
	now := time.Now()
	s.motionMu.Lock()
	motion.MovementPausedSlot = slot
	if timer == 0 {
		motion.MovementPaused = true
		motion.MovementPausedUntil = time.Time{}
	} else {
		motion.MovementPausedUntil = now.Add(time.Duration(timer) * time.Millisecond)
		motion.MovementPaused = false
	}
	stop := false
	var stopMap, stopInstance uint32
	var stopGUID, stopTransport uint64
	var stopX, stopY, stopZ float32
	var stopPhase uint32
	if forced {
		active := motion.ScriptChaseTargetGUID != 0 || motion.ScriptFollowTargetGUID != 0 || motion.Evading || motion.Fleeing || motion.Confused || (motion.Moving && now.Before(motion.MoveEnds) && motion.ScriptMoveType != 0)
		currentSlot := uint32(0)
		if active {
			currentSlot = 1
		}
		if uint32(slot) == currentSlot && motion.Moving {
			// The forced leg is a full StopMoving (Unit.cpp:10522-10523):
			// snap to the interpolated spline point and broadcast the
			// MonsterMoveStop, not a silent Moving=false at destination.
			stopX, stopY, stopZ = creatureSplinePosition(motion, now)
			motion.X, motion.Y, motion.Z = stopX, stopY, stopZ
			motion.Moving = false
			motion.MoveEnds = time.Time{}
			motion.ScriptUnitState &^= unitStateRoamingMove | unitStateConfusedMove | unitStateFleeingMove | unitStateChaseMove | unitStateFollowMove | unitStateFollowFormationMove
			stopMap, stopInstance, stopGUID = motion.Map, motion.InstanceID, motion.GUID
			stopPhase, stopTransport = motion.PhaseMask, motion.TransportGUID
			stop = true
		}
	}
	s.motionMu.Unlock()
	if stop {
		s.broadcastMonsterMoveStopInInstance(stopMap, stopInstance, stopGUID, stopX, stopY, stopZ, stopPhase, stopTransport)
	}
}

// resumeCreatureMovement is Unit::ResumeMovement (Unit.cpp:10526-10533)
// over MovementGenerator::Resume (Random/Waypoint): slot >= 2 no-ops;
// the PAUSED latch clears, and an override timer re-arms the timed pause
// until now+timer — a timed pause with no override runs out on its own
// clock, matching the C++ _timer/_nextMoveTime behaviour.
func (s *Server) resumeCreatureMovement(motion *creatureMotion, timer uint32, slot uint8) {
	if s == nil || motion == nil || slot >= 2 {
		return
	}
	s.motionMu.Lock()
	// Resume touches only that slot's generator (Unit.cpp:10530-10532):
	// resuming the other slot must not clear this slot's pause.
	if slot != motion.MovementPausedSlot {
		s.motionMu.Unlock()
		return
	}
	motion.MovementPaused = false
	if timer > 0 {
		motion.MovementPausedUntil = time.Now().Add(time.Duration(timer) * time.Millisecond)
	}
	s.motionMu.Unlock()
}

// sendMovementFlagUpdate is Unit::SendMovementFlagUpdate
// (Unit.cpp:10535-10539): BuildHeartBeatMsg (Object.cpp:1801-1806) —
// MSG_MOVE_HEARTBEAT, packed GUID, the BuildMovementPacket body
// (writeMovementInfo) with game-time ms — fanned out via
// broadcastToVisibleSetForCreature (SendMessageToSet twin); self=true
// also writes the packet to the unit's own session, the charmed-player
// arm (Unit.cpp:6279).
func (s *Server) sendMovementFlagUpdate(motion *creatureMotion, self bool) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	flags, extra := debugCreatureMovementFlags(motion)
	x, y, z, orientation := motion.X, motion.Y, motion.Z, motion.Orientation
	// BuildHeartBeatMsg writes the persistent m_movementInfo
	// (Object.cpp:1801-1806, Unit.cpp:13274-13313): pitch,
	// fallTime, jump, splineElevation and the transport block
	// ride from the stored packet when one exists, with the
	// live flags/position/time overlaid.
	var info movementInfo
	if motion.MovementInfoSet {
		info = motion.MovementInfo
	}
	s.motionMu.Unlock()
	info.GUID = guid
	info.Flags = flags
	info.Flags2 = uint16(extra)
	// Vehicle::InitMovementInfoForBase (Vehicle.cpp:617-631): the
	// DBC-mapped flags2 bits live in the base's m_movementInfo, so
	// the heartbeat carries them; the extra word alone (the debug
	// SetExtraUnitMovementFlags store) dropped them.
	if kit := s.getVehicleKit(mapID, instanceID, guid); kit != nil {
		info.Flags2 |= kit.BaseMovementFlags2
	}
	info.Time = s.gameTimeMilliseconds()
	info.X, info.Y, info.Z, info.Orientation = x, y, z, orientation
	packet := protocol.NewBuffer(112)
	writeMovementInfo(packet, info)
	s.broadcastToVisibleSetForCreature(uint16(protocol.OpcodeMSG_MOVE_HEARTBEAT), packet.Bytes(), mapID, instanceID, guid)
	if self {
		if sess := s.findSessionByGUID(guid); sess != nil {
			_ = sess.write(uint16(protocol.OpcodeMSG_MOVE_HEARTBEAT), packet.Bytes(), true)
		}
	}
}

// refreshCreatureRunSpeedMotion is the idle DB sweep's recompute:
// RUN only (the sweep re-affirms the template run rate; C++ has no
// sweep, and swim/flight/backs only move on their own UpdateSpeed).
// Script slots are kept — the sweep is not an UpdateSpeed.
func (s *Server) refreshCreatureRunSpeedMotion(motion *creatureMotion) {
	s.refreshCreatureRunSpeedMotionFrom(motion, 0, 1<<moveTypeRun)
}

// refreshCreatureRunSpeedMotionFrom mirrors Unit::SetSpeedRate
// (Unit.cpp:8825-8880) over the touchMask move types: clearMask
// names the script slots an UpdateSpeed recompute overwrites first;
// the new absolute speeds fold from auras/template/script slots;
// unchanged types send nothing (the Unit.cpp:8827 gate, per type);
// changed types rescale an in-flight leg by its selected type's
// ratio (PropagateSpeedChange) and broadcast SMSG_SPLINE_SET_*.
// The player-mover FORCE arm (Unit.cpp:8859-8874) never fires for a
// creature in C++ — m_unitMovedByMe is only set on players, so
// ToPlayer(GetUnitBeingMoved()) is null for vehicle bases and
// possessed creatures alike and the spline packet is sent.
func (s *Server) refreshCreatureRunSpeedMotionFrom(motion *creatureMotion, clearMask, touchMask uint16) {
	if s == nil || motion == nil {
		return
	}
	if clearMask != 0 {
		s.motionMu.Lock()
		for mtype := 0; mtype < 9; mtype++ {
			if clearMask&(1<<uint(mtype)) != 0 {
				motion.clearScriptSpeedRate(mtype)
			}
		}
		s.motionMu.Unlock()
	}
	var newSpeeds [9]float32
	for mtype := 0; mtype < 9; mtype++ {
		if touchMask&(1<<uint(mtype)) != 0 {
			newSpeeds[mtype] = s.creatureSpeedAbsolute(motion, mtype)
		}
	}
	now := time.Now()
	s.motionMu.Lock()
	seedCreatureSpeedBanks(motion)
	var oldSpeeds [9]float32
	changed := false
	for mtype := 0; mtype < 9; mtype++ {
		oldSpeeds[mtype] = motion.creatureSpeedBank(mtype)
		if touchMask&(1<<uint(mtype)) != 0 && oldSpeeds[mtype] != newSpeeds[mtype] {
			changed = true
		}
	}
	if !changed {
		s.motionMu.Unlock()
		return
	}
	oldVel := motion.MoveVelocity
	for mtype := 0; mtype < 9; mtype++ {
		if touchMask&(1<<uint(mtype)) != 0 {
			motion.setCreatureSpeedBank(mtype, newSpeeds[mtype])
		}
	}
	// PropagateSpeedChange rescale by the leg's selected type
	// (MoveSplineInit::SelectSpeedType: swimming -> SWIM, walking ->
	// WALK, else RUN; creature splines never select FLIGHT). A fall
	// spline's duration derives from its drop and an explicit-speed
	// leg re-applies its banked speed, so both are exempt.
	legType := moveTypeRun
	if motion.Swimming {
		legType = moveTypeSwim
	} else if motion.Walking {
		legType = moveTypeWalk
	}
	// Home/evade and Formation generators inherit the no-op
	// UnitSpeedChanged (MovementGenerator.h:64): their spline keeps its
	// launch velocity, only the SPLINE_SET packet below goes out.
	if motion.Moving && oldVel > 0 && touchMask&(1<<uint(legType)) != 0 && !motion.ScriptMoveFalling && motion.ScriptMoveExplicitSpeed <= 0 && !motion.Evading && !motion.FormationActive {
		oldLeg, newLeg := oldSpeeds[legType], newSpeeds[legType]
		if oldLeg > 0 && newLeg > 0 && oldLeg != newLeg {
			if remaining := motion.MoveEnds.Sub(now); remaining > 0 {
				motion.MoveEnds = now.Add(time.Duration(float64(remaining) * float64(oldLeg) / float64(newLeg)))
			}
			motion.MoveVelocity = oldVel * newLeg / oldLeg
		} else if newLeg == 0 {
			motion.MoveVelocity = 0
		}
	}
	if motion.ScriptFollowTargetGUID != 0 {
		motion.FollowLastTargetKnown = false
	}
	if (motion.InCombat && motion.TargetGUID != 0) || motion.ScriptChaseTargetGUID != 0 {
		motion.ChaseTargetKnown = false
	}
	if motion.Fleeing || (!motion.FleeingUntil.IsZero() && now.Before(motion.FleeingUntil)) {
		motion.FleeSpeedUpdatePending = true
	}
	if motion.Moving {
		if motion.Confused {
			motion.ConfusedSpeedUpdatePending = true
		}
		if motion.MoveType == 1 {
			motion.RandomSpeedUpdatePending = true
		}
		if motion.MoveType == 2 {
			motion.WaypointSpeedUpdatePending = true
		}
		if motion.ScriptMoveType == movementGeneratorPoint {
			motion.PointSpeedUpdatePending = true
		}
	}
	guid, mapID, instanceID := motion.GUID, motion.Map, motion.InstanceID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	s.motionMu.Unlock()
	for mtype := 0; mtype < 9; mtype++ {
		if touchMask&(1<<uint(mtype)) == 0 || newSpeeds[mtype] == oldSpeeds[mtype] {
			continue
		}
		packet := protocol.NewBuffer(16)
		packet.WritePackedGUID(guid)
		packet.WriteF32(newSpeeds[mtype])
		s.broadcastToVisibleSetFromPhase(uint16(splineSpeedOpcodes[mtype]), packet.Bytes(), mapID, instanceID, x, y, z, phase)
	}
}

const (
	creatureReactPassive uint8 = iota
	creatureReactDefensive
	creatureReactAggressive
)

// Item 6 coverage-bullet audit (passive, neutral, hostile, critter, GM,
// dead/ghost, invisible, summoned) vs Creature::InitializeReactState
// (Creature.cpp:1255-1266) and the react-state dispatch in
// CreatureAI::MoveInLineOfSight (CreatureAI.cpp:118-123):
//   - passive: bridged — the mapping below mirrors C++ exactly (totem,
//     trigger, critter, spirit-service; the civilian/REACT_DEFENSIVE arm is
//     commented out in C++ too, so creatureReactDefensive is defined but
//     never assigned); the aggro scan skips passive motions.
//   - neutral: no REACT_NEUTRAL in this tree's enum (UnitDefines.h:
//     340-342 — PASSIVE/DEFENSIVE/AGGRESSIVE only); faction-neutral
//     creatures are covered by the isAttackableFaction gate. The live
//     scripted case is REACT_DEFENSIVE: it never sight-aggros or assists
//     (MoveInLineOfSight / CanAssistTo require REACT_AGGRESSIVE) but
//     engages on damage / owner-combat interaction — gated by
//     creatureIsSightAggressive in both sight scans and the assist funnel.
//   - hostile: the default path, fully covered by the aggro scan.
//   - critter: maps to passive via creatureType 8, matching C++
//     IsCritter()->REACT_PASSIVE; CritterAI::JustEngagedWith's flee
//     (PassiveAI.cpp:76-79, UNIT_STATE_FLEEING) runs through
//     triggerCritterFlee (7s timed leg with continuous repathing).
//   - GM: bridged on all player-initiated paths — the aggro scan skips GM
//     players, player spells reject GM/invisible targets at completion
//     (explicitTargetGMBlocked), and melee swings / pet attack commands /
//     directed pet casts reject them via gmAttackTargetBlocked (the
//     IsValidAttackTarget GM/invisibility legs, Object.cpp:2945-2947, and
//     the Unit::Attack GM leg, Unit.cpp:5664-5668).
//   - dead/ghost: bridged — the aggro scan skips dead players, melee
//     rejects dead targets, and the spell dead-target gate is in the
//     completion path.
//   - invisible: the CanSeeOrDetect invisibility/detect comparison gates
//     both sight scans and the spell gate via the stealth.go twins;
//     the GM-invisibility flag is the loop-gate arm.
//   - summoned: guardian AI selection (CritterAI::Permissible,
//     PassiveAI.cpp:95-100) is unmodeled; creature-vs-creature acquisition
//     rides the section-3 creature-victim scan (same MIOS path as the
//     player scan, faction-template hostility in place of the player
//     reputation tail).
func creatureReactState(creatureType, npcFlags, flagsExtra uint32, aiName string) uint8 {
	if creatureType == 8 || creatureType == 11 || flagsExtra&0x00000080 != 0 || npcFlags&0x0000C000 != 0 || aiName == "PassiveAI" || aiName == "NullCreatureAI" || aiName == "TriggerAI" {
		return creatureReactPassive
	}
	return creatureReactAggressive
}

func isCreaturePassive(motion *creatureMotion) bool {
	return motion != nil && motion.ReactStateKnown && motion.ReactState == creatureReactPassive
}

// creatureIsSightAggressive is the REACT_AGGRESSIVE gate shared by
// CreatureAI::MoveInLineOfSight (CreatureAI.cpp:117-123: sight-aggro only
// when HasReactState(REACT_AGGRESSIVE)) and Creature::CanAssistTo
// (Creature.cpp:2454-2457: assist only when HasReactState(REACT_AGGRESSIVE)).
// REACT_DEFENSIVE creatures engage on damage / owner-combat interaction
// (triggerCreatureAggro's passive-only gate, OnOwnerCombatInteraction's
// !REACT_PASSIVE leg) but never sight-aggro or assist. Only the Lua
// SetReactState bridge can produce a defensive motion (init never assigns
// it; the civilian arm is commented out in C++ too), so an unset motion
// keeps the old behavior and reads aggressive here. The known-state leg is
// exact HasReactState equality (Creature.h:119: m_reactState == state), so
// an out-of-enum state (unreachable from faithful ports; only a raw Lua
// SetReactState could stamp one) reads non-aggressive instead of falling
// through to true.
func creatureIsSightAggressive(motion *creatureMotion) bool {
	if motion == nil {
		return false
	}
	if motion.ReactStateKnown {
		return motion.ReactState == creatureReactAggressive
	}
	return true
}

// creatureCanWalkMotion is Creature::CanWalk (Creature.h:104):
// GetMovementTemplate().IsGroundAllowed(), i.e. Ground != None
// (CreatureData.h:126). Motions built without stats (pets, totems)
// carry no movement row, so they read the C++ default-ctor value
// (Ground=Run, allowed); the spawn-override table has no Go load, so
// override creatures read their template row (see the bindings).
func creatureCanWalkMotion(motion *creatureMotion) bool {
	if motion == nil || !motion.MoveKnown {
		return true
	}
	return motion.MoveGround != 0
}

// creatureCanSwimMotion is Creature::CanSwim (Creature.h:105):
// GetMovementTemplate().IsSwimAllowed() || IsPet(). The IsPet leg is
// motionIsPet (PetID != 0, the Unit::IsPet twin) — charmed creatures,
// guardians and temp summons carry an owner but are not pets, so they
// fall through to the template Swim value instead of swimming outright;
// stat-less motions read the C++ default (Swim=true).
func creatureCanSwimMotion(motion *creatureMotion) bool {
	if motion == nil {
		return true
	}
	if motionIsPet(motion) {
		return true
	}
	if !motion.MoveKnown {
		return true
	}
	return motion.MoveSwim
}

// creatureCanFlyMotion is Creature::CanFly (Creature.h:106):
// GetMovementTemplate().IsFlightAllowed() || IsFlying(), where IsFlying
// is MOVEMENTFLAG_FLYING | MOVEMENTFLAG_DISABLE_GRAVITY (Unit.h:1644).
// The template flag is motion.CanFly; the live FLYING leg rides the
// SetCanFly slot (motion.Flying, the MOVEMENTFLAG_CAN_FLY value the
// per-tick fold raises while airborne) and the DISABLE_GRAVITY leg rides
// motion.GravityDisabled (the SetDisableGravity slot) — a creature whose
// gravity was disabled by script reads flying here, as in C++.
func creatureCanFlyMotion(motion *creatureMotion) bool {
	if motion == nil {
		return false
	}
	return motion.CanFly || motion.Flying || motion.GravityDisabled
}

// DeathState values for creatureMotion.DeathState, mirroring the
// DeathState enum (Unit.h:200-207).
const (
	creatureDeathAlive uint8 = iota
	creatureDeathJustDied
	creatureDeathCorpse
	creatureDeathDead
	creatureDeathJustRespawned
)

// matchesLiveState is the NearestCreatureEntryWithLiveState checker
// predicate (GridNotifiers.h:1340): deathState != DEAD &&
// IsAlive() == alive, IsAlive being deathState == ALIVE (Unit.h:1140).
// Health > 0 rides along so a health-zero motion whose death state was
// never stamped still reads non-alive.
func (m *creatureMotion) matchesLiveState(alive bool) bool {
	if m.DeathState == creatureDeathDead {
		return false
	}
	// JUST_RESPAWNED is Go's post-respawn state (health restored,
	// creaturemotion.go respawn leg): C++ reads ALIVE there, so it
	// matches alive=true, never alive=false.
	return ((m.DeathState == creatureDeathAlive && m.Health > 0) || m.DeathState == creatureDeathJustRespawned) == alive
}

// scriptNameIDs is the Go twin of ObjectMgr::_scriptNamesStore
// (ObjectMgr.cpp:9695-9776): C++ loads the DISTINCT ScriptName union
// over 17 tables at startup, sorts it ("" first, index 0), and
// GetScriptId returns the sorted index, 0 for unknown names. Go loads
// templates lazily and cannot reproduce those indices, so this registry
// assigns stable first-seen IDs instead, starting at 1. The contract
// scripts can rely on is preserved: 0 iff unscripted, and equal IDs
// iff the same script name. A name's Go ID never matches its C++ index
// in general, and unlike C++ a previously unseen name mints an ID
// instead of reading 0 — DB template names are all in the C++ store,
// so the two agree on every name a creature can actually carry.
var scriptNameIDsMu sync.Mutex
var scriptNameIDs = map[string]uint32{}
var nextScriptNameID uint32 = 1

func scriptIDForName(name string) uint32 {
	if name == "" {
		return 0
	}
	scriptNameIDsMu.Lock()
	defer scriptNameIDsMu.Unlock()
	if id, ok := scriptNameIDs[name]; ok {
		return id
	}
	id := nextScriptNameID
	nextScriptNameID++
	scriptNameIDs[name] = id
	return id
}

// applyCreatureDeathState is Creature::setDeathState
// (Creature.cpp:2057-2153 over Unit::setDeathState, Unit.cpp:8901-8960)
// for a live motion. The Unit non-alive arm runs for JUST_DIED, CORPSE
// and DEAD: CombatStop (victim drop, threat clear, attackers removed,
// visual target cleared) plus InterruptNonMeleeSpells and ExitVehicle.
// JUST_DIED adds the Unit JUST_DIED arm (health 0, power 0, emote 0)
// and the Creature JUST_DIED arm (NPC flags none, mount 0, search
// assistance reset, hover/gravity off, motion stop), then promotes to
// CORPSE and arms the kill-funnel respawn schedulers. JUST_RESPAWNED
// adds the Unit skinnable clear and the Creature respawn arm (full
// health, loot-recipient clear, damage-req reset, controlled-state
// clear, NPC-flags overlay latch cleared so the spawn value re-affirms,
// motion stop), then promotes to ALIVE. ALIVE sets the field only.
// NOT carried: UnsummonAllTotems as a slot walk (the controlled
// sweep's totem leg covers owned totems), MoveFall,
// ChooseCreatureFlags unit/dynamic-flags re-init (no template bank on
// the motion; only the NPC-flags latch exists), the LoadCreaturesAddon
// value legs (the auras leg rides the JUST_RESPAWNED arm below),
// and any JustDied hook — C++ setDeathState fires none either, so a
// scripted JUST_DIED deliberately bypasses the kill funnel's JustDied
// event. Go alive/dead reads stay health-based (session IsDead reads
// Health == 0), so a scripted CORPSE/DEAD on a healthy creature stores
// the state without flipping IsDead, the C++ IsAlive() divergence
// noted here rather than papered over.
func (s *Server) applyCreatureDeathState(ctx context.Context, motion *creatureMotion, state uint8) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	powerType, maxHealth, level := motion.PowerType, motion.MaxHealth, motion.Level
	victim := motion.TargetGUID
	// Captured before the non-alive arm below zeroes it: the dying
	// unit's own seat on its base, released by the ExitVehicle leg.
	passengerBaseGUID := motion.VehicleGUID
	var interrupted []interruptedCreatureCast
	values := map[int]uint32{}
	stopMotion := false
	armRespawn := false
	clearVisualTarget := false
	combatStop := false
	switch state {
	case creatureDeathAlive:
		motion.DeathState = creatureDeathAlive
	case creatureDeathJustDied, creatureDeathCorpse, creatureDeathDead:
		combatStop = true
		clearVisualTarget = true
		interrupted = s.interruptCreatureNonMeleeCasts(motion)
		if len(interrupted) == 0 {
			motion.CastingUntil = time.Time{}
			s.cancelPendingCreatureCast(motion)
		}
		motion.TargetGUID = 0
		motion.AlreadyCallAssistance = false
		motion.AssistAt = time.Time{}
		motion.AssistVictim = 0
		motion.Assistants = nil
		motion.AssistQueue = nil
		motion.InCombat = false
		creatureAtDisengage(motion)
		if motion.ThreatMgr != nil {
			motion.ThreatMgr.ClearThreat()
		}
		motion.VehicleGUID = 0
		motion.VehicleSeat = 0
		// Unit::setDeathState non-alive arm (Unit.cpp:8915-8945):
		// MotionMaster::Clear finalizes the flee/confused generators
		// for JUST_DIED, CORPSE and DEAD alike, whose DoFinalize
		// removes UNIT_FLAG_FLEEING / UNIT_FLAG_CONFUSED
		// (FleeingMovementGenerator.cpp:129,
		// ConfusedMovementGenerator.cpp:159) -- SetFeared(false)/
		// SetConfused(false) themselves no-op on a corpse
		// (Unit.cpp:11716/:11743), so the latch/flag drop rides here
		// and in the clear legs' dead arms. The script-mask
		// CONFUSED/FLEEING bits drop with the generators: a corpse
		// HasUnitState(CONFUSED) must not survive into the respawn
		// re-apply (ApplyControlStatesIfNeeded reads the mask).
		motion.Fleeing = false
		motion.FleeingUntil = time.Time{}
		motion.FleeTargetGUID = 0
		motion.FleeNextAt = time.Time{}
		motion.FleeSpeedUpdatePending = false
		motion.Confused = false
		motion.ConfusedOriginKnown = false
		motion.ScriptUnitState &^= unitStateConfused | unitStateFleeing
		if motion.UnitFlags&(unitFlagFleeing|unitFlagConfused) != 0 {
			motion.UnitFlags &^= unitFlagFleeing | unitFlagConfused
			motion.UnitFlagsKnown = true
			values[unitFieldFlags] = motion.UnitFlags
		}
		// The vehicle transport stamp clears with the seat
		// (Vehicle::RemovePassenger :518-529 reset leg): a dead
		// passenger rides nothing, and a stale GUID would park the
		// respawned creature behind the stepCreatureMotion gate.
		motion.TransportGUID = 0
		motion.TransportX, motion.TransportY, motion.TransportZ, motion.TransportO = 0, 0, 0, 0
		motion.TransportSeat = -1
		motion.Moving = false
		if state == creatureDeathJustDied {
			motion.Health = 0
			if powerType < uint32(len(motion.Powers)) {
				motion.Powers[powerType] = 0
				values[unitFieldPower1+int(powerType)] = 0
			}
			motion.EmoteState = 0
			motion.EmoteStateKnown = true
			motion.NPCFlags = 0
			motion.NPCFlagsKnown = true
			motion.Mount = 0
			motion.MountKnown = true
			motion.AlreadySearchedAssistance = false
			// setActive(false) (Creature.cpp:2100): a scripted
			// JUST_DIED leaves the active set like a kill-funnel
			// death (kill.go) does.
			motion.Active = false
			motion.Evading = false
			// The flee/confused finalize rides the common
			// non-alive arm above.
			// PossessedAI::JustDied (PassiveAI.cpp:70-74): a creature
			// that dies while possessed is not lootable — the
			// UNIT_DYNFLAG_LOOTABLE bit comes off with the death.
			// The kill funnel sets the bit on its own path (kill.go)
			// and never calls this twin, so the stepCreatureMotion
			// dead head re-clears it there; this arm covers the
			// scripted/accessory JUST_DIED paths.
			if motion.Possessed && motion.DynamicFlags&unitDynFlagLootable != 0 {
				motion.DynamicFlags &^= unitDynFlagLootable
				values[unitFieldDynamicFlags] = motion.DynamicFlags
			}
			values[unitFieldHealth] = 0
			stopMotion = true
			armRespawn = true
			motion.DeathState = creatureDeathCorpse
		} else {
			motion.DeathState = state
		}
	case creatureDeathJustRespawned:
		// Flee/confused bits never survive respawn: the death
		// finalize removed them in C++; this backstops kill-funnel
		// deaths that never ran a clear leg. The values broadcast
		// below is gated on the prior latch or an actual bit
		// change: motion.UnitFlags is not template-seeded while
		// UnitFlagsKnown is false, so broadcasting it ungated
		// would zero the template flags for every observer.
		priorUnitFlags, priorUnitFlagsKnown := motion.UnitFlags, motion.UnitFlagsKnown
		motion.UnitFlags &^= unitFlagSkinnable | unitFlagFleeing | unitFlagConfused
		motion.Health = maxHealth
		motion.TapPlayerGUID = 0
		motion.TapGroupID = 0
		motion.Engaged = false
		motion.DynamicFlags &^= unitDynFlagTapped | unitDynFlagLootable
		motion.PlayerDamageReq = motion.Health / 2
		motion.ScriptRooted = false
		// Creature::setDeathState JUST_RESPAWNED (Creature.cpp:2127):
		// the controlled states clear with the fresh creature, the
		// script stun latch included -- a stun that killed (or a
		// scripted JUST_DIED under one) must not root the respawn.
		motion.ScriptStunned = false
		motion.Fleeing = false
		motion.Confused = false
		motion.ConfusedOriginKnown = false
		// ClearUnitState(UNIT_STATE_ALL_ERASABLE) (Creature.cpp:2127;
		// Unit.h:258): every supported state except
		// IGNORE_PATHFINDING clears — FOLLOW_FORMATION is not in
		// ALL_STATE_SUPPORTED and survives, as in C++.
		motion.ScriptUnitState &^= unitStateAllErasable
		motion.FleeingUntil = time.Time{}
		motion.FleeTargetGUID = 0
		motion.FleeNextAt = time.Time{}
		motion.FleeSpeedUpdatePending = false
		// SetMeleeDamageSchool(template dmgschool) inside the
		// !IsPet arm (Creature.cpp:2130-2145): a script
		// SetMeleeDamageSchool override does not survive respawn.
		if !motionIsPet(motion) {
			motion.MeleeDamageSchoolOverride = 0
		}
		// Creature::setDeathState JUST_RESPAWNED (Creature.cpp:2127):
		// the fresh creature starts with the cannot-reach flag clear.
		motion.CannotReachTarget = false
		motion.CannotReachSince = time.Time{}
		motion.NPCFlagsKnown = false
		motion.FactionKnown = false
		motion.UnitFlagsKnown = false
		motion.LevelKnown = false
		motion.DynamicFlagsKnown = false
		motion.PhaseMaskKnown = false
		motion.Moving = false
		motion.Evading = false
		values[unitFieldHealth] = motion.Health
		values[unitFieldDynamicFlags] = motion.DynamicFlags
		if priorUnitFlagsKnown || motion.UnitFlags != priorUnitFlags {
			values[unitFieldFlags] = motion.UnitFlags
		}
		stopMotion = true
		motion.DeathState = creatureDeathAlive
	}
	s.motionMu.Unlock()
	// Creature::setDeathState JUST_DIED (Creature.cpp:2104-2107): a
	// dying formation leader dismisses its group — live members resume
	// default movement and the group unforms, so a member respawning
	// later does not wait idle for a dead leader.
	if state == creatureDeathJustDied {
		// ReleaseSpellFocus(nullptr, false) +
		// DoNotReacquireSpellFocusTarget (Creature.cpp:2092-2093),
		// ahead of the visual-target clear below; the kill funnel
		// runs the same pair (kill.go), the scripted path did not.
		s.creatureReleaseSpellFocus(motion, 0, false, time.Now())
		s.creatureDoNotReacquireSpellFocusTarget(motion)
		s.formationReset(ctx, mapID, instanceID, guid, true)
	}
	// Unit::setDeathState (Unit.cpp:8915-8921): ExitVehicle runs before
	// RemoveAllAurasOnDeath — the dying unit leaves its own base's kit
	// (Vehicle::RemovePassenger, Vehicle.cpp:498-543) and the aura strip
	// then ejects the dying base's passengers, whose SPELL_AURA_CONTROL_
	// VEHICLE auras are stripped (Unit.cpp:4353-4372) and whose remove
	// leg runs caster->_ExitVehicle() (SpellAuraEffects.cpp:2987-3008).
	// The kill funnel reaches the same eject through
	// clearCreatureAurasOnDeath, but the scripted paths (Lua
	// setDeathState, the accessory death arm) call this twin directly
	// with no aura strip, so a passenger riding a dying base kept a
	// stale seat and a dying passenger kept its own. The sweep is a
	// no-op on a live or respawned unit: C++ runs neither leg for
	// ALIVE or JUST_RESPAWNED.
	if state != creatureDeathAlive && state != creatureDeathJustRespawned {
		if passengerBaseGUID != 0 {
			// Unit::setDeathState JUST_DIED arm (Unit.cpp:8927-8940):
			// the motion-master clear / StopMoving / DisableSpline
			// run only if (!isOnVehicle) — a dying passenger exits
			// first (ExitVehicle, :8915-8916) and its _ExitVehicle
			// fall spline survives. A seat actually freed here is
			// the isOnVehicle twin, so the stop below is skipped; a
			// stale VehicleGUID (no seat) leaves the stop in place,
			// as in C++ when GetVehicle() is null.
			if s.removeCreatureVehicleSeat(ctx, mapID, instanceID, guid, passengerBaseGUID) {
				stopMotion = false
			}
		}
		if kit := s.getVehicleKit(mapID, instanceID, guid); kit != nil {
			s.exitCreatureVehiclePassengers(mapID, instanceID, kit, state == creatureDeathJustDied, nil)
		}
	}
	// Unit::setDeathState non-alive arm (Unit.cpp:8920):
	// RemoveAllControlled releases everything the dying creature
	// controls — charmed units uncharm, owned summons unsummon —
	// after ExitVehicle (:8916, the vehicle legs above) and before
	// RemoveAllAurasOnDeath (not carried, see the header). The own
	// charm leg does NOT run here: C++ setDeathState never calls
	// RemoveCharmedBy, so a charmed creature that dies stays charmed
	// until the aura strip / RemoveFromWorld legs release it.
	if state != creatureDeathAlive && state != creatureDeathJustRespawned {
		// ClearComboPointHolders (Unit.cpp:8910).
		s.clearComboPointHoldersInScope(guid, mapID, instanceID)
		s.sweepDepartingCreatureControlled(ctx, mapID, instanceID, guid)
		// RemoveAllAurasOnDeath (Unit.cpp:8921), after ExitVehicle
		// and RemoveAllControlled.
		s.clearCreatureAurasOnDeath(creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid})
	}
	if state == creatureDeathJustDied {
		// Unit::setDeathState JUST_DIED (Unit.cpp:8927):
		// ClearAllReactives for every unit, after the
		// RemoveAllAurasOnDeath arm above — DEFENSE bit drop +
		// purge, hunter-pet combo clear (idempotent with the
		// corpse arm below).
		s.clearCreatureAllReactives(motion)
		// ZoneScript/InstanceScript OnUnitDeath (Unit.cpp:8955-8956)
		// and the hunter-pet CORPSE arm (Pet.cpp:566-588).
		s.triggerInstanceUnitDeath(ctx, motion)
		s.onWGUnitDeath(motion)
		s.applyHunterPetCorpseArm(motion)
	}
	// SmartAI::JustDied (SmartAI.cpp:570-575) runs
	// ProcessEventsFor(SMART_EVENT_DEATH, killer); the SmartAI engine
	// (smart_ai.go) dispatches it here, after the motion lock. The killer
	// GUID is not carried by the death-state arm, so the invoker is 0.
	if state == creatureDeathJustDied {
		s.smartJustDied(ctx, motion, 0)
	}
	for _, arm := range interrupted {
		s.sendCreatureInterruptPackets(motion, arm)
	}
	if combatStop {
		if victim != 0 {
			stopPkt := buildAttackStop(guid, victim, false)
			s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, mapID, instanceID, x, y, z, phase)
		}
		if clearVisualTarget {
			s.clearCreatureVisualTarget(motion)
		}
		s.removeCreatureAttackers(mapID, instanceID, guid)
		s.removeThreatVictimFromAllLists(mapID, instanceID, guid)
		s.broadcastThreatClearInInstance(mapID, instanceID, x, y, z, guid, phase)
	}
	if len(values) != 0 {
		s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, values)
	}
	if stopMotion {
		if instanceID != 0 {
			s.stopCreatureMotionInInstance(mapID, instanceID, guid, x, y, z)
		} else {
			s.stopCreatureMotion(mapID, guid, x, y, z)
		}
	}
	// Creature::setDeathState JUST_DIED (Creature.cpp:2108-2111): a
	// flying or hovering creature that dies out of water falls (MoveFall)
	// after clearing hover and gravity-disable. The helper owns those
	// clears (with their broadcasts) — the locked arm above no longer
	// clears them silently. It runs after the motion stop above, or the
	// stop would snap the fall spline (Moving=false reads the
	// destination); C++ launches the fall before Unit::setDeathState's
	// motion-master clear, but that arm runs only for JUST_DIED while
	// Creature passes CORPSE, so no clear follows the fall there.
	// ALIVE and JUST_RESPAWNED take no leg.
	if state == creatureDeathJustDied {
		s.creatureDeathFallLeg(motion)
	}
	if armRespawn {
		respawnHealth := maxHealth
		if respawnHealth == 0 {
			respawnHealth = 1
		}
		if instanceID == 0 {
			s.scheduleCreatureRespawn(ctx, uint32(guid&0x00FFFFFF), respawnHealth, time.Now())
		} else {
			s.scheduleInstanceCreatureRespawn(ctx, combatTarget{GUID: guid, Map: mapID, InstanceID: instanceID, X: x, Y: y, Z: z, Health: 0, MaxHealth: maxHealth, Level: uint8(level)}, respawnHealth, time.Now())
		}
	}
	// Creature::setDeathState JUST_RESPAWNED (Creature.cpp:2150):
	// Motion_Initialize runs before the addon auras re-apply — a
	// respawned formation leader re-forms its group (live members idle
	// again) and a member of a formed group waits idle instead of
	// starting its default movement.
	// Creature::setDeathState JUST_RESPAWNED (Creature.cpp:2152):
	// LoadCreaturesAddon re-applies the addon auras once the creature
	// is ALIVE again, the last leg of the respawn arm.
	if state == creatureDeathJustRespawned {
		s.formationMotionInitialize(ctx, motion)
		s.reapplyCreatureAddonAuras(ctx, motion)
	}
}

// normalizeTemplateWalkRate / normalizeTemplateRunRate are the
// ObjectMgr.cpp:1109-1118 load-time fixes: speed_walk == 0 reads 1.0,
// speed_run == 0 reads 1.14286. Only an exact 0 is rewritten.
func normalizeTemplateWalkRate(rate float32) float32 {
	if rate == 0 {
		return 1.0
	}
	if rate < 0 {
		return 0 // InitEntry SetSpeedRate clamp (Unit.cpp:8823)
	}
	return rate
}

func normalizeTemplateRunRate(rate float32) float32 {
	if rate == 0 {
		return 1.14286
	}
	if rate < 0 {
		return 0 // InitEntry SetSpeedRate clamp (Unit.cpp:8823)
	}
	return rate
}

func creatureWalkVelocity(multiplier float64) float32 {
	return normalizeTemplateWalkRate(float32(multiplier)) * creatureBaseWalkSpeed
}

func creatureRunVelocity(multiplier float64) float32 {
	return normalizeTemplateRunRate(float32(multiplier)) * creatureBaseRunSpeed
}

func (s *Server) motionMapLocked(mapID, instanceID uint32) map[uint64]*creatureMotion {
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	if s.instanceCreatureMotion == nil {
		s.instanceCreatureMotion = make(map[instanceAdmissionKey]map[uint64]*creatureMotion)
	}
	if s.instanceCreatureMotion[key] == nil {
		s.instanceCreatureMotion[key] = make(map[uint64]*creatureMotion)
	}
	return s.instanceCreatureMotion[key]
}

// fanOutFFAFlagToControlled is the controlled-unit arm of
// UnitMethods::SetFFA (UnitMethods.h:1851-1890, TRINITY leg) for a
// creature unit: apply overwrites each controlled unit's whole
// bytes2 byte 1 with UNIT_BYTE2_FLAG_FFA_PVP (SetByteValue, wiping
// its PvP bit), clear removes just the FFA bit (RemoveByteFlag).
// C++ walks unit->m_Controlled pointers with no map/instance gate,
// so every motion map is scanned and membership is motionControlledBy
// (charmed + Minion shapes, a charmed minion hitting both its
// charmer's and its original owner's set). The flat CharmerGUID/
// OwnerGUID graph this replaces also swept pure TempSummons
// (summon-slot only, never in m_Controlled) and npcbot motions
// (OwnerGUID-stamped but not controlled), missed a charmed minion's
// original owner, and never left the caller's map/instance. Player
// SetFFA rides the session twin in characters.go
// (fanOutFFAFlagToControlledUnits, same enumeration). DELTA: a
// charmed player minion has no motion record and is missed.
func (s *Server) fanOutFFAFlagToControlled(guid uint64, apply bool) {
	if s == nil || guid == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	for _, motions := range s.instanceCreatureMotion {
		for _, motion := range motions {
			if !motionControlledBy(motion, guid) {
				continue
			}
			if apply {
				motion.PVPFlags = pvpFlagFFA
			} else {
				motion.PVPFlags &^= pvpFlagFFA
			}
			motion.PVPFlagsKnown = true
		}
	}
}

// motionControlledBy is the m_Controlled membership test Go can express:
// a charmed motion (Unit::SetCharm inserts it, Unit.cpp:6240) or a minion
// motion (Unit::SetMinion, Unit.cpp:6052 — pets, guardians, totems,
// puppets and other Minion shapes, TemporarySummon.cpp:333-359). A pure
// TempSummon carrying only OwnerGUID is in neither set in C++ (summon-slot
// only), so it is excluded here; the Lua summon funnel and pet path leave
// the mask bits unstamped (creaturemotion.go IsMinion), so PetID covers
// the pet. The owner leg reads motionOwnerGUID, not the raw OwnerGUID
// slot: charm overwrites OwnerGUID with the charmer while C++ charm
// writes only UNIT_FIELD_CHARMEDBY, so a charmed minion stays in BOTH
// the charmer's m_Controlled (SetCharm insert) and its original owner's
// (the SetMinion insert is never erased by charm) — both legs must hit.
func motionControlledBy(motion *creatureMotion, guid uint64) bool {
	if motion == nil || guid == 0 {
		return false
	}
	if motion.CharmerGUID == guid {
		return true
	}
	return motionOwnerGUID(motion) == guid && motionIsMinionShape(motion)
}

// motionIsMinionShape is the Minion-subclass mask test behind the
// SetMinion leg of m_Controlled membership (motionControlledBy).
func motionIsMinionShape(motion *creatureMotion) bool {
	return motion != nil && (motion.PetID != 0 || motion.IsMinion || motion.IsGuardian || motion.IsTotem || motion.IsPuppet)
}

// stopControlledCreatureAttacks runs the minion leg of
// Unit::CombatStopWithPets (Unit.cpp:5828-5847): every controlled motion
// (motionControlledBy) runs the full Unit::CombatStop(includingCast)
// (Unit.cpp:5809-5826) — non-melee interrupt when includingCast,
// AttackStop, RemoveAllAttackers, then ClearInCombat's threat teardown
// (own table clear, RemoveMeFromThreatLists, threat-clear broadcast) with
// the LEAVE_COMBAT aura strip on the combat flip, mirroring the handler
// CombatStop twin (lua_creature_events.go). Motion is untouched — the
// stop is an attack stop, not a halt. DELTAS: a charmed player minion has
// no motion record and is missed; controlled motions on another
// map/instance are missed (C++ walks pointers); enumeration order is map
// order, not ControlList order.
func (s *Server) stopControlledCreatureAttacks(mapID, instanceID uint32, guid uint64, includingCast bool) {
	if s == nil || guid == 0 {
		return
	}
	type stoppedMinion struct {
		motion       *creatureMotion
		guid, victim uint64
		x, y, z      float32
		phase        uint32
		wasInCombat  bool
		interrupted  []interruptedCreatureCast
	}
	var stopped []stoppedMinion
	s.motionMu.Lock()
	for _, motion := range s.motionMapLocked(mapID, instanceID) {
		if !motionControlledBy(motion, guid) {
			continue
		}
		st := stoppedMinion{motion: motion, guid: motion.GUID, victim: motion.TargetGUID, x: motion.X, y: motion.Y, z: motion.Z, phase: motion.PhaseMask, wasInCombat: motion.InCombat}
		if includingCast {
			st.interrupted = s.interruptCreatureNonMeleeCasts(motion)
			if len(st.interrupted) == 0 {
				motion.CastingUntil = time.Time{}
				s.cancelPendingCreatureCast(motion)
			}
		}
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
		stopped = append(stopped, st)
	}
	s.motionMu.Unlock()
	for _, st := range stopped {
		for _, arm := range st.interrupted {
			s.sendCreatureInterruptPackets(st.motion, arm)
		}
		// Unit::AttackStop (Unit.cpp:5763-5789) sends SMSG_ATTACK_STOP only
		// when an attack was actually in progress.
		if st.victim != 0 {
			s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(st.guid, st.victim, false), mapID, instanceID, st.x, st.y, st.z, st.phase)
		}
		s.clearCreatureVisualTarget(st.motion)
		if st.wasInCombat {
			s.removeCreatureAurasWithInterruptFlags(st.motion, auraInterruptFlagLeaveCombat)
		}
		s.removeCreatureAttackers(mapID, instanceID, st.guid)
		s.removeThreatVictimFromAllLists(mapID, instanceID, st.guid)
		s.broadcastThreatClearInInstance(mapID, instanceID, st.x, st.y, st.z, st.guid, st.phase)
	}
}

func (s *Server) findCreatureMotionLocked(mapID, instanceID uint32, guid uint64) *creatureMotion {
	motions := s.motionMapLocked(mapID, instanceID)
	if motion := motions[guid]; motion != nil && motion.Map == mapID && motion.InstanceID == instanceID {
		return motion
	}
	low, entry := uint32(guid&0x00FFFFFF), uint32(guid>>24&0x00FFFFFF)
	if motion := motions[creatureWorldGUID(low, entry)]; motion != nil && motion.Map == mapID && motion.InstanceID == instanceID {
		return motion
	}
	return nil
}

func (s *Server) findCreatureMotion(mapID, instanceID uint32, guid uint64) *creatureMotion {
	if s == nil {
		return nil
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	return s.findCreatureMotionLocked(mapID, instanceID, guid)
}

// findCreatureMotionStrict is Map::GetCreature (Map.cpp:4390-4393):
// the per-type object store Find<Creature> — exact GUID key only
// (no re-derived high-bits fallback) and never a pet, which C++
// stores only under <Pet> (Pet.cpp:71). The loose
// findCreatureMotion remains the GetUnit/GetCreatureOrPetOrVehicle
// twin.
func (s *Server) findCreatureMotionStrict(mapID, instanceID uint32, guid uint64) *creatureMotion {
	if s == nil {
		return nil
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	motion := s.motionMapLocked(mapID, instanceID)[guid]
	if motion == nil || motion.Map != mapID || motion.InstanceID != instanceID || motionIsPet(motion) {
		return nil
	}
	return motion
}

// findPetMotion is Map::GetPet (Map.cpp:4428-4431): Find<Pet> —
// exact GUID key, pet motions only; a plain creature GUID resolves
// nil where the loose lookup would return the creature.
func (s *Server) findPetMotion(mapID, instanceID uint32, guid uint64) *creatureMotion {
	if s == nil {
		return nil
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	motion := s.motionMapLocked(mapID, instanceID)[guid]
	if motion == nil || motion.Map != mapID || motion.InstanceID != instanceID || !motionIsPet(motion) {
		return nil
	}
	return motion
}

// findCreatureMotionAnyInstance resolves a motion by (map, guid) across
// every instance of the map, preferring the base map — for callers that
// hold only the DB spawn guid (scheduleCreatureRespawn) while the live
// object may sit in an instance copy.
func (s *Server) findCreatureMotionAnyInstance(mapID uint32, guid uint64) *creatureMotion {
	if s == nil {
		return nil
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion := s.findCreatureMotionLocked(mapID, 0, guid); motion != nil {
		return motion
	}
	for key := range s.instanceCreatureMotion {
		if key.MapID != mapID || key.InstanceID == 0 {
			continue
		}
		if motion := s.findCreatureMotionLocked(mapID, key.InstanceID, guid); motion != nil {
			return motion
		}
	}
	return nil
}

// syncCreatureLatchesFromFlags back-fills the latch bools from an
// acked movement word: C++ keeps one m_movementInfo word and the
// setters early-false against it (Unit.cpp:13700-13805), so an ack
// clearing CAN_FLY/HOVER must clear the Go latch too or the next
// apply early-outs where C++ re-flips. Caller holds motionMu.
func syncCreatureLatchesFromFlags(motion *creatureMotion, flags uint32) {
	motion.Walking = flags&movementWalking != 0
	motion.GravityDisabled = flags&movementDisableGravity != 0
	motion.Swimming = flags&movementSwimming != 0
	motion.Flying = flags&movementCanFly != 0
	motion.WaterWalking = flags&movementWaterWalking != 0
	motion.FeatherFalling = flags&movementFallingSlow != 0
	motion.Hovering = flags&movementHover != 0
	motion.Falling = flags&movementFalling != 0
	motion.FallingFar = flags&movementFallingFar != 0
}

// setCreatureMovementInfo stores a wholesale movement packet on a creature
// motion (MovementHandler.cpp:389: mover->m_movementInfo = movementInfo).
func (s *Server) setCreatureMovementInfo(mapID, instanceID uint32, guid uint64, info movementInfo) {
	if s == nil || guid == 0 {
		return
	}
	if info.Transport != nil {
		transport := *info.Transport
		info.Transport = &transport
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, guid); motion != nil {
		motion.MovementInfo, motion.MovementInfoSet = info, true
		syncCreatureLatchesFromFlags(motion, info.Flags)
	}
}

// setCreatureMovementFlags replaces only the flags of a creature motion's
// stored movement info (MiscHandler.cpp:1398 copies flags, not the whole
// packet).
func (s *Server) setCreatureMovementFlags(mapID, instanceID uint32, guid uint64, flags uint32) {
	if s == nil || guid == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, guid); motion != nil {
		motion.MovementInfo.Flags = flags
		motion.MovementInfoSet = true
		syncCreatureLatchesFromFlags(motion, flags)
	}
}

// addCreatureMovementInfoTime advances a creature motion's stored movement
// time (MovementHandler.cpp:651: mover->m_movementInfo.time += timeSkipped).
func (s *Server) addCreatureMovementInfoTime(mapID, instanceID uint32, guid uint64, delta uint32) {
	if s == nil || guid == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, guid); motion != nil {
		motion.MovementInfo.Time += delta
		motion.MovementInfoSet = true
	}
}

func (s *session) findCreatureMotion(guid uint64) *creatureMotion {
	if s == nil || s.server == nil || s.player == nil {
		return nil
	}
	return s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, guid)
}

// findCreatureMotionOnMap resolves a creature motion on an explicit
// map/instance — the findCreatureMotion twin for server-armed ticks,
// whose carrier session has no player to supply the map.
func (s *session) findCreatureMotionOnMap(mapID, instanceID uint32, guid uint64) *creatureMotion {
	if s == nil || s.server == nil {
		return nil
	}
	return s.server.findCreatureMotion(mapID, instanceID, guid)
}

func (s *Server) storeCreatureMotion(mapID, instanceID uint32, guid uint64, motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	if motion.Map != mapID || motion.InstanceID != instanceID {
		delete(s.motionMapLocked(motion.Map, motion.InstanceID), guid)
	}
	motion.Map, motion.InstanceID = mapID, instanceID
	s.motionMapLocked(mapID, instanceID)[guid] = motion
	s.motionMu.Unlock()
}

// motionFor/motionForLocked take creature_template speed RATES (speed_walk,
// speed_run — the C++ SetSpeedRate multipliers, Creature.cpp:529-530) and
// convert them to absolute yd/s via creatureWalkVelocity/creatureRunVelocity,
// mirroring GetSpeed = rate * baseMoveSpeed (Unit.cpp:86-96). A previous
// revision mixed the two conventions: the transport-passenger caller passed
// the raw rate (1.0) into Speed, so wander splines ran at 1.0 yd/s instead of
// 2.5, and RunSpeed stayed a flat 7.0 instead of 7*speed_run (8.0 default).
func (s *Server) motionFor(ctx context.Context, guid, entry, mapID, instanceID uint32, x, y, z, orientation float32, moveType uint32, wander float64, walkSpeedRate, runSpeedRate float32, currentHealth uint32) *creatureMotion {
	s.motionMu.Lock()
	motion, created := s.motionForLocked(ctx, guid, entry, mapID, instanceID, x, y, z, orientation, moveType, wander, walkSpeedRate, runSpeedRate, currentHealth)
	s.motionMu.Unlock()
	// Creature::AIM_Initialize (Creature.cpp:1085, AddToWorld): a fresh
	// vehicle kit's Reset() arms ApplyAllImmunities before the create
	// events fire — same order here (Reset before instance-create/OnAdd).
	if created {
		// Creature::SearchFormation (Creature.cpp:340-351), called from
		// Creature::AddToWorld (:295) before AIM_Initialize and the
		// vehicle kit install: a (re)spawned creature with a DB spawn id
		// re-joins its formation group; temp summons are skipped.
		s.searchFormation(ctx, motion)
		// Creature::Motion_Initialize (Creature.cpp:1089-1098) via
		// AIM_Create (:1066): a formation leader's init idles its live
		// members and forms the group; a member of a formed group
		// waits idle for the leader's order.
		s.formationMotionInitialize(ctx, motion)
		s.applyVehicleImmunities(motion)
	}
	// Eluna INSTANCE_EVENT_ON_CREATURE_CREATE (5) fires from
	// Creature::AddToWorld (Creature.cpp:301); the funnel materializes the
	// creature on the map, so it fires here — after the lock is released,
	// since Lua handlers can call back into the motion registry.
	if created {
		// Creature::LoadCreaturesAddon auras leg (Creature.cpp:645,
		// UpdateEntry): the addon auras land at spawn, before the
		// creature is added to the world — so before the
		// instance-create / OnAdd / spawn events below. Runs after
		// the lock is released: reapplyCreatureAddonAuras takes
		// motionMu via findCreatureMotion.
		s.reapplyCreatureAddonAuras(ctx, motion)
		s.triggerInstanceCreatureCreate(motion)
		// Eluna CREATURE_EVENT_ON_ADD (36): Eluna::OnAddToWorld
		// (CreatureHooks.cpp:73-78, args (event, creature)) fires from
		// Creature::AddToWorld (Creature.cpp:304), right after the instance
		// create leg (Creature.cpp:301) — same order here. The boolean is
		// discarded (CallAllFunctions). Direct-constructed motions (temp
		// summons, boss minions, totems, pets) bypass this funnel — the same
		// documented delta as the instance-create bridge.
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnAdd)
		// Eluna initial-spawn leg (checkpoint 2026-10-19): ElunaCreatureAI::
		// JustAppeared (ElunaCreatureAI.h:169-175) runs sEluna->JustRespawned
		// — On_Reset (23) then CREATURE_EVENT_ON_SPAWN (5),
		// CreatureHooks.cpp:209-216 — on the first grid update after
		// AddToWorld (Creature.cpp:699-704, m_triggerJustAppeared), i.e. on
		// a fresh spawn too, not only on respawn. The respawn/evade/pet
		// paths already fire this pair; the initial-spawn funnel had no
		// fire site, so reset-time arms (e.g. akama-shade stealth
		// self-apply) never ran on the first server spawn. Fires after
		// OnAdd (36), matching the C++ AddToWorld-then-first-update order.
		s.fireCreatureSpawned(ctx, motion)
	}
	return motion
}

func (s *Server) motionForLocked(ctx context.Context, guid, entry, mapID, instanceID uint32, x, y, z, orientation float32, moveType uint32, wander float64, walkSpeedRate, runSpeedRate float32, currentHealth uint32) (*creatureMotion, bool) {
	motions := s.motionMapLocked(mapID, instanceID)
	key := creatureWorldGUID(guid, entry)
	motion := motions[key]
	created := false
	// A scripted UpdateEntry transform (motion.EntryOverride) is live
	// state: the DB row still carries the original entry, so an entry
	// mismatch here must not recreate the motion (that would wipe the
	// transform every time a player walks into range). Only the evade
	// respawn path re-seats explicitly.
	if motion == nil || motion.Map != mapID || motion.InstanceID != instanceID || (motion.Entry != entry && !motion.EntryOverride) {
		st := s.loadCreatureStats(ctx, entry)
		// Creature::SelectLevel (Creature.cpp:1489-1498, via UpdateEntry
		// :592): the spawn roll urand(minlevel, maxlevel); the stats
		// re-derive at the rolled level (UpdateLevelDependantStats reads
		// GetLevel()). LevelKnown keeps the sweep from re-affirming the
		// template maxlevel over the rolled level.
		levelKnown := false
		if rolled := selectCreatureLevel(st.MinLevel, st.Level); rolled != st.Level {
			st = s.loadCreatureStatsAtLevel(ctx, entry, rolled)
			levelKnown = true
		}
		health := st.Health
		if currentHealth > 0 {
			health = currentHealth
		}
		if st.MaxHealth > 0 && health > st.MaxHealth {
			health = st.MaxHealth
		}
		// Creature::LoadCreaturesAddon (Creature.cpp:645, UpdateEntry)
		// runs at spawn: the addon row seeds the live motion below and
		// the hover Z bump rides the same row (bytes1 arm).
		s.applyCreatureMovementOverride(ctx, &st, guid)
		// Creature::GetScriptId (Creature.cpp:2872-2879): the spawn
		// row's ScriptName wins over the template's, so the banked
		// ScriptName (GetScriptName/GetScriptId, BossAI selection)
		// carries the override from spawn. Temp summons bypass this
		// funnel or carry no creature row, reading no override.
		if s.WorldStore != nil && s.WorldStore.DB != nil && guid != 0 {
			var spawnScriptName string
			if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(ScriptName, '') FROM creature WHERE guid = ? AND id = ?", guid, entry).Scan(&spawnScriptName); err == nil && spawnScriptName != "" {
				st.ScriptName = spawnScriptName
			}
		}
		addon := s.loadCreatureAddonRow(ctx, guid, entry)
		spawnZ := z + s.creatureHoverSpawnOffset(mapID, x, y, z, st.MoveGround, st.MoveFlight, st.HoverHeight, st.FlagsExtra, addon.Bytes1)
		// Creature::InitEntry (Creature.cpp:542-543): a RANDOM default
		// movement type with zero wander distance demotes to IDLE at
		// load — the random generator would otherwise wander a
		// zero-radius point.
		if wander == 0 && moveType == 1 {
			moveType = 0
		}
		motion = &creatureMotion{
			GUID:         key,
			LootMode:     lootModeDefault,
			Entry:        entry,
			Map:          mapID,
			InstanceID:   instanceID,
			HomeX:        x,
			HomeY:        y,
			HomeZ:        spawnZ,
			HomeO:        orientation,
			WanderRefX:   x,
			WanderRefY:   y,
			WanderRefZ:   spawnZ,
			SpawnX:       x,
			SpawnY:       y,
			SpawnZ:       spawnZ,
			SpawnO:       orientation,
			SpawnKnown:   true,
			Orientation:  orientation,
			X:            x,
			Y:            y,
			Z:            spawnZ,
			Speed:        creatureWalkVelocity(float64(walkSpeedRate)),
			RunSpeed:     creatureRunVelocity(float64(runSpeedRate)),
			BaseWalkRate: normalizeTemplateWalkRate(walkSpeedRate),
			BaseRunRate:  normalizeTemplateRunRate(runSpeedRate),
			MoveType:     moveType,
			Wander:       wander,
			WanderSteps:  2 + rand.Intn(9), // urand(2,10), RandomMovementGenerator.cpp:DoInitialize
			Health:       health,
			// Creature::ResetPlayerDamageReq (Creature.h:324): GetHealth()/2.
			PlayerDamageReq:    health / 2,
			MaxHealth:          st.MaxHealth,
			BaseMaxHealth:      st.MaxHealth,
			Armor:              st.Armor,
			Resistances:        st.Resistances,
			MinDamage:          st.MinDamage,
			MaxDamage:          st.MaxDamage,
			Level:              st.Level,
			LevelKnown:         levelKnown,
			AttackTime:         st.AttackTime,
			RangedAttackTime:   st.RangedAttackTime,
			CombatReach:        st.CombatReach,
			UnitFlags:          st.UnitFlags,
			FlagsExtra:         st.FlagsExtra,
			TypeFlags:          st.TypeFlags,
			Rank:               st.Rank,
			NPCFlags:           st.NPCFlags,
			UnitClass:          st.UnitClass,
			CanFly:             st.CanFly,
			MoveGround:         st.MoveGround,
			MoveSwim:           st.MoveSwim,
			MoveChase:          st.MoveChase,
			MoveRandom:         st.MoveRandom,
			MoveFlight:         st.MoveFlight,
			MoveRooted:         st.MoveRooted,
			ScriptRooted:       st.MoveRooted, // Creature::LoadTemplateRoot (Creature.cpp:1845-1848): a rooted movement template roots the creature at spawn; plain field, not creatureUnitStateAdd — motionMu is held in this funnel
			HoverHeight:        st.HoverHeight,
			MechanicImmuneMask: st.MechanicImmuneMask,
			// Creature::RegenerateHealth (Creature.cpp:996): the template
			// RegenHealth=0 leg seeds the regen lock at spawn
			// (Creature.cpp:559 _regenerateHealth = cInfo->RegenHealth).
			RegenHealthDisabled: !st.RegenHealth,
			MoveKnown:           true,
			ReactState:          st.ReactState,
			ReactStateKnown:     st.ReactStateKnown,
			CreatureType:        st.CreatureType,
			AIName:              st.AIName,
			ScriptName:          st.ScriptName,
			// Creature::LoadFromDB (Creature.cpp:651): the last-used
			// script id is banked at load, so the first gossip select
			// after spawn never trips the reload guard.
			LastUsedScriptID:      scriptIDForName(st.ScriptName),
			LastUsedScriptIDKnown: true,
			Name:                  st.Name,
			BaseScale:             st.Scale,
			DisplayID:             st.Model, // UNIT_FIELD_DISPLAYID init: template-native display (Creature::GetNativeDisplayId); Lua SetDisplayId overrides via DisplayIDKnown
			NativeDisplayID:       st.Model, // UNIT_FIELD_NATIVEDISPLAYID init: same template model; Lua SetNativeDisplayId overrides, seatCreatureEntry re-seats on entry change
		}
		// Creature::Create (Creature.cpp:1180-1181): the template
		// IGNORE_PATHFINDING extra adds UNIT_STATE_IGNORE_PATHFINDING
		// at creation — the path generator reads the live mask, so the
		// bit is seeded here, not via creatureUnitStateAdd (motionMu
		// is held in this funnel).
		if st.FlagsExtra&creatureFlagExtraIgnorePathfinding != 0 {
			motion.ScriptUnitState |= unitStateIgnorePathfinding
		}
		// Creature::UpdateLevelDependantStats (Creature.cpp:1519-1530):
		// SetCreateMana runs for every class; only paladin/mage get
		// the max-mana field set (0 hides the bar otherwise). The bank
		// carries create mana for all classes so a 35/132 mana aura
		// refolds over it (Creature::UpdateMaxPower, StatSystem.cpp:1030).
		motion.BaseMaxPowers[0] = st.Mana
		if st.UnitClass == 2 || st.UnitClass == 8 {
			motion.MaxPowers[0] = st.Mana
			motion.Powers[0] = st.Mana
			motion.MaxMana = st.Mana
			motion.Mana = st.Mana
		}
		seedCreatureSpeedBanks(motion)
		applyCreatureAddonToMotion(motion, addon)
		if motion.ThreatMgr == nil {
			motion.ThreatMgr = NewThreatManager(motion)
		}
		if motion.BossAI == nil {
			motion.BossAI = getBossAIForCreature(motion, motion.ScriptName)
		}
		if moveType == 2 {
			motion.PathID = s.loadCreaturePathID(ctx, guid, entry)
			motion.Points = s.loadWaypoints(ctx, motion.PathID)
			// WaypointMovementGenerator::DoInitialize
			// (WaypointMovementGenerator.cpp:118-120): StopMoving +
			// _nextMoveTime.Reset(1000) — the patroller holds 1s before
			// launching its first leg.
			if len(motion.Points) > 0 {
				motion.WaitUntil = time.Now().Add(time.Second)
			}
		}
		motions[key] = motion
		created = true
		// Creature::CreateFromProto (Creature.cpp:1657): a template
		// VehicleId creates the vehicle kit at spawn, so the creature
		// IsVehicle() from birth. The kit lands only on the fresh-motion
		// branch (never on re-materialization, where it would clobber
		// seats/passengers or resurrect a deliberately removed kit),
		// and only when a Vehicle.dbc entry exists — C++
		// Unit::CreateVehicleKit returns false without one. Covers DB
		// spawns and temp summons alike: summonTempCreature funnels
		// through motionFor. The combat-target materialization path
		// (combat.go) still bypasses this funnel.
		if st.VehicleID != 0 && s.Data != nil {
			if _, ok, err := s.Data.Vehicle(st.VehicleID); err == nil && ok {
				if kit := s.createVehicleKit(mapID, instanceID, motion.GUID, st.VehicleID, entry, false); kit != nil {
					s.applyVehicleCtorNPCFlag(motion, kit)
					applyVehicleDisplayPower(motion, kit)
				}
			}
		}
	}
	if created {
		// Creature_SelectLevel analog: a freshly materialized creature gets
		// its AutoBalance attributes computed before it acts.
		s.autoBalanceModifyCreatureAttributes(ctx, motion, true)
	}
	motion.Refreshed = time.Now()
	return motion, created
}

func (s *Server) relocateTransportCreatureMotions(ctx context.Context, passengers []creatureSpawn) {
	if s == nil || len(passengers) == 0 {
		return
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	now := time.Now()
	for _, passenger := range passengers {
		if passenger.GUID == 0 || passenger.Entry == 0 || passenger.TransportGUID == 0 {
			continue
		}
		key := creatureWorldGUID(passenger.GUID, passenger.Entry)
		isNew := s.motionMapLocked(passenger.Map, passenger.InstanceID)[key] == nil
		motion, _ := s.motionForLocked(ctx, passenger.GUID, passenger.Entry, passenger.Map, passenger.InstanceID, passenger.X, passenger.Y, passenger.Z, passenger.Orientation, 0, 0, passenger.WalkSpeed, passenger.RunSpeed, passenger.Health)
		motion.TransportGUID = passenger.TransportGUID
		motion.Map, motion.InstanceID = passenger.Map, passenger.InstanceID
		// CreateNPCPassenger/SummonPassenger IGNORE_PATHFINDING hack
		// (Transport.cpp:326-328,482-484): transport models are not
		// in the map's dynamic LoS, so deck passengers never pathfind.
		motion.ScriptUnitState |= unitStateIgnorePathfinding
		motion.HomeX, motion.HomeY, motion.HomeZ = passenger.X, passenger.Y, passenger.Z
		motion.HomeO = passenger.Orientation
		motion.X, motion.Y, motion.Z, motion.Orientation = passenger.X, passenger.Y, passenger.Z, passenger.Orientation
		// CreatureRelocation (Transport.cpp:717) is position-only:
		// clearing movement every moved tick snapped a deck
		// creature in combat/escort back to its offset and
		// cancelled its path. Movement state resets only on
		// materialize (isNew), as at CreateNPCPassenger.
		if isNew {
			motion.Moving, motion.MoveType, motion.Wander = false, 0, 0
			motion.PathID, motion.Points, motion.NextIdx = 0, nil, 0
			motion.MoveEnds = time.Time{}
		}
		motion.Refreshed = now
		if isNew {
			motion.Health = creatureSpawnHealth(passenger.RegenerateHealth, passenger.Health, motion.MaxHealth, s.creatureRankHealthMod(motion.Rank))
		}
	}
}

func (s *Server) unloadTransportCreatureMotions(mapID uint32, transportGUID uint64, passengers []creatureSpawn) {
	if s == nil || len(passengers) == 0 || transportGUID == 0 {
		return
	}
	var removed []*creatureMotion
	s.motionMu.Lock()
	for _, passenger := range passengers {
		key := creatureWorldGUID(passenger.GUID, passenger.Entry)
		if motion := s.motionMapLocked(mapID, passenger.InstanceID)[key]; motion != nil && motion.Map == mapID && motion.InstanceID == passenger.InstanceID && motion.TransportGUID == transportGUID {
			delete(s.motionMapLocked(mapID, passenger.InstanceID), key)
			removed = append(removed, motion)
		}
	}
	s.motionMu.Unlock()
	// RemoveFromWorld (Creature.cpp:319-320): an unloaded passenger
	// leaves its formation group.
	for _, motion := range removed {
		s.removeFormationMember(context.Background(), motion)
	}
}

// atEngageDismount mirrors the Dismount leg of Creature::AtEngage
// (Creature.cpp:3435-3436): a creature entering combat dismounts unless
// its template carries CREATURE_TYPE_FLAG_MOUNTED_COMBAT_ALLOWED
// (creatureTypeFlagMountedCombatAllowed). Unit::Dismount (Unit.cpp:8365)
// early-returns when not mounted (UNIT_FLAG_MOUNT 0x08000000 is
// IsMounted); otherwise it clears UNIT_FIELD_MOUNTDISPLAYID and the
// flag. MountKnown forces the 0 clear into the update mask, mirroring
// the Dismount bridge. No motionMu here — the callers own the motion,
// as with atEngageSetHomePosition below.
func atEngageDismount(motion *creatureMotion) {
	if motion == nil || motion.TypeFlags&creatureTypeFlagMountedCombatAllowed != 0 {
		return
	}
	if motion.UnitFlags&0x08000000 == 0 { // not IsMounted
		return
	}
	motion.Mount = 0
	motion.UnitFlags &^= 0x08000000
	motion.MountKnown = true
}

// atEngageSetHomePosition mirrors the SetHomePosition leg of
// Creature::AtEngage (Creature.cpp:3446-3447): when the current
// movement generator is WAYPOINT_MOTION_TYPE or POINT_MOTION_TYPE,
// or the AI is escorted (AI()->IsEscorted()), the home position
// becomes the creature's current position. The generator test reuses
// the creatureMovementType derivation without taking motionMu (the
// callers own the motion here): a script spline in flight stamps its
// type, otherwise a waypoint patrol (MoveType 2 with a loaded path)
// counts. The waypoint leg is nearly vacuous in Go — the waypoint
// DoUpdate arm already refreshes home to each leg destination — but
// the escort leg is live: an escorted creature engages away from its
// spawn and must evade back to the engage point, not the spawn. The
// pet-speed leg of AtEngage is a verified no-op in Go (tick 376:
// the minion-follow catchup arm is dead at engage — combat state is
// set before NotifyAICombat — the RUN fold is refreshed on every aura
// change, and SWIM/FLIGHT have no Go creature model).
func atEngageSetHomePosition(motion *creatureMotion) {
	if motion == nil {
		return
	}
	homeMotion := false
	if motion.Moving && time.Now().Before(motion.MoveEnds) &&
		(motion.ScriptMoveType == movementGeneratorWaypoint || motion.ScriptMoveType == movementGeneratorPoint) {
		homeMotion = true
	}
	if motion.MoveType == 2 && len(motion.Points) > 0 {
		homeMotion = true
	}
	if !homeMotion && !motion.IsEscorted() {
		return
	}
	motion.HomeX, motion.HomeY, motion.HomeZ = motion.X, motion.Y, motion.Z
	motion.HomeO = motion.Orientation
}

// creatureAtEngage is the lock-free leg set of Creature::AtEngage
// (Creature.cpp:3431-3453) every fresh-engage site runs: the
// _isEngaged latch (CreatureAI::EngagementStart, CreatureAI.cpp:
// 270-280), the dismount leg, and the home-position leg, in C++
// order. The pet/guardian UpdateSpeed leg (3438-3444) is not here:
// refreshCreatureRunSpeedMotionFrom takes motionMu and these sites
// hold it — pets refresh RUN/FLIGHT every tick (pet_combat.go
// PetAI tail) and the minion-follow borrow reads InCombat live, so
// the banked rate converges on the next tick; SWIM and guardian
// rates are the residual. JustEngagedWith and the formation leg
// stay at the call sites (they need ctx/target). A trigger runs
// NullCreatureAI, whose JustStartedThreateningMe/JustEnteredCombat
// are empty (PassiveAI.h:57-58): it never engages, so no leg runs.
func creatureAtEngage(motion *creatureMotion) {
	if motion == nil || motion.FlagsExtra&creatureFlagExtraTrigger != 0 {
		return
	}
	motion.Engaged = true
	atEngageDismount(motion)
	atEngageSetHomePosition(motion)
}

// creatureIsEngaged is Creature::IsEngaged (Creature.cpp:3424-3429):
// the AI _isEngaged latch, false with no AI. Go motions always carry
// an AI model except triggers (NullCreatureAI never engages). The
// InCombat leg backstops engage sites that set combat without the
// AtEngage legs (healing-assist casters, bare SetInCombatWith), so
// the latch only adds the engaged-but-out-of-combat window C++
// keeps between CombatStop and EngagementOver.
func creatureIsEngaged(motion *creatureMotion) bool {
	if motion == nil || motion.FlagsExtra&creatureFlagExtraTrigger != 0 {
		return false
	}
	return motion.Engaged || motion.InCombat
}

// creatureAtDisengage is Creature::AtDisengage (Creature.cpp:
// 3455-3469) minus the pet/guardian UpdateSpeed leg (see
// creatureAtEngage): the _isEngaged latch clears
// (CreatureAI::EngagementOver), and a live creature still carrying
// UNIT_DYNFLAG_TAPPED has UNIT_DYNAMIC_FLAGS overwritten with the
// template value — the full overwrite, not a tapped clear, so
// script-set dynamic flags die with it. On the evade funnel the
// tap reset ahead of it (SetLootRecipient(nullptr) twin) already
// cleared TAPPED, matching C++ order, so the reset only fires on
// disengages that skip that leg. The UNIT_STATE_ATTACK_PLAYER
// clear has no per-creature Go model (lua_worldobject_range.go
// creatureIsAttackingPlayer note). Caller owns the motion and
// broadcasts DynamicFlags if it changed.
func creatureAtDisengage(motion *creatureMotion) {
	if motion == nil {
		return
	}
	motion.Engaged = false
	if motion.Health > 0 && motion.DynamicFlags&unitDynFlagTapped != 0 {
		motion.DynamicFlags = motion.TemplateDynamicFlags
	}
}

func (s *Server) triggerCreatureAggro(ctx context.Context, creatureGUID, playerGUID uint64, fromAttack bool) {
	playerSess := s.findSessionByGUID(playerGUID)
	mapID, instanceID := uint32(0), uint32(0)
	if playerSess != nil && playerSess.player != nil {
		mapID, instanceID = playerSess.player.Map, playerSess.player.InstanceID
	}
	s.motionMu.Lock()
	if playerSess == nil {
		// Creature-victim engage (AttackStart funnel S1): the victim has no
		// session, so its map/instance cannot seed the engager lookup — a
		// 0,0 lookup would miss the engager and the DB fallback would
		// materialize a wrong-instance duplicate. Derive both from the
		// engager motion itself, which the bridge closure already knows
		// lives on its own map/instance.
		for key := range s.instanceCreatureMotion {
			if m := s.findCreatureMotionLocked(key.MapID, key.InstanceID, creatureGUID); m != nil {
				mapID, instanceID = m.Map, m.InstanceID
				break
			}
		}
	}
	enteredCombat := false
	// Set when the DB fallback below materializes a fresh vehicle
	// kit: AIM_Initialize Reset (Creature.cpp:1085) arms
	// ApplyAllImmunities at spawn, but that helper takes motionMu
	// itself, so it runs after this function's unlocks.
	var freshVehicleMotion *creatureMotion
	guid := uint32(creatureGUID & 0x00FFFFFF)
	entry := uint32((creatureGUID >> 24) & 0x00FFFFFF)
	stdKey := creatureWorldGUID(guid, entry)
	motion := s.findCreatureMotionLocked(mapID, instanceID, creatureGUID)
	if motion == nil && s.WorldStore != nil && s.WorldStore.DB != nil {
		var x, y, z, o float64
		var mapID, faction, curHealth int64
		var name, scriptName, spawnScriptName string
		if err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT c.map, c.position_x, c.position_y, c.position_z, c.position_o,
			COALESCE(t.faction, 0), COALESCE(t.name, ''), COALESCE(t.ScriptName, ''), COALESCE(c.ScriptName, ''), COALESCE(c.curhealth, 0)
			FROM creature AS c
			JOIN creature_template AS t ON t.entry = c.id
			WHERE c.guid = ?`, guid).Scan(&mapID, &x, &y, &z, &o, &faction, &name, &scriptName, &spawnScriptName, &curHealth); err == nil {
			// Creature::GetScriptId (Creature.cpp:2872-2879): the spawn
			// row's ScriptName wins over the template's.
			if spawnScriptName != "" {
				scriptName = spawnScriptName
			}
			st := s.loadCreatureStats(ctx, entry)
			// Creature::SelectLevel (Creature.cpp:1489-1498): a lazily
			// materialized creature is a spawn — roll as motionForLocked.
			levelKnown := false
			if rolled := selectCreatureLevel(st.MinLevel, st.Level); rolled != st.Level {
				st = s.loadCreatureStatsAtLevel(ctx, entry, rolled)
				levelKnown = true
			}
			s.applyCreatureMovementOverride(ctx, &st, guid)
			health := st.Health
			if curHealth > 0 {
				health = uint32(curHealth)
			}
			if st.MaxHealth > 0 && health > st.MaxHealth {
				health = st.MaxHealth
			}
			motion = &creatureMotion{
				GUID:       creatureGUID,
				LootMode:   lootModeDefault,
				Entry:      entry,
				Map:        uint32(mapID),
				InstanceID: instanceID,
				HomeX:      float32(x),
				HomeY:      float32(y),
				HomeZ:      float32(z),
				SpawnX:     float32(x),
				SpawnY:     float32(y),
				SpawnZ:     float32(z),
				SpawnO:     float32(o),
				SpawnKnown: true,
				X:          float32(x),
				Y:          float32(y),
				Z:          float32(z),
				Speed:      creatureBaseWalkSpeed,
				RunSpeed:   creatureBaseRunSpeed,
				Faction:    uint32(faction),
				Level:      st.Level,
				LevelKnown: levelKnown,
				Health:     health,
				// Creature::ResetPlayerDamageReq (Creature.h:324): GetHealth()/2.
				PlayerDamageReq:    health / 2,
				MaxHealth:          st.MaxHealth,
				BaseMaxHealth:      st.MaxHealth,
				Armor:              st.Armor,
				MinDamage:          st.MinDamage,
				MaxDamage:          st.MaxDamage,
				AttackTime:         st.AttackTime,
				RangedAttackTime:   st.RangedAttackTime,
				CombatReach:        st.CombatReach,
				UnitFlags:          st.UnitFlags,
				FlagsExtra:         st.FlagsExtra,
				TypeFlags:          st.TypeFlags,
				Rank:               st.Rank,
				NPCFlags:           st.NPCFlags,
				UnitClass:          st.UnitClass,
				CanFly:             st.CanFly,
				MoveGround:         st.MoveGround,
				MoveSwim:           st.MoveSwim,
				MoveChase:          st.MoveChase,
				MoveRandom:         st.MoveRandom,
				MoveFlight:         st.MoveFlight,
				MoveRooted:         st.MoveRooted,
				ScriptRooted:       st.MoveRooted, // Creature::LoadTemplateRoot (Creature.cpp:1845-1848): a rooted movement template roots the creature at materialization
				HoverHeight:        st.HoverHeight,
				MechanicImmuneMask: st.MechanicImmuneMask,
				// Creature::RegenerateHealth template leg (Creature.cpp:559):
				// RegenHealth=0 seeds the regen lock at spawn.
				RegenHealthDisabled: !st.RegenHealth,
				MoveKnown:           true,
				ReactState:          st.ReactState,
				ReactStateKnown:     st.ReactStateKnown,
				CreatureType:        st.CreatureType,
				AIName:              st.AIName,
				Name:                name,
				ScriptName:          scriptName,
				// Creature::LoadFromDB (Creature.cpp:651): the last-used
				// script id is banked at load, so the first gossip select
				// after spawn never trips the reload guard.
				LastUsedScriptID:      scriptIDForName(scriptName),
				LastUsedScriptIDKnown: true,
				BaseScale:             st.Scale,
				DisplayID:             st.Model, // UNIT_FIELD_DISPLAYID init: template-native display (Creature::GetNativeDisplayId); Lua SetDisplayId overrides via DisplayIDKnown
				NativeDisplayID:       st.Model, // UNIT_FIELD_NATIVEDISPLAYID init: same template model; Lua SetNativeDisplayId overrides, seatCreatureEntry re-seats on entry change
			}
			// Creature::UpdateLevelDependantStats (Creature.cpp:1519-1530):
			// SetCreateMana runs for every class; only paladin/mage get the
			// max-mana field set at full power (0 hides the bar otherwise).
			motion.BaseMaxPowers[0] = st.Mana
			if st.UnitClass == 2 || st.UnitClass == 8 {
				motion.MaxPowers[0] = st.Mana
				motion.Powers[0] = st.Mana
				motion.MaxMana = st.Mana
				motion.Mana = st.Mana
			}
			motions := s.motionMapLocked(motion.Map, instanceID)
			motions[creatureGUID] = motion
			motions[stdKey] = motion
			// Creature::CreateFromProto (Creature.cpp:1657) twin, same
			// as the motionForLocked fresh-motion branch: this fallback
			// runs only when no tracked motion exists, so a template
			// VehicleId creates the kit on first materialization,
			// gated on a Vehicle.dbc entry like Unit::CreateVehicleKit.
			if st.VehicleID != 0 && s.Data != nil {
				if _, ok, err := s.Data.Vehicle(st.VehicleID); err == nil && ok {
					if kit := s.createVehicleKit(motion.Map, instanceID, creatureGUID, st.VehicleID, entry, false); kit != nil {
						s.applyVehicleCtorNPCFlag(motion, kit)
						applyVehicleDisplayPower(motion, kit)
						freshVehicleMotion = motion
					}
				}
			}
		}
	}
	if motion != nil && motion.Health > 0 {
		// DealDamage -> AddThreat -> SetInCombatWith succeeds for
		// REACT_PASSIVE (nothing in CanBeginCombat excludes it), so a
		// damaged passive creature enters combat; PassiveAI::UpdateAI
		// then does nothing and CreatureAI::UpdateVictim (CreatureAI.cpp:
		// 240-264) holds combat without attacking — the motion tick's
		// passive arm below is that twin. Sight/assist engages stay
		// out: the MoveInLOS scan and the assist funnel already exclude
		// passive creatures, and fromAttack=false keeps this gate as
		// their backstop.
		if isCreaturePassive(motion) && !fromAttack {
			s.motionMu.Unlock()
			if freshVehicleMotion != nil {
				s.applyVehicleImmunities(freshVehicleMotion)
			}
			return
		}
		if motion.Evading {
			s.motionMu.Unlock()
			if freshVehicleMotion != nil {
				s.applyVehicleImmunities(freshVehicleMotion)
			}
			return
		}
		// CombatManager::CanBeginCombat (CombatManager.cpp:31-65): the
		// AddThreat gate above stops the threat ref, but this funnel
		// also sets InCombat and fires the engage arms itself, so the
		// same gate runs here first — otherwise a NO_COMBAT creature
		// would still enter combat from the assist radius. The
		// attacker resolves from the already-held lock when it is a
		// creature (playerSess == nil); a player attacker rides sess.
		var attackerVM *creatureMotion
		if playerSess == nil {
			attackerVM = s.findCreatureMotionLocked(mapID, instanceID, playerGUID)
		}
		if !s.canBeginCombatWith(motion, playerGUID, playerSess, attackerVM) {
			s.motionMu.Unlock()
			if freshVehicleMotion != nil {
				s.applyVehicleImmunities(freshVehicleMotion)
			}
			return
		}
		if motion.ThreatMgr == nil {
			motion.ThreatMgr = NewThreatManager(motion)
		}
		if motion.BossAI == nil {
			motion.BossAI = getBossAIForCreature(motion, motion.ScriptName)
		}
		// Unit::EngageWithTarget (Unit.cpp:8429-8438) seeds 0.0f threat with
		// ignoreModifiers/ignoreRedirects; the add still registers the entry
		// and runs the victim leg (ThreatManager::AddThreat new-target arm).
		s.creatureAddThreat(motion, playerGUID, 0.0, true, playerSess, attackerVM)
		if !motion.InCombat {
			enteredCombat = true
			// Creature::AtEngage (Creature.cpp:3435-3436): entering
			// combat dismounts unless the template allows mounted
			// combat; the home leg (3446-3447) follows in C++ order.
			creatureAtEngage(motion)
			s.broadcastAIReactionAt(motion.Map, motion.InstanceID, creatureGUID, 2, motion.X, motion.Y, motion.Z, motion.PhaseMask)
			startPkt := buildAttackStart(creatureGUID, playerGUID)
			if playerSess != nil {
				_ = playerSess.write(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, true)
				s.broadcastToVisibleSetLocked(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, playerSess)
			} else {
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
			}
			if motion.BossAI != nil {
				if playerSess != nil {
					s.beginInstanceEncounter(motion, playerSess.player)
				}
				// BossAI::_JustEngagedWith (ScriptedCreature.cpp:541):
				// me->setActive(true) — the creature joins
				// m_activeNonPlayers, so its grid stays loaded and it
				// keeps updating (and sight-aggroing creatures) with no
				// players on the map. Ordinary creatures never set this.
				motion.Active = true
				motion.BossAI.OnAggro(ctx, s, motion, playerGUID)
			}
		}
		motion.TargetGUID = motion.ThreatMgr.GetCurrentVictim()
		motion.InCombat = true
		if enteredCombat {
			applyBossBoundary(motion)
		}
		motion.Moving = false
		// CombatAI::JustEngagedWith / CasterAI::JustEngagedWith pre-arm
		// (CombatAI.cpp:76-88, 139-162): AICOND_COMBAT template spells get
		// their first event scheduled here, inside the motion lock.
		// VehicleAI is not a CombatAI subclass and has no JustEngagedWith
		// spell arm, so a damage-engaged vehicle gets no pre-arm.
		if enteredCombat && !s.isVehicleAI(motion) {
			if motion.AIName == "CasterAI" {
				// motionMu is held here: no creature-motion lookup for
				// target positions (see resolveAISpellTargetGUID).
				s.scheduleCasterAISpellEvents(ctx, motion, motion.TargetGUID, time.Now(), nil, false)
			} else {
				s.scheduleAISpellEvents(motion, time.Now())
			}
		}
	}
	// The Lua enter-combat hook must run outside the motion lock: hook
	// handlers call back into creature methods that take it themselves.
	// Reference: Eluna CREATURE_EVENT_ON_ENTER_COMBAT (event 1), fired when
	// the creature freshly enters combat, mirroring the OnAggro above.
	fireMotion := motion
	firePlayerGUID := playerGUID
	s.motionMu.Unlock()
	if freshVehicleMotion != nil {
		s.applyVehicleImmunities(freshVehicleMotion)
	}
	// CreatureGroup::MemberEngagingTarget (CreatureGroups.cpp:226-255) via
	// Creature::AtEngage (Creature.cpp:3431-3453): formation assists fire on
	// fresh engages only (enteredCombat) — in C++ they ride AtEngage, not
	// every damage event.
	if enteredCombat && fireMotion != nil {
		s.memberEngagingTarget(ctx, fireMotion, firePlayerGUID)
	}
	// SetInCombatWith is symmetric (CombatManager.cpp:200ff): the
	// victim enters combat with the engage, not at first swing.
	if enteredCombat && playerSess != nil {
		markPlayerInCombat(ctx, playerSess, creatureGUID)
		playerSess.sendPlayerUpdate()
	}
	if enteredCombat && fireMotion != nil {
		var target any
		if playerSess != nil {
			target = playerSess.luaPlayer()
		} else if found := s.findPlayer(firePlayerGUID); found != nil {
			target = found
		}
		s.fireCreatureLuaEvent(ctx, fireMotion, scripting.CreatureEventOnEnterCombat, target)
	}
	if enteredCombat && fireMotion != nil && !s.isVehicleAI(fireMotion) {
		// CombatAI::JustEngagedWith / CasterAI::JustEngagedWith
		// (CombatAI.cpp:76-88, 139-162): AICOND_AGGRO template spells are
		// cast once at the engage victim, non-triggered; the AICOND_COMBAT
		// event pre-arm ran inside the motion lock above.
		s.castAggroConditionSpells(ctx, fireMotion, firePlayerGUID)
		// SmartAI::JustEngagedWith (SmartAI.cpp:562-568) runs
		// InterruptNonMeleeSpells(false) before ProcessEventsFor(
		// SMART_EVENT_AGGRO, enemy) — SmartAI only: CombatAI/CasterAI
		// JustEngagedWith schedule template spells and never interrupt,
		// so a non-SmartAI creature mid-cast keeps casting on engage.
		// The interrupt twin (interruptCreatureNonMeleeCasts) runs here,
		// after the motion lock, with its cancel packets on the
		// death-state arm pattern (the unlocked call matches
		// creaturemotion.go:4706).
		if fireMotion.AIName == "SmartAI" {
			for _, arm := range s.interruptCreatureNonMeleeCasts(fireMotion) {
				s.sendCreatureInterruptPackets(fireMotion, arm)
			}
		}
		// SmartAI::JustEngagedWith (SmartAI.cpp:562-568) runs
		// ProcessEventsFor(SMART_EVENT_AGGRO, enemy); the SmartAI engine
		// (smart_ai.go) dispatches it here, after the motion lock.
		s.smartProcessEvents(ctx, fireMotion, smartEventAggro, firePlayerGUID, 0, 0)
	}
	// Unit::Attack (Unit.cpp:5737) fires Creature::CallAssistance on every
	// attack — the flag gates it to once per engagement — so the radius
	// assist arms on every triggerCreatureAggro call, not just fresh
	// engages. fireMotion may be nil when the spawn lookup failed.
	s.callCreatureAssistance(ctx, fireMotion)
}

// engageAttackedTargetOwner is Unit::AtTargetAttacked's owner leg
// (Unit.cpp:8971-8973): when a unit is attacked, its charmer-or-owner
// also engages the attacker. GetCharmerOrOwner() is the charmer when
// charmed, else the owner (Unit.h:1175). The target's own engage rides
// the triggerCreatureAggro call at the same attack site; this leg only
// adds the owner, so it is called at the AtTargetAttacked sites (player
// melee/ranged swings, spell hit/reflect/launch, pet spell damage) and
// never from the assist / MoveInLOS / Lua-AttackStart funnels, which
// engage via EngageWithTarget alone in C++. A player owner enters combat
// with the attacker (markPlayerInCombat); a creature owner engages via
// triggerCreatureAggro. The cascade is one level in practice — a pet's
// owner is a player, a charmed creature's charmer carries no owner of
// its own — and the self-guard below stops a self-owned loop. A dead
// target engages nobody, matching triggerCreatureAggro's Health>0 gate.
func (s *Server) engageAttackedTargetOwner(ctx context.Context, creatureGUID, attackerGUID uint64) {
	if s == nil || creatureGUID == 0 || attackerGUID == 0 {
		return
	}
	var ownerGUID uint64
	s.motionMu.Lock()
	for key := range s.instanceCreatureMotion {
		if m := s.findCreatureMotionLocked(key.MapID, key.InstanceID, creatureGUID); m != nil {
			if m.Health == 0 {
				break
			}
			if m.CharmerGUID != 0 {
				ownerGUID = m.CharmerGUID
			} else {
				ownerGUID = m.OwnerGUID
			}
			break
		}
	}
	s.motionMu.Unlock()
	if ownerGUID == 0 || ownerGUID == attackerGUID || ownerGUID == creatureGUID {
		return
	}
	if sess := s.findSessionByGUID(ownerGUID); sess != nil {
		markPlayerInCombat(ctx, sess, attackerGUID)
		return
	}
	s.triggerCreatureAggro(ctx, ownerGUID, attackerGUID, true)
}

// motionFieldPhaseMask is the field-only phase mask read for sweeps
// holding motionMu: an unset mask reads PHASEMASK_NORMAL (1), a known
// mask reads verbatim (an explicit 0 is invisible to every phase).
// The auraMu-guarded phase-override store stays out, matching the
// flee-to-assistance search.
func motionFieldPhaseMask(m *creatureMotion) uint32 {
	if m == nil {
		return 1
	}
	if m.PhaseMaskKnown {
		return m.PhaseMask
	}
	if m.PhaseMask != 0 {
		return m.PhaseMask
	}
	return 1
}

// callCreatureAssistance mirrors Creature::CallAssistance
// (Creature.cpp:2402-2425): once per engagement (m_AlreadyCallAssistance,
// gated here; reset on combat stop and death), same-faction, aggressive,
// unengaged creatures within CONFIG_CREATURE_FAMILY_ASSISTANCE_RADIUS
// (default 10.0) and in the caller's line of sight are gathered
// (AnyAssistCreatureInRangeCheck, GridNotifiers.h:1263-1288); after
// CONFIG_CREATURE_FAMILY_ASSISTANCE_DELAY (default 1500ms) the
// AssistDelayEvent arm re-checks Creature::CanAssistTo per assistant and
// engages the victim with a zero-threat seed (Unit::EngageWithTarget,
// Unit.cpp:8429-8438). The C++ m_Events queue has no Go analog: the pending
// assist rides the caller motion (AssistAt/AssistVictim/Assistants) and
// fires from stepCreatureMotion. The !IsPet() && !IsCharmed() leg
// (Creature.cpp:2404) is motionIsPet/Charmed — a creature-owned summon
// (owner set, neither pet nor charmed) may still call assistance.
// The IsNPCBotOrPet() exclusion (Unit.cpp:5737)
// is vacuous: NPC bots are not creature motions.
func (s *Server) callCreatureAssistance(ctx context.Context, caller *creatureMotion) {
	if s == nil || caller == nil || motionIsPet(caller) || caller.Charmed {
		return
	}
	radius := s.Config.CreatureFamilyAssistanceRadius
	// Explicit config 0 fires next update (Creature.cpp:2426
	// CalculateTime(0)); the 1500 default lives in config.go.
	delayMs := s.Config.CreatureFamilyAssistanceDelay
	// Resolve the victim's session before taking motionMu: findSessionByGUID
	// takes sessionsMu, and sessionsMu is never taken under motionMu.
	mapID, instanceID, callerGUID, targetGUID := caller.Map, caller.InstanceID, caller.GUID, caller.TargetGUID
	var enemy playerPos
	enemyOK := false
	if targetGUID != 0 {
		if sess := s.findSessionByGUID(targetGUID); sess != nil && sess.player != nil &&
			sess.player.Map == mapID && sess.player.InstanceID == instanceID {
			enemy = playerPosForAssist(sess)
			enemyOK = true
		}
	}
	s.motionMu.Lock()
	m := s.findCreatureMotionLocked(mapID, instanceID, callerGUID)
	// Re-check !IsPet() && !IsCharmed() on the live motion: the
	// pre-lock read rode the caller's possibly-stale pointer.
	if m == nil || m.AlreadyCallAssistance || m.TargetGUID == 0 || motionIsPet(m) || m.Charmed {
		s.motionMu.Unlock()
		return
	}
	// AttackStart funnel S5: a creature victim has no session, so resolve
	// it from the live motion map on the caller's map/instance (the S1
	// engager-derived precedent; cross-instance creatures never assist,
	// matching C++'s single-Map grid search). A missing motion is the
	// GetVictim()==nil twin: return before setting AlreadyCallAssistance,
	// exactly like the player path's enemyOK miss. A present motion feeds
	// the generic CanAssistTo enemy party, which carries the creature-only
	// enemy-evade leg (Creature.cpp:2468-2470) the playerPos-typed funnel
	// check calls vacuous.
	var creatureEnemy assistParty
	if !enemyOK && targetGUID != 0 {
		if victim := s.findCreatureMotionLocked(mapID, instanceID, targetGUID); victim != nil {
			creatureEnemy = assistParty{ok: true, faction: victim.Faction, evading: victim.Evading}
			enemyOK = true
		}
	}
	if !enemyOK || m.TargetGUID != targetGUID {
		s.motionMu.Unlock()
		return
	}
	// Creature::CallAssistance (Creature.cpp:2404-2406): the flag is set
	// even when the radius check below skips the search.
	m.AlreadyCallAssistance = true
	if radius > 0 {
		var gathered []uint64
		motions := s.motionMapLocked(m.Map, m.InstanceID)
		for guid, a := range motions {
			if guid == m.GUID || a == nil {
				continue
			}
			// IsWithinDistInMap's InSamePhase leg (Object.cpp:1240):
			// an assistant phased away from the caller never gathers.
			// Field masks only (the phase-override store is
			// auraMu-guarded; this sweep holds motionMu), unset masks
			// read PHASEMASK_NORMAL — the flee-search precedent.
			if motionFieldPhaseMask(m)&motionFieldPhaseMask(a) == 0 {
				continue
			}
			if creatureEnemy.ok {
				friend := assistParty{ok: true, faction: m.Faction}
				if !s.creatureCanAssistTo(a.Faction, !creatureIsSightAggressive(a), a.Health, a.Evading, a.InCombat, a.UnitFlags, a.FlagsExtra, a.OwnerGUID, a.CharmerGUID, friend, creatureEnemy, true) {
					continue
				}
			} else if !canCreatureAssistTo(s, a, m, enemy) {
				continue
			}
			// AnyAssistCreatureInRangeCheck (GridNotifiers.h:1277-1280):
			// 3D distance, no combat-reach slop, absolute value;
			// IsWithinDistInMap is strict (Position.h:148 IsInDist).
			if distance3D(m.X, m.Y, m.Z, a.X, a.Y, a.Z) >= radius {
				continue
			}
			// GridNotifiers.h:1282-1284: the caller must see the assistant.
			if !s.hasLineOfSight(m.Map, m.X, m.Y, m.Z, a.X, a.Y, a.Z) {
				continue
			}
			gathered = append(gathered, guid)
		}
		if len(gathered) > 0 {
			// One AssistDelayEvent per call (Creature.cpp:2419-2426):
			// queue it beside any still-pending earlier event instead
			// of merging lists and pushing the first event's fire
			// time/victim out to this call's.
			m.AssistQueue = append(m.AssistQueue, pendingCreatureAssist{
				at:         time.Now().Add(time.Duration(delayMs) * time.Millisecond),
				victim:     m.TargetGUID,
				assistants: gathered,
			})
		}
	}
	s.motionMu.Unlock()
}

// playerPosForAssist builds the minimal playerPos the assist hostility check
// needs (isAttackableFaction reads FactionTemplate, Race, Class and
// Reputations), mirroring the battleground.go:1682 construction.
func playerPosForAssist(sess *session) playerPos {
	// Sess rides along for isHostileFaction's contested-guard leg
	// (Object.cpp:2813-2815): a contested-guard assistant is hostile
	// to a contested-PvP player even when the templates are neutral.
	p := playerPos{GUID: sess.playerGUID, Sess: sess}
	if sess.player != nil {
		p.FactionTemplate = sess.effectiveFactionTemplate(sess.player.Race)
		p.Race = sess.player.Race
		p.Class = sess.player.Class
		p.Reputations = playerReputationMap(sess.player.Reputations)
	}
	return p
}

// canCreatureAssistTo mirrors Creature::CanAssistTo (Creature.cpp:2458-2496,
// checkfaction=true path). Caller holds motionMu. The enemy-evading leg
// (Creature.cpp:2468-2470) is vacuous: enemies through this funnel are
// players, which never carry evade state.
func canCreatureAssistTo(s *Server, assistant, caller *creatureMotion, enemy playerPos) bool {
	if s == nil || assistant == nil || caller == nil || assistant == caller {
		return false
	}
	// REACT_AGGRESSIVE (Creature.cpp:2454-2457): passive AND defensive
	// assistants refuse — the same creatureIsSightAggressive gate as
	// the sight scans and the funnel.
	if !creatureIsSightAggressive(assistant) {
		return false
	}
	// we don't need help from non-combatants (Creature.cpp:2475):
	// civilian is its own gate — InitializeReactState leaves it
	// REACT_AGGRESSIVE (the civilian arm is commented out), so the
	// aggressive gate above does not exclude it.
	if assistant.FlagsExtra&0x2 != 0 {
		return false
	}
	// we don't need help from zombies (Creature.cpp:2465); evade mode
	// (Creature.cpp:2468).
	if assistant.Health == 0 || assistant.Evading {
		return false
	}
	// UNIT_FLAG_NON_ATTACKABLE | UNIT_FLAG_NOT_SELECTABLE ||
	// IsImmuneToNPC (Creature.cpp:2477). UNIT_FLAG_NOT_SELECTABLE is
	// 0x02000000 (UnitDefines.h:149).
	if assistant.UnitFlags&(unitFlagNonAttackable|0x02000000|unitFlagImmuneToNPC) != 0 {
		return false
	}
	// skip fighting creature (Creature.cpp:2480); only free creatures
	// (Creature.cpp:2483: GetCharmerOrOwnerGUID) — a charmed assistant
	// with no owner refuses too, as in creatureCanAssistTo.
	if assistant.InCombat || assistant.OwnerGUID != 0 || assistant.CharmerGUID != 0 {
		return false
	}
	// only from same creature faction (Creature.cpp:2486-2490).
	if assistant.Faction != caller.Faction {
		return false
	}
	// skip non hostile to enemy creatures (Creature.cpp:2493-2495):
	// IsHostileTo (GetReactionTo <= REP_HOSTILE), not the attackable
	// at-war extension — an at-war player with friendly standing
	// clamps to neutral (Object.cpp:2820-2823) and draws no assists.
	if !s.isHostileFaction(assistant.Faction, enemy) {
		return false
	}
	return true
}

// assistParty is a resolved CreatureMethods::CanAssistTo friend/enemy: a
// creature motion snapshot or a player position. ok=false means the Lua
// argument did not resolve to a live unit on the assistant's map/instance
// (the Eluna CHECKOBJ failure twin); pets and gameobjects never resolve,
// since Go pet motions live outside the motion map.
type assistParty struct {
	ok       bool
	isPlayer bool
	faction  uint32    // creature Faction, or the player's effective faction template
	evading  bool      // creatures only; players never carry evade state
	pos      playerPos // players only
}

// resolveAssistParty resolves a Lua unit argument to an assist party on the
// assistant's map/instance. Sessions resolve first (player GUIDs never
// carry the 0xF130 creature high bits, so the two namespaces are disjoint);
// creatures resolve through the live motion map. Cross-instance creature
// parties do not resolve: C++ grid checks run on one Map object, so a
// creature on another instance is never in assist range. Callers must not
// hold motionMu: findSessionByGUID takes sessionsMu, and sessionsMu is
// never taken under motionMu.
func (s *Server) resolveAssistParty(arg any, mapID, instanceID uint32) assistParty {
	obj, ok := arg.(*scripting.Object)
	if !ok || obj == nil {
		return assistParty{}
	}
	guid := luaObjectGUID(obj)
	if guid == 0 {
		return assistParty{}
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		pos := playerPosForAssist(sess)
		return assistParty{ok: true, isPlayer: true, faction: pos.FactionTemplate, pos: pos}
	}
	motion := s.findCreatureMotion(mapID, instanceID, guid)
	if motion == nil {
		return assistParty{}
	}
	s.motionMu.Lock()
	faction, evading := motion.Faction, motion.Evading
	s.motionMu.Unlock()
	return assistParty{ok: true, faction: faction, evading: evading}
}

// creatureTemplateFriendlyTo is the creature-vs-creature twin of
// Unit::IsFriendlyTo with no affecting player on either side: the
// friendly leg of creatureTemplateReaction below. It must NOT reuse
// isFriendlyFaction with a synthetic playerPos: that helper takes the
// player-reputation branch, and a race-0 synthetic position can match
// a raceMask-0 faction row's base standing.
func (s *Server) creatureTemplateFriendlyTo(a, b uint32) bool {
	_, friendly := s.creatureTemplateReaction(a, b)
	return friendly
}

// creatureTemplateReaction is the creature-vs-creature leg of
// WorldObject::GetFactionReactionTo (Object.cpp:2806-2840) with no
// affecting player on either side: a missing template on either side
// reads neutral; a's IsHostileTo(b) decides hostile first (even when
// a friend list also matches); IsFriendlyTo in either direction
// decides friendly next; FACTION_TEMPLATE_FLAG_HOSTILE_BY_DEFAULT
// (0x2000, DBCEnums.h:321) decides hostile last. The affecting-player
// legs (contested guard, forced rank, reputation rank/at-war clamp)
// and the same-charmer-or-owner friendly leg of GetReactionTo
// (Object.cpp:2713-2719) stay out: assistParty carries no owner, and
// the assistant itself is always free by the CanAssistTo owner gate.
func (s *Server) creatureTemplateReaction(a, b uint32) (hostile, friendly bool) {
	if s == nil || s.Data == nil {
		return false, false
	}
	at, aFound, aErr := s.Data.FactionTemplate(a)
	bt, bFound, bErr := s.Data.FactionTemplate(b)
	if aErr != nil || bErr != nil || !aFound || !bFound {
		return false, false
	}
	if factionTemplateHostileTo(at, bt) {
		return true, false
	}
	if factionTemplateFriendlyTo(at, bt) || factionTemplateFriendlyTo(bt, at) {
		return false, true
	}
	if at.Flags&0x00002000 != 0 {
		return true, false
	}
	return false, false
}

// creatureCanAssistTo is the Lua CreatureMethods::CanAssistTo twin
// (CreatureMethods.h:76-88, Creature.cpp:2458-2496) with both
// checkfaction arms. Unlike the assist funnel's canCreatureAssistTo it
// does NOT exclude the assistant assisting itself: C++ has no self gate,
// so an unengaged creature assisting itself passes the same gates. The
// caller passes a motion snapshot's fields, never a locked motion: the
// faction helpers read DBC data, which the funnel already reads under
// motionMu, but Lua surfaces must not nest sessionsMu under motionMu.
func (s *Server) creatureCanAssistTo(assistantFaction uint32, assistantNonAggressive bool, assistantHealth uint32, assistantEvading, assistantInCombat bool, assistantUnitFlags, assistantFlagsExtra uint32, assistantOwnerGUID, assistantCharmerGUID uint64, friend, enemy assistParty, checkfaction bool) bool {
	if !friend.ok || !enemy.ok {
		return false
	}
	// REACT_AGGRESSIVE (Creature.cpp:2454-2457): passive AND defensive
	// assistants refuse — the caller passes !creatureIsSightAggressive,
	// the same gate as the sight scans.
	if assistantNonAggressive {
		return false
	}
	// we don't need help from non-combatants (Creature.cpp:2475):
	// civilian is its own gate — it keeps REACT_AGGRESSIVE, so the
	// aggressive gate above does not exclude it.
	if assistantFlagsExtra&0x2 != 0 {
		return false
	}
	// we don't need help from zombies (Creature.cpp:2465); evade mode
	// (Creature.cpp:2468).
	if assistantHealth == 0 || assistantEvading {
		return false
	}
	// or if enemy is in evade mode (Creature.cpp:2468-2470); players
	// never carry evade state, so only creature enemies check.
	if !enemy.isPlayer && enemy.evading {
		return false
	}
	// UNIT_FLAG_NON_ATTACKABLE | UNIT_FLAG_NOT_SELECTABLE ||
	// IsImmuneToNPC (Creature.cpp:2477).
	if assistantUnitFlags&(unitFlagNonAttackable|0x02000000|unitFlagImmuneToNPC) != 0 {
		return false
	}
	// skip fighting creature (Creature.cpp:2480); only free creatures
	// (Creature.cpp:2483) — pets/charmed carry OwnerGUID, charmed
	// victims carry CharmerGUID (GetCharmerOrOwnerGUID twin).
	if assistantInCombat || assistantOwnerGUID != 0 || assistantCharmerGUID != 0 {
		return false
	}
	// only from same creature faction (Creature.cpp:2486-2490), else
	// friendly to the friend (Creature.cpp:2490-2492).
	if checkfaction {
		if assistantFaction != friend.faction {
			return false
		}
	} else {
		if friend.isPlayer {
			// Contested-guard leg (Object.cpp:2813-2815): hostile to
			// a contested-PvP friend is never friendly.
			if s.creatureContestedHostile(assistantFaction, friend.pos.Sess) {
				return false
			}
			if !s.isFriendlyFaction(assistantFaction, friend.pos) {
				return false
			}
		} else if !s.creatureTemplateFriendlyTo(assistantFaction, friend.faction) {
			return false
		}
	}
	// skip non hostile to enemy creatures (Creature.cpp:2493-2495):
	// IsHostileTo, not the attackable at-war extension (see
	// canCreatureAssistTo); the creature arm is the exact
	// GetFactionReactionTo hostile leg, not the chain-target
	// different-template fallback.
	if enemy.isPlayer {
		if !s.isHostileFaction(assistantFaction, enemy.pos) {
			return false
		}
	} else if hostile, _ := s.creatureTemplateReaction(assistantFaction, enemy.faction); !hostile {
		return false
	}
	return true
}

// creatureAttackTarget is one resolved CreatureMethods::CanStartAttack
// target: a live player session or creature motion on the caller's
// map/instance. ok=false is the Eluna CHECKOBJ failure twin; the
// bindings error on it like GetAttackDistance does. Sessions resolve
// first (player GUIDs never carry the 0xF130 creature high bits), so
// callers must not hold motionMu: findSessionByGUID takes sessionsMu,
// and sessionsMu is never taken under motionMu.
type creatureAttackTarget struct {
	ok               bool
	isPlayer         bool
	guid             uint64
	level            uint32
	detected         int32
	x, y, z          float32
	unitFlags        uint32
	faction          uint32
	creatureType     uint32
	playerControlled bool
	health           uint32
	evading          bool
	dead             bool
	isGM             bool
	feignDeath       bool
	combatReach      float32
	pos              playerPos       // players only, for the faction helpers
	sess             *session        // players only, for stealth detection
	victim           *creatureMotion // creatures only, for the CanDetect leg
}

// creatureAttackTargetResolve resolves a Lua Unit argument for
// CanStartAttack on the caller's map/instance.
func (s *Server) creatureAttackTargetResolve(arg any, mapID, instanceID uint32) creatureAttackTarget {
	if s == nil {
		return creatureAttackTarget{}
	}
	obj, ok := arg.(*scripting.Object)
	if !ok || obj == nil {
		return creatureAttackTarget{}
	}
	guid := luaObjectGUID(obj)
	if guid == 0 {
		return creatureAttackTarget{}
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
		pl := sess.player
		pos := playerPos{Map: pl.Map, InstanceID: pl.InstanceID, X: pl.X, Y: pl.Y, Z: pl.Z, GUID: sess.playerGUID, Race: pl.Race, Class: pl.Class, Level: pl.Level, IsGM: (pl.ExtraFlags&playerExtraGMOn != 0) || (pl.PlayerFlags&playerFlagGM != 0), IsDead: (pl.Health == 0 && pl.MaxHealth > 0) || pl.PlayerFlags&playerFlagGhost != 0, FactionTemplate: sess.effectiveFactionTemplate(pl.Race), Reputations: playerReputationMap(pl.Reputations), Sess: sess}
		return creatureAttackTarget{ok: true, isPlayer: true, guid: guid, level: uint32(pl.Level), detected: sess.totalAuraModifier(spellAuraModDetectedRange), x: pl.X, y: pl.Y, z: pl.Z, unitFlags: pl.UnitFlags | unitFlagPlayerControlled, playerControlled: true, dead: pos.IsDead, isGM: pos.IsGM, feignDeath: sess.hasAuraType(spellAuraFeignDeath), combatReach: pl.CombatReach, pos: pos, sess: sess}
	}
	target := s.findCreatureMotion(mapID, instanceID, guid)
	if target == nil {
		return creatureAttackTarget{}
	}
	s.motionMu.Lock()
	tgt := creatureAttackTarget{ok: true, guid: guid, level: target.Level, detected: s.creatureAuraTypeSum(creatureAuraKeyForMotion(target), spellAuraModDetectedRange), x: target.X, y: target.Y, z: target.Z, unitFlags: target.UnitFlags, faction: target.Faction, creatureType: target.CreatureType, playerControlled: target.UnitFlags&unitFlagPlayerControlled != 0, health: target.Health, dead: target.Health == 0, feignDeath: target.UnitFlags2&unitFlag2FeignDeath != 0, evading: target.Evading, combatReach: target.CombatReach, victim: target}
	s.motionMu.Unlock()
	return tgt
}

// accessiblePlaceTarget resolves the Eluna CHECKOBJ<Creature> target of
// Unit::IsInAccessiblePlaceFor (UnitMethods.h:104, Unit.cpp:3268): a
// creature object on the caller's map/instance contributes its
// CanSwim/CanWalk/CanFly triple (CanFly is the creatureCanFlyMotion twin:
// template flag, the live SetCanFly slot, or the live disable-gravity
// slot). A player object, a bare number, or an unresolvable GUID errors,
// the CHECKOBJ failure twin (CanStartAttack precedent); the receiver's
// own swim/walk flags are never consulted for the target.
func (s *Server) accessiblePlaceTarget(arg any, mapID, instanceID uint32) (swim, walk, fly bool, err error) {
	obj, ok := arg.(*scripting.Object)
	if !ok || obj == nil || obj.Type != "Creature" {
		return false, false, false, fmt.Errorf("IsInAccessiblePlaceFor requires a Creature target")
	}
	guid := luaObjectGUID(obj)
	if guid == 0 {
		return false, false, false, fmt.Errorf("IsInAccessiblePlaceFor requires a Creature target")
	}
	if sess := s.findSessionByGUID(guid); sess != nil {
		return false, false, false, fmt.Errorf("IsInAccessiblePlaceFor requires a Creature target")
	}
	target := s.findCreatureMotion(mapID, instanceID, guid)
	if target == nil {
		return false, false, false, fmt.Errorf("IsInAccessiblePlaceFor requires a Creature target")
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	return creatureCanSwimMotion(target), creatureCanWalkMotion(target), creatureCanFlyMotion(target), nil
}

// creatureNeutralToAll is WorldObject::IsNeutralToAll (Object.cpp:2865)
// plus FactionTemplateEntry::IsNeutralToAll (DBCStructure.h:724): the
// template's faction is 0 reads neutral; a reputation faction
// (ReputationIndex >= 0) is never neutral to all; otherwise the
// template must have no enemy entries and neither an enemy group nor
// a friend group.
func (s *Server) creatureNeutralToAll(faction uint32) bool {
	if s == nil || s.Data == nil {
		return false
	}
	tpl, found, err := s.Data.FactionTemplate(faction)
	if err != nil {
		return false
	}
	if !found {
		// Absent id in a loaded store is C++'s null template, which
		// reads neutral everywhere else (Object.cpp:2797-2803); the
		// unchecked deref at :2868 has no defined behavior to match.
		return true
	}
	if tpl.Faction == 0 {
		return true
	}
	if s.factionCanHaveReputation(tpl.Faction) {
		return false
	}
	for _, enemy := range tpl.Enemies {
		if enemy != 0 {
			return false
		}
	}
	return tpl.EnemyGroup == 0 && tpl.FriendGroup == 0
}

// creatureHostileToPlayers is WorldObject::IsHostileToPlayers
// (Object.cpp:2852-2863) plus FactionTemplateEntry::IsHostileToPlayers
// (DBCStructure.h:723): template faction 0 reads false, a reputation
// faction (ReputationIndex >= 0) reads false, otherwise the enemy
// group must carry FACTION_MASK_PLAYER (1, DBCEnums.h:326). C++
// dereferences the template unchecked; a missing template reads
// false here. No C++ caller exists in the tree; ported for census
// completeness beside its IsNeutralToAll twin.
func (s *Server) creatureHostileToPlayers(faction uint32) bool {
	if s == nil || s.Data == nil {
		return false
	}
	tpl, found, err := s.Data.FactionTemplate(faction)
	if err != nil || !found || tpl.Faction == 0 {
		return false
	}
	if s.factionCanHaveReputation(tpl.Faction) {
		return false
	}
	return tpl.EnemyGroup&1 != 0
}

// creatureCanStartAttack is Creature::CanStartAttack
// (Creature.cpp:1960-2004) as a pure query. The caller motion is read
// the way GetAttackDistance reads it (no motionMu held, the tick-path
// precedent); the target is resolved before this call, so no session
// or motion lock is taken inside. C++ order is preserved: civilian,
// immunity pairing, non-combat-pet, non-flyer Z, then (force=false)
// _IsTargetAcceptable + neutral/dist, then CanCreatureAttack, gray
// aggro, LOS. The arms are conjunctive, so the two immunity pairings
// (CanStartAttack's caller-immune arms and IsValidAttackTarget's
// target-immune arms, Object.cpp:2990-3003) are both evaluated.
// DELTAS, all documented at the arm: the
// UNIT_STATE_UNATTACKABLE arm of IsValidAttackTarget (no such state
// in Go); no CanSeeOrDetect leg (see the tail arm); the
// isInAccessiblePlaceFor victim-in-water leg rides the grid-liquid
// twin (mapUnitIsInWater, the IsInWater binding's helper), not per-unit
// liquid status; CanAIAttack is the TurretAI band plus the BossAI
// boundary gate (below); every other AI passes, and creature
// victims carry no spell-band model; the home gate's charmer/owner
// arm measures from a resolvable owner motion, else the caller home;
// the NPC-bot GM-controlled faction-35 arm is vacuous (no bots in
// the motion map); GetLevelForTarget reads the world-boss arm
// (Creature.cpp:2849-2860) on both sides of the gray-aggro check.
// creatureBossBoundaryOK mirrors BossAI::CanAIAttack
// (ScriptedCreature.cpp:591-594) via Creature::CanCreatureAttack
// (Creature.cpp:2571-2574): a boss stops attacking the instant its
// victim leaves the room. It is gated on the registered instance
// boundary row for the motion's (map, entry), NOT on motion.BossAI —
// BossAI is assigned lazily at engage (triggerCreatureAggro), so a
// pre-engage sight scan or CanStartAttack query would see nil and
// skip the gate; C++ sets the boundary in the BossAI ctor
// (ScriptedCreature.cpp:486-488), so a row exists exactly for the
// creatures C++ gates. The motion's own boundary (applied at engage
// by applyBossBoundary) wins when set; no row means no boundary, and
// IsInBoundary over an empty boundary returns true
// (CreatureAI.cpp:399-408). The negate form (SetBoundary(&b, true),
// e.g. Thorim's arena flip) has no Go model and stays out.
func creatureBossBoundaryOK(motion *creatureMotion, x, y, z float32) bool {
	if motion == nil {
		return true
	}
	boundary := motion.Boundary
	if len(boundary) == 0 {
		boundary, _ = instanceBossBoundaries[bossBoundaryKey{mapID: motion.Map, entry: motion.Entry}]
	}
	return pointWithinBoundary(boundary, x, y, z)
}

func (s *Server) creatureCanStartAttack(ctx context.Context, caller *creatureMotion, target creatureAttackTarget, force bool) bool {
	if s == nil || caller == nil || !target.ok {
		return false
	}
	// Creature::IsCivilian (CreatureData.h:52): flags_extra CIVILIAN.
	if caller.FlagsExtra&0x2 != 0 {
		return false
	}
	// Immunity pairing, caller side (Creature.cpp:1964-1970).
	callerPC := caller.UnitFlags&unitFlagPlayerControlled != 0
	if caller.UnitFlags&unitFlagImmuneToNPC != 0 && !target.playerControlled {
		return false
	}
	if caller.UnitFlags&unitFlagImmuneToPC != 0 && target.playerControlled {
		return false
	}
	// Non-combat pets are never attacked (Creature.cpp:1971-1973;
	// CREATURE_TYPE_NON_COMBAT_PET = 12, SharedDefines.h:2672).
	if !target.isPlayer && target.creatureType == 12 {
		return false
	}
	// m_CombatDistance is 0 except for TurretAI/ArcherAI, whose ctors
	// store spell[0]'s hostile max range (CombatAI.cpp:185-197,
	// 239-242); spellMaxRangeHostile is that raw value, distinct
	// from combatDistanceSpellRange's contactDist-relative term.
	combatDist := float32(0)
	if caller.AIName == "TurretAI" || caller.AIName == "ArcherAI" {
		combatDist = spellMaxRangeHostile(s, caller)
	}
	// Non-flyer Z arm (Creature.cpp:1974, CREATURE_Z_ATTACK_RANGE = 3,
	// Creature.h:57). C++ CanFly is template flight OR live flying;
	// Go splits those into CanFly and the Flying movement flag. The
	// compared value is GetDistanceZ (Object.cpp:1139-1145): |dz|
	// minus BOTH combat reaches, floored at 0 — so the raw |dz|
	// bound is 3 + m_CombatDistance + ownReach + targetReach.
	if !caller.CanFly && !caller.Flying {
		dz := target.z - caller.Z
		if dz < 0 {
			dz = -dz
		}
		targetReach := target.combatReach
		if targetReach <= 0 {
			targetReach = 1.5
		}
		if dz > 3+combatDist+caller.combatReachOrDefault()+targetReach {
			return false
		}
	}
	dist3D := float32(distance3D(caller.X, caller.Y, caller.Z, target.x, target.y, target.z))
	if !force {
		// Creature::_IsTargetAcceptable (Creature.cpp:2505-2531).
		if target.isPlayer {
			if s.isFriendlyFaction(caller.Faction, target.pos) {
				return false
			}
		} else if s.creatureTemplateFriendlyTo(caller.Faction, target.faction) {
			return false
		}
		// isTargetableForAttack(false) (Unit.cpp:8504-8516): alive,
		// no NON_ATTACKABLE/NOT_SELECTABLE, no GM; the DIED arm
		// below handles feign death (guards detect it, Creature
		// flags_extra GUARD = 0x8000).
		if target.dead || target.isGM || target.unitFlags&(unitFlagNonAttackable|unitFlagNotSelectable) != 0 {
			return false
		}
		if target.feignDeath && caller.FlagsExtra&0x8000 == 0 {
			return false
		}
		// Vehicle leg (Creature.cpp:2512): a seated caller never
		// accepts its own vehicle, nor a vehicle its own vehicle is
		// seated on.
		if s.threatVehicleBlocked(caller, target.guid) {
			return false
		}
		// Already fighting the target, or hostile to it.
		engaged := caller.TargetGUID == target.guid
		if !engaged && caller.ThreatMgr != nil {
			if caller.ThreatMgr.GetCurrentVictim() == target.guid {
				engaged = true
			} else {
				for _, entry := range caller.ThreatMgr.SortedEntries() {
					if entry.VictimGUID == target.guid {
						engaged = true
						break
					}
				}
			}
		}
		hostile := false
		if target.isPlayer {
			hostile = s.isAttackableFaction(caller.Faction, target.pos)
		} else {
			hostile = s.creatureFactionHostileTo(caller.Faction, target.faction)
		}
		if !engaged && !hostile {
			return false
		}
		// IsNeutralToAll / IsWithinDistInMap (Creature.cpp:1985-1986).
		if s.creatureNeutralToAll(caller.Faction) {
			return false
		}
		// IsWithinDistInMap defaults incOwnRadius/incTargetRadius
		// (Object.cpp:1238-1241, _IsWithinDist :1147-1152): both
		// combat reaches add to GetAttackDistance + m_CombatDistance,
		// and the bound is strict < (Position::IsInDist,
		// Position.h:146-148), so equality refuses.
		targetReach := target.combatReach
		if targetReach <= 0 {
			targetReach = 1.5
		}
		if dist3D >= s.creatureAttackDistance(ctx, caller, target.level, target.detected)+combatDist+caller.combatReachOrDefault()+targetReach {
			return false
		}
	}
	// Creature::CanCreatureAttack (Creature.cpp:2560-2608). In-map is
	// by construction (the resolver only returns same-map targets);
	// a cross-map target errors at the binding instead.
	if target.guid == caller.GUID {
		return false
	}
	// WorldObject::IsValidAttackTarget (Object.cpp:2930-3010), no-spell
	// form: GM, dead, NOT_SELECTABLE, the NON_ATTACKABLE/TAXI/
	// NOT_ATTACKABLE_1/2 flag set, and the target-immune pairing.
	if target.isGM || target.dead || target.unitFlags&unitFlagNotSelectable != 0 {
		return false
	}
	if target.unitFlags&(unitFlagNonAttackable|unitFlagTaxiFlight|unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 {
		return false
	}
	if !callerPC && target.unitFlags&unitFlagImmuneToNPC != 0 {
		return false
	}
	if !target.playerControlled && caller.UnitFlags&unitFlagImmuneToNPC != 0 {
		return false
	}
	if callerPC && target.unitFlags&unitFlagImmuneToPC != 0 {
		return false
	}
	if target.playerControlled && caller.UnitFlags&unitFlagImmuneToPC != 0 {
		return false
	}
	// Unit::isInAccessiblePlaceFor (Unit.cpp:3268), via
	// creatureSightAccessiblePlaceOK.
	if !s.creatureSightAccessiblePlaceOK(caller, target.x, target.y, target.z) {
		return false
	}
	// AI::CanAIAttack: the TurretAI spell band (CombatAI.cpp:245-251
	// via turretCanAIAttack); every other AI passes, and creature
	// victims carry no band model. BossAI::CanAIAttack
	// (ScriptedCreature.cpp:591-594) returns IsInBoundary(target),
	// consulted on every target validation (CanCreatureAttack,
	// Creature.cpp:2571-2574) ahead of the evade arms below, so a boss
	// stops attacking the instant its victim leaves the room instead
	// of swinging until the 2.5s CheckInRoom tick evades it.
	if target.isPlayer && !s.turretCanAIAttack(caller, target.pos, dist3D) {
		return false
	}
	if !creatureBossBoundaryOK(caller, target.x, target.y, target.z) {
		return false
	}
	// Evade arms (Creature.cpp:2577-2582).
	if caller.Evading || (!target.isPlayer && target.evading) {
		return false
	}
	// Home-distance gate (Creature.cpp:2582-2608), via
	// creatureSightHomeDistanceOK.
	if !s.creatureSightHomeDistanceOK(caller, target.x, target.y, target.z, target.combatReach) {
		return false
	}
	// No aggro from gray creatures (Creature.cpp:1993, 2000-2013 via
	// noGrayAggroBlocked): both sides read GetLevelForTarget, so a
	// world-boss caller (or target) reads opponent level + diff.
	if noGrayAggroBlocked(s.levelForTargetCreature(target.victim, caller.Level, target.level), s.levelForTargetCreature(caller, target.level, caller.Level), s.Config.NoGrayAggroAbove, s.Config.NoGrayAggroBelow) {
		return false
	}
	// CanStartAttack itself carries no CanSeeOrDetect leg: the
	// relocation worker gates MoveInLineOfSight on CanSeeOrDetect
	// (GridNotifiers.cpp:135) before CreatureAI::MoveInLineOfSight
	// calls CanStartAttack (CreatureAI.cpp:122), and the Lua
	// CanStartAttack binding calls the function directly
	// (CreatureMethods.h:377-385) — a stealthed/invisible/ghost
	// target still reads true here. The one sight-adjacent leg
	// inside the function is InSamePhase, inside
	// IsWithinDistInMap (Object.cpp:1240), so it applies only on
	// the !force dist arm; force skips it, as in C++.
	if !force {
		if target.isPlayer && s.spellGateCreatureNeverSeesPlayer(caller, target.sess) {
			return false
		}
		if !target.isPlayer && target.victim != nil && s.spellGateCreatureNeverSeesCreature(caller, target.victim) {
			return false
		}
	}
	return s.hasLineOfSight(caller.Map, caller.X, caller.Y, caller.Z, target.x, target.y, target.z)
}

// creatureExpansionMaxLevel mirrors the expansion-max-level cache arm of
// the aggro scan (Creature::GetAttackDistance, Creature.cpp:2024-2028):
// the template expansion's max level, cached on the motion like the scan
// does, so repeated distance reads cost no query.
func (s *Server) creatureExpansionMaxLevel(ctx context.Context, motion *creatureMotion) int32 {
	if motion == nil {
		return 80
	}
	if motion.ExpansionMaxLevelEntry == motion.Entry && motion.ExpansionMaxLevel != 0 {
		return motion.ExpansionMaxLevel
	}
	maxLevel := int32(80)
	if s != nil && s.WorldStore != nil && s.WorldStore.DB != nil {
		var expansion int64
		if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT expansion FROM creature_template WHERE entry = ?", motion.Entry).Scan(&expansion); err == nil {
			switch expansion {
			case 0:
				maxLevel = 60
			case 1:
				maxLevel = 70
			}
		}
	}
	motion.ExpansionMaxLevel = maxLevel
	motion.ExpansionMaxLevelEntry = motion.Entry
	return maxLevel
}

// creatureAttackDistance mirrors Creature::GetAttackDistance
// (Creature.cpp:2015-2058) for one target: 20 yards at equal level minus
// combat reach, +/-1 yard per creature-minus-target level difference, the
// detect-range aura terms while creature level+5 stays under the max
// player level, the expansion-max-level overwrite, then the
// RATE_CREATURE_AGGRO-scaled [5, 45] clamp and multiplier. The
// TurretAI/ArcherAI +m_CombatDistance arm is NOT folded in: C++ adds it
// in CanStartAttack, not in GetAttackDistance. targetDetected is the
// target's SPELL_AURA_MOD_DETECTED_RANGE total.
func (s *Server) creatureAttackDistance(ctx context.Context, motion *creatureMotion, targetLevel uint32, targetDetected int32) float32 {
	if motion == nil {
		return 0
	}
	aggroRate := float64(1)
	if s != nil {
		aggroRate = s.Config.RateCreatureAggro
	}
	if aggroRate == 0 {
		return 0
	}
	aggroDist := float32(20.0) - motion.CombatReach + float32(int32(motion.Level)-int32(targetLevel))
	maxPlayerLevel := uint32(80)
	if s != nil && s.Config.MaxPlayerLevel != 0 {
		maxPlayerLevel = s.Config.MaxPlayerLevel
	}
	if motion.Level+5 <= maxPlayerLevel {
		if s != nil {
			aggroDist += float32(s.creatureAuraTypeSum(creatureAuraKeyForMotion(motion), spellAuraModDetectRange))
		}
		aggroDist += float32(targetDetected)
	}
	if expansionMax := s.creatureExpansionMaxLevel(ctx, motion); int32(motion.Level) > expansionMax {
		aggroDist = float32(20.0) - motion.CombatReach + float32(int32(expansionMax)-int32(targetLevel))
	}
	if aggroDist > float32(45.0*aggroRate) {
		aggroDist = float32(45.0 * aggroRate)
	} else if aggroDist < float32(5.0*aggroRate) {
		aggroDist = float32(5.0 * aggroRate)
	}
	return aggroDist * float32(aggroRate)
}

// creatureAggroRange mirrors Creature::GetAggroRange (Creature.cpp:3130-3174),
// the pet-only variant: 20 yards minus the target-minus-pet level
// difference (floored at -25), plus both detect-range aura terms, clamped
// to [10, 45] (MAX_AGGRO_RADIUS). No rate multiplier, no combat-reach
// term, no expansion overwrite — unlike GetAttackDistance. Callers gate
// on the pet leg; non-pets read 0 in C++'s Default arm.
func creatureAggroRange(motion *creatureMotion, targetLevel uint32, ownDetect, targetDetected int32) float32 {
	if motion == nil {
		return 0
	}
	levelDiff := int32(targetLevel) - int32(motion.Level)
	if levelDiff < -25 {
		levelDiff = -25
	}
	aggroRadius := float32(20) - float32(levelDiff)
	aggroRadius += float32(ownDetect) + float32(targetDetected)
	if aggroRadius > 45 {
		aggroRadius = 45
	}
	if aggroRadius < 10 {
		aggroRadius = 10
	}
	return aggroRadius
}

// creatureDistanceTarget resolves a Lua Unit argument for the distance
// reads: the target's level, SPELL_AURA_MOD_DETECTED_RANGE total, and
// motion (nil for a player target), on the caller's map/instance.
// ok=false is the Eluna CHECKOBJ failure twin. The level is the raw
// GetLevel; GetAggroRange callers fold GetLevelForTarget over the motion.
func (s *Server) creatureDistanceTarget(args []any, mapID, instanceID uint32) (uint32, int32, *creatureMotion, bool) {
	if s == nil || len(args) < 1 {
		return 0, 0, nil, false
	}
	targetGUID := luaObjectGUID(args[0])
	if targetGUID == 0 {
		return 0, 0, nil, false
	}
	if sess := s.findSessionByGUID(targetGUID); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
		return uint32(sess.player.Level), sess.totalAuraModifier(spellAuraModDetectedRange), nil, true
	}
	if target := s.findCreatureMotion(mapID, instanceID, targetGUID); target != nil {
		return target.Level, s.creatureAuraTypeSum(creatureAuraKeyForMotion(target), spellAuraModDetectedRange), target, true
	}
	return 0, 0, nil, false
}

// aiThreatCandidate is one filtered victim for selectAIThreatTarget.
type aiThreatCandidate struct {
	guid uint64
	dist float32
}

// selectAIThreatTarget mirrors the selection half of
// CreatureMethods::GetAITarget (CreatureMethods.h:706-799, Trinity) over
// the threat-desc SortedEntries: the playerOnly, distance (positive =
// within, negative = beyond), and aura (positive = has, negative = lacks)
// filters, then RANDOM=0, TOPAGGRO=1, BOTTOMAGGRO=2, NEAREST=3,
// FARTHEST=4. An empty list or out-of-range position reads 0; an unknown
// target type errors, the luaL_argerror twin. Player aura presence reads
// under the session castMu, the hasAuraType guard.
func (s *Server) selectAIThreatTarget(motion *creatureMotion, targetType uint32, playerOnly bool, position uint32, dist float32, aura int32) (uint64, error) {
	if s == nil || motion == nil || motion.ThreatMgr == nil {
		return 0, nil
	}
	ownReach := motion.combatReachOrDefault()
	var candidates []aiThreatCandidate
	for _, entry := range motion.ThreatMgr.SortedEntries() {
		var vx, vy, vz, victimReach float32
		var isPlayer bool
		if sess := s.findSessionByGUID(entry.VictimGUID); sess != nil && sess.player != nil && sess.player.Map == motion.Map && sess.player.InstanceID == motion.InstanceID {
			isPlayer = true
			vx, vy, vz = sess.player.X, sess.player.Y, sess.player.Z
			victimReach = sess.player.CombatReach
			if victimReach <= 0 {
				victimReach = 1.5
			}
			if aura != 0 {
				spellID := aura
				if spellID < 0 {
					spellID = -spellID
				}
				sess.castMu.Lock()
				_, found := sess.auras[uint32(spellID)]
				sess.castMu.Unlock()
				if (aura > 0) != found {
					continue
				}
			}
		} else if target := s.findCreatureMotion(motion.Map, motion.InstanceID, entry.VictimGUID); target != nil {
			vx, vy, vz = target.X, target.Y, target.Z
			victimReach = target.combatReachOrDefault()
			if aura != 0 {
				spellID := aura
				if spellID < 0 {
					spellID = -spellID
				}
				key := creatureAuraKeyForMotion(target)
				s.auraMu.Lock()
				_, found := s.creatureAuras[key][uint32(spellID)]
				if !found {
					_, found = s.activeCreatureAuras[key][uint32(spellID)]
				}
				s.auraMu.Unlock()
				if (aura > 0) != found {
					continue
				}
			}
		} else {
			continue
		}
		if playerOnly && !isPlayer {
			continue
		}
		d := float32(distance3D(motion.X, motion.Y, motion.Z, vx, vy, vz))
		// CreatureMethods::GetAITarget (CreatureMethods.h:706-799) filters
		// on IsWithinDist (Object.cpp:1233-1236, Position.h:146-148):
		// strict < on the squared distance. IsWithinDist adds both
		// combat reaches (_IsWithinDist, Object.cpp:1147-1160,
		// incOwnRadius/incTargetRadius default true) — the same reach
		// leg Unit::IsWithinCombatRange (Unit.cpp:583-597) carries —
		// so the comparison is against dist + both reaches, not the
		// raw distance. Positive dist keeps d < dist + reaches,
		// negative dist keeps d >= -dist + reaches (skip iff within
		// -dist + reaches). The same-transport leg (_IsWithinDist
		// compares transport-relative positions when both units ride
		// the same transport) stays out: Go tracks no
		// transport-relative creature coordinates.
		if dist > 0 && d >= dist+ownReach+victimReach {
			continue
		}
		if dist < 0 && d < -dist+ownReach+victimReach {
			continue
		}
		candidates = append(candidates, aiThreatCandidate{guid: entry.VictimGUID, dist: d})
	}
	if len(candidates) == 0 || position >= uint32(len(candidates)) {
		return 0, nil
	}
	switch targetType {
	case 0:
		if position > 0 {
			return candidates[rand.Intn(int(position)+1)].guid, nil
		}
		return candidates[rand.Intn(len(candidates))].guid, nil
	case 1:
		return candidates[position].guid, nil
	case 2:
		return candidates[len(candidates)-1-int(position)].guid, nil
	case 3:
		sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].dist < candidates[j].dist })
		return candidates[position].guid, nil
	case 4:
		sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].dist < candidates[j].dist })
		return candidates[len(candidates)-1-int(position)].guid, nil
	default:
		return 0, fmt.Errorf("SelectAggroTarget expected")
	}
}

// callCreatureForHelp mirrors Creature::CallForHelp (Creature.cpp:2432-2456)
// with the CallOfHelpCreatureInRangeDo worker (GridNotifiers.h:1129-1158):
// radius-gated, engaged/alive/uncharmed/unpet caller, victim = current
// victim else any threat entry else combat target, then every
// CanAssistTo(..., checkfaction=false) creature within absolute 3D range
// that sees the enemy engages it immediately — no delay, no
// AlreadyCallAssistance flag, unlike CallAssistance's delayed funnel.
// The victim resolves to a player session first, else to a live creature
// motion on the caller's map/instance (AttackStart funnel closure: the
// generic CanAssistTo twin and triggerCreatureAggro are both
// creature-capable, so only the session gate ever blocked creature
// victims).
func (s *Server) callCreatureForHelp(ctx context.Context, caller *creatureMotion, radius float32) {
	if s == nil || caller == nil || radius <= 0 {
		return
	}
	var victimGUID uint64
	if caller.ThreatMgr != nil {
		victimGUID = caller.ThreatMgr.GetCurrentVictim()
		if victimGUID == 0 {
			if entries := caller.ThreatMgr.SortedEntriesAvailable(); len(entries) > 0 {
				victimGUID = entries[0].VictimGUID
			}
		}
	}
	if victimGUID == 0 {
		victimGUID = caller.TargetGUID
	}
	if victimGUID == 0 {
		return
	}
	// Resolve a player victim before taking motionMu (sessionsMu is
	// never taken under motionMu); a creature victim resolves inside
	// the locked section below, on the caller's map/instance.
	var enemy assistParty
	var enemyX, enemyY, enemyZ float32
	if enemySess := s.findSessionByGUID(victimGUID); enemySess != nil && enemySess.player != nil &&
		enemySess.player.Map == caller.Map && enemySess.player.InstanceID == caller.InstanceID &&
		enemySess.player.Health > 0 && !enemySess.isDeadOrGhost() {
		enemy = assistParty{ok: true, isPlayer: true, pos: playerPosForAssist(enemySess)}
		enemyX, enemyY, enemyZ = enemySess.player.X, enemySess.player.Y, enemySess.player.Z
	}
	mapID, instanceID, callerGUID := caller.Map, caller.InstanceID, caller.GUID
	s.motionMu.Lock()
	live := s.findCreatureMotionLocked(mapID, instanceID, callerGUID)
	// !IsPet() && !IsCharmed() (Creature.cpp:2434): a creature-owned
	// summon (owner set, neither pet nor charmed) may still call for
	// help — the CallAssistance gate twin, not an owner proxy.
	if live == nil || live.Health == 0 || !live.InCombat || motionIsPet(live) || live.CharmerGUID != 0 {
		s.motionMu.Unlock()
		return
	}
	// AttackStart funnel closure: a creature victim has no session, so
	// resolve it from the live motion map (the S5 gather precedent; a
	// cross-instance creature never helps, matching C++'s single-Map
	// grid search). A missing or dead motion is the no-live-target
	// twin: return before any helper engages a corpse (S5 fire
	// dead-drop symmetry).
	if !enemy.ok {
		victim := s.findCreatureMotionLocked(mapID, instanceID, victimGUID)
		if victim == nil || victim.Health == 0 {
			s.motionMu.Unlock()
			return
		}
		enemy = assistParty{ok: true, faction: victim.Faction, evading: victim.Evading}
		enemyX, enemyY, enemyZ = victim.X, victim.Y, victim.Z
	}
	friend := assistParty{ok: true, faction: live.Faction, evading: live.Evading}
	var helpers []uint64
	for guid, a := range s.motionMapLocked(mapID, instanceID) {
		if guid == live.GUID || a == nil {
			continue
		}
		if !s.creatureCanAssistTo(a.Faction, !creatureIsSightAggressive(a), a.Health, a.Evading, a.InCombat, a.UnitFlags, a.FlagsExtra, a.OwnerGUID, a.CharmerGUID, friend, enemy, false) {
			continue
		}
		// IsWithinDistInMap (GridNotifiers.h:1146): InSamePhase leg
		// plus strict absolute 3D range, no combat-reach slop.
		if motionFieldPhaseMask(live)&motionFieldPhaseMask(a) == 0 {
			continue
		}
		if float32(distance3D(live.X, live.Y, live.Z, a.X, a.Y, a.Z)) >= radius {
			continue
		}
		if !s.hasLineOfSight(mapID, a.X, a.Y, a.Z, enemyX, enemyY, enemyZ) {
			continue
		}
		helpers = append(helpers, guid)
	}
	s.motionMu.Unlock()
	for _, guid := range helpers {
		s.triggerCreatureAggro(ctx, guid, victimGUID, false)
	}
}

// defaultReplaceActive reports whether installing a new DEFAULT-slot
// generator finalizes the old one with active=true: _generators is empty
// (MotionMaster::DirectAdd, MotionMaster.cpp:1172). Every other generator
// counts, flee, confuse, rotate, distract and deferred launches included;
// an in-flight random leg belongs to the default slot itself.
func defaultReplaceActive(motion *creatureMotion) bool {
	if motion == nil || motion.InCombat || motion.ScriptFollowTargetGUID != 0 || motion.ScriptChaseTargetGUID != 0 || motion.Evading || motion.SeekAssistPending || motion.SplineChain != nil {
		return false
	}
	if motion.Fleeing || motion.Confused || motion.PendingScriptMove || !motion.FleeingUntil.IsZero() || !motion.RotateUntil.IsZero() || !motion.DistractedUntil.IsZero() {
		return false
	}
	if motion.Moving {
		switch motion.ScriptMoveType {
		case movementGeneratorPoint, movementGeneratorHome, movementGeneratorEffect:
			return false
		}
	}
	return true
}

// startCreatureWaypoint mirrors the MovePath arm of
// CreatureMethods::MoveWaypoint (CreatureMethods.h:1196-1203):
// MovePath(GetWaypointPath(), true) installs the waypoint generator on
// the creature's assigned path. Go re-arms the motion's waypoint leg from
// its stored path id (loaded on demand when the spawn never patrolled),
// restarting at the first node with the DoInitialize 1s hold; a pathless
// or empty path is a no-op, matching C++'s failed path load.
func (s *Server) startCreatureWaypoint(ctx context.Context, motion *creatureMotion) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	pathID := motion.PathID
	points := motion.Points
	if len(points) == 0 {
		if pathID == 0 && s.WorldStore != nil && s.WorldStore.DB != nil {
			pathID = s.loadCreaturePathID(ctx, uint32(motion.GUID&0x00FFFFFF), motion.Entry)
		}
		if pathID != 0 {
			points = s.loadWaypoints(ctx, pathID)
		}
	}
	s.motionMu.Unlock()
	if len(points) == 0 {
		return false
	}
	s.installCreaturePath(motion, pathID, points, true)
	return true
}

// installCreaturePath swaps the default generator for a waypoint one:
// the old default finalizes (creatureMoveIdle's StopMoving and
// SetWalk(false) legs) and the path starts at its first node after the
// DoInitialize 1s hold (WaypointMovementGenerator.cpp:100-122).
func (s *Server) installCreaturePath(motion *creatureMotion, pathID uint32, points []waypointPoint, repeatable bool) {
	s.creatureMoveIdle(motion)
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	motion.PathID = pathID
	motion.Points = points
	motion.NextIdx = 0
	motion.PathOneShot = !repeatable
	motion.MoveType = 2
	motion.WaitUntil = time.Now().Add(time.Second)
}

// startCreaturePath mirrors the parameterized arm of
// MotionMaster::MovePath (MotionMaster.cpp:1016-1023): installs the
// waypoint generator on the waypoint_data path `pathID`, repeating
// when `repeatable` is true, one-shot otherwise. A pathId of 0 is a
// no-op (C++ early return); a missing or empty path is a no-op,
// matching C++'s failed path load. The run restarts at the first node
// with the DoInitialize 1s hold (installCreaturePath).
func (s *Server) startCreaturePath(ctx context.Context, motion *creatureMotion, pathID uint32, repeatable bool) bool {
	if s == nil || motion == nil || pathID == 0 {
		return false
	}
	points := s.loadWaypoints(ctx, pathID)
	if len(points) == 0 {
		return false
	}
	s.installCreaturePath(motion, pathID, points, repeatable)
	return true
}

// creatureCreateRespawnDelayZero is the Creature::Create dungeon-boss
// arm (Creature.cpp:1146-1147): a CREATURE_FLAG_EXTRA_DUNGEON_BOSS
// creature created on a dungeon map gets m_respawnDelay = 0 over
// whatever CreateFromProto loaded from spawntimesecs, preventing
// respawn unless a script later calls SetRespawnDelay.
func (s *Server) creatureCreateRespawnDelayZero(ctx context.Context, entry, mapID uint32) bool {
	if s == nil || s.Data == nil || entry == 0 {
		return false
	}
	mapEntry, found, err := s.Data.Map(mapID)
	if err != nil || !found || !mapEntry.IsDungeon() {
		return false
	}
	return s.autoBalanceIsDungeonBoss(ctx, entry)
}

// creatureRespawnDelaySeconds resolves Creature::GetRespawnDelay
// (Creature.h:262): the live SetRespawnDelay override while known, else
// the creature.spawntimesecs DB row (the value C++ loads into
// m_respawnDelay), zeroed for a dungeon boss on a dungeon map by
// Creature::Create. A missing row or DB reads 0, the temp-summon value.
func (s *Server) creatureRespawnDelaySeconds(ctx context.Context, mapID, instanceID uint32, guid uint64) uint32 {
	if s != nil {
		s.motionMu.Lock()
		motion := s.findCreatureMotionLocked(mapID, instanceID, guid)
		if motion != nil && motion.RespawnDelayKnown {
			secs := motion.RespawnDelaySec
			s.motionMu.Unlock()
			return secs
		}
		s.motionMu.Unlock()
	}
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return 0
	}
	var raw, entry int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(spawntimesecs, 0), COALESCE(id, 0) FROM creature WHERE guid = ?", uint32(guid&0x00FFFFFF)).Scan(&raw, &entry); err != nil || raw < 0 {
		return 0
	}
	if s.creatureCreateRespawnDelayZero(ctx, uint32(entry), mapID) {
		return 0
	}
	return uint32(raw)
}

// fireCreatureAssistance runs the due AssistDelayEvent arms
// (Creature.h:523-536, Creature.cpp:226-243) from stepCreatureMotion:
// each queued event no-ops when its victim no longer resolves
// (ObjectAccessor::GetUnit, Creature.cpp:228); each assistant that
// still passes CanAssistTo is marked SetNoCallAssistance(true) so
// assistants never cascade-call (Creature.cpp:237), then engages
// through the normal funnel. C++ engages via Unit::EngageWithTarget
// and reaches AtEngage / JustEngagedWith on the next AI tick
// (CreatureAI::EngagementStart); Go fuses that into the engage,
// matching its other engage sites. A dead victim drains with zero
// engages: C++ still iterates, but EngageWithTarget's AddThreat
// refuses a dead victim (CanBeginCombat), so the outcome matches.
func (s *Server) fireCreatureAssistance(ctx context.Context, motion *creatureMotion, players []playerPos, now time.Time) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	var due []pendingCreatureAssist
	keep := motion.AssistQueue[:0]
	for _, ev := range motion.AssistQueue {
		if !now.Before(ev.at) {
			due = append(due, ev)
		} else {
			keep = append(keep, ev)
		}
	}
	motion.AssistQueue = keep
	s.motionMu.Unlock()
	for _, ev := range due {
		var enemy playerPos
		enemyOK := false
		for i := range players {
			if players[i].GUID == ev.victim && players[i].Map == motion.Map && players[i].InstanceID == motion.InstanceID {
				if players[i].Sess == nil || players[i].Sess.player == nil || players[i].IsDead || players[i].Sess.isDeadOrGhost() {
					break
				}
				enemy, enemyOK = players[i], true
				break
			}
		}
		s.motionMu.Lock()
		var qualified []uint64
		if ev.victim != 0 {
			if enemyOK {
				for _, guid := range ev.assistants {
					a := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, guid)
					if a == nil {
						continue
					}
					if !canCreatureAssistTo(s, a, motion, enemy) {
						continue
					}
					a.AlreadyCallAssistance = true
					qualified = append(qualified, guid)
				}
			} else if victim := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, ev.victim); victim != nil && victim.Health > 0 {
				// Creature-victim twin: an evading victim is NOT
				// pre-dropped — each assistant fails CanAssistTo via
				// the enemy-evade leg the generic twin carries.
				creatureEnemy := assistParty{ok: true, faction: victim.Faction, evading: victim.Evading}
				friend := assistParty{ok: true, faction: motion.Faction}
				for _, guid := range ev.assistants {
					a := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, guid)
					if a == nil {
						continue
					}
					if !s.creatureCanAssistTo(a.Faction, !creatureIsSightAggressive(a), a.Health, a.Evading, a.InCombat, a.UnitFlags, a.FlagsExtra, a.OwnerGUID, a.CharmerGUID, friend, creatureEnemy, true) {
						continue
					}
					a.AlreadyCallAssistance = true
					qualified = append(qualified, guid)
				}
			}
		}
		s.motionMu.Unlock()
		for _, guid := range qualified {
			s.triggerCreatureAggro(ctx, guid, ev.victim, false)
		}
	}
}

// castAggroConditionSpells bridges the AICOND_AGGRO arm of
// CombatAI::JustEngagedWith (CombatAI.cpp:76-88, inherited by CasterAI):
// template spells classified AICOND_AGGRO by UnitAI::FillAISpellInfo
// (UnitAI.cpp:189-196) — not castable-while-dead, and passive
// (SPELL_ATTR0_PASSIVE) or infinite-duration (GetDuration() == -1) — are
// cast once at the engage victim, non-triggered. Packet-only via
// castCreatureSpell, matching the AICOND_DIE death-cast bridge in kill.go.
// The InitializeAI DBC gate (CombatAI.cpp:58, via loadCreatureSpells) means
// the list holds only DBC-valid spells here; a DBC row that disappears
// after load is still skipped defensively.
func (s *Server) castAggroConditionSpells(ctx context.Context, m *creatureMotion, victimGUID uint64) {
	if s == nil || m == nil || victimGUID == 0 {
		return
	}
	// AggressorAI has no JustEngagedWith override (CombatAI.cpp:43-50),
	// so it casts no AICOND_AGGRO template spell at engage either.
	if m.AIName == "AggressorAI" {
		return
	}
	if len(m.Spells) == 0 && s.WorldStore != nil && s.WorldStore.DB != nil {
		m.Spells = s.loadCreatureSpells(ctx, m.Entry)
	}
	if len(m.Spells) == 0 || s.Data == nil {
		return
	}
	for _, spellID := range m.Spells {
		spellInfo, found, err := s.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		if spellInfo.Attributes&spellAttr0CastableWhileDead != 0 {
			continue
		}
		aggro := spellInfo.Attributes&spellAttr0Passive != 0
		if !aggro && spellInfo.DurationIndex != 0 {
			if dur, ok, derr := s.Data.SpellDuration(spellInfo.DurationIndex, 1); derr == nil && ok && dur < 0 {
				aggro = true
			}
		}
		if aggro {
			s.castCreatureSpell(ctx, m, spellID, victimGUID)
		}
	}
}

// AI-spell condition classes from UnitAI::FillAISpellInfo (UnitAI.cpp:188-206),
// mirroring enum AICondition (CreatureAIImpl.h:43-48): AICOND_AGGRO,
// AICOND_COMBAT, AICOND_DIE.
const (
	aiSpellCondAggro = iota
	aiSpellCondCombat
	aiSpellCondDie
)

// AI-spell target classes from UnitAI::FillAISpellInfo + UnitAI::DoCast
// (UnitAI.cpp:113-163, 210-226), mirroring enum AITarget
// (CreatureAIImpl.h:33-41). The numeric order matters: FillAISpellInfo's
// UPDATE_TARGET only ever raises the target, so the Go consts keep the C++
// order SELF < VICTIM < ENEMY < ALLY < BUFF < DEBUFF.
const (
	aiSpellTargetSelf = iota
	aiSpellTargetVictim
	aiSpellTargetEnemy
	aiSpellTargetAlly
	aiSpellTargetBuff
	aiSpellTargetDebuff
)

// aiSpellCondition classifies a creature-template spell per
// UnitAI::FillAISpellInfo (UnitAI.cpp:188-206): castable-while-dead ->
// AICOND_DIE, passive or infinite-duration -> AICOND_AGGRO, else
// AICOND_COMBAT. The DBC-validity gate of CombatAI::InitializeAI
// (CombatAI.cpp:58) is the caller's responsibility: only DBC-found spells
// are classified here.
func (s *Server) aiSpellCondition(spell wotlk.Spell) int {
	if spell.Attributes&spellAttr0CastableWhileDead != 0 {
		return aiSpellCondDie
	}
	if spell.Attributes&spellAttr0Passive != 0 {
		return aiSpellCondAggro
	}
	if spell.DurationIndex != 0 && s != nil && s.Data != nil {
		if dur, ok, derr := s.Data.SpellDuration(spell.DurationIndex, 1); derr == nil && ok && dur < 0 {
			return aiSpellCondAggro
		}
	}
	return aiSpellCondCombat
}

// aiSpellCooldownMs mirrors the AISpellInfo cooldown used by
// CombatAI::JustEngagedWith / CombatAI::UpdateAI (CombatAI.cpp:76-106):
// AISpellInfoType defaults cooldown to AI_DEFAULT_COOLDOWN (5000ms,
// CreatureAIImpl.h:55) and FillAISpellInfo raises it to the spell's
// RecoveryTime when higher (UnitAI.cpp:208-209).
func aiSpellCooldownMs(spell wotlk.Spell) uint32 {
	if spell.RecoveryTime > 5000 {
		return spell.RecoveryTime
	}
	return 5000
}

// aiSpellRealCooldownMs mirrors AISpellInfo::realCooldown (UnitAI.cpp:227:
// RecoveryTime + StartRecoveryTime), used by CasterAI::JustEngagedWith /
// CasterAI::UpdateAI (CombatAI.cpp:139-166).
func aiSpellRealCooldownMs(spell wotlk.Spell) uint32 {
	return spell.RecoveryTime + spell.StartRecoveryTime
}

// aiSpellCastTimeMs is the unmodded DBC SpellCastTimes row for the
// spell's CastingTimeIndex; 0 when the DBC row is absent. It used to feed
// the CasterAI re-arm (CombatAI.cpp:157-158, 163), which now uses the
// modded creatureAISpellCastTimeMs; the remaining callers are the Lua
// current-spell queries (a triggered-channel fallback) and the player
// spell object.
func (s *Server) aiSpellCastTimeMs(spell wotlk.Spell) uint32 {
	if s == nil || s.Data == nil || spell.CastingTimeIndex == 0 {
		return 0
	}
	if value, ok, err := s.Data.SpellCastTime(spell.CastingTimeIndex); err == nil && ok && value > 0 {
		return uint32(value)
	}
	return 0
}

// creatureAISpellCastTimeMs mirrors the creature-caster arm of
// Unit::GetCurrentSpellCastTime (Unit.cpp:3235-3240) — the CasterAI re-arm
// (CombatAI.cpp:163-165) reads the current spell's m_casttime, which
// Spell::prepare filled via SpellInfo::CalcCastTime (SpellInfo.cpp:3091)
// folded through WorldObject::ModSpellCastTime (Object.cpp:2448-2476).
// Beyond the DBC base: inside the first branch (not ABILITY / TRADESPELL /
// NO_DONE_BONUS) an instant-cast aura (>=1000 amount) zeroes the cast,
// otherwise the creature's UNIT_MOD_CAST_SPEED multiplies — the 65/216
// cast-speed factor composed with the 193/252 combat-slow factor; the
// SPELL_ATTR0_REQ_AMMO non-autorepeat +500 arm (CalcCastTime:3102) runs
// after that multiply, so it also applies to an instant-zeroed cast.
// SPELLMOD_CASTING_TIME folds through GetSpellModOwner
// (Object.cpp:2454-2455): a pet/totem caster takes its owner
// player's cast-time mods; a wild creature or an NPCBot itself
// resolves nil. The bot's ApplyCreatureSpellCastTimeMods class
// hook (Object.cpp:2458-2459, single-bit IsNPCBot, castTime > 0,
// between the spellmod and UNIT_MOD_CAST_SPEED) belongs to the
// unported bot class AIs and stays out.
func (s *Server) creatureAISpellCastTimeMs(m *creatureMotion, spell wotlk.Spell) uint32 {
	if s == nil || s.Data == nil || spell.CastingTimeIndex == 0 {
		return 0
	}
	value, ok, err := s.Data.SpellCastTime(spell.CastingTimeIndex)
	if err != nil || !ok {
		return 0
	}
	key := creatureAuraKeyForMotion(m)
	castTime := value
	if castTime >= 0 {
		castTime = s.spellModOwnerSessionForMotion(m).applySpellMod(spell, spellModCastingTime, castTime)
	}
	if value < 0 {
	} else if spell.Attributes&(spellAttr0Ability|spellAttr0Tradespell) == 0 && spell.AttributesEx3&spellAttr3NoDoneBonus == 0 {
		// WorldObject::ModSpellCastTime (Object.cpp:2468-2471): the
		// instant-cast flag zeroes the cast time only inside this
		// first branch; an ability/tradespell/no-done-bonus spell keeps
		// its base here (the ranged-speed/cooking else-if arms have no
		// Go creature twin). UNIT_MOD_CAST_SPEED composes the 65/216
		// cast-speed factor with the 193/252 combat-slow factor in a
		// single multiply (Unit::ApplyCastTimePercentMod, Unit.cpp:10867).
		if s.creatureCanInstantCast(key) {
			castTime = 0
		} else {
			castTime = int32(float32(castTime) * float32(s.creatureCastingSpeedCastFactor(key)*s.creatureCombatSlowCastFactor(key)))
		}
	} else if spell.Attributes&spellAttr0ReqAmmo != 0 && spell.AttributesEx1&spellAttr2AutorepeatFlag == 0 {
		// Object.cpp:2469-2470: castTime *= m_modAttackSpeedPct[RANGED_ATTACK].
		castTime = int32(float32(castTime) * float32(s.creatureRangedAttackTimeFactor(key)))
	} else if len(spell.SpellVisual) > 0 && spell.SpellVisual[0] == 3881 && s.creatureHasAura(m, 67556) {
		castTime = 500 // cooking with Chef Hat (Object.cpp:2471)
	}
	// SpellInfo::CalcCastTime (SpellInfo.cpp:3102): the +500 REQ_AMMO
	// arm runs AFTER ModSpellCastTime, so the speed factor never scales
	// it — and it still applies to an instant-zeroed cast.
	if spell.Attributes&spellAttr0ReqAmmo != 0 && spell.AttributesEx1&spellAttr2AutorepeatFlag == 0 {
		castTime += 500
	}
	if castTime < 0 {
		return 0
	}
	return uint32(castTime)
}

// creatureHasIgnoreMeleeResetForSpell is the GetAuraEffectsByType
// (SPELL_AURA_IGNORE_MELEE_RESET) + IsAffectedOnSpell leg of
// Spell::finish (Spell.cpp:3940-3947): true when the creature carries a
// live aura granting a 272 effect whose spell-family affect mask covers
// the spell being cast (AuraEffect::IsAffectedOnSpell,
// SpellAuraEffects.cpp:848). The per-effect scan follows the
// prepareCreatureHitTriggerSpells pattern: the granting spell is
// re-read from the DBC and each effect is tested against the aura's
// EffectMask, since one aura spell can carry several aura types.
func (s *Server) creatureHasIgnoreMeleeResetForSpell(m *creatureMotion, spell wotlk.Spell) bool {
	if s == nil || m == nil || s.Data == nil {
		return false
	}
	key := creatureAuraKeyForMotion(m)
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		auraSpell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range auraSpell.Effects {
			if effect.Aura != spellAuraIgnoreMeleeReset || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			if spellAffectedBySpellFamilyMask(auraSpell.SpellFamilyName, effect.SpellClassMask, spell) {
				return true
			}
		}
	}
	return false
}

// resetCreatureAttackTimersOnSpellFinish is the Spell::finish
// IsAutoActionResetSpell leg (Spell.cpp:3937-3956): a finished
// non-triggered cast whose spell carries SPELL_INTERRUPT_FLAG_INTERRUPT
// resets the caster's auto-attack timers to a full interval —
// resetAttackTimer (Unit.cpp:578-580) sets m_attackTimer to
// GetAttackTime * m_modAttackSpeedPct, which the Go timestamp model
// (LastAttack / LastOffhandAttack compared against the live attack
// interval) expresses as stamping now. The gates run in C++ order:
// IsAutoActionResetSpell (Spell.cpp:7526-7535) — triggered casts never
// reset, spells without the INTERRUPT flag never reset, and an instant
// cast of a SPELL_ATTR6_NOT_RESET_SWING_IF_INSTANT spell never resets
// — then the SPELL_ATTR2_NOT_RESET_AUTO_ACTIONS exemption and the
// SPELL_AURA_IGNORE_MELEE_RESET aura exemption (Spell.cpp:3940-3950).
// The offhand stamp rides haveOffhandWeapon (Unit.cpp:5743 twin:
// CREATURE_FLAG_EXTRA_USE_OFFHAND_ATTACK); Go has no creature ranged
// swing timer, so the RANGED_ATTACK reset has no model. Channeled
// casts are excluded by the call sites: C++ runs finish — and this
// leg — at natural channel end (Spell.cpp:3625), and Go has no
// creature channel-end event to hang it on.
func (s *Server) resetCreatureAttackTimersOnSpellFinish(m *creatureMotion, spell wotlk.Spell, castMs uint32, triggered bool, now time.Time) {
	if m == nil || triggered {
		return
	}
	if spell.InterruptFlags&spellInterruptFlagInterrupt == 0 {
		return
	}
	if castMs == 0 && spell.AttributesEx6&spellAttr6NotResetSwingIfInstant != 0 {
		return
	}
	if spell.AttributesEx1&spellAttr2NotResetAutoActions != 0 {
		return
	}
	if s.creatureHasIgnoreMeleeResetForSpell(m, spell) {
		return
	}
	m.LastAttack = now
	if m.canDualWield() {
		m.LastOffhandAttack = now
	}
}

// aiSpellTargetClass mirrors the target-classification leg of
// UnitAI::FillAISpellInfo (UnitAI.cpp:210-226): only when the spell has a
// non-zero max range, implicit-target hits upgrade the default AITARGET_SELF:
// TARGET_UNIT_TARGET_ENEMY (6) or TARGET_DEST_TARGET_ENEMY (53) -> VICTIM,
// TARGET_UNIT_DEST_AREA_ENEMY (16) -> ENEMY; a SPELL_EFFECT_APPLY_AURA (6)
// effect on TARGET_UNIT_TARGET_ENEMY -> DEBUFF, and a positive aura ->
// BUFF (SharedDefines.h:1447, 1452, 1489).
func (s *Server) aiSpellTargetClass(spell wotlk.Spell) int {
	target := aiSpellTargetSelf
	if s == nil || s.Data == nil {
		return target
	}
	maxRange := float32(0)
	if spellRange, rangeFound, rangeErr := s.Data.SpellRange(spell.RangeIndex); rangeErr == nil && rangeFound {
		maxRange = spellRange.MaxHostile
	}
	if maxRange == 0 {
		return target
	}
	for i := range spell.Effects {
		eff := spell.Effects[i]
		targetType := eff.ImplicitTargetA
		switch targetType {
		case 6, 53: // TARGET_UNIT_TARGET_ENEMY, TARGET_DEST_TARGET_ENEMY
			if target < aiSpellTargetVictim {
				target = aiSpellTargetVictim
			}
		case 16: // TARGET_UNIT_DEST_AREA_ENEMY
			if target < aiSpellTargetEnemy {
				target = aiSpellTargetEnemy
			}
		}
		if eff.Effect == spellEffectApplyAura {
			if targetType == 6 {
				if target < aiSpellTargetDebuff {
					target = aiSpellTargetDebuff
				}
			} else if spellIsPositive(spell) {
				if target < aiSpellTargetBuff {
					target = aiSpellTargetBuff
				}
			}
		}
	}
	return target
}

// combatReachOrDefault mirrors the engine's default combat reach (1.5,
// the C++ UNIT_FIELD_COMBATREACH default for units without model data).
// setCreatureActiveLocked is WorldObject::setActive
// (Object.cpp:1011-1047) for a creature motion, motionMu held:
// same-state is a no-op, and an NPCBot is never deactivated
// (Object.cpp:1019-1021). The latch is the whole state here —
// AddToActive/RemoveFromActive have no registry twin; the
// active-stepping passes read motion.Active directly. The
// player early-return has no creature-surface analog.
func setCreatureActiveLocked(m *creatureMotion, on bool) {
	if m == nil || m.Active == on {
		return
	}
	if !on && m.FlagsExtra&creatureFlagExtraNPCBot != 0 {
		return
	}
	m.Active = on
}

func (m *creatureMotion) combatReachOrDefault() float32 {
	if m == nil || m.CombatReach <= 0 {
		return 1.5
	}
	return m.CombatReach
}

// respawnPosition is Creature::GetRespawnPosition (Creature.cpp:2749-2770):
// the spawn point with the wander distance when the creature carries a
// spawn record, else the home position with distance 0. Home drifts via
// waypoints/SetHomePosition; Spawn never moves.
func (m *creatureMotion) respawnPosition() (x, y, z, o float32, dist float64) {
	if m == nil {
		return 0, 0, 0, 0, 0
	}
	if m.SpawnKnown {
		return m.SpawnX, m.SpawnY, m.SpawnZ, m.SpawnO, m.Wander
	}
	return m.HomeX, m.HomeY, m.HomeZ, m.HomeO, 0
}

// spellRangeFlagMelee / spellRangeFlagRanged mirror SpellRangeFlags
// (Spell.h:112-113).
const (
	spellRangeFlagMelee  = 1
	spellRangeFlagRanged = 2
)

// aiDoCastVictimInRange mirrors Spell::CheckRange (Spell.cpp:6540-6575,
// strict=true via Spell::prepare:3100) with GetMinMaxRange(strict=true)
// for the UnitAI::DoCast victim arm: the exact 3D center distance must sit
// inside [minRange, maxRange]. A MELEE-flagged range collapses to the
// caster's melee range (Unit::GetMeleeRange, Unit.cpp:614-618); otherwise
// maxRange = MaxHostile + both combat reaches, and minRange = MinHostile
// (+ melee range for SPELL_RANGE_RANGED) plus both reaches only when
// MinHostile > 0 and the range is not RANGED-flagged — a 0-min spell casts
// at melee range in C++. Deltas: the both-moving +8/3 arm has no Go model
// (motions carry no walk/run flag distinction), and SPELLMOD_RANGE / the
// REQ_AMMO ranged-weapon arm are player-side; a missing DBC range row stays
// permissive per the unknown-data convention.
func (s *Server) aiDoCastVictimInRange(motion *creatureMotion, target *playerPos, spell wotlk.Spell, cReach, victimReach float32) bool {
	if s == nil || s.Data == nil || motion == nil || target == nil {
		return true
	}
	rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex)
	if err != nil || !ok {
		return true
	}
	dist := float32(distance3D(motion.X, motion.Y, motion.Z, target.X, target.Y, target.Z))
	var minRange, maxRange float32
	if rangeEntry.Flags&spellRangeFlagMelee != 0 {
		maxRange = float32(calcMeleeRange(cReach, victimReach))
	} else {
		minRange = rangeEntry.MinHostile
		maxRange = rangeEntry.MaxHostile
		if rangeEntry.Flags&spellRangeFlagRanged != 0 {
			minRange += float32(calcMeleeRange(cReach, victimReach))
		} else if minRange > 0 {
			minRange += cReach + victimReach
		}
		maxRange += cReach + victimReach
	}
	if dist > maxRange {
		return false
	}
	if minRange > 0 && dist < minRange {
		return false
	}
	return true
}

// aiThreatUnitPos resolves a threat entry's live position and combat reach:
// players via the tick's player list or their session, other units (pets)
// via the creature motion map. allowMotionLookup=false is for callers
// holding motionMu (the engage path), where the motion map cannot be
// consulted — the C++ IsInMap/InSamePhase gate (Unit.cpp:585) then
// excludes them, documented. isPlayer mirrors DefaultTargetSelector's
// _playerOnly arm (UnitAI.cpp:270: TYPEID_PLAYER).
func (s *Server) aiThreatUnitPos(m *creatureMotion, guid uint64, players []playerPos, allowMotionLookup bool) (x, y, z, reach float32, isPlayer, ok bool) {
	if s == nil || m == nil || guid == 0 {
		return 0, 0, 0, 0, false, false
	}
	for i := range players {
		if players[i].GUID == guid && players[i].Sess != nil && players[i].Sess.player != nil {
			reach = players[i].Sess.player.CombatReach
			if reach <= 0 {
				reach = 1.5
			}
			return players[i].X, players[i].Y, players[i].Z, reach, true, true
		}
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
		reach = sess.player.CombatReach
		if reach <= 0 {
			reach = 1.5
		}
		return sess.player.X, sess.player.Y, sess.player.Z, reach, true, true
	}
	if allowMotionLookup {
		if cm := s.findCreatureMotion(m.Map, m.InstanceID, guid); cm != nil {
			reach = cm.CombatReach
			if reach <= 0 {
				reach = 1.5
			}
			return cm.X, cm.Y, cm.Z, reach, false, true
		}
	}
	return 0, 0, 0, 0, false, false
}

// aiSpellThreatCandidates mirrors the SelectTarget threat-list scan behind
// UnitAI::DoCast's ENEMY/DEBUFF arms (UnitAI.cpp:126-147): every threat
// entry within GetMaxRange(false) of the caster, player-only via
// SPELL_ATTR3_ONLY_TARGET_PLAYERS, the victim included (withTank=true).
// Range is DefaultTargetSelector's (UnitAI.cpp:273): 3D distance strictly
// below maxRange plus both combat reaches (Unit::IsWithinCombatRange,
// Unit.cpp:583-597); maxRange<=0 disables the filter (dist 0 is ignored).
func (s *Server) aiSpellThreatCandidates(m *creatureMotion, maxRange float32, playerOnly bool, players []playerPos, allowMotionLookup bool) []uint64 {
	if m == nil || m.ThreatMgr == nil {
		return nil
	}
	reach := m.combatReachOrDefault()
	var candidates []uint64
	for _, e := range m.ThreatMgr.SortedEntriesAvailable() {
		if e.VictimGUID == 0 {
			continue
		}
		x, y, z, vreach, isPlayer, ok := s.aiThreatUnitPos(m, e.VictimGUID, players, allowMotionLookup)
		if !ok {
			continue
		}
		if playerOnly && !isPlayer {
			continue
		}
		if maxRange > 0 && distance3D(m.X, m.Y, m.Z, x, y, z) >= float64(maxRange+reach+vreach) {
			continue
		}
		candidates = append(candidates, e.VictimGUID)
	}
	return candidates
}

// aiDoCastMaxRange mirrors the range term of UnitAI::DoCast's ENEMY/DEBUFF
// arms (UnitAI.cpp:129, 137): spellInfo->GetMaxRange(false).
func (s *Server) aiDoCastMaxRange(spell wotlk.Spell) float32 {
	if s != nil && s.Data != nil {
		if rangeEntry, ok, err := s.Data.SpellRange(spell.RangeIndex); err == nil && ok {
			return rangeEntry.MaxHostile
		}
	}
	return 0
}

// resolveAISpellTargetGUID mirrors UnitAI::DoCast target selection
// (UnitAI.cpp:113-163): SELF/ALLY/BUFF -> me; VICTIM -> the current
// victim; DEBUFF -> the victim when it passes DefaultTargetSelector
// (in range, playerOnly; the -spellId aura arm has no Go creature-aura
// model so it always passes), else a random in-range threat entry;
// ENEMY -> a random in-range threat entry, victim included
// (withTank=true), player-only when SPELL_ATTR3_ONLY_TARGET_PLAYERS.
// A null pick returns 0: C++ returns SPELL_FAILED_BAD_TARGETS without
// casting, and callers must skip the cast (the event still re-arms).
func (s *Server) resolveAISpellTargetGUID(m *creatureMotion, spell wotlk.Spell, victimGUID uint64, players []playerPos, allowMotionLookup bool) uint64 {
	if m == nil {
		return victimGUID
	}
	switch s.aiSpellTargetClass(spell) {
	case aiSpellTargetVictim:
		if victimGUID == 0 {
			return m.GUID
		}
		return victimGUID
	case aiSpellTargetDebuff:
		maxRange := s.aiDoCastMaxRange(spell)
		playerOnly := spell.AttributesEx3&spellAttr3OnlyTargetPlayers != 0
		if victimGUID != 0 {
			if x, y, z, vreach, isPlayer, ok := s.aiThreatUnitPos(m, victimGUID, players, allowMotionLookup); ok &&
				(!playerOnly || isPlayer) &&
				(maxRange <= 0 || distance3D(m.X, m.Y, m.Z, x, y, z) < float64(maxRange+m.combatReachOrDefault()+vreach)) {
				return victimGUID
			}
		}
		if candidates := s.aiSpellThreatCandidates(m, maxRange, playerOnly, players, allowMotionLookup); len(candidates) > 0 {
			return candidates[rand.Intn(len(candidates))]
		}
		return 0
	case aiSpellTargetEnemy:
		maxRange := s.aiDoCastMaxRange(spell)
		playerOnly := spell.AttributesEx3&spellAttr3OnlyTargetPlayers != 0
		if candidates := s.aiSpellThreatCandidates(m, maxRange, playerOnly, players, allowMotionLookup); len(candidates) > 0 {
			return candidates[rand.Intn(len(candidates))]
		}
		return 0
	default:
		return m.GUID
	}
}

// breakableCCAuraPresent is the shared Unit::HasBreakableByDamageAuraType
// scan (Unit.cpp:663-671): true when any live (non-stopped) aura of the
// five breakable CC types (CONFUSE/FEAR/STUN/ROOT/TRANSFORM) carries
// AURA_INTERRUPT_FLAG_TAKE_DAMAGE. C++ applies no caster filter — the
// excludeCasterChannel parameter of HasBreakableByDamageCrowdControlAura
// (Unit.cpp:673-677) only excludes the caller's own currently-channeled
// spell (channeled CC like Seduction must not self-trigger), which has no
// Go model (no creature channeled-spell state) and is vacuous. C++ checks
// aura EFFECTS by type; Go stores a single activeAura per spell (keyed by
// spell ID) carrying one AuraType, so a multi-effect aura whose CC effect
// is not the stored one is missed — noted, not bridged.
func breakableCCAuraPresent(auras map[uint32]*activeAura) bool {
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		switch aura.AuraType {
		case spellAuraModConfuse, spellAuraModFear, spellAuraModStun, spellAuraModRoot, spellAuraTransform:
		default:
			continue
		}
		if getSpellAuraInterruptFlags(aura.SpellID, aura.AuraInterruptFlags)&auraInterruptFlagTakeDamage != 0 {
			return true
		}
	}
	return false
}

// breakableStunAuraPresent is the stun-only leg of breakableCCAuraPresent:
// Unit::HasBreakableByDamageAuraType(SPELL_AURA_MOD_STUN) (Unit.cpp:663-671),
// the stun leg of ThreatReference::ShouldBeSuppressed
// (ThreatManager.cpp:118-119). The other four breakable CC types do not
// suppress — only confuse (any aura, not just breakable) and breakable
// stun feed ShouldBeSuppressed — so the five-type union above would
// wrongly suppress feared, rooted and transformed victims.
func breakableStunAuraPresent(auras map[uint32]*activeAura) bool {
	for _, aura := range auras {
		if aura == nil || aura.Stopped || aura.AuraType != spellAuraModStun {
			continue
		}
		if getSpellAuraInterruptFlags(aura.SpellID, aura.AuraInterruptFlags)&auraInterruptFlagTakeDamage != 0 {
			return true
		}
	}
	return false
}

// aiVictimHasBreakableCC bridges the CasterAI::UpdateAI guard
// (CombatAI.cpp:155):
// me->EnsureVictim()->HasBreakableByDamageCrowdControlAura(me)
// (Unit.cpp:673-683). CORRECTION (2026-10-11): the earlier twin required
// the aura's caster to be the creature itself — C++ applies no caster
// filter; the parameter only names the channeled-spell exclusion. CC
// applied by any unit now triggers the guard.
func (s *Server) aiVictimHasBreakableCC(m *creatureMotion, sess *session) bool {
	if m == nil || sess == nil {
		return false
	}
	return breakableCCAuraPresent(sess.activeAuras)
}

// aiCreatureVictimHasBreakableCC is the creature-victim twin of
// aiVictimHasBreakableCC: the victim's breakable CC lives in the creature
// aura store, scanned under auraMu like petVictimHasBreakableCC.
func (s *Server) aiCreatureVictimHasBreakableCC(m *creatureMotion, victimGUID uint64) bool {
	if s == nil || m == nil || victimGUID == 0 {
		return false
	}
	key := creatureAuraKey{Map: m.Map, InstanceID: m.InstanceID, GUID: victimGUID}
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	return breakableCCAuraPresent(s.activeCreatureAuras[key])
}

// scheduleAISpellEvents bridges the pre-arm of CombatAI::JustEngagedWith
// (CombatAI.cpp:76-88): every AICOND_COMBAT template spell gets its first
// event at now + cooldown + rand32() % cooldown. The jitter leg is skipped
// when the cooldown is 0 (rand32() % 0 is undefined in C++; RecoveryTime is
// 0 only for instant-cooldown DBC rows).
func (s *Server) scheduleAISpellEvents(m *creatureMotion, now time.Time) {
	if s == nil || m == nil || s.Data == nil {
		return
	}
	// AggressorAI (CombatAI.cpp:43-50) has no event system at all: no
	// JustEngagedWith override, no _events, UpdateAI is UpdateVictim +
	// DoMeleeAttackIfReady only. The generic engage pre-arm must not
	// arm template-spell events for it, or the combat tick would cast
	// spells a C++ aggressor never casts.
	if m.AIName == "AggressorAI" {
		return
	}
	if m.SpellEventTimes == nil {
		m.SpellEventTimes = make(map[uint32]time.Time)
	}
	for _, spellID := range m.Spells {
		spellInfo, found, err := s.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		if s.aiSpellCondition(spellInfo) != aiSpellCondCombat {
			continue
		}
		cooldown := aiSpellCooldownMs(spellInfo)
		delay := cooldown
		if cooldown > 0 {
			delay += uint32(rand.Intn(int(cooldown)))
		}
		m.SpellEventTimes[spellID] = now.Add(time.Duration(delay) * time.Millisecond)
	}
}

// scheduleCasterAISpellEvents bridges CasterAI::JustEngagedWith
// (CombatAI.cpp:139-162): every AICOND_COMBAT template spell schedules at
// realCooldown (RecoveryTime + StartRecoveryTime, UnitAI.cpp:227); the
// randomly picked spell (rand32() % _spells.size() over the DBC-valid list,
// i.e. the CombatAI::InitializeAI gate) is cast immediately via the DoCast
// analog and its schedule additionally absorbs the current cast time. When
// the pick lands on an AGGRO/DIE spell nothing extra fires — the AGGRO arm
// is cast separately by castAggroConditionSpells.
func (s *Server) scheduleCasterAISpellEvents(ctx context.Context, m *creatureMotion, victimGUID uint64, now time.Time, players []playerPos, allowMotionLookup bool) {
	if s == nil || m == nil || victimGUID == 0 || len(m.Spells) == 0 || s.Data == nil {
		return
	}
	if m.SpellEventTimes == nil {
		m.SpellEventTimes = make(map[uint32]time.Time)
	}
	var valid []uint32
	var infos []wotlk.Spell
	var combat []bool
	for _, spellID := range m.Spells {
		spellInfo, found, err := s.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		valid = append(valid, spellID)
		infos = append(infos, spellInfo)
		combat = append(combat, s.aiSpellCondition(spellInfo) == aiSpellCondCombat)
	}
	if len(valid) == 0 {
		return
	}
	pick := rand.Intn(len(valid))
	for i, spellID := range valid {
		if !combat[i] {
			continue
		}
		delay := aiSpellRealCooldownMs(infos[i])
		if i == pick {
			// UnitAI::DoCast (UnitAI.cpp:113-163): a null target pick
			// (ENEMY/DEBUFF with no in-range candidate) casts nothing
			// (SPELL_FAILED_BAD_TARGETS) but still consumes the event.
			// CasterAI::JustEngagedWith (CombatAI.cpp:150) adds the
			// just-cast spell's GetCurrentSpellCastTime, which is 0
			// when no spell registered — so a null pick adds no cast
			// time to the re-arm.
			if tgt := s.resolveAISpellTargetGUID(m, infos[i], victimGUID, players, allowMotionLookup); tgt != 0 {
				s.castCreatureSpell(ctx, m, spellID, tgt)
				delay += s.creatureAISpellCastTimeMs(m, infos[i])
			}
		}
		m.SpellEventTimes[spellID] = now.Add(time.Duration(delay) * time.Millisecond)
	}
}

// dueAISpell bridges the event-execution arm of CombatAI::UpdateAI /
// CasterAI::UpdateAI (CombatAI.cpp:90-106, 153-166): it returns the first
// due AICOND_COMBAT template spell in _spells order (EventMap pops the
// earliest scheduled event; _spells order is the m_spells[8] array order,
// CreatureData.h:144), with its DoCast target. A creature whose schedule
// was never armed (an engage path that predates the scheduler) arms lazily
// here via the CombatAI/CasterAI engage pre-arm, matching the C++ invariant
// that _events is always armed by JustEngagedWith.
func (s *Server) dueAISpell(ctx context.Context, m *creatureMotion, victimGUID uint64, now time.Time, players []playerPos, allowMotionLookup bool) (uint32, wotlk.Spell, uint64, bool) {
	if s == nil || m == nil || s.Data == nil || len(m.Spells) == 0 {
		return 0, wotlk.Spell{}, 0, false
	}
	// AggressorAI has no event system (CombatAI.cpp:43-50): even a
	// schedule armed before this guard existed must never fire here.
	if m.AIName == "AggressorAI" {
		return 0, wotlk.Spell{}, 0, false
	}
	armed := false
	if m.SpellEventTimes != nil {
		for _, spellID := range m.Spells {
			if t, ok := m.SpellEventTimes[spellID]; ok && !t.IsZero() {
				armed = true
				break
			}
		}
	}
	if !armed {
		if m.AIName == "CasterAI" {
			s.scheduleCasterAISpellEvents(ctx, m, victimGUID, now, players, allowMotionLookup)
		} else {
			s.scheduleAISpellEvents(m, now)
		}
	}
	for _, spellID := range m.Spells {
		spellInfo, found, err := s.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		if s.aiSpellCondition(spellInfo) != aiSpellCondCombat {
			continue
		}
		if fireAt, ok := m.SpellEventTimes[spellID]; ok && !fireAt.After(now) {
			return spellID, spellInfo, s.resolveAISpellTargetGUID(m, spellInfo, victimGUID, players, allowMotionLookup), true
		}
	}
	return 0, wotlk.Spell{}, 0, false
}

// rearmAISpell schedules a fired spell's next event: CombatAI::UpdateAI
// (CombatAI.cpp:96-99) re-arms with cooldown + rand32() % cooldown
// (cooldown = max(5000, RecoveryTime), CreatureAIImpl.h:55, UnitAI.cpp:208-209);
// CasterAI::UpdateAI (CombatAI.cpp:163-166) re-arms with
// (casttime ? casttime : 500ms) + realCooldown. The UNIT_STATE_CASTING
// early-out is bridged by motion.CastingUntil, gated in the combat tick
// above (CombatAI.cpp:97, 159) — the schedule keeps ticking during the
// cast exactly as C++'s EventMap does past the early-out return.
func (s *Server) rearmAISpell(m *creatureMotion, spell wotlk.Spell, spellID uint32, now time.Time) {
	s.rearmAISpellWithCastTime(m, spell, spellID, now, s.creatureAISpellCastTimeMs(m, spell))
}

// rearmAISpellWithCastTime is the rearmAISpell body with the CasterAI
// cast-time leg supplied by the caller: CasterAI::UpdateAI
// (CombatAI.cpp:163-166) reads GetCurrentSpellCastTime, which is 0 when
// the DoCast registered no spell (Unit.cpp:3235-3240) — a null target or
// a failed destination — so those arms re-arm with the 500ms fallback
// instead of the full cast time. Callers that fired a cast pass the
// computed cast time via rearmAISpell.
func (s *Server) rearmAISpellWithCastTime(m *creatureMotion, spell wotlk.Spell, spellID uint32, now time.Time, castTimeMs uint32) {
	if m == nil {
		return
	}
	if m.SpellEventTimes == nil {
		m.SpellEventTimes = make(map[uint32]time.Time)
	}
	var delay uint32
	if m.AIName == "CasterAI" {
		castTime := castTimeMs
		if castTime == 0 {
			castTime = 500
		}
		delay = castTime + aiSpellRealCooldownMs(spell)
	} else {
		cooldown := aiSpellCooldownMs(spell)
		delay = cooldown
		if cooldown > 0 {
			delay += uint32(rand.Intn(int(cooldown)))
		}
	}
	m.SpellEventTimes[spellID] = now.Add(time.Duration(delay) * time.Millisecond)
}

// charmType mirrors the C++ CharmType enum (Unit.h:618-624) minus
// CHARM_TYPE_VEHICLE (2), which rides the vehicle kit path and never
// reaches charmCreatureFaction. The numeric values match C++ so a
// stored type (playerState.CharmType) reads as the C++ enum.
type charmType uint8

const (
	charmTypeCharm   charmType = 0 // CHARM_TYPE_CHARM (SPELL_AURA_MOD_CHARM 6)
	charmTypePossess charmType = 1 // CHARM_TYPE_POSSESS (SPELL_AURA_MOD_POSSESS 2, puppet summons)
	charmTypeConvert charmType = 3 // CHARM_TYPE_CONVERT (SPELL_AURA_AOE_CHARM 177)
)

func (s *Server) charmCreature(ctx context.Context, key creatureAuraKey, charmerGUID uint64, charmerRace uint8) ([]uint32, uint8, uint8, bool) {
	return s.charmCreatureFaction(ctx, key, charmerGUID, s.raceFaction(charmerRace), charmTypeCharm)
}

// charmCreatureFaction is the charmCreature twin keyed on the charmer's
// faction directly: Unit::SetCharmedBy sets the charmed unit's faction from
// the charmer's faction (Unit.cpp), and a creature charmer has no race to
// map — the call site resolves its motion faction instead. ctype selects
// the SetCharmedBy arm (Unit.cpp:11872-11908): POSSESS casts passives up
// to MAX_CREATURE_SPELLS (8, CreatureData.h:144) with no autocast seed and
// (player charmer only) UNIT_FLAG_POSSESSED; CHARM casts/seeds up to
// MAX_SPELL_CHARM (4) and carries the warlock-demon pet-number leg;
// CONVERT (HandleCharmConvert, SpellAuraEffects.cpp:2946-2958) runs the
// same InitCharmCreateSpells/autocast seed as CHARM but no charm bar and
// no demon leg — the switch's default arm is empty. A creature caster
// never reaches the POSSESS aura arm (HandleModPossess falls back to
// HandleModCharm for TYPEID_UNIT casters); the one creature-charmer
// POSSESS caller is the puppet summon (Puppet::InitSummon,
// TemporarySummon.cpp:464-469), whose POSSESSED-flag/client legs stay
// playerCharmer-gated below.
func (s *Server) charmCreatureFaction(ctx context.Context, key creatureAuraKey, charmerGUID uint64, charmerFaction uint32, ctype charmType) ([]uint32, uint8, uint8, bool) {
	if s == nil || key.GUID == 0 || charmerGUID == 0 {
		return nil, 0, 0, false
	}
	possess := ctype == charmTypePossess
	// Unit::SetCharmedBy guards (Unit.cpp:11779-11800), all before the
	// CastStop/CombatStop and the player charmer's StopCastingCharm /
	// StopCastingBindSight legs below: self-charm refuses, and an
	// already-charmed unit refuses whoever the charmer is — a refused
	// charm must not strip the charmer's prior charm or viewpoint.
	// The peek here is re-checked under the main lock below.
	if key.GUID == charmerGUID {
		return nil, 0, 0, false
	}
	// Unit::SetCharm (Unit.cpp:6211-6226) sets UNIT_FLAG_PLAYER_CONTROLLED
	// only when the charmer is a player; a creature charmer sets
	// m_ControlledByPlayer=false and leaves the flag untouched. Resolve
	// the charmer before motionMu: sessionsMu is never taken under
	// motionMu, and the session lookup is the same player-charmer
	// resolution the charm apply leg already uses.
	charmerSession := s.findSessionByGUID(charmerGUID)
	charmerIsPlayer := charmerSession != nil
	// An unresolvable charmer GUID is not a creature charmer: C++
	// SetCharmedBy takes a live Unit* (null refuses, Unit.cpp:11761),
	// so a GUID resolving to neither a player session nor a creature
	// motion on the target's map/instance refuses instead of stamping
	// faction/PvP 0 as a phantom creature charmer.
	var charmerMotion *creatureMotion
	if charmerSession == nil {
		charmerMotion = s.findCreatureMotion(key.Map, key.InstanceID, charmerGUID)
		if charmerMotion == nil {
			return nil, 0, 0, false
		}
	}
	// Already-charmed peek (Unit.cpp:11794-11799) ahead of the
	// StopCastingCharm/BindSight legs: the authoritative check under
	// the main lock below still runs for the race window.
	s.motionMu.Lock()
	peek := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	alreadyCharmed := peek == nil || peek.Charmed
	s.motionMu.Unlock()
	if alreadyCharmed {
		return nil, 0, 0, false
	}
	// SetCharmedBy (Unit.cpp:11804-11808): a player charmer releases
	// any prior charm first (StopCastingCharm), so AOE/triggered
	// charms still end with one controlled unit, and drops its
	// bind-sight viewpoint (StopCastingBindSight, :11807) whether or
	// not a prior charm existed.
	if charmerSession != nil {
		prior := s.unitCharmedGUID(key.Map, key.InstanceID, charmerGUID)
		if prior == 0 && charmerSession.player != nil {
			// A charmed PLAYER is invisible to the creature scan;
			// the charmer's UNIT_FIELD_CHARM slot carries it.
			prior = charmerSession.player.CharmedGUID
		}
		if prior != 0 && prior != key.GUID {
			charmerSession.stopCastingCharm(ctx)
		}
		charmerSession.stopCastingBindSight()
	}
	// SetCharm (Unit.cpp:6227): the victim PvP byte is overwritten
	// with the charmer's.
	var charmerPVPFlags uint8
	if charmerSession != nil && charmerSession.player != nil {
		charmerPVPFlags = charmerSession.player.PVPFlags
	} else if charmerMotion != nil {
		s.motionMu.Lock()
		charmerPVPFlags = charmerMotion.PVPFlags
		s.motionMu.Unlock()
	}
	s.motionMu.Lock()
	motion := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if motion == nil {
		s.motionMu.Unlock()
		return nil, 0, 0, false
	}
	// Unit::SetCharmedBy (Unit.cpp:11794-11799) refuses a unit that is
	// already charmed, whoever the charmer is; a second aura records
	// but wins no control, flips no charm type, and resets no
	// CharmInfo state, and its later removal is a mismatch no-op in
	// uncharmCreature.
	if motion.Charmed {
		s.motionMu.Unlock()
		return nil, 0, 0, false
	}
	// Pets never take the template load below: a pet's spell list is its
	// learned pet_spell rows (registerPetMotion), and C++ never fills a
	// pet's bar from Creature::m_spells — SetCharmedBy skips both
	// InitCharm/InitPossessCreateSpells for pets (Unit.cpp:11862-11868).
	// Loading here would put template spells the pet never learned on
	// its possess/charm bar whenever its learned list is empty.
	petTarget := motionIsPet(motion)
	if len(motion.Spells) == 0 && !petTarget {
		motion.Spells = s.loadCreatureSpells(ctx, motion.Entry)
	}
	// SetCharmedBy runs InitCharmInfo + InitCharm/InitPossessCreateSpells
	// only when no CharmInfo exists yet (Unit.cpp:11862-11868): pets and
	// controllable guardians carry one from creation, and a guardian
	// charmed once keeps it past uncharm (Unit.cpp:12012-12013), so the
	// ctor legs below (bank, passive, follow, stay/returning clear) and
	// the passive-spell casts run on the fresh-CharmInfo leg only.
	freshCharmInfo := !petTarget && !motion.CharmInfoExists
	var indexedSpells [8]uint32
	if freshCharmInfo {
		// InitCharm/InitPossessCreateSpells iterate the fixed m_spells[]
		// positionally (Unit.cpp:9986, :10013); the compacting
		// motion.Spells would pull a passive past the 4/8 cap into it.
		indexedSpells = s.loadCreatureSpellsIndexed(ctx, motion.Entry)
	}
	if !motion.Charmed {
		motion.CharmUnitFlags = motion.UnitFlags
		motion.CharmFaction = motion.Faction
		motion.CharmOwnerGUID = motion.OwnerGUID
		motion.CharmFactionKnown = motion.FactionKnown
		motion.CharmUnitFlagsKnown = motion.UnitFlagsKnown
		motion.CharmWasWalking = motion.Walking
	}
	if freshCharmInfo {
		// CharmInfo ctor banks _oldReactState (Unit.cpp:9919-9934) for
		// the DeleteCharmInfo restore below: the creature ReactState,
		// falling back to PetReact only when no ReactState was ever
		// assigned (both number 0/1/2, so the bank restores either
		// field — a Lua SetReactState change pre-charm survives).
		motion.CharmOldReact = motion.ReactState
		if !motion.ReactStateKnown {
			motion.CharmOldReact = motion.PetReact
		}
	}
	motion.CharmerGUID = charmerGUID
	firstCharm := !motion.Charmed
	motion.Charmed = true
	if possess && charmerIsPlayer {
		motion.Possessed = true
		// Unit::SetCharmedBy CHARM_TYPE_POSSESS (Unit.cpp:11879-11885):
		// the target gains UNIT_FLAG_POSSESSED (the charmer's
		// REMOVE_CLIENT_CONTROL bit is the caller's, on the player
		// session, not the motion). The whole switch sits under
		// if (playerCharmer) (Unit.cpp:11872), so a creature-charmer
		// puppet possess stamps neither the flag nor Possessed — its
		// cap-8/no-autocast semantics ride ctype alone.
		motion.UnitFlags |= unitFlagPossessed
	}
	if charmerIsPlayer {
		motion.UnitFlags |= unitFlagPlayerControlled
	}
	motion.ControlledByPlayer = charmerIsPlayer
	motion.PVPFlags = charmerPVPFlags
	motion.PVPFlagsKnown = true
	motion.Faction = charmerFaction
	// The sweep re-affirms template faction/flags every tick: a charmed
	// unit's faction and control flags are live charm state, so latch
	// them until uncharm restores the banked values (and their latches).
	motion.FactionKnown = true
	motion.UnitFlagsKnown = true
	// DEVIATION (documented, no behavior change): C++ SetCharm
	// (Unit.cpp:6209-6241) never touches the owner field
	// (UNIT_FIELD_SUMMONEDBY / GetOwnerGUID) — charm state lives in
	// m_charmer / UNIT_FIELD_CHARMEDBY alone. Go overwrites OwnerGUID
	// with the charmer so the pet tick, follow/assist, and command
	// paths drive the charmed unit off the one owner slot; the true
	// pre-charm owner banks in CharmOwnerGUID above and uncharm
	// restores it. Dependents that must see the TRUE owner while
	// charmed read CharmOwnerGUID instead (ownerPlayerSessionOfMotion
	// resilience.go, boss_ai.go/chain_targets.go owner legs,
	// combat.go attacker fallback); anything reading OwnerGUID plain
	// during charm sees the charmer, which is the intended Go model
	// but not the C++ field.
	motion.OwnerGUID = charmerGUID
	if freshCharmInfo {
		// CharmInfo ctor defaults (Unit.cpp:9919-9932): _CommandState =
		// COMMAND_FOLLOW, the stay/returning bools false, and the single
		// react field forced to REACT_PASSIVE — PetAI does no defensive
		// assist and attacks only on explicit command until the charmer
		// changes react on the bar (PetHandler.cpp:269). Both Go fields
		// carry it — PetReact is what the assist paths read, ReactState
		// is the SMSG_PET_SPELLS react byte (Player.cpp:21258 sends
		// GetReactState()). A pre-existing CharmInfo keeps its live
		// command/react/stay state instead.
		motion.PetCommand = PetCommandFollow
		motion.PetStaySet = false
		motion.PetAtStay = false
		motion.PetReturning = false
		motion.PetReact = PetReactPassive
		motion.ReactState = creatureReactPassive
		motion.ReactStateKnown = true
	}
	motion.CharmInfoExists = true
	// Unit::SetCharmedBy CHARM_TYPE_CHARM warlock-demon arm
	// (Unit.cpp:11886-11902): an enslaved demon gets a generated pet
	// number with the stat window on (SetPetNumber(number, true),
	// Unit.cpp:10114-10121) and SetClass(CLASS_MAGE) so the client
	// stat window does not crash; the pet-name timestamp refreshes so
	// a second enslaved demon does not inherit the first one's name.
	// The number is display-only — no character_pet row is minted.
	var demonPetNumber uint32
	if ctype == charmTypeCharm && charmerSession != nil && charmerSession.player != nil &&
		charmerSession.player.Class == 9 && motion.CreatureType == creatureTypeDemon {
		demonPetNumber = s.generatePetNumber()
		motion.CharmPetNumber = demonPetNumber
		motion.CharmOldUnitClass = motion.UnitClass
		motion.UnitClass = 8 // CLASS_MAGE
	}
	motion.InCombat = false
	motion.TargetGUID = 0
	// CombatStop clears the motion master (chase Deactivate,
	// ChaseMovementGenerator.cpp:248), which clears the flag.
	motion.CannotReachTarget = false
	motion.CannotReachSince = time.Time{}
	// SetCharmedBy (Unit.cpp:11833-11844): PauseMovement(0,0,false) +
	// Clear(NORMAL) + StopMoving when no HIGHEST generator remains —
	// the stop broadcast at the interpolated point rides out below.
	// DEVIATION (documented, no behavior change): Go motions carry no
	// MOTION_PRIORITY marker, so the HasMovementGenerator(HIGHEST)
	// gate cannot be read and the spline stop below runs
	// unconditionally — a charmed unit mid involuntary (HIGHEST)
	// movement halts where C++ would let that generator finish.
	charmStop := motion.Moving
	var charmStopX, charmStopY, charmStopZ float32
	if charmStop {
		charmStopX, charmStopY, charmStopZ = creatureSplinePosition(motion, time.Now())
		motion.X, motion.Y, motion.Z = charmStopX, charmStopY, charmStopZ
	}
	motion.Moving = false
	// Unit::SetCharm (Unit.cpp:6233-6237): a charmed unit that was
	// walking runs instead — SetWalk(false) plus the movement-flag
	// heartbeat (sent after the unlock below).
	walkFlipped := false
	if motion.Walking {
		motion.Walking = false
		syncCreatureMovementInfoFlag(motion, movementWalking, false)
		walkFlipped = true
	}
	// Unit::SetCharmedBy (Unit.cpp:11798-11799) CastStops before
	// CombatStop: a live generic/channel cast dies at charm time, so
	// the deferred twin fire and the channel tick must not complete a
	// pre-charm cast. interruptCreatureNonMeleeCasts is the CastStop
	// twin (generic pending + live channel, interrupt.go:382); the
	// no-arm branch clears the bare CastingUntil gate + pending token,
	// the CombatStop precedent (lua_creature_events.go:3771-3777).
	// First-charm only: C++ refuses an already-charmed unit before
	// CastStop (Unit.cpp:11792-11796), so a same-charmer re-apply
	// interrupts nothing.
	var interrupted []interruptedCreatureCast
	if firstCharm {
		interrupted = s.interruptCreatureNonMeleeCasts(motion)
		if len(interrupted) == 0 {
			motion.CastingUntil = time.Time{}
			s.cancelPendingCreatureCast(motion)
		}
	}
	if motion.ThreatMgr != nil {
		motion.ThreatMgr.ClearThreat()
	}
	spells := append([]uint32(nil), motion.Spells...)
	reactState, commandState := motion.ReactState, motion.PetCommand
	if petTarget && !motion.ReactStateKnown {
		// A pet's live react rides PetReact (registerPetMotion); the
		// CharmSpellInitialize react byte is GetReactState().
		reactState = motion.PetReact
	}
	mapID, rawGUID := motion.Map, motion.GUID
	flags, faction := motion.UnitFlags, motion.Faction
	powerType := motion.PowerType
	bytes2 := uint32(motion.SheathState) | uint32(motion.PVPFlags)<<8 | uint32(motion.ShapeshiftForm)<<24
	s.motionMu.Unlock()
	// Spell::cancel packets for the CastStop arms go out after the
	// lock drops, ahead of the CombatStop leg below (C++ order:
	// CastStop, then CombatStop, then InitCharmCreateSpells).
	for _, arm := range interrupted {
		s.sendCreatureInterruptPackets(motion, arm)
	}
	// Unit::SetCharmedBy -> CombatStop (Unit.cpp:11799) pairs the
	// charmed unit's own ClearAllThreat above with RemoveMeFromThreatLists
	// (ThreatManager.cpp:690-697): the charmed creature also drops as a
	// victim from every other unit's threat table, with SMSG_THREAT_REMOVE.
	s.removeThreatVictimFromAllLists(key.Map, key.InstanceID, key.GUID)
	// CharmInfo::InitCharmCreateSpells (Unit.cpp:10003-10050) /
	// InitPossessCreateSpells (Unit.cpp:9967-10001): passive charm
	// spells (MAX_SPELL_CHARM = 4, like the packet addlist) are cast on
	// the charmed unit as triggered self-casts at charm time; the
	// possess arm casts the creature's own spells up to
	// MAX_CREATURE_SPELLS (8), read positionally from m_spells[].
	// Fresh-CharmInfo only: a pre-existing CharmInfo (pet, controllable
	// or previously charmed guardian) skips Init entirely
	// (Unit.cpp:11862-11868), so its passives never re-cast.
	passiveCap := 4
	if possess {
		passiveCap = 8
	}
	if s.Data != nil && freshCharmInfo {
		for x := 0; x < passiveCap; x++ {
			if indexedSpells[x] == 0 {
				continue
			}
			if spell, found, err := s.Data.Spell(indexedSpells[x]); err == nil && found &&
				spell.Attributes&spellAttributePassive != 0 {
				s.castCreatureSpellTriggered(ctx, motion, indexedSpells[x], rawGUID)
			}
		}
	}
	if freshCharmInfo && !possess {
		// InitCharmCreateSpells records the first MAX_SPELL_CHARM
		// template spells in _charmspells (Unit.cpp:10013-10050) and
		// ToggleCreatureAutocast(spellInfo, true) seeds autocast on
		// for every autocastable spell needing an explicit unit
		// target (Unit.cpp:10038-10044) — the bar slot and addlist
		// already showed ACT_ENABLED, but the live autocast list was
		// never seeded, so a charmed creature never autocast until
		// the player toggled the spell by hand.
		var seed []uint32
		if s.Data != nil {
			for x := 0; x < 4; x++ {
				spellID := indexedSpells[x]
				if spellID == 0 {
					continue
				}
				spell, found, err := s.Data.Spell(spellID)
				if err != nil || !found || spell.Attributes&spellAttributePassive != 0 {
					continue
				}
				if spell.AttributesEx&spellAttr1UnautocastableByPet == 0 &&
					spellNeedsExplicitUnitTarget(spell) {
					seed = append(seed, spellID)
				}
			}
		}
		s.motionMu.Lock()
		if m := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID); m == motion {
			m.CharmSpellIDs = [4]uint32{indexedSpells[0], indexedSpells[1], indexedSpells[2], indexedSpells[3]}
			for _, spellID := range seed {
				known := false
				for _, sp := range m.AutocastSpells {
					if sp == spellID {
						known = true
						break
					}
				}
				if !known {
					m.AutocastSpells = append(m.AutocastSpells, spellID)
				}
			}
		}
		s.motionMu.Unlock()
	}
	// SetCharm writes UNIT_FIELD_CHARMEDBY on the victim and
	// UNIT_FIELD_CHARM on the charmer (Unit.cpp:6215/6229); both ride
	// values updates so existing observers see the change.
	charmValues := map[int]uint32{unitFieldFlags: flags, unitFieldFaction: faction, unitFieldCharmedBy: uint32(charmerGUID), unitFieldCharmedBy + 1: uint32(charmerGUID >> 32), unitFieldBytes2: bytes2}
	if demonPetNumber != 0 {
		charmValues[unitFieldPetNumber] = demonPetNumber
		charmValues[unitFieldPetNameTimestamp] = uint32(time.Now().Unix())
		charmValues[unitFieldBytes0] = 8<<8 | powerType<<24 // CLASS_MAGE
	}
	s.broadcastCreatureValuesUpdateInInstance(mapID, motion.InstanceID, rawGUID, charmValues)
	if charmerSession != nil && charmerSession.player != nil && charmerSession.player.CharmedGUID != rawGUID {
		charmerSession.player.CharmedGUID = rawGUID
		charmerSession.sendPlayerUpdate()
	}
	// Unit::SetCharm (Unit.cpp:6233-6237): the walk flip above rides
	// out on a movement-flag heartbeat.
	if charmStop {
		s.broadcastMonsterMoveStopInInstance(mapID, motion.InstanceID, rawGUID, charmStopX, charmStopY, charmStopZ, motion.PhaseMask, motion.TransportGUID)
	}
	if walkFlipped {
		// Creature::SetWalk virtual dispatch also emits the spline
		// run-mode packet (Creature.cpp:3012-3021).
		s.broadcastCreatureSplineMove(mapID, motion.InstanceID, motion.X, motion.Y, rawGUID, protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE, motion.PhaseMask)
		s.sendMovementFlagUpdate(motion, false)
	}
	// SmartAI::OnCharmed (SmartAI.cpp:672-705): a charmed escort ends its
	// path (EndPath(true) fails the escort quest), then the CHARMED event
	// fires with charmed = true. Only a first charm reaches here — a
	// re-apply is refused above, matching C++ SetCharmedBy.
	if firstCharm {
		if st := s.smartStateFor(ctx, motion); st != nil && st.escortState&(smartEscortEscorting|smartEscortPaused|smartEscortReturning) != 0 {
			s.smartEndPath(ctx, motion, st, true)
		}
		s.smartOnCharmed(ctx, motion, true)
	}
	return spells, reactState, commandState, true
}

// restoreCreatureFaction is the creature twin of Unit::RestoreFaction
// (Unit.cpp:12027-12045): a minion (UNIT_MASK_MINION) with a resolvable
// owner takes the owner's live faction — a player owner's effective
// template (the GetFaction field read), a creature owner's motion
// faction — and every other creature takes its creature_template
// faction. The owner read uses CharmOwnerGUID while charmed, since
// Go's OwnerGUID carries the charmer during charm (the deviation
// documented in charmCreatureFaction) where C++ GetOwner() never
// moves. The restored value broadcasts on UNIT_FIELD_FACTIONTEMPLATE.
// A template lookup that fails (no world DB) leaves the faction at 0
// with FactionKnown clear so the motion sweep re-affirms the DB row.
func (s *Server) restoreCreatureFaction(key creatureAuraKey) {
	if s == nil || key.GUID == 0 {
		return
	}
	s.motionMu.Lock()
	motion := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if motion == nil {
		s.motionMu.Unlock()
		return
	}
	ownerGUID := motion.OwnerGUID
	if motion.Charmed {
		ownerGUID = motion.CharmOwnerGUID
	}
	minion := motionIsMinionShape(motion)
	entry := motion.Entry
	mapID, instanceID, rawGUID := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	var faction uint32
	restored := false
	if minion && ownerGUID != 0 {
		if ownerSess := s.findSessionByGUID(ownerGUID); ownerSess != nil && ownerSess.player != nil {
			faction = ownerSess.effectiveFactionTemplate(ownerSess.player.Race)
			restored = true
		} else if ownerMotion := s.findCreatureMotion(key.Map, key.InstanceID, ownerGUID); ownerMotion != nil {
			s.motionMu.Lock()
			faction = ownerMotion.Faction
			s.motionMu.Unlock()
			restored = true
		}
	}
	if !restored && s.WorldStore != nil && s.WorldStore.DB != nil && entry != 0 {
		var templateFaction int64
		if err := s.WorldStore.DB.QueryRowContext(context.Background(), "SELECT COALESCE(faction, 0) FROM creature_template WHERE entry = ?", entry).Scan(&templateFaction); err == nil && templateFaction >= 0 {
			faction = uint32(templateFaction)
			restored = true
		}
	}
	s.motionMu.Lock()
	motion = s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if motion == nil {
		s.motionMu.Unlock()
		return
	}
	motion.Faction = faction
	// A minion's owner faction must survive the sweep's template
	// re-affirm; a template restore lets the sweep keep maintaining
	// the DB value, and an unresolved restore (faction 0) must not
	// latch either.
	motion.FactionKnown = restored && minion && ownerGUID != 0
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, rawGUID, map[int]uint32{unitFieldFaction: faction})
}

func (s *Server) uncharmCreature(key creatureAuraKey, charmerGUID uint64) {
	if s == nil || key.GUID == 0 {
		return
	}
	s.motionMu.Lock()
	motion := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if motion == nil || !motion.Charmed || (charmerGUID != 0 && motion.CharmerGUID != charmerGUID) {
		s.motionMu.Unlock()
		return
	}
	lastCharmer := motion.CharmerGUID
	wasPossessed := motion.Possessed
	// RemoveCharmedBy faction leg (Unit.cpp:11949-11956): a banked
	// _oldFactionId restores verbatim; a banked 0 falls to
	// RestoreFaction (restoreCreatureFaction below, after the main
	// values broadcast so the wire never carries the 0).
	bankedFaction := motion.CharmFaction
	// CombatStop's AttackStop leg: the victim slot before it clears
	// below, for the SMSG_ATTACK_STOP broadcast after the unlock.
	priorVictim := motion.TargetGUID
	creatureDead := motion.Health == 0
	// RemoveCharmedBy deletes the CharmInfo only for non-guardians
	// (Unit.cpp:12012-12013: if (!IsGuardian()) DeleteCharmInfo()):
	// DeleteCharmInfo->RestoreState restores the banked react before
	// the restored AI's OnCharmed (:12020), so CreatureAI::OnCharmed
	// reads the RESTORED react for its engage-unless-passive gate
	// (CreatureAI.cpp:54-70). Guardians (pets included) keep the
	// CharmInfo whole — live react/command/stay/bar/autocast persist,
	// including mid-charm changes — so their gate reads the live react.
	guardian := motion.IsGuardian || motionIsPet(motion)
	react := motion.CharmOldReact
	if guardian {
		react = motion.ReactState
		if !motion.ReactStateKnown {
			react = motion.PetReact
		}
	}
	passive := react == creatureReactPassive
	motion.Charmed = false
	motion.CharmerGUID = 0
	motion.Possessed = false
	// Unit::SetCharm (Unit.cpp:6254-6274) on uncharm touches only the
	// PLAYER_CONTROLLED bit (set when the charmed unit is a player or
	// has a player owner/charmer, cleared otherwise) — it does not
	// restore the whole pre-charm flag word. The banked bit is exactly
	// that recompute for creatures (pets bank it set, wild creatures
	// bank it clear), so restore only this bit and keep flags raised
	// mid-charm (feign-death UNK_29, school-immunity IMMUNE, Lua MOUNT)
	// instead of wiping them with the banked word.
	motion.UnitFlags = motion.UnitFlags&^unitFlagPlayerControlled | motion.CharmUnitFlags&unitFlagPlayerControlled
	// The possess arm's target flag clears unconditionally: the banked
	// pre-charm word never carries POSSESSED (a unit cannot be charmed
	// twice — the already-charmed refusal above), and
	// RemoveCharmedBy's CHARM_TYPE_POSSESS arm (Unit.cpp:11979-11986)
	// removes it alongside the charmer-side arms below.
	if wasPossessed {
		motion.UnitFlags &^= unitFlagPossessed
	}
	if bankedFaction != 0 {
		motion.Faction = bankedFaction
		motion.FactionKnown = motion.CharmFactionKnown
	}
	// The restore above touches only the PLAYER_CONTROLLED and
	// POSSESSED bits, so a flag raised or cleared mid-charm
	// (SetFlag/RemoveFlag(59), Mount, SetImmuneToAll) survives
	// uncharm in value: keep its latch when the restored word
	// differs from the banked word, or the sweep would wipe the
	// mid-charm change on the next tick.
	motion.UnitFlagsKnown = motion.CharmUnitFlagsKnown || motion.UnitFlags != motion.CharmUnitFlags
	motion.OwnerGUID = motion.CharmOwnerGUID
	if !guardian {
		motion.PetCommand = PetCommandStay
	}
	// Unit::SetCharm (Unit.cpp:6275-6279) on uncharm restores the
	// pre-charm walk state with a self-addressed movement-flag
	// heartbeat when it differs (sent after the unlock below).
	walkRestored := false
	if motion.Walking != motion.CharmWasWalking {
		motion.Walking = motion.CharmWasWalking
		syncCreatureMovementInfoFlag(motion, movementWalking, motion.Walking)
		walkRestored = true
	}
	if !guardian {
		// DeleteCharmInfo (Unit.cpp:9909-9917) drops the whole
		// CharmInfo: RestoreState (Unit.cpp:9936-9940) restores the
		// pre-charm react (not forced passive), and the stay
		// position, returning flag, rearranged bar and toggled
		// autocast die with it — a re-charm rebuilds from the
		// creature's spells.
		motion.PetStaySet = false
		motion.PetAtStay = false
		motion.PetReturning = false
		motion.PetReact = motion.CharmOldReact
		motion.ReactState = motion.CharmOldReact
		motion.CharmOldReact = 0
		motion.CharmActionBar = [10]uint32{}
		motion.CharmActionBarSet = false
		motion.AutocastSpells = nil
		motion.CharmSpellIDs = [4]uint32{}
		motion.CharmInfoExists = false
	}
	// Unit::RemoveCharmedBy warlock-demon arm (Unit.cpp:11985-11999):
	// SetPetNumber(0, true) clears the stat-window number and the
	// class byte restores to the template class, ahead of the
	// DeleteCharmInfo leg above in C++ order — a guardian demon keeps
	// its CharmInfo but still loses the number.
	demonRestore := motion.CharmPetNumber != 0
	var restoredUnitClass uint32
	if demonRestore {
		motion.CharmPetNumber = 0
		motion.UnitClass = motion.CharmOldUnitClass
		restoredUnitClass = motion.UnitClass
		motion.CharmOldUnitClass = 0
	}
	motion.CharmUnitFlags = 0
	motion.CharmFaction = 0
	motion.CharmOwnerGUID = 0
	motion.CharmWasWalking = false
	motion.CharmFactionKnown = false
	motion.CharmUnitFlagsKnown = false
	// Unit::RemoveCharmedBy ends charm with CombatStop() (Unit.cpp:11946-11947):
	// the unit leaves combat before the restored AI's OnCharmed runs.
	// CombatStop() takes the mutualPvP=true default (Unit.h:823), so
	// ClearInCombat -> EndAllPvECombat (CombatManager.cpp:344-351)
	// clears the threat table and removes the unit from others' lists
	// — the "threat is kept" reading was wrong (same correction as
	// SMART_ACTION_COMBAT_STOP). CastStop runs first (Unit.cpp:11946),
	// the same twin as the charm leg: a possess-bar cast in flight at
	// uncharm time dies instead of completing under the restored AI.
	interrupted := s.interruptCreatureNonMeleeCasts(motion)
	if len(interrupted) == 0 {
		motion.CastingUntil = time.Time{}
		s.cancelPendingCreatureCast(motion)
	}
	motion.TargetGUID = 0
	motion.InCombat = false
	// CombatStop clears the motion master (chase Deactivate,
	// ChaseMovementGenerator.cpp:248), which clears the flag.
	motion.CannotReachTarget = false
	motion.CannotReachSince = time.Time{}
	motion.Moving = false
	if motion.ThreatMgr != nil {
		motion.ThreatMgr.ClearThreat()
	}
	mapID, instanceID, rawGUID := motion.Map, motion.InstanceID, motion.GUID
	x, y, z, phase := motion.X, motion.Y, motion.Z, motion.PhaseMask
	flags, faction := motion.UnitFlags, motion.Faction
	// The banked owner restored above: when the charmer IS the owner
	// (a pet possessed by its owner), the engage/evade tails below must
	// not fire — the unit resumes owner control instead of engaging its
	// owner (Go's pet tick would otherwise attack the owner, since it
	// drives combat from TargetGUID/InCombat without a hostility gate).
	restoredOwner := motion.OwnerGUID
	s.motionMu.Unlock()
	// SetCharm remove leg (Unit.cpp:6254-6274) recomputes from the
	// restored owner, not the banked pre-charm state: PLAYER_CONTROLLED
	// and m_ControlledByPlayer follow a player owner, and the PvP byte
	// is the owner-player's byte or 0. The owner-player resolution
	// walks the owner chain (ownerPlayerSessionOfMotion per hop): a
	// minion of a creature that is itself a player's minion/pet still
	// resolves to that player, where a direct session lookup on the
	// restored owner alone would clear both. The walk is cycle-guarded
	// and reads each hop's true owner (CharmOwnerGUID while charmed).
	var ownerSession *session
	{
		seen := map[uint64]bool{rawGUID: true}
		hop := restoredOwner
		for hop != 0 && !seen[hop] {
			seen[hop] = true
			if sess := s.findSessionByGUID(hop); sess != nil && sess.player != nil {
				ownerSession = sess
				break
			}
			hopMotion := s.findCreatureMotion(mapID, instanceID, hop)
			if hopMotion == nil {
				break
			}
			if sess := s.ownerPlayerSessionOfMotion(hopMotion); sess != nil && sess.player != nil {
				ownerSession = sess
				break
			}
			s.motionMu.Lock()
			next := hopMotion.OwnerGUID
			if hopMotion.Charmed {
				next = hopMotion.CharmOwnerGUID
			}
			s.motionMu.Unlock()
			hop = next
		}
	}
	s.motionMu.Lock()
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
	flags = motion.UnitFlags
	bytes2 := uint32(motion.SheathState) | uint32(motion.PVPFlags)<<8 | uint32(motion.ShapeshiftForm)<<24
	uncharmPowerType := motion.PowerType
	s.motionMu.Unlock()
	for _, arm := range interrupted {
		s.sendCreatureInterruptPackets(motion, arm)
	}
	uncharmValues := map[int]uint32{unitFieldFlags: flags, unitFieldFaction: faction, unitFieldCharmedBy: 0, unitFieldCharmedBy + 1: 0, unitFieldBytes2: bytes2}
	if demonRestore {
		uncharmValues[unitFieldPetNumber] = 0
		uncharmValues[unitFieldBytes0] = restoredUnitClass<<8 | uncharmPowerType<<24
	}
	if bankedFaction == 0 {
		// RestoreFaction twin below broadcasts the real value; the
		// main update must not carry the banked 0 first.
		delete(uncharmValues, unitFieldFaction)
	}
	s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, rawGUID, uncharmValues)
	if bankedFaction == 0 {
		s.restoreCreatureFaction(key)
	}
	// CombatStop (Unit.cpp:11946-11947) -> AttackStop: a victim was
	// set, so observers get SMSG_ATTACK_STOP for the dropped swing.
	if priorVictim != 0 {
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(rawGUID, priorVictim, false), mapID, instanceID, x, y, z, phase)
	}
	if lastCharmer != 0 {
		if cs := s.findSessionByGUID(lastCharmer); cs != nil && cs.player != nil && cs.player.CharmedGUID == rawGUID {
			cs.player.CharmedGUID = 0
			cs.sendPlayerUpdate()
		}
	}
	if walkRestored {
		opcode := protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE
		if motion.Walking {
			opcode = protocol.OpcodeSMSG_SPLINE_MOVE_SET_WALK_MODE
		}
		s.broadcastCreatureSplineMove(mapID, instanceID, x, y, rawGUID, opcode, phase)
		s.sendMovementFlagUpdate(motion, true)
	}
	s.removeThreatVictimFromAllLists(mapID, instanceID, rawGUID)
	s.broadcastThreatClearInInstance(mapID, instanceID, x, y, z, rawGUID, phase)
	// Unit::RemoveCharmedBy CHARM_TYPE_POSSESS (Unit.cpp:11979-11986):
	// the player charmer regains self-control (SetClientControl(charmer,
	// true)) and drops UNIT_FLAG_REMOVE_CLIENT_CONTROL. The target-side
	// control-off packet rides the remove-leg callers (as for charm);
	// this state lives on the charmer's session, so it is not gated on
	// the charmer sharing the creature's map — an offline charmer has no
	// session left to carry a stale bit.
	if wasPossessed && lastCharmer != 0 {
		if cs := s.findSessionByGUID(lastCharmer); cs != nil && cs.player != nil {
			cs.player.UnitFlags &^= unitFlagRemoveClientControl
			cs.sendPlayerUnitFlagsUpdate()
			cs.sendClientControl(lastCharmer, true)
		}
	}
	// Unit::RemoveCharmedBy (Unit.cpp:12008-12009): the player charmer
	// clears the control bar unless the removed unit is still its first
	// controlled unit. SetCharm(this, false) already ran above, so
	// GetFirstControlled (Unit.cpp:6367-6374, firstControlledGUID)
	// reads the post-uncharm controlled set — the charmed slot now
	// empty, falling back to the minion pet — so the gate is false
	// exactly when the removed unit IS the charmer's own pet
	// (possess-pet uncharm, whose bar PetSpellInitialize re-sends
	// instead, via unpossessPetTail), and also when another charmed
	// unit remains first-controlled. A non-player charmer has no
	// session to send to.
	if lastCharmer != 0 {
		if cs := s.findSessionByGUID(lastCharmer); cs != nil && cs.player != nil && s.firstControlledGUID(mapID, instanceID, lastCharmer) != rawGUID {
			cs.sendRemoveControlBar()
		}
	}
	// RemoveCharmedBy (Unit.cpp:12014-12015): ApplyControlStatesIfNeeded
	// re-applies any stun/root/confuse/fear another aura still holds,
	// ahead of the OnCharmed engage/evade tail below.
	if m := s.findCreatureMotion(mapID, instanceID, rawGUID); m != nil {
		s.applyControlStatesIfNeededCreature(m)
	}
	// SmartAI::OnCharmed (SmartAI.cpp:672-705) uncharm arm, ahead of
	// the last-charmer engage below: out of evade mode, a repeating
	// waypoint path restarts (StartPath(_run, path id, true) — the
	// repeat flag and path id survive the charm-time EndPath(true),
	// which returns before the EndPath restart leg), else the walk
	// flag re-applies from _run. Only SmartAI creatures take it
	// (smartStateFor is nil otherwise); the escortRun default is
	// true at state creation, the C++ ctor _run(true) twin, so a
	// never-pathed creature keeps running instead of walking.
	if m := s.findCreatureMotion(mapID, instanceID, rawGUID); m != nil {
		s.motionMu.Lock()
		evading := m.Evading
		s.motionMu.Unlock()
		if !evading {
			if st := s.smartStateFor(context.Background(), m); st != nil {
				if st.escortRepeat {
					s.smartStartPath(context.Background(), m, st, st.escortRun, st.escortPathID, true, 0)
				} else {
					s.smartSetRun(m, st, st.escortRun)
				}
			}
		}
	}
	// CreatureAI::OnCharmed (CreatureAI.cpp:54-70): the restored AI engages
	// the last charmer unless passive (the EngageWithTarget 0.0f threat seed,
	// Unit.cpp:8429-8438). ObjectAccessor::GetUnit only resolves live units
	// in the creature's map, so a gone charmer is not engaged — checked
	// without the motion lock (findSessionByGUID takes sessionsMu, and no
	// caller holds motionMu across it). The lastCharmer==0 arm needs no
	// bridge: the C++ gate `me->LastCharmerGUID` is false there, so C++ does
	// nothing too.
	engaged := false
	ownerCharmer := lastCharmer != 0 && restoredOwner == lastCharmer
	// Dead gates: EngageWithTarget on a dead creature or against a
	// dead charmer never starts a fight (Unit::EngageWithTarget /
	// CanAttack alive legs) — the corpse/ghost charmer is not
	// engaged, and the evade tail below is skipped for a dead
	// creature (EnterEvadeMode on a corpse would restore health).
	charmerDead := false
	if lastCharmer != 0 {
		if cs := s.findSessionByGUID(lastCharmer); cs != nil && cs.player != nil {
			charmerDead = (cs.player.Health == 0 && cs.player.MaxHealth > 0) || cs.player.PlayerFlags&playerFlagGhost != 0
		} else if cm := s.findCreatureMotion(mapID, instanceID, lastCharmer); cm != nil {
			s.motionMu.Lock()
			charmerDead = cm.Health == 0
			s.motionMu.Unlock()
		}
	}
	if lastCharmer != 0 && !passive && !ownerCharmer && !creatureDead && !charmerDead && s.charmerResolvesInInstance(mapID, instanceID, lastCharmer) {
		s.motionMu.Lock()
		m := s.findCreatureMotionLocked(mapID, instanceID, rawGUID)
		if m != nil && !m.Charmed {
			if m.ThreatMgr == nil {
				m.ThreatMgr = NewThreatManager(m)
			}
			charmerSess := s.findSessionByGUID(lastCharmer)
			var charmerMotion *creatureMotion
			if charmerSess == nil {
				charmerMotion = s.findCreatureMotionLocked(mapID, instanceID, lastCharmer)
			}
			// CreatureAI::OnCharmed (CreatureAI.cpp:54-70) engages via
			// EngageWithTarget -> AddThreat: a new threat ref fires AtEngage
			// (JustStartedThreateningMe -> EngagementStart), but a charmer
			// already on the CombatStop-kept threat list adds to an existing
			// ref, which never reaches ProcessAIUpdates — so the dismount /
			// home legs run only on a new ref.
			charmerNew := !m.ThreatMgr.HasThreatEntry(lastCharmer)
			s.creatureAddThreat(m, lastCharmer, 0, true, charmerSess, charmerMotion)
			if charmerNew {
				creatureAtEngage(m)
			}
			m.TargetGUID = lastCharmer
			m.InCombat = true
			engaged = true
		}
		s.motionMu.Unlock()
		if engaged {
			if m := s.findCreatureMotion(mapID, instanceID, rawGUID); m != nil {
				s.sendAIReactionHostileOnAttack(m)
			}
			startPkt := buildAttackStart(rawGUID, lastCharmer)
			s.broadcastToVisibleSetForCreature(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, mapID, instanceID, rawGUID)
		}
	}
	if lastCharmer != 0 && !engaged && !ownerCharmer && !creatureDead {
		// The no-engage tail: C++ clears LastCharmerGUID and, still out of
		// combat, evades home (EnterEvadeMode(EVADE_REASON_NO_HOSTILES)) —
		// the evade clears the threat table CombatStop kept, restores health,
		// and resets the tap. triggerCreatureEvade locks motionMu itself and
		// fires Lua hooks, so the motion is re-looked-up and re-checked
		// unlocked, matching the threat.go:849 pattern; a motion that
		// re-engaged or despawned in between keeps its current state.
		s.motionMu.Lock()
		m := s.findCreatureMotionLocked(mapID, instanceID, rawGUID)
		evade := m != nil && !m.Charmed && !m.InCombat
		s.motionMu.Unlock()
		if evade {
			s.triggerCreatureEvade(context.Background(), m, time.Now())
		}
	}
	// SmartAI::OnCharmed (SmartAI.cpp:672-705) runs its event fire last,
	// after the uncharm motion tails above — the CHARMED event fires with
	// charmed = false. The motion is re-looked-up: it may have despawned
	// during the evade tail.
	if m := s.findCreatureMotion(mapID, instanceID, rawGUID); m != nil {
		s.smartOnCharmed(context.Background(), m, false)
	}
}

// unpossessPetTail is the remove tail of AuraEffect::HandleModPossessPet
// (SpellAuraEffects.cpp:2888-2922) for creature targets, after
// RemoveCharmedBy (uncharmCreature above, whose possess arm already
// restores the charmer's self-control): an out-of-range pet is removed
// (PET_SAVE_NOT_IN_SLOT) and an in-range pet gets PetSpellInitialize plus
// MoveFollow when it has no victim and is not stay-commanded. The bar
// twin is sendPetSpells (PetSpellInitialize); the follow twin sets
// PetCommandFollow, which the pet tick's follow branch drives. The C++
// remove arm does not re-check own-pet (its ownership check is commented
// out), but Go's dismiss is session-bound, so the dismiss/bar arms run
// only while the charmer still owns this pet; a non-owned record still
// uncharms. The stay-command gate reads the pet's preserved
// CharmInfo command state (guardians keep it past uncharm).
// Cross-map pets take the dismiss arm (IsWithinDistInMap is false across
// maps); unsummonPet is player-map-keyed, so a leftover motion in the
// pet's own map is swept.
func (s *Server) unpossessPetTail(key creatureAuraKey, charmerGUID uint64) {
	if s == nil || key.GUID == 0 {
		return
	}
	s.uncharmCreature(key, charmerGUID)
	if charmerGUID == 0 {
		return
	}
	charmer := s.findSessionByGUID(charmerGUID)
	if charmer == nil || charmer.player == nil {
		return
	}
	if charmer.player.Map == key.Map && charmer.player.InstanceID == key.InstanceID {
		charmer.sendClientControl(key.GUID, false)
	}
	if charmer.player.PetGUID != key.GUID {
		return
	}
	motion := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID)
	if !motionIsPet(motion) {
		return
	}
	// WorldObject::IsWithinDistInMap (Object.cpp): same map and within
	// the map's visibility range (Map::InitVisibilityDistance by map
	// type, Map.cpp:308-313).
	inRange := charmer.player.Map == key.Map && charmer.player.InstanceID == key.InstanceID &&
		distance3D(motion.X, motion.Y, motion.Z, charmer.player.X, charmer.player.Y, charmer.player.Z) <= s.visibilityRangeForMap(key.Map)
	if !inRange {
		charmer.removePet(context.Background(), petSaveNotInSlot, true)
		if m := s.findCreatureMotion(key.Map, key.InstanceID, key.GUID); m != nil {
			s.motionMu.Lock()
			delete(s.motionMapLocked(key.Map, key.InstanceID), key.GUID)
			s.motionMu.Unlock()
			// Eluna WORLD_EVENT_ON_DELETE_CREATURE (31): unsummonPet
			// above is the Player::RemovePet twin (Player.cpp:20912
			// ends at AddObjectToRemoveList); this delete is the
			// motion's actual removal, and unsummonPet itself deletes
			// nothing, so this fire cannot double with it.
			s.fireServerDeleteCreature(context.Background(), m)
		}
		return
	}
	entry, react, petID := motion.Entry, motion.PetReact, motion.PetID
	// HandleModPossessPet remove arm (SpellAuraEffects.cpp:2924-2926):
	// MoveFollow only with no victim and no stay command; the command
	// state itself is not rewritten.
	s.motionMu.Lock()
	if m := s.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID); m != nil &&
		m.TargetGUID == 0 && m.PetCommand != PetCommandStay {
		m.PetCommand = PetCommandFollow
	}
	s.motionMu.Unlock()
	charmer.sendPetSpells(context.Background(), petID, entry, react)
}

// charmerResolvesInInstance mirrors ObjectAccessor::GetUnit for the OnCharmed
// engage leg (CreatureAI.cpp:59): the charmer must be a live unit in the
// creature's map/instance, player or creature. Call without the motion lock
// held — findSessionByGUID takes sessionsMu.
func (s *Server) charmerResolvesInInstance(mapID, instanceID uint32, guid uint64) bool {
	if s == nil || guid == 0 {
		return false
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil &&
		sess.player.Map == mapID && sess.player.InstanceID == instanceID {
		return true
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	return s.findCreatureMotionLocked(mapID, instanceID, guid) != nil
}

// triggerCreatureEvade resets a creature's combat state, clears threat & auras,
// restores health to max, and routes it back to its spawn position with Evading = true.
// Reference: TrinityCore Creature::EnterEvadeMode (Creature.cpp).
//
// CreatureAI::_EnterEvadeMode (CreatureAI.cpp:294-316) leg audit, in C++ relative
// order: RemoveAurasOnEvade (Unit.cpp:4343) is bridged via
// clearCreatureAurasExceptTypes, which keeps SPELL_AURA_CONTROL_VEHICLE /
// CLONE_CASTER auras (Unit.cpp:4348-4350) and strips the rest; the
// charmed/player-owned skip rides on the strip itself (the combat tick
// never carries one, but the Lua/SmartAI/GM entry points do), and the
// owned-aura half is swept by removeOwnedAurasByPredicate at the same
// point. CombatStop(true) is bridged (threat own-table and
// victim halves, c3701e6/dc4885d; attack stop). LoadCreaturesAddon's auras leg is
// bridged at evade start (reapplyCreatureAddonAuras, CreatureAI.cpp:308); Go models
// only creature_addon/creature_template_addon's path_id (loadCreaturePathID) plus the
// addon auras — the value legs (mount/bytes/emote) are not re-applied at evade start.
// SetLootRecipient(nullptr) is
// bridged via the tap reset below (TapPlayerGUID/TapGroupID=0, TAPPED flag
// clear); ResetPlayerDamageReq is bridged (PlayerDamageReq=MaxHealth/2);
// SetLastDamagedTime(0) is bridged (LastDamaged zeroed, CreatureAI.cpp:311).
// SetCannotReachTarget(false)
// is bridged in triggerCreatureEvade below (the flag clear after the
// veto check, CreatureAI.cpp:312).
// DoNotReacquireSpellFocusTarget is bridged in triggerCreatureEvade below
// (CreatureAI.cpp:313) — creature casts do acquire a spell focus (the twin
// + inline prepare arms), so the evade cancels the delayed re-target outright.
// SetTarget(Empty) is bridged (clearCreatureVisualTarget clears the
// UNIT_FIELD_TARGET script slot; the threat-victim half is TargetGUID=0).
// GetSpellHistory()->ResetAllCooldowns()
// is bridged in triggerCreatureEvade below — the SpellCooldown* maps now live on
// world creature motions via recordCreatureSpellCooldown; pet motions never route
// here (pet_cooldowns.go, pets.go:2022, pet_save.go). EngagementOver()->AtDisengage()
// has no AI-disengage model; the Go analog is InCombat=false plus the Eluna
// On_Reset/On_LeaveCombat hooks already fired above, in Eluna::EnterEvadeMode
// (CreatureHooks.cpp:202) order. Health is restored at evade start where C++
// restores it on home arrival (HomeMovementGenerator::DoFinalize::SetSpawnHealth);
// that delta is documented with the JustReachedHome note below.
//
// Call-site EvadeReason audit (CreatureAI.h:93-98): CreatureAI::_EnterEvadeMode
// takes EvadeReason /*why*/ (CreatureAI.cpp:294) — the reason never branches the
// evade body, so coverage is a call-site-reachability question. NO_PATH is closed
// (f18f6c7, no bridge). NO_HOSTILES ("the creature's threat list is empty"): the
// Go analog is the combat-tick site at creaturemotion.go:847 — target
// invalid/gone with an empty threat table routes here. Sub-site deltas:
// CreatureAI.cpp:261 (UpdateVictim, REACT_PASSIVE && !InCombat) has a lighter Go
// analog at creaturemotion.go:805-812 (inline ClearThreat + InCombat=false, no
// home-walk, no health restore, no Eluna hooks); CreatureAI.cpp:67 (OnCharmed —
// engage the last charmer, evade if still not in combat) is bridged in
// uncharmCreature (resolvable charmers engaged; the restore evades home
// when it does not engage); PassiveAI.cpp:51 (engaged && !InCombat) is
// vacuous as a separate site — in Go engagement is InCombat. BOUNDARY ("the creature h
// evade boundary"): Creature::Update (Creature.cpp:830-838) calls
// AI()->CheckInRoom() every 2.5s while engaged → EnterEvadeMode at
// CreatureAI.cpp:425. The engine model lives in area_boundary.go
// (AreaBoundary shapes + instance LoadBossBoundaries rows applied on
// engage, 2.5s engaged tick in stepCreatureMotion); only the Magtheridon
// row is ported so far, the other instances' rows are still unported.
// The visibility-range leash at creaturemotion.go:1895 is the open-world
// analog only (dungeons skip it per CanCreatureAttack :2585).
// SEQUENCE_BREAK ("boss prerequisites not defeated"):
// BossAI::_JustEngagedWith (ScriptedCreature.cpp:530-535, CheckRequiredBosses
// fail) plus the hadronox / blood_prince_council / lady_deathwhisper /
// sindragosa / valithria_dreamwalker boss scripts — no bridge: Go has no
// CheckRequiredBosses / instance boss-state model, consistent with the per-boss
// "BossAI bookkeeping has no bridges" notes. OTHER: this function is the single
// funnel for all unreasoned calls — covered; the CritterAI flee-done site
// (PassiveAI.cpp:85) fires through the step tick's FleeingUntil expiry
// arm, which walks a critter home with Evading set.
// triggerCritterFlee bridges CritterAI::JustEngagedWith (PassiveAI.cpp:76-79):
// a critter (creature_template.type 8, non-guardian) attacked by a player
// flees — SetControlled(true, UNIT_STATE_FLEEING) -> SetFeared(true) ->
// MoveFleeing(caster, CONFIG_CREATURE_FAMILY_FLEE_DELAY = 7000ms, Unit.cpp:11712).
// The launch is one FleeingMovementGenerator leg (fleePoint's quiet-band
// pick, FleeingMovementGenerator.cpp:191-228) and the step tick re-paths
// it on FleeNextAt until FleeingUntil expires, then evades home
// (CritterAI::OnMovementGeneratorFinalized, PassiveAI.cpp:81-86). The
// Spell-damage engages (Go never engages creatures on damage) are a
// documented delta. Re-attacks while fleeing are
// no-ops, matching the HasUnitState(FLEEING) return in JustEngagedWith.
func (s *Server) triggerCritterFlee(ctx context.Context, target combatTarget, attackerX, attackerY float32, attackerGUID uint64) {
	if s == nil || target.GUID == 0 {
		return
	}
	now := time.Now()
	s.motionMu.Lock()
	motion := s.findCreatureMotionLocked(target.Map, target.InstanceID, target.GUID)
	// The untimed Fleeing latch counts too (CritterAI::JustEngagedWith
	// returns on HasUnitState(FLEEING), PassiveAI.cpp:76-79): stamping
	// the timed leg over a live untimed fear would convert the fear
	// generator into the 7s timed one and drop the latch at expiry.
	if motion == nil || motion.CreatureType != 8 || motion.OwnerGUID != 0 || motion.Health == 0 || motion.Fleeing || now.Before(motion.FleeingUntil) {
		s.motionMu.Unlock()
		return
	}
	motion.FleeingUntil = now.Add(7 * time.Second)
	motion.FleeTargetGUID = attackerGUID
	s.motionMu.Unlock()
	// TimedFleeingMovementGenerator inherits the Fleeing DoInitialize
	// UNIT_FLAG_FLEEING SetFlag (FleeingMovementGenerator.cpp:57); the
	// step tick's expiry arm removes it (Finalize, :259).
	s.updateCreatureUnitFlag(motion, unitFlagFleeing, true)
	s.launchCreatureFleeLeg(motion, attackerX, attackerY, true, now)
}

// fleePoint implements FleeingMovementGenerator::GetPoint
// (FleeingMovementGenerator.cpp:191-228): the flee destination picked
// from the owner's distance to the flee target. Inside the quiet band
// (28-43yd) the creature wanders a random bearing; closer than 28yd it
// runs away from the target, farther than 43yd it angles back toward
// the band. A gone target (targetKnown false, or within 0.2yd) takes a
// random bearing at the close-band distance. Returns the raw
// (distance, angle) pair GetPoint hands MovePositionToFirstCollision
// (FleeingMovementGenerator.cpp:219); the caller routes it through
// movePositionToFirstCollision, which adds the owner's orientation
// (Object.cpp:3388) — the C++ double-rotation of the absolute
// casterAngle is preserved. The 30.0 path-length leg runs in
// launchCreatureFleeLeg.
func fleePoint(ownerX, ownerY, ownerZ, targetX, targetY, targetZ float32, ownerReach, targetReach float64, targetKnown bool) (float32, float32) {
	const minQuietDistance = 28.0
	const maxQuietDistance = 43.0
	casterDistance := 0.0
	casterAngle := rand.Float64() * 2 * math.Pi
	if targetKnown {
		// FleeingMovementGenerator.cpp:190: fleeTarget->GetDistance(owner)
		// is 3D with both reaches subtracted, clamped (Object.cpp:1169).
		casterDistance = adjustedDistance3D(distance3D(ownerX, ownerY, ownerZ, targetX, targetY, targetZ), ownerReach, targetReach)
		if casterDistance > 0.2 {
			casterAngle = math.Atan2(float64(ownerY-targetY), float64(ownerX-targetX))
		}
	}
	var distance, angle float64
	switch {
	case casterDistance < minQuietDistance:
		distance = (0.4 + rand.Float64()*0.9) * (minQuietDistance - casterDistance)
		angle = casterAngle + (rand.Float64()-0.5)*math.Pi/4
	case casterDistance > maxQuietDistance:
		distance = (0.4 + rand.Float64()*0.6) * (maxQuietDistance - minQuietDistance)
		angle = -casterAngle + (rand.Float64()-0.5)*math.Pi/2
	default:
		distance = (0.6 + rand.Float64()*0.6) * (maxQuietDistance - minQuietDistance)
		angle = rand.Float64() * 2 * math.Pi
	}
	return float32(distance), float32(angle)
}

// launchCreatureFleeLeg launches one FleeingMovementGenerator leg
// (FleeingMovementGenerator::SetTargetLocation, FleeingMovementGenerator
// .cpp:150-189): the GetPoint destination is checked for LOS (fail:
// 200ms retry, :168-172), then CalculatePath runs with the 30.0
// limit (fail: 100ms retry, :174-184) and the run spline walks the
// poly path; the timer resets to traveltime + urand(800, 1500)
// (:185-186). A NOT_MOVE /
// casting-prevented owner launches nothing and stamps now, so the tick
// retries on its next step (SetTargetLocation's early return, :155-162,
// leaves the timer passed). A sub-0.001 speed fails MoveSplineInit
// validation with no spline and no packet (MoveSpline.cpp:210), so the
// timer resets to urand(800, 1500) on a 0 traveltime (:185-186).
func (s *Server) launchCreatureFleeLeg(motion *creatureMotion, targetX, targetY float32, targetKnown bool, now time.Time) bool {
	if s == nil || motion == nil {
		return false
	}
	// MotionMaster::MoveFleeing (MotionMaster.cpp:618-633) Adds a
	// FleeingMovementGenerator, and Add replaces the active generator —
	// a live spline-chain run is finalized with it, whether or not this
	// leg's path succeeds. Nil the chain here, at the flee-leg entry
	// every caller funnels through (startCreatureFlee, the critter
	// flee, the mid-flight re-path), so a stale chain cannot fire a
	// link mid-flee-flight from the step tick's advanceSplineChain arm
	// — the launchCreatureScriptSplineSpeed non-chain clear twin
	// (:6139-6140).
	s.motionMu.Lock()
	motion.SplineChain = nil
	s.motionMu.Unlock()
	// NOT_MOVE aura leg (Unit.h:256 root|stun) — auraMu, never taken
	// under motionMu.
	if s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion)) {
		s.motionMu.Lock()
		motion.FleeNextAt = now
		s.motionMu.Unlock()
		return false
	}
	s.motionMu.Lock()
	if motion.Health == 0 || motion.ScriptRooted || motion.ScriptStunned || creatureMovementPreventedByCasting(motion, now) {
		motion.FleeNextAt = now
		s.motionMu.Unlock()
		return false
	}
	// MoveSplineInit::Launch (MoveSplineInit.cpp:60-68): a re-path
	// mid-flight starts from the running spline's ComputePosition,
	// not the snapped destination — the timer arm lands first
	// (Moving false), so the interpolated point is identical there.
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	mapID, instanceID := motion.Map, motion.InstanceID
	orientation := motion.Orientation
	ownerReach := float64(motion.CombatReach)
	fleeTargetGUID := motion.FleeTargetGUID
	s.motionMu.Unlock()
	targetZ, targetReach := fromZ, 0.0
	if targetKnown && fleeTargetGUID != 0 {
		if sess := s.findSessionByGUID(fleeTargetGUID); sess != nil && sess.player != nil && sess.player.Map == mapID && sess.player.InstanceID == instanceID {
			targetX, targetY, targetZ, targetReach = sess.player.X, sess.player.Y, sess.player.Z, float64(sess.player.CombatReach)
		} else if tm := s.findCreatureMotion(mapID, instanceID, fleeTargetGUID); tm != nil {
			targetX, targetY, targetZ, targetReach = tm.X, tm.Y, tm.Z, float64(tm.CombatReach)
		}
	}
	fleeDist, fleeAngle := fleePoint(fromX, fromY, fromZ, targetX, targetY, targetZ, ownerReach, targetReach, targetKnown)
	destX, destY, destZ := s.movePositionToFirstCollision(newCreaturePathSource(s, motion), fromX, fromY, fromZ, orientation, fleeDist, fleeAngle)
	// FleeingMovementGenerator.cpp:179 calls SetWalk(false), so the flee
	// leg runs even when the persistent WALKING flag is set.
	speed := creatureSplineVelocityExplicit(motion, false)
	if speed < 0.001 {
		s.motionMu.Lock()
		motion.FleeNextAt = now.Add(time.Duration(800+rand.Intn(701)) * time.Millisecond)
		s.motionMu.Unlock()
		return false
	}
	if !s.hasLineOfSight(mapID, fromX, fromY, fromZ, destX, destY, destZ) {
		s.motionMu.Lock()
		motion.FleeNextAt = now.Add(200 * time.Millisecond)
		s.motionMu.Unlock()
		return false
	}
	// FleeingMovementGenerator::SetTargetLocation
	// (FleeingMovementGenerator.cpp:174-182): the 30.0 path-length
	// limit; NOPATH, SHORTCUT, or FARFROMPOLY retries in 100ms.
	// The path runs outside motionMu: newCreaturePathSource reads
	// the motion lock-free, and the launch helper takes the lock
	// for the stamp itself.
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	path.SetPathLengthLimit(30.0)
	ok := path.CalculatePath(destX, destY, destZ, false)
	points := path.PathPoints()
	if !ok || path.PathType()&pathfindNopath != 0 || path.PathType()&pathfindShortcut != 0 || path.PathType()&pathfindFarFromPoly != 0 || len(points) == 0 {
		s.motionMu.Lock()
		motion.FleeNextAt = now.Add(100 * time.Millisecond)
		s.motionMu.Unlock()
		return false
	}
	if !s.launchCreaturePolySpline(motion, points, false, movementGeneratorFleeing, 0, false, speed, now, 0) {
		s.motionMu.Lock()
		motion.FleeNextAt = now.Add(time.Duration(800+rand.Intn(701)) * time.Millisecond)
		s.motionMu.Unlock()
		return false
	}
	s.motionMu.Lock()
	motion.FleeNextAt = motion.MoveEnds.Add(time.Duration(800+rand.Intn(701)) * time.Millisecond)
	s.motionMu.Unlock()
	return true
}

// repathCreatureFleeIfDue runs FleeingMovementGenerator::DoUpdate's
// re-path arm (:72-102): a pending speed update re-paths while the flee
// spline is still in flight (:88 first disjunct), and once the spline
// has landed (Moving cleared by the landing gate) and the timer passed,
// SetTargetLocation picks a fresh GetPoint leg (:88 second disjunct).
// The flee target re-resolves live from FleeTargetGUID each time; a
// gone target takes GetPoint's random arm.
func (s *Server) repathCreatureFleeIfDue(motion *creatureMotion, now time.Time) {
	if s == nil || motion == nil {
		return
	}
	// NOT_MOVE aura leg (Unit.h:256 root|stun) — auraMu, never taken
	// under motionMu (the launchCreatureFleeLeg precedent).
	notMoveAura := s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion))
	s.motionMu.Lock()
	if motion.Health == 0 {
		s.motionMu.Unlock()
		return
	}
	// FleeingMovementGenerator::DoUpdate (FleeingMovementGenerator.cpp:76-85):
	// the NOT_MOVE / casting-prevented guard runs before either arm — a
	// refused launch keeps the flag (and the frozen timer), so the guard
	// returns without consuming it (the repathCreatureSpeedPendingIfDue
	// sibling-guard twin, :5720).
	if notMoveAura || motion.ScriptRooted || motion.ScriptStunned || creatureMovementPreventedByCasting(motion, now) {
		s.motionMu.Unlock()
		return
	}
	// FleeingMovementGenerator::DoUpdate (FleeingMovementGenerator.cpp:88):
	// a pending speed update re-paths immediately while the flee spline is
	// still in flight — the timer arm below only fires once the spline has
	// landed. The flag clears on consume (RemoveFlag(TRANSITORY) covers
	// SPEED_UPDATE_PENDING, MovementGenerator.h:43).
	speedRepath := motion.FleeSpeedUpdatePending && motion.Moving
	if speedRepath {
		motion.FleeSpeedUpdatePending = false
	}
	if !speedRepath && (motion.Moving || now.Before(motion.FleeNextAt)) {
		s.motionMu.Unlock()
		return
	}
	// Either arm clears TRANSITORY (MovementGenerator.h:43): the speed arm
	// cleared it on consume above; the timer arm clears it here, before the
	// target resolve, so a flag armed just before landing cannot fire a
	// spurious mid-flight re-path on the next leg.
	motion.FleeSpeedUpdatePending = false
	targetGUID := motion.FleeTargetGUID
	mapID, instanceID := motion.Map, motion.InstanceID
	s.motionMu.Unlock()
	var targetX, targetY float32
	targetKnown := false
	if targetGUID != 0 {
		targetX, targetY, _, targetKnown = s.unitPositionByGUID(mapID, instanceID, targetGUID)
	}
	s.launchCreatureFleeLeg(motion, targetX, targetY, targetKnown, now)
}

// launchCreatureRandomLeg runs one RandomMovementGenerator<Creature>::SetRandomLocation
// pick (RandomMovementGenerator.cpp:111-186), shared by the section-3 wander launch and
// the mid-flight SPEED_UPDATE_PENDING re-path (repathCreatureSpeedPendingIfDue). It
// reports whether a leg launched: SetRandomLocation clears TRANSITORY only on a
// successful launch (:152), so a failed pick keeps the caller's pending flag and retries
// on the next tick; the WanderSteps accounting runs on both arms (a failed launch still
// consumes the step, splineDuration 0).
func (s *Server) launchCreatureRandomLeg(ctx context.Context, motion *creatureMotion, now time.Time) bool {
	if s == nil || motion == nil {
		return false
	}
	var destX, destY, destZ float32
	var wait time.Duration
	// RandomMovementGenerator<Creature>::SetRandomLocation
	// (RandomMovementGenerator.cpp:111-186): frand(0,
	// _wanderDistance) around the DoInitialize reference point,
	// shortened by MovePositionToFirstCollision (:127, the
	// movePositionToFirstCollision twin). The LOS re-check retries in 200ms (:130-135) and
	// the PathGenerator leg (30.0 path-length limit) retries in
	// 100ms on NOPATH or SHORTCUT (:143-149) — FARFROMPOLY is
	// deliberately not checked (:144,147: creatures in water
	// are most likely far from poly). The walk/run legs of
	// CreatureMovementData::Random (CanRun/AlwaysRun,
	// CreatureData.h:103-108) ride randomWalk below (the
	// movement row loads via loadCreatureStats). The
	// UNIT_STATE_NOT_MOVE/casting interruption guards of
	// SetRandomLocation (:117-123) are the caller's: the section-3
	// launch gate, and the repathCreatureSpeedPendingIfDue blocked
	// check for a mid-flight re-path (the LOST_CONTROL leg has no
	// Go fear/confuse model).
	angle := rand.Float64() * 2 * math.Pi
	dist := rand.Float64() * motion.Wander
	destX, destY, destZ = s.movePositionToFirstCollision(newCreaturePathSource(s, motion), motion.WanderRefX, motion.WanderRefY, motion.WanderRefZ, motion.Orientation, float32(dist), float32(angle))
	// RandomMovementGenerator::SetRandomLocation
	// (RandomMovementGenerator.cpp:156-167): the walk/run leg reads the
	// template Random type — AlwaysRun runs, CanRun follows the owner's
	// walk flag, Walk always walks.
	walk := randomWalk(motion)
	speed := creatureSplineVelocityExplicit(motion, walk)
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	if !s.hasLineOfSight(motion.Map, fromX, fromY, fromZ, destX, destY, destZ) {
		motion.WaitUntil = now.Add(200 * time.Millisecond)
		return false
	}
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	path.SetPathLengthLimit(30.0)
	ok := path.CalculatePath(destX, destY, destZ, false)
	points := path.PathPoints()
	if !ok || path.PathType()&pathfindNopath != 0 || path.PathType()&pathfindShortcut != 0 || len(points) == 0 {
		motion.WaitUntil = now.Add(100 * time.Millisecond)
		return false
	}
	end := points[len(points)-1]
	heading := float32(math.Atan2(float64(end.Y-fromY), float64(end.X-fromX)))
	// SetRandomLocation (:175-183): each launched spline consumes
	// one step; once the steps run out the creature rests
	// urand(4,10)s (rounded, retail) and the step counter resets
	// to urand(2,10). A failed launch still consumes the step
	// (splineDuration 0), so the accounting runs on both arms.
	motion.WanderSteps--
	if motion.WanderSteps <= 0 {
		wait = time.Duration(4+rand.Intn(7)) * time.Second
		motion.WanderSteps = 2 + rand.Intn(9)
	}
	if !s.launchCreaturePolySpline(motion, points, walk, movementGeneratorRandom, 0, false, speed, now, 0) {
		motion.WaitUntil = now.Add(wait)
		// SetRandomLocation signals after Launch even when spline
		// validation fails (RandomMovementGenerator.cpp:175-186).
		s.formationLeaderStartedMoving(ctx, motion, now)
		return false
	}
	motion.MoveHeading = heading
	motion.WaitUntil = motion.MoveEnds.Add(wait)
	// Creature::SignalFormationMovement (Creature.cpp:362-369) via
	// CreatureGroup::LeaderStartedMoving (CreatureGroups.cpp:280-295).
	s.formationLeaderStartedMoving(ctx, motion, now)
	return true
}

// repathCreatureSpeedPendingIfDue runs the SPEED_UPDATE_PENDING mid-flight
// re-path arms of the confused, random, waypoint, and point generators
// (ConfusedMovementGenerator.cpp:86-87, RandomMovementGenerator.cpp:215-216,
// WaypointMovementGenerator.cpp:177-178, PointMovementGenerator.cpp:112-114),
// called from the step tick's mid-flight gate while the spline is still in
// flight — the flee twin (repathCreatureFleeIfDue) cannot serve here: it runs
// after the landing gate, where Moving is already false. Confused and random
// pick a fresh destination (launchCreatureConfusedSpline /
// launchCreatureRandomLeg, the SetRandomLocation twin); waypoint and point
// relaunch their current node/dest. The relaunch half of the last two is the
// MoveEnds rescale refreshCreatureRunSpeedMotion already applied — Go's
// atomic splines snap to the destination at launch, so re-running the launch
// from the teleported position would synthesize an immediate arrival (the
// <0.5 degenerate arm); the flag is consumed and the formation signal
// re-issued instead (WaypointMovementGenerator::StartMove and
// PointMovementGenerator::DoUpdate both SignalFormationMovement on relaunch).
// A leg owned by another generator is left alone: flee (its own flag),
// evade-home (Evading, ScriptMoveType 0), and any script spline
// (ScriptMoveType stamps its owner; a waypoint leg stamps none, a random leg
// stamps RANDOM, a confused hop stamps CONFUSED). A NOT_MOVE /
// casting-prevented owner launches nothing and keeps the flag: C++ stops the
// spline and retries on the next update, and the landing gate consumes any
// flag the tick did not — the rescaled leg runs out instead (Go cannot stop
// a spline mid-flight) and the next launch picks fresh at the new speed.
func (s *Server) repathCreatureSpeedPendingIfDue(ctx context.Context, motion *creatureMotion, now time.Time) {
	if s == nil || motion == nil {
		return
	}
	if !motion.ConfusedSpeedUpdatePending && !motion.RandomSpeedUpdatePending && !motion.WaypointSpeedUpdatePending && !motion.PointSpeedUpdatePending {
		return
	}
	if motion.Fleeing || (!motion.FleeingUntil.IsZero() && now.Before(motion.FleeingUntil)) || motion.Evading {
		return
	}
	// The section-3 launch gate's NOT_MOVE/casting predicate
	// (RandomMovementGenerator.cpp:204-210, ConfusedMovementGenerator.cpp:74-80):
	// a rooted, stunned, or casting-prevented owner launches no fresh leg.
	if motion.ScriptRooted || motion.ScriptStunned || s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion)) || creatureMovementPreventedByCasting(motion, now) {
		return
	}
	// ConfusedMovementGenerator::DoUpdate (ConfusedMovementGenerator.cpp:86-87):
	// the pending flag re-paths while the hop is still in flight; the arm clears
	// TRANSITORY before the pick, so a failed pick (LOS/path) still consumes it —
	// the launch stamps the retry WaitUntil and the hop re-arms on landing.
	if motion.ConfusedSpeedUpdatePending && motion.Confused && motion.ScriptMoveType == movementGeneratorConfused {
		motion.ConfusedSpeedUpdatePending = false
		s.launchCreatureConfusedSpline(motion, now)
	}
	// RandomMovementGenerator::DoUpdate (RandomMovementGenerator.cpp:215-216):
	// the pending flag re-paths while the wander leg is still in flight; a
	// MoveRandom one-off on a wanderer rides the same arm (MotionMaster::MoveRandom
	// installs a RandomMovementGenerator, MotionMaster.cpp:575-582) with its pick
	// centered on WanderRef, the spawn reference, rather than the install position
	// (the one-off's documented simplification).
	if motion.RandomSpeedUpdatePending && motion.MoveType == 1 && motion.ScriptMoveType == movementGeneratorRandom {
		if s.launchCreatureRandomLeg(ctx, motion, now) {
			motion.RandomSpeedUpdatePending = false
		}
	}
	// WaypointMovementGenerator::DoUpdate (WaypointMovementGenerator.cpp:177-178):
	// the pending flag relaunches the current node while the leg is still in flight —
	// StartMove(owner, true) skips ComputeNextNode (INFORM_ENABLED is clear
	// mid-flight), so the node index never advances here. The spline half is the
	// refresh rescale (see above); the formation signal re-issues.
	if motion.WaypointSpeedUpdatePending && motion.MoveType == 2 && motion.ScriptMoveType == 0 {
		// The relaunch goes through StartMove(owner, true)
		// (WaypointMovementGenerator.cpp:177-178), which re-checks
		// the formation gate (:273): a member engaged or returning
		// home blocks the relaunch and its signal; the pending
		// flag stays for the next tick's retry.
		if s.canFormationLeaderStartMoving(ctx, motion) {
			motion.WaypointSpeedUpdatePending = false
			s.formationLeaderStartedMoving(ctx, motion, now)
		}
	}
	// PointMovementGenerator::DoUpdate (PointMovementGenerator.cpp:112-114): the
	// pending flag re-launches the stored destination while the spline is still in
	// flight. The spline half is the refresh rescale (see above); the formation
	// signal re-issues.
	if motion.PointSpeedUpdatePending && motion.ScriptMoveType == movementGeneratorPoint {
		motion.PointSpeedUpdatePending = false
		s.formationLeaderStartedMoving(ctx, motion, now)
	}
}

// updateCreatureUnitFlag is the SetFlag/RemoveFlag(UNIT_FIELD_FLAGS, ...)
// leg the flee/confused generators run in DoInitialize/DoFinalize
// (FleeingMovementGenerator.cpp:57/:129/:259, ConfusedMovementGenerator
// .cpp:52/:159): the bit rides motion.UnitFlags with the UnitFlagsKnown
// latch (the setStunnedCreature precedent, so the sweep re-affirm cannot
// wipe it) and broadcasts only on an actual change, like C++ SetFlag
// marking the update field. The latch itself only sets on an actual
// change: motion.UnitFlags is not template-seeded while
// UnitFlagsKnown is false, so a no-change clear latching Known would
// zero the template flags on the next sweep re-affirm. Takes
// motionMu itself; callers must not hold it.
func (s *Server) updateCreatureUnitFlag(motion *creatureMotion, flag uint32, set bool) {
	if s == nil || motion == nil || flag == 0 {
		return
	}
	s.motionMu.Lock()
	before := motion.UnitFlags
	if set {
		motion.UnitFlags |= flag
	} else {
		motion.UnitFlags &^= flag
	}
	if motion.UnitFlags != before {
		motion.UnitFlagsKnown = true
	}
	flags := motion.UnitFlags
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	if flags != before {
		s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
			map[int]uint32{unitFieldFlags: flags})
	}
}

// startCreatureFlee is the MotionMaster::MoveFleeing (MotionMaster.cpp:618-633)
// engine leg for creatures: the caller already resolved the flee target's
// position (a nil enemy returns early in C++, so bindings resolve first and
// no-op on failure). A duration of 0 arms the untimed
// FleeingMovementGenerator leg (MotionMaster.cpp:628-629); a positive
// duration arms the TimedFleeingMovementGenerator leg (:626-627). The
// launch is one fleePoint leg and the step tick re-paths it on
// FleeNextAt while the flee runs. Dead creatures never flee: C++
// generators never run on a corpse (DoInitialize returns before the
// UNIT_FLAG_FLEEING SetFlag, FleeingMovementGenerator.cpp:53-57); a live
// install sets the flag here, and every finalize twin (fear clear,
// timed expiry, clearCreatureFleeState, death/respawn) removes it.
func (s *Server) startCreatureFlee(motion *creatureMotion, casterX, casterY float32, targetGUID uint64, durationMs uint32) {
	if s == nil || motion == nil {
		return
	}
	now := time.Now()
	s.motionMu.Lock()
	if motion.Health == 0 {
		s.motionMu.Unlock()
		return
	}
	if durationMs == 0 {
		motion.Fleeing = true
		motion.FleeingUntil = time.Time{}
	} else {
		motion.Fleeing = false
		motion.FleeingUntil = now.Add(time.Duration(durationMs) * time.Millisecond)
	}
	motion.FleeTargetGUID = targetGUID
	motion.FleeSpeedUpdatePending = false
	s.motionMu.Unlock()
	s.updateCreatureUnitFlag(motion, unitFlagFleeing, true)
	s.launchCreatureFleeLeg(motion, casterX, casterY, true, now)
}

// creatureFearAuraCaster returns the caster of a live SPELL_AURA_MOD_FEAR
// effect on the motion, if one exists (Unit::SetFeared, Unit.cpp:11707-
// 11709, reads fearAuras.front()->GetCasterGUID()). Effect-aware like
// creatureHasAuraType: m_modAuras holds every applied effect, so a fear
// effect that is not the aura's primary AuraType still counts (the
// EffectMask-gated DBC scan, stored AuraType fallback without a DBC
// row). C++ front() is apply order; Go's activeCreatureAuras is a map,
// so with several fear casters the pick is an arbitrary one of them —
// the front-of-list approximation. A presence-only (Lua-added) fear
// aura carries no caster record: it reports (0, true) so the caller
// keeps the untimed duration leg and falls back to the attacker, where
// C++ resolves the real caster.
func (s *Server) creatureFearAuraCaster(motion *creatureMotion) (uint64, bool) {
	if s == nil || motion == nil {
		return 0, false
	}
	key := creatureAuraKeyForMotion(motion)
	s.auraMu.Lock()
	defer s.auraMu.Unlock()
	for _, aura := range s.activeCreatureAuras[key] {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.Data != nil {
			if spell, found, err := s.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if effect.Aura == spellAuraModFear {
						return aura.CasterGUID, true
					}
				}
				continue
			}
		}
		if aura.AuraType == spellAuraModFear {
			return aura.CasterGUID, true
		}
	}
	if s.Data != nil && s.creatureAuras != nil {
		for spellID := range s.creatureAuras[key] {
			if spell, found, err := s.Data.Spell(spellID); err == nil && found {
				for _, effect := range spell.Effects {
					if effect.Aura == spellAuraModFear {
						return 0, true
					}
				}
			}
		}
	}
	return 0, false
}

// unitPositionByGUID resolves a creature motion or a live player session to
// its X/Y/Z, accepting either GUID shape a motion target can carry (creature
// world GUIDs, session playerGUIDs, loaded player GUIDs).
func (s *Server) unitPositionByGUID(mapID, instanceID uint32, guid uint64) (float32, float32, float32, bool) {
	if s == nil || guid == 0 {
		return 0, 0, 0, false
	}
	if motion := s.findCreatureMotion(mapID, instanceID, guid); motion != nil {
		s.motionMu.Lock()
		x, y, z := motion.X, motion.Y, motion.Z
		s.motionMu.Unlock()
		return x, y, z, true
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for sess := range s.sessions {
		if sess == nil || !sess.worldReady.Load() || sess.player == nil {
			continue
		}
		if sess.playerGUID == guid || sess.player.GUID == guid {
			return sess.player.X, sess.player.Y, sess.player.Z, true
		}
	}
	return 0, 0, 0, false
}

// setCreatureFeared is the Unit::SetFeared body (Unit.cpp:11700-11732)
// for creatures, reached through the Unit::SetControlled dispatch
// (unit_control.go), whose gates (already-set state, stun/confuse skip,
// CastStop, melee-attack stop) stay there. Apply clears the visual
// target unconditionally first (SetTarget(Empty), :11704 — no alive or
// already-fleeing gate in the body; the dispatch early-returns are what
// spare those cases in C++), then MoveFleeing runs from the fear
// effect's caster (untimed) or, when that caster does not resolve, from
// getAttackerForHelper — still untimed while a fear aura is present
// (:11710-11712: only an empty fear list takes the
// CONFIG_CREATURE_FAMILY_FLEE_DELAY 7000ms timed leg). No resolvable
// enemy means MoveFleeing returns early (MotionMaster.cpp:620-621), so
// only the target clear stands. A dead creature installs nothing: the
// generator DoInitialize returns before the flag/leg
// (FleeingMovementGenerator.cpp:53-57), but the target clear already
// ran, as in C++. Clear is alive-gated as a whole (:11716): Remove
// (FLEEING_MOTION_TYPE) drops only the untimed generator — a script
// timed flee (FleeingUntil) is a different motion type and survives,
// flag included, until its expiry finalize — then the victim target
// restores and an out-of-combat creature MoveTargetedHomes (:11718-
// 11722). The dead clear still drops the latches and UNIT_FLAG_FLEEING:
// C++ SetFeared(false) no-ops on a corpse, but the death
// MotionMaster::Clear finalizes the generator, whose DoFinalize removes
// the flag (FleeingMovementGenerator.cpp:129) — the latch/flag drop is
// that finalize twin, without the target/home legs. A fear aura present
// makes the clear a no-op (SetControlled's HasAuraType early return,
// duplicated here) since the aura owns the generator.
func (s *Server) setCreatureFeared(motion *creatureMotion, apply bool) {
	s.setCreatureFearedMode(motion, apply, false)
}

// setCreatureFearedForce is the ApplyControlStatesIfNeeded re-apply leg
// (Unit.cpp:11578-11579): SetFeared(true) unconditional, bypassing the
// already-fleeing gate (a running timed/untimed leg is replaced by the
// re-resolved MoveFleeing install) with no extra cast interrupt —
// ApplyControlStatesIfNeeded runs no CastStop. The target still clears
// before caster resolution, and a dead creature still installs nothing
// (generator DoInitialize).
func (s *Server) setCreatureFearedForce(motion *creatureMotion) {
	s.setCreatureFearedMode(motion, true, true)
}

func (s *Server) setCreatureFearedMode(motion *creatureMotion, apply, force bool) {
	if s == nil || motion == nil {
		return
	}
	if apply {
		s.clearCreatureVisualTarget(motion)
		s.motionMu.Lock()
		fleeing := motion.Fleeing || (!motion.FleeingUntil.IsZero() && time.Now().Before(motion.FleeingUntil))
		dead := motion.Health == 0
		s.motionMu.Unlock()
		if dead || (fleeing && !force) {
			return
		}
		var durationMs uint32 = 7000
		if casterGUID, hasFear := s.creatureFearAuraCaster(motion); hasFear {
			durationMs = 0
			if casterX, casterY, _, ok := s.unitPositionByGUID(motion.Map, motion.InstanceID, casterGUID); ok {
				s.startCreatureFlee(motion, casterX, casterY, casterGUID, durationMs)
				return
			}
			// Unresolvable caster (gone, cross-instance, presence-only
			// aura): fall through to getAttackerForHelper at the
			// untimed duration (Unit.cpp:11710-11712).
		}
		// Unit::SetFeared (Unit.cpp:11711): flee from
		// getAttackerForHelper() — engaged gate, victim leg and
		// ref fallback, not the raw threat victim.
		victim := s.attackerForHelper(motion.Map, motion.InstanceID, motion.GUID)
		if victim == 0 {
			return
		}
		casterX, casterY, _, ok := s.unitPositionByGUID(motion.Map, motion.InstanceID, victim)
		if !ok {
			return
		}
		s.startCreatureFlee(motion, casterX, casterY, victim, durationMs)
		return
	}
	if s.creatureHasAuraType(creatureAuraKeyForMotion(motion), spellAuraModFear) {
		return
	}
	now := time.Now()
	s.motionMu.Lock()
	alive := motion.Health > 0
	inCombat := motion.InCombat
	timedRunning := !motion.FleeingUntil.IsZero() && now.Before(motion.FleeingUntil)
	victim := uint64(0)
	if alive {
		if motion.ThreatMgr != nil {
			victim = motion.ThreatMgr.GetCurrentVictim()
		}
		if victim == 0 {
			victim = motion.TargetGUID
		}
	}
	// Remove(FLEEING_MOTION_TYPE) only: the untimed latch drops; a live
	// timed leg keeps FleeingUntil/FleeTargetGUID/FleeNextAt and the
	// flag. The dead finalize twin drops both legs.
	motion.Fleeing = false
	if !alive {
		motion.FleeingUntil = time.Time{}
		timedRunning = false
	}
	if !timedRunning {
		motion.FleeTargetGUID = 0
		motion.FleeNextAt = time.Time{}
		motion.FleeSpeedUpdatePending = false
	}
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	if !timedRunning {
		s.updateCreatureUnitFlag(motion, unitFlagFleeing, false)
	}
	if !alive {
		return
	}
	if victim != 0 {
		// SetTarget(GetCurrentVictim) is the virtual Creature::SetTarget:
		// a live spell focus diverts it (Creature.cpp:3223-3224).
		s.motionMu.Lock()
		visual := creatureSetTargetLocked(motion, victim)
		s.motionMu.Unlock()
		if visual {
			s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
				map[int]uint32{unitFieldTarget: uint32(victim), unitFieldTarget + 1: uint32(victim >> 32)})
		}
	}
	if !inCombat && !timedRunning {
		s.launchCreatureTargetedHome(motion, now)
	}
}

// launchCreatureTargetedHome is the MoveTargetedHome leg of
// Unit::SetFeared(false) (Unit.cpp:11721-11722, MotionMaster.cpp:551-
// 573) for a live out-of-combat creature: the home spline launches
// through tryLaunchCreatureHomePath with the straight-line fallback,
// Evading set so the tick's home finalize (spawn-health restore,
// JustReachedHome) runs on arrival — the critter-expiry/evade tail
// shape. Skipped, as documented deltas: a charmer/owner creature (C++
// follows the owner instead, MotionMaster.cpp:561-572; that leg is not
// ported here), a confused creature (MoveTargetedHome's Clear would
// finalize the confused generator; Go's latch has no such finalize on
// this path), an already-evading creature (its home leg is running),
// and the already-home / blocked / sub-0.001-speed cases (C++ finalizes
// the home generator immediately, firing JustReachedHome and restoring
// spawn health; that immediate finalize is not run here).
func (s *Server) launchCreatureTargetedHome(motion *creatureMotion, now time.Time) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	skip := motion.Health == 0 || motion.InCombat || motion.Evading || motion.Confused ||
		motion.OwnerGUID != 0 || motion.CharmerGUID != 0
	homeDist := float32(math.Hypot(float64(motion.HomeX-motion.X), float64(motion.HomeY-motion.Y)))
	s.motionMu.Unlock()
	if skip || homeDist <= 0.5 {
		return
	}
	speed := creatureSplineVelocityExplicit(motion, false)
	if speed < 0.001 || s.scriptMoveBlockedByState(motion, now) {
		return
	}
	if s.tryLaunchCreatureHomePath(motion, speed, now) {
		s.motionMu.Lock()
		motion.Evading = true
		motion.WaitUntil = motion.MoveEnds
		s.motionMu.Unlock()
		return
	}
	s.motionMu.Lock()
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	homeX, homeY, homeZ, homeO := motion.HomeX, motion.HomeY, motion.HomeZ, motion.HomeO
	x, y, z, duration := stampCreatureDirectSpline(motion, homeX, homeY, homeZ, speed, now)
	phase, transportGUID := motion.PhaseMask, motion.TransportGUID
	motion.Evading = true
	motion.ScriptMoveExplicitSpeed = speed
	motion.WaitUntil = motion.MoveEnds
	s.motionMu.Unlock()
	s.broadcastMonsterMoveInInstance(mapID, instanceID, guid, x, y, z, homeX, homeY, homeZ, duration, false, homeO, true, phase, transportGUID)
}

// MovementGeneratorType values (MovementDefines.h) for the script
// Move* legs and GetMovementType. Only the types Go can observe are
// listed: the engine legs derive the rest from live motion state.
const (
	movementGeneratorIdle         = 0
	movementGeneratorRandom       = 1
	movementGeneratorWaypoint     = 2
	movementGeneratorConfused     = 4
	movementGeneratorChase        = 5
	movementGeneratorHome         = 6
	movementGeneratorFlight       = 7
	movementGeneratorPoint        = 8
	movementGeneratorFleeing      = 9
	movementGeneratorDistract     = 10
	movementGeneratorAssistance   = 11
	movementGeneratorTimedFleeing = 13
	movementGeneratorFollow       = 14
	movementGeneratorRotate       = 15
	movementGeneratorEffect       = 16
	movementGeneratorSplineChain  = 17
	movementGeneratorFormation    = 18
)

// movementInformVehicleExit is EVENT_VEHICLE_EXIT (SharedDefines.h:3352),
// the MovementInform id of the Unit::_ExitVehicle fall spline
// (Unit.cpp:13249).
const movementInformVehicleExit uint32 = 1008

// scriptMoveBlockedFields is the Point/Home launch gate
// (PointMovementGenerator::DoInitialize, PointMovementGenerator.cpp:57-61:
// HasUnitState(UNIT_STATE_NOT_MOVE) || IsMovementPreventedByCasting();
// HomeMovementGenerator::SetTargetLocation, HomeMovementGenerator.cpp:54-57:
// ROOT | STUNNED | DISTRACTED): Go reads it as the script root/stun
// latches + the NOT_MOVE aura leg (root/stun auras) + the casting
// prevention (CastingUntil with the move-allowed-channel exception,
// Creature::IsMovementPreventedByCasting, Creature.cpp:3360-3376) +
// the DistractedUntil hold (UNIT_STATE_DISTRACTED is in NOT_MOVE,
// Unit.h:256). NOT_MOVE's DIED leg is deliberately not ported: the
// existing allowDead leg moves corpses on Point/Home splines (see the
// launchCreatureScriptSpline comment), and the DIED bit has no live
// setter on the launch path. The caller supplies the aura leg
// separately: creatureHasNotMoveAura takes auraMu, which must never be
// taken under motionMu (cf. launchCreatureFleeLeg), so launcher call
// sites compute it before locking and pass it in, while unlocked
// call sites use scriptMoveBlockedByState.
func scriptMoveBlockedFields(motion *creatureMotion, now time.Time, notMoveAura bool) bool {
	if motion == nil {
		return false
	}
	return notMoveAura || motion.ScriptRooted || motion.ScriptStunned || creatureMovementPreventedByCasting(motion, now) || now.Before(motion.DistractedUntil)
}

// scriptMoveBlockedByState is the unlocked-path form of
// scriptMoveBlockedFields (step tick, evade): motionMu is not held on
// those paths, so the aura leg runs inline here.
func (s *Server) scriptMoveBlockedByState(motion *creatureMotion, now time.Time) bool {
	if motion == nil {
		return false
	}
	return scriptMoveBlockedFields(motion, now, s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion)))
}

// clearPendingScriptMove drops the deferred Point/Home launch record;
// the caller holds motionMu, or is on the unlocked tick/evade path
// whose other motion writes are equally unguarded.
func clearPendingScriptMove(motion *creatureMotion) {
	if motion == nil {
		return
	}
	motion.PendingScriptMove = false
	motion.PendingScriptMoveType = 0
	motion.PendingScriptMovePointID = 0
	motion.PendingScriptMoveDestX = 0
	motion.PendingScriptMoveDestY = 0
	motion.PendingScriptMoveDestZ = 0
	motion.PendingScriptMoveWalk = false
	motion.PendingScriptMoveSpeed = 0
	motion.PendingScriptMoveExplicitSpeed = 0
	motion.PendingScriptMoveAllowDead = false
	motion.PendingScriptMoveFinalOrient = 0
	motion.PendingScriptMoveFinalOrientKnown = false
}

// launchCreatureScriptSpline is the shared atomic-spline launch for
// script Move* legs, on the flee/waypoint precedent: the server snaps
// to the destination at launch and broadcasts SMSG_MONSTER_MOVE, so
// clients interpolate while the tick's Moving gate pauses combat and
// wander until MoveEnds. A sub-0.001 speed fails validation with
// no spline and no packet (MoveSpline.cpp:210), like the flee leg.
// Whether a dead creature launches depends on the generator: the
// CORPSE arm of Creature::Update still runs Unit::Update, which runs
// the motion master (Unit.cpp), and PointMovementGenerator's
// DoInitialize/DoUpdate carry no IsAlive gate, so point and home
// splines move a corpse — but RandomMovementGenerator (DoInitialize,
// :80) and ConfusedMovementGenerator (:48) refuse a dead owner, so
// random and confused legs stay refused (allowDead false).
// The genPath / pathfinding arm of MovePoint is ported in
// launchCreatureScriptSplineSpeed: Point and Home launches path
// through CalculatePath (MotionMaster::MovePoint defaults
// generatePath=true, MotionMaster.h:162-163; MoveTargetedHome runs a
// HomeMovementGenerator, HomeMovementGenerator.cpp:76-80), while
// Random and Effect launches stay straight-line — Random's C++
// generator paths through its own SetRandomLocation leg (ported in
// the wander tick), and the one-off Lua MoveRandom spline is a
// documented simplification of that generator, not a MovePoint.
// The generator legs (chase, follow, flee, confused, random) run
// their own CalculatePath legs instead.
// A script spline does not clear Evading
// and, while in flight, temporarily overrides pursuit: C++ slot
// priority (ACTIVE chase over DEFAULT point) is unmodeled, so the
// tick resumes pursuit only once the spline lands.
func (s *Server) launchCreatureScriptSpline(motion *creatureMotion, destX, destY, destZ float32, walk bool, moveType uint32, pointID uint32, allowDead bool) bool {
	// HomeMovementGenerator.cpp:79 calls SetWalk(false), so a home leg
	// runs even when the persistent WALKING flag is set; Point-backed
	// launches keep the inherit form (Point generators never SetWalk).
	genPath := moveType == movementGeneratorPoint || moveType == movementGeneratorHome
	if moveType == movementGeneratorHome {
		return s.launchCreatureScriptSplineSpeed(motion, destX, destY, destZ, walk, moveType, pointID, allowDead, creatureSplineVelocityExplicit(motion, walk), false, animTierNone, genPath, 0, 0, false)
	}
	return s.launchCreatureScriptSplineSpeed(motion, destX, destY, destZ, walk, moveType, pointID, allowDead, creatureSplineVelocity(motion, walk), false, animTierNone, genPath, 0, 0, false)
}

// launchCreatureScriptSplineAnim is the animation-tier arm of
// launchCreatureScriptSpline: MoveLand (Ground 0) and MoveTakeoff
// (Hover 2) set the tier via MoveSplineInit::SetAnimation
// (MotionMaster.cpp:674-696, UnitDefines.h:81-88); the tier rides the
// wire as the Animation spline flag + tier byte (buildMonsterMove).
func (s *Server) launchCreatureScriptSplineAnim(motion *creatureMotion, destX, destY, destZ float32, walk bool, moveType uint32, pointID uint32, allowDead bool, animTier int) bool {
	return s.launchCreatureScriptSplineSpeed(motion, destX, destY, destZ, walk, moveType, pointID, allowDead, creatureSplineVelocity(motion, walk), false, animTier, false, 0, 0, false)
}

// launchCreatureScriptSplineSpeed is the speed-taking core of
// launchCreatureScriptSpline: spline-chain links carry their own DB
// velocity (SplineChainMovementGenerator::SendPathSpline: velocity >
// 0 wins over the creature speed), so the chain walker launches
// through here while every other script leg uses the wrapper above.
// explicitSpeed banks the PointMovementGenerator::_speed of a MoveCharge
// or chain link (0 = inherit GetSpeed): C++ re-applies _speed on every
// UnitSpeedChanged relaunch (PointMovementGenerator.cpp:120-121), so the
// banked leg must not take the refresh rescale. A non-chain launch
// clears a running chain (MotionMaster takes a new generator, the old
// one finalizes without informing). A relaunch mid-flight starts from
// the interpolated spline position
// (MoveSplineInit::Launch, MoveSplineInit.cpp:60-68), not the snapped
// destination.
func (s *Server) launchCreatureScriptSplineSpeed(motion *creatureMotion, destX, destY, destZ float32, walk bool, moveType uint32, pointID uint32, allowDead bool, speed float32, flying bool, animTier int, genPath bool, explicitSpeed float32, finalOrient float32, hasFinalOrient bool) bool {
	if s == nil || motion == nil {
		return false
	}
	// The NOT_MOVE/casting aura leg runs before motionMu (auraMu
	// ordering, cf. launchCreatureFleeLeg); the latched legs run under
	// the lock below. Only Point and Home gate here: the Generic
	// (Effect) generator launches unconditionally
	// (GenericMovementGenerator.cpp:36-48), Random carries its own
	// SetRandomLocation gate, and the chain walker is not a Point/Home
	// launch.
	var notMoveAura bool
	if moveType == movementGeneratorPoint || moveType == movementGeneratorHome {
		notMoveAura = s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion))
	}
	s.motionMu.Lock()
	if motion.Health == 0 && !allowDead {
		s.motionMu.Unlock()
		return false
	}
	if moveType == movementGeneratorPoint || moveType == movementGeneratorHome {
		if scriptMoveBlockedFields(motion, time.Now(), notMoveAura) {
			// PointMovementGenerator::DoInitialize
			// (PointMovementGenerator.cpp:57-61) and
			// HomeMovementGenerator::SetTargetLocation
			// (HomeMovementGenerator.cpp:54-57): the generator is
			// flagged INTERRUPTED and StopMoving runs with no
			// launch — Go has no per-generator update loop, so the
			// launch is deferred on the motion (retryPendingScriptMove)
			// instead of dropped: a dropped MoveTo would silently
			// swallow the script's MovementInform, while C++ fires
			// it once the state clears (Point) or finalizes home
			// (Home). The StopMoving half is vacuous here — the
			// atomic-spline model holds no in-flight spline to stop
			// unless one is already running, and a running spline
			// keeps its own landing.
			motion.PendingScriptMove = true
			motion.PendingScriptMoveType = moveType
			motion.PendingScriptMovePointID = pointID
			motion.PendingScriptMoveDestX = destX
			motion.PendingScriptMoveDestY = destY
			motion.PendingScriptMoveDestZ = destZ
			motion.PendingScriptMoveWalk = walk
			motion.PendingScriptMoveSpeed = speed
			motion.PendingScriptMoveExplicitSpeed = explicitSpeed
			motion.PendingScriptMoveAllowDead = allowDead
			motion.PendingScriptMoveFinalOrient = finalOrient
			motion.PendingScriptMoveFinalOrientKnown = hasFinalOrient
			s.motionMu.Unlock()
			return false
		}
		// A fresh launch supersedes a deferred one (MotionMaster
		// takes a new generator); the speed check below may still
		// refuse it, and that refusal replaces the record too.
		clearPendingScriptMove(motion)
	}
	if speed < 0.001 {
		s.motionMu.Unlock()
		// PointMovementGenerator::DoInitialize (:76-78) and
		// RandomMovementGenerator::SetRandomLocation (:175-186)
		// signal formation movement unconditionally after Launch,
		// even when spline validation fails on speed.
		if moveType == movementGeneratorPoint || moveType == movementGeneratorRandom {
			s.formationLeaderStartedMoving(context.Background(), motion, time.Now())
		}
		return false
	}
	// MoveSplineInit::Launch caps the velocity (capSplineVelocity); the
	// duration below must derive from the capped speed, like C++.
	speed = capSplineVelocity(speed, motion.RunSpeed)
	// The banked _speed rides the capped launch speed: when the caller
	// passed an explicit velocity it is the launch speed, so the capped
	// explicit value is the effective velocity C++ re-applies on
	// relaunch (PointMovementGenerator.cpp:120-121). A Home leg banks
	// its launch speed the same way: Home has no UnitSpeedChanged
	// override (base no-op, MovementGenerator.h:64) and its DoUpdate
	// never re-launches (HomeMovementGenerator.cpp:115-122), so the
	// spline keeps the launch velocity and must not take the refresh
	// rescale.
	explicit := float32(0)
	if explicitSpeed > 0 {
		explicit = capSplineVelocity(explicitSpeed, motion.RunSpeed)
	}
	if moveType == movementGeneratorHome {
		explicit = speed
	}
	if moveType != movementGeneratorSplineChain {
		motion.SplineChain = nil
	}
	// HomeMovementGenerator::SetTargetLocation
	// (HomeMovementGenerator.cpp:78): every home spline carries
	// SetFacing(home orientation), applied at finalize
	// (MoveSpline.cpp:46-50 final angle) — the packet arm of the
	// same rule the evade-home launches and the finalize sites
	// already carry (motion.Orientation = motion.HomeO).
	facing, hasFacing := float32(0), false
	if moveType == movementGeneratorHome {
		facing, hasFacing = motion.HomeO, true
	}
	// MoveSplineInit::Launch (MoveSplineInit.cpp:60-68): a spline
	// launched while another is unfinalized starts from the running
	// spline's ComputePosition, not the stored position — the
	// atomic-spline model snaps to the destination at launch, so
	// creatureSplinePosition recovers the interpolated point and
	// the new leg's distance, duration, and packet from-point all
	// run from it.
	now := time.Now()
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	dist := distance3D(fromX, fromY, fromZ, destX, destY, destZ)
	duration := splineDurationMs(float64(dist), speed)
	mapID, instanceID, rawGUID := motion.Map, motion.InstanceID, motion.GUID
	phase := motion.PhaseMask
	transportGUID := motion.TransportGUID
	// PointMovementGenerator::DoInitialize (PointMovementGenerator.cpp:57-61)
	// and HomeMovementGenerator::SetTargetLocation
	// (HomeMovementGenerator.cpp:76-80): MotionMaster::MovePoint defaults
	// generatePath=true (MotionMaster.h:162-163), so a Point/Home launch
	// paths through CalculatePath (MoveSplineInit::MoveTo,
	// MoveSplineInit.cpp:245-256) and falls back to the straight-line
	// launch below on failure or PATHFIND_NOPATH — MoveTo rejects only
	// NOPATH, so SHORTCUT and FARFROMPOLY paths still launch, unlike
	// the flee/confused legs whose generators reject them. No
	// path-length limit: neither generator sets one. The poly launch
	// stamps ScriptMovePointID 0, so the id is re-stamped after — the
	// landing gate fires MovementInform (POINT_MOTION_TYPE, id) only
	// for the stamped id. Point's _finalOrient (:71-72) rides the
	// ScriptMoveFinalOrient stamp (applied at landing, never at
	// launch); no caller passes a final orientation yet (Lua MoveTo
	// and SmartAI MovePoint carry none), so the arm is unexercised.
	// The DoUpdate re-launch's facing drop is moot (Go never
	// re-launches a script spline).
	if genPath {
		// CalculatePath takes no motionMu (lock-free source snapshot)
		// and launchCreaturePolySpline takes it for its stamp, so the
		// lock must drop here: holding it across the poly call
		// self-deadlocks (motionMu is sync.Mutex, not re-entrant) on
		// every Point/Home launch whose CalculatePath succeeds. The
		// straight-line fallthrough below re-takes it.
		s.motionMu.Unlock()
		path := NewPathGenerator(s, newCreaturePathSource(s, motion))
		ok := path.CalculatePath(destX, destY, destZ, false)
		points := path.PathPoints()
		if ok && path.PathType()&pathfindNopath == 0 && len(points) >= 2 {
			if s.launchCreaturePolySpline(motion, points, walk, moveType, facing, hasFacing, speed, now, explicit) {
				s.motionMu.Lock()
				motion.ScriptMovePointID = pointID
				// The poly launch stamps no animation tier (its
				// broadcast carries animTierNone), so the caller's
				// tier is re-stamped here: a MoveLand/MoveTakeoff
				// leg pathed through CalculatePath keeps the tier
				// Unit::UpdateSplineMovement applies at arrival
				// (Unit.cpp:526-533).
				motion.ScriptMoveAnimTier = animTier
				if moveType == movementGeneratorPoint {
					motion.ScriptMoveFinalOrient = finalOrient
					motion.ScriptMoveFinalOrientKnown = hasFinalOrient
				}
				s.motionMu.Unlock()
				// Creature::SignalFormationMovement (Creature.cpp:362-369)
				// via CreatureGroup::LeaderStartedMoving: a point launch
				// pulls FLAG_IDLE_IN_FORMATION members (PointMovement-
				// Generator::DoInitialize :78, DoUpdate relaunch :126).
				// Home legs never signal. formationLeaderStartedMoving
				// takes motionMu, so this runs after the unlock.
				// A script MoveRandom installs a
				// RandomMovementGenerator (MotionMaster.cpp:
				// 575-582) whose SetRandomLocation signals the
				// same way (:186).
				if moveType == movementGeneratorPoint || moveType == movementGeneratorRandom {
					s.formationLeaderStartedMoving(context.Background(), motion, now)
				}
				return true
			}
		}
		s.motionMu.Lock()
	}
	// Unit::InterruptMovementBasedAuras (Unit.cpp:562-570) reads the
	// pre-move interpolated position: snapshot it before the snap.
	oldOrientation := motion.Orientation
	onVehicle := motion.VehicleGUID != 0
	motion.X, motion.Y, motion.Z = destX, destY, destZ
	motion.Moving = true
	motion.MoveEnds = now.Add(time.Duration(duration) * time.Millisecond)
	motion.MoveVelocity = speed
	motion.ScriptMoveExplicitSpeed = explicit
	motion.ScriptMoveFromX, motion.ScriptMoveFromY, motion.ScriptMoveFromZ = fromX, fromY, fromZ
	motion.ScriptMoveFromKnown = true
	motion.ScriptMovePath = nil
	motion.ScriptMoveParabolicAmp = 0
	motion.ScriptMoveFalling = false
	motion.ScriptMoveType = moveType
	motion.ScriptMovePointID = pointID
	// Unit::UpdateSplineMovement (Unit.cpp:526-533): the spline's stored
	// animation tier, applied at arrival via SetAnimationTier when the
	// spline HasAnimation. Only the MoveLand/MoveTakeoff (and circle
	// chain) launches pass a tier; every other launch stamps
	// animTierNone.
	motion.ScriptMoveAnimTier = animTier
	// PointMovementGenerator::_finalOrient (PointMovementGenerator.cpp:71-72):
	// stamped at launch, applied at landing — never as the launch facing
	// (launchCreaturePolySpline's hasFacing sets Orientation at launch).
	if moveType == movementGeneratorPoint {
		motion.ScriptMoveFinalOrient = finalOrient
		motion.ScriptMoveFinalOrientKnown = hasFinalOrient
	}
	// HomeMovementGenerator<Creature>::DoInitialize
	// (HomeMovementGenerator.cpp:89-90): a scripted MoveHome re-arms
	// the assistance search, like the evade-home arm in
	// triggerCreatureEvade.
	if moveType == movementGeneratorHome {
		motion.AlreadySearchedAssistance = false
	}
	motion.ScriptMoveDestX = destX
	motion.ScriptMoveDestY = destY
	motion.ScriptMoveDestZ = destZ
	motion.ScriptFollowInformed = false
	s.motionMu.Unlock()
	// Unit::Update (Unit.cpp:472-480) strips movement-interrupt auras
	// on every tick while the spline runs; the atomic-spline model has
	// no per-tick step, so the strip rides the launch like the poly
	// leg — the straight-line fallthrough otherwise keeps a channel
	// the spline should have broken.
	turned := hasFacing && unitTurned(oldOrientation, facing)
	relocated := unitRelocated(fromX, fromY, fromZ, destX, destY, destZ)
	s.interruptCreatureMovementBasedAuras(motion, turned, relocated, onVehicle)
	s.broadcastMonsterMoveFlagsInInstance(mapID, instanceID, rawGUID, fromX, fromY, fromZ, destX, destY, destZ, duration, walk, facing, hasFacing, phase, transportGUID, flying, animTier, false)
	// Creature::SignalFormationMovement (Creature.cpp:362-369): the point
	// arm signals here too (PointMovementGenerator::DoInitialize :78),
	// and a script MoveRandom's RandomMovementGenerator signals on
	// launch (RandomMovementGenerator.cpp:186); Home legs never signal.
	if moveType == movementGeneratorPoint || moveType == movementGeneratorRandom {
		s.formationLeaderStartedMoving(context.Background(), motion, now)
	}
	return true
}

// retryPendingScriptMove runs the Point/Home DoUpdate arm for a launch
// deferred by the NOT_MOVE/casting gate (the PendingScriptMove record):
// a Point record re-launches once the state clears
// (PointMovementGenerator::DoUpdate, PointMovementGenerator.cpp:112-129,
// re-launches an INTERRUPTED generator when the spline is finalized),
// while a Home record finalizes on the next update without re-launching
// (HomeMovementGenerator::DoUpdate, HomeMovementGenerator.cpp:115-122,
// returns false on INTERRUPTED, so DoFinalize fires JustReachedHome with
// the creature in place). The step tick calls it ahead of the landing
// gate, so a relaunched spline pauses combat/wander for the rest of the
// tick exactly like a fresh launch. The record is consumed before the
// launch/finalize runs, so a re-entrant Move* from the fired hook re-arms
// instead of looping, and a still-blocked Point re-arms itself below. A
// spline already in flight keeps the record for a later tick — the retry
// never yanks a running spline. The Home finalize carries no facing
// change: no spline ever launched, so no SetFacing rode it (contrast the
// landing-gate Home arm, whose spline carried SetFacing(homeO)).
func (s *Server) retryPendingScriptMove(ctx context.Context, motion *creatureMotion, now time.Time) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	if !motion.PendingScriptMove || motion.Moving {
		s.motionMu.Unlock()
		return
	}
	moveType := motion.PendingScriptMoveType
	pointID := motion.PendingScriptMovePointID
	destX, destY, destZ := motion.PendingScriptMoveDestX, motion.PendingScriptMoveDestY, motion.PendingScriptMoveDestZ
	walk := motion.PendingScriptMoveWalk
	speed := motion.PendingScriptMoveSpeed
	explicitSpeed := motion.PendingScriptMoveExplicitSpeed
	allowDead := motion.PendingScriptMoveAllowDead
	finalOrient := motion.PendingScriptMoveFinalOrient
	hasFinalOrient := motion.PendingScriptMoveFinalOrientKnown
	clearPendingScriptMove(motion)
	s.motionMu.Unlock()
	if moveType == movementGeneratorHome {
		// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:139-151):
		// SetSpawnHealth ahead of JustReachedHome, Vehicle::Reset(true)
		// ahead of it, BossAI::_JustReachedHome (me->setActive(false)).
		s.restoreCreatureSpawnHealth(motion)
		// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:148):
		// LoadCreaturesAddon re-applies the addon auras ahead of
		// JustReachedHome.
		s.reapplyCreatureAddonAuras(ctx, motion)
		s.resetVehicleKitOnReachHome(ctx, motion)
		motion.Active = false
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachHome)
		s.smartJustReachedHome(ctx, motion)
		return
	}
	if moveType == movementGeneratorAssistance {
		s.launchCreatureSeekAssistance(ctx, motion, destX, destY, destZ)
		return
	}
	if moveType != movementGeneratorPoint {
		return
	}
	if s.scriptMoveBlockedByState(motion, now) {
		s.motionMu.Lock()
		motion.PendingScriptMove = true
		motion.PendingScriptMoveType = moveType
		motion.PendingScriptMovePointID = pointID
		motion.PendingScriptMoveDestX = destX
		motion.PendingScriptMoveDestY = destY
		motion.PendingScriptMoveDestZ = destZ
		motion.PendingScriptMoveWalk = walk
		motion.PendingScriptMoveSpeed = speed
		motion.PendingScriptMoveExplicitSpeed = explicitSpeed
		motion.PendingScriptMoveAllowDead = allowDead
		motion.PendingScriptMoveFinalOrient = finalOrient
		motion.PendingScriptMoveFinalOrientKnown = hasFinalOrient
		s.motionMu.Unlock()
		return
	}
	s.launchCreatureScriptSplineSpeed(motion, destX, destY, destZ, walk, moveType, pointID, allowDead, speed, false, animTierNone, true, explicitSpeed, finalOrient, hasFinalOrient)
}

// launchCreatureMoveCloserAndStop is MotionMaster::MoveCloserAndStop
// (MotionMaster.cpp:654-671): distanceToTravel is the 2D exact distance
// to the target minus the requested stop distance. Above zero the owner
// walks toward the target on the absolute bearing via the MovePoint twin
// (arrival fires MovementInform(POINT_MOTION_TYPE, id)); at or below zero
// the owner is already close enough and turns in place — the C++
// GenericMovementGenerator with SetFacing(target) finalizes immediately,
// so the EFFECT inform fires at once with the in-place turn packet
// (SetFacingToObject pattern). Backs Gluth EVENT_SEARCH_ZOMBIE_SINGLE
// (boss_gluth.cpp:219) and Akama EVENT_AKAMA_MOVE_TO_ILLIDAN
// (boss_illidan.cpp:1341); neither Lua call site is wired yet.
func (s *Server) launchCreatureMoveCloserAndStop(ctx context.Context, motion *creatureMotion, pointID uint32, targetX, targetY, targetZ float32, distance float32) bool {
	if s == nil || motion == nil {
		return false
	}
	now := time.Now()
	s.motionMu.Lock()
	fromX, fromY, _ := creatureSplinePosition(motion, now)
	s.motionMu.Unlock()
	dx, dy := targetX-fromX, targetY-fromY
	dist := float32(math.Hypot(float64(dx), float64(dy)))
	if dist-distance > 0 {
		angle := float32(math.Atan2(float64(dy), float64(dx)))
		step := dist - distance
		return s.launchCreatureScriptSpline(motion, fromX+step*float32(math.Cos(float64(angle))), fromY+step*float32(math.Sin(float64(angle))), targetZ, false, movementGeneratorPoint, pointID, true)
	}
	angle := float32(math.Atan2(float64(dy), float64(dx)))
	if angle < 0 {
		angle += 2 * math.Pi
	}
	s.motionMu.Lock()
	motion.Orientation = angle
	guid, mapID, instID := motion.GUID, motion.Map, motion.InstanceID
	phase := motion.PhaseMask
	transportGUID := motion.TransportGUID
	x, y, z := motion.X, motion.Y, motion.Z
	s.motionMu.Unlock()
	s.broadcastMonsterMoveInInstance(mapID, instID, guid, x, y, z, x, y, z, 1000, false, angle, true, phase, transportGUID)
	// The zero-distance generic generator finalizes at once, so the
	// EFFECT MovementInform fires now (the landing gate never sees it).
	s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorEffect), pointID)
	s.smartMovementInform(ctx, motion, movementGeneratorEffect, pointID)
	return true
}

// tryLaunchCreatureHomePath runs the HomeMovementGenerator::SetTargetLocation
// CalculatePath leg (HomeMovementGenerator.cpp:76-80, via
// MoveSplineInit::MoveTo, MoveSplineInit.cpp:245-256): the home spline
// paths through the navmesh when one exists. On failure or
// PATHFIND_NOPATH it returns false and the caller falls back to the
// straight-line launch — MoveTo rejects only NOPATH, so SHORTCUT and
// FARFROMPOLY paths still launch here, unlike the flee/confused legs
// whose generators reject them. No path-length limit: Home never sets
// one. Facing rides HomeO (SetFacing, :78) and the leg runs
// (SetWalk(false), :79). The launch stamps no script type: the engine
// home leg never did, and the home arrival rides the evade-completion
// arm, not the script landing gate (the gate's own comment at the
// prologue landing site).
func (s *Server) tryLaunchCreatureHomePath(motion *creatureMotion, speed float32, now time.Time) bool {
	if s == nil || motion == nil {
		return false
	}
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	ok := path.CalculatePath(motion.HomeX, motion.HomeY, motion.HomeZ, false)
	points := path.PathPoints()
	if !ok || path.PathType()&pathfindNopath != 0 || len(points) < 2 {
		return false
	}
	// The launch speed rides as the banked explicit speed (the script
	// Home leg twin above): Home never re-launches, so the spline keeps
	// this velocity and must not take the refresh rescale.
	return s.launchCreaturePolySpline(motion, points, false, 0, motion.HomeO, true, speed, now, speed)
}

// interruptCreatureMovementBasedAuras is the creature twin of
// Unit::InterruptMovementBasedAuras (Unit.cpp:562-570): a moved unit
// strips AURA_INTERRUPT_FLAG_MOVE auras and a turned unit strips
// AURA_INTERRUPT_FLAG_TURNING auras. C++ reads _positionUpdateInfo
// from the per-tick Update (Unit::UpdatePosition, Unit.cpp:13401-13404:
// relocated on any XYZ delta past 0.001, turned on any orientation
// change past the fuzzy check); Go has no per-tick unit update and
// snaps the spline endpoint at launch, so the strip rides the launch
// with turned/relocated computed from the pre-launch interpolated
// position, and the MOVE leg is gated on the unit not being a vehicle
// passenger (GetVehicle(), Unit.h:1619 — motion.VehicleGUID) exactly
// like the player packet arms (movement.go). Teleport-style snaps
// stay out: C++ Relocate sets no _positionUpdateInfo. Called after
// motionMu is released; turned/relocated/onVehicle are snapshotted
// under the lock by the caller.
func (s *Server) interruptCreatureMovementBasedAuras(m *creatureMotion, turned, relocated, onVehicle bool) {
	if s == nil || m == nil || (!turned && !relocated) {
		return
	}
	flags := uint32(0)
	if turned {
		flags |= auraInterruptFlagTurning
	}
	if relocated && !onVehicle {
		flags |= auraInterruptFlagMove
	}
	if flags != 0 {
		s.removeCreatureAurasWithInterruptFlags(m, flags)
	}
}

// launchCreaturePolySpline launches a CalculatePath poly path
// (Movement::MoveSplineInit::MovebyPath, MoveSplineInit.cpp:233-238):
// the spline runs over the whole path, so the duration runs on the
// summed poly-point length at the given speed (MoveSpline::Init,
// Spline.cpp:152-156), and the packet carries every path point
// (broadcastMonsterMoveMultiInInstance) so the client follows the
// routed path instead of a straight line. A 2-point path rides the
// single-point writer. The motion snaps to the path end at launch,
// as every other launch does; the caller owns the PathGenerator
// rejection legs and the speed. A sub-0.001 speed fails
// MoveSplineInit validation with no spline and no packet
// (MoveSpline.cpp:210). The caller holds no motionMu: the launch
// takes it for the stamp, then broadcasts after the unlock, like
// launchCreatureScriptSplineSpeed.
func (s *Server) launchCreaturePolySpline(motion *creatureMotion, points []pathVec, walk bool, moveType uint32, facing float32, hasFacing bool, speed float32, now time.Time, explicitSpeed float32) bool {
	if s == nil || motion == nil || len(points) < 2 || speed < 0.001 {
		return false
	}
	// MoveSplineInit::Launch caps the velocity (capSplineVelocity); the
	// duration below must derive from the capped speed, like C++.
	speed = capSplineVelocity(speed, motion.RunSpeed)
	points = append([]pathVec(nil), points...)
	end := points[len(points)-1]
	s.motionMu.Lock()
	mapID, instanceID, rawGUID := motion.Map, motion.InstanceID, motion.GUID
	phase := motion.PhaseMask
	transportGUID := motion.TransportGUID
	// Unit::InterruptMovementBasedAuras (Unit.cpp:562-570) reads the
	// pre-move interpolated position: snapshot it before the snap.
	curX, curY, curZ := creatureSplinePosition(motion, now)
	// MoveSplineInit::Launch corrects the first vertex to the real
	// position (MoveSplineInit.cpp:92).
	from := pathVec{curX, curY, curZ}
	points[0] = from
	duration := splineDurationMs(float64(splinePathLength(points)), speed)
	oldOrientation := motion.Orientation
	onVehicle := motion.VehicleGUID != 0
	motion.X, motion.Y, motion.Z = end.X, end.Y, end.Z
	motion.Moving = true
	motion.MoveEnds = now.Add(time.Duration(duration) * time.Millisecond)
	motion.MoveVelocity = speed
	// The banked _speed (PointMovementGenerator.cpp:120-121): only the
	// script launcher passes one (MoveCharge / chain link, capped like
	// the launch speed); every other poly leg runs at a derived speed
	// and clears the bank, so a stale charge velocity can never exempt
	// a later plain leg from the refresh rescale.
	if explicitSpeed > 0 {
		motion.ScriptMoveExplicitSpeed = capSplineVelocity(explicitSpeed, motion.RunSpeed)
	} else {
		motion.ScriptMoveExplicitSpeed = 0
	}
	motion.ScriptMoveFromX, motion.ScriptMoveFromY, motion.ScriptMoveFromZ = from.X, from.Y, from.Z
	motion.ScriptMovePath = points
	motion.ScriptMoveFromKnown = true
	motion.ScriptMoveParabolicAmp = 0
	motion.ScriptMoveFalling = false
	motion.ScriptMoveType = moveType
	motion.ScriptMovePointID = 0
	// A poly spline carries no animation leg (both broadcasts pass
	// animTierNone), so a direct poly launch clears any tier stamped by
	// an earlier spline; the script launcher re-stamps its own tier
	// after this call returns.
	motion.ScriptMoveAnimTier = animTierNone
	motion.ScriptMoveDestX = end.X
	motion.ScriptMoveDestY = end.Y
	motion.ScriptMoveDestZ = end.Z
	// Unit::UpdateSplinePosition (Unit.cpp:553-554): while
	// UNIT_STATE_CANNOT_TURN is set the spline orientation stays at the
	// old facing. The aura-driven legs (stun/confuse/fear/possess auras)
	// are not readable here — creatureHasAuraType takes auraMu, which
	// must not nest inside the held motionMu — so the gate reads the
	// script-state legs visible under this lock: the explicit
	// ScriptUnitState bits (jumping/charging/rotating/focusing ride
	// only there) plus the script stun/confuse/flee latches.
	cannotTurn := motion.ScriptUnitState&unitStateCannotTurn != 0 || motion.ScriptStunned || motion.Confused || motion.Fleeing || now.Before(motion.FleeingUntil)
	if hasFacing && !cannotTurn {
		motion.Orientation = normalizeOrientation(facing)
	}
	// Unit::UpdatePosition thresholds (Unit.cpp:13401-13404): any XYZ
	// delta past 0.001 relocates; any orientation change turns.
	turned := hasFacing && !cannotTurn && unitTurned(oldOrientation, facing)
	relocated := unitRelocated(curX, curY, curZ, end.X, end.Y, end.Z)
	s.motionMu.Unlock()
	s.interruptCreatureMovementBasedAuras(motion, turned, relocated, onVehicle)
	if len(points) > 2 {
		s.broadcastMonsterMoveMultiInInstance(mapID, instanceID, rawGUID, from.X, from.Y, from.Z, points, duration, walk, facing, hasFacing, phase, transportGUID, false, animTierNone)
	} else {
		s.broadcastMonsterMoveInInstance(mapID, instanceID, rawGUID, from.X, from.Y, from.Z, end.X, end.Y, end.Z, duration, walk, facing, hasFacing, phase, transportGUID)
	}
	return true
}

// launchCreatureSmoothPath is MotionMaster::MoveSmoothPath
// (MotionMaster.cpp:867-885): a GenericMovementGenerator
// (EFFECT_MOTION_TYPE 16) walking the given points with MovebyPath
// + SetSmooth + SetWalk(walk). C++ paths through no CalculatePath —
// the points ship as given — so this launches straight through
// launchCreaturePolySpline, and the landing gate fires
// MovementInform(EFFECT_MOTION_TYPE, pointId) on event 28
// (creaturemotion.go:10323), exactly as
// GenericMovementGenerator::MovementInform does.
// MoveSplineInit::Launch overwrites path[0] with the creature's
// real position (MoveSplineInit.cpp:92), so the first given point is
// never walked to and a single-point path fails validation.
// SetSmooth has no Go spline-interpolation model: the poly launch
// carries the same points at the same speed, so the path shape is
// the polyline, not the Catmull-Rom curve. The "not correct"
// caveat in C++ (GenericMovementGenerator does not affect
// UNIT_STATE_ROAMING_MOVE) rides along for free — Go sets no
// roaming state on a script spline either.
func (s *Server) launchCreatureSmoothPath(motion *creatureMotion, pointID uint32, points []pathVec, walk bool) bool {
	if s == nil || motion == nil || len(points) == 0 {
		return false
	}
	speed := creatureSplineVelocity(motion, walk)
	if !s.launchCreaturePolySpline(motion, points, walk, movementGeneratorEffect, 0, false, speed, time.Now(), 0) {
		return false
	}
	// launchCreaturePolySpline stamps ScriptMovePointID 0; the id is
	// re-stamped after, the same shape as the Point/Home genPath arm
	// in launchCreatureScriptSplineSpeed.
	s.motionMu.Lock()
	motion.ScriptMovePointID = pointID
	s.motionMu.Unlock()
	return true
}

// launchCreatureConfusedSpline launches one ConfusedMovementGenerator
// hop (ConfusedMovementGenerator.cpp DoUpdate:84-124): the
// destination picks around the DoInitialize origin snapshot
// (4*frand(0,1)-2 yards, signed, so a negative distance walks back
// along the angle), the LOS re-check retries in 200ms, and the
// CalculatePath leg (30.0 path-length limit) retries in 100ms on
// NOPATH, SHORTCUT, or FARFROMPOLY; a launched hop walks the poly
// path and the timer resets to traveltime + urand(800, 1500) — the
// same reset a failed launch takes (traveltime 0). The destination
// is shortened by MovePositionToFirstCollision (:93, the
// movePositionToFirstCollision twin).
func (s *Server) launchCreatureConfusedSpline(motion *creatureMotion, now time.Time) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	// Every hop launch consumes the pending speed update:
	// ConfusedMovementGenerator::DoUpdate removes TRANSITORY when
	// either the speed arm or the timer arm fires (:87), and a fresh
	// hop supersedes the in-flight leg, so a flag armed mid-flight
	// must not fire again on the new leg.
	motion.ConfusedSpeedUpdatePending = false
	lx, ly, lz := creatureSplinePosition(motion, now)
	orientation := motion.Orientation
	ox, oy, oz := lx, ly, lz
	if motion.ConfusedOriginKnown {
		ox, oy, oz = motion.ConfusedX, motion.ConfusedY, motion.ConfusedZ
	}
	mapID := motion.Map
	s.motionMu.Unlock()
	angle := rand.Float64() * 2 * math.Pi
	dist := 4*rand.Float64() - 2
	destX, destY, destZ := s.movePositionToFirstCollision(newCreaturePathSource(s, motion), ox, oy, oz, orientation, float32(dist), float32(angle))
	// ConfusedMovementGenerator.cpp:96-101: the destination must be
	// in LOS or the hop retries in 200ms.
	if !s.hasLineOfSight(mapID, lx, ly, lz, destX, destY, destZ) {
		s.motionMu.Lock()
		motion.WaitUntil = now.Add(200 * time.Millisecond)
		s.motionMu.Unlock()
		return false
	}
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	path.SetPathLengthLimit(30.0)
	ok := path.CalculatePath(destX, destY, destZ, false)
	points := path.PathPoints()
	if !ok || path.PathType()&pathfindNopath != 0 || path.PathType()&pathfindShortcut != 0 || path.PathType()&pathfindFarFromPoly != 0 || len(points) == 0 {
		s.motionMu.Lock()
		motion.WaitUntil = now.Add(100 * time.Millisecond)
		s.motionMu.Unlock()
		return false
	}
	speed := creatureSplineVelocity(motion, true)
	if !s.launchCreaturePolySpline(motion, points, true, movementGeneratorConfused, 0, false, speed, now, 0) {
		s.motionMu.Lock()
		motion.WaitUntil = now.Add(time.Duration(800+rand.Intn(701)) * time.Millisecond)
		s.motionMu.Unlock()
		return false
	}
	s.motionMu.Lock()
	motion.WaitUntil = motion.MoveEnds.Add(time.Duration(800+rand.Intn(701)) * time.Millisecond)
	s.motionMu.Unlock()
	return true
}

// setCreatureConfused is the Unit::SetConfused body (Unit.cpp:11734-
// 11757) for creatures, reached through the Unit::SetControlled
// dispatch (unit_control.go), whose gates (already-set state, stun
// skip, CastStop, melee-attack stop) stay there. Apply clears the
// visual target unconditionally first (SetTarget(Empty), :11738 — the
// dispatch early-returns are what spare the stunned/already cases in
// C++), then MoveConfused installs the generator: UNIT_FLAG_CONFUSED
// (ConfusedMovementGenerator.cpp:52), the hop-origin snapshot, and the
// first hop. A dead creature installs nothing (DoInitialize returns
// before the flag, :48-52) but the target clear already ran. The
// internal stun/already/aura gates duplicate the dispatch for direct
// callers and only spare the install, never the target clear. Clear is
// alive-gated as a whole (:11743): Remove(CONFUSED_MOTION_TYPE) — whose
// creature DoFinalize removes the flag and re-sets the victim target
// but does NOT StopMoving (ConfusedMovementGenerator.cpp:159-163), so
// an in-flight hop spline finishes — then the victim target restores
// (:11745-11747) even when no confused generator was installed (Remove
// is a no-op, the SetTarget still runs). The dead clear still drops
// the latch and flag: C++ SetConfused(false) no-ops on a corpse, but
// the death MotionMaster::Clear finalize removes the flag — that
// finalize twin, without the target restore. A confuse aura present
// makes the clear a no-op (SetControlled's HasAuraType early return,
// duplicated here). The player twin is setPlayerConfusedFearedLeg
// (unit_control.go), which arms the playerConfused hop slot.
func (s *Server) setCreatureConfused(motion *creatureMotion, apply bool) {
	s.setCreatureConfusedMode(motion, apply, false)
}

// setCreatureConfusedForce is the ApplyControlStatesIfNeeded re-apply
// leg (Unit.cpp:11576-11577): SetConfused(true) unconditional, bypassing
// the stun/already/aura gates (a running confused leg re-initializes:
// origin snapshot resets, flag re-affirms, a fresh hop launches) with
// no extra cast interrupt — ApplyControlStatesIfNeeded runs no
// CastStop. The target still clears first, a dead creature still
// installs nothing, and a stunned creature installs latch/flag/origin
// without a hop (the generator DoUpdate NOT_MOVE stop,
// ConfusedMovementGenerator.cpp:71-78).
func (s *Server) setCreatureConfusedForce(motion *creatureMotion) {
	s.setCreatureConfusedMode(motion, true, true)
}

func (s *Server) setCreatureConfusedMode(motion *creatureMotion, apply, force bool) {
	if s == nil || motion == nil {
		return
	}
	key := creatureAuraKeyForMotion(motion)
	if apply {
		s.clearCreatureVisualTarget(motion)
		stunned := s.creatureHasAuraType(key, spellAuraModStun)
		if !force {
			if stunned {
				return
			}
			s.motionMu.Lock()
			already := motion.Confused
			dead := motion.Health == 0
			s.motionMu.Unlock()
			if already || dead || s.creatureHasAuraType(key, spellAuraModConfuse) {
				return
			}
			// No CastStop here: Unit::SetConfused runs none, the
			// dispatch's CONTROLLED CastStop (Unit.cpp:11492) is the
			// only one, and the force leg (ApplyControlStatesIfNeeded)
			// runs none either. The only callers are those two
			// unit_control.go arms, so no direct caller loses it.
		}
		s.motionMu.Lock()
		if motion.Health == 0 {
			s.motionMu.Unlock()
			return
		}
		stunned = stunned || motion.ScriptStunned
		motion.Confused = true
		// ConfusedMovementGenerator::DoInitialize
		// (ConfusedMovementGenerator.cpp:53-56): StopMoving plus the
		// hop origin snapshot. The stop has no Go twin on install
		// (atomic splines finish; the hop launch supersedes), the
		// same delta as the launch gates.
		motion.ConfusedX, motion.ConfusedY, motion.ConfusedZ = motion.X, motion.Y, motion.Z
		motion.ConfusedOriginKnown = true
		s.motionMu.Unlock()
		s.updateCreatureUnitFlag(motion, unitFlagConfused, true)
		// The SMSG_ATTACK_STOP rides the SetControlled dispatch
		// (unit_control.go); C++ SetConfused sends none.
		if !stunned {
			s.launchCreatureConfusedSpline(motion, time.Now())
		}
		return
	}
	if s.creatureHasAuraType(key, spellAuraModConfuse) {
		return
	}
	s.motionMu.Lock()
	alive := motion.Health > 0
	motion.Confused = false
	motion.ConfusedOriginKnown = false
	victim := uint64(0)
	if alive {
		if motion.ThreatMgr != nil {
			victim = motion.ThreatMgr.GetCurrentVictim()
		}
		if victim == 0 {
			victim = motion.TargetGUID
		}
	}
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	s.updateCreatureUnitFlag(motion, unitFlagConfused, false)
	if victim != 0 {
		// SetTarget(GetCurrentVictim) is the virtual Creature::SetTarget:
		// a live spell focus diverts it (Creature.cpp:3223-3224).
		s.motionMu.Lock()
		visual := creatureSetTargetLocked(motion, victim)
		s.motionMu.Unlock()
		if visual {
			s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
				map[int]uint32{unitFieldTarget: uint32(victim), unitFieldTarget + 1: uint32(victim >> 32)})
		}
	}
}

// clearScriptChaseFollow clears the MoveChase/MoveFollow ACTIVE slots
// (MotionMaster::Clear, the MoveTargetedHome/evade twin): no lock is
// held on any call path (Lua handlers, evade, death gate), so the
// helper takes motionMu itself. A script spline in flight is untouched
// — Clear removes generators, not the spline in motion. The chase
// generator's Finalize/Deactivate clears the cannot-reach flag
// (ChaseMovementGenerator.cpp:242-258), so the slot clear does too.
func (s *Server) clearScriptChaseFollow(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	motion.ScriptChaseTargetGUID = 0
	motion.ScriptChaseDist = 0
	motion.ScriptChaseAngle = 0
	motion.ScriptFollowTargetGUID = 0
	motion.ScriptFollowDist = 0
	motion.ScriptFollowAngle = 0
	// ChaseMovementGenerator::Initialize (ChaseMovementGenerator.cpp:79-85)
	// sets INFORM_ENABLED on every install; the generator dies with the
	// slot, so the arrival latches reset with it — a fresh chase install
	// or re-engage informs again instead of inheriting a consumed latch.
	motion.ChaseInformed = false
	motion.ChaseArrived = false
	motion.CannotReachTarget = false
	motion.CannotReachSince = time.Time{}
	s.motionMu.Unlock()
}

// clearCreatureFleeState drops the flee-generator state, the MotionMaster::
// Clear twin for sites that remove every generator: MoveTargetedHome opens
// with Clear() (MotionMaster.cpp:551-573), finalizing a HIGHEST flee
// generator (FleeingMovementGenerator<Creature>::DoFinalize, :123-135).
// The field set matches setCreatureFeared(false). Takes motionMu itself,
// like clearScriptChaseFollow.
func (s *Server) clearCreatureFleeState(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	motion.Fleeing = false
	motion.FleeingUntil = time.Time{}
	motion.FleeTargetGUID = 0
	motion.FleeNextAt = time.Time{}
	motion.FleeSpeedUpdatePending = false
	s.motionMu.Unlock()
	// The finalize half: DoFinalize removes UNIT_FLAG_FLEEING
	// (FleeingMovementGenerator.cpp:129, timed :259).
	s.updateCreatureUnitFlag(motion, unitFlagFleeing, false)
}

// clearCreatureConfusedState drops the confused-generator state, the
// MotionMaster::Clear twin clearCreatureFleeState is for flee: Clear
// finalizes a HIGHEST confused generator
// (ConfusedMovementGenerator<Creature>::DoFinalize, :159-163), which
// removes UNIT_FLAG_CONFUSED. The hop origin drops with the latch; an
// in-flight hop spline finishes, as in the SetConfused clear leg.
// Takes motionMu itself, like clearCreatureFleeState.
func (s *Server) clearCreatureConfusedState(motion *creatureMotion) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	motion.Confused = false
	motion.ConfusedOriginKnown = false
	s.motionMu.Unlock()
	s.updateCreatureUnitFlag(motion, unitFlagConfused, false)
}

// setCreatureCannotReachTarget is Creature::SetCannotReachTarget
// (Creature.cpp:3001-3010): a no-op when the value is unchanged,
// otherwise the flag flips and the 5s no-path timer resets. The
// caller owns the locking: the chase leg calls it lock-free like
// its other field writes, locked callers call it under motionMu.
func setCreatureCannotReachTarget(motion *creatureMotion, cannotReach bool, now time.Time) {
	if motion == nil || cannotReach == motion.CannotReachTarget {
		return
	}
	motion.CannotReachTarget = cannotReach
	motion.CannotReachSince = now
}

// normalizeScriptAngle folds an angle to [0, 2pi),
// Position::NormalizeOrientation.
func normalizeScriptAngle(angle float32) float32 {
	return normalizeOrientation(angle)
}

// scriptFollowAngle is FollowMovementGenerator::DoUpdate's angle pick
// (FollowMovementGenerator.cpp:125-140): the current relative angle
// when it sits inside the ChaseAngle tolerance band (pi/4 around the
// wanted angle), else the nearer bound — diffUpper < diffLower takes
// the upper bound, exactly as C++ compares the normalized diffs.
func scriptFollowAngle(curRel, wantRel float32) float32 {
	const tolerance = math.Pi / 4
	upper := normalizeScriptAngle(wantRel + tolerance)
	lower := normalizeScriptAngle(wantRel - tolerance)
	diff := normalizeScriptAngle(curRel - wantRel)
	if diff <= tolerance || diff >= 2*math.Pi-tolerance {
		return curRel
	}
	diffUpper := normalizeScriptAngle(curRel - upper)
	diffLower := normalizeScriptAngle(lower - curRel)
	if diffUpper < diffLower {
		return upper
	}
	return lower
}

// scriptAngleOkay is ChaseAngle::IsAngleOkay (MovementDefines.cpp:43-48):
// the current relative bearing sits within the tolerance band (pi/4)
// around the wanted angle. FollowMovementGenerator::PositionOkay
// (FollowMovementGenerator.cpp:48-55) gates its inform arm on it.
func scriptAngleOkay(curRel, wantRel float32) bool {
	const tolerance = math.Pi / 4
	diff := normalizeScriptAngle(curRel - wantRel)
	return diff <= tolerance || diff >= 2*math.Pi-tolerance
}

// jumpParabolicParams is MotionMaster::MoveJump's vertical profile
// (MotionMaster.cpp:785-824 + MoveSpline.cpp:181-184): the Eluna 5th
// arg arrives as speedZ (see launchCreatureJumpSpline), the apex is
// speedZ^2 / (2 * gravity) (gravity 19.29110527, MovementUtil.cpp:23),
// and the wire vertical acceleration is amplitude * 8 / duration^2
// with effect_start_time 0 (SetParabolic(amplitude, 0)). A non-positive
// speedZ degenerates to a flat (linear) arc.
func jumpParabolicParams(speedZ float32, durationMs uint32) (amplitude, verticalAccel float32) {
	if speedZ <= 0 || durationMs == 0 {
		return 0, 0
	}
	amplitude = speedZ * speedZ / (2 * 19.29110527)
	durationSec := float32(durationMs) / 1000
	verticalAccel = amplitude * 8 / (durationSec * durationSec)
	return amplitude, verticalAccel
}

// launchCreatureJumpSpline is MotionMaster::MoveJump
// (MotionMaster.cpp:785-824) via a GenericMovementGenerator
// (EFFECT_MOTION_TYPE 16): a parabolic spline to xyz at horizontal
// speed speedXY (the Eluna 4th arg, zSpeed, lands in MotionMaster's
// speedXY slot — the Eluna doc names are swapped against the C++
// params, and the code, not the comment, is the contract), vertical
// profile from speedZ (the Eluna 5th arg, maxHeight). speedXY below
// 0.01 launches nothing (MotionMaster.cpp:790). The jump takes the
// ACTIVE slot, so it clears any chase/follow slot; its id is recorded
// on the motion (ScriptMovePointID/dest) so the prologue landing gate
// can fire the MovementInform EFFECT arrival (event 28). No facing arm: Eluna never passes an
// orientation (hasOrientation=false). The server snaps to the
// destination at launch on the atomic-spline precedent; clients arc
// through the parabolic wire flags.
func (s *Server) launchCreatureJumpSpline(motion *creatureMotion, destX, destY, destZ, speedXY, speedZ float32, id uint32) bool {
	return s.launchCreatureParabolicSpline(motion, destX, destY, destZ, speedXY, speedZ, id, false, true)
}

// launchCreatureKnockbackSpline is MotionMaster::MoveKnockbackFrom
// (MotionMaster.cpp:735-763) via the same parabolic core: the flight
// is dist = 2 * (speedZ / gravity) * speedXY (the caller computes the
// destination), SetParabolic(max_height, 0) with max_height =
// speedZ^2 / (2 * gravity) — the jumpParabolicParams amplitude, the
// same -computeFallElevation(moveTimeHalf, false, -speedZ) both arms
// use — SetOrientationFixed(true), velocity speedXY, id 0 (the
// GenericMovementGenerator informs (EFFECT, 0) on landing, like the
// jump's (EFFECT, EVENT_JUMP)). Unlike MoveJump it sets no
// UNIT_STATE_JUMPING (MoveKnockbackFrom leaves BaseUnitState at the
// GenericMovementGenerator ROAMING default), so JumpUntil stays
// untouched and sight scans keep seeing the creature mid-flight.
func (s *Server) launchCreatureKnockbackSpline(motion *creatureMotion, destX, destY, destZ, speedXY, speedZ float32) bool {
	return s.launchCreatureParabolicSpline(motion, destX, destY, destZ, speedXY, speedZ, 0, true, false)
}

// launchCreatureParabolicSpline is the shared MoveJump /
// MoveKnockbackFrom core (MotionMaster.cpp:735-763, 785-824): a
// parabolic spline to xyz at horizontal speed speedXY with the
// vertical profile from speedZ. orientationFixed carries
// SetOrientationFixed (knockback only; MoveJump never sets it) onto
// the wire flags, jumping carries UNIT_STATE_JUMPING (MoveJump only;
// knockback leaves the ROAMING default). A relaunch mid-flight starts
// from the interpolated position (MoveSplineInit::Launch,
// MoveSplineInit.cpp:60-68), including the arc height.
func (s *Server) launchCreatureParabolicSpline(motion *creatureMotion, destX, destY, destZ, speedXY, speedZ float32, id uint32, orientationFixed, jumping bool) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	// MoveJump/MoveKnockbackFrom gate only on speedXY (MotionMaster.cpp:741,
	// :790) — no dead-owner gate; corpses jump/knock in C++.
	if speedXY < 0.01 {
		s.motionMu.Unlock()
		return false
	}
	// MoveSplineInit::Launch caps the velocity (capSplineVelocity); the
	// duration below must derive from the capped speed, like C++. The
	// parabolic amplitude stays a function of speedZ alone
	// (MotionMaster::MoveJump computes max_height from speedZ before
	// SetVelocity, so the cap never touches it).
	speedXY = capSplineVelocity(speedXY, motion.RunSpeed)
	now := time.Now()
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	dist := distance3D(fromX, fromY, fromZ, destX, destY, destZ)
	duration := splineDurationMs(float64(dist), speedXY)
	amplitude, verticalAccel := jumpParabolicParams(speedZ, duration)
	mapID, instanceID, rawGUID := motion.Map, motion.InstanceID, motion.GUID
	phase := motion.PhaseMask
	transportGUID := motion.TransportGUID
	motion.X, motion.Y, motion.Z = destX, destY, destZ
	motion.Moving = true
	motion.MoveEnds = now.Add(time.Duration(duration) * time.Millisecond)
	motion.MoveVelocity = speedXY
	if jumping {
		motion.JumpUntil = motion.MoveEnds
	}
	motion.ScriptMoveFromX, motion.ScriptMoveFromY, motion.ScriptMoveFromZ = fromX, fromY, fromZ
	motion.ScriptMoveFromKnown = true
	motion.ScriptMovePath = nil
	motion.ScriptMoveParabolicAmp = amplitude
	motion.ScriptMoveFalling = false
	motion.ScriptMoveType = movementGeneratorEffect
	motion.ScriptMoveExplicitSpeed = 0
	motion.ScriptMovePointID = id
	motion.ScriptMoveDestX = destX
	motion.ScriptMoveDestY = destY
	motion.ScriptMoveDestZ = destZ
	motion.ScriptFollowInformed = false
	motion.ScriptChaseTargetGUID = 0
	motion.ScriptChaseDist = 0
	motion.ScriptChaseAngle = 0
	motion.ScriptFollowTargetGUID = 0
	motion.ScriptFollowDist = 0
	motion.ScriptFollowAngle = 0
	// No orientation change on a jump/knockback spline (orientationFixed
	// only affects the wire flags), so turned is false; relocated reads
	// the 0.001 UpdatePosition threshold (Unit.cpp:13401-13404).
	relocated := unitRelocated(fromX, fromY, fromZ, destX, destY, destZ)
	onVehicle := motion.VehicleGUID != 0
	s.motionMu.Unlock()
	s.interruptCreatureMovementBasedAuras(motion, false, relocated, onVehicle)
	s.broadcastMonsterMoveJumpInInstance(mapID, instanceID, rawGUID, fromX, fromY, fromZ, destX, destY, destZ, duration, verticalAccel, phase, transportGUID, orientationFixed)
	return true
}

// computeFallTime is Movement::computeFallTime (MovementUtil.cpp:35-56):
// seconds to fall path_length under gravity (19.29110527,
// MovementUtil.cpp:23) with terminal velocity 60.148003 (7.0 with safe
// fall): sqrt(2*length/gravity) below the terminal length, linear at
// terminal velocity above it. A negative length falls in 0.
func computeFallTime(pathLength float32, safeFall bool) float32 {
	if pathLength < 0 {
		return 0
	}
	terminalVelocity := float32(60.148003)
	if safeFall {
		terminalVelocity = 7.0
	}
	terminalLength := terminalVelocity * terminalVelocity / (2 * jumpToGravity)
	terminalFallTime := terminalVelocity / jumpToGravity
	if pathLength >= terminalLength {
		return (pathLength-terminalLength)/terminalVelocity + terminalFallTime
	}
	return float32(math.Sqrt(float64(2 * pathLength / jumpToGravity)))
}

// computeFallElevation is Movement::computeFallElevation
// (MovementUtil.cpp:57-82): distance fallen after tPassed seconds from
// rest (start_velocity 0): accelerating at gravity until terminal time,
// then linear at terminal velocity.
func computeFallElevation(tPassed float32, safeFall bool) float32 {
	termVel := float32(60.148003)
	if safeFall {
		termVel = 7.0
	}
	terminalTime := termVel / jumpToGravity
	if tPassed > terminalTime {
		return termVel*(tPassed-terminalTime) + jumpToGravity*terminalTime*terminalTime*0.5
	}
	return tPassed * (tPassed * jumpToGravity * 0.5)
}

// unitCollisionHeight is the Unit::GetCollisionHeight twin
// (Unit.cpp:14122-14146) for a vehicle base (Unit::_ExitVehicle,
// Unit.cpp:13238): the base is a creature motion (the MoveFall
// display/scale fold — script scale while known, else the template
// base, plus the aura scale fold, floored at 0.01) or a player session
// (the sendPlayerCollisionHeight lookup). An unresolvable base falls
// back to the default collision height (Object.h:69) — the C++
// zero-height arm. The display/scale snapshot runs under motionMu;
// the aura and store reads run after the unlock (the MoveFall
// launchCreatureFallSpline auraMu-ordering precedent).
func (s *Server) unitCollisionHeight(mapID, instanceID uint32, baseGUID uint64) float32 {
	if s == nil || baseGUID == 0 {
		return terrainDefaultCollisionHeight
	}
	if base := s.findCreatureMotion(mapID, instanceID, baseGUID); base != nil {
		s.motionMu.Lock()
		nativeDisplayID, mountDisplayID := base.NativeDisplayID, base.Mount
		scale := base.BaseScale
		if base.ScriptScaleKnown {
			scale = base.ScriptScale
		}
		s.motionMu.Unlock()
		if scale <= 0 {
			scale = 1
		}
		if s.Data == nil {
			return terrainDefaultCollisionHeight
		}
		baseKey := creatureAuraKeyForMotion(base)
		mounted := s.creatureIsMounted(baseKey, base)
		effective := float64(scale) + float64(s.creatureAuraScaleSum(baseKey))/100
		if effective < 0.01 {
			effective = 0.01
		}
		if h, found, err := s.Data.CollisionHeight(mountDisplayID, nativeDisplayID, mounted, float32(effective)); err == nil && found {
			return h
		}
		return terrainDefaultCollisionHeight
	}
	if sess := s.findSessionByGUID(baseGUID); sess != nil && sess.player != nil {
		if h, found, err := playerCollisionHeightFor(sess); err == nil && found {
			return h
		}
	}
	return terrainDefaultCollisionHeight
}

// launchCreatureFallSpline launches the SetFall spline MotionMaster::MoveFall
// and Unit::_ExitVehicle share (MotionMaster.cpp:948-954, Unit.cpp:13238-13247):
// computeFallTime(drop) long with the 1ms minimum (MoveSpline.cpp:94-101,
// 145-149), informing (EFFECT, id) on landing. It carries no root, death or
// drop gate; MoveFall's own gates live in creatureMoveFall.
func (s *Server) launchCreatureFallSpline(motion *creatureMotion, destX, destY, destZ float32, id uint32) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	now := time.Now()
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	drop := fromZ - destZ
	duration := uint32(computeFallTime(drop, false) * 1000)
	if duration == 0 {
		duration = 1
	}
	mapID, instanceID, rawGUID := motion.Map, motion.InstanceID, motion.GUID
	phase := motion.PhaseMask
	transportGUID := motion.TransportGUID
	motion.X, motion.Y, motion.Z = destX, destY, destZ
	motion.Moving = true
	motion.MoveEnds = now.Add(time.Duration(duration) * time.Millisecond)
	motion.MoveVelocity = drop / (float32(duration) / 1000)
	motion.ScriptMoveFromX, motion.ScriptMoveFromY, motion.ScriptMoveFromZ = fromX, fromY, fromZ
	motion.ScriptMoveFromKnown = true
	motion.ScriptMovePath = nil
	motion.ScriptMoveParabolicAmp = 0
	motion.ScriptMoveFalling = true
	motion.ScriptMoveType = movementGeneratorEffect
	motion.ScriptMoveExplicitSpeed = 0
	motion.ScriptMovePointID = id
	motion.ScriptMoveDestX = destX
	motion.ScriptMoveDestY = destY
	motion.ScriptMoveDestZ = destZ
	motion.ScriptFollowInformed = false
	motion.ScriptChaseTargetGUID = 0
	motion.ScriptChaseDist = 0
	motion.ScriptChaseAngle = 0
	motion.ScriptFollowTargetGUID = 0
	motion.ScriptFollowDist = 0
	motion.ScriptFollowAngle = 0
	// A fall spline never turns; relocated reads the 0.001
	// UpdatePosition threshold (Unit.cpp:13401-13404) — the drop gate
	// above already guarantees it, but the strip rides the same test.
	relocated := unitRelocated(fromX, fromY, fromZ, destX, destY, destZ)
	onVehicle := motion.VehicleGUID != 0
	s.motionMu.Unlock()
	s.interruptCreatureMovementBasedAuras(motion, false, relocated, onVehicle)
	s.broadcastMonsterMoveFallInInstance(mapID, instanceID, rawGUID, fromX, fromY, fromZ, destX, destY, destZ, duration, phase, transportGUID)
	return true
}

// removeAllFollowers is Unit::RemoveAllFollowers (Unit.cpp:8890):
// every follower/chaser/formation member of a departing unit loses
// its target (AbstractFollower::SetTarget(nullptr)). C++ walks the
// global m_followingMe set; Go sweeps every motion map.
func (s *Server) removeAllFollowers(guid uint64) {
	if s == nil || guid == 0 {
		return
	}
	s.motionMu.Lock()
	for _, motions := range s.instanceCreatureMotion {
		for _, other := range motions {
			if other == nil {
				continue
			}
			if other.ScriptFollowTargetGUID == guid {
				other.ScriptFollowTargetGUID = 0
			}
			if other.ScriptChaseTargetGUID == guid {
				other.ScriptChaseTargetGUID = 0
			}
			if other.FormationLeadGUID == guid {
				other.FormationLeadGUID = 0
				other.FormationActive = false
			}
		}
	}
	s.motionMu.Unlock()
}

// scriptFollowTarget resolves a MoveFollow target to a live position:
// the sweep's player list first (with session orientation/reach),
// then any live session, then a creature motion — the
// aiThreatUnitPos resolution order, plus orientation for the near-point
// angle and the facing arm. ok=false means the target left the world
// (FollowMovementGenerator::Update returns false and the generator
// finalizes), so the caller clears the slot.
func (s *Server) scriptFollowTarget(motion *creatureMotion, players []playerPos, guid uint64) (x, y, z, orientation, reach float32, ok bool) {
	for i := range players {
		if players[i].GUID == guid && players[i].Sess != nil && players[i].Sess.player != nil {
			reach = players[i].Sess.player.CombatReach
			if reach <= 0 {
				reach = 1.5
			}
			return players[i].X, players[i].Y, players[i].Z, players[i].Sess.player.Orientation, reach, true
		}
	}
	if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil &&
		sess.player.Map == motion.Map && sess.player.InstanceID == motion.InstanceID {
		reach = sess.player.CombatReach
		if reach <= 0 {
			reach = 1.5
		}
		return sess.player.X, sess.player.Y, sess.player.Z, sess.player.Orientation, reach, true
	}
	if cm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); cm != nil {
		reach = cm.CombatReach
		if reach <= 0 {
			reach = 1.5
		}
		return cm.X, cm.Y, cm.Z, cm.Orientation, reach, true
	}
	return 0, 0, 0, 0, 0, false
}

// scriptFollowTargetWalking is the FollowMovementGenerator walk leg
// (FollowMovementGenerator.cpp:165, init.SetWalk(target->IsWalking())):
// a player target's WALKING bit from its last movement packet, a creature
// target's persistent motion.Walking. Unknown targets read as running.
func (s *Server) scriptFollowTargetWalking(motion *creatureMotion, players []playerPos, guid uint64) bool {
	for i := range players {
		if players[i].GUID == guid && players[i].Sess != nil {
			if mi, ok := players[i].Sess.lastMovementInfoSnapshot(); ok {
				return mi.Flags&movementWalking != 0
			}
			return false
		}
	}
	if sess := s.findSessionByGUID(guid); sess != nil {
		if mi, ok := sess.lastMovementInfoSnapshot(); ok {
			return mi.Flags&movementWalking != 0
		}
		return false
	}
	if cm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); cm != nil {
		return cm.Walking
	}
	return false
}

// stepScriptFollow is the FollowMovementGenerator::DoUpdate leg
// (FollowMovementGenerator.cpp:47-177) for the wander section: while
// the slot is armed the creature stands inside range + both reaches,
// repaths past range + FOLLOW_RANGE_TOLERANCE (1.0) to the near point
// (range + both reaches along the picked angle, facing the target's
// orientation), and clears the slot when the target leaves the world.
// It returns true when the leg owns the tick (launched, standing in
// range/tolerance, or failed launch) and false only when the slot was
// cleared, letting the tick fall through to wander/formation. The
// near point goes through CalculatePath (pet-owner forceDestination,
// NOPATH stop); MovePositionToFirstCollision is unmodeled (the near
// point is the plain polar offset). The in-range MovementInform
// (FOLLOW_MOTION_TYPE, event 28) fires once per follow assignment
// (ScriptFollowInformed latch) in the standing branch below.
func (s *Server) stepScriptFollow(ctx context.Context, motion *creatureMotion, players []playerPos, now time.Time) bool {
	if s == nil || motion == nil {
		return false
	}
	targetGUID := motion.ScriptFollowTargetGUID
	tx, ty, tz, tOrient, tReach, ok := s.scriptFollowTarget(motion, players, targetGUID)
	if !ok {
		motion.ScriptFollowTargetGUID = 0
		motion.ScriptFollowDist = 0
		motion.ScriptFollowAngle = 0
		return false
	}
	ownerReach := motion.CombatReach
	if ownerReach <= 0 {
		ownerReach = 1.5
	}
	reachSum := ownerReach + tReach
	dist := float32(distance3D(motion.X, motion.Y, motion.Z, tx, ty, tz))
	// FollowMovementGenerator::Update (FollowMovementGenerator.cpp:83-91):
	// while movement is prevented (UNIT_STATE_NOT_MOVE — root, stun,
	// distracted — or a casting lock,
	// Creature::IsMovementPreventedByCasting), the follower stops and
	// the last-target stamp resets, so recovery re-paths at once
	// instead of waiting for the target to move. The predicate is the
	// shared launch-gate twin scriptMoveBlockedByState; the DIED leg
	// rides the tick's Health gate, as on the launch path. The _path
	// reset is vacuous — Go builds a fresh PathGenerator per re-path.
	if s.scriptMoveBlockedByState(motion, now) {
		if motion.Moving {
			s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.PhaseMask, motion.TransportGUID)
			motion.Moving = false
			motion.MoveEnds = time.Time{}
		}
		motion.FollowLastTargetKnown = false
		return true
	}
	// The owner's current relative bearing as seen from the target
	// (target->GetRelativeAngle(owner), Position.h:136-139); the
	// inform check below and the re-path destination share it.
	curRel := normalizeScriptAngle(float32(math.Atan2(float64(motion.Y-ty), float64(motion.X-tx))) - tOrient)
	// FollowMovementGenerator::PositionOkay (FollowMovementGenerator.cpp:48-55)
	// gates the inform arm on range WITHOUT tolerance and on the angle:
	// dist <= reachSum + range and the bearing inside the ChaseAngle
	// tolerance (pi/4) of ScriptFollowAngle. The +1.0
	// FOLLOW_RANGE_TOLERANCE (FollowMovementGenerator.h:31) belongs only
	// to the re-path gate below (:115-117), never to the inform check.
	if dist <= reachSum+motion.ScriptFollowDist && scriptAngleOkay(curRel, motion.ScriptFollowAngle) {
		// FollowMovementGenerator::Update (FollowMovementGenerator.cpp:96-104):
		// in range on the check timer, once per generator
		// (INFORM_ENABLED clears after the first inform) — the arm also
		// drops the path and stops moving, so a follower entering range
		// mid-spline halts instead of riding to the near point.
		// AI()->MovementInform(FOLLOW_MOTION_TYPE, target GUID
		// counter), Eluna CREATURE_EVENT_ON_MOVEMENT_INFORM (28).
		// The Go check runs every tick, so ScriptFollowInformed is
		// the INFORM_ENABLED twin; MoveFollow clears it on
		// assignment. The spline-finalize inform (:110-116) is the
		// same single inform.
		if !motion.ScriptFollowInformed {
			motion.ScriptFollowInformed = true
			motion.FollowLastTargetKnown = false
			s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorFollow), uint32(targetGUID))
		}
		if motion.Moving {
			s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.PhaseMask, motion.TransportGUID)
			motion.Moving = false
			motion.MoveEnds = time.Time{}
		}
		return true
	}
	// FollowMovementGenerator::Update (FollowMovementGenerator.cpp:115):
	// the re-path block runs only when the target moved at all — the
	// exact-equality test on the last target position, no distance
	// threshold — so a stationary target leaves the in-flight spline
	// untouched instead of recalculating and re-broadcasting it every
	// tick. The stamp lands before the path attempt, as in C++ (the
	// position is recorded when the test passes, ahead of the inner
	// gate and the CalculatePath call); the inner gate just below
	// (:117) then decides whether a moved target actually re-paths.
	if motion.FollowLastTargetKnown && tx == motion.FollowLastTX && ty == motion.FollowLastTY && tz == motion.FollowLastTZ {
		return true
	}
	motion.FollowLastTX, motion.FollowLastTY, motion.FollowLastTZ = tx, ty, tz
	motion.FollowLastTargetKnown = true
	// FollowMovementGenerator::Update (FollowMovementGenerator.cpp:115-117):
	// the re-path block runs only when the owner still has a spline in
	// flight (UNIT_STATE_FOLLOW_MOVE) or the target sits outside range +
	// FOLLOW_RANGE_TOLERANCE — inside the band with no spline in flight
	// the owner stands, even though the target moved.
	if !(motion.Moving && now.Before(motion.MoveEnds)) && dist <= reachSum+motion.ScriptFollowDist+1.0 {
		return true
	}
	curRel = normalizeScriptAngle(float32(math.Atan2(float64(motion.Y-ty), float64(motion.X-tx))) - tOrient)
	tAngle := scriptFollowAngle(curRel, motion.ScriptFollowAngle)
	absAngle := normalizeScriptAngle(tOrient + tAngle)
	radius := reachSum + motion.ScriptFollowDist
	destX := tx + radius*float32(math.Cos(float64(absAngle)))
	destY := ty + radius*float32(math.Sin(float64(absAngle)))
	// FollowMovementGenerator.cpp:165: SetWalk(target->IsWalking()) —
	// the follow spline runs at walk speed when the target walks.
	targetWalking := s.scriptFollowTargetWalking(motion, players, targetGUID)
	speed := creatureSplineVelocityExplicit(motion, targetWalking)
	if speed < 0.001 {
		return true
	}
	// FollowMovementGenerator::Update (FollowMovementGenerator
	// .cpp:140-164): pets following their owner may "cheat" on
	// pathfinding — the owner-follow passes allowShortcut as
	// CalculatePath's forceDestination — and a failed path or
	// NOPATH stops the creature with no spline (:157-161). The
	// hover Z leg (:141-142) rides inside CalculatePath.
	// motionIsPet is the Unit::IsPet twin (PetID != 0, set only by
	// registerPetMotion): guardians and temp summons carry an
	// owner but are not pets, and C++ gates the cheat on ToPet().
	allowShortcut := motionIsPet(motion) && targetGUID == motion.OwnerGUID
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	ok = path.CalculatePath(destX, destY, tz, allowShortcut)
	points := path.PathPoints()
	if !ok || path.PathType()&pathfindNopath != 0 || len(points) == 0 {
		if motion.Moving {
			s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.PhaseMask, motion.TransportGUID)
			motion.Moving = false
			motion.MoveEnds = time.Time{}
		}
		return true
	}
	if !s.launchCreaturePolySpline(motion, points, targetWalking, movementGeneratorFollow, tOrient, true, speed, now, 0) {
		return true
	}
	return true
}

// creatureMovementType is Unit::GetMotionMaster()->
// GetCurrentMovementGeneratorType (UnitMethods.h:1438-1444) for
// creatures. Go has no generator stack, so the type is derived: a
// script spline in flight reports its stamped type, then the live
// engine legs in C++ precedence order (evade home, fleeing, confused,
// script chase/follow slots, combat pursuit, formation, distract hold, waypoint patrol, random
// wander), else IDLE. The derivation reads the same flags the tick
// itself consults, so it cannot disagree with what the creature is
// visibly doing; the one gap is a script spline overwritten mid-flight
// by a newer script launch, whose stamped type then wins.
func (s *Server) creatureMovementType(motion *creatureMotion) uint32 {
	if s == nil || motion == nil {
		return movementGeneratorIdle
	}
	now := time.Now()
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	if motion.Moving && now.Before(motion.MoveEnds) && motion.ScriptMoveType != 0 {
		return motion.ScriptMoveType
	}
	switch {
	case motion.Evading:
		return movementGeneratorHome
	case motion.Fleeing:
		return movementGeneratorFleeing
	case !motion.FleeingUntil.IsZero() && now.Before(motion.FleeingUntil):
		return movementGeneratorTimedFleeing
	case motion.Confused:
		return movementGeneratorConfused
	case motion.ScriptChaseTargetGUID != 0:
		return movementGeneratorChase
	case motion.InCombat && motion.TargetGUID != 0:
		return movementGeneratorChase
	case motion.ScriptFollowTargetGUID != 0:
		return movementGeneratorFollow
	case motion.FormationActive:
		return movementGeneratorFormation
	case motion.FormationIdle:
		return movementGeneratorIdle
	case !motion.DistractedUntil.IsZero() && now.Before(motion.DistractedUntil):
		return movementGeneratorDistract
	case !motion.RotateUntil.IsZero() && now.Before(motion.RotateUntil):
		return movementGeneratorRotate
	case motion.MoveType == 2 && len(motion.Points) > 0:
		return movementGeneratorWaypoint
	case motion.MoveType == 1:
		return movementGeneratorRandom
	default:
		return movementGeneratorIdle
	}
}

// creatureFleeToGetAssistance is Creature::DoFleeToGetAssistance
// (Creature.cpp:1031-1052): no victim or a SPELL_AURA_PREVENTS_FLEEING
// aura returns; otherwise, when CONFIG_CREATURE_FAMILY_FLEE_ASSISTANCE_RADIUS
// (default 30.0, World.cpp:1116) is positive, the nearest creature
// passing NearestAssistCreatureInCreatureRangeCheck (GridNotifiers.h:
// not self, CanAssistTo(caller, victim) with checkfaction=true,
// absolute 3D range with the shrinking-range nearest rule, caller-to-
// candidate LOS) is sought, SetNoSearchAssistance(true) is set whether
// or not one is found, and the creature either flees untimed
// (SetControlled FLEEING, the startCreatureFlee duration-0 leg) or
// seeks the ally (MoveSeekAssistance, the startCreatureSeekAssistance
// leg). The victim resolves before any motion lock (sessionsMu is
// never taken under motionMu); the search itself holds motionMu like
// callCreatureAssistance does. DELTAS: the grid visit becomes a motion
// map sweep (same-map/instance only, as in C++); the delayed
// CallAssistance funnel is creature-capable since the S5 gather/fire
// fix, so a creature victim's seek arrival clears the no-call latch,
// distracts, and engages assistants through that funnel.
func (s *Server) creatureFleeToGetAssistance(ctx context.Context, caller *creatureMotion) {
	if s == nil || caller == nil {
		return
	}
	var victimGUID uint64
	if caller.ThreatMgr != nil {
		victimGUID = caller.ThreatMgr.GetCurrentVictim()
	}
	if victimGUID == 0 {
		victimGUID = caller.TargetGUID
	}
	if victimGUID == 0 {
		return
	}
	if s.creatureHasAuraType(creatureAuraKeyForMotion(caller), spellAuraPreventsFleeing) {
		return
	}
	radius := s.Config.CreatureFamilyFleeAssistanceRadius
	if radius <= 0 {
		return
	}
	// Victim party + position, resolved before motionMu.
	var victimX, victimY float32
	var enemy assistParty
	if sess := s.findSessionByGUID(victimGUID); sess != nil && sess.player != nil && sess.player.Map == caller.Map && sess.player.InstanceID == caller.InstanceID {
		victimX, victimY = sess.player.X, sess.player.Y
		enemy = assistParty{ok: true, isPlayer: true, pos: playerPosForAssist(sess)}
	} else if victim := s.findCreatureMotion(caller.Map, caller.InstanceID, victimGUID); victim != nil {
		s.motionMu.Lock()
		victimX, victimY, enemy = victim.X, victim.Y, assistParty{ok: true, faction: victim.Faction, evading: victim.Evading}
		s.motionMu.Unlock()
	} else {
		return
	}
	s.motionMu.Lock()
	live := s.findCreatureMotionLocked(caller.Map, caller.InstanceID, caller.GUID)
	if live == nil {
		s.motionMu.Unlock()
		return
	}
	live.AlreadySearchedAssistance = true
	friend := assistParty{ok: true, faction: live.Faction, evading: live.Evading}
	bestDist := float32(radius)
	var allyX, allyY, allyZ float32
	found := false
	for guid, a := range s.motionMapLocked(live.Map, live.InstanceID) {
		if guid == live.GUID || a == nil {
			continue
		}
		if !s.creatureCanAssistTo(a.Faction, !creatureIsSightAggressive(a), a.Health, a.Evading, a.InCombat, a.UnitFlags, a.FlagsExtra, a.OwnerGUID, a.CharmerGUID, friend, enemy, true) {
			continue
		}
		// IsWithinDistInMap's InSamePhase leg (Object.cpp:1240): an ally
		// phased away from the caller is never sought. Field masks only
		// (the 261 override store is auraMu-guarded; this sweep holds
		// motionMu), unset masks read PHASEMASK_NORMAL.
		callerPhase, allyPhase := live.PhaseMask, a.PhaseMask
		if callerPhase == 0 && !live.PhaseMaskKnown {
			callerPhase = 1
		}
		if allyPhase == 0 && !a.PhaseMaskKnown {
			allyPhase = 1
		}
		if callerPhase&allyPhase == 0 {
			continue
		}
		d := float32(distance3D(live.X, live.Y, live.Z, a.X, a.Y, a.Z))
		if d > bestDist {
			continue
		}
		if !s.hasLineOfSight(live.Map, live.X, live.Y, live.Z, a.X, a.Y, a.Z) {
			continue
		}
		bestDist, allyX, allyY, allyZ, found = d, a.X, a.Y, a.Z, true
	}
	s.motionMu.Unlock()
	if !found {
		s.startCreatureFlee(live, victimX, victimY, victimGUID, 0)
		return
	}
	s.startCreatureSeekAssistance(ctx, live, allyX, allyY, allyZ)
}

// startCreatureSeekAssistance is MotionMaster::MoveSeekAssistance
// (MotionMaster.cpp:957-970): AttackStop, CastStop, and the
// AssistanceMovementGenerator spline to the ally's position. The
// AttackStop twin is the step tick's Moving-block early return (no
// pursuit or melee while the spline is in flight). C++'s
// SetReactState(REACT_PASSIVE) is deliberately NOT mirrored: Go's
// passive tick arm zeroes TargetGUID, which would break the arrival
// CallAssistance (Go's funnel resolves the victim from live TargetGUID
// at fire time). The arrival arm runs from the step tick's Moving
// blocks via finishCreatureSeekAssistance.
func (s *Server) startCreatureSeekAssistance(ctx context.Context, motion *creatureMotion, x, y, z float32) {
	if s == nil || motion == nil {
		return
	}
	s.castStopCreature(motion)
	s.motionMu.Lock()
	s.creatureDoNotReacquireSpellFocusTarget(motion)
	alive := motion.Health > 0
	s.motionMu.Unlock()
	if alive {
		s.launchCreatureSeekAssistance(ctx, motion, x, y, z)
	}
}

// launchCreatureSeekAssistance is PointMovementGenerator::DoInitialize for the
// assistance generator (PointMovementGenerator.cpp:47-79, generatePath true):
// a NOT_MOVE or casting owner stops and retries from retryPendingScriptMove.
func (s *Server) launchCreatureSeekAssistance(ctx context.Context, motion *creatureMotion, x, y, z float32) {
	now := time.Now()
	notMoveAura := s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion))
	s.motionMu.Lock()
	clearPendingScriptMove(motion)
	if scriptMoveBlockedFields(motion, now, notMoveAura) {
		motion.PendingScriptMove, motion.PendingScriptMoveType = true, movementGeneratorAssistance
		motion.PendingScriptMoveDestX, motion.PendingScriptMoveDestY, motion.PendingScriptMoveDestZ = x, y, z
		s.motionMu.Unlock()
		s.stopCreatureSpline(motion)
		return
	}
	motion.SeekAssistPending = true
	speed := creatureSplineVelocity(motion, false)
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	s.motionMu.Unlock()
	if speed < 0.001 {
		s.finishCreatureSeekAssistance(ctx, motion, now)
		return
	}
	path := NewPathGenerator(s, newCreaturePathSource(s, motion))
	ok := path.CalculatePath(x, y, z, false)
	points := path.PathPoints()
	if !ok || path.PathType()&pathfindNopath != 0 || len(points) < 2 {
		points = []pathVec{{fromX, fromY, fromZ}, {x, y, z}}
	}
	s.launchCreaturePolySpline(motion, points, false, movementGeneratorAssistance, 0, false, speed, now, 0)
	s.formationLeaderStartedMoving(ctx, motion, now)
}

// finishCreatureSeekAssistance is AssistanceMovementGenerator::Finalize
// (PointMovementGenerator.cpp:183-197): SetNoCallAssistance(false),
// CallAssistance(), and, while alive, the
// MoveSeekAssistanceDistract hold (CONFIG_CREATURE_FAMILY_ASSISTANCE_DELAY,
// the DistractedUntil twin). Idempotent: it clears the pending flag
// first, so a second Moving block in the same tick is a no-op. The
// caller holds no motionMu (the step tick path never does).
func (s *Server) finishCreatureSeekAssistance(ctx context.Context, motion *creatureMotion, at time.Time) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	if !motion.SeekAssistPending {
		s.motionMu.Unlock()
		return
	}
	motion.SeekAssistPending = false
	motion.AlreadyCallAssistance = false
	motion.NoCallAssistance = false
	alive := motion.Health > 0
	delayMs := s.Config.CreatureFamilyAssistanceDelay
	if alive {
		motion.DistractedUntil = at.Add(time.Duration(delayMs) * time.Millisecond)
		motion.DistractedFromAssist = true
	}
	s.motionMu.Unlock()
	s.callCreatureAssistance(ctx, motion)
	if alive {
		// AssistanceDistractMovementGenerator inherits
		// DistractMovementGenerator::Initialize (IdleMovementGenerator
		// .cpp:168-169): distracted creatures stand up if not standing —
		// the assist-distract install stands up too
		// (MotionMaster::MoveSeekAssistanceDistract,
		// MotionMaster.cpp:972-977, from
		// AssistanceMovementGenerator::Finalize,
		// PointMovementGenerator.cpp:183-197; Initialize runs on the
		// next MotionMaster update, MotionMaster.cpp:306-309, after
		// CallAssistance).
		s.standCreatureMotionUp(motion)
	}
}

// clearCreatureVisualTarget is the engine half of Creature::SetTarget
// (Creature.cpp:3221-3226): Unit::CombatStop (Unit.cpp:5774) and the
// setDeathState death arm (Creature.cpp:2094) clear the visual target
// (UNIT_FIELD_TARGET) — dead/evaded mobs must not keep a stare target.
// Script arms own the sets via the SetTarget bridge; the engine owns the
// clears, ahead of the JustDied/Reset script hooks like C++. Broadcasts
// the empty field so clients drop the stare; silent when no script ever
// set it.
func (s *Server) clearCreatureVisualTarget(motion *creatureMotion) {
	s.motionMu.Lock()
	known := motion.ScriptTargetKnown
	// SetTarget(Empty) under a live spell focus only clears the saved
	// focus target; the visual field keeps the focus target until the
	// re-acquire restores the empty value (Creature.cpp:3223-3224). A
	// dead creature never focuses, so the death clear always writes.
	if !creatureSetTargetLocked(motion, 0) {
		s.motionMu.Unlock()
		return
	}
	motion.ScriptTargetKnown = false
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	s.motionMu.Unlock()
	if known {
		s.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid,
			map[int]uint32{unitFieldTarget: 0, unitFieldTarget + 1: 0})
	}
}

// Creature::SetSpawnHealth (Creature.cpp:1819-1834) as called from
// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:139-151):
// health and mana return to spawn values when the evade walk reaches home,
// ahead of JustReachedHome — never at evade start. The c.curhealth leg is
// already folded into MaxHealth by the sweep (motion.Health/MaxHealth seed
// from the c.curhealth row); mana restores to MaxMana, the c.curmana leg
// having no separate Go bank. _regenerateHealthLock (motion.RegenHealthDisabled)
// skips the restore outright. LoadCreaturesAddon, called beside it in
// DoFinalize, re-applies the addon auras via reapplyCreatureAddonAuras.
func (s *Server) restoreCreatureSpawnHealth(motion *creatureMotion) {
	if motion == nil || motion.RegenHealthDisabled {
		return
	}
	motion.Health = motion.MaxHealth
	motion.Mana = motion.MaxMana
	motion.Powers[0] = motion.MaxPowers[0]
	if s != nil {
		s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{
			unitFieldHealth: motion.MaxHealth,
			unitFieldPower1: motion.MaxMana,
		})
	}
}

// reapplyCreatureAddonAuras is the auras leg of Creature::LoadCreaturesAddon
// (Creature.cpp:2624-2703): the creature_addon / creature_template_addon
// `auras` list (space-separated spell ids, GetCreatureAddon precedence,
// Creature.cpp:2611-2621 — the guid row wins, the template row fills a
// missing guid row, and a row-less creature falls back to its template
// row) is re-applied to the creature itself, skipping spells with no
// DBC data (the sSpellMgr->GetSpellInfo null leg, Creature.cpp:2686-2689)
// and spells already present (the HasAura skip, Creature.cpp:2694-2695).
// Each aura lands through the direct Unit::AddAura path
// (serverApplyAuraToCreatureTarget with allowEvading: a direct AddAura
// carries no cast, so the cast-target evade gate does not apply — C++
// runs this leg inside _EnterEvadeMode while IsInEvadeMode() is true,
// CreatureAI.cpp:308), with the DBC duration at the creature's level
// (SpellInfo::GetDuration; a non-positive duration means permanent,
// matching the apply path's durationMs==0 arm). Only the auras leg is
// carried: mount/bytes1/bytes2/emote/visibility/path_id already ride
// the spawn-query COALESCE + motion fields + the per-sweep re-affirm,
// so re-applying them here would be a no-op; the script-override reset
// (Known latches surviving an evade where C++ resets them) stays a
// documented residual. Called at every Go twin of a C++
// LoadCreaturesAddon site with a live motion: Home finalize
// (HomeMovementGenerator.cpp:148), evade start (CreatureAI.cpp:308),
// respawn (Creature.cpp:2152). Never called with motionMu held:
// serverApplyAuraToCreatureTarget takes it via findCreatureMotion.
func (s *Server) reapplyCreatureAddonAuras(ctx context.Context, motion *creatureMotion) {
	if s == nil || motion == nil || s.WorldStore == nil || s.WorldStore.DB == nil || s.Data == nil {
		return
	}
	lowGUID := uint32(motion.GUID & 0xFFFFFF)
	var auras string
	// GetCreatureAddon (Creature.cpp:2611-2621) is whole-row: a guid row
	// wins entirely, even with no auras — the template row fills only a
	// missing guid row, never an aura-less one.
	if err := s.WorldStore.DB.QueryRowContext(context.Background(),
		`SELECT COALESCE(auras, '') FROM creature_addon WHERE guid = ?`, lowGUID).Scan(&auras); err != nil {
		if motion.Entry == 0 {
			return
		}
		if err := s.WorldStore.DB.QueryRowContext(context.Background(),
			`SELECT COALESCE(auras, '') FROM creature_template_addon WHERE entry = ?`, motion.Entry).Scan(&auras); err != nil || auras == "" {
			return
		}
	} else if auras == "" {
		return
	}
	lvl := motion.Level
	if lvl == 0 {
		lvl = 80
	}
	for _, field := range strings.Fields(auras) {
		spellID, err := strconv.ParseUint(field, 10, 32)
		if err != nil || spellID == 0 {
			continue
		}
		if s.creatureSpellTargetHasAura(motion, motion.GUID, uint32(spellID)) {
			continue
		}
		spell, found, err := s.Data.Spell(uint32(spellID))
		if err != nil || !found {
			continue
		}
		var durationMs uint32
		if spell.DurationIndex > 0 {
			if dur, ok, derr := s.Data.SpellDuration(spell.DurationIndex, uint32(lvl)); derr == nil && ok && dur > 0 {
				durationMs = uint32(dur)
			}
		}
		s.serverApplyAuraToCreatureTarget(ctx, motion, spell, durationMs, motion.GUID, nil, false, nil, 0, false, true)
	}
}

func (s *Server) triggerCreatureEvade(ctx context.Context, motion *creatureMotion, now time.Time) {
	if motion == nil {
		return
	}
	// SmartAI::EnterEvadeMode (SmartAI.cpp:412-416): with _evadeDisabled
	// the SmartAI override fires SMART_EVENT_EVADE and returns before
	// _EnterEvadeMode — no combat stop, no threat clear, no health
	// restore, no home move, no UNIT_STATE_EVADE. The creature keeps
	// fighting; the script's EVADE event is the only observable arm.
	// The check precedes the already-evading guard exactly as in C++
	// (the IsInEvadeMode check lives inside _EnterEvadeMode, which
	// this branch never reaches), so a trigger on a disabled creature
	// re-fires the event at the trigger's own cadence, as C++ does.
	if motion.EvadeDisabled {
		s.smartProcessEvents(ctx, motion, smartEventEvade, 0, 0, 0)
		return
	}
	// CreatureAI::_EnterEvadeMode (CreatureAI.cpp:294-298) no-ops on a
	// creature already in evade mode (IsInEvadeMode / UNIT_STATE_EVADE):
	// a re-entrant EnterEvadeMode — a Lua ev2 relay back to a creature
	// already evading, or a repeated leash tick — is a no-op, not a
	// second Reset + home relaunch.
	if motion.Evading {
		return
	}
	// CreatureAI::EnterEvadeMode (CreatureAI.cpp:214-236) sets the evade
	// state (AddUnitState UNIT_STATE_EVADE) before Reset() runs, so a
	// script override's relay reads the flag set. Go fires the Lua
	// OnReset/OnLeaveCombat hooks ahead of the base evade, so the flag
	// must be set before them: a two-way relay (muru/entropius,
	// boss_muru.cpp:255-259) otherwise recurses with Evading still
	// false throughout. A vetoed evade clears the flag again below.
	motion.Evading = true
	wasInCombat := motion.InCombat
	// Eluna::EnterEvadeMode (CreatureHooks.cpp:202) calls On_Reset first —
	// CREATURE_EVENT_ON_RESET, event 23, a void hook (START_HOOK at
	// CreatureHooks.cpp:277), return discarded — then fires
	// CREATURE_EVENT_ON_LEAVE_COMBAT (event 2) ahead of
	// ScriptedAI::EnterEvadeMode(). A Lua handler returning boolean true
	// vetoes the whole base evade — threat clear, move home, and reset are
	// all skipped, so the creature keeps its combat state. No motion lock
	// is held on this path, so the hooks run inline.
	if wasInCombat {
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReset)
		if s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnLeaveCombat) {
			// The evade was vetoed: the base evade never ran, so the
			// flag set above is rolled back.
			motion.Evading = false
			return
		}
	}
	// CreatureAI::_EnterEvadeMode (CreatureAI.cpp:300-312): the reset
	// clears the cannot-reach flag (SetCannotReachTarget(false), :312).
	// The clear sits after the veto above: a vetoed evade never ran the
	// C++ reset, so the flag survives it, as in C++. Evade finalizes the
	// waypoint generator, so a deferred-arrival latch from the abandoned
	// leg clears with it (a vetoed evade never reaches here).
	motion.CannotReachTarget = false
	motion.WaypointInterrupted = false
	motion.CannotReachSince = time.Time{}
	// CreatureAI::_EnterEvadeMode (CreatureAI.cpp:313): the evade cancels
	// the delayed spell-focus re-target outright
	// (DoNotReacquireSpellFocusTarget, Creature.cpp:3352-3356) — a creature
	// that was mid-cast when it evaded must not re-acquire the focus after
	// the 1s delay tail. Placed after the SetCannotReachTarget leg (:312)
	// and ahead of the SetTarget leg (:314), matching C++ order. No-op
	// without a live focus.
	s.creatureDoNotReacquireSpellFocusTarget(motion)
	if motion.ThreatMgr != nil {
		motion.ThreatMgr.ClearThreat()
	}
	stopPkt := buildAttackStop(motion.GUID, motion.TargetGUID, false)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
	s.broadcastThreatClearInInstance(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.GUID, motion.PhaseMask)
	// ThreatManager::RemoveMeFromThreatLists (ThreatManager.cpp:690-697):
	// evade drops the creature from everyone else's threat table too, so no
	// stale entry keeps another creature hunting an evaded/reset target.
	// The own-table half (ClearAllThreat, ThreatManager.cpp:483-492) is the
	// ClearThreat + SMSG_THREAT_CLEAR broadcast above.
	s.removeThreatVictimFromAllLists(motion.Map, motion.InstanceID, motion.GUID)
	// Unit::CombatStop (Unit.cpp:5774) -> Creature::SetTarget
	// (Creature.cpp:3221): combat stop clears the visual target
	// (UNIT_FIELD_TARGET), not just the threat victim — an evaded mob
	// must not keep a stare target. The victim half rides
	// motion.TargetGUID = 0 below.
	s.clearCreatureVisualTarget(motion)
	if motion.BossAI != nil {
		s.clearInstanceEncounter(motion)
		motion.BossAI.OnEvade(ctx, s, motion)
		// BossAI::_DespawnAtEvade (ScriptedCreature.cpp:596-617): the AI
		// removed the creature from the world (despawnAtEvade) instead of
		// evading home — the evade-home return below does not run.
		if s.findCreatureMotion(motion.Map, motion.InstanceID, motion.GUID) == nil {
			return
		}
		// BossAI::_Reset (ScriptedCreature.cpp:499-510): the native reset
		// clears the combat-pulse delay (SetCombatPulseDelay(0)) — the
		// 5s pulse armed by _JustEngagedWith must not survive the evade.
		// The NOT_STARTED half needs a boss-ID model Go has none of (no
		// BossID on motion/BossAI; Lua bosses set their own state in ev2).
		motion.CombatPulseDelaySecs = 0
		motion.CombatPulseTimer = 0
	}
	motion.InCombat = false
	motion.TargetGUID = 0
	// BossAI::_Reset (ScriptedCreature.cpp:499-510): the native reset
	// restores the default loot mode — the engine arm, not the script's:
	// Eluna fires the Lua On_Reset (event 23) ahead of this, and the
	// _Reset arm runs after it, so a script Reset that set a mode is
	// still restored to default here. Only boss scripts mutate LootMode
	// in-tree (shattered executioner HM modes, XT-002, Sartharion,
	// Flame Leviathan, Yogg-Saron, Vezax), so the unconditional restore
	// is a no-op for every other creature.
	motion.LootMode = lootModeDefault
	// BossAI::_Reset (ScriptedCreature.cpp:505): summons.DespawnAll —
	// the boss's temp summons despawn on evade, not just on death.
	s.despawnBossSummons(ctx, motion)
	// MotionMaster::Clear (the MoveTargetedHome twin, MotionMaster.cpp:551):
	// evade drops the ACTIVE chase/follow slots with the engagement.
	motion.ScriptChaseTargetGUID = 0
	motion.ScriptChaseDist = 0
	motion.ScriptChaseAngle = 0
	motion.ScriptFollowTargetGUID = 0
	motion.ScriptFollowDist = 0
	motion.ScriptFollowAngle = 0
	// ChaseMovementGenerator::Initialize (ChaseMovementGenerator.cpp:79-85)
	// sets INFORM_ENABLED on every install; the generator dies with the
	// slot, so the arrival latches reset with it.
	motion.ChaseInformed = false
	motion.ChaseArrived = false
	// MotionMaster::Clear (DirectClear, MotionMaster.cpp:431-445) finalizes
	// every generator, including a HIGHEST flee generator
	// (FleeingMovementGenerator<Creature>::DoFinalize, :123-135) — and
	// CreatureAI::_EnterEvadeMode removes the fear aura first
	// (CreatureAI.cpp:304), which ends SetFeared. Go's evade already
	// clears the auras but never reconciled the flee state, so an
	// evade-while-feared kept re-launching flee legs from the tick's
	// flee arm ahead of the evade-home finalize, and Evading never
	// cleared.
	s.clearCreatureFleeState(motion)
	// The same Clear finalizes a confused generator
	// (ConfusedMovementGenerator<Creature>::DoFinalize, :159-163):
	// an evade-while-confused kept the latch and UNIT_FLAG_CONFUSED
	// and the tick kept launching confused hops ahead of the
	// evade-home finalize, the flee twin's bug in confused form.
	s.clearCreatureConfusedState(motion)
	// The same Clear drops a deferred Point/Home launch: the generator
	// it belonged to is gone, so the tick must not retry or finalize it
	// after the evade (the escort-return arm below may record a fresh
	// one of its own).
	clearPendingScriptMove(motion)
	// MotionMaster::Clear drops the default-slot generators too: a
	// PAUSE_MOVEMENT (127) timer-0 latch dies with them — a waypoint or
	// random generator re-added after the evade starts unpaused. The
	// timed leg needs no clear (its Until expires on its own).
	motion.MovementPaused = false
	motion.MovementPausedUntil = time.Time{}
	// MotionMaster::Clear drops the default-slot generators too: a
	// rotating creature evades home without rotating (no MovementInform —
	// the evade Reset arm re-arms the fight from scratch).
	motion.RotateUntil = time.Time{}
	// Unit::AttackStop (Unit.cpp:5783): combat stop resets the assistance
	// flag, and the pending AssistDelayEvent dies with the engagement.
	// A Lua Reset arm that set the no-call latch survives: C++ AI Reset
	// runs after CombatStop, while Go fires Lua event 23 ahead of this
	// clear, so the sticky latch (motion.NoCallAssistance) holds the
	// flag across evade exactly as a post-stop Reset would.
	if !motion.NoCallAssistance {
		motion.AlreadyCallAssistance = false
	}
	motion.AssistAt = time.Time{}
	motion.AssistVictim = 0
	motion.Assistants = nil
	motion.AssistQueue = nil
	// CombatAI::Reset (CombatAI.cpp:64-67): evade clears the AI event
	// schedule; the next engage re-arms it via the JustEngagedWith pre-arm.
	motion.SpellEventTimes = nil
	// CreatureAI::_EnterEvadeMode -> GetSpellHistory()->ResetAllCooldowns
	// (CreatureAI.cpp:315): evade clears the creature spell-history
	// cooldowns started by recordCreatureSpellCooldown.
	motion.SpellCooldowns = nil
	motion.SpellCategoryCooldowns = nil
	motion.SpellCooldownCategories = nil
	motion.SpellCooldownCategoryEnds = nil
	// CreatureAI::_EnterEvadeMode -> Unit::CombatStop(true) interrupts a
	// non-melee cast in flight (Unit.cpp:5809-5812), so the cast-state
	// gate clears with the event schedule. The interrupt runs through
	// InterruptNonMeleeSpells -> Spell::cancel, so a deferral arm or a
	// live channel also broadcasts its cancel packets here (the
	// channel stamp clears with the arm — C++ drops the channeled
	// current spell, it does not survive evade).
	interrupted := s.interruptCreatureNonMeleeCasts(motion)
	if len(interrupted) == 0 {
		motion.CastingUntil = time.Time{}
		s.cancelPendingCreatureCast(motion)
	}
	for _, arm := range interrupted {
		s.sendCreatureInterruptPackets(motion, arm)
	}
	// Creature::SetSpawnHealth runs at home ARRIVAL, not here: _EnterEvadeMode
	// (CreatureAI.cpp:294-316) restores neither health nor mana — the restore
	// rides HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:139-151),
	// ahead of JustReachedHome. A creature mid-walk keeps its damaged health
	// (and spent mana) until it reaches home; restoreCreatureSpawnHealth runs
	// at the three finalize sites below.
	// CreatureAI::_EnterEvadeMode (CreatureAI.cpp:311): the leash's
	// last-damaged timer resets with the evade.
	motion.LastDamaged = time.Time{}
	// Unit::Attack (Unit.cpp:5743-5744) re-delays the offhand swing by 50%
	// of the unhasted base attack time on every re-engage, so the offhand stamp
	// resets with the evade — otherwise a re-engaged dual-wielder would
	// swing offhand immediately on a stale stamp.
	motion.LastOffhandAttack = time.Time{}
	// CreatureAI::EnterEvadeMode (CreatureAI.cpp:307-311): the tap and the
	// damage requirement reset with the evade (SetLootRecipient(nullptr)
	// clears UNIT_DYNFLAG_TAPPED, so it rides the values broadcast below).
	motion.TapPlayerGUID, motion.TapGroupID = 0, 0
	motion.PlayerDamageReq = motion.MaxHealth / 2
	motion.DynamicFlags &^= unitDynFlagTapped
	// CreatureAI::EngagementOver -> Creature::AtDisengage
	// (CreatureAI.cpp:316, Creature.cpp:3455-3469) closes the evade:
	// the engaged latch clears; the tapped reset is already spent
	// by the SetLootRecipient(nullptr) twin above, as in C++.
	creatureAtDisengage(motion)
	if s != nil {
		// Unit::RemoveAurasOnEvade (Unit.cpp:4343-4351): a player-owned or
		// charmed creature keeps its auras on evade
		// (IsCharmedOwnedByPlayerOrPlayer, Unit.h:1171); the combat-tick
		// path never carries one, but the Lua EnterEvadeMode bridge, the
		// SmartAI action-117 arm, and the GM command all reach this
		// function without that gate, so it rides here on the strip
		// itself. removeCreatureAurasExceptTypes runs both halves of the
		// 2-type overload: the applied strip (Unit.cpp:4420-4428) and the
		// owned loop (Unit.cpp:4430-4438) via removeOwnedAurasByPredicate,
		// whose 50-pass repeat-until-clean mirrors the C++ restart-at-begin.
		if !procActorIsPlayerGUID(creatureCharmerOrOwnerGUID(motion)) {
			s.removeCreatureAurasExceptTypes(creatureAuraKeyForMotion(motion), spellAuraControlVehicle, spellAuraCloneCaster)
		}
		// CombatStop -> AtExitCombat (Unit.cpp:8964): LEAVE_COMBAT
		// auras drop on the combat exit even for player-owned/charmed
		// creatures, whose RemoveAurasOnEvade above is a no-op.
		if wasInCombat {
			s.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagLeaveCombat)
		}
		// CreatureAI::_EnterEvadeMode (CreatureAI.cpp:308): LoadCreaturesAddon
		// re-applies the addon auras right after the evade clear above
		// (RemoveAurasOnEvade, CombatStop, then the addon leg, in C++ order).
		s.reapplyCreatureAddonAuras(ctx, motion)
		// Health no longer restores here (see above) — this broadcast now
		// carries only the tapped-flag clear.
		s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{
			unitFieldDynamicFlags: motion.DynamicFlags,
		})
	}
	// SmartAI::EnterEvadeMode (SmartAI.cpp:429) fires SMART_EVENT_EVADE
	// after _EnterEvadeMode (spells, auras, combat stop) — the
	// _evadeDisabled early arm runs at the top of this function, and
	// the !IsAIControlled arm is vacuous here.
	s.smartProcessEvents(ctx, motion, smartEventEvade, 0, 0, 0)
	homeDist := float32(math.Hypot(float64(motion.HomeX-motion.X), float64(motion.HomeY-motion.Y)))
	// CreatureAI::EnterEvadeMode (CreatureAI.cpp:222-228): a creature
	// seated on a vehicle never launches the home move ("otherwise me will
	// be in evade mode forever") — the Reset/threat-clear arms above still
	// run; only the home spline is skipped. A transport rider takes the
	// same skip (its home is deck-relative). The evade flag clears here:
	// with no home spline the tick's evade branch would otherwise finalize
	// a zero MoveEnds and snap the creature to its (possibly stale) home.
	if motion.TransportGUID != 0 || motion.VehicleGUID != 0 {
		motion.Moving = false
		motion.Evading = false
		// No home move launches, so no arrival resets the script: the
		// EVADE-state-cleared OnReset (SmartAI.cpp:452-453) runs here.
		s.smartReset(ctx, motion)
	} else {
		// CreatureAI::EnterEvadeMode (CreatureAI.cpp:222-236): a charmed
		// or owned creature follows its charmer/owner instead of walking
		// home — MotionMaster::Clear() then MoveFollow(owner,
		// PET_FOLLOW_DIST, GetFollowAngle()). The clear above already
		// dropped the script chase/follow slots, so the follow fields are
		// armed here in C++ order. PET_FOLLOW_DIST is 1.0
		// (PetDefines.h:84); GetFollowAngle defaults to pi/2
		// (Unit.h:1655). Only the else arm adds UNIT_STATE_EVADE, so the
		// follow branch leaves Evading clear — the tick's evade-home
		// branch must not snap the follower home at MoveEnds, and the
		// script-follow leg (stepScriptFollow, out-of-combat) drives the
		// re-path instead. An owner that left the world resolves to
		// nothing (GetCharmerOrOwner null in C++), so the home arm below
		// runs instead — as does a creature with no owner at all: C++'s
		// else arm is MoveTargetedHome, not a skip. The home arms used
		// to sit inside the owner branch, so a wild mob never launched
		// the home spline and the tick finalized on a zero MoveEnds,
		// teleporting it home instead of walking.
		followOwner := false
		if ownerGUID := creatureCharmerOrOwnerGUID(motion); ownerGUID != 0 {
			if _, _, _, ok := s.unitPositionByGUID(motion.Map, motion.InstanceID, ownerGUID); ok {
				motion.ScriptFollowTargetGUID = ownerGUID
				motion.FollowLastTargetKnown = false
				motion.ScriptFollowDist = 1.0
				motion.ScriptFollowAngle = float32(math.Pi / 2)
				motion.ScriptFollowInformed = false
				motion.Moving = false
				motion.Evading = false
				followOwner = true
				// SmartAI::EnterEvadeMode (SmartAI.cpp:444-453): the
				// owner-follow leg clears UNIT_STATE_EVADE, so OnReset runs
				// here instead of at home arrival.
				s.smartReset(ctx, motion)
			}
		}
		if !followOwner {
			// SmartAI::EnterEvadeMode (SmartAI.cpp:444-447): after the
			// owner leg, an escorting creature sets RETURNING and walks
			// back to its last out-of-combat position — the home
			// position, re-stamped at every paused waypoint
			// (smartWaypointReached) — as a POINT move with id
			// SMART_ESCORT_LAST_OOC_POINT (ReturnToLastOOCPos,
			// SmartAI.cpp:275-281: SetWalk(false) + MovePoint home).
			// Arrival fires MovementInform (smartMovementInform),
			// which clears the evade state and latches _OOCReached,
			// and UpdatePath's RETURNING leg resumes the escort
			// (smartUpdatePath) — which is also what makes the pause
			// leg's RETURNING gate live during an evade return. The
			// evade state stays set here, so OnReset does NOT run at
			// evade start (SmartAI.cpp:452-453). followOwner doubles
			// as the else-if chain guard: exactly one arm runs.
			if st := s.smartStateFor(ctx, motion); st != nil && st.escortState&smartEscortEscorting != 0 {
				st.escortState |= smartEscortReturning
				// ReturnToLastOOCPos SetWalk(false) (SmartAI.cpp:280):
				// clears the persistent flag + run-mode packet.
				s.creatureSetWalk(motion, false)
				if !s.launchCreatureScriptSpline(motion, motion.HomeX, motion.HomeY, motion.HomeZ, false, movementGeneratorPoint, smartEscortLastOOCPoint, false) {
					// MoveSplineInit::Launch validation failed (speed
					// below 0.001): no spline, and the point generator
					// finalizes immediately — MovementInform fires
					// here, like the home arm's sub-0.001 branch.
					// Unless the launch deferred on the NOT_MOVE /
					// casting gate instead: the point generator is
					// INTERRUPTED (PointMovementGenerator.cpp:57-61),
					// not finalized, so the inform waits for the
					// retry's landing instead of firing for a point
					// never reached.
					if !motion.PendingScriptMove {
						s.smartMovementInform(ctx, motion, movementGeneratorPoint, smartEscortLastOOCPoint)
					}
				}
				followOwner = true
			}
		}
		if !followOwner {
			// SmartAI::EnterEvadeMode (SmartAI.cpp:448-449): after the
			// owner and escort legs, a following creature re-arms
			// MoveFollow to its follow target and clears
			// UNIT_STATE_EVADE, so OnReset runs here instead of at
			// home arrival. A follow target that left the world does
			// not resolve, so the home arm below runs instead — the
			// C++ null-target arm.
			if st := s.smartStateFor(ctx, motion); st != nil && st.followGUID != 0 {
				if _, _, _, ok := s.unitPositionByGUID(motion.Map, motion.InstanceID, st.followGUID); ok {
					// A self target takes the branch (Evading clears,
					// OnReset runs) but arms no slot: MoveFollow
					// no-ops on self (MotionMaster.cpp:584-592).
					if st.followGUID != motion.GUID {
						motion.ScriptFollowTargetGUID = st.followGUID
						motion.FollowLastTargetKnown = false
						motion.ScriptFollowDist = st.followDist
						motion.ScriptFollowAngle = st.followAngle
						motion.ScriptFollowInformed = false
					}
					motion.Moving = false
					motion.Evading = false
					followOwner = true
					s.smartReset(ctx, motion)
				}
			}
		}
		if !followOwner {
			// HomeMovementGenerator<Creature>::DoInitialize
			// (HomeMovementGenerator.cpp:89-90): the home generator
			// re-arms the assistance search — SetNoSearchAssistance
			// (false) — so a creature that fled for assistance and
			// then evaded searches again on its next engage, instead
			// of waiting until it dies (the only other clear site).
			motion.AlreadySearchedAssistance = false
			if homeDist > 0.5 {
				speed := creatureSplineVelocityExplicit(motion, false)
				if speed < 0.001 || s.scriptMoveBlockedByState(motion, now) {
					// MoveSplineInit::Launch -> MoveSplineInitArgs::Validate (MoveSpline.cpp:210):
					// velocity below 0.001 fails validation — no spline is launched and no
					// SMSG_MONSTER_MOVE is sent. HomeMovementGenerator::DoUpdate then sees the
					// finalized spline and finalizes immediately, so AI()->JustReachedHome()
					// still fires (HomeMovementGenerator.cpp:139-151); the creature simply
					// stays where it is instead of returning home at base run speed.
					// The same immediate finalize covers the SetTargetLocation gate
					// (HomeMovementGenerator.cpp:54-57: ROOT/STUNNED/DISTRACTED ->
					// INTERRUPTED, no spline): DoUpdate finalizes an INTERRUPTED
					// home generator on its next update rather than re-launching
					// it, so the evade-home case finalizes here instead of
					// recording a pending launch (contrast the scripted Point
					// launch, which defers and retries). The cast leg is
					// vacuous here — the interrupt above already cleared
					// CastingUntil — but root/stun latches and a live
					// DistractedUntil hold still take this arm.
					// DoFinalize clears UNIT_STATE_EVADE on the immediate finalize,
					// so the flag set at evade start clears here, as in the
					// already-home arm below.
					motion.Evading = false
					// DoFinalize restores spawn health/mana on the immediate
					// finalize too, ahead of JustReachedHome.
					s.restoreCreatureSpawnHealth(motion)
					// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:148):
					// LoadCreaturesAddon re-applies the addon auras ahead of
					// JustReachedHome.
					s.reapplyCreatureAddonAuras(ctx, motion)
					// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:150) runs Vehicle::Reset(true) ahead of JustReachedHome.
					s.resetVehicleKitOnReachHome(ctx, motion)
					// BossAI::_JustReachedHome (ScriptedCreature.cpp:524): me->setActive(false).
					motion.Active = false
					s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachHome)
					s.smartJustReachedHome(ctx, motion)
					return
				}
				if s.tryLaunchCreatureHomePath(motion, speed, now) {
					motion.Evading = true
					motion.WaitUntil = motion.MoveEnds
				} else {
					// Spline.cpp:152-156: SegLengthLinear is 3D Euclidean — the
					// home duration runs on the 3D distance, not the 2D threshold
					// distance above (a flying evade or cliff home would otherwise
					// arrive early and fire JustReachedHome early).
					fromX, fromY, fromZ, duration := stampCreatureDirectSpline(motion, motion.HomeX, motion.HomeY, motion.HomeZ, speed, now)
					// HomeMovementGenerator.cpp:78: the home spline carries
					// SetFacing(home orientation); MoveSpline.cpp:46-50 applies
					// the final angle when the spline completes, so the packet
					// rides HomeO as the facing leg.
					motion.Evading = true
					motion.ScriptMoveExplicitSpeed = speed
					s.broadcastMonsterMoveInInstance(motion.Map, motion.InstanceID, motion.GUID, fromX, fromY, fromZ, motion.HomeX, motion.HomeY, motion.HomeZ, duration, false, motion.HomeO, true, motion.PhaseMask, motion.TransportGUID)
					motion.WaitUntil = motion.MoveEnds
				}
			} else {
				motion.X, motion.Y, motion.Z = motion.HomeX, motion.HomeY, motion.HomeZ
				// HomeMovementGenerator.cpp:78 SetFacing(home orientation),
				// applied at finalize (MoveSpline.cpp:46-50 final angle):
				// the already-home spline finalizes immediately, so the
				// orientation latches here with the position snap.
				motion.Orientation = motion.HomeO
				motion.Moving = false
				motion.Evading = false
				// HomeMovementGenerator<Creature>::DoFinalize (HomeMovementGenerator.cpp:151)
				// fires AI()->JustReachedHome() when the home move completes, including
				// the instant case where the creature is already at home (the spline
				// finalizes immediately, so movementInform fires). Eluna::
				// JustReachedHome (CreatureHooks.cpp:220) is START_HOOK_WITH_RETVAL
				// (CREATURE_EVENT_ON_REACH_HOME, 24; args (event, creature)); the veto
				// gates only ScriptedAI::JustReachedHome, which no ScriptedAI subclass
				// overrides — BossAI::_JustReachedHome is me->setActive(false),
				// modeled as the Active clear just below — so the return is
				// discarded as a provable no-op, matching the JustDied/SpellHit
				// rulings. The spawn-health restore runs here, ahead of the
				// hook, exactly as DoFinalize orders SetSpawnHealth before
				// JustReachedHome (HomeMovementGenerator.cpp:139-151).
				s.restoreCreatureSpawnHealth(motion)
				// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:148):
				// LoadCreaturesAddon re-applies the addon auras ahead of
				// JustReachedHome.
				s.reapplyCreatureAddonAuras(ctx, motion)
				// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:150) runs Vehicle::Reset(true) ahead of JustReachedHome.
				s.resetVehicleKitOnReachHome(ctx, motion)
				// BossAI::_JustReachedHome (ScriptedCreature.cpp:524): me->setActive(false).
				motion.Active = false
				s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachHome)
				s.smartJustReachedHome(ctx, motion)
			}
		}
	}
}

// creatureAddonRow is one winning Creature::GetCreatureAddon row
// (Creature.cpp:2611-2621): the guid row wins entirely, the template
// row fills only a missing guid row. The auras leg is not carried here
// (reapplyCreatureAddonAuras owns it); the rest of LoadCreaturesAddon
// (Creature.cpp:2624-2703) reads from this row.
type creatureAddonRow struct {
	Mount                  uint32
	Bytes1                 uint32
	Bytes2                 uint32
	Emote                  uint32
	VisibilityDistanceType uint8
	Found                  bool
}

// loadCreatureAddonRow reads the winning addon row whole-row-first
// (the strip-30 fold pattern): guid row only, template row only on a
// missing guid row, never a per-field merge. An empty row means no
// addon applies (pets, row-less summons); callers keep C++ defaults.
func (s *Server) loadCreatureAddonRow(ctx context.Context, guid, entry uint32) creatureAddonRow {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return creatureAddonRow{}
	}
	var row creatureAddonRow
	if err := s.WorldStore.DB.QueryRowContext(ctx,
		`SELECT COALESCE(mount, 0), COALESCE(bytes1, 0), COALESCE(bytes2, 0), COALESCE(emote, 0), COALESCE(visibilityDistanceType, 0) FROM creature_addon WHERE guid = ?`, guid).Scan(&row.Mount, &row.Bytes1, &row.Bytes2, &row.Emote, &row.VisibilityDistanceType); err != nil {
		if entry == 0 {
			return creatureAddonRow{}
		}
		if err := s.WorldStore.DB.QueryRowContext(ctx,
			`SELECT COALESCE(mount, 0), COALESCE(bytes1, 0), COALESCE(bytes2, 0), COALESCE(emote, 0), COALESCE(visibilityDistanceType, 0) FROM creature_template_addon WHERE entry = ?`, entry).Scan(&row.Mount, &row.Bytes1, &row.Bytes2, &row.Emote, &row.VisibilityDistanceType); err != nil {
			return creatureAddonRow{}
		}
	}
	row.Found = true
	return row
}

// applyCreatureAddonToMotion applies the non-aura legs of
// Creature::LoadCreaturesAddon (Creature.cpp:2624-2703) to a live
// motion: Mount (Unit::Mount, Unit.cpp:8310-8318, sets the display and
// UNIT_FLAG_MOUNT), bytes1 stand state (byte 0) with the template
// bytes1 banked for the create-block overlay (byte 1 forced 0,
// Creature.cpp:2642, PET_TALENTS is pet-only), bytes2 sheath state
// (byte 0; byte 1 is deliberately never set, Creature.cpp:2665), emote,
// visibility distance type. Plain field writes only: no DB, no lock,
// safe under motionMu. The mount flag is paired with UnitFlagsKnown so
// the sweep's template re-affirm cannot wipe it (the sweep re-affirms
// UnitFlags from the template whenever the latch is clear).
func applyCreatureAddonToMotion(motion *creatureMotion, addon creatureAddonRow) {
	if motion == nil || !addon.Found {
		return
	}
	if addon.Mount != 0 {
		motion.Mount = addon.Mount
		motion.MountKnown = true
		motion.UnitFlags |= unitFlagMount
		motion.UnitFlagsKnown = true
	}
	if addon.Bytes1 != 0 {
		motion.StandState = uint8(addon.Bytes1 & 0xFF)
		motion.StandStateKnown = true
		// Creature::LoadCreaturesAddon (Creature.cpp:2650-2656): with
		// bytes1 set, a creature that CanHover (Ground == Hover,
		// Creature.h:107) takes MOVEMENTFLAG_HOVER at spawn. The
		// per-tick UpdateMovementFlags twin sets it for ordinary
		// creatures, but a CREATURE_FLAG_EXTRA_NO_MOVE_FLAGS_UPDATE
		// creature skips that update, so only this arm can hover it.
		if motion.MoveGround == 2 || motion.Hovering {
			motion.Hovering = true
			syncCreatureMovementInfoFlag(motion, movementHover, true)
		}
	}
	// The bytes1==0 arm touches nothing in C++ (Creature.cpp:2635):
	// script-set stand/vis/animation-tier bytes survive a re-apply
	// (evade, respawn, UpdateEntry) whose addon row carries no
	// bytes1, so the cache banks only when the arm runs.
	if addon.Bytes1 != 0 {
		motion.bytes1Cache = addon.Bytes1 &^ 0xFF00
		motion.bytes1CacheKnown = true
	}
	if addon.Bytes2 != 0 {
		motion.SheathState = uint8(addon.Bytes2 & 0xFF)
		motion.SheathStateKnown = true
	}
	if addon.Emote != 0 {
		motion.EmoteState = addon.Emote
		motion.EmoteStateKnown = true
	}
	if addon.VisibilityDistanceType != 0 {
		motion.VisibilityDistType = addon.VisibilityDistanceType
	}
}

// creatureHoverSpawnOffset is the Creature::Create spawn-Z bump
// (Creature.cpp:1169-1170, m_positionZ += GetHoverOffset(), "Need to
// be called after LoadCreaturesAddon - MOVEMENTFLAG_HOVER is set
// there"; GetHoverOffset, Unit.h:1648-1651, is HoverHeight iff the
// HOVER flag is set). The flag comes from UpdateMovementFlags
// (Creature.cpp:2779-2816): a Ground==Hover creature hovers unless
// flight-allowed and in air (the isInAir test at :2795-2796, mirrored
// here on the raw spawn Z with the per-tick twin's GetFloorZ test
// (mapStaticFloorZ first, mapHeight fallback); a
// CREATURE_FLAG_EXTRA_NO_MOVE_FLAGS_UPDATE creature skips that update,
// so only the bytes1 arm of LoadCreaturesAddon (Creature.cpp:2650-2656)
// can set its HOVER flag. A failed height lookup fails open to the
// bump, matching the per-tick twin's keep-current-flags arm.
func (s *Server) creatureHoverSpawnOffset(mapID uint32, x, y, z float32, moveGround, moveFlight uint32, hoverHeight float32, flagsExtra uint32, bytes1 uint32) float32 {
	if moveGround != 2 {
		return 0
	}
	if flagsExtra&creatureFlagExtraNoMoveFlagsUpdate != 0 {
		if bytes1 == 0 {
			return 0
		}
		return hoverHeight
	}
	if moveFlight == 0 {
		return hoverHeight
	}
	ground, ok := s.worldObjectFloorZ(mapID, x, y, z, terrainDefaultCollisionHeight)
	if !ok {
		return hoverHeight
	}
	if creatureIsInAir(z, ground, hoverHeight) {
		return 0
	}
	return hoverHeight
}

// applyCreatureMovementOverride folds the creature_movement_override row
// for one spawn into the template stats: Creature::GetMovementTemplate
// (Creature.cpp:2819-2825) returns sObjectMgr->GetCreatureMovementOverride
// (m_spawnId) wholesale when a row exists (ObjectMgr.cpp:1425-1428,
// LoadCreatureMovementOverrides :1533-1570), keyed by spawn id only, so
// the override survives UpdateEntry and feeds every movement-template
// reader (UpdateMovementFlags, CanWalk/CanSwim/CanFly/CanHover,
// LoadTemplateRoot, the hover spawn bump). Out-of-range enum values
// clamp per CheckCreatureMovement (ObjectMgr.cpp:1208-1245): Ground to
// Run, Flight to None, Chase to Run, Random to Walk. A missing row, or a
// temp summon's zero spawn id, leaves the template movement standing.
func (s *Server) applyCreatureMovementOverride(ctx context.Context, stats *creatureStats, spawnGUID uint32) {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || stats == nil || spawnGUID == 0 {
		return
	}
	var ground, swim, flight, rooted, chase, random int64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT Ground, Swim, Flight, Rooted, Chase, Random FROM creature_movement_override WHERE SpawnId = ?", spawnGUID).Scan(&ground, &swim, &flight, &rooted, &chase, &random); err != nil {
		return
	}
	stats.MoveGround = uint32(ground)
	if ground < 0 || ground >= 3 {
		stats.MoveGround = 1
	}
	stats.MoveSwim = swim != 0
	stats.MoveFlight = uint32(flight)
	if flight < 0 || flight >= 3 {
		stats.MoveFlight = 0
	}
	stats.CanFly = stats.MoveFlight != 0
	stats.MoveRooted = rooted != 0
	stats.MoveChase = uint32(chase)
	if chase < 0 || chase >= 3 {
		stats.MoveChase = 0
	}
	stats.MoveRandom = uint32(random)
	if random < 0 || random >= 3 {
		stats.MoveRandom = 0
	}
}

func (s *Server) loadCreaturePathID(ctx context.Context, guid, entry uint32) uint32 {
	var pathID int64
	// GetCreatureAddon (Creature.cpp:2611-2621) is whole-row: a guid row
	// wins entirely, even with path_id 0 — the template row fills only a
	// missing guid row, never a zero-path one. The old COALESCE across the
	// join let a template path_id win over an explicit guid-row 0.
	// LoadCreaturesAddon (Creature.cpp:2679-2680) then sets _waypointPathId
	// only when the winning row's path_id != 0, so a guid row with path_id
	// 0 leaves the path at 0 (GetWaypointPath, Creature.h:304, returns
	// _waypointPathId verbatim; no guid fallback exists in C++ —
	// WaypointMovementGenerator::DoInitialize
	// (WaypointMovementGenerator.cpp:104-115) takes GetWaypointPath() and
	// GetPath(0) is null, so a pathless creature does not patrol).
	// The guid return below is a Go-side DB-convention holdover, not C++:
	// waypoint_data rows for pathless patrollers are keyed by spawn guid,
	// so a 0 resolves to the guid-keyed rows (or none) instead of
	// patrolling the template's path.
	if err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(path_id, 0) FROM creature_addon WHERE guid = ?`, guid).Scan(&pathID); err != nil {
		if entry == 0 {
			return guid
		}
		if err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(path_id, 0) FROM creature_template_addon WHERE entry = ?`, entry).Scan(&pathID); err != nil || pathID == 0 {
			return guid
		}
		return uint32(pathID)
	}
	if pathID == 0 {
		return guid
	}
	return uint32(pathID)
}

func (s *Server) loadWaypoints(ctx context.Context, pathID uint32) []waypointPoint {
	query := "SELECT point, position_x, position_y, position_z, orientation, move_type, delay FROM waypoint_data WHERE id = ? ORDER BY point"
	rows, err := s.WorldStore.DB.QueryContext(ctx, query, pathID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var points []waypointPoint
	for rows.Next() {
		var p waypointPoint
		var x, y, z, orientation float64
		var point, moveType, delay int64
		if err := rows.Scan(&point, &x, &y, &z, &orientation, &moveType, &delay); err != nil {
			continue
		}
		p.Point, p.X, p.Y, p.Z, p.Orientation, p.MoveType, p.Delay = uint32(point), float32(x), float32(y), float32(z), float32(orientation), uint32(moveType), uint32(delay)
		// WaypointMgr::ReloadPath (WaypointManager.cpp:85-130) skips rows
		// with move_type >= WAYPOINT_MOVE_TYPE_MAX (4, WaypointDefines.h:31);
		// the shared store never holds them, so neither does this read.
		if moveType >= 4 {
			continue
		}
		points = append(points, p)
	}
	return points
}

// stepPlayerFreeActiveCreatures steps the C++ m_activeNonPlayers set when no
// player is online: Map::Update still visits the cells around active objects
// (Map.cpp:859-870) and ProcessRelocationNotifies still runs (Map.cpp:904),
// so an active boss and the creatures near it keep updating — including the
// creature-vs-creature sight-aggro scan in stepCreatureMotion §3 — while
// ordinary creatures freeze with their idle grids. The step set is the
// Active motions plus every live non-pet motion in the visibility bbox
// around one (the VisitNearbyCellsOf twin); pets ride updatePetRuntime, which
// is already player-free, so they are excluded to avoid a double step.
// Temp summons step with summoned=true, like stepSummonedNonVehicleMotions.
// Stepped motions are Refreshed so the TTL prune does not reap them while
// the map is player-free.
func (s *Server) stepPlayerFreeActiveCreatures(ctx context.Context, now time.Time) {
	s.motionMu.Lock()
	var all []*creatureMotion
	for _, motions := range s.instanceCreatureMotion {
		for _, m := range motions {
			if m != nil {
				all = append(all, m)
			}
		}
	}
	var actives []*creatureMotion
	for _, m := range all {
		// VisitNearbyCellsOf early-returns on !IsPositionValid
		// (Map.cpp:726): an active motion at invalid coords
		// neither updates nor visits its neighbors.
		if m.Active && m.Health > 0 && validMovementPosition(m.X, m.Y, m.Z, m.Orientation) {
			actives = append(actives, m)
		}
	}
	if len(actives) == 0 {
		s.motionMu.Unlock()
		return
	}
	seen := make(map[*creatureMotion]struct{})
	var live []*creatureMotion
	for _, a := range actives {
		if _, dup := seen[a]; dup {
			continue
		}
		seen[a] = struct{}{}
		a.Refreshed = now
		live = append(live, a)
		// Active-object grid activation range (Object.cpp:1518-1532):
		// the active creature's map range, not the continent band.
		distance := s.gridActivationRange(a.Map)
		for _, m := range all {
			if m == nil || m.Health == 0 || m.PetID != 0 || m.Map != a.Map || m.InstanceID != a.InstanceID {
				continue
			}
			if _, dup := seen[m]; dup {
				continue
			}
			if !cellAreaContains(float64(a.X), float64(a.Y), distance, float64(m.X), float64(m.Y)) {
				continue
			}
			seen[m] = struct{}{}
			m.Refreshed = now
			live = append(live, m)
		}
	}
	s.motionMu.Unlock()
	for _, m := range live {
		if m.Health == 0 {
			continue
		}
		s.stepCreatureMotion(ctx, m, nil, now, m.IsTempSummon)
	}
}

// gridCellSize is SIZE_OF_GRID_CELL (GridDefines.h:38-49):
// SIZE_OF_GRIDS 533.3333 / MAX_NUMBER_OF_CELLS 8. ComputeCellCoord
// (GridDefines.h:193-204) puts cell boundaries on multiples of it.
const gridCellSize = 533.3333 / 8

// cellAreaBounds is one axis of Cell::CalculateCellArea
// (CellImpl.h:48-59) as world bounds: Map::VisitNearbyCellsOf
// (Map.cpp:723-750) visits every cell containing the ±radius box, so
// the visited square extends past the exact box to the cell
// boundaries — up to one cell (66.67y) extra per side, depending on
// where the center sits inside its cell. Radius <= 0 visits the
// center cell only. The high bound is exclusive (the next cell's
// start); callers feeding SQL BETWEEN shave it themselves.
func cellAreaBounds(center, radius float64) (lo, hi float64) {
	if radius <= 0 {
		lo = math.Floor(center/gridCellSize) * gridCellSize
		return lo, lo + gridCellSize
	}
	lo = math.Floor((center-radius)/gridCellSize) * gridCellSize
	hi = (math.Floor((center+radius)/gridCellSize) + 1) * gridCellSize
	return lo, hi
}

// cellAreaContains reports whether (x, y) lies in the visited cell
// area around (cx, cy) at the given grid activation radius.
func cellAreaContains(cx, cy, radius, x, y float64) bool {
	loX, hiX := cellAreaBounds(cx, radius)
	loY, hiY := cellAreaBounds(cy, radius)
	return x >= loX && x < hiX && y >= loY && y < hiY
}

// creatureSweepCenters is the range-center list for the creature
// tick sweeps: every online player's body position plus, for a
// player whose viewpoint sits elsewhere (bind sight / far sight /
// possess — seerDeliveryPosition, movement.go), the viewpoint
// position as an extra center. C++ Map::Update visits the cells
// around each player's seer (Player.cpp:22794-22799
// Cell::VisitAllObjects(m_seer, ...)), so creatures around a
// viewpoint tick even when the body is far away; the body-only
// sweep froze them. Viewpoint centers are range/query centers ONLY:
// GUID 0 and no session, and callers must never pass this list where
// aggro targets are read (stepCreatureMotion keeps the body list),
// or a pseudo-position would become a sight-aggro target.
func (s *Server) creatureSweepCenters(players []playerPos) []playerPos {
	centers := make([]playerPos, 0, len(players)*2)
	centers = append(centers, players...)
	for _, p := range players {
		if p.Sess == nil || p.Sess.player == nil {
			continue
		}
		vx, vy, vz, ok := s.seerDeliveryPosition(p.Map, p.InstanceID, p.GUID, p.Sess.player.FarsightGUID)
		if !ok || (vx == p.X && vy == p.Y && vz == p.Z) {
			continue
		}
		centers = append(centers, playerPos{
			Map: p.Map, InstanceID: p.InstanceID, X: vx, Y: vy, Z: vz,
			IsGM: p.IsGM, SeesHidden: p.SeesHidden, IsDead: p.IsDead,
		})
	}
	centers = append(centers, s.farVisitCenters(players)...)
	return centers
}

// farVisitCenters is Map::Update's three far-visitation legs
// (Map.cpp:820-855): creatures in PvE combat with a player, non-player
// casters of auras applied to a player, and the player's summon slots
// (pet + totems) visit their own cells when beyond visibility, so a
// far combatant/caster/summon and its neighbours keep updating
// instead of freezing. The far test is IsWithinDistInMap(player,
// GetVisibilityRange(), false) negated: 2D distance against visibility
// plus both combat reaches, with phase-disjoint counting as far
// (Object.cpp:1147-1167). Each center visits at the unit's
// GetGridActivationRange: map range when active, sight distance
// otherwise (Object.cpp:1518-1532; Turret/Archer spell-range sight
// reads through the stored SightDistance only here, no ctx for the
// spell load). Centers carry GUID 0 / no session like viewpoint
// centers. C++ quirk not replicated: cross-instance/cross-map units
// pass its map checks and visit this map at their coords; Go resolves
// motions on the player's own map/instance only.
func (s *Server) farVisitCenters(players []playerPos) []playerPos {
	var centers []playerPos
	for _, p := range players {
		if p.Sess == nil || p.Sess.player == nil {
			continue
		}
		seen := make(map[uint64]struct{})
		var guids []uint64
		add := func(guid uint64) {
			if guid == 0 {
				return
			}
			if _, dup := seen[guid]; dup {
				return
			}
			seen[guid] = struct{}{}
			guids = append(guids, guid)
		}
		if p.Sess.player.UnitFlags&unitFlagInCombat != 0 {
			for _, guid := range s.combatRefPartners(p.Map, p.InstanceID, p.GUID) {
				add(guid)
			}
		}
		for _, aura := range p.Sess.activeAuras {
			if aura != nil && aura.CasterGUID != 0 && s.findSessionByGUID(aura.CasterGUID) == nil {
				add(aura.CasterGUID)
			}
		}
		add(p.Sess.player.PetGUID)
		for _, guid := range p.Sess.player.TotemSlots {
			add(guid)
		}
		visRange := s.visibilityRangeForMap(p.Map)
		playerPhase := p.Sess.currentPlayerPhaseMask()
		for _, guid := range guids {
			m := s.findCreatureMotion(p.Map, p.InstanceID, guid)
			if m == nil || m.Health == 0 {
				continue
			}
			bound := visRange + float64(m.CombatReach) + float64(p.Sess.player.CombatReach)
			far := math.Hypot(float64(m.X-p.X), float64(m.Y-p.Y)) > bound ||
				s.creatureEffectivePhaseMask(m)&playerPhase == 0
			if !far {
				continue
			}
			radius := s.creatureSightRange()
			if m.SightDistanceSet {
				radius = float64(m.SightDistance)
			}
			if m.Active {
				radius = visRange
			}
			centers = append(centers, playerPos{
				Map: p.Map, InstanceID: p.InstanceID, X: m.X, Y: m.Y, Z: m.Z,
				IsGM: p.IsGM, SeesHidden: p.SeesHidden, IsDead: p.IsDead,
				Radius: radius,
			})
		}
	}
	return centers
}

// stepActiveCreaturesFarFromPlayers steps Active motions (and the
// live non-pet motions in their visited cell area, the
// VisitNearbyCellsOf twin) that the player/viewpoint sweep passes
// did not already step, while players are online.
// stepPlayerFreeActiveCreatures covers the zero-player case only, so
// an active creature far from every body and viewpoint froze
// whenever anyone was online anywhere — C++ m_activeNonPlayers
// update regardless of player presence (Map.cpp:859-870). The
// stepped set excludes DB/summon-pass motions so nothing
// double-steps; pets ride updatePetRuntime and are excluded as in
// the player-free twin. Stepped motions stamp Refreshed against
// the TTL prune.
func (s *Server) stepActiveCreaturesFarFromPlayers(ctx context.Context, stepped map[*creatureMotion]struct{}, now time.Time) {
	// Exclusion is the sweep passes' actually-stepped set (the
	// marked-cells dedup twin, Map.cpp:736-742), not a re-derived
	// near-center box: an Active motion inside a center's box that
	// the DB sweep gated out (phase clause, flags_extra/npcflag
	// arms, evadePending) steps here instead of in neither pass.
	nearCenter := func(m *creatureMotion) bool {
		_, ok := stepped[m]
		return ok
	}
	s.motionMu.Lock()
	var all []*creatureMotion
	for _, motions := range s.instanceCreatureMotion {
		for _, m := range motions {
			if m != nil {
				all = append(all, m)
			}
		}
	}
	var actives []*creatureMotion
	for _, m := range all {
		if m.Active && m.Health > 0 && !nearCenter(m) && validMovementPosition(m.X, m.Y, m.Z, m.Orientation) {
			actives = append(actives, m)
		}
	}
	if len(actives) == 0 {
		s.motionMu.Unlock()
		return
	}
	seen := make(map[*creatureMotion]struct{})
	var live []*creatureMotion
	for _, a := range actives {
		if _, dup := seen[a]; dup {
			continue
		}
		seen[a] = struct{}{}
		a.Refreshed = now
		live = append(live, a)
		distance := s.gridActivationRange(a.Map)
		for _, m := range all {
			if m == nil || m.Health == 0 || m.PetID != 0 || m.Map != a.Map || m.InstanceID != a.InstanceID {
				continue
			}
			if _, dup := seen[m]; dup || nearCenter(m) {
				continue
			}
			if !cellAreaContains(float64(a.X), float64(a.Y), distance, float64(m.X), float64(m.Y)) {
				continue
			}
			seen[m] = struct{}{}
			m.Refreshed = now
			live = append(live, m)
		}
	}
	s.motionMu.Unlock()
	for _, m := range live {
		if m.Health == 0 {
			continue
		}
		// Aggro/sight legs read the body list in the sweep passes;
		// here there is no body in range by construction, so the
		// player-free twin's nil list is the honest input.
		s.stepCreatureMotion(ctx, m, nil, now, m.IsTempSummon)
	}
}

// updateActiveCreatures drives wander/patrol/combat motion for creatures near
// online players, mirroring RandomMovementGenerator, WaypointMovementGenerator,
// and TargetedMovementGenerator behaviour.
func (s *Server) updateActiveCreatures(ctx context.Context) {
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	// Unit::UpdateObjectVisibility's deferred marks (Unit.cpp:12500) are
	// consumed here, on the world tick — the Go twin of the C++ grid-visit
	// consumption of NOTIFY_VISIBILITY_CHANGED.
	s.drainVisibilityDirty(ctx)
	players := s.snapshotPlayerPositions()
	if len(players) == 0 {
		// No players: ordinary creatures freeze (their grids go idle),
		// but active creatures keep stepping — see
		// stepPlayerFreeActiveCreatures. The TTL prune still runs:
		// C++ grid unload removes frozen creatures on expiry whether
		// or not anyone is online (CreatureCellRelocation's unloaded
		// arm, Map.cpp:1468-1472, is the same lifecycle), and Active
		// motions self-refresh in the step above so they survive it.
		now := time.Now()
		s.stepPlayerFreeActiveCreatures(ctx, now)
		s.pruneCreatureMotion(ctx, now)
		return
	}
	now := time.Now()
	s.pruneCreatureMotion(ctx, now)
	queryHead := `SELECT c.guid, c.id, c.position_x, c.position_y, c.position_z, c.orientation, c.MovementType, c.wander_distance,
		COALESCE(NULLIF(t.speed_walk, 0), 1.0), COALESCE(NULLIF(t.speed_run, 0), 1.14286),
		COALESCE(t.faction, 0), COALESCE(t.maxlevel, 1), COALESCE(t.unit_flags, 0), COALESCE(t.dynamicflags, 0), COALESCE(t.flags_extra, 0), COALESCE(NULLIF(t.BaseAttackTime, 0), 2000), COALESCE(NULLIF(t.RangeAttackTime, 0), 2000),
		c.curhealth, c.phaseMask, COALESCE(ca.visibilityDistanceType, cta.visibilityDistanceType, 0)
		FROM creature AS c
		JOIN creature_template AS t ON t.entry = c.id
		LEFT JOIN creature_addon AS ca ON ca.guid = c.guid
		LEFT JOIN creature_template_addon AS cta ON cta.entry = c.id
		WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?
		AND (`
	// fallbackHead is the buildNearbyCreatureUpdates fallback-query twin: on
	// a minimal DB without the addon tables the join query fails, so the
	// sweep retries without the joins and reads the override as 0
	// (Normal) via the literal, keeping the same scan list.
	fallbackHead := `SELECT c.guid, c.id, c.position_x, c.position_y, c.position_z, c.orientation, c.MovementType, c.wander_distance,
		COALESCE(NULLIF(t.speed_walk, 0), 1.0), COALESCE(NULLIF(t.speed_run, 0), 1.14286),
		COALESCE(t.faction, 0), COALESCE(t.maxlevel, 1), COALESCE(t.unit_flags, 0), COALESCE(t.dynamicflags, 0), COALESCE(t.flags_extra, 0), COALESCE(NULLIF(t.BaseAttackTime, 0), 2000), COALESCE(NULLIF(t.RangeAttackTime, 0), 2000),
		c.curhealth, c.phaseMask, 0
		FROM creature AS c
		JOIN creature_template AS t ON t.entry = c.id
		WHERE c.map = ? AND c.position_x BETWEEN ? AND ? AND c.position_y BETWEEN ? AND ?
		AND (`
	queryTail := `)
		AND (? OR ? OR ((COALESCE(t.flags_extra, 0) & 0x400) = 0 AND (COALESCE(t.npcflag, 0) & 0xC000) = 0))`
	seenCreatures := make(map[creatureMotionSpawnKey]struct{})
	// Sweep centers add viewpoint positions to the bodies
	// (creatureSweepCenters): the DB query box follows the seer,
	// while stepCreatureMotion below still receives the body list
	// so a viewpoint pseudo-position never becomes an aggro target.
	centers := s.creatureSweepCenters(players)
	stepped := make(map[*creatureMotion]struct{})
	for _, p := range centers {
		// Runtime 261-phase overrides (AuraEffect::HandlePhase creature arm,
		// SpellAuraEffects.cpp:1581-1632): the query only sees the spawn's
		// static c.phaseMask row, so spawn GUIDs whose override reaches the
		// normal phase (bit 0 — the motion sweep's gate) are OR'd in.
		motionPhaseClause, motionPhaseArgs := creaturePhasePredicate("? OR c.phaseMask = 0 OR (c.phaseMask & 1) <> 0", s.creaturePhaseOverrideGUIDs(p.Map, 1), s.creaturePhaseOverrideExcludedGUIDs(p.Map, 1))
		query := queryHead + motionPhaseClause + queryTail
		// Player grid activation range (Object.cpp:1518-1532): the
		// center's map range, so instance/BG sweeps reach 170/533.
		distance := s.gridActivationRange(p.Map)
		if p.Radius > 0 {
			distance = p.Radius
		}
		// VisitNearbyCellsOf visits whole cells (cellAreaBounds), so
		// the DB box is the cell-quantized area, not the exact
		// ±distance square; BETWEEN is inclusive, shave the
		// exclusive high bounds.
		loX, hiX := cellAreaBounds(float64(p.X), distance)
		loY, hiY := cellAreaBounds(float64(p.Y), distance)
		queryArgs := []any{p.Map, loX, hiX - 0.001, loY, hiY - 0.001, p.IsGM}
		queryArgs = append(queryArgs, motionPhaseArgs...)
		queryArgs = append(queryArgs, p.SeesHidden, p.IsDead)
		rows, err := s.WorldStore.DB.QueryContext(ctx, query, queryArgs...)
		if err != nil {
			rows, err = s.WorldStore.DB.QueryContext(ctx, fallbackHead+motionPhaseClause+queryTail, queryArgs...)
			if err != nil {
				continue
			}
		}
		for rows.Next() {
			var guid, entry, moveType, faction, level, unitFlags, dynamicFlags, flagsExtra, attackTime, rangeAttackTime, curHealth, phaseMask, visDistType int64
			var x, y, z, orientation, wander, walkSpeed, runSpeed float64
			if err := rows.Scan(&guid, &entry, &x, &y, &z, &orientation, &moveType, &wander, &walkSpeed, &runSpeed, &faction, &level, &unitFlags, &dynamicFlags, &flagsExtra, &attackTime, &rangeAttackTime, &curHealth, &phaseMask, &visDistType); err != nil {
				continue
			}
			spawnKey := creatureMotionSpawnKey{MapID: p.Map, InstanceID: p.InstanceID, GUID: uint32(guid)}
			if _, dup := seenCreatures[spawnKey]; dup {
				continue
			}
			seenCreatures[spawnKey] = struct{}{}
			// BossAI::_DespawnAtEvade (boss_ai.go): a pending delayed
			// respawn suppresses the sweep — the boss stays out of the
			// world until processEvadeDespawns re-arms it.
			s.motionMu.Lock()
			_, evadePending := s.evadeDespawns[creatureWorldGUID(uint32(guid), uint32(entry))]
			s.motionMu.Unlock()
			if evadePending {
				continue
			}
			if curHealth <= 0 {
				continue
			}
			motion := s.motionFor(ctx, uint32(guid), uint32(entry), p.Map, p.InstanceID, float32(x), float32(y), float32(z), float32(orientation), uint32(moveType), wander, float32(walkSpeed), float32(runSpeed), uint32(curHealth))
			// A scripted UpdateEntry transform re-seated this motion on a
			// new template: the DB row still carries the original entry,
			// so the sweep must not re-affirm DB values over the live
			// transform (C++ keeps the same AI object with its new
			// template until respawn).
			if !motion.EntryOverride {
				if !motion.FactionKnown {
					motion.Faction = uint32(faction)
				}
				if !motion.LevelKnown {
					motion.Level = uint32(level)
				}
				if !motion.UnitFlagsKnown {
					motion.UnitFlags = uint32(unitFlags)
				}
				if !motion.DynamicFlagsKnown {
					motion.DynamicFlags = uint32(dynamicFlags)
				}
				motion.TemplateDynamicFlags = uint32(dynamicFlags)
				motion.FlagsExtra = uint32(flagsExtra)
				motion.VisibilityDistType = uint8(visDistType)
				if !motion.PhaseMaskKnown {
					motion.PhaseMask = uint32(phaseMask)
				}
				if !motion.ReactStateKnown {
					if reactState, known, aiName := s.loadCreatureReaction(ctx, uint32(entry)); known {
						motion.ReactState = reactState
						motion.ReactStateKnown = true
						motion.AIName = aiName
					}
				}
				motion.AttackTime = uint32(attackTime)
				motion.RangedAttackTime = uint32(rangeAttackTime)
				// Re-affirm absolute velocities on every sweep: motions created by
				// older builds may still hold the raw template rate in Speed
				// (see the motionFor rate/absolute fix) or a flat RunSpeed.
				// Re-affirm the DB template rates on every sweep (motions from
				// older builds may hold stale values); the aura fold then
				// recomputes the live run speed (Unit::UpdateSpeed twin), so a
				// snare applied since the last sweep can't be wiped by the
				// re-affirm. Walk is re-affirmed directly — C++ UpdateSpeed
				// returns early for MOVE_WALK, so it never changes.
				motion.BaseRunRate = normalizeTemplateRunRate(float32(runSpeed))
				motion.BaseWalkRate = normalizeTemplateWalkRate(float32(walkSpeed))
				if _, scriptWalk := motion.scriptSpeedRate(moveTypeWalk); !scriptWalk {
					motion.Speed = creatureWalkVelocity(walkSpeed)
					motion.SpeedBankKnown[moveTypeWalk] = true
				}
				s.refreshCreatureRunSpeedMotion(motion)
				if motion.MaxHealth == 0 {
					health := uint32(curHealth)
					if health == 0 {
						health = 42
					}
					motion.Health, motion.MaxHealth = health, health
					motion.BaseMaxHealth = health
				}
				if motion.MaxHealth > 0 && motion.Health > motion.MaxHealth {
					motion.Health = motion.MaxHealth
				}
			}
			if motion.Health == 0 {
				continue
			}
			// OnAllCreatureUpdate analog: re-evaluate AutoBalance attributes;
			// the recalc early-out keeps this cheap when nothing changed.
			s.autoBalanceModifyCreatureAttributes(ctx, motion, false)
			stepped[motion] = struct{}{}
			s.stepCreatureMotion(ctx, motion, players, now, false)
			s.syncCreatureVehiclePassengers(motion)
		}
		rows.Close()
	}
	s.stepSummonedVehicleMotions(ctx, players, now)
	s.stepSummonedNonVehicleMotions(ctx, players, now)
	for _, motion := range s.summonedMotionsInRange(players) {
		stepped[motion] = struct{}{}
	}
	s.stepRuntimeMotionsInRange(ctx, players, stepped, now)
	// Active motions beyond every body/viewpoint center still tick
	// (m_activeNonPlayers, Map.cpp:859-870) — the player-free twin
	// above only covers the zero-player case.
	s.stepActiveCreaturesFarFromPlayers(ctx, stepped, now)
}

// stepRuntimeMotionsInRange steps live DB-spawn motions whose current
// position is inside a sweep center's cell area but whose spawn row
// is outside every center's DB box — a creature teleported, knocked,
// or script-moved next to a player far from its spawn. C++ steps by
// current cell (CreatureCellRelocation, Map.cpp:1411-1474: the grid
// container follows the creature), so such a creature keeps updating
// beside the player; the spawn-keyed DB sweep alone froze it until
// the TTL prune. The DB sweep's own gates ride along (normal-phase,
// flags_extra/npcflag trigger arms, transport passengers, pets on
// updatePetRuntime, temp summons on their passes), and stepped
// motions join the stepped set so the active-far pass does not
// double-step them.
func (s *Server) stepRuntimeMotionsInRange(ctx context.Context, players []playerPos, stepped map[*creatureMotion]struct{}, now time.Time) {
	if s == nil || len(players) == 0 {
		return
	}
	centers := s.creatureSweepCenters(players)
	s.motionMu.Lock()
	var live []*creatureMotion
	seen := make(map[*creatureMotion]struct{})
	for _, p := range centers {
		distance := s.gridActivationRange(p.Map)
		if p.Radius > 0 {
			distance = p.Radius
		}
		for _, motion := range s.motionMapLocked(p.Map, p.InstanceID) {
			if motion == nil || motion.Health == 0 || motion.IsTempSummon || motion.PetID != 0 ||
				(motion.TransportGUID != 0 && motion.VehicleGUID == 0) {
				continue
			}
			if _, dup := seen[motion]; dup {
				continue
			}
			if _, done := stepped[motion]; done {
				continue
			}
			if motion.FlagsExtra&0x400 != 0 || motion.NPCFlags&0xC000 != 0 {
				continue
			}
			if !cellAreaContains(float64(p.X), float64(p.Y), distance, float64(motion.X), float64(motion.Y)) {
				continue
			}
			seen[motion] = struct{}{}
			live = append(live, motion)
		}
	}
	s.motionMu.Unlock()
	for _, motion := range live {
		if s.creatureEffectivePhaseMask(motion)&1 == 0 {
			continue
		}
		motion.Refreshed = now
		stepped[motion] = struct{}{}
		s.stepCreatureMotion(ctx, motion, players, now, false)
		s.syncCreatureVehiclePassengers(motion)
	}
}

// summonedMotionsInRange collects the temp-summon motions the DB-row sweep
// can never reach: summonTempCreature funnels through motionFor with a
// dynamic low GUID (>= 2000000, totems.go nextDynamicCreatureLowGUID), so
// no creature row matches. The pass mirrors the sweep's range gate (the
// same per-player X/Y box on the player's map/instance, deduplicated
// across players); transport passengers are excluded, as in the sweep.
// Totems and player pets never appear here: only the summon bridge stamps
// IsTempSummon (lua_creature_events.go), pets carry UNIT_MASK_PET instead
// and totems run their own pulse driver.
func (s *Server) summonedMotionsInRange(players []playerPos) []*creatureMotion {
	if s == nil || len(players) == 0 {
		return nil
	}
	seen := make(map[*creatureMotion]struct{})
	var candidates []*creatureMotion
	// Range centers include viewpoint positions (creatureSweepCenters):
	// a summon around a bind-sight/possess viewpoint ticks like one
	// around a body. Centers are computed before motionMu — the seer
	// lookup takes it itself.
	centers := s.creatureSweepCenters(players)
	s.motionMu.Lock()
	for _, p := range centers {
		distance := s.gridActivationRange(p.Map)
		if p.Radius > 0 {
			distance = p.Radius
		}
		for _, motion := range s.motionMapLocked(p.Map, p.InstanceID) {
			if motion == nil || !motion.IsTempSummon || (motion.TransportGUID != 0 && motion.VehicleGUID == 0) {
				continue
			}
			if _, dup := seen[motion]; dup {
				continue
			}
			if motion.Map != p.Map || motion.InstanceID != p.InstanceID {
				continue
			}
			if !cellAreaContains(float64(p.X), float64(p.Y), distance, float64(motion.X), float64(motion.Y)) {
				continue
			}
			seen[motion] = struct{}{}
			candidates = append(candidates, motion)
		}
	}
	s.motionMu.Unlock()
	return candidates
}

// stepSummonedVehicleMotions steps summoned vehicles the DB-row sweep can
// never reach — their VehicleAI condition/dismiss arms never fire and only
// the 10-minute TTL prune removes them. It runs only the step head
// sequence — TempSummon expiry (live) or the corpse/dead legs (dead),
// then stepVehicleAI — never the full step:
// a summoned motion carries its summoner's OwnerGUID, and the full step
// diverts OwnerGUID != 0 motions into updatePetMotion (follow-owner and
// aggressive-pet AI), which is wrong for a vehicle. Stepped motions stamp
// Refreshed so the prune does not delete an in-range summoned vehicle
// mid-use; an out-of-range summon still prunes after 10 minutes, as
// before. Non-vehicle summons ride stepSummonedNonVehicleMotions below.
func (s *Server) stepSummonedVehicleMotions(ctx context.Context, players []playerPos, now time.Time) {
	if s == nil || len(players) == 0 {
		return
	}
	var vehicles []*creatureMotion
	for _, motion := range s.summonedMotionsInRange(players) {
		if !s.isVehicleAI(motion) {
			continue
		}
		if motion.Health == 0 {
			s.checkDeadTempSummon(ctx, motion, now)
			continue
		}
		vehicles = append(vehicles, motion)
	}
	if len(vehicles) == 0 {
		return
	}
	s.motionMu.Lock()
	var live []*creatureMotion
	for _, motion := range vehicles {
		if s.findCreatureMotionLocked(motion.Map, motion.InstanceID, motion.GUID) != motion {
			continue
		}
		motion.Refreshed = now
		live = append(live, motion)
	}
	s.motionMu.Unlock()
	for _, motion := range live {
		if motion.Health == 0 {
			continue
		}
		if s.checkTempSummonExpiry(ctx, motion, now) {
			continue
		}
		if !s.stepVehicleAI(ctx, motion, now) {
			s.syncCreatureVehiclePassengers(motion)
		}
	}
}

// stepSummonedNonVehicleMotions steps summoned non-vehicles through the
// generic creature step in summon mode (TemporarySummon.cpp:66:
// TempSummon::Update runs Creature::Update, then the timer arms — the
// step's own expiry head covers the timed family, types 0-3, and dead
// summons run the corpse/dead legs via checkDeadTempSummon above).
// What the step delivers per leg, with no summon-specific gate in any of
// them: regen + combat pulse, the 1s threat re-selection, combat pursuit
// with leash/evade home (Home is the summon point, motionFor), the
// sight-aggro scan (its guards are passive/faction/GM/dead/feign/stealth
// only — a hostile aggressive summon acquires on sight, a passive or
// friendly one does not, matching the spawn-time no-auto-aggro note in
// the summon bridge, which covers spawn only), and Lua OnAIUpdate (event
// 7, veto included). Wander is inert by construction: the summon bridge
// passes MoveType 0 (IDLE) and Wander 0, and C++ demotes RANDOM to IDLE
// at wander_distance 0 (Creature.cpp:543-545), so a summon stands until
// engaged or scripted, exactly as C++ IdleMovementGenerator holds it.
// Stepped motions stamp Refreshed like the vehicles, so an in-range
// summon no longer vanishes at the 10-minute prune; vehicles are
// excluded here (they already ran above, and re-stepping them through
// the generic step would divert them into pet AI).
func (s *Server) stepSummonedNonVehicleMotions(ctx context.Context, players []playerPos, now time.Time) {
	if s == nil || len(players) == 0 {
		return
	}
	var summons []*creatureMotion
	for _, motion := range s.summonedMotionsInRange(players) {
		if s.isVehicleAI(motion) {
			continue
		}
		if motion.Health == 0 {
			s.checkDeadTempSummon(ctx, motion, now)
			continue
		}
		summons = append(summons, motion)
	}
	if len(summons) == 0 {
		return
	}
	s.motionMu.Lock()
	var live []*creatureMotion
	for _, motion := range summons {
		if s.findCreatureMotionLocked(motion.Map, motion.InstanceID, motion.GUID) != motion {
			continue
		}
		motion.Refreshed = now
		live = append(live, motion)
	}
	s.motionMu.Unlock()
	for _, motion := range live {
		if motion.Health == 0 {
			continue
		}
		s.stepCreatureMotion(ctx, motion, players, now, true)
		s.syncCreatureVehiclePassengers(motion)
	}
}

// stepCreatureMotion advances one creature: handles combat pursuit/attacks,
// finishes in-flight moves, honors waypoint delays, or wanders randomly.
// triggerCreatureAlert mirrors CreatureAI::TriggerAlert (CreatureAI.cpp),
// which CreatureUnitRelocationWorker (GridNotifiers.cpp:139) fires when a
// stealthed player sits inside the alert band but outside normal detect
// range. Gates: the target is a player (the scan only iterates players);
// the creature is an NPC not currently engaged (!InCombat — the scan only
// runs there); not confused, stunned, fleeing, or distracted — distracted
// rides DistractedUntil, confuse/stun/fear ride creatureHasControlLossAura
// (the same aura-gate the Distract effect bridge uses), fleeing has no Go
// model; REACT_PASSIVE rides the scan's isCreaturePassive guard and
// civilian rides the scan loop head's FlagsExtra 0x2 gate (TriggerAlert
// itself blocks civilians at CreatureAI.cpp:149); hostility rides
// isAttackableFaction (the _IsTargetAcceptable friendly/targetable arms ride
// the scan guard's GM/dead/ghost-visibility skips; the vehicle arm is
// vacuous). The UNIT_STATE_SIGHTLESS pre-check of the relocation worker rides
// the scan loop's creatureSightlessScanner gate (this function's only caller);
// the function itself does not re-check. Effect: the pre-aggro AI_REACTION_ALERT sound (AiReaction 0,
// SharedDefines.h:3253) plus MoveDistract(5s, facing the player). The
// distracted gate also rate-limits: re-alerts during the 5s hold are
// no-ops, matching C++ re-fires on every relocation tick while distracted.
func (s *Server) triggerCreatureAlert(ctx context.Context, motion *creatureMotion, p playerPos, dist, aggroDist float32, now time.Time) {
	if s == nil || motion == nil || p.Sess == nil || p.Sess.player == nil {
		return
	}
	inBand, alertRange := s.creatureSightAlertBand(motion, p.Sess, dist)
	// WorldObject::CanDetectStealthOf (Object.cpp:1782-1784): no alert when
	// the alert range reaches the creature's attack distance.
	if !inBand || alertRange >= aggroDist {
		return
	}
	if !s.isAttackableFaction(motion.Faction, p) {
		return
	}
	if now.Before(motion.DistractedUntil) {
		return
	}
	if s.creatureHasControlLossAura(creatureAuraKeyForMotion(motion)) {
		return
	}
	// Unit::GetAbsoluteAngle(who): atan2 normalized to [0, 2pi).
	angle := float32(math.Atan2(float64(p.Y-motion.Y), float64(p.X-motion.X)))
	if angle < 0 {
		angle += 2 * math.Pi
	}
	motion.Orientation = angle
	motion.DistractedUntil = now.Add(5 * time.Second)
	motion.DistractedFromAssist = false
	motion.Moving = false
	s.broadcastAIReactionInInstance(motion.Map, motion.InstanceID, motion.GUID, 0)
	// DistractMovementGenerator::Initialize (IdleMovementGenerator
	// .cpp:168-169): distracted creatures stand up if not standing —
	// the stand runs ahead of the spline launch in C++, so it runs
	// ahead of the turn packet here (standCreatureMotionUp is the
	// Unit::SetStandState twin: template-bytes1 fallback, NOT_SEATED
	// aura strip, bytes1 values-update broadcast).
	s.standCreatureMotionUp(motion)
	// DistractMovementGenerator::Initialize launches an in-place MoveTo+SetFacing
	// spline; Go reuses the facing arm of the monster move packet for the
	// client-side turn, matching the Distract effect bridge.
	s.broadcastMonsterMoveInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.X, motion.Y, motion.Z, 1000, false, angle, true, motion.PhaseMask, motion.TransportGUID)
	_ = ctx
}

// stepCreatureRotate runs the RotateMovementGenerator tick
// (IdleMovementGenerator.cpp:97-132): while the rotation runs the creature
// turns in place at 2*pi/maxDuration rad per ms — left adds, right
// subtracts, wrapping to [0, 2*pi) — and no other movement runs; on expiry
// it finalizes as AI()->MovementInform(ROTATE_MOTION_TYPE, id)
// (IdleMovementGenerator.cpp:139-145), Eluna
// CREATURE_EVENT_ON_MOVEMENT_INFORM (28). The per-tick delta is the wall
// time since the last tick (the 100ms world tick), clamped to 1s so a
// stalled sweep cannot spin the creature a full turn at once. Returns
// true while rotating or on the finalizing tick.
func (s *Server) stepCreatureRotate(ctx context.Context, motion *creatureMotion, now time.Time) bool {
	if motion.RotateUntil.IsZero() {
		return false
	}
	if !now.Before(motion.RotateUntil) {
		id := motion.RotateID
		motion.RotateUntil = time.Time{}
		motion.RotateID = 0
		motion.RotateMaxMs = 0
		motion.RotateLast = time.Time{}
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorRotate), id)
		return true
	}
	diffMs := now.Sub(motion.RotateLast).Milliseconds()
	if diffMs < 0 {
		diffMs = 0
	}
	if diffMs > 1000 {
		diffMs = 1000
	}
	motion.RotateLast = now
	if diffMs > 0 && motion.RotateMaxMs > 0 {
		step := float32(float64(diffMs) * 2 * math.Pi / float64(motion.RotateMaxMs))
		angle := motion.Orientation
		if motion.RotateLeft {
			angle += step
		} else {
			angle -= step
		}
		motion.Orientation = normalizeScriptAngle(angle)
		// RotateMovementGenerator::Update launches an in-place MoveTo +
		// SetFacing spline every tick; Go reuses the facing arm of the
		// monster move packet for the client-side turn, matching the
		// Distract leg (triggerCreatureAlert).
		s.broadcastMonsterMoveInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.X, motion.Y, motion.Z, 100, false, motion.Orientation, true, motion.PhaseMask, motion.TransportGUID)
	}
	return true
}

// waypointNodeArrival ports WaypointMovementGenerator::OnArrived
// (WaypointMovementGenerator.cpp:238-262). The C++ arrival hook calls
// AI->MovementInform(WAYPOINT_MOTION_TYPE, _currentNode); Eluna::MovementInform
// (CreatureHooks.cpp:182-190) turns it into CREATURE_EVENT_ON_REACH_WP (6)
// with (type=2, id=node index). The veto return gates ScriptedAI::MovementInform
// — a provable no-op here (only PetAI overrides MovementInform, for
// POINT_MOTION_TYPE pet returns, and pets never run waypoint generators), so it
// is discarded like the ON_REACH_HOME arm in the evade section. NextIdx was
// advanced at launch, so the arrived node is (NextIdx-1) mod len.
// WaypointMovementGenerator::StartMove: "if (waypoint.orientation &&
// waypoint.delay) init.SetFacing(waypoint.orientation)" — the node's facing
// applies at arrival, only when both are set (0 orientation is the DB default
// meaning "no facing"). The client-side turn rode the Final_Angle arm of the
// SMSG_MONSTER_MOVE packet at launch; this sets the logical orientation to
// match, the way X/Y/Z already jump. _nextMoveTime.Reset(waypoint.delay)
// observes the node delay AFTER arrival; WaypointNode::delay is a uint32
// millisecond count (WaypointDefines.h:52), consumed by TimeTracker::Reset as
// Milliseconds (WaypointMovementGenerator.cpp:247).
func (s *Server) waypointNodeArrival(ctx context.Context, motion *creatureMotion, at time.Time) {
	if motion.MoveType != 2 || len(motion.Points) == 0 {
		return
	}
	arrived := (motion.NextIdx - 1 + len(motion.Points)) % len(motion.Points)
	point := motion.Points[arrived]
	// LastWaypointID lands BEFORE the event fires so an event-6 handler
	// reading GetCurrentWaypointId() sees the just-reached DB point — the
	// C++ WaypointReached(waypoint.id) twin (WaypointMovementGenerator.cpp:261).
	// The event's own id arg stays the node index (the C++ MovementInform twin).
	motion.LastWaypointID = point.Point
	s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachWP, uint32(waypointMotionType), uint32(arrived))
	if point.Orientation != 0 && point.Delay > 0 {
		motion.Orientation = point.Orientation
	}
	if point.Delay > 0 {
		motion.WaitUntil = at.Add(time.Duration(point.Delay) * time.Millisecond)
	}
	// SmartAI::WaypointReached (SmartAI.cpp:359-394) + MovementInform
	// (SmartAI.cpp:396-410): the escort machine's arrival hook —
	// MOVEMENTINFORM (node index) then WAYPOINT_REACHED (DB point id)
	// fire for every SmartAI creature here, patrol or escort (see
	// smartWaypointReached); the Lua event above already fired.
	s.smartWaypointReached(ctx, motion, point.Point, motion.PathID, uint32(arrived))
}

// stepCreatureRegen runs the Creature::Update regen arm (Creature.cpp:887-921):
// every CREATURE_REGEN_INTERVAL (2s, CreatureData.h:137) an alive,
// non-evading creature regens health while not engaged or polymorphed, then
// regens its current power. The power leg (regenerateCreaturePower) is
// gated on UNIT_FIELD_FLAGS_2 UNIT_FLAG2_REGENERATE_POWER: C++ sets it on
// pets (Pet.cpp:1868, covered by advancePetRuntime) and players, but
// UpdateEntry also seats it from template unit_flags2 (Creature.cpp:581)
// and scripts can set it, so a flagged non-pet regens here. The power
// call sits outside the evade gate in C++ — only health is evade-gated. The
// CanNotReachTarget leg below is the engaged-creature regen arm. Placed
// after the AI-update hook, mirroring C++ where the regen block follows
// UpdateAI; tickDiff is the sweep's fixed 100ms cadence.
func (s *Server) stepCreatureRegen(motion *creatureMotion) {
	const creatureRegenInterval = 2 * time.Second
	const tickDiff = 100 * time.Millisecond
	if motion.RegenTimer <= 0 {
		motion.RegenTimer = creatureRegenInterval
	}
	if tickDiff >= motion.RegenTimer {
		motion.RegenTimer = 0
	} else {
		motion.RegenTimer -= tickDiff
	}
	if motion.RegenTimer != 0 {
		return
	}
	motion.RegenTimer = creatureRegenInterval
	if !motion.Evading && (!motion.InCombat || s.creatureIsPolymorphed(motion)) {
		s.regenerateCreatureHealth(motion)
	} else if !motion.Evading && motion.CannotReachTarget {
		// Creature::Update (Creature.cpp:902-910): an engaged creature
		// that cannot reach its target regenerates health on the 2s
		// tick — the raid-map opt-out (CONFIG_REGEN_HP_CANNOT_REACH_
		// TARGET_IN_RAID, default true, World.cpp:774) has no Go twin,
		// so the leg runs unconditionally.
		s.regenerateCreatureHealth(motion)
	}
	// Creature::Update (Creature.cpp:914-917): the power regen runs on
	// the same 2s tick, evading or not — ENERGY for energy creatures,
	// MANA for everyone else (focus/rage/runic never reach Regenerate
	// from Update; hunter-pet focus rides the Pet 4s timer).
	if motion.PowerType == petPowerTypeEnergy {
		s.regenerateCreaturePower(motion, petPowerTypeEnergy)
	} else {
		s.regenerateCreaturePower(motion, petPowerTypeMana)
	}
}

// regenerateCreaturePower is Creature::Regenerate (Creature.cpp:939-994)
// for a non-pet creature: UNIT_FLAG2_REGENERATE_POWER gate, cur<max gate,
// ENERGY flat +20, MANA spirit formula in combat or while controlled
// (suppressed under the 5s last-mana-use effect) else maxValue/3, then
// the MOD_POWER_REGEN_PERCENT (110) multiplier and MOD_POWER_REGEN (85)
// flat folds by power misc value, flat scaled by the 2s interval over
// the 5s aura window. RATE_POWER_MANA is unmodeled (= 1.0, the
// player_regen.go default). Pets never reach here (advancePetRuntime).
func (s *Server) regenerateCreaturePower(motion *creatureMotion, power uint32) {
	if motion.Health == 0 || motion.UnitFlags2&unitFlag2RegeneratePower == 0 {
		return
	}
	if int(power) >= len(motion.Powers) || motion.Powers[power] >= motion.MaxPowers[power] {
		return
	}
	var addvalue float32
	switch power {
	case petPowerTypeEnergy:
		addvalue = 20
	case petPowerTypeMana:
		if motion.InCombat || motion.OwnerGUID != 0 || motion.CharmerGUID != 0 {
			if time.Since(motion.LastManaUse) >= 5*time.Second {
				addvalue = float32(uint32((float32(motion.Stats[4])/5.0 + 17.0)))
			}
		} else {
			addvalue = float32(motion.MaxPowers[power] / 3)
		}
	default:
		return
	}
	key := creatureAuraKeyForMotion(motion)
	addvalue *= ResolveAuraPercentMultiplier(s.creatureAuraTypeAmountsByMisc(key, spellAuraPowerRegenPercent, int32(power)))
	addvalue += float32(s.creatureAuraTypeSumByMisc(key, spellAuraPowerRegen, int32(power)) * 2000 / 5000)
	add := int32(addvalue)
	if add <= 0 {
		return
	}
	value := motion.Powers[power] + uint32(add)
	if value > motion.MaxPowers[power] {
		value = motion.MaxPowers[power]
	}
	motion.Powers[power] = value
	fields := map[int]uint32{unitFieldPower1 + int(power): value}
	if power == petPowerTypeMana {
		motion.Mana = value
	}
	s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, fields)
}

// stepCreatureCombatPulse runs the Creature::Update combat-pulse arm
// (Creature.cpp:842-868): with m_combatPulseDelay > 0, while the creature is
// engaged (IsEngaged = IsInCombat, Unit.h:1031) on a dungeon map, every
// delay-seconds the creature engages every alive non-GM hostile player on
// its map via Unit::EngageWithTarget (Unit.cpp:8429-8438). The Go twin is
// triggerCreatureAggro, whose OnAggro leg only fires on the fresh-engagement
// transition — matching C++ where the pulse never re-runs AtEngage on an
// already-engaged creature. Players are scoped to the creature's map+instance
// (Map::GetPlayers). tickDiff is the sweep's fixed 100ms cadence. Placed
// after the regen step, mirroring C++ where the pulse block sits in
// Creature::Update alongside the regen arm.
func (s *Server) stepCreatureCombatPulse(ctx context.Context, motion *creatureMotion, players []playerPos) {
	if motion.CombatPulseDelaySecs == 0 {
		return
	}
	if !motion.InCombat {
		return
	}
	if s == nil || s.Data == nil {
		return
	}
	mapEntry, found, err := s.Data.Map(motion.Map)
	if err != nil || !found || !mapEntry.IsDungeon() {
		return
	}
	const tickDiff = 100 * time.Millisecond
	if motion.CombatPulseTimer > tickDiff {
		motion.CombatPulseTimer -= tickDiff
		return
	}
	motion.CombatPulseTimer = time.Duration(motion.CombatPulseDelaySecs) * time.Second
	faction := motion.Faction
	for _, p := range players {
		if p.Map != motion.Map || p.InstanceID != motion.InstanceID {
			continue
		}
		if p.IsGM || p.IsDead {
			continue
		}
		if !s.isHostileFaction(faction, p) {
			continue
		}
		// The pulse only runs while InCombat, so a passive creature
		// reaching it was already damage-engaged; C++ engages every
		// hostile player here regardless of react state (Creature.cpp:
		// 842-868), so the attack leg carries it.
		s.triggerCreatureAggro(ctx, motion.GUID, p.GUID, true)
	}
}

// regenerateCreatureHealth is Creature::RegenerateHealth (Creature.cpp:996-1029).
// CanRegenerateHealth rides motion.RegenHealthDisabled: _regenerateHealth
// defaults true (Creature.cpp:261) and the template RegenHealth=0 leg seeds
// the lock at spawn (loadCreatureStats + motionForLocked), while the
// SetRegenerateHealth bridge and SmartAI toggle it at runtime. Controlled creatures (pet/charmed) use the spirit formula
// with RATE_HEALTH = 1.0 (Go models no rate config — the player_regen.go:51
// default); everyone else regens a third of max health per interval.
// The SPELL_AURA_MOD_HEALTH_REGEN_PERCENT (88) multiplier and
// SPELL_AURA_MOD_REGEN (84) flat folds apply after the base value, flat
// scaled by CREATURE_REGEN_INTERVAL/(5s) in integer arithmetic.
func (s *Server) regenerateCreatureHealth(motion *creatureMotion) {
	// Creature::Update ALIVE arm rechecks IsAlive() after AIUpdateTick
	// before the regen block (Creature.cpp:883-887): a creature killed
	// by its own AI arm that tick must not regen back to life.
	if motion.Health == 0 {
		return
	}
	if motion.RegenHealthDisabled {
		return
	}
	if motion.Health >= motion.MaxHealth {
		return
	}
	var addvalue uint32
	if (motion.OwnerGUID != 0 || motion.CharmerGUID != 0) && !s.creatureIsPolymorphed(motion) {
		spirit := float64(motion.Stats[4])
		if motion.Powers[0] > 0 {
			addvalue = uint32(spirit * 0.25)
		} else {
			addvalue = uint32(spirit * 0.80)
		}
	} else {
		addvalue = motion.MaxHealth / 3
	}
	key := creatureAuraKeyForMotion(motion)
	addvalue = uint32(float32(addvalue) * ResolveAuraPercentMultiplier(creatureAuraModifiersUnmasked(s, key, spellAuraModHealthRegenPercent)))
	total := int64(addvalue) + int64(s.creatureAuraTypeSum(key, spellAuraModRegen))*2000/5000
	if total <= 0 {
		return
	}
	newHealth := motion.Health + uint32(total)
	if newHealth > motion.MaxHealth {
		newHealth = motion.MaxHealth
	}
	motion.Health = newHealth
	s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{unitFieldHealth: newHealth})
}

// creatureIsPolymorphed is the Unit::IsPolymorphed gate
// (Unit.cpp:10572-10584): a live SPELL_AURA_TRANSFORM (56) aura whose
// spell's specific is SPELL_SPECIFIC_MAGE_POLYMORPH — any other
// transform (disguises, Noggenfogger) is not a polymorph. Go records
// auras only for known spells, subsuming the C++ GetSpellInfo null leg.
func (s *Server) creatureIsPolymorphed(motion *creatureMotion) bool {
	if s == nil || motion == nil || s.Data == nil {
		return false
	}
	key := creatureAuraKeyForMotion(motion)
	s.auraMu.Lock()
	var transforms []*activeAura
	for _, aura := range s.activeCreatureAuras[key] {
		// EffectMask scan, not the stored first-effect AuraType:
		// polymorph-specific spells carry MOD_CONFUSE on effect 0
		// (the SPELL_SPECIFIC_MAGE_POLYMORPH classifier) and
		// TRANSFORM on a later effect.
		if aura == nil || aura.Stopped || !s.auraHasEffectType(aura, spellAuraTransform) {
			continue
		}
		transforms = append(transforms, aura)
	}
	s.auraMu.Unlock()
	// Active transform (m_transformSpell): application order by
	// ApplySeq, positive never overwrites negative
	// (SpellAuraEffects.cpp:1918-1924).
	sort.Slice(transforms, func(i, j int) bool { return transforms[i].ApplySeq < transforms[j].ApplySeq })
	var active *activeAura
	activeNegative := false
	for _, aura := range transforms {
		positive := s.auraApplicationPositive(aura, motion.GUID, motion.Map, motion.InstanceID)
		if positive && activeNegative {
			continue
		}
		active = aura
		activeNegative = !positive
	}
	if active == nil {
		return false
	}
	spell, found, err := s.Data.Spell(active.SpellID)
	if err != nil || !found {
		return false
	}
	return spellSpecific(spell, s.spellFirstRank) == spellSpecificMagePolymorph
}

// creatureMoveInLOSSightRange is the proximity radius of the
// MoveInLineOfSight dispatch: the creature sight distance
// (MonsterSight, World.cpp:772; Creature::m_SightDistance,
// Creature.cpp:271), 50 yards by default. C++ fires MIOS when a
// unit relocates inside this range, not at the shorter aggro
// distance, so intro latches gated on 100/150yd in Lua
// (maladaar, vorpil, ikiss) fire at 50yd here, matching C++.
const creatureMoveInLOSSightRange = 50.0

// creatureSightRange is Creature::m_SightDistance's config leg
// (Creature.cpp:271, World.cpp:772): MonsterSight, default 50.
func (s *Server) creatureSightRange() float64 {
	if s != nil && s.Config.MonsterSight > 0 {
		// Creature::m_SightDistance is a float (Creature.cpp:271).
		return float64(float32(s.Config.MonsterSight))
	}
	return creatureMoveInLOSSightRange
}

// creatureSightRangeFor is the GetSightRange creature leg
// (Object.cpp:1559-1560) for one motion: a SmartAI
// SMART_ACTION_SET_SIGHT_DIST overwrite wins, then the
// ArcherAI/TurretAI ctor value (spell[0] hostile max range,
// CombatAI.cpp:196,242 — 0 when the spell row is missing, as in
// C++), else the MonsterSight config default.
func (s *Server) creatureSightRangeFor(ctx context.Context, motion *creatureMotion) float64 {
	if motion != nil && motion.SightDistanceSet {
		return float64(motion.SightDistance)
	}
	if motion != nil && (motion.AIName == "TurretAI" || motion.AIName == "ArcherAI") {
		if len(motion.Spells) == 0 && s != nil && s.WorldStore != nil && s.WorldStore.DB != nil {
			motion.Spells = s.loadCreatureSpells(ctx, motion.Entry)
		}
		return float64(spellMaxRangeHostile(s, motion))
	}
	return s.creatureSightRange()
}

// stepCreatureMoveInLOSProximity runs the CreatureUnitRelocationWorker
// proximity arm of Eluna CREATURE_EVENT_ON_MOVE_IN_LOS (27)
// (GridNotifiers.cpp:128-141): whenever a detectable unit is inside
// the creature's sight range, the hook fires — for friendly and
// non-attackable units too, which the aggro-engage branch never
// reaches (salanar's charmed vehicle, gothik's ghouls). The worker
// gates are the CanSeeOrDetect legs only — both alive, not self,
// not in flight, invisibility/stealth/phase/ghost detection, line
// of sight — with NO aggro gates (no passive, faction, gray-aggro,
// home-distance, or CanStartAttack filter): in C++ the Eluna hook
// fires before ScriptedAI::MoveInLineOfSight, and only the default
// aggro action is gated. The boolean veto is therefore discarded
// here: outside the engage branch there is no default action to
// block, and the engage branch still fires ev27 and honors the
// veto, so engage-suppressor handlers (akilzon eagle, cyanigosa,
// blessed banner, ...) keep their exact behavior. The hook fires
// on every 100ms tick while a unit stays in range, mirroring C++
// relocation-driven repeat firing; the 24 surveyed handlers are
// all repeat-safe (pure vetoes, or one-shot latches with their
// own range checks — ossirian, loken, maladaar, vorpil, ikiss,
// shaffar, vashj, kaelthas — or repeat-by-design casts like
// depth_charge). The Runtime.HasHook pre-check (the ev7 idiom)
// keeps the pass a no-op for creatures with no ev27 handler.
// Runs in and out of combat: the worker has no combat gate, and
// gothik collects ghouls mid-fight.
func (s *Server) stepCreatureMoveInLOSProximity(ctx context.Context, motion *creatureMotion, players []playerPos, now time.Time) {
	if s == nil || motion == nil || motion.Evading || s.Features == nil || s.Features.Scripts == nil {
		return
	}
	scripts := s.Features.Scripts
	entryKind := "creature:" + strconv.FormatUint(uint64(motion.Entry), 10)
	uniqueKind := "creature_unique:" + strconv.FormatUint(motion.GUID, 10) + ":" + strconv.FormatUint(uint64(motion.InstanceID), 10)
	if !scripts.HasHook(entryKind, scripting.CreatureEventOnMoveInLOS) && !scripts.HasHook(uniqueKind, scripting.CreatureEventOnMoveInLOS) && !s.smartHasEventType(ctx, motion, smartEventOocLos) && !s.smartHasEventType(ctx, motion, smartEventIcLos) {
		return
	}
	if s.creatureSightlessScanner(motion, now) {
		return
	}
	sightRange := s.creatureSightRangeFor(ctx, motion)
	for _, p := range players {
		if p.Map != motion.Map || p.InstanceID != motion.InstanceID || p.IsDead || p.Sess == nil {
			continue
		}
		// GM leg (Object.cpp:1622-1630) with a creature seer
		// (detect 0): a visible GM fires MIOS like any player;
		// only a GM-invisible target is blocked.
		if decided, visible := gmLegVerdict(0, playerTargetGMValue(p.Sess)); decided && !visible {
			continue
		}
		if p.Sess.player != nil && p.Sess.player.TaxiPath != "" {
			continue
		}
		if s.creatureSightInvisibilityBlocked(motion, p.Sess) || s.spellGateCreatureNeverSeesPlayer(motion, p.Sess) {
			continue
		}
		dist := float32(distance3D(p.X, p.Y, p.Z, motion.X, motion.Y, motion.Z))
		// CanSeeOrDetect distance leg: IsWithinDist(..., false)
		// is 2D plus both combat reaches (Object.cpp:1147-1167).
		playerReach := float64(1.5)
		if p.Sess.player != nil && p.Sess.player.CombatReach > 0 {
			playerReach = float64(p.Sess.player.CombatReach)
		}
		if distance2D(p.X, p.Y, motion.X, motion.Y) > sightRange+playerReach+float64(motion.CombatReach) {
			continue
		}
		if !s.creatureSightCanDetectStealthOfPlayer(motion, p.Sess, dist) {
			continue
		}
		if !s.hasLineOfSight(motion.Map, motion.X, motion.Y, motion.Z, p.X, p.Y, p.Z) {
			continue
		}
		s.fireCreatureMoveInLOS(ctx, motion, p.Sess)
		// SmartScript::OnMoveInLineOfSight (SmartScript.cpp:3885-3891):
		// the same sighting fires the OOC_LOS / IC_LOS SmartAI events
		// with the player as invoker; the case re-checks combat state,
		// range, hostility and playerOnly.
		s.smartMoveInLOS(ctx, motion, p.GUID)
	}
	s.motionMu.Lock()
	registry := s.motionMapLocked(motion.Map, motion.InstanceID)
	victims := make([]*creatureMotion, 0, len(registry))
	for _, victim := range registry {
		victims = append(victims, victim)
	}
	s.motionMu.Unlock()
	for _, victim := range victims {
		if victim == nil || victim.GUID == motion.GUID || victim.Health == 0 || victim.Evading || victim.ScriptHidden {
			continue
		}
		if s.spellGateCreatureNeverSeesCreature(motion, victim) {
			continue
		}
		// IsAlwaysVisibleFor charmer/owner leg (Unit.cpp:8619-8622)
		// ahead of ghost/detect (Object.cpp:1581).
		if creatureCharmerOrOwnerGUID(victim) != motion.GUID {
			if creatureSightGhostBlocked(motion, victim) {
				continue
			}
			if !s.creatureSightCanDetectCreature(motion, victim) {
				continue
			}
		}
		if distance2D(victim.X, victim.Y, motion.X, motion.Y) > sightRange+float64(motion.CombatReach+victim.CombatReach) {
			continue
		}
		if !s.hasLineOfSight(motion.Map, motion.X, motion.Y, motion.Z, victim.X, victim.Y, victim.Z) {
			continue
		}
		s.fireCreatureMoveInLOSProximity(ctx, motion, victim)
		// SmartAI OOC_LOS / IC_LOS twin of the player arm above, with
		// the sighted creature as invoker.
		s.smartMoveInLOS(ctx, motion, victim.GUID)
	}
}

// summoned marks the temp-summon step: a temp summon carries its summoner's
// OwnerGUID, but TempSummon::Update (TemporarySummon.cpp:66) runs
// Creature::Update, not PetAI, so the summoned step bypasses the pet
// diversion below and runs the generic legs (regen, combat pulse, threat
// update, combat pursuit, sight-aggro scan, wander/idle, Lua OnAIUpdate).
// creatureCannotAutoAttack mirrors the UNIT_STATE_CANNOT_AUTOATTACK half
// of Unit::AttackerStateUpdate's head gate (Unit.cpp:2133-2134;
// Unit.h:253: CONTROLLED | CHARGING | CASTING). CASTING bridges via
// motion.CastingUntil; CONTROLLED (Unit.h:251: CONFUSED | STUNNED |
// FLEEING) via the script state flags plus the 5/7/12 aura twin
// (victimIsControlled). CHARGING has no Go model — no charge state is
// tracked — so that leg stays open. Root is deliberately absent: root
// is UNIT_STATE_NOT_MOVE, not CONTROLLED, and a rooted creature still
// swings in C++.
func (s *Server) creatureCannotAutoAttack(motion *creatureMotion, now time.Time) bool {
	if motion == nil {
		return false
	}
	if now.Before(motion.CastingUntil) {
		return true
	}
	if motion.ScriptStunned || motion.Confused || motion.Fleeing || (!motion.FleeingUntil.IsZero() && now.Before(motion.FleeingUntil)) {
		return true
	}
	return victimIsControlled(s, false, nil, combatTarget{Map: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID})
}

// executeCreatureMeleeSwing runs one wild-creature base-attack swing —
// the Unit::AttackerStateUpdate (Unit.cpp:2130) twin extracted from the
// inline engine-driven swing in stepCreatureMotion so the finish-phase
// extra-attacks spend can drive the same pipeline. extraAttack is the
// C++ extra=true arm (Unit.cpp:2180-2187 via HandleProcExtraAttackFor):
// the swing runs the full damage / outcome / proc / packet pipeline
// but never re-arms the regular swing interval (see the LastAttack
// guard at the tail). The caller owns victim liveness: the tick path
// drops dead targets in its section-1 head, the spend path
// re-resolves a live victim per swing in consumeCreatureExtraAttacks.
func (s *Server) executeCreatureMeleeSwing(ctx context.Context, motion *creatureMotion, target *playerPos, now time.Time, extraAttack bool, offhand bool) {
	if s == nil || motion == nil || target == nil {
		return
	}
	// Unit::AttackerStateUpdate's head gate (Unit.cpp:2133-2140): a
	// pacified attacker, or one under UNIT_STATE_CANNOT_AUTOATTACK
	// (Unit.h:253: CONTROLLED | CHARGING | CASTING), never swings, and
	// a swing through a wall never fires — the LOS arm sits ahead of
	// AtTargetAttacked, the facing turn and the outcome roll. The C++
	// timer still resets on a blocked swing (resetAttackTimer runs
	// after AttackerStateUpdate returns, UnitAI.cpp:72-73), so the
	// blocked swing stamps the interval instead of retrying next
	// tick; extra attacks touch no timer (Unit.cpp:2180-2187).
	// The flag alone misses aura-only pacifies: the creature aura pipeline
	// never sets UNIT_FLAG_PACIFIED on MOD_PACIFY apply (no creature-side
	// writer — the player twin is spells.go:42830), so the live MOD_PACIFY
	// (25) / MOD_PACIFY_SILENCE (60) aura arms carry the check, the
	// boss_ai.go:14420 spell-cast-prevention precedent.
	pacified := motion.UnitFlags&unitFlagPacified != 0 ||
		len(s.creatureCasterAuraEffectsByType(motion, spellAuraModPacify)) > 0 ||
		len(s.creatureCasterAuraEffectsByType(motion, spellAuraModPacifySilence)) > 0
	if pacified || s.creatureCannotAutoAttack(motion, now) || !s.hasLineOfSight(motion.Map, motion.X, motion.Y, motion.Z, target.X, target.Y, target.Z) {
		if !extraAttack {
			if offhand {
				motion.LastOffhandAttack = now
			} else {
				motion.LastAttack = now
			}
		}
		return
	}
	// Unit::AttackerStateUpdate (Unit.cpp:2141-2142): AtTargetAttacked
	// engages the victim with the attacker ahead of the outcome roll — a
	// missed swing still pulls the victim into combat — and the victim's
	// charmer-or-owner engages too (Unit.cpp:8971-8973,
	// engageAttackedTargetOwner); then the attacker's own
	// MELEE_ATTACK-interrupt auras drop. A player victim is marked in
	// combat with the attacker (the EngageWithTarget twin for players;
	// the damage block below re-marks on a hit). Without this arm a
	// defensive creature victim never fought back: its own sight scan
	// requires REACT_AGGRESSIVE, so only the swing could engage it.
	if target.Sess != nil && target.Sess.player != nil {
		markPlayerInCombat(ctx, target.Sess, motion.GUID)
	} else {
		s.triggerCreatureAggro(ctx, target.GUID, motion.GUID, true)
		s.engageAttackedTargetOwner(ctx, target.GUID, motion.GUID)
	}
	// AtTargetAttacked PvP arm (Unit.cpp:8983-8990): a charmed
	// attacker flags its owner-player (wild creatures no-op inside).
	s.flagTargetAttackedContestedPvP(motion.GUID, target.GUID, motion.Map, motion.InstanceID)
	s.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagMeleeAttack)
	// Unit::AttackerStateUpdate (Unit.cpp:2147-2148): a creature turns
	// to face its victim on every swing unless possessed or
	// UNIT_FLAG2_DISABLE_TURN; SetFacingToObject (:13685-13694) only
	// turns a stopped creature with a finalized spline — the tick path
	// cleared Moving above the swing, and the extra-attack spend path
	// checks the same finalized-spline condition here. The turn rides
	// the live orientation into the creature update block
	// (creatures.go:820), the waypoint-arrival precedent.
	if motion.UnitFlags&unitFlagPossessed == 0 && motion.UnitFlags2&unitFlag2DisableTurn == 0 && (!motion.Moving || !now.Before(motion.MoveEnds)) {
		faceAngle := float32(math.Atan2(float64(target.Y-motion.Y), float64(target.X-motion.X)))
		if faceAngle < 0 {
			faceAngle += 2 * math.Pi
		}
		motion.Orientation = faceAngle
	}
	// GetMeleeHitRedirectTarget (Unit.cpp:2156): the victim's
	// ADD_CASTER_HIT_TRIGGER magnet takes the swing instead
	// (Intervene). AtTargetAttacked/facing above already ran on the
	// original victim, matching C++ order.
	if redirectGUID, ok := s.serverMeleeHitRedirect(ctx, motion, target.GUID); ok && redirectGUID != target.GUID {
		if pos := s.creatureMeleeVictimPos(motion.Map, motion.InstanceID, redirectGUID); pos != nil {
			target = pos
		}
	}
	var damage uint32
	if motion.MinDamage > 0 && motion.MaxDamage >= motion.MinDamage {
		// Unit::CalculateDamage (Unit.cpp:2383): urand over
		// [uint32(min), uint32(max)] — discrete uniform, both ends
		// inclusive, so the integer max is reachable (a continuous
		// float roll can never land on it).
		loI, hiI := uint32(motion.MinDamage), uint32(motion.MaxDamage)
		damage = loI
		if hiI > loI {
			damage += uint32(rand.Intn(int(hiI-loI) + 1))
		}
	} else {
		lvl := float64(motion.Level)
		if lvl < 1 {
			lvl = 1
		}
		attSpeed := float64(motion.AttackTime) / 1000.0
		if attSpeed <= 0 {
			attSpeed = 2.0
		}
		minDmg := lvl * 0.75 * attSpeed
		maxDmg := lvl * 1.25 * attSpeed
		if minDmg < 1 {
			minDmg = 1
		}
		if maxDmg < minDmg {
			maxDmg = minDmg + 1
		}
		// Unit::CalculateDamage (Unit.cpp:2383): discrete urand over
		// the truncated range (see the row above).
		loI, hiI := uint32(minDmg), uint32(maxDmg)
		damage = loI
		if hiI > loI {
			damage += uint32(rand.Intn(int(hiI-loI) + 1))
		}
	}
	// Creature::CalculateMinMaxDamage (StatSystem.cpp:1168-1173) composes
	// ((weapon + AP base) * ModDamage * basePct + TOTAL_VALUE) * TOTAL_PCT:
	// the flat aura-13 TOTAL_VALUE (Unit::UpdateDamageDoneMods,
	// Unit.cpp:9344-9372) lands inside the TOTAL_PCT fold
	// (Unit::UpdateDamagePctDoneMods, Unit.cpp:9380-9416 — gated 79
	// NORMAL-school product, plus the gated 122 product and the 0.5 factor
	// on the off hand), it is not added after a bare halving of the weapon
	// base. CalculateMeleeDamage's addPctMods (Unit.cpp:1231-1237) drops
	// the whole TOTAL_PCT fold — 0.5 and the script mainhand multiplier
	// included — for an elemental damage school, taking
	// MeleeDamageBonusDone's non-NORMAL 79 leg instead; flat 13 rides
	// either way. The script multiplier is ApplyStatPctModifier on
	// UNIT_MOD_DAMAGE_MAINHAND / TOTAL_PCT (Unit.cpp:9237-9255), so it
	// scales the flat-adjusted main-hand base and never the off hand.
	swingSchool := s.creatureMeleeDamageSchoolMask(ctx, motion)
	composed := float64(damage) + float64(s.creatureAuraDamageDoneFlat(creatureAuraKeyForMotion(motion)))
	if swingSchool&spellSchoolMaskNormal != 0 {
		composed *= s.creatureDamageDoneTotalPct(creatureAuraKeyForMotion(motion), offhand)
		if !offhand {
			if pct := motion.DamageMainhandPct; pct != 0 && pct != 1.0 {
				composed *= pct
			}
		}
	}
	if composed <= 0 {
		damage = 0
	} else {
		damage = uint32(composed)
	}
	// MeleeDamageBonusDone (Unit.cpp:1236,7996): flat 59 + APbonus,
	// versus 168/303, and the non-NORMAL 79 leg, ahead of Taken.
	swingAttType := protocol.BaseAttack
	if offhand {
		swingAttType = protocol.OffAttack
	}
	damage = s.meleeDamageBonusDoneCreature(ctx, motion, nil, damage, swingAttType, swingSchool, target.GUID)
	// AutoBalance_UnitScript::ModifyMeleeDamage analog. The victim
	// split is declared here, ahead of the armor leg that used to
	// dereference target.Sess unconditionally below.
	isPlayerVictim := target.Sess != nil && target.Sess.player != nil
	// Unit::DealDamageMods (Unit.cpp:686-694) + DealMeleeDamage
	// (Unit.cpp:1471-1478): a victim in flight takes no melee damage —
	// Mods zeroes it and folds it into absorb, and DealMeleeDamage
	// returns before the damage legs, the parry haste, the daze and the
	// shields. Read once here; the parry, absorb, ASU and daze legs below
	// all gate on it.
	victimInFlight := isPlayerVictim && target.Sess.inFlight
	if isPlayerVictim {
		damage = s.autoBalanceModifyDealDamage(motion, target.Sess, damage)
	} else {
		damage = s.autoBalanceModifyDealDamageOnMap(motion, motion.Map, damage)
	}
	// Unit::CalculateMeleeDamage (Unit.cpp:1236-1237):
	// MeleeDamageBonusTaken runs on the victim ahead of the armor
	// reduction for every attacker type — the creature path never
	// bridged the victim-side flat (14 + 125), percent (87 + 126),
	// Cheat Death or Sanctified Wrath arms (the player twin rides
	// meleeWeaponDamageTaken). The attacker's MOD_IGNORE_TARGET_RESIST
	// (269) clawback reads the creature's own aura store.
	if damage > 0 {
		attackerKey := creatureAuraKeyForMotion(motion)
		ignoreResist := creatureAuraModifiersByMiscMask(s, attackerKey, spellAuraModIgnoreTargetResist, swingSchool)
		damage, _ = s.applyMeleeDamageTaken(damage, swingSchool, ignoreResist, target.GUID, combatTarget{
			GUID: target.GUID, Map: target.Map, InstanceID: target.InstanceID,
		}, false, true)
	}
	// NpcBot white-attack multiplier (Unit.cpp:1243-1250): an
	// IsNPCBotOrPet attacker scales by NpcBot.Mult.Damage.Physical
	// after MeleeDamageBonusTaken, before armor; the class hook
	// (bot_AI only) stays out with the bot class AIs.
	damage = s.applyBotDamageMultiplier(motion.FlagsExtra, spellSchoolMaskNormal, damage)
	// IsDamageReducedByArmor (Unit.cpp:1618-1622): elemental
	// dmgschool swings skip armor entirely.
	if swingSchool&spellSchoolMaskNormal != 0 && isPlayerVictim && target.Sess.player.Armor > 0 {
		armor := float64(target.Sess.player.Armor)
		// The attacker's 123/269 ignore-resist arms run on the
		// creature auto-swing path (Unit.cpp:1632-1650, null
		// spellInfo).
		armor = s.creatureIgnoreTargetResistArmor(creatureAuraKeyForMotion(motion), armor)
		armor = s.creatureBotArmorAfterPen(motion, armor)
		damage = calcArmorReducedDamage(armor, uint8(motion.Level), target.Sess.player.Level, damage)
	} else if swingSchool&spellSchoolMaskNormal != 0 && !isPlayerVictim {
		// Creature victims fold their live armor the same way the
		// spell twin does (liveCreatureArmor + ignore-resist arms).
		if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
			armor := s.liveCreatureArmor(creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}, vm, float64(vm.Armor))
			armor = s.creatureIgnoreTargetResistArmor(creatureAuraKeyForMotion(motion), armor)
			armor = s.creatureBotArmorAfterPen(motion, armor)
			if armor > 0 {
				damage = calcArmorReducedDamage(armor, uint8(motion.Level), uint8(vm.Level), damage)
			}
		}
	}
	// No floor to 1: Unit::CalcArmorReducedDamage can return 0
	// (Unit.cpp:1627+), and DealMeleeDamage then skips DealDamage
	// (Unit.cpp:1513-1515) — an armor-zeroed swing deals nothing.

	targetLevel := uint8(1)
	if isPlayerVictim && target.Sess.player.Level > 0 {
		targetLevel = target.Sess.player.Level
	} else if !isPlayerVictim && target.Level > 0 {
		// Unit::RollMeleeOutcomeAgainst reads the victim's level for
		// every skill-diff arm (miss/crit/dodge/parry/block/crushing,
		// Unit.cpp:2191-2331); the creature-victim synth carries it in
		// target.Level (creaturemotion.go:10308/11137), so a level-1
		// default would slash miss to 10%, inflate crit and make
		// crushing near-certain on same-level victims. The pet path
		// already reads the motion level (pet_combat.go:1958).
		targetLevel = target.Level
	}
	canBlock := isPlayerVictim && target.Sess.player.CanBlock && target.Sess.player.Block > 0
	// Unit::GetUnitParryChance (Unit.cpp:2712-2716): a player victim
	// parries only with the learned skill (CanParry, set by
	// SPELL_EFFECT_PARRY) — without it neither the
	// PLAYER_PARRY_PERCENTAGE arm nor the skill arm fires. Level 0 is
	// an unloaded record and keeps the legacy allow.
	canParry := isPlayerVictim && (target.Sess.player.Level == 0 || target.Sess.player.CanParry)
	canDodge := true
	if isPlayerVictim {
		// Player defender cannot block, parry, or dodge if creature is attacking from behind
		// (Unit::RollMeleeOutcomeAgainst, Unit.cpp:2213-2217). SPELL_AURA_IGNORE_HIT_DIRECTION
		// (288) exempts the victim from the behind-arc kill.
		attackerInFront := hasInArc(target.Sess.player.Orientation, target.Sess.player.X, target.Sess.player.Y, motion.X, motion.Y, math.Pi)
		if !attackerInFront && !target.Sess.hasAuraType(spellAuraIgnoreHitDirection) {
			canBlock = false
			canParry = false
			canDodge = false
		}
		// A victim mid cast cannot avoid (Unit.cpp:2219-2224:
		// victim->IsNonMeleeSpellCast(false), cast-bar plus channel
		// plus autorepeat; UNIT_STATE_CONTROLLED has no Go unit-state
		// model, stays unbridged).
		if target.Sess.isNonMeleeSpellCast() {
			canDodge = false
			canParry = false
			canBlock = false
		}
	}
	victimDodgeBP := int32(-1)
	// Unit::GetUnitParryChance / Unit::GetUnitBlockChance read the
	// victim's PLAYER_PARRY_PERCENTAGE / PLAYER_BLOCK_PERCENTAGE
	// (Unit.cpp:2712/2788); -1 keeps the legacy 5%-base fallback.
	victimParryBP := int32(-1)
	victimBlockBP := int32(-1)
	if isPlayerVictim && target.Sess != nil && target.Sess.player != nil {
		victimDodgeBP = int32(math.Round(float64(target.Sess.player.DodgePercentage) * 100))
		victimParryBP = int32(math.Round(float64(target.Sess.player.ParryPercentage) * 100))
		victimBlockBP = int32(math.Round(float64(target.Sess.player.BlockPercentage) * 100))
	}
	// Creature victims parry (5% base + 47) and block (5% base + 51) when
	// the attacker is in the front arc — 288 exempts — unless the
	// template carries CREATURE_FLAG_EXTRA_NO_PARRY (0x4) / NO_BLOCK
	// (0x10). Totems never avoid. Mirrors the pet-attacker path
	// (pet_combat.go) and Unit::RollMeleeOutcomeAgainst /
	// Unit::GetUnitParryChance / Unit::GetUnitBlockChance
	// (Unit.cpp:2213-2217, 2708, 2777).
	var victimParryBonusBP, victimBlockBonusBP, victimDodgeBonusBP int32
	if !isPlayerVictim {
		if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil && !s.isTotemGUID(target.GUID) {
			victimKey := creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}
			// Unit::GetUnitDodgeChance (Unit.cpp:2676-2681): the victim's
			// SPELL_AURA_MOD_DODGE_PERCENT (49) total adds to the 5% base
			// (dodge is not arc-gated for creatures).
			victimDodgeBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModDodgePercent)*100 + s.creatureDodgeBonusBP(vm)
			inFront := hasInArc(vm.Orientation, vm.X, vm.Y, motion.X, motion.Y, math.Pi) ||
				s.creatureAuraTypeSum(victimKey, spellAuraIgnoreHitDirection) != 0
			// Creature::CanParry npcbot gate (Creature.cpp:3656):
			// GetUnitParryChance returns 0 for a bot that cannot
			// parry (Unit.cpp:2738-2740).
			if inFront && vm.FlagsExtra&0x00000004 == 0 && s.creatureCanParry(vm) {
				canParry = true
				victimParryBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModParryPercent)*100 + s.creatureParryBonusBP(vm)
			}
			if inFront && vm.FlagsExtra&0x00000010 == 0 {
				canBlock = true
				victimBlockBonusBP = s.creatureAuraTypeSum(victimKey, spellAuraModBlockPercent) * 100
				// GetUnitBlockChance's npcbot arm (Unit.cpp:2803-2804)
				// replaces the 5% base with the bot block stat (0 for
				// non-blocking classes, spellbreaker +90); aura 51 and
				// skill still add.
				victimBlockBonusBP += s.creatureBlockBonusBP(vm)
			}
			// Creature::CanDodge npcbot gate (Creature.cpp:3661,
			// Unit.cpp:2678-2680) and the bot-victim behind-arc
			// dodge kill — player rules (Unit.cpp:2225-2227).
			if !s.creatureCanDodge(vm) || (!inFront && vm.FlagsExtra&creatureFlagExtraNPCBot != 0) {
				canDodge = false
			}
		}
	}
	// Unit::GetUnitDodgeChance (Unit.cpp:2676-2681): the whole
	// creature arm is gated on !victim->IsTotem() — totems never
	// dodge.
	if !isPlayerVictim && s.isTotemGUID(target.GUID) {
		canDodge = false
	}
	// Unit::RollMeleeOutcomeAgainst's casting/cc'd victim arm
	// (Unit.cpp:2238-2242): a victim that is casting or controlled
	// (confused/stunned/fleeing) cannot dodge/parry/block. Player
	// victims bridge the cast half via isNonMeleeSpellCast (cast-bar,
	// channel, autorepeat), creature victims via motion.CastingUntil;
	// the CONTROLLED half bridges via the 5/7/12 aura twin
	// (victimIsControlled).
	if isPlayerVictim && target.Sess != nil && (target.Sess.isNonMeleeSpellCast() || victimIsControlled(s, true, target.Sess, combatTarget{})) {
		canDodge = false
		canParry = false
		canBlock = false
	} else if !isPlayerVictim {
		if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil && (time.Now().Before(vm.CastingUntil) || victimIsControlled(s, false, nil, combatTarget{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID})) {
			canDodge = false
			canParry = false
			canBlock = false
		}
	}
	// Unit::RollMeleeOutcomeAgainst's sitting-victim arm (Unit.cpp:2246-2247):
	// a non-standing player victim always takes a crit when the attacker
	// has nonzero crit chance.
	victimSitting := isPlayerVictim && target.Sess != nil && target.Sess.player != nil && !unitIsStandState(target.Sess.player.StandState)
	// Unit::GetUnitCriticalChanceDone's creature arm (Unit.cpp:2836-2844):
	// 5% base + SPELL_AURA_MOD_WEAPON_CRIT_PERCENT (52) +
	// SPELL_AURA_MOD_CRIT_PCT (290), gated on
	// !CREATURE_FLAG_EXTRA_NO_CRIT (0x20000) — the flag zeroes the
	// whole base, so the adjustment is -500 flat and the aura totals are dropped.
	attackerKey := creatureAuraKeyForMotion(motion)
	attackerCritAdjustBP := s.creatureAuraTypeSum(attackerKey, spellAuraModWeaponCritPercent)*100 +
		s.creatureAuraTypeSum(attackerKey, spellAuraModCritPct)*100 +
		s.creatureBotCritAdjustBP(motion)
	if motion.FlagsExtra&0x00020000 != 0 {
		attackerCritAdjustBP = -500
	}
	// Unit::GetUnitCriticalChanceTaken (Unit.cpp:2858-2880): the
	// victim-side 187/308 flats (pre-resilience) and 197 total
	// (post-resilience). A wild creature attacker cannot apply
	// resilience (Unit::CanApplyResilience, Unit.cpp:12333), so the
	// reduction stays 0 for it — but a player-owned attacker can, and
	// then the victim's (or its owner's) rating reduces the crit
	// chance, per Unit::ApplyResilience (Unit.cpp:12342-12350).
	var victimFlatCritTakenBP, victimSpellWeaponCritBP int32
	var critReductionBP int32
	var victimDefenseSkill, victimMissFromDefenseBP int32
	if isPlayerVictim && target.Sess != nil && target.Sess.player != nil {
		victimFlatCritTakenBP = int32(math.Round(float64(target.Sess.playerAuraModifier(spellAuraModAttackerMeleeCritChance))*100)) +
			int32(math.Round(target.Sess.victimCritChanceForCaster(motion.GUID)*100))
		victimSpellWeaponCritBP = int32(math.Round(float64(target.Sess.playerAuraModifier(spellAuraModAttackerSpellAndWeaponCritChance)) * 100))
		if s.creatureCasterCanApplyResilience(motion) {
			resilBaseBP := int32(500) + attackerCritAdjustBP + victimFlatCritTakenBP
			target.Sess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenMelee, &resilBaseBP)
			critReductionBP = int32(500) + attackerCritAdjustBP + victimFlatCritTakenBP - resilBaseBP
		}
		// Unit::GetDefenseSkillValue (Unit.cpp:2638): the attacker is a
		// creature (TYPEID_UNIT), so a player victim reads the CURRENT
		// defense skill; the miss term reads
		// GetMissPercentageFromDefense (StatSystem.cpp:729).
		victimDefenseSkill = int32(target.Sess.defenseSkillValue(false))
		victimMissFromDefenseBP = target.Sess.missPercentageFromDefenseBP()
	} else if !isPlayerVictim {
		victimKey := creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}
		// GetCreatureDefense (Creature.cpp:3716) via
		// GetDefenseSkillValue's bot arm (Unit.cpp:2650-2651):
		// crit-taken skill arm (:2861), crushing min-arm (:2310)
		// and GetUnitMissChance's creature arm (:2770-2771).
		if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
			victimDefenseSkill = int32(s.creatureDefense(vm))
			victimMissFromDefenseBP = s.creatureDefenseMissBP(vm)
		}
		victimFlatCritTakenBP = creatureAuraModifierSum(s, victimKey, spellAuraModAttackerMeleeCritChance)*100 +
			int32(math.Round(creatureVictimCritChanceForCaster(s, victimKey, motion.GUID)*100))
		victimSpellWeaponCritBP = creatureAuraModifierSum(s, victimKey, spellAuraModAttackerSpellAndWeaponCritChance) * 100
		// Unit::ApplyResilience (Unit.cpp:12342-12350): a player-owned
		// pet victim takes the owner's crit-chance reduction when the
		// attacker can apply resilience.
		if s.creatureCasterCanApplyResilience(motion) {
			if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil && vm.OwnerGUID != 0 && s.creatureVictimTakesResilience(vm) {
				if ownerSess := s.ownerPlayerSessionOfMotion(vm); ownerSess != nil {
					resilBaseBP := int32(500) + attackerCritAdjustBP + victimFlatCritTakenBP
					ownerSess.applyResilienceToMeleeCritChance(true, CombatRatingCritTakenMelee, &resilBaseBP)
					critReductionBP = int32(500) + attackerCritAdjustBP + victimFlatCritTakenBP - resilBaseBP
				}
			}
		}
	}
	// Unit::RollMeleeOutcomeAgainst (Unit.cpp:2307-2312): crushing
	// requires !IsControlledByPlayer() — a player-charmed creature
	// never crushes. The flag twin is UNIT_FLAG_PLAYER_CONTROLLED,
	// set by the charm apply leg only when the charmer is a player;
	// the pet path passes false for the same reason. A player-summoned
	// trigger temp summon with a first template spell carries
	// m_ControlledByPlayer with no flag (TempSummon::InitStats,
	// TemporarySummon.cpp:190-198), so ControlledByPlayer joins the
	// gate — the flag alone would let it crush.
	// Unit::MeleeSpellMissChance (Unit.cpp:12425-12459) creature-attacker
	// legs: haveOffhandWeapon is CanDualWield for creatures
	// (Unit.cpp:489-495), and the miss roll subtracts the attacker's
	// SPELL_AURA_MOD_HIT_CHANCE (54) total plus the victim's
	// SPELL_AURA_MOD_ATTACKER_MELEE_HIT_CHANCE (184) total.
	// Bot hit stat (GetCreatureMissChance = -hit, Unit.cpp:12419);
	// hero-ex bots never miss (Unit.cpp:12416-12418).
	hitBonusBP := s.creatureAuraTypeSum(attackerKey, spellAuraModHitChance)*100 + s.creatureBotHitBonusBP(motion)
	if isPlayerVictim && target.Sess != nil {
		hitBonusBP += target.Sess.totalAuraModifier(spellAuraModAttackerMeleeHitChance) * 100
	} else if !isPlayerVictim {
		hitBonusBP += s.creatureAuraTypeSum(creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}, spellAuraModAttackerMeleeHitChance) * 100
	}
	outcome, hitInfo, targetState := rollMeleeOutcome(uint8(motion.Level), targetLevel, false, isPlayerVictim, false, motion.FlagsExtra&0x00000020 != 0, motion.UnitFlags&unitFlagPlayerControlled == 0 && !motion.ControlledByPlayer, victimSitting, motion.canDualWield(), canBlock, canParry, canDodge, critReductionBP, hitBonusBP, 0, s.creatureExpertiseReductionBP(attackerKey)+int32(s.creatureExpertise(motion))*25, victimDodgeBP, s.creatureDodgeReductionBP(attackerKey)+s.creatureEnemyDodgeBP(attackerKey), s.creatureExpertiseReductionBP(attackerKey)+int32(s.creatureExpertise(motion))*25, victimParryBonusBP, victimBlockBonusBP, victimParryBP, victimBlockBP, victimDodgeBonusBP, victimFlatCritTakenBP, victimSpellWeaponCritBP, attackerCritAdjustBP, victimDefenseSkill, victimMissFromDefenseBP)
	if isPlayerVictim && target.Sess != nil {
		if target.Sess.isImmuneToDamage(swingSchool) {
			outcome = protocol.MeleeHitImmune
			// Unit::CalculateMeleeDamage (Unit.cpp:1215-1222): the
			// immune arm sets HITINFO_NORMALSWING (0), not MISS.
			hitInfo = protocol.HitInfoNormalSwing
			targetState = protocol.VictimStateIsImmune
		}
	} else if creatureImmuneToDamage(s, creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}, swingSchool) {
		// Unit::CalculateMeleeDamage (Unit.cpp:1209-1223): the physical
		// immune check runs on any victim ahead of the outcome roll.
		outcome = protocol.MeleeHitImmune
		// Unit::CalculateMeleeDamage (Unit.cpp:1215-1222): the immune
		// arm sets HITINFO_NORMALSWING (0), not MISS.
		hitInfo = protocol.HitInfoNormalSwing
		targetState = protocol.VictimStateIsImmune
	} else if s.isCreatureEvadingInInstance(target.Map, target.InstanceID, target.GUID) {
		// Unit::RollMeleeOutcomeAgainst (Unit.cpp:2191-2192): a creature
		// victim in evade mode evades all melee swings.
		outcome = protocol.MeleeHitEvade
		// Unit::CalculateMeleeDamage (Unit.cpp:1272-1277): the evade
		// arm sets HITINFO_MISS | HITINFO_SWINGNOHITSOUND.
		hitInfo = protocol.HitInfoMiss | protocol.HitInfoSwingNoHitSound
		targetState = protocol.VictimStateEvades
	}
	// Unit::CalculateMeleeDamage (Unit.cpp:1200-1203): HITINFO_OFFHAND is
	// set for OFF_ATTACK regardless of attacker type; the immune arm above
	// overwrites HitInfo, so the bit lands here like the player twin.
	if offhand {
		hitInfo |= protocol.HitInfoOffHand
	}
	blocked := uint32(0)

	switch outcome {
	case protocol.MeleeHitMiss, protocol.MeleeHitDodge, protocol.MeleeHitParry, protocol.MeleeHitEvade, protocol.MeleeHitImmune:
		damage = 0
	case protocol.MeleeHitBlock:
		// Unit::CalculateMeleeDamage MELEE_HIT_BLOCK arm
		// (Unit.cpp:1340-1376): the victim's shield block
		// value, doubled on a block crit, consumed against the
		// swing; a full block zeroes damage and reports
		// VICTIMSTATE_BLOCKS.
		var blockValue uint32
		var critChance int32
		if isPlayerVictim && target.Sess != nil {
			blockValue, critChance = target.Sess.shieldBlockParams()
		} else if !isPlayerVictim {
			// Creature::GetShieldBlockValue (Creature.cpp:2715-2728),
			// like the other block sites — the old twin left it at 0
			// here even when the outcome roll said Block.
			blockValue = s.creatureShieldBlockValueFor(target.Map, target.InstanceID, target.GUID, uint32(targetLevel))
			critChance = creatureAuraModifierSum(s, creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}, spellAuraModBlockCritChance)
		}
		var fullBlock bool
		blocked, fullBlock = applyShieldBlockValue(blockValue, critChance, damage)
		damage -= blocked
		if fullBlock {
			targetState = protocol.VictimStateBlocks
		}
	case protocol.MeleeHitCrit:
		damage *= 2
		// Unit::CalculateMeleeDamage MELEE_HIT_CRIT leg (Unit.cpp:1302-1319):
		// the victim's 203, the attacker's 163 product by the NORMAL
		// school mask, and the attacker's 169 sum by the victim's
		// creature-type mask AddPct after the doubling, ahead of the
		// resilience reduction below. The old twin doubled only.
		{
			var victimMask uint32
			if isPlayerVictim && target.Sess != nil && target.Sess.player != nil {
				victimMask = target.Sess.playerCreatureTypeMask(target.Sess.player)
			} else if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
				victimMask = creatureTypeMaskOf(vm.CreatureType)
			}
			damage = s.creatureMeleeCritDamageBonus(attackerKey, creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}, target.Sess, isPlayerVictim, victimMask, damage)
		}
	case protocol.MeleeHitCrushing:
		damage = uint32(float64(damage) * 1.5)
	}

	// Unit::CalculateMeleeDamage resilience tail (Unit.cpp:1418-1427):
	// a player-owned attacker applies the victim's resilience
	// (crit-damage reduction on crits plus the flat damage
	// reduction) ahead of absorbs. Wild attackers never apply it
	// (Unit::CanApplyResilience, Unit.cpp:12333).
	if isPlayerVictim && target.Sess != nil && s.creatureCasterCanApplyResilience(motion) {
		target.Sess.applyResilienceToDamage(true, &damage, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenMelee)
	} else if !isPlayerVictim && s.creatureCasterCanApplyResilience(motion) {
		// Unit::ApplyResilience (Unit.cpp:12342-12350): a player-owned
		// pet victim takes the owner's damage resilience too, ahead of
		// absorbs; a non-player vehicle victim takes none.
		if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil && s.creatureVictimTakesResilience(vm) {
			if ownerSess := s.ownerPlayerSessionOfMotion(vm); ownerSess != nil {
				ownerSess.applyResilienceToDamage(true, &damage, outcome == protocol.MeleeHitCrit, CombatRatingCritTakenMelee)
			}
		}
	}

	// Unit::DealMeleeDamage (Unit.cpp:1480-1510): when the victim parries,
	// its next attack is hastened — the 20%/60% bands come from the
	// pristine swing, the remaining time from the live aura-scaled timer.
	// The arm covers any victim type (a creature victim hastens too), and
	// a dual-wielding victim hastens the off-hand timer instead when its
	// remaining time is shorter (Unit.cpp:1487-1498). An in-flight victim
	// takes no parry haste (DealMeleeDamage returns first, Unit.cpp:1471).
	if targetState == protocol.VictimStateParry && !victimInFlight {
		if isPlayerVictim && target.Sess != nil {
			pMainSpeed := time.Duration(target.Sess.player.AttackTime) * time.Millisecond
			if pMainSpeed <= 0 {
				pMainSpeed = 2 * time.Second
			}
			pSwing := target.Sess.getHastedMeleeSpeed(pMainSpeed, false)
			elapsed := now.Sub(target.Sess.lastSwing)
			if elapsed < pSwing {
				rem := pSwing - elapsed
				offRem := time.Duration(-1)
				var vOffSpeed, vOffSwing time.Duration
				if target.Sess.haveOffhandWeapon() && !target.Sess.lastOffhandSwing.IsZero() {
					vOffSpeed = time.Duration(target.Sess.player.OffhandAttackTime) * time.Millisecond
					if vOffSpeed <= 0 {
						vOffSpeed = 2 * time.Second
					}
					vOffSwing = target.Sess.getHastedMeleeSpeed(vOffSpeed, true)
					if offElapsed := now.Sub(target.Sess.lastOffhandSwing); offElapsed < vOffSwing {
						offRem = vOffSwing - offElapsed
					}
				}
				if offRem >= 0 && offRem < rem {
					offHasted := calcParryHastedRemaining(offRem, vOffSpeed)
					target.Sess.lastOffhandSwing = now.Add(-(vOffSwing - offHasted))
				} else {
					hasted := calcParryHastedRemaining(rem, pMainSpeed)
					target.Sess.lastSwing = now.Add(-(pSwing - hasted))
				}
			}
		} else if !isPlayerVictim {
			s.motionMu.Lock()
			if vm := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, target.GUID); vm != nil {
				if vm.FlagsExtra&creatureFlagExtraNoParryHasten == 0 {
					cSpeed := time.Duration(vm.AttackTime) * time.Millisecond
					if cSpeed <= 0 {
						cSpeed = 2 * time.Second
					}
					cSwing := time.Duration(float64(cSpeed) * s.creatureAttackTimeFactor(creatureAuraKeyForMotion(vm)))
					// Aura 9 scales BASE_ATTACK only (SpellAuraEffects.cpp:3980),
					// so the offhand remaining reads its own arm's interval.
					cOffSwing := time.Duration(float64(cSpeed) * s.creatureAttackTimeFactorArm(creatureAuraKeyForMotion(vm), true))
					elapsed := now.Sub(vm.LastAttack)
					if elapsed < cSwing {
						rem := cSwing - elapsed
						// Unit::DealMeleeDamage (Unit.cpp:1487-1496) is
						// either/or: the OFF_ATTACK timer takes the haste
						// only when its remaining time is shorter than the
						// base timer's (haveOffhandWeapon() && offtime <
						// basetime); otherwise only the base timer is cut.
						offRem := time.Duration(-1)
						if vm.canDualWield() && !vm.LastOffhandAttack.IsZero() {
							if offElapsed := now.Sub(vm.LastOffhandAttack); offElapsed < cOffSwing {
								offRem = cOffSwing - offElapsed
							}
						}
						if offRem >= 0 && offRem < rem {
							offHasted := calcParryHastedRemaining(offRem, cSpeed)
							vm.LastOffhandAttack = now.Add(-(cOffSwing - offHasted))
						} else {
							hasted := calcParryHastedRemaining(rem, cSpeed)
							vm.LastAttack = now.Add(-(cSwing - hasted))
						}
					}
				}
			}
			s.motionMu.Unlock()
		}
	}

	// Unit::ProcSkillsAndReactives victim arm (Unit.cpp:10283-10324): a
	// dodged/parried/blocked creature swing arms the player victim's
	// reactive aura states (Revenge/Counterattack usability) for the
	// 4000ms window.
	if isPlayerVictim && target.Sess != nil {
		target.Sess.procReactiveVictimArms(outcome)
	}

	overkill := uint32(0)
	// absorbedDmg carries the pre-absorb portion for the rage legs
	// (Unit.cpp:815-924): the received leg converts damage + absorbed.
	absorbedDmg := uint32(0)
	if damage > 0 && isPlayerVictim {
		// Unit::CalcAbsorbResist (Unit.cpp:1839-1857): the creature
		// attacker's MOD_TARGET_ABSORB_SCHOOL (194) pct bypasses absorbs.
		bypass := absorbIgnoreBypass(damage, s.creatureAbsorbIgnorePct(creatureAuraKeyForMotion(motion), swingSchool))
		absorbed, rem := target.Sess.applyAbsorptionShields(damage-bypass, uint8(swingSchool))
		absorbedDmg = absorbed
		damage = rem + bypass
		if rem == 0 && absorbed > 0 && bypass == 0 {
			hitInfo |= protocol.HitInfoFullAbsorb
		} else if absorbed > 0 {
			hitInfo |= protocol.HitInfoPartialAbsorb
		}
	} else if damage > 0 {
		// Creature-victim absorb twin (spell twin's pool leg):
		// Unit::CalcAbsorbResist (Unit.cpp:1839-1857) reads the bypass
		// pct from the ATTACKER's MOD_TARGET_ABSORB_SCHOOL (194) auras,
		// not the victim's — the attacker key, as in the player-victim
		// twin above.
		victimKey := creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}
		bypass := absorbIgnoreBypass(damage, s.creatureAbsorbIgnorePct(creatureAuraKeyForMotion(motion), swingSchool))
		absorbed, rem := s.applyCreatureAbsorptionShields(victimKey, damage-bypass, uint8(swingSchool))
		absorbedDmg = absorbed
		damage = rem + bypass
		if rem == 0 && absorbed > 0 && bypass == 0 {
			hitInfo |= protocol.HitInfoFullAbsorb
		} else if absorbed > 0 {
			hitInfo |= protocol.HitInfoPartialAbsorb
		}
	}
	// Unit::DealDamage (Unit.cpp:735-737): CHEAT_GOD negates the damage
	// after absorption (C++ absorbs before DealDamage) — the application
	// block below is then skipped: no health loss, no death, no pushback,
	// no procs. lastCombatTime / in-combat still update, as entering
	// combat precedes DealDamage in C++. shieldGateDamage keeps the
	// pre-god value for the damage-shield gate below (Unit.cpp:1555:
	// Damages is post-absorb but pre-god).
	// Unit::ProcSkillsAndReactives skill arm (Unit.cpp:10260-10279): a
	// player victim of a creature swing (not a pet, not a player-owned
	// totem) raises defense on a normal, missed or fully-resisted swing
	// (not from a critter), or on a dodged, parried or blocked swing.
	// Runs after the absorb leg: createProcHitMask suppresses the NORMAL
	// bit under HITINFO_FULL_ABSORB, so a fully absorbed swing rolls no
	// defense (crit never qualifies either).
	if isPlayerVictim && target.Sess != nil && !motionIsPet(motion) && !(motion.IsTotem && motion.OwnerGUID != 0 && s.findSessionByGUID(motion.OwnerGUID) != nil) {
		attType := protocol.BaseAttack
		if offhand {
			attType = protocol.OffAttack
		}
		target.Sess.procVictimSkillGain(ctx, uint32(motion.Level), attType, meleeOutcomeProcHitMask(outcome, hitInfo, targetState, blocked), motion.CreatureType == creatureTypeCritter)
	}
	shieldGateDamage := damage
	if isPlayerVictim {
		damage = target.Sess.negateGodModeDamage(damage)
	}
	// Unit::DealDamageMods (Unit.cpp:686-694): an in-flight victim's
	// damage is zeroed and folded into absorb (see the victimInFlight
	// declaration above); DealMeleeDamage then returns before the damage
	// legs, so no absorbed rage, no daze and no shields below either.
	if victimInFlight {
		absorbedDmg += damage
		damage = 0
		shieldGateDamage = 0
	}
	// Unit::DealDamage (Unit.cpp:815-819): rage from fully absorbed
	// damage — ahead of the application block the god arm skips (the
	// god arm itself returns before this leg in C++).
	if !isPlayerVictim && damage == 0 && absorbedDmg > 0 && !victimInFlight {
		// Creature-victim arm of the same absorbed-rage leg.
		s.grantCreatureRageFromDamageTaken(creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}, uint32(target.Level), absorbedDmg)
	}
	if isPlayerVictim && damage == 0 && absorbedDmg > 0 && !target.Sess.godCheatActive() && !victimInFlight {
		target.Sess.grantRageFromDamageTaken(ctx, absorbedDmg)
		// Unit::DealDamage (Unit.cpp:742-747): absorbed damage still
		// strips TAKE_DAMAGE-interrupt auras — the removal runs before
		// the !damage early-return.
		target.Sess.procDamageAuras(false)
		// Unit::DealDamage (Unit.cpp:749-761): fully absorbed non-DoT
		// damage aborts ABORT_ON_DMG casts (creature attacker !=
		// player victim).
		target.Sess.interruptAbsorbedCast()
	}
	// Unit::DealDamage (Unit.cpp:789-813): rage from damage dealt — a
	// POWER_RAGE attacker gains rage_damage (damage + absorbed) with the
	// weapon-speed factor (attackTime/1000 * 3.5 main-hand, 1.75
	// off-hand, doubled on crit). Skipped when DealDamage is not reached
	// (no damage or absorb) and for in-flight victims (Unit.cpp:1471).
	if !victimInFlight {
		switch outcome {
		case protocol.MeleeHitNormal, protocol.MeleeHitCrit, protocol.MeleeHitGlancing, protocol.MeleeHitCrushing, protocol.MeleeHitBlock:
			if damage+absorbedDmg > 0 {
				factor := uint32(float32(motion.AttackTime) / 1000.0 * 3.5)
				if offhand {
					factor = uint32(float32(motion.AttackTime) / 1000.0 * 1.75)
				}
				if outcome == protocol.MeleeHitCrit {
					factor *= 2
				}
				s.motionMu.Lock()
				next, changed := s.addCreatureRageDealtLocked(motion, motion.Level, damage+absorbedDmg, factor)
				s.motionMu.Unlock()
				if changed {
					s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{unitFieldPower1 + powerRage: next})
				}
			}
		}
	}
	// Unit::SendAttackStateUpdate (Unit.cpp:5442-5500): the packet precedes
	// DealMeleeDamage in C++ (Unit.cpp:2164 before 2166), so it is built
	// and sent here — ahead of the damage blocks below — carrying the
	// pre-DealDamage damage (shieldGateDamage, post-absorb, pre-god,
	// pre-split) and overkill against the victim's pre-damage health; the
	// hooks below may rewrite damage, but the ASU never sees it. Resist
	// is 0, the creature melee path has no resist model. The victim's own
	// values update stays at the end of the function, after the health
	// mutation, so the client still learns the post-damage health.
	{
		victimHealth := uint32(0)
		if isPlayerVictim && target.Sess != nil && target.Sess.player != nil {
			victimHealth = target.Sess.player.Health
		} else if !isPlayerVictim {
			if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
				victimHealth = vm.Health
			}
		}
		if shieldGateDamage >= victimHealth {
			overkill = shieldGateDamage - victimHealth
		}
		asuPkt := protocol.BuildAttackerStateUpdateFull(motion.GUID, target.GUID, []protocol.AttackerStateUpdateDamage{
			{SchoolMask: spellSchoolMaskNormal, Damage: shieldGateDamage, Absorb: absorbedDmg},
		}, overkill, hitInfo, targetState, blocked)
		if target.Sess != nil {
			target.Sess.debug("creature melee attack", "creature_guid", motion.GUID, "creature_entry", motion.Entry, "faction", motion.Faction, "unit_flags", motion.UnitFlags, "flags_extra", motion.FlagsExtra, "target_guid", target.GUID)
		}
		// Unit::SendAttackStateUpdate: SendMessageToSet on the attacker —
		// the creature's visibility set; the creature has no session leg
		// (the victim is reached through the set).
		if s != nil {
			s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACKERSTATEUPDATE), asuPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
		}
	}
	if damage > 0 && isPlayerVictim {
		// Unit::CalcAbsorbResist (Unit.cpp:1977-2060):
		// SPELL_AURA_SPLIT_DAMAGE (81/153) redirects part of the
		// damage to the aura's caster, ahead of the 300 share leg.
		damage = target.Sess.server.splitDamageToCaster(ctx, target.GUID, true, creatureAuraKey{}, motion.GUID, damage, 1)
		// Unit::DealDamage (Unit.cpp:766-788):
		// SPELL_AURA_SHARE_DAMAGE_PCT.
		target.Sess.splitShareDamagePct(ctx, target.GUID, true, creatureAuraKey{}, motion.GUID, damage, 1)
		// Unit::DealDamage (Unit.cpp:701-704): the AI hooks fire at the
		// top of DealDamage — the victim is a player (no victim AI),
		// so only the attacker's DamageDealt fires here; the
		// DAMAGED_TARGET SmartAI fire rides smartDamagedPreLock ahead
		// of it, the funnel/spell-twin precedent. The hooks sit after
		// the split legs like every other Go twin (the C++ pre-split
		// order stays a recorded delta).
		s.smartDamagedPreLock(ctx, nil, motion, motion.GUID, target.GUID, damage)
		fireDealDamageAIHooks(ctx, s, nil, motion, motion.GUID, target.GUID, &damage)
		// Unit::DealDamage (Unit.cpp:869-870): HIGHEST_HIT_RECEIVED
		// fires for any damage to a player victim, wild-creature
		// attackers included.
		target.Sess.setAchievementCriteria(criteriaTypeHighestHitReceived, 0, damage)
		victimHealth := target.Sess.player.Health
		// Duel defeat (Unit.cpp:825-853, 957-973): a charmed creature's
		// blow lands as a duel defeat when its charmer is the duel
		// opponent (GetControllingPlayer, Unit.cpp:5996); a wild
		// creature's exactly-health-1 hit still completes the duel as
		// won, while its lethal hit kills and interrupts.
		if duelDefeatOnDamage(target.Sess, target.Sess.controllingPlayerGUID(motion.GUID), damage, victimHealth) {
			// Duel defeat consumed the hit — loser at 1 HP, duel complete.
		} else if damage >= victimHealth {
			target.Sess.player.Health = 0
			target.IsDead = true
			target.Sess.updateAchievementCriteria(criteriaTypeKilledByCreature, uint32((motion.GUID>>24)&0xFFFFFF), 1)
			// GetCharmerOrOwnerPlayerOrPlayerItself (Unit.cpp:11279):
			// a player-owned pet's kill credits its owner; a wild
			// creature resolves to no player.
			var creatureKiller *session
			if motion.OwnerGUID != 0 {
				creatureKiller = s.findSessionByGUID(motion.OwnerGUID)
			}
			target.Sess.killPlayer(ctx, creatureKiller, false, true)
			// Eluna CREATURE_EVENT_ON_TARGET_DIED (3): the player-victim
			// branch arm's Eluna twin (Unit.cpp:11359-11361), fired beside
			// the SmartAI KILL below like the spell-hit site.
			s.fireCreatureTargetDied(ctx, motion, target.Sess.luaPlayer())
			// Eluna PLAYER_EVENT_ON_KILLED_BY_CREATURE (8): Unit::Kill
			// tail (Unit.cpp:11466-11480), attacker is the creature
			// (for pet kills C++ pushes the pet itself).
			s.fireKilledByCreatureHook(ctx, motion, target.Sess)
			// SmartAI::KilledUnit (SmartAI.cpp:578-581): the player-victim
			// branch arm (Unit.cpp:11359-11361), pet double dispatch
			// included — a pet killer takes the pet arm on itself too.
			s.smartKilledUnitPlayerVictim(ctx, motion, target.GUID)
			if motion.BossAI != nil {
				motion.BossAI.OnKillPlayer(ctx, s, motion, target.GUID)
			}
			// Unit::Kill (Unit.cpp:11283-11290): the PROC_FLAG_KILL leg
			// evaluates the killer creature's own proc auras on the
			// kill victim; the KILLED/DEATH legs already ran inside
			// killPlayer (death.go).
			s.fireCreatureMeleeAuraProcs(ctx, motion, target.GUID, procEventInfo{
				typeMask:       procFlagKill,
				spellTypeMask:  procSpellTypeMaskAll,
				spellPhaseMask: procSpellPhaseNone,
				hitMask:        procHitNone,
				actorGUID:      motion.GUID,
			})
		} else {
			target.Sess.player.Health -= damage
			// Unit::DealDamage (Unit.cpp:915-924): rage from damage
			// received — damage + absorbed for the conversion.
			target.Sess.grantRageFromDamageTaken(ctx, damage+absorbedDmg)
			// Unit::DealDamage (Unit.cpp:906-913): random durability
			// loss on HIT TAKEN — the victim is a player.
			target.Sess.rollDurabilityLossOnHit(ctx, damage)
			// Reference Unit::DealDamage -> Spell::Delayed / DelayedChannel
			target.Sess.delayCurrentCast()
			target.Sess.delayCurrentChannel()
			target.Sess.procDamageAuras(true, damage)
		}
		target.Sess.lastCombatTime = now
		if target.Sess.player != nil && target.Sess.player.UnitFlags&unitFlagInCombat == 0 {
			markPlayerInCombat(ctx, target.Sess, motion.GUID)
		}
	}
	// Creature-victim application twin of the player block above:
	// the split leg, then the spell twin's locked health mutation
	// and death chain. The 300 share leg has no creature twin on
	// the spell path (vehicle-session only) and stays out here too.
	if damage > 0 && !isPlayerVictim {
		victimKey := creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}
		damage = s.splitDamageToCaster(ctx, target.GUID, false, victimKey, motion.GUID, damage, 1)
		if damage > 0 {
			var killed bool
			var live *creatureMotion
			var liveMaxHealth, liveNewHealth uint32
			var liveX, liveY, liveZ float32
			var liveFlags uint32
			var liveCreatureType uint32
			var liveLevel uint8
			var rageNext uint32
			var rageChanged bool
			var switchStart pendingAttackStart
			var switchHighest pendingHighestThreatUpdate
			// Unit::DealDamage (Unit.cpp:701-704): the DAMAGED (32) /
			// DAMAGED_TARGET (33) SmartAI fire runs here, ahead of the
			// lock — the actions take motionMu (smartDamagedPreLock) —
			// the spell-twin precedent
			// (creature_area_targets.go:2554).
			s.smartDamagedPreLock(ctx, s.findCreatureMotion(target.Map, target.InstanceID, target.GUID), motion, motion.GUID, target.GUID, damage)
			s.motionMu.Lock()
			if m := s.findCreatureMotionLocked(motion.Map, motion.InstanceID, target.GUID); m != nil && m.Health > 0 {
				live = m
				if live.BossAI == nil {
					live.BossAI = getBossAIForCreature(live, live.ScriptName)
				}
				// Unit::DealDamage (Unit.cpp:699-704): the AI hooks fire
				// at the top of DealDamage — ahead of the tap/lethal
				// legs — the funnel precedent
				// (damage_shield.go:486).
				fireDealDamageAIHooks(ctx, s, live, motion, motion.GUID, target.GUID, &damage)
				// Unit::DealDamage tap block (Unit.cpp:872-876): first
				// player-attributed hit claims the loot rights, every
				// hit lowers the damage requirement — the funnel
				// precedent (damage_shield.go:493); a wild-creature
				// attacker taps nothing.
				tapPlayer, tapGroup, counts := s.tapAttackerAttribution(motion.GUID, nil, motion)
				s.recordCreatureTap(live, tapPlayer, tapGroup, damage, live.Health, counts)
				liveMaxHealth = live.MaxHealth
				liveCreatureType = live.CreatureType
				liveLevel = uint8(live.Level)
				if damage >= live.Health {
					live.Health = 0
					live.DynamicFlags |= unitDynFlagLootable
					live.InCombat = false
					live.TargetGUID = 0
					live.Moving = false
					if live.ThreatMgr != nil {
						live.ThreatMgr.ClearThreat()
					}
					killed = true
				} else {
					live.Health -= damage
					if next, changed := s.addCreatureRageLocked(live, live.Level, damage+absorbedDmg); changed {
						rageNext, rageChanged = next, true
					}
					// Unit::DealDamage (Unit.cpp:900-907): the evade
					// leash's last-damaged stamp — direct damage with
					// damage > 0 resets it; player-owned victims
					// (minions) are excluded from the arm.
					if damage > 0 && live.OwnerGUID == 0 {
						live.LastDamaged = now
					}
					if live.ThreatMgr == nil {
						live.ThreatMgr = NewThreatManager(live)
					}
					// Unit::DealDamage (Unit.cpp:906): the victim's
					// threat manager adds threat for the attacker — the
					// creature attacker, not its owner — the funnel
					// precedent (damage_shield.go:672-713), with the
					// pet twin's NORMAL-school multiplier.
					wasInCombat := live.InCombat
					if live.ThreatMgr.OwnerCanHaveThreatList() {
						threat := float32(damage) * s.creatureThreatMultiplier(live.Map, live.InstanceID, motion.GUID, 1)
						live.InCombat = true
						passive := isCreaturePassive(live)
						switched, newVictim := s.creatureAddThreat(live, motion.GUID, threat, true, nil, motion)
						// Creature::AtEngage (Creature.cpp:3435-3436,
						// 3446-3447): a fresh DealDamage engage dismounts
						// and re-homes.
						if !wasInCombat {
							creatureAtEngage(live)
						}
						if switched && newVictim != live.TargetGUID {
							live.TargetGUID = newVictim
							entries := live.ThreatMgr.SortedEntriesAvailable()
							switchHighest = pendingHighestThreatUpdate{creature: live.GUID, highest: newVictim, mapID: live.Map, instanceID: live.InstanceID, x: live.X, y: live.Y, z: live.Z, list: entries, phase: live.PhaseMask}
							if !passive {
								switchStart = pendingAttackStart{creature: live.GUID, victim: newVictim, mapID: live.Map, instanceID: live.InstanceID, x: live.X, y: live.Y, z: live.Z, phase: live.PhaseMask}
							}
						}
					}
				}
				liveNewHealth = live.Health
				liveX, liveY, liveZ = live.X, live.Y, live.Z
				liveFlags = live.DynamicFlags
			}
			s.motionMu.Unlock()
			s.broadcastPendingHighestThreatUpdates(switchHighest)
			s.broadcastPendingAttackStarts(switchStart)
			if live == nil {
				damage = 0
			} else if killed {
				target.IsDead = true
				s.procCreatureLethalDamageAuras(victimKey, 0, damage, liveMaxHealth)
				s.stopCreatureMotionInInstance(motion.Map, motion.InstanceID, target.GUID, liveX, liveY, liveZ)
				s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, target.GUID, map[int]uint32{unitFieldHealth: 0, unitFieldDynamicFlags: liveFlags})
				s.broadcastThreatClearInInstance(motion.Map, motion.InstanceID, liveX, liveY, liveZ, target.GUID, live.PhaseMask)
				if liveCreatureType != creatureTypeCritter {
					s.fireCreatureMeleeAuraProcs(ctx, motion, target.GUID, procEventInfo{typeMask: procFlagKill, spellTypeMask: procSpellTypeMaskAll, spellPhaseMask: procSpellPhaseNone, hitMask: procHitNone, actorGUID: motion.GUID})
					s.fireCreatureMeleeAuraProcs(ctx, live, motion.GUID, procEventInfo{typeMask: procFlagKilled, spellTypeMask: procSpellTypeMaskAll, spellPhaseMask: procSpellPhaseNone, hitMask: procHitNone, actorGUID: motion.GUID})
				}
				s.fireCreatureMeleeAuraProcs(ctx, live, target.GUID, procEventInfo{typeMask: procFlagDeath, spellTypeMask: procSpellTypeMaskAll, spellPhaseMask: procSpellPhaseNone, hitMask: procHitNone, actorGUID: live.GUID})
				s.clearCreatureAurasOnDeath(victimKey)
				s.removeThreatVictimFromAllLists(motion.Map, motion.InstanceID, target.GUID)
				s.clearCreatureDeathState(live)
				s.fireCreatureTargetDied(ctx, motion, s.luaMotionCreature(live))
				// SmartAI::KilledUnit (SmartAI.cpp:578-581): the branch arm
				// (Unit.cpp:11385-11387) plus the pet-arm double for a
				// player-owned killer (Unit.cpp:11324-11335). The Eluna twin
				// fires once on this melee path; the pet arm rides C++.
				if motion.OwnerGUID != 0 {
					s.smartKilledUnit(ctx, motion, target.GUID)
				}
				s.smartKilledUnit(ctx, motion, target.GUID)
				// SmartAI::JustDied (SmartAI.cpp:570-575): ProcessEventsFor
				// (SMART_EVENT_DEATH, killer) — Unit::Kill's JustDied leg
				// (Unit.cpp:11389-11391, after the KilledUnit arm, before the
				// Eluna Died fire below). The dispatch no-ops for non-SmartAI
				// victims (smartStateFor returns nil).
				s.smartJustDied(ctx, live, motion.GUID)
				// Unit::Kill's SummonedCreatureDies leg (Unit.cpp:11393-11401):
				// right after ai->JustDied, a dead TempSummon notifies its
				// creature summoner's AI (SUMMONED_UNIT_DIES, 82); no-ops
				// unless the victim is a TempSummon.
				s.smartSummonedUnitDies(ctx, live)
				s.fireCreatureDiedByCreature(ctx, live, motion)
				if live.BossAI != nil {
					live.BossAI.OnDied(ctx, s, live)
				}
				s.fireCreatureDeathCast(ctx, live, motion.GUID)
				// GuardAI::JustDied (GuardAI.cpp:72-76): the zone-under-attack
				// leg, resolved through the killer motion's charmer/owner
				// player — the funnel leg, fired here because this melee
				// path skips onCreatureKilled. A wild-creature killer
				// resolves to no player and broadcasts nothing.
				s.fireGuardDeathBroadcast(live, motion)
				s.recordCreatureKillLoot(live, motion)
				s.grantCreatureKillReward(ctx, live, motion)
				s.bindInstanceOnNoFunnelKill(ctx, live, motion)
				s.creditNoFunnelKillingBlow(motion)
				s.handleNoFunnelBattlegroundKill(live, motion)
				// Creature::RemoveCorpse schedules the respawn for every
				// death (boss_ai.go precedent: the owner path gets it from
				// onCreatureKilled); placed ahead of the dead-leg stamp, so
				// the respawn legs run before the stamp like on that path.
				respawnHealth := liveMaxHealth
				if respawnHealth == 0 {
					respawnHealth = 1
				}
				if live.InstanceID == 0 {
					s.scheduleCreatureRespawn(ctx, uint32(target.GUID&0x00FFFFFF), respawnHealth, time.Now())
				} else {
					s.scheduleInstanceCreatureRespawn(ctx, combatTarget{GUID: target.GUID, Map: motion.Map, InstanceID: live.InstanceID, X: liveX, Y: liveY, Z: liveZ, Health: 0, MaxHealth: liveMaxHealth, Level: liveLevel}, respawnHealth, time.Now())
				}
				// TempSummon corpse/dead legs (TemporarySummon.cpp:66-170):
				// this melee path runs no session death funnel, so a slain
				// temp summon would otherwise keep its first-observation
				// stamp as the only timer start (types 1/4 lingering to
				// the prune). Placed last, mirroring the onCreatureKilled
				// tail stamp.
				s.checkDeadTempSummon(ctx, live, time.Now())
			} else {
				healthUpdate := map[int]uint32{unitFieldHealth: liveNewHealth}
				if rageChanged {
					healthUpdate[unitFieldPower1+powerRage] = rageNext
				}
				s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, target.GUID, healthUpdate)
				s.procCreatureDirectDamageAuras(victimKey, 0, damage, liveMaxHealth)
			}
		}
	}
	// Unit::DealMeleeDamage (Unit.cpp:1555-1579): a wild creature's
	// melee hit from behind can daze the victim (SPELL_DAZED 1604,
	// triggered). Fires on normal/crit/crushing/glancing outcomes;
	// the 20% base (0.65*level+0.5 below 30) scales by the
	// attacker/victim skill ratio x0.16, clamped to [0,40] — the ratio
	// is attacker max skill (5/level) over the victim's defense skill
	// (Unit::GetDefenseSkillValue, Unit.cpp:2638/1535), so defense
	// rating lowers the daze chance. Pets and charmed
	// creatures are player-controlled and never daze (C++
	// !IsControlledByPlayer, boss_ai.go:creatureIsPlayerControlled).
	// The !victim->IsVehicle() arm (Unit.cpp:1526) is the victim's own
	// vehicle kit (Unit.cpp:842) — a player driving a multi-passenger
	// mount is a vehicle base and cannot be dazed, a mere passenger
	// carries no kit and still can be. Creature victims daze too
	// (Unit.cpp:1525: player OR !isWorldBoss); the behind-arc test
	// reads the victim motion's orientation and the world-boss gate
	// is type_flags BOSS_MOB (Creature.cpp:2353) and !IsPet() via the
	// motionIsPet twin (Unit.h:839).
	victimBehind := false
	victimWorldBoss := false
	if isPlayerVictim {
		victimBehind = !hasInArc(target.Sess.player.Orientation, target.Sess.player.X, target.Sess.player.Y, motion.X, motion.Y, math.Pi)
	} else if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
		victimBehind = !hasInArc(vm.Orientation, vm.X, vm.Y, motion.X, motion.Y, math.Pi)
		victimWorldBoss = vm.TypeFlags&creatureTypeFlagBossMob != 0 && !motionIsPet(vm)
	}
	if (isPlayerVictim || !victimWorldBoss) &&
		(outcome == protocol.MeleeHitNormal || outcome == protocol.MeleeHitCrit ||
			outcome == protocol.MeleeHitCrushing || outcome == protocol.MeleeHitGlancing) &&
		!creatureIsPlayerControlled(motion) &&
		s.getVehicleKit(target.Map, target.InstanceID, target.GUID) == nil &&
		!victimInFlight &&
		victimBehind {
		victimLvl := float64(targetLevel)
		if victimLvl < 1 {
			victimLvl = 1
		}
		attackerLvl := float64(motion.Level)
		if attackerLvl < 1 {
			attackerLvl = 1
		}
		dazeChance := 20.0
		if victimLvl < 30 {
			dazeChance = 0.65*victimLvl + 0.5
		}
		victimDefense := victimLvl * 5
		if isPlayerVictim && target.Sess != nil {
			if def := target.Sess.defenseSkillValue(false); def > 0 {
				victimDefense = float64(def)
			}
		} else if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
			// GetCreatureDefense (Creature.cpp:3716): a bot victim's
			// defense stat lowers the daze chance (Unit.cpp:1535).
			if def := s.creatureDefense(vm); def > 0 {
				victimDefense = float64(def)
			}
		}
		dazeChance *= attackerLvl * 5 / victimDefense * 0.16
		if dazeChance < 0 {
			dazeChance = 0
		}
		if dazeChance > 40 {
			dazeChance = 40
		}
		if rand.Float64()*100 < dazeChance {
			s.castCreatureSpellTriggered(ctx, motion, 1604, target.GUID)
		}
	}
	// CastCreatureItemCombatSpell (Creature.cpp:3745) npcbot arm of
	// DealMeleeDamage (Unit.cpp:1550-1556): a bot attacker's equip
	// chance-on-hit spells evaluate on a damaging swing — the
	// PROC_FLAG_TAKEN_DAMAGE gate is pre-absorb (Unit.cpp:1430), so
	// a fully absorbed swing still procs; an in-flight victim
	// returns before this leg. Creatures swing BASE_ATTACK only
	// (offhand twin included).
	if !victimInFlight && shieldGateDamage+absorbedDmg > 0 {
		swingType := protocol.BaseAttack
		if offhand {
			swingType = protocol.OffAttack
		}
		s.castCreatureItemCombatSpells(ctx, motion, target.GUID, swingType, true)
	}
	// Unit::ProcSkillsAndAuras (Unit.cpp:2169) — the actor leg for a
	// creature melee swing: TriggerAurasProcOnEvent with ProcAttacker
	// = PROC_FLAG_DONE_MELEE_AUTO_ATTACK |
	// PROC_FLAG_DONE_MAINHAND_ATTACK (Unit.cpp:1194; creatures swing
	// BASE_ATTACK only). Runs after damage is dealt, matching C++
	// (2169 follows DealMeleeDamage).
	s.fireCreatureMeleeAuraProcs(ctx, motion, target.GUID, procEventInfo{
		typeMask:       procFlagDoneMeleeAutoAttack | procFlagDoneMainhandAttack,
		schoolMask:     spellSchoolMaskNormal,
		spellTypeMask:  procSpellTypeNone,
		spellPhaseMask: procSpellPhaseNone,
		hitMask:        meleeOutcomeProcHitMask(outcome, hitInfo, targetState, blocked),
		actorGUID:      motion.GUID,
		damage:         damage,
	})
	// The victim leg of the same call: the player victim's own
	// Taken-side proc auras fire on the melee event
	// (PROC_FLAG_TAKEN_MELEE_AUTO_ATTACK, Unit.cpp:1195), the
	// trigger spell targeting the creature attacker.
	if isPlayerVictim && target.Sess != nil {
		target.Sess.procVictimAuraTriggers(ctx, motion.GUID, outcome, hitInfo, targetState, blocked, damage)
	} else if !isPlayerVictim {
		if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
			s.fireCreatureAuraProcLoop(ctx, vm, motion.GUID, procEventInfo{typeMask: takenMeleeTypeMask(damage), schoolMask: spellSchoolMaskNormal, spellTypeMask: procSpellTypeNone, spellPhaseMask: procSpellPhaseNone, hitMask: meleeOutcomeProcHitMask(outcome, hitInfo, targetState, blocked), actorGUID: motion.GUID, damage: damage})
		}
	}
	// Unit::DealMeleeDamage (Unit.cpp:1555-1600): the player
	// victim's SPELL_AURA_DAMAGE_SHIELD (15) effects strike the
	// creature attacker after a damaging melee hit, gated on the
	// pre-god post-absorb damage (see shieldGateDamage above).
	if isPlayerVictim && target.Sess != nil && shieldGateDamage > 0 {
		s.applyDamageShieldRetaliation(ctx,
			damageShieldSide{sess: target.Sess, isPlayer: true},
			damageShieldSide{key: creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID}},
			shieldGateDamage)
	}
	// Unit::DealMeleeDamage (Unit.cpp:1555-1600): the creature victim's
	// SPELL_AURA_DAMAGE_SHIELD (15) effects strike the attacker after a
	// damaging melee hit — the same gate as the player-victim arm above
	// (post-absorb damage; the victim's shields read the victim key, the
	// attacker carries the motion key).
	if !isPlayerVictim && shieldGateDamage > 0 {
		s.applyDamageShieldRetaliation(ctx,
			damageShieldSide{key: creatureAuraKey{Map: target.Map, InstanceID: target.InstanceID, GUID: target.GUID}},
			damageShieldSide{key: creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID}},
			shieldGateDamage)
	}
	// The attack-state-update packet itself is sent ahead of the damage
	// blocks above (Unit.cpp:2164 before 2166); only the victim's own
	// values update stays here, after the health mutation, so the client
	// still learns the post-damage health.
	if isPlayerVictim {
		target.Sess.sendPlayerUpdate()
	}
	// Unit::DealDamage (Unit.cpp:728-733): the victim's controlled
	// creatures are signaled OwnerAttackedBy on any non-DoT damage —
	// DealDamage is reached when the swing carries damage or absorb, but
	// never for an in-flight victim (DealMeleeDamage returns first,
	// Unit.cpp:1471-1478).
	if s != nil && isPlayerVictim && (shieldGateDamage > 0 || absorbedDmg > 0) && !victimInFlight {
		s.triggerPetDefensive(ctx, target.Map, target.InstanceID, target.GUID, motion.GUID, scripting.CreatureEventOnOwnerAttackedAt)
	}
	// An extra swing never re-arms the regular swing interval —
	// the C++ extra=true arm touches no timer (Unit.cpp:2180-2187
	// via HandleProcExtraAttackFor; the session twin preserves
	// lastSwing the same way, spells.go:21004) — so only a normal
	// swing stamps LastAttack here, where the timer gate it was
	// extracted from stamped it.
	if !extraAttack {
		if offhand {
			motion.LastOffhandAttack = now
		} else {
			motion.LastAttack = now
		}
	}
}

// creatureMeleeVictimPos mirrors stepCreatureMotion section 1's victim
// resolution (creaturemotion.go:5979-6002) for a GUID outside the motion
// tick: an online player resolves to their live session row, a live
// motion to the nil-session synth, so every Sess-guarded leg in the
// swing treats it as a creature victim. Nil when neither resolves.
func (s *Server) creatureMeleeVictimPos(mapID, instanceID uint32, guid uint64) *playerPos {
	if guid == 0 {
		return nil
	}
	if ts := s.findSessionByGUID(guid); ts != nil && ts.player != nil {
		return &playerPos{Map: ts.player.Map, InstanceID: ts.player.InstanceID, X: ts.player.X, Y: ts.player.Y, Z: ts.player.Z, GUID: guid, Level: ts.player.Level, IsDead: ts.isDeadOrGhost(), Sess: ts}
	}
	if vm := s.findCreatureMotion(mapID, instanceID, guid); vm != nil {
		return &playerPos{Map: vm.Map, InstanceID: vm.InstanceID, X: vm.X, Y: vm.Y, Z: vm.Z, GUID: vm.GUID, Level: uint8(vm.Level), IsDead: vm.Health == 0, FactionTemplate: vm.Faction}
	}
	return nil
}

// creatureMovementPreventedByCasting is Creature::IsMovementPreventedByCasting
// (Creature.cpp:3360-3376) for the chase-pause arm: a creature actively
// casting (now inside its CastingUntil window) cannot move — unless the cast
// is a move-allowed channel that is already active (CastingMoveAllowed,
// stamped at cast start from spellIsMoveAllowedChannel, plus
// ChannelStartAt: Unit.cpp:3249-3252 requires IsChannelActive(), which
// only holds after the cast timer). The move-allowed-channel check runs
// first in C++, so it beats the focus leg; a live spell focus
// (creatureMotionHasSpellFocus, the <=1s post-cast delay tail included)
// prevents movement even after the casting window closes, and the
// UNIT_STATE_CASTING window itself is the final leg.
func creatureMovementPreventedByCasting(motion *creatureMotion, now time.Time) bool {
	if motion == nil {
		return false
	}
	if now.Before(motion.CastingUntil) && motion.CastingMoveAllowed && !motion.ChannelStartAt.IsZero() && !now.Before(motion.ChannelStartAt) {
		return false
	}
	if creatureMotionHasSpellFocus(motion) {
		return true
	}
	return now.Before(motion.CastingUntil)
}

// creatureIsFalling is Unit::IsFalling (Unit.cpp:13313-13316) for a
// creature motion: the MOVEMENTFLAG_FALLING latch, the MOVEMENTFLAG_FALLING_FAR
// latch, OR the MoveFall spline marker (movespline->isFalling twin). The latch is set at MoveFall launch
// and cleared only when grounded or on a fly/gravity-disable transition,
// so it stays true across a mid-air supersede/stop that clears the marker.
func creatureIsFalling(motion *creatureMotion) bool {
	return motion != nil && (motion.Falling || motion.FallingFar || motion.ScriptMoveFalling)
}

// stepPossessedCreatureMelee is PossessedAI::UpdateAI
// (PassiveAI.cpp:59-68): with a victim, an invalid attack target
// AttackStops, otherwise DoMeleeAttackIfReady (UnitAI.cpp:61-82)
// swings when the victim is within melee range and the swing timer
// is ready. There is deliberately no pursuit: PossessedAI installs
// no chase generator, so an out-of-range victim simply is not swung
// at until the possessing player walks the creature into range.
// Validity here is the Go-expressible core of
// WorldObject::IsValidAttackTarget (Object.cpp:2930-3010): the
// victim resolves on the same map/instance, is not the creature
// itself, and is alive; the flag/faction arms ride the engage paths
// that set TargetGUID, as in the generic step's section 1. Swing
// cadence mirrors that section: attack-time aura factor, haste
// rescale, offhand arm for dual-wielders. Facing is the swing's own
// leg, which already skips possessed creatures (Unit.cpp:2147-2148).
func (s *Server) stepPossessedCreatureMelee(ctx context.Context, motion *creatureMotion, now time.Time) {
	if s == nil || motion == nil || motion.TargetGUID == 0 {
		return
	}
	target := s.creatureMeleeVictimPos(motion.Map, motion.InstanceID, motion.TargetGUID)
	if target == nil || target.GUID == motion.GUID || target.IsDead ||
		target.Map != motion.Map || target.InstanceID != motion.InstanceID {
		// PossessedAI::UpdateAI AttackStop arm: drop the victim and
		// the visual stare, broadcast the stop, re-open the
		// assistance latch (Unit::AttackStop, Unit.cpp:5772-5782).
		// Combat itself is untouched, as in C++.
		s.clearCreatureVisualTarget(motion)
		motion.AlreadyCallAssistance = false
		s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(motion.GUID, motion.TargetGUID, false), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
		motion.TargetGUID = 0
		return
	}
	victimReach := float32(1.5)
	if target.Sess != nil && target.Sess.player != nil && target.Sess.player.CombatReach > 0 {
		victimReach = target.Sess.player.CombatReach
	} else if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, target.GUID); vm != nil && vm.CombatReach > 0 {
		victimReach = vm.CombatReach
	}
	// UnitAI::DoMeleeAttackIfReady gates on IsWithinMeleeRange
	// (Unit.cpp:599-612) at the creature's true position; a spline
	// still in flight means the client-driven position has not
	// arrived, the same hold the generic swing gate applies.
	if motion.Moving && now.Before(motion.MoveEnds) {
		return
	}
	if distance3D(motion.X, motion.Y, motion.Z, target.X, target.Y, target.Z) > calcMeleeRange(motion.CombatReach, victimReach) {
		return
	}
	attackTime := time.Duration(float64(motion.AttackTime)*s.creatureAttackTimeFactor(creatureAuraKeyForMotion(motion))) * time.Millisecond
	if attackTime <= 0 {
		attackTime = 2 * time.Second
	}
	// Aura 9 scales BASE_ATTACK only (SpellAuraEffects.cpp:3980): the
	// offhand arm folds its own factor and rescales on its own state.
	offhandAttackTime := time.Duration(float64(motion.AttackTime)*s.creatureAttackTimeFactorArm(creatureAuraKeyForMotion(motion), true)) * time.Millisecond
	if offhandAttackTime <= 0 {
		offhandAttackTime = 2 * time.Second
	}
	motion.swingState.rescaleSwingTimers([]*time.Time{&motion.LastAttack}, time.Duration(motion.AttackTime)*time.Millisecond, attackTime, now)
	motion.offhandSwingState.rescaleSwingTimers([]*time.Time{&motion.LastOffhandAttack}, time.Duration(motion.AttackTime)*time.Millisecond, offhandAttackTime, now)
	if motion.LastAttack.IsZero() || now.Sub(motion.LastAttack) >= attackTime {
		s.executeCreatureMeleeSwing(ctx, motion, target, now, false, false)
	}
	if motion.canDualWield() {
		if motion.LastOffhandAttack.IsZero() {
			baseAttackTime := time.Duration(motion.AttackTime) * time.Millisecond
			if baseAttackTime <= 0 {
				baseAttackTime = 2 * time.Second
			}
			motion.LastOffhandAttack = now.Add(-(offhandAttackTime - baseAttackTime/2))
		}
		if now.Sub(motion.LastOffhandAttack) >= offhandAttackTime {
			s.executeCreatureMeleeSwing(ctx, motion, target, now, false, true)
		}
	}
}

func (s *Server) stepCreatureMotion(ctx context.Context, motion *creatureMotion, players []playerPos, now time.Time, summoned bool) {
	if motion == nil {
		return
	}
	// Map::CreatureRelocation (Map.cpp:1137 same-cell, move-list
	// completion :1297) ends in UpdateObjectVisibility(false): a step
	// that moved the creature leaves the deferred notify mark
	// ProcessRelocationNotifies consumes on the grid timer, so a
	// creature walking into a stationary observer's range creates
	// there instead of sending movement for an unknown GUID.
	startX, startY := motion.X, motion.Y
	defer func() {
		if motion.Health > 0 && (motion.X != startX || motion.Y != startY) {
			s.updateUnitVisibility(ctx, motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, false)
		}
	}()
	// A vehicle passenger carries a stamped TransportGUID (the vehicle
	// base, VehicleJoinEvent :865-869), but it still steps: this gate is
	// for real transport riders only, whose movement the transport arm
	// drives. Seated turrets keep their AIUpdate.
	if motion.TransportGUID != 0 && motion.VehicleGUID == 0 {
		motion.Moving = false
		return
	}
	if motion.MaxHealth == 0 {
		health := uint32(math.Max(float64(motion.Level)*30, 42))
		motion.Health, motion.MaxHealth = health, health
		motion.BaseMaxHealth = health
	}
	if motion.Health == 0 {
		// PossessedAI::JustDied (PassiveAI.cpp:70-74) on the kill
		// funnel path, which sets UNIT_DYNFLAG_LOOTABLE without
		// calling applyCreatureDeathState: a corpse that died
		// possessed drops the lootable bit on its first dead step.
		// (If the death aura strip already uncharmed it, Possessed
		// reads false and the bit stands — the funnel order there
		// is outside this file.)
		if motion.Possessed && motion.DynamicFlags&unitDynFlagLootable != 0 {
			motion.DynamicFlags &^= unitDynFlagLootable
			s.broadcastCreatureValuesUpdateInInstance(motion.Map, motion.InstanceID, motion.GUID, map[int]uint32{unitFieldDynamicFlags: motion.DynamicFlags})
		}
		motion.InCombat = false
		motion.TargetGUID = 0
		motion.Moving = false
		// A dead creature never finalizes its rotation: the
		// movementInform=false Finalize on death (MotionMaster::Clear).
		motion.RotateUntil = time.Time{}
		motion.ScriptChaseTargetGUID = 0
		motion.ScriptChaseDist = 0
		motion.ScriptChaseAngle = 0
		motion.ScriptFollowTargetGUID = 0
		motion.ScriptFollowDist = 0
		motion.ScriptFollowAngle = 0
		// ChaseMovementGenerator::Initialize (ChaseMovementGenerator
		// .cpp:79-85) sets INFORM_ENABLED on every install; the
		// generator dies with the creature, so the arrival latches
		// reset with it.
		motion.ChaseInformed = false
		motion.ChaseArrived = false
		// MotionMaster::Clear finalizes the generators too: a deferred
		// Point/Home launch dies with the creature instead of retrying
		// on respawn.
		clearPendingScriptMove(motion)
		return
	}
	// SmartAI::UpdateAI (SmartAI.cpp:284-303) runs GetScript()->OnUpdate
	// (SmartScript.cpp:3676) every tick; the SmartAI engine (smart_ai.go)
	// drives the UPDATE/UPDATE_IC/UPDATE_OOC/HEALTH_PCT/RANGE timers here.
	// motionMu is not held on this path.
	s.smartUpdateTimers(ctx, motion, now)
	// TempSummon::Update timed arms (TemporarySummon.cpp:66-170): the
	// script-summon bridge stamps the timer only for the timed family
	// (0/1/2/3) — the corpse/dead legs run in checkDeadTempSummon via
	// the summoned passes (dead motions never reach this head) and
	// MANUAL (7) carries no timer. A fired timer ends the motion's
	// tick. motionMu is not held on this path.
	// No lifetime conjunct: a timed-family type with a zero duration
	// arms ExpiresAt at spawn and unsummons on the first tick
	// (m_timer 0 <= diff, TemporarySummon.cpp:80-168).
	if motion.IsTempSummon && motion.TempSummonType <= 3 {
		if s.checkTempSummonExpiry(ctx, motion, now) {
			return
		}
	}
	// VehicleAI::UpdateAI runs even while the vehicle is mounted
	// (CombatAI.cpp:278), ahead of the charm gate below: a spell-charmed
	// vehicle still runs its condition/dismiss arms in C++.
	// Spell::finish (Spell.cpp:3916) releases the spell focus when a
	// channeled cast ends (ReleaseSpellFocus(this), withDelay=true);
	// Go has no creature channel-end event, so the motion tick
	// releases the focus when the stamped channel expires. The
	// identity guard keeps a newer cast's focus untouched, and an
	// unstamped (infinite) channel releases only via interrupt or
	// cancel, as in C++.
	if motion.Health > 0 && motion.ChannelSpellID != 0 && !motion.ChannelUntil.IsZero() && !now.Before(motion.ChannelUntil) && s.creatureHasSpellFocus(motion, motion.ChannelSpellID) {
		s.creatureReleaseSpellFocus(motion, motion.ChannelSpellID, true, now)
	}
	// Creature::Update (Creature.cpp:824-829): a released focus
	// re-acquires its saved target when the delay tail expires.
	if motion.Health > 0 && !motion.SpellFocusDelayUntil.IsZero() && !now.Before(motion.SpellFocusDelayUntil) {
		s.creatureReacquireSpellFocusTarget(motion)
	}
	if s.stepVehicleAI(ctx, motion, now) {
		return
	}
	// Creature::UpdateMovementFlags (Creature.cpp:2782): a creature under
	// direct client control (Unit::m_playerMovingMe, Unit.h:1762 —
	// possess effects and driven vehicles) keeps its script-set flags.
	// Plain charm does not set it, so only the possess marker gates the
	// fold here; motion.Possessed is set only by the CHARM_TYPE_POSSESS
	// arm (charmCreatureFaction). A driven vehicle base has no per-motion
	// driver marker in Go, so that leg stays uncovered.
	if motion.Possessed {
		// PossessedAI::UpdateAI (PassiveAI.cpp:59-68): no follow, no
		// chase, no wander — the client drives movement — but a live
		// victim still takes DoMeleeAttackIfReady swings. The rest
		// of the step (regen/pulse/Lua AIUpdate above, movement-flag
		// fold) stays suppressed exactly as before this leg existed.
		s.stepPossessedCreatureMelee(ctx, motion, now)
		return
	}
	if motion.FlagsExtra&creatureFlagExtraNoMoveFlagsUpdate == 0 {
		// Creature::UpdateMovementFlags fly/gravity/hover legs
		// (Creature.cpp:2779-2816), same gate and cadence as the swim
		// leg below (every Creature::Update). ground is the GetFloorZ
		// twin (Object.cpp:3647-3652): the static floor first
		// (mapStaticFloorZ), falling back to the Map::GetHeight twin
		// when it fails to resolve — the dynamic game-object-floor leg
		// (Map::GetGameObjectFloor, Map.h:576) has no Go model, so the
		// bounded-ray height stands in for it. A failed lookup keeps
		// the current flags. The !IsFalling() gate (:2795) reads
		// creatureIsFalling (Unit::IsFalling twin, Unit.cpp:13313-13316:
		// the FALLING latch OR the MoveFall spline marker), and the
		// !isInAir RemoveUnitMovementFlag(FALLING) leg (:2813-2814)
		// clears the latch below, ahead of the swim leg. The hover-height
		// Z fold (Unit.cpp:13789-13803) rides the hover flips below via
		// creatureHoverHeightFold, the SetHover bridge's helper.
		ground, groundOK := s.worldObjectFloorZ(motion.Map, motion.X, motion.Y, motion.Z, creatureCollisionHeightOrDefault(s, motion))
		if groundOK {
			canHover := motion.MoveGround == 2 || motion.Hovering // Creature::CanHover (Creature.h:107)
			hoverH := float32(0)
			if canHover {
				hoverH = motion.HoverHeight
			}
			isInAir := creatureIsInAir(motion.Z, ground, hoverH)
			hasHoverAura := s.creatureHasAuraType(creatureAuraKeyForMotion(motion), spellAuraHover)
			gravityBefore, hoverBefore := motion.GravityDisabled, motion.Hovering
			if motion.MoveFlight != 0 && isInAir && !creatureIsFalling(motion) { // IsFlightAllowed (CreatureData.h:128), !IsFalling (Creature.cpp:2803)
				if motion.MoveFlight == 2 { // CreatureFlightMovementType::CanFly
					if !motion.Flying {
						motion.Flying = true
						syncCreatureMovementInfoFlag(motion, movementCanFly, true)
						// Unit::SetCanFly(true) clears FALLING (Unit.cpp:13748).
						motion.Falling = false
						motion.MoveFlagsRaw &^= movementFalling
						syncCreatureMovementInfoFlag(motion, movementFalling, false)
						s.broadcastCreatureSplineMove(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID, protocol.OpcodeSMSG_SPLINE_MOVE_SET_FLYING, motion.PhaseMask)
					}
				} else if !motion.GravityDisabled { // DisableGravity
					motion.GravityDisabled = true
					syncCreatureMovementInfoFlag(motion, movementDisableGravity, true)
					// Unit::SetDisableGravity(true) clears FALLING (Unit.cpp:13720).
					motion.Falling = false
					motion.MoveFlagsRaw &^= movementFalling
					syncCreatureMovementInfoFlag(motion, movementFalling, false)
					s.broadcastCreatureSplineMove(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID, protocol.OpcodeSMSG_SPLINE_MOVE_GRAVITY_DISABLE, motion.PhaseMask)
				}
				if !hasHoverAura && motion.Hovering {
					motion.Hovering = false
					syncCreatureMovementInfoFlag(motion, movementHover, false)
					s.creatureHoverHeightFold(motion, false, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.Orientation, motion.GUID, motion.HoverHeight)
					s.broadcastCreatureSplineMove(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID, protocol.OpcodeSMSG_SPLINE_MOVE_UNSET_HOVER, motion.PhaseMask)
				}
			} else {
				if motion.Flying {
					motion.Flying = false
					syncCreatureMovementInfoFlag(motion, movementCanFly, false)
					// SetCanFly(false) MASK_MOVING_FLY clear (:13751).
					maskMovingFly := movementFlying | movementAscending | movementDescending
					syncCreatureMovementInfoFlag(motion, maskMovingFly, false)
					motion.MoveFlagsRaw &^= maskMovingFly
					s.broadcastCreatureSplineMove(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID, protocol.OpcodeSMSG_SPLINE_MOVE_UNSET_FLYING, motion.PhaseMask)
				}
				if motion.GravityDisabled {
					motion.GravityDisabled = false
					syncCreatureMovementInfoFlag(motion, movementDisableGravity, false)
					s.broadcastCreatureSplineMove(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID, protocol.OpcodeSMSG_SPLINE_MOVE_GRAVITY_ENABLE, motion.PhaseMask)
				}
				if motion.Health > 0 && (canHover || hasHoverAura) && !motion.Hovering {
					motion.Hovering = true
					syncCreatureMovementInfoFlag(motion, movementHover, true)
					s.creatureHoverHeightFold(motion, true, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.Orientation, motion.GUID, motion.HoverHeight)
					s.broadcastCreatureSplineMove(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID, protocol.OpcodeSMSG_SPLINE_MOVE_SET_HOVER, motion.PhaseMask)
				}
			}
			// The Creature::SetHover/SetDisableGravity calls above fold
			// the animation tier (Creature.cpp:2795-2810 via :3030-3037
			// / :3110-3117); the helper recomputes it once from the
			// final flags, matching C++'s coalesced values update
			// (SetByteValue marks the field only on change).
			if motion.GravityDisabled != gravityBefore || motion.Hovering != hoverBefore {
				s.creatureFoldAnimationTier(motion)
			}
			// Creature::UpdateMovementFlags (Creature.cpp:2813-2814): once the
			// creature is no longer in the air, the FALLING flag clears — after
			// the fly/gravity/hover legs above, before the swim leg below. The
			// latch is the only FALLING state: the spline marker clears on
			// launch/abort and never reaches this leg.
			if !isInAir {
				motion.Falling = false
				motion.MoveFlagsRaw &^= movementFalling
				syncCreatureMovementInfoFlag(motion, movementFalling, false)
			}
		}
		// Creature::UpdateMovementFlags swim leg (Creature.cpp:2779-2816):
		// SetSwim(IsSwimAllowed() && IsInWater()) — the movement-template
		// Swim flag (motion.MoveSwim, creature_template_movement.Swim) and
		// the map liquid state. C++ runs this leg LAST (:2816), after the
		// fly/gravity/hover legs above, so a tick that flips both swim and
		// fly broadcasts the fly packets first. The C++ gates ride along:
		// a player-controlled creature (m_playerMovingMe) keeps script-set
		// flags — the possess early-return above covers direct client
		// control — and CREATURE_FLAG_EXTRA_NO_MOVE_FLAGS_UPDATE leaves the
		// flag to scripts. A flip broadcasts SMSG_SPLINE_MOVE_START_SWIM/STOP_SWIM,
		// the SetSwim bridge's packet. Residual: a driven vehicle base has
		// no per-motion driver marker in Go, so C++'s m_playerMovingMe skip
		// does not cover it here; its splines never launch from this path.
		wantSwim := motion.MoveSwim && s.mapUnitIsInWater(motion.Map, motion.X, motion.Y, motion.Z)
		if wantSwim != motion.Swimming {
			motion.Swimming = wantSwim
			syncCreatureMovementInfoFlag(motion, movementSwimming, wantSwim)
			opcode := protocol.OpcodeSMSG_SPLINE_MOVE_STOP_SWIM
			if wantSwim {
				opcode = protocol.OpcodeSMSG_SPLINE_MOVE_START_SWIM
			}
			s.broadcastCreatureSplineMove(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID, opcode, motion.PhaseMask)
		}
	}
	// A plain-charmed creature runs PetAI, not CreatureAI::UpdateVictim:
	// PetAI has no passive-stop, and REACT_PASSIVE still attacks on
	// explicit command (PetAI.cpp:504-505) — the arm below would wipe
	// a commanded attack the tick after it was ordered. VehicleAI
	// charmed keeps its AI and the arm (its react is not charm-forced
	// in the diversion sense; isVehicleAI mirrors the ev7 gate).
	if isCreaturePassive(motion) && motion.InCombat && !(motion.Charmed && !s.isVehicleAI(motion)) {
		// CreatureAI::UpdateVictim (CreatureAI.cpp:240-264): REACT_PASSIVE
		// while engaged stops attacking but does NOT drop combat — the
		// threat list and IsInCombat() survive the phase (devourer wailing
		// souls, midnight, baltharus clone, ...). The old threat-wipe +
		// combat-drop predates the creature:SetReactState Lua bridge and
		// broke every scripted mid-combat passive phase (threat wiped,
		// combat bounced, boss re-acquired from scratch). This is the
		// AttackStop twin (:259-261); victim re-selection stays gated in
		// the threat-update step below. Unit::AttackStop (Unit.cpp:5772)
		// clears the visual stare target (UNIT_FIELD_TARGET) ahead of the
		// stop packet — a passive phase drops the stare like any attack stop.
		s.clearCreatureVisualTarget(motion)
		if motion.TargetGUID != 0 {
			// Unit::AttackStop (Unit.cpp:5779-5782) resets the
			// once-per-engagement assistance latch ahead of the stop
			// packet — a passive phase re-opens CallAssistance for new
			// attackers, like the creature:AttackStop() Lua bridge; gated
			// on an actual stop (C++ !m_attacking early-return).
			motion.AlreadyCallAssistance = false
			s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(motion.GUID, motion.TargetGUID, false), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
			motion.TargetGUID = 0
			// Only the chase stops with its victim (HasLostTarget,
			// ChaseMovementGenerator.cpp:105-113); a scripted point, jump or
			// wander leg flies on and still informs on landing.
			if motion.ScriptMoveType == 0 || motion.ScriptMoveType == movementGeneratorChase {
				s.stopCreatureSpline(motion)
			}
		}
	}

	// Proximity MIOS dispatch (relocation worker): runs ahead of the
	// ev7 hook and the combat swing so it fires in and out of
	// combat, like C++; the ev7 veto must not suppress it.
	s.stepCreatureMoveInLOSProximity(ctx, motion, players, now)

	// Eluna CREATURE_EVENT_ON_AIUPDATE (7): ElunaCreatureAI::UpdateAI
	// (ElunaCreatureAI.h:37-68) fires (event, creature, diff) on every AI
	// tick; a boolean true vetoes ScriptedAI::UpdateAI(diff) — the
	// UpdateVictim + DoMeleeAttackIfReady step below. C++ installs the
	// Eluna AI (and thus runs the hook) only for creatures with bindings
	// (Eluna::GetAI, LuaEngine.cpp:1219-1236), so Go pre-checks
	// Runtime.HasHook on both binding keys — the START_HOOK
	// HasBindingsFor twin — and skips the Lua call entirely when nothing
	// is registered. diff is the world-tick delta in ms (C++ uint32
	// diff); the sweep runs on the 100ms world tick. Both binding families
	// fire (entry, then unique), matching SetupStack's merged call list.
	// A veto skips the rest of the step; C++ movement generators run
	// outside the veto, but Go's step fuses movement with the AI update,
	// so the veto also pauses motion — documented delta.
	// Charmed creatures lose the scripted AI: CreatureAI::OnCharmed
	// (CreatureAI.cpp:54-70) schedules the AI change and PetAI ticks
	// instead (Unit::UpdateCharmAI, Unit.cpp:9857-9899), so ev7 must
	// not fire while plain-charmed. VehicleAI::OnCharmed
	// (CombatAI.cpp:295) schedules nothing — a charmed vehicle keeps
	// its AI (and ev7). Possessed already early-returned above.
	if s != nil && s.Features != nil && s.Features.Scripts != nil && (!motion.Charmed || s.isVehicleAI(motion)) {
		scripts := s.Features.Scripts
		entryKind := "creature:" + strconv.FormatUint(uint64(motion.Entry), 10)
		uniqueKind := "creature_unique:" + strconv.FormatUint(motion.GUID, 10) + ":" + strconv.FormatUint(uint64(motion.InstanceID), 10)
		if scripts.HasHook(entryKind, scripting.CreatureEventOnAIUpdate) || scripts.HasHook(uniqueKind, scripting.CreatureEventOnAIUpdate) {
			creature := s.luaMotionCreature(motion)
			if creature != nil {
				args := []any{scripting.CreatureEventOnAIUpdate, creature, uint32(100)}
				results, _ := scripts.TriggerCreatureEvent(ctx, motion.Entry, scripting.CreatureEventOnAIUpdate, args...)
				uniqueResults, _ := scripts.TriggerUniqueCreatureEvent(ctx, motion.GUID, motion.InstanceID, scripting.CreatureEventOnAIUpdate, args...)
				if luaHookVeto(results) || luaHookVeto(uniqueResults) {
					return
				}
			}
		}
	}

	s.stepCreatureRegen(motion)
	s.stepCreatureCombatPulse(ctx, motion, players)

	// A creature seated on a vehicle does not move itself: its position
	// is owned by the base (Vehicle::RelocatePassengers, Vehicle.cpp:554),
	// and Go's relocatePassengers/syncCreatureVehiclePassengers twin
	// drives it. The gate sits after regen, the combat pulse and the
	// Lua AIUpdate fire above, so a seated turret still regenerates,
	// pulses and runs scripted casts; only the engine pursuit, wander,
	// waypoint and flee movement below is suppressed. The transport
	// gate at the head is the precedent (transport passengers do not
	// step at all); seated accessories keep the earlier arms because
	// their Lua AIUpdate is the turret-cast path.
	if motion.VehicleGUID != 0 {
		motion.Moving = false
		return
	}

	// Pet AI handling if this creature is a player pet. Temp summons are
	// not pets (UNIT_MASK_SUMMON, not UNIT_MASK_PET), so the summoned
	// step skips this diversion: a summoned guardian must not follow its
	// summoner or run aggressive-pet acquisition like a hunter pet.
	// Exception: a CHARMED summon — Unit::UpdateCharmAI (Unit.cpp:9857)
	// replaces a charmed creature's AI with PetAI (PossessedAI only for
	// possessed/vehicle), so it rides the diversion and follows its
	// charmer (charm overwrites OwnerGUID with the charmer, banking the
	// summoner in CharmOwnerGUID) instead of running guardian AI. The
	// Charmed && OwnerGUID == 0 gate above never fires — charm always
	// sets OwnerGUID — so it is not the charm gate; this diversion is.
	// VehicleAI::OnCharmed (CombatAI.cpp:295-306) overrides without
	// scheduling an AI change, so a charmed vehicle keeps VehicleAI —
	// it never becomes PetAI the way a charmed non-vehicle does (base
	// CreatureAI::OnCharmed -> ScheduleAIChange -> UpdateCharmAI ->
	// PetAI). A charmed vehicle must therefore not ride this
	// diversion: its step already ran the vehicle arms above, and
	// follow-owner/aggressive-pet AI would be a second, wrong AI.
	if motion.Charmed && (motion.AIName == "NullCreatureAI" || motion.AIName == "TriggerAI") {
		// NullCreatureAI::OnCharmed (PassiveAI.h:65) overrides without
		// scheduling an AI change: the null AI stays on top while
		// charmed — no PetAI follow, no commanded attack. The pet
		// diversion below would run full pet follow/combat as a
		// second AI. SmartAI likewise stays (SmartAI.cpp:672) but
		// its OnCharmed MoveFollows the charmer, which the diversion
		// now approximates with assist passive-gated; its
		// no-chase commanded-attack arm (SmartAI.cpp:593-601) is a
		// documented residual.
		motion.Moving = false
		return
	}
	if motion.OwnerGUID != 0 && (!summoned || motion.Charmed) && !(motion.Charmed && s.isVehicleAI(motion)) {
		s.updatePetMotion(ctx, motion, players, now)
		return
	}
	// ThreatManager::Update (ThreatManager.cpp:199-209): the 1s AI-tick
	// re-runs victim selection (UpdateVictim -> ReselectVictim, 516-585).
	// The tick is the only C++ path that re-gates the whole list, so it
	// catches current-victim threat decay, taunt-aura expiry, and fixate
	// changes the eager AddThreat gate never revisits.
	// VehicleAI::UpdateAI (CombatAI.cpp:278-293) never calls UpdateVictim, so
	// a vehicle in combat keeps whatever victim damage set and never
	// re-selects one or broadcasts ATTACK_START from the threat tick.
	if motion.InCombat && motion.ThreatMgr != nil && !s.isVehicleAI(motion) {
		inMeleeOf := func(victimGUID uint64) bool {
			for i := range players {
				if players[i].GUID != victimGUID || players[i].Sess == nil || players[i].Sess.player == nil {
					continue
				}
				dist := distance3D(motion.X, motion.Y, motion.Z, players[i].X, players[i].Y, players[i].Z)
				return inMeleeThreatRange(motion.CombatReach, players[i].Sess.player.CombatReach, dist)
			}
			// Creature-victim fallback (funnel S2): the victim is a motion, not
			// a player row, so its combat reach comes from the motion map.
			if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, victimGUID); vm != nil && vm.Health > 0 {
				dist := distance3D(motion.X, motion.Y, motion.Z, vm.X, vm.Y, vm.Z)
				return inMeleeThreatRange(motion.CombatReach, vm.CombatReach, dist)
			}
			return false
		}
		// CreatureAI::UpdateVictim (CreatureAI.cpp:251-257): the
		// aggressive leg SelectVictim()s and AttackStarts a differing
		// victim; the REACT_PASSIVE leg performs no selection — a passive
		// creature stays stopped until the script restores an attacking
		// react state, then resumes on the manager's current victim (the
		// threat list survived the phase, so switched never fires for the
		// resume).
		passive := isCreaturePassive(motion)
		// ThreatReference::ShouldBeOffline arms (ThreatManager.cpp:
		// 101-110): refresh the offline set every step tick while
		// InCombat, ahead of the 1s reselect, so a victim that phases
		// out or stops being detectable stops being picked and one
		// that phases back in or breaks stealth is pickable again.
		// The phase arm (CanNeverSee head), the CanDetect detect
		// arms, the P3 arms (_IsTargetAcceptable, CanCreatureAttack,
		// FlagsAllowFighting) and the CanSeeOrDetect head arms
		// (ghost, always-visible exemption) union here; the manager
		// stores the set only and evaluation lives here with
		// motion/session context (see threat.go seam). The
		// always-visible exemption lifts detect flags only: phase
		// precedes always-visible in CanSeeOrDetect, and the P3
		// arms are separate ShouldBeOffline ORs. The suppressed
		// set refreshes on the same tick (threatSuppressedSet):
		// the offline set is computed first because an offline
		// victim is never suppressed (single _online field), and
		// the refresh runs ahead of the 1s reselect below so a
		// newly-conditioned victim sorts as suppressed at once. A
		// victim whose immunity or CC expired does NOT promote on
		// the tick — the refresh is suppress-only for refs that
		// were online, and C++ promotes only at AddThreat :386
		// (or on the offline-to-online return, where UpdateOffline
		// recomputes the state); a taunted victim keeps its stored
		// suppressed flag through the taunt (preserve leg in
		// threatSuppressedSet) until AddThreat :386 promotes it.
		// A condition gained mid-taunt stays deferred past the taunt
		// (suppressDeferred in threatSuppressedSet) until its aura
		// lapses or a fresh immunity apply fires.
		offline := s.threatPhaseOfflineSet(motion, players)
		if offline == nil {
			offline = make(map[uint64]bool)
		}
		headAdd, headExempt := s.threatHeadOfflineSet(motion)
		for guid := range s.threatDetectOfflineSet(motion, players) {
			if !headExempt[guid] {
				offline[guid] = true
			}
		}
		for guid := range headAdd {
			offline[guid] = true
		}
		for guid := range s.threatAcceptableOfflineSet(motion, players) {
			offline[guid] = true
		}
		for guid := range s.threatAttackOfflineSet(motion, players) {
			offline[guid] = true
		}
		for guid := range s.threatFlagsOfflineSet(motion, players) {
			offline[guid] = true
		}
		// Snapshot the stored offline set before the refresh: the
		// suppressed refresh needs to know which victims are
		// returning from offline (UpdateOffline recompute,
		// ThreatManager.cpp:64-80) as opposed to plain online refs,
		// for which it is suppress-only (see threatSuppressedSet).
		wasOffline := make(map[uint64]bool)
		for _, guid := range motion.ThreatMgr.EntryGUIDs() {
			if motion.ThreatMgr.IsOffline(guid) {
				wasOffline[guid] = true
			}
		}
		motion.ThreatMgr.SetOfflineSet(offline)
		motion.ThreatMgr.SetSuppressedSet(s.threatSuppressedSet(motion, players, offline, wasOffline))
		oldTarget := motion.TargetGUID
		if switched, newVictim, dirty := motion.ThreatMgr.Update(100, inMeleeOf); !passive && switched && newVictim != 0 {
			motion.TargetGUID = newVictim
			s.broadcastHighestThreatUpdateInInstance(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.GUID, newVictim, motion.ThreatMgr.SortedEntriesAvailable(), motion.PhaseMask)
			s.sendAIReactionHostileOnAttack(motion)
			s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(motion.GUID, newVictim), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
		} else if !passive && switched && newVictim == 0 && motion.ThreatMgr.IsOffline(oldTarget) {
			// Every entry is offline (ReselectVictim null): C++
			// CreatureAI::UpdateVictim (CreatureAI.cpp:240-264) calls
			// SelectVictim, whose tail evades when no acceptable
			// victim remains (Creature.cpp:1240-1256) — the creature
			// does NOT idle. The no-target arm below cannot rescue
			// this path: the threat list is non-empty (offline refs),
			// so it takes the switch-to-next-victim branch with
			// victim 0 and returns without evading. A creature
			// carrying only temporary invisibility auras hangs
			// victimless instead (the non-empty list returns nullptr
			// without an evade), as does a vehicle passenger
			// (GetVehicle arm, :1236-1237); both keep TargetGUID == 0
			// so the TargetGUID==0 arm re-acquires on the next tick
			// when a victim comes back online. Gated on the old
			// target itself being offline: reselect returns 0 only
			// when every entry is offline — suppressed victims are
			// picked, per CompareReferencesLT.
			motion.TargetGUID = 0
			if dirty {
				s.broadcastThreatUpdateInInstance(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.GUID, motion.ThreatMgr.SortedEntriesAvailable(), motion.PhaseMask)
			}
			if motion.VehicleGUID == 0 {
				if anyInvis, permanentInvis := s.creatureInvisibilityAuraState(creatureAuraKeyForMotion(motion)); !anyInvis || permanentInvis {
					s.triggerCreatureEvade(ctx, motion, now)
					return
				}
			}
		} else if !passive && motion.TargetGUID == 0 {
			if victim := motion.ThreatMgr.GetCurrentVictim(); victim != 0 {
				motion.TargetGUID = victim
				s.sendAIReactionHostileOnAttack(motion)
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(motion.GUID, victim), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
				s.broadcastHighestThreatUpdateInInstance(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.GUID, victim, motion.ThreatMgr.SortedEntriesAvailable(), motion.PhaseMask)
			}
		} else if dirty {
			// The list moved without a victim switch: SendThreatListToClients
			// sends SMSG_THREAT_UPDATE (ThreatManager.cpp:524, 770-787).
			s.broadcastThreatUpdateInInstance(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.GUID, motion.ThreatMgr.SortedEntriesAvailable(), motion.PhaseMask)
		}
		// CreatureAI::UpdateVictim (CreatureAI.cpp:255-261): REACT_PASSIVE
		// + !IsInCombat() -> EnterEvadeMode(EVADE_REASON_NO_HOSTILES), the
		// full funnel. Go has no separate IsEngaged flag (engagement is
		// InCombat), so the arm fires when a passive creature in combat
		// has no target and an empty threat list — the victim died or the
		// list drained, and the non-passive reselect-null arm above is
		// !passive-gated, so without this a wipe during a scripted
		// passive phase leaves the boss hung InCombat, victimless, never
		// resetting. A passive phase with a live victim keeps a non-empty
		// list and never fires.
		if passive && motion.TargetGUID == 0 && motion.ThreatMgr.IsEmpty() {
			s.triggerCreatureEvade(ctx, motion, now)
			return
		}
	}
	// A Point/Home launch deferred by the NOT_MOVE/casting gate
	// (retryPendingScriptMove) retries/finalizes here, ahead of the
	// landing gate so a relaunched spline pauses combat/wander for the
	// rest of the tick like a fresh launch.
	s.retryPendingScriptMove(ctx, motion, now)
	if motion.Moving {
		if now.Before(motion.MoveEnds) {
			// Unit::SetRooted / Unit::SetStunned -> StopMoving
			// (Unit.cpp:11597, 11661): a root or stun applied mid-fall
			// stops the creature mid-air at the fall-interpolated
			// position — it does NOT continue to the ground — and the
			// EFFECT MovementInform fires early at the stop point
			// (MotionMaster::Update sees the finalized spline;
			// GenericMovementGenerator has no NOT_MOVE check of its
			// own, GenericMovementGenerator.cpp:60-70).
			if motion.ScriptMoveFalling && (motion.ScriptRooted || motion.ScriptStunned || s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion))) {
				x, y, z := creatureSplinePosition(motion, now)
				motion.X, motion.Y, motion.Z = x, y, z
				motion.Moving = false
				motion.MoveEnds = time.Time{}
				id, typ := motion.ScriptMovePointID, motion.ScriptMoveType
				motion.ScriptMoveFalling = false
				motion.ScriptMoveType, motion.ScriptMovePointID = 0, 0
				motion.ScriptMoveExplicitSpeed = 0
				motion.ScriptMoveDestX, motion.ScriptMoveDestY, motion.ScriptMoveDestZ = 0, 0, 0
				s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, x, y, z, motion.PhaseMask, motion.TransportGUID)
				s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, typ, id)
				s.smartMovementInform(ctx, motion, typ, id)
				return
			}
			// SplineChainMovementGenerator::Update
			// (SplineChainMovementGenerator.cpp:149-171): the
			// _msToNext expiry sends the next link even mid-spline
			// (Launch restarts from ComputePosition), so a chain
			// run advances here too — the early return below must
			// not starve a link whose wait expired in flight.
			if motion.SplineChain != nil {
				s.advanceSplineChain(ctx, motion, now)
			}
			// Unit::UpdateSplineMovement (Unit.cpp:505-535): the
			// cyclic-spline 5s SMSG_FLIGHT_SPLINE_SYNC arm rides
			// this same mid-flight branch (no-op for non-cyclic
			// runs and while nothing is in flight).
			s.sendCyclicSplineSync(motion, now)
			// SPEED_UPDATE_PENDING mid-flight re-path (see
			// repathCreatureSpeedPendingIfDue): a speed change arms
			// the flag on the live generator in
			// refreshCreatureRunSpeedMotion, and its DoUpdate
			// re-paths while the spline is still in flight — the
			// early return below must not starve it, like the
			// spline-chain arm above.
			s.repathCreatureSpeedPendingIfDue(ctx, motion, now)
			// FleeingMovementGenerator::DoUpdate
			// (FleeingMovementGenerator.cpp:88 first disjunct): the
			// flee SPEED_UPDATE_PENDING arm re-paths while the flee
			// spline is still in flight. The landed call sites below
			// only ever see Moving cleared, so without this mid-flight
			// call the flag — armed with no Moving gate in
			// refreshCreatureRunSpeedMotion — can never fire; the
			// helper's own guards make it a no-op unless the flag is
			// set (its timer arm returns early while Moving).
			s.repathCreatureFleeIfDue(motion, now)
			return
		}
		motion.Moving = false
		// A landed spline consumes any pending speed update: in C++
		// the flag survives until the timer arm fires, but every Go
		// timer-arm launch picks fresh at the new speed anyway (the
		// confused/random pick is always fresh; the next waypoint
		// node launches at the new speed; a point leg finalizes),
		// so a flag that outlived its leg must not fire a spurious
		// repath mid-next-leg.
		motion.ConfusedSpeedUpdatePending = false
		motion.RandomSpeedUpdatePending = false
		motion.WaypointSpeedUpdatePending = false
		motion.PointSpeedUpdatePending = false
		if motion.SeekAssistPending {
			s.finishCreatureSeekAssistance(ctx, motion, now)
		}
		// MovementInform arrival dispatch: this gate is the single
		// landing site — the section-3 Moving gate below never sees
		// a landed spline, this gate clears Moving first. A script
		// MovePoint/MoveJump spline finalizes like its C++ generator
		// (PointMovementGenerator.cpp:153-163): AI()->MovementInform
		// (type, id), Eluna CREATURE_EVENT_ON_MOVEMENT_INFORM (28),
		// args (event, creature, type, id). A script MoveHome spline
		// finalizes like the HomeMovementGenerator
		// (HomeMovementGenerator.cpp:151): AI()->JustReachedHome(),
		// Eluna CREATURE_EVENT_ON_REACH_HOME (24). Both arms are
		// destination-gated: Go snaps to the launch destination, so
		// a spline superseded mid-flight (evade, fear, a fresh Lua
		// Move*) sits on a different position and never informs for
		// a point it never reached. Evade-home splines never stamp
		// ScriptMoveType, so they cannot double-fire with the evade
		// block below. A patrol leg landing (MoveType 2, no script
		// stamp) finalizes like WaypointMovementGenerator::OnArrived
		// — CREATURE_EVENT_ON_REACH_WP (6) via waypointNodeArrival.
		// The stamp is consumed on every landing so a later spline
		// cannot re-fire it. Chase (CHASE_MOTION_TYPE) and follow
		// (FOLLOW_MOTION_TYPE) finalize arms ride here too: the
		// chase spline-finalize inform and the follow
		// out-of-range finalize inform (see the cases above).
		scriptSpline := motion.ScriptMoveType != 0
		chainSpline := motion.ScriptMoveType == movementGeneratorSplineChain
		// Unit::UpdateSplineMovement (Unit.cpp:526-533): a landed spline
		// with an animation leg applies its stored tier via
		// SetAnimationTier, ahead of the MovementInform/ReachHome
		// finalize arms below. Chain links never apply it: a cyclic
		// spline never finalizes in C++, and a DB chain link carries
		// no animation leg (animTierNone).
		if !chainSpline && motion.ScriptMoveAnimTier != animTierNone {
			s.creatureSetAnimationTier(motion, motion.ScriptMoveAnimTier)
		}
		switch motion.ScriptMoveType {
		case movementGeneratorSplineChain:
			s.landSplineChainLink(ctx, motion, now)
		case movementGeneratorChase:
			// ChaseMovementGenerator::Update (ChaseMovementGenerator.cpp:142-151):
			// the spline-finalized arm informs on every chase-spline
			// finalize, even when the target moved out of range
			// (no PositionOkay gate, unlike the range-check arm) —
			// AI()->MovementInform(CHASE_MOTION_TYPE, target GUID
			// counter), Eluna CREATURE_EVENT_ON_MOVEMENT_INFORM (28).
			// The ChaseInformed latch is the INFORM_ENABLED twin the
			// finalize arm itself clears (:143): a finalize inform
			// suppresses the swing-gate range-check inform for the
			// same spline, and a re-path launch resets it. A zero
			// target means the victim left the world — C++ pops the
			// generator with no inform on a lost target
			// (HasLostTarget, :28-31), so nothing fires.
			if motion.X == motion.ScriptMoveDestX && motion.Y == motion.ScriptMoveDestY && motion.Z == motion.ScriptMoveDestZ && motion.TargetGUID != 0 && !motion.ChaseInformed {
				motion.ChaseInformed = true
				s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorChase), uint32(motion.TargetGUID))
				s.smartMovementInform(ctx, motion, movementGeneratorChase, uint32(motion.TargetGUID))
			}
		case movementGeneratorFollow:
			// FollowMovementGenerator::Update (FollowMovementGenerator.cpp:109-112):
			// the spline-finalized arm informs even when the spline
			// lands out of range (no PositionOkay gate, unlike the
			// range-check arm) — AI()->MovementInform(FOLLOW_MOTION_TYPE,
			// target GUID counter), Eluna CREATURE_EVENT_ON_MOVEMENT_INFORM
			// (28). The ScriptFollowInformed latch is the shared
			// INFORM_ENABLED twin: whichever arm fires first consumes
			// the single inform per follow assignment, so the in-range
			// arm in stepScriptFollow never double-fires.
			if motion.X == motion.ScriptMoveDestX && motion.Y == motion.ScriptMoveDestY && motion.Z == motion.ScriptMoveDestZ && !motion.ScriptFollowInformed {
				motion.ScriptFollowInformed = true
				motion.FollowLastTargetKnown = false
				s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorFollow), uint32(motion.ScriptFollowTargetGUID))
			}
		case movementGeneratorPoint, movementGeneratorEffect:
			if motion.X == motion.ScriptMoveDestX && motion.Y == motion.ScriptMoveDestY && motion.Z == motion.ScriptMoveDestZ {
				// PointMovementGenerator::_finalOrient
				// (PointMovementGenerator.cpp:71-72): the landing-facing,
				// applied at spline end. POINT-only — the Generic
				// (Effect) generator carries no facing.
				if motion.ScriptMoveType == movementGeneratorPoint && motion.ScriptMoveFinalOrientKnown {
					motion.Orientation = motion.ScriptMoveFinalOrient
				}
				s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, motion.ScriptMoveType, motion.ScriptMovePointID)
				s.smartMovementInform(ctx, motion, motion.ScriptMoveType, motion.ScriptMovePointID)
			}
		case movementGeneratorHome:
			if motion.X == motion.ScriptMoveDestX && motion.Y == motion.ScriptMoveDestY && motion.Z == motion.ScriptMoveDestZ {
				// HomeMovementGenerator.cpp:78 SetFacing(home orientation),
				// applied at finalize (MoveSpline.cpp:46-50 final angle).
				motion.Orientation = motion.HomeO
				// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:147):
				// SetSpawnHealth runs ahead of JustReachedHome on every informed
				// finalize, including a scripted MoveHome.
				s.restoreCreatureSpawnHealth(motion)
				// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:148):
				// LoadCreaturesAddon re-applies the addon auras ahead of
				// JustReachedHome.
				s.reapplyCreatureAddonAuras(ctx, motion)
				// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:150) runs Vehicle::Reset(true) ahead of JustReachedHome.
				s.resetVehicleKitOnReachHome(ctx, motion)
				// BossAI::_JustReachedHome (ScriptedCreature.cpp:524): me->setActive(false).
				motion.Active = false
				s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachHome)
				s.smartJustReachedHome(ctx, motion)
			}
		}
		if !chainSpline {
			motion.ScriptMoveType = 0
			motion.ScriptMoveExplicitSpeed = 0
			motion.ScriptMovePointID = 0
			motion.ScriptMoveAnimTier = animTierNone
			motion.ScriptMoveFinalOrient = 0
			motion.ScriptMoveFinalOrientKnown = false
			motion.ScriptMoveDestX = 0
			motion.ScriptMoveDestY = 0
			motion.ScriptMoveDestZ = 0
			if !scriptSpline && motion.MoveType == 2 {
				s.waypointNodeArrival(ctx, motion, motion.MoveEnds)
			}
		}
	}
	// SplineChainMovementGenerator::Update
	// (SplineChainMovementGenerator.cpp:147-175): a chain run waiting
	// out its msUntilNext gap sends its next link once the wait
	// expires — even mid-spline (the overlap arm runs in the
	// mid-flight early return above); Moving is already false here,
	// the landing gate just cleared it.
	if motion.SplineChain != nil {
		s.advanceSplineChain(ctx, motion, now)
	}

	// CritterAI flee (PassiveAI.cpp:76-93): while the flee timer runs the
	// critter keeps fleeing (combat/wander skipped); on expiry the timed
	// fleeing generator finalizes and CritterAI::OnMovementGeneratorFinalized
	// evades — the light analog here walks home (the critter was never
	// engaged in Go's model, so the full evade funnel's threat/aura/combat
	// resets are vacuous; the home walk below mirrors triggerCreatureEvade's
	// tail exactly). Killed mid-flee is handled by the Health==0 gate above.
	// The untimed flee leg never expires on its own: while Fleeing is set
	// the tick skips combat/wander until SetFeared(false) clears it.
	// A landed leg re-paths on FleeNextAt (FleeingMovementGenerator
	// ::DoUpdate, FleeingMovementGenerator.cpp:72-102) instead of
	// standing still; the NOT_MOVE / casting-prevented stop is the
	// launch gate inside launchCreatureFleeLeg (the mid-leg StopMoving
	// has no Go twin — atomic splines finish first, the same delta as
	// the waypoint/confused launch gates).
	if motion.Fleeing {
		s.repathCreatureFleeIfDue(motion, now)
		return
	}
	if !motion.FleeingUntil.IsZero() {
		if now.Before(motion.FleeingUntil) {
			s.repathCreatureFleeIfDue(motion, now)
			return
		}
		motion.FleeingUntil = time.Time{}
		motion.FleeTargetGUID = 0
		motion.FleeNextAt = time.Time{}
		// Finalize removes UNIT_FLAG_FLEEING
		// (FleeingMovementGenerator.cpp:259) unless an untimed leg
		// still owns it.
		if !motion.Fleeing {
			s.updateCreatureUnitFlag(motion, unitFlagFleeing, false)
		}
		// TimedFleeingMovementGenerator::Finalize
		// (FleeingMovementGenerator.cpp:253-269): the timed flee ends
		// with StopMoving + a re-engage handshake — AttackStop() then
		// AI()->AttackStart(victim) — when the creature is alive with a
		// victim. StopMoving cancels the flee spline: without it the
		// chase-arrival swing gate (motion.Moving &&
		// now.Before(motion.MoveEnds)) would hold the first swing until
		// the abandoned spline finalizes, while C++ re-engages
		// immediately. AttackStop sends only when attacking
		// (Unit::AttackStop, Unit.cpp:5763-5765, returns false when
		// !m_attacking) — the Go twin is InCombat with a live target; a
		// dead victim cannot be m_attacking (death clears attackers), so
		// the victim-alive gate matches GetVictim(). The untimed leg's
		// DoFinalize (:123-135) only re-sets the target, which Go never
		// cleared, so no twin there; the apply side sends no ATTACK_STOP
		// (DoInitialize sets only UNIT_FLAG_FLEEING), so the pair is the
		// expiry flicker C++ clients see. The critter evade-home arm
		// below still runs after the handshake, as in C++ (Finalize runs
		// before CritterAI::OnMovementGeneratorFinalized evades).
		motion.Moving = false
		motion.MoveEnds = time.Time{}
		if motion.Health > 0 && motion.InCombat && motion.TargetGUID != 0 {
			victimAlive := false
			if vs := s.findSessionByGUID(motion.TargetGUID); vs != nil && vs.player != nil {
				victimAlive = vs.player.Health > 0
			} else if vm := s.findCreatureMotion(motion.Map, motion.InstanceID, motion.TargetGUID); vm != nil {
				victimAlive = vm.Health > 0
			}
			if victimAlive {
				stopPkt := buildAttackStop(motion.GUID, motion.TargetGUID, false)
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
				// AttackStop resets SetNoCallAssistance(false)
				// (Unit.cpp:5783), so the re-Attack's tail
				// (Unit.cpp:5736-5737) sends AI_REACTION_HOSTILE and
				// calls assistance again.
				motion.AlreadyCallAssistance = false
				s.sendAIReactionHostileOnAttack(motion)
				startPkt := buildAttackStart(motion.GUID, motion.TargetGUID)
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
				s.callCreatureAssistance(ctx, motion)
			}
		}
		// A timed flee on a non-critter expires into the normal tick below
		// (combat/wander resume); only critters take the evade-home arm.
		homeDist := float32(math.Hypot(float64(motion.HomeX-motion.X), float64(motion.HomeY-motion.Y)))
		if motion.CreatureType == 8 && homeDist > 0.5 {
			speed := creatureSplineVelocityExplicit(motion, false)
			if speed < 0.001 {
				// MoveSplineInit::Launch -> MoveSplineInitArgs::Validate (MoveSpline.cpp:210):
				// velocity below 0.001 fails validation — no spline is launched and no
				// SMSG_MONSTER_MOVE is sent. The flee expiry funnels into evade
				// (CritterAI::OnMovementGeneratorFinalized, PassiveAI.cpp:81-86) whose
				// home generator finalizes immediately on the failed launch, so
				// AI()->JustReachedHome() still fires (HomeMovementGenerator.cpp:139-151).
				// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:147):
				// SetSpawnHealth runs ahead of JustReachedHome on every informed
				// finalize.
				s.restoreCreatureSpawnHealth(motion)
				// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:148):
				// LoadCreaturesAddon re-applies the addon auras ahead of
				// JustReachedHome.
				s.reapplyCreatureAddonAuras(ctx, motion)
				// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:150) runs Vehicle::Reset(true) ahead of JustReachedHome.
				s.resetVehicleKitOnReachHome(ctx, motion)
				// BossAI::_JustReachedHome (ScriptedCreature.cpp:524): me->setActive(false).
				motion.Active = false
				s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachHome)
				s.smartJustReachedHome(ctx, motion)
				return
			}
			if s.tryLaunchCreatureHomePath(motion, speed, now) {
				motion.Evading = true
				motion.WaitUntil = motion.MoveEnds
				return
			}
			// Spline.cpp:152-156: SegLengthLinear is 3D Euclidean — the
			// home duration runs on the 3D distance, not the 2D threshold
			// distance above.
			fromX, fromY, fromZ, duration := stampCreatureDirectSpline(motion, motion.HomeX, motion.HomeY, motion.HomeZ, speed, now)
			motion.Evading = true
			motion.ScriptMoveExplicitSpeed = speed
			s.broadcastMonsterMoveInInstance(motion.Map, motion.InstanceID, motion.GUID, fromX, fromY, fromZ, motion.HomeX, motion.HomeY, motion.HomeZ, duration, false, motion.HomeO, true, motion.PhaseMask, motion.TransportGUID)
			motion.WaitUntil = motion.MoveEnds
			return
		}
	}

	// RotateMovementGenerator::Update (IdleMovementGenerator.cpp:97-132):
	// a rotating creature turns in place and runs no other movement
	// until the rotation finalizes (stepCreatureRotate fires the
	// MovementInform arm on expiry).
	if s.stepCreatureRotate(ctx, motion, now) {
		return
	}

	// Creature::CallAssistance's delayed arm (AssistDelayEvent, Creature.h:523-536,
	// Creature.cpp:226-243): after CONFIG_CREATURE_FAMILY_ASSISTANCE_DELAY the
	// gathered assistants re-check CanAssistTo and engage the victim. Fires
	// from the caller's combat tick; pets never carry a pending assist, but
	// temp summons are not pets, so the summoned step runs it.
	if len(motion.AssistQueue) > 0 && (motion.OwnerGUID == 0 || summoned) && !now.Before(motion.AssistQueue[0].at) {
		s.fireCreatureAssistance(ctx, motion, players, now)
	}

	// 1. If currently in combat with a target:
	if motion.InCombat && motion.TargetGUID != 0 {
		// Creature::Update (Creature.cpp:830-838) runs AI()->CheckInRoom()
		// every 2.5s while engaged; CheckInRoom (CreatureAI.cpp:419-427)
		// evades out-of-room. The boundary rides the instance
		// LoadBossBoundaries rows (area_boundary.go); no row means no check.
		if s.stepCreatureBoundaryCheck(ctx, motion, now) {
			return
		}
		// Creature::Update (Creature.cpp:924-930): a creature that
		// cannot reach its target, is not evading, and is not in a
		// raid map evades after CREATURE_NOPATH_EVADE_TIME (5s,
		// CreatureData.h:139) via AI()->EnterEvadeMode. The timer
		// rides CannotReachSince (set by setCreatureCannotReachTarget
		// on the flag flip) instead of an accumulated diff — Go ticks
		// carry no fixed per-creature diff.
		if motion.CannotReachTarget && !motion.Evading && now.Sub(motion.CannotReachSince) >= 5*time.Second {
			if entry, found, mapErr := s.Data.Map(motion.Map); mapErr != nil || !found || !entry.IsRaid() {
				s.triggerCreatureEvade(ctx, motion, now)
				return
			}
		}
		var target *playerPos
		for i := range players {
			if players[i].GUID == motion.TargetGUID && players[i].Map == motion.Map {
				target = &players[i]
				break
			}
		}
		// Creature-victim resolution (funnel S2): a target no player row
		// matches may still be a live motion on this map/instance. The
		// synthesized view carries a nil session, so every Sess-guarded
		// leg below treats it as a creature victim; position-only legs
		// (dist, leash, chase dest, facing) read the snapshot fields.
		var victimMotion *creatureMotion
		if target == nil {
			victimMotion = s.findCreatureMotion(motion.Map, motion.InstanceID, motion.TargetGUID)
			if victimMotion != nil {
				synth := playerPos{Map: victimMotion.Map, InstanceID: victimMotion.InstanceID, X: victimMotion.X, Y: victimMotion.Y, Z: victimMotion.Z, GUID: victimMotion.GUID, Level: uint8(victimMotion.Level), IsDead: victimMotion.Health == 0, FactionTemplate: victimMotion.Faction}
				target = &synth
			}
		}
		// If target left map, logged out, dead, or turned on GM mode: drop threat.
		// Creature victims drop only on a missing/cross-map/dead motion — the
		// GM/logged-out/session legs are player-only.
		if target == nil || target.IsDead || (victimMotion == nil && (target.IsGM || target.Sess == nil || target.Sess.player == nil || target.Sess.isDeadOrGhost())) || (victimMotion != nil && victimMotion.Map != motion.Map) || (motion.FlagsExtra&0x00000400 != 0 && !target.IsDead) {
			if motion.ThreatMgr != nil {
				motion.ThreatMgr.RemoveThreat(motion.TargetGUID)
			}
			if motion.ThreatMgr != nil && !motion.ThreatMgr.IsEmpty() {
				nextVictim := motion.ThreatMgr.GetCurrentVictim()
				motion.TargetGUID = nextVictim
				// ScriptedAI::AttackStart -> UnitAI::AttackStart
				// (UnitAI.cpp:29-40) -> MoveChase: a victim switch
				// installs a fresh chase generator (DirectAdd removes
				// the same-priority old one, MotionMaster.cpp:1187),
				// so Initialize re-arms INFORM_ENABLED
				// (ChaseMovementGenerator.cpp:79-85) and the new victim
				// gets its arrival inform.
				motion.ChaseInformed = false
				motion.ChaseArrived = false
				entries := motion.ThreatMgr.SortedEntriesAvailable()
				s.broadcastHighestThreatUpdateInInstance(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.GUID, nextVictim, entries, motion.PhaseMask)
				s.sendAIReactionHostileOnAttack(motion)
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(motion.GUID, nextVictim), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
				return
			}
			// Creature::SelectVictim (Creature.cpp:1194-1227) for a
			// threat-less summon: getAttackerForHelper (Unit.cpp:5627-5644)
			// — own victim, then the owner's PvP/PvE refs — re-evaluated
			// every UpdateVictim tick (CreatureAI.cpp:251-257). A
			// player-summoned guardian has no ThreatMgr and skips the
			// pet diversion above, so on victim death it fell straight
			// to evade; petSelectNextTarget is the Go twin of the helper
			// legs (own attackers, then the owner's attackers,
			// breakable-CC skipped).
			if summoned && !motion.Charmed && motion.OwnerGUID != 0 && target != nil && target.IsDead {
				if next := s.petSelectNextTarget(motion, motion.OwnerGUID); next != 0 {
					s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_STOP), buildAttackStop(motion.GUID, motion.TargetGUID, false), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
					motion.TargetGUID = next
					motion.InCombat = true
					motion.Moving = true
					return
				}
			}
			// Creature::SelectVictim tail (Creature.cpp:1240-1249): a
			// permanently invisible creature with no acceptable target
			// evades (EVADE_REASON_OTHER — the reason is inert,
			// _EnterEvadeMode ignores it, CreatureAI.cpp:294), and a
			// creature with no invisibility aura evades NO_HOSTILES;
			// both ride the evade below. A creature carrying only
			// temporary invisibility auras does NOT evade — the
			// non-empty list returns nullptr without an evade, so it
			// hangs in combat, victimless, until the aura lapses and
			// the next UpdateVictim evades it. Go's no-target path
			// evades unconditionally, so the temporary-only case
			// skips the evade here (the tick returns, as C++'s
			// UpdateVictim-false early return does).
			// Creature::SelectVictim (Creature.cpp:1234-1236): a creature
			// riding a vehicle returns nullptr without evading when no
			// acceptable target remains — the vehicle may eat the mob,
			// so the passenger must not evade off its seat.
			if motion.VehicleGUID != 0 {
				return
			}
			if anyInvis, permanentInvis := s.creatureInvisibilityAuraState(creatureAuraKeyForMotion(motion)); anyInvis && !permanentInvis {
				return
			}
			s.triggerCreatureEvade(ctx, motion, now)
			return
		}
		// BossAI::CanAIAttack (ScriptedCreature.cpp:591-594) returns
		// IsInBoundary(target), consulted on every target validation
		// (CanCreatureAttack, Creature.cpp:2571-2574) ahead of the leash
		// legs below — a boss stops attacking the instant its victim
		// leaves the room. The Lua CanStartAttack twin already carries
		// this gate (creatureCanStartAttack), but the engine tick never
		// calls it, so the victim is validated here: an out-of-room
		// victim evades like SelectVictim's failed CanCreatureAttack
		// (Creature.cpp:1228-1252).
		if !creatureBossBoundaryOK(motion, target.X, target.Y, target.Z) {
			s.triggerCreatureEvade(ctx, motion, now)
			return
		}
		dist := float32(math.Hypot(float64(target.X-motion.X), float64(target.Y-motion.Y)))
		// Unit::IsWithinMeleeRangeAt (Unit.cpp:599-612) — the
		// DoMeleeAttackIfReady gate (CoreAI/UnitAI.cpp:61-68) — measures 3D
		// distance (dz included). The 2D dist above keeps driving the XY
		// shorten math; the spline duration below runs on the 3D travel
		// distance to the shortened ring point at the victim's Z
		// (ChaseMovementGenerator.cpp:180-207, Spline.cpp:152-156).
		dist3D := float32(distance3D(motion.X, motion.Y, motion.Z, target.X, target.Y, target.Z))
		// Creature::Update no-path evade arm (Creature.cpp:924-930, CREATURE_NOPATH_EVADE_TIME
		// = 5 * IN_MILLISECONDS, CreatureData.h:139): the chase leg below sets
		// CannotReachTarget when the target is in an inaccessible place
		// (Unit::isInAccessiblePlaceFor, ChaseMovementGenerator.cpp:164) or
		// when pathfinding fails outright (NOPATH, :200); the flag is cleared
		// on NOT_MOVE (:111), in-range inform (:133), spline finalize
		// (:147), successful path (:209-210), evade (CreatureAI.cpp:312),
		// generator clear (ChaseMovementGenerator.cpp:242-258) and respawn
		// (Creature.cpp:2127). SetCannotReachTarget resets the 5s timer on
		// every change (Creature.cpp:3001-3010); the timer arm above skips
		// raid maps before calling triggerCreatureEvade.
		// TurretAI (CombatAI.cpp:253-258): AttackStart(who) calls
		// me->Attack(who, false) — no chase (meleePossible=false) — and the
		// turret only ever casts spell[0] inside its range band. It
		// legitimately engages as far out as the CanStartAttack arm above,
		// so the open-world leash is extended by its spell max range.
		// Creature::CanCreatureAttack (Creature.cpp:2560-2608): the leash
		// measures the VICTIM's distance from HOME (IsInDist, :2607 — 2D
		// for flight, :2604-2605), not the creature-to-victim chase gap;
		// the radius is min(map visibility range, 2*SIZE_OF_GRID_CELL) +
		// both combat reaches (:2593-2601) — 100yd on continents, 133.33yd
		// in BGs/arenas — and dungeon maps skip the leash entirely (:2585).
		// The recently-damaged (MAX_AGGRO_RESET_TIME = 10s, Unit.h:40; DoT
		// ticks never stamp LastDamaged, Unit.cpp:903) and any-live-taunt
		// (HasAuraType(SPELL_AURA_MOD_TAUNT), :2589) skips apply
		// creature-wide, not per victim. World bosses (Creature.cpp:2353:
		// type_flags & CREATURE_TYPE_FLAG_BOSS_MOB, SharedDefines.h:2731)
		// leash regardless of recent damage. The charmer/player gate
		// (!GetCharmerOrOwnerGUID().IsPlayer(), :2583) is not vacuous
		// for summoned guardians: charmed creatures divert to
		// updatePetMotion, but a summoned guardian steps with
		// summoned=true and reaches this tick with its summoner as
		// owner. The config-overridable visibility distances are
		// unmodeled; the C++ defaults are used.
		inDungeon := false
		leashBase := float32(100.0)
		if s != nil && s.Data != nil {
			if mapEntry, found, err := s.Data.Map(motion.Map); err == nil && found {
				inDungeon = mapEntry.IsDungeon()
				if mapEntry.IsBattleground() || mapEntry.IsBattleArena() {
					leashBase = float32(133.3333)
				}
			}
		}
		// Creature::CanCreatureAttack (Creature.cpp:2595-2599): a creature
		// with a charmer or owner leashes around the OWNER
		// (victim->IsWithinDist(unit, dist)) — the home leg below is the
		// ownerless else arm (:2601-2607). IsWithinDist is 3D with no
		// flight 2D form, but it DOES add both combat reaches:
		// _IsWithinDist defaults incOwnRadius+incTargetRadius
		// (Object.cpp:1147-1155), so the owner leg is dist plus the
		// victim's and the owner's reaches, exactly like the home leg.
		// The recently-damaged/taunt skips do not apply to a
		// player-owned creature (:2583). The owner position resolves
		// from the nearby player rows or the owner's motion; an
		// unresolvable owner falls back to the home leg, matching
		// C++'s null-owner else arm.
		ownerGUID := creatureCharmerOrOwnerGUID(motion)
		var ownerX, ownerY, ownerZ, ownerReach float32
		ownerFound, ownerIsPlayer := false, false
		if ownerGUID != 0 {
			for i := range players {
				if players[i].GUID == ownerGUID && players[i].Map == motion.Map && players[i].InstanceID == motion.InstanceID {
					ownerX, ownerY, ownerZ = players[i].X, players[i].Y, players[i].Z
					ownerReach = 1.5
					if players[i].Sess != nil && players[i].Sess.player != nil && players[i].Sess.player.CombatReach > 0 {
						ownerReach = players[i].Sess.player.CombatReach
					}
					ownerFound, ownerIsPlayer = true, true
					break
				}
			}
			if !ownerFound {
				if ownerMotion := s.findCreatureMotion(motion.Map, motion.InstanceID, ownerGUID); ownerMotion != nil {
					ownerX, ownerY, ownerZ = ownerMotion.X, ownerMotion.Y, ownerMotion.Z
					ownerReach = ownerMotion.CombatReach
					if ownerReach <= 0 {
						ownerReach = 1.5
					}
					ownerFound = true
				}
			}
		}
		leashVictimReach := float32(1.5)
		if target.Sess != nil && target.Sess.player != nil && target.Sess.player.CombatReach > 0 {
			leashVictimReach = target.Sess.player.CombatReach
		} else if victimMotion != nil && victimMotion.CombatReach > 0 {
			leashVictimReach = victimMotion.CombatReach
		}
		leashDist := leashBase
		var homeDist float32
		if ownerFound {
			homeDist = float32(distance3D(target.X, target.Y, target.Z, ownerX, ownerY, ownerZ))
			leashDist += leashVictimReach + ownerReach
		} else {
			if motion.AIName == "TurretAI" {
				leashDist += combatDistanceSpellRange(s, motion)
			}
			leashCReach := motion.CombatReach
			if leashCReach <= 0 {
				leashCReach = 1.5
			}
			leashDist += leashCReach + leashVictimReach
			if motion.CanFly {
				homeDist = float32(math.Hypot(float64(target.X-motion.HomeX), float64(target.Y-motion.HomeY)))
			} else {
				homeDist = float32(distance3D(target.X, target.Y, target.Z, motion.HomeX, motion.HomeY, motion.HomeZ))
			}
		}
		leashBreach := false
		if ownerFound && ownerIsPlayer {
			leashBreach = homeDist > leashDist
		} else if !inDungeon && homeDist > leashDist {
			taunted := motion.ThreatMgr != nil && motion.ThreatMgr.HasAnyTaunt()
			recentlyDamaged := !motion.LastDamaged.IsZero() && now.Sub(motion.LastDamaged) < 10*time.Second
			bossMob := motion.TypeFlags&creatureTypeFlagBossMob != 0 && !motionIsPet(motion)
			leashBreach = bossMob || (!recentlyDamaged && !taunted)
		}
		if leashBreach {
			// Evade / drop combat if player ran too far: reset health, stop attack, and run back home
			if motion.ThreatMgr != nil {
				motion.ThreatMgr.RemoveThreat(motion.TargetGUID)
			}
			if motion.ThreatMgr != nil && !motion.ThreatMgr.IsEmpty() {
				nextVictim := motion.ThreatMgr.GetCurrentVictim()
				motion.TargetGUID = nextVictim
				// ScriptedAI::AttackStart -> UnitAI::AttackStart
				// (UnitAI.cpp:29-40) -> MoveChase: a victim switch
				// installs a fresh chase generator (DirectAdd removes
				// the same-priority old one, MotionMaster.cpp:1187),
				// so Initialize re-arms INFORM_ENABLED
				// (ChaseMovementGenerator.cpp:79-85) and the new victim
				// gets its arrival inform.
				motion.ChaseInformed = false
				motion.ChaseArrived = false
				entries := motion.ThreatMgr.SortedEntriesAvailable()
				s.broadcastHighestThreatUpdateInInstance(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.GUID, nextVictim, entries, motion.PhaseMask)
				s.sendAIReactionHostileOnAttack(motion)
				s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_ATTACK_START), buildAttackStart(motion.GUID, nextVictim), motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, motion.PhaseMask)
				return
			}
			s.triggerCreatureEvade(ctx, motion, now)
			return
		}

		if motion.BossAI != nil {
			motion.BossAI.OnUpdate(ctx, s, motion, 100*time.Millisecond, players, now)
		}

		if len(motion.Spells) == 0 && s != nil && s.WorldStore != nil && s.WorldStore.DB != nil {
			motion.Spells = s.loadCreatureSpells(ctx, motion.Entry)
		}
		victimReach := float32(1.5)
		if target.Sess != nil && target.Sess.player != nil && target.Sess.player.CombatReach > 0 {
			victimReach = target.Sess.player.CombatReach
		} else if victimMotion != nil && victimMotion.CombatReach > 0 {
			victimReach = victimMotion.CombatReach
		}
		cReach := motion.CombatReach
		if cReach <= 0 {
			cReach = 1.5
		}
		contactDist := float32(calcMeleeRange(cReach, victimReach))
		// CombatAI::UpdateAI / CasterAI::UpdateAI (CombatAI.cpp:90-106,
		// 153-166): the first due AICOND_COMBAT spell event fires and
		// re-arms; a fired spell preempts the melee swing below on this
		// tick (spell/melee exclusivity, bridged 08:14). Range gating uses
		// the due spell's own range band; self/buff-targeted spells cast
		// packet-only regardless of range (C++ CastSpell at me).
		// CasterAI::UpdateAI (CombatAI.cpp:155-159): the victim's
		// breakable-by-damage crowd-control check runs BEFORE the
		// cast-state gate — an AI-held breakable CC aura on the victim
		// interrupts the creature's non-melee casts
		// (InterruptNonMeleeSpells(false)) and suppresses the whole
		// spell/melee tick, so the creature never breaks its own crowd
		// control.
		if motion.AIName == "CasterAI" && s != nil && ((target.Sess != nil && s.aiVictimHasBreakableCC(motion, target.Sess)) || s.aiCreatureVictimHasBreakableCC(motion, motion.TargetGUID)) {
			// InterruptNonMeleeSpells -> Spell::cancel, so a deferral
			// arm or a live channel broadcasts its cancel packets
			// like every other non-melee interrupt, not silently.
			interrupted := s.interruptCreatureNonMeleeCasts(motion)
			if len(interrupted) == 0 {
				motion.CastingUntil = time.Time{}
				s.cancelPendingCreatureCast(motion)
			}
			for _, arm := range interrupted {
				s.sendCreatureInterruptPackets(motion, arm)
			}
			return
		}
		// Pending inline cast (deferral queue, boss_ai.go twin arm): a
		// cast-time victim cast scheduled on an earlier tick fires when
		// its time arrives, even past a CastingUntil another cast
		// extended; a stale pending (caster dead, victim gone or switched)
		// drops and the still-due event re-fires normally next tick.
		firingPendingInline := false
		if motion.PendingInlineSpellID != 0 && !motion.PendingInlineFireAt.IsZero() && !now.Before(motion.PendingInlineFireAt) {
			if motion.Health == 0 || target == nil || target.GUID != motion.PendingInlineTargetGUID {
				motion.PendingInlineSpellID = 0
				motion.PendingInlineTargetGUID = 0
				motion.PendingInlineFireAt = time.Time{}
			} else {
				firingPendingInline = true
			}
		}
		// CombatAI::UpdateAI / CasterAI::UpdateAI (CombatAI.cpp:97, 159):
		// UNIT_STATE_CASTING early-out — no spell event fires and no
		// melee swing starts while a non-triggered cast is in flight.
		if !firingPendingInline && now.Before(motion.CastingUntil) {
			return
		}
		// TurretAI::CanAIAttack (CombatAI.cpp:245-251) fails while the
		// victim sits inside _minimumRange, so ThreatReference::ShouldBeOffline
		// (ThreatManager.cpp:101-115) takes the victim offline and
		// UpdateVictim fails — the turret casts nothing that tick. Go has
		// no threat-offline model, so the tick just skips the cast: the
		// threat entry survives, and casting resumes once the victim
		// leaves the band. The max-range half rides aiDoCastVictimInRange.
		if !s.turretCanAIAttack(motion, *target, dist3D) {
			return
		}
		spellID, dueSpell, dueTargetGUID, dueOK := s.dueAISpell(ctx, motion, target.GUID, now, players, true)
		// A pending inline cast outranks any other due event: its cast
		// already started (START sent), so it completes first and the
		// other due spell waits for the next tick. The pending fields
		// clear before the body runs, so a fizzle + rearm never refires
		// the same pending cast.
		if firingPendingInline {
			if spellInfo, found, err := s.Data.Spell(motion.PendingInlineSpellID); s != nil && s.Data != nil && err == nil && found {
				spellID, dueSpell, dueTargetGUID, dueOK = motion.PendingInlineSpellID, spellInfo, motion.PendingInlineTargetGUID, true
				motion.PendingInlineSpellID = 0
				motion.PendingInlineTargetGUID = 0
				motion.PendingInlineFireAt = time.Time{}
			} else {
				motion.PendingInlineSpellID = 0
				motion.PendingInlineTargetGUID = 0
				motion.PendingInlineFireAt = time.Time{}
				firingPendingInline = false
			}
		}
		// SpellMgr::GetSpellIdForDifficulty (SpellMgr.cpp:176-233) via
		// UnitAI (UnitAI.cpp:297): the AI event stores the base spell id,
		// so the schedule key (rearmAISpell), the ArcherAI/TurretAI
		// Spells[0] comparisons, and the pending-inline slot all keep
		// the base id; only the cast itself uses the mapped id, in
		// castSpellID. dueSpell follows the mapped spell (range, cast
		// time, re-arm delay all read the mapped spell in C++). The
		// mapping is idempotent per mode. The pending slot stores the
		// base id, so the firing run re-adopts it and remaps again. The
		// non-victim branch needs no remap here: it delegates to
		// castCreatureSpell, whose funnel resolves the variant.
		castSpellID := spellID
		if dueOK {
			if mapped := s.spellIDForDifficulty(spellID, motion.Map, motion.InstanceID); mapped != spellID {
				castSpellID = mapped
				if remapped, found, err := s.Data.Spell(mapped); err == nil && found {
					dueSpell = remapped
				}
			}
		}
		// ArcherAI::UpdateAI (CombatAI.cpp:217-229) casts only m_spells[0]
		// and only outside _minimumRange: inside the band it melee-attacks
		// instead. The generic event path above can arm any template spell,
		// so an archer with a later spell due, or a spell[0] due while the
		// victim sits inside the band, must not cast here — the event stays
		// due (no re-arm) and the tick falls through to the melee/pursuit
		// arms below. The band is Unit::IsWithinCombatRange (Unit.cpp:583):
		// 3D distance strictly below _minimumRange + both combat reaches.
		if motion.AIName == "ArcherAI" && dueOK {
			if archMin, _, archOK := s.archerSpellBand(motion); archOK && (spellID != motion.Spells[0] || dist3D < archMin+cReach+victimReach) {
				dueOK = false
			}
		}
		// TurretAI::UpdateAI (CombatAI.cpp:259-265) casts only m_spells[0]
		// and has no melee fallback, so the generic event path must not
		// fire a later template spell for a turret — the event stays due
		// (no re-arm), exactly as the ArcherAI arm above. No min-band
		// term here: DoSpellAttackIfReady gates on the max range only,
		// and the min-band victim effect rides the CanAIAttack arm below.
		if motion.AIName == "TurretAI" && dueOK && len(motion.Spells) > 0 && spellID != motion.Spells[0] {
			dueOK = false
		}
		// VehicleAI::UpdateAI (CombatAI.cpp:278-293) never calls
		// DoSpellAttackIfReady, so a vehicle with a due template event
		// (armed by a damage engage) must not cast here; the event
		// stays due with no re-arm, like the ArcherAI/TurretAI arms.
		if s.isVehicleAI(motion) && dueOK {
			dueOK = false
		}
		if dueOK && dueTargetGUID == 0 {
			// UnitAI::DoCast (UnitAI.cpp:113-163): a null SelectTarget pick
			// (ENEMY/DEBUFF with no in-range candidate) returns
			// SPELL_FAILED_BAD_TARGETS — nothing casts, but
			// CombatAI::UpdateAI still consumes and re-arms the event.
			// GetCurrentSpellCastTime is 0 (no spell registered,
			// Unit.cpp:3235-3240), so the 500ms fallback applies.
			s.rearmAISpellWithCastTime(motion, dueSpell, spellID, now, 0)
			return
		}
		// The DoCast victim arm's range gate is Spell::CheckRange, not the
		// tick's 2D dist with the melee fudge (see aiDoCastVictimInRange).
		victimInRange := true
		if dueOK && dueTargetGUID == target.GUID {
			victimInRange = s.aiDoCastVictimInRange(motion, target, dueSpell, cReach, victimReach)
		}
		if dueOK && (dueTargetGUID != target.GUID || victimInRange) {
			if dueTargetGUID != target.GUID {
				// DoCast at a non-victim target (UnitAI.cpp:113-163): self
				// buffs, ally heals, or random-enemy picks — packet-only
				// (the damage/log legs below are victim-player specific and
				// have no C++ DoCast arm here).
				if target.Sess != nil {
					target.Sess.debug("creature spell attack", "creature_guid", motion.GUID, "creature_entry", motion.Entry, "faction", motion.Faction, "unit_flags", motion.UnitFlags, "flags_extra", motion.FlagsExtra, "target_guid", dueTargetGUID)
				}
				s.castCreatureSpell(ctx, motion, spellID, dueTargetGUID)
				s.rearmAISpell(motion, dueSpell, spellID, now)
				return
			}
			if target.Sess != nil {
				target.Sess.debug("creature spell attack", "creature_guid", motion.GUID, "creature_entry", motion.Entry, "faction", motion.Faction, "unit_flags", motion.UnitFlags, "flags_extra", motion.FlagsExtra, "target_guid", target.GUID)
			}
			castID := uint8(0)
			castTimeStamp := uint32(now.UnixMilli())
			hitTargets := []uint64{target.GUID}
			// Per-arm GO effect masks (Spell.cpp:2193 AddGOTarget EffectMask), threaded from the selection legs below.
			goEffectMasks := make(map[uint64]uint32)
			noteGOEffectMask := func(guid uint64, mask uint32) {
				if guid != 0 && mask != 0 {
					goEffectMasks[guid] |= mask
				}
			}
			var wireGOMask, nearbyGOMask uint32
			var areaHits []*playerPos
			var areaCreatureHits []uint64
			inlineConePart := bossConePartition{}
			// areaVictim is the area-selection anchor: the wire victim, or the
			// Grounding Totem redirect below — the area sweeps exclude only
			// this GUID (their seen set), mirroring the twin's post-redirect
			// areaVictim. The nearby block reassigns target, never areaVictim.
			areaVictim := target
			// nearbyReplacesWireVictim also covers the redirect below: a
			// redirected cast's wire victim takes no player leg, like a nearby
			// pick. Declared here (not at the nearby block) so the redirect arm
			// can set it before the area legs run.
			nearbyReplacesWireVictim := false
			spellTarget := protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnitWireMask, UnitGUID: target.GUID}
			// inlineDyn* carries the 27 effect's own m_destTargets slot
			// (Spell.cpp:789, 5159) from the resolver runs below to the
			// DynObj site: the resolver dest vars are block-scoped, and
			// spellTarget.Destination holds the spell-final dest, which a
			// dest-family effect after the 27 effect must not move.
			var inlineDynHasDest bool
			var inlineDynX, inlineDynY, inlineDynZ float32
			var inlineSummonSnapshots []creatureDestSnapshot
			var inlineSpell wotlk.Spell
			inlineSpellKnown := false
			var inlinePowerCost int32
			var inlineStartTarget protocol.SpellTargetData
			inlineStartKnown := false
			var inlineStartTargetGUID uint64
			if s != nil && s.Data != nil {
				if spellInfo, found, err := s.Data.Spell(castSpellID); err == nil && found {
					inlineSpell, inlineSpellKnown = spellInfo, true
					// Spell::prepare START snapshot (Spell.cpp:3194): the inline cast is a
					// non-triggered UnitAI::DoCast, so C++ sends SMSG_SPELL_START before _cast.
					// Snapshot the pre-selection target here — spellGoPacketTarget and the dest
					// legs below mutate spellTarget into its post-selection GO shape.
					// Instant casts send it ahead of GO below; cast-time casts send it
					// at the deferral point below, and the firing run suppresses its
					// own snapshot so START is never sent twice. target.GUID is
					// captured because the nearby block below may reassign target
					// before the GO send.
					if !firingPendingInline {
						inlineStartTarget = s.creatureStartTarget(motion, spellInfo, spellTarget, target.GUID)
						inlineStartTargetGUID = target.GUID
						inlineStartKnown = true
					}
					wireGOMask = spellGOWireEffectMask(spellInfo)
					nearbyGOMask = spellGOListArmEffectMask(spellInfo, implicitTargetGONearbyEntry)
					spellTarget = spellGoPacketTarget(spellInfo, spellTarget)
					// Spell::SelectSpellTargets dest-family arms (Spell.cpp:3410,
					// ahead of the GO send): the inline path skips target
					// selection entirely, so a dest-family AI spell carried no
					// destination in the GO packet; C++ SendSpellGo writes
					// m_targets (Spell.cpp:4338). Resolved the same way
					// castCreatureSpellInternal does.
					destX, destY, destZ, hasDest, destFailed, inlineDestSnapshots := s.resolveCreatureSpellDestinationSnapshots(ctx, motion, spellInfo, target.GUID)
					inlineDynHasDest, inlineDynX, inlineDynY, inlineDynZ = persistentAreaAuraDest(spellInfo, inlineDestSnapshots)
					inlineSummonSnapshots = inlineDestSnapshots
					if destFailed {
						// No spell registered (GetCurrentSpellCastTime is
						// 0, Unit.cpp:3235-3240), so the 500ms fallback
						// applies, not the full cast time.
						s.rearmAISpellWithCastTime(motion, dueSpell, spellID, now, 0)
						return
					}
					if hasDest {
						spellTarget.Flags |= protocol.SpellTargetFlagDestLocation
						spellTarget.Destination = protocol.SpellTargetLocation{X: destX, Y: destY, Z: destZ}
					}
					// Spell::CheckCast unit-cooldown arm (Spell.cpp:5207-5211), the inline twin of
					// the castCreatureSpellInternal arm: the wire victim cast fizzles while the
					// motion's spell history still holds the spell or (non-triggered, so the
					// category counts) its DBC category. The inline cast is a UnitAI::DoCastVictim
					// (UnitAI.cpp:173-176 -> CastSpell with default args), so no triggered exemption
					// applies. Placed ahead of CheckExplicitTarget, matching C++ order.
					if !s.creatureSpellHistoryReady(motion, spellInfo, false) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast cheat-spell arm (Spell.cpp:5223-5227), same twin
					// shape as the player path: an ATTR7_IS_CHEAT_SPELL spell fizzles
					// unless the caster carries UNIT_FLAG2_ALLOW_CHEAT_SPELLS on its
					// UnitFlags2. Placed after the cooldown arm, ahead of shapeshift,
					// matching C++ order.
					if !s.creatureCheatSpellPreCast(motion, spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast shapeshift leg (Spell.cpp:5247-5277) and
					// SPELL_AURA_BLOCK_SPELL_FAMILY leg (Spell.cpp:5277-5278), same twin:
					// both run for non-triggered casts only, ahead of the caster-state block.
					if !s.checkCreatureSpellShapeshift(motion, spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					if !s.checkCreatureSpellFamilyBlocked(motion, spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast caster-state block (Spell.cpp:5298-5314), same twin:
					// CasterAuraState / CasterAuraSpell gates plus the in-combat arm, all
					// non-triggered only, ahead of the conditions block.
					if !s.checkCreatureSpellCasterState(motion, spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast conditions block (Spell.cpp:5337-5348), same twin:
					// CONDITION_SOURCE_TYPE_SPELL rows with the caster as target 0 and the wire
					// victim as target 1; no triggered exemption in C++. Ahead of
					// CheckExplicitTarget, matching C++ order.
					if !s.checkCreatureSpellCastConditions(ctx, motion, castSpellID, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// SpellInfo::CheckExplicitTarget faction arms (SpellInfo.cpp:1793-1811),
					// the inline twin of the castCreatureSpellInternal arm: the
					// enemy/ally/party/raid/minipet/passenger verdict on the wire victim.
					// C++ relative order: CheckExplicitTarget (5365) ahead of CheckTarget
					// (5372), so this sits before the CheckTarget gate below. The
					// affecting player is the charm/owner session when one resolves, else
					// nil (wild caster) — the same resolution as the twin.
					explicitAttacker := s.creatureAffectingPlayerSession(motion)
					if target.GUID != 0 && !s.checkCreatureExplicitTargetFaction(motion, explicitAttacker, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// SpellInfo::CheckTarget (Spell.cpp:5372), the inline twin of
					// the castCreatureSpellInternal arm: a wire victim failing any
					// CheckTarget gate (dead without a dead-target allowance,
					// GM-blocked, in-flight, aura-state/spell mismatch) fizzles the
					// cast — rearm and return like the destFailed arm above. The AI
					// range gate already ran, but C++ runs CheckCast for every
					// DoCastVictim, so the inline path runs it too.
					if !s.checkCreatureSpellCheckTarget(ctx, motion, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast behind/facing arms (Spell.cpp:5379-5384), same
					// twin: custom-attr behind/facing requirements on the wire victim
					// fizzle the cast.
					if !s.checkCreatureSpellBehindFacing(motion, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast unit-target LOS arm (Spell.cpp:5391-5401), same
					// twin: the wire victim must be within LOS unless the spell
					// exempts LOS checks. Defaults to true without terrain data.
					// A gameobject guid is not a unit target in C++ (Spell.cpp:5370),
					// so the unit-target LOS arm never runs for it; without this,
					// aiThreatUnitPos's findCreatureMotionLocked low+entry leg can
					// LOS-check an unrelated creature sharing the GO guid's bits.
					if target.GUID != 0 && target.GUID != motion.GUID && uint16(target.GUID>>48) != 0xF110 &&
						spellInfo.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
						spellInfo.AttributesEx5&spellAttr5SkipCheckcastLosCheck == 0 {
						if x, y, z, _, _, found := s.aiThreatUnitPos(motion, target.GUID, nil, true); found {
							if !s.hasLineOfSightSpellCheck(motion.Map, motion.X, motion.Y, motion.Z, x, y, z) {
								s.rearmAISpell(motion, dueSpell, spellID, now)
								return
							}
						}
					}
					// Spell::CheckCast dest LOS arm (Spell.cpp:5400-5408), same twin:
					// the resolved destination must be within LOS unless exempted.
					// Evaluated on the pre-redirect destination — C++ runs this at
					// CheckCast time, before the redirect below.
					if hasDest &&
						spellInfo.AttributesEx1&spellAttr2CanTargetNotInLOS == 0 &&
						spellInfo.AttributesEx5&spellAttr5SkipCheckcastLosCheck == 0 {
						if !s.hasLineOfSightSpellCheck(motion.Map, motion.X, motion.Y, motion.Z, destX, destY, destZ) {
							s.rearmAISpell(motion, dueSpell, spellID, now)
							return
						}
					}
					// Spell::CheckCast pet-presence arm (Spell.cpp:5410-5432), same
					// twin: any TARGET_UNIT_PET effect fizzles — creature motions carry
					// no guardian pet, and the npcbot arm has no Go model. Placed after
					// the LOS arms, matching C++ order.
					if spellFirstEffectTargetsUnitPet(spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast arena arm (Spell.cpp:5439-5447), same twin:
					// ATTR4_NOT_USABLE_IN_ARENA, or a recovery time over 10 minutes
					// without ATTR4_USABLE_IN_ARENA, fails on battle-arena maps.
					// Runs for triggered casts too, so it runs on this non-triggered
					// DoCastVictim path. Placed after the pet arm, matching C++ order.
					recoveryTime := spellInfo.RecoveryTime
					if spellInfo.CategoryRecoveryTime > recoveryTime {
						recoveryTime = spellInfo.CategoryRecoveryTime
					}
					if spellInfo.AttributesEx4&spellAttr4NotUsableInArena != 0 ||
						(recoveryTime > 10*60*1000 && spellInfo.AttributesEx4&spellAttr4UsableInArena == 0) {
						if entry, found, err := s.Data.Map(motion.Map); err == nil && found && entry.IsBattleArena() {
							s.rearmAISpell(motion, dueSpell, spellID, now)
							return
						}
					}
					// Spell::CheckCast zone arm (Spell.cpp:5448-5462), same twin:
					// the shared motion-caster CheckLocation (AreaGroupId +
					// NOT_IN_RAID_INSTANCE + spell_area DB leg). Placed after the
					// arena arm, matching C++ order.
					if !s.checkMotionSpellCheckLocation(ctx, motion, spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast spell-focus arm (Spell.cpp:5476-5482), same twin:
					// a spell with RequiresSpellFocus fizzles without a matching focus
					// object in range. Placed after the zone arm, ahead of the range
					// gate (already ran as the victim range gate) and power, matching
					// C++ order.
					if !s.motionSpellFocusFound(ctx, motion, spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckPower (Spell.cpp:5502), the inline twin of the
					// castCreatureSpellInternal arm: a creature that cannot afford the spell
					// fizzles — no packet, no effects, no drain. The cost is stashed for the
					// TakePower arm below; a fizzle here never drains, matching C++. Placed
					// after the pet arm, matching C++ order (pet 5410, range already ran as
					// the victim range gate, power 5502); the CheckCasterAuras gate at 5509
					// follows below, ahead of the dispel/summon/steal/stealth-break arms.
					inlinePowerCost = s.creatureSpellPowerCost(spellInfo, motion)
					if !checkCreatureSpellPower(spellInfo, motion, inlinePowerCost) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCasterAuras CC-state gate (Spell.cpp:5509), same twin:
					// after CheckPower, matching C++ order. The inline cast is
					// non-triggered, so the twin's triggered exemption never applies.
					if !s.checkCreatureCasterAuras(motion, spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// SPELL_EFFECT_DISPEL arm (Spell.cpp:5517-5562), same twin: a
					// pure-dispel spell fizzles on a wire victim with nothing
					// dispellable. The inline cast is non-triggered, so the twin's
					// !IsTriggered gate at 5540 never exempts it. Placed before the
					// summon arm, matching C++ CheckCast order.
					if !s.creatureDispelPreCast(motion, spellInfo, target.GUID, false) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Player-gated cases of the Spell::CheckCast per-effect switch
					// (Spell.cpp:5565-5804), same twin shape: LEARN_SPELL,
					// LEARN_PET_SPELL, APPLY_GLYPH, FEED_PET and SKINNING all fail
					// for a non-player caster, and OPEN_LOCK fails when its
					// TargetA is a gameobject or gameobject item. Placed after the
					// dispel arm and before the summon arm, matching C++ case order.
					if !s.creaturePlayerOnlyEffectPreCast(motion, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Summon-family arms (Spell.cpp:5805-5946), same twin: SUMMON_PLAYER /
					// SUMMON_RAF_FRIEND fail for non-player casters; CREATE_TAMED_PET
					// needs a player target without an existing pet; SUMMON /
					// SUMMON_PET fizzle while the caster has a charmed unit, their
					// GetPetGUID legs staying vacuous. Placed after the
					// dispel arm and before the steal arm, matching C++ case order.
					if !s.creatureSummonPreCast(motion, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// SPELL_EFFECT_STEAL_BENEFICIAL_BUFF arm (Spell.cpp:5957-5984), same
					// twin: a wire victim carrying no stealable aura fizzles. Placed
					// after the summon arm, matching C++ CheckCast order.
					if !s.creatureStealPreCast(motion, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Root gates of the Spell::CheckCast per-effect switch, same twin
					// shape: CHARGE (Spell.cpp:5684-5688), LEAP_BACK (:5994-6002)
					// and JUMP/JUMP_DEST (:6004-6012) all fail while the caster is
					// rooted. C++ case order puts CHARGE ahead of the summon arm;
					// every CheckCast block here is a pure predicate, so one root
					// block after steal yields the same fizzle verdict. Placed
					// after the steal arm, ahead of the aura arms below.
					if !s.creatureRootedEffectPreCast(motion, spellInfo, false) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Aura-name cases of the Spell::CheckCast switch (Spell.cpp:6046-6121),
					// same twin shape: MOD_POSSESS_PET fails for a non-player caster,
					// and RANGED_ATTACK_POWER_ATTACKER_BONUS fails with no unit target
					// or a target friendly to the caster. Placed after the effect
					// switch arms, matching C++ loop order, ahead of the
					// stealth-break arm below.
					if !s.creaturePossessPetAuraPreCast(motion, spellInfo) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// SPELL_AURA_MOD_POSSESS / SPELL_AURA_MOD_CHARM / SPELL_AURA_AOE_CHARM
					// leg of the Spell::CheckCast aura-name switch (Spell.cpp:6056-6087),
					// same twin shape as the session checkCharmCast: caster charmer /
					// charmed-unit gates plus the wire-victim mounted/charmer /
					// owner-player/level gates (vehicle leg stays out: no vehicle-kit
					// model on motions). Placed after the possess-pet arm, ahead of the
					// ranged-AP arm, matching C++ aura-loop order.
					if !s.creatureCharmPreCast(motion, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					if !s.creatureRangedAPBonusPreCast(motion, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast aura-bounced tail (Spell.cpp:6155-6162), the
					// inline twin of the castCreatureSpellInternal arm: a spell
					// whose every effect is an aura effect, not targeting an area,
					// fizzles when the wire victim already carries a strictly more
					// powerful aura of the same type under an EXCLUSIVE_HIGHEST
					// spell-group stack rule. Placed after the aura-name arms,
					// matching C++ loop order, ahead of the stealth-break arm.
					if !s.creatureAuraBouncedPreCast(motion, spellInfo, target.GUID) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::CheckCast combo-point tail arm (Spell.cpp:6186-6209), same
					// twin: the inline cast is non-triggered, so the gate applies.
					if !s.creatureComboPointsPreCast(motion, spellInfo, target.GUID, false) {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					// Spell::prepare stealth-break arm (Spell.cpp:3180-3191), same twin:
					// a non-triggered cast of a stealth-breaking spell drops the
					// caster's AURA_INTERRUPT_FLAG_CAST auras at cast start, and any
					// unit-target effect additionally drops SPELL_ATTACK auras. The
					// inline cast is non-triggered, so no triggered exemption applies.
					// Placed after CheckCast (the steal arm above), ahead of the
					// SetInFront leg below, matching the twin's relative order.
					if spellInfo.AttributesEx&spellAttr1NotBreakStealth == 0 {
						s.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagCast)
						for _, eff := range spellInfo.Effects {
							if spellEffectTargetsUnit(eff.Effect) {
								s.removeCreatureAurasWithInterruptFlags(motion, auraInterruptFlagSpellAttack)
								break
							}
						}
					}
					// Creature-cast deferral queue (twin of the boss_ai.go arm):
					// a cast-time victim cast sends START at t0 and fires GO +
					// effects at t0+casttime, when the combat tick re-enters with
					// the pending spell due. Gates passed above; the redirect,
					// selection, verdict, drain, and launch legs below re-run at
					// fire time (C++ _cast re-runs CheckCast + SelectSpellTargets),
					// so no totem-magnet consume, reflect arming, drain, or
					// cooldown happens at t0. No rearm here: the event stays due
					// through the window, and the firing run re-arms at the end
					// like any completed cast. The START CastTime is the cast
					// time (Spell.cpp:4260: CastTime = m_timer).
					if !firingPendingInline {
						if castMs := s.creatureAISpellCastTimeMs(motion, dueSpell); castMs > 0 {
							if inlineStartKnown {
								schoolMask, mechanicMask := s.creatureSpellImmunityMasks(creatureAuraKeyForMotion(motion))
								s.sendCreatureSpellStart(motion, inlineStartTargetGUID, protocol.BuildSpellStartWithPower(motion.GUID, motion.GUID, castID, castSpellID, creatureStartCastFlags(inlineSpell, schoolMask, mechanicMask), castMs, inlineStartTarget, nil, s.creatureSpellAmmoData(ctx, motion), spellStartImmunities(schoolMask, mechanicMask)))
							}
							s.cancelPendingCreatureCast(motion)
							// Spell::prepare (Spell.cpp:3158-3160): a cast-time creature
							// cast focuses its target (Creature::SetSpellFocus,
							// Creature.cpp:3229-3280). The inline path is non-triggered,
							// so the TRIGGERED_IGNORE_SET_FACING leg of
							// IsFocusDisabled is unset; channeled casts focus with a
							// null target (C++ calls SetSpellFocus(this, nullptr) for
							// them) and keep the focus until the channel ends
							// (Spell::finish, Spell.cpp:3916), released by the
							// channel-end hook in the motion tick. Next-melee-swing
							// and auto-repeat spells carry no cast time, so the
							// castMs>0 gate already excludes them; possessed casters
							// never focus.
							if motion.UnitFlags&unitFlagPossessed == 0 {
								focusTarget := target.GUID
								if isChanneledSpell(dueSpell) || focusTarget == motion.GUID {
									focusTarget = 0
								}
								s.creatureSetSpellFocus(motion, spellID, dueSpell, focusTarget, castMs, now)
							}
							motion.PendingInlineSpellID = spellID
							motion.PendingInlineTargetGUID = target.GUID
							motion.PendingInlineFireAt = now.Add(time.Duration(castMs) * time.Millisecond)
							motion.CastingUntil = now.Add(time.Duration(castMs) * time.Millisecond)
							motion.CastingMoveAllowed = spellIsMoveAllowedChannel(dueSpell)
							if isChanneledSpell(dueSpell) {
								motion.ChannelStartAt = now.Add(time.Duration(castMs) * time.Millisecond)
							}
							// UnitAI::DoSpellAttackIfReady (UnitAI.cpp:88-100):
							// the cast resets the base attack timer, so the
							// next swing waits a full interval from the cast
							// start. ArcherAI/TurretAI only — CombatAI and
							// CasterAI fire through DoCast (UnitAI.cpp:113-171),
							// which resets nothing. Stamped at t0 like C++;
							// the firing run below skips it, its window
							// already ran from t0.
							if motion.AIName == "ArcherAI" || motion.AIName == "TurretAI" {
								motion.LastAttack = now
							}
							return
						}
					}
					// Spell::_cast creature SetInFront leg (Spell.cpp:3404-3409,
					// Unit::SetInFront, Unit.cpp:13663-13667), the inline twin of
					// the castCreatureSpellInternal arm: a creature caster with a
					// resolving non-empty combat target that isn't possessed faces
					// it before SelectSpellTargets. Keys on the combat target
					// (motion.TargetGUID), not the spell target; the
					// UNIT_STATE_CANNOT_TURN gate rides creatureCannotTurn
					// (no motionMu/auraMu held here, stepCreatureMotion
					// takes neither). Placed after the CheckCast gates
					// above and ahead of the redirect/selection legs below,
					// matching C++ relative order (CheckCast precedes _cast's
					// 3404 facing, which precedes SelectSpellTargets at 3410) —
					// so the cone legs below read the faced orientation.
					if motion.TargetGUID != 0 && motion.UnitFlags&unitFlagPossessed == 0 && !s.creatureCannotTurn(motion) {
						if tx, ty, ok := s.creatureUnitTargetPos(motion, motion.TargetGUID); ok {
							s.creatureSetInFront(motion, tx, ty)
						}
					}
					// Spell::SelectExplicitTargets magic-redirect arm (Spell.cpp:724-757),
					// the inline twin of the castCreatureSpellInternal arm: a live
					// Grounding Totem magnet on the wire victim pulls the cast onto the
					// totem. The totem joins the creature legs (areaCreatureHits) and
					// the wire victim takes no player leg below (nearbyReplacesWireVictim,
					// same flag as the nearby pick); the area legs anchor on the
					// redirect (their seen set), and the destination re-resolves on it
					// like the twin. Melee/ranged redirect (GetMeleeHitRedirectTarget)
					// has no Go model — the twin covers magic only, same gap here.
					if redirectGUID, ok := s.creatureGroundingTotemRedirect(ctx, motion, spellInfo, target.GUID); ok {
						spellTarget.UnitGUID = redirectGUID
						hitTargets = []uint64{redirectGUID}
						areaVictim = &playerPos{GUID: redirectGUID}
						nearbyReplacesWireVictim = true
						areaCreatureHits = append(areaCreatureHits, redirectGUID)
						var redirectDestFailed bool
						var redirectDestSnapshots []creatureDestSnapshot
						destX, destY, destZ, hasDest, redirectDestFailed, redirectDestSnapshots = s.resolveCreatureSpellDestinationWithTrajSnapshots(ctx, motion, spellInfo, redirectGUID, creatureDestTraj{HasSeedTarget: true, SeedTargetGUID: target.GUID})
						inlineDynHasDest, inlineDynX, inlineDynY, inlineDynZ = persistentAreaAuraDest(spellInfo, redirectDestSnapshots)
						inlineSummonSnapshots = redirectDestSnapshots
						if redirectDestFailed {
							s.rearmAISpell(motion, dueSpell, spellID, now)
							return
						}
						if hasDest {
							spellTarget.Flags |= protocol.SpellTargetFlagDestLocation
							spellTarget.Destination = protocol.SpellTargetLocation{X: destX, Y: destY, Z: destZ}
						} else {
							spellTarget.Flags &^= protocol.SpellTargetFlagDestLocation
							spellTarget.Destination = protocol.SpellTargetLocation{}
						}
					}
					// Spell::SelectExplicitTargets melee/ranged-redirect arm (Spell.cpp:743-748),
					// the inline twin of the finishSpellCast arm: a MELEE/RANGED-damage-class
					// spell with an explicit unit target redirects through the victim's
					// SPELL_AURA_ADD_CASTER_HIT_TRIGGER (111) magnet (Unit::GetMeleeHitRedirectTarget,
					// Unit.cpp:6349-6363). C++ runs it inside SelectSpellTargets (3410), after
					// the CheckCast revalidation — the same position as the magic arm above.
					// The magnet joins the per-hit legs like the magic arm's totem, split by
					// kind: a player magnet joins areaHits, a creature magnet joins
					// areaCreatureHits; the wire victim takes no player leg below.
					if redirectGUID, ok := s.creatureMeleeHitRedirect(ctx, motion, spellInfo, explicitAttacker, target.GUID); ok {
						spellTarget.UnitGUID = redirectGUID
						hitTargets = []uint64{redirectGUID}
						areaVictim = &playerPos{GUID: redirectGUID}
						nearbyReplacesWireVictim = true
						if ms := s.findSessionByGUID(redirectGUID); ms != nil && ms.player != nil {
							p := ms.player
							areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: ms.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: ms.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: ms.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: ms})
						} else {
							areaCreatureHits = append(areaCreatureHits, redirectGUID)
						}
						var redirectDestFailed bool
						var redirectDestSnapshots []creatureDestSnapshot
						destX, destY, destZ, hasDest, redirectDestFailed, redirectDestSnapshots = s.resolveCreatureSpellDestinationWithTrajSnapshots(ctx, motion, spellInfo, redirectGUID, creatureDestTraj{HasSeedTarget: true, SeedTargetGUID: target.GUID})
						inlineDynHasDest, inlineDynX, inlineDynY, inlineDynZ = persistentAreaAuraDest(spellInfo, redirectDestSnapshots)
						inlineSummonSnapshots = redirectDestSnapshots
						if redirectDestFailed {
							s.rearmAISpell(motion, dueSpell, spellID, now)
							return
						}
						if hasDest {
							spellTarget.Flags |= protocol.SpellTargetFlagDestLocation
							spellTarget.Destination = protocol.SpellTargetLocation{X: destX, Y: destY, Z: destZ}
						} else {
							spellTarget.Flags &^= protocol.SpellTargetFlagDestLocation
							spellTarget.Destination = protocol.SpellTargetLocation{}
						}
					}
					// Spell::SelectImplicitAreaTargets (Spell.cpp:1227): a
					// creature-cast AoE hits every enemy in the area, so the
					// GO packet's hit list extends past the wire victim.
					// Spell::SelectImplicitAreaTargets reads the RUNNING
					// destination at arm time (Spell.cpp:1275-1282), not
					// the spell-final one: the area legs below center on
					// their legs' arm-time destinations
					// (creatureAreaArmTimeDestSnapshot over
					// inlineSummonSnapshots, the latest resolver run) —
					// the inline twin of the boss-ai arm-time centers.
					inlineSeedX, inlineSeedY, inlineSeedZ, inlineSeeded := s.creatureInitExplicitSeed(ctx, motion, spellInfo, target.GUID)
					inlineEntryCenters := creatureAreaLegCenters(spellInfo, inlineSummonSnapshots, inlineSeedX, inlineSeedY, inlineSeedZ, inlineSeeded, isEntryAreaTargetType, func(t uint32) bool { return t == implicitTargetDestAreaEntry })
					inlineEnemyAreaDestX, inlineEnemyAreaDestY, inlineEnemyAreaDestZ, inlineEnemyAreaHasDest := destX, destY, destZ, hasDest
					if cx, cy, cz, has, found := creatureFirstDestAreaCenter(spellInfo, inlineSummonSnapshots, inlineSeedX, inlineSeedY, inlineSeedZ, inlineSeeded, isAreaEnemyTargetType, func(t uint32) bool { return t == 16 }); found {
						inlineEnemyAreaDestX, inlineEnemyAreaDestY, inlineEnemyAreaDestZ, inlineEnemyAreaHasDest = cx, cy, cz, has
					}
					inlineAllyAreaDestX, inlineAllyAreaDestY, inlineAllyAreaDestZ, inlineAllyAreaHasDest := destX, destY, destZ, hasDest
					if cx, cy, cz, has, found := creatureFirstDestAreaCenter(spellInfo, inlineSummonSnapshots, inlineSeedX, inlineSeedY, inlineSeedZ, inlineSeeded, isFriendlyAreaTargetType, friendlyAreaDestCentered); found {
						inlineAllyAreaDestX, inlineAllyAreaDestY, inlineAllyAreaDestZ, inlineAllyAreaHasDest = cx, cy, cz, has
					}
					enemyPlayers, enemyCreatures := s.creatureAIAreaEnemyTargets(ctx, motion, spellInfo, areaVictim, inlineEnemyAreaDestX, inlineEnemyAreaDestY, inlineEnemyAreaDestZ, inlineEnemyAreaHasDest)
					for _, areaHit := range enemyPlayers {
						areaHits = append(areaHits, areaHit)
						hitTargets = append(hitTargets, areaHit.GUID)
					}
					// Spell::SelectImplicitAreaTargets (Spell.cpp:1227): the
					// area also picks enemy creatures (creatureAIAreaEnemyCreatures),
					// not just enemy players — their GUIDs join the GO hit list too.
					for _, areaCreatureGUID := range enemyCreatures {
						areaCreatureHits = append(areaCreatureHits, areaCreatureGUID)
						hitTargets = append(hitTargets, areaCreatureGUID)
					}
					// Spell::SelectImplicitAreaTargets (Spell.cpp:1227):
					// entry-area (7/8) legs select every entry-matched
					// unit in the area — the creature twin of the session
					// spellEntryAreaTargets — joining the same area-hit
					// slices so the nearby-pick filter below applies to
					// them like the enemy legs above.
					if isEntryAreaSpell(spellInfo) {
						entryPlayers, entryCreatures := s.creatureAIAreaEntryTargetsWithCenters(ctx, motion, spellInfo, areaVictim.GUID, destX, destY, destZ, hasDest, inlineEntryCenters)
						for _, entryHit := range entryPlayers {
							areaHits = append(areaHits, entryHit)
							hitTargets = append(hitTargets, entryHit.GUID)
						}
						for _, entryCreatureGUID := range entryCreatures {
							areaCreatureHits = append(areaCreatureHits, entryCreatureGUID)
							hitTargets = append(hitTargets, entryCreatureGUID)
						}
					}
					// Spell::SelectImplicitAreaTargets (Spell.cpp:1227): friendly-area
					// legs join the same area-hit slices like the enemy/entry legs above -
					// the castCreatureSpellInternal twin (boss_ai.go) already fans out ally
					// hits, so a victim-targeted AI heal/buff previously reached the wire
					// victim (plus entry matches) and missed every other ally in the area.
					// Dedupe against hitTargets: an ally already selected by the entry leg
					// would otherwise double-hit in the area damage/dispatch loops below.
					if hasFriendlyAreaEffect(spellInfo) {
						allyOwner := s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID)
						allyPlayers, allyCreatures, _ := s.creatureAIAreaAllyTargets(ctx, motion, spellInfo, areaVictim, allyOwner, inlineAllyAreaDestX, inlineAllyAreaDestY, inlineAllyAreaDestZ, inlineAllyAreaHasDest)
						for _, allyHit := range allyPlayers {
							if allyHit == nil || allyHit.GUID == 0 {
								continue
							}
							dup := false
							for _, hitGUID := range hitTargets {
								if hitGUID == allyHit.GUID {
									dup = true
									break
								}
							}
							if dup {
								continue
							}
							areaHits = append(areaHits, allyHit)
							hitTargets = append(hitTargets, allyHit.GUID)
						}
						for _, allyCreatureGUID := range allyCreatures {
							if allyCreatureGUID == 0 {
								continue
							}
							dup := false
							for _, hitGUID := range hitTargets {
								if hitGUID == allyCreatureGUID {
									dup = true
									break
								}
							}
							if dup {
								continue
							}
							areaCreatureHits = append(areaCreatureHits, allyCreatureGUID)
							hitTargets = append(hitTargets, allyCreatureGUID)
						}
					}
					// Spell::SelectImplicitAreaTargets (Spell.cpp:1227)
					// ref-centered legs (37/61), the inline twin of the
					// boss-ai block: centered on the explicit target
					// (spellTarget, post-redirect), not the caster. No
					// post-nearby re-sweep: the center is the explicit
					// target, which the nearby pick never moves, and the
					// helper excludes only the caster, so no exclusion
					// changes across the nearby block.
					if hasRefCenteredAreaEffect(spellInfo) {
						refPlayers, refCreatures, _ := s.creatureRefCenteredAreaTargets(ctx, motion, spellInfo, spellTarget.UnitGUID)
						for _, refHit := range refPlayers {
							if refHit == nil || refHit.GUID == 0 {
								continue
							}
							dup := false
							for _, hitGUID := range hitTargets {
								if hitGUID == refHit.GUID {
									dup = true
									break
								}
							}
							if dup {
								continue
							}
							areaHits = append(areaHits, refHit)
							hitTargets = append(hitTargets, refHit.GUID)
						}
						for _, refCreatureGUID := range refCreatures {
							if refCreatureGUID == 0 {
								continue
							}
							dup := false
							for _, hitGUID := range hitTargets {
								if hitGUID == refCreatureGUID {
									dup = true
									break
								}
							}
							if dup {
								continue
							}
							areaCreatureHits = append(areaCreatureHits, refCreatureGUID)
							hitTargets = append(hitTargets, refCreatureGUID)
						}
					}
				}
			}
			// Spell::SelectImplicitNearbyTargets (Spell.cpp:1036) for a
			// creature caster, the inline twin of the
			// castCreatureSpellInternal arm (boss_ai.go):
			// TARGET_UNIT_NEARBY_ENTRY (38) /
			// TARGET_GAMEOBJECT_NEARBY_ENTRY (40) /
			// TARGET_UNIT_NEARBY_ENEMY (2) /
			// TARGET_UNIT_NEARBY_PARTY (3) / TARGET_UNIT_NEARBY_ALLY (4) /
			// TARGET_UNIT_NEARBY_RAID (58) replace the wire hit
			// list with the single nearest matched target, and a
			// miss fails the cast (Spell.cpp:1111) — rearm and return
			// like the destFailed arm above. The packet's explicit
			// target (spellTarget) stays the wire target, mirroring C++
			// m_targets. Legs select independently (Spell.cpp:761-900),
			// so a spell carrying several of 38, 40 and 2 takes each
			// pick. Area hits from other effects stay: C++ runs each
			// effect's selection independently (Spell.cpp:761-900), so
			// the nearby pick replaces only the wire slot. A player pick
			// becomes the leg victim (target points into the tick's
			// players slice, like the wire victim at :2888, with a
			// session-built fallback for a player who joined after the
			// slice was built); a creature pick joins the
			// area-creature legs and a GO pick takes no unit leg, so
			// both skip the wire player legs below. The 38 pick drives
			// the victim body, else the hostile pick; a non-anchor
			// hostile pick joins the area legs instead.
			// Family picks for the chain anchor below: the rebuild's
			// precedence pick (entry > hostile > friendly) is not the
			// winning chain effect's own pick (creatureChainFamilyPick).
			var chainUnitPick, chainHostilePick, chainFriendlyPick uint64
			if inlineSpellKnown {
				nearbyHitTargets := func(nearby uint64) []uint64 {
					rebuilt := []uint64{nearby}
					for _, areaHit := range areaHits {
						if areaHit != nil && areaHit.GUID != nearby {
							rebuilt = append(rebuilt, areaHit.GUID)
						}
					}
					for _, areaCreatureGUID := range areaCreatureHits {
						if areaCreatureGUID != nearby {
							rebuilt = append(rebuilt, areaCreatureGUID)
						}
					}
					return rebuilt
				}
				nearbyWire := func(spell wotlk.Spell, isUnit bool) (uint64, bool) {
					if isUnit {
						return s.creatureEntryNearbyTarget(ctx, motion, spell)
					}
					return s.creatureEntryNearbyGOTarget(ctx, motion, spell)
				}
				// C++ selects each effect's nearby leg independently
				// (Spell.cpp:761-900): a spell carrying both 38 and 40
				// takes both picks, and a miss on either fails the cast
				// (:1111). The unit pick drives the victim body below;
				// a GO pick joins the hit list after it and takes no
				// unit leg.
				var unitPick, goPick, hostilePick, friendlyPick uint64
				unitOK, goOK, hostileOK, friendlyOK := true, true, true, true
				if isEntryNearbySpell(inlineSpell) {
					unitPick, unitOK = nearbyWire(inlineSpell, true)
				}
				if isGONearbyEntrySpell(inlineSpell) {
					goPick, goOK = nearbyWire(inlineSpell, false)
				}
				if isHostileNearbySpell(inlineSpell) {
					hostilePick, hostileOK = s.creatureHostileNearbyTarget(ctx, motion, inlineSpell)
				}
				if isFriendlyNearbySpell(inlineSpell) {
					friendlyPick, friendlyOK = s.creatureFriendlyNearbyTarget(ctx, motion, inlineSpell)
				}
				if !unitOK || !goOK || !hostileOK || !friendlyOK {
					s.rearmAISpell(motion, dueSpell, spellID, now)
					return
				}
				chainUnitPick, chainHostilePick, chainFriendlyPick = unitPick, hostilePick, friendlyPick
				if isEntryNearbySpell(inlineSpell) || isGONearbyEntrySpell(inlineSpell) || isHostileNearbySpell(inlineSpell) || isFriendlyNearbySpell(inlineSpell) {
					nearby := goPick
					if isFriendlyNearbySpell(inlineSpell) {
						nearby = friendlyPick
					}
					if isHostileNearbySpell(inlineSpell) {
						nearby = hostilePick
					}
					if isEntryNearbySpell(inlineSpell) {
						nearby = unitPick
					}
					var pickPlayer *playerPos
					for i := range players {
						if players[i].GUID == nearby {
							pickPlayer = &players[i]
							break
						}
					}
					if pickPlayer == nil {
						if pickSess := s.findSessionByGUID(nearby); pickSess != nil && pickSess.player != nil {
							p := pickSess.player
							pickPlayer = &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess}
						}
					}
					if pickPlayer != nil {
						target = pickPlayer
						keptAreaHits := make([]*playerPos, 0, len(areaHits))
						for _, areaHit := range areaHits {
							if areaHit == nil || areaHit.GUID != nearby {
								keptAreaHits = append(keptAreaHits, areaHit)
							}
						}
						areaHits = keptAreaHits
					} else if s.findCreatureMotion(motion.Map, motion.InstanceID, nearby) != nil {
						nearbyReplacesWireVictim = true
						present := false
						for _, areaCreatureGUID := range areaCreatureHits {
							if areaCreatureGUID == nearby {
								present = true
								break
							}
						}
						if !present {
							areaCreatureHits = append(areaCreatureHits, nearby)
						}
					} else {
						nearbyReplacesWireVictim = true
					}
					// A non-anchor hostile pick still takes the per-hit legs:
					// a player pick joins areaHits, a creature pick joins
					// areaCreatureHits (dedupe against legs already holding
					// it); a static spawn pick has no leg and rides the
					// packet only, the anchor-static convention above.
					hostileJoinedLegs := false
					if isHostileNearbySpell(inlineSpell) && hostilePick != nearby {
						for _, areaHit := range areaHits {
							if areaHit != nil && areaHit.GUID == hostilePick {
								hostileJoinedLegs = true
								break
							}
						}
						if !hostileJoinedLegs {
							for _, areaCreatureGUID := range areaCreatureHits {
								if areaCreatureGUID == hostilePick {
									hostileJoinedLegs = true
									break
								}
							}
						}
						if !hostileJoinedLegs {
							for i := range players {
								if players[i].GUID == hostilePick {
									areaHits = append(areaHits, &players[i])
									hostileJoinedLegs = true
									break
								}
							}
						}
						if !hostileJoinedLegs {
							if pickSess := s.findSessionByGUID(hostilePick); pickSess != nil && pickSess.player != nil {
								p := pickSess.player
								areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
								hostileJoinedLegs = true
							} else if s.findCreatureMotion(motion.Map, motion.InstanceID, hostilePick) != nil {
								areaCreatureHits = append(areaCreatureHits, hostilePick)
								hostileJoinedLegs = true
							}
						}
					}
					// A non-anchor friendly pick takes the per-hit legs
					// like the hostile pick above: a player pick joins
					// areaHits, a creature pick joins areaCreatureHits;
					// a static spawn pick rides the packet only.
					friendlyJoinedLegs := false
					if isFriendlyNearbySpell(inlineSpell) && friendlyPick != nearby {
						for _, areaHit := range areaHits {
							if areaHit != nil && areaHit.GUID == friendlyPick {
								friendlyJoinedLegs = true
								break
							}
						}
						if !friendlyJoinedLegs {
							for _, areaCreatureGUID := range areaCreatureHits {
								if areaCreatureGUID == friendlyPick {
									friendlyJoinedLegs = true
									break
								}
							}
						}
						if !friendlyJoinedLegs {
							for i := range players {
								if players[i].GUID == friendlyPick {
									areaHits = append(areaHits, &players[i])
									friendlyJoinedLegs = true
									break
								}
							}
						}
						if !friendlyJoinedLegs {
							if pickSess := s.findSessionByGUID(friendlyPick); pickSess != nil && pickSess.player != nil {
								p := pickSess.player
								areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
								friendlyJoinedLegs = true
							} else if s.findCreatureMotion(motion.Map, motion.InstanceID, friendlyPick) != nil {
								areaCreatureHits = append(areaCreatureHits, friendlyPick)
								friendlyJoinedLegs = true
							}
						}
					}
					hitTargets = nearbyHitTargets(nearby)
					if isGONearbyEntrySpell(inlineSpell) && goPick != nearby {
						hitTargets = append(hitTargets, goPick)
					}
					if isHostileNearbySpell(inlineSpell) && hostilePick != nearby && !hostileJoinedLegs {
						hitTargets = append(hitTargets, hostilePick)
					}
					if isFriendlyNearbySpell(inlineSpell) && friendlyPick != nearby && !friendlyJoinedLegs {
						hitTargets = append(hitTargets, friendlyPick)
					}
					if isGONearbyEntrySpell(inlineSpell) {
						noteGOEffectMask(goPick, nearbyGOMask)
					}
					// Spell::SelectImplicitAreaTargets (Spell.cpp:1227) post-nearby
					// re-sweep, the inline twin of the castCreatureSpellInternal
					// order: C++ runs nearby (1036) ahead of area (1227), so the
					// twin's area sweeps exclude the nearby pick — the inline
					// area legs above ran ahead of the nearby block and excluded
					// the wire victim instead, so a wire victim standing in the
					// area took no leg here while the twin gives it an area leg.
					// Re-sweeping the pre-nearby families with the pick as the
					// exclusion admits exactly that victim (the geometry is
					// identical; only the excluded GUID differs) — merged deduped
					// against hitTargets so no leg double-hits. The friendly-area
					// family needs no re-sweep: the wire victim is the hostile
					// combat victim, so it can never join an ally sweep.
					// The dest variables live in the spellKnown block above, out of
					// scope here — read the resolved dest back out of spellTarget
					// like the GO block below does; it carries the post-redirect
					// dest exactly when one resolved.
					mergeDestX, mergeDestY, mergeDestZ, mergeHasDest := float32(0), float32(0), float32(0), false
					if spellTarget.Flags&protocol.SpellTargetFlagDestLocation != 0 {
						mergeDestX, mergeDestY, mergeDestZ, mergeHasDest = spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z, true
					}
					if isAreaEnemySpell(inlineSpell) {
						pickVictim := &playerPos{GUID: nearby}
						mergeSeedX, mergeSeedY, mergeSeedZ, mergeSeeded := s.creatureInitExplicitSeed(ctx, motion, inlineSpell, nearby)
						mergeEnemyAreaDestX, mergeEnemyAreaDestY, mergeEnemyAreaDestZ, mergeEnemyAreaHasDest := mergeDestX, mergeDestY, mergeDestZ, mergeHasDest
						if cx, cy, cz, has, found := creatureFirstDestAreaCenter(inlineSpell, inlineSummonSnapshots, mergeSeedX, mergeSeedY, mergeSeedZ, mergeSeeded, isAreaEnemyTargetType, func(t uint32) bool { return t == 16 }); found {
							mergeEnemyAreaDestX, mergeEnemyAreaDestY, mergeEnemyAreaDestZ, mergeEnemyAreaHasDest = cx, cy, cz, has
						}
						enemyPlayers, enemyCreatures := s.creatureAIAreaEnemyTargets(ctx, motion, inlineSpell, pickVictim, mergeEnemyAreaDestX, mergeEnemyAreaDestY, mergeEnemyAreaDestZ, mergeEnemyAreaHasDest)
						for _, areaHit := range enemyPlayers {
							if areaHit == nil || areaHit.GUID == 0 {
								continue
							}
							dup := false
							for _, hitGUID := range hitTargets {
								if hitGUID == areaHit.GUID {
									dup = true
									break
								}
							}
							if dup {
								continue
							}
							areaHits = append(areaHits, areaHit)
							hitTargets = append(hitTargets, areaHit.GUID)
						}
						for _, areaCreatureGUID := range enemyCreatures {
							if areaCreatureGUID == 0 {
								continue
							}
							dup := false
							for _, hitGUID := range hitTargets {
								if hitGUID == areaCreatureGUID {
									dup = true
									break
								}
							}
							if dup {
								continue
							}
							areaCreatureHits = append(areaCreatureHits, areaCreatureGUID)
							hitTargets = append(hitTargets, areaCreatureGUID)
						}
					}
					if isEntryAreaSpell(inlineSpell) {
						mergeSeedX, mergeSeedY, mergeSeedZ, mergeSeeded := s.creatureInitExplicitSeed(ctx, motion, inlineSpell, nearby)
						mergeEntryCenters := creatureAreaLegCenters(inlineSpell, inlineSummonSnapshots, mergeSeedX, mergeSeedY, mergeSeedZ, mergeSeeded, isEntryAreaTargetType, func(t uint32) bool { return t == implicitTargetDestAreaEntry })
						entryPlayers, entryCreatures := s.creatureAIAreaEntryTargetsWithCenters(ctx, motion, inlineSpell, nearby, mergeDestX, mergeDestY, mergeDestZ, mergeHasDest, mergeEntryCenters)
						for _, entryHit := range entryPlayers {
							if entryHit == nil || entryHit.GUID == 0 {
								continue
							}
							dup := false
							for _, hitGUID := range hitTargets {
								if hitGUID == entryHit.GUID {
									dup = true
									break
								}
							}
							if dup {
								continue
							}
							areaHits = append(areaHits, entryHit)
							hitTargets = append(hitTargets, entryHit.GUID)
						}
						for _, entryCreatureGUID := range entryCreatures {
							if entryCreatureGUID == 0 {
								continue
							}
							dup := false
							for _, hitGUID := range hitTargets {
								if hitGUID == entryCreatureGUID {
									dup = true
									break
								}
							}
							if dup {
								continue
							}
							areaCreatureHits = append(areaCreatureHits, entryCreatureGUID)
							hitTargets = append(hitTargets, entryCreatureGUID)
						}
					}
				}
				// Spell::SelectImplicitConeTargets (Spell.cpp:1176) for a
				// creature caster: friendly-cone (59/60) legs join the
				// per-hit lists like the nearby picks above — a player
				// cone target joins areaHits, a creature cone target
				// joins areaCreatureHits, and a static spawn target
				// rides the packet only (the anchor-static convention).
				// Previously an inline cone spell hit the wire target
				// only. Cone targets already on an area leg stay there;
				// the per-effect legs below take the partition for cone-leg
				// effects (boss-ai twin convention), so a multi-family spell
				// hits cone members on cone effects only; other effects keep
				// the flat joined lists, like the nearby picks above.
				if isFriendlyConeSpell(inlineSpell) {
					coneTargets, _ := s.creatureFriendlyConeTargets(ctx, motion, inlineSpell)
					inlineConePart.friendlyTargets = coneTargets
					inlineConePart.friendlyActive = isAreaEnemySpell(inlineSpell) || hasFriendlyAreaEffect(inlineSpell) || isEntryAreaSpell(inlineSpell) || hasRefCenteredAreaEffect(inlineSpell)
					for _, coneGUID := range coneTargets {
						if coneGUID == 0 {
							continue
						}
						// Already on a leg (wire victim, nearby pick, or
						// area leg — every leg appends to hitTargets, so
						// membership here covers all of them); joining
						// again would double-hit it below.
						alreadyHit := false
						for _, hitGUID := range hitTargets {
							if hitGUID == coneGUID {
								alreadyHit = true
								break
							}
						}
						if alreadyHit {
							continue
						}
						playerJoined := false
						for i := range players {
							if players[i].GUID == coneGUID {
								areaHits = append(areaHits, &players[i])
								playerJoined = true
								break
							}
						}
						if !playerJoined {
							if pickSess := s.findSessionByGUID(coneGUID); pickSess != nil && pickSess.player != nil {
								p := pickSess.player
								areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
								playerJoined = true
							}
						}
						if playerJoined {
							hitTargets = append(hitTargets, coneGUID)
						} else if s.findCreatureMotion(motion.Map, motion.InstanceID, coneGUID) != nil {
							areaCreatureHits = append(areaCreatureHits, coneGUID)
							hitTargets = append(hitTargets, coneGUID)
						} else {
							hitTargets = append(hitTargets, coneGUID)
						}
					}
				}
				// Enemy-cone (24/54/104) twin of the friendly-cone block above:
				// the enemy-area sweeps already join cone members into
				// hitTargets, so nothing joins here — the capture exists
				// only for the per-effect partition below. Active when
				// another area family rides the spell (non-cone enemy
				// area, friendly area, entry area, ref-centered area, or
				// a friendly cone); a pure-cone spell needs no filter.
				if isEnemyConeSpell(inlineSpell) {
					inlineConePart.enemyTargets = s.creatureEnemyConeTargets(ctx, motion, inlineSpell)
					inlineConePart.enemyActive = hasEnemyNonConeAreaEffect(inlineSpell) || hasFriendlyAreaEffect(inlineSpell) || isEntryAreaSpell(inlineSpell) || hasRefCenteredAreaEffect(inlineSpell) || isFriendlyConeSpell(inlineSpell)
				}
				// Spell::SelectImplicitAreaTargets (Spell.cpp:1227) +
				// SelectImplicitConeTargets (Spell.cpp:1176) for a creature
				// caster: GO-area (51/52) / GO-cone (108) legs join the hit
				// list like the friendly-cone leg above — the
				// castCreatureSpellInternal twin (boss_ai.go) already
				// selects them, so a creature-cast GO-area/cone AI spell
				// previously carried no GO targets in the GO packet. GO
				// GUIDs take no unit leg below, like the nearby GO pick
				// above. The dest the selection block resolved is
				// block-scoped there, so the DEST-area center reads it back
				// out of spellTarget, which carries it exactly when a dest
				// resolved; the nearby rebuild above would have dropped
				// legs appended before it, so these join here, after it.
				if isGOAreaSpell(inlineSpell) || isGOConeSpell(inlineSpell) {
					appendInlineGOGUID := func(goGUID uint64) {
						if goGUID == 0 {
							return
						}
						for _, hitGUID := range hitTargets {
							if hitGUID == goGUID {
								return
							}
						}
						hitTargets = append(hitTargets, goGUID)
					}
					if isGOAreaSpell(inlineSpell) {
						inlineGOSeedX, inlineGOSeedY, inlineGOSeedZ, inlineGOSeeded := s.creatureInitExplicitSeed(ctx, motion, inlineSpell, target.GUID)
						inlineGOCenters := creatureAreaLegCenters(inlineSpell, inlineSummonSnapshots, inlineGOSeedX, inlineGOSeedY, inlineGOSeedZ, inlineGOSeeded, func(t uint32) bool { return t == implicitTargetGOSrcArea || t == implicitTargetGODestArea }, func(t uint32) bool { return t == implicitTargetGODestArea })
						areaTargets, areaMasks := s.creatureGOAreaTargetsWithMasksAndCenters(ctx, motion, inlineSpell, spellID, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z, target.GUID, inlineGOCenters)
						for _, goGUID := range areaTargets {
							appendInlineGOGUID(goGUID)
						}
						for guid, mask := range areaMasks {
							noteGOEffectMask(guid, mask)
						}
					}
					if isGOConeSpell(inlineSpell) {
						coneTargets, coneMasks := s.creatureGOConeTargetsWithMasks(ctx, motion, inlineSpell, spellID)
						for _, goGUID := range coneTargets {
							appendInlineGOGUID(goGUID)
						}
						for guid, mask := range coneMasks {
							noteGOEffectMask(guid, mask)
						}
					}
				}
				// Spell::SelectImplicitChainTargets (Spell.cpp:1582-1624) for a
				// creature caster: chain jumps join the hit list like the cone leg
				// above - the castCreatureSpellInternal twin already jumps, so a
				// victim-targeted AI chain spell previously hit the wire victim (plus
				// area legs) and never jumped. Anchor is the winning effect's own
				// primary (player convention, 09ec730a): a TARGET-object winner
				// anchors on spellTarget.UnitGUID — the post-redirect wire victim,
				// which the nearby rebuild never rewrites even as hitTargets[0]
				// becomes the pick — while a NEARBY winner anchors on its
				// own pick (creatureChainNearbyPick), falling back to its
				// family's pick, then hitTargets[0]; a genuine scoped-pick
				// miss fails the cast (Spell.cpp:1111), an unknown miss
				// keeps the fallback. Jump targets join
				// the area legs like the cone leg so they roll reflect/miss verdicts
				// and take the damage/dispatch legs below; a static-spawn jump rides
				// the packet only. Dedupe against hitTargets: a jump already selected
				// by an area leg would otherwise double-hit.
				if len(hitTargets) > 0 {
					if jumps, isChainHeal, checkType, effectMask := chainSpellJumps(s.spellModOwnerSessionForMotion(motion), inlineSpell); jumps > 0 {
						anchor := hitTargets[0]
						winTarget := uint32(0)
						for i, eff := range inlineSpell.Effects {
							if effectMask == 1<<uint(i) {
								winTarget = eff.ImplicitTargetA
								if !chainSelectionEligibleTarget(winTarget) {
									winTarget = eff.ImplicitTargetB
								}
								break
							}
						}
						switch winTarget {
						case 6, 21, 25, 35, 45, 57, 90, 95:
							if spellTarget.UnitGUID != 0 {
								anchor = spellTarget.UnitGUID
							}
						case 2, 3, 4, 38, 58:
							if pick, status := s.creatureChainNearbyPick(ctx, motion, inlineSpell, spellID, effectMask, winTarget); status == nearbyPickGenuineMiss {
								s.rearmAISpell(motion, dueSpell, spellID, now)
								return
							} else if status == nearbyPickFound {
								anchor = pick
							} else if pick, ok := creatureChainFamilyPick(winTarget, chainUnitPick, chainHostilePick, chainFriendlyPick); ok {
								anchor = pick
							}
						}
						for _, jumpGUID := range s.spellSearchChainTargetsForMotion(ctx, motion, inlineSpell, spellID, anchor, jumps, isChainHeal, checkType, effectMask) {
							if jumpGUID == 0 {
								continue
							}
							alreadyHit := false
							for _, hitGUID := range hitTargets {
								if hitGUID == jumpGUID {
									alreadyHit = true
									break
								}
							}
							if alreadyHit {
								continue
							}
							playerJoined := false
							for i := range players {
								if players[i].GUID == jumpGUID {
									areaHits = append(areaHits, &players[i])
									playerJoined = true
									break
								}
							}
							if !playerJoined {
								if pickSess := s.findSessionByGUID(jumpGUID); pickSess != nil && pickSess.player != nil {
									p := pickSess.player
									areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
									playerJoined = true
								}
							}
							if playerJoined {
								hitTargets = append(hitTargets, jumpGUID)
							} else if s.findCreatureMotion(motion.Map, motion.InstanceID, jumpGUID) != nil {
								areaCreatureHits = append(areaCreatureHits, jumpGUID)
								hitTargets = append(hitTargets, jumpGUID)
							} else {
								hitTargets = append(hitTargets, jumpGUID)
							}
						}
					}
				}
			}
			// Spell::SelectImplicitChainTargets (Spell.cpp:1582-1624) runs per
			// effect, so a non-winning ChainTarget > 1 nearby effect chains from
			// its own scoped pick (creatureChainNearbyPick, that effect's check
			// type + conditions) with its own jump count - the winning block above
			// searched only the largest ChainTarget. The pick and jumps join on
			// the cone leg's pattern (player to areaHits, live motion to
			// areaCreatureHits, static spawn to the packet only) ahead of the
			// verdicts below; a genuine scoped-pick miss fails the cast
			// (Spell.cpp:1111), an unknown miss chains nothing. Creature casters have no spell-mod owner, so the
			// ChainTarget fold is a pass-through. The winning effect is skipped:
			// its jumps are already listed.
			if inlineSpellKnown {
				_, _, _, winMask := chainSpellJumps(s.spellModOwnerSessionForMotion(motion), inlineSpell)
				joinInlineChainGUID := func(guid uint64) {
					if guid == 0 {
						return
					}
					for _, hitGUID := range hitTargets {
						if hitGUID == guid {
							return
						}
					}
					playerJoined := false
					for i := range players {
						if players[i].GUID == guid {
							areaHits = append(areaHits, &players[i])
							playerJoined = true
							break
						}
					}
					if !playerJoined {
						if pickSess := s.findSessionByGUID(guid); pickSess != nil && pickSess.player != nil {
							p := pickSess.player
							areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
							playerJoined = true
						}
					}
					if playerJoined {
						hitTargets = append(hitTargets, guid)
					} else if s.findCreatureMotion(motion.Map, motion.InstanceID, guid) != nil {
						areaCreatureHits = append(areaCreatureHits, guid)
						hitTargets = append(hitTargets, guid)
					} else {
						hitTargets = append(hitTargets, guid)
					}
				}
				for i, eff := range inlineSpell.Effects {
					if eff.Effect == 0 && eff.Aura == 0 {
						continue
					}
					nearbyTarget := uint32(0)
					if nearbyUnitTarget(eff.ImplicitTargetA) {
						nearbyTarget = eff.ImplicitTargetA
					} else if nearbyUnitTarget(eff.ImplicitTargetB) && !implicitTargetSecondSlotSkipped(eff.ImplicitTargetA, eff.ImplicitTargetB) {
						nearbyTarget = eff.ImplicitTargetB
					} else {
						continue
					}
					if eff.ChainTargets <= 1 {
						continue
					}
					if winMask == 1<<uint(i) {
						continue
					}
					pick, status := s.creatureChainNearbyPick(ctx, motion, inlineSpell, spellID, 1<<uint(i), nearbyTarget)
					if status == nearbyPickGenuineMiss {
						s.rearmAISpell(motion, dueSpell, spellID, now)
						return
					}
					if status != nearbyPickFound || pick == 0 {
						continue
					}
					joinInlineChainGUID(pick)
					for _, jumpGUID := range s.spellSearchChainTargetsForMotion(ctx, motion, inlineSpell, spellID, pick, uint32(eff.ChainTargets-1), false, chainCheckType(nearbyTarget), 1<<uint(i)) {
						joinInlineChainGUID(jumpGUID)
					}
				}
				// Spell::SelectImplicitChainTargets (Spell.cpp:1582-1624)
				// runs per effect, so a non-winning ChainTarget > 1
				// TARGET-object effect chains from the wire victim
				// (SelectImplicitTargetObjectTargets, Spell.cpp:1575) with
				// its own check type and jump count — the nearby loop
				// above covers only NEARBY effects, and the winning block
				// searched only the largest ChainTarget. The object arm
				// runs regardless of the nearby arm (DEFAULT category never
				// marks the effect processed, Spell.cpp:866-900), so an
				// effect carrying both legs chains from both primaries:
				// the nearby loop already searched its nearby leg, this
				// loop adds its object leg. Jumps join on the cone leg's
				// pattern via joinInlineChainGUID ahead of the verdicts
				// below; the wire victim itself rejoins in the block
				// below. A missing wire victim chains nothing. Creature
				// casters have no spell-mod owner, so the ChainTarget fold
				// is a pass-through. The winning effect is skipped: its
				// jumps are already listed.
				for i, eff := range inlineSpell.Effects {
					if eff.Effect == 0 && eff.Aura == 0 {
						continue
					}
					chainTarget := uint32(0)
					if targetObjectTarget(eff.ImplicitTargetA) {
						chainTarget = eff.ImplicitTargetA
					} else if targetObjectTarget(eff.ImplicitTargetB) {
						chainTarget = eff.ImplicitTargetB
					} else {
						continue
					}
					if eff.ChainTargets <= 1 {
						continue
					}
					if winMask == 1<<uint(i) {
						continue
					}
					anchor := uint64(0)
					if len(hitTargets) > 0 {
						anchor = hitTargets[0]
					}
					if spellTarget.UnitGUID != 0 {
						anchor = spellTarget.UnitGUID
					}
					if anchor == 0 {
						continue
					}
					for _, jumpGUID := range s.spellSearchChainTargetsForMotion(ctx, motion, inlineSpell, spellID, anchor, uint32(eff.ChainTargets-1), chainTarget == spellImplicitTargetChainHealAlly, chainCheckType(chainTarget), 1<<uint(i)) {
						joinInlineChainGUID(jumpGUID)
					}
					// A second TARGET-object leg searches here too: DEFAULT never
					// marks the effect processed (Spell.cpp:866-900), so the B
					// leg's chain arm runs beside A's with its own check type.
					if targetObjectTarget(eff.ImplicitTargetA) && targetObjectTarget(eff.ImplicitTargetB) && eff.ImplicitTargetA != eff.ImplicitTargetB {
						for _, jumpGUID := range s.spellSearchChainTargetsForMotion(ctx, motion, inlineSpell, spellID, anchor, uint32(eff.ChainTargets-1), eff.ImplicitTargetB == spellImplicitTargetChainHealAlly, chainCheckType(eff.ImplicitTargetB), 1<<uint(i)) {
							joinInlineChainGUID(jumpGUID)
						}
					}
				}
				// Spell::SelectImplicitChainTargets (Spell.cpp:1582-1624) runs per
				// leg, so a winning effect carrying one TARGET-object leg and one
				// NEARBY leg chains from both primaries (Spell.cpp:758-779 selects
				// TargetA and TargetB separately, each ending in its own chain arm
				// at :1173/:1575) — the winning block above searched only the first
				// eligible leg (A else B), and the non-winning loops skip the winner.
				// The second leg's pick (nearby) and jumps join on the cone leg's
				// pattern via joinInlineChainGUID ahead of the verdicts below; a
				// genuine scoped-pick miss fails the cast (Spell.cpp:1111),
				// an unknown miss or wire victim chains nothing (the non-winning
				// precedent: no family-pick fallback; the object leg anchors
				// strictly on the wire victim, never on a nearby pick).
				if jumps, _, _, winMask := chainSpellJumps(s.spellModOwnerSessionForMotion(motion), inlineSpell); jumps > 0 {
					if secondTarget, ok := winningSecondChainLeg(inlineSpell, winMask); ok {
						anchor := uint64(0)
						if targetObjectTarget(secondTarget) {
							anchor = spellTarget.UnitGUID
						} else {
							pick, status := s.creatureChainNearbyPick(ctx, motion, inlineSpell, spellID, winMask, secondTarget)
							if status == nearbyPickGenuineMiss {
								s.rearmAISpell(motion, dueSpell, spellID, now)
								return
							}
							if status == nearbyPickFound && pick != 0 {
								anchor = pick
								joinInlineChainGUID(pick)
							}
						}
						if anchor != 0 {
							for _, jumpGUID := range s.spellSearchChainTargetsForMotion(ctx, motion, inlineSpell, spellID, anchor, jumps, secondTarget == spellImplicitTargetChainHealAlly, chainCheckType(secondTarget), winMask) {
								joinInlineChainGUID(jumpGUID)
							}
						}
					}
				}
			}

			// Spell::SelectImplicitChannelTargets (Spell.cpp:980-1032) for a
			// creature caster: TARGET_UNIT_CHANNEL_TARGET (77) adds the live
			// channel's object unit, independent of the wire victim — the
			// twin's leg (boss_ai.go) with the inline join pattern. The
			// inline per-hit legs iterate areaHits / areaCreatureHits,
			// not hitTargets, so the channel target joins those lists
			// too, on the cone leg's pattern: a player joins areaHits
			// (tick slice, else a session fallback), a live motion
			// joins areaCreatureHits, and a static spawn rides the
			// packet only. Runs after every selection leg above so no
			// rebuild drops it, and ahead of the verdicts below.
			if inlineSpellKnown && !isChanneledSpell(inlineSpell) && spellHasUnitChannelTarget(inlineSpell) {
				if channelGUID, ok := s.creatureChannelUnitTarget(motion); ok {
					alreadyHit := false
					for _, hitGUID := range hitTargets {
						if hitGUID == channelGUID {
							alreadyHit = true
							break
						}
					}
					if !alreadyHit {
						hitTargets = append(hitTargets, channelGUID)
						playerJoined := false
						for i := range players {
							if players[i].GUID == channelGUID {
								areaHits = append(areaHits, &players[i])
								playerJoined = true
								break
							}
						}
						if !playerJoined {
							if pickSess := s.findSessionByGUID(channelGUID); pickSess != nil && pickSess.player != nil {
								p := pickSess.player
								areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
								playerJoined = true
							}
						}
						if !playerJoined && s.findCreatureMotion(motion.Map, motion.InstanceID, channelGUID) != nil {
							areaCreatureHits = append(areaCreatureHits, channelGUID)
						}
					}
				}
			}
			// Spell::SelectSpellTargets (Spell.cpp:758-900) selects per effect, so a
			// TARGET-object effect (6/21/25/35/45/57/90/95) adds the wire unit primary
			// via SelectImplicitTargetObjectTargets (Spell.cpp:1558-1580) even when a
			// sibling effect is nearby: the object arm runs regardless of ChainTarget
			// (SelectImplicitChainTargets, Spell.cpp:1582, no-ops at ChainTarget 1
			// after the AddUnitTarget, and excludes the primary from its candidates
			// at higher ChainTarget). The nearby rebuild above drops the wire
			// victim from hitTargets (the area re-sweep re-admits it only for
			// area-enemy/entry-area spells), so a plain or chain TARGET-object
			// primary was dropped from the GO packet, the verdicts, and the
			// per-hit legs below. The rejoin follows the channel leg above:
			// the primary joins hitTargets and the leg list the verdicts and
			// damage legs iterate (areaHits for a player, areaCreatureHits for
			// a live motion; a static spawn rides the packet only). Dedup
			// against hitTargets covers the re-sweep (it appends to both lists).
			// A GO wire primary joins hitTargets only under the AddGOTarget arm (Spell.cpp:2193),
			// deduped (C++ merges the effect mask on a duplicate): it takes no leg list, like a
			// GO-nearby pick — the verdicts and damage legs below iterate the leg lists only, so it
			// rides the packet untouched and never rolls.
			if inlineSpellKnown && (isEntryNearbySpell(inlineSpell) || isGONearbyEntrySpell(inlineSpell) || isHostileNearbySpell(inlineSpell) || isFriendlyNearbySpell(inlineSpell)) && spellHasTargetObjectEffect(inlineSpell) {
				anchor := spellTarget.UnitGUID
				if anchor != 0 && uint16(anchor>>48) != 0xF110 {
					primaryInList := false
					for _, guid := range hitTargets {
						if guid == anchor {
							primaryInList = true
							break
						}
					}
					if !primaryInList {
						hitTargets = append(hitTargets, anchor)
						playerJoined := false
						for i := range players {
							if players[i].GUID == anchor {
								areaHits = append(areaHits, &players[i])
								playerJoined = true
								break
							}
						}
						if !playerJoined {
							if pickSess := s.findSessionByGUID(anchor); pickSess != nil && pickSess.player != nil {
								p := pickSess.player
								areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
								playerJoined = true
							}
						}
						if !playerJoined && s.findCreatureMotion(motion.Map, motion.InstanceID, anchor) != nil {
							areaCreatureHits = append(areaCreatureHits, anchor)
						}
					}
				}
				if anchor != 0 && uint16(anchor>>48) == 0xF110 {
					goInList := false
					for _, guid := range hitTargets {
						if guid == anchor {
							goInList = true
							break
						}
					}
					if !goInList {
						hitTargets = append(hitTargets, anchor)
						noteGOEffectMask(anchor, wireGOMask)
					}
				}
			}
			// Spell::SelectImplicitCasterObjectTargets (Spell.cpp:1500-1556) on
			// the inline path, the twin of the castCreatureSpellInternal arm:
			// caster-reference unit legs (1/27/92/94/96-103) join hitTargets
			// and the leg lists the verdicts and per-hit legs iterate
			// (areaHits for a player, areaCreatureHits for a live motion —
			// the channel leg's pattern above). Runs after the nearby
			// replacement and the TARGET-object rejoin above so no rebuild
			// drops it, and ahead of the verdict loop below. Deduped
			// against hitTargets and the leg lists (AddUnitTarget,
			// Spell.cpp:2152).
			inlineCasterObjectTargets := s.creatureCasterObjectTargets(motion, inlineSpell)
			for i := range inlineSpell.Effects {
				for _, casterGUID := range inlineCasterObjectTargets[i] {
					inList := false
					for _, guid := range hitTargets {
						if guid == casterGUID {
							inList = true
							break
						}
					}
					if !inList {
						hitTargets = append(hitTargets, casterGUID)
					}
					joined := false
					if target != nil && casterGUID == target.GUID {
						joined = true
					}
					for _, hit := range areaHits {
						if hit != nil && hit.GUID == casterGUID {
							joined = true
							break
						}
					}
					if !joined {
						for pi := range players {
							if players[pi].GUID == casterGUID {
								areaHits = append(areaHits, &players[pi])
								joined = true
								break
							}
						}
					}
					if !joined {
						if pickSess := s.findSessionByGUID(casterGUID); pickSess != nil && pickSess.player != nil {
							p := pickSess.player
							areaHits = append(areaHits, &playerPos{Map: p.Map, InstanceID: p.InstanceID, X: p.X, Y: p.Y, Z: p.Z, GUID: pickSess.playerGUID, Race: p.Race, Class: p.Class, Level: p.Level, IsGM: (p.ExtraFlags&playerExtraGMOn != 0) || (p.PlayerFlags&playerFlagGM != 0), SeesHidden: pickSess.gmVisibilityDetect != 0, IsDead: (p.Health == 0 && p.MaxHealth > 0) || p.PlayerFlags&playerFlagGhost != 0, FactionTemplate: pickSess.effectiveFactionTemplate(p.Race), Reputations: playerReputationMap(p.Reputations), Sess: pickSess})
							joined = true
						}
					}
					if !joined {
						creatureJoined := false
						for _, guid := range areaCreatureHits {
							if guid == casterGUID {
								creatureJoined = true
								break
							}
						}
						if !creatureJoined && s.findCreatureMotion(motion.Map, motion.InstanceID, casterGUID) != nil {
							areaCreatureHits = append(areaCreatureHits, casterGUID)
						}
					}
				}
			}
			// Spell::AddUnitTarget reflect arm (Spell.cpp:2152, 2173-2188) on
			// the inline path: a victim whose reflect roll succeeds becomes a
			// REFLECT miss and the spell returns to the motion
			// (PreprocessTarget / DoEffectOnLaunchTarget, Spell.cpp:2350,
			// 7740-7743). Runs ahead of SendSpellGo like C++ (AddUnitTarget
			// precedes 4338). Each reflected target produces its own return
			// trip; reflected targets take no per-hit legs below.
			reflectedSet := map[uint64]bool{}
			evadedSet := map[uint64]bool{}
			immuneSet := map[uint64]bool{}
			missSet := map[uint64]uint8{}
			type inlineReflectTrip struct {
				victim *playerPos
				status uint8
			}
			var reflectTrips []inlineReflectTrip
			type inlineCreatureReflectTrip struct {
				guid   uint64
				status uint8
			}
			var creatureReflectTrips []inlineCreatureReflectTrip
			if inlineSpellKnown {
				verdictPlayers := append([]*playerPos{target}, areaHits...)
				if nearbyReplacesWireVictim {
					verdictPlayers = areaHits
				}
				for _, p := range verdictPlayers {
					if p == nil || p.GUID == 0 || reflectedSet[p.GUID] {
						continue
					}
					if s.serverCreatureSpellImmuneVerdict(ctx, motion, inlineSpell, p.GUID) {
						immuneSet[p.GUID] = true
						continue
					}
					// A creature wire victim (the S2 synthesized view: nil
					// session, live motion) rolls the generic verdict
					// (serverCastCreatureReflectVerdict), not the player
					// reflect arm — the player arm returns false on a nil
					// session, so a reflecting creature victim took full
					// damage and never produced a return trip. Mirrors the
					// area-creature loop below; the trailing NON_ATTACKABLE
					// recheck still runs for a clean verdict.
					if p.Sess == nil && s.findCreatureMotion(motion.Map, motion.InstanceID, p.GUID) != nil {
						reflected, evaded, status := s.serverCastCreatureReflectVerdict(ctx, motion, inlineSpell, p.GUID)
						if evaded {
							evadedSet[p.GUID] = true
						} else if reflected {
							reflectedSet[p.GUID] = true
							creatureReflectTrips = append(creatureReflectTrips, inlineCreatureReflectTrip{guid: p.GUID, status: status})
						} else if miss := s.serverCreatureSpellMissVerdict(ctx, motion, inlineSpell, p.GUID); miss != protocol.SpellMissNone {
							missSet[p.GUID] = miss
						} else if s.serverCreatureFullyEffectImmuneVerdict(ctx, motion, inlineSpell, p.GUID) {
							missSet[p.GUID] = protocol.SpellMissImmune2
						}
					} else if ok, status := s.serverInlineReflectVerdict(ctx, motion, inlineSpell, p); ok {
						reflectedSet[p.GUID] = true
						reflectTrips = append(reflectTrips, inlineReflectTrip{victim: p, status: status})
					} else if miss := s.serverCreatureSpellMissVerdict(ctx, motion, inlineSpell, p.GUID); miss != protocol.SpellMissNone {
						missSet[p.GUID] = miss
					} else if s.serverCreatureFullyEffectImmuneVerdict(ctx, motion, inlineSpell, p.GUID) {
						missSet[p.GUID] = protocol.SpellMissImmune2
					}
					// Spell::PreprocessSpellHit NON_ATTACKABLE recheck (Spell.cpp:2740-2741)
					// for a delayed inline spell: a clean player victim carrying the
					// flag misses as EVADE (the charmer/owner exception is vacuous
					// here — a player victim is never the motion caster, and Go
					// models no charmed-player charmer). It joins evadedSet ahead
					// of the GO miss list below and the strip/assist/threat/damage
					// legs, matching C++ where the EVADE return precedes them.
					if inlineSpell.Speed > 0 && !reflectedSet[p.GUID] && missSet[p.GUID] == protocol.SpellMissNone && s.serverSpellNonAttackableEvade(motion.Map, motion.InstanceID, motion.GUID, inlineSpell, p.GUID) {
						evadedSet[p.GUID] = true
					}
				}
				// Creature victims roll the generic verdict (serverCastCreatureReflectVerdict):
				// reflect via creatureCheckSpellReflection, evade ahead of the roll
				// (Object.cpp:2637-2639) for evading creatures. Reflected creatures
				// take no per-hit legs below (same as reflected players); their
				// return trip on the motion runs below via
				// applyInlineCreatureReflectReturnTrip.
				for _, guid := range areaCreatureHits {
					if guid == 0 || reflectedSet[guid] || evadedSet[guid] {
						continue
					}
					if s.serverCreatureSpellImmuneVerdict(ctx, motion, inlineSpell, guid) {
						immuneSet[guid] = true
						continue
					}
					reflected, evaded, status := s.serverCastCreatureReflectVerdict(ctx, motion, inlineSpell, guid)
					if evaded {
						evadedSet[guid] = true
						continue
					}
					if reflected {
						reflectedSet[guid] = true
						creatureReflectTrips = append(creatureReflectTrips, inlineCreatureReflectTrip{guid: guid, status: status})
					}
					if !reflected {
						if miss := s.serverCreatureSpellMissVerdict(ctx, motion, inlineSpell, guid); miss != protocol.SpellMissNone {
							missSet[guid] = miss
						} else if s.serverCreatureFullyEffectImmuneVerdict(ctx, motion, inlineSpell, guid) {
							missSet[guid] = protocol.SpellMissImmune2
						}
					}
					// Spell::PreprocessSpellHit NON_ATTACKABLE recheck (Spell.cpp:2740-2741)
					// for a delayed inline spell, creature-victim twin of the player
					// arm above: a clean creature victim carrying the flag misses
					// as EVADE unless its charmer/owner is the motion.
					if !reflected && missSet[guid] == protocol.SpellMissNone && s.serverSpellNonAttackableEvade(motion.Map, motion.InstanceID, motion.GUID, inlineSpell, guid) {
						evadedSet[guid] = true
					}
				}
			}
			var missStatus []protocol.SpellMissStatus
			packetHits := make([]uint64, 0, len(hitTargets))
			for _, guid := range hitTargets {
				if reflectedSet[guid] || evadedSet[guid] || immuneSet[guid] || missSet[guid] != protocol.SpellMissNone {
					continue
				}
				packetHits = append(packetHits, guid)
			}
			for _, trip := range creatureReflectTrips {
				// ProcReflectDelayed (Spell.cpp:2181) for a creature reflector:
				// the charge arm runs on the same timer (the taken-side proc
				// loop has no creature event-list model here).
				s.armCastCreatureReflectProcDelayed(ctx, motion, trip.guid, inlineSpell)
			}
			for _, trip := range reflectTrips {
				// ProcReflectDelayed (Spell.cpp:2181): at outbound-missile
				// arrival the reflector's taken-side auras proc with
				// PROC_HIT_REFLECT — armed here, ahead of the GO send,
				// matching the C++ AddUnitTarget position.
				s.armInlineReflectProcDelayed(motion, trip.victim, inlineSpell)
			}
			// Spell::UpdateSpellCastDataTargets (Spell.cpp:4486-4508) walks
			// m_UniqueTargetInfo in target order, so miss entries ride hit
			// order — not map iteration order, which is random per cast.
			reflectStatus := make(map[uint64]uint8, len(creatureReflectTrips)+len(reflectTrips))
			for _, trip := range creatureReflectTrips {
				reflectStatus[trip.guid] = trip.status
			}
			for _, trip := range reflectTrips {
				reflectStatus[trip.victim.GUID] = trip.status
			}
			for _, guid := range hitTargets {
				if evadedSet[guid] {
					missStatus = append(missStatus, protocol.SpellMissStatus{TargetGUID: guid, Reason: protocol.SpellMissEvade})
					continue
				}
				if immuneSet[guid] {
					missStatus = append(missStatus, protocol.SpellMissStatus{TargetGUID: guid, Reason: protocol.SpellMissImmune})
					continue
				}
				if miss, missed := missSet[guid]; missed {
					missStatus = append(missStatus, protocol.SpellMissStatus{TargetGUID: guid, Reason: miss})
					continue
				}
				if status, ok := reflectStatus[guid]; ok {
					missStatus = append(missStatus, protocol.SpellMissStatus{TargetGUID: guid, Reason: protocol.SpellMissReflect, ReflectStatus: status})
				}
			}
			// Spell::TakePower (Spell.cpp:3449-3456) + Spell::SendSpellCooldown
			// (Spell.cpp:3463), the inline twin of the castCreatureSpellInternal arm:
			// the stashed CheckPower cost drains after selection and the spell-history
			// cooldown starts, both ahead of the LAUNCH pre-pass below (3465) and the
			// GO packet — a failed CheckCast above never drains or records, matching C++.
			if inlineSpellKnown {
				takeCreatureSpellPower(inlineSpell, motion, inlinePowerCost)
				if inlineSpell.PowerType == creaturePowerRune {
					s.spendBotRunes(motion, inlineSpell.ID, inlineSpell.RuneCostID)
				}
				s.recordCreatureSpellCooldown(motion, inlineSpell)
				// Spell::cast (Spell.cpp:3196-3197) + CanHaveGlobalCooldown
				// (Spell.cpp:8215-8222), the inline twin of the
				// castCreatureSpellInternal record: the inline cast is
				// non-triggered, and only pets and charmed motions carry a
				// GCD in C++ (wild creatures have no CharmInfo). Charmed
				// wild creatures never reach this path (stepCreatureMotion
				// returns early for them), so in practice this fires for
				// charmed pets only.
				if motionIsPet(motion) || motion.Charmed {
					s.triggerPetGlobalCooldown(motion, inlineSpell, now)
				}
			}
			// Spell::handle_immediate channel-state arm (Spell.cpp:3569-
			// 3596), the inline twin of the castCreatureSpellInternal
			// stamp in boss_ai.go: SendChannelStart precedes the
			// launch legs, so the stamp lands here, ahead of the
			// trigger pre-pass below — a 76/106 spell triggered by
			// this channel spell resolves against it. spellTarget
			// carries the final resolved destination (set at the
			// initial resolution, re-set/cleared by the redirect
			// arms, untouched by the area legs), and its wire target
			// is the channel object unless the spell has a
			// destination, in which case C++ uses the caster.
			if castMs := s.creatureAISpellCastTimeMs(motion, dueSpell); isChanneledSpell(dueSpell) && s != nil && s.Data != nil {
				if dur, ok, derr := s.Data.SpellDuration(dueSpell.DurationIndex, 1); derr == nil && ok && dur > 0 {
					channelUntil := now.Add(time.Duration(castMs+uint32(dur)) * time.Millisecond)
					channelObj := spellTarget.UnitGUID
					channelHasDest := spellTarget.Flags&protocol.SpellTargetFlagDestLocation != 0
					if channelHasDest {
						channelObj = motion.GUID
					}
					stampCreatureChannel(motion, dueSpell.ID, channelObj, channelHasDest, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z, channelUntil)
				}
			}
			// Spell::EffectTriggerSpell (SpellEffects.cpp:823) on the
			// inline path, the LAUNCH pre-pass: C++ runs
			// HandleLaunchPhase ahead of SendSpellGo (Spell.cpp:3465,
			// 3468), so the trigger-spell LAUNCH_TARGET/LAUNCH arms
			// land before the GO packet below, not in the HIT
			// dispatch after it — the twin mixes both LAUNCH modes
			// in one call, so the split here is positional, not
			// per-mode: the per-target arm fires only for
			// needs-caster triggered spells on landed targets, and
			// the once-per-cast arm fires unless the per-target arm
			// owns the effect. Gated on inlineSpellKnown like the
			// HIT legs below; the reflected map is built the same
			// way the HIT block builds it (reflectedSet keys at
			// None, trip statuses overriding). A victim-targeted
			// AI spell carrying a trigger effect previously
			// triggered nothing server-side (non-victim casts ride
			// castCreatureSpellInternal, which already runs this
			// pre-pass). Interrupt 68 (LAUNCH_TARGET) + charge 96 (LAUNCH_TARGET movement; its HIT attack leg is player-caster-only) + charge-dest 149 (LAUNCH) + jump 41 (LAUNCH_TARGET) + jump-dest 42 (LAUNCH) + leap-back 138 (LAUNCH_TARGET) ride the same pre-pass via their twins.
			if inlineSpellKnown {
				launchReflected := make(map[uint64]uint8, len(reflectedSet))
				for guid := range reflectedSet {
					launchReflected[guid] = protocol.SpellMissNone
				}
				for _, trip := range reflectTrips {
					if trip.victim != nil {
						launchReflected[trip.victim.GUID] = trip.status
					}
				}
				for _, trip := range creatureReflectTrips {
					launchReflected[trip.guid] = trip.status
				}
				for i := range inlineSpell.Effects {
					switch inlineSpell.Effects[i].Effect {
					case spellEffectTriggerSpell, spellEffectTriggerSpellWithValue:
						s.creatureEffectTriggerSpell(ctx, motion, inlineSpell, spellID, inlineSpell.Effects[i], spellTarget.UnitGUID, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), launchReflected, evadedSet, immuneSet, missSet)
					case spellEffectInterruptCast:
						s.creatureEffectInterruptCast(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), launchReflected, evadedSet, immuneSet, missSet)
					case spellEffectCharge:
						s.creatureEffectCharge(ctx, motion, inlineSpell, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), launchReflected, evadedSet, immuneSet, missSet)
					case spellEffectChargeDest:
						s.creatureEffectChargeDest(ctx, motion, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z)
					case spellEffectJump:
						s.creatureEffectJump(ctx, motion, inlineSpell, i, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), launchReflected, evadedSet, immuneSet, missSet)
					case spellEffectJumpDest:
						s.creatureEffectJumpDest(ctx, motion, inlineSpell, i, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z)
					case spellEffectLeapBack:
						s.creatureEffectLeapBack(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), launchReflected, evadedSet, immuneSet, missSet)
					}
				}
			}
			// Per-effect GO mask (Spell.cpp:2193, :4512), inline-path twin of
			// the player-path filter.
			packetHits = s.filterGOPacketTargetsByEffectMaskWithMasks(ctx, motion.Map, motion.InstanceID, inlineSpell, spellTarget, packetHits, goEffectMasks)
			// Twin of the boss_ai.go GO-copy src gate: C++ SendSpellGo
			// writes m_targets after InitExplicitTargets (SetSrc to
			// the caster when the explicit mask needs SOURCE_LOCATION,
			// Spell.cpp:720-727) and the TARGET_SRC_CASTER arm
			// (Spell.cpp:931). GO copy only; the cast's own target
			// struct is untouched for the HIT legs below.
			goTarget := finalizeSessionSrcTarget(inlineSpell, spellTarget, false, motion.X, motion.Y, motion.Z)
			// Instant non-triggered casts ride START immediately ahead of GO, the C++
			// prepare->cast packet order for cast time 0 (twin comment above);
			// cast-time casts already sent START at the deferral point and
			// reach GO only on the firing run, whose snapshot is suppressed.
			if inlineStartKnown {
				schoolMask, mechanicMask := s.creatureSpellImmunityMasks(creatureAuraKeyForMotion(motion))
				s.sendCreatureSpellStart(motion, inlineStartTargetGUID, protocol.BuildSpellStartWithPower(motion.GUID, motion.GUID, castID, spellID, creatureStartCastFlags(inlineSpell, schoolMask, mechanicMask), 0, inlineStartTarget, nil, s.creatureSpellAmmoData(ctx, motion), spellStartImmunities(schoolMask, mechanicMask)))
			}
			// Spell::SendSpellGo (Spell.cpp:4294-4296): CAST_FLAG_AMMO for
			// REQ_AMMO / CU_NEEDS_AMMO_DATA, the block from
			// creatureSpellAmmoData. The inline arm carries no PENDING /
			// NO_GCD legs (unlike the boss_ai.go funnel), so only AMMO
			// is added to the base GO flag.
			inlineGoFlags := spellCastFlagGo
			if inlineSpell.Attributes&spellAttr0ReqAmmo != 0 || inlineSpell.AttributesCu&spellAttr0CUNeedsAmmoData != 0 {
				inlineGoFlags |= protocol.SpellCastFlagAmmo
			}
			goPkt := protocol.BuildSpellGoWithPower(motion.GUID, motion.GUID, castID, spellID, inlineGoFlags, castTimeStamp, packetHits, missStatus, goTarget, nil, protocol.SpellGoTrailerExtras{Ammo: s.creatureSpellAmmoData(ctx, motion)})
			if target.Sess != nil {
				_ = target.Sess.write(uint16(protocol.OpcodeSMSG_SPELL_GO), goPkt, true)
			}
			if s != nil {
				s.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELL_GO), goPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, target.Sess)
				// spell_gen_dungeon_credit AfterHit (spell_generic.cpp:1553-1580),
				// once per cast: the reflected map mirrors the aura block below
				// (reflectedSet keys at None, trip statuses overriding).
				{
					reflected := make(map[uint64]uint8, len(reflectedSet))
					for guid := range reflectedSet {
						reflected[guid] = protocol.SpellMissNone
					}
					for _, trip := range reflectTrips {
						if trip.victim != nil {
							reflected[trip.victim.GUID] = trip.status
						}
					}
					for _, trip := range creatureReflectTrips {
						reflected[trip.guid] = trip.status
					}
					s.maybeCreditDungeonEncounterSpellCast(ctx, motion, spellID, hitTargets, reflected, evadedSet, immuneSet, missSet)
				}
			}
			// Spell::cast (Spell.cpp:3471-3472): a non-channeled cast releases
			// the spell focus after SendSpellGo; the 1s delay tail re-acquires
			// the saved target in the motion tick (Creature::Update,
			// Creature.cpp:824-829). Channeled casts keep the focus until the
			// channel ends (Spell::finish, Spell.cpp:3916). The twin path
			// (boss_ai.go) carries the same arm; a cast that never focused
			// (instant, or a failed SetSpellFocus guard) releases nothing —
			// creatureReleaseSpellFocus no-ops on a spell-id mismatch.
			if !isChanneledSpell(inlineSpell) {
				s.creatureReleaseSpellFocus(motion, spellID, true, now)
			}
			// Twin of the boss_ai.go arm: Spell::handle_immediate
			// (Spell.cpp:3493) sends MSG_CHANNEL_START after SendSpellGo
			// (:3468) for channeled casts. The firing run reaches this
			// site only at fire time; the t0 schedule run returns early.
			if isChanneledSpell(inlineSpell) && s != nil && s.Data != nil {
				if dur, ok, derr := s.Data.SpellDuration(inlineSpell.DurationIndex, 1); derr == nil && ok && (dur > 0 || dur == -1) {
					channelPkt := protocol.BuildChannelStart(motion.GUID, spellID, uint32(dur))
					if target.Sess != nil {
						_ = target.Sess.write(uint16(protocol.OpcodeMSG_CHANNEL_START), channelPkt, true)
					}
					s.broadcastToVisibleSet(uint16(protocol.OpcodeMSG_CHANNEL_START), channelPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, target.Sess)
					// Spell::SendChannelStart (Spell.cpp:4669-4687): a
					// channeled cast focuses its channel target unless a
					// focus is already live (a cast-time channel set one at
					// prepare with a null target). The channel object is
					// the caster with a destination, else the wire target
					// (the stamp block's formula above); with no channel
					// target C++ sets no focus at all (`if (channelTarget)`).
					if !s.creatureHasSpellFocus(motion, spellID) {
						channelObj := spellTarget.UnitGUID
						if channelObj == 0 {
							channelObj = target.GUID
						}
						if spellTarget.Flags&protocol.SpellTargetFlagDestLocation != 0 {
							channelObj = motion.GUID
						}
						if channelObj != 0 {
							s.creatureSetSpellFocus(motion, spellID, inlineSpell, channelObj, 0, now)
						}
					}
				}
			}

			// Spell::PreprocessSpellHit (Spell.cpp:2743-2744) HITBYSPELL arm
			// for the inline victim cast, ahead of the assist loop below
			// and the effect/damage dispatch: a valid-attack-target hit
			// strips the victim's pre-existing HITBYSPELL-flagged auras
			// at hit time, before any effect — the boss_ai twin's
			// position. The inline damage arms' strip (excepting the
			// hitting spell) stays as damage-time coverage, but on this
			// path it now only sees auras applied by earlier effects of
			// the same cast. Verdict gates mirror the assist loop;
			// reflected targets skip outright (a landed reflect
			// retargets to the caster, self-gated — but the original
			// victim must not be stripped); GO GUIDs no-op in the
			// helper. No exception: C++ strips pre-existing auras of
			// every spell here, including the hitting spell's own.
			// Cast-time casts reach this site only on the firing run,
			// so the strip fires once, like the assist loop.
			if inlineSpellKnown {
				stripSeen := make(map[uint64]bool, len(hitTargets))
				for _, guid := range hitTargets {
					if guid == 0 || stripSeen[guid] {
						continue
					}
					stripSeen[guid] = true
					if reflectedSet[guid] || evadedSet[guid] || immuneSet[guid] || missSet[guid] != protocol.SpellMissNone {
						continue
					}
					s.stripHitBySpellAurasForCreatureCaster(motion, guid)
				}
			}
			// Spell::PreprocessSpellHit friendly-assist arms (Spell.cpp:2752-2765)
			// for the inline victim cast: the boss_ai twin's loop, over the
			// same final hitTargets ahead of the HandleThreatSpells block
			// below. The wire-victim-only rationale does not cover this
			// path: hitTargets also carries the friendly-area leg
			// (hasFriendlyAreaEffect), the friendly-nearby pick
			// (TARGET_UNIT_NEARBY_PARTY/ALLY/RAID), the friendly-cone leg,
			// and entry-area matches, so a friendly in-combat target or a
			// friendly target carrying UNIT_STATE_ATTACK_PLAYER can ride
			// this cast. Verdict gates mirror the twin (reflected, evaded,
			// immune and missed targets take no leg; a landed reflect
			// retargets to the caster, dropped by the self gate alongside
			// self-casts); GO GUIDs never reach a Unit hit leg. Dedupe
			// mirrors the twin's m_UniqueTargetInfo iteration.
			if inlineSpellKnown {
				assistSeen := make(map[uint64]bool, len(hitTargets))
				for _, guid := range hitTargets {
					if guid == 0 || assistSeen[guid] {
						continue
					}
					assistSeen[guid] = true
					if uint16(guid>>48) == 0xF110 {
						continue
					}
					if reflectedSet[guid] || evadedSet[guid] || immuneSet[guid] || missSet[guid] != protocol.SpellMissNone {
						continue
					}
					if guid == motion.GUID {
						continue
					}
					s.flagCreatureAssistContestedPvP(motion, guid)
					s.forwardCreatureAssistThreat(motion, guid, inlineSpell)
				}
			}
			// Spell::HandleThreatSpells (Spell.cpp:5096-5151) for the
			// inline victim cast: _handle_immediate_phase runs it ahead
			// of the HIT arms (Spell.cpp:3718), so it lands here, after
			// GO + channel-start and ahead of the effect/damage dispatch
			// below, over ALL unique targets with the same verdict gates
			// as the boss_ai twin (reflected/evaded/immune/missed take
			// the zero leg). Cast-time casts reach this site only on the
			// firing run (the t0 schedule run returns early), so the
			// threat fires once, like the twin's deferred fire.
			if inlineSpellKnown {
				s.handleCreatureSpellInitialThreat(ctx, motion, inlineSpell, func() float64 { return s.creatureBaseAttackPower(ctx, motion) }, s.spellModOwnerSession(motion.Map, motion.InstanceID, motion.GUID), hitTargets, func(guid uint64) bool {
					return reflectedSet[guid] || evadedSet[guid] || immuneSet[guid] || missSet[guid] != protocol.SpellMissNone
				})
			}
			schoolMask := uint8(1)
			damage, leechDamage, hasDBCSpell := uint32(0), uint32(0), false
			if s != nil && s.Data != nil {
				if spellInfo, found, err := s.Data.Spell(spellID); err == nil && found {
					if spellInfo.SchoolMask != 0 {
						schoolMask = uint8(spellInfo.SchoolMask)
					}
					damage, leechDamage, hasDBCSpell = creatureSpellDamage(ctx, s, spellInfo, motion.Level, false, nil, motion)
				}
			}
			if !hasDBCSpell {
				lvl := float64(motion.Level)
				if lvl < 1 {
					lvl = 1
				}
				baseDmg := lvl * 1.5
				damage = uint32(baseDmg + rand.Float64()*(baseDmg*0.5))
				if damage < 1 {
					damage = 1
				}
			}
			// Spell::SelectImplicitAreaTargets (Spell.cpp:1227): the per-hit
			// legs run for every enemy in the area, not just the wire victim.
			// Reflected victims take no per-hit legs — in C++ the REFLECT miss
			// condition keeps _spellHitTarget away from the reflector
			// (Spell.cpp:2350), and the return trip below is the only effect
			// that lands.
			// Spell::EffectInstaKill (SpellEffects.cpp:274-296) on the
			// inline path: C++ runs the effect dispatch (DoTargetSpellHit
			// per effect index, Spell.cpp:3555-3566) ahead of
			// DoDamageAndTriggers, so an effect-1 AI spell kills its hit
			// victims before the damage/hook/trigger legs below run — the
			// shared creature-caster twin (boss_ai.go) carries the gates,
			// the INSTAKILLLOG fan-out and the kill funnels. Reflected
			// victims take no leg here (their return trip below is the
			// only effect that lands). A victim the twin kills skips the
			// damage legs below: C++ never deals damage to an instakill
			// victim, and the damage path's own death chain would
			// double-fire. Only victims alive before the twin ran are
			// skipped, so a pre-dead target keeps its previous hit-leg
			// behavior.
			instaKilled := map[uint64]bool{}
			if inlineSpellKnown && spellHasEffect(inlineSpell, spellEffectInstaKill) {
				var instaTargets []uint64
				aliveBefore := map[uint64]bool{}
				instaKillPlayers := append([]*playerPos{target}, areaHits...)
				if nearbyReplacesWireVictim {
					instaKillPlayers = areaHits
				}
				instaCreatures := areaCreatureHits
				if coneSet := bossConeKindSet(inlineSpell, func(eff wotlk.SpellEffect) bool { return eff.Effect == spellEffectInstaKill }, inlineConePart); coneSet != nil {
					keptPlayers := instaKillPlayers[:0]
					for _, p := range instaKillPlayers {
						if p != nil {
							if _, ok := coneSet[p.GUID]; ok {
								keptPlayers = append(keptPlayers, p)
							}
						}
					}
					instaKillPlayers = keptPlayers
					keptCreatures := make([]uint64, 0, len(areaCreatureHits))
					for _, guid := range areaCreatureHits {
						if _, ok := coneSet[guid]; ok {
							keptCreatures = append(keptCreatures, guid)
						}
					}
					instaCreatures = keptCreatures
				}
				for _, p := range instaKillPlayers {
					if p == nil || p.GUID == 0 || reflectedSet[p.GUID] || immuneSet[p.GUID] || missSet[p.GUID] != protocol.SpellMissNone {
						continue
					}
					instaTargets = append(instaTargets, p.GUID)
					if p.Sess != nil && p.Sess.player != nil && p.Sess.player.Health > 0 {
						aliveBefore[p.GUID] = true
					}
				}
				// Area-selected creatures take the twin too (creatureEffectInstaKill
				// resolves creature GUIDs via creatureInstaKillVictim); reflected
				// and evaded creatures are excluded like reflected players — a
				// reflected creature's instakill lands on the motion only via
				// the return trip below.
				creatureAliveBefore := map[uint64]bool{}
				for _, guid := range instaCreatures {
					if guid == 0 || reflectedSet[guid] || evadedSet[guid] || immuneSet[guid] || missSet[guid] != protocol.SpellMissNone {
						continue
					}
					instaTargets = append(instaTargets, guid)
					if tm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); tm != nil && tm.Health > 0 {
						creatureAliveBefore[guid] = true
					}
				}
				if len(instaTargets) > 0 {
					s.creatureEffectInstaKill(ctx, motion, spellID, instaTargets, nil, nil, nil, nil)
					for _, p := range append([]*playerPos{target}, areaHits...) {
						if p == nil || !aliveBefore[p.GUID] {
							continue
						}
						if p.Sess != nil && p.Sess.player != nil && p.Sess.player.Health == 0 {
							instaKilled[p.GUID] = true
						}
					}
					for guid := range creatureAliveBefore {
						if tm := s.findCreatureMotion(motion.Map, motion.InstanceID, guid); tm == nil || tm.Health == 0 {
							instaKilled[guid] = true
						}
					}
				}
			}
			// Spell::EffectApplyAura (SpellEffects.cpp) on the inline path:
			// C++ runs the effect dispatch (DoTargetSpellHit per effect
			// index, Spell.cpp:3555-3566) ahead of DoDamageAndTriggers,
			// so a victim-targeted AI spell carrying an aura effect
			// applies it before the damage legs below — the inline path
			// previously ran damage, leech and instakill only, so a
			// victim-targeted debuff/DoT never landed server-side
			// (non-victim casts ride castCreatureSpellInternal, which
			// already runs this arm). The shared twin carries the
			// dead/reflect/evade/immune/miss gates; reflected victims
			// retarget to the caster through the twin's None-status
			// arm, like the reflect return trips below. InstaKilled
			// victims are already dead here, so the twin's dead gate
			// skips them. Gated on inlineSpellKnown like the twin
			// above; GO GUIDs in hitTargets take no leg in the twin.
			if inlineSpellKnown {
				reflected := make(map[uint64]uint8, len(reflectedSet))
				for guid := range reflectedSet {
					reflected[guid] = protocol.SpellMissNone
				}
				for _, trip := range reflectTrips {
					if trip.victim != nil {
						reflected[trip.victim.GUID] = trip.status
					}
				}
				for _, trip := range creatureReflectTrips {
					reflected[trip.guid] = trip.status
				}
				s.creatureEffectApplyAura(ctx, motion, inlineSpell, bossConeUnionTargets(inlineSpell, bossConeAuraEffect, hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet, nil, false)
				// Spell::EffectPersistentAreaAura (SpellEffects.cpp) on the
				// inline path, same dispatch-ahead-of-damage position:
				// a victim-targeted AI spell carrying effect 27 spawns
				// no dynobj on this path today, so its ground aura never
				// applies. The twin self-gates on the 27 effect and a
				// positive duration/radius; the center is the 27 effect's
				// own m_destTargets slot (inlineDyn*, stamped at the
				// resolver runs above), not spellTarget.Destination —
				// the GO packet's spell-final dest, which a dest-family
				// effect after the 27 effect must not move.
				s.creatureEffectPersistentAreaAura(ctx, motion, inlineSpell, inlineDynHasDest, inlineDynX, inlineDynY, inlineDynZ)
				// Spell::EffectHeal (SpellEffects.cpp:1393) + EffectHealPct
				// (:1477) + EffectHealMaxHealth (:3488) + EffectHealMechanical
				// (:1495) + EffectEnergize (:1775) + EffectEnergizePct (:1847)
				// + EffectPowerDrain (:1265) + EffectPowerBurn (:1352) on the
				// inline path, same dispatch-ahead-of-damage position as the
				// aura leg above (DoTargetSpellHit per effect index,
				// Spell.cpp:3555-3566): a victim-targeted AI spell carrying
				// one of these effects previously healed, energized or
				// drained nothing server-side (non-victim casts ride
				// castCreatureSpellInternal, which already runs these arms).
				// The twins carry the dead/reflect/evade/immune/miss gates;
				// GO GUIDs in hitTargets take no leg in them. The burn
				// damage leg (drained x effect-value multiplier into
				// TargetInfo.Damage, SpellEffects.cpp:1382) stays out like
				// the twin's: the inline damage leg below is DBC-value
				// driven, not amount-driven. Spell::EffectDispel
				// (:2429) + EffectDispelMechanic (:4733) +
				// EffectRemoveAura (:5611) + EffectModifyThreatPercent
				// (:4915) on the inline path, same
				// dispatch-ahead-of-damage position: all four are
				// HIT_TARGET arms in C++, so they join this per-effect
				// loop rather than the LAUNCH pre-pass above. The
				// twins carry the dead/reflect/evade/immune/miss gates;
				// GO GUIDs in hitTargets take no leg in them.
				for i := range inlineSpell.Effects {
					switch inlineSpell.Effects[i].Effect {
					case spellEffectHeal:
						s.creatureEffectHeal(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectHealMechanical:
						s.creatureEffectHealMechanical(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectHealMaxHealth:
						s.creatureEffectHealMaxHealth(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectHealPct:
						s.creatureEffectHealPct(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectEnergize:
						s.creatureEffectEnergize(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectEnergizePct:
						s.creatureEffectEnergizePct(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectPowerDrain:
						s.creatureEffectPowerDrain(ctx, motion, inlineSpell, inlineSpell.Effects[i], i, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectPowerBurn:
						s.creatureEffectPowerBurn(ctx, motion, inlineSpell, inlineSpell.Effects[i], i, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectDispel:
						s.creatureEffectDispel(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectDispelMechanic:
						s.creatureEffectDispelMechanic(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectRemoveAura:
						s.creatureEffectRemoveAura(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectModifyThreatPercent:
						s.creatureEffectModifyThreatPercent(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectForceCast, spellEffectForceCastWithValue, spellEffectForceCast2:
						s.creatureEffectForceCast(ctx, motion, inlineSpell, spellID, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectTriggerMissile, spellEffectTriggerMissileWithValue:
						s.creatureEffectTriggerMissile(ctx, motion, inlineSpell, spellID, inlineSpell.Effects[i], spellTarget.UnitGUID, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectThreat:
						s.creatureEffectThreat(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectAttackMe:
						s.creatureEffectTaunt(ctx, motion, spellID, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectTeleportUnits:
						s.creatureEffectTeleportUnits(ctx, motion, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectKnockBack, spellEffectKnockBackDest:
						s.creatureEffectKnockBack(ctx, motion, inlineSpell, inlineSpell.Effects[i], (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectResurrect:
						s.creatureEffectResurrect(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectResurrectNew:
						s.creatureEffectResurrectNew(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectLeap:
						s.creatureEffectLeap(ctx, motion, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectTeleportUnitsFaceCaster:
						s.creatureEffectTeleUnitsFaceCaster(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectPullTowards:
						s.creatureEffectPullTowards(ctx, motion, inlineSpell.Effects[i].MiscValue, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectPullTowardsDest:
						s.creatureEffectPullTowardsDest(ctx, motion, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z, inlineSpell.Effects[i].MiscValue, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectDistract:
						s.creatureEffectDistract(ctx, motion, inlineSpell, inlineSpell.Effects[i], (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectSanctuary:
						s.creatureEffectSanctuary(ctx, motion, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectQuestComplete, spellEffectQuestClear, spellEffectQuestFail, spellEffectQuestStart:
						s.creatureEffectQuest(ctx, motion, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectReputation:
						s.creatureEffectReputation(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectAddHonor:
						s.creatureEffectAddHonor(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectKillCredit, spellEffectKillCreditGroup:
						s.creatureEffectKillCredit(ctx, motion, spellID, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectSkillStep:
						s.creatureEffectSkillStep(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectEnvironmentalDamage:
						s.creatureEffectEnvironmentalDamage(ctx, motion, inlineSpell, spellID, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectCreateItem, spellEffectCreateItem2:
						s.creatureEffectCreateItem(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectLearnSpell:
						s.creatureEffectLearnSpell(ctx, motion, spellID, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectPlaySound, spellEffectPlayMusic:
						s.creatureEffectPlaySoundMusic(motion, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectSendTaxi, spellEffectDiscoverTaxi:
						s.creatureEffectTaxi(ctx, motion, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectLearnPetSpell:
						s.creatureEffectLearnPetSpell(ctx, motion, spellID, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectDismissPet:
						s.creatureEffectDismissPet(ctx, motion, spellID, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectInebriate:
						s.creatureEffectInebriate(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectAllowRenamePet:
						s.creatureEffectAllowRenamePet(ctx, motion, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectTalentSpecSelect:
						s.creatureEffectTalentSpecSelect(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectDurabilityDamage, spellEffectDurabilityDamagePct:
						s.creatureEffectDurabilityDamage(ctx, motion, inlineSpell, spellID, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectBind:
						s.creatureEffectBind(ctx, motion, inlineSpell.Effects[i], (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectEnchantHeldItem:
						s.creatureEffectEnchantHeldItem(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectUnlearnSpecialization:
						s.creatureEffectUnlearnSpecialization(ctx, motion, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectCreateRandomItem:
						s.creatureEffectCreateRandomItem(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectUntrainTalents:
						s.creatureEffectUntrainTalents(ctx, motion, bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectTalentSpecCount:
						s.creatureEffectTalentSpecCount(ctx, motion, inlineSpell, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					case spellEffectForceDeselect:
						s.creatureEffectForceDeselect(ctx, motion)
					case spellEffectScriptEffect:
						s.creatureEffectScriptEffect(ctx, motion, spellID, inlineSpell.Effects[i], bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart), reflected, evadedSet, immuneSet, missSet)
					}
				}
				// Spell::EffectActivateObject (SpellEffects.cpp:3938) + EffectGameObjectDamage (:5424) + EffectGameObjectRepair (:5439) + EffectGameObjectSetDestructionState (:5450) on the inline path, same dispatch-ahead-of-damage position: the GO arms over the GO GUIDs in hitTargets (the nearby-entry GO pick joins hitTargets ahead of dispatch; a wire GO GUID rides the same filter), mirroring the twin's GO block. Unit GUIDs in hitTargets take no leg in the twins.
				for i := range inlineSpell.Effects {
					switch inlineSpell.Effects[i].Effect {
					case spellEffectActivateObject:
						s.creatureEffectActivateObjectMasked(ctx, motion, spellTarget, inlineSpell.Effects[i], i, hitTargets, goEffectMasks)
					case spellEffectGameObjectDamage:
						s.creatureEffectGameObjectDamageMasked(ctx, motion, inlineSpell, spellID, spellTarget, inlineSpell.Effects[i], i, hitTargets, goEffectMasks)
					case spellEffectGameObjectRepair:
						s.creatureEffectGameObjectRepairMasked(ctx, motion, inlineSpell, spellID, spellTarget, inlineSpell.Effects[i], i, hitTargets, goEffectMasks)
					case spellEffectGameObjectSetDestructionState:
						s.creatureEffectGameObjectSetDestructionStateMasked(ctx, motion, spellTarget, inlineSpell.Effects[i], i, hitTargets, goEffectMasks)
					}
				}
				// Spell::EffectSummonType (SpellEffects.cpp:2194) + EffectSummonObject (:4215) + EffectSummonObjectWild (:3552) + EffectTransmitted (:4927) + EffectTriggerRitualOfSummoning (:1106) on the inline path, same dispatch-ahead-of-damage position: the twin runs these once per cast, not per hit target, so they join here rather than the per-effect loop above (the summon-type helper itself keeps only the 28 effect; the GO packet and damage legs below are untouched). Previously a victim-targeted AI spell carrying any of these effects summoned or transmitted nothing server-side (non-victim casts ride castCreatureSpellInternal, which already runs them).
				s.creatureEffectSummonType(ctx, motion, inlineSpell, inlineSummonSnapshots)
				s.creatureEffectSummonPet(ctx, motion, inlineSpell, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, spellTarget.Destination.X, spellTarget.Destination.Y, spellTarget.Destination.Z)
				for i := range inlineSpell.Effects {
					switch inlineSpell.Effects[i].Effect {
					case spellEffectSummonObjectSlot1, spellEffectSummonObjectSlot2, spellEffectSummonObjectSlot3, spellEffectSummonObjectSlot4:
						s.creatureEffectSummonObject(ctx, motion, inlineSpell, inlineSpell.Effects[i], i, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, inlineSummonSnapshots)
					case spellEffectSummonObjectWild:
						s.creatureEffectSummonObjectWild(ctx, motion, inlineSpell, inlineSpell.Effects[i], i, (spellTarget.Flags&protocol.SpellTargetFlagDestLocation) != 0, inlineSummonSnapshots)
					case spellEffectTransmitted:
						s.creatureEffectTransmitted(ctx, motion, creatureEffectDestTarget(spellTarget, motion, i, inlineSummonSnapshots), inlineSpell, inlineSpell.Effects[i])
					case spellEffectTriggerRitualOfSummoning:
						s.creatureEffectTriggerRitualOfSummoning(ctx, motion, spellID, inlineSpell.Effects[i])
					}
				}
				// Spell::EffectCreateTamedPet (SpellEffects.cpp:5362) on the
				// inline path, same dispatch-ahead-of-damage position: the
				// HIT_TARGET arm, once per hit target — the per-hit-target
				// shape, not the once-per-cast summon block above (the
				// summon-type helper keeps only the 28 effect). Delegation
				// goes to the TARGET's session, not the caster's owner
				// session: handleCreateTamedPet gates on target == session
				// player (same shape as the pet path and the twin).
				// Reflected targets take no leg: C++ retargets a reflected
				// tame onto the caster, which fails the player gate since
				// the inline caster is a creature, and the inline per-hit
				// legs skip reflected victims the same way.
				for i := range inlineSpell.Effects {
					if inlineSpell.Effects[i].Effect != spellEffectCreateTamedPet {
						continue
					}
					for _, guid := range bossConeEffectTargetsFiltered(i, inlineSpell.Effects[i], hitTargets, inlineConePart) {
						if guid == 0 || evadedSet[guid] || immuneSet[guid] || reflectedSet[guid] || missSet[guid] != protocol.SpellMissNone {
							continue
						}
						if ts := s.findSessionByGUID(guid); ts != nil {
							ts.handleCreateTamedPet(ctx, spellID, guid, inlineSpell.Effects[i])
						}
					}
				}
			}
			dmgConeSet := bossConeKindSet(inlineSpell, bossConeDamageEffect, inlineConePart)
			dmgWireInCone := true
			if dmgConeSet != nil {
				_, dmgWireInCone = dmgConeSet[target.GUID]
			}
			if dmgWireInCone && !nearbyReplacesWireVictim && !reflectedSet[target.GUID] && !immuneSet[target.GUID] && missSet[target.GUID] == protocol.SpellMissNone && !instaKilled[target.GUID] {
				// Spell-inline wire-victim routing (funnel S4): a creature
				// wire victim (the S2 synthesized view: nil session, live
				// motion) takes the creature-victim twin, not the player
				// twin — the player twin's application block is gated on a
				// non-nil session, so a caster-vs-creature inline spell
				// previously sent only the GO packet and dealt no damage.
				// The nil session rides as the twin's vehicle (its share
				// leg is nil-guarded, like the area-creature call below).
				if target.Sess == nil && s.findCreatureMotion(motion.Map, motion.InstanceID, target.GUID) != nil {
					s.applyInlineCreatureSpellHitCreature(ctx, motion, target.GUID, spellID, damage, leechDamage, schoolMask, target.Sess)
				} else {
					s.applyInlineCreatureSpellHit(ctx, motion, target, spellID, damage, leechDamage, schoolMask, now)
				}
			}
			for _, areaHit := range areaHits {
				if areaHit == nil || reflectedSet[areaHit.GUID] || immuneSet[areaHit.GUID] || missSet[areaHit.GUID] != protocol.SpellMissNone || instaKilled[areaHit.GUID] {
					continue
				}
				if dmgConeSet != nil {
					if _, ok := dmgConeSet[areaHit.GUID]; !ok {
						continue
					}
				}
				s.applyInlineCreatureSpellHit(ctx, motion, areaHit, spellID, damage, leechDamage, schoolMask, now)
			}
			// Area-selected creatures take their own damage leg (the new
			// creature-victim twin in creature_area_targets.go); reflected,
			// evaded and instakilled creatures skip it like players.
			for _, areaCreatureGUID := range areaCreatureHits {
				if areaCreatureGUID == 0 || reflectedSet[areaCreatureGUID] || evadedSet[areaCreatureGUID] || immuneSet[areaCreatureGUID] || missSet[areaCreatureGUID] != protocol.SpellMissNone || instaKilled[areaCreatureGUID] {
					continue
				}
				if dmgConeSet != nil {
					if _, ok := dmgConeSet[areaCreatureGUID]; !ok {
						continue
					}
				}
				s.applyInlineCreatureSpellHitCreature(ctx, motion, areaCreatureGUID, spellID, damage, leechDamage, schoolMask, target.Sess)
			}
			// Reflect return trips (Spell.cpp:2350, 7740-7743): with
			// ReflectResult == NONE the reflected spell's effects land on the
			// caster motion. A non-NONE status already nulled the trip in the
			// verdict — the GO packet reported REFLECT with the status and
			// nothing lands. A missile spell's trip lands 1.5x TimeDelay
			// after the outbound missile (Spell.cpp:2184) inside the
			// wrappers; instant trips land synchronously (TimeDelay 0).
			for _, trip := range reflectTrips {
				if trip.status != protocol.SpellMissNone {
					continue
				}
				s.applyInlineReflectReturnTrip(ctx, motion, trip.victim, inlineSpell, damage, leechDamage, schoolMask)
			}
			// Creature reflect trips land on the motion through the same
			// core (applyInlineCreatureReflectReturnTrip): a non-NONE
			// status already nulled the trip in the verdict, like the
			// player trips above. The wire victim's session serves as
			// the share leg's vehicle, like the creature-victim twin.
			for _, trip := range creatureReflectTrips {
				if trip.status != protocol.SpellMissNone {
					continue
				}
				s.applyInlineCreatureReflectReturnTrip(ctx, motion, trip.guid, inlineSpell, damage, leechDamage, schoolMask, target.Sess)
			}
			// Spell::_cast spell_linked tail (Spell.cpp:3503-3512) +
			// "Handle procs on cast" tail (:3525-3545), the inline-path
			// twin of the castCreatureSpellInternal tail: type-0 rows fire
			// once per cast on the spell's explicit unit target
			// (spellTarget.UnitGUID, the wire victim — the nearby pick
			// never rewrites the packet target), after every hit leg; a
			// missile spell's reflect return trip lands later at 1.5x
			// TimeDelay, so the tail precedes it like C++ _cast vs
			// handle_delayed. The modOwner arm between them is
			// vacuous on this path like the twin's. The cast is a
			// non-triggered UnitAI::DoCast, so the proc leg runs
			// untriggered. Gated on inlineSpellKnown like the twin.
			if inlineSpellKnown {
				s.fireCreatureSpellLinkedTriggers(ctx, motion, spellID, spellTarget.UnitGUID)
				s.fireCreatureCastPhaseAuraProcs(ctx, motion, spellID, false)
			}
			motion.LastSpell = now
			// UnitAI::DoSpellAttackIfReady (UnitAI.cpp:88-100): an instant
			// ArcherAI/TurretAI cast resets the base attack timer, so the
			// next swing waits a full interval from the cast — the
			// CombatAI/CasterAI arms fire through DoCast, which resets
			// nothing. A firing pending cast skips this stamp: its
			// window already ran from t0 (deferral arm above).
			if !firingPendingInline && (motion.AIName == "ArcherAI" || motion.AIName == "TurretAI") {
				motion.LastAttack = now
			}
			// Unit::CastSpell: a non-triggered cast holds UNIT_STATE_CASTING
			// for its DBC cast time; the tick's early-out above bridges
			// CombatAI.cpp:97 / CasterAI.cpp:159. A firing pending cast skips
			// this stamp: its window already ran from t0.
			if castMs := s.creatureAISpellCastTimeMs(motion, dueSpell); castMs > 0 && !firingPendingInline {
				motion.CastingUntil = now.Add(time.Duration(castMs) * time.Millisecond)
				motion.CastingMoveAllowed = spellIsMoveAllowedChannel(dueSpell)
				if isChanneledSpell(dueSpell) {
					motion.ChannelStartAt = now.Add(time.Duration(castMs) * time.Millisecond)
				}
			}
			// Spell::handle_immediate channel arms (Spell.cpp:3569-3596),
			// the inline-path twin of the castCreatureSpellInternal arm in
			// boss_ai.go: a channeled cast holds UNIT_STATE_CASTING for the
			// channel duration on top of the cast time, and
			// CombatAI::UpdateAI's early-out (CombatAI.cpp:97) skips both the
			// spell event and the melee swing for the whole channel. Most
			// channeled creature spells are instant-cast, so the cast-time
			// stamp above is empty for them — without this extension the
			// motion would swing or fire the next spell event mid-channel.
			// The re-arm below keeps ticking during the channel exactly as
			// C++'s EventMap does past the early-out return.
			if castMs := s.creatureAISpellCastTimeMs(motion, dueSpell); isChanneledSpell(dueSpell) && s != nil && s.Data != nil {
				if dur, ok, derr := s.Data.SpellDuration(dueSpell.DurationIndex, 1); derr == nil && ok && dur > 0 {
					channelMs := castMs + uint32(dur)
					if firingPendingInline {
						channelMs = uint32(dur)
					}
					if channelUntil := now.Add(time.Duration(channelMs) * time.Millisecond); channelUntil.After(motion.CastingUntil) {
						motion.CastingUntil = channelUntil
					}
					// The channel is the same spell the cast-time stamp
					// above already classified, but an instant-cast channel
					// takes no cast-time stamp — without this the bool
					// would go stale from the previous cast.
					motion.CastingMoveAllowed = spellIsMoveAllowedChannel(dueSpell)
					if firingPendingInline {
						motion.ChannelStartAt = now
					} else {
						motion.ChannelStartAt = now.Add(time.Duration(castMs) * time.Millisecond)
					}
				}
			}
			// Spell::finish IsAutoActionResetSpell leg (Spell.cpp:3937-3956):
			// a finished non-triggered cast resets the swing timers —
			// resetCreatureAttackTimersOnSpellFinish carries the predicate.
			// Channeled casts skip it here: C++ runs finish at natural
			// channel end, and Go has no creature channel-end event.
			if !isChanneledSpell(dueSpell) {
				s.resetCreatureAttackTimersOnSpellFinish(motion, dueSpell, s.creatureAISpellCastTimeMs(motion, dueSpell), false, now)
			}
			s.rearmAISpell(motion, dueSpell, spellID, now)
			// CombatAI::UpdateAI (CombatAI.cpp:90-106): a fired spell event
			// and the melee swing are mutually exclusive per tick — the
			// event arm runs instead of DoMeleeAttackIfReady, so a spell
			// tick never also swings, at any range.
			return
		}

		// ChaseMovementGenerator::Update (ChaseMovementGenerator.cpp:124-139):
		// the range-check arm runs on its 100ms timer ahead of the
		// pursuit/swing split — it stops a chase spline early once the
		// interpolated position is in range and informs a standing
		// script-chase holder on first entering range. A fired spell
		// above returns first, so a spell tick skips it like the rest
		// of the pursuit.
		s.chaseRangeCheck(ctx, motion, target, victimMotion, cReach, victimReach, contactDist, now)

		// In melee range (3D, Unit::IsWithinMeleeRangeAt): attack player.
		// A 2D check here let mobs on a different height swing before true
		// contact; C++ measures dz too.
		if dist3D > contactDist {
			// Pursue player: move towards target at run speed.
			// TurretAI never pursues (CombatAI.cpp:253-258: AttackStart ->
			// me->Attack(who, false), meleePossible=false); it stands and
			// casts spell[0] when the victim sits in the range band, so an
			// out-of-band victim just ends the tick here.
			// ArcherAI::AttackStart (CombatAI.cpp:199-215): a victim outside
			// _minimumRange is chased to m_CombatDistance, not to melee
			// contact — ChaseRange MaxRange = range + CONTACT_DISTANCE
			// (MovementDefines.cpp:25) plus both combat reaches. A victim
			// already inside that stop distance stands (no spline launch);
			// a victim inside _minimumRange falls through to the melee
			// shorten below, mirroring the AttackStart within-minimum
			// branch. C++ sets the chase once at AttackStart and the
			// generator holds it; the Go tick has no persistent generator,
			// so the branch is re-evaluated per tick — a victim that closes
			// inside the band mid-fight is melee-chased here, where C++
			// would hold its ranged chase and sit in the dead zone.
			archerChaseStop := float32(0)
			if motion.AIName == "ArcherAI" {
				if archMin, archMax, archOK := s.archerSpellBand(motion); archOK && !(dist3D < archMin+cReach+victimReach) {
					archerChaseStop = archMax + 0.5 + cReach + victimReach
					if dist3D <= archerChaseStop {
						faceAngle := float32(math.Atan2(float64(target.Y-motion.Y), float64(target.X-motion.X)))
						if faceAngle < 0 {
							faceAngle += 2 * math.Pi
						}
						motion.Orientation = faceAngle
						return
					}
				}
			}
			// CasterAI::AttackStart (CombatAI.h:60) is AttackStartCaster
			// (UnitAI.cpp:55): MoveChase(victim, _attackDistance), where
			// CasterAI::InitializeAI (CombatAI.cpp:121-130) sets
			// _attackDistance to the smallest AICOND_COMBAT spell's
			// AISpellInfo maxRange — GetMaxRange(false) * 3/4
			// (UnitAI.cpp:231) — starting from 30, and collapses an
			// untouched 30 to MELEE_RANGE (1.0). ChaseRange(range)
			// (MovementDefines.cpp:25) stops at range + CONTACT_DISTANCE
			// plus both combat reaches, the same stop formula as the
			// ArcherAI arm above; a caster inside it stands and casts
			// via the event arm above instead of melee-chasing the
			// victim, and CasterAI::UpdateAI never swings (the swing
			// gate below suppresses it). Per-tick re-evaluation, same
			// caveat as the archer arm: C++ holds the chase from
			// AttackStart, Go re-decides each tick.
			casterChaseStop := float32(0)
			if motion.AIName == "CasterAI" {
				if attackDist, ok := s.casterAttackDistance(motion); ok {
					casterChaseStop = attackDist + 0.5 + cReach + victimReach
					if dist3D <= casterChaseStop {
						faceAngle := float32(math.Atan2(float64(target.Y-motion.Y), float64(target.X-motion.X)))
						if faceAngle < 0 {
							faceAngle += 2 * math.Pi
						}
						motion.Orientation = faceAngle
						return
					}
				}
			}
			// ArcherAI::AttackStart (CombatAI.cpp:199-215): a flying victim
			// ends the generator chain in MoveIdle — the chase branches
			// above never launch for one, and the flying check after them
			// overrides any chase with idle. The combat tick has no
			// persistent generator, so the per-tick twin stands here:
			// face the victim, launch no spline. The spell arm above
			// already ran, so a flying victim in spell range is still
			// cast at, exactly as C++ UpdateAI casts while idle; the
			// melee arm below only fires for a low flyer inside melee
			// range, where C++ DoMeleeAttackIfReady likewise swings.
			// The victim is a player in this tick, so the flying signal
			// is the session's last movement packet — the player:IsFlying
			// twin (Unit.h:1644, FLYING | DISABLE_GRAVITY). A player with
			// no packet yet reads not flying, matching C++'s zero-flag
			// default; creature victims never reach this tick.
			if motion.AIName == "ArcherAI" && s.archerVictimFlying(target) {
				faceAngle := float32(math.Atan2(float64(target.Y-motion.Y), float64(target.X-motion.X)))
				if faceAngle < 0 {
					faceAngle += 2 * math.Pi
				}
				motion.Orientation = faceAngle
				motion.Moving = false
				return
			}
			// VehicleAI::AttackStart is an empty override (CombatAI.h:104),
			// so a vehicle never pursues: it stands like a turret.
			if motion.AIName != "TurretAI" && !s.isVehicleAI(motion) {
				// ChaseMovementGenerator::Update (ChaseMovementGenerator.cpp:98-106):
				// UNIT_STATE_NOT_MOVE (root | stun | died | distracted, Unit.h:256)
				// pauses the chase. Died rides the tick's Health gate and
				// distracted rides DistractedUntil above; fear replaces
				// the chase with the fleeing generator, which has no Go
				// model (documented no-bridge), so it is not paused
				// here — confuse is paused below, where the confused
				// generator's hop replaces the chase re-path. The melee
				// swing below still fires while stunned or rooted
				// (DoMeleeAttackIfReady gates UNIT_STATE_CASTING
				// only, UnitAI.cpp:61-63), so only the pursuit pauses.
				// ChaseMovementGenerator::Update (ChaseMovementGenerator.cpp:98-106):
				// the pause branch's third disjunct is HasLostTarget
				// (owner victim != target, :28-31): a MoveChase slot armed
				// on a non-victim pauses the chase — StopMoving, reset the
				// last target position, clear the cannot-reach flag — and
				// the plain victim pursuit never runs, since the script
				// chase replaced it in the ACTIVE slot (MotionMaster.cpp
				// :594-602 Add). The combat tick's target IS the victim,
				// so the disjunct only bites on a script chase to another
				// unit; out of combat the tick never runs, so a slot
				// armed there already moves nothing.
				lostTarget := motion.ScriptChaseTargetGUID != 0 && motion.ScriptChaseTargetGUID != motion.TargetGUID
				if !motion.ScriptRooted && !motion.ScriptStunned && !motion.NoCombatMovement && !s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion)) && !creatureMovementPreventedByCasting(motion, now) && !lostTarget {
					// ConfusedMovementGenerator::DoUpdate
					// (ConfusedMovementGenerator.cpp): the confused
					// generator runs at MOTION_PRIORITY_HIGHEST, so a
					// confused creature wanders instead of chasing —
					// the hop re-arms on its 800-1500ms pause
					// (WaitUntil, stamped by
					// launchCreatureConfusedSpline) instead of
					// re-pathing to the victim. Spells and the
					// in-range swing already ran above, matching
					// C++'s AI update under the generator.
					if motion.Confused {
						if !now.Before(motion.WaitUntil) {
							s.launchCreatureConfusedSpline(motion, now)
						}
						return
					}
					// ChaseMovementGenerator re-paths whenever the target moves
					// (_lastTargetPosition, ChaseMovementGenerator.cpp:157-159):
					// relaunch the spline when the victim left the launch
					// point so a kiting victim can't outrun a stale spline.
					// ChaseMovementGenerator.cpp:30-39 (IsMutualChase) +
					// :153-156: a mutual-chase flip forces the same
					// re-path evaluation even when the victim has not
					// moved — the victim's own current generator is a
					// chase targeting the owner. The Go proxy is a
					// victim creature holding a script chase slot on
					// the owner, or in combat against it; a player
					// victim never runs a chase generator
					// (victimMotion nil), so it never counts as mutual.
					// The flip is stored at evaluation, as C++ stores
					// _mutualChase when the check runs (:155-156),
					// whether or not the launch below succeeds.
					mutualChase := victimMotion != nil && (victimMotion.ScriptChaseTargetGUID == motion.GUID || (victimMotion.InCombat && victimMotion.TargetGUID == motion.GUID))
					// Position::operator== (Position.cpp:28-34) compares the
					// target's full position including orientation, so a
					// victim turning in place forces the re-path evaluation
					// (ChaseMovementGenerator.cpp:154); the orientation is
					// resolved the same way chaseRangeCheck does above
					// (player session orientation, else the victim motion's).
					targetOrient := float32(0)
					if target.Sess != nil && target.Sess.player != nil {
						targetOrient = target.Sess.player.Orientation
					} else if victimMotion != nil {
						targetOrient = victimMotion.Orientation
					}
					targetMoved := !motion.ChaseTargetKnown || motion.ChaseTX != target.X || motion.ChaseTY != target.Y || motion.ChaseTZ != target.Z || motion.ChaseTO != targetOrient || mutualChase != motion.ChaseMutual
					motion.ChaseMutual = mutualChase
					// Unit::PauseMovement (Unit.cpp:10514) on the ACTIVE slot:
					// the chase generator is paused, so no re-path launches
					// while the hold runs. The swing below still fires —
					// DoMeleeAttackIfReady gates CASTING only
					// (UnitAI.cpp:61-63) — so a paused pursuer still swings
					// in range, exactly as in C++.
					chasePaused := motion.MovementPausedSlot == 1 && (motion.MovementPaused || now.Before(motion.MovementPausedUntil))
					// ChaseMovementGenerator.cpp:157-169: the victim must
					// be in an accessible place (Unit::isInAccessiblePlaceFor,
					// Unit.cpp:3268) before the chase re-paths. The check
					// runs when the creature is chase-moving or not yet in
					// position (HasUnitState(CHASE_MOVE) || !PositionOkay,
					// :157-160) — a creature holding a scripted chase
					// range never trips it — and a failure stops the
					// spline and sets the cannot-reach flag (:162-169).
					// chaseMoving is an in-flight spline; in-position
					// for a script chase is inside the scripted stop
					// distance; the plain chase is out of position
					// whenever this section runs (dist3D > contactDist).
					scriptChaseActive := motion.ScriptChaseTargetGUID != 0 && motion.ScriptChaseTargetGUID == motion.TargetGUID
					inChaseRange := scriptChaseActive && dist <= motion.ScriptChaseDist+cReach+victimReach
					if !chasePaused && (motion.Moving && now.Before(motion.MoveEnds) || !inChaseRange) && !s.creatureSightAccessiblePlaceOK(motion, target.X, target.Y, target.Z) {
						setCreatureCannotReachTarget(motion, true, now)
						if motion.Moving {
							s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.PhaseMask, motion.TransportGUID)
							motion.Moving = false
							motion.MoveEnds = time.Time{}
						}
					} else if (!motion.Moving || now.After(motion.MoveEnds) || targetMoved) && !chasePaused {
						// ChaseMovementGenerator paths to the victim's center
						// then shortens to maxTarget = CONTACT_DISTANCE +
						// hitboxSum (CONTACT_DISTANCE 0.5, ObjectDefines.h:23;
						// ShortenPathUntilDist, ChaseMovementGenerator.cpp:211):
						// the creature stops at melee-ring contact, not on the
						// victim's center.
						shorten := float32(0.5) + cReach + victimReach
						if archerChaseStop > 0 {
							shorten = archerChaseStop
						}
						if casterChaseStop > 0 {
							shorten = casterChaseStop
						}
						// A script MoveChase slot on the current victim overrides
						// the stops above (ChaseMovementGenerator::Update,
						// ChaseMovementGenerator.cpp:117-120, 180-189):
						// ChaseRange(dist) stops at dist + hitboxSum (MaxTolerance
						// + hitboxSum), and a fixed ChaseAngle repaths to the
						// near point on the target's absolute angle (target
						// orientation + relative angle) instead of the current
						// bearing. A slot on any other unit stays paused
						// (HasLostTarget) and never reaches this leg.
						scriptChase := motion.ScriptChaseTargetGUID != 0 && motion.ScriptChaseTargetGUID == motion.TargetGUID
						if scriptChase {
							shorten = motion.ScriptChaseDist + cReach + victimReach
						}
						// ChaseMovementGenerator.cpp:153-158: the re-path
						// evaluation only launches when the creature is
						// chase-moving or not yet in position
						// (HasUnitState(CHASE_MOVE) ||
						// !PositionOkay(minRange, maxRange, angle)) — a
						// standing creature inside its chase range holds
						// position instead of re-pathing whenever the
						// victim moves. The plain chase never trips it
						// here (maxRange is the melee range and this
						// branch only runs outside it); the script chase
						// does, so a MoveChase(victim, dist) holder
						// stands at range instead of closing onto the
						// victim's center on the first tick after engage.
						if !motion.Moving || now.After(motion.MoveEnds) {
							gateMinRange, _, gateMaxRange, _ := chaseRangeBounds(scriptChase, motion.ScriptChaseDist, cReach+victimReach, contactDist)
							var gateAngle *float32
							gateOrient := float32(0)
							if target.Sess != nil && target.Sess.player != nil {
								gateOrient = target.Sess.player.Orientation
							} else if victimMotion != nil {
								gateOrient = victimMotion.Orientation
							}
							if scriptChase && !mutualChase {
								gateAngle = &motion.ScriptChaseAngle
							}
							if s.chasePositionOkay(motion, motion.X, motion.Y, motion.Z, target, gateOrient, &gateMinRange, &gateMaxRange, gateAngle) {
								return
							}
						}
						destX, destY := target.X, target.Y
						// ChaseMovementGenerator.cpp:180-189: moveToward =
						// !IsInDist(maxRange); moveToward && !angle paths
						// to the center and shortens to maxTarget, else
						// the near point at (moveToward ? maxTarget :
						// minTarget) - hitboxSum on the scripted angle
						// (or the current bearing). GetNearPoint2D adds
						// hitboxSum back (Object.cpp:3243-3265), so the
						// too-close / wrong-angle ring is minTarget from
						// the target center.
						_, minTarget, _, _ := chaseRangeBounds(scriptChase, motion.ScriptChaseDist, cReach+victimReach, contactDist)
						nearPoint := false
						nearRadius, nearAngle := float32(0), float32(0)
						if dist > shorten {
							// ChaseMovementGenerator.cpp:120: on a mutual
							// chase the fixed angle is suppressed (angle
							// = nullopt) — the pair closes on the
							// victim's center like the no-angle arm
							// below instead of holding the scripted
							// near point. The scripted range (shorten)
							// still applies; only the angle drops.
							if scriptChase && !mutualChase {
								tOrient := float32(0)
								if target.Sess != nil && target.Sess.player != nil {
									tOrient = target.Sess.player.Orientation
								} else if victimMotion != nil {
									tOrient = victimMotion.Orientation
								}
								absAngle := normalizeScriptAngle(tOrient + motion.ScriptChaseAngle)
								nearRadius, nearAngle = shorten, absAngle
								destX = target.X + shorten*float32(math.Cos(float64(absAngle)))
								destY = target.Y + shorten*float32(math.Sin(float64(absAngle)))
							} else {
								nearRadius, nearAngle = shorten, float32(math.Atan2(float64(motion.Y-target.Y), float64(motion.X-target.X)))
								destX = target.X + (motion.X-target.X)/dist*shorten
								destY = target.Y + (motion.Y-target.Y)/dist*shorten
							}
						} else {
							// Too close or wrong angle inside the stop
							// ring: back out to the minTarget ring on
							// the scripted angle (suppressed on mutual
							// chase, :120) or the current bearing.
							nearPoint = true
							ringAngle := float32(math.Atan2(float64(motion.Y-target.Y), float64(motion.X-target.X)))
							if scriptChase && !mutualChase {
								tOrient := float32(0)
								if target.Sess != nil && target.Sess.player != nil {
									tOrient = target.Sess.player.Orientation
								} else if victimMotion != nil {
									tOrient = victimMotion.Orientation
								}
								ringAngle = normalizeScriptAngle(tOrient + motion.ScriptChaseAngle)
							}
							destX = target.X + minTarget*float32(math.Cos(float64(ringAngle)))
							destY = target.Y + minTarget*float32(math.Sin(float64(ringAngle)))
							nearRadius, nearAngle = minTarget, ringAngle
						}
						// ChaseMovementGenerator.cpp:189: the near-point
						// arm is target->GetNearPoint, so the ring point
						// takes the LoS sweep (Object.cpp:3272-3309) when
						// it is the destination; the moveToward center
						// path above never does. A mutual chase suppresses
						// the fixed angle (:120), so a scripted chase on a
						// mutual target takes the center path too — the
						// scriptChase arm is gated on !mutualChase.
						// GetNearPoint2D shrinks the summed reaches by
						// the hover-offset delta (Object.cpp:3254-3263),
						// so the ring radius drops by the shrink.
						if (scriptChase && !mutualChase) || nearPoint {
							targetHover := motionHoverOffset(victimMotion)
							if target.Sess != nil {
								targetHover = playerHoverOffset(target.Sess.player)
							}
							nearRadius -= (cReach + victimReach) - nearPointEffectiveReach(cReach+victimReach, targetHover-motionHoverOffset(motion))
							destX, destY = s.sweepNearPointLOS(motion.Map, target.X, target.Y, target.Z, nearRadius, nearAngle)
						}
						// init.SetFacing(target) (ChaseMovementGenerator.cpp:217):
						// face the victim for the whole spline.
						faceAngle := float32(math.Atan2(float64(target.Y-motion.Y), float64(target.X-motion.X)))
						if faceAngle < 0 {
							faceAngle += 2 * math.Pi
						}
						motion.Orientation = faceAngle
						// MoveSplineInit::Launch -> MoveSplineInitArgs::Validate (MoveSpline.cpp:210):
						// velocity below 0.001 fails validation — no spline is launched and no
						// SMSG_MONSTER_MOVE is sent. A fully slowed chaser stands still; the
						// melee swing below still fires.
						// The 2D dist can sit inside the archer stop distance
						// while the 3D band check above passed (large dz): never
						// launch onto the victim's center in that case.
						if speed := creatureSplineVelocityExplicit(motion, chaseWalk(motion)); speed >= 0.001 && (archerChaseStop == 0 || dist > archerChaseStop) && (casterChaseStop == 0 || dist > casterChaseStop) {
							// ChaseMovementGenerator::Update (ChaseMovementGenerator.cpp:
							// 157-207): path to the victim's center and shorten to the
							// melee ring (ShortenPathUntilDist, :211), or to the near
							// point on the target's absolute angle when a fixed
							// ChaseAngle is set (:180-189); then MoveSplineInit
							// MovebyPath launches the poly path. PositionOkay's LOS
							// term (:45-60) only decides whether to re-path — the
							// pathfinder itself routes around walls — so the launch
							// is no longer LOS-gated on the victim's center: with
							// no navmesh CalculatePath takes the C++-exact
							// shortcut leg (PathGenerator.cpp:84-90), and with
							// one it routes around the obstacle instead of
							// standing still behind it. The hover Z leg
							// (:193-194) rides inside CalculatePath: NormalizePath
							// applies UpdateAllowedPositionZ to every point.
							path := NewPathGenerator(s, newCreaturePathSource(s, motion))
							pathDestX, pathDestY := target.X, target.Y
							if scriptChase || nearPoint {
								pathDestX, pathDestY = destX, destY
							}
							ok := path.CalculatePath(pathDestX, pathDestY, target.Z, motion.CanFly || motion.Flying)
							points := path.PathPoints()
							if !ok || path.PathType()&pathfindNopath != 0 || len(points) == 0 {
								// ChaseMovementGenerator.cpp:196-200: StopMoving +
								// SetCannotReachTarget(true); the 5s no-path
								// evade timer (Creature.cpp:924-930) runs
								// from the set. Cancel the in-flight spline
								// and retry next tick (this leg re-runs
								// while !Moving, and ChaseTX/TY/TZ are left
								// stale (Known stays set) so the target-moved
								// arm re-fires).
								setCreatureCannotReachTarget(motion, true, now)
								if motion.Moving {
									s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.PhaseMask, motion.TransportGUID)
									motion.Moving = false
									motion.MoveEnds = time.Time{}
								}
							} else {
								// ChaseMovementGenerator.cpp:189: the near-point
								// arm sets shortenPath=false — the ring point
								// is already the destination, never shortened.
								if !scriptChase && !nearPoint {
									path.ShortenPathUntilDist(pathVec{target.X, target.Y, target.Z}, shorten)
									points = path.PathPoints()
								}
								// ChaseMovementGenerator.cpp:209-210: a
								// successful path clears the cannot-reach
								// flag. The launch rides
								// launchCreaturePolySpline, so the client
								// receives the whole poly path as one
								// multi-point SMSG_MONSTER_MOVE
								// (MoveSplineInit::Launch,
								// MoveSplineInit.cpp:106-124, over the
								// whole poly path; duration on the total
								// path length).
								// ChaseMovementGenerator.cpp:208-216: the launch
								// walks when the movement template says
								// AlwaysWalk, or CanWalk with the owner's walk
								// flag — chaseWalk is the twin, and the speed
								// above already rides it; the packet mode must
								// match or the client runs at walk speed.
								if s.launchCreaturePolySpline(motion, points, chaseWalk(motion), movementGeneratorChase, faceAngle, true, speed, now, 0) {
									setCreatureCannotReachTarget(motion, false, now)
									motion.ChaseTX, motion.ChaseTY, motion.ChaseTZ = target.X, target.Y, target.Z
									motion.ChaseTO = targetOrient
									motion.ChaseTargetKnown = true
									motion.ChaseArrived = false
									motion.ChaseInformed = false
								}
							}
						}
					}
				} else {
					// ChaseMovementGenerator.cpp:105-114: UNIT_STATE_NOT_MOVE
					// (root | stun | died | distracted), IsMovementPreventedByCasting
					// (Creature.cpp:3360-3376), or HasLostTarget (a script
					// chase slot armed on a non-victim, :28-31) pauses the
					// chase — StopMoving, reset the last target position,
					// clear the cannot-reach flag (:111). Died rides the
					// tick's Health gate and distracted rides DistractedUntil
					// above, so only root / stun / no-combat-movement /
					// not-move-aura / casting / lost-target reach this arm
					// in Go.
					setCreatureCannotReachTarget(motion, false, now)
					motion.ChaseTargetKnown = false
					if motion.Moving {
						s.broadcastMonsterMoveStopInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.PhaseMask, motion.TransportGUID)
						motion.Moving = false
						motion.MoveEnds = time.Time{}
					}
				}
			}
			return
		}
		// In melee range: attack player.
		// TurretAI::UpdateAI (CombatAI.cpp:259-265) has no melee arm — it
		// only casts spell[0] via DoSpellAttackIfReady inside the range
		// band (already gated above) — so a turret never swings.
		// CasterAI::UpdateAI (CombatAI.cpp:167-186) likewise never calls
		// DoMeleeAttackIfReady — a CasterAI creature casts only, and never
		// melee-swings, even in melee range. motion.NoMeleeAttack covers the
		// boss-class custom UpdateAIs (muru, twins, gothik, novos, sara,
		// voice-of-yogg, rimefang, julianne, krosh, flame-leviathan,
		// kalecgos-kj): Lua CreatureMethods::SetMeleeAttack declares the
		// C++ omission of the DoMeleeAttackIfReady arm, suppressing the
		// engine-driven swing with real effect. VehicleAI::UpdateAI never
		// calls DoMeleeAttackIfReady (CombatAI.cpp:278-293), so a vehicle
		// never swings either.
		if motion.AIName == "TurretAI" || motion.AIName == "CasterAI" || motion.NoMeleeAttack || motion.MeleeAttackSuppressed || s.isVehicleAI(motion) {
			return
		}
		// Chase-arrival swing gate (UnitAI::DoMeleeAttackIfReady,
		// UnitAI.cpp:61-82, gated on IsWithinMeleeRange at the
		// creature's true position): Go teleports the motion onto the
		// chase destination at spline launch, so on the next tick the
		// teleported position already reads in range while the spline
		// is still in flight — C++ interpolates along the spline and
		// IsWithinMeleeRange stays false until it finalizes (the
		// range-check / MovementInform arrival,
		// ChaseMovementGenerator.cpp:128-151). A swing launched
		// mid-spline would land up to a spline duration early and
		// stamp LastAttack early, shifting the whole cadence. Hold the
		// swing — without stamping anything, so the timer keeps
		// ticking toward ready exactly as Unit::Update decrements it
		// mid-chase — until the spline finalizes; then the first
		// in-range tick swings immediately, as C++ does on arrival.
		// A zero MoveEnds never gates (now.Before(zero) is false).
		if motion.Moving && now.Before(motion.MoveEnds) {
			return
		}
		motion.Moving = false
		// ChaseMovementGenerator.cpp:135,149: SetInFront(target) on arrival —
		// the range-check inform path and the spline-finalized path both snap
		// orientation to the target's current bearing. The swing arm below
		// faces only when a swing fires, so a victim that sidestepped during
		// the spline would otherwise stay stale until then. The
		// UNIT_STATE_CANNOT_TURN gate is creatureCannotTurn (Unit::SetInFront,
		// Unit.cpp:13663-13667, unitStateCannotTurn) — the Possessed +
		// DisableTurn test was its subset precedent.
		if target != nil {
			s.creatureSetInFront(motion, target.X, target.Y)
		}
		// ChaseMovementGenerator.cpp:142-147: a finalized chase spline
		// clears the cannot-reach flag, as does the in-range inform
		// (:128-151, PositionOkay on the range-check timer). Reaching
		// the swing gate means the creature is in range.
		setCreatureCannotReachTarget(motion, false, now)
		// ChaseMovementGenerator.cpp:127-151: the range-check arrival
		// (:135) and the spline-finalize arm (:149) both call
		// SetInFront(target) once, when INFORM_ENABLED clears — the
		// creature faces the target's current position on arrival
		// (Unit::SetInFront, Unit.cpp:13663-13667). The latch makes
		// the Go swing gate fire it once per arrival instead of every
		// in-range tick (C++ never re-faces a standing pursuer until
		// it re-paths); a standing in-range engage faces on the first
		// swing-gate tick. The CANNOT_TURN gate is creatureCannotTurn,
		// applied to the facing write above.
		if !motion.ChaseArrived {
			motion.ChaseArrived = true
			// The arrival facing is the ChaseMovementGenerator SetInFront
			// twin (Unit::SetInFront, Unit.cpp:13663-13667): the
			// CANNOT_TURN gate suppresses the turn only — the latch and
			// the MovementInform below still fire, as in C++ where
			// DoMovementInform runs regardless of the gate.
			if target != nil {
				s.creatureSetInFront(motion, target.X, target.Y)
			}
			// ChaseMovementGenerator.cpp:128-136: the range-check
			// arm informs once per chase (INFORM_ENABLED clears)
			// when the creature is in range on the check timer —
			// AI()->MovementInform(CHASE_MOTION_TYPE, target GUID
			// counter), Eluna CREATURE_EVENT_ON_MOVEMENT_INFORM (28).
			// The swing gate is Go's in-range arrival: a standing
			// in-range engage reaches it with no spline, and a
			// spline arrival reaches it on the first in-range tick
			// after the landing gate. The ChaseInformed latch is the
			// INFORM_ENABLED twin shared with the landing-gate
			// finalize arm: a finalize inform for the same spline
			// already consumed it, so this arm never double-fires.
			// The inform itself fires only inside maxTarget
			// (PositionOkay's max is CONTACT_DISTANCE + hitboxSum,
			// or the scripted chase distance + hitboxSum): the swing
			// gate's melee range over-fired for a standing creature
			// at 3.5-5yd, where C++ stands silent until the victim
			// closes inside maxTarget or a spline finalizes — the
			// landing gate still informs on finalize regardless of
			// distance, and the range-check arm above informs once
			// maxTarget is reached, so the inform is never lost,
			// only correctly delayed.
			_, _, _, swingMaxTarget := chaseRangeBounds(motion.ScriptChaseTargetGUID != 0 && motion.ScriptChaseTargetGUID == motion.TargetGUID, motion.ScriptChaseDist, cReach+victimReach, contactDist)
			if target != nil && !motion.ChaseInformed && dist3D <= swingMaxTarget {
				motion.ChaseInformed = true
				s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnMovementInform, uint32(movementGeneratorChase), uint32(target.GUID))
				s.smartMovementInform(ctx, motion, movementGeneratorChase, uint32(target.GUID))
			}
		}
		// Unit::ApplyAttackTimePercentMod (Unit.cpp:10847-10864): the
		// creature's swing interval is UNIT_FIELD_BASEATTACKTIME scaled by
		// the live attack-time auras (9/138/192/193/252) —
		// creatureAttackTimeFactor is the field twin. The lvl-fallback
		// damage roll below keeps the pristine base (C++ weapon damage has
		// no attack-time leg).
		attackTime := time.Duration(float64(motion.AttackTime)*s.creatureAttackTimeFactor(creatureAuraKeyForMotion(motion))) * time.Millisecond
		if attackTime <= 0 {
			attackTime = 2 * time.Second
		}
		// Aura 9 scales BASE_ATTACK only (SpellAuraEffects.cpp:3980):
		// the OFF_ATTACK interval folds every feeder except 9.
		offhandAttackTime := time.Duration(float64(motion.AttackTime)*s.creatureAttackTimeFactorArm(creatureAuraKeyForMotion(motion), true)) * time.Millisecond
		if offhandAttackTime <= 0 {
			offhandAttackTime = 2 * time.Second
		}
		// Unit::ApplyAttackTimePercentMod (Unit.cpp:10847-10864):
		// a haste change mid-swing preserves the remaining-time
		// fraction — rescale each arm's timer against its own
		// interval before the ready checks.
		motion.swingState.rescaleSwingTimers([]*time.Time{&motion.LastAttack}, time.Duration(motion.AttackTime)*time.Millisecond, attackTime, now)
		motion.offhandSwingState.rescaleSwingTimers([]*time.Time{&motion.LastOffhandAttack}, time.Duration(motion.AttackTime)*time.Millisecond, offhandAttackTime, now)
		if motion.LastAttack.IsZero() || now.Sub(motion.LastAttack) >= attackTime {
			s.executeCreatureMeleeSwing(ctx, motion, target, now, false, false)
		}
		// UnitAI::DoMeleeAttackIfReady (UnitAI.cpp:61-82): a creature with
		// an offhand weapon (CanDualWield, Creature.cpp:539/585 —
		// CREATURE_FLAG_EXTRA_USE_OFFHAND_ATTACK 0x800, CreatureData.h:48)
		// swings OFF_ATTACK on its own timer, same BaseAttackTime
		// (Creature.cpp:586-587 SetAttackTime(OFF_ATTACK, BaseAttackTime)).
		// Unit::Attack (Unit.cpp:5743-5744) delays the offhand by 50% of the
		// unhasted base attack time on engage; Go has no engage timestamp
		// on the motion,
		// so the delay counts from the first in-range tick instead — the
		// first offhand swing can land up to half an interval late after a
		// long chase; steady-state cadence is exact.
		if motion.canDualWield() {
			if motion.LastOffhandAttack.IsZero() {
				// Unit::Attack (Unit.cpp:5743-5744) delays the offhand
				// timer by 50% of the UNHASTED UNIT_FIELD_BASEATTACKTIME
				// (motion.AttackTime is that pristine field); seeding
				// from the hasted attackTime would shrink the delay
				// under haste.
				baseAttackTime := time.Duration(motion.AttackTime) * time.Millisecond
				if baseAttackTime <= 0 {
					baseAttackTime = 2 * time.Second
				}
				motion.LastOffhandAttack = now.Add(-(offhandAttackTime - baseAttackTime/2))
			}
			if now.Sub(motion.LastOffhandAttack) >= offhandAttackTime {
				s.executeCreatureMeleeSwing(ctx, motion, target, now, false, true)
			}
		}
		return
	}

	// 2. If creature is currently in Evade mode returning home:
	// maintain attack/spell immunity, ignore aggro, and finish return when reached
	if motion.Evading {
		// A deferred escort return (PointMovementGenerator::DoUpdate
		// re-launch) owns the evade until it lands: the home finalize
		// below must not snap the creature home on a stale MoveEnds
		// while the return is still pending.
		if motion.PendingScriptMove {
			return
		}
		if now.Before(motion.MoveEnds) {
			return
		}
		// Fear-end-during-evade resume (Unit::SetFeared(false) ->
		// MoveTargetedHome, Unit.cpp:11725-11733; MotionMaster::Pop
		// resumes the deactivated home generator,
		// MotionMaster.cpp:1082-1086): a flee leg — or a knockback —
		// that ended while evading leaves the creature away from home;
		// the home spline never launched (Go snaps to the destination
		// at launch, so an evading creature far from home can only be
		// a fear that ended mid-evade). Re-walk home from the feared
		// position instead of snapping: the snap below would teleport
		// home and fire JustReachedHome early. Mirrors the critter
		// expiry arm above and triggerCreatureEvade's tail; Evading
		// stays set until the re-launched home spline lands.
		if homeDist := float32(math.Hypot(float64(motion.HomeX-motion.X), float64(motion.HomeY-motion.Y))); homeDist > 0.5 {
			speed := creatureSplineVelocityExplicit(motion, false)
			if speed >= 0.001 && !s.scriptMoveBlockedByState(motion, now) {
				if s.tryLaunchCreatureHomePath(motion, speed, now) {
					motion.Evading = true
					motion.WaitUntil = motion.MoveEnds
					return
				}
				fromX, fromY, fromZ, duration := stampCreatureDirectSpline(motion, motion.HomeX, motion.HomeY, motion.HomeZ, speed, now)
				motion.Evading = true
				motion.ScriptMoveExplicitSpeed = speed
				s.broadcastMonsterMoveInInstance(motion.Map, motion.InstanceID, motion.GUID, fromX, fromY, fromZ, motion.HomeX, motion.HomeY, motion.HomeZ, duration, false, motion.HomeO, true, motion.PhaseMask, motion.TransportGUID)
				motion.WaitUntil = motion.MoveEnds
				return
			}
			// Blocked or too slow: fall through to the immediate
			// finalize below (HomeMovementGenerator finalizes an
			// INTERRUPTED home generator on its next update,
			// HomeMovementGenerator.cpp:139-151).
		}
		motion.Evading = false
		motion.Moving = false
		motion.X, motion.Y, motion.Z = motion.HomeX, motion.HomeY, motion.HomeZ
		// HomeMovementGenerator.cpp:78 SetFacing(home orientation),
		// applied at finalize (MoveSpline.cpp:46-50 final angle).
		motion.Orientation = motion.HomeO
		motion.WaitUntil = motion.MoveEnds
		// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:139-151)
		// restores spawn health/mana ahead of JustReachedHome.
		s.restoreCreatureSpawnHealth(motion)
		// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:148):
		// LoadCreaturesAddon re-applies the addon auras ahead of
		// JustReachedHome.
		s.reapplyCreatureAddonAuras(ctx, motion)
		// Home-move completion: HomeMovementGenerator<Creature>::DoFinalize
		// (HomeMovementGenerator.cpp:151) calls AI()->JustReachedHome() when
		// the spline finalizes after evade — Eluna::JustReachedHome
		// (CreatureHooks.cpp:220), CREATURE_EVENT_ON_REACH_HOME (24), args
		// (event, creature). Same provable no-op veto ruling as the instant
		// arm above: the veto gates ScriptedAI::JustReachedHome, which only
		// BossAI overrides (me->setActive(false), modeled as the Active
		// clear just below), so the return is discarded.
		// HomeMovementGenerator::DoFinalize (HomeMovementGenerator.cpp:150) runs Vehicle::Reset(true) ahead of JustReachedHome.
		s.resetVehicleKitOnReachHome(ctx, motion)
		// BossAI::_JustReachedHome (ScriptedCreature.cpp:524): me->setActive(false).
		motion.Active = false
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnReachHome)
		s.smartJustReachedHome(ctx, motion)
		return
	}

	// 3. Check for nearby hostile aggro
	// CreatureUnitRelocationWorker's SIGHTLESS pre-check
	// (GridNotifiers.cpp:133): a SIGHTLESS scanner never MIOS and never
	// TriggerAlerts — UNIT_STATE_SIGHTLESS = LOST_CONTROL | EVADE
	// (Unit.h:254). The EVADE half rides the section-2 return above; the
	// LOST_CONTROL half rides creatureSightlessScanner below, computed
	// once here (scanner-invariant) and reused by the creature loop.
	sightlessScanner := s.creatureSightlessScanner(motion, now)
	for _, p := range players {
		if p.Map != motion.Map || p.InstanceID != motion.InstanceID || p.IsGM || p.IsDead || (motion.FlagsExtra&0x00000400 != 0) || motion.FlagsExtra&0x00000002 != 0 || isCreaturePassive(motion) || creatureCombatDisabled(motion.UnitFlags, motion.FlagsExtra) {
			continue
		}
		if sightlessScanner {
			continue
		}
		// WorldObject::CanDetect's invisibility leg (Object.cpp:1664-1686,
		// 1688-1717) via creatureSightInvisibilityBlocked (a controlled scanner
		// judges through its controller): an invisible
		// player the scanner cannot detect never sight-aggros and never
		// triggers the alert arm below (C++ checks invisibility before
		// stealth regardless of checkAlert). Placed ahead of the
		// victim-flag arms like the worker's CanSeeOrDetect check, which
		// precedes MoveInLineOfSight.
		if s.creatureSightInvisibilityBlocked(motion, p.Sess) {
			continue
		}
		// WorldObject::IsValidAttackTarget's victim flag set
		// (Object.cpp:2930-3010) via Creature::CanCreatureAttack
		// (Creature.cpp:2565): a player carrying NOT_SELECTABLE,
		// NON_ATTACKABLE, TAXI_FLIGHT, NOT_ATTACKABLE_1/2, or a blocking
		// immune pairing never sight-aggros. The dead/GM arms ride the
		// loop gate above and the CanSeeOrDetect arm rides the
		// invisibility gate above plus the stealth check below; the
		// self arm is vacuous here.
		if p.Sess != nil && p.Sess.player != nil && playerSightVictimBlocked(motion, p.Sess.player.UnitFlags, p.Sess.player.UnitFlags&unitFlagPlayerControlled != 0) {
			continue
		}
		// CreatureUnitRelocationWorker's IsInFlight exclusion
		// (GridNotifiers.cpp:132) + the UNIT_STATE_UNATTACKABLE arm
		// (Object.cpp:2939-2941): a taxiing player never MIOS. Go's twin
		// is the live TaxiPath flag (combat.go precedent), not the
		// TAXI_FLIGHT bit, which no engine path sets on players.
		if p.Sess != nil && p.Sess.player != nil && p.Sess.player.TaxiPath != "" {
			continue
		}
		// Creature::_IsTargetAcceptable's UNIT_STATE_DIED arm
		// (Creature.cpp:2514-2522): a feign-death player is not an
		// acceptable aggro target — except to guards
		// (CREATURE_FLAG_EXTRA_GUARD, CreatureData.h:52), which detect the
		// fake death via UNIT_FLAG2_FEIGN_DEATH. Go's DIED state is the
		// live feign-death aura (conditions.go convention).
		if p.Sess != nil && p.Sess.hasAuraType(spellAuraFeignDeath) && motion.FlagsExtra&0x00008000 == 0 {
			continue
		}
		// Creature::_IsTargetAcceptable's vehicle leg (Creature.cpp:2512),
		// same scanner-on-victim reading as the creature-victim scan:
		// a seated scanner never acquires its own vehicle, or a vehicle
		// its own vehicle is seated on. Same-vehicle passengers are not
		// excluded by C++.
		if s.threatVehicleBlocked(motion, p.GUID) {
			continue
		}
		// WorldObject::CanNeverSee's phase arm (Object.cpp:1661): a
		// player in a disjoint phase never sight-aggros, GM
		// PHASEMASK_ANYWHERE included via currentPlayerPhaseMask.
		if s.spellGateCreatureNeverSeesPlayer(motion, p.Sess) {
			continue
		}
		dist := float32(distance3D(p.X, p.Y, p.Z, motion.X, motion.Y, motion.Z))
		// Creature::GetAttackDistance (Creature.cpp:2015-2058): 20 yards at equal
		// level, minus combat reach, +/-1 yard per creature-minus-player level
		// difference, detect-range aura terms, the expansion-max-level
		// overwrite, then the RATE_CREATURE_AGGRO-scaled clamp and multiplier.
		// (Creature::GetAggroRange, 3130-3168, is the pet-only variant —
		// world-creature acquisition uses GetAttackDistance.) The
		// + m_CombatDistance term of CanStartAttack (Creature.cpp:1987-1989)
		// is modeled below for ArcherAI/TurretAI, the only AIs whose ctors
		// set it; the Z arm (Creature.cpp:1974) rides the zAttackRange
		// argument to canCreatureStartAttack.
		levelDiff := int32(motion.Level) - int32(p.Level)
		if motion.ExpansionMaxLevelEntry != motion.Entry {
			motion.ExpansionMaxLevel = 80
			motion.ExpansionMaxLevelEntry = motion.Entry
			if s != nil && s.WorldStore != nil && s.WorldStore.DB != nil {
				var expansion int64
				if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT expansion FROM creature_template WHERE entry = ?", motion.Entry).Scan(&expansion); err == nil {
					switch expansion {
					case 0:
						motion.ExpansionMaxLevel = 60
					case 1:
						motion.ExpansionMaxLevel = 70
					default:
						motion.ExpansionMaxLevel = 80
					}
				}
			}
		}
		aggroDist := float32(20.0) - motion.CombatReach + float32(levelDiff)
		// Creature::GetAttackDistance (Creature.cpp:2031-2040): the creature's
		// own SPELL_AURA_MOD_DETECT_RANGE (91) and the player's
		// SPELL_AURA_MOD_DETECTED_RANGE (152) shift the aggro radius; both
		// apply only while the creature's level+5 stays under the max player
		// level (CONFIG_MAX_PLAYER_LEVEL, 80 in 3.3.5).
		maxPlayerLevel := s.Config.MaxPlayerLevel
		if maxPlayerLevel == 0 {
			maxPlayerLevel = 80
		}
		if motion.Level+5 <= maxPlayerLevel {
			aggroDist += float32(s.creatureAuraTypeSum(creatureAuraKeyForMotion(motion), spellAuraModDetectRange))
			aggroDist += float32(p.Sess.totalAuraModifier(spellAuraModDetectedRange))
		}
		// Creature::GetAttackDistance (Creature.cpp:2042-2044): a creature
		// above its template expansion's max level gets the max-level
		// treatment — the overwrite discards the detect terms added above.
		if int32(motion.Level) > motion.ExpansionMaxLevel {
			aggroDist = float32(20.0) - motion.CombatReach + float32(motion.ExpansionMaxLevel-int32(p.Level))
		}
		// Creature::GetAttackDistance (Creature.cpp:2017-2022, 2050-2056):
		// a zero rate means no aggro radius at all; otherwise the radius
		// clamps to the rate-scaled [5, 45] band and then multiplies by it.
		aggroRate := s.Config.RateCreatureAggro
		if aggroRate == 0 {
			aggroDist = 0
		} else {
			if aggroDist > float32(45.0*aggroRate) {
				aggroDist = float32(45.0 * aggroRate)
			} else if aggroDist < float32(5.0*aggroRate) {
				aggroDist = float32(5.0 * aggroRate)
			}
			aggroDist *= float32(aggroRate)
		}
		// TurretAI (CombatAI.cpp:239-242) and ArcherAI (CombatAI.cpp:185-197):
		// both ctors set m_CombatDistance = spell[0]'s max range (and
		// m_SightDistance to the same value), and Creature::CanStartAttack
		// acquires at GetAttackDistance + m_CombatDistance
		// (Creature.cpp:1986), so an archer sights as far beyond the
		// standard aggro radius as a turret does.
		if motion.AIName == "TurretAI" || motion.AIName == "ArcherAI" {
			if len(motion.Spells) == 0 && s != nil && s.WorldStore != nil && s.WorldStore.DB != nil {
				motion.Spells = s.loadCreatureSpells(ctx, motion.Entry)
			}
			aggroDist += spellMaxRangeHostile(s, motion) // m_CombatDistance is the raw spell[0] max range (CombatAI.cpp:195,241); reaches add at the dist check below, not via the contactDist-relative combatDistanceSpellRange
		}
		if !s.creatureSightCanDetectStealthOfPlayer(motion, p.Sess, dist) {
			// CreatureAI::TriggerAlert (CreatureAI.cpp) via
			// CreatureUnitRelocationWorker (GridNotifiers.cpp:139): a stealthed
			// player inside the alert band but outside normal detect range
			// makes the creature play the pre-aggro alert sound and turn to
			// face them for 5 seconds instead of engaging.
			s.triggerCreatureAlert(ctx, motion, p, dist, aggroDist, now)
			continue
		}
		// Creature::CanStartAttack (Creature.cpp:1974): the non-flyer Z
		// arm is CREATURE_Z_ATTACK_RANGE + m_CombatDistance — 3yd for
		// ordinary creatures (m_CombatDistance 0) and 3 + spell[0]'s
		// hostile max range for ArcherAI/TurretAI, whose ctors set it.
		// Spells were loaded above for both AIs, so the range resolves.
		zAttackRange := float32(3.0)
		if motion.AIName == "TurretAI" || motion.AIName == "ArcherAI" {
			zAttackRange += spellMaxRangeHostile(s, motion)
		}
		// TurretAI::CanAIAttack (CombatAI.cpp:245-251) rides CanStartAttack
		// via CanCreatureAttack (Creature.cpp:1989, 2560-2572): a victim
		// outside the spell[0] max range or inside _minimumRange never
		// acquires. The max half is already inside aggroDist above; the
		// helper re-checks the full band with the victim's real reach.
		// VehicleAI::MoveInLineOfSight is an empty override (CombatAI.h:103),
		// so a vehicle never sight-engages; the stealth-alert arm above is
		// untouched because TriggerAlert rides the AI-agnostic relocation
		// worker (GridNotifiers.cpp:139), not MoveInLineOfSight.
		victimReach := float32(1.5)
		if p.Sess != nil && p.Sess.player != nil && p.Sess.player.CombatReach > 0 {
			victimReach = p.Sess.player.CombatReach
		}
		if !s.isVehicleAI(motion) && creatureIsSightAggressive(motion) && s.isAttackableFaction(motion.Faction, p) && canCreatureStartAttack(motion, p, dist, aggroDist+motion.combatReachOrDefault()+victimReach, zAttackRange, victimReach) && s.turretCanAIAttack(motion, p, dist) && s.creatureSightAccessiblePlaceOK(motion, p.X, p.Y, p.Z) && s.creatureSightHomeDistanceOK(motion, p.X, p.Y, p.Z, victimReach) && creatureBossBoundaryOK(motion, p.X, p.Y, p.Z) && !noGrayAggroBlocked(uint32(p.Level), s.levelForTargetCreature(motion, uint32(p.Level), motion.Level), s.Config.NoGrayAggroAbove, s.Config.NoGrayAggroBelow) && s.hasLineOfSight(motion.Map, motion.X, motion.Y, motion.Z, p.X, p.Y, p.Z) {
			s.debug("creature aggro", "creature_guid", motion.GUID, "creature_entry", motion.Entry, "faction", motion.Faction, "unit_flags", motion.UnitFlags, "flags_extra", motion.FlagsExtra, "player_guid", p.GUID, "player_zone", p.Sess.player.Zone)
			// Eluna CREATURE_EVENT_ON_MOVE_IN_LOS (27): a boolean true vetoes
			// the default aggro engage, mirroring ElunaCreatureAI::
			// MoveInLineOfSight's `if (!sEluna->MoveInLineOfSight(me, who))
			// ScriptedAI::MoveInLineOfSight(who)`.
			if s.fireCreatureMoveInLOS(ctx, motion, p.Sess) {
				continue
			}
			// Aggro acquisition audit vs CreatureAI::MoveInLineOfSight
			// (CreatureAI.cpp:118-123) + Creature::CanStartAttack
			// (Creature.cpp:1960-2004): the IsEngaged return lands via block
			// order (this scan only runs when !InCombat); the REACT_AGGRESSIVE
			// gate lands via creatureIsSightAggressive (CreatureAI.cpp:122
			// HasReactState(REACT_AGGRESSIVE) — passive AND defensive
			// refuse; only Lua SetReactState produces a defensive motion,
			// init never assigns it, and the civilian arm is commented
			// out in C++ InitializeReactState too);
			// stealth detection rides canCreatureDetectStealthOfPlayer
			// plus the invisibility gate above (the full CanDetect
			// pair for player victims); LOS rides hasLineOfSight; the civilian arm of
			// CanStartAttack rides the passive mapping; CallAssistance is
			// absent here as in C++ (sight-aggro only engages via
			// Unit::EngageWithTarget, Unit.cpp:8429-8438 — assistance fires on
			// AttackStart, not on acquisition). Former no-bridge arms now
			// bridged: the home-distance gate of CanCreatureAttack
			// (Creature.cpp:2582-2608) rides creatureSightHomeDistanceOK in
			// the guard above, as does the accessible-place arm (Unit.cpp:3268)
			// via creatureSightAccessiblePlaceOK, and the civilian arm of
			// CanStartAttack (Creature.cpp:1962) rides the FlagsExtra 0x2 term
			// in the loop gate above (the old "rides the passive mapping" note
			// was wrong: InitializeReactState's civilian arm is commented out,
			// so a civilian keeps REACT_AGGRESSIVE and only the 0x2 gate
			// blocks it); the gray-aggro config
			// (CheckNoGrayAggroConfig, Creature.cpp:2000-2013) is bridged in
			// the guard above via noGrayAggroBlocked — vacuous under the
			// default NoGrayAggro.Above/Below = 0 config (World.cpp:1299);
			// the immune-to-NPC/PC target pairing of CanStartAttack
			// (Creature.cpp:1964-1970) rides playerSightVictimBlocked in
			// the loop head above (creatureCombatDisabled covers only the
			// scanner-side IMMUNE_TO_PC term);
			// PetAI's aggressive-pet acquisition (PetAI.cpp:352,
			// SelectNearestHostileUnitInAggroRange — Go pets never
			// auto-acquire). Bridged: Unit::EngageWithTarget seeds 0.0f threat
			// (Unit.cpp:8429-8438) — Go seeds 0.0 at the add below, and
			// AddThreat registers the new-victim entry and runs the victim
			// leg on a zero add (ThreatManager::AddThreat new-target arm).
			motion.InCombat = true
			// Creature::AtEngage (Creature.cpp:3435-3436): entering
			// combat dismounts unless the template allows mounted
			// combat; the home leg (3446-3447) follows in C++ order.
			creatureAtEngage(motion)
			if motion.ThreatMgr == nil {
				motion.ThreatMgr = NewThreatManager(motion)
			}
			if motion.BossAI == nil {
				motion.BossAI = getBossAIForCreature(motion, motion.ScriptName)
			}
			if isCreaturePassive(motion) {
				continue
			}
			// Unit::EngageWithTarget seeds 0.0f threat (Unit.cpp:8429-8438) — the
			// add still registers the entry and runs the victim leg
			// (ThreatManager::AddThreat new-target arm, ThreatManager.cpp:308-410).
			s.creatureAddThreat(motion, p.GUID, 0.0, true, p.Sess, nil)
			motion.TargetGUID = p.GUID
			motion.Moving = false
			s.broadcastAIReactionInInstance(motion.Map, motion.InstanceID, motion.GUID, 2)
			p.Sess.lastCombatTime = now
			if p.Sess.player != nil && p.Sess.player.UnitFlags&unitFlagInCombat == 0 {
				markPlayerInCombat(ctx, p.Sess, motion.GUID)
				p.Sess.sendPlayerUpdate()
			}
			startPkt := buildAttackStart(motion.GUID, p.GUID)
			_ = p.Sess.write(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, true)
			s.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, p.Sess)
			if motion.BossAI != nil {
				if p.Sess != nil {
					s.beginInstanceEncounter(motion, p.Sess.player)
				}
				// BossAI::_JustEngagedWith (ScriptedCreature.cpp:541):
				// me->setActive(true) — sight-aggro engages via
				// MoveInLineOfSight -> AttackStart -> EngageWithTarget
				// -> AtEngage -> JustEngagedWith (Creature.cpp:3450),
				// so a sight-aggroed boss joins m_activeNonPlayers
				// like any other engage; same set as triggerCreatureAggro.
				motion.Active = true
				motion.BossAI.OnAggro(ctx, s, motion, p.GUID)
			}
			// CombatAI::JustEngagedWith AICOND_AGGRO arm (CombatAI.cpp:76-88):
			// aggro-condition template spells are cast once at the engage
			// victim, non-triggered; the AICOND_COMBAT event pre-arm
			// (CombatAI::JustEngagedWith / CasterAI::JustEngagedWith,
			// CombatAI.cpp:76-88, 139-162) is scheduled here too.
			s.castAggroConditionSpells(ctx, motion, p.GUID)
			if motion.AIName == "CasterAI" {
				s.scheduleCasterAISpellEvents(ctx, motion, p.GUID, now, players, true)
			} else {
				s.scheduleAISpellEvents(motion, now)
			}
			// Creature::AtEngage arm (Creature.cpp:3431-3453): formation
			// members assist per CreatureGroup::MemberEngagingTarget
			// (CreatureGroups.cpp:226-255). Fresh engage by construction —
			// the acquisition scan only runs when !InCombat.
			s.memberEngagingTarget(ctx, motion, p.GUID)
			return
		}
	}

	// Creature-vs-creature sight-aggro (CreatureUnitRelocationWorker,
	// GridNotifiers.cpp:131-141 + CreatureAI::MoveInLineOfSight,
	// CreatureAI.cpp:117-123): the player loop above covers player victims
	// only; a relocating creature victim engages an aggressive scanner the
	// same way (C++ passes any unit to MIOS, not just players). Same block
	// order — reached only when !InCombat — and the same guard order:
	// pre-filters, CanDetect (stalked/invisibility/stealth), bounding box,
	// hostility, range/Z, turret band, accessible-place, home-distance,
	// gray-aggro, LOS last.
	// Scanner-side gates are loop invariants, checked once: vehicle
	// (empty MIOS override), passive, combat-disabled, FlagsExtra 0x400,
	// civilian 0x2, SIGHTLESS (creatureSightlessScanner, shared with the
	// player loop). Victim-side: self-GUID (the worker
	// excludes self, same as GetClosestCreatureWithEntry), dead, and
	// Evading (C++ CanCreatureAttack rejects evade-mode victims; players
	// carry no evade flag, so the player loop has no equivalent).
	// SIGHTLESS rides creatureSightlessScanner in the loop gate above;
	// accessible-place + home-distance ride the guard below, as do the
	// civilian scanner gate and the victim valid-target filter;
	// phase rides the CanNeverSee gate
	// below, as it now does in the player loop. The scan runs player-free
	// for the active set: stepPlayerFreeActiveCreatures steps Active motions
	// and their neighbours when no player is online (Axis1#6), so a
	// player-free map/instance sight-aggros exactly where C++ keeps the
	// grid active.
	if !s.isVehicleAI(motion) && creatureIsSightAggressive(motion) && !creatureCombatDisabled(motion.UnitFlags, motion.FlagsExtra) && motion.FlagsExtra&0x00000400 == 0 && motion.FlagsExtra&0x00000002 == 0 && !sightlessScanner {
		s.motionMu.Lock()
		registry := s.motionMapLocked(motion.Map, motion.InstanceID)
		victims := make([]*creatureMotion, 0, len(registry))
		for _, victim := range registry {
			victims = append(victims, victim)
		}
		s.motionMu.Unlock()
		for _, victim := range victims {
			if victim == nil || victim.GUID == motion.GUID || victim.Health == 0 || victim.Evading || creatureSightVictimBlocked(motion, victim) {
				continue
			}
			// Creature::_IsTargetAcceptable's vehicle leg (Creature.cpp:2512):
			// a scanner seated on a vehicle never acquires its own vehicle
			// (m_vehicle && (IsOnVehicle(target) || base->IsOnVehicle(target))).
			// This is scanner-on-victim, NOT same-vehicle passengers: two
			// passengers of one vehicle are not excluded by C++.
			if s.threatVehicleBlocked(motion, victim.GUID) {
				continue
			}
			// Creature::_IsTargetAcceptable's UNIT_STATE_DIED arm
			// (Creature.cpp:2514-2522), creature-victim form: a
			// feign-death creature is not an acceptable aggro target
			// except to guards, like the player loop above.
			if motion.FlagsExtra&0x00008000 == 0 && s.creatureHasAuraType(creatureAuraKeyForMotion(victim), spellAuraFeignDeath) {
				continue
			}
			// WorldObject::CanNeverSee's phase arm (Object.cpp:1661):
			// different-phase victims never sight-aggro; the helper folds
			// the runtime 261-phase override over the spawn row mask.
			if s.spellGateCreatureNeverSeesCreature(motion, victim) {
				continue
			}
			// WorldObject::CanSeeOrDetect's ghost leg (Object.cpp:1649-1661)
			// ahead of the CanDetect legs: a ghost-only victim (spirit
			// healer/guide, 0x400 flag) is invisible to a normal scanner,
			// and an alive victim to a ghost-only scanner; the seer's own
			// bits judge, not the controller's.
			// IsAlwaysVisibleFor charmer/owner leg (Unit.cpp:8619-8622)
			// ahead of ghost/detect (Object.cpp:1581): the scanner's own
			// charmed/owned victim skips both legs.
			if creatureCharmerOrOwnerGUID(victim) != motion.GUID {
				if creatureSightGhostBlocked(motion, victim) {
					continue
				}
				// WorldObject::CanDetect (Object.cpp:1664-1686) via
				// creatureSightCanDetectCreature (a controlled scanner
				// judges through its controller): stalked, then
				// invisibility, then stealth, all from the victim's live
				// creature auras. A stealthed or invisible creature
				// victim the scanner cannot detect never sight-aggros.
				// No alert band here: the worker's TriggerAlert arm is
				// player-only (GridNotifiers.cpp:139).
				if !s.creatureSightCanDetectCreature(motion, victim) {
					continue
				}
			}
			// Axis-delta bounding box ahead of the 3D distance, the
			// summonedMotionsInRange idiom: 100yd is the visibility
			// radius, above every aggro radius the scan can produce.
			if math.Abs(float64(victim.X-motion.X)) > 100.0 || math.Abs(float64(victim.Y-motion.Y)) > 100.0 {
				continue
			}
			// Creature::_IsTargetAcceptable's friendly leg is subsumed
			// by the faction-template hostile term (no player
			// reputation tail exists for a creature victim).
			if !s.creatureHostileToCreature(motion, victim) {
				continue
			}
			dist := float32(distance3D(victim.X, victim.Y, victim.Z, motion.X, motion.Y, motion.Z))
			// Creature::GetAttackDistance, victim-level input swapped
			// in: same formula as the player loop, with the victim
			// creature's SPELL_AURA_MOD_DETECTED_RANGE (152) sum in
			// place of the player's totalAuraModifier term.
			levelDiff := int32(motion.Level) - int32(victim.Level)
			if motion.ExpansionMaxLevelEntry != motion.Entry {
				motion.ExpansionMaxLevel = 80
				motion.ExpansionMaxLevelEntry = motion.Entry
				if s != nil && s.WorldStore != nil && s.WorldStore.DB != nil {
					var expansion int64
					if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT expansion FROM creature_template WHERE entry = ?", motion.Entry).Scan(&expansion); err == nil {
						switch expansion {
						case 0:
							motion.ExpansionMaxLevel = 60
						case 1:
							motion.ExpansionMaxLevel = 70
						default:
							motion.ExpansionMaxLevel = 80
						}
					}
				}
			}
			aggroDist := float32(20.0) - motion.CombatReach + float32(levelDiff)
			maxPlayerLevel := s.Config.MaxPlayerLevel
			if maxPlayerLevel == 0 {
				maxPlayerLevel = 80
			}
			if motion.Level+5 <= maxPlayerLevel {
				aggroDist += float32(s.creatureAuraTypeSum(creatureAuraKeyForMotion(motion), spellAuraModDetectRange))
				aggroDist += float32(s.creatureAuraTypeSum(creatureAuraKeyForMotion(victim), spellAuraModDetectedRange))
			}
			if int32(motion.Level) > motion.ExpansionMaxLevel {
				aggroDist = float32(20.0) - motion.CombatReach + float32(motion.ExpansionMaxLevel-int32(victim.Level))
			}
			aggroRate := s.Config.RateCreatureAggro
			if aggroRate == 0 {
				aggroDist = 0
			} else {
				if aggroDist > float32(45.0*aggroRate) {
					aggroDist = float32(45.0 * aggroRate)
				} else if aggroDist < float32(5.0*aggroRate) {
					aggroDist = float32(5.0 * aggroRate)
				}
				aggroDist *= float32(aggroRate)
			}
			if motion.AIName == "TurretAI" || motion.AIName == "ArcherAI" {
				if len(motion.Spells) == 0 && s != nil && s.WorldStore != nil && s.WorldStore.DB != nil {
					motion.Spells = s.loadCreatureSpells(ctx, motion.Entry)
				}
				aggroDist += spellMaxRangeHostile(s, motion) // m_CombatDistance is the raw spell[0] max range (CombatAI.cpp:195,241); reaches add at the dist check below, not via the contactDist-relative combatDistanceSpellRange
			}
			zAttackRange := float32(3.0)
			if motion.AIName == "TurretAI" || motion.AIName == "ArcherAI" {
				zAttackRange += spellMaxRangeHostile(s, motion)
			}
			// canCreatureStartAttack reads only target.Z and
			// turretCanAIAttack resolves a nil-session victim through
			// findCreatureMotion, so the victim rides a playerPos shim
			// with no helper change.
			victimPos := playerPos{Map: motion.Map, InstanceID: motion.InstanceID, X: victim.X, Y: victim.Y, Z: victim.Z, GUID: victim.GUID, Level: uint8(victim.Level)}
			victimReach := float32(1.5)
			if victim.CombatReach > 0 {
				victimReach = victim.CombatReach
			}
			if !canCreatureStartAttack(motion, victimPos, dist, aggroDist+motion.combatReachOrDefault()+victimReach, zAttackRange, victimReach) || !s.turretCanAIAttack(motion, victimPos, dist) || !s.creatureSightAccessiblePlaceOK(motion, victim.X, victim.Y, victim.Z) || !s.creatureSightHomeDistanceOK(motion, victim.X, victim.Y, victim.Z, victimReach) || !creatureBossBoundaryOK(motion, victim.X, victim.Y, victim.Z) || noGrayAggroBlocked(s.levelForTargetCreature(victim, motion.Level, uint32(victim.Level)), s.levelForTargetCreature(motion, uint32(victim.Level), motion.Level), s.Config.NoGrayAggroAbove, s.Config.NoGrayAggroBelow) || !s.hasLineOfSight(motion.Map, motion.X, motion.Y, motion.Z, victim.X, victim.Y, victim.Z) {
				continue
			}
			s.debug("creature aggro", "creature_guid", motion.GUID, "creature_entry", motion.Entry, "faction", motion.Faction, "unit_flags", motion.UnitFlags, "flags_extra", motion.FlagsExtra, "victim_guid", victim.GUID, "victim_entry", victim.Entry)
			// Eluna CREATURE_EVENT_ON_MOVE_IN_LOS (27), creature-victim
			// variant: same entry+unique passes and veto semantics as
			// the player arm, with a creature who.
			if s.fireCreatureMoveInLOSCreature(ctx, motion, victim) {
				continue
			}
			// Creature-variant engage tail: the player tail minus its
			// session legs (no attack-start packet to a session, no
			// markPlayerInCombat, no beginInstanceEncounter). The nil
			// source reaches every in-range player: broadcastToSetWithin
			// excludes only a non-nil source session and skips the phase
			// gate for a nil one. The combat head (S2) already resolves
			// creature victims from TargetGUID via live motion, and the
			// swing (S3) already damages them — no combat-block change.
			motion.InCombat = true
			// Creature::AtEngage (Creature.cpp:3435-3436, 3446-3447):
			// the dismount leg and the home leg, in C++ order — the
			// creature-victim arm of this scan ran the full engage
			// tail without either (tick 376).
			creatureAtEngage(motion)
			if motion.ThreatMgr == nil {
				motion.ThreatMgr = NewThreatManager(motion)
			}
			if motion.BossAI == nil {
				motion.BossAI = getBossAIForCreature(motion, motion.ScriptName)
			}
			s.creatureAddThreat(motion, victim.GUID, 0.0, true, nil, victim)
			motion.TargetGUID = victim.GUID
			motion.Moving = false
			s.broadcastAIReactionInInstance(motion.Map, motion.InstanceID, motion.GUID, 2)
			startPkt := buildAttackStart(motion.GUID, victim.GUID)
			s.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_START), startPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, nil)
			if motion.BossAI != nil {
				// BossAI::_JustEngagedWith (ScriptedCreature.cpp:541):
				// me->setActive(true) — creature-victim sight-aggro
				// engages through the same AtEngage -> JustEngagedWith
				// chain (Creature.cpp:3450); same set as the player tail.
				motion.Active = true
				motion.BossAI.OnAggro(ctx, s, motion, victim.GUID)
			}
			s.castAggroConditionSpells(ctx, motion, victim.GUID)
			if motion.AIName == "CasterAI" {
				s.scheduleCasterAISpellEvents(ctx, motion, victim.GUID, now, players, true)
			} else {
				s.scheduleAISpellEvents(motion, now)
			}
			s.memberEngagingTarget(ctx, motion, victim.GUID)
			return
		}
	}

	// 3. Normal wandering or waypoint patrolling
	// Distract hold (Spell::EffectDistract, SpellEffects.cpp:2547): the
	// creature stands facing the distraction until the timer expires; the
	// C++ DistractMovementGenerator replaces the idle-slot generator for the
	// duration, so wandering/waypoint movement pauses here. Aggro acquisition
	// above still runs — the C++ generator does not suppress it.
	if now.Before(motion.DistractedUntil) {
		return
	}
	// IdleMovementGenerator.cpp:213-222 (DistractMovementGenerator::DoFinalize)
	// + :227-237 (AssistanceDistract::DoFinalize): on expiry the distract
	// generator re-faces the creature to its home orientation, while the
	// assistance-distract generator flips the react state to aggressive
	// instead (Creature::CanAssistTo, Creature.cpp:2454-2457, assists only
	// when REACT_AGGRESSIVE) and never re-faces. The expiry edge fires
	// once: the timer clears here, so later ticks see a zero hold. A
	// creature that engaged mid-hold reaches this arm only after combat
	// ends, so the finalize runs late there — the same standing delta as
	// the hold gate itself.
	if !motion.DistractedUntil.IsZero() {
		fromAssist := motion.DistractedFromAssist
		motion.DistractedUntil = time.Time{}
		motion.DistractedFromAssist = false
		if fromAssist {
			motion.ReactState = creatureReactAggressive
			motion.ReactStateKnown = true
		} else {
			motion.Orientation = motion.HomeO
			// The in-place turn rides the same monster-move packet
			// shape as the alert turn above (DistractMovementGenerator
			// ::Initialize launches a MoveTo+SetFacing spline).
			s.broadcastMonsterMoveInInstance(motion.Map, motion.InstanceID, motion.GUID, motion.X, motion.Y, motion.Z, motion.X, motion.Y, motion.Z, 1000, false, motion.HomeO, true, motion.PhaseMask, motion.TransportGUID)
		}
	}
	if motion.Moving {
		if now.Before(motion.MoveEnds) {
			return
		}
		// WaypointMovementGenerator::DoUpdate INTERRUPTED arm
		// (WaypointMovementGenerator.cpp:141-146): a NOT_MOVE /
		// casting-prevented block mid-leg cancels the spline and latches
		// INTERRUPTED, so the arrival does not fire while blocked. Go's
		// atomic spline already sits at the node and its mid-leg
		// StopMoving is unbridgeable, so the portable half is the
		// deferral: latch here and fire the arrival on the first
		// unblocked tick (the relaunch arm below), instead of firing it
		// mid-block at the landing. Waypoint-only: other generators
		// carry no deferred-arrival twin. The predicate uses
		// creatureMovementPreventedByCasting, not the raw CastingUntil
		// the launch gate below reads, so a move-allowed channel
		// (IsMovementPreventedByCasting false in C++) never latches.
		if motion.MoveType == 2 && (motion.ScriptRooted || motion.ScriptStunned || s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion)) || creatureMovementPreventedByCasting(motion, now)) {
			motion.WaypointInterrupted = true
			motion.Moving = false
			motion.MoveEnds = time.Time{}
			return
		}
		motion.Moving = false
		motion.WaitUntil = motion.MoveEnds
		if motion.SeekAssistPending {
			s.finishCreatureSeekAssistance(ctx, motion, now)
		}
		// WaypointMovementGenerator::OnArrived (WaypointMovementGenerator.cpp:238-262):
		// the arrival event, node facing, and the post-arrival node delay.
		s.waypointNodeArrival(ctx, motion, motion.MoveEnds)
	}
	if now.Before(motion.WaitUntil) {
		return
	}
	// EscortAI::SetEscortPaused (ScriptedEscortAI.cpp:353-372): a paused
	// escort does not continue with the next waypoint (STATE_ESCORT_PAUSED).
	// The launch gate is the observable arm — a spline already in flight
	// still arrives (Go's atomic-spline model has no mid-leg pause; the
	// arrival event fires and the next leg waits for the resume). The gate
	// sits before the waypoint index advances, so a paused escort retries
	// the same node on the next tick after resume. Random/idle legs carry
	// no such gate: C++ pauses only the escort's waypoint generator.
	if motion.MoveType == 2 && motion.EscortPaused {
		return
	}
	if motion.MoveType == 2 && len(motion.Points) == 0 {
		return
	}
	// WaypointMovementGenerator::DoUpdate (WaypointMovementGenerator.cpp:273):
	// a formation leader starts its waypoint leg only when
	// IsFormationLeaderMoveAllowed — no other alive member engaged or
	// returning home (see canFormationLeaderStartMoving). The gate sits
	// before the waypoint index advances, so a blocked leader retries the
	// same node on the next tick. Random/idle legs carry no such gate.
	if motion.MoveType == 2 && !s.canFormationLeaderStartMoving(ctx, motion) {
		// WaypointMovementGenerator::StartMove (:273-276) twin: the
		// formation-leader leg of the same blocked-launch condition also
		// re-arms _nextMoveTime by 1s.
		motion.WaitUntil = now.Add(time.Second)
		return
	}
	// WaypointMovementGenerator::DoUpdate (WaypointMovementGenerator.cpp:141)
	// and RandomMovementGenerator::DoUpdate (RandomMovementGenerator.cpp:204-210):
	// UNIT_STATE_NOT_MOVE (or LOST_CONTROL) / a preventing cast interrupts the
	// generator and no new leg is launched until the state clears. Go's atomic
	// splines make the mid-leg StopMoving unbridgeable; the launch gate is the
	// observable arm — a rooted or casting patrol no longer teleports along its
	// path while stunned. UNIT_STATE_LOST_CONTROL's fear leg stays unmodeled
	// (no Go fleeing generator); confuse has the hop model plus the in-combat
	// chase suppression in the combat section above.
	if motion.ScriptRooted || motion.ScriptStunned || s.creatureHasNotMoveAura(creatureAuraKeyForMotion(motion)) || creatureMovementPreventedByCasting(motion, now) {
		// WaypointMovementGenerator::StartMove (WaypointMovementGenerator.cpp:273-276):
		// a blocked launch re-arms _nextMoveTime by 1s, so the retry waits a
		// second instead of firing on the next tick; the WaitUntil gate above
		// delays both the next launch attempt and the INTERRUPTED relaunch.
		// Scoped to MoveType == 2 — Random/Confused/Follow share this gate
		// and C++ gives them no 1s timer.
		if motion.MoveType == 2 {
			motion.WaitUntil = now.Add(time.Second)
		}
		// FollowMovementGenerator::Update (FollowMovementGenerator
		// .cpp:84-91): the same NOT_MOVE / casting-prevented arm resets
		// _lastTargetPosition, so the first post-block tick re-evaluates
		// the re-path instead of trusting the pre-block stamp — without
		// it a follower whose last follow path failed (NOPATH / sub-0.001
		// speed, stamp kept, no spline in flight) never retries while
		// the target stands still. The StopMoving half stays unbridgeable
		// (atomic-spline model, above); the reset is the portable half.
		if motion.ScriptFollowTargetGUID != 0 {
			motion.FollowLastTargetKnown = false
		}
		return
	}
	// WaypointMovementGenerator::DoUpdate INTERRUPTED relaunch
	// (WaypointMovementGenerator.cpp:148-167): on the first tick the
	// block clears, an INITIALIZED generator whose timer passed (or
	// whose arrival never fired) re-targets its current node. Go's
	// atomic spline already sits at the node, so the relaunch
	// collapses to the deferred arrival: fire it now and return, so
	// the stamped node delay is honored by the WaitUntil gate on the
	// next tick instead of launching the following node immediately.
	// PathStarted is the INITIALIZED twin; combat/evade abandon the
	// leg, so a stale latch never fires a post-combat arrival.
	if motion.WaypointInterrupted && motion.MoveType == 2 && motion.PathStarted && !motion.InCombat && !motion.Evading {
		motion.WaypointInterrupted = false
		s.waypointNodeArrival(ctx, motion, now)
		return
	}
	// ConfusedMovementGenerator::DoUpdate
	// (ConfusedMovementGenerator.cpp): while the confused leg runs, the
	// creature hops to short random points (the launchCreatureConfusedSpline
	// arm: 4*frand-2 yards, walk, 800-1500ms pause) instead of wandering.
	// The launch gate above already enforces the generator's NOT_MOVE /
	// casting-prevented stop. In-combat creatures take the same hop from
	// the combat section's chase gate instead of chasing; this arm covers
	// the out-of-combat wander.
	if motion.Confused && !motion.InCombat {
		s.launchCreatureConfusedSpline(motion, now)
		return
	}
	// Script MoveFollow leg (FollowMovementGenerator::DoUpdate,
	// FollowMovementGenerator.cpp:47-177): an armed ACTIVE-slot follow
	// owns the tick ahead of formation/wander — the same slot priority
	// C++ gives it over the DEFAULT wander/waypoint generators — while
	// in combat the chase leg above runs instead. stepScriptFollow
	// returns false only when the target left the world and the slot
	// cleared, letting the tick fall through to formation/wander.
	// Unit::PauseMovement (Unit.cpp:10514) on the ACTIVE slot pauses
	// the follow generator too, so the leg below never launches while
	// the hold runs; a DEFAULT-slot pause leaves it alone. The return
	// also skips the formation leg (ACTIVE slot, correct) and the
	// wander/waypoint launch below (DEFAULT slot — a documented
	// over-block: Go's section 3 shares one return path, and no live
	// row uses slot 1).
	if motion.MovementPausedSlot == 1 && (motion.MovementPaused || now.Before(motion.MovementPausedUntil)) {
		return
	}
	if motion.ScriptFollowTargetGUID != 0 && !motion.InCombat {
		if s.stepScriptFollow(ctx, motion, players, now) {
			return
		}
	}
	// FormationMovementGenerator::DoUpdate (FormationMovementGenerator.cpp):
	// a member pulled into formation moves on the leader's spline rhythm
	// instead of its own wander/waypoint legs. Combat takes precedence (the
	// C++ chase generator is pushed over the formation generator), and while
	// the member's own leg is in flight the tick returns at the Moving gate
	// above — C++ would relaunch mid-spline on a new leader spline, which
	// the atomic-spline model cannot express (documented delta; the 1200ms
	// interval re-check picks it up on the next tick).
	if motion.FormationActive && !motion.InCombat {
		// Engaged-but-out-of-combat (CombatStop window): the chase
		// generator still owns the member in C++, so the formation
		// leg neither steps nor falls through to wander.
		if creatureIsEngaged(motion) {
			return
		}
		if s.stepFormationMember(ctx, motion, now) {
			return
		}
	}
	// Creature::Motion_Initialize (Creature.cpp:1095-1098) via
	// CreatureGroup::FormationReset(false) (CreatureGroups.cpp:262-278):
	// a formation member waits idle for its leader's order — its own
	// wander/waypoint legs stay suppressed until the leader pulls it
	// (formationLeaderStartedMoving clears the hold) or dismisses the
	// group (formationReset). Combat takes precedence (the C++ chase
	// generator is pushed over the idle generator), and while the
	// member's own leg is in flight the tick returns at the Moving gate
	// above, as for the formation-follow arm.
	if motion.FormationIdle && !motion.InCombat {
		return
	}
	var destX, destY, destZ float32
	var speed float32
	var wait time.Duration
	var facing float32
	var hasFacing bool
	// waypointNodeID/waypointPathID carry the launching node's DB point
	// id and path id out of the MoveType==2 branch (where `point` is
	// scoped) to the shared launch legs below, so the WaypointStarted
	// fire lands on every launch site with the same pair C++ passes
	// (WaypointMovementGenerator.cpp:289,327: node id, path id).
	var waypointNodeID, waypointPathID uint32
	// Unit::PauseMovement (Unit.cpp:10514) on the DEFAULT slot pauses
	// the idle wander/waypoint generator: no new leg launches while the
	// hold runs. The gate sits after the Moving/arrival block above, so
	// an in-flight leg still finalizes during the pause (the force=0
	// arm); the forced-stop arm halts it in the action itself. The
	// follow/formation/confused legs above already ran — they live in
	// the ACTIVE slot, which a DEFAULT pause never touches.
	if motion.MovementPausedSlot == 0 && (motion.MovementPaused || now.Before(motion.MovementPausedUntil)) {
		return
	}
	walk := true
	animTier := animTierNone
	if motion.MoveType == 2 {
		// WaypointMovementGenerator::ComputeNextNode + StartMove
		// (WaypointMovementGenerator.cpp:290-315, 374-378): a
		// non-repeating path ends after its last node — ComputeNextNode
		// returns false, so StartMove finalizes instead of launching:
		// home becomes the last node (owner orientation),
		// UpdateCurrentWaypointInfo(0, 0) clears the last-arrival id,
		// and the generator stops (MoveType drops to idle; the
		// DoFinalize SetWalk(false) leg clears the walk flag). The
		// WaypointPathEnded AI hook has no Eluna event; the SmartAI
		// WAYPOINT_ENDED arm fires at the end of this leg. NextIdx
		// wrapped to 0 when the last node launched and
		// PathStarted marks a run in progress, so a fresh path
		// (NextIdx 0, not started) launches its first node normally.
		if motion.PathOneShot && motion.PathStarted && motion.NextIdx == 0 {
			last := motion.Points[len(motion.Points)-1]
			motion.HomeX, motion.HomeY, motion.HomeZ = last.X, last.Y, last.Z
			motion.HomeO = motion.Orientation
			motion.LastWaypointID = 0
			motion.MoveType = 0
			if motion.Walking {
				// DoFinalize owner->SetWalk(false)
				// (WaypointMovementGenerator.cpp:227) broadcasts
				// SET_RUN_MODE on the flip.
				motion.Walking = false
				syncCreatureMovementInfoFlag(motion, movementWalking, false)
				s.broadcastCreatureSplineMove(motion.Map, motion.InstanceID, motion.X, motion.Y, motion.GUID, protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE, motion.PhaseMask)
			}
			motion.PathOneShot = false
			motion.PathStarted = false
			motion.WaypointInterrupted = false
			// SmartAI::WaypointPathEnded (SmartAI.cpp:387-394): a
			// non-repeating path end fires WAYPOINT_ENDED for a
			// non-escorting creature; the escort end rides UpdatePath's
			// path-ended leg instead (see smartWaypointPathEnded).
			s.smartWaypointPathEnded(ctx, motion, last.Point, motion.PathID)
			return
		}
		point := motion.Points[motion.NextIdx]
		destX, destY, destZ = point.X, point.Y, point.Z
		waypointNodeID, waypointPathID = point.Point, motion.PathID
		// WaypointMovementGenerator.cpp:355-366: RUN/WALK call
		// init.SetWalk(false/true) — MoveSplineInit velocity selection
		// only (MoveSplineInit.h:147, MoveSplineInit.cpp:108), NOT the
		// persistent Unit::SetWalk flag; LAND/TAKEOFF set no walk leg
		// and inherit the persistent flag via the MoveSplineInit ctor.
		walk = point.MoveType == 0 || ((point.MoveType == 2 || point.MoveType == 3) && motion.Walking) // WAYPOINT_MOVE_TYPE_WALK (WaypointDefines.h:26); default RUN
		speed = creatureSplineVelocityExplicit(motion, walk)
		// WaypointMovementGenerator.cpp:353-359: LAND sets
		// SetAnimation(Ground) and TAKEOFF SetAnimation(Hover); the
		// tier rides the wire as the Animation spline flag + tier
		// byte (buildMonsterMove). WALK/RUN set no tier.
		if point.MoveType == 2 {
			animTier = animTierGround
		} else if point.MoveType == 3 {
			animTier = animTierHover
		}

		// WaypointMovementGenerator::StartMove (WaypointMovementGenerator.cpp):
		// "if (waypoint.orientation && waypoint.delay) init.SetFacing(waypoint.orientation)"
		// — the destination facing rides the spline's Final_Angle arm only when
		// BOTH are set; 0 orientation is the DB default meaning "no facing".
		// The logical orientation itself is set at arrival (see the arrival
		// block above), matching the C++ spline-end timing.
		if point.Orientation != 0 && point.Delay > 0 {
			facing, hasFacing = point.Orientation, true
		}
		motion.NextIdx = (motion.NextIdx + 1) % len(motion.Points)
		motion.PathStarted = true
		if speed < 0.001 {
			// MoveSplineInit::Launch -> MoveSplineInitArgs::Validate (MoveSpline.cpp:210):
			// velocity below 0.001 fails validation — no spline is launched and no
			// SMSG_MONSTER_MOVE is sent. The node index was already advanced above
			// (ComputeNextNode runs before Launch in WaypointMovementGenerator::StartMove);
			// the home-position refresh runs only while a spline is actually in motion
			// (WaypointMovementGenerator::DoUpdate), so it is skipped and the next tick
			// retries the following node.
			// WaypointStarted still fired: StartMove calls AI->WaypointStarted
			// (WaypointMovementGenerator.cpp:289,327) for the node it starts,
			// even when the launch itself validates out.
			s.smartWaypointStarted(ctx, motion, point.Point, motion.PathID)
			// StartMove signals unconditionally after Launch
			// (WaypointMovementGenerator.cpp:372), failed validation included.
			s.formationLeaderStartedMoving(ctx, motion, now)
			return
		}
		// WaypointMovementGenerator::DoUpdate (WaypointMovementGenerator.cpp:169-175):
		// while the spline is in motion, every update sets the home position
		// to the creature's current position ("set home position at place").
		// The transport guard (MOVEMENTFLAG_ONTRANSPORT with a trans GUID)
		// has no Go model — Go creatures never move on transports — so the
		// arm is unconditional. Go's model jumps to the leg destination at
		// launch, so the "current position" for the rest of the leg is the
		// destination: a creature that aggros mid-patrol and then evades
		// returns to where it was patrolling, not to its original spawn.
		// (RandomMovementGenerator carries no such arm. The orientation in
		// C++ SetHomePosition(x,y,z,o) carries the owner's CURRENT orientation
		// (WaypointMovementGenerator.cpp:297-300: o = owner->GetOrientation()),
		// so HomeO tracks it; the non-repeating-path end-of-path arm
		// (WaypointMovementGenerator.cpp:297-309) runs at the top of
		// this branch, keyed on PathOneShot + PathStarted + NextIdx==0.
		motion.HomeX, motion.HomeY, motion.HomeZ = destX, destY, destZ
		motion.HomeO = motion.Orientation
	} else if motion.MoveType == 1 {
		// RandomMovementGenerator::DoUpdate (RandomMovementGenerator.cpp:215-216):
		// a pending speed update re-paths immediately while the wander leg is still
		// in flight (repathCreatureSpeedPendingIfDue); the launch below is the timer
		// arm, which only fires once the spline has landed.
		if s.launchCreatureRandomLeg(ctx, motion, now) {
			motion.RandomSpeedUpdatePending = false
		}
		return
	} else {
		// MoveType 0 is IDLE_MOTION_TYPE (MovementDefines.h:28): Creature::Initialize
		// (Creature.cpp:543-545) demotes RANDOM to IDLE when wander_distance is 0,
		// and IDLE never wanders.
		return
	}
	// Spline.cpp:152-156: SegLengthLinear is 3D Euclidean — the leg
	// duration covers the vertical component too (flying patrols, cliff
	// ramps), not just the 2D projection.
	fromX, fromY, fromZ := creatureSplinePosition(motion, now)
	moveDist := distance3D(fromX, fromY, fromZ, destX, destY, destZ)
	if moveDist < 0.5 {
		// MoveSpline.cpp:145-149 launches even a degenerate spline (1ms)
		// and WaypointMovementGenerator::OnArrived fires normally
		// (WaypointMovementGenerator.cpp:238-262): the arrival event, node
		// facing, and node delay all still apply. NextIdx was already
		// advanced above, so the atomic-spline model synthesizes the
		// arrival directly instead of silently dropping the node.
		if motion.MoveType == 2 {
			// Unit::InterruptMovementBasedAuras (Unit.cpp:562-570):
			// even this sub-0.5-unit snap relocates past the 0.001
			// threshold, so the strip runs here like the direct leg.
			motion.X, motion.Y, motion.Z = destX, destY, destZ
			motion.HomeX, motion.HomeY, motion.HomeZ = destX, destY, destZ
			motion.Moving = false
			s.interruptCreatureMovementBasedAuras(motion, false, unitRelocated(fromX, fromY, fromZ, destX, destY, destZ), motion.VehicleGUID != 0)
			// The degenerate leg still starts the node (StartMove
			// fires WaypointStarted ahead of the immediate arrival),
			// so the start event precedes the arrival here as in C++.
			s.smartWaypointStarted(ctx, motion, waypointNodeID, waypointPathID)
			s.formationLeaderStartedMoving(ctx, motion, now)
			s.waypointNodeArrival(ctx, motion, now)
		}
		return
	}
	// WaypointMovementGenerator::StartMove (WaypointMovementGenerator.cpp:345):
	// init.MoveTo runs CalculatePath with the MoveTo default generatePath=true
	// (MoveSplineInit.cpp:245-256), falling back to the straight-line leg
	// below on failure or PATHFIND_NOPATH — MoveTo rejects only NOPATH, so
	// SHORTCUT and FARFROMPOLY paths still launch, and no path-length limit
	// applies (the random leg's 30.0 is Random-specific). LAND/TAKEOFF nodes
	// keep the direct leg: their animation tier has no poly-launch carrier.
	// The poly launch stamps no script type, so the prologue landing gate
	// still finalizes the leg like WaypointMovementGenerator::OnArrived.
	if animTier == animTierNone {
		path := NewPathGenerator(s, newCreaturePathSource(s, motion))
		if ok := path.CalculatePath(destX, destY, destZ, false); ok && path.PathType()&pathfindNopath == 0 {
			if points := path.PathPoints(); len(points) >= 2 {
				end := points[len(points)-1]
				heading := float32(math.Atan2(float64(end.Y-fromY), float64(end.X-fromX)))
				if s.launchCreaturePolySpline(motion, points, walk, 0, facing, hasFacing, speed, now, 0) {
					motion.MoveHeading = heading
					motion.WaitUntil = motion.MoveEnds.Add(wait)
					// WaypointMovementGenerator::StartMove
					// (WaypointMovementGenerator.cpp:289,327): the node
					// launch fires AI->WaypointStarted(node id, path id)
					// ahead of the leg.
					s.smartWaypointStarted(ctx, motion, waypointNodeID, waypointPathID)
					s.formationLeaderStartedMoving(ctx, motion, now)
					return
				}
			}
		}
	}
	// The leg's travel heading and speed are recorded for the formation slot
	// predictor (FormationMovementGenerator's relativeAngle and the 1.65s
	// catchup): the atomic-spline model jumps to the destination at launch,
	// so the heading would otherwise be lost.
	motion.MoveHeading = float32(math.Atan2(float64(destY-fromY), float64(destX-fromX)))
	motion.ScriptMoveExplicitSpeed = 0
	oldOrientation := motion.Orientation
	onVehicle := motion.VehicleGUID != 0
	_, _, _, duration := stampCreatureDirectSpline(motion, destX, destY, destZ, speed, now)
	s.broadcastMonsterMoveFlagsInInstance(motion.Map, motion.InstanceID, motion.GUID, fromX, fromY, fromZ, destX, destY, destZ, duration, walk, facing, hasFacing, motion.PhaseMask, motion.TransportGUID, false, animTier, false)
	motion.WaitUntil = motion.MoveEnds.Add(wait)
	// The direct leg has no poly launch to ride, so the strip runs
	// here — same thresholds as launchCreaturePolySpline.
	turned := hasFacing && unitTurned(oldOrientation, facing)
	relocated := unitRelocated(fromX, fromY, fromZ, destX, destY, destZ)
	s.interruptCreatureMovementBasedAuras(motion, turned, relocated, onVehicle)
	// WaypointMovementGenerator::StartMove
	// (WaypointMovementGenerator.cpp:289,327): the direct-leg launch
	// fires AI->WaypointStarted(node id, path id) like the poly leg.
	s.smartWaypointStarted(ctx, motion, waypointNodeID, waypointPathID)
	// Creature::SignalFormationMovement (Creature.cpp:362-369) via
	// CreatureGroup::LeaderStartedMoving (CreatureGroups.cpp:280-295): a
	// leader launching an idle-path leg pulls FLAG_IDLE_IN_FORMATION members
	// into formation movement. PointMovementGenerator's two signal sites
	// ride launchCreatureScriptSplineSpeed's point arm.
	s.formationLeaderStartedMoving(ctx, motion, now)
}

// noGrayAggroBlocked ports Creature::CheckNoGrayAggroConfig
// (Creature.cpp:2000-2013): a creature never starts an attack on a player
// whose level renders it gray (mob_level <= GetGrayLevel(player_level),
// the XP_GRAY fallthrough of Formulas::XP::GetColorCode) when the
// NoGrayAggro.Above/Below custom switches say so — vacuous when both are 0
// (the default). The OnColorCodeCalculation script hook has no Go model.
func noGrayAggroBlocked(playerLevel, creatureLevel uint32, above, below uint32) bool {
	if creatureLevel > grayLevel(playerLevel) {
		return false
	}
	if above == 0 && below == 0 {
		return false
	}
	return playerLevel <= below || (playerLevel >= above && above > 0)
}

// canCreatureStartAttack mirrors the range arms of Creature::CanStartAttack
// (Creature.cpp:1960-2004): the non-flyer Z check (CREATURE_Z_ATTACK_RANGE,
// Creature.h:57, plus m_CombatDistance via the zAttackRange argument)
// and the GetAttackDistance distance check (C++ also adds
// m_CombatDistance there). The civilian, immunity, and
// _IsTargetAcceptable arms live in the aggro scan's guard and its audit
// note above; the gray-aggro arm (CheckNoGrayAggroConfig) is wired in the
// scan guard before the LOS check, matching the C++ position ahead of
// IsWithinLOSInMap.
// spellMaxRangeHostile is spell[0]'s DBC hostile max range (RangeMax[0],
// SpellInfo::GetMaxRange(false), SpellInfo.cpp:3061-3075) — the raw
// m_CombatDistance value both the TurretAI and ArcherAI ctors store.
// combatDistanceSpellRange mirrors that m_CombatDistance arm of the
// TurretAI constructor (CombatAI.cpp:239-242) and the identical ArcherAI
// constructor (CombatAI.cpp:185-197): spell[0]'s max range, expressed in
// the same contactDist-relative terms as the combat tick's spell band
// (spellMaxDist = contactDist + MaxHostile).
func spellMaxRangeHostile(s *Server, motion *creatureMotion) float32 {
	if s == nil || s.Data == nil || motion == nil || len(motion.Spells) == 0 {
		return 0
	}
	if spellInfo, found, err := s.Data.Spell(motion.Spells[0]); err == nil && found {
		if spellRange, rangeFound, rangeErr := s.Data.SpellRange(spellInfo.RangeIndex); rangeErr == nil && rangeFound {
			return spellRange.MaxHostile
		}
	}
	return 0
}

func combatDistanceSpellRange(s *Server, motion *creatureMotion) float32 {
	if s == nil || s.Data == nil || motion == nil || len(motion.Spells) == 0 {
		return 0
	}
	cReach := motion.CombatReach
	if cReach <= 0 {
		cReach = 1.5
	}
	return float32(calcMeleeRange(cReach, 1.5)) + spellMaxRangeHostile(s, motion)
}

// archerSpellBand returns spell[0]'s DBC range band for ArcherAI
// (CombatAI.cpp:185-197): _minimumRange is the spell's hostile min
// range, falling back to MELEE_RANGE (1.0, ObjectDefines.h:43:
// NOMINAL_MELEE_RANGE 5 minus twice MIN_MELEE_REACH 2) when the min
// range is 0, and m_CombatDistance is the hostile max range. ok is
// false when no DBC range row resolves or the max range is 0, in which
// case callers keep the generic behavior.
// archerVictimFlying is Unit::IsFlying (Unit.h:1644) for the combat tick's
// player victim: the session's last client movement packet carries FLYING
// or DISABLE_GRAVITY, the same twin player:IsFlying uses (lua_player.go).
func (s *Server) archerVictimFlying(target *playerPos) bool {
	if target == nil {
		return false
	}
	if target.Sess == nil {
		if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil {
			return vm.CanFly || vm.Flying
		}
		return false
	}
	if mi, ok := target.Sess.lastMovementInfoSnapshot(); ok {
		return mi.Flags&(movementFlying|movementDisableGravity) != 0
	}
	return false
}

// turretSpellBand returns spell[0]'s DBC range band for TurretAI
// (CombatAI.cpp:239-242): _minimumRange is the spell's hostile min range
// with NO fallback — unlike ArcherAI, the turret ctor does not default a
// zero min to MELEE_RANGE — and m_CombatDistance is the hostile max range.
func (s *Server) turretSpellBand(motion *creatureMotion) (minRange, maxRange float32, ok bool) {
	if s == nil || s.Data == nil || motion == nil || len(motion.Spells) == 0 {
		return 0, 0, false
	}
	spellInfo, found, err := s.Data.Spell(motion.Spells[0])
	if err != nil || !found {
		return 0, 0, false
	}
	rangeEntry, rangeFound, rangeErr := s.Data.SpellRange(spellInfo.RangeIndex)
	if rangeErr != nil || !rangeFound {
		return 0, 0, false
	}
	return rangeEntry.MinHostile, rangeEntry.MaxHostile, rangeEntry.MaxHostile > 0
}

// turretCanAIAttack is TurretAI::CanAIAttack (CombatAI.cpp:245-251):
// IsWithinCombatRange(who, m_CombatDistance) and NOT (minimumRange set
// and IsWithinCombatRange(who, minimumRange)) — 3D distance against the
// band plus both combat reaches (Unit.cpp:583). True for every other AI
// (ArcherAI has no override; the UnitAI default is true) and whenever
// the DBC band does not resolve, keeping the generic behavior.
func (s *Server) turretCanAIAttack(motion *creatureMotion, target playerPos, dist3D float32) bool {
	if motion == nil || motion.AIName != "TurretAI" {
		return true
	}
	minRange, maxRange, ok := s.turretSpellBand(motion)
	if !ok {
		return true
	}
	cReach := motion.CombatReach
	if cReach <= 0 {
		cReach = 1.5
	}
	victimReach := float32(1.5)
	if target.Sess != nil && target.Sess.player != nil && target.Sess.player.CombatReach > 0 {
		victimReach = target.Sess.player.CombatReach
	} else if vm := s.findCreatureMotion(target.Map, target.InstanceID, target.GUID); vm != nil && vm.CombatReach > 0 {
		victimReach = vm.CombatReach
	}
	if dist3D >= maxRange+cReach+victimReach {
		return false
	}
	return !(minRange > 0 && dist3D < minRange+cReach+victimReach)
}

// casterAttackDistance is CasterAI::_attackDistance (CombatAI.cpp:121-130):
// the smallest AICOND_COMBAT template spell's AISpellInfo maxRange
// (GetMaxRange(false) * 3/4, UnitAI.cpp:231), starting from 30; an
// untouched 30 collapses to MELEE_RANGE (1.0, ObjectDefines.h:43). A
// spell whose DBC range row does not resolve reads MaxHostile 0, the
// SpellInfo::GetMaxRange no-RangeEntry twin. ok is false only when the
// DBC store itself is unavailable, in which case callers keep the
// generic melee chase.
func (s *Server) casterAttackDistance(motion *creatureMotion) (float32, bool) {
	if s == nil || s.Data == nil || motion == nil {
		return 0, false
	}
	dist := float32(30)
	for _, spellID := range motion.Spells {
		spellInfo, found, err := s.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		if s.aiSpellCondition(spellInfo) != aiSpellCondCombat {
			continue
		}
		maxHostile := float32(0)
		if rangeEntry, rangeFound, rangeErr := s.Data.SpellRange(spellInfo.RangeIndex); rangeErr == nil && rangeFound {
			maxHostile = rangeEntry.MaxHostile
		}
		if scaled := maxHostile * 3 / 4; dist > scaled {
			dist = scaled
		}
	}
	if dist == 30 {
		dist = 1
	}
	return dist, true
}

func (s *Server) archerSpellBand(motion *creatureMotion) (minRange, maxRange float32, ok bool) {
	if s == nil || s.Data == nil || motion == nil || len(motion.Spells) == 0 {
		return 0, 0, false
	}
	spellInfo, found, err := s.Data.Spell(motion.Spells[0])
	if err != nil || !found {
		return 0, 0, false
	}
	rangeEntry, rangeFound, rangeErr := s.Data.SpellRange(spellInfo.RangeIndex)
	if rangeErr != nil || !rangeFound {
		return 0, 0, false
	}
	minRange = rangeEntry.MinHostile
	if minRange == 0 {
		minRange = 1
	}
	return minRange, rangeEntry.MaxHostile, rangeEntry.MaxHostile > 0
}

// isVehicleAI reports whether the motion runs VehicleAI (CombatAI.cpp:268):
// an explicit AIName match, or — mirroring VehicleAI::Permissible
// (CombatAI.cpp:344-350, PERMIT_BASE_SPECIAL for IsVehicle creatures) — an
// unnamed, unscripted creature carrying a vehicle kit. A template ScriptName
// wins over the AIName: CreatureAISelector::SelectAI checks the scripted AI
// first (CreatureAISelector.cpp:90-94) and only then falls through to the
// AIName factory branch, so a scripted creature never runs VehicleAI even
// when its template also names it. Go entry-keyed Lua bindings without a
// template ScriptName are the residual gap: they supplement the generic tick
// rather than replacing it, so such an entry still counts as VehicleAI here.
func (s *Server) isVehicleAI(motion *creatureMotion) bool {
	if motion == nil {
		return false
	}
	if motion.ScriptName != "" {
		return false
	}
	if motion.AIName == "VehicleAI" {
		return true
	}
	if motion.AIName != "" {
		return false
	}
	return s != nil && s.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID) != nil
}

// stepVehicleAI bridges VehicleAI::UpdateAI (CombatAI.cpp:278-293): the
// 1s condition check, then the dismiss countdown. It runs on every step,
// even while mounted and out of combat, matching the C++ note that
// VehicleAI::UpdateAI runs while the vehicle is mounted. It returns true
// when the motion was despawned, so the caller stops the step.
func (s *Server) stepVehicleAI(ctx context.Context, motion *creatureMotion, now time.Time) bool {
	if s == nil || motion == nil || !s.isVehicleAI(motion) {
		return false
	}
	if !motion.VehicleCondKnown {
		motion.VehicleCondKnown = true
		motion.VehicleHasConditions = s.vehicleHasConditions(ctx, motion.Entry)
	}
	if motion.VehicleHasConditions && (motion.VehicleCondCheckAt.IsZero() || !now.Before(motion.VehicleCondCheckAt)) {
		motion.VehicleCondCheckAt = now.Add(time.Second)
		if kit := s.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID); kit != nil {
			for _, passengerGUID := range kit.seatedPassengerGUIDs() {
				passenger := s.findSessionByGUID(passengerGUID)
				if passenger == nil {
					continue
				}
				met, err := passenger.meetVehicleConditions(ctx, motion.Entry, motion.GUID)
				if err == nil && met {
					continue
				}
				passenger.exitVehicle(ctx)
				break
			}
		}
	}
	if motion.VehicleDismiss && !motion.VehicleDismissAt.IsZero() && !now.Before(motion.VehicleDismissAt) {
		s.despawnVehicleMotion(ctx, motion)
		return true
	}
	return false
}

func canCreatureStartAttack(motion *creatureMotion, target playerPos, distance, attackDistance, zAttackRange, targetReach float32) bool {
	// The Z arm compares GetDistanceZ (Object.cpp:1139-1145), |dz|
	// minus both combat reaches, against CREATURE_Z_ATTACK_RANGE +
	// m_CombatDistance (Creature.cpp:1974); zAttackRange carries the
	// latter sum, so both reaches widen the raw |dz| bound here.
	return motion != nil && (motion.CanFly || math.Abs(float64(target.Z-motion.Z)) <= float64(zAttackRange+motion.combatReachOrDefault()+targetReach)) && distance <= attackDistance
}

// creatureSightAccessiblePlaceOK is Unit::isInAccessiblePlaceFor
// (Unit.cpp:3268) for a sight-aggro scanner: a victim in water (the
// full-terrain twin, mapUnitIsInWater) needs scanner CanSwim, else CanWalk
// or CanFly. Shared by both sight scans and the CanStartAttack query.
func (s *Server) creatureSightAccessiblePlaceOK(caller *creatureMotion, victimX, victimY, victimZ float32) bool {
	if caller == nil {
		return false
	}
	if s.mapUnitIsInWater(caller.Map, victimX, victimY, victimZ) {
		return creatureCanSwimMotion(caller)
	}
	return creatureCanWalkMotion(caller) || creatureCanFlyMotion(caller)
}

// creatureSightHomeDistanceOK is the home-distance gate of
// Creature::CanCreatureAttack (Creature.cpp:2582-2608). The skips
// (dungeon map, recently-damaged or taunted non-world-boss) apply only
// when the caller has no player charmer/owner
// (!GetCharmerOrOwnerGUID().IsPlayer(), :2583) — a player-charmed or
// player-owned caller is always leash-checked, around its owner. With
// a resolvable charmer/owner the victim must sit within min(map
// visibility, 2*cell = 133.3333yd) plus the victim's and the owner's
// combat reaches of the OWNER (victim->IsWithinDist(unit, dist),
// :2595-2599, 3D, both radii via _IsWithinDist, Object.cpp:1147);
// an unresolvable owner falls to the home arm, where the reaches are
// the caller's and the victim's and flight measures 2D (:2601-2607).
// isWorldBoss is type_flags BOSS_MOB (Creature.cpp:2353), not rank;
// LastDamaged is stamped at the damage time (combat.go:1819), so
// recently-damaged is elapsed < 10s, the tick leash's reading — the
// old time.Now().Before(LastDamaged) test never fired, and the old
// Rank == 3 skip wrongly exempted every world boss from the distance
// check outright. Shared by both sight scans, the CanStartAttack
// query, and the threat-offline attack arms.
func (s *Server) creatureSightHomeDistanceOK(caller *creatureMotion, victimX, victimY, victimZ, victimReach float32) bool {
	if caller == nil {
		return false
	}
	// GetCharmerOrOwner (Unit.h:1175): charmer first, else owner.
	// IsPlayer is a GUID-type test (HighGuid::HIGHGUID_PLAYER, zero
	// high word — procActorIsPlayerGUID), not session resolvability:
	// a logged-out player owner is still a player GUID, so the skips
	// below still do not apply to its creature.
	ownerGUID := caller.CharmerGUID
	if ownerGUID == 0 {
		ownerGUID = caller.OwnerGUID
	}
	ownerIsPlayer := procActorIsPlayerGUID(ownerGUID)
	// The dungeon / recently-damaged / taunt skips live inside the
	// !IsPlayer() gate (Creature.cpp:2583-2592): a player-owned caller
	// never skips, it leashes around its owner below.
	if !ownerIsPlayer {
		dungeon := false
		if s.Data != nil {
			if entry, found, err := s.Data.Map(caller.Map); err == nil && found && entry.IsDungeon() {
				dungeon = true
			}
		}
		if dungeon {
			return true
		}
		worldBoss := caller.TypeFlags&creatureTypeFlagBossMob != 0 && !motionIsPet(caller)
		recentlyDamaged := !caller.LastDamaged.IsZero() && time.Since(caller.LastDamaged) < 10*time.Second
		taunted := s.creatureHasAuraType(creatureAuraKeyForMotion(caller), spellAuraModTaunt)
		if !worldBoss && (recentlyDamaged || taunted) {
			return true
		}
	}
	// dist = min(GetVisibilityRange(), SIZE_OF_GRID_CELL*2)
	// (Creature.cpp:2593): the range is per map type (continents /
	// instances / BG-arenas, Map.cpp:311/3823/4326), capped at
	// 2*66.6667 = 133.3333.
	limit := float32(s.visibilityRangeForMap(caller.Map))
	if limit > 133.3333 {
		limit = 133.3333
	}
	if victimReach <= 0 {
		victimReach = 1.5
	}
	// Charmer/owner arm (Creature.cpp:2595-2599): the victim must be
	// within dist of the owner — 3D, both radii (the victim's and the
	// owner's). A player owner resolves through its session; a creature
	// owner through the motion map; an unresolvable owner falls through
	// to the home arm, as C++ does when GetCharmerOrOwner() is null.
	if ownerGUID != 0 {
		if sess := s.findSessionByGUID(ownerGUID); sess != nil && sess.player != nil {
			ownerReach := sess.player.CombatReach
			if ownerReach <= 0 {
				ownerReach = 1.5
			}
			return float32(distance3D(victimX, victimY, victimZ, sess.player.X, sess.player.Y, sess.player.Z)) <= limit+victimReach+ownerReach
		}
		if owner := s.findCreatureMotion(caller.Map, caller.InstanceID, ownerGUID); owner != nil {
			s.motionMu.Lock()
			ox, oy, oz, ownerReach := owner.X, owner.Y, owner.Z, owner.CombatReach
			s.motionMu.Unlock()
			if ownerReach <= 0 {
				ownerReach = 1.5
			}
			return float32(distance3D(victimX, victimY, victimZ, ox, oy, oz)) <= limit+victimReach+ownerReach
		}
	}
	// Home arm (Creature.cpp:2601-2607): dist plus the caller's and the
	// victim's reaches; flight measures 2D.
	limit += caller.combatReachOrDefault() + victimReach
	var homeDist float32
	// IsFlightAllowed is the movement template's Flight != None
	// (CreatureData.h:128), which is exactly motion.CanFly
	// (combat.go loadCreatureStats) — a live Flying flag on a
	// ground-template creature still measures 3D.
	if caller.CanFly {
		homeDist = float32(math.Hypot(float64(victimX-caller.HomeX), float64(victimY-caller.HomeY)))
	} else {
		homeDist = float32(distance3D(victimX, victimY, victimZ, caller.HomeX, caller.HomeY, caller.HomeZ))
	}
	return homeDist <= limit
}

// creatureSightVictimBlocked is the victim-side valid-target filter of
// the creature-victim sight scan: non-combat pets are never attacked
// (CanStartAttack, Creature.cpp:1971-1973, CREATURE_TYPE_NON_COMBAT_PET
// = 12, SharedDefines.h:2672), and IsValidAttackTarget's no-spell flag set (Object.cpp:2930-3010:
// NOT_SELECTABLE, NON_ATTACKABLE, TAXI_FLIGHT, NOT_ATTACKABLE_1/2)
// plus its four immune pairings reject the victim. The player-victim twin
// is playerSightVictimBlocked below.
func creatureSightVictimBlocked(scanner, victim *creatureMotion) bool {
	if scanner == nil || victim == nil {
		return true
	}
	if victim.CreatureType == 12 {
		return true
	}
	if victim.UnitFlags&(unitFlagNotSelectable|unitFlagNonAttackable|unitFlagTaxiFlight|unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 {
		return true
	}
	scannerPC := scanner.UnitFlags&unitFlagPlayerControlled != 0
	victimPC := victim.UnitFlags&unitFlagPlayerControlled != 0
	if !scannerPC && victim.UnitFlags&unitFlagImmuneToNPC != 0 {
		return true
	}
	if !victimPC && scanner.UnitFlags&unitFlagImmuneToNPC != 0 {
		return true
	}
	if scannerPC && victim.UnitFlags&unitFlagImmuneToPC != 0 {
		return true
	}
	if victimPC && scanner.UnitFlags&unitFlagImmuneToPC != 0 {
		return true
	}
	return false
}

// creatureSightInvisibilityBlocked is the CanDetect invisibility leg
// (Object.cpp:1664-1686, 1688-1717) for a sight-scan scanner against a
// player victim, in C++ order: the GuardAI CanSeeAlways bypass
// (Creature.cpp:1952, CanAlwaysSee rides CanSeeOrDetect at
// Object.cpp:1581) and the stalked IsAlwaysDetectableFor arm
// (Unit.cpp:8640-8647) both precede the per-type invisibility/detect
// sums (wildCreatureCanDetectInvisibilityOfPlayer). A blocked victim
// never reaches the stealth check or the alert arm: C++ evaluates
// invisibility before stealth in CanDetect regardless of checkAlert,
// so an undetected invisible player triggers no TriggerAlert either.
// A controlled scanner judges through its charmer-or-owner
// (Object.cpp:1664-1686): the guard bypass stays scanner-side, but the
// stalked arm and the detect sums ride the resolved seer (canDetectSeerFor).
func (s *Server) creatureSightInvisibilityBlocked(motion *creatureMotion, ts *session) bool {
	if motion == nil || ts == nil || ts.player == nil {
		return false
	}
	if guardCanSeeAlways(motion, ts.playerGUID) {
		return false
	}
	seer := s.canDetectSeerFor(motion)
	if seer.guid != 0 && ts.hasStalkedAuraFrom(seer.guid) {
		return false
	}
	return !s.seerCanDetectInvisibilityOfPlayer(seer, ts)
}

// creatureSightlessScanner is the UNIT_STATE_SIGHTLESS scanner gate of
// CreatureUnitRelocationWorker (GridNotifiers.cpp:133): SIGHTLESS =
// LOST_CONTROL | EVADE (Unit.h:254). The EVADE half rides the section-2
// early return, so this covers the LOST_CONTROL half: Confused,
// Fleeing/FleeingUntil, and Possessed ride live motion fields, the
// confuse/stun/fear aura store (creatureHasControlLossAura) covers
// stunned scanners, which have no motion field, and JUMPING rides the
// MoveJump spline window (JumpUntil, set only by
// launchCreatureJumpSpline). CHARGING stays a documented gap: the
// spell-charge effect walks a poly path when one builds and snaps to the
// destination otherwise (creatureEffectChargePrepath /
// creatureEffectCharge); the Lua MoveCharge bridge exists
// but launches a plain script spline, and the tick-head Moving gate
// returns while it is in flight, so a creature scanner never spans a
// charge window in Go.
func (s *Server) creatureSightlessScanner(motion *creatureMotion, now time.Time) bool {
	if motion == nil {
		return false
	}
	if motion.Confused || motion.Fleeing || now.Before(motion.FleeingUntil) || motion.Possessed || now.Before(motion.JumpUntil) {
		return true
	}
	return s.creatureHasControlLossAura(creatureAuraKeyForMotion(motion))
}

// playerSightVictimBlocked is the player-victim twin of
// creatureSightVictimBlocked: WorldObject::IsValidAttackTarget's no-spell
// flag set (Object.cpp:2930-3010: NOT_SELECTABLE, NON_ATTACKABLE,
// TAXI_FLIGHT, NOT_ATTACKABLE_1/2) plus its four immune pairings,
// reached via Creature::CanCreatureAttack (Creature.cpp:2565) from
// CanStartAttack. Player victims carry live flag state on this path
// (state.UnitFlags, script-writable via the player SetFlag bridge and
// engine-written for NOT_ATTACKABLE_1/NON_ATTACKABLE_2 at spells.go),
// and players carry UNIT_FLAG_PLAYER_CONTROLLED from load
// (Player.cpp:2974), cleared only by a ModFaction aura. The non-combat
// pet leg has no player equivalent; dead/GM ride the loop gate, and
// the victimPC && scanner-IMMUNE_TO_PC pairing overlaps
// creatureCombatDisabled's scanner-side IMMUNE_TO_PC term.
func playerSightVictimBlocked(scanner *creatureMotion, victimFlags uint32, victimPC bool) bool {
	if scanner == nil {
		return true
	}
	if victimFlags&(unitFlagNotSelectable|unitFlagNonAttackable|unitFlagTaxiFlight|unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 {
		return true
	}
	scannerPC := scanner.UnitFlags&unitFlagPlayerControlled != 0
	if !scannerPC && victimFlags&unitFlagImmuneToNPC != 0 {
		return true
	}
	if !victimPC && scanner.UnitFlags&unitFlagImmuneToNPC != 0 {
		return true
	}
	if scannerPC && victimFlags&unitFlagImmuneToPC != 0 {
		return true
	}
	if victimPC && scanner.UnitFlags&unitFlagImmuneToPC != 0 {
		return true
	}
	return false
}

// npcEffectCanScale mirrors the canEffectScale switches in
// SpellEffectInfo::CalcValue (SpellInfo.cpp:466-504): the effect type or the
// applied aura must be one whose value scales with the NPC caster's level.
func npcEffectCanScale(effect wotlk.SpellEffect) bool {
	switch effect.Effect {
	case 2, 3, 8, 9, 10, 58, 62, 77, 121, 141, 142, 148:
		// SPELL_EFFECT_SCHOOL_DAMAGE, DUMMY, POWER_DRAIN, HEALTH_LEECH,
		// HEAL, WEAPON_DAMAGE, POWER_BURN, SCRIPT_EFFECT,
		// NORMALIZED_WEAPON_DMG, FORCE_CAST_WITH_VALUE,
		// TRIGGER_SPELL_WITH_VALUE, TRIGGER_MISSILE_SPELL_WITH_VALUE
		return true
	}
	switch effect.Aura {
	case 3, 4, 8, 15, 43, 53, 64, 69, 227:
		// SPELL_AURA_PERIODIC_DAMAGE, DUMMY, PERIODIC_HEAL, DAMAGE_SHIELD,
		// PROC_TRIGGER_DAMAGE, PERIODIC_LEECH, PERIODIC_MANA_LEECH,
		// SCHOOL_ABSORB, PERIODIC_TRIGGER_SPELL_WITH_VALUE
		return true
	}
	return false
}

// npcEffectValueScale mirrors the level-scaling term of
// SpellEffectInfo::CalcValue (SpellInfo.cpp:459-511): for a cast by a unit
// not controlled by a player, when the spell's SpellLevel is nonzero and
// differs from the caster's level, the effect carries no per-level points,
// the spell has SPELL_ATTR0_LEVEL_DAMAGE_CALCULATION, and the effect is
// scale-capable, the value is multiplied by
// GtNPCManaCostScaler[casterLevel-1] / GtNPCManaCostScaler[spellLevel-1].
// Returns 1.0 when any gate fails or a DBC lookup misses (C++ requires both
// lookups to succeed before scaling).
func (s *Server) npcEffectValueScale(spell wotlk.Spell, effect wotlk.SpellEffect, casterLevel uint32, controlledByPlayer bool) float64 {
	if controlledByPlayer || casterLevel == 0 || spell.SpellLevel == 0 || spell.SpellLevel == casterLevel || effect.RealPointsPerLevel != 0 {
		return 1
	}
	if spell.Attributes&spellAttr0LevelDamageCalculation == 0 {
		return 1
	}
	if !npcEffectCanScale(effect) {
		return 1
	}
	if s == nil || s.Data == nil {
		return 1
	}
	spellScaler, okSpell, _ := s.Data.GtNPCManaCostScaler(spell.SpellLevel)
	casterScaler, okCaster, _ := s.Data.GtNPCManaCostScaler(casterLevel)
	if !okSpell || !okCaster || spellScaler == 0 {
		return 1
	}
	return float64(casterScaler) / float64(spellScaler)
}

// scaledEffectValue folds the CalcValue level-scaling term into a
// creature-cast effect value: the npcEffectValueScale ratio, or the
// value unchanged when the term does not apply (player-controlled
// caster, matching spell level, per-level points, non-scaling effect,
// or a missing DBC row).
func (s *Server) scaledEffectValue(spell wotlk.Spell, effect wotlk.SpellEffect, casterLevel uint32, controlledByPlayer bool, value int32) int32 {
	if scale := s.npcEffectValueScale(spell, effect, casterLevel, controlledByPlayer); scale != 1 {
		return int32(float64(value) * scale)
	}
	return value
}

func creatureSpellDamage(ctx context.Context, s *Server, spell wotlk.Spell, casterLevel uint32, controlledByPlayer bool, overrides map[int]int32, m *creatureMotion) (uint32, uint32, bool) {
	damage, _, leechDamage, found := creatureSpellDamageComponents(ctx, s, spell, casterLevel, controlledByPlayer, overrides, m)
	return damage, leechDamage, found
}

// creatureSpellDamageComponents is creatureSpellDamage with the
// weapon-damage component reported separately: C++ funnels the
// school/leech effects through SpellDamageBonusDone/Taken and the
// weapon effects through MeleeDamageBonusDone/Taken
// (SpellEffects.cpp:322 vs :3171), merging only into m_damage, so
// the done/taken call sites need the split. Returns (total,
// weaponComponent, leechComponent, found).
func creatureSpellDamageComponents(ctx context.Context, s *Server, spell wotlk.Spell, casterLevel uint32, controlledByPlayer bool, overrides map[int]int32, m *creatureMotion) (uint32, uint32, uint32, bool) {
	var damage, leechDamage, weaponDamage uint32
	found := false
	// Spell::EffectWeaponDmg (SpellEffects.cpp:3171-3469) accumulation:
	// fixedBonus sums the 58/17/121 CalcValues, pctMod compounds the 31
	// CalcValues; the Unit::CalculateDamage weapon base rolls once below.
	// The old code summed only the CalcValues, so every creature-cast
	// weapon-damage spell — Mandokir 15284/16856/24407, Nefarian 20691,
	// Moroes 9080, Kurinnaxx 25814 — dealt the flat bonus with no weapon
	// damage at all.
	var fixedBonus int32
	pctMod := 1.0
	hasWeapon := false
	for i, effect := range spell.Effects {
		switch effect.Effect {
		case spellEffectSchoolDamage, spellEffectHealthLeech:
			// C++ owner: EffectSchoolDMG (SpellEffectsHandlers 2).
			// Effect 87 (SPELL_EFFECT_GAMEOBJECT_DAMAGE) was wrongly
			// grouped here — EffectGameObjectDamage
			// (SpellEffects.cpp:5424) requires gameObjTarget and never
			// damages units.
			// EffectHealthLeech (handler 9,
			// SpellEffects.cpp:1513-1553) belongs here too: HandleEffects
			// resets damage = CalculateDamage(i) per effect (Spell.cpp:
			// 5165) and the leech handler folds its own damage into the
			// shared m_damage, so a leech-only spell's damage IS the
			// leech CalcValue and a mixed spell deals school + leech.
			// Without this case a pure-leech creature spell dealt and
			// healed nothing (found=false early-returns the damage arms).
			// The leech share is returned separately: the heal basis is
			// the leech effect's own damage actually lost
			// (SpellEffects.cpp:1539-1540), not the combined total —
			// leechHealBasis scales each site's post-mitigation damage
			// by this share, exact (share 1) for leech-only spells.
			found = true
			value := effect.CalcValueForLevel(spell, casterLevel)
			// A launch-target rewrite replaces the effect's CalcValue
			// for this target (SetEffectValue wrote the full effect
			// value, DBC base included), then takes the same NPC
			// scaling the DBC value would have taken.
			if overrides != nil {
				if rewritten, ok := overrides[i]; ok {
					value = rewritten
				}
			}
			if value > 0 {
				scale := float64(1)
				if s != nil {
					scale = s.npcEffectValueScale(spell, effect, casterLevel, controlledByPlayer)
				}
				scaled := uint32(float64(value) * scale)
				damage += scaled
				if effect.Effect == spellEffectHealthLeech {
					leechDamage += scaled
				}
			}
		case spellEffectWeaponDamage, spellEffectWeaponDamageNoschool, spellEffectNormalizedWeaponDmg:
			// Spell::EffectWeaponDmg fixed_bonus arm
			// (SpellEffects.cpp:3396-3405): the 58/17/121 CalcValues sum
			// into fixed_bonus, added to the weapon base in the sequence
			// pass below; the NPC scale rides each value like the school
			// arm above, so the flat part is unchanged from before.
			found = true
			hasWeapon = true
			value := effect.CalcValueForLevel(spell, casterLevel)
			if overrides != nil {
				if rewritten, ok := overrides[i]; ok {
					value = rewritten
				}
			}
			if value > 0 {
				scale := float64(1)
				if s != nil {
					scale = s.npcEffectValueScale(spell, effect, casterLevel, controlledByPlayer)
				}
				fixedBonus += int32(float64(value) * scale)
			}
		case spellEffectWeaponPercentDamage:
			// Spell::EffectWeaponDmg weaponDamagePercentMod arm
			// (SpellEffects.cpp:3406-3414): the 31 CalcValue compounds
			// the multiplier ApplyPct-style, raw like the player path —
			// it multiplies the weapon damage, it is not a flat value.
			found = true
			hasWeapon = true
			value := effect.CalcValueForLevel(spell, casterLevel)
			if overrides != nil {
				if rewritten, ok := overrides[i]; ok {
					value = rewritten
				}
			}
			if value > 0 {
				pctMod *= 1 + float64(value)/100
			}
		}
	}
	if hasWeapon {
		// addPctMods gate (SpellEffects.cpp:3424-3426): the
		// UNIT_MOD_DAMAGE_* TOTAL_PCT fold rides fixed_bonus and the
		// weapon base when the spell is physical-school without
		// ATTR6_LIMIT_PCT_DAMAGE_MODS; otherwise C++ defers the pct
		// legs to Unit::MeleeDamageBonusDone and CalculateDamage
		// re-derives without the fold (Unit.cpp:2334).
		addPctMods := spell.AttributesEx6&spellAttr6LimitPctDamageMods == 0 && spell.SchoolMask&spellSchoolMaskNormal != 0
		attType := spellWeaponAttackType(spell)
		if addPctMods && m != nil {
			// TOTAL_PCT on fixed_bonus (SpellEffects.cpp:3415-3431):
			// 79 NORMAL product, 122 + 0.5 on the off hand, and the
			// script mainhand multiplier.
			mult := s.creatureDamageDoneTotalPct(creatureAuraKeyForMotion(m), attType == protocol.OffAttack)
			if attType != protocol.OffAttack && m.DamageMainhandPct != 0 && m.DamageMainhandPct != 1.0 {
				mult *= m.DamageMainhandPct
			}
			fixedBonus = int32(float64(fixedBonus) * mult)
		}
		wd := int64(creatureWeaponDamageRoll(ctx, s, m, casterLevel, attType, addPctMods))
		// "Sequence is important" (SpellEffects.cpp:3440): each
		// 58/17/121 effect adds the total fixed_bonus, each 31 effect
		// multiplies by the compounded weaponDamagePercentMod.
		for _, effect := range spell.Effects {
			switch effect.Effect {
			case spellEffectWeaponDamage, spellEffectWeaponDamageNoschool, spellEffectNormalizedWeaponDmg:
				wd += int64(fixedBonus)
			case spellEffectWeaponPercentDamage:
				wd = int64(float64(wd) * pctMod)
			}
		}
		// Spell::EffectWeaponDmg rogue dagger arm, npcbot leg
		// (SpellEffects.cpp:3246-3252): a bot caster whose equip in
		// the attack slot (GetBotEquips(m_attackType),
		// Creature.cpp:3790) is a dagger deals 50% more weapon
		// damage (totalDamagePercentMod *= 1.5, applied to the
		// fixed-bonus-inclusive total at :3456).
		if wd > 0 && s != nil && m != nil && spell.SpellFamilyName == spellFamilyRogue &&
			(spell.SpellFamilyFlags[1]&0x40000 != 0 || spell.SpellFamilyFlags[0]&0x6000000 != 0) {
			if entry := s.botEquipEntry(m, int(attType)); entry != 0 {
				if info := s.getItemCombatSpellInfo(ctx, entry); info != nil &&
					info.class == itemClassWeapon && info.subclass == itemSubclassWeaponDagger {
					wd = wd * 3 / 2
				}
			}
		}
		if wd < 0 {
			wd = 0
		}
		damage += uint32(wd)
		weaponDamage = uint32(wd)
	}
	return damage, weaponDamage, leechDamage, found
}

// creatureWeaponDamageRoll mirrors Unit::CalculateDamage (Unit.cpp:2334)
// on the non-normalized path for a creature caster: urand over the folded
// UNIT_FIELD_MINDAMAGE/MAXDAMAGE range — Go's motion.Min/MaxDamage, the
// same roll the melee swing uses (executeCreatureMeleeSwing), with the
// same level-based fallback when the template range is unset. The
// TOTAL_PCT fold (79 NORMAL + 122/0.5 off hand + script mainhand pct)
// rides when addPctMods holds; without it C++ re-derives the base
// without the fold (Unit::CalculateDamage, Unit.cpp:2334) and
// MeleeDamageBonusDone's non-NORMAL 79 leg covers the pct downstream.
// Flat 13 TOTAL_VALUE rides either way. The normalized re-derivation
// (Creature::CalculateMinMaxDamage, StatSystem.cpp:1075) collapses to the
// same roll for creatures: GetAPMultiplier returns attackTime/1000 for
// non-players regardless of normalized, and BaseVariance has no Go model
// (template default 1.0).
func creatureWeaponDamageRoll(ctx context.Context, s *Server, m *creatureMotion, casterLevel uint32, attType protocol.WeaponAttackType, addPctMods bool) uint32 {
	if m == nil {
		return 0
	}
	// Creature::CalculateMinMaxDamage (StatSystem.cpp:1104-1109):
	// OFF_ATTACK without haveOffhandWeapon (CREATURE_FLAG_EXTRA_
	// USE_OFFHAND_ATTACK for non-players, Unit.cpp:489-495) is 0/0.
	if attType == protocol.OffAttack && !m.canDualWield() {
		return 0
	}
	var lo, hi float64
	if m.MinDamage > 0 && m.MaxDamage >= m.MinDamage {
		lo, hi = float64(m.MinDamage), float64(m.MaxDamage)
	} else {
		lvl := float64(casterLevel)
		if lvl < 1 {
			lvl = 1
		}
		attSpeed := float64(m.AttackTime) / 1000.0
		if attSpeed <= 0 {
			attSpeed = 2.0
		}
		lo = lvl * 0.75 * attSpeed
		hi = lvl * 1.25 * attSpeed
		if lo < 1 {
			lo = 1
		}
		if hi < lo {
			hi = lo + 1
		}
	}
	// Creature::CalculateMinMaxDamage's npcbot ammo arm
	// (StatSystem.cpp:1154-1159): a ranged weapon range gains
	// GetCreatureAmmoDPS (Creature.cpp:3730) * attack speed on both
	// ends, inside the flat/pct folds below.
	if attType == protocol.RangedAttack && s != nil {
		if ammo := s.creatureAmmoDPS(ctx, m); ammo != 0 {
			attSpeed := float64(m.RangedAttackTime) / 1000.0
			if attSpeed <= 0 {
				attSpeed = float64(m.AttackTime) / 1000.0
			}
			if attSpeed <= 0 {
				attSpeed = 2.0
			}
			lo += ammo * attSpeed
			hi += ammo * attSpeed
		}
	}
	// Creature::CalculateMinMaxDamage (StatSystem.cpp:1075-1160):
	// ((weapon + AP base) + TOTAL_VALUE flat 13) * TOTAL_PCT. The AP
	// base rides the motion range already (template damage); flat 13
	// lands regardless of addPctMods, TOTAL_PCT only with it.
	if s != nil {
		flat := float64(s.creatureAuraDamageDoneFlat(creatureAuraKeyForMotion(m)))
		lo += flat
		hi += flat
	}
	if addPctMods {
		mult := 1.0
		if s != nil {
			mult = s.creatureDamageDoneTotalPct(creatureAuraKeyForMotion(m), attType == protocol.OffAttack)
		} else if attType == protocol.OffAttack {
			mult = 0.5
		}
		if attType != protocol.OffAttack && m.DamageMainhandPct != 0 && m.DamageMainhandPct != 1.0 {
			mult *= m.DamageMainhandPct
		}
		lo *= mult
		hi *= mult
	}
	if lo < 0 {
		lo = 0
	}
	if hi < lo {
		hi = lo
	}
	roll := lo
	if hi > lo {
		// Unit::CalculateDamage (Unit.cpp:2383): discrete urand over
		// the truncated [uint32(min), uint32(max)] range.
		loI, hiI := uint32(lo), uint32(hi)
		if hiI > loI {
			roll = float64(loI + uint32(rand.Intn(int(hiI-loI)+1)))
		}
	}
	if roll < 0 {
		roll = 0
	}
	return uint32(roll)
}

// leechHealBasis scales a post-mitigation damage total down to the leech
// effect's share of it (Spell::EffectHealthLeech, SpellEffects.cpp:1513-1553:
// the caster heals for the leech effect's own damage actually lost, times
// CalcValueMultiplier — not the whole spell's). C++ mitigates each effect's
// damage separately through the same school's legs (Spell.cpp:5165 resets
// damage = CalculateDamage(i) per effect), while Go runs one combined
// pipeline, so the leech share of the combined base is the faithful basis
// inside this model. Overkill is excluded via the victim-health cap.
func leechHealBasis(damage, leechBase, totalBase, victimHealth uint32) uint32 {
	if leechBase == 0 || totalBase == 0 {
		return 0
	}
	dealt := damage
	if leechBase < totalBase {
		dealt = uint32(float64(damage) * float64(leechBase) / float64(totalBase))
	}
	if dealt > victimHealth {
		dealt = victimHealth
	}
	return dealt
}

func creatureCombatDisabled(unitFlags, flagsExtra uint32) bool {
	// UNIT_FLAG_NON_ATTACKABLE (0x00000002), UNIT_FLAG_NOT_SELECTABLE (0x02000000), UNIT_FLAG_IMMUNE_TO_PC (0x00000100)
	// CREATURE_FLAG_EXTRA_TRIGGER (0x00000080) or CREATURE_FLAG_EXTRA_NO_COMBAT (0x00002000)
	return unitFlags&(0x00000002|0x02000000|0x00000100) != 0 || flagsExtra&(0x00000080|0x00002000) != 0
}

// spellTargetUnitBlocked mirrors creatureCombatDisabled for spell target
// selection with the two ATTR6 bypasses (SharedDefines.h:637/658). C++ gates
// exactly two of the bundled terms inside
// Unit::IsValidAttackTarget/IsValidAssistTarget (Object.cpp:2972/3127/2991/3134),
// which is where implicit selection reaches them (Spell.cpp:8341/8345; the
// SpellInfo.cpp:1723 CheckTarget line is commented out, so CheckTarget
// itself never rejects these flags):
//   - UNIT_FLAG_NOT_SELECTABLE (0x02000000) is skipped when the spell carries
//     SPELL_ATTR6_CAN_TARGET_UNTARGETABLE (0x01000000).
//   - UNIT_FLAG_IMMUNE_TO_PC (0x100) is skipped for positive spells carrying
//     SPELL_ATTR6_ASSIST_IGNORE_IMMUNE_FLAG (0x8); negative spells always
//     reject. (The IsImmuneToNPC half keys on a non-player-controlled
//     caster via spellTargetUnitBlockedCaster, Object.cpp:3142-3145), and
//
// the remaining terms (NON_ATTACKABLE, NOT_ATTACKABLE_1, NON_ATTACKABLE_2,
// TRIGGER, NO_COMBAT) have no ATTR6 bypass in C++.
// assist selects the IsValidAssistTarget shape: the NON_ATTACKABLE /
// NOT_ATTACKABLE_1 / NON_ATTACKABLE_2 / TAXI_FLIGHT /
// CREATURE_FLAG_EXTRA_TRIGGER / CREATURE_FLAG_EXTRA_NO_COMBAT bundle only
// rejects negative spells there (Object.cpp:3131), while IsValidAttackTarget
// always rejects it (Object.cpp:2980). TAXI_FLIGHT (0x100000) rides the
// per-call-site TaxiPath gates (player-only in C++, MoveTaxiFlight is
// TYPEID_PLAYER-only) and Go never sets it at runtime.
func spellTargetUnitBlocked(spell wotlk.Spell, unitFlags, flagsExtra uint32, assist bool) bool {
	return spellTargetUnitBlockedCaster(spell, unitFlags, flagsExtra, assist, true)
}

// spellTargetUnitBlockedCaster is spellTargetUnitBlocked with the
// caster's UNIT_FLAG_PLAYER_CONTROLLED state: IsValidAssistTarget's
// immune arm (Object.cpp:3134-3146) tests IsImmuneToPC for a
// player-controlled caster and IsImmuneToNPC otherwise, so a wild
// creature caster is refused by an IMMUNE_TO_NPC target and admitted
// past an IMMUNE_TO_PC-only one. The assist shape also drops the
// flagsExtra TRIGGER/NO_COMBAT terms: no such term exists anywhere in
// IsValidAssistTarget, so a trigger/no-combat unit is assistable
// unless a unit-flag arm refuses it (the attack shape keeps them).
func spellTargetUnitBlockedCaster(spell wotlk.Spell, unitFlags, flagsExtra uint32, assist, casterPC bool) bool {
	// The assist arms test C++ negativity, not harmfulness:
	// IsValidAssistTarget's isNegativeSpell is bySpell && !IsPositive()
	// (Object.cpp:3094, SpellInfo.cpp:1205: !SPELL_ATTR0_CU_NEGATIVE, the
	// load-computed EFF bits), so the bundle arm (3131) and the immune
	// arm (3134) key on the CU_NEGATIVE mask. The effect heuristic
	// isHarmfulSpell diverges for negative-aura and attribute-negative
	// spells, so it stays only on the attack shape below, whose C++
	// arms carry no negativity condition on the bundle and whose immune
	// arm keeps its own pre-existing approximation.
	negative := spell.AttributesCu&spellAttr0CuNegativeMask != 0
	if !assist || negative {
		// 0x2 = UNIT_FLAG_NON_ATTACKABLE, 0x80 = UNIT_FLAG_NOT_ATTACKABLE_1,
		// 0x10000 = UNIT_FLAG_NON_ATTACKABLE_2 (aura 93; Object.cpp:2980/3131
		// list all four bundle flags in both the attack and negative-assist
		// flag arms; Go's creature aura model never writes 0x10000 at
		// runtime, so this fires only for static template flags).
		if unitFlags&(0x00000002|unitFlagTaxiFlight|unitFlagNotAttackable1|unitFlagNonAttackable2) != 0 || !assist && flagsExtra&(0x00000080|0x00002000) != 0 {
			return true
		}
	}
	if unitFlags&0x02000000 != 0 && spell.AttributesEx6&spellAttr6CanTargetUntargetable == 0 {
		return true
	}
	// Immunity exemption (Object.cpp:2986 / 3134): skipped only for a
	// positive spell carrying ASSIST_IGNORE_IMMUNE_FLAG, in both the
	// attack and assist shapes — positivity is the CU_NEGATIVE mask,
	// not the isHarmfulSpell effect heuristic.
	immuneFlag := uint32(unitFlagImmuneToNPC)
	if casterPC {
		immuneFlag = unitFlagImmuneToPC
	}
	if unitFlags&immuneFlag != 0 && (negative || spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag == 0) {
		return true
	}
	return false
}

func playerReputationMap(values []playerReputation) map[uint32]playerReputation {
	if len(values) == 0 {
		return nil
	}
	reputations := make(map[uint32]playerReputation, len(values))
	for _, value := range values {
		reputations[value.FactionID] = value
	}
	return reputations
}

// resetContestedPvP ports Player::ResetContestedPvP (Player.cpp:20761-20766):
// the contested-PvP flag and timer die unconditionally — no combat or timer
// gate. The ClearUnitState(UNIT_STATE_ATTACK_PLAYER) leg has no Go model
// (no per-unit state field on the session; lua_unit_state.go documents it),
// so only the flag and timer legs land here.
func (s *session) resetContestedPvP() {
	if s == nil || s.player == nil {
		return
	}
	hadFlag := s.player.PlayerFlags&playerFlagContestedPVP != 0
	s.player.PlayerFlags &^= playerFlagContestedPVP
	s.contestedPVPEnd = time.Time{}
	if hadFlag {
		s.sendPlayerUpdate()
	}
}

func (s *session) contestedPvPActive(now time.Time) bool {
	if s == nil || s.player == nil || s.player.PlayerFlags&playerFlagContestedPVP == 0 {
		return false
	}
	// Player::UpdateContestedPvP (Player.cpp:20750-20759) gates only on
	// IsInCombat(), the UNIT_FLAG_IN_COMBAT bit — a live attack target with
	// the flag clear still counts the timer down (Lua ClearInCombat clears
	// the flag while leaving attackTarget set).
	if !s.contestedPVPEnd.IsZero() && !now.Before(s.contestedPVPEnd) && s.player.UnitFlags&unitFlagInCombat == 0 {
		s.resetContestedPvP()
		return false
	}
	return true
}

// contestedPvPActiveQuery reports the contestedPvPActive verdict without
// running its expiry side effect (flag clear + values broadcast): query
// contexts that already hold sessionsMu.RLock (area/chain target sweeps
// evaluating isHostileFaction/creatureContestedHostile) must not nest
// into broadcastPlayerValuesUpdateFromSession's RLock. The verdicts are
// identical branch-for-branch; the deferred clear + send is the world
// tick's updateContestedPvP, which snapshots under RLock and calls the
// mutating form after unlock.
func (s *session) contestedPvPActiveQuery(now time.Time) bool {
	if s == nil || s.player == nil || s.player.PlayerFlags&playerFlagContestedPVP == 0 {
		return false
	}
	if !s.contestedPVPEnd.IsZero() && !now.Before(s.contestedPVPEnd) && s.player.UnitFlags&unitFlagInCombat == 0 {
		return false
	}
	return true
}

func (s *Server) updateContestedPvP(now time.Time, diff time.Duration) {
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		// Player::UpdateContestedPvP (Player.cpp:20750-20759) decrements
		// m_contestedPvPTimer only out of combat — while IsInCombat() the
		// remaining time is frozen. The absolute deadline is pushed
		// forward by the tick elapsed while the in-combat flag is set, so
		// the remaining time survives combat exactly as the frozen timer
		// does instead of expiring underneath it.
		if sess.player != nil && sess.player.PlayerFlags&playerFlagContestedPVP != 0 && !sess.contestedPVPEnd.IsZero() && sess.player.UnitFlags&unitFlagInCombat != 0 {
			sess.contestedPVPEnd = sess.contestedPVPEnd.Add(diff)
		}
		sess.contestedPvPActive(now)
	}
}

func (s *Server) updatePvPFlags(now time.Time) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		// Player::UpdatePvPFlag (Player.cpp:20768): !IsPvP() returns early;
		// the off-timer only fires once 300s have passed since EndTimer and
		// the zone is not hostile (pvpInfo.IsHostile).
		if sess.worldReady.Load() && sess.player != nil && sess.player.PVPFlags&0x01 != 0 && !sess.pvpEnd.IsZero() && !now.Before(sess.pvpEnd.Add(5*time.Minute)) && !sess.pvpHostile {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		// No IN_PVP check here: Player::UpdatePvPFlag (Player.cpp:20768)
		// never reads PLAYER_FLAGS_IN_PVP when expiring — the flag only
		// gates arming EndTimer (UpdatePvPState, Player.cpp:22184).
		if sess.pvpHostile {
			continue
		}
		sess.pvpEnd = time.Time{}
		sess.player.PlayerFlags &^= playerFlagPVPTimer
		sess.setPvPFlag(false)
		sess.sendPlayerUpdate()
	}
}

func (s *Server) isHostileFaction(creatureFaction uint32, player playerPos) bool {
	if s.Data != nil && player.FactionTemplate != 0 {
		creatureTemplate, creatureFound, creatureErr := s.Data.FactionTemplate(creatureFaction)
		playerTemplate, playerFound, playerErr := s.Data.FactionTemplate(player.FactionTemplate)
		if creatureErr == nil && playerErr == nil && creatureFound && playerFound {
			if player.Sess != nil && player.Sess.contestedPvPActiveQuery(time.Now()) && creatureTemplate.Flags&0x00001000 != 0 {
				return true
			}
			// Forced rank (Object.cpp:2811-2812): the target player's
			// SPELL_AURA_FORCE_REACTION rank for the creature's
			// faction decides outright, ahead of the reputation rank.
			if player.Sess != nil {
				if rank, forced := player.Sess.forcedReactionRank(creatureTemplate.Faction); forced {
					return rank <= 1
				}
			}
			if reputation, found, err := s.Data.Reputation(creatureTemplate.Faction, player.Race, player.Class); err == nil && found && reputation.ReputationList >= 0 {
				standing := int64(reputation.BaseStanding)
				if saved, ok := player.Reputations[creatureTemplate.Faction]; ok {
					standing = int64(totalReputationStanding(saved))
				}
				return reputationRank(standing) <= 1
			}
			// Common faction check (Object.cpp:2826-2839) in C++
			// order: IsHostileTo (enemy list, friend-list veto,
			// enemy group), friendly in either direction, then
			// HOSTILE_BY_DEFAULT. The friend-list veto precedes the
			// enemy-group term, and a friendly-listed pair is never
			// hostile by default.
			if factionTemplateHostileTo(creatureTemplate, playerTemplate) {
				return true
			}
			if factionTemplateFriendlyTo(creatureTemplate, playerTemplate) || factionTemplateFriendlyTo(playerTemplate, creatureTemplate) {
				return false
			}
			return creatureTemplate.Flags&0x00002000 != 0
		}
		if creatureErr == nil && playerErr == nil {
			// Loaded store, absent id: C++ nullptr entry, REP_NEUTRAL
			// (Object.cpp:2798-2803), not the no-DBC fallback table.
			return false
		}
	}
	return isHostileFactionFallback(creatureFaction, player.Race)
}

// isAttackableFaction extends isHostileFaction with the at-war term of the
// PvC attack path. A player-owned unit treats a reputation faction's units as
// hostile exactly when the player is at war with that faction
// (WorldObject::GetReactionTo, Object.cpp:2776-2785 — "if faction has
// reputation, hostile state depends only from AtWar state"), and
// WorldObject::IsValidAttackTarget refuses the PvC/CvP attack outright when
// the player is not at war with the creature's faction (Object.cpp:3036-
// 3053), which is what Creature::CanCreatureAttack evaluates for aggro
// (Creature.cpp:2560-2565). The reverse direction — the creature's own
// reaction to the player — only clamps the rank down to neutral when at war
// (Object.cpp:2817-2823), which never flips a rank<=HOSTILE verdict, so the
// questgiver/taxi checks that use the creature's reaction keep the plain
// isHostileFaction (Player.cpp:17159, TaxiHandler.cpp:46).
func (s *Server) isAttackableFaction(creatureFaction uint32, player playerPos) bool {
	if s.isHostileFaction(creatureFaction, player) {
		return true
	}
	if s.Data == nil || player.FactionTemplate == 0 {
		return false
	}
	creatureTemplate, found, err := s.Data.FactionTemplate(creatureFaction)
	if err != nil || !found {
		return false
	}
	reputation, found, err := s.Data.Reputation(creatureTemplate.Faction, player.Race, player.Class)
	if err != nil || !found || reputation.ReputationList < 0 {
		return false
	}
	saved, ok := player.Reputations[creatureTemplate.Faction]
	return ok && saved.Flags&factionFlagAtWar != 0
}

// isFriendlyFaction mirrors the friendly half of the isHostileFaction
// lookup: a reputation rank of friendly (4) or better when the player has a
// standing row for the creature's faction and is not at war with it, else the
// faction-template friend lists and friend/faction-group cross terms. Neutral
// factions are neither friendly nor hostile. At war the player's own reaction
// is hostile regardless of standing (Object.cpp:2776-2785), so the reputation
// branch reports not friendly.
func (s *Server) isFriendlyFaction(creatureFaction uint32, player playerPos) bool {
	if s.Data != nil && player.FactionTemplate != 0 {
		creatureTemplate, creatureFound, creatureErr := s.Data.FactionTemplate(creatureFaction)
		playerTemplate, playerFound, playerErr := s.Data.FactionTemplate(player.FactionTemplate)
		if creatureErr == nil && playerErr == nil && creatureFound && playerFound {
			// Contested guard (Object.cpp:2808-2810): hostile to a
			// contested-PvP player, never friendly — the isHostileFaction
			// twin's leg, previously missing here.
			if player.Sess != nil && player.Sess.contestedPvPActiveQuery(time.Now()) && creatureTemplate.Flags&0x00001000 != 0 {
				return false
			}
			// Forced rank (Object.cpp:2722-2733 / 2811-2812): the
			// player's SPELL_AURA_FORCE_REACTION rank for the
			// creature's faction decides outright.
			if player.Sess != nil {
				if rank, forced := player.Sess.forcedReactionRank(creatureTemplate.Faction); forced {
					return rank >= 4
				}
			}
			if reputation, found, err := s.Data.Reputation(creatureTemplate.Faction, player.Race, player.Class); err == nil && found && reputation.ReputationList >= 0 {
				standing := int64(reputation.BaseStanding)
				if saved, ok := player.Reputations[creatureTemplate.Faction]; ok {
					standing = int64(totalReputationStanding(saved))
					// At-war term of the player-side reaction
					// (WorldObject::GetReactionTo, Object.cpp:2776-2785): at war
					// with the faction the player is hostile to its units
					// regardless of standing, so never friendly.
					if saved.Flags&factionFlagAtWar != 0 {
						return false
					}
				}
				return reputationRank(standing) >= 4
			}
			// Common faction check (Object.cpp:2826-2839): the
			// hostile leg decides first (enemy list vetoes friend
			// lists/groups), then friendly in either direction.
			// HOSTILE_BY_DEFAULT never vetoes a friendly verdict.
			if factionTemplateHostileTo(creatureTemplate, playerTemplate) {
				return false
			}
			return factionTemplateFriendlyTo(creatureTemplate, playerTemplate) || factionTemplateFriendlyTo(playerTemplate, creatureTemplate)
		}
		if creatureErr == nil && playerErr == nil {
			return false
		}
	}
	return isFriendlyFactionFallback(creatureFaction, player.Race)
}

func isFriendlyFactionFallback(creatureFaction uint32, playerRace uint8) bool {
	switch creatureFaction {
	case 14, 16, 17, 38, 48, 91, 100, 101, 102, 103, 104, 105, 106, 117, 168, 188, 189, 214, 254:
		return false
	}
	isAlliance := isAllianceRace(playerRace)
	switch creatureFaction {
	case 1, 3, 4, 11, 12, 55, 57, 72, 115:
		return isAlliance
	case 2, 5, 6, 8, 10, 29, 67, 68, 76, 116:
		return !isAlliance
	}
	return false
}

func isHostileFactionFallback(creatureFaction uint32, playerRace uint8) bool {
	if creatureFaction == 0 || creatureFaction == 35 || creatureFaction == 7 || creatureFaction == 8 || creatureFaction == 114 || creatureFaction == 120 || creatureFaction == 534 {
		return false
	}
	switch creatureFaction {
	case 14, 16, 17, 38, 48, 91, 100, 101, 102, 103, 104, 105, 106, 117, 168, 188, 189, 214, 254:
		return true
	}
	isAlliance := isAllianceRace(playerRace)
	switch creatureFaction {
	case 1, 3, 4, 11, 12, 55, 57, 72, 115:
		return !isAlliance
	case 2, 5, 6, 8, 10, 29, 67, 68, 76, 116:
		return isAlliance
	}
	return false
}

func isAllianceRace(race uint8) bool {
	switch race {
	case 1, 3, 4, 7, 11:
		return true
	default:
		return false
	}
}

// controlledSweepGuard is the recursion guard for the creature-side
// RemoveAllControlled wiring below: removeAllControlled (pet_combat.go)
// despawns owned summons, and each such despawn re-enters
// sweepDepartingCreatureControlled for the minion (minion-of-minion
// cascade, C++ RemoveAllControlled -> UnSummon -> RemoveFromWorld ->
// RemoveAllControlled). A cyclic owner/charmer graph (A controls B
// controls A) would recurse forever in Go's flat motion graph, where
// C++ m_Controlled erase-before-release breaks the cycle; the guard
// set breaks it the same way — a GUID already being swept is skipped.
// Package-level because the Server struct lives outside this file;
// keyed by map/instance/GUID so concurrent sweeps of distinct units
// never block each other.
var controlledSweepGuard sync.Map // map[creatureMotionSpawnKey]struct{}-shaped, GUID widened below

type controlledSweepKey struct {
	mapID, instanceID uint32
	guid              uint64
}

// sweepDepartingCreatureControlled is the creature-side
// Unit::RemoveAllControlled wiring (Unit.cpp:6378-6402) for the three
// departing-creature funnels: setDeathState's non-alive arm
// (Unit.cpp:8920, applyCreatureDeathState) and RemoveFromWorld
// (Unit.cpp:9800, despawnCreatureMotion + the pruneCreatureMotion
// grid-unload twin). The caller snapshots the departing GUID before
// deleting its motion (despawn/prune) so the sweep still runs when
// the motion is already gone from the map; removeAllControlled
// enumerates the controlled set from the surviving motions. The
// guard above makes the minion-of-minion cascade terminate.
func (s *Server) sweepDepartingCreatureControlled(ctx context.Context, mapID, instanceID uint32, guid uint64) {
	if s == nil || guid == 0 {
		return
	}
	key := controlledSweepKey{mapID: mapID, instanceID: instanceID, guid: guid}
	if _, loaded := controlledSweepGuard.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	defer controlledSweepGuard.Delete(key)
	s.removeAllControlled(ctx, mapID, instanceID, guid)
	// Totem::Update npcbot arm (Totem.cpp:41-52): a bot's totems
	// unsummon when the bot dies/departs, not when the master does —
	// they sit outside both controlled lists, so sweep the registry.
	s.totemMu.RLock()
	var botTotemGUIDs []uint64
	for totemGUID, info := range s.botTotems {
		if info.botGUID == guid {
			botTotemGUIDs = append(botTotemGUIDs, totemGUID)
		}
	}
	s.totemMu.RUnlock()
	for _, totemGUID := range botTotemGUIDs {
		if m := s.findCreatureMotion(mapID, instanceID, totemGUID); m != nil {
			s.unsummonTotemMotion(ctx, m)
		}
	}
}

// departingCreatureCharm is the own-charm snapshot a departing
// creature carries out of its motion before the motion is deleted.
type departingCreatureCharm struct {
	charmed     bool
	possessed   bool
	charmerGUID uint64
}

// releaseDepartingCreatureCharm is the RemoveFromWorld own-charm leg
// (Unit.cpp:9791 RemoveCharmAuras + :9792 RemoveBindSightAuras +
// :9806-9807 RemoveCharmedBy) for a
// creature whose motion is already deleted, so uncharmCreature (which
// re-looks-up the motion and runs the restored-AI engage/evade tail —
// wrong for a unit leaving the world) cannot run. The charm auras on
// the departing creature come off by type unconditionally — C++
// RemoveCharmAuras + RemoveBindSightAuras (Unit.cpp:9791-9792) run
// whether or not the unit reads charmed, so a bind-sight (or stray
// charm) aura on an uncharmed creature still drops; the aura map is
// GUID-keyed, so the removal lands after the motion delete and the
// remove legs find no motion and no-op past the viewpoint release.
// The charmer tail below is the only charmed-snapshot-gated leg: a
// player charmer drops UNIT_FIELD_CHARM (CharmedGUID), regains
// self-control on the possess arm (RemoveCharmedBy CHARM_TYPE_POSSESS,
// Unit.cpp:11979-11986), and loses the control bar unless the
// departing unit is still its first controlled unit (Unit.cpp:12008,
// firstControlledGUID read post-release). A creature charmer has no
// session and no bar; its controlled set is the
// sweepDepartingCreatureControlled leg's concern.
func (s *Server) releaseDepartingCreatureCharm(mapID, instanceID uint32, guid uint64, charm departingCreatureCharm) {
	if s == nil || guid == 0 {
		return
	}
	key := creatureAuraKey{Map: mapID, InstanceID: instanceID, GUID: guid}
	for _, auraType := range charmAuraTypes {
		s.removeCreatureAurasByType(key, auraType)
	}
	s.removeCreatureAurasByType(key, spellAuraBindSight)
	if !charm.charmed || charm.charmerGUID == 0 {
		return
	}
	cs := s.findSessionByGUID(charm.charmerGUID)
	if cs == nil || cs.player == nil {
		return
	}
	if cs.player.CharmedGUID == guid {
		cs.player.CharmedGUID = 0
		cs.sendPlayerUpdate()
	}
	if charm.possessed {
		cs.player.UnitFlags &^= unitFlagRemoveClientControl
		cs.sendPlayerUnitFlagsUpdate()
		cs.sendClientControl(charm.charmerGUID, true)
	}
	// The PetGUID arm compensates firstControlledGUID's
	// resolves-only read: the departing pet's motion is already
	// deleted, so it cannot read as first-controlled here, where
	// C++ GetFirstControlled still returns the departing pet itself
	// and keeps the bar.
	if cs.player.PetGUID != guid && s.firstControlledGUID(mapID, instanceID, charm.charmerGUID) != guid {
		cs.sendRemoveControlBar()
	}
}

func (s *Server) pruneCreatureMotion(ctx context.Context, now time.Time) {
	// Expired motions are collected first and deleted one by one
	// below: Unit::RemoveFromWorld (Unit.cpp:9800) runs
	// RemoveAllControlled while the departing unit is still in the
	// world, so each sweep runs before its motion is deleted (the
	// sweep despawns owned summons, which re-enter the despawn
	// funnel; the controlledSweepGuard breaks owner cycles).
	s.motionMu.Lock()
	var expired []*creatureMotion
	for _, motions := range s.instanceCreatureMotion {
		for _, motion := range motions {
			if motion != nil && now.Sub(motion.Refreshed) > motionTTL {
				expired = append(expired, motion)
			}
		}
	}
	s.motionMu.Unlock()
	// Removed motions are collected for the post-unlock hook fire below:
	// Lua handlers re-enter the motion registry.
	var removed []*creatureMotion
	removedGUIDs := make(map[uint64]struct{})
	for _, motion := range expired {
		if s.findCreatureMotion(motion.Map, motion.InstanceID, motion.GUID) != motion {
			// An earlier sweep in this batch already despawned it
			// through the despawn funnel, which ran the full
			// RemoveFromWorld legs; do not run them twice.
			continue
		}
		s.sweepDepartingCreatureControlled(ctx, motion.Map, motion.InstanceID, motion.GUID)
		s.motionMu.Lock()
		motions := s.motionMapLocked(motion.Map, motion.InstanceID)
		if motions[motion.GUID] == motion {
			delete(motions, motion.GUID)
			removed = append(removed, motion)
			removedGUIDs[motion.GUID] = struct{}{}
		}
		s.motionMu.Unlock()
	}
	s.motionMu.Lock()
	for scope, motions := range s.instanceCreatureMotion {
		if len(motions) == 0 {
			delete(s.instanceCreatureMotion, scope)
		}
	}
	// Unit::RemoveAllFollowers (Unit.cpp:8890-8894), sole caller
	// Unit::RemoveFromWorld (:9804): the TTL prune is the grid-unload
	// twin of RemoveFromWorld (the OnRemove hook below cites
	// Creature::RemoveFromWorld, Creature.cpp:314), so a pruned unit's
	// followers lose their target here too — the same follow (:417),
	// chase (:409) and formation-leader (:918) slots the despawn
	// funnel clears. The follow slot would self-heal on the next
	// stepScriptFollow tick (unresolvable target clears it), but the
	// chase and formation-leader slots have no such self-clear.
	if len(removedGUIDs) > 0 {
		for _, motions := range s.instanceCreatureMotion {
			for _, other := range motions {
				if other == nil {
					continue
				}
				if _, gone := removedGUIDs[other.ScriptFollowTargetGUID]; gone {
					other.ScriptFollowTargetGUID = 0
				}
				if _, gone := removedGUIDs[other.ScriptChaseTargetGUID]; gone {
					other.ScriptChaseTargetGUID = 0
				}
				if _, gone := removedGUIDs[other.FormationLeadGUID]; gone {
					other.FormationLeadGUID = 0
					other.FormationActive = false
				}
			}
		}
	}
	s.motionMu.Unlock()
	// Eluna CREATURE_EVENT_ON_REMOVE (37): Eluna::OnRemoveFromWorld
	// (CreatureHooks.cpp:80-85, args (event, creature)) fires from
	// Creature::RemoveFromWorld (Creature.cpp:314) when a creature leaves
	// the world — the grid-unload twin of this TTL prune. The boolean is
	// discarded (CallAllFunctions).
	for _, motion := range removed {
		// CleanupBeforeRemoveFromMap head (Unit.cpp:9826-9829): the
		// cast interrupt runs before RemoveFromWorld — the prune
		// funnel skipped it, so a pruned caster's in-flight cast
		// could still land.
		s.interruptCreatureCastsOnRemove(motion)
		s.fireCreatureLuaEvent(ctx, motion, scripting.CreatureEventOnRemove)
		// Unit::RemoveFromWorld (Unit.cpp:9791 + :9806-9807), the
		// grid-unload twin: the pruned creature's own charm releases
		// (RemoveCharmAuras + RemoveCharmedBy — player CharmedGUID /
		// control bar / possess client-control). RemoveAllControlled
		// (:9800) already ran above, before the motion was deleted;
		// the motion is gone now, so the snapshot rides the removed
		// record itself.
		charm := departingCreatureCharm{charmed: motion.Charmed, possessed: motion.Possessed, charmerGUID: motion.CharmerGUID}
		s.releaseDepartingCreatureCharm(motion.Map, motion.InstanceID, motion.GUID, charm)
		// Creature::RemoveFromWorld (Creature.cpp:319-320):
		// sFormationMgr->RemoveCreatureFromGroup — the pruned member
		// leaves the live formation roster (group dies when emptied);
		// the DB row stays and respawn re-adds via SearchFormation.
		s.removeFormationMember(ctx, motion)
		// Unit::RemoveFromWorld (Unit.cpp:9789) drops the vehicle
		// kit when the creature leaves the world — the grid-unload
		// twin of this TTL prune (Creature::RemoveFromWorld,
		// Creature.cpp:314-322, fires OnRemove before
		// Unit::RemoveFromWorld drops the kit). Without it a
		// pruned base's accessories stay seated on a base that no
		// longer exists, until respawn re-materializes a fresh
		// kit; a pruned motion with no kit is a no-op here. The
		// deleted motion rides along as the departing base, so
		// the ev6 fire still has a base object.
		s.removeVehicleKitWithBase(motion.Map, motion.InstanceID, motion.GUID, motion)
		// Unit::RemoveFromWorld (Unit.cpp:9798): after the own-kit
		// drop above, a seated passenger exits its base's kit —
		// the removeDepartingCreatureVehicleSeat twin — so its
		// seat frees and the remove hooks fire instead of
		// stranding a ghost seat on the live base.
		if motion.VehicleGUID != 0 {
			s.removeDepartingCreatureVehicleSeat(ctx, motion.Map, motion.InstanceID, motion)
		}
		// Unit::RemoveFromWorld (Unit.cpp:9795): a pruned creature's
		// owned game objects are all deleted
		// (Unit::RemoveAllGameObjects, Unit.cpp:5287).
		s.removeAllGameObjectsByOwner(motion.GUID)
		// Unit::RemoveFromWorld (Unit.cpp:9796): the dynobj half.
		s.despawnAllCasterDynObjects(motion.GUID)
		// Unit::RemoveAreaAurasDueToLeaveWorld (Unit.cpp:4249-4266),
		// via Unit::RemoveFromWorld (Unit.cpp:9802): the grid-unload
		// twin of the despawn funnel above — a pruned creature's
		// owned auras on other units come off, not just its
		// single-target ones.
		s.sweepOwnedAurasOnLeaveWorld(motion.GUID)
		// CleanupBeforeRemoveFromMap tail (Unit.cpp:9840-9847), the
		// grid-unload twin of the despawn funnel's legs: own auras
		// off (presence map pruned), attackers stopped, threat
		// victim dropped, combo holders cleared.
		auraKey := creatureAuraKey{Map: motion.Map, InstanceID: motion.InstanceID, GUID: motion.GUID}
		s.removeAllCreatureAuras(auraKey)
		s.clearCreatureAuras(auraKey)
		s.removeCreatureAttackers(motion.Map, motion.InstanceID, motion.GUID)
		s.removeThreatVictimFromAllLists(motion.Map, motion.InstanceID, motion.GUID)
		s.clearCreatureComboPoints(motion)
		s.clearComboPointHoldersInScope(motion.GUID, motion.Map, motion.InstanceID)
	}
}

// stopCreatureMotion immediately halts creature movement and broadcasts MonsterMoveStop.
func (s *Server) stopCreatureMotion(mapID uint32, guid uint64, x, y, z float32) {
	phase := uint32(0)
	transportGUID := uint64(0)
	s.motionMu.Lock()
	if motion := s.findCreatureMotionLocked(mapID, 0, guid); motion != nil {
		phase = motion.PhaseMask
		transportGUID = motion.TransportGUID
		motion.Moving = false
		motion.JumpUntil = time.Time{}
		motion.Evading = false
		motion.InCombat = false
		motion.TargetGUID = 0
		// Immediate halt is a combat stop (chase Deactivate,
		// ChaseMovementGenerator.cpp:248), which clears the flag.
		motion.CannotReachTarget = false
		motion.CannotReachSince = time.Time{}
		if motion.X != 0 || motion.Y != 0 {
			x = motion.X
			y = motion.Y
			z = motion.Z
		}
	}
	s.motionMu.Unlock()
	s.broadcastMonsterMoveStop(mapID, guid, x, y, z, phase, transportGUID)
}

func (s *Server) stopCreatureMotionInInstance(mapID, instanceID uint32, guid uint64, x, y, z float32) {
	phase := uint32(0)
	transportGUID := uint64(0)
	s.motionMu.Lock()
	if motion := s.findCreatureMotionLocked(mapID, instanceID, guid); motion != nil {
		phase = motion.PhaseMask
		transportGUID = motion.TransportGUID
		motion.Moving = false
		motion.JumpUntil = time.Time{}
		motion.Evading = false
		motion.InCombat = false
		motion.TargetGUID = 0
		// Immediate halt is a combat stop (chase Deactivate,
		// ChaseMovementGenerator.cpp:248), which clears the flag.
		motion.CannotReachTarget = false
		motion.CannotReachSince = time.Time{}
		if motion.X != 0 || motion.Y != 0 {
			x, y, z = motion.X, motion.Y, motion.Z
		}
	}
	s.motionMu.Unlock()
	s.broadcastMonsterMoveStopInInstance(mapID, instanceID, guid, x, y, z, phase, transportGUID)
}

func (s *Server) broadcastMonsterMoveStop(mapID uint32, guid uint64, x, y, z float32, phase uint32, transportGUID uint64) {
	packet := protocol.NewBuffer(32)
	moveOpcode := protocol.OpcodeSMSG_MONSTER_MOVE
	if transportGUID != 0 {
		moveOpcode = protocol.OpcodeSMSG_MONSTER_MOVE_TRANSPORT
	}
	packet.WritePackedGUID(guid)
	if transportGUID != 0 {
		// MoveSplineInit::Stop (MoveSplineInit.cpp:181-186) writes
		// GetTransSeat, not a hardcoded -1: a vehicle-seated creature
		// stops with its seat id, a GO-transport passenger with the
		// MovementInfo default -1 (monsterMoveTransportSeat).
		packet.WritePackedGUID(transportGUID)
		packet.WriteI8(s.monsterMoveTransportSeat(mapID, 0, guid, transportGUID))
	}
	packet.WriteU8(0) // Transport flag
	packet.WriteF32(x)
	packet.WriteF32(y)
	packet.WriteF32(z)
	packet.WriteU32(0) // Spline ID
	packet.WriteU8(1)  // MonsterMoveStop = 1
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	var targets []*session
	for sess := range s.sessions {
		if !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID {
			continue
		}
		targets = append(targets, sess)
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, sess := range targets {
		if sess.player == nil {
			continue
		}
		// Seer distance leg (CanSeeOrDetect GetViewpoint leg,
		// Object.cpp:1618, as on the StopInInstance twin): a bound
		// observer receives the stopped creature's stop packet when the
		// viewpoint sits near the stop position, not only when the
		// observer's body does. Map-only form, so the viewpoint lookup
		// carries no instance gate; unresolvable viewpoints fail open
		// to the body coords, preserving the old gate exactly.
		cx, cy := sess.player.X, sess.player.Y
		if sess.player.FarsightGUID != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, 0, sess.player.GUID, sess.player.FarsightGUID); ok {
				cx, cy = vx, vy
			}
		}
		if math.Hypot(float64(x-cx), float64(y-cy)) > distance {
			continue
		}
		if phase&sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		_ = sess.write(uint16(moveOpcode), packet.Bytes(), true)
	}
}

func (s *Server) broadcastMonsterMoveStopInInstance(mapID, instanceID uint32, guid uint64, x, y, z float32, phase uint32, transportGUID uint64) {
	packet := protocol.NewBuffer(32)
	moveOpcode := protocol.OpcodeSMSG_MONSTER_MOVE
	if transportGUID != 0 {
		moveOpcode = protocol.OpcodeSMSG_MONSTER_MOVE_TRANSPORT
	}
	packet.WritePackedGUID(guid)
	if transportGUID != 0 {
		// GetTransSeat leg, as on the map-only twin above
		// (MoveSplineInit.cpp:181-186).
		packet.WritePackedGUID(transportGUID)
		packet.WriteI8(s.monsterMoveTransportSeat(mapID, instanceID, guid, transportGUID))
	}
	packet.WriteU8(0)
	packet.WriteF32(x)
	packet.WriteF32(y)
	packet.WriteF32(z)
	packet.WriteU32(0)
	packet.WriteU8(1)
	distance := s.visibilityRangeForMap(mapID)
	s.sessionsMu.RLock()
	var targets []*session
	for sess := range s.sessions {
		if !sess.worldReady.Load() || sess.player == nil || sess.player.Map != mapID || sess.player.InstanceID != instanceID {
			continue
		}
		targets = append(targets, sess)
	}
	s.sessionsMu.RUnlock()
	if phase == 0 {
		phase = 1
	}
	for _, sess := range targets {
		if sess.player == nil {
			continue
		}
		// Seer distance leg (CanSeeOrDetect GetViewpoint leg,
		// Object.cpp:1618, as on the monster-move InInstance helper):
		// a bound observer receives the stopped creature's stop packet
		// when the viewpoint sits near the stop position, not only when
		// the observer's body does. Unresolvable viewpoints fail open
		// to the body coords, preserving the old gate exactly. No
		// re-stream fires: a stop packet relocates nothing.
		cx, cy := sess.player.X, sess.player.Y
		if sess.player.FarsightGUID != 0 {
			if vx, vy, _, ok := s.seerDeliveryPosition(mapID, instanceID, sess.player.GUID, sess.player.FarsightGUID); ok {
				cx, cy = vx, vy
			}
		}
		if math.Hypot(float64(x-cx), float64(y-cy)) > distance {
			continue
		}
		if phase&sess.currentPlayerPhaseMask() == 0 {
			continue
		}
		_ = sess.write(uint16(moveOpcode), packet.Bytes(), true)
	}
}

func (s *Server) broadcastAIReactionInInstance(mapID, instanceID uint32, guid uint64, reactionType uint32) {
	buf := protocol.NewBuffer(12)
	buf.WriteU64(guid)
	buf.WriteU32(reactionType)
	s.broadcastToVisibleSetForCreature(uint16(protocol.OpcodeSMSG_AI_REACTION), buf.Bytes(), mapID, instanceID, guid)
}

// broadcastAIReactionAt is the lock-held twin of broadcastAIReactionInInstance:
// Creature::SendAIReaction (Creature.cpp:2390) fans out via SendMessageToSet
// (visibility set), but triggerCreatureAggro calls it while holding motionMu,
// so the motion lookup inside broadcastToVisibleSetForCreature would deadlock.
// Callers pass the in-hand motion coordinates instead.
func (s *Server) broadcastAIReactionAt(mapID, instanceID uint32, guid uint64, reactionType uint32, x, y, z float32, phase uint32) {
	buf := protocol.NewBuffer(12)
	buf.WriteU64(guid)
	buf.WriteU32(reactionType)
	s.broadcastToVisibleSetFromPhaseLocked(uint16(protocol.OpcodeSMSG_AI_REACTION), buf.Bytes(), mapID, instanceID, x, y, z, phase)
}

// sendAIReactionHostileOnAttack is the Unit::Attack engage tail
// (Unit.cpp:5729-5741): a new-victim Attack sends
// SendAIReaction(AI_REACTION_HOSTILE) (Creature.cpp:2390-2398) unless
// the attacker is controlled by a player or an NPC-bot/pet. Fresh
// engages send it at their engage sites; victim switches reach
// Attack through CreatureAI::UpdateVictim's AttackStart
// (CreatureAI.cpp:251-257), so every switch twin that broadcasts
// SMSG_ATTACK_START sends the reaction first, in C++ order.
func (s *Server) sendAIReactionHostileOnAttack(motion *creatureMotion) {
	if s == nil || motion == nil || creatureAttackControlledByPlayer(motion) || motionIsPet(motion) {
		return
	}
	s.broadcastAIReactionAt(motion.Map, motion.InstanceID, motion.GUID, 2, motion.X, motion.Y, motion.Z, motion.PhaseMask)
}

// loadCreatureSpells queries spells configured for this creature entry from creature_template_spell.
// Reference: ObjectMgr::LoadCreatureTemplateSpells (ObjectMgr.cpp:660).
// It bridges the CombatAI::InitializeAI _spells fill (CombatAI.cpp:55-62):
// index order from the ORDER BY `Index` (the MAX_CREATURE_SPELLS m_spells
// array order, Creature.cpp:546-547), plus the sSpellMgr->GetSpellInfo gate —
// only spells with DBC data join the list.
func (s *Server) loadCreatureSpells(ctx context.Context, entry uint32) []uint32 {
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || entry == 0 {
		return nil
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT Spell FROM creature_template_spell WHERE CreatureID = ? ORDER BY `Index`", entry)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var spells []uint32
	for rows.Next() {
		var sp int64
		if rows.Scan(&sp) == nil && sp > 0 && s.creatureSpellDBCValid(uint32(sp)) {
			spells = append(spells, uint32(sp))
		}
	}
	return spells
}

// loadCreatureSpellsIndexed loads the creature's template spells by their
// creature_template_spell Index into the fixed MAX_CREATURE_SPELLS (8)
// slots, preserving gaps and DBC-unknown ids. The bar senders
// (Player::VehicleSpellInitialize / CharmSpellInitialize /
// PossessSpellInitialize, Player.cpp:21175-21279) iterate the fixed
// m_spells[] array positionally — a gap still carries its i+8 type byte
// (the miss arm) — so the compacting loadCreatureSpells above would shift
// every later spell one slot left on the bar. DBC-unknown ids stay in
// place so the miss / ACT_DISABLED arms fire as in C++; only non-positive
// rows read as empty slots.
func (s *Server) loadCreatureSpellsIndexed(ctx context.Context, entry uint32) [8]uint32 {
	var spells [8]uint32
	if s == nil || s.WorldStore == nil || s.WorldStore.DB == nil || entry == 0 {
		return spells
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT `Index`, Spell FROM creature_template_spell WHERE CreatureID = ? ORDER BY `Index`", entry)
	if err != nil {
		return spells
	}
	defer rows.Close()
	for rows.Next() {
		var idx int64
		var sp int64
		if rows.Scan(&idx, &sp) == nil && idx >= 0 && idx < 8 && sp > 0 {
			spells[idx] = uint32(sp)
		}
	}
	return spells
}

// creatureSpellDBCValid bridges the sSpellMgr->GetSpellInfo(spell) gate in
// CombatAI::InitializeAI (CombatAI.cpp:58): spells without DBC data never
// enter _spells, so they never consume rotation slots or engage/death casts.
func (s *Server) creatureSpellDBCValid(spell uint32) bool {
	if s == nil || s.Data == nil {
		return true
	}
	_, found, err := s.Data.Spell(spell)
	return err == nil && found
}
