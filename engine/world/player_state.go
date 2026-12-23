package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	playerValuesCount                             = 1326
	objectFieldType                               = 2
	objectFieldEntry                              = 3
	objectFieldScale                              = 4
	unitFieldCharm                                = 6 // UNIT_FIELD_CHARM: charmed-unit GUID (Unit.h:1159)
	unitFieldSummon                               = 8
	unitFieldCritter                              = 10 // UNIT_FIELD_CRITTER: vanity-pet GUID mirror (Unit.h:1155)
	unitFieldTarget                               = 18
	unitFieldChannelObject                        = 20
	unitFieldChannelSpell                         = 22
	unitFieldBytes0                               = 23 // UNIT_FIELD_BYTES_0: Race, Class, Gender, PowerType
	unitFieldHealth                               = 24
	unitFieldPower1                               = 25
	unitFieldFlags2                               = 60
	unitFieldAuraState                            = 61 // UNIT_FIELD_AURASTATE = OBJECT_END + 0x37 (UpdateFields.h:119)
	unitFieldHoverHeight                          = 146
	unitFieldLevel                                = 54
	unitFieldFaction                              = 55
	unitByte2FlagSanctuary                 uint32 = 0x08
	unitFieldFlags                                = 59
	unitFieldAttackTime                           = 62
	unitFieldAttackTimeOffhand                    = 63
	unitFieldBoundingRadius                       = 65
	unitFieldCombatReach                          = 66
	unitFieldDisplayID                            = 67
	unitFieldNativeDisplayID                      = 68
	unitFieldNPCEmoteState                        = 83 // UNIT_NPC_EMOTESTATE = OBJECT_END + 0x4D (UpdateFields.h:140)
	unitFieldPlayerFlags                          = 150
	unitFieldPlayerBytes                          = 153
	unitFieldPlayerBytes2                         = 154
	unitFieldPlayerBytes3                         = 155
	unitFieldGuildID                              = 151
	unitFieldGuildRank                            = 152
	unitFieldGuildTimestamp                       = 157
	unitFieldXP                                   = 634
	unitFieldNextLevelXP                          = 635
	unitFieldCoinage                              = 1170
	playerFieldRestStateExperience                = 1169
	unitFieldMaxLevel                             = 1279
	playerFieldKnownTitles                        = 626
	unitFieldKnownCurrencies                      = 632
	playerFieldBytes2                             = 1229
	unitFieldWatchedFaction                       = 1230
	unitFieldChosenTitle                          = 321
	playerFieldFakeInebriation                    = 322
	unitFieldAmmoID                               = 1198
	unitFieldPlayerSelfResSpell                   = 1199 // PLAYER_SELF_RES_SPELL = UNIT_END + 0x041B
	playerFieldKills                              = 1225 // PLAYER_FIELD_KILLS = UNIT_END + 0x0435
	playerFieldTodayContribution                  = 1226 // PLAYER_FIELD_TODAY_CONTRIBUTION = UNIT_END + 0x0436
	playerFieldYesterdayContribution              = 1227 // PLAYER_FIELD_YESTERDAY_CONTRIBUTION = UNIT_END + 0x0437
	playerFieldLifetimeHonorableKills             = 1228 // PLAYER_FIELD_LIFETIME_HONORABLE_KILLS = UNIT_END + 0x0438
	playerFieldHonorCurrency                      = 1277 // PLAYER_FIELD_HONOR_CURRENCY = UNIT_END + 0x0469
	playerFieldArenaCurrency                      = 1278 // PLAYER_FIELD_ARENA_CURRENCY = UNIT_END + 0x046A
	playerFieldArenaTeamInfoStart                 = 1256 // PLAYER_FIELD_ARENA_TEAM_INFO_1_1 = UNIT_END + 0x0454
	playerFieldDuelArbiter                        = 148  // PLAYER_DUEL_ARBITER = UNIT_END + 0x0000 (Size 2)
	playerFieldDuelTeam                           = 156  // PLAYER_DUEL_TEAM = UNIT_END + 0x0008 (Size 1)
	playerFieldFarsight                           = 624  // PLAYER_FARSIGHT = UNIT_END + 0x01DC (Size 2, PRIVATE)
	playerExploredZonesStart                      = 1041 // PLAYER_EXPLORED_ZONES_1 = UNIT_END + 0x037D
	playerExploredZonesCount                      = 128
	playerQuestLogStart                           = 158 // PLAYER_QUEST_LOG_1_1; stride 5 per TC MAX_QUEST_OFFSET
	playerQuestLogSlots                           = 25
	playerSkillInfoStart                          = 636
	playerMaxSkills                               = 127
	playerFieldTrackCreatures                     = 1022 // PLAYER_TRACK_CREATURES = UNIT_END + 0x036A (UpdateFields.h:344), PRIVATE
	playerFieldTrackResources                     = 1023 // PLAYER_TRACK_RESOURCES = UNIT_END + 0x036B (UpdateFields.h:345), PRIVATE
	playerVisibleItemStart                        = 283
	playerVisibleItemCount                        = 19
	unitFieldMaxHealth                            = 32
	unitFieldMaxPower1                            = 33
	unitFieldRangedAttackTime                     = 64
	unitFieldMinDamage                            = 70
	unitFieldMaxDamage                            = 71
	unitFieldMinOffhandDamage                     = 72
	unitFieldMaxOffhandDamage                     = 73
	unitModCastSpeed                              = 80
	unitFieldStat0                                = 84 // Strength
	unitFieldStat1                                = 85 // Agility
	unitFieldStat2                                = 86 // Stamina
	unitFieldStat3                                = 87 // Intellect
	unitFieldStat4                                = 88 // Spirit
	unitFieldPosStat0                             = 89
	unitFieldNegStat0                             = 94
	unitFieldResistances                          = 99  // 99..105 (Physical/Armor, Holy, Fire, Nature, Frost, Shadow, Arcane)
	unitFieldResistanceBuffModsPositive           = 106 // UNIT_FIELD_RESISTANCEBUFFMODSPOSITIVE = OBJECT_END + 0x64 (106..112), PRIVATE|OWNER
	unitFieldResistanceBuffModsNegative           = 113 // UNIT_FIELD_RESISTANCEBUFFMODSNEGATIVE = OBJECT_END + 0x6B (113..119), PRIVATE|OWNER
	unitFieldBaseMana                             = 120
	unitFieldBaseHealth                           = 121
	unitFieldAttackPower                          = 123
	unitFieldAttackPowerMods                      = 124
	unitFieldAttackPowerMultiplier                = 125
	unitFieldRangedAttackPower                    = 126
	unitFieldRangedAttackPowerMods                = 127
	unitFieldRangedAttackPowerMultiplier          = 128
	unitFieldMinRangedDamage                      = 129
	unitFieldMaxRangedDamage                      = 130
	unitFieldPowerRegenFlat                       = 40   // UNIT_FIELD_POWER_REGEN_FLAT_MODIFIER = OBJECT_END + 0x22 (UpdateFields.h:112), mana slot
	unitFieldPowerRegenInterrupted                = 47   // UNIT_FIELD_POWER_REGEN_INTERRUPTED_FLAT_MODIFIER = OBJECT_END + 0x29 (UpdateFields.h:113), mana slot
	unitFieldPowerCostModifier                    = 131  // 131..137 UNIT_FIELD_POWER_COST_MODIFIER = OBJECT_END + 0x7D (UpdateFields.h:170), PRIVATE|OWNER
	unitFieldPowerCostMultiplier                  = 138  // 138..144 UNIT_FIELD_POWER_COST_MULTIPLIER = OBJECT_END + 0x84 (UpdateFields.h:171), PRIVATE|OWNER
	playerCharacterPoints1                        = 1020 // Free talent points
	playerCharacterPoints2                        = 1021
	playerBlockPercentage                         = 1024
	playerDodgePercentage                         = 1025
	playerParryPercentage                         = 1026
	playerExpertise                               = 1027
	playerOffhandExpertise                        = 1028
	playerCritPercentage                          = 1029
	playerRangedCritPercentage                    = 1030
	playerOffhandCritPercentage                   = 1031
	playerSpellCritPercentage1                    = 1032 // 1032..1038
	playerShieldBlock                             = 1039
	playerFieldModDamageDonePos                   = 1171 // 1171..1177
	playerFieldModDamageDoneNeg                   = 1178 // 1178..1184
	playerFieldModDamageDonePct                   = 1185 // 1185..1191
	playerFieldModHealingDonePos                  = 1192
	playerFieldModHealingPct                      = 1193
	playerFieldModHealingDonePct                  = 1194
	playerFieldModTargetResistance                = 1195
	playerFieldModTargetPhysicalResistance        = 1196
	playerFieldCombatRating1                      = 1231 // 1231..1255
	playerInventoryStart                          = 324
	playerInventoryCount                          = 150
	playerBuybackPriceStart                       = 1201
	playerBuybackTimestampStart                   = 1213
	playerDailyQuestsStart                        = 1280
	playerDailyQuestsCount                        = 25
	playerRuneRegenStart                          = 1305
	playerFieldNoReagentCost1                     = 1309 // PLAYER_NO_REAGENT_COST_1..3 (UpdateFields.h:388), PRIVATE
	playerPetSpellPower                           = 1325 // PLAYER_PET_SPELL_POWER (UpdateFields.h:391), PRIVATE
	unitFlagPlayerControlled               uint32 = 0x00000008
	unitFlagMount                          uint32 = 0x08000000
	unitFlagSkinnable                      uint32 = 0x04000000
	unitFlag2RegeneratePower               uint32 = 0x00000800
	unitFlag2DisarmOffhand                 uint32 = 0x00000080 // UNIT_FLAG2_DISARM_OFFHAND (UnitDefines.h:168)
	unitFlag2DisarmRanged                  uint32 = 0x00000400 // UNIT_FLAG2_DISARM_RANGED (UnitDefines.h:170)
	unitFlag2DisableTurn                   uint32 = 0x00008000 // UNIT_FLAG2_DISABLE_TURN (UnitDefines.h:175)
	unitFlag2ComprehendLang                uint32 = 0x00000008 // UNIT_FLAG2_COMPREHEND_LANG (UnitDefines.h:164)
	unitFlag2MirrorImage                   uint32 = 0x00000010 // UNIT_FLAG2_MIRROR_IMAGE (UnitDefines.h:165)
	unitFlag2ForceMovement                 uint32 = 0x00000040 // UNIT_FLAG2_FORCE_MOVEMENT (UnitDefines.h:167)
	unitFlagInCombat                       uint32 = 0x00080000
	unitFlagNonAttackable                  uint32 = 0x00000002 // UNIT_FLAG_NON_ATTACKABLE (UnitDefines.h:125)
	unitFlagImmuneToNPC                    uint32 = 0x00000200 // UNIT_FLAG_IMMUNE_TO_NPC (UnitDefines.h:133)
	unitFlagImmuneToPC                     uint32 = 0x00000100 // UNIT_FLAG_IMMUNE_TO_PC (UnitDefines.h:132)
	unitFlagImmune                         uint32 = 0x80000000 // UNIT_FLAG_IMMUNE (UnitDefines.h:155)
	unitFlagNotAttackable1                 uint32 = 0x00000080 // UNIT_FLAG_NOT_ATTACKABLE_1 (UnitDefines.h:131)
	unitFlagUnk29                          uint32 = 0x20000000 // UNIT_FLAG_UNK_29 (UnitDefines.h:153)
	unitFlag2FeignDeath                    uint32 = 0x00000001 // UNIT_FLAG2_FEIGN_DEATH (UnitDefines.h:161)
	unitFlag2AllowCheatSpells              uint32 = 0x00040000 // UNIT_FLAG2_ALLOW_CHEAT_SPELLS (UnitDefines.h:178)
	unitFlagLooting                        uint32 = 0x00000400 // UNIT_FLAG_LOOTING (UnitDefines.h:134)
	unitFlagPreparation                    uint32 = 0x00000020 // UNIT_FLAG_PREPARATION (UnitDefines.h:129)
	unitFlagCannotSwim                     uint32 = 0x00004000 // UNIT_FLAG_CANNOT_SWIM (UnitDefines.h:138)
	unitFlagPetInCombat                    uint32 = 0x00000800 // UNIT_FLAG_PET_IN_COMBAT (UnitDefines.h:135)
	unitFlagRename                         uint32 = 0x00000010 // UNIT_FLAG_RENAME (UnitDefines.h:128)
	unitFlagSwimming                       uint32 = 0x00008000 // UNIT_FLAG_SWIMMING (UnitDefines.h:139)
	unitFlag2SwimDeny                      uint32 = 0x01000000 // UNIT_FIELD_FLAGS_2 bit read raw by Unit::CanSwim (Unit.cpp:13324)
)

// questCompleteStateFlag sets the per-slot complete bit the client reads
// from PLAYER_QUEST_LOG_x_2 (nonzero marks objectives complete).
func questCompleteStateFlag(status int64) uint32 {
	if status == questStatusComplete {
		return 1
	}
	if status == 5 {
		return 2
	}
	return 0
}

// questLogEntry mirrors one PLAYER_QUEST_LOG slot: quest id, state byte,
// four objective counters packed into two uint32 fields and the timer.
type questLogEntry struct {
	QuestID     uint32
	State       uint32
	Timer       uint32
	Counters    [4]uint16
	ItemCounts  [6]uint16
	PlayerCount uint16
	Explored    bool
}

type playerSkill struct {
	Skill uint16
	Step  uint16
	Value uint16
	Max   uint16
	Bonus uint16
}

type playerState struct {
	GUID      uint64
	Selection uint64
	PetGUID   uint64
	PetNumber uint32
	// ObjectSlots mirrors Unit::m_ObjectSlot[4] (Unit.h): the GUIDs of the
	// game objects summoned by SPELL_EFFECT_SUMMON_OBJECT_SLOT1-4 (104-107),
	// used to despawn the previous object when the slot is recast.
	ObjectSlots [4]uint64
	CritterGUID uint64
	// CharmedGUID is UNIT_FIELD_CHARM (Unit.cpp:6215/6248 SetCharm
	// charmer-side write): the unit this player currently charms.
	CharmedGUID uint64
	// CharmerGUID is UNIT_FIELD_CHARMEDBY (Unit.cpp:6229/6253 SetCharm
	// victim-side write): the unit currently charming this player,
	// 0 when uncharmed. CharmOldFaction is Unit::_oldFactionId
	// (Unit.cpp:11830 bank, :11949-11956 restore; 0 = RestoreFaction
	// race leg) and CharmType the SetCharmedBy CharmType
	// (creaturemotion.go charmType values). The charmed faction itself
	// rides FactionOverride so effectiveFactionTemplate reads it live;
	// CharmPrevFactionOverride* banks the override state the charm
	// displaced so uncharm restores it exactly. Session-only: charm
	// auras do not survive relog.
	CharmerGUID                  uint64
	CharmOldFaction              uint32
	CharmType                    uint8
	CharmPrevFactionOverride     uint32
	CharmPrevFactionOverrideSet  bool
	CharmPrevFactionRaceOverride uint8
	CharmPrevFactionRaceOverSet  bool
	CharmOldPVPFlags             uint8 // UNIT_BYTES_2 PvP byte bank (SetCharm overwrites it with the charmer's, Unit.cpp:6227)
	CritterPetID                 uint32
	// SummonedByGUID is the Unit::SetOwnerGUID write target
	// (UNIT_FIELD_SUMMONEDBY, UpdateFields.h:90): the session-only
	// owner GUID, which the values builder mirrors into field 14;
	// 0 is the C++ default for a player never assigned an owner.
	SummonedByGUID uint64
	// WaterWalking is the Unit::SetWaterWalking script flag
	// (Unit.cpp:13755, Player.cpp:26891): session-only, like
	// SummonedByGUID — login recomputes the flag from auras only,
	// so a script-set value does not survive a relog. The
	// sanitizeMovementFlags gate honors it alongside the aura
	// and ghost legs.
	WaterWalking bool
	// Hovering is the Unit::SetHover script flag (Unit.cpp:13779,
	// Player.cpp:26874): session-only, like WaterWalking above —
	// login recomputes the flag from auras only, so a script-set
	// value does not survive a relog. The sanitizeMovementFlags
	// gate honors it alongside the aura leg.
	Hovering bool
	// FeatherFalling is the Unit::SetFeatherFall script flag
	// (Unit.cpp:13767, Player.cpp:26908): session-only, like
	// WaterWalking above — login recomputes the flag from auras
	// only, so a script-set value does not survive a relog. The
	// sanitizeMovementFlags gate honors it alongside the aura leg.
	FeatherFalling bool
	// ThreatMgr is the player's Unit::m_threatManager (Unit.h:1827):
	// every Unit carries one, including players — but a player can
	// never hold refs in it (ThreatManager::CanHaveThreatList,
	// ThreatManager.cpp:156-160, "only creatures can have threat
	// list"), so player AddThreat takes the combat-state-only leg
	// and never populates this field. Kept for shape parity.
	ThreatMgr *ThreatManager
	Name      string
	Race      uint8
	// FactionRaceOverride is the SetFactionForRace race (Player.cpp:6636):
	// the faction template and team read from this race instead of Race
	// while FactionRaceOverrideSet, for the session only (login recomputes
	// from Race, Player.cpp:17517).
	FactionRaceOverride    uint8
	FactionRaceOverrideSet bool
	FactionOverride        uint32 // direct SetFaction value (UnitMethods.h:1553), session-only
	FactionOverrideSet     bool   // true while a direct SetFaction override stands
	PhaseMaskOverride      uint32 // direct .modify phase value (cs_modify.cpp:833), session-only
	PhaseMaskOverrideSet   bool   // true while a .modify phase override stands
	PowerTypeOverride      uint8  // direct SetPowerType value (UnitMethods.h:1721), session-only
	PowerTypeOverrideSet   bool   // true while a direct SetPowerType override stands
	Class                  uint8
	Gender                 uint8
	ArenaFaction           uint8 // PLAYER_BYTES_3 arena-faction byte (Player.h:388, offset 3), written by SetBGTeam (Player.cpp:22458-22461): 1 alliance, 0 horde, 1 after the SetBGTeam(0) leave reset; session-only, creation resets it to 0, never persisted
	Skin                   uint8
	Face                   uint8
	HairStyle              uint8
	HairColor              uint8
	FacialStyle            uint8
	BankBagSlots           uint8
	RestState              uint8
	Level                  uint8
	TotalPlayedTime        uint32
	LevelPlayedTime        uint32
	RestBonus              float32
	LogoutTime             int64
	LogoutResting          bool
	StableSlots            uint8
	TaxiPath               string
	XP                     uint32
	Money                  uint32
	PlayerFlags            uint32
	DynamicFlags           uint32
	GuildID                uint32
	GuildRank              uint8
	Map                    uint32
	InstanceID             uint32
	InstanceModeMask       uint32
	X                      float32
	Y                      float32
	Z                      float32
	Orientation            float32
	LfgEntryPointMap       uint32
	LfgEntryPointX         float32
	LfgEntryPointY         float32
	LfgEntryPointZ         float32
	LfgEntryPointO         float32
	ExtraFlags             uint32
	ActiveCheats           uint32
	AtLogin                uint32
	Zone                   uint32
	Health                 uint32
	MaxHealth              uint32
	HealthLoaded           bool
	// LastSanctuaryTime mirrors Unit::m_lastSanctuaryTime (Unit.h:1459),
	// stamped by Spell::EffectSanctuary (SpellEffects.cpp:3778): in-flight
	// (delayed) non-positive missiles launched at or before this time
	// fizzle on this player (DoTargetSpellHit, Spell.cpp:2403). Game ms
	// from gameTimeMS; zero means no sanctuary recorded.
	LastSanctuaryTime uint32
	repopOnLogin      bool
	debugAreaTriggers bool // Player::isDebugAreaTriggers (Player.h:2159): .debug areatriggers toggle (cs_debug.cpp:432); HandleAreaTriggerOpcode reports reached triggers (MiscHandler.cpp:675)
	// loadedCorpseRow is set by restoreLoadedCorpseState's dead arm when the
	// corpse table still holds a row for the player: Player::LoadCorpse
	// (Player.cpp:18301-18313) keeps that row as-is (reclaim delay counts
	// from its original time, PvP type preserved), so buildPlayerRepop must
	// not convert+rewrite it at login.
	loadedCorpseRow bool
	// corpseX/Y/Z mirror Player::GetCorpse() (m_corpse): while the player is
	// dead, C++ distance checks that anchor on the player (e.g.
	// Player::IsAtGroupRewardDistance, Player.cpp:24160-24173) measure from
	// the corpse position, not the ghost position. hasCorpse is false when
	// no corpse exists (never died / corpse reclaimed), mirroring the
	// !GetCorpse() fallback to the player itself.
	// corpseMap/corpseInstanceID/corpseDisplayID/corpseOrientation complete
	// the snapshot for battleground/arena corpses, which C++ converts from
	// the in-memory corpse object (Map::ConvertCorpseToBones, Map.cpp:4627)
	// without any DB row to read back from.
	hasCorpse                   bool
	corpseX, corpseY, corpseZ   float32
	corpseMap, corpseInstanceID uint32
	corpseDisplayID             uint32
	corpseOrientation           float32
	corpsePhaseMask             uint32
	corpseBytes1, corpseBytes2  uint32
	corpseGuildID               uint32
	BaseMana                    uint32
	BaseHealth                  uint32
	ItemHealthBonus             uint32
	ItemManaBonus               uint32
	EnchantStatBonus            [5]uint32 // enchant TOTAL_VALUE stat bucket (Player.cpp:14053-14073); rebuilt in calculatePlayerStats
	EnchantResistBonus          [7]uint32 // enchant TOTAL_VALUE resistance bucket, school-indexed (Player.cpp:14020)
	TotalArmorBonus             uint32    // UNIT_MOD_ARMOR TOTAL_VALUE item leg: non-armor-class armor + ArmorDamageModifier (Player.cpp:7714-7729)
	Powers                      [7]uint32
	MaxPowers                   [7]uint32
	Cinematic                   uint32
	Movie                       uint32
	KnownCurrency               uint64
	WatchedFaction              uint32
	AmmoID                      uint32
	ChosenTitle                 uint32
	KnownTitles                 [6]uint32
	ActionBars                  uint32
	GrantableLevels             uint8
	FishingSteps                uint8
	PassOnGroupLoot             bool
	Skills                      []playerSkill
	Spells                      []learnedSpell
	Actions                     [144]uint32
	Cooldowns                   []spellCooldown
	Equipment                   string
	SheathState                 uint8
	// VirtualItemSlots carries the three UNIT_VIRTUAL_ITEM_SLOT_ID values
	// Player::SetSheath derives from the sheath state (Player.cpp:9655-9682):
	// the weapon entries shown on the sheathed/unsheathed model.
	VirtualItemSlots      [3]uint32
	PVPFlags              uint8
	CreatedByGUID         uint64 // UNIT_FIELD_CREATEDBY (Unit.h:1149): script-settable via SetCreatorGUID; 0 = Empty, the C++ default for players (Player.cpp:17901)
	StandFlags            uint8
	AuraVision            uint8
	OverrideSpellID       uint16
	NoReagentMask         [3]uint32
	TaxiMask              [taxiMaskSize]uint32
	QuestLog              [playerQuestLogSlots]questLogEntry
	MountDisplayID        uint32
	TransformDisplayID    uint32
	TransformDisplayIDSet bool  // SetDisplayId(0) is a real display write, not unset
	DisplayGender         uint8 // UNIT_FIELD_BYTES_0 gender byte from SetDisplayId model info
	DisplayGenderKnown    bool
	// NativeDisplayIDOverride is the SetNativeDisplayId value
	// (Unit.h:1476): a session-only UNIT_FIELD_NATIVEDISPLAYID
	// override; while NativeDisplayIDOverrideSet, GetNativeDisplayId
	// and the values builder read it instead of the race display.
	NativeDisplayIDOverride    uint32
	NativeDisplayIDOverrideSet bool
	ShapeshiftForm             uint8
	StandState                 uint8
	TotemSlots                 [4]uint64
	PlayerFieldBytes           uint32
	SelfResSpell               uint32
	ExploredZones              [playerExploredZonesCount]uint32
	DuelArbiter                uint64
	DuelTeam                   uint32
	FarsightGUID               uint64 // PLAYER_FARSIGHT viewpoint GUID (EffectAddFarsight); runtime-only like C++
	SeerGUID                   uint64 // Player::m_seer (Player.h:1972): the viewpoint unit/dynobj GUID, 0 = self; runtime-only
	UnitFlags                  uint32
	NPCFlags                   uint32 // live UNIT_NPC_FLAGS: player vehicle base UNIT_NPC_FLAG_PLAYER_VEHICLE while a usable seat is free (Vehicle.cpp:52-55, :508-509, :825-832; Unit.cpp:12070-12071). Runtime-only like UnitFlags.
	UnitFlags2                 uint32 // UNIT_FIELD_FLAGS_2: disarm offhand/ranged bits (UnitDefines.h:168-170)
	HomebindMap                uint32
	HomebindZone               uint32
	HomebindX                  float32
	HomebindY                  float32
	HomebindZ                  float32
	// RecallMap/RecallX/RecallY/RecallZ/RecallO/RecallSet are the
	// Player::m_recall_location twin (Player.h:2429): the login position
	// until a .go arm or the group summon overwrites it.
	RecallMap   uint32
	RecallX     float32
	RecallY     float32
	RecallZ     float32
	RecallO     float32
	RecallSet   bool
	Reputations []playerReputation
	Talents     map[uint32]uint8
	// FreeTalentPointsOverride is the SetFreeTalentPoints value
	// (Player.cpp:4087), read in place of the derived level-minus-spent
	// count while FreeTalentPointsOverrideSet, for the session only
	// (login, reset and level-up recompute, InitTalentForLevel).
	FreeTalentPointsOverride        uint32
	FreeTalentPointsOverrideSet     bool
	ResetTalentsCost                uint32
	ResetTalentsTime                uint32
	TalentGroupsCount               uint8
	ActiveTalentGroup               uint8
	QuestBonus                      uint32
	Glyphs                          [2][6]uint16
	GlyphSlots                      [6]uint32
	GlyphsEnabled                   uint32
	DailyQuests                     [playerDailyQuestsCount]uint32
	DungeonFinderQuests             map[uint32]struct{}
	LastDailyQuestTime              int64
	WeeklyQuests                    map[uint32]struct{}
	MonthlyQuests                   map[uint32]struct{}
	SeasonalQuests                  map[uint32]map[uint32]struct{}
	InventorySlots                  [playerInventoryCount]uint64
	Buyback                         [12]*buybackSlot
	Stats                           [5]uint32
	BaseStats                       [5]uint32
	// PosStatMods/NegStatMods carry the Unit::UpdateStatBuffMod
	// (Unit.cpp:5094-5151) display split: the per-stat positive and
	// negative buff modifiers (items + aura-29, times the 80/137 pct
	// factor), written to UNIT_FIELD_POSSTAT0/NEGSTAT0.
	PosStatMods                     [5]float32
	NegStatMods                     [5]float32
	MeleeCrit                       float32
	RangedCrit                      float32
	OffhandCrit                     float32
	SpellCrit                       [7]float32
	SpellDamagePositive             [7]int32
	SpellDamageNegative             [7]int32
	BlockPercentage                 float32
	DodgePercentage                 float32
	CanParry                        bool
	CanBlock                        bool
	WeaponProficiency               uint32
	ArmorProficiency                uint32
	ParryPercentage                 float32
	Expertise                       uint32
	OffhandExpertise                uint32
	Armor                           uint32
	Resistances                     [7]uint32
	Block                           uint32
	AttackPower                     uint32
	RangedAttackPower               uint32
	ItemAttackPower                 int32 // UNIT_MOD_ATTACK_POWER TOTAL_VALUE item+enchant leg (Player.cpp:7657-7664, 14184-14192); rebuilt in calculatePlayerStats
	ItemRangedAttackPower           int32 // UNIT_MOD_ATTACK_POWER_RANGED TOTAL_VALUE item+enchant leg; rebuilt in calculatePlayerStats
	BaseFeralAP                     uint32 // m_baseFeralAP (Player.h:2350): druid weapon-DPS feral AP bonus
	ItemManaRegenBonus              uint32 // m_baseManaRegen (ITEM_MOD_MANA_REGENERATION, 43)
	ItemHealthRegenBonus            uint32 // m_baseHealthRegen (ITEM_MOD_HEALTH_REGEN, 46)
	MinDamage                       float32
	MaxDamage                       float32
	AttackTime                      uint32
	// Second weapon-damage component (ItemTemplate::Damage[1]): the raw
	// range and school mask (1 << DamageType) C++ rolls separately in
	// CalculateMeleeDamage (Unit.cpp:1227-1260; Player.cpp:7832-7838).
	// MinDamage/MaxDamage already sum it (UpdateDamagePhysical,
	// StatSystem.cpp:62-92), so the swing subtracts it back out for the
	// component-0 roll. Zero when unarmed, feral, disarmed, or the
	// weapon carries no second row.
	MinSecondDamage                 float32
	MaxSecondDamage                 float32
	SecondDamageSchool              uint32
	// Primary weapon schools (1 << Damage[0].DamageType per slot,
	// Player::GetMeleeDamageSchoolMask Player.cpp:7832-7838):
	// NORMAL when unarmed, broken, non-weapon or feral.
	MainhandDamageSchool uint32
	OffhandDamageSchool  uint32
	RangedDamageSchool   uint32
	MinOffhandDamage                float32
	MaxOffhandDamage                float32
	// HasOffhandWeapon is Unit::haveOffhandWeapon (Unit.cpp:489-495)
	// via GetWeaponForAttack(OFF_ATTACK, true) (Player.cpp:10083-10109):
	// slot 16 holds a weapon-class item that is not broken. Maintained
	// by calculatePlayerStats; the Min/MaxOffhandDamage and
	// OffhandAttackTime defaults are seeded for every player and never
	// read as an off-hand weapon.
	HasOffhandWeapon                bool
	OffhandAttackTime               uint32
	MinOffhandSecondDamage          float32
	MaxOffhandSecondDamage          float32
	OffhandSecondDamageSchool       uint32
	MinRangedDamage                 float32
	MaxRangedDamage                 float32
	RawRangedMinDamage              float32
	RawRangedMaxDamage              float32
	RangedAttackTime                uint32
	ShapeshiftBaseAttackTime        uint32
	ShapeshiftBaseOffhandAttackTime uint32
	ShapeshiftBaseRangedAttackTime  uint32
	CombatRatings                   [25]uint32
	SpellPower                      uint32
	BaseSpellPower                  uint32
	SpellPenetration                uint32
	CombatReach                     float32
	AmmoDPS                         float32
	DungeonDifficulty               uint8
	RaidDifficulty                  uint8
	VehicleGUID                     uint64
	VehicleSeat                     int8
	TransportGUID                   uint64
	TransportX                      float32
	TransportY                      float32
	TransportZ                      float32
	TransportO                      float32
	TransportSeat                   int8
	ArenaPoints                     uint32
	ArenaTeamInfo                   [21]uint32
	TotalHonorPoints                uint32
	TodayHonorPoints                uint32
	YesterdayHonorPoints            uint32
	TotalKills                      uint32
	TodayKills                      uint16
	YesterdayKills                  uint16
	LastHonorUpdateTime             int64
	DrunkenState                    uint16
	FakeInebriation                 uint32
	EmoteState                      uint32 // UNIT_NPC_EMOTESTATE mirror (cs_modify.cpp HandleModifyStandStateCommand)
}

type playerReputation struct {
	FactionID uint32
	ListID    uint32
	Standing  int32
	Base      int32
	Flags     uint8
	NeedSend  bool
}

func (s *session) loadPlayerState(ctx context.Context, guid uint64) (playerState, error) {
	state := playerState{GUID: guid, Health: 1, MaxHealth: 1}
	var race, class, gender, skin, face, hairStyle, hairColor, facialStyle, level, playerFlags, mapID, extraFlags, atLogin, zone, deathExpireTime, cinematic int64
	var equipment sql.NullString
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT guid, name, race, class, gender, COALESCE(skin, 0), COALESCE(face, 0), COALESCE(hairStyle, 0), COALESCE(hairColor, 0), COALESCE(facialStyle, 0), level, playerFlags, map, position_x, position_y, position_z, orientation, extra_flags, at_login, zone, equipmentCache, death_expire_time, COALESCE(cinematic, 0) FROM characters WHERE guid = ? AND account = ?", guid, s.accountID).Scan(&state.GUID, &state.Name, &race, &class, &gender, &skin, &face, &hairStyle, &hairColor, &facialStyle, &level, &playerFlags, &mapID, &state.X, &state.Y, &state.Z, &state.Orientation, &extraFlags, &atLogin, &zone, &equipment, &deathExpireTime, &cinematic); err != nil {
		return playerState{}, err
	}
	s.deathExpireTime = ClampLoadedDeathExpireTime(time.Now().Unix(), deathExpireTime)
	state.Race, state.Class, state.Gender, state.Skin, state.Face, state.HairStyle, state.HairColor, state.FacialStyle, state.Level = uint8(race), uint8(class), uint8(gender), uint8(skin), uint8(face), uint8(hairStyle), uint8(hairColor), uint8(facialStyle), uint8(level)
	// Player::LoadFromDB (Player.cpp:17413-17424) runs the full
	// ObjectMgr::CheckPlayerName (length vs CONFIG_MIN_PLAYER_NAME, strict
	// mask, three-consecutive rule) plus the reserved-name check, not the
	// letters-only creation-mask check.
	if s.checkPlayerName(state.Name, false) != 0 || (!s.skipReservedNameCheck && s.isReservedName(ctx, state.Name)) {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET at_login = at_login | 1 WHERE guid = ?", guid)
		return playerState{}, fmt.Errorf("invalid character name for guid %d", guid)
	}
	if state.Gender > 2 {
		return playerState{}, fmt.Errorf("invalid character gender for guid %d", guid)
	}
	if valid, _ := s.server.raceDefinition(state.Race); !valid {
		return playerState{}, fmt.Errorf("invalid character race for guid %d", guid)
	}
	if valid, _ := s.server.classDefinition(state.Class); !valid {
		return playerState{}, fmt.Errorf("invalid character class for guid %d", guid)
	}
	// Player::LoadFromDB (Player.cpp:17440-17446): GetPlayerInfo(race, class)
	// returns null for an invalid pair. playercreateinfo carries one row per
	// creatable race/class pair; probe it when the world DB is available.
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var pair int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM playercreateinfo WHERE race = ? AND class = ?", state.Race, state.Class).Scan(&pair); errors.Is(err, sql.ErrNoRows) {
			return playerState{}, fmt.Errorf("invalid character race/class for guid %d", guid)
		}
	}
	var bannedGUID uint64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT guid FROM character_banned WHERE guid = ? AND active = 1 LIMIT 1", guid).Scan(&bannedGUID); err == nil {
		return playerState{}, fmt.Errorf("banned character for guid %d", guid)
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) && !missingTable(err) {
		return playerState{}, err
	}
	if s.server.Data != nil {
		if valid, known, appearanceErr := s.server.Data.ValidateAppearance(state.Race, state.Class, state.Gender, state.HairStyle, state.HairColor, state.Face, state.FacialStyle, state.Skin, false); appearanceErr == nil && known && !valid {
			return playerState{}, fmt.Errorf("invalid character appearance for guid %d", guid)
		}
	}
	state.PlayerFlags, state.Map, state.ExtraFlags, state.AtLogin, state.Zone, state.Cinematic = uint32(playerFlags), uint32(mapID), uint32(extraFlags), uint32(atLogin), uint32(zone), uint32(cinematic)
	if state.AtLogin&uint32(atLoginRename) != 0 {
		return playerState{}, fmt.Errorf("character %d requires a rename", guid)
	}
	if equipment.Valid {
		state.Equipment = equipment.String
	}
	state.Equipment = s.loadEquipmentCache(ctx, guid, state.Equipment)
	// TrinityCore LoadFromDB/InitStatsForLevel cleans transient player flags
	// (AFK/DND/GM/GHOST) before GM state is re-applied from extra_flags per
	// GM.LoginState (0 off, 1 on, 2 saved state).
	transient := uint32(playerFlagGroupLeader | playerFlagAFK | playerFlagDND | playerFlagGM | playerFlagGhost | playerFlagAllowOnlyAbility)
	state.PlayerFlags &= ^transient
	restoreGMState := false
	if s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
		restoreGMState, _ = accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionRestoreSavedGMState)
	}
	if restoreGMState {
		loginState := 2
		if s.server.Config.GMLoginState >= 0 && s.server.Config.GMLoginState <= 2 {
			loginState = s.server.Config.GMLoginState
		}
		if loginState == 1 || (loginState == 2 && state.ExtraFlags&playerExtraGMOn != 0) {
			state.ExtraFlags |= playerExtraGMOn
			state.PlayerFlags |= playerFlagGM
		} else {
			state.ExtraFlags &= ^playerExtraGMOn
			state.PlayerFlags &= ^playerFlagGM
		}
		visibleState := 2
		if s.server.Config.GMVisibleState >= 0 && s.server.Config.GMVisibleState <= 2 {
			visibleState = s.server.Config.GMVisibleState
		}
		if visibleState == 0 || (visibleState == 2 && state.ExtraFlags&playerExtraGMInvisible != 0) {
			state.ExtraFlags |= playerExtraGMInvisible | playerExtraGMOn
			state.PlayerFlags |= playerFlagGM
		} else {
			state.ExtraFlags &= ^playerExtraGMInvisible
		}
		// Player::LoadFromDB GM_CHAT / GM_WHISPERING_TO restore
		// (Player.cpp:18059-18084): m_ExtraFlags starts 0 and each switch
		// only promotes a saved bit — case 0 leaves it off, case 1 forces
		// it on, case 2 keeps the saved bit. Go carries the saved bits in
		// state.ExtraFlags, so case 0 must clear. SetGMVisible(false) also
		// clears ACCEPT_WHISPERS, before the whisper switch runs (C++ order:
		// visible, chat, whisper), so the whisper case-2 decision reads the
		// saved bit, not the cleared one.
		savedExtra := state.ExtraFlags
		if visibleState == 0 || (visibleState == 2 && savedExtra&playerExtraGMInvisible != 0) {
			state.ExtraFlags &^= playerExtraAcceptWhispers
		}
		chatState := 0
		if s.server.Config.GMChat >= 0 && s.server.Config.GMChat <= 2 {
			chatState = s.server.Config.GMChat
		}
		if chatState == 1 || (chatState == 2 && savedExtra&playerExtraGMChat != 0) {
			state.ExtraFlags |= playerExtraGMChat
		} else {
			state.ExtraFlags &^= playerExtraGMChat
		}
		whisperState := 0
		if s.server.Config.GMWhisperingTo >= 0 && s.server.Config.GMWhisperingTo <= 2 {
			whisperState = s.server.Config.GMWhisperingTo
		}
		if whisperState == 1 || (whisperState == 2 && savedExtra&playerExtraAcceptWhispers != 0) {
			state.ExtraFlags |= playerExtraAcceptWhispers
		} else {
			state.ExtraFlags &^= playerExtraAcceptWhispers
		}
		s.gmChat = state.ExtraFlags&playerExtraGMChat != 0
		if state.ExtraFlags&playerExtraGMOn != 0 {
			// SetGameMaster(true) during the login-state restore sets the GM
			// visibility detect to the account security (Player.cpp:2457);
			// the visible-state branch never resets it to SEC_PLAYER, so a
			// GM logging in with saved GM_ON still sees serverside-hidden
			// creatures until a runtime `.gm visible on`
			// (Player.cpp:18037-18060).
			s.gmVisibilityDetect = s.security
		}
	} else {
		state.ExtraFlags &^= playerExtraGMOn | playerExtraGMInvisible | playerExtraGMChat | playerExtraAcceptWhispers
		s.gmChat = false
	}
	// Player::InitPvP (Player.cpp:22146-22151), called from LoadFromDB
	// (:18085): a persisted PLAYER_FLAGS_IN_PVP restores the unit PvP byte
	// before any login packet goes out, so the login create block already
	// shows flagged; UpdatePvP(true, true) also clears the toggle-off timer.
	if state.PlayerFlags&playerFlagInPVP != 0 {
		state.PVPFlags |= 0x01
		s.pvpEnd = time.Time{}
	}
	var homeMap, homeZone int64
	var homeX, homeY, homeZ float32
	homebindFound := false
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT mapId, zoneId, posX, posY, posZ FROM character_homebind WHERE guid = ?", guid).Scan(&homeMap, &homeZone, &homeX, &homeY, &homeZ); err == nil {
			state.HomebindMap = uint32(homeMap)
			state.HomebindZone = uint32(homeZone)
			state.HomebindX = homeX
			state.HomebindY = homeY
			state.HomebindZ = homeZ
			homebindFound = true
		}
	}
	// Player::_LoadHomeBind (Player.cpp:19436-19500): a missing row, an
	// invalid position, an instanceable bind map, or a bind map above the
	// session expansion falls back to the race/class start and the default
	// is written back to character_homebind. The saved position is not a
	// valid homebind.
	homebindValid := homebindFound && validTrinityMapCoordinates(state.HomebindX, state.HomebindY, state.HomebindZ, 0)
	if homebindValid && s.server.Data != nil {
		if mapEntry, found, err := s.server.Data.Map(state.HomebindMap); err != nil || !found || mapEntry.Instanceable() || mapEntry.ExpansionID > uint32(s.accountExpansion) {
			homebindValid = false
		}
	}
	if !homebindValid {
		if location, err := s.raceClassStartLocation(ctx, state); err == nil && s.validMapFallbackLocation(location) {
			state.HomebindMap, state.HomebindZone, state.HomebindX, state.HomebindY, state.HomebindZ = location.Map, location.Zone, location.X, location.Y, location.Z
			if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_homebind (guid, mapId, zoneId, posX, posY, posZ) VALUES (?, ?, ?, ?, ?, ?)", guid, location.Map, location.Zone, location.X, location.Y, location.Z)
			}
		} else if state.HomebindMap == 0 && state.HomebindX == 0 && state.HomebindY == 0 && state.HomebindZ == 0 {
			state.HomebindMap = state.Map
			state.HomebindZone = state.Zone
			state.HomebindX = state.X
			state.HomebindY = state.Y
			state.HomebindZ = state.Z
		}
	}
	s.player = &state

	// Rebuild login state in one owner sequence so packet fields and shared session
	// maps cannot be observed half-written by timer, script, or network callbacks.
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		qRows, qErr := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT quest, status, explored, timer, mobcount1, mobcount2, mobcount3, mobcount4, itemcount1, itemcount2, itemcount3, itemcount4, itemcount5, itemcount6, playercount FROM character_queststatus WHERE guid = ? ORDER BY quest", guid)
		if qErr == nil {
			slot := 0
			for qRows.Next() && slot < playerQuestLogSlots {
				var questID, status, explored, timer, mob1, mob2, mob3, mob4, item1, item2, item3, item4, item5, item6, playerCount int64
				if err := qRows.Scan(&questID, &status, &explored, &timer, &mob1, &mob2, &mob3, &mob4, &item1, &item2, &item3, &item4, &item5, &item6, &playerCount); err != nil {
					continue
				}
				if questID <= 0 || questID > int64(^uint32(0)) || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || !characterQuestTemplateExists(ctx, s.server.WorldStore.DB, uint32(questID)) {
					continue
				}
				if status == 0 {
					continue
				}
				if status < 0 || status >= 7 {
					status = questStatusIncomplete
				}
				counters := [4]uint16{uint16(mob1), uint16(mob2), uint16(mob3), uint16(mob4)}
				if playerCount > 0 {
					counters[0] = uint16(playerCount)
				}
				state.QuestLog[slot] = questLogEntry{QuestID: uint32(questID), State: questCompleteStateFlag(status), Timer: uint32(timer), Counters: counters, ItemCounts: [6]uint16{uint16(item1), uint16(item2), uint16(item3), uint16(item4), uint16(item5), uint16(item6)}, PlayerCount: uint16(playerCount), Explored: explored != 0}
				slot++
			}
			qRows.Close()
		}
		var taximask sql.NullString
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT taximask FROM characters WHERE guid = ?", guid).Scan(&taximask); err == nil {
			s.loadTaxiMask(taximask)
		}
		s.initTaxiNodesForLevel()
		// Player::_LoadQuestStatus (Player.cpp:18734-18742): timed quests
		// rejoin the timed set on login; an already-expired DB timer becomes
		// Timer=1 so the next world tick fails the quest.
		s.restoreTimedQuests(ctx, &state)
	}
	_ = s.CharGuild(ctx, &state)
	s.loadPlayerGroup(ctx, guid)
	s.validateBoundInstances(ctx, guid)
	_ = s.loadPlayerSkills(ctx, &state)
	s.loadSkillRewardedSpells(ctx, &state)
	_ = s.loadPlayerPacketsState(ctx, &state)

	_ = s.loadOptionalPlayerState(ctx, &state)
	// Player::_LoadTalents (Player.cpp:26194) loads all talent groups and the
	// active spec (fields[65]) selects among them; the filter must run after
	// ActiveTalentGroup is set above, not on the zero value.
	s.loadPlayerTalents(ctx, &state)
	if err := s.recoverLoginMapCreationFailure(ctx, &state); err != nil {
		return playerState{}, err
	}
	if s.server.Data != nil {
		if mapEntry, found, err := s.server.Data.Map(state.Map); err == nil && found && !mapEntry.IsDungeon() && !mapEntry.IsBattleground() && !mapEntry.IsBattleArena() {
			state.InstanceID = 0
		}
	}
	// Player.cpp:17831-17835: once the login map position is determined,
	// instance validity is rechecked (after map recovery above, so a
	// relocation cannot leave a stale verdict); the GM exception keeps a
	// technically invalid instance.
	s.instanceValid = true
	s.homebindTimerMs = 0
	if g := s.server.getGroup(s.groupID); !s.checkInstanceValidity(ctx, g) && !s.instanceLoginGameMasterException(ctx) {
		s.instanceValid = false
	}
	s.loadRewardedQuestState(ctx, &state)
	s.validateChosenTitle(ctx, &state)
	s.loadArenaTeamInfo(ctx, &state)
	_ = s.loadFishingSteps(ctx, &state)
	s.applyOfflineRestBonus(ctx, &state)
	_ = s.updateOfflineRealtimeItemDurations(ctx, &state)
	if s.updateOfflineItemLoadState(ctx, &state) {
		state.Equipment = s.loadEquipmentCache(ctx, state.GUID, "")
	}
	// Player::InitStatsForLevel (Player.cpp:2974, called from LoadFromDB
	// :17917 before _LoadAuras): UNIT_FLAG_PLAYER_CONTROLLED must be set
	// on the loaded player; the aura load below re-applies, so a landed
	// 243 effect clears it again via the fold in loadPlayerAuras.
	state.UnitFlags |= unitFlagPlayerControlled
	_ = s.loadPlayerAuras(ctx, &state)
	s.startPlayerAuraDurations()
	s.loadGlyphAuras(&state)
	s.loadTransformDisplay(ctx, &state)
	s.loadMountDisplay(ctx, &state)
	s.loadGlyphFields(&state)
	s.loadDailyQuests(ctx, &state)
	s.loadPeriodicQuestStatuses(ctx, &state)
	_ = s.loadPlayerReputations(ctx, &state)
	if s.removeZoneLimitedItemsFromState(ctx, &state) {
		state.Equipment = s.loadEquipmentCache(ctx, state.GUID, "")
	}
	if s.removeInvalidInventoryItems(ctx, &state) {
		state.Equipment = s.loadEquipmentCache(ctx, state.GUID, "")
	}
	s.normalizeInventoryItemFields(ctx, &state)
	s.validateInventoryTradeData(ctx, &state)
	if s.removeInactiveHolidayItems(ctx, &state) {
		state.Equipment = s.loadEquipmentCache(ctx, state.GUID, "")
	}
	s.loadInventorySlots(ctx, &state)
	// Player::_LoadInventory runs to completion (all removals and placements)
	// before _ApplyAllItemMods/stats in LoadFromDB; the stat fold must read
	// the post-sweep inventory, not the pre-sweep rows.
	_ = s.calculatePlayerStats(ctx, &state)
	restoreLoadedDeathState(&state)
	s.restoreLoadedCorpseState(ctx, &state)
	// Player::LoadFromDB (Player.cpp:18090): a recruiter or recruited
	// player carries UNIT_DYNFLAG_REFER_A_FRIEND from login, not just
	// from the next resurrect.
	if s.isRecruiter || s.recruiterID != 0 {
		state.DynamicFlags |= unitDynFlagReferAFriend
	}
	s.player = &state
	// Player::_LoadAuras re-applies a restored 296 aura
	// (SpellAuraEffects.cpp:5006-5035: CreateVehicleKit +
	// SMSG_PLAYER_VEHICLE_DATA), so a relogging vehicle base regains
	// the kit logout dropped (Unit::RemoveFromWorld RemoveVehicleKit).
	// The fold scans every saved-mask effect, not just the record's
	// first effect, and skips when a kit already exists.
	if s.server != nil && s.server.Data != nil {
		for _, aura := range s.loadedAuras() {
			if aura == nil {
				continue
			}
			spell, found, spellErr := s.server.Data.Spell(aura.SpellID)
			if spellErr != nil || !found {
				continue
			}
			for index, effect := range spell.Effects {
				if aura.EffectMask&(1<<uint(index)) == 0 || effect.Aura != spellAuraSetVehicle || effect.MiscValue <= 0 {
					continue
				}
				if _, ok, vehErr := s.server.Data.Vehicle(uint32(effect.MiscValue)); vehErr != nil || !ok {
					continue
				}
				if s.server.getVehicleKit(state.Map, state.InstanceID, state.GUID) != nil {
					continue
				}
				if kit := s.server.createVehicleKit(state.Map, state.InstanceID, state.GUID, uint32(effect.MiscValue), 0, true); kit != nil {
					s.sendPlayerVehicleData(uint32(effect.MiscValue))
					s.sendCancelExpectedRideVehicleAura()
					// Vehicle ctor flag arm (Vehicle.cpp:52-55): the
					// login restore runs before worldReady, so the
					// sync's session lookup would miss — set the bit
					// directly here and the create block carries it.
					s.setPlayerVehicleNPCFlag(kit)
				}
			}
		}
	}
	// A restored mounted aura re-applies in C++ (Player::_LoadAuras ->
	// AuraEffect::HandleAuraMounted -> Unit::Mount), so a relogging
	// vehicle-mount base regains the kit the logout drop removed, with
	// its template accessories installed. Go's load only registers the
	// aura (loadPlayerAuras) and restores the display (loadMountDisplay),
	// so the Mount leg never runs at login — this fold is its twin,
	// placed after the 296 fold so s.player is set and the packet
	// precedent there applies. Entry and the 62061 festive override
	// mirror loadMountDisplay; the existing-kit skip is the same
	// re-apply guard as the live Mount leg (a 296 kit restored above
	// wins over a mount kit in the both-auras corner).
	if s.server != nil && s.server.Data != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		hasMountedFlight := false
		for _, aura := range s.loadedAuras() {
			if s.activeAuraHasEffect(aura, wotlk.MountedFlightSpeedAura) {
				hasMountedFlight = true
				break
			}
		}
		for _, aura := range s.loadedAuras() {
			if aura == nil || aura.AuraType != spellAuraMounted || aura.MiscValue <= 0 {
				continue
			}
			entry := uint32(aura.MiscValue)
			if s.hasAura(62061) {
				if hasMountedFlight {
					entry = 24906
				} else {
					entry = 15665
				}
			}
			var vehicleID uint32
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(VehicleId, 0) FROM creature_template WHERE entry = ?", entry).Scan(&vehicleID); err != nil || vehicleID == 0 {
				continue
			}
			if _, ok, err := s.server.Data.Vehicle(vehicleID); err != nil || !ok {
				continue
			}
			if s.server.getVehicleKit(state.Map, state.InstanceID, state.GUID) != nil {
				continue
			}
			if kit := s.server.createVehicleKit(state.Map, state.InstanceID, state.GUID, vehicleID, entry, true); kit != nil {
				s.sendPlayerVehicleData(vehicleID)
				s.sendCancelExpectedRideVehicleAura()
				s.server.installPlayerVehicleAccessories(ctx, s, kit)
				// Vehicle ctor flag arm (Vehicle.cpp:52-55), after the
				// accessory install: the install tail's sync would miss
				// the session before worldReady, so set the bit directly
				// here and the create block carries it.
				s.setPlayerVehicleNPCFlag(kit)
			}
			break
		}
	}
	// Player::CastAllObtainSpells (Player.cpp:4732, 7840-7856): inventory items
	// present at login fire their ITEM_SPELLTRIGGER_ON_NO_DELAY_USE spells.
	s.castAllObtainSpells(ctx)
	// Player::LoadFromDB (Player.cpp:17844) snapshots the login position as
	// the recall position, so .recall returns here until a .go arm (or the
	// group summon) overwrites it.
	state.RecallMap, state.RecallX, state.RecallY, state.RecallZ, state.RecallO, state.RecallSet = state.Map, state.X, state.Y, state.Z, state.Orientation, true
	return state, nil
}

func characterQuestTemplateExists(ctx context.Context, db *sql.DB, questID uint32) bool {
	if db == nil || questID == 0 {
		return false
	}
	var found uint32
	return db.QueryRowContext(ctx, "SELECT 1 FROM quest_template WHERE ID = ?", questID).Scan(&found) == nil
}

func (s *session) loadRewardedQuestState(ctx context.Context, state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT quest FROM character_queststatus_rewarded WHERE guid = ? AND active = 1", state.GUID)
	if err != nil {
		return
	}
	var questIDs []uint32
	for rows.Next() {
		var questID uint32
		if rows.Scan(&questID) == nil && questID != 0 {
			questIDs = append(questIDs, questID)
		}
	}
	_ = rows.Close()
	for _, questID := range questIDs {
		var title, bonusTalents int64
		if s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(RewardTitle, 0), COALESCE(RewardTalents, 0) FROM quest_template WHERE ID = ?", questID).Scan(&title, &bonusTalents) != nil {
			continue
		}
		// Player::RewardQuest restore at login (Player.cpp:18805-18818): the
		// title reward goes through SetTitle, whose bit is the
		// CharTitles.dbc MaskID (Player.cpp:24816), not the title id.
		if title > 0 && s.server.Data != nil {
			if entry, found, terr := s.server.Data.CharTitle(uint32(title)); terr == nil && found {
				if idx := entry.MaskID / 32; int(idx) < len(state.KnownTitles) {
					bit := uint32(1) << (entry.MaskID % 32)
					if state.KnownTitles[idx]&bit == 0 {
						// Player::SetTitle (Player.cpp:24814): the SMSG_TITLE_EARNED
						// packet fires whenever the MaskID bit is newly set.
						state.KnownTitles[idx] |= bit
						packet := protocol.NewBuffer(8)
						packet.WriteU32(entry.MaskID)
						packet.WriteU32(1) // 1 - earned, 0 - lost
						_ = s.write(uint16(protocol.OpcodeSMSG_TITLE_EARNED), packet.Bytes(), true)
					}
				}
			}
		}
		if bonusTalents > 0 {
			state.QuestBonus += uint32(bonusTalents)
		}
		// Player::LearnQuestRewardedSpells(quest) (Player.cpp:23302-23351): the
		// re-taught spell is RewSpellCast, not the display spell RewSpell. The
		// -1 arm (RemoveAurasDueToSpell of SrcSpell) is a no-op at login —
		// auras are not loaded yet — so only the taught spells are restored.
		if teach, _ := s.learnQuestRewardedSpellSpells(ctx, questID, state.Spells); len(teach) > 0 {
			for _, spellID := range teach {
				state.Spells = append(state.Spells, learnedSpell{ID: spellID, Active: true})
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, 1, 0)", state.GUID, spellID)
			}
		}
	}
}

// learnQuestRewardedSpellSpells mirrors Player::LearnQuestRewardedSpells(Quest const*)
// (Player.cpp:23302-23351): the quest's reward spell is RewSpellCast, never the
// display spell RewSpell. A RewSpellCast of -1 removes auras of SrcSpell instead
// of teaching (returned as removeAuraOf). The cast fires only when some
// LEARN_SPELL effect teaches an unknown spell; profession specializations
// (trade-skill, single effect, no spell level) are never re-taught — they must
// be re-learned from the NPC. RewSpellCast is the quest_template.RewardSpell
// column (QuestDef.cpp:49, field 18) and SrcSpell is
// quest_template_addon.SourceSpellID (QuestDef.cpp:177, addon field 3).
func (s *session) learnQuestRewardedSpellSpells(ctx context.Context, questID uint32, known []learnedSpell) (teach []uint32, removeAuraOf uint32) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.Data == nil || questID == 0 {
		return nil, 0
	}
	var rewSpellCast int64
	var srcSpell uint32
	if s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(qt.RewardSpell, 0), COALESCE(qta.SourceSpellID, 0) FROM quest_template AS qt LEFT JOIN quest_template_addon AS qta ON qta.ID = qt.ID WHERE qt.ID = ?", questID).Scan(&rewSpellCast, &srcSpell) != nil {
		return nil, 0
	}
	if rewSpellCast == 0 {
		return nil, 0
	}
	// Player.cpp:23309-23314: RewSpellCast = -1 removes auras due to SrcSpell.
	if rewSpellCast == -1 {
		return nil, srcSpell
	}
	if rewSpellCast < 0 || rewSpellCast > int64(^uint32(0)) {
		return nil, 0
	}
	spell, found, spellErr := s.server.Data.Spell(uint32(rewSpellCast))
	if spellErr != nil || !found {
		return nil, 0
	}
	learnFound := false
	for _, effect := range spell.Effects {
		if effect.Effect == spellEffectLearnSpell && effect.TriggerSpell != 0 && !hasKnownSpell(known, effect.TriggerSpell) {
			learnFound = true
			break
		}
	}
	if !learnFound {
		return nil, 0
	}
	// Player.cpp:23336-23348: Effects[0]'s trigger anchors the
	// profession-specialization exclusion. No zero guard: C++ looks up
	// GetSpellInfo(0) when the trigger is 0 and returns on the null, so
	// a zero trigger here also returns with nothing taught.
	if learned0 := spell.Effects[0].TriggerSpell; !hasKnownSpell(known, learned0) {
		learnedInfo, lfound, lerr := s.server.Data.Spell(learned0)
		if lerr != nil || !lfound {
			return nil, 0
		}
		if learnedInfo.Effects[0].Effect == spellEffectTradeSkill && learnedInfo.Effects[1].Effect == 0 && learnedInfo.SpellLevel == 0 {
			return nil, 0
		}
	}
	for _, effect := range spell.Effects {
		if effect.Effect != spellEffectLearnSpell || effect.TriggerSpell == 0 || hasKnownSpell(known, effect.TriggerSpell) {
			continue
		}
		teach = append(teach, effect.TriggerSpell)
	}
	return teach, 0
}

func (s *session) validateChosenTitle(ctx context.Context, state *playerState) {
	if s == nil || state == nil || state.ChosenTitle == 0 {
		return
	}
	field := state.ChosenTitle / 32
	bit := uint32(1) << (state.ChosenTitle % 32)
	if int(field) < len(state.KnownTitles) && state.KnownTitles[field]&bit != 0 {
		return
	}
	state.ChosenTitle = 0
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET chosenTitle = 0 WHERE guid = ?", state.GUID)
	}
}

func hasLearnedSpell(spells []learnedSpell, spellID uint32) bool {
	for _, spell := range spells {
		if spell.ID == spellID && spell.Active && !spell.Disabled {
			return true
		}
	}
	return false
}

// hasKnownSpell mirrors Player::HasSpell (Player.cpp:4164-4169): presence
// in the spell map with state != PLAYERSPELL_REMOVED and not disabled.
// Unlike hasLearnedSpell it applies no active test — an inactive stored
// spell still counts as known, so it is not re-taught.
func hasKnownSpell(spells []learnedSpell, spellID uint32) bool {
	for _, spell := range spells {
		if spell.ID == spellID && !spell.Disabled {
			return true
		}
	}
	return false
}

func (s *session) loadArenaTeamInfo(ctx context.Context, state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT atm.arenaTeamId, atm.weekGames, atm.weekWins, atm.seasonGames, atm.seasonWins, atm.personalRating, COALESCE(at.type, 0), COALESCE(at.captainGuid, 0)
		FROM arena_team_member AS atm LEFT JOIN arena_team AS at ON at.arenaTeamId = atm.arenaTeamId WHERE atm.guid = ?`, state.GUID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var teamID, weekGames, weekWins, seasonGames, seasonWins, personalRating, teamType, captain uint32
		if rows.Scan(&teamID, &weekGames, &weekWins, &seasonGames, &seasonWins, &personalRating, &teamType, &captain) != nil {
			continue
		}
		slot := -1
		switch teamType {
		case 2:
			slot = 0
		case 3:
			slot = 1
		case 5:
			slot = 2
		}
		if slot < 0 {
			continue
		}
		base := slot * 7
		state.ArenaTeamInfo[base] = teamID
		state.ArenaTeamInfo[base+1] = teamType
		if captain != uint32(state.GUID) {
			state.ArenaTeamInfo[base+2] = 1
		}
		state.ArenaTeamInfo[base+3] = weekGames
		state.ArenaTeamInfo[base+4] = seasonGames
		state.ArenaTeamInfo[base+5] = seasonWins
		state.ArenaTeamInfo[base+6] = personalRating
		_ = weekWins
	}
}

// setPlayerDisplayGender is the gender fold of Unit::SetDisplayId
// (Unit.cpp:10605-10606) for players: model-info gender (load-clamped
// > GENDER_NONE to male) into the display-gender slot; unknown model
// leaves it untouched. Native gender (state.Gender) never moves.
func (s *session) setPlayerDisplayGender(ctx context.Context, state *playerState, modelID uint32) {
	if s == nil || state == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	var g sql.NullInt64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT Gender FROM creature_model_info WHERE DisplayID = ?", modelID).Scan(&g); err != nil || !g.Valid {
		return
	}
	gender := g.Int64
	if gender < 0 || gender > 2 {
		gender = 0
	}
	state.DisplayGender, state.DisplayGenderKnown = uint8(gender), true
}

func (s *session) loadTransformDisplay(ctx context.Context, state *playerState) {
	if s == nil || state == nil {
		return
	}
	var data *wotlk.Store
	if s.server != nil {
		data = s.server.Data
	}
	auras := s.loadedAuras()
	formDisplayID := uint32(0)
	form := uint8(0)
	var formSpellID uint32
	for _, aura := range auras {
		// auraEffectMiscValue: the MOD_SHAPESHIFT effect may sit on
		// EFFECT_1/2, where the record's stored AuraType/MiscValue
		// (first effect's) never shows the form.
		if miscValue, ok := auraEffectMiscValue(data, aura, spellAuraModShapeshift); ok && miscValue > 0 && miscValue <= 255 {
			form, formSpellID = uint8(miscValue), aura.SpellID
			break
		}
	}
	formDisplayID = updatePlayerShapeshiftForm(state, data, form, formSpellID)
	// Unit::RestoreDisplayId transform scan (Unit.cpp:10609-10637):
	// newest-to-oldest (reverse slot order — player auras carry no
	// ApplySeq), first seen is the candidate, first negative wins.
	type transformCand struct {
		aura      *activeAura
		miscValue int32
	}
	var transforms []transformCand
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		if miscValue, ok := auraEffectMiscValue(data, aura, spellAuraTransform); ok {
			transforms = append(transforms, transformCand{aura, miscValue})
		}
	}
	if len(transforms) > 0 {
		picked := transforms[len(transforms)-1]
		for i := len(transforms) - 1; i >= 0; i-- {
			if !s.server.auraApplicationPositive(transforms[i].aura, s.playerGUID, state.Map, state.InstanceID) {
				picked = transforms[i]
				break
			}
		}
		displayID := specialTransformDisplay(state, picked.aura.SpellID)
		sets := displayID != 0
		if !sets && picked.miscValue != 0 {
			// Template model, pig fallback on a missing template
			// (SpellAuraEffects.cpp:2064; negative MiscValue likewise).
			displayID = 16358
			sets = true
			if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
				var dbDisplayID int64
				if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(NULLIF(modelid1, 0), NULLIF(modelid2, 0), NULLIF(modelid3, 0), NULLIF(modelid4, 0), 0) FROM creature_template WHERE entry = ?", picked.miscValue).Scan(&dbDisplayID); err == nil {
					displayID = uint32(dbDisplayID)
				}
			}
		}
		if sets {
			state.TransformDisplayID = displayID
			state.TransformDisplayIDSet = true
			s.setPlayerDisplayGender(ctx, state, displayID)
		}
		// HandleEffect re-fire returns without falling through, even
		// when it sets no display (Unit.cpp:10637).
		return
	}
	if formDisplayID != 0 {
		state.TransformDisplayID = formDisplayID
		state.TransformDisplayIDSet = true
		s.setPlayerDisplayGender(ctx, state, formDisplayID)
		return
	}
	s.setNativeDisplay(ctx, state)
}

// setNativeDisplay is SetDisplayId(GetNativeDisplayId()).
func (s *session) setNativeDisplay(ctx context.Context, state *playerState) {
	if state.NativeDisplayIDOverrideSet {
		state.TransformDisplayID = state.NativeDisplayIDOverride
		state.TransformDisplayIDSet = true
		s.setPlayerDisplayGender(ctx, state, state.NativeDisplayIDOverride)
	} else {
		state.TransformDisplayID = 0
		state.TransformDisplayIDSet = false
	}
}

func (s *session) loadMountDisplay(ctx context.Context, state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	auras := s.loadedAuras()
	hasMountedFlight := false
	for _, aura := range auras {
		if s.activeAuraHasEffect(aura, wotlk.MountedFlightSpeedAura) {
			hasMountedFlight = true
			break
		}
	}
	hasFestive := false
	for _, aura := range auras {
		if aura != nil && aura.SpellID == 62061 {
			hasFestive = true
			break
		}
	}
	for _, aura := range auras {
		if aura == nil || aura.AuraType != 78 {
			continue
		}
		state.UnitFlags |= unitFlagMount
		if aura.MiscValue <= 0 {
			continue
		}
		entry := uint32(aura.MiscValue)
		if hasFestive {
			if hasMountedFlight {
				entry = 24906
			} else {
				entry = 15665
			}
		}
		// HandleAuraMounted's summon-vehicle leg
		// (SpellAuraEffects.cpp:2605-2611): a mount spell whose own
		// SPELL_EFFECT_SUMMON misc equals the mount misc shows no model
		// at login either — the flag above still sets.
		summonVehicle := false
		if s.server != nil && s.server.Data != nil {
			if sp, found, _ := s.server.Data.Spell(aura.SpellID); found {
				for _, eff := range sp.Effects {
					if eff.Effect == spellEffectSummon && eff.MiscValue == aura.MiscValue {
						summonVehicle = true
						break
					}
				}
			}
		}
		// Last mounted aura wins the display: C++ _LoadAuras
		// (Player.cpp:18183) applies every stored mounted aura in row
		// order with no dedup, each Mount overwriting the display, so
		// a trailing summon-vehicle mount zeroes it rather than falling
		// through to an earlier mount. Rows load ORDER BY spell, so
		// Slot order is the application order.
		if summonVehicle {
			state.MountDisplayID = 0
			continue
		}
		if displayID, _, ok := s.mountTemplateDisplayAndVehicle(ctx, entry); ok {
			state.MountDisplayID = uint32(displayID)
		}
	}
}

func specialTransformDisplay(state *playerState, spellID uint32) uint32 {
	if state == nil {
		return 0
	}
	male := state.Gender == 0
	switch spellID {
	case 16739:
		switch state.Race {
		case 10:
			if male {
				return 17829
			}
			return 17830
		case 2:
			if male {
				return 10139
			}
			return 10140
		case 8:
			if male {
				return 10135
			}
			return 10134
		case 6:
			if male {
				return 10136
			}
			return 10147
		case 5:
			if male {
				return 10146
			}
			return 10145
		case 11:
			if male {
				return 17827
			}
			return 17828
		case 3:
			if male {
				return 10141
			}
			return 10142
		case 7:
			if male {
				return 10148
			}
			return 10149
		case 1:
			if male {
				return 10137
			}
			return 10138
		case 4:
			if male {
				return 10143
			}
			return 10144
		}
	case 42365:
		return 21723
	case 50517, 51926:
		switch state.Race {
		case 10:
			if male {
				return 25032
			}
			return 25043
		case 2:
			if male {
				return 25039
			}
			return 25050
		case 8:
			if male {
				return 25041
			}
			return 25052
		case 6:
			if male {
				return 25040
			}
			return 25051
		case 5:
			if male {
				return 25042
			}
			return 25053
		case 11:
			if male {
				return 25033
			}
			return 25044
		case 3:
			if male {
				return 25034
			}
			return 25045
		case 7:
			if male {
				return 25035
			}
			return 25046
		case 1:
			if male {
				return 25037
			}
			return 25048
		case 4:
			if male {
				return 25038
			}
			return 25049
		}
	case 53806:
		return 22512
	case 65386, 65495:
		if male {
			return 29203
		}
		return 29204
	case 75532:
		if male {
			return 31737
		}
		return 31738
	case 75531:
		if male {
			return 31654
		}
		return 31655
	}
	return 0
}

func (s *session) loadGlyphFields(state *playerState) {
	if state == nil || s.server == nil || s.server.Data == nil {
		return
	}
	if slots, err := s.server.Data.GlyphSlots(); err == nil {
		state.GlyphSlots = slots
	}
	if state.Level >= 15 {
		state.GlyphsEnabled |= 0x03
	}
	if state.Level >= 30 {
		state.GlyphsEnabled |= 0x08
	}
	if state.Level >= 50 {
		state.GlyphsEnabled |= 0x04
	}
	if state.Level >= 70 {
		state.GlyphsEnabled |= 0x10
	}
	if state.Level >= 80 {
		state.GlyphsEnabled |= 0x20
	}
}

func (s *session) removeZoneLimitedItemsFromState(ctx context.Context, state *playerState) bool {
	if s == nil || state == nil || state.Health == 0 || state.PlayerFlags&playerFlagGhost != 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	items := s.server.zoneLimitedItems(ctx, state.GUID, state.Map, state.Zone, true)
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", state.GUID, item.guid)
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", item.guid)
		s.adjustQuestItemCountForState(ctx, state, uint32(item.entry), uint32(item.count), false, false)
	}
	return true
}

// Mail constants for the cannot-equip mail fallback shared by
// removeInvalidInventoryItems and the AutoUnequipOffhandIfNeed no-space arm
// (Player.cpp:23899-23908): LANG_NOT_EQUIPPED_ITEM (TrinityStrings.h:706),
// MAIL_STATIONERY_GM (Mail.h:59) and MAIL_CHECK_MASK_COPIED (Mail.h:62),
// with the C++ 30-day expiry.
const (
	langNotEquippedItem = 706
	langZoneNoFlyZone   = 816
	gmStationery        = 61
	mailCheckCopied     = 0x04
	mailItemsPerMessage = 12
	mailExpiration      = 30 * 86400
)

func (s *session) removeInvalidInventoryItems(ctx context.Context, state *playerState) bool {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	cdb, wdb := s.server.CharactersStore.DB, s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.bag, ci.slot, ci.item, ii.itemEntry, ii.count, COALESCE(ii.enchantments, '')
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? ORDER BY ci.bag, ci.slot, ci.item`, state.GUID)
	if err != nil {
		return false
	}
	type inventoryRecord struct {
		bag, slot, item, entry, count int64
		containerSlots                int64
		isBag                         bool
		enchantments                  string
		gems                          []uint32
		data                          itemQueryData
	}
	type invalidInventoryRow struct {
		record         inventoryRecord
		deleteInstance bool
		mail           bool
	}
	var records []inventoryRecord
	var invalid []invalidInventoryRow
	for rows.Next() {
		var record inventoryRecord
		if rows.Scan(&record.bag, &record.slot, &record.item, &record.entry, &record.count, &record.enchantments) != nil {
			continue
		}
		if record.item <= 0 || record.entry <= 0 {
			invalid = append(invalid, invalidInventoryRow{record: record, deleteInstance: record.item > 0})
			continue
		}
		itemData, itemErr := s.loadItemQueryData(ctx, uint32(record.entry))
		if itemErr != nil {
			if errors.Is(itemErr, sql.ErrNoRows) {
				invalid = append(invalid, invalidInventoryRow{record: record, deleteInstance: true})
				continue
			}
			if isMissingColumn(itemErr) || strings.Contains(strings.ToLower(itemErr.Error()), "no such table") {
				rows.Close()
				return false
			}
			rows.Close()
			return false
		}
		record.data = itemData
		record.containerSlots = int64(itemData.ContainerSlots)
		record.isBag = itemData.InventoryType == uint32(itemInventoryTypeBag)
		record.gems = socketGemEnchantmentIDs(record.enchantments)
		records = append(records, record)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false
	}
	seenPositions := make(map[struct{ bag, slot int64 }]struct{})
	seenItems := make(map[int64]struct{})
	rootBags := make(map[int64]int64)
	rootBagData := make(map[int64]itemQueryData)
	rootBagSlots := make(map[int64]int64)
	mailItems := make([]inventoryRecord, 0)
	equipped := make(map[int64]itemQueryData)
	equippedItemCounts := make(map[uint32]int64)
	equippedLimitCounts := make(map[uint32]int64)
	equippedGemIDs := make(map[uint32]int64)
	equippedGemLimitCounts := make(map[uint32]int64)
	inventoryItemCounts := make(map[uint32]int64)
	inventoryLimitCounts := make(map[uint32]int64)
	itemLimitCategoryCache := make(map[uint32]struct {
		quantity uint32
		flags    uint32
		found    bool
	})
	itemLimitCategory := func(id uint32) (uint32, uint32, bool) {
		if id == 0 {
			return 0, 0, true
		}
		if cached, ok := itemLimitCategoryCache[id]; ok {
			return cached.quantity, cached.flags, cached.found
		}
		if s.server.Data == nil {
			return 0, 0, false
		}
		entry, found, err := s.server.Data.ItemLimitCategory(id)
		cached := struct {
			quantity uint32
			flags    uint32
			found    bool
		}{entry.Quantity, entry.Flags, found && err == nil}
		itemLimitCategoryCache[id] = cached
		return cached.quantity, cached.flags, cached.found
	}
	weaponSkills := [...]uint32{44, 172, 45, 46, 54, 160, 229, 43, 55, 0, 136, 0, 0, 473, 0, 173, 176, 253, 226, 228, 356}
	weaponSpells := [...]uint32{196, 197, 264, 266, 198, 199, 200, 201, 202, 0, 227, 0, 0, 0, 0, 1180, 2567, 3386, 5011, 5009, 0}
	armorSkills := [...]uint32{0, 415, 414, 413, 293, 0, 433, 0, 0, 0, 0}
	armorSpells := [...]uint32{0, 9078, 9077, 8737, 750, 0, 9116, 0, 0, 0, 0}
	hasSkill := func(skillID uint32) bool {
		if skillID == 0 {
			return false
		}
		for _, skill := range state.Skills {
			if uint32(skill.Skill) == skillID {
				return true
			}
		}
		return false
	}
	skillValue := func(skillID uint32) uint16 {
		for _, skill := range state.Skills {
			if uint32(skill.Skill) == skillID {
				return skill.Value
			}
		}
		return 0
	}
	hasSpell := func(spellID uint32) bool {
		if spellID == 0 {
			return false
		}
		for _, spell := range state.Spells {
			if spell.ID == spellID && !spell.Disabled {
				return true
			}
		}
		return false
	}
	grantSkill := func(skillID uint32) {
		if skillID == 0 || skillValue(skillID) != 0 || skillID > 65535 {
			return
		}
		found := false
		for i := range state.Skills {
			if uint32(state.Skills[i].Skill) == skillID {
				state.Skills[i].Step, state.Skills[i].Value, state.Skills[i].Max = 0, 400, 400
				found = true
				break
			}
		}
		if !found {
			state.Skills = append(state.Skills, playerSkill{Skill: uint16(skillID), Value: 400, Max: 400})
		}
		_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, 400, 400)", state.GUID, skillID)
	}
	itemProficiencies := func(item itemQueryData) (uint32, uint32) {
		skillID, spellID := uint32(0), uint32(0)
		switch item.Class {
		case 2:
			if item.SubClass < uint32(len(weaponSkills)) {
				skillID, spellID = weaponSkills[item.SubClass], weaponSpells[item.SubClass]
			}
		case 4:
			if item.SubClass < uint32(len(armorSkills)) {
				skillID, spellID = armorSkills[item.SubClass], armorSpells[item.SubClass]
			}
		}
		return skillID, spellID
	}
	canUseEquippedItem := func(item itemQueryData) (bool, string) {
		if !s.canUseItemData(ctx, state, item) {
			return false, "item requirements"
		}
		if uint32(state.Level) < item.RequiredLevel {
			return false, "required level"
		}
		itemSkill, itemSpell := itemProficiencies(item)
		if hasSpell(itemSpell) || hasSkill(itemSkill) {
			grantSkill(itemSkill)
			return true, ""
		}
		team := teamForRace(state.Race)
		if item.Flags2&0x00000001 != 0 && team != 1 || item.Flags2&0x00000002 != 0 && team != 0 {
			return false, "faction"
		}
		if item.AllowableClass&playerCreateMask(state.Class) == 0 || item.AllowableRace&playerCreateMask(state.Race) == 0 {
			return false, "class or race"
		}
		if hasSpell(item.RequiredSpell) || hasSkill(item.RequiredSkill) {
			grantSkill(item.RequiredSkill)
			return true, ""
		}
		if item.RequiredSkill != 0 {
			value := skillValue(item.RequiredSkill)
			if value == 0 {
				return false, "required skill"
			}
			if uint32(value) < item.RequiredSkillRank {
				return false, "required skill rank"
			}
		}
		if item.RequiredSpell != 0 && !hasSpell(item.RequiredSpell) {
			return false, "required spell"
		}
		if (item.Spells[0].ID == 483 || item.Spells[0].ID == 55884) && item.Spells[1].ID > 0 && hasSpell(uint32(item.Spells[1].ID)) {
			return false, "already learned item spell"
		}
		if itemSkill != 0 && skillValue(itemSkill) == 0 {
			heirloomProficiency := item.Quality == 7 && item.Class == 4 && (state.Class == 3 && itemSkill == 413 || state.Class == 7 && itemSkill == 413 || state.Class == 2 && itemSkill == 293 || state.Class == 1 && itemSkill == 293)
			if !heirloomProficiency {
				return false, "item proficiency"
			}
		}
		if item.RequiredReputationFaction != 0 {
			rank := uint32(reputationRank(0))
			for _, reputation := range state.Reputations {
				if reputation.FactionID == item.RequiredReputationFaction {
					rank = reputationRank(int64(totalReputationStanding(reputation)))
					break
				}
			}
			if rank < item.RequiredReputationRank {
				return false, "required reputation rank"
			}
		}
		return true, ""
	}
	for _, record := range records {
		position := struct{ bag, slot int64 }{record.bag, record.slot}
		if _, found := seenPositions[position]; found {
			mailItems = append(mailItems, record)
			invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
			continue
		}
		if _, found := seenItems[record.item]; found {
			invalid = append(invalid, invalidInventoryRow{record: record})
			continue
		}
		seenPositions[position] = struct{}{}
		seenItems[record.item] = struct{}{}
		item := record.data
		if record.bag == 0 && ((record.slot >= 86 && record.slot < 118 && item.BagFamily&itemBagFamilyKeys == 0) || (record.slot >= 118 && record.slot < 150 && item.BagFamily&itemBagFamilyCurrency == 0)) {
			mailItems = append(mailItems, record)
			invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
			continue
		}
		// Player::CanStoreItem_InSpecificSlot (Player.cpp:10508-10542) rejects
		// buyback slots (74-85) and any slot >= PLAYER_SLOT_END (150,
		// Player.h:528); IsInventoryPos/IsEquipmentPos/IsBankPos
		// (Player.cpp:10141-10173) match none of them, so C++ leaves such a
		// row unplaced and invisible. Mail it, like every other unloadable row.
		if record.bag == 0 && ((record.slot >= 74 && record.slot < 86) || record.slot >= playerInventoryCount || record.slot < 0) {
			mailItems = append(mailItems, record)
			invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
			continue
		}
		if record.bag != 0 {
			containerSlots, found := rootBags[record.bag]
			bag := rootBagData[record.bag]
			if !found {
				invalid = append(invalid, invalidInventoryRow{record: record, deleteInstance: true})
				continue
			}
			if record.slot < 0 || record.slot >= containerSlots || record.isBag || bag.BagFamily != 0 && item.BagFamily&bag.BagFamily == 0 {
				mailItems = append(mailItems, record)
				invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
				continue
			}
		}
		if item.MaxCount > 0 && item.MaxCount != 2147483647 && inventoryItemCounts[item.Entry]+record.count > int64(item.MaxCount) {
			mailItems = append(mailItems, record)
			invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
			continue
		}
		if item.ItemLimitCategory != 0 {
			quantity, flags, found := itemLimitCategory(item.ItemLimitCategory)
			if !found || flags == 0 && inventoryLimitCounts[item.ItemLimitCategory]+record.count > int64(quantity) {
				mailItems = append(mailItems, record)
				invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
				continue
			}
		}
		if record.bag == 0 && record.slot >= 0 && record.slot < 19 {
			if !itemFitsEquipmentSlot(state, equipped, item, record.slot) {
				mailItems = append(mailItems, record)
				invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
				s.debug("equipped item rejected during login", "guid", state.GUID, "item", record.item, "entry", record.entry, "slot", record.slot, "reason", "slot compatibility")
				continue
			}
			if canUse, reason := canUseEquippedItem(item); !canUse {
				mailItems = append(mailItems, record)
				invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
				s.debug("equipped item rejected during login", "guid", state.GUID, "item", record.item, "entry", record.entry, "slot", record.slot, "reason", reason)
				continue
			}
			if item.ItemLimitCategory != 0 {
				quantity, _, found := itemLimitCategory(item.ItemLimitCategory)
				if !found || equippedLimitCounts[item.ItemLimitCategory]+equippedGemLimitCounts[item.ItemLimitCategory] >= int64(quantity) {
					mailItems = append(mailItems, record)
					invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
					s.debug("equipped item rejected during login", "guid", state.GUID, "item", record.item, "entry", record.entry, "slot", record.slot, "reason", "equipped category limit")
					continue
				}
			}
			gemItems := make([]itemQueryData, 0, len(record.gems))
			candidateGemLimits := make(map[uint32]int64)
			for _, enchantID := range record.gems {
				if s.server.Data == nil {
					break
				}
				enchantment, found, enchantErr := s.server.Data.SpellItemEnchantment(enchantID)
				if enchantErr != nil {
					return false
				}
				if !found || enchantment.SrcItemID == 0 {
					continue
				}
				gemItem, gemErr := s.loadItemQueryData(ctx, enchantment.SrcItemID)
				if gemErr != nil {
					if errors.Is(gemErr, sql.ErrNoRows) {
						continue
					}
					return false
				}
				gemItems = append(gemItems, gemItem)
				if gemItem.ItemLimitCategory != 0 {
					candidateGemLimits[gemItem.ItemLimitCategory]++
				}
			}
			gemLimitExceeded := false
			for category, count := range candidateGemLimits {
				quantity, _, found := itemLimitCategory(category)
				if !found || equippedLimitCounts[category]+equippedGemLimitCounts[category]+count > int64(quantity) {
					gemLimitExceeded = true
					break
				}
			}
			if gemLimitExceeded {
				mailItems = append(mailItems, record)
				invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
				s.debug("equipped item rejected during login", "guid", state.GUID, "item", record.item, "entry", record.entry, "slot", record.slot, "reason", "socketed gem category limit")
				continue
			}
			uniqueEquippedItem := item.Flags&itemFlagUniqueEquippable != 0 && (equippedItemCounts[item.Entry] > 0 || item.GemProperties != 0 && equippedGemIDs[item.Entry] > 0)
			for _, gemItem := range gemItems {
				if gemItem.Flags&itemFlagUniqueEquippable != 0 && gemItem.GemProperties != 0 && equippedItemCounts[gemItem.Entry]+equippedGemIDs[gemItem.Entry] > 0 {
					uniqueEquippedItem = true
					break
				}
			}
			if uniqueEquippedItem {
				mailItems = append(mailItems, record)
				invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
				s.debug("equipped item rejected during login", "guid", state.GUID, "item", record.item, "entry", record.entry, "slot", record.slot, "reason", "unique equipped")
				continue
			}
			equipped[record.slot] = item
			equippedItemCounts[item.Entry]++
			if item.ItemLimitCategory != 0 {
				equippedLimitCounts[item.ItemLimitCategory]++
			}
			for _, gemItem := range gemItems {
				equippedGemIDs[gemItem.Entry]++
				if gemItem.ItemLimitCategory != 0 {
					equippedGemLimitCounts[gemItem.ItemLimitCategory]++
				}
			}
		}
		if record.bag == 0 && ((record.slot >= 19 && record.slot < inventorySlotBagEnd) || (record.slot >= 67 && record.slot < 74)) {
			if !record.isBag {
				mailItems = append(mailItems, record)
				invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
				s.debug("inventory bag slot rejected during login", "guid", state.GUID, "item", record.item, "entry", record.entry, "slot", record.slot, "reason", "item is not a bag")
				continue
			}
			if record.slot >= 67 && uint8(record.slot-67) >= state.BankBagSlots || record.slot >= 67 && !s.canUseItemData(ctx, state, record.data) {
				mailItems = append(mailItems, record)
				invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
				s.debug("bank bag rejected during login", "guid", state.GUID, "item", record.item, "entry", record.entry, "slot", record.slot, "reason", "bank bag slot or item requirements")
				continue
			}
			if record.slot < inventorySlotBagEnd {
				if !s.canUseItemData(ctx, state, record.data) {
					mailItems = append(mailItems, record)
					invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
					continue
				}
				if record.data.Class == itemClassQuiver {
					quiverConflict := false
					for bagItem, bagData := range rootBagData {
						if rootBagSlots[bagItem] >= 19 && rootBagSlots[bagItem] < inventorySlotBagEnd && bagData.Class == itemClassQuiver {
							quiverConflict = true
							break
						}
					}
					if quiverConflict {
						mailItems = append(mailItems, record)
						invalid = append(invalid, invalidInventoryRow{record: record, mail: true})
						continue
					}
				}
			}
			if record.containerSlots > 36 {
				record.containerSlots = 36
			}
			rootBags[record.item] = record.containerSlots
			rootBagData[record.item] = record.data
			rootBagSlots[record.item] = record.slot
		}
		inventoryItemCounts[item.Entry] += record.count
		if item.ItemLimitCategory != 0 {
			_, flags, _ := itemLimitCategory(item.ItemLimitCategory)
			if flags == 0 {
				inventoryLimitCounts[item.ItemLimitCategory] += record.count
			}
		}
	}
	// Player::_LoadInventory (Player.cpp:18397-18405): an item whose bag failed
	// placement travels with the bag to the problematic-items mail
	// (EQUIP_ERR_INT_BAG_ERROR); only a bag GUID with no inventory row at all
	// is deleted. A bag counts as failed only when it was mailed out of a bag
	// position (19-22 / 67-73) — a bag mailed from a keyring slot never enters
	// invalidBagMap (IsBagPos, Player.cpp:10174-10183), so its contents stay deleted.
	mailedBagGUIDs := make(map[int64]struct{})
	for _, mailed := range mailItems {
		if mailed.isBag && mailed.bag == 0 && ((mailed.slot >= 19 && mailed.slot < inventorySlotBagEnd) || (mailed.slot >= 67 && mailed.slot < 74)) {
			mailedBagGUIDs[mailed.item] = struct{}{}
		}
	}
	for i, row := range invalid {
		if row.deleteInstance && row.record.bag != 0 {
			if _, ok := mailedBagGUIDs[row.record.bag]; ok {
				invalid[i] = invalidInventoryRow{record: row.record, mail: true}
				mailItems = append(mailItems, row.record)
			}
		}
	}
	if len(invalid) == 0 {
		return false
	}
	var subject string
	if len(mailItems) > 0 {
		if err := wdb.QueryRowContext(ctx, "SELECT content_default FROM trinity_string WHERE entry = ?", langNotEquippedItem).Scan(&subject); err != nil {
			return false
		}
	}
	tx, err := cdb.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	if len(mailItems) > 0 {
		now := time.Now().Unix()
		for start := 0; start < len(mailItems); start += mailItemsPerMessage {
			end := start + mailItemsPerMessage
			if end > len(mailItems) {
				end = len(mailItems)
			}
			mailID := s.server.generateMailID()
			if _, err := tx.ExecContext(ctx, `INSERT INTO mail (id, messageType, stationery, mailTemplateId, sender, receiver, subject, body, has_items, expire_time, deliver_time, money, cod, checked)
				VALUES (?, 0, ?, 0, ?, ?, ?, ?, 1, ?, ?, 0, 0, ?)`, mailID, gmStationery, state.GUID, state.GUID, subject, "There were problems with equipping item(s).", now+mailExpiration, now, mailCheckCopied); err != nil {
				return false
			}
			for _, item := range mailItems[start:end] {
				if _, err := tx.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", state.GUID, item.item); err != nil {
					return false
				}
				if _, err := tx.ExecContext(ctx, "UPDATE item_instance SET owner_guid = ? WHERE guid = ?", state.GUID, item.item); err != nil {
					return false
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO mail_items (mail_id, item_guid, receiver) VALUES (?, ?, ?)", mailID, item.item, state.GUID); err != nil {
					return false
				}
			}
		}
	}
	for _, row := range invalid {
		if row.mail {
			continue
		}
		if row.deleteInstance {
			if row.record.item > 0 {
				if _, err := tx.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", state.GUID, row.record.item); err != nil {
					return false
				}
				if _, err := tx.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", row.record.item); err != nil {
					return false
				}
			} else if _, err := tx.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ?", state.GUID, row.record.bag, row.record.slot); err != nil {
				return false
			}
		} else if _, err := tx.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = ? AND slot = ? AND item = ?", state.GUID, row.record.bag, row.record.slot, row.record.item); err != nil {
			return false
		}
	}
	if err := tx.Commit(); err != nil {
		s.debug("inventory correction transaction failed", "guid", state.GUID, "error", err)
		return false
	}
	for _, row := range invalid {
		if !row.mail {
			s.debug("invalid inventory row removed", "guid", state.GUID, "item", row.record.item, "bag", row.record.bag, "slot", row.record.slot)
		}
	}
	return true
}

func (s *session) loadInventorySlots(ctx context.Context, state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.bag, ci.slot, ci.item, COALESCE(ii.itemEntry, 0)
		FROM character_inventory AS ci LEFT JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ? ORDER BY ci.bag, ci.slot`, state.GUID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var bag, slot, item, entry int64
		if rows.Scan(&bag, &slot, &item, &entry) != nil || bag != 0 || slot < 0 || slot >= playerInventoryCount || item <= 0 {
			continue
		}
		state.InventorySlots[slot] = uint64(item) | (uint64(0x4000) << 48)
		if slot >= currencyTokenSlotStart && slot < currencyTokenSlotEnd {
			s.addKnownCurrency(state, uint32(entry))
		}
	}
}

func (s *session) loadDailyQuests(ctx context.Context, state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT quest, time FROM character_queststatus_daily WHERE guid = ?", state.GUID)
	if err != nil {
		return
	}
	defer rows.Close()
	state.DungeonFinderQuests = make(map[uint32]struct{})
	index := 0
	for rows.Next() {
		var questID uint32
		var dailyTime int64
		if rows.Scan(&questID, &dailyTime) != nil || questID == 0 {
			continue
		}
		if dailyTime > state.LastDailyQuestTime {
			state.LastDailyQuestTime = dailyTime
		}
		var flags, specialFlags int64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(q.Flags, 0), COALESCE(a.SpecialFlags, 0) FROM quest_template AS q LEFT JOIN quest_template_addon AS a ON a.ID = q.ID WHERE q.ID = ?", questID).Scan(&flags, &specialFlags); err != nil {
				continue
			}
		}
		// Player::_LoadDailyQuestStatus (Player.cpp:18825-18876) slots any
		// non-DF quest row with a template, with no QUEST_FLAGS_DAILY
		// re-check: the table only ever holds daily quests by construction
		// (RewardQuest), so the daily flag is not re-validated at load.
		_, dungeonFinder := DailyQuestFieldStatus(uint32(flags), uint32(specialFlags))
		if dungeonFinder {
			state.DungeonFinderQuests[questID] = struct{}{}
			continue
		}
		if index >= playerDailyQuestsCount {
			break
		}
		state.DailyQuests[index] = questID
		index++
	}
}

func DailyQuestFieldStatus(flags, specialFlags uint32) (bool, bool) {
	dungeonFinder := specialFlags&0x08 != 0
	return flags&0x00001000 != 0 && !dungeonFinder, dungeonFinder
}

func (s *session) loadPeriodicQuestStatuses(ctx context.Context, state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	state.WeeklyQuests = make(map[uint32]struct{})
	state.MonthlyQuests = make(map[uint32]struct{})
	state.SeasonalQuests = make(map[uint32]map[uint32]struct{})
	cdb := s.server.CharactersStore.DB
	wdb := (*sql.DB)(nil)
	if s.server.WorldStore != nil {
		wdb = s.server.WorldStore.DB
	}
	// Player::_LoadWeeklyQuestStatus (Player.cpp:18878-18901),
	// _LoadSeasonalQuestStatus (:18903-18926) and _LoadMonthlyQuestStatus
	// (:18928-18950) skip rows whose quest has no template.
	if rows, err := cdb.QueryContext(ctx, "SELECT quest FROM character_queststatus_weekly WHERE guid = ?", state.GUID); err == nil {
		for rows.Next() {
			var questID uint32
			if rows.Scan(&questID) == nil && questID != 0 && (wdb == nil || characterQuestTemplateExists(ctx, wdb, questID)) {
				state.WeeklyQuests[questID] = struct{}{}
			}
		}
		rows.Close()
	}
	if rows, err := cdb.QueryContext(ctx, "SELECT quest FROM character_queststatus_monthly WHERE guid = ?", state.GUID); err == nil {
		for rows.Next() {
			var questID uint32
			if rows.Scan(&questID) == nil && questID != 0 && (wdb == nil || characterQuestTemplateExists(ctx, wdb, questID)) {
				state.MonthlyQuests[questID] = struct{}{}
			}
		}
		rows.Close()
	}
	if rows, err := cdb.QueryContext(ctx, "SELECT quest, event FROM character_queststatus_seasonal WHERE guid = ?", state.GUID); err == nil {
		for rows.Next() {
			var questID, eventID uint32
			if rows.Scan(&questID, &eventID) != nil || questID == 0 {
				continue
			}
			if wdb != nil && !characterQuestTemplateExists(ctx, wdb, questID) {
				continue
			}
			if state.SeasonalQuests[eventID] == nil {
				state.SeasonalQuests[eventID] = make(map[uint32]struct{})
			}
			state.SeasonalQuests[eventID][questID] = struct{}{}
		}
		rows.Close()
	}
}

const itemFlagsCustomRealTimeDuration uint32 = 0x0001
const itemTemplateFlagConjured uint32 = 0x00000002
const itemTemplateFlagIsWrapper uint32 = 0x00000200 // ITEM_FLAG_IS_WRAPPER (ItemTemplate.h:161)
const itemInstanceFlagSoulbound uint32 = 0x00000001
const itemInstanceFlagWrapped uint32 = 0x00000008
const itemInstanceFlagBOPTradeable uint32 = 0x00000100
const itemClassContainer uint32 = 1 // ITEM_CLASS_CONTAINER (ItemTemplate.h:300)
const itemInstanceFlagRefundable uint32 = 0x00001000
const itemInventoryTypeBag int64 = 18

func (s *session) validateInventoryTradeData(ctx context.Context, state *playerState) bool {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	cdb, wdb := s.server.CharactersStore.DB, s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, ii.flags
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND (ii.flags & ?) <> 0`, state.GUID, int64(itemInstanceFlagBOPTradeable))
	if err != nil {
		return false
	}
	type tradeItem struct{ guid, entry, flags int64 }
	items := make([]tradeItem, 0)
	for rows.Next() {
		var item tradeItem
		if rows.Scan(&item.guid, &item.entry, &item.flags) == nil {
			items = append(items, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false
	}
	rows.Close()
	changed := false
	clearTradeData := func(item tradeItem, deleteData bool) {
		_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagBOPTradeable), item.guid)
		if deleteData {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_soulbound_trade_data WHERE itemGuid = ?", item.guid)
		}
		changed = true
		s.debug("stale BOP trade data cleared", "guid", state.GUID, "item", item.guid)
	}
	for _, item := range items {
		var allowedPlayers string
		tradeErr := cdb.QueryRowContext(ctx, "SELECT allowedPlayers FROM item_soulbound_trade_data WHERE itemGuid = ? LIMIT 1", item.guid).Scan(&allowedPlayers)
		if tradeErr != nil {
			if errors.Is(tradeErr, sql.ErrNoRows) {
				clearTradeData(item, false)
				continue
			}
			if isMissingColumn(tradeErr) || strings.Contains(strings.ToLower(tradeErr.Error()), "no such table") {
				return changed
			}
			return changed
		}
		looters := make(map[uint64]struct{})
		for _, token := range strings.Fields(allowedPlayers) {
			guid, parseErr := strconv.ParseUint(token, 10, 64)
			if parseErr == nil && guid > 0 {
				looters[guid] = struct{}{}
			}
		}
		var stackable int64
		if templateErr := wdb.QueryRowContext(ctx, "SELECT COALESCE(stackable, 1) FROM item_template WHERE entry = ?", item.entry).Scan(&stackable); templateErr != nil {
			if isMissingColumn(templateErr) || strings.Contains(strings.ToLower(templateErr.Error()), "no such table") {
				return changed
			}
			continue
		}
		if len(looters) <= 1 || stackable != 1 || uint32(item.flags)&itemInstanceFlagSoulbound == 0 {
			clearTradeData(item, true)
		}
	}
	return changed
}

func (s *session) normalizeInventoryItemFields(ctx context.Context, state *playerState) bool {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	cdb, wdb := s.server.CharactersStore.DB, s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, COALESCE(ii.duration, 0), COALESCE(ii.flags, 0), COALESCE(ii.durability, 0), COALESCE(ii.randomPropertyId, 0), COALESCE(ii.enchantments, '')
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ?`, state.GUID)
	if err != nil {
		return false
	}
	type itemFields struct {
		guid, entry, duration, flags, durability, randomPropertyID int64
		enchantments                                               string
	}
	items := make([]itemFields, 0)
	for rows.Next() {
		var item itemFields
		if rows.Scan(&item.guid, &item.entry, &item.duration, &item.flags, &item.durability, &item.randomPropertyID, &item.enchantments) == nil {
			items = append(items, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false
	}
	rows.Close()
	changed := false
	for _, item := range items {
		var templateDuration, bonding, maxDurability int64
		if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(Duration, 0), COALESCE(Bonding, 0), COALESCE(MaxDurability, 0) FROM item_template WHERE entry = ?", item.entry).Scan(&templateDuration, &bonding, &maxDurability); err != nil {
			if isMissingColumn(err) || strings.Contains(strings.ToLower(err.Error()), "no such table") {
				return changed
			}
			continue
		}
		duration, flags, durability := item.duration, item.flags, item.durability
		if (templateDuration == 0) != (duration == 0) {
			duration = templateDuration
		}
		if uint32(flags)&itemInstanceFlagSoulbound != 0 && bonding == 0 {
			flags &^= int64(itemInstanceFlagSoulbound)
		}
		if uint32(flags)&itemInstanceFlagWrapped == 0 && durability > maxDurability {
			durability = maxDurability
		}
		if duration != item.duration || flags != item.flags || durability != item.durability {
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET duration = ?, flags = ?, durability = ? WHERE guid = ?", duration, flags, durability, item.guid)
			changed = true
			s.debug("inventory item fields normalized", "guid", state.GUID, "item", item.guid)
		}
		// Item::SetItemRandomProperties (Item.cpp:591-627) writes the
		// random-property enchants into slots 7-11 at creation; rows
		// minted before that seed existed carry the id alone, so the
		// equip-spell/damage enchant readers never see them. Backfill
		// only when every target slot still reads zero.
		if item.randomPropertyID != 0 {
			if seed := s.server.randomPropertyEnchantments(int32(item.randomPropertyID)); seed != "" {
				fields := strings.Fields(item.enchantments)
				for len(fields) < 36 {
					fields = append(fields, "0")
				}
				seedFields := strings.Fields(seed)
				firstSlot := 9
				if item.randomPropertyID < 0 {
					firstSlot = 7
				}
				empty := true
				for slot := firstSlot; slot < firstSlot+3; slot++ {
					if fields[slot*3] != "0" {
						empty = false
					}
				}
				if empty {
					for slot := firstSlot; slot < firstSlot+3; slot++ {
						fields[slot*3] = seedFields[slot*3]
					}
					_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET enchantments = ? WHERE guid = ?", strings.Join(fields, " ")+" ", item.guid)
					changed = true
				}
			}
		}
	}
	return changed
}

func (s *session) removeInactiveHolidayItems(ctx context.Context, state *playerState) bool {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	activeHolidays := s.server.cachedActiveGameHolidays(ctx)
	cdb, wdb := s.server.CharactersStore.DB, s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, ii.flags
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ?`, state.GUID)
	if err != nil {
		return false
	}
	type holidayItem struct{ guid, entry, flags int64 }
	items := make([]holidayItem, 0)
	for rows.Next() {
		var item holidayItem
		if rows.Scan(&item.guid, &item.entry, &item.flags) == nil {
			items = append(items, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false
	}
	rows.Close()
	changed := false
	for _, item := range items {
		if uint32(item.flags)&(itemInstanceFlagRefundable|itemInstanceFlagBOPTradeable) != 0 {
			continue
		}
		var holiday int64
		if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(HolidayId, 0) FROM item_template WHERE entry = ?", item.entry).Scan(&holiday); err != nil {
			if isMissingColumn(err) || strings.Contains(strings.ToLower(err.Error()), "no such table") {
				return changed
			}
			continue
		}
		if holiday == 0 {
			continue
		}
		if _, active := activeHolidays[holiday]; active {
			continue
		}
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", state.GUID, item.guid)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", item.guid)
		changed = true
		s.debug("inactive holiday item removed", "guid", state.GUID, "item", item.guid, "holiday", holiday)
	}
	return changed
}

func (s *session) updateOfflineRealtimeItemDurations(ctx context.Context, state *playerState) error {
	if s == nil || state == nil || state.LogoutTime <= 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil
	}
	elapsed := time.Now().Unix() - state.LogoutTime
	if elapsed <= 0 {
		return nil
	}
	// C++ stores ITEM_FIELD_DURATION in whole seconds (item_template.Duration
	// is seconds; Player::UpdateItemDuration decrements by GameTime::GetGameTime
	// diffs, which are time_t seconds — Player.cpp:1078). Decrement in seconds.
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, COALESCE(ii.duration, 0), ii.count
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ii.duration > 0`, state.GUID)
	if err != nil {
		if missingTable(err) || isMissingColumn(err) {
			return nil
		}
		return err
	}
	type realtimeItem struct{ guid, entry, duration, count int64 }
	items := make([]realtimeItem, 0)
	for rows.Next() {
		var item realtimeItem
		if rows.Scan(&item.guid, &item.entry, &item.duration, &item.count) == nil {
			var flags int64
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(flagsCustom, 0) FROM item_template WHERE entry = ?", item.entry).Scan(&flags); err == nil && uint32(flags)&itemFlagsCustomRealTimeDuration != 0 {
				items = append(items, item)
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, item := range items {
		if item.duration <= elapsed {
			// Item::UpdateDuration (Item.cpp:305-320) fires OnItemExpire
			// before DestroyItem, and the offline realtime arm runs it at
			// login (Player.cpp:17989: UpdateItemDuration(time_diff,
			// true)); the online tick already mirrors both hooks. The
			// player object is nil this early in login (playerLoaded is
			// set after loadPlayerState), so the expire hook receives a
			// nil player — pushValue maps it to Lua nil — while the
			// entry still identifies the item. OnRemove follows, as in
			// the online tick; the item row still exists, so the remove
			// hook can resolve its object.
			s.fireItemEvent(ctx, uint32(item.entry), scripting.ItemEventOnExpire, s.luaPlayer(), uint32(item.entry))
			// DestroyItem's contained-item recursion
			// (Player.cpp:12640-12642) destroys contents before the
			// bag itself, as in the online tick.
			var contained []int64
			if rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = ?", state.GUID, item.guid); err == nil {
				for rows.Next() {
					var cg int64
					if rows.Scan(&cg) == nil {
						contained = append(contained, cg)
					}
				}
				rows.Close()
			}
			for _, cg := range contained {
				s.fireItemRemoveHook(ctx, uint64(cg))
			}
			s.fireItemRemoveHook(ctx, uint64(item.guid))
			// SaveToDB ITEM_REMOVED legs (Item.cpp:380-397).
			for _, cg := range contained {
				s.setItemNotRefundable(ctx, uint64(cg))
				s.clearSoulboundTradeable(ctx, uint64(cg))
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_gifts WHERE item_guid = ?", cg)
				s.server.removeStoredContainerLoot(ctx, uint64(cg))
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", cg)
			}
			s.setItemNotRefundable(ctx, uint64(item.guid))
			s.clearSoulboundTradeable(ctx, uint64(item.guid))
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_gifts WHERE item_guid = ?", item.guid)
			s.server.removeStoredContainerLoot(ctx, uint64(item.guid))
			if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND bag = ?", state.GUID, item.guid); err != nil {
				return err
			}
			if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", state.GUID, item.guid); err != nil {
				return err
			}
			if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", item.guid); err != nil {
				return err
			}
			s.adjustQuestItemCountForState(ctx, state, uint32(item.entry), uint32(item.count), false, false)
			continue
		}
		if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE item_instance SET duration = ? WHERE guid = ?", item.duration-elapsed, item.guid); err != nil {
			return err
		}
	}
	return nil
}

func (s *session) updateOfflineItemLoadState(ctx context.Context, state *playerState) bool {
	if s == nil || state == nil || state.LogoutTime <= 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	elapsed := time.Now().Unix() - state.LogoutTime
	if elapsed <= 0 {
		return false
	}
	cdb, wdb := s.server.CharactersStore.DB, s.server.WorldStore.DB
	rows, err := cdb.QueryContext(ctx, `SELECT ci.item, ii.itemEntry, ii.flags, ii.playedTime
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item WHERE ci.guid = ?`, state.GUID)
	if err != nil {
		return false
	}
	type itemLoadState struct{ guid, entry, flags, playedTime int64 }
	var items []itemLoadState
	for rows.Next() {
		var item itemLoadState
		if rows.Scan(&item.guid, &item.entry, &item.flags, &item.playedTime) == nil {
			items = append(items, item)
		}
	}
	rows.Close()
	changed := false
	for _, item := range items {
		var templateFlags int64
		if wdb.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0) FROM item_template WHERE entry = ?", item.entry).Scan(&templateFlags) != nil {
			continue
		}
		if elapsed > 15*60 && uint32(templateFlags)&itemTemplateFlagConjured != 0 {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_inventory WHERE guid = ? AND item = ?", state.GUID, item.guid)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_instance WHERE guid = ?", item.guid)
			changed = true
			continue
		}
		if uint32(item.flags)&itemInstanceFlagRefundable == 0 {
			continue
		}
		// Player::_LoadInventory (Player.cpp:18480-18493): an expired 2h
		// refund window deletes the refund data and clears the refundable
		// flag. Go's playedTime is the purchase-time T0 seed (see
		// recordVendorRefund), so expiry is T0 + 2h < the owner's total
		// played time — the same shape as soulboundTradeExpired, not the
		// old accumulated-seconds read.
		if item.playedTime+2*60*60 < int64(state.TotalPlayedTime) {
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), item.guid)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM item_refund_instance WHERE item_guid = ? AND player_guid = ?", item.guid, state.GUID)
			changed = true
			continue
		}
		var refundCount int64
		if cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM item_refund_instance WHERE item_guid = ? AND player_guid = ?", item.guid, state.GUID).Scan(&refundCount) == nil && refundCount == 0 {
			_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET flags = flags & ? WHERE guid = ?", ^int64(itemInstanceFlagRefundable), item.guid)
			changed = true
		}
	}
	return changed
}

const (
	restStateRested       uint8 = 1
	restStateNotRafLinked uint8 = 2
	restStateRafLinked    uint8 = 6
)

func (s *session) setRestBonus(state *playerState, bonus float32, nextLevelXP uint32) {
	if state == nil {
		return
	}
	maxLevel := uint8(80)
	if s != nil && s.server != nil && s.server.Config.MaxPlayerLevel > 0 && s.server.Config.MaxPlayerLevel < 256 {
		maxLevel = uint8(s.server.Config.MaxPlayerLevel)
	}
	if state.Level >= maxLevel {
		bonus = 0
	}
	if bonus < 0 {
		bonus = 0
	}
	maxRestBonus := float32(nextLevelXP) * 1.5 / 2
	if bonus > maxRestBonus {
		bonus = maxRestBonus
	}
	state.RestBonus = bonus
	// Player::SetRestBonus (Player.cpp:21494-21502): a recruit-a-friend
	// link (plus recruiter/recruited account state) pins the client rest
	// state to REST_STATE_RAF_LINKED; otherwise the bonus thresholds decide.
	if s != nil && s.getsRecruitAFriendBonus(true) && (s.isRecruiter || s.recruiterID != 0) {
		state.RestState = restStateRafLinked
	} else {
		if bonus > 10 {
			state.RestState = restStateRested
		} else if bonus <= 1 {
			state.RestState = restStateNotRafLinked
		}
	}
}

func (s *session) applyOfflineRestBonus(ctx context.Context, state *playerState) {
	if state == nil {
		return
	}
	// Player::LoadFromDB (Player.cpp:17850): time_diff is uint32(now -
	// logoutTime), so a future logout_time wraps to a huge span and the
	// SetRestBonus clamp caps it at the max — mirrored here. A zero
	// logout_time (never saved) wraps the same way, so it also accrues to
	// the clamp.
	timeDiff := uint32(time.Now().Unix() - state.LogoutTime)
	maxLevel := uint8(80)
	if s != nil && s.server != nil && s.server.Config.MaxPlayerLevel > 0 && s.server.Config.MaxPlayerLevel < 256 {
		maxLevel = uint8(s.server.Config.MaxPlayerLevel)
	}
	if timeDiff > 0 && state.Level > 0 && int(state.Level) < len(xpCurve) && state.Level < maxLevel {
		wildernessRate, tavernRate := float32(1), float32(1)
		if s != nil && s.server != nil {
			wildernessRate = float32(s.server.Config.RestOfflineInWildernessRate)
			tavernRate = float32(s.server.Config.RestOfflineInTavernOrCityRate)
		}
		bubble := float32(0.031) * wildernessRate
		if state.LogoutResting {
			bubble = float32(0.125) * tavernRate
		}
		nextLevelXP := float32(nextLevelXPFor(s.server, ctx, state.Level))
		state.RestBonus += float32(timeDiff) * (nextLevelXP / 72000) * bubble
	}
	s.setRestBonus(state, state.RestBonus, nextLevelXPFor(s.server, ctx, state.Level))
}

func (s *session) loadFishingSteps(ctx context.Context, state *playerState) error {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	var steps int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT fishingSteps FROM character_fishingsteps WHERE guid = ?", state.GUID).Scan(&steps)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || missingTable(err) {
			return nil
		}
		return err
	}
	if steps > 255 {
		steps = 255
	}
	if steps > 0 {
		state.FishingSteps = uint8(steps)
	}
	return nil
}

func (s *session) loadInstanceState(ctx context.Context, state *playerState) error {
	if s == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	var instanceID, instanceModeMask int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(CAST(instance_id AS INTEGER), 0), COALESCE(CAST(instance_mode_mask AS INTEGER), 0) FROM characters WHERE guid = ?", state.GUID).Scan(&instanceID, &instanceModeMask)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || isMissingColumn(err) {
			return nil
		}
		return err
	}
	if instanceID > 0 {
		state.InstanceID = uint32(instanceID)
	}
	if instanceModeMask > 0 {
		state.InstanceModeMask = uint32(instanceModeMask)
		// Player::LoadFromDB (Player.cpp:17538-17546) applies the mask
		// difficulties first and _LoadGroup then overrides them with the
		// group's ("always aligned with the group's settings"); Go loads
		// the group first, so the mask must not overwrite grouped
		// difficulties here. DUNGEON_DIFFICULTY_EPIC is 2 (DBCEnums.h:294),
		// valid up to MAX_DUNGEON_DIFFICULTY 3.
		if s.groupID == 0 {
			dungeonDifficulty := uint8(instanceModeMask & 0x0F)
			if dungeonDifficulty < 3 {
				state.DungeonDifficulty = dungeonDifficulty
			}
			raidDifficulty := uint8((instanceModeMask >> 4) & 0x0F)
			if raidDifficulty < 4 {
				state.RaidDifficulty = raidDifficulty
			}
		}
	}
	return nil
}

func (s *session) validateBoundInstances(ctx context.Context, guid uint64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	cdb := s.server.CharactersStore.DB
	// Player::_LoadBoundInstances (Player.cpp:18987-19048) LEFT JOINs
	// instance, so a character_instance row whose instance row is gone
	// reads map/difficulty NULL and is deleted (mapId 0 has no map
	// entry); an inner join would silently skip the orphan instead.
	rows, err := cdb.QueryContext(ctx, `SELECT ci.instance, ci.permanent, i.map, i.difficulty, ci.extendState
		FROM character_instance AS ci LEFT JOIN instance AS i ON i.id = ci.instance WHERE ci.guid = ?`, guid)
	if err != nil {
		return
	}
	type boundRow struct {
		instanceID, permanent, extendState int64
		mapID, difficulty                  sql.NullInt64
	}
	var bounds []boundRow
	for rows.Next() {
		var row boundRow
		if rows.Scan(&row.instanceID, &row.permanent, &row.mapID, &row.difficulty, &row.extendState) == nil && row.instanceID > 0 {
			bounds = append(bounds, row)
		}
	}
	_ = rows.Close()
	for _, row := range bounds {
		instanceID, permanent, extendState, mapID, difficulty := row.instanceID, row.permanent, row.extendState, row.mapID, row.difficulty
		// Player::_LoadBoundInstances (Player.cpp:18987-19048): difficulty >=
		// MAX_DIFFICULTY (4, DBCEnums.h:296) deletes the bind, and a bind
		// with no GetMapDifficultyData row is deleted too.
		invalid := !mapID.Valid || !difficulty.Valid || difficulty.Int64 < 0 || difficulty.Int64 >= 4
		if s.server.Data != nil && mapID.Valid && mapID.Int64 >= 0 {
			entry, found, mapErr := s.server.Data.Map(uint32(mapID.Int64))
			if mapErr == nil && (!found || !entry.IsDungeon()) {
				invalid = true
			}
			if difficulty.Valid && difficulty.Int64 >= 0 {
				if _, diffFound, diffErr := s.server.Data.MapDifficulty(uint32(mapID.Int64), uint32(difficulty.Int64)); diffErr == nil && !diffFound {
					invalid = true
				}
			}
		}
		if permanent == 0 && s.groupID != 0 {
			invalid = true
		}
		if invalid {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_instance WHERE guid = ? AND instance = ?", guid, instanceID)
		}
		_ = extendState
	}
}

// createHealth mirrors Unit::GetCreateHealth (Unit.h:1351): the class base health, before stamina and gear.
func (state *playerState) createHealth() uint32 {
	if state.BaseHealth != 0 {
		return state.BaseHealth
	}
	return maxUint32(state.MaxHealth, 1)
}

func (s *session) calculatePlayerStats(ctx context.Context, state *playerState) error {
	if state == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil
	}
	// Player::UpdateStats (StatSystem.cpp:108-114): the owner's stamina and
	// intellect feed the pet's Guardian::UpdateStats (stamina -> max health,
	// intellect -> max mana). Snapshot the pre-rebuild values so the
	// pet-stat refresh at the end fires only on a real change. The armor
	// snapshot feeds the Player::UpdateArmor pet arm (StatSystem.cpp:281-283):
	// the 35% owner-armor leg of Guardian::UpdateArmor recomputes from the
	// owner's live armor on every owner armor change.
	var oldSta, oldInt uint32
	if len(state.Stats) > 3 {
		oldSta, oldInt = state.Stats[2], state.Stats[3]
	}
	oldArmor := state.Armor
	lvl := state.Level
	if lvl < 1 {
		lvl = 1
	} else if lvl > 80 {
		lvl = 80
	}
	// 1. Base stats from player_levelstats
	var str, agi, sta, inte, spi int64
	err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT str, agi, sta, inte, spi FROM player_levelstats WHERE race = ? AND class = ? AND level = ?", state.Race, state.Class, lvl).Scan(&str, &agi, &sta, &inte, &spi)
	if err != nil {
		str = int64(20 + int(lvl)*2)
		agi = int64(20 + int(lvl)*2)
		sta = int64(20 + int(lvl)*2)
		inte = int64(20 + int(lvl)*2)
		spi = int64(20 + int(lvl)*2)
	}
	state.Stats[0] = uint32(str)
	state.Stats[1] = uint32(agi)
	state.Stats[2] = uint32(sta)
	state.Stats[3] = uint32(inte)
	state.Stats[4] = uint32(spi)
	state.BaseStats = state.Stats
	// Reference ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_STAT: absolute per-stat
	// progress (asset: 0 str, 1 agi, 2 sta, 3 int, 4 spi).
	for statIndex, statValue := range state.Stats {
		s.setAchievementCriteria(criteriaTypeHighestStat, uint32(statIndex), statValue)
	}

	// Base health and base mana from player_classlevelstats
	var baseHealth, baseMana int64
	_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT basehp, basemana FROM player_classlevelstats WHERE class = ? AND level = ?", state.Class, lvl).Scan(&baseHealth, &baseMana)
	if baseHealth <= 0 {
		baseHealth = int64(20 + int(lvl)*15)
	}
	if baseMana <= 0 {
		baseMana = int64(80 + int(lvl)*20)
	}
	state.BaseMana, state.BaseHealth = uint32(baseMana), uint32(baseHealth)
	// Reference ACHIEVEMENT_CRITERIA_TYPE_HIGHEST_POWER (asset 0 = mana).
	if state.MaxPowers[0] < uint32(baseMana) {
		s.setAchievementCriteria(criteriaTypeHighestPower, 0, uint32(baseMana))
	}

	// Default unarmed weapon speeds and damages.
	// Player::_ApplyWeaponDamage (Player.cpp:7821-7822) never calls
	// SetAttackTime in feral form, so the shapeshift form's combat round
	// time (written by loadTransformDisplay before this rebuild) must
	// survive; the weapon damage rows are superseded by the level-based
	// feral formula below (StatSystem.cpp:586-595).
	feralForm := state.isInFeralForm()
	// Unit::CanUseAttackType (Unit.cpp:2462-2475): a disarmed attack type's
	// weapon arms never apply — Player::_ApplyWeaponDamage
	// (Player.cpp:7772-7775) early-outs on apply while the flag is set.
	disarmedMain := state.UnitFlags&unitFlagDisarmed != 0
	disarmedOffhand := state.UnitFlags2&unitFlag2DisarmOffhand != 0
	disarmedRanged := state.UnitFlags2&unitFlag2DisarmRanged != 0
	state.MinDamage = 1.0
	state.MaxDamage = 2.0
	state.MinSecondDamage = 0
	state.MaxSecondDamage = 0
	state.SecondDamageSchool = spellSchoolMaskNormal
	state.MainhandDamageSchool = spellSchoolMaskNormal
	state.OffhandDamageSchool = spellSchoolMaskNormal
	state.RangedDamageSchool = spellSchoolMaskNormal
	if !feralForm {
		state.AttackTime = 2000
	}
	state.MinOffhandDamage = 1.0
	state.MaxOffhandDamage = 2.0
	state.HasOffhandWeapon = false
	// Player::CalculateMinMaxDamage (StatSystem.cpp:571-580): a disarmed
	// off-hand attack returns 0/0 — the 1.0/2.0 defaults above are the
	// BASE_MINDAMAGE/BASE_MAXDAMAGE main-hand fallback only. The slot arms
	// below skip disarmed slots without zeroing, so the zeroing lands here;
	// the feral arm below still supersedes all three rows (C++ checks
	// feral first).
	if disarmedOffhand {
		state.MinOffhandDamage = 0
		state.MaxOffhandDamage = 0
	}
	state.MinOffhandSecondDamage = 0
	state.MaxOffhandSecondDamage = 0
	state.OffhandSecondDamageSchool = spellSchoolMaskNormal
	if !feralForm {
		state.OffhandAttackTime = 2000
	}
	state.MinRangedDamage = 1.0
	state.MaxRangedDamage = 2.0
	// Player::CalculateMinMaxDamage (StatSystem.cpp:571-580): a disarmed
	// ranged attack returns 0/0 (see the off-hand arm above); the ammo/RAP
	// legs below are gated the same way, and the feral arm below still
	// supersedes all three rows.
	if disarmedRanged {
		state.MinRangedDamage = 0
		state.MaxRangedDamage = 0
	}
	if !feralForm {
		state.RangedAttackTime = 2000
	}
	state.BaseFeralAP = 0
	state.CombatReach = 1.5
	state.Armor = 0
	state.Block = 0
	state.AttackPower = 0
	state.RangedAttackPower = 0
	state.ItemManaRegenBonus = 0
	state.ItemHealthRegenBonus = 0
	for i := range state.Resistances {
		state.Resistances[i] = 0
	}
	state.ItemHealthBonus = 0
	state.ItemManaBonus = 0
	state.EnchantStatBonus = [5]uint32{}
	state.EnchantResistBonus = [7]uint32{}
	state.TotalArmorBonus = 0
	state.SpellPower = 0
	state.BaseSpellPower = 0
	state.SpellPenetration = 0
	for i := range state.CombatRatings {
		state.CombatRatings[i] = 0
	}

	// 2. Iterate equipped items (slots 0..18)
	brokenRangedWeapon := false
	equippedItems, err := s.loadEquippedItemStats(ctx, state)
	if err != nil {
		return err
	}
	for _, item := range equippedItems {
		slot, armor, block, delay := item.Slot, item.Armor, item.Block, item.Delay
		minDmg, maxDmg := item.MinDamage, item.MaxDamage
		st, sv := item.StatTypes, item.StatValues
		// Player::_ApplyItemBonuses scaling leg (Player.cpp:7517-7533,
		// 7702-7720): a ScalingStatDistribution item takes its stats,
		// armor and first-row weapon damage from ScalingStatValues at
		// min(level, Maxlevel) instead of the template rows.
		ssd, ssv, scaled := s.scalingStatsFor(uint32(state.Level), item)
		if scaled {
			if scaledArmor := ssv.ArmorMod(item.ScalingStatValue); scaledArmor != 0 {
				armor = int64(scaledArmor)
			}
			if dpsMod := ssv.DPSMod(item.ScalingStatValue); dpsMod != 0 {
				average := float64(dpsMod) * float64(delay) / 1000.0
				minDmg = 0.7 * average
				maxDmg = 1.3 * average
			}
		}
		// Player::_ApplyAllItemMods first loop (Player.cpp:8364-8370):
		// a broken item contributes no item bonuses — DurabilityPointsLoss
		// sheds them via _ApplyItemMods(false) the moment durability hits 0
		// (Player.cpp:4976-4978). The disarm half of the loop-1 gate stays out:
		// HandleAuraModDisarm never touches _ApplyItemBonuses, only weapon
		// damage and item-dependent auras (SpellAuraEffects.cpp:2284-2346), so
		// a disarmed weapon keeps its stats; its damage arms below already
		// gate on the disarm flags. Enchant stats ride the broken gate inside
		// applyItemStatEnchantment (equipment_stats.go:481).
		broken := item.broken()
		// Unit::haveOffhandWeapon (Unit.cpp:489-495): the player arm is
		// GetWeaponForAttack(OFF_ATTACK, true) (Player.cpp:10083-10109) —
		// slot 16 holds a weapon-class item that is not broken. Shields
		// and off-hand frills share slot 16 but are not weapons, and the
		// disarm gate below does not apply: GetWeaponForAttack never
		// consults the disarm flags.
		if slot == 16 && item.Class == itemClassWeapon && !broken {
			state.HasOffhandWeapon = true
		}
		if slot == 17 && item.Class == itemClassWeapon && broken {
			brokenRangedWeapon = true
		}
		// Player::_ApplyItemBonuses armor leg (Player.cpp:7708-7729):
		// unscaled template armor drops ArmorDamageModifier, which
		// re-lands as TOTAL_VALUE; the armor itself is BASE_VALUE
		// only for cloth/leather/mail/plate/shield armor-class items
		// and TOTAL_VALUE otherwise, so the aura-142 BASE_PCT
		// multiply covers only the BASE leg (state.Armor).
		if !broken {
			if !scaled && armor > 0 && item.ArmorDamageModifier != 0 {
				armor = int64(uint32(armor) - uint32(item.ArmorDamageModifier))
			}
			if armor > 0 {
				if item.Class == 4 && (item.SubClass == 1 || item.SubClass == 2 || item.SubClass == 3 || item.SubClass == 4 || item.SubClass == 6) {
					state.Armor += uint32(armor)
				} else {
					state.TotalArmorBonus += uint32(armor)
				}
			}
			if item.ArmorDamageModifier > 0 {
				state.TotalArmorBonus += uint32(item.ArmorDamageModifier)
			}
		}
		if !broken && block > 0 {
			state.Block += uint32(block)
		}
		for r := 0; r < 6; r++ {
			if !broken && item.Resists[r] > 0 {
				state.Resistances[r+1] += uint32(item.Resists[r])
			}
		}
		// Weapon slots: 15 = Main Hand, 16 = Off Hand, 17 = Ranged.
		// Player::_ApplyWeaponDamage (Player.cpp:7772-7831): in feral form
		// the weapon damage is calculated from stats only
		// (CalculateMinMaxDamage, StatSystem.cpp:586-595) and the weapon
		// delay never reaches SetAttackTime (Player.cpp:7822), so the
		// whole arm is skipped here; the level-based damage is written
		// after the ranged legs below. The damageIndex > 0 rows feed raw
		// weapon damage only, summed by UpdateDamagePhysical
		// (StatSystem.cpp:62-92).
		if !feralForm {
			// Player::_ApplyWeaponDamage (Player.cpp:7772-7812): a broken
			// weapon's damage never reaches SetBaseWeaponDamage
			// (GetWeaponForAttack(type, true) returns nil for broken
			// items), so the base attack falls back to
			// BASE_MINDAMAGE/BASE_MAXDAMAGE (1/2, the defaults above)
			// and the off-hand/ranged rows stay 0. The delay arms below
			// carry their own broken gate (strip 126); the second-damage
			// rows are gated at their assignments.
			if item.broken() {
				minDmg, maxDmg = 0, 0
			}
			// GetMeleeDamageSchoolMask (Player.cpp:7832-7838) reads the
			// useable weapon per slot — GetWeaponForAttack(useable=true)
			// (Player.cpp:10083-10109) returns nil for broken/non-weapon
			// and, via GetUseableItemByPos -> CanUseAttackType
			// (Player.cpp:10045-10050, Unit.cpp:2462-2475), for a
			// disarmed slot; all read NORMAL.
			if !item.broken() && item.Class == itemClassWeapon && item.DamageType <= 6 {
				switch slot {
				case 15:
					if !disarmedMain {
						state.MainhandDamageSchool = uint32(1) << item.DamageType
					}
				case 16:
					if !disarmedOffhand {
						state.OffhandDamageSchool = uint32(1) << item.DamageType
					}
				case 17:
					if !disarmedRanged {
						state.RangedDamageSchool = uint32(1) << item.DamageType
					}
				}
			}
			if slot == 15 && !disarmedMain {
				if minDmg > 0 {
					state.MinDamage = float32(minDmg)
				}
				if maxDmg > 0 {
					state.MaxDamage = float32(maxDmg)
				}
				// UpdateDamagePhysical sums only Damage[0..1]
				// (MAX_ITEM_PROTO_DAMAGES=2, StatSystem.cpp:62-92); rows
				// 3..5 are dead in C++.
				if item.ExtraMinDamage[0] > 0 && !item.broken() {
					state.MinDamage += float32(item.ExtraMinDamage[0])
				}
				if item.ExtraMaxDamage[0] > 0 && !item.broken() {
					state.MaxDamage += float32(item.ExtraMaxDamage[0])
				}
				if !item.broken() {
					state.MinSecondDamage = float32(item.ExtraMinDamage[0])
					state.MaxSecondDamage = float32(item.ExtraMaxDamage[0])
					// Player::GetMeleeDamageSchoolMask (Player.cpp:7832-7838)
					// reads the weapon through GetWeaponForAttack(useable=true),
					// which returns nil for broken items — a broken weapon's
					// second row reports NORMAL, not its template school.
					state.SecondDamageSchool = uint32(1) << item.ExtraDamageType[0]
				}
				// Player::SetRegularAttackTime (Player.cpp:5721-5733): a
				// broken weapon's Delay never reaches SetAttackTime
				// (GetWeaponForAttack(type, true) returns nil for broken
				// items), so the attack time stays BASE_ATTACK_TIME.
				if delay > 0 && !item.broken() {
					state.AttackTime = uint32(delay)
				}
			} else if slot == 16 && !disarmedOffhand {
				if minDmg > 0 {
					state.MinOffhandDamage = float32(minDmg)
				}
				if maxDmg > 0 {
					state.MaxOffhandDamage = float32(maxDmg)
				}
				// UpdateDamagePhysical sums only Damage[0..1]
				// (MAX_ITEM_PROTO_DAMAGES=2, StatSystem.cpp:62-92); rows
				// 3..5 are dead in C++.
				if item.ExtraMinDamage[0] > 0 && !item.broken() {
					state.MinOffhandDamage += float32(item.ExtraMinDamage[0])
				}
				if item.ExtraMaxDamage[0] > 0 && !item.broken() {
					state.MaxOffhandDamage += float32(item.ExtraMaxDamage[0])
				}
				if !item.broken() {
					state.MinOffhandSecondDamage = float32(item.ExtraMinDamage[0])
					state.MaxOffhandSecondDamage = float32(item.ExtraMaxDamage[0])
					// Player::GetMeleeDamageSchoolMask (Player.cpp:7832-7838):
					// GetWeaponForAttack(useable=true) returns nil for broken
					// items, so a broken off-hand's second row reports NORMAL.
					state.OffhandSecondDamageSchool = uint32(1) << item.ExtraDamageType[0]
				}
				if delay > 0 && !item.broken() {
					state.OffhandAttackTime = uint32(delay)
				}
			} else if slot == 17 && !disarmedRanged {
				if minDmg > 0 {
					state.MinRangedDamage = float32(minDmg)
				}
				if maxDmg > 0 {
					state.MaxRangedDamage = float32(maxDmg)
				}
				// UpdateDamagePhysical sums only Damage[0..1]
				// (MAX_ITEM_PROTO_DAMAGES=2, StatSystem.cpp:62-92); rows
				// 3..5 are dead in C++.
				if item.ExtraMinDamage[0] > 0 && !item.broken() {
					state.MinRangedDamage += float32(item.ExtraMinDamage[0])
				}
				if item.ExtraMaxDamage[0] > 0 && !item.broken() {
					state.MaxRangedDamage += float32(item.ExtraMaxDamage[0])
				}
				if delay > 0 && !item.broken() {
					state.RangedAttackTime = uint32(delay)
				}
			}
		}
		// Player::_ApplyItemBonuses druid leg (Player.cpp:7757-7770) via
		// Player::ApplyFeralAPBonus (StatSystem.cpp:331-335): feral AP
		// bonus from weapon DPS. dpsMod comes from ScalingStatValues
		// (ItemTemplate::getFeralBonus(dpsMod), ItemTemplate.cpp:68-78).
		if state.Class == 11 && item.Class == itemClassWeapon && item.SubClass < 32 &&
			(uint32(1)<<item.SubClass)&0x02A5F3 != 0 && !broken {
			// ItemTemplate::getDPS (ItemTemplate.cpp:57-66) sums only
			// MAX_ITEM_PROTO_DAMAGES = 2 rows (Damage[0..1]); getFeralBonus
			// (ItemTemplate.cpp:68-78); the mask 0x02A5F3 is the
			// melee-weapon ItemSubClassMask.dbc mask. ExtraMin/MaxDamage[0]
			// is Damage[1] (dmg_min2); rows 3..5 are dead in C++.
			// getDPS/getFeralBonus compute in float32
			// (ItemTemplate.cpp:56-80); Delay == 0 zeroes getDPS
			// but the extraDPS arm still counts.
			var dps float32
			if item.Delay != 0 {
				temp := float32(item.MinDamage) + float32(item.MaxDamage) +
					float32(item.ExtraMinDamage[0]) + float32(item.ExtraMaxDamage[0])
				dps = temp * 500.0 / float32(item.Delay)
			}
			if scaled {
				dps += float32(ssv.DPSMod(item.ScalingStatValue))
			}
			if bonus := int32(dps*14.0) - 767; bonus > 0 {
				state.BaseFeralAP += uint32(bonus)
			}
		}
		// Stats
		if !broken && scaled {
			for k := 0; k < 10; k++ {
				if ssd.StatID[k] < 0 {
					continue
				}
				val := int64(ssv.SSDMultiplier(item.ScalingStatValue)) * int64(ssd.Bonus[k]) / 10000
				s.applyPlayerItemStat(state, uint32(ssd.StatID[k]), val)
			}
			// Player.cpp:7702-7704: spell power from ScalingStatValue.
			if spellBonus := ssv.SpellBonus(item.ScalingStatValue); spellBonus != 0 {
				s.applyPlayerItemStat(state, itemModSpellPower, int64(spellBonus))
			}
		} else if !broken {
			for k := 0; k < 10; k++ {
				s.applyPlayerItemStat(state, uint32(st[k]), sv[k])
			}
		}
		if err := s.applyPlayerItemStatEnchants(state, item); err != nil {
			return err
		}
	}

	// Aura stat modifiers (aura_stats.go): the flat 29 and pct 80/137
	// folds apply on top of the item totals before the derived stats,
	// like Unit::UpdateStats (StatSystem.cpp) feeding UpdateMaxHealth /
	// Unit::GetTotalStatValue (Unit.cpp:9424-9433):
	// ((BASE_VALUE + CreateStat) * BASE_PCT + TOTAL_VALUE) * TOTAL_PCT.
	// Item stats ride BASE_VALUE (Player.cpp:7542-7564), so the aura-80
	// basePct multiply covers them too, not just the create stat. At this
	// point state.Stats holds base + items only (aura residue is
	// impossible: every entry path rebuilds from BaseStats).
	statFlat, statBaseMult, statTotalMult, statDisplayMult, statPosFlat, statNegFlat := s.auraStatMods(0)
	for i := 0; i < 5; i++ {
		items := int64(state.Stats[i]) - int64(state.BaseStats[i])
		// GetTotalStatValue keeps float through both pct legs and
		// truncates once in SetStat (Unit.cpp:9429-9432, StatSystem.cpp:
		// 105-110); SetStat routes through SetStatInt32Value
		// (Object.cpp:764-770), clamping a negative total at 0.
		v := (float64(int64(state.BaseStats[i])+items)*float64(statBaseMult[i]) + float64(statFlat[i]) + float64(state.EnchantStatBonus[i])) * float64(statTotalMult[i])
		if v < 0 {
			v = 0
		}
		state.Stats[i] = uint32(int32(v))
		// Unit::UpdateStatBuffMod (Unit.cpp:5094-5151): the display split
		// is the item-template flat (UNIT_MOD_STAT BASE_VALUE; enchant
		// stats are TOTAL_VALUE and stay out) plus the aura-29 flat
		// leg, each split by sign, times the gated 80/137 pct factor. The level base stat never enters it, and the guardian
		// leg stays out (no Go guardian stat model).
		factor := statDisplayMult[i]
		var pos, neg float32
		if items > 0 {
			pos += float32(items)
		} else {
			neg += float32(items)
		}
		pos += float32(statPosFlat[i])
		neg += float32(statNegFlat[i])
		state.PosStatMods[i] = pos * factor
		state.NegStatMods[i] = neg * factor
	}

	// Aura resistance modifiers (aura_resistance.go): the per-school
	// (BASE_VALUE*BASE_PCT + TOTAL_VALUE)*TOTAL_PCT bucket math re-runs on
	// every rebuild like Player::UpdateResistances (StatSystem.cpp:245); the
	// item totals accumulated above are the non-aura base the fold builds on.
	state.Resistances = s.effectiveResistances(state.Resistances, state.EnchantResistBonus)

	// Aura rating modifiers (aura_rating.go): HandleModRating (189) flat folds
	// plus the MOD_RATING_FROM_STAT (220) stat-pct leg of Player::UpdateRating
	// (Player.cpp:5631-5636), clamped at 0. Gear ratings are final here and
	// state.Stats holds the fully derived stats the 220 leg needs, so the
	// materialized CombatRatings match C++'s broadcast
	// (PLAYER_FIELD_COMBAT_RATING_1+i) and every consumer — dodge, parry,
	// block, hit, crit, haste, expertise, armor penetration — sees the C++
	// value, including the haste attack/cast-time cascade of ApplyRatingMod.
	s.applyAuraRatingFolds(state)

	// 3. Derived stats (TrinityCore StatSystem.cpp:309-360)
	totalSta := state.Stats[2]
	totalInte := state.Stats[3]
	totalStr := state.Stats[0]
	totalAgi := state.Stats[1]

	state.MaxHealth = uint32(baseHealth) + staminaHealthBonus(totalSta) + state.ItemHealthBonus
	// Player::UpdateMaxPower (StatSystem.cpp:318-329) runs for every power:
	// ((BASE_VALUE item mana + CreatePower) * BASE_PCT + TOTAL_VALUE +
	// intellect bonus) * TOTAL_PCT, the intellect bonus gated on a nonzero
	// create mana. The stored slots carry the aura-free composition
	// (effectiveMaxPower folds the 35/132 legs live); create values are
	// Unit::GetCreatePowerValue (Unit.cpp:9679-9701) — rage 1000, energy
	// 100, runic 1000, focus/happiness/rune 0 for players. Every slot
	// rewrites so a stale loaded value never survives the rebuild.
	intBonus := uint32(0)
	if baseMana > 0 {
		intBonus = manaBonusFromIntellect(totalInte)
	}
	totalMana := uint32(baseMana) + intBonus + state.ItemManaBonus
	state.MaxPowers = [7]uint32{totalMana, 1000, 0, 100, 0, 0, 1000}
	// SetMaxPower clamps current down on every slot
	// (Unit.cpp:9675-9676); the mana refill leg below may still
	// top mana back up.
	for p := 1; p < 7; p++ {
		if state.Powers[p] > state.MaxPowers[p] {
			state.Powers[p] = state.MaxPowers[p]
		}
	}
	if state.Class != 1 && state.Class != 4 && state.Class != 6 {
		if state.Powers[0] > totalMana || (state.XP == 0 && state.Level == 1) || state.Powers[0] == 0 {
			state.Powers[0] = totalMana
		}
	}
	state.Health = restorePlayerHealth(state.Health, state.MaxHealth, state.HealthLoaded, state.XP, state.Level)

	// Player::UpdateArmor (StatSystem.cpp:260-284): UNIT_MOD_ARMOR is
	// UNIT_MOD_RESISTANCE_START+0 (Unit.h:178), so the school-NORMAL
	// resistance buckets fold here — BASE_VALUE (item armor + 143
	// exclusive winner) * BASE_PCT (142) + agility*2 + TOTAL_VALUE
	// (22/83 flat) + aura-182 stat percent, all * TOTAL_PCT (101).
	armorFold := s.auraResistanceMods(0)
	armorValue := (float64(state.Armor)+float64(armorFold.exclusive[0]))*float64(armorFold.basePct[0]) +
		float64(totalAgi)*2 + float64(armorFold.flat[0]) +
		float64(state.TotalArmorBonus) + float64(state.EnchantResistBonus[0]) +
		float64(s.auraArmorOfStatPercentFold(state.Stats))
	armorValue *= float64(armorFold.totalPct[0])
	if armorValue < 0 {
		armorValue = 0
	}
	state.Armor = uint32(armorValue)

	s.setAchievementCriteria(criteriaTypeHighestHealth, 0, state.MaxHealth)
	s.setAchievementCriteria(criteriaTypeHighestArmor, 0, state.Armor)
	for ratingID, ratingVal := range state.CombatRatings {
		if ratingVal > 0 {
			s.setAchievementCriteria(criteriaTypeHighestRating, uint32(ratingID), ratingVal)
		}
	}
	s.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, state.Money)

	// Base Attack Power (TC StatSystem.cpp:1034-1065)
	var baseAP int32
	switch state.Class {
	case 1, 2, 6: // Warrior, Paladin, Death Knight
		baseAP = int32(totalStr*2+uint32(lvl)*3) - 20
	case 3, 4: // Hunter, Rogue
		baseAP = int32(totalStr+totalAgi+uint32(lvl)*2) - 20
	case 7: // Shaman
		baseAP = int32(totalStr+totalAgi+uint32(lvl)*2) - 20
	case 11: // Druid: Player::UpdateAttackPowerAndDamage melee arm (StatSystem.cpp:396-435)
		baseAP = int32(totalStr*2) - 20
		moonkin := state.ShapeshiftForm == 31 // FORM_MOONKIN
		if feralForm || moonkin {
			baseAP += int32(state.BaseFeralAP)
		}
		if feralForm {
			if state.ShapeshiftForm == 1 { // FORM_CAT
				baseAP += int32(totalAgi)
			}
			// Predatory Strikes dummy aura (SpellIconID 1563):
			// EFFECT_0 scales with level, EFFECT_1 with the mainhand
			// weapon's total AP bonus plus the feral bonus
			// (StatSystem.cpp:404-427).
			if levelPct, weaponPct, ok := s.predatoryStrikesPct(); ok {
				baseAP += int32(float64(lvl) * levelPct / 100.0)
				if weaponPct != 0 && state.BaseFeralAP != 0 {
					for _, item := range equippedItems {
						if item.Slot != 15 {
							continue
						}
						// ItemTemplate::_LoadTotalAP
						// (ItemTemplate.cpp:141-156): ITEM_MOD_ATTACK_POWER
						// stat values over StatsCount rows, plus every
						// on-equip spell's SPELL_AURA_MOD_ATTACK_POWER
						// effect CalcValue (IsAura gate, SpellInfo.cpp:375-378).
						weaponAP := int64(state.BaseFeralAP)
						for k := int64(0); k < item.StatsCount && k < 10; k++ {
							if item.StatTypes[k] == 38 {
								weaponAP += item.StatValues[k]
							}
						}
						if s.server.Data != nil {
							for i, spellID := range item.SpellIDs {
								if spellID <= 0 || item.SpellTriggers[i] != 1 {
									continue
								}
								spell, found, err := s.server.Data.Spell(uint32(spellID))
								if err != nil || !found {
									continue
								}
								for _, eff := range spell.Effects {
									if eff.Aura == spellAuraModAttackPower &&
										(spellEffectIsUnitOwnedAuraEffect(eff) || eff.Effect == 27) {
										weaponAP += int64(eff.CalcValue())
									}
								}
							}
						}
						baseAP += int32(float64(weaponAP) * weaponPct / 100.0)
						break
					}
				}
			}
		}
	default:
		baseAP = int32(totalStr) - 10
	}
	// Player::UpdateAttackPowerAndDamage (StatSystem.cpp:458-487): the
	// stat-derived val2 lands in UNIT_MOD_ATTACK_POWER BASE_VALUE signed
	// (SetInt32Value, no clamp — only GetTotalAttackPowerValue floors the
	// base+mods sum at 0, Unit.cpp:9507-9521). At this point AttackPower
	// holds only the item+enchant TOTAL_VALUE leg; snapshot it for the
	// UNIT_FIELD_ATTACK_POWER_MODS broadcast split.
	state.ItemAttackPower = int32(state.AttackPower)
	state.AttackPower = uint32(int32(state.AttackPower) + baseAP)

	var baseRAP int32
	if state.Class == 3 { // Hunter
		baseRAP = int32(uint32(lvl)*2+totalAgi) - 10
	} else if state.Class == 4 || state.Class == 1 { // Rogue, Warrior
		baseRAP = int32(uint32(lvl)+totalAgi) - 10
	} else if state.Class == 11 { // Druid (StatSystem.cpp:368-376): feral forms 0, else AGI-10
		if !feralForm {
			baseRAP = int32(totalAgi) - 10
		}
	} else { // Default ranged arm (StatSystem.cpp:376): AGI-10 for all other classes
		baseRAP = int32(totalAgi) - 10
	}
	state.ItemRangedAttackPower = int32(state.RangedAttackPower)
	state.RangedAttackPower = uint32(int32(state.RangedAttackPower) + baseRAP)

	// StatSystem.cpp:479 — the live SPELL_AURA_MOD_ATTACK_POWER_OF_ARMOR
	// total (recomputed every 30s by the periodic tick,
	// SpellAuraEffects.cpp:5635-5641) feeds both melee and ranged flat
	// attack power. The tracked field keeps the tick's delta fold in sync.
	apOfArmor := int32(s.playerAuraModifier(spellAuraModAttackPowerOfArmor))
	state.AttackPower = uint32(int32(state.AttackPower) + apOfArmor)
	state.RangedAttackPower = uint32(int32(state.RangedAttackPower) + apOfArmor)
	s.attackPowerOfArmorApplied = apOfArmor

	// Unit::GetWeaponDamageRange (Unit.cpp:9525-9531): OFF_ATTACK
	// without a usable off-hand weapon reads 0 — the 1/2 seed above
	// is the main-hand BASE fallback only, so a shield/frill/broken/
	// empty slot 16 zeroes the off-hand row (feral supersedes below).
	// A broken ranged weapon likewise zeroes its row on unapply
	// (Player.cpp:7808-7812); no ranged weapon at all keeps the
	// ctor 1/2 seed.
	if !feralForm && !state.HasOffhandWeapon {
		state.MinOffhandDamage = 0
		state.MaxOffhandDamage = 0
	}
	if !feralForm && brokenRangedWeapon {
		state.MinRangedDamage = 0
		state.MaxRangedDamage = 0
	}
	// Raw ranged rows (both damage slots summed, before ammo/RAP):
	// GetWeaponDamageRange(RANGED_ATTACK) for the Steady Shot leg
	// (SpellEffects.cpp:693-706).
	state.RawRangedMinDamage = state.MinRangedDamage
	state.RawRangedMaxDamage = state.MaxRangedDamage

	// Apply Ammo DPS to ranged weapon damage (TC StatSystem.cpp:584-588, Player.cpp:8430-8450)
	if state.AmmoID > 0 && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var ammoClass, ammoSubclass uint8
		var ammoDmgMin, ammoDmgMax float64
		err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT class, subclass, dmg_min1, dmg_max1 FROM item_template WHERE entry = ?", state.AmmoID).Scan(&ammoClass, &ammoSubclass, &ammoDmgMin, &ammoDmgMax)
		// Player::_ApplyAmmoBonuses' CheckAmmoCompatibility
		// (Player.cpp:8451-8481): the ammo DPS applies only when a ranged
		// weapon is equipped (equippedWeaponInstance folds the broken-weapon
		// gate, Player.cpp:8459) and its subclass matches the ammo —
		// bow/crossbow take arrows, guns take bullets.
		ammoCompatible := false
		if err == nil && ammoClass == 6 { // ITEM_CLASS_PROJECTILE
			if weaponGUID, weaponEntry := s.equippedWeaponInstance(ctx, equipSlotRanged, false); weaponEntry != 0 {
				if weapon, ok := s.server.getItemStoreTemplateInfo(ctx, weaponEntry); ok {
					// CheckAmmoCompatibility (Player.cpp:8456-8459) takes
					// the plain GetWeaponForAttack leg and rejects a broken
					// weapon itself, so the broken gate lives here.
					var durability int64
					broken := false
					if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(durability, 0) FROM item_instance WHERE guid = ? LIMIT 1`, weaponGUID).Scan(&durability); err == nil && weapon.MaxDurability > 0 && durability == 0 {
						broken = true
					}
					if !broken {
						switch weapon.SubClass {
						case itemSubclassWeaponBow, itemSubclassWeaponCrossbow:
							ammoCompatible = uint32(ammoSubclass) == itemSubclassArrow
						case itemSubclassWeaponGun:
							ammoCompatible = uint32(ammoSubclass) == itemSubclassBullet
						}
					}
				}
			}
		}
		if ammoCompatible {
			ammoDPS := float32(ammoDmgMin+ammoDmgMax) / 2.0
			state.AmmoDPS = ammoDPS
			speedMod := float32(state.RangedAttackTime) / 1000.0
			if speedMod <= 0 {
				speedMod = 2.0
			}
			// The disarm arm (StatSystem.cpp:571-580) returns 0/0 before
			// the ammo arm, so a disarmed ranged row takes no ammo DPS.
			if !disarmedRanged {
				state.MinRangedDamage += ammoDPS * speedMod
				state.MaxRangedDamage += ammoDPS * speedMod
			}
		} else {
			// Player.cpp:8442-8445: no compatible ammo -> zero DPS.
			state.AmmoDPS = 0
		}
	}

	// Apply Ranged Attack Power bonus to ranged weapon damage (TC StatSystem.cpp:552, 590-591).
	// The disarm arm (StatSystem.cpp:571-580) returns 0/0 before the ammo/RAP
	// arms, so a disarmed ranged row stays 0.
	// The stored total is signed (base + mods, strip 231): a negative
	// RAP floors at zero in GetTotalAttackPowerValue (Unit.cpp:9512),
	// so compare as int32 — the uint32 read wrapped to ~4.29e9.
	if int32(state.RangedAttackPower) > 0 && state.RangedAttackTime > 0 && !disarmedRanged {
		speedMod := float32(state.RangedAttackTime) / 1000.0
		rapBonus := (float32(int32(state.RangedAttackPower)) / 14.0) * speedMod
		state.MinRangedDamage += rapBonus
		state.MaxRangedDamage += rapBonus
	}
	// Player::CalculateMinMaxDamage feral arm (StatSystem.cpp:586-595):
	// weapon damage is calculated from stats only — the level-capped
	// (60) formula supersedes the weapon rows above (the extra damage
	// rows, the ammo-DPS leg and the RAP leg are all skipped for ferals
	// in C++, so they are overridden here, after those legs).
	if feralForm {
		capped := lvl
		if capped > 60 {
			capped = 60
		}
		feralRange := func(attackTime uint32) (float32, float32) {
			apMod := float64(attackTime) / 1000.0
			if apMod < 0.25 {
				apMod = 0.25
			}
			return float32(float64(capped) * 0.85 * apMod), float32(float64(capped) * 1.25 * apMod)
		}
		state.MinDamage, state.MaxDamage = feralRange(state.AttackTime)
		state.MinOffhandDamage, state.MaxOffhandDamage = feralRange(state.OffhandAttackTime)
		state.MinRangedDamage, state.MaxRangedDamage = feralRange(state.RangedAttackTime)
	}
	s.calculatePlayerCritFields(ctx, state, lvl)
	for school := 1; school < 7; school++ {
		state.SpellDamagePositive[school] = int32(state.SpellPower)
	}
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.AuraType != 13 || aura.MiscValue <= 0 {
			continue
		}
		amount := int32(aura.Amount)
		for _, value := range aura.Amounts {
			if value < 0 {
				amount = value
				break
			}
		}
		for school := 1; school < 7; school++ {
			if uint32(aura.MiscValue)&(1<<uint(school)) == 0 {
				continue
			}
			if amount < 0 {
				state.SpellDamageNegative[school] += amount
			} else {
				state.SpellDamagePositive[school] += amount
			}
		}
	}

	// The pet arm of Player::UpdateStats (StatSystem.cpp:108-114): when the
	// rebuilt stamina or intellect differs from the pre-rebuild value, the
	// pet's stats recompute from the owner's final stats. The strength arm
	// feeds UpdateAttackPowerAndDamage, which has no Go consumer, so it is
	// not a trigger.
	if len(state.Stats) > 3 && (state.Stats[2] != oldSta || state.Stats[3] != oldInt) {
		s.refreshPetStatsOnOwnerStatChange(ctx)
	}

	// Player::UpdateArmor calls pet->UpdateArmor() (StatSystem.cpp:281-283):
	// the 35% owner-armor leg of Guardian::UpdateArmor (:1323-1324) tracks
	// the owner's live armor, so any owner armor change must rebroadcast the
	// pet's UNIT_FIELD_RESISTANCES (armor). The stamina/intellect path above
	// already rebroadcasts it via the full refresh; this covers the
	// agility-only and gear/aura-armor changes (STAT_AGILITY -> UpdateArmor,
	// :117-122, 127; intellect -> UpdateArmor, :132).
	armorMoved := state.Armor != oldArmor
	fullRefresh := len(state.Stats) > 3 && (state.Stats[2] != oldSta || state.Stats[3] != oldInt)
	if armorMoved && !fullRefresh {
		s.rebroadcastPetArmorForOwner(ctx)
	}

	// Player::LoadFromDB (Player.cpp:18046-18057) restores health/power after
	// UpdateAllStats via SetHealth/SetPower, which clamp to the computed max.
	for i := range state.Powers {
		if state.Powers[i] > state.MaxPowers[i] {
			state.Powers[i] = state.MaxPowers[i]
		}
	}

	return nil
}

func (s *session) calculatePlayerCritFields(ctx context.Context, state *playerState, level uint8) {
	if state == nil {
		return
	}
	state.ParryPercentage = 0
	if s == nil || s.server == nil || s.server.Data == nil || state.Class == 0 {
		return
	}
	if level > 100 {
		level = 100
	}
	classIndex := int(state.Class) - 1
	if classIndex < 0 || classIndex >= 12 || level == 0 {
		return
	}
	gt := func(name string, index int) (float32, bool) {
		value, found, err := s.server.Data.GTFloat(name, index)
		return value, err == nil && found
	}
	ratingBonus := func(rating int) float32 {
		return s.playerCombatRatingBonus(state, level, rating)
	}
	meleeBase, meleeBaseOK := gt("gtChanceToMeleeCritBase", classIndex)
	meleeRatio, meleeRatioOK := gt("gtChanceToMeleeCrit", classIndex*100+int(level)-1)
	if meleeBaseOK && meleeRatioOK {
		base := (meleeBase + float32(state.Stats[1])*meleeRatio) * 100
		// Player::UpdateWeaponDependentCritAuras (Player.cpp:7901-7905):
		// the SPELL_AURA_MOD_WEAPON_CRIT_PERCENT (52) flat arm, gated
		// per attack type by CheckAttackFitToAuraRequirement
		// (playerAuraModifierWeaponFit — the aura's spell must fit the
		// weapon for that attack), plus the non-item
		// SPELL_AURA_MOD_CRIT_PCT (290) arm, feed every weapon crit
		// chance. The 290 fold already feeds spell crit above.
		critPctAura := s.playerAuraModifier(spellAuraModCritPct)
		state.MeleeCrit = base + ratingBonus(8) + s.playerAuraModifierWeaponFit(ctx, spellAuraModWeaponCritPercent, protocol.BaseAttack) + critPctAura
		state.RangedCrit = base + ratingBonus(9) + s.playerAuraModifierWeaponFit(ctx, spellAuraModWeaponCritPercent, protocol.RangedAttack) + critPctAura
		state.OffhandCrit = base + ratingBonus(8) + s.playerAuraModifierWeaponFit(ctx, spellAuraModWeaponCritPercent, protocol.OffAttack) + critPctAura
		// Player::UpdateCritPercentage (StatSystem.cpp:654): the crit
		// chance moves with the weapon skill for the attack type,
		// (weaponSkill - maxSkill) * 0.04, against a null target so the
		// current skill reads (not the PvP max). The field clamps at
		// zero (StatSystem.cpp:659) — an off-hand with no weapon reads
		// skill 0, so OffhandCrit zeroes there, like C++.
		maxSkill := float32(level) * 5
		state.MeleeCrit += (float32(s.weaponSkillValue(ctx, protocol.BaseAttack, false)) - maxSkill) * 0.04
		state.RangedCrit += (float32(s.weaponSkillValue(ctx, protocol.RangedAttack, false)) - maxSkill) * 0.04
		state.OffhandCrit += (float32(s.weaponSkillValue(ctx, protocol.OffAttack, false)) - maxSkill) * 0.04
		critLimit := s.server.Config.StatsLimitCrit
		state.MeleeCrit, state.RangedCrit, state.OffhandCrit = s.server.limitStat(state.MeleeCrit, critLimit), s.server.limitStat(state.RangedCrit, critLimit), s.server.limitStat(state.OffhandCrit, critLimit)
	}
	// Mirrors TrinityCore Player::UpdateSpellCritChance (StatSystem.cpp:819):
	// school 0 (SPELL_SCHOOL_NORMAL) is zeroed; other schools sum the
	// intellect contribution, the CR_CRIT_SPELL rating bonus, the flat
	// SPELL_AURA_MOD_SPELL_CRIT_CHANCE (57) / SPELL_AURA_MOD_CRIT_PCT (290)
	// terms, and the school-masked SPELL_AURA_MOD_SPELL_CRIT_CHANCE_SCHOOL
	// (71) term (Unit.cpp:4937).
	intellectCrit := float32(s.getSpellCritFromIntellect(state))
	flatAuraCrit := s.playerAuraModifier(spellAuraModSpellCritChance) +
		s.playerAuraModifier(spellAuraModCritPct)
	for school := 0; school < len(state.SpellCrit); school++ {
		if school == 0 {
			state.SpellCrit[school] = 0
			continue
		}
		state.SpellCrit[school] = intellectCrit + flatAuraCrit +
			s.playerAuraModifierByMiscMask(spellAuraModSpellCritChanceSchool, int32(1<<uint(school))) +
			ratingBonus(10) // CR_CRIT_SPELL
	}
	defenseSkill := uint32(0)
	for _, skill := range state.Skills {
		if skill.Skill == 95 {
			defenseSkill = uint32(skill.Value)
			break
		}
	}
	maxSkill := uint32(level) * 5
	dodgeCap := [...]float32{88.129021, 88.129021, 145.560408, 145.560408, 150.375940, 88.129021, 145.560408, 150.375940, 150.375940, 0, 116.890707}

	if meleeRatioOK && classIndex >= 0 && classIndex < len(dodgeCap) && dodgeCap[classIndex] > 0 {
		diminishing, nondiminishing := s.getDodgeFromAgility(state)
		diminishing += float64(ratingBonus(int(CombatRatingDefenseSkill)))*0.04 + float64(ratingBonus(int(CombatRatingDodge)))
		// Player::UpdateDodgePercentage (StatSystem.cpp:805):
		// SPELL_AURA_MOD_DODGE_PERCENT (49) feeds the nondiminishing leg.
		nondiminishing += float64(s.playerAuraModifier(spellAuraModDodgePercent))
		if defenseSkill > maxSkill {
			nondiminishing += float64(defenseSkill-maxSkill) * 0.04
		} else {
			nondiminishing -= float64(maxSkill-defenseSkill) * 0.04
		}
		k := float64([...]float32{0.956, 0.956, 0.988, 0.988, 0.983, 0.956, 0.988, 0.983, 0.983, 0, 0.972}[classIndex])
		state.DodgePercentage = float32(float64(dodgeCap[classIndex])*diminishing/(diminishing+float64(dodgeCap[classIndex])*k) + nondiminishing)
		state.DodgePercentage = s.server.limitStat(state.DodgePercentage, s.server.Config.StatsLimitDodge)
	}
	state.BlockPercentage = s.server.limitStat(ResolvePlayerBlockPercentage(state.CanBlock, defenseSkill, maxSkill, ratingBonus(int(CombatRatingBlock)), s.playerAuraModifier(spellAuraModBlockPercent)), s.server.Config.StatsLimitBlock)
	expertise := ratingBonus(23)
	// Player::UpdateExpertise (StatSystem.cpp:872-897): the
	// SPELL_AURA_MOD_EXPERTISE (120) fold is in raw expertise skill points
	// (not rating), added after the rating conversion, per attack type with
	// the SpellInfo::IsItemFitToSpellRequirements weapon-fit gate on the
	// weapon for that attack (playerAuraModifierWeaponFit).
	expertise += s.playerAuraModifierWeaponFit(ctx, spellAuraModExpertise, protocol.BaseAttack)
	if expertise > 0 {
		state.Expertise = uint32(expertise)
	}
	offExpertise := ratingBonus(23) + s.playerAuraModifierWeaponFit(ctx, spellAuraModExpertise, protocol.OffAttack)
	if offExpertise > 0 {
		state.OffhandExpertise = uint32(offExpertise)
	}
	s.updatePlayerParryPercentage(state, level)
}

var playerParryCaps = [...]float32{47.003525, 47.003525, 145.560408, 145.560408, 0, 47.003525, 145.560408, 0, 0, 0, 0}
var playerParryDiminishingK = [...]float32{0.9560, 0.9560, 0.9880, 0.9880, 0.9830, 0.9560, 0.9880, 0.9830, 0.9830, 0, 0.9720}

func ResolvePlayerBlockPercentage(canBlock bool, defenseSkill, maxSkill uint32, blockRatingBonus, auraModifier float32) float32 {
	if !canBlock {
		return 0
	}
	value := 5 + float32(int32(defenseSkill)-int32(maxSkill))*0.04 + auraModifier + blockRatingBonus
	if value < 0 {
		return 0
	}
	return value
}

func ResolvePlayerParryPercentage(class uint8, canParry bool, defenseSkill, maxSkill uint32, parryRatingBonus, defenseRatingBonus, auraModifier float32) float32 {
	classIndex := int(class) - 1
	if !canParry || classIndex < 0 || classIndex >= len(playerParryCaps) || playerParryCaps[classIndex] <= 0 {
		return 0
	}
	cap := playerParryCaps[classIndex]
	diminishing := parryRatingBonus + defenseRatingBonus*0.04
	nonDiminishing := 5 + float32(int32(defenseSkill)-int32(maxSkill))*0.04 + auraModifier
	value := cap*diminishing/(diminishing+cap*playerParryDiminishingK[classIndex]) + nonDiminishing
	if value < 0 {
		return 0
	}
	return value
}

func (s *session) playerCombatRatingBonus(state *playerState, level uint8, rating int) float32 {
	if s == nil || s.server == nil || s.server.Data == nil || state == nil || rating < 0 || rating >= len(state.CombatRatings) || level == 0 {
		return 0
	}
	if level > 100 {
		level = 100
	}
	classIndex := int(state.Class) - 1
	if classIndex < 0 || classIndex >= 12 {
		return 0
	}
	ratingValue, found, err := s.server.Data.GTFloat("gtCombatRatings", rating*100+int(level)-1)
	if err != nil || !found || ratingValue == 0 {
		return 0
	}
	scalarValue, found, err := s.server.Data.GTFloat("gtOCTClassCombatRatingScalar", classIndex*32+rating+1)
	if err != nil || !found {
		return 0
	}
	return float32(state.CombatRatings[rating]) * scalarValue / ratingValue
}

func (s *session) playerAuraModifier(auraType uint32) float32 {
	// StatSystem.cpp:479 (AP of armor), Player.cpp:7905 (crit), and the
	// other plain-total callers all read the gated
	// Unit::GetTotalAuraModifier (Unit.cpp:4831-4855); the raw sum read
	// the grouped effects in full. totalAuraModifier is that gated fold.
	if s == nil {
		return 0
	}
	return float32(s.totalAuraModifier(auraType))
}

// playerAuraModifierWeaponFit mirrors the CheckAttackFitToAuraRequirement
// filter (Player.cpp:7946-7956) bound into GetTotalAuraModifier by
// Player::UpdateWeaponDependentCritAuras (Player.cpp:7882-7905): an aura of
// the given type counts toward an attack type's crit only when its spell
// passes attackFitsAuraRequirement for that attack type. The sum runs
// through the Same Effect Stack Rule like the predicate form it twins
// (Unit.cpp:4831-4855); the raw sum read the grouped effects in full.
func (s *session) playerAuraModifierWeaponFit(ctx context.Context, auraType uint32, attackType protocol.WeaponAttackType) float32 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	var cands []auraModifierCandidate
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask == 0 {
			continue
		}
		spell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		if !s.attackFitsAuraRequirement(ctx, spell, attackType) {
			continue
		}
		for index, effect := range spell.Effects {
			if index < len(aura.Amounts) && aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == auraType {
				cands = append(cands, auraModifierCandidate{spellID: aura.SpellID, amount: aura.Amounts[index]})
			}
		}
	}
	var total float32
	for _, amount := range s.gatedAuraModifierAmounts(auraType, cands) {
		total += float32(amount)
	}
	return total
}

// refreshAttackPowerOfArmor mirrors the UpdateAttackPowerAndDamage(false/true)
// pair at the end of AuraEffect::HandleModAttackPowerOfArmorAuraTick
// (SpellAuraEffects.cpp:5640-5641): the recomputed aura-285 amount feeds the
// flat attack-power modifier on both melee and ranged (StatSystem.cpp:479),
// and the ranged weapon-damage AP bonus is rebuilt the way
// UpdateDamagePhysical(RANGED_ATTACK) does. Deltas fold against the last
// applied total so the 30s tick and aura removal never need a full recalc.
func (s *session) refreshAttackPowerOfArmor() {
	if s == nil || s.player == nil {
		return
	}
	total := int32(s.playerAuraModifier(spellAuraModAttackPowerOfArmor))
	delta := total - s.attackPowerOfArmorApplied
	if delta == 0 {
		return
	}
	s.attackPowerOfArmorApplied = total
	s.player.AttackPower = uint32(int32(s.player.AttackPower) + delta)
	s.player.RangedAttackPower = uint32(int32(s.player.RangedAttackPower) + delta)
	// StatSystem.cpp:590-591 — the ranged weapon-damage bonus rides ranged
	// attack power; rebuild the delta the way calculatePlayerStats bakes it.
	speedMod := float32(s.player.RangedAttackTime) / 1000.0
	if speedMod <= 0 {
		speedMod = 2.0
	}
	bonus := (float32(delta) / 14.0) * speedMod
	s.player.MinRangedDamage += bonus
	s.player.MaxRangedDamage += bonus
	s.sendPlayerUpdate()
}

// attackPowerFieldSplit splits the stored attack-power total into the
// UNIT_FIELD_(RANGED_)ATTACK_POWER base field and the _MODS field the way
// Player::UpdateAttackPowerAndDamage writes them (StatSystem.cpp:458-487):
// base is the stat-derived val2 (BASE_VALUE * BASE_PCT, no BASE_PCT feeder
// exists), mods is the TOTAL_VALUE sum — item+enchant AP, the flat 99/124
// aura leg, the 268/212 of-stat-percent leg and the 285 of-armor leg. The
// wand-user carve-out gates the ranged aura legs like totalAttackPowerValue.
func (s *session) attackPowerFieldSplit(ranged bool) (base, mods int32) {
	if s == nil || s.player == nil {
		return 0, 0
	}
	// C++ truncates the mods float once (StatSystem.cpp:485:
	// SetInt32Value(index_mod, (uint32)attPowerMod) over item + flat
	// aura + of-stat-percent + of-armor), so the integer legs ride
	// inside the float before the single truncation — truncating the
	// negative-fractional of-stat leg alone read 1 AP high.
	if ranged {
		modsFloat := float32(s.player.ItemRangedAttackPower + s.attackPowerOfArmorApplied)
		if class := s.player.Class; class != 5 && class != 8 && class != 9 {
			modsFloat += s.rawAuraModifierSum(spellAuraModRangedAttackPower)
			modsFloat += s.attackPowerOfStatFold(spellAuraModRangedAttackPowerOfStatPercent)
		}
		return int32(s.player.RangedAttackPower) - s.player.ItemRangedAttackPower - s.attackPowerOfArmorApplied, int32(modsFloat)
	}
	modsFloat := float32(s.player.ItemAttackPower+s.attackPowerOfArmorApplied) +
		s.rawAuraModifierSum(spellAuraModAttackPower) +
		s.attackPowerOfStatFold(spellAuraModAttackPowerOfStatPercent)
	return int32(s.player.AttackPower) - s.player.ItemAttackPower - s.attackPowerOfArmorApplied, int32(modsFloat)
}

// totalAttackPowerValue mirrors Unit::GetTotalAttackPowerValue
// (Unit.cpp:9507-9521): (UNIT_FIELD_(RANGED_)ATTACK_POWER +
// UNIT_FIELD_(RANGED_)ATTACK_POWER_MODS, floored at zero) *
// (1 + UNIT_FIELD_(RANGED_)ATTACK_POWER_MULTIPLIER). The Go player state's
// AttackPower/RangedAttackPower fields carry the C++ base field plus the
// SPELL_AURA_MOD_ATTACK_POWER_OF_ARMOR (285) leg of the mods field
// (StatSystem.cpp:479); the flat aura-99/124 legs
// (AuraEffect::HandleAuraModAttackPower/HandleAuraModRangedAttackPower,
// SpellAuraEffects.cpp:4065-4087), the 166/167 percent legs, and the
// 268/212 of-stat-percent legs (Player::UpdateAttackPowerAndDamage,
// StatSystem.cpp:466-477: CalculatePct(GetStat(misc), amount) summed into
// the flat mods bucket via attackPowerOfStatFold) ride the live aura folds.
// The wand-user carve-out on the ranged 124/167/212 handlers
// (SpellAuraEffects.cpp:4075-4087, 4105-4119, StatSystem.cpp:464-468 —
// priests, mages, warlocks never gain ranged AP from auras) is mirrored.
// Remaining gap: creature targets (no creature AP model).
func (s *session) totalAttackPowerValue(ranged bool) float32 {
	if s == nil || s.player == nil {
		return 0
	}
	var base uint32
	var itemAP int32
	var flat, mult float32 = 0, 1
	if ranged {
		base = s.player.RangedAttackPower
		itemAP = s.player.ItemRangedAttackPower
		// CLASSMASK_WAND_USERS (priest/mage/warlock): the ranged-AP aura
		// handlers return early, so no 124/167 fold applies.
		if class := s.player.Class; class != 5 && class != 8 && class != 9 {
			flat = s.rawAuraModifierSum(spellAuraModRangedAttackPower)
			flat += s.attackPowerOfStatFold(spellAuraModRangedAttackPowerOfStatPercent)
			mult = s.rangedAttackPowerAuraMultiplier()
		}
	} else {
		base = s.player.AttackPower
		itemAP = s.player.ItemAttackPower
		flat = s.rawAuraModifierSum(spellAuraModAttackPower)
		flat += s.attackPowerOfStatFold(spellAuraModAttackPowerOfStatPercent)
		mult = s.attackPowerAuraMultiplier()
	}
	// Field sum with the C++ single mods truncation (StatSystem.cpp:485):
	// base field + trunc(item + of-armor + flat aura + of-stat-percent).
	// The stored total already carries item + of-armor, so peel them
	// out of the base before re-adding inside the float.
	ap := int32(base) - itemAP - s.attackPowerOfArmorApplied +
		int32(float32(itemAP+s.attackPowerOfArmorApplied)+flat)
	if ap < 0 {
		return 0
	}
	return float32(ap) * mult
}

func (s *session) updatePlayerParryPercentage(state *playerState, level uint8) {
	if state == nil {
		return
	}
	defenseSkill := uint32(0)
	for _, skill := range state.Skills {
		if skill.Skill == 95 {
			defenseSkill = uint32(skill.Value)
			break
		}
	}
	state.ParryPercentage = s.server.limitStat(ResolvePlayerParryPercentage(state.Class, state.CanParry, defenseSkill, uint32(level)*5, s.playerCombatRatingBonus(state, level, int(CombatRatingParry)), s.playerCombatRatingBonus(state, level, int(CombatRatingDefenseSkill)), s.playerAuraModifier(spellAuraModParryPercent)), s.server.Config.StatsLimitParry)
}

// limitStat applies the Stats.Limits cap and the zero floor of the Player::Update*Percentage family (StatSystem.cpp:616-812).
func (s *Server) limitStat(value float32, limit float64) float32 {
	if s.Config.StatsLimits {
		value = min(value, float32(limit))
	}
	return max(value, 0)
}

func restorePlayerHealth(savedHealth, maxHealth uint32, loaded bool, xp uint32, level uint8) uint32 {
	if loaded {
		if savedHealth > maxHealth {
			return maxHealth
		}
		return savedHealth
	}
	if savedHealth > maxHealth || savedHealth <= 1 || (xp == 0 && level == 1) {
		return maxHealth
	}
	return savedHealth
}

func restoreLoadedDeathState(state *playerState) {
	if state == nil || !state.HealthLoaded || state.Health != 0 || state.AtLogin&uint32(atLoginResurrect) != 0 {
		return
	}
	state.repopOnLogin = true
	state.PlayerFlags |= playerFlagGhost
}

func (s *session) restoreLoadedCorpseState(ctx context.Context, state *playerState) {
	if s == nil || state == nil || state.AtLogin&uint32(atLoginResurrect) != 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	// Player::LoadCorpse (Player.cpp:18303): bones conversion on login is
	// gated on IsAlive(), and Go ghosts carry Health=1 (death.go:1127), so
	// the health check must also exclude the ghost flag — otherwise a ghost
	// logging in on its corpse's map deletes the reclaimable corpse row.
	if state.Health != 0 && state.PlayerFlags&playerFlagGhost == 0 {
		var corpseMap int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT mapId FROM corpse WHERE guid = ? AND corpseType <> ? LIMIT 1", state.GUID, corpseTypeBones).Scan(&corpseMap); err == nil && ShouldConvertLoadedCorpseToBones(state.Map, uint32(corpseMap), true) {
			s.loadedCorpseBones = true
		}
		return
	}
	var corpseMap, corpseType int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT mapId, corpseType FROM corpse WHERE guid = ? AND corpseType <> ? LIMIT 1", state.GUID, corpseTypeBones).Scan(&corpseMap, &corpseType); err != nil {
		return
	}
	// The row survives login untouched (Player::LoadCorpse,
	// Player.cpp:18301-18313); mark it so buildPlayerRepop skips the
	// convert+rewrite that a fresh death performs. CharacterHandler.cpp:1011-1015
	// repops on login only for CORPSE (Health 0): a released ghost logs in
	// where it stood, keeping the row for sendLoadedCorpse — so repopOnLogin
	// is gated on Health == 0, never set for a ghost.
	state.loadedCorpseRow = true
	state.PlayerFlags |= playerFlagGhost
	if state.Health == 0 {
		state.repopOnLogin = true
	}
	state.PlayerFieldBytes &^= playerFieldByteReleaseTimer
	if s.server.Data == nil {
		state.PlayerFieldBytes |= playerFieldByteReleaseTimer
		return
	}
	if mapInfo, found, err := s.server.Data.Map(uint32(corpseMap)); err == nil && found && CorpseReleaseTimerRequired(mapInfo.InstanceType) {
		state.PlayerFieldBytes |= playerFieldByteReleaseTimer
	}
}

func (s *session) loadPlayerReputations(ctx context.Context, state *playerState) error {
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	var defaults []wotlk.Reputation
	if s.server.Data != nil {
		defaults, _ = s.server.Data.Reputations(state.Race, state.Class)
	}
	state.Reputations = make([]playerReputation, 0, len(defaults))
	byFaction := make(map[uint32]int, len(defaults))
	for _, reputation := range defaults {
		byFaction[reputation.ID] = len(state.Reputations)
		state.Reputations = append(state.Reputations, playerReputation{FactionID: reputation.ID, ListID: uint32(reputation.ReputationList), Base: reputation.BaseStanding, Flags: reputation.DefaultFlags})
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT faction, standing, flags FROM character_reputation WHERE guid = ? ORDER BY faction", state.GUID)
	if err != nil {
		if isMissingColumn(err) || strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return nil
		}
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var faction, standing, flags int64
		if err := rows.Scan(&faction, &standing, &flags); err != nil {
			continue
		}
		factionID := uint32(faction)
		listID := factionID
		base := int32(0)
		defaultFlags := uint8(0)
		if s.server.Data != nil {
			reputation, found, repErr := s.server.Data.Reputation(factionID, state.Race, state.Class)
			if repErr != nil || !found || reputation.ReputationList < 0 || reputation.ReputationList >= 128 {
				continue
			}
			listID = uint32(reputation.ReputationList)
			base = reputation.BaseStanding
			defaultFlags = reputation.DefaultFlags
		}
		index, found := byFaction[factionID]
		if !found {
			index = len(state.Reputations)
			byFaction[factionID] = index
			state.Reputations = append(state.Reputations, playerReputation{FactionID: factionID, ListID: listID, Base: base, Flags: defaultFlags})
		}
		state.Reputations[index].ListID = listID
		state.Reputations[index].Standing = int32(standing)
		// ReputationMgr.cpp:548: faction->Standing holds the raw DB value;
		// the peace-forced gate ranks it raw, the hostile auto-war arm ranks
		// the base+raw total.
		state.Reputations[index].Flags = MergeReputationFlags(state.Reputations[index].Flags, uint8(flags), base+int32(standing), int32(standing))
	}
	return rows.Err()
}

func buildInitialReputations(state playerState) []byte {
	values := make([]playerReputation, 128)
	for _, reputation := range state.Reputations {
		if reputation.ListID < uint32(len(values)) {
			values[reputation.ListID] = reputation
		}
	}
	packet := protocol.NewBuffer(4 + len(values)*5)
	packet.WriteU32(uint32(len(values)))
	for _, reputation := range values {
		packet.WriteU8(reputation.Flags)
		packet.WriteU32(uint32(reputation.Standing))
	}
	return packet.Bytes()
}

// buildForcedReactions is ReputationMgr::SendForceReactions'
// SMSG_SET_FORCED_REACTIONS payload: every live SPELL_AURA_FORCE_REACTION
// (139) effect's faction -> forced rank, on any effect index (the
// primary-effect fields alone miss a 139 on effect 1/2).
func (s *session) buildForcedReactions(auras []*activeAura) []byte {
	forced := make(map[uint32]uint32)
	for _, aura := range auras {
		if aura == nil || aura.Stopped {
			continue
		}
		if s != nil && s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == 139 && effect.MiscValue >= 0 {
						forced[uint32(effect.MiscValue)] = uint32(aura.Amounts[index])
					}
				}
				continue
			}
		}
		if aura.AuraType == 139 && aura.MiscValue >= 0 {
			forced[uint32(aura.MiscValue)] = aura.Amount
		}
	}
	factions := make([]uint32, 0, len(forced))
	for factionID := range forced {
		factions = append(factions, factionID)
	}
	sort.Slice(factions, func(i, j int) bool { return factions[i] < factions[j] })
	packet := protocol.NewBuffer(4 + len(factions)*8)
	packet.WriteU32(uint32(len(factions)))
	for _, factionID := range factions {
		packet.WriteU32(factionID)
		packet.WriteU32(forced[factionID])
	}
	return packet.Bytes()
}

// forcedReactionRank is ReputationMgr::GetForcedRankIfAny
// (ReputationMgr.h:112-116): the live SPELL_AURA_FORCE_REACTION (139)
// rank forced for a faction id, folded from active auras exactly as
// buildForcedReactions folds them for the wire (last aura wins).
// GetReactionTo consults it at Object.cpp:2722-2733, 2766-2767 and
// 2811-2812; the reaction twins call this at those points.
func (s *session) forcedReactionRank(factionID uint32) (uint32, bool) {
	if s == nil {
		return 0, false
	}
	var rank uint32
	found := false
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.server != nil && s.server.Data != nil {
			if spell, spellFound, err := s.server.Data.Spell(aura.SpellID); err == nil && spellFound {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == 139 && effect.MiscValue >= 0 && uint32(effect.MiscValue) == factionID {
						rank, found = uint32(aura.Amounts[index]), true
					}
				}
				continue
			}
		}
		if aura.AuraType == 139 && aura.MiscValue >= 0 && uint32(aura.MiscValue) == factionID {
			rank, found = aura.Amount, true
		}
	}
	return rank, found
}

func (s *session) sendForcedReactions() error {
	if s == nil {
		return nil
	}
	return s.write(uint16(protocol.OpcodeSMSG_SET_FORCED_REACTIONS), s.buildForcedReactions(s.loadedAuras()), true)
}

func (s *session) loadOptionalPlayerState(ctx context.Context, state *playerState) error {
	var xp, money, health, cinematic, knownCurrency, watchedFaction, ammoID, actionBars int64
	var powers [7]int64
	var optionalErr error
	args := []any{&xp, &money, &health}
	for i := range powers {
		args = append(args, &powers[i])
	}
	args = append(args, &cinematic, &knownCurrency, &watchedFaction, &ammoID, &actionBars)
	optionalErr = s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT xp, money, health, power1, power2, power3, power4, power5, power6, power7,
		COALESCE(CAST(cinematic AS INTEGER), 0),
		COALESCE(CAST(knownCurrencies AS INTEGER), 0),
		COALESCE(CAST(watchedFaction AS INTEGER), 0),
		COALESCE(CAST(ammoId AS INTEGER), 0),
		COALESCE(CAST(actionBars AS INTEGER), 0)
		FROM characters WHERE guid = ? AND account = ?`, state.GUID, s.accountID).Scan(args...)
	if optionalErr != nil {
		if isMissingColumn(optionalErr) || errors.Is(optionalErr, sql.ErrNoRows) {
			return nil
		}
		return optionalErr
	}
	state.XP = uint32(xp)
	// Player::LoadFromDB (Player.cpp:17463-17466) reads money as uint32, so a
	// negative DB value wraps huge and is then clamped to MAX_MONEY_AMOUNT.
	if money < 0 {
		money = int64(uint32(money))
	}
	if money > int64(^uint32(0)>>1) {
		money = int64(^uint32(0) >> 1)
	}
	if money >= 0 {
		state.Money = uint32(money)
	}
	if health >= 0 {
		state.Health, state.MaxHealth = uint32(health), uint32(health)
		state.HealthLoaded = true
	}
	for i, power := range powers {
		state.Powers[i] = uint32(power)
		state.MaxPowers[i] = uint32(power)
	}
	state.Cinematic, state.KnownCurrency, state.WatchedFaction, state.AmmoID, state.ActionBars = uint32(cinematic), uint64(knownCurrency), uint32(watchedFaction), uint32(ammoID), uint32(actionBars)
	_ = s.loadInstanceState(ctx, state)
	var grantableLevels int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(CAST(grantableLevels AS INTEGER), 0) FROM characters WHERE guid = ?", state.GUID).Scan(&grantableLevels); err == nil && grantableLevels > 0 {
		if grantableLevels > 255 {
			grantableLevels = 255
		}
		state.GrantableLevels = uint8(grantableLevels)
	}
	var restState, drunk int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(restState, 0) FROM characters WHERE guid = ?", state.GUID).Scan(&restState); err == nil && restState >= 0 {
		state.RestState = uint8(restState)
	}
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(drunk, 0) FROM characters WHERE guid = ?", state.GUID).Scan(&drunk); err == nil && drunk >= 0 {
		// Player::LoadFromDB (Player.cpp:17476) reads drunk as uint8
		// (Field::GetUInt8 truncates mod 256).
		state.DrunkenState = uint16(uint8(drunk))
	}
	var totalPlayed, levelPlayed, logoutTime, logoutResting, stableSlots int64
	var restBonus float64
	var taxiPath sql.NullString
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(totaltime, 0), COALESCE(leveltime, 0), COALESCE(rest_bonus, 0),
		COALESCE(logout_time, 0), COALESCE(is_logout_resting, 0), COALESCE(stable_slots, 0), COALESCE(taxi_path, '')
		FROM characters WHERE guid = ?`, state.GUID).Scan(&totalPlayed, &levelPlayed, &restBonus, &logoutTime, &logoutResting, &stableSlots, &taxiPath); err == nil {
		if totalPlayed >= 0 {
			state.TotalPlayedTime = uint32(totalPlayed)
		}
		if levelPlayed >= 0 {
			state.LevelPlayedTime = uint32(levelPlayed)
		}
		state.RestBonus = float32(restBonus)
		state.LogoutTime = logoutTime
		state.LogoutResting = logoutResting != 0
		if stableSlots >= 0 {
			// Player::LoadFromDB (Player.cpp:17893-17895) clamps
			// MaxStabledPets to MAX_PET_STABLES (PetDefines.h:36).
			if stableSlots > 4 {
				stableSlots = 4
			}
			state.StableSlots = uint8(stableSlots)
		}
		if taxiPath.Valid {
			state.TaxiPath = taxiPath.String
		}
	}
	if state.LogoutTime > 0 {
		elapsed := time.Now().Unix() - state.LogoutTime
		if elapsed > 0 {
			if uint64(elapsed) < uint64(state.DrunkenState)*9 {
				state.DrunkenState -= uint16(elapsed / 9)
			} else {
				state.DrunkenState = 0
			}
		}
	}
	var resetTalentsCost, resetTalentsTime int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(resettalents_cost, 0), COALESCE(resettalents_time, 0) FROM characters WHERE guid = ?", state.GUID).Scan(&resetTalentsCost, &resetTalentsTime); err == nil {
		if resetTalentsCost >= 0 {
			state.ResetTalentsCost = uint32(resetTalentsCost)
		}
		if resetTalentsTime >= 0 {
			state.ResetTalentsTime = uint32(resetTalentsTime)
		}
	}
	var savedTransportGUID int64
	var transportX, transportY, transportZ, transportO float32
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT COALESCE(trans_x, 0), COALESCE(trans_y, 0), COALESCE(trans_z, 0),
		COALESCE(trans_o, 0), COALESCE(transguid, 0) FROM characters WHERE guid = ?`, state.GUID).Scan(&transportX, &transportY, &transportZ, &transportO, &savedTransportGUID); err == nil {
		state.TransportX, state.TransportY, state.TransportZ, state.TransportO = transportX, transportY, transportZ, transportO
		if savedTransportGUID > 0 {
			if spawn, found := s.server.transportSpawnForGUID(uint64(savedTransportGUID)); found && math.Abs(float64(transportX)) <= 250 && math.Abs(float64(transportY)) <= 250 && math.Abs(float64(transportZ)) <= 250 {
				state.TransportGUID = transportGUID(spawn.GUID)
				state.TransportSeat = -1
				state.X, state.Y, state.Z, state.Orientation = CalculatePassengerPosition(spawn.X, spawn.Y, spawn.Z, spawn.Orientation, transportX, transportY, transportZ, transportO)
				state.Map = spawn.Map
				// Player::LoadFromDB (Player.cpp:17638-17687) validates the
				// calculated passenger position, not just the raw offsets;
				// a bad result falls back to the homebind like a missing
				// transport below.
				if !validTrinityMapCoordinates(state.X, state.Y, state.Z, state.Orientation) {
					state.TransportGUID = 0
					state.TransportX, state.TransportY, state.TransportZ, state.TransportO = 0, 0, 0, 0
					state.Map, state.X, state.Y, state.Z = state.HomebindMap, state.HomebindX, state.HomebindY, state.HomebindZ
				}
			} else {
				state.TransportGUID = 0
				state.TransportX, state.TransportY, state.TransportZ, state.TransportO = 0, 0, 0, 0
				state.Map, state.X, state.Y, state.Z = state.HomebindMap, state.HomebindX, state.HomebindY, state.HomebindZ
			}
		}
	}
	var bankSlots int64
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(bankSlots, 0) FROM characters WHERE guid = ?", state.GUID).Scan(&bankSlots)
	state.BankBagSlots = uint8(bankSlots)

	var specsCount, activeSpec int64
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(talentGroupsCount, 1), COALESCE(activeTalentGroup, 0) FROM characters WHERE guid = ?", state.GUID).Scan(&specsCount, &activeSpec)
	if specsCount < 1 {
		specsCount = 1
	} else if specsCount > 2 {
		specsCount = 2
	}
	if activeSpec >= specsCount {
		activeSpec = 0
	}
	// Player::InitTalentForLevel (Player.cpp:2800-2833, called from
	// LoadFromDB :17973-17982): below CONFIG_MIN_DUALSPEC_LEVEL (40) a
	// character has one spec and the active spec is 0.
	if uint32(state.Level) < s.server.Config.MinDualSpecLevel {
		specsCount = 1
		activeSpec = 0
	}
	state.TalentGroupsCount = uint8(specsCount)
	state.ActiveTalentGroup = uint8(activeSpec)

	var chosenTitle int64
	var knownTitlesStr sql.NullString
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(chosenTitle, 0), knownTitles FROM characters WHERE guid = ?", state.GUID).Scan(&chosenTitle, &knownTitlesStr)
	if chosenTitle > 0 {
		state.ChosenTitle = uint32(chosenTitle)
	}
	if knownTitlesStr.Valid && knownTitlesStr.String != "" {
		// Object::_LoadIntoDataField (Object.cpp:595-613) with
		// KNOWN_TITLES_SIZE*2 words: a wrong token count loads
		// nothing; a bad token stops with earlier words applied.
		parts := strings.Fields(knownTitlesStr.String)
		if len(parts) == len(state.KnownTitles) {
			for i, part := range parts {
				val, err := strconv.ParseUint(part, 10, 32)
				if err != nil {
					break
				}
				state.KnownTitles[i] = uint32(val)
			}
		}
	}

	gRows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT talentGroup, glyph1, glyph2, glyph3, glyph4, glyph5, glyph6 FROM character_glyphs WHERE guid = ?", state.GUID)
	if err == nil {
		for gRows.Next() {
			var tg int64
			var g1, g2, g3, g4, g5, g6 int64
			if err := gRows.Scan(&tg, &g1, &g2, &g3, &g4, &g5, &g6); err == nil && tg >= 0 && tg < specsCount { // Player::_LoadGlyphs (Player.cpp:26147-26166): spec >= m_specsCount rows are dropped
				state.Glyphs[tg][0] = uint16(g1)
				state.Glyphs[tg][1] = uint16(g2)
				state.Glyphs[tg][2] = uint16(g3)
				state.Glyphs[tg][3] = uint16(g4)
				state.Glyphs[tg][4] = uint16(g5)
				state.Glyphs[tg][5] = uint16(g6)
			}
		}
		gRows.Close()
	}
	var arenaPts, totalHonor, todayHonor, yesterdayHonor, totalKills, todayKills, yesterdayKills int64
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(arenaPoints, 0), COALESCE(totalHonorPoints, 0), COALESCE(todayHonorPoints, 0), COALESCE(yesterdayHonorPoints, 0), COALESCE(totalKills, 0), COALESCE(todayKills, 0), COALESCE(yesterdayKills, 0) FROM characters WHERE guid = ?", state.GUID).Scan(&arenaPts, &totalHonor, &todayHonor, &yesterdayHonor, &totalKills, &todayKills, &yesterdayKills)
		state.ArenaPoints = uint32(arenaPts)
		state.TotalHonorPoints = uint32(totalHonor)
		// Player::LoadFromDB (Player.cpp:17496) loads
		// PLAYER_FIELD_KNOWN_CURRENCIES verbatim from the DB mask; the
		// arena/honor currency bits are not ORed in from the point totals.
		state.TodayHonorPoints = uint32(todayHonor)
		state.YesterdayHonorPoints = uint32(yesterdayHonor)
		state.TotalKills = uint32(totalKills)
		state.TodayKills = uint16(todayKills)
		state.YesterdayKills = uint16(yesterdayKills)
		// Player::LoadFromDB (Player.cpp:17883): the honor rollover clock
		// starts at the character's logout time.
		state.LastHonorUpdateTime = state.LogoutTime
	}
	return nil
}

func (s *session) loadPlayerTalents(ctx context.Context, state *playerState) {
	state.Talents = make(map[uint32]uint8)
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	cdb := s.server.CharactersStore.DB
	rows, err := cdb.QueryContext(ctx, "SELECT spell FROM character_talent WHERE guid = ? AND talentGroup = ?", state.GUID, state.ActiveTalentGroup)
	if err != nil {
		return
	}
	defer rows.Close()
	type talentRow struct {
		spell uint32
		tid   uint32
		rank  uint8
	}
	var seen []talentRow
	maxRank := make(map[uint32]uint8)
	for rows.Next() {
		var spellID int64
		if err := rows.Scan(&spellID); err == nil && spellID > 0 {
			var tid uint32
			var r uint8
			var found bool
			if s.server.Data != nil {
				tid, r, found = s.server.Data.TalentBySpell(uint32(spellID))
			}
			if found && r > state.Talents[tid] {
				// C++ scans SpellRank descending and keeps the max known
				// rank (Player.cpp:25805-25814); a stale second-rank row
				// must not downgrade the packet.
				state.Talents[tid] = r
			}
			if found {
				seen = append(seen, talentRow{spell: uint32(spellID), tid: tid, rank: r})
				if r > maxRank[tid] {
					maxRank[tid] = r
				}
			}
		}
	}
	// Player::AddTalent (Player.cpp:3205-3216) marks every lower rank of a
	// talent PLAYERSPELL_REMOVED at load and _SaveTalents deletes the row;
	// Go has no talent state machine, so the stale lower-rank rows are
	// deleted here instead of accumulating in character_talent.
	for _, row := range seen {
		if row.rank < maxRank[row.tid] {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_talent WHERE guid = ? AND spell = ? AND talentGroup = ?", state.GUID, row.spell, state.ActiveTalentGroup)
		}
	}
}

func (s *session) CharGuild(ctx context.Context, state *playerState) error {
	var guildID, rank int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT guildid, rank FROM guild_member WHERE guid = ?", state.GUID).Scan(&guildID, &rank)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		if isMissingColumn(err) || strings.Contains(strings.ToLower(err.Error()), "no such table") {
			return nil
		}
		return err
	}
	// CharacterHandler.cpp:793-801 (login self-heal): a guild_member row
	// whose guild row is gone clears the session guild id — every later
	// GetGuild() returns null. Without the check an orphaned membership
	// keeps GuildID != 0 for the whole session and passes engine-side
	// GuildID != 0 gates C++ closes. C++ does not delete the orphaned
	// member row here, so neither does Go.
	var guildExists int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT 1 FROM guild WHERE guildid = ? LIMIT 1", guildID).Scan(&guildExists); err != nil {
		if errors.Is(err, sql.ErrNoRows) || isMissingColumn(err) || strings.Contains(strings.ToLower(err.Error()), "no such table") {
			s.debug("guild member row without guild row, clearing guild id", "guild_id", guildID, "guid", state.GUID)
			return nil
		}
		return err
	}
	state.GuildID, state.GuildRank = uint32(guildID), uint8(rank)
	return nil
}

// configMaxSkillValue mirrors World::GetConfigMaxSkillValue (World.h:641):
// the maximum skill value at the configured max player level.
func (s *session) configMaxSkillValue() uint32 {
	maxLevel := uint32(defaultMaxPlayerLevel)
	if s != nil && s.server != nil && s.server.Config.MaxPlayerLevel != 0 {
		maxLevel = s.server.Config.MaxPlayerLevel
	}
	if maxLevel > 60 {
		return 300 + ((maxLevel-60)*75)/10
	}
	return maxLevel * 5
}

// updateSkillsForLevel mirrors Player::UpdateSkillsForLevel
// (Player.cpp:6042-6085): level-range skills take the new level max
// (GetMaxSkillValueForLevel = 5*level); with AlwaysMaxSkillForLevel or
// the SKILL_FLAG_ALWAYS_MAX_VALUE race/class flag the value maximizes
// too. Skills already at the configured max (450 at the level-80 cap)
// are left alone, rank/language/mono skills are untouched, and a max of
// 1 never moves. Returns true when the defense skill's value changed,
// so the caller can refresh the defense bonuses.
func (s *session) updateSkillsForLevel(ctx context.Context, state *playerState) bool {
	if s == nil || state == nil || state.Level == 0 {
		return false
	}
	maxSkill := uint32(state.Level) * 5
	maxConfSkill := s.configMaxSkillValue()
	alwaysMax := s.server != nil && s.server.Config.AlwaysMaxSkillForLevel
	defenseChanged := false
	for i := range state.Skills {
		sk := &state.Skills[i]
		if s.skillRangeType(state.Race, state.Class, sk.Skill) != wotlk.SkillRangeLevel {
			continue
		}
		if sk.Max == 1 {
			continue
		}
		var flags uint32
		if s.server != nil && s.server.Data != nil {
			if info, found, err := s.server.Data.SkillRaceClassInfo(uint32(sk.Skill), state.Race, state.Class); err == nil && found {
				flags = info.Flags
			}
		}
		oldValue, oldMax := sk.Value, sk.Max
		if alwaysMax || flags&wotlk.SkillFlagAlwaysMaxValue != 0 {
			sk.Value, sk.Max = uint16(maxSkill), uint16(maxSkill)
		} else if uint32(sk.Max) != maxConfSkill {
			sk.Max = uint16(maxSkill)
		}
		if sk.Value == oldValue && sk.Max == oldMax {
			continue
		}
		if uint32(sk.Skill) == skillDefense && sk.Value != oldValue {
			defenseChanged = true
		}
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_skills SET value = ?, max = ? WHERE guid = ? AND skill = ?", sk.Value, sk.Max, state.GUID, sk.Skill)
		}
	}
	return defenseChanged
}

// maximizeWeaponSkillsToMax mirrors
// Player::UpdateWeaponsSkillsToMaxSkillsForLevel (Player.cpp:6087-6112):
// every non-profession, non-riding skill with max > 1 takes its max as
// its value. Returns true when the defense skill's value changed, so the
// caller can refresh the defense bonuses (UpdateDefenseBonusesMod,
// Player.cpp:6108-6109).
func (s *session) maximizeWeaponSkillsToMax(ctx context.Context, state *playerState) bool {
	if s == nil || state == nil {
		return false
	}
	defenseChanged := false
	for i := range state.Skills {
		sk := &state.Skills[i]
		if misc2IsProfessionOrRidingSkill(s, uint32(sk.Skill)) {
			continue
		}
		if sk.Max > 1 && sk.Value != sk.Max {
			if uint32(sk.Skill) == skillDefense {
				defenseChanged = true
			}
			sk.Value = sk.Max
			if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, ?, ?)", state.GUID, sk.Skill, sk.Value, sk.Max)
			}
		}
	}
	return defenseChanged
}

func (s *session) loadPlayerSkills(ctx context.Context, state *playerState) error {
	defaults := defaultRacialSkills(state.Race, state.Class)
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		state.Skills = defaults
		return nil
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT skill, value, max FROM character_skills WHERE guid = ?", state.GUID)
	if err != nil {
		state.Skills = defaults
		return nil
	}
	type loadedSkill struct {
		skill, value, max uint16
	}
	loaded := make([]loadedSkill, 0, 16)
	for rows.Next() {
		var skill loadedSkill
		if err := rows.Scan(&skill.skill, &skill.value, &skill.max); err == nil {
			loaded = append(loaded, skill)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	skills := make([]playerSkill, 0, 16)
	for _, loadedSkill := range loaded {
		if len(skills) >= playerMaxSkills {
			break
		}
		skill, value, max := loadedSkill.skill, loadedSkill.value, loadedSkill.max
		if !s.skillAllowed(state.Race, state.Class, skill) {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_skills WHERE guid = ? AND skill = ?", state.GUID, skill)
			continue
		}
		rangeType := s.skillRangeType(state.Race, state.Class, skill)
		if rangeType == wotlk.SkillRangeLanguage {
			value, max = 300, 300
		} else if rangeType == wotlk.SkillRangeMono {
			value, max = 1, 1
		} else if rangeType == wotlk.SkillRangeLevel {
			// Player::_LoadSkills (Player.cpp:25209-25211) forces the max
			// to GetMaxSkillValueForLevel (level*5, Unit.h:937) for every
			// level-range skill; the configured-max exception lives in
			// UpdateSkillsForLevel (Player.cpp:6068) and is a no-op for
			// loaded skills, so it must not leak into the load.
			expectedMax := uint16(state.Level) * 5
			if expectedMax < 5 {
				expectedMax = 5
			}
			max = expectedMax
		}
		if value == 0 {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_skills WHERE guid = ? AND skill = ?", state.GUID, skill)
			continue
		}
		skills = append(skills, playerSkill{Skill: skill, Step: s.skillStep(state.Race, state.Class, skill, max), Value: value, Max: max})
	}
	unarmedValue, fistWeaponsIndex := uint16(0), -1
	for index, skill := range skills {
		if skill.Skill == 162 {
			unarmedValue = skill.Value
		}
		if skill.Skill == 473 {
			fistWeaponsIndex = index
		}
	}
	if fistWeaponsIndex >= 0 {
		skills[fistWeaponsIndex].Step = 0
		skills[fistWeaponsIndex].Value = unarmedValue
		skills[fistWeaponsIndex].Max = uint16(state.Level) * 5
		// Player::_LoadSkills (Player.cpp:25275-25276) runs SetSkill, which
		// marks the row SKILL_CHANGED (Player.cpp:6130-6136) so the
		// corrected value/max is written on save.
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, ?, ?)", state.GUID, skills[fistWeaponsIndex].Skill, skills[fistWeaponsIndex].Value, skills[fistWeaponsIndex].Max)
	}
	for _, def := range defaults {
		if len(skills) >= playerMaxSkills {
			break
		}
		found := false
		for i, sk := range skills {
			if sk.Skill == def.Skill {
				found = true
				if s.skillRangeType(state.Race, state.Class, sk.Skill) == wotlk.SkillRangeLanguage && (sk.Value == 0 || sk.Max == 0) {
					skills[i].Value = 300
					skills[i].Max = 300
					_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, 300, 300)", state.GUID, def.Skill)
				}
				break
			}
		}
		if !found {
			def.Step = s.skillStep(state.Race, state.Class, def.Skill, def.Max)
			skills = append(skills, def)
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, ?, ?)", state.GUID, def.Skill, def.Value, def.Max)
		}
	}
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		raceMask, classMask := playerCreateMask(state.Race), playerCreateMask(state.Class)
		if defaultRows, defaultErr := s.server.WorldStore.DB.QueryContext(ctx, "SELECT skill, rank FROM playercreateinfo_skills WHERE (raceMask = 0 OR (raceMask & ?) <> 0) AND (classMask = 0 OR (classMask & ?) <> 0) ORDER BY skill", raceMask, classMask); defaultErr == nil {
			defer defaultRows.Close()
			current := make(map[uint16]playerSkill, len(skills))
			for _, skill := range skills {
				current[skill.Skill] = skill
			}
			for defaultRows.Next() {
				if len(skills) >= playerMaxSkills {
					break
				}
				var skillID, rank int64
				// ObjectMgr::LoadPlayerInfo (ObjectMgr.cpp:4003,4018-4023) drops
				// rows with rank >= MAX_SKILL_STEP (16, DBCStructure.h:1365) or
				// no SkillLine DBC row.
				if defaultRows.Scan(&skillID, &rank) != nil || skillID <= 0 || skillID > 65535 || rank < 0 || rank >= 16 || !s.skillAllowed(state.Race, state.Class, uint16(skillID)) || !s.skillLineExists(uint16(skillID)) {
					continue
				}
				if _, found := current[uint16(skillID)]; found {
					continue
				}
				newSkill, valid := s.defaultPlayerSkill(state.Race, state.Class, uint16(skillID), uint16(rank), state.Level, current)
				if !valid {
					continue
				}
				skills = append(skills, newSkill)
				current[newSkill.Skill] = newSkill
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, ?, ?)", state.GUID, newSkill.Skill, newSkill.Value, newSkill.Max)
			}
		}
	}
	state.Skills = skills
	// Player::LoadFromDB (Player.cpp:17940) rescales skills after load;
	// the login stats rebuild below refreshes any defense change.
	s.updateSkillsForLevel(ctx, state)
	return nil
}

func (s *session) defaultPlayerSkill(race, class uint8, skill, rank uint16, level uint8, current map[uint16]playerSkill) (playerSkill, bool) {
	rangeType := s.skillRangeType(race, class, skill)
	var flags, tierMax uint32
	if s.server != nil && s.server.Data != nil {
		if info, found, err := s.server.Data.SkillRaceClassInfo(uint32(skill), race, class); err == nil && found {
			flags = info.Flags
		}
		if rangeType == wotlk.SkillRangeRank {
			max, found, err := s.server.Data.SkillTierValue(uint32(skill), race, class, rank)
			if err != nil || !found {
				return playerSkill{}, false
			}
			tierMax = uint32(max)
		}
	}
	profession := false
	if rangeType == wotlk.SkillRangeLevel && s.server != nil && s.server.Data != nil {
		profession, _ = s.server.Data.IsProfessionOrRidingSkill(uint32(skill))
	}
	alwaysMax := s.server != nil && s.server.Config.AlwaysMaxSkillForLevel
	return resolveDefaultPlayerSkill(skill, rangeType, rank, uint16(tierMax), flags, class, level, alwaysMax, profession, current)
}

// relearnDefaultSkills mirrors the LearnDefaultSkills() tail of
// Player::ResetSpells (Player.cpp:23208) and the LearnDefaultSkills() call
// of HandleLearnAllDefaultCommand (cs_learn.cpp:341) for a live session:
// every playercreateinfo_skills row the player does not already know is
// granted through LearnDefaultSkill, using the same race/class masks,
// rank and SkillLine gates as the creation/login paths
// (createStarterSkills, loadPlayerSkills).
func (s *session) relearnDefaultSkills(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	raceMask, classMask := playerCreateMask(s.player.Race), playerCreateMask(s.player.Class)
	rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT skill, rank FROM playercreateinfo_skills WHERE (raceMask = 0 OR (raceMask & ?) <> 0) AND (classMask = 0 OR (classMask & ?) <> 0) ORDER BY skill", raceMask, classMask)
	if err != nil {
		return
	}
	defer rows.Close()
	current := make(map[uint16]playerSkill, len(s.player.Skills))
	for _, skill := range s.player.Skills {
		current[skill.Skill] = skill
	}
	for rows.Next() {
		var skillID, rank int64
		// ObjectMgr::LoadPlayerInfo (ObjectMgr.cpp:4003,4018-4023) drops
		// rows with rank >= MAX_SKILL_STEP (16, DBCStructure.h:1365) or
		// no SkillLine DBC row.
		if rows.Scan(&skillID, &rank) != nil || skillID <= 0 || skillID > 65535 || rank < 0 || rank >= 16 || !s.skillAllowed(s.player.Race, s.player.Class, uint16(skillID)) || !s.skillLineExists(uint16(skillID)) {
			continue
		}
		if _, found := current[uint16(skillID)]; found {
			continue
		}
		s.learnDefaultSkillLive(ctx, uint16(skillID), uint16(rank), current)
	}
}

// learnDefaultSkillLive mirrors Player::LearnDefaultSkill (Player.cpp:23248-23300)
// for a live session: the default value/max/step for the skill is computed
// by defaultPlayerSkill and written with SetSkill semantics
// (setSkillWithStep: Player.cpp:6130-6142, LearnSkillRewardedSpells and the
// reach/learn-skill-level criteria). A known skill is re-set in place,
// matching C++ SetSkill; the callers apply the HasSkill gate. New skills
// additionally reapply bonus auras and fire the learn-skill-line criteria.
// grantDefaultSkill (trainers.go) is the rank-0 entry point for the
// SkillLineAbility loop and delegates here.
func (s *session) learnDefaultSkillLive(ctx context.Context, skillID, rank uint16, current map[uint16]playerSkill) bool {
	if s == nil || s.player == nil {
		return false
	}
	skill, valid := s.defaultPlayerSkill(s.player.Race, s.player.Class, skillID, rank, s.player.Level, current)
	if !valid {
		return false
	}
	isNew := !s.playerHasSkill(uint32(skillID))
	s.setSkillWithStep(ctx, skillID, skill.Step, skill.Value, skill.Max)
	current[skill.Skill] = skill
	if isNew {
		// setSkillWithStep already reapplied bonus auras for the new
		// skill; only the learn-skill-line criteria remain here.
		s.updateAchievementCriteria(criteriaTypeLearnSkillLine, uint32(skillID), 1)
		s.updateAchievementCriteria(criteriaTypeLearnSkillLineSpells, uint32(skillID), 1)
	}
	return true
}

func resolveDefaultPlayerSkill(skill uint16, rangeType uint8, rank, tierMax uint16, flags uint32, class, level uint8, alwaysMax, profession bool, current map[uint16]playerSkill) (playerSkill, bool) {
	result := playerSkill{Skill: skill}
	switch rangeType {
	case wotlk.SkillRangeLanguage:
		result.Value, result.Max = 300, 300
	case wotlk.SkillRangeMono:
		result.Value, result.Max = 1, 1
	case wotlk.SkillRangeLevel:
		result.Value, result.Max = 1, uint16(level)*5
		if result.Max < 5 {
			result.Max = 5
		}
		if alwaysMax && !profession || flags&wotlk.SkillFlagAlwaysMaxValue != 0 {
			result.Value = result.Max
		} else if class == 6 {
			if level > 1 {
				result.Value = uint16(level-1) * 5
			}
			if result.Value == 0 {
				result.Value = 1
			}
			if result.Value > result.Max {
				result.Value = result.Max
			}
		} else if skill == 473 || skill == 633 {
			currentSkill := skill
			if skill == 473 {
				currentSkill = 162
			}
			if prior, found := current[currentSkill]; found && prior.Value > 0 {
				result.Value = prior.Value
			}
		}
	case wotlk.SkillRangeRank:
		step, value, max, valid := ResolveDefaultRankSkill(rank, tierMax, flags, class, level)
		if !valid {
			return playerSkill{}, false
		}
		result.Step, result.Value, result.Max = step, value, max
	default:
		return playerSkill{}, false
	}
	return result, true
}

func ResolveDefaultRankSkill(rank, tierMax uint16, flags uint32, class, level uint8) (uint16, uint16, uint16, bool) {
	if rank == 0 || tierMax == 0 {
		return 0, 0, 0, false
	}
	value := uint16(1)
	if flags&wotlk.SkillFlagAlwaysMaxValue != 0 {
		value = tierMax
	} else if class == 6 {
		value = 1
		if level > 1 {
			value = uint16(level-1) * 5
		}
		if value > tierMax {
			value = tierMax
		}
	}
	return rank, value, tierMax, true
}

func (s *session) loadSkillRewardedSpells(ctx context.Context, state *playerState) {
	if s == nil || state == nil || s.server == nil || s.server.Data == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	raceMask, classMask := playerCreateMask(state.Race), playerCreateMask(state.Class)
	for _, skill := range state.Skills {
		abilities, found, err := s.server.Data.SkillLineAbilitiesForSkill(uint32(skill.Skill))
		if err != nil || !found {
			continue
		}
		for _, ability := range abilities {
			if ability.AcquireMethod != 1 && ability.AcquireMethod != 2 || (ability.RaceMask != 0 && ability.RaceMask&raceMask == 0) || (ability.ClassMask != 0 && ability.ClassMask&classMask == 0) {
				continue
			}
			if _, spellFound, spellErr := s.server.Data.Spell(ability.Spell); spellErr != nil || !spellFound {
				continue
			}
			if ability.AcquireMethod == 1 && uint32(skill.Value) < ability.MinSkillLineRank {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM character_spell WHERE guid = ? AND spell = ?", state.GUID, ability.Spell)
				continue
			}
			if ability.AcquireMethod == 2 && ability.SupercededBySpell != 0 {
				if superseded, supersededFound, supersededErr := s.server.Data.SkillLineAbilities(ability.SupercededBySpell); supersededErr == nil && supersededFound {
					skip := false
					for _, next := range superseded {
						if next.AcquireMethod == 2 && uint32(skill.Value) >= next.MinSkillLineRank {
							skip = true
							break
						}
					}
					if skip {
						continue
					}
				}
			}
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, 1, 0)", state.GUID, ability.Spell)
		}
	}
}

func isLanguageSkill(skill uint16) bool {
	switch skill {
	case 98, 109, 111, 113, 115, 137, 313, 315, 673, 759:
		return true
	}
	return false
}

func (s *session) skillAllowed(race, class uint8, skill uint16) bool {
	if s != nil && s.server != nil && s.server.Data != nil {
		if _, found, err := s.server.Data.SkillRaceClassInfo(uint32(skill), race, class); err == nil {
			return found
		}
	}
	return isAllowedClassSkill(class, skill)
}

// skillLineExists reports whether the SkillLine DBC carries the skill.
// ObjectMgr::LoadPlayerInfo (ObjectMgr.cpp:4018-4023) drops
// playercreateinfo_skills rows whose skill has no SkillLine row; without the
// DBC loaded the check cannot run and the row is kept.
func (s *session) skillLineExists(skill uint16) bool {
	if s == nil || s.server == nil || s.server.Data == nil {
		return true
	}
	_, found, err := s.server.Data.SkillLineCategory(uint32(skill))
	if err != nil {
		return true
	}
	return found
}

func (s *session) skillRangeType(race, class uint8, skill uint16) uint8 {
	if s != nil && s.server != nil && s.server.Data != nil {
		if rangeType, found, err := s.server.Data.SkillRangeType(uint32(skill), race, class); err == nil && found {
			return rangeType
		}
	}
	if isLanguageSkill(skill) {
		return wotlk.SkillRangeLanguage
	}
	if isLevelScaledSkill(skill) {
		return wotlk.SkillRangeLevel
	}
	return wotlk.SkillRangeNone
}

func (s *session) skillStep(race, class uint8, skill, max uint16) uint16 {
	if s != nil && s.server != nil && s.server.Data != nil {
		if step, found, err := s.server.Data.SkillStep(uint32(skill), race, class, max); err == nil && found {
			return step
		}
	}
	// Player::_LoadSkills (Player.cpp:25231-25242): without a SkillTiers
	// row the step stays 0.
	return 0
}

func isLevelScaledSkill(skill uint16) bool {
	switch skill {
	case 95, 162, 43, 44, 45, 46, 54, 55, 160, 172, 173, 176, 226, 228, 229, 473:
		return true
	}
	return false
}

func isAllowedClassSkill(class uint8, skill uint16) bool {
	switch skill {
	case 293: // Plate Mail
		return class == 1 || class == 2 || class == 6
	case 413: // Mail
		return class == 1 || class == 2 || class == 3 || class == 6 || class == 7
	case 414: // Leather
		return class != 5 && class != 8 && class != 9 // Not Priest, Mage, Warlock
	case 433: // Shield
		return class == 1 || class == 2 || class == 7
	// Talent / Class spell lines:
	case 26, 256, 257: // Warrior: Arms, Fury, Protection
		return class == 1
	case 184, 267, 594: // Paladin: Retribution, Protection, Holy
		return class == 2
	case 50, 51, 163: // Hunter: Beast Mastery, Survival, Marksmanship
		return class == 3
	case 253, 254, 255: // Rogue: Assassination, Combat, Subtlety
		return class == 4
	case 56, 78, 613: // Priest: Holy, Shadow, Discipline
		return class == 5
	case 770, 771, 772: // Death Knight: Blood, Frost, Unholy
		return class == 6
	case 373, 374, 375: // Shaman: Enhancement, Resto, Elemental
		return class == 7
	case 6, 8, 237: // Mage: Frost, Fire, Arcane
		return class == 8
	case 354, 355, 593: // Warlock: Demo, Affliction, Destro
		return class == 9
	case 134, 573, 574: // Druid: Feral, Resto, Balance
		return class == 11
	}
	return true
}

func defaultRacialSkills(race, class uint8) []playerSkill {
	skills := make([]playerSkill, 0, 8)
	switch race {
	case 1: // Human
		skills = append(skills, playerSkill{Skill: 98, Value: 300, Max: 300})
	case 2: // Orc
		skills = append(skills, playerSkill{Skill: 109, Value: 300, Max: 300})
	case 3: // Dwarf
		skills = append(skills, playerSkill{Skill: 98, Value: 300, Max: 300}, playerSkill{Skill: 111, Value: 300, Max: 300})
	case 4: // Night Elf
		skills = append(skills, playerSkill{Skill: 98, Value: 300, Max: 300}, playerSkill{Skill: 113, Value: 300, Max: 300})
	case 5: // Undead
		skills = append(skills, playerSkill{Skill: 109, Value: 300, Max: 300}, playerSkill{Skill: 673, Value: 300, Max: 300})
	case 6: // Tauren
		skills = append(skills, playerSkill{Skill: 109, Value: 300, Max: 300}, playerSkill{Skill: 115, Value: 300, Max: 300})
	case 7: // Gnome
		skills = append(skills, playerSkill{Skill: 98, Value: 300, Max: 300}, playerSkill{Skill: 313, Value: 300, Max: 300})
	case 8: // Troll
		skills = append(skills, playerSkill{Skill: 109, Value: 300, Max: 300}, playerSkill{Skill: 315, Value: 300, Max: 300})
	case 10: // Blood Elf
		skills = append(skills, playerSkill{Skill: 109, Value: 300, Max: 300}, playerSkill{Skill: 137, Value: 300, Max: 300})
	case 11: // Draenei
		skills = append(skills, playerSkill{Skill: 98, Value: 300, Max: 300}, playerSkill{Skill: 759, Value: 300, Max: 300})
	default:
		skills = append(skills, playerSkill{Skill: 98, Value: 300, Max: 300})
	}
	return skills
}

func isMissingColumn(err error) bool {
	value := strings.ToLower(err.Error())
	return strings.Contains(value, "no such column") || strings.Contains(value, "unknown column")
}

func classPowerType(class uint8) uint8 {
	switch class {
	case 1: // Warrior
		return 1 // Rage
	case 4: // Rogue
		return 3 // Energy
	case 6: // Death Knight
		return 6 // Runic Power
	default:
		return 0 // Mana
	}
}

func (s *Server) buildPlayerUpdate(state playerState) (*protocol.Packet, error) {
	return s.buildPlayerUpdateForTarget(state, true)
}

// freeTalentPoints mirrors the PLAYER_CHARACTER_POINTS1 value read by
// Player::GetFreeTalentPoints (Player.h:1440): total talent points for the
// level minus spent ranks, with the death-knight Ebon-Hold quest-bonus arm
// (map 609, any level: level-55 + quest bonus above 55, quest bonus only
// below, capped at level-9). Extracted from the update-mask computation so
// the session value, the update mask, and the Eluna GetFreeTalentPoints
// bridge all read the identical total. rate is Rate.Talent
// (World.cpp:591-595, default 1.0), applied to the total before the spent
// ranks are subtracted, exactly as Player::CalculateTalentsPoints
// (Player.cpp:25147-25160) multiplies its return.
func freeTalentPoints(state *playerState, rate float64) uint32 {
	if state != nil && state.FreeTalentPointsOverrideSet {
		return state.FreeTalentPointsOverride
	}
	if state == nil || state.Level < 10 {
		return 0
	}
	var spent uint32
	for _, rank := range state.Talents {
		spent += uint32(rank + 1)
	}
	totalPoints := uint32(state.Level - 9)
	if state.Class == 6 && state.Map == 609 {
		if state.Level >= 56 {
			totalPoints = uint32(state.Level-55) + state.QuestBonus
		} else {
			totalPoints = state.QuestBonus
		}
		if max := uint32(state.Level - 9); totalPoints > max {
			totalPoints = max
		}
	}
	totalPoints = uint32(float64(totalPoints) * rate)
	if totalPoints > spent {
		return totalPoints - spent
	}
	return 0
}

// powerCostDisplayFields mirrors the UNIT_FIELD_POWER_COST_MODIFIER /
// UNIT_FIELD_POWER_COST_MULTIPLIER display accumulators: AuraEffect::
// HandleModPowerCost (SpellAuraEffects.cpp:4259-4269) ApplyModInt32Values
// every live SPELL_AURA_MOD_POWER_COST_SCHOOL (73) amount into each school
// slot its misc mask carries, and HandleModPowerCostPCT (:4246-4257)
// ApplyModSignedFloatValues CalculatePct(1.0f, amount) per
// SPELL_AURA_MOD_POWER_COST_SCHOOL_PCT (72) effect — raw per-application
// sums with no same-effect gating and no clamp on either leg
// (Object.cpp:781-793). The CalcPowerCost readers fold gated instead
// (spells.go), a pre-existing delta; the wire fields carry the raw sums.
func powerCostDisplayFields(runtime *session) (modifier [7]int32, multiplier [7]float32) {
	if runtime == nil {
		return modifier, multiplier
	}
	for school := 0; school < 7; school++ {
		for _, amount := range runtime.rawAuraAmountsByMiscMask(spellAuraModPowerCostSchool, 1<<uint(school)) {
			modifier[school] += amount
		}
		for _, amount := range runtime.rawAuraAmountsByMiscMask(spellAuraModPowerCostSchoolPct, 1<<uint(school)) {
			multiplier[school] += float32(amount) / 100.0
		}
	}
	return modifier, multiplier
}

// manaRegenDisplayFields mirrors Player::UpdateManaRegen's two
// SetStatFloatValue writes (StatSystem.cpp:932-934): the flat modifier is
// the mp5-per-second term plus the spirit term (sqrt(Intellect) *
// OCTRegenMPPerSpirit, scaled by the 110 misc-mana multiplier), the
// interrupted modifier swaps the spirit term for its 134 interrupt
// percentage. SetStatFloatValue (Object.cpp:756-762) clamps both at 0.
// The low-level regen multiplier lives in Regenerate's rate, not in these
// fields, so it stays out.
func manaRegenDisplayFields(runtime *session, state *playerState) (flat, interrupted float32) {
	if runtime == nil || state == nil || runtime.server == nil {
		return 0, 0
	}
	spiritMult, mp5PerSec, interruptPct := runtime.auraManaRegenTerms()
	mp5PerSec += float32(state.ItemManaRegenBonus) / 5.0
	spiritTerm := float32(math.Sqrt(float64(state.Stats[3])) *
		runtime.server.octRegenMPPerSpt(uint32(state.Class), uint32(state.Level), float64(state.Stats[4])) *
		float64(spiritMult))
	flat = mp5PerSec + spiritTerm
	if flat < 0 {
		flat = 0
	}
	interrupted = mp5PerSec + spiritTerm*float32(interruptPct)/100.0
	if interrupted < 0 {
		interrupted = 0
	}
	return flat, interrupted
}

func (s *Server) buildPlayerUpdateForTarget(state playerState, targetSelf bool) (*protocol.Packet, error) {
	return s.buildPlayerUpdateForRecipient(state, targetSelf, false, s.playerSessionForGUID(state.GUID), nil)
}

func (s *Server) buildPlayerUpdateForRecipient(state playerState, targetSelf, partyMember bool, runtime *session, recipient *playerState) (*protocol.Packet, error) {
	values := make([]uint32, playerValuesCount)
	values[0] = uint32(state.GUID)
	values[objectFieldType] = 0x19
	// Unit::RecalculateObjectScale (Unit.cpp:10593-10598) feeds
	// OBJECT_FIELD_SCALE_X: native 1.0 plus the 61/239 aura sums over 100,
	// floored at 0.1 for players (auraObjectScale).
	objectScale := float32(1)
	if runtime != nil {
		objectScale = runtime.auraObjectScale()
		if runtime.scale != 0 {
			// SetObjectScale script value is the current field until
			// a MOD_SCALE recalc overwrites it.
			objectScale = runtime.scale
		}
	}
	values[objectFieldScale] = math.Float32bits(objectScale)
	// AuraEffect::HandleAuraTrackCreatures / HandleAuraTrackResources
	// (SpellAuraEffects.cpp:2448-2480): PLAYER_TRACK_CREATURES and
	// PLAYER_TRACK_RESOURCES carry bit 1 << (misc-1) per active 44/45
	// effect (aura_track.go). Both are PRIVATE, so the existing
	// visibility filter keeps them off other recipients' updates.
	if runtime != nil {
		values[playerFieldTrackCreatures] = runtime.playerTrackFieldMask(spellAuraTrackCreatures)
		values[playerFieldTrackResources] = runtime.playerTrackFieldMask(spellAuraTrackResources)
	}
	lvl := state.Level
	if lvl < 1 {
		lvl = 1
	} else if lvl > 80 {
		lvl = 80
	}
	values[unitFieldLevel] = uint32(lvl)
	powerType := playerPowerType(&state)
	race := state.Race
	if race < 1 {
		race = 1
	}
	class := state.Class
	if class < 1 {
		class = 1
	}
	displayGender := state.Gender
	if state.DisplayGenderKnown {
		displayGender = state.DisplayGender
	}
	values[unitFieldBytes0] = uint32(race) | uint32(class)<<8 | uint32(displayGender)<<16 | uint32(powerType)<<24
	values[unitFieldFlags2] = unitFlag2RegeneratePower | state.UnitFlags2
	// UNIT_FIELD_AURASTATE is per-viewer (Unit::BuildValuesUpdate,
	// Unit.cpp:13855-13858): per-caster bits only reach their caster.
	auraStateStored := false
	if runtime != nil {
		viewerGUID := state.GUID
		if recipient != nil {
			viewerGUID = recipient.GUID
		}
		values[unitFieldAuraState] = runtime.buildAuraStateUpdateForTarget(viewerGUID)
		auraStateStored = runtime.unitAuraStateMask() != 0
	}
	values[unitFieldHoverHeight] = math.Float32bits(1)
	values[unitFieldBytes1] = uint32(state.StandState) | uint32(state.StandFlags)<<16
	// AuraEffect::HandleAuraModFaction (SpellAuraEffects.cpp): an active 243
	// effect overrides the faction with its misc value; the remove leg
	// restores the race faction. Live fold (effectiveFactionTemplate).
	values[unitFieldFaction] = s.raceFaction(state.Race)
	if runtime != nil {
		values[unitFieldFaction] = runtime.effectiveFactionTemplate(state.Race)
	}
	unitFlags := state.UnitFlags
	if state.MountDisplayID != 0 || state.UnitFlags&unitFlagMount != 0 {
		unitFlags |= unitFlagMount
	}
	// UpdatePetCombatState (Unit.cpp:8992-9008) derived at build time.
	if s.controlledMinionInCombat(state.Map, state.InstanceID, state.GUID) {
		unitFlags |= unitFlagPetInCombat
	} else {
		unitFlags &^= unitFlagPetInCombat
	}
	// Unit::BuildValuesUpdate UNIT_FIELD_FLAGS arm (Unit.cpp:
	// 13873-13880): Gamemasters (GM mode, Player.h:959) always select.
	if (recipient != nil && recipient.ExtraFlags&playerExtraGMOn != 0) ||
		(targetSelf && state.ExtraFlags&playerExtraGMOn != 0) {
		unitFlags &^= unitFlagNotSelectable
	}
	values[unitFieldFlags] = unitFlags
	// UNIT_NPC_FLAGS rides the create block from the live player state
	// (playerState.NPCFlags): a player vehicle base shows
	// UNIT_NPC_FLAG_PLAYER_VEHICLE while a usable seat is free.
	values[unitFieldNPCFlags] = state.NPCFlags
	values[unitFieldAttackTime] = 2000
	values[unitFieldAttackTimeOffhand] = 2000
	values[unitFieldBoundingRadius] = math.Float32bits(0.389 * objectScale)
	// Player::SetObjectScale (Player.cpp:2008-2012): combat reach is the
	// object scale times DEFAULT_PLAYER_COMBAT_REACH (1.5), and the
	// bounding radius is the object scale times
	// DEFAULT_PLAYER_BOUNDING_RADIUS (0.389, ObjectDefines.h:39).
	values[unitFieldCombatReach] = math.Float32bits(1.5 * objectScale)
	if s.Data != nil {
		if race, found, err := s.Data.Race(uint32(state.Race)); err == nil && found {
			values[unitFieldDisplayID] = race.MaleDisplayID
			if state.Gender != 0 {
				values[unitFieldDisplayID] = race.FemaleDisplayID
			}
			values[unitFieldNativeDisplayID] = values[unitFieldDisplayID]
		}
	}
	if state.TransformDisplayID != 0 || state.TransformDisplayIDSet {
		values[unitFieldDisplayID] = state.TransformDisplayID
	}
	if state.NativeDisplayIDOverrideSet {
		values[unitFieldNativeDisplayID] = state.NativeDisplayIDOverride
	}
	if state.MountDisplayID != 0 {
		values[unitFieldMountDisplayID] = state.MountDisplayID
	}
	values[unitFieldNPCEmoteState] = state.EmoteState
	values[unitFieldPlayerFlags] = state.PlayerFlags
	// TAPPED/TAPPED_BY_PLAYER strip unconditionally in the
	// UNIT_DYNAMIC_FLAGS arm (Unit.cpp:13910-13919); only creatures
	// re-add them from the tap recipient.
	values[unitFieldDynamicFlags] = state.DynamicFlags &^ (unitDynFlagTapped | unitDynFlagTappedByPlayer)
	// UNIT_DYNAMIC_FLAGS arm (Unit.cpp:13908-13931): TRACK_UNIT reaches
	// only the stalked aura's caster; the lootable leg is
	// creature-only. Rebuilt from the live aura set like the creature
	// create fold.
	if runtime != nil {
		viewerGUID := state.GUID
		if recipient != nil {
			viewerGUID = recipient.GUID
		}
		values[unitFieldDynamicFlags] &^= unitDynFlagTrackUnit
		if runtime.hasAuraTypeWithCaster(spellAuraModStalked, viewerGUID) {
			values[unitFieldDynamicFlags] |= unitDynFlagTrackUnit
		}
	}
	values[unitFieldTarget] = uint32(state.Selection)
	values[unitFieldTarget+1] = uint32(state.Selection >> 32)
	values[unitFieldCreatedBy] = uint32(state.CreatedByGUID)
	values[unitFieldCreatedBy+1] = uint32(state.CreatedByGUID >> 32)
	values[unitFieldPlayerFieldBytes] = playerFieldBytesValue(state)
	values[unitFieldPlayerSelfResSpell] = state.SelfResSpell
	// Player::GetShieldBlockValue (Player.cpp:5426-5430) feeds
	// PLAYER_SHIELD_BLOCK (UpdateShieldBlockValue, Player.cpp:5397); the
	// fold carries gear, the 158 flat leg, STR*0.5, and the 150 pct leg.
	shieldBlock := uint32(0)
	if runtime != nil {
		shieldBlock = runtime.getShieldBlockValue()
	} else if sb := float32(state.Block) + float32(state.Stats[0])*0.5 - 10; sb > 0 {
		shieldBlock = uint32(sb)
	}
	if shieldBlock > 0 {
		values[playerShieldBlock] = shieldBlock
	}
	values[playerExpertise] = state.Expertise
	values[playerOffhandExpertise] = state.OffhandExpertise
	for i := 0; i < playerExploredZonesCount; i++ {
		values[playerExploredZonesStart+i] = state.ExploredZones[i]
	}
	values[unitFieldPlayerBytes] = uint32(state.Skin) | uint32(state.Face)<<8 | uint32(state.HairStyle)<<16 | uint32(state.HairColor)<<24
	values[unitFieldBytes2] = uint32(state.SheathState) | uint32(state.PVPFlags)<<8 | uint32(state.ShapeshiftForm)<<24
	// Player::SetSheath (Player.cpp:9655-9682): the sheath state drives the
	// three UNIT_VIRTUAL_ITEM_SLOT_ID values alongside the sheath byte.
	values[unitVirtualItemSlotID] = state.VirtualItemSlots[0]
	values[unitVirtualItemSlotID+1] = state.VirtualItemSlots[1]
	values[unitVirtualItemSlotID+2] = state.VirtualItemSlots[2]
	if recipient != nil {
		if bytes2, faction, override := s.resolvePlayerGroupFactionFields(state, *recipient, values[unitFieldBytes2], partyMember, targetSelf); override {
			values[unitFieldBytes2], values[unitFieldFaction] = bytes2, faction
		}
	}
	values[unitFieldPlayerBytes2] = uint32(state.FacialStyle) | uint32(state.BankBagSlots)<<16 | uint32(state.RestState)<<24
	values[playerFieldBytes2] = uint32(state.OverrideSpellID) | uint32(state.AuraVision)<<24
	values[unitFieldPlayerBytes3] = uint32(state.Gender) | uint32(uint8(state.DrunkenState))<<8 | uint32(state.ArenaFaction)<<24
	values[playerFieldFakeInebriation] = state.FakeInebriation
	values[unitFieldGuildID] = state.GuildID
	values[unitFieldGuildRank] = uint32(state.GuildRank)
	values[unitFieldXP] = state.XP
	if state.Level > 0 && int(state.Level) < len(xpCurve) {
		values[unitFieldNextLevelXP] = playerNextLevelXP(state.Level)
	}
	values[unitFieldCoinage] = state.Money
	if state.RestBonus > 0 {
		values[playerFieldRestStateExperience] = uint32(state.RestBonus)
	}
	maxLevel := s.Config.MaxPlayerLevel
	if maxLevel == 0 || maxLevel > 100 {
		maxLevel = 80
	}
	values[unitFieldMaxLevel] = maxLevel
	values[unitFieldKnownCurrencies] = uint32(state.KnownCurrency)
	values[unitFieldKnownCurrencies+1] = uint32(state.KnownCurrency >> 32)
	values[unitFieldWatchedFaction] = state.WatchedFaction
	values[unitFieldChosenTitle] = state.ChosenTitle
	for i := 0; i < 6; i++ {
		values[playerFieldKnownTitles+i] = state.KnownTitles[i]
	}
	// PLAYER_FARSIGHT (Player.cpp:24625 SetGuidValue on viewpoint
	// take): PRIVATE, so only the self create carries it.
	values[playerFieldFarsight] = uint32(state.FarsightGUID)
	values[playerFieldFarsight+1] = uint32(state.FarsightGUID >> 32)
	// PLAYER_NO_REAGENT_COST_1..3: the HandleNoReagentUseAura mask
	// OR (SpellAuraEffects.cpp:4304-4306), PRIVATE.
	for i := 0; i < 3; i++ {
		values[playerFieldNoReagentCost1+i] = state.NoReagentMask[i]
	}
	// PLAYER_PET_SPELL_POWER: Guardian::SetBonusDamage's owner write
	// (StatSystem.cpp:1563), derived from the live pet like
	// guardianBonusSpellDamage; PRIVATE, self create only (the
	// derivation can read the pet spellbook for Wild Hunt).
	if targetSelf && runtime != nil && runtime.server != nil && state.PetGUID != 0 {
		if motion := runtime.server.findCreatureMotion(state.Map, state.InstanceID, state.PetGUID); motion != nil {
			values[playerPetSpellPower] = uint32(runtime.guardianBonusSpellDamage(motion))
		}
	}
	values[unitFieldAmmoID] = state.AmmoID
	values[playerFieldHonorCurrency] = state.TotalHonorPoints
	values[playerFieldArenaCurrency] = state.ArenaPoints
	for index, value := range state.ArenaTeamInfo {
		values[playerFieldArenaTeamInfoStart+index] = value
	}
	for slot, itemGUID := range state.InventorySlots {
		values[playerInventoryStart+slot*2] = uint32(itemGUID)
		values[playerInventoryStart+slot*2+1] = uint32(itemGUID >> 32)
	}
	for slot, item := range state.Buyback {
		if item == nil {
			continue
		}
		values[playerBuybackPriceStart+slot] = item.Price
		values[playerBuybackTimestampStart+slot] = item.Timestamp
	}
	values[playerFieldKills] = uint32(state.TodayKills) | uint32(state.YesterdayKills)<<16
	values[playerFieldTodayContribution] = state.TodayHonorPoints
	values[playerFieldYesterdayContribution] = state.YesterdayHonorPoints
	values[playerFieldLifetimeHonorableKills] = state.TotalKills
	for i := 0; i < 6; i++ {
		values[1312+i] = state.GlyphSlots[i]
		values[1318+i] = uint32(state.Glyphs[state.ActiveTalentGroup][i])
	}
	values[1324] = state.GlyphsEnabled
	for i := 0; i < playerDailyQuestsCount; i++ {
		values[playerDailyQuestsStart+i] = state.DailyQuests[i]
	}
	// Player::UpdateRuneRegen (StatSystem.cpp:937-956) fills
	// PLAYER_RUNE_REGEN_1..4 from the aura-folded base cooldowns
	// (updatePlayerRuneRegenValues, runes.go); the fields feed the client's
	// rune UI refresh rate.
	if runtime != nil {
		runtime.updatePlayerRuneRegenValues(values)
	} else if state.Class == classDeathKnight {
		for i := 0; i < 4; i++ {
			values[playerRuneRegenStart+i] = math.Float32bits(0.1)
		}
	}
	if state.DuelArbiter != 0 {
		values[playerFieldDuelArbiter] = uint32(state.DuelArbiter)
		values[playerFieldDuelArbiter+1] = uint32(state.DuelArbiter >> 32)
	}
	if state.DuelTeam != 0 {
		values[playerFieldDuelTeam] = state.DuelTeam
	}
	if state.CharmedGUID != 0 {
		values[unitFieldCharm] = uint32(state.CharmedGUID)
		values[unitFieldCharm+1] = uint32(state.CharmedGUID >> 32)
	}
	if state.CharmerGUID != 0 {
		values[unitFieldCharmedBy] = uint32(state.CharmerGUID)
		values[unitFieldCharmedBy+1] = uint32(state.CharmerGUID >> 32)
	}
	if state.PetGUID != 0 {
		values[unitFieldSummon] = uint32(state.PetGUID)
		values[unitFieldSummon+1] = uint32(state.PetGUID >> 32)
	}
	if state.CritterGUID != 0 {
		values[unitFieldCritter] = uint32(state.CritterGUID)
		values[unitFieldCritter+1] = uint32(state.CritterGUID >> 32)
	}
	if state.SummonedByGUID != 0 {
		values[unitFieldSummonedBy] = uint32(state.SummonedByGUID)
		values[unitFieldSummonedBy+1] = uint32(state.SummonedByGUID >> 32)
	}
	for slot := 0; slot < playerQuestLogSlots; slot++ {
		entry := state.QuestLog[slot]
		base := playerQuestLogStart + slot*5
		values[base] = entry.QuestID
		values[base+1] = entry.State
		values[base+2] = uint32(entry.Counters[0]) | uint32(entry.Counters[1])<<16
		values[base+3] = uint32(entry.Counters[2]) | uint32(entry.Counters[3])<<16
		values[base+4] = entry.Timer
	}
	for i, sk := range state.Skills {
		if i >= playerMaxSkills {
			break
		}
		idx := playerSkillInfoStart + i*3
		values[idx] = uint32(sk.Skill) | uint32(sk.Step)<<16
		values[idx+1] = uint32(sk.Value) | uint32(sk.Max)<<16
		// AuraEffect::HandleAuraModSkill (SpellAuraEffects.cpp:2559-2574):
		// the bonus word packs the 30 temporary bonus low and the 98
		// talent bonus on top of the permanent bonus high (aura_skill.go).
		var temp, talent int32
		if runtime != nil {
			temp, talent = runtime.skillAuraBonus(uint32(sk.Skill))
		}
		values[idx+2] = skillBonusFieldValue(sk.Bonus, temp, talent)
	}
	equipment := strings.Fields(state.Equipment)
	for slot := 0; slot < playerVisibleItemCount; slot++ {
		base := slot * 2
		if base >= len(equipment) {
			break
		}
		itemID, err := strconv.ParseUint(equipment[base], 10, 32)
		if err != nil || itemID == 0 {
			continue
		}
		values[playerVisibleItemStart+slot*2] = uint32(itemID)
		if base+1 < len(equipment) {
			if enchant, parseErr := strconv.ParseUint(equipment[base+1], 10, 32); parseErr == nil {
				values[playerVisibleItemStart+slot*2+1] = uint32(enchant)
			}
		}
	}
	values[unitFieldHealth] = state.Health
	// UNIT_FIELD_MAXHEALTH/MAXPOWER carry the aura-folded maxima
	// (Player::UpdateMaxHealth/UpdateMaxPower); the stored fields are the
	// aura-free composition, so a create block built while health/power
	// auras are live must fold them like sendPlayerUpdate does.
	values[unitFieldMaxHealth] = maxUint32(state.MaxHealth, 1)
	for i, power := range state.Powers {
		values[unitFieldPower1+i] = power
		values[unitFieldMaxPower1+i] = state.MaxPowers[i]
	}
	if runtime != nil && runtime.player != nil && runtime.player.GUID == state.GUID {
		values[unitFieldMaxHealth] = runtime.effectiveMaxHealth()
		for i := range state.Powers {
			values[unitFieldMaxPower1+i] = runtime.effectiveMaxPower(i)
		}
	}

	// Combat & Attack speeds: the client fields carry the SCALED
	// attack time (ApplyAttackTimePercentMod writes the field,
	// Unit.cpp:10847-10864; GetAttackTime divides the modifier back
	// out), so haste rating/auras fold in via the same interval
	// computation the swing gate uses.
	attackTime := state.AttackTime
	if attackTime == 0 {
		attackTime = 2000
	}
	offhandAttackTime := state.OffhandAttackTime
	if offhandAttackTime == 0 {
		offhandAttackTime = 2000
	}
	rangedAttackTime := state.RangedAttackTime
	if rangedAttackTime == 0 {
		rangedAttackTime = 2000
	}
	if runtime != nil {
		attackTime = uint32(runtime.getHastedMeleeSpeed(time.Duration(attackTime)*time.Millisecond, false) / time.Millisecond)
		offhandAttackTime = uint32(runtime.getHastedMeleeSpeed(time.Duration(offhandAttackTime)*time.Millisecond, true) / time.Millisecond)
		rangedAttackTime = uint32(runtime.getHastedRangedSpeed(time.Duration(rangedAttackTime)*time.Millisecond) / time.Millisecond)
	}
	values[unitFieldAttackTime] = attackTime
	values[unitFieldAttackTimeOffhand] = offhandAttackTime
	values[unitFieldRangedAttackTime] = rangedAttackTime
	castSpeed := float32(1)
	attackPowerMultiplier, rangedAttackPowerMultiplier := float32(0), float32(0)
	if runtime != nil {
		castSpeed = float32(runtime.unitModCastSpeedFactor())
		attackPowerMultiplier = runtime.attackPowerAuraMultiplier() - 1
		rangedAttackPowerMultiplier = runtime.rangedAttackPowerAuraMultiplier() - 1
	}
	values[unitModCastSpeed] = math.Float32bits(castSpeed)
	// Unit::UpdateDamagePhysical (StatSystem.cpp:62-92) bakes the
	// UpdateDamageDoneMods/UpdateDamagePctDoneMods aura legs into the
	// UNIT_FIELD_MIN/MAXDAMAGE display fields. Go's state holds the weapon
	// rows only (AP lands at swing time in executeMeleeSwing, a pre-existing
	// display delta), so only the aura legs are layered on here for the
	// character sheet.
	dmgFlatMain, dmgFlatOff, dmgFlatRanged := float32(0), float32(0), float32(0)
	dmgPctMain, dmgPctOff, dmgPctRanged := float32(1), float32(0.5), float32(1)
	if runtime != nil {
		bg := context.Background()
		dmgFlatMain = float32(runtime.meleeDamageDoneFlat(bg, protocol.BaseAttack)) + float32(runtime.meleeEnchantDamageFlat(bg, protocol.BaseAttack))
		dmgFlatOff = float32(runtime.meleeDamageDoneFlat(bg, protocol.OffAttack)) + float32(runtime.meleeEnchantDamageFlat(bg, protocol.OffAttack))
		dmgFlatRanged = float32(runtime.meleeDamageDoneFlat(bg, protocol.RangedAttack)) + float32(runtime.meleeEnchantDamageFlat(bg, protocol.RangedAttack))
		dmgPctMain = float32(runtime.meleeDamageDonePctMod(bg, protocol.BaseAttack))
		// Unit::UpdateDamagePctDoneMods (Unit.cpp:9393-9396): the
		// off-hand TOTAL_PCT carries the 0.5 penalty factor.
		dmgPctOff = float32(runtime.meleeDamageDonePctMod(bg, protocol.OffAttack)) * 0.5
		dmgPctRanged = float32(runtime.meleeDamageDonePctMod(bg, protocol.RangedAttack))
	}
	applyDmgAuras := func(base, flat, pct float32) float32 { return (base + flat) * pct }
	// Second weapon-damage row added back raw after the fold
	// (StatSystem.cpp:519-530), matching playerDamageDisplayRanges.
	minDmg := applyDmgAuras(state.MinDamage-state.MinSecondDamage, dmgFlatMain, dmgPctMain) + state.MinSecondDamage
	if minDmg <= 0 {
		minDmg = 1.0
	}
	maxDmg := applyDmgAuras(state.MaxDamage-state.MaxSecondDamage, dmgFlatMain, dmgPctMain) + state.MaxSecondDamage
	if maxDmg <= minDmg {
		maxDmg = minDmg + 1.0
	}
	values[unitFieldMinDamage] = math.Float32bits(minDmg)
	values[unitFieldMaxDamage] = math.Float32bits(maxDmg)
	// Unit::UpdateDamagePhysical (StatSystem.cpp:79-88) writes all six
	// ranges through SetStatFloatValue (Object.cpp:756-762), clamping a
	// negative total at 0; the main-hand pair above keeps its 1.0 floor.
	statFloat := func(v float32) uint32 {
		if v < 0 {
			v = 0
		}
		return math.Float32bits(v)
	}
	values[unitFieldMinOffhandDamage] = statFloat(applyDmgAuras(state.MinOffhandDamage-state.MinOffhandSecondDamage, dmgFlatOff, dmgPctOff) + state.MinOffhandSecondDamage)
	values[unitFieldMaxOffhandDamage] = statFloat(applyDmgAuras(state.MaxOffhandDamage-state.MaxOffhandSecondDamage, dmgFlatOff, dmgPctOff) + state.MaxOffhandSecondDamage)
	values[unitFieldMinRangedDamage] = statFloat(applyDmgAuras(state.MinRangedDamage, dmgFlatRanged, dmgPctRanged))
	values[unitFieldMaxRangedDamage] = statFloat(applyDmgAuras(state.MaxRangedDamage, dmgFlatRanged, dmgPctRanged))
	values[unitFieldAttackPowerMultiplier] = math.Float32bits(attackPowerMultiplier)
	values[unitFieldRangedAttackPowerMultiplier] = math.Float32bits(rangedAttackPowerMultiplier)
	// Player::UpdateAttackPowerAndDamage (StatSystem.cpp:458-487) writes
	// base and mods as separate fields; the stored total conflates them,
	// so split via attackPowerFieldSplit (offline states keep the
	// item-leg-only mods).
	apBase, apMods := int32(state.AttackPower)-state.ItemAttackPower, state.ItemAttackPower
	rapBase, rapMods := int32(state.RangedAttackPower)-state.ItemRangedAttackPower, state.ItemRangedAttackPower
	if runtime != nil && runtime.player != nil && runtime.player.GUID == state.GUID {
		apBase, apMods = runtime.attackPowerFieldSplit(false)
		rapBase, rapMods = runtime.attackPowerFieldSplit(true)
	}
	values[unitFieldAttackPower] = uint32(apBase)
	values[unitFieldAttackPowerMods] = uint32(apMods)
	values[unitFieldRangedAttackPower] = uint32(rapBase)
	values[unitFieldRangedAttackPowerMods] = uint32(rapMods)

	// Base stats & Armor (displayed in character sheet)
	for i := 0; i < 5; i++ {
		statVal := state.Stats[i]
		if statVal == 0 {
			statVal = uint32(20 + int(state.Level)*2)
		}
		values[unitFieldStat0+i] = statVal
		// Unit::UpdateStatBuffMod (Unit.cpp:5094-5151) display split,
		// recomputed with the stat fold in calculatePlayerStats. The
		// fields store float server-side but go on the wire as
		// uint32(float) (Unit::BuildValuesUpdate, Unit.cpp:13866-13872).
		values[unitFieldPosStat0+i] = uint32(int32(state.PosStatMods[i]))
		values[unitFieldNegStat0+i] = uint32(int32(state.NegStatMods[i]))
	}
	armor := state.Armor
	if armor == 0 {
		armor = uint32((20 + int(state.Level)*2) * 2)
	}
	values[unitFieldResistances] = armor // Armor (resistance 0)
	for i := 1; i < 7; i++ {
		values[unitFieldResistances+i] = state.Resistances[i]
	}
	// Unit::UpdateResistanceBuffModsMod (Unit.cpp:5059-5084): the
	// buff-mod display split — PRIVATE|OWNER, so the visibility mask keeps
	// it on self updates only.
	if runtime != nil {
		modPos, modNeg := runtime.resistanceBuffModDisplay()
		for i := 0; i < 7; i++ {
			values[unitFieldResistanceBuffModsPositive+i] = uint32(int32(modPos[i]))
			values[unitFieldResistanceBuffModsNegative+i] = uint32(int32(modNeg[i]))
		}
	}

	values[unitFieldBaseHealth] = state.createHealth()
	if state.BaseMana > 0 {
		values[unitFieldBaseMana] = state.BaseMana
	} else if len(state.MaxPowers) > 0 {
		values[unitFieldBaseMana] = maxUint32(state.MaxPowers[0], 1)
	}

	// Combat ratings
	for i := 0; i < 25; i++ {
		values[playerFieldCombatRating1+i] = state.CombatRatings[i]
	}

	// Modifiers & Ratings (required by client PaperDoll formulas)
	for i := 0; i < 7; i++ {
		damageDoneMultiplier := float32(1)
		if runtime != nil {
			damageDoneMultiplier = runtime.damageDoneAuraMultiplier(uint8(i))
		}
		values[playerFieldModDamageDonePct+i] = math.Float32bits(damageDoneMultiplier)
		values[playerSpellCritPercentage1+i] = math.Float32bits(state.SpellCrit[i])
	}
	// Player::UpdateSpellDamageAndHealingBonus (StatSystem.cpp:193): the
	// character-sheet healing field is SpellBaseHealingBonusDone over
	// SPELL_SCHOOL_MASK_ALL (0x7F, raw — a NORMAL-misc 135 aura counts),
	// not the bare equipment spellpower. Offline states keep the
	// equipment-only fallback.
	if runtime != nil {
		// SetStatInt32Value (Object.cpp:764-770) clamps a negative total
		// (negative 135 healing-done auras) at 0 instead of wrapping.
		if healing := runtime.spellBaseHealingBonusDone(0x7F); healing > 0 {
			values[playerFieldModHealingDonePos] = uint32(healing)
		}
	} else {
		values[playerFieldModHealingDonePos] = state.SpellPower
	}
	for school := 1; school < 7; school++ {
		positive := state.SpellDamagePositive[school]
		if positive > 0 {
			values[playerFieldModDamageDonePos+school] = uint32(positive)
		}
		values[playerFieldModDamageDoneNeg+school] = uint32(state.SpellDamageNegative[school])
	}
	// PLAYER_FIELD_MOD_TARGET_RESISTANCE (1195): C++ stacks two legs on this
	// display-only field — Player::ApplySpellPenetrationBonus's -amount
	// (StatSystem.cpp:241) plus the live 123 full-spell-mask aura amounts
	// (targetResistanceDisplay); PLAYER_FIELD_MOD_TARGET_PHYSICAL_RESISTANCE
	// (1196) carries the live 123 armor-mask leg alone
	// (HandleModTargetResistance, SpellAuraEffects.cpp:3357-3376).
	if runtime != nil {
		penSpell, penPhysical := runtime.targetResistanceDisplay()
		if v := -int32(state.SpellPenetration) + penSpell; v != 0 {
			values[playerFieldModTargetResistance] = uint32(v)
		}
		if penPhysical != 0 {
			values[playerFieldModTargetPhysicalResistance] = uint32(penPhysical)
		}
	} else if state.SpellPenetration > 0 {
		values[playerFieldModTargetResistance] = uint32(-int32(state.SpellPenetration))
	}
	if runtime != nil {
		// Player::UpdateManaRegen (StatSystem.cpp:932-934) and the
		// HandleModPowerCost/PCT display accumulators
		// (SpellAuraEffects.cpp:4246-4269); PRIVATE|OWNER fields, kept on
		// self updates by the visibility mask like the resistance
		// buff-mod pair above.
		regenFlat, regenInterrupted := manaRegenDisplayFields(runtime, &state)
		values[unitFieldPowerRegenFlat] = math.Float32bits(regenFlat)
		values[unitFieldPowerRegenInterrupted] = math.Float32bits(regenInterrupted)
		costModifier, costMultiplier := powerCostDisplayFields(runtime)
		for school := 0; school < 7; school++ {
			values[unitFieldPowerCostModifier+school] = uint32(costModifier[school])
			values[unitFieldPowerCostMultiplier+school] = math.Float32bits(costMultiplier[school])
		}
	}
	values[playerCritPercentage] = math.Float32bits(state.MeleeCrit)
	values[playerRangedCritPercentage] = math.Float32bits(state.RangedCrit)
	values[playerOffhandCritPercentage] = math.Float32bits(state.OffhandCrit)
	values[playerBlockPercentage] = math.Float32bits(state.BlockPercentage)
	values[playerDodgePercentage] = math.Float32bits(state.DodgePercentage)
	values[playerParryPercentage] = math.Float32bits(state.ParryPercentage)

	// Free talent points & spent points
	rate := float64(1)
	if runtime != nil {
		rate = runtime.talentRate()
	}
	if points := freeTalentPoints(&state, rate); points != 0 {
		values[playerCharacterPoints1] = points
	}
	// InitPrimaryProfessions (Player.cpp:22816-22820) starts free primary
	// profession points at CONFIG_MAX_PRIMARY_TRADE_SKILL; LearnSpell
	// drops one per primary-profession first rank (Player.cpp:3527) and
	// RemoveSpell re-credits one up to the max (Player.cpp:3766). Go
	// derives the count from the learned spell list (trainers.go
	// learnedPrimaryProfessionCount), so the broadcast value tracks
	// learn/unlearn instead of staying at max; runtime is the subject
	// session, nil for offline states, which keep the max fallback.
	freeProfs := s.Config.MaxPrimaryTradeSkill
	if runtime != nil {
		if learned := uint32(runtime.learnedPrimaryProfessionCount()); learned < freeProfs {
			freeProfs -= learned
		} else {
			freeProfs = 0
		}
	}
	values[playerCharacterPoints2] = freeProfs

	mask := protocol.NewUpdateMask(len(values))
	for index, value := range values {
		// DYNAMIC fields (79/82) are forced into every block even at
		// zero (_fieldNotifyFlags = UF_FLAG_DYNAMIC, Object.cpp:76;
		// Unit.cpp:13837).
		if (value != 0 || index == unitFieldDynamicFlags || index == unitFieldNPCFlags ||
			(index == unitFieldAuraState && auraStateStored)) && playerFieldVisibleToRecipient(index, targetSelf, partyMember) {
			if err := mask.Set(index); err != nil {
				return nil, err
			}
		}
	}
	block := protocol.NewBuffer(256)
	// Players enter via AddPlayerToMap, never the template AddToMap
	// IsNewObject window (Map.cpp:676-678), so player creates are
	// always CREATE_OBJECT (Object.cpp:193).
	block.WriteU8(protocol.UpdateCreateObject)
	block.WritePackedGUID(state.GUID)
	block.WriteU8(4)
	// UPDATEFLAG_VEHICLE (0x80, Object.cpp:463-473): a player carrying
	// a vehicle kit (CreateVehicleKit sets m_updateFlag, Unit.cpp:
	// 12056) appends the vehicle id + orientation after the attack
	// target below. The kit lookup is the same-package getVehicleKit
	// (vehicle.go) — no import cycle, player_state.go already calls it.
	var vehicleKitID uint32
	hasVehicleKit := false
	if kit := s.getVehicleKit(state.Map, state.InstanceID, state.GUID); kit != nil {
		vehicleKitID = kit.VehicleID
		hasVehicleKit = true
	}
	flags := PlayerCreateUpdateFlags(targetSelf, runtime != nil && runtime.attackTarget != 0)
	if hasVehicleKit {
		flags |= 0x0080
	}
	block.WriteU16(flags)
	createInfo, createNow := runtime.movementInfoForCreate(state), time.Now()
	createSpline := runtime.createSpline(createNow)
	if createSpline != nil {
		createInfo.Flags = splineMovementFlags(createInfo.Flags)
		createInfo.X, createInfo.Y, createInfo.Z = runtime.playerSplinePosition(createNow)
	}
	writeRawMovementInfo(block, createInfo)
	// speeds is UnitMoveType order (Unit.h:262); the create-block wire
	// order (Object.cpp:337-345) is walk, run, runBack, swim, swimBack,
	// flight, flightBack, turnRate, pitchRate.
	speeds := [...]float32{2.5, 7, 4.5, 4.722222, 2.5, 3.141594, 7, 4.5, 3.14}
	if runtime != nil && runtime.player != nil && runtime.player.GUID == state.GUID {
		speeds = runtime.movementSpeeds()
		// The create block is the client's speed baseline: seed the
		// SetSpeedRate no-change gate (Unit.cpp:8827) from it so a
		// first aura recompute landing on the same speed sends no
		// FORCE packet.
		runtime.lastEffectiveSpeeds = speeds
		runtime.lastEffectiveSpeedsKnown = [9]bool{true, true, true, true, true, true, true, true, true}
	}
	for _, index := range [...]int{0, 1, 2, 3, 4, 6, 7, 5, 8} {
		block.WriteF32(speeds[index])
	}
	// Movement::PacketBuilder::WriteCreate (Object.cpp:347-349).
	if createSpline != nil {
		createSpline.writeCreate(block, createNow)
	}
	if flags&0x0004 != 0 {
		block.WritePackedGUID(runtime.attackTarget)
	}
	if flags&0x0080 != 0 {
		// Object.cpp:463-473 order: vehicle id, then orientation —
		// the trans-offset orientation when on transport, else the
		// unit orientation. Go playerState carries no trans-offset
		// orientation slot, so state.Orientation rides both legs
		// (documented residual for a transported vehicle base).
		block.WriteU32(vehicleKitID)
		block.WriteF32(state.Orientation)
	}
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index, value := range values {
		if mask.Has(index) {
			block.WriteU32(value)
		}
	}
	if targetSelf && runtime != nil && runtime.playerLoading && runtime.playerGUID == state.GUID {
		runtime.loginCreateBlock = append([]byte(nil), block.Bytes()...)
	}
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(block.Bytes())
	return updates.BuildPacket(s.compressionLevel())
}

func playerFieldPublic(index int) bool {
	switch {
	case index >= 0 && index <= 4:
		return true
	case index >= 6 && index <= 9:
		return true
	case index >= 12 && index <= 39:
		return true
	case index >= 54 && index <= 63:
		return true
	case index >= 65 && index <= 69:
		return true
	case index >= 74 && index <= 76:
		return true
	case index == 79 || index == 80 || index == 81 || index == 82 || index == 83:
		// 79 (UNIT_DYNAMIC_FLAGS) and 82 (UNIT_NPC_FLAGS) are DYNAMIC,
		// not PUBLIC, in UpdateFields.h — but C++ sends DYNAMIC fields
		// to every viewer in every values update (Object.cpp:481-498
		// _fieldNotifyFlags leg), so they are public here, matching the
		// creature broadcast.
		return true
	case index == 120 || index == 122:
		return true
	case index == 146:
		return true
	case index >= 148 && index <= 157:
		return true
	case index >= playerVisibleItemStart && index <= playerVisibleItemStart+playerVisibleItemCount*2+1:
		return true
	}
	return false
}

func playerFieldPartyMember(index int) bool {
	return index >= playerQuestLogStart && index < playerQuestLogStart+playerQuestLogSlots*5 && (index-playerQuestLogStart)%5 == 0
}

var playerFieldSourceVisibleToSelf = [...]uint32{
	0xFFFFFFDF, 0xFFFFFFFF, 0xFFFF9FFF, 0xFFFFFFFF, 0xBFF7FFFF, 0xEF7BDEF7, 0x7BDEF7BD, 0xDEF7BDEF,
	0xFFBDEF7B, 0xFFFFFFFF, 0xFFFFFFF7, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF,
	0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF,
	0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF,
	0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF, 0xFFFFFFFF,
	0xFFFFFFFF, 0x00003FFF,
}

func playerFieldVisibleToRecipient(index int, targetSelf, partyMember bool) bool {
	if targetSelf {
		return index >= 0 && index < playerValuesCount && (playerFieldSourceVisibleToSelf[index/32]&(uint32(1)<<uint(index%32)) != 0 || playerFieldPartyMember(index))
	}
	return playerFieldPublic(index) || partyMember && playerFieldPartyMember(index)
}

func IsPlayerFieldVisibleToRecipient(index int, targetSelf, partyMember bool) bool {
	return playerFieldVisibleToRecipient(index, targetSelf, partyMember)
}

func IsPlayerFieldPublic(index int) bool {
	return playerFieldPublic(index)
}

func PlayerCreateUpdateFlags(targetSelf, hasVictim bool) uint16 {
	flags := uint16(0x0060)
	if targetSelf {
		flags |= 0x0001
	}
	if hasVictim {
		flags |= 0x0004
	}
	return flags
}

func (s *Server) buildNearbyPlayerUpdates(observer *session) (*protocol.Packet, int) {
	packet, count, _ := s.buildNearbyPlayerUpdatesWithCreated(observer)
	return packet, count
}

func (s *Server) buildNearbyPlayerUpdatesWithCreated(observer *session) (*protocol.Packet, int, []uint64) {
	if s == nil || observer == nil || observer.player == nil || observer.player.GUID == 0 || s.visibilityRangeForMap(observer.player.Map) <= 0 {
		return nil, 0, nil
	}
	return s.buildNearbyPlayerUpdatesWithCreatedFromCenter(observer, *observer.player, true)
}

// buildNearbyPlayerUpdatesWithCreatedFrom is the viewpoint variant of
// buildNearbyPlayerUpdatesWithCreated: the recipient pointer and the
// distance filter read the viewpoint's coords, so a possessing player's
// stream centers on the possessed creature. The recipient's faction leg
// reads Race only, and canSeePlayer reads map/flags only, so the viewpoint
// copy changes nothing but the center. The passed center always wins
// here: explicit-center streams (target re-streams, possess streams) must
// not be re-centered on the resolved seer, whose motion coords can lag
// the stream destination.
func (s *Server) buildNearbyPlayerUpdatesWithCreatedFrom(observer *session, viewpoint playerState) (*protocol.Packet, int, []uint64) {
	return s.buildNearbyPlayerUpdatesWithCreatedFromCenter(observer, viewpoint, false)
}

// buildNearbyPlayerUpdatesWithCreatedFromCenter is the shared sweep body:
// with seerCenter (the plain login/refresh variant only) the distance
// filter re-centers on the observer's resolved seer instead of the passed
// coords, so a viewpoint-near/body-far player is a candidate and a
// viewpoint-far one prunes like a body-far one.
func (s *Server) buildNearbyPlayerUpdatesWithCreatedFromCenter(observer *session, viewpoint playerState, seerCenter bool) (*protocol.Packet, int, []uint64) {
	if s == nil || observer == nil || observer.player == nil || observer.player.GUID == 0 || s.visibilityRangeForMap(observer.player.Map) <= 0 {
		return nil, 0, nil
	}
	state := viewpoint
	observerGUID := observer.player.GUID
	observerFarsight := observer.player.SeerGUID
	distance := s.visibilityRangeForMap(state.Map)
	updates := protocol.NewUpdateData()
	count := 0
	created := make([]uint64, 0)
	candidates := make(map[uint64]playerState)
	partyMembers := make(map[uint64]bool)
	runtimeSessions := make(map[uint64]*session)
	s.sessionsMu.RLock()
	for sess := range s.sessions {
		if sess == nil || sess == observer || !sess.worldReady.Load() || sess.player == nil || sess.player.GUID == state.GUID || sess.player.Map != state.Map || sess.player.InstanceID != state.InstanceID {
			continue
		}
		if !canSeePlayer(observer, sess) {
			continue
		}
		candidates[sess.player.GUID] = *sess.player
		partyMembers[sess.player.GUID] = observer.groupID != 0 && observer.groupID == sess.groupID
		runtimeSessions[sess.player.GUID] = sess
	}
	s.sessionsMu.RUnlock()
	// Seer distance leg (CanSeeOrDetect GetViewpoint leg, Object.cpp:1618,
	// as on the creature-create helper): with seerCenter the sweep centers
	// on the observer's viewpoint, not its body — UpdateVisibilityForPlayer
	// visits around m_seer (Player.cpp:22794-22799). Unresolvable
	// viewpoints fail open to the passed coords (the observer body for
	// the plain variant). Resolved after sessionsMu drops: the lookup
	// takes motionMu, objectsMu, and sessionsMu itself.
	cx, cy := state.X, state.Y
	if seerCenter {
		if vx, vy, _, ok := s.seerDeliveryPosition(state.Map, state.InstanceID, observerGUID, observerFarsight); ok {
			cx, cy = vx, vy
		}
	}
	for guid, targetState := range candidates {
		if math.Hypot(float64(targetState.X-cx), float64(targetState.Y-cy)) > distance {
			delete(candidates, guid)
			delete(partyMembers, guid)
			delete(runtimeSessions, guid)
		}
	}
	observer.visiblePlayersMu.Lock()
	defer observer.visiblePlayersMu.Unlock()
	if observer.visiblePlayers == nil {
		observer.visiblePlayers = make(map[uint64]struct{})
	}
	for guid := range observer.visiblePlayers {
		if _, ok := candidates[guid]; !ok {
			updates.AddOutOfRangeGUID(guid)
			delete(observer.visiblePlayers, guid)
			count++
		}
	}
	for guid, targetState := range candidates {
		if _, ok := observer.visiblePlayers[guid]; ok {
			continue
		}
		packet, packetErr := s.buildPlayerUpdateForRecipient(targetState, false, partyMembers[guid], runtimeSessions[guid], &state)
		if packetErr != nil || packet == nil {
			continue
		}
		var body []byte
		var err error
		if packet.Opcode == uint16(protocol.OpcodeSMSG_UPDATE_OBJECT) {
			body = packet.Payload.Bytes()
		} else {
			body, err = protocol.DecompressUpdatePayload(packet.Payload.Bytes())
		}
		if err != nil || len(body) < 4 {
			continue
		}
		reader := protocol.NewReader(body)
		blockCount, err := reader.ReadU32()
		if err != nil || blockCount == 0 {
			continue
		}
		block, err := reader.Read(reader.Remaining())
		if err != nil {
			continue
		}
		updates.AddUpdateBlock(block)
		observer.visiblePlayers[guid] = struct{}{}
		created = append(created, guid)
		count++
	}
	if count == 0 || !updates.HasData() {
		return nil, 0, created
	}
	packet, err := updates.BuildPacket(s.compressionLevel())
	if err != nil {
		return nil, 0, created
	}
	return packet, count, created
}

func (s *Server) refreshPlayerVisibility() {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	observers := make([]*session, 0, len(s.sessions))
	for observer := range s.sessions {
		if observer != nil && observer.authed && observer.worldReady.Load() && observer.player != nil {
			observers = append(observers, observer)
		}
	}
	s.sessionsMu.RUnlock()
	for _, observer := range observers {
		packet, _, created := s.buildNearbyPlayerUpdatesWithCreated(observer)
		if packet != nil {
			_ = observer.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
		observer.sendVisiblePlayerAuras(created)
	}
}

func (s *session) markVisiblePlayers(guids []uint64) {
	if s == nil || len(guids) == 0 {
		return
	}
	s.visiblePlayersMu.Lock()
	if s.visiblePlayers == nil {
		s.visiblePlayers = make(map[uint64]struct{})
	}
	for _, guid := range guids {
		if guid != 0 && guid != s.playerGUID {
			s.visiblePlayers[guid] = struct{}{}
		}
	}
	s.visiblePlayersMu.Unlock()
}

func (s *session) removeVisiblePlayers(guids []uint64) {
	if s == nil || len(guids) == 0 {
		return
	}
	s.visiblePlayersMu.Lock()
	for _, guid := range guids {
		delete(s.visiblePlayers, guid)
	}
	s.visiblePlayersMu.Unlock()
}

type playerCreateTarget struct {
	sess        *session
	guid        uint64
	farsight    uint64
	partyMember bool
	recipient   playerState
}

func (s *Server) broadcastPlayerCreate(state playerState, source *session) {
	if s == nil || source == nil || s.visibilityRangeForMap(state.Map) <= 0 {
		return
	}
	distance := s.visibilityRangeForMap(state.Map)
	s.sessionsMu.RLock()
	targets := make([]playerCreateTarget, 0, len(s.sessions))
	for target := range s.sessions {
		if target == source || !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != state.Map || target.player.InstanceID != state.InstanceID {
			continue
		}
		if !canSeePlayer(target, source) {
			continue
		}
		target.visiblePlayersMu.Lock()
		_, visible := target.visiblePlayers[state.GUID]
		target.visiblePlayersMu.Unlock()
		if visible {
			continue
		}
		targets = append(targets, playerCreateTarget{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, partyMember: target.groupID != 0 && target.groupID == source.groupID, recipient: *target.player})
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		if source.player == nil || target.sess.player == nil {
			continue
		}
		// Seer distance leg (CanSeeOrDetect GetViewpoint leg,
		// Object.cpp:1618, as on the creature-create helper): a bound
		// observer receives the create when the viewpoint sits near the
		// new player, not only when the observer's body does.
		// Unresolvable viewpoints fail open to the body coords, preserving
		// the old gate exactly. Resolved after sessionsMu drops: the
		// lookup takes motionMu, objectsMu, and sessionsMu itself.
		rx, ry := target.recipient.X, target.recipient.Y
		if vx, vy, _, ok := s.seerDeliveryPosition(state.Map, state.InstanceID, target.guid, target.farsight); ok {
			rx, ry = vx, vy
		}
		if math.Hypot(float64(rx-state.X), float64(ry-state.Y)) > distance {
			continue
		}
		packet, err := s.buildPlayerUpdateForRecipient(state, false, target.partyMember, source, &target.recipient)
		if err != nil || packet == nil {
			continue
		}
		target.sess.visiblePlayersMu.Lock()
		if target.sess.visiblePlayers == nil {
			target.sess.visiblePlayers = make(map[uint64]struct{})
		}
		if _, ok := target.sess.visiblePlayers[state.GUID]; ok {
			target.sess.visiblePlayersMu.Unlock()
			continue
		}
		target.sess.visiblePlayers[state.GUID] = struct{}{}
		target.sess.visiblePlayersMu.Unlock()
		_ = target.sess.write(packet.Opcode, packet.Payload.Bytes(), true)
		target.sess.sendAurasForTarget(state.GUID, source)
	}
}

// visibilityRangeForMap is the Map::GetVisibilityRange twin
// (Map.cpp:311/3823/4326): the seer's map picks the range — continents
// use Visibility.Distance.Continents, InstanceMaps (DBC InstanceType 1/2)
// Visibility.Distance.Instances, BattlegroundMaps (InstanceType 3/4)
// Visibility.Distance.BGArenas. Defaults mirror the C++ defaults
// (100/170/533); an unresolvable map entry falls back to continents.
// compressionLevel is the CONFIG_COMPRESSION read in
// UpdateData::Compress (UpdateData.cpp:56): the worldserver
// "Compression" level (World.cpp:659-663, default 1) for compressed
// update packets. Zero (no server/config) clamps to 1 in
// protocol.buildUpdatePacket, matching the C++ out-of-range reset.
func (s *Server) compressionLevel() int {
	if s == nil {
		return 0
	}
	return s.Config.Compression
}

func (s *session) compressionLevel() int {
	if s == nil || s.server == nil {
		return 0
	}
	return s.server.Config.Compression
}

func (s *Server) visibilityRangeForMap(mapID uint32) float64 {
	if s == nil {
		return 0
	}
	// Zero config (unloaded/test servers) falls back to the C++ defaults
	// so a 0 radius never silently blocks the whole fan-out.
	// World::LoadConfigSettings clamps each configured distance to
	// [45*RateCreatureAggro, MAX_VISIBILITY_DISTANCE] (World.cpp:
	// 1250-1288); the zero-config default leg above stays inside it.
	rangeOr := func(v, def float64) float64 {
		if v <= 0 {
			v = def
		}
		aggroRate := s.Config.RateCreatureAggro
		if aggroRate <= 0 {
			aggroRate = 1
		}
		if min := 45 * aggroRate; v < min {
			v = min
		}
		if v > maxVisibilityDistance {
			v = maxVisibilityDistance
		}
		// Map::m_VisibleDistance is a float (Map.cpp:311): the
		// configured range rounds through float32.
		return float64(float32(v))
	}
	if s.Data != nil {
		if entry, found, err := s.Data.Map(mapID); err == nil && found {
			switch entry.InstanceType {
			case 1, 2:
				return rangeOr(s.Config.VisibilityDistanceInstances, 170)
			case 3, 4:
				return rangeOr(s.Config.VisibilityDistanceBGArenas, 533)
			}
		}
	}
	return rangeOr(s.Config.VisibilityDistanceContinents, 100)
}

// gridActivationRange is the active-object leg of
// WorldObject::GetGridActivationRange (Object.cpp:1518-1532): an
// active object (every player, active creatures/GOs) activates cells
// out to the map visibility range. The cinematic max(170, map) leg
// has no Go CinematicMgr twin and stays out; the inactive-creature
// m_SightDistance leg rides farVisitCenters (Map.cpp:820-855).
func (s *Server) gridActivationRange(mapID uint32) float64 {
	return s.visibilityRangeForMap(mapID)
}

func canSeePlayer(observer, target *session) bool {
	if observer == nil || target == nil || observer.player == nil || target.player == nil {
		return false
	}
	// this == obj (Object.cpp:1575) precedes every other leg.
	if observer == target {
		return true
	}
	// IsNeverVisible (Player.cpp:22560-22568; Object.cpp:1578):
	// a logging-out or still-loading target is never visible —
	// CanSeeOrDetect rejects it before the phase/GM/ghost legs.
	// The !IsInWorld base arm rides the worldReady gate on the
	// session lookups feeding this check.
	if target.loggingOut || target.playerLoading {
		return false
	}
	if observer.player.Map != target.player.Map || observer.player.InstanceID != target.player.InstanceID {
		return false
	}
	// CanNeverSee phase leg (Object.cpp:1659-1662): CanSeeOrDetect
	// rejects disjoint phases before IsAlwaysVisibleFor, so no group
	// or farsight exception overrides it; GM observers carry
	// PHASEMASK_ANYWHERE via currentPlayerPhaseMask and pass.
	if observer.currentPlayerPhaseMask()&target.currentPlayerPhaseMask() == 0 {
		return false
	}
	// GM leg (Object.cpp:1622-1630): a GM-mode seer (nonzero
	// gmVisibilityDetect, Player::SetGameMaster) sees a
	// normally-visible target outright, skipping the ghost and
	// detect legs; a GM-invisible target (value = its account
	// security, Player::SetGMVisible) is visible only to a seer
	// whose detect level reaches it — a GM account not in GM mode
	// has detect SEC_PLAYER and does not see it.
	if decided, visible := gmLegVerdict(observer.gmVisibilityDetect, playerTargetGMValue(target)); decided {
		return visible
	}
	detect := observer.canDetectInvisibilityOfPlayer(target) && observer.canDetectStealthOf(target)
	observerGhost := observer.player.PlayerFlags&playerFlagGhost != 0
	targetGhost := target.player.PlayerFlags&playerFlagGhost != 0
	// Ghost leg (Object.cpp:1632-1647, spell-gate ghostLegVerdict twin):
	// the seer's detect bits are its own ghost bits (SPELL_AURA_GHOST
	// sets both sides to GHOST, SpellAuraEffects.cpp:1567-1568), so
	// same-side pairs (alive/alive, ghost/ghost) overlap and pass on
	// the detect sums alone, while exactly-one-ghost pairs fall to the
	// team+group gate below. The old observer-ghost short-circuit let
	// ghosts see every alive target; C++ gates a ghost seer against an
	// alive target exactly like an alive seer against a ghost target.
	if observerGhost == targetGhost {
		return detect
	}
	srv := observer.server
	if srv == nil {
		srv = target.server
	}
	// Corpse-visibility leg (Object.cpp:1584-1601, distanceCheck
	// block): a ghost seer with a corpse within sight range of both
	// itself and the target bypasses the ghost leg. The triple-& guard
	// in C++ skips the check for ghost-ghost pairs, which already pass
	// above, so only the ghost-seer/alive-target pair reaches this arm.
	// The sight-range skip C++ pairs with it (corpseCheck) is NOT
	// ported: Go's caller distance gate is the grid-visitation
	// equivalent, and dropping it would send far players.
	if observerGhost && observer.player.hasCorpse && srv != nil {
		sightRange := srv.visibilityRangeForMap(observer.player.Map)
		if sightRange > 0 &&
			math.Hypot(float64(observer.player.corpseX-observer.player.X), float64(observer.player.corpseY-observer.player.Y)) <= sightRange &&
			math.Hypot(float64(observer.player.corpseX-target.player.X), float64(observer.player.corpseY-target.player.Y)) <= sightRange {
			return detect
		}
	}
	if teamForRace(observer.player.Race) != teamForRace(target.player.Race) {
		return false
	}
	// Ghost-branch group arm (Object.cpp:1638-1641): the team read
	// above plus IsGroupVisibleFor (Player.cpp:2525-2534, the
	// Visibility.GroupMode switch, default same-raid).
	return srv.isGroupVisibleFor(observer, target) && detect
}

func playerFieldBytesValue(state playerState) uint32 {
	value := state.PlayerFieldBytes &^ 0x00FF0100
	if state.GrantableLevels > 0 {
		value |= 0x00000100
	}
	value |= (state.ActionBars & 0xFF) << 16
	return value
}

func (s *Server) raceFaction(race uint8) uint32 {
	if s.Data != nil {
		if value, found, err := s.Data.Race(uint32(race)); err == nil && found {
			return value.FactionID
		}
	}
	return 0
}

// buildPlayerValuesBlock assembles an UPDATETYPE_VALUES block (packed GUID,
// update mask, changed values) the way Object::_BuildValuesUpdate does for
// in-place field changes such as quest log slots.
func buildPlayerValuesBlock(guid uint64, fields map[int]uint32) []byte {
	values := make([]uint32, playerValuesCount)
	mask := protocol.NewUpdateMask(playerValuesCount)
	for index, value := range fields {
		if index < 0 || index >= playerValuesCount {
			continue
		}
		values[index] = value
		if err := mask.Set(index); err != nil {
			continue
		}
	}
	block := protocol.NewBuffer(64 + len(fields)*4)
	block.WriteU8(protocol.UpdateValues)
	block.WritePackedGUID(guid)
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index := 0; index < playerValuesCount; index++ {
		if mask.Has(index) {
			block.WriteU32(values[index])
		}
	}
	return block.Bytes()
}

func (s *Server) buildPlayerValuesUpdate(guid uint64, fields map[int]uint32) (*protocol.Packet, error) {
	// UNIT_FLAG_PET_IN_COMBAT derives at build time
	// (controlledMinionInCombat, the UpdatePetCombatState scan): fold
	// it over any stored flag word so mount/regen/Lua flag broadcasts
	// cannot clear the bit while a controlled minion is in combat,
	// nor keep a stale one after it leaves. The create block
	// (buildPlayerUpdate) and sendPlayerUpdate already fold; this is
	// the choke point every other values path rides.
	if stored, ok := fields[unitFieldFlags]; ok && s != nil {
		if sess := s.findSessionByGUID(guid); sess != nil && sess.player != nil {
			inCombat, ok := s.controlledMinionInCombatTry(sess.player.Map, sess.player.InstanceID, guid)
			folded := stored
			if ok {
				folded = foldPetInCombatFlag(stored, inCombat)
			}
			if folded != stored {
				copied := make(map[int]uint32, len(fields))
				for index, value := range fields {
					copied[index] = value
				}
				copied[unitFieldFlags] = folded
				fields = copied
			}
		}
	}
	block := buildPlayerValuesBlock(guid, fields)
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(block)
	return updates.BuildPacket(s.compressionLevel())
}

func (s *Server) buildPlayerValuesUpdateForTarget(guid uint64, fields map[int]uint32, targetSelf bool) (*protocol.Packet, error) {
	return s.buildPlayerValuesUpdateForRecipient(guid, fields, targetSelf, false, nil, nil)
}

func (s *Server) buildPlayerValuesUpdateForRecipient(guid uint64, fields map[int]uint32, targetSelf, partyMember bool, source, recipient *playerState) (*protocol.Packet, error) {
	if targetSelf {
		// Unit::BuildValuesUpdate self leg (Unit.cpp:13818-13825):
		// visibleFlag is PUBLIC|PRIVATE for self — OWNER-only and
		// NONE rows stay excluded even in the self block.
		visible := make(map[int]uint32, len(fields))
		for index, value := range fields {
			if playerFieldVisibleToRecipient(index, true, partyMember) {
				visible[index] = value
			}
		}
		if len(visible) == 0 {
			return nil, nil
		}
		fields = visible
	} else {
		public := make(map[int]uint32, len(fields))
		for index, value := range fields {
			if playerFieldVisibleToRecipient(index, false, partyMember) {
				public[index] = value
			}
		}
		if len(public) == 0 {
			return nil, nil
		}
		fields = public
		if source != nil && recipient != nil {
			bytes2, hasBytes2 := fields[unitFieldBytes2]
			_, hasFaction := fields[unitFieldFaction]
			if hasBytes2 || hasFaction {
				if !hasBytes2 {
					bytes2 = uint32(source.SheathState) | uint32(source.PVPFlags)<<8
				}
				if adjustedBytes2, faction, override := s.resolvePlayerGroupFactionFields(*source, *recipient, bytes2, partyMember, false); override {
					if hasBytes2 {
						fields[unitFieldBytes2] = adjustedBytes2
					}
					if hasFaction {
						fields[unitFieldFaction] = faction
					}
				}
			}
		}
	}
	return s.buildPlayerValuesUpdate(guid, fields)
}

func (s *Server) resolvePlayerGroupFactionFields(source, recipient playerState, bytes2 uint32, partyMember, targetSelf bool) (uint32, uint32, bool) {
	if s == nil || s.Data == nil || !s.Config.AllowTwoSideInteractionGroup || !partyMember || targetSelf || source.GUID == recipient.GUID {
		return bytes2, 0, false
	}
	sourceTemplate, sourceFound, sourceErr := s.Data.FactionTemplate(s.raceFaction(source.Race))
	recipientTemplate, recipientFound, recipientErr := s.Data.FactionTemplate(s.raceFaction(recipient.Race))
	if sourceErr != nil || recipientErr != nil || !sourceFound || !recipientFound {
		return bytes2, 0, false
	}
	return ResolvePlayerGroupFactionFields(bytes2, sourceTemplate, recipientTemplate, true, true, false)
}

func ResolvePlayerGroupFactionFields(bytes2 uint32, source, recipient wotlk.FactionTemplate, enabled, sameRaid, targetSelf bool) (uint32, uint32, bool) {
	if !enabled || !sameRaid || targetSelf || factionTemplateFriendly(source, recipient) {
		return bytes2, 0, false
	}
	return bytes2 & (unitByte2FlagSanctuary << 8), recipient.ID, true
}

func factionTemplateFriendly(source, target wotlk.FactionTemplate) bool {
	if target.Faction != 0 {
		for _, enemy := range source.Enemies {
			if enemy == target.Faction {
				return false
			}
		}
		for _, friend := range source.Friends {
			if friend == target.Faction {
				return true
			}
		}
	}
	return source.FriendGroup&target.FactionGroup != 0 || source.FactionGroup&target.FriendGroup != 0
}

func (s *Server) broadcastPlayerValuesUpdateFromSession(source *session, fields map[int]uint32) {
	if s == nil || source == nil || source.player == nil || s.visibilityRangeForMap(source.player.Map) <= 0 {
		return
	}
	state := *source.player
	distance := s.visibilityRangeForMap(state.Map)
	s.sessionsMu.RLock()
	targets := make([]playerCreateTarget, 0, len(s.sessions))
	for target := range s.sessions {
		if target == source || !target.authed || !target.worldReady.Load() || target.player == nil || target.player.Map != state.Map || target.player.InstanceID != state.InstanceID || !canSeePlayer(target, source) {
			continue
		}
		target.visiblePlayersMu.Lock()
		_, visible := target.visiblePlayers[state.GUID]
		target.visiblePlayersMu.Unlock()
		if !visible {
			continue
		}
		targets = append(targets, playerCreateTarget{sess: target, guid: target.player.GUID, farsight: target.player.SeerGUID, partyMember: source.groupID != 0 && source.groupID == target.groupID, recipient: *target.player})
	}
	s.sessionsMu.RUnlock()
	for _, target := range targets {
		if target.sess.player == nil {
			continue
		}
		// Seer distance leg, same center as the create helper above:
		// values must follow the create's gate, or a viewpoint-created
		// player would never receive values (body gate) and a
		// body-created one would keep receiving them after its viewpoint
		// walked away. Unresolvable viewpoints fail open to body coords.
		rx, ry := target.recipient.X, target.recipient.Y
		if vx, vy, _, ok := s.seerDeliveryPosition(state.Map, state.InstanceID, target.guid, target.farsight); ok {
			rx, ry = vx, vy
		}
		if math.Hypot(float64(rx-state.X), float64(ry-state.Y)) > distance {
			continue
		}
		viewerFields := fields
		if flags, hasFlags := fields[unitFieldFlags]; hasFlags && flags&unitFlagNotSelectable != 0 && sessionIsGameMasterOn(target.sess) {
			// UNIT_FIELD_FLAGS arm (Unit.cpp:13873-13880): strip
			// NOT_SELECTABLE for GM-mode viewers.
			viewerFields = make(map[int]uint32, len(fields))
			for index, value := range fields {
				viewerFields[index] = value
			}
			viewerFields[unitFieldFlags] = flags &^ unitFlagNotSelectable
		}
		if dynFlags, hasDyn := fields[unitFieldDynamicFlags]; hasDyn && dynFlags&(unitDynFlagTrackUnit|unitDynFlagTapped|unitDynFlagTappedByPlayer) != 0 {
			// UNIT_DYNAMIC_FLAGS arm (Unit.cpp:13910-13929): tapped
			// bits strip unconditionally for players; TRACK_UNIT
			// only reaches the stalked aura's caster.
			adjusted := dynFlags &^ (unitDynFlagTapped | unitDynFlagTappedByPlayer)
			if !source.hasAuraTypeWithCaster(spellAuraModStalked, target.guid) {
				adjusted &^= unitDynFlagTrackUnit
			}
			if adjusted != dynFlags {
				copied := make(map[int]uint32, len(viewerFields))
				for index, value := range viewerFields {
					copied[index] = value
				}
				viewerFields = copied
				viewerFields[unitFieldDynamicFlags] = adjusted
			}
		}
		if _, hasAuraState := fields[unitFieldAuraState]; hasAuraState {
			// UNIT_FIELD_AURASTATE is rebuilt per viewer
			// (Unit::BuildAuraStateUpdateForTarget, Unit.cpp:5935): the
			// shared map carries the self view, other viewers only get
			// the per-caster bits for auras they cast.
			copied := make(map[int]uint32, len(viewerFields))
			for index, value := range viewerFields {
				copied[index] = value
			}
			viewerFields = copied
			viewerFields[unitFieldAuraState] = source.buildAuraStateUpdateForTarget(target.guid)
		}
		packet, err := s.buildPlayerValuesUpdateForRecipient(state.GUID, viewerFields, false, target.partyMember, &state, &target.recipient)
		if err == nil && packet != nil {
			_ = target.sess.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
	}
}

// sendPlayerQuestLogUpdate pushes one quest log slot (or its clearing) to
// the owning client via a values update, mirroring SetQuestSlot + the
// resulting _BuildValuesUpdate on accept/abandon.
func (s *session) sendPlayerQuestLogUpdate(slot int) {
	if s.player == nil || slot < 0 || slot >= playerQuestLogSlots {
		return
	}
	base := playerQuestLogStart + slot*5
	entry := s.player.QuestLog[slot]
	fields := map[int]uint32{
		base:     entry.QuestID,
		base + 1: entry.State,
		base + 2: uint32(entry.Counters[0]) | uint32(entry.Counters[1])<<16,
		base + 3: uint32(entry.Counters[2]) | uint32(entry.Counters[3])<<16,
		base + 4: entry.Timer,
	}
	packet, err := s.server.buildPlayerValuesUpdate(s.playerGUID, fields)
	if err != nil {
		s.debug("quest log values update build failed", "account", s.accountName, "error", err)
		return
	}
	_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
	s.server.broadcastPlayerValuesUpdateFromSession(s, fields)
}

// sendPlayerMountUpdate pushes UNIT_FIELD_MOUNTDISPLAYID as a values update.
// C++ IsMounted() is flag-only (Unit.h:932): the flag follows the mounted
// aura — and a taxi flight, whose SendDoFlight runs Unit::Mount
// (TaxiHandler.cpp:115-125) with no mounted aura behind it. A bare
// .modify-mount/Lua/SmartAI display also sets it (Unit::Mount sets the
// flag whenever it writes the display); every dismount path zeroes the
// display before calling, so the flag cannot stick.
func (s *session) sendPlayerMountUpdate() {
	if s.player == nil {
		return
	}
	flags := s.player.UnitFlags
	if s.hasAuraType(spellAuraMounted) || s.isTaxiMounted() || s.player.MountDisplayID != 0 {
		flags |= unitFlagMount
	} else {
		flags &^= unitFlagMount
	}
	s.player.UnitFlags = flags
	packet, err := s.server.buildPlayerValuesUpdate(s.playerGUID, map[int]uint32{unitFieldFlags: flags, unitFieldMountDisplayID: s.player.MountDisplayID})
	if err != nil {
		return
	}
	_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
	if s.server != nil {
		s.server.broadcastPlayerValuesUpdateFromSession(s, map[int]uint32{unitFieldFlags: flags, unitFieldMountDisplayID: s.player.MountDisplayID})
	}
	s.sendPlayerCollisionHeight()
}

// sendPlayerUnitFlagsUpdate pushes UNIT_FIELD_FLAGS + UNIT_FIELD_FLAGS_2 as a
// values update — the Go side of Unit::SetFlag/RemoveFlag's client update for
// flag flips that don't go through the other flag writers (disarm auras).
func (s *session) sendPlayerUnitFlagsUpdate() {
	if s == nil || s.player == nil {
		return
	}
	packet, err := s.server.buildPlayerValuesUpdate(s.playerGUID, map[int]uint32{
		unitFieldFlags:  s.player.UnitFlags,
		unitFieldFlags2: unitFlag2RegeneratePower | s.player.UnitFlags2,
	})
	if err != nil {
		return
	}
	_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
	if s.server != nil {
		s.server.broadcastPlayerValuesUpdateFromSession(s, map[int]uint32{unitFieldFlags: s.player.UnitFlags, unitFieldFlags2: unitFlag2RegeneratePower | s.player.UnitFlags2})
	}
}

func (s *session) sendPlayerCollisionHeight() {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	// Unit::GetCollisionHeight (Unit.cpp:14122-14146): the client's
	// collision-height packet carries the scale-modulated height —
	// scaleMod = GetObjectScale() (auraObjectScale), not the raw model
	// height, over the NATIVE display (UNIT_FIELD_NATIVEDISPLAYID,
	// playerLuaNativeDisplayID — a Lua SetNativeDisplayId override
	// counts, not just the race display). A player under a growth/shrink
	// aura mounts with the scaled height. Mounted is IsMounted
	// (UNIT_FLAG_MOUNT, Unit.h:932) via the isPlayerMounted split-state
	// proxy.
	height, found, err := s.server.Data.CollisionHeight(s.player.MountDisplayID, playerLuaNativeDisplayID(s, s.player), s.isPlayerMounted(), s.auraObjectScale())
	if err != nil || !found {
		return
	}
	packet := protocol.NewBuffer(packedGUIDSize(s.playerGUID) + 8)
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU32(uint32(time.Now().Unix()))
	packet.WriteF32(height)
	_ = s.write(uint16(protocol.OpcodeSMSG_MOVE_SET_COLLISION_HGT), packet.Bytes(), true)
}

func (s *session) sendPlayerDismount() {
	if s == nil || s.player == nil {
		return
	}
	packet := protocol.NewBuffer(packedGUIDSize(s.playerGUID))
	packet.WritePackedGUID(s.playerGUID)
	_ = s.write(uint16(protocol.OpcodeSMSG_DISMOUNT), packet.Bytes(), true)
	if s.server != nil {
		s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_DISMOUNT), packet.Bytes())
	}
}

// currentPlayer returns the live player state for timer callbacks.
func (s *session) currentPlayer() *playerState {
	return s.player
}

// sendPlayerMoneyUpdate pushes PLAYER_FIELD_COINAGE as a values update.
func (s *session) sendPlayerMoneyUpdate() {
	if s.player == nil {
		return
	}
	packet, err := s.server.buildPlayerValuesUpdate(s.playerGUID, map[int]uint32{unitFieldCoinage: s.player.Money})
	if err != nil {
		return
	}
	_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
}

func buildItemCreateBlock(fullGUID uint64, itemEntry, count uint32, ownerGUID uint64) []byte {
	return buildItemCreateBlockForLocation(fullGUID, itemEntry, count, ownerGUID, ownerGUID, 0, nil)
}

func buildItemCreateBlockWithContents(fullGUID uint64, itemEntry, count uint32, ownerGUID uint64, containerSlots uint32, contents map[uint32]uint64) []byte {
	return buildItemCreateBlockForLocation(fullGUID, itemEntry, count, ownerGUID, ownerGUID, containerSlots, contents)
}

func buildItemCreateBlockForLocation(fullGUID uint64, itemEntry, count uint32, ownerGUID, containedGUID uint64, containerSlots uint32, contents map[uint32]uint64) []byte {
	return buildItemCreateBlockForLocationWithDurability(fullGUID, itemEntry, count, ownerGUID, containedGUID, containerSlots, contents, 0, 0)
}

type itemUpdateState struct {
	Duration         uint32
	SpellCharges     [5]uint32
	Flags            uint32
	CreatorGUID      uint64
	GiftCreatorGUID  uint64
	Enchantments     [36]uint32
	PropertySeed     uint32
	RandomPropertyID uint32
	Durability       uint32
	MaxDurability    uint32
	DurabilityLoaded bool
	CreatePlayedTime uint32
}

func parseItemSpellCharges(raw string, defaults [5]int32) [5]uint32 {
	var charges [5]uint32
	for i, value := range defaults {
		charges[i] = uint32(value)
	}
	fields := strings.Fields(raw)
	if len(fields) != len(charges) {
		return charges
	}
	for i, field := range fields {
		if value, err := strconv.ParseInt(field, 10, 32); err == nil {
			charges[i] = uint32(int32(value))
		}
	}
	return charges
}

func buildItemCreateBlockForLocationWithDurability(fullGUID uint64, itemEntry, count uint32, ownerGUID, containedGUID uint64, containerSlots uint32, contents map[uint32]uint64, curDurability, maxDurability uint32) []byte {
	return buildItemCreateBlockForLocationWithState(fullGUID, itemEntry, count, ownerGUID, containedGUID, containerSlots, contents, itemUpdateState{Durability: curDurability, MaxDurability: maxDurability})
}

func buildItemCreateBlockForLocationWithState(fullGUID uint64, itemEntry, count uint32, ownerGUID, containedGUID uint64, containerSlots uint32, contents map[uint32]uint64, state itemUpdateState) []byte {
	if containerSlots > 36 {
		containerSlots = 36
	}
	var values []uint32
	var objectTypeId uint8
	if containerSlots > 0 {
		// TrinityCore: CONTAINER_END = ITEM_END + 0x004A = 64 + 74 = 138
		values = make([]uint32, 138)
		objectTypeId = 2 // TYPEID_CONTAINER
		// TrinityCore: TYPEMASK_OBJECT (1) | TYPEMASK_ITEM (2) | TYPEMASK_CONTAINER (4) = 7
		values[2] = 0x07
		values[64] = containerSlots
		for slot, itemGUID := range contents {
			if slot >= containerSlots {
				continue
			}
			values[66+slot*2] = uint32(itemGUID)
			values[67+slot*2] = uint32(itemGUID >> 32)
		}
	} else {
		// TrinityCore: ITEM_END = OBJECT_END + 0x003A = 6 + 58 = 64
		values = make([]uint32, 64)
		objectTypeId = 1 // TYPEID_ITEM
		// TrinityCore: TYPEMASK_OBJECT (1) | TYPEMASK_ITEM (2) = 3
		values[2] = 0x03
	}
	values[0] = uint32(fullGUID)
	values[1] = uint32(fullGUID >> 32)
	values[3] = itemEntry
	values[4] = math.Float32bits(1.0)
	values[6] = uint32(ownerGUID)
	values[7] = uint32(ownerGUID >> 32)
	values[8] = uint32(containedGUID)
	values[9] = uint32(containedGUID >> 32)
	values[10] = uint32(state.CreatorGUID)
	values[11] = uint32(state.CreatorGUID >> 32)
	values[12] = uint32(state.GiftCreatorGUID)
	values[13] = uint32(state.GiftCreatorGUID >> 32)
	values[14] = count
	values[15] = state.Duration
	for index, charge := range state.SpellCharges {
		values[16+index] = charge
	}
	values[21] = state.Flags
	copy(values[22:58], state.Enchantments[:])
	values[58] = state.PropertySeed
	values[59] = state.RandomPropertyID
	if state.DurabilityLoaded {
		values[60] = state.Durability
	} else if state.MaxDurability > 0 {
		if state.Durability == 0 {
			state.Durability = state.MaxDurability
		}
		values[60] = state.Durability
	}
	values[61] = state.MaxDurability
	values[62] = state.CreatePlayedTime

	mask := protocol.NewUpdateMask(len(values))
	for idx, val := range values {
		if val != 0 {
			_ = mask.Set(idx)
		}
	}
	_ = mask.Set(1)

	block := protocol.NewBuffer(128)
	// Items never pass through AddToMap: always CREATE_OBJECT
	// (Object.cpp:193).
	block.WriteU8(protocol.UpdateCreateObject)
	block.WritePackedGUID(fullGUID)
	block.WriteU8(objectTypeId)
	block.WriteU16(0x0010)                        // update flags: UPDATEFLAG_LOWGUID (0x0010)
	block.WriteU32(uint32(fullGUID & 0xFFFFFFFF)) // lowguid
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for i := 0; i < len(values); i++ {
		if mask.Has(i) {
			block.WriteU32(values[i])
		}
	}
	return block.Bytes()
}

func buildContainerValuesUpdate(bagGUID uint64, containerSlots uint32, contents map[uint32]uint64) []byte {
	// TrinityCore: CONTAINER_END = 138
	totalFields := 138
	values := make([]uint32, totalFields)
	mask := protocol.NewUpdateMask(totalFields)
	for slot := uint32(0); slot < containerSlots; slot++ {
		lowIdx := int(66 + slot*2)
		highIdx := int(67 + slot*2)
		var itemGUID uint64
		if contents != nil {
			itemGUID = contents[slot]
		}
		values[lowIdx] = uint32(itemGUID)
		values[highIdx] = uint32(itemGUID >> 32)
		_ = mask.Set(lowIdx)
		_ = mask.Set(highIdx)
	}
	block := protocol.NewBuffer(64 + int(containerSlots)*8)
	block.WriteU8(protocol.UpdateValues)
	block.WritePackedGUID(bagGUID)
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index := 0; index < totalFields; index++ {
		if mask.Has(index) {
			block.WriteU32(values[index])
		}
	}
	return block.Bytes()
}

// Item field indices behind the values block (UpdateFields.h: ITEM_END =
// OBJECT_END + 0x003A = 64; the create block in
// buildItemCreateBlockForLocationWithState writes the same layout).
const (
	itemFieldOwnerLow    = 6  // ITEM_FIELD_OWNER, low GUID word
	itemFieldOwnerHigh   = 7  // ITEM_FIELD_OWNER, high GUID word
	itemFieldStackCount  = 14 // ITEM_FIELD_STACK_COUNT
	itemFieldFlags       = 21 // ITEM_FIELD_FLAGS
	itemFieldEnchantment = 22 // ITEM_FIELD_ENCHANTMENT_1_1, 12 slots x 3
	itemFieldCount       = 64 // ITEM_END
)

// buildItemValuesBlock assembles an UPDATETYPE_VALUES block (packed GUID,
// update mask, changed values) the way
// Object::BuildValuesUpdateBlockForPlayer does for an item the owner
// already has at client (Object.cpp:219-241): every given field is masked,
// even a zero value, so a cleared field is really cleared.
func buildItemValuesBlock(fullGUID uint64, fields map[int]uint32) []byte {
	values := make([]uint32, itemFieldCount)
	mask := protocol.NewUpdateMask(itemFieldCount)
	for index, value := range fields {
		if index < 0 || index >= itemFieldCount {
			continue
		}
		values[index] = value
		if err := mask.Set(index); err != nil {
			continue
		}
	}
	block := protocol.NewBuffer(64 + len(fields)*4)
	block.WriteU8(protocol.UpdateValues)
	block.WritePackedGUID(fullGUID)
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index := 0; index < itemFieldCount; index++ {
		if mask.Has(index) {
			block.WriteU32(values[index])
		}
	}
	return block.Bytes()
}

// sendItemValuesUpdate sends one UPDATETYPE_VALUES block for the item to
// this session, the Go twin of Object::SendUpdateToPlayer's VALUES arm
// (the CREATE arm is sendItemCreate). An empty field map sends nothing.
// sendItemFlagsUpdate pushes ITEM_FIELD_FLAGS (21) after a flag clear:
// C++ RemoveFlag queues a VALUES update to the owner (Object.cpp
// BuildFieldsUpdate), so the client drops e.g. "Refundable" at once
// instead of at the next inventory resend.
func (s *session) sendItemFlagsUpdate(ctx context.Context, itemGUID uint64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || itemGUID == 0 {
		return
	}
	var flags int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(flags, 0) FROM item_instance WHERE guid = ?", itemGUID).Scan(&flags); err != nil {
		return
	}
	s.sendItemValuesUpdate(itemGUID, map[int]uint32{itemFieldFlags: uint32(flags)})
}

func (s *session) sendItemValuesUpdate(itemGUID uint64, fields map[int]uint32) {
	if s == nil || len(fields) == 0 {
		return
	}
	fullGUID := itemGUID
	if fullGUID <= 0xFFFFFFFF {
		fullGUID = itemGUID | (uint64(0x4000) << 48)
	}
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(buildItemValuesBlock(fullGUID, fields))
	packet, err := updates.BuildPacket(s.compressionLevel())
	if err == nil && packet != nil {
		_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
	}
}

func (s *session) sendItemCreate(itemGUID uint64, itemEntry, count uint32, bag, slot uint8) error {
	fullGUID := uint64(itemGUID) | (uint64(0x4000) << 48)
	block := buildItemCreateBlock(fullGUID, itemEntry, count, s.playerGUID)
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(block)
	if (bag == 0 || bag == 255) && slot < 150 {
		fields := map[int]uint32{
			324 + int(slot)*2:     uint32(fullGUID),
			324 + int(slot)*2 + 1: uint32(fullGUID >> 32),
		}
		valBlock := buildPlayerValuesBlock(s.playerGUID, fields)
		if valBlock != nil {
			updates.AddUpdateBlock(valBlock)
		}
	}
	packet, err := updates.BuildPacket(s.compressionLevel())
	if err != nil {
		return err
	}
	s.updateAchievementCriteria(criteriaTypeOwnItem, itemEntry, count)
	return s.write(packet.Opcode, packet.Payload.Bytes(), true)
}

const (
	inventoryUpdateAll uint8 = iota
	inventoryUpdateCreateOnly
	inventoryUpdateDurationsOnly
)

func (s *session) sendInventoryItems(ctx context.Context) error {
	return s.sendInventoryItemsMode(ctx, inventoryUpdateAll)
}

func (s *session) sendInventoryItemsBeforeMap(ctx context.Context) error {
	return s.sendInventoryItemsMode(ctx, inventoryUpdateCreateOnly)
}

func (s *session) sendInventoryDurations(ctx context.Context) error {
	return s.sendInventoryItemsMode(ctx, inventoryUpdateDurationsOnly)
}

func ShouldTrackItemEnchantmentDuration(_, _ int64, enchantID, duration uint32) bool {
	return enchantID != 0 && duration > 0
}

func (s *session) sendInventoryItemsMode(ctx context.Context, mode uint8) error {
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return nil
	}
	type inventoryItem struct {
		bag, slot, itemGUID, itemEntry, count, creatorGUID, giftCreatorGUID, duration, flags, randomPropertyID, playedTime, durability int64
		charges, enchantments                                                                                                          string
	}
	fullState := true
	rows, err := cdb.QueryContext(ctx, `SELECT ci.bag, ci.slot, ci.item, ii.itemEntry, ii.count,
		COALESCE(ii.creatorGuid, 0), COALESCE(ii.giftCreatorGuid, 0),
		COALESCE(ii.duration, 0), COALESCE(ii.charges, ''), COALESCE(ii.flags, 0),
		COALESCE(ii.enchantments, ''), COALESCE(ii.randomPropertyId, 0),
		COALESCE(ii.playedTime, 0), COALESCE(ii.durability, 0)
		FROM character_inventory AS ci
		JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? ORDER BY ci.bag, ci.slot`, s.playerGUID)
	if err != nil {
		if missingTable(err) {
			return nil
		}
		if !isMissingColumn(err) {
			return err
		}
		fullState = false
		rows, err = cdb.QueryContext(ctx, `SELECT ci.bag, ci.slot, ci.item, ii.itemEntry, ii.count
			FROM character_inventory AS ci
			JOIN item_instance AS ii ON ii.guid = ci.item
			WHERE ci.guid = ? ORDER BY ci.bag, ci.slot`, s.playerGUID)
		if err != nil {
			if missingTable(err) || isMissingColumn(err) {
				return nil
			}
			return err
		}
	}
	items := make([]inventoryItem, 0)
	bagItems := make(map[int64]uint64)
	knownCurrenciesBefore := uint64(0)
	if s.player != nil {
		knownCurrenciesBefore = s.player.KnownCurrency
	}
	for rows.Next() {
		var item inventoryItem
		var scanErr error
		if fullState {
			scanErr = rows.Scan(&item.bag, &item.slot, &item.itemGUID, &item.itemEntry, &item.count, &item.creatorGUID, &item.giftCreatorGUID, &item.duration, &item.charges, &item.flags, &item.enchantments, &item.randomPropertyID, &item.playedTime, &item.durability)
		} else {
			scanErr = rows.Scan(&item.bag, &item.slot, &item.itemGUID, &item.itemEntry, &item.count)
		}
		if scanErr != nil {
			continue
		}
		if item.bag == 0 && item.slot >= 74 && item.slot <= 85 {
			continue
		}
		items = append(items, item)
		if item.bag == 0 && ((item.slot >= 19 && item.slot <= 22) || (item.slot >= 67 && item.slot <= 73)) {
			bagItems[item.itemGUID] = uint64(item.itemGUID) | (uint64(0x4000) << 48)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if mode != inventoryUpdateDurationsOnly && s.player != nil {
		for _, item := range items {
			if item.bag == 0 && item.slot >= currencyTokenSlotStart && item.slot < currencyTokenSlotEnd {
				s.addKnownCurrency(s.player, uint32(item.itemEntry))
			}
		}
	}
	contents := make(map[int64]map[uint32]uint64)
	for _, item := range items {
		if item.bag == 0 {
			continue
		}
		bagGUID, ok := bagItems[item.bag]
		if !ok || item.slot < 0 {
			continue
		}
		if contents[int64(bagGUID)] == nil {
			contents[int64(bagGUID)] = make(map[uint32]uint64)
		}
		contents[int64(bagGUID)][uint32(item.slot)] = uint64(item.itemGUID) | (uint64(0x4000) << 48)
	}
	orderedItems := make([]inventoryItem, 0, len(items))
	children := make(map[int64][]inventoryItem)
	for _, item := range items {
		children[item.bag] = append(children[item.bag], item)
	}
	itemSlotOrder := func(slot int64) int64 {
		switch {
		case slot >= 0 && slot < 19:
			return slot
		case slot >= 19 && slot < 74:
			return 1000 + slot
		case slot >= 86 && slot < 150:
			return 2000 + slot
		default:
			return 3000 + slot
		}
	}
	sort.SliceStable(children[0], func(i, j int) bool { return itemSlotOrder(children[0][i].slot) < itemSlotOrder(children[0][j].slot) })
	for bagGUID := range children {
		if bagGUID == 0 {
			continue
		}
		sort.SliceStable(children[bagGUID], func(i, j int) bool { return children[bagGUID][i].slot < children[bagGUID][j].slot })
	}
	visited := make(map[int64]struct{}, len(items))
	var appendItem func(inventoryItem)
	appendItem = func(item inventoryItem) {
		if _, ok := visited[item.itemGUID]; ok {
			return
		}
		visited[item.itemGUID] = struct{}{}
		orderedItems = append(orderedItems, item)
		for _, child := range children[item.itemGUID] {
			appendItem(child)
		}
	}
	for _, item := range children[0] {
		appendItem(item)
	}
	orphans := make([]inventoryItem, 0)
	for _, item := range items {
		if _, ok := visited[item.itemGUID]; !ok {
			orphans = append(orphans, item)
		}
	}
	sort.SliceStable(orphans, func(i, j int) bool {
		if orphans[i].bag != orphans[j].bag {
			return orphans[i].bag < orphans[j].bag
		}
		return orphans[i].slot < orphans[j].slot
	})
	for _, item := range orphans {
		appendItem(item)
	}
	type itemTemplateState struct {
		ContainerSlots, MaxDurability, ItemLevel, Quality, InventoryType, RandomSuffix uint32
		SpellCharges                                                                   [5]int32
	}
	itemTemplateInfo := func(entry int64) itemTemplateState {
		result := itemTemplateState{}
		if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
			return result
		}
		var slots, maxD, itemLevel, quality, inventoryType, randomSuffix int64
		var charge1, charge2, charge3, charge4, charge5 int64
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(ContainerSlots, 0), COALESCE(MaxDurability, 0), COALESCE(ItemLevel, 0), COALESCE(Quality, 0), COALESCE(InventoryType, 0), COALESCE(RandomSuffix, 0), COALESCE(spellcharges_1, 0), COALESCE(spellcharges_2, 0), COALESCE(spellcharges_3, 0), COALESCE(spellcharges_4, 0), COALESCE(spellcharges_5, 0) FROM item_template WHERE entry = ?", entry).Scan(&slots, &maxD, &itemLevel, &quality, &inventoryType, &randomSuffix, &charge1, &charge2, &charge3, &charge4, &charge5)
		if slots > 36 {
			slots = 36
		}
		result.ContainerSlots, result.MaxDurability = uint32(slots), uint32(maxD)
		result.ItemLevel, result.Quality, result.InventoryType, result.RandomSuffix = uint32(itemLevel), uint32(quality), uint32(inventoryType), uint32(randomSuffix)
		result.SpellCharges = [5]int32{int32(charge1), int32(charge2), int32(charge3), int32(charge4), int32(charge5)}
		return result
	}
	itemSuffixFactor := func(template itemTemplateState) uint32 {
		return ResolveItemSuffixFactor(s.server.Data, template.ItemLevel, template.Quality, template.InventoryType, template.RandomSuffix)
	}
	itemDurability := func(guid int64) uint32 {
		var d int64
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(durability, 0) FROM item_instance WHERE guid = ?", guid).Scan(&d)
		return uint32(d)
	}
	toUint32 := func(value int64) uint32 {
		if value <= 0 {
			return 0
		}
		if value > int64(^uint32(0)) {
			return ^uint32(0)
		}
		return uint32(value)
	}
	// Item::LoadFromDB enchantments via _LoadIntoDataField
	// (Item.cpp:468, Object.cpp:595-613): a token count other than
	// the 36 slots loads nothing; a bad token stops the load with
	// earlier slots already applied (StringTo<uint32> also rejects
	// negatives instead of wrapping them).
	parseItemFields := func(raw string, values []uint32) {
		fields := strings.Fields(raw)
		if len(fields) != len(values) {
			return
		}
		for index, token := range fields {
			value, parseErr := strconv.ParseUint(token, 10, 32)
			if parseErr != nil {
				break
			}
			values[index] = uint32(value)
		}
	}
	updates := protocol.NewUpdateData()
	fields := make(map[int]uint32)
	if s.player != nil && s.player.KnownCurrency != knownCurrenciesBefore {
		fields[unitFieldKnownCurrencies] = uint32(s.player.KnownCurrency)
		fields[unitFieldKnownCurrencies+1] = uint32(s.player.KnownCurrency >> 32)
	}
	slotItems := make(map[int]uint64)
	type enchantDurationUpdate struct {
		itemGUID uint64
		slot     uint32
		duration uint32
	}
	enchantDurations := make([]enchantDurationUpdate, 0)
	for _, item := range orderedItems {
		bag, slot, itemGUID, itemEntry, count := item.bag, item.slot, item.itemGUID, item.itemEntry, item.count
		fullGUID := uint64(itemGUID) | (uint64(0x4000) << 48)
		containedGUID := uint64(s.playerGUID)
		if bag != 0 {
			containedGUID = bagItems[bag]
		}
		template := itemTemplateInfo(itemEntry)
		cSlots, maxD := template.ContainerSlots, template.MaxDurability
		itemState := itemUpdateState{SpellCharges: parseItemSpellCharges(item.charges, template.SpellCharges), MaxDurability: maxD, DurabilityLoaded: fullState}
		if fullState {
			if item.creatorGUID > 0 {
				itemState.CreatorGUID = uint64(item.creatorGUID)
			}
			if item.giftCreatorGUID > 0 {
				itemState.GiftCreatorGUID = uint64(item.giftCreatorGUID)
			}
			itemState.Duration = toUint32(item.duration)
			itemState.Flags = toUint32(item.flags)
			if item.randomPropertyID < 0 {
				itemState.PropertySeed = itemSuffixFactor(template)
			}
			itemState.RandomPropertyID = uint32(int32(item.randomPropertyID))
			itemState.CreatePlayedTime = toUint32(item.playedTime)
			// ITEM_FIELD_CREATE_PLAYED_TIME (62): C++ carries accumulated
			// seconds for refundable items (Item::UpdatePlayedTime,
			// Item.cpp:1131) but the purchase total (T0) for
			// BOP-tradeable ones (Player.cpp:12150). Go stores T0 for
			// both, so translate the refundable arm to elapsed.
			if item.flags&int64(itemInstanceFlagRefundable) != 0 && item.flags&int64(itemInstanceFlagBOPTradeable) == 0 && s.player != nil {
				s.updatePlayedTime(time.Now())
				if elapsed := int64(s.player.TotalPlayedTime) - item.playedTime; elapsed > 0 {
					itemState.CreatePlayedTime = toUint32(elapsed)
				} else {
					itemState.CreatePlayedTime = 0
				}
			}
			itemState.Durability = toUint32(item.durability)
			parseItemFields(item.enchantments, itemState.Enchantments[:])
			for enchantSlot := 0; enchantSlot < 12; enchantSlot++ {
				enchantID := itemState.Enchantments[enchantSlot*3]
				enchantDuration := itemState.Enchantments[enchantSlot*3+1]
				if ShouldTrackItemEnchantmentDuration(bag, slot, enchantID, enchantDuration) {
					enchantDurations = append(enchantDurations, enchantDurationUpdate{itemGUID: fullGUID, slot: uint32(enchantSlot), duration: enchantDuration / 1000})
				}
			}
		} else {
			itemState.Durability = itemDurability(itemGUID)
		}
		if mode != inventoryUpdateDurationsOnly {
			block := buildItemCreateBlockForLocationWithState(fullGUID, uint32(itemEntry), uint32(count), s.playerGUID, containedGUID, cSlots, contents[int64(fullGUID)], itemState)
			updates.AddUpdateBlock(block)
		}

		if cSlots > 0 && mode != inventoryUpdateDurationsOnly && mode != inventoryUpdateCreateOnly {
			valBlock := buildContainerValuesUpdate(fullGUID, cSlots, contents[int64(fullGUID)])
			updates.AddUpdateBlock(valBlock)
		}

		if bag == 0 && slot >= 0 && slot < 150 {
			slotItems[int(slot)] = fullGUID
		}
	}

	// TrinityCore: Buyback items and prices/timestamps (slots 74..85)
	for eslot := 0; eslot < 12; eslot++ {
		sl := 74 + eslot
		priceField := 1201 + eslot
		timeField := 1213 + eslot
		if bb := s.buyback[eslot]; bb != nil {
			slotItems[sl] = bb.ItemGUID
			fields[priceField] = bb.Price
			fields[timeField] = bb.Timestamp
			template := itemTemplateInfo(int64(bb.ItemEntry))
			cSlots, maxD := template.ContainerSlots, template.MaxDurability
			if mode != inventoryUpdateDurationsOnly {
				block := buildItemCreateBlockForLocationWithDurability(bb.ItemGUID, bb.ItemEntry, bb.Count, s.playerGUID, s.playerGUID, cSlots, nil, maxD, maxD)
				updates.AddUpdateBlock(block)
			}
		} else {
			fields[priceField] = 0
			fields[timeField] = 0
		}
	}

	// TrinityCore: populate slots 0..149 so unequipped/empty slots are cleared to 0 (equipment, backpack, bank, bank bags, buyback, keyring, currency)
	for sl := 0; sl < 150; sl++ {
		invField := playerInventoryStart + sl*2
		guid := slotItems[sl]
		fields[invField] = uint32(guid)
		fields[invField+1] = uint32(guid >> 32)
	}
	if s.player != nil {
		equipment := strings.Fields(s.player.Equipment)
		for slot := 0; slot < playerVisibleItemCount; slot++ {
			base := slot * 2
			itemID := uint32(0)
			enchant := uint32(0)
			if base < len(equipment) {
				if id, err := strconv.ParseUint(equipment[base], 10, 32); err == nil {
					itemID = uint32(id)
				}
			}
			if base+1 < len(equipment) {
				if enc, err := strconv.ParseUint(equipment[base+1], 10, 32); err == nil {
					enchant = uint32(enc)
				}
			}
			fields[playerVisibleItemStart+slot*2] = itemID
			fields[playerVisibleItemStart+slot*2+1] = enchant
		}
	}
	if len(fields) > 0 && mode != inventoryUpdateDurationsOnly && mode != inventoryUpdateCreateOnly {
		valBlock := buildPlayerValuesBlock(s.playerGUID, fields)
		if valBlock != nil {
			updates.AddUpdateBlock(valBlock)
		}
	}
	if mode != inventoryUpdateDurationsOnly && updates.HasData() {
		packet, err := updates.BuildPacket(s.compressionLevel())
		if err == nil && packet != nil {
			_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
		}
	}
	if mode != inventoryUpdateCreateOnly {
		for _, enchant := range enchantDurations {
			if err := s.write(uint16(protocol.OpcodeSMSG_ITEM_ENCHANT_TIME_UPDATE), protocol.BuildItemEnchantTimeUpdate(s.playerGUID, enchant.itemGUID, enchant.slot, enchant.duration), true); err != nil {
				return err
			}
		}
	}
	if mode != inventoryUpdateCreateOnly {
		for _, item := range orderedItems {
			if item.duration <= 0 {
				continue
			}
			if err := s.write(uint16(protocol.OpcodeSMSG_ITEM_TIME_UPDATE), protocol.BuildItemTimeUpdate(uint64(item.itemGUID)|(uint64(0x4000)<<48), toUint32(item.duration)), true); err != nil {
				return err
			}
		}
	}
	return nil
}

// handleShowingCloak processes CMSG_SHOWING_CLOAK (0x2BA).
// Reference: WorldSession::HandleShowingCloakOpcode (CharacterHandler.cpp:1103).
func (s *session) handleShowingCloak(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	if len(payload) == 0 {
		return true
	}
	show := payload[0] != 0
	const playerFlagsHideCloak = 0x800
	if show {
		s.player.PlayerFlags &^= playerFlagsHideCloak
	} else {
		s.player.PlayerFlags |= playerFlagsHideCloak
	}
	s.sendPlayerUpdate()
	return true
}

// handleShowingHelm processes CMSG_SHOWING_HELM (0x2B9).
// Reference: WorldSession::HandleShowingHelmOpcode (CharacterHandler.cpp:1096).
func (s *session) handleShowingHelm(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	if len(payload) == 0 {
		return true
	}
	show := payload[0] != 0
	const playerFlagsHideHelm = 0x400
	if show {
		s.player.PlayerFlags &^= playerFlagsHideHelm
	} else {
		s.player.PlayerFlags |= playerFlagsHideHelm
	}
	s.sendPlayerUpdate()
	return true
}

// maxTitleIndex mirrors MAX_TITLE_INDEX (Player.h:411: KNOWN_TITLES_SIZE*64 = 192).
const maxTitleIndex = 192

// handleSetTitle processes CMSG_SET_TITLE (0x374).
// Reference: WorldSession::HandleSetTitleOpcode (MiscHandler.cpp:1236).
func (s *session) handleSetTitle(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 4 {
		return true
	}
	r := protocol.NewReader(payload)
	title, err := r.ReadI32()
	if err != nil {
		return true
	}
	// MiscHandler.cpp:1244-1250 — only a known title in range sets the field:
	// unknown-but-in-range titles return silently, out-of-range titles clear it.
	switch {
	case title > 0 && title < maxTitleIndex && s.playerHasTitle(uint32(title)):
		s.player.ChosenTitle = uint32(title)
		// No achievement fire: ACHIEVEMENT_CRITERIA_TYPE_OWN_RANK is
		// never fired by the C++ server (AchievementMgr.cpp:1130
		// "Not implemented yet").
	case title > 0 && title < maxTitleIndex:
		return true
	default:
		s.player.ChosenTitle = 0
	}
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET chosenTitle = ? WHERE guid = ?", s.player.ChosenTitle, s.playerGUID)
	}
	fields := map[int]uint32{
		unitFieldChosenTitle: s.player.ChosenTitle,
	}
	if pVal, pErr := s.server.buildPlayerValuesUpdate(s.playerGUID, fields); pErr == nil && pVal != nil {
		_ = s.write(pVal.Opcode, pVal.Payload.Bytes(), true)
	}
	s.sendPlayerUpdate()
	return true
}

// handleTogglePvP processes CMSG_TOGGLE_PVP (0x253).
// Reference: WorldSession::HandleTogglePvP (MiscHandler.cpp:485).
func (s *session) handleTogglePvP(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	// Reference: WorldSession::HandleTogglePvP (MiscHandler.cpp:485) +
	// TogglePvP::HasPvPStatus (MiscPackets.h:309): the opcode carries an
	// optional u8. With the byte present the flags are set explicitly;
	// without it both flags toggle.
	if len(payload) >= 1 {
		if payload[0] != 0 {
			s.player.PlayerFlags |= playerFlagInPVP
			s.player.PlayerFlags &^= playerFlagPVPTimer
		} else {
			s.player.PlayerFlags &^= playerFlagInPVP
			s.player.PlayerFlags |= playerFlagPVPTimer
		}
	} else {
		// MiscHandler.cpp:495-496: each flag toggles independently — from
		// (IN_PVP=0, PVP_TIMER=0) this yields (1,1), not the complementary
		// pair the old code produced.
		s.player.PlayerFlags ^= playerFlagInPVP
		s.player.PlayerFlags ^= playerFlagPVPTimer
	}
	// MiscHandler.cpp:496-505: post-flag arms. IsPvP() is the unit PvP byte
	// flag (PVPFlags bit 0x01), pvpInfo.EndTimer is s.pvpEnd, pvpInfo.IsHostile
	// is s.pvpHostile. UpdatePvP(true, true) = SetPvP(true) + EndTimer = 0.
	if s.player.PlayerFlags&playerFlagInPVP != 0 {
		if s.player.PVPFlags&0x01 == 0 || !s.pvpEnd.IsZero() {
			s.setPvPFlag(true)
			s.pvpEnd = time.Time{}
		}
	} else if !s.pvpHostile && s.player.PVPFlags&0x01 != 0 {
		s.pvpEnd = time.Now()
	}
	s.sendPlayerUpdate()
	return true
}

// handleAcceptLevelGrant processes CMSG_ACCEPT_LEVEL_GRANT (0x420).
// Reference: WorldSession::HandleAcceptGrantLevel (ReferAFriendHandler.cpp:67).
func (s *session) handleAcceptLevelGrant(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.server == nil {
		return true
	}
	r := protocol.NewReader(payload)
	granterGUID, err := r.ReadPackedGUID()
	if err != nil || granterGUID == 0 {
		return true
	}
	granter := s.server.findSessionByGUID(granterGUID)
	if granter == nil || granter.player == nil || !granter.playerLoaded {
		return true
	}
	// ObjectAccessor::GetPlayer(*_player, guid) (ObjectAccessor.cpp:217-220),
	// the same map gate as HandleGrantLevel: a cross-map granter resolves to
	// nullptr in C++ and the accept silently drops.
	if granter.player.Map != s.player.Map || granter.player.InstanceID != s.player.InstanceID {
		return true
	}
	if s.accountID != granter.recruiterID {
		return true
	}
	if granter.player.GrantableLevels == 0 {
		return true
	}

	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET grantableLevels = CASE WHEN grantableLevels > 0 THEN grantableLevels - 1 ELSE 0 END WHERE guid = ?", granterGUID)
	}
	granter.player.GrantableLevels--
	granter.sendPlayerUpdate()

	var oldMana uint32
	if len(s.player.MaxPowers) > 0 {
		oldMana = s.player.MaxPowers[0]
	}
	// WorldSession::HandleAcceptGrantLevel ends in
	// _player->GiveLevel(_player->GetLevel() + 1) (ReferAFriendHandler.cpp:85),
	// the full Player::GiveLevel sequence, not a stat hand-roll.
	s.applyLevelUp(ctx, s.player.MaxHealth, oldMana)
	// Player::GiveLevel (Player.cpp:2781-2788): the recruited player gains a
	// grantable level on even levels below
	// CONFIG_MAX_RECRUIT_A_FRIEND_BONUS_PLAYER_LEVEL; the RAF byte flag rides
	// on playerFieldBytesValue via GrantableLevels.
	if s.recruiterID != 0 && s.player.Level < recruitAFriendMaxBonusLevel && s.player.Level%2 == 0 {
		s.player.GrantableLevels++
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET grantableLevels = grantableLevels + 1 WHERE guid = ?", s.playerGUID)
		}
	}
	s.sendPlayerUpdate()
	s.debug("level granted", "account", s.accountName, "level", s.player.Level, "granter", granterGUID)
	return true
}

// Refer-a-friend grant error codes (ReferAFriendHandler.cpp via Player.h:798).
const (
	referAFriendErrNone                        = 0x00
	referAFriendErrNotReferredBy               = 0x01
	referAFriendErrTargetTooHigh               = 0x02
	referAFriendErrInsufficientGrantableLevels = 0x03
	referAFriendErrDifferentFaction            = 0x05
	referAFriendErrGrantLevelMaxI              = 0x07
	referAFriendErrNoTarget                    = 0x08
	referAFriendErrNotInGroup                  = 0x09
)

// recruitAFriendMaxBonusLevel is CONFIG_MAX_RECRUIT_A_FRIEND_BONUS_PLAYER_LEVEL
// (World.cpp:963, "RecruitAFriend.MaxLevel", default 60).
const recruitAFriendMaxBonusLevel = 60

// handleGrantLevel processes CMSG_GRANT_LEVEL (0x41F).
// Reference: WorldSession::HandleGrantLevel (ReferAFriendHandler.cpp:24).
func (s *session) handleGrantLevel(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || s.server == nil {
		return true
	}
	r := protocol.NewReader(payload)
	targetGUID, err := r.ReadPackedGUID()
	if err != nil {
		return true
	}
	var targetSess *session
	var targetName string
	if ts := s.server.findSessionByGUID(targetGUID); ts != nil && ts.player != nil && ts.playerLoaded {
		// ObjectAccessor::GetPlayer(*_player, guid) (ObjectAccessor.cpp:217-220)
		// resolves only a target in-world on the granter's map: a cross-map
		// session is nullptr in C++ and reports NO_TARGET, and a zero guid
		// resolves to no session either, so it must reach the NO_TARGET arm
		// below instead of the old silent drop.
		if ts.player.Map == s.player.Map && ts.player.InstanceID == s.player.InstanceID {
			targetSess = ts
			targetName = ts.player.Name
		}
	}
	var code uint32
	switch {
	case targetSess == nil:
		code = referAFriendErrNoTarget
	case s.player.GrantableLevels == 0:
		code = referAFriendErrInsufficientGrantableLevels
	case s.recruiterID != targetSess.accountID:
		code = referAFriendErrNotReferredBy
	case teamForRace(targetSess.player.Race) != teamForRace(s.player.Race):
		code = referAFriendErrDifferentFaction
	case targetSess.player.Level >= s.player.Level:
		code = referAFriendErrTargetTooHigh
	case targetSess.player.Level >= recruitAFriendMaxBonusLevel:
		code = referAFriendErrGrantLevelMaxI
	case s.groupID != targetSess.groupID:
		code = referAFriendErrNotInGroup
	}
	if code != referAFriendErrNone {
		buf := protocol.NewBuffer(4 + len(targetName) + 1)
		buf.WriteU32(code)
		if code == referAFriendErrNotInGroup {
			buf.WriteCString(targetName)
		}
		_ = s.write(uint16(protocol.OpcodeSMSG_REFER_A_FRIEND_FAILURE), buf.Bytes(), true)
		return true
	}
	buf := protocol.NewBuffer(9)
	buf.WritePackedGUID(s.playerGUID)
	_ = targetSess.write(uint16(protocol.OpcodeSMSG_PROPOSE_LEVEL_GRANT), buf.Bytes(), true)
	return true
}

// handleAlterAppearance processes CMSG_ALTER_APPEARANCE (0x426).
// Reference: WorldSession::HandleAlterAppearance (CharacterHandler.cpp:1274).
func (s *session) handleAlterAppearance(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	hair, err := r.ReadU32()
	if err != nil {
		return true
	}
	color, err := r.ReadU32()
	if err != nil {
		return true
	}
	facialHair, err := r.ReadU32()
	if err != nil {
		return true
	}
	skinColor, err := r.ReadU32()
	if err != nil {
		return true
	}

	// CharacterHandler.cpp:1281-1311: the client sends BarberShopStyle row
	// ids; the applied values are the rows' Data fields. A missing row (or a
	// row with the wrong type/race/sex) is a silent reject; the skin row is
	// optional (nil keeps the current skin). Without BarberShopStyle.dbc the
	// raw values pass through, per the ValidateAppearance known=false
	// convention.
	newHair, newFacial, newSkin := uint8(hair), uint8(facialHair), s.player.Skin
	skinChange := skinColor > 0
	if s.server != nil && s.server.Data != nil {
		bsHair, hairFound, herr := s.server.Data.BarberShopStyle(hair)
		bsFacial, facialFound, ferr := s.server.Data.BarberShopStyle(facialHair)
		bsSkin, skinFound, serr := s.server.Data.BarberShopStyle(skinColor)
		if herr == nil && ferr == nil && serr == nil {
			if !hairFound || bsHair.Type != 0 || bsHair.Race != uint32(s.player.Race) || bsHair.Sex != uint32(s.player.Gender) {
				return true
			}
			if !facialFound || bsFacial.Type != 2 || bsFacial.Race != uint32(s.player.Race) || bsFacial.Sex != uint32(s.player.Gender) {
				return true
			}
			if skinFound && (bsSkin.Type != 3 || bsSkin.Race != uint32(s.player.Race) || bsSkin.Sex != uint32(s.player.Gender)) {
				return true
			}
			newHair, newFacial = uint8(bsHair.Data), uint8(bsFacial.Data)
			skinChange = skinFound
			if skinFound {
				newSkin = uint8(bsSkin.Data)
			}
			if valid, known, verr := s.server.Data.ValidateAppearance(s.player.Race, s.player.Class, s.player.Gender, newHair, uint8(color), s.player.Face, newFacial, newSkin, false); verr == nil && known && !valid {
				return true
			}
		}
	}

	// CharacterHandler.cpp:1314-1322: the player must be sitting on a barber
	// chair within 5.0f (stand state UNIT_STAND_STATE_SIT_LOW_CHAIR (4) +
	// chairheight = data0 of the chair template), else
	// SendBarberShopResult(BARBER_SHOP_RESULT_NOT_ON_CHAIR) (=2).
	foundChair := false
	var chairHeight uint8
	var bestAdj float64
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		px, py, pz := s.player.X, s.player.Y, s.player.Z
		// FindNearestGameObjectOfType gate is IsWithinDistInMap(5.0):
		// raw 3D strictly under 5 + player combat reach (GO reach 0),
		// winner by GetDistance (raw minus reach, floored at 0). The
		// type checker has no spawned filter (GridNotifiers.h:793-800);
		// scanNearbyGameObjectsAt skips hidden GOs, so an unspawned
		// chair is a residual miss.
		reach := float64(s.player.CombatReach)
		originPhase := s.currentPlayerPhaseMask()
		s.scanNearbyGameObjectsAt(ctx, s.player.Map, s.player.InstanceID, px, py, 5.0+float32(reach), func(g nearbyGameObject) {
			if luaRangePhase(g.phaseMask)&luaRangePhase(originPhase) == 0 {
				return
			}
			raw := distance3D(px, py, pz, g.x, g.y, g.z)
			if raw >= 5.0+reach {
				return
			}
			adj := raw - reach
			if adj < 0 {
				adj = 0
			}
			var goType uint8
			var data0 uint32
			if err := s.server.WorldStore.DB.QueryRowContext(ctx,
				`SELECT type, COALESCE(Data0, 0) FROM gameobject_template WHERE entry = ? LIMIT 1`, g.entry).
				Scan(&goType, &data0); err != nil || goType != GameObjectTypeBarberChair {
				return
			}
			// FindNearestGameObjectOfType (Object.cpp:2176) keeps the NEAREST
			// chair, not the first visited: chairs of different heights within
			// 5.0f must not shadow each other in scan order.
			if foundChair && adj >= bestAdj {
				return
			}
			foundChair = true
			bestAdj = adj
			chairHeight = uint8(data0)
		})
	}
	if !foundChair || s.player.StandState != 4+chairHeight {
		res := protocol.NewBuffer(4)
		res.WriteU32(2) // BARBER_SHOP_RESULT_NOT_ON_CHAIR (WorldSession.h:258)
		_ = s.write(uint16(protocol.OpcodeSMSG_BARBER_SHOP_RESULT), res.Bytes(), true)
		return true
	}

	// Player::GetBarberShopCost (Player.cpp:24716): the barber charges by
	// gtBarberShopCostBase.dbc at the player's level; a missing row is
	// unaffordable (C++ returns 0xFFFFFFFF there, which then fails
	// HasEnoughMoney) — unless nothing changed: C++ checks the no-change
	// case first (Player.cpp:24731), before the lookup, so an unchanged
	// appearance costs 0 even with no cost-base row.
	curHair, curColor, curFacial, curSkin := s.player.HairStyle, s.player.HairColor, s.player.FacialStyle, s.player.Skin
	cost := uint32(0xFFFFFFFF)
	if barberShopUnchanged(curHair, curColor, curFacial, curSkin, newHair, uint8(color), newFacial, newSkin, skinChange) {
		cost = 0
	} else if s.server != nil && s.server.Data != nil {
		if base, found, _ := s.server.Data.GtBarberShopCostBase(uint32(s.player.Level)); found {
			cost = barberShopCost(curHair, curColor, curFacial, curSkin,
				newHair, uint8(color), newFacial, newSkin, skinChange, base)
		}
	}

	// WorldSession::HandleAlterAppearance (CharacterHandler.cpp:1324-1328):
	// without enough money the change is refused and nothing is applied.
	if s.player.Money < cost {
		res := protocol.NewBuffer(4)
		res.WriteU32(1) // BARBER_SHOP_RESULT_NO_MONEY (WorldSession.h:259)
		_ = s.write(uint16(protocol.OpcodeSMSG_BARBER_SHOP_RESULT), res.Bytes(), true)
		return true
	}
	// CharacterHandler.cpp:1329-1339 — the SUCCESS packet goes out BEFORE
	// the money is touched, the GOLD_SPENT_AT_BARBER criteria fire before
	// the appearance is applied, and VISIT_BARBER_SHOP fires after.
	res := protocol.NewBuffer(4)
	res.WriteU32(0) // BARBER_SHOP_RESULT_SUCCESS
	_ = s.write(uint16(protocol.OpcodeSMSG_BARBER_SHOP_RESULT), res.Bytes(), true)

	s.modifyPlayerMoney(ctx, -int32(cost))
	s.questMoneyChanged(ctx)
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID)
	}
	s.updateAchievementCriteria(criteriaTypeGoldSpentAtBarber, 0, cost)

	s.player.HairStyle = newHair
	s.player.HairColor = uint8(color)
	s.player.FacialStyle = newFacial
	if skinChange {
		s.player.Skin = newSkin
	}

	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET hairStyle = ?, hairColor = ?, facialStyle = ?, skin = ? WHERE guid = ?",
			s.player.HairStyle, s.player.HairColor, s.player.FacialStyle, s.player.Skin, s.playerGUID)
	}

	s.updateAchievementCriteria(criteriaTypeVisitBarberShop, 0, 1)
	// Unit::SetStandState (Unit.cpp:10557-10569): standing breaks the
	// NOT_SEATED-interrupt auras and broadcasts SMSG_STANDSTATE_UPDATE, like
	// handleStandStateChange's stand arm.
	s.setStandState(0)
	s.sendPlayerUpdate()
	s.debug("alter appearance applied", "account", s.accountName, "hair", hair, "color", color)
	return true
}

// barberShopCost mirrors Player::GetBarberShopCost (Player.cpp:24716-24748):
// full base price on a hairstyle change, half base on a hair-color change
// (only when the hairstyle is unchanged), three quarters on facial-hair or
// skin changes; no change at all costs nothing. newSkinID == 0 means the
// client sent no skin entry (the C++ null newSkin), so the skin term is
// skipped.
// barberShopUnchanged is the no-change arm of Player::GetBarberShopCost
// (Player.cpp:24731): every style equal and either no skin entry sent or
// the skin equal. Checked before the cost-base lookup, so it also gates
// the missing-row 0xFFFFFFFF in the caller.
func barberShopUnchanged(curHair, curColor, curFacial, curSkin, newHair, newColor, newFacial, newSkin uint8, skinChange bool) bool {
	return curHair == newHair && curColor == newColor && curFacial == newFacial && (!skinChange || newSkin == curSkin)
}

func barberShopCost(curHair, curColor, curFacial, curSkin, newHair, newColor, newFacial, newSkin uint8, skinChange bool, base float32) uint32 {
	if barberShopUnchanged(curHair, curColor, curFacial, curSkin, newHair, newColor, newFacial, newSkin, skinChange) {
		return 0
	}
	cost := float32(0)
	if curHair != newHair {
		cost += base
	}
	if curColor != newColor && curHair == newHair {
		cost += base * 0.5
	}
	if curFacial != newFacial {
		cost += base * 0.75
	}
	if skinChange && curSkin != newSkin {
		cost += base * 0.75
	}
	return uint32(cost)
}
