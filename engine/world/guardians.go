package world

import (
	"context"
	"math"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	petTypeNone        uint8  = 4 // MAX_PET_TYPE: a guardian that is no Pet
	powerEnergyType    uint32 = 3
	runeWeaponEntry    uint32 = 27893
	spiritWolfEntry    uint32 = 29264
	spiritHuntAura     uint32 = 58877
	mirrorImageEntry   uint32 = 31216
	guardianScatter           = 5.0
	runeWeaponDisplay  uint32 = 11686
	runeWeaponNoWeapon uint32 = 1126
)

// isPlainGuardian is a Guardian that is no Pet and no saved character pet.
func isPlainGuardian(m *creatureMotion) bool {
	return m != nil && m.IsGuardian && !motionIsPet(m)
}

// guardianRunsPetAI is PetAI::Permissible for a player's controllable guardian (PetAI.cpp:33-43): a scripted one keeps its own AI.
func guardianRunsPetAI(m *creatureMotion) bool {
	return isPlainGuardian(m) && m.CharmInfoExists && m.OwnerGUID != 0 && m.OwnerGUID>>48 == 0 && m.ScriptName == "" && (m.AIName == "" || m.AIName == "PetAI")
}

func minionFollowAngle(m *creatureMotion) float32 {
	if m.FollowAngleKnown {
		return m.FollowAngle
	}
	return float32(math.Pi / 2)
}

func summonPropertiesCount(props wotlk.SummonProperties, value int32) uint32 {
	switch props.ID {
	case 64, 61, 1101, 66, 648, 2301, 1061, 1261, 629, 181, 715, 1562, 833, 1161, 713:
		if value > 0 {
			return uint32(value)
		}
	}
	return 1
}

// followOwnerOnSpawn is CreatureAI::JustAppeared for a guardian (CreatureAI.cpp:186-206). Callers must not hold motionMu.
func (s *Server) followOwnerOnSpawn(m *creatureMotion) {
	if m.VehicleGUID == 0 && !m.InCombat && !guardianRunsPetAI(m) {
		s.armCreatureFollow(m, creatureCharmerOrOwnerGUID(m), petFollowDist, minionFollowAngle(m))
	}
}

// initGuardianStatsForLevel is Guardian::InitStatsForLevel for a guardian that is no Pet (Pet.cpp:848-1117). owner is nil for a creature owner. Callers must not hold motionMu.
func (s *Server) initGuardianStatsForLevel(ctx context.Context, m *creatureMotion, level uint32, owner *session) {
	if s == nil || m == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	level = max(level, 1)
	entry, lvl := m.Entry, float64(level)
	template := s.loadCreatureStatsAtLevel(ctx, entry, level)
	health, mana, armor := float64(template.MaxHealth), float64(template.Mana), lvl*50
	stats := [5]uint32{22, 22, 25, 28, 27}
	var hp, mp, arm, str, agi, sta, inte, spi int64
	known := s.WorldStore.DB.QueryRowContext(ctx, "SELECT hp, mana, armor, str, agi, sta, inte, spi FROM pet_levelstats WHERE creature_entry = ? AND level <= ? ORDER BY level DESC LIMIT 1", entry, level).Scan(&hp, &mp, &arm, &str, &agi, &sta, &inte, &spi) == nil
	if known {
		health, mana, stats = float64(hp), float64(mp), [5]uint32{uint32(str), uint32(agi), uint32(sta), uint32(inte), uint32(spi)}
		if arm > 0 {
			armor = float64(arm)
		}
	}
	bonus := func(mask uint32, factor float64) float64 {
		if owner == nil {
			return 0
		}
		return float64(owner.spellBaseDamageBonusDone(mask)) * factor
	}
	weaponDamage := func(weaponLevel uint32) (float64, float64) {
		var weapon float64
		_ = s.WorldStore.DB.QueryRowContext(ctx, "SELECT CASE WHEN ct.exp >= 2 THEN cls.damage_exp2 WHEN ct.exp = 1 THEN cls.damage_exp1 ELSE cls.damage_base END FROM creature_template ct JOIN creature_classlevelstats cls ON cls.class = ct.unit_class AND cls.level = ? WHERE ct.entry = ?", weaponLevel, entry).Scan(&weapon)
		return weapon, weapon * 1.5
	}
	quarter, half := float64(level/4), float64(level/2)
	attackTime, minDamage, maxDamage, extraStamina, display := uint32(2000), lvl-quarter, lvl+quarter, 0.0, uint32(0)
	fallback := func(healthValue, manaValue float64) {
		if !known {
			health = healthValue
			if manaValue > 0 {
				mana = manaValue
			}
		}
	}
	switch entry {
	case 1964: // force of nature
		fallback(30+30*lvl, 0)
		nature := bonus(1<<3, 0.15)
		minDamage, maxDamage = lvl*2.5-half+nature, lvl*2.5+half+nature
	case 15352: // earth elemental
		fallback(100+120*lvl, 0)
	case 15438: // fire elemental
		fallback(40*lvl, 28+10*lvl)
		minDamage, maxDamage = lvl*3, lvl*5
	case 19668: // shadowfiend
		fallback(28+30*lvl, 28+10*lvl)
		shadow := math.Trunc(bonus(1<<5, 0.3))
		minDamage, maxDamage = lvl*3+shadow, lvl*5+shadow
	case 19833: // venomous snake
		minDamage, maxDamage = half-25, half-18
	case 19921: // viper
		minDamage, maxDamage = half-10, half
	case spiritWolfEntry:
		fallback(30*lvl, 0)
		attackTime, minDamage, maxDamage = template.AttackTime, lvl*3, lvl*5
		armor = 0
		if owner != nil && owner.player != nil {
			armor = float64(owner.player.Armor) * 0.35
			if len(owner.player.Stats) > 2 {
				extraStamina = float64(owner.player.Stats[2]) * 0.3
			}
		}
	case mirrorImageEntry:
		fallback(28+10*lvl, 28+30*lvl)
		if owner != nil && owner.player != nil {
			display = playerLuaDisplayID(owner, owner.player)
		}
		minDamage, maxDamage = weaponDamage(m.Level)
	case 27829: // ebon gargoyle
		fallback(28+30*lvl, 28+10*lvl)
	case 28017: // bloodworm
		health = 4 * lvl
		minDamage, maxDamage = lvl-30-quarter, lvl-30+quarter
	case 510: // water elemental
		minDamage, maxDamage = weaponDamage(m.Level)
	default:
		minDamage, maxDamage = weaponDamage(level)
	}
	stamina, intellect := extraStamina, 0.0
	if owner != nil && owner.player != nil && len(owner.player.Stats) > 3 {
		stamina += float64(owner.player.Stats[2]) * owner.petOwnerStaminaScale(entry, petTypeNone, 0)
		intellect = float64(owner.player.Stats[3]) * owner.petOwnerIntellectScale()
	}
	health += math.Trunc(stamina) * petHealthMultiplicator(entry)
	mana += math.Trunc(intellect) * petManaMultiplicator(entry)
	stats[2] += uint32(extraStamina)
	s.motionMu.Lock()
	defer s.motionMu.Unlock()
	m.PetType, m.Level, m.LevelKnown = petTypeNone, level, true
	m.Stats, m.Armor = stats, uint32(max(armor, 0))
	m.MaxHealth = uint32(max(health, 1))
	m.Health, m.BaseMaxHealth = m.MaxHealth, m.MaxHealth
	m.MaxMana = uint32(max(mana, 0))
	m.Mana, m.BaseMaxPowers[0] = m.MaxMana, m.MaxMana
	m.Powers[0], m.MaxPowers[0], m.PowerType = m.MaxMana, m.MaxMana, 0
	if entry == 26125 || entry == 30230 {
		m.PowerType, m.Powers[powerEnergyType], m.MaxPowers[powerEnergyType] = powerEnergyType, petEnergyMax, petEnergyMax
	}
	m.AttackTime, m.RangedAttackTime = attackTime, 2000
	m.MinDamage, m.MaxDamage = float32(minDamage), float32(maxDamage)
	m.WeaponMinDamage, m.WeaponMaxDamage = m.MinDamage, m.MaxDamage
	m.AttackPower, m.AttackPowerDamage = 0, 0
	if display != 0 {
		m.DisplayID = display
	}
}

// replaceSummonSlot is the summon slot part of TempSummon::InitStats (TemporarySummon.cpp:204-221). Callers must not hold motionMu.
func (s *Server) replaceSummonSlot(ctx context.Context, m *creatureMotion, slot uint32) {
	if slot == 0 {
		return
	}
	var old []*creatureMotion
	s.motionMu.Lock()
	for _, other := range s.motionMapLocked(m.Map, m.InstanceID) {
		if other != m && other.SummonSlot == slot && other.CreatedByGUID == m.CreatedByGUID {
			old = append(old, other)
		}
	}
	m.SummonSlot = slot
	s.motionMu.Unlock()
	for _, other := range old {
		s.expireTempSummonGuardian(ctx, other)
	}
}

// petSlotGUID is Unit::GetPetGUID: a guardian that only took over the summon field and the bar is not the pet.
func (s *session) petSlotGUID() uint64 {
	if s.player.PetGUID == s.barGuardianGUID {
		return 0
	}
	return s.player.PetGUID
}

// setGuardianMinion is Unit::SetMinion for a player's guardian (Unit.cpp:6038-6100): it takes the pet slot from a pet of another kind.
func (s *session) setGuardianMinion(ctx context.Context, m *creatureMotion, spell wotlk.Spell, props wotlk.SummonProperties) {
	if summonPropertiesControllableGuardian(props) {
		if props.Control == summonCategoryPet {
			old := s.findCreatureMotion(s.petSlotGUID())
			if old != nil && old != m && (motionIsPet(old) || old.Entry != m.Entry) {
				s.unsummonPet(ctx, petSaveNotInSlot)
				old = nil
			}
			if old == nil {
				s.player.PetGUID, s.player.PetNumber, s.barGuardianGUID = m.GUID, 0, 0
			}
		} else if s.findCreatureMotion(s.player.PetGUID) == nil {
			s.player.PetGUID, s.player.PetNumber, s.barGuardianGUID = m.GUID, 0, m.GUID
		}
	}
	if s.server.spellIsCooldownStartedOnEvent(spell) {
		s.startSpellCooldownOnHold(ctx, spell, 0)
	}
}

// guardianLevel is the level of Spell::SummonGuardian (SpellEffects.cpp:5470-5478): an engineering item goes by the engineering skill.
func (s *session) guardianLevel(ctx context.Context, castItemEntry uint32) uint32 {
	level := uint32(s.player.Level)
	if castItemEntry == 0 || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return level
	}
	var skill uint32
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT RequiredSkill FROM item_template WHERE entry = ?", castItemEntry).Scan(&skill); err == nil && skill == skillEngineering {
		if value := s.playerSkillTotalValue(skillEngineering); value > 0 {
			return uint32(uint8(value / 5))
		}
	}
	return level
}

// summonGuardians is Spell::SummonGuardian for a player caster (SpellEffects.cpp:5461-5523).
func (s *session) summonGuardians(ctx context.Context, spell wotlk.Spell, eff wotlk.SpellEffect, dest sessionDestSnapshot, props wotlk.SummonProperties, castItemEntry uint32) {
	if s.player == nil || s.server == nil || s.server.Data == nil || eff.MiscValue <= 0 {
		return
	}
	var duration int32
	if spell.DurationIndex > 0 {
		if value, ok, err := s.server.Data.SpellDuration(spell.DurationIndex, uint32(s.player.Level)); err == nil && ok && value > 0 {
			duration = value
		}
	}
	duration = max(s.applySpellMod(spell, spellModDuration, duration), 0)
	summonType := uint8(tempSummonDeadDespawn)
	if duration > 0 {
		summonType = uint8(tempSummonTimedDespawn)
	}
	x, y, z := s.player.X, s.player.Y, s.player.Z
	if dest.Has {
		x, y, z = dest.X, dest.Y, dest.Z
	}
	hover, collision := float32(0), terrainDefaultCollisionHeight
	if s.player.Hovering {
		hover = 1.0
	}
	if height, ok, err := playerCollisionHeightFor(s); err == nil && ok {
		collision = height
	}
	guardian, minion := summonPropertiesMasks(props)
	controllable := guardian && summonPropertiesControllableGuardian(props)
	level, weapon := s.guardianLevel(ctx, castItemEntry), uint32(0)
	if uint32(eff.MiscValue) == runeWeaponEntry {
		_, entry, _, _ := s.equippedItemInfo(ctx, 15)
		weapon = uint32(max(entry, 0))
	}
	origin := tempSummonOrigin{Map: s.player.Map, InstanceID: s.player.InstanceID, GUID: s.playerGUID, X: s.player.X, Y: s.player.Y, Z: s.player.Z, O: s.player.Orientation, Reach: float64(s.player.CombatReach), CreatedBySpell: spell.ID}
	origin.InitStats = func(m *creatureMotion) {
		s.server.replaceSummonSlot(ctx, m, props.Slot)
		faction := props.Faction
		if minion || props.Control == summonCategoryAlly {
			faction = s.effectiveFactionTemplate(s.player.Race)
		}
		s.server.motionMu.Lock()
		m.IsGuardian, m.IsMinion, m.CharmInfoExists = guardian, minion, controllable
		if faction != 0 {
			m.Faction, m.FactionKnown = faction, true
		}
		if minion {
			m.ReactState, m.PetReact, m.ReactStateKnown, m.PetCommand = creatureReactAggressive, PetReactAggressive, true, PetCommandFollow
			m.UnitFlags |= unitFlagPlayerControlled
			m.UnitFlagsKnown, m.ControlledByPlayer = true, true
			m.PVPFlags, m.PVPFlagsKnown = s.player.PVPFlags, true
			if dest.Has {
				m.FollowAngle, m.FollowAngleKnown = normalizeScriptAngle(float32(math.Atan2(float64(m.Y-s.player.Y), float64(m.X-s.player.X)))), true
			}
		}
		if m.Entry == runeWeaponEntry {
			m.DisplayID = runeWeaponNoWeapon
			if weapon != 0 {
				m.DisplayID, m.VirtualItems[0], m.VirtualItemsKnown = runeWeaponDisplay, weapon, true
			}
		}
		s.server.motionMu.Unlock()
		if guardian {
			s.server.initGuardianStatsForLevel(ctx, m, level, s)
			s.setGuardianMinion(ctx, m, spell, props)
		}
	}
	for count := summonPropertiesCount(props, s.effectValue(spell, eff, uint32(s.player.Level))); count > 0; count-- {
		summoned := s.server.summonTempCreature(ctx, origin, uint32(eff.MiscValue), x, y, z, s.player.Orientation, summonType, uint32(duration))
		if summoned == nil {
			return
		}
		if controllable {
			s.server.initControllableGuardianCharmSpells(ctx, summoned)
		}
		if summoned.Entry == spiritWolfEntry {
			s.server.castCreatureSpellTriggered(ctx, summoned, spiritHuntAura, summoned.GUID)
		}
		s.server.followOwnerOnSpawn(summoned)
		if s.player.PetGUID == summoned.GUID {
			s.sendPlayerUpdate()
			s.sendGuardianBar(ctx, summoned)
		}
		s.sendSummonObjectLog(spell.ID, eff.Effect, summoned.GUID)
		baseX, baseY, baseZ := s.player.X, s.player.Y, s.player.Z
		if dest.Has {
			baseX, baseY, baseZ = dest.X, dest.Y, dest.Z
		}
		x, y, z = s.server.randomPointAround(s.player.Map, baseX, baseY, baseZ, guardianScatter, collision, hover)
	}
}

// sendGuardianBar is the Player::CharmSpellInitialize of a controllable guardian (TemporarySummon.cpp:431-441).
func (s *session) sendGuardianBar(ctx context.Context, m *creatureMotion) {
	if s == nil || s.player == nil || m == nil || s.player.CharmedGUID != 0 {
		return
	}
	spells := s.server.loadCreatureSpellsIndexed(ctx, m.Entry)
	s.sendCharmPetSpells(m.GUID, spells[:], m.ReactState, m.PetCommand)
}

// nextGuardian is another controllable guardian of the owner, for the pet slot m leaves.
func (s *Server) nextGuardian(m *creatureMotion, sameKind bool) *creatureMotion {
	for _, other := range s.controlledUnits(m.Map, m.InstanceID, motionOwnerGUID(m)) {
		if other != m && isPlainGuardian(other) && other.CharmInfoExists && !other.Charmed && (!sameKind || other.Entry == m.Entry && other.Health > 0) {
			return other
		}
	}
	return nil
}

// promoteGuardian is Minion::setDeathState (TemporarySummon.cpp:371-391): a living guardian of the same kind takes the bar of a dead one.
func (s *Server) promoteGuardian(ctx context.Context, dead *creatureMotion) {
	if !isPlainGuardian(dead) || !dead.CharmInfoExists {
		return
	}
	owner := s.findSessionByGUID(motionOwnerGUID(dead))
	if owner == nil || owner.player == nil || owner.player.PetGUID != dead.GUID {
		return
	}
	if next := s.nextGuardian(dead, true); next != nil {
		owner.player.PetGUID, owner.player.PetNumber, owner.barGuardianGUID = next.GUID, 0, 0
		owner.sendPlayerUpdate()
		owner.sendGuardianBar(ctx, next)
	}
}

// releaseGuardian is the removal part of Unit::SetMinion for a player's guardian (Unit.cpp:6101-6180). It runs once m left the map.
func (s *Server) releaseGuardian(ctx context.Context, m *creatureMotion) {
	if !isPlainGuardian(m) {
		return
	}
	owner := s.findSessionByGUID(motionOwnerGUID(m))
	if owner == nil || owner.player == nil {
		return
	}
	if m.CreatedBySpell != 0 && s.Data != nil {
		if spell, found, err := s.Data.Spell(m.CreatedBySpell); err == nil && found && s.spellIsCooldownStartedOnEvent(spell) {
			owner.sendSpellCooldownEvent(spell)
		}
	}
	if owner.player.PetGUID != m.GUID {
		return
	}
	owner.player.PetGUID, owner.player.PetNumber = 0, 0
	next := s.nextGuardian(m, false)
	if next != nil {
		owner.player.PetGUID, owner.barGuardianGUID = next.GUID, next.GUID
	}
	owner.sendPlayerUpdate()
	if next != nil {
		owner.sendGuardianBar(ctx, next)
		return
	}
	packet := protocol.NewBuffer(8)
	packet.WriteU64(0)
	_ = owner.write(uint16(protocol.OpcodeSMSG_PET_SPELLS), packet.Bytes(), true)
}
