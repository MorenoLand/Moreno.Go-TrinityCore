package world

import (
	"context"
	"math"
)

// honorAtLevelFloat is Trinity::Honor::hk_honor_at_level_f (Formulas.h:34-39); every step stays float32, float64 rounds some products across an integer.
func honorAtLevelFloat(level uint32, multiplier float32) float32 {
	return float32(float32(multiplier*float32(level)) * 1.55)
}

// honorAtLevel is Trinity::Honor::hk_honor_at_level (Formulas.h:41-44).
func honorAtLevel(level uint32, multiplier float32) uint32 {
	return uint32(math.Ceil(float64(honorAtLevelFloat(level, multiplier))))
}

// honorableKillHonor is the level-scaled honor of one kill (Player.cpp:6936,6976).
func honorableKillHonor(killerLevel, killerGray, victimLevel uint8) float32 {
	scaled := float32(honorAtLevelFloat(uint32(killerLevel), 1) * float32(victimLevel-killerGray))
	return float32(math.Ceil(float64(float32(scaled / float32(killerLevel-killerGray)))))
}

// foldKillHonor is the victim tail of Player::RewardHonor (Player.cpp:6989-7000): group split, honor-gain aura, world rate, truncation.
func (s *session) foldKillHonor(honor float32, groupCount uint32) int32 {
	if groupCount > 1 {
		honor = float32(honor / float32(groupCount))
	}
	honor += float32(float32(honor*float32(s.maxPositiveAuraModifier(spellAuraModHonorGainPct))) / 100)
	return int32(float32(honor * float32(s.honorRate())))
}

// killContentBaseXP is the nBaseExp of BaseGain (Formulas.h:123-139) for GetContentLevelsForMapAndZone at the victim's position.
func (s *Server) killContentBaseXP(mapID uint32, x, y, z float32) uint32 {
	if mapID == 530 || mapID == 571 {
		zoneID, _ := s.zoneAndAreaID(mapID, x, y, z, 0)
		mapID = s.virtualMapForMapAndZone(mapID, zoneID)
	}
	if mapID < 2 || s.Data == nil {
		return 45
	}
	if entry, found, err := s.Data.Map(mapID); err == nil && found {
		switch entry.ExpansionID {
		case 1:
			return 235
		case 2:
			return 580
		}
	}
	return 45
}

// rewardBattlegroundKillXP is Battleground::RewardXPAtKill (Battleground.cpp:1795-1799) into KillRewarder with isBattleGround true: experience only, no group-size rate.
func (s *session) rewardBattlegroundKillXP(ctx context.Context, victim *session) {
	if s == nil || s.server == nil || s.player == nil || victim == nil || victim.player == nil || s == victim || !s.server.Config.BattlegroundGiveXPForKills {
		return
	}
	mobLevel := uint32(victim.player.Level)
	target := combatTarget{GUID: victim.playerGUID, Map: victim.player.Map, InstanceID: victim.player.InstanceID, X: victim.player.X, Y: victim.player.Y, Z: victim.player.Z, CombatReach: victim.player.CombatReach}
	gain := func(level uint32) uint32 {
		base := s.server.killXPGain(level, mobLevel, s.server.killContentBaseXP(target.Map, target.X, target.Y, target.Z))
		return uint32(float32(base) * float32(s.server.Config.XPRateBattlegroundKill))
	}
	grant := func(member *session, xp uint32, grouped bool) {
		xp = member.applyNpcBotXPReduction(uint32(float32(xp) * member.experienceAuraMultiplier()))
		member.grantXPWithVictimGroup(ctx, xp, target.GUID, grouped)
	}
	group := s.server.getGroup(s.groupID)
	if group == nil {
		grant(s, gain(uint32(s.player.Level)), false)
		return
	}
	s.server.groupsMu.RLock()
	members := append([]groupMember(nil), group.Members...)
	s.server.groupsMu.RUnlock()
	var recipients []*session
	var sumLevel, maxLevel, maxNonGrayLevel uint32
	for _, member := range members {
		sess := s.server.findSessionByGUID(member.GUID)
		if sess == nil || sess.player == nil || (sess != s && (sess.isDeadOrGhost() || !s.server.atGroupKillRewardDistance(sess, target, false, target.InstanceID))) {
			continue
		}
		level := uint32(sess.player.Level)
		recipients = append(recipients, sess)
		sumLevel += level
		maxLevel = max(maxLevel, level)
		if mobLevel > grayLevel(level) {
			maxNonGrayLevel = max(maxNonGrayLevel, level)
		}
	}
	if maxNonGrayLevel == 0 {
		return
	}
	base := gain(maxNonGrayLevel)
	for _, member := range recipients {
		if !member.isDeadOrGhost() {
			grant(member, ResolveGroupXPShare(base, uint32(member.player.Level), sumLevel, maxLevel, maxNonGrayLevel, 1), true)
		}
	}
}
