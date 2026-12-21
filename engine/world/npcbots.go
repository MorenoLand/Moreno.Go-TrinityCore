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

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/config"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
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
// stat. The stat itself (bot_ai::SetStats, bot_ai.cpp:2706-2741)
// has no Go model; its gate is exact — !CanParry leaves parry at
// 0 — and a parrying bot keeps the 5.0 base the stat starts from
// (rating/defense/class additions stay unmodeled).
func (s *Server) creatureParryChancePct(m *creatureMotion) float64 {
	if _, isBot := s.npcBotClassOf(m); isBot && !s.creatureCanParry(m) {
		return 0
	}
	return 5.0
}
