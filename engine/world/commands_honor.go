package world

import (
	"context"
	"strings"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// This file ports AddSC_honor_commandscript (cs_honor.cpp, whole 121-line file
// is 1 column-0 `class` def: 1 x `: public CommandScript` "honor_commandscript").
// Sole-source verified: the class is referenced only by cs_honor.cpp and
// cs_script_loader.cpp (decl 37 / call 82 - NINETEENTH of 39 groups; call
// order re-verified: guild(81) -> honor(82)). The Trinity "add" table's ""
// entry merges into the parent node (ChatCommand.cpp LoadCommandsIntoMap:53),
// so `honor add <amount>` invokes the add node directly while `honor add kill`
// descends to the kill child.

// honorAuraInactiveID is SPELL_AURA_PLAYER_INACTIVE (Battleground.h:139), the
// "Inactive" aura that blocks honor gains (Player::RewardHonor).
const honorAuraInactiveID = 43681

// spellAuraModHonorGainPct mirrors SPELL_AURA_MOD_HONOR_GAIN_PCT
// (SpellAuraDefines.h:361), the non-stacking honor-gain aura modifier.
const spellAuraModHonorGainPct = 281

// spellAuraNoPVPCredit mirrors SPELL_AURA_NO_PVP_CREDIT
// (SpellAuraDefines.h:239).
const spellAuraNoPVPCredit = 159

// handleCmdHonor mirrors the honor command table (cs_honor.cpp:46-59):
//
//	honor add <amount>  -> HandleHonorAddCommand   (RBAC_PERM_COMMAND_HONOR_ADD, 409)
//	honor add kill      -> HandleHonorAddKillCommand (RBAC_PERM_COMMAND_HONOR_ADD_KILL, 410)
//	honor update        -> HandleHonorUpdateCommand (RBAC_PERM_COMMAND_HONOR_UPDATE, 411)
//
// Trinity checks permission only on the invoker (leaf) node
// (ChatCommand.cpp:487), so each arm gates exactly its own C++ permission.
// R13: denial returns false silently; missing/trailing args return false
// silently; message legs return true (C++ returns false with
// SetSentErrorMessage, which suppresses the help listing). R13 parse sweep
// (tick 358): an unparseable non-empty amount token is a framework
// LANG_CMDPARSER_* error leg — message + true, not silent false.
func (s *session) handleCmdHonor(ctx context.Context, args []string) bool {
	if len(args) == 0 {
		return false
	}
	if s.player == nil {
		s.sendSysMessage("You must be in game to use that command.")
		return true
	}
	deny := func(perm uint32) bool {
		return !s.commandAllowed(ctx, perm)
	}
	sub := strings.ToLower(args[0])
	switch {
	case strings.HasPrefix("add", sub):
		// The Trinity parser prefix-matches command names at every nesting
		// level; the "kill" child wins over the "" (bare-amount) arm exactly
		// like the C++ table order kill-then-"" (cs_honor.cpp:48-51).
		// HandleHonorAddKillCommand takes no arguments, so trailing tokens
		// fail the whole-string-consumed rule (ChatCommand.h:112).
		if len(args) > 1 && strings.HasPrefix("kill", strings.ToLower(args[1])) {
			if len(args) != 2 {
				return false
			}
			if deny(permissionCommandHonorAddKill) {
				return false
			}
			return s.handleHonorAddKill(ctx)
		}
		if deny(permissionCommandHonorAdd) {
			return false
		}
		return s.handleHonorAdd(ctx, args[1:])
	case strings.HasPrefix("update", sub):
		// HandleHonorUpdateCommand takes no arguments (ChatCommand.h:112).
		if len(args) != 1 {
			return false
		}
		if deny(permissionCommandHonorUpdate) {
			return false
		}
		return s.handleHonorUpdate(ctx)
	default:
		return false
	}
}

// handleHonorAdd mirrors HandleHonorAddCommand (cs_honor.cpp:62): the target
// is the selected online player, else the handler's own player
// (ChatHandler::getSelectedPlayer falls back to self, Chat.cpp:300); an
// unresolvable selection reports LANG_PLAYER_NOT_FOUND (499, "Player not
// found." per the tree convention). HasLowerSecurity prints
// LANG_YOURS_SECURITY_IS_LOW (Chat.cpp:96-99) and returns false with the
// error flag set, so no help listing follows.
func (s *session) handleHonorAdd(ctx context.Context, args []string) bool {
	if len(args) != 1 {
		return false
	}
	// The amount is a framework uint32: StringTo<uint32> base 0
	// (ChatCommandArgs.h:62), so 0x/0b prefixes are accepted. An
	// unparseable non-empty token is a framework parse error
	// (LANG_CMDPARSER_STRING_VALUE_INVALID + SetSentErrorMessage) —
	// message + true under the narrowed tick-345 rule.
	amount, ok := parseCommandUint32(args[0])
	if !ok {
		s.sendSysMessage("Invalid amount.")
		return true
	}
	target := s
	if s.selection != 0 && s.server != nil {
		ts := s.server.playerSessionForGUID(s.selection)
		if ts == nil || ts.player == nil {
			s.sendSysMessage("Player not found.")
			return true
		}
		target = ts
	}
	if target.player == nil {
		s.sendSysMessage("Player not found.")
		return true
	}
	if s.characterTargetLowerSecurity(ctx, characterTarget{online: target}) {
		// ChatHandler::HasLowerSecurity prints LANG_YOURS_SECURITY_IS_LOW
		// and sets the error flag (Chat.cpp:96-99), so the leg reports
		// (message + true), not a silent false.
		s.sendSysMessage("Your security level is too low.")
		return true
	}
	target.rewardHonorPoints(ctx, uint32(amount))
	return true
}

// handleHonorAddKill mirrors HandleHonorAddKillCommand (cs_honor.cpp:79):
// getSelectedUnit returns the selected unit, else the handler's own player
// (Chat.cpp:312, never null for a sessioned handler), and the handler's own
// player earns the kill credit. The creature-victim path has no Go bridge:
// command selections resolve only to online player sessions, so a
// non-player selection reports the gap honestly instead of stubbing.
func (s *session) handleHonorAddKill(ctx context.Context) bool {
	if s.selection == 0 {
		// getSelectedUnit falls back to self (Chat.cpp:312); RewardHonor
		// on self runs the gates below, then returns false silently.
		s.honorSelfKillTail()
		return true
	}
	var victim *session
	if s.server != nil {
		victim = s.server.playerSessionForGUID(s.selection)
	}
	if victim == nil || victim.player == nil {
		s.sendSysMessage("honor add kill on a creature is not supported: selected-unit creature targets have no Go bridge.")
		return true
	}
	if s.characterTargetLowerSecurity(ctx, characterTarget{online: victim}) {
		// ChatHandler::HasLowerSecurity prints LANG_YOURS_SECURITY_IS_LOW
		// and sets the error flag (Chat.cpp:96-99), so the leg reports
		// (message + true), not a silent false.
		s.sendSysMessage("Your security level is too low.")
		return true
	}
	if victim == s {
		s.honorSelfKillTail()
		return true
	}
	s.rewardHonorKill(ctx, victim)
	return true
}

// honorSelfKillTail mirrors the victim==this path of Player::RewardHonor
// (Player.cpp:6865): the arena and Inactive-aura gates return false before
// any field update, then UpdateHonorFields rolls the day, then the honor<=0
// + victim==this leg returns false with no credit.
func (s *session) honorSelfKillTail() {
	if s.inArenaNow() {
		return
	}
	if s.hasAura(honorAuraInactiveID) {
		return
	}
	s.updateHonorFields()
}

// handleHonorUpdate mirrors HandleHonorUpdateCommand (cs_honor.cpp:98).
func (s *session) handleHonorUpdate(ctx context.Context) bool {
	target := s
	if s.selection != 0 && s.server != nil {
		ts := s.server.playerSessionForGUID(s.selection)
		if ts == nil || ts.player == nil {
			s.sendSysMessage("Player not found.")
			return true
		}
		target = ts
	}
	if target.player == nil {
		s.sendSysMessage("Player not found.")
		return true
	}
	if s.characterTargetLowerSecurity(ctx, characterTarget{online: target}) {
		// ChatHandler::HasLowerSecurity prints LANG_YOURS_SECURITY_IS_LOW
		// and sets the error flag (Chat.cpp:96-99), so the leg reports
		// (message + true), not a silent false.
		s.sendSysMessage("Your security level is too low.")
		return true
	}
	target.updateHonorFields()
	target.persistHonorFields(ctx)
	target.sendPlayerUpdate()
	return true
}

// updateHonorFields mirrors Player::UpdateHonorFields (Player.cpp:6830):
// when the calendar day has rolled over since the last update, today's
// contribution and kill counts move into yesterday's fields (or are zeroed
// when the last update is older than yesterday).
func (s *session) updateHonorFields() {
	if s.player == nil {
		return
	}
	now := time.Now().Unix()
	today := now / 86400 * 86400
	// Player::LoadFromDB (Player.cpp:17905-17908) sets m_lastHonorUpdateTime
	// to the logout time (0 for a never-logged-out row), so UpdateHonorFields
	// runs its else arm (yesterday 0, kills 0) instead of skipping the roll.
	if s.player.LastHonorUpdateTime < today {
		if s.player.LastHonorUpdateTime >= today-86400 {
			s.player.YesterdayHonorPoints = s.player.TodayHonorPoints
			s.player.TodayHonorPoints = 0
			s.player.YesterdayKills = s.player.TodayKills
			s.player.TodayKills = 0
		} else {
			s.player.YesterdayHonorPoints = 0
			s.player.TodayKills = 0
			s.player.YesterdayKills = 0
		}
	}
	s.player.LastHonorUpdateTime = now
}

// rewardHonorPoints mirrors the victim==nullptr, explicit-honor path of
// Player::RewardHonor (Player.cpp:6865) used by HandleHonorAddCommand:
// RewardHonor(nullptr, 1, amount). The InArena arm is enforced via
// inArenaNow (quest_reward_grant.go): a null victim in an arena returns
// false before UpdateHonorFields runs.
func (t *session) rewardHonorPoints(ctx context.Context, amount uint32) {
	if t.player == nil {
		return
	}
	if t.inArenaNow() {
		return
	}
	if t.hasAura(honorAuraInactiveID) {
		return
	}
	t.updateHonorFields()
	// Player::RewardHonor (Player.cpp:6906-6910): honor_f <= 0 with a null
	// victim returns false after UpdateHonorFields has run — no
	// SMSG_PVP_CREDIT, no points, no today contribution. A positive amount
	// that the world rate zeroes still sends the packet (the check runs
	// before the rate fold), so only the pre-rate amount gates here.
	if amount == 0 {
		return
	}
	honor := int32(float32(amount) * float32(t.honorRate()))
	t.grantHonor(ctx, honor, 0, 0)
}

// rewardHonorKill mirrors the victim path of Player::RewardHonor
// (Player.cpp:6865) used by HandleHonorAddKillCommand:
// GetSession()->GetPlayer()->RewardHonor(target, 1). Only the player-victim
// branch is ported; creature victims have no command-target bridge (see
// handleHonorAddKill). The InArena arm is enforced via inArenaNow: an arena
// kill grants nothing (same-BG-team returns false, different-team returns
// true only to enable on-kill spell procs, which this void tail does not
// plumb), and the UpdateHonorFields roll does not run either.
func (s *session) rewardHonorKill(ctx context.Context, victim *session) {
	if s.player == nil || victim == nil || victim.player == nil || victim == s {
		return
	}
	if s.inArenaNow() {
		return
	}
	if s.hasAura(honorAuraInactiveID) {
		return
	}
	s.updateHonorFields()
	if victim.hasAuraType(spellAuraNoPVPCredit) {
		return
	}
	if effectiveTeamFor(s.player) == effectiveTeamFor(victim.player) && s.server.Config.GameType != 16 {
		return // same team, not an FFA-PvP realm (World::IsFFAPvPRealm = GameType 16); Player::GetTeam() honors a SetFactionForRace override
	}
	killerLevel := s.player.Level
	killerGrey := uint8(grayLevel(uint32(killerLevel)))
	victimLevel := victim.player.Level
	if victimLevel <= killerGrey {
		return
	}
	// Victim title -> HK rank message (Player.cpp:6921-6934).
	var victimGUID uint64
	var victimRank uint32
	switch title := victim.player.ChosenTitle; {
	case title == 0:
		victimGUID = 0
	case title < 15:
		victimGUID = victim.playerGUID
		victimRank = title + 4
	case title < 29:
		victimGUID = victim.playerGUID
		victimRank = title - 14 + 4
	default:
		victimGUID = 0
	}
	honorF := honorableKillHonor(killerLevel, killerGrey, victimLevel)
	// ApplyModUInt32Value(PLAYER_FIELD_KILLS, 1, true) (Player.cpp:6939)
	// increments the whole packed field, so today's half carries into
	// yesterday's at 65536 rather than saturating.
	s.player.TodayKills++
	if s.player.TodayKills == 0 {
		s.player.YesterdayKills++
	}
	s.player.TotalKills++
	// UpdateAchievementCriteria chain (Player.cpp:6940-6945). EARN_HONORABLE_KILL
	// is PROGRESS_SET to the lifetime kill field (AchievementMgr.cpp:1039),
	// not an accumulate; HONORABLE_KILL_AT_AREA is keyed by area id
	// (GetAreaId, Player.cpp:6945), not zone id.
	s.updateAchievementCriteriaWithTarget(criteriaTypeHonorableKill, 0, 1, victim)
	s.setAchievementCriteria(criteriaTypeEarnHonorableKill, 0, s.player.TotalKills)
	if s.areaID > 0 {
		s.updateAchievementCriteriaWithTarget(criteriaTypeHKAtArea, s.areaID, 1, victim)
	}
	s.updateAchievementCriteria(criteriaTypeHKClass, uint32(victim.player.Class), 1)
	s.updateAchievementCriteria(criteriaTypeHKRace, uint32(victim.player.Race), 1)
	s.updateAchievementCriteriaWithTarget(criteriaTypeSpecialPvPKill, 0, 1, victim)
	// Non-stacking honor-gain aura modifier (Player.cpp:6983) then the world
	// honor rate (Player.cpp:6986).
	s.grantHonor(ctx, s.foldKillHonor(honorF, 1), victimGUID, victimRank)
}

// grantHonor is the shared tail of Player::RewardHonor (Player.cpp:6988-7022):
// the SMSG_PVP_CREDIT packet, ModifyHonorPoints, today's contribution, and
// the battleground score update. The token branch is grantPvPToken; the battleground score bridge
// (Battleground::UpdatePlayerScore SCORE_BONUS_HONOR) is wired below via
// addBGScore for non-arena BG instances.
func (t *session) grantHonor(ctx context.Context, honor int32, victimGUID uint64, victimRank uint32) {
	t.sendPVPCredit(honor, victimGUID, victimRank)
	newValue := int64(t.player.TotalHonorPoints) + int64(honor)
	if newValue < 0 {
		newValue = 0
	}
	maxPoints := int64(75000) // CONFIG_MAX_HONOR_POINTS default (World.cpp:921)
	if t.server != nil {
		maxPoints = int64(t.server.Config.MaxHonorPoints)
	}
	if newValue > maxPoints {
		newValue = maxPoints
	}
	t.player.TotalHonorPoints = uint32(newValue) // Player::ModifyHonorPoints (Player.cpp:7069) + SetHonorPoints cap (Player.cpp:7061)
	if honor > 0 && t.player.TotalHonorPoints > 0 {
		t.addKnownCurrency(t.player, itemHonorPointsID)
	}
	// ApplyModUInt32Value(PLAYER_FIELD_TODAY_CONTRIBUTION, honor, true)
	// (Player.cpp:7016, Object.cpp:772-779): a negative honor subtracts,
	// clamping the field at 0.
	if today := int64(t.player.TodayHonorPoints) + int64(honor); today > 0 {
		t.player.TodayHonorPoints = uint32(today)
	} else {
		t.player.TodayHonorPoints = 0
	}
	// Player::RewardHonor (Player.cpp:7018-7022): honor granted while in a
	// battleground also credits SCORE_BONUS_HONOR, with doAddHonor=false so
	// the UpdatePlayerScore arm cannot loop back into RewardHonor. The
	// addBGScore gates (InstanceID != 0, non-arena map) carry the
	// InBattleground condition and the arena table's exclusion; the value
	// is the granted honor, not the capped points delta, matching C++.
	if honor > 0 {
		t.server.addBGScore(t, func(score *bgPlayerScore) { score.BonusHonor += uint32(honor) })
	}
	t.persistHonorFields(ctx)
	t.sendPlayerUpdate()
}

// grantPvPToken is the token branch of Player::RewardHonor for a player victim (Player.cpp:7024-7045).
func (t *session) grantPvPToken(ctx context.Context) {
	c := &t.server.Config
	if !c.PvPTokenEnable {
		return
	}
	inBattleground, freeForAll := isBattlegroundMap(t.player.Map) || t.inArenaNow(), t.player.PVPFlags&pvpFlagFFA != 0
	if c.PvPTokenMapType == 1 && !inBattleground && !freeForAll || c.PvPTokenMapType == 2 && !freeForAll || c.PvPTokenMapType == 3 && !inBattleground {
		return
	}
	if t.addPlayerItem(ctx, c.PvPTokenID, uint32(c.PvPTokenCount)) {
		t.sendSysMessage("You have been awarded a token for slaying another player.")
	}
}

// addPlayerItem is Player::AddItem (Player.cpp:26543-26564).
func (s *session) addPlayerItem(ctx context.Context, entry, count uint32) bool {
	randomPropertyID := s.rollCreatedItemRandomProperty(ctx, entry)
	res, err := s.storeOrStackItemWithRandomProperty(ctx, s.playerGUID, entry, count, randomPropertyID)
	if err != nil || res == nil {
		if count = s.addItemFittingCount(ctx, s.playerGUID, entry, count); count == 0 {
			s.sendSysMessage("You don't have any space in your bags.")
			return false
		}
		if res, err = s.storeOrStackItemWithRandomProperty(ctx, s.playerGUID, entry, count, randomPropertyID); err != nil || res == nil {
			return false
		}
	}
	_ = s.write(uint16(protocol.OpcodeSMSG_ITEM_PUSH_RESULT), buildItemPushResult(s.playerGUID, res.ClientBag, pushResultSlot(res), entry, count, res.InventoryCount, res.IsStack, true, false, true), true)
	_ = s.sendInventoryItems(ctx)
	s.sendPlayerUpdate()
	return true
}

// racialLeaderHonorEligible mirrors the head of the creature-victim arm of
// Player::RewardHonor (Player.cpp:6980-6985): the victim must be a racial
// leader without SPELL_AURA_NO_PVP_CREDIT.
func (s *session) racialLeaderHonorEligible(ctx context.Context, target combatTarget, creatureEntry uint32) bool {
	if s == nil || s.server == nil || creatureEntry == 0 {
		return false
	}
	return s.server.creatureIsRacialLeader(ctx, creatureEntry) &&
		!s.server.creatureHasAuraType(creatureAuraKeyForTarget(target), spellAuraNoPVPCredit)
}

// grantRacialLeaderHonor mirrors the creature-victim arm of Player::RewardHonor
// (Player.cpp:6980-6985) as fired per member by KillRewarder::_RewardHonor
// (KillRewarder.cpp:134-138): 100 base honor, divided by the group count
// (the dead killer counts), folded through the MOD_HONOR_GAIN_PCT aura and
// the world honor rate, announced as HK: Leader (rank 19). Dead members and
// inactive-aura bearers are excluded, like C++ (the IsAlive gate and the
// SPELL_AURA_PLAYER_INACTIVE gate).
func (t *session) grantRacialLeaderHonor(ctx context.Context, victimGUID uint64, groupCount uint32) {
	if t.player == nil || t.isDeadOrGhost() {
		return
	}
	if t.hasAura(honorAuraInactiveID) {
		return
	}
	t.updateHonorFields()
	t.grantHonor(ctx, t.foldKillHonor(100, groupCount), victimGUID, 19)
}

// botHonorVictim resolves the npcbot honor arm's victim motion
// (Player.cpp:6950): an IsNPCBot creature that is not a temp bot
// (IsTempBot, Creature.cpp:3735 — blademaster mirror images grant
// no honor), without SPELL_AURA_NO_PVP_CREDIT. Nil otherwise.
func (s *session) botHonorVictim(target combatTarget) *creatureMotion {
	if s == nil || s.server == nil {
		return nil
	}
	motion := s.server.findCreatureMotion(target.Map, target.InstanceID, target.GUID)
	if motion == nil || motion.FlagsExtra&creatureFlagExtraNPCBot == 0 ||
		s.server.creatureIsTempBot(motion) {
		return nil
	}
	if s.server.creatureHasAuraType(creatureAuraKeyForTarget(target), spellAuraNoPVPCredit) {
		return nil
	}
	return motion
}

// grantBotHonor mirrors the npcbot arm of Player::RewardHonor
// (Player.cpp:6950-6975) as fired per member by
// KillRewarder::_RewardHonor (KillRewarder.cpp:134-138): the
// same-faction gate (free bot: killer faction vs bot faction;
// hired bot: killer team vs owner team; FFA-PvP realms skip it),
// the gray-level gate, then the player-HK honor formula with the
// victim GUID cleared and no kill counters or achievements. The
// group count divides, then the MOD_HONOR_GAIN_PCT aura and the
// world honor rate fold, like the shared tail. Dead members and
// inactive-aura bearers are excluded, like C++.
func (t *session) grantBotHonor(ctx context.Context, target combatTarget, motion *creatureMotion, groupCount uint32) {
	if t.player == nil || motion == nil || t.isDeadOrGhost() {
		return
	}
	if t.hasAura(honorAuraInactiveID) {
		return
	}
	if t.server.Config.GameType != 16 {
		if ownerGUID, hired := t.server.npcBotMasterGUID(motion); hired {
			if owner := t.server.findSessionByGUID(ownerGUID); owner != nil && owner.player != nil &&
				effectiveTeamFor(t.player) == effectiveTeamFor(owner.player) {
				return
			}
		} else if t.server.unitFactionID(t.player.Map, t.player.InstanceID, t.playerGUID) ==
			t.server.unitFactionID(target.Map, target.InstanceID, target.GUID) {
			return
		}
	}
	killerLevel := t.player.Level
	killerGrey := uint8(grayLevel(uint32(killerLevel)))
	victimLevel := uint8(motion.Level)
	if victimLevel <= killerGrey {
		return
	}
	t.updateHonorFields()
	honorF := honorableKillHonor(killerLevel, killerGrey, victimLevel)
	t.grantHonor(ctx, t.foldKillHonor(honorF, groupCount), 0, 0)
}

// sendPVPCredit writes SMSG_PVP_CREDIT (Player.cpp:6993): uint32 honor,
// uint64 victim guid, uint32 victim rank.
func (s *session) sendPVPCredit(honor int32, victimGUID uint64, victimRank uint32) {
	packet := protocol.NewBuffer(16)
	packet.WriteU32(uint32(honor))
	packet.WriteU64(victimGUID)
	packet.WriteU32(victimRank)
	_ = s.write(uint16(protocol.OpcodeSMSG_PVP_CREDIT), packet.Bytes(), true)
}

// persistHonorFields writes the live honor/kill fields back to the
// characters row.
func (s *session) persistHonorFields(ctx context.Context) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.player == nil {
		return
	}
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx,
		"UPDATE characters SET totalHonorPoints = ?, todayHonorPoints = ?, yesterdayHonorPoints = ?, totalKills = ?, todayKills = ?, yesterdayKills = ? WHERE guid = ?",
		s.player.TotalHonorPoints, s.player.TodayHonorPoints, s.player.YesterdayHonorPoints,
		s.player.TotalKills, s.player.TodayKills, s.player.YesterdayKills, s.playerGUID)
}

// honorRate mirrors sWorld->getRate(RATE_HONOR) (worldserver.conf Rate.Honor).
func (s *session) honorRate() float64 {
	if s.server == nil {
		return 1
	}
	return s.server.Config.RateHonor
}
