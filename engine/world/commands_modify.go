package world

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// modify command port: modify_commandscript (cs_modify.cpp), the "morph" /
// "demorph" roots and the "modify" root with its 21 sub-arms plus the 6-arm
// "speed" sub-table. TWENTY-EIGHTH of 40 Commands groups
// (cs_script_loader.cpp decl 46 / call 91; call order re-verified this run:
// mmaps(90) -> modify(91)). Trinity checks permission only on the invoker
// leaf node (ChatCommand.cpp:487), so each arm gates exactly its own C++
// permission (RBAC.h:410-437/666); the root entry uses the deprecated 6-arg
// overload, so permission 544 is dead and bare ".modify" prints the help
// listing with no gate (same pattern as the mmap port).
//
// This file is chunk 1: morph, demorph, and the modify arms hp, mana,
// energy, rage, runicpower, money, honor, arenapoints, xp and drunk.
// Chunk 2 ports the remaining arms: bit, faction, gender, mount, phase,
// reputation, scale, the speed sub-table (all/backwalk/fly/walk/swim/""),
// spell, standstate and talentpoints.
//
// Console-vs-chat branches are moot (Go commands are always sessioned).
// GetNameLink has no Go bridge, so the plain player name is used, per tree
// convention. LANG texts are inlined from the TDB enUS recall (no in-tree
// trinity_string seed).

// modifyTargetPlayer mirrors ChatHandler::getSelectedPlayerOrSelf
// (Chat.cpp:343): the selected online player, else the handler's own player.
// An unresolvable selection falls back to the invoker silently, never nil
// in-session. A nil own player reports LANG_PLAYER_NOT_FOUND (499, "Player
// not found." per the tree convention).
func (s *session) modifyTargetPlayer(ctx context.Context) *session {
	_ = ctx
	if s.selection != 0 && s.server != nil {
		if ts := s.server.playerSessionForGUID(s.selection); ts != nil && ts.player != nil {
			return ts
		}
	}
	if s.player == nil {
		s.sendSysMessage("Player not found.")
		return nil
	}
	return s
}

// modifyTargetLowerSecurity mirrors the HasLowerSecurity guard shared by the
// modify arms (Chat.cpp:54-102): the command fails when the target's account
// outranks the handler's security level. HasLowerSecurity prints
// LANG_YOURS_SECURITY_IS_LOW and sets the error flag (Chat.cpp:96-99), so a
// blocked arm reports (message + true); the RBAC_PERM_CHECK_FOR_LOWER_SECURITY
// bypass rides characterTargetLowerSecurity, like every other family.
func (s *session) modifyTargetLowerSecurity(ctx context.Context, target *session) bool {
	if target != s && s.characterTargetLowerSecurity(ctx, characterTarget{online: target}) {
		s.sendSysMessage("Your security level is too low.")
		return true
	}
	return false
}

// checkModifyResources mirrors modify_commandscript::CheckModifyResources
// (cs_modify.cpp:101): both values come from the same argument; either
// below 1 (or max below value) is LANG_BAD_VALUE (115, "Incorrect value."
// per the tree convention). The fourth result is true only for the silent
// empty-args leg (cs_modify.cpp:103-104, no message): callers return false
// on it and true on the messaged BAD_VALUE leg.
func (s *session) checkModifyResources(arg string) (res, resmax int32, ok bool, silent bool) {
	if arg == "" {
		return 0, 0, false, true
	}
	v := cAtoi(arg)
	res, resmax = int32(v), int32(v)
	if res < 1 || resmax < 1 || resmax < res {
		s.sendSysMessage("Incorrect value.")
		return 0, 0, false, false
	}
	return res, resmax, true, false
}

// notifyModify mirrors modify_commandscript::NotifyModification
// (cs_modify.cpp:89): the handler gets the resource message and, when the
// target is a different player, the target gets the report message
// (needReportToTarget = target != handler; visibility is always true for
// online sessions here).
func (s *session) notifyModify(target *session, msg, targetMsg string) {
	s.sendSysMessage(msg)
	if target != s {
		target.sendSysMessage(targetMsg)
	}
}

// handleCmdMorph mirrors HandleModifyMorphCommand (cs_modify.cpp:811): the
// selected unit (online player only in the Go tree) or the handler's own
// player gets the display id via UNIT_FIELD_DISPLAYID.
func (s *session) handleCmdMorph(ctx context.Context, args []string) bool {
	if !s.commandAllowed(ctx, permissionCommandMorph) {
		return false
	}
	if len(args) == 0 {
		// C++ returns false with no message on empty args
		// (cs_modify.cpp:814-815); the dispatcher shows the help listing.
		return false
	}
	if s.player == nil {
		s.sendSysMessage("You must be in game to use that command.")
		return true
	}
	displayID := uint32(cAtoi(args[0]))
	if motion := s.castCommandSelectedCreature(); motion != nil {
		// C++ morph targets the selected unit with no security gate for
		// creatures (cs_modify.cpp:811-826); the display rides the
		// setMotionDisplayID twin (Lua SetDisplayId).
		if s.server != nil {
			s.server.setMotionDisplayID(ctx, motion, displayID)
		}
		return true
	}
	target := s.modifyTargetPlayer(ctx)
	if target == nil {
		return true
	}
	if s.modifyTargetLowerSecurity(ctx, target) {
		return true
	}
	target.player.TransformDisplayID = displayID
	target.sendPlayerUpdate()
	return true
}

// handleCmdDeMorph mirrors HandleDeMorphCommand (cs_modify.cpp:941): the
// selected unit (online player only in the Go tree) or the handler's own
// player drops the morph.
func (s *session) handleCmdDeMorph(ctx context.Context) bool {
	if !s.commandAllowed(ctx, permissionCommandDeMorph) {
		return false
	}
	if s.player == nil {
		s.sendSysMessage("You must be in game to use that command.")
		return true
	}
	if motion := s.castCommandSelectedCreature(); motion != nil {
		// C++ demorph targets the selected unit (cs_modify.cpp:941); a
		// creature restores its native display through the DeMorph twin
		// (Lua DeMorph: a zero native is a silent no-op).
		if s.server != nil {
			s.server.motionMu.Lock()
			native := motion.NativeDisplayID
			s.server.motionMu.Unlock()
			if native != 0 {
				s.server.setMotionDisplayID(ctx, motion, native)
			}
		}
		return true
	}
	target := s.modifyTargetPlayer(ctx)
	if target == nil {
		return true
	}
	if s.modifyTargetLowerSecurity(ctx, target) {
		return true
	}
	target.player.TransformDisplayID = 0
	target.sendPlayerUpdate()
	return true
}

// handleCmdModify dispatches the "modify" root (cs_modify.cpp:47-75). Chunk 1
// covers hp, mana, energy, rage, runicpower, money, honor, arenapoints, xp
// and drunk; the remaining arms land in chunk 2. It returns the arm's bool;
// its own message legs (bare syntax, ambiguous list, unmatched token)
// return true, and it returns false only via an arm result.
func (s *session) handleCmdModify(ctx context.Context, args []string) bool {
	const syntax = "Syntax: .modify hp|mana|energy|rage|runicpower|money|honor|arenapoints|xp|drunk|scale|spell|standstate|mount|gender|bit|faction|phase|speed|talentpoints|reputation <val>"
	if len(args) == 0 {
		// Bare ".modify": the root entry uses the deprecated 6-arg
		// ChatCommandBuilder overload (ChatCommand.h:260-263), which drops
		// the root permission 544 — the node is a pure SubCommandEntry
		// container, so the help listing prints with no perm gate (same
		// dead-root-perm pattern as the mmap port).
		s.sendSysMessage(syntax)
		return true
	}
	if s.player == nil {
		s.sendSysMessage("You must be in game to use that command.")
		return true
	}
	// The Trinity parser prefix-matches command names at every nesting
	// level; match the arm the same way here. A partial token matching two
	// or more arms executes nothing (ChatCommand.cpp:262-288): it prints
	// the ambiguous list instead. An exact token always wins, and the
	// match list follows the C++ table order (cs_modify.cpp:47-80).
	sub := strings.ToLower(args[0])
	rest := args[1:]
	modifyArms := []string{"arenapoints", "bit", "drunk", "energy", "faction", "gender", "honor", "hp", "mana", "money", "mount", "phase", "rage", "reputation", "runicpower", "scale", "speed", "spell", "standstate", "talentpoints", "xp"}
	exact := false
	var matches []string
	for _, name := range modifyArms {
		if name == sub {
			exact = true
			break
		}
		if strings.HasPrefix(name, sub) {
			matches = append(matches, name)
		}
	}
	if !exact && len(matches) > 1 {
		s.sendSysMessage(fmt.Sprintf("Subcommand '%s' of command '.modify' is ambiguous, please use one of the following:", sub))
		for _, name := range matches {
			s.sendSysMessage("  " + name)
		}
		return true
	}
	switch {
	case strings.HasPrefix("hp", sub):
		return s.handleModifyHP(ctx, rest)
	case strings.HasPrefix("mana", sub):
		return s.handleModifyPower(ctx, rest, 0, "mana", 1)
	case strings.HasPrefix("energy", sub):
		return s.handleModifyPower(ctx, rest, 3, "energy", 10)
	case strings.HasPrefix("rage", sub):
		return s.handleModifyPower(ctx, rest, 1, "rage", 10)
	case strings.HasPrefix("runicpower", sub):
		return s.handleModifyPower(ctx, rest, 6, "runic power", 10)
	case strings.HasPrefix("money", sub):
		return s.handleModifyMoney(ctx, rest)
	case strings.HasPrefix("honor", sub):
		return s.handleModifyHonor(ctx, rest)
	case strings.HasPrefix("arenapoints", sub):
		return s.handleModifyArena(ctx, rest)
	case strings.HasPrefix("xp", sub):
		return s.handleModifyXP(ctx, rest)
	case strings.HasPrefix("drunk", sub):
		return s.handleModifyDrunk(ctx, rest)
	default:
		if handled, ok := s.handleModifyChunk2a(ctx, sub, rest); handled {
			return ok
		}
		s.sendSysMessage(syntax)
	}
	return true
}

// handleModifyHP mirrors HandleModifyHPCommand (cs_modify.cpp:131).
func (s *session) handleModifyHP(ctx context.Context, args []string) bool {
	if !s.commandAllowed(ctx, permissionCommandModifyHP) {
		return false
	}
	if len(args) == 0 {
		// C++ returns false with no message on empty args
		// (cs_modify.cpp:103-104 via CheckModifyResources).
		return false
	}
	hp, hpmax, ok, silent := s.checkModifyResources(args[0])
	if !ok {
		if silent {
			return false
		}
		return true
	}
	target := s.modifyTargetPlayer(ctx)
	if target == nil {
		return true
	}
	if s.modifyTargetLowerSecurity(ctx, target) {
		return true
	}
	// LANG_YOU_CHANGE_HP 118 / LANG_YOURS_HP_CHANGED 119.
	s.notifyModify(target,
		fmt.Sprintf("You change %s's HP to %d/%d.", target.player.Name, hp, hpmax),
		fmt.Sprintf("%s changed your HP to %d/%d.", s.player.Name, hp, hpmax))
	target.player.MaxHealth = uint32(hpmax)
	// SetHealth death guard (cs_modify.cpp:137-138 via
	// Unit.cpp:9556-9562): dead target stays 0, ghost stays 1.
	target.player.Health = playerSetHealthGuard(target.player.Health, target.player.PlayerFlags&playerFlagGhost != 0, uint32(hp))
	if chars := s.server.CharactersStore; chars != nil && chars.DB != nil {
		_, _ = chars.DB.ExecContext(ctx, "UPDATE characters SET health = ? WHERE guid = ?", target.player.Health, target.playerGUIDOf(target))
	}
	target.sendPlayerUpdate()
	return true
}

// handleModifyPower mirrors HandleModifyManaCommand / HandleModifyEnergyCommand /
// HandleModifyRageCommand / HandleModifyRunicPowerCommand (cs_modify.cpp:147-205):
// energy, rage and runic power take a x10 multiplier on the raw value.
func (s *session) handleModifyPower(ctx context.Context, args []string, powerIdx int, label string, multiplier int32) bool {
	var perm uint32
	switch powerIdx {
	case 0:
		perm = permissionCommandModifyMana
	case 1:
		perm = permissionCommandModifyRage
	case 3:
		perm = permissionCommandModifyEnergy
	default:
		perm = permissionCommandModifyRunicPower
	}
	if !s.commandAllowed(ctx, perm) {
		return false
	}
	if len(args) == 0 {
		// C++ returns false with no message on empty args
		// (cs_modify.cpp:103-104 via CheckModifyResources).
		return false
	}
	v := cAtoi(args[0])
	res, resmax := int32(v)*multiplier, int32(v)*multiplier
	if res < 1 || resmax < 1 || resmax < res {
		s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE 115
		return true
	}
	target := s.modifyTargetPlayer(ctx)
	if target == nil {
		return true
	}
	if s.modifyTargetLowerSecurity(ctx, target) {
		return true
	}
	shown, shownMax := res/multiplier, resmax/multiplier
	switch powerIdx {
	case 0: // LANG_YOU_CHANGE_MANA 120 / LANG_YOURS_MANA_CHANGED 121
		s.notifyModify(target,
			fmt.Sprintf("You change %s's mana to %d/%d.", target.player.Name, shown, shownMax),
			fmt.Sprintf("%s changed your mana to %d/%d.", s.player.Name, shown, shownMax))
	case 1: // LANG_YOU_CHANGE_RAGE 125 / LANG_YOURS_RAGE_CHANGED 126
		s.notifyModify(target,
			fmt.Sprintf("You change %s's rage to %d/%d.", target.player.Name, shown, shownMax),
			fmt.Sprintf("%s changed your rage to %d/%d.", s.player.Name, shown, shownMax))
	case 3: // LANG_YOU_CHANGE_ENERGY 122 / LANG_YOURS_ENERGY_CHANGED 123
		s.notifyModify(target,
			fmt.Sprintf("You change %s's energy to %d/%d.", target.player.Name, shown, shownMax),
			fmt.Sprintf("%s changed your energy to %d/%d.", s.player.Name, shown, shownMax))
	default: // LANG_YOU_CHANGE_RUNIC_POWER 173 / LANG_YOURS_RUNIC_POWER_CHANGED 174
		s.notifyModify(target,
			fmt.Sprintf("You change %s's runic power to %d/%d.", target.player.Name, shown, shownMax),
			fmt.Sprintf("%s changed your runic power to %d/%d.", s.player.Name, shown, shownMax))
	}
	target.player.MaxPowers[powerIdx] = uint32(resmax)
	target.player.Powers[powerIdx] = uint32(res)
	if chars := s.server.CharactersStore; chars != nil && chars.DB != nil {
		_, _ = chars.DB.ExecContext(ctx, fmt.Sprintf("UPDATE characters SET power%d = ? WHERE guid = ?", powerIdx+1), target.player.Powers[powerIdx], target.playerGUIDOf(target))
	}
	target.sendPlayerUpdate()
	return true
}

// parseModifyMoney mirrors the moneyToAddO leg of HandleModifyMoneyCommand
// (cs_modify.cpp:542-547) over the full tail string: a value containing a
// lowercase g/s/c is parsed by MoneyStringToMoney (Util.cpp:198-238) —
// space-separated tokens, each "<uint32><g|s|c>", lowercase units only,
// duplicate units rejected; anything else is a strict base-10 int32, so an
// uppercase unit, trailing junk, or an overflowing value fails silently
// like the C++ (no give/take message, no state change).
func parseModifyMoney(arg string) (int32, bool) {
	if strings.ContainsAny(arg, "gsc") {
		var total int64
		seenG, seenS, seenC := false, false, false
		for _, token := range strings.Fields(arg) {
			if token == "" {
				continue
			}
			var mult int64
			switch token[len(token)-1] {
			case 'g':
				if seenG {
					return 0, false
				}
				seenG, mult = true, 10000
			case 's':
				if seenS {
					return 0, false
				}
				seenS, mult = true, 100
			case 'c':
				if seenC {
					return 0, false
				}
				seenC, mult = true, 1
			default:
				return 0, false
			}
			n, err := strconv.ParseUint(token[:len(token)-1], 10, 32)
			if err != nil {
				return 0, false
			}
			total += mult * int64(n)
		}
		return int32(total), true
	}
	n, err := strconv.ParseInt(arg, 10, 32)
	if err != nil {
		return 0, false
	}
	return int32(n), true
}

// handleModifyMoney mirrors HandleModifyMoneyCommand (cs_modify.cpp:535-605),
// including the take-all-money and MAX_MONEY_AMOUNT clamp legs.
func (s *session) handleModifyMoney(ctx context.Context, args []string) bool {
	if !s.commandAllowed(ctx, permissionCommandModifyMoney) {
		return false
	}
	if len(args) == 0 {
		// C++ returns false with no message on empty args (cs_modify.cpp:549-550).
		return false
	}
	target := s.modifyTargetPlayer(ctx)
	if target == nil {
		return true
	}
	if s.modifyTargetLowerSecurity(ctx, target) {
		return true
	}
	moneyToAdd, ok := parseModifyMoney(strings.Join(args, " "))
	if !ok {
		// C++ StringTo failure returns false with no message (cs_modify.cpp:569-570).
		return false
	}
	targetMoney := target.player.Money
	if moneyToAdd < 0 {
		newmoney := int32(targetMoney) + moneyToAdd
		if newmoney <= 0 {
			// LANG_YOU_TAKE_ALL_MONEY 153 / LANG_YOURS_ALL_MONEY_GONE 154.
			s.notifyModify(target,
				fmt.Sprintf("You take all money from %s.", target.player.Name),
				fmt.Sprintf("%s takes all your money.", s.player.Name))
			target.player.Money = 0
		} else {
			if newmoney > int32(maxMoneyAmount) {
				newmoney = int32(maxMoneyAmount)
			}
			// LANG_YOU_TAKE_MONEY 155 / LANG_YOURS_MONEY_TAKEN 156.
			s.notifyModify(target,
				fmt.Sprintf("You take %d copper from %s.", -moneyToAdd, target.player.Name),
				fmt.Sprintf("%s takes %d of your copper.", s.player.Name, -moneyToAdd))
			target.player.Money = uint32(newmoney)
		}
	} else {
		// LANG_YOU_GIVE_MONEY 157 / LANG_YOURS_MONEY_GIVEN 158.
		s.notifyModify(target,
			fmt.Sprintf("You give %d copper to %s.", moneyToAdd, target.player.Name),
			fmt.Sprintf("%s gives you %d copper.", s.player.Name, moneyToAdd))
		if targetMoney >= maxMoneyAmount-uint32(moneyToAdd) {
			moneyToAdd -= int32(targetMoney) // C++ quirk, verbatim
		}
		newmoney := int64(targetMoney) + int64(moneyToAdd)
		if newmoney > int64(maxMoneyAmount) {
			newmoney = int64(maxMoneyAmount)
		}
		target.player.Money = uint32(newmoney)
	}
	// C++ HandleModifyMoneyCommand runs every leg through SetMoney
	// (cs_modify.cpp:585,595) or ModifyMoney (:607), and SetMoney fires
	// HIGHEST_GOLD_VALUE_OWNED on the new balance as a max-raise
	// (PROGRESS_HIGHEST, AchievementMgr.cpp:1042-1043).
	target.setAchievementCriteria(criteriaTypeHighestGoldValue, 0, target.player.Money)
	if chars := s.server.CharactersStore; chars != nil && chars.DB != nil {
		_, _ = chars.DB.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", target.player.Money, target.playerGUIDOf(target))
	}
	target.questMoneyChanged(ctx)
	target.sendPlayerMoneyUpdate()
	return true
}

// handleModifyHonor mirrors HandleModifyHonorCommand (cs_modify.cpp:651).
func (s *session) handleModifyHonor(ctx context.Context, args []string) bool {
	if !s.commandAllowed(ctx, permissionCommandModifyHonor) {
		return false
	}
	if len(args) == 0 {
		// C++ returns false with no message on empty args (cs_modify.cpp:672-673).
		return false
	}
	target := s.modifyTargetPlayer(ctx)
	if target == nil {
		return true
	}
	if s.modifyTargetLowerSecurity(ctx, target) {
		return true
	}
	amount := int32(cAtoi(args[0]))
	newValue := int64(target.player.TotalHonorPoints) + int64(amount)
	if newValue < 0 {
		newValue = 0
	}
	// Player::ModifyHonorPoints (Player.cpp:7069) runs SetHonorPoints, which
	// caps at CONFIG_MAX_HONOR_POINTS and marks the honor currency known
	// when the capped value is nonzero (Player.cpp:7051-7060).
	maxPoints := int64(75000) // CONFIG_MAX_HONOR_POINTS default (World.cpp:921)
	if target.server != nil {
		maxPoints = int64(target.server.Config.MaxHonorPoints)
	}
	if newValue > maxPoints {
		newValue = maxPoints
	}
	target.player.TotalHonorPoints = uint32(newValue)
	if target.player.TotalHonorPoints > 0 {
		target.addKnownCurrency(target.player, itemHonorPointsID)
	}
	target.persistHonorFields(ctx)
	target.sendPlayerUpdate()
	// LANG_COMMAND_MODIFY_HONOR 299.
	s.sendSysMessage(fmt.Sprintf("%s's honor points are now %d.", target.player.Name, target.player.TotalHonorPoints))
	return true
}

// handleModifyArena mirrors HandleModifyArenaCommand (cs_modify.cpp:878).
// C++ checks only target-non-null here (no security gate, unlike honor).
func (s *session) handleModifyArena(ctx context.Context, args []string) bool {
	if !s.commandAllowed(ctx, permissionCommandModifyArenaPoints) {
		return false
	}
	if len(args) == 0 {
		// C++ returns false with no message on empty args (cs_modify.cpp:867-868).
		return false
	}
	target := s.modifyTargetPlayer(ctx)
	if target == nil {
		return true
	}
	amount := int32(cAtoi(args[0]))
	target.modifyArenaPoints(ctx, amount) // Player::ModifyArenaPoints (Player.cpp:7085)
	// LANG_COMMAND_MODIFY_ARENA 306.
	s.sendSysMessage(fmt.Sprintf("%s's arena points are now %d.", target.player.Name, target.player.ArenaPoints))
	return true
}

// handleModifyXP mirrors HandleModifyXPCommand (cs_modify.cpp:966).
func (s *session) handleModifyXP(ctx context.Context, args []string) bool {
	if !s.commandAllowed(ctx, permissionCommandModifyXP) {
		return false
	}
	if len(args) == 0 {
		// C++ returns false with no message on empty args (cs_modify.cpp:966-967).
		return false
	}
	xp := cAtoi(args[0])
	if xp < 1 {
		s.sendSysMessage("Incorrect value.") // LANG_BAD_VALUE 115
		return true
	}
	target := s.modifyTargetPlayer(ctx)
	if target == nil {
		return true
	}
	if s.modifyTargetLowerSecurity(ctx, target) {
		return true
	}
	target.grantXP(ctx, uint32(xp)) // Player::GiveXP
	return true
}

// handleModifyDrunk mirrors HandleModifyDrunkCommand (cs_modify.cpp:673).
func (s *session) handleModifyDrunk(ctx context.Context, args []string) bool {
	if !s.commandAllowed(ctx, permissionCommandModifyDrunk) {
		return false
	}
	if len(args) == 0 {
		// C++ returns false with no message on empty args (cs_modify.cpp:698-699).
		return false
	}
	drunklevel := uint8(cAtoi(args[0])) // (uint8)atoi: wraps mod 256 like C++
	if drunklevel > 100 {
		drunklevel = 100
	}
	// C++ returns true with no message when no player resolves
	// (cs_modify.cpp:703-704: the SetDrunkValue call is conditional, the
	// return is unconditional), so resolve the target without the
	// "Player not found." print modifyTargetPlayer emits.
	target := s
	if s.selection != 0 && s.server != nil {
		if ts := s.server.playerSessionForGUID(s.selection); ts != nil && ts.player != nil {
			target = ts
		}
	}
	if target.player == nil {
		return true
	}
	// No security gate in C++ for the drunk arm; the drunken state lives in
	// PLAYER_BYTES_3, which is in-memory only (no characters column). The
	// SetDrunkValue twin (spells.go) also fires the
	// SMSG_CROSSED_INEBRIATION_THRESHOLD packet to self + the 100yd
	// visibility set on a drunken-state-band change (itemID 0 here).
	target.setPlayerDrunkValue(ctx, 0, drunklevel)
	return true
}

// playerGUIDOf returns the character guid of the given target session.
func (s *session) playerGUIDOf(target *session) uint64 {
	if target == s {
		return s.playerGUID
	}
	return target.playerGUID
}
