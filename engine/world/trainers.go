package world

import (
	"context"
	"database/sql"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type trainerSpellRecord struct {
	SpellID       uint32
	ServiceState  uint8
	Cost          uint32
	TalentCost    uint32
	PrimaryProf   uint32
	ReqLevel      uint8
	ReqSkill      uint32
	ReqSkillValue uint32
	ReqSpell      uint32
	ReqSpellChain uint32
	ReqSpell3     uint32
}

const unitNPCFlagTrainer uint32 = 0x00000010 // C++ UNIT_NPC_FLAG_TRAINER (UnitDefines.h:190); HandleTrainerListOpcode/HandleTrainerBuySpellOpcode pass exactly this mask, not the 0x20/0x40 class/profession variants

// SpellVisualKit food/drink kits (SharedDefines.h:379-382).
const (
	spellVisualKitFood  uint32 = 406 // SPELL_VISUAL_KIT_FOOD
	spellVisualKitDrink uint32 = 438 // SPELL_VISUAL_KIT_DRINK
)

// buildPlaySpellVisualPacket / buildPlaySpellImpactPacket are the
// Unit::SendPlaySpellVisual / SendPlaySpellImpact packet twins
// (Unit.cpp:12317-12333): the unit GUID plus the SpellVisualKit.dbc
// index. The visual goes to the unit's visible set including self
// (SendMessageToSet true); the impact to the set without self
// (SendMessageToSet false) — the callers choose the set, the builders
// only lay out the 12 bytes.
func buildPlaySpellVisualPacket(guid uint64, visualKit uint32) []byte {
	buf := protocol.NewBuffer(12)
	buf.WriteU64(guid)
	buf.WriteU32(visualKit)
	return buf.Bytes()
}

func buildPlaySpellImpactPacket(guid uint64, visualKit uint32) []byte {
	buf := protocol.NewBuffer(12)
	buf.WriteU64(guid)
	buf.WriteU32(visualKit)
	return buf.Bytes()
}

func (s *session) handleTrainerList(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 8 {
		return true
	}
	reader := protocol.NewReader(payload)
	trainerGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	return s.sendTrainerList(ctx, trainerGUID)
}

func (s *session) sendTrainerList(ctx context.Context, trainerGUID uint64) bool {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return true
	}
	if !s.canInteractWithNPC(ctx, trainerGUID, uint64(unitNPCFlagTrainer)) {
		return true
	}
	// NPCHandler.cpp:105-108 (SendTrainerList) — listing a trainer's spells strips a faked death.
	s.removeFakeDeath()
	var creatureEntry uint32
	if creature := s.luaCreature(ctx, trainerGUID); creature != nil {
		creatureEntry = objectUint32OrZero(creature, "Entry")
	}
	if creatureEntry == 0 {
		creatureEntry = uint32((trainerGUID >> 24) & 0x00FFFFFF)
	}
	if creatureEntry == 0 && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		spawnGUID := uint32(trainerGUID & 0x00FFFFFF)
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", spawnGUID).Scan(&creatureEntry)
	}

	// C++ Trainer::SendSpells / Trainer::TeachSpell: MoneyCost is scaled by the
	// reputation discount (int32(MoneyCost * reputationDiscount), truncation)
	discount := s.vendorReputationPriceDiscount(ctx, creatureEntry)

	var spells []trainerSpellRecord
	greeting := "Hello! Ready for some training?"
	var trainerType uint32 = 0

	// 1. Resolve trainer & validate for player
	var trainerID, tType, tReq int64
	var greet sql.NullString
	foundTrainer := false
	err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT t.Id, COALESCE(t.Type, 0), COALESCE(t.Requirement, 0), COALESCE(t.Greeting, 'Hello! Ready for some training?')
		FROM trainer AS t
		WHERE t.Id IN (SELECT TrainerId FROM creature_default_trainer WHERE CreatureId = ?)
		LIMIT 1`, creatureEntry).Scan(&trainerID, &tType, &tReq, &greet)
	if err == nil {
		foundTrainer = true
		if greet.Valid && greet.String != "" {
			greeting = greet.String
		}
		trainerType = uint32(tType)

		// Check if trainer is valid for player (TrinityCore: if (!IsTrainerValidForPlayer(player)) return;)
		if !s.isTrainerValidForPlayer(uint32(tType), uint32(tReq)) {
			s.debug("trainer not valid for player", "account", s.accountName, "trainer", trainerGUID, "type", tType, "req", tReq)
			return true
		}
		type rawSpell struct {
			spellID       uint32
			moneyCost     uint32
			reqSkill      uint32
			reqSkillValue uint32
			reqLevel      uint8
			reqAb1        uint32
			reqAb2        uint32
			reqAb3        uint32
		}
		var rawList []rawSpell

		rows, qErr := s.server.WorldStore.DB.QueryContext(ctx, `SELECT ts.SpellId, COALESCE(ts.MoneyCost, 0), COALESCE(ts.ReqSkillLine, 0), COALESCE(ts.ReqSkillRank, 0), COALESCE(ts.ReqLevel, 0),
			COALESCE(ts.ReqAbility1, 0), COALESCE(ts.ReqAbility2, 0), COALESCE(ts.ReqAbility3, 0)
			FROM trainer_spell AS ts
			WHERE ts.TrainerId = ?
			LIMIT 512`, trainerID)
		if qErr == nil {
			for rows.Next() {
				var spellID, moneyCost, reqSkill, reqSkillValue, reqLevel, reqAb1, reqAb2, reqAb3 int64
				if err := rows.Scan(&spellID, &moneyCost, &reqSkill, &reqSkillValue, &reqLevel, &reqAb1, &reqAb2, &reqAb3); err == nil {
					rawList = append(rawList, rawSpell{
						spellID:       uint32(spellID),
						moneyCost:     uint32(moneyCost),
						reqSkill:      uint32(reqSkill),
						reqSkillValue: uint32(reqSkillValue),
						reqLevel:      uint8(reqLevel),
						reqAb1:        uint32(reqAb1),
						reqAb2:        uint32(reqAb2),
						reqAb3:        uint32(reqAb3),
					})
				}
			}
			_ = rows.Close()
		}

		for _, raw := range rawList {
			if !s.isSpellFitByClassAndRace(raw.spellID) {
				continue
			}
			// Reference: ObjectMgr::LoadTrainers drops dangling rows at
			// load (Globals/ObjectMgr.cpp:9211-9243).
			if !s.trainerSpellRowValid(raw.spellID, raw.reqSkill, []uint32{raw.reqAb1, raw.reqAb2, raw.reqAb3}) {
				continue
			}
			reqAbs := []uint32{raw.reqAb1, raw.reqAb2, raw.reqAb3}
			serviceState := s.getTrainerSpellState(ctx, raw.spellID, raw.reqLevel, raw.reqSkill, raw.reqSkillValue, reqAbs)
			var primaryProf uint32
			if s.trainerSpellPrimaryProfessionFirstRank(raw.spellID) {
				primaryProf = 1
			}
			spells = append(spells, trainerSpellRecord{
				SpellID:       raw.spellID,
				ServiceState:  serviceState,
				Cost:          uint32(float32(raw.moneyCost) * discount),
				TalentCost:    0,
				PrimaryProf:   primaryProf,
				ReqLevel:      raw.reqLevel,
				ReqSkill:      raw.reqSkill,
				ReqSkillValue: raw.reqSkillValue,
				ReqSpell:      raw.reqAb1,
				ReqSpellChain: raw.reqAb2,
				ReqSpell3:     raw.reqAb3,
			})
		}
	}

	// NPCHandler.cpp:103-122 (SendTrainerList): a GetTrainer(entry) miss
	// logs and returns with no packet — no legacy npc_trainer or
	// class-trainer fallback invents spells for a trainer-row-less NPC.
	if !foundTrainer {
		return true
	}
	packet := protocol.NewBuffer(8 + 4 + 4 + len(spells)*38 + len(greeting) + 1)
	packet.WriteU64(trainerGUID)
	packet.WriteU32(trainerType)
	packet.WriteU32(uint32(len(spells)))
	for _, sp := range spells {
		packet.WriteU32(sp.SpellID)
		packet.WriteU8(sp.ServiceState)
		packet.WriteU32(sp.Cost)
		packet.WriteU32(sp.TalentCost)
		packet.WriteU32(sp.PrimaryProf)
		packet.WriteU8(sp.ReqLevel)
		packet.WriteU32(sp.ReqSkill)
		packet.WriteU32(sp.ReqSkillValue)
		packet.WriteU32(sp.ReqSpell)
		packet.WriteU32(sp.ReqSpellChain)
		packet.WriteU32(sp.ReqSpell3)
	}
	packet.WriteCString(greeting)
	_ = s.write(uint16(protocol.OpcodeSMSG_TRAINER_LIST), packet.Bytes(), true)
	s.debug("trainer list sent", "account", s.accountName, "trainer", trainerGUID, "spells", len(spells))
	return true
}

func (s *session) handleTrainerBuySpell(ctx context.Context, payload []byte) bool {
	if !s.playerLoaded || s.player == nil || len(payload) < 12 {
		return true
	}
	reader := protocol.NewReader(payload)
	trainerGUID, err := reader.ReadU64()
	if err != nil {
		return true
	}
	spellID, err := reader.ReadU32()
	if err != nil {
		return true
	}
	// Reference: WorldSession::HandleTrainerBuySpellOpcode (NPCHandler.cpp:125-148)
	// gates interaction first (silent return), then Trainer::TeachSpell
	// (Trainer.cpp:80-98) checks trainer validity silently BEFORE the spell
	// lookup/CanTeachSpell arms. A known spell on an invalid trainer (or via a
	// bad GUID) therefore produces NO packet in C++; the known-spell
	// NotEnoughSkill(2) arm lives in CanTeachSpell/GetSpellState and only fires
	// for valid trainers (the state check below).
	wdb := s.server.WorldStore.DB
	cdb := s.server.CharactersStore.DB
	if wdb == nil || cdb == nil {
		return true
	}
	if !s.canInteractWithNPC(ctx, trainerGUID, uint64(unitNPCFlagTrainer)) {
		return true
	}
	// NPCHandler.cpp:136-138 (HandleTrainerBuySpellOpcode) — buying a spell strips a faked death.
	s.removeFakeDeath()
	var creatureEntry uint32
	if creature := s.luaCreature(ctx, trainerGUID); creature != nil {
		creatureEntry = objectUint32OrZero(creature, "Entry")
	}
	if creatureEntry == 0 {
		creatureEntry = uint32((trainerGUID >> 24) & 0x00FFFFFF)
	}
	if creatureEntry == 0 && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		spawnGUID := uint32(trainerGUID & 0x00FFFFFF)
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", spawnGUID).Scan(&creatureEntry)
	}

	// 1. Resolve trainer & validate for player
	var trainerID, tType, tReq int64
	var foundTrainer bool
	err = wdb.QueryRowContext(ctx, `SELECT t.Id, COALESCE(t.Type, 0), COALESCE(t.Requirement, 0)
		FROM trainer AS t
		WHERE t.Id IN (SELECT TrainerId FROM creature_default_trainer WHERE CreatureId = ?) LIMIT 1`, creatureEntry).Scan(&trainerID, &tType, &tReq)
	if err == nil {
		foundTrainer = true
		if !s.isTrainerValidForPlayer(uint32(tType), uint32(tReq)) {
			s.debug("trainer not valid for player", "account", s.accountName, "trainer", trainerGUID, "type", tType, "req", tReq)
			return true // C++ Trainer::TeachSpell returns silently here, no failure packet
		}
	}

	// 2. Fetch spell requirements on this trainer
	var moneyCost, reqLevel, reqSkill, reqSkillValue, reqAb1, reqAb2, reqAb3 int64
	var foundSpell, spellFromTrainerSpell bool
	if foundTrainer {
		err = wdb.QueryRowContext(ctx, `SELECT COALESCE(MoneyCost, 0), COALESCE(ReqLevel, 0),
			COALESCE(ReqSkillLine, 0), COALESCE(ReqSkillRank, 0),
			COALESCE(ReqAbility1, 0), COALESCE(ReqAbility2, 0), COALESCE(ReqAbility3, 0)
			FROM trainer_spell WHERE TrainerId = ? AND SpellId = ? LIMIT 1`,
			trainerID, spellID).Scan(&moneyCost, &reqLevel, &reqSkill, &reqSkillValue, &reqAb1, &reqAb2, &reqAb3)
		if err == nil {
			foundSpell = true
			spellFromTrainerSpell = true
		}
	}

	// Reference: ObjectMgr::LoadTrainers drops dangling trainer_spell rows at
	// load (Globals/ObjectMgr.cpp:9211-9243), so TeachSpell's GetSpell null
	// arm fails them as Unavailable. The Go tree loads rows per request, so
	// the validation runs here instead.
	if foundSpell && spellFromTrainerSpell &&
		!s.trainerSpellRowValid(spellID, uint32(reqSkill), []uint32{uint32(reqAb1), uint32(reqAb2), uint32(reqAb3)}) {
		foundSpell = false
		s.debug("trainer spell row failed validation", "account", s.accountName, "trainer", trainerGUID, "spell", spellID)
	}

	if !foundSpell {
		// C++ HandleTrainerBuySpellOpcode + Trainer::TeachSpell (NPCHandler.cpp:137-140,
		// Trainer.cpp:80-93): a GetTrainer(entry) miss returns with no packet at all —
		// only the GetSpell(spellId) miss sends SMSG_TRAINER_BUY_FAILED(Unavailable).
		if foundTrainer {
			_ = s.write(uint16(protocol.OpcodeSMSG_TRAINER_BUY_FAILED), buildTrainerBuyFailed(trainerGUID, spellID, 0), true) // C++ FailReason::Unavailable
		}
		s.debug("trainer spell not found", "account", s.accountName, "trainer", trainerGUID, "entry", creatureEntry, "spell", spellID)
		return true
	}

	// C++ Trainer::TeachSpell: the charged cost is the reputation-discounted cost
	discount := s.vendorReputationPriceDiscount(ctx, creatureEntry)
	moneyCost = int64(float32(uint32(moneyCost)) * discount)

	// 3. Class & Race check
	if !s.isSpellFitByClassAndRace(spellID) {
		_ = s.write(uint16(protocol.OpcodeSMSG_TRAINER_BUY_FAILED), buildTrainerBuyFailed(trainerGUID, spellID, 2), true)
		return true
	}

	// 4. Validate TrainerSpellState (must be 0 / Available); any other state ->
	// C++ FailReason::NotEnoughSkill (CanTeachSpell false), including Known
	reqAbilities := []uint32{uint32(reqAb1), uint32(reqAb2), uint32(reqAb3)}
	state := s.getTrainerSpellState(ctx, spellID, uint8(reqLevel), uint32(reqSkill), uint32(reqSkillValue), reqAbilities)
	if state != 0 {
		_ = s.write(uint16(protocol.OpcodeSMSG_TRAINER_BUY_FAILED), buildTrainerBuyFailed(trainerGUID, spellID, 2), true)
		return true
	}

	// 4b. Primary-profession cap (C++ Trainer::CanTeachSpell: LEARN_SPELL trigger that
	// is a primary-profession first rank requires a free primary profession point)
	maxPrimary := uint32(2)
	if s.server != nil {
		maxPrimary = s.server.Config.MaxPrimaryTradeSkill
	}
	if s.trainerSpellPrimaryProfessionFirstRank(spellID) && uint32(s.learnedPrimaryProfessionCount()) >= maxPrimary {
		_ = s.write(uint16(protocol.OpcodeSMSG_TRAINER_BUY_FAILED), buildTrainerBuyFailed(trainerGUID, spellID, 2), true)
		return true
	}

	// 5. Money check
	if s.player.Money < uint32(moneyCost) {
		_ = s.write(uint16(protocol.OpcodeSMSG_TRAINER_BUY_FAILED), buildTrainerBuyFailed(trainerGUID, spellID, 1), true) // NotEnoughMoney = 1
		return true
	}

	// 6. Deduct money & update DB
	s.modifyPlayerMoney(ctx, -int32(uint32(moneyCost)))
	s.questMoneyChanged(ctx)
	_, _ = cdb.ExecContext(ctx, "UPDATE characters SET money = ? WHERE guid = ?", s.player.Money, s.playerGUID)

	// 7. Play visual on trainer NPC (TC: npc->SendPlaySpellVisual(179))
	visualBuf := buildPlaySpellVisualPacket(trainerGUID, 179) // SpellVisualKit 179: Trainer Teach
	_ = s.write(uint16(protocol.OpcodeSMSG_PLAY_SPELL_VISUAL), visualBuf, true)
	if s.server != nil {
		s.server.broadcastToVisibleSetForCreatureSession(s, uint16(protocol.OpcodeSMSG_PLAY_SPELL_VISUAL), visualBuf, trainerGUID)
	}

	// 8. Play impact on player with sound chime (TC: npc->SendPlaySpellImpact(player->GetGUID(), 362))
	impactBuf := buildPlaySpellImpactPacket(s.playerGUID, 362) // SpellVisualKit 362: Spell Learn Chime & Impact
	_ = s.write(uint16(protocol.OpcodeSMSG_PLAY_SPELL_IMPACT), impactBuf, true)
	if s.server != nil {
		s.server.broadcastToVisibleSetForCreatureSession(s, uint16(protocol.OpcodeSMSG_PLAY_SPELL_IMPACT), impactBuf, trainerGUID)
	}

	// 9. Check if trainerSpell is castable (C++ Trainer::Spell::IsCastable =
	// HasEffect(SPELL_EFFECT_LEARN_SPELL), Trainer.cpp:27-30). A cast executes
	// the spell server-side and each LEARN_SPELL effect teaches its trigger;
	// a trigger of 0 teaches nothing (malformed data converges to no-op).
	// Non-castable spells are learned directly (Trainer.cpp:111-116).
	isCastable := false
	var triggerSpells []uint32
	if s.server != nil && s.server.Data != nil {
		if sp, ok, err := s.server.Data.Spell(spellID); err == nil && ok {
			for _, eff := range sp.Effects {
				if eff.Effect == 36 { // SPELL_EFFECT_LEARN_SPELL
					isCastable = true
					if eff.TriggerSpell > 0 {
						triggerSpells = append(triggerSpells, eff.TriggerSpell)
					}
				}
			}
		}
	}

	if isCastable {
		// Player casts the teach spell (TC: player->CastSpell(player, trainerSpell->SpellId, true))
		// SendSpellGo (Spell.cpp:4292/4295/4297/4316/4325): triggered, so
		// PENDING applies and CastID is 0 (Spell.cpp:4331/602); POWER_LEFT_SELF applies for the player caster
		// when the resolved spell's power is not health (login-effect 836
		// precedent); NO_GCD (:4325) has no caster gate, so it applies
		// when the resolved spell has no start recovery time; AMMO
		// (:4295) applies when the resolved spell carries REQ_AMMO or
		// CU_NEEDS_AMMO_DATA, with the ammo block from spellGoAmmoData;
		// ADJUST_MISSILE (:4316) stays off — the hand-built target
		// carries no packet traj speed (HasTraj is m_speed != 0).
		castTimeStamp := uint32(time.Now().UnixMilli())
		target := protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnit, UnitGUID: s.playerGUID}
		castFlags := spellCastFlagGo | spellCastFlagPending
		var remainingPower *uint32
		var goExtras protocol.SpellGoTrailerExtras
		if s.server != nil && s.server.Data != nil {
			if sp, ok, err := s.server.Data.Spell(spellID); err == nil && ok {
				target = finalizeSessionSrcTarget(sp, target, false, s.player.X, s.player.Y, s.player.Z)
				if sp.PowerType != 0xFFFFFFFE && int(sp.PowerType) < len(s.player.Powers) {
					castFlags |= protocol.SpellCastFlagPowerLeftSelf
					power := s.player.Powers[sp.PowerType]
					remainingPower = &power
				}
				if sp.StartRecoveryTime == 0 {
					castFlags |= protocol.SpellCastFlagNoGCD
				}
				if sp.Attributes&spellAttr0ReqAmmo != 0 || sp.AttributesCu&spellAttr0CUNeedsAmmoData != 0 {
					castFlags |= protocol.SpellCastFlagAmmo
					goExtras.Ammo = s.spellGoAmmoData(ctx)
				}
			}
		}
		goPkt := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, 0, spellID, castFlags, castTimeStamp, []uint64{s.playerGUID}, nil, target, remainingPower, goExtras)
		_ = s.write(uint16(protocol.OpcodeSMSG_SPELL_GO), goPkt, true)
		if s.server != nil {
			nearbyPkt := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, 0, spellID, castFlags&^protocol.SpellCastFlagPowerLeftSelf, castTimeStamp, []uint64{s.playerGUID}, nil, target, nil, goExtras)
			s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_SPELL_GO), nearbyPkt)
		}
		for _, triggerSpell := range triggerSpells {
			s.learnSpell(ctx, triggerSpell)
		}
	} else {
		s.learnSpell(ctx, spellID)
	}

	// 12. Send teach succeeded (TC: SendTeachSucceeded(npc, player, spellId))
	_ = s.write(uint16(protocol.OpcodeSMSG_TRAINER_BUY_SUCCEEDED), buildTrainerBuySucceeded(trainerGUID, spellID), true)
	s.sendPlayerUpdate()
	s.debug("trainer spell learned", "account", s.accountName, "spell", spellID, "cost", moneyCost)
	return true
}

func (s *session) learnSpell(ctx context.Context, spellID uint32) {
	s.learnSpellActive(ctx, spellID, true)
}

// handlePassiveSpellLearn mirrors Player::HandlePassiveSpellLearn
// (Player.cpp:3634-3660): a passive is cast only when the current
// shapeshift form is in the spell's Stances mask (or there is no form
// and the spell does not need one), and only when the caster aura
// state holds. A passive with an equipped-item requirement and an
// aura effect is never cast: it is applied directly when not already
// present and an item fits the requirements, and skipped otherwise.
func (s *session) handlePassiveSpellLearn(ctx context.Context, spell wotlk.Spell) bool {
	if s == nil || s.player == nil {
		return false
	}
	stances := uint64(spell.ShapeshiftMask[0]) | uint64(spell.ShapeshiftMask[1])<<32
	form := uint64(s.player.ShapeshiftForm)
	needCast := stances == 0 || (form != 0 && stances&(uint64(1)<<(form-1)) != 0) ||
		(form == 0 && spell.AttributesEx1&spellAttr2NotNeedShapeshift != 0)
	if spell.EquippedItemClass >= 0 {
		for _, eff := range spell.Effects {
			if eff.Aura != 0 {
				if !s.hasAura(spell.ID) && s.hasItemFitToSpellRequirements(ctx, spell, 0) {
					if s.auras == nil {
						s.auras = make(map[uint32]struct{})
					}
					s.auras[spell.ID] = struct{}{}
				}
				return false
			}
		}
	}
	// C++ calls the no-caster HasAuraState overload here, so the
	// per-caster bypass/branch never runs: the unit-wide aura-state
	// mask decides.
	return needCast && (spell.CasterAuraState == 0 ||
		s.unitAuraStateMask()&(uint32(1)<<(spell.CasterAuraState-1)) != 0)
}

// learnSpellActive is the Player::LearnSpell/Player::AddSpell analog with an
// explicit active flag (Player.cpp:3661-3666 → AddSpell, Player.cpp:3490+):
// the row's Active flag is stored, not hardcoded.
func (s *session) learnSpellActive(ctx context.Context, spellID uint32, active bool) {
	s.learnSpellActiveFromSkill(ctx, spellID, active, 0)
}

// learnSpellActiveFromSkill carries Player::AddSpell's fromSkill (Player.cpp:3259):
// the skill line whose SkillLineAbility loop must not re-grant this spell's
// own skill (Player.cpp:3567-3570). fromSkill threads through the prev-rank
// learn (:3429) and the disabled cascade (:3686, :3694); dependent-spell
// learns pass 0 (:3581-3588). LearnSkillRewardedSpells threads its own
// skill line (Player.cpp:23416).
func (s *session) learnSpellActiveFromSkill(ctx context.Context, spellID uint32, active bool, fromSkill uint32) {
	// Player::LearnSpell (Player.cpp:3661-3666) re-learns a disabled
	// spell in place (AddSpell's disabled_case, Player.cpp:3382, 3405):
	// the row is re-enabled, not duplicated, and the insert/supercede
	// block is skipped. A non-disabled known spell still returns early.
	reenabled := false
	for i := range s.player.Spells {
		if s.player.Spells[i].ID == spellID {
			if !s.player.Spells[i].Disabled {
				// Player::AddSpell's known-spell arm (Player.cpp:3303-3370):
				// a re-learned spell whose higher rank is already known is
				// forced inactive; an active→inactive flip sends
				// SMSG_SUPERCEDED_SPELL (or SMSG_REMOVED_SPELL when no
				// higher rank is known) plus the unlearn-spells packet
				// when needed. A known spell already in the requested
				// state is a no-op; an inactive→active flip keeps the
				// stored state (no passive-learn cast hook exists here).
				effectiveActive := active
				var nextActive uint32
				if s.server != nil {
					if next := s.server.getNextSpellInChain(spellID); next != 0 && s.hasLearnedSpell(next) {
						stackable := false
						if s.server.Data != nil {
							if st, found, err := s.server.Data.SpellStackableWithRanks(spellID); err == nil && found {
								stackable = st
							}
						}
						if !stackable {
							effectiveActive = false
							nextActive = next
						}
					}
				}
				if s.player.Spells[i].Active == effectiveActive {
					return
				}
				if s.player.Spells[i].Active && !effectiveActive {
					s.player.Spells[i].Active = false
					if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
						_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_spell SET active = 0 WHERE guid = ? AND spell = ?", s.playerGUID, spellID)
					}
					if nextActive != 0 {
						_ = s.write(uint16(protocol.OpcodeSMSG_SUPERCEDED_SPELL), buildSupercededSpell(spellID, nextActive), true)
						if s.unlearnSpellsPacketNeeded(spellID) {
							_ = s.write(uint16(protocol.OpcodeSMSG_SEND_UNLEARN_SPELLS), s.buildUnlearnSpells(ctx, *s.player), true)
						}
					} else {
						unlearnBuf := protocol.NewBuffer(4)
						unlearnBuf.WriteU32(spellID)
						_ = s.write(uint16(protocol.OpcodeSMSG_REMOVED_SPELL), unlearnBuf.Bytes(), true)
					}
				}
				return
			}
			s.player.Spells[i].Active = active
			s.player.Spells[i].Disabled = false
			reenabled = true
			break
		}
	}
	cdb := s.server.CharactersStore.DB

	// Check if this spell supercedes an earlier rank (TrinityCore: Player::SendSupercededSpell)
	var prevSpellID uint32
	if s.server != nil {
		prevSpellID = s.server.getPrevSpellInChain(spellID)
	}
	if prevSpellID == 0 && s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT r1.spell_id FROM spell_ranks AS r1
			JOIN spell_ranks AS r2 ON r1.first_spell_id = r2.first_spell_id
			WHERE r2.spell_id = ? AND r1.rank = r2.rank - 1 LIMIT 1`, spellID).Scan(&prevSpellID)
	}
	// Player::AddSpell (Player.cpp:3424-3431): a newly learned non-talent
	// spell first learns its previous rank (LearnSpell, dependent) — the
	// insert that follows then supercedes it below, so a rank-3 learn
	// leaves ranks 1-2 known-but-inactive, not unknown. Talent spells
	// take the other branch (other talent ranks unlearned, handled by
	// learnTalent) and disabled-case re-enables skip the insert block.
	// A disabled previous rank keeps its stored active flag (LearnSpell
	// recomputes active from the disabled row); an unknown one learns
	// active, matching AddSpell's LearnSpell(prev, true) call.
	isTalentSpell := false
	if s.server != nil && s.server.Data != nil {
		if talentCost, costErr := s.server.Data.TalentSpellCost(spellID); costErr == nil && talentCost > 0 {
			isTalentSpell = true
		}
	}
	// The prev rank's stored active flag is read before the recursive
	// learn below: Player::AddSpell (Player.cpp:3463) supercedes only an
	// *active* lower rank, and an unknown prev rank learns active
	// (Player.cpp:3424-3431), so the default stays true.
	prevActive := true
	prevKnown := false
	if prevSpellID > 0 {
		for i := range s.player.Spells {
			if s.player.Spells[i].ID == prevSpellID {
				prevActive = s.player.Spells[i].Active
				prevKnown = true
				break
			}
		}
	}
	if prevSpellID > 0 && !reenabled && !isTalentSpell {
		s.learnSpellActiveFromSkill(ctx, prevSpellID, prevActive, fromSkill)
	}

	// Player::AddSpell (Player.cpp:3491-3492): the unlearn-spells packet
	// follows the supercede loop when any superceded spell needs it.
	needsUnlearnSpells := false
	if prevSpellID > 0 && !reenabled && active && prevKnown && prevActive && s.hasLearnedSpell(prevSpellID) {
		if cdb != nil {
			_, _ = cdb.ExecContext(ctx, "UPDATE character_spell SET active = 0 WHERE guid = ? AND spell = ?", s.playerGUID, prevSpellID)
		}
		if s.hasAura(prevSpellID) {
			s.removeAura(prevSpellID)
		}
		s.removeOwnerPetAurasForSpell(ctx, prevSpellID)
		for i := range s.player.Spells {
			if s.player.Spells[i].ID == prevSpellID {
				s.player.Spells[i].Active = false
			}
		}
		_ = s.write(uint16(protocol.OpcodeSMSG_SUPERCEDED_SPELL), buildSupercededSpell(prevSpellID, spellID), true)
		needsUnlearnSpells = needsUnlearnSpells || s.unlearnSpellsPacketNeeded(prevSpellID)
	}

	// Player::AddSpell's supercede loop (Player.cpp:3452-3473), lower-rank
	// arm: learning a rank while a higher rank is already active marks
	// the NEW spell inactive (SendSupercededSpell(new, higher)); it does
	// not displace the higher rank. The active gate mirrors the loop's
	// newspell.active condition; re-enabled spells skip the loop with
	// the rest of the insert block (disabled_case).
	effectiveActive := active
	if !reenabled && active && s.server != nil {
		if nextSpellID := s.server.getNextSpellInChain(spellID); nextSpellID != 0 {
			for i := range s.player.Spells {
				if s.player.Spells[i].ID == nextSpellID && s.player.Spells[i].Active {
					effectiveActive = false
					_ = s.write(uint16(protocol.OpcodeSMSG_SUPERCEDED_SPELL), buildSupercededSpell(spellID, nextSpellID), true)
					needsUnlearnSpells = needsUnlearnSpells || s.unlearnSpellsPacketNeeded(spellID)
					break
				}
			}
		}
	}

	if cdb != nil {
		activeInt := 0
		if effectiveActive {
			activeInt = 1
		}
		_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, ?, 0)", s.playerGUID, spellID, activeInt)
	}
	s.learnOwnerPetAuraSources(ctx, spellID)
	if !reenabled {
		s.player.Spells = append(s.player.Spells, learnedSpell{ID: spellID, Active: effectiveActive, Disabled: false})
	}

	// Player::AddSpell (Player.cpp:3491-3492): the unlearn-spells packet
	// follows the supercede loop, before the LEARNED_SPELL write below.
	if needsUnlearnSpells {
		_ = s.write(uint16(protocol.OpcodeSMSG_SEND_UNLEARN_SPELLS), s.buildUnlearnSpells(ctx, *s.player), true)
	}

	learnedBuf := protocol.NewBuffer(6)
	learnedBuf.WriteU32(spellID)
	learnedBuf.WriteU16(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_LEARNED_SPELL), learnedBuf.Bytes(), true)

	// Talents that learn spells are cast triggered on learn (Player::AddSpell,
	// Player.cpp:3499-3505): `!loading && GetTalentSpellCost(spellId) > 0 &&
	// HasEffect(SPELL_EFFECT_LEARN_SPELL)` → CastSpell(this, spellId, true).
	// The !loading gate is vacuous here — Go's learnSpell is only called for
	// runtime learns, never for DB load — and the stance requirement that
	// blocks such spells is waived by the CheckShapeshift carve-out (see
	// checkShapeshiftCastForm).
	if s.server != nil && s.server.Data != nil {
		if talentCost, costErr := s.server.Data.TalentSpellCost(spellID); costErr == nil && talentCost > 0 {
			if sp, ok, err := s.server.Data.Spell(spellID); err == nil && ok {
				for _, eff := range sp.Effects {
					if eff.Effect == spellEffectLearnSpell {
						s.castSpellDirect(ctx, spellID, s.playerGUID)
						break
					}
				}
			}
		}
	}

	// Check if passive spell (Player::AddSpell, Player.cpp:3509-3512):
	// HandlePassiveSpellLearn gates the cast on stance, equipped-item
	// fit and caster aura state; the item-class arm applies the aura
	// directly instead of casting.
	if s.server != nil && s.server.Data != nil {
		if sp, ok, err := s.server.Data.Spell(spellID); err == nil && ok {
			if sp.Attributes&spellAttr0Passive != 0 && s.handlePassiveSpellLearn(ctx, sp) {
				// SendSpellGo (Spell.cpp:4292/4295/4297/4316/4325):
				// Player.cpp:3509-3512 casts passive learns triggered,
				// so PENDING applies and CastID is 0 (Spell.cpp:4331/602); POWER_LEFT_SELF applies for the
				// player caster when the spell's power is not health
				// (login-effect 836 precedent); NO_GCD (:4325) has no
				// caster gate, so it applies when the spell has no start
				// recovery time; AMMO (:4295) applies when the spell
				// carries REQ_AMMO or CU_NEEDS_AMMO_DATA, with the ammo
				// block from spellGoAmmoData; ADJUST_MISSILE (:4316)
				// stays off — the hand-built target carries no packet
				// traj speed (HasTraj is m_speed != 0).
				castTimeStamp := uint32(time.Now().UnixMilli())
				target := protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnit, UnitGUID: s.playerGUID}
				target = finalizeSessionSrcTarget(sp, target, false, s.player.X, s.player.Y, s.player.Z)
				castFlags := spellCastFlagGo | spellCastFlagPending
				var remainingPower *uint32
				var goExtras protocol.SpellGoTrailerExtras
				if sp.PowerType != 0xFFFFFFFE && int(sp.PowerType) < len(s.player.Powers) {
					castFlags |= protocol.SpellCastFlagPowerLeftSelf
					power := s.player.Powers[sp.PowerType]
					remainingPower = &power
				}
				if sp.StartRecoveryTime == 0 {
					castFlags |= protocol.SpellCastFlagNoGCD
				}
				if sp.Attributes&spellAttr0ReqAmmo != 0 || sp.AttributesCu&spellAttr0CUNeedsAmmoData != 0 {
					castFlags |= protocol.SpellCastFlagAmmo
					goExtras.Ammo = s.spellGoAmmoData(ctx)
				}
				goPkt := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, 0, spellID, castFlags, castTimeStamp, []uint64{s.playerGUID}, nil, target, remainingPower, goExtras)
				_ = s.write(uint16(protocol.OpcodeSMSG_SPELL_GO), goPkt, true)
				if s.server != nil {
					nearbyPkt := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, 0, spellID, castFlags&^protocol.SpellCastFlagPowerLeftSelf, castTimeStamp, []uint64{s.playerGUID}, nil, target, nil, goExtras)
					s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_SPELL_GO), nearbyPkt)
				}
				if s.auras == nil {
					s.auras = make(map[uint32]struct{})
				}
				s.auras[spellID] = struct{}{}
			}
		}
	}

	// Check if spell teaches or upgrades a skill (SPELL_EFFECT_LEARN_SKILL = 118)
	if s.server != nil && s.server.Data != nil {
		if sp, ok, err := s.server.Data.Spell(spellID); err == nil && ok {
			for _, eff := range sp.Effects {
				if eff.Effect == 118 && eff.MiscValue > 0 { // SPELL_EFFECT_LEARN_SKILL
					skillID := uint16(eff.MiscValue)
					tierIdx := eff.BasePoints + 1 // 1=Apprentice, 2=Journeyman, 3=Expert, 4=Artisan, 5=Master, 6=Grand Master
					var maxVal uint16
					switch tierIdx {
					case 1:
						maxVal = 75
					case 2:
						maxVal = 150
					case 3:
						maxVal = 225
					case 4:
						maxVal = 300
					case 5:
						maxVal = 375
					case 6:
						maxVal = 450
					default:
						if tierIdx > 0 {
							maxVal = uint16(tierIdx * 75)
						} else {
							maxVal = 75
						}
					}
					s.setOrUpdateSkill(ctx, skillID, maxVal)
				}
			}
		}
	}

	// Player::AddSpell's SkillLineAbility loop (Player.cpp:3561-3576): with
	// no SpellLearnSkill node, each ability row grants its skill line —
	// LEARNED_ON_SKILL_LEARN rows for unlearned skills, and lockpicking /
	// runeforging rows with TrivialSkillLineRankHigh == 0 (runeforging is
	// granted on spell-learn, not at creation, Player.cpp:3567). The
	// fromSkill row is skipped: LearnSkillRewardedSpells calls LearnSpell
	// with its own skill line (Player.cpp:23416).
	if _, hasLearnSkill := s.spellLearnSkill(spellID); !hasLearnSkill {
		s.learnSpellSkillLineAbilities(ctx, spellID, fromSkill)
	}

	// Player::AddSpell's dependent-spell arm (Player.cpp:3578-3589): every
	// newly learned spell pulls its spell_learn_spell dependents. DB rows are
	// never autoLearned (SpellMgr.cpp:1107), so no DBC filter applies here;
	// the row's Active flag is honored.
	if wdb := s.server.WorldStore.DB; wdb != nil {
		rows, rerr := wdb.QueryContext(ctx, "SELECT SpellID, COALESCE(Active, 0) FROM spell_learn_spell WHERE entry = ?", spellID)
		if rerr == nil {
			for rows.Next() {
				var depSpell uint32
				var depActive int64
				if serr := rows.Scan(&depSpell, &depActive); serr == nil && depSpell > 0 && !s.hasLearnedSpell(depSpell) {
					s.learnSpellActive(ctx, depSpell, depActive != 0)
				}
			}
			_ = rows.Close()
		}
	}

	// Player::LearnSpell's disabled cascade (Player.cpp:3685-3700): a
	// re-enabled spell re-learns its disabled higher rank and every
	// disabled spell requiring it (spell_required reverse map; Go table
	// spell_required_spell per commands_learn.go). Each target keeps its
	// stored active flag, and fromSkill threads through both arms
	// (Player.cpp:3686, :3694), as it does through the prev-rank learn
	// above (:3429). Recursion terminates: every call clears
	// Disabled before cascading, so a revisited row takes the early
	// return at the top of this function.
	if reenabled && s.server != nil {
		if nextSpellID := s.server.getNextSpellInChain(spellID); nextSpellID != 0 {
			for i := range s.player.Spells {
				if s.player.Spells[i].ID == nextSpellID && s.player.Spells[i].Disabled {
					s.learnSpellActiveFromSkill(ctx, nextSpellID, s.player.Spells[i].Active, fromSkill)
					break
				}
			}
		}
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			rows, rerr := s.server.WorldStore.DB.QueryContext(ctx, "SELECT spell_id FROM spell_required_spell WHERE req_spell = ?", spellID)
			if rerr == nil {
				var reqSpells []uint32
				for rows.Next() {
					var reqSpell uint32
					if serr := rows.Scan(&reqSpell); serr == nil && reqSpell > 0 {
						reqSpells = append(reqSpells, reqSpell)
					}
				}
				_ = rows.Close()
				for _, reqSpell := range reqSpells {
					for i := range s.player.Spells {
						if s.player.Spells[i].ID == reqSpell && s.player.Spells[i].Disabled {
							s.learnSpellActiveFromSkill(ctx, reqSpell, s.player.Spells[i].Active, fromSkill)
							break
						}
					}
				}
			}
		}
	}
}

// learnSpellSkillLineAbilities mirrors the else-branch loop of
// Player::AddSpell (Player.cpp:3561-3576): with no SpellLearnSkill node,
// each SkillLineAbility row for the learned spell grants its skill line
// via LearnDefaultSkill, or flags a 310 flyer for the mounts row.
func (s *session) learnSpellSkillLineAbilities(ctx context.Context, spellID, fromSkill uint32) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	abilities, found, err := s.server.Data.SkillLineAbilities(spellID)
	if err != nil || !found {
		return
	}
	current := make(map[uint16]playerSkill, len(s.player.Skills))
	for _, sk := range s.player.Skills {
		current[sk.Skill] = sk
	}
	for _, ability := range abilities {
		if ability.SkillLine == fromSkill {
			continue
		}
		if ability.SkillLine == skillMounts {
			// Player.cpp:3572-3576: a mounts row with a 310
			// flight-speed aura sets the 310-flyer flag.
			_ = s.LearnMountSpell(ctx, s.playerGUID, spellID)
		}
		if (ability.AcquireMethod == skillLineAbilityLearnedOnSkillLearn && !s.playerHasSkill(ability.SkillLine)) ||
			((ability.SkillLine == skillLockpicking || ability.SkillLine == skillRuneforging) && ability.TrivialRankHigh == 0) {
			s.grantDefaultSkill(ctx, ability.SkillLine, current)
		}
	}
}

// grantDefaultSkill applies one LearnDefaultSkill(skillId, 0) call
// (Player.cpp:23248) to a live player: the rank-0 entry point for the
// SkillLineAbility loop, delegating to learnDefaultSkillLive
// (player_state.go) with SetSkill semantics.
func (s *session) grantDefaultSkill(ctx context.Context, skillID uint32, current map[uint16]playerSkill) {
	if s == nil || s.player == nil {
		return
	}
	s.learnDefaultSkillLive(ctx, uint16(skillID), 0, current)
}

func (s *session) setOrUpdateSkill(ctx context.Context, skillID, maxVal uint16) {
	if s.player == nil {
		return
	}
	found := false
	for i := range s.player.Skills {
		if s.player.Skills[i].Skill == skillID {
			found = true
			if s.player.Skills[i].Max < maxVal {
				s.player.Skills[i].Max = maxVal
			}
			if s.player.Skills[i].Value < 1 {
				s.player.Skills[i].Value = 1
			}
			if skillID == 762 { // Riding reaches max value immediately
				s.player.Skills[i].Value = maxVal
			}
			if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE character_skills SET value = ?, max = ? WHERE guid = ? AND skill = ?", s.player.Skills[i].Value, s.player.Skills[i].Max, s.playerGUID, skillID)
			}
			s.learnSkillRewardedSpells(ctx, uint32(skillID), uint32(s.player.Skills[i].Value))
			s.setAchievementCriteria(criteriaTypeReachSkillLevel, uint32(skillID), s.baseSkillValue(uint32(skillID)))
			s.setAchievementCriteria(criteriaTypeLearnSkillLevel, uint32(skillID), uint32(maxVal))
			break
		}
	}
	if !found {
		val := uint16(1)
		if skillID == 762 { // Riding starts at max
			val = maxVal
		}
		newSk := playerSkill{
			Skill: skillID,
			Step:  1,
			Value: val,
			Max:   maxVal,
			Bonus: 0,
		}
		s.player.Skills = append(s.player.Skills, newSk)
		s.reapplySkillBonusAuras(uint32(skillID))
		s.updateAchievementCriteria(criteriaTypeLearnSkillLine, uint32(skillID), 1)
		s.updateAchievementCriteria(criteriaTypeLearnSkillLineSpells, uint32(skillID), 1)
		s.learnSkillRewardedSpells(ctx, uint32(skillID), uint32(val))
		s.setAchievementCriteria(criteriaTypeReachSkillLevel, uint32(skillID), s.baseSkillValue(uint32(skillID)))
		s.setAchievementCriteria(criteriaTypeLearnSkillLevel, uint32(skillID), uint32(maxVal))
		if s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, ?, ?)", s.playerGUID, skillID, val, maxVal)
		}
	}
}

func (s *session) getSkillValue(skillID uint32) uint32 {
	if s.player == nil {
		return 0
	}
	for _, sk := range s.player.Skills {
		if uint32(sk.Skill) == skillID {
			return uint32(sk.Value)
		}
	}
	return 0
}

func (s *session) hasLearnedSpell(spellID uint32) bool {
	for _, sp := range s.player.Spells {
		if sp.ID == spellID {
			return true
		}
	}
	return false
}

func buildTrainerBuySucceeded(trainerGUID uint64, spellID uint32) []byte {
	buf := protocol.NewBuffer(12)
	buf.WriteU64(trainerGUID)
	buf.WriteU32(spellID)
	return buf.Bytes()
}

func buildTrainerBuyFailed(trainerGUID uint64, spellID, reason uint32) []byte {
	buf := protocol.NewBuffer(16)
	buf.WriteU64(trainerGUID)
	buf.WriteU32(spellID)
	buf.WriteU32(reason)
	return buf.Bytes()
}

func buildPlaySound(soundID uint32) []byte {
	buf := protocol.NewBuffer(4)
	buf.WriteU32(soundID)
	return buf.Bytes()
}

// buildPlayObjectSound mirrors WorldPackets::Misc::PlayObjectSound::Write
// (MiscPackets.cpp:135-141): u32 sound kit id followed by the packed source
// GUID, for WorldObject::PlayDistanceSound (Object.cpp:3488-3494).
func buildPlayObjectSound(soundID uint32, sourceGUID uint64) []byte {
	buf := protocol.NewBuffer(12)
	buf.WriteU32(soundID)
	buf.WritePackedGUID(sourceGUID)
	return buf.Bytes()
}

func buildSupercededSpell(oldSpell, newSpell uint32) []byte {
	buf := protocol.NewBuffer(8)
	buf.WriteU32(oldSpell)
	buf.WriteU32(newSpell)
	return buf.Bytes()
}

func (s *Server) getPrevSpellInChain(spellID uint32) uint32 {
	if s == nil {
		return 0
	}
	s.spellChainMu.RLock()
	if s.spellChainLoaded {
		prev := s.prevSpellInChain[spellID]
		s.spellChainMu.RUnlock()
		return prev
	}
	s.spellChainMu.RUnlock()

	s.spellChainMu.Lock()
	defer s.spellChainMu.Unlock()
	if s.spellChainLoaded {
		return s.prevSpellInChain[spellID]
	}
	s.prevSpellInChain = make(map[uint32]uint32)
	s.nextSpellInChain = make(map[uint32]uint32)
	s.firstSpellInChain = make(map[uint32]uint32)
	s.spellChainLoaded = true
	if s.WorldStore != nil && s.WorldStore.DB != nil {
		rows, err := s.WorldStore.DB.Query(`SELECT r2.spell_id, r1.spell_id
			FROM spell_ranks AS r1
			JOIN spell_ranks AS r2 ON r1.first_spell_id = r2.first_spell_id AND r1.rank = r2.rank - 1`)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var higherSpell, prevSpell uint32
				if err := rows.Scan(&higherSpell, &prevSpell); err == nil && higherSpell > 0 && prevSpell > 0 {
					s.prevSpellInChain[higherSpell] = prevSpell
					s.nextSpellInChain[prevSpell] = higherSpell
				}
			}
		}
		firstRows, err := s.WorldStore.DB.Query(`SELECT spell_id, first_spell_id FROM spell_ranks`)
		if err == nil {
			defer firstRows.Close()
			for firstRows.Next() {
				var spellID, firstID uint32
				if err := firstRows.Scan(&spellID, &firstID); err == nil && spellID > 0 && firstID > 0 {
					s.firstSpellInChain[spellID] = firstID
				}
			}
		}
	}
	return s.prevSpellInChain[spellID]
}

// getNextSpellInChain mirrors SpellMgr::GetNextSpellInChain (SpellMgr.h):
// the rank above spellID in its chain, 0 when there is none.
func (s *Server) getNextSpellInChain(spellID uint32) uint32 {
	if s == nil {
		return 0
	}
	_ = s.getPrevSpellInChain(spellID) // ensures the chain maps are loaded
	s.spellChainMu.RLock()
	defer s.spellChainMu.RUnlock()
	return s.nextSpellInChain[spellID]
}

// getFirstSpellInChain mirrors SpellMgr::GetFirstSpellInChain (SpellMgr.h):
// the rank-1 spell of spellID's chain, or spellID itself when it has no
// chain row.
func (s *Server) getFirstSpellInChain(spellID uint32) uint32 {
	if s == nil {
		return 0
	}
	_ = s.getPrevSpellInChain(spellID) // ensures the chain maps are loaded
	s.spellChainMu.RLock()
	defer s.spellChainMu.RUnlock()
	if first, ok := s.firstSpellInChain[spellID]; ok && first != 0 {
		return first
	}
	return spellID
}

// spellIsHigherRank reports whether spellID is a higher rank of
// oldSpellID (SpellInfo::IsHighRankOf, SpellInfo.cpp): walking the
// prev-in-chain links from spellID reaches oldSpellID.
func (s *Server) spellIsHigherRank(spellID, oldSpellID uint32) bool {
	if s == nil || spellID == 0 || oldSpellID == 0 || spellID == oldSpellID {
		return false
	}
	for i := 0; i < 20; i++ {
		spellID = s.getPrevSpellInChain(spellID)
		if spellID == 0 {
			return false
		}
		if spellID == oldSpellID {
			return true
		}
	}
	return false
}

func (s *session) isTrainerValidForPlayer(tType, requirement uint32) bool {
	if s.player == nil {
		return false
	}
	switch tType {
	case 0, 3: // TRAINER_TYPE_CLASS, TRAINER_TYPE_PETS
		if requirement != 0 && requirement != uint32(s.player.Class) {
			return false
		}
	case 1: // TRAINER_TYPE_MOUNTS
		if requirement != 0 && requirement != uint32(s.player.Race) {
			return false
		}
	case 2: // TRAINER_TYPE_TRADESKILLS
		if requirement != 0 && !s.hasLearnedSpell(requirement) {
			return false
		}
	}
	return true
}

// canResetTalents mirrors Creature::CanResetTalents (Creature.cpp:1303): the
// creature must have a trainer row, the player must be level 10+, the trainer
// type must be Class (the pet=false arm — pet talent resets use the unlearn
// pet talents gossip path instead), and the trainer must be valid for the
// player (class match for class trainers). Fail-closed when the world DB is
// unavailable: C++ returns false when sObjectMgr->GetTrainer finds no row.
func (s *session) canResetTalents(ctx context.Context, trainerGUID uint64) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var creatureEntry uint32
	if creature := s.luaCreature(ctx, trainerGUID); creature != nil {
		creatureEntry = objectUint32OrZero(creature, "Entry")
	}
	if creatureEntry == 0 {
		creatureEntry = uint32((trainerGUID >> 24) & 0x00FFFFFF)
	}
	if creatureEntry == 0 {
		spawnGUID := uint32(trainerGUID & 0x00FFFFFF)
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", spawnGUID).Scan(&creatureEntry)
	}
	if creatureEntry == 0 {
		return false
	}
	var tType, tReq int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(t.Type, 0), COALESCE(t.Requirement, 0)
		FROM trainer AS t
		WHERE t.Id IN (SELECT TrainerId FROM creature_default_trainer WHERE CreatureId = ?) LIMIT 1`, creatureEntry).Scan(&tType, &tReq); err != nil {
		return false
	}
	if tType != 0 { // Trainer::Type::Class (Trainer.h:33)
		return false
	}
	if s.player.Level < 10 {
		return false
	}
	return s.isTrainerValidForPlayer(uint32(tType), uint32(tReq))
}

// canResetPetTalents mirrors Creature::CanResetTalents (Creature.cpp:1303)
// with pet=true: the creature must have a trainer row of type Pet
// (Trainer::Type::Pet, Trainer.h:36), the player must be level 10+, and the
// trainer must be valid for the player. Fail-closed when the world DB is
// unavailable: C++ returns false when sObjectMgr->GetTrainer finds no row.
func (s *session) canResetPetTalents(ctx context.Context, trainerGUID uint64) bool {
	if s == nil || s.player == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return false
	}
	var creatureEntry uint32
	if creature := s.luaCreature(ctx, trainerGUID); creature != nil {
		creatureEntry = objectUint32OrZero(creature, "Entry")
	}
	if creatureEntry == 0 {
		creatureEntry = uint32((trainerGUID >> 24) & 0x00FFFFFF)
	}
	if creatureEntry == 0 {
		spawnGUID := uint32(trainerGUID & 0x00FFFFFF)
		_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT id FROM creature WHERE guid = ?", spawnGUID).Scan(&creatureEntry)
	}
	if creatureEntry == 0 {
		return false
	}
	var tType, tReq int64
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, `SELECT COALESCE(t.Type, 0), COALESCE(t.Requirement, 0)
		FROM trainer AS t
		WHERE t.Id IN (SELECT TrainerId FROM creature_default_trainer WHERE CreatureId = ?) LIMIT 1`, creatureEntry).Scan(&tType, &tReq); err != nil {
		return false
	}
	if tType != 3 { // Trainer::Type::Pet (Trainer.h:36)
		return false
	}
	if s.player.Level < 10 {
		return false
	}
	return s.isTrainerValidForPlayer(uint32(tType), uint32(tReq))
}

func (s *session) isSpellFitByClassAndRace(spellID uint32) bool {
	if s.player == nil {
		return false
	}
	if s.server == nil || s.server.Data == nil {
		return true
	}
	abilities, ok, err := s.server.Data.SkillLineAbilities(spellID)
	if err != nil || !ok || len(abilities) == 0 {
		return true
	}

	raceMask := uint32(0)
	if s.player.Race > 0 && s.player.Race <= 32 {
		raceMask = uint32(1) << (s.player.Race - 1)
	}
	classMask := uint32(0)
	if s.player.Class > 0 && s.player.Class <= 32 {
		classMask = uint32(1) << (s.player.Class - 1)
	}

	for _, entry := range abilities {
		if entry.RaceMask != 0 && raceMask != 0 && (entry.RaceMask&raceMask) == 0 {
			continue
		}
		if entry.ClassMask != 0 && classMask != 0 && (entry.ClassMask&classMask) == 0 {
			continue
		}
		// skip wrong class and race skill saved in SkillRaceClassInfo.dbc (Player.cpp:23713)
		// C++ GetSkillRaceClassInfo returns null (skip) on missing rows; the Go
		// lookup has no null arm, so a lookup error skips too.
		if s.server != nil && s.server.Data != nil {
			if _, found, err := s.server.Data.SkillRaceClassInfo(entry.SkillLine, s.player.Race, s.player.Class); err != nil || !found {
				continue
			}
		}
		return true
	}
	return false
}

const spellEffectSkill = 118                    // SPELL_EFFECT_SKILL (SharedDefines.h:929)
const spellEffectSkinPlayerCorpse = 116         // SPELL_EFFECT_SKIN_PLAYER_CORPSE (SharedDefines.h:927)
const spellEffectRedirectThreat = 130           // SPELL_EFFECT_REDIRECT_THREAT (SharedDefines.h:941)
const spellEffectUnlearnSpecialization = 133    // SPELL_EFFECT_UNLEARN_SPECIALIZATION (SharedDefines.h:944)
const spellEffectActivateRune = 146             // SPELL_EFFECT_ACTIVATE_RUNE (SharedDefines.h:957)
const spellEffectTriggerRitualOfSummoning = 151 // SPELL_EFFECT_TRIGGER_SPELL_2 (SharedDefines.h:962)
const spellEffectTitanGrip = 155                // SPELL_EFFECT_TITAN_GRIP (SharedDefines.h:966)
const spellEffectAllowRenamePet = 159           // SPELL_EFFECT_ALLOW_RENAME_PET (SharedDefines.h:968)
const spellEffectTalentSpecCount = 161          // SPELL_EFFECT_TALENT_SPEC_COUNT (SharedDefines.h:970)
const skillLineCategoryProfession = 11          // SKILL_CATEGORY_PROFESSION (SharedDefines.h:3085)

// isPrimaryProfessionSkill mirrors SpellMgr::IsPrimaryProfessionSkill: the skill
// line's category is SKILL_CATEGORY_PROFESSION.
func (s *session) isPrimaryProfessionSkill(skillID uint32) bool {
	if s.server == nil || s.server.Data == nil || skillID == 0 {
		return false
	}
	cat, ok, err := s.server.Data.SkillLineCategory(skillID)
	return err == nil && ok && cat == skillLineCategoryProfession
}

// isPrimaryProfessionFirstRank mirrors SpellInfo::IsPrimaryProfessionFirstRank:
// the spell grants a primary profession skill and is rank 1, i.e. it has no
// previous rank in its spell_ranks chain (SpellInfo::GetRank returns 1 exactly
// when there is no chain entry).
func (s *session) isPrimaryProfessionFirstRank(spellID uint32) bool {
	if s.server == nil || s.server.Data == nil || spellID == 0 {
		return false
	}
	sp, ok, err := s.server.Data.Spell(spellID)
	if err != nil || !ok {
		return false
	}
	primary := false
	for _, eff := range sp.Effects {
		if eff.Effect == spellEffectSkill && eff.MiscValue > 0 && s.isPrimaryProfessionSkill(uint32(eff.MiscValue)) {
			primary = true
			break
		}
	}
	return primary && s.server.getPrevSpellInChain(spellID) == 0
}

// trainerSpellPrimaryProfessionFirstRank mirrors the primaryProfessionFirstRank
// arm of Trainer::SendSpells: the teaching spell carries a
// SPELL_EFFECT_LEARN_SPELL effect whose taught spell is a primary-profession
// first rank (drives TrainerListSpell.PointCost[1]).
func (s *session) trainerSpellPrimaryProfessionFirstRank(spellID uint32) bool {
	if s.server == nil || s.server.Data == nil || spellID == 0 {
		return false
	}
	sp, ok, err := s.server.Data.Spell(spellID)
	if err != nil || !ok {
		return false
	}
	for _, eff := range sp.Effects {
		if eff.Effect == spellEffectLearnSpell && eff.TriggerSpell > 0 && s.isPrimaryProfessionFirstRank(eff.TriggerSpell) {
			return true
		}
	}
	return false
}

// learnedPrimaryProfessionCount counts the player's learned primary-profession
// first-rank spells; free points = MaxPrimaryTradeSkill - this, the Go analog
// of C++ PLAYER_CHARACTER_POINTS2 (which Go never decrements at runtime).
func (s *session) learnedPrimaryProfessionCount() int {
	if s.player == nil {
		return 0
	}
	count := 0
	for _, sp := range s.player.Spells {
		if s.isPrimaryProfessionFirstRank(sp.ID) {
			count++
		}
	}
	return count
}

// trainerSpellRowValid mirrors the ObjectMgr::LoadTrainers row validation
// (Globals/ObjectMgr.cpp:9211-9243): a trainer_spell row is dropped when its
// SpellId has no SpellInfo, when the spell is a talent (GetTalentSpellCost),
// when ReqSkillLine names a missing SkillLine.dbc entry, or when any
// ReqAbility names a missing spell. Dropped rows never reach the list and
// TeachSpell's GetSpell(spellId) null arm fails them as Unavailable. A DBC
// that cannot be read at all fails the validation open — C++ always has its
// DBCs, so on a healthy server the behavior is identical.
func (s *session) trainerSpellRowValid(spellID, reqSkillLine uint32, reqAbilities []uint32) bool {
	if s.server == nil || s.server.Data == nil {
		return true
	}
	if _, ok, err := s.server.Data.Spell(spellID); err == nil && !ok {
		return false
	}
	if _, _, found := s.server.Data.TalentBySpell(spellID); found {
		return false
	}
	if reqSkillLine != 0 {
		if _, found, err := s.server.Data.SkillLineCategory(reqSkillLine); err == nil && !found {
			return false
		}
	}
	for _, reqAb := range reqAbilities {
		if reqAb == 0 {
			continue
		}
		if _, ok, err := s.server.Data.Spell(reqAb); err == nil && !ok {
			return false
		}
	}
	return true
}

func (s *session) getTrainerSpellState(ctx context.Context, spellID uint32, reqLevel uint8, reqSkill, reqSkillValue uint32, reqAbilities []uint32) uint8 {
	if s.player == nil {
		return 1 // Unavailable
	}

	// Already known
	if s.hasLearnedSpell(spellID) {
		return 2 // Known
	}

	// Check race/class requirement (C++ Trainer::GetSpellState includes this arm)
	if !s.isSpellFitByClassAndRace(spellID) {
		return 1 // Unavailable
	}

	// Check skill requirement (C++ Trainer::GetSpellState uses
	// GetBaseSkillValue: the stored value plus the permanent bonus).
	if reqSkill > 0 && s.baseSkillValue(reqSkill) < reqSkillValue {
		return 1 // Unavailable
	}

	// Check required abilities
	for _, reqAb := range reqAbilities {
		if reqAb > 0 && !s.hasLearnedSpell(reqAb) {
			return 1 // Unavailable
		}
	}

	// Check level requirement
	if s.player.Level < reqLevel {
		return 1 // Unavailable
	}

	// Check ranks: for spells with a SPELL_EFFECT_LEARN_SPELL effect the chain is
	// walked on the taught (trigger) spell, not on the teaching spell
	hasLearnSpellEffect := false
	knowsAllLearnedSpells := true
	if s.server != nil && s.server.Data != nil {
		if sp, ok, err := s.server.Data.Spell(spellID); err == nil && ok {
			for _, eff := range sp.Effects {
				if eff.Effect != spellEffectLearnSpell {
					continue
				}
				hasLearnSpellEffect = true
				// Reference: Trainer::GetSpellState (Trainer.cpp) has no zero
				// guard — HasSpell(0) is false, so a LEARN_SPELL effect with
				// trigger 0 clears knowsAllLearnedSpells (malformed data stays
				// Available rather than flipping to Known).
				if !s.hasLearnedSpell(eff.TriggerSpell) {
					knowsAllLearnedSpells = false
				}
				if prev := s.server.getPrevSpellInChain(eff.TriggerSpell); prev > 0 && !s.hasLearnedSpell(prev) {
					return 1 // Unavailable
				}
			}
		}
	}
	if !hasLearnSpellEffect {
		if s.server != nil {
			if prev := s.server.getPrevSpellInChain(spellID); prev > 0 && !s.hasLearnedSpell(prev) {
				return 1 // Unavailable
			}
		}
	} else if knowsAllLearnedSpells {
		return 2 // Known
	}

	// Check additional spell requirement (C++ SpellMgr::GetSpellsRequiredForSpellBounds)
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		rows, err := s.server.WorldStore.DB.QueryContext(ctx, "SELECT req_spell FROM spell_required_spell WHERE spell_id = ?", spellID)
		if err == nil {
			unavailable := false
			for rows.Next() {
				var req uint32
				if scanErr := rows.Scan(&req); scanErr == nil && req > 0 && !s.hasLearnedSpell(req) {
					unavailable = true
					break
				}
			}
			rows.Close()
			if unavailable {
				return 1 // Unavailable
			}
		}
	}

	return 0 // Available
}

func (s *session) sendSystemMessage(message string) {
	_ = s.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), protocol.BuildSystemChatMessage(message), true)
}
