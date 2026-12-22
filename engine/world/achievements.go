package world

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// Achievement system core, mirroring the reference:
//   - AchievementMgr::SendAllAchievementData (login dump: earned list, -1,
//     progress list, -1 via SMSG_ALL_ACHIEVEMENT_DATA)
//   - WorldSession::HandleQueryInspectAchievements -> RespondInspectAchievements
//     (packed target GUID + earned/progress blocks, Achievements of others
//     show only completed achievements)
//   - AchievementMgr::SetCriteriaProgress + CriteriaUpdate wire format
//     (AchievementPackets.cpp): criteria id, packed quantity, packed player
//     GUID, flags, date, elapsed, creation time
//   - AchievementMgr::CompletedCriteriaForAchievement: a criterion completes
//     at progress >= criteria.Quantity (field 4 of Achievement_Criteria.dbc)
//   - AchievementMgr::CompletedAchievement: SMSG_ACHIEVEMENT_EARNED to the
//     player and nearby players, persisted to character_achievement
//
// DBC layouts per DBCStructure.h: Achievement.dbc fields 0/1/2/38/39/41/60/61
// (ID, Faction, InstanceID, Category, Points, Flags, MinimumCriteria,
// SharesCriteria); Achievement_Criteria.dbc fields 0-4 (ID, AchievementID,
// Type, Asset, Quantity), 26-29 (Flags, StartEvent, StartAsset, StartTimer).

// CriteriaTypeCount defines the full range of achievement criteria types (0..123).
const CriteriaTypeCount = 124
const achievementFlagCounter uint32 = 0x00000001
const achievementFlagHidden uint32 = 0x00000002
const achievementFlagSumm uint32 = 0x00000008

// AchievementFlags per DBCEnums.h: only realm-first achievements can be
// realm-completed (AchievementGlobalMgr::LoadCompletedAchievements).
const (
	achievementFlagRealmFirstReach = 0x00000100
	achievementFlagRealmFirstKill  = 0x00000200
)

// Achievement criteria types (0..123) matching TrinityCore 3.3.5 and Achievement_Criteria.dbc.
const (
	criteriaTypeKillCreature            = 0   // ACHIEVEMENT_CRITERIA_TYPE_KILL_CREATURE
	criteriaTypeWinBG                   = 1   // ACHIEVEMENT_CRITERIA_TYPE_WIN_BG
	criteriaTypeUnused2                 = 2   // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_2
	criteriaTypeUnused3                 = 3   // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_3
	criteriaTypeUnused4                 = 4   // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_4
	criteriaTypeReachLevel              = 5   // ACHIEVEMENT_CRITERIA_TYPE_REACH_LEVEL
	criteriaTypeUnused6                 = 6   // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_6
	criteriaTypeReachSkillLevel         = 7   // ACHIEVEMENT_CRITERIA_TYPE_REACH_SKILL_LEVEL
	criteriaTypeCompleteAchievement     = 8   // ACHIEVEMENT_CRITERIA_TYPE_COMPLETE_ACHIEVEMENT
	criteriaTypeQuestCount              = 9   // ACHIEVEMENT_CRITERIA_TYPE_COMPLETE_QUEST_COUNT
	criteriaTypeCompleteDailyQuestDaily = 10  // ACHIEVEMENT_CRITERIA_TYPE_COMPLETE_DAILY_QUEST_DAILY
	criteriaTypeCompleteQuestsInZone    = 11  // ACHIEVEMENT_CRITERIA_TYPE_COMPLETE_QUESTS_IN_ZONE
	criteriaTypeUnused12                = 12  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_12
	criteriaTypeDamageDone              = 13  // ACHIEVEMENT_CRITERIA_TYPE_DAMAGE_DONE
	criteriaTypeCompleteDailyQuest      = 14  // ACHIEVEMENT_CRITERIA_TYPE_COMPLETE_DAILY_QUEST
	criteriaTypeCompleteBattleground    = 15  // ACHIEVEMENT_CRITERIA_TYPE_COMPLETE_BATTLEGROUND
	criteriaTypeDeathAtMap              = 16  // ACHIEVEMENT_CRITERIA_TYPE_DEATH_AT_MAP
	criteriaTypeDeath                   = 17  // ACHIEVEMENT_CRITERIA_TYPE_DEATH
	criteriaTypeDeathInDungeon          = 18  // ACHIEVEMENT_CRITERIA_TYPE_DEATH_IN_DUNGEON
	criteriaTypeCompleteRaid            = 19  // ACHIEVEMENT_CRITERIA_TYPE_COMPLETE_RAID
	criteriaTypeKilledByCreature        = 20  // ACHIEVEMENT_CRITERIA_TYPE_KILLED_BY_CREATURE
	criteriaTypeUnused21                = 21  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_21
	criteriaTypeUnused22                = 22  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_22
	criteriaTypeKilledByPlayer          = 23  // ACHIEVEMENT_CRITERIA_TYPE_KILLED_BY_PLAYER
	criteriaTypeFallWithoutDying        = 24  // ACHIEVEMENT_CRITERIA_TYPE_FALL_WITHOUT_DYING
	criteriaTypeUnused25                = 25  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_25
	criteriaTypeDeathsFrom              = 26  // ACHIEVEMENT_CRITERIA_TYPE_DEATHS_FROM
	criteriaTypeCompleteQuest           = 27  // ACHIEVEMENT_CRITERIA_TYPE_COMPLETE_QUEST
	criteriaTypeBeSpellTarget           = 28  // ACHIEVEMENT_CRITERIA_TYPE_BE_SPELL_TARGET
	criteriaTypeCastSpell               = 29  // ACHIEVEMENT_CRITERIA_TYPE_CAST_SPELL
	criteriaTypeBGObjective             = 30  // ACHIEVEMENT_CRITERIA_TYPE_BG_OBJECTIVE_CAPTURE
	criteriaTypeHKAtArea                = 31  // ACHIEVEMENT_CRITERIA_TYPE_HONORABLE_KILL_AT_AREA
	criteriaTypeWinArena                = 32  // ACHIEVEMENT_CRITERIA_TYPE_WIN_ARENA
	criteriaTypePlayArena               = 33  // ACHIEVEMENT_CRITERIA_TYPE_PLAY_ARENA
	criteriaTypeLearnSpell              = 34  // ACHIEVEMENT_CRITERIA_TYPE_LEARN_SPELL
	criteriaTypeHonorableKill           = 35  // ACHIEVEMENT_CRITERIA_TYPE_HONORABLE_KILL
	criteriaTypeOwnItem                 = 36  // ACHIEVEMENT_CRITERIA_TYPE_OWN_ITEM
	criteriaTypeWinRatedArena           = 37  // ACHIEVEMENT_CRITERIA_TYPE_WIN_RATED_ARENA
	criteriaTypeHighestTeamRating       = 38  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_TEAM_RATING
	criteriaTypeHighestPersonalRating   = 39  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_PERSONAL_RATING
	criteriaTypeLearnSkillLevel         = 40  // ACHIEVEMENT_CRITERIA_TYPE_LEARN_SKILL_LEVEL
	criteriaTypeUseItem                 = 41  // ACHIEVEMENT_CRITERIA_TYPE_USE_ITEM
	criteriaTypeLootItem                = 42  // ACHIEVEMENT_CRITERIA_TYPE_LOOT_ITEM
	criteriaTypeExplore                 = 43  // ACHIEVEMENT_CRITERIA_TYPE_EXPLORE_AREA
	criteriaTypeOwnRank                 = 44  // ACHIEVEMENT_CRITERIA_TYPE_OWN_RANK
	criteriaTypeBuyBankSlot             = 45  // ACHIEVEMENT_CRITERIA_TYPE_BUY_BANK_SLOT
	criteriaTypeGainReputation          = 46  // ACHIEVEMENT_CRITERIA_TYPE_GAIN_REPUTATION
	criteriaTypeExaltedRep              = 47  // ACHIEVEMENT_CRITERIA_TYPE_GAIN_EXALTED_REPUTATION
	criteriaTypeVisitBarberShop         = 48  // ACHIEVEMENT_CRITERIA_TYPE_VISIT_BARBER_SHOP
	criteriaTypeEquipEpicItem           = 49  // ACHIEVEMENT_CRITERIA_TYPE_EQUIP_EPIC_ITEM
	criteriaTypeRollNeed                = 50  // ACHIEVEMENT_CRITERIA_TYPE_ROLL_NEED_ON_LOOT
	criteriaTypeRollGreed               = 51  // ACHIEVEMENT_CRITERIA_TYPE_ROLL_GREED_ON_LOOT
	criteriaTypeHKClass                 = 52  // ACHIEVEMENT_CRITERIA_TYPE_HK_CLASS
	criteriaTypeHKRace                  = 53  // ACHIEVEMENT_CRITERIA_TYPE_HK_RACE
	criteriaTypeDoEmote                 = 54  // ACHIEVEMENT_CRITERIA_TYPE_DO_EMOTE
	criteriaTypeHealingDone             = 55  // ACHIEVEMENT_CRITERIA_TYPE_HEALING_DONE
	criteriaTypeGetKillingBlows         = 56  // ACHIEVEMENT_CRITERIA_TYPE_GET_KILLING_BLOWS
	criteriaTypeEquipItem               = 57  // ACHIEVEMENT_CRITERIA_TYPE_EQUIP_ITEM
	criteriaTypeUnused58                = 58  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_58
	criteriaTypeMoneyFromVendor         = 59  // ACHIEVEMENT_CRITERIA_TYPE_MONEY_FROM_VENDORS
	criteriaTypeGoldSpentForTalents     = 60  // ACHIEVEMENT_CRITERIA_TYPE_GOLD_SPENT_FOR_TALENTS
	criteriaTypeTalentResets            = 61  // ACHIEVEMENT_CRITERIA_TYPE_NUMBER_OF_TALENT_RESETS
	criteriaTypeMoneyFromQuest          = 62  // ACHIEVEMENT_CRITERIA_TYPE_MONEY_FROM_QUEST_REWARD
	criteriaTypeGoldSpentTravel         = 63  // ACHIEVEMENT_CRITERIA_TYPE_GOLD_SPENT_FOR_TRAVELLING
	criteriaTypeUnused64                = 64  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_64
	criteriaTypeGoldSpentAtBarber       = 65  // ACHIEVEMENT_CRITERIA_TYPE_GOLD_SPENT_AT_BARBER
	criteriaTypeGoldSpentForMail        = 66  // ACHIEVEMENT_CRITERIA_TYPE_GOLD_SPENT_FOR_MAIL
	criteriaTypeLootMoney               = 67  // ACHIEVEMENT_CRITERIA_TYPE_LOOT_MONEY
	criteriaTypeUseGameObject           = 68  // ACHIEVEMENT_CRITERIA_TYPE_USE_GAMEOBJECT
	criteriaTypeBeSpellTarget2          = 69  // ACHIEVEMENT_CRITERIA_TYPE_BE_SPELL_TARGET2
	criteriaTypeSpecialPvPKill          = 70  // ACHIEVEMENT_CRITERIA_TYPE_SPECIAL_PVP_KILL
	criteriaTypeUnused71                = 71  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_71
	criteriaTypeFishInGameObject        = 72  // ACHIEVEMENT_CRITERIA_TYPE_FISH_IN_GAMEOBJECT
	criteriaTypeMalGanisDefeated        = 73  // ACHIEVEMENT_CRITERIA_TYPE_MAL_GANIS_DEFEATED
	criteriaTypeOnLogin                 = 74  // ACHIEVEMENT_CRITERIA_TYPE_ON_LOGIN
	criteriaTypeLearnSkillLineSpells    = 75  // ACHIEVEMENT_CRITERIA_TYPE_LEARN_SKILLLINE_SPELLS
	criteriaTypeWinDuel                 = 76  // ACHIEVEMENT_CRITERIA_TYPE_WIN_DUEL
	criteriaTypeLoseDuel                = 77  // ACHIEVEMENT_CRITERIA_TYPE_LOSE_DUEL
	criteriaTypeKillCreatureType        = 78  // ACHIEVEMENT_CRITERIA_TYPE_KILL_CREATURE_TYPE
	criteriaTypeUnused79                = 79  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_79
	criteriaTypeGoldEarnedAuctions      = 80  // ACHIEVEMENT_CRITERIA_TYPE_GOLD_EARNED_BY_AUCTIONS
	criteriaTypeUnused81                = 81  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_81
	criteriaTypeCreateAuction           = 82  // ACHIEVEMENT_CRITERIA_TYPE_CREATE_AUCTION
	criteriaTypeHighestAuctionBid       = 83  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_AUCTION_BID
	criteriaTypeWonAuctions             = 84  // ACHIEVEMENT_CRITERIA_TYPE_WON_AUCTIONS
	criteriaTypeHighestAuctionSold      = 85  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_AUCTION_SOLD
	criteriaTypeHighestGoldValue        = 86  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_GOLD_VALUE_OWNED
	criteriaTypeReveredRep              = 87  // ACHIEVEMENT_CRITERIA_TYPE_GAIN_REVERED_REPUTATION
	criteriaTypeHonoredRep              = 88  // ACHIEVEMENT_CRITERIA_TYPE_GAIN_HONORED_REPUTATION
	criteriaTypeKnownFactions           = 89  // ACHIEVEMENT_CRITERIA_TYPE_KNOWN_FACTIONS
	criteriaTypeLootEpicItem            = 90  // ACHIEVEMENT_CRITERIA_TYPE_LOOT_EPIC_ITEM
	criteriaTypeReceiveEpicItem         = 91  // ACHIEVEMENT_CRITERIA_TYPE_RECEIVE_EPIC_ITEM
	criteriaTypeUnused92                = 92  // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_92
	criteriaTypeRollNeedCount           = 93  // ACHIEVEMENT_CRITERIA_TYPE_ROLL_NEED
	criteriaTypeRollGreedCount          = 94  // ACHIEVEMENT_CRITERIA_TYPE_ROLL_GREED
	criteriaTypeHighestHealth           = 95  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_HEALTH
	criteriaTypeHighestPower            = 96  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_POWER
	criteriaTypeHighestStat             = 97  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_STAT
	criteriaTypeHighestSpellpower       = 98  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_SPELLPOWER
	criteriaTypeHighestArmor            = 99  // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_ARMOR
	criteriaTypeHighestRating           = 100 // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_RATING
	criteriaTypeHighestHitDealt         = 101 // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_HIT_DEALT
	criteriaTypeHighestHitReceived      = 102 // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_HIT_RECEIVED
	criteriaTypeTotalDamageReceived     = 103 // ACHIEVEMENT_CRITERIA_TYPE_TOTAL_DAMAGE_RECEIVED
	criteriaTypeHighestHealCasted       = 104 // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_HEAL_CAST
	criteriaTypeTotalHealingReceived    = 105 // ACHIEVEMENT_CRITERIA_TYPE_TOTAL_HEALING_RECEIVED
	criteriaTypeHighestHealingRecv      = 106 // ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_HEALING_RECEIVED
	criteriaTypeQuestAbandoned          = 107 // ACHIEVEMENT_CRITERIA_TYPE_QUEST_ABANDONED
	criteriaTypeFlightPathsTaken        = 108 // ACHIEVEMENT_CRITERIA_TYPE_FLIGHT_PATHS_TAKEN
	criteriaTypeLootType                = 109 // ACHIEVEMENT_CRITERIA_TYPE_LOOT_TYPE
	criteriaTypeCastSpell2              = 110 // ACHIEVEMENT_CRITERIA_TYPE_CAST_SPELL2
	criteriaTypeUnused111               = 111 // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_111
	criteriaTypeLearnSkillLine          = 112 // ACHIEVEMENT_CRITERIA_TYPE_LEARN_SKILL_LINE
	criteriaTypeEarnHonorableKill       = 113 // ACHIEVEMENT_CRITERIA_TYPE_EARN_HONORABLE_KILL
	criteriaTypeAcceptedSummonings      = 114 // ACHIEVEMENT_CRITERIA_TYPE_ACCEPTED_SUMMONINGS
	criteriaTypeEarnAchievementPoints   = 115 // ACHIEVEMENT_CRITERIA_TYPE_EARN_ACHIEVEMENT_POINTS
	criteriaTypeUnused116               = 116 // ACHIEVEMENT_CRITERIA_TYPE_UNUSED_116
	criteriaTypeRollDisenchant          = 117 // ACHIEVEMENT_CRITERIA_TYPE_ROLL_DISENCHANT
	criteriaTypeLFGAnyRole              = 118 // ACHIEVEMENT_CRITERIA_TYPE_LFG_ANY_ROLE
	criteriaTypeUseLFDToGroup           = 119 // ACHIEVEMENT_CRITERIA_TYPE_USE_LFD_TO_GROUP_WITH_PLAYERS
	criteriaTypeLFGVoteKick             = 120 // ACHIEVEMENT_CRITERIA_TYPE_LFG_VOTE_KICK
	criteriaTypeLFGDungeonReward        = 121 // ACHIEVEMENT_CRITERIA_TYPE_LFG_DUNGEON_REWARD
	criteriaTypeLFGCompletion           = 122 // ACHIEVEMENT_CRITERIA_TYPE_LFG_COMPLETION
	criteriaTypeLFGAbandon              = 123 // ACHIEVEMENT_CRITERIA_TYPE_LFG_ABANDON
)

var criteriaTypeNames = [CriteriaTypeCount]string{
	criteriaTypeKillCreature:            "KillCreature",
	criteriaTypeWinBG:                   "WinBG",
	criteriaTypeUnused2:                 "Unused2",
	criteriaTypeUnused3:                 "Unused3",
	criteriaTypeUnused4:                 "Unused4",
	criteriaTypeReachLevel:              "ReachLevel",
	criteriaTypeUnused6:                 "Unused6",
	criteriaTypeReachSkillLevel:         "ReachSkillLevel",
	criteriaTypeCompleteAchievement:     "CompleteAchievement",
	criteriaTypeQuestCount:              "QuestCount",
	criteriaTypeCompleteDailyQuestDaily: "CompleteDailyQuestDaily",
	criteriaTypeCompleteQuestsInZone:    "CompleteQuestsInZone",
	criteriaTypeUnused12:                "Unused12",
	criteriaTypeDamageDone:              "DamageDone",
	criteriaTypeCompleteDailyQuest:      "CompleteDailyQuest",
	criteriaTypeCompleteBattleground:    "CompleteBattleground",
	criteriaTypeDeathAtMap:              "DeathAtMap",
	criteriaTypeDeath:                   "Death",
	criteriaTypeDeathInDungeon:          "DeathInDungeon",
	criteriaTypeCompleteRaid:            "CompleteRaid",
	criteriaTypeKilledByCreature:        "KilledByCreature",
	criteriaTypeUnused21:                "Unused21",
	criteriaTypeUnused22:                "Unused22",
	criteriaTypeKilledByPlayer:          "KilledByPlayer",
	criteriaTypeFallWithoutDying:        "FallWithoutDying",
	criteriaTypeUnused25:                "Unused25",
	criteriaTypeDeathsFrom:              "DeathsFrom",
	criteriaTypeCompleteQuest:           "CompleteQuest",
	criteriaTypeBeSpellTarget:           "BeSpellTarget",
	criteriaTypeCastSpell:               "CastSpell",
	criteriaTypeBGObjective:             "BGObjective",
	criteriaTypeHKAtArea:                "HKAtArea",
	criteriaTypeWinArena:                "WinArena",
	criteriaTypePlayArena:               "PlayArena",
	criteriaTypeLearnSpell:              "LearnSpell",
	criteriaTypeHonorableKill:           "HonorableKill",
	criteriaTypeOwnItem:                 "OwnItem",
	criteriaTypeWinRatedArena:           "WinRatedArena",
	criteriaTypeHighestTeamRating:       "HighestTeamRating",
	criteriaTypeHighestPersonalRating:   "HighestPersonalRating",
	criteriaTypeLearnSkillLevel:         "LearnSkillLevel",
	criteriaTypeUseItem:                 "UseItem",
	criteriaTypeLootItem:                "LootItem",
	criteriaTypeExplore:                 "Explore",
	criteriaTypeOwnRank:                 "OwnRank",
	criteriaTypeBuyBankSlot:             "BuyBankSlot",
	criteriaTypeGainReputation:          "GainReputation",
	criteriaTypeExaltedRep:              "ExaltedRep",
	criteriaTypeVisitBarberShop:         "VisitBarberShop",
	criteriaTypeEquipEpicItem:           "EquipEpicItem",
	criteriaTypeRollNeed:                "RollNeed",
	criteriaTypeRollGreed:               "RollGreed",
	criteriaTypeHKClass:                 "HKClass",
	criteriaTypeHKRace:                  "HKRace",
	criteriaTypeDoEmote:                 "DoEmote",
	criteriaTypeHealingDone:             "HealingDone",
	criteriaTypeGetKillingBlows:         "GetKillingBlows",
	criteriaTypeEquipItem:               "EquipItem",
	criteriaTypeUnused58:                "Unused58",
	criteriaTypeMoneyFromVendor:         "MoneyFromVendor",
	criteriaTypeGoldSpentForTalents:     "GoldSpentForTalents",
	criteriaTypeTalentResets:            "TalentResets",
	criteriaTypeMoneyFromQuest:          "MoneyFromQuest",
	criteriaTypeGoldSpentTravel:         "GoldSpentTravel",
	criteriaTypeUnused64:                "Unused64",
	criteriaTypeGoldSpentAtBarber:       "GoldSpentAtBarber",
	criteriaTypeGoldSpentForMail:        "GoldSpentForMail",
	criteriaTypeLootMoney:               "LootMoney",
	criteriaTypeUseGameObject:           "UseGameObject",
	criteriaTypeBeSpellTarget2:          "BeSpellTarget2",
	criteriaTypeSpecialPvPKill:          "SpecialPvPKill",
	criteriaTypeUnused71:                "Unused71",
	criteriaTypeFishInGameObject:        "FishInGameObject",
	criteriaTypeMalGanisDefeated:        "MalGanisDefeated",
	criteriaTypeOnLogin:                 "OnLogin",
	criteriaTypeLearnSkillLineSpells:    "LearnSkillLineSpells",
	criteriaTypeWinDuel:                 "WinDuel",
	criteriaTypeLoseDuel:                "LoseDuel",
	criteriaTypeKillCreatureType:        "KillCreatureType",
	criteriaTypeUnused79:                "Unused79",
	criteriaTypeGoldEarnedAuctions:      "GoldEarnedAuctions",
	criteriaTypeUnused81:                "Unused81",
	criteriaTypeCreateAuction:           "CreateAuction",
	criteriaTypeHighestAuctionBid:       "HighestAuctionBid",
	criteriaTypeWonAuctions:             "WonAuctions",
	criteriaTypeHighestAuctionSold:      "HighestAuctionSold",
	criteriaTypeHighestGoldValue:        "HighestGoldValue",
	criteriaTypeReveredRep:              "ReveredRep",
	criteriaTypeHonoredRep:              "HonoredRep",
	criteriaTypeKnownFactions:           "KnownFactions",
	criteriaTypeLootEpicItem:            "LootEpicItem",
	criteriaTypeReceiveEpicItem:         "ReceiveEpicItem",
	criteriaTypeUnused92:                "Unused92",
	criteriaTypeRollNeedCount:           "RollNeedCount",
	criteriaTypeRollGreedCount:          "RollGreedCount",
	criteriaTypeHighestHealth:           "HighestHealth",
	criteriaTypeHighestPower:            "HighestPower",
	criteriaTypeHighestStat:             "HighestStat",
	criteriaTypeHighestSpellpower:       "HighestSpellpower",
	criteriaTypeHighestArmor:            "HighestArmor",
	criteriaTypeHighestRating:           "HighestRating",
	criteriaTypeHighestHitDealt:         "HighestHitDealt",
	criteriaTypeHighestHitReceived:      "HighestHitReceived",
	criteriaTypeTotalDamageReceived:     "TotalDamageReceived",
	criteriaTypeHighestHealCasted:       "HighestHealCasted",
	criteriaTypeTotalHealingReceived:    "TotalHealingReceived",
	criteriaTypeHighestHealingRecv:      "HighestHealingRecv",
	criteriaTypeQuestAbandoned:          "QuestAbandoned",
	criteriaTypeFlightPathsTaken:        "FlightPathsTaken",
	criteriaTypeLootType:                "LootType",
	criteriaTypeCastSpell2:              "CastSpell2",
	criteriaTypeUnused111:               "Unused111",
	criteriaTypeLearnSkillLine:          "LearnSkillLine",
	criteriaTypeEarnHonorableKill:       "EarnHonorableKill",
	criteriaTypeAcceptedSummonings:      "AcceptedSummonings",
	criteriaTypeEarnAchievementPoints:   "EarnAchievementPoints",
	criteriaTypeUnused116:               "Unused116",
	criteriaTypeRollDisenchant:          "RollDisenchant",
	criteriaTypeLFGAnyRole:              "LFGAnyRole",
	criteriaTypeUseLFDToGroup:           "UseLFDToGroup",
	criteriaTypeLFGVoteKick:             "LFGVoteKick",
	criteriaTypeLFGDungeonReward:        "LFGDungeonReward",
	criteriaTypeLFGCompletion:           "LFGCompletion",
	criteriaTypeLFGAbandon:              "LFGAbandon",
}

// CriteriaCondition constants matching DBCEnums.h:96-108.
const (
	criteriaConditionNone       = 0
	criteriaConditionNoDeath    = 1 // reset progress on death
	criteriaConditionUnk2       = 2
	criteriaConditionBGMap      = 3 // requires specific map
	criteriaConditionNoLose     = 4 // reset progress on arena loss
	criteriaConditionNoSpellHit = 9
	criteriaConditionNotInGroup = 10 // requires player not to be in group
	criteriaConditionMax        = 14
)

// CriteriaDataType constants matching AchievementMgr.h:49-80 (achievement_criteria_data table).
const (
	criteriaDataTypeNone              = 0
	criteriaDataTypeTCreature         = 1
	criteriaDataTypeTPlayerClassRace  = 2
	criteriaDataTypeTPlayerLessHealth = 3
	criteriaDataTypeTPlayerDead       = 4
	criteriaDataTypeSAura             = 5
	criteriaDataTypeSArea             = 6
	criteriaDataTypeTAura             = 7
	criteriaDataTypeValue             = 8
	criteriaDataTypeTLevel            = 9
	criteriaDataTypeTGender           = 10
	criteriaDataTypeScript            = 11
	criteriaDataTypeMapDifficulty     = 12
	criteriaDataTypeMapPlayerCount    = 13
	criteriaDataTypeTTeam             = 14
	criteriaDataTypeSDrunk            = 15
	criteriaDataTypeHoliday           = 16
	criteriaDataTypeBGLossTeamScore   = 17
	criteriaDataTypeInstanceScript    = 18
	criteriaDataTypeSEquippedItem     = 19
	criteriaDataTypeMapID             = 20
	criteriaDataTypeSPlayerClassRace  = 21
	criteriaDataTypeNthBirthday       = 22
	criteriaDataTypeSKnownTitle       = 23
	criteriaDataTypeSItemQuality      = 25
)

// CriteriaTypeName returns the canonical name for an achievement criteria type.
func CriteriaTypeName(cType uint32) string {
	if cType < CriteriaTypeCount {
		return criteriaTypeNames[cType]
	}
	return fmt.Sprintf("UnknownCriteriaType(%d)", cType)
}

type achievementEntry struct {
	ID              uint32
	Faction         int32 // -1 any, 0 horde, 1 alliance
	InstanceID      int32 // DBC field 2, -1 = none (map gate from CanUpdateCriteria)
	Category        uint32
	Points          uint32
	Flags           uint32
	MinimumCriteria uint32
	SharesCriteria  uint32 // DBC field 61, referenced achievement for criteria counting
	Title           string // DBC field 4, default locale (hyperlink text validator)
}

type achievementCriteriaEntry struct {
	ID            uint32
	AchievementID uint32
	Type          uint32
	Asset         uint32
	Quantity      uint32 // required count
	ReqType1      uint32 // AdditionalRequirements[0].Type (DBC field 5)
	ReqAsset1     uint32 // AdditionalRequirements[0].Asset (DBC field 6)
	ReqType2      uint32 // AdditionalRequirements[1].Type (DBC field 7)
	ReqAsset2     uint32 // AdditionalRequirements[1].Asset (DBC field 8)
	StartEvent    uint32 // AchievementCriteriaTimedTypes (DBC field 27)
	StartAsset    uint32 // DBC field 28
	StartTimer    uint32 // seconds (DBC field 29)
}

type criteriaDataEntry struct {
	Type       uint32
	Value1     uint32
	Value2     uint32
	ScriptName string
}

type criteriaProgressState struct {
	CriteriaID uint32
	Counter    uint32
	Date       uint32
}

type achievementRuntime struct {
	mu            sync.RWMutex
	byTypeAsset   map[uint64][]achievementCriteriaEntry // key: type<<32 | asset
	byTimedEvent  map[uint64][]achievementCriteriaEntry // key: startEvent<<32 | startAsset
	byType        map[uint32][]achievementCriteriaEntry
	byCondition   map[uint32][]achievementCriteriaEntry // key: condition type
	criteriaData  map[uint32][]criteriaDataEntry        // key: criteria_id
	exploreByZone map[uint32][]uint32                   // zone id -> criteria ids (type 43)
	byID          map[uint32]achievementCriteriaEntry
	byAchieve     map[uint32][]achievementCriteriaEntry
	byReferenced  map[uint32][]uint32 // referenced achievement ID -> parent achievement IDs (m_AchievementListByReferencedId)
	achieveByID   map[uint32]achievementEntry
	loaded        bool
}

var achievementIndex = &achievementRuntime{
	byTypeAsset:   make(map[uint64][]achievementCriteriaEntry),
	byTimedEvent:  make(map[uint64][]achievementCriteriaEntry),
	byType:        make(map[uint32][]achievementCriteriaEntry),
	byCondition:   make(map[uint32][]achievementCriteriaEntry),
	criteriaData:  make(map[uint32][]criteriaDataEntry),
	exploreByZone: make(map[uint32][]uint32),
	byID:          make(map[uint32]achievementCriteriaEntry),
	byAchieve:     make(map[uint32][]achievementCriteriaEntry),
	byReferenced:  make(map[uint32][]uint32),
	achieveByID:   make(map[uint32]achievementEntry),
}

func typeAssetKey(criterionType, asset uint32) uint64 {
	return uint64(criterionType)<<32 | uint64(asset)
}

// criteriaStoredByMiscValue mirrors IsAchievementCriteriaTypeStoredByMiscValue
// (AchievementMgr.cpp:2223-2262): for these types GetAchievementCriteriaByType
// returns only the miscValue-keyed list when miscValue is nonzero, excluding
// the asset-0 criteria the dispatcher would otherwise union in.
func criteriaStoredByMiscValue(criterionType uint32) bool {
	switch criterionType {
	case criteriaTypeKillCreature, criteriaTypeWinBG, criteriaTypeReachSkillLevel,
		criteriaTypeCompleteAchievement, criteriaTypeQuestCount,
		criteriaTypeCompleteQuestsInZone, criteriaTypeCompleteBattleground,
		criteriaTypeKilledByCreature, criteriaTypeCompleteQuest,
		criteriaTypeBeSpellTarget, criteriaTypeCastSpell, criteriaTypeBGObjective,
		criteriaTypeHKAtArea, criteriaTypeLearnSpell, criteriaTypeOwnItem,
		criteriaTypeLearnSkillLevel, criteriaTypeUseItem, criteriaTypeLootItem,
		criteriaTypeExplore, criteriaTypeGainReputation, criteriaTypeEquipEpicItem,
		criteriaTypeHKClass, criteriaTypeHKRace, criteriaTypeDoEmote,
		criteriaTypeEquipItem, criteriaTypeUseGameObject, criteriaTypeBeSpellTarget2,
		criteriaTypeFishInGameObject, criteriaTypeLearnSkillLineSpells,
		criteriaTypeLootType, criteriaTypeCastSpell2, criteriaTypeLearnSkillLine:
		return true
	}
	return false
}

// criteriaValueCanRegress lists the state-derived types whose live value can
// drop, so PROGRESS_SET in C++ lowers them (AchievementMgr.cpp:894-976):
// reputation standings and counts, skill values and levels. Highest-style
// values (ratings, gold, points) and monotonic counts keep the never-regress
// guard in setAchievementCriteria, matching C++ PROGRESS_HIGHEST.
func criteriaValueCanRegress(criterionType uint32) bool {
	switch criterionType {
	case criteriaTypeReachLevel, criteriaTypeReachSkillLevel,
		criteriaTypeLearnSkillLevel, criteriaTypeGainReputation,
		criteriaTypeExaltedRep, criteriaTypeReveredRep, criteriaTypeHonoredRep,
		criteriaTypeKnownFactions:
		return true
	}
	return false
}

// loadAchievementIndex builds the criteria/achievement index from the DBC
// stores and database once per process.
func (s *Server) loadAchievementIndex() {
	achievementIndex.mu.Lock()
	defer achievementIndex.mu.Unlock()
	if achievementIndex.loaded {
		return
	}
	if s.Data != nil {
		if file, err := s.Data.File("Achievement_Criteria"); err == nil {
			for i := 0; i < file.Records(); i++ {
				record, err := file.Record(i)
				if err != nil {
					continue
				}
				id, err := record.Uint32(0)
				if err != nil {
					continue
				}
				achievementID, err := record.Uint32(1)
				if err != nil {
					continue
				}
				criterionType, err := record.Uint32(2)
				if err != nil {
					continue
				}
				asset, err := record.Uint32(3)
				if err != nil {
					continue
				}
				quantity, err := record.Uint32(4)
				if err != nil {
					continue
				}
				reqType1, _ := record.Uint32(5)
				reqAsset1, _ := record.Uint32(6)
				reqType2, _ := record.Uint32(7)
				reqAsset2, _ := record.Uint32(8)
				startEvent, _ := record.Uint32(27)
				startAsset, _ := record.Uint32(28)
				startTimer, _ := record.Uint32(29)
				entry := achievementCriteriaEntry{
					ID:            id,
					AchievementID: achievementID,
					Type:          criterionType,
					Asset:         asset,
					Quantity:      quantity,
					ReqType1:      reqType1,
					ReqAsset1:     reqAsset1,
					ReqType2:      reqType2,
					ReqAsset2:     reqAsset2,
					StartEvent:    startEvent,
					StartAsset:    startAsset,
					StartTimer:    startTimer,
				}
				key := typeAssetKey(criterionType, asset)
				achievementIndex.byTypeAsset[key] = append(achievementIndex.byTypeAsset[key], entry)
				achievementIndex.byType[criterionType] = append(achievementIndex.byType[criterionType], entry)
				if reqType1 != 0 {
					achievementIndex.byCondition[reqType1] = append(achievementIndex.byCondition[reqType1], entry)
				}
				if reqType2 != 0 && (reqType2 != reqType1 || reqAsset2 != reqAsset1) {
					achievementIndex.byCondition[reqType2] = append(achievementIndex.byCondition[reqType2], entry)
				}
				if startEvent != 0 {
					timedKey := typeAssetKey(startEvent, startAsset)
					achievementIndex.byTimedEvent[timedKey] = append(achievementIndex.byTimedEvent[timedKey], entry)
				}
				achievementIndex.byID[id] = entry
				achievementIndex.byAchieve[achievementID] = append(achievementIndex.byAchieve[achievementID], entry)
			}
			for _, entry := range achievementIndex.byType[criteriaTypeExplore] {
				areas, found, err := s.Data.WorldMapOverlayAreas(entry.Asset)
				if err != nil || !found {
					continue
				}
				for _, area := range areas {
					if area != 0 {
						achievementIndex.exploreByZone[area] = append(achievementIndex.exploreByZone[area], entry.ID)
					}
				}
			}
		}
		if af, err := s.Data.File("Achievement"); err == nil {
			for i := 0; i < af.Records(); i++ {
				record, err := af.Record(i)
				if err != nil {
					continue
				}
				id, err := record.Uint32(0)
				if err != nil {
					continue
				}
				faction, _ := record.Int32(1)
				instanceID, _ := record.Int32(2)
				title, _ := record.String(4)
				category, _ := record.Uint32(38)
				points, _ := record.Uint32(39)
				flags, _ := record.Uint32(41)
				minimum, _ := record.Uint32(60)
				shares, _ := record.Uint32(61)
				achievementIndex.achieveByID[id] = achievementEntry{ID: id, Faction: faction, InstanceID: instanceID, Title: title, Category: category, Points: points, Flags: flags, MinimumCriteria: minimum, SharesCriteria: shares}
				if shares != 0 {
					achievementIndex.byReferenced[shares] = append(achievementIndex.byReferenced[shares], id)
				}
			}
		}
	}
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		if rows, err := s.WorldStore.DB.Query("SELECT criteria_id, type, value1, value2, ScriptName FROM achievement_criteria_data"); err == nil {
			for rows.Next() {
				var cid, ctype, v1, v2 uint32
				var script string
				if rows.Scan(&cid, &ctype, &v1, &v2, &script) == nil {
					achievementIndex.criteriaData[cid] = append(achievementIndex.criteriaData[cid], criteriaDataEntry{
						Type:       ctype,
						Value1:     v1,
						Value2:     v2,
						ScriptName: script,
					})
				}
			}
			rows.Close()
		}
	}
	achievementIndex.loaded = true
}

// loadAchievementState reads character_achievement and progress rows for a
// player, mirroring AchievementMgr::LoadFromDB.
func (s *session) loadAchievementState(ctx context.Context) {
	s.earnedAchievements = make(map[uint32]uint32)
	s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	s.server.loadAchievementIndex()
	cdb := s.server.CharactersStore
	if cdb == nil || cdb.DB == nil {
		return
	}
	achievementIndex.mu.RLock()
	validateAchievements := len(achievementIndex.achieveByID) != 0
	validateCriteria := len(achievementIndex.byID) != 0
	achievementIndex.mu.RUnlock()
	rows, err := cdb.DB.QueryContext(ctx, "SELECT achievement, date FROM character_achievement WHERE guid = ?", s.playerGUID)
	if err == nil {
		for rows.Next() {
			var id, date uint32
			if rows.Scan(&id, &date) != nil {
				continue
			}
			if validateAchievements {
				achievementIndex.mu.RLock()
				_, found := achievementIndex.achieveByID[id]
				achievementIndex.mu.RUnlock()
				if !found {
					s.debug("achievement load skipped", "guid", s.playerGUID, "achievement", id, "reason", "unknown achievement")
					continue
				}
			}
			s.earnedAchievements[id] = date
		}
		rows.Close()
	}
	rows, err = cdb.DB.QueryContext(ctx, "SELECT criteria, counter, date FROM character_achievement_progress WHERE guid = ?", s.playerGUID)
	if err == nil {
		for rows.Next() {
			var id, counter, date uint32
			if rows.Scan(&id, &counter, &date) != nil {
				continue
			}
			if validateCriteria {
				achievementIndex.mu.RLock()
				criteria, found := achievementIndex.byID[id]
				achievementIndex.mu.RUnlock()
				if !found {
					s.debug("achievement criteria load skipped", "guid", s.playerGUID, "criteria", id, "reason", "unknown criteria")
					continue
				}
				if criteria.StartTimer > 0 && int64(date)+int64(criteria.StartTimer) < time.Now().Unix() {
					continue
				}
			}
			s.criteriaProgress[id] = &criteriaProgressState{CriteriaID: id, Counter: counter, Date: date}
		}
		rows.Close()
	}
}

// writeEarnedAchievement appends one EarnedAchievement block (u32 id, u32 date).
func writeEarnedAchievement(buffer *protocol.Buffer, id, date uint32) {
	buffer.WriteU32(id)
	buffer.WritePackedTime(time.Unix(int64(date), 0))
}

// writeCriteriaProgress appends one CriteriaProgress block per
// AchievementPackets.cpp: criteria id, packed quantity, packed player GUID,
// flags, date, time from start, time from create.
func writeCriteriaProgress(buffer *protocol.Buffer, playerGUID uint64, progress *criteriaProgressState) {
	buffer.WriteU32(progress.CriteriaID)
	buffer.WritePackedGUID(uint64(progress.Counter))
	buffer.WritePackedGUID(playerGUID)
	buffer.WriteU32(0) // flags
	buffer.WritePackedTime(time.Unix(int64(progress.Date), 0))
	buffer.WriteU32(0) // elapsed time
	buffer.WriteU32(0) // creation time
}

func (s *session) hiddenAchievement(achievementID uint32) bool {
	if s == nil || s.server == nil {
		return false
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	entry, found := achievementIndex.achieveByID[achievementID]
	achievementIndex.mu.RUnlock()
	return found && entry.Flags&achievementFlagHidden != 0
}

// knownAchievement mirrors the `!achievement` arm of
// AchievementMgr::BuildAllDataPacket (AchievementMgr.cpp:1603-1605): earned
// rows whose DBC entry is gone are skipped, not sent.
func (s *session) knownAchievement(achievementID uint32) bool {
	if s == nil || s.server == nil {
		return false
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	_, found := achievementIndex.achieveByID[achievementID]
	achievementIndex.mu.RUnlock()
	return found
}

// realmAchievementCompleted mirrors the CONDITION_REALM_ACHIEVEMENT arm of
// ConditionMgr::IsFitToRequirements (ConditionMgr.cpp) via
// AchievementGlobalMgr::IsRealmCompleted and LoadCompletedAchievements
// (AchievementMgr.cpp:2277-2289, 2545-2587): the achievement DBC entry must
// exist and carry ACHIEVEMENT_FLAG_REALM_FIRST_REACH or
// ACHIEVEMENT_FLAG_REALM_FIRST_KILL, and at least one character on the realm
// must hold a character_achievement row for it. For REALM_FIRST_KILL the
// first completion leaves a 1-minute grace window (IsRealmCompleted returns
// false until a minute has passed, so a second group can still complete);
// the window is read from the earliest character_achievement date, since
// the in-memory completion time is not kept. DELTA: a server restart inside
// the window keeps the grace in Go, while C++ reloads the row as
// SystemTimePoint::max() (completed immediately); and a second earner inside
// the window does not extend it, while C++ SetRealmCompleted re-stamps it.
func (s *session) realmAchievementCompleted(ctx context.Context, achievementID uint32) bool {
	if s == nil || s.server == nil {
		return false
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	entry, found := achievementIndex.achieveByID[achievementID]
	achievementIndex.mu.RUnlock()
	if !found || entry.Flags&(achievementFlagRealmFirstReach|achievementFlagRealmFirstKill) == 0 {
		return false
	}
	cdb := s.server.CharactersStore
	if cdb == nil || cdb.DB == nil {
		return false
	}
	var firstDate sql.NullInt64
	if err := cdb.DB.QueryRowContext(ctx, "SELECT MIN(date) FROM character_achievement WHERE achievement = ?", achievementID).Scan(&firstDate); err != nil || !firstDate.Valid {
		return false
	}
	// IsRealmCompleted (AchievementMgr.cpp:2285-2290): a realm-first kill
	// stays completable for one minute after the first earner.
	if entry.Flags&achievementFlagRealmFirstKill != 0 && uint32(time.Now().Unix())-uint32(firstDate.Int64) <= 60 {
		return false
	}
	return true
}

// sendAllAchievementData mirrors AchievementMgr::SendAllAchievementData:
// earned block, -1 separator, progress block, -1 separator.
func (s *session) sendAllAchievementData() {
	if s.player == nil {
		return
	}
	packet := protocol.NewBuffer(256)
	ids := make([]uint32, 0, len(s.earnedAchievements))
	for id := range s.earnedAchievements {
		if s.hiddenAchievement(id) {
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		writeEarnedAchievement(packet, id, s.earnedAchievements[id])
	}
	packet.WriteU32(0xFFFFFFFF)
	progressIDs := make([]uint32, 0, len(s.criteriaProgress))
	for id := range s.criteriaProgress {
		progressIDs = append(progressIDs, id)
	}
	sort.Slice(progressIDs, func(i, j int) bool { return progressIDs[i] < progressIDs[j] })
	for _, id := range progressIDs {
		writeCriteriaProgress(packet, s.playerGUID, s.criteriaProgress[id])
	}
	packet.WriteU32(0xFFFFFFFF)
	_ = s.write(uint16(protocol.OpcodeSMSG_ALL_ACHIEVEMENT_DATA), packet.Bytes(), true)
}

// handleQueryInspectAchievements answers CMSG_QUERY_INSPECT_ACHIEVEMENTS with
// the target's real achievement state from the database, mirroring
// RespondInspectAchievements (packed target GUID, earned block, -1,
// progress block, -1).
func (s *session) handleQueryInspectAchievements(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 1 {
		return true
	}
	r := protocol.NewReader(payload)
	// Reference: WorldSession::HandleQueryInspectAchievements
	// (MiscHandler.cpp:1415) reads a PACKED guid (>> guid.ReadAsPacked()).
	targetGUID, err := r.ReadPackedGUID()
	if err != nil {
		// ByteBuffer overread in C++ drops the packet with the session
		// open (WorldSession.cpp:421-432); returning false here closes
		// the connection via the defer in server.go Handle.
		return true
	}

	// ObjectAccessor::GetPlayer + IsWithinDistInMap(INSPECT_DISTANCE) +
	// IsValidAttackTarget gates (MiscHandler.cpp:1419-1426).
	targetSession := s.server.findSessionByGUID(targetGUID)
	if targetSession == nil || !targetSession.worldReady.Load() || targetSession.player == nil {
		return true
	}
	target := targetSession.player
	if target.Map != s.player.Map || target.InstanceID != s.player.InstanceID {
		return true
	}
	if !inspectWithinDistance(s.player, target) {
		return true
	}
	if inspectBlockedByHostility(s, targetSession) {
		return true
	}

	cdb := s.server.CharactersStore
	if cdb == nil || cdb.DB == nil {
		return true
	}
	earned := make(map[uint32]uint32)
	progress := make(map[uint32]*criteriaProgressState)
	if rows, err := cdb.DB.QueryContext(ctx, "SELECT achievement, date FROM character_achievement WHERE guid = ?", targetGUID); err == nil {
		for rows.Next() {
			var id, date uint32
			if rows.Scan(&id, &date) == nil {
				earned[id] = date
			}
		}
		rows.Close()
	}
	if rows, err := cdb.DB.QueryContext(ctx, "SELECT criteria, counter, date FROM character_achievement_progress WHERE guid = ?", targetGUID); err == nil {
		for rows.Next() {
			var id, counter, date uint32
			if rows.Scan(&id, &counter, &date) == nil {
				progress[id] = &criteriaProgressState{CriteriaID: id, Counter: counter, Date: date}
			}
		}
		rows.Close()
	}
	packet := protocol.NewBuffer(64)
	packet.WritePackedGUID(targetGUID)
	ids := make([]uint32, 0, len(earned))
	for id := range earned {
		if !s.knownAchievement(id) || s.hiddenAchievement(id) {
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		writeEarnedAchievement(packet, id, earned[id])
	}
	packet.WriteU32(0xFFFFFFFF)
	progressIDs := make([]uint32, 0, len(progress))
	for id := range progress {
		progressIDs = append(progressIDs, id)
	}
	sort.Slice(progressIDs, func(i, j int) bool { return progressIDs[i] < progressIDs[j] })
	for _, id := range progressIDs {
		writeCriteriaProgress(packet, targetGUID, progress[id])
	}
	packet.WriteU32(0xFFFFFFFF)
	return s.write(uint16(protocol.OpcodeSMSG_RESPOND_INSPECT_ACHIEVEMENTS), packet.Bytes(), true) == nil
}

// sendCriteriaUpdate mirrors AchievementPackets CriteriaUpdate.
func (s *session) sendCriteriaUpdate(progress *criteriaProgressState) {
	packet := protocol.NewBuffer(32)
	packet.WriteU32(progress.CriteriaID)
	packet.WritePackedGUID(uint64(progress.Counter))
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU32(0) // flags
	packet.WritePackedTime(time.Unix(int64(progress.Date), 0))
	packet.WriteU32(0) // elapsed
	packet.WriteU32(0) // creation
	if s.playerLoading {
		return
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_CRITERIA_UPDATE), packet.Bytes(), true)
}

// playerHasTitle returns true if the player has the given title ID chosen or known.
func (s *session) playerHasTitle(titleID uint32) bool {
	if s.player == nil {
		return false
	}
	if s.player.ChosenTitle == titleID {
		return true
	}
	idx := titleID / 32
	bit := uint32(1) << (titleID % 32)
	if int(idx) < len(s.player.KnownTitles) && (s.player.KnownTitles[idx]&bit) != 0 {
		return true
	}
	return false
}

// playerHasAura returns true if the player has an active aura from spellID.
func (s *session) playerHasAura(spellID uint32) bool {
	if s.activeAuras == nil {
		return false
	}
	aura, ok := s.activeAuras[spellID]
	return ok && aura != nil && !aura.Stopped
}

// meetsCriteriaRequirements checks DBC AdditionalRequirements and
// achievement_criteria_data database rules before awarding criteria progress,
// mirroring AchievementMgr::ConditionsSatisfied and AchievementCriteriaDataSet::Meets.
func (s *session) meetsCriteriaRequirements(criterion achievementCriteriaEntry, miscValue1, miscValue2 uint32) bool {
	return s.meetsCriteriaRequirementsWithTarget(criterion, miscValue1, miscValue2, nil, nil)
}

// meetsCriteriaRequirementsWithTarget is the target-aware form of
// meetsCriteriaRequirements: DATA_TYPE_SCRIPT gates (achievement_scripts.cpp)
// evaluate against the kill target when the criteria fires from a kill.
// C++: ScriptMgr::OnCriteriaCheck(scriptId, source, target).
// victim is the killed creature's motion for creature-kill criteria:
// boss-file OnCheck reads the target's AI GetData slots off it.
// meetsCriteriaRequirementsBase holds the non-data gates of
// meetsCriteriaRequirementsWithTarget: the achievement faction and map
// checks (AchievementMgr::CanUpdateCriteria) and the DBC
// AdditionalRequirements (BG map, not-in-group). The special-case arms
// (WIN_RATED_ARENA, ROLL_NEED_ON_LOOT, ROLL_GREED_ON_LOOT) skip the
// generic achievement_criteria_data check in C++
// (AchievementMgr.cpp:785-791) and run their own arm check instead, but
// the base gates still apply to them.
func (s *session) meetsCriteriaRequirementsBase(criterion achievementCriteriaEntry) bool {
	if s.player == nil {
		return false
	}

	achievementIndex.mu.RLock()
	achieve, hasAchieve := achievementIndex.achieveByID[criterion.AchievementID]
	achievementIndex.mu.RUnlock()

	// Faction check
	if hasAchieve && achieve.Faction >= 0 {
		team := playerTeam(s.player.Race)
		if (achieve.Faction == 0 && team != teamHorde) || (achieve.Faction == 1 && team != teamAlliance) {
			return false
		}
	}

	// Map check (AchievementMgr::CanUpdateCriteria): if the achievement is
	// tied to a specific instance/map, the player must be on that map.
	// Without this, zone-specific achievements (e.g. Wintergrasp) would be
	// credited anywhere.
	if hasAchieve && achieve.InstanceID != -1 && s.player.Map != uint32(achieve.InstanceID) {
		return false
	}

	// DBC AdditionalRequirements checks
	reqs := [2]struct {
		typ   uint32
		asset uint32
	}{
		{criterion.ReqType1, criterion.ReqAsset1},
		{criterion.ReqType2, criterion.ReqAsset2},
	}
	for _, req := range reqs {
		if req.typ == 0 {
			continue
		}
		switch req.typ {
		case criteriaConditionBGMap: // 3: requires player to be on specific map
			if s.player.Map != req.asset {
				return false
			}
		case criteriaConditionNotInGroup: // 10: requires player not to be in group
			if s.groupID != 0 {
				return false
			}
		}
	}

	return true
}

func (s *session) meetsCriteriaRequirementsWithTarget(criterion achievementCriteriaEntry, miscValue1, miscValue2 uint32, target *session, victim *creatureMotion) bool {
	if !s.meetsCriteriaRequirementsBase(criterion) {
		return false
	}

	achievementIndex.mu.RLock()
	rules := achievementIndex.criteriaData[criterion.ID]
	achievementIndex.mu.RUnlock()
	// achievement_criteria_data DB rules
	for _, rule := range rules {
		switch rule.Type {
		case criteriaDataTypeMapID: // 20
			if s.player.Map != rule.Value1 {
				return false
			}
		case criteriaDataTypeSArea: // 6
			if s.player.Zone != rule.Value1 {
				return false
			}
		case criteriaDataTypeSPlayerClassRace: // 21
			if rule.Value1 != 0 && uint32(s.player.Class) != rule.Value1 {
				return false
			}
			if rule.Value2 != 0 && uint32(s.player.Race) != rule.Value2 {
				return false
			}
		case criteriaDataTypeSKnownTitle: // 23
			if !s.playerHasTitle(rule.Value1) {
				return false
			}
		case criteriaDataTypeSAura: // 5
			// AchievementMgr.cpp:335: source->HasAuraEffect(spell_id,
			// effect_idx) — the effect index is part of the gate, not
			// just the aura's presence.
			if !s.hasAuraEffectIndex(rule.Value1, int(rule.Value2)) {
				return false
			}
		case criteriaDataTypeTAura: // 7
			// AchievementMgr.cpp:349: target->HasAuraEffect(spell_id,
			// effect_idx); no target at all fails (C++ null-checks the
			// target first). The target is a player session when one
			// was threaded, else the killed creature's motion.
			// loadedAuras locks internally, so reading another
			// session's auras here is safe.
			if target != nil {
				if !target.hasAuraEffectIndex(rule.Value1, int(rule.Value2)) {
					return false
				}
			} else if victim != nil && s.server != nil {
				if !s.server.creatureHasAuraEffectIndex(creatureAuraKeyForMotion(victim), rule.Value1, int(rule.Value2)) {
					return false
				}
			} else {
				return false
			}
		case criteriaDataTypeMapDifficulty: // 12
			diff := uint32(s.player.DungeonDifficulty)
			if s.player.RaidDifficulty != 0 {
				diff = uint32(s.player.RaidDifficulty)
			}
			if diff < rule.Value1 {
				return false
			}
		case criteriaDataTypeValue: // 8
			if miscValue1 < rule.Value1 {
				return false
			}
		case criteriaDataTypeSDrunk: // 15
			if uint32(s.player.DrunkenState) < rule.Value1 {
				return false
			}
		case criteriaDataTypeSItemQuality: // 25
			if miscValue1 != rule.Value1 {
				return false
			}
		case criteriaDataTypeScript: // 11
			// AchievementCriteriaScript gate (scripts/World/achievement_scripts.cpp);
			// without this, script-gated criteria were silently auto-passed.
			if !checkAchievementCriteriaScript(rule.ScriptName, s, target, victim) {
				return false
			}
		case criteriaDataTypeInstanceScript: // 18
			// InstanceScript::CheckAchievementCriteriaMeet gate
			// (AchievementMgr.cpp:404-424): the map's instance script
			// evaluates the criteria against its own state; without
			// this, instance-gated criteria were silently auto-passed
			// (the same bug class as the type-11 gate above).
			if !s.checkInstanceAchievementCriteria(criterion.ID) {
				return false
			}
		}
	}

	return true
}

// updateAchievementCriteria advances every criterion matching the type and
// asset by quantity, mirroring AchievementMgr::UpdateAchievementCriteria for
// the counter-style criteria this server tracks.
func (s *session) updateAchievementCriteria(criterionType, asset uint32, quantity uint32) {
	if criterionType == criteriaTypeKilledByCreature && s != nil {
		// Every KILLED_BY_CREATURE site credits the criteria immediately
		// before killPlayer with the creature attacker's owner session
		// (or nil) as killer, so the latch is how killPlayer's
		// centralized player-kill tail knows the attacker was a
		// creature (Unit.cpp:11461) and must not also fire
		// KILLED_BY_PLAYER (Unit.cpp:11463, TYPEID_PLAYER attacker only).
		markKilledByCreatureDeath(s.playerGUID)
	}
	s.updateAchievementCriteriaWithTarget(criterionType, asset, quantity, nil)
}

// killedByCreatureDeaths is the per-death creature-attacker latch: a
// KILLED_BY_CREATURE credit arms it, killPlayer consumes it exactly once.
// The timestamp bounds a latch whose killPlayer never ran (no such site
// today) so it cannot suppress a later, unrelated player kill.
var killedByCreatureDeaths = struct {
	sync.Mutex
	at map[uint64]time.Time
}{at: make(map[uint64]time.Time)}

func markKilledByCreatureDeath(victimGUID uint64) {
	if victimGUID == 0 {
		return
	}
	killedByCreatureDeaths.Lock()
	killedByCreatureDeaths.at[victimGUID] = time.Now()
	killedByCreatureDeaths.Unlock()
}

func consumeKilledByCreatureDeath(victimGUID uint64) bool {
	killedByCreatureDeaths.Lock()
	at, ok := killedByCreatureDeaths.at[victimGUID]
	delete(killedByCreatureDeaths.at, victimGUID)
	killedByCreatureDeaths.Unlock()
	return ok && time.Since(at) < 5*time.Second
}

// updateAchievementCriteriaWithTarget threads the kill target to the
// DATA_TYPE_SCRIPT gate (C++ OnCheck's Unit* target).
func (s *session) updateAchievementCriteriaWithTarget(criterionType, asset uint32, quantity uint32, target *session) {
	s.updateAchievementCriteriaWithTargets(criterionType, asset, quantity, target, nil, 0)
}

// updateAchievementCriteriaWithCreatureTarget is the creature-kill form:
// victim is the killed creature's motion, threaded to the DATA_TYPE_SCRIPT
// gate so boss-file OnCheck can read the target's AI GetData slots
// (boss_auriaya.cpp, boss_sjonnir.cpp, boss_king_dred.cpp).
func (s *session) updateAchievementCriteriaWithCreatureTarget(criterionType, asset uint32, quantity uint32, victim *creatureMotion) {
	s.updateAchievementCriteriaWithTargets(criterionType, asset, quantity, nil, victim, 0)
}

// updateAchievementCriteriaWithItemEntry is the EQUIP_EPIC_ITEM form:
// Player.cpp:12420 passes (slot, itemEntry), and the S_EQUIPPED_ITEM data
// rule reads the equipped item from miscValue2 for this type
// (AchievementMgr.cpp:437-444), so the entry travels alongside the
// accumulate amount instead of standing in for it.
func (s *session) updateAchievementCriteriaWithItemEntry(criterionType, asset, quantity, itemEntry uint32) {
	s.updateAchievementCriteriaWithTargets(criterionType, asset, quantity, nil, nil, itemEntry)
}

// cannotEarnAchievements mirrors the GM/RBAC gate at the top of
// AchievementMgr::ResetAchievementCriteria, UpdateAchievementCriteria and
// CompletedAchievement (AchievementMgr.cpp:515-517, 759-765, 1506-1509):
// GameMasters with GM-mode enabled (Player::IsGameMaster = PLAYER_EXTRA_GM_ON,
// Player.h:959 — chatGMMode is the exact Go twin) or sessions holding
// RBAC_PERM_CANNOT_EARN_ACHIEVEMENTS (8). The RBAC half is checked against
// the live grant set only; without an auth DB it is skipped rather than
// guessed from the security level.
func (s *session) cannotEarnAchievements() bool {
	if chatGMMode(s) {
		return true
	}
	if s.server != nil && s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
		if granted, err := loadGrantedPermissions(context.Background(), s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security); err == nil {
			if _, ok := granted[permissionCannotEarnAchievements]; ok {
				return true
			}
		}
	}
	return false
}

// achievementCriteriaDisabled mirrors DisableMgr::IsDisabledFor(
// DISABLE_TYPE_ACHIEVEMENT_CRITERIA, criteriaID, nullptr), consulted by
// AchievementMgr::CanUpdateCriteria (AchievementMgr.cpp:1636).
func (s *session) achievementCriteriaDisabled(ctx context.Context, criteriaID uint32) bool {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var one int
	return s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM disables WHERE sourceType = 4 AND entry = ?", criteriaID).Scan(&one) == nil
}

func (s *session) updateAchievementCriteriaWithTargets(criterionType, asset uint32, quantity uint32, target *session, victim *creatureMotion, itemEntry uint32) {
	if s.player == nil || s.server == nil {
		return
	}
	// AchievementMgr::UpdateAchievementCriteria entry gate
	// (AchievementMgr.cpp:759-765): GameMasters with GM-mode enabled accrue
	// no criteria progress. The RBAC half of the C++ gate is not consulted
	// on this hot path — loadGrantedPermissions costs three auth-DB queries
	// per call and the dispatcher runs on every damage/kill/loot event;
	// the full gate (cannotEarnAchievements) applies on the cold paths
	// (reset, complete). A session holding RBAC_PERM_CANNOT_EARN_ACHIEVEMENTS
	// without GM-mode on still accrues here; carried, needs a session-cached
	// permission set.
	if chatGMMode(s) {
		return
	}
	if s.earnedAchievements == nil {
		s.earnedAchievements = make(map[uint32]uint32)
	}
	if s.criteriaProgress == nil {
		s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	var matched []achievementCriteriaEntry
	if list, ok := achievementIndex.byTypeAsset[typeAssetKey(criterionType, asset)]; ok {
		matched = append(matched, list...)
	}
	// GetAchievementCriteriaByType (AchievementMgr.cpp:2265-2274): for
	// misc-stored types a nonzero miscValue returns ONLY the misc-keyed
	// list — the asset-0 criteria are not unioned in.
	if asset != 0 && !criteriaStoredByMiscValue(criterionType) {
		if list0, ok := achievementIndex.byTypeAsset[typeAssetKey(criterionType, 0)]; ok {
			matched = append(matched, list0...)
		}
	}
	achievementIndex.mu.RUnlock()
	if len(matched) == 0 {
		return
	}

	// AchievementMgr::UpdateAchievementCriteria (AchievementMgr.cpp:793-836):
	// the "std. case: increment at 1" arm accumulates a fixed 1 per event
	// for LOOT_EPIC_ITEM and RECEIVE_EPIC_ITEM whatever count the caller
	// passed (StoreLootItem passes the row count, StoreNewItem the store
	// count), unlike LOOT_ITEM/LOOT_TYPE which accumulate the count
	// (:857-860). The clamp lives here, in the dispatcher, so every call
	// site — loot take, master give, mail, trade, vendor — credits 1.
	if criterionType == criteriaTypeLootEpicItem || criterionType == criteriaTypeReceiveEpicItem {
		quantity = 1
	}

	for _, criterion := range matched {
		if s.achievementCriteriaDisabled(context.Background(), criterion.ID) {
			continue
		}
		s.applyCriteriaProgressWithTargets(criterion, quantity, asset, target, victim, itemEntry)
	}
}

// criterionCompleted mirrors AchievementMgr::IsCompletedCriteria
// (AchievementMgr.cpp:1150-1245): the per-type completion threshold for a
// criterion counter. Most types complete at counter >= Quantity; the
// COMPLETE_ACHIEVEMENT/COMPLETE_QUEST/LEARN_SPELL/EXPLORE_AREA types at
// >= 1; LEARN_SKILL_LEVEL at Quantity*75 (the DBC quantity counts 75-point
// skill tiers, while the counter holds the raw skill value); WIN_ARENA
// only when Quantity is nonzero; ON_LOGIN as soon as progress exists.
// Statistic-only types (deaths, money, auction, highest-value and the
// unimplemented raid/arena/rank types) fall through to false, exactly as
// the C++ default arm does. EARN_ACHIEVEMENT_POINTS uses the C++ fixed
// 9000 literal, not the DBC quantity (IsCompletedCriteria has no Quantity
// arm for the type). Counter-flag achievements never complete.
// Realm-first achievements return false while another character already
// holds the realm completion (IsCompletedCriteria's realm arm), so a
// second earner keeps accumulating but never completes.
func (s *session) criterionCompleted(criterion achievementCriteriaEntry, counter uint32) bool {
	// Counter arm (AchievementMgr.cpp:1155-1157), checked before the
	// realm-first arm as in C++: a counter achievement's criteria can
	// never complete, whatever the counter says.
	achievementIndex.mu.RLock()
	entry, hasEntry := achievementIndex.achieveByID[criterion.AchievementID]
	achievementIndex.mu.RUnlock()
	if hasEntry && entry.Flags&achievementFlagCounter != 0 {
		return false
	}
	// Realm-first arm: a realm-first achievement already held on the realm
	// is never completed again, whatever the counter says.
	if s != nil && s.player != nil {
		if hasEntry && entry.Flags&(achievementFlagRealmFirstReach|achievementFlagRealmFirstKill) != 0 &&
			s.realmAchievementCompleted(context.Background(), criterion.AchievementID) {
			return false
		}
	}
	switch criterion.Type {
	case criteriaTypeKillCreature, criteriaTypeWinBG, criteriaTypeReachLevel,
		criteriaTypeReachSkillLevel, criteriaTypeQuestCount,
		criteriaTypeCompleteDailyQuestDaily, criteriaTypeCompleteQuestsInZone,
		criteriaTypeDamageDone, criteriaTypeCompleteDailyQuest,
		criteriaTypeFallWithoutDying, criteriaTypeBeSpellTarget,
		criteriaTypeBeSpellTarget2, criteriaTypeCastSpell, criteriaTypeCastSpell2,
		criteriaTypeBGObjective, criteriaTypeHKAtArea, criteriaTypeHonorableKill,
		criteriaTypeEarnHonorableKill, criteriaTypeOwnItem,
		criteriaTypeWinRatedArena, criteriaTypeHighestPersonalRating,
		criteriaTypeUseItem, criteriaTypeLootItem, criteriaTypeBuyBankSlot,
		criteriaTypeGainReputation, criteriaTypeExaltedRep,
		criteriaTypeVisitBarberShop, criteriaTypeEquipEpicItem,
		criteriaTypeRollNeed, criteriaTypeRollGreed, criteriaTypeHKClass,
		criteriaTypeHKRace, criteriaTypeDoEmote, criteriaTypeEquipItem,
		criteriaTypeMoneyFromQuest, criteriaTypeLootMoney,
		criteriaTypeUseGameObject, criteriaTypeSpecialPvPKill,
		criteriaTypeFishInGameObject, criteriaTypeLearnSkillLineSpells,
		criteriaTypeWinDuel, criteriaTypeLootType, criteriaTypeLearnSkillLine,
		criteriaTypeUseLFDToGroup, criteriaTypeGetKillingBlows,
		criteriaTypeHealingDone:
		if counter < criterion.Quantity {
			return false
		}
	case criteriaTypeCompleteAchievement, criteriaTypeCompleteQuest,
		criteriaTypeLearnSpell, criteriaTypeExplore:
		if counter < 1 {
			return false
		}
	case criteriaTypeLearnSkillLevel:
		if counter < criterion.Quantity*75 {
			return false
		}
	case criteriaTypeWinArena:
		if criterion.Quantity == 0 || counter < criterion.Quantity {
			return false
		}
	case criteriaTypeOnLogin:
		return true
	case criteriaTypeEarnAchievementPoints:
		return counter >= 9000
	default:
		return false
	}
	return true
}

// applyCriteriaProgress applies one criterion's progress update: the
// earned/requirements gates, counter advance, client update, DB persist,
// and completion check shared by every criteria advance path.
func (s *session) applyCriteriaProgress(criterion achievementCriteriaEntry, quantity, asset uint32) {
	s.applyCriteriaProgressWithTarget(criterion, quantity, asset, nil)
}

// applyCriteriaProgressWithTarget threads the kill target to the
// DATA_TYPE_SCRIPT gate (C++ OnCheck's Unit* target).
func (s *session) applyCriteriaProgressWithTarget(criterion achievementCriteriaEntry, quantity, asset uint32, target *session) {
	s.applyCriteriaProgressWithTargets(criterion, quantity, asset, target, nil, 0)
}

// applyCriteriaProgressWithTargets threads both the kill target and the
// killed creature's motion to the DATA_TYPE_SCRIPT gate. itemEntry carries
// the equipped item for EQUIP_EPIC_ITEM (Player.cpp:12420 passes the entry
// as miscValue2); 0 for every other type.
func (s *session) applyCriteriaProgressWithTargets(criterion achievementCriteriaEntry, quantity, asset uint32, target *session, victim *creatureMotion, itemEntry uint32) {
	if _, done := s.earnedAchievements[criterion.AchievementID]; done {
		return
	}
	// AchievementCriteriaDataSet::Meets takes (miscValue1, miscValue2) from
	// the UpdateAchievementCriteria call (AchievementMgr.cpp:785-793):
	// the key in miscValue1, the count in miscValue2 — except the
	// amount-in-miscValue1 arms (damage, healing, money), where Go passes
	// the amount as quantity with asset 0. Reconstruct the pair from
	// whichever slot Go filled.
	miscValue1, miscValue2 := asset, quantity
	if asset == 0 {
		miscValue1, miscValue2 = quantity, 0
	}
	switch criterion.Type {
	case criteriaTypeWinRatedArena:
		// C++ exempts WIN_RATED_ARENA from the generic data check
		// (AchievementMgr.cpp:785-791); the NO_LOSE data gate lives in
		// the arm itself (carried: needs the personal rating threaded
		// through creditArenaParticipants). Base gates still apply.
		if !s.meetsCriteriaRequirementsBase(criterion) {
			return
		}
	case criteriaTypeRollNeed, criteriaTypeRollGreed:
		// C++ arm checks the data set against the rolled item's LEVEL
		// (AchievementMgr.cpp:977-990), not the entry, and skips when
		// the template is missing.
		itemLevel, ok := s.achievementRollItemLevel(asset)
		if !ok {
			return
		}
		if !s.meetsCriteriaRequirementsWithTarget(criterion, itemLevel, quantity, target, victim) {
			return
		}
	case criteriaTypeEquipEpicItem:
		// Player.cpp:12420 passes (slot, itemEntry): the S_EQUIPPED_ITEM
		// rule reads the equipped item from miscValue2 for this type
		// (AchievementMgr.cpp:437-444).
		if !s.meetsCriteriaRequirementsWithTarget(criterion, miscValue1, itemEntry, target, victim) {
			return
		}
	default:
		if !s.meetsCriteriaRequirementsWithTarget(criterion, miscValue1, miscValue2, target, victim) {
			return
		}
	}
	// SetCriteriaProgress (AchievementMgr.cpp:1355-1360): a timed criterion
	// with no armed timer takes no progress at all ("Don't allow to cheat").
	if criterion.StartTimer > 0 {
		if _, running := s.timedCriteria[criterion.ID]; !running {
			return
		}
	}
	// CanUpdateCriteria (AchievementMgr.cpp:1676-1680): an already
	// completed criterion is not updated again.
	if progress := s.criteriaProgress[criterion.ID]; progress != nil && s.criterionCompleted(criterion, progress.Counter) {
		return
	}
	progress := s.criteriaProgress[criterion.ID]
	if progress == nil {
		// SetCriteriaProgress (AchievementMgr.cpp:1363-1367): no record
		// for a 0 counter unless the criterion is timed.
		if quantity == 0 && criterion.StartTimer == 0 {
			return
		}
		progress = &criteriaProgressState{CriteriaID: criterion.ID}
		s.criteriaProgress[criterion.ID] = progress
	}
	switch criterion.Type {
	case criteriaTypeFallWithoutDying:
		// C++ arm is PROGRESS_SET to the fall height
		// (AchievementMgr.cpp:943-946), not an accumulate: small falls
		// must not sum past the threshold.
		if progress.Counter == quantity && criterion.StartTimer == 0 {
			return
		}
		progress.Counter = quantity
	case criteriaTypeRollNeed, criteriaTypeRollGreed:
		// C++ arm accumulates a fixed 1 (AchievementMgr.cpp:989-990);
		// the roll value is only the data-check input, never the amount.
		progress.Counter += 1
	case criteriaTypeEquipEpicItem:
		// C++ arm is PROGRESS_SET to 1 (AchievementMgr.cpp:868-875).
		if progress.Counter == 1 && criterion.StartTimer == 0 {
			return
		}
		progress.Counter = 1
	default:
		// SetCriteriaProgress (AchievementMgr.cpp:1395-1397): an accumulate
		// of 0 leaves the counter unchanged and sends no update.
		if quantity == 0 {
			return
		}
		progress.Counter += quantity
	}
	progress.Date = uint32(time.Now().Unix())
	s.sendCriteriaUpdate(progress)
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(context.Background(),
			"REPLACE INTO character_achievement_progress (guid, criteria, counter, date) VALUES (?, ?, ?, ?)",
			s.playerGUID, criterion.ID, progress.Counter, progress.Date)
	}
	if s.criterionCompleted(criterion, progress.Counter) {
		s.stopTimedAchievement(criterion.ID)
	}
	// C++ re-tests the achievement, its SUMM total and its referencing
	// achievements after EVERY criteria update (AchievementMgr.cpp:1137-1149),
	// not only when the updated criterion itself completed: a SUMM total
	// can cross its threshold on a non-completing advance.
	s.checkAchievementComplete(criterion.AchievementID)
}

// achievementRollItemLevel mirrors the Group.cpp:1557/1621 arm's
// GetItemTemplate lookup (AchievementMgr.cpp:977-990): the
// ROLL_NEED_ON_LOOT / ROLL_GREED_ON_LOOT data check runs against the
// rolled item's level. Missing template (or no world DB) means no credit,
// exactly as C++ skips the criterion when the template is missing.
func (s *session) achievementRollItemLevel(itemEntry uint32) (uint32, bool) {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0, false
	}
	var level int64
	if err := s.server.WorldStore.DB.QueryRowContext(context.Background(), "SELECT COALESCE(ItemLevel, 0) FROM item_template WHERE entry = ? LIMIT 1", itemEntry).Scan(&level); err != nil {
		return 0, false
	}
	return uint32(level), true
}

// creditKillingBlowCriteria mirrors the per-kill GET_KILLING_BLOWS leg of
// Unit::Kill (Unit.cpp:11277-11279): killerPlayer->UpdateAchievementCriteria
// fires on every kill for every criterion of the type, because
// GET_KILLING_BLOWS is not misc-value-keyed
// (IsAchievementCriteriaTypeStoredByMiscValue) — the C++ dispatch returns the
// full type list regardless of asset. The all-assets walk reproduces that;
// the victim's auras cannot be consulted for criteria_data aura rules (no
// cross-session aura read), matching the rest of the Go criteria model's
// documented deltas. The old arena-end approximation (crediting from the
// scoreboard at arena close) had no C++ counterpart — C++ credits only
// per-kill — and is removed.
// creditKillingBlowCriteria mirrors the per-kill GET_KILLING_BLOWS leg;
// victim is the kill target for the DATA_TYPE_SCRIPT gate (nil for creature
// kills, where C++ target->ToPlayer() is null and the checks fail).
func (s *session) creditKillingBlowCriteria(victim *session) {
	if s.player == nil || s.server == nil {
		return
	}
	if s.earnedAchievements == nil {
		s.earnedAchievements = make(map[uint32]uint32)
	}
	if s.criteriaProgress == nil {
		s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	matched := achievementIndex.byType[criteriaTypeGetKillingBlows]
	achievementIndex.mu.RUnlock()
	for _, criterion := range matched {
		s.applyCriteriaProgressWithTarget(criterion, 1, criterion.Asset, victim)
	}
}

// setAchievementCriteria sets an absolute criteria value (level, skill
// value, reputation standing) mirroring the reference PROGRESS_SET updates.
func (s *session) setAchievementCriteria(criterionType, asset, value uint32) {
	if s.player == nil || s.server == nil {
		return
	}
	if s.earnedAchievements == nil {
		s.earnedAchievements = make(map[uint32]uint32)
	}
	if s.criteriaProgress == nil {
		s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	var matched []achievementCriteriaEntry
	if list, ok := achievementIndex.byTypeAsset[typeAssetKey(criterionType, asset)]; ok {
		matched = append(matched, list...)
	}
	if asset != 0 {
		if list0, ok := achievementIndex.byTypeAsset[typeAssetKey(criterionType, 0)]; ok {
			matched = append(matched, list0...)
		}
	}
	achievementIndex.mu.RUnlock()
	if len(matched) == 0 {
		return
	}

	for _, criterion := range matched {
		if s.achievementCriteriaDisabled(context.Background(), criterion.ID) {
			continue
		}
		if _, done := s.earnedAchievements[criterion.AchievementID]; done {
			continue
		}
		if !s.meetsCriteriaRequirements(criterion, value, asset) {
			continue
		}
		if criterion.StartTimer > 0 {
			if _, running := s.timedCriteria[criterion.ID]; !running {
				continue
			}
		}
		if progress := s.criteriaProgress[criterion.ID]; progress != nil && s.criterionCompleted(criterion, progress.Counter) {
			continue
		}
		progress := s.criteriaProgress[criterion.ID]
		if progress == nil {
			progress = &criteriaProgressState{CriteriaID: criterion.ID}
			s.criteriaProgress[criterion.ID] = progress
		}
		if progress.Counter == value {
			continue
		}
		// C++ PROGRESS_SET (AchievementMgr.cpp:1380-1383) can lower the
		// counter; only highest-style values never regress.
		if progress.Counter > value && !criteriaValueCanRegress(criterionType) {
			continue
		}
		progress.Counter = value
		progress.Date = uint32(time.Now().Unix())
		s.sendCriteriaUpdate(progress)
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(context.Background(),
				"REPLACE INTO character_achievement_progress (guid, criteria, counter, date) VALUES (?, ?, ?, ?)",
				s.playerGUID, criterion.ID, progress.Counter, progress.Date)
		}
		// As in applyCriteriaProgressWithTargets: C++ re-tests the
		// achievement, its SUMM total and its referencing achievements
		// after every criteria update (AchievementMgr.cpp:1137-1149).
		s.checkAchievementComplete(criterion.AchievementID)
	}
}

// Timed criteria engine, mirroring AchievementMgr::StartTimedAchievement,
// UpdateTimedAchievements, and RemoveTimedAchievement (AchievementMgr.cpp:1461).
// Timed types from DBCEnums.h: 1 event, 2 quest accept, 5 spell cast,
// 6 spell target, 7 creature kill, 9 item use. Starting arms a StartTimer-
// second deadline; expiry resets the criteria progress, notifies the client
// with SMSG_CRITERIA_DELETED, and removes the persisted row.
const (
	timedTypeEvent       = 1
	timedTypeQuest       = 2
	timedTypeSpellCast   = 5
	timedTypeSpellTarget = 6
	timedTypeCreature    = 7
	timedTypeItem        = 9
)

// startTimedAchievement mirrors AchievementMgr::StartTimedAchievement: for
// every criteria whose StartEvent matches the timed type and StartAsset
// matches the entry, reset progress to zero and arm the deadline.
func (s *session) startTimedAchievement(timedType, entry uint32) {
	if s.player == nil || s.server == nil {
		return
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	list, ok := achievementIndex.byTimedEvent[typeAssetKey(timedType, entry)]
	if !ok {
		achievementIndex.mu.RUnlock()
		return
	}
	matched := make([]achievementCriteriaEntry, len(list))
	copy(matched, list)
	achievementIndex.mu.RUnlock()

	if s.earnedAchievements == nil {
		s.earnedAchievements = make(map[uint32]uint32)
	}
	if s.criteriaProgress == nil {
		s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	}
	if s.timedCriteria == nil {
		s.timedCriteria = make(map[uint32]*time.Timer)
	}
	for _, criterion := range matched {
		if _, done := s.earnedAchievements[criterion.AchievementID]; done {
			continue
		}
		if _, running := s.timedCriteria[criterion.ID]; running {
			continue
		}
		if criterion.StartTimer == 0 {
			continue
		}
		// IsCompletedCriteria (AchievementMgr.cpp:1467-1468): a timed leg
		// whose own counter already meets its Quantity is not re-armed,
		// even when the parent achievement is still unearned.
		if progress, ok := s.criteriaProgress[criterion.ID]; ok && s.criterionCompleted(criterion, progress.Counter) {
			continue
		}
		progress := &criteriaProgressState{CriteriaID: criterion.ID, Date: uint32(time.Now().Unix())}
		s.criteriaProgress[criterion.ID] = progress
		s.sendCriteriaUpdate(progress)
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(context.Background(),
				"REPLACE INTO character_achievement_progress (guid, criteria, counter, date) VALUES (?, ?, 0, ?)",
				s.playerGUID, criterion.ID, progress.Date)
		}
		timer := time.AfterFunc(time.Duration(criterion.StartTimer)*time.Second, func() {
			s.expireTimedAchievement(criterion.ID)
		})
		s.timedCriteria[criterion.ID] = timer
		s.debug("timed achievement started", "account", s.accountName, "criteria", criterion.ID, "seconds", criterion.StartTimer)
	}
}

// removeCriteriaProgress removes progress for a single criterion, cancels any
// active timer, notifies the client with SMSG_CRITERIA_DELETED, and deletes persistence,
// mirroring AchievementMgr::RemoveCriteriaProgress.
func (s *session) removeCriteriaProgress(criteriaID uint32) {
	if s.criteriaProgress == nil {
		return
	}
	if _, has := s.criteriaProgress[criteriaID]; !has {
		return
	}
	delete(s.criteriaProgress, criteriaID)
	if s.timedCriteria != nil {
		if timer, has := s.timedCriteria[criteriaID]; has {
			timer.Stop()
			delete(s.timedCriteria, criteriaID)
		}
	}
	packet := protocol.NewBuffer(4)
	packet.WriteU32(criteriaID)
	_ = s.write(uint16(protocol.OpcodeSMSG_CRITERIA_DELETED), packet.Bytes(), true)
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(context.Background(),
			"DELETE FROM character_achievement_progress WHERE guid = ? AND criteria = ?",
			s.playerGUID, criteriaID)
	}
}

// removeTimedAchievements mirrors AchievementMgr::RemoveTimedAchievement
// (AchievementMgr.cpp:1487-1501): for every timed criteria of the given type
// whose StartAsset matches the entry and that still has an armed timer, drop
// the progress (SMSG_CRITERIA_DELETED) and kill the timer. The quest-abandon
// path calls this so a timed quest-accept criterion dies with the quest.
func (s *session) removeTimedAchievements(timedType, entry uint32) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	list := achievementIndex.byTimedEvent[typeAssetKey(timedType, entry)]
	matched := make([]achievementCriteriaEntry, len(list))
	copy(matched, list)
	achievementIndex.mu.RUnlock()
	if s.timedCriteria == nil {
		return
	}
	for _, criterion := range matched {
		if _, running := s.timedCriteria[criterion.ID]; running {
			s.removeCriteriaProgress(criterion.ID)
		}
	}
}

// expireTimedAchievement mirrors the UpdateTimedAchievements expiry path.
func (s *session) expireTimedAchievement(criteriaID uint32) {
	s.removeCriteriaProgress(criteriaID)
	s.debug("timed achievement expired", "account", s.accountName, "criteria", criteriaID)
}

func (s *session) stopTimedAchievements() {
	if s == nil {
		return
	}
	for criteriaID, timer := range s.timedCriteria {
		if timer != nil {
			timer.Stop()
		}
		delete(s.timedCriteria, criteriaID)
	}
}

// resetAchievementCriteriaByCondition resets progress for unearned achievements
// whose criteria match the condition (e.g. no-death on death, no-lose on arena loss),
// mirroring AchievementMgr::ResetAchievementCriteria (AchievementMgr.cpp:510-534).
// evenIfComplete is the C++ evenIfCriteriaComplete flag: battleground map
// changes (Battleground.cpp:923,1025) and the algalon NO_SPELL_HIT arm pass
// true, resetting already-completed criteria; deaths and arena losses pass
// false.
func (s *session) resetAchievementCriteriaByCondition(condition, value uint32, evenIfComplete bool) {
	if s.player == nil || s.server == nil {
		return
	}
	// AchievementMgr::ResetAchievementCriteria (AchievementMgr.cpp:515-517):
	// disabled for GameMasters with GM-mode enabled or for players that
	// don't have the related RBAC permission.
	if s.cannotEarnAchievements() {
		return
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	criterias := make([]achievementCriteriaEntry, len(achievementIndex.byCondition[condition]))
	copy(criterias, achievementIndex.byCondition[condition])
	achievementIndex.mu.RUnlock()

	for _, criterion := range criterias {
		// GetAchievementCriteriaByCondition (AchievementMgr.h:335-339) is
		// an exact (condition, value) lookup over the requirement slots:
		// the criterion is reset only when some slot carries exactly
		// this pair — value 0 matches asset-0 rows only, and a second
		// slot with a different asset does not veto a matching first slot.
		if !((criterion.ReqType1 == condition && criterion.ReqAsset1 == value) ||
			(criterion.ReqType2 == condition && criterion.ReqAsset2 == value)) {
			continue
		}
		if _, done := s.earnedAchievements[criterion.AchievementID]; done {
			continue
		}
		if progress, ok := s.criteriaProgress[criterion.ID]; ok {
			if s.criterionCompleted(criterion, progress.Counter) && !evenIfComplete {
				continue
			}
			s.removeCriteriaProgress(criterion.ID)
		}
	}
}

// stopTimedAchievement mirrors RemoveTimedAchievement without the deletion
// notification: used when the criteria completes inside the window.
func (s *session) stopTimedAchievement(criteriaID uint32) {
	if s.timedCriteria == nil {
		return
	}
	if timer, has := s.timedCriteria[criteriaID]; has {
		timer.Stop()
		delete(s.timedCriteria, criteriaID)
	}
}

// checkAchievementComplete completes the achievement when every tracked
// criterion of it has met its quantity, then announces and persists it.
func (s *session) checkAchievementComplete(achievementID uint32) {
	s.checkSingleAchievementComplete(achievementID)
	// SetCriteriaProgress also completes every achievement that references
	// this one through SharesCriteria (AchievementMgr.cpp:1145-1149,
	// GetAchievementByReferencedId).
	achievementIndex.mu.RLock()
	parents := achievementIndex.byReferenced[achievementID]
	achievementIndex.mu.RUnlock()
	for _, parentID := range parents {
		s.checkSingleAchievementComplete(parentID)
	}
}

// checkSingleAchievementComplete mirrors AchievementMgr::IsCompletedAchievement
// (AchievementMgr.cpp:1287-1316): when SharesCriteria is set the completion
// test counts the referenced achievement's criteria, and SUMM achievements
// complete on the summed progress counters rather than the completed-criteria
// count.
func (s *session) checkSingleAchievementComplete(achievementID uint32) {
	achievementIndex.mu.RLock()
	entry, hasEntry := achievementIndex.achieveByID[achievementID]
	testID := achievementID
	if hasEntry && entry.SharesCriteria != 0 {
		testID = entry.SharesCriteria
	}
	criteria := achievementIndex.byAchieve[testID]
	achievementIndex.mu.RUnlock()
	if len(criteria) == 0 || !hasEntry {
		return
	}
	if entry.Faction >= 0 {
		team := playerTeam(s.player.Race)
		if (entry.Faction == 0 && team != teamHorde) || (entry.Faction == 1 && team != teamAlliance) {
			return
		}
	}
	if entry.Flags&achievementFlagSumm != 0 {
		var sum uint32
		for _, criterion := range criteria {
			if progress := s.criteriaProgress[criterion.ID]; progress != nil {
				sum += progress.Counter
				if sum >= criterion.Quantity {
					s.completeAchievement(achievementID)
					return
				}
			}
		}
		return
	}
	completedCount := uint32(0)
	for _, criterion := range criteria {
		progress := s.criteriaProgress[criterion.ID]
		if progress != nil && s.criterionCompleted(criterion, progress.Counter) {
			completedCount++
		}
	}
	needed := entry.MinimumCriteria
	if needed == 0 {
		needed = uint32(len(criteria))
	}
	if completedCount < needed {
		return
	}
	s.completeAchievement(achievementID)
}

// completeAchievement mirrors AchievementMgr::CompletedAchievement:
// SMSG_ACHIEVEMENT_EARNED (packed earner, id, time, initial=1) to the player
// and nearby players, persisted to character_achievement.
func (s *session) completeAchievement(achievementID uint32) {
	// AchievementMgr::CompletedAchievement (AchievementMgr.cpp:1506-1509):
	// disabled for GameMasters with GM-mode enabled or for sessions holding
	// RBAC_PERM_CANNOT_EARN_ACHIEVEMENTS (8).
	if s.cannotEarnAchievements() {
		return
	}
	if _, done := s.earnedAchievements[achievementID]; done {
		return
	}
	// AchievementMgr::CompletedAchievement (AchievementMgr.cpp:1506): counter
	// achievements are statistics that can never complete.
	achievementIndex.mu.RLock()
	entry, hasEntry := achievementIndex.achieveByID[achievementID]
	achievementIndex.mu.RUnlock()
	if hasEntry && entry.Flags&achievementFlagCounter != 0 {
		return
	}
	now := uint32(time.Now().Unix())
	s.earnedAchievements[achievementID] = now
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(context.Background(),
			"INSERT OR IGNORE INTO character_achievement (guid, achievement, date) VALUES (?, ?, ?)",
			s.playerGUID, achievementID, now)
	}
	packet := protocol.NewBuffer(24)
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU32(achievementID)
	packet.WritePackedTime(time.Unix(int64(now), 0))
	packet.WriteU32(0)
	if !s.playerLoading && !s.hiddenAchievement(achievementID) {
		// SendAchievementEarned (AchievementMgr.cpp:664-720) announces the
		// earn in chat before the SMSG_ACHIEVEMENT_EARNED packet below:
		// guild chat, then nearby chat in say range — except realm-first
		// earns, where the nearby leg is the else-if branch of the
		// realm-first broadcast below and never fires.
		realmFirst := hasEntry && entry.Flags&(achievementFlagRealmFirstReach|achievementFlagRealmFirstKill) != 0
		s.sendAchievementEarnedChat(achievementID, !realmFirst)
		_ = s.write(uint16(protocol.OpcodeSMSG_ACHIEVEMENT_EARNED), packet.Bytes(), true)
		if s.server != nil {
			if s.player != nil {
				s.server.broadcastToSetWithin(uint16(protocol.OpcodeSMSG_ACHIEVEMENT_EARNED), packet.Bytes(), s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, float64(s.server.Config.ChatListenRangeSay), s)
			} else {
				s.server.broadcastToNearby(uint16(protocol.OpcodeSMSG_ACHIEVEMENT_EARNED), packet.Bytes(), s)
			}
		}
		// AchievementMgr::SendAchievementEarned (AchievementMgr.cpp:684-698):
		// realm-first achievements broadcast SMSG_SERVER_FIRST_ACHIEVEMENT
		// globally — the earner's team sees the name as a clickable chat
		// link (linkType=1), the other team as a plain string (linkType=0).
		if realmFirst {
			s.broadcastRealmFirstAchievement(achievementID)
		}
	}
	s.debug("achievement earned", "account", s.accountName, "guid", s.playerGUID, "achievement", achievementID)

	// Reference COMPLETE_ACHIEVEMENT: completing an achievement advances meta-achievements
	s.updateAchievementCriteria(criteriaTypeCompleteAchievement, achievementID, 1)

	// Reference EARN_ACHIEVEMENT_POINTS: sum up points from all earned achievements
	totalPoints := uint32(0)
	achievementIndex.mu.RLock()
	for earnedID := range s.earnedAchievements {
		if entry, ok := achievementIndex.achieveByID[earnedID]; ok {
			totalPoints += entry.Points
		}
	}
	achievementIndex.mu.RUnlock()
	s.setAchievementCriteria(criteriaTypeEarnAchievementPoints, 0, totalPoints)

	// CompletedAchievement (AchievementMgr.cpp:1533-1540) grants the
	// achievement_reward title before the mail: TitleA for Alliance,
	// TitleH for Horde, with the gender-indexed exception for
	// achievement 1793. The mail path never granted it, so title-only
	// rewards (Sender 0) granted nothing at all.
	s.grantAchievementRewardTitle(achievementID)

	// Reference: AchievementMgr::CompletedAchievement mails the configured
	// achievement_reward row (AchievementMgr.cpp:1544-1578).
	s.sendAchievementRewardMail(achievementID)
}

// sendAchievementEarnedChat mirrors the chat legs of
// AchievementMgr::SendAchievementEarned (AchievementMgr.cpp:664-720):
// the guild leg broadcasts CHAT_MSG_GUILD_ACHIEVEMENT to the earner's
// guild (excluding the earner, Guild::BroadcastWorker) and the nearby leg
// sends CHAT_MSG_ACHIEVEMENT to players in say range (ListenRange.Say,
// World.cpp:1185 — the same range the SMSG_ACHIEVEMENT_EARNED leg below
// uses). Both carry the BROADCAST_TEXT_ACHIEVEMENT_EARNED (29245)
// text from the broadcast_text table, sent raw as C++ sends
// BroadcastText::GetText (the client renders the $player/$achievement
// tokens from the sender GUID and trailing achievement id). A missing row
// drops silently, the broadcast_text precedent in lua_player WhisperText.
// nearby is false for realm-first earns: the nearby leg is the else-if
// branch of the realm-first broadcast (AchievementMgr.cpp:684-709),
// so realm-first earns get the global broadcast instead of nearby chat.
func (s *session) sendAchievementEarnedChat(achievementID uint32, nearby bool) {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.player == nil {
		return
	}
	var text string
	var language uint32
	if err := s.server.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT Text, LanguageID FROM broadcast_text WHERE ID = ?", 29245).Scan(&text, &language); err != nil || text == "" {
		return
	}
	// Guild leg (AchievementMgr.cpp:678-683).
	if s.player.GuildID != 0 {
		payload := protocol.BuildAchievementChatMessage(chatGuildAchieve, language, s.playerGUID, text, s.chatTag(), achievementID)
		s.server.sessionsMu.RLock()
		targets := make([]*session, 0, 8)
		for value := range s.server.sessions {
			if value == s || !value.authed || !value.worldReady.Load() || value.player == nil || value.player.GuildID != s.player.GuildID {
				continue
			}
			targets = append(targets, value)
		}
		s.server.sessionsMu.RUnlock()
		for _, target := range targets {
			_ = target.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), payload, true)
		}
	}
	if !nearby {
		return
	}
	// Nearby leg (AchievementMgr.cpp:701-709): the earner plus players in
	// say range, mirroring the SMSG_ACHIEVEMENT_EARNED self-write +
	// broadcastToSetWithin shape below.
	payload := protocol.BuildAchievementChatMessage(chatAchievement, language, s.playerGUID, text, s.chatTag(), achievementID)
	_ = s.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), payload, true)
	s.server.broadcastToSetWithin(uint16(protocol.OpcodeSMSG_MESSAGECHAT), payload, s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, float64(s.server.Config.ChatListenRangeSay), s)
}

// resetAchievements mirrors AchievementMgr::Reset (AchievementMgr.cpp:486-508):
// SMSG_ACHIEVEMENT_DELETED per earned achievement and SMSG_CRITERIA_DELETED
// per criteria progress row, then both maps cleared, both DB tables wiped,
// armed timed-criteria timers stopped, and the state-derived criteria
// re-filled by checkAllAchievementCriteria. The .reset achievements command
// shares this helper for online targets.
func (s *session) resetAchievements(ctx context.Context) {
	if s == nil {
		return
	}
	for id := range s.earnedAchievements {
		packet := protocol.NewBuffer(4)
		packet.WriteU32(id)
		_ = s.write(uint16(protocol.OpcodeSMSG_ACHIEVEMENT_DELETED), packet.Bytes(), true)
	}
	for id := range s.criteriaProgress {
		packet := protocol.NewBuffer(4)
		packet.WriteU32(id)
		_ = s.write(uint16(protocol.OpcodeSMSG_CRITERIA_DELETED), packet.Bytes(), true)
	}
	s.stopTimedAchievements()
	s.earnedAchievements = make(map[uint32]uint32)
	s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_achievement WHERE guid = ?", s.playerGUID)
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_achievement_progress WHERE guid = ?", s.playerGUID)
	}
	s.checkAllAchievementCriteria(ctx)
}

// checkAllAchievementCriteria mirrors AchievementMgr::CheckAllAchievementCriteria
// (AchievementMgr.cpp:740-745): UpdateAchievementCriteria(type) for every type
// with misc 0/0. RequirementsSatisfied (AchievementMgr.cpp:1708-1980) fails
// every event/increment type with misc 0, so only state-derived types
// re-derive: level, skills, rewarded quests, bank slots, reputation,
// honorable kills, gold, arena ratings, known spells, explored areas,
// skill-line spell counts, meta achievements and achievement points. C++
// UpdateAchievementCriteria no-ops for GMs, so this does too (chatGMMode
// is the IsGameMaster twin). Zero values are never set: SetCriteriaProgress
// creates no row for a 0 counter (AchievementMgr.cpp:1367-1370). The
// COMPLETE_DAILY_QUEST_DAILY login arm stays out: its only misc-0 effect
// is resetting stale daily streaks, and Go has no daily-reset clock in the
// criteria path.
func (s *session) checkAllAchievementCriteria(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || chatGMMode(s) {
		return
	}
	if s.earnedAchievements == nil {
		s.earnedAchievements = make(map[uint32]uint32)
	}
	if s.criteriaProgress == nil {
		s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	}
	s.server.loadAchievementIndex()

	// REACH_LEVEL (AchievementMgr.cpp:920-922): every criterion gets the
	// current level, not just the one keyed by it — a level-80 re-fill
	// completes the level-10/20/... rungs too.
	if level := uint32(s.player.Level); level > 0 {
		achievementIndex.mu.RLock()
		reachLevel := achievementIndex.byType[criteriaTypeReachLevel]
		achievementIndex.mu.RUnlock()
		seen := make(map[uint32]bool)
		for _, criterion := range reachLevel {
			if criterion.Asset > level || seen[criterion.Asset] {
				continue
			}
			seen[criterion.Asset] = true
			s.setAchievementCriteria(criteriaTypeReachLevel, criterion.Asset, level)
		}
	}

	// REACH_SKILL_LEVEL / LEARN_SKILL_LEVEL (AchievementMgr.cpp:923-931):
	// base value and max per known skill; C++ skips zero values.
	for _, sk := range s.player.Skills {
		skillID := uint32(sk.Skill)
		if v := s.baseSkillValue(skillID); v > 0 {
			s.setAchievementCriteria(criteriaTypeReachSkillLevel, skillID, v)
		}
		if sk.Max > 0 {
			s.setAchievementCriteria(criteriaTypeLearnSkillLevel, skillID, uint32(sk.Max))
		}
	}

	// Rewarded quests: COMPLETE_QUEST_COUNT, COMPLETE_QUEST per quest and
	// COMPLETE_QUESTS_IN_ZONE per zone (AchievementMgr.cpp:934-936,
	// 950-963, 1882-1894 login case). ZoneOrSort < 0 is a sort, not a zone.
	if cdb := s.server.CharactersStore; cdb != nil && cdb.DB != nil {
		rows, err := cdb.DB.QueryContext(ctx, "SELECT quest FROM character_queststatus_rewarded WHERE guid = ? AND active = 1", s.playerGUID)
		if err == nil {
			var questIDs []uint32
			for rows.Next() {
				var questID uint32
				if rows.Scan(&questID) == nil && questID != 0 {
					questIDs = append(questIDs, questID)
				}
			}
			rows.Close()
			if len(questIDs) > 0 {
				s.setAchievementCriteria(criteriaTypeQuestCount, 0, uint32(len(questIDs)))
				for _, questID := range questIDs {
					s.updateAchievementCriteria(criteriaTypeCompleteQuest, questID, 1)
				}
				if wdb := s.server.WorldStore; wdb != nil && wdb.DB != nil {
					placeholders := strings.Repeat("?,", len(questIDs))
					placeholders = placeholders[:len(placeholders)-1]
					args := make([]any, 0, len(questIDs))
					for _, questID := range questIDs {
						args = append(args, questID)
					}
					zoneRows, zerr := wdb.DB.QueryContext(ctx, fmt.Sprintf("SELECT ID, ZoneOrSort FROM quest_template WHERE ID IN (%s)", placeholders), args...)
					if zerr == nil {
						zoneCounts := make(map[uint32]uint32)
						for zoneRows.Next() {
							var questID uint32
							var zoneOrSort int64
							if zoneRows.Scan(&questID, &zoneOrSort) == nil && zoneOrSort >= 0 {
								zoneCounts[uint32(zoneOrSort)]++
							}
						}
						zoneRows.Close()
						for zone, count := range zoneCounts {
							s.setAchievementCriteria(criteriaTypeCompleteQuestsInZone, zone, count)
						}
					}
				}
			}
		}
	}

	// LEARN_SPELL (AchievementMgr.cpp:1882-1887 login case): every known
	// spell re-derives; C++ HasSpell counts disabled-but-known spells, so
	// no Disabled filter here.
	for _, sp := range s.player.Spells {
		if sp.ID != 0 {
			s.updateAchievementCriteria(criteriaTypeLearnSpell, sp.ID, 1)
		}
	}

	// EXPLORE_AREA (AchievementMgr.cpp:1874-1907): every explored overlay
	// re-derives from the PLAYER_EXPLORED_ZONES bits.
	if s.server.Data != nil {
		achievementIndex.mu.RLock()
		exploreZones := make(map[uint32][]uint32, len(achievementIndex.exploreByZone))
		for areaID, ids := range achievementIndex.exploreByZone {
			cp := make([]uint32, len(ids))
			copy(cp, ids)
			exploreZones[areaID] = cp
		}
		achievementIndex.mu.RUnlock()
		for areaID, criteriaIDs := range exploreZones {
			areaBit, _, found, err := s.server.Data.AreaTableInfo(areaID)
			if err != nil || !found || areaBit < 0 {
				continue
			}
			bit := uint32(areaBit)
			offset := bit / 32
			if offset >= playerExploredZonesCount {
				continue
			}
			if s.player.ExploredZones[offset]&(uint32(1)<<(bit%32)) == 0 {
				continue
			}
			for _, criteriaID := range criteriaIDs {
				achievementIndex.mu.RLock()
				criterion, has := achievementIndex.byID[criteriaID]
				achievementIndex.mu.RUnlock()
				if !has {
					continue
				}
				if _, done := s.earnedAchievements[criterion.AchievementID]; done {
					continue
				}
				s.completeExploreCriteria(ctx, criterion)
			}
		}
	}

	// GAIN_REPUTATION + honored/revered/exalted/known-faction counts
	// (AchievementMgr.cpp:967-1020): one fireReputationCriteria per
	// positive faction re-derives its standing and all four counts; a
	// player with no positive standing has nothing to set.
	for _, rep := range s.player.Reputations {
		if total := totalReputationStanding(rep); total > 0 {
			s.fireReputationCriteria(rep.FactionID, total)
		}
	}

	// BUY_BANK_SLOT, EARN_HONORABLE_KILL, HIGHEST_GOLD_VALUE_OWNED
	// (AchievementMgr.cpp:964-966, 1052-1058): absolute state values.
	if s.player.BankBagSlots > 0 {
		s.setAchievementCriteria(criteriaTypeBuyBankSlot, 0, uint32(s.player.BankBagSlots))
	}
	if s.player.TotalKills > 0 {
		s.setAchievementCriteria(criteriaTypeEarnHonorableKill, 0, s.player.TotalKills)
	}
	if s.player.Money > 0 {
		s.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, s.player.Money)
	}

	// HIGHEST_TEAM_RATING / HIGHEST_PERSONAL_RATING (AchievementMgr.cpp:
	// 1085-1135 login case): the criteria asset is the team type
	// (DBCStructure.h:115-118), one row per arena team.
	if cdb := s.server.CharactersStore; cdb != nil && cdb.DB != nil {
		rows, err := cdb.DB.QueryContext(ctx, `SELECT atm.personalRating, at.type, at.rating
			FROM arena_team_member atm JOIN arena_team at ON at.arenaTeamId = atm.arenaTeamId
			WHERE atm.guid = ?`, s.playerGUID)
		if err == nil {
			for rows.Next() {
				var personalRating, teamType, teamRating uint32
				if rows.Scan(&personalRating, &teamType, &teamRating) != nil {
					continue
				}
				if teamRating > 0 {
					s.setAchievementCriteria(criteriaTypeHighestTeamRating, teamType, teamRating)
				}
				if personalRating > 0 {
					s.setAchievementCriteria(criteriaTypeHighestPersonalRating, teamType, personalRating)
				}
			}
			rows.Close()
		}
	}

	// LEARN_SKILLLINE_SPELLS / LEARN_SKILL_LINE (AchievementMgr.cpp:
	// 999-1007, 1021-1040): known spells per skill line, counted the C++
	// way — one per spell whose SkillLineAbility rows name the line.
	if s.server.Data != nil {
		skillLines := make(map[uint32]bool)
		achievementIndex.mu.RLock()
		for _, criterion := range achievementIndex.byType[criteriaTypeLearnSkillLineSpells] {
			skillLines[criterion.Asset] = true
		}
		for _, criterion := range achievementIndex.byType[criteriaTypeLearnSkillLine] {
			skillLines[criterion.Asset] = true
		}
		achievementIndex.mu.RUnlock()
		for skillID := range skillLines {
			var count uint32
			for _, sp := range s.player.Spells {
				if sp.ID == 0 {
					continue
				}
				abilities, ok, _ := s.server.Data.SkillLineAbilities(sp.ID)
				if !ok {
					continue
				}
				for _, ab := range abilities {
					if ab.SkillLine == skillID {
						count++
						break
					}
				}
			}
			if count == 0 {
				continue
			}
			s.setAchievementCriteria(criteriaTypeLearnSkillLineSpells, skillID, count)
			s.setAchievementCriteria(criteriaTypeLearnSkillLine, skillID, count)
		}
	}

	// COMPLETE_ACHIEVEMENT (AchievementMgr.cpp:932-933): at login the
	// earned map is loaded, so metas whose sub-achievement is earned
	// complete; after a reset the map is empty and this is a no-op.
	achievementIndex.mu.RLock()
	metaCriteria := achievementIndex.byType[criteriaTypeCompleteAchievement]
	achievementIndex.mu.RUnlock()
	for _, criterion := range metaCriteria {
		if _, earned := s.earnedAchievements[criterion.Asset]; earned {
			s.updateAchievementCriteria(criteriaTypeCompleteAchievement, criterion.Asset, 1)
		}
	}

	// EARN_ACHIEVEMENT_POINTS (AchievementMgr.cpp:1075-1084): sum of the
	// earned achievements' points, set last like C++'s type order.
	var points uint32
	achievementIndex.mu.RLock()
	for id := range s.earnedAchievements {
		if entry, ok := achievementIndex.achieveByID[id]; ok {
			points += entry.Points
		}
	}
	achievementIndex.mu.RUnlock()
	if points > 0 {
		s.setAchievementCriteria(criteriaTypeEarnAchievementPoints, 0, points)
	}
}

// grantAchievementRewardTitle mirrors the title arm of
// AchievementMgr::CompletedAchievement and its LoadFromDB retroactive
// leg (AchievementMgr.cpp:620-624, 1533-1540): the achievement_reward
// TitleA/TitleH pair, indexed by team (Alliance 0, Horde 1) except
// achievement 1793, which indexes by native gender. Player::SetTitle
// (Player.cpp:24814) is a no-op when the MaskID bit is already set,
// so the retroactive login pass only fires for titles the character
// is still missing.
func (s *session) grantAchievementRewardTitle(achievementID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil ||
		s.server.WorldStore == nil || s.server.WorldStore.DB == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	var titleA, titleH uint32
	if err := s.server.WorldStore.DB.QueryRowContext(context.Background(),
		"SELECT COALESCE(TitleA, 0), COALESCE(TitleH, 0) FROM achievement_reward WHERE ID = ?",
		achievementID).Scan(&titleA, &titleH); err != nil {
		return
	}
	titles := [2]uint32{titleA, titleH}
	idx := int(teamForRace(s.player.Race))
	if achievementID == 1793 && s.player.Gender <= 1 {
		idx = int(s.player.Gender)
	}
	titleID := titles[idx]
	if titleID == 0 {
		return
	}
	title, found, err := s.server.Data.CharTitle(titleID)
	if err != nil || !found {
		return
	}
	if word := title.MaskID / 32; int(word) < len(s.player.KnownTitles) {
		if s.player.KnownTitles[word]&(uint32(1)<<(title.MaskID%32)) == 0 {
			s.player.KnownTitles[word] |= uint32(1) << (title.MaskID % 32)
			s.persistTitles(context.Background(), s)
			packet := protocol.NewBuffer(8)
			packet.WriteU32(title.MaskID)
			packet.WriteU32(1) // 1 - earned, 0 - lost
			_ = s.write(uint16(protocol.OpcodeSMSG_TITLE_EARNED), packet.Bytes(), true)
		}
	}
}

// grantEarnedAchievementTitles is the LoadFromDB retroactive leg: every
// already-earned achievement whose reward title the character is
// missing grants it at login, in achievement-ID order.
func (s *session) grantEarnedAchievementTitles() {
	if s == nil || s.player == nil {
		return
	}
	ids := make([]uint32, 0, len(s.earnedAchievements))
	for id := range s.earnedAchievements {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		s.grantAchievementRewardTitle(id)
	}
}

// broadcastRealmFirstAchievement mirrors the realm-first arm of
// AchievementMgr::SendAchievementEarned (AchievementMgr.cpp:684-698):
// SMSG_SERVER_FIRST_ACHIEVEMENT carries the earner's name (C-string), the
// raw player GUID, the achievement ID, and a link-type flag. It goes to the
// whole realm: linkType=1 for the earner's team (clickable chat link),
// linkType=0 for the other team (plain string).
func (s *session) broadcastRealmFirstAchievement(achievementID uint32) {
	if s == nil || s.server == nil || s.player == nil {
		return
	}
	team := teamForRace(s.player.Race)
	for linkTeam := uint32(0); linkTeam < 2; linkTeam++ {
		packet := protocol.NewBuffer(0)
		packet.WriteCString(s.player.Name)
		packet.WriteU64(s.playerGUID)
		packet.WriteU32(achievementID)
		if linkTeam == team {
			packet.WriteU32(1)
		} else {
			packet.WriteU32(0)
		}
		s.server.broadcastToTeam(uint16(protocol.OpcodeSMSG_SERVER_FIRST_ACHIEVEMENT), packet.Bytes(), linkTeam)
	}
}

// achievementCriteriaCount is used by tests to inspect the index size.
func achievementCriteriaCount() int {
	achievementIndex.mu.RLock()
	defer achievementIndex.mu.RUnlock()
	return len(achievementIndex.byID)
}

// creditBGObjectiveCapture mirrors the reference BG_OBJECTIVE_CAPTURE
// achievement credit (AchievementMgr::UpdateAchievementCriteria with
// ACHIEVEMENT_CRITERIA_TYPE_BG_OBJECTIVE_CAPTURE): the player whose assault
// completed the objective gains progress for that objective id.
func (s *Server) creditBGObjectiveCapture(playerGUID uint64, objectiveID uint32) {
	if playerGUID == 0 {
		return
	}
	sess := s.findSessionByGUID(playerGUID)
	if sess == nil || sess.player == nil {
		return
	}
	sess.updateAchievementCriteria(criteriaTypeBGObjective, objectiveID, 1)
}

// creditHonorableKill is a deliberate no-op: the honorable-kill chain is
// centralized in killPlayer (rewardPlayerKillAtDeath below), mirroring
// Unit::Kill's single RewardPlayerAndGroupAtKill call (Unit.cpp:11275).
// The melee/ranged/spell/Lua-Kill call sites that still invoke this
// helper all zero the victim's health and call killPlayer with the same
// killer immediately after, so crediting here as well would double the
// honor, quest credit and KILLED_BY_PLAYER criteria; crediting only
// here (the old model) missed pet, DoT, damage-shield and split-damage
// player kills, which reach killPlayer without passing a call site.
func (s *Server) creditHonorableKill(killer, victim *session) {
}

// rewardPlayerKillAtDeath is the player-victim arm of Unit::Kill's
// reward block (Unit.cpp:11208-11275) plus its achievement tail
// (Unit.cpp:11459-11464), run once from killPlayer for every lethal
// path when the killer resolves to a player other than the victim:
// SMSG_PARTYKILLLOG to the killer's group (direct to a solo killer),
// then KillRewarder (KillRewarder.cpp:210-256) — each group member at
// group reward distance (the killer always counts) gains honor divided
// by the counted group size and KilledPlayerCredit quest progress,
// dead-at-distance members quest credit only (_RewardHonor's IsAlive
// gate, KillRewarder.cpp:134-138) — and finally the victim's
// KILLED_BY_PLAYER criteria, unconditional on honorability, unless the
// attacker was a creature (creatureAttacker, the KILLED_BY_CREATURE
// latch) whose owner session is merely the reward player. C++ nulls a
// cross-map attacker (Unit.cpp:11159-11160): a direct player attacker
// on another map/instance earns nothing here (killPlayer has already
// nulled it), but a creature attacker in the victim's map keeps its
// owner as the reward player however far away the owner stands
// (Unit.cpp:11164-11275) — so the cross-map gate applies only when
// the attacker was the player itself. There is no duel gate in
// KillRewarder or the criteria tail; same-team honor is refused inside
// rewardHonorKillGroup, as in Player::RewardHonor.
func (s *Server) rewardPlayerKillAtDeath(ctx context.Context, killer, victim *session, creatureAttacker bool) {
	if s == nil || killer == nil || victim == nil || killer == victim {
		return
	}
	if killer.player == nil || victim.player == nil {
		return
	}
	if !creatureAttacker && (killer.player.Map != victim.player.Map || killer.player.InstanceID != victim.player.InstanceID) {
		return
	}
	killLog := protocol.NewBuffer(16)
	killLog.WriteU64(killer.playerGUID)
	killLog.WriteU64(victim.playerGUID)
	if killer.groupID != 0 {
		s.broadcastToGroup(killer.groupID, uint16(protocol.OpcodeSMSG_PARTYKILLLOG), killLog.Bytes())
	} else {
		_ = killer.write(uint16(protocol.OpcodeSMSG_PARTYKILLLOG), killLog.Bytes(), true)
	}
	dungeon := false
	if s.Data != nil {
		if mapInfo, found, err := s.Data.Map(victim.player.Map); err == nil && found {
			dungeon = mapInfo.IsDungeon()
		}
	}
	victimTarget := combatTarget{GUID: victim.playerGUID, Map: victim.player.Map, InstanceID: victim.player.InstanceID, X: victim.player.X, Y: victim.player.Y, Z: victim.player.Z, CombatReach: victim.player.CombatReach}
	// KillRewarder::_InitGroupData/_RewardGroup (KillRewarder.cpp:99-128,
	// 236-256): recipients are the killer plus every member at group
	// reward distance; the honor divisor counts the killer plus the
	// alive members at distance.
	recipients := []*session{killer}
	count := uint32(1)
	if group := s.getGroup(killer.groupID); group != nil {
		s.groupsMu.RLock()
		members := append([]groupMember(nil), group.Members...)
		s.groupsMu.RUnlock()
		recipients = recipients[:0]
		count = 0
		seen := make(map[uint64]struct{}, len(members))
		add := func(member *session, isKiller bool) {
			if member == nil || member.player == nil {
				return
			}
			if _, dup := seen[member.playerGUID]; dup {
				return
			}
			seen[member.playerGUID] = struct{}{}
			if !isKiller && !s.atGroupKillRewardDistance(member, victimTarget, dungeon, victim.player.InstanceID) {
				return
			}
			recipients = append(recipients, member)
			if isKiller || !member.isDeadOrGhost() {
				count++
			}
		}
		killerFound := false
		for _, member := range members {
			isKiller := member.GUID == killer.playerGUID
			if isKiller {
				killerFound = true
			}
			add(s.findSessionByGUID(member.GUID), isKiller)
		}
		if !killerFound {
			add(killer, true)
		}
	}
	if count == 0 {
		count = 1
	}
	for _, member := range recipients {
		// KillRewarder::_RewardPlayer (KillRewarder.cpp:210-212): the
		// isBattleGround flag is false from Unit::Kill, so honor and
		// player-kill quest credit run in battlegrounds too (the
		// quest helper's own BG gate is a pre-existing Go delta).
		if !member.isDeadOrGhost() {
			member.rewardHonorKillGroup(ctx, victim, count)
		}
		member.creditPlayerKillQuest(ctx)
	}
	if !creatureAttacker {
		victim.creditKilledByPlayerCriteria(killer)
	}
}

// creditKilledByPlayerCriteria mirrors the KILLED_BY_PLAYER tail of
// Unit::Kill (Unit.cpp:11463): UpdateAchievementCriteria(type, 1,
// attacker->GetTeam()) — miscValue1 is the fixed 1, miscValue2 the
// attacker's C++ Team (ALLIANCE 469 / HORDE 67, SharedDefines.h:800-801;
// effectiveTeamFor's 0/1 domain compares equal exactly when the C++
// values do). The type is not misc-value-keyed, so every criterion of
// the type advances by 1 (AchievementMgr.cpp:804-805); the one
// team-sensitive arm is CanUpdateCriteria's achievement-318 gate
// (AchievementMgr.cpp:1821-1825): no credit when the attacker is on
// the victim's own team.
func (s *session) creditKilledByPlayerCriteria(attacker *session) {
	if s.player == nil || s.server == nil || attacker == nil || attacker.player == nil {
		return
	}
	if chatGMMode(s) {
		return
	}
	if s.earnedAchievements == nil {
		s.earnedAchievements = make(map[uint32]uint32)
	}
	if s.criteriaProgress == nil {
		s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	}
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	matched := append([]achievementCriteriaEntry(nil), achievementIndex.byType[criteriaTypeKilledByPlayer]...)
	achievementIndex.mu.RUnlock()
	sameTeam := effectiveTeamFor(attacker.player) == effectiveTeamFor(s.player)
	for _, criterion := range matched {
		if criterion.AchievementID == 318 && sameTeam {
			continue
		}
		s.applyCriteriaProgress(criterion, 1, 1)
	}
}

// rewardHonorKillGroup is Player::RewardHonor's player-victim arm
// (Player.cpp:6865-7022) with KillRewarder's group size: the honor
// chain of rewardHonorKill (commands_honor.go, the count-1 command
// form) plus the groupsize division (Player.cpp:6978-6979) ahead of
// the honor-gain aura and world-rate folds. Kept beside the kill
// centralization because commands_honor.go's helper takes no count.
func (s *session) rewardHonorKillGroup(ctx context.Context, victim *session, groupCount uint32) {
	if s.player == nil || victim == nil || victim.player == nil || victim == s {
		return
	}
	if s.inArenaNow() {
		return
	}
	if s.hasAura(honorAuraInactiveID) {
		return
	}
	s.updateHonorFields()
	if victim.hasAuraType(spellAuraNoPVPCredit) {
		return
	}
	if effectiveTeamFor(s.player) == effectiveTeamFor(victim.player) && s.server.Config.GameType != 16 {
		return
	}
	killerLevel := s.player.Level
	killerGrey := uint8(grayLevel(uint32(killerLevel)))
	victimLevel := victim.player.Level
	if victimLevel <= killerGrey {
		return
	}
	var victimGUID uint64
	var victimRank uint32
	switch title := victim.player.ChosenTitle; {
	case title == 0:
		victimGUID = 0
	case title < 15:
		victimGUID = victim.playerGUID
		victimRank = title + 4
	case title < 29:
		victimGUID = victim.playerGUID
		victimRank = title - 14 + 4
	default:
		victimGUID = 0
	}
	honorF := math.Ceil(1.55 * float64(killerLevel) * float64(victimLevel-killerGrey) / float64(killerLevel-killerGrey))
	// ApplyModUInt32Value(PLAYER_FIELD_KILLS, 1, true) (Player.cpp:6939)
	// increments the whole packed field, so today's half carries into
	// yesterday's at 65536 rather than saturating.
	s.player.TodayKills++
	if s.player.TodayKills == 0 {
		s.player.YesterdayKills++
	}
	s.player.TotalKills++
	s.updateAchievementCriteriaWithTarget(criteriaTypeHonorableKill, 0, 1, victim)
	s.setAchievementCriteria(criteriaTypeEarnHonorableKill, 0, s.player.TotalKills)
	if s.areaID > 0 {
		s.updateAchievementCriteriaWithTarget(criteriaTypeHKAtArea, s.areaID, 1, victim)
	}
	s.updateAchievementCriteria(criteriaTypeHKClass, uint32(victim.player.Class), 1)
	s.updateAchievementCriteria(criteriaTypeHKRace, uint32(victim.player.Race), 1)
	s.updateAchievementCriteriaWithTarget(criteriaTypeSpecialPvPKill, 0, 1, victim)
	if groupCount > 1 {
		honorF /= float64(groupCount)
	}
	honorF *= 1 + float64(s.maxPositiveAuraModifier(spellAuraModHonorGainPct))/100
	honorF *= s.honorRate()
	s.grantHonor(ctx, int32(honorF), victimGUID, victimRank)
}

// exploreArea mirrors Player::CheckAreaExploreAndOutdoor (Player.cpp:6537): set
// the AreaTable AreaBit in the PLAYER_EXPLORED_ZONES bitfield (persisted to
// characters.exploredZones), push the changed field to the client, and
// complete every EXPLORE_AREA criteria whose WorldMapOverlay covers the area
// (AchievementMgr.cpp:1881 match semantics).
func (s *session) exploreArea(ctx context.Context, areaID uint32) {
	if s.player == nil || s.server == nil || s.server.Data == nil || areaID == 0 || s.player.Health == 0 || s.player.PlayerFlags&playerFlagGhost != 0 || s.player.TaxiPath != "" {
		return
	}
	// Player::CheckAreaExploreAndOutdoor (Player.cpp:6541-6542): a player who
	// is not outdoors sheds OUTDOORS_ONLY auras (mounts) every position
	// update, even in already-explored areas — this arm runs ahead of the
	// area-exploration below, against the freshly resolved areaID (s.areaID
	// is not updated until after exploreArea returns). The vmap indoorCheck
	// config has no Go model; area flags are the non-WMO fallback.
	outdoors := true
	if area, found, areaErr := s.server.Data.Area(areaID); areaErr == nil && found {
		outdoors = area.Flags&(areaFlagInside|areaFlagOutside) != areaFlagInside
	}
	if !outdoors {
		s.removeAurasWithAttribute(spellAttr0OutdoorsOnly)
	}
	areaBit, explorationLevel, found, err := s.server.Data.AreaTableInfo(areaID)
	if err != nil || !found || areaBit < 0 {
		return
	}
	bit := uint32(areaBit)
	offset := bit / 32
	if offset >= playerExploredZonesCount {
		return
	}
	mask := uint32(1) << (bit % 32)
	if s.player.ExploredZones[offset]&mask != 0 {
		return // already explored
	}
	s.player.ExploredZones[offset] |= mask
	s.persistExploredZones(ctx)
	s.sendPlayerValuesUpdate(map[int]uint32{playerExploredZonesStart + int(offset): s.player.ExploredZones[offset]})

	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	criteriaIDs := make([]uint32, len(achievementIndex.exploreByZone[areaID]))
	copy(criteriaIDs, achievementIndex.exploreByZone[areaID])
	achievementIndex.mu.RUnlock()

	if s.earnedAchievements == nil {
		s.earnedAchievements = make(map[uint32]uint32)
	}
	if s.criteriaProgress == nil {
		s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	}
	for _, criteriaID := range criteriaIDs {
		achievementIndex.mu.RLock()
		criterion, has := achievementIndex.byID[criteriaID]
		achievementIndex.mu.RUnlock()
		if !has {
			continue
		}
		if _, done := s.earnedAchievements[criterion.AchievementID]; done {
			continue
		}
		s.completeExploreCriteria(ctx, criterion)
	}
	if explorationLevel > 0 {
		xp := s.calculateExplorationXP(ctx, explorationLevel)
		if xp > 0 {
			s.grantXP(ctx, xp)
		}
		packet := protocol.NewBuffer(8)
		packet.WriteU32(areaID)
		packet.WriteU32(xp)
		_ = s.write(uint16(protocol.OpcodeSMSG_EXPLORATION_EXPERIENCE), packet.Bytes(), true)
	}
	s.debug("area explored", "account", s.accountName, "area", areaID, "criteria", len(criteriaIDs))
}

// completeExploreCriteria sets one EXPLORE_AREA criterion to 1, the
// shared tail of exploreArea and checkAllAchievementCriteria: no row is
// created when the counter is already 1 (AchievementMgr::SetCriteriaProgress
// skips the no-change update, AchievementMgr.cpp:1395-1399).
func (s *session) completeExploreCriteria(ctx context.Context, criterion achievementCriteriaEntry) {
	if s.criteriaProgress == nil {
		s.criteriaProgress = make(map[uint32]*criteriaProgressState)
	}
	progress := s.criteriaProgress[criterion.ID]
	if progress == nil {
		progress = &criteriaProgressState{CriteriaID: criterion.ID}
		s.criteriaProgress[criterion.ID] = progress
	}
	if progress.Counter >= 1 {
		return
	}
	progress.Counter = 1
	progress.Date = uint32(time.Now().Unix())
	s.sendCriteriaUpdate(progress)
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx,
			"REPLACE INTO character_achievement_progress (guid, criteria, counter, date) VALUES (?, ?, 1, ?)",
			s.playerGUID, criterion.ID, progress.Date)
	}
	s.stopTimedAchievement(criterion.ID)
	s.checkAchievementComplete(criterion.AchievementID)
}

func (s *session) calculateExplorationXP(ctx context.Context, explorationLevel int32) uint32 {
	level := uint32(s.player.Level)
	maxLevel := s.server.Config.MaxPlayerLevel
	if maxLevel == 0 {
		maxLevel = 80
	}
	if explorationLevel <= 0 || level == 0 || level >= maxLevel {
		return 0
	}
	difference := int32(level) - explorationLevel
	baseLevel := uint32(explorationLevel)
	percent := int32(100)
	if difference < -5 {
		baseLevel = level + 5
	} else if difference > 5 {
		percent -= (difference - 5) * 5
		if percent < 0 {
			percent = 0
		}
	}
	baseXP := s.server.baseXPForLevel(ctx, baseLevel)
	if difference > 5 {
		baseXP = baseXP * uint32(percent) / 100
	}
	xp := uint32(float64(baseXP) * s.server.Config.XPRateExplore)
	if ratio := s.server.Config.MinDiscoveredScaledXpRatio; ratio > 0 {
		minScaledXP := uint32(float64(s.server.baseXPForLevel(ctx, uint32(explorationLevel)))*s.server.Config.XPRateExplore) * uint32(ratio) / 100
		if minScaledXP > xp {
			xp = minScaledXP
		}
	}
	return xp
}

func serializeExploredZones(values [playerExploredZonesCount]uint32) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.FormatUint(uint64(value), 10)
	}
	return strings.Join(parts, " ") + " "
}

// persistExploredZones writes the explored bitfield in TrinityCore's decimal-list format.
func (s *session) persistExploredZones(ctx context.Context) {
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx,
		"UPDATE characters SET exploredZones = ? WHERE guid = ?", serializeExploredZones(s.player.ExploredZones), s.playerGUID)
}

// loadExploredZones reads the TrinityCore decimal-list bitfield at login.
func (s *session) loadExploredZones(ctx context.Context) {
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.player == nil {
		return
	}
	var serialized string
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx,
		"SELECT COALESCE(exploredZones, '') FROM characters WHERE guid = ?", s.playerGUID).Scan(&serialized); err != nil {
		return
	}
	// Object::_LoadIntoDataField (Object.cpp:595-613): a token count
	// other than PLAYER_EXPLORED_ZONES_SIZE loads nothing at all; a
	// bad token stops the load with earlier words already applied.
	fields := strings.Fields(serialized)
	if len(fields) != playerExploredZonesCount {
		return
	}
	for i, field := range fields {
		value, err := strconv.ParseUint(field, 10, 32)
		if err != nil {
			return
		}
		s.player.ExploredZones[i] = uint32(value)
	}
}

// creditBattlegroundWin mirrors the reference WIN_BG criteria credit at
// battleground end: Battleground::EndBattleground iterates m_Players
// (Battleground.cpp:724-802), the roster, not the map — a sim-accepted
// roster member holds no BG map yet, so the old map scan missed their
// win/complete credit while crediting on-map bystanders. The audience is
// bgRewardTargets (entered InProgress or WaitLeave slots): every end arm
// flips slots to WaitLeave before crediting.
func (s *Server) creditBattlegroundWin(mapID, winningTeam uint32) uint64 {
	// The battleground statistics row lands first, as in C++ (the
	// EndBattleground insert runs ahead of the player loop); WSG ties
	// arrive here as team 2 and record a neutral row, as in C++.
	// Returns the statistics row id for the per-player rows
	// (recordBattlegroundPlayerStats), 0 when it did not land.
	bgStatsID := s.recordBattlegroundStats(mapID, winningTeam)
	var allParticipants, winners []*session
	for _, sess := range s.bgRewardTargets(mapID) {
		allParticipants = append(allParticipants, sess)
		if teamForRace(sess.player.Race) == winningTeam {
			winners = append(winners, sess)
		}
	}
	for _, sess := range allParticipants {
		sess.updateAchievementCriteria(criteriaTypeCompleteBattleground, mapID, 1)
	}
	for _, sess := range winners {
		sess.updateAchievementCriteria(criteriaTypeWinBG, mapID, 1)
	}
	return bgStatsID
}

// creditArenaParticipants mirrors PLAY_ARENA / WIN_ARENA / WIN_RATED_ARENA
// at arena end: the arena-end criteria arms iterate GetPlayers()
// (Arena.cpp:265-282), the roster, not the map — a sim-accepted roster
// member holds no arena map yet, so the old map scan missed their play/win
// credit while crediting map bystanders (and resetting their no-lose
// criteria) who never played. Killing-blow criteria are NOT credited here —
// C++ has no arena-end GET_KILLING_BLOWS leg; the per-kill Unit::Kill leg
// (creditKillingBlowCriteria) is the only source.
func (s *Server) creditArenaParticipants(arena *arenaBattlegroundState, winners map[uint64]struct{}) {
	mapID := arena.MapID
	for _, sess := range s.arenaRosterSessions(arena) {
		sess.updateAchievementCriteria(criteriaTypePlayArena, mapID, 1)
		if _, won := winners[sess.playerGUID]; won {
			sess.updateAchievementCriteria(criteriaTypeWinArena, mapID, 1)
			sess.updateAchievementCriteria(criteriaTypeWinRatedArena, 0, 1)
		} else {
			sess.resetAchievementCriteriaByCondition(criteriaConditionNoLose, 0, false)
		}
	}
}
