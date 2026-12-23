package world

import (
	"math"
	"time"
)

// octRegenHPPerSpiritFormula mirrors the formula of Player::OCTRegenHPPerSpirit
// (Player.cpp:5562-5574): baseSpirit = min(spirit, 50), moreSpirit = spirit -
// baseSpirit, regen = baseSpirit*baseRatio + moreSpirit*moreRatio. The DBC
// lookups ((class-1)*GT_MAX_LEVEL + level-1 of GtOCTRegenHP and
// GtRegenHPPerSpt) are done by the Server method below.
func octRegenHPPerSpiritFormula(spirit float64, baseRatio, moreRatio float32) float64 {
	baseSpirit := spirit
	if baseSpirit > 50 {
		baseSpirit = 50
	}
	moreSpirit := spirit - baseSpirit
	return baseSpirit*float64(baseRatio) + moreSpirit*float64(moreRatio)
}

// octRegenHPPerSpirit mirrors Player::OCTRegenHPPerSpirit (Player.cpp:5549-5574).
// Missing DBC entries (or the store) yield 0.0, as in C++.
func (s *Server) octRegenHPPerSpirit(classID, level uint32, spirit float64) float64 {
	if s == nil || s.Data == nil {
		return 0
	}
	baseRatio, okBase, _ := s.Data.GtOCTRegenHP(classID, level)
	moreRatio, okMore, _ := s.Data.GtRegenHPPerSpt(classID, level)
	if !okBase || !okMore {
		return 0
	}
	return octRegenHPPerSpiritFormula(spirit, baseRatio, moreRatio)
}

// octRegenMPPerSpt mirrors Player::OCTRegenMPPerSpirit (Player.cpp:5576-5594):
// regen = spirit * GtRegenMPPerSpt[(class-1)*GT_MAX_LEVEL + level-1]. The
// GtOCTRegenMP line is commented out in C++, so it stays unmodeled here too.
// Missing entries (or the store) yield 0.0, as in C++.
func (s *Server) octRegenMPPerSpt(classID, level uint32, spirit float64) float64 {
	if s == nil || s.Data == nil {
		return 0
	}
	moreRatio, ok, _ := s.Data.GtRegenMPPerSpt(classID, level)
	if !ok {
		return 0
	}
	return spirit * float64(moreRatio)
}

// octRegenLowLevelMultiplier is the level<15 multiplier on the health and mana
// rates (Player.cpp:2135-2136, 2239-2240): 2.066 - level*0.066.
func octRegenLowLevelMultiplier(level uint8) float64 {
	if level < 15 {
		return 2.066 - float64(level)*0.066
	}
	return 1
}

// regeneratePower mirrors Player::Regenerate (Player.cpp:2114-2229) for one 2s
// tick, carrying fractions between ticks; it reports whether the power changed.
func (s *session) regeneratePower(power int, inCombat bool, now time.Time) bool {
	p, c := s.player, &s.server.Config
	maximum := s.effectiveMaxPower(power)
	if maximum == 0 || s.hasAuraTypeWithAmount(spellAuraPreventRegeneratePower, int32(power)) {
		return false
	}
	add := 0.0
	switch power {
	case 0:
		// UNIT_FIELD_POWER_REGEN_FLAT_MODIFIER and its interrupted form (StatSystem.cpp:912-935).
		spiritMult, mp5, interruptPct := s.auraManaRegenTerms()
		spirit := math.Sqrt(float64(p.Stats[3])) * s.server.octRegenMPPerSpt(uint32(p.Class), uint32(p.Level), float64(p.Stats[4])) * float64(spiritMult)
		if now.Sub(s.lastCastTime) < 5*time.Second {
			spirit *= float64(interruptPct) / 100
		}
		add = (float64(mp5) + float64(p.ItemManaRegenBonus)/5 + spirit) * c.RateMana * octRegenLowLevelMultiplier(p.Level) * 2
	case powerRage:
		if !inCombat && !s.hasAuraType(spellAuraInterruptRegen) {
			add = -20 * c.RateRageLoss
		}
	case 3:
		add = 20 * c.RateEnergy
	case powerRunicPower:
		if !inCombat && !s.hasAuraType(spellAuraInterruptRegen) {
			add = -30 * c.RateRunicPowerLoss
		}
	}
	if power != 0 {
		flat, mult := s.auraPowerRegenTerms(power)
		add *= float64(mult)
		// Butchery requires combat.
		if power != powerRunicPower || inCombat {
			add += float64(int64(flat) * 2000 / 5000)
		}
	}
	current := p.Powers[power]
	if add == 0 || add < 0 && current == 0 || add > 0 && current >= maximum {
		return false
	}
	add += s.powerFraction[power]
	whole := uint32(math.Abs(add))
	next := current
	switch {
	case add < 0 && current > whole:
		next, s.powerFraction[power] = current-whole, add+float64(whole)
	case add < 0:
		next, s.powerFraction[power] = 0, 0
	case uint64(current)+uint64(whole) > uint64(maximum):
		next, s.powerFraction[power] = maximum, 0
	default:
		next, s.powerFraction[power] = current+whole, add-float64(whole)
	}
	p.Powers[power] = next
	return next != current
}

// sendFoodEmoteVisual ports the food-emote arm of Player::RegenerateAll
// (Player.cpp:2086-2111): a live SPELL_AURA_MOD_REGEN (84) aura whose
// spell carries AURA_INTERRUPT_FLAG_NOT_SEATED plays the food visual
// (406), else a live SPELL_AURA_MOD_POWER_REGEN (85) one plays the
// drink visual (438); food wins when both are live. The visual is the
// Unit::SendPlaySpellVisual twin (buildPlaySpellVisualPacket), sent to
// self plus the visible set like the trainer leg.
func (s *session) sendFoodEmoteVisual() {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	food, drink := false, false
	for _, aura := range s.loadedAuras() {
		if aura == nil || aura.Stopped || aura.AuraInterruptFlags&auraInterruptFlagNotSeated == 0 {
			continue
		}
		switch aura.AuraType {
		case spellAuraModRegen:
			food = true
		case spellAuraModPowerRegen:
			drink = true
		}
	}
	if !food && !drink {
		return
	}
	kit := spellVisualKitDrink
	if food {
		kit = spellVisualKitFood
	}
	s.server.sendPlaySpellVisual(s.playerGUID, kit)
}
