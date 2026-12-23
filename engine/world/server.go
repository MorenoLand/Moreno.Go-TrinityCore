package world

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/config"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/crypto"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/iplocation"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/version"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocoltrace"
)

const (
	opcodePong          uint16 = uint16(protocol.OpcodeSMSG_PONG)
	opcodeAuthChallenge uint16 = uint16(protocol.OpcodeSMSG_AUTH_CHALLENGE)
	opcodeAuthSession   uint32 = uint32(protocol.OpcodeCMSG_AUTH_SESSION)
	opcodeAuthResponse  uint16 = uint16(protocol.OpcodeSMSG_AUTH_RESPONSE)
	authOK              byte   = 12
	authReject          byte   = 14
	authUnknownAccount  byte   = 21
	authFailed          byte   = 13
	authBanned          byte   = 28
	authUnavailable     byte   = 16
	authWaitQueue       byte   = 27
	// WorldSocket.cpp:487 answers a realm-ID mismatch with
	// REALM_LIST_REALM_NOT_FOUND (SharedDefines.h:3400), not
	// AUTH_LOGIN_SERVER_NOT_FOUND.
	realmListRealmNotFound byte = 39
)

// overspeedPingWindow mirrors the fixed 27 second threshold in
// WorldSocket::HandlePing before the over-speed ping counter resets.
const overspeedPingWindow = 27 * time.Second

var applicationStartTime = time.Now()

func gameTimeMS() uint32 { return uint32(time.Since(applicationStartTime) / time.Millisecond) }

type Server struct {
	AuthStore               *database.Store
	CharactersStore         *database.Store
	WorldStore              *database.Store
	Logger                  *slog.Logger
	worldTimeStartedAt      time.Time
	TraceRecorder           *protocoltrace.Recorder
	RealmID                 uint32
	allowedSecurityLevel    uint8
	Config                  config.Config
	clientCacheVersion      uint32
	Features                *Features
	Data                    *wotlk.Store
	ipLocations             *iplocation.Store
	worldstatesMu           sync.RWMutex
	worldstates             map[uint32]uint64
	splineChainsOnce        sync.Once
	splineChains            map[splineChainKey][]splineChainLink
	guildResetMu            sync.Mutex
	nextGuildReset          int64
	sessionsMu              sync.RWMutex
	sessions                map[*session]struct{}
	autoBalanceMu           sync.RWMutex
	autoBalanceMaps         map[autoBalanceInstanceKey]*autoBalanceMapInfo
	autoBalanceCreatures    map[uint64]*autoBalanceCreatureInfo
	autoBalanceLFG          []wotlk.LFGDungeon
	autoBalanceBosses       map[uint32]struct{}
	autoBalanceBossesLoaded bool
	// bgWaitMu/bgWaitTimes mirror BattlegroundQueue's m_WaitTimes ring
	// (BattlegroundQueue.h:133, COUNT_OF_PLAYERS_TO_AVERAGE_WAIT_TIME=10):
	// the last 10 join->invite waits per BG type and team, feeding the
	// SMSG_BATTLEFIELD_STATUS average-wait field (BattlegroundQueue.cpp:266).
	bgWaitMu    sync.Mutex
	bgWaitTimes map[bgWaitKey]*bgQueueWaitRing
	// bgTestingMu/bgTesting/arenaTesting mirror BattlegroundMgr's
	// m_Testing/m_ArenaTesting flags (BattlegroundMgr.cpp:819-829) behind
	// .debug bg / .debug arena. Go's queue pop is an invite-dialog
	// simulation with no start gate, so the BattlegroundQueue min-players
	// consumers (BattlegroundQueue.cpp:699, 835-837) have no twin yet;
	// the flags are stored for that consumer and the world-text broadcast
	// is the live behavior.
	bgTestingMu  sync.Mutex
	bgTesting    bool
	arenaTesting bool
	// bgClientIDsMu/bgClientIDs/bgClientIDByInstance mirror BattlegroundMgr's
	// m_ClientBattlegroundIds (BattlegroundMgr.cpp:325-348): claimed
	// client-visible instance ids per battleground type and bracket, plus
	// the sim-internal-id -> client-id share map that keeps one group pop
	// on the one client id of its single battleground (C++ invites the
	// group to the one battleground CreateNewBattleground returns). Ids
	// are never released: C++ frees them only when the battleground
	// object is deleted, and the sim has no battleground lifecycle past
	// the invite dialog.
	bgClientIDsMu        sync.Mutex
	bgClientIDs          map[bgClientIDKey][]uint32
	bgClientIDByInstance map[uint32]uint32
	// bgBracketMu/bgBracketByMap/bgBracketByInstance bank the instance
	// bracket behind BattleGroundMethods.h GetBracketId: C++ SetBracket
	// (Battleground.cpp:1791) stores the queue leader's PvPDifficulty
	// RangeIndex on the Battleground at creation, and Go has no live
	// instance to read it from, so the queue-pop simulation banks it.
	// bgBracketRangeByMap/bgBracketRangeByInstance bank the same pop's
	// PvPDifficulty Min/MaxLevel beside it: SetBracket stores those as
	// the instance's m_LevelMin/m_LevelMax (Battleground.cpp:1792), so
	// they back GetMinLevel/GetMaxLevel on later hook fires.
	// Instance-keyed entries are exact (instance ids are unique per pop);
	// map-keyed entries are last-pop-wins, matching Go's per-map
	// singleton non-arena states, which cannot hold two matches at once.
	// Like the client-id claim maps, entries are never released: the sim
	// has no battleground lifecycle past the invite dialog.
	bgBracketMu              sync.Mutex
	bgBracketByMap           map[uint32]uint32
	bgBracketByInstance      map[uint32]uint32
	bgBracketRangeByMap      map[uint32]bgBracketRange
	bgBracketRangeByInstance map[uint32]bgBracketRange
	// bgSpawnModeByMap/bgSpawnModeByInstance bank the same pop's
	// PvPDifficulty Difficulty: MapInstanced::CreateBattleground
	// (MapInstanced.cpp:255-262) freezes it as the BattlegroundMap
	// spawn mode (Map::i_spawnMode), so playerSpawnMode and the Lua
	// Map GetDifficulty read it inside BG/arena copies.
	bgSpawnModeByMap      map[uint32]uint32
	bgSpawnModeByInstance map[uint32]uint32
	// bgInstanceIDSeq is the monotonic sim-internal battleground/arena
	// instance-id source (mintBGInstanceID): wall-clock seconds collide
	// for pops in the same second, which merged two live pops onto one
	// claim, one arena state, and one score key. Values stay seconds-scale
	// but are only ever compared for equality or used as map keys, never
	// read as time, so monotonicity past the wall clock is harmless.
	bgInstanceIDSeq uint32
	// spellBonusOnce/spellBonus mirror SpellMgr::mSpellBonusMap
	// (SpellMgr.cpp:1888): spell_bonus_data rows cached on first use by
	// Server.spellBonusData, for the damage-done coefficient leg.
	spellBonusOnce sync.Once
	spellBonus     map[uint32]spellBonusEntry
	// visOverrideMu/visOverrideMax cache the widest DB visibility-distance
	// override per map (see maxVisibilityDistanceOverrideForMap in
	// creatures.go): addon rows are static for the life of the process, so
	// the MAX query runs once per map and the nearby-creature sweep reuses
	// it instead of widening its box blindly on every pass.
	visOverrideMu  sync.Mutex
	visOverrideMax map[uint32]float64
	// goVisOverrideMax is the gameobject twin: widest Large/Infinite
	// visibility override among DB GO rows per map
	// (maxGameObjectVisibilityOverrideForMap in gameobjects.go).
	goVisOverrideMax map[uint32]float64
	queuedSessions   []*session
	// disconnectTimes mirrors World's m_disconnects (World.cpp:3114): account id
	// -> unix time of last non-queued session removal, consulted by the
	// DisconnectToleranceInterval queue-skip arm.
	disconnectTimes           map[uint32]int64
	playerLimit               uint32
	closed                    atomic.Bool
	creatureMoveDisabled      atomic.Bool // World::m_allowMovement inverted (World.h:619-623, World.cpp:115 default true): the .npc set allowmove toggle; C++ notes its actions are still to be implemented, so no Go consumer reads it yet
	stopEvent                 atomic.Bool // World::m_stopEvent (World.h:795): Stop() has run; shutdown timers ignore further arms
	shutdownMu                sync.Mutex  // guards shutdown (World::m_ShutdownTimer/m_ShutdownMask/m_ExitCode triple, World.cpp:2983-3072; see shutdown.go)
	shutdown                  serverShutdown
	gameEventHookMu           sync.Mutex // guards gameEventActive (see game_event_hooks.go)
	gameEventActive           map[int64]struct{}
	gameEventOverrideMu       sync.Mutex // guards gameEventOverrides (see conditions.go)
	gameEventOverrides        map[int64]bool
	gameEventScheduleMu       sync.Mutex // guards gameEventScheduleRewrites (see conditions.go)
	gameEventScheduleRewrites map[int64]gameEventSchedule
	gameEventStateMu          sync.Mutex // guards gameEventStateOverrides (see game_event_conditions.go)
	gameEventStateOverrides   map[int64]gameEventSave
	tradeInTradeMu            sync.Mutex // guards tradeInTrade (see trade.go)
	tradeInTrade              map[uint64]bool
	ticketsEnabled            atomic.Bool
	ticketsLastChange         atomic.Int64 // TicketMgr::_lastChange (TicketMgr.cpp:273); see noteTicketsChanged
	objectsMu                 sync.RWMutex
	// mapScriptsMu guards mapScriptSchedules (per-map DB script
	// schedule + lock, Map.h:756,761-762) and scheduledScriptsCount
	// (MapManager::_scheduledScripts, MapManager.h:168); see
	// map_scripts.go.
	mapScriptsMu          sync.Mutex
	mapScriptSchedules    map[instanceAdmissionKey]*mapScriptSchedule
	scheduledScriptsCount int
	scheduledScriptsSeq   uint64
	characterGUIDMu       sync.Mutex
	characterGUIDNext     uint64
	characterGUIDReady    bool
	// mailIDMu/mailIDNext mirror ObjectMgr::_mailId (ObjectMgr.cpp:232, 7319,
	// 7366-7374): the in-memory mail-ID generator seeded once from
	// MAX(id)+1 at startup, so concurrent sends can never race on the same
	// row id the way per-send MAX(id)+1 queries could.
	mailIDMu    sync.Mutex
	mailIDNext  uint32
	mailIDReady bool
	// arenaTeamIDMu/arenaTeamIDNext/arenaTeamIDReady mirror
	// ArenaTeamMgr::NextArenaTeamId (ArenaTeamMgr.cpp:29, 81-89; seeded
	// from MAX(arenaTeamId)+1 by ObjectMgr, ObjectMgr.cpp:7323): the
	// in-memory counter hands out consecutive arena team ids, so a
	// disbanded max id is never reused the way per-create
	// MAX(arenaTeamId)+1 queries could reuse it.
	arenaTeamIDMu    sync.Mutex
	arenaTeamIDNext  uint32
	arenaTeamIDReady bool
	// itemGUIDMu/itemGUIDNext mirror sObjectMgr's item GUID generator
	// (ObjectGuidGenerator<HighGuid::Item>, seeded from MAX(guid)+1 at
	// ObjectMgr::SetHighestGuids, ObjectMgr.cpp:7293-7301): the in-memory
	// counter hands out consecutive item_instance guids, so concurrent item
	// creates can never race on the same row guid the way per-create
	// MAX(guid)+1 queries could.
	itemGUIDMu    sync.Mutex
	itemGUIDNext  uint32
	itemGUIDReady bool
	// petNumberMu/petNumberNext mirror ObjectMgr::_hiPetNumber
	// (ObjectMgr.cpp:7376-7384, GeneratePetNumber): the in-memory
	// counter hands out consecutive character_pet ids, seeded once
	// from MAX(id)+1 at startup, so a deleted highest pet's number
	// is never reused and concurrent tames can never race on the
	// same row id the way per-tame MAX(id)+1 queries could.
	petNumberMu               sync.Mutex
	petNumberNext             uint32
	petNumberReady            bool
	instanceIDMu              sync.Mutex
	reservedInstanceIDs       map[uint32]struct{}
	instanceAdmissionMu       sync.Mutex
	pendingInstanceAdmissions map[instanceAdmissionKey]uint32
	instanceEncounters        map[instanceAdmissionKey]map[uint64]struct{}
	// instanceLoaded marks (map, instance) pairs whose saved data blob
	// has been read and whose ON_LOAD (2) hook has fired this server
	// run (fireInstanceLoad); the load runs once per pair, at the
	// first player entry, matching C++ InstanceMap::LoadInstanceData.
	instanceLoaded map[instanceAdmissionKey]struct{}
	// instanceLoadPending marks pairs whose ON_LOAD was deferred:
	// CreateInstanceData with no saved blob (fresh instance or empty
	// data) never calls Load, so Eluna's table is created by Reload
	// at the first InstanceMap::Update and ON_LOAD fires there,
	// after ON_PLAYER_ENTER. updateInstanceScriptTicks fires and
	// clears these before the ON_UPDATE dispatch.
	instanceLoadPending map[instanceAdmissionKey]struct{}
	// mapCreated marks (map, instance) pairs whose MAP_EVENT_ON_CREATE
	// (17) hook has fired this server run; Go has no Map ctor moment,
	// so it fires once at first player entry (triggerMapEntryEvent),
	// the fireInstanceLoad pattern.
	mapCreated map[instanceAdmissionKey]struct{}
	// instanceEmptySince tracks dungeon copies observed empty by
	// updateEmptyInstanceUnloads (the MapInstanced::Update CanUnload
	// arm): the copy unloads once it has been continuously empty for
	// Instance.UnloadDelay. instanceUnloadMu guards both fields;
	// lastInstanceUnloadSweep throttles the sweep to once a second.
	instanceUnloadMu        sync.Mutex
	instanceEmptySince      map[instanceAdmissionKey]time.Time
	lastInstanceUnloadSweep time.Time
	// lastRespawnCheck gates processCreatureRespawns to
	// Respawn.MinCheckIntervalMS (Map::_respawnCheckTimer,
	// Map.cpp:784-790; zero runs the first check immediately).
	lastRespawnCheck          time.Time
	dungeonEncounterMu        sync.Mutex
	dungeonEncounters         map[dungeonEncounterKey][]dungeonEncounterCredit
	dungeonEncountersLoaded   bool
	dungeonCreditSpellMu      sync.Mutex
	dungeonCreditSpells       map[uint32]struct{}
	dungeonCreditSpellsLoaded bool
	inventoryMu               sync.Mutex
	hiddenGameObjects         map[uint64]struct{}
	auctionGetAllMu           sync.Mutex
	auctionGetAllThrottle     map[uint64]int64
	instanceHiddenGameObjects map[instanceAdmissionKey]map[uint64]struct{}
	notSpawnedGameObjects     map[uint64]struct{}
	shownGameObjects          map[temporaryGameObjectKey]*time.Timer
	dynamicGameObjects        map[uint64]*dynamicGameObjectState
	instanceGameObjects       map[instanceAdmissionKey]map[uint64]*dynamicGameObjectState
	destructibleHealth        map[destructibleKey]goDestructibleHealth
	nextDynamicGOGUID         uint32
	dynamicSpellObjects       map[uint64]*dynamicSpellObjectState
	nextDynamicSpellGUID      uint32
	areaAuras                 map[areaAuraKey]*areaAuraState // caster-owned area auras (area_auras.go), guarded by objectsMu
	wsgMu                     sync.RWMutex
	wsgState                  map[uint32]*wsgBattlegroundState
	abMu                      sync.RWMutex
	abState                   map[uint32]*abBattlegroundState
	eotsMu                    sync.RWMutex
	eotsState                 map[uint32]*eotsBattlegroundState
	avMu                      sync.RWMutex
	avState                   map[uint32]*avBattlegroundState
	saMu                      sync.RWMutex
	saState                   map[uint32]*saBattlegroundState
	icMu                      sync.RWMutex
	icState                   map[uint32]*icBattlegroundState
	bgScores                  map[bgScoreKey]map[uint64]*bgPlayerScore // per-instance PlayerScores (battleground_scores.go), guarded by objectsMu
	bgOfflineMu               sync.Mutex
	bgOfflineHolders          map[uint32]map[uint64]bgOfflineHolder // per-map offline BG members holding the state open (Battleground::m_OfflineQueue), guarded by bgOfflineMu
	bgTemplatesMu             sync.Mutex
	bgTemplates               map[uint32]*bgTemplate // _battlegroundTemplates by type id (battleground_mgr.go), guarded by bgTemplatesMu
	bgTemplatesLoaded         bool
	smartScriptsMu            sync.RWMutex
	smartScripts              map[int32][]*smartScriptRow    // smart_scripts creature-source rows by entryOrGuid, guarded by smartScriptsMu (smart_ai.go)
	smartGOScripts            map[int32][]*smartScriptRow    // smart_scripts gameobject-source (1) rows by entryOrGuid, guarded by smartScriptsMu (smart_ai.go)
	smartATScripts            map[int32][]*smartScriptRow    // smart_scripts areatrigger-source (2) rows by trigger id, guarded by smartScriptsMu (smart_ai.go)
	smartATScriptBound        map[uint32]struct{}            // areatrigger_scripts SmartTrigger bindings by trigger id, guarded by smartScriptsMu (smart_ai.go)
	smartTimedActionLists     map[int32][]*smartScriptRow    // smart_scripts source_type-9 rows by list id, guarded by smartScriptsMu (smart_ai.go)
	smartConditions           map[smartConditionKey]struct{} // conditions SourceType-22 (entry, id) skip-set, guarded by smartScriptsMu (smart_ai.go)
	smartScriptsLoaded        bool
	arenaMu                   sync.RWMutex
	arenaState                map[uint64]*arenaBattlegroundState
	arenaTickLast             time.Time
	avTickLast                time.Time
	eotsTickLast              time.Time
	saTickLast                time.Time
	icTickLast                time.Time
	bgWaitLeaveTickLast       time.Time
	bgPrematureTickLast       time.Time
	wgMu                      sync.RWMutex
	wgState                   *wgBattlegroundState
	outdoorPvP                *outdoorPvPManager
	pools                     *poolManager
	questPools                *questPoolManager
	graveyardMu               sync.RWMutex
	graveyardOverrides        map[[2]uint32]graveyardOverride // by {safe loc, zone}, guarded by graveyardMu
	totemMu                   sync.RWMutex
	activeTotems              map[uint64][4]*activeTotem
	creatureTotemGUIDs        map[uint64]uint32       // creature-cast TOTEM-arm summons -> creating spell, guarded by totemMu
	botTotems                 map[uint64]botTotemInfo // NPCBot-summoned totems -> master/bot/slot, guarded by totemMu
	botTotemSlots             map[uint64][4]uint64    // shaman bot GUID -> its totem GUID per slot, guarded by totemMu
	nextDynamicCreatureGUID   uint32
	nextPetGUID               map[instanceAdmissionKey]uint32
	creatureAuras             map[creatureAuraKey]map[uint32]struct{}
	auraMu                    sync.Mutex
	activeCreatureAuras       map[creatureAuraKey]map[uint32]*activeAura
	auraApplySeq              uint64                     // creation counter behind activeAura.ApplySeq (Unit::RestoreDisplayId's newest-to-oldest scan, Unit.cpp:10609): advanced only by nextAuraApplySeq, never read directly.
	creaturePhaseOverride     map[creatureAuraKey]uint32 // runtime 261-phase mask per creature (SetPhaseMask arm, SpellAuraEffects.cpp:1581-1632), guarded by auraMu
	singleCastMu              sync.Mutex
	singleCastAuras           map[uint64][]singleCastEntry
	petAuraStackMu            sync.Mutex
	petAuraStackCache         *petAuraStackCache
	channelsMu                sync.RWMutex
	channels                  map[string]*worldChannel
	vehicleMu                 sync.RWMutex
	vehicleKits               map[uint64]*VehicleKit
	instanceVehicleKits       map[vehicleKitKey]*VehicleKit
	vehicleSeatAddons         map[uint32]*VehicleSeatAddon
	vehicleAccessories        map[uint32][]VehicleAccessory
	groupsMu                  sync.RWMutex
	groups                    map[uint64]*groupState // groupID -> groupState
	// bgRaids mirrors Battleground::m_BgRaids (Battlegrounds/Battleground.h):
	// per battleground-instance group IDs of the two per-team raids,
	// index 0 = alliance, 1 = horde. Guarded by groupsMu with groups.
	bgRaids                map[uint32][2]uint64
	motionMu               sync.Mutex
	instanceCreatureMotion map[instanceAdmissionKey]map[uint64]*creatureMotion
	// visibilityDirtyMu/visibilityDirty mirror Unit::UpdateObjectVisibility's
	// AddToNotify(NOTIFY_VISIBILITY_CHANGED) deferred flag (Unit.cpp:12500):
	// non-forced marks land here and are consumed by the next
	// updateActiveCreatures pass (drainVisibilityDirty), which runs the
	// forced fan-out for each. Guarded by visibilityDirtyMu.
	visibilityDirtyMu        sync.Mutex
	visibilityDirty          map[uint64]visibilityDirtyEntry
	visibilityNotifyExpire   map[visibilityNotifyBucket]int64
	visibilityNotifyLast     time.Time
	formationMu              sync.RWMutex
	formationRows            map[uint32]formationRow    // creature_formations by member low GUID (FormationMgr::_creatureGroupMap)
	formationLeaders         map[uint32][]uint32        // leader low GUID -> member low GUIDs
	formationFormed          map[formationGroupKey]bool // (map, instance, leader low) -> CreatureGroup::_formed (CreatureGroups.cpp:262-278)
	formationLoaded          bool
	creatureRespawns         map[uint32]creatureRespawn
	instanceCreatureRespawns map[instanceAdmissionKey]map[uint32]creatureRespawn
	// spawnGroupMu guards the spawn-group manager cache (spawn_groups.go):
	// templates, per-group members, the member-to-group map, the loaded
	// flag, and the per-(map, instance) toggled set behind
	// IsSpawnGroupActive.
	spawnGroupMu             sync.RWMutex
	spawnGroupTemplates      map[uint32]*spawnGroupTemplate
	spawnGroupMembers        map[uint32][]spawnGroupMember
	spawnGroupMemberGroup    map[spawnGroupMemberKey]uint32
	spawnGroupLoaded         bool
	spawnGroupToggled        map[spawnGroupInstanceKey]bool
	instanceBossStateMu      sync.RWMutex
	instanceBossStates       map[instanceAdmissionKey]map[uint32]uint8
	instanceGuidMu           sync.RWMutex
	instanceGuids            map[instanceAdmissionKey]map[uint32]uint64
	instanceScriptDataMu     sync.RWMutex
	instanceScriptData       map[instanceAdmissionKey]map[uint32]uint32
	instanceScriptData64     map[instanceAdmissionKey]map[uint32]uint64
	instanceDataMu           sync.Mutex
	instanceDataObjects      map[instanceAdmissionKey]*scripting.Object
	instanceSpawnGroupMu     sync.RWMutex
	instanceSpawnGroups      map[uint32][]instanceSpawnGroupInfo
	instanceSpawnGroupLoaded bool
	respawnTimesLoaded       bool // set once runWorldTick loads the saved respawn rows (loadCreatureRespawnTimes)
	instanceResetMu          sync.Mutex
	instanceResets           map[instanceResetKey]*instanceResetSchedule
	instanceResetsLoaded     bool
	lastInstancePerSaveSweep int64 // unix seconds of the last type-0 per-save expiry sweep
	// evadeDespawns tracks BossAI::_DespawnAtEvade removals awaiting their
	// delayed respawn (boss_ai.go), keyed by motion GUID.
	evadeDespawns map[uint64]evadeDespawn
	transportMu   sync.Mutex
	transports    map[uint32]*continentTransport
	// instanceTransportGUIDMu / instanceTransportGUIDNext seed the
	// per-instance transport GUID counter
	// (generateInstanceTransportGUID, transports.go), mirroring the
	// generateItemGUID counter shape.
	instanceTransportGUIDMu    sync.Mutex
	instanceTransportGUIDReady bool
	instanceTransportGUIDNext  uint32
	lootMu                     sync.Mutex
	creatureLoot               map[lootObjectKey]*activeLootState
	// goSkillupLists mirrors GameObject::m_SkillupList (GameObject.h:190-199):
	// the players (low GUIDs) that already took their one lockpicking
	// skill-up from a given GO (Spell::EffectOpenLock, SpellEffects.cpp:2042-2055).
	// C++ clears the list when the GO respawns (GameObject.cpp:573); Go's
	// respawn-equivalent is the chest loot re-roll after its respawn delay
	// (openGameObjectLoot), which clears the entry the same way.
	goSkillupLists     map[lootObjectKey]map[uint32]struct{}
	creatureLootOwners map[lootObjectKey]lootOwnerState
	// storedContainerLoot mirrors LootItemStorage::_lootItemStore
	// (Loot/LootItemStorage.cpp): persisted container (item) loot keyed by
	// the container item's instance GUID, loaded at startup and kept in
	// sync by takes, money looting and item destruction.
	storedContainerLoot map[uint64]*storedContainerLoot
	// generatedContainerLoot mirrors Item::m_lootGenerated for containers
	// (Player.cpp:8683-8685, Loot/LootItemStorage.cpp:133-185): once a
	// container's loot is generated its stack cannot be split
	// (Player::SplitItem, Player.cpp:13047). The store above only tracks
	// non-empty loot, but C++ sets m_lootGenerated even for an empty roll,
	// so generation needs its own marker, keyed by item instance GUID.
	generatedContainerLoot map[uint64]struct{}
	// pickpocketLootRestore mirrors Creature::_pickpocketLootRestore
	// (Creature.h): the game-time after which the creature instance's
	// pickpocket loot may be generated again, keyed per loot object.
	pickpocketLootRestore  map[lootObjectKey]int64
	vendorMu               sync.Mutex
	vendorStock            map[vendorStockKey]*vendorStockState
	vendorRemoved          map[vendorRemovedKey]bool
	statsMu                sync.RWMutex
	creatureStatsCache     map[uint32]creatureStats
	groupRolls             map[lootRollKey]*activeGroupRoll
	lfgBoots               map[uint64]*lfgPlayerBoot // active LFG kick votes by group ID (LFGMgr::BootsStore)
	lfgQueueTimer          time.Duration             // LFGMgr::m_QueueTimer (LFGMgr.cpp:384-391)
	spiritWaveMu           sync.Mutex
	lastSpiritWave         time.Time
	lastCorpseExpiry       time.Time
	lastItemDurationTick   time.Time
	lastEnchantTimeTick    time.Time
	lastSoulboundTradeTick time.Time
	spiritReviveQueue      map[uint64]uint64            // playerGUID -> spiritGuideGUID
	spiritResurrectPending map[uint64]spiritWavePending // playerGUID -> wave visual pass (resurrect due 500ms later)
	// corpseMu guards the corpse GUID registry and the bones registry
	// below: per-map corpse GUID assignment (Map::GenerateLowGuid,
	// Map.h:624) and the server-side bones objects (Map::_corpseBones).
	corpseMu              sync.Mutex
	corpseGUIDSeq         map[corpseMapKey]uint32
	corpseGUIDByOwner     map[corpseKey]uint32
	corpseOwnerByGUID     map[corpseGUIDKey]uint64
	corpseBones           map[corpseGUIDKey]*corpseBonesEntry
	creatureTextMgr       *creatureTextMgr
	wardenCheckMgr        *wardenCheckMgr
	spellChainMu          sync.RWMutex
	spellChainLoaded      bool
	prevSpellInChain      map[uint32]uint32
	nextSpellInChain      map[uint32]uint32
	firstSpellInChain     map[uint32]uint32
	spellCustomAttrMu     sync.RWMutex
	spellCustomAttrLoaded bool
	spellCustomAttr       map[uint32]uint32
	enchantProcAttrMu     sync.RWMutex
	enchantProcAttrLoaded bool
	enchantProcAttrs      map[uint32]enchantProcData
	spellProcMu           sync.RWMutex
	spellProcLoaded       bool
	spellProcRows         map[uint32]spellProcEntry
	itemTemplateMu        sync.RWMutex
	itemTemplates         map[uint32]itemTemplateClassInfo
	// itemCombatSpellMu guards itemCombatSpells: per-item-template cache of
	// ITEM_SPELLTRIGGER_CHANCE_ON_HIT template spells for
	// Player::CastItemCombatSpell (Player.cpp:8105).
	itemCombatSpellMu      sync.RWMutex
	itemCombatSpells       map[uint32]*itemCombatSpellInfo
	itemHyperlinkMu        sync.RWMutex
	itemHyperlinkTemplates map[uint32]itemHyperlinkTemplate
	itemStoreTemplateMu    sync.RWMutex
	itemStoreTemplates     map[uint32]itemStoreTemplateInfo
	itemSpellCooldowns     map[uint32][itemSpells]itemSpellQueryData
	terrainMu              sync.Mutex
	terrainTiles           map[uint64][]terrainSpawn
	terrainTileKnown       map[uint64]bool
	terrainModels          map[string]*terrainModel
	// mmapMu/mmaps mirror MMapFactory's g_MMapManager singleton
	// (MMapFactory.cpp: g_MMapManager): the lazily-created MMapManager
	// (see mmapManager in mmap.go), guarding the same way terrainMu
	// guards the terrain maps.
	mmapMu sync.Mutex
	mmaps  *MMapManager
	// vmapDisableMu/vmapDisableFlags cache the DISABLE_TYPE_VMAP rows
	// (disables sourceType 6) per map, lazily loaded by
	// Server.vmapDisabledFor (terrain.go); .reload disables drops the cache
	// (commands_reload.go). Every other disables row is read live, but the
	// terrain path is too hot for a query per LOS/height call.
	vmapDisableMu    sync.RWMutex
	vmapDisableFlags map[uint32]uint8
	// mmapDisableMu/mmapDisableFlags cache the DISABLE_TYPE_MMAP rows
	// (disables sourceType 7) per map, lazily loaded by
	// Server.mmapPathfindingDisabledFor (mmap.go); .reload disables drops
	// the cache (commands_reload.go).
	mmapDisableMu      sync.RWMutex
	mmapDisableFlags   map[uint32]bool
	weatherMu          sync.Mutex
	weather            map[uint32]*zoneWeather
	weatherOverrides   map[uint32]zoneWeatherOverride
	zoneLightOverrides map[uint32][]zoneLightOverride
	zoneMusic          map[uint32]uint32
	stopOnce           sync.Once
}

type session struct {
	server      *Server
	conn        net.Conn
	authSeed    [4]byte
	crypt       *crypto.AuthCrypt
	authed      bool
	accountID   uint32
	accountName string
	// recruiterID mirrors WorldSession::recruiterId (WorldSession.h:580) —
	// the account.recruiter column the C++ auth handshake SELECTs into the
	// session (WorldSocket.cpp:267). It feeds the
	// SPELL_EFFECT_SUMMON_RAF_FRIEND CheckCast gate (Spell.cpp:5936-5941).
	recruiterID uint32
	// isRecruiter mirrors WorldSession::isRecruiter (WorldSession.h:581,
	// WorldSocket.cpp:273-283): true when some other account row names this
	// account as its recruiter (LEFT JOIN account r ON a.id = r.recruiter).
	isRecruiter                  bool
	security                     uint8
	raidMapDifficulty            uint8
	raidMapDifficultyInitialized bool
	accountExpansion             uint8
	superseded                   bool
	muteTime                     int64
	speakTime                    int64
	speakCount                   uint32
	// addonCmdEcho mirrors AddonChannelCommandHandler::echo (Chat.h:175): the
	// 4-byte request correlator from a "TrinityCore\t" addon command frame
	// (Chat.cpp:860-899). addonCmdHadAck tracks the 'a' response; addonCmdFailed
	// approximates HasSentErrorMessage() via error notifications sent while the
	// remote-console command runs; addonCmdActive routes sendSysMessage output
	// through the framed whisper protocol for the command's duration.
	addonCmdEcho   [4]byte
	addonCmdHadAck bool
	addonCmdFailed bool
	addonCmdActive bool
	// commandRawLine/commandFieldCount carry the verbatim command line
	// for the command currently dispatching (executeCommand, mirroring
	// ChatCommandNode::TryExecuteCommand's cmdStr after its leading/
	// trailing COMMAND_DELIMITER strip, ChatCommand.cpp:253-255): C++
	// Tail args are the raw remainder, not a re-join of the tokenized
	// fields, so handlers that need the verbatim tail read it through
	// commandTail/commandTailAfter instead of strings.Join.
	commandRawLine    string
	commandFieldCount int
	// calendarEventCooldown mirrors WorldSession's calendar event creation
	// cooldown (CalendarHandler.cpp:262-265): unix time before which a new
	// calendar event or copy may not be created
	// (CALENDAR_CREATE_EVENT_COOLDOWN = 5s).
	calendarEventCooldown int64
	// collectingFalloutRollSet/collectingFalloutRollOK memoize the
	// per-cast roll_chance_i(25) of spell_collecting_fallout (12709)
	// across the two triggerLaunchSpellEffectIndex calls of one launch
	// block (EFFECT_0 phial then EFFECT_1 poisoning, gnomeregan.cpp:
	// 553-590); the EFFECT_1 read clears RollSet, so a stale value can
	// never leak into the next cast.
	collectingFalloutRollSet bool
	collectingFalloutRollOK  bool
	// bloodTapRuneIndex/bloodTapRuneIndexSet carry spell_dk_blood_tap's
	// script _runeIndex (spell_dk.cpp:3145-3205) from the launch arm
	// (HandleEffect) to the aura-apply arm (HandleApply): the spell
	// script picks the rune to convert to death, the aura script
	// converts that slot. The Set flag clears on consume, so a stale
	// value can never leak into the next cast (collectingFalloutRollSet
	// precedent).
	bloodTapRuneIndex    uint8
	bloodTapRuneIndexSet bool
	gmChat               bool
	// locale mirrors WorldSession::m_sessionDbLocaleIndex
	// (WorldSession.h:1198, WorldSocket.cpp:267 -> WorldSession.cpp:132):
	// the session's LocaleConstant index from account.locale (0 = enUS),
	// used for localized name/text selection (e.g. achievement_reward_locale).
	locale uint8
	// gmVisibilityDetect mirrors Player::m_serverSideVisibilityDetect for
	// SERVERSIDE_VISIBILITY_GM (Object.cpp WorldObject::CanSeeOrDetect, the
	// "GM visibility off or hidden NPC" arm): nonzero (the account security,
	// as SetGameMaster(true) stores GetSecurity()) means the session sees
	// serverside-hidden creatures (spirit healers/guides, GHOST_VISIBILITY
	// creatures); SEC_PLAYER (0) means they stay hidden. SetGMVisible(true)
	// resets it to SEC_PLAYER while PLAYER_EXTRA_GM_ON stays set — that
	// reset is what re-hides hidden NPCs after `.gm visible on`
	// (Player::SetGMVisible, Player.cpp:2504).
	gmVisibilityDetect uint8
	// autoReplyMsg mirrors Player::autoReplyMsg (Player.h:939): the AFK/DND
	// auto-reply message announced to whispering players (Player.cpp:21050).
	autoReplyMsg string
	// whisperWhiteList mirrors Player::WhisperList (Player.h:2161-2164):
	// the in-memory whitelist of GUIDs allowed to whisper past a GM's
	// accept-whispers gate. Cleared on logout (WorldSession.cpp:577);
	// it lives on the session, so it never survives a disconnect.
	whisperWhiteList        map[uint64]struct{}
	gmMessage               bool
	twoSideChat             bool
	twoSideWhoList          bool
	whoSeeAllSecurityLevels bool
	twoSideAddFriend        bool
	allowGMFriend           bool
	// skipReservedNameCheck caches rbac::RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RESERVEDNAME
	// (RBAC.h:70) at auth time; the char-customize handler answers CHAR_NAME_RESERVED
	// without it (CharacterHandler.cpp:1445).
	skipReservedNameCheck bool
	// skipCharCreateTeammask / skipCharCreateRacemask / skipCharCreateClassmask /
	// skipCharCreateDeathKnight cache rbac::RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_*
	// (RBAC.h:67-69,71) at auth time; HandleCharCreateOpcode gates its team-mask,
	// race-playable/mask, class-mask and death-knight arms on them
	// (CharacterHandler.cpp:293, 359-377, 394).
	skipCharCreateTeammask    bool
	skipCharCreateRacemask    bool
	skipCharCreateClassmask   bool
	skipCharCreateDeathKnight bool
	// twoSideCharacterCreation caches rbac::RBAC_PERM_TWO_SIDE_CHARACTER_CREATION
	// (RBAC.h:77) at auth time; HandleCharCreateOpcode's PvP-team arm
	// (CharacterHandler.cpp:467-476) is skipped for holders.
	twoSideCharacterCreation bool
	// useStartGMLevel caches rbac::RBAC_PERM_USE_START_GM_LEVEL (RBAC.h:94)
	// at auth time; Player::Create starts holders at max(start,
	// GM.StartLevel) (Player.cpp:577-583).
	useStartGMLevel bool
	// ignoreIdleTimeout caches rbac::RBAC_PERM_IGNORE_IDLE_CONNECTION (RBAC.h:60)
	// at auth time so the idle-connection sweeper needs no per-tick DB lookup,
	// mirroring WorldSession::Update's HasPermission check (WorldSession.cpp:290).
	ignoreIdleTimeout bool
	// canJoinNormalBG / canJoinRandomBG / canJoinArenas cache RBAC_PERM_JOIN_NORMAL_BG,
	// RBAC_PERM_JOIN_RANDOM_BG and RBAC_PERM_JOIN_ARENAS (RBAC.h:53-55) at auth time;
	// the battlemaster join handlers consult them per Player::CanJoinToBattleground
	// (Player.cpp:22503).
	canJoinNormalBG bool
	canJoinRandomBG bool
	canJoinArenas   bool
	legitimate      map[uint64]struct{}
	characterNames  map[uint64]enumCharacter
	mounts          *MountState
	playerGUID      uint64
	playerLoading   bool
	// loginFarTeleport marks a login that relocated the player to another
	// map (the Player::TeleportTo far leg, CharacterHandler.cpp:832-837):
	// the IsBeingTeleportedFar() arm of Player::UpdateLocalChannels
	// (Player.cpp:5199-5202) that lets the zone walk run during
	// PlayerLoading(). Set by the login relocation helpers, cleared with
	// playerLoading at the end of handlePlayerLogin.
	loginFarTeleport bool
	playerLoaded     bool
	// preLoginQueue holds STATUS_LOGGEDIN packets read while the player was
	// not yet in world, for replay after login (see preLoginPacket).
	preLoginQueue []preLoginPacket
	// recentlyLoggedOut mirrors WorldSession::m_playerRecentlyLogout
	// (WorldSession.cpp:643, set by LogoutPlayer; cleared by CMSG_CHAR_ENUM
	// at WorldSession.cpp:381): while set, lag STATUS_LOGGEDIN packets are
	// dropped, never requeued.
	recentlyLoggedOut bool
	// currentBankerGUID mirrors WorldSession::m_currentBankerGUID
	// (WorldSession.h): the banker creature the player last opened the bank
	// with, latched by SendShowBank (BankHandler.cpp:183-188) and consumed by
	// CanUseBank's zero-GUID fallback (BankHandler.cpp:32-44). Transient
	// session state — never persisted, like the C++ member.
	currentBankerGUID uint64
	inQueue           bool
	pendingAddonInfo  []byte
	worldReady        atomic.Bool
	worldInstance     atomic.Uint64
	worldReadyGM      atomic.Bool
	// timeoutTime mirrors WorldSession::m_timeOutTime (WorldSession.h:574): unix
	// time after which the connection counts as idle
	// (WorldSession::IsConnectionIdle, WorldSession.cpp:741), armed by
	// ResetTimeOutTime (WorldSession.cpp:733).
	timeoutTime        atomic.Int64
	farTeleportPending bool
	// teleportReviveAtAck carries a deferred TELE_REVIVE_AT_TELEPORT: a far
	// teleport with the revive option resurrects at half health after the
	// map switch, at the worldport ack (MovementHandler.cpp:145-146), not
	// at initiation. Same-map teleports revive inline (Player.cpp:1749).
	teleportReviveAtAck bool
	pendingDeserterCast bool
	// pendingBGDelayedOps carries the DELAYED_BG_MOUNT_RESTORE,
	// DELAYED_BG_TAXI_RESTORE and DELAYED_BG_GROUP_RESTORE bits that
	// Player::TeleportToBGEntryPoint schedules (Player.cpp:1901-1903)
	// before the entry-point TeleportTo; the far ack fires them via
	// processDelayedOperations (Player::ProcessDelayedOperations,
	// Player.cpp:1921-1944). C++ schedules all three together and each
	// arm checks its own condition, so one flag covers the set.
	pendingBGDelayedOps          bool
	farTeleportOriginOrientation float32
	farTeleportOriginMap         uint32
	farTeleportOriginInstanceID  uint32
	nearTeleportPending          bool
	nearTeleportDest             nearTeleportDestination
	// delayTeleportDepth / pendingTeleport mirror Player::TeleportTo's
	// delayed-teleport model (Player.h:2474-2504, Player.cpp:1058-1060,
	// :1376-1377, :1730-1740, :1789-1799): while the depth is nonzero
	// the session is inside a delay window (spell-effect resolution,
	// quest-reward grants) and TeleportTo only saves the destination;
	// the drain after the window executes it, alive players only.
	// A counter, not a bool, so nested casts drain only at the
	// outermost exit.
	delayTeleportDepth           int
	pendingTeleport              *pendingTeleportRequest
	initialLoginPending          bool
	initialLoginFirst            bool
	temporaryUnsummonedPetNumber uint32
	// oldPetSpell mirrors Player::m_oldpetspell (Player.h:2510, set at
	// Player.cpp:25719): the creating spell of the temporarily unsummoned
	// pet, so RemovePet can refund its reagents when no live pet exists.
	oldPetSpell uint32
	// instanceValid mirrors Player::m_InstanceValid (Player.h, init true at
	// Player.cpp:324): false while the player sits in a dungeon instance
	// without a valid group/instance bind, driving the homebind countdown.
	instanceValid bool
	// loggingOut mirrors WorldSession::m_playerLogout: set after the first
	// LogoutPlayer drain loop (WorldSession.cpp:499-502) and cleared at
	// :641, so it covers the logout body but not the first drain.
	// teleportTo gates its transfer packets on it.
	loggingOut bool
	// homebindTimerMs mirrors Player::m_HomebindTimer: remaining milliseconds
	// before an invalid-instance player is ported to the nearest graveyard
	// (Player::UpdateHomebindTime, Player.cpp:22106-22147).
	homebindTimerMs uint32
	// nextSave mirrors Player::m_nextSave (Player.h): the countdown to the
	// next periodic SaveToDB, reset to CONFIG_INTERVAL_SAVE by every save
	// (Player.cpp:19512) and randomized at login (Player.cpp:17840-17842).
	nextSave time.Duration
	// petRenameAllowed tracks UNIT_CAN_BE_RENAMED (UnitDefines.h:116) per pet
	// GUID: set by SPELL_EFFECT_ALLOW_RENAME_PET (159,
	// SpellEffects.cpp:5525) and consumed by the pet rename opcode gate
	// (PetHandler.cpp:601); cleared after a successful rename
	// (PetHandler.cpp:624). Freshly tamed pets carry the flag implicitly via
	// the character_pet.renamed == 0 arm (Pet.cpp:267/841).
	petRenameAllowed             map[uint64]bool
	randomBGWinner               bool
	bgData                       battlegroundLoginData
	instanceLockTimes            map[uint32]int64
	lfgPartyMembersAtJoin        uint8 // LfgPlayerData::m_NumberOfPartyMembersAtJoin (LFGPlayerData.h:75): source group size at proposal success (LFGMgr.cpp:1286-1289); 0 = unknown, FinishDungeon maps it to the fallback 4
	player                       *playerState
	visiblePlayersMu             sync.Mutex
	visiblePlayers               map[uint64]struct{}
	visibleTransportPassengersMu sync.Mutex
	visibleTransportPassengers   map[uint64]uint64
	visibleDynObjectsMu          sync.Mutex
	visibleDynObjects            map[uint64]struct{}
	logoutAt                     time.Time
	logoutFlagsApplied           bool
	gameTimeStartedAt            time.Time
	loginGameTimeMS              uint32
	writeMu                      sync.Mutex
	movementMu                   sync.RWMutex
	captureUpdatePackets         bool
	traceStatePrefix             string
	loginCreateBlock             []byte
	capturedUpdatePackets        []*protocol.Packet
	selection                    uint64
	auras                        map[uint32]struct{}
	auraSlots                    map[uint32]uint8
	activeAuras                  map[uint32]*activeAura
	// spellImmuneRows mirrors Unit::m_spellImmune (Unit.cpp:8268) for the
	// player: key (op<<32|type), value = granting spell ids. The creature
	// twin is motion.ScriptSpellImmune; this holds only rows written by
	// spell_linked_spell negative apply arms (SpellAuras.cpp:1341) until a
	// player-side script bridge needs more. Guarded by spellImmuneMu.
	spellImmuneRows map[uint64][]uint32
	spellImmuneMu   sync.Mutex
	// scriptUnitState mirrors Unit::m_state (Unit.h:830-832) for the
	// player half of the Eluna Has/Add/ClearUnitState trio
	// (lua_unit_state.go): bits AddUnitState wrote for states with no
	// live engine leg. Session lifetime only, like the spell-immune
	// rows above; never persisted.
	scriptUnitState uint32
	// playerScriptMoveType / playerScriptMoveEnds stamp the in-flight
	// player script spline (lua_player_spline.go): the MovementGeneratorType
	// GetMovementType reports while the spline runs, mirroring motion's
	// ScriptMoveType/MoveEnds pair. Session lifetime only, never persisted.
	playerScriptMoveType uint32
	playerScriptMoveEnds time.Time
	// playerChaseTargetGUID / playerChaseDist / playerChaseAngle and
	// the playerFollow trio are the MotionMaster::MoveChase /
	// MoveFollow ACTIVE slots for players (lua_player_spline.go):
	// the creature motion ScriptChase/ScriptFollow slots' twin,
	// stepped by the world tick, mutually exclusive, cleared by
	// MoveClear/MoveExpire (MotionMaster::Clear) and by MoveTo /
	// MoveJump / MoveFleeing (ACTIVE replacement), never by
	// MoveStop (Unit::StopMoving removes no generator).
	// playerConfused and playerFleeing are the mutually exclusive
	// HIGHEST-priority MoveConfused / MoveFleeing generators, with
	// playerControlNextAt their shared timer (traveltime + 800-1500ms).
	// Session lifetime only, never persisted.
	playerChaseTargetGUID     uint64
	playerChaseDist           float32
	playerChaseAngle          float32
	playerFollowTargetGUID    uint64
	playerFollowDist          float32
	playerFollowAngle         float32
	playerConfused            bool
	playerConfusedOrigin      pathVec
	playerFleeing             bool
	playerFleeTargetGUID      uint64
	playerControlNextAt       time.Time
	playerControlSpeedPending bool
	playerSpline              playerSplineRun
	legSpline                 atomic.Pointer[moveSpline]
	// factionNativeAfterRemove mirrors Unit::RestoreFaction in the
	// AuraEffect::HandleAuraModFaction remove leg (SpellAuraEffects.cpp:4808):
	// removing a 243 aura restores the native faction unconditionally, even
	// while a second 243 aura remains. Set on 243 remove, cleared on 243 apply.
	factionNativeAfterRemove bool
	// skillTempBonus / skillTalentBonus mirror Player::m_skillBonus
	// (Player.cpp:6024-6041): the temporary (30) and permanent talent (98)
	// skill bonuses from HandleAuraModSkill, keyed by skill id.
	skillTempBonus   map[uint32]int32
	skillTalentBonus map[uint32]int32
	// itemSetEff mirrors Player::ItemSetEff (Player.h): the item sets with
	// at least one equipped piece, keyed by set id — the set bonus spell
	// tracking AddItemsSetItem/RemoveItemsSetItem (Item.cpp) maintain.
	itemSetEff                map[uint32]*itemSetEffect
	spellMods                 [spellModOpCount][]*spellModifier // Player::m_spellMods, guarded by castMu
	spellModTaking            []*spellModTakingContext          // Player::m_spellModTakingSpell as a stack, guarded by castMu
	ownerPetAuraMu            sync.Mutex
	ownerPetAuraSources       map[ownerPetAuraKey]ownerPetAuraSource
	ownerPetAuraSourcesLoaded bool
	scale                     float32
	emoteState                uint32
	playerLocked              bool
	rooted                    bool
	// rootTimes mirrors Unit::m_rootTimes (Unit.cpp:11582-11680): the
	// root/unroot packet counter, incremented on apply only while
	// already nonzero and on every unroot. Zero until the first
	// unroot, so the first root after connect sends counter 0.
	rootTimes uint32
	// rootedByScript marks a root held by the Lua SetRooted leg
	// (session.setRooted), so the stun-remove leg can tell a
	// script-held root from a stun-held one when deciding whether
	// to send the unroot packet (Unit::SetStunned, Unit.cpp:11617).
	rootedByScript bool
	// rootedBitCleared: .debug moveflags wholesale overwrite dropped
	// the ROOT bit while the controlled state stands (cs_debug.cpp:
	// 1290-1291); movementInfoForCreate suppresses its derived ROOT
	// bit until a root apply re-sets it.
	rootedBitCleared bool
	// forcedSpeedChanges mirrors Player::m_forced_speed_changes (Player.h:2023):
	// pending forced-speed-change ACKs per UnitMoveType, incremented for every
	// real SMSG_FORCE_*_SPEED_CHANGE sent.
	forcedSpeedChanges [9]uint8
	// gmSpeedRates is the Go analog of Unit::m_speed_rate (Unit.cpp:376):
	// the per-UnitMoveType rate multiplier, 0 when unset. The aura system
	// writes through the same slot (C++ UpdateSpeed ends in SetSpeedRate),
	// so a .modify speed override is transient by design — the next
	// aura-driven recompute for that type overwrites it, exactly like C++.
	gmSpeedRates [9]float32
	// gmSpeedRatesKnown marks a stored gmSpeedRates entry as a live
	// override: C++ SetSpeedRate clamps a negative rate to 0 and STORES it
	// (Unit.cpp:8823-8830), so a stored 0 is an active speed-0 override,
	// not "cleared" — without the flag it would be indistinguishable from
	// unset and movementSpeeds() would fall back to the aura speed.
	gmSpeedRatesKnown [9]bool
	// lastEffectiveSpeeds banks the last absolute speed actually sent
	// per UnitMoveType (the m_speed_rate value SetSpeedRate's
	// no-op-on-unchanged gate compares against, Unit.cpp:8827), so an
	// aura recompute that lands on the same speed sends no packet and
	// registers no forced-speed-change ACK.
	lastEffectiveSpeeds      [9]float32
	lastEffectiveSpeedsKnown [9]bool
	attackTarget             uint64
	// meleeAttackSuppressed is !UNIT_STATE_MELEE_ATTACKING for the
	// current attackTarget (Unit::Attack meleeAttack=false / same-
	// victim toggle off, Unit.cpp:5686-5723): the victim stays
	// m_attacking but no melee swings fire. Inverted storage keeps
	// every engine engage path (opcode, charge) melee by default.
	meleeAttackSuppressed bool
	duelPartner           uint64
	// duelInitiator is the DuelInfo::Initiator analog (Player.h:239-248): true
	// when this session cast the duel challenge (Spell::EffectDuel). Only the
	// challenged party may accept (DuelHandler.cpp:27).
	duelInitiator bool
	// duelMounted is the DuelInfo::IsMounted analog (Player.h:241): captured at
	// duel challenge time — true only for the Argent Tournament joust duel spell
	// 62875 (SpellEffects.cpp:3866-3868). Read by achievement_tilted.
	duelMounted bool
	// duelCountdown is the DUEL_STATE_COUNTDOWN analog: the accept was
	// processed and the 3s StartTime is ticking (DuelHandler.cpp:44-49).
	duelCountdown    bool
	duelArbiterX     float32
	duelArbiterY     float32
	duelArbiterZ     float32
	duelOutOfBounds  time.Time
	lastSwing        time.Time
	lastOffhandSwing time.Time
	lastRangedSwing  time.Time
	// mainSwingState / offhandSwingState / rangedSwingState remember
	// the last swing interval per timer so a haste change mid-swing
	// rescales the remaining time (Unit::ApplyAttackTimePercentMod,
	// Unit.cpp:10847-10864; swingTimerState in melee_stats.go).
	mainSwingState    swingTimerState
	offhandSwingState swingTimerState
	rangedSwingState  swingTimerState

	// duel_reset.cpp pre-duel snapshots: SaveHealthBeforeDuel /
	// SaveManaBeforeDuel / SpellHistory::SaveCooldownStateBeforeDuel.
	// Captured at duel start, restored at duel end when the reset
	// configs are enabled. Own alignment section (blank-line split)
	// so the duel/lastSwing sections above stay untouched.
	duelHealthBefore    uint32
	duelManaBefore      uint32
	duelCooldownsBefore []spellCooldown
	// swingErrorMsg is the m_swingErrorMsg latch (Player.cpp): 0 = no
	// swing error sent, 1 = SMSG_ATTACK_SWING_NOT_IN_RANGE sent,
	// 2 = SMSG_ATTACK_SWING_BAD_FACING sent. A new error packet goes out
	// only when the state changes; a landed swing resets it to 0.
	swingErrorMsg             uint8
	autoRepeatSpell           uint32
	autoRepeatTarget          uint64
	autoRepeatFirstCast       bool // m_AutoRepeatFirstCast (Unit.cpp:3043): first cast after (re)starting autorepeat waits >=500ms
	isMoving                  bool
	isFalling                 bool
	isFallingFar              bool // MOVEMENTFLAG_FALLING_FAR (UnitDefines.h:236): the STUCK-spell movement exemptions key on this flag exactly (Spell.cpp:3814, 5319)
	runtimeCanFly             bool // last flight state sent by sendRuntimeFlightStateMode; its true→false transition starts the MoveFall leg
	lastMovementInfo          movementInfo
	lastMovementInfoSet       bool
	transportContactProbeGUID uint64
	transportContactProbeAt   time.Time
	lastFallZ                 float32
	lastFallTime              uint32
	isSwimming                bool
	breathTimer               int32
	lastBreathTick            time.Time
	inDarkWater               bool
	darkWaterCell             int64
	inLava                    bool // Player::ProcessTerrainStatusUpdate UNDERWATER_INLAVA (Player.cpp:24547-24551)
	fireTimer                 int32
	lastFireTick              time.Time
	drunkTimerMs              int32 // Player::Update m_drunkTimer (Player.cpp:1284-1287): accumulates while drunk, reset only by HandleSobering
	lastDrunkTick             time.Time
	lastLiquidEntry           uint32 // LiquidType entry of the liquid the player last swam in (Unit::_lastLiquid, Unit.cpp:3307-3318)
	fatigueTimer              int32
	lastFatigueTick           time.Time
	lastRegenTick             time.Time
	lastFoodEmote             time.Time // Player::RegenerateAll food-emote timer (Player.cpp:2086-2111): the 5s visual check, advanced on the 2s regen tick like m_foodEmoteTimerCount += m_regenTimer
	lastRestBonusUpdate       time.Time
	innTriggerID              uint32
	// Player::_restFlagMask (Player.h:2403): one bit per rest source —
	// tavern, city, faction area — so a source that neither sets nor
	// clears (hostile non-sanctuary capital, Player.cpp:7251-7256) keeps
	// its bit instead of the whole flag being recomputed away.
	restFlagMask              uint32
	lastCastTime              time.Time
	lastCombatTime            time.Time
	petCombatFlagSent         bool // last UNIT_FLAG_PET_IN_COMBAT value the tick reconciler (updatePetCombatFlags) pushed for this player; other values paths fold the same derivation, so a stale tracker only costs one redundant flags update
	contestedPVPEnd           time.Time
	loadedCorpseBones         bool
	pvpEnd                    time.Time
	pvpHostile                bool
	areaID                    uint32
	lastZoneUpdate            time.Time
	logoutHook                bool
	questStatusSent           bool
	timeSyncNextCounter       uint32
	timeSyncDue               time.Time
	timeSyncClockDelta        int64
	timeSyncClockDeltaQueue   []timeSyncSample
	timeSyncPending           map[uint32]uint32
	gossip                    *gossipMenuState
	gossipClosed              bool
	channels                  map[string]struct{}
	channelOrder              []string // join order of channels: reference Player::GetJoinedChannels is a join-ordered std::list, and GetChannelForPlayerByNamePart returns the first joined prefix match
	tutorials                 [8]uint32
	tutorialsInDB             bool
	unreadMails               uint32
	nextMailDelivery          int64
	activeLoot                *activeLootState
	trade                     *playerTradeState
	suppressEquipErrors       bool // set while a C++-silent path (equipment-set use SwapItem) reuses a packet-sending helper: sendEquipError drops instead of answering
	diminishing               [DiminishingMax]diminishingReturn
	procICD                   map[uint32]time.Time
	triggeredNoProcEvents     int
	triggeredByAuraCast       bool    // Spell::m_triggeredByAuraSpell (Spell.h:808) — set when the triggered cast below was triggered by an aura proc (AuraEffect::HandleProcTriggerSpellAuraProc passes the triggering effect, SpellAuraEffects.cpp:5706); consumed at castSpellDirectWithOverrides entry so nested triggered casts start plain, matching the per-Spell-object lifetime. Selects the triggered DR group variant in PreprocessSpellHit (Spell.cpp:2798).
	triggeredByAuraSpell      uint32  // pending Spell::m_triggeredByAuraSpell (Spell.cpp:3068): the aura spell ID whose proc trigger is about to cast, set alongside triggeredByAuraCast; consumed at castSpellDirectWithOverrides entry into castTriggerAuraSpell so nested triggered casts start plain, matching the per-Spell-object lifetime.
	castTriggerAuraSpell      uint32  // in-cast Spell::m_triggeredByAuraSpell (Spell.cpp:3068): the aura spell ID that triggered the innermost live triggered cast (0 when the cast was not triggered by an aura); proc event builders copy it into procEventInfo.triggeredByAuraSpell, with save/restore for nested casts mirroring the per-Spell-object lifetime.
	triggeredByAuraCasterGUID uint64  // pending original caster of a triggered cast (Spell::GetOriginalCaster, Spell.h:563): the GUID of the aura caster whose proc trigger is about to cast, set alongside triggeredByAuraSpell; consumed at castSpellDirectWithOverrides entry into castTriggerAuraCasterGUID so nested triggered casts start plain, matching the per-Spell-object lifetime. Feeds the Prayer of Mending Heal T9 2P leg, whose bonus reads an aura on the original caster, not the holder casting the trigger.
	castTriggerAuraCasterGUID uint64  // in-cast original caster of the innermost live triggered cast (0 when the cast was not triggered by an aura, or the trigger carried no caster); save/restore for nested casts mirroring the per-Spell-object lifetime.
	pendingLaunchCritChance   float64 // Spell::DoEffectOnLaunchTarget's m_spellValue->CriticalChance seed (Spell.cpp:7782): set by a periodic-trigger tick whose aura spell carries SPELL_ATTR4_INHERIT_CRIT_FROM_AURA (SpellAuraEffects.cpp:5059-5061, 5098-5100) to the aura's stored crit chance in probability units (0 = unset — C++ treats a zero seed as "fall back to SpellCritChanceDone", so unset and zero behave identically); consumed at castSpellDirectWithOverrides entry so nested triggered casts start plain, matching the per-Spell-object lifetime of CastSpellExtraArgs.
	pendingMaxTargets         int32   // pending CastSpellExtraArgs SPELLVALUE_MAX_TARGETS (Spell.cpp:7883-7885): set by the player CastSpellWithMaxTargets bridge to the per-cast MaxAffectedTargets override (0 = unset, DBC cap stands); consumed at castSpellDirectWithOverrides entry so nested triggered casts start plain, matching the per-Spell-object lifetime of CastSpellExtraArgs.
	// attackPowerOfArmorApplied tracks the SPELL_AURA_MOD_ATTACK_POWER_OF_ARMOR
	// (285) total currently folded into AttackPower/RangedAttackPower, so the
	// 30s periodic tick (SpellAuraEffects.cpp:5635-5641) can apply amount
	// recomputes as deltas without a full stat recalc.
	attackPowerOfArmorApplied int32
	castProcHitMask           uint32 // Spell::m_hitMask (Spell.cpp:2603) — per-target proc hit masks ORed in as the cast's damage/heal targets resolve; reset at each cast entry (finishSpellCast, the triggered-cast path, the delayed arrival closure) with save/restore for nested casts, mirroring the per-Spell-object lifetime
	procDeep                  int    // Unit::m_procDeep (Unit.h:1729) — elevated while the player's auras are evaluated for a proc event (Unit::TriggerAurasProcOnEvent, Unit.cpp:10424-10448); a hit on a proc-deep unit cannot trigger further procs (Unit::CanProc, Unit.h:1609; Spell.cpp:2441)
	extraAttacks              uint32 // Unit::m_extraAttacks (Unit.h:802) — banked SPELL_EFFECT_ADD_EXTRA_ATTACKS swings
	comboPoints               int8   // Unit::m_comboPoints (Unit.h) — banked combo points on comboTargetGUID
	comboTargetGUID           uint64 // Unit::m_comboTarget (Unit.h) — unit the combo points are banked against
	// reactiveUntil mirrors Unit::m_reactiveTimer (Unit.h:707-717):
	// per-reactive-type expiry for the ProcSkillsAndReactives arms
	// (defense / hunter-parry / overpower / wolverine-bite), each armed for
	// REACTIVE_TIMER_START (4000ms). Indexed by the reactive* constants.
	reactiveUntil      [4]time.Time
	debugAuraStateMask uint32 // .debug setaurastate override bits (Unit::ModifyAuraState twin): ORed into unitAuraStateMask except the health-derived bits, which Unit::Update re-derives every tick; reset by the no-state leg
	// prevAuraStateMask is the unitAuraStateMask at the last
	// updateAuraStateTransitions tick; bit transitions fire the
	// ModifyAuraState passive-cast / aura-purge legs (Unit.cpp:5880).
	prevAuraStateMask  uint32
	auraStatePrevKnown bool
	// stoppedAttackers stashes the creature attackers stopped by
	// the last stopPlayerCombat RemoveAllAttackers leg for the
	// sanctuary/feign evade leg that immediately follows it.
	stoppedAttackers   []uint64
	lastPotionId       uint32 // Player::m_lastPotionId (Player.h:2337) — last potion/cooldown-on-event item used in combat; blocks the next potion cast
	guildInvitedID     uint32
	guildInviterGUID   uint64
	groupID            uint64 // GUID of the group this player is in (0 = no group)
	pendingGroupLeader uint64 // GUID of the player who invited us (0 = no invite pending)
	// originalGroupID/originalSubGroup mirror Player::m_originalGroup
	// (Player.h): the pre-battleground group stashed by
	// Player::SetBattlegroundOrBattlefieldRaid (Player.cpp:24486) when the
	// player joins a BG raid, restored by
	// Player::RemoveFromBattlegroundOrBattlefieldRaid (Player.cpp:24496).
	originalGroupID  uint64
	originalSubGroup uint8
	// groupStatsDue/Init/Snapshot back the SMSG_PARTY_MEMBER_STATS delta
	// system: Player::SendUpdateToOutOfRangeGroupMembers (Player.cpp:23054)
	// on Player::Update's 5s m_groupUpdateTimer (Player.cpp:1349-1354).
	// The snapshot holds the last values pushed to out-of-range members;
	// the flush diffs it against the current values to build the C++
	// update mask (core C++ sets the same flags from Unit::SetHealth /
	// SetPower / SetMaxHealth / SetMaxPower / setPowerType / SetLevel /
	// Player::UpdatePosition / Unit::UpdateAuraForGroup and the pet arms,
	// choke points Go does not have, so the wire-identical mask is computed
	// by comparison at flush time).
	groupStatsDue      time.Time
	groupStatsInit     bool
	groupStatsSnapshot protocol.PartyMemberStatsChanged
	// grpAuraPend* accumulate the changed visible-aura slots between
	// 5s flushes — Unit::UpdateAuraForGroup's m_auraRaidUpdateMask +
	// GROUP_UPDATE_FLAG_AURAS/PET_AURAS (Unit.cpp:10974-10999), observed
	// per world tick so an apply+remove inside the window still flushes
	// and removed slots ride as spell-0 entries (GroupHandler.cpp:812-823).
	grpAuraPendMask    uint64
	grpPetAuraPendMask uint64
	grpAuraPend        bool
	grpPetAuraPend     bool
	grpAuraSeen        map[uint8]uint32
	grpPetAuraSeen     map[uint8]uint32
	grpAuraSeenInit    bool
	lastStreamX        float32
	lastStreamY        float32
	lastStreamZ        float32
	latency            atomic.Uint32
	lastPing           time.Time
	overSpeedPings     uint32
	deathExpireTime    int64
	deathTimer         time.Time
	pvpDeath           bool // PLAYER_EXTRA_PVP_DEATH analog (Player.h:450/971): Unit::Kill records it, CreateCorpse consumes it
	resurrection       *resurrectionData
	earnedAchievements map[uint32]uint32
	criteriaProgress   map[uint32]*criteriaProgressState
	timedCriteria      map[uint32]*time.Timer
	inFlight           bool
	taxiFlight         *taxiFlight
	taxiMu             sync.Mutex // guards taxiFlight, inFlight, taxiMounted and flight progress
	// taxiMounted marks a taxi flight that ran Unit::Mount
	// (SendDoFlight, TaxiHandler.cpp:115-125): the UNIT_FLAG_MOUNT
	// leg, so sendPlayerMountUpdate keeps the flag while the flight
	// runs instead of deriving it from the mounted aura alone.
	taxiMounted bool
	// lfgDesyncRedirect marks a login whose saved position was
	// relocated to homebind by the LFG groupless-desync arm
	// (LFGScripts.cpp:93-100): lfgOnMapChanged at login still runs
	// the arm's LeaveLfg + aura legs for it. Consumed (cleared) by
	// that call, and reset at the top of handlePlayerLogin.
	lfgDesyncRedirect  bool
	buyback            [12]*buybackSlot
	currentBuybackSlot uint8
	arenaTeamInvited   uint32
	bgQueues           [2]bgQueueEntry
	afkReporters       map[uint64]struct{}
	afkReportedCount   uint8     // Player::CanReportAfkDueToLimit (Player.cpp:22514): 15 reports per 5 minutes
	afkReportWindowEnd time.Time // reset point for afkReportedCount (== Player::UpdateAfkReport, Player.cpp:20715): re-armed by the world tick (updateAfkReportWindows), with the lazy check in handleReportPvPAfk as backstop
	afkIdleGen         uint64    // generation for the Idle->Inactive->kick timers: bumped on leave/logout-clear so stale timer fires no-op
	afkChainDeadline   time.Time // wall-clock fire time of the pending Idle->Inactive or Inactive->kick step; zero when no step is pending. Kept across logout so login can resume the countdown (negative auras keep counting down while logged out, Player.cpp _LoadAuras) or drop the aura when the deadline passed offline
	targetGlyphSlot    uint8
	activeCast         *activeCastState
	delayedCasts       map[uint8]*delayedCastEntry // in-flight missiles (SPELL_STATE_DELAYED, Spell.cpp:3220), castMu-guarded like activeCast; keyed by castID, stopped by the withDelayed=true interrupt arms (teleport/logout)
	nextSwing          *queuedNextSwing            // CURRENT_MELEE_SPELL slot (Unit.h:572), castMu-guarded like activeCast
	summonExpire       time.Time
	summonerGUID       uint64
	summonMap          uint32
	summonX            float32
	summonY            float32
	summonZ            float32
	summonO            float32
	summonLocSet       bool
	activeChannel      *activeChannelState
	fishingBobberGUID  uint64 // live fishing bobber: Go arms no activeChannel for fishing, so the channel-cancel paths clear it via cancelFishingBobber
	runes              *dkRuneState
	castMu             sync.Mutex
	// redirectThreatRegistry mirrors ThreatManager::_redirectRegistry
	// (ThreatManager.h): spell id -> redirect victim guid -> percent,
	// populated by SPELL_EFFECT_REDIRECT_THREAT (Spell::EffectRedirectThreat,
	// SpellEffects.cpp:5411) and consumed by the redirect leg of
	// ThreatManager::AddThreat (ThreatManager.cpp:346-373). C++ keeps the
	// registry on the unit's own ThreatManager; Go threat managers are
	// creature-side only, so the caster-side registry lives on the session.
	// redirectThreatInfo is the flattened, percent-capped view
	// (ThreatManager::UpdateRedirectInfo, ThreatManager.cpp:829-845).
	// redirectMu is a leaf lock: never held across motionMu/castMu.
	redirectMu             sync.Mutex
	redirectThreatRegistry map[uint32]map[uint64]uint32
	redirectThreatInfo     []redirectThreatTarget
	schoolLockouts         map[uint32]int64
	gcdCooldowns           map[uint32]int64 // per-category Global Cooldown expiry Unix-ms (SpellHistory::_globalCooldowns)
	weaponChangeGCDUntil   int64            // weapon-switch GCD window expiry Unix-ms (Player::m_weaponChangeTimer)
	pendingBindInstanceID  uint64
	pendingBindMapID       uint32
	pendingBindDiff        uint32
	pendingBindTimer       uint32
	pendingBindMu          sync.Mutex
	sharingQuestID         uint32
	sharingQuestSender     uint64
	// timedQuests mirrors Player::m_timedquests (Player.h:2226): the set of
	// quest IDs with a running QUEST_SPECIAL_FLAGS_TIMED timer, guarded
	// because the world tick decrements them off the handler goroutine.
	timedQuestsMu sync.Mutex
	timedQuests   map[uint32]struct{}
	warden        *wardenSession
	playerStateMu sync.RWMutex
}

// delayedCastEntry is one in-flight missile (SPELL_STATE_DELAYED):
// the finishSpellCast delayed branch's arrival timer plus the ids
// the Spell::cancel DELAYED arm's packets need. Registered on the
// session before the timer arms, so the arrival closure can never
// fire before its entry exists; a cancelled entry makes the closure
// return without running effects.
type delayedCastEntry struct {
	timer   *time.Timer
	spellID uint32
	// pet marks a server-driven pet missile: the cast already completed
	// (GO sent), and its registry key is minted server-side rather than
	// client-issued, so the cancel arms stop the timer but send no
	// CAST_FAILED for it. Instant pet casts send no START; cast-time
	// pet casts do (L8 deferral) — the missile entry is post-GO either
	// way, so the no-failure-packet rule stands.
	pet bool
}

type activeCastState struct {
	CastID       uint8
	SpellID      uint32
	Timer        *time.Timer
	UpdateTicker *time.Ticker // Spell::update model (Spell.cpp:3794-3880): the 50ms PREPARING tick running the target-removal cancel arm (Spell.cpp:3805-3811); self-terminates when the cast is no longer active
	Cancelled    bool
	StartAt      time.Time
	CastTimeMs   uint32
	Pushbacks    int
	InterruptFlg uint32
	// Target is the in-flight SpellCastTargets (m_targets). CMSG_UPDATE_MISSILE_TRAJECTORY
	// (MiscHandler.cpp:1545) mutates the current generic spell's src/dst/elevation/speed
	// mid-cast; the completion closure reads it back under castMu so client trajectory
	// updates land in the fired spell.
	Target protocol.SpellTargetData
	// HitTriggers is the PrepareTriggersExecutedOnHit snapshot (Spell.cpp:8176):
	// ADD_TARGET_TRIGGER auras present on the caster at cast completion, for
	// the on-hit trigger consumer.
	HitTriggers []spellHitTrigger
	// SelectionOrientation is the caster's orientation at target-selection
	// time (Spell::SelectImplicitCasterDestTargets). TARGET_DEST_HOME
	// (Spell.cpp:1320-1322) snapshots playerCaster->GetOrientation() at
	// selection; the hearthstone/teleport arm reads this instead of the
	// live orientation so a mid-cast turn doesn't change the landing
	// facing. Instant casts never build a cast state — selection and
	// effect coincide there, so the arm falls back to the live value.
	SelectionOrientation float32
	// Executing is the m_executedCurrently analog (Spell.h:548:
	// IsInterruptable() = !m_executedCurrently, set Spell.cpp:3315, cleared
	// 3345/3421/3526): true while finishSpellCast runs the cast's effects.
	// Unit::InterruptSpell (Unit.cpp:3140-3149) refuses any interrupt while
	// set, so self-inflicted side effects (e.g. a self-stun) cannot cancel
	// the executing cast.
	Executing bool
	// Taking is the spellmod taking context for the generic (cast-bar)
	// slot — the Go model of the C++ Spell's m_appliedMods registry for a
	// non-channeled in-progress cast. Aura::UpdateOwner
	// (SpellAuras.cpp:795-809) installs the taking wrapper from
	// FindCurrentSpellBySpellId (Unit.cpp:3227-3233), which scans all
	// current-spell slots, so a periodic aura ticking while its spell id
	// is mid-cast folds spellmods under the in-progress cast (see
	// takingContextForActiveSpell). Created with the cast state so
	// registrations accumulate across ticks like the channel's.
	Taking *spellModTakingContext
	// PowerCost is the frozen prepare-time m_powerCost (Spell.cpp:3093:
	// prepare fills it once from CalcPowerCost; CheckCast(false) at
	// _cast time and TakePower both reuse it, so a cost-modifying aura
	// applied or removed mid-cast cannot change what the cast
	// validates against or deducts). PowerCostFrozen marks a state
	// that carries one; instant casts never build a state, so
	// finishSpellCast recomputes there — same-tick, no window.
	PowerCost       uint32
	PowerCostFrozen bool
}

func (s *Server) playerSessionForGUID(guid uint64) *session {
	if s == nil || guid == 0 {
		return nil
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for current := range s.sessions {
		if current != nil && current.playerGUID == guid && current.player != nil && current.player.GUID == guid {
			return current
		}
	}
	return nil
}

type bgQueueEntry struct {
	Active           bool
	BgTypeID         uint32
	ResolvedBgTypeID uint32 // random-BG resolution: SetRandomTypeID (BattlegroundMgr.cpp:421), 0 = unresolved or non-random
	InstanceID       uint32
	ClientInstanceID uint32 // client-visible id: Battleground::GetClientInstanceID (BattlegroundMgr.cpp:325-348, display-only); InstanceID is GetInstanceID, the invited/internal id (BattlegroundQueue.cpp:442). The status packet carries this field, never InstanceID.
	JoinTime         time.Time
	Status           uint32
	ArenaType        uint8
	IsArena          bool
	IsRated          bool
	ArenaFaction     uint8
	ArenaTeamID      uint32 // rated arena team id (GroupQueueInfo::ArenaTeamId)
	ArenaTeamRating  uint32 // join-time team rating, clamped to >= 1 (BattleGroundHandler.cpp:721-722)
	ArenaGroupJoin   bool   // entry was queued by the group join path (ginfo group, not a 1-player solo ginfo)
	MapID            uint32
	StartTime        time.Time
	InviteTime       time.Time // sim-pop fire time: RemoveInviteTime (BattlegroundQueue.cpp:451), 0 = never invited
}

type battlegroundLoginData struct {
	InstanceID uint32
	// TypeID is the m_bgData.bgTypeID half of Player::SetBattlegroundId
	// (Player.cpp:23591-23595): the queued battleground type the port
	// packet carried (BattlegroundMgr.cpp:412 SetTypeID(originalBgTypeId)
	// stores the same value on the live instance) — BATTLEGROUND_RB (32)
	// for a random-queue pop, BATTLEGROUND_AA (6) for an arena, the
	// map's type otherwise. It is runtime-only like Team: the
	// character_battleground_data row carries no type column, and the
	// login restore re-derives it from the live instance
	// (Player.cpp:17603) — the arena roster's map-specific type is the
	// instance's random type, not this field.
	TypeID    uint32
	Team      uint16
	JoinX     float32
	JoinY     float32
	JoinZ     float32
	JoinO     float32
	JoinMap   uint32
	TaxiStart uint32
	TaxiEnd   uint32
	// TaxiFaction is the flight-master faction template of the saved taxi
	// (PlayerTaxi::m_flightMasterFactionId), runtime-only: the
	// character_battleground_data row carries no faction column, matching
	// C++ where the faction lives in the taxi object, not m_bgData. The
	// taxi restore rebuilds the TaxiPath string from it so the resumed
	// flight keeps the original reputation discount.
	TaxiFaction uint32
	MountSpell  uint32
	// JoinRecorded distinguishes a recorded entry point at map 0
	// (0,0,0) from the unrecorded zero tuple: C++ uses
	// MAPID_INVALID (Position.h:163) as the sentinel.
	JoinRecorded bool
}

type buybackSlot struct {
	ItemGUID  uint64
	ItemEntry uint32
	Count     uint32
	Price     uint32
	Timestamp uint32
}

type buybackEntry = buybackSlot

type account struct {
	ID          uint32
	SessionKey  []byte
	LastIP      string
	Locked      bool
	LockCountry string
	OS          string
	MuteTime    int64
	Security    uint8
	Expansion   uint8
	// Locale mirrors WorldSession's account locale (WorldSocket.cpp:267,
	// WorldSession.cpp:131-132): the raw account.locale column, taken as a
	// LocaleConstant index (0 = enUS). A missing/legacy column leaves 0.
	Locale uint8
}

func NewServer(stores *database.Set, logger *slog.Logger, realmID uint32, settings ...config.Config) *Server {
	c := config.Default()
	if len(settings) != 0 {
		c = settings[0]
	}
	server := &Server{AuthStore: stores.Auth, CharactersStore: stores.Characters, WorldStore: stores.World, Logger: logger, RealmID: realmID, Config: c, Features: NewFeatures(c, stores, logger), Data: wotlk.NewStore(filepath.Join(c.GameDataDir, "dbc")), sessions: make(map[*session]struct{}), playerLimit: c.PlayerLimit, disconnectTimes: make(map[uint32]int64), hiddenGameObjects: make(map[uint64]struct{}), auctionGetAllThrottle: make(map[uint64]int64), dynamicGameObjects: make(map[uint64]*dynamicGameObjectState), dynamicSpellObjects: make(map[uint64]*dynamicSpellObjectState), areaAuras: make(map[areaAuraKey]*areaAuraState), wsgState: make(map[uint32]*wsgBattlegroundState), abState: make(map[uint32]*abBattlegroundState), eotsState: make(map[uint32]*eotsBattlegroundState), avState: make(map[uint32]*avBattlegroundState), saState: make(map[uint32]*saBattlegroundState), icState: make(map[uint32]*icBattlegroundState), activeTotems: make(map[uint64][4]*activeTotem), creatureTotemGUIDs: make(map[uint64]uint32), creatureAuras: make(map[creatureAuraKey]map[uint32]struct{}), activeCreatureAuras: make(map[creatureAuraKey]map[uint32]*activeAura), singleCastAuras: make(map[uint64][]singleCastEntry), channels: make(map[string]*worldChannel), groups: make(map[uint64]*groupState), bgRaids: make(map[uint32][2]uint64), instanceCreatureMotion: make(map[instanceAdmissionKey]map[uint64]*creatureMotion), creatureRespawns: make(map[uint32]creatureRespawn), transports: make(map[uint32]*continentTransport), creatureLoot: make(map[lootObjectKey]*activeLootState), creatureLootOwners: make(map[lootObjectKey]lootOwnerState), pickpocketLootRestore: make(map[lootObjectKey]int64), creatureStatsCache: make(map[uint32]creatureStats), groupRolls: make(map[lootRollKey]*activeGroupRoll), lfgBoots: make(map[uint64]*lfgPlayerBoot), wardenCheckMgr: newWardenCheckMgr(), vehicleKits: make(map[uint64]*VehicleKit), vehicleSeatAddons: make(map[uint32]*VehicleSeatAddon), vehicleAccessories: make(map[uint32][]VehicleAccessory), terrainTiles: make(map[uint64][]terrainSpawn), terrainTileKnown: make(map[uint64]bool), terrainModels: make(map[string]*terrainModel), worldstates: make(map[uint32]uint64)}
	server.ticketsEnabled.Store(true)
	server.ticketsLastChange.Store(time.Now().Unix())
	if c.IPLocationFile != "" {
		locations, err := iplocation.Load(c.IPLocationFile)
		if err != nil {
			if logger != nil {
				logger.Error("IP location file load failed", "path", c.IPLocationFile, "error", err)
			}
		} else {
			server.ipLocations = locations
		}
	}
	server.Features.LFG.SetDungeonValidator(func(id uint32) bool {
		dungeon, found, err := server.Data.LFGDungeon(id)
		return err == nil && found && wotlk.IsSupportedLFGType(dungeon.TypeID)
	})
	server.Features.Scripts.SetPlayerProvider(server.luaPlayers)
	server.Features.Scripts.SetGameEventProvider(server.luaGameEventIDs)
	server.Features.Scripts.SetGameEventControlProvider(server.luaGameEventControl)
	server.Features.Scripts.SetMapProvider(server.luaMapByID)
	server.Features.Scripts.SetWorldMessageProvider(server.luaWorldMessage)
	server.Features.Scripts.SetAreaNameProvider(server.luaAreaName)
	server.Features.Scripts.SetSpellFamilyFlagsProvider(server.luaSpellFamilyFlags)
	server.Features.Scripts.SetSpellFamilyNameProvider(server.luaSpellFamilyName)
	server.Features.Scripts.SetSpellDispelTypeProvider(server.luaSpellDispelType)
	server.Features.Scripts.SetSpellPositiveProvider(server.luaSpellPositive)
	server.Features.Scripts.SetSpellItemEnchantmentProvider(server.luaSpellItemEnchantmentEffect)
	server.Features.Scripts.SetSpawnProvider(server.luaPerformIngameSpawn)
	server.Features.Scripts.SetTaxiPathProvider(server.luaAddTaxiPath)
	server.Features.Scripts.SetSendMailProvider(server.luaSendMail)
	server.Features.Scripts.SetVendorAddProvider(server.luaAddVendorItem)
	server.Features.Scripts.SetVendorRemoveProvider(server.luaVendorRemoveItem)
	server.Features.Scripts.SetVendorRemoveAllProvider(server.luaVendorRemoveAllItems)
	server.Features.Scripts.SetKickProvider(server.luaKickPlayer)
	server.Features.Scripts.SetBanProvider(server.luaBan)
	server.Features.Scripts.SetSaveAllPlayersProvider(server.luaSaveAllPlayers)
	server.worldTimeStartedAt = time.Now()
	return server
}

func (s *Server) Initialize(ctx context.Context) error {
	s.warnMissingGameData()
	s.clearOnlineState(ctx)
	if err := s.loadPlayerSecurityLimit(ctx); err != nil {
		return err
	}
	if err := s.initializeCharacterGUIDs(ctx); err != nil {
		return err
	}
	s.loadClientCacheVersion(ctx)
	s.repairGuildRankOverrides(ctx)
	s.ensureCalendarEventGuildIDs(ctx)
	s.loadCustomChannels(ctx)
	s.loadGroups(ctx)
	if err := s.Features.Initialize(ctx); err != nil {
		return err
	}
	if s.Features != nil && s.Features.Scripts != nil {
		_, _ = s.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventConfigLoad, false)
		_, _ = s.Features.Scripts.TriggerServerEvent(ctx, 14)
	}
	if s.Config.WardenEnabled {
		s.loadWardenChecks(ctx)
	}
	s.loadVehicleSeatAddons(ctx)
	s.loadVehicleAccessories(ctx)
	s.loadDungeonEncounters(ctx)
	s.loadContinentTransports(ctx)
	s.loadWorldStates(ctx)
	s.loadBattlegroundTemplates(ctx)
	s.loadPools(ctx)
	s.loadQuestPools(ctx)
	s.initOutdoorPvP(ctx)
	s.loadSmartScripts(ctx)
	s.initializeMailState(ctx)
	s.seedItemGUID(ctx)
	s.seedPetNumber(ctx)
	s.loadStoredContainerLoot(ctx)
	go s.runWorldTick(ctx)
	go s.runMailSweepLoop(ctx)
	go s.runChannelSaveLoop(ctx)
	return nil
}

// initializeMailState mirrors the mail arms of worldserver startup
// (World.cpp:2048): ObjectMgr::ReturnOrDeleteOldMails(false) — the
// CHAR_DEL_EMPTY_EXPIRED_MAIL purge (ObjectMgr.cpp:6258) of mails that expired
// with no items and an empty body, followed by the full return-or-delete sweep
// over every receiver. No sessions are connected yet, so the sweep's
// connected-receiver skip is a no-op. It also seeds the in-memory mail-ID
// generator (ObjectMgr::GenerateMailID, ObjectMgr.cpp:7319).
func (s *Server) initializeMailState(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	cdb := s.CharactersStore.DB
	if _, err := cdb.ExecContext(ctx, "DELETE FROM mail WHERE expire_time < ? AND has_items = 0 AND body = ''", time.Now().Unix()); err != nil && s.Logger != nil {
		s.Logger.Warn("mail: startup empty-expired purge failed", "error", err)
	}
	s.seedMailID(ctx)
	s.sweepExpiredMails(ctx)
}

// seedMailID loads the mail-ID generator seed from the characters database,
// mirroring ObjectMgr::LoadMailIDs (ObjectMgr.cpp:7319): _mailId starts one
// past the highest mail row id seen at startup.
func (s *Server) seedMailID(ctx context.Context) {
	s.mailIDMu.Lock()
	defer s.mailIDMu.Unlock()
	if s.mailIDReady {
		return
	}
	var highest uint32
	if s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_ = s.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM mail").Scan(&highest)
	}
	if highest >= s.mailIDNext {
		s.mailIDNext = highest + 1
	}
	if s.mailIDNext == 0 {
		s.mailIDNext = 1
	}
	s.mailIDReady = true
}

// generateMailID mirrors ObjectMgr::GenerateMailID (ObjectMgr.cpp:7366-7374):
// the next mail row id from the in-memory counter. At 0xFFFFFFFE the C++ side
// logs an error and returns 0; the Go side does the same.
func (s *Server) generateMailID() uint32 {
	s.mailIDMu.Lock()
	defer s.mailIDMu.Unlock()
	if !s.mailIDReady {
		s.mailIDReady = true
		s.mailIDNext = 1
	}
	if s.mailIDNext >= 0xFFFFFFFE {
		if s.Logger != nil {
			s.Logger.Error("mail: mail ID overflow, cannot generate new mail IDs")
		}
		return 0
	}
	id := s.mailIDNext
	s.mailIDNext++
	return id
}

// generateArenaTeamID mirrors ArenaTeamMgr::GenerateArenaTeamId
// (ArenaTeamMgr.cpp:81-89): the next arena team id from the in-memory
// counter, seeded once from MAX(arenaTeamId)+1 like ObjectMgr's startup
// SetNextArenaTeamId (ObjectMgr.cpp:7323). At 0xFFFFFFFE the C++ side
// logs an error and stops the server; the Go side logs and returns 0.
func (s *Server) generateArenaTeamID(ctx context.Context, cdb *sql.DB) uint32 {
	s.arenaTeamIDMu.Lock()
	defer s.arenaTeamIDMu.Unlock()
	if !s.arenaTeamIDReady {
		var highest uint32
		if cdb != nil {
			_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(MAX(arenaTeamId), 0) FROM arena_team").Scan(&highest)
		}
		if highest >= s.arenaTeamIDNext {
			s.arenaTeamIDNext = highest + 1
		}
		if s.arenaTeamIDNext == 0 {
			s.arenaTeamIDNext = 1
		}
		s.arenaTeamIDReady = true
	}
	if s.arenaTeamIDNext >= 0xFFFFFFFE {
		if s.Logger != nil {
			s.Logger.Error("arena: arena team ID overflow, cannot generate new arena team IDs")
		}
		return 0
	}
	id := s.arenaTeamIDNext
	s.arenaTeamIDNext++
	return id
}

// reserveMailIDs draws n consecutive mail IDs from the in-memory counter in
// one lock hold (ObjectMgr::GenerateMailID, ObjectMgr.cpp:7366-7374). The
// batch is reserved outside a RunTransaction body so a deadlock replay reuses
// the same IDs instead of consuming fresh ones per attempt.
func (s *Server) reserveMailIDs(n int) []uint32 {
	s.mailIDMu.Lock()
	defer s.mailIDMu.Unlock()
	if !s.mailIDReady {
		s.mailIDReady = true
		s.mailIDNext = 1
	}
	ids := make([]uint32, 0, n)
	for i := 0; i < n; i++ {
		if s.mailIDNext >= 0xFFFFFFFE {
			if s.Logger != nil {
				s.Logger.Error("mail: mail ID overflow, cannot generate new mail IDs")
			}
			ids = append(ids, 0)
			continue
		}
		ids = append(ids, s.mailIDNext)
		s.mailIDNext++
	}
	return ids
}

// seedItemGUID loads the item-GUID generator seed from the characters
// database, mirroring ObjectMgr::SetHighestGuids (ObjectMgr.cpp:7293-7301):
// the item counter starts one past the highest item_instance row guid seen
// at startup.
func (s *Server) seedItemGUID(ctx context.Context) {
	s.itemGUIDMu.Lock()
	defer s.itemGUIDMu.Unlock()
	if s.itemGUIDReady {
		return
	}
	var highest uint32
	if s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_ = s.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(guid), 0) FROM item_instance").Scan(&highest)
	}
	if highest >= s.itemGUIDNext {
		s.itemGUIDNext = highest + 1
	}
	if s.itemGUIDNext == 0 {
		s.itemGUIDNext = 1
	}
	s.itemGUIDReady = true
}

// seedPetNumber loads the pet-number generator seed from the characters
// database, mirroring ObjectMgr::SetHighestGuids (ObjectMgr.cpp:7293):
// _hiPetNumber starts one past the highest character_pet id seen at
// startup.
func (s *Server) seedPetNumber(ctx context.Context) {
	s.petNumberMu.Lock()
	defer s.petNumberMu.Unlock()
	if s.petNumberReady {
		return
	}
	var highest uint32
	if s.CharactersStore != nil && s.CharactersStore.DB != nil {
		_ = s.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM character_pet").Scan(&highest)
	}
	if highest >= s.petNumberNext {
		s.petNumberNext = highest + 1
	}
	if s.petNumberNext == 0 {
		s.petNumberNext = 1
	}
	s.petNumberReady = true
}

// generatePetNumber mirrors ObjectMgr::GeneratePetNumber
// (ObjectMgr.cpp:7376-7384): the next character_pet id from the
// in-memory counter. At 0xFFFFFFFE the C++ side logs an error and
// shuts the server down; the Go side logs and returns 0.
func (s *Server) generatePetNumber() uint32 {
	s.petNumberMu.Lock()
	defer s.petNumberMu.Unlock()
	if !s.petNumberReady {
		s.petNumberReady = true
		s.petNumberNext = 1
	}
	if s.petNumberNext >= 0xFFFFFFFE {
		if s.Logger != nil {
			s.Logger.Error("pet: pet number overflow, cannot generate new pet numbers")
		}
		return 0
	}
	id := s.petNumberNext
	s.petNumberNext++
	return id
}

// generateItemGUID mirrors ObjectGuidGenerator<HighGuid::Item>::Generate
// (ObjectGuid.h:300-309): the next item_instance guid from the in-memory
// counter. At GetMaxCounter(HighGuid::Item)-1 (0xFFFFFFFF-1, no entry bits)
// the C++ side runs HandleCounterOverflow; the Go side logs and returns 0.
func (s *Server) generateItemGUID() uint32 {
	s.itemGUIDMu.Lock()
	defer s.itemGUIDMu.Unlock()
	if !s.itemGUIDReady {
		s.itemGUIDReady = true
		s.itemGUIDNext = 1
	}
	if s.itemGUIDNext >= 0xFFFFFFFE {
		if s.Logger != nil {
			s.Logger.Error("object: item GUID counter overflow, cannot generate new item GUIDs")
		}
		return 0
	}
	guid := s.itemGUIDNext
	s.itemGUIDNext++
	return guid
}

// generateItemGUIDRange reserves count consecutive item_instance guids and
// returns the first one, for multi-stack creates that need a guid block up
// front (the old code read MAX(guid) once and added offsets).
func (s *Server) generateItemGUIDRange(count uint64) (uint32, bool) {
	if count == 0 {
		return 0, true
	}
	s.itemGUIDMu.Lock()
	defer s.itemGUIDMu.Unlock()
	if !s.itemGUIDReady {
		s.itemGUIDReady = true
		s.itemGUIDNext = 1
	}
	if count > uint64(0xFFFFFFFE-s.itemGUIDNext) {
		if s.Logger != nil {
			s.Logger.Error("object: item GUID counter overflow, cannot reserve item GUID range")
		}
		return 0, false
	}
	base := s.itemGUIDNext
	s.itemGUIDNext += uint32(count)
	return base, true
}

// runMailSweepLoop mirrors the WUPDATE_AUCTIONS mail arm (World.cpp:2374-2385):
// ReturnOrDeleteOldMails(true) fires every 24 hours, first at the next
// CleanOldMailTime hour (default 04:00 local, clamped to 0-23 like the C++
// config load at World.cpp:1032-1036).
func (s *Server) runMailSweepLoop(ctx context.Context) {
	if s == nil {
		return
	}
	hour := int(s.Config.CleanOldMailTime) % 24
	now := time.Now()
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	timer := time.NewTimer(next.Sub(now))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.sweepExpiredMails(ctx)
			timer.Reset(24 * time.Hour)
		}
	}
}

// repairGuildRankOverrides mirrors the tail of Guild::Load
// (Guild.cpp:2118-2124): when Guild.AllowMultipleGuildMaster is false (the
// default), every member holding GR_GUILDMASTER (rank 0) who is not the
// recorded leader is demoted to GR_OFFICER (rank 1). C++ applies this per
// guild at startup while loading all guilds; the Go server keeps no
// in-memory guild registry, so the same demotion runs as a single startup
// pass over the character database before any session attaches (no players
// are connected yet, so the in-memory SetRank side of
// Guild::Member::ChangeRank has nothing to update). A failure here must not
// fail startup, so it only logs.
func (s *Server) repairGuildRankOverrides(ctx context.Context) {
	if s == nil || s.Config.AllowMultipleGuildMaster {
		return
	}
	if s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	res, err := s.CharactersStore.DB.ExecContext(ctx,
		"UPDATE guild_member SET `rank` = 1 WHERE `rank` = 0 AND guid <> (SELECT leaderguid FROM guild WHERE guild.guildid = guild_member.guildid)")
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("guild rank repair failed", "error", err)
		}
		return
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 && s.Logger != nil {
		s.Logger.Info("demoted non-leader guildmasters", "count", n)
	}
}

func (s *Server) loadPlayerSecurityLimit(ctx context.Context) error {
	if s == nil || s.AuthStore == nil || s.AuthStore.DB == nil {
		return nil
	}
	var level uint8
	err := s.AuthStore.DB.QueryRowContext(ctx, "SELECT allowedSecurityLevel FROM realmlist WHERE id = ?", s.RealmID).Scan(&level)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if level >= 4 {
		level = 0
	}
	s.allowedSecurityLevel = level
	return nil
}

func (s *Server) initializeCharacterGUIDs(ctx context.Context) error {
	s.characterGUIDMu.Lock()
	defer s.characterGUIDMu.Unlock()
	if s.characterGUIDReady {
		return nil
	}
	highest, err := highestCharacterGUID(ctx, s.CharactersStore.DB)
	if err != nil {
		return err
	}
	if highest > s.characterGUIDNext {
		s.characterGUIDNext = highest
	}
	s.characterGUIDReady = true
	return nil
}

func (s *Server) allocateCharacterGUID(ctx context.Context) (uint64, error) {
	if err := s.initializeCharacterGUIDs(ctx); err != nil {
		return 0, err
	}
	s.characterGUIDMu.Lock()
	defer s.characterGUIDMu.Unlock()
	if s.characterGUIDNext >= uint64(^uint32(0)) {
		return 0, fmt.Errorf("player GUID space exhausted")
	}
	s.characterGUIDNext++
	return s.characterGUIDNext, nil
}

func (s *Server) warnMissingGameData() {
	if s == nil || s.Logger == nil || s.Config.GameDataDir == "" {
		return
	}
	dbcDir := filepath.Join(s.Config.GameDataDir, "dbc")
	required := []string{"ChrRaces.dbc", "ChrClasses.dbc", "Spell.dbc", "Map.dbc"}
	missing := make([]string, 0, len(required))
	for _, name := range required {
		if _, err := os.Stat(filepath.Join(dbcDir, name)); err != nil {
			missing = append(missing, name)
		}
	}
	if len(missing) != 0 {
		s.Logger.Warn("DBC-backed game data is incomplete", "directory", dbcDir, "missing", strings.Join(missing, ","))
	}
}

func (s *Server) loadClientCacheVersion(ctx context.Context) {
	if s == nil {
		return
	}
	if s.Config.ClientCacheVersion != 0 {
		s.clientCacheVersion = s.Config.ClientCacheVersion
		return
	}
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	var cacheID sql.NullInt64
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT cache_id FROM version LIMIT 1").Scan(&cacheID); err == nil && cacheID.Valid && cacheID.Int64 > 0 {
		s.clientCacheVersion = uint32(cacheID.Int64)
	}
}

func (s *Server) clearOnlineState(ctx context.Context) {
	if s == nil {
		return
	}
	if s.AuthStore != nil && s.AuthStore.DB != nil {
		if _, err := s.AuthStore.DB.ExecContext(ctx, "UPDATE account SET online = 0 WHERE online > 0 AND id IN (SELECT acctid FROM realmcharacters WHERE realmid = ?)", s.RealmID); err != nil && s.Logger != nil {
			s.Logger.Warn("failed to clear online account state", "error", err)
		}
	}
	if s.CharactersStore != nil && s.CharactersStore.DB != nil {
		if _, err := s.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET online = 0 WHERE online <> 0"); err != nil && s.Logger != nil {
			s.Logger.Warn("failed to clear online character state", "error", err)
		}
		if _, err := s.CharactersStore.DB.ExecContext(ctx, "UPDATE character_battleground_data SET instanceId = 0"); err != nil && s.Logger != nil {
			s.Logger.Warn("failed to reset battleground instance state", "error", err)
		}
	}
}

func (s *Server) Stop() {
	if s == nil {
		return
	}
	s.closed.Store(true)
	s.stopEvent.Store(true)
	s.stopOnce.Do(func() {
		if s.Features != nil && s.Features.Scripts != nil {
			_, _ = s.Features.Scripts.TriggerServerEvent(context.Background(), 15)
		}
		s.sessionsMu.RLock()
		var sessions []*session
		for sess := range s.sessions {
			sessions = append(sessions, sess)
		}
		s.sessionsMu.RUnlock()
		for _, sess := range sessions {
			if sess != nil && sess.conn != nil {
				_ = sess.conn.Close()
			}
		}
		s.abMu.RLock()
		abs := make([]*abBattlegroundState, 0, len(s.abState))
		for _, state := range s.abState {
			abs = append(abs, state)
		}
		s.abMu.RUnlock()
		for _, state := range abs {
			if state == nil {
				continue
			}
			state.mu.Lock()
			for i := range state.Nodes {
				if state.Nodes[i].CaptureTimer != nil {
					state.Nodes[i].CaptureTimer.Stop()
					state.Nodes[i].CaptureTimer = nil
				}
			}
			state.mu.Unlock()
		}
		s.avMu.RLock()
		avs := make([]*avBattlegroundState, 0, len(s.avState))
		for _, state := range s.avState {
			avs = append(avs, state)
		}
		s.avMu.RUnlock()
		for _, state := range avs {
			if state == nil {
				continue
			}
			state.mu.Lock()
			for i := range state.Nodes {
				if state.Nodes[i].CaptureTimer != nil {
					state.Nodes[i].CaptureTimer.Stop()
					state.Nodes[i].CaptureTimer = nil
				}
			}
			state.mu.Unlock()
		}
		s.icMu.RLock()
		ics := make([]*icBattlegroundState, 0, len(s.icState))
		for _, state := range s.icState {
			ics = append(ics, state)
		}
		s.icMu.RUnlock()
		for _, state := range ics {
			if state == nil {
				continue
			}
			state.mu.Lock()
			for i := range state.Nodes {
				if state.Nodes[i].CaptureTimer != nil {
					state.Nodes[i].CaptureTimer.Stop()
					state.Nodes[i].CaptureTimer = nil
				}
			}
			state.mu.Unlock()
		}
		s.eotsMu.RLock()
		eotss := make([]*eotsBattlegroundState, 0, len(s.eotsState))
		for _, state := range s.eotsState {
			eotss = append(eotss, state)
		}
		s.eotsMu.RUnlock()
		for _, state := range eotss {
			if state == nil {
				continue
			}
			state.mu.Lock()
			if state.FlagReturnTimer != nil {
				state.FlagReturnTimer.Stop()
				state.FlagReturnTimer = nil
			}
			if state.FlagRespawnTimer != nil {
				state.FlagRespawnTimer.Stop()
				state.FlagRespawnTimer = nil
			}
			state.mu.Unlock()
		}
		s.wsgMu.RLock()
		wsgs := make([]*wsgBattlegroundState, 0, len(s.wsgState))
		for _, state := range s.wsgState {
			wsgs = append(wsgs, state)
		}
		s.wsgMu.RUnlock()
		for _, state := range wsgs {
			if state == nil {
				continue
			}
			state.mu.Lock()
			if state.AllianceReturnTimer != nil {
				state.AllianceReturnTimer.Stop()
				state.AllianceReturnTimer = nil
			}
			if state.HordeReturnTimer != nil {
				state.HordeReturnTimer.Stop()
				state.HordeReturnTimer = nil
			}
			state.mu.Unlock()
		}
		s.objectsMu.Lock()
		for _, dyn := range s.dynamicGameObjects {
			if dyn == nil {
				continue
			}
			if dyn.AutoCloseTimer != nil {
				dyn.AutoCloseTimer.Stop()
				dyn.AutoCloseTimer = nil
			}
			if dyn.DespawnTimer != nil {
				dyn.DespawnTimer.Stop()
				dyn.DespawnTimer = nil
			}
			if dyn.RespawnTimer != nil {
				dyn.RespawnTimer.Stop()
				dyn.RespawnTimer = nil
			}
		}
		s.objectsMu.Unlock()
		s.auraMu.Lock()
		for _, auras := range s.activeCreatureAuras {
			for _, aura := range auras {
				if aura == nil {
					continue
				}
				aura.Stopped = true
				if aura.Timer != nil {
					aura.Timer.Stop()
				}
				if aura.TickTimer != nil {
					aura.TickTimer.Stop()
				}
			}
		}
		s.auraMu.Unlock()
		s.lootMu.Lock()
		for _, roll := range s.groupRolls {
			if roll != nil && roll.Timer != nil {
				roll.Timer.Stop()
			}
		}
		s.lootMu.Unlock()
		// C++ Eluna::CloseLua fires ELUNA_EVENT_ON_LUA_STATE_CLOSE (16) just
		// before destroying the bindings at teardown (LuaEngine.cpp:202),
		// after WORLD_EVENT_ON_SHUTDOWN (15) — so it closes the Lua state
		// after every other shutdown trigger above has run.
		if s.Features != nil && s.Features.Scripts != nil {
			_, _ = s.Features.Scripts.TriggerServerEvent(context.Background(), scripting.ServerEventLuaStateClose)
		}
	})
}

func (s *Server) loadWardenChecks(ctx context.Context) {
	if s.wardenCheckMgr == nil {
		s.wardenCheckMgr = newWardenCheckMgr()
	}
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		if err := s.wardenCheckMgr.loadChecks(ctx, s.WorldStore.DB, s.Config.WardenClientCheckFailAction); err != nil {
			s.Logger.Error("failed to load warden checks", "error", err)
		}
	}
	if s.CharactersStore != nil && s.CharactersStore.DB != nil {
		if err := s.wardenCheckMgr.loadOverrides(ctx, s.CharactersStore.DB); err != nil {
			s.Logger.Error("failed to load warden action overrides", "error", err)
		}
	}
}

func (s *Server) updateWardenSessions(ctx context.Context, diff time.Duration) {
	if !s.Config.WardenEnabled {
		return
	}
	s.sessionsMu.RLock()
	var wardenSessions []*wardenSession
	for sess := range s.sessions {
		if sess.warden != nil {
			wardenSessions = append(wardenSessions, sess.warden)
		}
	}
	s.sessionsMu.RUnlock()

	for _, w := range wardenSessions {
		w.update(diff)
	}
}

func (s *Server) runWorldTick(ctx context.Context) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	lastUpdate := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			diff := now.Sub(lastUpdate)
			lastUpdate = now
			if s.Features != nil && s.Features.Scripts != nil {
				_ = s.Features.Scripts.Tick(ctx, 100)
				_, _ = s.Features.Scripts.TriggerServerEvent(ctx, 13, uint32(100))
			}
			s.updateShutdownTimer(ctx, now)
			s.updateContinentTransports(now)
			s.updateGameObjectSmartAI(ctx, now)
			s.updateWeather(ctx, now)
			s.updateTimeSync(now)
			s.updateMailDeliveries(ctx, now.Unix())
			// Map::Update processes due respawns before visiting cells
			// (Map.cpp:783-793), so a creature respawned this tick
			// steps this tick.
			if !s.respawnTimesLoaded {
				s.cleanupExpiredInstanceSaves(ctx)
				s.loadCreatureRespawnTimes(ctx)
				s.loadNotSpawnedGameObjects(ctx)
				s.loadGameObjectRespawnTimes(ctx)
				s.respawnTimesLoaded = true
			}
			s.processCreatureRespawns(ctx, now)
			s.updateActiveCreatures(ctx)
			s.updatePetRuntime(ctx, now, diff)
			s.updateDynamicSpellAuras(ctx, now)
			s.updatePlayerCombat(ctx)
			s.updatePetCombatFlags()
			s.updateAuraStateTransitions(ctx)
			s.updatePlayerScriptMovement(now)
			s.updateContestedPvP(now, diff)
			s.updatePvPFlags(now)
			s.updateAfkReportWindows(now)
			s.updatePlayerRegeneration(ctx, now)
			s.updateExpiredMutes(ctx)
			s.flushGroupMemberStats(ctx, now)
			s.updateGroupLeaderOfflineTimers(now)
			s.updateLFGBootVotes(now)
			s.updateLFGRoleCheckExpiry(now)
			s.updateLFGProposalExpiry(now)
			s.updateLFGFindGroups()
			s.updateLFGQueueTimers(now, diff)
			s.updateRestedBonuses(ctx, now)
			s.processCreatureCorpseRemovals(ctx, now)
			s.processEvadeDespawns(ctx, now)
			s.updatePlayerDeathTimers(ctx, now)
			// Player::Update (Player.cpp:1096-1113): the timed-quest timers
			// tick down on the player update; expiry calls FailQuest.
			s.updateTimedQuests(ctx, diff)
			s.updateGuildDailyResets(ctx, now)
			// World::Update (World.cpp:2352) runs CheckQuestResetTimes
			// on every update: daily/weekly/monthly quest rows reset on
			// schedule, seasonal rows on event start (see
			// applyGameEventTransition).
			s.checkQuestResetTimes(ctx, now)
			s.updatePendingInstanceBinds(ctx, diff)
			s.updateSpiritHealerResurrectWaves(ctx, now)
			s.updateCorpseExpiry(ctx)
			s.updateItemDurations(ctx)
			s.updateEnchantTimes(ctx)
			s.updateSoulboundTradeItems(ctx)
			s.updatePlayerUnderwater(ctx, now)
			s.updatePlayerSobering(ctx, now)
			s.updateInstanceResets(ctx, now)
			s.updateEmptyInstanceUnloads(ctx, now)
			s.updateHomebindTimers(ctx, diff)
			s.updatePlayerAutosaves(ctx, diff)
			s.sweepIdleConnections(now)
			s.updateArenaBattles(now)
			s.updateAVBattles(now)
			s.updateOutdoorPvP(ctx, diff)
			s.TickWG(ctx, diff)
			s.updateEOTSBattles(now)
			s.updateSABattles(now)
			s.updateICBattles(now)
			s.updateBattlegroundWaitLeave(ctx, now)
			s.pruneBGOfflineHolders(now)
			s.updateBattlegroundPrematureFinish(now)
			s.updateInstanceScriptTicks(ctx, diff)
			// Map::Update's scripts leg (Map.cpp:884-888) runs after
			// SendObjectUpdates, at the map-update tail.
			s.updateMapScripts(ctx)
			s.updateGameEventHooks(ctx)
			s.updateMapServerEvents(ctx, diff)
			s.updateWardenSessions(ctx, 100*time.Millisecond)
		}
	}
}

// timeSyncSample holds one (clockDelta, round-trip latency) pair from a
// CMSG_TIME_SYNC_RESP exchange (WorldSession.h:1232). The queue keeps the six
// most recent samples (WorldSession.cpp:141).
type timeSyncSample struct {
	clockDelta int64
	latency    uint32
}

func (s *Server) updateTimeSync(now time.Time) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && !sess.timeSyncDue.IsZero() && !now.Before(sess.timeSyncDue) {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		counter := sess.timeSyncNextCounter
		if sess.write(uint16(protocol.OpcodeSMSG_TIME_SYNC_REQ), buildTimeSyncRequest(counter), true) != nil {
			continue
		}
		sess.recordTimeSyncSent(counter)
		sess.timeSyncNextCounter++
		sess.timeSyncDue = now.Add(10 * time.Second)
	}
}

// sweepIdleConnections mirrors WorldSession::Update's idle check (WorldSession.cpp:290):
// a session whose activity timeout expired (WorldSession::IsConnectionIdle,
// WorldSession.cpp:741) and that is not sitting in the login queue has its socket
// closed, unless its account holds RBAC_PERM_IGNORE_IDLE_CONNECTION (cached on the
// session at auth time). Only authed sessions are swept; pre-auth sockets have no
// WorldSession in C++ either.
func (s *Server) sweepIdleConnections(now time.Time) {
	if s == nil {
		return
	}
	unix := now.Unix()
	s.sessionsMu.RLock()
	var idle []*session
	for sess := range s.sessions {
		if sess == nil || !sess.authed || sess.inQueue || sess.ignoreIdleTimeout {
			continue
		}
		if sess.timeoutTime.Load() < unix {
			idle = append(idle, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range idle {
		sess.debug("closing idle connection", "account", sess.accountName)
		if sess.conn != nil {
			_ = sess.conn.Close()
		}
	}
}

func (s *Server) updatePlayerCombat(ctx context.Context) {
	s.sessionsMu.RLock()
	var combatSessions []*session
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && (sess.attackTarget != 0 || sess.autoRepeatSpell != 0) && !sess.isDeadOrGhost() {
			combatSessions = append(combatSessions, sess)
		}
	}
	s.sessionsMu.RUnlock()

	now := time.Now()
	for _, sess := range combatSessions {
		// Melee combat
		if sess.attackTarget != 0 && !sess.meleeAttackSuppressed {
			target, ok := sess.getCombatTarget(ctx, sess.attackTarget)
			// The ghost leg mirrors WorldObject::IsValidAttackTarget's "can't
			// attack dead" (Object.cpp:2935-2937): ghosts carry Health=1 in Go,
			// so the Health==0 gate misses them; nowDead=false matches the
			// SendAttackStop IsValidAttackTarget-failure arm.
			if !ok || target.Health == 0 || sess.ghostAttackTargetBlocked(sess.attackTarget) {
				_ = sess.sendAttackStop(sess.attackTarget, target.Health == 0)
				sess.attackTarget = 0
				continue
			}
			if target.Map != sess.player.Map {
				_ = sess.sendAttackStop(sess.attackTarget, false)
				sess.attackTarget = 0
				continue
			}
			mainSpeed := 2 * time.Second
			if sess.player.AttackTime > 0 {
				mainSpeed = sess.getHastedMeleeSpeed(time.Duration(sess.player.AttackTime)*time.Millisecond, false)
			}
			offSpeed := 2 * time.Second
			if sess.player.OffhandAttackTime > 0 {
				offSpeed = sess.getHastedMeleeSpeed(time.Duration(sess.player.OffhandAttackTime)*time.Millisecond, true)
			}
			// Unit::ApplyAttackTimePercentMod (Unit.cpp:10847-10864):
			// a haste change mid-swing preserves the remaining-time
			// fraction instead of re-measuring the whole new interval
			// from lastSwing — rescale before the ready checks below,
			// whether or not the swing is cast-suppressed (the C++
			// timer keeps decrementing through UNIT_STATE_CASTING).
			sess.mainSwingState.rescaleSwingTimers([]*time.Time{&sess.lastSwing}, time.Duration(sess.player.AttackTime)*time.Millisecond, mainSpeed, now)
			sess.offhandSwingState.rescaleSwingTimers([]*time.Time{&sess.lastOffhandSwing}, time.Duration(sess.player.OffhandAttackTime)*time.Millisecond, offSpeed, now)

			pReach := float32(1.5)
			if sess.player.CombatReach > 0 {
				pReach = sess.player.CombatReach
			}
			allowedRange := calcMeleeRange(pReach, target.CombatReach) + 2.0

			dist := distance3D(sess.player.X, sess.player.Y, sess.player.Z, target.X, target.Y, target.Z)
			inMelee := dist <= allowedRange
			mainReady := now.Sub(sess.lastSwing) >= mainSpeed
			offReady := sess.haveOffhandWeapon() && now.Sub(sess.lastOffhandSwing) >= offSpeed
			// TrinityCore Player::Update (Player.cpp:1118): the whole
			// melee block runs only when !HasUnitState(UNIT_STATE_CASTING)
			// — a cast-bar or channeled cast suppresses both swings (and
			// the swing-error packets) until it ends. The attack timers
			// keep decrementing in Unit::Update (Unit.cpp:455-461), so
			// lastSwing/lastOffhandSwing are left untouched here and the
			// next swing fires as soon as the cast ends if its interval
			// elapsed during the cast. nonMeleeCastInProgress is the
			// UNIT_STATE_CASTING twin (cast-bar activeCast + channel
			// activeChannel, spells.go:4646).
			casting := sess.nonMeleeCastInProgress()
			// TrinityCore Player::Update melee block (Player.cpp:1116-1180): an
			// attack-ready swing that cannot land reports a single swing-error
			// packet to the client, latched on m_swingErrorMsg so it is not
			// re-sent every tick (1 = not in range, 2 = bad facing). The
			// setAttackTimer(..., 100) retry cadence needs no bridge: this tick
			// already runs every 100ms (server.go:777). The off-hand arm sends
			// no error packets, it only skips; and a swing that can land
			// resets the latch.
			badFacing := !hasInArc(sess.player.Orientation, sess.player.X, sess.player.Y, target.X, target.Y, 2*math.Pi/3)
			if mainReady && !casting {
				if !inMelee {
					if sess.swingErrorMsg != 1 {
						sess.sendAttackSwingNotInRange()
						sess.swingErrorMsg = 1
					}
				} else if badFacing {
					if sess.swingErrorMsg != 2 {
						sess.sendAttackSwingBadFacingAttack()
						sess.swingErrorMsg = 2
					}
				} else {
					sess.swingErrorMsg = 0
				}
			}

			if inMelee && !badFacing && !casting {
				// Main hand attack
				if mainReady {
					// Player::Update (Player.cpp:1151-1156): a main-hand
					// swing delays a nearly-ready off-hand to
					// ATTACK_DISPLAY_DELAY — the arm conditions on the
					// REMAINING off-hand timer, not on time since its
					// last swing: remaining = offSpeed - elapsed.
					if sess.haveOffhandWeapon() && offSpeed-now.Sub(sess.lastOffhandSwing) < attackDisplayDelay {
						sess.lastOffhandSwing = now.Add(-(offSpeed - attackDisplayDelay))
					}
					sess.lastSwing = now
					sess.executeMeleeSwing(ctx, target, protocol.BaseAttack, false)
					// Player.cpp:1163 re-checks isAttackReady(OFF_ATTACK)
					// after the base arm, so an off-hand delayed above
					// does not swing on the same tick.
					offReady = sess.haveOffhandWeapon() && now.Sub(sess.lastOffhandSwing) >= offSpeed
				}

				// Off-hand attack (dual-wielding)
				if offReady {
					// Player::Update (Player.cpp:1169-1174): the mirror
					// arm, conditioned on the remaining main-hand timer.
					if mainSpeed-now.Sub(sess.lastSwing) < attackDisplayDelay {
						sess.lastSwing = now.Add(-(mainSpeed - attackDisplayDelay))
					}
					sess.lastOffhandSwing = now
					sess.executeMeleeSwing(ctx, target, protocol.OffAttack, false)
				}
			}
		}

		// Ranged auto-attacks / auto-repeat spells (Auto Shot, Shoot Wand) (TC: Unit::_UpdateAutoRepeatSpell)
		if sess.autoRepeatSpell != 0 {
			targetGUID := sess.autoRepeatTarget
			if targetGUID == 0 {
				targetGUID = sess.selection
			}
			rTarget, rOk := sess.getCombatTarget(ctx, targetGUID)
			// The ghost leg mirrors WorldObject::IsValidAttackTarget's "can't
			// attack dead" (Object.cpp:2935-2937): ghosts carry Health=1 in Go.
			if !rOk || rTarget.Health == 0 || sess.ghostAttackTargetBlocked(targetGUID) || rTarget.Map != sess.player.Map {
				sess.autoRepeatSpell = 0
				sess.autoRepeatTarget = 0
				sess.sendAutoRepeatCancel(sess.playerGUID)
			} else {
				pReach := float32(1.5)
				if sess.player.CombatReach > 0 {
					pReach = sess.player.CombatReach
				}
				dist := distance3D(sess.player.X, sess.player.Y, sess.player.Z, rTarget.X, rTarget.Y, rTarget.Z)
				minRange := float64(0)
				maxRange := float64(30.0)
				if sess.autoRepeatSpell == 75 {
					minRange = calcMeleeRange(pReach, rTarget.CombatReach)
					maxRange = 35.0
				}
				// Wand shooting is cancelled if moving (TC Unit::_UpdateAutoRepeatSpell)
				if sess.isMoving && sess.autoRepeatSpell != 75 {
					sess.autoRepeatSpell = 0
					sess.autoRepeatTarget = 0
					sess.sendAutoRepeatCancel(sess.playerGUID)
				} else if !sess.isMoving || sess.autoRepeatSpell == 75 {
					rangedSpeed := 2 * time.Second
					if sess.player.RangedAttackTime > 0 {
						rangedSpeed = sess.getHastedRangedSpeed(time.Duration(sess.player.RangedAttackTime) * time.Millisecond)
					}
					// Unit::_UpdateAutoRepeatSpell (Unit.cpp:3043-3046):
					// the first cast after (re)starting autorepeat waits
					// at least 500ms (Auto Shot excepted); the flag clears
					// on every update, before the range castroutine.
					if sess.autoRepeatFirstCast && sess.autoRepeatSpell != 75 {
						if remaining := rangedSpeed - now.Sub(sess.lastRangedSwing); remaining < 500*time.Millisecond {
							sess.lastRangedSwing = now.Add(-(rangedSpeed - 500*time.Millisecond))
						}
					}
					sess.autoRepeatFirstCast = false
					if dist >= minRange && dist <= maxRange {
						// Unit::ApplyAttackTimePercentMod
						// (Unit.cpp:10847-10864), RANGED_ATTACK arm:
						// a haste change mid-shot preserves the
						// remaining-time fraction (same rescale as the
						// melee arms above).
						sess.rangedSwingState.rescaleSwingTimers([]*time.Time{&sess.lastRangedSwing}, time.Duration(sess.player.RangedAttackTime)*time.Millisecond, rangedSpeed, now)
						if now.Sub(sess.lastRangedSwing) >= rangedSpeed {
							sess.executeRangedAttack(ctx, rTarget, sess.autoRepeatSpell, 0)
						}
					}
				}
			}
		}
	}
}

func (s *Server) updatePlayerRegeneration(ctx context.Context, now time.Time) {
	s.sessionsMu.RLock()
	var activeSessions []*session
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && !sess.isDeadOrGhost() {
			activeSessions = append(activeSessions, sess)
		}
	}
	s.sessionsMu.RUnlock()

	for _, sess := range activeSessions {
		if sess.lastRegenTick.IsZero() {
			sess.lastRegenTick = now
			continue
		}
		if now.Sub(sess.lastRegenTick) < 2*time.Second {
			continue
		}
		sess.lastRegenTick = now

		p := sess.player
		if p == nil {
			continue
		}

		// Player::RegenerateAll food emote (Player.cpp:2086-2111): every
		// 5s of regen ticks a live seated-regen aura plays its visual.
		// The timer advances whether or not an aura matches, like the
		// C++ counter (m_foodEmoteTimerCount -= 5000 unconditionally).
		if sess.lastFoodEmote.IsZero() {
			sess.lastFoodEmote = now
		} else if now.Sub(sess.lastFoodEmote) >= 5*time.Second {
			sess.lastFoodEmote = now
			sess.sendFoodEmoteVisual()
		}

		inCombat := sess.attackTarget != 0 || (p.UnitFlags&unitFlagInCombat != 0)
		fields := make(map[int]uint32)
		changed := false

		// Check combat drop: if no attack target, 5s passed since lastCombatTime, and no creatures targeting player
		if p.UnitFlags&unitFlagInCombat != 0 && sess.attackTarget == 0 && now.Sub(sess.lastCombatTime) >= 5*time.Second {
			hasAggro := false
			s.motionMu.Lock()
			for _, m := range s.motionMapLocked(p.Map, p.InstanceID) {
				if m != nil && m.InCombat && m.TargetGUID == sess.playerGUID {
					hasAggro = true
					break
				}
			}
			s.motionMu.Unlock()
			if !hasAggro {
				markPlayerOutOfCombat(ctx, sess)
				fields[unitFieldFlags] = p.UnitFlags
				changed = true
				inCombat = false
			}
		}

		// 1. Health regeneration (Player::RegenerateAll gate, Player.cpp:2066-2069:
		// !IsInCombat() || IsPolymorphed() || m_baseHealthRegen ||
		// HasAuraType(116) || HasAuraType(161). The polymorphed addValue is
		// MaxHealth/3 per 2s tick (Player.cpp:2246); the spirit term
		// (Player.cpp:2248-2261) runs in combat only with
		// SPELL_AURA_MOD_REGEN_DURING_COMBAT (116), where ApplyPct sets it
		// to amount percent of itself (Player.cpp:2258, Util.h:
		// base = base * pct / 100). Out of combat the spirit term is
		// scaled by SPELL_AURA_MOD_HEALTH_REGEN_PERCENT (88) and gains the
		// SPELL_AURA_MOD_REGEN (84) flat term * 0.4 (Player.cpp:2252-2255);
		// a non-stand state (sit/sleep/kneel, Unit.cpp:10551-10555) scales
		// the spirit term by 1.5 (Player.cpp:2260-2261) before the flat
		// SPELL_AURA_MOD_HEALTH_REGEN_IN_COMBAT (161) bonus, which runs in
		// and out of combat (Player.cpp:2265).
		inCombatRegen := inCombat && sess.hasAuraType(spellAuraModRegenDuringCombat)
		inCombatFlatRegen := inCombat && sess.hasAuraType(spellAuraModHealthRegenInCombat)
		// Player.cpp:2066: m_baseHealthRegen alone keeps the regen block
		// running in combat, and RegenerateHealth adds m_baseHealthRegen/2.5
		// per 2s tick (Player.cpp:2266) alongside the aura flat term.
		// Go's ItemHealthRegenBonus is m_baseHealthRegen (ITEM_MOD_HEALTH_REGEN, 46).
		itemHealthRegen := p.ItemHealthRegenBonus > 0
		isPolymorphed := sess.isPolymorphed()
		if (!inCombat || inCombatRegen || inCombatFlatRegen || itemHealthRegen || isPolymorphed) && p.Health < p.MaxHealth {
			gainF := 0.0
			if isPolymorphed {
				gainF = float64(p.MaxHealth) / 3.0
			} else if !inCombat || inCombatRegen {
				gainF = s.octRegenHPPerSpirit(uint32(p.Class), uint32(p.Level), float64(p.Stats[4])) * octRegenLowLevelMultiplier(p.Level)
				if inCombatRegen {
					gainF *= float64(sess.getTotalAuraModifier(spellAuraModRegenDuringCombat)) / 100
				} else {
					// Player::RegenerateHealth (Player.cpp:2252-2255): out of combat
					// the spirit regen is scaled by the total
					// SPELL_AURA_MOD_HEALTH_REGEN_PERCENT (88) multiplier,
					// then the SPELL_AURA_MOD_REGEN (84) flat term adds
					// amount * 2000ms/5000ms.
					gainF *= float64(ResolveAuraPercentMultiplier(sess.gatedAuraModifierAmounts(spellAuraModHealthRegenPercent, sess.auraModifierCandidatesFiltered(spellAuraModHealthRegenPercent, nil))))
					gainF += float64(sess.getTotalAuraModifier(spellAuraModRegen)) * 0.4
				}
				// Player.cpp:2260-2261: !IsStandState() — sit (1, 2, 4, 5, 6),
				// sleep (3), kneel (8); stand (0), dead (7, already gated
				// out) and submerged (9, never set in Go) do not scale.
				if p.StandState == 1 || p.StandState == 2 || p.StandState == 3 || p.StandState == 4 || p.StandState == 5 || p.StandState == 6 || p.StandState == 8 {
					gainF *= 1.5
				}
			}
			gainF += float64(sess.getTotalAuraModifier(spellAuraModHealthRegenInCombat))
			gainF += float64(p.ItemHealthRegenBonus) / 2.5
			if gainF < 0 {
				gainF = 0
			}
			gain := uint32(gainF)
			if gain > 0 {
				if p.Health+gain >= p.MaxHealth {
					p.Health = p.MaxHealth
				} else {
					p.Health += gain
				}
				fields[unitFieldHealth] = p.Health
				changed = true
			}
		}

		// 2. Power regeneration
		switch p.Class {
		case 1: // Warrior: rage decays out of combat
			if !inCombat && p.Powers[1] > 0 && !sess.hasAuraType(spellAuraInterruptRegen) && !sess.hasAuraTypeWithAmount(spellAuraPreventRegeneratePower, 1) {
				// Player::Regenerate POWER_RAGE (Player.cpp:2147-2155):
				// -20 per 2s tick, scaled by the 110 misc-rage multiplier
				// plus the 85 misc-rage flat arm * tickMs/5000
				// (Player.cpp:2163-2168). The decay is skipped entirely when
				// the player carries an INTERRUPT_REGEN (94) aura
				// (Player.cpp:2147: !HasAuraType(SPELL_AURA_INTERRUPT_REGEN)).
				flat, mult := sess.auraPowerRegenTerms(1)
				decay := int64(float64(-20)*float64(mult) + float64(flat)*0.4)
				maxRage := sess.effectiveMaxPower(1)
				if nv := int64(p.Powers[1]) + decay; decay != 0 && nv != int64(p.Powers[1]) {
					if nv < 0 {
						nv = 0
					}
					if nv > int64(maxRage) {
						nv = int64(maxRage)
					}
					p.Powers[1] = uint32(nv)
					fields[unitFieldPower1+1] = p.Powers[1]
					changed = true
				}
			} else if inCombat && !sess.hasAuraTypeWithAmount(spellAuraPreventRegeneratePower, 1) {
				// Player::Regenerate POWER_RAGE in combat (Player.cpp:2175-2179):
				// the decay arm is out-of-combat-only, but the 85 misc-rage
				// flat arm still applies (no INTERRUPT_REGEN gate on it),
				// gaining flat * 2000ms/5000ms per 2s tick.
				flat, _ := sess.auraPowerRegenTerms(1)
				gain := int64(float64(flat) * 0.4)
				maxRage := sess.effectiveMaxPower(1)
				if nv := int64(p.Powers[1]) + gain; gain != 0 && nv != int64(p.Powers[1]) {
					if nv < 0 {
						nv = 0
					}
					if nv > int64(maxRage) {
						nv = int64(maxRage)
					}
					p.Powers[1] = uint32(nv)
					fields[unitFieldPower1+1] = p.Powers[1]
					changed = true
				}
			}
		case 4: // Rogue: energy regenerates 20 per 2s tick
			maxEnergy := sess.effectiveMaxPower(3)
			// Player::Regenerate (Player.cpp:2121): SPELL_AURA_PREVENT_REGENERATE_POWER
			// (294) with amount==POWER_ENERGY blocks energy regen outright
			// (HasAuraTypeWithValue, Unit.cpp:4698).
			if p.Powers[3] < maxEnergy && !sess.hasAuraTypeWithAmount(spellAuraPreventRegeneratePower, 3) {
				// Player::Regenerate POWER_ENERGY (Player.cpp:2157-2159):
				// 0.01 * 2000ms = 20 per 2s tick, scaled by the 110
				// misc-energy multiplier plus the 85 misc-energy flat arm
				// * tickMs/5000 (Player.cpp:2163-2168). The C++ fraction
				// carry (m_powerFraction) has no Go model — truncated.
				flat, mult := sess.auraPowerRegenTerms(3)
				gain := int64(float64(20)*float64(mult) + float64(flat)*0.4)
				if nv := int64(p.Powers[3]) + gain; gain != 0 && nv != int64(p.Powers[3]) {
					if nv < 0 {
						nv = 0
					}
					if nv > int64(maxEnergy) {
						nv = int64(maxEnergy)
					}
					p.Powers[3] = uint32(nv)
					fields[unitFieldPower1+3] = p.Powers[3]
					changed = true
				}
			}
		case 6: // Death Knight: runic power decays out of combat
			if !inCombat && p.Powers[6] > 0 && !sess.hasAuraType(spellAuraInterruptRegen) && !sess.hasAuraTypeWithAmount(spellAuraPreventRegeneratePower, 6) {
				// Player::Regenerate POWER_RUNIC_POWER
				// (Player.cpp:2154-2160): -30 per 2s tick, scaled by the
				// 110 misc-runic multiplier. The 85 misc-runic flat arm is
				// skipped out of combat (Player.cpp:2177-2179: the flat arm
				// runs only when power != POWER_RUNIC_POWER or in combat —
				// Butchery requires combat). Same INTERRUPT_REGEN
				// (94) skip gate as rage (Player.cpp:2155).
				_, mult := sess.auraPowerRegenTerms(6)
				maxRunic := sess.effectiveMaxPower(6)
				decay := int64(float64(-30) * float64(mult))
				if nv := int64(p.Powers[6]) + decay; decay != 0 && nv != int64(p.Powers[6]) {
					if nv < 0 {
						nv = 0
					}
					if nv > int64(maxRunic) {
						nv = int64(maxRunic)
					}
					p.Powers[6] = uint32(nv)
					fields[unitFieldPower1+6] = p.Powers[6]
					changed = true
				}
			} else if inCombat && !sess.hasAuraTypeWithAmount(spellAuraPreventRegeneratePower, 6) {
				// Player::Regenerate POWER_RUNIC_POWER in combat
				// (Player.cpp:2175-2179): the decay arm is out-of-combat-only,
				// but the 85 misc-runic flat arm applies (no INTERRUPT_REGEN
				// gate on it), gaining flat * 2000ms/5000ms per 2s tick.
				flat, _ := sess.auraPowerRegenTerms(6)
				gain := int64(float64(flat) * 0.4)
				maxRunic := sess.effectiveMaxPower(6)
				if nv := int64(p.Powers[6]) + gain; gain != 0 && nv != int64(p.Powers[6]) {
					if nv < 0 {
						nv = 0
					}
					if nv > int64(maxRunic) {
						nv = int64(maxRunic)
					}
					p.Powers[6] = uint32(nv)
					fields[unitFieldPower1+6] = p.Powers[6]
					changed = true
				}
			}
		default: // Mana classes (Paladin, Hunter, Priest, Shaman, Mage, Warlock, Druid)
			maxMana := sess.effectiveMaxPower(0)
			// Player::Regenerate (Player.cpp:2121): SPELL_AURA_PREVENT_REGENERATE_POWER
			// (294) with amount==POWER_MANA blocks mana regen outright
			// (HasAuraTypeWithValue, Unit.cpp:4698).
			if p.Powers[0] < maxMana && !sess.hasAuraTypeWithAmount(spellAuraPreventRegeneratePower, 0) {
				// Player::UpdateManaRegen (StatSystem.cpp:912-937): the
				// spirit-term regen carries the 110 misc-mana multiplier,
				// the mp5 term is (85 misc-mana sum + baseManaRegen)/5 plus
				// the 219 from-stat arms, and the 134 interrupt percentage
				// (capped at 100) feeds the under-5s-rule regen arm.
				spiritMult, mp5PerSec, interruptPct := sess.auraManaRegenTerms()
				// Player::UpdateManaRegen (StatSystem.cpp:921): the mp5 term
				// is (85 misc-mana sum + m_baseManaRegen) / 5 — the item/enchant
				// ITEM_MOD_MANA_REGENERATION leg feeds both the flat and the
				// interrupted modifier, so it applies under the 5-second rule
				// too, not just outside it.
				mp5PerSec += float32(p.ItemManaRegenBonus) / 5.0
				spiritPerSec := float64(s.manaRegenTickGain(uint32(p.Class), p.Level, p.Stats[3], p.Stats[4])) / 2.0
				var gain uint32
				if now.Sub(sess.lastCastTime) >= 5*time.Second {
					// Outside 5-second rule (Player.cpp:2130-2144): the 2s
					// tick gain is (spiritTerm + mp5) * 2.
					gain = uint32(spiritPerSec*float64(spiritMult)*2.0) + uint32(float64(mp5PerSec)*2.0)
				} else {
					// Under the 5-second rule C++ regens the interrupted
					// flat modifier: mp5 + 134%-of-spirit-term, * 2s
					// (Player.cpp:2134-2138, StatSystem.cpp:933-935).
					// Without those auras this is 0, matching the old
					// no-regen behavior.
					gain = uint32(float64(mp5PerSec)*2.0) + uint32(spiritPerSec*float64(interruptPct)/100.0*2.0)
				}
				if gain > 0 {
					if p.Powers[0]+gain >= maxMana {
						p.Powers[0] = maxMana
					} else {
						p.Powers[0] += gain
					}
					fields[unitFieldPower1] = p.Powers[0]
					changed = true
				}
			}
		}

		if changed && len(fields) > 0 {
			if packet, err := s.buildPlayerValuesUpdateForTarget(sess.playerGUID, fields, true); err == nil && packet != nil {
				_ = sess.write(packet.Opcode, packet.Payload.Bytes(), true)
				s.broadcastPlayerValuesUpdateFromSession(sess, fields)
			}
		}
	}
}

// isNullClientOpcode reports whether the reference binds opcode to a no-op
// handler: WorldSession::Handle_NULL for STATUS_NEVER/STATUS_UNHANDLED client
// opcodes and WorldSession::Handle_ServerSide for STATUS_NEVER server opcodes
// (src/server/game/Server/Protocol/Opcodes.cpp). All names below were
// mechanically verified against the reference opcode table. The reference
// drops these in WorldSession::Update's STATUS_NEVER/STATUS_UNHANDLED arms
// without firing Eluna packet hooks (WorldSession.cpp:394-401), so the Go
// dispatch skips them both when firing receive hooks and when selecting a
// handler.
func isNullClientOpcode(opcode uint32) bool {
	switch opcode {
	case uint32(protocol.OpcodeCMSG_ACTIVE_PVP_CHEAT),
		uint32(protocol.OpcodeCMSG_ADD_PVP_MEDAL_CHEAT),
		uint32(protocol.OpcodeCMSG_ADD_VOICE_IGNORE),
		uint32(protocol.OpcodeCMSG_ADVANCE_SPAWN_TIME),
		uint32(protocol.OpcodeCMSG_AFK_MONITOR_INFO_CLEAR),
		uint32(protocol.OpcodeCMSG_AFK_MONITOR_INFO_REQUEST),
		uint32(protocol.OpcodeCMSG_ARENA_TEAM_CREATE),
		uint32(protocol.OpcodeCMSG_AUTH_SRP6_BEGIN),
		uint32(protocol.OpcodeCMSG_AUTH_SRP6_PROOF),
		uint32(protocol.OpcodeCMSG_AUTH_SRP6_RECODE),
		uint32(protocol.OpcodeCMSG_AUTOEQUIP_GROUND_ITEM),
		uint32(protocol.OpcodeCMSG_AUTOSTORE_GROUND_ITEM),
		uint32(protocol.OpcodeCMSG_BATTLEFIELD_JOIN),
		uint32(protocol.OpcodeCMSG_BATTLEFIELD_MANAGER_ADVANCE_STATE),
		uint32(protocol.OpcodeCMSG_BATTLEFIELD_MANAGER_SET_NEXT_TRANSITION_TIME),
		uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_QUEUE_REQUEST),
		uint32(protocol.OpcodeCMSG_BEASTMASTER),
		uint32(protocol.OpcodeCMSG_BOOTME),
		uint32(protocol.OpcodeCMSG_BOT_DETECTED),
		uint32(protocol.OpcodeCMSG_BOT_DETECTED2),
		uint32(protocol.OpcodeCMSG_BUY_LOTTERY_TICKET_OBSOLETE),
		uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_INVITE_NOTES),
		uint32(protocol.OpcodeCMSG_CHANGEPLAYER_DIFFICULTY),
		uint32(protocol.OpcodeCMSG_CHANGE_GDF_ARENA_RATING),
		uint32(protocol.OpcodeCMSG_CHANGE_PERSONAL_ARENA_RATING),
		uint32(protocol.OpcodeCMSG_CHANNEL_SILENCE_ALL),
		uint32(protocol.OpcodeCMSG_CHANNEL_SILENCE_VOICE),
		uint32(protocol.OpcodeCMSG_CHANNEL_UNSILENCE_ALL),
		uint32(protocol.OpcodeCMSG_CHANNEL_UNSILENCE_VOICE),
		uint32(protocol.OpcodeCMSG_CHANNEL_VOICE_OFF),
		uint32(protocol.OpcodeCMSG_CHARACTER_POINT_CHEAT),
		uint32(protocol.OpcodeCMSG_CHAT_FILTERED),
		uint32(protocol.OpcodeCMSG_CHEAT_DUMP_ITEMS_DEBUG_ONLY),
		uint32(protocol.OpcodeCMSG_CHEAT_PLAYER_LOGIN),
		uint32(protocol.OpcodeCMSG_CHEAT_PLAYER_LOOKUP),
		uint32(protocol.OpcodeCMSG_CHEAT_SETMONEY),
		uint32(protocol.OpcodeCMSG_CHEAT_SET_ARENA_CURRENCY),
		uint32(protocol.OpcodeCMSG_CHEAT_SET_HONOR_CURRENCY),
		uint32(protocol.OpcodeCMSG_CHECK_LOGIN_CRITERIA),
		uint32(protocol.OpcodeCMSG_CLEAR_CHANNEL_WATCH),
		uint32(protocol.OpcodeCMSG_CLEAR_EXPLORATION),
		uint32(protocol.OpcodeCMSG_CLEAR_HOLIDAY_BG_WIN_TIME),
		uint32(protocol.OpcodeCMSG_CLEAR_QUEST),
		uint32(protocol.OpcodeCMSG_CLEAR_RANDOM_BG_WIN_TIME),
		uint32(protocol.OpcodeCMSG_CLEAR_SERVER_BUCK_DATA),
		uint32(protocol.OpcodeCMSG_COMMENTATOR_ENABLE),
		uint32(protocol.OpcodeCMSG_COMMENTATOR_ENTER_INSTANCE),
		uint32(protocol.OpcodeCMSG_COMMENTATOR_EXIT_INSTANCE),
		uint32(protocol.OpcodeCMSG_COMMENTATOR_GET_MAP_INFO),
		uint32(protocol.OpcodeCMSG_COMMENTATOR_GET_PLAYER_INFO),
		uint32(protocol.OpcodeCMSG_COMMENTATOR_INSTANCE_COMMAND),
		uint32(protocol.OpcodeCMSG_COMMENTATOR_SKIRMISH_QUEUE_COMMAND),
		uint32(protocol.OpcodeCMSG_COMPLETE_ACHIEVEMENT_CHEAT),
		uint32(protocol.OpcodeCMSG_COOLDOWN_CHEAT),
		uint32(protocol.OpcodeCMSG_CREATEGAMEOBJECT),
		uint32(protocol.OpcodeCMSG_CREATEITEM),
		uint32(protocol.OpcodeCMSG_CREATEMONSTER),
		uint32(protocol.OpcodeCMSG_DANCE_QUERY),
		uint32(protocol.OpcodeCMSG_DBLOOKUP),
		uint32(protocol.OpcodeCMSG_DEBUG_ACTIONS_START),
		uint32(protocol.OpcodeCMSG_DEBUG_ACTIONS_STOP),
		uint32(protocol.OpcodeCMSG_DEBUG_AISTATE),
		uint32(protocol.OpcodeCMSG_DEBUG_CHANGECELLZONE),
		uint32(protocol.OpcodeCMSG_DEBUG_LIST_TARGETS),
		uint32(protocol.OpcodeCMSG_DEBUG_PASSIVE_AURA),
		uint32(protocol.OpcodeCMSG_DEBUG_SERVER_GEO),
		uint32(protocol.OpcodeCMSG_DECHARGE),
		uint32(protocol.OpcodeCMSG_DELETE_DANCE),
		uint32(protocol.OpcodeCMSG_DEL_PVP_MEDAL_CHEAT),
		uint32(protocol.OpcodeCMSG_DEL_VOICE_IGNORE),
		uint32(protocol.OpcodeCMSG_DESTROYMONSTER),
		uint32(protocol.OpcodeCMSG_DESTROY_ITEMS),
		uint32(protocol.OpcodeCMSG_DISABLE_PVP_CHEAT),
		uint32(protocol.OpcodeCMSG_DROP_NEW_CONNECTION),
		uint32(protocol.OpcodeCMSG_DUMP_OBJECTS),
		uint32(protocol.OpcodeCMSG_ENABLE_DAMAGE_LOG),
		uint32(protocol.OpcodeCMSG_END_BATTLEFIELD_CHEAT),
		uint32(protocol.OpcodeCMSG_EXPIRE_RAID_INSTANCE),
		uint32(protocol.OpcodeCMSG_FLAG_QUEST),
		uint32(protocol.OpcodeCMSG_FLAG_QUEST_FINISH),
		uint32(protocol.OpcodeCMSG_FLOOD_GRACE_CHEAT),
		uint32(protocol.OpcodeCMSG_FORCEACTION),
		uint32(protocol.OpcodeCMSG_FORCEACTIONONOTHER),
		uint32(protocol.OpcodeCMSG_FORCEACTIONSHOW),
		uint32(protocol.OpcodeCMSG_FORCE_ANIM),
		uint32(protocol.OpcodeCMSG_FORCE_SAY_CHEAT),
		// CMSG_FORCE_PITCH_RATE_CHANGE_ACK (0x45D) is STATUS_NEVER +
		// Handle_NULL in Opcodes.cpp: discarded, never dispatched to the
		// speed-ack handler.
		uint32(protocol.OpcodeCMSG_FORCE_PITCH_RATE_CHANGE_ACK),
		uint32(protocol.OpcodeCMSG_GAMESPEED_SET),
		uint32(protocol.OpcodeCMSG_GAMETIME_SET),
		uint32(protocol.OpcodeCMSG_GETDEATHBINDZONE),
		uint32(protocol.OpcodeCMSG_GHOST),
		uint32(protocol.OpcodeCMSG_GMRESPONSE_CREATE_TICKET),
		uint32(protocol.OpcodeCMSG_GM_CHARACTER_RESTORE),
		uint32(protocol.OpcodeCMSG_GM_CHARACTER_SAVE),
		uint32(protocol.OpcodeCMSG_GM_CREATE_ITEM_TARGET),
		uint32(protocol.OpcodeCMSG_GM_DESTROY_ONLINE_CORPSE),
		uint32(protocol.OpcodeCMSG_GM_FREEZE),
		uint32(protocol.OpcodeCMSG_GM_GRANT_ACHIEVEMENT),
		uint32(protocol.OpcodeCMSG_GM_INVIS),
		uint32(protocol.OpcodeCMSG_GM_MOVECORPSE),
		uint32(protocol.OpcodeCMSG_GM_NUKE),
		uint32(protocol.OpcodeCMSG_GM_NUKE_ACCOUNT),
		uint32(protocol.OpcodeCMSG_GM_NUKE_CHARACTER),
		uint32(protocol.OpcodeCMSG_GM_REMOVE_ACHIEVEMENT),
		uint32(protocol.OpcodeCMSG_GM_REQUEST_PLAYER_INFO),
		uint32(protocol.OpcodeCMSG_GM_RESURRECT),
		uint32(protocol.OpcodeCMSG_GM_REVEALTO),
		uint32(protocol.OpcodeCMSG_GM_SET_CRITERIA_FOR_PLAYER),
		uint32(protocol.OpcodeCMSG_GM_SET_SECURITY_GROUP),
		uint32(protocol.OpcodeCMSG_GM_SHOW_COMPLAINTS),
		uint32(protocol.OpcodeCMSG_GM_SILENCE),
		uint32(protocol.OpcodeCMSG_GM_SUMMONMOB),
		// CMSG_GMTICKETSYSTEM_TOGGLE (0x29A) is a STATUS_NEVER
		// DEFINE_SERVER_OPCODE_HANDLER (Opcodes.cpp:797): the reference
		// logs and drops it without dispatching, like Handle_NULL.
		uint32(protocol.OpcodeCMSG_GMTICKETSYSTEM_TOGGLE),
		uint32(protocol.OpcodeCMSG_GM_TEACH),
		uint32(protocol.OpcodeCMSG_GM_UBERINVIS),
		uint32(protocol.OpcodeCMSG_GM_UNSQUELCH),
		uint32(protocol.OpcodeCMSG_GM_UNTEACH),
		uint32(protocol.OpcodeCMSG_GM_UPDATE_TICKET_STATUS),
		uint32(protocol.OpcodeCMSG_GM_VISION),
		uint32(protocol.OpcodeCMSG_GM_WHISPER),
		uint32(protocol.OpcodeCMSG_GODMODE),
		uint32(protocol.OpcodeCMSG_GROUP_SWAP_SUB_GROUP),
		uint32(protocol.OpcodeCMSG_IGNORE_DIMINISHING_RETURNS_CHEAT),
		uint32(protocol.OpcodeCMSG_IGNORE_KNOCKBACK_CHEAT),
		uint32(protocol.OpcodeCMSG_IGNORE_REQUIREMENTS_CHEAT),
		uint32(protocol.OpcodeCMSG_ITEM_QUERY_MULTIPLE),
		uint32(protocol.OpcodeCMSG_LEARN_DANCE_MOVE),
		uint32(protocol.OpcodeCMSG_LEARN_SPELL),
		uint32(protocol.OpcodeCMSG_LEVEL_CHEAT),
		uint32(protocol.OpcodeCMSG_LFG_SET_NEEDS),
		uint32(protocol.OpcodeCMSG_LOAD_DANCES),
		uint32(protocol.OpcodeCMSG_LOTTERY_QUERY_OBSOLETE),
		uint32(protocol.OpcodeCMSG_LUA_USAGE),
		uint32(protocol.OpcodeCMSG_MAELSTROM_GM_SENT_MAIL),
		uint32(protocol.OpcodeCMSG_MAELSTROM_INVALIDATE_CACHE),
		uint32(protocol.OpcodeCMSG_MAELSTROM_RENAME_GUILD),
		uint32(protocol.OpcodeCMSG_MAKEMONSTERATTACKGUID),
		uint32(protocol.OpcodeCMSG_MINIGAME_MOVE),
		uint32(protocol.OpcodeCMSG_MOVE_CHARACTER_CHEAT),
		uint32(protocol.OpcodeCMSG_MOVE_CHARM_PORT_CHEAT),
		uint32(protocol.OpcodeCMSG_MOVE_GRAVITY_DISABLE_ACK),
		uint32(protocol.OpcodeCMSG_MOVE_GRAVITY_ENABLE_ACK),
		uint32(protocol.OpcodeCMSG_MOVE_SET_CAN_TRANSITION_BETWEEN_SWIM_AND_FLY_ACK),
		uint32(protocol.OpcodeCMSG_MOVE_SET_COLLISION_HGT_ACK),
		uint32(protocol.OpcodeCMSG_MOVE_SET_RAW_POSITION),
		uint32(protocol.OpcodeCMSG_MOVE_SET_RUN_SPEED),
		uint32(protocol.OpcodeCMSG_MOVE_START_SWIM_CHEAT),
		uint32(protocol.OpcodeCMSG_MOVE_STOP_SWIM_CHEAT),
		uint32(protocol.OpcodeCMSG_NEW_SPELL_SLOT),
		uint32(protocol.OpcodeCMSG_NO_SPELL_VARIANCE),
		uint32(protocol.OpcodeCMSG_PARTY_SILENCE),
		uint32(protocol.OpcodeCMSG_PARTY_UNSILENCE),
		uint32(protocol.OpcodeCMSG_PERFORM_ACTION_SET),
		uint32(protocol.OpcodeCMSG_PETGODMODE),
		uint32(protocol.OpcodeCMSG_PET_LEVEL_CHEAT),
		uint32(protocol.OpcodeCMSG_PET_UNLEARN),
		uint32(protocol.OpcodeCMSG_PET_UNLEARN_TALENTS),
		uint32(protocol.OpcodeCMSG_PLAYER_AI_CHEAT),
		uint32(protocol.OpcodeCMSG_PLAY_DANCE),
		uint32(protocol.OpcodeCMSG_PROFILEDATA_REQUEST),
		uint32(protocol.OpcodeCMSG_PVP_QUEUE_STATS_REQUEST),
		uint32(protocol.OpcodeCMSG_QUERY_OBJECT_POSITION),
		uint32(protocol.OpcodeCMSG_QUERY_OBJECT_ROTATION),
		uint32(protocol.OpcodeCMSG_QUERY_SERVER_BUCK_DATA),
		uint32(protocol.OpcodeCMSG_QUERY_VEHICLE_STATUS),
		uint32(protocol.OpcodeCMSG_RECHARGE),
		uint32(protocol.OpcodeCMSG_REDIRECTION_AUTH_PROOF),
		uint32(protocol.OpcodeCMSG_REDIRECTION_FAILED),
		uint32(protocol.OpcodeCMSG_REFER_A_FRIEND),
		uint32(protocol.OpcodeCMSG_RESET_FACTION_CHEAT),
		uint32(protocol.OpcodeCMSG_RUN_SCRIPT),
		uint32(protocol.OpcodeCMSG_SAVE_DANCE),
		uint32(protocol.OpcodeCMSG_SAVE_PLAYER),
		uint32(protocol.OpcodeCMSG_SEND_COMBAT_TRIGGER),
		uint32(protocol.OpcodeCMSG_SEND_EVENT),
		uint32(protocol.OpcodeCMSG_SEND_GENERAL_TRIGGER),
		uint32(protocol.OpcodeCMSG_SEND_LOCAL_EVENT),
		uint32(protocol.OpcodeCMSG_SERVERINFO),
		uint32(protocol.OpcodeCMSG_SERVERTIME),
		uint32(protocol.OpcodeCMSG_SERVER_BROADCAST),
		uint32(protocol.OpcodeCMSG_SERVER_COMMAND),
		uint32(protocol.OpcodeCMSG_SERVER_INFO_QUERY),
		uint32(protocol.OpcodeCMSG_SETDEATHBINDPOINT),
		uint32(protocol.OpcodeCMSG_SET_ACTIVE_TALENT_GROUP_OBSOLETE),
		uint32(protocol.OpcodeCMSG_SET_ALLOW_LOW_LEVEL_RAID1),
		uint32(protocol.OpcodeCMSG_SET_ALLOW_LOW_LEVEL_RAID2),
		uint32(protocol.OpcodeCMSG_SET_ARENA_MEMBER_SEASON_GAMES),
		uint32(protocol.OpcodeCMSG_SET_ARENA_MEMBER_WEEKLY_GAMES),
		uint32(protocol.OpcodeCMSG_SET_ARENA_TEAM_RATING_BY_INDEX),
		uint32(protocol.OpcodeCMSG_SET_ARENA_TEAM_SEASON_GAMES),
		uint32(protocol.OpcodeCMSG_SET_ARENA_TEAM_WEEKLY_GAMES),
		uint32(protocol.OpcodeCMSG_SET_BREATH),
		uint32(protocol.OpcodeCMSG_SET_CHARACTER_MODEL),
		uint32(protocol.OpcodeCMSG_SET_CRITERIA_CHEAT),
		uint32(protocol.OpcodeCMSG_SET_DURABILITY_CHEAT),
		uint32(protocol.OpcodeCMSG_SET_EXPLORATION),
		uint32(protocol.OpcodeCMSG_SET_EXPLORATION_ALL),
		uint32(protocol.OpcodeCMSG_SET_GLYPH),
		uint32(protocol.OpcodeCMSG_SET_GLYPH_SLOT),
		uint32(protocol.OpcodeCMSG_SET_GRANTABLE_LEVELS),
		uint32(protocol.OpcodeCMSG_SET_PAID_SERVICE_CHEAT),
		uint32(protocol.OpcodeCMSG_SET_PVP_RANK_CHEAT),
		uint32(protocol.OpcodeCMSG_SET_PVP_TITLE),
		uint32(protocol.OpcodeCMSG_SET_RUNE_COOLDOWN),
		uint32(protocol.OpcodeCMSG_SET_RUNE_COUNT),
		uint32(protocol.OpcodeCMSG_SET_SKILL_CHEAT),
		uint32(protocol.OpcodeCMSG_SET_STAT_CHEAT),
		uint32(protocol.OpcodeCMSG_SET_TITLE_SUFFIX),
		uint32(protocol.OpcodeCMSG_SET_VEHICLE_REC_ID_ACK),
		uint32(protocol.OpcodeCMSG_SET_WORLDSTATE),
		uint32(protocol.OpcodeCMSG_SKILL_BUY_RANK),
		uint32(protocol.OpcodeCMSG_SKILL_BUY_STEP),
		uint32(protocol.OpcodeCMSG_START_BATTLEFIELD_CHEAT),
		uint32(protocol.OpcodeCMSG_START_QUEST),
		uint32(protocol.OpcodeCMSG_STOP_DANCE),
		uint32(protocol.OpcodeCMSG_STORE_LOOT_IN_SLOT),
		uint32(protocol.OpcodeCMSG_SUSPEND_COMMS_ACK),
		uint32(protocol.OpcodeCMSG_SYNC_DANCE),
		uint32(protocol.OpcodeCMSG_TARGET_CAST),
		uint32(protocol.OpcodeCMSG_TARGET_SCRIPT_CAST),
		uint32(protocol.OpcodeCMSG_TAXICLEARALLNODES),
		uint32(protocol.OpcodeCMSG_TAXICLEARNODE),
		uint32(protocol.OpcodeCMSG_TAXIENABLEALLNODES),
		uint32(protocol.OpcodeCMSG_TAXIENABLENODE),
		uint32(protocol.OpcodeCMSG_TAXISHOWNODES),
		uint32(protocol.OpcodeCMSG_TEST_DROP_RATE),
		uint32(protocol.OpcodeCMSG_TOGGLE_XP_GAIN),
		uint32(protocol.OpcodeCMSG_TRIGGER_CINEMATIC_CHEAT),
		uint32(protocol.OpcodeCMSG_UNCLAIM_LICENSE),
		uint32(protocol.OpcodeCMSG_UNDRESSPLAYER),
		uint32(protocol.OpcodeCMSG_UNITANIMTIER_CHEAT),
		uint32(protocol.OpcodeCMSG_UNLEARN_DANCE_MOVE),
		uint32(protocol.OpcodeCMSG_UNLEARN_SPELL),
		uint32(protocol.OpcodeCMSG_UNLEARN_TALENTS),
		uint32(protocol.OpcodeCMSG_UNUSED6),
		uint32(protocol.OpcodeCMSG_USE_SKILL_CHEAT),
		uint32(protocol.OpcodeCMSG_VOICE_SET_TALKER_MUTED_REQUEST),
		uint32(protocol.OpcodeCMSG_WEATHER_SPEED_CHEAT),
		uint32(protocol.OpcodeCMSG_XP_CHEAT),
		uint32(protocol.OpcodeCMSG_ZONE_MAP),
		uint32(protocol.OpcodeMSG_CHANNEL_START),
		uint32(protocol.OpcodeMSG_CHANNEL_UPDATE),
		uint32(protocol.OpcodeMSG_DELAY_GHOST_TELEPORT),
		uint32(protocol.OpcodeMSG_DEV_SHOWLABEL),
		uint32(protocol.OpcodeMSG_GM_ACCOUNT_ONLINE),
		uint32(protocol.OpcodeMSG_GM_BIND_OTHER),
		uint32(protocol.OpcodeMSG_GM_CHANGE_ARENA_RATING),
		uint32(protocol.OpcodeMSG_GM_DESTROY_CORPSE),
		uint32(protocol.OpcodeMSG_GM_GEARRATING),
		uint32(protocol.OpcodeMSG_GM_RESETINSTANCELIMIT),
		uint32(protocol.OpcodeMSG_GM_SHOWLABEL),
		uint32(protocol.OpcodeMSG_GM_SUMMON),
		uint32(protocol.OpcodeMSG_MOVE_FEATHER_FALL),
		// MSG_MOVE_GRAVITY_CHNG (0x4D2) and MSG_MOVE_HOVER (0x0F7) are
		// STATUS_NEVER DEFINE_SERVER_OPCODE_HANDLERs (Opcodes.cpp:1365,
		// Opcodes.cpp:378): dropped without dispatch in the reference,
		// not routed to the movement handler.
		uint32(protocol.OpcodeMSG_MOVE_GRAVITY_CHNG),
		uint32(protocol.OpcodeMSG_MOVE_HOVER),
		uint32(protocol.OpcodeMSG_MOVE_KNOCK_BACK),
		uint32(protocol.OpcodeMSG_MOVE_ROOT),
		uint32(protocol.OpcodeMSG_MOVE_UNROOT),
		uint32(protocol.OpcodeMSG_MOVE_SET_ALL_SPEED_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_COLLISION_HGT),
		uint32(protocol.OpcodeMSG_MOVE_SET_FLIGHT_BACK_SPEED),
		uint32(protocol.OpcodeMSG_MOVE_SET_FLIGHT_BACK_SPEED_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_FLIGHT_SPEED),
		uint32(protocol.OpcodeMSG_MOVE_SET_FLIGHT_SPEED_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_PITCH_RATE),
		uint32(protocol.OpcodeMSG_MOVE_SET_PITCH_RATE_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_RUN_BACK_SPEED),
		uint32(protocol.OpcodeMSG_MOVE_SET_RUN_BACK_SPEED_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_RUN_SPEED),
		uint32(protocol.OpcodeMSG_MOVE_SET_RUN_SPEED_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_SWIM_BACK_SPEED),
		uint32(protocol.OpcodeMSG_MOVE_SET_SWIM_BACK_SPEED_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_SWIM_SPEED),
		uint32(protocol.OpcodeMSG_MOVE_SET_SWIM_SPEED_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_TURN_RATE),
		uint32(protocol.OpcodeMSG_MOVE_SET_TURN_RATE_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_SET_WALK_SPEED),
		uint32(protocol.OpcodeMSG_MOVE_SET_WALK_SPEED_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_START_SWIM_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_STOP_SWIM_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_TELEPORT),
		uint32(protocol.OpcodeMSG_MOVE_TELEPORT_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_TIME_SKIPPED),
		uint32(protocol.OpcodeMSG_MOVE_TOGGLE_COLLISION_CHEAT),
		uint32(protocol.OpcodeMSG_MOVE_TOGGLE_FALL_LOGGING),
		uint32(protocol.OpcodeMSG_MOVE_TOGGLE_LOGGING),
		uint32(protocol.OpcodeMSG_MOVE_UPDATE_CAN_FLY),
		uint32(protocol.OpcodeMSG_MOVE_UPDATE_CAN_TRANSITION_BETWEEN_SWIM_AND_FLY),
		uint32(protocol.OpcodeMSG_MOVE_WATER_WALK),
		uint32(protocol.OpcodeMSG_NOTIFY_PARTY_SQUELCH),
		uint32(protocol.OpcodeMSG_RAID_READY_CHECK_CONFIRM),
		uint32(protocol.OpcodeMSG_VIEW_PHASE_SHIFT),
		uint32(protocol.OpcodeSMSG_ACCOUNT_DATA_TIMES),
		uint32(protocol.OpcodeSMSG_ACHIEVEMENT_DELETED),
		uint32(protocol.OpcodeSMSG_ACHIEVEMENT_EARNED),
		uint32(protocol.OpcodeSMSG_ACTION_BUTTONS),
		uint32(protocol.OpcodeSMSG_ACTIVATETAXIREPLY),
		uint32(protocol.OpcodeSMSG_ADDON_INFO),
		uint32(protocol.OpcodeSMSG_ADD_RUNE_POWER),
		uint32(protocol.OpcodeSMSG_AFK_MONITOR_INFO_RESPONSE),
		uint32(protocol.OpcodeSMSG_AI_REACTION),
		uint32(protocol.OpcodeSMSG_ALL_ACHIEVEMENT_DATA),
		uint32(protocol.OpcodeSMSG_AREA_SPIRIT_HEALER_TIME),
		uint32(protocol.OpcodeSMSG_AREA_TRIGGER_MESSAGE),
		uint32(protocol.OpcodeSMSG_ARENA_ERROR),
		uint32(protocol.OpcodeSMSG_ARENA_TEAM_CHANGE_FAILED_QUEUED),
		uint32(protocol.OpcodeSMSG_ARENA_TEAM_COMMAND_RESULT),
		uint32(protocol.OpcodeSMSG_ARENA_TEAM_EVENT),
		uint32(protocol.OpcodeSMSG_ARENA_TEAM_INVITE),
		uint32(protocol.OpcodeSMSG_ARENA_TEAM_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_ARENA_TEAM_ROSTER),
		uint32(protocol.OpcodeSMSG_ARENA_TEAM_STATS),
		uint32(protocol.OpcodeSMSG_ARENA_UNIT_DESTROYED),
		uint32(protocol.OpcodeSMSG_ATTACKERSTATEUPDATE),
		uint32(protocol.OpcodeSMSG_ATTACK_START),
		uint32(protocol.OpcodeSMSG_ATTACK_STOP),
		uint32(protocol.OpcodeSMSG_ATTACK_SWING_BAD_FACING),
		uint32(protocol.OpcodeSMSG_ATTACK_SWING_CANT_ATTACK),
		uint32(protocol.OpcodeSMSG_ATTACK_SWING_DEAD_TARGET),
		uint32(protocol.OpcodeSMSG_ATTACK_SWING_NOT_IN_RANGE),
		uint32(protocol.OpcodeSMSG_AUCTION_BIDDER_LIST_RESULT),
		uint32(protocol.OpcodeSMSG_AUCTION_BIDDER_NOTIFICATION),
		uint32(protocol.OpcodeSMSG_AUCTION_COMMAND_RESULT),
		uint32(protocol.OpcodeSMSG_AUCTION_LIST_PENDING_SALES),
		uint32(protocol.OpcodeSMSG_AUCTION_LIST_RESULT),
		uint32(protocol.OpcodeSMSG_AUCTION_OWNER_LIST_RESULT),
		uint32(protocol.OpcodeSMSG_AUCTION_OWNER_NOTIFICATION),
		uint32(protocol.OpcodeSMSG_AUCTION_REMOVED_NOTIFICATION),
		uint32(protocol.OpcodeSMSG_AURACASTLOG),
		uint32(protocol.OpcodeSMSG_AURA_UPDATE),
		uint32(protocol.OpcodeSMSG_AURA_UPDATE_ALL),
		uint32(protocol.OpcodeSMSG_AUTH_CHALLENGE),
		uint32(protocol.OpcodeSMSG_AUTH_RESPONSE),
		uint32(protocol.OpcodeSMSG_AUTH_SRP6_RESPONSE),
		uint32(protocol.OpcodeSMSG_AVAILABLE_VOICE_CHANNEL),
		uint32(protocol.OpcodeSMSG_BARBER_SHOP_RESULT),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_LIST),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_MGR_EJECTED),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_MGR_EJECT_PENDING),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_MGR_ENTERED),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_MGR_ENTRY_INVITE),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_MGR_QUEUE_INVITE),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_MGR_QUEUE_REQUEST_RESPONSE),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_MGR_STATE_CHANGE),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_PORT_DENIED),
		uint32(protocol.OpcodeSMSG_BATTLEFIELD_STATUS),
		uint32(protocol.OpcodeSMSG_BATTLEGROUND_INFO_THROTTLED),
		uint32(protocol.OpcodeSMSG_BATTLEGROUND_PLAYER_JOINED),
		uint32(protocol.OpcodeSMSG_BATTLEGROUND_PLAYER_LEFT),
		uint32(protocol.OpcodeSMSG_BINDER_CONFIRM),
		uint32(protocol.OpcodeSMSG_BINDZONEREPLY),
		uint32(protocol.OpcodeSMSG_BIND_POINT_UPDATE),
		uint32(protocol.OpcodeSMSG_BREAK_TARGET),
		uint32(protocol.OpcodeSMSG_BUY_BANK_SLOT_RESULT),
		uint32(protocol.OpcodeSMSG_BUY_FAILED),
		uint32(protocol.OpcodeSMSG_BUY_ITEM),
		uint32(protocol.OpcodeSMSG_CALENDAR_ARENA_TEAM),
		uint32(protocol.OpcodeSMSG_CALENDAR_CLEAR_PENDING_ACTION),
		uint32(protocol.OpcodeSMSG_CALENDAR_COMMAND_RESULT),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_INVITE),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_INVITE_ALERT),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_INVITE_NOTES),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_INVITE_NOTES_ALERT),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_INVITE_REMOVED),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_INVITE_REMOVED_ALERT),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_INVITE_STATUS_ALERT),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_MODERATOR_STATUS_ALERT),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_REMOVED_ALERT),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_STATUS),
		uint32(protocol.OpcodeSMSG_CALENDAR_EVENT_UPDATED_ALERT),
		uint32(protocol.OpcodeSMSG_CALENDAR_FILTER_GUILD),
		uint32(protocol.OpcodeSMSG_CALENDAR_RAID_LOCKOUT_ADDED),
		uint32(protocol.OpcodeSMSG_CALENDAR_RAID_LOCKOUT_REMOVED),
		uint32(protocol.OpcodeSMSG_CALENDAR_RAID_LOCKOUT_UPDATED),
		uint32(protocol.OpcodeSMSG_CALENDAR_SEND_CALENDAR),
		uint32(protocol.OpcodeSMSG_CALENDAR_SEND_EVENT),
		uint32(protocol.OpcodeSMSG_CALENDAR_SEND_NUM_PENDING),
		uint32(protocol.OpcodeSMSG_CAMERA_SHAKE),
		uint32(protocol.OpcodeSMSG_CANCEL_AUTO_REPEAT),
		uint32(protocol.OpcodeSMSG_CANCEL_COMBAT),
		uint32(protocol.OpcodeSMSG_CAST_FAILED),
		uint32(protocol.OpcodeSMSG_CHANGEPLAYER_DIFFICULTY_RESULT),
		uint32(protocol.OpcodeSMSG_CHANNEL_LIST),
		uint32(protocol.OpcodeSMSG_CHANNEL_MEMBER_COUNT),
		uint32(protocol.OpcodeSMSG_CHANNEL_NOTIFY),
		uint32(protocol.OpcodeSMSG_CHARACTER_LOGIN_FAILED),
		uint32(protocol.OpcodeSMSG_CHARACTER_PROFILE),
		uint32(protocol.OpcodeSMSG_CHARACTER_PROFILE_REALM_CONNECTED),
		uint32(protocol.OpcodeSMSG_CHAR_CREATE),
		uint32(protocol.OpcodeSMSG_CHAR_CUSTOMIZE),
		uint32(protocol.OpcodeSMSG_CHAR_DELETE),
		uint32(protocol.OpcodeSMSG_CHAR_ENUM),
		uint32(protocol.OpcodeSMSG_CHAR_FACTION_CHANGE),
		uint32(protocol.OpcodeSMSG_CHAR_RENAME),
		uint32(protocol.OpcodeSMSG_CHAT_NOT_IN_PARTY),
		uint32(protocol.OpcodeSMSG_CHAT_PLAYER_AMBIGUOUS),
		uint32(protocol.OpcodeSMSG_CHAT_PLAYER_NOT_FOUND),
		uint32(protocol.OpcodeSMSG_CHAT_RESTRICTED),
		uint32(protocol.OpcodeSMSG_CHAT_SERVER_MESSAGE),
		uint32(protocol.OpcodeSMSG_CHAT_WRONG_FACTION),
		uint32(protocol.OpcodeSMSG_CHEAT_DUMP_ITEMS_DEBUG_ONLY_RESPONSE),
		uint32(protocol.OpcodeSMSG_CHEAT_DUMP_ITEMS_DEBUG_ONLY_RESPONSE_WRITE_FILE),
		uint32(protocol.OpcodeSMSG_CHEAT_PLAYER_LOOKUP),
		uint32(protocol.OpcodeSMSG_CHECK_FOR_BOTS),
		uint32(protocol.OpcodeSMSG_CLEAR_COOLDOWN),
		uint32(protocol.OpcodeSMSG_CLEAR_EXTRA_AURA_INFO_OBSOLETE),
		uint32(protocol.OpcodeSMSG_CLEAR_FAR_SIGHT_IMMEDIATE),
		uint32(protocol.OpcodeSMSG_CLEAR_TARGET),
		uint32(protocol.OpcodeSMSG_CLIENTCACHE_VERSION),
		uint32(protocol.OpcodeSMSG_CLIENT_CONTROL_UPDATE),
		uint32(protocol.OpcodeSMSG_COMBAT_EVENT_FAILED),
		uint32(protocol.OpcodeSMSG_COMMENTATOR_GET_PLAYER_INFO),
		uint32(protocol.OpcodeSMSG_COMMENTATOR_MAP_INFO),
		uint32(protocol.OpcodeSMSG_COMMENTATOR_PLAYER_INFO),
		uint32(protocol.OpcodeSMSG_COMMENTATOR_SKIRMISH_QUEUE_RESULT1),
		uint32(protocol.OpcodeSMSG_COMMENTATOR_SKIRMISH_QUEUE_RESULT2),
		uint32(protocol.OpcodeSMSG_COMMENTATOR_STATE_CHANGED),
		uint32(protocol.OpcodeSMSG_COMPLAIN_RESULT),
		uint32(protocol.OpcodeSMSG_COMPRESSED_MOVES),
		uint32(protocol.OpcodeSMSG_COMPRESSED_UPDATE_OBJECT),
		uint32(protocol.OpcodeSMSG_COMSAT_CONNECT_FAIL),
		uint32(protocol.OpcodeSMSG_COMSAT_DISCONNECT),
		uint32(protocol.OpcodeSMSG_COMSAT_RECONNECT_TRY),
		uint32(protocol.OpcodeSMSG_CONTACT_LIST),
		uint32(protocol.OpcodeSMSG_CONVERT_RUNE),
		uint32(protocol.OpcodeSMSG_COOLDOWN_CHEAT),
		uint32(protocol.OpcodeSMSG_COOLDOWN_EVENT),
		uint32(protocol.OpcodeSMSG_CORPSE_MAP_POSITION_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_CORPSE_NOT_IN_INSTANCE),
		uint32(protocol.OpcodeSMSG_CORPSE_RECLAIM_DELAY),
		uint32(protocol.OpcodeSMSG_CREATURE_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_CRITERIA_DELETED),
		uint32(protocol.OpcodeSMSG_CRITERIA_UPDATE),
		uint32(protocol.OpcodeSMSG_CROSSED_INEBRIATION_THRESHOLD),
		uint32(protocol.OpcodeSMSG_DAMAGE_CALC_LOG),
		uint32(protocol.OpcodeSMSG_DANCE_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_DBLOOKUP),
		uint32(protocol.OpcodeSMSG_DEATH_RELEASE_LOC),
		uint32(protocol.OpcodeSMSG_DEBUGAURAPROC),
		uint32(protocol.OpcodeSMSG_DEBUG_AISTATE),
		uint32(protocol.OpcodeSMSG_DEBUG_LIST_TARGETS),
		uint32(protocol.OpcodeSMSG_DEBUG_SERVER_GEO),
		// SMSG_DEFENSE_MESSAGE (0x33A) is a STATUS_NEVER server-to-client opcode
		// (Opcodes.cpp:957): the reference builds it in DefenseMessageBuilder
		// (OutdoorPvP.cpp:42-46: u32 zoneId, u32 text.length(), cstring) from
		// OutdoorPvP::SendDefenseMessage (OutdoorPvP.cpp:658-663), called by the
		// OutdoorPvP zone scripts on tower/capture flips (OutdoorPvPEP.cpp:109,
		// OutdoorPvPHP.cpp:214, OutdoorPvPNA.cpp:259, OutdoorPvPTF.cpp:322,
		// OutdoorPvPZM.cpp:136); outdoor_pvp.go sends it, so an inbound copy
		// stays null.
		uint32(protocol.OpcodeSMSG_DEFENSE_MESSAGE),
		uint32(protocol.OpcodeSMSG_DESTROY_OBJECT),
		uint32(protocol.OpcodeSMSG_DESTRUCTIBLE_BUILDING_DAMAGE),
		uint32(protocol.OpcodeSMSG_DISMOUNT),
		uint32(protocol.OpcodeSMSG_DISMOUNTRESULT),
		uint32(protocol.OpcodeSMSG_DISPEL_FAILED),
		uint32(protocol.OpcodeSMSG_DUEL_COMPLETE),
		uint32(protocol.OpcodeSMSG_DUEL_COUNTDOWN),
		uint32(protocol.OpcodeSMSG_DUEL_INBOUNDS),
		uint32(protocol.OpcodeSMSG_DUEL_OUTOFBOUNDS),
		uint32(protocol.OpcodeSMSG_DUEL_REQUESTED),
		uint32(protocol.OpcodeSMSG_DUEL_WINNER),
		uint32(protocol.OpcodeSMSG_DUMP_OBJECTS_DATA),
		uint32(protocol.OpcodeSMSG_DURABILITY_DAMAGE_DEATH),
		uint32(protocol.OpcodeSMSG_DYNAMIC_DROP_ROLL_RESULT),
		uint32(protocol.OpcodeSMSG_ECHO_PARTY_SQUELCH),
		uint32(protocol.OpcodeSMSG_EMOTE),
		uint32(protocol.OpcodeSMSG_ENABLE_BARBER_SHOP),
		uint32(protocol.OpcodeSMSG_ENCHANTMENTLOG),
		uint32(protocol.OpcodeSMSG_ENVIRONMENTAL_DAMAGE_LOG),
		uint32(protocol.OpcodeSMSG_EQUIPMENT_SET_LIST),
		uint32(protocol.OpcodeSMSG_EQUIPMENT_SET_SAVED),
		uint32(protocol.OpcodeSMSG_EQUIPMENT_SET_USE_RESULT),
		uint32(protocol.OpcodeSMSG_EXPECTED_SPAM_RECORDS),
		uint32(protocol.OpcodeSMSG_EXPLORATION_EXPERIENCE),
		uint32(protocol.OpcodeSMSG_FEATURE_SYSTEM_STATUS),
		uint32(protocol.OpcodeSMSG_FEIGN_DEATH_RESISTED),
		uint32(protocol.OpcodeSMSG_FISH_ESCAPED),
		uint32(protocol.OpcodeSMSG_FISH_NOT_HOOKED),
		uint32(protocol.OpcodeSMSG_FLIGHT_SPLINE_SYNC),
		uint32(protocol.OpcodeSMSG_FORCEACTIONSHOW),
		uint32(protocol.OpcodeSMSG_FORCED_DEATH_UPDATE),
		uint32(protocol.OpcodeSMSG_FORCE_ANIM),
		uint32(protocol.OpcodeSMSG_FORCE_DISPLAY_UPDATE),
		uint32(protocol.OpcodeSMSG_FORCE_FLIGHT_BACK_SPEED_CHANGE),
		uint32(protocol.OpcodeSMSG_FORCE_FLIGHT_SPEED_CHANGE),
		uint32(protocol.OpcodeSMSG_FORCE_MOVE_ROOT),
		uint32(protocol.OpcodeSMSG_FORCE_MOVE_UNROOT),
		uint32(protocol.OpcodeSMSG_FORCE_PITCH_RATE_CHANGE),
		uint32(protocol.OpcodeSMSG_FORCE_RUN_BACK_SPEED_CHANGE),
		uint32(protocol.OpcodeSMSG_FORCE_RUN_SPEED_CHANGE),
		uint32(protocol.OpcodeSMSG_FORCE_SEND_QUEUED_PACKETS),
		uint32(protocol.OpcodeSMSG_FORCE_SET_VEHICLE_REC_ID),
		uint32(protocol.OpcodeSMSG_FORCE_SWIM_BACK_SPEED_CHANGE),
		uint32(protocol.OpcodeSMSG_FORCE_SWIM_SPEED_CHANGE),
		uint32(protocol.OpcodeSMSG_FORCE_TURN_RATE_CHANGE),
		uint32(protocol.OpcodeSMSG_FORCE_WALK_SPEED_CHANGE),
		uint32(protocol.OpcodeSMSG_FRIEND_STATUS),
		uint32(protocol.OpcodeSMSG_GAMEOBJECT_CUSTOM_ANIM),
		uint32(protocol.OpcodeSMSG_GAMEOBJECT_DESPAWN_ANIM),
		uint32(protocol.OpcodeSMSG_GAMEOBJECT_PAGETEXT),
		uint32(protocol.OpcodeSMSG_GAMEOBJECT_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_GAMEOBJECT_RESET_STATE),
		uint32(protocol.OpcodeSMSG_GAMESPEED_SET),
		uint32(protocol.OpcodeSMSG_GAMETIMEBIAS_SET),
		uint32(protocol.OpcodeSMSG_GAMETIME_SET),
		uint32(protocol.OpcodeSMSG_GAMETIME_UPDATE),
		uint32(protocol.OpcodeSMSG_GHOSTEE_GONE),
		uint32(protocol.OpcodeSMSG_GMRESPONSE_CREATE_TICKET),
		uint32(protocol.OpcodeSMSG_GMRESPONSE_DB_ERROR),
		uint32(protocol.OpcodeSMSG_GMRESPONSE_RECEIVED),
		uint32(protocol.OpcodeSMSG_GMRESPONSE_STATUS_UPDATE),
		uint32(protocol.OpcodeSMSG_GMTICKET_CREATE),
		uint32(protocol.OpcodeSMSG_GMTICKET_DELETETICKET),
		uint32(protocol.OpcodeSMSG_GMTICKET_GETTICKET),
		uint32(protocol.OpcodeSMSG_GMTICKET_SYSTEMSTATUS),
		uint32(protocol.OpcodeSMSG_GMTICKET_UPDATETEXT),
		uint32(protocol.OpcodeSMSG_GM_MESSAGECHAT),
		uint32(protocol.OpcodeSMSG_GM_PLAYER_INFO),
		uint32(protocol.OpcodeSMSG_GM_TICKET_STATUS_UPDATE),
		uint32(protocol.OpcodeSMSG_GODMODE),
		uint32(protocol.OpcodeSMSG_GOGOGO_OBSOLETE),
		uint32(protocol.OpcodeSMSG_GOSSIP_COMPLETE),
		uint32(protocol.OpcodeSMSG_GOSSIP_MESSAGE),
		uint32(protocol.OpcodeSMSG_GOSSIP_POI),
		uint32(protocol.OpcodeSMSG_GROUPACTION_THROTTLED),
		uint32(protocol.OpcodeSMSG_GROUP_CANCEL),
		uint32(protocol.OpcodeSMSG_GROUP_DECLINE),
		uint32(protocol.OpcodeSMSG_GROUP_DESTROYED),
		uint32(protocol.OpcodeSMSG_GROUP_INVITE),
		uint32(protocol.OpcodeSMSG_GROUP_JOINED_BATTLEGROUND),
		uint32(protocol.OpcodeSMSG_GROUP_LIST),
		uint32(protocol.OpcodeSMSG_GROUP_SET_LEADER),
		uint32(protocol.OpcodeSMSG_GROUP_UNINVITE),
		uint32(protocol.OpcodeSMSG_GUILD_BANK_LIST),
		uint32(protocol.OpcodeSMSG_GUILD_COMMAND_RESULT),
		uint32(protocol.OpcodeSMSG_GUILD_DECLINE),
		uint32(protocol.OpcodeSMSG_GUILD_EVENT),
		uint32(protocol.OpcodeSMSG_GUILD_INFO),
		uint32(protocol.OpcodeSMSG_GUILD_INVITE),
		uint32(protocol.OpcodeSMSG_GUILD_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_GUILD_ROSTER),
		uint32(protocol.OpcodeSMSG_HEALTH_UPDATE),
		uint32(protocol.OpcodeSMSG_HIGHEST_THREAT_UPDATE),
		uint32(protocol.OpcodeSMSG_IGNORE_DIMINISHING_RETURNS_CHEAT),
		uint32(protocol.OpcodeSMSG_IGNORE_REQUIREMENTS_CHEAT),
		uint32(protocol.OpcodeSMSG_INITIALIZE_FACTIONS),
		uint32(protocol.OpcodeSMSG_INITIAL_SPELLS),
		uint32(protocol.OpcodeSMSG_INIT_EXTRA_AURA_INFO_OBSOLETE),
		uint32(protocol.OpcodeSMSG_INIT_WORLD_STATES),
		uint32(protocol.OpcodeSMSG_INSPECT_RESULTS_UPDATE),
		uint32(protocol.OpcodeSMSG_INSPECT_TALENT),
		uint32(protocol.OpcodeSMSG_INSTANCE_DIFFICULTY),
		uint32(protocol.OpcodeSMSG_INSTANCE_LOCK_WARNING_QUERY),
		uint32(protocol.OpcodeSMSG_INSTANCE_RESET),
		uint32(protocol.OpcodeSMSG_INSTANCE_RESET_FAILED),
		uint32(protocol.OpcodeSMSG_INSTANCE_SAVE_CREATED),
		uint32(protocol.OpcodeSMSG_INVALIDATE_DANCE),
		uint32(protocol.OpcodeSMSG_INVALIDATE_PLAYER),
		uint32(protocol.OpcodeSMSG_INVALID_PROMOTION_CODE),
		uint32(protocol.OpcodeSMSG_INVENTORY_CHANGE_FAILURE),
		uint32(protocol.OpcodeSMSG_ITEM_COOLDOWN),
		uint32(protocol.OpcodeSMSG_ITEM_ENCHANT_TIME_UPDATE),
		uint32(protocol.OpcodeSMSG_ITEM_NAME_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_ITEM_PUSH_RESULT),
		uint32(protocol.OpcodeSMSG_ITEM_QUERY_MULTIPLE_RESPONSE),
		uint32(protocol.OpcodeSMSG_ITEM_QUERY_SINGLE_RESPONSE),
		uint32(protocol.OpcodeSMSG_ITEM_REFUND_INFO_RESPONSE),
		uint32(protocol.OpcodeSMSG_ITEM_REFUND_RESULT),
		uint32(protocol.OpcodeSMSG_ITEM_TEXT_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_ITEM_TIME_UPDATE),
		uint32(protocol.OpcodeSMSG_JOINED_BATTLEGROUND_QUEUE),
		uint32(protocol.OpcodeSMSG_KICK_REASON),
		uint32(protocol.OpcodeSMSG_LEARNED_DANCE_MOVES),
		uint32(protocol.OpcodeSMSG_LEARNED_SPELL),
		uint32(protocol.OpcodeSMSG_LEVELUP_INFO),
		uint32(protocol.OpcodeSMSG_LFG_BOOT_PROPOSAL_UPDATE),
		uint32(protocol.OpcodeSMSG_LFG_DISABLED),
		uint32(protocol.OpcodeSMSG_LFG_JOIN_RESULT),
		uint32(protocol.OpcodeSMSG_LFG_OFFER_CONTINUE),
		uint32(protocol.OpcodeSMSG_LFG_PARTY_INFO),
		uint32(protocol.OpcodeSMSG_LFG_PLAYER_INFO),
		uint32(protocol.OpcodeSMSG_LFG_PLAYER_REWARD),
		uint32(protocol.OpcodeSMSG_LFG_PROPOSAL_UPDATE),
		uint32(protocol.OpcodeSMSG_LFG_QUEUE_STATUS),
		uint32(protocol.OpcodeSMSG_LFG_ROLE_CHECK_UPDATE),
		uint32(protocol.OpcodeSMSG_LFG_ROLE_CHOSEN),
		uint32(protocol.OpcodeSMSG_LFG_TELEPORT_DENIED),
		uint32(protocol.OpcodeSMSG_LFG_UPDATE_PARTY),
		uint32(protocol.OpcodeSMSG_LFG_UPDATE_PLAYER),
		uint32(protocol.OpcodeSMSG_LFG_UPDATE_SEARCH),
		uint32(protocol.OpcodeSMSG_LIST_INVENTORY),
		uint32(protocol.OpcodeSMSG_LOGIN_SET_TIME_SPEED),
		uint32(protocol.OpcodeSMSG_LOGIN_VERIFY_WORLD),
		uint32(protocol.OpcodeSMSG_LOGOUT_CANCEL_ACK),
		uint32(protocol.OpcodeSMSG_LOGOUT_COMPLETE),
		uint32(protocol.OpcodeSMSG_LOGOUT_RESPONSE),
		uint32(protocol.OpcodeSMSG_LOG_XPGAIN),
		uint32(protocol.OpcodeSMSG_LOOT_ALL_PASSED),
		uint32(protocol.OpcodeSMSG_LOOT_CLEAR_MONEY),
		uint32(protocol.OpcodeSMSG_LOOT_ITEM_NOTIFY),
		uint32(protocol.OpcodeSMSG_LOOT_LIST),
		uint32(protocol.OpcodeSMSG_LOOT_MASTER_LIST),
		uint32(protocol.OpcodeSMSG_LOOT_MONEY_NOTIFY),
		uint32(protocol.OpcodeSMSG_LOOT_RELEASE_RESPONSE),
		uint32(protocol.OpcodeSMSG_LOOT_REMOVED),
		uint32(protocol.OpcodeSMSG_LOOT_RESPONSE),
		uint32(protocol.OpcodeSMSG_LOOT_ROLL),
		uint32(protocol.OpcodeSMSG_LOOT_ROLL_WON),
		uint32(protocol.OpcodeSMSG_LOOT_SLOT_CHANGED),
		uint32(protocol.OpcodeSMSG_LOOT_START_ROLL),
		uint32(protocol.OpcodeSMSG_LOTTERY_QUERY_RESULT_OBSOLETE),
		uint32(protocol.OpcodeSMSG_LOTTERY_RESULT_OBSOLETE),
		uint32(protocol.OpcodeSMSG_MAIL_LIST_RESULT),
		uint32(protocol.OpcodeSMSG_MESSAGECHAT),
		uint32(protocol.OpcodeSMSG_MINIGAME_MOVE_FAILED),
		uint32(protocol.OpcodeSMSG_MINIGAME_SETUP),
		uint32(protocol.OpcodeSMSG_MINIGAME_STATE),
		uint32(protocol.OpcodeSMSG_MIRRORIMAGE_DATA),
		uint32(protocol.OpcodeSMSG_MODIFY_COOLDOWN),
		uint32(protocol.OpcodeSMSG_MONSTER_MOVE),
		uint32(protocol.OpcodeSMSG_MONSTER_MOVE_TRANSPORT),
		uint32(protocol.OpcodeSMSG_MOTD),
		uint32(protocol.OpcodeSMSG_MOUNTSPECIAL_ANIM),
		uint32(protocol.OpcodeSMSG_MOUNT_RESULT),
		uint32(protocol.OpcodeSMSG_MOVE_CHARACTER_CHEAT),
		uint32(protocol.OpcodeSMSG_MOVE_FEATHER_FALL),
		uint32(protocol.OpcodeSMSG_MOVE_GRAVITY_DISABLE),
		uint32(protocol.OpcodeSMSG_MOVE_GRAVITY_ENABLE),
		uint32(protocol.OpcodeSMSG_MOVE_KNOCK_BACK),
		uint32(protocol.OpcodeSMSG_MOVE_LAND_WALK),
		uint32(protocol.OpcodeSMSG_MOVE_NORMAL_FALL),
		uint32(protocol.OpcodeSMSG_MOVE_SET_CAN_FLY),
		uint32(protocol.OpcodeSMSG_MOVE_SET_CAN_TRANSITION_BETWEEN_SWIM_AND_FLY),
		uint32(protocol.OpcodeSMSG_MOVE_SET_COLLISION_HGT),
		uint32(protocol.OpcodeSMSG_MOVE_SET_HOVER),
		uint32(protocol.OpcodeSMSG_MOVE_UNSET_CAN_FLY),
		uint32(protocol.OpcodeSMSG_MOVE_UNSET_CAN_TRANSITION_BETWEEN_SWIM_AND_FLY),
		uint32(protocol.OpcodeSMSG_MOVE_UNSET_HOVER),
		uint32(protocol.OpcodeSMSG_MOVE_WATER_WALK),
		uint32(protocol.OpcodeSMSG_MULTIPLE_MOVES),
		uint32(protocol.OpcodeSMSG_MULTIPLE_PACKETS),
		uint32(protocol.OpcodeSMSG_NAME_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_NEW_TAXI_PATH),
		uint32(protocol.OpcodeSMSG_NEW_WORLD),
		uint32(protocol.OpcodeSMSG_NOTIFICATION),
		uint32(protocol.OpcodeSMSG_NOTIFY_DANCE),
		uint32(protocol.OpcodeSMSG_NOTIFY_DEST_LOC_SPELL_CAST),
		uint32(protocol.OpcodeSMSG_NPC_TEXT_UPDATE),
		uint32(protocol.OpcodeSMSG_NPC_WONT_TALK),
		uint32(protocol.OpcodeSMSG_OFFER_PETITION_ERROR),
		uint32(protocol.OpcodeSMSG_ON_CANCEL_EXPECTED_RIDE_VEHICLE_AURA),
		uint32(protocol.OpcodeSMSG_OPEN_CONTAINER),
		uint32(protocol.OpcodeSMSG_OPEN_LFG_DUNGEON_FINDER),
		uint32(protocol.OpcodeSMSG_OVERRIDE_LIGHT),
		uint32(protocol.OpcodeSMSG_PAGE_TEXT_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_PARTYKILLLOG),
		uint32(protocol.OpcodeSMSG_PARTY_COMMAND_RESULT),
		uint32(protocol.OpcodeSMSG_PARTY_MEMBER_STATS),
		uint32(protocol.OpcodeSMSG_PARTY_MEMBER_STATS_FULL),
		uint32(protocol.OpcodeSMSG_PAUSE_MIRROR_TIMER),
		uint32(protocol.OpcodeSMSG_PERIODICAURALOG),
		uint32(protocol.OpcodeSMSG_PETGODMODE),
		uint32(protocol.OpcodeSMSG_PETITION_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_PETITION_SHOWLIST),
		uint32(protocol.OpcodeSMSG_PETITION_SHOW_SIGNATURES),
		uint32(protocol.OpcodeSMSG_PETITION_SIGN_RESULTS),
		uint32(protocol.OpcodeSMSG_PET_ACTION_FEEDBACK),
		uint32(protocol.OpcodeSMSG_PET_ACTION_SOUND),
		uint32(protocol.OpcodeSMSG_PET_BROKEN),
		uint32(protocol.OpcodeSMSG_PET_CAST_FAILED),
		uint32(protocol.OpcodeSMSG_PET_DISMISS_SOUND),
		uint32(protocol.OpcodeSMSG_PET_GUIDS),
		uint32(protocol.OpcodeSMSG_PET_LEARNED_SPELL),
		uint32(protocol.OpcodeSMSG_PET_MODE),
		uint32(protocol.OpcodeSMSG_PET_NAME_INVALID),
		uint32(protocol.OpcodeSMSG_PET_NAME_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_PET_RENAMEABLE),
		uint32(protocol.OpcodeSMSG_PET_SPELLS),
		uint32(protocol.OpcodeSMSG_PET_TAME_FAILURE),
		uint32(protocol.OpcodeSMSG_PET_UNLEARNED_SPELL),
		uint32(protocol.OpcodeSMSG_PET_UNLEARN_CONFIRM),
		uint32(protocol.OpcodeSMSG_PET_UPDATE_COMBO_POINTS),
		uint32(protocol.OpcodeSMSG_PLAYED_TIME),
		uint32(protocol.OpcodeSMSG_PLAYERBINDERROR),
		uint32(protocol.OpcodeSMSG_PLAYER_BOUND),
		uint32(protocol.OpcodeSMSG_PLAYER_SKINNED),
		uint32(protocol.OpcodeSMSG_PLAYER_VEHICLE_DATA),
		uint32(protocol.OpcodeSMSG_PLAY_DANCE),
		uint32(protocol.OpcodeSMSG_PLAY_MUSIC),
		uint32(protocol.OpcodeSMSG_PLAY_OBJECT_SOUND),
		uint32(protocol.OpcodeSMSG_PLAY_SOUND),
		uint32(protocol.OpcodeSMSG_PLAY_SPELL_IMPACT),
		uint32(protocol.OpcodeSMSG_PLAY_SPELL_VISUAL),
		uint32(protocol.OpcodeSMSG_PLAY_TIME_WARNING),
		uint32(protocol.OpcodeSMSG_PONG),
		uint32(protocol.OpcodeSMSG_POWER_UPDATE),
		uint32(protocol.OpcodeSMSG_PRE_RESURRECT),
		uint32(protocol.OpcodeSMSG_PROCRESIST),
		uint32(protocol.OpcodeSMSG_PROFILEDATA_RESPONSE),
		uint32(protocol.OpcodeSMSG_PROPOSE_LEVEL_GRANT),
		uint32(protocol.OpcodeSMSG_PVP_CREDIT),
		uint32(protocol.OpcodeSMSG_PVP_QUEUE_STATS),
		uint32(protocol.OpcodeSMSG_QUERY_OBJECT_POSITION),
		uint32(protocol.OpcodeSMSG_QUERY_OBJECT_ROTATION),
		uint32(protocol.OpcodeSMSG_QUERY_QUESTS_COMPLETED_RESPONSE),
		uint32(protocol.OpcodeSMSG_QUERY_TIME_RESPONSE),
		uint32(protocol.OpcodeSMSG_QUESTGIVER_QUEST_COMPLETE),
		uint32(protocol.OpcodeSMSG_QUESTGIVER_QUEST_FAILED),
		uint32(protocol.OpcodeSMSG_QUESTGIVER_QUEST_INVALID),
		uint32(protocol.OpcodeSMSG_QUESTGIVER_QUEST_LIST),
		uint32(protocol.OpcodeSMSG_QUESTGIVER_REQUEST_ITEMS),
		uint32(protocol.OpcodeSMSG_QUESTGIVER_STATUS),
		uint32(protocol.OpcodeSMSG_QUESTGIVER_STATUS_MULTIPLE),
		uint32(protocol.OpcodeSMSG_QUESTLOG_FULL),
		uint32(protocol.OpcodeSMSG_QUESTUPDATE_ADD_ITEM),
		uint32(protocol.OpcodeSMSG_QUESTUPDATE_ADD_KILL),
		uint32(protocol.OpcodeSMSG_QUESTUPDATE_ADD_PVP_KILL),
		uint32(protocol.OpcodeSMSG_QUESTUPDATE_COMPLETE),
		uint32(protocol.OpcodeSMSG_QUESTUPDATE_FAILED),
		uint32(protocol.OpcodeSMSG_QUESTUPDATE_FAILEDTIMER),
		uint32(protocol.OpcodeSMSG_QUEST_CONFIRM_ACCEPT),
		uint32(protocol.OpcodeSMSG_QUEST_FORCE_REMOVE),
		uint32(protocol.OpcodeSMSG_QUEST_GIVER_OFFER_REWARD_MESSAGE),
		uint32(protocol.OpcodeSMSG_QUEST_GIVER_QUEST_DETAILS),
		uint32(protocol.OpcodeSMSG_QUEST_POI_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_QUEST_QUERY_RESPONSE),
		uint32(protocol.OpcodeSMSG_RAID_GROUP_ONLY),
		uint32(protocol.OpcodeSMSG_RAID_INSTANCE_INFO),
		uint32(protocol.OpcodeSMSG_RAID_INSTANCE_MESSAGE),
		uint32(protocol.OpcodeSMSG_RAID_READY_CHECK_ERROR),
		uint32(protocol.OpcodeSMSG_READ_ITEM_FAILED),
		uint32(protocol.OpcodeSMSG_READ_ITEM_OK),
		uint32(protocol.OpcodeSMSG_REALM_SPLIT),
		uint32(protocol.OpcodeSMSG_REAL_GROUP_UPDATE),
		uint32(protocol.OpcodeSMSG_RECEIVED_MAIL),
		uint32(protocol.OpcodeSMSG_REDIRECT_CLIENT),
		uint32(protocol.OpcodeSMSG_REFER_A_FRIEND_EXPIRED),
		uint32(protocol.OpcodeSMSG_REFER_A_FRIEND_FAILURE),
		uint32(protocol.OpcodeSMSG_REMOVED_FROM_PVP_QUEUE),
		uint32(protocol.OpcodeSMSG_REMOVED_SPELL),
		uint32(protocol.OpcodeSMSG_REPORT_PVP_AFK_RESULT),
		uint32(protocol.OpcodeSMSG_RESET_FAILED_NOTIFY),
		uint32(protocol.OpcodeSMSG_RESET_RANGED_COMBAT_TIMER),
		uint32(protocol.OpcodeSMSG_RESISTLOG),
		uint32(protocol.OpcodeSMSG_RESPOND_INSPECT_ACHIEVEMENTS),
		uint32(protocol.OpcodeSMSG_RESUME_CAST_BAR),
		uint32(protocol.OpcodeSMSG_RESURRECT_FAILED),
		uint32(protocol.OpcodeSMSG_RESURRECT_REQUEST),
		uint32(protocol.OpcodeSMSG_RESYNC_RUNES),
		uint32(protocol.OpcodeSMSG_RWHOIS),
		uint32(protocol.OpcodeSMSG_SCRIPT_MESSAGE),
		uint32(protocol.OpcodeSMSG_SELL_ITEM),
		uint32(protocol.OpcodeSMSG_SEND_ALL_COMBAT_LOG),
		uint32(protocol.OpcodeSMSG_SEND_MAIL_RESULT),
		uint32(protocol.OpcodeSMSG_SEND_UNLEARN_SPELLS),
		uint32(protocol.OpcodeSMSG_SERVERINFO),
		uint32(protocol.OpcodeSMSG_SERVERTIME),
		uint32(protocol.OpcodeSMSG_SERVER_BUCK_DATA),
		uint32(protocol.OpcodeSMSG_SERVER_BUCK_DATA_START),
		uint32(protocol.OpcodeSMSG_SERVER_FIRST_ACHIEVEMENT),
		uint32(protocol.OpcodeSMSG_SERVER_INFO_RESPONSE),
		uint32(protocol.OpcodeSMSG_SET_EXTRA_AURA_INFO_NEED_UPDATE_OBSOLETE),
		uint32(protocol.OpcodeSMSG_SET_EXTRA_AURA_INFO_OBSOLETE),
		uint32(protocol.OpcodeSMSG_SET_FACTION_ATWAR),
		uint32(protocol.OpcodeSMSG_SET_FACTION_STANDING),
		uint32(protocol.OpcodeSMSG_SET_FACTION_VISIBLE),
		uint32(protocol.OpcodeSMSG_SET_FLAT_SPELL_MODIFIER),
		uint32(protocol.OpcodeSMSG_SET_FORCED_REACTIONS),
		uint32(protocol.OpcodeSMSG_SET_PCT_SPELL_MODIFIER),
		uint32(protocol.OpcodeSMSG_SET_PHASE_SHIFT),
		uint32(protocol.OpcodeSMSG_SET_PLAYER_DECLINED_NAMES_RESULT),
		uint32(protocol.OpcodeSMSG_SET_PROFICIENCY),
		uint32(protocol.OpcodeSMSG_SET_PROJECTILE_POSITION),
		uint32(protocol.OpcodeSMSG_SHOWTAXINODES),
		uint32(protocol.OpcodeSMSG_SHOW_BANK),
		uint32(protocol.OpcodeSMSG_SHOW_MAILBOX),
		uint32(protocol.OpcodeSMSG_SOCKET_GEMS_RESULT),
		uint32(protocol.OpcodeSMSG_SPELLBREAKLOG),
		uint32(protocol.OpcodeSMSG_SPELLDAMAGESHIELD),
		uint32(protocol.OpcodeSMSG_SPELLDISPELLOG),
		uint32(protocol.OpcodeSMSG_SPELLENERGIZELOG),
		uint32(protocol.OpcodeSMSG_SPELLHEALLOG),
		uint32(protocol.OpcodeSMSG_SPELLINSTAKILLLOG),
		uint32(protocol.OpcodeSMSG_SPELLLOGEXECUTE),
		uint32(protocol.OpcodeSMSG_SPELLLOGMISS),
		uint32(protocol.OpcodeSMSG_SPELLNONMELEEDAMAGELOG),
		uint32(protocol.OpcodeSMSG_SPELLORDAMAGE_IMMUNE),
		uint32(protocol.OpcodeSMSG_SPELLSTEALLOG),
		uint32(protocol.OpcodeSMSG_SPELL_CHANCE_PROC_LOG),
		uint32(protocol.OpcodeSMSG_SPELL_CHANCE_RESIST_PUSHBACK),
		uint32(protocol.OpcodeSMSG_SPELL_COOLDOWN),
		uint32(protocol.OpcodeSMSG_SPELL_DELAYED),
		uint32(protocol.OpcodeSMSG_SPELL_FAILED_OTHER),
		uint32(protocol.OpcodeSMSG_SPELL_FAILURE),
		uint32(protocol.OpcodeSMSG_SPELL_GO),
		uint32(protocol.OpcodeSMSG_SPELL_START),
		uint32(protocol.OpcodeSMSG_SPELL_UPDATE_CHAIN_TARGETS),
		uint32(protocol.OpcodeSMSG_SPIRIT_HEALER_CONFIRM),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_FEATHER_FALL),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_GRAVITY_DISABLE),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_GRAVITY_ENABLE),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_LAND_WALK),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_NORMAL_FALL),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_ROOT),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_SET_FLYING),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_SET_HOVER),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_SET_RUN_MODE),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_SET_WALK_MODE),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_START_SWIM),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_STOP_SWIM),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_UNROOT),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_UNSET_FLYING),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_UNSET_HOVER),
		uint32(protocol.OpcodeSMSG_SPLINE_MOVE_WATER_WALK),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_FLIGHT_BACK_SPEED),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_FLIGHT_SPEED),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_PITCH_RATE),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_RUN_BACK_SPEED),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_RUN_SPEED),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_SWIM_BACK_SPEED),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_SWIM_SPEED),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_TURN_RATE),
		uint32(protocol.OpcodeSMSG_SPLINE_SET_WALK_SPEED),
		uint32(protocol.OpcodeSMSG_STABLE_RESULT),
		uint32(protocol.OpcodeSMSG_STANDSTATE_UPDATE),
		uint32(protocol.OpcodeSMSG_START_MIRROR_TIMER),
		uint32(protocol.OpcodeSMSG_STOP_DANCE),
		uint32(protocol.OpcodeSMSG_STOP_MIRROR_TIMER),
		uint32(protocol.OpcodeSMSG_SUMMON_CANCEL),
		uint32(protocol.OpcodeSMSG_SUMMON_REQUEST),
		uint32(protocol.OpcodeSMSG_SUPERCEDED_SPELL),
		uint32(protocol.OpcodeSMSG_SUSPEND_COMMS),
		uint32(protocol.OpcodeSMSG_TALENTS_INFO),
		uint32(protocol.OpcodeSMSG_TALENTS_INVOLUNTARILY_RESET),
		uint32(protocol.OpcodeSMSG_TAXINODE_STATUS),
		uint32(protocol.OpcodeSMSG_TEST_DROP_RATE_RESULT),
		uint32(protocol.OpcodeSMSG_TEXT_EMOTE),
		uint32(protocol.OpcodeSMSG_THREAT_CLEAR),
		uint32(protocol.OpcodeSMSG_THREAT_REMOVE),
		uint32(protocol.OpcodeSMSG_THREAT_UPDATE),
		uint32(protocol.OpcodeSMSG_TIME_SYNC_REQ),
		uint32(protocol.OpcodeSMSG_TITLE_EARNED),
		uint32(protocol.OpcodeSMSG_TOGGLE_XP_GAIN),
		uint32(protocol.OpcodeSMSG_TOTEM_CREATED),
		uint32(protocol.OpcodeSMSG_TRADE_STATUS),
		uint32(protocol.OpcodeSMSG_TRADE_STATUS_EXTENDED),
		uint32(protocol.OpcodeSMSG_TRAINER_BUY_FAILED),
		uint32(protocol.OpcodeSMSG_TRAINER_BUY_SUCCEEDED),
		uint32(protocol.OpcodeSMSG_TRAINER_LIST),
		uint32(protocol.OpcodeSMSG_TRANSFER_ABORTED),
		uint32(protocol.OpcodeSMSG_TRANSFER_PENDING),
		uint32(protocol.OpcodeSMSG_TRIGGER_CINEMATIC),
		uint32(protocol.OpcodeSMSG_TRIGGER_MOVIE),
		uint32(protocol.OpcodeSMSG_TURN_IN_PETITION_RESULTS),
		uint32(protocol.OpcodeSMSG_TUTORIAL_FLAGS),
		uint32(protocol.OpcodeSMSG_UPDATE_ACCOUNT_DATA),
		uint32(protocol.OpcodeSMSG_UPDATE_ACCOUNT_DATA_COMPLETE),
		uint32(protocol.OpcodeSMSG_UPDATE_COMBO_POINTS),
		uint32(protocol.OpcodeSMSG_UPDATE_INSTANCE_ENCOUNTER_UNIT),
		uint32(protocol.OpcodeSMSG_UPDATE_INSTANCE_OWNERSHIP),
		uint32(protocol.OpcodeSMSG_UPDATE_LAST_INSTANCE),
		uint32(protocol.OpcodeSMSG_UPDATE_LFG_LIST),
		uint32(protocol.OpcodeSMSG_UPDATE_OBJECT),
		uint32(protocol.OpcodeSMSG_UPDATE_WORLD_STATE),
		uint32(protocol.OpcodeSMSG_USERLIST_ADD),
		uint32(protocol.OpcodeSMSG_USERLIST_REMOVE),
		uint32(protocol.OpcodeSMSG_USERLIST_UPDATE),
		uint32(protocol.OpcodeSMSG_VOICESESSION_FULL),
		uint32(protocol.OpcodeSMSG_VOICE_CHAT_STATUS),
		uint32(protocol.OpcodeSMSG_VOICE_PARENTAL_CONTROLS),
		uint32(protocol.OpcodeSMSG_VOICE_SESSION_ADJUST_PRIORITY),
		uint32(protocol.OpcodeSMSG_VOICE_SESSION_ENABLE),
		uint32(protocol.OpcodeSMSG_VOICE_SESSION_LEAVE),
		uint32(protocol.OpcodeSMSG_VOICE_SESSION_ROSTER_UPDATE),
		uint32(protocol.OpcodeSMSG_VOICE_SET_TALKER_MUTED),
		uint32(protocol.OpcodeSMSG_WARDEN_DATA),
		uint32(protocol.OpcodeSMSG_WEATHER),
		uint32(protocol.OpcodeSMSG_WHO),
		uint32(protocol.OpcodeSMSG_WHOIS),
		uint32(protocol.OpcodeSMSG_WORLD_STATE_UI_TIMER_UPDATE),
		uint32(protocol.OpcodeSMSG_ZONE_MAP),
		uint32(protocol.OpcodeSMSG_ZONE_UNDER_ATTACK),
		uint32(protocol.OpcodeUMSG_DELETE_GUILD_CHARTER),
		uint32(protocol.OpcodeUMSG_UPDATE_GROUP_INFO),
		uint32(protocol.OpcodeUMSG_UPDATE_GROUP_MEMBERS),
		uint32(protocol.OpcodeUMSG_UPDATE_GUILD):
		return true
	}
	return false
}

// socketHandledOpcode reports whether opcode is consumed by
// WorldSocket::ReadDataHandler before it can reach the WorldSession packet
// queue (CMSG_PING, CMSG_AUTH_SESSION, CMSG_KEEP_ALIVE — WorldSocket.cpp:
// 304-352; their table entries are STATUS_NEVER/Handle_EarlyProccess). The
// reference never fires Eluna packet hooks for these.
func socketHandledOpcode(opcode uint32) bool {
	switch opcode {
	case opcodeAuthSession, uint32(protocol.OpcodeCMSG_PING), uint32(protocol.OpcodeCMSG_KEEP_ALIVE):
		return true
	}
	return false
}

// preLoginPacket is one STATUS_LOGGEDIN packet read before the player
// was in world, held for replay after login completes. WorldSession::Update
// (WorldSession.cpp:312-326) re-adds such packets to the bottom of the
// recv queue instead of dropping them when _player is nil and the player
// has not recently logged out; Go has no recv queue (Server.Handle reads
// one frame at a time), so the session holds them until the loop-top
// drain replays them through the normal dispatch once the player is loaded
// and in world.
type preLoginPacket struct {
	header  protocol.ClientFrameHeader
	payload []byte
}

// maxPreLoginQueuePackets bounds the requeue buffer. C++ requeues without
// a cap across Updates (bounded only by the 100-packet per-Update drain),
// but an unbounded Go buffer lets a char-screen client grow session memory
// without limit; past the cap further pre-login packets drop like the
// handler guards dropped them before this buffer existed.
const maxPreLoginQueuePackets = 100

// isPreLoginRequeueOpcode reports whether opcode is a STATUS_LOGGEDIN normal
// case (status_arm_census.json, 399 rows). AUTHED, TRANSFER,
// LOGGEDIN_OR_RECENTLY_LOGGOUT and NEVER opcodes are never requeued: C++
// calls the AUTHED handler regardless of _player, logs TRANSFER and
// LOGGEDIN_OR_RECENTLY_LOGGOUT unexpected without requeueing, and never
// sees NEVER opcodes (WorldSocket consumes them first).
func isPreLoginRequeueOpcode(opcode uint32) bool {
	switch opcode {
	case uint32(protocol.OpcodeCMSG_ACCEPT_LEVEL_GRANT), uint32(protocol.OpcodeCMSG_ACCEPT_TRADE), uint32(protocol.OpcodeCMSG_ACTIVATETAXI), uint32(protocol.OpcodeCMSG_ACTIVATETAXIEXPRESS):
		return true
	case uint32(protocol.OpcodeCMSG_ADD_FRIEND), uint32(protocol.OpcodeCMSG_ADD_IGNORE), uint32(protocol.OpcodeCMSG_ALTER_APPEARANCE), uint32(protocol.OpcodeCMSG_AREATRIGGER):
		return true
	case uint32(protocol.OpcodeCMSG_AREA_SPIRIT_HEALER_QUERY), uint32(protocol.OpcodeCMSG_AREA_SPIRIT_HEALER_QUEUE), uint32(protocol.OpcodeCMSG_ARENA_TEAM_ACCEPT), uint32(protocol.OpcodeCMSG_ARENA_TEAM_DECLINE):
		return true
	case uint32(protocol.OpcodeCMSG_ARENA_TEAM_DISBAND), uint32(protocol.OpcodeCMSG_ARENA_TEAM_INVITE), uint32(protocol.OpcodeCMSG_ARENA_TEAM_LEADER), uint32(protocol.OpcodeCMSG_ARENA_TEAM_LEAVE):
		return true
	case uint32(protocol.OpcodeCMSG_ARENA_TEAM_QUERY), uint32(protocol.OpcodeCMSG_ARENA_TEAM_REMOVE), uint32(protocol.OpcodeCMSG_ARENA_TEAM_ROSTER), uint32(protocol.OpcodeCMSG_ATTACK_STOP):
		return true
	case uint32(protocol.OpcodeCMSG_ATTACK_SWING), uint32(protocol.OpcodeCMSG_AUCTION_LIST_BIDDER_ITEMS), uint32(protocol.OpcodeCMSG_AUCTION_LIST_ITEMS), uint32(protocol.OpcodeCMSG_AUCTION_LIST_OWNER_ITEMS):
		return true
	case uint32(protocol.OpcodeCMSG_AUCTION_LIST_PENDING_SALES), uint32(protocol.OpcodeCMSG_AUCTION_PLACE_BID), uint32(protocol.OpcodeCMSG_AUCTION_REMOVE_ITEM), uint32(protocol.OpcodeCMSG_AUCTION_SELL_ITEM):
		return true
	case uint32(protocol.OpcodeCMSG_AUTOBANK_ITEM), uint32(protocol.OpcodeCMSG_AUTOEQUIP_ITEM), uint32(protocol.OpcodeCMSG_AUTOEQUIP_ITEM_SLOT), uint32(protocol.OpcodeCMSG_AUTOSTORE_BAG_ITEM):
		return true
	case uint32(protocol.OpcodeCMSG_AUTOSTORE_BANK_ITEM), uint32(protocol.OpcodeCMSG_AUTOSTORE_LOOT_ITEM), uint32(protocol.OpcodeCMSG_BANKER_ACTIVATE), uint32(protocol.OpcodeCMSG_BATTLEFIELD_LIST):
		return true
	case uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_ENTRY_INVITE_RESPONSE), uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_EXIT_REQUEST), uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_QUEUE_INVITE_RESPONSE), uint32(protocol.OpcodeCMSG_BATTLEFIELD_PORT):
		return true
	case uint32(protocol.OpcodeCMSG_BATTLEFIELD_STATUS), uint32(protocol.OpcodeCMSG_BATTLEMASTER_HELLO), uint32(protocol.OpcodeCMSG_BATTLEMASTER_JOIN), uint32(protocol.OpcodeCMSG_BATTLEMASTER_JOIN_ARENA):
		return true
	case uint32(protocol.OpcodeCMSG_BEGIN_TRADE), uint32(protocol.OpcodeCMSG_BINDER_ACTIVATE), uint32(protocol.OpcodeCMSG_BUG), uint32(protocol.OpcodeCMSG_BUSY_TRADE):
		return true
	case uint32(protocol.OpcodeCMSG_BUYBACK_ITEM), uint32(protocol.OpcodeCMSG_BUY_BANK_SLOT), uint32(protocol.OpcodeCMSG_BUY_ITEM), uint32(protocol.OpcodeCMSG_BUY_ITEM_IN_SLOT):
		return true
	case uint32(protocol.OpcodeCMSG_BUY_STABLE_SLOT), uint32(protocol.OpcodeCMSG_CALENDAR_ADD_EVENT), uint32(protocol.OpcodeCMSG_CALENDAR_ARENA_TEAM), uint32(protocol.OpcodeCMSG_CALENDAR_COMPLAIN):
		return true
	case uint32(protocol.OpcodeCMSG_CALENDAR_COPY_EVENT), uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_INVITE), uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_MODERATOR_STATUS), uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_REMOVE_INVITE):
		return true
	case uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_RSVP), uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_SIGNUP), uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_STATUS), uint32(protocol.OpcodeCMSG_CALENDAR_GET_CALENDAR):
		return true
	case uint32(protocol.OpcodeCMSG_CALENDAR_GET_EVENT), uint32(protocol.OpcodeCMSG_CALENDAR_GET_NUM_PENDING), uint32(protocol.OpcodeCMSG_CALENDAR_GUILD_FILTER), uint32(protocol.OpcodeCMSG_CALENDAR_REMOVE_EVENT):
		return true
	case uint32(protocol.OpcodeCMSG_CALENDAR_UPDATE_EVENT), uint32(protocol.OpcodeCMSG_CANCEL_AURA), uint32(protocol.OpcodeCMSG_CANCEL_AUTO_REPEAT_SPELL), uint32(protocol.OpcodeCMSG_CANCEL_CAST):
		return true
	case uint32(protocol.OpcodeCMSG_CANCEL_CHANNELLING), uint32(protocol.OpcodeCMSG_CANCEL_GROWTH_AURA), uint32(protocol.OpcodeCMSG_CANCEL_MOUNT_AURA), uint32(protocol.OpcodeCMSG_CANCEL_TEMP_ENCHANTMENT):
		return true
	case uint32(protocol.OpcodeCMSG_CAST_SPELL), uint32(protocol.OpcodeCMSG_CHANGE_SEATS_ON_CONTROLLED_VEHICLE), uint32(protocol.OpcodeCMSG_CHANNEL_ANNOUNCEMENTS), uint32(protocol.OpcodeCMSG_CHANNEL_BAN):
		return true
	case uint32(protocol.OpcodeCMSG_CHANNEL_DISPLAY_LIST), uint32(protocol.OpcodeCMSG_CHANNEL_INVITE), uint32(protocol.OpcodeCMSG_CHANNEL_KICK), uint32(protocol.OpcodeCMSG_CHANNEL_LIST):
		return true
	case uint32(protocol.OpcodeCMSG_CHANNEL_MODERATE), uint32(protocol.OpcodeCMSG_CHANNEL_MODERATOR), uint32(protocol.OpcodeCMSG_CHANNEL_MUTE), uint32(protocol.OpcodeCMSG_CHANNEL_OWNER):
		return true
	case uint32(protocol.OpcodeCMSG_CHANNEL_PASSWORD), uint32(protocol.OpcodeCMSG_CHANNEL_SET_OWNER), uint32(protocol.OpcodeCMSG_CHANNEL_UNBAN), uint32(protocol.OpcodeCMSG_CHANNEL_UNMODERATOR):
		return true
	case uint32(protocol.OpcodeCMSG_CHANNEL_UNMUTE), uint32(protocol.OpcodeCMSG_CHANNEL_VOICE_ON), uint32(protocol.OpcodeCMSG_CHAT_IGNORED), uint32(protocol.OpcodeCMSG_CLEAR_TRADE_ITEM):
		return true
	case uint32(protocol.OpcodeCMSG_COMPLAIN), uint32(protocol.OpcodeCMSG_COMPLETE_CINEMATIC), uint32(protocol.OpcodeCMSG_COMPLETE_MOVIE), uint32(protocol.OpcodeCMSG_CONTACT_LIST):
		return true
	case uint32(protocol.OpcodeCMSG_CONTROLLER_EJECT_PASSENGER), uint32(protocol.OpcodeCMSG_CORPSE_MAP_POSITION_QUERY), uint32(protocol.OpcodeCMSG_CREATURE_QUERY), uint32(protocol.OpcodeCMSG_DECLINE_CHANNEL_INVITE):
		return true
	case uint32(protocol.OpcodeCMSG_DELETEEQUIPMENT_SET), uint32(protocol.OpcodeCMSG_DEL_FRIEND), uint32(protocol.OpcodeCMSG_DEL_IGNORE), uint32(protocol.OpcodeCMSG_DESTROYITEM):
		return true
	case uint32(protocol.OpcodeCMSG_DISMISS_CONTROLLED_VEHICLE), uint32(protocol.OpcodeCMSG_DISMISS_CRITTER), uint32(protocol.OpcodeCMSG_DUEL_ACCEPTED), uint32(protocol.OpcodeCMSG_DUEL_CANCELLED):
		return true
	case uint32(protocol.OpcodeCMSG_EMOTE), uint32(protocol.OpcodeCMSG_ENABLETAXI), uint32(protocol.OpcodeCMSG_EQUIPMENT_SET_SAVE), uint32(protocol.OpcodeCMSG_EQUIPMENT_SET_USE):
		return true
	case uint32(protocol.OpcodeCMSG_FAR_SIGHT), uint32(protocol.OpcodeCMSG_FORCE_MOVE_ROOT_ACK), uint32(protocol.OpcodeCMSG_FORCE_MOVE_UNROOT_ACK), uint32(protocol.OpcodeCMSG_FORCE_TURN_RATE_CHANGE_ACK):
		return true
	case uint32(protocol.OpcodeCMSG_GAMEOBJECT_QUERY), uint32(protocol.OpcodeCMSG_GAMEOBJ_REPORT_USE), uint32(protocol.OpcodeCMSG_GAMEOBJ_USE), uint32(protocol.OpcodeCMSG_GET_CHANNEL_MEMBER_COUNT):
		return true
	case uint32(protocol.OpcodeCMSG_GET_MAIL_LIST), uint32(protocol.OpcodeCMSG_GET_MIRRORIMAGE_DATA), uint32(protocol.OpcodeCMSG_GMRESPONSE_RESOLVE), uint32(protocol.OpcodeCMSG_GMSURVEY_SUBMIT):
		return true
	case uint32(protocol.OpcodeCMSG_GMTICKET_CREATE), uint32(protocol.OpcodeCMSG_GMTICKET_DELETETICKET), uint32(protocol.OpcodeCMSG_GMTICKET_GETTICKET), uint32(protocol.OpcodeCMSG_GMTICKET_SYSTEMSTATUS):
		return true
	case uint32(protocol.OpcodeCMSG_GMTICKET_UPDATETEXT), uint32(protocol.OpcodeCMSG_GM_REPORT_LAG), uint32(protocol.OpcodeCMSG_GOSSIP_HELLO), uint32(protocol.OpcodeCMSG_GOSSIP_SELECT_OPTION):
		return true
	case uint32(protocol.OpcodeCMSG_GRANT_LEVEL), uint32(protocol.OpcodeCMSG_GROUP_ACCEPT), uint32(protocol.OpcodeCMSG_GROUP_ASSISTANT_LEADER), uint32(protocol.OpcodeCMSG_GROUP_CANCEL):
		return true
	case uint32(protocol.OpcodeCMSG_GROUP_CHANGE_SUB_GROUP), uint32(protocol.OpcodeCMSG_GROUP_DECLINE), uint32(protocol.OpcodeCMSG_GROUP_DISBAND), uint32(protocol.OpcodeCMSG_GROUP_INVITE):
		return true
	case uint32(protocol.OpcodeCMSG_GROUP_RAID_CONVERT), uint32(protocol.OpcodeCMSG_GROUP_SET_LEADER), uint32(protocol.OpcodeCMSG_GROUP_UNINVITE), uint32(protocol.OpcodeCMSG_GROUP_UNINVITE_GUID):
		return true
	case uint32(protocol.OpcodeCMSG_GUILD_ACCEPT), uint32(protocol.OpcodeCMSG_GUILD_ADD_RANK), uint32(protocol.OpcodeCMSG_GUILD_BANKER_ACTIVATE), uint32(protocol.OpcodeCMSG_GUILD_BANK_BUY_TAB):
		return true
	case uint32(protocol.OpcodeCMSG_GUILD_BANK_DEPOSIT_MONEY), uint32(protocol.OpcodeCMSG_GUILD_BANK_QUERY_TAB), uint32(protocol.OpcodeCMSG_GUILD_BANK_SWAP_ITEMS), uint32(protocol.OpcodeCMSG_GUILD_BANK_UPDATE_TAB):
		return true
	case uint32(protocol.OpcodeCMSG_GUILD_BANK_WITHDRAW_MONEY), uint32(protocol.OpcodeCMSG_GUILD_CREATE), uint32(protocol.OpcodeCMSG_GUILD_DECLINE), uint32(protocol.OpcodeCMSG_GUILD_DEL_RANK):
		return true
	case uint32(protocol.OpcodeCMSG_GUILD_DEMOTE), uint32(protocol.OpcodeCMSG_GUILD_DISBAND), uint32(protocol.OpcodeCMSG_GUILD_INFO), uint32(protocol.OpcodeCMSG_GUILD_INFO_TEXT):
		return true
	case uint32(protocol.OpcodeCMSG_GUILD_INVITE), uint32(protocol.OpcodeCMSG_GUILD_LEADER), uint32(protocol.OpcodeCMSG_GUILD_LEAVE), uint32(protocol.OpcodeCMSG_GUILD_MOTD):
		return true
	case uint32(protocol.OpcodeCMSG_GUILD_PROMOTE), uint32(protocol.OpcodeCMSG_GUILD_RANK), uint32(protocol.OpcodeCMSG_GUILD_REMOVE), uint32(protocol.OpcodeCMSG_GUILD_ROSTER):
		return true
	case uint32(protocol.OpcodeCMSG_GUILD_SET_OFFICER_NOTE), uint32(protocol.OpcodeCMSG_GUILD_SET_PUBLIC_NOTE), uint32(protocol.OpcodeCMSG_HEARTH_AND_RESURRECT), uint32(protocol.OpcodeCMSG_IGNORE_TRADE):
		return true
	case uint32(protocol.OpcodeCMSG_INITIATE_TRADE), uint32(protocol.OpcodeCMSG_INSPECT), uint32(protocol.OpcodeCMSG_INSTANCE_LOCK_RESPONSE), uint32(protocol.OpcodeCMSG_ITEM_NAME_QUERY):
		return true
	case uint32(protocol.OpcodeCMSG_ITEM_QUERY_SINGLE), uint32(protocol.OpcodeCMSG_ITEM_REFUND), uint32(protocol.OpcodeCMSG_ITEM_REFUND_INFO), uint32(protocol.OpcodeCMSG_ITEM_TEXT_QUERY):
		return true
	case uint32(protocol.OpcodeCMSG_JOIN_CHANNEL), uint32(protocol.OpcodeCMSG_LEARN_PREVIEW_TALENTS), uint32(protocol.OpcodeCMSG_LEARN_PREVIEW_TALENTS_PET), uint32(protocol.OpcodeCMSG_LEARN_TALENT):
		return true
	case uint32(protocol.OpcodeCMSG_LEAVE_BATTLEFIELD), uint32(protocol.OpcodeCMSG_LEAVE_CHANNEL), uint32(protocol.OpcodeCMSG_LFD_PARTY_LOCK_INFO_REQUEST), uint32(protocol.OpcodeCMSG_LFD_PLAYER_LOCK_INFO_REQUEST):
		return true
	case uint32(protocol.OpcodeCMSG_LFG_GET_STATUS), uint32(protocol.OpcodeCMSG_LFG_JOIN), uint32(protocol.OpcodeCMSG_LFG_LEAVE), uint32(protocol.OpcodeCMSG_LFG_PROPOSAL_RESULT):
		return true
	case uint32(protocol.OpcodeCMSG_LFG_SET_BOOT_VOTE), uint32(protocol.OpcodeCMSG_LFG_SET_ROLES), uint32(protocol.OpcodeCMSG_LFG_TELEPORT), uint32(protocol.OpcodeCMSG_LIST_INVENTORY):
		return true
	case uint32(protocol.OpcodeCMSG_LOGOUT_REQUEST), uint32(protocol.OpcodeCMSG_LOOT), uint32(protocol.OpcodeCMSG_LOOT_MASTER_GIVE), uint32(protocol.OpcodeCMSG_LOOT_METHOD):
		return true
	case uint32(protocol.OpcodeCMSG_LOOT_MONEY), uint32(protocol.OpcodeCMSG_LOOT_RELEASE), uint32(protocol.OpcodeCMSG_LOOT_ROLL), uint32(protocol.OpcodeCMSG_MAIL_CREATE_TEXT_ITEM):
		return true
	case uint32(protocol.OpcodeCMSG_MAIL_DELETE), uint32(protocol.OpcodeCMSG_MAIL_MARK_AS_READ), uint32(protocol.OpcodeCMSG_MAIL_RETURN_TO_SENDER), uint32(protocol.OpcodeCMSG_MAIL_TAKE_ITEM):
		return true
	case uint32(protocol.OpcodeCMSG_MAIL_TAKE_MONEY), uint32(protocol.OpcodeCMSG_MESSAGECHAT), uint32(protocol.OpcodeCMSG_MOUNTSPECIAL_ANIM), uint32(protocol.OpcodeCMSG_MOVE_CHNG_TRANSPORT):
		return true
	case uint32(protocol.OpcodeCMSG_MOVE_FALL_RESET), uint32(protocol.OpcodeCMSG_MOVE_FEATHER_FALL_ACK), uint32(protocol.OpcodeCMSG_MOVE_HOVER_ACK), uint32(protocol.OpcodeCMSG_MOVE_KNOCK_BACK_ACK):
		return true
	case uint32(protocol.OpcodeCMSG_MOVE_NOT_ACTIVE_MOVER), uint32(protocol.OpcodeCMSG_MOVE_SET_CAN_FLY_ACK), uint32(protocol.OpcodeCMSG_MOVE_SET_FLY), uint32(protocol.OpcodeCMSG_MOVE_SPLINE_DONE):
		return true
	case uint32(protocol.OpcodeCMSG_MOVE_TIME_SKIPPED), uint32(protocol.OpcodeCMSG_MOVE_WATER_WALK_ACK), uint32(protocol.OpcodeCMSG_NAME_QUERY), uint32(protocol.OpcodeCMSG_NEXT_CINEMATIC_CAMERA):
		return true
	case uint32(protocol.OpcodeCMSG_NPC_TEXT_QUERY), uint32(protocol.OpcodeCMSG_OFFER_PETITION), uint32(protocol.OpcodeCMSG_OPENING_CINEMATIC), uint32(protocol.OpcodeCMSG_OPEN_ITEM):
		return true
	case uint32(protocol.OpcodeCMSG_PAGE_TEXT_QUERY), uint32(protocol.OpcodeCMSG_PETITION_BUY), uint32(protocol.OpcodeCMSG_PETITION_QUERY), uint32(protocol.OpcodeCMSG_PETITION_SHOWLIST):
		return true
	case uint32(protocol.OpcodeCMSG_PETITION_SHOW_SIGNATURES), uint32(protocol.OpcodeCMSG_PETITION_SIGN), uint32(protocol.OpcodeCMSG_PET_ABANDON), uint32(protocol.OpcodeCMSG_PET_ACTION):
		return true
	case uint32(protocol.OpcodeCMSG_PET_CANCEL_AURA), uint32(protocol.OpcodeCMSG_PET_CAST_SPELL), uint32(protocol.OpcodeCMSG_PET_LEARN_TALENT), uint32(protocol.OpcodeCMSG_PET_NAME_QUERY):
		return true
	case uint32(protocol.OpcodeCMSG_PET_RENAME), uint32(protocol.OpcodeCMSG_PET_SET_ACTION), uint32(protocol.OpcodeCMSG_PET_SPELL_AUTOCAST), uint32(protocol.OpcodeCMSG_PET_STOP_ATTACK):
		return true
	case uint32(protocol.OpcodeCMSG_PLAYED_TIME), uint32(protocol.OpcodeCMSG_PLAYER_LOGOUT), uint32(protocol.OpcodeCMSG_PLAYER_VEHICLE_ENTER), uint32(protocol.OpcodeCMSG_PUSHQUESTTOPARTY):
		return true
	case uint32(protocol.OpcodeCMSG_QUERY_INSPECT_ACHIEVEMENTS), uint32(protocol.OpcodeCMSG_QUERY_QUESTS_COMPLETED), uint32(protocol.OpcodeCMSG_QUERY_TIME), uint32(protocol.OpcodeCMSG_QUESTGIVER_ACCEPT_QUEST):
		return true
	case uint32(protocol.OpcodeCMSG_QUESTGIVER_CANCEL), uint32(protocol.OpcodeCMSG_QUESTGIVER_CHOOSE_REWARD), uint32(protocol.OpcodeCMSG_QUESTGIVER_COMPLETE_QUEST), uint32(protocol.OpcodeCMSG_QUESTGIVER_HELLO):
		return true
	case uint32(protocol.OpcodeCMSG_QUESTGIVER_QUERY_QUEST), uint32(protocol.OpcodeCMSG_QUESTGIVER_QUEST_AUTOLAUNCH), uint32(protocol.OpcodeCMSG_QUESTGIVER_REQUEST_REWARD), uint32(protocol.OpcodeCMSG_QUESTGIVER_STATUS_MULTIPLE_QUERY):
		return true
	case uint32(protocol.OpcodeCMSG_QUESTGIVER_STATUS_QUERY), uint32(protocol.OpcodeCMSG_QUESTLOG_REMOVE_QUEST), uint32(protocol.OpcodeCMSG_QUESTLOG_SWAP_QUEST), uint32(protocol.OpcodeCMSG_QUEST_CONFIRM_ACCEPT):
		return true
	case uint32(protocol.OpcodeCMSG_QUEST_POI_QUERY), uint32(protocol.OpcodeCMSG_QUEST_QUERY), uint32(protocol.OpcodeCMSG_READ_ITEM), uint32(protocol.OpcodeCMSG_RECLAIM_CORPSE):
		return true
	case uint32(protocol.OpcodeCMSG_REMOVE_GLYPH), uint32(protocol.OpcodeCMSG_REPAIR_ITEM), uint32(protocol.OpcodeCMSG_REPOP_REQUEST), uint32(protocol.OpcodeCMSG_REPORT_PVP_AFK):
		return true
	case uint32(protocol.OpcodeCMSG_REQUEST_PARTY_MEMBER_STATS), uint32(protocol.OpcodeCMSG_REQUEST_PET_INFO), uint32(protocol.OpcodeCMSG_REQUEST_RAID_INFO), uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_EXIT):
		return true
	case uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_NEXT_SEAT), uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_PREV_SEAT), uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_SWITCH_SEAT), uint32(protocol.OpcodeCMSG_RESET_INSTANCES):
		return true
	case uint32(protocol.OpcodeCMSG_RESURRECT_RESPONSE), uint32(protocol.OpcodeCMSG_SEARCH_LFG_JOIN), uint32(protocol.OpcodeCMSG_SEARCH_LFG_LEAVE), uint32(protocol.OpcodeCMSG_SELF_RES):
		return true
	case uint32(protocol.OpcodeCMSG_SELL_ITEM), uint32(protocol.OpcodeCMSG_SEND_MAIL), uint32(protocol.OpcodeCMSG_SET_ACTION_BUTTON), uint32(protocol.OpcodeCMSG_SET_ACTIVE_MOVER):
		return true
	case uint32(protocol.OpcodeCMSG_SET_AMMO), uint32(protocol.OpcodeCMSG_SET_CHANNEL_WATCH), uint32(protocol.OpcodeCMSG_SET_CONTACT_NOTES), uint32(protocol.OpcodeCMSG_SET_FACTION_ATWAR):
		return true
	case uint32(protocol.OpcodeCMSG_SET_FACTION_CHEAT), uint32(protocol.OpcodeCMSG_SET_FACTION_INACTIVE), uint32(protocol.OpcodeCMSG_SET_GUILD_BANK_TEXT), uint32(protocol.OpcodeCMSG_SET_LFG_COMMENT):
		return true
	case uint32(protocol.OpcodeCMSG_SET_SAVED_INSTANCE_EXTEND), uint32(protocol.OpcodeCMSG_SET_SELECTION), uint32(protocol.OpcodeCMSG_SET_SHEATHED), uint32(protocol.OpcodeCMSG_SET_TAXI_BENCHMARK_MODE):
		return true
	case uint32(protocol.OpcodeCMSG_SET_TITLE), uint32(protocol.OpcodeCMSG_SET_TRADE_GOLD), uint32(protocol.OpcodeCMSG_SET_TRADE_ITEM), uint32(protocol.OpcodeCMSG_SET_WATCHED_FACTION):
		return true
	case uint32(protocol.OpcodeCMSG_SHOWING_CLOAK), uint32(protocol.OpcodeCMSG_SHOWING_HELM), uint32(protocol.OpcodeCMSG_SOCKET_GEMS), uint32(protocol.OpcodeCMSG_SPELLCLICK):
		return true
	case uint32(protocol.OpcodeCMSG_SPIRIT_HEALER_ACTIVATE), uint32(protocol.OpcodeCMSG_SPLIT_ITEM), uint32(protocol.OpcodeCMSG_STABLE_PET), uint32(protocol.OpcodeCMSG_STABLE_REVIVE_PET):
		return true
	case uint32(protocol.OpcodeCMSG_STABLE_SWAP_PET), uint32(protocol.OpcodeCMSG_STANDSTATECHANGE), uint32(protocol.OpcodeCMSG_SUMMON_RESPONSE), uint32(protocol.OpcodeCMSG_SWAP_INV_ITEM):
		return true
	case uint32(protocol.OpcodeCMSG_SWAP_ITEM), uint32(protocol.OpcodeCMSG_TAXINODE_STATUS_QUERY), uint32(protocol.OpcodeCMSG_TAXIQUERYAVAILABLENODES), uint32(protocol.OpcodeCMSG_TELEPORT_TO_UNIT):
		return true
	case uint32(protocol.OpcodeCMSG_TEXT_EMOTE), uint32(protocol.OpcodeCMSG_TIME_SYNC_RESP), uint32(protocol.OpcodeCMSG_TOGGLE_PVP), uint32(protocol.OpcodeCMSG_TOTEM_DESTROYED):
		return true
	case uint32(protocol.OpcodeCMSG_TRAINER_BUY_SPELL), uint32(protocol.OpcodeCMSG_TRAINER_LIST), uint32(protocol.OpcodeCMSG_TURN_IN_PETITION), uint32(protocol.OpcodeCMSG_TUTORIAL_CLEAR):
		return true
	case uint32(protocol.OpcodeCMSG_TUTORIAL_FLAG), uint32(protocol.OpcodeCMSG_TUTORIAL_RESET), uint32(protocol.OpcodeCMSG_UNACCEPT_TRADE), uint32(protocol.OpcodeCMSG_UNLEARN_SKILL):
		return true
	case uint32(protocol.OpcodeCMSG_UNSTABLE_PET), uint32(protocol.OpcodeCMSG_UNUSED5), uint32(protocol.OpcodeCMSG_UPDATE_MISSILE_TRAJECTORY), uint32(protocol.OpcodeCMSG_UPDATE_PROJECTILE_POSITION):
		return true
	case uint32(protocol.OpcodeCMSG_USE_ITEM), uint32(protocol.OpcodeCMSG_WHO), uint32(protocol.OpcodeCMSG_WHOIS), uint32(protocol.OpcodeCMSG_WORLD_STATE_UI_TIMER_UPDATE):
		return true
	case uint32(protocol.OpcodeCMSG_WORLD_TELEPORT), uint32(protocol.OpcodeCMSG_WRAP_ITEM), uint32(protocol.OpcodeCMSG_ZONEUPDATE), uint32(protocol.OpcodeMSG_AUCTION_HELLO):
		return true
	case uint32(protocol.OpcodeMSG_BATTLEGROUND_PLAYER_POSITIONS), uint32(protocol.OpcodeMSG_CORPSE_QUERY), uint32(protocol.OpcodeMSG_GUILD_BANK_LOG_QUERY), uint32(protocol.OpcodeMSG_GUILD_BANK_MONEY_WITHDRAWN):
		return true
	case uint32(protocol.OpcodeMSG_GUILD_EVENT_LOG_QUERY), uint32(protocol.OpcodeMSG_GUILD_PERMISSIONS), uint32(protocol.OpcodeMSG_INSPECT_ARENA_TEAMS), uint32(protocol.OpcodeMSG_INSPECT_HONOR_STATS):
		return true
	case uint32(protocol.OpcodeMSG_LIST_STABLED_PETS), uint32(protocol.OpcodeMSG_MINIMAP_PING), uint32(protocol.OpcodeMSG_MOVE_FALL_LAND), uint32(protocol.OpcodeMSG_MOVE_HEARTBEAT):
		return true
	case uint32(protocol.OpcodeMSG_MOVE_JUMP), uint32(protocol.OpcodeMSG_MOVE_SET_FACING), uint32(protocol.OpcodeMSG_MOVE_SET_PITCH), uint32(protocol.OpcodeMSG_MOVE_SET_RUN_MODE):
		return true
	case uint32(protocol.OpcodeMSG_MOVE_SET_WALK_MODE), uint32(protocol.OpcodeMSG_MOVE_START_ASCEND), uint32(protocol.OpcodeMSG_MOVE_START_BACKWARD), uint32(protocol.OpcodeMSG_MOVE_START_DESCEND):
		return true
	case uint32(protocol.OpcodeMSG_MOVE_START_FORWARD), uint32(protocol.OpcodeMSG_MOVE_START_PITCH_DOWN), uint32(protocol.OpcodeMSG_MOVE_START_PITCH_UP), uint32(protocol.OpcodeMSG_MOVE_START_STRAFE_LEFT):
		return true
	case uint32(protocol.OpcodeMSG_MOVE_START_STRAFE_RIGHT), uint32(protocol.OpcodeMSG_MOVE_START_SWIM), uint32(protocol.OpcodeMSG_MOVE_START_TURN_LEFT), uint32(protocol.OpcodeMSG_MOVE_START_TURN_RIGHT):
		return true
	case uint32(protocol.OpcodeMSG_MOVE_STOP), uint32(protocol.OpcodeMSG_MOVE_STOP_ASCEND), uint32(protocol.OpcodeMSG_MOVE_STOP_PITCH), uint32(protocol.OpcodeMSG_MOVE_STOP_STRAFE):
		return true
	case uint32(protocol.OpcodeMSG_MOVE_STOP_SWIM), uint32(protocol.OpcodeMSG_MOVE_STOP_TURN), uint32(protocol.OpcodeMSG_MOVE_TELEPORT_ACK), uint32(protocol.OpcodeMSG_PARTY_ASSIGNMENT):
		return true
	case uint32(protocol.OpcodeMSG_PETITION_DECLINE), uint32(protocol.OpcodeMSG_PETITION_RENAME), uint32(protocol.OpcodeMSG_PVP_LOG_DATA), uint32(protocol.OpcodeMSG_QUERY_GUILD_BANK_TEXT):
		return true
	case uint32(protocol.OpcodeMSG_QUERY_NEXT_MAIL_TIME), uint32(protocol.OpcodeMSG_QUEST_PUSH_RESULT), uint32(protocol.OpcodeMSG_RAID_READY_CHECK), uint32(protocol.OpcodeMSG_RAID_READY_CHECK_FINISHED):
		return true
	case uint32(protocol.OpcodeMSG_RAID_TARGET_UPDATE), uint32(protocol.OpcodeMSG_RANDOM_ROLL), uint32(protocol.OpcodeMSG_SAVE_GUILD_EMBLEM), uint32(protocol.OpcodeMSG_SET_DUNGEON_DIFFICULTY):
		return true
	case uint32(protocol.OpcodeMSG_SET_RAID_DIFFICULTY), uint32(protocol.OpcodeMSG_TABARDVENDOR_ACTIVATE), uint32(protocol.OpcodeMSG_TALENT_WIPE_CONFIRM):
		return true
	}
	return false
}

func (s *Server) Handle(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	closed := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-closed:
		}
	}()
	defer close(closed)
	state := &session{server: s, conn: conn, legitimate: make(map[uint64]struct{}), characterNames: make(map[uint64]enumCharacter), auras: make(map[uint32]struct{}), auraSlots: make(map[uint32]uint8), channels: make(map[string]struct{}), timeSyncPending: make(map[uint32]uint32), scale: 1, breathTimer: -1, fatigueTimer: -1, fireTimer: -1, schoolLockouts: make(map[uint32]int64), instanceValid: true}
	state.resetTimeoutTime(false)
	// WorldSocket::Start/CheckIpCallback (WorldSocket.cpp:49): the connect
	// handshake rejects a banned source IP with the 1-byte AUTH_REJECT form
	// before the auth challenge is ever sent (LOGIN_SEL_IP_INFO).
	if ipBanned(ctx, s.AuthStore, remoteAddress(conn)) {
		state.debug("world connection rejected", "remote", remoteAddress(conn), "reason", "ip banned")
		_ = state.write(opcodeAuthResponse, []byte{authReject}, false)
		return
	}
	s.addSession(state)
	defer s.removeSession(state)
	defer state.logout()
	if _, err := rand.Read(state.authSeed[:]); err != nil {
		return
	}
	var extra [32]byte
	if _, err := rand.Read(extra[:]); err != nil {
		return
	}
	challenge := protocol.NewBuffer(40)
	challenge.WriteU32(1)
	challenge.Write(state.authSeed[:])
	challenge.Write(extra[:])
	if err := state.write(opcodeAuthChallenge, challenge.Bytes(), false); err != nil {
		return
	}
	for {
		var header protocol.ClientFrameHeader
		var payload []byte
		replayed := false
		// Pre-login requeue drain: a buffered packet replays through the
		// normal dispatch below once the player is loaded and in world
		// (playerLoaded set by handlePlayerLogin, worldReady by
		// commitWorldportAdmission at the end of login — the Go analogue of
		// C++ _player != nil && IsInWorld()). One packet per iteration, in
		// arrival order, before any new socket read, so replayed effects land
		// before post-login packets like C++ queue order. While the player
		// is not in world the queue waits and socket reads continue.
		if len(state.preLoginQueue) > 0 && state.playerLoaded && state.worldReady.Load() {
			next := state.preLoginQueue[0]
			state.preLoginQueue = state.preLoginQueue[1:]
			if len(state.preLoginQueue) == 0 {
				state.preLoginQueue = nil
			}
			header, payload = next.header, next.payload
			replayed = true
		} else {
			if state.logoutAt.IsZero() {
				_ = conn.SetReadDeadline(time.Time{})
			} else {
				_ = conn.SetReadDeadline(state.logoutAt)
			}
			readHeader, readPayload, err := protocol.ReadClientFrame(conn, state.decrypt)
			if err != nil {
				state.debug("world connection closed", "account", state.accountName, "error", err)
				if !state.logoutAt.IsZero() && isReadTimeout(err) {
					if logoutErr := state.completeLogout(ctx); logoutErr != nil {
						state.debug("player logout failed", "account", state.accountName, "error", logoutErr)
					}
					continue
				}
				return
			}
			header, payload = readHeader, readPayload
		}
		if !replayed {
			state.debug("world packet received", "account", state.accountName, "opcode", opcodeName(header.Opcode), "size", len(payload))
			if state.server != nil && state.server.TraceRecorder != nil {
				state.server.TraceRecorder.Record(protocoltrace.ClientToServer, header.Opcode, payload, opcodeName(header.Opcode))
			}
		}
		// Pre-login requeue intercept (WorldSession.cpp:312-326): a
		// STATUS_LOGGEDIN packet arriving while the player is not yet in
		// world is held, not dropped and not dispatched — the handler
		// guards used to drop it, losing the effect C++ defers. Buffered
		// before hooks and dispatch so packet-receive hooks fire at replay
		// time, when C++ fires OnPacketReceive on the actual call. The
		// idle-timer refresh mirrors the socket read C++ performs regardless
		// of queueing (buffered opcodes are never the ping/keep-alive/auth
		// trio the normal path exempts). Post-logout lag packets are not
		// buffered: recentlyLoggedOut drops them like C++.
		if !replayed && state.authed && !state.playerLoaded && !state.recentlyLoggedOut && isPreLoginRequeueOpcode(header.Opcode) {
			if len(state.preLoginQueue) < maxPreLoginQueuePackets {
				queued := make([]byte, len(payload))
				copy(queued, payload)
				state.preLoginQueue = append(state.preLoginQueue, preLoginPacket{header: header, payload: queued})
			} else {
				state.debug("pre-login packet queue full, dropping", "account", state.accountName, "opcode", opcodeName(header.Opcode))
			}
			state.resetTimeoutTime(false)
			continue
		}
		// Transfer-window drop (WorldSession.cpp:312-336): a STATUS_LOGGEDIN
		// packet arriving while the player exists but is not in world is
		// dropped, not requeued and not dispatched — the requeue arm only
		// covers !_player, and the call arm requires IsInWorld(). In Go the
		// window is playerLoaded && !worldReady: teleportTo clears
		// worldReady on a far teleport (commands.go) and
		// commitWorldportAdmission restores it at the worldport ack, so
		// this is the dispatch-level form of the arm, not a per-handler
		// gate — the 399 LOGGEDIN cases share it via
		// isPreLoginRequeueOpcode, which the census verified equals the
		// STATUS_LOGGEDIN set. AUTHED, TRANSFER and
		// LOGGEDIN_OR_RECENTLY_LOGGOUT packets are untouched: their C++
		// arms call without an in-world check, and the worldport ack that
		// ends the window is STATUS_TRANSFER, so it passes through.
		// Dropped before hooks like C++, which fires OnPacketReceive only
		// on the call path; the idle-timer refresh mirrors the socket read.
		if !replayed && state.authed && state.playerLoaded && !state.worldReady.Load() && isPreLoginRequeueOpcode(header.Opcode) {
			state.debug("transfer-window packet dropped", "account", state.accountName, "opcode", opcodeName(header.Opcode))
			state.resetTimeoutTime(false)
			continue
		}
		if !state.logoutAt.IsZero() && !time.Now().Before(state.logoutAt) {
			// WorldSession::Update (WorldSession.cpp:302-472) drains the
			// recv queue before the ShouldLogOut check, so a LogoutCancel
			// read in the same tick as the countdown expiry still
			// cancels: dispatch it here instead of logging out, or a
			// cancel read just past logoutAt would be discarded and
			// the expiry logout would fire instead. Gated on the expiry
			// condition so ordinary cancels keep the normal dispatch
			// path (idle-timer refresh) below; the dispatch arm
			// returns on a failed ack write, so this leg mirrors it.
			// Hooks fire here, not below: the C++ drain fires
			// OnPacketReceive for every guarded packet it processes
			// BEFORE the ShouldLogOut check at the end of the same
			// Update (WorldSession.cpp:328-387, 472), so a packet read
			// past logoutAt was already dequeued for that drain and
			// its hooks are owed before the expiry logout runs. The
			// read-timeout leg reads no packet, so it owes none. A
			// hook-blocked cancel skips the handler like the C++
			// `if (!OnPacketReceive) break` arm, and the logout then
			// still runs; a blocked non-cancel packet likewise still
			// logs out. Gates mirror the normal path below.
			hookBlocked := false
			if state.authed && state.server.Features != nil && state.server.Features.Scripts != nil &&
				!socketHandledOpcode(header.Opcode) && !isNullClientOpcode(header.Opcode) {
				blocked, hooked, hookErr := firePacketReceiveHooks(state.server.Features.Scripts, ctx, header.Opcode, payload, state.luaPlayer())
				if hookErr != nil {
					state.debug("lua packet hook failed", "account", state.accountName, "opcode", header.Opcode, "error", hookErr)
				}
				hookBlocked = blocked
				// PacketHooks.cpp:93-115 replaces the packet by content
				// (packet = *data) before the handler runs, and the
				// normal dispatch below substitutes hooked.Data the
				// same way; the expiry legs previously passed the
				// original payload, so a hook replacement (e.g. a
				// rewritten cast or movement packet) was silently
				// discarded here while it landed on the normal path.
				if hooked != nil {
					payload = hooked.Data
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LOGOUT_CANCEL) && state.authed && !hookBlocked {
				if !state.handleLogoutCancel() {
					return
				}
				continue
			}
			// CMSG_LOGOUT_REQUEST is STATUS_LOGGEDIN (Opcodes.cpp:206), so
			// the C++ drain calls its handler before the ShouldLogOut
			// check, and ShouldLogOut reads the Update-start timestamp:
			// a re-arm in that drain always wins over the pending expiry.
			// Dispatch it here like the cancel leg instead of logging out:
			// an instant reply already ran completeLogout, a reason reply
			// cleared logoutAt, and a delayed reply re-armed it to now+20,
			// so in every arm the expiry logout below must not also run.
			// A hook-blocked request skips the handler like the C++ break
			// arm, and the logout then still runs.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LOGOUT_REQUEST) && state.authed && !hookBlocked {
				if !state.handleLogoutRequest(ctx) {
					return
				}
				continue
			}
			// CMSG_CAST_SPELL is STATUS_LOGGEDIN (Opcodes.cpp:433), so the
			// C++ drain calls its handler before the ShouldLogOut check
			// (WorldSession.cpp:302-472), and LogoutPlayer then interrupts
			// whatever the handler started (CleanupsBeforeDelete ->
			// InterruptNonMeleeSpells, Unit.cpp:9826-9829). Dispatch it
			// here like the cancel/request legs instead of dropping it:
			// an instant cast lands synchronously in the handler, a
			// cast-time cast sends SMSG_SPELL_START and is then cancelled
			// by the completeLogout below (stopSpellLifecycle stops the
			// bar timer and sends the PREPARING interrupt packets), and
			// a channeled cast gets the CASTING leg the same way; a
			// rejected cast (e.g. the countdown's stunned flag via
			// checkCasterAuras) sends its CAST_FAILED and then logs out.
			// The handler returns false only on write failure, so this
			// leg mirrors the normal dispatch arm (deferred logout
			// follows). Unlike the normal path, a hook-replaced packet
			// is not substituted here, matching the sibling legs and
			// the C++ bool-only OnPacketReceive.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CAST_SPELL) && state.authed && !hookBlocked {
				if !state.handleCastSpell(ctx, payload) {
					return
				}
			}
			// CMSG_CANCEL_AURA, CMSG_CANCEL_MOUNT_AURA,
			// CMSG_CANCEL_GROWTH_AURA and CMSG_CANCEL_TEMP_ENCHANTMENT are
			// STATUS_LOGGEDIN (Opcodes.cpp:441, 1016, 798, 1020), so the C++
			// drain runs their handlers before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and unlike the cast and
			// auto-repeat cancels, the expiry logout does NOT subsume them:
			// completeLogoutWithPacket saves the player state
			// (savePlayerAuras) BEFORE clearActiveAuras, so a dropped aura
			// cancel would persist the aura into character_aura and re-apply
			// it on next login, and a dropped temp-enchant cancel would leave
			// the enchantment row in item_instance (the logout save never
			// rewrites it). Dispatch them here like the cast-start leg, then
			// fall through to the expiry logout below; the handlers return
			// true on every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CANCEL_AURA) && state.authed && !hookBlocked {
				if !state.handleCancelAura(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CANCEL_MOUNT_AURA) && state.authed && !hookBlocked {
				if !state.handleCancelMountAura(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CANCEL_GROWTH_AURA) && state.authed && !hookBlocked {
				if !state.handleCancelGrowthAura(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CANCEL_TEMP_ENCHANTMENT) && state.authed && !hookBlocked {
				if !state.handleCancelTempEnchantment(ctx, payload) {
					return
				}
			}
			// Movement packets are STATUS_LOGGEDIN (Opcodes.cpp:312-369,
			// 845, 849-852, 968-969, 1040, 358, 749, 850-851, 371, 377),
			// so the C++ drain runs their handlers before the
			// ShouldLogOut check (WorldSession.cpp:302-472) — and the
			// movement handler carries no rooted/stunned reject
			// (MovementHandler.cpp:423 @todo), so a packet read past
			// logoutAt still applies, broadcasts, and lands in the
			// position the expiry logout then saves (completeLogout
			// -> savePlayerState reads s.player.X/Y/Z, and the
			// STOP/HEARTBEAT/FALL_LAND legs write the characters
			// row directly). Dropping it saved the pre-expiry
			// position and skipped the broadcast, the fall-damage
			// leg, and the teleport-ack zone/PvP arms. Dispatch
			// the whole family the normal path already dispatches,
			// then fall through to the expiry logout below: no
			// movement arm clears logoutAt (unlike cancel/request),
			// and every handler returns true on all its paths, so
			// the write-failure arm never fires. MSG_MOVE_WORLDPORT_ACK
			// is deliberately excluded: it is STATUS_TRANSFER
			// (Opcodes.cpp:351), and the C++ transfer arm logs it
			// unexpected without calling the handler while the
			// player is still in world — dispatching it here would
			// complete a worldport the drain never runs.
			if state.authed && !hookBlocked {
				switch header.Opcode {
				case uint32(protocol.OpcodeMSG_MOVE_START_FORWARD), uint32(protocol.OpcodeMSG_MOVE_START_BACKWARD), uint32(protocol.OpcodeMSG_MOVE_STOP), uint32(protocol.OpcodeMSG_MOVE_START_STRAFE_LEFT), uint32(protocol.OpcodeMSG_MOVE_START_STRAFE_RIGHT), uint32(protocol.OpcodeMSG_MOVE_STOP_STRAFE), uint32(protocol.OpcodeMSG_MOVE_JUMP), uint32(protocol.OpcodeMSG_MOVE_START_TURN_LEFT), uint32(protocol.OpcodeMSG_MOVE_START_TURN_RIGHT), uint32(protocol.OpcodeMSG_MOVE_STOP_TURN), uint32(protocol.OpcodeMSG_MOVE_START_PITCH_UP), uint32(protocol.OpcodeMSG_MOVE_START_PITCH_DOWN), uint32(protocol.OpcodeMSG_MOVE_STOP_PITCH), uint32(protocol.OpcodeMSG_MOVE_SET_RUN_MODE), uint32(protocol.OpcodeMSG_MOVE_SET_WALK_MODE), uint32(protocol.OpcodeMSG_MOVE_FALL_LAND), uint32(protocol.OpcodeMSG_MOVE_START_SWIM), uint32(protocol.OpcodeMSG_MOVE_STOP_SWIM), uint32(protocol.OpcodeMSG_MOVE_HEARTBEAT), uint32(protocol.OpcodeMSG_MOVE_SET_FACING), uint32(protocol.OpcodeMSG_MOVE_SET_PITCH), uint32(protocol.OpcodeMSG_MOVE_START_ASCEND), uint32(protocol.OpcodeMSG_MOVE_START_DESCEND), uint32(protocol.OpcodeMSG_MOVE_STOP_ASCEND):
					if !state.handleMovement(ctx, header.Opcode, payload) {
						return
					}
				case uint32(protocol.OpcodeMSG_MOVE_TELEPORT_ACK):
					if !state.handleMoveTeleportAck(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_SET_CAN_FLY_ACK):
					if !state.handleMoveSetCanFlyAck(payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_FORCE_RUN_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_RUN_BACK_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_SWIM_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_SWIM_BACK_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_WALK_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_FLIGHT_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_FLIGHT_BACK_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_TURN_RATE_CHANGE_ACK):
					if !state.handleForceSpeedChangeAck(uint16(header.Opcode), ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_FORCE_MOVE_ROOT_ACK):
					if !state.handleForceMoveRootAck(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_FORCE_MOVE_UNROOT_ACK):
					if !state.handleForceMoveUnrootAck(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_FEATHER_FALL_ACK):
					if !state.handleMoveFeatherFallAck(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_HOVER_ACK):
					if !state.handleMoveHoverAck(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_WATER_WALK_ACK):
					if !state.handleMoveWaterWalkAck(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_KNOCK_BACK_ACK):
					if !state.handleMoveKnockBackAck(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_NOT_ACTIVE_MOVER):
					if !state.handleMoveNotActiveMover(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_FALL_RESET):
					if !state.handleMoveFallReset(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_SPLINE_DONE):
					if !state.handleMoveSplineDone(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_CHNG_TRANSPORT):
					if !state.handleMoveChngTransport(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_SET_FLY):
					if !state.handleMoveSetFly(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_MOVE_TIME_SKIPPED):
					if !state.handleMoveTimeSkipped(ctx, payload) {
						return
					}
				case uint32(protocol.OpcodeCMSG_SET_ACTIVE_MOVER):
					if !state.handleSetActiveMover(payload) {
						return
					}
				}
			}
			// CMSG_MESSAGECHAT, CMSG_EMOTE, CMSG_TEXT_EMOTE,
			// CMSG_STANDSTATECHANGE and CMSG_SET_SELECTION are STATUS_LOGGEDIN
			// (Opcodes.cpp:280, 389, 391, 388, 448), so the C++ drain runs
			// their handlers before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and unlike the cast/auto-repeat
			// cancels, the expiry logout does NOT subsume them: a dropped
			// chat message never reaches its say/yell/whisper/channel
			// audience, a dropped emote/text-emote never broadcasts and
			// never records its DO_EMOTE achievement progress, and a
			// dropped stand-to-STAND never breaks the NOT_SEATED auras
			// that the logout save would then re-persist into
			// character_aura. Dispatch them here like the movement leg,
			// then fall through to the expiry logout below; all five
			// handlers return true on every path, so the write-failure
			// arm never fires. Selection dispatch is parity-only: C++
			// SetSelection stores no persisted state (MiscHandler.cpp:524),
			// and the values-update broadcast is immediately followed by
			// the logout destroy — but the drain runs it, so the leg
			// runs it too rather than inventing a drop.
			if header.Opcode == uint32(protocol.OpcodeCMSG_MESSAGECHAT) && state.authed && !hookBlocked {
				if !state.handleMessageChat(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_EMOTE) && state.authed && !hookBlocked {
				if !state.handleEmote(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_TEXT_EMOTE) && state.authed && !hookBlocked {
				if !state.handleTextEmote(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_STANDSTATECHANGE) && state.authed && !hookBlocked {
				if !state.handleStandStateChange(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_SELECTION) && state.authed && !hookBlocked {
				if !state.handleSetSelection(payload) {
					return
				}
			}
			// CMSG_NAME_QUERY, CMSG_ITEM_QUERY_SINGLE,
			// CMSG_ITEM_NAME_QUERY, CMSG_PAGE_TEXT_QUERY,
			// CMSG_GAMEOBJECT_QUERY, CMSG_CREATURE_QUERY and
			// CMSG_QUERY_TIME are STATUS_LOGGEDIN (Opcodes.cpp:211,
			// 217, 839, 221, 225, 227, 593), so the C++ drain runs
			// their handlers before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume them: every handler is a pure static-data
			// read (character cache / template / page_text rows, or
			// the game-time clock) whose only effect is the response
			// packet to this session, sent while the socket is still
			// open ahead of SMSG_LOGOUT_COMPLETE; the client caches
			// template/name answers across sessions, so a dropped
			// query is a lost cache fill, not a no-op. None of the
			// seven arms writes DB state, mutates player state, or
			// clears logoutAt, so dispatch them here like the
			// chat/selection leg, then fall through to the expiry
			// logout below; the write-failure arm mirrors the
			// sibling legs (page-text always returns true, so its
			// arm never fires). ITEM_NAME_QUERY rides with ITEM:
			// it is the second STATUS_LOGGEDIN item-query opcode,
			// and leaving it dropped would split the family.
			if header.Opcode == uint32(protocol.OpcodeCMSG_NAME_QUERY) && state.authed && !hookBlocked {
				if !state.handleNameQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ITEM_QUERY_SINGLE) && state.authed && !hookBlocked {
				if !state.handleItemQuerySingle(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ITEM_NAME_QUERY) && state.authed && !hookBlocked {
				if !state.handleItemNameQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PAGE_TEXT_QUERY) && state.authed && !hookBlocked {
				if !state.handlePageTextQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GAMEOBJECT_QUERY) && state.authed && !hookBlocked {
				if !state.handleGameObjectQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CREATURE_QUERY) && state.authed && !hookBlocked {
				if !state.handleCreatureQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUERY_TIME) && state.authed && !hookBlocked {
				if !state.handleQueryTime() {
					return
				}
			}
			// CMSG_PET_NAME_QUERY, CMSG_NPC_TEXT_QUERY, CMSG_PLAYED_TIME
			// and MSG_QUERY_NEXT_MAIL_TIME are STATUS_LOGGEDIN
			// (Opcodes.cpp:213, 514, 591, 775), so the C++ drain runs
			// their handlers before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume them: every handler is a pure read whose only
			// effect is the response packet to this session, sent while
			// the socket is still open ahead of SMSG_LOGOUT_COMPLETE.
			// Pet-name and npc-text answers feed the client's caches,
			// /played reports the totals, and mail-time drives the mail
			// icon, so a dropped query is a lost answer, not a no-op.
			// None of the four arms writes DB state or clears logoutAt
			// (the logout save already flushes the played-time
			// accumulator the played-time handler flushes), so dispatch
			// them here like the query leg, then fall through to the
			// expiry logout below. Mail-time is the PROCESS_THREADUNSAFE
			// member of the family: C++ skips thread-unsafe packets in
			// the map update (MapSessionFilter) but runs them in the
			// session update (WorldSessionFilter), whose ProcessUnsafe
			// branch holds the ShouldLogOut check — so it still drains
			// before LogoutPlayer, and Go's single read loop has no
			// map/session split to preserve. The write-failure arm
			// mirrors the sibling legs (pet-name and mail-time always
			// return true, so their arms never fire; npc-text and
			// played-time return false only on a failed response write,
			// and the deferred logout then follows).
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_NAME_QUERY) && state.authed && !hookBlocked {
				if !state.handlePetNameQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_NPC_TEXT_QUERY) && state.authed && !hookBlocked {
				if !state.handleNpcTextQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PLAYED_TIME) && state.authed && !hookBlocked {
				if !state.handlePlayedTime(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_QUERY_NEXT_MAIL_TIME) && state.authed && !hookBlocked {
				if !state.handleQueryNextMailTime(ctx) {
					return
				}
			}
			// CMSG_QUEST_QUERY, CMSG_INSPECT, CMSG_GOSSIP_HELLO,
			// CMSG_QUESTGIVER_HELLO and CMSG_CORPSE_MAP_POSITION_QUERY are
			// STATUS_LOGGEDIN (Opcodes.cpp:223, 407, 510, 519, 1337), so
			// the C++ drain runs their handlers before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them. Quest-query, inspect and
			// corpse-position are pure reads whose only effect is the
			// response packet to this session, sent while the socket is
			// still open ahead of SMSG_LOGOUT_COMPLETE (corpse-position
			// answers constant zeroes, QueryHandler.cpp:317; quest-query
			// answers the template row or nothing on an unknown quest).
			// Gossip-hello and questgiver-hello go further: before the
			// menu packet they strip auras the logout save would
			// otherwise re-persist — gossip-hello removes
			// TALK-interrupt auras and marks the NPC's faction visible
			// (NPCHandler.cpp:162-163), questgiver-hello strips feign
			// death (QuestHandler.cpp:90-92) — and both pause the NPC
			// and reset its home position (NPCHandler.cpp:168-169,
			// QuestHandler.cpp:96-97), so dropping them loses both the
			// menu and the pre-save strip. None of the five arms clears
			// logoutAt, so dispatch them here like the query leg, then
			// fall through to the expiry logout below. Corpse-position
			// is the PROCESS_THREADUNSAFE member of the family: C++
			// skips thread-unsafe packets in the map update
			// (MapSessionFilter) but runs them in the session update
			// (WorldSessionFilter), whose ProcessUnsafe branch holds
			// the ShouldLogOut check — so it still drains before
			// LogoutPlayer, and Go's single read loop has no
			// map/session split to preserve. The write-failure arm
			// mirrors the sibling legs (every handler returns false
			// only on a failed response write, and the deferred logout
			// then follows).
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUEST_QUERY) && state.authed && !hookBlocked {
				if !state.handleQuestQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_INSPECT) && state.authed && !hookBlocked {
				if !state.handleInspect(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GOSSIP_HELLO) && state.authed && !hookBlocked {
				if !state.handleGossipHello(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_HELLO) && state.authed && !hookBlocked {
				if !state.handleQuestgiverHello(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CORPSE_MAP_POSITION_QUERY) && state.authed && !hookBlocked {
				if !state.handleCorpseMapPositionQuery(payload) {
					return
				}
			}
			// CMSG_CALENDAR_EVENT_SIGNUP is STATUS_LOGGEDIN and
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1341), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler adds the invite, broadcasts
			// it to the event relatives and clears the signer's pending
			// action, or answers the guild/invalid-event result
			// (CalendarHandler.cpp:604-628). Dispatch it here like the
			// corpse-query leg, then fall through to the expiry logout
			// below; it returns false only on a failed command-result
			// write, and the deferred logout then follows.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_SIGNUP) && state.authed && !hookBlocked {
				if !state.handleCalendarEventSignup(ctx, payload) {
					return
				}
			}
			// CMSG_EQUIPMENT_SET_SAVE is STATUS_LOGGEDIN and
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1344), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler persists the equipment set
			// (and answers SMSG_EQUIPMENT_SET_SAVED for a new set)
			// while the logout save would persist only the pre-save
			// sets (CharacterHandler.cpp:1492-1542). Dispatch it here
			// like the signup leg, then fall through to the expiry
			// logout below; it returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_EQUIPMENT_SET_SAVE) && state.authed && !hookBlocked {
				if !state.handleEquipmentSetSave(ctx, payload) {
					return
				}
			}
			// CMSG_UPDATE_PROJECTILE_POSITION is STATUS_LOGGEDIN and
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1345), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler broadcasts
			// SMSG_SET_PROJECTILE_POSITION to the caster's set
			// (SpellHandler.cpp:847-853) while the logout broadcasts
			// nothing. Dispatch it here like the equipment-set leg,
			// then fall through to the expiry logout below; it returns
			// true on every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_UPDATE_PROJECTILE_POSITION) && state.authed && !hookBlocked {
				if !state.handleUpdateProjectilePosition(ctx, payload) {
					return
				}
			}
			// CMSG_LEARN_PREVIEW_TALENTS is STATUS_LOGGEDIN and
			// PROCESS_INPLACE (Opcodes.cpp:1348), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler learns up to 150 preview
			// talents and resends the talents info (SkillHandler.cpp:36)
			// while the logout learns nothing and sends none. Dispatch
			// it here like the projectile-position leg, then fall
			// through to the expiry logout below; it returns true on
			// every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LEARN_PREVIEW_TALENTS) && state.authed && !hookBlocked {
				if !state.handleLearnPreviewTalents(ctx, payload) {
					return
				}
			}
			// CMSG_LEARN_PREVIEW_TALENTS_PET is STATUS_LOGGEDIN and
			// PROCESS_INPLACE (Opcodes.cpp:1349), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler learns up to 30 preview pet
			// talents and resends the pet talents info (PetHandler.cpp:864)
			// while the logout learns nothing and sends none. Dispatch
			// it here like the preview-talents leg, then fall through
			// to the expiry logout below; it returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LEARN_PREVIEW_TALENTS_PET) && state.authed && !hookBlocked {
				if !state.handleLearnPreviewTalentsPet(ctx, payload) {
					return
				}
			}
			// CMSG_EQUIPMENT_SET_USE is STATUS_LOGGEDIN and
			// PROCESS_INPLACE (Opcodes.cpp:1368), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler swaps the named set pieces
			// into their slots (weapons only in combat) and answers
			// SMSG_EQUIPMENT_SET_USE_RESULT (CharacterHandler.cpp:1554)
			// while the logout swaps nothing and sends no result.
			// Dispatch it here like the pet-preview leg, then fall
			// through to the expiry logout below; it returns true on
			// every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_EQUIPMENT_SET_USE) && state.authed && !hookBlocked {
				if !state.handleEquipmentSetUse(ctx, payload) {
					return
				}
			}
			// CMSG_BATTLEFIELD_MGR_ENTRY_INVITE_RESPONSE is STATUS_LOGGEDIN and
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1378), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler accepts the war invite (sending
			// SMSG_BATTLEFIELD_MGR_ENTERED and joining the war) or kicks
			// a zone decliner from the battlefield (BattlefieldHandler.cpp:143)
			// while the logout accepts nothing and kicks nobody. Dispatch
			// it here like the equipment-set-use leg, then fall through
			// to the expiry logout below; it returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_ENTRY_INVITE_RESPONSE) && state.authed && !hookBlocked {
				if !state.handleBfEntryInviteResponse(ctx, payload) {
					return
				}
			}
			// CMSG_BATTLEFIELD_MGR_QUEUE_INVITE_RESPONSE is STATUS_LOGGEDIN and
			// PROCESS_INPLACE (Opcodes.cpp:1381), so the session update
			// drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler inserts the accepter into the
			// battlefield queue and answers
			// SMSG_BATTLEFIELD_MGR_QUEUE_REQUEST_RESPONSE
			// (BattlefieldHandler.cpp:121) while the logout queues nobody
			// and answers none. Dispatch it here like the entry-invite
			// leg, then fall through to the expiry logout below; it
			// returns true on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_QUEUE_INVITE_RESPONSE) && state.authed && !hookBlocked {
				if !state.handleBfQueueInviteResponse(ctx, payload) {
					return
				}
			}
			// CMSG_BATTLEFIELD_MGR_EXIT_REQUEST is STATUS_LOGGEDIN and
			// PROCESS_INPLACE (Opcodes.cpp:1386), so the session update
			// drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler erases the player from the
			// battlefield queue (BattlefieldHandler.cpp:173) while the
			// logout erases nobody from the queue. Dispatch it here like
			// the queue-invite leg, then fall through to the expiry
			// logout below; it returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_EXIT_REQUEST) && state.authed && !hookBlocked {
				if !state.handleBfQueueExitRequest(ctx, payload) {
					return
				}
			}
			// MSG_SET_RAID_DIFFICULTY is STATUS_LOGGEDIN and
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1390), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler resets the player's (or the
			// leader's group's) instance binds and sets the raid
			// difficulty (MiscHandler.cpp:1327) while the logout sets
			// no difficulty and resets no binds. Dispatch it here
			// like the exit-request leg, then fall through to the
			// expiry logout below; it returns true on every path,
			// so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_SET_RAID_DIFFICULTY) && state.authed && !hookBlocked {
				if !state.handleSetRaidDifficulty(ctx, payload) {
					return
				}
			}
			// CMSG_GMRESPONSE_RESOLVE is STATUS_LOGGEDIN and
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1395), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler closes the player's open GM
			// ticket and answers SMSG_GMRESPONSE_STATUS_UPDATE,
			// SMSG_GMTICKET_DELETETICKET and the default ticket
			// (TicketHandler.cpp:272) while the logout closes no
			// ticket and sends none. Dispatch it here like the
			// raid-difficulty leg, then fall through to the expiry
			// logout below; it returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GMRESPONSE_RESOLVE) && state.authed && !hookBlocked {
				if !state.handleGMResponseResolve(ctx, payload) {
					return
				}
			}
			// CMSG_WORLD_STATE_UI_TIMER_UPDATE is STATUS_LOGGEDIN and
			// PROCESS_INPLACE (Opcodes.cpp:1401), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler answers
			// SMSG_WORLD_STATE_UI_TIMER_UPDATE with the current time
			// (MiscHandler.cpp:1434) while the logout sends none.
			// Dispatch it here like the resolve leg, then fall
			// through to the expiry logout below; it returns false
			// only on a failed answer write, where returning matches
			// the normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_WORLD_STATE_UI_TIMER_UPDATE) && state.authed && !hookBlocked {
				if !state.handleWorldStateUITimer() {
					return
				}
			}
			// CMSG_QUERY_QUESTS_COMPLETED is STATUS_LOGGEDIN and
			// PROCESS_INPLACE (Opcodes.cpp:1411), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler answers
			// SMSG_QUERY_QUESTS_COMPLETED_RESPONSE with the player's
			// rewarded quest ids in ascending order
			// (QuestHandler.cpp:676) while the logout sends none.
			// Dispatch it here like the timer-update leg, then fall
			// through to the expiry logout below; it returns true on
			// every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUERY_QUESTS_COMPLETED) && state.authed && !hookBlocked {
				if !state.handleQueryQuestsCompleted(ctx, payload) {
					return
				}
			}
			// CMSG_GM_REPORT_LAG is STATUS_LOGGEDIN and
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1413), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler inserts the lag report
			// row (lag type, map, position, latency, time) into
			// lag_reports (TicketHandler.cpp:248) while the logout
			// inserts none. Dispatch it here like the
			// query-quests-completed leg, then fall through to the
			// expiry logout below; it returns true on every path,
			// so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GM_REPORT_LAG) && state.authed && !hookBlocked {
				if !state.handleGMReportLag(ctx, payload) {
					return
				}
			}
			// Expiry-direction verdict: a STATUS_AUTHED leg CAN exist. The
			// STATUS_AUTHED drain arm (WorldSession.cpp:370-390) checks only
			// m_inQueue, never _player, and a player past logoutAt is not in
			// queue, so the drain calls the handler before the ShouldLogOut
			// check (WorldSession.cpp:302-472) exactly like the LOGGEDIN arms;
			// WorldSessionFilter::Process (WorldSession.cpp:92-104) yields
			// every PROCESS_THREADUNSAFE packet regardless of in-world state,
			// which covers all AUTHED opcodes except THREADSAFE warden-data.
			// CMSG_CHAR_CREATE, CMSG_CHAR_ENUM and CMSG_CHAR_DELETE are
			// STATUS_AUTHED, PROCESS_THREADUNSAFE (Opcodes.cpp:185-187), so
			// the session update drains them before the ShouldLogOut check —
			// and the expiry logout does NOT subsume them: create has no
			// _player guard in C++ (CharacterHandler.cpp:278) and inserts
			// the character, enum has no _player guard either (:259) and
			// answers SMSG_CHAR_ENUM, and delete removes any character
			// except a loaded one (:634-646, FindPlayer gate) and answers
			// SMSG_CHAR_DELETE, while the logout creates, lists and deletes
			// nothing. Ordering note: C++ queues the enum answer and the
			// create success path as query callbacks, which
			// ProcessQueryCallbacks runs before ShouldLogOut only when
			// already ready (:458, 472) — a callback queued in this same
			// drain normally fires in a later Update, after the logout,
			// while Go's handlers answer synchronously; the effects
			// survive the logout either way (the session persists until
			// socket close), so dispatching here preserves them rather
			// than dropping them, matching the add-friend offline arm.
			// None of the three arms clears logoutAt, so dispatch them
			// here like the gm-report-lag leg, then fall through to the
			// expiry logout below; each returns false only on a failed
			// answer write, where returning matches the normal dispatch's
			// write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHAR_CREATE) && state.authed && !hookBlocked {
				if !state.handleCharCreate(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHAR_ENUM) && state.authed && !hookBlocked {
				if !state.handleCharEnum(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHAR_DELETE) && state.authed && !hookBlocked {
				if !state.handleCharDelete(ctx, payload) {
					return
				}
			}
			// CMSG_PLAYER_LOGIN is STATUS_AUTHED, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:192), so the session update drains it before the
			// ShouldLogOut check -- but it is NOT a dispatch-then-logout leg.
			// C++ HandlePlayerLoginOpcode kicks when GetPlayer() != nullptr
			// (CharacterHandler.cpp:707, KickPlayer closes the socket and sets
			// forceExit, WorldSession.cpp:648-657), yet the ShouldLogOut check
			// still runs in the same Update (:472-473) because m_playerLoading
			// was never set, so LogoutPlayer(true) saves and removes the
			// session right after the kick. The kick analogue here is a bare
			// return, not a fall-through: the deferred logout() on connection
			// close runs the same save path with sendLogoutComplete=false,
			// matching a LogoutComplete sent to a closed socket (never
			// delivered), while the fall-through tail would send it on an
			// open socket and keep reading. Do NOT call handlePlayerLogin:
			// its playerLoaded guard returns false (the same close) but its
			// pre-guard setPendingBind(0) would erase the pending bind
			// before the logout's repop leg reads it. A hook-blocked login
			// skips the kick like the C++ break arm and falls through to
			// the expiry logout below. The expiry block implies a loaded
			// player: logoutAt is armed only by the logout-request path on
			// a loaded player (characters.go:3963).
			if header.Opcode == uint32(protocol.OpcodeCMSG_PLAYER_LOGIN) && state.authed && !hookBlocked {
				return
			}
			// CMSG_GUILD_QUERY is STATUS_AUTHED, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:215), so the session update drains it before the
			// ShouldLogOut check (WorldSession.cpp:302-472), and the expiry
			// logout does NOT subsume it: the C++ handler has no _player
			// guard (GuildHandler.cpp:28) and answers SMSG_GUILD_QUERY_RESPONSE
			// for a known guild, while the logout answers none. The Go
			// handler returns true on every path, so the write-failure arm
			// never fires; it clears no logoutAt (zero logoutAt references
			// in guild.go), so dispatch it here, then fall through to the
			// expiry logout below.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_QUERY) && state.authed && !hookBlocked {
				if !state.handleGuildQuery(ctx, payload) {
					return
				}
			}
			// CMSG_REQUEST_ACCOUNT_DATA and CMSG_UPDATE_ACCOUNT_DATA are
			// STATUS_AUTHED, PROCESS_THREADUNSAFE (Opcodes.cpp:653-654), so
			// the session update drains them before the ShouldLogOut check
			// (WorldSession.cpp:302-472), and the expiry logout does NOT
			// subsume them: neither C++ handler touches _player
			// (MiscHandler.cpp:793, 848) -- request answers SMSG_UPDATE_ACCOUNT_DATA
			// with the stored data (guid is the loaded player's, :878) and
			// update stores the data and answers
			// SMSG_UPDATE_ACCOUNT_DATA_COMPLETE, while the logout stores and
			// answers neither. Neither Go handler clears logoutAt (zero
			// logoutAt references in the account-data arms), so dispatch them
			// here, then fall through to the expiry logout below; each
			// returns false only on a failed answer write, where returning
			// matches the normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_REQUEST_ACCOUNT_DATA) && state.authed && !hookBlocked {
				if !state.handleRequestAccountData(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_UPDATE_ACCOUNT_DATA) && state.authed && !hookBlocked {
				if !state.handleUpdateAccountData(ctx, payload) {
					return
				}
			}
			// CMSG_SET_ACTIONBAR_TOGGLES is STATUS_AUTHED,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:834), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472), and the expiry logout does NOT
			// subsume it: the C++ handler's GetPlayer() guard
			// (MiscHandler.cpp:979) passes here -- the expiry block
			// implies a loaded player, since logoutAt is armed only by
			// the logout-request path on a loaded player
			// (characters.go:3963) -- so it sets the player's
			// PLAYER_FIELD_BYTES action-bar-toggles byte, while the
			// logout sets no toggles. The Go handler returns true on
			// every path, so the write-failure arm never fires; it
			// clears no logoutAt, so dispatch it here, then fall
			// through to the expiry logout below.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_ACTIONBAR_TOGGLES) && state.authed && !hookBlocked {
				if !state.handleSetActionBarToggles(payload) {
					return
				}
			}
			// CMSG_CHAR_RENAME is STATUS_AUTHED, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:842), so the session update drains it before
			// the ShouldLogOut check (WorldSession.cpp:302-472), and the
			// expiry logout does NOT subsume it: the C++ handler has no
			// _player guard (CharacterHandler.cpp:1111) and renames the
			// account's at-login-flagged character, answering
			// SMSG_CHAR_RENAME, while the logout renames nothing and
			// answers none. Ordering note, as with char-create: C++
			// queues the rename as a query callback, which
			// ProcessQueryCallbacks runs before ShouldLogOut only when
			// already ready (:458, 472) -- a callback queued in this
			// same drain normally fires in a later Update, after the
			// logout, while Go's handler answers synchronously; the
			// effect survives the logout either way, so dispatching
			// here preserves it rather than dropping it. The Go
			// handler returns true on every path and clears no
			// logoutAt (no logoutAt reference inside handleCharRename),
			// so dispatch it here, then fall through to the expiry
			// logout below.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHAR_RENAME) && state.authed && !hookBlocked {
				if !state.handleCharRename(ctx, payload) {
					return
				}
			}
			// CMSG_WARDEN_DATA is STATUS_AUTHED but PROCESS_THREADSAFE
			// (Opcodes.cpp:874), so it has NO expiry leg, like
			// enable-taxi and WHO: WorldSessionFilter::Process
			// (WorldSession.cpp:92-104) yields a threadsafe packet only
			// for a player not in world, and the ShouldLogOut check runs
			// in that same session update before World::Update reaches
			// sMapMgr->Update, so the queued packet is deleted
			// unhandled. Dispatching it here would feed the warden
			// session a check response (Warden.cpp:283) C++ never
			// processes, so the drop stands and the Go handler stays
			// untouched.
			// CMSG_WHO is STATUS_LOGGEDIN (Opcodes.cpp:229) but
			// PROCESS_THREADSAFE, so the session-update drain does NOT run
			// it: WorldSessionFilter::Process (WorldSession.cpp:92-104)
			// yields a threadsafe packet only for a player not in world,
			// and the ShouldLogOut check runs in that same session update
			// (WorldSession.cpp:472-473) BEFORE World::Update reaches
			// sMapMgr->Update (World.cpp:2418, 2462), where MapSessionFilter
			// would have run it. A who packet read past logoutAt therefore
			// never gets its SMSG_WHO in C++: the expiry logout fires
			// first, and the queued packet is then deleted unhandled by
			// the STATUS_LOGGEDIN arm (no player, or player no longer in
			// world). The drop stands — dispatching it here would answer
			// a query C++ never answers — so WHO is deliberately NOT
			// dispatched below, unlike its THREADUNSAFE sibling WHOIS.
			// CMSG_OPT_OUT_OF_LOOT, CMSG_SET_PLAYER_DECLINED_NAMES,
			// CMSG_CHAR_CUSTOMIZE, CMSG_CHAR_FACTION_CHANGE,
			// CMSG_CHAR_RACE_CHANGE and CMSG_READY_FOR_ACCOUNT_DATA_TIMES
			// are STATUS_AUTHED, PROCESS_THREADUNSAFE (Opcodes.cpp:1164,
			// 1180, 1270, 1372, 1403, 1410), so the session update drains
			// them before the ShouldLogOut check (WorldSession.cpp:302-472),
			// and the expiry logout does NOT subsume them. The
			// opt-out arm sets the loaded player's group-loot pass flag
			// (GroupHandler.cpp:1066; its GetPlayer guard passes here --
			// the expiry block implies a loaded player, since logoutAt is
			// armed only by the logout-request path on a loaded player),
			// while the logout sets no loot flag. The declined-names arm
			// has no _player guard (CharacterHandler.cpp:1198) and answers
			// SMSG_SET_PLAYER_DECLINED_NAMES_RESULT, which the logout
			// sends none of. Customize and faction/race change have no
			// _player guard either (:1363, :1616) and answer their
			// SMSG_CHAR_CUSTOMIZE / SMSG_CHAR_FACTION_CHANGE echoes,
			// while the logout answers neither; like char-create, C++
			// queues their DB work as callbacks but Go answers
			// synchronously, and the effects survive the logout either
			// way. The ready arm answers SMSG_ACCOUNT_DATA_TIMES
			// (MiscHandler.cpp:1444), which the logout sends none of.
			// Cheat path note: a customize/faction/race change for
			// another account's character kicks the session in both
			// (KickPlayer closes the socket, WorldSession.cpp:648-657),
			// and the fall-through expiry logout still runs after the
			// kick exactly as C++ runs LogoutPlayer(true) in the same
			// Update (:472-473). None of the six arms clears logoutAt,
			// so dispatch them here, then fall through to the expiry
			// logout below; the opt-out, declined-names, customize,
			// faction-change and race-change arms return true on every
			// path, and the ready arm returns false only on a failed
			// answer write, where returning matches the normal
			// dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_OPT_OUT_OF_LOOT) && state.authed && !hookBlocked {
				if !state.handleOptOutOfLoot(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_PLAYER_DECLINED_NAMES) && state.authed && !hookBlocked {
				if !state.handleSetPlayerDeclinedNames(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHAR_CUSTOMIZE) && state.authed && !hookBlocked {
				if !state.handleCharCustomize(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHAR_FACTION_CHANGE) && state.authed && !hookBlocked {
				if !state.handleCharFactionChange(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHAR_RACE_CHANGE) && state.authed && !hookBlocked {
				if !state.handleCharRaceChange(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_READY_FOR_ACCOUNT_DATA_TIMES) && state.authed && !hookBlocked {
				if !state.handleReadyForAccountDataTimes() {
					return
				}
			}
			// CMSG_QUESTGIVER_STATUS_QUERY is STATUS_LOGGEDIN
			// (Opcodes.cpp:517) and PROCESS_INPLACE, so both filters yield
			// it and the session-update drain runs its handler before the
			// ShouldLogOut check (WorldSession.cpp:302-472) — and the
			// expiry logout does NOT subsume it: the handler is a pure
			// read whose only effect is the SMSG_QUESTGIVER_STATUS
			// response (no packet on an unknown giver, DIALOG_STATUS_NONE
			// for a hostile creature, QuestHandler.cpp:41-56), sent while
			// the socket is still open ahead of SMSG_LOGOUT_COMPLETE.
			// Dispatch it here like the query leg, then fall through to
			// the expiry logout below; it returns false only on a failed
			// response write, and the deferred logout then follows.
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_STATUS_QUERY) && state.authed && !hookBlocked {
				if !state.handleQuestgiverStatusQuery(ctx, payload) {
					return
				}
			}
			// CMSG_GOSSIP_SELECT_OPTION is STATUS_LOGGEDIN
			// (Opcodes.cpp:511) and PROCESS_THREADUNSAFE, so the session
			// update (WorldSessionFilter) drains it before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: before the menu/script arms the handler
			// strips feign death (MiscHandler.cpp:162-164), and the AI /
			// script OnGossipSelect hooks plus the native arms (vendor,
			// trainer, taxi, bank, spirit-healer resurrect, menu sends)
			// run effects the logout save would otherwise miss or
			// re-persist. The countdown's root/stun does not move the
			// player, so the interaction-range gate still passes exactly
			// as in the C++ drain. No arm clears logoutAt, so dispatch
			// it here like the query leg, then fall through to the
			// expiry logout below; the write-failure arm mirrors the
			// normal dispatch arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GOSSIP_SELECT_OPTION) && state.authed && !hookBlocked {
				if !state.handleGossipSelectOption(ctx, payload) {
					return
				}
			}
			// CMSG_WHOIS rides with WHO but takes the opposite leg: it is
			// STATUS_LOGGEDIN (Opcodes.cpp:231) and PROCESS_THREADUNSAFE,
			// so the session update drains it before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume it: the handler is a permission-gated account
			// lookup whose only effect is the SMSG_WHOIS reply (or the
			// denial notification, MiscHandler.cpp:1090-1149), sent while
			// the socket is still open ahead of SMSG_LOGOUT_COMPLETE.
			// Dispatch it here like the gossip-select leg, then fall
			// through to the expiry logout below; it returns false only
			// on a failed reply write, and the deferred logout follows.
			if header.Opcode == uint32(protocol.OpcodeCMSG_WHOIS) && state.authed && !hookBlocked {
				if !state.handleWhoIs(ctx, payload) {
					return
				}
			}
			// CMSG_CONTACT_LIST, CMSG_ADD_FRIEND, CMSG_DEL_FRIEND,
			// CMSG_SET_CONTACT_NOTES, CMSG_ADD_IGNORE and CMSG_DEL_IGNORE are
			// STATUS_LOGGEDIN (Opcodes.cpp:233, 236-240) and
			// PROCESS_THREADUNSAFE, so the session update (WorldSessionFilter)
			// drains them before the ShouldLogOut check (WorldSession.cpp:302-472)
			// — and the expiry logout does NOT subsume them: contact-list is a
			// pure read whose only effect is the SMSG_CONTACT_LIST response,
			// while the other five write character_social rows the logout save
			// never rewrites (add-friend upserts the friend flag plus the note
			// and sends SMSG_FRIEND_STATUS, del-friend clears the flag and
			// deletes the row when no flag remains, set-contact-notes updates
			// the row's note with no response packet of its own, add-ignore
			// upserts the ignored flag, del-ignore clears it) — so dropping
			// them loses both the answers and the writes. None of the six arms
			// clears logoutAt, so dispatch them here like the whois leg, then
			// fall through to the expiry logout below. Go's add-friend handler
			// is synchronous, so the dispatch completes before that logout;
			// C++'s offline non-GM arm defers via a query callback that
			// ProcessQueryCallbacks runs before ShouldLogOut only when already
			// ready (WorldSession.cpp:458, 472). The write-failure arm mirrors
			// the sibling legs (contact-list returns false only on a failed
			// response write, and the deferred logout then follows; the other
			// five handlers return true on every path).
			if header.Opcode == uint32(protocol.OpcodeCMSG_CONTACT_LIST) && state.authed && !hookBlocked {
				if !state.handleContactList(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ADD_FRIEND) && state.authed && !hookBlocked {
				if !state.handleAddFriend(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_DEL_FRIEND) && state.authed && !hookBlocked {
				if !state.handleDelFriend(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_CONTACT_NOTES) && state.authed && !hookBlocked {
				if !state.handleSetContactNotes(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ADD_IGNORE) && state.authed && !hookBlocked {
				if !state.handleAddIgnore(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_DEL_IGNORE) && state.authed && !hookBlocked {
				if !state.handleDelIgnore(ctx, payload) {
					return
				}
			}
			// CMSG_GROUP_INVITE, CMSG_GROUP_ACCEPT, CMSG_GROUP_DECLINE,
			// CMSG_GROUP_UNINVITE, CMSG_GROUP_UNINVITE_GUID,
			// CMSG_GROUP_SET_LEADER and CMSG_GROUP_DISBAND are
			// STATUS_LOGGEDIN (Opcodes.cpp:241, 245-246, 248-249, 251,
			// 254) and PROCESS_THREADUNSAFE, so the session update
			// (WorldSessionFilter) drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them: group state persists across logout
			// (the logging-out player stays an offline member, and the
			// logout save never sends or answers invites, removes
			// members, changes leaders, or disbands), so dropping them
			// loses both the packets and the roster writes. Invite sends
			// SMSG_GROUP_INVITE and records the pending invite, accept
			// joins the group, decline notifies the inviter, uninvite /
			// uninvite-GUID removes the member (or withdraws a pending
			// invite), set-leader changes the leader, and disband disbands
			// the group (GroupHandler.cpp:61, 218, 270, 293, 336, 381,
			// 402). None of the seven arms clears logoutAt, so dispatch
			// them here like the contact leg, then fall through to the
			// expiry logout below. The write-failure arm mirrors the
			// sibling legs (invite, accept, decline, uninvite, set-leader
			// and disband return true on every path; uninvite-GUID
			// returns false only via a failed party-result response
			// write, and the deferred logout then follows).
			// CMSG_GROUP_CANCEL needs no leg: it is STATUS_LOGGEDIN but
			// Handle_NULL (Opcodes.cpp:243), so there is nothing to run.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_INVITE) && state.authed && !hookBlocked {
				if !state.handleGroupInvite(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_ACCEPT) && state.authed && !hookBlocked {
				if !state.handleGroupAccept(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_DECLINE) && state.authed && !hookBlocked {
				if !state.handleGroupDecline(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_UNINVITE) && state.authed && !hookBlocked {
				if !state.handleGroupUninvite(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_UNINVITE_GUID) && state.authed && !hookBlocked {
				if !state.handleGroupUninviteGUID(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_SET_LEADER) && state.authed && !hookBlocked {
				if !state.handleGroupSetLeader(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_DISBAND) && state.authed && !hookBlocked {
				if !state.handleGroupDisband(ctx, payload) {
					return
				}
			}
			// CMSG_GROUP_CHANGE_SUB_GROUP, CMSG_GROUP_RAID_CONVERT and
			// CMSG_GROUP_ASSISTANT_LEADER are STATUS_LOGGEDIN
			// (Opcodes.cpp:769, 785-786) and PROCESS_THREADUNSAFE, so the
			// session update (WorldSessionFilter) drains them before the
			// ShouldLogOut check (WorldSession.cpp:302-472) — and the
			// expiry logout does NOT subsume them: group state persists
			// across logout (the logging-out player stays an offline
			// member, and the logout save never moves members between
			// subgroups, converts party to raid, or sets assistant
			// flags), so dropping them loses both the packets and the
			// roster writes. Change-subgroup moves the named member
			// (leader/assistant gate, free-slot gate, group_member
			// subgroup row, GroupHandler.cpp:594-630), raid-convert
			// sends the party result and converts the party to a raid
			// (:573-592), and assistant-leader sets or clears the
			// MEMBER_FLAG_ASSISTANT flag (:633-649). None of the three
			// arms clears logoutAt, so dispatch them here like the
			// group leg, then fall through to the expiry logout below;
			// all three handlers return true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_CHANGE_SUB_GROUP) && state.authed && !hookBlocked {
				if !state.handleGroupChangeSubGroup(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_RAID_CONVERT) && state.authed && !hookBlocked {
				if !state.handleGroupRaidConvert(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GROUP_ASSISTANT_LEADER) && state.authed && !hookBlocked {
				if !state.handleGroupAssistantLeader(ctx, payload) {
					return
				}
			}
			// CMSG_REQUEST_PARTY_MEMBER_STATS, MSG_RAID_TARGET_UPDATE and
			// MSG_PARTY_ASSIGNMENT are STATUS_LOGGEDIN (Opcodes.cpp:770,
			// 932, 1041) and PROCESS_THREADUNSAFE, so the session update
			// (WorldSessionFilter) drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them. Party-member-stats is a pure read
			// whose only effect is the SMSG_PARTY_MEMBER_STATS_FULL
			// response (offline arm included, GroupHandler.cpp:920-1000),
			// raid-target-update sets the group's target icon and
			// broadcasts it (or answers the 0xFF icon-list query,
			// :534-571), and party-assignment sets or clears the main
			// assist / main tank flag and sends the group update
			// (:652-685) — none of which the logout save rewrites.
			// None of the three arms clears logoutAt, so dispatch them
			// here like the group leg, then fall through to the expiry
			// logout below. The write-failure arm mirrors the sibling
			// legs (target-update and party-assignment return true on
			// every path; party-member-stats returns false only on a
			// failed response write, and the deferred logout follows).
			if header.Opcode == uint32(protocol.OpcodeCMSG_REQUEST_PARTY_MEMBER_STATS) && state.authed && !hookBlocked {
				if !state.handleRequestPartyMemberStats(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_RAID_TARGET_UPDATE) && state.authed && !hookBlocked {
				if !state.handleRaidTargetUpdate(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_PARTY_ASSIGNMENT) && state.authed && !hookBlocked {
				if !state.handlePartyAssignment(ctx, payload) {
					return
				}
			}
			// MSG_RAID_READY_CHECK and MSG_RAID_READY_CHECK_FINISHED are
			// STATUS_LOGGEDIN (Opcodes.cpp:933, 1097) and
			// PROCESS_THREADUNSAFE, so the session update
			// (WorldSessionFilter) drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume the ready check: the request broadcasts
			// MSG_RAID_READY_CHECK to the group and marks offline
			// members, and the answer broadcasts
			// MSG_RAID_READY_CHECK_CONFIRM (GroupHandler.cpp:687-720),
			// effects the logout save never produces. Ready-check-
			// finished is the no-op member of the family: its C++ body
			// is entirely commented out (:722-731), so dispatching
			// Go's no-op handler is unobservable — but the drain runs
			// it, so the leg runs it too rather than inventing a drop.
			// Neither arm clears logoutAt, so dispatch them here like
			// the group leg, then fall through to the expiry logout
			// below; both handlers return true on every path.
			// CMSG_GROUP_SWAP_SUB_GROUP needs no leg: it is
			// STATUS_UNHANDLED with Handle_NULL (Opcodes.cpp:771), so
			// there is nothing to run.
			if header.Opcode == uint32(protocol.OpcodeMSG_RAID_READY_CHECK) && state.authed && !hookBlocked {
				if !state.handleReadyCheck(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_RAID_READY_CHECK_FINISHED) && state.authed && !hookBlocked {
				if !state.handleRaidReadyCheckFinished(ctx, payload) {
					return
				}
			}
			// CMSG_INITIATE_TRADE, CMSG_BEGIN_TRADE, CMSG_ACCEPT_TRADE,
			// CMSG_UNACCEPT_TRADE, CMSG_SET_TRADE_ITEM,
			// CMSG_CLEAR_TRADE_ITEM and CMSG_SET_TRADE_GOLD are
			// STATUS_LOGGEDIN (Opcodes.cpp:409-418) and
			// PROCESS_THREADUNSAFE, so the session update
			// (WorldSessionFilter) drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them. Initiate is answered, not
			// started, at expiry: Go's handler replicates the C++
			// gate order (stunned, TradeHandler.cpp:606-610, then
			// isLogingOut, :613-616), so the drain sends
			// TRADE_STATUS_YOU_STUNNED or TRADE_STATUS_YOU_LOGOUT
			// and creates no trade. Begin sends TRADE_STATUS_OPEN_WINDOW
			// to the trader first, then to self (:567-568); set-item,
			// clear-item and set-gold send the extended window
			// updates; unaccept clears only the sender's accepted
			// flag and sends TRADE_STATUS_BACK_TO_TRADE to the partner
			// alone (:552-558) — none of which the logout's
			// cancelTrade(false) reproduces (it sends only
			// TRADE_CANCELED to the partner, Player.cpp:471). Accept
			// is the sharpest arm: it can execute the trade outright
			// (TradeHandler.cpp:364-392), moving items and money the
			// logout save would never move. CMSG_CANCEL_TRADE rides
			// with the family: it is STATUS_LOGGEDIN_OR_RECENTLY_LOGGOUT
			// (Opcodes.cpp:415), whose arm (WorldSession.cpp:338-356)
			// calls the handler without an IsInWorld gate, so the
			// drain runs it before ShouldLogOut too — and its
			// sendback arm (TradeCancel(true), TradeHandler.cpp:583-588)
			// answers TRADE_CANCELED to the cancelling client as well
			// as the partner, which the logout's sendback=false teardown
			// does not. After logout the C++ handler is a no-op (null
			// _player guard), so no post-logout path is owed here.
			// CMSG_BUSY_TRADE and CMSG_IGNORE_TRADE need no leg: their
			// C++ handlers are debug-log no-ops (TradeHandler.cpp:63-73),
			// and Go's normal path likewise runs no handler for them.
			// No trade arm clears logoutAt (trade.go only reads it for
			// the initiate gates), so dispatch them here like the
			// group leg, then fall through to the expiry logout below;
			// all eight handlers return true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_INITIATE_TRADE) && state.authed && !hookBlocked {
				if !state.handleInitiateTrade(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_BEGIN_TRADE) && state.authed && !hookBlocked {
				if !state.handleBeginTrade(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ACCEPT_TRADE) && state.authed && !hookBlocked {
				if !state.handleAcceptTrade(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_UNACCEPT_TRADE) && state.authed && !hookBlocked {
				if !state.handleUnacceptTrade(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_TRADE_ITEM) && state.authed && !hookBlocked {
				if !state.handleSetTradeItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CLEAR_TRADE_ITEM) && state.authed && !hookBlocked {
				if !state.handleClearTradeItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_TRADE_GOLD) && state.authed && !hookBlocked {
				if !state.handleSetTradeGold(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CANCEL_TRADE) && state.authed && !hookBlocked {
				if !state.handleCancelTrade(ctx) {
					return
				}
			}
			// CMSG_SET_FACTION_ATWAR, CMSG_SET_FACTION_CHEAT,
			// CMSG_SET_FACTION_INACTIVE and CMSG_SET_WATCHED_FACTION
			// are STATUS_LOGGEDIN (Opcodes.cpp:424-425, 922-923) and
			// PROCESS_THREADUNSAFE, so the session update
			// (WorldSessionFilter) drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them. At-war and inactive only set
			// needSend/needSave in C++ (ReputationMgr.cpp:493, 522),
			// and the logout SaveToDB persists the needSave flags — but
			// only because the drain ran the handler first; Go's
			// logout save writes no character_reputation rows at all
			// (savePlayerState persists the characters row only), so a
			// dropped toggle is lost outright, and Go's handler also
			// sends the SMSG_SET_FACTION_STANDING the drain would have
			// flushed, ahead of SMSG_LOGOUT_COMPLETE. The cheat handler
			// is SendState(nullptr) alone (CharacterHandler.cpp:1043):
			// it flushes whatever needSend standings are pending (empty
			// in Go's eager-flush model, but the drain runs it, so the
			// leg runs it too) and resets _sendFactionIncreased, which
			// has no Go counterpart. Watched-faction sets
			// PLAYER_FIELD_WATCHED_FACTION_INDEX (CharacterHandler
			// .cpp:1077-1083); Go's handler sends the values update and
			// the logout save then persists the new watched faction
			// into the characters row — a drop loses the packet and
			// saves the old value instead. None of the four arms clears
			// logoutAt, so dispatch them here like the trade leg, then
			// fall through to the expiry logout below; all four
			// handlers return true on every path, so the write-failure
			// arm never fires. CMSG_RESET_FACTION_CHEAT needs no leg:
			// it is STATUS_NEVER with Handle_NULL (Opcodes.cpp:772).
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_FACTION_ATWAR) && state.authed && !hookBlocked {
				if !state.handleSetFactionAtWar(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_FACTION_CHEAT) && state.authed && !hookBlocked {
				if !state.handleSetFactionCheat(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_FACTION_INACTIVE) && state.authed && !hookBlocked {
				if !state.handleSetFactionInactive(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_WATCHED_FACTION) && state.authed && !hookBlocked {
				if !state.handleSetWatchedFaction(payload) {
					return
				}
			}
			// CMSG_SET_ACTION_BUTTON is STATUS_LOGGEDIN
			// (Opcodes.cpp:428) and PROCESS_THREADUNSAFE, so the
			// session update (WorldSessionFilter) drains it before
			// the ShouldLogOut check (WorldSession.cpp:302-472) —
			// and the expiry logout does NOT subsume it. The C++
			// handler sends no packet; its whole effect is state the
			// logout save then persists: nonzero data adds or
			// changes the button (Player.cpp:6416-6430, NEW or
			// CHANGED for _SaveActions, :19841+), zero data removes
			// it (NEW erased at once, saved buttons marked DELETED
			// for _SaveActions, :6432-6445), and invalid data is
			// dropped by IsActionButtonDataValid (:6362-6414). Go's
			// handler writes the same character_action row eagerly
			// (upsert or delete by button+spec) and updates the
			// in-memory Actions, while the logout save writes no
			// character_action rows at all — so a dropped set or
			// clear is lost outright at next login, and a dropped
			// invalid payload is the only arm where dispatch-or-drop
			// is identical (both drop it). The arm clears no
			// logoutAt, so dispatch it here like the faction leg,
			// then fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_ACTION_BUTTON) && state.authed && !hookBlocked {
				if !state.handleSetActionButton(ctx, payload) {
					return
				}
			}
			// CMSG_DELETEEQUIPMENT_SET is STATUS_LOGGEDIN
			// (Opcodes.cpp:449) and PROCESS_THREADUNSAFE, so the
			// session update (WorldSessionFilter) drains it before
			// the ShouldLogOut check (WorldSession.cpp:302-472) —
			// and the expiry logout does NOT subsume it. The C++
			// handler only marks the set DELETED in memory
			// (Player.cpp:26098-26110); the row leaves the DB via
			// _SaveEquipmentSets at logout save (:26027, :19811).
			// Go's handler DELETEs the character_equipmentsets row
			// eagerly, while the logout save writes no
			// equipmentsets rows at all — so a dropped delete is
			// lost outright at next login, like the action-button
			// leg. No packet is sent on any arm, and the arm
			// clears no logoutAt, so dispatch it here like the
			// action-button leg, then fall through to the expiry
			// logout below; the handler returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_DELETEEQUIPMENT_SET) && state.authed && !hookBlocked {
				if !state.handleEquipmentSetDelete(ctx, payload) {
					return
				}
			}
			// CMSG_INSTANCE_LOCK_RESPONSE is STATUS_LOGGEDIN
			// (Opcodes.cpp:450) and PROCESS_THREADUNSAFE, so the
			// session update (WorldSessionFilter) drains it before
			// the ShouldLogOut check (WorldSession.cpp:302-472) —
			// and the expiry logout does NOT subsume it whole.
			// The C++ handler (MiscHandler.cpp:1525-1543) answers
			// a pending bind: accept binds the instance
			// (BindToInstance, Player.cpp:19187-19201:
			// SMSG_INSTANCE_SAVE_CREATED, character_instance row,
			// calendar raid lockout), decline repops at the
			// graveyard, and either way clears the pending bind.
			// Go's completeLogout already mirrors the logout
			// leg (WorldSession.cpp:529-532: repop + clear), so a
			// dropped decline is identical — but a dropped accept
			// loses the bind outright, and the logout's repop leg
			// would answer the pending bind as a decline instead.
			// Go's handler takes (and clears) the pending bind up
			// front, so the logout leg below cannot double-fire
			// after a dispatch. The no-pending arm is log-only in
			// C++ and a silent true in Go — same observable. No
			// arm clears logoutAt, so dispatch it here like the
			// equipment-set leg, then fall through to the expiry
			// logout below; the handler returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_INSTANCE_LOCK_RESPONSE) && state.authed && !hookBlocked {
				if !state.handleInstanceLockResponse(ctx, payload) {
					return
				}
			}
			// CMSG_ATTACK_SWING / CMSG_ATTACK_STOP are
			// STATUS_LOGGEDIN (Opcodes.cpp:452-453) and
			// PROCESS_INPLACE, so the session update
			// (WorldSessionFilter::Process returns true for
			// INPLACE, WorldSession.cpp:92-104) drains them before
			// the ShouldLogOut check (:302-472) — and the expiry
			// logout does NOT subsume them whole. Neither handler
			// nor Unit::Attack gates on the countdown's root/stun,
			// so a swing read past logoutAt starts melee in the
			// drain: SMSG_ATTACK_START to self and the visible
			// set (CombatHandler.cpp:29-61, Unit.cpp:5650+). The
			// expiry logout then stops it (CleanupBeforeRemove-
			// FromMap -> CombatStop -> AttackStop, Unit.cpp:5809+:
			// SMSG_ATTACK_STOP to the set), and no swing lands —
			// the player leaves the map before the next combat
			// tick, and Go's stopPlayerCombat clears attackTarget
			// the same way. Dispatch reproduces the C++
			// START-then-STOP sequence; dropping it loses both
			// packets and the reject arms' SMSG_ATTACK_STOP
			// answers. A stop read past logoutAt sends
			// SMSG_ATTACK_STOP and cancels the next-swing spell
			// when attacking (Unit.cpp:5763-5786), and is a silent
			// no-op when not — Go mirrors both. Neither arm
			// clears logoutAt, so dispatch them here like the
			// instance-lock leg, then fall through to the expiry
			// logout below; the write-failure arms mirror the
			// normal arms (a failed SMSG_ATTACK_STOP write
			// returns false, and the deferred logout follows).
			if header.Opcode == uint32(protocol.OpcodeCMSG_ATTACK_SWING) && state.authed && !hookBlocked {
				if !state.handleAttackSwing(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ATTACK_STOP) && state.authed && !hookBlocked {
				if !state.handleAttackStop() {
					return
				}
			}
			// CMSG_REPOP_REQUEST, CMSG_RESURRECT_RESPONSE and CMSG_LOOT
			// are STATUS_LOGGEDIN (Opcodes.cpp:477, 479-480) and
			// PROCESS_THREADUNSAFE, so the session update
			// (WorldSessionFilter) drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them whole. Repop: the handler's
			// alive/ghost/prevent-resurrection guards return silently
			// in both C++ (MiscHandler.cpp:61-67) and Go, but a live
			// arm fires the OnRepop hook, dismisses the pet with
			// PET_SAVE_NOT_IN_SLOT, and converts to ghost at the
			// graveyard; the logout leg (WorldSession.cpp:514-520)
			// reproduces only the ghost+graveyard end state, and only
			// while its deathTimer gate holds — it never fires the
			// hook and it dismisses the pet as current instead. After
			// a dispatch the logout dead leg cannot double-fire: the
			// ghost flag is set and repopAtGraveyard clears the death
			// timer. Resurrect-response: the accept arm resurrects
			// the player alive at the caster's location with bones
			// (MiscHandler.cpp:609-628) before the logout save, so a
			// drop saves a dead player at the corpse instead; the
			// reject arm only clears request data the logout discards
			// anyway, but the leg dispatches the handler wholesale
			// like the sibling legs. Loot: the cheat gates (dead
			// player, non-creature/vehicle GUID, LootHandler.cpp:229)
			// are silent in both, but a live arm opens the window
			// (SMSG_LOOT_RESPONSE, group looter broadcast, lazy fill)
			// ahead of SMSG_LOGOUT_COMPLETE, and the logout's
			// releaseActiveLoot then mirrors C++ DoLootRelease at
			// logout start — dispatch reproduces the open-then-release
			// sequence, dropping it loses both packets. The
			// interrupt-cast arm is subsumed by the logout's
			// stopSpellLifecycle, but not the window. None of the
			// three arms clears logoutAt, so dispatch them here like
			// the attack leg, then fall through to the expiry logout
			// below; repop and resurrect return true on every path,
			// and loot returns false only on a failed response/error
			// write, mirroring the normal arm (deferred logout
			// follows).
			if header.Opcode == uint32(protocol.OpcodeCMSG_REPOP_REQUEST) && state.authed && !hookBlocked {
				if !state.handleRepopRequest(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_RESURRECT_RESPONSE) && state.authed && !hookBlocked {
				if !state.handleResurrectResponse(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LOOT) && state.authed && !hookBlocked {
				if !state.handleLoot(ctx, payload) {
					return
				}
			}
			// CMSG_LOOT_MONEY and CMSG_LOOT_RELEASE are STATUS_LOGGEDIN
			// (Opcodes.cpp:481-482) and PROCESS_THREADUNSAFE, so the
			// session update (WorldSessionFilter) drains them before
			// the ShouldLogOut check (WorldSession.cpp:302-472) — and
			// the expiry logout does NOT subsume them. Loot-money: the
			// take moves gold (characters money rows for the looter
			// and every near group member on the split arm,
			// LootHandler.cpp:160-195), sends SMSG_LOOT_MONEY_NOTIFY
			// and the LOOT_MONEY achievement, broadcasts
			// SMSG_LOOT_CLEAR_MONEY to viewers, removes the stored
			// container money row, and releases a fully-looted item
			// container — none of which the logout save reproduces
			// (it writes the player's unmoved money, touches no group
			// member, and its releaseActiveLoot clears a corpse's
			// loot only when fully looted, which gold != 0 blocks).
			// Loot-release: the logout's releaseActiveLoot is the
			// packet-less twin of DoLootRelease — it runs the GUID
			// clear, the looting-flag strip and the fully-looted
			// cleanup, but it never sends SMSG_LOOT_RELEASE_RESPONSE,
			// never runs the GameObject arm (door use, fishing-hole
			// use-count, chest despawn/ready), never broadcasts the
			// round-robin SendLooter on the not-fully-looted arm,
			// and never sends the force dynflag update — a dropped
			// release loses all four ahead of SMSG_LOGOUT_COMPLETE.
			// The GUID-mismatch arm is silent in both (C++ only calls
			// DoLootRelease when the packet GUID equals the stored
			// loot GUID, LootHandler.cpp:250-254), so dispatching the
			// handler wholesale is identical there. Neither arm
			// clears logoutAt, so dispatch them here like the loot
			// leg, then fall through to the expiry logout below;
			// money returns false only on a failed loot-error write,
			// release returns true on every path.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LOOT_MONEY) && state.authed && !hookBlocked {
				if !state.handleLootMoney(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LOOT_RELEASE) && state.authed && !hookBlocked {
				if !state.handleLootRelease(payload) {
					return
				}
			}
			// CMSG_DUEL_ACCEPTED and CMSG_DUEL_CANCELLED are
			// STATUS_LOGGEDIN (Opcodes.cpp:495-496) and
			// PROCESS_THREADUNSAFE, so the session update
			// (WorldSessionFilter) drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them. Accept: the countdown packets
			// (SMSG_DUEL_COUNTDOWN to both duelists,
			// DuelHandler.cpp:44-51) and the COUNTDOWN state are live
			// effects the logout never sends, and the 3s start timer
			// it arms is neutralized on the logging-out side by the
			// logout's nil player guard while the partner side is
			// closed by the logout's DuelComplete below. Cancel: the
			// surrender arm (combat stop on both, 7267 beg cast,
			// DuelComplete(DUEL_WON)) and the challenge arm
			// (DuelComplete(DUEL_INTERRUPTED)) both send
			// SMSG_DUEL_COMPLETE to both duelists and clear the duel
			// state, which the logout's DuelComplete would only
			// repeat as a no-op. Neither arm clears logoutAt, so
			// dispatch them here like the loot legs, then fall
			// through to the expiry logout below; both handlers
			// return true on every path.
			if header.Opcode == uint32(protocol.OpcodeCMSG_DUEL_ACCEPTED) && state.authed && !hookBlocked {
				if !state.handleDuelAccepted(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_DUEL_CANCELLED) && state.authed && !hookBlocked {
				if !state.handleDuelCancelled(ctx, payload) {
					return
				}
			}
			// CMSG_MOUNTSPECIAL_ANIM, CMSG_PET_SET_ACTION,
			// CMSG_PET_ACTION, CMSG_PET_ABANDON and CMSG_PET_RENAME are
			// STATUS_LOGGEDIN (Opcodes.cpp:500, 503-506) and
			// PROCESS_THREADUNSAFE, so the session update
			// (WorldSessionFilter) drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them. Mount-special: a pure broadcast
			// (SMSG_MOUNTSPECIAL_ANIM to the visible set,
			// MovementHandler.cpp:545-551, no state, no DB write) that
			// the logout never sends. Set-action: the handler rewrites
			// the character_pet abdata string and the pet_spell active
			// flags (PetHandler.cpp:460-577) plus the live autocast
			// list, while the logout's unsummon-as-current save
			// (pet_save.go savePetState) rewrites only slot, level,
			// health, mana, happiness, exp, Reactstate and savetime —
			// a drop loses the bar change and the autocast toggles
			// outright. Pet-action: stay/follow/attack commands,
			// reaction changes and real spell casts (SPELL_GO,
			// damage, cooldowns, PetHandler.cpp:58-259) plus the
			// COMMAND_ABANDON arm (hunter-pet delete, summoned-pet
			// unsummon, charmed-creature release, :242-256) — the
			// logout only unsummons the pet as current and stops
			// combat, so a drop loses every live effect; the
			// silent arms (unknown/non-owned/dead pet, pacified
			// owner, invalid target) are identical either way, so
			// the leg dispatches the handler wholesale like the
			// sibling legs. Abandon: the handler drains 50000
			// happiness and deletes the character_pet row
			// (PetHandler.cpp:675-691), while the logout unsummons
			// the same pet as current — a drop resurrects the
			// abandoned pet at next login. Rename: the handler
			// UPDATEs the character_pet name/renamed columns and
			// the declined-name rows and broadcasts the new
			// PET_NAME_TIMESTAMP (PetHandler.cpp:585-672); the
			// logout save rewrites savetime but never name or
			// renamed, so a drop loses the rename (and the
			// SMSG_PET_NAME_INVALID replies on the reject arms).
			// None of the five arms clears logoutAt, so dispatch
			// them here like the duel leg, then fall through to
			// the expiry logout below; all five handlers return
			// true on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_MOUNTSPECIAL_ANIM) && state.authed && !hookBlocked {
				if !state.handleMountSpecialAnim(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_SET_ACTION) && state.authed && !hookBlocked {
				if !state.handlePetSetAction(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_ACTION) && state.authed && !hookBlocked {
				if !state.handlePetAction(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_ABANDON) && state.authed && !hookBlocked {
				if !state.handlePetAbandon(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_RENAME) && state.authed && !hookBlocked {
				if !state.handlePetRename(ctx, payload) {
					return
				}
			}
			// CMSG_QUESTGIVER_QUERY_QUEST, CMSG_QUESTGIVER_QUEST_AUTOLAUNCH,
			// CMSG_QUESTGIVER_ACCEPT_QUEST, CMSG_QUESTGIVER_COMPLETE_QUEST,
			// CMSG_QUESTGIVER_REQUEST_REWARD, CMSG_QUESTGIVER_CHOOSE_REWARD and
			// CMSG_QUESTGIVER_CANCEL are STATUS_LOGGEDIN (Opcodes.cpp:521-531)
			// and PROCESS_INPLACE, so the session update
			// (WorldSessionFilter::Process returns true for INPLACE,
			// WorldSession.cpp:92-104) drains them before the ShouldLogOut
			// check (:302-472) — and the expiry logout does NOT subsume
			// them. Query-quest: the details/invalid/close-gossip packets,
			// plus the auto-accept add (QuestHandler.cpp:233-271). Accept:
			// the quest add with its party-accept broadcasts, close-gossip
			// and src-spell cast (:115-231); a drop leaves the quest
			// unaccepted at next login, since the logout save writes no
			// quest-log rows. Complete-quest: the request-items/offer
			// dialog packets and the Alterac Valley HandleQuestComplete
			// arm (:511-556) — it changes no quest state itself, so the
			// dialog packets are the whole effect. Request-reward: the
			// INCOMPLETE->COMPLETE transition plus the offer dialog
			// (:371-395). Choose-reward: the reward grant (items, money,
			// XP, reputation), the next-quest details, the menu clear and
			// the giver AI OnQuestReward (:275-369). Cancel: the
			// close-gossip packet (:397-402), which the logout never
			// sends. Autolaunch: C++ only debug-logs (:558-561), so the
			// leg mirrors the normal arm's debug log. The countdown's
			// root/stun does not move the player, so the
			// CanInteractWithQuestGiver gates still pass as in the C++
			// drain. None of the seven arms clears logoutAt, so dispatch
			// them here like the pet leg, then fall through to the
			// expiry logout below; the handlers return false only on a
			// failed response write, mirroring the normal arms (deferred
			// logout follows), except autolaunch, which never fails.
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_QUERY_QUEST) && state.authed && !hookBlocked {
				if !state.handleQuestgiverQueryQuest(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_QUEST_AUTOLAUNCH) && state.authed && !hookBlocked {
				state.debug("quest autolaunch received", "account", state.accountName, "size", len(payload))
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_ACCEPT_QUEST) && state.authed && !hookBlocked {
				if !state.handleQuestgiverAcceptQuest(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_COMPLETE_QUEST) && state.authed && !hookBlocked {
				if !state.handleQuestgiverCompleteQuest(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_REQUEST_REWARD) && state.authed && !hookBlocked {
				if !state.handleQuestgiverRequestReward(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_CHOOSE_REWARD) && state.authed && !hookBlocked {
				if !state.handleQuestgiverChooseReward(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_CANCEL) && state.authed && !hookBlocked {
				if !state.handleQuestgiverCancel() {
					return
				}
			}
			// CMSG_QUESTLOG_SWAP_QUEST / CMSG_QUESTLOG_REMOVE_QUEST are
			// STATUS_LOGGEDIN, PROCESS_INPLACE (Opcodes.cpp:534-535) and
			// CMSG_QUEST_CONFIRM_ACCEPT / CMSG_PUSHQUESTTOPARTY are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:542, 544),
			// so the session update (WorldSessionFilter::Process returns
			// true for INPLACE and takes the ProcessUnsafe branch for
			// THREADUNSAFE, WorldSession.cpp:92-104) drains them before
			// the ShouldLogOut check (:302-472) — and the expiry logout
			// does NOT subsume them. Swap: the slot exchange plus the
			// two values-update packets (QuestHandler.cpp:404-415); the
			// logout save writes no quest-log rows, so a drop loses the
			// packets. Remove: the abandon — source-item take gate,
			// timed-quest removal, PvP re-arm, queststatus row deletes,
			// item destruction, abandon/status-change hooks and the
			// QUEST_ABANDONED criteria (:417-472); the logout save never
			// abandons a quest. Confirm-accept: the party-share add with
			// its src-spell cast (:474-509); a drop leaves the shared
			// quest unaccepted, since the logout discards the sharing
			// info without adding the quest. Push: the per-member share
			// prompts, response packets and auto-accept add (:563-644);
			// the logout sends none of them. None of the four arms
			// clears logoutAt, so dispatch them here like the questgiver
			// leg, then fall through to the expiry logout below; swap,
			// remove and push return true on every path, and
			// confirm-accept returns false only on a failed invalid-packet
			// write, mirroring the normal arms (deferred logout follows).
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTLOG_SWAP_QUEST) && state.authed && !hookBlocked {
				if !state.handleQuestlogSwapQuest(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTLOG_REMOVE_QUEST) && state.authed && !hookBlocked {
				if !state.handleQuestLogRemoveQuest(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUEST_CONFIRM_ACCEPT) && state.authed && !hookBlocked {
				if !state.handleQuestConfirmAccept(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PUSHQUESTTOPARTY) && state.authed && !hookBlocked {
				if !state.handlePushQuestToParty(ctx, payload) {
					return
				}
			}
			// CMSG_LIST_INVENTORY / CMSG_SELL_ITEM / CMSG_BUY_ITEM /
			// CMSG_BUY_ITEM_IN_SLOT are STATUS_LOGGEDIN, PROCESS_INPLACE
			// (Opcodes.cpp:545, 547, 549-550), so the session update
			// (WorldSessionFilter::Process returns true for INPLACE,
			// WorldSession.cpp:92-104) drains them before the
			// ShouldLogOut check (:302-472) — and the expiry logout
			// does NOT subsume them. List: the dead-player arm is
			// silent in both, but a live arm sends SMSG_LIST_INVENTORY
			// (or the no-inventory / cant-find-vendor error) and
			// strips a faked death (ItemHandler.cpp:597-627), and C++
			// also pauses the vendor and resets its home (:626-627);
			// the logout sends no list and never touches the vendor.
			// Sell: the vendor/ownership/bag/looted/refundable gates
			// answer SMSG_SELL_ITEM errors (:372-487), and a live arm
			// moves the item to a buyback slot, credits the money and
			// fires the MONEY_FROM_VENDORS criteria; the logout save
			// persists the pre-sell money and inventory, so a drop
			// loses the sale outright. Buy / buy-in-slot: the slot,
			// template, class, faction, interact, condition, stock,
			// reputation, extended-cost and money gates answer
			// buy/equip errors (Player.cpp:21904-22110), and a live arm
			// deducts money, stores or equips the item and decrements
			// limited stock; the logout save persists the pre-buy
			// state, so a drop loses the purchase outright. The
			// interact gate (Player.cpp:2314-2358) checks in-world,
			// flight, death, flags, charmer, reaction and distance —
			// never stunned or rooted — so the countdown's root/stun
			// does not block a vendor the player already stands at.
			// None of the four arms clears logoutAt, so dispatch them
			// here like the questlog leg, then fall through to the
			// expiry logout below; all four Go handlers return true
			// on every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LIST_INVENTORY) && state.authed && !hookBlocked {
				if !state.handleListInventory(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SELL_ITEM) && state.authed && !hookBlocked {
				if !state.handleSellItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_BUY_ITEM) && state.authed && !hookBlocked {
				if !state.handleBuyItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_BUY_ITEM_IN_SLOT) && state.authed && !hookBlocked {
				if !state.handleBuyItemInSlot(ctx, payload) {
					return
				}
			}
			// CMSG_TAXINODE_STATUS_QUERY / CMSG_TAXIQUERYAVAILABLENODES /
			// CMSG_ACTIVATETAXI are STATUS_LOGGEDIN (Opcodes.cpp:557,
			// 559-560) but PROCESS_THREADSAFE, so the session-update drain
			// does NOT run them: WorldSessionFilter::Process
			// (WorldSession.cpp:92-104) yields a threadsafe packet only for
			// a player not in world, and the ShouldLogOut check runs in that
			// same session update (WorldSession.cpp:472-473) BEFORE
			// World::Update reaches sMapMgr->Update (World.cpp:2418, 2462),
			// where MapSessionFilter would have run them. A taxi packet read
			// past logoutAt therefore never gets its SMSG_TAXINODE_STATUS,
			// SMSG_SHOWTAXINODES, or flight start in C++: the expiry logout
			// fires first, and the queued packet is then deleted unhandled
			// by the STATUS_LOGGEDIN arm (no player, or player no longer in
			// world). The drop stands - dispatching any of the three here
			// would answer a query or start a flight C++ never answers or
			// starts - so the taxi trio is deliberately NOT dispatched
			// below, like WHO. TAXICLEARALLNODES / TAXIENABLEALLNODES /
			// TAXISHOWNODES need no leg either: STATUS_NEVER Handle_NULL
			// (Opcodes.cpp:553-555).
			// CMSG_TRAINER_LIST / CMSG_TRAINER_BUY_SPELL /
			// CMSG_BINDER_ACTIVATE / CMSG_BANKER_ACTIVATE /
			// CMSG_BUY_BANK_SLOT are STATUS_LOGGEDIN, PROCESS_INPLACE
			// (Opcodes.cpp:563, 565, 568, 570, 572), so the session update
			// (WorldSessionFilter::Process returns true for INPLACE,
			// WorldSession.cpp:92-104) drains them before the ShouldLogOut
			// check (:302-472) - and the expiry logout does NOT subsume
			// them. List: a live arm sends SMSG_TRAINER_LIST and strips a
			// faked death (NPCHandler.cpp:105-122); the logout sends no
			// list. Buy: a live arm deducts the discounted money, learns
			// the spell, and answers SMSG_TRAINER_BUY_SUCCEEDED / FAILED
			// (NPCHandler.cpp:125-148, Trainer::TeachSpell); the logout
			// save persists the pre-buy money and spell list, so a drop
			// loses the purchase outright. Binder: a live arm sets the
			// homebind and sends the bind-point, bound, and buy-succeeded
			// packets (NPCHandler.cpp:247-286); the logout sends none of
			// them and its save writes the pre-bind homebind. Banker: a
			// live arm latches the banker GUID and sends SMSG_SHOW_BANK
			// (BankHandler.cpp:46-57); the logout never shows the bank.
			// Buy-bank-slot: a live arm deducts the money, increments the
			// slot count, and answers SMSG_BUY_BANK_SLOT_RESULT plus the
			// BUY_BANK_SLOT criteria (BankHandler.cpp:138-181); Go's
			// handler UPDATEs money and bankSlots eagerly, so a drop saves
			// the pre-buy values. The interact gate (Player.cpp:2314-2358)
			// checks in-world, flight, death, flags, charmer, reaction
			// and distance - never stunned or rooted - so the countdown's
			// root/stun does not block an NPC the player already stands
			// at. None of the five arms clears logoutAt, so dispatch them
			// here like the vendor leg, then fall through to the expiry
			// logout below; banker-activate returns false only on a
			// failed SMSG_SHOW_BANK write (deferred logout follows), and
			// the other four return true on every path, so the
			// write-failure arm never fires for them.
			if header.Opcode == uint32(protocol.OpcodeCMSG_TRAINER_LIST) && state.authed && !hookBlocked {
				if !state.handleTrainerList(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_TRAINER_BUY_SPELL) && state.authed && !hookBlocked {
				if !state.handleTrainerBuySpell(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_BINDER_ACTIVATE) && state.authed && !hookBlocked {
				if !state.handleBinderActivate(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_BANKER_ACTIVATE) && state.authed && !hookBlocked {
				if !state.handleBankerActivate(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_BUY_BANK_SLOT) && state.authed && !hookBlocked {
				if !state.handleBuyBankSlot(ctx, payload) {
					return
				}
			}
			// CMSG_PETITION_SHOWLIST / CMSG_PETITION_BUY /
			// CMSG_PETITION_SHOW_SIGNATURES / CMSG_PETITION_SIGN /
			// MSG_PETITION_DECLINE / CMSG_OFFER_PETITION /
			// CMSG_TURN_IN_PETITION / CMSG_PETITION_QUERY are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:574,
			// 576-577, 579, 581-583, 585), so the session update
			// (WorldSessionFilter::Process returns true for
			// THREADUNSAFE, WorldSession.cpp:92-104) drains them
			// before the ShouldLogOut check (:302-472) - and the
			// expiry logout does NOT subsume them. Show-list: a live
			// arm sends SMSG_PETITION_SHOWLIST via the petitioner
			// interact gate (PetitionsHandler.cpp:743-803); the
			// logout sends no list. Buy: a live arm deducts the
			// money, mints the charter item, strips a faked death,
			// and writes the petition row (:48-218); Go's handler
			// writes the petition row eagerly, so a drop saves the
			// pre-buy money and inventory. Show-signatures: a live
			// arm sends SMSG_PETITION_SHOW_SIGNATURES (:220-260);
			// the logout sends none. Sign: a live arm INSERTs the
			// signature row and sends SMSG_PETITION_SIGN_RESULTS to
			// the signer and the online owner (:383-491); the logout
			// signs nothing. Decline: a live arm forwards
			// MSG_PETITION_DECLINE to the online owner (:493-512);
			// the logout sends none. Offer: a live arm sends the
			// show-signatures packet to the offered player
			// (:514-587); the logout sends none. Turn-in: a live
			// arm destroys the charter, creates the guild or arena
			// team from the signatures, removes the petition, and
			// answers SMSG_TURN_IN_PETITION_RESULTS (:589-741); the
			// logout save persists the pre-turn-in charter and no
			// guild or team, so a drop loses the creation outright.
			// Query: a live arm sends SMSG_PETITION_QUERY_RESPONSE
			// (:261-320); the logout sends none. The interact gate
			// (Player.cpp:2314-2358) checks in-world, flight,
			// death, flags, charmer, reaction and distance - never
			// stunned or rooted - so the countdown's root/stun does
			// not block a petitioner the player already stands at.
			// None of the eight arms clears logoutAt, so dispatch
			// them here like the banker leg, then fall through to
			// the expiry logout below; all eight handlers return
			// true on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_PETITION_SHOWLIST) && state.authed && !hookBlocked {
				if !state.handlePetitionShowList(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PETITION_BUY) && state.authed && !hookBlocked {
				if !state.handlePetitionBuy(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PETITION_SHOW_SIGNATURES) && state.authed && !hookBlocked {
				if !state.handlePetitionShowSignatures(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PETITION_SIGN) && state.authed && !hookBlocked {
				if !state.handlePetitionSign(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_PETITION_DECLINE) && state.authed && !hookBlocked {
				if !state.handlePetitionDecline(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_OFFER_PETITION) && state.authed && !hookBlocked {
				if !state.handleOfferPetition(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_TURN_IN_PETITION) && state.authed && !hookBlocked {
				if !state.handleTurnInPetition(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PETITION_QUERY) && state.authed && !hookBlocked {
				if !state.handlePetitionQuery(ctx, payload) {
					return
				}
			}
			// CMSG_BUG / CMSG_RECLAIM_CORPSE / CMSG_WRAP_ITEM /
			// MSG_MINIMAP_PING are STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:589, 597-598, 600),
			// so the session update (WorldSessionFilter::Process
			// returns true for THREADUNSAFE, WorldSession.cpp:92-104)
			// drains them before the ShouldLogOut check (:302-472)
			// - and the expiry logout does NOT subsume them. Bug: a
			// live arm debug-logs and INSERTs the bugreport row
			// (MiscHandler.cpp:551-574); the logout inserts no
			// report. Reclaim: a live arm resurrects a ghost in
			// range of its corpse after the reclaim delay and spawns
			// bones (:576-603); the logout saves the dead/ghost
			// state, so a drop saves a dead player at the corpse.
			// The alive/arena/unreleased/no-corpse/delay/range gates
			// are silent in both. Wrap: a live arm consumes the
			// wrapper, remaps the item entry, sets the giftcreator
			// and WRAPPED flag, and REPLACEs the character_gifts row
			// (ItemHandler.cpp:836-945); Go's handler writes those
			// rows eagerly while the logout save writes no item
			// rows, so a drop loses the wrap outright. Minimap ping:
			// a live arm broadcasts MSG_MINIMAP_PING to the group
			// minus self (GroupHandler.cpp:496-522); the logout
			// sends none, and the no-group arm is silent in both.
			// None of the four arms clears logoutAt, so dispatch
			// them here like the petition leg, then fall through to
			// the expiry logout below; all four handlers return
			// true on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BUG) && state.authed && !hookBlocked {
				if !state.handleBug(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_RECLAIM_CORPSE) && state.authed && !hookBlocked {
				if !state.handleReclaimCorpse(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_WRAP_ITEM) && state.authed && !hookBlocked {
				if !state.handleWrapItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_MINIMAP_PING) && state.authed && !hookBlocked {
				if !state.handleMinimapPing(ctx, payload) {
					return
				}
			}
			// CMSG_SET_SHEATHED / CMSG_QUEST_POI_QUERY are
			// STATUS_LOGGEDIN, PROCESS_INPLACE (Opcodes.cpp:610,
			// 612), so the session update (WorldSessionFilter::
			// Process returns true for INPLACE, WorldSession.cpp:
			// 92-104) drains them before the ShouldLogOut check
			// (:302-472) - and the expiry logout does NOT subsume
			// them. Sheathed: a live arm sets the sheath byte and
			// the three virtual-item slots (CombatHandler.cpp:
			// 69-78, Player::SetSheath) and Go sends the values
			// update; the logout save writes no sheath column,
			// so a drop loses the packet outright, and the
			// out-of-range arm is log-only in C++ and a silent
			// drop in Go. Quest POI: a live arm answers
			// SMSG_QUEST_POI_QUERY_RESPONSE (QueryHandler.cpp:
			// 332-363); the logout sends none, and the
			// over-count arm is silent in both. None of the two
			// arms clears logoutAt, so dispatch them here like
			// the minimap-ping leg, then fall through to the
			// expiry logout below; both handlers return true on
			// every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_SHEATHED) && state.authed && !hookBlocked {
				if !state.handleSetSheathed(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUEST_POI_QUERY) && state.authed && !hookBlocked {
				if !state.handleQuestPoiQuery(ctx, payload) {
					return
				}
			}
			// CMSG_PET_CAST_SPELL / MSG_SAVE_GUILD_EMBLEM /
			// MSG_TABARDVENDOR_ACTIVATE are STATUS_LOGGEDIN,
			// PROCESS_INPLACE / PROCESS_THREADUNSAFE / PROCESS_
			// INPLACE (Opcodes.cpp:627-629), so the session
			// update drains them before the ShouldLogOut check
			// (WorldSession.cpp:302-472) - and the expiry logout
			// does NOT subsume them. Pet cast: a live arm casts
			// the pet or charmed unit's spell (PetHandler.cpp:
			// 744-797); the logout teardown stops the player's
			// own spell lifecycle, not a pet cast already
			// started, and the silent arms (no pet/charmed unit,
			// unknown or passive or unlearned spell) are
			// identical either way. Guild emblem: a live arm
			// deducts the 10g price, UPDATEs the guild emblem
			// rows, and answers SUCCESS plus the guild query
			// (GuildHandler.cpp:205-228, Guild.cpp:1341-1357);
			// Go's handler writes those rows eagerly while the
			// logout save writes no guild rows, so a drop loses
			// the emblem change outright. Tabard vendor: a live
			// arm strips a faked death and answers
			// MSG_TABARDVENDOR_ACTIVATE (NPCHandler.cpp:58-72);
			// the logout sends none. The interact gate
			// (Player.cpp:2314-2358) checks in-world, flight,
			// death, flags, charmer, reaction and distance -
			// never stunned or rooted - so the countdown's
			// root/stun does not block a vendor the player
			// already stands at. None of the three arms clears
			// logoutAt, so dispatch them here like the sheathed
			// leg, then fall through to the expiry logout below;
			// pet-cast returns false only on a failed embedded-
			// movement write, mirroring the normal arm (deferred
			// logout follows), and the other two return true on
			// every path.
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_CAST_SPELL) && state.authed && !hookBlocked {
				if !state.handlePetCastSpell(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_SAVE_GUILD_EMBLEM) && state.authed && !hookBlocked {
				if !state.handleSaveGuildEmblem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_TABARDVENDOR_ACTIVATE) && state.authed && !hookBlocked {
				if !state.handleTabardVendorActivate(ctx, payload) {
					return
				}
			}
			// CMSG_ZONEUPDATE is STATUS_LOGGEDIN, PROCESS_INPLACE
			// (Opcodes.cpp:631), so the session-update drain runs its
			// handler before the ShouldLogOut check — but the
			// handler's ONLY effect is a deferred flag, so it is
			// deliberately NOT dispatched here: HandleZoneUpdateOpcode
			// only sets m_needsZoneUpdate (MiscHandler.cpp:511-521),
			// whose sole consumer is Player::UpdatePosition
			// (Player.cpp:6468-6473), driven by map updates that run
			// only after the session update that fires the expiry
			// logout (World.cpp:2418, 2462, as with the WHO/taxi
			// legs). The flag therefore dies unconsumed and the
			// logout save keeps the old zone, so dispatching Go's
			// handler — which walks channels, explores, streams
			// objects and writes CHAR_UPD_ZONE eagerly, and whose
			// new zone the logout position save would then persist
			// — would send packets and persist a zone change C++
			// never produces on this path. The drop stands.
			// MSG_RANDOM_ROLL is STATUS_LOGGEDIN, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:638), so the session update drains it
			// before the ShouldLogOut check (WorldSession.cpp:302-472)
			// — and the expiry logout does NOT subsume it: the
			// handler validates min <= max <= 10000 and broadcasts
			// the roll to the group, or answers the roller alone
			// (GroupHandler.cpp:520-536, Player.cpp:27170-27188);
			// the logout sends no roll. No arm clears logoutAt, so
			// dispatch it here like the tabard leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_RANDOM_ROLL) && state.authed && !hookBlocked {
				if !state.handleRandomRoll(ctx, payload) {
					return
				}
			}
			// CMSG_UNLEARN_SKILL is STATUS_LOGGEDIN, PROCESS_INPLACE
			// (Opcodes.cpp:645), so the session update drains it
			// before the ShouldLogOut check (WorldSession.cpp:302-472)
			// — and the expiry logout does NOT subsume it: the
			// handler gates on SkillRaceClassInfo UNLEARNABLE for the
			// race/class, then SetSkill(skill, 0, 0, 0) removes the
			// skill and unlearns its first-rank spells
			// (SkillHandler.cpp:93-104); Go's handler DELETEs the
			// character_skills row eagerly and runs the remove-spell
			// cascade, while the logout save writes no
			// character_skills or character_spell rows, so a drop
			// resurrects the skill and its spells at next login.
			// The unknown, non-unlearnable and not-known arms are
			// silent in both. No arm clears logoutAt, so dispatch it
			// here like the roll leg, then fall through to the
			// expiry logout below; the handler returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_UNLEARN_SKILL) && state.authed && !hookBlocked {
				if !state.handleUnlearnSkill(ctx, payload) {
					return
				}
			}
			// CMSG_GMTICKET_CREATE is STATUS_LOGGEDIN, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:648), so the session update drains it
			// before the ShouldLogOut check (WorldSession.cpp:302-472)
			// — and the expiry logout does NOT subsume it: the
			// live arm INSERTs the gm_ticket row, broadcasts the
			// new-ticket text to GMs, and answers CREATE_SUCCESS
			// (TicketHandler.cpp:34-129); Go's handler INSERTs
			// eagerly while the logout save writes no gm_ticket
			// rows, so a drop loses the creation outright. The
			// disabled-queue, level-req and open-ticket arms are
			// silent or answer CREATE_ERROR in both. No arm clears
			// logoutAt, so dispatch it here like the unlearn leg,
			// then fall through to the expiry logout below; the
			// handler returns false only on a failed response
			// write, mirroring the normal arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GMTICKET_CREATE) && state.authed && !hookBlocked {
				if !state.handleGMTicketCreate(ctx, payload) {
					return
				}
			}
			// CMSG_GMTICKET_UPDATETEXT is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:650), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume it:
			// the live arm UPDATEs the ticket description,
			// broadcasts the updated text to GMs, and answers
			// UPDATE_SUCCESS (TicketHandler.cpp:130-152); Go's
			// handler UPDATEs eagerly while the logout save
			// writes no gm_ticket rows, so a drop loses the
			// edit outright. The no-ticket arm answers
			// UPDATE_ERROR in both. No arm clears logoutAt, so
			// dispatch it here like the create leg, then fall
			// through to the expiry logout below; the handler
			// returns false only on a failed response write.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GMTICKET_UPDATETEXT) && state.authed && !hookBlocked {
				if !state.handleGMTicketUpdate(ctx, payload) {
					return
				}
			}
			// CMSG_GMTICKET_GETTICKET is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:660), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume it:
			// the live arm answers the query-time response plus
			// the ticket state, or the GM response for a
			// completed ticket (TicketHandler.cpp:170-183); the
			// logout sends none of them. The no-ticket arm
			// answers the empty state in both. No arm clears
			// logoutAt, so dispatch it here like the update leg,
			// then fall through to the expiry logout below; the
			// handler returns false only on a failed ticket
			// response write.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GMTICKET_GETTICKET) && state.authed && !hookBlocked {
				if !state.handleGMTicketGetTicket(ctx, payload) {
					return
				}
			}
			// MSG_CORPSE_QUERY is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:665), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume it:
			// the live arm answers the corpse-found marker or
			// the not-found byte (QueryHandler.cpp:144-188);
			// the logout sends neither. The no-corpse arm
			// answers identically in both. No arm clears
			// logoutAt, so dispatch it here like the get-ticket
			// leg, then fall through to the expiry logout below;
			// the handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_CORPSE_QUERY) && state.authed && !hookBlocked {
				if !state.handleCorpseQuery(ctx, payload) {
					return
				}
			}
			// CMSG_GMTICKET_DELETETICKET is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:666), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume it:
			// the live arm answers TICKET_DELETED, broadcasts
			// the abandon text to GMs, closes the ticket and
			// re-sends the empty state (TicketHandler.cpp:155-168);
			// Go's handler UPDATEs the row to closed eagerly
			// while the logout save writes no gm_ticket rows, so
			// a drop resurrects the ticket at next login. The
			// no-ticket arm is silent in both. No arm clears
			// logoutAt, so dispatch it here like the corpse-query
			// leg, then fall through to the expiry logout below;
			// the handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GMTICKET_DELETETICKET) && state.authed && !hookBlocked {
				if !state.handleGMTicketDelete(ctx, payload) {
					return
				}
			}
			// CMSG_GMTICKET_SYSTEMSTATUS is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:669), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume it:
			// the live arm answers the queue enabled/disabled
			// state (TicketHandler.cpp:185-192); the logout
			// sends none. No arm clears logoutAt, so dispatch
			// it here like the delete leg, then fall through to
			// the expiry logout below; the handler returns false
			// only on a failed response write.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GMTICKET_SYSTEMSTATUS) && state.authed && !hookBlocked {
				if !state.handleGMTicketSystemStatus(ctx, payload) {
					return
				}
			}
			// CMSG_SPIRIT_HEALER_ACTIVATE is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:671), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume it:
			// the live arm strips a faked death, resurrects at
			// 0.5 health with sickness, applies the 0.25
			// durability loss, spawns bones, and teleports to
			// the corpse grave when it differs from the ghost
			// grave (NPCHandler.cpp:198-244); the logout only
			// saves the dead/ghost state (repop at the
			// graveyard), so a drop leaves the player dead at
			// next login. The no-spirit-service and failed
			// interact arms are silent in both, and the
			// interact gate checks flight, charm, reaction and
			// distance — never stunned or rooted — so the
			// countdown's root/stun does not block a healer
			// the ghost already stands at. No arm clears
			// logoutAt, so dispatch it here like the
			// system-status leg, then fall through to the
			// expiry logout below; the handler returns true
			// on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SPIRIT_HEALER_ACTIVATE) && state.authed && !hookBlocked {
				if !state.handleSpiritHealerActivate(ctx, payload) {
					return
				}
			}
			// CMSG_CHAT_IGNORED is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:680), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm sends the CHAT_MSG_IGNORED
			// packet to the ignored player
			// (ChatHandler.cpp:745-761); the logout sends
			// none. The unknown/offline-target arm is silent
			// in both. No arm clears logoutAt, so dispatch
			// it here like the spirit-healer leg, then fall
			// through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHAT_IGNORED) && state.authed && !hookBlocked {
				if !state.handleChatIgnored(payload) {
					return
				}
			}
			// CMSG_GUILD_RANK is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:692), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm rewrites the rank name, rights,
			// gold limit and bank tabs
			// (GuildHandler.cpp:166-179); Go's handler
			// UPDATEs the guild_rank and guild_bank_right
			// rows eagerly while the logout save writes no
			// guild rows, so a drop loses the rank change
			// outright. The no-guild arm is silent in both.
			// No arm clears logoutAt, so dispatch it here
			// like the chat-ignored leg, then fall through
			// to the expiry logout below; the handler
			// returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_RANK) && state.authed && !hookBlocked {
				if !state.handleGuildRank(ctx, payload) {
					return
				}
			}
			// CMSG_GUILD_ADD_RANK is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:693), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm mints the new rank
			// (GuildHandler.cpp:181-187); Go's handler
			// INSERTs the guild_rank and guild_bank_right
			// rows eagerly while the logout save writes no
			// guild rows, so a drop loses the rank outright.
			// The no-guild and rank-cap arms are silent in
			// both. No arm clears logoutAt, so dispatch it
			// here like the rank leg, then fall through to
			// the expiry logout below; the handler returns
			// true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_ADD_RANK) && state.authed && !hookBlocked {
				if !state.handleGuildAddRank(ctx, payload) {
					return
				}
			}
			// CMSG_GUILD_DEL_RANK is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:694), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm removes the lowest rank
			// (GuildHandler.cpp:189-196); Go's handler
			// DELETEs the guild_rank and guild_bank_right
			// rows eagerly while the logout save writes no
			// guild rows, so a drop resurrects the rank at
			// next login. The no-guild arm is silent in
			// both. No arm clears logoutAt, so dispatch it
			// here like the add-rank leg, then fall through
			// to the expiry logout below; the handler
			// returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_DEL_RANK) && state.authed && !hookBlocked {
				if !state.handleGuildDelRank(ctx) {
					return
				}
			}
			// CMSG_GUILD_SET_PUBLIC_NOTE is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:695), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm sets the member's public note
			// (GuildHandler.cpp:146-154); Go's handler
			// UPDATEs the guild_member pnote row eagerly
			// while the logout save writes no guild rows, so
			// a drop loses the note outright. The no-guild
			// and bad-name arms are silent in both. No arm
			// clears logoutAt, so dispatch it here like the
			// del-rank leg, then fall through to the expiry
			// logout below; the handler returns true on
			// every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_SET_PUBLIC_NOTE) && state.authed && !hookBlocked {
				if !state.handleGuildSetPublicNote(ctx, payload) {
					return
				}
			}
			// CMSG_GUILD_SET_OFFICER_NOTE is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:696), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm sets the member's officer note
			// (GuildHandler.cpp:156-164); Go's handler
			// UPDATEs the guild_member offnote row eagerly
			// while the logout save writes no guild rows, so
			// a drop loses the note outright. The no-guild
			// and bad-name arms are silent in both. No arm
			// clears logoutAt, so dispatch it here like the
			// public-note leg, then fall through to the
			// expiry logout below; the handler returns true
			// on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_SET_OFFICER_NOTE) && state.authed && !hookBlocked {
				if !state.handleGuildSetOfficerNote(ctx, payload) {
					return
				}
			}
			// CMSG_SEND_MAIL is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:699), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm deducts the postage plus the
			// sent money, moves the attached items out of
			// inventory, INSERTs the mail row and answers
			// MAIL_OK (MailHandler.cpp:62-310); Go's handler
			// INSERTs the mail and mail_items rows eagerly
			// while the logout save writes no mail rows, so
			// a drop loses the sent mail outright. The
			// mailbox, empty-target, level, unknown-recipient,
			// self-send and not-enough-money arms are silent
			// or answered in both. The mailbox gate checks
			// in-world, flight, flags and distance — never
			// stunned or rooted — so the countdown's root/stun
			// does not block a mailbox the player already
			// stands at. No arm clears logoutAt, so dispatch
			// it here like the officer-note leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SEND_MAIL) && state.authed && !hookBlocked {
				if !state.handleSendMail(ctx, payload) {
					return
				}
			}
			// CMSG_GET_MAIL_LIST is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:701), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm answers SMSG_MAIL_LIST_RESULT
			// with the delivered, non-deleted mails and
			// recalculates the next-mail time and unread count
			// (MailHandler.cpp:539-563); the logout sends no
			// list. The closed-mailbox arm is silent in both.
			// No arm clears logoutAt, so dispatch it here
			// like the send-mail leg, then fall through to
			// the expiry logout below; the handler returns
			// true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GET_MAIL_LIST) && state.authed && !hookBlocked {
				if !state.handleGetMailList(ctx, payload) {
					return
				}
			}
			// CMSG_MAIL_TAKE_MONEY is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:712), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm credits the mail money, zeroes
			// the mail money and commits the gold and mail
			// rows at once (MailHandler.cpp:505-537); Go's
			// handler UPDATEs the character money and the
			// mail money rows eagerly while the logout save
			// writes no mail rows, so a drop loses the take
			// outright. The closed-mailbox, missing, deleted
			// and undelivered arms answer the error in both.
			// No arm clears logoutAt, so dispatch it here
			// like the get-mail-list leg, then fall through
			// to the expiry logout below; the handler returns
			// true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_MAIL_TAKE_MONEY) && state.authed && !hookBlocked {
				if !state.handleMailTakeMoney(ctx, payload) {
					return
				}
			}
			// CMSG_MAIL_TAKE_ITEM is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:713), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm stores the attached item, pays
			// any COD on to the sender by return mail, and
			// commits the inventory, gold and mail rows at
			// once (MailHandler.cpp:409-503); Go's handler
			// writes those rows eagerly while the logout save
			// writes no mail rows, so a drop loses the take
			// outright. The closed-mailbox, missing, deleted,
			// undelivered, unattached and no-room arms answer
			// the error in both. No arm clears logoutAt, so
			// dispatch it here like the take-money leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_MAIL_TAKE_ITEM) && state.authed && !hookBlocked {
				if !state.handleMailTakeItem(ctx, payload) {
					return
				}
			}
			// CMSG_MAIL_MARK_AS_READ is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:714), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm sets the READ flag and drops
			// the unread count (MailHandler.cpp:311-327);
			// Go's handler UPDATEs the mail checked row
			// eagerly while the logout save writes no mail
			// rows, so a drop leaves the mail unread at next
			// login. The closed-mailbox, missing and deleted
			// arms are silent in both. No arm clears logoutAt,
			// so dispatch it here like the take-item leg,
			// then fall through to the expiry logout below;
			// the handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_MAIL_MARK_AS_READ) && state.authed && !hookBlocked {
				if !state.handleMailMarkAsRead(ctx, payload) {
					return
				}
			}
			// CMSG_MAIL_RETURN_TO_SENDER is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:715), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm DELETEs the mail and its items
			// and re-mints it to the sender (MailHandler.cpp:
			// 351-407); Go's handler DELETEs and re-INSERTs
			// those rows eagerly while the logout save writes
			// no mail rows, so a drop keeps the mail with the
			// receiver at next login. The closed-mailbox,
			// missing, deleted and undelivered arms answer
			// the error in both. No arm clears logoutAt, so
			// dispatch it here like the mark-as-read leg,
			// then fall through to the expiry logout below;
			// the handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_MAIL_RETURN_TO_SENDER) && state.authed && !hookBlocked {
				if !state.handleMailReturnToSender(ctx, payload) {
					return
				}
			}
			// CMSG_MAIL_DELETE is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:716), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm marks the mail deleted and
			// answers MAIL_DELETED MAIL_OK (MailHandler.cpp:
			// 329-349); Go's handler DELETEs the mail and
			// mail_items rows eagerly while the logout save
			// writes no mail rows, so a drop resurrects the
			// mail at next login. The closed-mailbox arm is
			// silent in both and the COD arm answers the
			// error in both. No arm clears logoutAt, so
			// dispatch it here like the return leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_MAIL_DELETE) && state.authed && !hookBlocked {
				if !state.handleMailDelete(ctx, payload) {
					return
				}
			}
			// CMSG_MAIL_CREATE_TEXT_ITEM is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:717), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm mints the body-text item, sets
			// the COPIED flag and answers MAIL_MADE_PERMANENT
			// MAIL_OK (MailHandler.cpp:565-639); Go's handler
			// INSERTs the item row and UPDATEs the mail
			// checked row eagerly while the logout save writes
			// no mail rows, so a drop loses the text item
			// outright. The closed-mailbox, missing, empty,
			// deleted, undelivered, already-copied and
			// no-room arms answer the error in both. No arm
			// clears logoutAt, so dispatch it here like the
			// delete leg, then fall through to the expiry
			// logout below; the handler returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_MAIL_CREATE_TEXT_ITEM) && state.authed && !hookBlocked {
				if !state.handleMailCreateTextItem(ctx, payload) {
					return
				}
			}
			// CMSG_BATTLEFIELD_LIST is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:703), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm answers SMSG_BATTLEFIELD_LIST
			// via BuildBattlegroundListPacket for a known
			// battlemaster entry (BattleGroundHandler.cpp:332-
			// 359); the logout sends no list. The invalid-
			// bgType arm is silent in both, and no arm needs
			// an NPC gate, so the countdown's root/stun does
			// not block it. No arm clears logoutAt, so dispatch
			// it here like the create-text-item leg, then fall
			// through to the expiry logout below; the handler
			// returns false only on a failed list write,
			// mirroring the normal arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEFIELD_LIST) && state.authed && !hookBlocked {
				if !state.handleBattlefieldList(ctx, payload) {
					return
				}
			}
			// CMSG_ITEM_TEXT_QUERY is STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:710), so the session
			// update drains it before the ShouldLogOut check —
			// and the expiry logout does NOT subsume it: the
			// live arm always answers
			// SMSG_ITEM_TEXT_QUERY_RESPONSE, byte 0 plus guid
			// and text for an owned item, byte 1 otherwise
			// (ItemHandler.cpp:1211-1233); the logout sends no
			// response. No arm clears logoutAt, so dispatch it
			// here like the battlefield-list leg, then fall
			// through to the expiry logout below; the handler
			// returns false only on a failed response write,
			// mirroring the normal arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_ITEM_TEXT_QUERY) && state.authed && !hookBlocked {
				if !state.handleItemTextQuery(ctx, payload) {
					return
				}
			}
			// CMSG_LEARN_TALENT is STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:724), so the session
			// update drains it before the ShouldLogOut check —
			// and the expiry logout does NOT subsume it: the
			// live arm runs LearnTalent then SendTalentsInfoData
			// (SkillHandler.cpp:27-32); Go's handler writes the
			// character_talent and character_spell rows eagerly
			// and answers SMSG_LEARNED_SPELL plus the talents
			// info, while the logout save writes no talent or
			// spell rows, so a drop loses the learn outright.
			// The failed-learn arms (unknown talent, class-mask,
			// known rank, points, prereq, tier, null spell)
			// still answer the talents info in both. No arm
			// clears logoutAt, so dispatch it here like the
			// item-text leg, then fall through to the expiry
			// logout below; the handler returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LEARN_TALENT) && state.authed && !hookBlocked {
				if !state.handleLearnTalent(ctx, payload) {
					return
				}
			}
			// CMSG_TOGGLE_PVP is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:726), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm sets or toggles PLAYER_FLAGS
			// IN_PVP and PVP_TIMER, then runs the UpdatePvP
			// arms (MiscHandler.cpp:485-505); Go flips the
			// flags in memory and sends the values update,
			// while the logout sends no values update and
			// saves the pre-toggle flags, so a drop loses the
			// toggle outright. No arm clears logoutAt, so
			// dispatch it here like the learn-talent leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_TOGGLE_PVP) && state.authed && !hookBlocked {
				if !state.handleTogglePvP(ctx, payload) {
					return
				}
			}
			// MSG_AUCTION_HELLO is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:728), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm runs the auctioneer interact
			// gate, strips a faked death, then answers
			// MSG_AUCTION_HELLO with the house id and enabled
			// byte, subject to the level gate
			// (AuctionHouseHandler.cpp:39-66); the logout
			// sends no hello. The unknown/non-auctioneer arm
			// is silent in both. No arm clears logoutAt, so
			// dispatch it here like the toggle-PvP leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_AUCTION_HELLO) && state.authed && !hookBlocked {
				if !state.handleAuctionHello(ctx, payload) {
					return
				}
			}
			// CMSG_AUCTION_SELL_ITEM is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:729), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm runs the item-count, max-money,
			// auctioneer-interact and faction-house gates, then
			// mints the auction (AuctionHouseHandler.cpp:119-
			// 425); Go's handler INSERTs the auctionhouse row
			// and UPDATEs the money row eagerly while the
			// logout save writes no auctionhouse rows, so a
			// drop loses the listing outright. The gate arms
			// answer DATABASE_ERROR or stay silent in both.
			// No arm clears logoutAt, so dispatch it here like
			// the hello leg, then fall through to the expiry
			// logout below; the handler returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUCTION_SELL_ITEM) && state.authed && !hookBlocked {
				if !state.handleAuctionSellItem(ctx, payload) {
					return
				}
			}
			// CMSG_AUCTION_REMOVE_ITEM is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:730), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm runs the auctioneer-interact
			// gate, strips a faked death, pays the bidder cut
			// and mails, then DELETEs the auction
			// (AuctionHouseHandler.cpp:575-640); Go's handler
			// DELETEs the auctionhouse and auctionbidders rows
			// eagerly while the logout save writes no auction
			// rows, so a drop resurrects the auction at next
			// login. The non-owner/missing-item arms answer
			// DATABASE_ERROR in both. No arm clears logoutAt,
			// so dispatch it here like the sell leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUCTION_REMOVE_ITEM) && state.authed && !hookBlocked {
				if !state.handleAuctionRemoveItem(ctx, payload) {
					return
				}
			}
			// CMSG_AUCTION_LIST_ITEMS is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:731), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm runs the auctioneer-interact
			// gate, strips a faked death, then answers
			// SMSG_AUCTION_LIST_RESULT with the browse page
			// (AuctionHouseHandler.cpp:745-811); the logout
			// sends no list. The no-auctioneer arm is silent
			// in both. No arm clears logoutAt, so dispatch it
			// here like the remove leg, then fall through to
			// the expiry logout below; the handler returns
			// true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUCTION_LIST_ITEMS) && state.authed && !hookBlocked {
				if !state.handleAuctionListItems(ctx, payload) {
					return
				}
			}
			// CMSG_AUCTION_LIST_OWNER_ITEMS is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:732), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm runs the auctioneer-interact
			// gate, strips a faked death, then answers
			// SMSG_AUCTION_OWNER_LIST_RESULT with count and
			// totalcount (AuctionHouseHandler.cpp:708-727);
			// the logout sends no list. The no-auctioneer arm
			// is silent in both. No arm clears logoutAt, so
			// dispatch it here like the list leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUCTION_LIST_OWNER_ITEMS) && state.authed && !hookBlocked {
				if !state.handleAuctionListOwnerItems(ctx, payload) {
					return
				}
			}
			// CMSG_AUCTION_PLACE_BID is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:733), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm runs the auctioneer-interact
			// gate, strips a faked death, then takes the bid
			// (own/own-account and min-bid gates, diff top-up,
			// outbid mail and notification)
			// (AuctionHouseHandler.cpp:427-574); Go's handler
			// UPDATEs the auction bid/bidder and money rows
			// and INSERTs the auctionbidders row eagerly while
			// the logout save writes no auction rows, so a
			// drop loses the bid outright. The gate arms
			// answer the bid error or stay silent in both. No
			// arm clears logoutAt, so dispatch it here like
			// the owner-list leg, then fall through to the
			// expiry logout below; the handler returns true
			// on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUCTION_PLACE_BID) && state.authed && !hookBlocked {
				if !state.handleAuctionPlaceBid(ctx, payload) {
					return
				}
			}
			// CMSG_AUCTION_LIST_BIDDER_ITEMS is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:743), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm runs the auctioneer interact
			// gate, strips a faked death, then answers
			// SMSG_AUCTION_BIDDER_LIST_RESULT with the bidder
			// page (AuctionHouseHandler.cpp:651-705); the
			// logout sends no list. The no-auctioneer arm is
			// silent in both. No arm clears logoutAt, so
			// dispatch it here like the place-bid leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUCTION_LIST_BIDDER_ITEMS) && state.authed && !hookBlocked {
				if !state.handleAuctionListBidderItems(ctx, payload) {
					return
				}
			}
			// CMSG_SET_AMMO is STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:747), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm sets or clears the ammo id
			// (ItemHandler.cpp:764-790, Player::SetAmmo /
			// RemoveAmmo) and Go sends the values update,
			// while the logout save persists the pre-set ammo
			// id, so a drop loses the change outright. The
			// dead and unknown-ammo arms answer the equip
			// error in both. No arm clears logoutAt, so
			// dispatch it here like the bidder-list leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_AMMO) && state.authed && !hookBlocked {
				if !state.handleSetAmmo(ctx, payload) {
					return
				}
			}
			// CMSG_PET_CANCEL_AURA is STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:750), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm removes the pet-owned aura
			// (SpellHandler.cpp:503-535) and Go DELETEs the
			// pet_aura row eagerly, while the logout pet save
			// persists whatever the aura maps still hold, so a
			// drop saves the aura back at next login. The
			// unknown-spell, non-pet and non-owned arms stay
			// silent in both, and the dead-pet arm answers
			// the feedback packet in both. No arm clears
			// logoutAt, so dispatch it here like the mover
			// leg, then fall through to the expiry logout
			// below; the handler returns true on every path,
			// so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_CANCEL_AURA) && state.authed && !hookBlocked {
				if !state.handlePetCancelAura(ctx, payload) {
					return
				}
			}
			// CMSG_CANCEL_AUTO_REPEAT_SPELL is STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:752), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm interrupts the auto-repeat
			// slot, which sends SMSG_CANCEL_AUTO_REPEAT for a
			// player (SpellHandler.cpp:553-557,
			// Unit::InterruptSpell, Unit.cpp:3156-3158), and
			// Go's handler sends the same cancel packet; the
			// logout teardown sends it again only if the slot
			// is still live, so dispatching keeps the drain
			// order C++ runs. No arm clears logoutAt, so
			// dispatch it here like the pet-cancel leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CANCEL_AUTO_REPEAT_SPELL) && state.authed && !hookBlocked {
				if !state.handleCancelAutoRepeatSpell(payload) {
					return
				}
			}
			// MSG_LIST_STABLED_PETS is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:754), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm runs the stablemaster gate,
			// strips a faked death, removes mount auras, then
			// answers MSG_LIST_STABLED_PETS with the current
			// or unslotted hunter pet plus the stabled pets
			// (NPCHandler.cpp:295-308, SendStablePet :309-379);
			// the logout sends no list. No arm clears
			// logoutAt, so dispatch it here like the
			// auto-repeat leg, then fall through to the expiry
			// logout below; the handler returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_LIST_STABLED_PETS) && state.authed && !hookBlocked {
				if !state.handleListStabledPets(ctx, payload) {
					return
				}
			}
			// CMSG_STABLE_PET is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:755), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm gates on alive plus the
			// stablemaster, strips a faked death, then moves
			// the active hunter pet (or the single unslotted
			// hunter pet) into the first free stable slot and
			// answers STABLE_SUCCESS_STABLE
			// (NPCHandler.cpp:380-447); Go UPDATEs the
			// character_pet slot row eagerly while the logout
			// save writes no character_pet rows, so a drop
			// leaves the pet in slot 0 at next login. The
			// dead, non-stablemaster, no-free-slot and
			// dead-pet arms answer STABLE_ERR_STABLE in both.
			// No arm clears logoutAt, so dispatch it here
			// like the list leg, then fall through to the
			// expiry logout below; the handler returns true
			// on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_STABLE_PET) && state.authed && !hookBlocked {
				if !state.handleStablePet(ctx, payload) {
					return
				}
			}
			// CMSG_UNSTABLE_PET is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:756), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm gates on the stablemaster,
			// strips a faked death, stables the current pet
			// into the requested pet's slot, then loads the
			// requested pet into slot 0 and answers
			// STABLE_SUCCESS_UNSTABLE (NPCHandler.cpp:448-562);
			// Go UPDATEs the character_pet slot rows eagerly
			// while the logout save writes no character_pet
			// rows, so a drop leaves the requested pet stabled
			// and the old pet active at next login. The
			// non-stablemaster, unknown-pet and dead-pet arms
			// answer STABLE_ERR_STABLE in both. No arm clears
			// logoutAt, so dispatch it here like the stable
			// leg, then fall through to the expiry logout
			// below; the handler returns true on every path,
			// so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_UNSTABLE_PET) && state.authed && !hookBlocked {
				if !state.handleUnstablePet(ctx, payload) {
					return
				}
			}
			// CMSG_BUY_STABLE_SLOT is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:757), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm gates on the stablemaster,
			// strips a faked death, then deducts the slot
			// price and answers STABLE_SUCCESS_BUY_SLOT
			// (NPCHandler.cpp:563-596); the logout sends no
			// result packet. The non-stablemaster, slot-cap
			// and not-enough-money arms answer the matching
			// result in both. No arm clears logoutAt, so
			// dispatch it here like the unstable leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BUY_STABLE_SLOT) && state.authed && !hookBlocked {
				if !state.handleBuyStableSlot(ctx, payload) {
					return
				}
			}
			// CMSG_STABLE_REVIVE_PET is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:759), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm only logs "Not implemented"
			// (NPCHandler.cpp:597-601), and Go's handler
			// mirrors it with a silent no-op, so dispatch
			// changes no observable state either way. No arm
			// clears logoutAt, so dispatch it here like the
			// buy-slot leg, then fall through to the expiry
			// logout below; the handler returns true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_STABLE_REVIVE_PET) && state.authed && !hookBlocked {
				if !state.handleStableRevivePet(ctx, payload) {
					return
				}
			}
			// CMSG_STABLE_SWAP_PET is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:760), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm gates on the stablemaster,
			// strips a faked death, swaps the active pet into
			// the requested pet's stable slot, loads the
			// requested pet into slot 0 and answers
			// STABLE_SUCCESS_UNSTABLE (NPCHandler.cpp:602-720);
			// Go UPDATEs the character_pet slot rows eagerly
			// while the logout save writes no character_pet
			// rows, so a drop leaves the swap undone at next
			// login. The non-stablemaster, unknown-pet and
			// exotic-pet arms answer the matching result in
			// both. No arm clears logoutAt, so dispatch it
			// here like the revive leg, then fall through to
			// the expiry logout below; the handler returns
			// true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_STABLE_SWAP_PET) && state.authed && !hookBlocked {
				if !state.handleStableSwapPet(ctx, payload) {
					return
				}
			}
			// MSG_QUEST_PUSH_RESULT is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:761), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm forwards the push response to
			// the sharing player and clears the quest-sharing
			// info (QuestHandler.cpp:647-665); the logout
			// sends the sharer no response. The
			// not-sharing arm is silent in both. No arm
			// clears logoutAt, so dispatch it here like the
			// swap leg, then fall through to the expiry logout
			// below; the handler returns true on every path,
			// so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_QUEST_PUSH_RESULT) && state.authed && !hookBlocked {
				if !state.handleQuestPushResult(ctx, payload) {
					return
				}
			}
			// CMSG_REQUEST_PET_INFO is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:764), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm initializes the live pet's
			// spells, or the charmed unit's possess, vehicle
			// or charm spells, and answers SMSG_PET_SPELLS
			// (PetHandler.cpp:891-910); the logout sends no
			// pet-spells packet. Go answers SMSG_PET_SPELLS
			// for a live pet and stays silent otherwise. No
			// arm clears logoutAt, so dispatch it here like
			// the quest-push leg, then fall through to the
			// expiry logout below; the handler returns true
			// on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_REQUEST_PET_INFO) && state.authed && !hookBlocked {
				if !state.handleRequestPetInfo(ctx, payload) {
					return
				}
			}
			// CMSG_FAR_SIGHT is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:765), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm sets the seer to the viewpoint
			// on apply, or back to self, then refreshes
			// visibility (MiscHandler.cpp:1212-1234); the
			// logout sends no visibility update. Go's
			// handler runs the same seer arm (the camera
			// already follows PLAYER_FARSIGHT, so SetSeer
			// has no wire arm). No arm clears logoutAt, so
			// dispatch it here like the pet-info leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_FAR_SIGHT) && state.authed && !hookBlocked {
				if !state.handleFarSight(ctx, payload) {
					return
				}
			}
			// CMSG_AUTOSTORE_BANK_ITEM and CMSG_AUTOBANK_ITEM are
			// STATUS_LOGGEDIN, PROCESS_INPLACE (Opcodes.cpp:773-774),
			// so the session update drains them before the ShouldLogOut
			// check — and the expiry logout does NOT subsume them.
			// Autostore-bank-item moves a bank item into inventory
			// (CanStoreItem + StoreItem + ItemAddedQuestCheck) or an
			// inventory item into the bank (CanBankItem + BankItem),
			// behind the banker interact gate (BankHandler.cpp:95-136);
			// autobank-item banks an inventory item (CanBankItem,
			// own-position EQUIP_ERR_NONE, RemoveItem +
			// ItemRemovedQuestCheck + BankItem, :62-93). Go moves
			// the row with an eager UPDATE character_inventory
			// plus the quest-count adjust and the inventory
			// broadcast, and the logout save writes no
			// character_inventory bag/slot rows — so a drop leaves
			// the item in its pre-move slot at next login. Neither
			// arm clears logoutAt, so dispatch them here like the
			// far-sight leg, then fall through to the expiry logout
			// below; both handlers return true on every path, so
			// the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUTOSTORE_BANK_ITEM) && state.authed && !hookBlocked {
				if !state.handleAutoStoreBankItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUTOBANK_ITEM) && state.authed && !hookBlocked {
				if !state.handleAutoBankItem(ctx, payload) {
					return
				}
			}
			// CMSG_BUYBACK_ITEM is STATUS_LOGGEDIN, PROCESS_INPLACE
			// (Opcodes.cpp:787), so the session update drains it
			// before the ShouldLogOut check — and the expiry logout
			// does NOT subsume it; it destroys it. The live arm
			// gates on an interactable vendor, strips a faked death,
			// then spends the money, frees the buyback slot, runs
			// the quest check and stores the item back into
			// inventory (ItemHandler.cpp:490-541). Go eagerly
			// UPDATEs the money and moves the row out of slots
			// 74-85 before the logout's clearBuybackState deletes
			// whatever buyback rows remain (C++ _SaveInventory
			// likewise deletes buyback rows on every save,
			// Player.cpp:19947-19977) — so a dropped buyback
			// loses the item outright instead of deferring the
			// purchase. No arm clears logoutAt, so dispatch it
			// here like the autobank leg, then fall through to
			// the expiry logout below; the handler returns true
			// on every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BUYBACK_ITEM) && state.authed && !hookBlocked {
				if !state.handleBuybackItem(ctx, payload) {
					return
				}
			}
			// CMSG_SET_SAVED_INSTANCE_EXTEND is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:789), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it: the live arm toggles the permanent bind's
			// extend state (NORMAL, or EXTENDED when toggling
			// on) via BindToInstance, which UPDATEs the
			// character_instance row (CalendarHandler.cpp:786-810,
			// Player.cpp:19121-19170); the logout save writes
			// no character_instance rows, so a drop leaves the
			// lockout extension untoggled at next login.
			// Missing or non-permanent binds are silent no-ops
			// in both, and an expired bind toggles only when
			// toggling on. No arm clears logoutAt, so dispatch
			// it here like the buyback leg, then fall through
			// to the expiry logout below; the handler returns
			// true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_SAVED_INSTANCE_EXTEND) && state.authed && !hookBlocked {
				if !state.handleSetSavedInstanceExtend(ctx, payload) {
					return
				}
			}
			// CMSG_LOOT_ROLL and CMSG_LOOT_MASTER_GIVE are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:803,
			// 806), so the session update drains them before the
			// ShouldLogOut check — and the expiry logout does NOT
			// subsume them. The roll arm counts the vote toward
			// the group roll and fires the need/greed achievement
			// criteria, resolving the roll at once when the last
			// outstanding vote lands (GroupHandler.cpp:470-491,
			// Group.cpp:1452-1690); the logout sends no vote, so
			// a dropped vote defers resolution to the roll timer
			// and never fires the criteria. The master-give arm
			// gates on group, master looter and MASTER_LOOT, then
			// moves the item into the recipient's inventory with
			// the item-push packet, the slot-removed broadcast
			// and the loot achievement criteria
			// (LootHandler.cpp:392-488); the logout sends none of
			// those and saves only the logging-out player's own
			// rows, so a drop leaves the item ungiven in the loot
			// window instead of delivered. No arm clears logoutAt,
			// so dispatch them here like the instance-extend leg,
			// then fall through to the expiry logout below; both
			// handlers return true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LOOT_ROLL) && state.authed && !hookBlocked {
				if !state.handleLootRoll(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LOOT_MASTER_GIVE) && state.authed && !hookBlocked {
				if !state.handleLootMasterGive(ctx, payload) {
					return
				}
			}
			// CMSG_REPAIR_ITEM and MSG_TALENT_WIPE_CONFIRM are
			// STATUS_LOGGEDIN, PROCESS_INPLACE (Opcodes.cpp:811,
			// 813), so the session update drains them before the
			// ShouldLogOut check — and the expiry logout does NOT
			// subsume them. The repair arm gates on an
			// interactable repair NPC, strips a faked death, then
			// restores one item's durability or all of them at
			// the reputation-discounted price, paid from personal
			// money or the guild bank (NPCHandler.cpp:717-758);
			// Go UPDATEs money and item_instance durability
			// eagerly and broadcasts the inventory, while the
			// logout save persists the pre-repair durability and
			// sends no repair result, so a drop leaves the items
			// damaged at next login. The talent-wipe arm gates on
			// an interactable trainer that can reset this
			// player's talents, strips a faked death, then resets
			// the talents, answers the talents info and has the
			// trainer cast the untalent visual (14867), or
			// answers (0, 0) when nothing can be reset
			// (SkillHandler.cpp:60-91); Go's reset writes the
			// talent rows eagerly while the logout save writes
			// no talent rows, so a drop keeps the spent talents
			// at next login and sends neither packet. The
			// interact gates check in-world, flight, death,
			// flags, charmer, reaction and distance — never
			// stunned or rooted — so the countdown's root/stun
			// does not block an NPC the player already stands
			// at. No arm clears logoutAt, so dispatch them here
			// like the loot legs, then fall through to the expiry
			// logout below; both handlers return true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_REPAIR_ITEM) && state.authed && !hookBlocked {
				if !state.handleRepairItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_TALENT_WIPE_CONFIRM) && state.authed && !hookBlocked {
				if !state.handleTalentWipeConfirm(ctx, payload) {
					return
				}
			}
			// CMSG_SUMMON_RESPONSE is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:815), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The accept arm
			// gates on alive and not in combat — never on the
			// countdown's root/stun — then drops a carried flag,
			// clears the pending summon, fires the accepted-summonings
			// achievement criteria and teleports to the summon location
			// (MovementHandler.cpp:613-624, Player.cpp:23829-23857);
			// the logout save persists the pre-teleport position and
			// the session-only pending summon dies with the session,
			// so a drop leaves the player un-summoned at the old spot
			// with the criteria never fired. The decline arm clears
			// the pending summon the same way. No arm clears logoutAt,
			// so dispatch it here like the talent-wipe leg, then fall
			// through to the expiry logout below; the handler returns
			// true on every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SUMMON_RESPONSE) && state.authed && !hookBlocked {
				if !state.handleSummonResponse(ctx, payload) {
					return
				}
			}
			// CMSG_SELF_RES is STATUS_LOGGEDIN, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:822), so the session update drains it
			// before the ShouldLogOut check — and the expiry logout
			// does NOT subsume it. The arm gates only on the
			// prevent-resurrection aura, then casts the stored
			// self-resurrect spell — registering the resurrect
			// request the client answers — and clears
			// PLAYER_SELF_RES_SPELL unconditionally
			// (SpellHandler.cpp:602-614); the logout's dead-player
			// arm repops at the graveyard instead, so a drop casts
			// nothing, answers nothing, and strands the dead player
			// at the graveyard with the resurrect dialog never shown.
			// No arm clears logoutAt, so dispatch it here like the
			// summon leg, then fall through to the expiry logout
			// below; the handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SELF_RES) && state.authed && !hookBlocked {
				if !state.handleSelfRes(ctx) {
					return
				}
			}
			// CMSG_SHOWING_HELM and CMSG_SHOWING_CLOAK are
			// STATUS_LOGGEDIN, PROCESS_INPLACE (Opcodes.cpp:828-829),
			// so the session update drains them before the
			// ShouldLogOut check — and the expiry logout does NOT
			// subsume them. Each arm flips its PLAYER_FLAGS hide bit
			// and broadcasts the player update
			// (CharacterHandler.cpp:1095-1108); the logout save writes
			// PlayerFlags verbatim, so a drop persists the pre-toggle
			// preference and the visible set never sees the change —
			// the player relogs with the old helm/cloak display. No
			// arm clears logoutAt, so dispatch them here like the
			// self-res leg, then fall through to the expiry logout
			// below; both handlers return true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SHOWING_HELM) && state.authed && !hookBlocked {
				if !state.handleShowingHelm(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SHOWING_CLOAK) && state.authed && !hookBlocked {
				if !state.handleShowingCloak(ctx, payload) {
					return
				}
			}
			// MSG_PETITION_RENAME is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:836), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// gates on the renamer holding the charter item and on
			// the petition row, then answers name-taken or
			// name-invalid through the guild or arena-team result
			// arms, or renames the petition row and echoes the
			// rename (PetitionsHandler.cpp:322-380); the logout
			// save writes no petition rows, so a drop leaves the
			// old name in place and the later turn-in creates the
			// guild or team under the pre-rename name, with no
			// echo and no error answer ever sent. No arm clears
			// logoutAt, so dispatch it here like the showing-cloak
			// leg, then fall through to the expiry logout below;
			// the handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_PETITION_RENAME) && state.authed && !hookBlocked {
				if !state.handlePetitionRename(ctx, payload) {
					return
				}
			}
			// CMSG_REQUEST_RAID_INFO is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:848), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// answers SMSG_RAID_INSTANCE_INFO with the permanent
			// character_instance binds, extended binds reporting
			// the subsequent reset (GroupHandler.cpp:1055-1059,
			// Player.cpp:19209-19235); the logout sends no raid
			// info, so a drop leaves the character-screen query
			// unanswered. No arm clears logoutAt, so dispatch it
			// here like the petition-rename leg, then fall through
			// to the expiry logout below; the handler returns
			// false only on the SMSG write failure, in which case
			// returning here matches the normal dispatch's
			// write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_REQUEST_RAID_INFO) && state.authed && !hookBlocked {
				if !state.handleRequestRaidInfo(ctx) {
					return
				}
			}
			// CMSG_BATTLEFIELD_STATUS is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:855), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// answers SMSG_BATTLEFIELD_STATUS for every queued slot:
			// in-progress, invited (wait-join) or queued with the
			// average wait (BattleGroundHandler.cpp:546-601); the
			// logout sends no status packet, so a drop leaves the
			// queue display unanswered. No arm clears logoutAt, so
			// dispatch it here like the raid-info leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEFIELD_STATUS) && state.authed && !hookBlocked {
				if !state.handleBattlefieldStatus(ctx, payload) {
					return
				}
			}
			// CMSG_BATTLEFIELD_PORT is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:856), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The accept arm
			// gates on a valid battleground, queue membership, an
			// invite instance and a level bracket, demotes to leave
			// on deserter or over-level, then sets the entry point,
			// resurrects, ends taxi flight, removes the queue slot
			// and answers STATUS_IN_PROGRESS before the
			// SendToBattleground teleport
			// (BattleGroundHandler.cpp:357-486); the leave arm
			// clears the slot, answers STATUS_NONE and tracks a
			// deserter leave (BattleGroundHandler.cpp:487-529).
			// The logout runs neither arm and sends neither
			// status packet, so a drop leaves the invite
			// unanswered and the queue slot in its pre-port state.
			// No arm clears logoutAt, so dispatch it here like the
			// status leg, then fall through to the expiry logout
			// below; the handler returns true on every path, so
			// the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEFIELD_PORT) && state.authed && !hookBlocked {
				if !state.handleBattlefieldPort(ctx, payload) {
					return
				}
			}
			// MSG_INSPECT_HONOR_STATS is STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:857), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// gates only on the target existing, being within
			// inspect distance and not a valid attack target, then
			// answers MSG_INSPECT_HONOR_STATS with honor points,
			// kills and contributions (MiscHandler.cpp:1041-1068);
			// the logout sends no answer. No arm clears logoutAt,
			// so dispatch it here like the port leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_INSPECT_HONOR_STATS) && state.authed && !hookBlocked {
				if !state.handleInspectHonorStats(ctx, payload) {
					return
				}
			}
			// CMSG_BATTLEMASTER_HELLO is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:858), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// gates on the battlemaster being interactable with
			// UNIT_NPC_FLAG_BATTLEMASTER, pauses its movement,
			// re-bases its home position, checks the level gate
			// and answers the battleground list
			// (BattleGroundHandler.cpp:41-65); the logout sends
			// no list, pauses nothing and re-bases nothing, so a
			// drop leaves the hello unanswered. No arm clears
			// logoutAt, so dispatch it here like the honor-stats
			// leg, then fall through to the expiry logout below;
			// the handler returns false only on a failed list
			// write, mirroring the normal arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEMASTER_HELLO) && state.authed && !hookBlocked {
				if !state.handleBattlemasterHello(ctx, payload) {
					return
				}
			}
			// MSG_PVP_LOG_DATA is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:867), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// answers MSG_PVP_LOG_DATA with the battleground's
			// scores when the player is in a non-arena
			// battleground, and stays silent out of one or in an
			// arena (BattleGroundHandler.cpp:313-330); the logout
			// sends no log packet, so a drop leaves the scores
			// display unanswered. No arm clears logoutAt, so
			// dispatch it here like the hello leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_PVP_LOG_DATA) && state.authed && !hookBlocked {
				if !state.handlePvpLogData(ctx, payload) {
					return
				}
			}
			// CMSG_LEAVE_BATTLEFIELD is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:868), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// denies the leave while in combat unless the BG is
			// already STATUS_WAIT_LEAVE, then runs
			// LeaveBattleground: deserter cast and tracking plus
			// the entry-point teleport
			// (BattleGroundHandler.cpp:528-544); the logout's own
			// leave call passes fromLogout, which skips exactly
			// the deserter cast and tracking, so a drop loses
			// both and strands the slot. No arm clears logoutAt,
			// so dispatch it here like the log-data leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LEAVE_BATTLEFIELD) && state.authed && !hookBlocked {
				if !state.handleLeaveBattlefield(ctx, payload, false, false) {
					return
				}
			}
			// CMSG_AREA_SPIRIT_HEALER_QUERY is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:869), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// gates on the guid resolving to a spirit-service
			// creature, then answers the area spirit-healer time
			// through the live battleground and the battlefield
			// owning the zone (MiscHandler.cpp:1459-1480); the
			// logout sends no time packet, so a drop leaves the
			// revive timer unanswered. No arm clears logoutAt, so
			// dispatch it here like the leave leg, then fall
			// through to the expiry logout below; the handler
			// returns true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AREA_SPIRIT_HEALER_QUERY) && state.authed && !hookBlocked {
				if !state.handleAreaSpiritHealerQuery(ctx, payload) {
					return
				}
			}
			// CMSG_AREA_SPIRIT_HEALER_QUEUE is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:870), so the session
			// update drains it before the ShouldLogOut check — and
			// the expiry logout does NOT subsume it. The live arm
			// shares the query's spirit-service gate, then joins
			// the player to the battleground or battlefield
			// resurrect queue with the waiting-for-resurrect aura
			// (MiscHandler.cpp:1482-1503); the logout queues
			// nothing, so a drop leaves the ghost unqueued at
			// next login. No arm clears logoutAt, so dispatch it
			// here like the query leg, then fall through to the
			// expiry logout below; the handler returns true on
			// every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AREA_SPIRIT_HEALER_QUEUE) && state.authed && !hookBlocked {
				if !state.handleAreaSpiritHealerQueue(ctx, payload) {
					return
				}
			}
			// MSG_BATTLEGROUND_PLAYER_POSITIONS is
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:876), so the session update drains
			// it before the ShouldLogOut check — and the
			// expiry logout does NOT subsume it. The live arm
			// gates on the player being in a live
			// battleground, then answers with the alliance
			// and horde flag carriers' positions
			// (BattleGroundHandler.cpp:262); the logout
			// sends no positions packet, so a drop leaves
			// the flag-carrier display unanswered. No arm
			// clears logoutAt, so dispatch it here like the
			// spirit-healer-queue leg, then fall through to
			// the expiry logout below; the handler returns
			// true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_BATTLEGROUND_PLAYER_POSITIONS) && state.authed && !hookBlocked {
				if !state.handleBattlegroundPlayerPositions(ctx, payload) {
					return
				}
			}
			// CMSG_PET_STOP_ATTACK is STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:877), so the
			// session update drains it before the
			// ShouldLogOut check like the honor-stats leg
			// — and the expiry logout does NOT subsume it.
			// The live arm gates on the guid resolving to
			// the player's live pet or charmed creature,
			// then runs AttackStop: victim cleared and
			// SMSG_ATTACK_STOP sent, threat kept
			// (PetHandler.cpp:113-134); the logout stops
			// combat wholesale but sends no attack-stop, so
			// a drop leaves the pet attacking until the
			// logout completes. No arm clears logoutAt, so
			// dispatch it here like the positions leg,
			// then fall through to the expiry logout below;
			// the handler returns true on every path, so
			// the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_STOP_ATTACK) && state.authed && !hookBlocked {
				if !state.handlePetStopAttack(ctx, payload) {
					return
				}
			}
			// CMSG_BATTLEMASTER_JOIN is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:881), so
			// the session update drains it before the
			// ShouldLogOut check — and the expiry logout
			// does NOT subsume it. The live arm gates on a
			// valid battlemaster entry, an enabled
			// battleground, a level bracket and a free
			// queue slot, then takes the queue slot and
			// answers STATUS_WAIT_QUEUE (solo arm
			// BattleGroundHandler.cpp:74-208; group arm
			// answers every member the same way); the
			// logout's own leave leg clears the slot but
			// sends no queue-status answer, so a drop
			// leaves the join unanswered and the error
			// arms (LFG, deserter, duplicate, too-many)
			// unsent. No arm clears logoutAt, so dispatch
			// it here like the pet-stop leg, then fall
			// through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEMASTER_JOIN) && state.authed && !hookBlocked {
				if !state.handleBattlemasterJoin(ctx, payload) {
					return
				}
			}
			// CMSG_PET_SPELL_AUTOCAST is STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:886), so the session
			// update drains it before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry
			// logout does NOT subsume it. The live arm gates
			// on the guid resolving to the player's guardian
			// pet or charmed creature, then toggles autocast
			// for every alive controlled unit sharing the
			// pet's entry (PetHandler.cpp:694-741); Go's
			// handler UPDATEs pet_spell.active and the
			// character_pet abdata eagerly, while the logout
			// pet save rewrites only slot, level, health,
			// mana, happiness, exp, Reactstate and savetime
			// (pet_save.go savePetState), so a drop loses
			// the toggle outright at next login. No arm
			// clears logoutAt, so dispatch it here like the
			// battlemaster-join leg, then fall through to
			// the expiry logout below; the handler returns
			// true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_SPELL_AUTOCAST) && state.authed && !hookBlocked {
				if !state.handlePetSpellAutocast(ctx, payload) {
					return
				}
			}
			// CMSG_GUILD_INFO_TEXT is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:895), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it. The live arm sets the guild info when the
			// player holds GR_RIGHT_MODIFY_GUILD_INFO and
			// UPDATEs the guild row (GuildHandler.cpp:197,
			// Guild.cpp:1324-1340); Go's handler UPDATEs that
			// row eagerly, while the logout save writes no
			// guild rows at all, so a drop loses the info
			// change outright. Unchanged info and denied
			// ranks are silent in both. No arm clears
			// logoutAt, so dispatch it here like the
			// autocast leg, then fall through to the expiry
			// logout below; the handler returns true on
			// every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_INFO_TEXT) && state.authed && !hookBlocked {
				if !state.handleGuildInfoText(ctx, payload) {
					return
				}
			}
			// CMSG_RESET_INSTANCES is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:928), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it. The live arm resets the leader's group
			// binds or the solo player's binds and answers
			// SMSG_INSTANCE_RESET per reset map, or
			// SMSG_INSTANCE_RESET_FAILED for a map with
			// players inside (MiscHandler.cpp:1255,
			// Group.cpp:2206-2272); Go's handler DELETEs
			// those bind rows eagerly and sends the same
			// packets, while the logout save writes no
			// instance-bind rows and sends neither packet,
			// so a drop leaves the lockouts in place at next
			// login. No arm clears logoutAt, so dispatch it
			// here like the guild-info leg, then fall
			// through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_RESET_INSTANCES) && state.authed && !hookBlocked {
				if !state.handleResetInstances(ctx, payload) {
					return
				}
			}
			// MSG_SET_DUNGEON_DIFFICULTY and CMSG_GMSURVEY_SUBMIT are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:940-941),
			// so the session update drains them before the ShouldLogOut
			// check — and the expiry logout does NOT subsume them.
			// The live difficulty arm drops invalid modes, a mode equal
			// to the current one, and any change from inside a dungeon;
			// a group leader's change is blocked whole when any member
			// is not in world or sits in a non-raid dungeon, and
			// otherwise resets the binds at the difficulty change and
			// sets the new difficulty (MiscHandler.cpp:1268-1325); Go's
			// handler DELETEs those bind rows and UPDATEs the groups
			// difficulty row eagerly and echoes the difficulty to
			// members, while the logout save writes no bind rows and
			// no group difficulty, so a drop leaves the binds unreset
			// and the difficulty unchanged at next login. The live
			// survey arm INSERTs the gm_survey and gm_subsurvey rows
			// in one transaction (TicketHandler.cpp:194-240); Go's
			// handler commits the same rows eagerly, while the logout
			// save writes no survey rows, so a drop loses the survey
			// outright. Neither arm clears logoutAt, so dispatch them
			// here like the reset-instances leg, then fall through to
			// the expiry logout below; both handlers return true on
			// every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_SET_DUNGEON_DIFFICULTY) && state.authed && !hookBlocked {
				if !state.handleSetDungeonDifficulty(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GMSURVEY_SUBMIT) && state.authed && !hookBlocked {
				if !state.handleGMSurveySubmit(ctx, payload) {
					return
				}
			}
			// CMSG_SOCKET_GEMS is STATUS_LOGGEDIN, PROCESS_INPLACE
			// (Opcodes.cpp:970), so the session update drains it
			// before the ShouldLogOut check — and the expiry logout
			// does NOT subsume it. The live arm validates the
			// socket/color/meta gates and the unique-equipped and
			// limit-category checks, then socketing consumes the
			// gems and sets the socket enchantments plus the
			// socket-bonus/meta-bonus state (ItemHandler.cpp:947-
			// 1142); Go's handler UPDATEs the item_instance
			// enchantments row eagerly and DELETEs the consumed
			// gem rows, while the logout save writes no
			// item_instance enchantment rows and no
			// character_inventory rows outside the buyback clear,
			// so a drop leaves the item unsocketed and the gems
			// unconsumed at next login. No arm clears logoutAt,
			// so dispatch it here like the gmsurvey leg, then
			// fall through to the expiry logout below; the
			// handler returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SOCKET_GEMS) && state.authed && !hookBlocked {
				if !state.handleSocketGems(ctx, payload) {
					return
				}
			}
			// CMSG_ARENA_TEAM_QUERY and CMSG_ARENA_TEAM_ROSTER are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:
			// 974, 976), so the session update drains them before
			// the ShouldLogOut check — and the expiry logout does
			// NOT subsume them. Both are pure reads: query answers
			// SMSG_ARENA_TEAM_QUERY_RESPONSE plus SMSG_ARENA_TEAM_
			// STATS (ArenaTeamHandler.cpp:61-72), roster answers
			// SMSG_ARENA_TEAM_ROSTER (:75-83), and the logout
			// sends none of the three, so a drop leaves the query
			// unanswered. Neither arm clears logoutAt, so dispatch
			// them here like the socket-gems leg, then fall
			// through to the expiry logout below. Query returns
			// true on every path; roster returns false only on a
			// failed roster write, where returning matches the
			// normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_QUERY) && state.authed && !hookBlocked {
				if !state.handleArenaTeamQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_ROSTER) && state.authed && !hookBlocked {
				if !state.handleArenaTeamRoster(ctx, payload) {
					return
				}
			}
			// CMSG_ARENA_TEAM_INVITE, CMSG_ARENA_TEAM_ACCEPT,
			// CMSG_ARENA_TEAM_DECLINE and CMSG_ARENA_TEAM_LEAVE are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:
			// 978, 980-982), so the session update drains them
			// before the ShouldLogOut check — and the expiry
			// logout does NOT subsume them. Invite gates on the
			// target existing, max level, team membership and
			// permissions, ignore/faction/already-in/already-
			// invited/full, then sets the target session's
			// invited team id and sends SMSG_ARENA_TEAM_INVITE
			// (ArenaTeamHandler.cpp:86-168); the logout sends no
			// invite and touches no other session's invited
			// field, so a drop loses the invite outright.
			// Accept INSERTs the arena_team_member row, DELETEs
			// the joiner's arena petition rows, sets the live
			// slot and broadcasts the join event (:170-201);
			// the logout save writes no arena_team_member or
			// petition rows and sends no join event, so a drop
			// leaves the player unjoined. Decline only clears
			// the own session's invited id (:203-208), which
			// dies with the session anyway, so dispatch changes
			// no observable state — the leg is drain-order
			// fidelity, like the set-active-mover leg. Leave
			// gates on in-arena, captain-with-members and the
			// queue lock, then DELETEs the member row (or
			// disbands team and members for a solo captain)
			// and broadcasts the leave event (:211-261); the
			// logout writes no arena rows and sends neither
			// broadcast, so a drop leaves the membership
			// intact. None of the four arms clears logoutAt,
			// so dispatch them here like the roster leg, then
			// fall through to the expiry logout below; all
			// four handlers return true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_INVITE) && state.authed && !hookBlocked {
				if !state.handleArenaTeamInvite(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_ACCEPT) && state.authed && !hookBlocked {
				if !state.handleArenaTeamAccept(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_DECLINE) && state.authed && !hookBlocked {
				if !state.handleArenaTeamDecline(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_LEAVE) && state.authed && !hookBlocked {
				if !state.handleArenaTeamLeave(ctx, payload) {
					return
				}
			}
			// CMSG_ARENA_TEAM_REMOVE, CMSG_ARENA_TEAM_DISBAND and
			// CMSG_ARENA_TEAM_LEADER are STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:983-985), so the
			// session update drains them before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// them. Remove gates on team validity, captain
			// permissions, member existence, not-the-captain,
			// the queue lock and not-fighting, then DelMember
			// DELETEs the member row, sends QUIT_S to the
			// removed member and broadcasts REMOVE_SSS
			// (ArenaTeamHandler.cpp:298-359); the logout save
			// writes no arena_team_member rows and sends
			// neither packet, so a drop leaves the membership
			// intact. Disband gates on captain, the queue lock
			// and not-fighting, then Disband DELETEs the team
			// and member rows and sends QUIT_S per member
			// (:266-296, ArenaTeam.cpp:374-383); the logout
			// deletes no arena rows, so a drop leaves the team
			// standing. Leader gates on captain permissions and
			// member existence and not-already-captain, then
			// SetCaptain UPDATEs captainGuid, flips both
			// captains' live flags and broadcasts
			// LEADER_CHANGED_SSS (:361-402); the logout save
			// writes no captainGuid, so a drop leaves the old
			// captain in place. None of the three arms clears
			// logoutAt, so dispatch them here like the leave
			// leg, then fall through to the expiry logout
			// below; all three handlers return true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_REMOVE) && state.authed && !hookBlocked {
				if !state.handleArenaTeamRemove(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_DISBAND) && state.authed && !hookBlocked {
				if !state.handleArenaTeamDisband(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ARENA_TEAM_LEADER) && state.authed && !hookBlocked {
				if !state.handleArenaTeamLeader(ctx, payload) {
					return
				}
			}
			// CMSG_BATTLEMASTER_JOIN_ARENA is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:987), so the
			// session update drains it before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// it. The live arm gates on not-already-in-BG,
			// an interactable battlemaster, a known arena
			// slot and a level bracket, then takes the arena
			// queue slot and answers STATUS_WAIT_QUEUE
			// (solo arm) or answers every group member
			// (group arm; BattleGroundHandler.cpp:610-789);
			// the logout's own leave leg clears a queue slot
			// but sends no queue-status or error answer
			// (LFG, join-failed, not-in-team), so a drop
			// leaves the join unanswered and the slot
			// untaken. No arm clears logoutAt, so dispatch
			// it here like the leader leg, then fall through
			// to the expiry logout below; the handler
			// returns true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_BATTLEMASTER_JOIN_ARENA) && state.authed && !hookBlocked {
				if !state.handleBattlemasterJoinArena(ctx, payload) {
					return
				}
			}
			// CMSG_LFG_JOIN, CMSG_LFG_LEAVE, CMSG_SEARCH_LFG_JOIN
			// and CMSG_SEARCH_LFG_LEAVE are STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:991-994), so the
			// session update drains them before the ShouldLogOut
			// check — and the expiry logout does NOT subsume
			// them. The join arm gates on the dungeon-finder /
			// raid-browser option, a grouped non-leader in a full
			// or non-LFG group, and the dungeon/role gates, then
			// takes the queue slot and answers the join result
			// (LFGHandler.cpp:51-76, LFGMgr.cpp:405-557); the
			// logout enqueues nothing and sends no join result,
			// so a drop leaves the player unqueued and the join
			// unanswered. The leave arm gates on group leader,
			// then leaves the queue (LFGHandler.cpp:78-88,
			// LFGMgr.cpp:714-751); the logout clears no LFG
			// queue entry, so a drop leaves the player queued.
			// The search arms read the raid entry and do nothing
			// else in both (LFGHandler.cpp:259-275, bodies
			// commented out), so their legs are drain-order
			// fidelity, like the arena-team-decline leg. None
			// of the four arms clears logoutAt, so dispatch
			// them here like the arena leg, then fall through
			// to the expiry logout below; the join arm returns
			// false only on a failed join-result write, where
			// returning matches the normal dispatch's
			// write-failure arm, and the other three return
			// true on every path.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LFG_JOIN) && state.authed && !hookBlocked {
				if !state.handleLFGJoin(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LFG_LEAVE) && state.authed && !hookBlocked {
				if !state.handleLFGLeave() {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SEARCH_LFG_JOIN) && state.authed && !hookBlocked {
				if !state.handleSearchLfgJoin(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SEARCH_LFG_LEAVE) && state.authed && !hookBlocked {
				if !state.handleSearchLfgLeave(ctx, payload) {
					return
				}
			}
			// CMSG_LFG_PROPOSAL_RESULT, CMSG_SET_LFG_COMMENT and
			// CMSG_LFG_SET_ROLES are STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:997, 1001, 1005),
			// so the session update drains them before the
			// ShouldLogOut check — and the expiry logout does
			// NOT subsume them. The proposal arm records the
			// vote (LFGHandler.cpp:92-106, LFGMgr.cpp:1175):
			// a deny removes the proposal with the decline
			// notify, an accept counts toward success, which
			// sends GROUP_FOUND/REMOVED updates, forms the
			// new group and drops the queue entries. The
			// expiry logout is a clean logout, so its LFG leg
			// (lfgOnPlayerLogout, disconnected=false) declines
			// a groupless proposal — the opposite of an accept
			// — and does nothing for a grouped player, so a
			// drop inverts an accept and loses a grouped deny.
			// The comment arm writes the server-wide comment
			// store (LFGHandler.cpp:122-132, LFGMgr.cpp:1984),
			// which the logout never touches, so a drop loses
			// the comment outright. The roles arm answers a
			// live role check with the chosen roles, sending
			// role-chosen/role-check-update packets and, on
			// FINISHED, queueing the group (LFGHandler.cpp:
			// 104-121, LFGMgr.cpp:797); the clean-logout leg
			// aborts a role check only on disconnect, so a drop
			// leaves the check pending and the group unqueued.
			// None of the three arms clears logoutAt, so
			// dispatch them here like the search legs, then
			// fall through to the expiry logout below; all
			// three handlers return true on every path, so
			// the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LFG_PROPOSAL_RESULT) && state.authed && !hookBlocked {
				if !state.handleLfgProposalResult(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_LFG_COMMENT) && state.authed && !hookBlocked {
				if !state.handleSetLfgComment(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LFG_SET_ROLES) && state.authed && !hookBlocked {
				if !state.handleLfgSetRoles(ctx, payload) {
					return
				}
			}
			// CMSG_LFG_SET_BOOT_VOTE, CMSG_LFD_PLAYER_LOCK_INFO_REQUEST,
			// CMSG_LFG_TELEPORT and CMSG_LFD_PARTY_LOCK_INFO_REQUEST are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:1007,
			// 1009, 1011, 1012), so the session update drains them before
			// the ShouldLogOut check — and the expiry logout does NOT
			// subsume them. The boot-vote arm records the vote
			// (LFGHandler.cpp:133, LFGMgr.cpp:1439): on a decided
			// outcome it notifies the voters and, on exactly the
			// needed agrees, kicks the victim and spends a kick; the
			// clean-logout leg is a no-op for a grouped player
			// (lfgOnPlayerLogout, disconnected=false), so a drop
			// loses the vote outright and leaves a decidable boot
			// pending until its 120s expiry, which ends without a
			// kick. The two lock-info arms are pure query answers
			// (LFGHandler.cpp:154, 225) sending SMSG_LFG_PLAYER_INFO
			// and SMSG_LFG_PARTY_INFO, which the logout never sends,
			// so a drop loses the answer outright; the party arm is
			// a silent no-op without a group in both. The teleport
			// arm moves the player into the dungeon or back to the
			// entry point (LFGHandler.cpp:144, LFGMgr.cpp:1507),
			// with a denied packet on error; the logout teleports
			// nowhere, so a drop leaves the player logging out at
			// the pre-teleport position instead of the destination.
			// None of the four arms clears logoutAt, so dispatch
			// them here like the roles leg, then fall through to
			// the expiry logout below; all four handlers return
			// true on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_LFG_SET_BOOT_VOTE) && state.authed && !hookBlocked {
				if !state.handleLfgSetBootVote(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LFD_PLAYER_LOCK_INFO_REQUEST) && state.authed && !hookBlocked {
				if !state.handleLfdPlayerLockInfoRequest(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LFG_TELEPORT) && state.authed && !hookBlocked {
				if !state.handleLfgTeleport(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LFD_PARTY_LOCK_INFO_REQUEST) && state.authed && !hookBlocked {
				if !state.handleLfdPartyLockInfoRequest(ctx, payload) {
					return
				}
			}
			// CMSG_SET_TITLE, MSG_INSPECT_ARENA_TEAMS and
			// CMSG_SET_TAXI_BENCHMARK_MODE are STATUS_LOGGEDIN
			// (Opcodes.cpp:1015, 1018, 1036), so the session update
			// drains them before the ShouldLogOut check — and the
			// expiry logout does NOT subsume them. The title arm
			// writes PLAYER_CHOSEN_TITLE (MiscHandler.cpp:1236):
			// a known title sets it, an out-of-range value clears
			// it, and the logout save would persist the old value,
			// so a drop loses the change and skips the values
			// broadcast. The inspect arm is a pure query answer
			// (ArenaTeamHandler.cpp:32): one inspect packet per
			// arena team of a nearby, non-hostile, online target,
			// which the logout never sends, so a drop loses the
			// answer outright. The benchmark arm sets or clears
			// PLAYER_FLAGS_TAXI_BENCHMARK (MiscHandler.cpp:1403),
			// which the logout never touches, so a drop loses
			// the flag change and its player update. (CMSG_CANCEL_
			// MOUNT_AURA, 0x375, needs no new leg: the cancel
			// family above already dispatches it.) None of the
			// three arms clears logoutAt, so dispatch them here
			// like the party-lock leg, then fall through to the
			// expiry logout below; all three handlers return
			// true on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_TITLE) && state.authed && !hookBlocked {
				if !state.handleSetTitle(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_INSPECT_ARENA_TEAMS) && state.authed && !hookBlocked {
				if !state.handleInspectArenaTeams(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_TAXI_BENCHMARK_MODE) && state.authed && !hookBlocked {
				if !state.handleSetTaxiBenchmarkMode(ctx, payload) {
					return
				}
			}
			// CMSG_REALM_SPLIT, CMSG_VOICE_SESSION_ENABLE, CMSG_COMPLAIN,
			// CMSG_CHANNEL_DISPLAY_LIST, CMSG_SET_ACTIVE_VOICE_CHANNEL,
			// CMSG_GET_CHANNEL_MEMBER_COUNT and CMSG_CHANNEL_VOICE_ON are
			// drained before the ShouldLogOut check: realm-split and the
			// two voice slots are STATUS_AUTHED, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:1039, 1074, 1110) and the rest are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:1098,
			// 1109, 1111, 1113), and the expiry logout does NOT subsume
			// them. The realm-split arm answers SMSG_REALM_SPLIT
			// (MiscHandler.cpp:1192), which the logout never sends.
			// The complain arm answers SMSG_COMPLAIN_RESULT(0)
			// (MiscHandler.cpp:1151), which the logout never sends.
			// The display-list arm answers the channel list or the
			// not-member notice (ChannelHandler.cpp:315, 128), and the
			// member-count arm answers SMSG_CHANNEL_MEMBER_COUNT for a
			// joined channel (ChannelHandler.cpp:321); the logout
			// sends neither. The voice-session-enable, active-voice-
			// channel and voice-on arms are parse-and-log no-ops in
			// C++ (VoiceChatHandler.cpp:23, 31, 37) and in Go, so
			// these legs are drain-order fidelity, like the
			// arena-team-decline leg. (CMSG_TIME_SYNC_RESP, 0x391,
			// needs no leg: STATUS_LOGGEDIN but PROCESS_THREADSAFE,
			// so the session filter drops it while the player is in
			// world and Map::Update runs only after UpdateSessions
			// (World.cpp:2418 vs 2462) — the drop stands deliberately,
			// like taxi-express.) None of the arms clears logoutAt,
			// so dispatch them here like the set-title leg, then
			// fall through to the expiry logout below; the
			// realm-split, complain and display-list handlers
			// return false only on a failed answer write, where
			// returning matches the normal dispatch's write-failure
			// arm, and the other four return true on every path.
			if header.Opcode == uint32(protocol.OpcodeCMSG_REALM_SPLIT) && state.authed && !hookBlocked {
				if !state.handleRealmSplit(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_VOICE_SESSION_ENABLE) && state.authed && !hookBlocked {
				if !state.handleVoiceSessionEnable(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_COMPLAIN) && state.authed && !hookBlocked {
				if !state.handleComplain(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_DISPLAY_LIST) && state.authed && !hookBlocked {
				if !state.handleChannelList(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_ACTIVE_VOICE_CHANNEL) && state.authed && !hookBlocked {
				if !state.handleSetActiveVoiceChannel(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GET_CHANNEL_MEMBER_COUNT) && state.authed && !hookBlocked {
				if !state.handleGetChannelMemberCount(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_VOICE_ON) && state.authed && !hookBlocked {
				if !state.handleChannelVoiceOn(ctx, payload) {
					return
				}
			}
			// CMSG_REPORT_PVP_AFK, CMSG_GUILD_BANKER_ACTIVATE and
			// CMSG_GUILD_BANK_QUERY_TAB are drained before the
			// ShouldLogOut check: all three are STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1127, 1129, 1130),
			// and the expiry logout does NOT subsume them. The
			// report arm records the reporter on the TARGET's
			// session and casts Idle (43680) at 3 reports
			// (BattleGroundHandler.cpp:795, Player.cpp:22524),
			// which survives the reporter's logout, so a drop
			// loses the report outright. The banker-activate
			// arm answers the bank tabs list, or the
			// not-in-guild command result (GuildHandler.cpp:251),
			// and the query-tab arm answers the tab content
			// (GuildHandler.cpp:271); the logout sends neither.
			// (0x3D7-0x3E3 are STATUS_NEVER/SMSG and need no
			// leg; 0x3E5 is SMSG.) None of the arms clears
			// logoutAt, so dispatch them here like the
			// channel-voice-on leg, then fall through to the
			// expiry logout below; the report arm returns true
			// on every path, and the two bank arms return false
			// only on a failed answer write, where returning
			// matches the normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_REPORT_PVP_AFK) && state.authed && !hookBlocked {
				if !state.handleReportPvPAfk(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_BANKER_ACTIVATE) && state.authed && !hookBlocked {
				if !state.handleGuildBankerActivate(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_BANK_QUERY_TAB) && state.authed && !hookBlocked {
				if !state.handleGuildBankQueryTab(ctx, payload) {
					return
				}
			}
			// CMSG_GUILD_BANK_SWAP_ITEMS, CMSG_GUILD_BANK_BUY_TAB,
			// CMSG_GUILD_BANK_UPDATE_TAB, CMSG_GUILD_BANK_DEPOSIT_MONEY,
			// CMSG_GUILD_BANK_WITHDRAW_MONEY, MSG_GUILD_BANK_LOG_QUERY and
			// CMSG_SET_CHANNEL_WATCH are drained before the
			// ShouldLogOut check: all seven are STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1132-1138), and the
			// expiry logout does NOT subsume them. The swap arm moves
			// items bank<->bank or bank<->inventory
			// (GuildHandler.cpp:305), the buy-tab arm purchases a tab
			// (GuildHandler.cpp:340), the update-tab arm renames and
			// re-icons a tab (GuildHandler.cpp:349), the deposit and
			// withdraw arms move money in and out of the guild bank
			// (GuildHandler.cpp:284, 295), and the log-query arm
			// answers the tab log (GuildHandler.cpp:360); the logout
			// moves no items, buys no tab, renames nothing, moves no
			// money and sends no log packet. The channel-watch arm is
			// a pure parse no-op on both sides — the C++ JoinNotify
			// call is commented out (ChannelHandler.cpp:343) — so the
			// leg is drain-order fidelity, like the
			// voice-session-enable leg. None of the arms clears
			// logoutAt, so dispatch them here like the query-tab
			// leg, then fall through to the expiry logout below;
			// the swap/buy/update/deposit/withdraw/channel-watch arms
			// return true on every path, and the log-query arm
			// returns false only on a failed answer write, where
			// returning matches the normal dispatch's write-failure
			// arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_BANK_SWAP_ITEMS) && state.authed && !hookBlocked {
				if !state.handleGuildBankSwapItems(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_BANK_BUY_TAB) && state.authed && !hookBlocked {
				if !state.handleGuildBankBuyTab(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_BANK_UPDATE_TAB) && state.authed && !hookBlocked {
				if !state.handleGuildBankUpdateTab(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_BANK_DEPOSIT_MONEY) && state.authed && !hookBlocked {
				if !state.handleGuildBankDepositMoney(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_BANK_WITHDRAW_MONEY) && state.authed && !hookBlocked {
				if !state.handleGuildBankWithdrawMoney(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_GUILD_BANK_LOG_QUERY) && state.authed && !hookBlocked {
				if !state.handleGuildBankLogQuery(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_CHANNEL_WATCH) && state.authed && !hookBlocked {
				if !state.handleSetChannelWatch(ctx, payload) {
					return
				}
			}
			// CMSG_CLEAR_CHANNEL_WATCH (0x3F3) and CMSG_SET_TITLE_SUFFIX
			// (0x3F7) need no leg: both are STATUS_NEVER with
			// Handle_NULL (Opcodes.cpp:1142, 1146), so the C++ drain
			// hits the STATUS_NEVER arm (WorldSession.cpp:394-401),
			// logs the disallowed opcode and calls no handler, and
			// Go drops both as null opcodes with no hooks fired;
			// 0x3F0-0x3F2, 0x3F4-0x3F6 are SMSG STATUS_NEVER and need
			// no leg either. CMSG_SPELLCLICK (0x3F8) is drained
			// before the ShouldLogOut check: STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:1147), and
			// WorldSessionFilter passes INPLACE unconditionally
			// (WorldSession.cpp:92-104). The click arm resolves the
			// creature/pet/vehicle, checks the spellclick rows,
			// requirements and conditions, then casts the row's spell
			// or seats the clicker (SpellHandler.cpp:616,
			// Unit.cpp:12982); the logout casts nothing and seats
			// nobody, so a drop loses the cast or the vehicle entry
			// outright. The arm clears no logoutAt, so dispatch it
			// here like the channel-watch leg, then fall through to
			// the expiry logout below; the handler returns true on
			// every path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_SPELLCLICK) && state.authed && !hookBlocked {
				if !state.handleSpellClick(ctx, payload) {
					return
				}
			}
			// MSG_GUILD_PERMISSIONS (0x3FD), MSG_GUILD_BANK_MONEY_WITHDRAWN
			// (0x3FE) and MSG_GUILD_EVENT_LOG_QUERY (0x3FF) are drained
			// before the ShouldLogOut check: all three are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:1152-1154),
			// and the expiry logout does NOT subsume them. The
			// permissions arm answers the rank rights, gold limit and
			// per-tab rights (GuildHandler.cpp:244), the money-withdrawn
			// arm answers the remaining daily money allowance
			// (GuildHandler.cpp:238), and the event-log arm answers the
			// guild event log (GuildHandler.cpp:230); the logout sends
			// none of the three packets, so a drop leaves each query
			// unanswered outright. Guildless players are silent in both:
			// the C++ arms gate on a non-null guild and the Go arms on
			// a non-zero guild id. None of the arms clears logoutAt, so
			// dispatch them here like the spellclick leg, then fall
			// through to the expiry logout below; all three handlers
			// return true on every path, so the write-failure arm
			// never fires.
			if header.Opcode == uint32(protocol.OpcodeMSG_GUILD_PERMISSIONS) && state.authed && !hookBlocked {
				if !state.handleGuildPermissions(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_GUILD_BANK_MONEY_WITHDRAWN) && state.authed && !hookBlocked {
				if !state.handleGuildBankMoneyWithdrawn(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_GUILD_EVENT_LOG_QUERY) && state.authed && !hookBlocked {
				if !state.handleGuildEventLogQuery(ctx, payload) {
					return
				}
			}
			// CMSG_GET_MIRRORIMAGE_DATA (0x401), MSG_QUERY_GUILD_BANK_TEXT
			// (0x40A) and CMSG_SET_GUILD_BANK_TEXT (0x40B) are drained
			// before the ShouldLogOut check: all three are
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:1156,
			// 1165-1166), and the expiry logout does NOT subsume them.
			// The mirror-image arm answers the clone-caster appearance
			// (SpellHandler.cpp:634), the bank-text-query arm answers
			// the tab text (GuildHandler.cpp:368), and the set-text arm
			// persists the tab text and broadcasts it to online guild
			// members (GuildHandler.cpp:376); the logout sends no
			// mirror-image packet, answers no tab text and persists
			// nothing, so a drop loses the reply or the edit outright.
			// Guildless players are silent in both: the C++ arms gate
			// on a non-null guild and the Go arms on a non-zero guild
			// id (the mirror-image arm additionally needs a live
			// CLONE_CASTER aura). None of the arms clears logoutAt, so
			// dispatch them here like the guild-event-log leg, then
			// fall through to the expiry logout below; all three
			// handlers return true on every path, so the write-failure
			// arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GET_MIRRORIMAGE_DATA) && state.authed && !hookBlocked {
				if !state.handleGetMirrorImageData(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeMSG_QUERY_GUILD_BANK_TEXT) && state.authed && !hookBlocked {
				if !state.handleQueryGuildBankText(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SET_GUILD_BANK_TEXT) && state.authed && !hookBlocked {
				if !state.handleSetGuildBankText(ctx, payload) {
					return
				}
			}
			// CMSG_GRANT_LEVEL (0x40D), CMSG_DECLINE_CHANNEL_INVITE (0x410),
			// CMSG_TOTEM_DESTROYED (0x414) and
			// CMSG_QUESTGIVER_STATUS_MULTIPLE_QUERY (0x417) are drained
			// before the ShouldLogOut check: all four are STATUS_LOGGEDIN
			// (Opcodes.cpp:1168, 1171, 1175, 1178), and the expiry logout
			// does NOT subsume them. The grant-level arm answers the
			// failure packet to the granter or proposes the grant to the
			// target (ReferAFriendHandler.cpp:24); the decline arm is a
			// pure no-op in both, so the leg is drain-order fidelity,
			// like the voice-session-enable leg; the totem arm unsummons
			// the slotted totem (SpellHandler.cpp:582), which the logout
			// never does as a slot-targeted destroy; and the
			// questgiver-multiple arm answers SMSG_QUESTGIVER_STATUS_MULTIPLE
			// (QuestHandler.cpp:669), which the logout never sends, so a
			// drop loses the reply or the grant proposal outright. None
			// of the arms clears logoutAt, so dispatch them here like
			// the set-guild-bank-text leg, then fall through to the
			// expiry logout below; the grant-level, decline and totem
			// handlers return true on every path, and the
			// questgiver-multiple arm returns false only on a failed
			// answer write, where returning matches the normal
			// dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GRANT_LEVEL) && state.authed && !hookBlocked {
				if !state.handleGrantLevel(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_DECLINE_CHANNEL_INVITE) && state.authed && !hookBlocked {
				if !state.handleDeclineChannelInvite(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_TOTEM_DESTROYED) && state.authed && !hookBlocked {
				if !state.handleTotemDestroyed(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUESTGIVER_STATUS_MULTIPLE_QUERY) && state.authed && !hookBlocked {
				if !state.handleQuestgiverStatusMultipleQuery(ctx, payload) {
					return
				}
			}
			// CMSG_ACCEPT_LEVEL_GRANT (0x420), CMSG_ALTER_APPEARANCE (0x426),
			// CMSG_CALENDAR_GET_CALENDAR (0x429), CMSG_CALENDAR_GET_EVENT
			// (0x42A) and CMSG_CALENDAR_GUILD_FILTER (0x42B) are drained
			// before the ShouldLogOut check: all five are STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1187, 1193, 1199-1201), and
			// the expiry logout does NOT subsume them. The accept arm spends
			// one granter grantable level and gives the acceptor a level
			// (ReferAFriendHandler.cpp:67); the alter arm charges the barber
			// cost, applies the new hair/face/skin and stands the player up
			// (CharacterHandler.cpp:1274), which the logout save would
			// persist only in its pre-alter form; the get-calendar arm
			// answers SMSG_CALENDAR_SEND_CALENDAR (CalendarHandler.cpp:56)
			// and the get-event arm answers the event or the invalid-event
			// result (:181), which the logout never sends; and the
			// guild-filter arm mass-invites matching guild members to the
			// event (:194), which the logout never does. None of the arms
			// clears logoutAt, so dispatch them here like the
			// questgiver-multiple leg, then fall through to the expiry
			// logout below; the accept and alter handlers return true on
			// every path, and the calendar arms return false only on a
			// failed answer write, where returning matches the normal
			// dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_ACCEPT_LEVEL_GRANT) && state.authed && !hookBlocked {
				if !state.handleAcceptLevelGrant(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ALTER_APPEARANCE) && state.authed && !hookBlocked {
				if !state.handleAlterAppearance(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_GET_CALENDAR) && state.authed && !hookBlocked {
				if !state.handleCalendarGetCalendar(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_GET_EVENT) && state.authed && !hookBlocked {
				if !state.handleCalendarGetEvent(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_GUILD_FILTER) && state.authed && !hookBlocked {
				if !state.handleCalendarGuildFilter(ctx, payload) {
					return
				}
			}
			// CMSG_CALENDAR_ARENA_TEAM (0x42C), CMSG_CALENDAR_ADD_EVENT (0x42D) and
			// CMSG_CALENDAR_UPDATE_EVENT (0x42E) are drained before the ShouldLogOut check:
			// all three are STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:1199-1201),
			// and the expiry logout does NOT subsume them. The arena-team arm mass-invites
			// the team's members to the event (CalendarHandler.cpp:210); the add-event arm
			// creates the event and its invites, answering the past/guild/cap/cooldown
			// errors (:221), which the logout never does; and the update-event arm rewrites
			// the event and alerts its relatives, or answers the invalid-event result
			// (:351), which the logout never sends. None of the arms clears logoutAt, so
			// dispatch them here like the guild-filter leg, then fall through to the expiry
			// logout below; the arena-team arm returns false only on a failed answer write,
			// and the add/update arms return false only on a failed command-result write,
			// where returning matches the normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_ARENA_TEAM) && state.authed && !hookBlocked {
				if !state.handleCalendarArenaTeam(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_ADD_EVENT) && state.authed && !hookBlocked {
				if !state.handleCalendarAddEvent(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_UPDATE_EVENT) && state.authed && !hookBlocked {
				if !state.handleCalendarUpdateEvent(ctx, payload) {
					return
				}
			}
			// CMSG_CALENDAR_REMOVE_EVENT (0x42F), CMSG_CALENDAR_COPY_EVENT (0x430) and
			// CMSG_CALENDAR_EVENT_INVITE (0x431) are drained before the ShouldLogOut check:
			// all three are STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:1202-1204),
			// and the expiry logout does NOT subsume them. The remove-event arm deletes
			// the event and its invites, alerting its relatives and mailing every
			// invitee except the remover (CalendarHandler.cpp:409, CalendarMgr.cpp:217),
			// or answers the invalid-event result, which the logout never does; the
			// copy-event arm copies the event and its invites, answering the
			// past/access/cap/cooldown errors (:420), which the logout never does;
			// and the invite arm adds the invite or sends the pre-invite packet,
			// answering the not-found/not-allied/ignoring/no-guild-invites/
			// event-invalid errors (:507), which the logout never sends. None of
			// the arms clears logoutAt, so dispatch them here like the
			// update-event leg, then fall through to the expiry logout below; the
			// remove/copy arms return false only on a failed command-result
			// write, and the invite arm only on a failed answer write, where
			// returning matches the normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_REMOVE_EVENT) && state.authed && !hookBlocked {
				if !state.handleCalendarRemoveEvent(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_COPY_EVENT) && state.authed && !hookBlocked {
				if !state.handleCalendarCopyEvent(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_INVITE) && state.authed && !hookBlocked {
				if !state.handleCalendarEventInvite(ctx, payload) {
					return
				}
			}
			// CMSG_CALENDAR_EVENT_RSVP (0x432), CMSG_CALENDAR_EVENT_REMOVE_INVITE (0x433),
			// CMSG_CALENDAR_EVENT_STATUS (0x434) and CMSG_CALENDAR_EVENT_MODERATOR_STATUS (0x435)
			// are drained before the ShouldLogOut check: all four are STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1205-1208), and the expiry logout does NOT
			// subsume them. The rsvp arm sets the invite's status and status time, then
			// answers the event status and clears the responder's pending action, or
			// answers the locked/no-invite/event-invalid result (CalendarHandler.cpp:630);
			// the remove-invite arm deletes the invite, alerting the removed invitee
			// and broadcasting the removal, or answers the delete-creator/no-invite
			// result (:667); the status arm sets the invite's status without touching
			// its status time, then answers the event status and clears the invitee's
			// pending action, or answers the no-invite/event-invalid result (:696);
			// and the moderator-status arm sets the invite's rank and alerts the
			// relatives, or answers the no-invite/event-invalid result (:730) — none of
			// which the logout does. None of the arms clears logoutAt, so dispatch
			// them here like the invite leg, then fall through to the expiry logout
			// below; all four return false only on a failed command-result write,
			// where returning matches the normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_RSVP) && state.authed && !hookBlocked {
				if !state.handleCalendarEventRSVP(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_REMOVE_INVITE) && state.authed && !hookBlocked {
				if !state.handleCalendarEventRemoveInvite(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_STATUS) && state.authed && !hookBlocked {
				if !state.handleCalendarEventStatus(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_MODERATOR_STATUS) && state.authed && !hookBlocked {
				if !state.handleCalendarEventModeratorStatus(ctx, payload) {
					return
				}
			}
			// CMSG_CALENDAR_COMPLAIN (0x446), CMSG_CALENDAR_GET_NUM_PENDING (0x447) and
			// CMSG_UPDATE_MISSILE_TRAJECTORY (0x462) are drained before the ShouldLogOut
			// check: all three are STATUS_LOGGEDIN, PROCESS_THREADUNSAFE
			// (Opcodes.cpp:1225-1226, 1253), and the expiry logout does NOT subsume
			// them. The complain arm is drain-order fidelity only: the C++ body
			// only logs the event and complain GUID and asks "what to do with
			// complains?" (CalendarHandler.cpp:760), and the Go handler mirrors it
			// with a debug log; the get-num-pending arm answers
			// SMSG_CALENDAR_SEND_NUM_PENDING with the player's pending-invite count
			// (CalendarHandler.cpp:774), which the logout never sends; and the
			// missile-trajectory arm rewrites the in-flight generic spell's src/dst,
			// elevation and speed, then runs the moveStop movement packet
			// (MiscHandler.cpp:1545), which the logout never does. None of the
			// three arms clears logoutAt (zero logoutAt references in calendar.go
			// and spells.go), so dispatch them here like the moderator-status leg,
			// then fall through to the expiry logout below; the complain and
			// missile arms return true on every path, and the get-num-pending arm
			// returns false only on a failed answer write, where returning matches
			// the normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_COMPLAIN) && state.authed && !hookBlocked {
				if !state.handleCalendarComplain(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CALENDAR_GET_NUM_PENDING) && state.authed && !hookBlocked {
				if !state.handleCalendarGetNumPending(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_UPDATE_MISSILE_TRAJECTORY) && state.authed && !hookBlocked {
				if !state.handleUpdateMissileTrajectory(ctx, payload) {
					return
				}
			}
			// CMSG_COMPLETE_MOVIE (0x465), CMSG_QUERY_INSPECT_ACHIEVEMENTS (0x46B),
			// CMSG_DISMISS_CONTROLLED_VEHICLE (0x46D) and CMSG_REQUEST_VEHICLE_EXIT (0x476)
			// are drained before the ShouldLogOut check: all four are STATUS_LOGGEDIN
			// (Opcodes.cpp:1256, 1262, 1264, 1273; complete-movie is PROCESS_THREADUNSAFE,
			// the other three PROCESS_INPLACE like the spellclick leg), and the expiry
			// logout does NOT subsume them. The complete-movie arm clears the player's
			// movie flag (MiscHandler.cpp:969); the query-inspect arm answers
			// SMSG_RESPOND_INSPECT_ACHIEVEMENTS for a nearby non-hostile target
			// (MiscHandler.cpp:1415); the dismiss arm stores the packet's movement info
			// then exits the controlled vehicle (VehicleHandler.cpp:27); and the
			// vehicle-exit arm exits the vehicle when its seat permits it (:190) —
			// none of which the logout does. None of the four arms clears logoutAt, so
			// dispatch them here like the missile-trajectory leg, then fall through to
			// the expiry logout below; the complete-movie, dismiss and vehicle-exit arms
			// return true on every path, and the query-inspect arm returns false only on
			// a failed answer write, where returning matches the normal dispatch's
			// write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_COMPLETE_MOVIE) && state.authed && !hookBlocked {
				if !state.handleCompleteMovie(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_QUERY_INSPECT_ACHIEVEMENTS) && state.authed && !hookBlocked {
				if !state.handleQueryInspectAchievements(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_DISMISS_CONTROLLED_VEHICLE) && state.authed && !hookBlocked {
				if !state.handleDismissControlledVehicle(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_EXIT) && state.authed && !hookBlocked {
				if !state.handleRequestVehicleExit(ctx, payload) {
					return
				}
			}
			// CMSG_REQUEST_VEHICLE_PREV_SEAT (0x477), CMSG_REQUEST_VEHICLE_NEXT_SEAT
			// (0x478), CMSG_REQUEST_VEHICLE_SWITCH_SEAT (0x479) and CMSG_PET_LEARN_TALENT
			// (0x47A) are drained before the ShouldLogOut check: all four are
			// STATUS_LOGGEDIN, PROCESS_INPLACE (Opcodes.cpp:1274-1277), like the
			// vehicle-exit leg, and the expiry logout does NOT subsume them. The
			// prev/next arms change the player's vehicle seat (VehicleHandler.cpp:74-77),
			// the switch-seat arm changes to a named seat or boards another unit's
			// vehicle through its spellclick rows (:108-123), and the pet arm learns
			// the talent and answers the talents info (PetHandler.cpp:852) — none of
			// which the logout does. None of the four arms clears logoutAt, so
			// dispatch them here, then fall through to the expiry logout below; all
			// four handlers return true on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_PREV_SEAT) && state.authed && !hookBlocked {
				if !state.handleRequestVehiclePrevSeat(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_NEXT_SEAT) && state.authed && !hookBlocked {
				if !state.handleRequestVehicleNextSeat(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_SWITCH_SEAT) && state.authed && !hookBlocked {
				if !state.handleRequestVehicleSwitchSeat(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PET_LEARN_TALENT) && state.authed && !hookBlocked {
				if !state.handlePetLearnTalent(ctx, payload) {
					return
				}
			}
			// CMSG_GAMEOBJ_REPORT_USE (0x481) and CMSG_REMOVE_GLYPH (0x48A) are
			// STATUS_LOGGEDIN, PROCESS_INPLACE, and CMSG_DISMISS_CRITTER (0x48D)
			// is STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:1284, 1293,
			// 1296), so the session update drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472), and the expiry logout does NOT
			// subsume them. The report-use arm runs the gameobject AI OnReportUse
			// or updates the USE_GAMEOBJECT achievement criteria
			// (SpellHandler.cpp:318); the remove-glyph arm removes the glyph's
			// granted aura, clears the slot and resends the talents info
			// (CharacterHandler.cpp:1341); the dismiss-critter arm unsummons the
			// player's tracked critter (PetHandler.cpp:40) — none of which the
			// logout does. None of the three arms clears logoutAt, so dispatch
			// them here, then fall through to the expiry logout below; all three
			// handlers return true on every path, so the write-failure arm never
			// fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GAMEOBJ_REPORT_USE) && state.authed && !hookBlocked {
				if !state.handleGameObjectReportUse(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_REMOVE_GLYPH) && state.authed && !hookBlocked {
				if !state.handleRemoveGlyph(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_DISMISS_CRITTER) && state.authed && !hookBlocked {
				if !state.handleDismissCritter(ctx, payload) {
					return
				}
			}
			// CMSG_AUCTION_LIST_PENDING_SALES (0x48F) is STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:1298), so the session update
			// drains it before the ShouldLogOut check (WorldSession.cpp:302-472),
			// and the expiry logout does NOT subsume it: the live arm always
			// answers SMSG_AUCTION_LIST_PENDING_SALES with a zero count
			// (AuctionHouseHandler.cpp:812-830, the per-sale loop commented out);
			// the logout sends none. CMSG_ENABLETAXI (0x493) needs no leg:
			// STATUS_LOGGEDIN but PROCESS_THREADSAFE (Opcodes.cpp:1302), so the
			// session filter drops it while the player is in world
			// (WorldSession.cpp:92-104) and Map::Update runs only after
			// UpdateSessions (World.cpp:2418 vs 2462) — the drop stands
			// deliberately, like the taxi trio. CMSG_CHANGE_SEATS_ON_CONTROLLED_VEHICLE
			// (0x49B) is STATUS_LOGGEDIN, PROCESS_INPLACE (Opcodes.cpp:1310), so
			// the drain runs it before ShouldLogOut; its arm changes the player's
			// vehicle seat or boards another unit's vehicle through its spellclick
			// rows (VehicleHandler.cpp:52-127), which the logout does not.
			// Neither dispatched arm clears logoutAt (zero logoutAt references in
			// auctionhouse.go and vehicle.go), so dispatch them here, then fall
			// through to the expiry logout below; the change-seats handler returns
			// true on every path, and the pending-sales arm returns false only on
			// a failed answer write, where returning matches the normal dispatch's
			// write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUCTION_LIST_PENDING_SALES) && state.authed && !hookBlocked {
				if !state.handleAuctionListPendingSales(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANGE_SEATS_ON_CONTROLLED_VEHICLE) && state.authed && !hookBlocked {
				if !state.handleChangeSeatsOnControlledVehicle(ctx, payload) {
					return
				}
			}
			// CMSG_HEARTH_AND_RESURRECT (0x49C), CMSG_PLAYER_VEHICLE_ENTER
			// (0x4A8) and CMSG_CONTROLLER_EJECT_PASSENGER (0x4A9) are all
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:1311,
			// 1323-1324), so the session update drains them before the
			// ShouldLogOut check (WorldSession.cpp:302-472), and the expiry
			// logout does NOT subsume them. The hearth arm repops,
			// resurrects and teleports a Wintergrasp-flagged player home, or
			// asks a battlefield-zone player to leave (MiscHandler.cpp:1505);
			// the vehicle-enter arm boards a nearby raid member's player
			// vehicle (VehicleHandler.cpp:129); the eject arm exits an
			// ejectable passenger from the controller's vehicle (:151) —
			// none of which the logout does. None of the three arms clears
			// logoutAt (zero logoutAt references in death.go and vehicle.go),
			// so dispatch them here, then fall through to the expiry logout
			// below; all three handlers return true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_HEARTH_AND_RESURRECT) && state.authed && !hookBlocked {
				if !state.handleHearthAndResurrect(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PLAYER_VEHICLE_ENTER) && state.authed && !hookBlocked {
				if !state.handlePlayerVehicleEnter(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CONTROLLER_EJECT_PASSENGER) && state.authed && !hookBlocked {
				if !state.handleControllerEjectPassenger(ctx, payload) {
					return
				}
			}
			// CMSG_ITEM_REFUND_INFO (0x4B3) and CMSG_ITEM_REFUND (0x4B4)
			// are both STATUS_LOGGEDIN, PROCESS_INPLACE
			// (Opcodes.cpp:1334-1337), so the session update drains
			// them before the ShouldLogOut check
			// (WorldSession.cpp:302-472), and the expiry logout
			// does NOT subsume them. The refund-info arm answers
			// SMSG_ITEM_REFUND_INFO_RESPONSE for a refundable item the
			// player holds (ItemHandler.cpp:1169); the refund arm refunds
			// it (Player::RefundItem, :1186), unless it is currently being
			// disenchanted — neither of which the logout does. Neither
			// arm clears logoutAt (zero logoutAt references in items.go),
			// so dispatch them here, then fall through to the expiry
			// logout below; each handler returns false only on a
			// failed answer write, where returning matches the normal
			// dispatch's write-failure arm. CMSG_CORPSE_MAP_POSITION_QUERY
			// (0x4B6) is already legged with the questgiver-hello family
			// above and has no second leg here.
			if header.Opcode == uint32(protocol.OpcodeCMSG_ITEM_REFUND_INFO) && state.authed && !hookBlocked {
				if !state.handleItemRefundInfo(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ITEM_REFUND) && state.authed && !hookBlocked {
				if !state.handleItemRefund(ctx, payload) {
					return
				}
			}
			// CMSG_TUTORIAL_FLAG (0x0FE), CMSG_TUTORIAL_CLEAR (0x0FF) and
			// CMSG_TUTORIAL_RESET (0x100) are all STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:385-387), so the session
			// update drains them before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume them: the flag arm sets one account tutorial
			// bit, the clear arm sets all eight tutorial ints and the
			// reset arm zeroes them (CharacterHandler.cpp:1049-1076),
			// and Go's handlers persist each change eagerly with
			// saveTutorials, so dropping them would lose the change
			// outright. None of the three arms clears logoutAt (zero
			// logoutAt references in the tutorial handlers), so
			// dispatch them here, then fall through to the expiry
			// logout below; all three handlers return true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_TUTORIAL_FLAG) && state.authed && !hookBlocked {
				if !state.handleTutorialFlag(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_TUTORIAL_CLEAR) && state.authed && !hookBlocked {
				if !state.handleTutorialClear(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_TUTORIAL_RESET) && state.authed && !hookBlocked {
				if !state.handleTutorialReset(ctx) {
					return
				}
			}
			// CMSG_OPENING_CINEMATIC (0x0F9), CMSG_NEXT_CINEMATIC_CAMERA
			// (0x0FB) and CMSG_COMPLETE_CINEMATIC (0x0FC) are all
			// STATUS_LOGGEDIN, PROCESS_THREADUNSAFE (Opcodes.cpp:380-383),
			// so the session update drains them before the ShouldLogOut
			// check (WorldSession.cpp:302-472) — and the expiry logout
			// does NOT subsume them: the opening arm replays the intro
			// cinematic for a zero-XP player (CharacterHandler.cpp:2223),
			// the next-camera arm begins the server-side cinematic
			// (MiscHandler.cpp:905) and the complete arm ends it (:899).
			// Go's opening arm answers SMSG_TRIGGER_CINEMATIC and its
			// next/complete arms are no-ops (no cinematic manager), so
			// dispatching them changes nothing beyond the opening
			// answer. None of the three arms clears logoutAt, so
			// dispatch them here, then fall through to the expiry
			// logout below; the opening arm returns false only on a
			// failed answer write, where returning matches the normal
			// dispatch's write-failure arm, and the other two return
			// true on every path.
			if header.Opcode == uint32(protocol.OpcodeCMSG_OPENING_CINEMATIC) && state.authed && !hookBlocked {
				if !state.handleOpeningCinematic() {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_NEXT_CINEMATIC_CAMERA) && state.authed && !hookBlocked {
				if !state.handleNextCinematicCamera() {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_COMPLETE_CINEMATIC) && state.authed && !hookBlocked {
				if !state.handleCompleteCinematic(ctx) {
					return
				}
			}
			// CMSG_WORLD_TELEPORT (0x008), CMSG_PLAYER_LOGOUT (0x04A) and
			// CMSG_LOOT_METHOD (0x07A) are all STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:139, 205, 253), so the
			// session update drains them before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume them. World-teleport runs the in-flight gate
			// before the RBAC 42 gate, then teleports or answers the
			// no-permission notification (MiscHandler.cpp:1070-1088);
			// Go mirrors that gate order and teleports, so dropping
			// the packet would strand a GM teleport the drain would
			// have run. Player-logout is the triaged member of the
			// family, not a routine leg: its C++ body is empty
			// (MiscHandler.cpp:457) and Go's handler is likewise a
			// bare true, so there is no logout interaction to
			// special-case — unlike logout-request (re-arms) and
			// logout-cancel (clears), it touches no logout state,
			// and the drain-then-ShouldLogOut sequence is exactly
			// this leg followed by the expiry logout below, as with
			// the raid-ready-check-finished no-op leg. Loot-method
			// runs the leader / LFG / method / threshold /
			// master-member gates, then sets the method, master
			// looter and threshold and sends the group update
			// (GroupHandler.cpp:433-466); Go mirrors the gates and
			// broadcasts the group list, so dropping it would lose a
			// leader's loot-rule change the logout save never
			// rewrites. None of the three arms clears logoutAt
			// (zero logoutAt references in commands.go; group.go:520
			// only gates broadcast recipients), so dispatch them
			// here, then fall through to the expiry logout below;
			// all three handlers return true on every path, so the
			// write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_WORLD_TELEPORT) && state.authed && !hookBlocked {
				if !state.handleWorldTeleport(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_PLAYER_LOGOUT) && state.authed && !hookBlocked {
				if !state.handlePlayerLogout() {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LOOT_METHOD) && state.authed && !hookBlocked {
				if !state.handleLootMethod(ctx, payload) {
					return
				}
			}
			// CMSG_GUILD_CREATE (0x081), CMSG_GUILD_INVITE (0x082),
			// CMSG_GUILD_ACCEPT (0x084), CMSG_GUILD_DECLINE (0x085),
			// CMSG_GUILD_INFO (0x087), CMSG_GUILD_ROSTER (0x089),
			// CMSG_GUILD_PROMOTE (0x08B), CMSG_GUILD_DEMOTE (0x08C),
			// CMSG_GUILD_LEAVE (0x08D), CMSG_GUILD_REMOVE (0x08E),
			// CMSG_GUILD_DISBAND (0x08F), CMSG_GUILD_LEADER (0x090) and
			// CMSG_GUILD_MOTD (0x091) are all STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:260-276), so the
			// session update drains them before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume them. Create is the triaged member of the
			// family, not a routine leg: its C++ body only logs a
			// cheat attempt (GuildHandler.cpp:38) and Go's handler is
			// likewise a debug-log-only true, so the drain-then-logout
			// sequence is exactly this leg followed by the expiry
			// logout below, as with the player-logout leg. Invite sends
			// the invitation (GuildHandler.cpp:43), accept joins the
			// invited guild (GuildHandler.cpp:60), decline clears the
			// pending invitation and in-guild flag and Go sends the
			// player update (GuildHandler.cpp:69), info answers the
			// guild info (GuildHandler.cpp:77) and roster answers the
			// roster or the not-in-guild error (GuildHandler.cpp:85),
			// promote/demote change a member's rank (GuildHandler.cpp:
			// 95, 104), leave removes the member (GuildHandler.cpp:113),
			// remove kicks a member (GuildHandler.cpp:51), disband
			// deletes the guild (GuildHandler.cpp:121), leader transfers
			// mastership (GuildHandler.cpp:129) and motd sets the message
			// of the day (GuildHandler.cpp:138); Go mirrors each arm
			// with eager guild-row writes and answers the logout save
			// never rewrites, so dropping any of them would lose the
			// change or the answer outright. None of the thirteen arms
			// clears logoutAt (zero logoutAt references in guild.go),
			// so dispatch them here, then fall through to the expiry
			// logout below; all thirteen handlers return true on every
			// path, so the write-failure arm never fires.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_CREATE) && state.authed && !hookBlocked {
				if !state.handleGuildCreate(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_INVITE) && state.authed && !hookBlocked {
				if !state.handleGuildInvite(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_ACCEPT) && state.authed && !hookBlocked {
				if !state.handleGuildAccept(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_DECLINE) && state.authed && !hookBlocked {
				if !state.handleGuildDecline(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_INFO) && state.authed && !hookBlocked {
				if !state.handleGuildInfo(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_ROSTER) && state.authed && !hookBlocked {
				if !state.handleGuildRoster(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_PROMOTE) && state.authed && !hookBlocked {
				if !state.handleGuildPromote(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_DEMOTE) && state.authed && !hookBlocked {
				if !state.handleGuildDemote(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_LEAVE) && state.authed && !hookBlocked {
				if !state.handleGuildLeave(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_REMOVE) && state.authed && !hookBlocked {
				if !state.handleGuildRemove(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_DISBAND) && state.authed && !hookBlocked {
				if !state.handleGuildDisband(ctx) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_LEADER) && state.authed && !hookBlocked {
				if !state.handleGuildLeader(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_GUILD_MOTD) && state.authed && !hookBlocked {
				if !state.handleGuildMotd(ctx, payload) {
					return
				}
			}
			// CMSG_JOIN_CHANNEL (0x097), CMSG_LEAVE_CHANNEL (0x098),
			// CMSG_CHANNEL_LIST (0x09A), CMSG_CHANNEL_PASSWORD (0x09C),
			// CMSG_CHANNEL_SET_OWNER (0x09D), CMSG_CHANNEL_OWNER (0x09E),
			// CMSG_CHANNEL_MODERATOR (0x09F), CMSG_CHANNEL_UNMODERATOR (0x0A0),
			// CMSG_CHANNEL_MUTE (0x0A1), CMSG_CHANNEL_UNMUTE (0x0A2),
			// CMSG_CHANNEL_INVITE (0x0A3), CMSG_CHANNEL_KICK (0x0A4),
			// CMSG_CHANNEL_BAN (0x0A5), CMSG_CHANNEL_UNBAN (0x0A6) and
			// CMSG_CHANNEL_ANNOUNCEMENTS (0x0A7) are all STATUS_LOGGEDIN,
			// PROCESS_THREADUNSAFE (Opcodes.cpp:282-298), so the
			// session update drains them before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume them. Join joins or creates the channel
			// (ChannelHandler.cpp:30), leave leaves it (:95), list
			// answers the member list (:128), password sets it (:141),
			// set-owner transfers ownership (:156), owner answers the
			// owner query (:171), moderator/unmoderator grant and
			// revoke moderation (:183, :198), mute/unmute silence and
			// unsilence (:213, :228), invite invites (:243), kick
			// kicks (:258), ban/unban ban and unban (:273, :288) and
			// announcements toggles announcement notices (:303); the
			// membership and moderation changes land on other members
			// and on channel state the logout save never rewrites, and
			// the list/owner answers are sent by no logout leg.
			// 0x099/0x09B are SMSG STATUS_NEVER and 0x0A8
			// (CMSG_CHANNEL_MODERATE) is Handle_NULL in C++, so neither
			// needs a leg — Go's moderate handler is already a logged
			// no-op in the normal dispatch. None of the fifteen arms
			// clears logoutAt (zero logoutAt references in channels.go),
			// so dispatch them here, then fall through to the expiry
			// logout below; each arm returns false only on a failed
			// answer write, where returning matches the normal
			// dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_JOIN_CHANNEL) && state.authed && !hookBlocked {
				if !state.handleJoinChannel(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_LEAVE_CHANNEL) && state.authed && !hookBlocked {
				if !state.handleLeaveChannel(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_LIST) && state.authed && !hookBlocked {
				if !state.handleChannelList(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_PASSWORD) && state.authed && !hookBlocked {
				if !state.handleChannelPassword(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_SET_OWNER) && state.authed && !hookBlocked {
				if !state.handleChannelSetOwner(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_OWNER) && state.authed && !hookBlocked {
				if !state.handleChannelOwner(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_MODERATOR) && state.authed && !hookBlocked {
				if !state.handleChannelModerator(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_UNMODERATOR) && state.authed && !hookBlocked {
				if !state.handleChannelUnmoderator(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_MUTE) && state.authed && !hookBlocked {
				if !state.handleChannelMute(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_UNMUTE) && state.authed && !hookBlocked {
				if !state.handleChannelUnmute(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_INVITE) && state.authed && !hookBlocked {
				if !state.handleChannelInvite(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_KICK) && state.authed && !hookBlocked {
				if !state.handleChannelKick(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_BAN) && state.authed && !hookBlocked {
				if !state.handleChannelBan(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_UNBAN) && state.authed && !hookBlocked {
				if !state.handleChannelUnban(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CHANNEL_ANNOUNCEMENTS) && state.authed && !hookBlocked {
				if !state.handleChannelAnnouncements(ctx, payload) {
					return
				}
			}
			// CMSG_USE_ITEM (0x0AB), CMSG_OPEN_ITEM (0x0AC),
			// CMSG_READ_ITEM (0x0AD), CMSG_AUTOSTORE_LOOT_ITEM (0x108),
			// CMSG_AUTOEQUIP_ITEM (0x10A), CMSG_AUTOSTORE_BAG_ITEM (0x10B),
			// CMSG_SWAP_ITEM (0x10C), CMSG_SWAP_INV_ITEM (0x10D),
			// CMSG_SPLIT_ITEM (0x10E), CMSG_AUTOEQUIP_ITEM_SLOT (0x10F)
			// and CMSG_DESTROYITEM (0x111) are all STATUS_LOGGEDIN,
			// PROCESS_INPLACE (Opcodes.cpp:302-304, 395-404), so the
			// session update drains them before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume them. Use-item casts or uses the item
			// (SpellHandler.cpp:73), open-item opens it (:183),
			// read-item answers its text (ItemHandler.cpp:339),
			// autostore-loot moves loot into the bags
			// (LootHandler.cpp:37), autoequip and autoequip-slot equip
			// it (ItemHandler.cpp:173, :112), autostore-bag stores it
			// (:713), swap and swap-inv move it (:131, :70), split
			// splits the stack (:37) and destroyitem destroys it
			// (:272); Go mirrors each arm with eager inventory writes
			// the logout save never rewrites, so dropping any of them
			// would lose the move, the use, or the answer outright.
			// 0x0AE-0x0B0 are SMSG STATUS_NEVER and 0x106/0x107/0x109/
			// 0x110 are STATUS_NEVER Handle_NULL, so none needs a leg.
			// None of the eleven arms clears logoutAt (zero logoutAt
			// references in items.go and loot.go), so dispatch them
			// here, then fall through to the expiry logout below;
			// each arm returns false only on a failed answer write,
			// where returning matches the normal dispatch's
			// write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_USE_ITEM) && state.authed && !hookBlocked {
				if !state.handleUseItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_OPEN_ITEM) && state.authed && !hookBlocked {
				if !state.handleOpenItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_READ_ITEM) && state.authed && !hookBlocked {
				if !state.handleReadItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUTOSTORE_LOOT_ITEM) && state.authed && !hookBlocked {
				if !state.handleAutostoreLootItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUTOEQUIP_ITEM) && state.authed && !hookBlocked {
				if !state.handleAutoEquipItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUTOSTORE_BAG_ITEM) && state.authed && !hookBlocked {
				if !state.handleAutoStoreBagItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SWAP_ITEM) && state.authed && !hookBlocked {
				if !state.handleSwapItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SWAP_INV_ITEM) && state.authed && !hookBlocked {
				if !state.handleSwapInvItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_SPLIT_ITEM) && state.authed && !hookBlocked {
				if !state.handleSplitItem(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_AUTOEQUIP_ITEM_SLOT) && state.authed && !hookBlocked {
				if !state.handleAutoEquipItemSlot(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_DESTROYITEM) && state.authed && !hookBlocked {
				if !state.handleDestroyItem(ctx, payload) {
					return
				}
			}
			// CMSG_GAMEOBJ_USE (0x0B1), CMSG_AREATRIGGER (0x0B4),
			// CMSG_CANCEL_CHANNELLING (0x13B) and CMSG_ZONEUPDATE (0x1F4)
			// are all STATUS_LOGGEDIN, PROCESS_INPLACE (Opcodes.cpp:308,
			// 311, 446, 631), so the session
			// update drains them before the ShouldLogOut check
			// (WorldSession.cpp:302-472) — and the expiry logout does
			// NOT subsume them. Gameobj-use activates the object
			// (SpellHandler.cpp:300), areatrigger fires the trigger
			// (MiscHandler.cpp:645), cancel-channelling interrupts the
			// current channel (SpellHandler.cpp:560) and zoneupdate
			// refreshes the player's zone/area state
			// (MiscHandler.cpp:511); the logout performs none of the
			// four. CMSG_BUSY_TRADE (0x118) and CMSG_IGNORE_TRADE
			// (0x119) need no leg: both C++ arms are debug-log-only
			// (TradeHandler.cpp:63-73) and Go's normal dispatch is
			// likewise a no-op, so dropping them loses no effect and
			// no answer. None of the four dispatched arms clears
			// logoutAt (zero logoutAt references in gameobjects.go,
			// areatrigger.go, the cancel-channelling arm and the
			// zone-update arm), so dispatch them here, then fall
			// through to the expiry logout below; each arm returns
			// false only on a failed answer write, where returning
			// matches the normal dispatch's write-failure arm.
			if header.Opcode == uint32(protocol.OpcodeCMSG_GAMEOBJ_USE) && state.authed && !hookBlocked {
				if !state.handleGameObjectUse(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_AREATRIGGER) && state.authed && !hookBlocked {
				if !state.handleAreaTrigger(ctx, payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_CANCEL_CHANNELLING) && state.authed && !hookBlocked {
				if !state.handleCancelChanneling(payload) {
					return
				}
			}
			if header.Opcode == uint32(protocol.OpcodeCMSG_ZONEUPDATE) && state.authed && !hookBlocked {
				if !state.handleZoneUpdate(ctx, payload) {
					return
				}
			}
			if logoutErr := state.completeLogout(ctx); logoutErr != nil {
				state.debug("player logout failed", "account", state.accountName, "error", logoutErr)
			}
			continue
		}
		// STATUS-arm parity (WorldSession.cpp:304-398): the reference fires hooks only
		// inside the four STATUS arms' guarded blocks, which a packet reaches only via
		// the WorldSession queue. The socket trio never reaches the queue
		// (WorldSocket::ReadDataHandler consumes them; WorldSocket.cpp:304-352) and
		// STATUS_NEVER/STATUS_UNHANDLED opcodes hit the drop arms before the hook
		// fire sites — hooks never fire for either class. The authed gate itself is
		// fork-faithful: the queue path requires a live _worldSession, which only
		// exists after auth success (WorldSocket.cpp:597-598), so the reference's
		// hook sites are unreachable pre-auth.
		if state.authed && state.server.Features != nil && state.server.Features.Scripts != nil &&
			!socketHandledOpcode(header.Opcode) && !isNullClientOpcode(header.Opcode) {
			// Eluna packet receive hooks (src/server/game/LuaEngine/PacketHooks.cpp:81-119):
			// server-any (SERVER_EVENT_ON_PACKET_RECEIVE = 5) then per-opcode bindings.
			// FORK QUIRK: the per-opcode receive lookup uses the SEND event number (7)
			// (PacketHooks.cpp:117-119), so RegisterPacketEvent(op, 5, fn) is dead on
			// receive and RegisterPacketEvent(op, 7, fn) fires. Bool-false skips the
			// opcode handler; a Packet userdata second return replaces the packet the
			// handler sees. Handler selection below stays on the original opcode.
			blocked, hooked, hookErr := firePacketReceiveHooks(state.server.Features.Scripts, ctx, header.Opcode, payload, state.luaPlayer())
			if hookErr != nil {
				state.debug("lua packet hook failed", "account", state.accountName, "opcode", header.Opcode, "error", hookErr)
			}
			if blocked {
				continue
			}
			payload = hooked.Data
		}
		// WorldSocket::ReadDataHandler refreshes the idle timer on every packet
		// (WorldSocket.cpp:384) except CMSG_KEEP_ALIVE, which only refreshes the
		// in-world timer (ResetTimeOutTime(true), WorldSocket.cpp:352); CMSG_PING
		// and CMSG_AUTH_SESSION return early without touching it.
		switch header.Opcode {
		case opcodeAuthSession, uint32(protocol.OpcodeCMSG_PING), uint32(protocol.OpcodeCMSG_KEEP_ALIVE):
		default:
			state.resetTimeoutTime(false)
		}
		switch header.Opcode {
		case opcodeAuthSession:
			if state.authed || !state.handleAuthSession(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PING):
			if !state.authed || !state.handlePing(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TIME_SYNC_RESP):
			if !state.authed || !state.handleTimeSyncResponse(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_KEEP_ALIVE):
			// WorldSocket::ReadDataHandler (WorldSocket.cpp:348): CMSG_KEEP_ALIVE
			// is tolerated before auth; it only refreshes the in-world timer
			// when a session exists (handleKeepAlive is a no-op otherwise).
			if !state.handleKeepAlive() {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHAR_ENUM):
			if !state.inQueue && (!state.authed || !state.handleCharEnum(ctx)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CREATURE_QUERY):
			if !state.authed || !state.handleCreatureQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GAMEOBJECT_QUERY):
			if !state.authed || !state.handleGameObjectQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ITEM_QUERY_SINGLE):
			if !state.authed || !state.handleItemQuerySingle(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUTOEQUIP_ITEM):
			if !state.authed || !state.handleAutoEquipItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUTOEQUIP_ITEM_SLOT):
			if !state.authed || !state.handleAutoEquipItemSlot(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SPLIT_ITEM):
			if !state.authed || !state.handleSplitItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUTOSTORE_BAG_ITEM):
			if !state.authed || !state.handleAutoStoreBagItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SWAP_INV_ITEM):
			if !state.authed || !state.handleSwapInvItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SWAP_ITEM):
			if !state.authed || !state.handleSwapItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DESTROYITEM):
			if !state.authed || !state.handleDestroyItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LIST_INVENTORY):
			if !state.authed || !state.handleListInventory(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BUY_ITEM):
			if !state.authed || !state.handleBuyItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BUY_ITEM_IN_SLOT):
			if !state.authed || !state.handleBuyItemInSlot(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SELL_ITEM):
			if !state.authed || !state.handleSellItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TRAINER_LIST):
			if !state.authed || !state.handleTrainerList(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TRAINER_BUY_SPELL):
			if !state.authed || !state.handleTrainerBuySpell(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LOOT):
			if !state.authed || !state.handleLoot(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LOOT_MONEY):
			if !state.authed || !state.handleLootMoney(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUTOSTORE_LOOT_ITEM):
			if !state.authed || !state.handleAutostoreLootItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LOOT_RELEASE):
			if !state.authed || !state.handleLootRelease(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TAXINODE_STATUS_QUERY):
			if !state.authed || !state.handleTaxiNodeStatusQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TAXIQUERYAVAILABLENODES):
			if !state.authed || !state.handleTaxiQueryAvailableNodes(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ACTIVATETAXI):
			if !state.authed || !state.handleActivateTaxi(ctx, payload, false) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ACTIVATETAXIEXPRESS):
			if !state.authed || !state.handleActivateTaxi(ctx, payload, true) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GET_MAIL_LIST):
			if !state.authed || !state.handleGetMailList(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SEND_MAIL):
			if !state.authed || !state.handleSendMail(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MAIL_TAKE_MONEY):
			if !state.authed || !state.handleMailTakeMoney(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MAIL_TAKE_ITEM):
			if !state.authed || !state.handleMailTakeItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MAIL_DELETE):
			if !state.authed || !state.handleMailDelete(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MAIL_MARK_AS_READ):
			if !state.authed || !state.handleMailMarkAsRead(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_QUERY_NEXT_MAIL_TIME):
			if !state.authed || !state.handleQueryNextMailTime(ctx) {
				return
			}
		case uint32(protocol.OpcodeMSG_AUCTION_HELLO):
			if !state.authed || !state.handleAuctionHello(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUCTION_LIST_ITEMS):
			if !state.authed || !state.handleAuctionListItems(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUCTION_SELL_ITEM):
			if !state.authed || !state.handleAuctionSellItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUCTION_PLACE_BID):
			if !state.authed || !state.handleAuctionPlaceBid(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUCTION_LIST_OWNER_ITEMS):
			if !state.authed || !state.handleAuctionListOwnerItems(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUCTION_LIST_BIDDER_ITEMS):
			if !state.authed || !state.handleAuctionListBidderItems(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUCTION_REMOVE_ITEM):
			if !state.authed || !state.handleAuctionRemoveItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_INITIATE_TRADE):
			if !state.authed || !state.handleInitiateTrade(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BEGIN_TRADE):
			if !state.authed || !state.handleBeginTrade(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_TRADE_GOLD):
			if !state.authed || !state.handleSetTradeGold(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_TRADE_ITEM):
			if !state.authed || !state.handleSetTradeItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CLEAR_TRADE_ITEM):
			if !state.authed || !state.handleClearTradeItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ACCEPT_TRADE):
			if !state.authed || !state.handleAcceptTrade(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_UNACCEPT_TRADE):
			if !state.authed || !state.handleUnacceptTrade(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CANCEL_TRADE):
			if !state.authed || !state.handleCancelTrade(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_IGNORE_TRADE), uint32(protocol.OpcodeCMSG_BUSY_TRADE):
			// Reference: HandleIgnoreTradeOpcode/HandleBusyTradeOpcode
			// (TradeHandler.cpp:63-73) are debug-log no-ops — routing them
			// through handleCancelTrade would nuke an in-progress trade
			// whenever the client auto-responds busy/ignore.
			if !state.authed {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_QUERY):
			if !state.inQueue && (!state.authed || !state.handleGuildQuery(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_ROSTER):
			if !state.authed || !state.handleGuildRoster(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_INVITE):
			if !state.authed || !state.handleGuildInvite(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_ACCEPT):
			if !state.authed || !state.handleGuildAccept(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_DECLINE):
			if !state.authed || !state.handleGuildDecline(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_LEAVE):
			if !state.authed || !state.handleGuildLeave(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_MOTD):
			if !state.authed || !state.handleGuildMotd(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_BANK_QUERY_TAB):
			if !state.authed || !state.handleGuildBankQueryTab(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CONTACT_LIST):
			if !state.authed || !state.handleContactList(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ADD_FRIEND):
			if !state.authed || !state.handleAddFriend(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DEL_FRIEND):
			if !state.authed || !state.handleDelFriend(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ADD_IGNORE):
			if !state.authed || !state.handleAddIgnore(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DEL_IGNORE):
			if !state.authed || !state.handleDelIgnore(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_CONTACT_NOTES):
			if !state.authed || !state.handleSetContactNotes(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_INVITE):
			if !state.authed || !state.handleGroupInvite(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_ACCEPT):
			if !state.authed || !state.handleGroupAccept(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_DECLINE):
			if !state.authed || !state.handleGroupDecline(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_UNINVITE):
			if !state.authed || !state.handleGroupUninvite(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_UNINVITE_GUID):
			if !state.authed || !state.handleGroupUninviteGUID(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_SET_LEADER):
			if !state.authed || !state.handleGroupSetLeader(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_DISBAND):
			if !state.authed || !state.handleGroupDisband(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LOOT_METHOD):
			if !state.authed || !state.handleLootMethod(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_MINIMAP_PING):
			if !state.authed || !state.handleMinimapPing(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_RAID_TARGET_UPDATE):
			if !state.authed || !state.handleRaidTargetUpdate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_RAID_CONVERT):
			if !state.authed || !state.handleGroupRaidConvert(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_PARTY_ASSIGNMENT):
			if !state.authed || !state.handlePartyAssignment(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_RAID_READY_CHECK):
			if !state.authed || !state.handleReadyCheck(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_RANDOM_ROLL):
			if !state.authed || !state.handleRandomRoll(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ATTACK_SWING):
			if !state.authed || !state.handleAttackSwing(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ATTACK_STOP):
			if !state.authed || !state.handleAttackStop() {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_SHEATHED):
			if !state.authed || !state.handleSetSheathed(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CAST_SPELL):
			if !state.authed || !state.handleCastSpell(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CANCEL_CAST):
			if !state.authed || !state.handleCancelCast(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CANCEL_CHANNELLING):
			if !state.authed || !state.handleCancelChanneling(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CANCEL_AURA):
			if !state.authed || !state.handleCancelAura(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CANCEL_MOUNT_AURA):
			if !state.authed || !state.handleCancelMountAura(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CANCEL_GROWTH_AURA):
			if !state.authed || !state.handleCancelGrowthAura(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CANCEL_AUTO_REPEAT_SPELL):
			if !state.authed || !state.handleCancelAutoRepeatSpell(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CANCEL_TEMP_ENCHANTMENT):
			if !state.authed || !state.handleCancelTempEnchantment(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CORPSE_MAP_POSITION_QUERY):
			if !state.authed || !state.handleCorpseMapPositionQuery(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GOSSIP_HELLO):
			if !state.authed || !state.handleGossipHello(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_NPC_TEXT_QUERY):
			if !state.authed || !state.handleNpcTextQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_JOIN_CHANNEL):
			if !state.authed || !state.handleJoinChannel(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LEAVE_CHANNEL):
			if !state.authed || !state.handleLeaveChannel(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_LIST), uint32(protocol.OpcodeCMSG_CHANNEL_DISPLAY_LIST):
			if !state.authed || !state.handleChannelList(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GOSSIP_SELECT_OPTION):
			if !state.authed || !state.handleGossipSelectOption(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_STATUS_QUERY):
			if !state.authed || !state.handleQuestgiverStatusQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_HELLO):
			if !state.authed || !state.handleQuestgiverHello(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_QUERY_QUEST):
			if !state.authed || !state.handleQuestgiverQueryQuest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUEST_QUERY):
			if !state.authed || !state.handleQuestQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_ACCEPT_QUEST):
			if !state.authed || !state.handleQuestgiverAcceptQuest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_COMPLETE_QUEST):
			if !state.authed || !state.handleQuestgiverCompleteQuest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_REQUEST_REWARD):
			if !state.authed || !state.handleQuestgiverRequestReward(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_CHOOSE_REWARD):
			if !state.authed || !state.handleQuestgiverChooseReward(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_QUEST_AUTOLAUNCH):
			// De-facto no-op: WorldSession::HandleQuestgiverQuestAutoLaunch (QuestHandler.cpp:558) only debug-logs.
			if !state.authed {
				return
			}
			state.debug("quest autolaunch received", "account", state.accountName, "size", len(payload))
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_CANCEL):
			if !state.authed || !state.handleQuestgiverCancel() {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTLOG_REMOVE_QUEST):
			if !state.authed || !state.handleQuestLogRemoveQuest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_NAME_QUERY):
			if !state.authed || !state.handleNameQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUERY_TIME):
			if !state.authed || !state.handleQueryTime() {
				return
			}
		case uint32(protocol.OpcodeCMSG_PLAYED_TIME):
			if !state.authed || !state.handlePlayedTime(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ZONEUPDATE):
			if !state.authed || !state.handleZoneUpdate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REQUEST_ACCOUNT_DATA):
			if !state.inQueue && (!state.authed || !state.handleRequestAccountData(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_UPDATE_ACCOUNT_DATA):
			if !state.inQueue && (!state.authed || !state.handleUpdateAccountData(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_ACTIONBAR_TOGGLES):
			if !state.inQueue && (!state.authed || !state.handleSetActionBarToggles(payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_ACTION_BUTTON):
			if !state.authed || !state.handleSetActionButton(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_WORLD_STATE_UI_TIMER_UPDATE):
			if !state.authed || !state.handleWorldStateUITimer() {
				return
			}
		case uint32(protocol.OpcodeCMSG_REQUEST_RAID_INFO):
			if !state.authed || !state.handleRequestRaidInfo(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_READY_FOR_ACCOUNT_DATA_TIMES):
			if !state.inQueue && (!state.authed || !state.handleReadyForAccountDataTimes()) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REALM_SPLIT):
			if !state.inQueue && (!state.authed || !state.handleRealmSplit(payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHAR_CREATE):
			if !state.inQueue && (!state.authed || !state.handleCharCreate(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHAR_DELETE):
			if !state.inQueue && (!state.authed || !state.handleCharDelete(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PLAYER_LOGIN):
			if !state.inQueue && (!state.authed || !state.handlePlayerLogin(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_OPENING_CINEMATIC):
			if !state.authed || !state.handleOpeningCinematic() {
				return
			}
		case uint32(protocol.OpcodeCMSG_NEXT_CINEMATIC_CAMERA):
			if !state.authed || !state.handleNextCinematicCamera() {
				return
			}
		case uint32(protocol.OpcodeCMSG_COMPLETE_CINEMATIC):
			if !state.authed || !state.handleCompleteCinematic(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_FACTION_ATWAR):
			if !state.authed || !state.handleSetFactionAtWar(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_STANDSTATECHANGE):
			if !state.authed || !state.handleStandStateChange(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_EMOTE):
			if !state.authed || !state.handleEmote(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TEXT_EMOTE):
			if !state.authed || !state.handleTextEmote(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_MOVE_WORLDPORT_ACK):
			// WorldSocket::ReadDataHandler (WorldSocket.cpp:378-385): every
			// non-special opcode received before auth closes the connection
			// (the MSG_MOVE_WORLDPORT_ACK special-casing below only applies to
			// the queued, post-auth WorldSession dispatch).
			if !state.authed || (state.player != nil && state.farTeleportPending && !state.completeWorldPort(ctx)) {
				return
			}
		case uint32(protocol.OpcodeMSG_MOVE_TELEPORT_ACK):
			if !state.authed || !state.handleMoveTeleportAck(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_SET_CAN_FLY_ACK):
			if !state.authed || !state.handleMoveSetCanFlyAck(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_FORCE_RUN_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_RUN_BACK_SPEED_CHANGE_ACK),
			uint32(protocol.OpcodeCMSG_FORCE_SWIM_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_SWIM_BACK_SPEED_CHANGE_ACK),
			uint32(protocol.OpcodeCMSG_FORCE_WALK_SPEED_CHANGE_ACK), uint32(protocol.OpcodeCMSG_FORCE_FLIGHT_SPEED_CHANGE_ACK),
			uint32(protocol.OpcodeCMSG_FORCE_FLIGHT_BACK_SPEED_CHANGE_ACK):
			if !state.authed || !state.handleForceSpeedChangeAck(uint16(header.Opcode), ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MESSAGECHAT):
			if !state.authed || !state.handleMessageChat(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_SELECTION):
			if !state.authed || !state.handleSetSelection(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_ACTIVE_MOVER):
			if !state.authed || !state.handleSetActiveMover(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LFG_JOIN):
			if !state.authed || !state.handleLFGJoin(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LFG_LEAVE):
			if !state.authed || !state.handleLFGLeave() {
				return
			}
		case uint32(protocol.OpcodeCMSG_LFG_GET_STATUS):
			if !state.authed || !state.handleLFGGetStatus() {
				return
			}
		case uint32(protocol.OpcodeCMSG_LOGOUT_REQUEST):
			if !state.authed || !state.handleLogoutRequest(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PLAYER_LOGOUT):
			if !state.authed || !state.handlePlayerLogout() {
				return
			}
		case uint32(protocol.OpcodeCMSG_LOGOUT_CANCEL):
			if !state.authed || !state.handleLogoutCancel() {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_WATCHED_FACTION):
			if !state.authed || !state.handleSetWatchedFaction(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_FACTION_INACTIVE):
			if !state.authed || !state.handleSetFactionInactive(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REPOP_REQUEST):
			if !state.authed || !state.handleRepopRequest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_RECLAIM_CORPSE):
			if !state.authed || !state.handleReclaimCorpse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_RESURRECT_RESPONSE):
			if !state.authed || !state.handleResurrectResponse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SELF_RES):
			if !state.authed || !state.handleSelfRes(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_HEARTH_AND_RESURRECT):
			if !state.authed || !state.handleHearthAndResurrect(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AREA_SPIRIT_HEALER_QUERY):
			if !state.authed || !state.handleAreaSpiritHealerQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AREA_SPIRIT_HEALER_QUEUE):
			if !state.authed || !state.handleAreaSpiritHealerQueue(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_WHO):
			if !state.authed || !state.handleWho(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_WHOIS):
			if !state.authed || !state.handleWhoIs(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_INSPECT):
			if !state.authed || !state.handleInspect(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHAT_IGNORED):
			if !state.authed || !state.handleChatIgnored(payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LEARN_TALENT):
			if !state.authed || !state.handleLearnTalent(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LEARN_PREVIEW_TALENTS):
			if !state.authed || !state.handleLearnPreviewTalents(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_UNLEARN_SKILL):
			if !state.authed || !state.handleUnlearnSkill(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ITEM_NAME_QUERY):
			if !state.authed || !state.handleItemNameQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ITEM_TEXT_QUERY):
			if !state.authed || !state.handleItemTextQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ITEM_REFUND_INFO):
			if !state.authed || !state.handleItemRefundInfo(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ITEM_REFUND):
			if !state.authed || !state.handleItemRefund(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_USE_ITEM):
			if !state.authed || !state.handleUseItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_EQUIPMENT_SET_SAVE):
			if !state.authed || !state.handleEquipmentSetSave(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_EQUIPMENT_SET_USE):
			if !state.authed || !state.handleEquipmentSetUse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DELETEEQUIPMENT_SET):
			if !state.authed || !state.handleEquipmentSetDelete(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GAMEOBJ_USE):
			if !state.authed || !state.handleGameObjectUse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GAMEOBJ_REPORT_USE):
			if !state.authed || !state.handleGameObjectReportUse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GMTICKET_SYSTEMSTATUS):
			if !state.authed || !state.handleGMTicketSystemStatus(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GMTICKET_GETTICKET):
			if !state.authed || !state.handleGMTicketGetTicket(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GMTICKET_CREATE):
			if !state.authed || !state.handleGMTicketCreate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GMTICKET_UPDATETEXT):
			if !state.authed || !state.handleGMTicketUpdate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GMTICKET_DELETETICKET):
			if !state.authed || !state.handleGMTicketDelete(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GMRESPONSE_RESOLVE):
			if !state.authed || !state.handleGMResponseResolve(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GMSURVEY_SUBMIT):
			if !state.authed || !state.handleGMSurveySubmit(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GM_REPORT_LAG):
			if !state.authed || !state.handleGMReportLag(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BANKER_ACTIVATE):
			if !state.authed || !state.handleBankerActivate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BUY_BANK_SLOT):
			if !state.authed || !state.handleBuyBankSlot(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUTOBANK_ITEM):
			if !state.authed || !state.handleAutoBankItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUTOSTORE_BANK_ITEM):
			if !state.authed || !state.handleAutoStoreBankItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AREATRIGGER):
			if !state.authed || !state.handleAreaTrigger(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ALTER_APPEARANCE):
			if !state.authed || !state.handleAlterAppearance(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BINDER_ACTIVATE):
			if !state.authed || !state.handleBinderActivate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BUYBACK_ITEM):
			if !state.authed || !state.handleBuybackItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BUY_STABLE_SLOT):
			if !state.authed || !state.handleBuyStableSlot(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BUG):
			if !state.authed || !state.handleBug(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_AUCTION_LIST_PENDING_SALES):
			if !state.authed || !state.handleAuctionListPendingSales(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ACCEPT_LEVEL_GRANT):
			if !state.authed || !state.handleAcceptLevelGrant(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_QUERY):
			if !state.authed || !state.handleArenaTeamQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_ROSTER):
			if !state.authed || !state.handleArenaTeamRoster(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_INVITE):
			if !state.authed || !state.handleArenaTeamInvite(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_ACCEPT):
			if !state.authed || !state.handleArenaTeamAccept(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_DECLINE):
			if !state.authed || !state.handleArenaTeamDecline(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_LEAVE):
			if !state.authed || !state.handleArenaTeamLeave(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_REMOVE):
			if !state.authed || !state.handleArenaTeamRemove(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_DISBAND):
			if !state.authed || !state.handleArenaTeamDisband(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ARENA_TEAM_LEADER):
			if !state.authed || !state.handleArenaTeamLeader(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEMASTER_HELLO):
			if !state.authed || !state.handleBattlemasterHello(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEFIELD_LIST):
			if !state.authed || !state.handleBattlefieldList(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEMASTER_JOIN):
			if !state.authed || !state.handleBattlemasterJoin(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEMASTER_JOIN_ARENA):
			if !state.authed || !state.handleBattlemasterJoinArena(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEFIELD_PORT):
			if !state.authed || !state.handleBattlefieldPort(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEFIELD_STATUS):
			if !state.authed || !state.handleBattlefieldStatus(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_ENTRY_INVITE_RESPONSE):
			if !state.authed || !state.handleBfEntryInviteResponse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_QUEUE_INVITE_RESPONSE):
			if !state.authed || !state.handleBfQueueInviteResponse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_BATTLEFIELD_MGR_EXIT_REQUEST):
			if !state.authed || !state.handleBfQueueExitRequest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_GET_CALENDAR):
			if !state.authed || !state.handleCalendarGetCalendar(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_GET_NUM_PENDING):
			if !state.authed || !state.handleCalendarGetNumPending(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_GET_EVENT):
			if !state.authed || !state.handleCalendarGetEvent(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_GUILD_FILTER):
			if !state.authed || !state.handleCalendarGuildFilter(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_ARENA_TEAM):
			if !state.authed || !state.handleCalendarArenaTeam(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_ADD_EVENT):
			if !state.authed || !state.handleCalendarAddEvent(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_UPDATE_EVENT):
			if !state.authed || !state.handleCalendarUpdateEvent(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_REMOVE_EVENT):
			if !state.authed || !state.handleCalendarRemoveEvent(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_COPY_EVENT):
			if !state.authed || !state.handleCalendarCopyEvent(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_INVITE):
			if !state.authed || !state.handleCalendarEventInvite(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_SIGNUP):
			if !state.authed || !state.handleCalendarEventSignup(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_RSVP):
			if !state.authed || !state.handleCalendarEventRSVP(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_REMOVE_INVITE):
			if !state.authed || !state.handleCalendarEventRemoveInvite(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_STATUS):
			if !state.authed || !state.handleCalendarEventStatus(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_EVENT_MODERATOR_STATUS):
			if !state.authed || !state.handleCalendarEventModeratorStatus(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CALENDAR_COMPLAIN):
			if !state.authed || !state.handleCalendarComplain(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_PASSWORD):
			if !state.authed || !state.handleChannelPassword(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_SET_OWNER):
			if !state.authed || !state.handleChannelSetOwner(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_OWNER):
			if !state.authed || !state.handleChannelOwner(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_MODERATOR):
			if !state.authed || !state.handleChannelModerator(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_UNMODERATOR):
			if !state.authed || !state.handleChannelUnmoderator(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_MUTE):
			if !state.authed || !state.handleChannelMute(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_UNMUTE):
			if !state.authed || !state.handleChannelUnmute(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_INVITE):
			if !state.authed || !state.handleChannelInvite(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_KICK):
			if !state.authed || !state.handleChannelKick(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_BAN):
			if !state.authed || !state.handleChannelBan(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_UNBAN):
			if !state.authed || !state.handleChannelUnban(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_ANNOUNCEMENTS):
			if !state.authed || !state.handleChannelAnnouncements(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_VOICE_ON):
			if !state.authed || !state.handleChannelVoiceOn(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANNEL_MODERATE):
			if !state.authed || !state.handleChannelModerate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DECLINE_CHANNEL_INVITE):
			if !state.authed || !state.handleDeclineChannelInvite(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHAR_RENAME):
			if !state.inQueue && (!state.authed || !state.handleCharRename(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHAR_CUSTOMIZE):
			if !state.inQueue && (!state.authed || !state.handleCharCustomize(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHAR_RACE_CHANGE):
			if !state.inQueue && (!state.authed || !state.handleCharRaceChange(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHAR_FACTION_CHANGE):
			if !state.inQueue && (!state.authed || !state.handleCharFactionChange(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_COMPLETE_MOVIE):
			if !state.authed || !state.handleCompleteMovie(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_COMPLAIN):
			if !state.authed || !state.handleComplain(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_CREATE):
			if !state.authed || !state.handleGuildCreate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_INFO):
			if !state.authed || !state.handleGuildInfo(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_PROMOTE):
			if !state.authed || !state.handleGuildPromote(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_DEMOTE):
			if !state.authed || !state.handleGuildDemote(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_LEADER):
			if !state.authed || !state.handleGuildLeader(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_REMOVE):
			if !state.authed || !state.handleGuildRemove(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_DISBAND):
			if !state.authed || !state.handleGuildDisband(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_ADD_RANK):
			if !state.authed || !state.handleGuildAddRank(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_DEL_RANK):
			if !state.authed || !state.handleGuildDelRank(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_RANK):
			if !state.authed || !state.handleGuildRank(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_SET_PUBLIC_NOTE):
			if !state.authed || !state.handleGuildSetPublicNote(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_SET_OFFICER_NOTE):
			if !state.authed || !state.handleGuildSetOfficerNote(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_INFO_TEXT):
			if !state.authed || !state.handleGuildInfoText(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_BANKER_ACTIVATE):
			if !state.authed || !state.handleGuildBankerActivate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_BANK_SWAP_ITEMS):
			if !state.authed || !state.handleGuildBankSwapItems(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_BANK_BUY_TAB):
			if !state.authed || !state.handleGuildBankBuyTab(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_BANK_UPDATE_TAB):
			if !state.authed || !state.handleGuildBankUpdateTab(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_BANK_DEPOSIT_MONEY):
			if !state.authed || !state.handleGuildBankDepositMoney(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GUILD_BANK_WITHDRAW_MONEY):
			if !state.authed || !state.handleGuildBankWithdrawMoney(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_GUILD_BANK_LOG_QUERY):
			if !state.authed || !state.handleGuildBankLogQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_GUILD_BANK_MONEY_WITHDRAWN):
			if !state.authed || !state.handleGuildBankMoneyWithdrawn(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_QUERY_GUILD_BANK_TEXT):
			if !state.authed || !state.handleQueryGuildBankText(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_GUILD_BANK_TEXT):
			if !state.authed || !state.handleSetGuildBankText(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DUEL_ACCEPTED):
			if !state.authed || !state.handleDuelAccepted(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DUEL_CANCELLED):
			if !state.authed || !state.handleDuelCancelled(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_FAR_SIGHT):
			if !state.authed || !state.handleFarSight(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_FORCE_MOVE_ROOT_ACK):
			if !state.authed || !state.handleForceMoveRootAck(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_FORCE_MOVE_UNROOT_ACK):
			if !state.authed || !state.handleForceMoveUnrootAck(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_FORCE_TURN_RATE_CHANGE_ACK):
			// Opcodes.cpp:866 routes 0x2DF to HandleForceSpeedChangeAck
			// (MOVE_TURN_RATE), which never applies the acked position —
			// the turn-rate ack must not take the position-applying
			// a position-applying path.
			if !state.authed || !state.handleForceSpeedChangeAck(uint16(protocol.OpcodeCMSG_FORCE_TURN_RATE_CHANGE_ACK), ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GET_CHANNEL_MEMBER_COUNT):
			if !state.authed || !state.handleGetChannelMemberCount(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GET_MIRRORIMAGE_DATA):
			if !state.authed || !state.handleGetMirrorImageData(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GRANT_LEVEL):
			if !state.authed || !state.handleGrantLevel(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_ASSISTANT_LEADER):
			if !state.authed || !state.handleGroupAssistantLeader(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_CHANGE_SUB_GROUP):
			if !state.authed || !state.handleGroupChangeSubGroup(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_ENABLETAXI):
			if !state.authed || !state.handleEnableTaxi(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DISMISS_CRITTER):
			if !state.authed || !state.handleDismissCritter(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CHANGE_SEATS_ON_CONTROLLED_VEHICLE):
			if !state.authed || !state.handleChangeSeatsOnControlledVehicle(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_CONTROLLER_EJECT_PASSENGER):
			if !state.authed || !state.handleControllerEjectPassenger(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_DISMISS_CONTROLLED_VEHICLE):
			if !state.authed || !state.handleDismissControlledVehicle(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TUTORIAL_FLAG):
			if !state.authed || !state.handleTutorialFlag(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TUTORIAL_CLEAR):
			if !state.authed || !state.handleTutorialClear(ctx) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TUTORIAL_RESET):
			if !state.authed || !state.handleTutorialReset(ctx) {
				return
			}

		// Petitions & Guild Tabards
		case uint32(protocol.OpcodeCMSG_PETITION_BUY):
			if !state.authed || !state.handlePetitionBuy(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PETITION_SHOW_SIGNATURES):
			if !state.authed || !state.handlePetitionShowSignatures(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PETITION_QUERY):
			if !state.authed || !state.handlePetitionQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PETITION_SIGN):
			if !state.authed || !state.handlePetitionSign(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TURN_IN_PETITION):
			if !state.authed || !state.handleTurnInPetition(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_OFFER_PETITION):
			if !state.authed || !state.handleOfferPetition(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PETITION_SHOWLIST):
			if !state.authed || !state.handlePetitionShowList(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_PETITION_DECLINE):
			if !state.authed || !state.handlePetitionDecline(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_PETITION_RENAME):
			if !state.authed || !state.handlePetitionRename(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_TABARDVENDOR_ACTIVATE):
			if !state.authed || !state.handleTabardVendorActivate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_SAVE_GUILD_EMBLEM):
			if !state.authed || !state.handleSaveGuildEmblem(ctx, payload) {
				return
			}

		// Movement ACKs, Summons & Animations
		case uint32(protocol.OpcodeCMSG_MOVE_FEATHER_FALL_ACK):
			if !state.authed || !state.handleMoveFeatherFallAck(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_HOVER_ACK):
			if !state.authed || !state.handleMoveHoverAck(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_WATER_WALK_ACK):
			if !state.authed || !state.handleMoveWaterWalkAck(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_KNOCK_BACK_ACK):
			if !state.authed || !state.handleMoveKnockBackAck(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_NOT_ACTIVE_MOVER):
			if !state.authed || !state.handleMoveNotActiveMover(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_FALL_RESET):
			if !state.authed || !state.handleMoveFallReset(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_SPLINE_DONE):
			if !state.authed || !state.handleMoveSplineDone(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_CHNG_TRANSPORT):
			if !state.authed || !state.handleMoveChngTransport(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_SET_FLY):
			if !state.authed || !state.handleMoveSetFly(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOVE_TIME_SKIPPED):
			if !state.authed || !state.handleMoveTimeSkipped(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SUMMON_RESPONSE):
			if !state.authed || !state.handleSummonResponse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MOUNTSPECIAL_ANIM):
			if !state.authed || !state.handleMountSpecialAnim(ctx, payload) {
				return
			}

		// Vehicle Passengers & Seats
		case uint32(protocol.OpcodeCMSG_PLAYER_VEHICLE_ENTER):
			if !state.authed || !state.handlePlayerVehicleEnter(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_EXIT):
			if !state.authed || !state.handleRequestVehicleExit(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_NEXT_SEAT):
			if !state.authed || !state.handleRequestVehicleNextSeat(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_PREV_SEAT):
			if !state.authed || !state.handleRequestVehiclePrevSeat(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REQUEST_VEHICLE_SWITCH_SEAT):
			if !state.authed || !state.handleRequestVehicleSwitchSeat(ctx, payload) {
				return
			}

		// Items & Page Text
		case uint32(protocol.OpcodeCMSG_OPEN_ITEM):
			if !state.authed || !state.handleOpenItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_READ_ITEM):
			if !state.authed || !state.handleReadItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PAGE_TEXT_QUERY):
			if !state.authed || !state.handlePageTextQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_WRAP_ITEM):
			if !state.authed || !state.handleWrapItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REPAIR_ITEM):
			if !state.authed || !state.handleRepairItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SOCKET_GEMS):
			if !state.authed || !state.handleSocketGems(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_AMMO):
			if !state.authed || !state.handleSetAmmo(ctx, payload) {
				return
			}

		// Character Display, Titles & PvP
		case uint32(protocol.OpcodeCMSG_SHOWING_CLOAK):
			if !state.authed || !state.handleShowingCloak(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SHOWING_HELM):
			if !state.authed || !state.handleShowingHelm(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_TITLE):
			if !state.authed || !state.handleSetTitle(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_TOGGLE_PVP):
			if !state.authed || !state.handleTogglePvP(ctx, payload) {
				return
			}

		// Instances & Difficulty
		case uint32(protocol.OpcodeCMSG_RESET_INSTANCES):
			if !state.authed || !state.handleResetInstances(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_SET_DUNGEON_DIFFICULTY):
			if !state.authed || !state.handleSetDungeonDifficulty(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_SET_RAID_DIFFICULTY):
			if !state.authed || !state.handleSetRaidDifficulty(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_INSTANCE_LOCK_RESPONSE):
			if !state.authed || !state.handleInstanceLockResponse(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_SAVED_INSTANCE_EXTEND):
			if !state.authed || !state.handleSetSavedInstanceExtend(ctx, payload) {
				return
			}

		// Guild Permissions, Event Log & Inspect
		case uint32(protocol.OpcodeMSG_GUILD_EVENT_LOG_QUERY):
			if !state.authed || !state.handleGuildEventLogQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_GUILD_PERMISSIONS):
			if !state.authed || !state.handleGuildPermissions(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_INSPECT_ARENA_TEAMS):
			if !state.authed || !state.handleInspectArenaTeams(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_INSPECT_HONOR_STATS):
			if !state.authed || !state.handleInspectHonorStats(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_PVP_LOG_DATA):
			if !state.authed || !state.handlePvpLogData(ctx, payload) {
				return
			}

		// Spirit Healer & Corpse
		case uint32(protocol.OpcodeCMSG_SPIRIT_HEALER_ACTIVATE):
			if !state.authed || !state.handleSpiritHealerActivate(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_CORPSE_QUERY):
			if !state.authed || !state.handleCorpseQuery(ctx, payload) {
				return
			}

		// Spells & Talents
		case uint32(protocol.OpcodeCMSG_TOTEM_DESTROYED):
			if !state.authed || !state.handleTotemDestroyed(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SPELLCLICK):
			if !state.authed || !state.handleSpellClick(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_TALENT_WIPE_CONFIRM):
			if !state.authed || !state.handleTalentWipeConfirm(ctx, payload) {
				return
			}

		// Quests & Inspect Achievements
		case uint32(protocol.OpcodeCMSG_QUEST_CONFIRM_ACCEPT):
			if !state.authed || !state.handleQuestConfirmAccept(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUEST_POI_QUERY):
			if !state.authed || !state.handleQuestPoiQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUERY_QUESTS_COMPLETED):
			if !state.authed || !state.handleQueryQuestsCompleted(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTLOG_SWAP_QUEST):
			if !state.authed || !state.handleQuestlogSwapQuest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PUSHQUESTTOPARTY):
			if !state.authed || !state.handlePushQuestToParty(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_QUEST_PUSH_RESULT):
			if !state.authed || !state.handleQuestPushResult(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUESTGIVER_STATUS_MULTIPLE_QUERY):
			if !state.authed || !state.handleQuestgiverStatusMultipleQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_QUERY_INSPECT_ACHIEVEMENTS):
			if !state.authed || !state.handleQueryInspectAchievements(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_RAID_READY_CHECK_FINISHED):
			if !state.authed || !state.handleRaidReadyCheckFinished(ctx, payload) {
				return
			}

		// Pets & Pet Stabling
		case uint32(protocol.OpcodeCMSG_PET_ABANDON):
			if !state.authed || !state.handlePetAbandon(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_ACTION):
			if !state.authed || !state.handlePetAction(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_CANCEL_AURA):
			if !state.authed || !state.handlePetCancelAura(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_CAST_SPELL):
			if !state.authed || !state.handlePetCastSpell(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_LEARN_TALENT):
			if !state.authed || !state.handlePetLearnTalent(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_NAME_QUERY):
			if !state.authed || !state.handlePetNameQuery(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_RENAME):
			if !state.authed || !state.handlePetRename(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_SET_ACTION):
			if !state.authed || !state.handlePetSetAction(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_SPELL_AUTOCAST):
			if !state.authed || !state.handlePetSpellAutocast(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_PET_STOP_ATTACK):
			if !state.authed || !state.handlePetStopAttack(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REQUEST_PET_INFO):
			if !state.authed || !state.handleRequestPetInfo(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_STABLE_PET):
			if !state.authed || !state.handleStablePet(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_STABLE_REVIVE_PET):
			if !state.authed || !state.handleStableRevivePet(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_STABLE_SWAP_PET):
			if !state.authed || !state.handleStableSwapPet(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_UNSTABLE_PET):
			if !state.authed || !state.handleUnstablePet(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_LIST_STABLED_PETS):
			if !state.authed || !state.handleListStabledPets(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LEARN_PREVIEW_TALENTS_PET):
			if !state.authed || !state.handleLearnPreviewTalentsPet(ctx, payload) {
				return
			}

		// LFG / Dungeon Finder
		case uint32(protocol.OpcodeCMSG_LFD_PARTY_LOCK_INFO_REQUEST):
			if !state.authed || !state.handleLfdPartyLockInfoRequest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LFD_PLAYER_LOCK_INFO_REQUEST):
			if !state.authed || !state.handleLfdPlayerLockInfoRequest(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LFG_PROPOSAL_RESULT):
			if !state.authed || !state.handleLfgProposalResult(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LFG_SET_BOOT_VOTE):
			if !state.authed || !state.handleLfgSetBootVote(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LFG_SET_ROLES):
			if !state.authed || !state.handleLfgSetRoles(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LFG_TELEPORT):
			if !state.authed || !state.handleLfgTeleport(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SEARCH_LFG_JOIN):
			if !state.authed || !state.handleSearchLfgJoin(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SEARCH_LFG_LEAVE):
			if !state.authed || !state.handleSearchLfgLeave(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_LFG_COMMENT):
			if !state.authed || !state.handleSetLfgComment(ctx, payload) {
				return
			}

		// Loot
		case uint32(protocol.OpcodeCMSG_LOOT_MASTER_GIVE):
			if !state.authed || !state.handleLootMasterGive(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_LOOT_ROLL):
			if !state.authed || !state.handleLootRoll(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_OPT_OUT_OF_LOOT):
			if !state.inQueue && (!state.authed || !state.handleOptOutOfLoot(ctx, payload)) {
				return
			}

		// Mail
		case uint32(protocol.OpcodeCMSG_MAIL_CREATE_TEXT_ITEM):
			if !state.authed || !state.handleMailCreateTextItem(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_MAIL_RETURN_TO_SENDER):
			if !state.authed || !state.handleMailReturnToSender(ctx, payload) {
				return
			}

		// Battleground & PvP
		case uint32(protocol.OpcodeCMSG_LEAVE_BATTLEFIELD):
			if !state.authed || !state.handleLeaveBattlefield(ctx, payload, false, false) {
				return
			}
		case uint32(protocol.OpcodeCMSG_REPORT_PVP_AFK):
			if !state.authed || !state.handleReportPvPAfk(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeMSG_BATTLEGROUND_PLAYER_POSITIONS):
			if !state.authed || !state.handleBattlegroundPlayerPositions(ctx, payload) {
				return
			}

		// Spells & Glyphs
		case uint32(protocol.OpcodeCMSG_REMOVE_GLYPH):
			if !state.authed || !state.handleRemoveGlyph(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_UPDATE_MISSILE_TRAJECTORY):
			if !state.authed || !state.handleUpdateMissileTrajectory(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_UPDATE_PROJECTILE_POSITION):
			if !state.authed || !state.handleUpdateProjectilePosition(ctx, payload) {
				return
			}

		// Group
		case uint32(protocol.OpcodeCMSG_REQUEST_PARTY_MEMBER_STATS):
			if !state.authed || !state.handleRequestPartyMemberStats(ctx, payload) {
				return
			}

		// Voice & Channels
		case uint32(protocol.OpcodeCMSG_SET_ACTIVE_VOICE_CHANNEL):
			if !state.inQueue && (!state.authed || !state.handleSetActiveVoiceChannel(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_VOICE_SESSION_ENABLE):
			if !state.inQueue && (!state.authed || !state.handleVoiceSessionEnable(ctx, payload)) {
				return
			}
		case uint32(protocol.OpcodeCMSG_SET_CHANNEL_WATCH):
			if !state.authed || !state.handleSetChannelWatch(ctx, payload) {
				return
			}

		// Commands & Admin
		case uint32(protocol.OpcodeCMSG_SET_FACTION_CHEAT):
			if !state.authed || !state.handleSetFactionCheat(ctx, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_WORLD_TELEPORT):
			if !state.authed || !state.handleWorldTeleport(ctx, payload) {
				return
			}

		// Character Declined Names
		case uint32(protocol.OpcodeCMSG_SET_PLAYER_DECLINED_NAMES):
			if !state.inQueue && (!state.authed || !state.handleSetPlayerDeclinedNames(ctx, payload)) {
				return
			}

		// Taxi
		case uint32(protocol.OpcodeCMSG_SET_TAXI_BENCHMARK_MODE):
			if !state.authed || !state.handleSetTaxiBenchmarkMode(ctx, payload) {
				return
			}

		// Warden
		case uint32(protocol.OpcodeCMSG_WARDEN_DATA):
			if !state.inQueue && (!state.authed || !state.handleWardenData(ctx, payload)) {
				return
			}

		case uint32(protocol.OpcodeMSG_MOVE_START_FORWARD), uint32(protocol.OpcodeMSG_MOVE_START_BACKWARD), uint32(protocol.OpcodeMSG_MOVE_STOP), uint32(protocol.OpcodeMSG_MOVE_START_STRAFE_LEFT), uint32(protocol.OpcodeMSG_MOVE_START_STRAFE_RIGHT), uint32(protocol.OpcodeMSG_MOVE_STOP_STRAFE), uint32(protocol.OpcodeMSG_MOVE_JUMP), uint32(protocol.OpcodeMSG_MOVE_START_TURN_LEFT), uint32(protocol.OpcodeMSG_MOVE_START_TURN_RIGHT), uint32(protocol.OpcodeMSG_MOVE_STOP_TURN), uint32(protocol.OpcodeMSG_MOVE_START_PITCH_UP), uint32(protocol.OpcodeMSG_MOVE_START_PITCH_DOWN), uint32(protocol.OpcodeMSG_MOVE_STOP_PITCH), uint32(protocol.OpcodeMSG_MOVE_SET_RUN_MODE), uint32(protocol.OpcodeMSG_MOVE_SET_WALK_MODE), uint32(protocol.OpcodeMSG_MOVE_FALL_LAND), uint32(protocol.OpcodeMSG_MOVE_START_SWIM), uint32(protocol.OpcodeMSG_MOVE_STOP_SWIM), uint32(protocol.OpcodeMSG_MOVE_HEARTBEAT), uint32(protocol.OpcodeMSG_MOVE_SET_FACING), uint32(protocol.OpcodeMSG_MOVE_SET_PITCH), uint32(protocol.OpcodeMSG_MOVE_START_ASCEND), uint32(protocol.OpcodeMSG_MOVE_START_DESCEND), uint32(protocol.OpcodeMSG_MOVE_STOP_ASCEND):
			if !state.authed || !state.handleMovement(ctx, header.Opcode, payload) {
				return
			}
		case uint32(protocol.OpcodeCMSG_GROUP_CANCEL), uint32(protocol.OpcodeCMSG_TELEPORT_TO_UNIT), uint32(protocol.OpcodeCMSG_UNUSED5):
			if !state.authed {
				return
			}
			state.debug("reference logged-in no-op", "account", state.accountName, "opcode", opcodeName(header.Opcode), "size", len(payload))
		default:
			if !isNullClientOpcode(header.Opcode) {
				// WorldSocket::ReadDataHandler (WorldSocket.cpp:378): a client opcode
				// with no registered handler (or out of range) closes the connection.
				state.debug("world unknown opcode, closing connection", "account", state.accountName, "opcode", opcodeName(header.Opcode), "size", len(payload))
				return
			}
			// WorldSocket::ReadDataHandler (WorldSocket.cpp:378-385): before auth,
			// every non-special client opcode (Handle_NULL-bound or client-sent
			// server opcode alike) closes the connection — the null/server-side
			// drop only applies to the queued, post-auth WorldSession dispatch.
			if !state.authed {
				return
			}
			// Intentionally discarded per TrinityCore Handle_NULL and the
			// STATUS_NEVER server-opcode registrations (Handle_ServerSide):
			// logged and dropped, never dispatched, connection left open.
			state.debug("handle_null client opcode ignored", "account", state.accountName, "opcode", opcodeName(header.Opcode))
		}
	}
}

func opcodeName(opcode uint32) string {
	if name, ok := protocol.OpcodeNames[protocol.Opcode(opcode)]; ok {
		return name
	}
	return fmt.Sprintf("0x%03X", opcode)
}

func (s *session) handleReadyForAccountDataTimes() bool {
	if err := s.write(uint16(protocol.OpcodeSMSG_ACCOUNT_DATA_TIMES), buildAccountDataTimesWithTimestamps(time.Now(), globalAccountDataMask, s.loadAccountDataTimes(context.Background(), 0, globalAccountDataMask)), true); err != nil {
		s.debug("global account data times failed", "account", s.accountName, "error", err)
		return false
	}
	return true
}

func (s *session) handleRealmSplit(payload []byte) bool {
	response, err := buildRealmSplit(payload)
	if err != nil {
		// Truncated parse: drop the packet but keep the connection open
		// (C++ WorldSession.cpp:425-432 catches ByteBufferException and skips).
		s.debug("realm split rejected", "account", s.accountName, "error", err)
		return true
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_REALM_SPLIT), response, true); err != nil {
		s.debug("realm split response failed", "account", s.accountName, "error", err)
		return false
	}
	return true
}

func (s *session) handleAuthSession(ctx context.Context, payload []byte) bool {
	b := protocol.NewReader(payload)
	build, err := b.ReadU32()
	if err != nil {
		return false
	}
	if _, err = b.ReadU32(); err != nil {
		return false
	}
	accountName, err := b.ReadCString()
	if err != nil {
		return false
	}
	debugAccount := accountName
	if _, err = b.ReadU32(); err != nil {
		return false
	}
	localChallenge, err := b.Read(4)
	if err != nil {
		return false
	}
	if _, err = b.ReadU32(); err != nil {
		return false
	}
	if _, err = b.ReadU32(); err != nil {
		return false
	}
	realmID, err := b.ReadU32()
	if err != nil {
		return false
	}
	if _, err = b.ReadU64(); err != nil {
		return false
	}
	digestBytes, err := b.Read(sha1.Size)
	if err != nil {
		return false
	}
	// WorldSocket::HandleAuthSession (WorldSocket.cpp:441): ByteBuffer::contents()
	// throws on an empty addon-info block — the reference drops the connection.
	if len(b.Bytes())-b.Position() == 0 {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "empty addon info")
		return false
	}
	account, err := loadAccount(ctx, s.server.AuthStore, accountName, s.server.RealmID)
	if err != nil || account == nil {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "unknown account")
		_ = s.write(opcodeAuthResponse, []byte{authUnknownAccount}, false)
		return false
	}
	// WorldSocket.cpp:267 (AccountInfo ctor): an account expansion above the
	// world's configured expansion is clamped down to it.
	if worldExpansion := s.server.Config.Expansion; worldExpansion >= 0 && account.Expansion > uint8(worldExpansion) {
		account.Expansion = uint8(worldExpansion)
	}
	_, _ = s.server.AuthStore.ExecStatement(ctx, "LOGIN_UPD_LAST_ATTEMPT_IP", remoteAddress(s.conn), accountName)
	if len(account.SessionKey) != crypto.SRP6SessionKeyLength {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "invalid session key length")
		_ = s.write(opcodeAuthResponse, []byte{authFailed}, false)
		return false
	}
	s.crypt, err = crypto.NewAuthCrypt(account.SessionKey)
	if err != nil {
		return false
	}
	if s.server.closed.Load() {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "world closed")
		_ = s.write(opcodeAuthResponse, []byte{authReject}, true)
		return false
	}
	if realmID != s.server.RealmID {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "realm mismatch", "realm", realmID)
		_ = s.write(opcodeAuthResponse, []byte{realmListRealmNotFound}, true)
		return false
	}
	if s.server.Config.WardenEnabled && !wardenOSAllowed(account.OS) {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "invalid client OS", "os", account.OS)
		_ = s.write(opcodeAuthResponse, []byte{authReject}, true)
		return false
	}
	h := sha1.New()
	_, _ = h.Write([]byte(accountName))
	_, _ = h.Write(make([]byte, 4))
	_, _ = h.Write(localChallenge)
	_, _ = h.Write(s.authSeed[:])
	_, _ = h.Write(account.SessionKey)
	if subtle.ConstantTimeCompare(h.Sum(nil), digestBytes) != 1 {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "invalid session digest")
		_ = s.write(opcodeAuthResponse, []byte{authFailed}, true)
		return false
	}
	if account.Locked && account.LastIP != remoteAddress(s.conn) {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "ip lock")
		_ = s.write(opcodeAuthResponse, []byte{authFailed}, true)
		return false
	}
	country := s.server.ipLocations.Country(remoteAddress(s.conn))
	if iplocation.CountryLockMismatch(account.Locked, account.LockCountry, country) {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "country lock", "country", country)
		_ = s.write(opcodeAuthResponse, []byte{authFailed}, true)
		return false
	}
	// WorldSocket.cpp:555-562: the negative-mutetime arm runs before the ban
	// and security checks, so a banned account still gets its pending mute
	// persisted via LOGIN_UPD_MUTE_TIME_LOGIN.
	account.MuteTime = normalizeLoginMuteTime(ctx, s.server.AuthStore.DB, account.ID, account.MuteTime)
	if banned, err := accountBanned(ctx, s.server.AuthStore, account.ID); err != nil || banned {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "account ban")
		_ = s.write(opcodeAuthResponse, []byte{authBanned}, true)
		return false
	}
	if s.server.allowedSecurityLevel > 0 && account.Security < s.server.allowedSecurityLevel {
		s.debug("world authentication rejected", "account", debugAccount, "reason", "security level below realm limit", "security", account.Security, "required", s.server.allowedSecurityLevel)
		_ = s.write(opcodeAuthResponse, []byte{authUnavailable}, true)
		return false
	}
	if !s.server.kickDuplicateAccountSessions(account.ID, s) {
		return false
	}
	// LOGIN_UPD_LAST_IP (WorldSocket.cpp:588) is a fire-and-forget Execute:
	// a failed write must not strand the login with no auth response.
	if _, err := s.server.AuthStore.DB.ExecContext(ctx, "UPDATE account SET last_ip = ? WHERE id = ?", remoteAddress(s.conn), account.ID); err != nil {
		s.debug("account last_ip update failed", "account", accountName, "error", err)
	}
	s.authed = true
	s.accountID = account.ID
	s.accountName = accountName
	// The C++ auth handshake SELECTs account.recruiter into the session
	// (WorldSocket.cpp:267 → WorldSession.cpp:135). Error-tolerant: a
	// missing column or failed query leaves the zero (no-recruiter) state,
	// which the RAF check treats as no link, like C++'s default 0.
	s.recruiterID = accountRecruiterID(ctx, s.server.AuthStore.DB, account.ID)
	s.isRecruiter = accountIsRecruiter(ctx, s.server.AuthStore.DB, account.ID)
	s.security = account.Security
	s.muteTime = account.MuteTime
	s.locale = account.Locale
	s.gmChat = false
	s.gmMessage = false
	if s.gmMessage, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionCommandGMChat); err != nil {
		s.gmMessage = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionCommandGMChat, "error", err)
	}
	if s.twoSideChat, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionTwoSideInteractionChat); err != nil {
		s.twoSideChat = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionTwoSideInteractionChat, "error", err)
	}
	if s.twoSideWhoList, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionTwoSideWhoList); err != nil {
		s.twoSideWhoList = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionTwoSideWhoList, "error", err)
	}
	if s.whoSeeAllSecurityLevels, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionWhoSeeAllSecurityLevels); err != nil {
		s.whoSeeAllSecurityLevels = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionWhoSeeAllSecurityLevels, "error", err)
	}
	if s.twoSideAddFriend, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionTwoSideAddFriend); err != nil {
		s.twoSideAddFriend = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionTwoSideAddFriend, "error", err)
	}
	if s.allowGMFriend, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionAllowGMFriend); err != nil {
		s.allowGMFriend = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionAllowGMFriend, "error", err)
	}
	if s.skipReservedNameCheck, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionSkipCheckCharacterCreationReservedName); err != nil {
		s.skipReservedNameCheck = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionSkipCheckCharacterCreationReservedName, "error", err)
	}
	if s.skipCharCreateTeammask, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionSkipCheckCharacterCreationTeammask); err != nil {
		s.skipCharCreateTeammask = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionSkipCheckCharacterCreationTeammask, "error", err)
	}
	if s.skipCharCreateRacemask, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionSkipCheckCharacterCreationRacemask); err != nil {
		s.skipCharCreateRacemask = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionSkipCheckCharacterCreationRacemask, "error", err)
	}
	if s.skipCharCreateClassmask, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionSkipCheckCharacterCreationClassmask); err != nil {
		s.skipCharCreateClassmask = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionSkipCheckCharacterCreationClassmask, "error", err)
	}
	if s.skipCharCreateDeathKnight, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionSkipCheckCharacterCreationDeathKnight); err != nil {
		s.skipCharCreateDeathKnight = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionSkipCheckCharacterCreationDeathKnight, "error", err)
	}
	if s.twoSideCharacterCreation, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionTwoSideCharacterCreation); err != nil {
		s.twoSideCharacterCreation = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionTwoSideCharacterCreation, "error", err)
	}
	if s.useStartGMLevel, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionUseStartGMLevel); err != nil {
		s.useStartGMLevel = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionUseStartGMLevel, "error", err)
	}
	for _, perm := range []struct {
		id  uint32
		dst *bool
	}{
		{permissionJoinNormalBG, &s.canJoinNormalBG},
		{permissionJoinRandomBG, &s.canJoinRandomBG},
		{permissionJoinArenas, &s.canJoinArenas},
	} {
		if *perm.dst, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, perm.id); err != nil {
			*perm.dst = false
			s.debug("RBAC permission lookup failed", "account", accountName, "permission", perm.id, "error", err)
		}
	}
	s.accountExpansion = account.Expansion
	s.debug("world authentication accepted", "account", accountName, "build", build, "expansion", s.accountExpansion, "gm_chat", s.gmChat, "two_side_chat", s.twoSideChat, "remote", remoteAddress(s.conn))
	s.resetTimeoutTime(false)
	if s.ignoreIdleTimeout, err = accountHasPermission(ctx, s.server.AuthStore.DB, account.ID, s.server.RealmID, account.Security, permissionIgnoreIdleConnection); err != nil {
		s.ignoreIdleTimeout = false
		s.debug("RBAC permission lookup failed", "account", accountName, "permission", permissionIgnoreIdleConnection, "error", err)
	}
	s.loadTutorials(ctx)
	s.pendingAddonInfo = append([]byte(nil), b.Bytes()[b.Position():]...)

	// WorldSocket::HandleAuthSessionCallback (WorldSocket.cpp:600): the warden
	// session initializes before the queue-admission decision, so queued
	// players receive the module handshake while waiting.
	if s.server.Config.WardenEnabled && len(account.SessionKey) == crypto.SRP6SessionKeyLength {
		w, err := newWardenSession(s, account.SessionKey)
		if err != nil {
			s.server.Logger.Error("failed to initialize warden for session", "account", s.accountName, "error", err)
		} else {
			s.warden = w
		}
	}

	// WorldSession::WorldSession (WorldSession.cpp:154): the account is marked
	// online when the socket-backed session is constructed, i.e. at
	// auth-session acceptance before queue admission — not at character login.
	if _, err := s.server.AuthStore.ExecStatement(ctx, "LOGIN_UPD_ACCOUNT_ONLINE", account.ID); err != nil {
		s.debug("account online flag update failed", "account", accountName, "error", err)
	}

	if s.server.checkQueue(s, ctx, account) {
		return true
	}
	return s.initializeSession(ctx)
}

func (s *session) initializeSession(ctx context.Context) bool {
	// WorldSession::InitializeSessionCallback (WorldSession.cpp:1325): a session
	// promoted out of the queue answers with the 1-byte SendAuthWaitQue(0)
	// form; a fresh login gets the 11-byte short form. inQueue is cleared only
	// after the response, matching SetInQueue(false) after the send.
	wasQueued := s.inQueue
	if wasQueued {
		if err := s.write(opcodeAuthResponse, []byte{authOK}, true); err != nil {
			return false
		}
	} else {
		authBuf := protocol.NewBuffer(11)
		authBuf.WriteU8(authOK)
		authBuf.WriteU32(0)
		authBuf.WriteU8(0)
		authBuf.WriteU32(0)
		authBuf.WriteU8(s.accountExpansion)
		if err := s.write(opcodeAuthResponse, authBuf.Bytes(), true); err != nil {
			return false
		}
	}
	s.inQueue = false
	// AddonHandler::BuildAddonPacket (AddonHandler.cpp) returns false on a
	// broken addon packet and the caller sends nothing — only build and send
	// SMSG_ADDON_INFO when the parse succeeded.
	if addonInfo, ok := buildAddonInfoResponse(s.pendingAddonInfo); ok {
		if err := s.write(uint16(protocol.OpcodeSMSG_ADDON_INFO), addonInfo, true); err != nil {
			return false
		}
	}
	s.pendingAddonInfo = nil
	cacheVersion := protocol.NewBuffer(4)
	cacheVersion.WriteU32(s.server.clientCacheVersion)
	if err := s.write(uint16(protocol.OpcodeSMSG_CLIENTCACHE_VERSION), cacheVersion.Bytes(), true); err != nil {
		return false
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_TUTORIAL_FLAGS), buildTutorialFlags(s.tutorials), true); err != nil {
		return false
	}
	return true
}

func (s *Server) checkQueue(sess *session, ctx context.Context, account *account) bool {
	if s.playerLimit == 0 {
		return false
	}
	// World::AddSession_ (World.cpp:350): Sessions = m_sessions.size() counts
	// active AND queued sessions, then --Sessions so the newcomer never counts
	// itself against the limit.
	s.sessionsMu.RLock()
	total := 0
	for current := range s.sessions {
		if current == sess || !current.authed {
			continue
		}
		total++
	}
	s.sessionsMu.RUnlock()
	if uint32(total) < s.playerLimit {
		return false
	}
	skipQueue, err := accountHasPermission(ctx, s.AuthStore.DB, account.ID, s.RealmID, account.Security, permissionSkipQueue)
	if err != nil {
		sess.debug("queue permission lookup failed", "account", account.ID, "error", err)
	} else if skipQueue {
		return false
	}
	// World::HasRecentlyDisconnected (World.cpp:382): an account that dropped
	// (non-queued disconnect, World.cpp:3114) skips the queue on re-login;
	// the C++ expiry arm never fires, so the skip lasts for server lifetime.
	if s.recentlyDisconnected(account.ID) {
		sess.debug("queue skipped: recent disconnect", "account", account.ID)
		return false
	}
	s.sessionsMu.Lock()
	sess.inQueue = true
	s.queuedSessions = append(s.queuedSessions, sess)
	pos := uint32(len(s.queuedSessions))
	s.sessionsMu.Unlock()
	sess.debug("player queued", "account", account.ID, "position", pos)
	// World::AddQueuedPlayer (World.cpp:415): the FIRST queue response is the
	// full SendAuthResponse(AUTH_WAIT_QUEUE, shortForm=false) form — billing
	// fields + expansion + queue position + migration flag. The 6-byte form is
	// only used for later position updates (SendAuthWaitQue).
	buf := protocol.NewBuffer(16)
	buf.WriteU8(authWaitQueue)
	buf.WriteU32(0)
	buf.WriteU8(0)
	buf.WriteU32(0)
	buf.WriteU8(account.Expansion)
	buf.WriteU32(pos)
	buf.WriteU8(0)
	_ = sess.write(opcodeAuthResponse, buf.Bytes(), true)
	return true
}

// recentlyDisconnected mirrors World::HasRecentlyDisconnected (World.cpp:382):
// the C++ expiry arm is dead code — difftime(disconnectTime, now) is negative
// for any past disconnect, hence always < tolerance, so an entry is never
// pruned and any previously disconnected account skips the queue for the
// life of the server (tolerance 0 disables the check entirely, as in C++).
func (s *Server) recentlyDisconnected(accountID uint32) bool {
	tolerance := s.Config.DisconnectToleranceInterval
	if tolerance == 0 || accountID == 0 {
		return false
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	_, ok := s.disconnectTimes[accountID]
	return ok
}

func (s *Server) promoteQueuedPlayers() {
	promotedAny := false
	for s.tryPromoteQueueFront() {
		promotedAny = true
	}
	if promotedAny {
		s.updateQueuePositions()
	}
}

// tryPromoteQueueFront mirrors the promotion arm of World::RemoveQueuedPlayer
// (World.cpp:424): while a slot is free the queue head is initialized. A failed
// account load re-queues the session at the front instead of dropping it.
func (s *Server) tryPromoteQueueFront() bool {
	s.sessionsMu.Lock()
	if len(s.queuedSessions) == 0 {
		s.sessionsMu.Unlock()
		return false
	}
	activeCount := 0
	for current := range s.sessions {
		if current.authed && !current.inQueue {
			activeCount++
		}
	}
	if s.playerLimit > 0 && uint32(activeCount) >= s.playerLimit {
		s.sessionsMu.Unlock()
		return false
	}
	promoted := s.queuedSessions[0]
	s.queuedSessions = s.queuedSessions[1:]
	s.sessionsMu.Unlock()
	promoted.debug("player promoted from queue", "account", promoted.accountID)
	account, err := loadAccount(context.Background(), s.AuthStore, promoted.accountName, s.RealmID)
	if err != nil || account == nil {
		promoted.debug("queue promotion failed: account not found", "account", promoted.accountName)
		s.sessionsMu.Lock()
		s.queuedSessions = append([]*session{promoted}, s.queuedSessions...)
		s.sessionsMu.Unlock()
		return false
	}
	promoted.initializeSession(context.Background())
	return true
}

// removeQueuedSessionLocked splices a session out of the login queue.
// Callers must hold sessionsMu.
func (s *Server) removeQueuedSessionLocked(sess *session) bool {
	for i, queued := range s.queuedSessions {
		if queued == sess {
			s.queuedSessions = append(s.queuedSessions[:i], s.queuedSessions[i+1:]...)
			return true
		}
	}
	return false
}

// updateQueuePositions mirrors the tail of World::RemoveQueuedPlayer
// (World.cpp:424): every remaining queued session gets its new 1-based
// position via the 6-byte SendAuthWaitQue form.
func (s *Server) updateQueuePositions() {
	s.sessionsMu.RLock()
	queued := append([]*session(nil), s.queuedSessions...)
	s.sessionsMu.RUnlock()
	for i, qs := range queued {
		buf := protocol.NewBuffer(6)
		buf.WriteU8(authWaitQueue)
		buf.WriteU32(uint32(i + 1))
		buf.WriteU8(0)
		_ = qs.write(opcodeAuthResponse, buf.Bytes(), true)
	}
}

func wardenOSAllowed(osName string) bool { return osName == "Win" || osName == "OSX" }

func normalizeLoginMuteTime(ctx context.Context, db *sql.DB, accountID uint32, muteTime int64) int64 {
	if muteTime >= 0 {
		return muteTime
	}
	absolute := time.Now().Unix() - muteTime
	if db != nil {
		_, _ = db.ExecContext(ctx, "UPDATE account SET mutetime = ? WHERE id = ?", absolute, accountID)
	}
	return absolute
}

// kickDuplicateAccountSessions mirrors the old-session arms of World::AddSession_
// (World.cpp:320): the previous session for the account is kicked so the new
// login can take its place. It returns false when the new session must be kicked
// instead — World::RemoveSession refuses to replace a session whose player is
// still loading. C++ serializes this through the addSessQueue world-update
// thread, so the scan-and-replace is atomic there; Go auth runs per-connection,
// so the whole scan, kick, and claim holds the write lock and the claim
// (current.accountID) lands before authed is set — otherwise two logins whose
// DB round trips overlap both pass the old authed-only scan and both survive,
// which C++'s account-keyed session map makes impossible.
func (s *Server) kickDuplicateAccountSessions(accountID uint32, current *session) bool {
	if s == nil || accountID == 0 {
		return true
	}
	s.sessionsMu.Lock()
	duplicates := make([]*session, 0)
	for sess := range s.sessions {
		if sess != current && sess.accountID == accountID {
			if sess.playerLoading {
				s.sessionsMu.Unlock()
				current.debug("new login rejected: previous session still loading player", "account", current.accountName)
				if current.conn != nil {
					_ = current.conn.Close()
				}
				return false
			}
			duplicates = append(duplicates, sess)
		}
	}
	queuedRemoved := false
	for _, sess := range duplicates {
		sess.superseded = true
		delete(s.sessions, sess)
		// World::AddSession_ removes a queued old session from the login
		// queue synchronously via RemoveQueuedPlayer, not on socket close.
		if s.removeQueuedSessionLocked(sess) {
			queuedRemoved = true
		}
	}
	current.accountID = accountID
	s.sessionsMu.Unlock()
	if queuedRemoved {
		s.updateQueuePositions()
	}
	for _, sess := range duplicates {
		sess.debug("session replaced by new login", "account", sess.accountName)
		if sess.conn != nil {
			_ = sess.conn.Close()
		}
	}
	return true
}

func (s *session) loadTutorials(ctx context.Context) {
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	row := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT tut0, tut1, tut2, tut3, tut4, tut5, tut6, tut7 FROM account_tutorial WHERE accountId = ?", s.accountID)
	var tut0, tut1, tut2, tut3, tut4, tut5, tut6, tut7 uint32
	if err := row.Scan(&tut0, &tut1, &tut2, &tut3, &tut4, &tut5, &tut6, &tut7); err == nil {
		s.tutorials = [8]uint32{tut0, tut1, tut2, tut3, tut4, tut5, tut6, tut7}
		s.tutorialsInDB = true
	}
}

func (s *session) saveTutorials(ctx context.Context) {
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	if s.tutorialsInDB {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE account_tutorial SET tut0 = ?, tut1 = ?, tut2 = ?, tut3 = ?, tut4 = ?, tut5 = ?, tut6 = ?, tut7 = ? WHERE accountId = ?",
			s.tutorials[0], s.tutorials[1], s.tutorials[2], s.tutorials[3], s.tutorials[4], s.tutorials[5], s.tutorials[6], s.tutorials[7], s.accountID)
	} else {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "INSERT INTO account_tutorial(tut0, tut1, tut2, tut3, tut4, tut5, tut6, tut7, accountId) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
			s.tutorials[0], s.tutorials[1], s.tutorials[2], s.tutorials[3], s.tutorials[4], s.tutorials[5], s.tutorials[6], s.tutorials[7], s.accountID)
		s.tutorialsInDB = true
	}
}

func (s *session) handleTutorialFlag(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	b := protocol.NewReader(payload)
	data, err := b.ReadU32()
	if err != nil {
		return true
	}
	index := data / 32
	if index < 8 {
		s.tutorials[index] |= 1 << (data % 32)
		s.saveTutorials(ctx)
	}
	return true
}

func (s *session) handleTutorialClear(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	for i := range s.tutorials {
		s.tutorials[i] = 0xFFFFFFFF
	}
	s.saveTutorials(ctx)
	return true
}

func (s *session) handleTutorialReset(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	for i := range s.tutorials {
		s.tutorials[i] = 0
	}
	s.saveTutorials(ctx)
	return true
}

func (s *session) handlePing(ctx context.Context, payload []byte) bool {
	b := protocol.NewReader(payload)
	ping, err := b.ReadU32()
	if err != nil {
		// Truncated ping closes the connection: WorldSocket::ReadDataHandler
		// (WorldSocket.cpp:315-324) catches ByteBufferException and returns
		// ReadDataHandlerResult::Error, and OnRead calls CloseSocket on any
		// non-Ok result (WorldSocket.cpp:196-204).
		return false
	}
	latency, err := b.ReadU32()
	if err != nil {
		return false
	}
	// Reference: WorldSocket::HandlePing — over-speed ping protection with a 27 second window,
	// latency tracking on the session, and a SMSG_PONG echo of the ping counter.
	now := time.Now()
	if s.lastPing.IsZero() {
		s.lastPing = now
	} else {
		diff := now.Sub(s.lastPing)
		s.lastPing = now
		if diff < overspeedPingWindow {
			s.overSpeedPings++
			if s.server != nil && s.server.Config.MaxOverSpeedPings != 0 && s.overSpeedPings > s.server.Config.MaxOverSpeedPings {
				if s.server.AuthStore == nil {
					return true
				}
				skip, permErr := accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionSkipCheckOverSpeedPing)
				if permErr != nil {
					// WorldSocket::HandlePing (WorldSocket.cpp:655): the reference
					// consults in-memory RBAC, which has no failure mode — a lookup
					// failure must not kick the way a missing permission does.
					s.debug("over-speed ping permission lookup failed", "account", s.accountName, "error", permErr)
				} else if !skip {
					s.debug("session kicked for over-speed pings", "account", s.accountName)
					return false
				}
			}
		} else {
			s.overSpeedPings = 0
		}
	}
	s.latency.Store(latency)
	response := protocol.NewBuffer(4)
	response.WriteU32(ping)
	return s.write(opcodePong, response.Bytes(), true) == nil
}

// handleKeepAlive mirrors WorldSocket::ReadDataHandler case CMSG_KEEP_ALIVE (WorldSocket.cpp:348).
// An empty client heartbeat packet; it only refreshes the in-world activity timeout
// (ResetTimeOutTime(true)), so keep-alives never extend the character-select idle timer.
func (s *session) handleKeepAlive() bool {
	s.resetTimeoutTime(true)
	return true
}

// resetTimeoutTime mirrors WorldSession::ResetTimeOutTime (WorldSession.cpp:733):
// with a live player the in-world timeout (SocketTimeOutTimeActive) applies; otherwise
// the character-select timeout (SocketTimeOutTime) applies unless onlyActive is set.
func (s *session) resetTimeoutTime(onlyActive bool) {
	var timeoutMs int64
	switch {
	case s.playerLoaded:
		timeoutMs = int64(s.server.Config.SocketTimeOutTimeActive)
	case !onlyActive:
		timeoutMs = int64(s.server.Config.SocketTimeOutTime)
	default:
		return
	}
	s.timeoutTime.Store(time.Now().Add(time.Duration(timeoutMs) * time.Millisecond).Unix())
}

func (s *session) decrypt(data []byte) error {
	if s.crypt == nil {
		return nil
	}
	return s.crypt.DecryptRecv(data)
}

func (s *session) write(opcode uint16, payload []byte, encrypt bool) error {
	_, err := s.writeWithStatus(opcode, payload, encrypt)
	return err
}

func (s *session) writeWithStatus(opcode uint16, payload []byte, encrypt bool) (bool, error) {
	if s != nil && s.authed && s.server != nil && s.server.Features != nil && s.server.Features.Scripts != nil {
		// Eluna packet send hooks (src/server/game/LuaEngine/PacketHooks.cpp:35-80):
		// server-any (SERVER_EVENT_ON_PACKET_SEND = 7) then per-opcode event-7
		// bindings, 1 result each. Bool-false drops the packet. Lua gets a
		// throwaway copy per stage and the C++ never re-reads it, so in-place
		// Lua edits cannot alter the wire packet.
		blocked, hookErr := firePacketSendHooks(s.server.Features.Scripts, context.Background(), uint32(opcode), payload, s.luaPlayer())
		if hookErr != nil {
			s.debug("lua packet send hook failed", "account", s.accountName, "opcode", opcode, "error", hookErr)
		}
		if blocked {
			return false, nil
		}
	}
	if s != nil && s.captureUpdatePackets && (opcode == uint16(protocol.OpcodeSMSG_UPDATE_OBJECT) || opcode == uint16(protocol.OpcodeSMSG_COMPRESSED_UPDATE_OBJECT)) {
		s.capturedUpdatePackets = append(s.capturedUpdatePackets, protocol.PacketFrom(opcode, append([]byte(nil), payload...)))
		return true, nil
	}
	if s != nil && s.server != nil && s.server.TraceRecorder != nil {
		state := opcodeName(uint32(opcode))
		if s.traceStatePrefix != "" {
			state = s.traceStatePrefix + " " + state
		}
		s.server.TraceRecorder.Record(protocoltrace.ServerToClient, uint32(opcode), payload, state)
	}
	if s == nil || s.conn == nil {
		return false, nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	frame, headerSize, err := protocol.EncodeServerFrame(opcode, payload)
	if err != nil {
		return false, err
	}
	if encrypt && s.crypt != nil {
		if err := s.crypt.EncryptSend(frame[:headerSize]); err != nil {
			return false, err
		}
	}
	for len(frame) > 0 {
		n, err := s.conn.Write(frame)
		if err != nil {
			return false, err
		}
		frame = frame[n:]
	}
	if opcode != uint16(protocol.OpcodeSMSG_UPDATE_OBJECT) && opcode != uint16(protocol.OpcodeSMSG_COMPRESSED_UPDATE_OBJECT) {
		s.debug("world packet sent", "account", s.accountName, "opcode", opcodeName(uint32(opcode)), "size", len(payload))
	}
	return true, nil
}

func loadAccount(ctx context.Context, store *database.Store, username string, realmID uint32) (*account, error) {
	var result account
	var locked int64
	var expansion sql.NullInt64
	query := "SELECT id, session_key_auth, last_ip, locked, lock_country, os, mutetime, expansion, locale FROM account WHERE username = ? AND session_key_auth IS NOT NULL LIMIT 1"
	if store.Backend == database.BackendSQLite {
		query = "SELECT id, session_key_auth, last_ip, locked, lock_country, os, mutetime, expansion, locale FROM account WHERE UPPER(username) = UPPER(?) AND session_key_auth IS NOT NULL LIMIT 1"
	}
	var muteTime sql.NullInt64
	var locale sql.NullInt64
	// WorldSocket.cpp:267: the locale column is taken raw into the session's
	// LocaleConstant index; a legacy account table without the column falls
	// through to the legacy query below, which leaves Locale at 0 (enUS).
	err := store.DB.QueryRowContext(ctx, query, username).Scan(&result.ID, &result.SessionKey, &result.LastIP, &locked, &result.LockCountry, &result.OS, &muteTime, &expansion, &locale)
	if err != nil {
		fallbackQuery := "SELECT id, session_key_auth, last_ip, locked, lock_country, os FROM account WHERE username = ? AND session_key_auth IS NOT NULL LIMIT 1"
		if store.Backend == database.BackendSQLite {
			fallbackQuery = "SELECT id, session_key_auth, last_ip, locked, lock_country, os FROM account WHERE UPPER(username) = UPPER(?) AND session_key_auth IS NOT NULL LIMIT 1"
		}
		err = store.DB.QueryRowContext(ctx, fallbackQuery, username).Scan(&result.ID, &result.SessionKey, &result.LastIP, &locked, &result.LockCountry, &result.OS)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		muteTime = sql.NullInt64{}
	}
	if muteTime.Valid {
		result.MuteTime = muteTime.Int64
	}
	if locale.Valid {
		result.Locale = uint8(locale.Int64)
	}
	// AccountInfo ctor (WorldSocket.cpp:267, Common.h:82-94): Locale >=
	// TOTAL_LOCALES (9, ruRU is the last valid index) clamps to LOCALE_enUS,
	// so locale lookups read the enUS row instead of falling back to base text.
	if result.Locale >= uint8(len(localeNames)) {
		result.Locale = 0
	}
	result.Locked = locked != 0
	// WorldSocket.cpp:283 (AccountInfo ctor): the expansion column is taken raw —
	// a stored 0 (classic) stays 0; only values above the world's expansion clamp down.
	if expansion.Valid {
		result.Expansion = uint8(expansion.Int64)
	}
	// WorldSocket.cpp:267 (AccountInfo ctor): the auth query's ORDER BY
	// aa.RealmID DESC LIMIT 1 picks the realm-specific access row over the
	// global (-1) row — MAX would wrongly promote a global GM on a realm
	// where they were explicitly demoted (or vice versa).
	security, err := accountSecurityLevel(ctx, store.DB, result.ID, realmID)
	if err != nil {
		return nil, err
	}
	result.Security = security
	return &result, nil
}

// accountSecurityLevel mirrors the account_access arm of
// LOGIN_SEL_ACCOUNT_INFO_BY_NAME (LoginDatabase.cpp:49): the realm-specific
// row wins over the global RealmID=-1 row; a missing row or table yields
// SEC_PLAYER (0), matching C++ GetUInt8 on the NULL LEFT JOIN field.
func accountSecurityLevel(ctx context.Context, db *sql.DB, accountID uint32, realmID uint32) (uint8, error) {
	if db == nil {
		return 0, nil
	}
	for _, rid := range []any{realmID, -1} {
		var level sql.NullInt64
		err := db.QueryRowContext(ctx, "SELECT SecurityLevel FROM account_access WHERE AccountID = ? AND RealmID = ?", accountID, rid).Scan(&level)
		if err == nil {
			if level.Valid {
				return uint8(level.Int64), nil
			}
			return 0, nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "no such table") || strings.Contains(lower, "doesn't exist") || strings.Contains(lower, "unknown table") {
			return 0, nil
		}
		return 0, err
	}
	return 0, nil
}

// ipBanned mirrors WorldSocket::CheckIpCallback (WorldSocket.cpp:56): any
// ip_banned row for this exact IP whose ban is still live (unbandate > now,
// or permanent unbandate = bandate) rejects the socket. A failed lookup
// fails open like the C++ null-result arm.
func ipBanned(ctx context.Context, store *database.Store, ip string) bool {
	if store == nil || store.DB == nil || ip == "" {
		return false
	}
	var count int64
	if err := store.DB.QueryRowContext(ctx, "SELECT COUNT(1) FROM ip_banned WHERE ip = ? AND (unbandate > ? OR unbandate = bandate)", ip, timeNow()).Scan(&count); err != nil {
		return false
	}
	return count != 0
}

func accountBanned(ctx context.Context, store *database.Store, id uint32) (bool, error) {
	var count int64
	err := store.DB.QueryRowContext(ctx, "SELECT COUNT(1) FROM account_banned WHERE id = ? AND active = 1 AND (unbandate > ? OR unbandate = bandate)", id, timeNow()).Scan(&count)
	return count != 0, err
}

// accountRecruiterID reads the account.recruiter column the C++ auth
// handshake loads into every session (WorldSocket.cpp:267). Any error —
// including a schema without the column — yields 0 (no recruiter), which
// the recruit-a-friend summon gate reads as "no link".
func accountRecruiterID(ctx context.Context, db *sql.DB, accountID uint32) uint32 {
	var recruiter uint32
	if err := db.QueryRowContext(ctx, "SELECT recruiter FROM account WHERE id = ?", accountID).Scan(&recruiter); err != nil {
		return 0
	}
	return recruiter
}

// accountIsRecruiter mirrors the IsRectuiter arm of the C++ auth handshake
// (WorldSocket.cpp:273-283): fields[12] is the LEFT JOIN account r ON
// a.id = r.recruiter row id, non-zero exactly when this account has
// recruited someone. Any error yields false.
func accountIsRecruiter(ctx context.Context, db *sql.DB, accountID uint32) bool {
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1 FROM account WHERE recruiter = ? LIMIT 1", accountID).Scan(&one); err != nil {
		return false
	}
	return true
}

func timeNow() int64 { return time.Now().Unix() }

func remoteAddress(conn net.Conn) string {
	address := conn.RemoteAddr().String()
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return strings.TrimSpace(address)
}

func (s *Server) debug(message string, args ...any) {
	if s.Logger != nil {
		s.Logger.Debug(message, args...)
	}
}

func (s *session) debug(message string, args ...any) {
	if s != nil && s.server != nil {
		s.server.debug(message, args...)
	}
}

func (s *session) logout() {
	ctx := context.Background()
	if s.duelPartner != 0 {
		s.endDuel(false, 0, false)
	}
	if err := s.completeLogoutWithPacket(ctx, false); err != nil {
		s.debug("player disconnect cleanup failed", "account", s.accountName, "error", err)
	}
}

type Features struct {
	Config  config.Config
	LFG     *LFGManager
	NPCBots *NPCBotManager
	Scripts *scripting.Runtime
}

func NewFeatures(c config.Config, stores *database.Set, logger *slog.Logger) *Features {
	lfgManager := NewLFGManager(c.SoloLFGEnable)
	lfgManager.SetOptions(uint32(c.DungeonFinderOptionsMask))
	return &Features{Config: c, LFG: lfgManager, NPCBots: NewNPCBotManager(stores.Characters, stores.World, c.NPCBots), Scripts: scripting.NewRuntime(scripting.Config{Enabled: c.LuaEnabled, ScriptPath: c.LuaScriptPath, CoreName: version.Product, CoreVersion: version.String(), RealmID: c.RealmID, CoreExpansion: c.Expansion, AuthDatabase: stores.Auth.DB, CharacterDB: stores.Characters.DB, WorldDatabase: stores.World.DB, Logger: logger})}
}

func (f *Features) Initialize(ctx context.Context) error {
	if err := f.NPCBots.Initialize(ctx); err != nil {
		return err
	}
	return f.Scripts.Load(ctx)
}

func (f *Features) OnPlayerLogin() {
	f.LFG.OnLogin()
}

func (s *session) handleNameQuery(ctx context.Context, payload []byte) bool {
	guids, err := readObjectGUIDCandidates(payload)
	if err != nil {
		s.debug("name query rejected", "account", s.accountName, "error", err)
		return true
	}
	requestedGUID := guids[0]
	var name string
	var race, gender, class int64
	resolvedGUID := uint64(0)
	resolved := false
	for _, guid := range guids {
		lowGUID := guid & 0xFFFFFFFF
		candidates := []uint64{guid}
		if lowGUID != 0 && lowGUID != guid {
			candidates = append(candidates, lowGUID)
		}
		for _, candidate := range candidates {
			if s.player != nil && (s.player.GUID == candidate || s.player.GUID == lowGUID) {
				name, race, gender, class = s.player.Name, int64(s.player.Race), int64(s.player.Gender), int64(s.player.Class)
				resolved = true
			} else if online := s.server.findSessionByGUID(candidate); online != nil && online.player != nil {
				name, race, gender, class = online.player.Name, int64(online.player.Race), int64(online.player.Gender), int64(online.player.Class)
				resolved = true
			} else if cached, ok := s.characterNames[candidate]; ok {
				name, race, gender, class = cached.Name, int64(cached.Race), int64(cached.Gender), int64(cached.Class)
				resolved = true
			} else if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				err = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT name, race, gender, class FROM characters WHERE guid = ? AND (deleteInfos_Name IS NULL OR deleteInfos_Name = '')", candidate).Scan(&name, &race, &gender, &class)
				if err != nil && isMissingColumn(err) {
					err = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT name, race, gender, class FROM characters WHERE guid = ?", candidate).Scan(&name, &race, &gender, &class)
				}
				resolved = err == nil
				if !resolved && !errors.Is(err, sql.ErrNoRows) {
					s.debug("name query lookup failed", "account", s.accountName, "guid", guid, "candidate", candidate, "error", err)
				}
			}
			if resolved {
				resolvedGUID = guid
				break
			}
		}
		if resolved {
			break
		}
	}
	packet := protocol.NewBuffer(32)
	if resolvedGUID == 0 {
		resolvedGUID = requestedGUID
	}
	packet.WritePackedGUID(resolvedGUID)
	if !resolved {
		packet.WriteU8(1)
		return s.write(uint16(protocol.OpcodeSMSG_NAME_QUERY_RESPONSE), packet.Bytes(), true) == nil
	}
	packet.WriteU8(0)
	packet.WriteCString(name)
	packet.WriteU8(0)
	packet.WriteU8(uint8(race))
	packet.WriteU8(uint8(gender))
	packet.WriteU8(uint8(class))
	declined := [5]string{}
	declinedLoaded := false
	guid := resolvedGUID
	lowGUID := guid & 0xFFFFFFFF
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil && ((s.player != nil && (s.player.GUID == guid || s.player.GUID == lowGUID)) || s.server.findSessionByGUID(guid) != nil || s.server.findSessionByGUID(lowGUID) != nil) {
		declinedLoaded = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT genitive, dative, accusative, instrumental, prepositional FROM character_declinedname WHERE guid = ?`, lowGUID).Scan(&declined[0], &declined[1], &declined[2], &declined[3], &declined[4]) == nil
	}
	if declinedLoaded {
		packet.WriteU8(1)
		for _, name := range declined {
			packet.WriteCString(name)
		}
	} else {
		packet.WriteU8(0)
	}
	return s.write(uint16(protocol.OpcodeSMSG_NAME_QUERY_RESPONSE), packet.Bytes(), true) == nil
}

func (s *session) handleQueryTime() bool {
	now := time.Now()
	// QueryHandler.cpp:83-88 + World.cpp:3234-3237 (GetNextDailyResetTime):
	// the second u32 is the next daily-quest reset minus now, where the next
	// reset is the next local reset hour per Quests.DailyResetTime (default 3).
	delta := nextDailyQuestResetTime(now, s.dailyQuestResetTimeHour()).Sub(now)
	packet := protocol.NewBuffer(8)
	packet.WriteU32(uint32(now.Unix()))
	packet.WriteU32(uint32(delta.Seconds()))
	return s.write(uint16(protocol.OpcodeSMSG_QUERY_TIME_RESPONSE), packet.Bytes(), true) == nil
}

// nextDailyQuestResetTime mirrors World::GetNextDailyResetTime
// (World.cpp:3234-3237) via GetLocalHourTimestamp(t, hour, onlyAfterTime=true)
// (Util.cpp:82-95): midnight local + hour, plus a day when the hour is not
// strictly after now. hour is CONFIG_DAILY_QUEST_RESET_TIME_HOUR
// ("Quests.DailyResetTime", World.cpp:982); out of range (> 23) falls back
// to 3, as the C++ load does (World.cpp:983-986).
func nextDailyQuestResetTime(now time.Time, hour uint32) time.Time {
	if hour > 23 {
		hour = 3
	}
	next := time.Date(now.Year(), now.Month(), now.Day(), int(hour), 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

// dailyQuestResetTimeHour reads CONFIG_DAILY_QUEST_RESET_TIME_HOUR from the
// server config; 3 when the server is absent (the World.cpp:982 default).
func (s *session) dailyQuestResetTimeHour() uint32 {
	if s == nil || s.server == nil {
		return 3
	}
	return s.server.Config.DailyQuestResetTimeHour
}

func (s *session) handlePlayedTime(ctx context.Context, payload []byte) bool {
	// Opcodes.cpp:591 STATUS_LOGGEDIN — the handler is unreachable without a
	// logged-in player, so there is no pre-login DB-fallback arm; C++ never
	// answers this opcode before login.
	if !s.playerLoaded || s.player == nil {
		return true
	}
	reader := protocol.NewReader(payload)
	// CharacterPackets.h:117 — TriggerScriptEvent defaults to false and the
	// reply goes out even on a truncated packet.
	trigger, err := reader.ReadU8()
	if err != nil {
		trigger = 0
	}
	s.updatePlayedTime(time.Now())
	total, level := int64(s.player.TotalPlayedTime), int64(s.player.LevelPlayedTime)
	packet := protocol.NewBuffer(9)
	packet.WriteU32(uint32(total))
	packet.WriteU32(uint32(level))
	packet.WriteU8(trigger)
	return s.write(uint16(protocol.OpcodeSMSG_PLAYED_TIME), packet.Bytes(), true) == nil
}

func (s *session) handleZoneUpdate(ctx context.Context, payload []byte) bool {
	reader := protocol.NewReader(payload)
	zone, err := reader.ReadU32()
	if err != nil {
		return true
	}
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// MiscHandler.cpp:518 ("use server side data") + Player::UpdatePosition
	// (Player.cpp:6468-6473): the reported zone is only a hint — the zone the
	// update machinery runs on comes from GetZoneAndAreaId on the player's
	// server-side coordinates. zoneAndAreaID computes exactly that, so the
	// channel walk gets the server-side zone, not the client value.
	zoneID, areaID := s.server.zoneAndAreaID(s.player.Map, s.player.X, s.player.Y, s.player.Z, zone)
	s.updateLocalChannels(zoneID)
	s.exploreArea(ctx, areaID)
	s.streamNearbyObjects(ctx)
	if _, err := s.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_ZONE", zoneID, s.playerGUID); err != nil {
		s.debug("zone update failed", "account", s.accountName, "zone", zone, "error", err)
		return true
	}
	return true
}

func (s *session) handleSetActionBarToggles(payload []byte) bool {
	reader := protocol.NewReader(payload)
	toggles, err := reader.ReadU8()
	if err != nil {
		return true
	}
	if s.player != nil {
		s.player.ActionBars = uint32(toggles)
		if packet, err := s.server.buildPlayerValuesUpdate(s.playerGUID, map[int]uint32{unitFieldPlayerFieldBytes: playerFieldBytesValue(*s.player)}); err == nil && packet != nil {
			_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
	}
	return true
}

// actionButtonDataValid mirrors Player::IsActionButtonDataValid
// (Player.cpp:6362-6414): the button must be below MAX_ACTION_BUTTONS
// (Player.h:217, 144), spell actions must name an existing spell the player
// knows (Player::HasSpell — known and not disabled), item actions must name
// an existing item template, and the type must be one of the known
// ActionButtonType values (Player.h:172-177: SPELL=0x00, C=0x01, EQSET=0x20,
// MACRO=0x40, CMACRO=0x41, ITEM=0x80). The MAX_ACTION_BUTTON_ACTION_VALUE
// (0x01000000) gate is vacuous here: the action arrives pre-masked to the
// low 24 bits (ACTION_BUTTON_ACTION), so it can never reach the bound.
func (s *session) actionButtonDataValid(ctx context.Context, button uint8, action uint32, actionType uint8) bool {
	if button >= 144 || s.player == nil {
		return false
	}
	switch actionType {
	case 0x00: // ACTION_BUTTON_SPELL
		if s.server == nil || s.server.Data == nil {
			return false
		}
		if _, found, err := s.server.Data.Spell(action); err != nil || !found {
			return false
		}
		for _, learned := range s.player.Spells {
			if learned.ID == action && !learned.Disabled {
				return true
			}
		}
		return false
	case 0x80: // ACTION_BUTTON_ITEM
		if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return false
		}
		var one int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM item_template WHERE entry = ? LIMIT 1", action).Scan(&one); err != nil {
			return false
		}
		return true
	case 0x01, 0x20, 0x40, 0x41: // ACTION_BUTTON_C, EQSET, MACRO, CMACRO
		return true
	default:
		return false
	}
}

func (s *session) handleSetActionButton(ctx context.Context, payload []byte) bool {
	reader := protocol.NewReader(payload)
	button, err := reader.ReadU8()
	if err != nil {
		return true
	}
	data, err := reader.ReadU32()
	if err != nil {
		return true
	}
	if button >= 144 || !s.playerLoaded || s.player == nil {
		return true
	}
	if data != 0 && !s.actionButtonDataValid(ctx, button, data&0x00FFFFFF, uint8(data>>24)) {
		// Reference: Player::addActionButton (Player.cpp:6416-6430) drops
		// invalid button data (IsActionButtonDataValid, Player.cpp:6362-6414)
		// instead of storing it.
		return true
	}
	s.player.Actions[button] = data
	spec := int64(s.player.ActiveTalentGroup)
	if data == 0 {
		_, err = s.server.CharactersStore.ExecStatement(ctx, "CHAR_DEL_CHAR_ACTION_BY_BUTTON_SPEC", s.playerGUID, button, spec)
		if err != nil && s.server.CharactersStore.DB != nil {
			_, err = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_action WHERE guid = ? AND button = ? AND spec = ?", s.playerGUID, button, spec)
		}
	} else {
		var action, kind int64
		action = int64(data & 0x00FFFFFF)
		kind = int64(data >> 24)
		result, updateErr := s.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_CHAR_ACTION", action, kind, s.playerGUID, button, spec)
		err = updateErr
		if err == nil && result != nil {
			var affected int64
			affected, err = result.RowsAffected()
			if err == nil && affected == 0 {
				_, err = s.server.CharactersStore.ExecStatement(ctx, "CHAR_INS_CHAR_ACTION", s.playerGUID, spec, button, action, kind)
			}
		} else if s.server.CharactersStore.DB != nil {
			res, dErr := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_action SET action = ?, type = ? WHERE guid = ? AND button = ? AND spec = ?", action, kind, s.playerGUID, button, spec)
			if dErr == nil {
				if aff, _ := res.RowsAffected(); aff == 0 {
					_, err = s.server.CharactersStore.DB.ExecContext(ctx, "INSERT INTO character_action (guid, spec, button, action, type) VALUES (?, ?, ?, ?, ?)", s.playerGUID, spec, button, action, kind)
				}
			} else {
				err = dErr
			}
		}
	}
	if err != nil {
		s.debug("action button update failed", "account", s.accountName, "button", button, "error", err)
		return true
	}
	return true
}

func (s *session) handleUpdateAccountData(ctx context.Context, payload []byte) bool {
	reader := protocol.NewReader(payload)
	typeID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	timestamp, err := reader.ReadU32()
	if err != nil {
		return true
	}
	decompressedSize, err := reader.ReadU32()
	if err != nil {
		return true
	}
	if typeID >= 8 {
		return true
	}
	// MiscHandler.cpp:1196-1205: decompressedSize == 0 is an erase — the row
	// is replaced with timestamp 0 and empty data, then
	// SMSG_UPDATE_ACCOUNT_DATA_COMPLETE carries (type, 0).
	if decompressedSize == 0 {
		var eraseErr error
		if globalAccountDataMask&(1<<typeID) != 0 {
			_, eraseErr = s.server.CharactersStore.ExecStatement(ctx, "CHAR_REP_ACCOUNT_DATA", s.accountID, typeID, 0, "")
		} else if s.playerGUID != 0 {
			_, eraseErr = s.server.CharactersStore.ExecStatement(ctx, "CHAR_REP_PLAYER_ACCOUNT_DATA", s.playerGUID, typeID, 0, "")
		}
		if eraseErr != nil {
			s.debug("account data erase failed", "account", s.accountName, "type", typeID, "error", eraseErr)
			return true
		}
		response := protocol.NewBuffer(8)
		response.WriteU32(typeID)
		response.WriteU32(0)
		return s.write(uint16(protocol.OpcodeSMSG_UPDATE_ACCOUNT_DATA_COMPLETE), response.Bytes(), true) == nil
	}
	if decompressedSize > 0xFFFF {
		return true
	}
	compressed, err := reader.Read(reader.Remaining())
	if err != nil {
		return true
	}
	data, err := decompressAccountData(compressed, decompressedSize)
	if err != nil {
		s.debug("account data decompression failed", "account", s.accountName, "type", typeID, "error", err)
		return true
	}
	// MiscHandler.cpp:837-839 — ByteBuffer::operator>>(std::string) stops
	// at the FIRST null terminator, so SetAccountData stores the payload
	// up to that byte, not just without a trailing null: an interior null
	// truncates the stored string in C++ where Go previously kept the tail.
	if i := bytes.IndexByte(data, 0); i >= 0 {
		data = data[:i]
	}
	var result sql.Result
	if globalAccountDataMask&(1<<typeID) != 0 {
		result, err = s.server.CharactersStore.ExecStatement(ctx, "CHAR_REP_ACCOUNT_DATA", s.accountID, typeID, timestamp, data)
		// WorldSession.cpp:828: character account data keys on the
		// session's stored GUID (m_GUIDLow), which survives logout — a
		// NULL _player post-logout still writes.
	} else if s.playerGUID != 0 {
		result, err = s.server.CharactersStore.ExecStatement(ctx, "CHAR_REP_PLAYER_ACCOUNT_DATA", s.playerGUID, typeID, timestamp, data)
	}
	_ = result
	if err != nil {
		s.debug("account data update failed", "account", s.accountName, "type", typeID, "error", err)
		return true
	}
	response := protocol.NewBuffer(8)
	response.WriteU32(typeID)
	response.WriteU32(0)
	return s.write(uint16(protocol.OpcodeSMSG_UPDATE_ACCOUNT_DATA_COMPLETE), response.Bytes(), true) == nil
}

func (s *session) handleRequestAccountData(ctx context.Context, payload []byte) bool {
	reader := protocol.NewReader(payload)
	typeID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	if typeID >= 8 {
		return true
	}
	var timestamp int64
	var data []byte
	if globalAccountDataMask&(1<<typeID) != 0 {
		err = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT time, data FROM account_data WHERE accountId = ? AND type = ?", s.accountID, typeID).Scan(&timestamp, &data)
	} else if s.playerGUID != 0 {
		err = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT time, data FROM character_account_data WHERE guid = ? AND type = ?", s.playerGUID, typeID).Scan(&timestamp, &data)
	} else {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		timestamp = 0
		data = nil
	} else if err != nil {
		s.debug("account data request failed", "account", s.accountName, "type", typeID, "error", err)
		return true
	}
	compressed, err := compressAccountData(data)
	if err != nil {
		return true
	}
	packet := protocol.NewBuffer(24 + len(compressed))
	if s.playerLoaded {
		packet.WriteU64(s.playerGUID)
	} else {
		packet.WriteU64(0)
	}
	packet.WriteU32(typeID)
	packet.WriteU32(uint32(timestamp))
	packet.WriteU32(uint32(len(data)))
	packet.Write(compressed)
	return s.write(uint16(protocol.OpcodeSMSG_UPDATE_ACCOUNT_DATA), packet.Bytes(), true) == nil
}

func (s *session) handleWorldStateUITimer() bool {
	packet := protocol.NewBuffer(4)
	packet.WriteU32(uint32(time.Now().Unix()))
	return s.write(uint16(protocol.OpcodeSMSG_WORLD_STATE_UI_TIMER_UPDATE), packet.Bytes(), true) == nil
}

// localHourTimestamp mirrors GetLocalHourTimestamp (Util.cpp:82): local
// midnight plus the given hour, pushed one day forward unless strictly after t.
func localHourTimestamp(t int64, hour uint8) int64 {
	tm := time.Unix(t, 0).In(time.Local)
	midnight := time.Date(tm.Year(), tm.Month(), tm.Day(), 0, 0, 0, 0, time.Local)
	h := midnight.Add(time.Duration(hour) * time.Hour)
	if h.Unix() <= t {
		h = h.Add(24 * time.Hour)
	}
	return h.Unix()
}

// subsequentInstanceResetTime mirrors InstanceSaveManager::GetSubsequentResetTime
// (InstanceSaveMgr.cpp): for an extended raid lockout the client is told the
// reset AFTER the current one, not the current reset time. MapDifficulty.resetTime
// is the DBC RaidDuration; RATE_INSTANCE_RESET_TIME (1.0) and
// CONFIG_INSTANCE_RESET_TIME_HOUR (4) keep their defaults.
func subsequentInstanceResetTime(srv *Server, mapID, difficulty uint32, resetTime int64) int64 {
	const day = int64(86400)
	const minute = int64(60)
	diff, found, err := srv.Data.MapDifficulty(mapID, difficulty)
	if err != nil || !found || diff.RaidDuration == 0 {
		return 0
	}
	period := int64(float64(diff.RaidDuration)*1.0) / day * day
	if period < day {
		period = day
	}
	base := ((resetTime + minute) / day * day) + period
	return localHourTimestamp(base, 4)
}

func (s *session) handleRequestRaidInfo(ctx context.Context) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		packet := protocol.NewBuffer(4)
		packet.WriteU32(0)
		return s.write(uint16(protocol.OpcodeSMSG_RAID_INSTANCE_INFO), packet.Bytes(), true) == nil
	}

	type raidLock struct {
		mapID      uint32
		difficulty uint32
		instanceID uint64
		notExpired uint8
		extended   uint8
		resetTime  uint32
	}
	var locks []raidLock

	now := time.Now().Unix()
	rows, err := cdb.QueryContext(ctx, `SELECT i.map, i.difficulty, i.id, COALESCE(ci.extendState, 0), i.resettime
		FROM character_instance ci
		JOIN instance i ON i.id = ci.instance
		WHERE ci.guid = ? AND ci.permanent = 1
		ORDER BY i.difficulty, i.map`, s.playerGUID)
	if err == nil {
		for rows.Next() {
			var mapID, diff, instID, extendState, resetTime int64
			if err := rows.Scan(&mapID, &diff, &instID, &extendState, &resetTime); err == nil {
				// Player::SendRaidInfo (Player.cpp:19227-19235): an extended
				// lockout reports the subsequent reset, not the current one.
				nextReset := resetTime
				if extendState == 2 { // EXTEND_STATE_EXTENDED
					nextReset = subsequentInstanceResetTime(s.server, uint32(mapID), uint32(diff), resetTime)
				}
				// The remaining time is written unclamped — C++ emits
				// uint32(nextReset - now), which wraps when the reset passed.
				rem := uint32(nextReset - now)
				// The "not expired" byte is state-based: 1 unless the bind is
				// EXTEND_STATE_EXPIRED (Player.cpp:19231), not time-based.
				notExpired := uint8(0)
				if extendState != 0 {
					notExpired = 1
				}
				extended := uint8(0)
				if extendState == 2 {
					extended = 1
				}
				locks = append(locks, raidLock{
					mapID:      uint32(mapID),
					difficulty: uint32(diff),
					instanceID: uint64(instID),
					notExpired: notExpired,
					extended:   extended,
					resetTime:  rem,
				})
			}
		}
		rows.Close()
	}

	packet := protocol.NewBuffer(4 + len(locks)*22)
	packet.WriteU32(uint32(len(locks)))
	for _, l := range locks {
		packet.WriteU32(l.mapID)
		packet.WriteU32(l.difficulty)
		packet.WriteU64(l.instanceID)
		packet.WriteU8(l.notExpired)
		packet.WriteU8(l.extended)
		packet.WriteU32(l.resetTime)
	}
	return s.write(uint16(protocol.OpcodeSMSG_RAID_INSTANCE_INFO), packet.Bytes(), true) == nil
}

func decompressAccountData(compressed []byte, expected uint32) ([]byte, error) {
	if expected == 0 {
		return nil, nil
	}
	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, int64(expected)+1))
	if err != nil {
		return nil, err
	}
	if uint32(len(data)) != expected {
		return nil, fmt.Errorf("decompressed size %d does not match %d", len(data), expected)
	}
	return data, nil
}

func compressAccountData(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return compressed.Bytes(), nil
}

// handleWardenData processes CMSG_WARDEN_DATA (0x2E7).
// Reference: WorldSession::HandleWardenDataOpcode (Warden.cpp:283),
// dispatch at Warden::HandleData (Warden.cpp:224).
func (s *session) handleWardenData(ctx context.Context, payload []byte) bool {
	if s.warden == nil {
		return true
	}
	return s.warden.handleWardenData(ctx, payload)
}
