package world

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

// permissionCannotEarnRealmFirst mirrors rbac::RBAC_PERM_CANNOT_EARN_REALM_FIRST_ACHIEVEMENTS (RBAC.h).
const permissionCannotEarnRealmFirst uint32 = 9

const achievementCategoryChildrensWeek uint32 = 163

const achievementFlagRealmFirst uint32 = achievementFlagRealmFirstReach | achievementFlagRealmFirstKill

// criteriaRef is the ref object of UpdateAchievementCriteria: a player or a creature.
type criteriaRef struct {
	player   *session
	creature *creatureMotion
}

type criteriaProgressMode uint8

const (
	criteriaProgressSet criteriaProgressMode = iota
	criteriaProgressAccumulate
	criteriaProgressHighest
)

type timedCriterion struct {
	timer *time.Timer
	ends  time.Time
}

// rbacChanges counts permission changes, so sessions read their achievement permissions again.
var rbacChanges atomic.Uint64

type achievementPermissions struct {
	loaded                           bool
	security                         uint8
	generation                       uint64
	cannotEarn, cannotEarnRealmFirst bool
}

func (s *session) achievementPermissions() achievementPermissions {
	if s.server == nil || s.server.AuthStore == nil || s.server.AuthStore.DB == nil {
		return achievementPermissions{}
	}
	generation := rbacChanges.Load()
	s.achievementMu.Lock()
	cached := s.achievementRights
	s.achievementMu.Unlock()
	if cached.loaded && cached.generation == generation && cached.security == s.security {
		return cached
	}
	granted, err := loadGrantedPermissions(context.Background(), s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security)
	if err != nil {
		return achievementPermissions{}
	}
	rights := achievementPermissions{loaded: true, security: s.security, generation: generation}
	_, rights.cannotEarn = granted[permissionCannotEarnAchievements]
	_, rights.cannotEarnRealmFirst = granted[permissionCannotEarnRealmFirst]
	s.achievementMu.Lock()
	s.achievementRights = rights
	s.achievementMu.Unlock()
	return rights
}

// cannotEarnAchievements ports the GM mode and RBAC gate of AchievementMgr (AchievementMgr.cpp:515, 759, 1506).
func (s *session) cannotEarnAchievements() bool {
	return chatGMMode(s) || s.achievementPermissions().cannotEarn
}

func (a *achievementRuntime) achievement(id uint32) (achievementEntry, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	entry, found := a.achieveByID[id]
	return entry, found
}

// criteriaByType ports AchievementGlobalMgr::GetAchievementCriteriaByType (AchievementMgr.cpp:2264-2275).
func (a *achievementRuntime) criteriaByType(criterionType, misc uint32) []achievementCriteriaEntry {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if misc != 0 && criteriaStoredByMiscValue(criterionType) {
		if list, found := a.byTypeAsset[typeAssetKey(criterionType, misc)]; found {
			return list
		}
	}
	return a.byType[criterionType]
}

func (a *achievementRuntime) timedCriteria(timedType, entry uint32) []achievementCriteriaEntry {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.byTimedEvent[typeAssetKey(timedType, entry)]
}

func (a *achievementRuntime) rules(criteriaID uint32) ([]criteriaDataEntry, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	rules, found := a.criteriaData[criteriaID]
	return rules, found
}

func (a *achievementRuntime) criteriaDisabled(criteriaID uint32) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	_, disabled := a.disabled[criteriaID]
	return disabled
}

func (s *session) hasAchieved(achievementID uint32) bool {
	s.achievementMu.Lock()
	defer s.achievementMu.Unlock()
	_, earned := s.earnedAchievements[achievementID]
	return earned
}

// criteriaRefFor resolves a unit guid to the ref object of a criteria update.
func (s *session) criteriaRefFor(guid uint64) criteriaRef {
	if procActorIsPlayerGUID(guid) {
		return criteriaRef{player: s.server.findSessionByGUID(guid)}
	}
	return criteriaRef{creature: s.findCreatureMotion(guid)}
}

// creditSpellHits is the caster half of Spell::PreprocessSpellHit, once per unit hit.
func (s *session) creditSpellHits(spellID uint32, lists ...[]uint64) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	s.server.loadAchievementIndex()
	if len(achievementIndex.criteriaByType(criteriaTypeCastSpell2, spellID)) == 0 && len(achievementIndex.timedCriteria(timedTypeSpellCast, spellID)) == 0 {
		return
	}
	credited := make(map[uint64]struct{})
	for _, list := range lists {
		for _, guid := range list {
			if _, dup := credited[guid]; dup || guid == 0 {
				continue
			}
			credited[guid] = struct{}{}
			s.startTimedAchievement(timedTypeSpellCast, spellID)
			s.updateCriteria(criteriaTypeCastSpell2, spellID, 0, s.criteriaRefFor(guid))
		}
	}
}

// creditSpellLearned is the criteria tail of Player::AddSpell (Player.cpp:3592-3603).
func (s *session) creditSpellLearned(spellID uint32) {
	if s == nil || s.player == nil || s.server == nil || s.playerLoading {
		return
	}
	if s.server.Data != nil {
		if abilities, found, err := s.server.Data.SkillLineAbilities(spellID); err == nil && found {
			for _, ability := range abilities {
				s.updateCriteria(criteriaTypeLearnSkillLine, ability.SkillLine, 0, criteriaRef{})
				s.updateCriteria(criteriaTypeLearnSkillLineSpells, ability.SkillLine, 0, criteriaRef{})
			}
		}
	}
	s.updateCriteria(criteriaTypeLearnSpell, spellID, 0, criteriaRef{})
}

func (s *session) criteriaProgressFor(criteriaID uint32) (criteriaProgressState, bool) {
	s.achievementMu.Lock()
	defer s.achievementMu.Unlock()
	if progress := s.criteriaProgress[criteriaID]; progress != nil {
		return *progress, true
	}
	return criteriaProgressState{}, false
}

// criteriaTotals keeps the player totals one update needs, so a full login check reads them once per type.
type criteriaTotals struct {
	quests     map[uint32]struct{}
	questZones map[uint32]uint32
	skillLines map[uint32]uint32
	ratings    map[uint32][2]uint32
}

func (s *session) rewardedQuestSet(totals *criteriaTotals) map[uint32]struct{} {
	if totals.quests != nil {
		return totals.quests
	}
	totals.quests = make(map[uint32]struct{})
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return totals.quests
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(context.Background(), "SELECT quest FROM character_queststatus_rewarded WHERE guid = ? AND active = 1", s.playerGUID)
	if err != nil {
		return totals.quests
	}
	defer rows.Close()
	for rows.Next() {
		var questID uint32
		if rows.Scan(&questID) == nil {
			totals.quests[questID] = struct{}{}
		}
	}
	return totals.quests
}

// rewardedQuestZones counts the rewarded quests per zone (AchievementMgr.cpp:932-945).
func (s *session) rewardedQuestZones(totals *criteriaTotals) map[uint32]uint32 {
	if totals.questZones == nil {
		totals.questZones = make(map[uint32]uint32)
		quests := s.server.criteriaQuests()
		for questID := range s.rewardedQuestSet(totals) {
			if quest, found := quests[questID]; found && quest.sort >= 0 {
				totals.questZones[uint32(quest.sort)]++
			}
		}
	}
	return totals.questZones
}

// skillLineSpellCounts counts the known spells per skill line, each spell once per line (AchievementMgr.cpp:994-1011).
func (s *session) skillLineSpellCounts(totals *criteriaTotals) map[uint32]uint32 {
	if totals.skillLines != nil {
		return totals.skillLines
	}
	totals.skillLines = make(map[uint32]uint32)
	if s.server.Data == nil {
		return totals.skillLines
	}
	for _, spell := range s.player.Spells {
		abilities, found, err := s.server.Data.SkillLineAbilities(spell.ID)
		if err != nil || !found {
			continue
		}
		for i, ability := range abilities {
			counted := false
			for _, earlier := range abilities[:i] {
				counted = counted || earlier.SkillLine == ability.SkillLine
			}
			if !counted {
				totals.skillLines[ability.SkillLine]++
			}
		}
	}
	return totals.skillLines
}

// arenaRatings reads the team and personal rating per team type for the login check (AchievementMgr.cpp:1056-1108).
func (s *session) arenaRatings(totals *criteriaTotals) map[uint32][2]uint32 {
	if totals.ratings != nil {
		return totals.ratings
	}
	totals.ratings = make(map[uint32][2]uint32)
	if s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return totals.ratings
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(context.Background(), "SELECT at.type, at.rating, atm.personalRating FROM arena_team_member atm JOIN arena_team at ON at.arenaTeamId = atm.arenaTeamId WHERE atm.guid = ?", s.playerGUID)
	if err != nil {
		return totals.ratings
	}
	defer rows.Close()
	for rows.Next() {
		var teamType, team, personal uint32
		if rows.Scan(&teamType, &team, &personal) == nil {
			totals.ratings[teamType] = [2]uint32{team, personal}
		}
	}
	return totals.ratings
}

// criteriaQuestRewarded ports Player::GetQuestRewardStatus for the login check (Player.cpp:16115-16129).
func (s *session) criteriaQuestRewarded(questID uint32, totals *criteriaTotals) bool {
	quest, found := s.server.criteriaQuests()[questID]
	if !found || quest.repeatable {
		return false
	}
	if isSeasonalQuestSort(quest.sort) {
		return s.getQuestRewardStatus(context.Background(), questID)
	}
	_, rewarded := s.rewardedQuestSet(totals)[questID]
	return rewarded
}

func (s *session) itemQualityAndLevel(entry uint32) (quality, level uint32, found bool) {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return 0, 0, false
	}
	var itemQuality, itemLevel int64
	if s.server.WorldStore.DB.QueryRowContext(context.Background(), "SELECT Quality, ItemLevel FROM item_template WHERE entry = ?", entry).Scan(&itemQuality, &itemLevel) != nil {
		return 0, 0, false
	}
	return uint32(itemQuality), uint32(itemLevel), true
}

// updateCriteria ports AchievementMgr::UpdateAchievementCriteria (AchievementMgr.cpp:751-1148).
func (s *session) updateCriteria(criterionType, misc1, misc2 uint32, ref criteriaRef) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	s.server.loadAchievementIndex()
	criteria := achievementIndex.criteriaByType(criterionType, misc1)
	if len(criteria) == 0 || s.cannotEarnAchievements() {
		return
	}
	totals := &criteriaTotals{}
	for _, criterion := range criteria {
		achievement, found := achievementIndex.achievement(criterion.AchievementID)
		if !found || !s.canUpdateCriteria(criterion, achievement, misc1, misc2, ref, totals) {
			continue
		}
		switch criterionType {
		case criteriaTypeWinRatedArena, criteriaTypeRollNeed, criteriaTypeRollGreed:
		default:
			if rules, exists := achievementIndex.rules(criterion.ID); exists && !s.meetsCriteriaRules(criterion, rules, misc1, misc2, ref) {
				continue
			}
		}
		if !s.advanceCriteria(criterion, misc1, misc2, ref, totals) {
			continue
		}
		if s.criterionCompleted(criterion, achievement) && !s.hasAchieved(achievement.ID) && s.achievementCompleted(achievement) {
			s.completeAchievement(achievement.ID)
		}
		if achievement.Flags&achievementFlagSumm != 0 && s.achievementCompleted(achievement) {
			s.completeAchievement(achievement.ID)
		}
		achievementIndex.mu.RLock()
		parents := achievementIndex.byReferenced[achievement.ID]
		achievementIndex.mu.RUnlock()
		for _, parentID := range parents {
			if parent, exists := achievementIndex.achievement(parentID); exists && s.achievementCompleted(parent) {
				s.completeAchievement(parentID)
			}
		}
	}
}

// canUpdateCriteria ports AchievementMgr::CanUpdateCriteria (AchievementMgr.cpp:1634-1684).
func (s *session) canUpdateCriteria(criterion achievementCriteriaEntry, achievement achievementEntry, misc1, misc2 uint32, ref criteriaRef, totals *criteriaTotals) bool {
	if achievementIndex.criteriaDisabled(criterion.ID) || achievement.InstanceID != -1 && s.player.Map != uint32(achievement.InstanceID) {
		return false
	}
	if horde := effectiveTeamFor(s.player) == 1; achievement.Faction == 0 && !horde || achievement.Faction == 1 && horde {
		return false
	}
	if !s.criteriaRequirementsMet(criterion, achievement, misc1, misc2, ref, totals) || !s.criteriaConditionsMet(criterion) {
		return false
	}
	if achievement.Flags&achievementFlagRealmFirst != 0 && s.achievementPermissions().cannotEarnRealmFirst {
		return false
	}
	return !s.criterionCompleted(criterion, achievement)
}

// criteriaConditionsMet ports AchievementMgr::ConditionsSatisfied (AchievementMgr.cpp:1686-1710).
func (s *session) criteriaConditionsMet(criterion achievementCriteriaEntry) bool {
	for _, condition := range [2][2]uint32{{criterion.ReqType1, criterion.ReqAsset1}, {criterion.ReqType2, criterion.ReqAsset2}} {
		if condition[0] == criteriaConditionBGMap && s.player.Map != condition[1] || condition[0] == criteriaConditionNotInGroup && s.groupID != 0 {
			return false
		}
	}
	return true
}

// criteriaRequirementsMet ports AchievementMgr::RequirementsSatisfied (AchievementMgr.cpp:1712-2000).
func (s *session) criteriaRequirementsMet(criterion achievementCriteriaEntry, achievement achievementEntry, misc1, misc2 uint32, ref criteriaRef, totals *criteriaTotals) bool {
	asset := criterion.Asset
	switch criterion.Type {
	case criteriaTypeCompleteDailyQuest, criteriaTypeFallWithoutDying, criteriaTypeHonorableKill, criteriaTypeWinRatedArena,
		criteriaTypeVisitBarberShop, criteriaTypeGetKillingBlows, criteriaTypeMoneyFromVendor, criteriaTypeGoldSpentForTalents,
		criteriaTypeTalentResets, criteriaTypeMoneyFromQuest, criteriaTypeGoldSpentTravel, criteriaTypeGoldSpentAtBarber,
		criteriaTypeGoldSpentForMail, criteriaTypeLootMoney, criteriaTypeSpecialPvPKill, criteriaTypeOnLogin, criteriaTypeWinDuel,
		criteriaTypeLoseDuel, criteriaTypeKillCreatureType, criteriaTypeGoldEarnedAuctions, criteriaTypeCreateAuction,
		criteriaTypeHighestAuctionBid, criteriaTypeWonAuctions, criteriaTypeHighestAuctionSold, criteriaTypeRollNeedCount,
		criteriaTypeRollGreedCount, criteriaTypeHighestHitDealt, criteriaTypeHighestHitReceived, criteriaTypeTotalDamageReceived,
		criteriaTypeHighestHealCasted, criteriaTypeTotalHealingReceived, criteriaTypeHighestHealingRecv, criteriaTypeQuestAbandoned,
		criteriaTypeFlightPathsTaken, criteriaTypeAcceptedSummonings, criteriaTypeUseLFDToGroup:
		return misc1 != 0
	case criteriaTypeWinBG, criteriaTypeCompleteBattleground, criteriaTypeDeathAtMap:
		return misc1 != 0 && asset == s.player.Map
	case criteriaTypeKillCreature, criteriaTypeKilledByCreature, criteriaTypeBeSpellTarget, criteriaTypeBeSpellTarget2,
		criteriaTypeCastSpell, criteriaTypeCastSpell2, criteriaTypeUseItem, criteriaTypeLootItem, criteriaTypeEquipItem,
		criteriaTypeDoEmote, criteriaTypeUseGameObject, criteriaTypeFishInGameObject, criteriaTypeHKClass, criteriaTypeHKRace,
		criteriaTypeBGObjective, criteriaTypeHKAtArea, criteriaTypeWinArena:
		return misc1 != 0 && misc1 == asset
	case criteriaTypeReachSkillLevel, criteriaTypeLearnSkillLevel, criteriaTypeCompleteQuestsInZone, criteriaTypeOwnItem,
		criteriaTypeGainReputation, criteriaTypeLearnSkillLineSpells, criteriaTypeLearnSkillLine:
		return misc1 == 0 || misc1 == asset
	case criteriaTypeDeath:
		if arenaType := map[uint32]uint8{1057: 2, 1107: 3, 1108: 5}[achievement.ID]; arenaType != 0 && s.activeArenaType() != arenaType {
			return false
		}
		return misc1 != 0
	case criteriaTypeDeathInDungeon:
		if misc1 == 0 || s.server.Data == nil {
			return false
		}
		entry, found, err := s.server.Data.Map(s.player.Map)
		return err == nil && found && entry.IsDungeon() && autoBalanceInstanceMaxPlayers(context.Background(), s.server, entry, uint8(s.playerSpawnMode())) == asset
	case criteriaTypeKilledByPlayer:
		return misc1 != 0 && (achievement.ID != 318 || misc2 != effectiveTeamFor(s.player))
	case criteriaTypeDeathsFrom:
		return misc1 != 0 && misc2 == asset
	case criteriaTypeCompleteQuest:
		if misc1 != 0 {
			return misc1 == asset
		}
		return s.criteriaQuestRewarded(asset, totals)
	case criteriaTypeLearnSpell:
		if misc1 != 0 && misc1 != asset {
			return false
		}
		for _, spell := range s.player.Spells {
			if spell.ID == asset {
				return !spell.Disabled
			}
		}
		return false
	case criteriaTypeLootType:
		return misc1 != 0 && misc2 != 0 && misc1 == asset
	case criteriaTypeExplore:
		return s.exploredOverlay(asset)
	case criteriaTypeEquipEpicItem:
		return misc2 != 0 && misc1 == asset
	case criteriaTypeRollNeed, criteriaTypeRollGreed:
		return misc1 != 0 && misc2 == asset
	case criteriaTypeDamageDone, criteriaTypeHealingDone:
		return misc1 != 0 && (criterion.ReqType1 != criteriaConditionBGMap || s.player.Map == criterion.ReqAsset1 && ref.player != nil)
	case criteriaTypeLootEpicItem, criteriaTypeReceiveEpicItem:
		if misc1 == 0 {
			return false
		}
		quality, _, found := s.itemQualityAndLevel(misc1)
		return found && quality >= 4
	}
	return true
}

// exploredOverlay reports whether any area of a WorldMapOverlay entry is explored (AchievementMgr.cpp:1880-1911).
func (s *session) exploredOverlay(overlayID uint32) bool {
	if s.server.Data == nil {
		return false
	}
	areas, found, err := s.server.Data.WorldMapOverlayAreas(overlayID)
	if err != nil || !found {
		return false
	}
	for _, areaID := range areas {
		areaBit, _, known, areaErr := s.server.Data.AreaTableInfo(areaID)
		if areaErr != nil || !known {
			break
		}
		if offset := uint32(areaBit) / 32; offset < playerExploredZonesCount && s.player.ExploredZones[offset]&(1<<(uint32(areaBit)%32)) != 0 {
			return true
		}
	}
	return false
}

func (s *session) activeArenaType() uint8 {
	for i := range s.bgQueues {
		if entry := &s.bgQueues[i]; entry.Active && entry.IsArena && (entry.Status == BGStatusInProgress || entry.Status == BGStatusWaitLeave) {
			return entry.ArenaType
		}
	}
	return 0
}

// enemyBattlegroundScore is Battleground::GetTeamScore for the other team of the player's battleground.
func (s *session) enemyBattlegroundScore() (uint32, bool) {
	inside := false
	for i := range s.bgQueues {
		entry := &s.bgQueues[i]
		inside = inside || entry.Active && (entry.Status == BGStatusInProgress || entry.Status == BGStatusWaitLeave)
	}
	if !inside {
		return 0, false
	}
	var alliance, horde uint32
	switch mapID := s.player.Map; mapID {
	case WSGMapID:
		s.server.wsgMu.RLock()
		state := s.server.wsgState[mapID]
		s.server.wsgMu.RUnlock()
		if state != nil {
			state.mu.Lock()
			alliance, horde = state.AllianceScore, state.HordeScore
			state.mu.Unlock()
		}
	case ABMapID:
		s.server.abMu.RLock()
		state := s.server.abState[mapID]
		s.server.abMu.RUnlock()
		if state != nil {
			state.mu.Lock()
			alliance, horde = state.AllianceResources, state.HordeResources
			state.mu.Unlock()
		}
	case EOTSMapID:
		s.server.eotsMu.RLock()
		state := s.server.eotsState[mapID]
		s.server.eotsMu.RUnlock()
		if state != nil {
			state.mu.Lock()
			alliance, horde = state.AllianceResources, state.HordeResources
			state.mu.Unlock()
		}
	}
	if effectiveTeamFor(s.player) == 0 {
		return horde, true
	}
	return alliance, true
}

func (s *session) meetsCriteriaRules(criterion achievementCriteriaEntry, rules []criteriaDataEntry, misc1, misc2 uint32, ref criteriaRef) bool {
	for _, rule := range rules {
		if !s.meetsCriteriaRule(criterion, rule, misc1, misc2, ref) {
			return false
		}
	}
	return true
}

// meetsCriteriaRule ports AchievementCriteriaData::Meets (AchievementMgr.cpp:295-468).
func (s *session) meetsCriteriaRule(criterion achievementCriteriaEntry, rule criteriaDataEntry, misc1, misc2 uint32, ref criteriaRef) bool {
	var target *playerState
	if ref.player != nil {
		target = ref.player.player
	}
	switch rule.Type {
	case criteriaDataTypeNone:
		return true
	case criteriaDataTypeTCreature:
		return ref.creature != nil && ref.creature.Entry == rule.Value1
	case criteriaDataTypeTPlayerClassRace:
		return target != nil && classRaceMatches(target, rule)
	case criteriaDataTypeSPlayerClassRace:
		return classRaceMatches(s.player, rule)
	case criteriaDataTypeTPlayerLessHealth:
		return target != nil && uint64(target.Health)*100 <= uint64(target.MaxHealth)*uint64(rule.Value1)
	case criteriaDataTypeTPlayerDead:
		return target != nil && ref.player.isDeadOrGhost() && !ref.player.deathTimer.IsZero() && (effectiveTeamFor(target) == effectiveTeamFor(s.player)) == (rule.Value1 != 0)
	case criteriaDataTypeSAura:
		return s.hasAuraEffectIndex(rule.Value1, int(rule.Value2))
	case criteriaDataTypeSArea:
		return rule.Value1 == s.player.Zone || rule.Value1 == s.areaID
	case criteriaDataTypeTAura:
		if target != nil {
			return ref.player.hasAuraEffectIndex(rule.Value1, int(rule.Value2))
		}
		return ref.creature != nil && s.server.creatureHasAuraEffectIndex(creatureAuraKeyForMotion(ref.creature), rule.Value1, int(rule.Value2))
	case criteriaDataTypeValue:
		return compareValues(int(rule.Value2), int64(misc1), int64(rule.Value1))
	case criteriaDataTypeTLevel:
		return target != nil && uint32(target.Level) >= rule.Value1 || target == nil && ref.creature != nil && ref.creature.Level >= rule.Value1
	case criteriaDataTypeTGender:
		return target != nil && uint32(target.Gender) == rule.Value1 || target == nil && ref.creature != nil && uint32(s.server.motionGender(ref.creature)) == rule.Value1
	case criteriaDataTypeScript:
		return checkAchievementCriteriaScript(rule.ScriptName, s, ref.player, ref.creature)
	case criteriaDataTypeMapDifficulty:
		mode := s.playerSpawnMode()
		if s.server.Data != nil {
			if entry, found, err := s.server.Data.Map(s.player.Map); err == nil && found && entry.IsRaid() && mode&1 != rule.Value1&1 {
				return false
			}
		}
		return mode >= rule.Value1
	case criteriaDataTypeMapPlayerCount:
		return s.server.playersCountExceptGMs(s.player.Map, s.player.InstanceID) <= rule.Value1
	case criteriaDataTypeTTeam:
		return target != nil && [2]uint32{teamAlliance, teamHorde}[effectiveTeamFor(target)] == rule.Value1
	case criteriaDataTypeSDrunk:
		return drunkenStateByValue(s.player.DrunkenState) >= rule.Value1
	case criteriaDataTypeHoliday:
		_, active := s.server.cachedActiveGameHolidays(context.Background())[int64(rule.Value1)]
		return active
	case criteriaDataTypeBGLossTeamScore:
		score, inside := s.enemyBattlegroundScore()
		return inside && score >= rule.Value1 && score <= rule.Value2
	case criteriaDataTypeInstanceScript:
		return s.checkInstanceAchievementCriteria(criterion.ID)
	case criteriaDataTypeSEquippedItem:
		entry := misc1
		if criterion.Type == criteriaTypeEquipEpicItem {
			entry = misc2
		}
		quality, level, found := s.itemQualityAndLevel(entry)
		return found && level >= rule.Value1 && quality >= rule.Value2
	case criteriaDataTypeMapID:
		return s.player.Map == rule.Value1
	case criteriaDataTypeNthBirthday:
		birthday, now := time.Unix(int64(s.server.Config.BirthdayTime), 0).AddDate(int(rule.Value1), 0, 0).Unix(), time.Now().Unix()
		return now >= birthday && now <= birthday+86400
	case criteriaDataTypeSKnownTitle:
		if s.server.Data == nil {
			return false
		}
		title, found, err := s.server.Data.CharTitle(rule.Value1)
		return err == nil && found && s.knowsTitleBit(title.MaskID)
	case criteriaDataTypeSItemQuality:
		quality, _, found := s.itemQualityAndLevel(misc1)
		return found && quality == rule.Value1
	}
	return false
}

func classRaceMatches(state *playerState, rule criteriaDataEntry) bool {
	return (rule.Value1 == 0 || uint32(state.Class) == rule.Value1) && (rule.Value2 == 0 || uint32(state.Race) == rule.Value2)
}

// advanceCriteria is the per-type progress switch of UpdateAchievementCriteria (AchievementMgr.cpp:793-1133); false skips the completion checks.
func (s *session) advanceCriteria(criterion achievementCriteriaEntry, misc1, misc2 uint32, ref criteriaRef, totals *criteriaTotals) bool {
	switch criterion.Type {
	case criteriaTypeWinBG, criteriaTypeCompleteDailyQuest, criteriaTypeCompleteBattleground, criteriaTypeDeathAtMap, criteriaTypeDeath,
		criteriaTypeDeathInDungeon, criteriaTypeKilledByCreature, criteriaTypeKilledByPlayer, criteriaTypeDeathsFrom, criteriaTypeBeSpellTarget,
		criteriaTypeCastSpell, criteriaTypeBGObjective, criteriaTypeHKAtArea, criteriaTypeWinArena, criteriaTypeHonorableKill, criteriaTypeUseItem,
		criteriaTypeHKClass, criteriaTypeHKRace, criteriaTypeDoEmote, criteriaTypeGetKillingBlows, criteriaTypeTalentResets, criteriaTypeUseGameObject,
		criteriaTypeBeSpellTarget2, criteriaTypeSpecialPvPKill, criteriaTypeFishInGameObject, criteriaTypeOnLogin, criteriaTypeWinDuel, criteriaTypeLoseDuel,
		criteriaTypeCreateAuction, criteriaTypeWonAuctions, criteriaTypeLootEpicItem, criteriaTypeReceiveEpicItem, criteriaTypeRollNeedCount,
		criteriaTypeRollGreedCount, criteriaTypeQuestAbandoned, criteriaTypeFlightPathsTaken, criteriaTypeCastSpell2, criteriaTypeAcceptedSummonings:
		s.setCriteriaProgress(criterion, 1, criteriaProgressAccumulate)
	case criteriaTypeDamageDone, criteriaTypeHealingDone, criteriaTypeMoneyFromVendor, criteriaTypeGoldSpentForTalents, criteriaTypeMoneyFromQuest,
		criteriaTypeGoldSpentTravel, criteriaTypeGoldSpentAtBarber, criteriaTypeGoldSpentForMail, criteriaTypeLootMoney, criteriaTypeGoldEarnedAuctions,
		criteriaTypeTotalDamageReceived, criteriaTypeTotalHealingReceived, criteriaTypeUseLFDToGroup:
		s.setCriteriaProgress(criterion, misc1, criteriaProgressAccumulate)
	case criteriaTypeKillCreature, criteriaTypeOwnItem, criteriaTypeLootItem, criteriaTypeKillCreatureType, criteriaTypeLootType:
		s.setCriteriaProgress(criterion, misc2, criteriaProgressAccumulate)
	case criteriaTypeHighestAuctionBid, criteriaTypeHighestAuctionSold, criteriaTypeHighestHitDealt, criteriaTypeHighestHitReceived,
		criteriaTypeHighestHealCasted, criteriaTypeHighestHealingRecv:
		s.setCriteriaProgress(criterion, misc1, criteriaProgressHighest)
	case criteriaTypeCompleteQuest, criteriaTypeLearnSpell, criteriaTypeExplore, criteriaTypeVisitBarberShop, criteriaTypeEquipEpicItem, criteriaTypeEquipItem:
		s.setCriteriaProgress(criterion, 1, criteriaProgressSet)
	case criteriaTypeReachLevel:
		s.setCriteriaProgress(criterion, uint32(s.player.Level), criteriaProgressSet)
	case criteriaTypeReachSkillLevel:
		if value := s.baseSkillValue(criterion.Asset); value != 0 {
			s.setCriteriaProgress(criterion, value, criteriaProgressSet)
		}
	case criteriaTypeLearnSkillLevel:
		for _, skill := range s.player.Skills {
			if uint32(skill.Skill) == criterion.Asset && skill.Max != 0 {
				s.setCriteriaProgress(criterion, uint32(skill.Max), criteriaProgressSet)
			}
		}
	case criteriaTypeCompleteAchievement:
		if misc1 != 0 && criterion.Asset == misc1 || misc1 == 0 && s.hasAchieved(criterion.Asset) {
			s.setCriteriaProgress(criterion, 1, criteriaProgressSet)
		}
	case criteriaTypeQuestCount:
		s.setCriteriaProgress(criterion, uint32(len(s.rewardedQuestSet(totals))), criteriaProgressSet)
	case criteriaTypeCompleteDailyQuestDaily:
		reset := int64(s.server.getWorldState(worldStateDailyQuestResetTime))
		if reset == 0 {
			reset = nextDailyQuestResetTime(time.Now(), s.server.questResetTimeHour()).Unix()
		}
		progress, exists := s.criteriaProgressFor(criterion.ID)
		missedDay := exists && int64(progress.Date) < reset-2*86400
		if misc1 == 0 {
			if missedDay {
				s.setCriteriaProgress(criterion, 0, criteriaProgressSet)
			}
			return false
		}
		if exists && !missedDay && int64(progress.Date) >= reset-86400 {
			return false
		}
		mode := criteriaProgressSet
		if exists && !missedDay {
			mode = criteriaProgressAccumulate
		}
		s.setCriteriaProgress(criterion, 1, mode)
	case criteriaTypeCompleteQuestsInZone:
		s.setCriteriaProgress(criterion, s.rewardedQuestZones(totals)[criterion.Asset], criteriaProgressSet)
	case criteriaTypeFallWithoutDying:
		s.setCriteriaProgress(criterion, misc1, criteriaProgressSet)
	case criteriaTypeWinRatedArena:
		if criterion.ReqType1 == criteriaConditionNoLose {
			if rules, exists := achievementIndex.rules(criterion.ID); !exists || !s.meetsCriteriaRules(criterion, rules, misc1, 0, ref) {
				s.setCriteriaProgress(criterion, 0, criteriaProgressSet)
				return false
			}
		}
		s.setCriteriaProgress(criterion, 1, criteriaProgressAccumulate)
	case criteriaTypeBuyBankSlot:
		s.setCriteriaProgress(criterion, uint32(s.player.BankBagSlots), criteriaProgressSet)
	case criteriaTypeGainReputation:
		for _, reputation := range s.player.Reputations {
			if standing := totalReputationStanding(reputation); reputation.FactionID == criterion.Asset && standing > 0 {
				s.setCriteriaProgress(criterion, uint32(standing), criteriaProgressSet)
			}
		}
	case criteriaTypeExaltedRep:
		s.setCriteriaProgress(criterion, s.factionsAtStanding(42000), criteriaProgressSet)
	case criteriaTypeReveredRep:
		s.setCriteriaProgress(criterion, s.factionsAtStanding(21000), criteriaProgressSet)
	case criteriaTypeHonoredRep:
		s.setCriteriaProgress(criterion, s.factionsAtStanding(9000), criteriaProgressSet)
	case criteriaTypeKnownFactions:
		visible := uint32(0)
		for _, reputation := range s.player.Reputations {
			if reputation.Flags&factionFlagVisible != 0 {
				visible++
			}
		}
		s.setCriteriaProgress(criterion, visible, criteriaProgressSet)
	case criteriaTypeRollNeed, criteriaTypeRollGreed:
		_, level, found := s.itemQualityAndLevel(misc1)
		rules, exists := achievementIndex.rules(criterion.ID)
		if !found || !exists || !s.meetsCriteriaRules(criterion, rules, level, 0, criteriaRef{}) {
			return false
		}
		s.setCriteriaProgress(criterion, 1, criteriaProgressAccumulate)
	case criteriaTypeLearnSkillLineSpells, criteriaTypeLearnSkillLine:
		s.setCriteriaProgress(criterion, s.skillLineSpellCounts(totals)[criterion.Asset], criteriaProgressSet)
	case criteriaTypeEarnHonorableKill:
		s.setCriteriaProgress(criterion, s.player.TotalKills, criteriaProgressSet)
	case criteriaTypeHighestGoldValue:
		s.setCriteriaProgress(criterion, s.player.Money, criteriaProgressHighest)
	case criteriaTypeEarnAchievementPoints:
		if misc1 != 0 {
			s.setCriteriaProgress(criterion, misc1, criteriaProgressAccumulate)
		} else {
			s.setCriteriaProgress(criterion, s.achievementPoints(), criteriaProgressSet)
		}
	case criteriaTypeHighestTeamRating, criteriaTypeHighestPersonalRating:
		if misc1 != 0 {
			if misc2 != criterion.Asset {
				return false
			}
			s.setCriteriaProgress(criterion, misc1, criteriaProgressHighest)
		} else if ratings, exists := s.arenaRatings(totals)[criterion.Asset]; exists {
			value := ratings[0]
			if criterion.Type == criteriaTypeHighestPersonalRating {
				value = ratings[1]
			}
			s.setCriteriaProgress(criterion, value, criteriaProgressHighest)
		}
	}
	return true
}

func (s *session) factionsAtStanding(standing int32) uint32 {
	count := uint32(0)
	for _, reputation := range s.player.Reputations {
		if totalReputationStanding(reputation) >= standing {
			count++
		}
	}
	return count
}

func (s *session) achievementPoints() uint32 {
	s.achievementMu.Lock()
	earned := make([]uint32, 0, len(s.earnedAchievements))
	for id := range s.earnedAchievements {
		earned = append(earned, id)
	}
	s.achievementMu.Unlock()
	points := uint32(0)
	for _, id := range earned {
		achievement, _ := achievementIndex.achievement(id)
		points += achievement.Points
	}
	return points
}

// setCriteriaProgress ports AchievementMgr::SetCriteriaProgress (AchievementMgr.cpp:1354-1424).
func (s *session) setCriteriaProgress(criterion achievementCriteriaEntry, value uint32, mode criteriaProgressMode) {
	s.achievementMu.Lock()
	timed := s.timedCriteria[criterion.ID]
	progress := s.criteriaProgress[criterion.ID]
	if criterion.StartTimer != 0 && timed == nil || progress == nil && value == 0 && criterion.StartTimer == 0 {
		s.achievementMu.Unlock()
		return
	}
	if progress == nil {
		if s.criteriaProgress == nil {
			s.criteriaProgress = make(map[uint32]*criteriaProgressState)
		}
		progress = &criteriaProgressState{CriteriaID: criterion.ID, Counter: value}
		s.criteriaProgress[criterion.ID] = progress
	} else {
		switch mode {
		case criteriaProgressAccumulate:
			value = uint32(min(uint64(progress.Counter)+uint64(value), math.MaxUint32))
		case criteriaProgressHighest:
			value = max(progress.Counter, value)
		}
		if progress.Counter == value && criterion.StartTimer == 0 {
			s.achievementMu.Unlock()
			return
		}
		progress.Counter = value
	}
	progress.Date, progress.changed = uint32(time.Now().Unix()), true
	update := *progress
	s.achievementMu.Unlock()
	if criterion.StartTimer == 0 {
		s.sendCriteriaUpdate(&update, 0, false)
		return
	}
	achievement, found := achievementIndex.achievement(criterion.AchievementID)
	completed := found && s.criterionCompleted(criterion, achievement)
	elapsed := criterion.StartTimer - min(criterion.StartTimer, uint32(max(0, time.Until(timed.ends))/time.Second))
	if completed {
		s.stopTimedCriterion(criterion.ID)
	}
	s.sendCriteriaUpdate(&update, elapsed, completed)
}

// sendCriteriaUpdate ports AchievementMgr::SendCriteriaUpdate (AchievementMgr.cpp:716-734).
func (s *session) sendCriteriaUpdate(progress *criteriaProgressState, timeElapsed uint32, timedCompleted bool) {
	packet := protocol.NewBuffer(32)
	packet.WriteU32(progress.CriteriaID)
	packet.WritePackedGUID(uint64(progress.Counter))
	packet.WritePackedGUID(s.playerGUID)
	if timedCompleted {
		packet.WriteU32(1)
	} else {
		packet.WriteU32(0)
	}
	packet.WritePackedTime(time.Unix(int64(progress.Date), 0))
	packet.WriteU32(timeElapsed)
	packet.WriteU32(0)
	_ = s.write(uint16(protocol.OpcodeSMSG_CRITERIA_UPDATE), packet.Bytes(), true)
}

// criterionCompleted ports AchievementMgr::IsCompletedCriteria (AchievementMgr.cpp:1150-1272).
func (s *session) criterionCompleted(criterion achievementCriteriaEntry, achievement achievementEntry) bool {
	if achievement.Flags&achievementFlagCounter != 0 || achievement.Flags&achievementFlagRealmFirst != 0 && s.server.realmAchievementHeld(achievement) {
		return false
	}
	progress, exists := s.criteriaProgressFor(criterion.ID)
	if !exists {
		return false
	}
	switch criterion.Type {
	case criteriaTypeKillCreature, criteriaTypeWinBG, criteriaTypeReachLevel,
		criteriaTypeReachSkillLevel, criteriaTypeQuestCount,
		criteriaTypeCompleteDailyQuestDaily, criteriaTypeCompleteQuestsInZone,
		criteriaTypeDamageDone, criteriaTypeCompleteDailyQuest,
		criteriaTypeFallWithoutDying, criteriaTypeBeSpellTarget,
		criteriaTypeBeSpellTarget2, criteriaTypeCastSpell, criteriaTypeCastSpell2,
		criteriaTypeBGObjective, criteriaTypeHKAtArea, criteriaTypeHonorableKill,
		criteriaTypeEarnHonorableKill, criteriaTypeOwnItem,
		criteriaTypeWinRatedArena, criteriaTypeHighestPersonalRating,
		criteriaTypeUseItem, criteriaTypeLootItem, criteriaTypeBuyBankSlot,
		criteriaTypeGainReputation, criteriaTypeExaltedRep,
		criteriaTypeVisitBarberShop, criteriaTypeEquipEpicItem,
		criteriaTypeRollNeed, criteriaTypeRollGreed, criteriaTypeHKClass,
		criteriaTypeHKRace, criteriaTypeDoEmote, criteriaTypeEquipItem,
		criteriaTypeMoneyFromQuest, criteriaTypeLootMoney,
		criteriaTypeUseGameObject, criteriaTypeSpecialPvPKill,
		criteriaTypeFishInGameObject, criteriaTypeLearnSkillLineSpells,
		criteriaTypeWinDuel, criteriaTypeLootType, criteriaTypeLearnSkillLine,
		criteriaTypeUseLFDToGroup, criteriaTypeGetKillingBlows,
		criteriaTypeHealingDone:
		return progress.Counter >= criterion.Quantity
	case criteriaTypeCompleteAchievement, criteriaTypeCompleteQuest, criteriaTypeLearnSpell, criteriaTypeExplore:
		return progress.Counter >= 1
	case criteriaTypeLearnSkillLevel:
		return progress.Counter >= criterion.Quantity*75
	case criteriaTypeEarnAchievementPoints:
		return progress.Counter >= 9000
	case criteriaTypeWinArena:
		return criterion.Quantity != 0 && progress.Counter >= criterion.Quantity
	case criteriaTypeOnLogin:
		return true
	}
	return false
}

// achievementCompleted ports AchievementMgr::IsCompletedAchievement (AchievementMgr.cpp:1287-1343).
func (s *session) achievementCompleted(achievement achievementEntry) bool {
	if achievement.Flags&achievementFlagCounter != 0 {
		return false
	}
	testID := achievement.ID
	if achievement.SharesCriteria != 0 {
		testID = achievement.SharesCriteria
	}
	achievementIndex.mu.RLock()
	criteria := achievementIndex.byAchieve[testID]
	achievementIndex.mu.RUnlock()
	count := uint32(0)
	if achievement.Flags&achievementFlagSumm != 0 {
		for _, criterion := range criteria {
			if progress, exists := s.criteriaProgressFor(criterion.ID); exists {
				if count += progress.Counter; count >= criterion.Quantity {
					return true
				}
			}
		}
		return false
	}
	for _, criterion := range criteria {
		if s.criterionCompleted(criterion, achievement) {
			if count++; achievement.MinimumCriteria != 0 && count >= achievement.MinimumCriteria {
				return true
			}
		}
	}
	return achievement.MinimumCriteria == 0 && len(criteria) != 0 && count == uint32(len(criteria))
}

// realmAchievementHeld ports AchievementGlobalMgr::IsRealmCompleted (AchievementMgr.cpp:2277-2299): a realm first kill
// stays open for a minute after the first earner, and a zero time means it was earned before this start.
func (s *Server) realmAchievementHeld(achievement achievementEntry) bool {
	s.realmFirstMu.Lock()
	earned, held := s.realmFirsts[achievement.ID]
	s.realmFirstMu.Unlock()
	return held && (earned.IsZero() || achievement.Flags&achievementFlagRealmFirstKill == 0 || time.Since(earned) > time.Minute)
}

func (s *Server) setRealmAchievementHeld(achievement achievementEntry) {
	if s.realmAchievementHeld(achievement) {
		return
	}
	s.realmFirstMu.Lock()
	if s.realmFirsts == nil {
		s.realmFirsts = make(map[uint32]time.Time)
	}
	s.realmFirsts[achievement.ID] = time.Now()
	s.realmFirstMu.Unlock()
}

// loadCompletedAchievements ports AchievementGlobalMgr::LoadCompletedAchievements (AchievementMgr.cpp:2545-2592).
func (s *Server) loadCompletedAchievements(ctx context.Context) {
	s.loadAchievementIndex()
	achievementIndex.mu.RLock()
	known := len(achievementIndex.achieveByID) != 0
	achievementIndex.mu.RUnlock()
	if !known || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT achievement FROM character_achievement GROUP BY achievement")
	if err != nil {
		if s.Logger != nil && !missingTable(err) {
			s.Logger.Error("completed achievements not loaded", "error", err)
		}
		return
	}
	var earned []uint32
	for rows.Next() {
		var id uint32
		if rows.Scan(&id) == nil {
			earned = append(earned, id)
		}
	}
	_ = rows.Close()
	realmFirsts := make(map[uint32]time.Time)
	for _, id := range earned {
		achievement, found := achievementIndex.achievement(id)
		if !found {
			if s.Logger != nil {
				s.Logger.Error("unknown achievement removed from character_achievement", "achievement", id)
			}
			_, _ = s.CharactersStore.ExecStatement(ctx, "CHAR_DEL_INVALID_ACHIEVMENT", id)
		} else if achievement.Flags&achievementFlagRealmFirst != 0 {
			realmFirsts[id] = time.Time{}
		}
	}
	s.realmFirstMu.Lock()
	s.realmFirsts = realmFirsts
	s.realmFirstMu.Unlock()
}

// startTimedAchievement ports AchievementMgr::StartTimedAchievement (AchievementMgr.cpp:1461-1485).
func (s *session) startTimedAchievement(timedType, entry uint32) {
	if s.player == nil || s.server == nil {
		return
	}
	s.server.loadAchievementIndex()
	for _, criterion := range achievementIndex.timedCriteria(timedType, entry) {
		achievement, found := achievementIndex.achievement(criterion.AchievementID)
		if found && s.criterionCompleted(criterion, achievement) {
			continue
		}
		duration := time.Duration(criterion.StartTimer) * time.Second
		timed := &timedCriterion{ends: time.Now().Add(duration)}
		s.achievementMu.Lock()
		if s.timedCriteria[criterion.ID] != nil {
			s.achievementMu.Unlock()
			continue
		}
		if s.timedCriteria == nil {
			s.timedCriteria = make(map[uint32]*timedCriterion)
		}
		timed.timer = time.AfterFunc(duration, func() { s.expireTimedAchievement(criterion.ID, timed) })
		s.timedCriteria[criterion.ID] = timed
		s.achievementMu.Unlock()
		s.setCriteriaProgress(criterion, 0, criteriaProgressSet)
	}
}

// expireTimedAchievement is the time-up arm of AchievementMgr::UpdateTimedAchievements (AchievementMgr.cpp:1437-1459).
func (s *session) expireTimedAchievement(criteriaID uint32, timed *timedCriterion) {
	s.achievementMu.Lock()
	if s.timedCriteria[criteriaID] != timed {
		s.achievementMu.Unlock()
		return
	}
	delete(s.timedCriteria, criteriaID)
	s.achievementMu.Unlock()
	s.removeCriteriaProgress(criteriaID)
}

// removeTimedAchievements ports AchievementMgr::RemoveTimedAchievement (AchievementMgr.cpp:1487-1506).
func (s *session) removeTimedAchievements(timedType, entry uint32) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	s.server.loadAchievementIndex()
	for _, criterion := range achievementIndex.timedCriteria(timedType, entry) {
		if s.stopTimedCriterion(criterion.ID) {
			s.removeCriteriaProgress(criterion.ID)
		}
	}
}

func (s *session) stopTimedCriterion(criteriaID uint32) bool {
	s.achievementMu.Lock()
	defer s.achievementMu.Unlock()
	timed := s.timedCriteria[criteriaID]
	if timed == nil {
		return false
	}
	timed.timer.Stop()
	delete(s.timedCriteria, criteriaID)
	return true
}

func (s *session) stopTimedAchievements() {
	if s == nil {
		return
	}
	s.achievementMu.Lock()
	defer s.achievementMu.Unlock()
	for _, timed := range s.timedCriteria {
		timed.timer.Stop()
	}
	s.timedCriteria = nil
}

// removeCriteriaProgress ports AchievementMgr::RemoveCriteriaProgress (AchievementMgr.cpp:1426-1440).
func (s *session) removeCriteriaProgress(criteriaID uint32) {
	s.achievementMu.Lock()
	_, exists := s.criteriaProgress[criteriaID]
	delete(s.criteriaProgress, criteriaID)
	s.achievementMu.Unlock()
	if !exists {
		return
	}
	packet := protocol.NewBuffer(4)
	packet.WriteU32(criteriaID)
	_ = s.write(uint16(protocol.OpcodeSMSG_CRITERIA_DELETED), packet.Bytes(), true)
}

// achievementChanges is what one save writes: the entries AchievementMgr marks as changed.
type achievementChanges struct {
	earned   map[uint32]uint32
	progress []criteriaProgressState
}

func (s *session) takeAchievementChanges() achievementChanges {
	s.achievementMu.Lock()
	defer s.achievementMu.Unlock()
	changes := achievementChanges{earned: s.changedAchievements}
	s.changedAchievements = nil
	for _, progress := range s.criteriaProgress {
		if progress.changed {
			changes.progress = append(changes.progress, *progress)
			progress.changed = false
		}
	}
	return changes
}

func (s *session) restoreAchievementChanges(changes achievementChanges) {
	s.achievementMu.Lock()
	defer s.achievementMu.Unlock()
	for id, date := range changes.earned {
		if s.changedAchievements == nil {
			s.changedAchievements = make(map[uint32]uint32)
		}
		s.changedAchievements[id] = date
	}
	for _, saved := range changes.progress {
		if progress := s.criteriaProgress[saved.CriteriaID]; progress != nil {
			progress.changed = true
		}
	}
}

// saveAchievements ports AchievementMgr::SaveToDB (AchievementMgr.cpp:553-606).
func (s *session) saveAchievements(ctx context.Context, tx *sql.Tx, changes achievementChanges) error {
	exec := func(id database.StatementID, args ...any) error {
		if _, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, id, args...); err != nil && !missingTable(err) {
			return err
		}
		return nil
	}
	for id, date := range changes.earned {
		if err := exec("CHAR_DEL_CHAR_ACHIEVEMENT_BY_ACHIEVEMENT", id, s.playerGUID); err != nil {
			return err
		}
		if err := exec("CHAR_INS_CHAR_ACHIEVEMENT", s.playerGUID, id, date); err != nil {
			return err
		}
	}
	for _, progress := range changes.progress {
		if err := exec("CHAR_DEL_CHAR_ACHIEVEMENT_PROGRESS_BY_CRITERIA", s.playerGUID, progress.CriteriaID); err != nil {
			return err
		}
		if progress.Counter == 0 {
			continue
		}
		if err := exec("CHAR_INS_CHAR_ACHIEVEMENT_PROGRESS", s.playerGUID, progress.CriteriaID, progress.Counter, progress.Date); err != nil {
			return err
		}
	}
	return nil
}

// criteriaQuest is what the quest criteria read from a quest template.
type criteriaQuest struct {
	sort       int32
	repeatable bool
}

// criteriaQuests reads the sort and repeatable state of every quest once; `.reload quest_template` drops it.
func (s *Server) criteriaQuests() map[uint32]criteriaQuest {
	achievementIndex.mu.RLock()
	quests := achievementIndex.quests
	achievementIndex.mu.RUnlock()
	if quests != nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return quests
	}
	rows, err := s.WorldStore.DB.Query("SELECT q.ID, COALESCE(q.QuestSortID, 0), COALESCE(q.Flags, 0), COALESCE(a.SpecialFlags, 0) FROM quest_template q LEFT JOIN quest_template_addon a ON a.ID = q.ID")
	if err != nil {
		return nil
	}
	defer rows.Close()
	quests = make(map[uint32]criteriaQuest)
	for rows.Next() {
		var id uint32
		var sortID, flags, special int64
		if rows.Scan(&id, &sortID, &flags, &special) == nil {
			quests[id] = criteriaQuest{sort: int32(sortID), repeatable: special&(questSpecialRepeatable|0x10) != 0 || flags&0x9000 != 0}
		}
	}
	achievementIndex.mu.Lock()
	achievementIndex.quests = quests
	achievementIndex.mu.Unlock()
	return quests
}

func (s *Server) forgetCriteriaQuests() {
	achievementIndex.mu.Lock()
	achievementIndex.quests = nil
	achievementIndex.mu.Unlock()
}

// loadDisabledCriteria reads the DISABLE_TYPE_ACHIEVEMENT_CRITERIA rows of DisableMgr.
func (s *Server) loadDisabledCriteria() map[uint32]struct{} {
	disabled := make(map[uint32]struct{})
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return disabled
	}
	rows, err := s.WorldStore.DB.Query("SELECT entry FROM disables WHERE sourceType = 4")
	if err != nil {
		return disabled
	}
	defer rows.Close()
	for rows.Next() {
		var id uint32
		if rows.Scan(&id) == nil {
			disabled[id] = struct{}{}
		}
	}
	return disabled
}

// reloadAchievementTable reads one achievement table again for the reload commands.
func (s *Server) reloadAchievementTable(table string) {
	s.loadAchievementIndex()
	achievementIndex.mu.RLock()
	criteria, achievements, rewards := achievementIndex.byID, achievementIndex.achieveByID, achievementIndex.rewards
	achievementIndex.mu.RUnlock()
	switch table {
	case "achievement_criteria_data":
		rules := s.loadCriteriaData(criteria)
		achievementIndex.mu.Lock()
		achievementIndex.criteriaData = rules
		achievementIndex.mu.Unlock()
	case "achievement_reward":
		rewards = s.loadAchievementRewards(achievements)
		achievementIndex.mu.Lock()
		achievementIndex.rewards = rewards
		achievementIndex.mu.Unlock()
	case "achievement_reward_locale":
		locales := s.loadAchievementRewardLocales(rewards)
		achievementIndex.mu.Lock()
		achievementIndex.rewardLocales = locales
		achievementIndex.mu.Unlock()
	case "disables":
		disabled := s.loadDisabledCriteria()
		achievementIndex.mu.Lock()
		achievementIndex.disabled = disabled
		achievementIndex.mu.Unlock()
	}
}

// loadCriteriaData ports AchievementGlobalMgr::LoadAchievementCriteriaData (AchievementMgr.cpp:2393-2543).
func (s *Server) loadCriteriaData(criteria map[uint32]achievementCriteriaEntry) map[uint32][]criteriaDataEntry {
	data := make(map[uint32][]criteriaDataEntry)
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return data
	}
	rows, err := s.WorldStore.DB.Query("SELECT criteria_id, type, value1, value2, ScriptName FROM achievement_criteria_data")
	if err != nil {
		if s.Logger != nil && !missingTable(err) {
			s.Logger.Error("achievement_criteria_data not loaded", "error", err)
		}
		return data
	}
	type criteriaRow struct {
		id   uint32
		rule criteriaDataEntry
	}
	var loaded []criteriaRow
	for rows.Next() {
		var row criteriaRow
		if rows.Scan(&row.id, &row.rule.Type, &row.rule.Value1, &row.rule.Value2, &row.rule.ScriptName) == nil {
			loaded = append(loaded, row)
		}
	}
	_ = rows.Close()
	for _, row := range loaded {
		criterion, found := criteria[row.id]
		problem := "non-existing criteria"
		if found {
			problem = s.criteriaDataProblem(criterion, row.rule)
		}
		if problem != "" {
			if s.Logger != nil {
				s.Logger.Error("achievement_criteria_data row ignored", "criteria", row.id, "criteria_type", criterion.Type, "type", row.rule.Type, "value1", row.rule.Value1, "value2", row.rule.Value2, "reason", problem)
			}
			continue
		}
		if row.rule.Type == criteriaDataTypeNone {
			data[row.id] = append([]criteriaDataEntry{}, data[row.id]...)
			continue
		}
		data[row.id] = append(data[row.id], row.rule)
	}
	return data
}

// criteriaDataProblem ports AchievementCriteriaData::IsValid (AchievementMgr.cpp:48-293); empty means the row is valid.
func (s *Server) criteriaDataProblem(criterion achievementCriteriaEntry, rule criteriaDataEntry) string {
	switch criterion.Type {
	case criteriaTypeKillCreature, criteriaTypeKillCreatureType, criteriaTypeWinBG, criteriaTypeDeathInDungeon, criteriaTypeFallWithoutDying,
		criteriaTypeCompleteQuest, criteriaTypeCastSpell, criteriaTypeWinRatedArena, criteriaTypeDoEmote, criteriaTypeSpecialPvPKill,
		criteriaTypeWinDuel, criteriaTypeLootType, criteriaTypeCastSpell2, criteriaTypeBeSpellTarget, criteriaTypeBeSpellTarget2,
		criteriaTypeEquipEpicItem, criteriaTypeRollNeed, criteriaTypeRollGreed, criteriaTypeBGObjective, criteriaTypeHonorableKill,
		criteriaTypeCompleteDailyQuest, criteriaTypeUseItem, criteriaTypeGetKillingBlows, criteriaTypeReachLevel, criteriaTypeOnLogin,
		criteriaTypeLootEpicItem, criteriaTypeReceiveEpicItem:
	default:
		if rule.Type != criteriaDataTypeScript {
			return "non-supported criteria type"
		}
	}
	const playableClasses, playableRaces = 0x5FF, raceMaskAlliance | raceMaskHorde
	classRaceProblem := func() string {
		if rule.Value1 != 0 && uint32(1)<<(rule.Value1-1)&playableClasses == 0 {
			return "non-existing class"
		}
		if rule.Value2 != 0 && uint32(1)<<(rule.Value2-1)&playableRaces == 0 {
			return "non-existing race"
		}
		return ""
	}
	check := func(valid bool, problem string) string {
		if valid {
			return ""
		}
		return problem
	}
	switch rule.Type {
	case criteriaDataTypeNone, criteriaDataTypeInstanceScript, criteriaDataTypeNthBirthday, criteriaDataTypeBGLossTeamScore:
		return ""
	case criteriaDataTypeTCreature:
		return check(rule.Value1 != 0 && s.worldTemplateExists("creature_template", rule.Value1), "non-existing creature")
	case criteriaDataTypeTPlayerClassRace:
		return classRaceProblem()
	case criteriaDataTypeTPlayerLessHealth:
		return check(rule.Value1 >= 1 && rule.Value1 <= 100, "wrong percent")
	case criteriaDataTypeTPlayerDead:
		return check(rule.Value1 <= 1, "wrong boolean")
	case criteriaDataTypeSAura, criteriaDataTypeTAura:
		if s.Data == nil {
			return "wrong spell"
		}
		spell, found, err := s.Data.Spell(rule.Value1)
		if err != nil || !found {
			return "wrong spell"
		}
		if rule.Value2 >= 3 {
			return "wrong spell effect index"
		}
		return check(spell.Effects[rule.Value2].Aura != 0, "non-aura spell effect")
	case criteriaDataTypeSArea:
		if s.Data == nil {
			return "wrong area"
		}
		_, found, err := s.Data.Area(rule.Value1)
		return check(err == nil && found, "wrong area")
	case criteriaDataTypeValue:
		return check(rule.Value2 < 5, "wrong comparison type")
	case criteriaDataTypeTLevel:
		return check(rule.Value1 <= 255, "wrong minimum level")
	case criteriaDataTypeTGender:
		return check(rule.Value1 <= 2, "wrong gender")
	case criteriaDataTypeScript:
		return check(strings.TrimSpace(rule.ScriptName) != "", "no ScriptName")
	case criteriaDataTypeMapDifficulty:
		return check(rule.Value1 < 4, "wrong difficulty")
	case criteriaDataTypeMapPlayerCount:
		return check(rule.Value1 > 0, "wrong player count")
	case criteriaDataTypeTTeam:
		return check(rule.Value1 == teamAlliance || rule.Value1 == teamHorde, "unknown team")
	case criteriaDataTypeSDrunk:
		return check(rule.Value1 < 4, "unknown drunken state")
	case criteriaDataTypeHoliday:
		if s.Data == nil {
			return "unknown holiday"
		}
		file, err := s.Data.File("Holidays")
		if err != nil {
			return "unknown holiday"
		}
		_, found := file.Find(rule.Value1)
		return check(found, "unknown holiday")
	case criteriaDataTypeSEquippedItem:
		return check(rule.Value2 < 8, "unknown quality")
	case criteriaDataTypeSItemQuality:
		return check(rule.Value1 < 8, "unknown quality")
	case criteriaDataTypeMapID:
		if s.Data == nil {
			return "unknown map"
		}
		_, found, err := s.Data.Map(rule.Value1)
		return check(err == nil && found, "unknown map")
	case criteriaDataTypeSPlayerClassRace:
		if rule.Value1 == 0 && rule.Value2 == 0 {
			return "no class or race"
		}
		return classRaceProblem()
	case criteriaDataTypeSKnownTitle:
		if s.Data == nil {
			return "unknown title"
		}
		_, found, err := s.Data.CharTitle(rule.Value1)
		return check(err == nil && found, "unknown title")
	}
	return "non-supported data type"
}

// reportMissingCriteriaData is the post-load check of LoadAchievementCriteriaData (AchievementMgr.cpp:2470-2541).
func (s *Server) reportMissingCriteriaData() {
	if s.Logger == nil || len(achievementIndex.criteriaData) == 0 {
		return
	}
	for id, criterion := range achievementIndex.byID {
		achievement, known := achievementIndex.achieveByID[criterion.AchievementID]
		expected := false
		switch criterion.Type {
		case criteriaTypeKillCreature, criteriaTypeWinBG, criteriaTypeFallWithoutDying, criteriaTypeBeSpellTarget, criteriaTypeCastSpell,
			criteriaTypeBGObjective, criteriaTypeHonorableKill, criteriaTypeEquipEpicItem, criteriaTypeRollNeed, criteriaTypeRollGreed,
			criteriaTypeGetKillingBlows, criteriaTypeBeSpellTarget2, criteriaTypeSpecialPvPKill, criteriaTypeOnLogin,
			criteriaTypeKillCreatureType, criteriaTypeCastSpell2:
			expected = true
		case criteriaTypeCompleteQuest:
			expected = known && achievement.ID == 1282
		case criteriaTypeWinRatedArena:
			expected = criterion.ReqType1 == criteriaConditionNoLose
		case criteriaTypeDoEmote, criteriaTypeWinDuel:
			expected = criterion.Quantity != 0
		case criteriaTypeLootType:
			expected = criterion.Quantity == 1
		case criteriaTypeCompleteDailyQuest, criteriaTypeUseItem:
			expected = known && (achievement.Category == achievementCategoryChildrensWeek || achievement.ID == 1785)
		}
		_, exists := achievementIndex.criteriaData[id]
		_, disabled := achievementIndex.disabled[id]
		if expected && !exists && !disabled {
			s.Logger.Error("achievement_criteria_data has no expected data", "criteria", id, "criteria_type", criterion.Type, "achievement", criterion.AchievementID)
		}
	}
}

// loadAchievementRewards ports AchievementGlobalMgr::LoadRewards (AchievementMgr.cpp:2589-2703).
func (s *Server) loadAchievementRewards(achievements map[uint32]achievementEntry) map[uint32]achievementReward {
	rewards := make(map[uint32]achievementReward)
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return rewards
	}
	rows, err := s.WorldStore.DB.Query("SELECT ID, TitleA, TitleH, ItemID, Sender, COALESCE(Subject, ''), COALESCE(Body, ''), MailTemplateID FROM achievement_reward")
	if err != nil {
		if s.Logger != nil && !missingTable(err) {
			s.Logger.Error("achievement_reward not loaded", "error", err)
		}
		return rewards
	}
	loaded := make(map[uint32]achievementReward)
	for rows.Next() {
		var id uint32
		var reward achievementReward
		if rows.Scan(&id, &reward.titles[0], &reward.titles[1], &reward.item, &reward.sender, &reward.subject, &reward.body, &reward.mailTemplate) == nil {
			loaded[id] = reward
		}
	}
	_ = rows.Close()
	report := func(id uint32, problem string) {
		if s.Logger != nil {
			s.Logger.Error("achievement_reward row corrected", "achievement", id, "reason", problem)
		}
	}
	for id, reward := range loaded {
		achievement, found := achievements[id]
		if !found {
			report(id, "wrong achievement, ignored")
			continue
		}
		if reward.titles == [2]uint32{} && reward.sender == 0 {
			report(id, "no title or mail, ignored")
			continue
		}
		if achievement.Faction == -1 && (reward.titles[0] == 0) != (reward.titles[1] == 0) {
			report(id, "title for only one team")
		}
		for i, titleID := range reward.titles {
			if titleID == 0 || s.Data == nil {
				continue
			}
			if _, known, titleErr := s.Data.CharTitle(titleID); titleErr != nil || !known {
				report(id, "invalid title, set to 0")
				reward.titles[i] = 0
			}
		}
		if reward.sender != 0 {
			if !s.worldTemplateExists("creature_template", reward.sender) {
				report(id, "invalid sender, mail reward skipped")
				reward.sender = 0
			}
		} else if reward.item != 0 || reward.subject != "" || reward.body != "" || reward.mailTemplate != 0 {
			report(id, "item or mail data without a sender")
		}
		if reward.mailTemplate != 0 && s.Data != nil {
			if _, known, mailErr := s.Data.MailTemplate(reward.mailTemplate); mailErr != nil || !known {
				report(id, "invalid mail template")
				reward.mailTemplate = 0
			} else if reward.subject != "" || reward.body != "" {
				report(id, "mail template together with a subject or text")
			}
		}
		if reward.item != 0 && !s.worldTemplateExists("item_template", reward.item) {
			report(id, "invalid item, mail goes out without it")
			reward.item = 0
		}
		rewards[id] = reward
	}
	return rewards
}

// loadAchievementRewardLocales ports AchievementGlobalMgr::LoadRewardLocales (AchievementMgr.cpp:2705-2742).
func (s *Server) loadAchievementRewardLocales(rewards map[uint32]achievementReward) map[uint32]map[string]achievementRewardText {
	locales := make(map[uint32]map[string]achievementRewardText)
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return locales
	}
	rows, err := s.WorldStore.DB.Query("SELECT ID, Locale, COALESCE(Subject, ''), COALESCE(Body, '') FROM achievement_reward_locale")
	if err != nil {
		if s.Logger != nil && !missingTable(err) {
			s.Logger.Error("achievement_reward_locale not loaded", "error", err)
		}
		return locales
	}
	defer rows.Close()
	for rows.Next() {
		var id uint32
		var locale string
		var text achievementRewardText
		if rows.Scan(&id, &locale, &text.subject, &text.body) != nil || locale == localeNames[0] {
			continue
		}
		if _, found := rewards[id]; !found {
			if s.Logger != nil {
				s.Logger.Error("achievement_reward_locale row without a reward", "achievement", id)
			}
			continue
		}
		if locales[id] == nil {
			locales[id] = make(map[string]achievementRewardText)
		}
		locales[id][locale] = text
	}
	return locales
}

func (s *Server) worldTemplateExists(table string, entry uint32) bool {
	var one int
	return s.WorldStore != nil && s.WorldStore.DB != nil && s.WorldStore.DB.QueryRow("SELECT 1 FROM "+table+" WHERE entry = ?", entry).Scan(&one) == nil
}
