package world

import (
	"context"
	"sort"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	petFocusRegenInterval      = 4 * time.Second
	petHappinessInterval       = 7500 * time.Millisecond
	petPowerRegenInterval      = 2 * time.Second
	petPowerTypeMana           = 0
	petPowerTypeFocus          = 2
	petPowerTypeEnergy         = 3
	spellAuraPowerRegen        = 85
	spellAuraPowerRegenPercent = 110
	spellAuraIncreaseXPPercent = 200
)

type PetRuntimeState struct {
	PetType         uint8
	PowerType       uint32
	UnitFlags2      uint32
	Powers          [7]uint32
	MaxPowers       [7]uint32
	FocusRegenTimer time.Duration
	PowerRegenTimer time.Duration
	LastManaUse     time.Time
	HappinessTimer  time.Duration
	InCombat        bool
}

type PetFocusModifier struct {
	SpellID    uint32
	Effect     uint8
	AuraType   uint32
	Amount     int32
	StackGroup uint32
	MiscValue  int32
}

type petAuraStackKey struct {
	SpellID  uint32
	AuraType uint32
}

type petAuraStackCache struct {
	groupBySpell   map[petAuraStackKey]uint32
	firstRank      map[uint32]uint32
	rankSpell      map[uint64]uint32
	groupRules     map[uint32]uint8
	spellGroups    map[uint32]map[uint32]struct{}
	groupSubgroups map[uint32][]uint32
}

func ResolvePetFocusRegen(rate float64, modifiers []PetFocusModifier) int32 {
	modifiers = petPowerRegenModifiers(modifiers, petPowerTypeFocus)
	flatTotal := int32(0)
	flatGroups := make(map[uint32]int32)
	for _, modifier := range modifiers {
		switch modifier.AuraType {
		case spellAuraPowerRegen:
			if modifier.StackGroup == 0 {
				flatTotal += modifier.Amount
			} else if current, found := flatGroups[modifier.StackGroup]; !found || absAuraAmount(modifier.Amount) > absAuraAmount(current) {
				flatGroups[modifier.StackGroup] = modifier.Amount
			}
		}
	}
	groupIDs := make([]uint32, 0, len(flatGroups))
	for groupID := range flatGroups {
		groupIDs = append(groupIDs, groupID)
	}
	sort.Slice(groupIDs, func(i, j int) bool { return groupIDs[i] < groupIDs[j] })
	for _, groupID := range groupIDs {
		flatTotal += flatGroups[groupID]
	}
	flatGain := flatTotal * int32(petFocusRegenInterval/time.Millisecond) / 5000
	return int32(float32(24*float32(rate))*ResolveAuraPercentMultiplierByType(modifiers, spellAuraPowerRegenPercent) + float32(flatGain))
}

func absAuraAmount(amount int32) int64 {
	value := int64(amount)
	if value < 0 {
		return -value
	}
	return value
}

func ResolveAuraPercentMultiplierByType(modifiers []PetFocusModifier, auraType uint32) float32 {
	multiplier := float32(1)
	groups := make(map[uint32]int32)
	for _, modifier := range modifiers {
		if modifier.AuraType != auraType {
			continue
		}
		if modifier.StackGroup == 0 {
			multiplier *= (100 + float32(modifier.Amount)) / 100
		} else if current, found := groups[modifier.StackGroup]; !found || absAuraAmount(modifier.Amount) > absAuraAmount(current) {
			groups[modifier.StackGroup] = modifier.Amount
		}
	}
	groupIDs := make([]uint32, 0, len(groups))
	for groupID := range groups {
		groupIDs = append(groupIDs, groupID)
	}
	sort.Slice(groupIDs, func(i, j int) bool { return groupIDs[i] < groupIDs[j] })
	for _, groupID := range groupIDs {
		multiplier *= (100 + float32(groups[groupID])) / 100
	}
	return multiplier
}

// petPowerRegenModifiers narrows a MOD_POWER_REGEN(_PERCENT) list to one
// power: C++'s GetTotalAuraMultiplier/ModifierByMiscValue folds only
// auras whose misc value is the regenerated power (Creature.cpp:980-984).
func petPowerRegenModifiers(modifiers []PetFocusModifier, power int32) []PetFocusModifier {
	filtered := make([]PetFocusModifier, 0, len(modifiers))
	for _, modifier := range modifiers {
		if modifier.MiscValue == power {
			filtered = append(filtered, modifier)
		}
	}
	return filtered
}

// resolvePetPowerRegen is the Creature::Regenerate aura fold
// (Creature.cpp:980-984) for a non-focus power tick: the base gain
// multiplied by the MOD_POWER_REGEN_PERCENT (110) auras for that power,
// plus the MOD_POWER_REGEN (85) flat auras scaled by the 2s power
// interval over the 5s aura window (non-hunter pets use
// CREATURE_REGEN_INTERVAL here; the PET_FOCUS_REGEN_INTERVAL arm is the
// focus path's, resolved by ResolvePetFocusRegen).
func resolvePetPowerRegen(power int32, base uint32, modifiers []PetFocusModifier) uint32 {
	filtered := petPowerRegenModifiers(modifiers, power)
	flatTotal := int32(0)
	flatGroups := make(map[uint32]int32)
	for _, modifier := range filtered {
		if modifier.AuraType != spellAuraPowerRegen {
			continue
		}
		if modifier.StackGroup == 0 {
			flatTotal += modifier.Amount
		} else if current, found := flatGroups[modifier.StackGroup]; !found || absAuraAmount(modifier.Amount) > absAuraAmount(current) {
			flatGroups[modifier.StackGroup] = modifier.Amount
		}
	}
	groupIDs := make([]uint32, 0, len(flatGroups))
	for groupID := range flatGroups {
		groupIDs = append(groupIDs, groupID)
	}
	sort.Slice(groupIDs, func(i, j int) bool { return groupIDs[i] < groupIDs[j] })
	for _, groupID := range groupIDs {
		flatTotal += flatGroups[groupID]
	}
	flatGain := flatTotal * int32(petPowerRegenInterval/time.Millisecond) / 5000
	add := int32(float32(base)*ResolveAuraPercentMultiplierByType(filtered, spellAuraPowerRegenPercent)) + flatGain
	if add < 0 {
		return 0
	}
	return uint32(add)
}

func (s *Server) petAuraStackGroups() *petAuraStackCache {
	if s == nil {
		return &petAuraStackCache{}
	}
	s.petAuraStackMu.Lock()
	defer s.petAuraStackMu.Unlock()
	if s.petAuraStackCache != nil {
		return s.petAuraStackCache
	}
	cache := &petAuraStackCache{groupBySpell: make(map[petAuraStackKey]uint32), firstRank: make(map[uint32]uint32), rankSpell: make(map[uint64]uint32),
		groupRules: make(map[uint32]uint8), spellGroups: make(map[uint32]map[uint32]struct{}), groupSubgroups: make(map[uint32][]uint32)}
	if s.WorldStore == nil || s.WorldStore.DB == nil || s.Data == nil {
		s.petAuraStackCache = cache
		return cache
	}
	for _, chain := range s.talentRankChains() {
		for i, id := range chain {
			cache.firstRank[id] = chain[0]
			cache.rankSpell[uint64(chain[0])<<32|uint64(i+1)] = id
		}
	}
	ranks, err := s.WorldStore.DB.QueryContext(context.Background(), "SELECT spell_id, first_spell_id, rank FROM spell_ranks")
	if err == nil {
		for ranks.Next() {
			var spellID, firstRank uint32
			var rank uint32
			if ranks.Scan(&spellID, &firstRank, &rank) == nil {
				cache.firstRank[spellID] = firstRank
				cache.rankSpell[uint64(firstRank)<<32|uint64(rank)] = spellID
			}
		}
		_ = ranks.Close()
	}
	groupRows, err := s.WorldStore.DB.QueryContext(context.Background(), "SELECT id, spell_id FROM spell_group")
	if err != nil {
		s.petAuraStackCache = cache
		return cache
	}
	groupMembers := make(map[uint32][]int64)
	for groupRows.Next() {
		var groupID uint32
		var spellID int64
		if groupRows.Scan(&groupID, &spellID) == nil {
			groupMembers[groupID] = append(groupMembers[groupID], spellID)
		}
	}
	_ = groupRows.Close()
	// Spell group stack rules and expanded membership, mirroring
	// SpellMgr::LoadSpellGroups (SpellMgr.cpp:1286-1362: nested groups
	// expand into the flat spell->groups map) and
	// SpellMgr::LoadSpellGroupStackRules (SpellMgr.cpp:1365-1415:
	// SELECT group_id, stack_rule FROM spell_group_stack_rules).
	// Membership is keyed by first-rank spell ID, exactly like
	// CheckSpellGroupStackRules (SpellMgr.cpp:441-442), which looks
	// groups up via GetFirstRankSpell()->Id.
	var expandGroup func(groupID uint32, visited, spellIDs map[uint32]struct{})
	expandGroup = func(groupID uint32, visited, spellIDs map[uint32]struct{}) {
		if _, found := visited[groupID]; found {
			return
		}
		visited[groupID] = struct{}{}
		for _, member := range groupMembers[groupID] {
			if member < 0 {
				expandGroup(uint32(-member), visited, spellIDs)
			} else if member <= int64(^uint32(0)) {
				spellIDs[uint32(member)] = struct{}{}
			}
		}
	}
	for groupID, members := range groupMembers {
		spellIDs := make(map[uint32]struct{})
		expandGroup(groupID, make(map[uint32]struct{}), spellIDs)
		for spellID := range spellIDs {
			if first, ok := cache.firstRank[spellID]; ok {
				spellID = first
			}
			if cache.spellGroups[spellID] == nil {
				cache.spellGroups[spellID] = make(map[uint32]struct{})
			}
			cache.spellGroups[spellID][groupID] = struct{}{}
		}
		for _, member := range members {
			if member < 0 {
				cache.groupSubgroups[groupID] = append(cache.groupSubgroups[groupID], uint32(-member))
			}
		}
	}
	stackRuleRows, stackRuleErr := s.WorldStore.DB.QueryContext(context.Background(), "SELECT group_id, stack_rule FROM spell_group_stack_rules")
	if stackRuleErr == nil {
		for stackRuleRows.Next() {
			var groupID uint32
			var stackRule uint8
			if stackRuleRows.Scan(&groupID, &stackRule) == nil && stackRule < 5 {
				cache.groupRules[groupID] = stackRule
			}
		}
		_ = stackRuleRows.Close()
	}
	ruleRows, err := s.WorldStore.DB.QueryContext(context.Background(), "SELECT group_id FROM spell_group_stack_rules WHERE stack_rule = 3 ORDER BY group_id")
	if err != nil {
		s.petAuraStackCache = cache
		return cache
	}
	var groups []uint32
	for ruleRows.Next() {
		var groupID uint32
		if ruleRows.Scan(&groupID) == nil {
			groups = append(groups, groupID)
		}
	}
	_ = ruleRows.Close()
	var expand func(uint32, map[uint32]struct{}, map[uint32]struct{})
	expand = func(groupID uint32, visited, spellIDs map[uint32]struct{}) {
		if _, found := visited[groupID]; found {
			return
		}
		visited[groupID] = struct{}{}
		for _, member := range groupMembers[groupID] {
			if member < 0 {
				expand(uint32(-member), visited, spellIDs)
			} else if member <= int64(^uint32(0)) {
				spellIDs[uint32(member)] = struct{}{}
			}
		}
	}
	for _, groupID := range groups {
		spellIDs := make(map[uint32]struct{})
		expand(groupID, make(map[uint32]struct{}), spellIDs)
		spellList := make([]uint32, 0, len(spellIDs))
		frequency := make(map[uint32]int)
		for spellID := range spellIDs {
			spellList = append(spellList, spellID)
		}
		sort.Slice(spellList, func(i, j int) bool { return spellList[i] < spellList[j] })
		for _, spellID := range spellList {
			spell, found, err := s.Data.Spell(spellID)
			if err != nil || !found {
				continue
			}
			for _, effect := range spell.Effects {
				if effect.Effect != 0 && effect.Aura != 0 {
					// SpellMgr::LoadSpellGroupStackRules (SpellMgr.cpp:1441):
					// the waylay subgroup {138, 192, 140} counts as its
					// first aura when guessing the group's effect, so a
					// MOD_MELEE_RANGED_HASTE / MOD_RANGED_HASTE effect in
					// the group is gated like a MOD_MELEE_HASTE one.
					aura := effect.Aura
					if aura == spellAuraModMeleeRangedHaste || aura == spellAuraModRangedHaste {
						aura = spellAuraModMeleeHaste
					}
					frequency[aura]++
				}
			}
		}
		var auraTypes []uint32
		for auraType := range frequency {
			auraTypes = append(auraTypes, auraType)
		}
		sort.Slice(auraTypes, func(i, j int) bool { return auraTypes[i] < auraTypes[j] })
		var selectedAura uint32
		var selectedCount int
		for _, auraType := range auraTypes {
			if frequency[auraType] > selectedCount {
				selectedAura, selectedCount = auraType, frequency[auraType]
			}
		}
		if selectedAura == 0 {
			continue
		}
		// SpellMgr.cpp:1467-1476: when the guessed aura is the waylay
		// subgroup's first, the group registers for every member aura
		// type, not just the guessed one.
		selectedAuras := []uint32{selectedAura}
		if selectedAura == spellAuraModMeleeHaste {
			selectedAuras = []uint32{spellAuraModMeleeHaste, spellAuraModMeleeRangedHaste, spellAuraModRangedHaste}
		}
		for _, spellID := range spellList {
			spell, found, err := s.Data.Spell(spellID)
			if err != nil || !found {
				continue
			}
			for _, effect := range spell.Effects {
				for _, auraType := range selectedAuras {
					if effect.Aura == auraType {
						key := petAuraStackKey{SpellID: spellID, AuraType: auraType}
						if cache.groupBySpell[key] == 0 {
							cache.groupBySpell[key] = groupID
						}
					}
				}
			}
		}
	}
	s.petAuraStackCache = cache
	return cache
}

func (s *Server) petAuraStackGroup(spellID, auraType uint32) uint32 {
	if s == nil {
		return 0
	}
	cache := s.petAuraStackGroups()
	if firstRank, found := cache.firstRank[spellID]; found {
		spellID = firstRank
	}
	return cache.groupBySpell[petAuraStackKey{SpellID: spellID, AuraType: auraType}]
}

func (s *Server) petPowerRegenAuraModifiers(mapID, instanceID uint32, petGUID uint64) []PetFocusModifier {
	if s == nil || s.Data == nil || petGUID == 0 {
		return nil
	}
	s.motionMu.Lock()
	motion := s.findCreatureMotionLocked(mapID, instanceID, petGUID)
	s.motionMu.Unlock()
	if motion == nil || motion.OwnerGUID == 0 || motion.PetID == 0 {
		return nil
	}
	key := creatureAuraKeyForMotion(motion)
	s.auraMu.Lock()
	active := make([]activeAura, 0, len(s.activeCreatureAuras[key]))
	for _, aura := range s.activeCreatureAuras[key] {
		if aura != nil && !aura.Stopped {
			active = append(active, *aura)
		}
	}
	s.auraMu.Unlock()
	sort.Slice(active, func(i, j int) bool { return active[i].SpellID < active[j].SpellID })
	modifiers := make([]PetFocusModifier, 0)
	for _, aura := range active {
		spell, found, err := s.Data.Spell(aura.SpellID)
		if err != nil || !found {
			continue
		}
		for index, effect := range spell.Effects {
			if effect.Effect == 0 || effect.Aura != spellAuraPowerRegen && effect.Aura != spellAuraPowerRegenPercent || aura.EffectMask&(1<<uint(index)) == 0 {
				continue
			}
			amount := aura.Amounts[index]
			if amount == 0 && aura.AuraType == effect.Aura && aura.Amount != 0 {
				amount = int32(aura.Amount)
			}
			if amount == 0 && aura.BaseAmounts[index] == 0 && effect.BasePoints != -1 {
				amount = effect.BasePoints
			}
			groupID := s.petAuraStackGroup(aura.SpellID, effect.Aura)
			modifiers = append(modifiers, PetFocusModifier{SpellID: aura.SpellID, Effect: uint8(index), AuraType: effect.Aura, Amount: amount, StackGroup: groupID, MiscValue: effect.MiscValue})
		}
	}
	sort.SliceStable(modifiers, func(i, j int) bool {
		if modifiers[i].SpellID != modifiers[j].SpellID {
			return modifiers[i].SpellID < modifiers[j].SpellID
		}
		return modifiers[i].Effect < modifiers[j].Effect
	})
	return modifiers
}

func AdvancePetRuntime(state PetRuntimeState, diff time.Duration, focusRate float64) (PetRuntimeState, map[int]uint32) {
	return advancePetRuntime(state, diff, ResolvePetFocusRegen(focusRate, nil), nil)
}

func AdvancePetRuntimeWithAuras(state PetRuntimeState, diff time.Duration, focusRate float64, modifiers []PetFocusModifier) (PetRuntimeState, map[int]uint32) {
	return advancePetRuntime(state, diff, ResolvePetFocusRegen(focusRate, modifiers), modifiers)
}

func advancePetRuntime(state PetRuntimeState, diff time.Duration, focusGain int32, powerModifiers []PetFocusModifier) (PetRuntimeState, map[int]uint32) {
	if diff <= 0 {
		return state, nil
	}
	var fields map[int]uint32
	if state.FocusRegenTimer > 0 {
		if state.FocusRegenTimer > diff {
			state.FocusRegenTimer -= diff
		} else if state.PowerType == petPowerTypeFocus {
			if state.UnitFlags2&unitFlag2RegeneratePower != 0 && state.Powers[2] < state.MaxPowers[2] {
				value := int64(state.Powers[2]) + int64(focusGain)
				if value < 0 {
					value = 0
				} else if value > int64(state.MaxPowers[2]) {
					value = int64(state.MaxPowers[2])
				}
				if uint32(value) != state.Powers[2] {
					state.Powers[2] = uint32(value)
					fields = map[int]uint32{unitFieldPower1 + 2: state.Powers[2]}
				}
			}
			state.FocusRegenTimer += petFocusRegenInterval - diff
			if state.FocusRegenTimer == 0 {
				state.FocusRegenTimer = time.Millisecond
			}
			if state.FocusRegenTimer < 0 || state.FocusRegenTimer > petFocusRegenInterval {
				state.FocusRegenTimer = petFocusRegenInterval
			}
		} else {
			state.FocusRegenTimer = 0
		}
	}
	// Creature::Regenerate power arm (Creature.cpp:916-921 + 939-985): every
	// CREATURE_REGEN_INTERVAL (2s) a unit with UNIT_FLAG2_REGENERATE_POWER
	// regens its current power — POWER_ENERGY a flat +20, otherwise
	// POWER_MANA. Pets always carry an owner, so the mana arm always takes
	// the in-combat formula (Spirit/5+17)*RATE_POWER_MANA while not under
	// the five-second last-mana-use effect (Spell.cpp:4868-4870,
	// Unit.cpp:11074); Go has no pet Spirit stat (C++ leaves it 0 for pets)
	// and no RATE_POWER_MANA config (player_regen.go:51 documents the 1.0
	// default), so the tick is +17 mana. The out-of-combat maxValue/3 arm is
	// unreachable for pets (GetCharmerOrOwnerGUID is always set). FOCUS
	// runs on the separate 4s timer above (Pet.cpp:652-653); RAGE/RUNIC
	// fall through Regenerate's default arm with no regen, as in C++. The
	// MOD_POWER_REGEN(_PERCENT) aura folds (Creature.cpp:980-984) ride
	// resolvePetPowerRegen below, per power misc value.
	if state.PowerRegenTimer <= 0 {
		state.PowerRegenTimer = petPowerRegenInterval
		if state.UnitFlags2&unitFlag2RegeneratePower != 0 {
			regenPower := state.PowerType
			if regenPower != petPowerTypeEnergy {
				regenPower = petPowerTypeMana
			}
			if int(regenPower) < len(state.Powers) && int(regenPower) < len(state.MaxPowers) &&
				state.Powers[regenPower] < state.MaxPowers[regenPower] {
				base := uint32(0)
				switch regenPower {
				case petPowerTypeEnergy:
					base = 20
				case petPowerTypeMana:
					if time.Since(state.LastManaUse) >= 5*time.Second {
						base = 17
					}
				}
				// Creature::Regenerate (Creature.cpp:980-984): the
				// MOD_POWER_REGEN_PERCENT multiplier and MOD_POWER_REGEN
				// flat folds apply to every power, not just focus. The
				// flat fold still lands under the five-second mana gate,
				// where C++ multiplies a zero base but adds the flat leg.
				add := resolvePetPowerRegen(int32(regenPower), base, powerModifiers)
				if add > 0 {
					value := state.Powers[regenPower] + add
					if value > state.MaxPowers[regenPower] {
						value = state.MaxPowers[regenPower]
					}
					if value != state.Powers[regenPower] {
						state.Powers[regenPower] = value
						if fields == nil {
							fields = make(map[int]uint32, 1)
						}
						fields[unitFieldPower1+int(regenPower)] = value
					}
				}
			}
		}
	} else {
		state.PowerRegenTimer -= diff
	}
	if state.PetType == 1 {
		if state.HappinessTimer <= diff {
			loss := uint32(670)
			if state.InCombat {
				loss = uint32(float32(loss) * 1.5)
			}
			value := uint32(0)
			if state.Powers[4] > loss {
				value = state.Powers[4] - loss
			}
			if value != state.Powers[4] {
				state.Powers[4] = value
				if fields == nil {
					fields = make(map[int]uint32, 2)
				}
				fields[unitFieldPower1+4] = value
			}
			state.HappinessTimer = petHappinessInterval
		} else {
			state.HappinessTimer -= diff
		}
	}
	return state, fields
}

func (s *Server) updatePetRuntime(ctx context.Context, now time.Time, diff time.Duration) {
	if s == nil || diff <= 0 {
		return
	}
	type petUpdate struct {
		mapID        uint32
		instanceID   uint32
		guid         uint64
		ownerGUID    uint64
		x, y, z      float32
		phase        uint32
		currentPower uint32
		fields       map[int]uint32
	}
	updates := make([]petUpdate, 0)
	type petMotionState struct {
		motion     *creatureMotion
		mapID      uint32
		instanceID uint32
	}
	motions := make([]petMotionState, 0)
	seen := make(map[*creatureMotion]struct{})
	s.motionMu.Lock()
	appendMotions := func(motionMap map[uint64]*creatureMotion) {
		for _, motion := range motionMap {
			if motion == nil || motion.PetID == 0 || motion.OwnerGUID == 0 || motion.Health == 0 {
				continue
			}
			if _, ok := seen[motion]; ok {
				continue
			}
			seen[motion] = struct{}{}
			motions = append(motions, petMotionState{motion: motion, mapID: motion.Map, instanceID: motion.InstanceID})
		}
	}
	for _, motionMap := range s.instanceCreatureMotion {
		appendMotions(motionMap)
	}
	s.motionMu.Unlock()
	for _, petMotion := range motions {
		motion := petMotion.motion
		// C++ updates a pet through its owner's cells plus the
		// summon-slot leg (Map.cpp:813, 845-855), so an ownerless pet
		// never ticks; logout removes the pet outright
		// (characters.go removePet/despawnTemporaryGuardian), making an
		// absent owner a leaked motion — skip it unstamped so the
		// motion TTL prune can reap it instead of refreshing forever.
		s.motionMu.Lock()
		ownerGUID := motion.OwnerGUID
		s.motionMu.Unlock()
		if owner := s.findSessionByGUID(ownerGUID); owner == nil || !owner.worldReady.Load() {
			continue
		}
		// TempSummon::Update timed arms (TemporarySummon.cpp:66-170): the
		// guardian despawn sweep runs on the live per-tick pet sweep — pet
		// motions never reach updatePetMotion through updateActiveCreatures
		// (it only steps DB-spawned creatures), so the sweep is shared here.
		if s.checkTempSummonExpiry(ctx, motion, now) {
			continue
		}
		s.motionMu.Lock()
		if s.findCreatureMotionLocked(petMotion.mapID, petMotion.instanceID, motion.GUID) != motion || motion.Health == 0 {
			s.motionMu.Unlock()
			continue
		}
		focusDue := motion.PowerType == petPowerTypeFocus && motion.FocusRegenTimer > 0 && motion.FocusRegenTimer <= diff
		// The 2s power tick fires on the call where PowerRegenTimer is
		// already spent (advancePetRuntime checks <= 0 at entry), so its
		// aura folds need the modifiers gathered on that call too.
		powerDue := motion.PowerRegenTimer <= 0
		guid := motion.GUID
		s.motionMu.Unlock()
		var modifiers []PetFocusModifier
		if focusDue || powerDue {
			modifiers = s.petPowerRegenAuraModifiers(petMotion.mapID, petMotion.instanceID, guid)
		}
		s.motionMu.Lock()
		if s.findCreatureMotionLocked(petMotion.mapID, petMotion.instanceID, guid) != motion || motion.Health == 0 {
			s.motionMu.Unlock()
			continue
		}
		prunePetSpellCooldowns(motion, now)
		motion.Refreshed = now
		state := PetRuntimeState{PetType: motion.PetType, PowerType: motion.PowerType, UnitFlags2: motion.UnitFlags2, Powers: motion.Powers, MaxPowers: motion.MaxPowers, FocusRegenTimer: motion.FocusRegenTimer, PowerRegenTimer: motion.PowerRegenTimer, LastManaUse: motion.LastManaUse, HappinessTimer: motion.HappinessTimer, InCombat: motion.InCombat || motion.UnitFlags&unitFlagInCombat != 0}
		var fields map[int]uint32
		if focusDue || powerDue {
			state, fields = AdvancePetRuntimeWithAuras(state, diff, s.Config.FocusRate, modifiers)
		} else {
			state, fields = AdvancePetRuntime(state, diff, s.Config.FocusRate)
		}
		motion.Powers = state.Powers
		if _, ok := fields[unitFieldPower1+0]; ok {
			motion.Mana = motion.Powers[0]
		}
		motion.FocusRegenTimer = state.FocusRegenTimer
		motion.PowerRegenTimer = state.PowerRegenTimer
		motion.HappinessTimer = state.HappinessTimer
		motion.Happiness = state.Powers[4]
		if len(fields) != 0 {
			currentPower := uint32(0)
			if motion.PowerType < uint32(len(motion.Powers)) {
				currentPower = motion.Powers[motion.PowerType]
			}
			updates = append(updates, petUpdate{mapID: petMotion.mapID, instanceID: petMotion.instanceID, guid: motion.GUID, ownerGUID: motion.OwnerGUID, currentPower: currentPower, fields: fields, x: motion.X, y: motion.Y, z: motion.Z, phase: motion.PhaseMask})
		}
		s.motionMu.Unlock()
	}
	for _, update := range updates {
		s.broadcastCreatureValuesUpdateInInstance(update.mapID, update.instanceID, update.guid, update.fields)
		for powerType := uint32(0); powerType < 7; powerType++ {
			power, ok := update.fields[unitFieldPower1+int(powerType)]
			if !ok {
				continue
			}
			packet := protocol.NewBuffer(packedGUIDSize(update.guid) + 5)
			packet.WritePackedGUID(update.guid)
			packet.WriteU8(uint8(powerType))
			packet.WriteU32(power)
			s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeSMSG_POWER_UPDATE), packet.Bytes(), update.mapID, update.instanceID, update.x, update.y, update.z, update.phase)
		}
		// Pet power for the party frame rides the 5s SMSG_PARTY_MEMBER_STATS
		// delta flush (flushGroupMemberStats, mirroring Unit::SetPower's
		// GROUP_UPDATE_FLAG_PET_CUR_POWER arm on the owner's mask,
		// Unit.cpp:9645) — C++ never pushes it immediately.
	}
	// Player::Update (Player.cpp:1359-1361): a live pet beyond the map
	// visibility range from its owner, and not possessed, is dismissed
	// (RemovePet NOT_IN_SLOT, reagents return) instead of lingering.
	for _, petMotion := range motions {
		motion := petMotion.motion
		s.motionMu.Lock()
		m := s.findCreatureMotionLocked(petMotion.mapID, petMotion.instanceID, motion.GUID)
		if m == nil || m.Health == 0 {
			s.motionMu.Unlock()
			continue
		}
		ownerGUID, possessed := m.OwnerGUID, m.Possessed
		x, y, z := creatureSplinePosition(m, time.Now())
		s.motionMu.Unlock()
		owner := s.findSessionByGUID(ownerGUID)
		if owner == nil || owner.player == nil || !owner.worldReady.Load() || owner.player.PetGUID != motion.GUID {
			continue
		}
		if owner.player.Map != petMotion.mapID || owner.player.InstanceID != petMotion.instanceID || possessed {
			continue
		}
		if distance3D(x, y, z, owner.player.X, owner.player.Y, owner.player.Z) <= s.visibilityRangeForMap(owner.player.Map) {
			continue
		}
		// TempSummon::Update (TemporarySummon.cpp:66-170) has no
		// owner-distance arm: a spell-duration guardian outlives its
		// owner at range, unlike the genuine pet RemovePet dismisses.
		if owner.activePetIsTemporaryGuardian(ctx) {
			continue
		}
		owner.removePet(ctx, petSaveNotInSlot, true)
	}
}
