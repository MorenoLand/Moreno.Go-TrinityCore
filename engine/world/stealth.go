package world

import (
	"math"
	"sort"
)

// isStealthed checks if the session's player currently has an active stealth aura.
// Mirrors TrinityCore HasAuraType(SPELL_AURA_MOD_STEALTH) (SpellAuraDefines.h:96).
func (s *session) isStealthed() bool {
	if s.player == nil {
		return false
	}
	return s.hasAuraType(16) // SPELL_AURA_MOD_STEALTH
}

// auraModifierByMiscWithPassives is totalAuraModifierByMiscValue plus
// the learned-passive leg getTotalAuraModifier carries, filtered to
// one MiscValue: the per-type m_stealth / m_stealthDetect value
// CanDetectStealthOf reads (Object.cpp:1765, 1770), where
// HandleModStealth/HandleModStealthLevel/HandleModStealthDetect add
// each effect's amount under its own StealthType
// (SpellAuraEffects.cpp:1414-1496).
func (s *session) auraModifierByMiscWithPassives(auraType uint32, miscValue int32) int32 {
	total := s.totalAuraModifierByMiscValue(auraType, miscValue)
	if s.player == nil || s.server == nil || s.server.Data == nil {
		return total
	}
	for _, pSpell := range s.player.Spells {
		if !pSpell.Active || pSpell.Disabled {
			continue
		}
		if aura, applied := s.activeAuras[pSpell.ID]; applied && aura != nil {
			continue
		}
		spell, found, err := s.server.Data.Spell(pSpell.ID)
		if err != nil || !found || spell.Attributes&0x00000040 == 0 {
			continue
		}
		for _, eff := range spell.Effects {
			if eff.Aura == auraType && eff.MiscValue == miscValue {
				total += eff.BasePoints
			}
		}
	}
	return total
}

// addPassiveAuraSumsByMisc folds the learned-passive leg of
// auraModifierByMiscWithPassives into a per-misc sum map built from
// loaded auras: C++ m_stealthDetect/m_invisibilityDetect stores count
// passive MOD_STEALTH_DETECT (17) / MOD_INVISIBILITY_DETECT (19)
// effects (HandleModStealthDetect/HandleModInvisibilityDetect apply
// on learn), which the loaded-auras-only sums missed. A passive
// already present in activeAuras is skipped, as in the scalar twin.
func (s *session) addPassiveAuraSumsByMisc(auraType uint32, sums map[int32]int32) {
	if s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	for _, pSpell := range s.player.Spells {
		if !pSpell.Active || pSpell.Disabled {
			continue
		}
		if aura, applied := s.activeAuras[pSpell.ID]; applied && aura != nil {
			continue
		}
		spell, found, err := s.server.Data.Spell(pSpell.ID)
		if err != nil || !found || spell.Attributes&0x00000040 == 0 {
			continue
		}
		for _, eff := range spell.Effects {
			if eff.Aura == auraType {
				sums[eff.MiscValue] += eff.BasePoints
			}
		}
	}
}

// stealthValueForType is the target's m_stealth value for one stealth
// type: MOD_STEALTH (16) plus MOD_STEALTH_LEVEL (154) amounts of that
// type only (Object.cpp:1770).
func (s *session) stealthValueForType(miscValue int32) int32 {
	return s.auraModifierByMiscWithPassives(spellAuraStealth, miscValue) +
		s.auraModifierByMiscWithPassives(spellAuraStealthLevel, miscValue)
}

// invisibilityTypeDrunk is INVISIBILITY_DRUNK (SharedDefines.h:1294).
const invisibilityTypeDrunk = 6

// invisibilityDrunkDetect is the INVISIBILITY_DRUNK detect value a
// player carries while drunk or fake-inebriated: Player::SetDrunkValue
// (Player.cpp:1008-1016) sets the flag to max(drunk value, total
// SPELL_AURA_MOD_FAKE_INEBRIATE) and HandleAuraModFakeInebriation
// (SpellAuraEffects.cpp:4936-4976) adds the fake amount; the flag is
// present exactly while either source is nonzero. This is what lets a
// drunk player see INVISIBILITY_DRUNK-type invisible units (the pink
// elephants) through CanDetectInvisibilityOf.
func (s *session) invisibilityDrunkDetect() (int32, bool) {
	if s == nil || s.player == nil {
		return 0, false
	}
	value := int32(s.player.DrunkenState)
	if fake := int32(s.player.FakeInebriation); fake > value {
		value = fake
	}
	return value, value > 0
}

// addDrunkDetect folds the INVISIBILITY_DRUNK detect leg into a
// player seer's MOD_INVISIBILITY_DETECT (19) per-type sums.
func (s *session) addDrunkDetect(detect map[int32]int32) {
	if value, ok := s.invisibilityDrunkDetect(); ok {
		if value > detect[invisibilityTypeDrunk] {
			detect[invisibilityTypeDrunk] = value
		}
	}
}

// stealthMiscValues returns the distinct stealth-type misc values of the
// session's live SPELL_AURA_MOD_STEALTH (16) effects, defaulting to
// STEALTH_GENERAL (0) when no misc is modeled. It serves the
// SPELL_AURA_DETECT_STEALTH (228) misc-matched auto-detect arm of
// WorldObject::CanDetectStealthOf (Object.cpp:1753), which checks the
// observer's 228 auras per stealth type the target is stealthed in.
func (s *session) stealthMiscValues() []int32 {
	seen := map[int32]bool{}
	var out []int32
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		matched := false
		if s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if effect.Aura != 16 || aura.EffectMask&(1<<uint(index)) == 0 {
						continue
					}
					if !seen[effect.MiscValue] {
						seen[effect.MiscValue] = true
						out = append(out, effect.MiscValue)
					}
					matched = true
				}
			}
		}
		if !matched && aura.AuraType == 16 && !seen[aura.MiscValue] {
			seen[aura.MiscValue] = true
			out = append(out, aura.MiscValue)
		}
	}
	if len(out) == 0 {
		return []int32{0}
	}
	return out
}

// hasStalkedAuraFrom reports whether this session carries a live
// SPELL_AURA_MOD_STALKED (68) effect cast by the given seer GUID.
func (s *session) hasStalkedAuraFrom(seerGUID uint64) bool {
	for _, aura := range s.loadedAuras() {
		if aura != nil && !aura.Stopped && aura.AuraType == spellAuraModStalked && aura.CasterGUID == seerGUID {
			return true
		}
	}
	return false
}

// canDetectStealthOf determines if the observer player can detect the target stealthed player.
// Mirrors TrinityCore WorldObject::CanDetectStealthOf (Object.cpp:1719-1790).
func (s *session) canDetectStealthOf(target *session) bool {
	if target == nil || target.player == nil {
		return true
	}
	if !target.isStealthed() {
		return true
	}
	if s.player == nil {
		return false
	}
	// GM or God mode sees all stealthed units
	if (s.player.ExtraFlags&playerExtraGMOn != 0) || (s.player.PlayerFlags&playerFlagGM != 0) || s.gmVisibilityDetect != 0 {
		return true
	}
	// SPELL_AURA_MOD_STALKED (68) cast by the observer: Unit::IsAlwaysDetectableFor
	// (Unit.cpp:8640-8647) is checked by CanDetect before both invisibility and
	// stealth arms (Object.cpp:1676-1682), so a marked target is always seen.
	// The stalked arm is the Unit level of IsAlwaysDetectableFor and is
	// checked before the Player-level duel arm below, so a marked duel
	// opponent stays always detectable.
	if target.hasStalkedAuraFrom(s.playerGUID) {
		return true
	}
	// Player group leg of IsAlwaysDetectableFor (Player.cpp:22584-22597),
	// replacing the old group-ID-equality arm: same group is not enough,
	// the seer must be group-visible for the target (same subgroup under
	// the default group-visibility config), and a duel opponent past
	// CHALLENGED loses the leg and falls through to the range arms.
	if target.playerGroupAlwaysDetectable(s) {
		return true
	}

	dist := float32(distance3D(s.player.X, s.player.Y, s.player.Z, target.player.X, target.player.Y, target.player.Z))
	combatReach := float32(1.5)
	if s.player.CombatReach > 0 {
		combatReach = s.player.CombatReach
	}
	// Contact distance always detects stealth (both front and back)
	if dist < combatReach {
		return true
	}

	// Back check: units cannot detect stealth behind them
	if !hasInArc(s.player.Orientation, s.player.X, s.player.Y, target.player.X, target.player.Y, math.Pi) {
		return false
	}

	// Detect Stealth aura (SPELL_AURA_DETECT_STEALTH = 228): an observer
	// carrying a 228 effect whose misc matches one of the target's stealth
	// types sees through it outright (Object.cpp:1753). This arm sits after
	// the back-arc gate above: C++ returns false on the arc check before
	// reaching the per-type 228 arm, so detect-stealth never sees behind.
	// (SPELL_AURA_TRACK_STEALTHED = 151 has no arm here: in C++ it only sets
	// the client minimap PLAYER_FIELD_BYTE_TRACK_STEALTHED flag
	// (SpellAuraEffects.cpp:2496) and the SPELL_SPECIFIC_TRACKER class
	// (SpellInfo.cpp:2230); it grants no in-world detection.)
	obsLevel := s.player.Level
	if obsLevel == 0 {
		obsLevel = 1
	}

	// Per stealth type in ascending order (Object.cpp:1748-1788): the
	// 228 arm and the range arm judge each type in turn, so a range
	// failure on an earlier type returns false even when a later type
	// carries a matching 228. The detect/stealth values are per type
	// (m_stealthDetect/m_stealth), not global sums.
	miscs := append([]int32(nil), target.stealthMiscValues()...)
	sort.Slice(miscs, func(i, j int) bool { return miscs[i] < miscs[j] })
	for _, mv := range miscs {
		if s.hasAuraTypeWithMiscValue(spellAuraDetectStealth, mv) {
			return true
		}
		detectionValue := int32(30) + int32(obsLevel-1)*5
		detectionValue += s.auraModifierByMiscWithPassives(spellAuraStealthDetect, mv)
		detectionValue -= target.stealthValueForType(mv)

		visibilityRange := float32(detectionValue)*0.3 + combatReach
		if visibilityRange > 30.0 { // MAX_PLAYER_STEALTH_DETECT_RANGE
			visibilityRange = 30.0
		}
		if visibilityRange <= 0 || dist > visibilityRange {
			return false
		}
	}
	return true
}

func (s *session) canDetectInvisibilityOfPlayer(target *session) bool {
	if target == nil || target.player == nil {
		return true
	}
	if (s.player != nil && (s.player.ExtraFlags&playerExtraGMOn != 0 || s.player.PlayerFlags&playerFlagGM != 0)) || s.gmVisibilityDetect != 0 {
		return true
	}
	// MOD_STALKED arm of Unit::IsAlwaysDetectableFor, checked by CanDetect
	// before the invisibility arms (Object.cpp:1676-1682).
	if target.hasStalkedAuraFrom(s.playerGUID) {
		return true
	}
	// Player group leg of IsAlwaysDetectableFor (Player.cpp:22584-22597):
	// a group-visible player target is always detectable, so the
	// invisibility arms below never ran for group members in C++ either.
	// The stealth twin carried this leg as group-ID equality; the
	// invisibility twin had no leg at all.
	if target.playerGroupAlwaysDetectable(s) {
		return true
	}
	// WorldObject::CanDetectInvisibilityOf (Object.cpp:1688-1717) works on
	// per-type summed values, not single auras: the target's invisibility
	// value for a type is the sum of its MOD_INVISIBILITY (18) effects of
	// that misc, and detection needs a MOD_INVISIBILITY_DETECT (19) sum at
	// least as large for every type the target carries. A single-aura
	// comparison misses detection split across two auras of one type.
	invisSum := map[int32]int32{}
	targetDetectHas := map[int32]bool{}
	for _, targetAura := range target.loadedAuras() {
		if targetAura == nil || targetAura.Stopped {
			continue
		}
		if targetAura.AuraType == 18 {
			invisSum[targetAura.MiscValue] += int32(targetAura.Amount)
		}
		if targetAura.AuraType == 19 {
			targetDetectHas[targetAura.MiscValue] = true
		}
	}
	// No early return on an empty invisSum: the reciprocal arm
	// below runs even when the target carries no invisibility
	// (Object.cpp:1690-1703 order).
	if _, ok := target.invisibilityDrunkDetect(); ok {
		targetDetectHas[invisibilityTypeDrunk] = true
	}
	detectSum := map[int32]int32{}
	detectHas := map[int32]bool{}
	for _, detectAura := range s.loadedAuras() {
		if detectAura == nil || detectAura.Stopped || detectAura.AuraType != 19 {
			continue
		}
		detectSum[detectAura.MiscValue] += int32(detectAura.Amount)
		detectHas[detectAura.MiscValue] = true
	}
	s.addPassiveAuraSumsByMisc(spellAuraInvisibilityDetect, detectSum)
	for misc := range detectSum {
		detectHas[misc] = true
	}
	s.addDrunkDetect(detectSum)
	if _, ok := detectSum[invisibilityTypeDrunk]; ok {
		detectHas[invisibilityTypeDrunk] = true
	}
	for misc, value := range invisSum {
		if !detectHas[misc] || detectSum[misc] < value {
			return false
		}
	}
	// Reciprocal flags arm (Object.cpp:1700-1703, the spell-66 rule): an
	// invisible seer cannot detect a unit that cannot detect the seer's own
	// invisibility types, so the seer's invisibility misc set must be a
	// subset of the target's detect misc set. Flags only, no value compare.
	seerInvisHas := map[int32]bool{}
	for _, seerAura := range s.loadedAuras() {
		if seerAura == nil || seerAura.Stopped || seerAura.AuraType != 18 {
			continue
		}
		seerInvisHas[seerAura.MiscValue] = true
	}
	for misc := range seerInvisHas {
		if !targetDetectHas[misc] {
			return false
		}
	}
	return true
}

// guardCanSeeAlways is Creature::CanAlwaysSee (Creature.cpp:1952-1958)
// narrowed to its only override, GuardAI::CanSeeAlways
// (GuardAI.cpp:45-51): the creature must actually run GuardAI — a
// template ScriptName wins in SelectAI (CreatureAISelector.cpp:90-94)
// and a non-empty AIName wins in SelectFactory (:70-73), so a
// scripted/AIName guard-flagged creature does not bypass — and the
// player-controlled target must be engaged by it: IsEngagedBy is
// IsThreatenedBy for a threat-list owner (Unit.h:1032), i.e. any
// threat entry, not only the current victim. The TargetGUID leg
// covers the no-threat-list combat state. Callers pass a player
// session GUID, satisfying IsControlledByPlayer by construction.
func guardCanSeeAlways(motion *creatureMotion, playerGUID uint64) bool {
	if motion == nil || playerGUID == 0 || motion.FlagsExtra&creatureFlagExtraGuard == 0 {
		return false
	}
	if motion.ScriptName != "" || (motion.AIName != "" && motion.AIName != "GuardAI") {
		return false
	}
	if motion.TargetGUID == playerGUID {
		return true
	}
	if motion.ThreatMgr != nil {
		for _, guid := range motion.ThreatMgr.EntryGUIDs() {
			if guid == playerGUID {
				return true
			}
		}
	}
	return false
}

// canCreatureDetectStealthOfPlayer determines if a creature can detect a stealthed player.
// Mirrors TrinityCore WorldObject::CanDetectStealthOf for Creature observers.
func canCreatureDetectStealthOfPlayer(motion *creatureMotion, targetSess *session, dist float32) bool {
	if targetSess == nil || targetSess.player == nil {
		return true
	}
	if !targetSess.isStealthed() {
		return true
	}

	// GuardAI::CanSeeAlways via guardCanSeeAlways: a guard always
	// sees a player-controlled unit it is engaged by (threat entry
	// or current victim).
	if guardCanSeeAlways(motion, targetSess.playerGUID) {
		return true
	}

	// MOD_STALKED arm of Unit::IsAlwaysDetectableFor, as in the player path:
	// a target marked by this creature is always detectable.
	if motion != nil && targetSess.hasStalkedAuraFrom(motion.GUID) {
		return true
	}

	combatReach := float32(1.5)
	if motion != nil && motion.CombatReach > 0 {
		combatReach = motion.CombatReach
	}
	if dist < combatReach {
		return true
	}

	if motion != nil && !hasInArc(motion.Orientation, motion.X, motion.Y, targetSess.player.X, targetSess.player.Y, math.Pi) {
		return false
	}

	// GetLevelForTarget (Object.cpp:1762): a world-boss seer reads
	// target level + diff, not its raw level.
	cLevel := uint32(1)
	if motion != nil && motion.Level > 0 {
		cLevel = motion.Level
		if targetSess.server != nil {
			cLevel = targetSess.server.levelForTargetCreature(motion, uint32(targetSess.player.Level), motion.Level)
		}
	}

	// Per stealth type in ascending order (Object.cpp:1748-1788): the
	// SPELL_AURA_DETECT_STEALTH (228) misc-matched arm judges each type
	// in turn (presence, not a sum — HasAuraTypeWithMiscvalue never
	// reads the amount), then the range arm with the seer's
	// MOD_STEALTH_DETECT (17) sum for that type.
	miscs := append([]int32(nil), targetSess.stealthMiscValues()...)
	sort.Slice(miscs, func(i, j int) bool { return miscs[i] < miscs[j] })
	for _, mv := range miscs {
		if targetSess.server != nil && motion != nil &&
			targetSess.server.creatureHasAuraTypeWithMiscValue(creatureAuraKeyForMotion(motion), spellAuraDetectStealth, mv) {
			return true
		}
		detectionValue := int32(30) + int32(cLevel-1)*5
		if targetSess.server != nil && motion != nil {
			detectionValue += targetSess.server.creatureAuraTypeSumByMisc(creatureAuraKeyForMotion(motion), spellAuraStealthDetect, mv)
		}
		detectionValue -= targetSess.stealthValueForType(mv)
		visibilityRange := float32(detectionValue)*0.3 + combatReach
		if visibilityRange <= 0 || dist > visibilityRange {
			return false
		}
	}
	return true
}

// creatureStealthAlertBand mirrors the checkAlert=true arm of
// WorldObject::CanDetectStealthOf (Object.cpp:1719-1790): when a stealthed
// player sits outside the normal detect range, the creature still "hears"
// them 8% further out plus 1.5 yards (Object.cpp:1779-1781) — the band that
// fires CreatureAI::TriggerAlert (CreatureAI.cpp) from
// CreatureUnitRelocationWorker (GridNotifiers.cpp:139). The behind-arc gate
// (Object.cpp:1739-1740) applies to the alert check as well. Returns
// (inBand, alertRange): inBand is true when the player is stealthed, not
// normally detectable, but within the alert band. The "no alert when the
// alert range reaches aggro distance" arm (Object.cpp:1782-1784) is applied
// by the caller, which owns the creature's attack distance; the DETECT_STEALTH
// aura always-detect arm (Object.cpp:1754-1755) and the stealth-detect value
// modifiers ride the same documented deltas as canCreatureDetectStealthOfPlayer.
func creatureStealthAlertBand(motion *creatureMotion, targetSess *session, dist float32) (bool, float32) {
	if targetSess == nil || targetSess.player == nil || !targetSess.isStealthed() {
		return false, 0
	}

	combatReach := float32(1.5)
	if motion != nil && motion.CombatReach > 0 {
		combatReach = motion.CombatReach
	}
	// Inside combat reach the player is always detected outright — no alert.
	if dist < combatReach {
		return false, 0
	}

	if motion != nil && !hasInArc(motion.Orientation, motion.X, motion.Y, targetSess.player.X, targetSess.player.Y, math.Pi) {
		return false, 0
	}

	cLevel := uint32(1)
	if motion != nil && motion.Level > 0 {
		cLevel = motion.Level
		if targetSess.server != nil {
			cLevel = targetSess.server.levelForTargetCreature(motion, uint32(targetSess.player.Level), motion.Level)
		}
	}

	// Per stealth type (Object.cpp:1764-1784): the seer's MOD_STEALTH_DETECT
	// (17) sum for that type widens the range before the +8%/+1.5 alert
	// addition. The band holds only when every type is inside its alert
	// range and at least one type sits outside its normal range; the
	// returned range is the widest alert range over ALL types, so
	// the caller's aggro-distance no-alert arm suppresses when any
	// type's alert range reaches it (Object.cpp:1784 judges each
	// type in loop order, alerted or not).
	alerted := false
	maxAlert := float32(0)
	for _, mv := range targetSess.stealthMiscValues() {
		// DETECT_STEALTH (228) detects outright (Object.cpp:1753),
		// so the target never sits in the alert-only band.
		if targetSess.server != nil && motion != nil &&
			targetSess.server.creatureHasAuraTypeWithMiscValue(creatureAuraKeyForMotion(motion), spellAuraDetectStealth, mv) {
			return false, 0
		}
		detectionValue := int32(30) + int32(cLevel-1)*5
		if targetSess.server != nil && motion != nil {
			detectionValue += targetSess.server.creatureAuraTypeSumByMisc(creatureAuraKeyForMotion(motion), spellAuraStealthDetect, mv)
		}
		detectionValue -= targetSess.stealthValueForType(mv)
		visibilityRange := float32(detectionValue)*0.3 + combatReach
		// No <= 0 guard: the alert addition (Object.cpp:1779-1781)
		// can lift a slightly negative range back above zero.
		alertRange := visibilityRange + (visibilityRange*0.08 + 1.5)
		if alertRange > maxAlert {
			maxAlert = alertRange
		}
		if dist > alertRange {
			return false, 0
		}
		if dist > visibilityRange {
			alerted = true
		}
	}
	if !alerted {
		return false, 0
	}
	return true, maxAlert
}

// wildCreatureCanDetectTarget is the wild-creature-seer twin of
// WorldObject::CanDetect (Object.cpp:1664-1686) for the spell gate: the
// seer is the motion itself (Object.cpp:1664-1666 — no controller routing
// for a wild caster), so its stealth/invisibility detect sums come from
// the motion's live creature auras. Player targets judge through the
// session's aura folds, creature targets through the motion's
// creature-aura sums. checkAlert is false on this path (SpellInfo::
// CheckTarget calls CanSeeOrDetect with the defaults, SpellInfo.cpp:1639),
// so the alert band and the aggro-distance no-alert arm never fire here;
// the GuardAI CanSeeAlways arm is an aggro-scan leg, not a CanDetect leg,
// and stays out, which is why this does not reuse
// canCreatureDetectStealthOfPlayer. Unresolvable targets and self targets
// fail open (CanSeeOrDetect returns true for this == obj, Object.cpp:1575).
// Sight-range, ghost-team/group, vehicle-accessory and despawn legs stay
// out, as on the player path.
func (s *Server) wildCreatureCanDetectTarget(m *creatureMotion, targetGUID uint64) bool {
	if s == nil || m == nil || targetGUID == 0 || targetGUID == m.GUID {
		return true
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		return s.wildCreatureCanDetectPlayer(m, ts)
	}
	if tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); tm != nil {
		return s.wildCreatureCanDetectCreature(m, tm)
	}
	return true
}

// canDetectSeer is the resolved WorldObject::CanDetect seer for a sight-scan
// or CanStartAttack-query scanner: a controlled unit judges through its
// charmer-or-owner (Object.cpp:1664-1686; creatureCharmerOrOwnerGUID, the
// charmer GUID while charmed else the owner GUID). sess is set when the
// controller is a player session, motion when it is a creature motion on
// the scanner's map/instance; a wild scanner or an unresolvable controller
// falls back to the scanner itself, so wild behavior is unchanged. This
// is scan/query routing only: the spell gate keeps its own seer plumbing
// (boss_ai.go and pet_combat.go resolve the controller before calling the
// wild twins), and routing inside the wild twins would double-route a
// controller motion through its own controller.
type canDetectSeer struct {
	guid   uint64
	sess   *session
	motion *creatureMotion
}

// canDetectSeerFor resolves the CanDetect seer for a scanner motion.
func (s *Server) canDetectSeerFor(m *creatureMotion) canDetectSeer {
	return s.resolveDetectSeer(m, s.findCreatureMotion)
}

// canDetectSeerForLocked is canDetectSeerFor for callers holding motionMu.
func (s *Server) canDetectSeerForLocked(m *creatureMotion) canDetectSeer {
	return s.resolveDetectSeer(m, s.findCreatureMotionLocked)
}

func (s *Server) resolveDetectSeer(m *creatureMotion, findMotion func(mapID, instanceID uint32, guid uint64) *creatureMotion) canDetectSeer {
	if m == nil {
		return canDetectSeer{}
	}
	guid := creatureCharmerOrOwnerGUID(m)
	if guid == 0 || guid == m.GUID {
		return canDetectSeer{guid: m.GUID, motion: m}
	}
	if s != nil {
		if cs := s.findSessionByGUID(guid); cs != nil && cs.player != nil {
			return canDetectSeer{guid: guid, sess: cs}
		}
		if cm := findMotion(m.Map, m.InstanceID, guid); cm != nil {
			return canDetectSeer{guid: guid, motion: cm}
		}
	}
	return canDetectSeer{guid: m.GUID, motion: m}
}

// canDetectSeerInvisibility returns a CanDetect seer's
// MOD_INVISIBILITY_DETECT (19) sums and MOD_INVISIBILITY (18) misc set:
// session aura folds for a player controller, live creature-aura sums for
// a creature seer.
func (s *Server) canDetectSeerInvisibility(seer canDetectSeer) (map[int32]int32, map[int32]bool) {
	if seer.sess != nil {
		detect := map[int32]int32{}
		invis := map[int32]bool{}
		for _, aura := range seer.sess.loadedAuras() {
			if aura == nil || aura.Stopped {
				continue
			}
			if aura.AuraType == spellAuraInvisibilityDetect {
				detect[aura.MiscValue] += int32(aura.Amount)
			}
			if aura.AuraType == spellAuraModInvisibility {
				invis[aura.MiscValue] = true
			}
		}
		seer.sess.addPassiveAuraSumsByMisc(spellAuraInvisibilityDetect, detect)
		seer.sess.addDrunkDetect(detect)
		return detect, invis
	}
	if seer.motion != nil {
		detect := s.totemCreatureAuraMiscSums(seer.motion, spellAuraInvisibilityDetect)
		invis := map[int32]bool{}
		for misc := range s.totemCreatureAuraMiscSums(seer.motion, spellAuraModInvisibility) {
			invis[misc] = true
		}
		return detect, invis
	}
	return map[int32]int32{}, map[int32]bool{}
}

// seerCanDetectInvisibilityOfPlayer is the CanDetect invisibility leg
// (Object.cpp:1688-1717) for a resolved seer: every invisibility type the
// target carries must be covered by the seer's MOD_INVISIBILITY_DETECT
// (19) sum for that type (presence gate plus value compare), and the
// reciprocal flags arm requires every invisibility type the seer carries
// to sit in the target's detect set. The wild twin delegates with a
// self-seer; the scan passes the resolved controller seer.
func (s *Server) seerCanDetectInvisibilityOfPlayer(seer canDetectSeer, ts *session) bool {
	if ts == nil || ts.player == nil {
		return true
	}
	// Player level of IsAlwaysDetectableFor (Player.cpp:22584-22597):
	// a player target group-visible for a player controller seer is
	// always detectable, so the invisibility arms never run for it.
	// A wild seer (sess nil) never reaches this leg in C++.
	if seer.sess != nil && ts.playerGroupAlwaysDetectable(seer.sess) {
		return true
	}
	targetInvis := map[int32]int32{}
	targetDetectHas := map[int32]bool{}
	for _, aura := range ts.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		if aura.AuraType == spellAuraModInvisibility {
			targetInvis[aura.MiscValue] += int32(aura.Amount)
		}
		if aura.AuraType == spellAuraInvisibilityDetect {
			targetDetectHas[aura.MiscValue] = true
		}
	}
	if _, ok := ts.invisibilityDrunkDetect(); ok {
		targetDetectHas[invisibilityTypeDrunk] = true
	}
	seerDetect, seerInvis := s.canDetectSeerInvisibility(seer)
	for misc, value := range targetInvis {
		detect, ok := seerDetect[misc]
		if !ok || detect < value {
			return false
		}
	}
	for misc := range seerInvis {
		if !targetDetectHas[misc] {
			return false
		}
	}
	return true
}

// seerCanDetectInvisibilityOfCreature is the creature-target twin of
// seerCanDetectInvisibilityOfPlayer: per-type 18/19 sums on both sides,
// with the same presence-gated value compare and reciprocal flags arm.
func (s *Server) seerCanDetectInvisibilityOfCreature(seer canDetectSeer, tm *creatureMotion) bool {
	if tm == nil {
		return true
	}
	targetInvis := s.totemCreatureAuraMiscSums(tm, spellAuraModInvisibility)
	targetDetect := s.totemCreatureAuraMiscSums(tm, spellAuraInvisibilityDetect)
	seerDetect, seerInvis := s.canDetectSeerInvisibility(seer)
	for misc, value := range targetInvis {
		detect, ok := seerDetect[misc]
		if !ok || detect < value {
			return false
		}
	}
	for misc := range seerInvis {
		if _, ok := targetDetect[misc]; !ok {
			return false
		}
	}
	return true
}

// seerCanDetectStealthOfPlayer is the CanDetect stealth leg
// (Object.cpp:1719-1790) for a resolved seer, checkAlert=false: contact
// distance and the front-arc gate first, then per stealth type in
// ascending order the DETECT_STEALTH (228) misc-matched auto-detect arm
// and the level/detect-sum range arm. A player seer caps the range at
// MAX_PLAYER_STEALTH_DETECT_RANGE (Object.cpp:1776); a creature seer
// takes the wild formula unchanged. The stalked arm is the caller's: it
// judges by the resolved seer GUID, not the scanner's. The wild twin
// delegates with a self-seer.
func (s *Server) seerCanDetectStealthOfPlayer(seer canDetectSeer, ts *session) bool {
	if ts == nil || ts.player == nil || !ts.isStealthed() {
		return true
	}
	if seer.sess != nil {
		ctrl := seer.sess
		if ctrl.player == nil {
			return true
		}
		// Player level of IsAlwaysDetectableFor (Player.cpp:22584-22597),
		// as in the session twins: a group-visible player target is
		// always detectable for its controller, so the range arms
		// never run for it. The stalked arm stays the caller's.
		if ts.playerGroupAlwaysDetectable(ctrl) {
			return true
		}
		combatReach := float32(1.5)
		if ctrl.player.CombatReach > 0 {
			combatReach = ctrl.player.CombatReach
		}
		dist := float32(distance3D(ctrl.player.X, ctrl.player.Y, ctrl.player.Z, ts.player.X, ts.player.Y, ts.player.Z))
		if dist < combatReach {
			return true
		}
		if !hasInArc(ctrl.player.Orientation, ctrl.player.X, ctrl.player.Y, ts.player.X, ts.player.Y, math.Pi) {
			return false
		}
		seerDetect := map[int32]int32{}
		for _, aura := range ctrl.loadedAuras() {
			if aura == nil || aura.Stopped || aura.AuraType != spellAuraStealthDetect {
				continue
			}
			seerDetect[aura.MiscValue] += int32(aura.Amount)
		}
		ctrl.addPassiveAuraSumsByMisc(spellAuraStealthDetect, seerDetect)
		seerLevel := uint32(1)
		if ctrl.player.Level > 0 {
			seerLevel = uint32(ctrl.player.Level)
		}
		miscs := append([]int32(nil), ts.stealthMiscValues()...)
		sort.Slice(miscs, func(i, j int) bool { return miscs[i] < miscs[j] })
		for _, mv := range miscs {
			if ctrl.hasAuraTypeWithMiscValue(spellAuraDetectStealth, mv) {
				return true
			}
			detectionValue := int32(30) + int32(seerLevel-1)*5 + seerDetect[mv] - ts.stealthValueForType(mv)
			visibilityRange := float32(detectionValue)*0.3 + combatReach
			if visibilityRange > 30.0 {
				visibilityRange = 30.0
			}
			if visibilityRange <= 0 || dist > visibilityRange {
				return false
			}
		}
		return true
	}
	if seer.motion == nil {
		return true
	}
	sm := seer.motion
	combatReach := float32(1.5)
	if sm.CombatReach > 0 {
		combatReach = sm.CombatReach
	}
	dist := float32(distance3D(sm.X, sm.Y, sm.Z, ts.player.X, ts.player.Y, ts.player.Z))
	if dist < combatReach {
		return true
	}
	if !hasInArc(sm.Orientation, sm.X, sm.Y, ts.player.X, ts.player.Y, math.Pi) {
		return false
	}
	detectStealth := s.totemCreatureAuraMiscSums(sm, spellAuraDetectStealth)
	detectValue := s.totemCreatureAuraMiscSums(sm, spellAuraStealthDetect)
	seerLevel := uint32(1)
	if sm.Level > 0 {
		seerLevel = s.levelForTargetCreature(sm, uint32(ts.player.Level), sm.Level)
	}
	miscs := append([]int32(nil), ts.stealthMiscValues()...)
	sort.Slice(miscs, func(i, j int) bool { return miscs[i] < miscs[j] })
	for _, mv := range miscs {
		if _, ok := detectStealth[mv]; ok {
			return true
		}
		detectionValue := int32(30) + int32(seerLevel-1)*5 + detectValue[mv] - ts.stealthValueForType(mv)
		visibilityRange := float32(detectionValue)*0.3 + combatReach
		if visibilityRange <= 0 || dist > visibilityRange {
			return false
		}
	}
	return true
}

// seerCanDetectStealthOfCreature is the creature-target twin of
// seerCanDetectStealthOfPlayer: a player seer judges through the
// session-seer twin (30-yard cap included), a creature seer through the
// wild formula with the seer motion substituted.
func (s *Server) seerCanDetectStealthOfCreature(seer canDetectSeer, tm *creatureMotion) bool {
	if tm == nil {
		return true
	}
	if seer.sess != nil {
		return s.playerSeerCanDetectStealthOfCreature(seer.sess, tm)
	}
	if seer.motion == nil {
		return true
	}
	sm := seer.motion
	targetStealth := s.totemCreatureAuraMiscSums(tm, spellAuraModStealth)
	if len(targetStealth) == 0 {
		return true
	}
	combatReach := float32(1.5)
	if sm.CombatReach > 0 {
		combatReach = sm.CombatReach
	}
	dist := float32(distance3D(sm.X, sm.Y, sm.Z, tm.X, tm.Y, tm.Z))
	if dist < combatReach {
		return true
	}
	if !hasInArc(sm.Orientation, sm.X, sm.Y, tm.X, tm.Y, math.Pi) {
		return false
	}
	detectStealth := s.totemCreatureAuraMiscSums(sm, spellAuraDetectStealth)
	detectValue := s.totemCreatureAuraMiscSums(sm, spellAuraStealthDetect)
	seerLevel := uint32(1)
	if sm.Level > 0 {
		seerLevel = s.levelForTargetCreature(sm, tm.Level, sm.Level)
	}
	targetStealthLevel := s.totemCreatureAuraMiscSums(tm, spellAuraStealthLevel)
	miscs := make([]int32, 0, len(targetStealth))
	for mv := range targetStealth {
		miscs = append(miscs, mv)
	}
	sort.Slice(miscs, func(i, j int) bool { return miscs[i] < miscs[j] })
	for _, mv := range miscs {
		if _, ok := detectStealth[mv]; ok {
			return true
		}
		detectionValue := int32(30) + int32(seerLevel-1)*5 + detectValue[mv] - (targetStealth[mv] + targetStealthLevel[mv])
		visibilityRange := float32(detectionValue)*0.3 + combatReach
		if visibilityRange <= 0 || dist > visibilityRange {
			return false
		}
	}
	return true
}

// creatureSightCanDetectStealthOfPlayer is the scan/query stealth leg for
// a possibly-controlled scanner: the guard arm stays scanner-side
// (GuardAI CanSeeAlways rides the scanner, not the controller), the
// stalked arm judges by the resolved seer GUID, and a routed scanner
// judges through the controller; a wild scanner keeps
// canCreatureDetectStealthOfPlayer, which now carries the per-type
// MOD_STEALTH_DETECT (17) sums as C++ does. The passed dist is the
// scanner-to-target distance and is
// used only on the wild path; routed paths recompute from the controller.
func (s *Server) creatureSightCanDetectStealthOfPlayer(motion *creatureMotion, ts *session, dist float32) bool {
	if ts == nil || ts.player == nil || !ts.isStealthed() {
		return true
	}
	if guardCanSeeAlways(motion, ts.playerGUID) {
		return true
	}
	seer := s.canDetectSeerFor(motion)
	if seer.guid != 0 && ts.hasStalkedAuraFrom(seer.guid) {
		return true
	}
	if seer.sess != nil || (seer.motion != nil && seer.motion != motion) {
		return s.seerCanDetectStealthOfPlayer(seer, ts)
	}
	return canCreatureDetectStealthOfPlayer(motion, ts, dist)
}

// creatureSightCanDetectCreature is the creature-victim scan's CanDetect
// leg for a possibly-controlled scanner: stalked by the resolved seer
// GUID, then invisibility + stealth through the controller; a wild
// scanner keeps wildCreatureCanDetectCreature byte-identical. No alert
// band: the worker's TriggerAlert arm is player-only
// (GridNotifiers.cpp:139).
func (s *Server) creatureSightCanDetectCreature(motion, victim *creatureMotion) bool {
	return s.detectSeerSeesCreature(s.canDetectSeerFor(motion), motion, victim)
}

// creatureSightCanDetectCreatureLocked is creatureSightCanDetectCreature for callers holding motionMu.
func (s *Server) creatureSightCanDetectCreatureLocked(motion, victim *creatureMotion) bool {
	return s.detectSeerSeesCreature(s.canDetectSeerForLocked(motion), motion, victim)
}

func (s *Server) detectSeerSeesCreature(seer canDetectSeer, motion, victim *creatureMotion) bool {
	if motion == nil || victim == nil {
		return true
	}
	if seer.guid != 0 && s.creatureHasStalkedAuraFrom(victim, seer.guid) {
		return true
	}
	if seer.sess != nil {
		if !s.seerCanDetectInvisibilityOfCreature(seer, victim) {
			return false
		}
		return s.playerSeerCanDetectStealthOfCreature(seer.sess, victim)
	}
	if seer.motion != nil && seer.motion != motion {
		if !s.seerCanDetectInvisibilityOfCreature(seer, victim) {
			return false
		}
		return s.seerCanDetectStealthOfCreature(seer, victim)
	}
	return s.wildCreatureCanDetectCreature(motion, victim)
}

// creatureSightAlertBand is the checkAlert=true band for a
// possibly-controlled scanner: geometry, level and reach come from the
// controller (a player controller caps the range at 30 yards before the
// alert addition, Object.cpp:1776-1781; a creature controller rides the
// wild band with controller geometry), while the aggro-distance no-alert
// arm stays the caller's scanner-side check and the turn/distract effect
// stays scanner-side. A wild scanner keeps creatureStealthAlertBand,
// which now carries the per-type MOD_STEALTH_DETECT (17) sums as C++
// does, and a creature controller rides that same band.
func (s *Server) creatureSightAlertBand(motion *creatureMotion, ts *session, dist float32) (bool, float32) {
	if motion == nil || ts == nil || ts.player == nil || !ts.isStealthed() {
		return false, 0
	}
	seer := s.canDetectSeerFor(motion)
	if seer.sess != nil && seer.sess.player != nil {
		ctrl := seer.sess
		combatReach := float32(1.5)
		if ctrl.player.CombatReach > 0 {
			combatReach = ctrl.player.CombatReach
		}
		cdist := float32(distance3D(ctrl.player.X, ctrl.player.Y, ctrl.player.Z, ts.player.X, ts.player.Y, ts.player.Z))
		if cdist < combatReach {
			return false, 0
		}
		if !hasInArc(ctrl.player.Orientation, ctrl.player.X, ctrl.player.Y, ts.player.X, ts.player.Y, math.Pi) {
			return false, 0
		}
		cLevel := uint32(1)
		if ctrl.player.Level > 0 {
			cLevel = uint32(ctrl.player.Level)
		}
		// Player level of IsAlwaysDetectableFor (Player.cpp:22584-22597):
		// a group-visible target is always detectable for its
		// controller, so it never sits in the alert-only band.
		if ts.playerGroupAlwaysDetectable(ctrl) {
			return false, 0
		}
		seerDetect := map[int32]int32{}
		for _, aura := range ctrl.loadedAuras() {
			if aura == nil || aura.Stopped || aura.AuraType != spellAuraStealthDetect {
				continue
			}
			seerDetect[aura.MiscValue] += int32(aura.Amount)
		}
		ctrl.addPassiveAuraSumsByMisc(spellAuraStealthDetect, seerDetect)
		alerted := false
		maxAlert := float32(0)
		for _, mv := range ts.stealthMiscValues() {
			if ctrl.hasAuraTypeWithMiscValue(spellAuraDetectStealth, mv) {
				return false, 0
			}
			detectionValue := int32(30) + int32(cLevel-1)*5 + seerDetect[mv] - ts.stealthValueForType(mv)
			visibilityRange := float32(detectionValue)*0.3 + combatReach
			if visibilityRange > 30.0 {
				visibilityRange = 30.0
			}
			alertRange := visibilityRange + (visibilityRange*0.08 + 1.5)
			if alertRange > maxAlert {
				maxAlert = alertRange
			}
			if cdist > alertRange {
				return false, 0
			}
			if cdist > visibilityRange {
				alerted = true
			}
		}
		if !alerted {
			return false, 0
		}
		return true, maxAlert
	}
	if seer.motion != nil && seer.motion != motion {
		cdist := float32(distance3D(seer.motion.X, seer.motion.Y, seer.motion.Z, ts.player.X, ts.player.Y, ts.player.Z))
		return creatureStealthAlertBand(seer.motion, ts, cdist)
	}
	return creatureStealthAlertBand(motion, ts, dist)
}

// wildCreatureCanDetectPlayer runs CanDetect for a wild motion seer
// against a player target, in C++ order: IsAlwaysDetectableFor (stalked
// by the seer, Unit.cpp:8640) first, then invisibility
// (Object.cpp:1688-1717), then stealth (Object.cpp:1719-1790).
func (s *Server) wildCreatureCanDetectPlayer(m *creatureMotion, ts *session) bool {
	if m == nil || ts == nil || ts.player == nil {
		return true
	}
	if ts.hasStalkedAuraFrom(m.GUID) {
		return true
	}
	if !s.wildCreatureCanDetectInvisibilityOfPlayer(m, ts) {
		return false
	}
	return s.wildCreatureCanDetectStealthOfPlayer(m, ts)
}

// wildCreatureCanDetectInvisibilityOfPlayer mirrors
// WorldObject::CanDetectInvisibilityOf (Object.cpp:1688-1717) with a
// creature seer: every invisibility type the target carries must be
// covered by the seer's MOD_INVISIBILITY_DETECT (19) sum for that type
// (presence gate plus value compare, so a zero-value invisibility still
// needs a detect flag), and the reciprocal flags arm (Object.cpp:1704-1706)
// requires every invisibility type the seer carries to sit in the
// target's detect set, or the seer cannot see the target at all.
func (s *Server) wildCreatureCanDetectInvisibilityOfPlayer(m *creatureMotion, ts *session) bool {
	if m == nil {
		return true
	}
	return s.seerCanDetectInvisibilityOfPlayer(canDetectSeer{guid: m.GUID, motion: m}, ts)
}

// wildCreatureCanDetectStealthOfPlayer mirrors
// WorldObject::CanDetectStealthOf (Object.cpp:1719-1790) with a creature
// seer: contact distance and the front-arc gate first, then per stealth
// type in ascending order the DETECT_STEALTH (228) misc-matched
// auto-detect arm and the level/detect-sum range arm. The seer's
// MOD_STEALTH_DETECT (17) sum is per type (Object.cpp:1764), and there is
// no MAX_PLAYER_STEALTH_DETECT_RANGE cap: C++ caps the range only when
// the seer is a player (Object.cpp:1776). The target's stealth value
// follows the session-path convention (global 16+154 sum).
func (s *Server) wildCreatureCanDetectStealthOfPlayer(m *creatureMotion, ts *session) bool {
	if m == nil {
		return true
	}
	return s.seerCanDetectStealthOfPlayer(canDetectSeer{guid: m.GUID, motion: m}, ts)
}

// wildCreatureCanDetectCreature is the creature-target half of CanDetect
// for a wild motion seer, in the same C++ order as the player half:
// stalked, invisibility, stealth. The target's aura state comes from its
// live creature auras, so a stealthed or invisible creature target now
// judges instead of passing unconditionally.
func (s *Server) wildCreatureCanDetectCreature(m, tm *creatureMotion) bool {
	if m == nil || tm == nil {
		return true
	}
	if s.creatureHasStalkedAuraFrom(tm, m.GUID) {
		return true
	}
	if !s.wildCreatureCanDetectInvisibilityOfCreature(m, tm) {
		return false
	}
	return s.wildCreatureCanDetectStealthOfCreature(m, tm)
}

// creatureHasStalkedAuraFrom mirrors the Unit::IsAlwaysDetectableFor
// stalked arm (Unit.cpp:8640-8647) for a creature target: a live
// SPELL_AURA_MOD_STALKED (68) effect cast by the seer GUID.
func (s *Server) creatureHasStalkedAuraFrom(tm *creatureMotion, seerGUID uint64) bool {
	if s == nil || tm == nil || seerGUID == 0 {
		return false
	}
	// HasAuraTypeWithCaster iterates live effects (Unit.cpp:4672-4677),
	// so a multi-effect spell whose stored AuraType is not 68 still
	// counts; the DBC+EffectMask twin is creatureHasAuraTypeWithCaster.
	return s.creatureHasAuraTypeWithCaster(creatureAuraKeyForMotion(tm), spellAuraModStalked, seerGUID)
}

// wildCreatureCanDetectInvisibilityOfCreature is the creature-target twin
// of wildCreatureCanDetectInvisibilityOfPlayer: per-type 18/19 sums on
// both motions, with the same presence-gated value compare and reciprocal
// flags arm.
func (s *Server) wildCreatureCanDetectInvisibilityOfCreature(m, tm *creatureMotion) bool {
	if m == nil {
		return true
	}
	return s.seerCanDetectInvisibilityOfCreature(canDetectSeer{guid: m.GUID, motion: m}, tm)
}

// wildCreatureCanDetectStealthOfCreature is the creature-target twin of
// wildCreatureCanDetectStealthOfPlayer: the target's stealth types are the
// misc keys of its live MOD_STEALTH (16) sums, its stealth value the
// 16+154 sums, and the seer's 17 sum is per type as in C++.
func (s *Server) wildCreatureCanDetectStealthOfCreature(m, tm *creatureMotion) bool {
	if m == nil {
		return true
	}
	return s.seerCanDetectStealthOfCreature(canDetectSeer{guid: m.GUID, motion: m}, tm)
}

// playerSeerCanDetectCreature is the player-seer twin of
// wildCreatureCanDetectCreature: WorldObject::CanDetect (Object.cpp:1664-1686)
// is generic over units, so a player caster judges a creature target through
// the target motion's live creature-aura sums, not unconditionally. Order is
// the C++ order: stalked by the seer (Unit.cpp:8640) first, then
// invisibility (Object.cpp:1688-1717), then stealth (Object.cpp:1719-1790,
// checkAlert=false as on the spell gate). The seer's side rides the session
// aura folds (position, level, combat reach, orientation, 17/19/228 sums);
// the target's side rides the motion's creature-aura sums, so Lua AddAura
// presence-only markers stay invisible here as on the wild twin. GM seers
// pass inside, mirroring canDetectStealthOf/canDetectInvisibilityOfPlayer.
// Unresolvable seer/target and a target carrying no stealth or invisibility
// aura state pass; the reciprocal invisibility arm still judges a seer
// carrying invisibility against a target that cannot detect it.
func (s *Server) playerSeerCanDetectCreature(seer *session, tm *creatureMotion) bool {
	if s == nil || seer == nil || seer.player == nil || tm == nil {
		return true
	}
	if (seer.player.ExtraFlags&playerExtraGMOn != 0) || (seer.player.PlayerFlags&playerFlagGM != 0) || seer.gmVisibilityDetect != 0 {
		return true
	}
	if s.creatureHasStalkedAuraFrom(tm, seer.playerGUID) {
		return true
	}
	if !s.playerSeerCanDetectInvisibilityOfCreature(seer, tm) {
		return false
	}
	return s.playerSeerCanDetectStealthOfCreature(seer, tm)
}

// playerSeerCanDetectInvisibilityOfCreature mirrors
// WorldObject::CanDetectInvisibilityOf (Object.cpp:1688-1717) with a player
// seer and a creature target: every invisibility type the target carries
// must be covered by the seer's MOD_INVISIBILITY_DETECT (19) sum for that
// type (presence gate plus value compare), and the reciprocal flags arm
// (Object.cpp:1704-1706) requires every invisibility type the seer carries
// to sit in the target's detect set.
func (s *Server) playerSeerCanDetectInvisibilityOfCreature(seer *session, tm *creatureMotion) bool {
	if s == nil || seer == nil || seer.player == nil || tm == nil {
		return true
	}
	targetInvis := s.totemCreatureAuraMiscSums(tm, spellAuraModInvisibility)
	targetDetect := s.totemCreatureAuraMiscSums(tm, spellAuraInvisibilityDetect)
	seerDetect := map[int32]int32{}
	seer.addDrunkDetect(seerDetect)
	seerInvis := map[int32]bool{}
	for _, aura := range seer.loadedAuras() {
		if aura == nil || aura.Stopped {
			continue
		}
		if aura.AuraType == spellAuraInvisibilityDetect {
			seerDetect[aura.MiscValue] += int32(aura.Amount)
		}
		if aura.AuraType == spellAuraModInvisibility {
			seerInvis[aura.MiscValue] = true
		}
	}
	seer.addPassiveAuraSumsByMisc(spellAuraInvisibilityDetect, seerDetect)
	for misc, value := range targetInvis {
		detect, ok := seerDetect[misc]
		if !ok || detect < value {
			return false
		}
	}
	for misc := range seerInvis {
		if _, ok := targetDetect[misc]; !ok {
			return false
		}
	}
	return true
}

// playerSeerCanDetectStealthOfCreature mirrors
// WorldObject::CanDetectStealthOf (Object.cpp:1719-1790) with a player seer
// and a creature target, checkAlert=false: contact distance and the
// front-arc gate first, then per stealth type in ascending order the
// DETECT_STEALTH (228) misc-matched auto-detect arm and the level/detect-sum
// range arm. The 30-yard cap applies because the seer is a player
// (Object.cpp:1776), unlike the creature-seer twin. The target's stealth
// value follows the wild twin's convention (global 16+154 sum); the seer's
// MOD_STEALTH_DETECT (17) sum is per type (Object.cpp:1764).
func (s *Server) playerSeerCanDetectStealthOfCreature(seer *session, tm *creatureMotion) bool {
	if s == nil || seer == nil || seer.player == nil || tm == nil {
		return true
	}
	targetStealth := s.totemCreatureAuraMiscSums(tm, spellAuraModStealth)
	if len(targetStealth) == 0 {
		return true
	}
	combatReach := float32(1.5)
	if seer.player.CombatReach > 0 {
		combatReach = seer.player.CombatReach
	}
	dist := float32(distance3D(seer.player.X, seer.player.Y, seer.player.Z, tm.X, tm.Y, tm.Z))
	if dist < combatReach {
		return true
	}
	if !hasInArc(seer.player.Orientation, seer.player.X, seer.player.Y, tm.X, tm.Y, math.Pi) {
		return false
	}
	seerDetect := map[int32]int32{}
	for _, aura := range seer.loadedAuras() {
		if aura == nil || aura.Stopped || aura.AuraType != spellAuraStealthDetect {
			continue
		}
		seerDetect[aura.MiscValue] += int32(aura.Amount)
	}
	seer.addPassiveAuraSumsByMisc(spellAuraStealthDetect, seerDetect)
	seerLevel := uint32(1)
	if seer.player.Level > 0 {
		seerLevel = uint32(seer.player.Level)
	}
	targetStealthLevel := s.totemCreatureAuraMiscSums(tm, spellAuraStealthLevel)
	miscs := make([]int32, 0, len(targetStealth))
	for mv := range targetStealth {
		miscs = append(miscs, mv)
	}
	sort.Slice(miscs, func(i, j int) bool { return miscs[i] < miscs[j] })
	for _, mv := range miscs {
		if seer.hasAuraTypeWithMiscValue(spellAuraDetectStealth, mv) {
			return true
		}
		detectionValue := int32(30) + int32(seerLevel-1)*5 + seerDetect[mv] - (targetStealth[mv] + targetStealthLevel[mv])
		visibilityRange := float32(detectionValue)*0.3 + combatReach
		if visibilityRange > 30.0 {
			visibilityRange = 30.0
		}
		if visibilityRange <= 0 || dist > visibilityRange {
			return false
		}
	}
	return true
}

// secGameMaster is SEC_GAMEMASTER on the AccountTypes scale (SEC_PLAYER 0,
// SEC_MODERATOR 1, SEC_GAMEMASTER 2): the GM-visibility value
// Unit::SetVisible(false) stores on a script-hidden creature (Unit.cpp:8659)
// and the compare point of the CanSeeOrDetect GM leg.
const secGameMaster uint8 = 2

// ghostBits carries one side of the SERVERSIDE_VISIBILITY_GHOST
// intersection test in WorldObject::CanSeeOrDetect (Object.cpp:1632): the
// target's visibility bits against the seer's detect bits. The ghost leg
// fires only when the intersection is empty.
type ghostBits struct {
	alive bool
	ghost bool
}

// playerGhostBits returns a player's visibility/detect bits: a ghost
// player carries GHOST only (SpellAuraEffects.cpp:1567-1568, the
// SPELL_AURA_GHOST apply arm), an alive player ALIVE only
// (SpellAuraEffects.cpp:1576-1577, the remove arm).
func playerGhostBits(isGhost bool) ghostBits {
	if isGhost {
		return ghostBits{ghost: true}
	}
	return ghostBits{alive: true}
}

// creatureGhostBits returns a creature's visibility bits and detect bits
// (Object.cpp:988-989 defaults, Creature.cpp:1142/1176): spirit healers,
// spirit guides and CREATURE_FLAG_EXTRA_GHOST_VISIBILITY (0x400) creatures
// carry GHOST on both sides; CREATURE_TYPE_FLAG_GHOST_VISIBLE creatures are
// visible to both sides (ALIVE|GHOST visibility, ALIVE detect); every other
// creature carries ALIVE on both sides.
func creatureGhostBits(m *creatureMotion) (vis, detect ghostBits) {
	if m == nil {
		return ghostBits{alive: true}, ghostBits{alive: true}
	}
	if m.NPCFlags&(npcFlagSpiritHealer|npcFlagSpiritGuide) != 0 || m.FlagsExtra&0x400 != 0 {
		return ghostBits{ghost: true}, ghostBits{ghost: true}
	}
	if m.TypeFlags&creatureTypeFlagGhostVisible != 0 {
		return ghostBits{alive: true, ghost: true}, ghostBits{alive: true}
	}
	return ghostBits{alive: true}, ghostBits{alive: true}
}

// playerTargetGMValue is a player target's SERVERSIDE_VISIBILITY_GM value:
// the account security while .gm visible off (Player::SetGMVisible(false),
// Player.cpp:2518, stores GetSecurity()), SEC_PLAYER otherwise. The marker
// is playerExtraGMInvisible; .gm on alone (SetGameMaster) changes only the
// detect side.
func playerTargetGMValue(ts *session) uint8 {
	if ts == nil || ts.player == nil || ts.player.ExtraFlags&playerExtraGMInvisible == 0 {
		return 0
	}
	return ts.security
}

// creatureTargetGMValue is a creature target's SERVERSIDE_VISIBILITY_GM
// value: SEC_GAMEMASTER while script-hidden (Unit::SetVisible(false)),
// SEC_PLAYER otherwise.
func creatureTargetGMValue(tm *creatureMotion) uint8 {
	if tm != nil && tm.ScriptHidden {
		return secGameMaster
	}
	return 0
}

// gmLegVerdict runs the GM leg of WorldObject::CanSeeOrDetect
// (Object.cpp:1622-1630) and reports whether it decides the verdict: a
// GM-mode seer (nonzero detect) sees a normally-visible target outright,
// skipping the ghost, despawn and detect legs; a hidden target is visible
// only to a seer whose detect level reaches its value.
func gmLegVerdict(seerDetectGM, targetGMValue uint8) (decided, visible bool) {
	if targetGMValue == 0 {
		if seerDetectGM != 0 {
			return true, true
		}
		return false, false
	}
	return true, seerDetectGM >= targetGMValue
}

// ghostLegVerdict runs the ghost leg of WorldObject::CanSeeOrDetect
// (Object.cpp:1632-1647): when the target's visibility bits and the seer's
// detect bits share nothing, only a player seer against a player target of
// the same team that is group-visible for the seer still sees the target;
// every other seer/target pair fails.
func ghostLegVerdict(seerDetect, targetVis ghostBits, seerIsPlayer, targetIsPlayer, sameTeamAndGroupVisible bool) (decided, visible bool) {
	if (targetVis.alive && seerDetect.alive) || (targetVis.ghost && seerDetect.ghost) {
		return false, false
	}
	if seerIsPlayer && targetIsPlayer {
		return true, sameTeamAndGroupVisible
	}
	return true, false
}

// creatureSightGhostBlocked is the SERVERSIDE_VISIBILITY_GHOST leg of
// WorldObject::CanSeeOrDetect (Object.cpp:1649-1661) for a creature seer
// against a creature victim: the victim's visibility bits against the
// seer's OWN detect bits. The leg sits in CanSeeOrDetect itself, so it
// does not route through the controller the way the CanDetect legs do
// (creatureSeerSpellGateVisibleToCreature is the precedent). A normal
// seer never sees a ghost-only victim (spirit healer/guide, 0x400 flag:
// GHOST visibility against ALIVE detect), and a ghost-only seer never
// sees an alive victim. Player victims need no leg here: ghost players
// resolve dead, and the query's dead arms plus the scan's IsDead skip
// already exclude them. Self targets pass: CanSeeOrDetect returns true
// for this == obj (Object.cpp:1575).
func creatureSightGhostBlocked(seer, victim *creatureMotion) bool {
	if seer == nil || victim == nil || seer.GUID == victim.GUID {
		return false
	}
	_, seerDetect := creatureGhostBits(seer)
	targetVis, _ := creatureGhostBits(victim)
	if decided, visible := ghostLegVerdict(seerDetect, targetVis, false, false, false); decided {
		return !visible
	}
	return false
}

// playerGroupAlwaysDetectable mirrors the Player level of
// IsAlwaysDetectableFor (Player.cpp:22584-22597) at the CanDetect level:
// a player target is always detectable for a player seer group-visible
// for it under the default group-visibility config (IsGroupVisibleFor
// defaulting to IsInSameGroupWith: the same session, or the same group
// in the same subgroup, via sessionsInSameGroupWith). The duel arm
// suppresses the leg, not detection itself: while the target's duel
// against the seer has left CHALLENGED (countdown running, or DuelTeam
// set once in progress), the target is not always detectable for that
// seer and the normal invisibility/stealth arms judge instead; a merely
// challenged duel leaves the leg live. Callers check the Unit-level
// stalked arm before this leg, as C++ does. Creature seers never reach
// this leg (seer->ToPlayer() is null in C++), and creature targets have
// no Player level at all, so the wild and creature-target twins are
// untouched; the controlled/pet session-seer paths inherit it through
// the two session detect functions.
func (target *session) playerGroupAlwaysDetectable(seer *session) bool {
	if target == nil || target.player == nil || seer == nil || seer.player == nil {
		return false
	}
	if target.duelPartner == seer.playerGUID && (target.duelCountdown || target.player.DuelTeam != 0) {
		return false
	}
	srv := target.server
	if srv == nil {
		srv = seer.server
	}
	if srv == nil {
		return false
	}
	return srv.isGroupVisibleFor(seer, target)
}

// isGroupVisibleFor mirrors Player::IsGroupVisibleFor
// (Player.cpp:2525-2534): the CONFIG_GROUP_VISIBILITY switch
// (Visibility.GroupMode, World.cpp:1029 default 1). Mode 1 is
// IsInSameRaidWith (self, or same group any subgroup), mode 2 same
// team, mode 3 never (not even self), any other value
// IsInSameGroupWith (self, or same group same subgroup).
func (s *Server) isGroupVisibleFor(a, b *session) bool {
	if s == nil || a == nil || b == nil || a.player == nil || b.player == nil {
		return false
	}
	switch s.Config.VisibilityGroupMode {
	case 1:
		return a.playerGUID == b.playerGUID || (a.groupID != 0 && a.groupID == b.groupID)
	case 2:
		return raceTeam(a.player.Race) == raceTeam(b.player.Race)
	case 3:
		return false
	default:
		return s.sessionsInSameGroupWith(a, b)
	}
}

// sessionsInSameGroupWith mirrors Player::IsInSameGroupWith
// (Player.cpp:2537-2541): the same session, or two sessions in one
// group in the same subgroup. A missing group row reads as not
// group-visible.
func (s *Server) sessionsInSameGroupWith(a, b *session) bool {
	if s == nil || a == nil || b == nil || a.player == nil || b.player == nil {
		return false
	}
	if a.playerGUID == b.playerGUID {
		return true
	}
	if a.groupID == 0 || a.groupID != b.groupID {
		return false
	}
	g := s.findGroupByID(a.groupID)
	if g == nil {
		return false
	}
	as, okA := g.memberSubGroup(a.playerGUID)
	bs, okB := g.memberSubGroup(b.playerGUID)
	return okA && okB && as == bs
}

// spellGatePlayerNeverSeesPlayer runs the CanNeverSee leg
// (Object.cpp:1659-1662: different map or disjoint phase) plus the
// IsNeverVisible player legs (Player.cpp:22560-22568: logout or loading)
// for a player seer against a player target. A different instance is a
// different Map object in C++, so the instance id rides the map leg.
// The seer's phase mask is currentPlayerPhaseMask (GM players carry
// PHASEMASK_ANYWHERE, Player.cpp:2456, SetGameMaster). The
// findSessionByGUID worldReady gate makes the loading half unreachable
// through the spell gates; it is kept so the leg reads complete
// against the C++.
func spellGatePlayerNeverSeesPlayer(seer, ts *session) bool {
	if seer == nil || seer.player == nil || ts == nil || ts.player == nil {
		return false
	}
	if ts.loggingOut || ts.playerLoading {
		return true
	}
	if seer.player.Map != ts.player.Map || seer.player.InstanceID != ts.player.InstanceID {
		return true
	}
	return seer.currentPlayerPhaseMask()&ts.currentPlayerPhaseMask() == 0
}

// creatureEffectivePhaseMask is a creature motion's live phase mask for
// the CanNeverSee phase arm: the runtime 261-phase override while one is
// active (the totem helper's read), else motion.PhaseMask, else
// PHASEMASK_NORMAL (1) for motions whose spawn row was never read.
func (s *Server) creatureEffectivePhaseMask(m *creatureMotion) uint32 {
	if m == nil {
		return 1
	}
	if s != nil {
		s.auraMu.Lock()
		mask, ok := s.creaturePhaseOverride[creatureAuraKeyForMotion(m)]
		s.auraMu.Unlock()
		if ok {
			// An explicit SetPhaseMask(0) override is a real mask
			// (invisible to every phase), not an absent one.
			return mask
		}
	}
	if m.PhaseMaskKnown {
		return m.PhaseMask
	}
	if m.PhaseMask != 0 {
		return m.PhaseMask
	}
	return 1
}

// spellGatePlayerNeverSeesCreature runs CanNeverSee for a player seer
// against a creature target: map/instance (vacuous through the
// seer-scoped motion lookup, kept for callers passing a foreign
// motion) and the phase intersection.
func (s *Server) spellGatePlayerNeverSeesCreature(seer *session, tm *creatureMotion) bool {
	if seer == nil || seer.player == nil || tm == nil {
		return false
	}
	if seer.player.Map != tm.Map || seer.player.InstanceID != tm.InstanceID {
		return true
	}
	return seer.currentPlayerPhaseMask()&s.creatureEffectivePhaseMask(tm) == 0
}

// spellGateCreatureNeverSeesPlayer runs CanNeverSee for a creature seer
// (wild, controlled, or pet motion) against a player target: the
// caster motion's map/instance/phase, never the controller session's
// (CanNeverSee reads this; only CanDetect routes through the
// controller, Object.cpp:1664-1680).
func (s *Server) spellGateCreatureNeverSeesPlayer(m *creatureMotion, ts *session) bool {
	if m == nil || ts == nil || ts.player == nil {
		return false
	}
	if m.Map != ts.player.Map || m.InstanceID != ts.player.InstanceID {
		return true
	}
	return s.creatureEffectivePhaseMask(m)&ts.currentPlayerPhaseMask() == 0
}

// spellGateCreatureNeverSeesCreature runs CanNeverSee for a creature
// seer against a creature target.
func (s *Server) spellGateCreatureNeverSeesCreature(m, tm *creatureMotion) bool {
	if m == nil || tm == nil {
		return false
	}
	if m.Map != tm.Map || m.InstanceID != tm.InstanceID {
		return true
	}
	return s.creatureEffectivePhaseMask(m)&s.creatureEffectivePhaseMask(tm) == 0
}

// creatureOwnerGroupVisibleFor runs the second IsAlwaysVisibleFor leg
// (Unit.cpp:8624-8628): a unit whose owner is a player is always
// visible to a player the owner is group-visible for. GetOwner is the
// owner, not the charmer, so the read is motionOwnerGUID (the
// summoned-by slot, charm-proof), and the group read is the
// IsGroupVisibleFor twin. An offline owner resolves to no session
// and the leg stays out.
func (s *Server) creatureOwnerGroupVisibleFor(seer *session, tm *creatureMotion) bool {
	if s == nil || seer == nil || seer.player == nil || tm == nil {
		return false
	}
	ownerGUID := motionOwnerGUID(tm)
	if ownerGUID == 0 {
		return false
	}
	os := s.findSessionByGUID(ownerGUID)
	if os == nil || os.player == nil {
		return false
	}
	return s.isGroupVisibleFor(seer, os)
}

// playerSeerSpellGateVisibleToPlayer runs the spell gate's visibility
// check (SpellInfo::CheckTarget, SpellInfo.cpp:1641-1642) for a player
// seer against a player target: the CanNeverSee map/phase and
// IsNeverVisible legs, the CanAlwaysSee farsight leg, the GM leg, then
// the ghost team/group leg, then the detect sums. The despawn leg cannot
// fire for players (Object.h:573 base, no Unit override) and the
// distanceCheck legs (sight-range, corpse-visibility,
// vehicle-accessory) never run: CheckTarget calls CanSeeOrDetect with
// the defaults (Object.h:391).
func (s *session) playerSeerSpellGateVisibleToPlayer(ts *session) bool {
	if s == nil || s.player == nil || ts == nil || ts.player == nil {
		return true
	}
	if spellGatePlayerNeverSeesPlayer(s, ts) {
		return false
	}
	// CanAlwaysSee (Player.cpp:22571-22580): the seer's farsight
	// viewpoint is always visible; the being-moved leg is vacuous for
	// player targets (the mover is the seer, a possessed creature, or
	// a vehicle, never another player).
	if s.player.FarsightGUID == ts.playerGUID {
		return true
	}
	if decided, visible := gmLegVerdict(s.gmVisibilityDetect, playerTargetGMValue(ts)); decided {
		return visible
	}
	seerGhost := s.player.PlayerFlags&playerFlagGhost != 0
	targetGhost := ts.player.PlayerFlags&playerFlagGhost != 0
	sameTeamAndGroup := raceTeam(s.player.Race) == raceTeam(ts.player.Race) && s.server.isGroupVisibleFor(s, ts)
	if decided, visible := ghostLegVerdict(playerGhostBits(seerGhost), playerGhostBits(targetGhost), true, true, sameTeamAndGroup); decided {
		return visible
	}
	return s.canDetectStealthOf(ts) && s.canDetectInvisibilityOfPlayer(ts)
}

// playerSeerMovedUnitGUID mirrors Unit::GetUnitBeingMoved for a player
// seer (Player::CanAlwaysSee, Player.cpp:22571-22575): the possessed
// creature while possessing (SetClientControl -> SetMovedUnit,
// Player.cpp:24239-24272), else the driven vehicle while driving a
// control seat (moverGUID's vehicle arm), else 0 — the self case is
// already true at Object.cpp:1575 and never needs the leg, and 0
// keeps a self-moving seer from matching a motion GUID numerically.
func (s *session) playerSeerMovedUnitGUID() uint64 {
	if s == nil || s.player == nil {
		return 0
	}
	if g := s.possessedCreatureGUID(); g != 0 {
		return g
	}
	if s.controlsVehicle() {
		return s.player.VehicleGUID
	}
	return 0
}

// playerSeerSpellGateVisibleToCreature is the creature-target twin: GM leg
// (script-hidden creatures need a GM-mode seer), ghost leg (alive seers
// cannot target ghost-only creatures, ghost seers cannot target alive-only
// ones), then the despawn leg (creatureInvisibleDueToDespawn,
// Creature::IsInvisibleDueToDespawn, Creature.cpp:1936-1948), then the
// player-seer detect core.
func (s *Server) playerSeerSpellGateVisibleToCreature(seer *session, tm *creatureMotion) bool {
	if s == nil || seer == nil || seer.player == nil || tm == nil {
		return true
	}
	if s.spellGatePlayerNeverSeesCreature(seer, tm) {
		return false
	}
	// CanAlwaysSee legs (Player.cpp:22571-22580): the farsight
	// viewpoint, as on the player-target twin, and the unit being
	// moved (GetUnitBeingMoved, Unit.h:1203) via
	// playerSeerMovedUnitGUID — a driven vehicle or a possessed
	// creature. A possessed target is also covered by the charmer leg
	// below; the moved-unit leg is what carries the driven-vehicle
	// case. The stale "sessions carry no vehicle GUID" note is
	// corrected: player.VehicleGUID plus moverGUID carry it.
	if seer.player.FarsightGUID == tm.GUID {
		return true
	}
	if seer.playerSeerMovedUnitGUID() == tm.GUID {
		return true
	}
	if s.creatureOwnerGroupVisibleFor(seer, tm) {
		return true
	}
	// IsAlwaysVisibleFor (Object.cpp:1581, Unit.cpp:8615-8621) precedes
	// the GM leg: a unit is always visible to its charmer-or-owner.
	if creatureCharmerOrOwnerGUID(tm) == seer.playerGUID {
		return true
	}
	if decided, visible := gmLegVerdict(seer.gmVisibilityDetect, creatureTargetGMValue(tm)); decided {
		return visible
	}
	targetVis, _ := creatureGhostBits(tm)
	seerGhost := seer.player.PlayerFlags&playerFlagGhost != 0
	if decided, visible := ghostLegVerdict(playerGhostBits(seerGhost), targetVis, true, false, false); decided {
		return visible
	}
	// CanSeeOrDetect's despawn leg (Object.cpp:1650), after the ghost
	// leg and before CanDetect: a dead target whose corpse-removal
	// phase has applied is invisible even to dead-target spells.
	if s.creatureInvisibleDueToDespawn(tm) {
		return false
	}
	return s.playerSeerCanDetectCreature(seer, tm)
}

// creatureSeerSpellGateVisibleToPlayer is the wild/controlled-creature
// seer twin for player targets: the creature's own GM detect is 0
// (creatures carry no security), so GM-hidden player targets fail; the
// ghost leg uses the creature's own detect bits, not the controller's
// (only CanDetect, Object.cpp:1664-1680, routes through the controller);
// then the wild detect core.
func (s *Server) creatureSeerSpellGateVisibleToPlayer(m *creatureMotion, ts *session) bool {
	if s == nil || m == nil || ts == nil || ts.player == nil {
		return true
	}
	if s.spellGateCreatureNeverSeesPlayer(m, ts) {
		return false
	}
	// CanAlwaysSee (Object.cpp:1581): Creature::CanAlwaysSee
	// (Creature.cpp:1952-1958) delegates to the AI, whose only
	// override is GuardAI::CanSeeAlways (guardCanSeeAlways). The
	// target player's charmer-or-owner IsAlwaysVisibleFor leg has
	// no Go model (sessions carry no charmer GUID for
	// mind-controlled players).
	if guardCanSeeAlways(m, ts.playerGUID) {
		return true
	}
	if decided, visible := gmLegVerdict(0, playerTargetGMValue(ts)); decided {
		return visible
	}
	_, seerDetect := creatureGhostBits(m)
	targetGhost := ts.player.PlayerFlags&playerFlagGhost != 0
	if decided, visible := ghostLegVerdict(seerDetect, playerGhostBits(targetGhost), false, true, false); decided {
		return visible
	}
	return s.wildCreatureCanDetectPlayer(m, ts)
}

// creatureSeerSpellGateVisibleToCreature is the creature-target twin,
// with the despawn leg (creatureInvisibleDueToDespawn) between the
// ghost leg and the detect core, in C++ order.
func (s *Server) creatureSeerSpellGateVisibleToCreature(m, tm *creatureMotion) bool {
	if s == nil || m == nil || tm == nil {
		return true
	}
	if s.spellGateCreatureNeverSeesCreature(m, tm) {
		return false
	}
	if creatureCharmerOrOwnerGUID(tm) == m.GUID {
		return true
	}
	if decided, visible := gmLegVerdict(0, creatureTargetGMValue(tm)); decided {
		return visible
	}
	_, seerDetect := creatureGhostBits(m)
	targetVis, _ := creatureGhostBits(tm)
	if decided, visible := ghostLegVerdict(seerDetect, targetVis, false, false, false); decided {
		return visible
	}
	// CanSeeOrDetect's despawn leg (Object.cpp:1650), after the ghost
	// leg and before CanDetect: a dead target whose corpse-removal
	// phase has applied is invisible even to dead-target spells.
	if s.creatureInvisibleDueToDespawn(tm) {
		return false
	}
	return s.wildCreatureCanDetectCreature(m, tm)
}

// creatureSeerSpellGateVisibleTarget resolves the target like
// wildCreatureCanDetectTarget and runs the matching twin; unresolvable
// targets fail open as on the detect core.
func (s *Server) creatureSeerSpellGateVisibleTarget(m *creatureMotion, targetGUID uint64) bool {
	if s == nil || m == nil || targetGUID == 0 || targetGUID == m.GUID {
		return true
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		return s.creatureSeerSpellGateVisibleToPlayer(m, ts)
	}
	if tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); tm != nil {
		return s.creatureSeerSpellGateVisibleToCreature(m, tm)
	}
	return true
}

// controlledCreatureSeerSpellGateVisibleToPlayer is the charmed/owned
// creature-caster twin for player targets: GM and ghost legs judge through
// the caster motion's own values (CanSeeOrDetect reads this, not the
// controller), while the detect sums still judge through the controller
// session (CanDetect routing).
func (s *Server) controlledCreatureSeerSpellGateVisibleToPlayer(m *creatureMotion, seer, ts *session) bool {
	if s == nil || m == nil || seer == nil || ts == nil || ts.player == nil {
		return true
	}
	if s.spellGateCreatureNeverSeesPlayer(m, ts) {
		return false
	}
	// CanAlwaysSee reads the caster creature's AI (guardCanSeeAlways),
	// not the controller's.
	if guardCanSeeAlways(m, ts.playerGUID) {
		return true
	}
	if decided, visible := gmLegVerdict(0, playerTargetGMValue(ts)); decided {
		return visible
	}
	_, seerDetect := creatureGhostBits(m)
	targetGhost := ts.player.PlayerFlags&playerFlagGhost != 0
	if decided, visible := ghostLegVerdict(seerDetect, playerGhostBits(targetGhost), false, true, false); decided {
		return visible
	}
	return seer.canDetectStealthOf(ts) && seer.canDetectInvisibilityOfPlayer(ts)
}

// controlledCreatureSeerSpellGateVisibleToCreature is the
// creature-target twin of controlledCreatureSeerSpellGateVisibleToPlayer:
// the head legs and the GM/ghost legs read the caster motion (this),
// while the detect sums judge through the controller session's
// player-seer detect core (CanDetect routing, Object.cpp:1664-1680).
// The despawn leg rides creatureInvisibleDueToDespawn between the
// ghost leg and the detect core, in C++ order.
// Callers exclude self targets (this == obj, Object.cpp:1575).
func (s *Server) controlledCreatureSeerSpellGateVisibleToCreature(m *creatureMotion, seer *session, tm *creatureMotion) bool {
	if s == nil || m == nil || seer == nil || seer.player == nil || tm == nil {
		return true
	}
	if s.spellGateCreatureNeverSeesCreature(m, tm) {
		return false
	}
	if creatureCharmerOrOwnerGUID(tm) == m.GUID {
		return true
	}
	if decided, visible := gmLegVerdict(0, creatureTargetGMValue(tm)); decided {
		return visible
	}
	_, seerDetect := creatureGhostBits(m)
	targetVis, _ := creatureGhostBits(tm)
	if decided, visible := ghostLegVerdict(seerDetect, targetVis, false, false, false); decided {
		return visible
	}
	// CanSeeOrDetect's despawn leg (Object.cpp:1650), after the ghost
	// leg and before CanDetect: a dead target whose corpse-removal
	// phase has applied is invisible even to dead-target spells.
	if s.creatureInvisibleDueToDespawn(tm) {
		return false
	}
	return s.playerSeerCanDetectCreature(seer, tm)
}

// petSeerSpellGateVisibleToPlayer is the pet-caster twin: the pet's own GM
// detect is 0 and its ghost detect is its own creature bits, while the
// detect sums judge through the driving session's core as before.
func (s *Server) petSeerSpellGateVisibleToPlayer(motion *creatureMotion, detectSeer, ts *session) bool {
	if s == nil || detectSeer == nil || ts == nil || ts.player == nil {
		return true
	}
	// CanNeverSee reads the pet motion, not the driving session.
	if s.spellGateCreatureNeverSeesPlayer(motion, ts) {
		return false
	}
	if guardCanSeeAlways(motion, ts.playerGUID) {
		return true
	}
	if decided, visible := gmLegVerdict(0, playerTargetGMValue(ts)); decided {
		return visible
	}
	_, seerDetect := creatureGhostBits(motion)
	targetGhost := ts.player.PlayerFlags&playerFlagGhost != 0
	if decided, visible := ghostLegVerdict(seerDetect, playerGhostBits(targetGhost), false, true, false); decided {
		return visible
	}
	return detectSeer.canDetectStealthOf(ts) && detectSeer.canDetectInvisibilityOfPlayer(ts)
}

// petSeerSpellGateVisibleToCreature is the pet-caster creature-target
// twin, with the same seer split and the despawn leg riding
// creatureInvisibleDueToDespawn between the ghost leg and the detect core.
func (s *Server) petSeerSpellGateVisibleToCreature(motion *creatureMotion, detectSeer *session, tm *creatureMotion) bool {
	if s == nil || detectSeer == nil || tm == nil {
		return true
	}
	if s.spellGateCreatureNeverSeesCreature(motion, tm) {
		return false
	}
	if motion != nil && creatureCharmerOrOwnerGUID(tm) == motion.GUID {
		return true
	}
	if decided, visible := gmLegVerdict(0, creatureTargetGMValue(tm)); decided {
		return visible
	}
	_, seerDetect := creatureGhostBits(motion)
	targetVis, _ := creatureGhostBits(tm)
	if decided, visible := ghostLegVerdict(seerDetect, targetVis, false, false, false); decided {
		return visible
	}
	// CanSeeOrDetect's despawn leg (Object.cpp:1650), after the ghost
	// leg and before CanDetect: a dead target whose corpse-removal
	// phase has applied is invisible even to dead-target spells.
	if s.creatureInvisibleDueToDespawn(tm) {
		return false
	}
	return s.playerSeerCanDetectCreature(detectSeer, tm)
}

// creatureCharmerOrOwnerGUID mirrors Unit::GetCharmerOrOwnerGUID
// (Unit.h:1170): the charmer GUID while charmed, else the owner GUID.
// IsAlwaysVisibleFor (Unit.cpp:8615-8621) compares it against the seer.
func creatureCharmerOrOwnerGUID(m *creatureMotion) uint64 {
	if m == nil {
		return 0
	}
	if m.CharmerGUID != 0 {
		return m.CharmerGUID
	}
	return m.OwnerGUID
}
