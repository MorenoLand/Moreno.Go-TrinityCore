package world

import (
	"context"
	"database/sql"
	"math"
	"sort"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

func totalReputationStanding(reputation playerReputation) int32 {
	return reputation.Base + reputation.Standing
}

// reputationState is the _factions lookup (ReputationMgr.cpp:300): every
// Faction.dbc row with a reputation list has a state, nil otherwise.
func (s *session) reputationState(factionID uint32) *playerReputation {
	if s == nil || s.player == nil || factionID == 0 {
		return nil
	}
	for i := range s.player.Reputations {
		if s.player.Reputations[i].FactionID == factionID {
			return &s.player.Reputations[i]
		}
	}
	if s.server == nil || s.server.Data == nil {
		return nil
	}
	reputation, found, err := s.server.Data.Reputation(factionID, s.player.Race, s.player.Class)
	if err != nil || !found || reputation.ReputationList < 0 {
		return nil
	}
	s.player.Reputations = append(s.player.Reputations, playerReputation{FactionID: factionID, ListID: uint32(reputation.ReputationList), Base: reputation.BaseStanding, Flags: reputation.DefaultFlags})
	return &s.player.Reputations[len(s.player.Reputations)-1]
}

// saveReputation is one needSave leg of ReputationMgr::SaveToDB
// (ReputationMgr.cpp:577-603), written at the change instead of at logout.
func (s *session) saveReputation(ctx context.Context, state playerReputation) {
	if s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_reputation (guid, faction, standing, flags) VALUES (?, ?, ?, ?)", s.playerGUID, state.FactionID, state.Standing, state.Flags); err != nil {
		s.debug("reputation save failed", "account", s.accountName, "faction", state.FactionID, "error", err)
	}
}

// sendReputationState mirrors ReputationMgr::SendState
// (ReputationMgr.cpp:177-209): the given faction first, then every other
// faction still marked for sending, in reputation list order.
func (s *session) sendReputationState(faction *playerReputation) {
	if s == nil || s.player == nil {
		return
	}
	states := make([]playerReputation, 0, 1)
	for i := range s.player.Reputations {
		state := &s.player.Reputations[i]
		if state.NeedSend && (faction == nil || state.ListID != faction.ListID) {
			states = append(states, *state)
		}
		state.NeedSend = false
	}
	sort.Slice(states, func(i, j int) bool { return states[i].ListID < states[j].ListID })
	if faction != nil {
		states = append([]playerReputation{*faction}, states...)
	}
	increased := s.reputationIncreased
	s.reputationIncreased = false
	_ = s.write(uint16(protocol.OpcodeSMSG_SET_FACTION_STANDING), buildFactionStandingState(states, increased), true)
}

// markFactionVisible mirrors ReputationMgr::SetVisible(FactionState*)
// (ReputationMgr.cpp:445-463) and reports whether the flag changed.
func (s *session) markFactionVisible(state *playerReputation) bool {
	if factionVisibleGated(state.Flags) || state.Flags&factionFlagVisible != 0 {
		return false
	}
	state.Flags |= factionFlagVisible
	state.NeedSend = true
	s.sendFactionVisiblePacket(state.ListID)
	return true
}

// markFactionAtWar mirrors ReputationMgr::SetAtWar(FactionState*, bool)
// (ReputationMgr.cpp:478-495); the peace-forced gate ranks the raw standing.
func markFactionAtWar(state *playerReputation, atWar bool) bool {
	if atWar && state.Flags&factionFlagPeaceForced != 0 && state.Flags&factionFlagRival == 0 && reputationRank(int64(state.Standing)) > 0 {
		return false
	}
	if (state.Flags&factionFlagAtWar != 0) == atWar {
		return false
	}
	state.Flags ^= factionFlagAtWar
	state.NeedSend = true
	return true
}

// markFactionInactive mirrors ReputationMgr::SetInactive(FactionState*, bool)
// (ReputationMgr.cpp:506-523).
func markFactionInactive(state *playerReputation, inactive bool) bool {
	if inactive && (state.Flags&(factionFlagInvisibleForced|factionFlagHidden) != 0 || state.Flags&factionFlagVisible == 0) {
		return false
	}
	if (state.Flags&factionFlagInactive != 0) == inactive {
		return false
	}
	state.Flags ^= factionFlagInactive
	state.NeedSend = true
	return true
}

// setOneFactionReputation mirrors ReputationMgr::SetOneFactionReputation
// (ReputationMgr.cpp:374-422): no hook, no spillover, no standing packet.
func (s *session) setOneFactionReputation(ctx context.Context, factionID uint32, standing int32, incremental bool) bool {
	state := s.reputationState(factionID)
	if state == nil {
		return false
	}
	total := totalReputationStanding(*state)
	if incremental {
		standing = s.reputationGainFold(standing) + total
	}
	standing = min(max(standing, -42000), 42999)
	oldRank, newRank := reputationRank(int64(total)), reputationRank(int64(standing))
	state.Standing = standing - state.Base
	state.NeedSend = true
	s.markFactionVisible(state)
	if newRank <= 1 {
		markFactionAtWar(state, true)
	}
	if newRank > oldRank {
		s.reputationIncreased = true
	}
	s.saveReputation(ctx, *state)
	s.questReputationChanged(ctx, factionID)
	s.fireReputationCriteria(factionID, standing)
	return true
}

// setReputation mirrors ReputationMgr::SetReputation
// (ReputationMgr.cpp:300-372): hook, spillover, the faction itself unless
// spillOverOnly, then one standing packet led by that faction.
func (s *session) setReputation(ctx context.Context, factionID uint32, standing int32, incremental, spillOverOnly bool) {
	if s == nil || s.player == nil || factionID == 0 {
		return
	}
	standing = s.fireReputationChangeHook(ctx, factionID, standing, incremental)
	s.applyReputationSpillover(ctx, factionID, standing, incremental)
	if s.reputationState(factionID) == nil {
		return
	}
	if !spillOverOnly {
		s.setOneFactionReputation(ctx, factionID, standing, incremental)
	}
	s.sendReputationState(s.reputationState(factionID))
}

// reputationStanding mirrors ReputationMgr::GetReputation
// (ReputationMgr.cpp:119): base reputation plus recorded standing for the
// faction, 0 when the faction has no recorded state.
func (s *session) reputationStanding(factionID uint32) int32 {
	if s == nil || s.player == nil || factionID == 0 {
		return 0
	}
	for i := range s.player.Reputations {
		if s.player.Reputations[i].FactionID == factionID {
			return totalReputationStanding(s.player.Reputations[i])
		}
	}
	return 0
}

const (
	factionFlagAtWar           uint8 = 0x02
	factionFlagHidden          uint8 = 0x04
	factionFlagInvisibleForced uint8 = 0x08
	factionFlagPeaceForced     uint8 = 0x10
	factionFlagInactive        uint8 = 0x20
	factionFlagRival           uint8 = 0x40
	factionFlagSpecial         uint8 = 0x80
	factionFlagVisible         uint8 = 0x01
)

const (
	spellAuraModReputationGain        = 156 // SPELL_AURA_MOD_REPUTATION_GAIN (SpellAuraDefines.h:236)
	spellAuraModFactionReputationGain = 190 // SPELL_AURA_MOD_FACTION_REPUTATION_GAIN (SpellAuraDefines.h:270)
)

// reputationGainPctMod mirrors Player::CalculateReputationGain's aura fold
// (Player.cpp:6653-6659): the live 156 modifier plus, when
// includeFactionSpecific is set, the faction-specific 190 modifier whose
// effect MiscValue names this faction. C++ gates 190 to kills
// ("faction specific auras only seem to apply to kills"); spell and quest
// sources fold 156 only, while the battleground team-reward arm applies
// both (Battleground.cpp:640-658, AddPct twice). C++ applies it as
// percent = 100 + repMod for gains, 100 - repMod for losses (CalculatePct
// at the end). The low-level rate and RepRewardRate legs live in the
// per-source calculators (kill, quest, spell), not here: this fold is the
// aura leg only, shared by all of them plus the battleground arm.
func (s *session) reputationGainPctMod(factionID uint32, includeFactionSpecific bool) (mod int32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	// Both legs run through the same-effect-gated folds: the generic 156
	// gain via the unmasked total, the faction-specific 190 gain via the
	// ByMiscValue total (Unit.cpp:4977-4985).
	mod = s.totalAuraModifier(spellAuraModReputationGain)
	if includeFactionSpecific {
		mod += s.totalAuraModifierByMiscValue(spellAuraModFactionReputationGain, int32(factionID))
	}
	return mod
}

// MergeReputationFlags replays ReputationMgr::LoadFromDB's flag fold
// (ReputationMgr.cpp:540-573) over the DB flags. totalStanding is the
// client-visible total (base + raw); rawStanding is the raw
// FactionState::Standing (DB column, base excluded). The peace-forced
// war-declaration gate (SetAtWar, ReputationMgr.cpp:478-484) ranks the RAW
// standing, while the hostile auto-war arm ranks the total via GetRank —
// the two gates must not share one rank input.
func MergeReputationFlags(defaultFlags, databaseFlags uint8, totalStanding, rawStanding int32) uint8 {
	flags := defaultFlags
	if databaseFlags&factionFlagVisible != 0 && (flags&(factionFlagInvisibleForced|factionFlagHidden) == 0 || flags&factionFlagSpecial != 0) {
		flags |= factionFlagVisible
	}
	if databaseFlags&factionFlagInactive != 0 && flags&(factionFlagInvisibleForced|factionFlagHidden) == 0 && flags&factionFlagVisible != 0 {
		flags |= factionFlagInactive
	}
	rawRank := reputationRank(int64(rawStanding))
	canDeclareWar := flags&factionFlagPeaceForced == 0 || flags&factionFlagRival != 0 || rawRank == 0
	if databaseFlags&factionFlagAtWar != 0 && canDeclareWar {
		flags |= factionFlagAtWar
	} else if databaseFlags&factionFlagAtWar == 0 && flags&factionFlagVisible != 0 {
		flags &^= factionFlagAtWar
	}
	if reputationRank(int64(totalStanding)) <= 1 && canDeclareWar {
		flags |= factionFlagAtWar
	}
	return flags
}

func (s *session) applyStartAllReputation(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	factions := []uint32{942, 935, 936, 1011, 970, 967, 989, 932, 934, 1038, 1077, 1106, 1104, 1090, 1098, 1156, 1073, 1105, 1119, 1091}
	if teamForRace(s.player.Race) == 0 {
		factions = append(factions, 72, 47, 69, 930, 730, 978, 54, 946, 1037, 1068, 1126, 1094, 1050)
	} else {
		factions = append(factions, 76, 68, 81, 911, 729, 941, 530, 947, 1052, 1067, 1124, 1064, 1085)
	}
	s.reputationLoading = true
	for _, factionID := range factions {
		s.setOneFactionReputation(ctx, factionID, 42999, false)
	}
	s.reputationLoading = false
	s.sendReputationState(nil)
}

func buildFactionStandingState(reputations []playerReputation, increased bool) []byte {
	packet := protocol.NewBuffer(13 + len(reputations)*8)
	packet.WriteF32(0)
	if increased {
		packet.WriteU8(1)
	} else {
		packet.WriteU8(0)
	}
	packet.WriteU32(uint32(len(reputations)))
	for _, reputation := range reputations {
		packet.WriteU32(reputation.ListID)
		packet.WriteU32(uint32(reputation.Standing))
	}
	return packet.Bytes()
}

// handleSetWatchedFaction mirrors WorldSession::HandleSetWatchedFactionOpcode
// (CharacterHandler.cpp): read the reputation list index and store it in
// PLAYER_FIELD_WATCHED_FACTION_INDEX, pushing the field change to the owning
// client as a values update.
func (s *session) handleSetWatchedFaction(payload []byte) bool {
	if !s.playerLoaded || s.player == nil {
		return true
	}
	reader := protocol.NewReader(payload)
	fact, err := reader.ReadU32()
	if err != nil {
		return true // truncated: drop, do not close
	}
	s.player.WatchedFaction = fact
	packet, err := s.server.buildPlayerValuesUpdate(s.playerGUID, map[int]uint32{unitFieldWatchedFaction: fact})
	if err != nil {
		s.debug("watched faction values update build failed", "account", s.accountName, "error", err)
		return true
	}
	_ = s.write(packet.Opcode, packet.Payload.Bytes(), true)
	return true
}

// handleSetFactionInactive mirrors WorldSession::HandleSetFactionInactiveOpcode
// plus ReputationMgr::SetInactive: toggle FACTION_FLAG_INACTIVE on the faction
// matching the reputation list ID. Hidden, forced-invisible, or not-yet-visible
// factions cannot be inactivated, and already-matching states are ignored. The
// flag is persisted immediately like the at-war toggle and only reaches the
// client through SMSG_INITIALIZE_FACTIONS on the next login, matching the
// reference where SendState carries standing but never flags.
func (s *session) handleSetFactionInactive(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 5 {
		return true
	}
	reader := protocol.NewReader(payload)
	listID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	inactive, err := reader.ReadU8()
	if err != nil {
		return true
	}
	for index := range s.player.Reputations {
		reputation := &s.player.Reputations[index]
		if reputation.ListID != listID {
			continue
		}
		if markFactionInactive(reputation, inactive != 0) {
			s.saveReputation(ctx, *reputation)
			s.debug("faction inactive state changed", "account", s.accountName, "faction", reputation.FactionID, "inactive", inactive != 0)
		}
		return true
	}
	return true
}

func (s *session) handleSetFactionAtWar(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 5 {
		return true
	}
	reader := protocol.NewReader(payload)
	listID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	flag, err := reader.ReadU8()
	if err != nil {
		return true
	}
	for index := range s.player.Reputations {
		reputation := &s.player.Reputations[index]
		if reputation.ListID != listID {
			continue
		}
		// ReputationMgr::SetAtWar(RepListID, bool) (ReputationMgr.cpp:465-476):
		// always-invisible or hidden factions cannot change war state. The
		// change stays pending until the next SendState.
		if reputation.Flags&(factionFlagInvisibleForced|factionFlagHidden) == 0 && markFactionAtWar(reputation, flag != 0) {
			s.saveReputation(ctx, *reputation)
			s.debug("faction war state changed", "account", s.accountName, "faction", reputation.FactionID, "at_war", flag != 0)
		}
		return true
	}
	return true
}

// sendFactionVisiblePacket mirrors ReputationMgr::SendVisible
// (ReputationMgr.cpp:445-460): SMSG_SET_FACTION_VISIBLE carries the
// faction's ReputationList id. Called on the SetVisible transition inside
// SetOneFactionReputation, before the standing packet SendState sends.
func (s *session) sendFactionVisiblePacket(listID uint32) {
	if s.reputationLoading {
		return
	}
	packet := protocol.NewBuffer(4)
	packet.WriteU32(listID)
	_ = s.write(uint16(protocol.OpcodeSMSG_SET_FACTION_VISIBLE), packet.Bytes(), true)
}

// factionVisibleGated mirrors the SetVisible gate (ReputationMgr.cpp:445-460):
// always-invisible or hidden factions can never be made visible, except
// when flagged SPECIAL.
func factionVisibleGated(flags uint8) bool {
	return flags&(factionFlagInvisibleForced|factionFlagHidden) != 0 && flags&factionFlagSpecial == 0
}

// fireReputationCriteria mirrors the criteria arms of
// SetOneFactionReputation (ReputationMgr.cpp:405-410) as dispatched by
// AchievementMgr::UpdateAchievementCriteria: GAIN_REPUTATION sets the
// faction's standing when positive, while the honored/revered/exalted arms
// set the absolute counts of factions at each rank and KNOWN_FACTIONS
// sets the absolute visible-faction count (AchievementMgr.cpp:967-1020).
// The counts are absolute, not per-gain increments: C++ SetCriteriaProgress
// rewrites the count, so repeated gains at the same rank must not inflate it.
func (s *session) fireReputationCriteria(factionID uint32, totalStanding int32) {
	if s == nil || s.player == nil {
		return
	}
	if totalStanding > 0 {
		s.setAchievementCriteria(criteriaTypeGainReputation, factionID, uint32(totalStanding))
	}
	var honored, revered, exalted, visible uint32
	for _, rep := range s.player.Reputations {
		total := totalReputationStanding(rep)
		if rep.Flags&factionFlagVisible != 0 {
			visible++
		}
		if total >= 9000 {
			honored++
		}
		if total >= 21000 {
			revered++
		}
		if total >= 42000 {
			exalted++
		}
	}
	s.setAchievementCriteria(criteriaTypeHonoredRep, 0, honored)
	s.setAchievementCriteria(criteriaTypeReveredRep, 0, revered)
	s.setAchievementCriteria(criteriaTypeExaltedRep, 0, exalted)
	s.setAchievementCriteria(criteriaTypeKnownFactions, 0, visible)
}

// giveReputation is one player's leg of Battleground::RewardReputationToTeam
// (Battleground.cpp:640-658): the generic then the faction-specific gain
// modifier, each applied to the running amount, then ModifyReputation.
func (s *session) giveReputation(ctx context.Context, factionID uint32, amount int32) {
	if s.player == nil || factionID == 0 || !s.spellFactionEntryExists(factionID) {
		return
	}
	amount += int32(float32(amount) * float32(s.totalAuraModifier(spellAuraModReputationGain)) / 100)
	amount += int32(float32(amount) * float32(s.totalAuraModifierByMiscValue(spellAuraModFactionReputationGain, int32(factionID))) / 100)
	s.addReputationAmount(ctx, factionID, amount)
}

// calculateSpellReputationGain mirrors Player::CalculateReputationGain
// (Player.cpp:6651-6726) for REPUTATION_SOURCE_SPELL: the 156 aura modifier
// folds into percent (the kill-only 190 modifier never does), the low-level
// rate is 1.0 for this source, a zero or negative percent grants nothing,
// the spell_rate column folds next (a zero rate disables the gain), and
// the recruit-a-friend bonus never folds for spells.
func (s *session) calculateSpellReputationGain(ctx context.Context, factionID uint32, rep int32) int32 {
	percent := float32(100)
	if mod := s.reputationGainPctMod(factionID, false); mod != 0 {
		if rep > 0 {
			percent += float32(mod)
		} else {
			percent -= float32(mod)
		}
	}
	if percent <= 0 {
		return 0
	}
	var ok bool
	if percent, ok = s.applyRepRewardRate(ctx, factionID, repSourceSpell, percent); !ok {
		return 0
	}
	return int32(float32(rep) * percent / 100)
}

// giveSpellReputation is the Spell::EffectReputation sink
// (SpellEffects.cpp:4349-4368): CalculateReputationGain with the spell
// source, then ModifyReputation through the shared incremental sink.
func (s *session) giveSpellReputation(ctx context.Context, factionID uint32, amount int32) {
	if s.player == nil || factionID == 0 {
		return
	}
	s.addReputationAmount(ctx, factionID, s.calculateSpellReputationGain(ctx, factionID, amount))
}

// reputationGainFold mirrors the incremental arm of
// ReputationMgr::SetOneFactionReputation (ReputationMgr.cpp:384):
// an incremental delta is scaled by Rate.Reputation.Gain with C++
// float rounding (floor(x*rate + 0.5)) before it joins the old total.
// The absolute arm never folds; at the default 1.0 the fold is identity.
func (s *session) reputationGainFold(amount int32) int32 {
	rate := float32(1)
	if s != nil && s.server != nil {
		rate = float32(s.server.Config.ReputationGainRate)
	}
	return int32(math.Floor(float64(float32(amount)*rate + 0.5)))
}

// addReputationAmount is ReputationMgr::ModifyReputation
// (ReputationMgr.h:123): the incremental SetReputation.
func (s *session) addReputationAmount(ctx context.Context, factionID uint32, amount int32) {
	s.setReputation(ctx, factionID, amount, true, false)
}

// setReputationStanding is ReputationMgr::SetReputation(FactionEntry const*,
// int32) (ReputationMgr.h:119): the absolute SetReputation.
func (s *session) setReputationStanding(ctx context.Context, factionID uint32, target int32) {
	s.setReputation(ctx, factionID, target, false, false)
}

// repSpilloverTemplate is one row of the world `reputation_spillover_template`
// table (ObjectMgr::LoadReputationSpilloverTemplate, ObjectMgr.cpp:8053):
// up to 4 spillover factions, each with a rate and a rank cap.
type repSpilloverTemplate struct {
	faction [4]uint32
	rate    [4]float32
	rank    [4]uint32
}

// loadRepSpilloverTemplate mirrors the C++ loader's validation
// (ObjectMgr.cpp:8074-8136): the main faction must exist in Faction.dbc
// with a parent faction, and every non-zero spillover faction must exist
// with a reputation list and a rank below 8; any invalid slot drops the
// whole template, and a missing row means no template at all. The table is
// read per call, so `.reload reputation_spillover_template` takes effect
// on the next reputation change without a cache to invalidate.
func (s *session) loadRepSpilloverTemplate(ctx context.Context, factionID uint32) (*repSpilloverTemplate, bool) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil, false
	}
	parent, found, err := s.server.Data.FactionParent(factionID)
	if err != nil || !found || parent.ParentID == 0 {
		return nil, false
	}
	var faction, rank [4]int64
	var rate [4]float64
	err = s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT faction1, rate_1, rank_1, faction2, rate_2, rank_2, faction3, rate_3, rank_3, faction4, rate_4, rank_4 FROM reputation_spillover_template WHERE faction = ?`, factionID).Scan(
		&faction[0], &rate[0], &rank[0], &faction[1], &rate[1], &rank[1], &faction[2], &rate[2], &rank[2], &faction[3], &rate[3], &rank[3])
	if err != nil {
		return nil, false
	}
	template := &repSpilloverTemplate{}
	for i := 0; i < 4; i++ {
		if faction[i] == 0 {
			continue
		}
		rep, found, repErr := s.server.Data.Reputation(uint32(faction[i]), s.player.Race, s.player.Class)
		if repErr != nil || !found || rep.ReputationList < 0 || rank[i] >= 8 {
			return nil, false
		}
		template.faction[i] = uint32(faction[i])
		template.rate[i] = float32(rate[i])
		template.rank[i] = uint32(rank[i])
	}
	return template, true
}

// repSource names the Player::CalculateReputationGain source arms
// (Player.cpp:6651-6726); the reward-rate row picks its column by source.
type repSource int

const (
	repSourceKill repSource = iota
	repSourceQuest
	repSourceDailyQuest
	repSourceWeeklyQuest
	repSourceMonthlyQuest
	repSourceRepeatableQuest
	repSourceSpell
)

// repRewardRate is one row of the world `reputation_reward_rate` table
// (ObjectMgr::LoadReputationRewardRate, ObjectMgr.cpp:7893; RepRewardRate,
// ObjectMgr.h:757).
type repRewardRate struct {
	quest           float32
	questDaily      float32
	questWeekly     float32
	questMonthly    float32
	questRepeatable float32
	creature        float32
	spell           float32
}

// rateFor returns the row's column for the source. C++ initializes the
// picked rate to 0.0 before the switch (Player.cpp:6685), so an unknown
// source reads 0 and the caller returns 0, matching the C++ fallthrough.
func (r *repRewardRate) rateFor(source repSource) float32 {
	switch source {
	case repSourceKill:
		return r.creature
	case repSourceQuest:
		return r.quest
	case repSourceDailyQuest:
		return r.questDaily
	case repSourceWeeklyQuest:
		return r.questWeekly
	case repSourceMonthlyQuest:
		return r.questMonthly
	case repSourceRepeatableQuest:
		return r.questRepeatable
	case repSourceSpell:
		return r.spell
	default:
		return 0
	}
}

// loadRepRewardRate mirrors the C++ loader's validation
// (ObjectMgr.cpp:7916-7971): the faction must exist in Faction.dbc and no
// rate may be negative; any failure drops the whole row, and a missing row
// means no reward rate at all. The table is read per call, so `.reload
// reputation_reward_rate` takes effect on the next reputation change
// without a cache to invalidate.
func (s *session) loadRepRewardRate(ctx context.Context, factionID uint32) (*repRewardRate, bool) {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil, false
	}
	if !s.spellFactionEntryExists(factionID) {
		return nil, false
	}
	var rate repRewardRate
	err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT quest_rate, quest_daily_rate, quest_weekly_rate, quest_monthly_rate, quest_repeatable_rate, creature_rate, spell_rate FROM reputation_reward_rate WHERE faction = ?`, factionID).Scan(
		&rate.quest, &rate.questDaily, &rate.questWeekly, &rate.questMonthly, &rate.questRepeatable, &rate.creature, &rate.spell)
	if err != nil {
		return nil, false
	}
	if rate.quest < 0 || rate.questDaily < 0 || rate.questWeekly < 0 || rate.questMonthly < 0 || rate.questRepeatable < 0 || rate.creature < 0 || rate.spell < 0 {
		return nil, false
	}
	return &rate, true
}

// applyRepRewardRate folds a reward-rate row into percent in C++ order
// (Player.cpp:6688-6721): a zero rate disables the gain outright, any
// other rate multiplies percent. It reports false when the gain is
// disabled, so callers return 0 without further folds.
func (s *session) applyRepRewardRate(ctx context.Context, factionID uint32, source repSource, percent float32) (float32, bool) {
	rate, ok := s.loadRepRewardRate(ctx, factionID)
	if !ok {
		return percent, true
	}
	picked := rate.rateFor(source)
	if picked <= 0 {
		return 0, false
	}
	return percent * picked, true
}

// applyReputationSpillover mirrors ReputationMgr::SetReputation's spillover
// legs (ReputationMgr.cpp:302-358), run before the main-faction write.
// standing is the hook-rewritten value: a delta when incremental, an
// absolute target otherwise. A DB template overrides the DBC parent model
// entirely: each slot spills int32(standing * rate) while the target's
// current rank is at or below the slot's rank cap. Otherwise the DBC arm
// spills to the faction's sub-factions (factions whose parent is this
// faction); with no sub-factions, a faction with a parent and a non-zero
// outgoing mod spills to the parent only when the parent's own row is
// flagged SPECIAL, and otherwise to the parent's other sub-factions
// ("sisters"). Each sister is skipped when its current rank exceeds its
// incoming cap, and a zero spill is skipped on the incremental path but
// still writes on the absolute path. Rank gates read pre-spillover totals,
// matching C++ GetRank on the untouched states.
func (s *session) applyReputationSpillover(ctx context.Context, factionID uint32, standing int32, incremental bool) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	if template, ok := s.loadRepSpilloverTemplate(ctx, factionID); ok {
		for i := 0; i < 4; i++ {
			if template.faction[i] == 0 {
				continue
			}
			if reputationRank(int64(s.reputationStanding(template.faction[i]))) <= template.rank[i] {
				s.setOneFactionReputation(ctx, template.faction[i], int32(float32(standing)*template.rate[i]), incremental)
			}
		}
		return
	}
	parent, found, err := s.server.Data.FactionParent(factionID)
	if err != nil || !found {
		return
	}
	spillOut := float32(standing)
	members, err := s.server.Data.FactionTeamMembers(factionID)
	if err != nil {
		return
	}
	if len(members) == 0 && parent.ParentID != 0 && parent.ModOut != 0 {
		spillOut *= parent.ModOut
		specialParent := false
		for i := range s.player.Reputations {
			if s.player.Reputations[i].FactionID == parent.ParentID && s.player.Reputations[i].Flags&factionFlagSpecial != 0 {
				specialParent = true
				break
			}
		}
		if specialParent {
			s.setOneFactionReputation(ctx, parent.ParentID, int32(spillOut), incremental)
			return
		}
		members, err = s.server.Data.FactionTeamMembers(parent.ParentID)
		if err != nil {
			return
		}
	}
	for _, member := range members {
		if member == factionID {
			continue
		}
		memberParent, found, err := s.server.Data.FactionParent(member)
		if err != nil || !found {
			continue
		}
		if reputationRank(int64(s.reputationStanding(member))) > memberParent.CapIn {
			continue
		}
		spill := int32(spillOut * memberParent.ModIn)
		if spill != 0 || !incremental {
			s.setOneFactionReputation(ctx, member, spill, incremental)
		}
	}
}

// questReputationChanged mirrors Player::ReputationChanged
// (Player.cpp:16889-16915): a standing change re-scans the quest log for
// quests with a matching RepObjectiveFaction/Value objective. An
// incomplete quest whose threshold is now met completes (gated by
// CanCompleteQuest); a complete quest that fell below its threshold flips
// back via IncompleteQuest. Player::ReputationChanged2 (Player.cpp:16917)
// is dead in C++ — zero call sites tree-wide, and CanCompleteQuest checks
// the first rep objective only — so the Faction2 pair is not evaluated
// here.
func (s *session) questReputationChanged(ctx context.Context, factionID uint32) {
	if s == nil || s.player == nil || factionID == 0 || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return
	}
	wdb := s.server.WorldStore.DB
	standing := int64(s.reputationStanding(factionID))
	for slot := 0; slot < playerQuestLogSlots; slot++ {
		questID := s.player.QuestLog[slot].QuestID
		if questID == 0 {
			continue
		}
		var fac1, val1 int64
		if err := wdb.QueryRowContext(ctx, "SELECT COALESCE(RequiredFactionId1, 0), COALESCE(RequiredFactionValue1, 0) FROM quest_template WHERE ID = ?", questID).Scan(&fac1, &val1); err != nil {
			continue
		}
		if fac1 != int64(factionID) {
			continue
		}
		threshold := val1
		status, err := s.characterQuestStatus(ctx, questID)
		if err != nil {
			continue
		}
		switch status {
		case questStatusIncomplete:
			if standing >= threshold && s.canCompleteQuest(ctx, questID) {
				s.completeQuest(ctx, questID)
			}
		case questStatusComplete:
			if standing < threshold {
				s.incompleteQuest(ctx, questID)
			}
		}
	}
}

// setFactionVisible mirrors ReputationMgr::SetVisible(FactionEntry const*)
// (ReputationMgr.cpp:432-443). Callers: the reputation objective arms of
// Player::AddQuest (Player.cpp:15241-15247) and the gossip-hello NPC faction
// arm (NPCHandler.cpp:163).
func (s *session) setFactionVisible(ctx context.Context, factionID uint32) {
	if state := s.reputationState(factionID); state != nil && s.markFactionVisible(state) {
		s.saveReputation(ctx, *state)
	}
}

// spellFactionEntryExists mirrors the sFactionStore.LookupEntry gate in
// Spell::EffectReputation (SpellEffects.cpp:4359-4361): a reputation spell
// whose MiscValue names no Faction DBC entry grants nothing. A DBC load
// failure degrades to the old credit-anyway behavior rather than silently
// dropping reputation.
func (s *session) spellFactionEntryExists(factionID uint32) bool {
	if s == nil || s.server == nil || s.server.Data == nil {
		return true
	}
	file, err := s.server.Data.File("Faction")
	if err != nil || file == nil {
		return true
	}
	_, ok := file.Find(factionID)
	return ok
}

// reputationPriceDiscount mirrors Player::GetReputationPriceDiscount
// (Player.cpp:23674-23689): the vendor/repair price multiplier from the
// player's reputation rank with the NPC's faction template's faction — 1.0 at
// neutral and below, minus 5% per rank above neutral. The faction template id
// comes from creature_template resolved to its FactionTemplate.dbc faction; anything unresolvable keeps
// the 1.0 no-discount default.
func (s *session) reputationPriceDiscount(ctx context.Context, npcGUID uint64) float64 {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil ||
		s.server.WorldStore.DB == nil || s.server.Data == nil {
		return 1.0
	}
	entry := uint32((npcGUID >> 24) & 0x00FFFFFF)
	if entry == 0 {
		return 1.0
	}
	var templateID int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT faction FROM creature_template WHERE entry = ? LIMIT 1", entry).Scan(&templateID); err != nil || templateID <= 0 {
		return 1.0
	}
	return s.reputationDiscountForFactionTemplate(uint32(templateID))
}

// reputationDiscountForFactionTemplate mirrors
// Player::GetReputationPriceDiscount(FactionTemplateEntry const*)
// (Player.cpp:23679-23688): 1.0 at or below neutral, -5% per rank above.
// FlightPathMovementGenerator::LoadPath recomputes the discount from the
// stored flight-master faction template when a flight resumes after relog.
func (s *session) reputationDiscountForFactionTemplate(templateID uint32) float64 {
	const neutralRank = 3 // REP_NEUTRAL (SharedDefines.h:209-220)
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 1.0
	}
	ft, ok, err := s.server.Data.FactionTemplate(templateID)
	if err != nil || !ok || ft.Faction == 0 {
		return 1.0
	}
	var standing int64
	found := false
	for _, rep := range s.player.Reputations {
		if rep.FactionID == ft.Faction {
			standing = int64(totalReputationStanding(rep))
			found = true
			break
		}
	}
	if !found {
		return 1.0
	}
	rank := reputationRank(standing)
	if rank <= neutralRank {
		return 1.0
	}
	return 1.0 - 0.05*float64(rank-neutralRank)
}

// fireReputationChangeHook fires Eluna PLAYER_EVENT_ON_REPUTATION_CHANGE
// (15): Eluna::OnReputationChange (PlayerHooks.cpp:254) via
// ScriptMgr::OnPlayerReputationChange (ScriptMgr.cpp:2037). C++ pushes
// (player, factionId, standing, incremental) and lets each handler rewrite
// the standing through a numeric return — the chained-argument convention
// (ReplaceArgument), the same trigger as fireGiveXPHook. It returns the
// final standing the engine must apply.
func (s *session) fireReputationChangeHook(ctx context.Context, factionID uint32, standing int32, incremental bool) int32 {
	if s == nil || s.server == nil || s.server.Features == nil || s.server.Features.Scripts == nil {
		return standing
	}
	args := []any{scripting.PlayerEventReputationChange, s.luaPlayer(), factionID, standing, incremental}
	_, err := s.server.Features.Scripts.TriggerPlayerEventUpdated(ctx, scripting.PlayerEventReputationChange, args, func(returns []any) {
		if len(returns) == 0 {
			return
		}
		if n, ok := returns[0].(float64); ok {
			standing = int32(n)
			args[3] = standing
		}
	})
	if err != nil {
		s.debug("lua reputation-change hook failed", "account", s.accountName, "error", err)
	}
	return standing
}

// onkillReputation is one row of the world `creature_onkill_reputation` table
// (ObjectMgr::LoadReputationOnKill, ObjectMgr.cpp:7981), the ReputationOnKillEntry
// behind Player::RewardReputation(Unit*, float) (Player.cpp:6731).
type onkillReputation struct {
	repFaction1   uint32
	repFaction2   uint32
	maxCap1       uint8
	maxCap2       uint8
	repValue1     int32
	repValue2     int32
	teamDependent bool
}

// loadOnkillReputation fetches the kill-reputation row for a creature entry.
// Columns are named explicitly: the sqlite schema orders MaxStanding before
// IsTeamAward, unlike the C++ SELECT position list, so positional reads would
// cross the streams.
func loadOnkillReputation(ctx context.Context, db *sql.DB, creatureEntry uint32) (*onkillReputation, bool) {
	if db == nil || creatureEntry == 0 {
		return nil, false
	}
	var rep onkillReputation
	var teamDependent int64
	err := db.QueryRowContext(ctx, `SELECT RewOnKillRepFaction1, RewOnKillRepFaction2,
		MaxStanding1, MaxStanding2, RewOnKillRepValue1, RewOnKillRepValue2, TeamDependent
		FROM creature_onkill_reputation WHERE creature_id = ?`, creatureEntry).Scan(
		&rep.repFaction1, &rep.repFaction2, &rep.maxCap1, &rep.maxCap2,
		&rep.repValue1, &rep.repValue2, &teamDependent)
	if err != nil {
		return nil, false
	}
	rep.teamDependent = teamDependent != 0
	return &rep, true
}

// championingSpellFactions maps the tabard championing dummy-aura spells to
// their factions (AuraEffect::HandleAuraDummy, SpellAuraEffects.cpp:4599:
// apply sets m_ChampioningFaction, remove clears it).
var championingSpellFactions = map[uint32]uint32{
	57819: 1106, // Argent Crusade
	57820: 1098, // Knights of the Ebon Blade
	57821: 1090, // Kirin Tor
	57822: 1091, // The Wyrmrest Accord
}

// championingFaction resolves Player::GetChampioningFaction for the kill-
// reputation arm (Player.cpp:6743-6754): one of the championing auras must be
// live on the player, the kill must happen in a non-raid dungeon, and the
// LFG dungeon entry for the map+difficulty must target level 80
// (GetLFGDungeon, DBCStores.cpp:910 — first match wins).
func (s *session) championingFaction(targetMapID uint32) uint32 {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return 0
	}
	var faction uint32
	for spellID, fac := range championingSpellFactions {
		if s.hasAura(spellID) {
			faction = fac
			break
		}
	}
	if faction == 0 {
		return 0
	}
	mapInfo, found, err := s.server.Data.Map(targetMapID)
	if err != nil || !found || !mapInfo.IsNonRaidDungeon() {
		return 0
	}
	dungeons, err := s.server.Data.LFGDungeons()
	if err != nil {
		return 0
	}
	difficulty := uint32(s.player.DungeonDifficulty)
	for _, d := range dungeons {
		if d.MapID == int32(targetMapID) && d.Difficulty == difficulty {
			if d.TargetLevel == 80 {
				return faction
			}
			return 0
		}
	}
	return 0
}

// calculateKillReputationGain mirrors Player::CalculateReputationGain
// (Player.cpp:6651-6726) for REPUTATION_SOURCE_KILL, in C++ order: the 156
// aura modifier folds into percent, plus the faction-specific 190 modifier
// which C++ gates to kills; the low-level kill rate (World.cpp:562,
// "Rate.Reputation.LowLevel.Kill", default 1.0) multiplies percent only
// when the victim's level is at or below the player's gray level; a zero
// or negative percent grants nothing; the creature_rate column folds next
// (a zero rate disables the gain); the recruit-a-friend bonus folds last
// for every source except SPELL (the kill path is SOURCE_KILL).
func (s *session) calculateKillReputationGain(ctx context.Context, factionID uint32, rep int32, mobLevel uint32) int32 {
	percent := float32(100)
	if mod := s.reputationGainPctMod(factionID, true); mod != 0 {
		if rep > 0 {
			percent += float32(mod)
		} else {
			percent -= float32(mod)
		}
	}
	killRate := float32(1)
	playerLevel := uint32(0)
	if s != nil {
		if s.player != nil {
			playerLevel = uint32(s.player.Level)
		}
		if s.server != nil {
			killRate = float32(s.server.Config.ReputationLowLevelKillRate)
		}
	}
	if killRate != 1 && mobLevel <= grayLevel(playerLevel) {
		percent *= killRate
	}
	if percent <= 0 {
		return 0
	}
	var ok bool
	if percent, ok = s.applyRepRewardRate(ctx, factionID, repSourceKill, percent); !ok {
		return 0
	}
	if s.getsRecruitAFriendBonus(false) {
		percent *= 1 + float32(s.server.Config.ReputationRecruitAFriendBonusRate)
	}
	return int32(float32(rep) * percent / 100)
}

// rewardKillReputation mirrors Player::RewardReputation(Unit* victim, float
// rate) (Player.cpp:6731-6779): each configured faction arm is gated on
// TeamDependent, scaled by CalculateReputationGain and the group rate
// (int32 truncation like C++'s int32(donerep * rate)), and skipped when the
// faction DBC row is missing. A rank past ReputationMaxCap flips
// ModifyReputation's spillOverOnly arm (Player.cpp:6765), which updates
// only spillover and never the faction itself.
func (s *session) rewardKillReputation(ctx context.Context, rep *onkillReputation, mobLevel uint32, rate float32, targetMapID uint32) {
	if s == nil || s.player == nil || s.server == nil || rep == nil {
		return
	}
	// Player::RewardReputation(Unit*, float) (Player.cpp:6760) reads
	// GetTeam(), i.e. m_team, so a SetFactionForRace override
	// (Player.cpp:6636) flips the TeamDependent arms.
	team := effectiveTeamFor(s.player)
	championing := s.championingFaction(targetMapID)
	grant := func(repFaction uint32, repValue int32, maxCap uint8, teamOK bool) {
		if repFaction == 0 || !teamOK {
			return
		}
		faction := repFaction
		if championing != 0 {
			faction = championing
		}
		gain := s.calculateKillReputationGain(ctx, faction, repValue, mobLevel)
		gain = int32(float32(gain) * rate)
		if !s.spellFactionEntryExists(faction) {
			return
		}
		s.setReputation(ctx, faction, gain, true, reputationRank(int64(s.reputationStanding(faction))) > uint32(maxCap))
	}
	grant(rep.repFaction1, rep.repValue1, rep.maxCap1, !rep.teamDependent || team == 0)
	grant(rep.repFaction2, rep.repValue2, rep.maxCap2, !rep.teamDependent || team == 1)
}
