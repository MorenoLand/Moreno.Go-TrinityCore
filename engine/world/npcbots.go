package world

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/config"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	BotInventorySize          = 18
	BotRoleTank               = uint16(0x001)
	BotRoleDPS                = uint16(0x002)
	BotRoleHeal               = uint16(0x004)
	BotRoleRanged             = uint16(0x008)
	BotClassDeathKnight       = uint8(6)
	BotClassBlademaster       = uint8(12)
	BotClassObsidianDestroyer = uint8(13)
	BotClassArchmage          = uint8(14)
	BotClassDreadlord         = uint8(15)
	BotClassSpellbreaker      = uint8(16)
	BotClassDarkRanger        = uint8(17)
)

type BotAssignResult uint16

const (
	BotAddDisabled         BotAssignResult = 0x001
	BotAddAlreadyHave      BotAssignResult = 0x002
	BotAddMaxExceeded      BotAssignResult = 0x004
	BotAddMaxClassExceeded BotAssignResult = 0x008
	BotAddCannotAfford     BotAssignResult = 0x010
	BotAddInstanceLimit    BotAssignResult = 0x020
	BotAddBusy             BotAssignResult = 0x040
	BotAddNotAvailable     BotAssignResult = 0x080
	BotAddSuccess          BotAssignResult = 0x100
	BotAddLevelGate        BotAssignResult = 0x200

	BotAddFatal BotAssignResult = BotAddDisabled | BotAddCannotAfford | BotAddMaxExceeded | BotAddMaxClassExceeded
)

type NpcBotUpdateType uint8

const (
	NpcBotUpdateOwner NpcBotUpdateType = iota + 1
	NpcBotUpdateRoles
	NpcBotUpdateSpec
	NpcBotUpdateDisabledSpells
	NpcBotUpdateFaction
	NpcBotUpdateEquips
	NpcBotUpdateErase
)

type NpcBotData struct {
	Entry          uint32
	Owner          uint32
	Roles          uint16
	Spec           uint8
	Faction        uint32
	Equips         [BotInventorySize]uint32
	DisabledSpells []uint32
}

type NpcBotAppearanceData struct {
	Entry     uint32
	Gender    uint8
	Skin      uint8
	Face      uint8
	Hair      uint8
	HairColor uint8
	Features  uint8
}

type NpcBotExtras struct {
	Entry uint32
	Class uint8
	Race  uint8
}

type NPCBotManager struct {
	characters *database.Store
	world      *database.Store
	config     config.NPCBotConfig
	mu         sync.RWMutex
	loaded     bool
	bots       map[uint32]NpcBotData
	appearance map[uint32]NpcBotAppearanceData
	extras     map[uint32]NpcBotExtras
}

func NewNPCBotManager(characters, world *database.Store, cfg config.NPCBotConfig) *NPCBotManager {
	return &NPCBotManager{characters: characters, world: world, config: cfg, bots: make(map[uint32]NpcBotData), appearance: make(map[uint32]NpcBotAppearanceData), extras: make(map[uint32]NpcBotExtras)}
}

func (m *NPCBotManager) Initialize(ctx context.Context) error {
	m.mu.Lock()
	if m.loaded {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	if !m.config.Enable {
		m.mu.Lock()
		m.loaded = true
		m.mu.Unlock()
		return nil
	}
	appearance, err := loadNpcBotAppearance(ctx, m.world)
	if err != nil {
		return err
	}
	extras, err := loadNpcBotExtras(ctx, m.world)
	if err != nil {
		return err
	}
	bots, err := loadNpcBotData(ctx, m.characters)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.appearance = appearance
	m.extras = extras
	m.bots = bots
	m.loaded = true
	m.mu.Unlock()
	return nil
}

func (m *NPCBotManager) Loaded() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.loaded
}

func (m *NPCBotManager) Config() config.NPCBotConfig {
	return m.config
}

func (m *NPCBotManager) Get(entry uint32) (NpcBotData, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.bots[entry]
	if !ok {
		return NpcBotData{}, false
	}
	data.DisabledSpells = append([]uint32(nil), data.DisabledSpells...)
	return data, true
}

func (m *NPCBotManager) Appearance(entry uint32) (NpcBotAppearanceData, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.appearance[entry]
	return data, ok
}

func (m *NPCBotManager) Extras(entry uint32) (NpcBotExtras, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	data, ok := m.extras[entry]
	return data, ok
}

func (m *NPCBotManager) Snapshot() []NpcBotData {
	m.mu.RLock()
	result := make([]NpcBotData, 0, len(m.bots))
	for _, data := range m.bots {
		data.DisabledSpells = append([]uint32(nil), data.DisabledSpells...)
		result = append(result, data)
	}
	m.mu.RUnlock()
	sort.Slice(result, func(i, j int) bool { return result[i].Entry < result[j].Entry })
	return result
}

func (m *NPCBotManager) Add(ctx context.Context, entry uint32, roles uint16, spec uint8, faction uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.bots[entry]; exists {
		return fmt.Errorf("npcbot %d already exists", entry)
	}
	if _, err := m.characters.ExecStatement(ctx, "CHAR_INS_NPCBOT", entry, roles, spec, faction); err != nil {
		return err
	}
	m.bots[entry] = NpcBotData{Entry: entry, Roles: roles, Spec: spec, Faction: faction}
	return nil
}

func (m *NPCBotManager) Update(ctx context.Context, entry uint32, kind NpcBotUpdateType, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.bots[entry]
	if !ok {
		return fmt.Errorf("npcbot %d not found", entry)
	}
	switch kind {
	case NpcBotUpdateOwner:
		owner, err := asUint32(value)
		if err != nil {
			return err
		}
		if _, err := m.characters.ExecStatement(ctx, "CHAR_UPD_NPCBOT_OWNER", owner, entry); err != nil {
			return err
		}
		data.Owner = owner
	case NpcBotUpdateRoles:
		roles, err := asUint16(value)
		if err != nil {
			return err
		}
		if _, err := m.characters.ExecStatement(ctx, "CHAR_UPD_NPCBOT_ROLES", roles, entry); err != nil {
			return err
		}
		data.Roles = roles
	case NpcBotUpdateSpec:
		spec, err := asUint8(value)
		if err != nil {
			return err
		}
		if _, err := m.characters.ExecStatement(ctx, "CHAR_UPD_NPCBOT_SPEC", spec, entry); err != nil {
			return err
		}
		data.Spec = spec
	case NpcBotUpdateFaction:
		faction, err := asUint32(value)
		if err != nil {
			return err
		}
		if _, err := m.characters.ExecStatement(ctx, "CHAR_UPD_NPCBOT_FACTION", faction, entry); err != nil {
			return err
		}
		data.Faction = faction
	case NpcBotUpdateDisabledSpells:
		spells, err := asSpellList(value)
		if err != nil {
			return err
		}
		if _, err := m.characters.ExecStatement(ctx, "CHAR_UPD_NPCBOT_DISABLED_SPELLS", formatSpellList(spells), entry); err != nil {
			return err
		}
		data.DisabledSpells = spells
	case NpcBotUpdateEquips:
		equips, err := asEquips(value)
		if err != nil {
			return err
		}
		args := make([]any, 0, BotInventorySize+1)
		for _, equip := range equips {
			args = append(args, equip)
		}
		args = append(args, entry)
		if _, err := m.characters.ExecStatement(ctx, "CHAR_UPD_NPCBOT_EQUIP", args...); err != nil {
			return err
		}
		data.Equips = equips
	case NpcBotUpdateErase:
		if _, err := m.characters.ExecStatement(ctx, "CHAR_DEL_NPCBOT", entry); err != nil {
			return err
		}
		delete(m.bots, entry)
		return nil
	default:
		return fmt.Errorf("unsupported npcbot update type %d", kind)
	}
	m.bots[entry] = data
	return nil
}

func (m *NPCBotManager) UpdateOwnerAll(ctx context.Context, previousOwner, owner uint32) error {
	// C++: BotMgr::RemoveAllBots loops RemoveBot per bot (botmgr.cpp:777-781),
	// and RemoveBot's temp-bot deferral arm (botmgr.cpp:803-808, IsTempBot ==
	// entry 70552, bot_ai.h:114) returns before the NPCBOT_UPDATE_OWNER write
	// (:820-826) — temp-bot rows never get their owner reset on dismiss, so
	// the write is issued per non-temp entry. (The character-delete leg,
	// Player.cpp:4534 UpdateNpcBotDataAll, is intentionally unfiltered and is
	// queued separately — this method's only caller is the dismiss path.)
	m.mu.Lock()
	defer m.mu.Unlock()
	for entry, data := range m.bots {
		if data.Owner != previousOwner || entry == npcBotEntryMirrorImage {
			continue
		}
		if _, err := m.characters.ExecStatement(ctx, "CHAR_UPD_NPCBOT_OWNER", owner, entry); err != nil {
			return err
		}
		data.Owner = owner
		m.bots[entry] = data
	}
	return nil
}

// ReleaseOwnerCache sweeps the in-memory mirror after a character delete.
// Player::DeleteFromDB CHAR_DELETE_REMOVE (Player.cpp:4532-4534) resets
// characters_npcbot owners via BotDataMgr::UpdateNpcBotDataAll
// (botdatamgr.cpp:388-406, CHAR_UPD_NPCBOT_OWNER_ALL — "UPDATE
// characters_npcbot SET owner = ? WHERE owner = ?", intentionally unfiltered,
// temp rows included). The DB write lands inside deleteCharacterOwnedState's
// tx; this mirrors the same unfiltered reset into the manager's
// startup-loaded cache. C++ keeps no such cache (BotDataMgr is stateless),
// so the sweep has no C++ counterpart — it exists only to keep Go's mirror
// from going stale. Must be called after the delete tx commits.
func (m *NPCBotManager) ReleaseOwnerCache(previousOwner uint32) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for entry, data := range m.bots {
		if data.Owner != previousOwner {
			continue
		}
		data.Owner = 0
		m.bots[entry] = data
	}
}

func (m *NPCBotManager) CountByOwner(owner uint32) uint8 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.loaded {
		return 0
	}
	count := uint8(0)
	for _, data := range m.bots {
		if data.Owner == owner {
			count++
		}
	}
	return count
}

// MaxNPCBots exposes the maxNPCBots() cap for the botgiver hire menu
// (BotMgr::GetMaxNpcBots, botmgr.h).
func (m *NPCBotManager) MaxNPCBots() uint32 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.maxNPCBots()
}

// MaxNPCBotsPerClass exposes the per-class cap for the botgiver hire menu
// (BotMgr::GetMaxClassBots, botmgr.h: NPCBotConfig::MaxBotsPerClass).
func (m *NPCBotManager) MaxNPCBotsPerClass() uint32 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.config.MaxBotsPerClass
}

// ClassBotCount counts the bots of one class owned by a player == the
// botgiver HIRE arm's per-class loop over player->GetBotMgr()->GetBotMap()
// with GetBotClass() == botclass (botgiver.cpp OnGossipSelect HIRE arm).
func (m *NPCBotManager) ClassBotCount(owner uint32, class uint8) uint32 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var count uint32
	for entry, data := range m.bots {
		if data.Owner != owner {
			continue
		}
		if extra, ok := m.extras[entry]; ok && extra.Class == class {
			count++
		}
	}
	return count
}

// FreeBotEntries lists unowned bots of one class for the botgiver HIRE_CLASS
// menu == the _existingBots loop in botgiver.cpp filtered by
// GetBotClass() == botclass, IsAlive, !IsTempBot, !GetBotOwnerGuid and
// !HasAura(BERSERK). The Go mirror has no live-bot model, so the alive,
// CCed/teleporting/casting and aura legs have no bridge (same no-bridge
// family as the teleport-busy note in the addBot audit): free means an
// unowned mirror row, and the temp exclusion is bridged by entry
// (npcBotEntryMirrorImage == BOT_ENTRY_MIRROR_IMAGE_BM, botcommon.h:17).
// Sorted by entry for a deterministic menu order.
func (m *NPCBotManager) FreeBotEntries(class uint8) []uint32 {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var entries []uint32
	for entry, data := range m.bots {
		if data.Owner != 0 || entry == npcBotEntryMirrorImage {
			continue
		}
		if extra, ok := m.extras[entry]; ok && extra.Class == class {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i] < entries[j] })
	return entries
}

// HireCost is BotMgr::GetNpcBotCost(level, botclass) (botmgr.cpp:1014): the
// hire price shown in the botgiver HIRE menu labels and re-checked in the
// HIRE_CLASS arm before listing bots.
func (m *NPCBotManager) HireCost(level, class uint8) uint64 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return NpcBotCost(level, class, m.config.Cost)
}

// dismissableCountByOwner mirrors the remove-all HaveBot() gates: temp bots
// (entry 70552, bot_ai.h:114) are deferred out of RemoveBot's DB-write arm
// (botmgr.cpp:803-808), so only non-temp ownership decides the "Npcbots are
// not found!" / "Some npcbots were not removed!" gates.
func (m *NPCBotManager) dismissableCountByOwner(owner uint32) uint8 {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.loaded {
		return 0
	}
	count := uint8(0)
	for entry, data := range m.bots {
		if data.Owner == owner && entry != npcBotEntryMirrorImage {
			count++
		}
	}
	return count
}

func (m *NPCBotManager) CountByRole(owner uint32, roles uint16) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for _, data := range m.bots {
		if data.Owner == owner && data.Roles&roles != 0 {
			count++
		}
	}
	return count
}

func (m *NPCBotManager) ClassMask(owner uint32) uint32 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var mask uint32
	for entry, data := range m.bots {
		if data.Owner != owner {
			continue
		}
		if extra, ok := m.extras[entry]; ok && extra.Class > 0 && extra.Class <= 32 {
			mask |= uint32(1) << (extra.Class - 1)
		}
	}
	return mask
}

func (m *NPCBotManager) IsClassEnabled(class uint8) bool {
	switch class {
	case BotClassBlademaster:
		return m.config.BlademasterEnable
	case BotClassObsidianDestroyer:
		return m.config.ObsidianDestroyerEnable
	case BotClassArchmage:
		return m.config.ArchmageEnable
	case BotClassDreadlord:
		return m.config.DreadlordEnable
	case BotClassSpellbreaker:
		return m.config.SpellBreakerEnable
	case BotClassDarkRanger:
		return m.config.DarkRangerEnable
	default:
		return true
	}
}

func (m *NPCBotManager) maxNPCBots() uint32 {
	if m.config.MaxBots > maxRaidSize-1 {
		return maxRaidSize - 1
	}
	return m.config.MaxBots
}

func (m *NPCBotManager) CanAssign(owner, entry uint32) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.config.Enable {
		return false
	}
	data, ok := m.bots[entry]
	if !ok || data.Owner != 0 {
		return false
	}
	if extra, ok := m.extras[entry]; ok {
		if !m.IsClassEnabled(extra.Class) {
			return false
		}
		if m.config.MaxBotsPerClass > 0 {
			count := uint32(0)
			for botEntry, bot := range m.bots {
				if bot.Owner == owner {
					if botExtra, exists := m.extras[botEntry]; exists && botExtra.Class == extra.Class {
						count++
					}
				}
			}
			if count >= m.config.MaxBotsPerClass {
				return false
			}
		}
	}
	count := uint32(0)
	for _, bot := range m.bots {
		if bot.Owner == owner {
			count++
		}
	}
	return count < m.maxNPCBots()
}

func (m *NPCBotManager) Assign(ctx context.Context, owner, entry uint32) error {
	if !m.CanAssign(owner, entry) {
		return errors.New("npcbot cannot be assigned to owner")
	}
	return m.Update(ctx, entry, NpcBotUpdateOwner, owner)
}

// Recruit is the paid-hire entry point (BotMgr::AddBot(bot, true)). Its C++
// callers are the gossip-hire flows (botgiver.cpp HIRE_ENTRY, bot_ai.cpp
// GOSSIP_SENDER_HIRE), which have no Go counterpart yet — no call sites.
func (m *NPCBotManager) Recruit(ctx context.Context, owner, entry uint32) (BotAssignResult, error) {
	return m.addBot(ctx, owner, entry, true)
}

func (m *NPCBotManager) AddBotFree(ctx context.Context, owner, entry uint32) (BotAssignResult, error) {
	return m.addBot(ctx, owner, entry, false)
}

func (m *NPCBotManager) addBot(ctx context.Context, owner, entry uint32, takeMoney bool) (BotAssignResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.config.Enable {
		return BotAddDisabled, nil
	}
	data, ok := m.bots[entry]
	if !ok {
		return BotAddNotAvailable, nil
	}
	if data.Owner == owner && owner != 0 {
		return BotAddAlreadyHave, nil
	}
	if data.Owner != 0 {
		return BotAddNotAvailable, nil
	}
	extra, ok := m.extras[entry]
	if !ok {
		return BotAddNotAvailable, nil
	}
	if !m.classEnabled(extra.Class) {
		return BotAddNotAvailable, nil
	}
	var level, money int64
	var cost uint64
	if takeMoney {
		if err := m.characters.DB.QueryRowContext(ctx, "SELECT level, money FROM characters WHERE guid = ?", owner).Scan(&level, &money); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return BotAddNotAvailable, nil
			}
			return 0, err
		}
		if gate := npcBotHireMinLevel(extra.Class); gate > 0 && level < int64(gate) {
			return BotAddLevelGate, nil
		}
	}
	var owned uint32
	var classOwned uint32
	for botEntry, bot := range m.bots {
		if bot.Owner != owner {
			continue
		}
		owned++
		if botExtra, exists := m.extras[botEntry]; exists && botExtra.Class == extra.Class {
			classOwned++
		}
	}
	// C++: temporary bots (mirror-image blademaster summons, entry 70552 ==
	// BOT_ENTRY_MIRROR_IMAGE_BM, bot_ai.h:114) skip the max-count, max-class
	// and cost gates (botmgr.cpp:832). IsDuringTeleport (BOT_ADD_BUSY) has no
	// Go bridge: hires act on persisted rows, never a live BotAI, so the
	// transient teleport state cannot be observed here (BotAddBusy stays
	// defined for enum parity with BOT_ADD_BUSY = 0x040).
	temporary := entry == npcBotEntryMirrorImage
	if !temporary && owned >= m.maxNPCBots() {
		return BotAddMaxExceeded, nil
	}
	if !temporary && m.config.MaxBotsPerClass > 0 && classOwned >= m.config.MaxBotsPerClass {
		return BotAddMaxClassExceeded, nil
	}
	if !temporary && takeMoney {
		cost = NpcBotCost(uint8(level), extra.Class, m.config.Cost)
		if uint64(money) < cost {
			return BotAddCannotAfford, nil
		}
	}
	// C++: AddBot's post-gate tail persists the owner only for non-temporary
	// bots (botmgr.cpp:933-939 `if (!temporary)`); temp bots (mirror-image
	// summons) live in the BotMgr map only and never touch characters_npcbot.
	// The money deduction is likewise temp-gated in C++ (`if (!temporary &&
	// takeMoney)`, botmgr.cpp:895) — Go's cost is already 0 for temp, so
	// skipping the tx is equivalent. The SetBotCommandState(FOLLOW) and
	// AddBotToGroup legs of the same block are live-only (no Go bridge).
	// Nuance: re-adding a temp bot answers success again in Go — C++'s
	// ALREADY_HAVE gate reads the live _bots map, which has no Go counterpart.
	if !temporary {
		tx, err := m.characters.DB.BeginTx(ctx, nil)
		if err != nil {
			return 0, err
		}
		if takeMoney {
			result, err := tx.ExecContext(ctx, "UPDATE characters SET money = money - ? WHERE guid = ? AND money >= ?", cost, owner, cost)
			if err != nil {
				_ = tx.Rollback()
				return 0, err
			}
			if affected, err := result.RowsAffected(); err != nil || affected != 1 {
				_ = tx.Rollback()
				if err != nil {
					return 0, err
				}
				return BotAddCannotAfford, nil
			}
		}
		result, err := tx.ExecContext(ctx, "UPDATE characters_npcbot SET owner = ? WHERE entry = ? AND owner = 0", owner, entry)
		if err != nil {
			_ = tx.Rollback()
			return 0, err
		}
		if affected, err := result.RowsAffected(); err != nil || affected != 1 {
			_ = tx.Rollback()
			if err != nil {
				return 0, err
			}
			return BotAddNotAvailable, nil
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		data.Owner = owner
		m.bots[entry] = data
	}
	return BotAddSuccess, nil
}

func (m *NPCBotManager) classEnabled(class uint8) bool {
	switch class {
	case BotClassBlademaster:
		return m.config.BlademasterEnable
	case BotClassObsidianDestroyer:
		return m.config.ObsidianDestroyerEnable
	case BotClassArchmage:
		return m.config.ArchmageEnable
	case BotClassDreadlord:
		return m.config.DreadlordEnable
	case BotClassSpellbreaker:
		return m.config.SpellBreakerEnable
	case BotClassDarkRanger:
		return m.config.DarkRangerEnable
	default:
		return true
	}
}

func npcBotHireMinLevel(class uint8) uint8 {
	switch class {
	case BotClassDeathKnight:
		return 55
	case BotClassObsidianDestroyer:
		return 60
	case BotClassArchmage:
		return 20
	case BotClassDreadlord:
		return 60
	case BotClassSpellbreaker:
		return 20
	case BotClassDarkRanger:
		return 40
	default:
		return 0
	}
}

func NpcBotCost(level, class uint8, base uint64) uint64 {
	var cost uint64
	switch {
	case level < 10:
		cost = base / 5000
	case level < 20:
		cost = base / 100
	case level < 30:
		cost = base / 20
	case level < 40:
		cost = base / 5
	default:
		cost = base * uint64(level) / 80
	}
	switch class {
	case BotClassBlademaster, BotClassArchmage, BotClassSpellbreaker:
		cost *= 2
	case BotClassObsidianDestroyer, BotClassDreadlord, BotClassDarkRanger:
		cost *= 5
	}
	return cost
}

func loadNpcBotAppearance(ctx context.Context, store *database.Store) (map[uint32]NpcBotAppearanceData, error) {
	rows, err := store.DB.QueryContext(ctx, "SELECT entry, gender, skin, face, hair, haircolor, features FROM creature_template_npcbot_appearance")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[uint32]NpcBotAppearanceData)
	for rows.Next() {
		var entry, gender, skin, face, hair, hairColor, features int64
		if err := rows.Scan(&entry, &gender, &skin, &face, &hair, &hairColor, &features); err != nil {
			return nil, err
		}
		result[uint32(entry)] = NpcBotAppearanceData{Entry: uint32(entry), Gender: uint8(gender), Skin: uint8(skin), Face: uint8(face), Hair: uint8(hair), HairColor: uint8(hairColor), Features: uint8(features)}
	}
	return result, rows.Err()
}

func loadNpcBotExtras(ctx context.Context, store *database.Store) (map[uint32]NpcBotExtras, error) {
	rows, err := store.DB.QueryContext(ctx, "SELECT entry, class, race FROM creature_template_npcbot_extras")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[uint32]NpcBotExtras)
	for rows.Next() {
		var entry, class, race int64
		if err := rows.Scan(&entry, &class, &race); err != nil {
			return nil, err
		}
		result[uint32(entry)] = NpcBotExtras{Entry: uint32(entry), Class: uint8(class), Race: uint8(race)}
	}
	return result, rows.Err()
}

func loadNpcBotData(ctx context.Context, store *database.Store) (map[uint32]NpcBotData, error) {
	rows, err := store.DB.QueryContext(ctx, "SELECT entry, owner, roles, spec, faction, equipMhEx, equipOhEx, equipRhEx, equipHead, equipShoulders, equipChest, equipWaist, equipLegs, equipFeet, equipWrist, equipHands, equipBack, equipBody, equipFinger1, equipFinger2, equipTrinket1, equipTrinket2, equipNeck, spells_disabled FROM characters_npcbot")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[uint32]NpcBotData)
	for rows.Next() {
		var entry, owner, roles, spec, faction int64
		var equips [BotInventorySize]int64
		var disabled sql.NullString
		args := []any{&entry, &owner, &roles, &spec, &faction}
		for i := range equips {
			args = append(args, &equips[i])
		}
		args = append(args, &disabled)
		if err := rows.Scan(args...); err != nil {
			return nil, err
		}
		data := NpcBotData{Entry: uint32(entry), Owner: uint32(owner), Roles: uint16(roles), Spec: uint8(spec), Faction: uint32(faction)}
		for i, equip := range equips {
			data.Equips[i] = uint32(equip)
		}
		if disabled.Valid {
			data.DisabledSpells = parseSpellList(disabled.String)
		}
		result[data.Entry] = data
	}
	return result, rows.Err()
}

func parseSpellList(value string) []uint32 {
	values := strings.Fields(value)
	result := make([]uint32, 0, len(values))
	for _, value := range values {
		spell, err := strconv.ParseUint(value, 10, 32)
		if err == nil {
			result = append(result, uint32(spell))
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i] < result[j] })
	return result
}

func formatSpellList(spells []uint32) string {
	spells = append([]uint32(nil), spells...)
	sort.Slice(spells, func(i, j int) bool { return spells[i] < spells[j] })
	var builder strings.Builder
	for _, spell := range spells {
		builder.WriteString(strconv.FormatUint(uint64(spell), 10))
		builder.WriteByte(' ')
	}
	return builder.String()
}

func asUint8(value any) (uint8, error) {
	n, err := asUint64(value)
	if err != nil || n > 255 {
		return 0, fmt.Errorf("value is not uint8")
	}
	return uint8(n), nil
}

func asUint16(value any) (uint16, error) {
	n, err := asUint64(value)
	if err != nil || n > 65535 {
		return 0, fmt.Errorf("value is not uint16")
	}
	return uint16(n), nil
}

func asUint32(value any) (uint32, error) {
	n, err := asUint64(value)
	if err != nil || n > 4294967295 {
		return 0, fmt.Errorf("value is not uint32")
	}
	return uint32(n), nil
}

func asUint64(value any) (uint64, error) {
	switch value := value.(type) {
	case uint8:
		return uint64(value), nil
	case uint16:
		return uint64(value), nil
	case uint32:
		return uint64(value), nil
	case uint64:
		return value, nil
	case int:
		if value >= 0 {
			return uint64(value), nil
		}
	case int64:
		if value >= 0 {
			return uint64(value), nil
		}
	case string:
		return strconv.ParseUint(value, 10, 64)
	}
	return 0, fmt.Errorf("value is not unsigned integer")
}

func asSpellList(value any) ([]uint32, error) {
	switch value := value.(type) {
	case []uint32:
		return parseSpellList(formatSpellList(value)), nil
	case string:
		return parseSpellList(value), nil
	default:
		return nil, fmt.Errorf("value is not a spell list")
	}
}

func asEquips(value any) ([BotInventorySize]uint32, error) {
	var result [BotInventorySize]uint32
	switch value := value.(type) {
	case [BotInventorySize]uint32:
		return value, nil
	case []uint32:
		if len(value) != BotInventorySize {
			return result, fmt.Errorf("equipment must contain %d entries", BotInventorySize)
		}
		copy(result[:], value)
		return result, nil
	default:
		return result, fmt.Errorf("value is not equipment")
	}
}

// botDamageConfigMultiplier mirrors the BotMgr config legs of the
// Creature::ApplyBotDamageMultiplier* call sites (Unit.cpp:1014-1022,
// 1088-1095, 1243-1250): an IsNPCBotOrPet attacker (combined
// NPCBOT|NPCBOT_PET mask) scales by NpcBot.Mult.Damage.Physical for a
// NORMAL school and NpcBot.Mult.Damage.Spell for a MAGIC school
// (SPELL_SCHOOL_MASK_MAGIC 0x7E), verbatim from config like
// creatureRankDamageMod. The per-class ApplyClassDamageMultiplier*
// hooks behind the Creature wrappers (bot_ai.cpp:5136-5150, bot_pet
// spell leg bpet_ai.cpp:1904) belong to the unported bot class AIs
// and stay out; only the config legs are bridged.
func (s *Server) botDamageConfigMultiplier(flagsExtra, schoolMask uint32) float64 {
	if s == nil || flagsExtra&npcbotCreatureFlagMask == 0 {
		return 1
	}
	if schoolMask&spellSchoolMaskNormal != 0 {
		return s.Config.NPCBots.DamagePhysicalMultiplier
	}
	if schoolMask&0x7E != 0 {
		return s.Config.NPCBots.DamageSpellMultiplier
	}
	return 1
}

// applyBotDamageMultiplier applies botDamageConfigMultiplier to a
// damage amount (C++ damage *= mod, truncating).
func (s *Server) applyBotDamageMultiplier(flagsExtra, schoolMask, damage uint32) uint32 {
	mult := s.botDamageConfigMultiplier(flagsExtra, schoolMask)
	if mult == 1 {
		return damage
	}
	return uint32(float64(damage) * mult)
}

// botHealingConfigMultiplier mirrors the BotMgr::GetBotHealingMod leg
// of Creature::ApplyBotDamageMultiplierHeal (bot_ai.cpp:5151-5156),
// applied in Unit::SpellHealingBonusDone (Unit.cpp:7627-7629) behind
// the single-bit IsNPCBot gate — bot pets get no healing multiplier.
// The per-class ApplyClassDamageMultiplierHeal hook stays out with
// the bot class AIs.
func (s *Server) botHealingConfigMultiplier(flagsExtra uint32) float64 {
	if s == nil || flagsExtra&creatureFlagExtraNPCBot == 0 {
		return 1
	}
	return s.Config.NPCBots.HealingMultiplier
}

// npcBotMasterGUID resolves the master player GUID of a hired NPCBot
// motion: the single-bit IsNPCBot template flag plus the persisted
// NpcBotData.Owner (characters_npcbot). Go stamps no live bot owner
// on the motion, so the persisted owner is the bridge (the
// commands_npcbot.go free-bot predicate reads the same field). A
// free bot (Owner 0) and any non-bot motion resolve false.
func (s *Server) npcBotMasterGUID(m *creatureMotion) (uint64, bool) {
	if s == nil || m == nil || m.FlagsExtra&creatureFlagExtraNPCBot == 0 {
		return 0, false
	}
	if s.Features == nil || s.Features.NPCBots == nil {
		return 0, false
	}
	data, ok := s.Features.NPCBots.Get(m.Entry)
	if !ok || data.Owner == 0 {
		return 0, false
	}
	return uint64(data.Owner), true
}

// npcBotClassOf resolves the bot class of an NPCBot motion: the
// single-bit IsNPCBot template flag (Creature.cpp:3545) plus the
// persisted extras class (bot_ai::_botclass). ok=false for non-bots
// and for bots whose extras row is missing — callers then keep the
// non-bot Creature::Can* answers, since the class gates cannot be
// evaluated without the class.
func (s *Server) npcBotClassOf(m *creatureMotion) (uint8, bool) {
	if s == nil || m == nil || m.FlagsExtra&creatureFlagExtraNPCBot == 0 {
		return 0, false
	}
	if s.Features == nil || s.Features.NPCBots == nil {
		return 0, false
	}
	extras, ok := s.Features.NPCBots.Extras(m.Entry)
	if !ok || extras.Class == 0 {
		return 0, false
	}
	return extras.Class, true
}

// creatureCanParry mirrors Creature::CanParry (Creature.cpp:3656):
// true without a bot AI, else bot_ai::CanParry (bot_ai.cpp:12423) —
// a virtual mainhand item, CanUseAttackType(BASE_ATTACK) (not
// disarmed, Unit.cpp:2466), and the class/level gate. An unloaded
// VirtualItems slot assumes armed; only a known-empty mainhand
// clears the gate.
func (s *Server) creatureCanParry(m *creatureMotion) bool {
	class, isBot := s.npcBotClassOf(m)
	if !isBot {
		return true
	}
	if m.VirtualItemsKnown && m.VirtualItems[0] == 0 {
		return false
	}
	if m.UnitFlags&unitFlagDisarmed != 0 {
		return false
	}
	switch class {
	case BotClassObsidianDestroyer, BotClassSpellbreaker:
		return true
	case npcBotClassWarrior, npcBotClassPaladin, npcBotClassRogue, npcBotClassHunter:
		return m.Level >= 10
	case npcBotClassShaman:
		return m.Level >= 30
	case BotClassDeathKnight:
		return m.Level >= 55
	}
	return false
}

// creatureCanDodge mirrors Creature::CanDodge (Creature.cpp:3661) /
// bot_ai::CanDodge (bot_ai.cpp:12447): only blademasters cannot dodge.
func (s *Server) creatureCanDodge(m *creatureMotion) bool {
	class, isBot := s.npcBotClassOf(m)
	return !isBot || class != BotClassBlademaster
}

// creatureCanBlock mirrors Creature::CanBlock (Creature.cpp:3666) /
// bot_ai::CanBlock (bot_ai.cpp:12418): CanUseAttackType(OFF_ATTACK)
// (Unit.cpp:2468) and spellbreaker or no CREATURE_FLAG_EXTRA_NO_BLOCK.
// No Unit.cpp consumer reads it (the //unused note); the swing-table
// block leg keys on the block stat instead — see creatureBotBlocks.
func (s *Server) creatureCanBlock(m *creatureMotion) bool {
	class, isBot := s.npcBotClassOf(m)
	if !isBot {
		return true
	}
	if m.UnitFlags2&unitFlag2DisarmOffhand != 0 {
		return false
	}
	return class == BotClassSpellbreaker || m.FlagsExtra&0x00000010 == 0
}

// creatureCanCrit mirrors Creature::CanCrit (Creature.cpp:3671) /
// bot_ai::CanCrit (bot_ai.cpp:12451): only blademasters cannot crit.
func (s *Server) creatureCanCrit(m *creatureMotion) bool {
	class, isBot := s.npcBotClassOf(m)
	return !isBot || class != BotClassBlademaster
}

// creatureCanMiss mirrors Creature::CanMiss (Creature.cpp:3675) /
// bot_ai::CanMiss (bot_ai.cpp:12455): hero-ex classes (BOT_CLASS_BM
// and up, BOT_CLASS_EX_START) never miss.
func (s *Server) creatureCanMiss(m *creatureMotion) bool {
	class, isBot := s.npcBotClassOf(m)
	return !isBot || class < BotClassBlademaster
}

// creatureBotBlocks reports whether a bot victim's block stat can be
// nonzero: bot_ai::SetStats fills block only for IsBlockingClass
// (warrior/paladin/shaman/spellbreaker, bot_ai.cpp:12371, 2792) and
// GetUnitBlockChance's bot arm (Unit.cpp:2810-2811) replaces the 5%
// creature base with that stat, so a non-blocking bot victim blocks
// only via SPELL_AURA_MOD_BLOCK_PERCENT. Non-bots answer true (the
// plain creature arm).
func (s *Server) creatureBotBlocks(m *creatureMotion) bool {
	class, isBot := s.npcBotClassOf(m)
	if !isBot {
		return true
	}
	switch class {
	case npcBotClassWarrior, npcBotClassPaladin, npcBotClassShaman, BotClassSpellbreaker:
		return true
	}
	return false
}

// creatureParryChancePct mirrors Creature::GetCreatureParryChance
// (Creature.cpp:3680): 5.0 without a bot AI, else the bot parry
// stat (bot_ai.cpp:2706-2741) — 0 when !CanParry, else 5 + free
// level/8 + the Deflection flat (+5 warrior/rogue/paladin >= 10,
// +3 hunter >= 20). Parry-rating and defense-bonus terms stay
// unmodeled (strip 272 deterministic-legs convention, shared
// with the dodge/block helpers below).
func (s *Server) creatureParryChancePct(m *creatureMotion) float64 {
	class, _, free, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 5.0
	}
	if !s.creatureCanParry(m) {
		return 0
	}
	value := 5.0
	if free {
		value += float64(m.Level / 8)
	}
	switch class {
	case npcBotClassWarrior, npcBotClassRogue, npcBotClassPaladin:
		if m.Level >= 10 {
			value += 5.0
		}
	case npcBotClassHunter:
		if m.Level >= 20 {
			value += 3.0
		}
	}
	return value
}

// npcBotStatInputs resolves the bot_ai::SetStats inputs Go can see
// for a motion: bot class (extras), spec and free-vs-hired
// (characters_npcbot; no row or Owner 0 reads free, the
// npcBotMasterGUID convention). ok=false for non-bots and bots
// without an extras row — the class gates cannot be evaluated
// then and callers keep the non-bot Creature:: answers. The
// equip-rating / primary-stat / Gt terms of SetStats
// (bot_ai.cpp:1929) have no Go model (Equips are bare item IDs,
// never aggregated), so the stat helpers below port only the
// deterministic legs — free-bot level terms and class/spec flats
// — as lower bounds on the C++ stat. mylevel (master level + rank
// bonus, bot_ai.cpp:1935-1963) is approximated by the motion
// level, which SetStats itself stamps via SetLevel.
func (s *Server) npcBotStatInputs(m *creatureMotion) (class, spec uint8, free, ok bool) {
	class, ok = s.npcBotClassOf(m)
	if !ok {
		return 0, 0, false, false
	}
	free = true
	if s.Features != nil && s.Features.NPCBots != nil {
		if data, found := s.Features.NPCBots.Get(m.Entry); found {
			spec = data.Spec
			free = data.Owner == 0
		}
	}
	return class, spec, free, true
}

// creatureDodgeChancePct mirrors Creature::GetCreatureDodgeChance
// (Creature.cpp:3684): 5.0 without a bot AI, else the bot dodge
// stat (bot_ai.cpp:2742-2788) — 0 for blademasters (CanDodge
// gate), else 5 + free level/8 + the +5 anticipation flat
// (warrior/rogue/paladin/DK/shaman >= 15) + dark ranger 30.
// Agility, dodge rating and defense-bonus terms stay unmodeled.
func (s *Server) creatureDodgeChancePct(m *creatureMotion) float64 {
	class, _, free, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 5.0
	}
	if class == BotClassBlademaster {
		return 0
	}
	value := 5.0
	if free {
		value += float64(m.Level / 8)
	}
	switch class {
	case npcBotClassWarrior, npcBotClassRogue, npcBotClassPaladin, BotClassDeathKnight, npcBotClassShaman:
		if m.Level >= 15 {
			value += 5.0
		}
	case BotClassDarkRanger:
		value += 30.0
	}
	return value
}

// creatureBlockChancePct mirrors Creature::GetCreatureBlockChance
// (Creature.cpp:3688): 5.0 without a bot AI, else the bot block
// stat (bot_ai.cpp:2790-2833) — 0 for non-blocking classes, else
// 5 + free level/4 capped at 75, spellbreaker +90 after the cap.
// Block-rating and defense-bonus terms stay unmodeled.
func (s *Server) creatureBlockChancePct(m *creatureMotion) float64 {
	class, _, free, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 5.0
	}
	if !s.creatureBotBlocks(m) {
		return 0
	}
	value := 5.0
	if free {
		value += float64(m.Level / 4)
	}
	if value > 75.0 {
		value = 75.0
	}
	if class == BotClassSpellbreaker {
		value += 90.0
	}
	return value
}

// creatureCritChancePct mirrors Creature::GetCreatureCritChance
// (Creature.cpp:3692): 0 without a bot AI, else the bot crit stat
// (bot_ai.cpp:2555-2693) — 0 for blademasters (CanCrit gate),
// else free level/4 + the common +5 talent flat (>= 10, non-caster
// classes) + class/spec flats, dreadlord doubled, dark ranger
// +20. The Gt base/agility/intellect and crit-rating terms stay
// unmodeled, so this is a lower bound; consumers that fold it
// against the 5% creature base (GetUnitCriticalChanceDone,
// Unit.cpp:2836-2844) must not let the missing Gt leg pull a bot
// below that base.
func (s *Server) creatureCritChancePct(m *creatureMotion) float64 {
	class, spec, free, isBot := s.npcBotStatInputs(m)
	if !isBot || class == BotClassBlademaster {
		return 0
	}
	value := 0.0
	if free {
		value += float64(m.Level / 4)
	}
	if m.Level >= 10 {
		switch class {
		case npcBotClassMage, npcBotClassPriest, npcBotClassDruid, npcBotClassWarlock:
		default:
			value += 5.0
		}
	}
	switch class {
	case npcBotClassPaladin:
		if spec == 6 && m.Level >= 25 { // retribution
			value += 3.0
		}
		if spec == 5 && m.Level >= 45 { // protection
			value += 6.0
		}
	case npcBotClassHunter:
		if spec == 7 && m.Level >= 30 { // beast mastery
			value += 3.0
		}
		if spec == 8 && m.Level >= 45 { // marksmanship
			value += 5.0
		}
	case npcBotClassPriest:
		if spec == 13 && m.Level >= 40 { // discipline
			value += 3.0
		}
	case BotClassDeathKnight:
		if m.Level >= 57 {
			value += 3.0
		}
	case npcBotClassWarlock:
		if m.Level >= 30 {
			value += 3.0
		}
		if spec == 26 && m.Level >= 45 { // demonology
			value += 10.0
		}
	case npcBotClassMage:
		if spec == 22 && m.Level >= 35 { // arcane
			value += 3.0
		}
	case BotClassDreadlord:
		value *= 2.0
	case BotClassDarkRanger:
		value += 20.0
	}
	return value
}

// creatureBotHitChancePct is the bot hit stat behind
// Creature::GetCreatureMissChance (Creature.cpp:3696,
// GetBotMissChance = -hit, bot_ai.h:126): free level/8 + class
// flats (bot_ai.cpp:2455-2497). Hero-ex classes (CanMiss false)
// carry hit 100 — MeleeSpellMissChance returns 0 for them before
// reading the stat (Unit.cpp:12416-12419), while the spell-hit
// arm reads -miss directly (Object.cpp:2559). Hit-rating terms
// stay unmodeled. Non-bots answer 0.
func (s *Server) creatureBotHitChancePct(m *creatureMotion) float64 {
	class, spec, free, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 0
	}
	if class >= BotClassBlademaster {
		return 100.0
	}
	value := 0.0
	if free {
		value += float64(m.Level / 8)
	}
	switch class {
	case npcBotClassRogue:
		if m.Level >= 15 {
			value += 5.0
		}
	case npcBotClassPaladin:
		if spec == 4 && m.Level >= 55 { // holy
			value += 4.0
		}
	case BotClassDeathKnight:
		value += 3.0
	case npcBotClassShaman:
		if m.Level >= 40 && m.VirtualItemsKnown && m.VirtualItems[1] != 0 {
			value += 6.0
		}
	case npcBotClassWarrior:
		if spec == 2 && m.Level >= 30 { // fury
			value += 3.0
		}
	case npcBotClassHunter:
		if m.Level >= 10 {
			value += 3.0
		}
	case npcBotClassPriest:
		if m.Level >= 15 {
			value += 3.0
		}
	case npcBotClassMage:
		if m.Level >= 15 {
			value += 6.0
		} else if m.Level >= 10 {
			value += 3.0
		}
	case npcBotClassWarlock:
		if m.Level >= 10 {
			value += 3.0
		}
	}
	return value
}

// creatureArmorPenetrationCoef mirrors
// Creature::GetCreatureArmorPenetrationCoef (Creature.cpp:3700):
// 0 without a bot AI, else the bot armor-penetration percent
// (bot_ai.cpp:2499-2513 plus the class overrides) — free
// 5 + level/4, DK blood +10, dark ranger +50, blademaster +80
// (bot_bm_ai.cpp:673), rogue serrated +9. ArP-rating, warrior
// stance and mace-spec terms stay unmodeled. The consumer
// (CalcArmorReducedDamage, Unit.cpp:1683-1688) applies it as an
// uncapped percent of the full armor, unlike the player cap.
func (s *Server) creatureArmorPenetrationCoef(m *creatureMotion) float64 {
	class, spec, free, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 0
	}
	value := 0.0
	if free {
		value += 5.0 + float64(m.Level/4)
	}
	switch class {
	case BotClassDeathKnight:
		if spec == 16 && m.Level >= 64 { // blood
			value += 10.0
		}
	case BotClassDarkRanger:
		value += 50.0
	case BotClassBlademaster:
		value += 80.0
	case npcBotClassRogue:
		if m.Level >= 20 {
			value += 9.0
		}
	}
	return value
}

// creatureExpertise mirrors Creature::GetCreatureExpertise
// (Creature.cpp:3704): 0 without a bot AI, else the bot expertise
// (bot_ai.cpp:2515-2553) — free level/2 + spec flats, dreadlord
// +40. Expertise-rating terms stay unmodeled. The consumer
// (RollMeleeOutcomeAgainst, Unit.cpp:2211-2216) subtracts
// expertise/4 percent from dodge and parry, white swings only.
func (s *Server) creatureExpertise(m *creatureMotion) uint32 {
	class, spec, free, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 0
	}
	value := uint32(0)
	if free {
		value += m.Level / 2
	}
	switch class {
	case npcBotClassRogue:
		if spec == 11 && m.Level >= 35 { // combat
			value += 10
		}
	case npcBotClassPaladin:
		if spec == 5 && m.Level >= 45 { // protection
			value += 6
		}
	case npcBotClassWarrior:
		if spec == 3 && m.Level >= 45 { // protection
			value += 10
		} else if spec == 1 && m.Level >= 40 { // arms
			value += 4
		}
	case BotClassDeathKnight:
		if (spec == 17 || spec == 18) && m.Level >= 64 { // frost/unholy
			value += 5
		} else if spec == 16 && m.Level >= 59 { // blood
			value += 6
		}
	case BotClassDreadlord:
		value += 40
	}
	return value
}

// npcBotIsCastingClass mirrors bot_ai::IsCastingClass
// (bot_ai.cpp:12376): the classes whose spellpen/spellpower
// SetStats block runs at all (bot_ai.cpp:2838).
func npcBotIsCastingClass(class uint8) bool {
	switch class {
	case npcBotClassPaladin, npcBotClassPriest, npcBotClassShaman,
		npcBotClassMage, npcBotClassWarlock, npcBotClassDruid,
		BotClassObsidianDestroyer, BotClassArchmage, BotClassDreadlord,
		BotClassSpellbreaker, BotClassDarkRanger:
		return true
	}
	return false
}

// creatureSpellPenetration mirrors
// Creature::GetCreatureSpellPenetration (Creature.cpp:3708): 0
// without a bot AI, else the bot spell penetration
// (bot_ai.cpp:2840-2844) — casting classes only, free level.
// Equip spell-penetration terms stay unmodeled. The consumer
// (CalcAbsorbResist, Unit.cpp:1793-1794) subtracts it from the
// victim resistance.
func (s *Server) creatureSpellPenetration(m *creatureMotion) uint32 {
	class, _, free, isBot := s.npcBotStatInputs(m)
	if !isBot || !npcBotIsCastingClass(class) {
		return 0
	}
	if free {
		return m.Level
	}
	return 0
}

// creatureSpellPower mirrors Creature::GetCreatureSpellPower
// (Creature.cpp:3712): 0 without a bot AI, else the bot spell
// power (bot_ai.cpp:2846-2945). Every deterministic leg there is
// primary-stat- or attack-power-derived (equip spell power,
// intellect/spirit/agility/strength shares), none of which Go
// models for bots, and the free-bot base is commented out in
// C++ — so the bridgeable value today is the exact non-bot 0 and
// a lower bound of 0 for bots. The consumers
// (SpellBaseDamageBonusDone Unit.cpp:7140, SpellBaseHealingBonusDone
// :7773) still fold it so the stat lands when SetStats does.
func (s *Server) creatureSpellPower(m *creatureMotion) uint32 {
	return 0
}

// Victim-side bonus-BP deltas for the swing tables, which build
// dodge/parry/block on the 5% creature base: (stat - 5) * 100.
// The dodge/parry deltas answer 0 when the Can* gate kills the
// leg outright (GetUnitDodgeChance/GetUnitParryChance return 0
// before aura/skill, Unit.cpp:2678-2680, 2738-2740 — the call
// sites' canDodge/canParry kills carry that), while block has no
// gate, so its delta carries the non-blocking -500 itself.
func (s *Server) creatureDodgeBonusBP(m *creatureMotion) int32 {
	if !s.creatureCanDodge(m) {
		return 0
	}
	return int32((s.creatureDodgeChancePct(m) - 5.0) * 100)
}

func (s *Server) creatureParryBonusBP(m *creatureMotion) int32 {
	if !s.creatureCanParry(m) {
		return 0
	}
	return int32((s.creatureParryChancePct(m) - 5.0) * 100)
}

func (s *Server) creatureBlockBonusBP(m *creatureMotion) int32 {
	return int32((s.creatureBlockChancePct(m) - 5.0) * 100)
}

// creatureBotCritAdjustBP is the bot arm of
// GetUnitCriticalChanceDone (Unit.cpp:2842-2844) as an adjustment
// to the 5% creature base the swing tables build on: blademaster
// crit stat is 0, so -500 (aura 52/290 still add in the caller,
// like C++); other bots raise the base only by the known-leg
// excess over 5, since the unmodeled Gt/rating legs mean the
// lower-bound stat must not pull a bot below the base. Non-bots
// answer 0. CREATURE_FLAG_EXTRA_NO_CRIT still overrides in the
// caller (the C++ gate wraps the bot arm).
func (s *Server) creatureBotCritAdjustBP(m *creatureMotion) int32 {
	class, _, _, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 0
	}
	if class == BotClassBlademaster {
		return -500
	}
	if excess := s.creatureCritChancePct(m) - 5.0; excess > 0 {
		return int32(excess * 100)
	}
	return 0
}

// creatureBotHitBonusBP is the bot hit stat as a hit-bonus BP for
// the melee tables (MeleeSpellMissChance adds GetCreatureMissChance
// = -hit, Unit.cpp:12419): hit * 100. Hero-ex bots never miss —
// MeleeSpellMissChance returns 0 before dual-wield/skill/aura
// terms (Unit.cpp:12416-12418) — so they answer a dominating
// bonus that clamps the table's miss leg to 0. Non-bots answer 0.
func (s *Server) creatureBotHitBonusBP(m *creatureMotion) int32 {
	class, _, _, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 0
	}
	if class >= BotClassBlademaster {
		return 1000000
	}
	return int32(s.creatureBotHitChancePct(m) * 100)
}

// creatureBotArmorAfterPen applies the CalcArmorReducedDamage bot
// arm (Unit.cpp:1683-1688): armor -= CalculatePct(armor, coef),
// uncapped, floored at 0. Non-bots pass through unchanged.
func (s *Server) creatureBotArmorAfterPen(m *creatureMotion, armor float64) float64 {
	if coef := s.creatureArmorPenetrationCoef(m); coef != 0 {
		armor -= armor * coef / 100.0
		if armor < 0 {
			armor = 0
		}
	}
	return armor
}

// creatureSpellPenetrationByGUID resolves creatureSpellPenetration
// for a caster known only by GUID (periodic tick pipelines, where
// the caster session is nil for creature casters).
func (s *Server) creatureSpellPenetrationByGUID(mapID, instanceID uint32, guid uint64) uint32 {
	if s == nil || guid == 0 {
		return 0
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		return s.creatureSpellPenetration(m)
	}
	return 0
}

// creatureDefense mirrors Creature::GetCreatureDefense
// (Creature.cpp:3716): GetMaxSkillValueForLevel (5*level) without a
// bot AI, else the bot defense stat (bot_ai.cpp:2696-2701) —
// mylevel*5 plus the equip defense-rating term, the aura-189
// CR_DEFENSE_SKILL sum and the SPELL_AURA_MOD_SKILL defense sum.
// The equip/aura bonus terms have no Go bot model (strip 272
// deterministic-legs convention), so the bridgeable value is the
// exact non-bot 5*level and a lower bound for bots. Consumers:
// GetDefenseSkillValue's bot arm (Unit.cpp:2650-2651) feeding the
// crit-taken skill arm (:2861), the glancing/crushing arms
// (:2287, :2310) and the daze ratio (:1535); GetUnitMissChance's
// creature arm (:2770-2771) via creatureDefenseMissBP.
func (s *Server) creatureDefense(m *creatureMotion) uint32 {
	if m == nil {
		return 0
	}
	return m.Level * 5
}

// creatureDefenseMissBP is GetUnitMissChance's creature arm
// (Unit.cpp:2770-2771) in basis points: (defense - level*5) * 0.04
// percent. Non-bots answer exactly 0 (defense is 5*level); a bot's
// unmodeled defense bonus would raise it.
func (s *Server) creatureDefenseMissBP(m *creatureMotion) int32 {
	if m == nil {
		return 0
	}
	return (int32(s.creatureDefense(m)) - int32(m.Level)*5) * 4
}

// creatureResistanceBonus mirrors Creature::GetCreatureResistanceBonus
// (Creature.cpp:3720): 0 without a bot AI, else the bot resistance
// bonus (bot_ai.cpp:2250-2264, read as the min over the mask's
// schools at :12083-12091). The deterministic legs are uniform
// across schools — hired bots +level, sphynx +5*level, dreadlord
// +3*level, dark ranger +2*level (free bots get no base) — so the
// mask minimum is the value itself; the per-school equip
// resistance term stays unmodeled. The consumer
// (CalculateAverageResistReduction, Unit.cpp:1796-1797) adds it to
// the victim resistance after penetration, before the holy zero
// and the max(0) clamp.
func (s *Server) creatureResistanceBonus(m *creatureMotion) int32 {
	class, _, free, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 0
	}
	value := int32(0)
	if !free {
		value += int32(m.Level)
	}
	switch class {
	case BotClassObsidianDestroyer:
		value += int32(m.Level) * 5
	case BotClassDreadlord:
		value += int32(m.Level) * 3
	case BotClassDarkRanger:
		value += int32(m.Level) * 2
	}
	return value
}

// creatureResistanceBonusByGUID resolves creatureResistanceBonus
// for a victim known only by GUID (periodic tick pipelines).
func (s *Server) creatureResistanceBonusByGUID(mapID, instanceID uint32, guid uint64) int32 {
	if s == nil || guid == 0 {
		return 0
	}
	if m := s.findCreatureMotion(mapID, instanceID, guid); m != nil {
		return s.creatureResistanceBonus(m)
	}
	return 0
}

// creatureComboPoints mirrors Creature::GetCreatureComboPoints
// (Creature.cpp:3725): 0 without a bot AI, else the bot AI's combo
// counter (bot_ai.cpp:12297-12300, BOTAI_MISC_COMBO_POINTS). Go has
// no bot class-AI state, so the counter has no model and the
// bridgeable value is the exact non-bot 0 (a lower bound for
// bots). Consumers read it for combo-scaled durations
// (Object.cpp:2336), the combo-spend cast gate (Spell.cpp:6194),
// PointsPerComboPoint value folds (SpellInfo.cpp:449) and the
// Ferocious Bite / Envenom / Eviscerate bot arms
// (SpellEffects.cpp:514, 583, 644) — all of which already read 0
// for creature casters in Go.
func (s *Server) creatureComboPoints(m *creatureMotion) uint8 {
	return 0
}

// npcBotAmmoDPSForLevel is bot_ai's AmmoDPSForLevel table
// (bot_ai.cpp:37-51): {min level, ammo DPS} rows.
var npcBotAmmoDPSForLevel = [][2]uint32{
	{1, 1}, {5, 2}, {10, 3}, {15, 4}, {25, 7}, {30, 8}, {37, 12},
	{44, 15}, {52, 17}, {57, 26}, {62, 43}, {72, 67}, {80, 91},
}

// creatureAmmoDPS mirrors Creature::GetCreatureAmmoDPS
// (Creature.cpp:3730): 0 without a bot AI, else the bot ammo DPS
// (bot_ai.cpp:12302-12315) — the AmmoDPSForLevel row for the bot's
// level when CanUseAmmo (:12491-12505) holds: hunter/rogue/
// warrior/dark ranger with a bow, crossbow or gun in the ranged
// equip slot (BOT_SLOT_RANGED). The ranged item's template class
// and subclass ride the item-combat-spell cache. Consumers:
// Creature::CalculateMinMaxDamage's ranged arm
// (StatSystem.cpp:1154-1159, ammoDPS * attack speed added to the
// weapon range) and the hunter weapon-damage bot arm
// (SpellEffects.cpp:722).
func (s *Server) creatureAmmoDPS(ctx context.Context, m *creatureMotion) float64 {
	class, _, _, isBot := s.npcBotStatInputs(m)
	if !isBot {
		return 0
	}
	switch class {
	case npcBotClassHunter, npcBotClassRogue, npcBotClassWarrior, BotClassDarkRanger:
	default:
		return 0
	}
	data, ok := s.Features.NPCBots.Get(m.Entry)
	if !ok {
		return 0
	}
	info := s.getItemCombatSpellInfo(ctx, data.Equips[2])
	if info == nil || info.class != itemClassWeapon {
		return 0
	}
	switch info.subclass {
	case itemSubclassWeaponBow, itemSubclassWeaponCrossbow, itemSubclassWeaponGun:
	default:
		return 0
	}
	for i := len(npcBotAmmoDPSForLevel) - 1; i >= 0; i-- {
		if m.Level >= npcBotAmmoDPSForLevel[i][0] {
			return float64(npcBotAmmoDPSForLevel[i][1])
		}
	}
	return float64(npcBotAmmoDPSForLevel[0][1])
}

// creatureIsTempBot mirrors Creature::IsTempBot (Creature.cpp:3735):
// a bot AI whose entry is BOT_ENTRY_MIRROR_IMAGE_BM (70552,
// bot_ai.h:114) — blademaster mirror images. Go has no live bot AI
// object, so the IsNPCBot template bit plus the entry is the
// bridge. Engine consumers: the bot honor arm (Player.cpp:6950)
// and Map::GetPlayersCount's bot count (Map.cpp:3662, no Go
// LimitBots model); the rest are bot class-AI internals.
func (s *Server) creatureIsTempBot(m *creatureMotion) bool {
	return m != nil && m.FlagsExtra&creatureFlagExtraNPCBot != 0 &&
		m.Entry == npcBotEntryMirrorImage
}

// castCreatureItemCombatSpells mirrors
// Creature::CastCreatureItemCombatSpell (Creature.cpp:3745) /
// bot_ai::CastBotItemCombatSpell (bot_ai.cpp:11099-11144): every
// equip slot evaluates its ITEM_SPELLTRIGGER_CHANCE_ON_HIT template
// spells when the hit dealt damage (procVictim &
// PROC_FLAG_TAKEN_DAMAGE, set pre-absorb at Unit.cpp:1430);
// weapon-class items only proc from the slot matching the attack
// type (bot slots mainhand 0 / offhand 1 / ranged 2). The chance
// chain is the template PPM on the attack time, else ProcChance
// with the >100 GetWeaponProcChance fallback (Unit.cpp:8285-8294:
// mainhand attack time * 1.8/1000 — the swing that just landed
// reads attack-ready in C++ only when its timer expired, which
// the landed swing itself proves for the main hand; the offhand
// 1.6 arm needs its own readiness and stays unmodeled). The proc
// spell casts on the bot itself (bot_ai.cpp:11195), unlike the
// player twin's victim cast. The enchantment arm
// (bot_ai.cpp:11200-11266) stays out: Go bot equips are bare item
// IDs with no enchantment instances. Non-bots answer nothing —
// the C++ gate is bot_AI presence, bridged by the IsNPCBot bit
// plus a persisted equips row.
func (s *Server) castCreatureItemCombatSpells(ctx context.Context, m *creatureMotion, targetGUID uint64, attType protocol.WeaponAttackType, takenDamage bool) {
	if s == nil || m == nil || !takenDamage || targetGUID == 0 || targetGUID == m.GUID {
		return
	}
	if m.FlagsExtra&creatureFlagExtraNPCBot == 0 {
		return
	}
	if s.Features == nil || s.Features.NPCBots == nil || s.Data == nil {
		return
	}
	// CanUseAttackType disarm gate (bot_ai.cpp:11104, Unit.cpp:2462-2476).
	switch attType {
	case protocol.BaseAttack:
		if m.UnitFlags&unitFlagDisarmed != 0 {
			return
		}
	case protocol.OffAttack:
		if m.UnitFlags2&unitFlag2DisarmOffhand != 0 {
			return
		}
	case protocol.RangedAttack:
		if m.UnitFlags2&unitFlag2DisarmRanged != 0 {
			return
		}
	}
	data, ok := s.Features.NPCBots.Get(m.Entry)
	if !ok {
		return
	}
	wantSlot := -1
	switch attType {
	case protocol.BaseAttack:
		wantSlot = 0
	case protocol.OffAttack:
		wantSlot = 1
	case protocol.RangedAttack:
		wantSlot = 2
	}
	attackTime := m.AttackTime
	if attType == protocol.RangedAttack && m.RangedAttackTime != 0 {
		attackTime = m.RangedAttackTime
	}
	for slot := 0; slot < BotInventorySize; slot++ {
		entry := data.Equips[slot]
		if entry == 0 {
			continue
		}
		info := s.getItemCombatSpellInfo(ctx, entry)
		if info == nil {
			continue
		}
		if info.class == itemClassWeapon && slot != wantSlot {
			continue
		}
		for i := 0; i < 5; i++ {
			sp := info.spells[i]
			if sp.spellID == 0 || sp.trigger != itemSpellTriggerChanceOnHit {
				continue
			}
			spell, found, err := s.Data.Spell(sp.spellID)
			if err != nil || !found {
				continue
			}
			// m_extraAttacks + SPELL_EFFECT_ADD_EXTRA_ATTACKS aborts
			// this item's evaluation (bot_ai.cpp:11173-11174).
			if m.extraAttacks != 0 && spellHasEffect(spell, spellEffectAddExtraAttacks) {
				break
			}
			var chance float64
			if sp.ppm != 0 {
				chance = ppmChancePercent(nil, spell, float32(sp.ppm), attackTime)
			} else {
				chance = float64(spell.ProcChance)
				if chance > 100 {
					chance = float64(m.AttackTime) * 1.8 / 1000.0
				}
			}
			if rollChancePercent(chance) {
				s.castCreatureSpellTriggered(ctx, m, sp.spellID, m.GUID)
			}
		}
	}
}

// creatureHasBotSpellCooldown mirrors Creature::HasSpellCooldown
// (Creature.cpp:3759-3766): false without a bot/bot-pet AI, else
// !IsSpellReady(firstRank, lastDiff, false) over the bot spell map
// (bot_ai.cpp:4496-4504 / bpet_ai.cpp:1681-1689). Go has no bot
// class-AI spell map (strip 273 OnSpellGo stay-out); the observable
// cooldown store is the creature SpellHistory twin
// (motion.SpellCooldowns, recordCreatureSpellCooldown), which the
// Lua HasSpellCooldown bridge and the cheat-death/ardent-defender
// script arms already read — so the bot leg reads the same store,
// keyed by first rank as C++ keys its map. The enabled/spellId
// terms of IsSpellReady have no Go model (a disabled bot spell
// reads ready in C++); the GCD term is excluded by checkGCD=false.
// Consumers: Spell::CheckCast's bot-pet gate (Spell.cpp:5210-5211,
// !IsNPCBot so only the bpet leg binds — creatureSpellHistoryReady
// already gates every creature cast on this store), the Guardian
// Spirit glyph bot arm (SpellAuras.cpp:1717), Ardent Defender
// (spell_paladin.cpp:197) and Cheat Death (spell_rogue.cpp:147)
// script arms via the Lua bridge.
func (s *Server) creatureHasBotSpellCooldown(m *creatureMotion, spellID uint32) bool {
	if s == nil || m == nil || m.FlagsExtra&npcbotCreatureFlagMask == 0 {
		return false
	}
	now := time.Now()
	s.pruneCreatureSpellCooldowns(m, now)
	end, ok := m.SpellCooldowns[s.spellFirstRank(spellID)]
	return ok && now.Before(end)
}

// addBotSpellCooldown mirrors Creature::AddBotSpellCooldown
// (Creature.cpp:3768-3773) / bot_ai::SetSpellCooldown
// (bot_ai.cpp:4506-4520): the first-rank entry's cooldown is set
// outright (a zero ms on an unknown spell creates nothing; the
// uint32-max infinity park of SpellAuras.cpp:584 maps to
// infinityCooldownDuration). Writes the shared creature
// SpellHistory store — see creatureHasBotSpellCooldown.
func (s *Server) addBotSpellCooldown(m *creatureMotion, spellID, cooldownMs uint32) {
	if s == nil || m == nil || m.FlagsExtra&npcbotCreatureFlagMask == 0 {
		return
	}
	base := s.spellFirstRank(spellID)
	if cooldownMs == 0 {
		if _, ok := m.SpellCooldowns[base]; !ok {
			return
		}
	}
	now := time.Now()
	s.pruneCreatureSpellCooldowns(m, now)
	if m.SpellCooldowns == nil {
		m.SpellCooldowns = make(map[uint32]time.Time)
	}
	if cooldownMs == ^uint32(0) {
		m.SpellCooldowns[base] = now.Add(infinityCooldownDuration)
		return
	}
	m.SpellCooldowns[base] = now.Add(time.Duration(cooldownMs) * time.Millisecond)
}

// releaseBotSpellCooldown mirrors Creature::ReleaseBotSpellCooldown
// (Creature.cpp:3775-3780) / bot_ai::ReleaseSpellCooldown
// (bot_ai.cpp:4551-4570): a cooldown-started-on-event spell's
// infinity park is replaced by its real RecoveryTime (and category
// cooldown, unless SPELL_ATTR6_IGNORE_CATEGORY_COOLDOWN_MODS); a
// non-on-event spell is a logged no-op in C++. The
// ApplyBotSpellCooldownMods spellmod terms have no Go creature
// model (recordCreatureSpellCooldown precedent).
func (s *Server) releaseBotSpellCooldown(m *creatureMotion, spellID uint32) {
	if s == nil || m == nil || m.FlagsExtra&npcbotCreatureFlagMask == 0 || s.Data == nil {
		return
	}
	spell, found, err := s.Data.Spell(s.spellFirstRank(spellID))
	if err != nil || !found || !s.spellIsCooldownStartedOnEvent(spell) {
		return
	}
	now := time.Now()
	s.pruneCreatureSpellCooldowns(m, now)
	if m.SpellCooldowns == nil {
		m.SpellCooldowns = make(map[uint32]time.Time)
	}
	recMs := int64(spell.RecoveryTime)
	if recMs < 0 {
		recMs = 0
	}
	m.SpellCooldowns[spell.ID] = now.Add(time.Duration(recMs) * time.Millisecond)
	catMs := int64(spell.CategoryRecoveryTime)
	if catMs > 0 && spell.Category != 0 && spell.AttributesEx6&spellAttr6IgnoreCategoryCooldownMods == 0 {
		catEnd := now.Add(time.Duration(catMs) * time.Millisecond)
		if m.SpellCategoryCooldowns == nil {
			m.SpellCategoryCooldowns = make(map[uint32]time.Time)
		}
		if m.SpellCooldownCategories == nil {
			m.SpellCooldownCategories = make(map[uint32]uint32)
		}
		if m.SpellCooldownCategoryEnds == nil {
			m.SpellCooldownCategoryEnds = make(map[uint32]time.Time)
		}
		m.SpellCategoryCooldowns[spell.Category] = catEnd
		m.SpellCooldownCategories[spell.ID] = spell.Category
		m.SpellCooldownCategoryEnds[spell.ID] = catEnd
	}
}

// parkBotCooldownOnHold is the npcbot arm of Aura::_ApplyForTarget
// (SpellAuras.cpp:583-584): a bot caster's cooldown-started-on-event
// aura parks the infinity cooldown (AddBotSpellCooldown(id,
// uint32 max)) until _UnapplyForTarget releases it. Caster known
// only by GUID at the aura funnels; non-bot casters park nothing
// here (the player arm rides startSpellCooldownOnHold).
func (s *Server) parkBotCooldownOnHold(mapID, instanceID uint32, casterGUID uint64, spellID uint32) {
	if s == nil || casterGUID == 0 {
		return
	}
	if m := s.findCreatureMotion(mapID, instanceID, casterGUID); m != nil &&
		m.FlagsExtra&creatureFlagExtraNPCBot != 0 {
		s.addBotSpellCooldown(m, spellID, ^uint32(0))
	}
}

// releaseBotCooldownOnUnapply is the npcbot arm of
// Aura::_UnapplyForTarget (SpellAuras.cpp:616-617).
func (s *Server) releaseBotCooldownOnUnapply(mapID, instanceID uint32, casterGUID uint64, spellID uint32) {
	if s == nil || casterGUID == 0 {
		return
	}
	if m := s.findCreatureMotion(mapID, instanceID, casterGUID); m != nil &&
		m.FlagsExtra&creatureFlagExtraNPCBot != 0 {
		s.releaseBotSpellCooldown(m, spellID)
	}
}

// guardianSpiritBotGlyphCooldown is the npcbot branch of
// Aura::HandleAuraSpecificMods' Guardian Spirit arm
// (SpellAuras.cpp:1714-1725): Guardian Spirit (47788) leaving by
// expiry, cast by a bot still holding its cooldown, resets that
// cooldown to a flat 60s (AddBotSpellCooldown(47788, 60000) plus
// the SpellHistory reset/re-add — one store in Go). Unlike the
// player arm there is no glyph-aura gate. Returns true when the
// bot arm consumed the expiry (C++ breaks out of the switch).
func (s *Server) guardianSpiritBotGlyphCooldown(mapID, instanceID uint32, casterGUID uint64) bool {
	if s == nil || casterGUID == 0 {
		return false
	}
	m := s.findCreatureMotion(mapID, instanceID, casterGUID)
	if m == nil || m.FlagsExtra&creatureFlagExtraNPCBot == 0 {
		return false
	}
	if !s.creatureHasBotSpellCooldown(m, 47788) {
		return false
	}
	s.addBotSpellCooldown(m, 47788, 60000)
	return true
}

// botEquipEntry mirrors Creature::GetBotEquips (Creature.cpp:
// 3790-3792): the bot's equip item in a BOT_SLOT_* slot, 0 without
// a bot AI. Go equips are bare item entry IDs (characters_npcbot
// equips columns), never Item instances, so the entry ID is the
// bridgeable value; GetBotEquipsByGuid (:3794-3796) has no model
// (no item GUIDs exist to match — the shaman imbue arms,
// spell_shaman.cpp:730/777/2378/2431, stay out with it).
// Consumers: wand school mask (Spell.cpp:560-565), hunter
// weapon-damage arm (SpellEffects.cpp:708, equip-template damage
// leg unmodeled — strip 273), rogue dagger arm
// (SpellEffects.cpp:3248), inspect display (SpellHandler.cpp:720),
// plus the strip-273 ammo/item-proc readers of data.Equips.
func (s *Server) botEquipEntry(m *creatureMotion, slot int) uint32 {
	if s == nil || m == nil || m.FlagsExtra&creatureFlagExtraNPCBot == 0 ||
		slot < 0 || slot >= BotInventorySize || s.Features == nil || s.Features.NPCBots == nil {
		return 0
	}
	data, ok := s.Features.NPCBots.Get(m.Entry)
	if !ok {
		return 0
	}
	return data.Equips[slot]
}

// botCustomSpells is bot_ai::BotCustomSpells as filled by
// InitBotCustomSpells (bot_ai.cpp:12554-12580; ids botcommon.h:
// 624-663) — the modified spells only bot/bot-pet casters may cast.
var botCustomSpells = map[uint32]bool{
	44816: true, // SPELL_TRANSPARENCY_50
	31599: true, // SPELL_NETHERWALK
	69936: true, // SPELL_MIRROR_IMAGE_BM
	38085: true, // SPELL_SHADOW_BLAST
	16408: true, // SPELL_SHADOW_BOLT
	17012: true, // SPELL_DEVOUR_MAGIC
	25755: true, // SPELL_DRAIN_MANA
	33394: true, // SPELL_REPLENISH_MANA
	34756: true, // SPELL_REPLENISH_HEALTH
	1234:  true, // SPELL_BRILLIANCE_AURA
	9488:  true, // SPELL_FIREBALL
	15783: true, // SPELL_BLIZZARD
	35593: true, // SPELL_SUMMON_WATER_ELEMENTAL
	72898: true, // SPELL_WATERBOLT
	20810: true, // SPELL_VAMPIRIC_AURA
	20663: true, // SPELL_SLEEP
	34240: true, // SPELL_CARRION_SWARM
	12740: true, // SPELL_INFERNO
	32897: true, // SPELL_FEEDBACK
}

// isBotCustomSpell mirrors Creature::IsBotCustomSpell
// (Creature.cpp:3800-3803) / bot_ai::IsBotCustomSpell
// (bot_ai.cpp:12535-12538). The set is only filled when bots are
// enabled (BotMgr::Initialize, botmgr.cpp:147-154), so the
// predicate is config-gated. Sole consumer: WorldObject::CastSpell
// (Object.cpp:2888-2895) rejects a custom spell from any caster
// that is not an NPCBot or NPCBotPet.
func (s *Server) isBotCustomSpell(spellID uint32) bool {
	if s == nil || s.Features == nil || s.Features.NPCBots == nil ||
		!s.Features.NPCBots.Config().Enable {
		return false
	}
	return botCustomSpells[spellID]
}

// spendBotRunes mirrors Creature::SpendBotRunes (Creature.cpp:
// 3783-3786) for the only override, bot_death_knight_ai::SpendRunes
// (bot_death_knight_ai.cpp:232-294), called from Spell::TakePower's
// POWER_RUNE arm for DK bots (Spell.cpp:4843-4848). The rune-state
// legs (per-rune cooldowns, death-rune conversion, Freezing Fog
// zeroing, Blade Barrier / T10 procs on cooled-rune counts) are bot
// class-AI state with no Go model — stay-out. The observable leg
// is the runic-power gain: ModifyPower(POWER_RUNIC_POWER,
// RunicPower * RATE_POWER_RUNICPOWER_INCOME) (:286); Go has no
// runic-income rate config, so the rate-1 value applies, clamped
// to the motion's runic-power max like ModifyPower.
func (s *Server) spendBotRunes(m *creatureMotion, spellID, runeCostID uint32) {
	if s == nil || m == nil || s.Data == nil || runeCostID == 0 {
		return
	}
	class, ok := s.npcBotClassOf(m)
	if !ok || class != BotClassDeathKnight {
		return
	}
	cost, found, err := s.Data.SpellRuneCost(runeCostID)
	if err != nil || !found || cost.RunicPower == 0 {
		return
	}
	if powerRunicPower < len(m.Powers) {
		m.Powers[powerRunicPower] += cost.RunicPower
		if max := m.MaxPowers[powerRunicPower]; max != 0 && m.Powers[powerRunicPower] > max {
			m.Powers[powerRunicPower] = max
		}
	}
}
