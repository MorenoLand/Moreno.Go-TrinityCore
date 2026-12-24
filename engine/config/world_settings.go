package config

// WorldSettings holds the World::LoadConfigSettings keys (World.cpp:475-1534) kept apart from the main table.
type WorldSettings struct {
	AllowTickets                       bool
	RateDamageFall                     float64
	RateInstanceResetTime              float64
	CleanCharacterDB                   bool
	PersistentCharacterCleanFlags      uint32
	PlayerSaveInterval                 uint32
	RegenHPCannotReachInRaid           bool
	CharterCostArena2v2                uint32
	CharterCostArena3v3                uint32
	CharterCostArena5v5                uint32
	MinDualSpecLevel                   uint32
	InstanceResetTimeHour              uint32
	WeeklyQuestResetWDay               uint32
	GMLowerSecurity                    bool
	ForceShutdownThreshold             uint32
	UptimeUpdateInterval               uint32
	LogDBClearInterval                 uint32
	LogDBClearTime                     uint32
	DisableWaterBreath                 uint32
	CreatureFamilyFleeDelay            uint32
	QuestTracker                       bool
	RandomBGResetHour                  uint32
	CalendarDeleteOldEventsHour        uint32
	DetectPosCollision                 bool
	TalentsInspecting                  uint32
	CorpseDecayNormal                  uint32
	CorpseDecayRare                    uint32
	CorpseDecayElite                   uint32
	CorpseDecayRareElite               uint32
	CorpseDecayWorldBoss               uint32
	DieCommandMode                     bool
	DeclinedNames                      bool
	ArenaAutoDistributePoints          bool
	ArenaAutoDistributeInterval        uint32
	ArenaMaxRatingDifference           uint32
	ArenaRatingDiscardTimer            uint32
	ArenaPreviousOpponentsDiscardTimer uint32
	ArenaRatedUpdateTimer              uint32
	CreatureStopForPlayer              uint32
	GuildEventLogCount                 uint32
	GuildBankEventLogCount             uint32
	CharDeleteKeepDays                 uint32
	VMapIndoorCheck                    bool
	MaxWho                             uint32
	PvPTokenEnable                     bool
	PvPTokenMapType                    uint32
	PvPTokenID                         uint32
	PvPTokenCount                      int32
	EnforceItemAttributes              bool
	InstancesResetAnnounce             bool
	AutoBroadcast                      bool
	AutoBroadcastCenter                uint32
	AutoBroadcastInterval              uint32
	PlayerDumpDisallowPaths            bool
	PlayerDumpDisallowOverwrite        bool
	StatsLimits                        bool
	StatsLimitDodge                    float64
	StatsLimitParry                    float64
	StatsLimitBlock                    float64
	StatsLimitCrit                     float64
	BirthdayTime                       uint32
	CheckGameObjectLoS                 bool
}

func defaultWorldSettings() WorldSettings {
	return WorldSettings{
		AllowTickets: true, RateDamageFall: 1, RateInstanceResetTime: 1, PlayerSaveInterval: 15 * 60 * 1000, RegenHPCannotReachInRaid: true,
		CharterCostArena2v2: 800000, CharterCostArena3v3: 1200000, CharterCostArena5v5: 2000000, MinDualSpecLevel: 40, InstanceResetTimeHour: 4,
		WeeklyQuestResetWDay: 3, ForceShutdownThreshold: 30, UptimeUpdateInterval: 10, LogDBClearInterval: 10, LogDBClearTime: 1209600, DisableWaterBreath: 4,
		CreatureFamilyFleeDelay: 7000, RandomBGResetHour: 6, CalendarDeleteOldEventsHour: 6, DetectPosCollision: true, TalentsInspecting: 1,
		CorpseDecayNormal: 60, CorpseDecayRare: 300, CorpseDecayElite: 300, CorpseDecayRareElite: 300, CorpseDecayWorldBoss: 3600, DieCommandMode: true,
		ArenaAutoDistributeInterval: 7, ArenaMaxRatingDifference: 150, ArenaRatingDiscardTimer: 600000, ArenaPreviousOpponentsDiscardTimer: 120000, ArenaRatedUpdateTimer: 5000,
		CreatureStopForPlayer: 3 * 60 * 1000, GuildEventLogCount: 100, GuildBankEventLogCount: 25, CharDeleteKeepDays: 30,
		VMapIndoorCheck: true, MaxWho: 49, PvPTokenMapType: 4, PvPTokenID: 29434, PvPTokenCount: 1, EnforceItemAttributes: true, AutoBroadcastInterval: 60000,
		PlayerDumpDisallowPaths: true, PlayerDumpDisallowOverwrite: true, StatsLimitDodge: 95, StatsLimitParry: 95, StatsLimitBlock: 95, StatsLimitCrit: 95,
		BirthdayTime: 1222964635, CheckGameObjectLoS: true,
	}
}

// setWorld stores one key and reports whether the key belongs here.
func (w *WorldSettings) setWorld(key, value string) (bool, error) {
	target := map[string]any{
		"AllowTickets": &w.AllowTickets, "Rate.Damage.Fall": &w.RateDamageFall, "Rate.InstanceResetTime": &w.RateInstanceResetTime,
		"CleanCharacterDB": &w.CleanCharacterDB, "PersistentCharacterCleanFlags": &w.PersistentCharacterCleanFlags, "PlayerSaveInterval": &w.PlayerSaveInterval,
		"Creature.RegenHPCannotReachTargetInRaid": &w.RegenHPCannotReachInRaid, "ArenaTeam.CharterCost.2v2": &w.CharterCostArena2v2,
		"ArenaTeam.CharterCost.3v3": &w.CharterCostArena3v3, "ArenaTeam.CharterCost.5v5": &w.CharterCostArena5v5, "MinDualSpecLevel": &w.MinDualSpecLevel,
		"Instance.ResetTimeHour": &w.InstanceResetTimeHour, "Quests.WeeklyResetWDay": &w.WeeklyQuestResetWDay, "GM.LowerSecurity": &w.GMLowerSecurity,
		"GM.ForceShutdownThreshold": &w.ForceShutdownThreshold, "UpdateUptimeInterval": &w.UptimeUpdateInterval, "LogDB.Opt.ClearInterval": &w.LogDBClearInterval,
		"LogDB.Opt.ClearTime": &w.LogDBClearTime, "DisableWaterBreath": &w.DisableWaterBreath, "CreatureFamilyFleeDelay": &w.CreatureFamilyFleeDelay,
		"Quests.EnableQuestTracker": &w.QuestTracker, "Battleground.Random.ResetHour": &w.RandomBGResetHour, "Calendar.DeleteOldEventsHour": &w.CalendarDeleteOldEventsHour,
		"DetectPosCollision": &w.DetectPosCollision, "TalentsInspecting": &w.TalentsInspecting, "Corpse.Decay.NORMAL": &w.CorpseDecayNormal,
		"Corpse.Decay.RARE": &w.CorpseDecayRare, "Corpse.Decay.ELITE": &w.CorpseDecayElite, "Corpse.Decay.RAREELITE": &w.CorpseDecayRareElite,
		"Corpse.Decay.WORLDBOSS": &w.CorpseDecayWorldBoss, "Die.Command.Mode": &w.DieCommandMode, "DeclinedNames": &w.DeclinedNames,
		"Arena.AutoDistributePoints": &w.ArenaAutoDistributePoints, "Arena.AutoDistributeInterval": &w.ArenaAutoDistributeInterval,
		"Arena.MaxRatingDifference": &w.ArenaMaxRatingDifference, "Arena.RatingDiscardTimer": &w.ArenaRatingDiscardTimer, "Arena.PreviousOpponentsDiscardTimer": &w.ArenaPreviousOpponentsDiscardTimer, "Arena.RatedUpdateTimer": &w.ArenaRatedUpdateTimer,
		"Creature.MovingStopTimeForPlayer": &w.CreatureStopForPlayer, "Guild.EventLogRecordsCount": &w.GuildEventLogCount,
		"Guild.BankEventLogRecordsCount": &w.GuildBankEventLogCount, "CharDelete.KeepDays": &w.CharDeleteKeepDays, "vmap.enableIndoorCheck": &w.VMapIndoorCheck,
		"MaxWhoListReturns": &w.MaxWho, "PvPToken.Enable": &w.PvPTokenEnable, "PvPToken.MapAllowType": &w.PvPTokenMapType, "PvPToken.ItemID": &w.PvPTokenID,
		"PvPToken.ItemCount": &w.PvPTokenCount, "DBC.EnforceItemAttributes": &w.EnforceItemAttributes, "InstancesResetAnnounce": &w.InstancesResetAnnounce,
		"AutoBroadcast.On": &w.AutoBroadcast, "AutoBroadcast.Center": &w.AutoBroadcastCenter, "AutoBroadcast.Timer": &w.AutoBroadcastInterval,
		"PlayerDump.DisallowPaths": &w.PlayerDumpDisallowPaths, "PlayerDump.DisallowOverwrite": &w.PlayerDumpDisallowOverwrite, "Stats.Limits.Enable": &w.StatsLimits,
		"Stats.Limits.Dodge": &w.StatsLimitDodge, "Stats.Limits.Parry": &w.StatsLimitParry, "Stats.Limits.Block": &w.StatsLimitBlock, "Stats.Limits.Crit": &w.StatsLimitCrit,
		"BirthdayTime": &w.BirthdayTime, "CheckGameObjectLoS": &w.CheckGameObjectLoS,
	}[key]
	switch dst := target.(type) {
	case *bool:
		return true, setBool(dst, key, value)
	case *uint32:
		return true, setUint32(dst, key, value)
	case *int32:
		return true, setInt32(dst, key, value)
	case *float64:
		return true, setFloat64(dst, key, value)
	}
	return false, nil
}

// clampWorld applies the range rules of World::LoadConfigSettings.
func (w *WorldSettings) clampWorld(realmZone uint32) {
	for _, rule := range []struct {
		value            *uint32
		low, high, reset uint32
	}{{&w.WeeklyQuestResetWDay, 0, 6, 3}, {&w.UptimeUpdateInterval, 1, 1<<31 - 1, 10}, {&w.LogDBClearInterval, 1, 1<<31 - 1, 10}, {&w.RandomBGResetHour, 0, 23, 6}, {&w.CalendarDeleteOldEventsHour, 0, 23, 6}} {
		if *rule.value < rule.low || *rule.value > rule.high {
			*rule.value = rule.reset
		}
	}
	w.GuildEventLogCount, w.GuildBankEventLogCount = min(w.GuildEventLogCount, 100), min(w.GuildBankEventLogCount, 25)
	w.PvPTokenCount = max(w.PvPTokenCount, 1)
	if realmZone == 12 {
		w.DeclinedNames = true
	}
}
