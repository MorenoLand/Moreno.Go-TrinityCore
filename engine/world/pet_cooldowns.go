package world

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

func (s *session) registerPetMotion(ctx context.Context, petGUID uint64, petID uint32, petType uint8, entry, level, faction, health, maxHealth, mana, maxMana uint32, attributes [5]uint32, happiness, experience, nextLevelXP uint32, reactState uint8, combatReach float32, x, y, z, orientation float32) {
	if s == nil || s.server == nil || s.player == nil || petGUID == 0 || petID == 0 {
		return
	}
	var spells, autocast []uint32
	if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		cdb := s.server.CharactersStore.DB
		if rows, err := cdb.QueryContext(ctx, "SELECT spell, active FROM pet_spell WHERE guid = ? ORDER BY spell", petID); err == nil {
			for rows.Next() {
				var spellID uint32
				var active uint8
				if rows.Scan(&spellID, &active) == nil && spellID > 0 {
					spells = append(spells, spellID)
					// pet_spell.active stores the ActiveStates byte
					// (Pet.cpp:1194-1196) and Pet::addSpell re-arms
					// autocast only for ACT_ENABLED (Pet.cpp:
					// 1471-1472): ACT_DISABLED (0x81) and ACT_PASSIVE
					// (0x01) are both nonzero and must not autocast
					// after a resummon.
					if active == petActionEnabled {
						autocast = append(autocast, spellID)
					}
				}
			}
			_ = rows.Close()
		}
		// Pet::CleanupActionBar (Pet.cpp:1604-1618): a bar slot left
		// ACT_ENABLED re-arms autocast at load even when
		// pet_spell.active disagrees. The unknown-spell bar-clearing
		// arm is display-side (normalizePetActionBarSlot).
		var abdata string
		if err := cdb.QueryRowContext(ctx, "SELECT COALESCE(abdata, '') FROM character_pet WHERE id = ?", petID).Scan(&abdata); err == nil {
			if tokens := strings.Fields(abdata); len(tokens) == 20 {
				for i := 0; i < 10; i++ {
					t, tErr := strconv.ParseUint(tokens[i*2], 10, 8)
					a, aErr := strconv.ParseUint(tokens[i*2+1], 10, 32)
					if tErr != nil || aErr != nil || uint8(t) != petActionEnabled || a == 0 {
						continue
					}
					known, already := false, false
					for _, sp := range spells {
						if sp == uint32(a) {
							known = true
						}
					}
					for _, sp := range autocast {
						if sp == uint32(a) {
							already = true
						}
					}
					if known && !already {
						autocast = append(autocast, uint32(a))
					}
				}
			}
		}
	}
	powerType := uint32(0)
	powers, maxPowers := [7]uint32{}, [7]uint32{}
	powers[0], maxPowers[0] = mana, maxMana
	if petType == 1 {
		powerType = 2
		powers[2], maxPowers[2] = petFocusMax, petFocusMax
		powers[4], maxPowers[4] = happiness, petHappinessMax
	}
	// Pet::InitStatsForLevel (Pet.cpp:930-939): DK ghouls and risen allies
	// (IsPetGhoul / IsRisenAlly, TemporarySummon.h:81-82) display
	// POWER_ENERGY with a full bar (SetFullPower(POWER_ENERGY)); the
	// create value is 100 (Unit::GetCreatePowerValue, Unit.cpp:9686-9688).
	// Ghoul spells pay energy costs from Powers[3] via petSpellPowerState.
	if entry == 26125 || entry == 30230 {
		powerType = petPowerTypeEnergy
		powers[petPowerTypeEnergy], maxPowers[petPowerTypeEnergy] = petEnergyMax, petEnergyMax
	}
	minDamage, maxDamage := float32(maxUint32(level*2, 5)), float32(maxUint32(level*3, 10))
	if petType == 1 {
		minDamage, maxDamage = float32(level-level/4), float32(level+level/4)
		// Guardian::UpdateDamagePhysical's happiness leg (StatSystem.cpp:1521-1534).
		mod := petHappinessDamageMod(happiness)
		minDamage, maxDamage = minDamage*mod, maxDamage*mod
	}
	walkRate, runRate := float32(1.0), float32(1.14286)
	var creatureType uint32
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var walkSpeed, runSpeed float64
		var ctype int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(speed_walk, 1), COALESCE(speed_run, 1.14286), COALESCE(type, 0) FROM creature_template WHERE entry = ?", entry).Scan(&walkSpeed, &runSpeed, &ctype); err == nil {
			walkRate, runRate = normalizeTemplateWalkRate(float32(walkSpeed)), normalizeTemplateRunRate(float32(runSpeed))
			creatureType = uint32(uint8(ctype)) // template type is uint8 (ObjectMgr.cpp:562)
		}
	}
	motion := &creatureMotion{GUID: petGUID, Entry: entry, LootMode: lootModeDefault, Map: s.player.Map, InstanceID: s.player.InstanceID, HomeX: x, HomeY: y, HomeZ: z, X: x, Y: y, Z: z, Orientation: orientation, Speed: creatureWalkVelocity(float64(walkRate)), RunSpeed: creatureRunVelocity(float64(runRate)), BaseWalkRate: walkRate, BaseRunRate: runRate, Faction: faction, Level: level, UnitFlags: unitFlagPlayerControlled, UnitFlags2: unitFlag2RegeneratePower, AttackTime: 2000, RangedAttackTime: 2000, CombatReach: combatReach, Health: health, MaxHealth: maxHealth, Mana: mana, MaxMana: maxMana, PowerType: powerType, Powers: powers, MaxPowers: maxPowers, PetID: petID, PetType: petType, PetNextLevelXP: nextLevelXP, FocusRegenTimer: 4 * time.Second, HappinessTimer: 7500 * time.Millisecond, Happiness: happiness, Experience: experience, OwnerGUID: s.playerGUID, Spells: spells, SpellCooldowns: make(map[uint32]time.Time), SpellCategoryCooldowns: make(map[uint32]time.Time), SpellCooldownCategories: make(map[uint32]uint32), SpellCooldownCategoryEnds: make(map[uint32]time.Time), CreatureType: creatureType, PetCommand: PetCommandFollow, PetReact: reactState, AutocastSpells: autocast, MinDamage: minDamage, MaxDamage: maxDamage, Refreshed: time.Now(), PhaseMask: s.currentPlayerPhaseMask()}
	// Pet : Guardian : Minion (Pet.cpp:43-57): a true pet carries
	// UNIT_MASK_GUARDIAN and UNIT_MASK_MINION alongside UNIT_MASK_PET.
	seedCreatureSpeedBanks(motion)
	motion.IsGuardian = true
	motion.IsMinion = true
	motion.CharmInfoExists = true // Pet ctor InitCharmInfo (Pet.cpp:56)
	motion.Stats = attributes
	s.loadPetCooldowns(ctx, petID, motion)
	s.server.motionMu.Lock()
	s.server.motionMapLocked(s.player.Map, s.player.InstanceID)[petGUID] = motion
	s.server.motionMu.Unlock()
	// Eluna pet fire-site gap (checkpoint 2026-10-18): player-pet and
	// guardian motions never received creature events on this
	// direct-construction funnel — event 1 (engage), event 2 (leave
	// combat), event 5 (spawn) and event 22 (summoned) had no fire sites
	// for pets (only events 8/14 fired). C++ fires JustRespawned (On_Reset
	// then OnSpawn, CreatureHooks.cpp:210-216) and IsSummonedBy (OnSummoned
	// with the summoner, CreatureHooks.cpp:86-94) for Eluna-driven pets.
	// fireCreatureSpawned mirrors JustRespawned (reset + spawn, both
	// binding families); the summon fires after the unlock since Lua
	// handlers lock motionMu on demand.
	s.server.triggerInstanceCreatureCreate(motion)
	s.server.fireCreatureSpawned(ctx, motion)
	s.server.fireCreaturePetSummoned(ctx, motion, s.luaPlayer())
}

func (s *session) loadPetCooldowns(ctx context.Context, petID uint32, motion *creatureMotion) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || motion == nil {
		return
	}
	now := time.Now()
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT spell, categoryId, time, categoryEnd FROM pet_spell_cooldown WHERE guid = ? AND time > ? ORDER BY spell", petID, now.Unix())
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var spellID, categoryID uint32
		var spellEnd, categoryEnd int64
		if rows.Scan(&spellID, &categoryID, &spellEnd, &categoryEnd) != nil {
			continue
		}
		if spellID != 0 && spellEnd > now.Unix() {
			motion.SpellCooldowns[spellID] = time.Unix(spellEnd, 0)
			if categoryID != 0 {
				motion.SpellCooldownCategories[spellID] = categoryID
				motion.SpellCooldownCategoryEnds[spellID] = time.Unix(categoryEnd, 0)
			}
		}
		if categoryID != 0 && categoryEnd > now.Unix() {
			motion.SpellCategoryCooldowns[categoryID] = time.Unix(categoryEnd, 0)
		}
	}
}

// petSpellCooldownReady mirrors SpellHistory::IsReady (SpellHistory.cpp)
// for a pet caster: the spell is ready when neither its own recovery entry
// nor its category entry is still running. C++ checks the per-spell
// cooldown first, then the category cooldown
// (SpellHistory::IsReady, SpellHistory.cpp:498-512).
func (s *Server) petSpellCooldownReady(motion *creatureMotion, spell wotlk.Spell, now time.Time) bool {
	if s == nil || motion == nil {
		return true
	}
	if creatureSchoolLocked(motion, spell) {
		return false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	// Prune before reading: C++'s per-tick Update (SpellHistory.cpp:141-158
	// via Unit.cpp:3018) erases expired entries and their shared category
	// entry (EraseCooldown) ahead of every HasCooldown consult, so a
	// same-category entry expiring after the holder was set frees the
	// category here too; recordPetSpellCooldown only prunes on write.
	prunePetSpellCooldowns(motion, now)
	if end, ok := motion.SpellCooldowns[spell.ID]; ok && end.After(now) {
		return false
	}
	if spell.Category != 0 {
		if end, ok := motion.SpellCategoryCooldowns[spell.Category]; ok && end.After(now) {
			return false
		}
		if end, ok := motion.SpellCooldownCategoryEnds[spell.ID]; ok && end.After(now) {
			return false
		}
	}
	return true
}

func prunePetSpellCooldowns(motion *creatureMotion, now time.Time) {
	if motion == nil {
		return
	}
	for categoryID, categoryEnd := range motion.SpellCategoryCooldowns {
		if categoryEnd.Before(now) {
			delete(motion.SpellCategoryCooldowns, categoryID)
		}
	}
	for spellID, cooldownEnd := range motion.SpellCooldowns {
		if !cooldownEnd.Before(now) {
			continue
		}
		if categoryID := motion.SpellCooldownCategories[spellID]; categoryID != 0 {
			delete(motion.SpellCategoryCooldowns, categoryID)
		}
		delete(motion.SpellCooldowns, spellID)
		delete(motion.SpellCooldownCategories, spellID)
		delete(motion.SpellCooldownCategoryEnds, spellID)
	}
}

func petCooldownMilliseconds(end, now time.Time) uint32 {
	remaining := end.Sub(now).Milliseconds()
	if remaining <= 0 {
		return 0
	}
	if remaining > int64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(remaining)
}

func ResolvePetCooldownEnds(now time.Time, spellRecovery, categoryRecovery uint32) (time.Time, time.Time, bool) {
	if spellRecovery == 0 && categoryRecovery == 0 {
		return time.Time{}, time.Time{}, false
	}
	spellEnd := now
	if spellRecovery > 0 {
		spellEnd = now.Add(time.Duration(spellRecovery) * time.Millisecond)
	}
	categoryEnd := time.Time{}
	if categoryRecovery > 0 {
		categoryEnd = now.Add(time.Duration(categoryRecovery) * time.Millisecond)
		if spellRecovery == 0 {
			spellEnd = categoryEnd
		}
	}
	return spellEnd, categoryEnd, true
}

// recordPetSpellCooldown mirrors SpellHistory::StartCooldown
// (SpellHistory.cpp:306-361) for a pet caster: the owner player is the
// modOwner (Object.cpp:2246), so SPELLMOD_COOLDOWN folds over both the
// spell cooldown and the category cooldown (the category fold skipped
// when ATTR6_IGNORE_CATEGORY_COOLDOWN_MODS is set), with the negative
// clamp after the fold, like the player path's startRealSpellCooldown.
// The SPELL_AURA_MOD_COOLDOWN arm stays out: C++ reads it off the pet
// itself (GetTotalAuraModifier on _owner) and Go has no pet-side aura
// total; the only aura of that type is 24818 Noxious Breath, not a pet
// spell. The shoot arm (:308-311, category 76 / auto-repeat ranged
// attack time) is ported below: the motion carries the template
// RangeAttackTime (Creature.cpp:589, SetAttackTime(RANGED_ATTACK)).
func (s *session) recordPetSpellCooldown(motion *creatureMotion, spell wotlk.Spell, now time.Time) {
	if s == nil || s.server == nil || motion == nil {
		return
	}
	categoryID, categoryRecovery := spell.Category, spell.CategoryRecoveryTime
	cooldownMs, categoryCooldownMs := int32(spell.RecoveryTime), int32(categoryRecovery)
	// SpellHistory::StartCooldown (SpellHistory.cpp:308-311): a
	// zero-cooldown shoot-category (76) or auto-repeat ranged spell other
	// than Auto Shot (75) takes the ranged attack time as its cooldown.
	// The ranged-haste fold has no creature model (the shared
	// creatureAttackTimeFactor folds melee-only auras), so the raw
	// template value applies.
	if cooldownMs <= 0 && categoryCooldownMs <= 0 && (categoryID == 76 || (spell.AttributesEx1&spellAttr2AutorepeatFlag != 0 && spell.ID != 75)) {
		if motion.RangedAttackTime > 0 {
			cooldownMs = int32(motion.RangedAttackTime)
		}
	}
	if cooldownMs >= 0 {
		cooldownMs = s.applySpellMod(spell, spellModCooldown, cooldownMs)
	}
	if categoryCooldownMs >= 0 && spell.AttributesEx6&spellAttr6IgnoreCategoryCooldownMods == 0 {
		categoryCooldownMs = s.applySpellMod(spell, spellModCooldown, categoryCooldownMs)
	}
	if cooldownMs < 0 {
		cooldownMs = 0
	}
	if categoryCooldownMs < 0 {
		categoryCooldownMs = 0
	}
	cooldownEnd, categoryEnd, hasCooldown := ResolvePetCooldownEnds(now, uint32(cooldownMs), uint32(categoryCooldownMs))
	if !hasCooldown {
		s.server.motionMu.Lock()
		motion.LastSpell = now
		s.server.motionMu.Unlock()
		return
	}
	s.server.motionMu.Lock()
	prunePetSpellCooldowns(motion, now)
	if motion.SpellCooldowns == nil {
		motion.SpellCooldowns = make(map[uint32]time.Time)
	}
	if motion.SpellCooldownCategories == nil {
		motion.SpellCooldownCategories = make(map[uint32]uint32)
	}
	if motion.SpellCooldownCategoryEnds == nil {
		motion.SpellCooldownCategoryEnds = make(map[uint32]time.Time)
	}
	motion.SpellCooldowns[spell.ID] = cooldownEnd
	if categoryID != 0 {
		motion.SpellCooldownCategories[spell.ID] = categoryID
		motion.SpellCooldownCategoryEnds[spell.ID] = categoryEnd
	} else {
		delete(motion.SpellCooldownCategories, spell.ID)
		delete(motion.SpellCooldownCategoryEnds, spell.ID)
	}
	if categoryID != 0 && !categoryEnd.IsZero() {
		if motion.SpellCategoryCooldowns == nil {
			motion.SpellCategoryCooldowns = make(map[uint32]time.Time)
		}
		motion.SpellCategoryCooldowns[categoryID] = categoryEnd
	}
	motion.LastSpell = now
	s.server.motionMu.Unlock()
}

// triggerPetGlobalCooldown mirrors Spell::TriggerGlobalCooldown
// (Spell.cpp:8232-8261) for a pet/charmed caster: the cooldown is keyed by
// the spell's StartRecoveryCategory (SpellHistory::AddGlobalCooldown,
// SpellHistory.cpp:591-594). The haste-scaling arm (8249-8258) has no Go
// bridge — the pet's UNIT_MOD_CAST_SPEED is unmodeled (pet_combat.go:1547);
// the 1000..1500 clamp only applies inside that arm, so the raw
// StartRecoveryTime is recorded. SPELLMOD_GLOBAL_COOLDOWN folds through the
// owner player in C++ (Object.cpp:2246); Go leaves it unapplied here, the
// same gap the player path documents (gcd.go:31).
func (s *Server) triggerPetGlobalCooldown(motion *creatureMotion, spell wotlk.Spell, now time.Time) {
	if s == nil || motion == nil || spell.StartRecoveryCategory == 0 {
		return
	}
	gcdMs := int64(spell.StartRecoveryTime)
	if gcdMs == 0 {
		return
	}
	s.motionMu.Lock()
	if motion.GCDCooldowns == nil {
		motion.GCDCooldowns = make(map[uint32]time.Time)
	}
	for category, end := range motion.GCDCooldowns {
		if !end.After(now) {
			delete(motion.GCDCooldowns, category)
		}
	}
	motion.GCDCooldowns[spell.StartRecoveryCategory] = now.Add(time.Duration(gcdMs) * time.Millisecond)
	s.motionMu.Unlock()
}

// petGlobalCooldownActive mirrors SpellHistory::HasGlobalCooldown
// (SpellHistory.cpp:585-589): the lookup is keyed by the spell's own
// StartRecoveryCategory.
func (s *Server) petGlobalCooldownActive(motion *creatureMotion, spell wotlk.Spell, now time.Time) bool {
	if s == nil || motion == nil {
		return false
	}
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	end, ok := motion.GCDCooldowns[spell.StartRecoveryCategory]
	return ok && end.After(now)
}

// resetPetSpellCooldownCheat mirrors the cheat arm of Spell::_cast's modOwner
// tail (Spell.cpp:3517-3522) for a pet caster: GetSpellModOwner returns the
// owner player for pets (Object.cpp:2246 — only Pet objects carry
// UNIT_MASK_PET, Pet.cpp:49), and with .cheat cooldown on that player the
// just-cast spell's own RecoveryTime cooldown entry on the original caster
// (the pet) is erased. Erasing it also erases _categoryCooldowns[CategoryId]
// (EraseCooldown, SpellHistory.h:140-144), so a surviving entry of the reset
// spell's category loses its category arm — mirrored by deleting the shared
// category entry for the reset spell's stored category. SMSG_CLEAR_COOLDOWN
// (spell id then caster guid) goes to the owner player, which is this session. The
// SetSpellModTakingSpell(this, false) arm of the same block has no reader
// on the pet path — the Go pet path has no spell-mod-taking model
// (documented standing gap) — so it stays unbridged. Runs for triggered
// casts too: the C++ block carries no triggered exemption.
func (s *session) resetPetSpellCooldownCheat(motion *creatureMotion, spellID uint32) {
	if s == nil || s.player == nil || s.player.ActiveCheats&cheatCooldown == 0 {
		return
	}
	if motion == nil || s.server == nil {
		return
	}
	s.server.motionMu.Lock()
	_, removed := motion.SpellCooldowns[spellID]
	if removed {
		categoryID := motion.SpellCooldownCategories[spellID]
		delete(motion.SpellCooldowns, spellID)
		delete(motion.SpellCooldownCategories, spellID)
		delete(motion.SpellCooldownCategoryEnds, spellID)
		if categoryID != 0 {
			delete(motion.SpellCategoryCooldowns, categoryID)
		}
	}
	s.server.motionMu.Unlock()
	if !removed {
		return
	}
	buf := protocol.NewBuffer(4 + 8)
	buf.WriteU32(spellID)
	buf.WriteU64(motion.GUID)
	_ = s.write(uint16(protocol.OpcodeSMSG_CLEAR_COOLDOWN), buf.Bytes(), true)
}
