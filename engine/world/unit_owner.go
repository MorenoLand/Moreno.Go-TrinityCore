package world

import (
	"context"
	"math"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const unitFieldCharmedBy = 12 // UNIT_FIELD_CHARMEDBY (UpdateFields.h)

// unitFieldMaxHealthModifier is UNIT_FIELD_MAXHEALTHMODIFIER
// (UpdateFields.h:172, PRIVATE|OWNER); no C++ writer exists, so the
// stored value is always zero.
const unitFieldMaxHealthModifier = 145

// motionOwnerGUID is Unit::GetOwnerGUID (Unit.h:1147), the
// UNIT_FIELD_SUMMONEDBY read. Charm overwrites motion.OwnerGUID with
// the charmer (creaturemotion.go charm leg) while C++ charm writes
// only UNIT_FIELD_CHARMEDBY, so the summoned-by slot during a charm
// is the banked pre-charm owner.
func motionOwnerGUID(motion *creatureMotion) uint64 {
	if motion == nil {
		return 0
	}
	if motion.Charmed {
		return motion.CharmOwnerGUID
	}
	return motion.OwnerGUID
}

// setCreatureOwnerGUID is Unit::SetOwnerGUID (Unit.cpp:5971) for a
// creature motion: an equal owner is a no-op, a changed owner writes
// UNIT_FIELD_SUMMONEDBY and rides the values fan-out to the
// visibility set (the C++ changed-field broadcast), a cleared owner
// sends no owner packet, and a new owner player who already has the
// creature at client (same map/instance, inside the fan-out distance
// and phase gates — Go keeps no HaveAtClient set) additionally
// receives the UF_FLAG_OWNER notify block: the owner-only fields
// forced in even when unchanged, plus the UF_FLAG_DYNAMIC pair
// BuildValuesUpdate always forces. An owner who cannot see the
// creature yet receives the fields with the create block, which
// carries UNIT_FIELD_SUMMONEDBY via applyCreatureMotionToSpawn.
// DELTA: owner fields Go does not model on the motion (power-regen
// modifiers, pos/neg stat and resistance buff mods, attack-power
// mods/multiplier, ranged damage, power-cost modifiers, base health)
// stay out of the notify block.
func (s *Server) setCreatureOwnerGUID(motion *creatureMotion, owner uint64) {
	if s == nil || motion == nil {
		return
	}
	s.motionMu.Lock()
	if motionOwnerGUID(motion) == owner {
		s.motionMu.Unlock()
		return
	}
	if motion.Charmed {
		motion.CharmOwnerGUID = owner
	} else {
		motion.OwnerGUID = owner
	}
	snapshot := *motion
	s.motionMu.Unlock()
	s.broadcastCreatureValuesUpdateInInstance(snapshot.Map, snapshot.InstanceID, snapshot.GUID, map[int]uint32{
		unitFieldSummonedBy:     uint32(owner),
		unitFieldSummonedBy + 1: uint32(owner >> 32),
	})
	if owner == 0 {
		return
	}
	ownerSess := s.findSessionByGUID(owner)
	if ownerSess == nil || ownerSess.player == nil ||
		ownerSess.player.Map != snapshot.Map || ownerSess.player.InstanceID != snapshot.InstanceID {
		return
	}
	phase := snapshot.PhaseMask
	if phase == 0 {
		phase = 1
	}
	if phase&ownerSess.currentPlayerPhaseMask() == 0 {
		return
	}
	if distance3D(ownerSess.player.X, ownerSess.player.Y, ownerSess.player.Z, snapshot.X, snapshot.Y, snapshot.Z) > 100.0 {
		if vx, vy, vz, ok := s.seerDeliveryPosition(snapshot.Map, snapshot.InstanceID, owner, ownerSess.player.FarsightGUID); !ok ||
			distance3D(vx, vy, vz, snapshot.X, snapshot.Y, snapshot.Z) > 100.0 {
			return
		}
	}
	packet, err := s.buildCreatureValuesUpdate(snapshot.GUID, s.creatureOwnerNotifyFields(&snapshot))
	if err != nil || packet == nil {
		return
	}
	_ = ownerSess.write(packet.Opcode, packet.Payload.Bytes(), true)
}

// creatureOwnerNotifyFields builds the UF_FLAG_OWNER-forced field set
// of Unit::BuildValuesUpdate (Unit.cpp:13807) from the modeled motion
// values, plus the changed UNIT_FIELD_SUMMONEDBY pair and the
// UF_FLAG_DYNAMIC fields (UNIT_DYNAMIC_FLAGS, UNIT_NPC_FLAGS) the
// notify flag set always carries.
func (s *Server) creatureOwnerNotifyFields(motion *creatureMotion) map[int]uint32 {
	owner := motionOwnerGUID(motion)
	// Unit::UpdateDamagePhysical (StatSystem.cpp:62-92) fields carry the
	// TOTAL_VALUE/TOTAL_PCT aura legs; the motion rows are the raw weapon
	// range. Pets compose through Guardian::UpdateDamagePhysical
	// (petPhysicalDamageRange); other creatures through
	// Creature::CalculateMinMaxDamage's ((weapon + flat13) * pct79) with
	// the script mainhand multiplier in the same TOTAL_PCT group.
	minDmg, maxDmg := float64(motion.MinDamage), float64(motion.MaxDamage)
	if motionIsPet(motion) {
		minDmg, maxDmg = s.petPhysicalDamageRange(s.playerSessionForGUID(motion.OwnerGUID), motion)
	} else {
		key := creatureAuraKeyForMotion(motion)
		minDmg, maxDmg = s.creatureDamageRange(context.Background(), motion, protocol.BaseAttack)
		flat := float64(s.creatureAuraDamageDoneFlat(key))
		pct := s.creatureAuraDamageDonePct(key)
		if mp := motion.DamageMainhandPct; mp != 0 && mp != 1.0 {
			pct *= mp
		}
		minDmg = (minDmg + flat) * pct
		maxDmg = (maxDmg + flat) * pct
	}
	// The notify block is a full BuildValuesUpdate for the owner
	// (Unit.cpp:5971-5994), so the dynamic/NPC words carry the
	// per-viewer transforms (Unit.cpp:13844-13854, :13908-13931),
	// not the stored raw words.
	dynFlags := motion.DynamicFlags &^ (unitDynFlagTapped | unitDynFlagTappedByPlayer)
	var ownerGroupID uint64
	if ownerSess := s.findSessionByGUID(owner); ownerSess != nil {
		ownerGroupID = ownerSess.groupID
	}
	if motion.TapPlayerGUID != 0 || motion.TapGroupID != 0 {
		dynFlags |= unitDynFlagTapped
		if motion.TapPlayerGUID == owner || motion.TapGroupID != 0 && motion.TapGroupID == ownerGroupID {
			dynFlags |= unitDynFlagTappedByPlayer
		}
	}
	if dynFlags&unitDynFlagLootable != 0 && !s.creatureLootSparkleVisible(motion.Map, motion.InstanceID, motion.GUID, owner, ownerGroupID, false) {
		dynFlags &^= unitDynFlagLootable
	}
	dynFlags = s.creatureDynamicFlagsTrackForViewer(motion.Map, motion.InstanceID, motion.GUID, owner, dynFlags)
	fields := map[int]uint32{
		unitFieldSummonedBy:      uint32(owner),
		unitFieldSummonedBy + 1:  uint32(owner >> 32),
		unitFieldMinDamage:       math.Float32bits(float32(minDmg)),
		unitFieldMaxDamage:       math.Float32bits(float32(maxDmg)),
		unitFieldPetExperience:   motion.Experience,
		unitFieldPetNextLevelExp: motion.PetNextLevelXP,
		unitFieldDynamicFlags:    dynFlags,
		unitFieldNPCFlags:        s.creatureNPCFlagsForViewer(motion.Map, motion.InstanceID, motion.GUID, owner, motion.NPCFlags),
	}
	for i := 0; i < 5; i++ {
		fields[unitFieldStat0+i] = motion.Stats[i]
	}
	armor := motion.Armor
	if motion.PetID != 0 {
		armor = s.petDisplayArmor(creatureAuraKeyForMotion(motion), motion)
	}
	fields[unitFieldResistances] = armor
	for i := 1; i < 7; i++ {
		fields[unitFieldResistances+i] = motion.Resistances[i]
	}
	return fields
}

// setPlayerOwnerGUID is Unit::SetOwnerGUID (Unit.cpp:5971) for a
// player: equal owner no-op, changed owner writes
// UNIT_FIELD_SUMMONEDBY and propagates through sendPlayerUpdate (self
// full block plus the public-field broadcast, the changed-field leg),
// cleared owner sends no owner packet, and a new owner player with
// this player at client (the visiblePlayers set is the HaveAtClient
// twin) additionally receives the UF_FLAG_OWNER notify block built
// from the modeled state fields, covering every UF_FLAG_OWNER row.
func (s *session) setPlayerOwnerGUID(owner uint64) {
	if s == nil || s.player == nil || s.player.SummonedByGUID == owner {
		return
	}
	s.player.SummonedByGUID = owner
	s.sendPlayerUpdate()
	if owner == 0 || owner == s.playerGUID || s.server == nil {
		return
	}
	ownerSess := s.server.findSessionByGUID(owner)
	if ownerSess == nil || ownerSess.player == nil ||
		ownerSess.player.Map != s.player.Map || ownerSess.player.InstanceID != s.player.InstanceID {
		return
	}
	ownerSess.visiblePlayersMu.Lock()
	_, atClient := ownerSess.visiblePlayers[s.playerGUID]
	ownerSess.visiblePlayersMu.Unlock()
	if !atClient {
		return
	}
	packet, err := s.server.buildPlayerValuesUpdate(s.playerGUID, s.playerOwnerNotifyFields(owner))
	if err != nil || packet == nil {
		return
	}
	_ = ownerSess.write(packet.Opcode, packet.Payload.Bytes(), true)
}

// playerOwnerNotifyFields is the player twin of
// creatureOwnerNotifyFields over playerState. The damage fields compose
// the TOTAL_VALUE/TOTAL_PCT aura legs live (playerDamageDisplayRanges),
// matching Unit::UpdateDamagePhysical's baked fields.
func (s *session) playerOwnerNotifyFields(owner uint64) map[int]uint32 {
	state := s.player
	// Full BuildValuesUpdate for the owner (Unit.cpp:5971-5994): the
	// dynamic word carries the per-viewer transform
	// (Unit.cpp:13910-13929) — tapped bits strip, TRACK_UNIT only
	// for the stalked aura's caster.
	dynFlags := state.DynamicFlags &^ (unitDynFlagTapped | unitDynFlagTappedByPlayer)
	if !s.hasAuraTypeWithCaster(spellAuraModStalked, owner) {
		dynFlags &^= unitDynFlagTrackUnit
	}
	minDmg, maxDmg, minOffDmg, maxOffDmg, minRangedDmg, maxRangedDmg := s.playerDamageDisplayRanges(context.Background())
	apBase, apMods := s.attackPowerFieldSplit(false)
	rapBase, rapMods := s.attackPowerFieldSplit(true)
	fields := map[int]uint32{
		unitFieldSummonedBy:            uint32(state.SummonedByGUID),
		unitFieldSummonedBy + 1:        uint32(state.SummonedByGUID >> 32),
		unitFieldMinDamage:             math.Float32bits(minDmg),
		unitFieldMaxDamage:             math.Float32bits(maxDmg),
		unitFieldMinOffhandDamage:      math.Float32bits(minOffDmg),
		unitFieldMaxOffhandDamage:      math.Float32bits(maxOffDmg),
		unitFieldPetExperience:         0,
		unitFieldPetNextLevelExp:       0,
		unitFieldDynamicFlags:          dynFlags,
		unitFieldNPCFlags:              0,
		unitFieldBaseHealth:            state.createHealth(),
		unitFieldAttackPower:           uint32(apBase),
		unitFieldAttackPowerMods:       uint32(apMods),
		unitFieldRangedAttackPower:     uint32(rapBase),
		unitFieldRangedAttackPowerMods: uint32(rapMods),
		unitFieldMinRangedDamage:       math.Float32bits(minRangedDmg),
		unitFieldMaxRangedDamage:       math.Float32bits(maxRangedDmg),
		unitFieldResistances:           state.Armor,
	}
	for i := 0; i < 5; i++ {
		fields[unitFieldStat0+i] = state.Stats[i]
		fields[unitFieldPosStat0+i] = uint32(int32(state.PosStatMods[i]))
		fields[unitFieldNegStat0+i] = uint32(int32(state.NegStatMods[i]))
	}
	for i := 1; i < 7; i++ {
		fields[unitFieldResistances+i] = state.Resistances[i]
	}
	// The remaining UF_FLAG_OWNER rows (UpdateFieldFlags.cpp:204-217,
	// :270-283, :291-309) the notify flag forces in even when
	// unchanged (Unit.cpp:5985-5993): power-regen modifiers (mana
	// slot carries the UpdateManaRegen value, the other power slots
	// stay zero), resistance buff mods, attack-power multipliers,
	// power-cost modifiers/multipliers, and the never-written
	// UNIT_FIELD_MAXHEALTHMODIFIER at its stored zero.
	regenFlat, regenInterrupted := manaRegenDisplayFields(s, state)
	for i := 0; i < 7; i++ {
		fields[unitFieldPowerRegenFlat+i] = 0
		fields[unitFieldPowerRegenInterrupted+i] = 0
	}
	fields[unitFieldPowerRegenFlat] = math.Float32bits(regenFlat)
	fields[unitFieldPowerRegenInterrupted] = math.Float32bits(regenInterrupted)
	resPos, resNeg := s.resistanceBuffModDisplay()
	costModifier, costMultiplier := powerCostDisplayFields(s)
	for i := 0; i < 7; i++ {
		fields[unitFieldResistanceBuffModsPositive+i] = uint32(int32(resPos[i]))
		fields[unitFieldResistanceBuffModsNegative+i] = uint32(int32(resNeg[i]))
		fields[unitFieldPowerCostModifier+i] = uint32(costModifier[i])
		fields[unitFieldPowerCostMultiplier+i] = math.Float32bits(costMultiplier[i])
	}
	fields[unitFieldAttackPowerMultiplier] = math.Float32bits(s.attackPowerAuraMultiplier() - 1)
	fields[unitFieldRangedAttackPowerMultiplier] = math.Float32bits(s.rangedAttackPowerAuraMultiplier() - 1)
	fields[unitFieldMaxHealthModifier] = 0
	return fields
}
