package world

import (
	"context"
	"database/sql"
	"fmt"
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
	changed    bool
}

// achievementReward is one achievement_reward row (AchievementReward).
type achievementReward struct {
	titles                     [2]uint32
	item, sender, mailTemplate uint32
	subject, body              string
}

type achievementRewardText struct {
	subject, body string
}

type achievementRuntime struct {
	mu            sync.RWMutex
	byTypeAsset   map[uint64][]achievementCriteriaEntry // key: type<<32 | asset
	byTimedEvent  map[uint64][]achievementCriteriaEntry // key: startEvent<<32 | startAsset
	byType        map[uint32][]achievementCriteriaEntry
	byCondition   map[uint32][]achievementCriteriaEntry // key: condition type
	criteriaData  map[uint32][]criteriaDataEntry        // key: criteria_id
	byID          map[uint32]achievementCriteriaEntry
	byAchieve     map[uint32][]achievementCriteriaEntry
	byReferenced  map[uint32][]uint32 // referenced achievement ID -> parent achievement IDs (m_AchievementListByReferencedId)
	achieveByID   map[uint32]achievementEntry
	disabled      map[uint32]struct{}
	quests        map[uint32]criteriaQuest
	rewards       map[uint32]achievementReward
	rewardLocales map[uint32]map[string]achievementRewardText
	loaded        bool
}

var achievementIndex = &achievementRuntime{
	byTypeAsset:  make(map[uint64][]achievementCriteriaEntry),
	byTimedEvent: make(map[uint64][]achievementCriteriaEntry),
	byType:       make(map[uint32][]achievementCriteriaEntry),
	byCondition:  make(map[uint32][]achievementCriteriaEntry),
	criteriaData: make(map[uint32][]criteriaDataEntry),
	byID:         make(map[uint32]achievementCriteriaEntry),
	byAchieve:    make(map[uint32][]achievementCriteriaEntry),
	byReferenced: make(map[uint32][]uint32),
	achieveByID:  make(map[uint32]achievementEntry),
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
		criteriaTypeCompleteAchievement,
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

// loadAchievementIndex builds the criteria/achievement index from the DBC
// stores and database once per process.
func (s *Server) loadAchievementIndex() {
	achievementIndex.mu.RLock()
	loaded := achievementIndex.loaded
	achievementIndex.mu.RUnlock()
	if loaded {
		return
	}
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
				achievementIndex.byType[criterionType] = append(achievementIndex.byType[criterionType], entry)
				if criterionType == criteriaTypeExplore {
					areas, _, _ := s.Data.WorldMapOverlayAreas(asset)
					for j, area := range areas {
						repeated := area == 0
						for _, earlier := range areas[:j] {
							repeated = repeated || earlier == area
						}
						if !repeated {
							key := typeAssetKey(criterionType, area)
							achievementIndex.byTypeAsset[key] = append(achievementIndex.byTypeAsset[key], entry)
						}
					}
				} else if criteriaStoredByMiscValue(criterionType) {
					key := typeAssetKey(criterionType, asset)
					achievementIndex.byTypeAsset[key] = append(achievementIndex.byTypeAsset[key], entry)
				}
				if reqType1 != 0 {
					achievementIndex.byCondition[reqType1] = append(achievementIndex.byCondition[reqType1], entry)
				}
				if reqType2 != 0 && reqType2 != reqType1 {
					achievementIndex.byCondition[reqType2] = append(achievementIndex.byCondition[reqType2], entry)
				}
				if startTimer != 0 {
					timedKey := typeAssetKey(startEvent, startAsset)
					achievementIndex.byTimedEvent[timedKey] = append(achievementIndex.byTimedEvent[timedKey], entry)
				}
				achievementIndex.byID[id] = entry
				achievementIndex.byAchieve[achievementID] = append(achievementIndex.byAchieve[achievementID], entry)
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
				// LoadAchievementReferenceList corrects the map of
				// "Once Bitten, Twice Shy (10 player)" to Icecrown Citadel.
				if id == 4539 {
					instanceID = 631
				}
				achievementIndex.achieveByID[id] = achievementEntry{ID: id, Faction: faction, InstanceID: instanceID, Title: title, Category: category, Points: points, Flags: flags, MinimumCriteria: minimum, SharesCriteria: shares}
				if shares != 0 {
					achievementIndex.byReferenced[shares] = append(achievementIndex.byReferenced[shares], id)
				}
			}
		}
	}
	achievementIndex.disabled = s.loadDisabledCriteria()
	achievementIndex.criteriaData = s.loadCriteriaData(achievementIndex.byID)
	s.reportMissingCriteriaData()
	achievementIndex.rewards = s.loadAchievementRewards(achievementIndex.achieveByID)
	achievementIndex.rewardLocales = s.loadAchievementRewardLocales(achievementIndex.rewards)
	achievementIndex.loaded = true
}

// loadAchievementState reads character_achievement and progress rows for a
// player, mirroring AchievementMgr::LoadFromDB.
func (s *session) loadAchievementState(ctx context.Context) {
	earned, progress := make(map[uint32]uint32), make(map[uint32]*criteriaProgressState)
	s.server.loadAchievementIndex()
	achievementIndex.mu.RLock()
	validateAchievements, validateCriteria := len(achievementIndex.achieveByID) != 0, len(achievementIndex.byID) != 0
	achievementIndex.mu.RUnlock()
	var unknown []uint32
	if cdb := s.server.CharactersStore; cdb != nil && cdb.DB != nil {
		rows, err := cdb.DB.QueryContext(ctx, "SELECT achievement, date FROM character_achievement WHERE guid = ?", s.playerGUID)
		if err == nil {
			for rows.Next() {
				var id, date uint32
				if rows.Scan(&id, &date) != nil {
					continue
				}
				if _, found := achievementIndex.achievement(id); found || !validateAchievements {
					earned[id] = date
				}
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
				achievementIndex.mu.RLock()
				criteria, found := achievementIndex.byID[id]
				achievementIndex.mu.RUnlock()
				if !found && validateCriteria {
					unknown = append(unknown, id)
					continue
				}
				if criteria.StartTimer > 0 && int64(date)+int64(criteria.StartTimer) < time.Now().Unix() {
					continue
				}
				progress[id] = &criteriaProgressState{CriteriaID: id, Counter: counter, Date: date}
			}
			rows.Close()
		}
		for _, id := range unknown {
			if s.server.Logger != nil {
				s.server.Logger.Error("unknown achievement criteria removed from character_achievement_progress", "criteria", id)
			}
			_, _ = cdb.ExecStatement(ctx, "CHAR_DEL_INVALID_ACHIEV_PROGRESS_CRITERIA", id)
		}
	}
	s.achievementMu.Lock()
	s.earnedAchievements, s.criteriaProgress, s.changedAchievements = earned, progress, nil
	s.achievementMu.Unlock()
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

// realmAchievementCompleted mirrors the CONDITION_REALM_ACHIEVEMENT arm of
// ConditionMgr::IsFitToRequirements via AchievementGlobalMgr::IsRealmCompleted.
func (s *session) realmAchievementCompleted(achievementID uint32) bool {
	if s == nil || s.server == nil {
		return false
	}
	s.server.loadAchievementIndex()
	achievement, found := achievementIndex.achievement(achievementID)
	return found && s.server.realmAchievementHeld(achievement)
}

// writeAllAchievementData mirrors AchievementMgr::BuildAllDataPacket
// (AchievementMgr.cpp:1597-1627): earned block, -1 separator, progress block, -1 separator.
func (s *session) writeAllAchievementData(packet *protocol.Buffer) {
	s.server.loadAchievementIndex()
	s.achievementMu.Lock()
	defer s.achievementMu.Unlock()
	ids := make([]uint32, 0, len(s.earnedAchievements))
	for id := range s.earnedAchievements {
		if achievement, found := achievementIndex.achievement(id); found && achievement.Flags&achievementFlagHidden == 0 {
			ids = append(ids, id)
		}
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
}

// sendAllAchievementData mirrors AchievementMgr::SendAllAchievementData.
func (s *session) sendAllAchievementData() {
	if s.player == nil || s.server == nil {
		return
	}
	packet := protocol.NewBuffer(256)
	s.writeAllAchievementData(packet)
	_ = s.write(uint16(protocol.OpcodeSMSG_ALL_ACHIEVEMENT_DATA), packet.Bytes(), true)
}

// handleQueryInspectAchievements answers CMSG_QUERY_INSPECT_ACHIEVEMENTS with
// the target's achievement state, mirroring RespondInspectAchievements
// (packed target GUID, earned block, -1, progress block, -1).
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
	packet := protocol.NewBuffer(256)
	packet.WritePackedGUID(targetGUID)
	targetSession.writeAllAchievementData(packet)
	return s.write(uint16(protocol.OpcodeSMSG_RESPOND_INSPECT_ACHIEVEMENTS), packet.Bytes(), true) == nil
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

// updateAchievementCriteria is updateCriteria for the call sites that hold an
// asset and an amount: the amount is miscValue1 when the type has no asset.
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
	if asset == 0 {
		s.updateCriteria(criterionType, quantity, 0, criteriaRef{})
		return
	}
	s.updateCriteria(criterionType, asset, quantity, criteriaRef{})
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

// setAchievementCriteria is updateCriteria for the call sites that report a
// state change. Only the highest-value types take the value from the caller,
// the others read it from the player (AchievementMgr.cpp:838-1133).
func (s *session) setAchievementCriteria(criterionType, asset, value uint32) {
	switch criterionType {
	case criteriaTypeHighestAuctionBid, criteriaTypeHighestAuctionSold, criteriaTypeHighestHitDealt,
		criteriaTypeHighestHitReceived, criteriaTypeHighestHealCasted, criteriaTypeHighestHealingRecv:
		s.updateCriteria(criterionType, value, 0, criteriaRef{})
	case criteriaTypeHighestTeamRating, criteriaTypeHighestPersonalRating:
		s.updateCriteria(criterionType, value, asset, criteriaRef{})
	default:
		s.updateCriteria(criterionType, asset, 0, criteriaRef{})
	}
}

// Timed criteria engine, mirroring AchievementMgr::StartTimedAchievement,
// UpdateTimedAchievements, and RemoveTimedAchievement (AchievementMgr.cpp:1461).
// Timed types from DBCEnums.h: 1 event, 2 quest accept, 5 spell cast,
// 6 spell target, 7 creature kill, 9 item use. Starting arms a StartTimer-
// second deadline; expiry resets the criteria progress and notifies the client
// with SMSG_CRITERIA_DELETED.
const (
	timedTypeEvent       = 1
	timedTypeQuest       = 2
	timedTypeSpellCast   = 5
	timedTypeSpellTarget = 6
	timedTypeCreature    = 7
	timedTypeItem        = 9
)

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
	criterias := achievementIndex.byCondition[condition]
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
		achievement, found := achievementIndex.achievement(criterion.AchievementID)
		if !found || !evenIfComplete && s.criterionCompleted(criterion, achievement) || s.hasAchieved(achievement.ID) {
			continue
		}
		s.removeCriteriaProgress(criterion.ID)
	}
}

// completeAchievement mirrors AchievementMgr::CompletedAchievement
// (AchievementMgr.cpp:1503-1579): the announcement, the realm first, the meta
// and point criteria, then the reward title and mail.
func (s *session) completeAchievement(achievementID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.cannotEarnAchievements() {
		return
	}
	s.server.loadAchievementIndex()
	achievement, found := achievementIndex.achievement(achievementID)
	if !found || achievement.Flags&achievementFlagCounter != 0 {
		return
	}
	now := uint32(time.Now().Unix())
	s.achievementMu.Lock()
	if _, done := s.earnedAchievements[achievementID]; done {
		s.achievementMu.Unlock()
		return
	}
	if s.earnedAchievements == nil {
		s.earnedAchievements = make(map[uint32]uint32)
	}
	if s.changedAchievements == nil {
		s.changedAchievements = make(map[uint32]uint32)
	}
	s.earnedAchievements[achievementID], s.changedAchievements[achievementID] = now, now
	s.achievementMu.Unlock()
	s.sendAchievementEarned(achievement, now)
	s.debug("achievement earned", "account", s.accountName, "guid", s.playerGUID, "achievement", achievementID)
	if achievement.Flags&achievementFlagRealmFirst != 0 {
		s.server.setRealmAchievementHeld(achievement)
	}
	s.updateCriteria(criteriaTypeCompleteAchievement, achievementID, 0, criteriaRef{})
	s.updateCriteria(criteriaTypeEarnAchievementPoints, achievement.Points, 0, criteriaRef{})
	titleIndex := effectiveTeamFor(s.player)
	if achievementID == 1793 {
		titleIndex = uint32(s.player.Gender)
	}
	s.grantAchievementRewardTitle(achievementID, titleIndex)
	s.sendAchievementRewardMail(achievementID)
}

// sendAchievementEarned mirrors AchievementMgr::SendAchievementEarned
// (AchievementMgr.cpp:664-714): the BROADCAST_TEXT_ACHIEVEMENT_EARNED (29245)
// line to the guild, the realm-first broadcast or the same line to players in
// say range, then SMSG_ACHIEVEMENT_EARNED in say range.
func (s *session) sendAchievementEarned(achievement achievementEntry, now uint32) {
	if s.playerLoading || achievement.Flags&achievementFlagHidden != 0 {
		return
	}
	ctx, sayRange := context.Background(), float64(s.server.Config.ChatListenRangeSay)
	row, found := s.server.lookupBroadcastText(ctx, 29245)
	chatPacket := func(chatType uint8, locale uint8) []byte {
		return protocol.BuildAchievementChatMessage(chatType, row.language, s.playerGUID, s.server.broadcastTextGetText(ctx, 29245, row, locale, s.player.Gender), s.chatTag(), achievement.ID)
	}
	if s.player.GuildID != 0 && found {
		s.server.sessionsMu.RLock()
		targets := make([]*session, 0, 8)
		for value := range s.server.sessions {
			if value == s || !value.authed || !value.worldReady.Load() || value.player == nil || value.player.GuildID != s.player.GuildID {
				continue
			}
			targets = append(targets, value)
		}
		s.server.sessionsMu.RUnlock()
		packets := make(map[uint8][]byte)
		for _, target := range targets {
			locale := uint8(target.locale)
			if packets[locale] == nil {
				packets[locale] = chatPacket(chatGuildAchieve, locale)
			}
			_ = target.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), packets[locale], true)
		}
	}
	if achievement.Flags&achievementFlagRealmFirst != 0 {
		s.broadcastRealmFirstAchievement(achievement.ID)
	} else if found {
		s.server.unitTalkFanout(uint16(protocol.OpcodeSMSG_MESSAGECHAT), s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, s.currentPlayerPhaseMask(), sayRange, float64(s.player.CombatReach), func(locale uint8) []byte { return chatPacket(chatAchievement, locale) })
	}
	packet := protocol.NewBuffer(24)
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU32(achievement.ID)
	packet.WritePackedTime(time.Unix(int64(now), 0))
	packet.WriteU32(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_ACHIEVEMENT_EARNED), packet.Bytes(), true)
	s.server.broadcastToSetWithin(uint16(protocol.OpcodeSMSG_ACHIEVEMENT_EARNED), packet.Bytes(), s.player.Map, s.player.InstanceID, s.player.X, s.player.Y, s.player.Z, sayRange, s)
}

// resetAchievements mirrors AchievementMgr::Reset (AchievementMgr.cpp:486-508):
// SMSG_ACHIEVEMENT_DELETED per earned achievement and SMSG_CRITERIA_DELETED
// per criteria progress row, then both maps cleared, both DB tables wiped,
// and the state-derived criteria re-filled by checkAllAchievementCriteria.
// The .reset achievements command shares this helper for online targets.
func (s *session) resetAchievements(ctx context.Context) {
	if s == nil {
		return
	}
	s.achievementMu.Lock()
	earned, progress := s.earnedAchievements, s.criteriaProgress
	s.earnedAchievements, s.criteriaProgress, s.changedAchievements = make(map[uint32]uint32), make(map[uint32]*criteriaProgressState), nil
	s.achievementMu.Unlock()
	for id := range earned {
		packet := protocol.NewBuffer(4)
		packet.WriteU32(id)
		_ = s.write(uint16(protocol.OpcodeSMSG_ACHIEVEMENT_DELETED), packet.Bytes(), true)
	}
	for id := range progress {
		packet := protocol.NewBuffer(4)
		packet.WriteU32(id)
		_ = s.write(uint16(protocol.OpcodeSMSG_CRITERIA_DELETED), packet.Bytes(), true)
	}
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_ = s.server.CharactersStore.RunTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_DEL_CHAR_ACHIEVEMENT", s.playerGUID); err != nil {
				return err
			}
			_, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_DEL_CHAR_ACHIEVEMENT_PROGRESS", s.playerGUID)
			return err
		})
	}
	s.checkAllAchievementCriteria()
}

// checkAllAchievementCriteria mirrors AchievementMgr::CheckAllAchievementCriteria
// (AchievementMgr.cpp:740-745): every type is updated with no values, so only
// the state-derived types change.
func (s *session) checkAllAchievementCriteria() {
	for criterionType := uint32(0); criterionType < CriteriaTypeCount; criterionType++ {
		s.updateCriteria(criterionType, 0, 0, criteriaRef{})
	}
}

// grantAchievementRewardTitle mirrors the title arm of
// AchievementMgr::CompletedAchievement and its LoadFromDB retroactive
// leg (AchievementMgr.cpp:620-624, 1533-1540): the achievement_reward
// TitleA/TitleH pair is indexed by team, or by native gender for the one
// achievement with gender titles. Player::SetTitle (Player.cpp:24814) is a
// no-op when the MaskID bit is already set, so the retroactive login pass
// only fires for titles the character is still missing.
func (s *session) grantAchievementRewardTitle(achievementID, index uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	achievementIndex.mu.RLock()
	reward, found := achievementIndex.rewards[achievementID]
	achievementIndex.mu.RUnlock()
	if !found || index > 1 || reward.titles[index] == 0 {
		return
	}
	title, found, err := s.server.Data.CharTitle(reward.titles[index])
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
	s.achievementMu.Lock()
	ids := make([]uint32, 0, len(s.earnedAchievements))
	for id := range s.earnedAchievements {
		ids = append(ids, id)
	}
	s.achievementMu.Unlock()
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		s.grantAchievementRewardTitle(id, teamForRace(s.player.Race))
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
	team := effectiveTeamFor(s.player)
	for _, link := range []uint32{1, 0} {
		packet := protocol.NewBuffer(0)
		packet.WriteCString(s.player.Name)
		packet.WriteU64(s.playerGUID)
		packet.WriteU32(achievementID)
		packet.WriteU32(link)
		if link == 0 {
			team = 1 - team
		}
		s.server.broadcastToTeam(uint16(protocol.OpcodeSMSG_SERVER_FIRST_ACHIEVEMENT), packet.Bytes(), team)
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
		// player-kill quest credit run in battlegrounds too.
		if !member.isDeadOrGhost() {
			member.rewardHonorKillGroup(ctx, victim, count)
		}
		member.creditPlayerKillQuest(ctx)
	}
	if !creatureAttacker {
		// KILLED_BY_PLAYER (Unit.cpp:11463) with the attacker's team in miscValue2.
		victim.updateCriteria(criteriaTypeKilledByPlayer, 1, effectiveTeamFor(killer.player), criteriaRef{})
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
	honorF := honorableKillHonor(killerLevel, killerGrey, victimLevel)
	// ApplyModUInt32Value(PLAYER_FIELD_KILLS, 1, true) (Player.cpp:6939)
	// increments the whole packed field, so today's half carries into
	// yesterday's at 65536 rather than saturating.
	s.player.TodayKills++
	if s.player.TodayKills == 0 {
		s.player.YesterdayKills++
	}
	s.player.TotalKills++
	s.creditHonorKillCriteria(victim)
	s.grantHonor(ctx, s.foldKillHonor(honorF, groupCount), victimGUID, victimRank)
	s.grantPvPToken(ctx)
}

// creditHonorKillCriteria is the criteria chain of Player::RewardHonor (Player.cpp:6942-6947).
func (s *session) creditHonorKillCriteria(victim *session) {
	s.updateCriteria(criteriaTypeEarnHonorableKill, 0, 0, criteriaRef{})
	s.updateCriteria(criteriaTypeHKClass, uint32(victim.player.Class), 0, criteriaRef{})
	s.updateCriteria(criteriaTypeHKRace, uint32(victim.player.Race), 0, criteriaRef{})
	s.updateCriteria(criteriaTypeHKAtArea, s.areaID, 0, criteriaRef{})
	s.updateCriteria(criteriaTypeHonorableKill, 1, 0, criteriaRef{player: victim})
	s.updateCriteria(criteriaTypeSpecialPvPKill, 1, 0, criteriaRef{player: victim})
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
	// area-exploration below. Outdoors is the full-terrain m_outdoors twin (isOutdoors).
	if s.server.Config.VMapIndoorCheck && !s.isOutdoors() {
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
	s.updateCriteria(criteriaTypeExplore, areaID, 0, criteriaRef{})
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
	s.debug("area explored", "account", s.accountName, "area", areaID)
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
	for _, sess := range s.bgRewardTargets(mapID) {
		if teamForRace(sess.player.Race) == winningTeam {
			sess.updateAchievementCriteria(criteriaTypeWinBG, mapID, 1)
		}
		sess.updateAchievementCriteria(criteriaTypeCompleteBattleground, mapID, 1)
	}
	return bgStatsID
}

// creditArenaParticipants mirrors the criteria of the rated arena end
// (Arena.cpp:255-282), which runs over GetPlayers(), the roster, not the map:
// winners are credited with the personal rating they had before the match,
// everybody else loses the "no lose" progress. Skirmishes credit nothing.
func (s *Server) creditArenaParticipants(arena *arenaBattlegroundState, winners map[uint64]struct{}) {
	slot := arenaTeamSlotByType(uint32(arena.ArenaType))
	for _, sess := range s.arenaRosterSessions(arena) {
		if _, won := winners[sess.playerGUID]; !won {
			sess.resetAchievementCriteriaByCondition(criteriaConditionNoLose, 0, false)
			continue
		}
		rating := uint32(1)
		if field := int(slot)*7 + 6; field < len(sess.player.ArenaTeamInfo) {
			rating = max(1, sess.player.ArenaTeamInfo[field])
		}
		sess.updateCriteria(criteriaTypeWinRatedArena, rating, 0, criteriaRef{})
		sess.updateCriteria(criteriaTypeWinArena, arena.MapID, 0, criteriaRef{})
	}
}
