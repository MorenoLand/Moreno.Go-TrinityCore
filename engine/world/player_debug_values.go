package world

// outDebugValues mirrors Player::outDebugValues (Player.cpp:20488-20502):
// the twelve TC_LOG_DEBUG lines under the entities.unit debug gate, dumping
// the player's derived values at load and at save. Go has no per-category
// ShouldLog gate; the slog debug level is the equivalent — Logger.Debug is a
// no-op unless debug logging is enabled.
func (s *session) outDebugValues(state *playerState) {
	if s == nil || state == nil {
		return
	}
	s.debug("HP is: MP is:", "hp", state.MaxHealth, "mp", state.MaxPowers[0])
	s.debug("AGILITY is: STRENGTH is:", "agility", state.Stats[1], "strength", state.Stats[0])
	s.debug("INTELLECT is: SPIRIT is:", "intellect", state.Stats[3], "spirit", state.Stats[4])
	s.debug("STAMINA is:", "stamina", state.Stats[2])
	s.debug("Armor is: Block is:", "armor", state.Armor, "block", state.BlockPercentage)
	s.debug("HolyRes is: FireRes is:", "holy", state.Resistances[1], "fire", state.Resistances[2])
	s.debug("NatureRes is: FrostRes is:", "nature", state.Resistances[3], "frost", state.Resistances[4])
	s.debug("ShadowRes is: ArcaneRes is:", "shadow", state.Resistances[5], "arcane", state.Resistances[6])
	s.debug("MIN_DAMAGE is: MAX_DAMAGE is:", "minDamage", state.MinDamage, "maxDamage", state.MaxDamage)
	s.debug("MIN_OFFHAND_DAMAGE is: MAX_OFFHAND_DAMAGE is:", "minOffhandDamage", state.MinOffhandDamage, "maxOffhandDamage", state.MaxOffhandDamage)
	s.debug("MIN_RANGED_DAMAGE is: MAX_RANGED_DAMAGE is:", "minRangedDamage", state.MinRangedDamage, "maxRangedDamage", state.MaxRangedDamage)
	s.debug("ATTACK_TIME is: RANGE_ATTACK_TIME is:", "attackTime", state.AttackTime, "rangedAttackTime", state.RangedAttackTime)
}
