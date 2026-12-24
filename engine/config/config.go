package config

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	WorldSettings
	AuctionBot                              AuctionBotSettings
	Backend                                 string
	DataDir                                 string
	GameDataDir                             string
	IPLocationFile                          string
	SchemaDir                               string
	UpdatesEnableDatabases                  uint32
	UpdatesAutoSetup                        bool
	UpdatesRedundancy                       bool
	UpdatesArchivedRedundancy               bool
	UpdatesAllowRehash                      bool
	UpdatesCleanDeadReferencesMaxCount      int
	AuthDatabaseFile                        string
	WrongPassMaxCount                       uint32
	WrongPassBanTime                        uint32
	WrongPassBanType                        bool
	WrongPassLogging                        bool
	BanExpiryCheckInterval                  int
	TotpMasterSecret                        string
	TotpOldMasterSecret                     string
	StrictVersionCheck                      bool
	CharactersDatabaseFile                  string
	WorldDatabaseFile                       string
	LoginDatabaseInfo                       string
	WorldDatabaseInfo                       string
	CharacterDatabaseInfo                   string
	ServerLoginInfo                         bool
	PreventRenameCharacterOnCustomization   bool
	RealmAddress                            string
	RealmServerPort                         int
	WorldServerPort                         int
	BindIP                                  string
	PidFile                                 string
	RealmID                                 uint32
	LogsDir                                 string
	ProtocolTracePath                       string
	Motd                                    string
	ClientCacheVersion                      uint32
	LuaEnabled                              bool
	LuaScriptPath                           string
	CharacterCreatingDisabled               uint32
	CharacterCreatingDisabledRaceMask       uint32
	CharacterCreatingDisabledClassMask      uint32
	CharactersPerAccount                    uint32
	CharactersPerRealm                      uint32
	DeathKnightsPerRealm                    uint32
	CharacterCreatingMinLevelForDeathKnight uint32
	MinPlayerName                           uint32
	StrictPlayerNames                       uint32
	MinCharterName                          uint32 // CONFIG_MIN_CHARTER_NAME ("MinCharterName", default 2)
	StrictCharterNames                      uint32 // CONFIG_STRICT_CHARTER_NAMES ("StrictCharterNames", default 0)
	MinPetName                              uint32 // CONFIG_MIN_PET_NAME ("MinPetName", default 2)
	StrictPetNames                          uint32 // CONFIG_STRICT_PET_NAMES ("StrictPetNames", default 0)
	RealmZone                               uint32 // CONFIG_REALM_ZONE ("RealmZone", default 1)
	DBCLocale                               uint32 // "DBC.Locale" (World::DetectDBCLang, default 255)
	ShowKickInWorld                         bool   // CONFIG_SHOW_KICK_IN_WORLD ("ShowKickInWorld", default false)
	ShowMuteInWorld                         bool   // CONFIG_SHOW_MUTE_IN_WORLD ("ShowMuteInWorld", default false)
	ShowBanInWorld                          bool   // CONFIG_SHOW_BAN_IN_WORLD ("ShowBanInWorld", default false)
	SkipCinematics                          uint32
	Expansion                               uint32
	MaxPlayerLevel                          uint32
	MaxPrimaryTradeSkill                    uint32
	StartPlayerMoney                        uint32
	StartPlayerLevel                        uint32
	StartDeathKnightPlayerLevel             uint32
	GMStartLevel                            uint32
	GameType                                uint32
	AllowTwoSideInteractionGroup            bool
	AllowTwoSideInteractionGuild            bool
	AllowTwoSideInteractionCalendar         bool
	AllowTwoSideInteractionChannel          bool
	AllowTwoSideInteractionAuction          bool
	StartHonorPoints                        uint32
	StartArenaPoints                        uint32
	ArenaStartRating                        int32
	ArenaStartPersonalRating                int32
	ArenaStartMatchmakerRating              int32
	AccountPassChangeSecurity               int32 // CONFIG_ACC_PASSCHANGESEC (World.cpp:1442, "Account.PasswordChangeSecurity", default 0 = PW_NONE; 1 = PW_EMAIL, 2 = PW_RBAC, AccountMgr.h:36-38)
	EventAnnounce                           bool
	AllFlightPaths                          bool
	InstantTaxi                             bool // CONFIG_INSTANT_TAXI (World.cpp:973, "InstantFlightPaths", default false): taxi flights teleport straight to the last node instead of flying.
	AlwaysMaxSkillForLevel                  bool
	AlwaysMaxWeaponSkill                    bool
	PlayerSaveStatsMinLevel                 uint32
	PlayerSaveStatsSaveOnlyOnLogout         bool
	FocusRate                               float64
	RateHonor                               float64
	RateCorpseDecayLooted                   float64 // RATE_CORPSE_DECAY_LOOTED (World.cpp:604, "Rate.Corpse.Decay.Looted", default 0.5)
	WorldBossLevelDiff                      int32   // CONFIG_WORLD_BOSS_LEVEL_DIFF (World.cpp:1121, "WorldBossLevelDiff", default 3)
	CreaturePickPocketRefillDelay           int32   // CONFIG_CREATURE_PICKPOCKET_REFILL (World.cpp:1229, "Creature.PickPocketRefillDelay", default 600)
	RateRepairCost                          float64
	RateDropItemPoor                        float64 // CONFIG_RATE_DROP_ITEM_POOR (World.cpp:537, "Rate.Drop.Item.Poor", default 1)
	RateDropItemNormal                      float64 // CONFIG_RATE_DROP_ITEM_NORMAL (World.cpp:538, "Rate.Drop.Item.Normal", default 1)
	RateDropItemUncommon                    float64 // CONFIG_RATE_DROP_ITEM_UNCOMMON (World.cpp:539, "Rate.Drop.Item.Uncommon", default 1)
	RateDropItemRare                        float64 // CONFIG_RATE_DROP_ITEM_RARE (World.cpp:540, "Rate.Drop.Item.Rare", default 1)
	RateDropItemEpic                        float64 // CONFIG_RATE_DROP_ITEM_EPIC (World.cpp:541, "Rate.Drop.Item.Epic", default 1)
	RateDropItemLegendary                   float64 // CONFIG_RATE_DROP_ITEM_LEGENDARY (World.cpp:542, "Rate.Drop.Item.Legendary", default 1)
	RateDropItemArtifact                    float64 // CONFIG_RATE_DROP_ITEM_ARTIFACT (World.cpp:543, "Rate.Drop.Item.Artifact", default 1)
	RateDropItemReferenced                  float64 // CONFIG_RATE_DROP_ITEM_REFERENCED (World.cpp:544, "Rate.Drop.Item.Referenced", default 1)
	RateDropItemReferencedAmount            float64 // CONFIG_RATE_DROP_ITEM_REFERENCED_AMOUNT (World.cpp:545, "Rate.Drop.Item.ReferencedAmount", default 1)
	RateDropMoney                           float64 // CONFIG_RATE_DROP_MONEY (World.cpp:546, "Rate.Drop.Money", default 1)
	RateHealth                              float64 // RATE_HEALTH ("Rate.Health", default 1)
	RateMana                                float64 // RATE_POWER_MANA ("Rate.Mana", default 1)
	RateRageIncome                          float64 // RATE_POWER_RAGE_INCOME ("Rate.Rage.Income", default 1)
	RateRageLoss                            float64 // RATE_POWER_RAGE_LOSS ("Rate.Rage.Loss", default 1)
	RateRunicPowerIncome                    float64 // RATE_POWER_RUNICPOWER_INCOME ("Rate.RunicPower.Income", default 1)
	RateRunicPowerLoss                      float64 // RATE_POWER_RUNICPOWER_LOSS ("Rate.RunicPower.Loss", default 1)
	RateEnergy                              float64 // RATE_POWER_ENERGY ("Rate.Energy", default 1)
	RateArenaPoints                         float64 // RATE_ARENA_POINTS ("Rate.ArenaPoints", default 1)
	DurabilityLossChanceDamage              float64 // RATE_DURABILITY_LOSS_DAMAGE ("DurabilityLossChance.Damage", default 0.5)
	RateSkillDiscovery                      float64 // RATE_SKILL_DISCOVERY ("Rate.Skill.Discovery", default 1)
	SkillChanceOrange                       uint32  // CONFIG_SKILL_CHANCE_ORANGE ("SkillChance.Orange", default 100)
	SkillChanceYellow                       uint32  // CONFIG_SKILL_CHANCE_YELLOW ("SkillChance.Yellow", default 75)
	SkillChanceGreen                        uint32  // CONFIG_SKILL_CHANCE_GREEN ("SkillChance.Green", default 25)
	SkillChanceGrey                         uint32  // CONFIG_SKILL_CHANCE_GREY ("SkillChance.Grey", default 0)
	SkillChanceMiningSteps                  uint32  // CONFIG_SKILL_CHANCE_MINING_STEPS ("SkillChance.MiningSteps", default 75)
	SkillChanceSkinningSteps                uint32  // CONFIG_SKILL_CHANCE_SKINNING_STEPS ("SkillChance.SkinningSteps", default 75)
	SkillChanceProspecting                  bool    // CONFIG_SKILL_PROSPECTING ("SkillChance.Prospecting", default false)
	SkillChanceMilling                      bool    // CONFIG_SKILL_MILLING ("SkillChance.Milling", default false)
	SkillGainCrafting                       uint32  // CONFIG_SKILL_GAIN_CRAFTING ("SkillGain.Crafting", default 1)
	SkillGainDefense                        uint32  // CONFIG_SKILL_GAIN_DEFENSE ("SkillGain.Defense", default 1)
	SkillGainGathering                      uint32  // CONFIG_SKILL_GAIN_GATHERING ("SkillGain.Gathering", default 1)
	SkillGainWeapon                         uint32  // CONFIG_SKILL_GAIN_WEAPON ("SkillGain.Weapon", default 1)
	RateMoveSpeed                           float64 // RATE_MOVESPEED (World.cpp:597, "Rate.MoveSpeed", default 1; scales playerBaseMoveSpeed, World.cpp:603)
	RateMoveSpeedSet                        bool    // Rate.MoveSpeed was set explicitly (an explicit 0 is kept, World.cpp:598)
	GMFreezeAuraDuration                    uint32
	EnableMmaps                             bool
	DisableVmapLOS                          bool // vmap.enableLOS inverted (World.cpp:1391, default enabled; zero value keeps vmaps on)
	DisableVmapHeight                       bool // vmap.enableHeight inverted (World.cpp:1392, default enabled)
	MaxGroupXPDistance                      float64
	XPRateKill                              float64
	XPRateQuest                             float64
	XPRateExplore                           float64
	XPRateBattlegroundKill                  float64
	MinDiscoveredScaledXpRatio              int
	MinQuestScaledXpRatio                   int
	MinCreatureScaledXpRatio                int
	AuctionTimeRate                         float64
	AuctionDepositRate                      float64
	AuctionCutRate                          float64
	AuctionGetAllDelay                      int
	AuctionSearchDelay                      int
	Compression                             int // CONFIG_COMPRESSION (World.cpp:659-663, "Compression", default 1, out-of-range resets to 1)
	RestInGameRate                          float64
	RestOfflineInTavernOrCityRate           float64
	RestOfflineInWildernessRate             float64
	DisableFatigue                          int
	VisibilityDistanceContinents            float64
	VisibilityGroupMode                     int
	VisibilityDistanceInstances             float64
	VisibilityDistanceBGArenas              float64
	VisibilityNotifyPeriodContinents        int
	VisibilityNotifyPeriodInstances         int
	VisibilityNotifyPeriodBGArenas          int
	MonsterSight                            float64
	InstanceIgnoreLevel                     bool
	InstanceIgnoreRaid                      bool
	InstanceUnloadDelay                     int // CONFIG_INSTANCE_UNLOAD_DELAY (World.cpp:980, "Instance.UnloadDelay", default 30min in ms)
	AccountInstancesPerHour                 int
	WeatherEnabled                          bool
	WeatherChangeInterval                   uint32
	SoloLFGEnable                           bool
	SoloLFGAnnounce                         bool
	OffhandCheckAtSpellUnlearn              bool
	DungeonFinderOptionsMask                int
	AutoBalance                             AutoBalanceConfig
	QuestIgnoreRaid                         bool
	QuestIgnoreAutoAccept                   bool
	CastUnstuck                             bool
	QuestIgnoreAutoComplete                 bool
	QuestLowLevelHideDiff                   int
	QuestHighLevelHideDiff                  int
	RateQuestMoney                          float64
	RateQuestMoneyMaxLevel                  float64
	GMLoginState                            int
	GMVisibleState                          int
	GMChat                                  int
	GMWhisperingTo                          int
	GMInWhoListLevel                        int
	GMLevelInGmList                         int
	MaxResultsLookupCommands                uint32
	StartingGuildEnable                     bool
	StartingGuildID                         uint32
	StartingGuildName                       string
	ChatFloodMessageCount                   uint32
	ChatFloodMessageDelay                   uint32
	ChatFloodMuteTime                       uint32
	ChatFakeMessagePreventing               bool
	ChatStrictLinkCheckingSeverity          int
	ChatStrictLinkCheckingKick              bool
	AddonChannel                            bool
	ChatChannelLevelReq                     uint32
	ChatWhisperLevelReq                     uint32
	ChatEmoteLevelReq                       uint32
	ChatSayLevelReq                         uint32
	ChatYellLevelReq                        uint32
	ChatListenRangeSay                      float64
	ChatListenRangeYell                     float64
	ChatListenRangeTextEmote                float64
	ChatPartyRaidWarnings                   bool
	ChannelRestrictedLFG                    bool
	TradeLevelReq                           uint32
	PartyLevelReq                           uint32
	GMAllowInvite                           bool
	AllowTwoSideTrade                       bool
	MaxOverSpeedPings                       uint32
	MinPetitionSigns                        uint32
	DeathCorpseReclaimDelayPvE              bool
	DeathCorpseReclaimDelayPvP              bool
	DeathSicknessLevel                      uint32
	DeathBonesWorld                         bool
	DeathBonesBattleground                  bool
	RespawnMinCheckIntervalMS               int // Respawn.MinCheckIntervalMS (World.cpp:1318, default 5000)
	RespawnDynamicMode                      int // Respawn.DynamicMode (World.cpp:1319)
	RespawnDynamicEscortNPC                 bool
	RespawnDynamicRateCreature              float64
	RespawnDynamicMinimumCreature           int
	RespawnDynamicRateGameObject            float64
	RespawnDynamicMinimumGameObject         int
	DurabilityLossInPvP                     bool
	DurabilityLossOnDeath                   float64
	ResetDuelCooldowns                      bool
	ResetDuelHealthMana                     bool
	BattlegroundTrackDeserters              bool
	BattlegroundStoreStatisticsEnable       bool
	BattlegroundCastDeserter                bool
	BattlegroundGiveXPForKills              bool
	BattlegroundReportAFK                   int
	BattlegroundPrematureFinishTimer        int
	BattlegroundInvitationType              uint32
	BattlegroundPremadeGroupWait            uint32
	BGRewardWinnerHonorFirst                uint32
	BGRewardWinnerArenaFirst                uint32
	BGRewardWinnerHonorLast                 uint32
	BGRewardWinnerArenaLast                 uint32
	BGRewardLoserHonorFirst                 uint32
	BGRewardLoserHonorLast                  uint32
	DeletedCharacterTicketTrace             bool
	CharDeleteMethod                        uint32
	CharDeleteMinLevel                      uint32
	CharDeleteDeathKnightMinLevel           uint32
	PlayerStartAllSpells                    bool
	PlayerStartAllReputation                bool
	PlayerStartMapsExplored                 bool
	PlayerStartString                       string
	XPBoostDaymask                          uint32
	XPBoostRate                             float64
	RecruitAFriendMaxLevel                  uint32
	RecruitAFriendMaxDifference             uint32
	MaxRecruitAFriendBonusDistance          float64
	ReputationRecruitAFriendBonusRate       float64
	ReputationLowLevelKillRate              float64
	ReputationLowLevelQuestRate             float64
	ReputationGainRate                      float64
	HonorPointsAfterDuel                    uint32
	MaxArenaPoints                          uint32
	MaxHonorPoints                          uint32
	NoResetTalentsCost                      bool
	NoGrayAggroAbove                        uint32
	NoGrayAggroBelow                        uint32
	RateTalent                              float64
	RateCreatureAggro                       float64
	RateCreatureNormalHP                    float64
	RateCreatureEliteHP                     float64
	RateCreatureRareEliteHP                 float64
	RateCreatureWorldBossHP                 float64
	RateCreatureRareHP                      float64
	RateCreatureNormalDamage                float64
	RateCreatureEliteDamage                 float64
	RateCreatureRareEliteDamage             float64
	RateCreatureWorldBossDamage             float64
	RateCreatureRareDamage                  float64
	RateCreatureNormalSpellDamage           float64
	RateCreatureEliteSpellDamage            float64
	RateCreatureRareEliteSpellDamage        float64
	RateCreatureWorldBossSpellDamage        float64
	RateCreatureRareSpellDamage             float64
	AllowMultipleGuildMaster                bool
	ArenaSeasonID                           uint32
	ArenaSeasonInProgress                   bool
	ArenaQueueAnnouncerEnable               bool
	BattlegroundQueueAnnouncerEnable        bool
	BattlegroundQueueAnnouncerPlayerOnly    bool
	ArenaLoseRatingModifier                 float64
	ArenaWinRatingModifier1                 float64
	ArenaWinRatingModifier2                 float64
	WintergraspBattleTime                   int32
	WintergraspNoBattleTime                 int32
	PacketSpoofPolicy                       uint32 // CONFIG_PACKET_SPOOF_POLICY ("PacketSpoof.Policy", default 1: kick)
	PacketSpoofBanMode                      uint32 // CONFIG_PACKET_SPOOF_BANMODE ("PacketSpoof.BanMode", default 0: account)
	PacketSpoofBanDuration                  uint32 // CONFIG_PACKET_SPOOF_BANDURATION ("PacketSpoof.BanDuration", seconds, default 86400)
	WintergraspEnable                       bool   // CONFIG_WINTERGRASP_ENABLE ("Wintergrasp.Enable", default false)
	WintergraspPlayerMax                    uint32 // CONFIG_WINTERGRASP_PLR_MAX ("Wintergrasp.PlayerMax", default 100)
	WintergraspPlayerMin                    uint32 // CONFIG_WINTERGRASP_PLR_MIN ("Wintergrasp.PlayerMin", default 0)
	WintergraspPlayerMinLevel               uint32 // CONFIG_WINTERGRASP_PLR_MIN_LVL ("Wintergrasp.PlayerMinLvl", default 77)
	WintergraspCrashRestartTime             uint32 // CONFIG_WINTERGRASP_RESTART_AFTER_CRASH ("Wintergrasp.CrashRestartTimer", minutes, default 10)
	ArenaMatchmakerRatingModifier           float64
	PlayerLimit                             uint32
	DisconnectToleranceInterval             uint32
	AllowTrackBothResources                 bool
	MailLevelReq                            uint32
	AuctionLevelReq                         uint32
	TicketLevelReq                          uint32
	GuildCharterCost                        uint32
	GuildResetHour                          uint32
	DailyQuestResetTimeHour                 uint32 // CONFIG_DAILY_QUEST_RESET_TIME_HOUR (World.cpp:982, default 3)
	ChanceOfGMSurvey                        float64
	MailDeliveryDelay                       uint32
	CleanOldMailTime                        uint32
	PreserveCustomChannels                  bool
	PreserveCustomChannelDuration           uint32
	PreserveCustomChannelInterval           uint32
	WardenEnabled                           bool
	WardenNumInjectionChecks                uint32
	WardenNumLuaSandboxChecks               uint32
	WardenNumClientModChecks                uint32
	WardenClientResponseDelay               uint32
	WardenClientCheckHoldOff                uint32
	WardenClientCheckFailAction             uint32
	WardenBanDuration                       uint32
	NPCBots                                 NPCBotConfig
	// SocketTimeOutTime mirrors worldserver.conf SocketTimeOutTime (ms): idle
	// timeout for connections on the character selection screen.
	SocketTimeOutTime int
	// SocketTimeOutTimeActive mirrors worldserver.conf SocketTimeOutTimeActive
	// (ms): idle timeout for connections logged into the world.
	SocketTimeOutTimeActive int
	UnrecognizedKeys        []string
	BadValues               []string
	seenKeys                map[string]struct{}

	CreatureFamilyAssistanceRadius     float64 // CONFIG_CREATURE_FAMILY_ASSISTANCE_RADIUS (World.cpp:1117, default 10.0)
	CreatureFamilyAssistanceDelay      uint32  // CONFIG_CREATURE_FAMILY_ASSISTANCE_DELAY (World.cpp:1118, default 1500ms)
	CreatureFamilyFleeAssistanceRadius float64 // CONFIG_CREATURE_FAMILY_FLEE_ASSISTANCE_RADIUS (World.cpp:1116, default 30.0)
}

// AutoBalanceConfig wires the AutoBalance module keys from AutoBalance.cpp's
// SetInitialWorldSettings (key names kept verbatim from worldserver.conf.dist,
// which still carries the original C++ key spellings).
type AutoBalanceConfig struct {
	Enable                       bool
	AnnounceEnable               bool
	InflectionPoint              float64
	InflectionPointHeroic        float64
	InflectionPointRaid10M       float64
	InflectionPointRaid10MHeroic float64
	InflectionPointRaid25M       float64
	InflectionPointRaid25MHeroic float64
	InflectionPointRaid          float64
	InflectionPointRaidHeroic    float64
	BossInflectionMult           float64
	LevelScaling                 int
	LevelHigherOffset            int
	LevelLowerOffset             int
	LevelUseDb                   bool
	LevelEndGameBoost            bool
	DungeonScaleDownXP           bool
	DungeonsOnly                 bool
	DebugLevel                   int
	PlayerChangeNotify           bool
	MinHPModifier                float64
	MinManaModifier              float64
	MinDamageModifier            float64
	GlobalRate                   float64
	HealthMultiplier             float64
	ManaMultiplier               float64
	ArmorMultiplier              float64
	DamageMultiplier             float64
	PlayerCountDifficultyOffset  int
	ForcedID40                   string
	ForcedID25                   string
	ForcedID10                   string
	ForcedID5                    string
	ForcedID2                    string
	DisabledID                   string
	// ForcedCreaturePlayers is the parsed form of the ForcedID*/DisabledID
	// lists (AutoBalance.cpp LoadForcedCreatureIdsFromString): entry ->
	// forced player count, 0 = disabled. Rebuilt by finalizeAutoBalance.
	ForcedCreaturePlayers map[int]int
}

type NPCBotConfig struct {
	Enable                   bool
	MaxBots                  uint32
	MaxBotsPerClass          uint32
	BaseFollowDistance       uint32
	XPReduction              uint32
	HealTargetIconsMask      uint32
	TankTargetIconMask       uint32
	DPSTargetIconMask        uint32
	DamagePhysicalMultiplier float64
	DamageSpellMultiplier    float64
	HealingMultiplier        float64
	EnableDungeon            bool
	EnableRaid               bool
	EnableBG                 bool
	EnableArena              bool
	EnableDungeonFinder      bool
	LimitDungeon             bool
	LimitRaid                bool
	InfoPacketsLimit         int32
	Cost                     uint64
	UpdateDelayBase          uint32
	OwnershipExpireTime      uint32
	PvP                      bool
	MovementInterruptFood    bool
	EquipmentDisplayEnable   bool
	ShowCloak                bool
	ShowHelm                 bool
	BlademasterEnable        bool
	ObsidianDestroyerEnable  bool
	ArchmageEnable           bool
	DreadlordEnable          bool
	SpellBreakerEnable       bool
	DarkRangerEnable         bool
	StatsLimitsEnable        bool
	StatLimitDodge           float64
	StatLimitParry           float64
	StatLimitBlock           float64
	StatLimitCrit            float64
}

func defaultConfig() (c Config) {
	defer func() {
		c.DeathBonesWorld = true
		c.DeathBonesBattleground = true
		c.WeatherEnabled = true
		c.WeatherChangeInterval = 600000
		c.AddonChannel = true
		c.PlayerSaveStatsSaveOnlyOnLogout = true
		c.MaxPrimaryTradeSkill = 2
		c.NPCBots.DamagePhysicalMultiplier = 1
		c.NPCBots.DamageSpellMultiplier = 1
	}()
	return Config{Backend: "sqlite", DataDir: ".", GameDataDir: "data", SchemaDir: "sql", UpdatesEnableDatabases: 7, UpdatesAutoSetup: true, UpdatesRedundancy: true, UpdatesArchivedRedundancy: false, UpdatesAllowRehash: true, UpdatesCleanDeadReferencesMaxCount: 3, AuthDatabaseFile: "auth.db", WrongPassBanTime: 600, BanExpiryCheckInterval: 60, CharactersDatabaseFile: "characters.db", WorldDatabaseFile: "world.db", RealmServerPort: 3724, WorldServerPort: 8085, BindIP: "0.0.0.0", PidFile: "", RealmID: 1, LogsDir: "logs", Motd: "Welcome to a Trinity Core Server.", ClientCacheVersion: 0, LuaEnabled: true, LuaScriptPath: "lua_scripts", CharacterCreatingDisabled: 0, CharacterCreatingDisabledRaceMask: 0, CharacterCreatingDisabledClassMask: 0, CharactersPerAccount: 50, CharactersPerRealm: 10, DeathKnightsPerRealm: 1, CharacterCreatingMinLevelForDeathKnight: 55, MinPlayerName: 2, StrictPlayerNames: 0, SkipCinematics: 0, Expansion: 2, MaxPlayerLevel: 80, StartPlayerLevel: 1, StartPlayerMoney: 0, GameType: 0, CastUnstuck: true, AllFlightPaths: false, InstantTaxi: false, AlwaysMaxSkillForLevel: true, DisableFatigue: 4, VisibilityDistanceContinents: 100, VisibilityGroupMode: 1, VisibilityDistanceInstances: 170, VisibilityDistanceBGArenas: 533, VisibilityNotifyPeriodContinents: 1000, VisibilityNotifyPeriodInstances: 1000, VisibilityNotifyPeriodBGArenas: 1000, MonsterSight: 50, SoloLFGEnable: true, SoloLFGAnnounce: true, OffhandCheckAtSpellUnlearn: true, DungeonFinderOptionsMask: 1, GMStartLevel: 1, GMLoginState: 2, GMVisibleState: 2, GMChat: 2, GMWhisperingTo: 2, GMLevelInGmList: 3, ChatFloodMessageCount: 10, ChatFloodMessageDelay: 1, ChatFloodMuteTime: 10, ChatFakeMessagePreventing: false, ChatStrictLinkCheckingSeverity: 0, ChatStrictLinkCheckingKick: false, ChatChannelLevelReq: 1, ChatWhisperLevelReq: 1, ChatEmoteLevelReq: 1, ChatSayLevelReq: 1, ChatYellLevelReq: 1, ChatListenRangeSay: 25, ChatListenRangeYell: 300, ChatListenRangeTextEmote: 25, ChatPartyRaidWarnings: false, ChannelRestrictedLFG: true, TradeLevelReq: 1, PartyLevelReq: 1, AllowTwoSideTrade: false, AllowTwoSideInteractionCalendar: false, MaxOverSpeedPings: 2, MinPetitionSigns: 9, DeathCorpseReclaimDelayPvE: true, DeathCorpseReclaimDelayPvP: true, DeathSicknessLevel: 11, DeathBonesWorld: true, DeathBonesBattleground: true, DurabilityLossInPvP: false, DurabilityLossOnDeath: 10.0, ResetDuelCooldowns: false, ResetDuelHealthMana: false, BattlegroundCastDeserter: true, BattlegroundReportAFK: 3, BattlegroundPrematureFinishTimer: 300000, BattlegroundPremadeGroupWait: 1800000, BGRewardWinnerHonorFirst: 30, BGRewardWinnerHonorLast: 15, BGRewardWinnerArenaFirst: 25, BGRewardWinnerArenaLast: 0, BGRewardLoserHonorFirst: 5, BGRewardLoserHonorLast: 5, PlayerStartAllSpells: false, PlayerStartAllReputation: false, PlayerStartMapsExplored: false, XPBoostDaymask: 0, XPBoostRate: 2.0, RecruitAFriendMaxLevel: 60, RecruitAFriendMaxDifference: 4, MaxRecruitAFriendBonusDistance: 100.0, ReputationRecruitAFriendBonusRate: 0.1, ReputationLowLevelKillRate: 1.0, ReputationLowLevelQuestRate: 1.0, ReputationGainRate: 1.0, HonorPointsAfterDuel: 0, MaxArenaPoints: 10000, MaxHonorPoints: 75000, NoResetTalentsCost: false, NoGrayAggroAbove: 0, NoGrayAggroBelow: 0, RateTalent: 1.0, RateCreatureAggro: 1.0, RateCreatureNormalHP: 1.0, RateCreatureEliteHP: 1.0, RateCreatureRareEliteHP: 1.0, RateCreatureWorldBossHP: 1.0, RateCreatureRareHP: 1.0, RateCreatureNormalDamage: 1.0, RateCreatureEliteDamage: 1.0, RateCreatureRareEliteDamage: 1.0, RateCreatureWorldBossDamage: 1.0, RateCreatureRareDamage: 1.0, RateCreatureNormalSpellDamage: 1.0, RateCreatureEliteSpellDamage: 1.0, RateCreatureRareEliteSpellDamage: 1.0, RateCreatureWorldBossSpellDamage: 1.0, RateCreatureRareSpellDamage: 1.0, CreatureFamilyAssistanceRadius: 10.0, CreatureFamilyAssistanceDelay: 1500, CreatureFamilyFleeAssistanceRadius: 30.0, ArenaSeasonID: 8, ArenaSeasonInProgress: true, PlayerLimit: 100, DisconnectToleranceInterval: 0, AllowTrackBothResources: false, MailLevelReq: 1, AuctionLevelReq: 1, TicketLevelReq: 1, GuildCharterCost: 1000, GuildResetHour: 6, DailyQuestResetTimeHour: 3, ChanceOfGMSurvey: 50.0, MailDeliveryDelay: 3600, CleanOldMailTime: 4, PreserveCustomChannels: false, PreserveCustomChannelDuration: 14, PreserveCustomChannelInterval: 5, WardenEnabled: false, WardenNumInjectionChecks: 9, WardenNumLuaSandboxChecks: 1, WardenNumClientModChecks: 1, WardenClientResponseDelay: 600, WardenClientCheckHoldOff: 30, WardenClientCheckFailAction: 0, WardenBanDuration: 86400, SocketTimeOutTime: 900000, SocketTimeOutTimeActive: 60000, NPCBots: NPCBotConfig{Enable: true, MaxBots: 1, MaxBotsPerClass: 1, BaseFollowDistance: 30, XPReduction: 0, HealTargetIconsMask: 0, TankTargetIconMask: 0, DPSTargetIconMask: 0, HealingMultiplier: 1, EnableDungeon: true, EnableRaid: false, EnableBG: false, EnableArena: false, EnableDungeonFinder: true, LimitDungeon: true, LimitRaid: true, InfoPacketsLimit: -1, Cost: 1000000, UpdateDelayBase: 0, OwnershipExpireTime: 0, PvP: true, EquipmentDisplayEnable: true, ShowCloak: true, ShowHelm: false, BlademasterEnable: true, ObsidianDestroyerEnable: true, ArchmageEnable: true, DreadlordEnable: true, SpellBreakerEnable: true, DarkRangerEnable: true, StatsLimitsEnable: false, StatLimitDodge: 95, StatLimitParry: 95, StatLimitBlock: 95, StatLimitCrit: 95}}
}

func Default() Config {
	c := defaultConfig()
	c.WorldSettings = defaultWorldSettings()
	c.AuctionBot = defaultAuctionBotSettings()
	c.GMInWhoListLevel = 3
	c.ArenaStartPersonalRating = 1000
	c.ArenaStartMatchmakerRating = 1500
	c.WintergraspBattleTime = 30
	c.WintergraspNoBattleTime = 150
	c.WintergraspPlayerMax = 100
	c.PacketSpoofPolicy = 1
	c.PacketSpoofBanDuration = 86400
	c.WintergraspPlayerMinLevel = 77
	c.WintergraspCrashRestartTime = 10
	c.ArenaLoseRatingModifier = 24.0
	c.ArenaWinRatingModifier1 = 48.0
	c.ArenaWinRatingModifier2 = 24.0
	c.ArenaMatchmakerRatingModifier = 24.0
	c.MaxResultsLookupCommands = 0
	c.StartingGuildID = 1
	c.StartingGuildName = "Adventurers"
	c.RestOfflineInTavernOrCityRate = 1
	c.RestOfflineInWildernessRate = 1
	c.RestInGameRate = 1
	c.FocusRate = 1
	c.RateHonor = 1
	c.RateCorpseDecayLooted = 0.5
	c.WorldBossLevelDiff = 3
	c.CreaturePickPocketRefillDelay = 600
	c.RateRepairCost = 1
	c.RateDropItemPoor = 1
	c.RateDropItemNormal = 1
	c.RateDropItemUncommon = 1
	c.RateDropItemRare = 1
	c.RateDropItemEpic = 1
	c.RateDropItemLegendary = 1
	c.RateDropItemArtifact = 1
	c.RateDropItemReferenced = 1
	c.RateDropItemReferencedAmount = 1
	c.RateDropMoney = 1
	c.RateSkillDiscovery = 1
	c.MinCharterName = 2
	c.MinPetName = 2
	c.RealmZone = 1
	c.DBCLocale = 255
	c.RateHealth = 1
	c.RateMana = 1
	c.RateRageIncome = 1
	c.RateRageLoss = 1
	c.RateRunicPowerIncome = 1
	c.RateRunicPowerLoss = 1
	c.RateEnergy = 1
	c.RateArenaPoints = 1
	c.DurabilityLossChanceDamage = 0.5
	c.SkillChanceOrange = 100
	c.SkillChanceYellow = 75
	c.SkillChanceGreen = 25
	c.SkillChanceMiningSteps = 75
	c.SkillChanceSkinningSteps = 75
	c.SkillGainCrafting = 1
	c.SkillGainDefense = 1
	c.SkillGainGathering = 1
	c.SkillGainWeapon = 1
	c.RateMoveSpeed = 1
	c.GMFreezeAuraDuration = 0
	c.EnableMmaps = true
	c.MaxGroupXPDistance = 74
	c.XPRateKill = 1
	c.XPRateQuest = 1
	c.RateQuestMoney, c.RateQuestMoneyMaxLevel = 1, 1
	c.QuestLowLevelHideDiff, c.QuestHighLevelHideDiff = 4, 7
	c.XPRateExplore = 1
	c.XPRateBattlegroundKill = 1
	c.MinDiscoveredScaledXpRatio = 0
	c.MinQuestScaledXpRatio = 0
	c.MinCreatureScaledXpRatio = 0
	c.AuctionTimeRate = 1
	c.AuctionDepositRate = 1
	c.AuctionCutRate = 1
	c.AuctionGetAllDelay = 900
	c.AuctionSearchDelay = 300
	c.Compression = 1
	c.AccountInstancesPerHour = 5
	c.InstanceUnloadDelay = 30 * 60 * 1000
	// AutoBalance.cpp SetInitialWorldSettings defaults (the Get*Default
	// fallbacks, not the worldserver.conf.dist shipped values).
	c.AutoBalance.Enable = true
	c.AutoBalance.AnnounceEnable = true
	c.AutoBalance.InflectionPoint = 0.5
	c.AutoBalance.InflectionPointHeroic = 0.5
	c.AutoBalance.InflectionPointRaid = 0.5
	c.AutoBalance.InflectionPointRaid10M = 0.5
	c.AutoBalance.InflectionPointRaid25M = 0.5
	c.AutoBalance.InflectionPointRaidHeroic = 0.5
	c.AutoBalance.InflectionPointRaid10MHeroic = 0.5
	c.AutoBalance.InflectionPointRaid25MHeroic = 0.5
	c.AutoBalance.BossInflectionMult = 1
	c.AutoBalance.LevelScaling = 1
	c.AutoBalance.LevelHigherOffset = 3
	c.AutoBalance.LevelLowerOffset = 0
	c.AutoBalance.LevelUseDb = true
	c.AutoBalance.LevelEndGameBoost = true
	c.AutoBalance.DungeonScaleDownXP = false
	c.AutoBalance.DungeonsOnly = true
	c.AutoBalance.DebugLevel = 2
	c.AutoBalance.PlayerChangeNotify = true
	c.AutoBalance.MinHPModifier = 0.1
	c.RespawnMinCheckIntervalMS = 5000
	// Respawn.Dynamic* defaults (World.cpp:1319-1357): mode 0 (off) and
	// escort off are the zero values; rates/minimums default to 10.
	c.RespawnDynamicRateCreature = 10
	c.RespawnDynamicMinimumCreature = 10
	c.RespawnDynamicRateGameObject = 10
	c.RespawnDynamicMinimumGameObject = 10
	c.AutoBalance.MinManaModifier = 0.1
	c.AutoBalance.MinDamageModifier = 0.1
	c.AutoBalance.GlobalRate = 1
	c.AutoBalance.HealthMultiplier = 1
	c.AutoBalance.ManaMultiplier = 1
	c.AutoBalance.ArmorMultiplier = 1
	c.AutoBalance.DamageMultiplier = 1
	c.AutoBalance.PlayerCountDifficultyOffset = 0
	return c
}

func Load(path string) (Config, error) {
	c := Default()
	c.seenKeys = map[string]struct{}{}
	if path == "" {
		c.clampVisibilityDistances()
		c.clampStartValues()
		c.finalizeAutoBalance()
		return c, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	line := 0
	for s.Scan() {
		line++
		key, value, ok := split(s.Text())
		if !ok {
			continue
		}
		if err := c.set(key, value); err != nil {
			// ConfigMgr::GetValueDefault (Config.cpp:129-135) reports a bad value and keeps the default.
			c.BadValues = append(c.BadValues, fmt.Sprintf("line %d: %v", line, err))
		}
	}
	if err := s.Err(); err != nil {
		return c, err
	}
	if c.AuctionSearchDelay < 100 || c.AuctionSearchDelay > 10000 {
		c.AuctionSearchDelay = 300
	}
	if c.Compression < 1 || c.Compression > 9 {
		c.Compression = 1
	}
	if c.MinDiscoveredScaledXpRatio > 100 {
		c.MinDiscoveredScaledXpRatio = 0
	}
	if c.MinQuestScaledXpRatio > 100 {
		c.MinQuestScaledXpRatio = 0
	}
	if c.MinCreatureScaledXpRatio > 100 {
		c.MinCreatureScaledXpRatio = 0
	}
	c.RateQuestMoney, c.RateQuestMoneyMaxLevel = max(c.RateQuestMoney, 0), max(c.RateQuestMoneyMaxLevel, 0)
	// World.cpp:1126-1131: the unsigned hide differences cap at MAX_LEVEL, so -1 turns hiding off.
	for _, diff := range []*int{&c.QuestLowLevelHideDiff, &c.QuestHighLevelHideDiff} {
		if *diff < 0 || *diff > 100 {
			*diff = 100
		}
	}
	// World.cpp:1319-1357: an out-of-range dynamic mode disables the
	// feature; a negative rate falls back to 10.
	if c.RespawnDynamicMode > 1 {
		c.RespawnDynamicMode = 0
	}
	if c.RespawnDynamicRateCreature < 0 {
		c.RespawnDynamicRateCreature = 10
	}
	if c.RespawnDynamicRateGameObject < 0 {
		c.RespawnDynamicRateGameObject = 10
	}
	c.clampWorld(c.RealmZone)
	c.clampVisibilityDistances()
	c.clampStartValues()
	c.finalizeAutoBalance()
	return c, nil
}

// clampVisibilityDistances mirrors World::LoadConfigSettings
// (World.cpp:1250-1286): each Visibility.Distance.* value clamps into
// [45*Rate.Creature.Aggro, MAX_VISIBILITY_DISTANCE] and the server
// runs — an out-of-range value is never a startup error.
func (c *Config) clampVisibilityDistances() {
	min := 45 * c.RateCreatureAggro
	clamp := func(v *float64) {
		if *v < min {
			*v = min
		}
		if *v > 533.3333 {
			*v = 533.3333
		}
	}
	clamp(&c.VisibilityDistanceContinents)
	clamp(&c.VisibilityDistanceInstances)
	clamp(&c.VisibilityDistanceBGArenas)
}

// finalizeAutoBalance mirrors the default cascade in
// AutoBalance_WorldScript::SetInitialWorldSettings: each InflectionPoint*
// key defaults to the previously resolved value when absent from the conf,
// and GetValidDebugLevel clamps an out-of-range debug level to 1.
func (c *Config) finalizeAutoBalance() {
	ab := &c.AutoBalance
	seen := func(key string) bool {
		if c.seenKeys == nil {
			return false
		}
		_, ok := c.seenKeys[key]
		return ok
	}
	if !seen("AutoBalance.InflectionPointRaid") {
		ab.InflectionPointRaid = ab.InflectionPoint
	}
	if !seen("AutoBalance.InflectionPointRaid25M") {
		ab.InflectionPointRaid25M = ab.InflectionPointRaid
	}
	if !seen("AutoBalance.InflectionPointRaid10M") {
		ab.InflectionPointRaid10M = ab.InflectionPointRaid
	}
	if !seen("AutoBalance.InflectionPointHeroic") {
		ab.InflectionPointHeroic = ab.InflectionPoint
	}
	if !seen("AutoBalance.InflectionPointRaidHeroic") {
		ab.InflectionPointRaidHeroic = ab.InflectionPointRaid
	}
	if !seen("AutoBalance.InflectionPointRaid25MHeroic") {
		ab.InflectionPointRaid25MHeroic = ab.InflectionPointRaid25M
	}
	if !seen("AutoBalance.InflectionPointRaid10MHeroic") {
		ab.InflectionPointRaid10MHeroic = ab.InflectionPointRaid10M
	}
	if ab.DebugLevel < 0 || ab.DebugLevel > 3 {
		ab.DebugLevel = 1
	}
	// LoadForcedCreatureIdsFromString order: the DisabledID list is parsed
	// last so a 0 entry wins over any earlier forced count for the same id.
	ab.ForcedCreaturePlayers = map[int]int{}
	autoBalanceParseForcedIDs(ab.ForcedCreaturePlayers, ab.ForcedID40, 40)
	autoBalanceParseForcedIDs(ab.ForcedCreaturePlayers, ab.ForcedID25, 25)
	autoBalanceParseForcedIDs(ab.ForcedCreaturePlayers, ab.ForcedID10, 10)
	autoBalanceParseForcedIDs(ab.ForcedCreaturePlayers, ab.ForcedID5, 5)
	autoBalanceParseForcedIDs(ab.ForcedCreaturePlayers, ab.ForcedID2, 2)
	autoBalanceParseForcedIDs(ab.ForcedCreaturePlayers, ab.DisabledID, 0)
}

// autoBalanceParseForcedIDs mirrors
// AutoBalance.cpp::LoadForcedCreatureIdsFromString: comma-delimited ids,
// C's atoi per token, entries with id >= 0 recorded. An empty list parses
// to zero tokens (std::getline on an empty stream iterates nothing), while
// an empty token inside a non-empty list is atoi("") == 0.
func autoBalanceParseForcedIDs(dst map[int]int, list string, forcedPlayerCount int) {
	if list == "" {
		return
	}
	for _, token := range strings.Split(list, ",") {
		if id := autoBalanceCATOI(token); id >= 0 {
			dst[id] = forcedPlayerCount
		}
	}
}

// autoBalanceCATOI is C's atoi: skip whitespace, optional sign, then
// leading digits; anything unparseable is 0.
func autoBalanceCATOI(s string) int {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '\f' || s[i] == '\v') {
		i++
	}
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	n := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		n = n*10 + int(s[i]-'0')
		i++
	}
	if neg {
		n = -n
	}
	return n
}

func (c *Config) ApplyEnv() {
	values := map[string]string{"MORENOCORE_BACKEND": "Database.Backend", "MORENOCORE_DATA_DIR": "DataDir", "MORENOCORE_SCHEMA_DIR": "SchemaDir", "MORENOCORE_AUTH_DB": "AuthDatabaseFile", "MORENOCORE_CHARACTERS_DB": "CharactersDatabaseFile", "MORENOCORE_WORLD_DB": "WorldDatabaseFile", "MORENOCORE_LOGIN_DATABASE": "LoginDatabaseInfo", "MORENOCORE_WORLD_DATABASE": "WorldDatabaseInfo", "MORENOCORE_CHARACTER_DATABASE": "CharacterDatabaseInfo", "MORENOCORE_REALM_PORT": "RealmServerPort", "MORENOCORE_WORLD_PORT": "WorldServerPort", "MORENOCORE_BIND_IP": "BindIP", "MORENOCORE_PID_FILE": "PidFile", "MORENOCORE_BAN_EXPIRY_CHECK_INTERVAL": "BanExpiryCheckInterval", "MORENOCORE_CLEAN_OLD_MAIL_TIME": "CleanOldMailTime", "MORENOCORE_PRESERVE_CUSTOM_CHANNELS": "PreserveCustomChannels", "MORENOCORE_PRESERVE_CUSTOM_CHANNEL_DURATION": "PreserveCustomChannelDuration", "MORENOCORE_PRESERVE_CUSTOM_CHANNEL_INTERVAL": "PreserveCustomChannelInterval", "MORENOCORE_REALM_ID": "RealmID", "MORENOCORE_LOGS_DIR": "LogsDir", "MORENOCORE_PROTOCOL_TRACE": "ProtocolTracePath", "MORENOCORE_LUA_ENABLED": "Eluna.Enabled", "MORENOCORE_LUA_PATH": "Eluna.ScriptPath", "MORENOCORE_CHARACTER_CREATING_DISABLED": "CharacterCreating.Disabled", "MORENOCORE_CHARACTER_CREATING_DISABLED_RACE_MASK": "CharacterCreating.Disabled.RaceMask", "MORENOCORE_CHARACTER_CREATING_DISABLED_CLASS_MASK": "CharacterCreating.Disabled.ClassMask", "MORENOCORE_CHARACTERS_PER_ACCOUNT": "CharactersPerAccount", "MORENOCORE_CHARACTERS_PER_REALM": "CharactersPerRealm", "MORENOCORE_DEATH_KNIGHTS_PER_REALM": "DeathKnightsPerRealm", "MORENOCORE_MIN_LEVEL_DEATH_KNIGHT": "CharacterCreating.MinLevelForDeathKnight", "MORENOCORE_MIN_PLAYER_NAME": "MinPlayerName", "MORENOCORE_STRICT_PLAYER_NAMES": "StrictPlayerNames", "MORENOCORE_SKIP_CINEMATICS": "SkipCinematics", "MORENOCORE_EXPANSION": "Expansion", "MORENOCORE_START_PLAYER_MONEY": "StartPlayerMoney", "MORENOCORE_START_PLAYER_LEVEL": "StartPlayerLevel", "MORENOCORE_START_DEATH_KNIGHT_PLAYER_LEVEL": "StartDeathKnightPlayerLevel", "MORENOCORE_START_HONOR_POINTS": "StartHonorPoints", "MORENOCORE_START_ARENA_POINTS": "StartArenaPoints", "MORENOCORE_ARENA_START_RATING": "Arena.ArenaStartRating", "MORENOCORE_ARENA_START_PERSONAL_RATING": "Arena.ArenaStartPersonalRating", "MORENOCORE_ARENA_START_MATCHMAKER_RATING": "Arena.ArenaStartMatchmakerRating", "MORENOCORE_ACCOUNT_PASSWORD_CHANGE_SECURITY": "Account.PasswordChangeSecurity", "MORENOCORE_ALWAYS_MAX_SKILL_FOR_LEVEL": "AlwaysMaxSkillForLevel", "MORENOCORE_ALWAYS_MAX_WEAPON_SKILL": "AlwaysMaxWeaponSkill", "MORENOCORE_DISABLE_FATIGUE": "DisableFatigue", "MORENOCORE_EVENT_ANNOUNCE": "Event.Announce", "MORENOCORE_VISIBILITY_DISTANCE_CONTINENTS": "Visibility.Distance.Continents", "MORENOCORE_VISIBILITY_GROUP_MODE": "Visibility.GroupMode", "MORENOCORE_SOLO_LFG_ENABLE": "SoloLFG.Enable", "MORENOCORE_OFFHAND_CHECK_AT_SPELL_UNLEARN": "OffhandCheckAtSpellUnlearn", "MORENOCORE_SOLO_LFG_ANNOUNCE": "SoloLFG.Announce", "MORENOCORE_DUNGEON_FINDER_OPTIONS_MASK": "DungeonFinder.OptionsMask", "MORENOCORE_GM_START_LEVEL": "GM.StartLevel", "MORENOCORE_GM_LOGIN_STATE": "GM.LoginState", "MORENOCORE_GM_VISIBLE_STATE": "GM.VisibleState", "MORENOCORE_GM_CHAT": "GM.Chat", "MORENOCORE_GM_WHISPERING_TO": "GM.WhisperingTo", "MORENOCORE_CHAT_FLOOD_MESSAGE_COUNT": "ChatFlood.MessageCount", "MORENOCORE_CHAT_FLOOD_MESSAGE_DELAY": "ChatFlood.MessageDelay", "MORENOCORE_CHAT_FLOOD_MUTE_TIME": "ChatFlood.MuteTime", "MORENOCORE_CHAT_FAKE_MESSAGE_PREVENTING": "ChatFakeMessagePreventing", "MORENOCORE_CHAT_STRICT_LINK_CHECKING_SEVERITY": "ChatStrictLinkChecking.Severity", "MORENOCORE_CHAT_STRICT_LINK_CHECKING_KICK": "ChatStrictLinkChecking.Kick", "MORENOCORE_CHAT_CHANNEL_LEVEL_REQ": "ChatLevelReq.Channel", "MORENOCORE_CHAT_WHISPER_LEVEL_REQ": "ChatLevelReq.Whisper", "MORENOCORE_CHAT_EMOTE_LEVEL_REQ": "ChatLevelReq.Emote", "MORENOCORE_CHAT_SAY_LEVEL_REQ": "ChatLevelReq.Say", "MORENOCORE_CHAT_YELL_LEVEL_REQ": "ChatLevelReq.Yell", "MORENOCORE_CHAT_LISTEN_RANGE_SAY": "ChatListenRange.Say", "MORENOCORE_CHAT_LISTEN_RANGE_YELL": "ChatListenRange.Yell", "MORENOCORE_CHAT_LISTEN_RANGE_TEXTEMOTE": "ChatListenRange.TextEmote", "MORENOCORE_CHAT_PARTY_RAID_WARNINGS": "PartyRaidWarnings", "MORENOCORE_CHANNEL_RESTRICTED_LFG": "Channel.RestrictedLfg", "MORENOCORE_TRADE_LEVEL_REQ": "LevelReq.Trade", "MORENOCORE_MAIL_LEVEL_REQ": "LevelReq.Mail", "MORENOCORE_AUCTION_LEVEL_REQ": "LevelReq.Auction", "MORENOCORE_PARTY_LEVEL_REQ": "PartyLevelReq", "MORENOCORE_GM_ALLOW_INVITE": "GM.AllowInvite", "MORENOCORE_ALLOW_TWO_SIDE_TRADE": "AllowTwoSide.Trade", "MORENOCORE_ALLOW_TWO_SIDE_INTERACTION_CALENDAR": "AllowTwoSide.Interaction.Calendar", "MORENOCORE_ALLOW_TWO_SIDE_INTERACTION_CHANNEL": "AllowTwoSide.Interaction.Channel", "MORENOCORE_MAX_OVERSPEED_PINGS": "MaxOverspeedPings", "MORENOCORE_DEATH_CORPSE_RECLAIM_DELAY_PVE": "Death.CorpseReclaimDelay.PvE", "MORENOCORE_DEATH_CORPSE_RECLAIM_DELAY_PVP": "Death.CorpseReclaimDelay.PvP", "MORENOCORE_DEATH_SICKNESS_LEVEL": "Death.SicknessLevel", "MORENOCORE_PLAYERSTART_ALL_SPELLS": "PlayerStart.AllSpells", "MORENOCORE_PLAYERSTART_ALL_REPUTATION": "PlayerStart.AllReputation", "MORENOCORE_PLAYERSTART_MAPS_EXPLORED": "PlayerStart.MapsExplored", "MORENOCORE_PLAYERSTART_STRING": "PlayerStart.String", "MORENOCORE_XP_BOOST_DAYMASK": "XP.Boost.Daymask", "MORENOCORE_XP_BOOST_RATE": "XP.Boost.Rate", "MORENOCORE_RECRUIT_A_FRIEND_MAX_LEVEL": "RecruitAFriend.MaxLevel", "MORENOCORE_RECRUIT_A_FRIEND_MAX_DIFFERENCE": "RecruitAFriend.MaxDifference", "MORENOCORE_MAX_RECRUIT_A_FRIEND_BONUS_DISTANCE": "MaxRecruitAFriendBonusDistance", "MORENOCORE_RATE_REPUTATION_RECRUIT_A_FRIEND_BONUS": "Rate.Reputation.RecruitAFriendBonus", "MORENOCORE_RATE_REPUTATION_LOWLEVEL_KILL": "Rate.Reputation.LowLevel.Kill", "MORENOCORE_RATE_REPUTATION_LOWLEVEL_QUEST": "Rate.Reputation.LowLevel.Quest", "MORENOCORE_RATE_REPUTATION_GAIN": "Rate.Reputation.Gain", "MORENOCORE_HONOR_POINTS_AFTER_DUEL": "HonorPointsAfterDuel", "MORENOCORE_MAX_ARENA_POINTS": "MaxArenaPoints", "MORENOCORE_MAX_HONOR_POINTS": "MaxHonorPoints", "MORENOCORE_NO_RESET_TALENT_COST": "NoResetTalentsCost", "MORENOCORE_NO_GRAY_AGGRO_ABOVE": "NoGrayAggro.Above", "MORENOCORE_NO_GRAY_AGGRO_BELOW": "NoGrayAggro.Below", "MORENOCORE_RATE_TALENT": "Rate.Talent", "MORENOCORE_RATE_CREATURE_AGGRO": "Rate.Creature.Aggro", "MORENOCORE_RATE_CREATURE_NORMAL_HP": "Rate.Creature.Normal.HP", "MORENOCORE_RATE_CREATURE_ELITE_ELITE_HP": "Rate.Creature.Elite.Elite.HP", "MORENOCORE_RATE_CREATURE_ELITE_RAREELITE_HP": "Rate.Creature.Elite.RAREELITE.HP", "MORENOCORE_RATE_CREATURE_ELITE_WORLDBOSS_HP": "Rate.Creature.Elite.WORLDBOSS.HP", "MORENOCORE_RATE_CREATURE_ELITE_RARE_HP": "Rate.Creature.Elite.RARE.HP", "MORENOCORE_RATE_CREATURE_NORMAL_DAMAGE": "Rate.Creature.Normal.Damage", "MORENOCORE_RATE_CREATURE_ELITE_ELITE_DAMAGE": "Rate.Creature.Elite.Elite.Damage", "MORENOCORE_RATE_CREATURE_ELITE_RAREELITE_DAMAGE": "Rate.Creature.Elite.RAREELITE.Damage", "MORENOCORE_RATE_CREATURE_ELITE_WORLDBOSS_DAMAGE": "Rate.Creature.Elite.WORLDBOSS.Damage", "MORENOCORE_RATE_CREATURE_ELITE_RARE_DAMAGE": "Rate.Creature.Elite.RARE.Damage", "MORENOCORE_RATE_CREATURE_NORMAL_SPELLDAMAGE": "Rate.Creature.Normal.SpellDamage", "MORENOCORE_RATE_CREATURE_ELITE_ELITE_SPELLDAMAGE": "Rate.Creature.Elite.Elite.SpellDamage", "MORENOCORE_RATE_CREATURE_ELITE_RAREELITE_SPELLDAMAGE": "Rate.Creature.Elite.RAREELITE.SpellDamage", "MORENOCORE_RATE_CREATURE_ELITE_WORLDBOSS_SPELLDAMAGE": "Rate.Creature.Elite.WORLDBOSS.SpellDamage", "MORENOCORE_RATE_CREATURE_ELITE_RARE_SPELLDAMAGE": "Rate.Creature.Elite.RARE.SpellDamage", "MORENOCORE_CREATURE_FAMILY_ASSISTANCE_RADIUS": "CreatureFamilyAssistanceRadius", "MORENOCORE_CREATURE_FAMILY_ASSISTANCE_DELAY": "CreatureFamilyAssistanceDelay", "MORENOCORE_GUILD_ALLOW_MULTIPLE_GUILDMASTER": "Guild.AllowMultipleGuildMaster", "MORENOCORE_GUILD_RESET_HOUR": "Guild.ResetHour", "MORENOCORE_ARENA_SEASON_ID": "Arena.ArenaSeason.ID", "MORENOCORE_ARENA_SEASON_IN_PROGRESS": "Arena.ArenaSeason.InProgress", "MORENOCORE_ARENA_LOSE_RATING_MODIFIER": "Arena.ArenaLoseRatingModifier", "MORENOCORE_ARENA_WIN_RATING_MODIFIER_1": "Arena.ArenaWinRatingModifier1", "MORENOCORE_ARENA_WIN_RATING_MODIFIER_2": "Arena.ArenaWinRatingModifier2", "MORENOCORE_ARENA_MATCHMAKER_RATING_MODIFIER": "Arena.ArenaMatchmakerRatingModifier", "MORENOCORE_WINTERGRASP_BATTLE_TIMER": "Wintergrasp.BattleTimer", "MORENOCORE_WINTERGRASP_NO_BATTLE_TIMER": "Wintergrasp.NoBattleTimer", "MORENOCORE_WARDEN_ENABLED": "Warden.Enabled", "MORENOCORE_WARDEN_NUM_INJECTION_CHECKS": "Warden.NumInjectionChecks", "MORENOCORE_WARDEN_NUM_LUA_SANDBOX_CHECKS": "Warden.NumLuaSandboxChecks", "MORENOCORE_WARDEN_NUM_CLIENT_MOD_CHECKS": "Warden.NumClientModChecks", "MORENOCORE_WARDEN_CLIENT_RESPONSE_DELAY": "Warden.ClientResponseDelay", "MORENOCORE_WARDEN_CLIENT_CHECK_HOLD_OFF": "Warden.ClientCheckHoldOff", "MORENOCORE_WARDEN_CLIENT_CHECK_FAIL_ACTION": "Warden.ClientCheckFailAction", "MORENOCORE_WARDEN_BAN_DURATION": "Warden.BanDuration", "MORENOCORE_SOCKET_TIMEOUT_TIME": "SocketTimeOutTime", "MORENOCORE_SOCKET_TIMEOUT_TIME_ACTIVE": "SocketTimeOutTimeActive", "MORENOCORE_NPCBOT_ENABLE": "NpcBot.Enable", "MORENOCORE_NPCBOT_MAX_BOTS": "NpcBot.MaxBots", "MORENOCORE_NPCBOT_MAX_BOTS_PER_CLASS": "NpcBot.MaxBotsPerClass", "MORENOCORE_NPCBOT_BASE_FOLLOW_DISTANCE": "NpcBot.BaseFollowDistance", "MORENOCORE_NPCBOT_XP_REDUCTION": "NpcBot.XpReduction", "MORENOCORE_NPCBOT_HEAL_TARGET_ICONS_MASK": "NpcBot.HealTargetIconsMask", "MORENOCORE_NPCBOT_TANK_TARGET_ICON_MASK": "NpcBot.TankTargetIconMask", "MORENOCORE_NPCBOT_DPS_TARGET_ICON_MASK": "NpcBot.DPSTargetIconMask", "MORENOCORE_NPCBOT_DAMAGE_PHYSICAL": "NpcBot.Mult.Damage.Physical", "MORENOCORE_NPCBOT_DAMAGE_SPELL": "NpcBot.Mult.Damage.Spell", "MORENOCORE_NPCBOT_HEALING": "NpcBot.Mult.Healing", "MORENOCORE_NPCBOT_ENABLE_DUNGEON": "NpcBot.Enable.Dungeon", "MORENOCORE_NPCBOT_ENABLE_RAID": "NpcBot.Enable.Raid", "MORENOCORE_NPCBOT_ENABLE_BG": "NpcBot.Enable.BG", "MORENOCORE_NPCBOT_ENABLE_ARENA": "NpcBot.Enable.Arena", "MORENOCORE_NPCBOT_ENABLE_DUNGEON_FINDER": "NpcBot.Enable.DungeonFinder", "MORENOCORE_NPCBOT_LIMIT_DUNGEON": "NpcBot.Limit.Dungeon", "MORENOCORE_NPCBOT_LIMIT_RAID": "NpcBot.Limit.Raid", "MORENOCORE_NPCBOT_INFO_PACKETS_LIMIT": "NpcBot.InfoPacketsLimit", "MORENOCORE_NPCBOT_COST": "NpcBot.Cost", "MORENOCORE_NPCBOT_UPDATE_DELAY_BASE": "NpcBot.UpdateDelay.Base", "MORENOCORE_NPCBOT_OWNERSHIP_EXPIRE_TIME": "NpcBot.OwnershipExpireTime", "MORENOCORE_NPCBOT_PVP": "NpcBot.PvP", "MORENOCORE_NPCBOT_INTERRUPT_FOOD": "NpcBot.Movements.InterruptFood", "MORENOCORE_NPCBOT_EQUIPMENT_DISPLAY": "NpcBot.EquipmentDisplay.Enable", "MORENOCORE_NPCBOT_SHOW_CLOAK": "NpcBot.EquipmentDisplay.ShowCloak", "MORENOCORE_NPCBOT_SHOW_HELM": "NpcBot.EquipmentDisplay.ShowHelm", "MORENOCORE_NPCBOT_BLADEMASTER": "NpcBot.NewClasses.Blademaster.Enable", "MORENOCORE_NPCBOT_OBSIDIAN_DESTROYER": "NpcBot.NewClasses.ObsidianDestroyer.Enable", "MORENOCORE_NPCBOT_ARCHMAGE": "NpcBot.NewClasses.Archmage.Enable", "MORENOCORE_NPCBOT_DREADLORD": "NpcBot.NewClasses.Dreadlord.Enable", "MORENOCORE_NPCBOT_SPELL_BREAKER": "NpcBot.NewClasses.SpellBreaker.Enable", "MORENOCORE_NPCBOT_DARK_RANGER": "NpcBot.NewClasses.DarkRanger.Enable", "MORENOCORE_NPCBOT_STATS_LIMITS": "NpcBot.Stats.Limits.Enable", "MORENOCORE_NPCBOT_STAT_DODGE": "NpcBot.Stats.Limits.Dodge", "MORENOCORE_NPCBOT_STAT_PARRY": "NpcBot.Stats.Limits.Parry", "MORENOCORE_NPCBOT_STAT_BLOCK": "NpcBot.Stats.Limits.Block", "MORENOCORE_NPCBOT_STAT_CRIT": "NpcBot.Stats.Limits.Crit"}
	values["MORENOCORE_QUEST_IGNORE_RAID"] = "Quests.IgnoreRaid"
	values["MORENOCORE_QUEST_IGNORE_AUTO_ACCEPT"] = "Quests.IgnoreAutoAccept"
	values["MORENOCORE_QUEST_IGNORE_AUTO_COMPLETE"] = "Quests.IgnoreAutoComplete"
	values["MORENOCORE_QUEST_LOW_LEVEL_HIDE_DIFF"] = "Quests.LowLevelHideDiff"
	values["MORENOCORE_QUEST_HIGH_LEVEL_HIDE_DIFF"] = "Quests.HighLevelHideDiff"
	values["MORENOCORE_RATE_QUEST_MONEY_REWARD"] = "Rate.Quest.Money.Reward"
	values["MORENOCORE_RATE_QUEST_MONEY_MAX_LEVEL_REWARD"] = "Rate.Quest.Money.Max.Level.Reward"
	values["MORENOCORE_TOTP_MASTER_SECRET"] = "TOTPMasterSecret"
	values["MORENOCORE_TOTP_OLD_MASTER_SECRET"] = "TOTPOldMasterSecret"
	values["MORENOCORE_GM_VISIBLE"] = "GM.Visible"
	values["MORENOCORE_GM_IN_WHO_LIST_LEVEL"] = "GM.InWhoList.Level"
	values["MORENOCORE_GM_IN_GMLIST_LEVEL"] = "GM.InGMList.Level"
	values["MORENOCORE_MAX_RESULTS_LOOKUP_COMMANDS"] = "Command.LookupMaxResults"
	values["MORENOCORE_STARTING_GUILD_ENABLE"] = "StartingGuild.Enable"
	values["MORENOCORE_STARTING_GUILD_ID"] = "StartingGuild.GuildID"
	values["MORENOCORE_STARTING_GUILD_NAME"] = "StartingGuild.Name"
	values["MORENOCORE_GAME_TYPE"] = "GameType"
	values["MORENOCORE_RATE_REST_OFFLINE_IN_TAVERN_OR_CITY"] = "Rate.Rest.Offline.InTavernOrCity"
	values["MORENOCORE_RATE_REST_OFFLINE_IN_WILDERNESS"] = "Rate.Rest.Offline.InWilderness"
	values["MORENOCORE_RATE_FOCUS"] = "Rate.Focus"
	values["MORENOCORE_RATE_HONOR"] = "Rate.Honor"
	values["MORENOCORE_RATE_CORPSE_DECAY_LOOTED"] = "Rate.Corpse.Decay.Looted"
	values["MORENOCORE_WORLD_BOSS_LEVEL_DIFF"] = "WorldBossLevelDiff"
	values["MORENOCORE_CREATURE_PICKPOCKET_REFILL_DELAY"] = "Creature.PickPocketRefillDelay"
	values["MORENOCORE_RATE_DROP_ITEM_POOR"] = "Rate.Drop.Item.Poor"
	values["MORENOCORE_RATE_DROP_ITEM_NORMAL"] = "Rate.Drop.Item.Normal"
	values["MORENOCORE_RATE_DROP_ITEM_UNCOMMON"] = "Rate.Drop.Item.Uncommon"
	values["MORENOCORE_RATE_DROP_ITEM_RARE"] = "Rate.Drop.Item.Rare"
	values["MORENOCORE_RATE_DROP_ITEM_EPIC"] = "Rate.Drop.Item.Epic"
	values["MORENOCORE_RATE_DROP_ITEM_LEGENDARY"] = "Rate.Drop.Item.Legendary"
	values["MORENOCORE_RATE_DROP_ITEM_ARTIFACT"] = "Rate.Drop.Item.Artifact"
	values["MORENOCORE_RATE_DROP_ITEM_REFERENCED"] = "Rate.Drop.Item.Referenced"
	values["MORENOCORE_RATE_DROP_ITEM_REFERENCED_AMOUNT"] = "Rate.Drop.Item.ReferencedAmount"
	values["MORENOCORE_RATE_DROP_MONEY"] = "Rate.Drop.Money"
	values["MORENOCORE_RATE_SKILL_DISCOVERY"] = "Rate.Skill.Discovery"
	values["MORENOCORE_RATE_HEALTH"] = "Rate.Health"
	values["MORENOCORE_RATE_MANA"] = "Rate.Mana"
	values["MORENOCORE_RATE_RAGE_INCOME"] = "Rate.Rage.Income"
	values["MORENOCORE_RATE_RAGE_LOSS"] = "Rate.Rage.Loss"
	values["MORENOCORE_RATE_RUNIC_POWER_INCOME"] = "Rate.RunicPower.Income"
	values["MORENOCORE_RATE_RUNIC_POWER_LOSS"] = "Rate.RunicPower.Loss"
	values["MORENOCORE_RATE_ENERGY"] = "Rate.Energy"
	values["MORENOCORE_RATE_ARENA_POINTS"] = "Rate.ArenaPoints"
	values["MORENOCORE_DURABILITY_LOSS_CHANCE_DAMAGE"] = "DurabilityLossChance.Damage"
	values["MORENOCORE_SKILL_CHANCE_ORANGE"] = "SkillChance.Orange"
	values["MORENOCORE_SKILL_CHANCE_YELLOW"] = "SkillChance.Yellow"
	values["MORENOCORE_SKILL_CHANCE_GREEN"] = "SkillChance.Green"
	values["MORENOCORE_SKILL_CHANCE_GREY"] = "SkillChance.Grey"
	values["MORENOCORE_SKILL_CHANCE_MINING_STEPS"] = "SkillChance.MiningSteps"
	values["MORENOCORE_SKILL_CHANCE_SKINNING_STEPS"] = "SkillChance.SkinningSteps"
	values["MORENOCORE_SKILL_CHANCE_PROSPECTING"] = "SkillChance.Prospecting"
	values["MORENOCORE_SKILL_CHANCE_MILLING"] = "SkillChance.Milling"
	values["MORENOCORE_SKILL_GAIN_CRAFTING"] = "SkillGain.Crafting"
	values["MORENOCORE_SKILL_GAIN_DEFENSE"] = "SkillGain.Defense"
	values["MORENOCORE_SKILL_GAIN_GATHERING"] = "SkillGain.Gathering"
	values["MORENOCORE_SKILL_GAIN_WEAPON"] = "SkillGain.Weapon"
	values["MORENOCORE_RATE_REPAIRCOST"] = "Rate.RepairCost"
	values["MORENOCORE_GM_FREEZE_AURA_DURATION"] = "GM.FreezeAuraDuration"
	values["MORENOCORE_ENABLE_MMAPS"] = "EnableMmaps"
	values["MORENOCORE_MAX_GROUP_XP_DISTANCE"] = "MaxGroupXPDistance"
	values["MORENOCORE_RATE_XP_KILL"] = "Rate.XP.Kill"
	values["MORENOCORE_RATE_XP_QUEST"] = "Rate.XP.Quest"
	values["MORENOCORE_RATE_XP_EXPLORE"] = "Rate.XP.Explore"
	values["MORENOCORE_RATE_XP_BATTLEGROUND_KILL"] = "Rate.XP.BattlegroundKill"
	values["MORENOCORE_MIN_DISCOVERED_SCALED_XP_RATIO"] = "MinDiscoveredScaledXPRatio"
	values["MORENOCORE_MIN_QUEST_SCALED_XP_RATIO"] = "MinQuestScaledXPRatio"
	values["MORENOCORE_MIN_CREATURE_SCALED_XP_RATIO"] = "MinCreatureScaledXPRatio"
	values["MORENOCORE_RATE_AUCTION_TIME"] = "Rate.Auction.Time"
	values["MORENOCORE_RATE_AUCTION_DEPOSIT"] = "Rate.Auction.Deposit"
	values["MORENOCORE_RATE_AUCTION_CUT"] = "Rate.Auction.Cut"
	values["MORENOCORE_AUCTION_GETALL_SCAN_DELAY"] = "Auction.GetAllScanDelay"
	values["MORENOCORE_AUCTION_SEARCH_DELAY"] = "Auction.SearchDelay"
	values["MORENOCORE_COMPRESSION"] = "Compression"
	values["MORENOCORE_ADDON_CHANNEL"] = "AddonChannel"
	values["MORENOCORE_SERVER_LOGIN_INFO"] = "Server.LoginInfo"
	values["MORENOCORE_MAX_PLAYER_LEVEL"] = "MaxPlayerLevel"
	values["MORENOCORE_MAX_PRIMARY_TRADE_SKILL"] = "MaxPrimaryTradeSkill"
	values["MORENOCORE_ALL_FLIGHT_PATHS"] = "AllFlightPaths"
	values["MORENOCORE_INSTANT_TAXI"] = "InstantTaxi"
	values["MORENOCORE_WRONGPASS_MAX_COUNT"] = "WrongPass.MaxCount"
	values["MORENOCORE_CLIENT_CACHE_VERSION"] = "ClientCacheVersion"
	values["MORENOCORE_WRONGPASS_BAN_TIME"] = "WrongPass.BanTime"
	values["MORENOCORE_WRONGPASS_BAN_TYPE"] = "WrongPass.BanType"
	values["MORENOCORE_WRONGPASS_LOGGING"] = "WrongPass.Logging"
	values["MORENOCORE_STRICT_VERSION_CHECK"] = "StrictVersionCheck"
	values["MORENOCORE_UPDATES_ENABLE_DATABASES"] = "Updates.EnableDatabases"
	values["MORENOCORE_UPDATES_AUTO_SETUP"] = "Updates.AutoSetup"
	values["MORENOCORE_UPDATES_REDUNDANCY"] = "Updates.Redundancy"
	values["MORENOCORE_UPDATES_ARCHIVED_REDUNDANCY"] = "Updates.ArchivedRedundancy"
	values["MORENOCORE_UPDATES_ALLOW_REHASH"] = "Updates.AllowRehash"
	values["MORENOCORE_UPDATES_CLEAN_DEAD_REF_MAX_COUNT"] = "Updates.CleanDeadRefMaxCount"
	for env, key := range values {
		if value, ok := os.LookupEnv(env); ok {
			_ = c.set(key, value)
		}
	}
	if value, ok := os.LookupEnv("MORENOCORE_DEATH_BONES_WORLD"); ok {
		_ = c.set("Death.Bones.World", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_DEATH_BONES_BATTLEGROUND"); ok {
		_ = c.set("Death.Bones.BattlegroundOrArena", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_TRACK_DESERTERS"); ok {
		_ = c.set("Battleground.TrackDeserters.Enable", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_STORE_STATISTICS_ENABLE"); ok {
		_ = c.set("Battleground.StoreStatistics.Enable", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_ARENA_QUEUE_ANNOUNCER_ENABLE"); ok {
		_ = c.set("Arena.QueueAnnouncer.Enable", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_QUEUE_ANNOUNCER_ENABLE"); ok {
		_ = c.set("Battleground.QueueAnnouncer.Enable", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_QUEUE_ANNOUNCER_PLAYERONLY"); ok {
		_ = c.set("Battleground.QueueAnnouncer.PlayerOnly", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_GIVE_XP_FOR_KILLS"); ok {
		_ = c.set("Battleground.GiveXPForKills", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_CAST_DESERTER"); ok {
		_ = c.set("Battleground.CastDeserter", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_REWARD_WINNER_HONOR_FIRST"); ok {
		_ = c.set("Battleground.RewardWinnerHonorFirst", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_REWARD_WINNER_HONOR_LAST"); ok {
		_ = c.set("Battleground.RewardWinnerHonorLast", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_REWARD_WINNER_ARENA_FIRST"); ok {
		_ = c.set("Battleground.RewardWinnerArenaFirst", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_REWARD_WINNER_ARENA_LAST"); ok {
		_ = c.set("Battleground.RewardWinnerArenaLast", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_REWARD_LOSER_HONOR_FIRST"); ok {
		_ = c.set("Battleground.RewardLoserHonorFirst", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_BATTLEGROUND_REWARD_LOSER_HONOR_LAST"); ok {
		_ = c.set("Battleground.RewardLoserHonorLast", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_DURABILITY_LOSS_IN_PVP"); ok {
		_ = c.set("DurabilityLoss.InPvP", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_DURABILITY_LOSS_ON_DEATH"); ok {
		_ = c.set("DurabilityLoss.OnDeath", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_RESET_DUEL_COOLDOWNS"); ok {
		_ = c.set("ResetDuelCooldowns", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_RESET_DUEL_HEALTH_MANA"); ok {
		_ = c.set("ResetDuelHealthMana", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_REALM_ADDRESS"); ok {
		_ = c.set("RealmAddress", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_MOTD"); ok {
		_ = c.set("Motd", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_GAME_DATA_DIR"); ok {
		c.GameDataDir = value
	}
	if value, ok := os.LookupEnv("MORENOCORE_WEATHER_ENABLED"); ok {
		_ = c.set("Weather.Enabled", value)
	}
	if c.AuctionSearchDelay < 100 || c.AuctionSearchDelay > 10000 {
		c.AuctionSearchDelay = 300
	}
	if c.Compression < 1 || c.Compression > 9 {
		c.Compression = 1
	}
	if value, ok := os.LookupEnv("MORENOCORE_WEATHER_CHANGE_INTERVAL"); ok {
		_ = c.set("Weather.ChangeInterval", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_PLAYER_STATS_MIN_LEVEL"); ok {
		_ = c.set("PlayerSave.Stats.MinLevel", value)
	}
	if value, ok := os.LookupEnv("MORENOCORE_PLAYER_STATS_SAVE_ONLY_ON_LOGOUT"); ok {
		_ = c.set("PlayerSave.Stats.SaveOnlyOnLogout", value)
	}
}

func (c *Config) Set(key, value string) error { return c.set(key, value) }

// SeenKey reports whether key was present in the loaded config file,
// distinguishing an explicitly configured zero from an unset default.
func (c Config) SeenKey(key string) bool {
	_, ok := c.seenKeys[key]
	return ok
}

func (c *Config) ApplyWorkDir(workDir string) {
	if workDir == "" {
		return
	}
	cleanWork := filepath.Clean(workDir)
	if !filepath.IsAbs(c.DataDir) {
		cleanData := filepath.Clean(c.DataDir)
		if cleanData == "." || cleanData == "" || strings.EqualFold(cleanData, cleanWork) {
			c.DataDir = cleanWork
		} else {
			if _, err := os.Stat(c.DataDir); err != nil {
				c.DataDir = filepath.Clean(filepath.Join(cleanWork, c.DataDir))
			}
		}
	}
	if !filepath.IsAbs(c.LogsDir) {
		cleanLogs := filepath.Clean(c.LogsDir)
		if cleanLogs == "." || cleanLogs == "" || strings.EqualFold(cleanLogs, cleanWork) {
			c.LogsDir = filepath.Join(cleanWork, "logs")
		} else {
			c.LogsDir = filepath.Clean(filepath.Join(cleanWork, c.LogsDir))
		}
	}
	c.GameDataDir = resolveGameDataPath(
		filepath.Join(cleanWork, c.GameDataDir),
		filepath.Join(cleanWork, "data"),
		c.GameDataDir,
		filepath.Join("bin", c.GameDataDir),
		filepath.Join("bin", "data"),
		"data",
		filepath.Join("..", c.GameDataDir),
	)
	c.SchemaDir = resolvePath(
		filepath.Join(cleanWork, c.SchemaDir),
		filepath.Join(cleanWork, "sql"),
		c.SchemaDir,
		filepath.Join("bin", c.SchemaDir),
		filepath.Join("bin", "sql"),
		"sql",
		filepath.Join("..", c.SchemaDir),
	)
	c.LuaScriptPath = resolvePath(
		filepath.Join(cleanWork, c.LuaScriptPath),
		filepath.Join(cleanWork, "lua_scripts"),
		c.LuaScriptPath,
		filepath.Join("bin", c.LuaScriptPath),
		filepath.Join("bin", "lua_scripts"),
		"lua_scripts",
		filepath.Join("..", c.LuaScriptPath),
	)
}

func (c *Config) ResolvePaths() {
	c.DataDir = resolvePath(c.DataDir, "bin", filepath.Join("..", "bin"), filepath.Join("..", "..", "bin"))
	c.GameDataDir = resolveGameDataPath(c.GameDataDir, filepath.Join(c.DataDir, "data"), c.DataDir, filepath.Join("bin", c.GameDataDir), filepath.Join("bin", "data"), filepath.Join("..", c.GameDataDir))
	c.SchemaDir = resolvePath(c.SchemaDir, filepath.Join("bin", c.SchemaDir), filepath.Join("bin", "sql"), filepath.Join("..", c.SchemaDir))
	c.LuaScriptPath = resolvePath(c.LuaScriptPath, filepath.Join(c.DataDir, "lua_scripts"), filepath.Join("bin", c.LuaScriptPath), filepath.Join("bin", "lua_scripts"), filepath.Join("..", c.LuaScriptPath))
	if c.ProtocolTracePath != "" && !filepath.IsAbs(c.ProtocolTracePath) {
		c.ProtocolTracePath = filepath.Join(c.DataDir, c.ProtocolTracePath)
	}
	c.AuthDatabaseFile = c.DatabasePath(c.AuthDatabaseFile)
	c.CharactersDatabaseFile = c.DatabasePath(c.CharactersDatabaseFile)
	c.WorldDatabaseFile = c.DatabasePath(c.WorldDatabaseFile)
}

func resolvePath(path string, alternatives ...string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	for _, candidate := range append([]string{path}, alternatives...) {
		if _, err := os.Stat(candidate); err == nil {
			return filepath.Clean(candidate)
		}
	}
	return filepath.Clean(path)
}

func resolveGameDataPath(path string, alternatives ...string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	for _, candidate := range append([]string{path}, alternatives...) {
		if candidate == "" {
			continue
		}
		complete := true
		for _, name := range []string{"ChrRaces.dbc", "ChrClasses.dbc", "Spell.dbc", "Map.dbc"} {
			info, err := os.Stat(filepath.Join(candidate, "dbc", name))
			if err != nil || info.IsDir() {
				complete = false
				break
			}
		}
		if complete {
			return candidate
		}
	}
	return resolvePath(path, alternatives...)
}

func (c Config) DatabasePath(name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	candidates := []string{
		filepath.Join(c.DataDir, name),
		name,
		filepath.Join("bin", name),
	}
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err == nil {
			return filepath.Clean(candidate)
		}
	}
	return filepath.Clean(filepath.Join(c.DataDir, name))
}

func split(line string) (string, string, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
		return "", "", false
	}
	i := strings.IndexByte(line, '=')
	if i < 0 {
		return "", "", false
	}
	key := strings.TrimSpace(line[:i])
	value := strings.TrimSpace(line[i+1:])
	if n := strings.Index(value, " #"); n >= 0 {
		value = strings.TrimSpace(value[:n])
	}
	if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
		value = value[1 : len(value)-1]
	}
	return key, value, true
}

func (c *Config) set(key, value string) error {
	if c.seenKeys != nil {
		c.seenKeys[key] = struct{}{}
	}
	switch key {
	case "AutoBalanceAnnounce.enable":
		return setBool(&c.AutoBalance.AnnounceEnable, key, value)
	case "AutoBalance.enable":
		return setBool(&c.AutoBalance.Enable, key, value)
	case "AutoBalance.InflectionPoint":
		return setFloat64(&c.AutoBalance.InflectionPoint, key, value)
	case "AutoBalance.InflectionPointHeroic":
		return setFloat64(&c.AutoBalance.InflectionPointHeroic, key, value)
	case "AutoBalance.InflectionPointRaid10M":
		return setFloat64(&c.AutoBalance.InflectionPointRaid10M, key, value)
	case "AutoBalance.InflectionPointRaid10MHeroic":
		return setFloat64(&c.AutoBalance.InflectionPointRaid10MHeroic, key, value)
	case "AutoBalance.InflectionPointRaid25M":
		return setFloat64(&c.AutoBalance.InflectionPointRaid25M, key, value)
	case "AutoBalance.InflectionPointRaid25MHeroic":
		return setFloat64(&c.AutoBalance.InflectionPointRaid25MHeroic, key, value)
	case "AutoBalance.InflectionPointRaid":
		return setFloat64(&c.AutoBalance.InflectionPointRaid, key, value)
	case "AutoBalance.InflectionPointRaidHeroic":
		return setFloat64(&c.AutoBalance.InflectionPointRaidHeroic, key, value)
	case "AutoBalance.BossInflectionMult":
		return setFloat64(&c.AutoBalance.BossInflectionMult, key, value)
	case "AutoBalance.levelScaling":
		return setInt(&c.AutoBalance.LevelScaling, key, value)
	case "AutoBalance.levelHigherOffset":
		return setInt(&c.AutoBalance.LevelHigherOffset, key, value)
	case "AutoBalance.levelLowerOffset":
		return setInt(&c.AutoBalance.LevelLowerOffset, key, value)
	case "AutoBalance.levelUseDbValuesWhenExists":
		return setBool(&c.AutoBalance.LevelUseDb, key, value)
	case "AutoBalance.LevelEndGameBoost":
		return setBool(&c.AutoBalance.LevelEndGameBoost, key, value)
	case "AutoBalance.DungeonScaleDownXP":
		return setBool(&c.AutoBalance.DungeonScaleDownXP, key, value)
	case "AutoBalance.DungeonsOnly":
		return setBool(&c.AutoBalance.DungeonsOnly, key, value)
	case "AutoBalance.DebugLevel":
		return setInt(&c.AutoBalance.DebugLevel, key, value)
	case "AutoBalance.PlayerChangeNotify":
		return setBool(&c.AutoBalance.PlayerChangeNotify, key, value)
	case "AutoBalance.MinHPModifier":
		return setFloat64(&c.AutoBalance.MinHPModifier, key, value)
	case "AutoBalance.MinManaModifier":
		return setFloat64(&c.AutoBalance.MinManaModifier, key, value)
	case "AutoBalance.MinDamageModifier":
		return setFloat64(&c.AutoBalance.MinDamageModifier, key, value)
	case "AutoBalance.rate.global":
		return setFloat64(&c.AutoBalance.GlobalRate, key, value)
	case "AutoBalance.rate.health":
		return setFloat64(&c.AutoBalance.HealthMultiplier, key, value)
	case "AutoBalance.rate.mana":
		return setFloat64(&c.AutoBalance.ManaMultiplier, key, value)
	case "AutoBalance.rate.armor":
		return setFloat64(&c.AutoBalance.ArmorMultiplier, key, value)
	case "AutoBalance.rate.damage":
		return setFloat64(&c.AutoBalance.DamageMultiplier, key, value)
	case "AutoBalance.playerCountDifficultyOffset":
		return setInt(&c.AutoBalance.PlayerCountDifficultyOffset, key, value)
	case "AutoBalance.ForcedID40":
		c.AutoBalance.ForcedID40 = value
	case "AutoBalance.ForcedID25":
		c.AutoBalance.ForcedID25 = value
	case "AutoBalance.ForcedID10":
		c.AutoBalance.ForcedID10 = value
	case "AutoBalance.ForcedID5":
		c.AutoBalance.ForcedID5 = value
	case "AutoBalance.ForcedID2":
		c.AutoBalance.ForcedID2 = value
	case "AutoBalance.DisabledID":
		c.AutoBalance.DisabledID = value
	case "Database.Backend":
		c.Backend = strings.ToLower(value)
	case "DataDir":
		c.DataDir = value
	case "GameDataDir":
		c.GameDataDir = value
	case "IPLocationFile":
		c.IPLocationFile = value
	case "SchemaDir":
		c.SchemaDir = value
	case "Updates.EnableDatabases":
		return setUint32(&c.UpdatesEnableDatabases, key, value)
	case "Updates.AutoSetup":
		return setBool(&c.UpdatesAutoSetup, key, value)
	case "Updates.Redundancy":
		return setBool(&c.UpdatesRedundancy, key, value)
	case "Updates.ArchivedRedundancy":
		return setBool(&c.UpdatesArchivedRedundancy, key, value)
	case "Updates.AllowRehash":
		return setBool(&c.UpdatesAllowRehash, key, value)
	case "Updates.CleanDeadRefMaxCount":
		return setInt(&c.UpdatesCleanDeadReferencesMaxCount, key, value)
	case "AuthDatabaseFile":
		c.AuthDatabaseFile = value
	case "WrongPass.MaxCount":
		return setUint32(&c.WrongPassMaxCount, key, value)
	case "WrongPass.BanTime":
		return setUint32(&c.WrongPassBanTime, key, value)
	case "WrongPass.BanType":
		return setBool(&c.WrongPassBanType, key, value)
	case "WrongPass.Logging":
		return setBool(&c.WrongPassLogging, key, value)
	case "BanExpiryCheckInterval":
		return setInt(&c.BanExpiryCheckInterval, key, value)
	case "TOTPMasterSecret":
		c.TotpMasterSecret = value
	case "TOTPOldMasterSecret":
		c.TotpOldMasterSecret = value
	case "StrictVersionCheck":
		return setBool(&c.StrictVersionCheck, key, value)
	case "CharactersDatabaseFile":
		c.CharactersDatabaseFile = value
	case "WorldDatabaseFile":
		c.WorldDatabaseFile = value
	case "LoginDatabaseInfo":
		c.LoginDatabaseInfo = value
	case "WorldDatabaseInfo":
		c.WorldDatabaseInfo = value
	case "CharacterDatabaseInfo":
		c.CharacterDatabaseInfo = value
	case "Server.LoginInfo":
		return setBool(&c.ServerLoginInfo, key, value)
	case "PreventRenameCharacterOnCustomization":
		return setBool(&c.PreventRenameCharacterOnCustomization, key, value)
	case "RealmAddress":
		c.RealmAddress = value
	case "RealmServerPort":
		return setInt(&c.RealmServerPort, key, value)
	case "WorldServerPort":
		return setInt(&c.WorldServerPort, key, value)
	case "BindIP":
		c.BindIP = value
	case "PidFile":
		c.PidFile = value
	case "RealmID":
		return setUint32(&c.RealmID, key, value)
	case "LogsDir":
		c.LogsDir = value
	case "ProtocolTracePath":
		c.ProtocolTracePath = value
	case "Motd":
		c.Motd = value
	case "ClientCacheVersion":
		return setUint32(&c.ClientCacheVersion, key, value)
	case "Eluna.Enabled":
		return setBool(&c.LuaEnabled, key, value)
	case "Eluna.ScriptPath":
		c.LuaScriptPath = value
	case "CharacterCreating.Disabled":
		return setUint32(&c.CharacterCreatingDisabled, key, value)
	case "CharacterCreating.Disabled.RaceMask":
		return setUint32(&c.CharacterCreatingDisabledRaceMask, key, value)
	case "CharacterCreating.Disabled.ClassMask":
		return setUint32(&c.CharacterCreatingDisabledClassMask, key, value)
	case "CharactersPerAccount":
		return setUint32(&c.CharactersPerAccount, key, value)
	case "CharactersPerRealm":
		return setUint32(&c.CharactersPerRealm, key, value)
	case "DeathKnightsPerRealm":
		return setUint32(&c.DeathKnightsPerRealm, key, value)
	case "CharacterCreating.MinLevelForDeathKnight":
		return setUint32(&c.CharacterCreatingMinLevelForDeathKnight, key, value)
	case "MinPlayerName":
		return setUint32(&c.MinPlayerName, key, value)
	case "StrictPlayerNames":
		return setUint32(&c.StrictPlayerNames, key, value)
	case "MinCharterName":
		if err := setUint32(&c.MinCharterName, key, value); err != nil {
			return err
		}
		if c.MinCharterName < 1 || c.MinCharterName > 24 {
			c.MinCharterName = 2
		}
		return nil
	case "StrictCharterNames":
		return setUint32(&c.StrictCharterNames, key, value)
	case "MinPetName":
		if err := setUint32(&c.MinPetName, key, value); err != nil {
			return err
		}
		if c.MinPetName < 1 || c.MinPetName > 12 {
			c.MinPetName = 2
		}
		return nil
	case "StrictPetNames":
		return setUint32(&c.StrictPetNames, key, value)
	case "RealmZone":
		return setUint32(&c.RealmZone, key, value)
	case "DBC.Locale":
		return setUint32(&c.DBCLocale, key, value)
	case "ShowKickInWorld":
		return setBool(&c.ShowKickInWorld, key, value)
	case "ShowMuteInWorld":
		return setBool(&c.ShowMuteInWorld, key, value)
	case "ShowBanInWorld":
		return setBool(&c.ShowBanInWorld, key, value)
	case "SkipCinematics":
		return setUint32(&c.SkipCinematics, key, value)
	case "Expansion":
		return setUint32(&c.Expansion, key, value)
	case "MaxPlayerLevel":
		return setUint32(&c.MaxPlayerLevel, key, value)
	case "MaxPrimaryTradeSkill":
		return setUint32(&c.MaxPrimaryTradeSkill, key, value)
	case "StartPlayerMoney":
		return setUint32(&c.StartPlayerMoney, key, value)
	case "StartPlayerLevel":
		return setUint32(&c.StartPlayerLevel, key, value)
	case "StartDeathKnightPlayerLevel":
		return setUint32(&c.StartDeathKnightPlayerLevel, key, value)
	case "GM.StartLevel":
		return setUint32(&c.GMStartLevel, key, value)
	case "GameType":
		return setUint32(&c.GameType, key, value)
	case "AllowTwoSide.Interaction.Group":
		return setBool(&c.AllowTwoSideInteractionGroup, key, value)
	case "AllowTwoSide.Interaction.Guild":
		return setBool(&c.AllowTwoSideInteractionGuild, key, value)
	case "AllowTwoSide.Interaction.Calendar":
		return setBool(&c.AllowTwoSideInteractionCalendar, key, value)
	case "AllowTwoSide.Interaction.Channel":
		return setBool(&c.AllowTwoSideInteractionChannel, key, value)
	case "AllowTwoSide.Interaction.Auction":
		return setBool(&c.AllowTwoSideInteractionAuction, key, value)
	case "AllFlightPaths":
		return setBool(&c.AllFlightPaths, key, value)
	case "InstantTaxi":
		return setBool(&c.InstantTaxi, key, value)
	case "AllowTrackBothResources":
		return setBool(&c.AllowTrackBothResources, key, value)
	case "MailDeliveryDelay":
		return setUint32(&c.MailDeliveryDelay, key, value)
	case "PlayerLimit":
		return setUint32(&c.PlayerLimit, key, value)
	case "CleanOldMailTime":
		return setUint32(&c.CleanOldMailTime, key, value)
	case "PreserveCustomChannels":
		return setBool(&c.PreserveCustomChannels, key, value)
	case "PreserveCustomChannelDuration":
		return setUint32(&c.PreserveCustomChannelDuration, key, value)
	case "PreserveCustomChannelInterval":
		return setUint32(&c.PreserveCustomChannelInterval, key, value)
	case "DisconnectToleranceInterval":
		return setUint32(&c.DisconnectToleranceInterval, key, value)
	case "LevelReq.Mail":
		return setUint32(&c.MailLevelReq, key, value)
	case "LevelReq.Auction":
		return setUint32(&c.AuctionLevelReq, key, value)
	case "LevelReq.Ticket":
		return setUint32(&c.TicketLevelReq, key, value)
	case "Guild.CharterCost":
		return setUint32(&c.GuildCharterCost, key, value)
	case "Guild.ResetHour":
		return setUint32(&c.GuildResetHour, key, value)
	case "GM.TicketSystem.ChanceOfGMSurvey":
		return setFloat64(&c.ChanceOfGMSurvey, key, value)
	case "StartHonorPoints":
		return setUint32(&c.StartHonorPoints, key, value)
	case "StartArenaPoints":
		return setUint32(&c.StartArenaPoints, key, value)
	case "Arena.ArenaStartPersonalRating":
		return setInt32(&c.ArenaStartPersonalRating, key, value)
	case "Arena.ArenaStartRating":
		return setInt32(&c.ArenaStartRating, key, value)
	case "Arena.ArenaStartMatchmakerRating":
		return setInt32(&c.ArenaStartMatchmakerRating, key, value)
	case "Account.PasswordChangeSecurity":
		return setInt32(&c.AccountPassChangeSecurity, key, value)
	case "Wintergrasp.BattleTimer":
		return setInt32(&c.WintergraspBattleTime, key, value)
	case "Wintergrasp.NoBattleTimer":
		return setInt32(&c.WintergraspNoBattleTime, key, value)
	case "PacketSpoof.Policy":
		return setUint32(&c.PacketSpoofPolicy, key, value)
	case "PacketSpoof.BanMode":
		if err := setUint32(&c.PacketSpoofBanMode, key, value); err != nil {
			return err
		}
		if c.PacketSpoofBanMode != 2 {
			c.PacketSpoofBanMode = 0
		}
		return nil
	case "PacketSpoof.BanDuration":
		return setUint32(&c.PacketSpoofBanDuration, key, value)
	case "Wintergrasp.Enable":
		return setBool(&c.WintergraspEnable, key, value)
	case "Wintergrasp.PlayerMax":
		return setUint32(&c.WintergraspPlayerMax, key, value)
	case "Wintergrasp.PlayerMin":
		return setUint32(&c.WintergraspPlayerMin, key, value)
	case "Wintergrasp.PlayerMinLvl":
		return setUint32(&c.WintergraspPlayerMinLevel, key, value)
	case "Wintergrasp.CrashRestartTimer":
		return setUint32(&c.WintergraspCrashRestartTime, key, value)
	case "AlwaysMaxSkillForLevel":
		return setBool(&c.AlwaysMaxSkillForLevel, key, value)
	case "AlwaysMaxWeaponSkill":
		return setBool(&c.AlwaysMaxWeaponSkill, key, value)
	case "Event.Announce":
		return setBool(&c.EventAnnounce, key, value)
	case "PlayerSave.Stats.MinLevel":
		if err := setUint32(&c.PlayerSaveStatsMinLevel, key, value); err != nil {
			return err
		}
		if c.PlayerSaveStatsMinLevel > 100 {
			c.PlayerSaveStatsMinLevel = 0
		}
		return nil
	case "PlayerSave.Stats.SaveOnlyOnLogout":
		return setBool(&c.PlayerSaveStatsSaveOnlyOnLogout, key, value)
	case "DisableFatigue":
		return setInt(&c.DisableFatigue, key, value)
	case "Rate.Rest.InGame":
		return setFloat64(&c.RestInGameRate, key, value)
	case "Rate.Rest.Offline.InTavernOrCity":
		return setFloat64(&c.RestOfflineInTavernOrCityRate, key, value)
	case "Rate.Rest.Offline.InWilderness":
		return setFloat64(&c.RestOfflineInWildernessRate, key, value)
	case "Rate.Focus":
		return setFloat64(&c.FocusRate, key, value)
	case "Rate.Honor":
		return setFloat64(&c.RateHonor, key, value)
	case "Rate.Corpse.Decay.Looted":
		return setFloat64(&c.RateCorpseDecayLooted, key, value)
	case "WorldBossLevelDiff":
		return setInt32(&c.WorldBossLevelDiff, key, value)
	case "Creature.PickPocketRefillDelay":
		return setInt32(&c.CreaturePickPocketRefillDelay, key, value)
	case "Rate.Drop.Item.Poor":
		return setFloat64(&c.RateDropItemPoor, key, value)
	case "Rate.Drop.Item.Normal":
		return setFloat64(&c.RateDropItemNormal, key, value)
	case "Rate.Drop.Item.Uncommon":
		return setFloat64(&c.RateDropItemUncommon, key, value)
	case "Rate.Drop.Item.Rare":
		return setFloat64(&c.RateDropItemRare, key, value)
	case "Rate.Drop.Item.Epic":
		return setFloat64(&c.RateDropItemEpic, key, value)
	case "Rate.Drop.Item.Legendary":
		return setFloat64(&c.RateDropItemLegendary, key, value)
	case "Rate.Drop.Item.Artifact":
		return setFloat64(&c.RateDropItemArtifact, key, value)
	case "Rate.Drop.Item.Referenced":
		return setFloat64(&c.RateDropItemReferenced, key, value)
	case "Rate.Drop.Item.ReferencedAmount":
		return setFloat64(&c.RateDropItemReferencedAmount, key, value)
	case "Rate.Drop.Money":
		return setFloat64(&c.RateDropMoney, key, value)
	case "Rate.Health":
		if err := setFloat64(&c.RateHealth, key, value); err != nil {
			return err
		}
		if c.RateHealth < 0 {
			c.RateHealth = 1
		}
		return nil
	case "Rate.Mana":
		if err := setFloat64(&c.RateMana, key, value); err != nil {
			return err
		}
		if c.RateMana < 0 {
			c.RateMana = 1
		}
		return nil
	case "Rate.Rage.Income":
		return setFloat64(&c.RateRageIncome, key, value)
	case "Rate.Rage.Loss":
		if err := setFloat64(&c.RateRageLoss, key, value); err != nil {
			return err
		}
		if c.RateRageLoss < 0 {
			c.RateRageLoss = 1
		}
		return nil
	case "Rate.RunicPower.Income":
		return setFloat64(&c.RateRunicPowerIncome, key, value)
	case "Rate.RunicPower.Loss":
		if err := setFloat64(&c.RateRunicPowerLoss, key, value); err != nil {
			return err
		}
		if c.RateRunicPowerLoss < 0 {
			c.RateRunicPowerLoss = 1
		}
		return nil
	case "Rate.Energy":
		return setFloat64(&c.RateEnergy, key, value)
	case "Rate.ArenaPoints":
		return setFloat64(&c.RateArenaPoints, key, value)
	case "DurabilityLossChance.Damage":
		if err := setFloat64(&c.DurabilityLossChanceDamage, key, value); err != nil {
			return err
		}
		if c.DurabilityLossChanceDamage < 0 {
			c.DurabilityLossChanceDamage = 0
		}
		return nil
	case "Rate.Skill.Discovery":
		return setFloat64(&c.RateSkillDiscovery, key, value)
	case "SkillChance.Orange":
		return setUint32(&c.SkillChanceOrange, key, value)
	case "SkillChance.Yellow":
		return setUint32(&c.SkillChanceYellow, key, value)
	case "SkillChance.Green":
		return setUint32(&c.SkillChanceGreen, key, value)
	case "SkillChance.Grey":
		return setUint32(&c.SkillChanceGrey, key, value)
	case "SkillChance.MiningSteps":
		return setUint32(&c.SkillChanceMiningSteps, key, value)
	case "SkillChance.SkinningSteps":
		return setUint32(&c.SkillChanceSkinningSteps, key, value)
	case "SkillChance.Prospecting":
		return setBool(&c.SkillChanceProspecting, key, value)
	case "SkillChance.Milling":
		return setBool(&c.SkillChanceMilling, key, value)
	case "SkillGain.Crafting":
		return setUint32(&c.SkillGainCrafting, key, value)
	case "SkillGain.Defense":
		return setUint32(&c.SkillGainDefense, key, value)
	case "SkillGain.Gathering":
		return setUint32(&c.SkillGainGathering, key, value)
	case "SkillGain.Weapon":
		return setUint32(&c.SkillGainWeapon, key, value)
	case "Rate.MoveSpeed":
		// World.cpp:597-602: Rate.MoveSpeed < 0 becomes 1.
		if err := setFloat64(&c.RateMoveSpeed, key, value); err != nil {
			return err
		}
		if c.RateMoveSpeed < 0 {
			c.RateMoveSpeed = 1
		}
		c.RateMoveSpeedSet = true
		return nil
	case "Rate.RepairCost":
		// World.cpp:555-558: Rate.RepairCost must be >= 0; negatives become 0.
		if err := setFloat64(&c.RateRepairCost, key, value); err != nil {
			return err
		}
		if c.RateRepairCost < 0 {
			c.RateRepairCost = 0
		}
		return nil
	case "GM.FreezeAuraDuration":
		return setUint32(&c.GMFreezeAuraDuration, key, value)
	case "EnableMmaps", "mmap.enablePathFinding":
		return setBool(&c.EnableMmaps, key, value)
	case "vmap.enableLOS":
		return setBoolInverted(&c.DisableVmapLOS, key, value)
	case "vmap.enableHeight":
		return setBoolInverted(&c.DisableVmapHeight, key, value)
	case "MaxGroupXPDistance":
		return setFloat64(&c.MaxGroupXPDistance, key, value)
	case "Rate.XP.Kill":
		return setFloat64(&c.XPRateKill, key, value)
	case "Rate.XP.Quest":
		return setFloat64(&c.XPRateQuest, key, value)
	case "Rate.XP.Explore":
		return setFloat64(&c.XPRateExplore, key, value)
	case "Rate.XP.BattlegroundKill":
		return setFloat64(&c.XPRateBattlegroundKill, key, value)
	case "MinDiscoveredScaledXPRatio":
		return setInt(&c.MinDiscoveredScaledXpRatio, key, value)
	case "MinQuestScaledXPRatio":
		return setInt(&c.MinQuestScaledXpRatio, key, value)
	case "MinCreatureScaledXPRatio":
		return setInt(&c.MinCreatureScaledXpRatio, key, value)
	case "Rate.Auction.Time":
		return setFloat64(&c.AuctionTimeRate, key, value)
	case "Rate.Auction.Deposit":
		return setFloat64(&c.AuctionDepositRate, key, value)
	case "Rate.Auction.Cut":
		return setFloat64(&c.AuctionCutRate, key, value)
	case "Auction.GetAllScanDelay":
		return setInt(&c.AuctionGetAllDelay, key, value)
	case "Auction.SearchDelay":
		return setInt(&c.AuctionSearchDelay, key, value)
	case "Compression":
		return setInt(&c.Compression, key, value)
	case "Visibility.GroupMode":
		return setInt(&c.VisibilityGroupMode, key, value)
	case "Visibility.Distance.Continents":
		return setFloat64(&c.VisibilityDistanceContinents, key, value)
	case "Visibility.Distance.Instances":
		return setFloat64(&c.VisibilityDistanceInstances, key, value)
	case "Visibility.Distance.BGArenas":
		return setFloat64(&c.VisibilityDistanceBGArenas, key, value)
	case "Visibility.Notify.Period.OnContinents":
		return setInt(&c.VisibilityNotifyPeriodContinents, key, value)
	case "Visibility.Notify.Period.InInstances":
		return setInt(&c.VisibilityNotifyPeriodInstances, key, value)
	case "Visibility.Notify.Period.InBGArenas":
		return setInt(&c.VisibilityNotifyPeriodBGArenas, key, value)
	case "MonsterSight":
		return setFloat64(&c.MonsterSight, key, value)
	case "Instance.IgnoreRaid":
		return setBool(&c.InstanceIgnoreRaid, key, value)
	case "Instance.IgnoreLevel":
		return setBool(&c.InstanceIgnoreLevel, key, value)
	case "Instance.UnloadDelay":
		return setInt(&c.InstanceUnloadDelay, key, value)
	case "AccountInstancesPerHour":
		return setInt(&c.AccountInstancesPerHour, key, value)
	case "Weather.Enabled":
		return setBool(&c.WeatherEnabled, key, value)
	case "Weather.ChangeInterval":
		return setUint32(&c.WeatherChangeInterval, key, value)
	case "ActivateWeather":
		return setBool(&c.WeatherEnabled, key, value)
	case "ChangeWeatherInterval":
		return setUint32(&c.WeatherChangeInterval, key, value)
	case "GM.LoginState":
		return setInt(&c.GMLoginState, key, value)
	case "GM.Visible", "GM.VisibleState":
		return setInt(&c.GMVisibleState, key, value)
	case "GM.Chat":
		return setInt(&c.GMChat, key, value)
	case "GM.WhisperingTo":
		return setInt(&c.GMWhisperingTo, key, value)
	case "GM.InWhoList.Level":
		return setInt(&c.GMInWhoListLevel, key, value)
	case "GM.InGMList.Level":
		return setInt(&c.GMLevelInGmList, key, value)
	case "Command.LookupMaxResults":
		return setUint32(&c.MaxResultsLookupCommands, key, value)
	case "StartingGuild.Enable":
		return setBool(&c.StartingGuildEnable, key, value)
	case "StartingGuild.GuildID":
		return setUint32(&c.StartingGuildID, key, value)
	case "StartingGuild.Name":
		c.StartingGuildName = value
		return nil
	case "ChatFlood.MessageCount":
		return setUint32(&c.ChatFloodMessageCount, key, value)
	case "ChatFlood.MessageDelay":
		return setUint32(&c.ChatFloodMessageDelay, key, value)
	case "ChatFlood.MuteTime":
		return setUint32(&c.ChatFloodMuteTime, key, value)
	case "ChatFakeMessagePreventing":
		return setBool(&c.ChatFakeMessagePreventing, key, value)
	case "ChatStrictLinkChecking.Severity":
		return setInt(&c.ChatStrictLinkCheckingSeverity, key, value)
	case "ChatStrictLinkChecking.Kick":
		return setBool(&c.ChatStrictLinkCheckingKick, key, value)
	case "AddonChannel":
		return setBool(&c.AddonChannel, key, value)
	case "ChatLevelReq.Channel":
		return setUint32(&c.ChatChannelLevelReq, key, value)
	case "ChatLevelReq.Whisper":
		return setUint32(&c.ChatWhisperLevelReq, key, value)
	case "ChatLevelReq.Emote":
		return setUint32(&c.ChatEmoteLevelReq, key, value)
	case "ChatLevelReq.Say":
		return setUint32(&c.ChatSayLevelReq, key, value)
	case "ChatLevelReq.Yell":
		return setUint32(&c.ChatYellLevelReq, key, value)
	case "ChatListenRange.Say", "ListenRange.Say":
		return setFloat64(&c.ChatListenRangeSay, key, value)
	case "ChatListenRange.Yell", "ListenRange.Yell":
		return setFloat64(&c.ChatListenRangeYell, key, value)
	case "ChatListenRange.TextEmote", "ListenRange.TextEmote":
		return setFloat64(&c.ChatListenRangeTextEmote, key, value)
	case "PartyRaidWarnings":
		return setBool(&c.ChatPartyRaidWarnings, key, value)
	case "Channel.RestrictedLfg":
		return setBool(&c.ChannelRestrictedLFG, key, value)
	case "LevelReq.Trade":
		return setUint32(&c.TradeLevelReq, key, value)
	case "PartyLevelReq":
		return setUint32(&c.PartyLevelReq, key, value)
	case "GM.AllowInvite":
		return setBool(&c.GMAllowInvite, key, value)
	case "AllowTwoSide.Trade":
		return setBool(&c.AllowTwoSideTrade, key, value)
	case "MaxOverspeedPings":
		var pingLimit uint32
		if err := setUint32(&pingLimit, key, value); err != nil {
			return err
		}
		// Reference: World.cpp SetConfig — non-zero values below 2 are forced to 2.
		if pingLimit != 0 && pingLimit < 2 {
			pingLimit = 2
		}
		c.MaxOverSpeedPings = pingLimit
		return nil
	case "MinPetitionSigns":
		return setUint32(&c.MinPetitionSigns, key, value)
	case "Death.CorpseReclaimDelay.PvE":
		return setBool(&c.DeathCorpseReclaimDelayPvE, key, value)
	case "Death.CorpseReclaimDelay.PvP":
		return setBool(&c.DeathCorpseReclaimDelayPvP, key, value)
	case "Death.SicknessLevel":
		return setUint32(&c.DeathSicknessLevel, key, value)
	case "Death.Bones.World":
		return setBool(&c.DeathBonesWorld, key, value)
	case "Death.Bones.BattlegroundOrArena":
		return setBool(&c.DeathBonesBattleground, key, value)
	case "Respawn.MinCheckIntervalMS":
		return setInt(&c.RespawnMinCheckIntervalMS, key, value)
	case "Respawn.DynamicMode":
		return setInt(&c.RespawnDynamicMode, key, value)
	case "Respawn.DynamicEscortNPC":
		return setBool(&c.RespawnDynamicEscortNPC, key, value)
	case "Respawn.DynamicRateCreature":
		return setFloat64(&c.RespawnDynamicRateCreature, key, value)
	case "Respawn.DynamicMinimumCreature":
		return setInt(&c.RespawnDynamicMinimumCreature, key, value)
	case "Respawn.DynamicRateGameObject":
		return setFloat64(&c.RespawnDynamicRateGameObject, key, value)
	case "Respawn.DynamicMinimumGameObject":
		return setInt(&c.RespawnDynamicMinimumGameObject, key, value)
	case "DurabilityLoss.InPvP":
		return setBool(&c.DurabilityLossInPvP, key, value)
	case "DurabilityLoss.OnDeath":
		return setFloat64(&c.DurabilityLossOnDeath, key, value)
	case "ResetDuelCooldowns":
		return setBool(&c.ResetDuelCooldowns, key, value)
	case "ResetDuelHealthMana":
		return setBool(&c.ResetDuelHealthMana, key, value)
	case "Battleground.TrackDeserters.Enable":
		return setBool(&c.BattlegroundTrackDeserters, key, value)
	case "Battleground.StoreStatistics.Enable":
		return setBool(&c.BattlegroundStoreStatisticsEnable, key, value)
	case "Battleground.GiveXPForKills":
		return setBool(&c.BattlegroundGiveXPForKills, key, value)
	case "Battleground.CastDeserter":
		return setBool(&c.BattlegroundCastDeserter, key, value)
	case "Battleground.ReportAFK":
		var reportAFK int
		if err := setInt(&reportAFK, key, value); err != nil {
			return err
		}
		// Reference: World.cpp SetConfig — out-of-range values fall back
		// to 3, they are not clamped to the bounds.
		if reportAFK < 1 || reportAFK > 9 {
			reportAFK = 3
		}
		c.BattlegroundReportAFK = reportAFK
		return nil
	case "Battleground.PrematureFinishTimer":
		// Reference: World.cpp SetConfig loads this key raw (default
		// 5 * MINUTE * IN_MILLISECONDS); 0 disables the premature arm
		// (Battleground.cpp:208 checks GetPrematureFinishTime() nonzero).
		return setInt(&c.BattlegroundPrematureFinishTimer, key, value)
	case "Battleground.InvitationType":
		return setUint32(&c.BattlegroundInvitationType, key, value)
	case "Battleground.PremadeGroupWaitForMatch":
		return setUint32(&c.BattlegroundPremadeGroupWait, key, value)
	case "Battleground.RewardWinnerHonorFirst":
		return setUint32(&c.BGRewardWinnerHonorFirst, key, value)
	case "Battleground.RewardWinnerHonorLast":
		return setUint32(&c.BGRewardWinnerHonorLast, key, value)
	case "Battleground.RewardWinnerArenaFirst":
		return setUint32(&c.BGRewardWinnerArenaFirst, key, value)
	case "Battleground.RewardWinnerArenaLast":
		return setUint32(&c.BGRewardWinnerArenaLast, key, value)
	case "Battleground.RewardLoserHonorFirst":
		return setUint32(&c.BGRewardLoserHonorFirst, key, value)
	case "Battleground.RewardLoserHonorLast":
		return setUint32(&c.BGRewardLoserHonorLast, key, value)
	case "DeletedCharacterTicketTrace":
		return setBool(&c.DeletedCharacterTicketTrace, key, value)
	case "CharDelete.Method":
		return setUint32(&c.CharDeleteMethod, key, value)
	case "CharDelete.MinLevel":
		return setUint32(&c.CharDeleteMinLevel, key, value)
	case "CharDelete.DeathKnight.MinLevel":
		return setUint32(&c.CharDeleteDeathKnightMinLevel, key, value)
	case "PlayerStart.AllSpells":
		return setBool(&c.PlayerStartAllSpells, key, value)
	case "PlayerStart.AllReputation":
		return setBool(&c.PlayerStartAllReputation, key, value)
	case "PlayerStart.MapsExplored":
		return setBool(&c.PlayerStartMapsExplored, key, value)
	case "PlayerStart.String":
		c.PlayerStartString = value
	case "XP.Boost.Daymask":
		return setUint32(&c.XPBoostDaymask, key, value)
	case "XP.Boost.Rate":
		return setFloat64(&c.XPBoostRate, key, value)
	case "RecruitAFriend.MaxLevel":
		return setUint32(&c.RecruitAFriendMaxLevel, key, value)
	case "RecruitAFriend.MaxDifference":
		return setUint32(&c.RecruitAFriendMaxDifference, key, value)
	case "MaxRecruitAFriendBonusDistance":
		return setFloat64(&c.MaxRecruitAFriendBonusDistance, key, value)
	case "Rate.Reputation.RecruitAFriendBonus":
		return setFloat64(&c.ReputationRecruitAFriendBonusRate, key, value)
	case "Rate.Reputation.LowLevel.Kill":
		return setFloat64(&c.ReputationLowLevelKillRate, key, value)
	case "Rate.Reputation.LowLevel.Quest":
		return setFloat64(&c.ReputationLowLevelQuestRate, key, value)
	case "Rate.Reputation.Gain":
		return setFloat64(&c.ReputationGainRate, key, value)
	case "HonorPointsAfterDuel":
		return setUint32(&c.HonorPointsAfterDuel, key, value)
	case "MaxArenaPoints":
		return setUint32(&c.MaxArenaPoints, key, value)
	case "MaxHonorPoints":
		return setUint32(&c.MaxHonorPoints, key, value)
	case "NoResetTalentsCost":
		return setBool(&c.NoResetTalentsCost, key, value)
	case "NoGrayAggro.Above":
		return setUint32(&c.NoGrayAggroAbove, key, value)
	case "NoGrayAggro.Below":
		return setUint32(&c.NoGrayAggroBelow, key, value)
	case "Rate.Creature.Aggro":
		return setFloat64(&c.RateCreatureAggro, key, value)
	case "Rate.Talent":
		return setFloat64(&c.RateTalent, key, value)
	case "Rate.Creature.Normal.HP":
		return setFloat64(&c.RateCreatureNormalHP, key, value)
	case "Rate.Creature.Elite.Elite.HP":
		return setFloat64(&c.RateCreatureEliteHP, key, value)
	case "Rate.Creature.Elite.RAREELITE.HP":
		return setFloat64(&c.RateCreatureRareEliteHP, key, value)
	case "Rate.Creature.Elite.WORLDBOSS.HP":
		return setFloat64(&c.RateCreatureWorldBossHP, key, value)
	case "Rate.Creature.Elite.RARE.HP":
		return setFloat64(&c.RateCreatureRareHP, key, value)
	case "Rate.Creature.Normal.Damage":
		return setFloat64(&c.RateCreatureNormalDamage, key, value)
	case "Rate.Creature.Elite.Elite.Damage":
		return setFloat64(&c.RateCreatureEliteDamage, key, value)
	case "Rate.Creature.Elite.RAREELITE.Damage":
		return setFloat64(&c.RateCreatureRareEliteDamage, key, value)
	case "Rate.Creature.Elite.WORLDBOSS.Damage":
		return setFloat64(&c.RateCreatureWorldBossDamage, key, value)
	case "Rate.Creature.Elite.RARE.Damage":
		return setFloat64(&c.RateCreatureRareDamage, key, value)
	case "Rate.Creature.Normal.SpellDamage":
		return setFloat64(&c.RateCreatureNormalSpellDamage, key, value)
	case "Rate.Creature.Elite.Elite.SpellDamage":
		return setFloat64(&c.RateCreatureEliteSpellDamage, key, value)
	case "Rate.Creature.Elite.RAREELITE.SpellDamage":
		return setFloat64(&c.RateCreatureRareEliteSpellDamage, key, value)
	case "Rate.Creature.Elite.WORLDBOSS.SpellDamage":
		return setFloat64(&c.RateCreatureWorldBossSpellDamage, key, value)
	case "Rate.Creature.Elite.RARE.SpellDamage":
		return setFloat64(&c.RateCreatureRareSpellDamage, key, value)
	case "CreatureFamilyAssistanceRadius":
		return setFloat64(&c.CreatureFamilyAssistanceRadius, key, value)
	case "CreatureFamilyAssistanceDelay":
		return setUint32(&c.CreatureFamilyAssistanceDelay, key, value)
	case "CreatureFamilyFleeAssistanceRadius":
		return setFloat64(&c.CreatureFamilyFleeAssistanceRadius, key, value)
	case "Guild.AllowMultipleGuildMaster":
		return setBool(&c.AllowMultipleGuildMaster, key, value)
	case "Arena.ArenaSeason.ID":
		return setUint32(&c.ArenaSeasonID, key, value)
	case "Arena.ArenaSeason.InProgress":
		return setBool(&c.ArenaSeasonInProgress, key, value)
	case "Arena.ArenaLoseRatingModifier":
		return setFloat64(&c.ArenaLoseRatingModifier, key, value)
	case "Arena.ArenaWinRatingModifier1":
		return setFloat64(&c.ArenaWinRatingModifier1, key, value)
	case "Arena.ArenaWinRatingModifier2":
		return setFloat64(&c.ArenaWinRatingModifier2, key, value)
	case "Arena.ArenaMatchmakerRatingModifier":
		return setFloat64(&c.ArenaMatchmakerRatingModifier, key, value)
	case "Arena.QueueAnnouncer.Enable":
		return setBool(&c.ArenaQueueAnnouncerEnable, key, value)
	case "Battleground.QueueAnnouncer.Enable":
		return setBool(&c.BattlegroundQueueAnnouncerEnable, key, value)
	case "Battleground.QueueAnnouncer.PlayerOnly":
		return setBool(&c.BattlegroundQueueAnnouncerPlayerOnly, key, value)
	case "Warden.Enabled":
		return setBool(&c.WardenEnabled, key, value)
	case "Warden.NumInjectionChecks":
		return setUint32(&c.WardenNumInjectionChecks, key, value)
	case "Warden.NumLuaSandboxChecks":
		return setUint32(&c.WardenNumLuaSandboxChecks, key, value)
	case "Warden.NumClientModChecks":
		return setUint32(&c.WardenNumClientModChecks, key, value)
	case "Warden.ClientResponseDelay":
		return setUint32(&c.WardenClientResponseDelay, key, value)
	case "Warden.ClientCheckHoldOff":
		return setUint32(&c.WardenClientCheckHoldOff, key, value)
	case "Warden.ClientCheckFailAction":
		return setUint32(&c.WardenClientCheckFailAction, key, value)
	case "Warden.BanDuration":
		return setUint32(&c.WardenBanDuration, key, value)
	case "SocketTimeOutTime":
		return setInt(&c.SocketTimeOutTime, key, value)
	case "SocketTimeOutTimeActive":
		return setInt(&c.SocketTimeOutTimeActive, key, value)
	case "SoloLFG.Enable":
		return setBool(&c.SoloLFGEnable, key, value)
	case "OffhandCheckAtSpellUnlearn":
		return setBool(&c.OffhandCheckAtSpellUnlearn, key, value)
	case "SoloLFG.Announce":
		return setBool(&c.SoloLFGAnnounce, key, value)
	case "DungeonFinder.OptionsMask":
		return setInt(&c.DungeonFinderOptionsMask, key, value)
	case "Quests.IgnoreRaid":
		return setBool(&c.QuestIgnoreRaid, key, value)
	case "CastUnstuck":
		return setBool(&c.CastUnstuck, key, value)
	case "Quests.IgnoreAutoAccept":
		return setBool(&c.QuestIgnoreAutoAccept, key, value)
	case "Quests.IgnoreAutoComplete":
		return setBool(&c.QuestIgnoreAutoComplete, key, value)
	case "Quests.LowLevelHideDiff":
		return setInt(&c.QuestLowLevelHideDiff, key, value)
	case "Quests.HighLevelHideDiff":
		return setInt(&c.QuestHighLevelHideDiff, key, value)
	case "Rate.Quest.Money.Reward":
		return setFloat64(&c.RateQuestMoney, key, value)
	case "Rate.Quest.Money.Max.Level.Reward":
		return setFloat64(&c.RateQuestMoneyMaxLevel, key, value)
	case "Quests.DailyResetTime":
		return setUint32(&c.DailyQuestResetTimeHour, key, value)
	case "NpcBot.Enable":
		return setBool(&c.NPCBots.Enable, key, value)
	case "NpcBot.MaxBots":
		return setUint32(&c.NPCBots.MaxBots, key, value)
	case "NpcBot.MaxBotsPerClass":
		return setUint32(&c.NPCBots.MaxBotsPerClass, key, value)
	case "NpcBot.BaseFollowDistance":
		return setUint32(&c.NPCBots.BaseFollowDistance, key, value)
	case "NpcBot.XpReduction":
		return setUint32(&c.NPCBots.XPReduction, key, value)
	case "NpcBot.HealTargetIconsMask":
		return setUint32(&c.NPCBots.HealTargetIconsMask, key, value)
	case "NpcBot.TankTargetIconMask":
		return setUint32(&c.NPCBots.TankTargetIconMask, key, value)
	case "NpcBot.DPSTargetIconMask":
		return setUint32(&c.NPCBots.DPSTargetIconMask, key, value)
	case "NpcBot.Mult.Damage.Physical":
		return setFloat64(&c.NPCBots.DamagePhysicalMultiplier, key, value)
	case "NpcBot.Mult.Damage.Spell":
		return setFloat64(&c.NPCBots.DamageSpellMultiplier, key, value)
	case "NpcBot.Mult.Healing":
		return setFloat64(&c.NPCBots.HealingMultiplier, key, value)
	case "NpcBot.Enable.Dungeon":
		return setBool(&c.NPCBots.EnableDungeon, key, value)
	case "NpcBot.Enable.Raid":
		return setBool(&c.NPCBots.EnableRaid, key, value)
	case "NpcBot.Enable.BG":
		return setBool(&c.NPCBots.EnableBG, key, value)
	case "NpcBot.Enable.Arena":
		return setBool(&c.NPCBots.EnableArena, key, value)
	case "NpcBot.Enable.DungeonFinder":
		return setBool(&c.NPCBots.EnableDungeonFinder, key, value)
	case "NpcBot.Limit.Dungeon":
		return setBool(&c.NPCBots.LimitDungeon, key, value)
	case "NpcBot.Limit.Raid":
		return setBool(&c.NPCBots.LimitRaid, key, value)
	case "NpcBot.InfoPacketsLimit":
		return setInt32(&c.NPCBots.InfoPacketsLimit, key, value)
	case "NpcBot.Cost":
		return setUint64(&c.NPCBots.Cost, key, value)
	case "NpcBot.UpdateDelay.Base":
		return setUint32(&c.NPCBots.UpdateDelayBase, key, value)
	case "NpcBot.OwnershipExpireTime":
		return setUint32(&c.NPCBots.OwnershipExpireTime, key, value)
	case "NpcBot.PvP":
		return setBool(&c.NPCBots.PvP, key, value)
	case "NpcBot.Movements.InterruptFood":
		return setBool(&c.NPCBots.MovementInterruptFood, key, value)
	case "NpcBot.EquipmentDisplay.Enable":
		return setBool(&c.NPCBots.EquipmentDisplayEnable, key, value)
	case "NpcBot.EquipmentDisplay.ShowCloak":
		return setBool(&c.NPCBots.ShowCloak, key, value)
	case "NpcBot.EquipmentDisplay.ShowHelm":
		return setBool(&c.NPCBots.ShowHelm, key, value)
	case "NpcBot.NewClasses.Blademaster.Enable":
		return setBool(&c.NPCBots.BlademasterEnable, key, value)
	case "NpcBot.NewClasses.ObsidianDestroyer.Enable":
		return setBool(&c.NPCBots.ObsidianDestroyerEnable, key, value)
	case "NpcBot.NewClasses.Archmage.Enable":
		return setBool(&c.NPCBots.ArchmageEnable, key, value)
	case "NpcBot.NewClasses.Dreadlord.Enable":
		return setBool(&c.NPCBots.DreadlordEnable, key, value)
	case "NpcBot.NewClasses.SpellBreaker.Enable":
		return setBool(&c.NPCBots.SpellBreakerEnable, key, value)
	case "NpcBot.NewClasses.DarkRanger.Enable":
		return setBool(&c.NPCBots.DarkRangerEnable, key, value)
	case "NpcBot.Stats.Limits.Enable":
		return setBool(&c.NPCBots.StatsLimitsEnable, key, value)
	case "NpcBot.Stats.Limits.Dodge":
		return setFloat64(&c.NPCBots.StatLimitDodge, key, value)
	case "NpcBot.Stats.Limits.Parry":
		return setFloat64(&c.NPCBots.StatLimitParry, key, value)
	case "NpcBot.Stats.Limits.Block":
		return setFloat64(&c.NPCBots.StatLimitBlock, key, value)
	case "NpcBot.Stats.Limits.Crit":
		return setFloat64(&c.NPCBots.StatLimitCrit, key, value)
	default:
		if known, err := c.setWorld(key, value); known {
			return err
		}
		if name, found := strings.CutPrefix(key, "AuctionHouseBot."); found {
			if known, err := c.AuctionBot.set(name, value); known {
				return err
			}
		}
		c.UnrecognizedKeys = append(c.UnrecognizedKeys, key)
	}
	return nil
}

func setInt(dst *int, key, value string) error {
	n, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("%s must be an integer: %w", key, err)
	}
	*dst = n
	return nil
}

// parseBool accepts the words of StringTo<bool> (StringConvert.h:148-166).
func parseBool(value string) (bool, error) {
	switch strings.ToLower(value) {
	case "1", "y", "on", "yes", "true":
		return true, nil
	case "0", "n", "off", "no", "false":
		return false, nil
	}
	return false, strconv.ErrSyntax
}

func setBool(dst *bool, key, value string) error {
	b, err := parseBool(value)
	if err != nil {
		return fmt.Errorf("%s must be boolean: %w", key, err)
	}
	*dst = b
	return nil
}

// setBoolInverted stores the negation, for config keys whose C++
// default is enabled (vmap.enableLOS/enableHeight): the zero value
// then means enabled, matching a config that never sets the key.
func setBoolInverted(dst *bool, key, value string) error {
	b, err := parseBool(value)
	if err != nil {
		return fmt.Errorf("%s must be boolean: %w", key, err)
	}
	*dst = !b
	return nil
}

func setUint32(dst *uint32, key, value string) error {
	n, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return fmt.Errorf("%s must be an unsigned integer: %w", key, err)
	}
	*dst = uint32(n)
	return nil
}

func setUint64(dst *uint64, key, value string) error {
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return fmt.Errorf("%s must be an unsigned integer: %w", key, err)
	}
	*dst = n
	return nil
}

func setInt32(dst *int32, key, value string) error {
	n, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return fmt.Errorf("%s must be an integer: %w", key, err)
	}
	*dst = int32(n)
	return nil
}

func setFloat64(dst *float64, key, value string) error {
	n, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return fmt.Errorf("%s must be a number: %w", key, err)
	}
	*dst = n
	return nil
}

// clampStartValues applies the World::LoadConfig clamps (World.cpp:842-870,
// 885-958): out-of-range values are reset to sane defaults and the server
// starts, instead of failing validation.
func (c *Config) clampStartValues() {
	// World.cpp:874-878: MaxPlayerLevel above MAX_LEVEL (100) is clamped
	// before the start levels are clamped against it.
	if c.MaxPlayerLevel > 100 {
		c.MaxPlayerLevel = 100
	}
	if c.MinPlayerName < 1 || c.MinPlayerName > 12 {
		c.MinPlayerName = 2
	}
	if c.CharactersPerRealm < 1 || c.CharactersPerRealm > 10 {
		c.CharactersPerRealm = 10
	}
	if c.CharactersPerAccount < c.CharactersPerRealm {
		c.CharactersPerAccount = c.CharactersPerRealm
	}
	if c.DeathKnightsPerRealm > 10 {
		c.DeathKnightsPerRealm = 1
	}
	if c.SkipCinematics > 2 {
		c.SkipCinematics = 0
	}
	if c.StartPlayerLevel < 1 {
		c.StartPlayerLevel = 1
	} else if c.StartPlayerLevel > c.MaxPlayerLevel {
		c.StartPlayerLevel = c.MaxPlayerLevel
	}
	if c.StartDeathKnightPlayerLevel < 1 {
		c.StartDeathKnightPlayerLevel = 55
	} else if c.StartDeathKnightPlayerLevel > c.MaxPlayerLevel {
		c.StartDeathKnightPlayerLevel = c.MaxPlayerLevel
	}
	// MAX_MONEY_AMOUNT is int32 max (Player.cpp:179).
	if c.StartPlayerMoney > 2147483647 {
		c.StartPlayerMoney = 2147483647
	}
	if c.StartHonorPoints > c.MaxHonorPoints {
		c.StartHonorPoints = c.MaxHonorPoints
	}
	if c.StartArenaPoints > c.MaxArenaPoints {
		c.StartArenaPoints = c.MaxArenaPoints
	}
	if c.RecruitAFriendMaxLevel > c.MaxPlayerLevel {
		c.RecruitAFriendMaxLevel = 60
	}
	c.GMStartLevel = min(max(c.GMStartLevel, c.StartPlayerLevel), 100)
	c.MinPetitionSigns = min(c.MinPetitionSigns, 9)
	if c.DailyQuestResetTimeHour > 23 {
		c.DailyQuestResetTimeHour = 3
	}
	if c.CleanOldMailTime > 23 {
		c.CleanOldMailTime = 4
	}
	if c.GuildResetHour > 23 {
		c.GuildResetHour = 6
	}
	// World.cpp:1301-1316: the gray aggro bounds cap at the maximum level and Below never exceeds a set Above.
	c.NoGrayAggroAbove, c.NoGrayAggroBelow = min(c.NoGrayAggroAbove, c.MaxPlayerLevel), min(c.NoGrayAggroBelow, c.MaxPlayerLevel)
	if c.NoGrayAggroAbove > 0 && c.NoGrayAggroAbove < c.NoGrayAggroBelow {
		c.NoGrayAggroBelow = c.NoGrayAggroAbove
	}
}

func (c Config) Validate() error {
	totpKey := strings.TrimSpace(c.TotpMasterSecret)
	if strings.HasPrefix(strings.ToLower(totpKey), "0x") {
		return errors.New("TOTPMasterSecret must be hexadecimal without a 0x prefix")
	}
	if totpKey != "" {
		if len(totpKey)%2 != 0 {
			totpKey = "0" + totpKey
		}
		if _, err := hex.DecodeString(totpKey); err != nil {
			return errors.New("TOTPMasterSecret must be hexadecimal")
		}
	}
	totpOldKey := strings.TrimSpace(c.TotpOldMasterSecret)
	if strings.HasPrefix(strings.ToLower(totpOldKey), "0x") {
		return errors.New("TOTPOldMasterSecret must be hexadecimal without a 0x prefix")
	}
	if totpOldKey != "" {
		if len(totpOldKey)%2 != 0 {
			totpOldKey = "0" + totpOldKey
		}
		if _, err := hex.DecodeString(totpOldKey); err != nil {
			return errors.New("TOTPOldMasterSecret must be hexadecimal")
		}
	}
	if c.Backend != "sqlite" && c.Backend != "mysql" && c.Backend != "mariadb" {
		return errors.New("Database.Backend must be sqlite, mysql, or mariadb")
	}
	if c.RealmServerPort < 1 || c.RealmServerPort > 65535 || c.WorldServerPort < 1 || c.WorldServerPort > 65535 {
		return errors.New("server ports must be between 1 and 65535")
	}
	if c.CharactersPerRealm < 1 || c.CharactersPerRealm > 10 {
		return errors.New("CharactersPerRealm must be between 1 and 10")
	}
	if c.CharactersPerAccount < c.CharactersPerRealm {
		return errors.New("CharactersPerAccount cannot be less than CharactersPerRealm")
	}
	if c.DeathKnightsPerRealm > 10 {
		return errors.New("DeathKnightsPerRealm must be between 0 and 10")
	}
	if c.MinPlayerName < 1 || c.MinPlayerName > 12 {
		return errors.New("MinPlayerName must be between 1 and 12")
	}
	if c.GMStartLevel < 1 || c.GMStartLevel > 100 {
		return errors.New("GM.StartLevel must be between 1 and 100")
	}
	if c.NPCBots.DamagePhysicalMultiplier < 0.1 || c.NPCBots.DamagePhysicalMultiplier > 10 || c.NPCBots.DamageSpellMultiplier < 0.1 || c.NPCBots.DamageSpellMultiplier > 10 || c.NPCBots.HealingMultiplier < 0.1 || c.NPCBots.HealingMultiplier > 10 {
		return errors.New("NpcBot damage and healing multipliers must be between 0.1 and 10")
	}
	return nil
}
