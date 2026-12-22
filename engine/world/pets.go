package world

import (
	"context"
	"database/sql"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	petSaveAsDeleted        uint8 = 0
	petSaveAsCurrent        uint8 = 1
	petSaveNotInSlot        uint8 = 2
	petStorageSlotNotInSlot uint8 = 100
	petTypeSummon           uint8 = 0
	petTypeHunter           uint8 = 1

	// Pet talk event ids (PetDefines.h:80-81): the SMSG_PET_ACTION_SOUND
	// payload for the 10% summon-pet talk arms (PetHandler.cpp:216, 346, 816).
	petTalkSpecialSpell uint32 = 0
	petTalkAttack       uint32 = 1
	// AI_REACTION_HOSTILE (Unit.h): the SMSG_AI_REACTION growl payload.
	aiReactionHostile    uint32 = 2
	creatureTypeDemon    uint32 = 3
	creatureTypeUndead   uint32 = 6
	creatureTypeHumanoid uint32 = 7 // CREATURE_TYPE_HUMANOID (SharedDefines.h:2667)

	// creatureTypeMaskHumanoidOrUndead mirrors CREATURE_TYPEMASK_HUMANOID_OR_UNDEAD
	// (SharedDefines.h:2677): (1 << (CREATURE_TYPE_HUMANOID-1)) | (1 << (CREATURE_TYPE_UNDEAD-1)).
	creatureTypeMaskHumanoidOrUndead uint32 = (1 << (creatureTypeHumanoid - 1)) | (1 << (creatureTypeUndead - 1))

	// creatureTypeMaskDemonOrUndead mirrors CREATURE_TYPEMASK_DEMON_OR_UNDEAD
	// (SharedDefines.h:2678): (1 << (CREATURE_TYPE_DEMON-1)) | (1 << (CREATURE_TYPE_UNDEAD-1)).
	creatureTypeMaskDemonOrUndead uint32 = (1 << (creatureTypeDemon - 1)) | (1 << (creatureTypeUndead - 1))

	petActionPassive   uint8  = 0x01
	petActionDisabled  uint8  = 0x81
	petActionEnabled   uint8  = 0xC1
	petSpellPassive    uint32 = 0x00000040
	petSpellNoAutocast uint32 = 0x00020000
	petFollowDistance         = float32(1.0)

	unitFieldSummonedBy       = 14
	unitFieldCreatedBy        = 16
	unitFieldPetNumber        = 75
	unitFieldPetNameTimestamp = 76
	unitFieldPetExperience    = 77
	unitFieldPetNextLevelExp  = 78
	unitFieldCreatedBySpell   = 81
	petFocusMax               = 100
	// petEnergyMax mirrors Unit::GetCreatePowerValue(POWER_ENERGY)
	// (Unit.cpp:9686-9688): 100 for every unit. Only DK ghouls and risen
	// allies display it (Pet.cpp:930-939).
	petEnergyMax    = 100
	petHappinessMax = 1050000
	// petTameStartHappiness mirrors Pet::CreateBaseAtTamed (Pet.cpp:830):
	// a freshly tamed pet starts at 166500, not at max happiness, so it
	// deals the UNHAPPY 75% damage leg until fed (Pet.cpp:707-714).
	petTameStartHappiness = 166500
)

// isPermanentPet mirrors Pet::IsPermanentPetFor (Pet.cpp:1832-1851):
// hunter pets are permanent; summon pets only for a warlock's demon or
// a death knight's undead.
func isPermanentPet(petType int64, ownerClass uint8, creatureType uint32) bool {
	return petType == int64(petTypeHunter) || petType == int64(petTypeSummon) && (ownerClass == 9 && creatureType == creatureTypeDemon || ownerClass == 6 && creatureType == creatureTypeUndead)
}

// petSpellActionType reports whether a bar slot type holds a spell action
// (Unit.h:594-598: UnitActionBarEntry::IsActionBarForSpell), as opposed to a
// command or reaction button.
func petSpellActionType(actionType uint8) bool {
	return actionType == petActionPassive || actionType == petActionDisabled || actionType == petActionEnabled
}

// makePetActionSlot packs a bar slot the way MAKE_UNIT_ACTION_BUTTON does
// (Unit.h:583): the action in the low 24 bits, the type in the high byte.
func makePetActionSlot(actionType uint8, action uint32) uint32 {
	return action&0x00FFFFFF | uint32(actionType)<<24
}

// loadPetActionBar reads the 10 packed action-bar slots from the pet's
// character_pet.abdata row. The string form is the GenerateActionBarData
// layout (Pet.cpp:485): "type action type action ..." with 20 tokens.
// CharmInfo::LoadPetActionBar (Unit.cpp:10123-10152) starts from the
// InitPetActionBar defaults and applies the row per slot, keeping the
// default on a bad token instead of rejecting the whole bar; unknown
// spells are cleared and non-autocastable spells forced ACT_PASSIVE
// (Unit.cpp:10144-10150, via normalizePetActionBarSlot).
func (s *session) loadPetActionBar(ctx context.Context, cdb interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, petID uint32, ownerGUID uint64) ([10]uint32, bool) {
	slots := [10]uint32{0x07000002, 0x07000001, 0x07000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x06000002, 0x06000001, 0x06000000}
	var abdata string
	if err := cdb.QueryRowContext(ctx, "SELECT COALESCE(abdata, '') FROM character_pet WHERE id = ? AND owner = ?", petID, ownerGUID).Scan(&abdata); err != nil {
		return slots, false
	}
	tokens := strings.Fields(abdata)
	if len(tokens) != 20 {
		// LoadPetActionBar returns the InitPetActionBar default bar
		// whole on a token-count mismatch (Unit.cpp:10128-10130);
		// later Add/Remove/SetSpellAutocast arms operate on that
		// default and GenerateActionBarData persists it, so the bar
		// is usable, not absent. Only a missing row reports false.
		return slots, true
	}
	for i := 0; i < 10; i++ {
		t, tErr := strconv.ParseUint(tokens[i*2], 10, 8)
		a, aErr := strconv.ParseUint(tokens[i*2+1], 10, 32)
		if tErr != nil || aErr != nil {
			continue
		}
		slots[i] = makePetActionSlot(uint8(t), uint32(a))
	}
	for i := range slots {
		slots[i] = s.normalizePetActionBarSlot(slots[i])
	}
	return slots, true
}

// savePetActionBar persists the 10 packed slots back to the pet's abdata.
func savePetActionBar(ctx context.Context, cdb interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, petID uint32, ownerGUID uint64, slots [10]uint32) {
	var sb strings.Builder
	for i, slot := range slots {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(strconv.FormatUint(uint64(slot>>24), 10))
		sb.WriteByte(' ')
		sb.WriteString(strconv.FormatUint(uint64(slot&0x00FFFFFF), 10))
	}
	_, _ = cdb.ExecContext(ctx, "UPDATE character_pet SET abdata = ? WHERE id = ? AND owner = ?", sb.String(), petID, ownerGUID)
}

// petSpellActiveByte normalizes a pet_spell.active value for the
// wire: the column stores the ActiveStates byte verbatim
// (Pet.cpp:1194-1196), but legacy level-up rows wrote 0/1 — 0 is no
// ActiveStates value and reads as ACT_DISABLED, the ACT_DECIDE
// autocastable default (Pet.cpp:1404-1411).
func petSpellActiveByte(active uint8) uint8 {
	if active == 0 {
		return petActionDisabled
	}
	return active
}

// addSpellToPetActionBar mirrors CharmInfo::AddSpellToActionBar
// (Unit.cpp:10053-10082) with the Pet::addSpell defaults (ACT_DECIDE,
// preferredSlot 0, Pet.cpp:1469): a rank of a chain already on the
// bar swaps the action in place keeping the slot type; else the
// first empty spell-type slot takes the spell as ACT_DISABLED when
// autocastable, ACT_PASSIVE otherwise. Passive spells never reach
// the bar (Pet::addSpell casts them instead, Pet.cpp:1465-1469).
func (s *session) addSpellToPetActionBar(slots [10]uint32, spellID uint32) ([10]uint32, bool) {
	if s == nil || spellID == 0 {
		return slots, false
	}
	newType := uint8(petActionPassive)
	if s.server != nil && s.server.Data != nil {
		if spell, found, err := s.server.Data.Spell(spellID); err == nil && found {
			if spell.Attributes&petSpellPassive != 0 {
				return slots, false
			}
			if spell.AttributesEx&petSpellNoAutocast == 0 {
				newType = petActionDisabled
			}
		}
	}
	if s.server != nil {
		first := s.server.getFirstSpellInChain(spellID)
		for i, slot := range slots {
			if !petSpellActionType(uint8(slot >> 24)) {
				continue
			}
			if action := slot & 0x00FFFFFF; action != 0 && s.server.getFirstSpellInChain(action) == first {
				slots[i] = makePetActionSlot(uint8(slot>>24), spellID)
				return slots, true
			}
		}
	}
	for i, slot := range slots {
		if slot&0x00FFFFFF == 0 && petSpellActionType(uint8(slot>>24)) {
			slots[i] = makePetActionSlot(newType, spellID)
			return slots, true
		}
	}
	return slots, false
}

func (s *session) normalizePetActionBarSlot(slot uint32) uint32 {
	actionType := uint8(slot >> 24)
	action := slot & 0x00FFFFFF
	if actionType != petActionPassive && actionType != petActionDisabled && actionType != petActionEnabled {
		return slot
	}
	if action == 0 {
		return uint32(petActionPassive) << 24
	}
	if s == nil || s.server == nil || s.server.Data == nil {
		return slot
	}
	spell, found, err := s.server.Data.Spell(action)
	if err != nil {
		return slot
	}
	if !found {
		return uint32(petActionPassive) << 24
	}
	if spell.Attributes&petSpellPassive != 0 || spell.AttributesEx&petSpellNoAutocast != 0 {
		return action | uint32(petActionPassive)<<24
	}
	return slot
}

func (s *Server) nextPetLowGUID(mapID, instanceID uint32) uint32 {
	s.objectsMu.Lock()
	defer s.objectsMu.Unlock()
	if s.nextPetGUID == nil {
		s.nextPetGUID = make(map[instanceAdmissionKey]uint32)
	}
	key := instanceAdmissionKey{MapID: mapID, InstanceID: instanceID}
	// ObjectGuidGenerator<HighGuid::Pet>::Generate (ObjectGuid.h:300-309):
	// overflow at next >= GetMaxCounter(Pet)-1 = 0xFFFFFE, so the last
	// counter handed out is 0xFFFFFD. The counter here is the last
	// issued value (pre-incremented below), hence the -1 shift.
	if s.nextPetGUID[key] >= 0x00FFFFFD {
		return 0
	}
	s.nextPetGUID[key]++
	return s.nextPetGUID[key]
}

func (s *session) activePetNumber() uint32 {
	if s == nil || s.player == nil {
		return 0
	}
	if s.player.PetNumber != 0 {
		return s.player.PetNumber
	}
	return uint32(s.player.PetGUID >> 24 & 0x00FFFFFF)
}

func (s *session) petNumberForGUID(guid uint64) uint32 {
	if s == nil || s.player == nil || s.player.PetGUID != guid || guid>>48 != 0xF140 {
		return 0
	}
	if s.player.PetNumber != 0 {
		return s.player.PetNumber
	}
	return uint32(guid >> 24 & 0x00FFFFFF)
}

func (s *session) petGUIDForNumber(number uint32) uint64 {
	if s != nil && s.player != nil && s.player.PetNumber == number && s.player.PetGUID != 0 {
		return s.player.PetGUID
	}
	return 0
}

func makePetGUID(number, counter uint32) uint64 {
	if counter == 0 {
		return 0 // ObjectGuid ctor (ObjectGuid.h:130): zero counter is the empty GUID
	}
	return uint64(0xF140)<<48 | uint64(number)<<24 | uint64(counter)
}

type petSpellRank struct {
	spellID  uint32
	minLevel uint32
	autocast bool
}

type petSpellChain []petSpellRank

var defaultPetSpells = map[uint32][]petSpellChain{
	// Imp (entry 416)
	416: {
		// Firebolt
		{
			{3110, 1, true},
			{7799, 8, true},
			{7800, 18, true},
			{7801, 28, true},
			{7802, 38, true},
			{11762, 48, true},
			{11763, 58, true},
			{27267, 68, true},
			{47964, 77, true},
		},
		// Blood Pact
		{
			{6307, 4, true},
			{7804, 14, true},
			{7805, 26, true},
			{11766, 38, true},
			{11767, 50, true},
			{27268, 62, true},
			{47982, 74, true},
		},
		// Phase Shift
		{
			{4511, 12, true},
		},
		// Fire Shield
		{
			{2947, 14, true},
			{8316, 24, true},
			{8317, 34, true},
			{11770, 44, true},
			{11771, 54, true},
			{27269, 64, true},
			{47983, 76, true},
		},
	},
	// Voidwalker (entry 1860)
	1860: {
		// Torment
		{
			{3716, 10, true},
			{7809, 20, true},
			{7810, 30, true},
			{7811, 40, true},
			{11774, 50, true},
			{11775, 60, true},
			{27270, 70, true},
			{47984, 77, true},
		},
		// Sacrifice
		{
			{7812, 16, false},
			{19438, 24, false},
			{19440, 32, false},
			{19441, 40, false},
			{19442, 48, false},
			{19443, 56, false},
			{27273, 64, false},
			{47985, 72, false},
			{47986, 80, false},
		},
		// Consume Shadows
		{
			{17767, 20, false},
			{17850, 28, false},
			{17851, 36, false},
			{17852, 44, false},
			{17853, 52, false},
			{17854, 60, false},
			{27272, 68, false},
			{47987, 76, false},
			{47988, 80, false},
		},
		// Suffering
		{
			{17735, 24, true},
			{17750, 34, true},
			{17751, 44, true},
			{17752, 54, true},
			{27271, 64, true},
			{33701, 72, true},
			{47989, 80, true},
		},
	},
	// Succubus (entry 1863)
	1863: {
		// Lash of Pain
		{
			{7814, 20, true},
			{7815, 28, true},
			{7816, 36, true},
			{11778, 44, true},
			{11779, 52, true},
			{11780, 60, true},
			{27274, 68, true},
			{47991, 76, true},
			{47992, 80, true},
		},
		// Soothing Kiss
		{
			{6360, 22, true},
			{7813, 32, true},
			{11784, 42, true},
			{11785, 52, true},
			{27275, 62, true},
		},
		// Seduction
		{
			{6358, 26, false},
		},
		// Lesser Invisibility
		{
			{7870, 32, false},
		},
	},
	// Felhunter (entry 417)
	417: {
		// Devour Magic
		{
			{19505, 30, true},
			{19731, 38, true},
			{19732, 46, true},
			{19733, 54, true},
			{19734, 62, true},
			{19735, 70, true},
			{27276, 74, true},
			{48011, 80, true},
		},
		// Spell Lock
		{
			{19647, 40, false},
			{19244, 50, false},
		},
		// Shadow Bite
		{
			{54049, 30, true},
			{54050, 42, true},
			{54051, 54, true},
			{54052, 66, true},
			{54053, 78, true},
		},
		// Fel Intelligence
		{
			{57564, 30, true},
			{57565, 42, true},
			{57566, 54, true},
			{57567, 66, true},
			{54424, 78, true},
		},
	},
	// Felguard (entry 17252)
	17252: {
		// Cleave
		{
			{30213, 50, true},
			{30219, 60, true},
			{30223, 70, true},
			{47994, 78, true},
		},
		// Intercept
		{
			{30151, 50, true},
			{30194, 60, true},
			{30198, 70, true},
			{47996, 78, true},
		},
		// Anguish
		{
			{30211, 50, true},
			{30148, 60, true},
			{30149, 70, true},
			{47993, 78, true},
		},
		// Demonic Frenzy
		{
			{32851, 50, true},
		},
	},
	// Water Elemental (entry 510)
	510: {
		{
			{31707, 50, true},
		},
		{
			{33395, 50, false},
		},
	},
	// Risen Ghoul (entry 26125)
	26125: {
		{
			{47468, 55, true},
		},
		{
			{47484, 55, false},
		},
		{
			{47481, 55, false},
		},
		{
			{47482, 55, false},
		},
	},
}

var defaultHunterPetSpells = []petSpellChain{
	// Growl
	{
		{2649, 1, true},
		{14916, 10, true},
		{14917, 20, true},
		{14918, 30, true},
		{14919, 40, true},
		{14920, 50, true},
		{14921, 60, true},
		{27047, 70, true},
		{48045, 80, true},
	},
	// Cower
	{
		{1742, 5, true},
		{1743, 15, true},
		{1744, 25, true},
		{1745, 35, true},
		{1746, 45, true},
		{1747, 55, true},
		{27048, 65, true},
		{48046, 75, true},
	},
}

type pSpell struct {
	id     uint32
	active uint8
}

// petLearnActiveState bridges the ACT_DECIDE arm of Pet::addSpell
// (Pet.cpp:1404-1411): an autocastable spell (SpellInfo::IsAutocastable,
// SpellInfo.cpp:1101-1108 — not passive, no
// SPELL_ATTR1_UNAUTOCASTABLE_BY_PET) stores ACT_DISABLED; everything else
// stores ACT_PASSIVE. pet_spell.active is packed verbatim into
// SMSG_PET_SPELLS (action << 24), so the wrong state makes a castable
// pet spell show as passive (unusable) or auto-cast from the start.
func (s *session) petLearnActiveState(spellID uint32) uint8 {
	if s != nil && s.server != nil && s.server.Data != nil {
		if spell, found, err := s.server.Data.Spell(spellID); err == nil && found &&
			spell.Attributes&spellAttributePassive == 0 &&
			spell.AttributesEx&spellAttr1UnautocastableByPet == 0 {
			return petActionDisabled
		}
	}
	return petActionPassive
}

// learnPetFamilyPassives bridges Pet::LearnPetPassives (Pet.cpp:1883-1902):
// the pet's creature family (creature_template.family) resolves passive
// spells via the DBC-built sPetFamilySpellsStore twin
// (wotlk.Store.PetFamilySpells); ACT_DECIDE on a passive stores ACT_PASSIVE
// (0x01, UnitDefines.h:330; Pet::addSpell, Pet.cpp:1404-1411).
// INSERT OR REPLACE keeps the load-path re-learn (Pet.cpp:383) idempotent.
func (s *session) learnPetFamilyPassives(ctx context.Context, petID uint32, entry uint32) {
	if s == nil || s.server == nil || s.server.Data == nil || petID == 0 || entry == 0 {
		return
	}
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return
	}
	var family int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(family, 0) FROM creature_template WHERE entry = ?", entry).Scan(&family); err != nil || family <= 0 {
		return
	}
	passives, err := s.server.Data.PetFamilySpells(uint32(family))
	if err != nil {
		return
	}
	for _, spellID := range passives {
		_, _ = cdb.ExecContext(ctx, "INSERT OR REPLACE INTO pet_spell (guid, spell, active) VALUES (?, ?, ?)", petID, spellID, s.petLearnActiveState(spellID))
	}
}

func getPetSpellsForLevel(entry uint32, level uint32) []pSpell {
	var result []pSpell
	chains, ok := defaultPetSpells[entry]
	if !ok {
		chains = defaultHunterPetSpells
	}
	for _, chain := range chains {
		var bestRank *petSpellRank
		for i := range chain {
			if chain[i].minLevel <= level {
				bestRank = &chain[i]
			}
		}
		if bestRank != nil {
			active := uint8(petActionDisabled)
			if bestRank.autocast {
				active = uint8(petActionEnabled)
			}
			result = append(result, pSpell{id: bestRank.spellID, active: active})
		}
	}
	return result
}

func getPetSpellChains(entry uint32) []petSpellChain {
	chains, ok := defaultPetSpells[entry]
	if !ok {
		chains = defaultHunterPetSpells
	}
	return chains
}

func (s *session) generatePetName(ctx context.Context, entry uint32) string {
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && entry != 0 {
		wdb := s.server.WorldStore.DB
		var half0, half1 []string
		rows0, err0 := wdb.QueryContext(ctx, "SELECT word FROM pet_name_generation WHERE entry = ? AND half = 0", entry)
		if err0 == nil {
			defer rows0.Close()
			for rows0.Next() {
				var w string
				if rows0.Scan(&w) == nil {
					half0 = append(half0, w)
				}
			}
		}
		rows1, err1 := wdb.QueryContext(ctx, "SELECT word FROM pet_name_generation WHERE entry = ? AND half = 1", entry)
		if err1 == nil {
			defer rows1.Close()
			for rows1.Next() {
				var w string
				if rows1.Scan(&w) == nil {
					half1 = append(half1, w)
				}
			}
		}
		if len(half0) > 0 && len(half1) > 0 {
			now := time.Now().UnixNano()
			idx0 := int(now % int64(len(half0)))
			idx1 := int((now / 1000) % int64(len(half1)))
			return half0[idx0] + half1[idx1]
		}
	}
	// sObjectMgr->GeneratePetName returns empty when the entry has no
	// pet_name_generation rows (Player.cpp:26989 guards on it); the
	// template-name fallback lives in petTemplateName, not here.
	return ""
}

// petTemplateName mirrors the fresh-summon name in Pet::Create
// (Pet.cpp:1853-1872): a newly created pet takes its creature template
// name. GeneratePetName never runs on the fresh path
// (Player.cpp:27004-27041 has no rename arm).
func (s *session) petTemplateName(ctx context.Context, entry uint32) string {
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && entry != 0 {
		var cName string
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT name FROM creature_template WHERE entry = ?", entry).Scan(&cName); err == nil && cName != "" {
			return cName
		}
	}
	return "Pet"
}

func (s *session) getPetStats(ctx context.Context, entry uint32, level uint32, petType uint8, petNumber uint32) (curHealth, maxHealth, curMana, maxMana uint32) {
	if level == 0 {
		level = 1
	}
	// Guardian::UpdateStats owner arms (StatSystem.cpp:1202-1257) folded
	// through Guardian::UpdateMaxHealth / UpdateMaxPower
	// (StatSystem.cpp:1337-1379): the pet's max health and mana grow with
	// the owner's stamina / intellect. The entry is captured before the
	// hunter-pet pet_levelstats remap below — the ghoul and health
	// multiplicator arms key on the real creature entry. Go applies these
	// at the pet stat-compute points (summon, level-up); C++ also
	// recomputes on owner stat changes, which Go has no hook for.
	healthBonus := s.petOwnerStaminaHealthBonus(entry, petType, petNumber)
	manaBonus := s.petOwnerIntellectManaBonus(entry)
	statEntry := entry
	if petType == 1 {
		statEntry = 1
	}
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && statEntry != 0 {
		var hp, mana int64
		err := s.server.WorldStore.DB.QueryRowContext(ctx,
			"SELECT hp, mana FROM pet_levelstats WHERE creature_entry = ? AND level = ?", statEntry, level).Scan(&hp, &mana)
		if err == nil && hp > 0 {
			maxHP := uint32(hp) + healthBonus
			maxMP := uint32(mana) + manaBonus
			return maxHP, maxHP, maxMP, maxMP
		}
	}
	hp := level*35 + healthBonus
	if hp < 100 {
		hp = 100
	}
	mana := level*30 + manaBonus
	if mana < 80 {
		mana = 80
	}
	return hp, hp, mana, mana
}

// petHealthMultiplicator mirrors the entry switch in
// Guardian::UpdateMaxHealth (StatSystem.cpp:1339-1350).
func petHealthMultiplicator(entry uint32) float64 {
	switch entry {
	case 416: // ENTRY_IMP
		return 8.4
	case 1860: // ENTRY_VOIDWALKER
		return 11.0
	case 1863: // ENTRY_SUCCUBUS
		return 9.1
	case 417: // ENTRY_FELHUNTER
		return 9.5
	case 17252: // ENTRY_FELGUARD
		return 11.0
	case 28017: // ENTRY_BLOODWORM
		return 1.0
	default:
		return 10.0
	}
}

// petOwnerStaminaScale is the owner-stamina scale arm of
// Guardian::UpdateStats(STAT_STAMINA) (StatSystem.cpp:1225-1249) without the
// health multiplicator: the raw ownersBonus added to the pet's UNIT_FIELD_STAT2
// by SetStat (StatSystem.cpp:1268). Ghouls and risen allies scale at 0.3
// (+ Ravenous Dead and Glyph of the Ghoul), warlock pets at 0.75, and
// everything else at 0.45 (+ Wild Hunt rank 1/2 effect-0 for hunter pets).
func (s *session) petOwnerStaminaScale(entry uint32, petType uint8, petNumber uint32) float64 {
	if s == nil || s.player == nil || s.server == nil {
		return 0
	}
	var mod float64
	switch {
	case entry == 26125 || entry == 30230:
		// IsPetGhoul / IsRisenAlly (TemporarySummon.h:81-82,
		// StatSystem.cpp:1204-1218).
		mod = 0.3
		if pct := s.ravenousDeadStatMod(); pct != 0 {
			mod += float64(pct) / 100
		}
		if amt, ok := s.auraEffectAmount(58686, 0); ok {
			mod += float64(amt) / 100
		}
	case s.player.Class == 9 && petType == petTypeSummon:
		// Warlock pets (StatSystem.cpp:1227-1230): 75% of owner stamina.
		// C++ gates on IsPet(); Go's warlock character pets are demons.
		mod = 0.75
	default:
		mod = 0.45
		if petType == petTypeHunter && petNumber != 0 && s.server.Data != nil {
			// Wild Hunt (StatSystem.cpp:1234-1243): rank 1 (62758)
			// checked first, then rank 2 (62762); the stamina arm reads
			// EFFECT_0 (the bonus-damage arm reads EFFECT_1).
			if talent := s.petWildHuntTalent(petNumber); talent != 0 {
				if tspell, found, terr := s.server.Data.Spell(talent); terr == nil && found && len(tspell.Effects) > 0 {
					mod *= 1 + float64(tspell.Effects[0].CalcValue())/100
				}
			}
		}
	}
	return mod
}

// petOwnerStrengthScale is the strength arm of
// Guardian::UpdateStats(STAT_STRENGTH) (StatSystem.cpp:1204-1218): ghouls
// and risen allies gain 0.7 of the owner's strength, Ravenous Dead scaling
// the mod by AddPct and Glyph of the Ghoul adding flat — the same two
// adjustments as the stamina arm, on the 0.7 base. Other pets gain nothing.
func (s *session) petOwnerStrengthScale(entry uint32) float64 {
	if s == nil || s.player == nil || (entry != 26125 && entry != 30230) {
		return 0
	}
	mod := 0.7
	if pct := s.ravenousDeadStatMod(); pct != 0 {
		mod *= 1 + float64(pct)/100
	}
	if amt, ok := s.auraEffectAmount(58686, 0); ok {
		mod += float64(amt) / 100
	}
	return mod
}

// petOwnerStaminaHealthBonus mirrors the owner-stamina arm of
// Guardian::UpdateStats(STAT_STAMINA) (StatSystem.cpp:1225-1249) folded
// through Guardian::UpdateMaxHealth (StatSystem.cpp:1352-1356): the pet's max
// health gains ownersBonus * multiplicator.
func (s *session) petOwnerStaminaHealthBonus(entry uint32, petType uint8, petNumber uint32) uint32 {
	if s == nil || s.player == nil || s.server == nil {
		return 0
	}
	var stamina uint32
	if len(s.player.Stats) > 2 {
		stamina = s.player.Stats[2]
	}
	return uint32(float64(stamina) * s.petOwnerStaminaScale(entry, petType, petNumber) * petHealthMultiplicator(entry))
}

// petOwnerIntellectScale is the intellect arm of Guardian::UpdateStats
// (StatSystem.cpp:1251-1257) without the mana multiplicator: the raw
// ownersBonus added to the pet's UNIT_FIELD_STAT3 by SetStat
// (StatSystem.cpp:1268). Warlock and mage pets gain 30% of the owner's
// intellect.
func (s *session) petOwnerIntellectScale() float64 {
	if s == nil || s.player == nil {
		return 0
	}
	if s.player.Class != 9 && s.player.Class != 8 {
		return 0
	}
	return 0.3
}

// petOwnerIntellectManaBonus mirrors the intellect arm of
// Guardian::UpdateStats (StatSystem.cpp:1251-1257) folded through
// Guardian::UpdateMaxPower (StatSystem.cpp:1359-1379): warlock and mage pets
// gain 30% of the owner's intellect, times the entry mana multiplicator
// (imp 4.95, voidwalker/succubus/felhunter/felguard 11.5, default 15.0) —
// the owner bonus flows through the same multiplicator as the aura feed in
// C++, not a flat 15.0.
func (s *session) petOwnerIntellectManaBonus(entry uint32) uint32 {
	if s == nil || s.player == nil {
		return 0
	}
	var intellect uint32
	if len(s.player.Stats) > 3 {
		intellect = s.player.Stats[3]
	}
	return uint32(float64(intellect) * s.petOwnerIntellectScale() * petManaMultiplicator(entry))
}

// petGuardianFieldStats mirrors the UNIT_FIELD_STAT0..4 writes in
// Guardian::UpdateStats (StatSystem.cpp:1266-1282): SetStat(stat) stores
// int32(GetTotalStatValue(stat) + ownersBonus) — the aura-fed value, not the
// raw DB create-stat the broadcasts carried before. GetTotalStatValue(stat)
// (Unit.cpp: GetTotalStatValue = ((flat BASE_VALUE + createStat) * BASE_PCT +
// aura-29 flat TOTAL_VALUE) * aura-137 pct TOTAL_PCT) is the petGuardianStat
// fold (SpellAuraEffects.cpp:3379-3413, 3525-3566), fed into SetStat on every
// aura apply/remove through HandleStatFlatModifier/SetStatPctModifier ->
// UpdateUnitMod -> UpdateStats (Unit.cpp:9304-9310). The owner bonus arms are
// stamina (ghoul/risen 0.3 + Ravenous Dead + Glyph of the Ghoul, warlock pet
// 0.75, else 0.45 + Wild Hunt; StatSystem.cpp:1225-1249), strength
// (ghoul/risen 0.7 with the same two adjustments; :1204-1218 — the
// commented-out 0.3 arm below it is dead) and intellect
// (warlock/mage pet 0.30; :1251-1257). Agility and spirit carry no
// owner bonus. motion.Stats stays the raw DB create-stat (the
// petGuardianStat base); these fed values go to the UNIT_FIELD_STAT0+index
// broadcasts at the pet stat-compute points (summon, level-up, owner-stat
// change). SetStat routes through SetStatInt32Value (Object.cpp:764-770),
// so negative totals clamp at 0 rather than wrapping.
func (s *session) petGuardianFieldStats(motion *creatureMotion, entry uint32, petType uint8, petNumber uint32) [5]uint32 {
	return s.petGuardianFieldStatsWithStaminaScale(motion, entry, petType, petNumber, s.petOwnerStaminaScale(entry, petType, petNumber))
}

// petGuardianFieldStatsWithStaminaScale is petGuardianFieldStats with the
// owner stamina scale supplied pre-resolved: the scale's aura reads
// (ravenousDeadStatMod, auraEffectAmount) take the owner's castMu, so
// callers holding motionMu must resolve it before the span.
func (s *session) petGuardianFieldStatsWithStaminaScale(motion *creatureMotion, entry uint32, petType uint8, petNumber uint32, staminaScale float64) [5]uint32 {
	var out [5]uint32
	if s == nil || s.server == nil || motion == nil {
		return out
	}
	key := creatureAuraKeyForMotion(motion)
	var ownerStrength, ownerStamina, ownerIntellect uint32
	if s.player != nil && len(s.player.Stats) > 3 {
		ownerStrength, ownerStamina, ownerIntellect = s.player.Stats[0], s.player.Stats[2], s.player.Stats[3]
	}
	strengthBonus := float64(ownerStrength) * s.petOwnerStrengthScale(entry)
	staminaBonus := float64(ownerStamina) * staminaScale
	intellectBonus := float64(ownerIntellect) * s.petOwnerIntellectScale()
	for stat := 0; stat < 5; stat++ {
		v := s.server.petGuardianStat(key, motion, stat)
		switch stat {
		case 0:
			v += strengthBonus
		case 2:
			v += staminaBonus
		case 3:
			v += intellectBonus
		}
		if v < 0 {
			v = 0
		}
		out[stat] = uint32(int32(v))
	}
	return out
}

// ravenousDeadStatMod mirrors the Ravenous Dead arm of the ghoul stat scale
// (spell_pet.cpp:1519-1521, spell_dk_pet_scaling_01 stamina leg): the owner's
// SPELL_AURA_MOD_TOTAL_STAT_PERCENTAGE (137) Death-Knight-family aura with
// SpellIconID 3010 at effect 0 carries the talent, whose effect-1 CalcValue
// is added flat to the scale (mod += CalcValue/100); the strength leg
// (spell_pet.cpp:1566) instead applies CalculatePct(mod, CalcValue).
func (s *session) ravenousDeadStatMod() int32 {
	if s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.EffectMask&1 == 0 {
			continue
		}
		auraSpell, found, err := s.server.Data.Spell(aura.SpellID)
		if err != nil || !found || auraSpell.SpellFamilyName != spellFamilyDeathKnight || auraSpell.SpellIconID != 3010 {
			continue
		}
		if len(auraSpell.Effects) == 0 || auraSpell.Effects[0].Aura != spellAuraModTotalStatPct {
			continue
		}
		if len(auraSpell.Effects) > 1 {
			return auraSpell.Effects[1].CalcValue()
		}
		return 0
	}
	return 0
}

func (s *session) getPetAttributes(ctx context.Context, entry, level uint32, petType uint8) [5]uint32 {
	attributes := [5]uint32{22, 22, 25, 28, 27}
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return attributes
	}
	if petType == 1 {
		entry = 1
	}
	var strength, agility, stamina, intellect, spirit int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT str, agi, sta, inte, spi FROM pet_levelstats WHERE creature_entry = ? AND level = ?", entry, level).Scan(&strength, &agility, &stamina, &intellect, &spirit); err == nil && strength >= 0 && agility >= 0 && stamina >= 0 && intellect >= 0 && spirit >= 0 {
		return [5]uint32{uint32(strength), uint32(agility), uint32(stamina), uint32(intellect), uint32(spirit)}
	}
	return attributes
}

func buildPetUpdate(petGUID uint64, petNumber, entry uint32, level uint32, modelID uint32, curHealth uint32, maxHealth uint32, curMana uint32, maxMana uint32, attributes [5]uint32, curHappiness uint32, ownerGUID uint64, faction uint32, petType uint8, createdBySpell, petExperience, petNextLevelXP uint32, boundingRadius, combatReach, scale, x, y, z, o float32, apBase, apMods uint32, apMult, minDmg, maxDmg float32, permanent bool, attackFactor, offhandAttackFactor, rangedAttackFactor, castFactor float64, pvpFlags uint8, movementFlags, movementFlagsExtra uint32) []byte {
	return buildPetUpdateForViewer(petGUID, petNumber, entry, level, modelID, curHealth, maxHealth, curMana, maxMana, attributes, curHappiness, ownerGUID, faction, petType, createdBySpell, petExperience, petNextLevelXP, boundingRadius, combatReach, scale, x, y, z, o, apBase, apMods, apMult, minDmg, maxDmg, permanent, attackFactor, offhandAttackFactor, rangedAttackFactor, castFactor, pvpFlags, movementFlags, movementFlagsExtra, true)
}

// buildPetUpdateForViewer: UF_FLAG_OWNER fields (stats, AP, damage,
// pet XP) reach only the owner viewer (Unit.cpp:13824-13825).
func buildPetUpdateForViewer(petGUID uint64, petNumber, entry uint32, level uint32, modelID uint32, curHealth uint32, maxHealth uint32, curMana uint32, maxMana uint32, attributes [5]uint32, curHappiness uint32, ownerGUID uint64, faction uint32, petType uint8, createdBySpell, petExperience, petNextLevelXP uint32, boundingRadius, combatReach, scale, x, y, z, o float32, apBase, apMods uint32, apMult, minDmg, maxDmg float32, permanent bool, attackFactor, offhandAttackFactor, rangedAttackFactor, castFactor float64, pvpFlags uint8, movementFlags, movementFlagsExtra uint32, ownerViewer bool) []byte {
	values := make([]uint32, creatureValuesCount)
	values[0] = uint32(petGUID)
	values[1] = uint32(petGUID >> 32)
	values[objectFieldType] = creatureTypeMask
	values[objectFieldEntry] = entry
	values[objectFieldScale] = math.Float32bits(scale)
	values[unitFieldHealth] = curHealth
	values[unitFieldMaxHealth] = maxHealth
	values[unitFieldPower1] = curMana
	values[unitFieldMaxPower1] = maxMana
	values[unitFieldBaseMana] = maxMana
	for index, value := range attributes {
		values[unitFieldStat0+index] = value
	}
	values[unitFieldLevel] = maxUint32(level, 1)
	values[unitFieldFaction] = faction
	values[unitFieldFlags] = unitFlagPlayerControlled
	values[unitFieldFlags2] = unitFlag2RegeneratePower
	// Unit::SetMinion add-arm (Unit.cpp:6089-6090): the minion's whole
	// UNIT_FIELD_BYTES_2 PvP byte is copied from the owner (PvP, FFA
	// and sanctuary bits alike), so the create block carries the
	// owner's byte 1 verbatim. Sheath (byte 0) and shapeshift (byte 3)
	// stay 0 for a fresh pet.
	values[unitFieldBytes2] = uint32(pvpFlags) << 8
	// The advertised fields carry the SCALED values in C++
	// (ApplyAttackTimePercentMod / ApplyCastTimePercentMod write the
	// fields, Unit.cpp:10847-10877) over the pet's pristine 2000ms base
	// (registerPetMotion) — the same factors the pet swing interval
	// folds (pet_combat.go), aura 9 on BASE_ATTACK only.
	values[unitModCastSpeed] = math.Float32bits(float32(castFactor))
	values[unitFieldHoverHeight] = math.Float32bits(1)
	values[unitFieldAttackTime] = uint32(2000 * attackFactor)
	values[unitFieldAttackTimeOffhand] = uint32(2000 * offhandAttackFactor)
	// Pet::Pet sets RANGED_ATTACK to BASE_ATTACK_TIME too (Pet.cpp:885).
	values[unitFieldRangedAttackTime] = uint32(2000 * rangedAttackFactor)
	// Guardian::UpdateAttackPowerAndDamage (StatSystem.cpp:1468-1476):
	// UNIT_FIELD_ATTACK_POWER = (int32)base_attPower,
	// UNIT_FIELD_ATTACK_POWER_MODS = (int32)attPowerMod,
	// UNIT_FIELD_ATTACK_POWER_MULTIPLIER = attPowerMultiplier.
	values[unitFieldAttackPower] = apBase
	values[unitFieldAttackPowerMods] = apMods
	values[unitFieldAttackPowerMultiplier] = math.Float32bits(apMult)
	// Guardian::UpdateDamagePhysical (StatSystem.cpp:1479-1554) writes the
	// pet's weapon-damage range to UNIT_FIELD_MINDAMAGE/MAXDAMAGE at
	// stat-update time.
	values[unitFieldMinDamage] = math.Float32bits(minDmg)
	values[unitFieldMaxDamage] = math.Float32bits(maxDmg)
	values[unitFieldBoundingRadius] = math.Float32bits(boundingRadius)
	values[unitFieldCombatReach] = math.Float32bits(combatReach)
	values[unitFieldDisplayID] = modelID
	values[unitFieldNativeDisplayID] = modelID
	values[unitFieldCreatedBySpell] = createdBySpell
	values[unitFieldSummonedBy] = uint32(ownerGUID)
	values[unitFieldSummonedBy+1] = uint32(ownerGUID >> 32)
	values[unitFieldCreatedBy] = uint32(ownerGUID)
	values[unitFieldCreatedBy+1] = uint32(ownerGUID >> 32)
	values[unitFieldPetExperience] = petExperience
	petClass, powerType := uint32(8), uint32(0)
	if petType == 1 {
		petClass, powerType = 1, 2
		values[unitFieldPower1+2] = petFocusMax
		values[unitFieldMaxPower1+2] = petFocusMax
		values[unitFieldPower1+4] = curHappiness
		values[unitFieldMaxPower1+4] = petHappinessMax
	}
	// Pet::InitStatsForLevel (Pet.cpp:930-939): DK ghouls and risen allies
	// display POWER_ENERGY, full at summon (SetFullPower(POWER_ENERGY)).
	if entry == 26125 || entry == 30230 {
		powerType = petPowerTypeEnergy
		values[unitFieldPower1+petPowerTypeEnergy] = petEnergyMax
		values[unitFieldMaxPower1+petPowerTypeEnergy] = petEnergyMax
	}
	values[unitFieldBytes0] = petClass<<8 | powerType<<24
	// CharmInfo::SetPetNumber (Unit.cpp:10114-10121): a temporary pet
	// keeps its number in memory but sends UNIT_FIELD_PETNUMBER 0
	// (Pet::IsPermanentPetFor, Pet.cpp:1832-1851).
	displayNumber := petNumber
	if !permanent {
		displayNumber = 0
	}
	values[unitFieldPetNumber] = displayNumber
	values[unitFieldPetNameTimestamp] = uint32(time.Now().Unix())
	if petNextLevelXP != 0 {
		values[unitFieldPetNextLevelExp] = petNextLevelXP
	}

	mask := protocol.NewUpdateMask(len(values))
	for index, value := range values {
		// DYNAMIC fields (79/82) forced even at zero (Object.cpp:76).
		// This create goes to the owner, so UF_FLAG_OWNER fields ride
		// along; private-only fields (e.g. RANGEDATTACKTIME) do not
		// (Unit.cpp:13818-13840).
		if value == 0 && index != unitFieldDynamicFlags && index != unitFieldNPCFlags {
			continue
		}
		if creatureFieldVisibility(index) == 2 {
			continue
		}
		if !ownerViewer && creatureFieldVisibility(index) == 1 {
			continue
		}
		_ = mask.Set(index)
	}
	block := protocol.NewBuffer(256)
	// Both callers are spawnPet's AddToMap broadcast, inside the
	// IsNewObject window (Map.cpp:676-678): CREATE_OBJECT2.
	block.WriteU8(protocol.UpdateCreateObject2)
	block.WritePackedGUID(petGUID)
	block.WriteU8(3) // Type: Unit
	block.WriteU16(creatureUpdateFlags)
	// Unit::BuildMovementPacket live word (Unit.cpp:13274-13277),
	// spline bit masked by the caller (no create spline leg).
	writeRawMovementInfo(block, movementInfo{
		Flags: movementFlags, Flags2: uint16(movementFlagsExtra), Time: gameTimeMS(),
		X: x, Y: y, Z: z, Orientation: o,
	})
	for _, speed := range []float32{2.5, 7.0, 4.5, 4.722222, 2.5, 7.0, 4.5, 3.141594, 3.14} {
		block.WriteF32(speed)
	}
	block.WriteU8(uint8(mask.BlockCount()))
	mask.AppendTo(block)
	for index, value := range values {
		if mask.Has(index) {
			block.WriteU32(value)
		}
	}
	return block.Bytes()
}

func (s *session) resetPetTalentsAtLogin(ctx context.Context) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.player.AtLogin&uint32(atLoginResetPetTalents) == 0 {
		return true
	}
	cdb := s.server.CharactersStore.DB
	if _, err := cdb.ExecContext(ctx, "UPDATE characters SET at_login = at_login & ~16 WHERE guid = ?", s.playerGUID); err != nil {
		s.debug("pet talent reset flag update failed", "account", s.accountName, "error", err)
		return false
	}
	s.player.AtLogin &^= uint32(atLoginResetPetTalents)
	if s.server.Data == nil {
		return true
	}
	petTalents, err := s.server.Data.PetTalentSpells()
	if err != nil {
		s.debug("pet talent spell lookup failed", "account", s.accountName, "error", err)
		return true
	}
	rows, err := cdb.QueryContext(ctx, "SELECT ps.guid, ps.spell FROM pet_spell ps JOIN character_pet cp ON cp.id = ps.guid WHERE cp.owner = ?", s.playerGUID)
	if err != nil {
		s.debug("pet talent reset query failed", "account", s.accountName, "error", err)
		return true
	}
	type petSpell struct{ guid, spell uint32 }
	var removals []petSpell
	for rows.Next() {
		var removal petSpell
		if rows.Scan(&removal.guid, &removal.spell) == nil {
			if _, found := petTalents[removal.spell]; found {
				removals = append(removals, removal)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.debug("pet talent reset rows failed", "account", s.accountName, "error", err)
		return true
	}
	for _, removal := range removals {
		if _, err := cdb.ExecContext(ctx, "DELETE FROM pet_spell WHERE guid = ? AND spell = ?", removal.guid, removal.spell); err != nil {
			s.debug("pet talent spell removal failed", "account", s.accountName, "pet", removal.guid, "spell", removal.spell, "error", err)
		}
	}
	return true
}

// activePetLearnedTalentSpells returns the active pet's learned talent spell
// IDs (pet_spell rows whose spell is a pet talent per the DBC set). Used as
// the m_usedTalentCount>0 proxy for Player::ResetPetTalents (Player.cpp:9612)
// and its gossip-option visibility gate (Player.cpp:14462).
func (s *session) activePetLearnedTalentSpells(ctx context.Context) []uint32 {
	petNumber := s.activePetNumber()
	if petNumber == 0 || s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return nil
	}
	petTalents, err := s.server.Data.PetTalentSpells()
	if err != nil {
		s.debug("pet talent spell lookup failed", "account", s.accountName, "error", err)
		return nil
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT spell FROM pet_spell WHERE guid = ?", petNumber)
	if err != nil {
		s.debug("pet talent spell query failed", "account", s.accountName, "pet", petNumber, "error", err)
		return nil
	}
	defer rows.Close()
	var spells []uint32
	for rows.Next() {
		var spell uint32
		if rows.Scan(&spell) == nil {
			if _, found := petTalents[spell]; found {
				spells = append(spells, spell)
			}
		}
	}
	return spells
}

// activePetIsHunterType reports whether the active pet's stored type is
// HUNTER_PET (PetDefines.h:32) — the getPetType()!=HUNTER_PET arm of the
// GOSSIP_OPTION_UNLEARNPETTALENTS visibility gate (Player.cpp:14462).
func (s *session) activePetIsHunterType(ctx context.Context) bool {
	petNumber := s.activePetNumber()
	if petNumber == 0 || s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var petType int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT PetType FROM character_pet WHERE id = ? AND owner = ?", petNumber, s.playerGUID).Scan(&petType); err != nil {
		return false
	}
	return petType == int64(petTypeHunter)
}

// activePetSpellCount returns the active pet's total stored spell count — the
// m_spells.size() arm of the GOSSIP_OPTION_UNLEARNPETTALENTS visibility gate
// (Player.cpp:14462). pet_spell rows are the pet's full spell list (template
// spells are written at creation), so COUNT(*) is the Go model of m_spells.
func (s *session) activePetSpellCount(ctx context.Context) int {
	petNumber := s.activePetNumber()
	if petNumber == 0 || s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	var count int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM pet_spell WHERE guid = ?", petNumber).Scan(&count); err != nil {
		s.debug("pet spell count query failed", "account", s.accountName, "pet", petNumber, "error", err)
		return 0
	}
	return int(count)
}

// resetActivePetTalents mirrors Player::ResetPetTalents (Player.cpp:9612) +
// Pet::resetTalents (Pet.cpp:1629): the active hunter pet's learned talent
// spells are removed and the pet talent/spell frames resent. No-op when there
// is no active pet, the pet isn't a hunter pet, or it has no learned talent
// spells (the m_usedTalentCount == 0 early return, which sends no client
// packet). The creature-family PetTalentType check has no Go bridge — hunter
// pets always carry a talent type in practice. Returns true only when a
// pet's talents were actually reset, so callers that must resend the pet
// frame unconditionally (the Eluna ResetPetTalents binding) can send on
// the false paths without double-sending on success.
func (s *session) resetActivePetTalents(ctx context.Context) bool {
	petNumber := s.activePetNumber()
	if petNumber == 0 || s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	cdb := s.server.CharactersStore.DB
	var petType int64
	if err := cdb.QueryRowContext(ctx, "SELECT PetType FROM character_pet WHERE id = ? AND owner = ?", petNumber, s.playerGUID).Scan(&petType); err != nil || petType != int64(petTypeHunter) {
		return false
	}
	talentSpells := s.activePetLearnedTalentSpells(ctx)
	if len(talentSpells) == 0 {
		return false
	}
	// Pet::resetTalents (Pet.cpp:1629) clears AT_LOGIN_RESET_PET_TALENTS on
	// every interactive reset (Player::ResetPetTalents -> pet->resetTalents),
	// so a pending login-wipe set by `.reset pettalents` never double-wipes
	// re-learned talents at the next login.
	if _, err := cdb.ExecContext(ctx, "UPDATE characters SET at_login = at_login & ~16 WHERE guid = ?", s.playerGUID); err != nil {
		s.debug("pet talent at-login flag clear failed", "account", s.accountName, "error", err)
	}
	if s.player != nil {
		s.player.AtLogin &^= uint32(atLoginResetPetTalents)
	}
	for _, spell := range talentSpells {
		if _, err := cdb.ExecContext(ctx, "DELETE FROM pet_spell WHERE guid = ? AND spell = ?", petNumber, spell); err != nil {
			s.debug("pet talent spell removal failed", "account", s.accountName, "pet", petNumber, "spell", spell, "error", err)
		}
	}
	// Pet::resetTalents ends with PetSpellInitialize + Player::ResetPetTalents
	// with SendTalentsInfoData(true): resend the pet spell list and the talent
	// frame. The live motion follows the DB: Pet::resetTalents unlearns each
	// talent spell (Pet::removeSpell recomputes the free-points byte), so the
	// removed spells leave motion.Spells and a GM-set override drops.
	if petGUID := s.petGUIDForNumber(petNumber); petGUID != 0 {
		s.server.motionMu.Lock()
		if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID); motion != nil && motion.PetID == petNumber {
			for _, spell := range talentSpells {
				for j, sp := range motion.Spells {
					if sp == spell {
						motion.Spells = append(motion.Spells[:j], motion.Spells[j+1:]...)
						break
					}
				}
			}
			motion.PetFreeTalentPointsOverrideSet = false
		}
		s.server.motionMu.Unlock()
		s.sendPetSpells(ctx, petNumber, 0, 1)
	}
	_ = s.sendTalentsInfo(true)
	return true
}

// ShouldTemporarilyUnsummonSavedPet mirrors Player::IsPetNeedBeTemporaryUnsummoned
// (Player.cpp:25744-25747): !IsInWorld() || !IsAlive() || IsMounted().
// !IsAlive is health == 0 or the ghost flag; IsMounted is the mount unit
// flag or a mount display. There is no duration arm in C++ — a
// duration-summoned pet loads with m_duration 0 (LoadPetFromDB never
// restores it), so it is resummoned like any other pet. !IsInWorld has no
// Go twin; callers only run it for in-world sessions.
func ShouldTemporarilyUnsummonSavedPet(health, playerFlags, unitFlags, mountDisplay uint32) bool {
	return health == 0 || playerFlags&playerFlagGhost != 0 || unitFlags&unitFlagMount != 0 || mountDisplay != 0
}

// spawnPet loads or freshly summons the player's pet into the world.
// freshSummon marks a fresh SummonPet (Player.cpp:26984, 27080): only then
// is the creating spell's duration stamped as the live m_duration
// (Pet.h:54). DB loads — login, resummon, Call Pet, revive, stabled — go
// through LoadPetFromDB, which never restores m_duration, so a reloaded
// duration pet is permanent and carries no expiry stamp.
func (s *session) spawnPet(ctx context.Context, petID uint32, entry uint32, name string, level uint32, modelID uint32, curHealth uint32, maxHealth uint32, curMana uint32, maxMana uint32, reactState uint8, dest sessionDestSnapshot, freshSummon bool) {
	if s.player == nil || petID == 0 {
		return
	}
	if maxHealth > 0 && curHealth > maxHealth {
		curHealth = maxHealth
	}
	if maxMana > 0 && curMana > maxMana {
		curMana = maxMana
	}
	petCounter := s.server.nextPetLowGUID(s.player.Map, s.player.InstanceID)
	if petCounter == 0 {
		return
	}
	petGUID := makePetGUID(petID, petCounter)
	var createdBySpell, petType, petExperience, petHappiness int64
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(CreatedBySpell, 0), COALESCE(PetType, 0), COALESCE(exp, 0), COALESCE(curhappiness, 0) FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID).Scan(&createdBySpell, &petType, &petExperience, &petHappiness)
	}
	var creatureType int64
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT type FROM creature_template WHERE entry = ?", entry).Scan(&creatureType)
	}
	critter := uint32(creatureType) == creatureTypeCritter
	if !critter {
		s.player.PetGUID = petGUID
		s.player.PetNumber = petID
	} else {
		// Unit.cpp:6085-6087 (SetMinion add-arm): a SUMMON_TYPE_MINIPET summon
		// overwrites the player's critter GUID (UNIT_FIELD_CRITTER). A stale
		// tracked critter is destroy-wired out; C++ leaves the old TempSummon
		// to despawn on its own, Go has no motion registered for critters so
		// the client object is dropped here and its character_pet row removed.
		if old := s.player.CritterGUID; old != 0 && old != petGUID {
			s.destroyCritterObject(old)
			s.deleteCritterRow(ctx, s.player.CritterPetID)
		}
		s.player.CritterGUID = petGUID
		s.player.CritterPetID = petID
	}
	// Unit::SetMinion add-arm (Unit.cpp:6098-6100): a minion created by a
	// cooldown-started-on-event spell parks the owner's infinity (onHold)
	// cooldown. createdBySpell was read from character_pet above; a zero
	// value means no creating spell.
	if createdBySpell > 0 && createdBySpell <= int64(^uint32(0)) && s.server != nil && s.server.Data != nil {
		if minionSpell, found, err := s.server.Data.Spell(uint32(createdBySpell)); err == nil && found && s.server.spellIsCooldownStartedOnEvent(minionSpell) {
			s.startSpellCooldownOnHold(ctx, minionSpell, 0)
		}
	}
	if petHappiness < 0 {
		petHappiness = 0
	} else if petHappiness > int64(petHappinessMax) {
		petHappiness = int64(petHappinessMax)
	}
	petNextLevelXP := uint32(0)
	if petType == 1 && s.server != nil {
		petNextLevelXP = s.server.xpForLevel(ctx, uint32(level)+1) / 20
	}
	// Player::SummonPet (Player.cpp:27037): a fresh summon pet stamps
	// UNIT_FIELD_PETNEXTLEVELEXP 1000. DB loads leave it unset.
	if freshSummon && petType != 1 {
		petNextLevelXP = 1000
	}
	if !critter && createdBySpell > 0 && createdBySpell <= int64(^uint32(0)) {
		spellTarget := protocol.SpellTargetData{}
		if s.server != nil && s.server.Data != nil {
			if spellInfo, found, err := s.server.Data.Spell(uint32(createdBySpell)); err == nil && found {
				spellTarget = finalizeSessionSrcTarget(spellInfo, spellGoPacketTarget(spellInfo, spellTarget), false, s.player.X, s.player.Y, s.player.Z)
			}
		}
		packet := protocol.BuildSpellGo(s.playerGUID, s.playerGUID, 0, uint32(createdBySpell), spellCastFlagGo, uint32(time.Now().UnixMilli()), nil, nil, spellTarget)
		if err := s.write(uint16(protocol.OpcodeSMSG_SPELL_GO), packet, true); err != nil {
			s.debug("pet summon effect failed", "account", s.accountName, "petID", petID, "spell", createdBySpell, "error", err)
		} else if s.server != nil {
			s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_SPELL_GO), packet)
		}
	}

	if modelID == 0 && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && entry != 0 {
		var mID int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT modelid1 FROM creature_template WHERE entry = ?", entry).Scan(&mID); err == nil && mID > 0 {
			modelID = uint32(mID)
		}
	}
	if critter && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && entry != 0 {
		var displayID int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(NULLIF(modelid1, 0), NULLIF(modelid2, 0), NULLIF(modelid3, 0), NULLIF(modelid4, 0), 0) FROM creature_template WHERE entry = ?", entry).Scan(&displayID); err == nil && displayID > 0 {
			modelID = uint32(displayID)
		}
	}
	if modelID == 0 {
		switch entry {
		case 416:
			modelID = 4449
		case 1860:
			modelID = 1132
		case 1863:
			modelID = 4162
		case 417:
			modelID = 850
		case 17252:
			modelID = 14255
		case 510:
			modelID = 525
		case 26125:
			modelID = 24994
		default:
			modelID = 1132
		}
	}
	// Pet::InitStatsForLevel (Pet.cpp:890) sets the object scale from the
	// pet's native scale, and Creature::SetObjectScale (Creature.cpp:3199)
	// gives pets 1.0 bounding radius / 1.5 combat reach times that scale,
	// never the model-info values. Minipet critters are plain creatures
	// (SummonCreature, SpellEffects.cpp:2304), so they keep the model-info
	// values times the template scale instead.
	petScale := s.petNativeObjectScale(ctx, entry, level, uint8(petType))
	petBoundingRadius, petCombatReach := float32(0.306349), float32(1.5)
	if critter && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && modelID != 0 {
		var boundingRadius, combatReach float64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT BoundingRadius, CombatReach FROM creature_model_info WHERE DisplayID = ?", modelID).Scan(&boundingRadius, &combatReach); err == nil {
			if boundingRadius > 0 {
				petBoundingRadius = float32(boundingRadius) * petScale
			}
			if combatReach > 0 {
				petCombatReach = float32(combatReach) * petScale
			}
		}
	}
	if !critter {
		petBoundingRadius = 1.0 * petScale
		petCombatReach = 1.5 * petScale
	}

	faction := uint32(35)
	if s.server != nil {
		// Unit::InitTamedPet (Unit.cpp:11131): pet faction is the owner's
		// live GetFaction(), including faction overrides and 243 auras.
		faction = s.effectiveFactionTemplate(s.player.Race)
	}

	var petX, petY, petZ, petO float32
	if s.player != nil {
		petO = s.player.Orientation
		petX = s.player.X + (petCombatReach+petFollowDistance)*float32(math.Cos(float64(petO)+math.Pi/2))
		petY = s.player.Y + (petCombatReach+petFollowDistance)*float32(math.Sin(float64(petO)+math.Pi/2))
		petZ = s.player.Z
	}
	if dest.Has {
		// Spell::EffectSummonType (SpellEffects.cpp:2194-2405) summons at
		// the effect's m_destTargets slot, not the caster's close point:
		// the oculus call-drake +12z leg (oculus.cpp:424-428) rides this
		// slot via the dest resolver. A stamped dest wins; an unstamped
		// slot keeps the follow-offset position above (EffectSummonPet's
		// GetClosePoint shape, SpellEffects.cpp:3075).
		petX, petY, petZ = dest.X, dest.Y, dest.Z
	}

	var updateBlock []byte
	var updateBlockNonOwner []byte
	var critterSpawn *creatureSpawn
	if critter {
		stats := s.server.loadCreatureStats(ctx, entry)
		var npcFlags, dynamicFlags, rangeAttack int64
		var scale, hoverHeight, walkSpeed, runSpeed float64
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(npcflag, 0), COALESCE(dynamicflags, 0), COALESCE(scale, 1), COALESCE(HoverHeight, 1), COALESCE(speed_walk, 1), COALESCE(speed_run, 1.14286), COALESCE(RangeAttackTime, 2000) FROM creature_template WHERE entry = ?", entry).Scan(&npcFlags, &dynamicFlags, &scale, &hoverHeight, &walkSpeed, &runSpeed, &rangeAttack)
		}
		// Unit::SetMinion (Unit.cpp:6053-6057) sets
		// UNIT_FLAG_PLAYER_CONTROLLED on every player-owned minion;
		// SUMMON_TYPE_MINIPET summons are Minions, so vanity critters
		// broadcast it too. Non-critter pets hardcode it (pet_cooldowns.go)
		// and charmed creatures get it (creaturemotion.go) — only the
		// critter branch missed the OR. The SetMinion PvP-byte copy
		// (Unit.cpp:6089-6090) rides Bytes2 byte 1 the same way; the
		// critter has no motion record, so later PvP/FFA fan-outs
		// cannot reach it (a Go model delta, not a C++ one).
		spawn := creatureSpawn{GUID: uint32(petGUID), RawGUID: petGUID, Entry: entry, Map: s.player.Map, X: petX, Y: petY, Z: petZ, Orientation: petO, Model: modelID, Faction: faction, NPCFlags: uint32(npcFlags), UnitFlags: stats.UnitFlags | unitFlagPlayerControlled, UnitFlags2: unitFlag2RegeneratePower, DynamicFlags: uint32(dynamicFlags), CreatedBySpell: uint32(createdBySpell), OwnerGUID: s.playerGUID, Level: stats.Level, Health: stats.Health, MaxHealth: stats.MaxHealth, Scale: float32(scale), HoverHeight: float32(hoverHeight), BoundingRadius: petBoundingRadius, CombatReach: petCombatReach, WalkSpeed: normalizeTemplateWalkRate(float32(walkSpeed)), RunSpeed: normalizeTemplateRunRate(float32(runSpeed)), AttackTime: stats.AttackTime, RangedAttack: uint32(rangeAttack), Bytes2: uint32(s.player.PVPFlags) << 8, pvpFlagsKnown: true}
		critterSpawn = &spawn
		updateBlock = buildCreatureUpdate(ctx, spawn, s, true)
	} else {
		attributes := s.getPetAttributes(ctx, entry, level, uint8(petType))
		// The UNIT_FIELD_STAT0+index broadcast carries the aura-fed stats
		// (Guardian::UpdateStats -> SetStat); motion.Stats keeps the raw DB
		// create-stats as the petGuardianStat base.
		fieldStats := attributes
		s.registerPetMotion(ctx, petGUID, petID, uint8(petType), entry, level, faction, curHealth, maxHealth, curMana, maxMana, attributes, uint32(petHappiness), uint32(petExperience), petNextLevelXP, uint8(reactState), petCombatReach, petX, petY, petZ, petO)
		// Pet::InitStatsForLevel (Pet.cpp:885-890): base armor and the
		// native object scale are set from the pet's level at stat time.
		// The stored armor is the flat BASE_VALUE only — agility*2, the
		// aura flats and the 35% owner bonus fold live in petFullArmor
		// (Guardian::UpdateArmor, StatSystem.cpp:1316-1330).
		petArmor := s.petBaseArmor(ctx, entry, level, uint8(petType))
		var ownerArmor uint32
		if s.player != nil {
			ownerArmor = s.player.Armor
		}
		ownerArmorBonus := petOwnerArmorValue(uint8(petType), ownerArmor)
		var apBase, apMods uint32
		var apMult float32
		var minDmg, maxDmg float32
		// The owner-aura reads feeding the stat composition take the
		// owner's castMu (loadedAuras inside totalAttackPowerValue,
		// auraEffectAmount and the ghoul stamina scale); resolving them
		// here keeps the motionMu span below free of the castMu take,
		// breaking the motionMu->castMu leg the cross-mutex scan flagged
		// for spawnPet.
		ownerAuraSnap := s.petOwnerAuraSnapshot()
		ownerStaminaScale := s.petOwnerStaminaScale(entry, uint8(petType), uint32(petID))
		s.server.motionMu.Lock()
		if pm := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID); pm != nil && pm.PetID == petID {
			// Unit::SetMinion add-arm (Unit.cpp:6089-6090): the pet's
			// whole PvP byte copies the owner's at summon. Stamped
			// here rather than in registerPetMotion, so the Lua
			// spawn/summon events that funnel fires still read the
			// unseeded byte — C++ runs SetMinion (Pet.cpp:351)
			// before AddToMap fires them.
			pm.PVPFlags = s.player.PVPFlags
			pm.PVPFlagsKnown = true
			pm.Armor = petArmor
			pm.BaseScale = petScale // Pet::GetNativeObjectScale band is the recalc base
			pm.PetOwnerArmorBonus = ownerArmorBonus
			// Guardian::UpdateStats (StatSystem.cpp:1266-1282) writes the
			// aura-fed stats to UNIT_FIELD_STAT0+index at summon via
			// UpdateAllStats — the broadcast carries the fed values, not
			// the raw DB create-stats (pet auras load right after, so the
			// aura feed is empty here; the owner bonus is not).
			fieldStats = s.petGuardianFieldStatsWithStaminaScale(pm, entry, uint8(petType), uint32(petID), ownerStaminaScale)
			// Guardian::UpdateAttackPowerAndDamage (StatSystem.cpp:1468-1476)
			// writes the AP unit fields at stat-update time from the same
			// composition the melee path recomputes lazily.
			_, base, flat, mult := s.server.petGuardianAttackPowerWithOwnerAura(s, pm, ownerAuraSnap)
			apBase, apMods, apMult = uint32(int32(base)), uint32(flat), float32(mult)
			// Guardian::UpdateDamagePhysical (StatSystem.cpp:1479-1554)
			// writes UNIT_FIELD_MINDAMAGE/MAXDAMAGE at the same stat-update
			// time.
			rangeMin, rangeMax := s.server.petPhysicalDamageRangeWithOwnerAura(s, pm, ownerAuraSnap)
			minDmg, maxDmg = float32(rangeMin), float32(rangeMax)
			// Spell::EffectSummonType (SpellEffects.cpp:2214-2215) stamps the
			// creating spell's duration on the summon; TempSummon::InitStats
			// (TemporarySummon.cpp:168-173) banks it as m_lifetime/m_timer.
			// Only a fresh SummonPet stamps — LoadPetFromDB never restores
			// m_duration (Pet.cpp:45, 632-640), so a reloaded duration pet
			// is permanent, keeps a zero lifetime and skips the expiry sweep.
			if freshSummon && createdBySpell > 0 && createdBySpell <= int64(^uint32(0)) {
				if lifetime := s.petSpellSummonLifetime(uint32(createdBySpell)); lifetime > 0 {
					pm.TempSummonLifetime = lifetime
					pm.TempSummonExpiresAt = time.Now().Add(lifetime)
					// TemporarySummon.cpp:175-183: spell-duration guardians
					// stamp m_type = TEMPSUMMON_TIMED_DESPAWN — the timer
					// decrements unconditionally, even in combat.
					pm.TempSummonType = 2
				}
			}
		}
		s.server.motionMu.Unlock()
		attackFactor, offhandAttackFactor, rangedAttackFactor, castFactor := 1.0, 1.0, 1.0, 1.0
		if s.server != nil && s.player != nil {
			petKey := creatureAuraKey{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: petGUID}
			attackFactor = s.server.creatureAttackTimeFactor(petKey)
			offhandAttackFactor = s.server.creatureAttackTimeFactorArm(petKey, true)
			rangedAttackFactor = s.server.creatureRangedAttackTimeFactor(petKey)
			castFactor = s.server.creatureCastingSpeedCastFactor(petKey) * s.server.creatureCombatSlowCastFactor(petKey)
		}
		var petMoveFlags, petMoveFlagsExtra uint32
		if s.server != nil && s.player != nil {
			if motion := s.server.findCreatureMotion(s.player.Map, s.player.InstanceID, petGUID); motion != nil {
				s.server.motionMu.Lock()
				petMoveFlags, petMoveFlagsExtra = debugCreatureMovementFlags(motion)
				s.server.motionMu.Unlock()
				petMoveFlags &^= debugMoveFlagSplineEnabled
			}
		}
		updateBlockNonOwner = buildPetUpdateForViewer(petGUID, petID, entry, level, modelID, curHealth, maxHealth, curMana, maxMana, fieldStats, uint32(petHappiness), s.playerGUID, faction, uint8(petType), uint32(createdBySpell), uint32(petExperience), petNextLevelXP, petBoundingRadius, petCombatReach, petScale, petX, petY, petZ, petO, apBase, apMods, apMult, minDmg, maxDmg, isPermanentPet(petType, s.player.Class, uint32(creatureType)), attackFactor, offhandAttackFactor, rangedAttackFactor, castFactor, s.player.PVPFlags, petMoveFlags, petMoveFlagsExtra, false)
		updateBlock = buildPetUpdate(petGUID, petID, entry, level, modelID, curHealth, maxHealth, curMana, maxMana, fieldStats, uint32(petHappiness), s.playerGUID, faction, uint8(petType), uint32(createdBySpell), uint32(petExperience), petNextLevelXP, petBoundingRadius, petCombatReach, petScale, petX, petY, petZ, petO, apBase, apMods, apMult, minDmg, maxDmg, isPermanentPet(petType, s.player.Class, uint32(creatureType)), attackFactor, offhandAttackFactor, rangedAttackFactor, castFactor, s.player.PVPFlags, petMoveFlags, petMoveFlagsExtra)
	}
	updates := protocol.NewUpdateData()
	updates.AddUpdateBlock(updateBlock)
	if packet, err := updates.BuildPacket(s.compressionLevel()); err == nil && packet != nil {
		_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
		if s.server != nil {
			// The set fan-out is a creature create (Map::AddToMap ->
			// UpdateObjectVisibilityOnCreate -> CanSeeOrDetect), so
			// ghost observers receive it only through the grid-path
			// ghost filter; the owner's direct write above is ungated.
			petStats := s.server.loadCreatureStats(ctx, entry)
			filterSpawn := creatureSpawn{Entry: entry, X: petX, Y: petY, Z: petZ, PhaseMask: s.currentPlayerPhaseMask(),
				NPCFlags: petStats.NPCFlags, FlagsExtra: petStats.FlagsExtra, TypeFlags: petStats.TypeFlags}
			s.server.broadcastCreatureCreateToVisibleSetFromSessionBuilt(s, &filterSpawn,
				func(observer *session) (uint16, []byte) {
					if critterSpawn != nil {
						return creatureCreatePacketForObserver(ctx, *critterSpawn, observer, true)
					}
					updates := protocol.NewUpdateData()
					updates.AddUpdateBlock(updateBlockNonOwner)
					pkt, err := updates.BuildPacket(s.compressionLevel())
					if err != nil || pkt == nil {
						return 0, nil
					}
					return pkt.Opcode, pkt.Payload.Bytes()
				})
		}
	}

	if critter {
		s.debug("critter added to map", "account", s.accountName, "petID", petID, "entry", entry, "name", name)
		return
	}
	s.sendPlayerUpdate()
	s.loadPetAuras(ctx, petID, petGUID)
	// Pet.cpp:386: a pet loaded onto an arena map loses the auras
	// Unit::RemoveArenaAuras would strip (the far-teleport leg at
	// commands.go:359 covers a live pet entering an arena; this is
	// the load leg for a pet summoned after the owner is already
	// on the map).
	if mapEntry, found, err := s.server.Data.Map(s.player.Map); err == nil && found && mapEntry.IsBattleArena() {
		s.server.removeCreatureArenaAuras(creatureAuraKey{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: petGUID})
	}
	s.applyOwnerPetAuras(ctx, entry, petGUID)
	s.castPetPassiveSpells(ctx, petID, petGUID)
	if !s.updatePetOnLevelUp(ctx) {
		s.sendPetSpells(ctx, petID, entry, reactState)
	}

	s.debug("pet spawned", "account", s.accountName, "petID", petID, "entry", entry, "name", name, "level", level)
}

func (s *session) loadPetAuras(ctx context.Context, petID uint32, petGUID uint64) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return
	}
	fullState := true
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT casterGuid, spell, effectMask, recalculateMask, stackCount,
		amount0, amount1, amount2, base_amount0, base_amount1, base_amount2, maxDuration, remainTime, remainCharges, critChance, applyResilience
		FROM pet_aura WHERE guid = ? ORDER BY spell`, petID)
	if err != nil {
		if errorsMissingAuraTable(err) {
			fullState = false
			rows, err = s.server.CharactersStore.DB.QueryContext(ctx, `SELECT casterGuid, spell, effectMask, stackCount, amount0, maxDuration, remainTime, remainCharges
				FROM pet_aura WHERE guid = ? ORDER BY spell`, petID)
			if err != nil {
				return
			}
		} else {
			return
		}
	}
	defer rows.Close()
	petKey := creatureAuraKey{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: petGUID}
	loaded := make([]*activeAura, 0)
	var statAuraSpellID uint32
	var apAuraSpellID uint32
	var armorAuraSpellID uint32
	var attackCastAuraSpellID uint32
	var dmgAuraSpellID uint32
	offlineMs := int64(0)
	var petSaveTime int64
	_ = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(savetime, 0) FROM character_pet WHERE owner = ? AND id = ?", s.playerGUID, petID).Scan(&petSaveTime)
	now := time.Now().Unix()
	if petSaveTime > 0 && now > petSaveTime {
		offlineMs = (now - petSaveTime) * 1000
	}
	// Pet-aura load runs in two phases: the row scan below resolves each
	// aura's caster level through the live session/motion (motionMu) and
	// takes no auraMu, so a creature-caster row can no longer nest motionMu
	// under auraMu — the reverse of the melee parry-hasten order
	// (motionMu across creatureAttackTimeFactor). Only the map inserts in
	// the second phase below run under auraMu, in row order.
	pending := make([]*activeAura, 0)
	for rows.Next() {
		var casterValue any
		var spellID, effectMask, recalculateMask, stackCount, maxDuration, remainTime, remainCharges int64
		var amounts, baseAmounts [3]int64
		var critChance float64
		var applyResilience bool
		var scanErr error
		if fullState {
			scanErr = rows.Scan(&casterValue, &spellID, &effectMask, &recalculateMask, &stackCount, &amounts[0], &amounts[1], &amounts[2], &baseAmounts[0], &baseAmounts[1], &baseAmounts[2], &maxDuration, &remainTime, &remainCharges, &critChance, &applyResilience)
		} else {
			scanErr = rows.Scan(&casterValue, &spellID, &effectMask, &stackCount, &amounts[0], &maxDuration, &remainTime, &remainCharges)
		}
		if scanErr != nil || spellID <= 0 || spellID > int64(^uint32(0)) {
			continue
		}
		casterGUID := uint64(0)
		if casterValue != nil {
			var casterOK bool
			casterGUID, casterOK = ParseAuraGUID(casterValue)
			if !casterOK {
				continue
			}
		}
		spell, found, spellErr := s.server.Data.Spell(uint32(spellID))
		if spellErr != nil || !found {
			continue
		}
		if casterGUID == 0 {
			casterGUID = petGUID
		}
		casterLevel := s.auraStoredCasterLevel(casterGUID, spell)
		// Application-order stamp (Unit::RestoreDisplayId, Unit.cpp:10609):
		// auras load in DB row order, so stamps in row order preserve the
		// load order the restore twin scans.
		aura := &activeAura{SpellID: uint32(spellID), CasterGUID: casterGUID, TargetGUID: petGUID, TargetKey: petKey, EffectMask: uint8(effectMask) & 0x07, RecalculateMask: uint8(recalculateMask), CritChance: float32(critChance), ApplyResilience: applyResilience, Positive: true, CasterLevel: casterLevel, StoredCasterLevel: casterLevel, ApplySeq: s.server.nextAuraApplySeq()}
		for index := range amounts {
			aura.Amounts[index] = int32(amounts[index])
			aura.BaseAmounts[index] = int32(baseAmounts[index])
		}
		aura.HideDuration = spell.AttributesEx5&spellAttr5HideDuration != 0
		if maxDuration > 0 {
			aura.DurationMs = clampAuraDuration(maxDuration)
		}
		if remainTime > 0 {
			aura.RemainingMs = clampAuraDuration(remainTime)
		}
		if stackCount > 0 {
			aura.StackCount = uint8(stackCount)
		}
		if remainCharges > 0 {
			aura.RemainingCharges = uint8(remainCharges)
		}
		for index, effect := range spell.Effects {
			if effect.Effect == 0 || effect.Aura == 0 || effectMask&(1<<uint(index)) == 0 {
				continue
			}
			aura.AuraType = effect.Aura
			aura.MiscValue = effect.MiscValue
			if aura.Amounts[index] > 0 {
				aura.Amount = uint32(aura.Amounts[index])
			}
			aura.PeriodMs = effect.AuraPeriod
			if aura.Amount == 0 && effect.BasePoints >= 0 {
				aura.Amount = uint32(effect.BasePoints)
			}
			aura.Positive = !isHarmfulAura(effect.Aura)
			aura.StackAmount = spell.StackAmount
			break
		}
		if spell.ProcCharges > 0 {
			if aura.RemainingCharges == 0 || aura.RemainingCharges > uint8(spell.ProcCharges) {
				aura.RemainingCharges = uint8(spell.ProcCharges)
			}
		} else {
			aura.RemainingCharges = 0
		}
		// Aura::SetLoadedState (SpellAuras.cpp:1238-1243): the loaded
		// charge count re-derives m_isUsingCharges.
		aura.UsingCharges = aura.RemainingCharges != 0
		if aura.AuraType == 0 {
			continue
		}
		if aura.EffectMask == 0 {
			aura.EffectMask = 0x01
		}
		fadesWhileOffline := spell.AttributesEx4&0x00000004 != 0 && aura.SpellID != 15007
		if (!aura.Positive || fadesWhileOffline) && aura.RemainingMs > 0 && offlineMs > 0 {
			if offlineMs >= int64(aura.RemainingMs) {
				continue
			}
			aura.RemainingMs -= uint32(offlineMs)
		}
		if aura.DurationMs > 0 && aura.RemainingMs > aura.DurationMs {
			aura.RemainingMs = aura.DurationMs
		}
		pending = append(pending, aura)
		if spellHasStatModAura(spell) {
			statAuraSpellID = uint32(spellID)
		}
		if spellHasPetAttackPowerAura(spell) {
			apAuraSpellID = uint32(spellID)
		}
		if spellHasCreatureArmorAura(spell) {
			armorAuraSpellID = uint32(spellID)
		}
		if spellHasCreatureAttackCastAura(spell) {
			attackCastAuraSpellID = uint32(spellID)
		}
		if spellHasPetWeaponDamageAura(spell) {
			dmgAuraSpellID = uint32(spellID)
		}
	}
	s.server.auraMu.Lock()
	if s.server.creatureAuras == nil {
		s.server.creatureAuras = make(map[creatureAuraKey]map[uint32]struct{})
	}
	if s.server.creatureAuras[petKey] == nil {
		s.server.creatureAuras[petKey] = make(map[uint32]struct{})
	}
	if s.server.activeCreatureAuras == nil {
		s.server.activeCreatureAuras = make(map[creatureAuraKey]map[uint32]*activeAura)
	}
	if s.server.activeCreatureAuras[petKey] == nil {
		s.server.activeCreatureAuras[petKey] = make(map[uint32]*activeAura)
	}
	for _, aura := range pending {
		aura.Slot = s.server.firstFreeCreatureAuraSlot(petKey)
		s.server.creatureAuras[petKey][aura.SpellID] = struct{}{}
		s.server.activeCreatureAuras[petKey][aura.SpellID] = aura
		loaded = append(loaded, aura)
	}
	s.server.auraMu.Unlock()
	if len(loaded) == 0 {
		return
	}
	// Pet::_LoadAuras (Pet.cpp:1216-1290) ApplyForTargets runs the
	// full handler dispatch, so restored movement/control auras set
	// their latches (104/105/106/201/207) like a live apply; the
	// records are stored first, the funnel's post-store contract.
	if motion := s.server.findCreatureMotion(petKey.Map, petKey.InstanceID, petKey.GUID); motion != nil {
		for _, aura := range loaded {
			spell, found, err := s.server.Data.Spell(aura.SpellID)
			if err != nil || !found {
				continue
			}
			for i, eff := range spell.Effects {
				if aura.EffectMask&(1<<uint(i)) != 0 {
					s.server.applyCreatureControlAuraEffect(motion, eff.Aura)
				}
			}
		}
	}
	// Guardian::UpdateStats on pet aura load (StatSystem.cpp:1266-1282): the
	// DB-restored auras apply through the same UpdateStats path as live
	// applies in C++ (each _AddAura runs the stat handlers), so a restored
	// stamina/intellect aura must recompute the pet's aura-fed stats and
	// maxima — the summon broadcast above went out aura-free.
	if statAuraSpellID != 0 {
		s.server.recomputePetDerivedOnStatAuraChange(petKey, statAuraSpellID, true, nil)
	}
	// Guardian::UpdateAttackPowerAndDamage on the same load
	// (StatSystem.cpp:1274 / Unit.cpp:9336-9337): a restored strength, 99
	// or 166 aura recomputes the pet's AP unit fields — the summon
	// broadcast above went out aura-free.
	if apAuraSpellID != 0 {
		s.server.recomputePetAttackPowerOnAuraChange(petKey, apAuraSpellID)
	}
	// Guardian::UpdateArmor / Creature::UpdateArmor on the same load
	// (StatSystem.cpp:1317-1330, 1018-1022): a restored direct armor aura
	// rewrites UNIT_FIELD_RESISTANCES (armor) — the summon broadcast above
	// went out aura-free.
	if armorAuraSpellID != 0 {
		s.server.recomputeCreatureArmorOnAuraChange(petKey, armorAuraSpellID)
	}
	// ApplyAttackTimePercentMod / ApplyCastTimePercentMod on the same
	// load (Unit.cpp:10847-10877): a restored attack/cast-speed aura
	// rewrites the scaled attack-time and cast-speed fields — the summon
	// broadcast above went out aura-free. Rides the armor hook, which
	// fans out to the attack/cast recompute.
	if attackCastAuraSpellID != 0 && attackCastAuraSpellID != armorAuraSpellID {
		s.server.recomputeCreatureArmorOnAuraChange(petKey, attackCastAuraSpellID)
	}
	// Guardian::UpdateDamagePhysical on the same load (Unit.cpp:9335,
	// StatSystem.cpp:1479-1554): a restored 13/79 NORMAL-misc aura rewrites
	// UNIT_FIELD_MINDAMAGE/MAXDAMAGE — the summon broadcast above went out
	// aura-free.
	if dmgAuraSpellID != 0 {
		s.server.recomputePetDamageFieldsOnAuraChange(petKey, dmgAuraSpellID)
	}
	records := make([]protocol.AuraUpdateRecord, 0, len(loaded))
	for _, aura := range loaded {
		stackCount := aura.StackCount
		if aura.StackAmount == 0 {
			stackCount = aura.RemainingCharges
		}
		maxDuration, duration := aura.DurationMs, aura.RemainingMs
		if aura.HideDuration {
			maxDuration, duration = 0, 0
		}
		records = append(records, protocol.AuraUpdateRecord{CasterGUID: aura.CasterGUID, Slot: aura.Slot, SpellID: aura.SpellID, EffectMask: aura.EffectMask, Positive: aura.Positive, MaxDurationMs: maxDuration, DurationMs: duration, CasterLevel: aura.StoredCasterLevel, StackCount: stackCount})
		if aura.PeriodMs > 0 {
			s.scheduleCreaturePeriodicTick(aura, aura.PeriodMs)
		}
		if aura.DurationMs > 0 && aura.DurationMs < 18000000 {
			aura.Timer = time.AfterFunc(time.Duration(aura.RemainingMs)*time.Millisecond, func(spellID uint32, slot uint8, key creatureAuraKey) func() {
				return func() { s.expireCreatureAura(key, spellID, slot) }
			}(aura.SpellID, aura.Slot, petKey))
		}
	}
	for _, record := range records {
		packet := protocol.BuildAuraUpdateWithStackEffect(petGUID, record.CasterGUID, record.Slot, record.SpellID, false, record.Positive, record.MaxDurationMs, record.DurationMs, record.CasterLevel, record.StackCount, record.EffectMask)
		_ = s.write(uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet, true)
		s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_AURA_UPDATE), packet)
	}
}

// castPetPassiveSpells bridges the passive arm of Pet::addSpell
// (Pet.cpp:1466-1467): a passive spell in the pet's spellbook is cast on
// the pet itself, triggered, when learned — and again on load, since
// Pet::LoadPetFromDB re-adds every pet_spell row. Go learns the rows in
// learnPetFamilyPassives / getPetSpellsForLevel without casting them, so
// no pet passive ever became an aura: the scaling auras (spell_pet.cpp
// 34947/34902/35695/19591 family), Ferocious Inspiration, avoidance and
// every other pet passive were spellbook entries only. The cast runs at
// the end of spawnPet, after loadPetAuras, so a restored pet_aura row
// wins over a fresh cast (creatureHasAura guard). A missing Spell.dbc
// record skips silently; non-passive rows are untouched. A passive
// with a CasterAuraState casts only while that state holds
// (Pet.cpp:1466); the ModifyAuraState apply leg casts it when the
// state arrives (castPetAuraStatePassives).
func (s *session) castPetPassiveSpells(ctx context.Context, petID uint32, petGUID uint64) {
	if s == nil || s.server == nil || s.player == nil || petID == 0 || petGUID == 0 || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID)
	s.server.motionMu.Unlock()
	if motion == nil || motion.OwnerGUID != s.playerGUID {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT spell FROM pet_spell WHERE guid = ? ORDER BY spell", petID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var spellID uint32
		if rows.Scan(&spellID) != nil || spellID == 0 {
			continue
		}
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found || spell.Attributes&spellAttributePassive == 0 {
			continue
		}
		if spell.CasterAuraState != 0 {
			bit, ok := auraStateBit(spell.CasterAuraState)
			if !ok || s.server.creatureCasterAuraStateMask(motion)&bit == 0 {
				continue
			}
		}
		if s.server.creatureHasAura(motion, spellID) {
			continue
		}
		s.server.castCreatureSpellTriggered(ctx, motion, spellID, motion.GUID)
		s.applyPetCalculateBonuses(spell, motion)
	}
}

// applyPetCalculateBonuses is the DoEffectCalcAmount twin of
// spell_gen_pet_calculate (spell_pet.cpp:91-223, the one class in that
// file AddSC_pet_spell_scripts news — though the AddSC itself is never
// called from AddSpellsScripts, the arms are the live design): the owner-derived
// crit/hit/expertise additions its CalculateAmount* arms fold into the
// aura amount at apply time (amount += int32(value), C++ float-to-int32
// truncation). The stored record is adjusted in place right after the
// passive cast above, so the live creatureAuraTypeSum folds (pet crit,
// hit, expertise) read the C++ value. The DBC base amount stays as the
// apply path computed it; only the owner-derived term is added here.
// Only the five switch-bound IDs take a bonus (19591/35695/61013/61017/
// 61697); the other tamed-pet passives (20784/34666/34667/34675) hit
// `default: break` in C++ and stay at their DBC base. A deferred or
// otherwise unapplied cast leaves no record and is skipped fail-closed.
func (s *session) applyPetCalculateBonuses(spell wotlk.Spell, motion *creatureMotion) {
	if s == nil || s.server == nil || s.player == nil || motion == nil {
		return
	}
	spellID := spell.ID
	critSpell := s.getSpellCritFromIntellect(s.player) +
		float64(s.totalAuraModifier(spellAuraModSpellCritChance)) +
		float64(s.totalAuraModifier(spellAuraModCritPct)) +
		s.ratingBonusValue(CombatRatingCritSpell)
	critMelee := s.getMeleeCritFromAgility() +
		float64(s.totalAuraModifier(spellAuraModWeaponCritPercent)) +
		float64(s.totalAuraModifier(spellAuraModCritPct)) +
		s.ratingBonusValue(CombatRatingCritMelee)
	meleeHit := float64(s.totalAuraModifier(spellAuraModHitChance)) +
		s.ratingBonusValue(CombatRatingHitMelee)
	spellHit := float64(s.totalAuraModifier(spellAuraModSpellHitChance)) +
		s.ratingBonusValue(CombatRatingHitSpell)
	expertise := float64(s.totalAuraModifier(spellAuraModExpertise)) +
		s.ratingBonusValue(CombatRatingExpertise)
	var bonuses [3]float64
	switch spellID {
	// Only 19591 binds among the tamed-pet passives: the Register switch
	// (spell_pet.cpp:198-216) cases SPELL_TAMED_PET_PASSIVE_06 alone —
	// 20784/34666/34667/34675 (_07.._10) hit `default: break` and take
	// no owner bonus in C++.
	case 19591:
		bonuses = [3]float64{critMelee, critSpell, 0}
	case 35695:
		bonuses = [3]float64{critSpell, critMelee, 0}
	case 61013, 61017:
		bonuses = [3]float64{meleeHit, spellHit, expertise}
	case 61697:
		bonuses = [3]float64{meleeHit, spellHit, 0}
	default:
		return
	}
	key := creatureAuraKeyForMotion(motion)
	s.server.auraMu.Lock()
	defer s.server.auraMu.Unlock()
	aura := s.server.activeCreatureAuras[key][spellID]
	if aura == nil || aura.Stopped {
		return
	}
	for index, bonus := range bonuses {
		if bonus != 0 {
			aura.Amounts[index] += int32(bonus)
		}
	}
	// Amount mirrors the last aura effect's amount (apply-path convention).
	last := 0
	for index, eff := range spell.Effects {
		if eff.Aura != 0 {
			last = index
		}
	}
	if last < len(aura.Amounts) {
		aura.Amount = uint32(aura.Amounts[last])
	}
}

// removePet ports Player::RemovePet (Player.cpp:20822-20931): the summon
// spell's reagent refund, the no-live-pet unslot, the warlock-pet mode
// override, then the despawn/save in unsummonPet. Callers that pass
// returnReagent=false keep calling unsummonPet directly.
func (s *session) removePet(ctx context.Context, mode uint8, returnReagent bool) {
	if s == nil || s.player == nil {
		return
	}
	petGUID := s.player.PetGUID
	tempNum := s.temporaryUnsummonedPetNumber
	if returnReagent && (petGUID != 0 || tempNum != 0) && s.bgData.InstanceID == 0 {
		s.refundPetSummonReagents(ctx, petGUID, tempNum)
		s.temporaryUnsummonedPetNumber = 0
	}
	if petGUID == 0 {
		// Player::RemovePet (Player.cpp:20867-20897) with no live pet: a
		// NOT_IN_SLOT removal unslots the stabled current pet (slot 0 is
		// the CurrentPet row) — e.g. dismissing while the pet is
		// temporarily unsummoned on a mount.
		if mode == petSaveNotInSlot && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_pet SET slot = ? WHERE owner = ? AND slot = 0", petStorageSlotNotInSlot, s.playerGUID)
		}
		return
	}
	if returnReagent {
		// Player::RemovePet (Player.cpp:20901-20910): warlock pets except
		// the imp are unslotted, not kept current, when reagents return.
		if entry := s.petEntryForNumber(ctx, s.petNumberForGUID(petGUID)); entry == 1860 || entry == 1863 || entry == 417 || entry == 17252 {
			mode = petSaveNotInSlot
		}
	}
	s.unsummonPet(ctx, mode)
}

// petEntryForNumber reads a stabled pet's entry from its character_pet row.
func (s *session) petEntryForNumber(ctx context.Context, petID uint32) uint32 {
	if s == nil || s.player == nil || petID == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return 0
	}
	var entry int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT entry FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID).Scan(&entry); err != nil || entry <= 0 {
		return 0
	}
	return uint32(entry)
}

// refundPetSummonReagents ports the reagent arm of Player::RemovePet
// (Player.cpp:20836-20865): the creating spell's reagents are returned to
// the owner's bags — the soul-shard credit for a dismissed warlock demon —
// using the live pet's UNIT_CREATED_BY_SPELL, or m_oldpetspell when no live
// pet exists. The caller gates on returnreagent, a live or temporarily
// unsummoned pet, and not being in a battleground.
func (s *session) refundPetSummonReagents(ctx context.Context, petGUID uint64, tempNum uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	spellID := uint32(0)
	if petGUID != 0 {
		if petID := s.petNumberForGUID(petGUID); petID != 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			var created int64
			if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(CreatedBySpell, 0) FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID).Scan(&created); err == nil && created > 0 {
				spellID = uint32(created)
			}
		}
	} else if tempNum != 0 {
		spellID = s.oldPetSpell
		if spellID == 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			var created int64
			if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(CreatedBySpell, 0) FROM character_pet WHERE id = ? AND owner = ?", tempNum, s.playerGUID).Scan(&created); err == nil && created > 0 {
				spellID = uint32(created)
			}
		}
	}
	if spellID == 0 {
		return
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return
	}
	for i := range spell.Reagent {
		if spell.Reagent[i] <= 0 {
			continue
		}
		itemID := uint32(spell.Reagent[i])
		count := spell.ReagentCount[i]
		if count == 0 {
			count = 1
		}
		if s.canStoreNewItem(ctx, s.playerGUID, itemID, count) != equipErrOk {
			continue
		}
		res, err := s.storeOrStackItem(ctx, s.playerGUID, itemID, count)
		if err != nil || res == nil {
			continue
		}
		if s.worldReady.Load() {
			slotForPush := pushResultSlot(res)
			// Player::SendNewItem (Player.cpp:20857-20859): the refund
			// announces only while the player is in the world.
			_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), buildItemPushResult(s.playerGUID, res.ClientBag, slotForPush, itemID, count, res.InventoryCount, res.IsStack, true, false, true), true)
		}
	}
}

func (s *session) unsummonPet(ctx context.Context, mode uint8) {
	if s.player == nil || s.player.PetGUID == 0 {
		return
	}
	petGUID := s.player.PetGUID
	petID := s.petNumberForGUID(petGUID)

	if petID != 0 && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		tx, err := s.server.CharactersStore.DB.BeginTx(ctx, nil)
		if err == nil {
			err = s.savePetState(ctx, tx, mode)
			if err == nil {
				err = tx.Commit()
			}
			if err != nil {
				_ = tx.Rollback()
			}
		}
		if err != nil {
			s.debug("pet state save failed", "account", s.accountName, "petID", petID, "mode", mode, "error", err)
		}
	}
	if s.server != nil {
		s.removeOwnerPetAuraSourcesOnPetChange(ctx, petGUID)
		s.server.clearCreatureAuras(creatureAuraKey{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: petGUID})
	}

	if s.server != nil {
		if pm := s.findCreatureMotion(petGUID); pm != nil {
			s.server.interruptCreatureCastsOnRemove(pm)
		}
	}
	s.sendDestroyObject(petGUID, false)
	if s.server != nil {
		destroyBuf := protocol.NewBuffer(9)
		destroyBuf.WriteU64(petGUID)
		destroyBuf.WriteU8(0)
		s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_DESTROY_OBJECT), destroyBuf.Bytes())
	}

	buf := protocol.NewBuffer(8)
	buf.WriteU64(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)

	// Pet::Remove (Pet.cpp:717) -> CombatStop (Unit.cpp:9845) ->
	// EndAllPvECombat (CombatManager.cpp:344-350) ->
	// RemoveMeFromThreatLists (ThreatManager.cpp:690-697): the dismissed
	// pet drops as a victim from every other unit's threat table
	// immediately, with SMSG_THREAT_REMOVE and top-victim reselect — the
	// motion delete below is not enough (stale victim until next tick).
	if s.server != nil && petGUID != 0 {
		s.server.removeThreatVictimFromAllLists(s.player.Map, s.player.InstanceID, petGUID)
	}
	var petMotion *creatureMotion
	if s.server != nil {
		petMotion = s.findCreatureMotion(petGUID)
		s.server.motionMu.Lock()
		delete(s.server.motionMapLocked(s.player.Map, s.player.InstanceID), petGUID)
		s.server.motionMu.Unlock()
	}
	if s.server != nil && petMotion != nil {
		// Unit::RemoveFromWorld + CleanupBeforeRemoveFromMap legs
		// (Unit.cpp:9793, :9802, :9804, :9845-9847) the unsummon
		// funnel skipped: followers dropped, own single-target and
		// owned area auras off others, attackers stopped, combo
		// holders cleared — then the delete/remove events (31/37),
		// whose ev37 arm is the LeavingWorld twin (soul trader /
		// lich pet aura-remove casts, pet_generic.cpp:137-141,
		// :162-167). Own auras already cleared above; the motion
		// snapshot rides the fire like the despawn funnel.
		s.server.removeAllFollowers(petGUID)
		s.server.removeNotOwnSingleTargetAuras(petGUID, s.player.Map, s.player.InstanceID, 0)
		s.server.sweepOwnedAurasOnLeaveWorld(petGUID)
		s.server.removeCreatureAttackers(s.player.Map, s.player.InstanceID, petGUID)
		s.server.clearCreatureComboPoints(petMotion)
		s.server.clearComboPointHolders(petGUID)
		s.server.fireServerDeleteCreature(ctx, petMotion)
	}

	s.player.PetGUID = 0
	s.player.PetNumber = 0
	s.sendPlayerUpdate()
	// Unit::SetMinion remove-arm (Unit.cpp:6137-6139): removing a minion
	// created by a cooldown-started-on-event spell releases the owner's
	// infinity cooldown via SendCooldownEvent.
	if petID != 0 && s.server != nil && s.server.Data != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var createdBySpell int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(CreatedBySpell, 0) FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID).Scan(&createdBySpell); err == nil && createdBySpell > 0 && createdBySpell <= int64(^uint32(0)) {
			if minionSpell, found, serr := s.server.Data.Spell(uint32(createdBySpell)); serr == nil && found && s.server.spellIsCooldownStartedOnEvent(minionSpell) {
				s.sendSpellCooldownEvent(minionSpell)
			}
		}
	}
	s.debug("pet unsummoned", "account", s.accountName, "petID", petID, "mode", mode)
}

func (s *session) temporarilyUnsummonPet(ctx context.Context) {
	if s == nil || s.player == nil || s.player.PetGUID == 0 {
		return
	}
	petNumber := s.activePetNumber()
	if petNumber == 0 {
		return
	}
	temporaryPet := false
	createdBySpell := uint32(0)
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var createdBySpellRow int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(CreatedBySpell, 0) FROM character_pet WHERE owner = ? AND id = ?", s.playerGUID, petNumber).Scan(&createdBySpellRow); err == nil && createdBySpellRow > 0 && createdBySpellRow <= int64(^uint32(0)) {
			createdBySpell = uint32(createdBySpellRow)
		}
	}
	// Pet::isTemporarySummoned (Pet.h:54) reads the live m_duration, not
	// the creating spell: it is stamped only by a fresh SummonPet and
	// never restored by LoadPetFromDB, so a reloaded duration pet is
	// permanent. The live stamp is the motion's TempSummonLifetime; the
	// DBC duration is only a fallback when the motion is missing.
	if motion := s.controlledPetMotion(s.player.PetGUID); motion != nil {
		temporaryPet = motion.TempSummonLifetime > 0 && time.Now().Before(motion.TempSummonExpiresAt)
	} else {
		temporaryPet = s.petSpellHasTemporaryDuration(createdBySpell)
	}
	if !temporaryPet && s.temporaryUnsummonedPetNumber == 0 {
		// Player::UnsummonPetTemporaryIfAny (Player.cpp:25712-25722): the
		// number and the creating spell are recorded only when no pet is
		// already temporarily unsummoned, so RemovePet can refund the
		// summon spell's reagents with no live pet (m_oldpetspell). C++
		// never clears a stored number here — only
		// ResummonPetTemporaryUnSummonedIfAny does (Player.cpp:25741).
		s.temporaryUnsummonedPetNumber = petNumber
		s.oldPetSpell = createdBySpell
	}
	s.unsummonPet(ctx, petSaveAsCurrent)
}

// inArenaBattleground reports whether the player is inside an arena —
// the GetBattleground()->isArena() twin of Unit::Mount (Unit.cpp:8343).
// Any Active arena queue entry counts, not just InProgress: C++ stuns
// the pet whenever the player has an arena battleground, including the
// preparation window (inProgressArena's STATUS_IN_PROGRESS gate is the
// narrower trade/combat twin, trade.go:718).
func (s *session) inArenaBattleground() bool {
	if s == nil {
		return false
	}
	for i := range s.bgQueues {
		if e := &s.bgQueues[i]; e.Active && e.IsArena {
			return true
		}
	}
	return false
}

// stunPetForMount runs Unit::Mount's arena leg (Unit.cpp:8343-8345): in
// an arena the pet is not temp-unsummoned — it gains UNIT_FLAG_STUNNED
// instead, disabling its interface. Returns true when the pet was
// stunned, in which case the caller must not temp-unsummon it. The flag
// mutates under motionMu and the values update broadcasts after the
// unlock (stunCharmedUnit, taxi.go, is the same pattern); UnitFlagsKnown
// is latched so the spawn sweep (creaturemotion.go:6918) cannot wipe the
// flag back to the template value.
func (s *session) stunPetForMount() bool {
	if s == nil || s.player == nil || s.server == nil || s.player.PetGUID == 0 || !s.inArenaBattleground() {
		return false
	}
	var flags uint32
	var mapID, instanceID uint32
	var guid uint64
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID)
	if motion == nil {
		s.server.motionMu.Unlock()
		return false
	}
	motion.UnitFlags |= unitFlagStunned
	motion.UnitFlagsKnown = true
	flags, mapID, instanceID, guid = motion.UnitFlags, motion.Map, motion.InstanceID, motion.GUID
	s.server.motionMu.Unlock()
	s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldFlags: flags})
	return true
}

// unstunPetOnDismount runs Unit::Dismount's arena leg (Unit.cpp:8407-8409):
// the Mount stun flag clears only when the pet carries it without a stun
// unit state — a script stun (motion.ScriptStunned) or a live MOD_STUN
// aura keeps the flag, so a genuinely stunned pet is never unstunned by
// the dismount. Returns true when the flag was cleared.
func (s *session) unstunPetOnDismount() bool {
	if s == nil || s.player == nil || s.server == nil || s.player.PetGUID == 0 {
		return false
	}
	key := creatureAuraKey{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: s.player.PetGUID}
	if s.server.creatureHasStunAura(key) {
		return false
	}
	var flags uint32
	var mapID, instanceID uint32
	var guid uint64
	cleared := false
	s.server.motionMu.Lock()
	if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID); motion != nil && motion.UnitFlags&unitFlagStunned != 0 && !motion.ScriptStunned {
		motion.UnitFlags &^= unitFlagStunned
		flags, mapID, instanceID, guid = motion.UnitFlags, motion.Map, motion.InstanceID, motion.GUID
		cleared = true
	}
	s.server.motionMu.Unlock()
	if cleared {
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldFlags: flags})
	}
	return cleared
}

func (s *session) petSpellHasTemporaryDuration(spellID uint32) bool {
	if s == nil || s.server == nil || s.server.Data == nil || spellID == 0 {
		return false
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found || spell.DurationIndex == 0 {
		return false
	}
	duration, found, err := s.server.Data.SpellDuration(spell.DurationIndex, 1)
	return err == nil && found && duration > 0
}

// petSpellSummonLifetime returns the TempSummon::m_lifetime twin
// (TemporarySummon.cpp:168-173, InitStats) for a spell that summons a
// temporary-duration guardian: the spell's SpellDuration.dbc duration
// (Spell::EffectSummonType, SpellEffects.cpp:2214-2215). Zero for spells
// that do not summon temporary guardians.
func (s *session) petSpellSummonLifetime(spellID uint32) time.Duration {
	if !s.petSpellHasTemporaryDuration(spellID) || s.server == nil || s.server.Data == nil {
		return 0
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil || !found {
		return 0
	}
	duration, found, err := s.server.Data.SpellDuration(spell.DurationIndex, 1)
	if err != nil || !found || duration <= 0 {
		return 0
	}
	return time.Duration(duration) * time.Millisecond
}

// activePetIsTemporaryGuardian reports whether the player's active pet is
// a spell-duration guardian (TempSummon twin): C++ keeps such summons on
// owner death (TempSummon::Update, TemporarySummon.cpp:66-170, has no
// owner-death arm; only Totem::Update, Totem.cpp:47-57, unsummons on
// owner death). The motion stamp is the primary source; the
// CreatedBySpell duration discriminator backs it when the motion is not
// registered (e.g. mid-teleport).
func (s *session) activePetIsTemporaryGuardian(ctx context.Context) bool {
	if s == nil || s.player == nil || s.player.PetGUID == 0 || s.server == nil {
		return false
	}
	if motion := s.findCreatureMotion(s.player.PetGUID); motion != nil {
		return motion.TempSummonLifetime > 0
	}
	petID := s.activePetNumber()
	if petID == 0 || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var createdBySpell int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(CreatedBySpell, 0) FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID).Scan(&createdBySpell); err != nil || createdBySpell <= 0 || createdBySpell > int64(^uint32(0)) {
		return false
	}
	return s.petSpellHasTemporaryDuration(uint32(createdBySpell))
}

// despawnTemporaryGuardian destroys the player's active spell-duration
// guardian without saving it: C++ TempSummons are never persisted, so the
// character_pet row is deleted rather than saved
// (TempSummon::UnSummon, TemporarySummon.cpp:250-304).
func (s *session) despawnTemporaryGuardian(ctx context.Context) {
	if s == nil || s.player == nil || s.player.PetGUID == 0 || s.server == nil {
		return
	}
	if motion := s.findCreatureMotion(s.player.PetGUID); motion != nil {
		s.server.expireTempSummonGuardian(ctx, motion)
		return
	}
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		if petID := s.activePetNumber(); petID != 0 {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_spell WHERE guid = ?", petID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_aura WHERE guid = ?", petID)
			_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_spell_cooldown WHERE guid = ?", petID)
		}
	}
	s.player.PetGUID = 0
	s.player.PetNumber = 0
	s.sendPlayerUpdate()
}

func (s *session) resummonTemporaryPet(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.temporaryUnsummonedPetNumber == 0 || s.player.PetGUID != 0 {
		return
	}
	if ShouldTemporarilyUnsummonSavedPet(s.player.Health, s.player.PlayerFlags, s.player.UnitFlags, s.player.MountDisplayID) {
		return
	}
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		s.temporaryUnsummonedPetNumber = 0
		return
	}
	var petID, entry, modelID, level, curHealth, curMana, petType, reactState int64
	var name string
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT id, entry, modelid, level, name, curhealth, curmana, COALESCE(PetType, 0), COALESCE(Reactstate, 1) FROM character_pet WHERE owner = ? AND id = ? AND slot = 0", s.playerGUID, s.temporaryUnsummonedPetNumber).Scan(&petID, &entry, &modelID, &level, &name, &curHealth, &curMana, &petType, &reactState)
	if err != nil || petID == 0 || entry == 0 || level == 0 {
		s.temporaryUnsummonedPetNumber = 0
		return
	}
	// Player::ResummonPetTemporaryUnSummonedIfAny (Player.cpp:25736-25740)
	// loads the stored pet with no duration check: LoadPetFromDB never
	// restores m_duration, so a saved duration-summoned pet comes back
	// permanent.
	petLevel := uint32(level)
	if petType == 0 && s.player.Level > 0 {
		petLevel = uint32(s.player.Level)
	}
	maxHealth, _, maxMana, _ := s.getPetStats(ctx, uint32(entry), petLevel, uint8(petType), uint32(petID))
	if maxHealth == 0 {
		maxHealth = uint32(curHealth)
	}
	if maxMana == 0 {
		maxMana = uint32(curMana)
	}
	petNumber := uint32(petID)
	s.temporaryUnsummonedPetNumber = 0
	s.spawnPet(ctx, petNumber, uint32(entry), name, petLevel, uint32(modelID), uint32(curHealth), maxHealth, uint32(curMana), maxMana, uint8(reactState), sessionDestSnapshot{}, false)
}

// petActionBarSlots returns the pet's stored action bar: the character_pet
// abdata layout (CharmInfo::PetActionBar, Unit.cpp:10154 BuildActionBar
// writes it verbatim) with learned pet_spell rows filled into the first
// empty middle slots, mirroring Player::PetSpellInitialize
// (Player.cpp:21098). It is the bar a possessed pet keeps: C++
// Unit::SetCharmedBy (Unit.cpp:11862-11868) never rebuilds a pet's bar
// (its CharmInfo already exists), so PossessSpellInitialize sends this
// stored bar, not a fresh derivation from the pet's spell list.
func (s *session) petActionBarSlots(ctx context.Context, petID uint32) [10]uint32 {
	slots := [10]uint32{0x07000002, 0x07000001, 0x07000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x06000002, 0x06000001, 0x06000000}
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || petID == 0 {
		return slots
	}
	cdb := s.server.CharactersStore.DB
	var abdata string
	_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(abdata, '') FROM character_pet WHERE id = ?", petID).Scan(&abdata)
	if abdata != "" {
		tokens := strings.Fields(abdata)
		if len(tokens) == 20 {
			for i := 0; i < 10; i++ {
				t, typeErr := strconv.ParseUint(tokens[i*2], 10, 8)
				a, actionErr := strconv.ParseUint(tokens[i*2+1], 10, 32)
				if typeErr != nil || actionErr != nil {
					continue
				}
				slots[i] = makePetActionSlot(uint8(t), uint32(a))
			}
		}
	}
	for i := range slots {
		slots[i] = s.normalizePetActionBarSlot(slots[i])
	}
	rows, sErr := cdb.QueryContext(ctx, "SELECT spell, active FROM pet_spell WHERE guid = ? ORDER BY spell", petID)
	if sErr != nil {
		return slots
	}
	defer rows.Close()
	for rows.Next() {
		var spID, act int64
		if rows.Scan(&spID, &act) != nil || spID <= 0 || spID > int64(^uint32(0)) {
			continue
		}
		if s.server.Data != nil {
			spell, found, spellErr := s.server.Data.Spell(uint32(spID))
			if spellErr != nil || !found {
				continue
			}
			// Pet::addSpell (Pet.cpp:1465-1469) casts passive spells
			// instead of AddSpellToActionBar, so a learned passive
			// (family passives ride pet_spell in Go) never takes a
			// bar slot on the load refill.
			if spell.Attributes&petSpellPassive != 0 {
				continue
			}
		}
		// CharmInfo::AddSpellToActionBar (Unit.cpp:10053-10071): a new
		// rank of a chain already on the bar swaps the action in place,
		// keeping the slot type, instead of taking a second slot.
		placed := false
		if s.server != nil {
			first := s.server.getFirstSpellInChain(uint32(spID))
			if first != 0 {
				for slot := 0; slot < 10; slot++ {
					if !petSpellActionType(uint8(slots[slot] >> 24)) {
						continue
					}
					if action := slots[slot] & 0x00FFFFFF; action != 0 && s.server.getFirstSpellInChain(action) == first {
						slots[slot] = makePetActionSlot(uint8(slots[slot]>>24), uint32(spID))
						placed = true
						break
					}
				}
			}
		}
		if placed {
			continue
		}
		// The empty-slot scan runs the whole bar from preferredSlot 0
		// (Unit.cpp:10072-10080), not just the middle four: a
		// player-rearranged bar can hold an empty spell-type slot in
		// the command/reaction rows, and the load refill lands there.
		for slot := 0; slot < 10; slot++ {
			if !petSpellActionType(uint8(slots[slot] >> 24)) {
				continue
			}
			if slots[slot]&0x00FFFFFF == 0 {
				slots[slot] = makePetActionSlot(petSpellActiveByte(uint8(act)), uint32(spID))
				break
			}
		}
	}
	return slots
}

// sendRemoveControlBar is Player::SendRemoveControlBar
// (Player.cpp:21281-21286): the 8-byte zero-GUID SMSG_PET_SPELLS that
// clears the control bar. It is a bare clear — no family, react state,
// action bar, or cooldown fields — and the only call site is
// Unit::RemoveCharmedBy (Unit.cpp:12008-12009), gated on the removed unit
// not being the charmer's first controlled unit (see uncharmCreature).
func (s *session) sendRemoveControlBar() {
	if s == nil || s.conn == nil {
		return
	}
	buf := protocol.NewBuffer(8)
	buf.WriteU64(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
}

func (s *session) sendPetSpells(ctx context.Context, petID uint32, entry uint32, reactState uint8) {
	if s.player == nil || petID == 0 {
		buf := protocol.NewBuffer(8)
		buf.WriteU64(0)
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
		return
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		buf := protocol.NewBuffer(8)
		buf.WriteU64(0)
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
		return
	}

	var family uint16
	if entry == 0 {
		_ = cdb.QueryRowContext(ctx, "SELECT entry FROM character_pet WHERE id = ?", petID).Scan(&entry)
	}
	var petType int64
	if err := cdb.QueryRowContext(ctx, "SELECT COALESCE(PetType, 0) FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID).Scan(&petType); err != nil {
		return
	}
	var creatureType int64
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && entry != 0 {
		var fam int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT family FROM creature_template WHERE entry = ?", entry).Scan(&fam); err == nil {
			family = uint16(fam)
		}
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT type FROM creature_template WHERE entry = ?", entry).Scan(&creatureType)
	}
	if uint32(creatureType) == creatureTypeCritter {
		return
	}
	permanent := isPermanentPet(petType, s.player.Class, uint32(creatureType))
	petGUID := s.petGUIDForNumber(petID)
	if petGUID == 0 {
		buf := protocol.NewBuffer(8)
		buf.WriteU64(0)
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
		return
	}
	buf := protocol.NewBuffer(64)
	buf.WriteU64(petGUID)
	buf.WriteU16(family)
	buf.WriteU32(0) // duration (0 = permanent)
	buf.WriteU8(reactState)
	// Player::PetSpellInitialize (Player.cpp:21109) sends the live command
	// state (charmInfo->GetCommandState(): STAY 0 / FOLLOW 1 / ATTACK 2),
	// not a hardcoded FOLLOW: the live motion carries it (PetCommand), and
	// a pet with no live motion falls back to FOLLOW.
	commandState := uint8(PetCommandFollow)
	if motion := s.findCreatureMotion(petGUID); motion != nil {
		commandState = motion.PetCommand
	}
	buf.WriteU8(commandState)
	buf.WriteU16(0) // flags

	customSlots := s.petActionBarSlots(ctx, petID)

	type petSpellInfo struct {
		spellID uint32
		active  uint8
	}
	var allSpells []petSpellInfo
	rows, sErr := cdb.QueryContext(ctx, "SELECT spell, active FROM pet_spell WHERE guid = ? ORDER BY spell", petID)
	if sErr == nil {
		defer rows.Close()
		for rows.Next() {
			var spID, act int64
			if rows.Scan(&spID, &act) == nil && spID > 0 && spID <= int64(^uint32(0)) {
				if s.server.Data != nil {
					_, found, spellErr := s.server.Data.Spell(uint32(spID))
					if spellErr == nil && !found {
						continue
					}
				}
				allSpells = append(allSpells, petSpellInfo{spellID: uint32(spID), active: uint8(act)})
			}
		}
	}

	for i := 0; i < 10; i++ {
		buf.WriteU32(customSlots[i])
	}

	// Additional spells list (populates client Spellbook Pet tab!)
	if permanent {
		buf.WriteU8(uint8(len(allSpells)))
		for _, sp := range allSpells {
			actType := uint32(petSpellActiveByte(sp.active))
			buf.WriteU32(sp.spellID | (actType << 24))
		}
	} else {
		buf.WriteU8(0)
	}

	type petCooldown struct {
		spell, category  uint32
		end, categoryEnd time.Time
	}
	cooldowns := make([]petCooldown, 0)
	now := time.Now()
	s.server.motionMu.Lock()
	if motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID); motion != nil {
		prunePetSpellCooldowns(motion, now)
		for spellID, end := range motion.SpellCooldowns {
			categoryID := motion.SpellCooldownCategories[spellID]
			cooldowns = append(cooldowns, petCooldown{spell: spellID, category: categoryID, end: end, categoryEnd: motion.SpellCooldownCategoryEnds[spellID]})
		}
	}
	s.server.motionMu.Unlock()
	sort.Slice(cooldowns, func(i, j int) bool { return cooldowns[i].spell < cooldowns[j].spell })
	buf.WriteU8(uint8(len(cooldowns)))
	for _, cooldown := range cooldowns {
		buf.WriteU32(cooldown.spell)
		buf.WriteU16(uint16(cooldown.category))
		cooldownMs := petCooldownMilliseconds(cooldown.end, now)
		categoryMs := petCooldownMilliseconds(cooldown.categoryEnd, now)
		if cooldownMs == 0 {
			buf.WriteU32(0)
			buf.WriteU32(0)
		} else if categoryMs > 0 {
			buf.WriteU32(0)
			buf.WriteU32(categoryMs)
		} else {
			buf.WriteU32(cooldownMs)
			buf.WriteU32(0)
		}
	}

	_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
}

func (s *session) updatePetOnLevelUp(ctx context.Context) bool {
	if s.player == nil || s.player.PetGUID == 0 {
		return false
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return false
	}

	petID := s.activePetNumber()
	var entry, currentLevel, petType, experience int64
	err := cdb.QueryRowContext(ctx, "SELECT entry, level, PetType, exp FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID).Scan(&entry, &currentLevel, &petType, &experience)
	if err != nil {
		return false
	}
	targetLevel := PetLevelForOwner(uint8(petType), uint32(currentLevel), uint32(s.player.Level))
	if targetLevel == uint32(currentLevel) {
		return false
	}
	petXP := uint32(experience)
	nextLevelXP := uint32(0)
	if petType == 1 {
		petXP = 0
		nextLevelXP = s.server.xpForLevel(ctx, targetLevel) / 20
	}
	if !s.applyPetLevel(ctx, petID, uint32(entry), uint8(petType), uint32(currentLevel), targetLevel, petXP, nextLevelXP) {
		return false
	}
	s.updatePetLevelSpells(ctx, petID, uint32(entry), uint32(currentLevel), targetLevel, uint8(petType), true)
	return true
}

// refreshActivePetOnResummon mirrors the same-pet arm of Spell::EffectSummonPet
// (SpellEffects.cpp:3036-3056): re-casting a summon spell while the same pet
// is already active teleports the pet to the owner's close point instead of
// re-summoning it; a SUMMON_PET pet is restored to full health and power and
// has all its cooldowns reset, and a controlled pet's spell list is
// re-initialized (PetSpellInitialize). A dead pet stays dead: the C++ arm
// returns before any of this, and the effect sends no summon log on this
// arm, so callers still return 0.
func (s *session) refreshActivePetOnResummon(ctx context.Context, petID uint32, entry uint32, petType uint8, reactState uint8) {
	if s == nil || s.server == nil || s.player == nil || s.player.PetGUID == 0 {
		return
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID)
	if motion == nil || motion.Health == 0 {
		s.server.motionMu.Unlock()
		return
	}
	reach := motion.CombatReach
	if reach == 0 {
		reach = 1.5
	}
	petO := s.player.Orientation
	petX := s.player.X + (reach+petFollowDistance)*float32(math.Cos(float64(petO)+math.Pi/2))
	petY := s.player.Y + (reach+petFollowDistance)*float32(math.Sin(float64(petO)+math.Pi/2))
	petZ := s.player.Z
	petOri := motion.Orientation
	restore := petType == petTypeSummon
	if restore {
		motion.Health = motion.MaxHealth
		motion.Mana = motion.MaxMana
		if motion.PowerType < uint32(len(motion.Powers)) {
			motion.Powers[motion.PowerType] = motion.MaxPowers[motion.PowerType]
		}
		motion.SpellCooldowns = make(map[uint32]time.Time)
		motion.SpellCategoryCooldowns = make(map[uint32]time.Time)
		motion.SpellCooldownCategories = make(map[uint32]uint32)
		motion.SpellCooldownCategoryEnds = make(map[uint32]time.Time)
	}
	maxHealth, maxMana := motion.MaxHealth, motion.MaxMana
	s.server.motionMu.Unlock()
	// EffectSummonPet's same-pet arm NearTeleportTo's the pet to the
	// owner's close point keeping its orientation
	// (SpellEffects.cpp:3058), via the shared twin.
	s.server.creatureNearTeleportTo(ctx, motion, petX, petY, petZ, petOri)
	if restore {
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM pet_spell_cooldown WHERE guid = ?", petID)
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_pet SET curhealth = ?, curmana = ? WHERE id = ? AND owner = ?", maxHealth, maxMana, petID, s.playerGUID)
		}
	}
	s.sendPetSpells(ctx, petID, entry, reactState)
}

// removeDemonicSacrificeAuras mirrors the Demonic Sacrifice strip in
// Player::SummonPet (Player.cpp:26970-26981, 27063-27077): every summon
// removes the owner's SPELL_AURA_OVERRIDE_CLASS_SCRIPTS auras with
// MiscValue 2228 (RemoveAurasDueToSpell per aura). IDs are collected
// first — removal mutates the aura list, the same restart-from-begin
// shape as the C++ loop.
func (s *session) removeDemonicSacrificeAuras() {
	if s == nil {
		return
	}
	var ids []uint32
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.AuraType != auraOverrideClassScripts || aura.MiscValue != 2228 {
			continue
		}
		ids = append(ids, aura.SpellID)
	}
	for _, id := range ids {
		s.removeAura(id)
	}
}

func (s *session) handleSummonPet(ctx context.Context, spellID uint32, entry uint32, dest sessionDestSnapshot) uint64 {
	if s.player == nil {
		return 0
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return 0
	}

	// If entry == 0 (e.g. Hunter Call Pet 883), summon current stabled or existing pet
	if entry == 0 {
		var petID, pEntry, modelID, level, petType, reactState, curHealth, curMana int64
		var petName string
		// Pet::GetLoadPetInfo (Pet.cpp:101-145), entry-0 arm: the CurrentPet
		// (slot 0) else the first Unslotted pet (slot 100) — stabled pets
		// (slots 1..4) are never loaded here.
		err := cdb.QueryRowContext(ctx,
			"SELECT id, entry, modelid, level, name, curhealth, curmana, COALESCE(PetType, 0), COALESCE(Reactstate, 1) FROM character_pet WHERE owner = ? AND slot IN (0, 100) ORDER BY slot ASC LIMIT 1",
			s.playerGUID).Scan(&petID, &pEntry, &modelID, &level, &petName, &curHealth, &curMana, &petType, &reactState)
		if err != nil {
			s.debug("no pet found to call", "account", s.accountName)
			return 0
		}
		if s.player.PetGUID != 0 {
			if s.activePetNumber() == uint32(petID) {
				s.refreshActivePetOnResummon(ctx, uint32(petID), uint32(pEntry), uint8(petType), uint8(reactState))
				return 0
			}
			s.unsummonPet(ctx, petSaveNotInSlot)
		}
		_, _ = cdb.ExecContext(ctx, "UPDATE character_pet SET slot = 0 WHERE id = ? AND owner = ?", petID, s.playerGUID)
		maxHP, _, maxMana, _ := s.getPetStats(ctx, uint32(pEntry), uint32(level), uint8(petType), uint32(petID))
		if maxHP == 0 {
			maxHP = uint32(curHealth)
		}
		if maxMana == 0 {
			maxMana = uint32(curMana)
		}
		// Pet::LoadPetFromDB (Pet.cpp:295-320): a SUMMON_PET loaded with
		// current==false comes with full health and mana
		// (Guardian::InitStatsForLevel ends SetFullHealth + full mana);
		// the saved-values arm is for hunter pets and current==true loads
		// only. A re-summoned ghoul gets a new generated name
		// (Player.cpp:26986-26991). SummonPet returns nullptr on a DB-load
		// success (Player.cpp:26994), so no summon log is sent — return 0.
		if uint8(petType) == petTypeSummon {
			curHealth = int64(maxHP)
			curMana = int64(maxMana)
		}
		if uint32(pEntry) == 26125 {
			if newName := s.generatePetName(ctx, uint32(pEntry)); newName != "" {
				petName = newName
			}
		}
		s.removeDemonicSacrificeAuras()
		s.spawnPet(ctx, uint32(petID), uint32(pEntry), petName, uint32(level), uint32(modelID), uint32(curHealth), maxHP, uint32(curMana), maxMana, uint8(reactState), dest, false)
		return 0
	}

	var petID, modelID, level, petType, reactState, curHealth, curMana int64
	var petName string
	// Pet::GetLoadPetInfo (Pet.cpp:101-145), entry arm: the CurrentPet
	// (slot 0) else an Unslotted pet (slot 100) — stabled pets
	// (slots 1..4) are never loaded here; CurrentPet wins on a tie.
	err := cdb.QueryRowContext(ctx,
		"SELECT id, modelid, level, name, curhealth, curmana, COALESCE(PetType, 0), COALESCE(Reactstate, 1) FROM character_pet WHERE owner = ? AND entry = ? AND slot IN (0, 100) ORDER BY slot ASC LIMIT 1",
		s.playerGUID, entry).Scan(&petID, &modelID, &level, &petName, &curHealth, &curMana, &petType, &reactState)

	if err == nil && petID > 0 {
		if s.player.PetGUID != 0 {
			if s.activePetNumber() == uint32(petID) {
				s.refreshActivePetOnResummon(ctx, uint32(petID), entry, uint8(petType), uint8(reactState))
				return 0
			}
			s.unsummonPet(ctx, petSaveNotInSlot)
		}

		maxHP, _, maxMP, _ := s.getPetStats(ctx, entry, uint32(level), uint8(petType), uint32(petID))
		// Pet::LoadPetFromDB (Pet.cpp:295-320): only a SUMMON_PET loaded
		// with current==false comes with full health and mana; a hunter
		// pet keeps its saved values, clamped at spawn.
		if uint8(petType) == petTypeSummon {
			curHealth = int64(maxHP)
			curMana = int64(maxMP)
		}

		_, _ = cdb.ExecContext(ctx,
			"UPDATE character_pet SET slot = 0, level = ?, curhealth = ?, curmana = ?, savetime = ? WHERE id = ? AND owner = ?",
			level, curHealth, curMana, time.Now().Unix(), petID, s.playerGUID)

		spells := getPetSpellsForLevel(entry, uint32(level))
		for _, sp := range spells {
			_, _ = cdb.ExecContext(ctx, "INSERT OR IGNORE INTO pet_spell (guid, spell, active) VALUES (?, ?, ?)", petID, sp.id, sp.active)
		}
		s.learnPetFamilyPassives(ctx, uint32(petID), entry)

		// A re-summoned ghoul gets a new generated name
		// (Player.cpp:26986-26991); SummonPet returns nullptr on a DB-load
		// success (Player.cpp:26994), so no summon log is sent — return 0.
		if entry == 26125 {
			if newName := s.generatePetName(ctx, entry); newName != "" {
				petName = newName
			}
		}
		s.removeDemonicSacrificeAuras()
		s.spawnPet(ctx, uint32(petID), entry, petName, uint32(level), uint32(modelID), uint32(curHealth), maxHP, uint32(curMana), maxMP, uint8(reactState), dest, false)
		return 0
	}

	if s.player.PetGUID != 0 {
		s.unsummonPet(ctx, petSaveNotInSlot)
	}

	if s.server == nil {
		return 0
	}
	newPetID := s.server.generatePetNumber()
	if newPetID == 0 {
		return 0
	}

	petName = s.petTemplateName(ctx, entry)
	playerLevel := uint32(s.player.Level)
	if playerLevel == 0 {
		playerLevel = 1
	}
	maxHP, _, maxMP, _ := s.getPetStats(ctx, entry, playerLevel, 0, newPetID)

	var model uint32
	templateChecked, templateFound := false, false
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		templateChecked = true
		var mID int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT modelid1 FROM creature_template WHERE entry = ?", entry).Scan(&mID); err == nil {
			templateFound = true
			model = uint32(mID)
		}
	}
	// Player::SummonPet (Player.cpp:27013-27019): an unknown creature
	// entry logs and summons nothing — no DB row is minted.
	if templateChecked && !templateFound {
		s.debug("summon pet rejected", "account", s.accountName, "entry", entry)
		return 0
	}

	now := time.Now().Unix()
	_, _ = cdb.ExecContext(ctx,
		"INSERT INTO character_pet (id, entry, owner, modelid, CreatedBySpell, PetType, level, exp, Reactstate, name, renamed, slot, curhealth, curmana, curhappiness, savetime, abdata) VALUES (?, ?, ?, ?, ?, 0, ?, 0, 1, ?, 0, 0, ?, ?, 0, ?, '')",
		newPetID, entry, s.playerGUID, model, spellID, playerLevel, petName, maxHP, maxMP, now)

	spells := getPetSpellsForLevel(entry, playerLevel)
	for _, sp := range spells {
		_, _ = cdb.ExecContext(ctx, "INSERT INTO pet_spell (guid, spell, active) VALUES (?, ?, ?)", newPetID, sp.id, sp.active)
	}
	s.learnPetFamilyPassives(ctx, newPetID, entry)

	s.removeDemonicSacrificeAuras()
	s.spawnPet(ctx, newPetID, entry, petName, playerLevel, model, maxHP, maxHP, maxMP, maxMP, 1, dest, true)
	return s.player.PetGUID
}

// handleSummonTypeTemp mirrors the Map::SummonCreature arms of
// Spell::EffectSummonType (SpellEffects.cpp:2194-2440) for a player caster:
// the VEHICLE-control arm (2361-2400), the VEHICLE/VEHICLE2-title arm
// (2273-2278), the PUPPET arm (2353-2359), the MINIPET arm (2303-2315)
// and the default leg (2319-2341). The guardian arms (Flags&512,
// PET/GUARDIAN/GUARDIAN2/MINION titles, PET control) stay on
// handleSummonPet, and TOTEM/LIGHTWELL titles stay out (summonTotem);
// callers gate via summonPropsNeedsTemp. Every arm rides the shared
// summonTempCreature funnel, so the create block, owner/creator stamps,
// lifetime and phase match the creature path. Returns the summoned GUID,
// or 0 when C++ returns without a summon — or without a log: the
// !IsVehicle early return in the VEHICLE arm skips the
// ExecuteLogEffectSummonObject tail, so the caller logs nothing. The
// duration is GetDuration with the SPELLMOD_DURATION fold
// (SpellEffects.cpp:2212-2214); the timed/dead-despawn choice follows
// TempSummon::InitStats (TemporarySummon.cpp:180-186).
func (s *session) handleSummonTypeTemp(ctx context.Context, spell wotlk.Spell, eff wotlk.SpellEffect, dest sessionDestSnapshot, props wotlk.SummonProperties) uint64 {
	if s.player == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	entry := uint32(0)
	if eff.MiscValue > 0 {
		entry = uint32(eff.MiscValue)
	}
	if entry == 0 {
		return 0
	}
	casterLevel := uint32(s.player.Level)
	var duration int32
	if spell.DurationIndex > 0 {
		if dur, ok, derr := s.server.Data.SpellDuration(spell.DurationIndex, casterLevel); derr == nil && ok && dur > 0 {
			duration = dur
		}
	}
	duration = s.applySpellMod(spell, spellModDuration, duration)
	x, y, z := s.player.X, s.player.Y, s.player.Z
	if dest.Has {
		x, y, z = dest.X, dest.Y, dest.Z
	}
	// C++ damage (SpellEffects.cpp:2225-2242): the effect's calculated
	// value at the caster's level keys the multi-summon property-ID list
	// and the VEHICLE arm's ride-spell/seat value.
	value := eff.CalcValueForLevel(spell, casterLevel)
	numSummons := uint32(1)
	switch props.ID {
	case 64, 61, 1101, 66, 648, 2301, 1061, 1261, 629, 181, 715, 1562, 833, 1161, 713:
		if value > 0 {
			numSummons = uint32(value)
		}
	}
	radius := float32(0)
	if v, ok, rerr := s.server.Data.SpellRadius(eff.RadiusIndex, casterLevel); rerr == nil && ok {
		radius = v
	}
	summonType := uint8(tempSummonDeadDespawn)
	var despawnMs uint32
	if duration > 0 {
		summonType = uint8(tempSummonTimedDespawn)
		despawnMs = uint32(duration)
	}
	origin := tempSummonOrigin{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: s.playerGUID, X: s.player.X, Y: s.player.Y, Z: s.player.Z, O: s.player.Orientation, Reach: float64(s.player.CombatReach), CreatedBySpell: spell.ID}
	// spawnOne mirrors the creature path's spawnOne (boss_ai.go): the
	// timed/dead-despawn choice, the creator stamp from the funnel, and
	// the Map::SummonCreature mask bits (summonPropertiesMasks).
	spawnOne := func(px, py, pz float32) *creatureMotion {
		origin.SuppressSummonHooks = props.Title == summonTitleTotem || props.Title == summonTitleLightwell
		summoned := s.server.summonTempCreature(ctx, origin, entry, px, py, pz, s.player.Orientation, summonType, despawnMs)
		if summoned == nil {
			return nil
		}
		guardian, minion := summonPropertiesMasks(props)
		totemShape := props.Title == summonTitleTotem || props.Title == summonTitleLightwell
		{
			s.server.motionMu.Lock()
			summoned.IsGuardian = guardian
			summoned.IsMinion = minion
			// Guardian ctor (TemporarySummon.cpp:407-418): CharmInfo
			// only on an actual Guardian shape, not every PET-titled
			// or PET-control summon.
			summoned.CharmInfoExists = guardian && summonPropertiesControllableGuardian(props)
			// Minion::InitStats REACT_PASSIVE (:345), Guardian::InitStats
			// REACT_AGGRESSIVE + owner level (:422-428), Puppet owner
			// level (:460); totem/lightwell mint Totem (Minion) shapes.
			switch {
			case guardian:
				summoned.ReactState, summoned.ReactStateKnown = creatureReactAggressive, true
				summoned.Level, summoned.LevelKnown = uint32(s.player.Level), true
			case minion || totemShape:
				summoned.ReactState, summoned.ReactStateKnown = creatureReactPassive, true
				if props.Control == summonCategoryPuppet {
					summoned.Level, summoned.LevelKnown = uint32(s.player.Level), true
				}
			}
			if totemShape {
				summoned.IsTotem = true
				summoned.Faction, summoned.FactionKnown = s.effectiveFactionTemplate(s.player.Race), true
			} else if !guardian && !minion && props.Faction != 0 {
				// TempSummon::InitStats properties faction
				// (TemporarySummon.cpp:224-227) on plain shapes; the
				// ALLY stamp in the default leg overwrites after.
				summoned.Faction, summoned.FactionKnown = props.Faction, true
			}
			// Guardian/Puppet/Minion are all Minion subclasses
			// (Object.cpp:1895-1936 mask switch), so Minion::InitStats
			// runs SetMinion and its PvP-byte copy (Unit.cpp:6089-6090)
			// for every shape stamped here. The funnel already sent
			// the create block, so the copy lands on the motion for
			// later updates/visibility re-entry, not the initial
			// create. Plain TempSummons (wild/ally default leg) take
			// no copy — their byte is the creature faction seed.
			if guardian || minion || totemShape {
				summoned.PVPFlags = s.player.PVPFlags
				summoned.PVPFlagsKnown = true
			}
			s.server.motionMu.Unlock()
		}
		if guardian && summonPropertiesControllableGuardian(props) {
			// Guardian::InitStats (TemporarySummon.cpp:422-427): a
			// controllable guardian with a player owner runs
			// InitCharmCreateSpells at summon — charm-shaped bar,
			// _charmspells and autocast seed materialize here, so a
			// later possess/charm sends that bar instead of
			// rebuilding the empty-bar shape.
			s.server.initControllableGuardianCharmSpells(ctx, summoned)
		}
		return summoned
	}
	// randomPoint mirrors WorldObject::GetRandomPoint (Object.cpp:1422)
	// for the player caster: ground snap + hover (1.0 while hovering,
	// pathgenerator.go player-source leg) ride randomPointAround.
	randomPoint := func(cx, cy, cz float32, dist float32) (float32, float32, float32) {
		hover := float32(0)
		mapID := uint32(0)
		if s.player != nil {
			mapID = s.player.Map
			if s.player.Hovering {
				hover = 1.0
			}
		}
		// GetMapHeight lifts the search origin by the unit's own
		// collision height (Object.cpp:3661-3668), not the default.
		collision := terrainDefaultCollisionHeight
		if h, ok, err := playerCollisionHeightFor(s); err == nil && ok {
			collision = h
		}
		return s.server.randomPointAround(mapID, cx, cy, cz, dist, collision, hover)
	}
	switch props.Control {
	case summonCategoryVehicle:
		// Vehicle-control arm (SpellEffects.cpp:2361-2400): single Map
		// summon; the ride cast (VEHICLE_SPELL_RIDE_HARDCODED 46598
		// or the CalcValue-derived CONTROL_VEHICLE spell,
		// TRIGGERED_FULL_MASK via the castSpellDirect funnel) runs
		// only when the summon IsVehicle (the kit query, as on the
		// creature path) — a non-vehicle summon returns before the
		// ride cast, the faction set and the log tail. A small
		// base-points value is the seat (SPELLVALUE_BASE_POINT0); a
		// larger one names the ride spell when it carries
		// SPELL_AURA_CONTROL_VEHICLE.
		summoned := spawnOne(x, y, z)
		if summoned == nil {
			return 0
		}
		if s.server.getVehicleKit(summoned.Map, summoned.InstanceID, summoned.GUID) == nil {
			return 0
		}
		rideSpellID := wotlk.VehicleSpellRideHardcoded
		if value > int32(wotlk.MaxVehicleSeats) {
			if rideSpell, found, err := s.server.Data.Spell(uint32(value)); err == nil && found {
				for _, reff := range rideSpell.Effects {
					if reff.Aura == spellAuraControlVehicle {
						rideSpellID = rideSpell.ID
						break
					}
				}
			}
		}
		if value > 0 && value < int32(wotlk.MaxVehicleSeats) {
			s.castSpellDirectWithBasePoint(ctx, rideSpellID, summoned.GUID, uint32(value))
		} else {
			s.castSpellDirect(ctx, rideSpellID, summoned.GUID)
		}
		faction := props.Faction
		if faction == 0 {
			faction = s.effectiveFactionTemplate(s.player.Race)
		}
		s.server.motionMu.Lock()
		summoned.Faction = faction
		s.server.motionMu.Unlock()
		return summoned.GUID
	case summonCategoryPuppet:
		// Puppet arm (SpellEffects.cpp:2353-2359): single Map summon
		// under the Puppet/Minion mask, so Minion::InitStats stamps
		// the owner faction (TemporarySummon.cpp:341-360) and
		// Puppet::InitStats sets REACT_PASSIVE (:457-461). The level
		// leg (owner level, no stat recompute on motions) stays out.
		// Puppet::InitSummon (:463-468) then possesses the summon for
		// its owner (SetCharmedBy CHARM_TYPE_POSSESS — the Eye of
		// Kilrogg class): the charm stamp plus the client-control /
		// possess-bar legs of the MOD_POSSESS apply path (spells.go).
		summoned := spawnOne(x, y, z)
		if summoned == nil {
			return 0
		}
		faction := s.effectiveFactionTemplate(s.player.Race)
		s.server.motionMu.Lock()
		summoned.Faction = faction
		summoned.ReactStateKnown = true
		summoned.ReactState = creatureReactPassive
		summoned.IsPuppet = true
		s.server.motionMu.Unlock()
		// Unit::SetCharmedBy (Unit.cpp:11768-11769): a player charmer
		// is dismounted when the possess lands.
		s.removeAurasByType(spellAuraMounted)
		key := creatureAuraKey{Map: summoned.Map, InstanceID: summoned.InstanceID, GUID: summoned.GUID}
		if _, _, _, controlled := s.server.charmCreatureFaction(ctx, key, s.playerGUID, faction, charmTypePossess); controlled {
			s.player.UnitFlags |= unitFlagRemoveClientControl
			s.sendPlayerUnitFlagsUpdate()
			s.sendClientControl(summoned.GUID, true)
			s.setPossessViewpoint(summoned.GUID)
			indexedSpells := s.server.loadCreatureSpellsIndexed(ctx, summoned.Entry)
			s.sendPossessPetSpells(summoned.GUID, indexedSpells[:])
		}
		return summoned.GUID
	case summonCategoryWild, summonCategoryAlly, summonCategoryUnk:
		switch props.Title {
		case summonTitleVehicle, summonTitleVehicle2:
			// Vehicle-title arm (SpellEffects.cpp:2273-2278): a plain
			// Map summon that forces nobody to enter.
			// TempSummon::InitStats (TemporarySummon.cpp:226-231)
			// takes the properties faction when set, else the owner
			// faction when the summon is a vehicle.
			summoned := spawnOne(x, y, z)
			if summoned == nil {
				return 0
			}
			faction := props.Faction
			if faction == 0 && s.server.getVehicleKit(summoned.Map, summoned.InstanceID, summoned.GUID) != nil {
				faction = s.effectiveFactionTemplate(s.player.Race)
			}
			if faction != 0 {
				s.server.motionMu.Lock()
				summoned.Faction = faction
				s.server.motionMu.Unlock()
			}
			return summoned.GUID
		case summonTitleMinipet:
			// Minipet arm (SpellEffects.cpp:2303-2315): Map summon
			// under the Minion mask, so the owner faction stamp
			// applies; the template level already matches
			// SelectLevel and the npcflag stamp rides the spawn
			// stats. SetImmuneToAll(true) (SpellEffects.cpp:2315)
			// flag pair, fresh spawn.
			summoned := spawnOne(x, y, z)
			if summoned == nil {
				return 0
			}
			s.server.motionMu.Lock()
			summoned.Faction = s.effectiveFactionTemplate(s.player.Race)
			summoned.UnitFlags |= unitFlagImmuneToPC | unitFlagImmuneToNPC
			summoned.UnitFlagsKnown = true
			s.server.motionMu.Unlock()
			// SetMinion add-arm (Unit.cpp:6085-6087): the minipet
			// overwrites UNIT_FIELD_CRITTER; a prior critter is
			// destroy-wired out like the character_pet critter path.
			if old := s.player.CritterGUID; old != 0 && old != summoned.GUID {
				s.destroyCritterObject(old)
				s.deleteCritterRow(ctx, s.player.CritterPetID)
			}
			s.player.CritterGUID = summoned.GUID
			s.player.CritterPetID = 0
			s.sendPlayerUpdate()
			return summoned.GUID
		default:
			// Default leg (SpellEffects.cpp:2319-2341): numSummons
			// spawns, later ones randomized within the effect
			// radius; the ALLY owner/faction stamp (2333-2337)
			// only — the funnel already stamps OwnerGUID.
			var first *creatureMotion
			for count := uint32(0); count < numSummons; count++ {
				px, py, pz := x, y, z
				if count > 0 {
					px, py, pz = randomPoint(x, y, z, radius)
				}
				summoned := spawnOne(px, py, pz)
				if summoned == nil {
					continue
				}
				if props.Control == summonCategoryAlly {
					s.server.motionMu.Lock()
					summoned.Faction = s.effectiveFactionTemplate(s.player.Race)
					s.server.motionMu.Unlock()
				}
				if first == nil {
					first = summoned
				}
			}
			if first == nil {
				return 0
			}
			return first.GUID
		}
	default:
		// Unknown control: Map::SummonCreature returns null (Object.cpp
		// default arm) — no spawn.
		return 0
	}
}

func (s *session) handleDismissPet(ctx context.Context, spellID uint32) {
	// Spell::EffectDismissPet (SpellEffects.cpp:4211) logs the unsummon of
	// the dismissed pet; capture the GUID before unsummonPet clears it. A
	// second (post-loop spellID 2641) call finds no pet and stays silent.
	var petGUID uint64
	if s.player != nil {
		petGUID = s.player.PetGUID
	}
	s.unsummonPet(ctx, petSaveNotInSlot)
	if petGUID != 0 {
		s.sendUnsummonObjectLog(spellID, petGUID)
	}
}

func (s *session) handleResurrectPet(ctx context.Context, spellID uint32, eff wotlk.SpellEffect) {
	if s.player == nil {
		return
	}
	var dmgSpell wotlk.Spell
	if s.server != nil && s.server.Data != nil {
		if sp, found, err := s.server.Data.Spell(spellID); err == nil && found {
			dmgSpell = sp
		}
	}
	damage := eff.CalcValueForLevel(dmgSpell, uint32(s.player.Level))
	if damage < 0 {
		return // SpellEffects.cpp:4761
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return
	}

	var petID, entry, modelID, level, petType, reactState, curMana int64
	var petName string
	err := cdb.QueryRowContext(ctx,
		"SELECT id, entry, modelid, level, COALESCE(PetType, 0), name, COALESCE(Reactstate, 1), COALESCE(curmana, 0) FROM character_pet WHERE owner = ? ORDER BY slot ASC LIMIT 1",
		s.playerGUID).Scan(&petID, &entry, &modelID, &level, &petType, &petName, &reactState, &curMana)
	if err != nil || petID == 0 {
		return
	}

	maxHP, _, maxMP, _ := s.getPetStats(ctx, uint32(entry), uint32(level), uint8(petType), uint32(petID))
	// SpellEffects.cpp:4799: SetHealth(CountPctFromMaxHealth(damage)) — the
	// revive is a percent of max, not a full heal; mana is untouched (C++
	// sets health only).
	reviveHP := maxHP * uint32(damage) / 100
	if maxMP > 0 && uint32(curMana) > maxMP {
		curMana = int64(maxMP)
	}

	petNumber := uint32(petID)
	if s.player.PetGUID != 0 && s.activePetNumber() == petNumber {
		s.server.motionMu.Lock()
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID)
		if motion != nil && motion.Health > 0 {
			// Pet already alive in the world: nothing to revive
			// (SpellEffects.cpp:4783).
			s.server.motionMu.Unlock()
			return
		}
		if motion != nil {
			// Dead pet still in the world: revive in place
			// (SpellEffects.cpp:4785-4799) — repositioned at the owner
			// (GetClosePoint has no Go bridge; the follow AI re-separates
			// to PET_FOLLOW_DIST on its next step), dynamic flags cleared
			// (UNIT_DYNFLAG_NONE), health set to the revive percent.
			motion.Health = reviveHP
			motion.DeathState = creatureDeathAlive
			motion.DynamicFlags = 0
			motion.InCombat = false
			motion.TargetGUID = 0
			s.server.motionMu.Unlock()
			// EffectRevivePet NearTeleportTo's the corpse to the owner
			// (SpellEffects.cpp:4793) via the shared twin; the revive
			// fields above are already written, as the helper has no
			// alive gate.
			s.server.creatureNearTeleportTo(ctx, motion, s.player.X, s.player.Y, s.player.Z, s.player.Orientation)
			_, _ = cdb.ExecContext(ctx,
				"UPDATE character_pet SET slot = 0, curhealth = ?, savetime = ? WHERE id = ? AND owner = ?",
				reviveHP, time.Now().Unix(), petID, s.playerGUID)
			s.server.broadcastCreatureValuesUpdateInInstance(s.player.Map, s.player.InstanceID, s.player.PetGUID, map[int]uint32{
				unitFieldHealth:       reviveHP,
				unitFieldDynamicFlags: 0,
			})
			return
		}
		s.server.motionMu.Unlock()
		// PetGUID set but no world motion (despawned): fall through to the
		// DB summon leg below, matching SummonPet.
	}

	_, _ = cdb.ExecContext(ctx,
		"UPDATE character_pet SET slot = 0, curhealth = ?, savetime = ? WHERE id = ? AND owner = ?",
		reviveHP, time.Now().Unix(), petID, s.playerGUID)

	s.spawnPet(ctx, petNumber, uint32(entry), petName, uint32(level), uint32(modelID), reviveHP, maxHP, uint32(curMana), maxMP, uint8(reactState), sessionDestSnapshot{}, false)
}

func (s *session) handleTameCreature(ctx context.Context, spellID uint32, targetGUID uint64) {
	if s.player == nil || s.player.Class != 3 || targetGUID == 0 { // Hunter only
		return
	}
	if s.player.PetGUID != 0 {
		return // already has an active pet
	}
	// Unit::InitTamedPet (Unit.cpp:11122-11125): taming fails when the
	// stable already holds a current or unslotted hunter pet — the old
	// check covered only the live pet.
	if s.hasStabledHunterPet(ctx) {
		return
	}
	// Spell::EffectTameCreature (SpellEffects.cpp:2972-2979): the target must
	// be a non-pet creature.
	if uint16(targetGUID>>48) != 0xF130 {
		return
	}
	if s.server == nil || s.server.CharactersStore == nil {
		return
	}
	// Unit::CreateTamedPetFrom(Creature*) (Unit.cpp:11079-11101) requires
	// the live creature: CreateBaseAtCreature reads its template, display
	// id, and level. An unresolvable target creates nothing.
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, targetGUID)
	var creatureLevel, targetEntry, displayID uint32
	isPet := false
	if motion != nil {
		creatureLevel, targetEntry, displayID = motion.Level, motion.Entry, motion.DisplayID
		isPet = motion.PetID != 0 && motion.OwnerGUID != 0
	}
	s.server.motionMu.Unlock()
	if motion == nil || isPet || targetEntry == 0 {
		return
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return
	}

	playerLevel := uint32(s.player.Level)
	// Unit::CreateTamedPetFrom (Unit.cpp:11092): level = creatureLevel+5 <
	// ownerLevel ? ownerLevel-5 : creatureLevel.
	petLevel := creatureLevel
	if creatureLevel+5 < playerLevel {
		petLevel = playerLevel - 5
	}
	// Spell::EffectTameCreature (SpellEffects.cpp:2987-2991): the pet is
	// created first; the original creature despawns only on success.
	if !s.createTamedPetFromEntry(ctx, cdb, spellID, targetEntry, petLevel, displayID) {
		return
	}
	s.sendDestroyObject(targetGUID, false)
	s.server.motionMu.Lock()
	delete(s.server.motionMapLocked(s.player.Map, s.player.InstanceID), targetGUID)
	s.server.motionMu.Unlock()
	destroyBuf := protocol.NewBuffer(9)
	destroyBuf.WriteU64(targetGUID)
	destroyBuf.WriteU8(0)
	s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_DESTROY_OBJECT), destroyBuf.Bytes())
}

// createTamedPetFromEntry builds a hunter pet from a creature entry and
// spawns it, mirroring the pet-creation tail of Unit::CreateTamedPetFrom
// (Unit.cpp:11103-11120) + Spell::EffectCreateTamedPet (SpellEffects.cpp:
// 5362-5396): character_pet INSERT (PET_SAVE_AS_CURRENT), pet_spell rows
// (PetSpellInitialize), family passives, and the world spawn (AddToMap +
// SetMinion). Shared by the wild-creature tame (effect 150) and the
// MiscValue-entry pet creation (effect 153).
func (s *session) createTamedPetFromEntry(ctx context.Context, cdb *sql.DB, spellID, creatureEntry, petLevel, displayID uint32) bool {
	if cdb == nil || s.server == nil || creatureEntry == 0 {
		return false
	}
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	// CreateBaseAtCreature/CreateBaseAtCreatureInfo (Pet.cpp:775-822): a
	// missing creature template fails the creation (Unit.cpp:11106-11108).
	var cName string
	var family, flagsExtra int64
	var models [4]int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx,
		"SELECT name, COALESCE(family, 0), COALESCE(flags_extra, 0), COALESCE(modelid1, 0), COALESCE(modelid2, 0), COALESCE(modelid3, 0), COALESCE(modelid4, 0) FROM creature_template WHERE entry = ?",
		creatureEntry).Scan(&cName, &family, &flagsExtra, &models[0], &models[1], &models[2], &models[3]); err != nil {
		return false
	}
	// Pet::CreateBaseAtCreature stamps the creature's live display id
	// (Pet.cpp:796); the entry path runs ObjectMgr::ChooseDisplayId
	// (ObjectMgr.cpp:1581-1592) through UpdateEntry: a random valid
	// modelid1-4, or the first invisible model for a trigger template,
	// and no valid model fails CreateFromProto.
	modelID := displayID
	if modelID == 0 {
		// InitEntry gate (Creature.cpp:497-501): no valid model at all
		// fails creation before ChooseDisplayId, trigger arm included.
		hasValidModel := false
		for _, m := range models {
			if m > 0 {
				hasValidModel = true
			}
		}
		if !hasValidModel {
			return false
		}
		if flagsExtra&0x80 != 0 { // CREATURE_FLAG_EXTRA_TRIGGER
			modelID = 11686
			for _, m := range models {
				if exists, trigger := s.server.creatureModelInfoTrigger(ctx, uint32(m)); exists && trigger {
					modelID = uint32(m)
					break
				}
			}
		} else {
			var valid []uint32
			for _, m := range models {
				if m > 0 {
					valid = append(valid, uint32(m))
				}
			}
			if len(valid) == 0 {
				return false
			}
			modelID = valid[rand.Intn(len(valid))]
		}
	}
	// The CreatureFamily name wins over the template name (Pet.cpp:798-801,
	// 814-815); without a family row the template name stands.
	if family > 0 && s.server.Data != nil {
		if famName, found, err := s.server.Data.CreatureFamilyName(uint32(family)); err == nil && found && famName != "" {
			cName = famName
		}
	}
	if cName == "" {
		cName = "Pet"
	}
	newPetID := s.server.generatePetNumber()
	if newPetID == 0 {
		return false
	}

	maxHP, _, maxMP, _ := s.getPetStats(ctx, creatureEntry, petLevel, 1, newPetID)
	now := time.Now().Unix()

	// The character_pet INSERT is the creation: C++ CreateTamedPetFrom
	// returns null on failure and the caller reports
	// LANG_CREATURE_NON_TAMEABLE (cs_npc.cpp:1048).
	if _, err := cdb.ExecContext(ctx,
		"INSERT INTO character_pet (id, entry, owner, modelid, CreatedBySpell, PetType, level, exp, Reactstate, name, renamed, slot, curhealth, curmana, curhappiness, savetime, abdata) VALUES (?, ?, ?, ?, ?, 1, ?, 0, 1, ?, 0, 0, ?, ?, ?, ?, '')",
		newPetID, creatureEntry, s.playerGUID, modelID, spellID, petLevel, cName, maxHP, maxMP, petTameStartHappiness, now); err != nil {
		return false
	}

	spells := getPetSpellsForLevel(creatureEntry, petLevel)
	for _, sp := range spells {
		_, _ = cdb.ExecContext(ctx, "INSERT INTO pet_spell (guid, spell, active) VALUES (?, ?, ?)", newPetID, sp.id, sp.active)
	}
	s.learnPetFamilyPassives(ctx, newPetID, creatureEntry)

	s.spawnPet(ctx, newPetID, creatureEntry, cName, petLevel, modelID, maxHP, maxHP, maxMP, maxMP, 1, sessionDestSnapshot{}, false)
	return true
}

// hasStabledHunterPet mirrors the InitTamedPet refusal arm
// (Unit.cpp:11123-11128): taming fails when the stable holds a current
// (slot 0) pet or GetUnslottedHunterPet() is non-null — the latter is
// exactly one unslotted (slot 100) pet in total and that pet a hunter
// pet (PetDefines.h:116-119); two or more unslotted rows, or a single
// non-hunter row, do not block. The live-pet case (PetGUID != 0) is
// checked by the callers.
func (s *session) hasStabledHunterPet(ctx context.Context) bool {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	cdb := s.server.CharactersStore.DB
	rows, err := s.queryUnslottedStablePets(ctx, cdb)
	if err == nil && len(rows) == 1 && rows[0].petType == int64(petTypeHunter) {
		return true
	}
	var current int64
	if err := cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_pet WHERE owner = ? AND slot = 0", s.playerGUID).Scan(&current); err == nil && current > 0 {
		return true
	}
	return false
}

// handleCreateTamedPet mirrors Spell::EffectCreateTamedPet
// (SpellEffects.cpp:5362-5396): the unit target must be a hunter player
// with no current pet; the pet is created from the effect's MiscValue
// creature entry at the target's level (Unit::CreateTamedPetFrom,
// Unit.cpp:11103-11120). The target need not be the caster: a player
// casting on another hunter creates that hunter's pet, so the creation
// runs on the target's session.
func (s *session) handleCreateTamedPet(ctx context.Context, spellID uint32, targetGUID uint64, eff wotlk.SpellEffect) {
	if s.server == nil || targetGUID == 0 {
		return
	}
	ts := s
	if targetGUID != s.playerGUID {
		ts = s.server.findSessionByGUID(targetGUID)
	}
	if ts == nil || ts.player == nil || ts.player.Class != 3 { // Hunter only
		return
	}
	if ts.player.PetGUID != 0 {
		return
	}
	if ts.hasStabledHunterPet(ctx) {
		return
	}
	creatureEntry := uint32(0)
	if eff.MiscValue > 0 {
		creatureEntry = uint32(eff.MiscValue)
	}
	if creatureEntry == 0 {
		return
	}
	// Unit::CreateTamedPetFrom (Unit.cpp:11106-11108): a missing creature
	// template fails the creation.
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	var exists int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&exists); err != nil || exists == 0 {
		return
	}
	if s.server.CharactersStore == nil {
		return
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return
	}
	ts.createTamedPetFromEntry(ctx, cdb, spellID, creatureEntry, uint32(ts.player.Level), 0)
}

type petFeedState struct {
	PetGUID   uint64
	PetID     uint32
	ItemGUID  uint64
	ItemEntry uint32
	Benefit   uint32
}

func (s *session) checkPetFood(ctx context.Context, itemGUID uint64) (petFeedState, uint8) {
	if s == nil || s.player == nil || s.server == nil || itemGUID == 0 || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return petFeedState{}, spellFailedBadTargets
	}
	var itemEntry, itemCount, foodType, itemLevel int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT ii.itemEntry, ii.count FROM character_inventory ci JOIN item_instance ii ON ii.guid = ci.item WHERE ci.guid = ? AND ci.item = ? LIMIT 1`, s.playerGUID, int64(itemGUID)).Scan(&itemEntry, &itemCount)
	if err != nil || itemEntry <= 0 || itemCount <= 0 || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return petFeedState{}, spellFailedBadTargets
	}
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT FoodType, ItemLevel FROM item_template WHERE entry = ?", itemEntry).Scan(&foodType, &itemLevel); err != nil || foodType < 0 || itemLevel < 0 {
		return petFeedState{}, spellFailedBadTargets
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID)
	petGUID, petID, petEntry, petLevel := uint64(0), uint32(0), uint32(0), uint32(0)
	petInCombat := false
	if motion != nil && motion.OwnerGUID == s.playerGUID {
		petGUID, petID, petEntry, petLevel = motion.GUID, motion.PetID, motion.Entry, motion.Level
		petInCombat = motion.InCombat || motion.UnitFlags&unitFlagInCombat != 0
	}
	s.server.motionMu.Unlock()
	if petGUID == 0 {
		return petFeedState{}, spellFailedNoPet
	}
	var family int64
	if s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT family FROM creature_template WHERE entry = ?", petEntry).Scan(&family) != nil || family <= 0 || s.server.Data == nil {
		return petFeedState{}, spellFailedWrongPetFood
	}
	foodMask, found, err := s.server.Data.CreatureFamilyPetFoodMask(uint32(family))
	if err != nil || !found || !PetFoodInDiet(uint32(foodType), foodMask) {
		return petFeedState{}, spellFailedWrongPetFood
	}
	benefit := PetFoodBenefitLevel(petLevel, uint32(itemLevel))
	if benefit == 0 {
		return petFeedState{}, spellFailedFoodLowLevel
	}
	if s.player.UnitFlags&unitFlagInCombat != 0 || petInCombat {
		return petFeedState{}, spellFailedAffectingCombat
	}
	return petFeedState{PetGUID: petGUID, PetID: petID, ItemGUID: itemGUID, ItemEntry: uint32(itemEntry), Benefit: benefit}, 0
}

func (s *session) handleFeedPet(ctx context.Context, spellID uint32, itemGUID uint64, triggerSpell uint32, effectIndex uint8) {
	feed, failure := s.checkPetFood(ctx, itemGUID)
	if failure != 0 || feed.PetGUID == 0 || triggerSpell == 0 || s.server.Data == nil {
		return
	}
	spell, found, err := s.server.Data.Spell(triggerSpell)
	if err != nil || !found || len(spell.Effects) == 0 {
		return
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, feed.PetGUID)
	petAlive := motion != nil && motion.OwnerGUID == s.playerGUID && motion.Health != 0
	s.server.motionMu.Unlock()
	if !petAlive {
		return
	}
	log := protocol.NewBuffer(32)
	log.WritePackedGUID(s.playerGUID)
	log.WriteU32(spellID)
	log.WriteU32(1)
	log.WriteU32(101)
	log.WriteU32(1)
	log.WriteU32(feed.ItemEntry)
	_ = s.write(uint16(protocol.OpcodeSMSG_SPELLLOGEXECUTE), log.Bytes(), true)
	if s.server != nil {
		s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_SPELLLOGEXECUTE), log.Bytes())
	}
	// SpellEffects.cpp:4190: the DestroyItemCount result is ignored — the
	// trigger spell fires even if the destroy failed.
	s.consumeInventoryItemByGUID(ctx, feed.ItemGUID, 1, true)
	s.castSpellDirectWithBasePoint(ctx, triggerSpell, feed.PetGUID, feed.Benefit)
	s.debug("pet fed", "account", s.accountName, "petID", s.activePetNumber(), "item", feed.ItemEntry, "benefit", feed.Benefit, "effect", effectIndex)
}

// teachPetSpell mirrors the pet arm of Spell::EffectLearnPetSpell
// (SpellEffects.cpp:3105-3127): pet->learnSpell + SavePetToDB(PET_SAVE_AS_CURRENT)
// + owner->PetSpellInitialize(). The DB write is the pet_spell row (the
// SavePetToDB spell-table arm, same triple the pet-talent and .pet learn
// paths use); PetSpellInitialize is sendPetSpells. An unknown spell id
// teaches nothing (C++ returns when the TriggerSpell lookup fails), and an
// already-known spell is a silent no-op (Pet::learnSpell's HasSpell gate).
func (s *session) teachPetSpell(ctx context.Context, spellID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil || spellID == 0 {
		return
	}
	if _, found, err := s.server.Data.Spell(spellID); err != nil || !found {
		return
	}
	motion := s.controlledPetMotion(s.player.PetGUID)
	if motion == nil {
		return
	}
	s.server.motionMu.Lock()
	for _, sp := range motion.Spells {
		if sp == spellID {
			s.server.motionMu.Unlock()
			return
		}
	}
	motion.Spells = append(motion.Spells, spellID)
	// Pet::addSpell recomputes the free-points byte only when the learned
	// spell carries a talent cost (Pet.cpp:1475-1483), so a GM-set override
	// drops only for talent spells taught this way.
	if cost, costErr := s.server.Data.TalentSpellCost(spellID); costErr == nil && cost > 0 {
		motion.PetFreeTalentPointsOverrideSet = false
	}
	entry, reactState := motion.Entry, motion.ReactState
	s.server.motionMu.Unlock()
	petNumber := s.player.PetNumber
	if petNumber == 0 {
		petNumber = s.petNumberForGUID(s.player.PetGUID)
	}
	if petNumber != 0 && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "INSERT OR REPLACE INTO pet_spell (guid, spell, active) VALUES (?, ?, ?)", petNumber, spellID, s.petLearnActiveState(spellID))
	}
	learnedBuf := protocol.NewBuffer(4)
	learnedBuf.WriteU32(spellID)
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_LEARNED_SPELL), learnedBuf.Bytes(), true)
	s.sendPetSpells(ctx, petNumber, entry, reactState)
}

var stableSlotPrices = []uint32{
	1000,    // 10s
	50000,   // 5g
	500000,  // 50g
	1500000, // 150g
}

// StableResultCode mirrors NPCHandler.cpp:48.
const (
	stableErrMoney       uint8 = 0x01 // STABLE_ERR_MONEY
	stableErrStable      uint8 = 0x06 // STABLE_ERR_STABLE
	stableSuccessStable  uint8 = 0x08 // STABLE_SUCCESS_STABLE
	stableSuccessUnslot  uint8 = 0x09 // STABLE_SUCCESS_UNSTABLE
	stableSuccessBuySlot uint8 = 0x0A // STABLE_SUCCESS_BUY_SLOT
	stableErrExotic      uint8 = 0x0C // STABLE_ERR_EXOTIC
)

// handleBuyStableSlot processes CMSG_BUY_STABLE_SLOT (0x272).
// Reference: WorldSession::HandleBuyStableSlot (NPCHandler.cpp:563).
func (s *session) handleBuyStableSlot(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	r := protocol.NewReader(payload)
	npcGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	// NPCHandler.cpp:566-570 (HandleBuyStableSlot): CheckStableMaster gates
	// the purchase; a failed check answers STABLE_ERR_STABLE.
	if !s.checkStableMaster(ctx, npcGUID) {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	// NPCHandler.cpp:576-578 — the feign-death strip runs after the
	// CheckStableMaster gate.
	s.removeFakeDeath()

	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}

	// NPCHandler.cpp:575-586: the slot price is StableSlotPrices[MaxStabledPets+1]
	// and the cap gate is MaxStabledPets < MAX_PET_STABLES (PetDefines.h:36);
	// MaxStabledPets is characters.stable_slots (loaded at player_state.go:2914,
	// saved with the character row). The purchase persists, and the Go price
	// table keeps the DBC order [10s, 5g, 50g, 150g].
	if s.player.StableSlots >= uint8(len(stableSlotPrices)) {
		s.sendPetStableResult(stableErrStable)
		return true
	}

	cost := stableSlotPrices[s.player.StableSlots]
	if s.player.Money < cost {
		s.sendPetStableResult(stableErrMoney)
		return true
	}

	s.modifyPlayerMoney(ctx, -int32(cost))
	s.questMoneyChanged(ctx)
	s.player.StableSlots++
	_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ?, stable_slots = ? WHERE guid = ?", s.player.Money, s.player.StableSlots, s.playerGUID)

	s.sendPetStableResult(stableSuccessBuySlot)
	s.sendPlayerUpdate()
	s.debug("stable slot purchased", "account", s.accountName, "slot", s.player.StableSlots)
	return true
}

// handleDismissCritter processes CMSG_DISMISS_CRITTER (0x48D).
// Reference: WorldSession::HandleDismissCritter (PetHandler.cpp:40-55): the
// GUID resolves like GetCreatureOrPetOrVehicle; only the player's tracked
// critter GUID (UNIT_FIELD_CRITTER) may be dismissed, and dismissal unsummons
// the temp summon. An unmatched GUID is a silent no-op (TC_LOG_DEBUG arm).
func (s *session) handleDismissCritter(ctx context.Context, payload []byte) bool {
	if s.player == nil {
		return true
	}
	if len(payload) < 8 {
		return true
	}
	r := protocol.NewReader(payload)
	critterGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	// PetHandler.cpp:51: _player->GetCritterGUID() == pet->GetGUID() gate.
	if critterGUID == 0 || critterGUID != s.player.CritterGUID {
		s.debug("dismiss critter", "account", s.accountName, "critter", critterGUID, "ignored", true)
		return true
	}
	s.dismissCritter(ctx, critterGUID)
	return true
}

// dismissCritter wires the destroy path shared by CMSG_DISMISS_CRITTER and
// critter replacement at summon: despawn the client object, clear the tracked
// GUID (Unit.cpp:6111-6114 SetMinion remove-arm), and delete the vanity pet's
// character_pet row so a dismissed critter does not respawn at next login.
func (s *session) dismissCritter(ctx context.Context, critterGUID uint64) {
	s.destroyCritterObject(critterGUID)
	s.deleteCritterRow(ctx, s.player.CritterPetID)
	s.player.CritterGUID = 0
	s.player.CritterPetID = 0
	s.sendPlayerUpdate()
	s.debug("critter dismissed", "account", s.accountName, "critter", critterGUID)
}

// destroyCritterObject despawns a critter object for the session and nearby
// players, mirroring TempSummon::UnSummon's removal from world.
func (s *session) destroyCritterObject(critterGUID uint64) {
	if critterGUID == 0 {
		return
	}
	s.sendDestroyObject(critterGUID, false)
	if s.server != nil {
		destroyBuf := protocol.NewBuffer(9)
		destroyBuf.WriteU64(critterGUID)
		destroyBuf.WriteU8(0)
		s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_DESTROY_OBJECT), destroyBuf.Bytes())
	}
}

// totemSlotForGUID resolves a totem motion GUID to its summon slot
// (Unit::m_SummonSlot), -1 when the GUID holds no slot.
func (s *session) totemSlotForGUID(guid uint64) int {
	if s == nil || s.player == nil || guid == 0 {
		return -1
	}
	for slot, slotGUID := range s.player.TotemSlots {
		if slotGUID == guid {
			return slot
		}
	}
	return -1
}

// deleteCritterRow removes the vanity pet's character_pet row (and its
// pet_spell rows) created at summon; C++ has no row for temp-summon
// minipets, Go's summon path inserts one that would otherwise respawn the
// dismissed critter at login.
func (s *session) deleteCritterRow(ctx context.Context, petID uint32) {
	if petID == 0 || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	cdb := s.server.CharactersStore.DB
	_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_spell WHERE guid = ?", petID)
	_, _ = cdb.ExecContext(ctx, "DELETE FROM character_pet WHERE id = ? AND owner = ?", petID, s.playerGUID)
}

// controlledPetMotion resolves a pet-command GUID to the player's active
// pet or to a creature the player currently charms — the
// HandlePetStopAttack gate shape (PetHandler.cpp:269, pet-or-charmed).
// HandlePetAction/HandlePetSetAction additionally require the GUID to be
// the first controlled unit (firstControlledGUID, PetHandler.cpp:97/:471).
func (s *session) controlledPetMotion(petGUID uint64) *creatureMotion {
	if s == nil || s.server == nil || s.player == nil || petGUID == 0 {
		return nil
	}
	s.server.motionMu.Lock()
	defer s.server.motionMu.Unlock()
	if petGUID != s.player.PetGUID {
		motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID)
		if motion == nil || motion.CharmerGUID != s.playerGUID {
			return nil
		}
		return motion
	}
	return s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID)
}

// petActionFanOutTargets mirrors the HandlePetAction fan-out
// (PetHandler.cpp:118-131): with a single controlled unit the helper runs
// on the addressed pet alone; otherwise it runs once per alive controlled
// unit sharing the addressed pet's entry, snapshotted before the run since
// a dismiss changes the controlled set. The controlled set is the full
// m_Controlled shape (controlledUnits: charmed units plus Minion-shape
// summons — pet, guardians, minions, totems, puppets), not just pet +
// charmed. A dead addressed pet that passed the castable-while-dead gate
// runs nothing here when siblings exist (the IsAlive filter drops it),
// matching C++. The addressed unit leads; the rest sort by GUID (C++
// iterates a pointer-ordered set, so its order is arbitrary too).
func (s *session) petActionFanOutTargets(addressed *creatureMotion) []*creatureMotion {
	if s == nil || s.server == nil || s.player == nil || addressed == nil {
		return nil
	}
	controlled := s.server.controlledUnits(s.player.Map, s.player.InstanceID, s.playerGUID)
	if len(controlled) <= 1 {
		return []*creatureMotion{addressed}
	}
	var first *creatureMotion
	var rest []*creatureMotion
	for _, m := range controlled {
		if m.Entry != addressed.Entry || m.Health == 0 {
			continue
		}
		if m.GUID == addressed.GUID {
			first = m
		} else {
			rest = append(rest, m)
		}
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].GUID < rest[j].GUID })
	out := []*creatureMotion{}
	if first != nil {
		out = append(out, first)
	}
	return append(out, rest...)
}

// charmedCreatureGUID resolves Unit::GetFirstControlled (Unit.cpp:6367) for
// the set-action gate: the charmed unit comes first, ahead of the minion pet.
// It returns the charmed creature's GUID only when exactly one motion on the
// player's map is charmed by this player; zero means no charmed unit (or an
// ambiguous stale pair, where callers keep their existing gates).
func (s *session) charmedCreatureGUID() uint64 {
	if s == nil || s.server == nil || s.player == nil {
		return 0
	}
	s.server.motionMu.Lock()
	defer s.server.motionMu.Unlock()
	var found uint64
	for _, motion := range s.server.motionMapLocked(s.player.Map, s.player.InstanceID) {
		if motion != nil && motion.Charmed && motion.CharmerGUID == s.playerGUID {
			if found != 0 {
				return 0
			}
			found = motion.GUID
		}
	}
	return found
}

// handlePetAbandon processes CMSG_PET_ABANDON (0x176).
// Reference: WorldSession::HandlePetAbandonOpcode (PetHandler.cpp:695-710).
func (s *session) handlePetAbandon(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	if len(payload) < 8 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	petNumber := s.petNumberForGUID(petGUID)
	if petNumber == 0 || s.server == nil || s.server.CharactersStore == nil {
		return true
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}
	// PetHandler.cpp:703-709: only hunter pets can be abandoned; the GUID
	// must resolve to the player's own pet (petNumberForGUID already requires
	// the active-pet GUID match).
	var petType int64
	if err := cdb.QueryRowContext(ctx, "SELECT PetType FROM character_pet WHERE id = ? AND owner = ?", petNumber, s.playerGUID).Scan(&petType); err != nil || petType != 1 {
		return true
	}
	// PetHandler.cpp:705-708: abandoning the active pet drains 50000
	// happiness first, clamped at zero.
	_, _ = cdb.ExecContext(ctx, "UPDATE character_pet SET curhappiness = CASE WHEN curhappiness > 50000 THEN curhappiness - 50000 ELSE 0 END WHERE id = ? AND owner = ?", petNumber, s.playerGUID)
	s.unsummonPet(ctx, petSaveAsDeleted)
	return true
}

// creatureHasNpcFlag resolves a spawned creature's template npcflag, used for
// stablemaster and other service guards.
func (s *session) creatureHasNpcFlag(ctx context.Context, guid uint64, flag uint32) bool {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil || guid == 0 {
		return false
	}
	var npcFlag uint32
	err := s.server.WorldStore.DB.QueryRowContext(ctx,
		"SELECT COALESCE(t.npcflag, 0) FROM creature c JOIN creature_template t ON t.entry = c.id1 WHERE c.guid = ?", guid).Scan(&npcFlag)
	return err == nil && npcFlag&flag != 0
}

// npcFlagStablemaster mirrors UNIT_NPC_FLAG_STABLEMASTER (UnitDefines.h:208).
const npcFlagStablemaster = 0x00400000

// checkStableMaster mirrors WorldSession::CheckStableMaster
// (PetHandler.cpp:437-460): the player opening their own stable needs GM
// state OR SPELL_AURA_OPEN_STABLE (292); a stablemaster creature must pass
// Player::GetNPCIfCanInteractWith (Player.cpp:2314-2359: in-world, not in
// flight, alive, carries STABLEMASTER, not charmed, not hostile, within
// interact distance) via canInteractWithNPC.
func (s *session) checkStableMaster(ctx context.Context, guid uint64) bool {
	if guid == s.playerGUID {
		if s.player.ExtraFlags&playerExtraGMOn != 0 {
			return true
		}
		// PetHandler.cpp:442: a non-GM player under SPELL_AURA_OPEN_STABLE
		// (e.g. Call Stabled Pet) may open their own stable.
		for _, aura := range s.loadedAuras() {
			if aura != nil && aura.AuraType == spellAuraOpenStable {
				return true
			}
		}
		return false
	}
	return s.canInteractWithNPC(ctx, guid, uint64(npcFlagStablemaster))
}

// checkStabledPetTameable mirrors the exotic-pet arm shared by
// HandleStableSwapPet (NPCHandler.cpp:641-649) and HandleUnstablePet
// (NPCHandler.cpp:475-483): the stabled pet's template must be tameable by
// this player; an exotic-capable template answers STABLE_ERR_EXOTIC, any
// other failure (including the null-creatureInfo arm) STABLE_ERR_STABLE.
func (s *session) checkStabledPetTameable(ctx context.Context, creatureEntry uint32) bool {
	if s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		s.sendPetStableResult(stableErrStable)
		return false
	}
	var ctype, family, typeFlags int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(type, 0), COALESCE(family, 0), COALESCE(type_flags, 0) FROM creature_template WHERE entry = ?", creatureEntry).Scan(&ctype, &family, &typeFlags); err != nil {
		s.sendPetStableResult(stableErrStable)
		return false
	}
	if !creatureTameable(ctype, family, typeFlags, s.canTameExoticPets()) {
		if creatureTameable(ctype, family, typeFlags, true) {
			s.sendPetStableResult(stableErrExotic)
		} else {
			s.sendPetStableResult(stableErrStable)
		}
		return false
	}
	return true
}

// sendPetStableResult mirrors WorldSession::SendPetStableResult.
func (s *session) sendPetStableResult(code uint8) {
	buf := protocol.NewBuffer(1)
	buf.WriteU8(code)
	_ = s.write(uint16(protocol.OpcodeSMSG_STABLE_RESULT), buf.Bytes(), true)
}

// unslottedStablePetRow is one PET_SAVE_NOT_IN_SLOT pet (PetStable::UnslottedPets,
// PetDefines.h:114) — in the DB-backed Go tree these are the character_pet
// rows with slot = petStorageSlotNotInSlot (100); Pet.cpp:140 / Player.cpp:20873
// push the dismissed current pet there.
type unslottedStablePetRow struct {
	petID   int64
	petType int64
	health  int64
}

// queryUnslottedStablePets lists the owner's unslotted (slot 100) pets.
func (s *session) queryUnslottedStablePets(ctx context.Context, cdb *sql.DB) ([]unslottedStablePetRow, error) {
	rows, err := cdb.QueryContext(ctx, "SELECT id, PetType, curhealth FROM character_pet WHERE owner = ? AND slot = ?", s.playerGUID, petStorageSlotNotInSlot)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []unslottedStablePetRow
	for rows.Next() {
		var p unslottedStablePetRow
		if rows.Scan(&p.petID, &p.petType, &p.health) == nil {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

// summonStabledPet spawns the given character_pet row as the player's active
// pet, mirroring Pet::LoadPetFromDB's world spawn (Pet.cpp:351 SetMinion,
// :356 AddToMap) plus PetSpellInitialize for the stable swap/unstable
// handlers (NPCHandler.cpp:686+, :536+). The row must already sit in slot 0;
// the stat derivation matches the login summon (characters.go).
func (s *session) summonStabledPet(ctx context.Context, cdb *sql.DB, petNumber uint32) {
	var petID, entry, modelID, level, curHealth, curMana, petType, reactState int64
	var petName string
	if err := cdb.QueryRowContext(ctx, "SELECT id, entry, modelid, level, name, curhealth, curmana, COALESCE(PetType, 0), COALESCE(Reactstate, 1) FROM character_pet WHERE owner = ? AND id = ?", s.playerGUID, petNumber).Scan(&petID, &entry, &modelID, &level, &petName, &curHealth, &curMana, &petType, &reactState); err != nil {
		return
	}
	petLevel := uint32(level)
	maxHP, _, maxMP, _ := s.getPetStats(ctx, uint32(entry), petLevel, uint8(petType), uint32(petID))
	if maxHP == 0 {
		maxHP = uint32(curHealth)
	}
	if maxMP == 0 {
		maxMP = uint32(curMana)
	}
	if curHealth > int64(maxHP) {
		curHealth = int64(maxHP)
	}
	if curMana > int64(maxMP) {
		curMana = int64(maxMP)
	}
	s.learnPetFamilyPassives(ctx, uint32(petID), uint32(entry))
	s.spawnPet(ctx, uint32(petID), uint32(entry), petName, petLevel, uint32(modelID), uint32(curHealth), maxHP, uint32(curMana), maxMP, uint8(reactState), sessionDestSnapshot{}, false)
	if s.player.PetGUID != 0 {
		_ = s.sendTalentsInfo(true)
	}
}

// handleStablePet processes CMSG_STABLE_PET (0x270).
// Reference: WorldSession::HandleStablePet (NPCHandler.cpp:410): a living
// player stables its active hunter pet (slot 0) into the first free stable
// slot; with no active pet the single unslotted hunter pet is stabled
// instead. Results flow through SMSG_STABLE_RESULT.
func (s *session) handleStablePet(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	r := protocol.NewReader(payload)
	npcGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	if s.isDeadOrGhost() || !s.checkStableMaster(ctx, npcGUID) {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	// NPCHandler.cpp:399-401 (HandleStablePet) — the feign-death strip runs
	// after the alive/CheckStableMaster gate.
	s.removeFakeDeath()
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	// NPCHandler.cpp:418-421 (HandleStablePet): GetPetStable() == nil —
	// _LoadPetStable (Player.cpp:26758) never initializes the stable when
	// the player has no stable slots and no pet rows at all — is a silent
	// return with no result packet.
	if s.player.StableSlots == 0 {
		var petRows int64
		if err := cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM character_pet WHERE owner = ?", s.playerGUID).Scan(&petRows); err != nil || petRows == 0 {
			return true
		}
	}
	var freeSlot int64 = -1
	rows, err := cdb.QueryContext(ctx, "SELECT slot FROM character_pet WHERE owner = ? AND slot > 0 AND slot <= ? ORDER BY slot", s.playerGUID, s.player.StableSlots)
	if err == nil {
		taken := map[int64]struct{}{}
		for rows.Next() {
			var slot int64
			if rows.Scan(&slot) == nil {
				taken[slot] = struct{}{}
			}
		}
		rows.Close()
		// NPCHandler.cpp:443: the free-slot scan runs over freeSlot < MaxStabledPets
		// (slot = PET_SAVE_FIRST_STABLE_SLOT + freeSlot), i.e. slots 1..stable_slots.
		for slot := int64(1); slot <= int64(s.player.StableSlots); slot++ {
			if _, used := taken[slot]; !used {
				freeSlot = slot
				break
			}
		}
	}
	var currentPetType, currentHealth int64
	err = cdb.QueryRowContext(ctx, "SELECT PetType, curhealth FROM character_pet WHERE owner = ? AND slot = 0", s.playerGUID).Scan(&currentPetType, &currentHealth)
	if err == nil {
		// NPCHandler.cpp:425-429: a dead or non-hunter active pet errors.
		if currentPetType != int64(petTypeHunter) || currentHealth <= 0 {
			s.sendPetStableResult(stableErrStable)
			return true
		}
		if freeSlot < 0 {
			s.sendPetStableResult(stableErrStable)
			return true
		}
		// NPCHandler.cpp:424 (HandleStablePet): RemovePet despawns the
		// stabled pet (destroy object, SMSG_PET_SPELLS clear) and saves it
		// with the stable-slot mode; unsummonPet persists the live stats to
		// slot 0 and tears down the entity, then the row moves below.
		s.unsummonPet(ctx, petSaveAsCurrent)
		if _, err := cdb.ExecContext(ctx, "UPDATE character_pet SET slot = ?, savetime = ? WHERE owner = ? AND slot = 0", freeSlot, time.Now().Unix(), s.playerGUID); err != nil {
			s.sendPetStableResult(stableErrStable)
			return true
		}
		s.sendPetStableResult(stableSuccessStable)
		return true
	}
	// NPCHandler.cpp:430-442: with no active pet, the exactly-one unslotted
	// (PET_SAVE_NOT_IN_SLOT) living hunter pet is stabled instead of
	// answering STABLE_ERR_STABLE.
	unslotted, uerr := s.queryUnslottedStablePets(ctx, cdb)
	if uerr != nil || len(unslotted) != 1 || unslotted[0].petType != int64(petTypeHunter) || unslotted[0].health <= 0 {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	if freeSlot < 0 {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	if _, err := cdb.ExecContext(ctx, "UPDATE character_pet SET slot = ?, savetime = ? WHERE owner = ? AND id = ?", freeSlot, time.Now().Unix(), s.playerGUID, unslotted[0].petID); err != nil {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	s.sendPetStableResult(stableSuccessStable)
	return true
}

// handleStableRevivePet processes CMSG_STABLE_REVIVE_PET (0x274).
// Reference: WorldSession::HandleStableRevivePet (NPCHandler.cpp:591-595):
// "Not implemented" in C++ — the handler logs and does nothing. The old Go
// revive behavior (reviving the dead current pet) was a deviation from C++,
// so this is a silent no-op.
func (s *session) handleStableRevivePet(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	return true
}

// handleStableSwapPet processes CMSG_STABLE_SWAP_PET (0x275).
// Reference: WorldSession::HandleStableSwapPet: swap the active pet with a
// stabled one by pet number.
func (s *session) handleStableSwapPet(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	npcGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	petNumber, err := r.ReadU32()
	if err != nil {
		return true
	}
	if !s.checkStableMaster(ctx, npcGUID) {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	// NPCHandler.cpp:616-618 (HandleStableSwapPet) — the feign-death strip
	// runs after the CheckStableMaster gate.
	s.removeFakeDeath()
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	var stabledSlot int64
	var stabledEntry uint32
	err = cdb.QueryRowContext(ctx, "SELECT slot, entry FROM character_pet WHERE owner = ? AND id = ? AND slot > 0 AND slot < 100", s.playerGUID, petNumber).Scan(&stabledSlot, &stabledEntry)
	if err != nil {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	if !s.checkStabledPetTameable(ctx, stabledEntry) {
		return true
	}
	// Reference: WorldSession::HandleStableSwapPet (NPCHandler.cpp:641+):
	// the displaced old pet moves into the requested stabled slot; a dead
	// or non-hunter active pet errors. With no active pet, the
	// exactly-one unslotted living hunter pet is moved there instead; any
	// other pet state (multiple unslotted pets) errors.
	var activePetType, activeHealth int64
	activeErr := cdb.QueryRowContext(ctx, "SELECT PetType, curhealth FROM character_pet WHERE owner = ? AND slot = 0", s.playerGUID).Scan(&activePetType, &activeHealth)
	if activeErr == nil {
		if activePetType != int64(petTypeHunter) || activeHealth <= 0 {
			s.sendPetStableResult(stableErrStable)
			return true
		}
		// NPCHandler.cpp:659 (HandleStableSwapPet): RemovePet despawns the
		// displaced pet and saves it into the requested stabled slot;
		// unsummonPet persists the live stats to slot 0 and tears down the
		// entity, then the row moves to the stabled slot below.
		s.unsummonPet(ctx, petSaveAsCurrent)
		if _, err := cdb.ExecContext(ctx, "UPDATE character_pet SET slot = ?, savetime = ? WHERE owner = ? AND slot = 0", stabledSlot, time.Now().Unix(), s.playerGUID); err != nil {
			s.sendPetStableResult(stableErrStable)
			return true
		}
	} else {
		unslotted, uerr := s.queryUnslottedStablePets(ctx, cdb)
		if uerr != nil {
			s.sendPetStableResult(stableErrStable)
			return true
		}
		if len(unslotted) == 1 && unslotted[0].petType == int64(petTypeHunter) && unslotted[0].health > 0 {
			if _, err := cdb.ExecContext(ctx, "UPDATE character_pet SET slot = ?, savetime = ? WHERE owner = ? AND id = ?", stabledSlot, time.Now().Unix(), s.playerGUID, unslotted[0].petID); err != nil {
				s.sendPetStableResult(stableErrStable)
				return true
			}
		} else if len(unslotted) > 0 {
			s.sendPetStableResult(stableErrStable)
			return true
		}
	}
	result, err := cdb.ExecContext(ctx, "UPDATE character_pet SET slot = 0, savetime = ? WHERE owner = ? AND id = ? AND slot > 0 AND slot < 100", time.Now().Unix(), s.playerGUID, petNumber)
	if err != nil {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	// NPCHandler.cpp:686-699 (HandleStableSwapPet): the LoadPetFromDB
	// failure arm answers STABLE_ERR_STABLE; the Go DB model surfaces it as
	// zero affected rows on the slot-0 write.
	if rows, _ := result.RowsAffected(); rows == 0 {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	// NPCHandler.cpp:686+: LoadPetFromDB spawns the swapped-in pet into the
	// world (Pet.cpp:351 SetMinion, :356 AddToMap) and re-initializes its
	// spells; summonStabledPet mirrors the login summon for the new slot-0
	// row.
	s.summonStabledPet(ctx, cdb, petNumber)
	s.sendPetStableResult(stableSuccessUnslot)
	return true
}

// handleUnstablePet processes CMSG_UNSTABLE_PET (0x272? see dispatch).
// Reference: WorldSession::HandleUnstablePet: move a stabled pet into the
// active slot; an occupied active slot must use the swap opcode instead.
func (s *session) handleUnstablePet(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	npcGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	petNumber, err := r.ReadU32()
	if err != nil {
		return true
	}
	if !s.checkStableMaster(ctx, npcGUID) {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	// NPCHandler.cpp:462-464 (HandleUnstablePet) — the feign-death strip
	// runs after the CheckStableMaster gate.
	s.removeFakeDeath()
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	var stabledSlot int64
	var stabledEntry uint32
	if err := cdb.QueryRowContext(ctx, "SELECT slot, entry FROM character_pet WHERE owner = ? AND id = ? AND slot > 0 AND slot < 100", s.playerGUID, petNumber).Scan(&stabledSlot, &stabledEntry); err != nil {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	if !s.checkStabledPetTameable(ctx, stabledEntry) {
		return true
	}
	// Reference: WorldSession::HandleUnstablePet (NPCHandler.cpp:469-482): a
	// summoned pet does not block the un-stabling — C++ stables the current
	// pet into the requested pet's slot (RemovePet with
	// PET_SAVE_FIRST_STABLE_SLOT + the slot index, i.e. the row's own slot)
	// and then loads the requested pet into slot 0. A dead or non-hunter
	// active pet is an error (STABLE_ERR_STABLE); only the exotic arms
	// answer STABLE_ERR_EXOTIC.
	var activePetType, activeHealth int64
	if err := cdb.QueryRowContext(ctx, "SELECT PetType, curhealth FROM character_pet WHERE owner = ? AND slot = 0", s.playerGUID).Scan(&activePetType, &activeHealth); err == nil {
		if activeHealth <= 0 || activePetType != int64(petTypeHunter) {
			s.sendPetStableResult(stableErrStable)
			return true
		}
		// NPCHandler.cpp:505 (HandleUnstablePet): RemovePet despawns the
		// current pet and saves it into the requested stabled slot;
		// unsummonPet persists the live stats to slot 0 and tears down the
		// entity, then the row moves to the stabled slot below.
		s.unsummonPet(ctx, petSaveAsCurrent)
		if _, err := cdb.ExecContext(ctx, "UPDATE character_pet SET slot = ?, savetime = ? WHERE owner = ? AND slot = 0", stabledSlot, time.Now().Unix(), s.playerGUID); err != nil {
			s.sendPetStableResult(stableErrStable)
			return true
		}
	} else {
		// NPCHandler.cpp: HandleUnstablePet unslotted arm: with no
		// summoned pet, the exactly-one unslotted living hunter pet is
		// moved into the requested stabled slot; other pet states error.
		unslotted, uerr := s.queryUnslottedStablePets(ctx, cdb)
		if uerr != nil {
			s.sendPetStableResult(stableErrStable)
			return true
		}
		if len(unslotted) == 1 && unslotted[0].petType == int64(petTypeHunter) && unslotted[0].health > 0 {
			if _, err := cdb.ExecContext(ctx, "UPDATE character_pet SET slot = ?, savetime = ? WHERE owner = ? AND id = ?", stabledSlot, time.Now().Unix(), s.playerGUID, unslotted[0].petID); err != nil {
				s.sendPetStableResult(stableErrStable)
				return true
			}
		} else if len(unslotted) > 0 {
			s.sendPetStableResult(stableErrStable)
			return true
		}
	}
	result, err := cdb.ExecContext(ctx, "UPDATE character_pet SET slot = 0, savetime = ? WHERE owner = ? AND id = ? AND slot > 0 AND slot < 100", time.Now().Unix(), s.playerGUID, petNumber)
	if err != nil {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		s.sendPetStableResult(stableErrStable)
		return true
	}
	// NPCHandler.cpp:536+: LoadPetFromDB spawns the un-stabled pet into the
	// world (Pet.cpp:351 SetMinion, :356 AddToMap) and re-initializes its
	// spells; summonStabledPet mirrors the login summon for the new slot-0
	// row.
	s.summonStabledPet(ctx, cdb, petNumber)
	s.sendPetStableResult(stableSuccessUnslot)
	return true
}

// Pet command handlers below use the live creature-motion pet entity and
// persisted pet state. Reference:
// PetHandler.cpp HandlePetAction (73), HandlePetCancelAuraOpcode (215),
// HandlePetCastSpellOpcode (241), HandlePetLearnTalent (265), HandlePetRename
// (284), HandlePetSetAction (328), HandlePetSpellAutocastOpcode (365),

// petOwnerSession resolves Unit::GetOwner() for the pet response
// packets (SendPetActionFeedback Unit.cpp:10452, SendPetTalk
// Unit.cpp:10463, SendPetAIReaction Unit.cpp:10475): the packet goes
// to the owner player, not the charmer/requester — a charmed wild
// creature has no owner and answers nothing.
func (s *session) petOwnerSession(motion *creatureMotion) *session {
	if s == nil || s.server == nil || motion == nil || motion.OwnerGUID == 0 {
		return nil
	}
	return s.server.findSessionByGUID(motion.OwnerGUID)
}

// sendPetActionBarTalkGrowl mirrors the talk/growl arm shared by the pet
// action-bar spell arm (PetHandler.cpp:337-349) and its no-spell-data
// fallback: a summon pet plays SMSG_PET_ACTION_SOUND with
// PET_TALK_SPECIAL_SPELL 10% of the time (pet != unit_target, so the
// self-cast exclusion is the target GUID check); every other cast answers
// the growl. Both are owner-only (Unit.cpp:10463-10486).
func (s *session) sendPetActionBarTalkGrowl(petGUID uint64, motion *creatureMotion, targetGUID uint64) {
	owner := s.petOwnerSession(motion)
	if owner == nil {
		return
	}
	if motionIsPet(motion) && motion.PetType == petTypeSummon && petGUID != targetGUID && rand.Intn(101) < 10 {
		talkBuf := protocol.NewBuffer(12)
		talkBuf.WriteU64(petGUID)
		talkBuf.WriteU32(petTalkSpecialSpell)
		_ = owner.write(uint16(protocol.OpcodeSMSG_PET_ACTION_SOUND), talkBuf.Bytes(), true)
	} else {
		reactionBuf := protocol.NewBuffer(12)
		reactionBuf.WriteU64(petGUID)
		reactionBuf.WriteU32(aiReactionHostile)
		_ = owner.write(uint16(protocol.OpcodeSMSG_AI_REACTION), reactionBuf.Bytes(), true)
	}
}

// sendPetSelfEngageGrowl is the PetAI::DoAttack growl (PetAI.cpp:408-418):
// an aggressive pet engaging on its own (not commanded) growls to its
// owner — SMSG_AI_REACTION, pet GUID + AI_REACTION_HOSTILE (2),
// owner-only (Unit::SendPetAIReaction, Unit.cpp:10475-10486).
// Defensive engages stay silent (C++ requires REACT_AGGRESSIVE).
func (s *session) sendPetSelfEngageGrowl(petGUID uint64) {
	if s == nil || petGUID == 0 {
		return
	}
	buf := protocol.NewBuffer(12)
	buf.WriteU64(petGUID)
	buf.WriteU32(aiReactionHostile)
	_ = s.write(uint16(protocol.OpcodeSMSG_AI_REACTION), buf.Bytes(), true)
}

// growlPetSelfEngage is the PetAI::DoAttack growl gate
// (PetAI.cpp:408-418) for engage paths outside the pet tick:
// REACT_AGGRESSIVE and not command-attack, owner-only
// SMSG_AI_REACTION (Unit::SendPetAIReaction, Unit.cpp:10475-10486).
func (s *Server) growlPetSelfEngage(motion *creatureMotion) {
	if s == nil || motion == nil || motion.PetReact != PetReactAggressive || motion.PetCommand == PetCommandAttack || motion.OwnerGUID == 0 {
		return
	}
	if owner := s.findSessionByGUID(motion.OwnerGUID); owner != nil {
		owner.sendPetSelfEngageGrowl(motion.GUID)
	}
}

// handlePetAction processes CMSG_PET_ACTION (0x175).
// Reference: WorldSession::HandlePetAction (PetHandler.cpp:73-259).
func (s *session) handlePetAction(ctx context.Context, payload []byte) bool {
	if len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	action, err := r.ReadU32()
	if err != nil {
		return true
	}
	var targetGUID uint64
	if len(payload) >= 20 {
		targetGUID, _ = r.ReadU64()
	}

	spellOrAction := action & 0x00FFFFFF
	actFlag := uint8((action >> 24) & 0xFF)

	const (
		actCommand  uint8 = 0x07
		actReaction uint8 = 0x06
		actDisabled uint8 = 0x81
		actEnabled  uint8 = 0xC1
		actPassive  uint8 = 0x01

		commandStay    uint32 = 0
		commandFollow  uint32 = 1
		commandAttack  uint32 = 2
		commandAbandon uint32 = 3

		reactPassive    uint32 = 0
		reactDefensive  uint32 = 1
		reactAggressive uint32 = 2
	)

	// PetHandler.cpp:97-102: the action target must be the player's first
	// controlled unit (GetFirstControlled, Unit.cpp:6367) — any other
	// GUID is a silent drop, including the pet while a charmed unit
	// holds first place.
	motion := s.controlledPetMotion(petGUID)
	if motion == nil || s.player == nil ||
		s.server.firstControlledGUID(s.player.Map, s.player.InstanceID, s.playerGUID) != petGUID {
		return true
	}
	// PetHandler.cpp:104-111: on a dead pet the spell lookup runs only for
	// ACT_ENABLED / ACT_PASSIVE, and a null lookup drops the packet — so
	// command, reaction and disabled arms drop on a dead pet too, and
	// enabled/passive arms survive only for spells carrying
	// SPELL_ATTR0_CASTABLE_WHILE_DEAD (unknown spell ids drop as well).
	if motion.Health == 0 && actFlag != actEnabled && actFlag != actPassive {
		return true
	}
	if motion.Health == 0 && (actFlag == actEnabled || actFlag == actPassive) {
		castableWhileDead := false
		if s.server != nil && s.server.Data != nil {
			if si, found, spellErr := s.server.Data.Spell(spellOrAction); spellErr == nil && found && si.Attributes&spellAttr0CastableWhileDead != 0 {
				castableWhileDead = true
			}
		}
		if !castableWhileDead {
			return true
		}
	}

	// PetHandler.cpp:118-131: with more than one controlled unit the
	// helper runs once per alive same-entry controlled unit (snapshotted
	// by petActionFanOutTargets); a lone controlled unit runs once.
	run := func(motion *creatureMotion, petGUID uint64) {
		switch actFlag {
		case actCommand:
			switch spellOrAction {
			case commandAttack:
				// PetHandler.cpp:200-207: a pet cannot be ordered to attack while
				// its owner is pacified (SPELL_AURA_MOD_PACIFY).
				pacified := false
				for _, aura := range s.loadedAuras() {
					if aura != nil && aura.AuraType == spellAuraModPacify {
						pacified = true
						break
					}
				}
				if pacified {
					return
				}
				// PetHandler.cpp:203-207: the order drops silently unless the owner
				// passes IsValidAttackTarget on the target (ownerAttackTargetValid
				// mirrors Object.cpp:2930+ with the session player as attacker) —
				// Go used to engage any target the GM gate allowed. PetHandler.cpp:210-213: no target unit -> the order
				// drops before any engage or AI reaction.
				if !s.ownerAttackTargetValid(ctx, targetGUID) {
					return
				}
				// PetHandler.cpp:216-217: a pet already attacking that target
				// under a command-attack ignores the re-issue — no forced target
				// switch, no AI reaction.
				if motion.InCombat && motion.TargetGUID == targetGUID && motion.PetCommand == PetCommandAttack {
					return
				}
				// PetHandler.cpp:197-198: when the order switches victims (or
				// the pet wasn't under a command-attack), the old attack stops
				// first — Unit::AttackStop broadcasts SMSG_ATTACK_STOP with the
				// old victim before the new AttackStart.
				if oldVictim := motion.TargetGUID; oldVictim != 0 {
					stopPkt := buildAttackStop(petGUID, oldVictim, false)
					_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, true)
					if s.server != nil {
						s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, s)
					}
				}
				if s.server != nil {
					s.server.onPetCommandAttack(ctx, s.player.Map, s.player.InstanceID, petGUID, targetGUID)
				}
				// Reference: PetHandler.cpp:213-218 — a summon pet (warlock;
				// SUMMON_PET) ordered to attack plays the special attack talk
				// (SMSG_PET_ACTION_SOUND with PET_TALK_ATTACK) 10% of the time
				// when it is not attacking itself; everything else — the other
				// 90%, hunter pets, charmed creatures (motion.Charmed carries
				// the zero-value PetType, so it must be excluded explicitly) —
				// answers the growl. Both SendPetTalk and SendPetAIReaction are
				// owner-only (Unit.cpp:10463-10486 SendDirectMessage to the
				// owner); Go used to broadcast the reaction to nearby players.
				if owner := s.petOwnerSession(motion); owner != nil {
					if motionIsPet(motion) && motion.PetType == petTypeSummon && petGUID != targetGUID && rand.Intn(101) < 10 {
						talkBuf := protocol.NewBuffer(12)
						talkBuf.WriteU64(petGUID)
						talkBuf.WriteU32(petTalkAttack)
						_ = owner.write(uint16(protocol.OpcodeSMSG_PET_ACTION_SOUND), talkBuf.Bytes(), true)
					} else {
						reactionBuf := protocol.NewBuffer(12)
						reactionBuf.WriteU64(petGUID)
						reactionBuf.WriteU32(aiReactionHostile)
						_ = owner.write(uint16(protocol.OpcodeSMSG_AI_REACTION), reactionBuf.Bytes(), true)
					}
				}
				s.debug("pet attack command", "account", s.accountName, "pet", petGUID, "target", targetGUID)
			case commandFollow:
				// PetHandler.cpp:164: the follow arm runs Unit::AttackStop ahead
				// of the follow move — Unit::AttackStop (Unit.cpp:5763-5789)
				// emits SMSG_ATTACK_STOP (SendMeleeAttackStop broadcasts to the
				// set) only when an attack was actually in progress, carrying
				// the real victim; the old unconditional victim-0 owner-only
				// packet never matched C++.
				followVictim := motion.TargetGUID
				if s.server != nil {
					s.server.onPetCommandFollow(ctx, s.player.Map, s.player.InstanceID, petGUID)
				}
				if followVictim != 0 {
					stopPkt := buildAttackStop(petGUID, followVictim, false)
					_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, true)
					if s.server != nil {
						s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, s)
					}
				}
				s.debug("pet follow command", "account", s.accountName, "pet", petGUID)
			case commandStay:
				// PetHandler.cpp:151-162: the stay command sets the stay state
				// (onPetCommandStay keeps the victim) and sends no
				// SMSG_ATTACK_STOP — Go used to broadcast one and disengage.
				if s.server != nil {
					s.server.onPetCommandStay(s.player.Map, s.player.InstanceID, petGUID)
				}
				s.debug("pet stay command", "account", s.accountName, "pet", petGUID)
			case commandAbandon:
				// PetHandler.cpp:242-256: a charmed creature is un-charmed
				// (StopCastingCharm) rather than removed; hunter pets are
				// deleted outright while other summoned pets are merely
				// unsummoned (kept out of the active slot).
				if motion.CharmerGUID == s.playerGUID && s.server != nil {
					// PetHandler.cpp:242-256: a charmed creature is released
					// via StopCastingCharm (Player.cpp:20940-20973) — the
					// charm auras are stripped first, then the unit is
					// force-uncharmed — not uncharmed bare.
					key := creatureAuraKey{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: petGUID}
					for _, auraType := range charmAuraTypes {
						s.server.removeCreatureAurasByType(key, auraType)
					}
					s.server.uncharmCreature(key, s.playerGUID)
					s.debug("pet charm released via command", "account", s.accountName, "pet", petGUID)
					break
				}
				saveMode := uint8(petSaveAsDeleted)
				if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
					var petType int64
					if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT PetType FROM character_pet WHERE owner = ? AND id = ?", s.playerGUID, s.petNumberForGUID(petGUID)).Scan(&petType); err == nil && petType != 1 {
						saveMode = uint8(petSaveNotInSlot)
					}
				}
				s.unsummonPet(ctx, saveMode)
				s.debug("pet abandoned via command", "account", s.accountName, "pet", petGUID)
			}
		case actReaction:
			// PetHandler.cpp:260-268: the reaction switch carries only
			// REACT_PASSIVE / DEFENSIVE / AGGRESSIVE arms — any other value is
			// a silent no-op (no state change, no AttackStop, no DB write).
			if spellOrAction > reactAggressive {
				break
			}
			if s.server != nil {
				s.server.onPetSetReaction(ctx, s.player.Map, s.player.InstanceID, petGUID, uint8(spellOrAction), s)
			}
			// Save react state (0 = passive, 1 = defensive, 2 = aggressive),
			// but only for the player's own pet: C++ SetReactState is
			// per-creature in-memory, so reacting a charmed creature must not
			// overwrite the slot-0 pet's saved Reactstate.
			if petGUID == s.player.PetGUID && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_pet SET Reactstate = ? WHERE owner = ? AND slot = 0", spellOrAction, s.playerGUID)
			}
			s.debug("pet reaction state changed", "account", s.accountName, "pet", petGUID, "react", spellOrAction)
		case actDisabled, actEnabled, actPassive:
			// PetHandler.cpp:270-289: the spell arm drops silently ahead of the
			// AI reaction on unknown spell ids, spells carrying an enemy-area
			// implicit target (TARGET_UNIT_SRC_AREA_ENEMY/DEST_AREA_ENEMY/
			// DEST_DYNOBJ_ENEMY, SharedDefines.h:1452-1464), unlearned spells,
			// and passive spells — Go used to broadcast the reaction and a
			// SpellGo visual for all of them. The gates run only with spell
			// data present; without a DB the arm keeps its old visual-only
			// behavior.
			var spellInfo wotlk.Spell
			haveSpellInfo := false
			if s.server != nil && s.server.Data != nil {
				si, found, spellErr := s.server.Data.Spell(spellOrAction)
				if spellErr != nil || !found {
					return
				}
				for i := range si.Effects {
					switch si.Effects[i].ImplicitTargetA {
					case 15, 16, 28:
						return
					}
				}
				if si.Attributes&spellAttributePassive != 0 || !s.petKnowsSpell(ctx, motion, spellOrAction) {
					return
				}
				spellInfo, haveSpellInfo = si, true
			}
			if !haveSpellInfo {
				s.sendPetActionBarTalkGrowl(petGUID, motion, targetGUID)
				if targetGUID != 0 && spellOrAction != 0 {
					castTimeStamp := uint32(time.Now().UnixMilli())
					spellTarget := protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnitWireMask, UnitGUID: targetGUID}
					goPkt := protocol.BuildSpellGo(petGUID, petGUID, 0, spellOrAction, spellCastFlagGo, castTimeStamp, []uint64{targetGUID}, nil, spellTarget)
					_ = s.write(uint16(protocol.OpcodeSMSG_SPELL_GO), goPkt, true)
					if s.server != nil {
						s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_SPELL_GO), goPkt, motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z, s)
					}
				}
				s.debug("pet cast spell action", "account", s.accountName, "pet", petGUID, "spell", spellOrAction, "target", targetGUID)
				break
			}
			// PetHandler.cpp:311-382: after the gates the arm casts for real
			// (new Spell(pet, spellInfo, TRIGGERED_NONE) + CheckPetCast +
			// prepare), not just the visual. CMSG_PET_ACTION carries no cast
			// count, so the failure packets use 0 (Spell::SendPetCastResult
			// writes the fresh Spell's m_cast_count).
			castTarget := protocol.SpellTargetData{UnitGUID: targetGUID}
			if targetGUID != 0 {
				castTarget.Flags = protocol.SpellTargetFlagUnitWireMask
			}
			// PetHandler.cpp:304-310: ahead of the cast the pet leaves its
			// stay/follow/return states and enters command-attack — the AI
			// resets the rest after AttackStart.
			var prevCommand uint8
			if s.server != nil {
				prevCommand = s.server.petCommandOnSpellCast(s.player.Map, s.player.InstanceID, petGUID)
			}
			if !s.checkPetCastGauntlet(ctx, motion, spellInfo, spellOrAction, castTarget, 0, false, true) {
				// PetHandler.cpp:380-382: the cast failure resets the
				// command-attack flag.
				if s.server != nil {
					s.server.restorePetCommand(s.player.Map, s.player.InstanceID, petGUID, prevCommand)
				}
				return
			}
			// PetHandler.cpp:337-349: the talk/growl fires on SPELL_CAST_OK,
			// ahead of prepare.
			s.sendPetActionBarTalkGrowl(petGUID, motion, targetGUID)
			// The UNIT_NOT_INFRONT auto-turn (PetHandler.cpp:320-336) has no Go
			// twin — the arm is dead in C++ itself: its trigger is
			// SPELL_FAILED_UNIT_NOT_INFRONT from CheckPetCast, whose only
			// emitter is the CheckRange facing arm (Spell.cpp:6559-6562),
			// gated on m_caster->GetTypeId() == TYPEID_PLAYER — a pet
			// (TYPEID_UNIT) caster can never produce it, so the turn never
			// runs. (The old "Go has no facing" rationale is stale: motions
			// carry Orientation and creatureSetInFront exists.) The failure-path
			// ResetCooldown (PetHandler.cpp:376-377, same arm at :837-838) needs
			// no twin: it runs only when !HasCooldown(spellid), and
			// SpellHistory::ResetCooldown(spellId, update) returns immediately
			// with no packet when the per-spell entry is absent
			// (SpellHistory.cpp:432-439) — the arm is dead code in C++, so
			// Go's omission is behaviorally exact.
			if !s.executePetSpellWithOptions(ctx, motion, spellInfo, 0, castTarget, false) {
				_ = s.write(uint16(protocol.OpcodeSMSG_PET_CAST_FAILED), buildCastFailed(0, spellOrAction, spellFailedBadTargets), true)
				// PetHandler.cpp:380-382: the cast failure resets the
				// command-attack flag.
				if s.server != nil {
					s.server.restorePetCommand(s.player.Map, s.player.InstanceID, petGUID, prevCommand)
				}
			} else if targetGUID != 0 && motion.TargetGUID != targetGUID && s.server != nil {
				// PetHandler.cpp:351-365: after SPELL_CAST_OK the pet
				// force-switches victim to the spell's unit target when it is
				// not friendly to the owner (possessed/vehicle pets excluded in
				// C++; Go's motion model has no such distinction).
				if !s.isFriendlyToTarget(targetGUID, s.server.findSessionByGUID(targetGUID)) {
					s.server.switchPetVictim(ctx, s.player.Map, s.player.InstanceID, petGUID, targetGUID)
				}
			}
			s.debug("pet cast spell action", "account", s.accountName, "pet", petGUID, "spell", spellOrAction, "target", targetGUID)
		}
	}
	for _, target := range s.petActionFanOutTargets(motion) {
		run(target, target.GUID)
	}
	return true
}

func (s *session) handlePetCancelAura(ctx context.Context, payload []byte) bool {
	if len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, _ := r.ReadU64()
	spellID, _ := r.ReadU32()
	// SpellHandler.cpp HandlePetCancelAuraOpcode:503-508: an unknown spell id
	// drops the packet silently (the SpellInfo lookup happens first); the
	// gate runs only with spell data present.
	if s.server != nil && s.server.Data != nil {
		if _, found, _ := s.server.Data.Spell(spellID); !found {
			return true
		}
	}
	// SpellHandler.cpp:510-526: the target must be the player's guardian pet
	// or charmed creature — Go used to delete from any GUID's pet_aura row.
	motion := s.controlledPetMotion(petGUID)
	if motion == nil {
		return true
	}
	// SpellHandler.cpp:528-532: a dead pet answers SMSG_PET_ACTION_FEEDBACK
	// with FEEDBACK_PET_DEAD (PetDefines.h:73, Unit.cpp:10452 — a single
	// uint8 to the owner) and the aura stays.
	if motion.Health == 0 {
		// SendPetActionFeedback routes to GetOwner(), not the charmer:
		// a dead charmed wild creature has no owner and stays silent.
		if owner := s.petOwnerSession(motion); owner != nil {
			feedback := protocol.NewBuffer(1)
			feedback.WriteU8(1) // FEEDBACK_PET_DEAD
			_ = owner.write(uint16(protocol.OpcodeSMSG_PET_ACTION_FEEDBACK), feedback.Bytes(), true)
		}
		return true
	}
	// SpellHandler.cpp:534: pet->RemoveOwnedAura(spell, EMPTY, 0,
	// AURA_REMOVE_BY_CANCEL) — the live aura leaves through the owned
	// removal funnel (Unit::RemoveOwnedAura, Unit.cpp:3703), not a raw
	// map delete: the funnel unregisters the single-target aura, fires
	// the OnRemove hook with AURA_REMOVE_BY_CANCEL, and runs the
	// linked/stat remove arms. The pet removes only auras it owns
	// (m_ownedAuras, caster == pet). An aura another unit cast on the
	// pet survives the cancel — restored pet_aura rows carry the true
	// casterGuid (loadPetAuras), so an owner-cast buff on the pet is
	// not pet-owned. A zero caster is the loadPetAuras NULL-caster
	// case, which maps to the pet itself.
	petNumber := s.petNumberForGUID(petGUID)
	if s.server != nil {
		key := creatureAuraKeyForMotion(motion)
		s.server.auraMu.Lock()
		owned := false
		if aura := s.server.activeCreatureAuras[key][spellID]; aura != nil {
			owned = aura.CasterGUID == 0 || aura.CasterGUID == petGUID
		}
		s.server.auraMu.Unlock()
		if owned {
			s.server.removeCreatureAuraWithMode(key, spellID, auraRemoveByCancel)
		}
		if owned && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "DELETE FROM pet_aura WHERE guid = ? AND spell = ?", petNumber, spellID)
		}
	}
	s.debug("pet cancel aura", "account", s.accountName, "pet", petNumber, "spell", spellID)
	return true
}

// petActionBarCastFailedOpcode picks the failure packet for a pet-cast
// gauntlet failure. PetHandler.cpp:373-382 sends SMSG_CAST_FAILED
// (Spell::SendCastResult) instead of SMSG_PET_CAST_FAILED when the
// action-bar caster is possessed or a vehicle, and SMSG_PET_CAST_FAILED
// otherwise; the cast-spell path (PetHandler.cpp:824) always sends
// SMSG_PET_CAST_FAILED, so the choice applies only on the action-bar arm.
// Possessed mirrors Unit::isPossessed (Unit.h:1191, UNIT_STATE_POSSESSED,
// kept in sync with motion.Possessed at charm apply/clear); vehicle mirrors
// Unit::IsVehicle (Unit.h:842, UNIT_MASK_VEHICLE) via the creature's
// vehicle kit.
func (s *session) petActionBarCastFailedOpcode(motion *creatureMotion, actionBar bool) uint16 {
	if !actionBar || s == nil || s.server == nil || motion == nil {
		return uint16(protocol.OpcodeSMSG_PET_CAST_FAILED)
	}
	if motion.Possessed || motion.UnitFlags&unitFlagPossessed != 0 || s.server.getVehicleKit(motion.Map, motion.InstanceID, motion.GUID) != nil {
		return uint16(protocol.OpcodeSMSG_CAST_FAILED)
	}
	return uint16(protocol.OpcodeSMSG_PET_CAST_FAILED)
}

// checkPetCastGauntlet runs the Spell::CheckPetCast (Spell.cpp:6219-6254) +
// CheckCast(true) tail (Spell.cpp:6254) gauntlet shared by the client
// cast-spell path (HandlePetCastSpellOpcode, PetHandler.cpp:775-797) and the
// pet action-bar spell arm (PetHandler.cpp:273-382). Each failing arm sends
// SMSG_PET_CAST_FAILED to the owner (Spell::SendPetCastResult,
// Spell.cpp:SendPetCastResult) and the helper returns false, except on the
// action-bar arm for a possessed or vehicle caster, which sends
// SMSG_CAST_FAILED instead (PetHandler.cpp:373-382); a true return
// means the cast may proceed to executePetSpellWithOptions
// (Spell::prepare/_cast). The cast-spell path resolves the target first
// (self-cast spells, then the owner's selection); the action-bar arm passes
// the packet's guid2 only (C++: unit_target =
// ObjectAccessor::GetUnit(guid2), possibly null) with no selection
// fallback.
// deathGate enables the CheckCast death arm: the CMSG_PET_CAST_SPELL path
// resolves the motion in any state and a dead pet reports
// SPELL_FAILED_CASTER_DEAD from the tail's head (Spell.cpp:5177-5179); the
// action-bar path keeps its pre-filtered motion and its documented dead-pet
// behavior, so the arm stays off there.
func (s *session) checkPetCastGauntlet(ctx context.Context, motion *creatureMotion, spell wotlk.Spell, spellID uint32, target protocol.SpellTargetData, castCount uint8, deathGate bool, actionBar bool) bool {
	// Spell::CheckPetCast UNIT_STATE_CASTING arm (Spell.cpp:6219-6220):
	// a pet mid-cast fails SPELL_FAILED_SPELL_IN_PROGRESS. C++ order
	// puts it ahead of the dead-owner arm (6222-6225) below, so it sits
	// at the top here; the channel half is the backstop's
	// creatureChannelLive gate, the cast-time half the CastingUntil
	// stamp the L8 deferral sets.
	if time.Now().Before(motion.CastingUntil) {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedSpellInProgress), true)
		return false
	}
	// Spell::CheckPetCast (Spell.cpp:6222-6225): a dead owner fails
	// SPELL_FAILED_CASTER_DEAD unless the owner IsGhouled() — Unit::IsGhouled
	// (Unit.cpp:8896-8898) is HasAura(SPELL_DK_RAISE_ALLY 46619, Player.h:880),
	// and the aura survives death via SPELL_ATTR3_DEATH_PERSISTENT
	// (death.go spellDeathPersistent keep), so a ghouled DK commands the
	// ghoul while dead; playerHasAuraSpell is the death-context HasAura
	// twin (death.go:2281).
	if s.isDeadOrGhost() && !s.playerHasAuraSpell(spellRaiseAlly) {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedCasterDead), true)
		return false
	}
	// Spell::CheckPetCast (Spell.cpp:6230-6235): a spell that needs an explicit
	// unit target fails SPELL_FAILED_BAD_IMPLICIT_TARGETS when none was
	// provided (Spell.cpp:6227-6228's m_targets unit-target copy is already
	// covered by the resolution above; the m_targets.SetUnitTarget(target) half
	// is structural — target.UnitGUID carries the resolved target onward).
	if spellNeedsExplicitUnitTarget(spell) && target.UnitGUID == 0 {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedBadImplicitTargets), true)
		return false
	}
	// Spell::CheckPetCast (Spell.cpp:6237-6247): power precedes cooldown, and
	// both precede the CheckCast(true) tail (Spell.cpp:6254) — a cast that
	// fails power and range together reports the power failure, like C++.
	if !s.checkPetSpellPower(motion, spell, castCount, actionBar) {
		return false
	}
	now := time.Now()
	categoryID := spell.Category
	s.server.motionMu.Lock()
	prunePetSpellCooldowns(motion, now)
	spellCooldownEnd := motion.SpellCooldowns[spellID]
	categoryEnd := time.Time{}
	if categoryID != 0 {
		categoryEnd = motion.SpellCategoryCooldowns[categoryID]
	}
	s.server.motionMu.Unlock()
	if !spellCooldownEnd.IsZero() && !spellCooldownEnd.Before(now) {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedNotReady), true)
		return false
	}
	if !categoryEnd.IsZero() && !categoryEnd.Before(now) {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedNotReady), true)
		return false
	}
	// Spell::CheckPetCast GCD arm (Spell.cpp:6249-6252): a pet or charmed
	// creature — both carry CharmInfo in C++ (Pet.cpp:246, Charm()), and
	// both reach this handler via petMotionForCast — fails
	// SPELL_FAILED_NOT_READY while its global cooldown, keyed by the
	// spell's StartRecoveryCategory, is active. Unlike the CheckCast GCD
	// gate (5227) and TriggerGlobalCooldown (3196), this arm has no
	// TRIGGERED_IGNORE_GCD exemption: the triggered from-client aura leg
	// (PetHandler.cpp:791-796) still passes through CheckPetCast. C++
	// relative order: power, then IsReady (bridged above), then this arm,
	// then CheckCast(true).
	if spell.StartRecoveryCategory > 0 && s.server.petGlobalCooldownActive(motion, spell, now) {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedNotReady), true)
		return false
	}
	// Spell::CheckCast (Spell.cpp:5177-5179): the death-state arm opens
	// CheckCast, ahead of every tail leg — a caster that is dead when the
	// tail runs fails SPELL_FAILED_CASTER_DEAD unless the spell is
	// passive or castable while dead (the twin's exemptions, boss_ai.go).
	// The triggered leg here is the periodic-trigger-from-client aura leg
	// (PetHandler.cpp:791-796), i.e. triggered-by-aura, so C++'s
	// triggered non-aura exemption does not apply to it.
	if deathGate && motion.Health == 0 && spell.Attributes&spellAttr0Passive == 0 && spell.Attributes&spellAttr0CastableWhileDead == 0 {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedCasterDead), true)
		return false
	}
	// CheckCast(true) tail (Spell.cpp:6254), modeled subset in C++ relative
	// order (CheckTarget legs ahead of CheckRange). The rest of the gauntlet
	// is out of scope: the pet path runs no CheckCast.
	// SpellInfo::CheckExplicitTarget faction arms (SpellInfo.cpp:1793-1811):
	// the enemy/ally/party/raid/minipet/passenger verdict on the explicit
	// unit target fails SPELL_FAILED_BAD_TARGETS. C++ relative order:
	// CheckExplicitTarget (5365) runs ahead of the CheckTarget legs below
	// (5372); the backstop in executePetSpellWithOptions re-checks this for
	// AI and triggered casts, which fizzle silently.
	if target.UnitGUID != 0 && s.server != nil && !s.server.checkCreatureExplicitTargetFaction(motion, s, spell, target.UnitGUID) {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
		return false
	}
	// SpellInfo::CheckTarget GM/invisibility leg (SpellInfo.cpp:1736-1743):
	// a GM-mode or GM-invisible player target fails with
	// SPELL_FAILED_BM_OR_INVISGOD, firing only for non-positive spells
	// (GetAffectingPlayer() || !IsPositive()). GetAffectingPlayer
	// (Object.cpp:2235) is the charmer-or-owner chain's player; the
	// client path's petMotionForCast gate guarantees a player GUID leg,
	// so the gate fires for harmful and helpful casts alike here, like
	// C++; self-targets are exempt (unitTarget != caster).
	if target.UnitGUID != 0 && target.UnitGUID != motion.GUID && (s.server.creatureAffectingPlayerSession(motion) != nil || !spellIsPositive(spell)) && s.server != nil && s.server.gmAttackTargetBlocked(target.UnitGUID) {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedBmOrInvisGod), true)
		return false
	}
	// SpellInfo::CheckTarget (SpellInfo.cpp:1636-1638):
	// SPELL_ATTR1_CANT_TARGET_SELF with caster == target fails
	// SPELL_FAILED_BAD_TARGETS. (The old isHarmfulSpell proxy is dropped:
	// C++ keys on the attribute, not harmfulness.)
	if spell.AttributesEx&spellAttr1CantTargetSelf != 0 && target.UnitGUID == motion.GUID {
		_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
		return false
	}
	if target.UnitGUID != 0 && target.UnitGUID != motion.GUID {
		targetState, targetFound := s.getCombatTarget(ctx, target.UnitGUID)
		if !targetFound || targetState.Map != motion.Map {
			_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
			return false
		}
		if spell.RangeIndex > 0 {
			if rangeInfo, rangeFound, rangeErr := s.server.Data.SpellRange(spell.RangeIndex); rangeErr == nil && rangeFound && rangeInfo.MaxHostile > 0 {
				if distance3D(motion.X, motion.Y, motion.Z, targetState.X, targetState.Y, targetState.Z) > float64(rangeInfo.MaxHostile)+5 {
					_ = s.write(s.petActionBarCastFailedOpcode(motion, actionBar), buildCastFailed(castCount, spellID, 97), true)
					return false
				}
			}
		}
	}
	return true
}

func (s *session) handlePetCastSpell(ctx context.Context, payload []byte) bool {
	if len(payload) < 13 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	castCount, err := r.ReadU8()
	if err != nil {
		return true
	}
	spellID, err := r.ReadU32()
	if err != nil {
		return true
	}
	castFlags, _ := r.ReadU8()
	target, targetErr := protocol.ReadSpellTargetData(r)
	if targetErr != nil {
		return true
	}
	// SpellCastTargets::Read (Spell.cpp:159-161) + Update (Spell.cpp:483-491):
	// a packet dest with a transport GUID carries transport-relative
	// offsets, not world coordinates. Resolve to the transport's current
	// position now (the Read→Update pass) and keep the offset on the
	// target for the UpdatePointers re-relocation twin at delayed
	// arrival. Player-twin shape, spells.go:2390.
	if target.Destination.Transport != 0 {
		target.DestTransportGUID = target.Destination.Transport
		target.DestTransportOffset = [3]float32{target.Destination.X, target.Destination.Y, target.Destination.Z}
		target.Destination = s.server.relocateSpellDestFromTransport(target.Destination)
	}
	// Source twin of the dest block above (Spell.cpp:140-146 + Update,
	// Spell.cpp:480-491): a packet src with a transport GUID carries
	// transport-relative offsets. Resolve now and keep the offset for
	// the UpdatePointers re-relocation twin at delayed arrival; the pet
	// traj seed (petDestTrajOptions) reads Source as world coords.
	if target.Source.Transport != 0 {
		target.SrcTransportGUID = target.Source.Transport
		target.SrcTransportOffset = [3]float32{target.Source.X, target.Source.Y, target.Source.Z}
		target.Source = s.server.relocateSpellSrcFromTransport(target.Source)
	}
	if castFlags&0x02 != 0 {
		// HandleClientCastFlags (SpellHandler.cpp:50-72, via
		// PetHandler.cpp:775-778): elevation/speed feed
		// SelectImplicitTrajTargets (Spell.cpp:1626); the optional embedded
		// movement block routes through HandleMovementOpcodes so the
		// position update is not lost.
		if target.TrajElevation, err = r.ReadF32(); err != nil {
			return true
		}
		if target.TrajSpeed, err = r.ReadF32(); err != nil {
			return true
		}
		var hasMovementData uint8
		if hasMovementData, err = r.ReadU8(); err != nil {
			return true
		}
		if hasMovementData != 0 {
			var moveOpcode uint32
			if moveOpcode, err = r.ReadU32(); err != nil {
				return true
			}
			var movePayload []byte
			if movePayload, err = r.Read(r.Remaining()); err != nil {
				return true
			}
			if !s.handleMovement(ctx, moveOpcode, movePayload) {
				return false
			}
		}
	}
	if spellID == 0 || s.server == nil || s.server.Data == nil || s.player == nil {
		return true
	}
	// PetHandler.cpp:775-797: the alive gate is off here — a dead pet
	// runs through the Spell and fails at CheckCast's death arm (the
	// gauntlet's deathGate leg below), answering SMSG_PET_CAST_FAILED like
	// C++ instead of a silent drop.
	motion, ok := s.petMotionForCastAnyState(petGUID)
	if !ok {
		return true
	}
	spell, found, spellErr := s.server.Data.Spell(spellID)
	petKnows := s.petKnowsSpell(ctx, motion, spellID)
	// HandlePetCastSpellOpcode (PetHandler.cpp:791-796): an unlearned pet
	// spell is allowed when the pet carries a
	// SPELL_AURA_PERIODIC_TRIGGER_SPELL_FROM_CLIENT (48) aura whose effect
	// triggers it; the cast is fully triggered (TRIGGERED_FULL_MASK,
	// SpellDefines.h:153), which executePetSpellWithOptions carries.
	triggered := false
	if !petKnows && s.server != nil {
		petKey := creatureAuraKey{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: petGUID}
		s.server.auraMu.Lock()
		triggered = auraMapHasTriggerSpell(s, s.server.activeCreatureAuras[petKey], spellID)
		s.server.auraMu.Unlock()
	}
	// HandlePetCastSpellOpcode (PetHandler.cpp:775-797): an unknown spell id,
	// a passive spell, or an unlearned non-triggered spell ends the handler
	// SILENTLY — C++ logs (unknown id) and returns without any packet, so no
	// SMSG_PET_CAST_FAILED is sent on these three arms.
	if spellErr != nil || !found {
		s.debug("pet cast spell", "account", s.accountName, "pet", petGUID, "spell", spellID, "reason", "unknown spell")
		return true
	}
	if spell.Attributes&spellAttributePassive != 0 {
		return true
	}
	if !petKnows && !triggered {
		return true
	}
	// Spell::CheckPetCast (Spell.cpp:6219-6220): the UNIT_STATE_CASTING arm's
	// cast-time half is the CastingUntil stamp the L8 deferral sets in
	// executePetSpellWithOptions — a command issued mid-cast fizzles in
	// the gauntlet (SPELL_FAILED_SPELL_IN_PROGRESS) and in the backstop;
	// its channel half is gated in the backstop (creatureChannelLive), so
	// a command issued mid-channel fizzles there; the
	// TRIGGERED_IGNORE_CAST_IN_PROGRESS wrapper is vacuous here (this path
	// never carries triggered flags).
	// Dead-owner arm (Spell.cpp:6222-6225): the owner on this path is always
	// the session player (petMotionForCast requires OwnerGUID/CharmerGUID ==
	// playerGUID); the IsGhouled() exemption rides checkPetCastGauntlet
	// (playerHasAuraSpell(spellRaiseAlly 46619)).
	// SpellCastTargets::Read no-packet-src seed (Spell.cpp:147-155)
	// with the pet as caster: for a traj spell whose explicit mask
	// needs no SOURCE_LOCATION, m_src seeds at packet-read time and
	// RemoveSrc (Spell.cpp:388-391) clears only the flag, so the traj
	// arm (Spell.cpp:1635) reads the seed — the pet position, or the
	// SpellDestination default (0,0,0) when GetTransGUID is set (Read
	// seeds only GUID+offset on that branch and Update skips it while
	// HasSrc is clear), bug-compatible like the player twin
	// readSeedSrcPosition (spells.go). The pet path has no ReadSrc
	// consumer: petDestTrajOptions (pet_combat.go) reads Source under
	// the flag, so the seed rides both, and finalize clears the flag
	// for the START/GO packets (no explicit src need). No
	// SrcTransportGUID stamp: the delayed-arrival re-derivation must
	// not relocate a src C++ leaves at the seed. A packet src already
	// froze Source above; an explicit-src-need spell takes the
	// InitExplicit SetSrc leg instead and is not stamped here.
	if spellHasTrajTarget(spell) && !spellExplicitSourceLocationNeeded(spell) &&
		target.Flags&protocol.SpellTargetFlagSourceLocation == 0 {
		seed := protocol.SpellTargetLocation{X: motion.X, Y: motion.Y, Z: motion.Z}
		if creatureTransGUID(motion) != 0 {
			seed = protocol.SpellTargetLocation{}
		}
		target.Source = seed
		target.Flags |= protocol.SpellTargetFlagSourceLocation
		target.HasReadSrc = true
		target.ReadSrc = seed
	}
	if target.UnitGUID == 0 {
		if isSelfCastOnly(spell) {
			target.UnitGUID = motion.GUID
			target.Flags |= protocol.SpellTargetFlagUnit
		} else if s.selection != 0 {
			target.UnitGUID = s.selection
			target.Flags |= protocol.SpellTargetFlagUnit
		}
	}
	if !s.checkPetCastGauntlet(ctx, motion, spell, spellID, target, castCount, true, false) {
		return true
	}
	// Reference: PetHandler.cpp:808-822 — the talk/growl arm runs on
	// CheckPetCast == SPELL_CAST_OK, before spell->prepare, regardless
	// of the prepare outcome: a summon pet (IsPet && SUMMON_PET) plays
	// SMSG_PET_ACTION_SOUND with PET_TALK_SPECIAL_SPELL 10% of the time;
	// every other cast answers the growl. Unlike the action-bar spell
	// arm there is no self-target exclusion here. Both are owner-only
	// (Unit.cpp:10463-10486).
	// PetHandler.cpp:812-818 gates the whole talk/growl arm on
	// caster->ToPet(): a guardian (OwnerGUID set, no pet row) casting
	// via CMSG_PET_CAST_SPELL is silent.
	if owner := s.petOwnerSession(motion); owner != nil && motionIsPet(motion) {
		if motion.PetType == petTypeSummon && rand.Intn(101) < 10 {
			talkBuf := protocol.NewBuffer(12)
			talkBuf.WriteU64(petGUID)
			talkBuf.WriteU32(petTalkSpecialSpell)
			_ = owner.write(uint16(protocol.OpcodeSMSG_PET_ACTION_SOUND), talkBuf.Bytes(), true)
		} else {
			reactionBuf := protocol.NewBuffer(12)
			reactionBuf.WriteU64(petGUID)
			reactionBuf.WriteU32(aiReactionHostile)
			_ = owner.write(uint16(protocol.OpcodeSMSG_AI_REACTION), reactionBuf.Bytes(), true)
		}
	}
	if !s.executePetSpellWithOptions(ctx, motion, spell, castCount, target, triggered) {
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_CAST_FAILED), buildCastFailed(castCount, spellID, spellFailedBadTargets), true)
	}
	s.debug("pet cast spell", "account", s.accountName, "pet", petGUID, "spell", spellID, "castCount", castCount)
	return true
}

func (s *session) petMotionForCast(petGUID uint64) (*creatureMotion, bool) {
	return s.petMotionForCastWithAlive(petGUID, true)
}

// petMotionForCastAnyState is petMotionForCast without the alive gate: the
// CMSG_PET_CAST_SPELL path runs a dead pet through the Spell and fails at
// Spell::CheckCast's death arm (Spell.cpp:5177-5179) with
// SPELL_FAILED_CASTER_DEAD, so resolving the motion only when alive would
// swallow the SMSG_PET_CAST_FAILED the client gets in C++.
func (s *session) petMotionForCastAnyState(petGUID uint64) (*creatureMotion, bool) {
	return s.petMotionForCastWithAlive(petGUID, false)
}

func (s *session) petMotionForCastWithAlive(petGUID uint64, alive bool) (*creatureMotion, bool) {
	if s == nil || s.server == nil || petGUID == 0 {
		return nil, false
	}
	s.server.motionMu.Lock()
	defer s.server.motionMu.Unlock()
	motion := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID)
	if motion == nil || (alive && motion.Health == 0) || (motion.OwnerGUID != s.playerGUID && motion.CharmerGUID != s.playerGUID) {
		return nil, false
	}
	return motion, true
}

func (s *session) petKnowsSpell(ctx context.Context, motion *creatureMotion, spellID uint32) bool {
	if motion == nil {
		return false
	}
	for _, known := range motion.Spells {
		if known == spellID {
			return true
		}
	}
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.player == nil || s.player.PetNumber == 0 {
		return false
	}
	var found int64
	err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT 1 FROM pet_spell WHERE guid = ? AND spell = ? LIMIT 1", s.player.PetNumber, spellID).Scan(&found)
	return err == nil && found != 0
}

// maxPetTalentRank mirrors MAX_PET_TALENT_RANK (DBCEnums.h:433): a requested
// pet talent rank must sit below 3 — Player::LearnPetTalent (Player.cpp:25578)
// rejects rank >= 3, where Go previously accepted ranks 3-4.
// maxPetTalentScanRanks mirrors MAX_TALENT_RANK (DBCEnums.h:432): the
// SpellRank scan width when finding the pet's current max rank of a talent
// (Player.cpp:25610). Kept separate from skills.go's typed maxTalentRank.
const maxPetTalentRank = 3
const maxPetTalentScanRanks = 5

// petMaxTalentPointsForLevel mirrors Pet::GetMaxTalentPointsForLevel
// (Pet.cpp:1781-1787): level >= 20 gives (level-16)/4 plus the owner's
// SPELL_AURA_MOD_PET_TALENT_POINTS total (GetTotalAuraModifier, summed over
// the owner's auras); a negative total floors the result at 0, matching the
// free-points clamp in Pet::addSpell/removeSpell.
func (s *session) petMaxTalentPointsForLevel(level uint32) uint32 {
	var base int32
	if level >= 20 {
		base = int32((level - 16) / 4)
	}
	var bonus int32
	if s != nil {
		bonus = s.totalAuraModifier(spellAuraModPetTalentPoints)
	}
	if total := base + bonus; total > 0 {
		return uint32(total)
	}
	return 0
}

// petFreeTalentPoints mirrors Pet::GetFreeTalentPoints (Pet.h:137): the
// UNIT_FIELD_BYTES_1 pet-talents byte. A GM-set override reads back
// verbatim; otherwise the count is derived exactly as C++ maintains
// m_usedTalentCount — petMaxTalentPointsForLevel minus the
// TalentSpellCost sum over the live motion's known spells, floored at 0.
func (s *session) petFreeTalentPoints(motion *creatureMotion) uint32 {
	if motion != nil && motion.PetFreeTalentPointsOverrideSet {
		return motion.PetFreeTalentPointsOverride
	}
	if motion == nil || s == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	maxPoints := s.petMaxTalentPointsForLevel(motion.Level)
	var usedPoints uint32
	for _, sp := range motion.Spells {
		if cost, costErr := s.server.Data.TalentSpellCost(sp); costErr == nil {
			usedPoints += cost
		}
	}
	if maxPoints > usedPoints {
		return maxPoints - usedPoints
	}
	return 0
}

// learnPetTalent mirrors Player::LearnPetTalent (Player.cpp:25563-25702),
// shared by CMSG_PET_LEARN_TALENT and CMSG_LEARN_PREVIEW_TALENTS_PET. The
// pet GUID must resolve to the session's live pet and the talent must
// exist. The requested rank must sit strictly above the best rank of that
// talent the pet already knows (C++: curtalent_maxrank >= talentRank+1 is a
// silent no-op), which also blocks rank downgrades; all lower known ranks
// are unlearned like Pet::learnSpell's rank-chain arm, and the learned
// spell is added to the live motion's spell list so later HasSpell checks
// see it. The prereq-talent and tier spent-points gates below mirror
// Player.cpp:25627-25673. The free-talent-point gate, the family
// PetTalentType gate and the tab PetTalentMask gate (Player.cpp:25573-25606,
// 25622-25624) are ported below, as is the owner-aura bonus in
// Pet::GetMaxTalentPointsForLevel (SPELL_AURA_MOD_PET_TALENT_POINTS), via
// petMaxTalentPointsForLevel; sendTalentsInfo shares the same helper.
func (s *session) learnPetTalent(ctx context.Context, petNumber uint32, petGUID uint64, talentID uint32, talentRank uint32) bool {
	if petNumber == 0 || talentRank >= maxPetTalentRank || s == nil || s.server == nil ||
		s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.Data == nil {
		return false
	}
	tEntry, ok, err := s.server.Data.Talent(talentID)
	if err != nil || !ok {
		return false
	}
	motion := s.controlledPetMotion(petGUID)
	if motion == nil {
		return false
	}
	// Player.cpp:25589-25606: the talent tab must exist, the pet's creature
	// family (creature_template.family) must resolve to a CreatureFamily row
	// with a non-negative PetTalentType, and the family's tree bit must sit
	// in the tab's PetTalentMask — otherwise the learn is a silent no-op
	// (this is the anti-cheat gate against learning another family's tree).
	tabEntry, tabOK, tabErr := s.server.Data.TalentTab(tEntry.TabID)
	if tabErr != nil || !tabOK {
		return false
	}
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var family int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(family, 0) FROM creature_template WHERE entry = ?", motion.Entry).Scan(&family); err != nil || family <= 0 {
		return false
	}
	petTalentType, famOK, famErr := s.server.Data.CreatureFamilyPetTalentType(uint32(family))
	if famErr != nil || !famOK || petTalentType < 0 {
		return false
	}
	if (uint32(1)<<uint32(petTalentType))&tabEntry.PetTalentMask == 0 {
		return false
	}
	known := [maxPetTalentScanRanks]bool{}
	for i := 0; i < maxPetTalentScanRanks; i++ {
		if tEntry.SpellRank[i] == 0 {
			continue
		}
		for _, sp := range motion.Spells {
			if sp == tEntry.SpellRank[i] {
				known[i] = true
				break
			}
		}
	}
	curMax := -1
	for i := maxPetTalentScanRanks - 1; i >= 0; i-- {
		if known[i] {
			curMax = i
			break
		}
	}
	if int(talentRank) <= curMax {
		return false
	}
	// Player.cpp:25573-25579 + 25622-25624: learning needs free points
	// (Pet::GetFreeTalentPoints, the UNIT_FIELD_BYTES_1 pet-talents byte set
	// by Pet::InitTalentForLevel / addSpell / removeSpell) covering the
	// incremental cost talentRank-curtalent_maxrank+1, where
	// curtalent_maxrank is curMax+1 (0 when nothing is known) — so the
	// needed points are talentRank-curMax in Go's -1-based curMax. The free
	// count is the live byte — a GM-set override reads back verbatim,
	// otherwise the derived max-minus-used count (petFreeTalentPoints).
	// Previously this gate was absent entirely, so a pet could learn past
	// its point cap.
	freePoints := s.petFreeTalentPoints(motion)
	if freePoints < uint32(int(talentRank)-curMax) {
		return false
	}
	// Player.cpp:25627-25641: a talent with PrereqTalent learns only when the
	// pet knows some rank of the dependency at or above PrereqRank.
	if tEntry.PrereqTalent > 0 {
		if dep, depOK, depErr := s.server.Data.Talent(tEntry.PrereqTalent); depErr == nil && depOK {
			hasEnoughRank := false
			for rank := int(tEntry.PrereqRank); rank < maxPetTalentScanRanks && !hasEnoughRank; rank++ {
				if dep.SpellRank[rank] == 0 {
					continue
				}
				for _, sp := range motion.Spells {
					if sp == dep.SpellRank[rank] {
						hasEnoughRank = true
						break
					}
				}
			}
			if !hasEnoughRank {
				return false
			}
		}
	}
	// Player.cpp:25644-25673: talents past the first tier need
	// TierID*MAX_PET_TALENT_RANK points spent in the same tab (rank+1 per
	// known rank of each same-tab talent).
	if tEntry.TierID > 0 {
		var spentPoints uint32
		if tabTalents, tabErr := s.server.Data.TalentsByTab(tEntry.TabID); tabErr == nil {
			for _, tmp := range tabTalents {
				for rank := 0; rank < maxPetTalentScanRanks; rank++ {
					if tmp.SpellRank[rank] == 0 {
						continue
					}
					for _, sp := range motion.Spells {
						if sp == tmp.SpellRank[rank] {
							spentPoints += uint32(rank + 1)
							break
						}
					}
				}
			}
		}
		if spentPoints < tEntry.TierID*maxPetTalentRank {
			return false
		}
	}
	spellID := tEntry.SpellRank[talentRank]
	if spellID == 0 {
		s.debug("pet learn talent missing spell", "account", s.accountName, "talent", talentID, "rank", talentRank)
		return false
	}
	for _, sp := range motion.Spells {
		if sp == spellID {
			return false
		}
	}
	cdb := s.server.CharactersStore.DB
	// Pet::addSpell's talent arm (Pet.cpp) displaces the other known ranks of
	// the talent via removeSpell — silent, no SMSG_PET_UNLEARNED_SPELL (that
	// packet only goes out from Pet::unlearnSpell, never called here).
	var unlearned []uint32
	for i := 0; i < int(talentRank); i++ {
		if !known[i] {
			continue
		}
		oldSpell := tEntry.SpellRank[i]
		_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_spell WHERE guid = ? AND spell = ?", petNumber, oldSpell)
		unlearned = append(unlearned, oldSpell)
	}
	_, _ = cdb.ExecContext(ctx, "INSERT OR REPLACE INTO pet_spell (guid, spell, active) VALUES (?, ?, ?)", petNumber, spellID, s.petLearnActiveState(spellID))
	s.server.motionMu.Lock()
	for _, oldSpell := range unlearned {
		for j, sp := range motion.Spells {
			if sp == oldSpell {
				motion.Spells = append(motion.Spells[:j], motion.Spells[j+1:]...)
				break
			}
		}
	}
	motion.Spells = append(motion.Spells, spellID)
	// Pet::addSpell recomputes the free-points byte from the new used
	// count, so a GM-set override drops and the derived count reads back.
	motion.PetFreeTalentPointsOverrideSet = false
	s.server.motionMu.Unlock()
	learnedBuf := protocol.NewBuffer(4)
	learnedBuf.WriteU32(spellID)
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_LEARNED_SPELL), learnedBuf.Bytes(), true)
	return true
}

func (s *session) handlePetLearnTalent(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 16 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, _ := r.ReadU64()
	talentID, _ := r.ReadU32()
	rank, _ := r.ReadU32()
	petNumber := s.petNumberForGUID(petGUID)
	learned := s.learnPetTalent(ctx, petNumber, petGUID, talentID, rank)
	// PetHandler.cpp:852-861: SendTalentsInfoData(true) runs even when the
	// learn was a silent no-op. PetSpellInitialize (Pet::learnSpell) fires
	// only when the spell was actually added.
	s.sendTalentsInfo(true)
	if learned {
		s.sendPetSpells(ctx, petNumber, 0, 1)
	}
	s.debug("pet learn talent", "account", s.accountName, "pet", petNumber, "talent", talentID, "rank", rank)
	return true
}

func (s *session) handlePetNameQuery(ctx context.Context, payload []byte) bool {
	// HandleQueryPetName (PetHandler.cpp:393-404) reads the pet number then the
	// pet GUID with `recvData >> petguid` — a raw 8-byte read, not packed.
	if len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	petNumber, err := r.ReadU32()
	if err != nil {
		return true
	}
	petGUID, err := r.ReadU64()
	if err != nil {
		return true
	}

	buf := protocol.NewBuffer(64)
	buf.WriteU32(petNumber)
	// PetHandler.cpp:404-418 SendQueryPetNameResponse: the GUID must resolve
	// to a live creature/pet/vehicle via ObjectAccessor; the session's active
	// pet is the only resolvable analog in this engine. An unresolvable GUID
	// writes the empty response: uint32(0) timestamp slot, uint8(0) declined.
	if resolved := s.petNumberForGUID(petGUID); resolved != 0 && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB
		var petName string
		var saveTime uint32
		if err := cdb.QueryRowContext(ctx,
			"SELECT name, savetime FROM character_pet WHERE id = ? AND owner = ? LIMIT 1", resolved, s.playerGUID).Scan(&petName, &saveTime); err == nil {
			buf.WriteCString(petName)
			buf.WriteU32(saveTime) // pet name timestamp
			// PetHandler.cpp:424-430: uint8(1) plus the 5 declined names when
			// the pet carries declined names, else uint8(0).
			var declined [5]string
			if err := cdb.QueryRowContext(ctx,
				"SELECT genitive, dative, accusative, instrumental, prepositional FROM character_pet_declinedname WHERE owner = ? AND id = ? LIMIT 1",
				s.playerGUID, resolved).Scan(&declined[0], &declined[1], &declined[2], &declined[3], &declined[4]); err == nil {
				buf.WriteU8(1)
				for _, d := range declined {
					buf.WriteCString(d)
				}
			} else {
				buf.WriteU8(0)
			}
			_ = s.write(uint16(protocol.OpcodeSMSG_PET_NAME_QUERY_RESPONSE), buf.Bytes(), true)
			return true
		}
	}
	buf.WriteU8(0)
	buf.WriteU32(0)
	buf.WriteU8(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_NAME_QUERY_RESPONSE), buf.Bytes(), true)
	return true
}

// handlePetRename processes CMSG_PET_RENAME (0x177).
// Reference: WorldSession::HandlePetRenameOpcode (PetHandler.cpp:284).
func (s *session) handlePetRename(ctx context.Context, payload []byte) bool {
	if len(payload) < 9 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, _ := r.ReadU64()
	newName, _ := r.ReadCString()
	// PetHandler.cpp:594-596: isdeclined byte, then 5 declined-name strings.
	isDeclined, _ := r.ReadU8()
	var declined [5]string
	if isDeclined != 0 {
		for i := range declined {
			declined[i], _ = r.ReadCString()
		}
	}
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB
		petNumber := s.petNumberForGUID(petGUID)
		// PetHandler.cpp:591-596: only hunter pets can be renamed; the GUID
		// must resolve to the player's own pet (petNumberForGUID already
		// requires the active-pet GUID match) and the owner column must match.
		var petType, renamed int64
		_ = cdb.QueryRowContext(ctx, "SELECT PetType, renamed FROM character_pet WHERE id = ? AND owner = ?", petNumber, s.playerGUID).Scan(&petType, &renamed)
		if petNumber == 0 || petType != 1 {
			return true
		}
		// PetHandler.cpp:601 UNIT_CAN_BE_RENAMED gate: freshly tamed pets
		// carry the flag implicitly until first renamed (Pet.cpp:267/841,
		// persisted via the character_pet.renamed column); re-renames need
		// the flag from SPELL_EFFECT_ALLOW_RENAME_PET (159,
		// handleEffectAllowRenamePet).
		if renamed != 0 && !s.petRenameAllowed[petGUID] {
			return true
		}
		// PetHandler.cpp:599-603: the name goes through ObjectMgr::CheckPetName
		// (utf8 validity, MAX_PET_NAME=12, MinPetName=2 config default) plus the
		// reserved-name list; failures answer SMSG_PET_NAME_INVALID.
		if reason := s.checkPetName(ctx, newName); reason != petNameSuccess {
			s.sendPetNameInvalid(reason, newName, nil)
			return true
		}
		// PetHandler.cpp:628-645 + 649-672: the declined forms validate
		// before the transaction runs — a mismatch answers
		// SMSG_PET_NAME_INVALID with PET_NAME_DECLENSION_DOESNT_MATCH_BASE_NAME
		// (16) and the five declined strings, and the new name is never
		// committed (Go used to UPDATE the row first, so a rejected rename
		// stuck in the DB).
		if isDeclined != 0 && !checkPetDeclinedNames(newName, declined) {
			s.sendPetNameInvalid(petNameDeclension, newName, &declined)
			return true
		}
		now := time.Now().Unix()
		_, _ = cdb.ExecContext(ctx,
			"UPDATE character_pet SET name = ?, renamed = 1, savetime = ? WHERE id = ? AND owner = ?",
			newName, now, petNumber, s.playerGUID)
		// PetHandler.cpp:624 removes the flag after a successful rename.
		delete(s.petRenameAllowed, petGUID)
		// PetHandler.cpp:672: the rename refreshes UNIT_FIELD_PET_NAME_TIMESTAMP
		// on the live pet — the client re-queries the pet name when the field
		// changes. Go builds the pet update block once at spawn, so push the
		// field explicitly with the same timestamp the name-query response
		// carries (savetime).
		if s.server != nil {
			s.server.broadcastCreatureValuesUpdateInInstance(s.player.Map, s.player.InstanceID, petGUID, map[int]uint32{unitFieldPetNameTimestamp: uint32(now)})
		}
		// PetHandler.cpp:649-662: declined names persist in
		// character_pet_declinedname (id, owner, genitive..prepositional).
		if isDeclined != 0 {
			_, _ = cdb.ExecContext(ctx,
				"DELETE FROM character_pet_declinedname WHERE id = ?", petNumber)
			_, _ = cdb.ExecContext(ctx,
				"INSERT INTO character_pet_declinedname (id, owner, genitive, dative, accusative, instrumental, prepositional) VALUES (?, ?, ?, ?, ?, ?, ?)",
				petNumber, s.playerGUID, declined[0], declined[1], declined[2], declined[3], declined[4])
		}
	}
	return true
}

// Pet name invalid reasons mirror PetNameInvalidReason (SharedDefines.h:3708).
const (
	petNameSuccess    = 0
	petNameInvalid    = 1
	petNameNoName     = 2
	petNameTooShort   = 3
	petNameTooLong    = 4
	petNameMixedLang  = 6
	petNameProfane    = 7
	petNameReserved   = 8
	petNameDeclension = 16
)

// isExtendedLatinRune / isEastAsianRune port the Util.h character
// predicates (Util.h:109-166; isCyrillicRune already lives in
// characters.go) used by isValidString's
// strictMask==0 branch (ObjectMgr.cpp:8563-8571): at the
// CONFIG_STRICT_PET_NAMES default of 0 (World.cpp:802) every rune of the
// name must be extended-Latin, or every rune Cyrillic, or every rune
// East-Asian — a mixed-script name answers PET_NAME_MIXED_LANGUAGES.
func isExtendedLatinRune(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
		return true
	}
	if (r >= 0x00C0 && r <= 0x00D6) || (r >= 0x00D8 && r <= 0x00DE) {
		return true
	}
	if r == 0x00DF {
		return true
	}
	if (r >= 0x00E0 && r <= 0x00F6) || (r >= 0x00F8 && r <= 0x00FE) {
		return true
	}
	if r >= 0x0100 && r <= 0x012F {
		return true
	}
	return r == 0x1E9E
}

func isEastAsianRune(r rune) bool {
	if r >= 0x1100 && r <= 0x11F9 {
		return true
	}
	if r >= 0x3041 && r <= 0x30FF {
		return true
	}
	if r >= 0x3131 && r <= 0x318E {
		return true
	}
	if r >= 0x31F0 && r <= 0x31FF {
		return true
	}
	if r >= 0x3400 && r <= 0x4DB5 {
		return true
	}
	if r >= 0x4E00 && r <= 0x9FC3 {
		return true
	}
	if r >= 0xAC00 && r <= 0xD7A3 {
		return true
	}
	return r >= 0xFF01 && r <= 0xFFEE
}

func isValidPetNameCharset(name string) bool {
	allLatin, allCyrillic, allEastAsian := true, true, true
	for _, r := range name {
		if !isExtendedLatinRune(r) {
			allLatin = false
		}
		if !isCyrillicRune(r) {
			allCyrillic = false
		}
		if !isEastAsianRune(r) {
			allEastAsian = false
		}
	}
	return allLatin || allCyrillic || allEastAsian
}

// checkPetName mirrors the portable core of ObjectMgr::CheckPetName
// (ObjectMgr.cpp:8642): utf8 validity, MAX_PET_NAME (12) and MinPetName (2,
// World.cpp:818 config default) bounds, the strictMask==0 charset check
// (PET_NAME_MIXED_LANGUAGES), and the reserved_name list C++ loads from the
// characters DB (ObjectMgr.cpp:8482). The ValidateName profanity DBC checks
// have no Go bridge (no name-validation DBC model).
func (s *session) checkPetName(ctx context.Context, name string) uint32 {
	if !utf8.ValidString(name) {
		return petNameInvalid
	}
	if len([]rune(name)) > 12 {
		return petNameTooLong
	}
	if len([]rune(name)) < 2 {
		return petNameTooShort
	}
	if !isValidPetNameCharset(name) {
		return petNameMixedLang
	}
	if s != nil && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var n int64
		// ObjectMgr::IsReservedName (ObjectMgr.cpp:8515-8523) lowercases
		// both sides (wstrToLower) before the lookup; LOWER() on both sides
		// is the equivalent here.
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM reserved_name WHERE LOWER(name) = LOWER(?)", name).Scan(&n); err == nil && n > 0 {
			return petNameReserved
		}
	}
	return petNameSuccess
}

// checkPetDeclinedNames ports the effective behavior of
// ObjectMgr::CheckDeclinedNames (ObjectMgr.cpp:8808-8829): because
// GetMainPartOfName (Util.cpp:466-518) is an identity for real names (its
// ending table's embedded nulls defeat the suffix strip — see the
// handlePetRename comment), the x and y accumulators reduce to the same
// condition: every declined form must equal the base name, and every form
// must be valid UTF-8 (C++ returns false on Utf8toWStr failure). This is
// deliberately stricter than characters.go's checkDeclinedNames, whose
// table strips endings the C++ table never strips — the pet path follows
// the C++ text exactly.
func checkPetDeclinedNames(base string, declined [5]string) bool {
	for i := 0; i < 5; i++ {
		if !utf8.ValidString(declined[i]) || declined[i] != base {
			return false
		}
	}
	return true
}

// sendPetNameInvalid mirrors WorldSession::SendPetNameInvalid
// (PetHandler.cpp:836-850): SMSG_PET_NAME_INVALID carries the u32 reason, the
// name string, and the declined-name flag (with the 5 case strings when set).
func (s *session) sendPetNameInvalid(reason uint32, name string, declined *[5]string) {
	buf := protocol.NewBuffer(64)
	buf.WriteU32(reason)
	buf.WriteCString(name)
	if declined != nil {
		buf.WriteU8(1)
		for _, d := range declined {
			buf.WriteCString(d)
		}
	} else {
		buf.WriteU8(0)
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_PET_NAME_INVALID), buf.Bytes(), true)
}

// handlePetSetAction processes CMSG_PET_SET_ACTION (0x174).
// Reference: WorldSession::HandlePetSetAction (PetHandler.cpp:328).
func (s *session) handlePetSetAction(ctx context.Context, payload []byte) bool {
	if len(payload) < 16 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	// Unit::GetFirstControlled (Unit.cpp:6367) orders the charmed unit ahead
	// of the minion pet, and HandlePetSetAction (PetHandler.cpp:471) drops
	// anything that is not the first controlled unit — so while the player
	// charms a wild creature, a set-action addressed to the pet must not
	// mutate the pet's stored bar. A packet addressed to the charmed unit
	// itself takes the wild-creature arm below; a charmed pet is the
	// first controlled unit and its own PetGUID, so the pet path is
	// unchanged.
	if s.player == nil || petGUID == 0 || s.server == nil {
		return true
	}
	first := s.server.firstControlledGUID(s.player.Map, s.player.InstanceID, s.playerGUID)
	if first == 0 || petGUID != first {
		return true
	}
	if petGUID != s.player.PetGUID {
		return s.handleCharmedCreatureSetAction(ctx, payload, petGUID)
	}
	// PetHandler.cpp:475: count is 2 only when the packet is exactly 24
	// bytes (8 guid + 2x(4 pos + 4 data)); a longer malformed packet still
	// carries a single pair in C++.
	count := 1
	if len(payload) == 24 {
		count = 2
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		return true
	}
	// PetHandler.cpp:515-518: the whole mutation block runs inside the loop
	// over same-entry alive controlled units — an empty list (pet dead or
	// despawned) is a complete no-op, so the packet drops here.
	motion := s.controlledPetMotion(petGUID)
	if motion == nil || motion.Health == 0 {
		return true
	}
	// PetHandler.cpp:515-518 + 553-577: the mutation block runs per
	// same-entry alive controlled unit and ToggleAutocast fans out to
	// each of them (both Spirit Wolves toggle), while SetActionBar
	// stays on the addressed pet's CharmInfo. Snapshot the siblings
	// for the toggle fanout below.
	type setActionSibling struct {
		guid  uint64
		petID uint32
	}
	var siblings []setActionSibling
	if s.server != nil {
		s.server.motionMu.Lock()
		for _, m := range s.server.motionMapLocked(s.player.Map, s.player.InstanceID) {
			if m == nil || m.Entry != motion.Entry || m.Health == 0 || m.GUID == petGUID ||
				(m.OwnerGUID != s.playerGUID && m.CharmerGUID != s.playerGUID) {
				continue
			}
			siblings = append(siblings, setActionSibling{guid: m.GUID, petID: m.PetID})
		}
		s.server.motionMu.Unlock()
	}

	var existingAbdata string
	_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(abdata, '') FROM character_pet WHERE owner = ? AND slot = 0", s.playerGUID).Scan(&existingAbdata)

	type actionSlot struct {
		actType uint8
		action  uint32
	}
	type petSetActionPair struct {
		pos     uint32
		actType uint8
		action  uint32
	}
	const (
		petActCommand  uint8 = 0x07
		petActReaction uint8 = 0x06
		petActEnabled  uint8 = 0xC1
		petActDisabled uint8 = 0x81
		petActPassive  uint8 = 0x01
	)

	slots := make([]actionSlot, 10)
	slots[0] = actionSlot{actType: petActCommand, action: 2}  // Attack
	slots[1] = actionSlot{actType: petActCommand, action: 1}  // Follow
	slots[2] = actionSlot{actType: petActCommand, action: 0}  // Stay
	slots[7] = actionSlot{actType: petActReaction, action: 2} // Aggressive
	slots[8] = actionSlot{actType: petActReaction, action: 1} // Defensive
	slots[9] = actionSlot{actType: petActReaction, action: 0} // Passive
	// CharmInfo::InitPetActionBar (Unit.cpp:9948-9950): the middle 4 slots
	// default to ACT_PASSIVE, not the zero value — a first-ever set-action
	// with missing/malformed abdata must seed "1 0" there like C++.
	for i := 3; i < 7; i++ {
		slots[i] = actionSlot{actType: petActPassive, action: 0}
	}

	if existingAbdata != "" {
		tokens := strings.Fields(existingAbdata)
		if len(tokens) == 20 {
			for i := 0; i < 10; i++ {
				// LoadPetActionBar keep-default (Unit.cpp:10133-10141):
				// a bad token pair leaves the InitPetActionBar slot
				// standing instead of zeroing it.
				t, tErr := strconv.ParseUint(tokens[i*2], 10, 8)
				a, aErr := strconv.ParseUint(tokens[i*2+1], 10, 32)
				if tErr != nil || aErr != nil {
					continue
				}
				slots[i] = actionSlot{actType: uint8(t), action: uint32(a & 0x00FFFFFF)}
			}
		}
	}

	var pairs []petSetActionPair
	for i := 0; i < count; i++ {
		pos, pErr := r.ReadU32()
		data, dErr := r.ReadU32()
		if pErr != nil || dErr != nil {
			return true
		}
		// PetHandler.cpp:487-492: an out-of-range action-bar position drops
		// the whole packet instead of skipping the entry.
		if pos >= 10 {
			return true
		}
		aType := uint8((data >> 24) & 0xFF)
		aAction := data & 0x00FFFFFF
		pairs = append(pairs, petSetActionPair{pos: pos, actType: aType, action: aAction})
	}

	// PetHandler.cpp:494-501: command and reaction buttons can only be MOVED,
	// not removed — at moving count == 2, at removing count == 1, so a
	// single-entry command/reaction update drops the whole packet.
	moveCommand := false
	for _, p := range pairs {
		if p.actType == petActCommand || p.actType == petActReaction {
			if count == 1 {
				return true
			}
			moveCommand = true
		}
	}

	// PetHandler.cpp:519-534: at a command->spell swap the client removes the
	// spell first in another packet, so only command-move correctness is
	// checked: each moved command/reaction button must match the CURRENT bar
	// entry at the OTHER position, else the whole packet drops.
	if moveCommand {
		for i, p := range pairs {
			if p.actType == petActCommand || p.actType == petActReaction {
				other := slots[pairs[1-i].pos]
				if other.action != p.action || other.actType != p.actType {
					return true
				}
			}
		}
	}

	// PetHandler.cpp:547-551: a spell-type button (en/disable/cast) whose
	// action the pet does not know is skipped entirely — no bar entry, no
	// autocast toggle.
	for _, p := range pairs {
		if p.action != 0 && (p.actType == petActEnabled || p.actType == petActDisabled || p.actType == petActPassive) && !s.petKnowsSpell(ctx, motion, p.action) {
			continue
		}
		slots[p.pos] = actionSlot{actType: p.actType, action: p.action}

		// Synchronize pet_spell table when spell action buttons change active state
		petNumber := s.petNumberForGUID(petGUID)
		if p.action > 0 && petNumber > 0 {
			if p.actType == petActEnabled { // ACT_ENABLED (autocast enabled)
				// Pet::ToggleAutocast (Pet.cpp:1808-1824): pet_spell.active
				// stores the ActiveStates byte (ACT_ENABLED 0xC1 /
				// ACT_DISABLED 0x81), persisted verbatim (Pet.cpp:1194-1196).
				_, _ = cdb.ExecContext(ctx, "UPDATE pet_spell SET active = ? WHERE guid = ? AND spell = ?", petActionEnabled, petNumber, p.action)
				// PetHandler.cpp:553-577: the set-action path runs the same
				// ToggleAutocast arms as the autocast opcode, so the live
				// motion's autocast list follows the bar immediately — the
				// pet autocasts the spell without waiting for a relog.
				if s.server != nil {
					s.server.onPetToggleAutocast(s.player.Map, s.player.InstanceID, petGUID, p.action, true)
				}
			} else if p.actType == petActDisabled { // ACT_DISABLED (autocast disabled)
				_, _ = cdb.ExecContext(ctx, "UPDATE pet_spell SET active = ? WHERE guid = ? AND spell = ?", petActionDisabled, petNumber, p.action)
				if s.server != nil {
					s.server.onPetToggleAutocast(s.player.Map, s.player.InstanceID, petGUID, p.action, false)
				}
			}
			if p.actType == petActEnabled || p.actType == petActDisabled {
				for _, sib := range siblings {
					if sib.petID != 0 && sib.petID != petNumber {
						_, _ = cdb.ExecContext(ctx, "UPDATE pet_spell SET active = ? WHERE guid = ? AND spell = ?", p.actType, sib.petID, p.action)
					}
					if s.server != nil {
						s.server.onPetToggleAutocast(s.player.Map, s.player.InstanceID, sib.guid, p.action, p.actType == petActEnabled)
					}
				}
			}
		}
	}

	var sb strings.Builder
	for i, sl := range slots {
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(strconv.FormatUint(uint64(sl.actType), 10))
		sb.WriteByte(' ')
		sb.WriteString(strconv.FormatUint(uint64(sl.action), 10))
	}
	_, _ = cdb.ExecContext(ctx, "UPDATE character_pet SET abdata = ? WHERE owner = ? AND slot = 0", sb.String(), s.playerGUID)
	s.debug("pet set action updated", "account", s.accountName, "pet", petGUID)
	return true
}

// handleCharmedCreatureSetAction processes CMSG_PET_SET_ACTION addressed
// to a charmed wild creature — the same HandlePetSetAction
// (PetHandler.cpp:460-600) body, but against transient CharmInfo state
// instead of character_pet.abdata: C++ mutates the addressed unit's
// CharmInfo bar in place (SetActionBar) and sends no packet, and
// DeleteCharmInfo drops it on uncharm. Go stores the rearranged bar on
// the motion (CharmActionBar), where the charm/possess sends apply it
// until uncharmCreature clears it. The packet validation mirrors the
// pet path exactly: out-of-range positions and single-entry
// command/reaction updates drop the whole packet, and a command move is
// checked against the CURRENT bar at the other position.
func (s *session) handleCharmedCreatureSetAction(ctx context.Context, payload []byte, petGUID uint64) bool {
	if s == nil || s.server == nil || s.player == nil {
		return true
	}
	motion := s.controlledPetMotion(petGUID)
	if motion == nil || motion.Health == 0 {
		return true
	}
	type sameEntryUnit struct {
		guid   uint64
		spells []uint32
	}
	s.server.motionMu.Lock()
	bar := s.server.charmedActionBarSeed(motion)
	var sameEntry []sameEntryUnit
	var toggleGUIDs []uint64
	for _, m := range s.server.motionMapLocked(s.player.Map, s.player.InstanceID) {
		if m == nil || m.Entry != motion.Entry ||
			(m.OwnerGUID != s.playerGUID && m.CharmerGUID != s.playerGUID) {
			continue
		}
		// The outer mutation loop is alive-filtered
		// (PetHandler.cpp:515-518), but the inner
		// ToggleCreatureAutocast fanout (PetHandler.cpp:565-577)
		// walks m_Controlled with no alive check — a dead sibling's
		// _charmspells flips too.
		toggleGUIDs = append(toggleGUIDs, m.GUID)
		if m.Health == 0 {
			continue
		}
		sameEntry = append(sameEntry, sameEntryUnit{guid: m.GUID, spells: append([]uint32(nil), m.Spells...)})
	}
	s.server.motionMu.Unlock()
	if len(payload) < 16 {
		return true
	}
	r := protocol.NewReader(payload)
	if _, err := r.ReadU64(); err != nil {
		return true
	}
	// PetHandler.cpp:475: count is 2 only when the packet is exactly 24
	// bytes; a longer malformed packet still carries a single pair.
	count := 1
	if len(payload) == 24 {
		count = 2
	}
	type charmSetActionPair struct {
		pos     uint32
		actType uint8
		action  uint32
	}
	var pairs []charmSetActionPair
	for i := 0; i < count; i++ {
		pos, pErr := r.ReadU32()
		data, dErr := r.ReadU32()
		if pErr != nil || dErr != nil {
			return true
		}
		if pos >= 10 {
			return true
		}
		pairs = append(pairs, charmSetActionPair{pos: pos, actType: uint8((data >> 24) & 0xFF), action: data & 0x00FFFFFF})
	}
	// PetHandler.cpp:487-501: command and reaction buttons can only be
	// MOVED, not removed, and each moved button must match the CURRENT
	// bar entry at the OTHER position.
	moveCommand := false
	for _, p := range pairs {
		if p.actType == charmActCommand || p.actType == charmActReaction {
			if count == 1 {
				return true
			}
			moveCommand = true
		}
	}
	if moveCommand {
		for i, p := range pairs {
			if p.actType == charmActCommand || p.actType == charmActReaction {
				other := bar[pairs[1-i].pos]
				if other != p.action|(uint32(p.actType)<<24) {
					return true
				}
			}
		}
	}
	applied := false
	for _, p := range pairs {
		// PetHandler.cpp:547-551: a spell-type button whose action no
		// same-entry controlled unit knows is skipped entirely. C++
		// checks per iterated unit but mutates only the addressed
		// unit's CharmInfo, so any-knows is the faithful predicate.
		if p.action != 0 && (p.actType == charmActEnabled || p.actType == charmActDisabled || p.actType == charmActPassive) {
			known := false
			for _, u := range sameEntry {
				for _, sp := range u.spells {
					if sp == p.action {
						known = true
						break
					}
				}
				if known {
					break
				}
			}
			if !known {
				continue
			}
			// PetHandler.cpp:553-577: the autocast arms fan out to
			// every same-entry controlled unit (ToggleCreatureAutocast
			// for non-pets); the bar entry below is addressed-only.
			if p.actType == charmActEnabled || p.actType == charmActDisabled {
				for _, guid := range toggleGUIDs {
					s.server.onPetToggleAutocast(s.player.Map, s.player.InstanceID, guid, p.action, p.actType == charmActEnabled)
				}
			}
		}
		bar[p.pos] = p.action | (uint32(p.actType) << 24)
		applied = true
	}
	// Write back only while still charmed by this player: an uncharm in
	// between already cleared the override, and re-storing it here
	// would resurrect a dead CharmInfo's bar.
	// A packet whose pairs all skipped (unknown spell buttons) never
	// calls SetActionBar in C++; storing the seed anyway would freeze
	// the current bar shape as a rearranged override.
	if applied {
		s.server.motionMu.Lock()
		if m := s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, petGUID); m != nil && m.Charmed && m.CharmerGUID == s.playerGUID {
			m.CharmActionBar = bar
			m.CharmActionBarSet = true
		}
		s.server.motionMu.Unlock()
	}
	s.debug("charmed creature set action updated", "account", s.accountName, "creature", petGUID)
	return true
}

// syncPetSpellAutocast updates pet_spell.active and synchronizes the action bar slot in character_pet.abdata.
func (s *session) syncPetSpellAutocast(ctx context.Context, petID uint32, spellID uint32, active uint8) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || petID == 0 || spellID == 0 {
		return
	}
	cdb := s.server.CharactersStore.DB

	// Pet::ToggleAutocast (Pet.cpp:1808-1824): pet_spell.active stores the
	// ActiveStates action type (ACT_ENABLED/ACT_DISABLED), not the raw
	// packet byte.
	dbActive := uint8(petActionDisabled)
	if active != 0 {
		dbActive = uint8(petActionEnabled)
	}
	res, err := cdb.ExecContext(ctx, "UPDATE pet_spell SET active = ? WHERE guid = ? AND spell = ?", dbActive, petID, spellID)
	if err == nil {
		if rows, _ := res.RowsAffected(); rows == 0 {
			_, _ = cdb.ExecContext(ctx, "INSERT INTO pet_spell (guid, spell, active) VALUES (?, ?, ?)", petID, spellID, dbActive)
		}
	}

	// Update abdata if pet is currently active (slot = 0).
	// CharmInfo::SetSpellAutocast (Unit.cpp:10160-10170) flips the
	// FIRST spell-type slot carrying the spell and breaks — duplicate
	// buttons and command/reaction slots keep their type. The bar it
	// flips is the LoadPetActionBar result (Unit.cpp:10123-10152):
	// InitPetActionBar defaults, bad-token slots kept at default, a
	// token count other than 20 resetting to the default bar whole;
	// GenerateActionBarData then persists that bar.
	var abdata string
	_ = cdb.QueryRowContext(ctx, "SELECT COALESCE(abdata, '') FROM character_pet WHERE owner = ? AND id = ? AND slot = 0", s.playerGUID, petID).Scan(&abdata)
	if abdata != "" {
		slots := [10]uint32{0x07000002, 0x07000001, 0x07000000, 0x01000000, 0x01000000, 0x01000000, 0x01000000, 0x06000002, 0x06000001, 0x06000000}
		tokens := strings.Fields(abdata)
		if len(tokens) == 20 {
			for i := 0; i < 10; i++ {
				t, tErr := strconv.ParseUint(tokens[i*2], 10, 8)
				a, aErr := strconv.ParseUint(tokens[i*2+1], 10, 32)
				if tErr != nil || aErr != nil {
					continue
				}
				slots[i] = makePetActionSlot(uint8(t), uint32(a))
			}
		}
		newType := uint8(petActionDisabled)
		if active != 0 {
			newType = petActionEnabled
		}
		for i, slot := range slots {
			if slot&0x00FFFFFF == spellID && petSpellActionType(uint8(slot>>24)) {
				slots[i] = makePetActionSlot(newType, spellID)
				break
			}
		}
		savePetActionBar(ctx, cdb, petID, s.playerGUID, slots)
	}

	if s.server != nil {
		petGUID := s.petGUIDForNumber(petID)
		s.server.onPetToggleAutocast(s.player.Map, s.player.InstanceID, petGUID, spellID, active != 0)
	}
}

// handlePetSpellAutocast processes CMSG_PET_SPELL_AUTOCAST (0x2F3).
// Reference: WorldSession::HandlePetSpellAutocastOpcode (PetHandler.cpp:694).
func (s *session) handlePetSpellAutocast(ctx context.Context, payload []byte) bool {
	// PetPackets.cpp:37: the pet GUID rides packed on the wire (2-9 bytes),
	// then the u32 spell id and the u8 autocast flag.
	r := protocol.NewReader(payload)
	petGUID, err := r.ReadPackedGUID()
	if err != nil {
		return true
	}
	spellID, err := r.ReadU32()
	if err != nil {
		return true
	}
	state, err := r.ReadU8()
	if err != nil {
		return true
	}
	if s == nil || s.server == nil || s.server.Data == nil || s.player == nil {
		return true
	}
	// PetHandler.cpp:697-714: an unresolvable GUID, or one that isn't the
	// player's guardian pet or charmed creature, drops silently. A wild
	// charmed creature has no pet number, so it is admitted by the
	// GetCharmed twin (charmedCreatureGUID) instead — C++ toggles its
	// _charmspells (ToggleCreatureAutocast) and flips its bar slot
	// (SetSpellAutocast, Unit.cpp:10160), both in-memory arms Go now
	// mirrors via onPetToggleAutocast + setCharmedActionBarSpellState.
	petNumber := s.petNumberForGUID(petGUID)
	addressed := s.controlledPetMotion(petGUID)
	if addressed == nil || (petNumber == 0 && petGUID != s.charmedCreatureGUID()) {
		return true
	}
	spell, found, spellErr := s.server.Data.Spell(spellID)
	// PetHandler.cpp:711-714 + SpellInfo::IsAutocastable (SpellInfo.cpp:1101):
	// a missing spell or a passive / SPELL_ATTR1_UNAUTOCASTABLE_BY_PET spell
	// drops silently (petSpellPassive/petSpellNoAutocast mirror the flags).
	if spellErr != nil || !found || spell.Attributes&petSpellPassive != 0 || spell.AttributesEx&petSpellNoAutocast != 0 {
		return true
	}
	// PetHandler.cpp:716-741: the toggle fans out to every alive controlled
	// unit sharing the addressed pet's entry (e.g. both Spirit Wolves); the
	// loop aborts the whole handler — earlier units keep their toggles —
	// when any iterated unit hasn't learned the spell (the CharmInfo-missing
	// return is vacuous in Go's motion model). A dead addressed pet leaves
	// the list empty: no-op, no DB write.
	s.server.motionMu.Lock()
	var units []*creatureMotion
	for _, m := range s.server.motionMapLocked(s.player.Map, s.player.InstanceID) {
		if m == nil || m.Entry != addressed.Entry || m.Health == 0 ||
			(m.OwnerGUID != s.playerGUID && m.CharmerGUID != s.playerGUID) {
			continue
		}
		units = append(units, m)
	}
	s.server.motionMu.Unlock()
	// m_Controlled order is insertion order in C++; Go's motion map
	// has none, so the addressed unit leads (it is the guardian/
	// charmed head of the controlled list) and siblings follow by
	// GUID for determinism.
	sort.Slice(units, func(i, j int) bool {
		if units[i].GUID == petGUID {
			return true
		}
		if units[j].GUID == petGUID {
			return false
		}
		return units[i].GUID < units[j].GUID
	})
	for _, m := range units {
		hasSpell := false
		for _, sp := range m.Spells {
			if sp == spellID {
				hasSpell = true
				break
			}
		}
		if !hasSpell {
			return true
		}
		// Pet::ToggleAutocast persists (pet_spell + bar) for the
		// addressed pet; the non-Pet arm (CharmInfo::ToggleCreatureAutocast)
		// is in-memory only, so siblings and wild charmed units take the
		// live toggle alone. The SetSpellAutocast bar-slot flip runs for
		// every unit (a no-op on pets, whose bar syncPetSpellAutocast
		// already updates, and on uncharmed motions).
		if petNumber > 0 && m.GUID == petGUID {
			s.syncPetSpellAutocast(ctx, petNumber, spellID, state)
		} else {
			s.server.onPetToggleAutocast(s.player.Map, s.player.InstanceID, m.GUID, spellID, state != 0)
		}
		s.server.setCharmedActionBarSpellState(s.player.Map, s.player.InstanceID, m.GUID, spellID, state != 0)
	}
	s.debug("pet spell autocast", "account", s.accountName, "pet", petNumber, "spell", spellID, "state", state)
	return true
}

// handlePetStopAttack processes CMSG_PET_STOP_ATTACK (0x2EA).
// Reference: WorldSession::HandlePetStopAttack (PetHandler.cpp:261-280).
func (s *session) handlePetStopAttack(ctx context.Context, payload []byte) bool {
	if len(payload) < 8 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, _ := r.ReadU64()
	// PetHandler.cpp:269-277: the GUID must resolve to the player's pet or
	// charmed creature and the unit must be alive; the stop is Unit::AttackStop
	// (victim clear + SMSG_ATTACK_STOP, threat kept), so the opcode path runs
	// without the threat leg.
	s.stopPetAttacks(petGUID, false)
	return true
}

// stopPetAttacks mirrors the pet leg of Unit::AttackStop (Unit.cpp): the
// pet's victim clears and SMSG_ATTACK_STOP goes out. Threat is NOT cleared:
// C++ Unit::AttackStop carries no threat leg (threat clear belongs to
// CombatStop). Extracted from handlePetStopAttack so death/duel paths can stop
// a controlled pet without going through the opcode handler; those paths pass
// clearThreat=true for the CombatStopWithPets leg.
func (s *session) stopPetAttacks(petGUID uint64, clearThreat bool) {
	motion := s.controlledPetMotion(petGUID)
	if motion == nil || motion.Health == 0 || s.server == nil {
		return
	}
	s.server.motionMu.Lock()
	victim := motion.TargetGUID
	petMap, petInstance, petX, petY, petZ := motion.Map, motion.InstanceID, motion.X, motion.Y, motion.Z
	motion.TargetGUID = 0
	motion.InCombat = false
	if clearThreat && motion.ThreatMgr != nil {
		motion.ThreatMgr.ClearThreat()
	}
	s.server.motionMu.Unlock()
	// Unit::AttackStop (Unit.cpp:5763-5789) early-returns with no packet when
	// the unit had no victim — the stop packet only goes out when an attack
	// was actually in progress.
	if victim != 0 {
		stopPkt := buildAttackStop(petGUID, victim, false)
		_ = s.write(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, true)
		s.server.broadcastToVisibleSet(uint16(protocol.OpcodeSMSG_ATTACK_STOP), stopPkt, petMap, petInstance, petX, petY, petZ, s)
	}
	s.debug("pet stop attack", "account", s.accountName, "pet", petGUID)
}

// stopOwnPetAttacks runs the pet leg of Unit::CombatStopWithPets for the
// session's own summoned pet (Player::GetPet analog: s.player.PetGUID).
func (s *session) stopOwnPetAttacks() {
	if s == nil || s.player == nil || s.player.PetGUID == 0 {
		return
	}
	s.stopPetAttacks(s.player.PetGUID, true)
}

// handleRequestPetInfo processes CMSG_REQUEST_PET_INFO (0x279).
// Reference: WorldSession::HandleRequestPetInfoOpcode (PetHandler.cpp:412) and Player::SendPetSpells (Player.cpp:21107-21145).
func (s *session) handleRequestPetInfo(ctx context.Context, payload []byte) bool {
	if s.player == nil {
		return true
	}
	// PetHandler.cpp:891-910 + Player::PetSpellInitialize (Player.cpp:21098):
	// the request keys off the live pet; with no live pet (and no charmed
	// unit) C++ sends nothing. The old slot-0 DB row fallback answered for
	// pets that weren't live.
	if s.controlledPetMotion(s.player.PetGUID) == nil {
		// PetHandler.cpp:901-905: with no pet, a charmed unit answers
		// instead — a possessed charm gets PossessSpellInitialize
		// (Player.cpp:21147), a vehicle-controlling charm gets
		// VehicleSpellInitialize (Player.cpp:21175), and a
		// charmed-but-not-possessed unit gets CharmSpellInitialize
		// (Player.cpp:21226, the charm arm below).
		if possessedGUID := s.possessedCreatureGUID(); possessedGUID != 0 {
			// PossessSpellInitialize sends the live CharmInfo bar
			// verbatim (Player.cpp:21147-21173): a pet target keeps
			// its stored bar, as on the aura-apply path.
			if m := s.findCreatureMotion(possessedGUID); motionIsPet(m) {
				s.sendPossessPetActionBar(ctx, possessedGUID, m.PetID)
				return true
			}
			var spells []uint32
			if m := s.findCreatureMotion(possessedGUID); m != nil && s.server != nil {
				indexedSpells := s.server.loadCreatureSpellsIndexed(ctx, m.Entry)
				spells = indexedSpells[:]
			}
			s.sendPossessPetSpells(possessedGUID, spells)
			return true
		}
		// PetHandler.cpp:903-905: a player seated in a CAN_CONTROL seat
		// on a creature base re-requests the vehicle bar, exactly as the
		// board leg sends it (enterVehicle). A non-control passenger has
		// no charmed unit in C++ either, so nothing is sent for them.
		if s.player.VehicleGUID != 0 && s.server != nil {
			if kit := s.server.getVehicleKit(s.player.Map, s.player.InstanceID, s.player.VehicleGUID); kit != nil && !kit.IsPlayer && kit.CharmerGUID() == s.playerGUID {
				indexedSpells := s.server.loadCreatureSpellsIndexed(ctx, kit.CreatureEntry)
				s.sendVehiclePetSpells(ctx, s.player.VehicleGUID, kit.CreatureEntry, indexedSpells[:])
			}
		}
		// PetHandler.cpp:908: a charmed-but-not-possessed unit answers
		// with CharmSpellInitialize (Player.cpp:21226). A pet target
		// keeps its stored bar; a wild creature takes the fresh
		// m_spells charm bar.
		if charmGUID := s.charmedCreatureGUID(); charmGUID != 0 {
			if m := s.findCreatureMotion(charmGUID); m != nil && s.server != nil {
				if motionIsPet(m) {
					s.sendCharmPetActionBar(ctx, charmGUID, m.PetID, m.ReactState, m.PetCommand)
				} else {
					indexedSpells := s.server.loadCreatureSpellsIndexed(ctx, m.Entry)
					s.sendCharmPetSpells(charmGUID, indexedSpells[:], m.ReactState, m.PetCommand)
				}
			}
		}
		return true
	}
	cdb := s.server.CharactersStore.DB
	if cdb == nil {
		buf := protocol.NewBuffer(8)
		buf.WriteU64(0)
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
		return true
	}

	var petID, entry, reactState int64
	err := cdb.QueryRowContext(ctx, "SELECT id, entry, COALESCE(Reactstate, 1) FROM character_pet WHERE owner = ? AND slot = 0", s.playerGUID).Scan(&petID, &entry, &reactState)
	if err != nil || petID == 0 {
		buf := protocol.NewBuffer(8)
		buf.WriteU64(0)
		_ = s.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), buf.Bytes(), true)
		return true
	}

	s.sendPetSpells(ctx, uint32(petID), uint32(entry), uint8(reactState))
	return true
}

// handleListStabledPets processes MSG_LIST_STABLED_PETS (0x26F).
// Reference: WorldSession::HandleRequestStabledPets (NPCHandler.cpp:288)
// and WorldSession::SendStablePet (NPCHandler.cpp:310).
func (s *session) handleListStabledPets(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	r := protocol.NewReader(payload)
	npcGUID, err := r.ReadU64()
	if err != nil {
		return true
	}
	// NPCHandler.cpp:293-295: not a stablemaster -> silent drop.
	if !s.checkStableMaster(ctx, npcGUID) {
		return true
	}
	// NPCHandler.cpp:298-300 (HandleRequestStabledPets) — the feign-death
	// strip runs after the CheckStableMaster gate, before the dismount arm.
	s.removeFakeDeath()
	// NPCHandler.cpp:299-303: opening the stable dismounts the player
	// (C++ removes SPELL_AURA_MOUNTED; stabling while mounted deleted the pet).
	if s.isPlayerMounted() {
		for _, aura := range s.loadedAuras() {
			if aura != nil && s.server.auraHasEffectType(aura, spellAuraMounted) {
				s.removeAura(aura.SpellID)
			}
		}
		s.player.MountDisplayID = 0
		s.sendPlayerUpdate()
	}

	s.sendStabledPets(ctx, npcGUID)
	return true
}

// sendStabledPets builds and sends the MSG_LIST_STABLED_PETS packet.
// Reference: WorldSession::SendStablePet (NPCHandler.cpp:310): the guid field
// carries the stable owner (a stablemaster NPC normally; the player's own
// GUID when SPELL_AURA_OPEN_STABLE (292) opens the stable, per
// AuraEffect::HandleAuraOpenStable, SpellAuraEffects.cpp:4918).
func (s *session) sendStabledPets(ctx context.Context, npcGUID uint64) {
	type petInfo struct {
		ID    uint32
		Entry uint32
		Level uint32
		Name  string
		Flags uint8 // NPCHandler.cpp:344/362: 1 active, 2 stabled
	}
	var pets []petInfo
	if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB
		// NPCHandler.cpp:336-353: the current pet is listed first with the
		// active flag; with no current pet the single unslotted hunter pet
		// (GetUnslottedHunterPet, PetDefines.h:116-119) shows as active.
		var cur petInfo
		if err := cdb.QueryRowContext(ctx, "SELECT id, entry, level, name FROM character_pet WHERE owner = ? AND slot = 0 LIMIT 1", s.playerGUID).Scan(&cur.ID, &cur.Entry, &cur.Level, &cur.Name); err == nil {
			cur.Flags = 1
			pets = append(pets, cur)
		} else if unslotted, uerr := s.queryUnslottedStablePets(ctx, cdb); uerr == nil && len(unslotted) == 1 && unslotted[0].petType == int64(petTypeHunter) {
			var up petInfo
			if err := cdb.QueryRowContext(ctx, "SELECT id, entry, level, name FROM character_pet WHERE owner = ? AND id = ?", s.playerGUID, unslotted[0].petID).Scan(&up.ID, &up.Entry, &up.Level, &up.Name); err == nil {
				up.Flags = 1
				pets = append(pets, up)
			}
		}
		// NPCHandler.cpp:355-365: only StabledPets (slots 1..4) list with
		// flag 2; slot-100 unslotted rows never appear here, and slots
		// 5-99 are dropped by _LoadPetStable (Player.cpp:26758-26805),
		// which routes only 0 / 1-4 / 100.
		rows, err := cdb.QueryContext(ctx, "SELECT id, entry, level, name FROM character_pet WHERE owner = ? AND slot > 0 AND slot <= 4 ORDER BY slot", s.playerGUID)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var p petInfo
				if err := rows.Scan(&p.ID, &p.Entry, &p.Level, &p.Name); err == nil {
					p.Flags = 2
					pets = append(pets, p)
				}
			}
		}
	}

	buf := protocol.NewBuffer(16 + len(pets)*32)
	buf.WriteU64(npcGUID)
	buf.WriteU8(uint8(len(pets)))
	// NPCHandler.cpp:328: the slots byte is the player's MaxStabledPets, i.e.
	// characters.stable_slots (bridged by handleBuyStableSlot).
	buf.WriteU8(s.player.StableSlots) // num slots
	for _, p := range pets {
		buf.WriteU32(p.ID)
		buf.WriteU32(p.Entry)
		buf.WriteU32(p.Level)
		buf.WriteCString(p.Name)
		buf.WriteU8(p.Flags)
	}
	_ = s.write(uint16(protocol.OpcodeMSG_LIST_STABLED_PETS), buf.Bytes(), true)
}

// handleLearnPreviewTalentsPet processes CMSG_LEARN_PREVIEW_TALENTS_PET (0x4C2).
// Reference: WorldSession::HandleLearnPreviewTalentsPet (PetHandler.cpp:864-884).
func (s *session) handleLearnPreviewTalentsPet(ctx context.Context, payload []byte) bool {
	if len(payload) < 12 {
		return true
	}
	r := protocol.NewReader(payload)
	petGUID, _ := r.ReadU64()
	talentCount, _ := r.ReadU32()
	petNumber := s.petNumberForGUID(petGUID)

	// PetHandler.cpp:864-884: the client sends at most 24 talents, rounded up
	// to a 30-entry cap.
	const maxPreviewPetTalents = 30
	var i uint32
	for i = 0; i < talentCount && i < maxPreviewPetTalents && r.Remaining() >= 8; i++ {
		talentID, _ := r.ReadU32()
		rank, _ := r.ReadU32()
		// Pet::learnSpell (Pet.cpp:1486-1497) answers SMSG_PET_LEARNED_SPELL
		// and runs PetSpellInitialize (SMSG_PET_SPELLS) per learned spell;
		// learnPetTalent already sends the learned packet, so the spells
		// packet follows each successful learn like the single-learn path.
		if s.learnPetTalent(ctx, petNumber, petGUID, talentID, rank) {
			s.sendPetSpells(ctx, petNumber, 0, 1)
		}
	}
	// A short tail is a C++ stream throw: the handler aborts before
	// SendTalentsInfoData, so talents learned so far stay learned but no
	// talents packet goes out. Reaching the cap still sends (rfinish).
	if i < talentCount && i < maxPreviewPetTalents {
		return true
	}
	// PetHandler.cpp:882: SendTalentsInfoData(true) runs unconditionally
	// after the loop, even when nothing was learned.
	s.sendTalentsInfo(true)
	s.debug("pet preview talents learned", "account", s.accountName, "pet", petGUID, "count", talentCount)
	return true
}
