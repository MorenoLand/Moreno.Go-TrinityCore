package wotlk

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/dbc"
)

type Store struct {
	Dir             string
	mu              sync.RWMutex
	files           map[string]*dbc.File
	petLevelup      sync.Map
	summonedOnce    sync.Once
	summonedErr     error
	summonedEntries map[uint32]struct{}
	wmoAreaOnce     sync.Once
	wmoAreas        map[wmoAreaKey]wmoAreaEntry
	wmoAreaErr      error

	taxiOnce sync.Once
	taxi     *taxiNetwork
	taxiErr  error

	nameMu         sync.Mutex
	nameValidators [totalLocales]*nameValidators

	taxiOverlayMu sync.RWMutex
	taxiOverlay   *taxiOverlay

	slaOnce          sync.Once
	slaMap           map[uint32][]SkillLineAbilityEntry
	slaBySkill       map[uint32][]SkillLineAbilityEntry
	slaErr           error
	srciOnce         sync.Once
	srciMap          map[uint32][]SkillRaceClassInfoEntry
	srciErr          error
	liquidAuraOnce   sync.Once
	liquidAuraSpells map[uint32]struct{}
	liquidAuraErr    error

	talentSpellOnce      sync.Once
	talentSpells         map[uint32]struct{}
	trajRanges           atomic.Pointer[map[uint32]uint32]
	sightExempt          atomic.Pointer[map[uint32]struct{}]
	customAttributes     atomic.Pointer[map[uint32]uint32]
	zoneAuras            atomic.Pointer[map[uint32]struct{}]
	arenaEnchantOnce     sync.Once
	arenaAllowedEnchants map[uint32]struct{}
	arenaEnchantErr      error

	talentPosOnce sync.Once
	talentPos     map[uint32]uint32
	talentPosErr  error

	spellDifficultyOnce sync.Once
	spellDifficultyIDs  map[uint32]uint32

	positivityMu    sync.RWMutex
	enchantProcOnce sync.Once
	enchantProcs    map[uint32]struct{}
	positivity      map[uint32]uint32
}

// CalculateCollisionHeight is Unit::GetCollisionHeight's arithmetic
// (Unit.cpp:14122-14146): scaleMod = GetObjectScale() multiplies the
// native model's CollisionHeight*ModelScale*CreatureModelScale, or,
// mounted, MountHeight plus half that product (MountHeight itself is
// not model/display scaled). A zero result — including a zero object
// scale — yields DEFAULT_COLLISION_HEIGHT (Object.h:69).
func CalculateCollisionHeight(mounted bool, objectScale, mountHeight, modelScale, collisionHeight, displayScale float32) float32 {
	const defaultCollisionHeight = float32(2.03128)
	height := objectScale * collisionHeight * modelScale * displayScale
	if mounted {
		height = objectScale * (mountHeight + collisionHeight*modelScale*displayScale*0.5)
	}
	if height == 0 {
		return defaultCollisionHeight
	}
	return height
}

type wmoAreaKey struct{ root, adt, group int32 }

// wmoAreaEntry is WMOAreaTableEntry's AreaTableID and Flags
// (DBCStructure.h:1874-1875); Flags drives the indoor/outdoor
// determination in Map::GetFullTerrainStatusForPosition.
type wmoAreaEntry struct {
	areaID uint32
	flags  uint32
}

const MountedFlightSpeedAura uint32 = 207
const MapFlagDynamicDifficulty uint32 = 0x100

type Race struct {
	ID                 uint32
	Flags              uint32
	FactionID          uint32
	MaleDisplayID      uint32
	FemaleDisplayID    uint32
	CreatureType       uint32 // ChrRaces.dbc field 8 = CreatureType (DBCStructure.h:425)
	ResSicknessSpellID uint32
	CinematicSequence  uint32
	Alliance           uint32
	RequiredExpansion  uint32
}

type Class struct {
	ID                uint32
	SpellClassSet     uint32
	CinematicSequence uint32
	RequiredExpansion uint32
}

type Reputation struct {
	ID             uint32
	ReputationList int32
	BaseStanding   int32
	DefaultFlags   uint8
}

type FactionTemplate struct {
	ID           uint32
	Faction      uint32
	Flags        uint32
	FactionGroup uint32
	FriendGroup  uint32
	EnemyGroup   uint32
	Enemies      [4]uint32
	Friends      [4]uint32
}

type SpellEffect struct {
	Index              uint8
	Effect             uint32
	BasePoints         int32
	DieSides           int32
	RealPointsPerLevel float32
	Mechanic           uint32
	Aura               uint32
	AuraPeriod         uint32
	Amplitude          float32
	ImplicitTargetA    uint32
	ImplicitTargetB    uint32
	RadiusIndex        uint32
	MiscValue          int32
	MiscValueB         int32
	TriggerSpell       uint32
	ChainTargets       uint32
	ItemType           uint32
	PointsPerCombo     float32
	SpellClassMask     [3]uint32 // Spell.dbc fields 122-130 = EffectSpellClassMask (DBCStructure.h:1473)
	ChainAmplitude     float32   // Spell.dbc fields 216-218 = EffectChainAmplitude (DBCStructure.h:1486)
	BonusCoefficient   float32   // Spell.dbc fields 229-231 = EffectBonusCoefficient (DBCStructure.h:1492)
}

func (effect SpellEffect) CalcValue() int32 {
	return effect.CalcValueForLevel(Spell{}, 0)
}

func (effect SpellEffect) calculatedBasePoints(spell Spell, casterLevel uint32) int64 {
	return effect.calculatedBasePointsFrom(int64(effect.BasePoints), spell, casterLevel)
}

// calculatedBasePointsFrom is calculatedBasePoints starting from an explicit
// stored base amount (AuraEffect::m_baseAmount), for the CalcValue(caster, bp)
// call sites like the periodic-tick divisor legs.
func (effect SpellEffect) calculatedBasePointsFrom(basePoints int64, spell Spell, casterLevel uint32) int64 {
	if casterLevel > 0 && effect.RealPointsPerLevel != 0 {
		level := casterLevel
		if spell.MaxLevel > 0 && level > spell.MaxLevel {
			level = spell.MaxLevel
		} else if level < spell.BaseLevel {
			level = spell.BaseLevel
		}
		minimumLevel := spell.BaseLevel
		if spell.SpellLevel > minimumLevel {
			minimumLevel = spell.SpellLevel
		}
		basePoints += int64(int32(float32(int64(level)-int64(minimumLevel)) * effect.RealPointsPerLevel))
	}
	return basePoints
}

func (effect SpellEffect) CalcValueForLevel(spell Spell, casterLevel uint32) int32 {
	return effect.CalcValueForBase(spell, effect.BasePoints, casterLevel)
}

// CalcValueForBase mirrors SpellEffectInfo::CalcValue(caster, bp) with an
// explicit stored base amount, used by the periodic-tick legs that re-derive
// values from AuraEffect::m_baseAmount (e.g. the MOD_ATTACK_POWER_OF_ARMOR
// divisor, SpellAuraEffects.cpp:5635-5641).
func (effect SpellEffect) CalcValueForBase(spell Spell, baseAmount int32, casterLevel uint32) int32 {
	basePoints := effect.calculatedBasePointsFrom(int64(baseAmount), spell, casterLevel)
	switch {
	case effect.DieSides > 0:
		return int32(basePoints + 1 + rand.Int64N(int64(effect.DieSides)))
	case effect.DieSides < 0:
		return int32(basePoints + int64(effect.DieSides) + rand.Int64N(2-int64(effect.DieSides)))
	default:
		return int32(basePoints)
	}
}

func (effect SpellEffect) CalcValueRangeForLevel(spell Spell, casterLevel uint32) (int32, int32) {
	basePoints := effect.calculatedBasePoints(spell, casterLevel)
	minValue, maxValue := basePoints, basePoints
	if effect.DieSides > 0 {
		minValue, maxValue = basePoints+1, basePoints+int64(effect.DieSides)
	} else if effect.DieSides < 0 {
		minValue, maxValue = basePoints+int64(effect.DieSides), basePoints+1
	}
	return int32(minValue), int32(maxValue)
}

type Spell struct {
	ID                     uint32
	Category               uint32 // Spell.dbc field 1 = Category (DBCStructure.h:1391)
	AreaGroupID            int32
	DispelType             uint32 // Spell.dbc field 2 = DispelType (DBCStructure.h:1394)
	Mechanic               uint32 // Spell.dbc field 3 = Mechanic (DBCStructure.h:1395)
	Attributes             uint32
	AttributesCu           uint32 // computed, not DBC: SPELL_ATTR0_CU_NEGATIVE_EFF* bits (SpellInfo.h:190-203), filled by initializeSpellPositivity, plus SPELL_ATTR0_CU_BINARY_SPELL (SpellInfo.h:198), filled by initializeSpellBinaryFlag, plus SPELL_ATTR0_CU_CAN_CRIT (SpellInfo.h:185), filled by initializeSpellCanCrit
	SpellFamilyName        uint32
	SpellFamilyFlags       [3]uint32
	SpellIconID            uint32    // Spell.dbc field 133 = SpellIconID (DBCStructure.h:1465)
	Priority               uint32    // Spell.dbc field 135 = SpellPriority (DBCStructure.h:1467)
	AttributesEx           uint32    // Spell.dbc field 5 = AttributesEx (DBCStructure.h:1397)
	AttributesEx1          uint32    // Spell.dbc field 6 = AttributesExB (DBCStructure.h:1398)
	AttributesEx3          uint32    // Spell.dbc field 7 = AttributesExC (DBCStructure.h:1399)
	AttributesEx4          uint32    // Spell.dbc field 8 = AttributesExD (DBCStructure.h:1402)
	AttributesEx5          uint32    // Spell.dbc field 9 = AttributesExE (DBCStructure.h:1403)
	AttributesEx6          uint32    // Spell.dbc field 10 = AttributesExF (DBCStructure.h:1403)
	AttributesEx7          uint32    // Spell.dbc field 11 = AttributesExG (DBCStructure.h:1403)
	ShapeshiftMask         [2]uint32 // Spell.dbc fields 12-13 = ShapeshiftMask (DBCStructure.h:1404)
	ShapeshiftExclude      [2]uint32 // Spell.dbc fields 14-15 = ShapeshiftExclude (DBCStructure.h:1405)
	RequiresSpellFocus     uint32    // Spell.dbc field 18 = RequiresSpellFocus (DBCStructure.h:1408)
	CasterAuraState        uint32    // Spell.dbc field 20 = CasterAuraState (DBCStructure.h:1410)
	TargetAuraState        uint32    // Spell.dbc field 21 = TargetAuraState (DBCStructure.h:1411)
	ExcludeCasterAuraState uint32    // Spell.dbc field 22 = ExcludeCasterAuraState (DBCStructure.h:1412)
	ExcludeTargetAuraState uint32    // Spell.dbc field 23 = ExcludeTargetAuraState (DBCStructure.h:1413)
	ProcTypeMask           uint32    // Spell.dbc field 34 = ProcTypeMask (DBCStructure.h:1424)
	ProcChance             uint32    // Spell.dbc field 35 = ProcChance (DBCStructure.h:1425)
	ManaPerSecond          uint32    // Spell.dbc field 44 = ManaPerSecond (DBCStructure.h:1435)
	TargetCreatureType     uint32    // Spell.dbc field 17 = TargetCreatureType (DBCStructure.h:1407)
	CasterAuraSpell        uint32    // Spell.dbc field 24 = CasterAuraSpell (DBCStructure.h:1414)
	TargetAuraSpell        uint32    // Spell.dbc field 25 = TargetAuraSpell (DBCStructure.h:1415)
	ExcludeCasterAuraSpell uint32    // Spell.dbc field 26 = ExcludeCasterAuraSpell (DBCStructure.h:1416)
	ExcludeTargetAuraSpell uint32    // Spell.dbc field 27 = ExcludeTargetAuraSpell (DBCStructure.h:1417)
	CategoryRecoveryTime   uint32    // Spell.dbc field 30 = CategoryRecoveryTime (DBCStructure.h:1420)
	SchoolMask             uint32
	Targets                uint32
	FacingCasterFlags      uint32 // Spell.dbc field 19 = FacingCasterFlags (DBCStructure.h:1409)
	CastingTimeIndex       uint32
	RecoveryTime           uint32
	ProcCharges            uint32    // Spell.dbc field 36 = ProcCharges (DBCStructure.h:1426)
	StackAmount            uint32    // Spell.dbc field 49 = CumulativeAura (DBCStructure.h:1440)
	Totem                  [2]uint32 // Spell.dbc fields 50-51 = Totem (DBCStructure.h:1441)
	PowerType              uint32
	ManaCost               uint32
	ManaCostPerLevel       uint32 // Spell.dbc field 43 = ManaCostPerLevel (DBCStructure.h:1434)
	ManaPerSecondPerLevel  uint32 // Spell.dbc field 45 = ManaPerSecondPerLevel (DBCStructure.h:1436)
	ManaCostPct            uint32
	RangeIndex             uint32
	InterruptFlags         uint32
	AuraInterruptFlags     uint32
	ChannelInterrupt       uint32
	DurationIndex          uint32
	SpellLevel             uint32
	MaxLevel               uint32
	BaseLevel              uint32
	PreventionType         uint32    // Spell.dbc field 214 = PreventionType (DBCStructure.h:1484)
	MaxTargetLevel         uint32    // Spell.dbc field 207 = MaxTargetLevel (DBCStructure.h:1479)
	MaxTargets             uint32    // Spell.dbc field 212 = MaxTargets (DBCStructure.h:1483)
	DefenseType            uint32    // Spell.dbc field 213 = DefenseType (DBCStructure.h:1484)
	RuneCostID             uint32    // Spell.dbc field 226 = RuneCostID (DBCStructure.h:1490)
	RequiredTotemCategory  [2]uint32 // Spell.dbc fields 222-223 = RequiredTotemCategoryID (DBCStructure.h:1487)
	StartRecoveryCategory  uint32    // Spell.dbc field 210 = StartRecoveryCategory (DBCStructure.h:1480)
	StartRecoveryTime      uint32    // Spell.dbc field 211 = StartRecoveryTime (DBCStructure.h:1481)
	EquippedItemClass      int32     // Spell.dbc field 68 = EquippedItemClass (DBCStructure.h:1443), -1 = any
	EquippedItemSubClass   uint32    // Spell.dbc field 69 = EquippedItemSubclass (DBCStructure.h:1444)
	EquippedItemInvTypes   uint32    // Spell.dbc field 70 = EquippedItemInvTypes (DBCStructure.h:1445)
	Reagent                [8]int32  // Spell.dbc fields 52-59 = Reagent (DBCStructure.h:1441)
	ReagentCount           [8]uint32 // Spell.dbc fields 60-67 = ReagentCount (DBCStructure.h:1442)
	Speed                  float32
	SpellVisual            [2]uint32 // Spell.dbc fields 131-132 = SpellVisualID (DBCStructure.h:1464)
	Effects                [3]SpellEffect
	// CastRadiusMod is cast-scoped, not DBC: the SPELLVALUE_RADIUS_MOD
	// multiplier (Spell.cpp:7881: value/10000) for this cast, set by the
	// cast funnel from the Lua CastSpellWithRadiusMod arg. 0 = unset
	// (1.0x); the area/cone selection legs fold it after the
	// CalcRadius/range-fallback arm (Spell.cpp:1194/1284).
	CastRadiusMod float32
}

type SpellRangeEntry struct {
	ID          uint32
	MinHostile  float32
	MinFriendly float32
	MaxHostile  float32
	MaxFriendly float32
	Flags       uint32
}

type LFGDungeon struct {
	ID             uint32
	MinLevel       uint32
	MaxLevel       uint32
	TargetLevel    uint32
	MapID          int32
	Difficulty     uint32
	Flags          uint32
	TypeID         uint32
	ExpansionLevel uint32
	GroupID        uint32
}

func (d LFGDungeon) Entry() uint32 {
	return d.ID + (d.TypeID << 24)
}

// WorldSafeLoc mirrors WorldSafeLocsEntry (DBCStructure.h): fields ID (u32),
// continent/map (u32), and x/y/z (f32); locale name fields follow and are not
// used by the server.
type WorldSafeLoc struct {
	ID    uint32
	MapID uint32
	X     float32
	Y     float32
	Z     float32
}

// AreaTableEntry mirrors AreaTableEntry (DBCStructure.h): fields ID (u32),
// ContinentID/map (u32), ParentAreaID/zone (u32), AreaBit (u32), Flags (u32),
// and FactionGroupMask (u32).
type AreaTableEntry struct {
	ID               uint32
	ContinentID      uint32
	ParentAreaID     uint32
	AreaBit          uint32
	Flags            uint32
	FactionGroupMask uint32
	Name             string
	// LiquidTypeID mirrors AreaTableEntry::LiquidTypeID[4]
	// (DBCStructure.h:192): the liquid-type override per SoundBank slot,
	// consulted by GridMap::GetLiquidStatus for entries below 21.
	LiquidTypeID [4]uint32
}

// TalentEntry mirrors TrinityCore's TalentEntry (DBCStructure.h:1663).
// Layout: "niiiiiiiixxxxixxixxxxxx" (23 fields).
type TalentEntry struct {
	ID           uint32
	TabID        uint32
	TierID       uint32
	ColumnIndex  uint32
	SpellRank    [5]uint32
	PrereqTalent uint32
	PrereqRank   uint32
}

// MapEntry mirrors TrinityCore's MapEntry (DBCStructure.h:1072, format "nxiixssssssssssssssssxix...").
type MapEntry struct {
	ID           uint32
	InstanceType uint32
	Flags        uint32
	MapName      string
	AreaTableID  uint32
	CorpseMapID  int32
	CorpseX      float32
	CorpseY      float32
	ExpansionID  uint32
	RaidOffset   uint32
	MaxPlayers   uint32
}

func (m MapEntry) IsDungeon() bool {
	return m.InstanceType == 1 || m.InstanceType == 2
}

// Instanceable mirrors MapEntry::Instanceable (DBCStructure.h:1100):
// INSTANCE(1) | RAID(2) | BATTLEGROUND(3) | ARENA(4). IsDungeon covers
// only 1|2, so BG/arena maps need this for the .group summon gates.
func (m MapEntry) Instanceable() bool {
	return m.InstanceType == 1 || m.InstanceType == 2 || m.InstanceType == 3 || m.InstanceType == 4
}

func (m MapEntry) IsNonRaidDungeon() bool {
	return m.InstanceType == 1
}

func (m MapEntry) IsRaid() bool {
	return m.InstanceType == 2
}

// IsContinent mirrors MapEntry::IsContinent (DBCStructure.h:1117): the
// four continent maps — Eastern Kingdoms (0), Kalimdor (1), Outland
// (530), Northrend (571). Used by the non-strict continent arm of
// SpellInfo::CheckLocation (SpellInfo.cpp:1529-1550).
func (m MapEntry) IsContinent() bool {
	return m.ID == 0 || m.ID == 1 || m.ID == 530 || m.ID == 571
}

func (m MapEntry) IsDynamicDifficultyMap() bool {
	return m.Flags&MapFlagDynamicDifficulty != 0
}

func (m MapEntry) IsBattleground() bool {
	return m.InstanceType == 3
}

func (m MapEntry) IsBattleArena() bool {
	return m.InstanceType == 4
}

func (m MapEntry) IsBattlegroundOrArena() bool {
	return m.InstanceType == 3 || m.InstanceType == 4
}

const (
	AreaFlagSlaveCapital     uint32 = 0x00000008 // AREA_FLAG_SLAVE_CAPITAL (DBCEnums.h:250)
	AreaFlagArena            uint32 = 0x00000080
	AreaFlagArenaInstance    uint32 = 0x00010000 // AREA_FLAG_ARENA_INSTANCE (DBCEnums.h:263)
	AreaFlagCapital          uint32 = 0x00000100
	AreaFlagSanctuary        uint32 = 0x00000800
	AreaFlagRestZoneHorde    uint32 = 0x00400000
	AreaFlagRestZoneAlliance uint32 = 0x00800000
	AreaFlagWintergrasp      uint32 = 0x01000000
	AreaFlagWintergrasp2     uint32 = 0x08000000 // AREA_FLAG_WINTERGRASP_2 (DBCEnums.h:274)
)

func NewStore(dir string) *Store {
	return &Store{Dir: dir, files: make(map[string]*dbc.File)}
}

func (s *Store) IsLiquidAuraSpell(spellID uint32) (bool, error) {
	if s == nil || spellID == 0 {
		return false, nil
	}
	s.liquidAuraOnce.Do(func() {
		file, err := s.File("LiquidType")
		if err != nil {
			s.liquidAuraErr = err
			return
		}
		s.liquidAuraSpells = make(map[uint32]struct{})
		for index := 0; index < file.Records(); index++ {
			record, recordErr := file.Record(index)
			if recordErr != nil {
				s.liquidAuraErr = recordErr
				return
			}
			id, fieldErr := record.Uint32(5)
			if fieldErr != nil {
				s.liquidAuraErr = fieldErr
				return
			}
			if id != 0 {
				s.liquidAuraSpells[id] = struct{}{}
			}
		}
	})
	if s.liquidAuraErr != nil {
		return false, s.liquidAuraErr
	}
	_, ok := s.liquidAuraSpells[spellID]
	return ok, nil
}

// IsArenaAllowedEnchantment mirrors SpellMgr::IsArenaAllowedEnchancment
// (SpellMgr::LoadEnchantCustomAttr, SpellMgr.cpp:2041-2077): an enchantment is
// arena-allowed when some spell carries SPELL_ATTR2_PRESERVE_ENCHANT_IN_ARENA
// (0x2000, Spell.dbc field 6 = AttributesExB) and SPELL_ATTR0_NOT_SHAPESHIFT
// (0x10000, Spell.dbc field 4 = Attributes) and has a
// SPELL_EFFECT_ENCHANT_ITEM_TEMPORARY (54) effect whose MiscValue
// (Spell.dbc field 110+index) is the enchantment id — the poisons and DK
// rune enchants RemoveArenaEnchantments (Player.cpp:13833) spares. The
// candidate is validated against the enchantment store like C++'s
// LookupEntry null arm. The set is built once, mirroring IsLiquidAuraSpell.
func (s *Store) IsArenaAllowedEnchantment(enchID uint32) (bool, error) {
	if s == nil || enchID == 0 {
		return false, nil
	}
	s.arenaEnchantOnce.Do(func() {
		file, err := s.File("Spell")
		if err != nil {
			s.arenaEnchantErr = err
			return
		}
		s.arenaAllowedEnchants = make(map[uint32]struct{})
		for index := 0; index < file.Records(); index++ {
			record, recordErr := file.Record(index)
			if recordErr != nil {
				s.arenaEnchantErr = recordErr
				return
			}
			attrs, err := record.Uint32(4)
			if err != nil {
				s.arenaEnchantErr = err
				return
			}
			attrsEx, err := record.Uint32(6)
			if err != nil {
				s.arenaEnchantErr = err
				return
			}
			if attrs&0x10000 == 0 || attrsEx&0x2000 == 0 {
				continue
			}
			for i := 0; i < 3; i++ {
				effect, err := record.Uint32(71 + i)
				if err != nil {
					s.arenaEnchantErr = err
					return
				}
				if effect != 54 {
					continue
				}
				misc, err := record.Int32(110 + i)
				if err != nil {
					s.arenaEnchantErr = err
					return
				}
				if misc <= 0 {
					continue
				}
				if _, found, err := s.SpellItemEnchantment(uint32(misc)); err != nil {
					s.arenaEnchantErr = err
					return
				} else if !found {
					continue
				}
				s.arenaAllowedEnchants[uint32(misc)] = struct{}{}
				break
			}
		}
	})
	if s.arenaEnchantErr != nil {
		return false, s.arenaEnchantErr
	}
	_, ok := s.arenaAllowedEnchants[enchID]
	return ok, nil
}

func (s *Store) File(name string) (*dbc.File, error) {
	s.mu.RLock()
	file := s.files[name]
	s.mu.RUnlock()
	if file != nil {
		return file, nil
	}
	loaded, err := dbc.Open(filepath.Join(s.Dir, name+".dbc"))
	if err != nil {
		if seed, ok := seedDBC(name); ok {
			if parsed, perr := dbc.Parse(seed); perr == nil {
				loaded, err = parsed, nil
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", name, err)
	}
	s.mu.Lock()
	if existing := s.files[name]; existing != nil {
		file = existing
	} else {
		s.files[name] = loaded
		file = loaded
	}
	s.mu.Unlock()
	return file, nil
}

func (s *Store) CreatureFamilyPetFoodMask(familyID uint32) (uint32, bool, error) {
	if familyID == 0 {
		return 0, false, nil
	}
	file, err := s.File("CreatureFamily")
	if err != nil {
		return 0, false, err
	}
	record, found := file.Find(familyID)
	if !found {
		return 0, false, nil
	}
	mask, err := record.Uint32(7)
	return mask, err == nil, err
}

// CreatureFamilyName mirrors CreatureFamilyEntry.Name[locale]
// (DBCStructure.h:504, Name[16] at fields 10-25; enUS is field 10), the
// name Pet::CreateBaseAtCreature/CreateBaseAtCreatureInfo stamps on a
// tamed pet (Pet.cpp:797-800, 814-815).
func (s *Store) CreatureFamilyName(familyID uint32) (string, bool, error) {
	if familyID == 0 {
		return "", false, nil
	}
	file, err := s.File("CreatureFamily")
	if err != nil {
		return "", false, err
	}
	record, found := file.Find(familyID)
	if !found {
		return "", false, nil
	}
	name, err := record.String(10)
	return name, err == nil, err
}

// CreatureFamilyPetTalentType mirrors CreatureFamilyEntry.PetTalentType
// (DBCStructure.h:502, column 8): the hunter-pet talent tree index
// (ferocity/tenacity/cunning), or a negative value for non-hunter families.
// Player::LearnPetTalent (Player.cpp:25600-25606) rejects a null family row
// and any negative PetTalentType before the PetTalentMask gate.
func (s *Store) CreatureFamilyPetTalentType(familyID uint32) (int32, bool, error) {
	if familyID == 0 {
		return 0, false, nil
	}
	file, err := s.File("CreatureFamily")
	if err != nil {
		return 0, false, err
	}
	record, found := file.Find(familyID)
	if !found {
		return 0, false, nil
	}
	talentType, err := record.Int32(8)
	return talentType, err == nil, err
}

func (s *Store) CreatureFamilyScale(familyID uint32) (minScale float32, minScaleLevel uint32, maxScale float32, maxScaleLevel uint32, found bool, err error) {
	if familyID == 0 {
		return 0, 0, 0, 0, false, nil
	}
	file, err := s.File("CreatureFamily")
	if err != nil {
		return 0, 0, 0, 0, false, err
	}
	record, found := file.Find(familyID)
	if !found {
		return 0, 0, 0, 0, false, nil
	}
	// CreatureFamily.dbc field order: 0=ID, 1=MinScale, 2=MinScaleLevel,
	// 3=MaxScale, 4=MaxScaleLevel (DBCStructure.h).
	if minScale, err = record.Float32(1); err != nil {
		return 0, 0, 0, 0, false, err
	}
	var minLevel, maxLevel uint32
	if minLevel, err = record.Uint32(2); err != nil {
		return 0, 0, 0, 0, false, err
	}
	if maxScale, err = record.Float32(3); err != nil {
		return 0, 0, 0, 0, false, err
	}
	if maxLevel, err = record.Uint32(4); err != nil {
		return 0, 0, 0, 0, false, err
	}
	return minScale, minLevel, maxScale, maxLevel, true, nil
}

// CollisionHeight resolves Unit::GetCollisionHeight (Unit.cpp:14122-14146)
// over CreatureDisplayInfo/CreatureModelData: the mounted arm looks the
// mount display up softly (a miss falls through to the native arm, as in
// C++), while the native display/model are AssertEntry in C++ — Go
// returns the default height instead of crashing on a missing native row.
func (s *Store) CollisionHeight(mountDisplayID, nativeDisplayID uint32, mounted bool, objectScale float32) (float32, bool, error) {
	displays, err := s.File("CreatureDisplayInfo")
	if err != nil {
		return 0, false, err
	}
	models, err := s.File("CreatureModelData")
	if err != nil {
		return 0, false, err
	}
	loadModel := func(displayID uint32) (float32, float32, float32, float32, bool, error) {
		display, found := displays.Find(displayID)
		if !found {
			return 0, 0, 0, 0, false, nil
		}
		modelID, err := display.Uint32(1)
		if err != nil {
			return 0, 0, 0, 0, false, err
		}
		displayScale, err := display.Float32(4)
		if err != nil {
			return 0, 0, 0, 0, false, err
		}
		model, found := models.Find(modelID)
		if !found {
			return 0, 0, 0, 0, false, nil
		}
		modelScaleDBC, err := model.Float32(4)
		if err != nil {
			return 0, 0, 0, 0, false, err
		}
		collisionHeight, err := model.Float32(15)
		if err != nil {
			return 0, 0, 0, 0, false, err
		}
		mountHeight, err := model.Float32(16)
		if err != nil {
			return 0, 0, 0, 0, false, err
		}
		return modelScaleDBC, displayScale, collisionHeight, mountHeight, true, nil
	}
	nativeModelScale, nativeDisplayScale, nativeCollision, _, nativeFound, err := loadModel(nativeDisplayID)
	if err != nil {
		return 0, false, err
	}
	if !nativeFound {
		return CalculateCollisionHeight(false, objectScale, 0, 0, 0, 0), true, nil
	}
	height := CalculateCollisionHeight(false, objectScale, 0, nativeModelScale, nativeCollision, nativeDisplayScale)
	if mounted && mountDisplayID != 0 {
		_, _, _, mountHeight, found, mountErr := loadModel(mountDisplayID)
		if mountErr != nil {
			return 0, false, mountErr
		}
		if found {
			height = CalculateCollisionHeight(true, objectScale, mountHeight, nativeModelScale, nativeCollision, nativeDisplayScale)
		}
	}
	return height, true, nil
}

// DisplayIsInvisibleStalker mirrors the is_trigger derivation in
// ObjectMgr::LoadCreatureModelInfo (ObjectMgr.cpp:1653-1690):
// CreatureDisplayInfo.ModelID (field 1) -> CreatureModelData.ModelName
// (field 2, DBCStructure.h:514-518) contains "InvisibleStalker". A
// missing display or model row reads false, as C++ leaves is_trigger
// false then; there is no is_trigger DB column. found reports the
// CreatureDisplayInfo row itself: LoadCreatureModelInfo skips (no
// CreatureModelInfo at all) a DB row whose display id has none.
func (s *Store) DisplayIsInvisibleStalker(displayID uint32) (found, trigger bool) {
	displays, err := s.File("CreatureDisplayInfo")
	if err != nil {
		return false, false
	}
	display, found := displays.Find(displayID)
	if !found {
		return false, false
	}
	modelID, err := display.Uint32(1)
	if err != nil {
		return true, false
	}
	models, err := s.File("CreatureModelData")
	if err != nil {
		return true, false
	}
	model, found := models.Find(modelID)
	if !found {
		return true, false
	}
	name, err := model.String(2)
	return true, err == nil && strings.Contains(name, "InvisibleStalker")
}

// IsDisplayMountDisallowed mirrors the display-id arms of
// Unit::IsInDisallowedMountForm (Unit.cpp:9186-9200): a non-native display
// whose model lacks CREATURE_MODEL_DATA_FLAGS_CAN_MOUNT (0x80,
// DBCStructure.h:511) and whose display race lacks CHRRACES_FLAGS_CAN_MOUNT
// (0x04, DBCStructure.h:412) is disallowed, as is a display with no
// CreatureDisplayInfo row or no CreatureDisplayInfoExtra row. A missing
// model or race row is not disallowed — C++ skips the flag test when
// either pointer is null. The DBC field indices follow DBCStructure.h:
// CreatureDisplayInfo ModelID 1 / ExtendedDisplayInfoID 3,
// CreatureDisplayInfoExtra DisplayRaceID 1, CreatureModelData Flags 1.
// An error means a DBC file could not be loaded at all; the caller stays
// permissive then (terrain.go convention) — a missing file is a deployment
// gap, not a missing row.
func (s *Store) IsDisplayMountDisallowed(displayID uint32) (bool, error) {
	displays, err := s.File("CreatureDisplayInfo")
	if err != nil {
		return false, err
	}
	display, found := displays.Find(displayID)
	if !found {
		return true, nil
	}
	modelID, err := display.Uint32(1)
	if err != nil {
		return false, err
	}
	extraID, err := display.Uint32(3)
	if err != nil {
		return false, err
	}
	extras, err := s.File("CreatureDisplayInfoExtra")
	if err != nil {
		return false, err
	}
	extra, found := extras.Find(extraID)
	if !found {
		return true, nil
	}
	raceID, err := extra.Uint32(1)
	if err != nil {
		return false, err
	}
	models, err := s.File("CreatureModelData")
	if err != nil {
		return false, err
	}
	modelCanMount := true
	if model, found := models.Find(modelID); found {
		flags, err := model.Uint32(1)
		if err != nil {
			return false, err
		}
		modelCanMount = flags&0x80 != 0
	}
	raceCanMount := true
	if race, found, err := s.Race(raceID); err != nil {
		return false, err
	} else if found {
		raceCanMount = race.Flags&0x04 != 0
	}
	return !modelCanMount && !raceCanMount, nil
}

func (s *Store) WMOArea(root, adt, group int32) (uint32, bool, error) {
	s.wmoAreaOnce.Do(func() {
		s.wmoAreas = make(map[wmoAreaKey]wmoAreaEntry)
		file, err := s.File("WMOAreaTable")
		if err != nil {
			s.wmoAreaErr = err
			return
		}
		for i := 0; i < file.Records(); i++ {
			record, recordErr := file.Record(i)
			if recordErr != nil {
				continue
			}
			wmoID, wmoErr := record.Int32(1)
			nameSetID, nameErr := record.Int32(2)
			groupID, groupErr := record.Int32(3)
			flags, flagsErr := record.Uint32(9)
			areaID, areaErr := record.Uint32(10)
			if wmoErr == nil && nameErr == nil && groupErr == nil && flagsErr == nil && areaErr == nil {
				s.wmoAreas[wmoAreaKey{root: wmoID, adt: nameSetID, group: groupID}] = wmoAreaEntry{areaID: areaID, flags: flags}
			}
		}
	})
	if s.wmoAreaErr != nil {
		return 0, false, s.wmoAreaErr
	}
	entry, found := s.wmoAreas[wmoAreaKey{root: root, adt: adt, group: group}]
	return entry.areaID, found, nil
}

// WMOAreaEntry is GetWMOAreaTableEntryByTripple (DBCStores.cpp:706-713):
// the WMOAreaTable row for a root/ADT/group triple, including rows whose
// AreaTableID is zero, whose Flags still govern outdoors.
func (s *Store) WMOAreaEntry(root, adt, group int32) (uint32, uint32, bool, error) {
	areaID, found, err := s.WMOArea(root, adt, group)
	if err != nil || !found {
		return areaID, 0, found, err
	}
	return areaID, s.wmoAreas[wmoAreaKey{root: root, adt: adt, group: group}].flags, true, nil
}

func (s *Store) Race(id uint32) (Race, bool, error) {
	file, err := s.File("ChrRaces")
	if err != nil {
		return Race{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return Race{}, false, nil
	}
	flags, err := record.Uint32(1)
	if err != nil {
		return Race{}, false, err
	}
	factionID, err := record.Uint32(2)
	if err != nil {
		return Race{}, false, err
	}
	maleDisplayID, err := record.Uint32(4)
	if err != nil {
		return Race{}, false, err
	}
	femaleDisplayID, err := record.Uint32(5)
	if err != nil {
		return Race{}, false, err
	}
	cinematic, _ := record.Uint32(12)
	resSickness, _ := record.Uint32(9)
	creatureType, _ := record.Uint32(8)
	alliance, err := record.Uint32(13)
	if err != nil {
		return Race{}, false, err
	}
	requiredExpansion, err := record.Uint32(68)
	if err != nil {
		return Race{}, false, err
	}
	return Race{ID: id, Flags: flags, FactionID: factionID, MaleDisplayID: maleDisplayID, FemaleDisplayID: femaleDisplayID, CreatureType: creatureType, ResSicknessSpellID: resSickness, CinematicSequence: cinematic, Alliance: alliance, RequiredExpansion: requiredExpansion}, true, nil
}

// ValidateAppearance mirrors Player::ValidateAppearance (Player.cpp:27097):
// each matched CharSections entry must clear the death-knight-exclusive
// flag for non-DKs, and when create is true (character creation/customize
// paths, e.g. CharacterHandler.cpp:1407) it must also carry
// SECTION_FLAG_PLAYER (0x01, DBCStructure.h:319) — barbershop-only sections
// are rejected there. The barber (CharacterHandler.cpp:1296) passes
// create=false.
func (s *Store) ValidateAppearance(race, class, gender, hairID, hairColor, faceID, facialHair, skinColor uint8, create bool) (bool, bool, error) {
	sections, err := s.File("CharSections")
	if err != nil {
		return true, false, err
	}
	facial, err := s.File("CharacterFacialHairStyles")
	if err != nil {
		return true, false, err
	}
	sectionValid := func(sectionType, variation, color uint32) bool {
		for index := 0; index < sections.Records(); index++ {
			record, recordErr := sections.Record(index)
			if recordErr != nil {
				continue
			}
			r, rErr := record.Uint32(1)
			g, gErr := record.Uint32(2)
			base, baseErr := record.Uint32(3)
			flags, flagsErr := record.Uint32(7)
			variationIndex, variationErr := record.Uint32(8)
			colorIndex, colorErr := record.Uint32(9)
			if rErr == nil && gErr == nil && baseErr == nil && flagsErr == nil && variationErr == nil && colorErr == nil && r == uint32(race) && g == uint32(gender) && base == sectionType && variationIndex == variation && colorIndex == color {
				if class != 6 && flags&0x04 != 0 {
					return false
				}
				if create && flags&0x01 == 0 {
					return false
				}
				return true
			}
		}
		return false
	}
	if !sectionValid(0, 0, uint32(skinColor)) || !sectionValid(1, uint32(faceID), uint32(skinColor)) || !sectionValid(3, uint32(hairID), uint32(hairColor)) {
		return false, true, nil
	}
	excludeFacial := race == 6 || race == 11 || (gender == 1 && race != 4 && race != 5)
	if !excludeFacial && !sectionValid(2, uint32(facialHair), uint32(hairColor)) {
		return false, true, nil
	}
	for index := 0; index < facial.Records(); index++ {
		record, recordErr := facial.Record(index)
		if recordErr != nil {
			continue
		}
		r, rErr := record.Uint32(0)
		g, gErr := record.Uint32(1)
		v, vErr := record.Uint32(2)
		if rErr == nil && gErr == nil && vErr == nil && r == uint32(race) && g == uint32(gender) && v == uint32(facialHair) {
			return true, true, nil
		}
	}
	return false, true, nil
}

type BarberShopStyleEntry struct {
	ID   uint32
	Type uint32
	Race uint32
	Sex  uint32
	Data uint32
}

func (s *Store) BarberShopStyle(id uint32) (BarberShopStyleEntry, bool, error) {
	file, err := s.File("BarberShopStyle")
	if err != nil {
		return BarberShopStyleEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return BarberShopStyleEntry{}, false, nil
	}
	styleType, err := record.Uint32(1)
	if err != nil {
		return BarberShopStyleEntry{}, false, err
	}
	race, err := record.Uint32(37)
	if err != nil {
		return BarberShopStyleEntry{}, false, err
	}
	sex, err := record.Uint32(38)
	if err != nil {
		return BarberShopStyleEntry{}, false, err
	}
	data, err := record.Uint32(39)
	if err != nil {
		return BarberShopStyleEntry{}, false, err
	}
	return BarberShopStyleEntry{ID: id, Type: styleType, Race: race, Sex: sex, Data: data}, true, nil
}

func (s *Store) Class(id uint32) (Class, bool, error) {
	file, err := s.File("ChrClasses")
	if err != nil {
		return Class{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return Class{}, false, nil
	}
	spellClassSet, err := record.Uint32(56)
	if err != nil {
		return Class{}, false, err
	}
	cinematic, err := record.Uint32(58)
	if err != nil {
		return Class{}, false, err
	}
	requiredExpansion, err := record.Uint32(59)
	if err != nil {
		return Class{}, false, err
	}
	return Class{ID: id, SpellClassSet: spellClassSet, CinematicSequence: cinematic, RequiredExpansion: requiredExpansion}, true, nil
}

func (s *Store) Reputation(id uint32, race, class uint8) (Reputation, bool, error) {
	file, err := s.File("Faction")
	if err != nil {
		return Reputation{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return Reputation{}, false, nil
	}
	list, err := record.Int32(1)
	if err != nil {
		return Reputation{}, false, err
	}
	rep := Reputation{ID: id, ReputationList: list}
	if list < 0 {
		return rep, true, nil
	}
	raceMask := uint32(1) << uint(race-1)
	classMask := uint32(1) << uint(class-1)
	for i := 0; i < 4; i++ {
		raceMaskValue, raceErr := record.Uint32(2 + i)
		classMaskValue, classErr := record.Uint32(6 + i)
		base, baseErr := record.Int32(10 + i)
		flags, flagsErr := record.Uint32(14 + i)
		if raceErr != nil || classErr != nil || baseErr != nil || flagsErr != nil {
			return Reputation{}, false, fmt.Errorf("read faction %d reputation masks: %w", id, firstDBCError(raceErr, classErr, baseErr, flagsErr))
		}
		if (raceMaskValue&raceMask != 0 || (raceMaskValue == 0 && classMaskValue != 0)) && (classMaskValue&classMask != 0 || classMaskValue == 0) {
			rep.BaseStanding = base
			rep.DefaultFlags = uint8(flags)
			break
		}
	}
	return rep, true, nil
}

// FactionParent carries the Faction.dbc parent-spillover columns
// (DBCStructure.h:658): field 18 ParentFactionID, 19-20 ParentFactionMod
// ([0] incoming rate, [1] outgoing rate), 21-22 ParentFactionCap ([0] the
// highest rank profiting from incoming spillover).
type FactionParent struct {
	ID       uint32
	ParentID uint32
	ModIn    float32
	ModOut   float32
	CapIn    uint32
	CapOut   uint32
}

func (s *Store) FactionParent(id uint32) (FactionParent, bool, error) {
	file, err := s.File("Faction")
	if err != nil {
		return FactionParent{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return FactionParent{}, false, nil
	}
	parent := FactionParent{ID: id}
	if parent.ParentID, err = record.Uint32(18); err != nil {
		return FactionParent{}, false, err
	}
	if parent.ModIn, err = record.Float32(19); err != nil {
		return FactionParent{}, false, err
	}
	if parent.ModOut, err = record.Float32(20); err != nil {
		return FactionParent{}, false, err
	}
	if parent.CapIn, err = record.Uint32(21); err != nil {
		return FactionParent{}, false, err
	}
	if parent.CapOut, err = record.Uint32(22); err != nil {
		return FactionParent{}, false, err
	}
	return parent, true, nil
}

// FactionTeamMembers mirrors the sFactionTeamMap build
// (DBCStores.cpp:424-430): every faction whose ParentFactionID names
// parentID, in DBC record order.
func (s *Store) FactionTeamMembers(parentID uint32) ([]uint32, error) {
	file, err := s.File("Faction")
	if err != nil {
		return nil, err
	}
	var members []uint32
	for index := 0; index < file.Records(); index++ {
		record, recordErr := file.Record(index)
		if recordErr != nil {
			continue
		}
		id, idErr := record.Uint32(0)
		if idErr != nil {
			continue
		}
		parent, parentErr := record.Uint32(18)
		if parentErr != nil || parent != parentID {
			continue
		}
		members = append(members, id)
	}
	return members, nil
}

func (s *Store) Reputations(race, class uint8) ([]Reputation, error) {
	file, err := s.File("Faction")
	if err != nil {
		return nil, err
	}
	result := make([]Reputation, 0, 128)
	for index := 0; index < file.Records(); index++ {
		record, recordErr := file.Record(index)
		if recordErr != nil {
			continue
		}
		id, idErr := record.Uint32(0)
		if idErr != nil {
			continue
		}
		reputation, found, repErr := s.Reputation(id, race, class)
		if repErr != nil {
			return nil, repErr
		}
		if found && reputation.ReputationList >= 0 && reputation.ReputationList < 128 {
			result = append(result, reputation)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ReputationList < result[j].ReputationList })
	return result, nil
}

func (s *Store) FactionTemplate(id uint32) (FactionTemplate, bool, error) {
	file, err := s.File("FactionTemplate")
	if err != nil {
		return FactionTemplate{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return FactionTemplate{}, false, nil
	}
	template := FactionTemplate{ID: id}
	values := []*uint32{&template.Faction, &template.Flags, &template.FactionGroup, &template.FriendGroup, &template.EnemyGroup}
	for field, destination := range values {
		if *destination, err = record.Uint32(field + 1); err != nil {
			return FactionTemplate{}, false, err
		}
	}
	for index := range template.Enemies {
		if template.Enemies[index], err = record.Uint32(6 + index); err != nil {
			return FactionTemplate{}, false, err
		}
		if template.Friends[index], err = record.Uint32(10 + index); err != nil {
			return FactionTemplate{}, false, err
		}
	}
	return template, true, nil
}

func firstDBCError(errors ...error) error {
	for _, err := range errors {
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) CharStartOutfit(race, class, gender uint8) ([]uint32, error) {
	file, err := s.File("CharStartOutfit")
	if err != nil {
		return nil, err
	}
	for i := 0; i < int(file.RecordCount); i++ {
		record, err := file.Record(i)
		if err != nil {
			continue
		}
		data := record.Data()
		if len(data) >= 104 && file.RecordSize == 296 {
			// In 3.3.5a CharStartOutfit.dbc (format dbbbXiiii...):
			// Offset 0..3: ID (uint32)
			// Offset 4: Race (uint8)
			// Offset 5: Class (uint8)
			// Offset 6: Gender (uint8)
			// Offset 7: OutfitID (uint8)
			// Offset 8..103: 24 Item IDs (int32)
			r := data[4]
			c := data[5]
			g := data[6]
			if r == race && c == class && g == gender {
				var items []uint32
				for j := 0; j < 24; j++ {
					offset := 8 + j*4
					itemID := int32(binary.LittleEndian.Uint32(data[offset : offset+4]))
					if itemID > 0 {
						items = append(items, uint32(itemID))
					}
				}
				return items, nil
			}
		} else {
			r, _ := record.Uint32(1)
			c, _ := record.Uint32(2)
			g, _ := record.Uint32(3)
			if uint8(r) == race && uint8(c) == class && uint8(g) == gender {
				var items []uint32
				for j := 5; j <= 28; j++ {
					itemID, err := record.Int32(j)
					if err == nil && itemID > 0 {
						items = append(items, uint32(itemID))
					}
				}
				return items, nil
			}
		}
	}
	return nil, nil
}

func (s *Store) Spell(id uint32) (Spell, bool, error) {
	spell, ok, err := s.spell(id)
	if err != nil || !ok {
		return Spell{}, false, err
	}
	// Positivity is computed once per spell and memoized, mirroring the
	// SpellInfo constructor running _InitializeSpellPositivity at load
	// (SpellInfo.cpp:3848-3886); the value is a pure function of DBC data,
	// so the cache is behavior-identical to recomputing. The lock is not
	// held across the computation: the trigger arm's s.spell lookup takes
	// s.mu internally. The binary-spell and can-crit custom attributes
	// (SpellMgr::LoadSpellInfoCustomAttributes, SpellMgr.cpp:2755-2825 and
	// 2676-2690/2910-2941) are computed in the same memoized block; the
	// cache holds the full AttributesCu word, not just the positivity bits.
	s.positivityMu.RLock()
	cu, cached := s.positivity[id]
	s.positivityMu.RUnlock()
	if !cached {
		visiting := map[[2]uint32]bool{}
		lookup := func(triggerID uint32) (Spell, bool) {
			triggered, ok, err := s.spell(triggerID)
			if err != nil || !ok {
				return Spell{}, false
			}
			return triggered, true
		}
		initializeSpellBinaryFlag(&spell)
		s.initializeCustomAttributes(&spell)
		initializeSpellPositivity(&spell, func(triggerID uint32) (Spell, bool) {
			switch {
			case triggerID == id:
				return spell, true
			case triggerID < id:
				triggered, ok, err := s.Spell(triggerID)
				return triggered, ok && err == nil
			}
			return lookup(triggerID)
		}, visiting)
		s.finishCustomAttributes(&spell)
		initializeSpellCanCrit(&spell, lookup)
		cu = spell.AttributesCu
		s.positivityMu.Lock()
		if s.positivity == nil {
			s.positivity = make(map[uint32]uint32)
		}
		s.positivity[id] = cu
		s.positivityMu.Unlock()
	} else {
		spell.AttributesCu = cu
		if cu&spellAttr0CuSchoolNormalMagic != 0 {
			spell.SchoolMask &^= spellSchoolMaskNormal
		}
	}
	return spell, true, nil
}

// spell parses one Spell.dbc record without positivity initialization; the
// trigger arm evaluates triggered spells per-effect with the shared
// visiting set, exactly like _isPositiveEffectImpl's recursion.
func (s *Store) decodeSpell(id uint32) (Spell, bool, error) {
	file, err := s.File("Spell")
	if err != nil {
		return Spell{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return Spell{}, false, nil
	}
	spell := Spell{ID: id, EquippedItemClass: -1}
	values := []struct {
		field int
		dest  *uint32
	}{
		{1, &spell.Category},   // Spell.dbc field 1 = Category (DBCStructure.h:1391)
		{2, &spell.DispelType}, // Spell.dbc field 2 = DispelType (DBCStructure.h:1394)
		{3, &spell.Mechanic},   // Spell.dbc field 3 = Mechanic (DBCStructure.h:1395)
		{4, &spell.Attributes},
		{208, &spell.SpellFamilyName},
		{209, &spell.SpellFamilyFlags[0]},
		{210, &spell.SpellFamilyFlags[1]},
		{211, &spell.SpellFamilyFlags[2]},
		{133, &spell.SpellIconID}, // Spell.dbc field 133 = SpellIconID (DBCStructure.h:1465)
		{225, &spell.SchoolMask},  // Spell.dbc field 225 = SchoolMask (DBCStructure.h:1492)
		{16, &spell.Targets},
		{19, &spell.FacingCasterFlags}, // Spell.dbc field 19 = FacingCasterFlags (DBCStructure.h:1409)
		{28, &spell.CastingTimeIndex},
		{29, &spell.RecoveryTime},
		{36, &spell.ProcCharges},
		{49, &spell.StackAmount},
		{50, &spell.Totem[0]}, // Spell.dbc field 50 = Totem[0] (DBCStructure.h:1441)
		{51, &spell.Totem[1]}, // Spell.dbc field 51 = Totem[1] (DBCStructure.h:1441)
		{41, &spell.PowerType},
		{42, &spell.ManaCost},
		{43, &spell.ManaCostPerLevel},      // Spell.dbc field 43 = ManaCostPerLevel (DBCStructure.h:1434)
		{45, &spell.ManaPerSecondPerLevel}, // Spell.dbc field 45 = ManaPerSecondPerLevel (DBCStructure.h:1436)
		{204, &spell.ManaCostPct},          // Spell.dbc field 204 = ManaCostPct (DBCStructure.h:1476)
		{46, &spell.RangeIndex},
		{5, &spell.AttributesEx},            // Spell.dbc field 5 = AttributesEx (DBCStructure.h:1397)
		{6, &spell.AttributesEx1},           // Spell.dbc field 6 = AttributesExB (DBCStructure.h:1398)
		{7, &spell.AttributesEx3},           // Spell.dbc field 7 = AttributesExC (DBCStructure.h:1399)
		{8, &spell.AttributesEx4},           // Spell.dbc field 8 = AttributesExD (DBCStructure.h:1402)
		{9, &spell.AttributesEx5},           // Spell.dbc field 9 = AttributesExE (DBCStructure.h:1403)
		{10, &spell.AttributesEx6},          // Spell.dbc field 10 = AttributesExF (DBCStructure.h:1403)
		{11, &spell.AttributesEx7},          // Spell.dbc field 11 = AttributesExG (DBCStructure.h:1403)
		{12, &spell.ShapeshiftMask[0]},      // Spell.dbc field 12 = ShapeshiftMask[0] (DBCStructure.h:1404)
		{13, &spell.ShapeshiftMask[1]},      // Spell.dbc field 13 = ShapeshiftMask[1] (DBCStructure.h:1404)
		{14, &spell.ShapeshiftExclude[0]},   // Spell.dbc field 14 = ShapeshiftExclude[0] (DBCStructure.h:1405)
		{15, &spell.ShapeshiftExclude[1]},   // Spell.dbc field 15 = ShapeshiftExclude[1] (DBCStructure.h:1405)
		{18, &spell.RequiresSpellFocus},     // Spell.dbc field 18 = RequiresSpellFocus (DBCStructure.h:1408)
		{20, &spell.CasterAuraState},        // Spell.dbc field 20 = CasterAuraState (DBCStructure.h:1410)
		{21, &spell.TargetAuraState},        // Spell.dbc field 21 = TargetAuraState (DBCStructure.h:1411)
		{22, &spell.ExcludeCasterAuraState}, // Spell.dbc field 22 = ExcludeCasterAuraState (DBCStructure.h:1412)
		{23, &spell.ExcludeTargetAuraState}, // Spell.dbc field 23 = ExcludeTargetAuraState (DBCStructure.h:1413)
		{34, &spell.ProcTypeMask},           // Spell.dbc field 34 = ProcTypeMask (DBCStructure.h:1424)
		{35, &spell.ProcChance},             // Spell.dbc field 35 = ProcChance (DBCStructure.h:1425)
		{44, &spell.ManaPerSecond},          // Spell.dbc field 44 = ManaPerSecond (DBCStructure.h:1435)
		{17, &spell.TargetCreatureType},     // Spell.dbc field 17 = TargetCreatureType (DBCStructure.h:1407)
		{24, &spell.CasterAuraSpell},        // Spell.dbc field 24 = CasterAuraSpell (DBCStructure.h:1414)
		{25, &spell.TargetAuraSpell},        // Spell.dbc field 25 = TargetAuraSpell (DBCStructure.h:1415)
		{26, &spell.ExcludeCasterAuraSpell}, // Spell.dbc field 26 = ExcludeCasterAuraSpell (DBCStructure.h:1416)
		{27, &spell.ExcludeTargetAuraSpell}, // Spell.dbc field 27 = ExcludeTargetAuraSpell (DBCStructure.h:1417)
		{30, &spell.CategoryRecoveryTime},   // Spell.dbc field 30 = CategoryRecoveryTime (DBCStructure.h:1420)
		{31, &spell.InterruptFlags},         // DBCStructure.h:1421
		{32, &spell.AuraInterruptFlags},     // DBCStructure.h:1422
		{33, &spell.ChannelInterrupt},
		{40, &spell.DurationIndex},
		{39, &spell.SpellLevel},
		{37, &spell.MaxLevel},
		{38, &spell.BaseLevel},
		{214, &spell.PreventionType},           // Spell.dbc field 214 = PreventionType (DBCStructure.h:1484)
		{207, &spell.MaxTargetLevel},           // Spell.dbc field 207 = MaxTargetLevel (DBCStructure.h:1479)
		{212, &spell.MaxTargets},               // Spell.dbc field 212 = MaxTargets (DBCStructure.h:1483)
		{213, &spell.DefenseType},              // Spell.dbc field 213 = DefenseType (DBCStructure.h:1484)
		{226, &spell.RuneCostID},               // Spell.dbc field 226 = RuneCostID (DBCStructure.h:1490)
		{222, &spell.RequiredTotemCategory[0]}, // Spell.dbc field 222 = RequiredTotemCategoryID[0] (DBCStructure.h:1487)
		{223, &spell.RequiredTotemCategory[1]}, // Spell.dbc field 223 = RequiredTotemCategoryID[1] (DBCStructure.h:1487)
		{205, &spell.StartRecoveryCategory},    // Spell.dbc field 205 = StartRecoveryCategory
		{206, &spell.StartRecoveryTime},        // Spell.dbc field 206 = StartRecoveryTime
		{131, &spell.SpellVisual[0]},           // Spell.dbc field 131 = SpellVisualID[0] (DBCStructure.h:1464)
		{132, &spell.SpellVisual[1]},           // Spell.dbc field 132 = SpellVisualID[1] (DBCStructure.h:1464)
		{135, &spell.Priority},
	}
	for _, value := range values {
		if *value.dest, err = record.Uint32(value.field); err != nil {
			return Spell{}, false, err
		}
	}
	if areaGroupID, areaGroupErr := record.Int32(224); areaGroupErr == nil {
		spell.AreaGroupID = areaGroupID
	}
	if itemClass, itemErr := record.Int32(68); itemErr == nil {
		spell.EquippedItemClass = itemClass
	}
	if subClass, subErr := record.Uint32(69); subErr == nil {
		spell.EquippedItemSubClass = subClass
	}
	if invTypes, invErr := record.Uint32(70); invErr == nil {
		spell.EquippedItemInvTypes = invTypes
	}
	if speed, speedErr := record.Float32(47); speedErr == nil {
		spell.Speed = speed
	}
	for i := range spell.Effects {
		effect, err := record.Uint32(71 + i)
		if err != nil {
			return Spell{}, false, err
		}
		dieSides, err := record.Int32(74 + i)
		if err != nil {
			return Spell{}, false, err
		}
		realPointsPerLevel, err := record.Float32(77 + i)
		if err != nil {
			return Spell{}, false, err
		}
		basePoints, err := record.Int32(80 + i)
		if err != nil {
			return Spell{}, false, err
		}
		effectMechanic, err := record.Uint32(83 + i)
		if err != nil {
			return Spell{}, false, err
		}
		aura, err := record.Uint32(95 + i)
		if err != nil {
			return Spell{}, false, err
		}
		implicitTargetA, err := record.Uint32(86 + i)
		if err != nil {
			return Spell{}, false, err
		}
		implicitTargetB, err := record.Uint32(89 + i)
		if err != nil {
			return Spell{}, false, err
		}
		radiusIndex, err := record.Uint32(92 + i)
		if err != nil {
			return Spell{}, false, err
		}
		miscValue, err := record.Int32(110 + i)
		if err != nil {
			return Spell{}, false, err
		}
		miscValueB, err := record.Int32(113 + i)
		if err != nil {
			return Spell{}, false, err
		}
		auraPeriod, err := record.Uint32(98 + i) // EffectAuraPeriod, DBCStructure.h:1492 area (98-100)
		if err != nil {
			return Spell{}, false, err
		}
		amplitude, err := record.Float32(101 + i)
		if err != nil {
			return Spell{}, false, err
		}
		triggerSpell, err := record.Uint32(116 + i)
		if err != nil {
			return Spell{}, false, err
		}
		itemType, err := record.Uint32(107 + i)
		if err != nil {
			return Spell{}, false, err
		}
		chainTargets, err := record.Uint32(104 + i)
		if err != nil {
			return Spell{}, false, err
		}
		pointsPerCombo, err := record.Float32(119 + i)
		if err != nil {
			return Spell{}, false, err
		}
		chainAmplitude, err := record.Float32(216 + i) // EffectChainAmplitude (DBCStructure.h:1486)
		if err != nil {
			return Spell{}, false, err
		}
		bonusCoefficient, err := record.Float32(229 + i) // EffectBonusCoefficient (DBCStructure.h:1492)
		if err != nil {
			return Spell{}, false, err
		}
		var spellClassMask [3]uint32 // EffectSpellClassMask (DBCStructure.h:1473), fields 122-130
		for j := range spellClassMask {
			spellClassMask[j], err = record.Uint32(122 + 3*i + j)
			if err != nil {
				return Spell{}, false, err
			}
		}
		spell.Effects[i] = SpellEffect{Index: uint8(i), Effect: effect, BasePoints: basePoints, DieSides: dieSides, RealPointsPerLevel: realPointsPerLevel, Mechanic: effectMechanic, Aura: aura, AuraPeriod: auraPeriod, Amplitude: amplitude, ImplicitTargetA: implicitTargetA, ImplicitTargetB: implicitTargetB, RadiusIndex: radiusIndex, MiscValue: miscValue, MiscValueB: miscValueB, TriggerSpell: triggerSpell, ChainTargets: chainTargets, ItemType: itemType, PointsPerCombo: pointsPerCombo, SpellClassMask: spellClassMask, ChainAmplitude: chainAmplitude, BonusCoefficient: bonusCoefficient}
		// SpellMgr.cpp:4962 — the 30-second special-aura cadence: a
		// SPELL_AURA_MOD_ATTACK_POWER_OF_ARMOR (285) aura effect ticks every
		// 30s regardless of the DBC amplitude so that
		// AuraEffect::HandleModAttackPowerOfArmorAuraTick
		// (SpellAuraEffects.cpp:5635-5641) recomputes the armor-derived
		// amount. The C++ patch overwrites unconditionally; mirror it.
		if effect == spellEffectApplyAura && aura == 285 {
			spell.Effects[i].AuraPeriod = 30 * 1000
		}
	}
	for i := range spell.Reagent {
		reagent, err := record.Int32(52 + i) // Reagent, DBCStructure.h:1441 (52-59)
		if err != nil {
			return Spell{}, false, err
		}
		spell.Reagent[i] = reagent
		count, err := record.Uint32(60 + i) // ReagentCount, DBCStructure.h:1442 (60-67)
		if err != nil {
			return Spell{}, false, err
		}
		spell.ReagentCount[i] = count
	}
	activeIconID, err := record.Uint32(134)
	if err != nil {
		return Spell{}, false, err
	}
	s.correctSpell(&spell, activeIconID)
	return spell, true, nil
}

func (s *Store) SpellStackableWithRanks(id uint32) (bool, bool, error) {
	spell, found, err := s.Spell(id)
	if err != nil || !found {
		return false, found, err
	}
	if spell.Attributes&0x40 != 0 || spell.PowerType != 0 && spell.PowerType != 0xFFFFFFFE {
		return false, true, nil
	}
	for _, effect := range spell.Effects {
		if effect.Effect != 118 {
			continue
		}
		skill := uint32(effect.MiscValue)
		if skill == 129 || skill == 185 || skill == 356 || skill == 762 {
			return false, true, nil
		}
		category, skillFound, skillErr := s.SkillLineCategory(skill)
		if skillErr != nil {
			return false, false, skillErr
		}
		if skillFound && category == 11 {
			return false, true, nil
		}
	}
	abilities, found, err := s.SkillLineAbilities(id)
	if err != nil {
		return false, false, err
	}
	if found {
		for _, ability := range abilities {
			if ability.AcquireMethod == 1 && ability.MinSkillLineRank > 0 {
				return false, true, nil
			}
		}
	}
	for _, effect := range spell.Effects {
		if spell.SpellFamilyName == 10 && effect.Effect == 65 || spell.SpellFamilyName == 7 && effect.Effect == 6 && effect.Aura == 36 {
			return false, true, nil
		}
	}
	return true, true, nil
}

func (s *Store) SpellCastTime(id uint32) (int32, bool, error) {
	if id == 0 {
		return 0, true, nil
	}
	file, err := s.File("SpellCastTimes")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	base, err := record.Int32(1)
	if err != nil {
		return 0, false, err
	}
	return base, true, nil
}

type SpellRuneCost struct {
	ID         uint32
	RuneCost   [3]uint32
	RunicPower uint32
}

func (s *Store) SpellRuneCost(id uint32) (SpellRuneCost, bool, error) {
	if id == 0 {
		return SpellRuneCost{}, true, nil
	}
	file, err := s.File("SpellRuneCost")
	if err != nil {
		return SpellRuneCost{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return SpellRuneCost{}, false, nil
	}
	cost := SpellRuneCost{ID: id}
	for i := 0; i < 3; i++ {
		if cost.RuneCost[i], err = record.Uint32(1 + i); err != nil {
			return SpellRuneCost{}, false, err
		}
	}
	if cost.RunicPower, err = record.Uint32(4); err != nil {
		return SpellRuneCost{}, false, err
	}
	return cost, true, nil
}

type TotemCategory struct {
	ID                uint32
	TotemCategoryType uint32
	TotemCategoryMask uint32
}

// SummonProperties mirrors SummonPropertiesEntry (DBCStructure.h:1653-1662).
type SummonProperties struct {
	ID      uint32 // SummonProperties.dbc field 0 = ID (DBCStructure.h:1656)
	Control uint32 // SummonProperties.dbc field 1 = Control (DBCStructure.h:1657)
	Faction uint32 // SummonProperties.dbc field 2 = Faction (DBCStructure.h:1658)
	Title   uint32 // SummonProperties.dbc field 3 = Title (DBCStructure.h:1659)
	Slot    uint32 // SummonProperties.dbc field 4 = Slot (DBCStructure.h:1660)
	Flags   uint32 // SummonProperties.dbc field 5 = Flags (DBCStructure.h:1661)
}

func (s *Store) SummonProperties(id uint32) (SummonProperties, bool, error) {
	if id == 0 {
		return SummonProperties{}, false, nil
	}
	file, err := s.File("SummonProperties")
	if err != nil {
		return SummonProperties{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return SummonProperties{}, false, nil
	}
	props := SummonProperties{ID: id}
	if props.Control, err = record.Uint32(1); err != nil {
		return SummonProperties{}, false, err
	}
	if props.Faction, err = record.Uint32(2); err != nil {
		return SummonProperties{}, false, err
	}
	if props.Title, err = record.Uint32(3); err != nil {
		return SummonProperties{}, false, err
	}
	if props.Slot, err = record.Uint32(4); err != nil {
		return SummonProperties{}, false, err
	}
	if props.Flags, err = record.Uint32(5); err != nil {
		return SummonProperties{}, false, err
	}
	// SpellMgr::LoadSpellInfoCorrections (SpellMgr.cpp:5011-5014) patches
	// these rows at load: 121 and 647 summon Totems (shaman totems, spell
	// 52893) and 628 (Hungry Plaguehound) is a PET summon, whatever the
	// DBC rows carry.
	if props.ID == 121 || props.ID == 647 {
		props.Title = 4 // SUMMON_TYPE_TOTEM
	}
	if props.ID == 628 {
		props.Control = 2 // SUMMON_CATEGORY_PET
	}
	return props, true, nil
}

func (s *Store) TotemCategory(id uint32) (TotemCategory, bool, error) {
	if id == 0 {
		return TotemCategory{}, true, nil
	}
	file, err := s.File("TotemCategory")
	if err != nil {
		return TotemCategory{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return TotemCategory{}, false, nil
	}
	category := TotemCategory{ID: id}
	if category.TotemCategoryType, err = record.Uint32(18); err != nil {
		return TotemCategory{}, false, err
	}
	if category.TotemCategoryMask, err = record.Uint32(19); err != nil {
		return TotemCategory{}, false, err
	}
	return category, true, nil
}

func (s *Store) SpellDifficulty(id uint32, difficulty uint32) (uint32, bool, error) {
	if id == 0 {
		return 0, true, nil
	}
	file, err := s.File("SpellDifficulty")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	if difficulty > 3 {
		difficulty = 0
	}
	spellID, err := record.Uint32(1 + int(difficulty))
	if err != nil {
		return 0, false, err
	}
	return spellID, true, nil
}

// SpellDifficultyIDForSpell mirrors the reverse map SpellMgr builds at load
// (DBCStores.cpp:503-523, SpellMgr::SetSpellDifficultyId): every spell id
// appearing as a DifficultySpellID in a SpellDifficulty row maps to that
// row's entry id. Built once by scanning the DBC (MapDifficulty precedent);
// last row wins on duplicates, matching C++'s override. The
// spelldifficulty_dbc rows arrive through AddCustomRecords. A missing DBC file leaves the map empty and
// every lookup misses, degrading callers to the source spell.
func (s *Store) SpellDifficultyIDForSpell(spellID uint32) (uint32, bool, error) {
	if spellID == 0 {
		return 0, false, nil
	}
	s.spellDifficultyOnce.Do(func() {
		s.spellDifficultyIDs = make(map[uint32]uint32)
		file, err := s.File("SpellDifficulty")
		if err != nil {
			return
		}
		for index := 0; index < file.Records(); index++ {
			record, err := file.Record(index)
			if err != nil {
				continue
			}
			entryID, err := record.Uint32(0)
			if err != nil || entryID == 0 {
				continue
			}
			// C++ validates every leg against the Spell store
			// (DBCStores.cpp:507-513): a leg <= 0 or naming no spell
			// loads as 0, and a row whose 10N/25N legs are both
			// unset is skipped outright (:514-515). Fields are
			// int32 in the DBC, so a negative leg must read <= 0
			// rather than wrap through Uint32.
			var variants [4]int32
			for field := 1; field <= 4; field++ {
				v, err := record.Int32(field)
				if err != nil || v <= 0 {
					continue
				}
				if _, ok, serr := s.spell(uint32(v)); serr != nil || !ok {
					continue
				}
				variants[field-1] = v
			}
			if variants[0] <= 0 || variants[1] <= 0 {
				continue
			}
			for _, variant := range variants {
				if variant > 0 {
					s.spellDifficultyIDs[uint32(variant)] = entryID
				}
			}
		}
	})
	id, found := s.spellDifficultyIDs[spellID]
	return id, found, nil
}

func (s *Store) SpellCategory(id uint32) (uint32, bool, error) {
	if id == 0 {
		return 0, true, nil
	}
	file, err := s.File("SpellCategory")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	flags, err := record.Uint32(1)
	if err != nil {
		return 0, false, err
	}
	return flags, true, nil
}

type LockEntry struct {
	ID    uint32
	Type  [8]uint32
	Index [8]uint32
	Skill [8]uint32
}

func (s *Store) Lock(id uint32) (LockEntry, bool, error) {
	if id == 0 {
		return LockEntry{}, true, nil
	}
	file, err := s.File("Lock")
	if err != nil {
		return LockEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return LockEntry{}, false, nil
	}
	entry := LockEntry{ID: id}
	for i := 0; i < 8; i++ {
		if entry.Type[i], err = record.Uint32(1 + i); err != nil {
			return LockEntry{}, false, err
		}
		if entry.Index[i], err = record.Uint32(9 + i); err != nil {
			return LockEntry{}, false, err
		}
		if entry.Skill[i], err = record.Uint32(17 + i); err != nil {
			return LockEntry{}, false, err
		}
	}
	if id == 36 {
		entry.Type[2] = 0
	}
	return entry, true, nil
}

func (s *Store) MailTemplate(id uint32) (string, bool, error) {
	if id == 0 {
		return "", true, nil
	}
	file, err := s.File("MailTemplate")
	if err != nil {
		return "", false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return "", false, nil
	}
	body, err := record.String(18)
	if err != nil {
		return "", false, err
	}
	return body, true, nil
}

type CharTitle struct {
	ID     uint32
	Name   string
	Name1  string
	MaskID uint32
}

func (s *Store) CharTitle(id uint32) (CharTitle, bool, error) {
	if id == 0 {
		return CharTitle{}, true, nil
	}
	file, err := s.File("CharTitles")
	if err != nil {
		return CharTitle{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return CharTitle{}, false, nil
	}
	title := CharTitle{ID: id}
	if title.Name, err = record.String(2); err != nil {
		return CharTitle{}, false, err
	}
	if title.Name1, err = record.String(19); err != nil {
		return CharTitle{}, false, err
	}
	if title.MaskID, err = record.Uint32(36); err != nil {
		return CharTitle{}, false, err
	}
	return title, true, nil
}

func (s *Store) TeamContributionPoints(level uint32) (float32, bool, error) {
	if level == 0 {
		return 0, true, nil
	}
	file, err := s.File("TeamContributionPoints")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(level)
	if !ok {
		return 0, false, nil
	}
	data, err := record.Float32(1)
	if err != nil {
		return 0, false, err
	}
	return data, true, nil
}

// QuestFactionReward mirrors the QuestFactionReward.dbc lookup in
// Player::RewardReputation (Player.cpp:6804): row 1 carries the positive
// difficulty rewards, row 2 the negative ones ("niiiiiiiiii": ID + 10
// int32 Difficulty columns). A missing file or row degrades to not-found,
// like the C++ null-entry arm.
func (s *Store) QuestFactionReward(row uint32, field uint32) (int32, bool, error) {
	if field >= 10 {
		return 0, false, nil
	}
	file, err := s.File("QuestFactionReward")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(row)
	if !ok {
		return 0, false, nil
	}
	value, err := record.Int32(int(1 + field))
	if err != nil {
		return 0, false, err
	}
	return value, true, nil
}

type Emote struct {
	ID                 uint32
	EmoteFlags         uint32
	EmoteSpecProc      uint32
	EmoteSpecProcParam uint32
}

func (s *Store) Emote(id uint32) (Emote, bool, error) {
	if id == 0 {
		return Emote{}, true, nil
	}
	file, err := s.File("Emotes")
	if err != nil {
		return Emote{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return Emote{}, false, nil
	}
	emote := Emote{ID: id}
	if emote.EmoteFlags, err = record.Uint32(3); err != nil {
		return Emote{}, false, err
	}
	if emote.EmoteSpecProc, err = record.Uint32(4); err != nil {
		return Emote{}, false, err
	}
	if emote.EmoteSpecProcParam, err = record.Uint32(5); err != nil {
		return Emote{}, false, err
	}
	return emote, true, nil
}

func (s *Store) GtCombatRating(ratingID uint32, level uint32) (float32, bool, error) {
	if level == 0 || level > 100 {
		return 0, true, nil
	}
	file, err := s.File("gtCombatRatings")
	if err != nil {
		return 0, false, err
	}
	index := ratingID*100 + (level - 1)
	record, ok := file.Find(index)
	if !ok {
		return 0, false, nil
	}
	val, err := record.Float32(0)
	if err != nil {
		return 0, false, err
	}
	return val, true, nil
}

const gtMaxLevel = 100

func (s *Store) gtCritRatio(name string, classID uint32, level uint32) (float32, bool, error) {
	if classID == 0 || level == 0 || level > gtMaxLevel {
		return 0, true, nil
	}
	file, err := s.File(name)
	if err != nil {
		return 0, false, err
	}
	index := (classID-1)*gtMaxLevel + (level - 1)
	record, ok := file.Find(index)
	if !ok {
		return 0, false, nil
	}
	val, err := record.Float32(0)
	if err != nil {
		return 0, false, err
	}
	return val, true, nil
}

func (s *Store) gtCritBase(name string, classID uint32) (float32, bool, error) {
	if classID == 0 {
		return 0, false, nil
	}
	file, err := s.File(name)
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(classID - 1)
	if !ok {
		return 0, false, nil
	}
	val, err := record.Float32(0)
	if err != nil {
		return 0, false, err
	}
	return val, true, nil
}

func (s *Store) GtChanceToMeleeCritBase(classID uint32) (float32, bool, error) {
	return s.gtCritBase("gtChanceToMeleeCritBase", classID)
}

func (s *Store) GtChanceToMeleeCrit(classID uint32, level uint32) (float32, bool, error) {
	return s.gtCritRatio("gtChanceToMeleeCrit", classID, level)
}

func (s *Store) GtChanceToSpellCritBase(classID uint32) (float32, bool, error) {
	return s.gtCritBase("gtChanceToSpellCritBase", classID)
}

func (s *Store) GtChanceToSpellCrit(classID uint32, level uint32) (float32, bool, error) {
	return s.gtCritRatio("gtChanceToSpellCrit", classID, level)
}

func (s *Store) gtScalar(name string, index uint32) (float32, bool, error) {
	file, err := s.File(name)
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(index)
	if !ok {
		return 0, false, nil
	}
	val, err := record.Float32(0)
	if err != nil {
		return 0, false, err
	}
	return val, true, nil
}

func (s *Store) GtBarberShopCostBase(level uint32) (float32, bool, error) {
	if level == 0 {
		return 0, false, nil
	}
	if level > gtMaxLevel {
		level = gtMaxLevel
	}
	return s.gtScalar("gtBarberShopCostBase", level-1)
}

func (s *Store) GtNPCManaCostScaler(level uint32) (float32, bool, error) {
	if level == 0 {
		return 0, false, nil
	}
	return s.gtScalar("gtNPCManaCostScaler", level-1)
}

func (s *Store) gtRegenRatio(name string, classID uint32, level uint32) (float32, bool, error) {
	if classID == 0 || level == 0 {
		return 0, false, nil
	}
	if level > gtMaxLevel {
		level = gtMaxLevel
	}
	return s.gtScalar(name, (classID-1)*gtMaxLevel+(level-1))
}

func (s *Store) GtOCTRegenHP(classID uint32, level uint32) (float32, bool, error) {
	return s.gtRegenRatio("gtOCTRegenHP", classID, level)
}

func (s *Store) GtRegenHPPerSpt(classID uint32, level uint32) (float32, bool, error) {
	return s.gtRegenRatio("gtRegenHPPerSpt", classID, level)
}

func (s *Store) GtRegenMPPerSpt(classID uint32, level uint32) (float32, bool, error) {
	return s.gtRegenRatio("gtRegenMPPerSpt", classID, level)
}

func (s *Store) SpellRange(id uint32) (SpellRangeEntry, bool, error) {
	file, err := s.File("SpellRange")
	if err != nil {
		return SpellRangeEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return SpellRangeEntry{}, false, nil
	}
	entry := SpellRangeEntry{ID: id}
	values := []*float32{&entry.MinHostile, &entry.MinFriendly, &entry.MaxHostile, &entry.MaxFriendly}
	for index, value := range values {
		if *value, err = record.Float32(index + 1); err != nil {
			return SpellRangeEntry{}, false, err
		}
	}
	if entry.Flags, err = record.Uint32(5); err != nil {
		return SpellRangeEntry{}, false, err
	}
	return entry, true, nil
}

func (s *Store) parseLFGDungeon(id uint32, record dbc.Record) (LFGDungeon, bool, error) {
	result := LFGDungeon{ID: id}
	values := []struct {
		field int
		dest  *uint32
	}{
		{18, &result.MinLevel},
		{19, &result.MaxLevel},
		{20, &result.TargetLevel},
		{24, &result.Difficulty},
		{25, &result.Flags},
		{26, &result.TypeID},
		{29, &result.ExpansionLevel},
		{31, &result.GroupID},
	}
	var err error
	for _, value := range values {
		if *value.dest, err = record.Uint32(value.field); err != nil {
			return LFGDungeon{}, false, err
		}
	}
	mapID, err := record.Int32(23)
	if err != nil {
		return LFGDungeon{}, false, err
	}
	result.MapID = mapID
	return result, true, nil
}

func (s *Store) LFGDungeon(id uint32) (LFGDungeon, bool, error) {
	file, err := s.File("LFGDungeons")
	if err != nil {
		return LFGDungeon{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return LFGDungeon{}, false, nil
	}
	return s.parseLFGDungeon(id, record)
}

func (s *Store) LFGDungeons() ([]LFGDungeon, error) {
	file, err := s.File("LFGDungeons")
	if err != nil {
		return nil, err
	}
	dungeons := make([]LFGDungeon, 0, file.Records())
	for i := 0; i < file.Records(); i++ {
		record, err := file.Record(i)
		if err != nil {
			continue
		}
		id := record.Uint32Unchecked(0)
		dungeon, ok, err := s.parseLFGDungeon(id, record)
		if err == nil && ok {
			dungeons = append(dungeons, dungeon)
		}
	}
	return dungeons, nil
}

func IsSupportedLFGType(typeID uint32) bool {
	return typeID == 1 || typeID == 2 || typeID == 5 || typeID == 6
}

func IsPlayableRace(race Race) bool {
	return race.Alliance != 2 && race.Flags&1 == 0
}

func HasMountedFlightSpeed(spell Spell, speed int32) bool {
	for _, effect := range spell.Effects {
		if effect.Aura == MountedFlightSpeedAura && effect.CalcValue() == speed {
			return true
		}
	}
	return false
}

// WorldSafeLoc loads one WorldSafeLocs.dbc record by id. The record layout is
// "nifff" (DBCfmt.h WorldSafeLocsEntryfmt): id, map, x, y, z, then locale
// string references that the server does not use.
func (s *Store) WorldSafeLoc(id uint32) (WorldSafeLoc, bool, error) {
	file, err := s.File("WorldSafeLocs")
	if err != nil {
		return WorldSafeLoc{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return WorldSafeLoc{}, false, nil
	}
	mapID, err := record.Uint32(1)
	if err != nil {
		return WorldSafeLoc{}, false, err
	}
	x, err := record.Float32(2)
	if err != nil {
		return WorldSafeLoc{}, false, err
	}
	y, err := record.Float32(3)
	if err != nil {
		return WorldSafeLoc{}, false, err
	}
	z, err := record.Float32(4)
	if err != nil {
		return WorldSafeLoc{}, false, err
	}
	return WorldSafeLoc{ID: id, MapID: mapID, X: x, Y: y, Z: z}, true, nil
}

// Area loads one AreaTable.dbc record by id. Record layout is "niiiixxxxxissssssssssssssssxiiiiixxx".
func (s *Store) Area(id uint32) (AreaTableEntry, bool, error) {
	file, err := s.File("AreaTable")
	if err != nil {
		return AreaTableEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return AreaTableEntry{}, false, nil
	}
	continentID, err := record.Uint32(1)
	if err != nil {
		return AreaTableEntry{}, false, err
	}
	parentAreaID, err := record.Uint32(2)
	if err != nil {
		return AreaTableEntry{}, false, err
	}
	areaBit, err := record.Uint32(3)
	if err != nil {
		return AreaTableEntry{}, false, err
	}
	flags, err := record.Uint32(4)
	if err != nil {
		return AreaTableEntry{}, false, err
	}
	factionGroupMask, _ := record.Uint32(28)
	name, _ := record.String(11)
	var liquidTypeID [4]uint32
	for i := range liquidTypeID {
		liquidTypeID[i], _ = record.Uint32(29 + i)
	}
	return AreaTableEntry{
		ID:               id,
		ContinentID:      continentID,
		ParentAreaID:     parentAreaID,
		AreaBit:          areaBit,
		Flags:            flags,
		FactionGroupMask: factionGroupMask,
		Name:             name,
		LiquidTypeID:     liquidTypeID,
	}, true, nil
}

// AreaNameEntry is one AreaTable.dbc row's id + enUS name, for scans that
// need the C++ row order (cs_message.cpp's zone loop iterates LookupEntry(i)
// over ascending ids, skipping gaps).
type AreaNameEntry struct {
	ID   uint32
	Name string
}

// AreaNames loads the AreaTable.dbc rows in ascending id order, mirroring
// ChatChannels: the name is field 11, the same field Area reads.
func (s *Store) AreaNames() ([]AreaNameEntry, error) {
	file, err := s.File("AreaTable")
	if err != nil {
		return nil, err
	}
	entries := make([]AreaNameEntry, 0, file.Records())
	seen := make(map[uint32]struct{}, file.Records())
	for i := 0; i < file.Records(); i++ {
		rec, rerr := file.Record(i)
		if rerr != nil {
			continue
		}
		id, _ := rec.Uint32(0)
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		name, _ := rec.String(11)
		entries = append(entries, AreaNameEntry{ID: id, Name: name})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries, nil
}

// LiquidTypeSpellID mirrors LiquidTypeEntry::SpellID
// (DBCStructure.h:1036): field 5 of LiquidType.dbc. The second return is
// false when the store, the file, or the entry is missing, in which case
// Unit::ProcessTerrainStatusUpdate casts nothing for the liquid.
func (s *Store) LiquidTypeSpellID(id uint32) (uint32, bool) {
	if s == nil {
		return 0, false
	}
	file, err := s.File("LiquidType")
	if err != nil {
		return 0, false
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false
	}
	spell, err := record.Uint32(5)
	if err != nil {
		return 0, false
	}
	return spell, true
}

// LiquidTypeSoundBank mirrors LiquidTypeEntry::SoundBank
// (DBCStructure.h:1034): field 3 of LiquidType.dbc. The second return is
// false when the store, the file, or the entry is missing, in which case
// GridMap::GetLiquidStatus keeps the raw per-cell flags byte, the C++
// unresolved-entry arm.
func (s *Store) LiquidTypeSoundBank(id uint32) (uint32, bool) {
	if s == nil {
		return 0, false
	}
	file, err := s.File("LiquidType")
	if err != nil {
		return 0, false
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false
	}
	bank, err := record.Uint32(3)
	if err != nil {
		return 0, false
	}
	return bank, true
}

// ChatChannelEntry mirrors ChatChannelsEntry
// (shared/DataStores/DBCStructure.h:371): one ChatChannels.dbc row — the DBC
// id, the CHANNEL_DBC_FLAG_* flags (Channel.h:93-102) and the enUS name
// template. Channel::GetChannelName (Channel.cpp:88-103) formats the "%s" in
// the template with the zone's area name, or with LANG_CHANNEL_CITY for
// CITY_ONLY channels.
type ChatChannelEntry struct {
	ID    uint32
	Flags uint32
	Name  string
}

// stockChatChannels is the canonical ChatChannels.dbc content, used when no
// ChatChannels.dbc ships with the data dir. Flags follow Channel.h: INITIAL
// (General, Trade, LocalDefense, LFG), ZONE_DEP (General, Trade,
// LocalDefense, GuildRecruitment), GLOBAL (WorldDefense), TRADE (Trade, LFG),
// CITY_ONLY/CITY_ONLY2 (Trade, GuildRecruitment, LFG), DEFENSE (LocalDefense,
// WorldDefense), GUILD_REQ (GuildRecruitment), LFG (LookingForGroup), UNK1
// (General).
func stockChatChannels() []ChatChannelEntry {
	return []ChatChannelEntry{
		{ID: 1, Flags: 0x80003, Name: "General - %s"},
		{ID: 2, Flags: 0x0003B, Name: "Trade - %s"},
		{ID: 3, Flags: 0x10003, Name: "LocalDefense - %s"},
		{ID: 22, Flags: 0x10004, Name: "WorldDefense"},
		{ID: 23, Flags: 0x20032, Name: "GuildRecruitment - %s"},
		{ID: 24, Flags: 0x40039, Name: "LookingForGroup - %s"},
	}
}

// ChatChannels loads the ChatChannels.dbc rows in id order, falling back to
// the stock table when the DBC file is absent from the data dir.
func (s *Store) ChatChannels() ([]ChatChannelEntry, error) {
	file, err := s.File("ChatChannels")
	if err != nil {
		return stockChatChannels(), nil
	}
	entries := make([]ChatChannelEntry, 0, file.Records())
	seen := make(map[uint32]struct{}, file.Records())
	for i := 0; i < file.Records(); i++ {
		rec, rerr := file.Record(i)
		if rerr != nil {
			continue
		}
		id, _ := rec.Uint32(0)
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		flags, _ := rec.Uint32(1)
		name, _ := rec.String(3)
		entries = append(entries, ChatChannelEntry{ID: id, Flags: flags, Name: name})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries, nil
}

func (s *Store) AreaGroupAllows(id, zoneID, areaID uint32) (bool, bool, error) {
	if id == 0 {
		return true, true, nil
	}
	file, err := s.File("AreaGroup")
	if err != nil {
		return false, false, err
	}
	for depth := 0; depth < 32 && id != 0; depth++ {
		record, found := file.Find(id)
		if !found {
			return false, false, nil
		}
		for field := 1; field <= 6; field++ {
			area, fieldErr := record.Uint32(field)
			if fieldErr != nil {
				return false, true, fieldErr
			}
			if area != 0 && (area == zoneID || area == areaID) {
				return true, true, nil
			}
		}
		next, nextErr := record.Uint32(7)
		if nextErr != nil {
			return false, true, nextErr
		}
		id = next
	}
	return false, true, nil
}

// Talent loads a talent record by ID from Talent.dbc.
func (s *Store) Talent(id uint32) (TalentEntry, bool, error) {
	file, err := s.File("Talent")
	if err != nil {
		return TalentEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return TalentEntry{}, false, nil
	}
	tabID, err := record.Uint32(1)
	if err != nil {
		return TalentEntry{}, false, err
	}
	tierID, err := record.Uint32(2)
	if err != nil {
		return TalentEntry{}, false, err
	}
	col, err := record.Uint32(3)
	if err != nil {
		return TalentEntry{}, false, err
	}
	var ranks [5]uint32
	for i := 0; i < 5; i++ {
		ranks[i], _ = record.Uint32(4 + i)
	}
	prereqTalent, _ := record.Uint32(13)
	prereqRank, _ := record.Uint32(16)
	return TalentEntry{
		ID:           id,
		TabID:        tabID,
		TierID:       tierID,
		ColumnIndex:  col,
		SpellRank:    ranks,
		PrereqTalent: prereqTalent,
		PrereqRank:   prereqRank,
	}, true, nil
}

// TalentTabEntry mirrors TrinityCore's TalentTabEntry (DBCStructure.h:1680).
// ClassMask is column (20); PetTalentMask is column (21), read inline by
// PetTalentSpells and by the pet-talent family gate in learnPetTalent.
type TalentTabEntry struct {
	ID            uint32
	ClassMask     uint32
	PetTalentMask uint32
}

// TalentTab loads a talent-tab record by ID from TalentTab.dbc.
func (s *Store) TalentTab(id uint32) (TalentTabEntry, bool, error) {
	file, err := s.File("TalentTab")
	if err != nil {
		return TalentTabEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return TalentTabEntry{}, false, nil
	}
	classMask, err := record.Uint32(20)
	if err != nil {
		return TalentTabEntry{}, false, err
	}
	petTalentMask, err := record.Uint32(21)
	if err != nil {
		return TalentTabEntry{}, false, err
	}
	return TalentTabEntry{ID: id, ClassMask: classMask, PetTalentMask: petTalentMask}, true, nil
}

// FirstPetTalentTab returns the lowest TalentTab.dbc ID whose PetTalentMask
// carries the given family's tree bit — Player::BuildPetTalentsInfoData
// (Player.cpp:25864-25870) scans tab IDs ascending from 1 and takes the
// first match, then breaks.
func (s *Store) FirstPetTalentTab(petTalentType int32) (uint32, bool, error) {
	if petTalentType < 0 {
		return 0, false, nil
	}
	file, err := s.File("TalentTab")
	if err != nil {
		return 0, false, err
	}
	bit := uint32(1) << uint32(petTalentType)
	var best uint32
	found := false
	for i := 0; i < file.Records(); i++ {
		rec, recErr := file.Record(i)
		if recErr != nil {
			continue
		}
		id, idErr := rec.Uint32(0)
		if idErr != nil || id == 0 {
			continue
		}
		mask, maskErr := rec.Uint32(21)
		if maskErr != nil || mask&bit == 0 {
			continue
		}
		if !found || id < best {
			best, found = id, true
		}
	}
	return best, found, nil
}

// TalentsByTab enumerates every talent record in one tree from Talent.dbc.
func (s *Store) TalentsByTab(tabID uint32) ([]TalentEntry, error) {
	file, err := s.File("Talent")
	if err != nil {
		return nil, err
	}
	var out []TalentEntry
	for i := 0; i < file.Records(); i++ {
		rec, recErr := file.Record(i)
		if recErr != nil {
			continue
		}
		tab, tabErr := rec.Uint32(1)
		if tabErr != nil || tab != tabID {
			continue
		}
		id, idErr := rec.Uint32(0)
		if idErr != nil {
			continue
		}
		entry, ok, tErr := s.Talent(id)
		if tErr != nil || !ok {
			continue
		}
		out = append(out, entry)
	}
	return out, nil
}

// TalentBySpell scans Talent.dbc for a talent record that grants the given spell.
func (s *Store) TalentBySpell(spellID uint32) (uint32, uint8, bool) {
	if spellID == 0 {
		return 0, 0, false
	}
	file, err := s.File("Talent")
	if err != nil {
		return 0, 0, false
	}
	for i := 0; i < file.Records(); i++ {
		rec, err := file.Record(i)
		if err != nil {
			continue
		}
		for r := 0; r < 5; r++ {
			sp, _ := rec.Uint32(4 + r)
			if sp == spellID {
				id, _ := rec.Uint32(0)
				return id, uint8(r), true
			}
		}
	}
	return 0, 0, false
}

// TalentSpellCost mirrors GetTalentSpellCost (DBCStores.cpp:698): when the
// spell appears in a Talent.dbc SpellRank column, its talent cost is
// rank+1 (the 0-based rank index plus one); otherwise 0. Built once like
// the C++ sTalentSpellPosMap so CheckShapeshift doesn't rescan the DBC
// on every cast.
func (s *Store) TalentSpellCost(spellID uint32) (uint32, error) {
	if s == nil || spellID == 0 {
		return 0, nil
	}
	s.talentPosOnce.Do(func() {
		file, err := s.File("Talent")
		if err != nil {
			s.talentPosErr = err
			return
		}
		s.talentPos = make(map[uint32]uint32)
		for index := 0; index < file.Records(); index++ {
			record, recordErr := file.Record(index)
			if recordErr != nil {
				s.talentPosErr = recordErr
				return
			}
			for r := 0; r < 5; r++ {
				sp, fieldErr := record.Uint32(4 + r)
				if fieldErr != nil {
					s.talentPosErr = fieldErr
					return
				}
				if sp != 0 {
					if _, dup := s.talentPos[sp]; !dup {
						s.talentPos[sp] = uint32(r)
					}
				}
			}
		}
	})
	if s.talentPosErr != nil {
		return 0, s.talentPosErr
	}
	rank, ok := s.talentPos[spellID]
	if !ok {
		return 0, nil
	}
	return rank + 1, nil
}

func (s *Store) PetTalentSpells() (map[uint32]struct{}, error) {
	talents, err := s.File("Talent")
	if err != nil {
		return nil, err
	}
	tabs, err := s.File("TalentTab")
	if err != nil {
		return nil, err
	}
	spells := make(map[uint32]struct{})
	for i := 0; i < talents.Records(); i++ {
		record, recordErr := talents.Record(i)
		if recordErr != nil {
			continue
		}
		tabID, tabErr := record.Uint32(1)
		if tabErr != nil {
			continue
		}
		tab, found := tabs.Find(tabID)
		if !found {
			continue
		}
		petMask, maskErr := tab.Uint32(21)
		if maskErr != nil || petMask == 0 {
			continue
		}
		for rank := 0; rank < 5; rank++ {
			spellID, spellErr := record.Uint32(4 + rank)
			if spellErr == nil && spellID != 0 {
				spells[spellID] = struct{}{}
			}
		}
	}
	return spells, nil
}

// SpellDuration mirrors SpellInfo::GetDuration from SpellDuration.dbc
// (DBCStructure.h:1524, format "niii"): Duration + DurationPerLevel * (level-1)
// clamped to MaxDuration when positive. A negative base duration (-1) means
// infinite and is returned as-is.
func (s *Store) SpellDuration(id uint32, level uint32) (int32, bool, error) {
	if id == 0 {
		return 0, true, nil
	}
	file, err := s.File("SpellDuration")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	base, err := record.Int32(1)
	if err != nil {
		return 0, false, err
	}
	if base < 0 {
		return base, true, nil // -1 infinite
	}
	if level == 0 {
		level = 1
	}
	perLevel, err := record.Int32(2)
	if err != nil {
		return 0, false, err
	}
	maxDuration, err := record.Int32(3)
	if err != nil {
		return 0, false, err
	}
	duration := base + perLevel*int32(level-1)
	if maxDuration > 0 && duration > maxDuration {
		duration = maxDuration
	}
	return duration, true, nil
}

// SpellMaxDuration mirrors SpellInfo::GetMaxDuration (SpellInfo.cpp:3084-3089):
// the MaxDuration column of SpellDuration.dbc (DBCStructure.h format "niii").
// Unit::HasStrongerAuraWithDR (Unit.cpp:4744-4762) compares this raw column
// value — not the level-scaled SpellDuration — against live aura durations.
func (s *Store) SpellMaxDuration(id uint32) (int32, bool, error) {
	if id == 0 {
		return 0, true, nil
	}
	file, err := s.File("SpellDuration")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	maxDuration, err := record.Int32(3)
	if err != nil {
		return 0, false, err
	}
	// SpellInfo::GetMaxDuration (SpellInfo.cpp:3084-3089): abs(), with
	// -1 kept as the infinite sentinel, like GetDuration.
	if maxDuration < 0 && maxDuration != -1 {
		maxDuration = -maxDuration
	}
	return maxDuration, true, nil
}

// SpellDurationBase mirrors SpellInfo::GetDuration (SpellInfo.cpp:3077-3082):
// the raw Duration column of SpellDuration.dbc (DBCStructure.h format "niii"),
// absolute value, no per-level scaling. Spell::handle_immediate (Spell.cpp:3572)
// seeds the channeled phase from this raw value — "First mod_duration then
// haste" — before spellmod and haste legs apply; the level-scaled
// SpellDuration accessor is the aura-duration path, not this one.
func (s *Store) SpellDurationBase(id uint32) (int32, bool, error) {
	if id == 0 {
		return 0, true, nil
	}
	file, err := s.File("SpellDuration")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	base, err := record.Int32(1)
	if err != nil {
		return 0, false, err
	}
	if base < 0 {
		if base == -1 {
			return -1, true, nil // -1 infinite
		}
		base = -base
	}
	return base, true, nil
}

func (s *Store) SpellRadius(id, level uint32) (float32, bool, error) {
	if id == 0 {
		return 0, true, nil
	}
	file, err := s.File("SpellRadius")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	radius, err := record.Float32(1)
	if err != nil {
		return 0, false, err
	}
	perLevel, err := record.Float32(2)
	if err != nil {
		return 0, false, err
	}
	maxRadius, err := record.Float32(3)
	if err != nil {
		return 0, false, err
	}
	if level > 0 {
		radius += perLevel * float32(level)
		if radius > maxRadius {
			radius = maxRadius
		}
	}
	return radius, true, nil
}

func (s *Store) Map(id uint32) (MapEntry, bool, error) {
	file, err := s.File("Map")
	if err != nil {
		return MapEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return MapEntry{}, false, nil
	}
	instType, err := record.Uint32(2)
	if err != nil {
		return MapEntry{}, false, err
	}
	flags, _ := record.Uint32(3)
	name, _ := record.String(5)
	areaTableID, _ := record.Uint32(22)
	corpseMapID, _ := record.Int32(59)
	corpseX, _ := record.Float32(60)
	corpseY, _ := record.Float32(61)
	expansionID, _ := record.Uint32(63)
	raidOffset, _ := record.Uint32(64)
	maxPlayers, _ := record.Uint32(65)

	return MapEntry{
		ID:           id,
		InstanceType: instType,
		Flags:        flags,
		MapName:      name,
		AreaTableID:  areaTableID,
		CorpseMapID:  corpseMapID,
		CorpseX:      corpseX,
		CorpseY:      corpseY,
		ExpansionID:  expansionID,
		RaidOffset:   raidOffset,
		MaxPlayers:   maxPlayers,
	}, true, nil
}

// GemPropertiesEntry represents a record from GemProperties.dbc.
type GemPropertiesEntry struct {
	ID        uint32
	EnchantID uint32
	Type      uint32
}

type SpellItemEnchantmentEntry struct {
	ID                uint32
	Effects           [3]uint32
	EffectPointsMin   [3]uint32
	EffectArg         [3]uint32
	ItemVisual        uint32
	Flags             uint32
	SrcItemID         uint32
	ConditionID       uint32
	RequiredSkillID   uint32
	RequiredSkillRank uint32
	MinLevel          uint32
}

type ItemRandomPropertiesEntry struct {
	ID          uint32
	Enchantment [3]uint32
	Name        string
}

type ItemRandomSuffixEntry struct {
	ID            uint32
	Enchantment   [3]uint32
	AllocationPct [3]uint32
	Name          string
}

type ItemLimitCategoryEntry struct {
	ID       uint32
	Quantity uint32
	Flags    uint32
}

func (s *Store) SpellItemEnchantment(id uint32) (SpellItemEnchantmentEntry, bool, error) {
	file, err := s.File("SpellItemEnchantment")
	if err != nil {
		return SpellItemEnchantmentEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return SpellItemEnchantmentEntry{}, false, nil
	}
	entry := SpellItemEnchantmentEntry{ID: id}
	for index := range entry.Effects {
		if entry.Effects[index], err = record.Uint32(2 + index); err != nil {
			return SpellItemEnchantmentEntry{}, false, err
		}
		if entry.EffectPointsMin[index], err = record.Uint32(5 + index); err != nil {
			return SpellItemEnchantmentEntry{}, false, err
		}
		if entry.EffectArg[index], err = record.Uint32(11 + index); err != nil {
			return SpellItemEnchantmentEntry{}, false, err
		}
	}
	if entry.ItemVisual, err = record.Uint32(31); err != nil {
		return SpellItemEnchantmentEntry{}, false, err
	}
	// Flags is DBC column 32 (DBCStructure.h:1549).
	if entry.Flags, err = record.Uint32(32); err != nil {
		return SpellItemEnchantmentEntry{}, false, err
	}
	if entry.SrcItemID, err = record.Uint32(33); err != nil {
		return SpellItemEnchantmentEntry{}, false, err
	}
	if entry.ConditionID, err = record.Uint32(34); err != nil {
		return SpellItemEnchantmentEntry{}, false, err
	}
	if entry.RequiredSkillID, err = record.Uint32(35); err != nil {
		return SpellItemEnchantmentEntry{}, false, err
	}
	if entry.RequiredSkillRank, err = record.Uint32(36); err != nil {
		return SpellItemEnchantmentEntry{}, false, err
	}
	if entry.MinLevel, err = record.Uint32(37); err != nil {
		return SpellItemEnchantmentEntry{}, false, err
	}
	return entry, true, nil
}

func (s *Store) ItemRandomProperties(id uint32) (ItemRandomPropertiesEntry, bool, error) {
	file, err := s.File("ItemRandomProperties")
	if err != nil {
		return ItemRandomPropertiesEntry{}, false, err
	}
	record, found := file.Find(id)
	if !found {
		return ItemRandomPropertiesEntry{}, false, nil
	}
	entry := ItemRandomPropertiesEntry{ID: id}
	if entry.Name, err = record.String(7); err != nil {
		return ItemRandomPropertiesEntry{}, false, err
	}
	for index := range entry.Enchantment {
		if entry.Enchantment[index], err = record.Uint32(2 + index); err != nil {
			return ItemRandomPropertiesEntry{}, false, err
		}
	}
	return entry, true, nil
}

func (s *Store) ItemRandomSuffix(id uint32) (ItemRandomSuffixEntry, bool, error) {
	file, err := s.File("ItemRandomSuffix")
	if err != nil {
		return ItemRandomSuffixEntry{}, false, err
	}
	record, found := file.Find(id)
	if !found {
		return ItemRandomSuffixEntry{}, false, nil
	}
	entry := ItemRandomSuffixEntry{ID: id}
	if entry.Name, err = record.String(1); err != nil {
		return ItemRandomSuffixEntry{}, false, err
	}
	for index := range entry.Enchantment {
		if entry.Enchantment[index], err = record.Uint32(19 + index); err != nil {
			return ItemRandomSuffixEntry{}, false, err
		}
		if entry.AllocationPct[index], err = record.Uint32(24 + index); err != nil {
			return ItemRandomSuffixEntry{}, false, err
		}
	}
	return entry, true, nil
}

func (s *Store) ItemLimitCategory(id uint32) (ItemLimitCategoryEntry, bool, error) {
	file, err := s.File("ItemLimitCategory")
	if err != nil {
		return ItemLimitCategoryEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return ItemLimitCategoryEntry{}, false, nil
	}
	quantity, err := record.Uint32(18)
	if err != nil {
		return ItemLimitCategoryEntry{}, false, err
	}
	flags, err := record.Uint32(19)
	if err != nil {
		return ItemLimitCategoryEntry{}, false, err
	}
	return ItemLimitCategoryEntry{ID: id, Quantity: quantity, Flags: flags}, true, nil
}

func (s *Store) SkillLineCategory(id uint32) (int32, bool, error) {
	file, err := s.File("SkillLine")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	category, err := record.Int32(1)
	if err != nil {
		return 0, false, err
	}
	return category, true, nil
}

func (s *Store) ScalingStatDistributionMaxLevel(id uint32) (uint32, bool, error) {
	file, err := s.File("ScalingStatDistribution")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	maxLevel, err := record.Uint32(21)
	if err != nil {
		return 0, false, err
	}
	return maxLevel, true, nil
}

// ScalingStatDistributionEntry mirrors ScalingStatDistributionEntry
// (DBCStructure.h:1216-1223): StatID[10] at columns 1-10, Bonus[10] at
// 11-20, Maxlevel at 21.
type ScalingStatDistributionEntry struct {
	ID       uint32
	StatID   [10]int32
	Bonus    [10]uint32
	Maxlevel uint32
}

func (s *Store) ScalingStatDistribution(id uint32) (ScalingStatDistributionEntry, bool, error) {
	file, err := s.File("ScalingStatDistribution")
	if err != nil {
		return ScalingStatDistributionEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return ScalingStatDistributionEntry{}, false, nil
	}
	entry := ScalingStatDistributionEntry{ID: id}
	for index := range entry.StatID {
		if entry.StatID[index], err = record.Int32(1 + index); err != nil {
			return ScalingStatDistributionEntry{}, false, err
		}
		if entry.Bonus[index], err = record.Uint32(11 + index); err != nil {
			return ScalingStatDistributionEntry{}, false, err
		}
	}
	if entry.Maxlevel, err = record.Uint32(21); err != nil {
		return ScalingStatDistributionEntry{}, false, err
	}
	return entry, true, nil
}

// ScalingStatValuesEntry mirrors ScalingStatValuesEntry
// (DBCStructure.h:1225-1307): Charlevel at 1, budgets at 2-5 and 17-18,
// armor at 6-9 and 19-23, DPS at 10-15, SpellPower at 16.
type ScalingStatValuesEntry struct {
	ID                   uint32
	Charlevel            uint32
	ShoulderBudget       uint32
	TrinketBudget        uint32
	WeaponBudget1H       uint32
	RangedBudget         uint32
	ClothShoulderArmor   uint32
	LeatherShoulderArmor uint32
	MailShoulderArmor    uint32
	PlateShoulderArmor   uint32
	WeaponDPS1H          uint32
	WeaponDPS2H          uint32
	SpellcasterDPS1H     uint32
	SpellcasterDPS2H     uint32
	RangedDPS            uint32
	WandDPS              uint32
	SpellPower           uint32
	PrimaryBudget        uint32
	TertiaryBudget       uint32
	ClothCloakArmor      uint32
	ClothChestArmor      uint32
	LeatherChestArmor    uint32
	MailChestArmor       uint32
	PlateChestArmor      uint32
}

func (s *Store) ScalingStatValues(level uint32) (ScalingStatValuesEntry, bool, error) {
	file, err := s.File("ScalingStatValues")
	if err != nil {
		return ScalingStatValuesEntry{}, false, err
	}
	record, ok := file.Find(level)
	if !ok {
		return ScalingStatValuesEntry{}, false, nil
	}
	entry := ScalingStatValuesEntry{ID: level}
	fields := []*uint32{
		&entry.Charlevel, &entry.ShoulderBudget, &entry.TrinketBudget,
		&entry.WeaponBudget1H, &entry.RangedBudget, &entry.ClothShoulderArmor,
		&entry.LeatherShoulderArmor, &entry.MailShoulderArmor, &entry.PlateShoulderArmor,
		&entry.WeaponDPS1H, &entry.WeaponDPS2H, &entry.SpellcasterDPS1H,
		&entry.SpellcasterDPS2H, &entry.RangedDPS, &entry.WandDPS,
		&entry.SpellPower, &entry.PrimaryBudget, &entry.TertiaryBudget,
		&entry.ClothCloakArmor, &entry.ClothChestArmor, &entry.LeatherChestArmor,
		&entry.MailChestArmor, &entry.PlateChestArmor,
	}
	for index, field := range fields {
		if *field, err = record.Uint32(1 + index); err != nil {
			return ScalingStatValuesEntry{}, false, err
		}
	}
	return entry, true, nil
}

// SSDMultiplier mirrors ScalingStatValuesEntry::getssdMultiplier
// (DBCStructure.h:1252-1264).
func (e ScalingStatValuesEntry) SSDMultiplier(mask uint32) uint32 {
	if mask&0x4001F != 0 {
		if mask&0x00000001 != 0 {
			return e.ShoulderBudget
		}
		if mask&0x00000002 != 0 {
			return e.TrinketBudget
		}
		if mask&0x00000004 != 0 {
			return e.WeaponBudget1H
		}
		if mask&0x00000008 != 0 {
			return e.PrimaryBudget
		}
		if mask&0x00000010 != 0 {
			return e.RangedBudget
		}
		if mask&0x00040000 != 0 {
			return e.TertiaryBudget
		}
	}
	return 0
}

// ArmorMod mirrors ScalingStatValuesEntry::getArmorMod
// (DBCStructure.h:1266-1282).
func (e ScalingStatValuesEntry) ArmorMod(mask uint32) uint32 {
	if mask&0x00F001E0 != 0 {
		if mask&0x00000020 != 0 {
			return e.ClothShoulderArmor
		}
		if mask&0x00000040 != 0 {
			return e.LeatherShoulderArmor
		}
		if mask&0x00000080 != 0 {
			return e.MailShoulderArmor
		}
		if mask&0x00000100 != 0 {
			return e.PlateShoulderArmor
		}
		if mask&0x00080000 != 0 {
			return e.ClothCloakArmor
		}
		if mask&0x00100000 != 0 {
			return e.ClothChestArmor
		}
		if mask&0x00200000 != 0 {
			return e.LeatherChestArmor
		}
		if mask&0x00400000 != 0 {
			return e.MailChestArmor
		}
		if mask&0x00800000 != 0 {
			return e.PlateChestArmor
		}
	}
	return 0
}

// DPSMod mirrors ScalingStatValuesEntry::getDPSMod
// (DBCStructure.h:1284-1296).
func (e ScalingStatValuesEntry) DPSMod(mask uint32) uint32 {
	if mask&0x7E00 != 0 {
		if mask&0x00000200 != 0 {
			return e.WeaponDPS1H
		}
		if mask&0x00000400 != 0 {
			return e.WeaponDPS2H
		}
		if mask&0x00000800 != 0 {
			return e.SpellcasterDPS1H
		}
		if mask&0x00001000 != 0 {
			return e.SpellcasterDPS2H
		}
		if mask&0x00002000 != 0 {
			return e.RangedDPS
		}
		if mask&0x00004000 != 0 {
			return e.WandDPS
		}
	}
	return 0
}

// SpellBonus mirrors ScalingStatValuesEntry::getSpellBonus
// (DBCStructure.h:1298-1302).
func (e ScalingStatValuesEntry) SpellBonus(mask uint32) uint32 {
	if mask&0x00008000 != 0 {
		return e.SpellPower
	}
	return 0
}

// GemProperties loads a record by ID from GemProperties.dbc.
func (s *Store) GemProperties(id uint32) (GemPropertiesEntry, bool, error) {
	file, err := s.File("GemProperties")
	if err != nil {
		return GemPropertiesEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return GemPropertiesEntry{}, false, nil
	}
	enchantID, err := record.Uint32(1)
	if err != nil {
		return GemPropertiesEntry{}, false, err
	}
	gemType, err := record.Uint32(4)
	if err != nil {
		return GemPropertiesEntry{}, false, err
	}
	return GemPropertiesEntry{
		ID:        id,
		EnchantID: enchantID,
		Type:      gemType,
	}, true, nil
}

type GlyphPropertiesEntry struct {
	ID             uint32
	SpellID        uint32
	GlyphSlotFlags uint32
	SpellIconID    uint32
}

func (s *Store) GlyphProperties(id uint32) (GlyphPropertiesEntry, bool, error) {
	file, err := s.File("GlyphProperties")
	if err != nil {
		return GlyphPropertiesEntry{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return GlyphPropertiesEntry{}, false, nil
	}
	spellID, err := record.Uint32(1)
	if err != nil {
		return GlyphPropertiesEntry{}, false, err
	}
	slotFlags, err := record.Uint32(2)
	if err != nil {
		return GlyphPropertiesEntry{}, false, err
	}
	iconID, err := record.Uint32(3)
	if err != nil {
		return GlyphPropertiesEntry{}, false, err
	}
	return GlyphPropertiesEntry{ID: id, SpellID: spellID, GlyphSlotFlags: slotFlags, SpellIconID: iconID}, true, nil
}

func (s *Store) GlyphSlots() ([6]uint32, error) {
	file, err := s.File("GlyphSlot")
	if err != nil {
		return [6]uint32{}, err
	}
	var slots [6]uint32
	for i := 0; i < file.Records(); i++ {
		record, recordErr := file.Record(i)
		if recordErr != nil {
			continue
		}
		id, idErr := record.Uint32(0)
		tooltip, tooltipErr := record.Uint32(2)
		if idErr == nil && tooltipErr == nil && tooltip >= 1 && tooltip <= 6 {
			slots[tooltip-1] = id
		}
	}
	return slots, nil
}

func (s *Store) GlyphSlotType(id uint32) (uint32, bool, error) {
	file, err := s.File("GlyphSlot")
	if err != nil {
		return 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, false, nil
	}
	typeFlags, err := record.Uint32(1)
	if err != nil {
		return 0, false, err
	}
	return typeFlags, true, nil
}

func (s *Store) GTFloat(name string, index int) (float32, bool, error) {
	file, err := s.File(name)
	if err != nil {
		return 0, false, err
	}
	if index < 0 || index >= file.Records() {
		return 0, false, nil
	}
	record, err := file.Record(index)
	if err != nil {
		return 0, false, err
	}
	value, err := record.Float32(0)
	if err != nil {
		return 0, false, err
	}
	return value, true, nil
}

// SkillLineAbilityEntry represents a record from SkillLineAbility.dbc.
type SkillLineAbilityEntry struct {
	ID                uint32
	SkillLine         uint32
	Spell             uint32
	RaceMask          uint32
	ClassMask         uint32
	MinSkillLineRank  uint32
	SupercededBySpell uint32
	AcquireMethod     uint32
	TrivialRankHigh   uint32
	TrivialRankLow    uint32
}

func (s *Store) loadSkillLineAbilities() {
	file, err := s.File("SkillLineAbility")
	if err != nil {
		s.slaErr = err
		return
	}
	m := make(map[uint32][]SkillLineAbilityEntry, file.Records())
	bySkill := make(map[uint32][]SkillLineAbilityEntry)
	for i := 0; i < file.Records(); i++ {
		rec, err := file.Record(i)
		if err != nil {
			continue
		}
		id, _ := rec.Uint32(0)
		skillLine, _ := rec.Uint32(1)
		spell, _ := rec.Uint32(2)
		raceMask, _ := rec.Uint32(3)
		classMask, _ := rec.Uint32(4)
		minSkillLineRank, _ := rec.Uint32(7)
		supercededBySpell, _ := rec.Uint32(8)
		acquireMethod, _ := rec.Uint32(9)
		trivialRankHigh, _ := rec.Uint32(10)
		trivialRankLow, _ := rec.Uint32(11)
		if spell > 0 {
			entry := SkillLineAbilityEntry{
				ID:                id,
				SkillLine:         skillLine,
				Spell:             spell,
				RaceMask:          raceMask,
				ClassMask:         classMask,
				MinSkillLineRank:  minSkillLineRank,
				SupercededBySpell: supercededBySpell,
				AcquireMethod:     acquireMethod,
				TrivialRankHigh:   trivialRankHigh,
				TrivialRankLow:    trivialRankLow,
			}
			m[spell] = append(m[spell], entry)
			bySkill[skillLine] = append(bySkill[skillLine], entry)
		}
	}
	s.slaMap = m
	s.slaBySkill = bySkill
}

// SkillLineAbilities returns all SkillLineAbility records for the given spell.
func (s *Store) SkillLineAbilities(spellID uint32) ([]SkillLineAbilityEntry, bool, error) {
	s.slaOnce.Do(s.loadSkillLineAbilities)
	if s.slaErr != nil {
		return nil, false, s.slaErr
	}
	abilities, ok := s.slaMap[spellID]
	return abilities, ok, nil
}

func (s *Store) SkillLineAbilitiesForSkill(skillID uint32) ([]SkillLineAbilityEntry, bool, error) {
	s.slaOnce.Do(s.loadSkillLineAbilities)
	if s.slaErr != nil {
		return nil, false, s.slaErr
	}
	abilities, ok := s.slaBySkill[skillID]
	return abilities, ok, nil
}

// PetFamilySpells bridges the sPetFamilySpellsStore build
// (DBCStores.cpp:485-498): passive (SPELL_ATTR0_PASSIVE) spells with
// SpellLevel 0 whose SkillLineAbility row has AcquireMethod ==
// SKILL_LINE_ABILITY_LEARNED_ON_SKILL_LEARN (2, DBCEnums.h:350) on a
// skill line matching the creature family's SkillLine[0]/[1]
// (CreatureFamily.dbc fields 5-6, DBCStructure.h:500).
// Pet::LearnPetPassives (Pet.cpp:1883-1902) learns these as
// ACT_DECIDE/PETSPELL_FAMILY.
func (s *Store) PetFamilySpells(familyID uint32) ([]uint32, error) {
	if familyID == 0 {
		return nil, nil
	}
	file, err := s.File("CreatureFamily")
	if err != nil {
		return nil, err
	}
	record, found := file.Find(familyID)
	if !found {
		return nil, nil
	}
	skill0, _ := record.Uint32(5)
	skill1, _ := record.Uint32(6)
	seen := make(map[uint32]bool)
	var out []uint32
	for _, skill := range []uint32{skill0, skill1} {
		if skill == 0 {
			continue
		}
		abilities, ok, err := s.SkillLineAbilitiesForSkill(skill)
		if err != nil || !ok {
			continue
		}
		for _, ab := range abilities {
			if ab.AcquireMethod != 2 {
				continue
			}
			spell, found, err := s.Spell(ab.Spell)
			if err != nil || !found {
				continue
			}
			if spell.Attributes&spellAttr0Passive == 0 {
				continue
			}
			if spell.SpellLevel != 0 {
				continue
			}
			if !seen[spell.ID] {
				seen[spell.ID] = true
				out = append(out, spell.ID)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// SpellName returns the name and subtext/rank for a spell from Spell.dbc.
func (s *Store) SpellName(id uint32) (string, string, bool, error) {
	file, err := s.File("Spell")
	if err != nil {
		return "", "", false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return "", "", false, nil
	}
	name, _ := record.String(136)
	rank, _ := record.String(153)
	return name, rank, true, nil
}

// AreaTableInfo mirrors the fields of AreaTableEntry used by exploration
// (DBCStructure.h:176): AreaBit (field 3) positions the zone in the
// PLAYER_EXPLORED_ZONES bitfield, ExplorationLevel (field 10) gates XP.
func (s *Store) AreaTableInfo(id uint32) (areaBit, explorationLevel int32, found bool, err error) {
	file, err := s.File("AreaTable")
	if err != nil {
		return 0, 0, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return 0, 0, false, nil
	}
	areaBit, err = record.Int32(3)
	if err != nil {
		return 0, 0, false, err
	}
	explorationLevel, err = record.Int32(10)
	if err != nil {
		return 0, 0, false, err
	}
	return areaBit, explorationLevel, true, nil
}

// WorldMapOverlayAreas mirrors WorldMapOverlayEntry (DBCStructure.h:1897):
// fields 2-5 carry up to four AreaTable ids covered by the overlay.
func (s *Store) WorldMapOverlayAreas(id uint32) ([4]uint32, bool, error) {
	file, err := s.File("WorldMapOverlay")
	if err != nil {
		return [4]uint32{}, false, err
	}
	record, ok := file.Find(id)
	if !ok {
		return [4]uint32{}, false, nil
	}
	var areas [4]uint32
	for i := 0; i < 4; i++ {
		area, err := record.Uint32(2 + i)
		if err != nil {
			return [4]uint32{}, false, err
		}
		areas[i] = area
	}
	return areas, true, nil
}

// gtMaxRating mirrors GT_MAX_RATING (DBCStructure.h:778).
const gtMaxRating = 32

// GtOCTClassCombatRatingScalar mirrors Player::GetRatingMultiplier
// (Player.cpp:5518-5532): the class-specific combat rating coefficient from
// gtOCTClassCombatRatingScalar.dbc. The DBC rows start at 1 while the
// CombatRating enum starts at 0, so cr+1.
func (s *Store) GtOCTClassCombatRatingScalar(classID uint32, cr uint32) (float32, bool, error) {
	if classID == 0 {
		return 0, false, nil
	}
	file, err := s.File("gtOCTClassCombatRatingScalar")
	if err != nil {
		return 0, false, err
	}
	index := (classID-1)*gtMaxRating + cr + 1
	record, ok := file.Find(index)
	if !ok {
		return 0, false, nil
	}
	val, err := record.Float32(0)
	if err != nil {
		return 0, false, err
	}
	return val, true, nil
}
