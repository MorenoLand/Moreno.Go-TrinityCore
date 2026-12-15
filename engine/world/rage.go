package world

import "context"

const (
	powerRage = 1 // POWER_RAGE (SharedDefines.h power enum)

	spellAuraShareDamagePct         = 300   // SPELL_AURA_SHARE_DAMAGE_PCT (SpellAuraDefines.h:380)
	spellAuraModRageFromDamageDealt = 213   // SPELL_AURA_MOD_RAGE_FROM_DAMAGE_DEALT (SpellAuraDefines.h:293)
	spellBerserkerRage              = 18499 // Berserker Rage (doubles rage from damage taken, Unit.cpp:13471)
)

// rewardRagePoints mirrors Unit::RewardRage (Unit.cpp:13449-13478): the
// rage-conversion curve by level and the attacker/victim multipliers.
// Returns rage in POWER_RAGE units (1/10 point). RATE_POWER_RAGE_INCOME
// defaults to 1.0 in C++ and Go has no rate config (runes.go precedent), so
// it is folded as 1.0. The victim (taken) leg has no weaponSpeedHitFactor;
// the attacker (dealt) leg adds it before the 1/2 split and scales with
// SPELL_AURA_MOD_RAGE_FROM_DAMAGE_DEALT.
func rewardRagePoints(level, damage, weaponSpeedHitFactor uint32, attacker bool, rageFromDamageDealtPct int32, berserkerRage bool) uint32 {
	if level == 0 {
		level = 1
	}
	// C++ computes in float (Unit.cpp:13451-13477); float64 diverges by
	// one power unit in ~3.5% of inputs, so mirror the float32 math.
	lvl := float32(level)
	rageconversion := 0.0091107836*lvl*lvl + 3.225598133*lvl + 4.2652911
	if level > 70 {
		rageconversion += 13.27 * float32(level-70)
	}
	var addRage float32
	if attacker {
		addRage = (float32(damage)/rageconversion*7.5 + float32(weaponSpeedHitFactor)) / 2
		addRage += addRage * float32(rageFromDamageDealtPct) / 100
	} else {
		addRage = float32(damage) / rageconversion * 2.5
		if berserkerRage {
			addRage *= 2
		}
	}
	return uint32(addRage * 10)
}

// rageFromDamageDealtPct sums the attacker's SPELL_AURA_MOD_RAGE_FROM_DAMAGE_DEALT
// (213) modifiers (Unit::RewardRage, Unit.cpp:13464, via
// GetTotalAuraModifier — every effect index, not just the primary).
func (s *session) rageFromDamageDealtPct() int32 {
	if s == nil || s.player == nil {
		return 0
	}
	var total int32
	s.castMu.Lock()
	defer s.castMu.Unlock()
	for _, aura := range s.activeAuras {
		if aura == nil || aura.Stopped {
			continue
		}
		if s.server != nil && s.server.Data != nil {
			if spell, found, err := s.server.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == spellAuraModRageFromDamageDealt {
						total += aura.Amounts[index]
					}
				}
				continue
			}
		}
		if aura.AuraType == spellAuraModRageFromDamageDealt {
			total += int32(aura.Amount)
		}
	}
	return total
}

// creatureRageAuraFolds reads a creature's 213 pct sum and Berserker
// Rage (18499) presence for RewardRage. Callers hold motionMu, and
// auraMu nests under it nowhere else, so the read TryLocks: a
// contended aura store skips the folds rather than inverting the
// lock order.
func (sv *Server) creatureRageAuraFolds(motion *creatureMotion) (int32, bool) {
	if sv == nil || motion == nil {
		return 0, false
	}
	if !sv.auraMu.TryLock() {
		return 0, false
	}
	defer sv.auraMu.Unlock()
	var pct int32
	berserker := false
	for _, aura := range sv.activeCreatureAuras[creatureAuraKeyForMotion(motion)] {
		if aura == nil || aura.Stopped {
			continue
		}
		if aura.SpellID == spellBerserkerRage {
			berserker = true
		}
		if sv.Data != nil {
			if spell, found, err := sv.Data.Spell(aura.SpellID); err == nil && found {
				for index, effect := range spell.Effects {
					if aura.EffectMask&(1<<uint(index)) != 0 && effect.Aura == spellAuraModRageFromDamageDealt {
						pct += aura.Amounts[index]
					}
				}
				continue
			}
		}
		if aura.AuraType == spellAuraModRageFromDamageDealt {
			pct += int32(aura.Amount)
		}
	}
	return pct, berserker
}

// hasBerserkerRage reports the victim-side Berserker Rage (18499) arm of
// Unit::RewardRage (Unit.cpp:13470-13472), which doubles rage from damage taken.
func (s *session) hasBerserkerRage() bool {
	if s == nil || s.player == nil {
		return false
	}
	s.castMu.Lock()
	defer s.castMu.Unlock()
	aura, ok := s.activeAuras[spellBerserkerRage]
	return ok && aura != nil && !aura.Stopped
}

// grantRageFromDamageTaken mirrors the victim-side RewardRage leg of
// Unit::DealDamage (Unit.cpp:915-924): a surviving rage-user victim gains
// rage from damage + absorbed (no weaponSpeedHitFactor). Callers pass the
// absorbed-inclusive amount; absorbed-to-zero hits pass the absorbed amount
// (Unit.cpp:815-819).
func (s *session) grantRageFromDamageTaken(ctx context.Context, dmg uint32) {
	if s == nil || s.player == nil || s.player.Health == 0 || dmg == 0 {
		return
	}
	if playerPowerType(s.player) != powerRage {
		return
	}
	pts := rewardRagePoints(uint32(s.player.Level), dmg, 0, false, 0, s.hasBerserkerRage())
	if pts == 0 {
		return
	}
	s.adjustSpellPower(ctx, s.playerGUID, powerRage, int64(pts))
}

// grantCreatureRageFromDamageTaken is the creature-victim side of the
// DealDamage rage-received leg (Unit.cpp:915-924): rage-user creatures gain
// rage when they survive a hit. Go creature motions carry Powers[1] with a
// 100 max (autobalance_creature.go), so the bridge is the clamped
// ModifyPower analog plus the values-update broadcast.
func (sv *Server) grantCreatureRageFromDamageTaken(key creatureAuraKey, level uint32, dmg uint32) {
	if sv == nil || dmg == 0 {
		return
	}
	sv.motionMu.Lock()
	motion := sv.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	next, changed := sv.addCreatureRageLocked(motion, level, dmg)
	var mapID, instanceID uint32
	var guid uint64
	if changed {
		mapID, instanceID, guid = motion.Map, motion.InstanceID, motion.GUID
	}
	sv.motionMu.Unlock()
	if changed {
		sv.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{unitFieldPower1 + powerRage: next})
	}
}

// addCreatureRageLocked applies the rage-received RewardRage to a motion while
// the caller holds motionMu; it returns the new rage value and whether it
// changed (the caller owns the broadcast).
func (sv *Server) addCreatureRageLocked(motion *creatureMotion, level uint32, dmg uint32) (uint32, bool) {
	if motion == nil || dmg == 0 || motion.PowerType != powerRage || motion.Health == 0 {
		return 0, false
	}
	_, berserker := sv.creatureRageAuraFolds(motion)
	pts := rewardRagePoints(level, dmg, 0, false, 0, berserker)
	if pts == 0 {
		return 0, false
	}
	maximum := motion.MaxPowers[powerRage]
	if maximum == 0 {
		return 0, false
	}
	next := motion.Powers[powerRage] + pts
	if next < motion.Powers[powerRage] || next > maximum {
		next = maximum
	}
	if next == motion.Powers[powerRage] {
		return next, false
	}
	motion.Powers[powerRage] = next
	return next, true
}

// addCreatureRageDealtLocked applies the rage-from-damage-dealt RewardRage
// to a motion while the caller holds motionMu (Unit::DealDamage,
// Unit.cpp:789-813: RewardRage(rage_damage, weaponSpeedHitFactor, true) for
// DIRECT_DAMAGE only, attacker POWER_RAGE, weaponSpeedHitFactor =
// attackTime/1000 * 3.5 main-hand or 1.75 off-hand, doubled on crit); it
// returns the new rage value and whether it changed (the caller owns the
// broadcast). No dmg == 0 early return: a fully absorbed hit still grants
// the factor leg (rage_damage = absorbed), so the caller gates on
// damage+absorbed > 0 — the DealDamage-reached condition (Unit.cpp:1513).
func (sv *Server) addCreatureRageDealtLocked(motion *creatureMotion, level uint32, dmg uint32, weaponSpeedHitFactor uint32) (uint32, bool) {
	if motion == nil || motion.PowerType != powerRage || motion.Health == 0 {
		return 0, false
	}
	pct, _ := sv.creatureRageAuraFolds(motion)
	pts := rewardRagePoints(level, dmg, weaponSpeedHitFactor, true, pct, false)
	if pts == 0 {
		return 0, false
	}
	maximum := motion.MaxPowers[powerRage]
	if maximum == 0 {
		return 0, false
	}
	next := motion.Powers[powerRage] + pts
	if next < motion.Powers[powerRage] || next > maximum {
		next = maximum
	}
	if next == motion.Powers[powerRage] {
		return next, false
	}
	motion.Powers[powerRage] = next
	return next, true
}

// shareDamageEntry is one live SPELL_AURA_SHARE_DAMAGE_PCT effect on a damage
// victim: the aura's caster receives the copied damage.
type shareDamageEntry struct {
	casterGUID uint64
	amount     uint32
	schoolMask uint32
	spellID    uint32
}

// collectShareDamageAuras snapshots the victim's live aura-300 effects whose
// misc school mask covers the damage school (Unit::DealDamage, Unit.cpp:766-772).
// The C++ arm copies the aura list before iterating so mid-iteration removals
// are safe; the snapshot plays that role. Entries whose aura is no longer
// applied on the victim (TargetGUID mismatch) are skipped, mirroring the
// IsAppliedOnTarget check.
func (s *session) collectShareDamageAuras(victimGUID uint64, victimIsPlayer bool, key creatureAuraKey, schoolMask uint32) []shareDamageEntry {
	if s == nil || s.server == nil || schoolMask == 0 {
		return nil
	}
	var out []shareDamageEntry
	accept := func(aura *activeAura) {
		if aura == nil || aura.Stopped || aura.AuraType != spellAuraShareDamagePct {
			return
		}
		if aura.TargetGUID != 0 && aura.TargetGUID != victimGUID {
			return
		}
		if uint32(aura.MiscValue)&schoolMask == 0 {
			return
		}
		if aura.CasterGUID == 0 {
			return
		}
		out = append(out, shareDamageEntry{casterGUID: aura.CasterGUID, amount: aura.Amount, schoolMask: aura.SchoolMask, spellID: aura.SpellID})
	}
	if victimIsPlayer {
		ts := s.server.findSessionByGUID(victimGUID)
		if ts == nil || ts.player == nil {
			return nil
		}
		ts.castMu.Lock()
		for _, aura := range ts.activeAuras {
			accept(aura)
		}
		ts.castMu.Unlock()
		return out
	}
	s.server.auraMu.Lock()
	for _, aura := range s.server.activeCreatureAuras[key] {
		accept(aura)
	}
	s.server.auraMu.Unlock()
	return out
}

// splitShareDamagePct mirrors Unit::DealDamage's SPELL_AURA_SHARE_DAMAGE_PCT arm
// (Unit.cpp:766-788): for each aura-300 on the victim covering the damage school,
// CalculatePct(damage, amount) is dealt to the aura's caster as NODAMAGE — no aura
// interrupts, no procs, no rage-dealt, no pushback, no threat from the split itself
// (threat still accrues on the shared hit like any DealDamage), and no recursive
// split: the C++ split leg is gated on damagetype != NODAMAGE.
func (s *session) splitShareDamagePct(ctx context.Context, victimGUID uint64, victimIsPlayer bool, key creatureAuraKey, attackerGUID uint64, damage uint32, schoolMask uint32) {
	if damage == 0 || s == nil || s.server == nil {
		return
	}
	for _, e := range s.collectShareDamageAuras(victimGUID, victimIsPlayer, key, schoolMask) {
		share := uint32(uint64(damage) * uint64(e.amount) / 100)
		if share == 0 {
			continue
		}
		if ts := s.server.findSessionByGUID(e.casterGUID); ts != nil && ts.player != nil {
			s.applySharedDamageToPlayer(ctx, e.casterGUID, attackerGUID, share)
			continue
		}
		ckey := creatureAuraKey{Map: key.Map, InstanceID: key.InstanceID, GUID: e.casterGUID}
		if victimIsPlayer && s.player != nil {
			ckey = creatureAuraKeyForPlayer(*s.player, e.casterGUID)
		}
		s.applySharedDamageToCreature(ctx, ckey, attackerGUID, share, e.spellID, e.schoolMask)
	}
}

// applySharedDamageToPlayer applies one NODAMAGE shared hit to a player
// (Unit::DealDamage with damagetype NODAMAGE, Unit.cpp:700-973): god-cheat,
// duel-defeat, achievement, kill, and the rage-received legs run; aura
// interrupts, procs, pushback, and the rage-dealt leg do not.
func (s *session) applySharedDamageToPlayer(ctx context.Context, victimGUID, attackerGUID uint64, share uint32) {
	if s == nil || s.server == nil || share == 0 {
		return
	}
	ts := s.server.findSessionByGUID(victimGUID)
	if ts == nil || ts.player == nil {
		return
	}
	share = ts.negateGodModeDamage(share)
	if share == 0 {
		return
	}
	health := ts.player.Health
	// Duel defeat (Unit.cpp:825-853, 957-973): the recursive NODAMAGE split is
	// a full DealDamage with the original attacker — the duel leg runs with
	// the attacker's GetControllingPlayer (Unit.cpp:5996). A lethal blow from
	// anyone but the duel opponent is not consumed: the kill path below
	// interrupts the duel (Unit::Kill, Unit.cpp:11363-11368).
	if duelDefeatOnDamage(ts, ts.controllingPlayerGUID(attackerGUID), share, health) {
		ts.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, health-1)
		return
	}
	if health > 0 && share+1 >= health {
		ts.player.Health = 0
		ts.sendPlayerUpdate()
		ts.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, health)
		var killer *session
		if as := s.server.findSessionByGUID(attackerGUID); as != nil {
			killer = as
		}
		// Unit::Kill player-victim branch arm (Unit.cpp:11359-11361):
		// a creature attacker takes KilledUnit on the victim — the
		// Eluna TargetDied twin, the KilledByCreature player hook, and
		// the SmartAI KILL event (pet double dispatch included); the
		// KILLED_BY_CREATURE criteria (Unit.cpp:11461) lands ahead of
		// the kill like the melee/spell sites.
		var killerMotion *creatureMotion
		if killer == nil {
			if km := s.server.findCreatureMotion(ts.player.Map, ts.player.InstanceID, attackerGUID); km != nil {
				killerMotion = km
				ts.updateAchievementCriteria(criteriaTypeKilledByCreature, uint32((km.GUID>>24)&0xFFFFFF), 1)
				// A pet/charmed attacker resolves to its
				// charmer/owner session as the reward player
				// (Unit.cpp:11164); a wild creature resolves nil
				// and the death is not a PvP death
				// (Unit.cpp:11343).
				killer = s.server.charmerOrOwnerSession(km)
			}
		}
		ts.killPlayer(ctx, killer, killer != nil, true)
		if killerMotion != nil {
			s.server.fireCreatureTargetDied(ctx, killerMotion, ts.luaPlayer())
			s.server.fireKilledByCreatureHook(ctx, killerMotion, ts)
			s.server.smartKilledUnitPlayerVictim(ctx, killerMotion, ts.playerGUID)
		}
		return
	}
	ts.player.Health -= share
	ts.updateAchievementCriteria(criteriaTypeTotalDamageReceived, 0, share)
	ts.setAchievementCriteria(criteriaTypeHighestHitReceived, 0, share)
	if as := s.server.findSessionByGUID(attackerGUID); as != nil {
		as.updateAchievementCriteria(criteriaTypeDamageDone, 0, min(share, health))
		as.setAchievementCriteria(criteriaTypeHighestHitDealt, 0, share)
	}
	// Rage from damage received runs on NODAMAGE hits (Unit.cpp:915-924 is not
	// damagetype-gated), gated on attacker != victim (:919).
	if attackerGUID != victimGUID {
		ts.grantRageFromDamageTaken(ctx, share)
	}
	// Unit::DealDamage (Unit.cpp:906-913, 925-931): the recursive NODAMAGE
	// split is a full DealDamage — HIT TAKEN on the player victim, HIT DONE
	// on the attacker when it is a player (findSessionByGUID only resolves
	// player sessions).
	ts.rollDurabilityLossOnHit(ctx, share)
	if as := s.server.findSessionByGUID(attackerGUID); as != nil {
		as.rollDurabilityLossOnHit(ctx, share)
	}
	ts.sendPlayerUpdate()
}

// applySharedDamageToCreature applies one NODAMAGE shared hit to a creature
// (e.g. boss Soul Link 38007 shared onto the inner demon): tap, threat, and
// the kill/health legs run; aura interrupts, procs, and the split do not.
// SetLastDamagedTime has no Go bridge (kill.go), matching the main paths.
func (s *session) applySharedDamageToCreature(ctx context.Context, key creatureAuraKey, attackerGUID uint64, share uint32, spellID uint32, schoolMask uint32) {
	if s == nil || s.server == nil || share == 0 {
		return
	}
	s.server.motionMu.Lock()
	motion := s.server.findCreatureMotionLocked(key.Map, key.InstanceID, key.GUID)
	if motion == nil || motion.Health == 0 {
		s.server.motionMu.Unlock()
		return
	}
	// Unit::DealDamage tap block (Unit.cpp:872-876) is not damagetype-gated.
	// The tap attribution resolves the C++ SetLootRecipient /
	// LowerPlayerDamageReq gates (Creature.cpp:1342-1347, Unit.cpp:873-876):
	// a wild-creature attacker taps nothing and leaves the damage
	// requirement standing; a pet/player-controlled attacker taps for its
	// controlling player.
	attackerMotion := s.server.findCreatureMotionLocked(key.Map, key.InstanceID, attackerGUID)
	attackerSess := s.server.findSessionByGUID(attackerGUID)
	tapPlayer, tapGroup, counts := s.server.tapAttackerAttribution(attackerGUID, attackerSess, attackerMotion)
	s.server.recordCreatureTap(motion, tapPlayer, tapGroup, share, motion.Health, counts)
	if motion.ThreatMgr == nil {
		motion.ThreatMgr = NewThreatManager(motion)
	}
	// Unit::DealDamage (Unit.cpp:906) calls AddThreat with the default
	// args (ignoreModifiers=false, ignoreRedirects=false): the shared
	// amount folds the aura spell's spell_threat-row pctMod, the
	// attacker's SPELLMOD_THREAT mods and school multipliers
	// (CalculateModifiedThreat, ThreatManager.cpp:606-659) and the
	// attacker's redirect registry applies on top — the raw share
	// skipped both. The step-1 gate runs on the aura spell
	// (ThreatManager.cpp:311-317); a gated split neither adds threat
	// nor engages ("threat implies combat", :366-368).
	foldSess := s
	if attackerSess != nil {
		foldSess = attackerSess
	}
	wasInCombat := motion.InCombat
	threat, step1Gate := foldSess.damageThreatAmountWithModOwner(ctx, spellID, schoolMask, float32(share), wasInCombat, attackerSess, attackerMotion)
	if !step1Gate {
		motion.InCombat = true
		if threat > 0 && attackerSess != nil {
			threat, _, _ = attackerSess.splitThreatRedirects(motion, threat)
		}
		s.server.creatureAddThreat(motion, attackerGUID, threat, false, attackerSess, attackerMotion)
		// Creature::AtEngage (Creature.cpp:3435-3436, 3446-3447): a fresh
		// share-damage engage dismounts and re-homes — the NODAMAGE split
		// is a full DealDamage (Unit.cpp:766-788 -> :906 AddThreat ->
		// JustStartedThreateningMe -> EngagementStart).
		if !wasInCombat {
			atEngageDismount(motion)
			atEngageSetHomePosition(motion)
		}
	}
	killed := share >= motion.Health
	var rageNext uint32
	rageChanged := false
	if killed {
		motion.Health = 0
		motion.DynamicFlags |= unitDynFlagLootable
		motion.InCombat = false
		motion.TargetGUID = 0
		motion.Moving = false
		motion.ThreatMgr.ClearThreat()
	} else {
		motion.Health -= share
		// Unit::DealDamage (Unit.cpp:915-924): rage from damage
		// received runs on the NODAMAGE share hit, gated on
		// attacker != victim (:919).
		if attackerGUID != motion.GUID {
			rageNext, rageChanged = s.server.addCreatureRageLocked(motion, motion.Level, share)
		}
	}
	mapID, instanceID, guid := motion.Map, motion.InstanceID, motion.GUID
	x, y, z := motion.X, motion.Y, motion.Z
	newHealth := motion.Health
	s.server.motionMu.Unlock()
	// Unit::DealDamage (Unit.cpp:925-931): the recursive NODAMAGE split is a
	// full DealDamage — HIT DONE rolls for the attacker when it is a player
	// (findSessionByGUID only resolves player sessions).
	if as := s.server.findSessionByGUID(attackerGUID); as != nil {
		as.rollDurabilityLossOnHit(ctx, share)
	}
	if killed {
		s.server.stopCreatureMotionInInstance(mapID, instanceID, guid, x, y, z)
		s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, map[int]uint32{
			unitFieldHealth:       0,
			unitFieldDynamicFlags: unitDynFlagLootable,
		})
		s.server.broadcastThreatClearInInstance(mapID, instanceID, x, y, z, guid, motion.PhaseMask)
		// Unit::Kill creature-victim branch arm (Unit.cpp:11385-11387):
		// the share damage keeps the original attacker, so a creature
		// attacker takes KilledUnit on the victim and the DEATH invoker
		// is the attacker — not the session fallback. A player attacker
		// resolves to no motion and keeps the nil-killer convention.
		var killerMotion *creatureMotion
		if km := s.server.findCreatureMotion(mapID, instanceID, attackerGUID); km != nil {
			killerMotion = km
		}
		s.onCreatureKilled(ctx, combatTarget{GUID: guid, Map: mapID, InstanceID: instanceID}, killerMotion)
		// Eluna PLAYER_EVENT_ON_KILL_CREATURE (7): Unit::Kill tail
		// (Unit.cpp:11466-11480) — the shared damage keeps the original
		// attacker (Unit.cpp:766-788); fires only for a direct player
		// attacker (findSessionByGUID resolves players only, so pet/
		// creature attackers correctly fire nothing).
		if as := s.server.findSessionByGUID(attackerGUID); as != nil {
			if victim := s.server.findCreatureMotion(mapID, instanceID, guid); victim != nil {
				s.server.fireCreatureKillHook(ctx, as, victim)
			}
		}
		return
	}
	updates := map[int]uint32{unitFieldHealth: newHealth}
	if rageChanged {
		updates[unitFieldPower1+powerRage] = rageNext
	}
	s.server.broadcastCreatureValuesUpdateInInstance(mapID, instanceID, guid, updates)
}
