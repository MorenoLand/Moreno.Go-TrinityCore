package world

import (
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// Creature/pet-caster twins of the faction arms of
// SpellInfo::CheckExplicitTarget (SpellInfo.cpp:1793-1811), which
// Spell::CheckCast runs at Spell.cpp:5365 — ahead of the CheckTarget block
// (5372). The player path bridges these in explicit_target_faction.go; this
// file is the Server-level twin for creature and pet casters, where the
// caster is a creatureMotion and the affecting player (Unit::
// GetAffectingPlayer) is the owner session on the pet path or the resolved
// charm/owner session (nil for a wild caster) on the wild path.

const (
	creatureTypeFlagTreatAsRaidUnit      uint32 = 0x04000000 // CREATURE_TYPE_FLAG_TREAT_AS_RAID_UNIT (SharedDefines.h:2755)
	creatureTypeFlagCanAssist            uint32 = 0x00001000 // CREATURE_TYPE_FLAG_CAN_ASSIST (SharedDefines.h:2743)
	creatureTypeFlagGhostVisible         uint32 = 0x00000002 // CREATURE_TYPE_FLAG_GHOST_VISIBLE (SharedDefines.h:2730)
	creatureTypeFlagInteractDead         uint32 = 0x00000080 // CREATURE_TYPE_FLAG_CAN_INTERACT_WHILE_DEAD (SharedDefines.h:2736)
	creatureTypeFlagMountedCombatAllowed uint32 = 0x00000800 // CREATURE_TYPE_FLAG_MOUNTED_COMBAT_ALLOWED (SharedDefines.h:2740)
	factionTemplateFlagContested         uint32 = 0x00001000 // FACTION_TEMPLATE_FLAG_CONTESTED_GUARD (DBCEnums.h:320)
)

// checkCreatureExplicitTargetFaction mirrors the ENEMY/ALLY/PARTY/RAID/
// MINIPET/PASSENGER arms of SpellInfo::CheckExplicitTarget
// (SpellInfo.cpp:1793-1811) for a creature/pet caster. attacker is the
// caster's affecting player session (nil when none resolves). Returns false
// when no arm passes and the cast must fizzle with SPELL_FAILED_BAD_TARGETS;
// both caller paths fizzle silently like the other CheckCast twins. C++
// only enters the faction block for a unit target when the explicit mask
// carries one of these bits (1793); the null-target arm is bridged
// separately by the callers.
func (s *Server) checkCreatureExplicitTargetFaction(m *creatureMotion, attacker *session, spell wotlk.Spell, targetGUID uint64) bool {
	if s == nil || m == nil || targetGUID == 0 {
		return true
	}
	// A gameobject guid is not a unit target in C++: the faction arms
	// run only inside target->ToUnit() (SpellInfo.cpp:1793-1811), so a
	// GO target passes outright. Without this, the attack/assist arms'
	// findCreatureMotionLocked low+entry reconstruction leg can judge
	// an unrelated creature sharing the GO guid's low 24 bits and entry
	// and wrongly fizzle the cast with BAD_TARGETS.
	if uint16(targetGUID>>48) == 0xF110 {
		return true
	}
	mask := spellExplicitUnitTargetMask(spell)
	if mask&(targetFlagUnitEnemy|targetFlagUnitAlly|targetFlagUnitParty|targetFlagUnitRaid|targetFlagUnitMinipet|targetFlagUnitPassenger) == 0 {
		return true
	}
	// TARGET_FLAG_UNIT_ENEMY arm (SpellInfo.cpp:1796-1798):
	// caster->IsValidAttackTarget(unitTarget, this).
	if mask&targetFlagUnitEnemy != 0 && s.creatureExplicitAttackPasses(m, attacker, targetGUID) {
		return true
	}
	// TARGET_FLAG_UNIT_ALLY/PARTY/RAID arms (SpellInfo.cpp:1799-1805): the
	// PARTY/RAID bits additionally require Unit::IsInPartyWith/
	// Unit::IsInRaidWith (Unit.cpp:12126/12152); every one of the three then
	// requires caster->IsValidAssistTarget(unitTarget, this).
	if mask&targetFlagUnitAlly != 0 ||
		(mask&targetFlagUnitParty != 0 && s.creatureInPartyWith(m, attacker, targetGUID)) ||
		(mask&targetFlagUnitRaid != 0 && s.creatureInRaidWith(m, attacker, targetGUID)) {
		if s.creatureExplicitAssistPasses(m, attacker, spell, targetGUID) {
			return true
		}
	}
	// TARGET_FLAG_UNIT_MINIPET arm (SpellInfo.cpp:1806-1808): the bit can
	// arrive via the raw DBC Targets field (folded by
	// spellExplicitUnitTargetMask, SpellInfo.cpp:3347); the implicit-target
	// and missing-mask paths never produce it. C++ passes only when the
	// target GUID equals the caster's UNIT_FIELD_CRITTER
	// (Unit::SetMinion add/remove arms, Unit.cpp:6085-6087/6111-6114).
	// Creature casters have no Go critter model, so the arm collapses to a
	// never-pass — the tail's BAD_TARGETS fizzle below is C++-exact for
	// them (a MINIPET-only mask fails unless the target is the caster's
	// own critter, which a creature never has).
	// TARGET_FLAG_UNIT_PASSENGER arm (SpellInfo.cpp:1809-1811):
	// unitTarget->IsOnVehicle(unitCaster) (Unit.cpp:12074-12077: the
	// target's vehicle kit is the caster's kit).
	if mask&targetFlagUnitPassenger != 0 && s.creatureTargetOnCasterVehicle(m, targetGUID) {
		return true
	}
	return false
}

// factionTemplatesHostile mirrors FactionTemplateEntry::IsHostileTo
// (DBCStructure.h:710-722) in C++ evaluation order: an enemy-list hit wins
// over a friend-list hit, then the enemy-group mask. This is the
// creature-vs-creature verdict — reputation, contested-guard and forced-rank
// terms are player-only in C++ (Object.cpp:2708-2840) and intentionally
// absent here.
func (s *Server) factionTemplatesHostile(a, b uint32) bool {
	if s.Data == nil || a == 0 || b == 0 {
		return false
	}
	aTpl, aFound, aErr := s.Data.FactionTemplate(a)
	bTpl, bFound, bErr := s.Data.FactionTemplate(b)
	if aErr != nil || bErr != nil || !aFound || !bFound {
		return false
	}
	for _, enemy := range aTpl.Enemies {
		if enemy != 0 && enemy == bTpl.Faction {
			return true
		}
	}
	for _, friend := range aTpl.Friends {
		if friend != 0 && friend == bTpl.Faction {
			return false
		}
	}
	return aTpl.EnemyGroup&bTpl.FactionGroup != 0
}

// factionTemplatesFriendly mirrors FactionTemplateEntry::IsFriendlyTo
// (DBCStructure.h:700-708): an enemy-list hit vetoes, then the friend list,
// then the friend/faction-group cross terms.
func (s *Server) factionTemplatesFriendly(a, b uint32) bool {
	if s.Data == nil || a == 0 || b == 0 {
		return false
	}
	aTpl, aFound, aErr := s.Data.FactionTemplate(a)
	bTpl, bFound, bErr := s.Data.FactionTemplate(b)
	if aErr != nil || bErr != nil || !aFound || !bFound {
		return false
	}
	for _, enemy := range aTpl.Enemies {
		if enemy != 0 && enemy == bTpl.Faction {
			return false
		}
	}
	for _, friend := range aTpl.Friends {
		if friend != 0 && friend == bTpl.Faction {
			return true
		}
	}
	return aTpl.FriendGroup&bTpl.FactionGroup != 0 || aTpl.FactionGroup&bTpl.FriendGroup != 0
}

// creatureExplicitTargetPlayerPos builds the playerPos view of a target
// player session for the faction verdicts, like creatureFriendlyToTarget
// (boss_ai.go) does.
func (s *Server) creatureExplicitTargetPlayerPos(ts *session) playerPos {
	return playerPos{
		FactionTemplate: ts.effectiveFactionTemplate(ts.player.Race),
		Race:            ts.player.Race,
		Class:           ts.player.Class,
		Sess:            ts,
		Reputations:     playerReputationMap(ts.player.Reputations),
	}
}

// creatureSameOwner mirrors the charmer/owner short-circuit of
// WorldObject::GetReactionTo (Object.cpp:2712-2714): units sharing a
// charmer-or-owner are always friendly to each other.
func creatureSameOwner(m *creatureMotion, targetGUID uint64, tm *creatureMotion, ts *session) bool {
	if m == nil {
		return false
	}
	// GetCharmerOrOwnerOrSelf (Object.cpp:2218-2225): the charmer
	// when charmed, else the owner, else self — a charmed creature
	// shares identity with its charmer and the charmer's other units.
	identity := creatureCharmerOrOwnerGUID(m)
	if identity == 0 {
		identity = m.GUID
	}
	if ts != nil && ts.player != nil {
		// The player side resolves the same way: charmer-or-owner,
		// else self (a player charmed by this creature shares its
		// identity).
		pick := ts.player.CharmerGUID
		if pick == 0 {
			pick = ts.player.SummonedByGUID
		}
		if pick == 0 {
			pick = ts.playerGUID
		}
		return identity == pick
	}
	if tm == nil {
		return false
	}
	tidentity := creatureCharmerOrOwnerGUID(tm)
	if tidentity == 0 {
		tidentity = tm.GUID
	}
	return identity == tidentity
}

// playerAtWarWith reports the at-war term of the PvC attack path
// (Object.cpp:3036-3053) for a player session against a faction template's
// faction.
func (s *Server) playerAtWarWith(ts *session, factionTemplateID uint32) bool {
	if ts == nil || ts.player == nil || s.Data == nil {
		return false
	}
	tpl, found, err := s.Data.FactionTemplate(factionTemplateID)
	if err != nil || !found {
		return false
	}
	saved, ok := playerReputationMap(ts.player.Reputations)[tpl.Faction]
	return ok && saved.Flags&factionFlagAtWar != 0
}

// wildCasterAttackHostile mirrors the exactly-one-affecting-player arm of
// WorldObject::IsValidAttackTarget (Object.cpp:3036-3053) for a wild
// creature caster against a player-owned creature candidate, as reached
// through the area-enemy (Spell.cpp:8341) and nearby-enemy
// (Spell.cpp:8394-8400 via WorldObjectSpellTargetCheck) selections: the
// CvC arm (Object.cpp:3022-3024) never fires for a player-controlled
// candidate, so the verdict is the owner's reputation against the caster's
// faction, not the template gate. A contested-guard caster admits a
// contested-PvP owner's candidate outright (Object.cpp:3041-3043); for a
// reputation faction with a saved owner row the at-war flag alone decides
// (template-hostile + not-at-war refused, template-neutral + at-war
// admitted — GetState returns nil for factions without a reputation row,
// ReputationMgr.h:86-88, so those keep the template gate, as do
// unresolvable owners and candidates without the player-controlled flag).
// Forced ranks (GetForcedRankIfAny) have no Go model.
func (s *Server) wildCasterAttackHostile(casterFaction uint32, candOwnerGUID uint64, candUnitFlags uint32, factionHostile bool) bool {
	if s == nil || s.Data == nil || candOwnerGUID == 0 || candUnitFlags&unitFlagPlayerControlled == 0 {
		return factionHostile
	}
	candOwner := s.findSessionByGUID(candOwnerGUID)
	if candOwner == nil || candOwner.player == nil {
		return factionHostile
	}
	if s.creatureContestedHostile(casterFaction, candOwner) {
		return true
	}
	tpl, found, err := s.Data.FactionTemplate(casterFaction)
	if err != nil || !found || !s.factionCanHaveReputation(tpl.Faction) {
		return factionHostile
	}
	saved, ok := playerReputationMap(candOwner.player.Reputations)[tpl.Faction]
	if !ok {
		return factionHostile
	}
	return saved.Flags&factionFlagAtWar != 0
}

// commonFactionRankHostile ports the common faction based check tail of
// WorldObject::GetFactionReactionTo (Object.cpp:2826-2842) as a below-
// neutral test: hostile when the first template is hostile to the second,
// friendly when either direction is friendly, hostile-by-default when the
// first template carries the flag, neutral otherwise.
func commonFactionRankHostile(a, b wotlk.FactionTemplate) bool {
	if factionTemplateHostileTo(a, b) {
		return true
	}
	if factionTemplateFriendlyTo(a, b) || factionTemplateFriendlyTo(b, a) {
		return false
	}
	return a.Flags&0x00002000 != 0
}

// wildCasterAssistAlly mirrors the non-friendly gate of
// WorldObject::IsValidAssistTarget (Object.cpp:3149) for a wild creature
// caster (casterOwner nil, so neither the PvP case nor the PvC case can
// fire) on ALLY/PARTY/RAID chain jumps: the gate refuses only when BOTH
// reactions are below neutral, and a TREAT_AS_RAID_UNIT caster is exempt
// outright. candOwner is the candidate owner's session, or nil for a wild
// candidate; ownerReps is that owner's reputation map (the player
// candidate's own map on the player arm). The forward reaction is the
// owner's reputation against the caster's faction when that faction has a
// reputation row — contested-guard hostile outright, the saved rank
// clamped down to neutral at war (GetFactionReactionTo, Object.cpp:2817-
// 2823) — and the common template rank otherwise; the reverse reaction is
// always the common template rank, since the caster has no affecting
// player. A reputation faction with no saved owner row keeps the template
// gate, mirroring the wild-caster attack twin (Initialize normally
// guarantees rep-faction rows). Forced ranks and the target's
// IGNORE_REPUTATION flag have no Go model here.
func (s *Server) wildCasterAssistAlly(casterFaction, candFaction uint32, candOwner *session, ownerReps map[uint32]playerReputation, casterTypeFlags uint32, factionAlly bool) bool {
	if casterTypeFlags&creatureTypeFlagTreatAsRaidUnit != 0 {
		return true
	}
	if s == nil || s.Data == nil {
		return factionAlly
	}
	casterTpl, casterFound, err := s.Data.FactionTemplate(casterFaction)
	if err != nil || !casterFound {
		return factionAlly
	}
	candTpl, candFound, err := s.Data.FactionTemplate(candFaction)
	if err != nil || !candFound {
		forwardHostile := s.creatureFactionHostileTo(casterFaction, candFaction)
		reverseHostile := s.creatureFactionHostileTo(candFaction, casterFaction)
		return !(forwardHostile && reverseHostile)
	}
	reverseHostile := commonFactionRankHostile(candTpl, casterTpl)
	if candOwner == nil || candOwner.player == nil {
		forwardHostile := commonFactionRankHostile(casterTpl, candTpl)
		return !(forwardHostile && reverseHostile)
	}
	if s.creatureContestedHostile(casterFaction, candOwner) {
		return !reverseHostile
	}
	if s.factionCanHaveReputation(casterTpl.Faction) {
		saved, ok := ownerReps[casterTpl.Faction]
		if !ok {
			return factionAlly
		}
		rank := reputationRank(int64(totalReputationStanding(saved)))
		if saved.Flags&factionFlagAtWar != 0 && rank > 3 {
			rank = 3
		}
		return !(rank < 3 && reverseHostile)
	}
	forwardHostile := commonFactionRankHostile(casterTpl, candTpl)
	return !(forwardHostile && reverseHostile)
}

// creatureContestedHostile mirrors the contested-guard hostile term
// (Object.cpp:2806-2809, 3041-3043): a contested-guard faction is hostile
// to a player carrying the contested-PvP flag.
func (s *Server) creatureContestedHostile(creatureFaction uint32, ts *session) bool {
	if s.Data == nil || ts == nil {
		return false
	}
	tpl, found, err := s.Data.FactionTemplate(creatureFaction)
	if err != nil || !found {
		return false
	}
	return tpl.Flags&factionTemplateFlagContested != 0 && ts.contestedPvPActiveQuery(time.Now())
}

// factionCanHaveReputation mirrors FactionEntry::CanHaveReputation
// (ReputationIndex >= 0): the reputation arm of GetReactionTo only runs for
// factions with a reputation row.
func (s *Server) factionCanHaveReputation(factionID uint32) bool {
	if s.Data == nil {
		return false
	}
	rep, found, err := s.Data.Reputation(factionID, 1, 1)
	return err == nil && found && rep.ReputationList >= 0
}

// creatureExplicitAttackPasses mirrors the TARGET_FLAG_UNIT_ENEMY arm's
// caster->IsValidAttackTarget(unitTarget, this) (Object.cpp:2930) for a
// creature/pet caster. Only the hostility verdict is bridged: the dead, GM
// and untargetable terms are outcome-equivalent with the already-bridged
// CheckTarget arms (dead/GM) and the CheckCast LOS arm — C++ evaluates them
// here at Spell.cpp:5365 but the cast fizzles either way on these silent
// paths — while CanSeeOrDetect, UNIT_STATE_UNATTACKABLE, the immunity
// flags, the trap-owner arms and the npcbot arms have no Go model
// (documented no-bridge). Unresolvable targets fail open, like the LOS
// arms.
func (s *Server) creatureExplicitAttackPasses(m *creatureMotion, attacker *session, targetGUID uint64) bool {
	// Creature attackers carrying CREATURE_TYPE_FLAG_TREAT_AS_RAID_UNIT
	// never attack (Object.cpp:3055-3057).
	if m.TypeFlags&creatureTypeFlagTreatAsRaidUnit != 0 {
		return false
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		return s.creatureAttackPlayerPasses(m, attacker, ts)
	}
	tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID)
	if tm == nil {
		return true
	}
	return s.creatureAttackCreaturePasses(m, attacker, tm)
}

// playerFriendlyToTarget mirrors WorldObject::IsFriendlyTo
// (Object.cpp:2847-2850: GetReactionTo >= REP_FRIENDLY) for a player
// caster, the twin of creatureFriendlyToTarget (boss_ai.go) with the
// roles swapped: player targets resolve through playerReactionAlly
// (explicit_target_faction.go: the self/duel/group/alliance/FFA arms
// of GetReactionTo, Object.cpp:2744-2762), creature targets through
// the player-side arms below (forced rank, both-controlled binary,
// wild common check). Self is
// always friendly (Object.cpp:2711); unresolvable targets read not
// friendly. The charmer/owner arm (Object.cpp:2712-2714) runs for
// creature targets via creatureSameOwner — a player's own pet shares
// the owner's faction template, but the owner check is C++-exact
// where the template read is only incidental.
func (s *Server) playerFriendlyToTarget(ts *session, targetGUID uint64) bool {
	if s == nil || ts == nil || ts.player == nil {
		return false
	}
	if targetGUID == ts.playerGUID {
		return true
	}
	if targetSess := s.findSessionByGUID(targetGUID); targetSess != nil && targetSess.player != nil {
		return ts.playerReactionAlly(targetSess)
	}
	tm := s.findCreatureMotion(ts.player.Map, ts.player.InstanceID, targetGUID)
	if tm == nil {
		return false
	}
	if creatureSameOwner(tm, ts.playerGUID, nil, ts) {
		return true
	}
	if s.Data == nil {
		return s.isFriendlyFaction(tm.Faction, s.creatureExplicitTargetPlayerPos(ts))
	}
	tpl, found, err := s.Data.FactionTemplate(tm.Faction)
	if err != nil || !found {
		return false // null target template reads neutral (Object.cpp:2800-2803)
	}
	// Forced rank (Object.cpp:2720-2727) decides outright.
	if rank, forced := ts.forcedReactionRank(tpl.Faction); forced {
		return rank >= 4
	}
	// Both player-controlled (Object.cpp:2738-2785): the other owner's
	// duel/group/FFA arms run first, then a reputation subject
	// faction reads friendly exactly when not at war (contested guard
	// hostile to a contested-PvP player).
	if tm.UnitFlags&unitFlagPlayerControlled != 0 {
		if owner := s.creatureAffectingPlayerSession(tm); owner != nil && owner.player != nil && owner.playerGUID != ts.playerGUID {
			if ts.duelPartner != 0 && ts.duelPartner == owner.playerGUID && ts.player.DuelTeam != 0 && owner.player.DuelTeam != 0 {
				return false
			}
			if ts.groupID != 0 && ts.groupID == owner.groupID {
				return true
			}
			if ts.player.PVPFlags&pvpFlagFFA != 0 && tm.PVPFlags&pvpFlagFFA != 0 {
				return false
			}
			if s.factionCanHaveReputation(tpl.Faction) {
				if s.creatureContestedHostile(tm.Faction, ts) {
					return false
				}
				return !s.playerAtWarWith(ts, tm.Faction)
			}
		}
	}
	// Wild target: GetFactionReactionTo with the player's template as
	// the reacting side (Object.cpp:2790) — common check only, no
	// reputation-rank or contested leg in this direction.
	casterTpl := ts.effectiveFactionTemplate(ts.player.Race)
	if s.factionTemplatesHostile(casterTpl, tm.Faction) {
		return false
	}
	return s.factionTemplatesFriendly(casterTpl, tm.Faction) || s.factionTemplatesFriendly(tm.Faction, casterTpl)
}

// playerExplicitAttackPasses mirrors WorldObject::IsValidAttackTarget
// (Object.cpp:2930) for a player caster, the twin of
// creatureExplicitAttackPasses with the roles swapped. Only the
// hostility verdict is bridged, with the same documented restriction
// as the creature twin: the dead, GM and untargetable terms are
// outcome-equivalent with the already-bridged CheckTarget arms and
// the CheckCast LOS arm — C++ evaluates them here at Spell.cpp:5365
// but the cast fizzles either way on these silent paths — while
// CanSeeOrDetect, UNIT_STATE_UNATTACKABLE, the immunity flags, the
// UNIT_BYTE2_FLAG_UNK1 PvP term and the
// npcbot arms have no Go model (documented no-bridge). Self never
// attacks (Object.cpp:2936, no bySpell in the CheckCast call).
// Unresolvable targets fail open, like the creature twin.
func (s *Server) playerExplicitAttackPasses(ts *session, targetGUID uint64) bool {
	if s == nil || ts == nil || ts.player == nil {
		return false
	}
	// PLAYER_FLAGS_UBER attacker never attacks (Object.cpp:2975-2979).
	if sessionIsUber(ts) {
		return false
	}
	if targetGUID == ts.playerGUID {
		return false
	}
	if targetSess := s.findSessionByGUID(targetGUID); targetSess != nil && targetSess.player != nil {
		return s.playerAttackPlayerPasses(ts, targetSess)
	}
	tm := s.findCreatureMotion(ts.player.Map, ts.player.InstanceID, targetGUID)
	if tm == nil {
		return true
	}
	return s.playerAttackCreaturePasses(ts, tm)
}

// playerAttackPlayerPasses mirrors IsValidAttackTarget against a player
// target (Object.cpp:3028-3080): the both-direction friendly refusal
// first (a same-group member or same-alliance non-FFA player reads
// friendly via playerReactionAlly), then the duel arm (an in-progress
// duel opponent is always attackable), then the PvP tail via
// explicitTargetAttackPvPBlocked (sanctuary blocks, a PvP-flagged
// target or a both-FFA pair passes). The one-sided reputation arm
// never runs for PvP — both sides have an affecting player.
func (s *Server) playerAttackPlayerPasses(ts, targetSess *session) bool {
	if ts.playerReactionAlly(targetSess) || targetSess.playerReactionAlly(ts) {
		return false
	}
	if ts.duelPartner != 0 && ts.duelPartner == targetSess.playerGUID &&
		ts.player.DuelTeam != 0 && targetSess.player.DuelTeam != 0 {
		return true
	}
	return !ts.explicitTargetAttackPvPBlocked(targetSess, false)
}

// playerAttackCreaturePasses mirrors IsValidAttackTarget against a
// creature target (Object.cpp:3028-3053): a creature owned by the
// caster never attacks, then the contested-guard hostile term, then
// the one-sided reputation term (a faction with a reputation row
// reads attackable only while the caster is at war with it; without
// a row the faction-template hostile term decides), then the
// both-direction friendly refusal. Mirrors the wild-caster leg of
// creatureAttackPlayerPasses with the roles swapped.
func (s *Server) playerAttackCreaturePasses(ts *session, tm *creatureMotion) bool {
	if creatureSameOwner(tm, ts.playerGUID, nil, ts) {
		return false
	}
	casterTpl := ts.effectiveFactionTemplate(ts.player.Race)
	// Both-affecting arm: another player's pet/charmed unit never
	// runs the exactly-one arm; decided duel/group/FFA, the friendly
	// refusal, the duel admit and the PvP tail decide (Object.cpp:
	// 3026-3080), mirroring creatureAttackCreaturePasses.
	if tm.UnitFlags&unitFlagPlayerControlled != 0 {
		if owner := s.creatureAffectingPlayerSession(tm); owner != nil && owner.player != nil && owner.playerGUID != ts.playerGUID {
			if reactionAlly, decided := playerOwnedCreatureReactionAlly(ts, owner); decided {
				if reactionAlly {
					return false
				}
				if ts.duelPartner != 0 && ts.duelPartner == owner.playerGUID && ts.player.DuelTeam != 0 && owner.player.DuelTeam != 0 {
					return true
				}
				return !ts.explicitTargetAttackPvPBlocked(owner, false)
			}
			if s.creatureAffectingReactionFriendly(ts, owner, casterTpl, tm.Faction) || s.creatureAffectingReactionFriendly(owner, ts, tm.Faction, casterTpl) {
				return false
			}
			return !ts.explicitTargetAttackPvPBlocked(owner, false)
		}
	}
	// Friendly refusal first (Object.cpp:3026-3027), both directions:
	// creature->player is the GetFactionReactionTo tail
	// (isFriendlyFaction), player->creature the common check.
	if s.isFriendlyFaction(tm.Faction, s.creatureExplicitTargetPlayerPos(ts)) {
		return false
	}
	if !s.factionTemplatesHostile(casterTpl, tm.Faction) &&
		(s.factionTemplatesFriendly(casterTpl, tm.Faction) || s.factionTemplatesFriendly(tm.Faction, casterTpl)) {
		return false
	}
	// Exactly-one-affecting-player arm (Object.cpp:3036-3053): a
	// contested guard admits against a contested-PvP player; a
	// reputation faction refuses unless at war, unless a forced rank
	// exists (the arm is skipped outright then). Anything else —
	// neutral templates included — admits.
	if s.creatureContestedHostile(tm.Faction, ts) {
		return true
	}
	if s.Data != nil {
		if tpl, found, err := s.Data.FactionTemplate(tm.Faction); err == nil && found && s.factionCanHaveReputation(tpl.Faction) {
			if _, forced := ts.forcedReactionRank(tpl.Faction); !forced && !s.playerAtWarWith(ts, tm.Faction) {
				return false
			}
		}
	}
	return true
}

// creatureAttackPlayerPasses mirrors IsValidAttackTarget against a player
// target. With an affecting player (pet/charmed caster) C++ runs the
// player-controlled branch of GetReactionTo (Object.cpp:2736-2785): duel,
// same-group, FFA and the at-war reputation term, then the PvP tail
// (Object.cpp:3059-3080). A wild caster has no affecting player, so the PvP
// tail never runs and the verdict is the both-direction friendly refusal
// (Object.cpp:3028-3030) plus the contested-guard hostile term.
func (s *Server) creatureAttackPlayerPasses(m *creatureMotion, attacker, ts *session) bool {
	tpos := s.creatureExplicitTargetPlayerPos(ts)
	if creatureSameOwner(m, ts.playerGUID, nil, ts) {
		return false
	}
	if attacker != nil && attacker.player != nil {
		// Duel term (Object.cpp:2744-2746): the owner's duel opponent is
		// always hostile to the pet.
		if attacker.duelPartner != 0 && attacker.duelPartner == ts.playerGUID &&
			attacker.player.DuelTeam != 0 && ts.player.DuelTeam != 0 {
			return true
		}
		// Same-group term (Object.cpp:2748-2751): the owner's group/raid
		// reads friendly, so the pet cannot attack into it.
		if attacker.sameRaidGroupAs(ts) {
			return false
		}
		// FFA term (Object.cpp:2753-2754): both sides FFA-flagged are
		// hostile.
		if attacker.player.PVPFlags&pvpFlagFFA != 0 && ts.player.PVPFlags&pvpFlagFFA != 0 {
			return true
		}
		// Reputation term (Object.cpp:2763-2785): for a faction with a
		// reputation row the verdict is the at-war flag alone; without a
		// row C++ falls through to the faction-template verdict. The
		// forced-rank arm (GetForcedRankIfAny) has no Go model.
		tpl, found, err := s.Data.FactionTemplate(tpos.FactionTemplate)
		if err == nil && found && s.factionCanHaveReputation(tpl.Faction) {
			if !s.playerAtWarWith(attacker, tpos.FactionTemplate) {
				return false
			}
		} else if !s.factionTemplatesHostile(m.Faction, tpos.FactionTemplate) {
			return false
		}
		// PvP tail (Object.cpp:3059-3080) via the player-path twin.
		return !attacker.explicitTargetAttackPvPBlocked(ts, false)
	}
	// Friendly refusal first (Object.cpp:3026-3027), both directions.
	if s.isFriendlyFaction(m.Faction, tpos) {
		return false
	}
	if !s.factionTemplatesHostile(tpos.FactionTemplate, m.Faction) &&
		(s.factionTemplatesFriendly(tpos.FactionTemplate, m.Faction) || s.factionTemplatesFriendly(m.Faction, tpos.FactionTemplate)) {
		return false
	}
	// Exactly-one-affecting-player arm (Object.cpp:3036-3053) with the
	// roles swapped: contested guard admits, a reputation caster
	// faction refuses unless the player is at war with it (skipped
	// outright under a forced rank); anything else admits.
	if s.creatureContestedHostile(m.Faction, ts) {
		return true
	}
	if s.Data != nil {
		if tpl, found, err := s.Data.FactionTemplate(m.Faction); err == nil && found && s.factionCanHaveReputation(tpl.Faction) {
			if _, forced := ts.forcedReactionRank(tpl.Faction); !forced {
				if saved, ok := playerReputationMap(ts.player.Reputations)[tpl.Faction]; ok && saved.Flags&factionFlagAtWar == 0 {
					return false
				}
			}
		}
	}
	return true
}

// creatureAffectingReactionFriendly mirrors one direction of
// WorldObject::GetReactionTo (Object.cpp:2744-2785 + GetFactionReactionTo,
// Object.cpp:2806-2840) for the friendly half of the both-affecting
// refusal: fromOwner is the reacting side's affecting player, toOwner the
// other side's, fromFaction the reacting unit's template, toFaction the
// subject unit's template. A reputation subject faction reads friendly
// unless the owner is at war with it (a missing saved row reads
// not-at-war, exactly as IsAtWar on a nil state); a contested-guard
// subject is hostile to a contested-PvP owner. Otherwise the
// GetFactionReactionTo leg runs: a contested-guard reacting faction is
// hostile to a contested-PvP other owner, a reputation reacting faction
// reads the other owner's rank clamped to neutral at war (only a
// friendly-or-better unclamped rank is friendly; a missing saved row
// keeps the template leg, as elsewhere), and any other pair reads
// friendly when either template is friendly to the other. Forced ranks
// and IGNORE_REPUTATION have no Go model.
func (s *Server) creatureAffectingReactionFriendly(fromOwner, toOwner *session, fromFaction, toFaction uint32) bool {
	if s == nil || s.Data == nil || fromOwner == nil || fromOwner.player == nil {
		return false
	}
	// Forced rank (Object.cpp:2722-2733): the reacting side's affecting
	// player forces the rank against the subject faction outright.
	if tpl, found, err := s.Data.FactionTemplate(toFaction); err == nil && found {
		if rank, forced := fromOwner.forcedReactionRank(tpl.Faction); forced {
			return rank >= 4
		}
	}
	if tpl, found, err := s.Data.FactionTemplate(toFaction); err == nil && found && s.factionCanHaveReputation(tpl.Faction) {
		if s.creatureContestedHostile(toFaction, fromOwner) {
			return false
		}
		return !s.playerAtWarWith(fromOwner, toFaction)
	}
	return s.creatureFactionReactionFriendly(toOwner, fromFaction, toFaction)
}

// creatureFactionReactionFriendly mirrors the GetFactionReactionTo tail
// (Object.cpp:2806-2840) of one reaction direction: a contested-guard
// reacting faction is hostile to a contested-PvP other owner, a
// reputation reacting faction reads the other owner's rank clamped to
// neutral at war (only a friendly-or-better unclamped rank is friendly;
// a missing saved row keeps the template leg), and any other pair reads
// friendly when either template is friendly to the other. The
// player-controlled branch's binary at-war arm is the caller's: a wild
// reacting unit has no affecting player, so its forward reaction is
// this tail alone, while creatureAffectingReactionFriendly runs the
// binary arm first for a player-controlled reacting unit.
func (s *Server) creatureFactionReactionFriendly(toOwner *session, fromFaction, toFaction uint32) bool {
	if s == nil || s.Data == nil {
		return false
	}
	if s.creatureContestedHostile(fromFaction, toOwner) {
		return false
	}
	// Forced rank (Object.cpp:2811-2812): the other owner's forced
	// rank against the reacting faction decides outright.
	if toOwner != nil {
		if tpl, found, err := s.Data.FactionTemplate(fromFaction); err == nil && found {
			if rank, forced := toOwner.forcedReactionRank(tpl.Faction); forced {
				return rank >= 4
			}
		}
	}
	if tpl, found, err := s.Data.FactionTemplate(fromFaction); err == nil && found && s.factionCanHaveReputation(tpl.Faction) {
		if toOwner == nil || toOwner.player == nil || s.playerAtWarWith(toOwner, fromFaction) {
			return false
		}
		if saved, ok := playerReputationMap(toOwner.player.Reputations)[tpl.Faction]; ok {
			return reputationRank(int64(totalReputationStanding(saved))) >= 4
		}
	}
	// Common check order (Object.cpp:2826-2839): hostile decides
	// before friendly-either.
	if s.factionTemplatesHostile(fromFaction, toFaction) {
		return false
	}
	return s.factionTemplatesFriendly(fromFaction, toFaction) || s.factionTemplatesFriendly(toFaction, fromFaction)
}

// creatureAttackCreaturePasses mirrors IsValidAttackTarget against a
// creature target. Wild casters run the CvC arm (Object.cpp:3022-3024)
// against a wild target: hostile in either direction; against a
// player-owned target the friendly refusal (GetFactionReactionTo legs
// forward, template legs reverse) plus the exactly-one arm and the
// TREAT_AS_RAID_UNIT caster arm apply instead
// (wildCasterAttackOwnedPasses). A
// player-controlled caster (pet/charmed) against a wild target runs the
// PvC arm: the friendly refusal first, then the contested-guard carve-out
// and the at-war term against the target's faction — with a reputation row
// the at-war flag alone decides (not at war means no attack even when the
// templates are hostile); without a row the template hostility stands.
// Against a player-owned target both sides have an affecting player, so
// the exactly-one arm never fires: the decided arms (same group friendly,
// duel hostile, both FFA hostile) decide first, then the both-directions
// friendly refusal (reputation/template legs), then the duel arm admits
// outright and the PvP tail (target owner PvP-flagged, or both FFA)
// decides. The sanctuary arm has no creature-side Go model, as in the
// chain twin, and an unresolvable target owner keeps the PvC arm.
func (s *Server) creatureAttackCreaturePasses(m *creatureMotion, attacker *session, tm *creatureMotion) bool {
	if creatureSameOwner(m, tm.GUID, tm, nil) {
		return false
	}
	// CvC arm (Object.cpp:3013-3016): hostile in either direction via
	// the full common check, HOSTILE_BY_DEFAULT included.
	hostile := s.creatureHostileToCreature(m, tm) || s.creatureHostileToCreature(tm, m)
	if attacker == nil || attacker.player == nil {
		if tm.UnitFlags&unitFlagPlayerControlled != 0 && tm.OwnerGUID != 0 {
			if targetOwner := s.findSessionByGUID(tm.OwnerGUID); targetOwner != nil && targetOwner.player != nil {
				return s.wildCasterAttackOwnedPasses(m, tm, targetOwner)
			}
		}
		return hostile
	}
	// Both-affecting arm (Object.cpp:3036-3053 fires only with exactly
	// one affecting player, so it never runs here): the friendly refusal
	// (Object.cpp:3028-3030) runs GetReactionTo in both directions, the
	// duel arm (Object.cpp:3062) admits outright, and the PvP tail
	// (Object.cpp:3073-3078) decides the rest via the chain twin's
	// owner-flag helper.
	if tm.UnitFlags&unitFlagPlayerControlled != 0 && tm.OwnerGUID != 0 {
		if targetOwner := s.findSessionByGUID(tm.OwnerGUID); targetOwner != nil && targetOwner.player != nil {
			if reactionAlly, decided := playerOwnedCreatureReactionAlly(attacker, targetOwner); decided {
				if reactionAlly {
					return false
				}
				if attacker.duelPartner != 0 && attacker.duelPartner == targetOwner.playerGUID && attacker.player.DuelTeam != 0 && targetOwner.player.DuelTeam != 0 {
					return true
				}
				return chainCreatureAttackPvPTail(attacker, targetOwner)
			}
			if s.creatureAffectingReactionFriendly(attacker, targetOwner, m.Faction, tm.Faction) || s.creatureAffectingReactionFriendly(targetOwner, attacker, tm.Faction, m.Faction) {
				return false
			}
			return chainCreatureAttackPvPTail(attacker, targetOwner)
		}
	}
	if s.factionTemplatesFriendly(m.Faction, tm.Faction) || s.factionTemplatesFriendly(tm.Faction, m.Faction) {
		return false
	}
	tpl, found, err := s.Data.FactionTemplate(tm.Faction)
	if err != nil || !found {
		return true
	}
	if tpl.Flags&factionTemplateFlagContested != 0 && attacker.contestedPvPActive(time.Now()) {
		return true
	}
	// Exactly-one arm (Object.cpp:3045-3053): a reputation faction
	// refuses unless at war, skipped outright under a forced rank;
	// neutral templates admit (no template-hostile requirement).
	if s.factionCanHaveReputation(tpl.Faction) {
		if _, forced := attacker.forcedReactionRank(tpl.Faction); !forced {
			if saved, ok := playerReputationMap(attacker.player.Reputations)[tpl.Faction]; ok && saved.Flags&factionFlagAtWar == 0 {
				return false
			}
		}
	}
	return true
}

// wildCasterAttackOwnedPasses mirrors IsValidAttackTarget
// (Object.cpp:3028-3055) for a wild creature caster against a
// player-owned creature target. The friendly refusal runs first: the
// forward reaction is the GetFactionReactionTo tail only (the caster
// has no affecting player, so the player-controlled branch never fires
// and the owner's rank against the caster faction, clamped at war,
// decides a reputation caster faction), while the reverse reaction is
// the pure template leg (the wild caster has no affecting player for
// the contested/reputation legs). Then the exactly-one arm: a
// contested-guard caster against a contested-PvP owner admits outright,
// and a saved owner row against the caster faction decides on the
// at-war flag alone (not at war refuses, at war falls through); with no
// saved row the arm falls through too, unlike the area-sweep twin's
// template-gate fallback. Finally the TREAT_AS_RAID_UNIT caster arm
// (3055) refuses, and anything left admits.
func (s *Server) wildCasterAttackOwnedPasses(m, tm *creatureMotion, targetOwner *session) bool {
	if s.creatureFactionReactionFriendly(targetOwner, m.Faction, tm.Faction) || s.factionTemplatesFriendly(tm.Faction, m.Faction) || s.factionTemplatesFriendly(m.Faction, tm.Faction) {
		return false
	}
	if s.creatureContestedHostile(m.Faction, targetOwner) {
		return true
	}
	if tpl, found, err := s.Data.FactionTemplate(m.Faction); err == nil && found && s.factionCanHaveReputation(tpl.Faction) {
		if _, forced := targetOwner.forcedReactionRank(tpl.Faction); !forced {
			if saved, ok := playerReputationMap(targetOwner.player.Reputations)[tpl.Faction]; ok && saved.Flags&factionFlagAtWar == 0 {
				return false
			}
		}
	}
	if m.TypeFlags&creatureTypeFlagTreatAsRaidUnit != 0 {
		return false
	}
	return true
}

// creatureHostileToTarget mirrors the caster→target direction of the
// "can't assist non-friendly targets" refusal (Object.cpp:3145): the
// reaction must be below REP_NEUTRAL in both directions to fail. Against a
// player the CvP at-war clamp (Object.cpp:2817-2823) caps the rank at
// neutral — it can only lower a friendly rank, never raise a hostile
// one, so the hostile verdict stands at war.
func (s *Server) creatureHostileToTarget(m *creatureMotion, targetGUID uint64) bool {
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		if creatureSameOwner(m, targetGUID, nil, ts) {
			return false
		}
		tpos := s.creatureExplicitTargetPlayerPos(ts)
		if s.creatureContestedHostile(m.Faction, ts) {
			return true
		}
		return s.isHostileFaction(m.Faction, tpos)
	}
	if tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); tm != nil {
		if creatureSameOwner(m, targetGUID, tm, nil) {
			return false
		}
		return s.factionTemplatesHostile(m.Faction, tm.Faction)
	}
	return false
}

// creatureTargetHostileTo mirrors the target→caster direction of the
// non-friendly refusal: a player target uses the faction-only tail
// (Object.cpp:2800-2840 — reputation terms are the caster's, not the
// target's, so only the template terms apply; forced ranks unmodeled).
func (s *Server) creatureTargetHostileTo(m *creatureMotion, targetGUID uint64) bool {
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		if creatureSameOwner(m, targetGUID, nil, ts) {
			return false
		}
		return s.factionTemplatesHostile(s.creatureExplicitTargetPlayerPos(ts).FactionTemplate, m.Faction)
	}
	if tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); tm != nil {
		if creatureSameOwner(m, targetGUID, tm, nil) {
			return false
		}
		return s.factionTemplatesHostile(tm.Faction, m.Faction)
	}
	return false
}

// creatureExplicitAssistPasses mirrors the TARGET_FLAG_UNIT_ALLY arm's
// caster->IsValidAssistTarget(unitTarget, this) (Object.cpp:3087) for a
// creature/pet caster. Bridged: the self arm, the vehicle arm (own base
// and the base's base), the GM arm, the flag arms (NOT_SELECTABLE,
// negative-spell bundle, immune keyed on the caster's
// PLAYER_CONTROLLED flag — spellTargetUnitBlockedCaster), the
// both-direction non-friendly refusal (with the TREAT_AS_RAID_UNIT
// caster exemption), the PvP case when both sides carry
// PLAYER_CONTROLLED (player targets via the player-path twin, creature
// targets via playerOwnedCreatureAssistPvPBlocked; an unresolvable
// owner leaves the PvP terms undecidable and admits, it does not fall
// into the PvC arm), and the PvC type-flags arm when only the caster
// is player-controlled (owner resolvability does not gate it).
// No-bridge: the dead term (outcome-equivalent with the bridged
// CheckTarget arms), CanSeeOrDetect, UNIT_STATE_UNATTACKABLE, and the
// npcbot arms. The target-side IsPvP term of the PvC arm reads the
// target motion's PvP byte (motion.PVPFlags, the Unit::IsPvP twin lua
// IsPvPFlagged reads).
func (s *Server) creatureExplicitAssistPasses(m *creatureMotion, attacker *session, spell wotlk.Spell, targetGUID uint64) bool {
	// Can always assist self (Object.cpp:3092).
	if targetGUID == m.GUID {
		return true
	}
	// Can't assist own vehicle or the vehicle carrying it
	// (Object.cpp:3108-3116).
	if m.VehicleGUID != 0 {
		if targetGUID == m.VehicleGUID {
			return false
		}
		if ts := s.findSessionByGUID(m.VehicleGUID); ts != nil && ts.player != nil && ts.player.VehicleGUID == targetGUID {
			return false
		}
		if tm := s.findCreatureMotion(m.Map, m.InstanceID, m.VehicleGUID); tm != nil && tm.VehicleGUID == targetGUID {
			return false
		}
	}
	casterPC := m.UnitFlags&unitFlagPlayerControlled != 0
	// Can't assist non-friendly targets (Object.cpp:3145-3148): the refusal
	// needs both directions below neutral; a TREAT_AS_RAID_UNIT caster is
	// exempt.
	if m.TypeFlags&creatureTypeFlagTreatAsRaidUnit == 0 &&
		s.creatureHostileToTarget(m, targetGUID) && s.creatureTargetHostileTo(m, targetGUID) {
		return false
	}
	if ts := s.findSessionByGUID(targetGUID); ts != nil && ts.player != nil {
		// Can't assist GMs (Object.cpp:3104) or flag-blocked targets
		// (Object.cpp:3127-3146).
		if sessionIsGameMasterOn(ts) || spellTargetUnitBlockedCaster(spell, ts.player.UnitFlags, 0, true, casterPC) {
			return false
		}
		if casterPC && attacker != nil {
			// PvP tail (Object.cpp:3149-3171): both sides
			// player-controlled, via the player-path twin.
			return !attacker.explicitTargetAssistPvPBlocked(ts)
		}
		return true
	}
	if tm := s.findCreatureMotion(m.Map, m.InstanceID, targetGUID); tm != nil {
		if spellTargetUnitBlockedCaster(spell, tm.UnitFlags, tm.FlagsExtra, true, casterPC) {
			return false
		}
		if tm.UnitFlags&unitFlagPlayerControlled != 0 {
			// PvP case (Object.cpp:3153-3171) owns a player-controlled
			// target under a player-controlled caster; the portable
			// terms need both owners, and an unresolvable owner admits
			// rather than taking the PvC type-flags refusal. The
			// sanctuary term has no creature-side Go model (see
			// playerOwnedCreatureAssistPvPBlocked).
			if casterPC && attacker != nil && tm.OwnerGUID != 0 {
				if targetOwner := s.findSessionByGUID(tm.OwnerGUID); targetOwner != nil && targetOwner.player != nil {
					return !playerOwnedCreatureAssistPvPBlocked(attacker, targetOwner)
				}
			}
			return true
		}
		// PvC arm (Object.cpp:3172-3183): a player-controlled caster
		// assists a creature only with the raid-unit/can-assist type
		// flags, unless the spell ignores the immune flag or the
		// target IsPvP (Object.cpp:3179).
		if casterPC && spell.AttributesEx6&spellAttr6AssistIgnoreImmuneFlag == 0 && tm.PVPFlags&pvpFlagPvP == 0 {
			return tm.TypeFlags&(creatureTypeFlagTreatAsRaidUnit|creatureTypeFlagCanAssist) != 0
		}
	}
	return true
}

// creatureInPartyWith / creatureInRaidWith are the PARTY/RAID membership
// terms of Unit::IsInPartyWith / Unit::IsInRaidWith (Unit.cpp:12126/12155)
// for a creature caster, via unitInGroupWith: the caster resolves through
// its charmer-or-owner-or-self there, so the affecting-player session
// (attacker) is not needed separately.
func (s *Server) creatureInPartyWith(m *creatureMotion, attacker *session, targetGUID uint64) bool {
	return s.unitInGroupWith(m.Map, m.InstanceID, m.GUID, targetGUID, false)
}

func (s *Server) creatureInRaidWith(m *creatureMotion, attacker *session, targetGUID uint64) bool {
	return s.unitInGroupWith(m.Map, m.InstanceID, m.GUID, targetGUID, true)
}

// unitInGroupWith mirrors Unit::IsInPartyWith (Unit.cpp:12126, raid=false)
// and Unit::IsInRaidWith (Unit.cpp:12155, raid=true) for a unit GUID pair
// in one instance: self passes, both sides resolve through
// charmer-or-owner-or-self (GetCharmerOrOwnerOrSelf, Object.cpp:2218),
// player-player compares the live group (same subgroup for party,
// IsInSameGroupWith Player.cpp:2536; same group for raid,
// IsInSameRaidWith Player.cpp:2543, neither with a raid-flag check), a
// player-creature pair passes on TREAT_AS_RAID_UNIT in either direction
// for BOTH party and raid, and a creature-creature pair on equal faction
// (UNIT_FIELD_FACTIONTEMPLATE). The npcbot arms need no separate leg in
// the Go model: a live bot is a creature motion whose OwnerGUID is its
// owner player (npcbots_runtime.go), so it resolves to that player above
// exactly as the C++ bot-owner recursion resolves it. An endpoint that
// is not live fails; a charmer/owner that is not live falls back to the
// unit itself, as GetCharmerOrOwner's null lookup does in C++.
func (s *Server) unitInGroupWith(mapID, instanceID uint32, aGUID, bGUID uint64, raid bool) bool {
	if s == nil || aGUID == 0 || bGUID == 0 {
		return false
	}
	if aGUID == bGUID {
		return true
	}
	u1, u1Player, u1Motion := s.groupWithEndpoint(mapID, instanceID, aGUID)
	u2, u2Player, u2Motion := s.groupWithEndpoint(mapID, instanceID, bGUID)
	if u1 == 0 || u2 == 0 {
		return false
	}
	if u1 == u2 {
		return true
	}
	if u1Player != nil && u2Player != nil {
		if raid {
			return u1Player.sameRaidGroupAs(u2Player)
		}
		return u1Player.sameSubGroupAs(u2Player)
	}
	if u1Player != nil && u2Motion != nil {
		return u2Motion.TypeFlags&creatureTypeFlagTreatAsRaidUnit != 0
	}
	if u2Player != nil && u1Motion != nil {
		return u1Motion.TypeFlags&creatureTypeFlagTreatAsRaidUnit != 0
	}
	return u1Motion != nil && u2Motion != nil && u1Motion.Faction == u2Motion.Faction
}

// unitIsInPartyWith is Unit::IsInPartyWith (Unit.cpp:12126) via
// unitInGroupWith.
func (s *Server) unitIsInPartyWith(mapID, instanceID uint32, casterGUID, targetGUID uint64) bool {
	return s.unitInGroupWith(mapID, instanceID, casterGUID, targetGUID, false)
}

// unitIsInRaidWith is Unit::IsInRaidWith (Unit.cpp:12155) via
// unitInGroupWith.
func (s *Server) unitIsInRaidWith(mapID, instanceID uint32, casterGUID, targetGUID uint64) bool {
	return s.unitInGroupWith(mapID, instanceID, casterGUID, targetGUID, true)
}

// groupWithEndpoint resolves one side of unitInGroupWith to its
// charmer-or-owner-or-self GUID plus its live player session or creature
// motion, or (0, nil, nil) when the endpoint itself is not live. A
// charmed player resolves through playerState.CharmerGUID
// (UNIT_FIELD_CHARMEDBY); a creature through creatureCharmerOrOwnerGUID.
// A charmer/owner that does not resolve live leaves the unit itself as
// the endpoint (GetCharmerOrOwner returns null, OrSelf keeps self).
func (s *Server) groupWithEndpoint(mapID, instanceID uint32, guid uint64) (uint64, *session, *creatureMotion) {
	if ts := s.findSessionByGUID(guid); ts != nil && ts.player != nil {
		if charmer := ts.player.CharmerGUID; charmer != 0 && charmer != guid {
			if cs := s.findSessionByGUID(charmer); cs != nil && cs.player != nil {
				return charmer, cs, nil
			}
			if cm := s.findCreatureMotion(mapID, instanceID, charmer); cm != nil {
				return charmer, nil, cm
			}
		}
		return guid, ts, nil
	}
	tm := s.findCreatureMotion(mapID, instanceID, guid)
	if tm == nil {
		return 0, nil, nil
	}
	resolved := creatureCharmerOrOwnerGUID(tm)
	if resolved == 0 || resolved == guid {
		return guid, nil, tm
	}
	// The owner leg is ObjectAccessor::GetUnit (map/instance scoped);
	// the charmer leg reads the m_charmer pointer and is not.
	if ts := s.findSessionByGUID(resolved); ts != nil && ts.player != nil &&
		(tm.CharmerGUID != 0 || ts.player.Map == mapID && ts.player.InstanceID == instanceID) {
		return resolved, ts, nil
	}
	if om := s.findCreatureMotion(mapID, instanceID, resolved); om != nil {
		return resolved, nil, om
	}
	return guid, nil, tm
}

// creatureTargetOnCasterVehicle mirrors the TARGET_FLAG_UNIT_PASSENGER arm
// (SpellInfo.cpp:1809-1811): unitTarget->IsOnVehicle(unitCaster)
// (Unit.cpp:12074-12077 — the target's vehicle kit is the caster's kit, so
// the target must occupy one of the caster's seats).
func (s *Server) creatureTargetOnCasterVehicle(m *creatureMotion, targetGUID uint64) bool {
	kit := s.getVehicleKit(m.Map, m.InstanceID, m.GUID)
	if kit == nil {
		return false
	}
	seatID, _, _ := kit.GetSeatForPassenger(targetGUID)
	return seatID >= 0
}

// creatureHostileToPlayer mirrors WorldObject::IsHostileTo
// (Object.cpp:2842-2845: GetReactionTo <= REP_HOSTILE) for a wild creature
// vs a player, via GetFactionReactionTo (Object.cpp:2795-2840): the
// contested-guard term, then the reputation-rank term when the creature's
// faction has a reputation row (rank <= REP_HOSTILE; the at-war neutral cap
// can only lower a friendly rank, never raise a hostile one), else the
// faction template term (hostile, or HOSTILE_BY_DEFAULT). The forced-rank
// and IGNORE_REPUTATION arms have no Go model and are skipped. A missing
// faction template reads not hostile.
func (s *Server) creatureHostileToPlayer(m *creatureMotion, ts *session) bool {
	if m == nil || ts == nil || ts.player == nil {
		return false
	}
	if creatureSameOwner(m, ts.playerGUID, nil, ts) {
		return false
	}
	if s.creatureContestedHostile(m.Faction, ts) {
		return true
	}
	if s.Data == nil {
		return false
	}
	tpl, found, err := s.Data.FactionTemplate(m.Faction)
	if err != nil || !found {
		return false
	}
	// Forced rank (Object.cpp:2811-2812) decides outright, ahead of
	// the reputation rank.
	if rank, forced := ts.forcedReactionRank(tpl.Faction); forced {
		return rank <= 1
	}
	if rep, repFound, repErr := s.Data.Reputation(tpl.Faction, ts.player.Race, ts.player.Class); repErr == nil && repFound && rep.ReputationList >= 0 {
		standing := int64(rep.BaseStanding)
		if saved, ok := playerReputationMap(ts.player.Reputations)[tpl.Faction]; ok {
			standing = int64(totalReputationStanding(saved))
		}
		return reputationRank(standing) <= 1
	}
	if s.factionTemplatesHostile(m.Faction, ts.effectiveFactionTemplate(ts.player.Race)) {
		return true
	}
	// Friendly-either precedes HOSTILE_BY_DEFAULT (Object.cpp:2830-2838).
	if s.factionTemplatesFriendly(m.Faction, ts.effectiveFactionTemplate(ts.player.Race)) || s.factionTemplatesFriendly(ts.effectiveFactionTemplate(ts.player.Race), m.Faction) {
		return false
	}
	return tpl.Flags&0x00002000 != 0
}

// creatureHostileToCreature mirrors WorldObject::IsHostileTo for a creature
// vs a creature: the faction template term alone decides (hostile, or
// HOSTILE_BY_DEFAULT on the subject's template, after the
// friendly-either leg (common-check order, Object.cpp:2826-2839).
func (s *Server) creatureHostileToCreature(m, tm *creatureMotion) bool {
	if m == nil || tm == nil {
		return false
	}
	if creatureSameOwner(m, tm.GUID, tm, nil) {
		return false
	}
	if s.factionTemplatesHostile(m.Faction, tm.Faction) {
		return true
	}
	if s.Data == nil {
		return false
	}
	if s.factionTemplatesFriendly(m.Faction, tm.Faction) || s.factionTemplatesFriendly(tm.Faction, m.Faction) {
		return false
	}
	tpl, found, err := s.Data.FactionTemplate(m.Faction)
	if err != nil || !found {
		return false
	}
	return tpl.Flags&0x00002000 != 0
}

// playerHostileToUnit mirrors WorldObject::IsHostileTo from the player side
// (Object.cpp:2708-2792) for a unit target identified by its faction
// template id: with a reputation row on the target's faction the verdict is
// the at-war term (anything else reads friendly, so
// the template term never runs); without one the faction template term
// decides (hostile, or HOSTILE_BY_DEFAULT on the player's template). The
// forced-rank arm has no Go model and is skipped.
func (s *Server) playerHostileToUnit(ts *session, targetFactionTemplate uint32) bool {
	if ts == nil || ts.player == nil || targetFactionTemplate == 0 {
		return false
	}
	if s.Data == nil {
		return false
	}
	tpl, found, err := s.Data.FactionTemplate(targetFactionTemplate)
	if err != nil || !found {
		return false
	}
	// Forced rank (Object.cpp:2722-2733) decides outright.
	if rank, forced := ts.forcedReactionRank(tpl.Faction); forced {
		return rank <= 1
	}
	if s.factionCanHaveReputation(tpl.Faction) {
		// No contested-guard term in this direction: the
		// GetFactionReactionTo contested check (Object.cpp:2806-2809)
		// reads the reacting unit's template against the target's
		// affecting player, so it fires creature->player, not
		// player->creature (the IsValidAttackTarget exactly-one arm,
		// Object.cpp:3041-3043, is the player-side exception and
		// lives in playerAttackCreaturePasses).
		return s.playerAtWarWith(ts, targetFactionTemplate)
	}
	playerTpl, playerFound, playerErr := s.Data.FactionTemplate(ts.effectiveFactionTemplate(ts.player.Race))
	if playerErr != nil || !playerFound {
		return false
	}
	if s.factionTemplatesHostile(ts.effectiveFactionTemplate(ts.player.Race), targetFactionTemplate) {
		return true
	}
	// Friendly-either precedes HOSTILE_BY_DEFAULT (Object.cpp:2830-2838).
	if s.factionTemplatesFriendly(ts.effectiveFactionTemplate(ts.player.Race), targetFactionTemplate) || s.factionTemplatesFriendly(targetFactionTemplate, ts.effectiveFactionTemplate(ts.player.Race)) {
		return false
	}
	return playerTpl.Flags&0x00002000 != 0
}
