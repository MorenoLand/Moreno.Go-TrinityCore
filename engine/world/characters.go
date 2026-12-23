package world

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/version"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	characterFlagHideHelm        uint32 = 0x00000400
	characterFlagHideCloak       uint32 = 0x00000800
	characterFlagGhost           uint32 = 0x00002000
	characterFlagRename          uint32 = 0x00004000
	characterFlagLockedByBilling uint32 = 0x01000000
	characterFlagDeclined        uint32 = 0x02000000
	playerFlagGhost              uint32 = 0x00000010
	playerFlagNoXPGain           uint32 = 0x02000000 // PLAYER_FLAGS_NO_XP_GAIN (Player.h:358)
	playerFlagOutOfBounds        uint32 = 0x00004000 // PLAYER_FLAGS_IS_OUT_OF_BOUNDS (Player.h:347) — cleared by Player::RepopAtGraveyard
	playerFlagDeveloper          uint32 = 0x00008000 // PLAYER_FLAGS_DEVELOPER (Player.h:348) — IsDeveloper, CHAT_TAG_DEV
	playerFlagInPVP              uint32 = 0x00000200
	playerFlagPVPTimer           uint32 = 0x00040000
	playerFlagTaxiBenchmark      uint32 = 0x00020000 // PLAYER_FLAGS_TAXI_BENCHMARK (Player.h:350)
	playerFlagContestedPVP       uint32 = 0x00000100
	playerFlagUber               uint32 = 0x00080000 // PLAYER_FLAGS_UBER (Player.h:352)
	characterCustomizeNone       uint32 = 0
	characterCustomizeCustomize  uint32 = 0x00000001
	characterCustomizeFaction    uint32 = 0x00010000
	characterCustomizeRace       uint32 = 0x00100000
	atLoginRename                uint64 = 0x001
	atLoginResetSpells           uint64 = 0x002
	atLoginResetTalents          uint64 = 0x004 // AT_LOGIN_RESET_TALENTS (Player.h:459)
	atLoginCustomize             uint64 = 0x008
	atLoginResetPetTalents       uint64 = 0x010
	atLoginFirst                 uint64 = 0x020
	atLoginChangeFaction         uint64 = 0x040
	atLoginChangeRace            uint64 = 0x080
	atLoginResurrect             uint64 = 0x100
	inventorySlotBagEnd                 = 23
	charCreateSuccess                   = 47
	charCreateError                     = 48
	charCreateFailed                    = 49
	charCreateDisabled                  = 51
	charCreatePvpTeamsViolation         = 52
	charCreateServerLimit               = 53
	charCreateAccountLimit              = 54
	charCreateExpansion                 = 57
	charCreateExpansionClass            = 58
	charCreateLevelRequirement          = 59
	charCreateUniqueClassLimit          = 60
	charCreateNameInUse                 = 50
	// SendCharRename/SendCharCustomize/SendCharFactionChange result codes
	// (SharedDefines.h:3447-3463, :3428-3431).
	charCreateCharacterArenaLeader = 64
	charCreateCharacterSwapFaction = 66
	charCreateCharacterRaceOnly    = 67
	charNameFailure                = 88
	charNameNoName                 = 89
	charNameTooShort               = 90 // CHAR_NAME_TOO_SHORT (SharedDefines.h:3457)
	charNameTooLong                = 91 // CHAR_NAME_TOO_LONG (SharedDefines.h:3458)
	charNameInvalidCharacter       = 92 // CHAR_NAME_INVALID_CHARACTER (SharedDefines.h:3459)
	charNameMixedLanguages         = 93 // CHAR_NAME_MIXED_LANGUAGES (SharedDefines.h:3460)
	charNameThreeConsecutive       = 98 // CHAR_NAME_THREE_CONSECUTIVE (SharedDefines.h:3465)
	charNameReserved               = 95
	charDeleteSuccess              = 71
	charDeleteFailed               = 72
	charDeleteFailedGuildLeader    = 74
	charDeleteFailedArenaCaptain   = 75
	// Player::DeleteFromDB delete methods (Player.h:785-786).
	charDeleteRemove = 0
	charDeleteUnlink = 1
)

type enumCharacter struct {
	GUID        uint64
	Name        string
	Race        uint8
	Class       uint8
	Gender      uint8
	Skin        uint8
	Face        uint8
	HairStyle   uint8
	HairColor   uint8
	FacialStyle uint8
	Level       uint8
	Zone        uint32
	Map         uint32
	X           float32
	Y           float32
	Z           float32
	GuildID     uint32
	PlayerFlags uint32
	AtLogin     uint16
	PetEntry    uint32
	PetDisplay  uint32
	PetLevel    uint32
	Equipment   string
	Banned      bool
}

func CharacterCreationDefaults() (uint32, uint32) {
	return ^uint32(0), 0
}

func (s *session) handleCharEnum(ctx context.Context) bool {
	// WorldSession.cpp:381: receiving CMSG_CHAR_ENUM clears
	// m_playerRecentlyLogout, so pre-login packets may be requeued again
	// for the next login instead of dropped as post-logout lag.
	s.recentlyLoggedOut = false
	if _, err := s.server.CharactersStore.ExecStatement(ctx, "CHAR_DEL_EXPIRED_BANS"); err != nil {
		s.debug("character enumeration cleanup failed", "account", s.accountName, "error", err)
	}
	rows, err := s.server.CharactersStore.QueryStatement(ctx, "CHAR_SEL_ENUM", 0, s.accountID)
	// WorldSession::HandleCharEnum (CharacterHandler.cpp:225-232): a null query
	// result skips the row loop but the empty SMSG_CHAR_ENUM is still sent —
	// the session stays open, so a query failure drops through to the send below.
	queryOK := err == nil
	if err != nil {
		s.debug("character enumeration query failed", "account", s.accountName, "error", err)
	} else {
		defer rows.Close()
	}
	packet := protocol.NewBuffer(1 + 128)
	packet.WriteU8(0)
	s.legitimate = make(map[uint64]struct{})
	s.characterNames = make(map[uint64]enumCharacter)
	characters := make([]enumCharacter, 0)
	for queryOK && rows.Next() {
		character, err := scanEnumCharacter(rows)
		if err != nil {
			// Player::BuildEnumData failure skips the row in C++
			// (CharacterHandler.cpp:239-249) — keep the packet valid, session open.
			s.debug("character enumeration scan failed", "account", s.accountName, "error", err)
			continue
		}
		// Player::IsValidGender (Player.h:1334): Gender <= GENDER_FEMALE (1);
		// a GENDER_NONE (2) row is skipped by BuildEnumData, not listed.
		if character.Race == 0 || character.Class == 0 || character.Gender > 1 {
			continue
		}
		// Player::BuildEnumData (Player.cpp:1447-1453): a race/class pair with
		// no playercreateinfo row skips the character, same as
		// sObjectMgr->GetPlayerInfo returning null.
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			var pairOK int
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM playercreateinfo WHERE race = ? AND class = ? LIMIT 1", character.Race, character.Class).Scan(&pairOK); err != nil {
				continue
			}
		}
		if s.server.Data != nil {
			if valid, known, appearanceErr := s.server.Data.ValidateAppearance(character.Race, character.Class, character.Gender, character.HairStyle, character.HairColor, character.Face, character.FacialStyle, character.Skin, false); appearanceErr == nil && known && !valid {
				character.Skin, character.Face, character.HairStyle, character.HairColor, character.FacialStyle = 0, 0, 0, 0, 0
				// Player.cpp:1460-1466: the at-login flag DB write only runs
				// when the flag is not already set.
				if character.AtLogin&uint16(atLoginCustomize) == 0 {
					_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET skin = 0, face = 0, hairStyle = 0, hairColor = 0, facialStyle = 0, at_login = at_login | 8 WHERE guid = ? AND account = ?", character.GUID, s.accountID)
				}
				character.AtLogin |= uint16(atLoginCustomize)
			}
		}
		characters = append(characters, character)
	}
	if queryOK {
		if err := rows.Err(); err != nil {
			s.debug("character enumeration rows failed", "account", s.accountName, "error", err)
		}
		rows.Close()
	}
	count := uint8(0)
	for _, character := range characters {
		s.loadEnumEquipment(ctx, &character)
		s.buildEnumCharacter(ctx, packet, character)
		s.characterNames[character.GUID] = character
		if !character.Banned {
			s.legitimate[character.GUID] = struct{}{}
		}
		if count < 255 {
			count++
		}
	}
	if err := packet.Put(0, []byte{count}); err != nil {
		// C++ data.put<uint8>(0, num) cannot fail; a corrupt in-memory packet is
		// dropped, never a disconnect.
		return true
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_CHAR_ENUM), packet.Bytes(), true); err != nil {
		s.debug("character enumeration response failed", "account", s.accountName, "error", err)
		return false
	}
	s.debug("character enumeration sent", "account", s.accountName, "count", count)
	return true
}

func (s *session) loadEnumEquipment(ctx context.Context, character *enumCharacter) {
	if character == nil {
		return
	}
	character.Equipment = s.loadEquipmentCache(ctx, character.GUID, character.Equipment)
}

func (s *session) loadEquipmentCache(ctx context.Context, guid uint64, cached string) string {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return cached
	}
	parts := make([]string, int(inventorySlotBagEnd)*2)
	for i := range parts {
		parts[i] = "0"
	}
	itemSlots := make(map[int64]int64)
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, `SELECT ci.slot, ii.guid, ii.itemEntry
		FROM character_inventory AS ci JOIN item_instance AS ii ON ii.guid = ci.item
		WHERE ci.guid = ? AND ci.bag = 0 AND ci.slot < ? ORDER BY ci.slot`, guid, inventorySlotBagEnd)
	if err != nil {
		return cached
	}
	defer rows.Close()
	for rows.Next() {
		var slot, itemGUID, itemEntry int64
		if rows.Scan(&slot, &itemGUID, &itemEntry) != nil || slot < 0 || slot >= int64(inventorySlotBagEnd) || itemEntry <= 0 {
			continue
		}
		parts[slot*2] = strconv.FormatInt(itemEntry, 10)
		itemSlots[itemGUID] = slot
	}
	if err := rows.Err(); err != nil {
		return cached
	}
	rows.Close()
	for itemGUID, slot := range itemSlots {
		var enchantments sql.NullString
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COALESCE(enchantments, '') FROM item_instance WHERE guid = ?", itemGUID).Scan(&enchantments); err != nil || !enchantments.Valid {
			continue
		}
		parts[slot*2+1] = strconv.FormatUint(uint64(packVisibleEnchantments(enchantments.String)), 10)
	}
	return strings.Join(parts, " ") + " "
}

func packVisibleEnchantments(raw string) uint32 {
	fields := strings.Fields(raw)
	var packed uint32
	for _, index := range []int{0, 3} {
		if index >= len(fields) {
			continue
		}
		value, err := strconv.ParseUint(fields[index], 10, 16)
		if err == nil {
			packed |= uint32(value) << uint(index/3*16)
		}
	}
	return packed
}

func (s *session) handleCharCreate(ctx context.Context, payload []byte) bool {
	b := protocol.NewReader(payload)
	name, err := b.ReadCString()
	if err != nil {
		// Truncated packet: WorldSession::Update catches ByteBufferException and
		// skips the packet (WorldSession.cpp:425-432) — drop, conn open.
		return true
	}
	values := make([]uint8, 9)
	for i := range values {
		values[i], err = b.ReadU8()
		if err != nil {
			// Truncated packet: WorldSession::Update catches ByteBufferException
			// and skips the packet (WorldSession.cpp:425-432).
			return true
		}
	}
	race, class, gender := values[0], values[1], values[2]
	// CharacterHandler.cpp:293: the team-mask gate is skipped for sessions
	// holding RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_TEAMMASK.
	if !s.skipCharCreateTeammask {
		if disabled := s.server.Config.CharacterCreatingDisabled; disabled != 0 {
			team := raceTeam(race)
			if (team == 1 && disabled&1 != 0) || (team == 2 && disabled&2 != 0) {
				return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateDisabled)
			}
		}
	}
	raceAllowed, raceRequiredExpansion := s.server.raceDefinition(race)
	classAllowed, classRequiredExpansion := s.server.classDefinition(class)
	// CharacterHandler.cpp:359-377: a race row that exists but is not
	// playable answers CHAR_CREATE_DISABLED at the racemask gate, not
	// CHAR_CREATE_FAILED — only an unknown race fails the lookup. The
	// unplayable race falls through the lookup-fail and expansion gates
	// (C++ checks expansions before the playable gate) and is caught below.
	if !classAllowed || (!raceAllowed && !s.server.raceKnownUnplayable(race)) {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateFailed)
	}
	if raceRequiredExpansion > uint32(s.accountExpansion) {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateExpansion)
	}
	if classRequiredExpansion > uint32(s.accountExpansion) {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateExpansionClass)
	}
	if !s.skipCharCreateRacemask {
		if s.server.raceKnownUnplayable(race) {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateDisabled)
		}
		if s.server.Config.CharacterCreatingDisabledRaceMask&(uint32(1)<<(race-1)) != 0 {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateDisabled)
		}
	}
	if !s.skipCharCreateClassmask {
		if s.server.Config.CharacterCreatingDisabledClassMask&(uint32(1)<<(class-1)) != 0 {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateDisabled)
		}
	}
	// CharacterHandler.cpp:277-377: every packet field is parsed up front,
	// but name normalization runs after the creation-mask gates — a disabled
	// faction or race/class mask answers CHAR_CREATE_DISABLED even for a
	// malformed name, == C++ error precedence. The race/class hardening gate
	// has no C++ twin; it sits here so the mask gates keep C++ precedence
	// on malformed packets. Gender is not gated
	// here: Player::Create rejects it with CHAR_CREATE_ERROR after every
	// handler-level gate (see the Create-point check below).
	if race == 0 || class == 0 {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateFailed)
	}
	// normalizePlayerName: the name C++ validates and stores is the
	// normalized form (lowercased, first letter upper); empty/invalid-UTF-8
	// answers CHAR_NAME_NO_NAME.
	if !utf8.ValidString(name) {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charNameNoName)
	}
	name = normalizePlayerName(name)
	if name == "" {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charNameNoName)
	}
	// ObjectMgr::CheckPlayerName (CharacterHandler.cpp:381-386): C++ forwards
	// the specific failure code to SendCharCreate — too short/long, mixed
	// languages, three consecutive — not CHAR_CREATE_FAILED, and the
	// three-consecutive arm (ObjectMgr.cpp:8620-8623) is a real gate the
	// old bool check never enforced. Runs after the creation-mask gates,
	// == C++ order.
	if res := s.checkPlayerName(name); res != 0 {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), res)
	}
	// ObjectMgr::IsReservedName (ObjectMgr.cpp:8515-8524): lowercased exact
	// match against the reserved_name rows, gated on
	// RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RESERVEDNAME
	// (CharacterHandler.cpp:392). Answers CHAR_NAME_RESERVED (95); the gate
	// sits between the CheckPlayerName-equivalent (validCharacterName just
	// above) and the death-knight arm below, == C++ order.
	if !s.skipReservedNameCheck {
		var reserved int
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM reserved_name WHERE name = ?", strings.ToLower(name)).Scan(&reserved); err == nil && reserved > 0 {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charNameReserved)
		}
	}
	// CharacterHandler.cpp:394: the death-knight arms are skipped for sessions
	// holding RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_DEATH_KNIGHT.
	// Only the two speedup checks live up front (CharacterHandler.cpp:397-410):
	// a zero per-realm limit, or a required level above MaxPlayerLevel, answers
	// before the name/account/realm gates. The slot-count and level-requirement
	// arms run in finalizeCharacterCreation, after those gates — see below.
	if class == 6 && !s.skipCharCreateDeathKnight {
		if s.server.Config.DeathKnightsPerRealm == 0 {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateUniqueClassLimit)
		}
		if required := s.server.Config.CharacterCreatingMinLevelForDeathKnight; required > s.server.Config.MaxPlayerLevel {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateLevelRequirement)
		}
	}
	row, err := s.server.CharactersStore.QueryRowStatement(ctx, "CHAR_SEL_CHECK_NAME", name)
	// CharacterHandler.cpp:420-424: a null name-check result falls through as
	// "name free" — a failed check never disconnects.
	nameInUse := false
	if err != nil {
		s.debug("character create name check failed", "account", s.accountName, "error", err)
	} else {
		var exists int64
		if serr := row.Scan(&exists); serr == nil {
			nameInUse = true
		} else if !errors.Is(serr, sql.ErrNoRows) {
			s.debug("character create name scan failed", "account", s.accountName, "error", serr)
		}
	}
	if nameInUse {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), 50)
	}
	// CharacterHandler.cpp:430-440: the account limit counts characters across
	// all realms via LOGIN_SEL_SUM_REALM_CHARACTERS
	// ("SELECT SUM(numchars) FROM realmcharacters WHERE acctid = ?"), not this
	// realm's rows — a NULL sum (no rows) counts as zero like C++ GetDouble().
	var realmChars sql.NullFloat64
	// CharacterHandler.cpp:434-438: a null SUM result counts as zero and the
	// account-limit check proceeds — never a disconnect.
	sumRow, sumErr := s.server.AuthStore.QueryRowStatement(ctx, "LOGIN_SEL_SUM_REALM_CHARACTERS", s.accountID)
	if sumErr != nil {
		s.debug("character create realm-character sum statement failed", "account", s.accountName, "error", sumErr)
	} else if err := sumRow.Scan(&realmChars); err != nil {
		s.debug("character create realm-character sum failed", "account", s.accountName, "error", err)
	}
	accountCharacters := 0.0
	if realmChars.Valid {
		accountCharacters = realmChars.Float64
	}
	if accountCharacters >= float64(s.server.Config.CharactersPerAccount) {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateAccountLimit)
	}
	var realmCharacterCount int64
	// CharacterHandler.cpp:449-463: a null CHAR_SEL_SUM_CHARS result leaves
	// CharCount at zero and the per-realm check proceeds — never a disconnect.
	if err := s.server.CharactersStore.QueryRowContext(ctx, "SELECT COUNT(guid) FROM characters WHERE account = ?", s.accountID).Scan(&realmCharacterCount); err != nil {
		s.debug("character create realm count failed", "account", s.accountName, "error", err)
	}
	if realmCharacterCount >= int64(s.server.Config.CharactersPerRealm) {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateServerLimit)
	}
	// CharacterHandler.cpp:467-476: allowTwoSideAccounts is
	// !IsPvPRealm() || HasPermission(RBAC_PERM_TWO_SIDE_CHARACTER_CREATION,
	// 24) — a GM holding the exemption is not refused the opposite team
	// on a PvP realm. The GameType 1/8/16 test is IsPvPRealm
	// (World.cpp:3527); the exemption is the cached session flag.
	if (s.server.Config.GameType == 1 || s.server.Config.GameType == 8 || s.server.Config.GameType == 16) && !s.twoSideCharacterCreation {
		var accRace uint8
		err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT race FROM characters WHERE account = ? LIMIT 1", s.accountID).Scan(&accRace)
		if err == nil {
			var accTeam uint8
			if accRace > 0 {
				accTeam = raceTeam(accRace)
			}
			if accTeam != raceTeam(race) {
				return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreatePvpTeamsViolation)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			// CharacterHandler.cpp:505-521: the team check lives inside
			// `if (result)` — a failed query skips it, never a disconnect.
			s.debug("character create team check failed", "account", s.accountName, "error", err)
		}
	}
	// finalizeCharacterCreation (CharacterHandler.cpp:467-521, 535-549): the
	// death-knight slot count decrements one free slot per existing death
	// knight on the account and answers UNIQUE_CLASS_LIMIT at zero, and the
	// level requirement is checked against every account character's level.
	// Both run here, after the name-in-use, account-limit, realm-limit and
	// PvP-team gates — a DK-full account with a taken name answers NAME_IN_USE.
	if class == 6 && !s.skipCharCreateDeathKnight {
		var deathKnights int64
		// C++ guards every create-path scalar query with `if (result)`
		// (CharacterHandler.cpp:420-452,476-521): a failed query leaves the zero
		// value and creation proceeds — never a disconnect.
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(guid) FROM characters WHERE account = ? AND class = ?", s.accountID, class).Scan(&deathKnights); err != nil {
			s.debug("character create death-knight count failed", "account", s.accountName, "error", err)
		}
		if deathKnights >= int64(s.server.Config.DeathKnightsPerRealm) {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateUniqueClassLimit)
		}
		if required := s.server.Config.CharacterCreatingMinLevelForDeathKnight; required > 0 {
			var maxLevel sql.NullInt64
			// CHAR_SEL_CHAR_CREATE_INFO ("SELECT level, race, class FROM
			// characters WHERE account = ?") has no class filter: every
			// account row, death knights included, feeds the level check.
			if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT MAX(level) FROM characters WHERE account = ?", s.accountID).Scan(&maxLevel); err != nil {
				s.debug("character create max-level query failed", "account", s.accountName, "error", err)
			}
			if !maxLevel.Valid || maxLevel.Int64 < int64(required) {
				return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateLevelRequirement)
			}
		}
	}
	// Player::Create reads the playercreateinfo spawn row; a missing
	// race/class row fails creation with CHAR_CREATE_ERROR, == C++. It runs
	// after every handler-level gate, so the query moved here from ahead of
	// the account-limit checks.
	var spawn struct {
		Map, Zone            uint32
		X, Y, Z, Orientation float32
	}
	if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT map, zone, position_x, position_y, position_z, orientation FROM playercreateinfo WHERE race = ? AND class = ?", race, class).Scan(&spawn.Map, &spawn.Zone, &spawn.X, &spawn.Y, &spawn.Z, &spawn.Orientation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateError)
		}
		// No C++ equivalent: the spawn row is loaded in-memory at startup there.
		// Drop so the client can retry; the session stays open.
		return true
	}
	// ObjectMgr::LoadPlayerInfo (ObjectMgr.cpp:3830-3890) drops spawn rows
	// with an out-of-range race/class, no DBC row, invalid map coords or a
	// home map that is instanceable at startup; Go has no load-time
	// equivalent, so the per-create row is validated here instead. The
	// race/class legs are subsumed by the DBC lookup-fail arms above (an
	// out-of-range race/class has no ChrRaces/ChrClasses row and already
	// answers FAILED), leaving the map/coords/instanceable legs:
	// IsValidMapCoord is the validMovementPosition twin
	// (GridDefines.h:216-234) and MapEntry.Instanceable is the
	// sMapStore->LookupEntry(mapId)->Instanceable() arm.
	if s.server.Data != nil {
		if mapEntry, ok, _ := s.server.Data.Map(spawn.Map); !ok || mapEntry.Instanceable() {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateError)
		}
	}
	if !validMovementPosition(spawn.X, spawn.Y, spawn.Z, spawn.Orientation) {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateError)
	}
	guid, err := s.server.allocateCharacterGUID(ctx)
	if err != nil {
		// No C++ equivalent: GUID generation is in-memory there. Drop so the
		// client can retry; the session stays open.
		s.debug("character create GUID allocation failed", "account", s.accountName, "error", err)
		return true
	}

	// Player::Create (Player.cpp): IsValidGender (Gender <= GENDER_FEMALE)
	// and ValidateAppearance(create=true) reject after every handler-level
	// gate, before any persistence, with CHAR_CREATE_ERROR — the early
	// hardening gate above must not answer CHAR_CREATE_FAILED for gender.
	if gender > 1 {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateError)
	}
	if s.server.Data != nil {
		if valid, known, appearanceErr := s.server.Data.ValidateAppearance(race, class, gender, values[5], values[6], values[4], values[7], values[3], true); appearanceErr == nil && known && !valid {
			return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), charCreateError)
		}
	}

	startLevel := uint8(1)
	if s.server.Config.StartPlayerLevel > 0 {
		startLevel = uint8(s.server.Config.StartPlayerLevel)
	}
	if class == 6 { // Death Knight
		if s.server.Config.StartDeathKnightPlayerLevel > 0 {
			startLevel = uint8(s.server.Config.StartDeathKnightPlayerLevel)
		} else {
			startLevel = 55
		}
	}
	// Player::Create (Player.cpp:577-583): an account holding
	// RBAC_PERM_USE_START_GM_LEVEL (41) starts at max(start,
	// GM.StartLevel) instead of the plain start level; the config load
	// already clamped GM.StartLevel to 1..MaxPlayerLevel (World.cpp:1012-1022).
	if s.useStartGMLevel {
		if gmLevel := s.server.Config.GMStartLevel; gmLevel > uint32(startLevel) {
			if maxLevel := s.server.Config.MaxPlayerLevel; maxLevel > 0 && gmLevel > maxLevel {
				gmLevel = maxLevel
			}
			startLevel = uint8(gmLevel)
		}
	}
	startMoney := s.server.Config.StartPlayerMoney
	startHonor := s.server.Config.StartHonorPoints
	startArena := s.server.Config.StartArenaPoints

	// WorldSession::HandleCharCreateOpcode (CharacterHandler.cpp:522-524,
	// 586-587): CONFIG_SKIP_CINEMATICS skips the intro cinematic — value 1
	// when the account already owns a character of the same race
	// (haveSameRace, scanned from the account's character rows), value 2
	// unconditionally. Default 0 keeps the cinematic, == C++.
	cinematic := uint8(0)
	if skipCine := s.server.Config.SkipCinematics; skipCine == 2 {
		cinematic = 1
	} else if skipCine == 1 {
		var sameRace int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM characters WHERE account = ? AND race = ?", s.accountID, race).Scan(&sameRace); err == nil && sameRace > 0 {
			cinematic = 1
		}
	}

	watchedFaction, drunkenness := CharacterCreationDefaults()
	args := []any{
		uint32(guid), s.accountID, name, race, class, gender,
		startLevel, uint32(0), startMoney,
		values[3], values[4], values[5], values[6], values[7],
		uint8(0), uint8(0), uint32(0), uint16(spawn.Map), uint32(0), uint8(0),
		spawn.X, spawn.Y, spawn.Z, spawn.Orientation,
		float32(0), float32(0), float32(0), float32(0), uint32(0), "",
		cinematic,
		uint32(0), uint32(0), float32(0), uint32(time.Now().Unix()), uint8(0), uint32(0), uint32(0),
		uint16(0), uint8(0), uint16(atLoginFirst), uint16(spawn.Zone), uint32(0), "",
		startArena, startHonor, uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0),
		uint64(0), watchedFaction, drunkenness, uint32(1),
		uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0),
		uint8(1), uint8(0), "", "", uint32(0), "", uint8(0), uint32(0),
	}
	if _, err := s.server.CharactersStore.ExecStatement(ctx, "CHAR_INS_CHARACTER", args...); err != nil {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), 48)
	}
	if err := s.ensureStartingGuild(ctx, guid); err != nil {
		s.debug("starting guild assignment failed", "account", s.accountName, "guid", guid, "error", err)
	}
	_, _ = s.server.CharactersStore.ExecStatement(ctx, "CHAR_INS_PLAYER_HOMEBIND", guid, spawn.Map, spawn.Zone, spawn.X, spawn.Y, spawn.Z)
	s.initializeCreatedPlayerStats(ctx, guid, race, class, startLevel)

	// Populate starter spells, skills, actions, equipment
	s.createStarterSpells(ctx, guid, race, class)
	s.createStarterSkills(ctx, guid, race, class, startLevel)
	s.createStarterActions(ctx, guid, race, class)
	s.createStarterOutfit(ctx, guid, race, class, gender)

	// CharacterHandler.cpp:556-562: LOGIN_REP_REALM_CHARACTERS stores the
	// per-realm character count + 1 — CharCount came from CHAR_SEL_SUM_CHARS
	// on this realm (realmCharacterCount above), not the all-realm SUM that
	// feeds the account-limit check. Writing the all-realm sum inflated this
	// realm's row and could falsely trip CHAR_CREATE_ACCOUNT_LIMIT later.
	count := uint32(realmCharacterCount) + 1
	if _, err := s.server.AuthStore.ExecStatement(ctx, "LOGIN_REP_REALM_CHARACTERS", count, s.accountID, s.server.RealmID); err != nil {
		// Post-create bookkeeping: the character row already exists. Drop so
		// the client retries; the session stays open.
		s.debug("character create post-create realm update failed", "account", s.accountName, "error", err)
		return true
	}
	s.legitimate[guid] = struct{}{}
	return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_CREATE), 47)
}

func (s *session) initializeCreatedPlayerStats(ctx context.Context, guid uint64, race, class, level uint8) {
	if s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	var baseHealth, baseMana int64
	_ = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT basehp, basemana FROM player_classlevelstats WHERE class = ? AND level = ?", class, level).Scan(&baseHealth, &baseMana)
	if baseHealth <= 0 {
		baseHealth = int64(20 + int(level)*15)
	}
	if baseMana <= 0 {
		baseMana = int64(80 + int(level)*20)
	}
	var str, agi, sta, inte, spi int64
	errStats := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT str, agi, sta, inte, spi FROM player_levelstats WHERE race = ? AND class = ? AND level = ?", race, class, level).Scan(&str, &agi, &sta, &inte, &spi)
	if errStats != nil {
		sta = int64(18 + int(level)*2)
		inte = int64(20 + int(level)*2)
	}
	totalHealth := baseHealth + sta*10
	totalMana := baseMana + inte*15
	_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET health = ?, power1 = ? WHERE guid = ?", totalHealth, totalMana, guid)
}

// refreshRealmCharacterCount mirrors World::UpdateRealmCharCount
// (World.cpp:3200-3222), called at the end of Player::DeleteFromDB
// (Player.cpp:4558-4560) on the char-delete path — updateRealmChars defaults
// true and both the REMOVE and UNLINK arms reach it. The account's row in the
// login realmcharacters table is replaced with the live character count; the
// char-create account-limit gate reads that row (CharacterHandler.cpp:434-442),
// so a delete without the refresh leaves a stale inflated count.
func (s *session) refreshRealmCharacterCount(ctx context.Context, accountID uint32) {
	if s == nil || s.server == nil || accountID == 0 {
		return
	}
	store := s.server.CharactersStore
	if store == nil || store.DB == nil {
		return
	}
	// CHAR_SEL_CHARACTER_COUNT (SELECT account, COUNT(guid) ... GROUP BY
	// account) yields no row when the account holds no characters — C++ skips
	// the replace then, so the refresh is skipped here too.
	row, err := store.QueryRowStatement(ctx, database.StatementID("CHAR_SEL_CHARACTER_COUNT"), accountID)
	var acct uint32
	var count uint64
	if err != nil || row.Scan(&acct, &count) != nil {
		return
	}
	if s.server.AuthStore == nil || s.server.AuthStore.DB == nil {
		return
	}
	// LOGIN_REP_REALM_CHARACTERS (REPLACE INTO realmcharacters
	// (numchars, acctid, realmid) VALUES (?, ?, ?)); C++ narrows the count
	// to uint8.
	_, _ = s.server.AuthStore.DB.ExecContext(ctx,
		"REPLACE INTO realmcharacters (numchars, acctid, realmid) VALUES (?, ?, ?)",
		uint8(count), accountID, s.server.RealmID)
}

func (s *session) handleCharDelete(ctx context.Context, payload []byte) bool {
	b := protocol.NewReader(payload)
	guid, err := b.ReadU64()
	if err != nil {
		// Truncated packet: WorldSession::Update catches ByteBufferException and
		// skips the packet (WorldSession.cpp:425-432) — drop, conn open.
		return true
	}
	// WorldSession::HandleCharDeleteOpcode (CharacterHandler.cpp:641-646): a
	// character loaded in any session cannot be deleted (silent return, no
	// result packet) — ObjectAccessor::FindPlayer covers every session, and
	// the local check covers a half-loaded own player.
	if s.playerLoaded && s.playerGUID == guid {
		return true
	}
	if s.server != nil {
		if sess := s.server.findSessionByGUID(guid); sess != nil {
			return true
		}
	}
	var guildLeaderCount int
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM guild WHERE leaderguid = ?", guid).Scan(&guildLeaderCount); err == nil && guildLeaderCount > 0 {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_DELETE), charDeleteFailedGuildLeader)
	}
	var arenaCaptainCount int
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM arena_team WHERE captainGuid = ?", guid).Scan(&arenaCaptainCount); err == nil && arenaCaptainCount > 0 {
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_DELETE), charDeleteFailedArenaCaptain)
	}
	var accountID uint32
	var charClass, charLevel uint8
	err = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT account, class, level FROM characters WHERE guid = ?", guid).Scan(&accountID, &charClass, &charLevel)
	// CharacterHandler.cpp:661-671: an unknown guid or a character from
	// another account is a silent return, not CHAR_DELETE_FAILED — the
	// sCharacterCache lookup + account gate in C++ sends no packet.
	if errors.Is(err, sql.ErrNoRows) || err != nil || accountID != s.accountID {
		return true
	}
	// Player::DeleteFromDB (Player.cpp:4204-4221): the delete method comes
	// from CharDelete.Method (0 = REMOVE, 1 = UNLINK); a character below the
	// configured minimum level always takes REMOVE. This is the
	// HandleCharDeleteOpcode path, so deleteFinally is never set.
	deleteMethod := s.server.Config.CharDeleteMethod
	if deleteMethod == charDeleteUnlink {
		minLevel := s.server.Config.CharDeleteMinLevel
		if charClass == 6 { // CLASS_DEATH_KNIGHT (Player.h:784)
			minLevel = s.server.Config.CharDeleteDeathKnightMinLevel
		}
		if uint32(charLevel) < minLevel {
			deleteMethod = charDeleteRemove
		}
	}
	// Player::DeleteFromDB CHAR_DELETE_REMOVE (Player.cpp:4253): the mail
	// return phase needs the doomed mails and their replacement mail IDs
	// before the tx so the write phase stays pure database work; the UNLINK
	// path keeps mails (Player.cpp:4537-4543) and needs neither. Notifies
	// fire post-commit, matching the deleteAccount char-tx paths.
	var doomedMails []doomedMail
	var mailIDs []uint32
	if deleteMethod != charDeleteUnlink {
		var mailErr error
		doomedMails, mailErr = s.loadCharacterDoomedMails(ctx, s.server.CharactersStore.DB, guid)
		if mailErr != nil {
			return true
		}
		mailIDs = s.server.reserveMailIDs(len(doomedMails))
	}
	var mailNotifyGUIDs []uint64
	tx, err := s.server.CharactersStore.DB.BeginTx(ctx, nil)
	if err != nil {
		return true
	}
	defer tx.Rollback()
	// CalendarMgr::RemoveAllPlayerEventsAndInvites (CalendarMgr.cpp:285-293):
	// events created by the deleted character are dropped with the removed
	// alert (SendCalendarEventRemovedAlert, u8(1) + event id + packed time) to
	// online relatives; the calendar mail arm is skipped because the remover
	// is empty on this path. The row deletes themselves run inside
	// deleteCharacterOwnedState below, before the character row goes away.
	type removedCalendarEvent struct {
		id        uint64
		eventTime uint32
	}
	var removedCalEvents []removedCalendarEvent
	if calRows, calErr := tx.QueryContext(ctx, "SELECT id, eventtime FROM calendar_events WHERE creator = ?", guid); calErr == nil {
		for calRows.Next() {
			var ev removedCalendarEvent
			if calRows.Scan(&ev.id, &ev.eventTime) == nil {
				removedCalEvents = append(removedCalEvents, ev)
			}
		}
		calRows.Close()
	}
	for _, ev := range removedCalEvents {
		remBuf := protocol.NewBuffer(16)
		remBuf.WriteU8(1)
		remBuf.WriteU64(ev.id)
		remBuf.WritePackedTime(time.Unix(int64(ev.eventTime), 0))
		for _, t := range calendarEventRelativeSessions(ctx, s.server, ev.id) {
			_ = t.write(uint16(protocol.OpcodeSMSG_CALENDAR_EVENT_REMOVED_ALERT), remBuf.Bytes(), true)
		}
	}
	// Player::DeleteFromDB pre-switch prelude (Player.cpp:4228-4246) plus the
	// HandleCharDeleteOpcode calendar arm (CharacterHandler.cpp:699): shared
	// by both delete methods.
	if err := deleteCharacterPrelude(ctx, tx, guid); err != nil {
		return true
	}
	if deleteMethod == charDeleteUnlink {
		// Player::DeleteFromDB CHAR_DELETE_UNLINK (Player.cpp:4537-4543,
		// CHAR_UPD_DELETE_INFO): the character is unlinked from the account,
		// the name is freed for reuse and the row shows as deleted in-game.
		// Owned state, mails, pets and social rows are kept, and npcbot
		// owners are not reset (REMOVE-only per Player.cpp:4532).
		if _, err := tx.ExecContext(ctx, "UPDATE characters SET deleteInfos_Name = name, deleteInfos_Account = account, deleteDate = UNIX_TIMESTAMP(), name = '', account = 0 WHERE guid = ?", guid); err != nil {
			return true
		}
		// CharacterHandler.cpp:689: OnPlayerDelete fires before the DB
		// reference is removed (successful delete only). Eluna carries the
		// guidlow (uint32).
		s.triggerPlayerEvent(ctx, scripting.PlayerEventCharacterDelete, uint32(guid))
		if err := tx.Commit(); err != nil {
			return true
		}
		s.refreshRealmCharacterCount(ctx, accountID)
		delete(s.legitimate, guid)
		return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_DELETE), charDeleteSuccess)
	}
	// Player::DeleteFromDB (Player.cpp:4349, CHAR_SEL_CHAR_SOCIAL): online
	// players who had the deleted character on their social list get
	// FRIEND_REMOVED. Capture those owners before the wipe below deletes
	// the rows.
	var deletedContacts []uint64
	if rows, qerr := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT DISTINCT guid FROM character_social WHERE friend = ?", guid); qerr == nil {
		for rows.Next() {
			var contactGUID uint64
			if rows.Scan(&contactGUID) == nil {
				deletedContacts = append(deletedContacts, contactGUID)
			}
		}
		rows.Close()
	}
	// Player::DeleteFromDB CHAR_DELETE_REMOVE (Player.cpp:4253): the deleted
	// character's COD mails carrying items are returned to their senders
	// before any owned-state rows are wiped, so the re-homed items survive
	// the item_instance-by-owner cleanup below. The write phase is pure
	// database work; new-mail notifies fire post-commit only.
	{
		nextMailID := 0
		notifies, mailErr := s.rehomeCharacterDoomedMails(ctx, tx, guid, accountID, doomedMails, func() uint32 {
			id := mailIDs[nextMailID]
			nextMailID++
			return id
		})
		if mailErr != nil {
			return true
		}
		mailNotifyGUIDs = notifies
	}
	if err := deleteCharacterOwnedState(ctx, tx, guid, s.server.Config.DeletedCharacterTicketTrace); err != nil {
		return true
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM characters WHERE guid = ?", guid); err != nil {
		return true
	}
	// CharacterHandler.cpp:689: OnPlayerDelete fires before the DB
	// reference is removed (successful delete only). Eluna carries the
	// guidlow (uint32).
	s.triggerPlayerEvent(ctx, scripting.PlayerEventCharacterDelete, uint32(guid))
	if err := tx.Commit(); err != nil {
		return true
	}
	for _, notifyGUID := range mailNotifyGUIDs {
		s.sendMailNotify(notifyGUID)
	}
	s.refreshRealmCharacterCount(ctx, accountID)
	s.releaseNpcBotOwnerCache(guid)
	for _, contactGUID := range deletedContacts {
		if sess := s.server.findSessionByGUID(contactGUID); sess != nil && sess.worldReady.Load() {
			_ = sess.sendFriendStatus(friendsResultRemoved, guid, "")
		}
	}
	delete(s.legitimate, guid)
	return sendCharacterResult(s, uint16(protocol.OpcodeSMSG_CHAR_DELETE), charDeleteSuccess)
}

func (s *session) handlePlayerLogin(ctx context.Context, payload []byte) (success bool) {
	var guid uint64
	var loginSelection worldportInstanceSelection
	var loginInstanceCommitted, loginAdmissionReserved, loginAdmissionCommitted bool
	s.playerLoading = true
	s.loginFarTeleport = false
	s.lfgDesyncRedirect = false
	s.worldReady.Store(false)
	s.setPendingBind(0, 0, 0, 0)
	defer func() {
		s.playerLoading = false
		s.loginFarTeleport = false
		if success {
			s.initialLoginPending = false
		} else {
			s.initialLoginPending = false
			s.worldReady.Store(false)
			if s.playerLoaded {
				// A login that fails after the player is loaded leaves the
				// transfer-window tail (playerLoaded, never in world): the
				// drain needs worldReady, which only a successful login
				// sets, and a retry login closes on the playerLoaded guard
				// (CharacterHandler.cpp:707-711 kick analogue), so the
				// pre-login buffer can never replay — drop it with the
				// failed login like C++ drops the recv queue with the
				// kicked session. A failure before the player loads keeps
				// the buffer: the retry login drains it like the C++
				// !_player requeue arm (WorldSession.cpp:312-326).
				s.preLoginQueue = nil
			}
		}
		// The releases are not gated on success: post-reservation drop paths
		// (persist/ensure errors, update-build failures) return true with the
		// session left open, and neither pending admissions nor reserved IDs
		// have a TTL or a session-close reaper, so gating on !success leaked
		// both permanently. Committed paths skip via the committed flags.
		if s.server != nil && loginAdmissionReserved && !loginAdmissionCommitted {
			s.server.releaseWorldportAdmission(instanceAdmissionKey{MapID: loginSelection.MapID, InstanceID: loginSelection.InstanceID})
		}
		if s.server != nil && loginSelection.Reserved && !loginInstanceCommitted {
			s.server.releaseWorldportInstanceID(loginSelection.InstanceID)
		}
		if !success {
			s.debug("player login failed", "account", s.accountName, "guid", guid)
		}
	}()
	if s.playerLoaded {
		return false
	}
	b := protocol.NewReader(payload)
	guid, err := b.ReadU64()
	if err != nil {
		// Truncated packet: WorldSession::Update catches ByteBufferException and
		// skips the packet (WorldSession.cpp:425-432) — drop, conn open.
		return true
	}
	if _, ok := s.legitimate[guid]; !ok {
		return false
	}
	s.playerGUID = guid
	s.loadAchievementState(ctx)
	state, err := s.loadPlayerState(ctx, guid)
	if err != nil {
		return false
	}
	// LFGPlayerScript::OnMapChanged groupless arm (LFGScripts.cpp:93-100)
	// at placement stage: a groupless player saved in an LFG dungeon map
	// relocates to homebind here, before dungeon admission or placement.
	s.relocateLoginLFGDesync(ctx, &state)
	if err := s.resolveLoginTaxi(ctx, &state); err != nil {
		return true
	}
	s.initialLoginPending = true
	mapEntry, mapFound, err := s.server.Data.Map(state.Map)
	if err != nil || !mapFound {
		// Player::LoadFromDB relocates to homebind on a bad map
		// (Player.cpp:17578-17586) — never a kick. Drop; the session stays open.
		return true
	}
	// Player::LoadFromDB (Player.cpp:17738-17747): a client whose expansion
	// is below the map's ExpansionID relocates to the homebind.
	if mapEntry.ExpansionID > uint32(s.accountExpansion) {
		if err := s.recoverLoginHomebindOrStart(ctx, &state); err != nil {
			return true
		}
		mapEntry, mapFound, err = s.server.Data.Map(state.Map)
		if err != nil || !mapFound {
			return true
		}
	}
	loginSelection = worldportInstanceSelection{MapID: state.Map, InstanceID: state.InstanceID}
	if mapEntry.IsDungeon() {
		var canCreate bool
		loginSelection, canCreate, err = s.resolveWorldportInstance(ctx, state, mapEntry)
		if err != nil {
			// C++ holder-init failure is a plain return (CharacterHandler.cpp
			// :725-728) and AddPlayerToMap failure teleports (:830-838) —
			// never a close. Drop; the session stays open.
			return true
		}
		if !canCreate {
			if loginSelection.Reserved {
				s.server.releaseWorldportInstanceID(loginSelection.InstanceID)
				loginSelection.Reserved = false
			}
			if err := s.recoverLoginInstanceMapFailure(ctx, &state); err != nil {
				return true
			}
			mapEntry, mapFound, err = s.server.Data.Map(state.Map)
			if err != nil || !mapFound {
				return true
			}
			loginSelection = worldportInstanceSelection{MapID: state.Map, InstanceID: state.InstanceID}
		} else {
			state.InstanceID = loginSelection.InstanceID
		}
	}
	firstLogin := state.AtLogin&uint32(atLoginFirst) != 0
	s.loadRandomBGStatus(ctx, guid)
	s.loadBattlegroundData(ctx, guid)
	s.loadInstanceTimeRestrictions(ctx)
	// Player::LoadFromDB (Player.cpp:17840-17842): the first autosave is
	// randomized in [interval/2, interval*3/2] so a mass login after
	// startup does not save every player at once.
	s.nextSave = randomizedPlayerSaveInterval()
	s.prepareLoginResurrection(ctx, &state)
	mounts, err := s.loadMountState(ctx, guid)
	if err != nil {
		// Login-stage DB failure: C++ holder-init failure is a plain return
		// (CharacterHandler.cpp:725-728), never a kick. Drop; session open.
		return true
	}
	s.mounts = mounts
	s.loadBuybackState(ctx, guid)
	state.Buyback = s.buyback
	s.logoutHook = false
	s.questStatusSent = false
	s.logoutAt = time.Time{}
	s.attackTarget = 0
	s.autoRepeatSpell = 0
	s.autoRepeatTarget = 0
	s.nearTeleportPending = false
	s.nearTeleportDest = nearTeleportDestination{}
	s.clearLastMovementInfo()
	s.rooted = false
	s.rootTimes = 0
	s.rootedByScript = false
	s.clearPlayerScriptMoveSlots()
	s.clearPlayerScriptSplineStamp()
	s.playerConfused, s.playerFleeing, s.playerControlSpeedPending = false, false, false
	s.playerFleeTargetGUID, s.playerControlNextAt = 0, time.Time{}
	s.playerLocked = false
	s.inFlight = false
	s.taxiFlight = nil
	s.gossip = nil
	s.gossipClosed = false
	s.breathTimer = -1
	s.fatigueTimer = -1
	s.player = &state
	// Player::LoadFromDB (Player.cpp:17883-17884): the honor rollover clock
	// starts at logout time and UpdateHonorFields runs at load, before any
	// login packet reads the today/yesterday fields.
	s.updateHonorFields()
	s.grantEarnedAchievementTitles()
	s.restoreBattlegroundLoginQueue(ctx, state)
	if (mapEntry.IsBattleground() || mapEntry.IsBattleArena()) && s.bgData.InstanceID == 0 {
		// Player::LoadFromDB (Player.cpp:17603-17637) "Bg was not found"
		// leg: a battleground map with no battleground instance relocates
		// to the entry point, or homebind when none was ever recorded.
		// restoreBattlegroundLoginQueue early-returns on bgData 0, so
		// without this an offline summon into a BG/arena map stranded the
		// player in that map with the stale saved instance id and no
		// battleground. C++ zeroes the instance id on this leg.
		if s.hasBattlegroundEntryPoint() {
			s.relocateLoginToBGEntryPoint()
			state.InstanceID = 0
		} else if err := s.recoverLoginHomebindOrStart(ctx, &state); err != nil {
			return true
		}
		s.clearAFKLeaveState()
		mapEntry, mapFound, err = s.server.Data.Map(state.Map)
		if err != nil || !mapFound {
			return true
		}
		loginSelection = worldportInstanceSelection{MapID: state.Map, InstanceID: state.InstanceID}
	}
	s.visiblePlayersMu.Lock()
	s.visiblePlayers = nil
	s.visiblePlayersMu.Unlock()
	s.resetDynObjectVisibility()
	s.contestedPVPEnd = time.Time{}
	s.playerLoaded = true
	if err := s.ensureStartingGuild(ctx, guid); err != nil {
		s.debug("starting guild assignment failed", "account", s.accountName, "guid", guid, "error", err)
	}
	if mapEntry.IsDungeon() {
		if !s.worldportInstanceHasRoom(loginSelection, mapEntry) {
			s.sendTransferAborted(state.Map, transferAbortMaxPlayers, 0)
			if loginSelection.Reserved {
				s.server.releaseWorldportInstanceID(loginSelection.InstanceID)
				loginSelection.Reserved = false
			}
			if err := s.recoverLoginInstanceMapFailure(ctx, &state); err != nil {
				return true
			}
			mapEntry, mapFound, err = s.server.Data.Map(state.Map)
			if err != nil || !mapFound || mapEntry.IsDungeon() {
				return true
			}
			loginSelection = worldportInstanceSelection{MapID: state.Map, InstanceID: state.InstanceID}
			s.player = &state
		} else {
			loginAdmissionReserved = !s.isMapAdmissionGM()
		}
	}
	difficulty := protocol.NewBuffer(12)
	difficulty.WriteU32(uint32(state.DungeonDifficulty))
	difficulty.WriteU32(1)
	difficulty.WriteU32(0)
	// Item-dependent passive auras (Player::_ApplyAllItemMods first loop,
	// Player.cpp:8361-8380): runs before the equip-spell leg like the C++
	// loop order; aura packets go out before LOGIN_VERIFY_WORLD.
	s.applyItemDependentAuras(ctx)
	// Login equip-spell re-application (Player::_ApplyAllItemMods equip leg,
	// Player.cpp:8385-8401): runs inside LoadFromDB before SendDungeonDifficulty
	// in C++; the cast merges with the DB-loaded auras, resetting equip-aura
	// durations to full, and the aura packets go out before LOGIN_VERIFY_WORLD.
	s.applyLoginItemEquipSpells(ctx)
	if err := s.write(uint16(protocol.OpcodeMSG_SET_DUNGEON_DIFFICULTY), difficulty.Bytes(), true); err != nil {
		return false
	}

	// Stream core login verification and capabilities
	if err := s.write(uint16(protocol.OpcodeSMSG_LOGIN_VERIFY_WORLD), buildLoginVerifyWorld(state), true); err != nil {
		return false
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_ACCOUNT_DATA_TIMES), buildAccountDataTimesWithTimestamps(time.Now(), characterAccountDataMask, s.loadAccountDataTimes(ctx, guid, characterAccountDataMask)), true); err != nil {
		return false
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_FEATURE_SYSTEM_STATUS), buildFeatureSystemStatus(), true); err != nil {
		return false
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_MOTD), buildMotd(s.server.Config.Motd), true); err != nil {
		return false
	}
	// Show the shutdown countdown to a player logging in while a timer
	// runs (CharacterHandler.cpp:989-990).
	s.server.loginShutdownNotice(s)
	if s.server.Config.ServerLoginInfo {
		s.sendSysMessage(version.String())
	}
	s.sendGuildLoginInfo(ctx)
	if err := s.write(uint16(protocol.OpcodeSMSG_LEARNED_DANCE_MOVES), buildLearnedDanceMoves(), true); err != nil {
		return false
	}
	s.loadExploredZones(ctx)
	if err := s.sendInitialPacketsBeforeAddToMap(ctx, state); err != nil {
		return false
	}
	s.lastFallZ = state.Z
	s.lastFallTime = 0
	if state.Cinematic == 0 {
		// CharacterHandler.cpp:812-815 (HandlePlayerLogin): the first-login
		// branch sets the cinematic flag unconditionally, before the
		// sequence lookup — the opcode handler itself never touches it.
		s.player.Cinematic = 1
		if !s.handleOpeningCinematic() {
			return false
		}
		if s.server.Config.PlayerStartString != "" {
			s.sendSysMessage(s.server.Config.PlayerStartString)
		}
	}
	// Instance transports are created on instance entry
	// (TransportMgr.cpp:459-469 sweep twin, createInstanceTransports);
	// the worldport route already does this, but a first login into
	// the instance after a restart never created the gunship, so
	// buildMapTransportUpdates below streamed nothing.
	if mapEntry.Instanceable() && state.InstanceID != 0 {
		s.server.createInstanceTransports(ctx, state.Map, state.InstanceID)
	}
	updates, err := s.server.buildPlayerUpdate(state)
	if err != nil {
		return true
	}
	attachedTransport, err := s.server.buildAttachedTransportUpdate(ctx, state)
	if err != nil {
		return true
	}
	attachedTransportPassengers, err := s.server.buildAttachedTransportPassengerUpdates(ctx, state, s)
	if err != nil {
		return true
	}
	attachedTransportPlayers, attachedTransportPlayerGUIDs, err := s.server.buildAttachedTransportPlayerUpdates(state, s.playerGUID, s)
	if err != nil {
		return true
	}
	s.captureUpdatePackets = true
	s.capturedUpdatePackets = nil
	inventoryErr := s.sendInventoryItemsBeforeMap(ctx)
	capturedInventoryPackets := s.capturedUpdatePackets
	s.captureUpdatePackets = false
	s.capturedUpdatePackets = nil
	if inventoryErr != nil {
		s.debug("inventory load failed", "account", s.accountName, "guid", s.playerGUID, "error", inventoryErr)
		return false
	}
	initialUpdatePackets := make([]*protocol.Packet, 0, len(capturedInventoryPackets)+3)
	if attachedTransport != nil {
		initialUpdatePackets = append(initialUpdatePackets, attachedTransport)
	}
	initialUpdatePackets = append(initialUpdatePackets, capturedInventoryPackets...)
	initialUpdatePackets = append(initialUpdatePackets, updates)
	if attachedTransportPassengers != nil {
		initialUpdatePackets = append(initialUpdatePackets, attachedTransportPassengers)
	}
	if attachedTransportPlayers != nil {
		initialUpdatePackets = append(initialUpdatePackets, attachedTransportPlayers)
	}
	initialUpdate, err := protocol.MergeUpdatePackets(s.compressionLevel(), initialUpdatePackets...)
	if err != nil || initialUpdate == nil {
		return true
	}
	if s.server.TraceRecorder != nil {
		payload := initialUpdate.Payload.Bytes()
		if initialUpdate.Opcode == uint16(protocol.OpcodeSMSG_COMPRESSED_UPDATE_OBJECT) {
			payload, err = protocol.DecompressUpdatePayload(payload)
			if err != nil {
				return true
			}
		}
		if len(s.loginCreateBlock) == 0 || !bytes.Contains(payload, s.loginCreateBlock) {
			return true
		}
	}
	if err := s.write(initialUpdate.Opcode, initialUpdate.Payload.Bytes(), true); err != nil {
		return false
	}
	s.markVisiblePlayers(attachedTransportPlayerGUIDs)
	s.server.broadcastPlayerCreate(state, s)
	mapTransportUpdates, err := s.server.buildMapTransportUpdates(state, state.TransportGUID)
	if err != nil {
		return true
	}
	if mapTransportUpdates != nil {
		if err := s.write(mapTransportUpdates.Opcode, mapTransportUpdates.Payload.Bytes(), true); err != nil {
			return false
		}
	}
	if loginSelection.CreateSave || loginSelection.BindPlayer || loginSelection.BindGroup || loginSelection.UnbindPlayerInstanceID != 0 {
		if err := s.persistWorldportInstance(ctx, loginSelection); err != nil {
			// C++ DB execs are fire-and-forget (CharacterHandler.cpp:843-847) —
			// never a close. Drop; the session stays open.
			return true
		}
		loginInstanceCommitted = true
		if loginSelection.Reserved {
			s.server.releaseWorldportInstanceID(loginSelection.InstanceID)
		}
	}
	if mapEntry.IsDungeon() && !loginSelection.CreateSave {
		if err := s.ensureWorldportInstanceSave(ctx, loginSelection, mapEntry); err != nil {
			// C++ DB execs are fire-and-forget (CharacterHandler.cpp:843-847) —
			// never a close. Drop; the session stays open.
			return true
		}
	}
	s.commitWorldportAdmission(loginSelection, loginAdmissionReserved)
	loginAdmissionCommitted = true
	s.sendWorldportGroupLockWarning(ctx, loginSelection)
	s.recordInstanceEnterTime(ctx, time.Now())
	sendNearbyObjects := func() bool {
		var nearbyPlayers, nearbyCreatures, nearbyGameObjects, nearbyCorpses *protocol.Packet
		var nearbyPlayerGUIDs []uint64
		var playerCount, creatureCount, goCount, corpseCount int
		var creatureErr, goErr, corpseErr error
		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			nearbyPlayers, playerCount, nearbyPlayerGUIDs = s.server.buildNearbyPlayerUpdatesWithCreated(s)
		}()
		go func() {
			defer wg.Done()
			nearbyCreatures, creatureCount, creatureErr = s.server.buildNearbyCreatureUpdates(ctx, state, s.currentPlayerPhaseMask(), s)
		}()
		go func() {
			defer wg.Done()
			nearbyGameObjects, goCount, goErr = s.server.buildNearbyGameObjectUpdates(ctx, state, false, s)
		}()
		go func() {
			defer wg.Done()
			nearbyCorpses, corpseCount, corpseErr = s.server.buildNearbyCorpseUpdates(ctx, state, s.currentPlayerPhaseMask())
		}()
		wg.Wait()
		if creatureErr != nil {
			s.debug("nearby creature load failed", "account", s.accountName, "error", creatureErr)
			return true
		}
		if goErr != nil {
			s.debug("nearby gameobjects load failed", "account", s.accountName, "error", goErr)
			return true
		}
		if corpseErr != nil {
			s.debug("nearby corpses load failed", "account", s.accountName, "error", corpseErr)
			return true
		}
		packet, err := protocol.MergeUpdatePackets(s.compressionLevel(), nearbyPlayers, nearbyCreatures, nearbyGameObjects, nearbyCorpses)
		if err != nil {
			s.debug("nearby visibility merge failed", "account", s.accountName, "error", err)
			return true
		}
		if packet != nil {
			if err := s.write(packet.Opcode, packet.Payload.Bytes(), true); err != nil {
				return false
			}
			if nearbyCreatures != nil {
				s.debug("nearby creatures sent", "account", s.accountName, "count", creatureCount)
			}
			if nearbyPlayers != nil {
				s.debug("nearby players sent", "account", s.accountName, "count", playerCount)
			}
			if nearbyGameObjects != nil {
				s.debug("nearby gameobjects sent", "account", s.accountName, "count", goCount)
			}
			if nearbyCorpses != nil {
				s.debug("nearby corpses sent", "account", s.accountName, "count", corpseCount)
			}
		}
		s.sendVisiblePlayerAuras(nearbyPlayerGUIDs)
		s.sendVisibleCreatureAuras(state)
		return true
	}
	if !sendNearbyObjects() {
		return false
	}
	if s.loadedCorpseBones {
		s.spawnLoadedCorpseBones(ctx)
		s.loadedCorpseBones = false
	}
	s.triggerPlayerEvent(ctx, scripting.PlayerEventMapChange, s.luaPlayer())
	s.triggerMapEntryEvent(ctx)
	s.fireInstanceLoad(ctx)
	s.fireInstancePlayerEnter(ctx)
	s.streamDynamicSpellObjects()
	s.lfgOnMapChanged(ctx, false)
	zoneID, areaID := s.server.zoneAndAreaID(state.Map, state.X, state.Y, state.Z, state.Zone)
	state.Zone = zoneID
	s.player.Zone = state.Zone
	s.areaID = areaID
	auraChanged := s.updateAreaDependentAuras(ctx, zoneID, areaID)
	itemChanged := s.autoUnequipOffhandIfNeeded(ctx)
	if s.applyZoneState(ctx, &state, zoneID, areaID, false) || auraChanged || itemChanged {
		s.sendPlayerUpdate()
	}
	s.handleOutdoorPvPEnterZone(ctx, zoneID)
	if state.Map == WGMapID && zoneID == WGZoneID {
		s.server.handleWGPlayerEnter(s)
	}
	s.server.ensureZoneWeather(ctx, zoneID, s)
	s.lastZoneUpdate = time.Now()
	s.updateLocalChannels(state.Zone)
	s.exploreArea(ctx, areaID)
	if err := s.write(uint16(protocol.OpcodeSMSG_INIT_WORLD_STATES), buildInitWorldStates(state, areaID, s.server.Config.ArenaSeasonID, s.server.Config.ArenaSeasonInProgress, s.server.outdoorPvPWorldStates(zoneID)), true); err != nil {
		return false
	}
	if state.Map == WSGMapID {
		// BattlegroundWS::FillInitialWorldStates (BattlegroundWS.cpp:820-858):
		// the live WSG world states follow the generic init block.
		s.server.sendWSGInitWorldStatesTo(s)
	}
	if state.Map == EOTSMapID {
		// BattlegroundEY::FillInitialWorldStates (BattlegroundEY.cpp:834-874):
		// the live EotS world states follow the generic init block.
		s.server.sendEOTSInitWorldStatesTo(s)
	}
	if state.Map == ABMapID {
		// BattlegroundAB::FillInitialWorldStates (BattlegroundAB.cpp:306-340):
		// the live AB world states follow the generic init block.
		s.server.sendABInitWorldStatesTo(s)
	}
	if state.Map == ICMapID {
		// BattlegroundIC::FillInitialWorldStates (BattlegroundIC.cpp:293-305):
		// the live IoC world states follow the generic init block.
		s.server.sendICInitialWorldStates(s)
		// BattlegroundIC::AddPlayer (BattlegroundIC.cpp:249-259): entering the
		// battleground applies the quarry/refinery buffs when the player's team
		// controls those nodes.
		s.server.applyICNodeAuras(s)
	}
	if state.Map == AVMapID {
		// BattlegroundAV::FillInitialWorldStates (BattlegroundAV.cpp:1033):
		// the live AV world states follow the generic init block — the
		// zone-change path sends them, the login path did not, so a
		// player logging in inside Alterac Valley never saw them.
		s.server.sendAVInitialWorldStates(s)
	}
	// Player::SendInitWorldStates tail (Player.cpp:9551-9552): the Call
	// to Arms weekend states and the Wintergrasp battlefield states
	// follow every init block.
	s.sendBGWeekendWorldStates(ctx)
	s.sendBattlefieldWorldStates()
	s.lastStreamX, s.lastStreamY, s.lastStreamZ = state.X, state.Y, state.Z
	s.resetTimeSync()
	if err := s.write(uint16(protocol.OpcodeSMSG_TIME_SYNC_REQ), buildTimeSyncRequest(0), true); err != nil {
		return false
	}
	s.recordTimeSyncSent(0)
	s.timeSyncNextCounter = 1
	s.timeSyncDue = time.Now().Add(5 * time.Second)
	if err := s.sendLoginEffect(); err != nil {
		return false
	}
	if err := s.sendLoginMovementDirectStates(); err != nil {
		return false
	}
	if err := s.sendLoginFlightState(); err != nil {
		return false
	}
	if err := s.sendLoginMovementStunAndCompoundStates(); err != nil {
		return false
	}
	s.sendLoadedAuras()
	s.sendLoginCharmControl()
	s.sendPlayerCollisionHeight()
	if err := s.sendInventoryDurations(ctx); err != nil {
		s.debug("inventory duration load failed", "account", s.accountName, "guid", s.playerGUID, "error", err)
		return false
	}
	s.questStatusSent = true
	if !s.sendQuestgiverStatusMultiple(ctx) || !s.sendTaxiNodeStatusMultiple(ctx) {
		return false
	}
	if err := s.sendLoginRaidDifficulty(ctx, state); err != nil {
		return false
	}
	if err := s.sendSharedQuestDetails(ctx); err != nil {
		return false
	}
	if _, err := s.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_CHAR_ONLINE", guid); err != nil {
		// CharacterHandler.cpp:843-847: the online-status execs are
		// fire-and-forget — never a close. Drop; the session stays open.
		return true
	}
	s.debug("world login stage", "stage", "character-online-complete", "guid", guid)
	if _, err := s.server.AuthStore.ExecStatement(ctx, "LOGIN_UPD_ACCOUNT_ONLINE", s.accountID); err != nil {
		return true
	}
	s.gameTimeStartedAt = time.Now()
	// CharacterHandler.cpp:856: pCurrChar->SetInGameTime(GameTime::GetGameTimeMS()):
	// Eluna Player:GetInGameTime (PlayerMethods.h:1227) returns this login-time
	// value verbatim — in this revision it is the server-uptime clock at
	// login, not accumulated played time.
	s.loginGameTimeMS = gameTimeMS()
	s.debug("world login stage", "stage", "account-online-complete", "guid", guid)
	s.sendLoadedGroup()
	s.server.broadcastFriendStatus(s.playerGUID, friendsResultOnline, uint32(state.Zone), uint32(state.Level), uint32(state.Class))
	if state.PlayerFlags&playerFlagGhost != 0 && !s.player.repopOnLogin {
		if !s.sendLoadedCorpse(ctx) {
			s.sendForcedMovement(uint16(protocol.OpcodeSMSG_MOVE_WATER_WALK))
		}
	}
	// Player::ContinueTaxiFlight; resolveLoginTaxi validated the destinations at
	// load time.
	if s.player != nil && s.player.TaxiPath != "" && !s.continueTaxiFlight() {
		s.player.TaxiPath = ""
	}
	if s.player.AtLogin&uint32(atLoginResetPetTalents) != 0 {
		s.resetPetTalentsAtLogin(ctx)
	}
	// Spawn active pet if one was active at logout (slot 0)
	if cdb := s.server.CharactersStore.DB; cdb != nil {
		var petID, entry, modelID, level, petType, reactState, curHealth, curMana int64
		var petName string
		if err := cdb.QueryRowContext(ctx,
			"SELECT id, entry, modelid, level, name, curhealth, curmana, COALESCE(PetType, 0), COALESCE(Reactstate, 1) FROM character_pet WHERE owner = ? AND slot = 0",
			s.playerGUID).Scan(&petID, &entry, &modelID, &level, &petName, &curHealth, &curMana, &petType, &reactState); err == nil {
			// Pet::LoadPetFromDB (Pet.cpp:213): the
			// IsPetNeedBeTemporaryUnsummoned arm records the pet number
			// so ResummonPetTemporaryUnSummonedIfAny brings it back on
			// revive/dismount. There is no duration arm — a saved
			// duration-summoned pet loads with m_duration 0.
			if ShouldTemporarilyUnsummonSavedPet(state.Health, state.PlayerFlags, state.UnitFlags, state.MountDisplayID) {
				s.temporaryUnsummonedPetNumber = uint32(petID)
			} else {
				petLevel := uint32(level)
				if petType == 0 && state.Level > 0 {
					petLevel = uint32(state.Level)
				}
				maxHP, _, maxMP, _ := s.getPetStats(ctx, uint32(entry), petLevel, uint8(petType), uint32(petID))
				if maxHP == 0 {
					maxHP = uint32(curHealth)
				}
				if maxMP == 0 {
					maxMP = uint32(curMana)
				}
				if curHealth > int64(maxHP) {
					curHealth = int64(maxHP)
				}
				if curMana > int64(maxMP) {
					curMana = int64(maxMP)
				}
				s.learnPetFamilyPassives(ctx, uint32(petID), uint32(entry))
				s.spawnPet(ctx, uint32(petID), uint32(entry), petName, petLevel, uint32(modelID), uint32(curHealth), maxHP, uint32(curMana), maxMP, uint8(reactState), sessionDestSnapshot{}, false)
				if s.player.PetGUID != 0 {
					_ = s.sendTalentsInfo(true)
				}
			}
		}
	}
	// No login FFA re-arm here: Player::UpdatePvPState (Player.cpp:22153)
	// is the only FFA seeder, and the applyZoneState pass above already
	// ran it with the NoPvP/GM gates — re-adding the byte here flagged
	// sanctuary/capital logins FFA whenever the resting flag was clear.
	if s.player.PlayerFlags&playerFlagContestedPVP != 0 {
		s.contestedPVPEnd = time.Now().Add(30 * time.Second)
	}
	if s.player.AtLogin&uint32(atLoginResetSpells) != 0 {
		if err := s.resetSpellsAtLogin(ctx); err == nil {
			s.player.AtLogin &^= uint32(atLoginResetSpells)
			if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
				_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET at_login = at_login & ~2 WHERE guid = ?", s.playerGUID)
			}
			s.sendNotification("All spells have been reset.")
		}
	}
	// CharacterHandler.cpp:901-906: the ResetTalents return is ignored —
	// talents info and the notification go out unconditionally; the at-login
	// flag is cleared inside resetTalents (Player.cpp:3994-3996).
	if s.player.AtLogin&uint32(atLoginResetTalents) != 0 {
		s.resetTalents(ctx, true)
		_ = s.sendTalentsInfo(false)
		s.sendNotification("All talents have been reset.")
	}
	if s.player.AtLogin&uint32(atLoginFirst) != 0 {
		s.player.AtLogin &^= uint32(atLoginFirst)
		if s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
			_, _ = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET at_login = at_login & ~32 WHERE guid = ?", s.playerGUID)
		}
		for _, spellID := range s.loadFirstLoginCastSpellIDs(ctx, s.player.Race, s.player.Class) {
			if s.server.Data == nil {
				continue
			}
			if _, found, err := s.server.Data.Spell(spellID); err == nil && found {
				s.castFirstLoginSpell(ctx, spellID, s.playerGUID)
			}
		}
		if s.server.Config.PlayerStartMapsExplored {
			for i := range s.player.ExploredZones {
				s.player.ExploredZones[i] = ^uint32(0)
			}
			s.persistExploredZones(ctx)
			s.sendPlayerUpdate()
		}
		if s.server.Config.PlayerStartAllReputation {
			s.applyStartAllReputation(ctx)
		}
	}
	if s.server.Config.AllFlightPaths {
		s.player.ExtraFlags |= playerExtraTaxiCheat
		s.persistExtraFlags()
	}
	s.expireOldMails(ctx)
	s.loadMailState(ctx)
	s.deleteInvalidMailedItems(ctx)
	s.sendNewMailNotification(ctx)
	// CharacterHandler.cpp:1001: !IsStandState && !UNIT_STATE_STUNNED
	// stands the player on login (SetStandState(STAND) leg).
	if !unitIsStandState(s.player.StandState) && s.player.UnitFlags&unitFlagStunned == 0 {
		s.standPlayerUp()
	}
	if s.player.PlayerFlags&playerFlagGM != 0 || s.player.ExtraFlags&playerExtraGMOn != 0 {
		s.sendNotification("GM mode is ON")
	}
	s.playerLoading = false
	s.updateAchievementCriteria(criteriaTypeOnLogin, 0, 1)
	// KNOWN_FACTIONS counts visible factions (AchievementMgr.cpp:1017,
	// GetVisibleFactionCount), not every seeded row.
	visibleFactions := uint32(0)
	for _, rep := range state.Reputations {
		if rep.Flags&factionFlagVisible != 0 {
			visibleFactions++
		}
	}
	s.setAchievementCriteria(criteriaTypeKnownFactions, 0, visibleFactions)
	if s.player.repopOnLogin {
		s.buildPlayerRepop(ctx, false)
		s.repopAtGraveyard(ctx)
		s.player.repopOnLogin = false
	}
	// ACHIEVEMENT_CRITERIA_TYPE_OWN_RANK is never fired by the C++
	// server (AchievementMgr.cpp:1130 "Not implemented yet"), so no
	// title fire belongs here.
	// Player::LoadFromDB (Player.cpp:17979) calls InitTalentForLevel, whose
	// normal arm calls SetFreeTalentPoints(talentPointsForLevel - used)
	// (Player.cpp:2833) — and SetFreeTalentPoints fires
	// OnPlayerFreeTalentPointsChanged (Player.cpp:4087-4090), i.e. event
	// 16. Level < 10 with no spent talents never calls it
	// (InitTalentForLevel :2805-2811 only calls SetFreeTalentPoints when
	// m_usedTalentCount > 0), so the fire is gated the same way. The
	// sub-10 spent arm also ResetTalents in C++ (talent wipe); only the
	// points hook is fired here, the wipe is not modeled. It runs
	// before the login event, matching C++ order (LoadFromDB precedes
	// OnPlayerLogin).
	if s.player.Level >= 10 || len(s.player.Talents) > 0 {
		s.fireTalentPointsChanged(ctx)
	}
	s.debug("world login stage", "stage", "player-login-hooks-start", "guid", guid)
	if firstLogin {
		s.triggerPlayerEvent(ctx, scripting.PlayerEventFirstLogin, s.luaPlayer())
	}
	s.triggerPlayerEvent(ctx, scripting.PlayerEventLogin, s.luaPlayer())
	s.debug("world login stage", "stage", "player-login-hooks-complete", "guid", guid)
	s.server.Features.OnPlayerLogin()
	if s.server.Config.SoloLFGAnnounce {
		message := protocol.BuildSystemChatMessage("This server is running |cff4CFF00Solo Dungeon Finder|r module.")
		if err := s.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), message, true); err != nil {
			return false
		}
	}
	// AutoBalance_PlayerScript::OnLogin (AutoBalance.cpp): announce the
	// module on every login, gated on AutoBalanceAnnounce.enable.
	if s.server.Config.AutoBalance.AnnounceEnable {
		message := protocol.BuildSystemChatMessage("This server is running the |cff4CFF00AutoBalance |rmodule.")
		if err := s.write(uint16(protocol.OpcodeSMSG_MESSAGECHAT), message, true); err != nil {
			return false
		}
	}
	s.debug("player login complete", "account", s.accountName, "guid", s.playerGUID, "map", state.Map, "x", state.X, "y", state.Y, "z", state.Z)
	// Player::LoadFromDB (Player.cpp:17513,18035): the debug-values dump runs
	// at the basic-values load and again after items/auras load.
	s.outDebugValues(&state)
	// AutoBalance_AllMapScript::OnPlayerEnterAll (AutoBalance.cpp): the
	// login lands the player on the map; the matching leave fires in
	// removeSession on disconnect.
	s.server.autoBalancePlayerEnter(s, state.Map, state.InstanceID)
	return true
}

func (s *session) loadRandomBGStatus(ctx context.Context, guid uint64) {
	s.randomBGWinner = false
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	var found int64
	if s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT 1 FROM character_battleground_random WHERE guid = ? LIMIT 1", guid).Scan(&found) == nil {
		s.randomBGWinner = found != 0
	}
}

func (s *session) loadBattlegroundData(ctx context.Context, guid uint64) {
	s.bgData = battlegroundLoginData{}
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, `SELECT instanceId, team, joinX, joinY, joinZ, joinO, joinMapId, taxiStart, taxiEnd, mountSpell
		FROM character_battleground_data WHERE guid = ?`, guid).Scan(&s.bgData.InstanceID, &s.bgData.Team, &s.bgData.JoinX, &s.bgData.JoinY, &s.bgData.JoinZ, &s.bgData.JoinO, &s.bgData.JoinMap, &s.bgData.TaxiStart, &s.bgData.TaxiEnd, &s.bgData.MountSpell); err == nil && s.bgData.JoinMap != 65535 {
		s.bgData.JoinRecorded = true
	}
}

func (s *session) loadInstanceTimeRestrictions(ctx context.Context) {
	s.instanceLockTimes = make(map[uint32]int64)
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT instanceId, releaseTime FROM account_instance_times WHERE accountId = ?", s.accountID)
	if err != nil {
		return
	}
	defer rows.Close()
	now := time.Now().Unix()
	for rows.Next() {
		var instanceID, releaseTime int64
		if rows.Scan(&instanceID, &releaseTime) != nil || instanceID <= 0 || releaseTime <= now {
			continue
		}
		s.instanceLockTimes[uint32(instanceID)] = releaseTime
	}
}

func (s *session) applyZoneState(ctx context.Context, state *playerState, zoneID, areaID uint32, onlyFFA bool) bool {
	if s == nil || state == nil || s.server == nil || s.server.Data == nil {
		return false
	}
	zone, found, err := s.server.Data.Area(zoneID)
	if err != nil || !found {
		return false
	}
	area := zone
	if areaID != 0 {
		if detail, areaFound, areaErr := s.server.Data.Area(areaID); areaErr == nil && areaFound {
			area = detail
		}
	}
	oldFlags, oldPlayerFlags := state.PVPFlags, state.PlayerFlags
	// World::IsPvPRealm (World.cpp:3527): REALM_TYPE_PVP = 1, REALM_TYPE_RPPVP = 8,
	// REALM_TYPE_FFA_PVP = 16 (Realm.h:53-61); 4 is NORMAL2 and 6 is RP, neither PvP.
	pvpRealm := s.server.Config.GameType == 1 || s.server.Config.GameType == 8 || s.server.Config.GameType == 16
	team := teamForRace(state.Race)
	hostile := s.hasPvPForcingQuest(ctx)
	switch zone.FactionGroupMask {
	case 2:
		hostile = hostile || (team != 0 && (pvpRealm || zone.Flags&wotlk.AreaFlagCapital != 0))
	case 4:
		hostile = hostile || (team != 1 && (pvpRealm || zone.Flags&wotlk.AreaFlagCapital != 0))
	case 0:
		inBattleground := false
		if entry, ok, mapErr := s.server.Data.Map(state.Map); mapErr == nil && ok {
			inBattleground = entry.IsBattleground() || entry.IsBattleArena()
		}
		hostile = hostile || pvpRealm || inBattleground || zone.Flags&wotlk.AreaFlagWintergrasp != 0
	}
	// AreaTableEntry::IsSanctuary (DBCStructure.h:198): the sanctuary flag
	// or ContinentID 609 — the UpdateArea PvP byte reads the area form
	// (Player.cpp:7177), while the rest arm below reads the zone form.
	sanctuary := area.Flags&wotlk.AreaFlagSanctuary != 0 || area.ContinentID == 609
	if sanctuary {
		state.PVPFlags |= 0x08
		// Player::UpdateArea (Player.cpp:7177-7183) runs the
		// CombatStopWithPets arm on every area update in sanctuary,
		// gated inside on !duel && HasPvPCombat — no transition gate.
		s.stopPvPCombatForSanctuary(ctx)
	} else {
		state.PVPFlags &^= 0x08
	}
	// Player::UpdatePvPState (Player.cpp:22157): the FFA byte is suppressed in a
	// NoPvP area — area sanctuary (UpdateArea, Player.cpp:7176-7186) or a capital
	// zone (UpdateZone, Player.cpp:7251-7256, unconditional, after UpdateArea) —
	// and for GMs (IsGameMaster = PLAYER_EXTRA_GM_ON, Player.h:959). A capital
	// sets IsInNoPvPArea only, never the 0x08 sanctuary byte above. The realm arm
	// is REALM_TYPE_FFA_PVP = 16 (Realm.h:61); 6 is RP.
	noPvP := sanctuary || zone.Flags&wotlk.AreaFlagCapital != 0
	if !noPvP && state.ExtraFlags&playerExtraGMOn == 0 && (area.Flags&wotlk.AreaFlagArena != 0 || s.server.Config.GameType == 16) {
		state.PVPFlags |= 0x04
	} else {
		state.PVPFlags &^= 0x04
	}
	// Player::UpdatePvPState (Player.cpp:22163-22164, 22171-22172): the FFA
	// byte fans out to controlled units on the transition — whole-byte set
	// on entry, bit-only clear on exit (fanOutFFAFlagToControlledUnits).
	// Npcbots are not in m_Controlled, so they take no part here; their
	// byte syncs whole from UpdatePvPForBots on the next UpdatePvP.
	if oldFlags&0x04 != state.PVPFlags&0x04 && s.server != nil {
		s.fanOutFFAFlagToControlledUnits(state.PVPFlags&0x04 != 0)
	}
	// Player::UpdateArea (Player.cpp:7171): leaving an FFA arena
	// validates attackers and the own target — attackers that were
	// only valid under FFA stop (Unit::ValidateAttackersAndOwnTarget,
	// Unit.cpp:5791).
	if oldFlags&0x04 != 0 && state.PVPFlags&0x04 == 0 {
		s.validateAttackersAndOwnTarget(ctx)
	}
	// Player::UpdateArea calls UpdatePvPState(true) (Player.cpp:7167) — FFA
	// only; the hostile/friendly arms below run only on the full
	// UpdateZone call (Player.cpp:7261). onlyFFA marks the area-only
	// change, so an area change in a friendly zone never arms the
	// toggle-off timer or re-flags the PvP byte.
	if !onlyFFA {
		// No friendly-area clear of the unit PvP byte here: C++ UpdatePvPState
		// (Player.cpp:22153) never clears the flag on zone change — a flagged
		// player keeps it until the 5-minute toggle-off timer fires
		// (Player::UpdatePvPFlag, Player.cpp:20768; the creaturemotion expiry
		// tick), which is what the pvpEnd countdown below models.
		// No IN_PVP re-arm and no GM gate here: UpdatePvPState
		// (Player.cpp:22153-22187) reads neither PLAYER_FLAGS_IN_PVP
		// (InitPvP at load is its only seeder, player_state.go) nor
		// IsGameMaster on the hostile arm — a GM in a hostile area
		// flags like anyone else, and a manual-flag player whose byte
		// expired via UpdatePvPFlag stays unflagged in friendly areas
		// until a hostile area or a fresh toggle re-flags them.
		s.pvpHostile = hostile
		// Player::UpdatePvPState (Player.cpp:22153): hostile areas force PvP on
		// (UpdatePvP(true, true) = SetPvP(true) + EndTimer = 0) when the player is
		// not flagged or a toggle-off timer is running; friendly areas start the
		// toggle-off countdown only for flagged players without the manual IN_PVP
		// flag. PLAYER_FLAGS_PVP_TIMER is a manual-toggle artifact
		// (MiscHandler.cpp:491, Player.cpp:20779) and is never touched here.
		if hostile {
			if state.PVPFlags&0x01 == 0 || !s.pvpEnd.IsZero() {
				s.setPvPFlag(true)
				s.pvpEnd = time.Time{}
			}
		} else if state.PVPFlags&0x01 != 0 && state.PlayerFlags&playerFlagInPVP == 0 && s.pvpEnd.IsZero() {
			s.pvpEnd = time.Now()
		}
	}
	// Player::UpdateZone (Player.cpp:7254): the capital-city rest arm reads
	// zone->IsSanctuary() (AreaTableEntry, DBCStructure.h:198, including
	// the ContinentID == 609 arm), not the area's sanctuary byte — the
	// area value above feeds only the UpdateArea PvP byte.
	zoneSanctuary := zone.Flags&wotlk.AreaFlagSanctuary != 0 || zone.ContinentID == 609
	// Player::UpdateZone (Player.cpp:7251-7256) / UpdateArea
	// (Player.cpp:7187-7191): the rest mask keeps one bit per source.
	// A hostile non-sanctuary capital neither sets nor clears the city
	// bit — a Stormwind→Orgrimmar teleport keeps the resting flag — so
	// the city arm runs only on a full zone update, never on an
	// area-only (onlyFFA) pass, matching UpdateZone vs UpdateArea.
	if !onlyFFA {
		if zone.Flags&wotlk.AreaFlagCapital != 0 {
			if !hostile || zoneSanctuary {
				s.restFlagMask |= restFlagInCity
			}
		} else {
			s.restFlagMask &^= restFlagInCity
		}
	}
	restAreaFlag := wotlk.AreaFlagRestZoneAlliance
	if team != 0 {
		restAreaFlag = wotlk.AreaFlagRestZoneHorde
	}
	if area.Flags&restAreaFlag != 0 {
		s.restFlagMask |= restFlagInFactionArea
	} else {
		s.restFlagMask &^= restFlagInFactionArea
	}
	if s.inTavernResting() {
		s.restFlagMask |= restFlagInTavern
	} else {
		s.restFlagMask &^= restFlagInTavern
	}
	resting := s.restFlagMask != 0
	s.setRestingFlag(state, resting)
	return state.PVPFlags != oldFlags || state.PlayerFlags != oldPlayerFlags
}

// setPvPFlag ports the Unit::SetPvP leg of Player::SetPvP
// (Player.cpp:22189-22194): the player's own PvP byte flips and the
// same state fans out to controlled units (charmed + minions, the
// motionControlledBy enumeration). C++ fans out on every SetPvP call,
// so the fan-out runs even when the player's own bit is already in
// the target state. The player update itself stays with the caller.
func (s *session) setPvPFlag(apply bool) {
	if s == nil || s.player == nil {
		return
	}
	if apply {
		s.player.PVPFlags |= pvpFlagPvP
	} else {
		s.player.PVPFlags &^= pvpFlagPvP
	}
	if s.server != nil {
		s.fanOutPvPFlagToControlledUnits(apply)
		s.updatePvPForBots()
	}
}

// forEachControlledMotion walks the player's m_Controlled set as Go
// models it (motionControlledBy: charmed motions plus Minion-shape
// motions owned by the player, a charmed minion hitting both its
// charmer's and its original owner's set). C++ walks the ControlList
// pointers with no map/instance gate, so every motion map is scanned,
// not just the player's current one. The flat CharmerGUID/OwnerGUID
// graph the creaturemotion fan-outs use also swept in pure TempSummons
// (summon-slot only, never in m_Controlled) and npcbot motions
// (OwnerGUID-stamped but not controlled), and missed a charmed
// minion's original owner. DELTA: a charmed player minion has no
// motion record and is missed, as in motionControlledBy.
func (s *session) forEachControlledMotion(fn func(*creatureMotion)) {
	if s == nil || s.server == nil || s.playerGUID == 0 {
		return
	}
	s.server.motionMu.Lock()
	defer s.server.motionMu.Unlock()
	for _, motions := range s.server.instanceCreatureMotion {
		for _, motion := range motions {
			if motionControlledBy(motion, s.playerGUID) {
				fn(motion)
			}
		}
	}
}

// fanOutPvPFlagToControlledUnits is the controlled-unit leg of
// Player::SetPvP (Player.cpp:22189-22194): each controlled unit takes
// the same PvP state via Unit::SetPvP (Unit.cpp:12254), which
// sets/clears only the PvP bit — FFA/sanctuary bits survive either
// way. The fold into creature update values rides
// applyCreatureMotionToSpawn (PVPFlagsKnown).
func (s *session) fanOutPvPFlagToControlledUnits(apply bool) {
	s.forEachControlledMotion(func(motion *creatureMotion) {
		if apply {
			motion.PVPFlags |= pvpFlagPvP
		} else {
			motion.PVPFlags &^= pvpFlagPvP
		}
		motion.PVPFlagsKnown = true
	})
}

// fanOutFFAFlagToControlledUnits is the controlled-unit leg of the
// FFA arms in Player::UpdatePvPState (Player.cpp:22163-22164,
// 22171-22172): entry overwrites each controlled unit's whole
// bytes2 byte 1 with UNIT_BYTE2_FLAG_FFA_PVP (SetByteValue, wiping
// its PvP bit), exit removes just the FFA bit (RemoveByteFlag).
func (s *session) fanOutFFAFlagToControlledUnits(apply bool) {
	s.forEachControlledMotion(func(motion *creatureMotion) {
		if apply {
			motion.PVPFlags = pvpFlagFFA
		} else {
			motion.PVPFlags &^= pvpFlagFFA
		}
		motion.PVPFlagsKnown = true
	})
}

// clearPvPState ports Player::UpdatePvP(false,false) (Player.cpp:22196-22200):
// the PvP flag clears immediately and the toggle-off countdown
// (pvpInfo.EndTimer, s.pvpEnd) is cancelled. C++ fans the clear out through
// Player::SetPvP to controlled units (setPvPFlag above).
func (s *session) clearPvPState() {
	if s == nil || s.player == nil {
		return
	}
	s.setPvPFlag(false)
	s.pvpEnd = time.Time{}
	s.sendPlayerUpdate()
}

// activeQuestIDs lists the quest log rows that are incomplete or complete but not yet turned in.
func (s *session) activeQuestIDs(ctx context.Context) (questIDs []uint32) {
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT quest FROM character_queststatus WHERE guid = ? AND status IN (?, ?)", s.playerGUID, questStatusComplete, questStatusIncomplete)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var questID uint32
		if rows.Scan(&questID) == nil && questID != 0 {
			questIDs = append(questIDs, questID)
		}
	}
	return questIDs
}

func (s *session) hasPvPForcingQuest(ctx context.Context) bool {
	if s == nil || s.server == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	for _, questID := range s.activeQuestIDs(ctx) {
		var found int64
		if s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM quest_template WHERE ID = ? AND (Flags & 0x00002000) <> 0", questID).Scan(&found) == nil {
			return true
		}
	}
	return false
}

// persistAckPosition writes the ack-completed position triple over the row:
// map, coords, orientation, instance and zone as they stand after the ack
// assigned the destination instance. Player::SaveToDB (Player.cpp:19515-
// 19518) defers saves while a far teleport is pending, so the initiation
// write is skipped for far teleports (commands.go) and the row still
// carries the last good origin row until this ack lands it: a crash
// mid-transfer logs the player back in at the origin, and a crash after
// the ack finds the completed destination. The transport columns ride
// the live state too — a detached transport clears them (a crash after
// the ack must not respawn the player on it at stale offsets), while a
// stay-on-transport teleport keeps the live offsets. Best-effort: a
// failure leaves the old row, no worse than before, and never fails the
// ack. Dungeon destinations re-derive from bind rows and continents are
// zeroed at load, but a battleground/arena login trusts the saved row
// and never repairs player.InstanceID from bgData, so the ack-assigned
// instance must be persisted here.
func (s *session) persistAckPosition() {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.player == nil {
		return
	}
	// Player::SaveToDB (Player.cpp:19573/19698): transguid is the
	// GetTransport low GUID — the MO transport only, never the vehicle
	// base a seated rider's TransportGUID stamp carries
	// (playerTransportGUID, transports.go). No motionMu/sessionsMu is
	// held at either persistAckPosition call site, so the resolver's
	// internal locking is safe here.
	transportLow := s.server.playerTransportGUID(s.player) & 0xFFFFFFFF
	_, _ = s.server.CharactersStore.DB.Exec("UPDATE characters SET map = ?, position_x = ?, position_y = ?, position_z = ?, orientation = ?, instance_id = ?, zone = ?, trans_x = ?, trans_y = ?, trans_z = ?, trans_o = ?, transguid = ? WHERE guid = ?",
		s.player.Map, s.player.X, s.player.Y, s.player.Z, s.player.Orientation, s.player.InstanceID, s.player.Zone, s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO, transportLow, s.playerGUID)
}

func (s *session) completeWorldPort(ctx context.Context) bool {
	if s == nil || s.server == nil || s.player == nil {
		return false
	}
	// Fallback for paths reaching the ack without teleportToOptions: the C++-faithful
	// release already ran at teleport initiation (commands.go, while the player was still
	// on the origin map); in the normal path activeLoot is already nil here and this is
	// a no-op apart from clearing a stuck UNIT_FLAG_LOOTING bit.
	s.releaseActiveLoot()
	originOrientation := s.farTeleportOriginOrientation
	s.worldReady.Store(false)
	s.farTeleportPending = false
	state := *s.player
	// MovementHandler.cpp:91 (HandleMoveWorldportAck): the far-teleport
	// relocation adds the hover offset — GetHoverOffset() (Unit.h:1648)
	// is UNIT_FIELD_HOVERHEIGHT (1.0 for players, Player.cpp:546) while
	// the HOVER flag is set, 0 otherwise. Go writes the field as 1.0
	// (player_state.go) and the flag rides the hover aura (movement.go),
	// so a hovering player relocates 1.0yd above the raw destination;
	// without the bump the player lands sunk into the floor. The
	// initial-login path skips it: C++ never runs the ack handler at
	// login, and the saved Z already carries the SetHover raise
	// (Unit.cpp:13779). The fall baseline follows the relocated Z
	// (MovementHandler.cpp:92, SetFallInformation(0, GetPositionZ())) —
	// teleportToOptions seeds it with the raw destination Z.
	if !s.initialLoginPending && s.hasAuraType(spellAuraHover) {
		state.Z += 1
		s.player.Z = state.Z
		s.lastFallZ, s.lastFallTime = state.Z, 0
	}
	// MovementHandler.cpp:89-115 (HandleMoveWorldportAck): a post-resolve
	// failure homebinds — CannotEnter at ack, or AddPlayerToMap false
	// (ResetMap/SetMap(oldMap), then TeleportTo homebind). The closure
	// below is that arm: every pre-commit failure in this function
	// (before the initial update is written and the player is broadcast)
	// routes through it instead of returning false, which used to leave
	// the client on the loading screen with farTeleportPending already
	// cleared and player.Map already overwritten to the destination.
	// The origin-map restore is part of that arm: C++ restores the
	// origin map (ResetMap/SetMap(oldMap), :103-104) BEFORE the
	// homebind TeleportTo, so the fallback's far branch records the
	// origin — not the failed destination — as its origin and its
	// battleground/arena/pet legs evaluate the map being left. Go
	// overwrote player.Map at initiation, so restore it from the
	// recorded origin here; the fallback teleport then re-records it.
	fallbackHomebind := func() bool {
		if !s.validTrinityMapLocation(state.HomebindMap, state.HomebindX, state.HomebindY, state.HomebindZ, originOrientation) {
			return false
		}
		s.player.Map = s.farTeleportOriginMap
		s.player.InstanceID = s.farTeleportOriginInstanceID
		return s.teleportTo(state.HomebindMap, state.HomebindX, state.HomebindY, state.HomebindZ, originOrientation)
	}
	if !s.validTrinityMapID(state.Map) || (!s.initialLoginPending && !validTrinityMapCoordinates(state.X, state.Y, state.Z, state.Orientation)) {
		// MovementHandler.cpp:57-62: invalid destination coords log the
		// player out (LogoutPlayer(false)). At login the caller logs out
		// on a false return (login_replay.go), so skip the double logout
		// there.
		if !s.initialLoginPending {
			s.logout()
		}
		return false
	}
	mapEntry, found, err := s.server.Data.Map(state.Map)
	if err != nil || !found {
		return fallbackHomebind()
	}
	selection, canCreate, err := s.resolveWorldportInstance(ctx, state, mapEntry)
	if err != nil || !canCreate {
		return fallbackHomebind()
	}
	// MovementHandler.cpp:89-100 (HandleMoveWorldportAck): CannotEnter
	// is re-checked at ack ("conditions may change while the player is
	// in transit, for example the map may get full") — the initiation
	// check (canStartMapTeleport, commands.go) is not enough. A deny
	// homebinds, like every other pre-commit failure above.
	if check := s.playerCannotEnterMap(ctx, state.Map); check.Reason != mapEntryAllowed {
		return fallbackHomebind()
	}
	instanceCommitted := false
	if selection.Reserved {
		defer func() {
			if !instanceCommitted {
				s.server.releaseWorldportInstanceID(selection.InstanceID)
			}
		}()
	}
	state.InstanceID = selection.InstanceID
	if !s.worldportInstanceHasRoom(selection, mapEntry) {
		return fallbackHomebind()
	}
	if !s.initialLoginPending && !s.isMapAdmissionGM() && mapEntry.IsRaid() && (s.server.instanceEncounterInProgress(state.Map, selection.InstanceID) || s.instanceEncounterHooked(ctx, state.Map, selection.InstanceID)) {
		return fallbackHomebind()
	}
	admissionReserved := mapEntry.IsDungeon() && !s.isMapAdmissionGM()
	admissionCommitted := false
	if admissionReserved {
		defer func() {
			if !admissionCommitted {
				s.server.releaseWorldportAdmission(instanceAdmissionKey{MapID: mapEntry.ID, InstanceID: selection.InstanceID})
			}
		}()
	}
	s.player.InstanceID = selection.InstanceID
	if err := s.sendInitialPacketsBeforeAddToMap(ctx, state); err != nil {
		return fallbackHomebind()
	}
	attachedTransport, err := s.server.buildAttachedTransportUpdate(ctx, state)
	if err != nil {
		return fallbackHomebind()
	}
	attachedPassengers, err := s.server.buildAttachedTransportPassengerUpdates(ctx, state, s)
	if err != nil {
		return fallbackHomebind()
	}
	attachedPlayers, attachedPlayerGUIDs, err := s.server.buildAttachedTransportPlayerUpdates(state, s.playerGUID, s)
	if err != nil {
		return fallbackHomebind()
	}
	playerUpdate, err := s.server.buildPlayerUpdate(state)
	if err != nil || playerUpdate == nil {
		return fallbackHomebind()
	}
	s.captureUpdatePackets = true
	s.capturedUpdatePackets = nil
	if err := s.sendInventoryItemsBeforeMap(ctx); err != nil {
		s.captureUpdatePackets = false
		s.capturedUpdatePackets = nil
		return fallbackHomebind()
	}
	inventoryPackets := s.capturedUpdatePackets
	s.captureUpdatePackets = false
	s.capturedUpdatePackets = nil
	initialPackets := make([]*protocol.Packet, 0, len(inventoryPackets)+3)
	if attachedTransport != nil {
		initialPackets = append(initialPackets, attachedTransport)
	}
	initialPackets = append(initialPackets, inventoryPackets...)
	initialPackets = append(initialPackets, playerUpdate)
	if attachedPassengers != nil {
		initialPackets = append(initialPackets, attachedPassengers)
	}
	if attachedPlayers != nil {
		initialPackets = append(initialPackets, attachedPlayers)
	}
	initialUpdate, err := protocol.MergeUpdatePackets(s.compressionLevel(), initialPackets...)
	if err != nil || initialUpdate == nil {
		return fallbackHomebind()
	}
	if selection.CreateSave || selection.BindPlayer || selection.BindGroup || selection.UnbindPlayerInstanceID != 0 {
		if err := s.persistWorldportInstance(ctx, selection); err != nil {
			return fallbackHomebind()
		}
		instanceCommitted = true
		if selection.Reserved {
			s.server.releaseWorldportInstanceID(selection.InstanceID)
		}
	}
	if mapEntry.IsDungeon() && !selection.CreateSave {
		if err := s.ensureWorldportInstanceSave(ctx, selection, mapEntry); err != nil {
			return fallbackHomebind()
		}
	}
	// TransportMgr::CreateInstanceTransports (TransportMgr.cpp:459-469):
	// the gunship entries (icecrown_citadel.h:365-374,
	// halls_of_reflection.h:109-110) have no `transports`-table row, so
	// instance entry is their only creation moment — before the
	// entering player streams the map below.
	if mapEntry.Instanceable() && selection.InstanceID != 0 {
		s.server.createInstanceTransports(ctx, state.Map, selection.InstanceID)
	}
	if err := s.write(initialUpdate.Opcode, initialUpdate.Payload.Bytes(), true); err != nil {
		return fallbackHomebind()
	}
	// MovementHandler.cpp:120-143 (HandleMoveWorldportAck): a player in
	// a battleground who lands on a non-BG/arena map leaves the
	// battleground state behind (SetBattlegroundId(0, NONE) +
	// SetBGTeam(0)). The join side runs at port-accept
	// (battleground.go); the clear side was missing here, so a plain
	// far teleport out of a BG map (GM .teleport, summon) left stale
	// bgData gating corpse lootability and BG-only spell checks. The
	// initial-login path never runs the C++ ack handler, so it is
	// excluded like the map-leave event above.
	if !s.initialLoginPending && s.bgData.InstanceID != 0 && !teleIsBattlegroundOrArena(mapEntry) {
		s.bgData.InstanceID = 0
		s.bgData.TypeID = 0
		s.bgData.Team = 0
		// SetBGTeam(0) also writes the PLAYER_BYTES_3 arena-faction
		// byte: team 0 == ALLIANCE, so the byte is 1
		// (Player.cpp:22458-22461).
		s.player.ArenaFaction = 1
	}
	// MovementHandler.cpp:117-126 (HandleMoveWorldportAck): a player in a
	// battleground who lands on a BG/arena map rejoins the battleground —
	// but only if invited to that instance (a GM-command entrant holds
	// the id without an invite and is NOT added: "at relogin/tele player
	// not invited; only add to bg group and object, if the player was
	// invited"). The login path never runs the ack handler, so it is
	// excluded like the clear leg above. The arena arm re-admits to the
	// live roster (freshPort=false: no power reset on a re-add); the
	// non-arena arm re-joins the BG raid. A roster-less arena landing
	// (no live match) adds nothing, matching C++'s GetBattleground()
	// null arm.
	if !s.initialLoginPending && s.bgData.InstanceID != 0 && teleIsBattlegroundOrArena(mapEntry) && s.isInvitedForBattlegroundInstance(s.bgData.InstanceID) {
		if arena := s.server.findArenaStateForPlayer(s.playerGUID); arena != nil {
			arena.mu.RLock()
			team, inRoster := arena.PlayerTeams[s.playerGUID]
			arena.mu.RUnlock()
			if inRoster {
				s.server.addPlayerToArena(s, team, arena, false)
			}
		} else {
			s.server.addOrSetPlayerToCorrectBGGroup(s)
		}
	}
	// BattlegroundMap::AddPlayerToMap (Map.cpp:4347-4358) resets
	// m_InstanceValid unconditionally before Map::AddPlayerToMap:
	// battleground maps do not homebind. The ack tail's
	// instance_template-gated reset below cannot cover a BG map
	// carrying a custom template row or nil stores.
	if teleIsBattlegroundOrArena(mapEntry) {
		s.instanceValid = true
	}
	s.markVisiblePlayers(attachedPlayerGUIDs)
	s.server.broadcastPlayerCreate(state, s)
	if mapTransports, err := s.server.buildMapTransportUpdates(state, state.TransportGUID); err != nil {
		return false
	} else if mapTransports != nil {
		if err := s.write(mapTransports.Opcode, mapTransports.Payload.Bytes(), true); err != nil {
			return false
		}
	}
	s.commitWorldportAdmission(selection, admissionReserved)
	admissionCommitted = true
	// InstanceMap::AddPlayerToMap (Map.cpp:3883-3885) records the
	// hourly-limit enter time inside the add, before Map::
	// AddPlayerToMap — so it lands even when the ack tail below is
	// skipped (in-flight early return) or fails after commit. The
	// login route records at its own add point (characters.go login
	// leg); ResolveAccountInstanceEnterTime keeps the first stamp.
	s.recordInstanceEnterTime(ctx, time.Now())
	s.sendWorldportGroupLockWarning(ctx, selection)
	nearbyPlayers, _, nearbyPlayerGUIDs := s.server.buildNearbyPlayerUpdatesWithCreated(s)
	nearbyCreatures, _, creatureErr := s.server.buildNearbyCreatureUpdates(ctx, state, s.currentPlayerPhaseMask(), s)
	if creatureErr != nil {
		return false
	}
	nearbyGameObjects, _, gameObjectErr := s.server.buildNearbyGameObjectUpdates(ctx, state, false, s)
	if gameObjectErr != nil {
		return false
	}
	nearbyCorpses, _, corpseErr := s.server.buildNearbyCorpseUpdates(ctx, state, s.currentPlayerPhaseMask())
	if corpseErr != nil {
		return false
	}
	if nearby, err := protocol.MergeUpdatePackets(s.compressionLevel(), nearbyPlayers, nearbyCreatures, nearbyGameObjects, nearbyCorpses); err != nil {
		return false
	} else if nearby != nil {
		if err := s.write(nearby.Opcode, nearby.Payload.Bytes(), true); err != nil {
			return false
		}
	}
	s.sendVisiblePlayerAuras(nearbyPlayerGUIDs)
	s.sendVisibleCreatureAuras(state)
	// OnPlayerLeaveMap fired at far-teleport initiation
	// (removePlayerFromMapNotify, Map.cpp:1011), before the destination
	// entry below.
	// Map::AddPlayerToMap converts the player's corpse to bones on
	// every alive entry, before the enter hook (Map.cpp:613-616);
	// the login route arms it via loadedCorpseBones, but a player who
	// resurrected away from their corpse and teleports back alive
	// kept the reclaimable corpse. spawnLoadedCorpseBones is already
	// scoped to this map+instance and no-ops on a miss.
	if !s.isDeadOrGhost() {
		s.spawnLoadedCorpseBones(ctx)
	}
	s.triggerPlayerEvent(ctx, scripting.PlayerEventMapChange, s.luaPlayer())
	s.triggerMapEntryEvent(ctx)
	s.fireInstanceLoad(ctx)
	s.fireInstancePlayerEnter(ctx)
	s.streamDynamicSpellObjects()
	// MovementHandler.cpp:127-143 (HandleMoveWorldportAck): a fast teleport
	// while in flight re-initializes the flight movement generator and
	// returns early — the revive, corpse-resurrect, instance, mount, zone,
	// honorless, and pet legs below are all skipped. Entering a battleground
	// instead ends the flight (FinishTaxiFlight) and continues the leg set.
	if s.isInFlight() {
		if !teleIsBattlegroundOrArena(mapEntry) {
			s.farTeleportPending = false
			s.initialLoginPending = false
			s.server.autoBalanceTransferInstance(s, s.farTeleportOriginMap, s.farTeleportOriginInstanceID, s.player.Map, s.player.InstanceID)
			s.farTeleportOriginMap, s.farTeleportOriginInstanceID = 0, 0
			s.persistAckPosition()
			if f := s.currentTaxiFlight(); f != nil {
				s.launchTaxiFlight(ctx, f, time.Now())
			}
			return true
		}
		s.finishTaxiFlight()
	}
	// MovementHandler.cpp:145-146 (HandleMoveWorldportAck): a dead player
	// whose teleport carried TELE_REVIVE_AT_TELEPORT is resurrected at half
	// health after the map switch, at ack time.
	if s.teleportReviveAtAck {
		s.teleportReviveAtAck = false
		if s.isDeadOrGhost() {
			s.resurrectPlayer(ctx, 0.5)
		}
	}
	// WorldSession::HandleMoveWorldportAck corpse/instance legs
	// (MovementHandler.cpp:149-179): a ghost re-entering the dungeon where
	// their corpse lies is resurrected at half health with the corpse
	// converted to bones. The corpse-row read mirrors the area-trigger
	// failure arm in sendAreaTriggerEntryFailure (map_admission.go), which
	// covers MiscHandler.cpp:771-777; this arm covers the successful
	// far-teleport completion, which Go previously skipped entirely.
	if mapEntry.IsDungeon() && s.isDeadOrGhost() && s.server != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var corpseMap int64
		if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT mapId FROM corpse WHERE guid = ?", s.playerGUID).Scan(&corpseMap); err == nil && uint32(corpseMap) == state.Map {
			s.resurrectPlayer(ctx, 0.5)
			s.spawnCorpseBones(ctx)
		}
	}
	// MovementHandler.cpp:160-179 (HandleMoveWorldportAck): with an
	// instance_template row for the destination (mInstance), warn about the
	// scheduled reset via SMSG_RAID_INSTANCE_MESSAGE / RAID_INSTANCE_WELCOME
	// when the MapDifficulty reset window is set (the DBC RaidDuration field
	// feeds C++ MapDifficulty::resetTime, DBCStores.cpp:443) and a global
	// reset time exists (the instance_reset table is the
	// InstanceSaveManager::GetResetTimeFor analog, CHAR_INS_GLOBAL_INSTANCE_RESETTIME).
	// Instance validity is then recomputed per the C++ arm below; the
	// homebind timer in homebind.go acts on it.
	if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil && s.server.CharactersStore != nil && s.server.CharactersStore.DB != nil {
		var instanceRow int64
		hasInstanceTemplate := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM instance_template WHERE map = ?", state.Map).Scan(&instanceRow) == nil
		// MovementHandler.cpp:67-68 (HandleMoveWorldportAck): the reset
		// fires at ack time — a player whose instance validity lapsed
		// regains it when the destination carries no instance_template
		// row — not on the next movement packet.
		if !s.instanceValid && !hasInstanceTemplate {
			s.instanceValid = true
		}
		if hasInstanceTemplate {
			diff := uint32(s.player.DungeonDifficulty)
			if mapEntry.IsRaid() {
				diff = uint32(s.player.RaidDifficulty)
			}
			if mapDiff, found, derr := s.server.Data.MapDifficulty(state.Map, diff); derr == nil && found && mapDiff.RaidDuration != 0 {
				var resetTime int64
				if rerr := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT resettime FROM instance_reset WHERE mapid = ? AND difficulty = ?", state.Map, diff).Scan(&resetTime); rerr == nil && resetTime > 0 {
					if now := time.Now().Unix(); resetTime > now {
						buf := protocol.NewBuffer(18)
						buf.WriteU32(4) // RAID_INSTANCE_WELCOME (Player.h:636)
						buf.WriteU32(state.Map)
						buf.WriteU32(diff)
						buf.WriteU32(uint32(resetTime - now))
						buf.WriteU8(0) // is locked
						buf.WriteU8(0) // is extended
						_ = s.write(uint16(protocol.OpcodeSMSG_RAID_INSTANCE_MESSAGE), buf.Bytes(), true)
					}
				}
			}
			if g := s.server.getGroup(s.groupID); !s.checkInstanceValidity(ctx, g) {
				s.instanceValid = false
			}
		}
	}
	// WorldSession::HandleMoveWorldportAck mount-allow leg (MovementHandler.cpp):
	// allowMount = !IsDungeon() || IsBattlegroundOrArena(), overridden by the
	// instance_template.allowMount row when present; a worldport into a
	// disallowing dungeon strips SPELL_AURA_MOUNTED. Same computation as
	// checkMountedCast (spells.go); removeAura drives the wasMounted dismount
	// broadcast (the C++ Dismount tail). No mount leg exists in the near
	// teleport ack (same map, mountability cannot change).
	allowMount := true
	if entry, found, err := s.server.Data.Map(s.player.Map); err == nil && found {
		allowMount = !entry.IsDungeon() || teleIsBattlegroundOrArena(entry)
	}
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var dbAllow int64
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT allowMount FROM instance_template WHERE map = ?", s.player.Map).Scan(&dbAllow); err == nil {
			allowMount = dbAllow != 0
		}
	}
	if !allowMount {
		for _, aura := range s.loadedAuras() {
			if aura != nil && s.server.auraHasEffectType(aura, spellAuraMounted) {
				s.removeAura(aura.SpellID)
			}
		}
	}
	s.updateZoneAndArea(ctx, true)
	// MovementHandler.cpp:186-196 (HandleMoveWorldPortAck): a far teleport
	// into a hostile zone earns Honorless Target (2479, triggered) — unlike
	// the near-teleport arm there is no zone-change gate here, only
	// hostility. A far teleport into a friendly zone clears PvP immediately
	// and cancels the toggle-off countdown (Player::UpdatePvP(false,false),
	// Player.cpp:22196-22200); without this arm the countdown applyZoneState
	// just started keeps the player PvP-flagged ~5 minutes longer than C++.
	if s.pvpHostile {
		s.castSpellDirect(ctx, 2479, s.playerGUID)
	} else if s.player.PVPFlags&0x01 != 0 && s.player.PlayerFlags&playerFlagInPVP == 0 {
		s.clearPvPState()
	}
	s.resetTimeSync()
	if err := s.write(uint16(protocol.OpcodeSMSG_TIME_SYNC_REQ), buildTimeSyncRequest(0), true); err != nil {
		return false
	}
	s.recordTimeSyncSent(0)
	s.timeSyncNextCounter = 1
	s.timeSyncDue = time.Now().Add(5 * time.Second)
	if err := s.sendLoginEffect(); err != nil {
		return false
	}
	if err := s.sendLoginMovementDirectStates(); err != nil {
		return false
	}
	if err := s.sendLoginFlightState(); err != nil {
		return false
	}
	if err := s.sendLoginMovementStunAndCompoundStates(); err != nil {
		return false
	}
	s.sendLoadedAuras()
	s.sendLoginCharmControl()
	s.sendPlayerCollisionHeight()
	if err := s.sendInventoryDurations(ctx); err != nil {
		return false
	}
	s.questStatusSent = true
	if !s.sendQuestgiverStatusMultiple(ctx) || !s.sendTaxiNodeStatusMultiple(ctx) {
		return false
	}
	if err := s.sendLoginRaidDifficulty(ctx, *s.player); err != nil {
		return false
	}
	if err := s.sendSharedQuestDetails(ctx); err != nil {
		return false
	}
	s.resummonTemporaryPet(ctx)
	// MovementHandler.cpp:205 (HandleMoveWorldportAck): the delayed
	// operations fire at the end of the ack, after the pet resummon.
	s.processDelayedOperations(ctx)
	s.lastStreamX, s.lastStreamY, s.lastStreamZ = s.player.X, s.player.Y, s.player.Z
	s.farTeleportPending = false
	s.initialLoginPending = false
	// AutoBalance_AllMapScript::OnPlayerEnterAll/OnPlayerLeaveAll
	// (AutoBalance.cpp): the completed far teleport leaves the origin
	// instance and enters the new one.
	s.server.autoBalanceTransferInstance(s, s.farTeleportOriginMap, s.farTeleportOriginInstanceID, s.player.Map, s.player.InstanceID)
	s.farTeleportOriginMap, s.farTeleportOriginInstanceID = 0, 0
	s.lfgOnMapChanged(ctx, true)
	s.persistAckPosition()
	return true
}

// processDelayedOperations mirrors Player::ProcessDelayedOperations
// (Player.cpp:1907-1945) as it runs at the end of both teleport acks
// (MovementHandler.cpp:205 far, :255 near), after the pet resummon.
// The resurrect and save arms have no Go model —
// ResurrectUsingRequestData is sync in Go (death.go), and a save
// deferred across the transfer is a documented no-replay
// (savePlayerState) — so only the deserter and the three battleground
// restores are ported. C++ clears m_DelayedOperations at the end
// (Player.cpp:1944); Go clears pendingBGDelayedOps up front instead —
// equivalent, since no restore arm re-arms it, so a restore is never
// fired twice.
func (s *session) processDelayedOperations(ctx context.Context) {
	if s == nil || s.player == nil {
		return
	}
	// DELAYED_SPELL_CAST_DESERTER (Player.cpp:1918): a genuinely far Go
	// entry-teleport BG leave defers the deserter spell cast until the
	// teleport completes; Go arms pendingDeserterCast in
	// handleLeaveBattlefield. It fires here, at the ack tail, not at the
	// head of completeWorldPort: C++ skips the whole tail on the
	// in-flight early return (MovementHandler.cpp:127-143), and a failed
	// ack leaves the op pending for the fallback teleport's ack.
	if s.pendingDeserterCast {
		s.pendingDeserterCast = false
		s.castSpellDirect(ctx, deserterSpellBG, s.playerGUID)
	}
	if !s.pendingBGDelayedOps {
		return
	}
	s.pendingBGDelayedOps = false
	// DELAYED_BG_MOUNT_RESTORE (Player.cpp:1921-1927): re-cast the mount
	// spell captured at the entry point (setBattlegroundEntryPoint) and
	// clear it; the leave path stripped the aura (Battleground.cpp:830),
	// so the cast lands on a clean state. A zero mount spell (entered
	// the BG unmounted) casts nothing.
	if s.bgData.MountSpell != 0 {
		mountSpell := s.bgData.MountSpell
		s.bgData.MountSpell = 0
		s.castSpellDirect(ctx, mountSpell, s.playerGUID)
	}
	// DELAYED_BG_TAXI_RESTORE (Player.cpp:1930-1938): rebuild the taxi
	// from the saved source/destination nodes and resume the flight.
	// The faction rides the saved TaxiFaction so the resumed legs keep
	// the original flight-master reputation discount.
	if s.bgData.TaxiStart != 0 && s.bgData.TaxiEnd != 0 {
		start, end, faction := s.bgData.TaxiStart, s.bgData.TaxiEnd, s.bgData.TaxiFaction
		s.bgData.TaxiStart, s.bgData.TaxiEnd, s.bgData.TaxiFaction = 0, 0, 0
		s.player.TaxiPath = formatTaxiPath(faction, []uint32{start, end})
		if !s.continueTaxiFlight() {
			s.player.TaxiPath = ""
		}
	}
	// DELAYED_BG_GROUP_RESTORE (Player.cpp:1942-1944): refresh the
	// leaver's own group list. Group::SendUpdateToPlayer
	// (Group.cpp:1737) early-returns without a MemberSlot, so a player
	// who left the group while away gets no packet; the counter
	// increments per send like broadcastGroupList.
	if s.groupID != 0 && s.server != nil {
		if g := s.server.findGroupByID(s.groupID); g != nil {
			member := false
			for _, m := range g.Members {
				if m.GUID == s.playerGUID {
					member = true
					break
				}
			}
			if member {
				counter := atomic.AddUint32(&g.counter, 1) - 1
				pkt := buildGroupList(s.server, g, s.playerGUID, counter)
				_ = s.write(uint16(protocol.OpcodeSMSG_GROUP_LIST), pkt, true)
			}
		}
	}
}

func (s *session) sendSharedQuestDetails(ctx context.Context) error {
	// Player::SendInitialPacketsAfterAddToMap (Player.cpp:23045-23050)
	// gates the share leg on GetPlayerSharingQuest(), the sender GUID —
	// not the quest id. The two are set/cleared together, so this only
	// bites when the sender was cleared with the id still set.
	if s == nil || s.sharingQuestID == 0 || s.sharingQuestSender == 0 {
		return nil
	}
	quest, err := s.loadQuestDetailData(ctx, s.sharingQuestID)
	if errors.Is(err, sql.ErrNoRows) {
		s.sharingQuestID, s.sharingQuestSender = 0, 0
		return nil
	}
	if err != nil {
		return err
	}
	return s.write(uint16(protocol.OpcodeSMSG_QUEST_GIVER_QUEST_DETAILS), buildQuestGiverDetails(quest, s.playerGUID, s.sharingQuestSender, true), true)
}

func (s *session) sendInitialPacketsBeforeAddToMap(ctx context.Context, state playerState) error {
	if err := s.sendContactList(ctx, uint32(socialFlagFriend|socialFlagIgnored|socialFlagMuted)); err != nil {
		return err
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_BIND_POINT_UPDATE), buildBindPointUpdate(&state), true); err != nil {
		return err
	}
	if err := s.sendTalentsInfo(false); err != nil {
		return err
	}
	instanceDifficulty, dynamicDifficulty := s.loginInstanceDifficulty(ctx, state)
	if err := s.write(uint16(protocol.OpcodeSMSG_INSTANCE_DIFFICULTY), buildInstanceDifficultyForMap(instanceDifficulty, dynamicDifficulty), true); err != nil {
		return err
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_INITIAL_SPELLS), buildInitialSpells(state), true); err != nil {
		return err
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_SEND_UNLEARN_SPELLS), s.buildUnlearnSpells(ctx, state), true); err != nil {
		return err
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_ACTION_BUTTONS), buildActionButtons(state.Actions), true); err != nil {
		return err
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_INITIALIZE_FACTIONS), buildInitialReputations(state), true); err != nil {
		return err
	}
	// Player::LoadFromDB (Player.cpp:18097) re-derives state-based criteria
	// at login (CheckAllAchievementCriteria) before the initial
	// achievement dump below, so the client sees the re-filled state.
	s.checkAllAchievementCriteria(ctx)
	s.sendAllAchievementData()
	s.debug("world login stage", "stage", "equipment-set-list-start", "guid", s.playerGUID)
	s.sendEquipmentSetList(ctx)
	s.debug("world login stage", "stage", "equipment-set-list-complete", "guid", s.playerGUID)
	if err := s.write(uint16(protocol.OpcodeSMSG_LOGIN_SET_TIME_SPEED), buildLoginSetTimeSpeed(time.Now()), true); err != nil {
		return err
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_SET_FORCED_REACTIONS), s.buildForcedReactions(s.loadedAuras()), true); err != nil {
		return err
	}
	return s.sendResyncRunes()
}

func (s *session) sendLoginMovementDirectStates() error {
	if s == nil || s.player == nil {
		return nil
	}
	const (
		auraWaterWalk   uint32 = 104
		auraFeatherFall uint32 = 105
		auraHover       uint32 = 106
	)
	auras := s.loadedAuras()
	for _, auraType := range []uint32{auraWaterWalk, auraFeatherFall, auraHover} {
		var opcode protocol.Opcode
		var broadcastOpcode protocol.Opcode
		var movementFlags uint32
		switch auraType {
		case auraFeatherFall:
			opcode = protocol.OpcodeSMSG_MOVE_FEATHER_FALL
			broadcastOpcode = protocol.OpcodeMSG_MOVE_FEATHER_FALL
			movementFlags = 0x20000000
		case auraWaterWalk:
			opcode = protocol.OpcodeSMSG_MOVE_WATER_WALK
			broadcastOpcode = protocol.OpcodeMSG_MOVE_WATER_WALK
			movementFlags = 0x10000000
		case auraHover:
			opcode = protocol.OpcodeSMSG_MOVE_SET_HOVER
			broadcastOpcode = protocol.OpcodeMSG_MOVE_HOVER
			movementFlags = 0x40000000
		}
		for _, aura := range auras {
			if !s.loginAuraHasEffectType(aura, auraType) {
				continue
			}
			// The login-time aura re-apply is the C++ aura-apply leg
			// (SpellAuraEffects.cpp:2649-2705): the movement slots are
			// the Unit:: no-change gates, so a later script set sees
			// the aura-driven state instead of re-sending; the hover
			// fold runs before the broadcast so it banks the folded Z
			// (Unit.cpp:13790-13791).
			switch auraType {
			case auraWaterWalk:
				s.player.WaterWalking = true
			case auraFeatherFall:
				s.player.FeatherFalling = true
			case auraHover:
				s.player.Hovering = true
				s.playerHoverHeightFold(true)
			}
			packet := protocol.NewBuffer(packedGUIDSize(s.playerGUID) + 4)
			packet.WritePackedGUID(s.playerGUID)
			packet.WriteU32(0)
			if err := s.write(uint16(opcode), packet.Bytes(), true); err != nil {
				return err
			}
			s.broadcastLoginMovementState(broadcastOpcode, movementFlags)
			break
		}
	}
	return nil
}

func (s *session) loginAuraHasEffectType(aura *activeAura, auraType uint32) bool {
	if aura == nil {
		return false
	}
	if aura.AuraType == auraType {
		return true
	}
	if s == nil || s.server == nil || s.server.Data == nil || aura.EffectMask == 0 {
		return false
	}
	spell, found, err := s.server.Data.Spell(aura.SpellID)
	if err != nil || !found {
		return false
	}
	for index, effect := range spell.Effects {
		if aura.EffectMask&(1<<uint(index)) != 0 && effect.Effect != 0 && effect.Aura == auraType {
			return true
		}
	}
	return false
}

func (s *session) sendLoginCharmControl() {
	if s == nil || s.player == nil || !s.hasAuraType(spellAuraCharm) {
		return
	}
	s.sendClientControl(s.playerGUID, false)
}

func (s *session) sendLoginMovementStunAndCompoundStates() error {
	if s == nil || s.player == nil {
		return nil
	}
	const (
		auraRoot  uint32 = 26
		auraStun  uint32 = 12
		auraWater uint32 = 104
		auraFall  uint32 = 105
		auraHover uint32 = 106
	)
	auras := s.loadedAuras()
	rooted, stunned := false, false
	for _, aura := range auras {
		if aura == nil {
			continue
		}
		rooted = rooted || s.loginAuraHasEffectType(aura, auraRoot)
		stunned = stunned || s.loginAuraHasEffectType(aura, auraStun)
	}
	if stunned {
		packet := protocol.NewBuffer(packedGUIDSize(s.playerGUID) + 4)
		packet.WritePackedGUID(s.playerGUID)
		packet.WriteU32(0)
		if err := s.write(uint16(protocol.OpcodeSMSG_FORCE_MOVE_ROOT), packet.Bytes(), true); err != nil {
			return err
		}
	}
	state := protocol.NewBuffer(64)
	if rooted {
		state.WriteU8(uint8(2 + packedGUIDSize(s.playerGUID) + 4))
		state.WriteU16(uint16(protocol.OpcodeSMSG_FORCE_MOVE_ROOT))
		state.WritePackedGUID(s.playerGUID)
		state.WriteU32(0)
	}
	for _, auraType := range []uint32{auraFall, auraWater, auraHover} {
		var opcode protocol.Opcode
		switch auraType {
		case auraFall:
			opcode = protocol.OpcodeSMSG_MOVE_FEATHER_FALL
		case auraWater:
			opcode = protocol.OpcodeSMSG_MOVE_WATER_WALK
		case auraHover:
			opcode = protocol.OpcodeSMSG_MOVE_SET_HOVER
		}
		for _, aura := range auras {
			if !s.loginAuraHasEffectType(aura, auraType) {
				continue
			}
			state.WriteU8(uint8(2 + packedGUIDSize(s.playerGUID) + 4))
			state.WriteU16(uint16(opcode))
			state.WritePackedGUID(s.playerGUID)
			state.WriteU32(0)
			break
		}
	}
	if state.Len() == 0 {
		return nil
	}
	packet := protocol.NewBuffer(state.Len() + 4)
	packet.WriteU32(uint32(state.Len()))
	packet.Write(state.Bytes())
	return s.write(uint16(protocol.OpcodeSMSG_MULTIPLE_MOVES), packet.Bytes(), true)
}

func (s *session) sendLoginFlightState() error {
	if s == nil || s.player == nil {
		return nil
	}
	// Seed the runtime flight state so a later fly-aura removal
	// transitions true→false and starts the MoveFall leg.
	s.runtimeCanFly = s.hasActiveFlightCapability()
	if !s.runtimeCanFly {
		return nil
	}
	packet := protocol.NewBuffer(packedGUIDSize(s.playerGUID) + 4)
	packet.WritePackedGUID(s.playerGUID)
	packet.WriteU32(0)
	if err := s.write(uint16(protocol.OpcodeSMSG_MOVE_SET_CAN_FLY), packet.Bytes(), true); err != nil {
		return err
	}
	s.broadcastLoginMovementState(protocol.OpcodeMSG_MOVE_UPDATE_CAN_FLY, 0x01000000)
	s.sendRuntimeMovementSpeed(protocol.OpcodeSMSG_FORCE_FLIGHT_SPEED_CHANGE, protocol.OpcodeMSG_MOVE_SET_FLIGHT_SPEED, s.mountedFlightSpeed(), false)
	return nil
}

func (s *session) broadcastLoginMovementState(opcode protocol.Opcode, movementFlags uint32) {
	if s == nil || s.server == nil || s.player == nil || opcode == 0 {
		return
	}
	info := s.movementInfoForCreate(*s.player)
	var stateFlag uint32
	switch opcode {
	case protocol.OpcodeMSG_MOVE_WATER_WALK:
		stateFlag = 0x10000000
	case protocol.OpcodeMSG_MOVE_FEATHER_FALL:
		stateFlag = 0x20000000
	case protocol.OpcodeMSG_MOVE_HOVER:
		stateFlag = 0x40000000
	case protocol.OpcodeMSG_MOVE_UPDATE_CAN_FLY:
		stateFlag = 0x01000000
	}
	if stateFlag == 0 {
		info.Flags = movementFlags
	} else {
		info.Flags = info.Flags&^stateFlag | movementFlags&stateFlag
	}
	if opcode == protocol.OpcodeMSG_MOVE_UPDATE_CAN_FLY && movementFlags&0x01000000 != 0 {
		// Unit::SetCanFly(true) clears FALLING (Unit.cpp:13748).
		info.Flags &^= movementFalling
	}
	if s.player.TransportGUID != 0 {
		info.Flags |= movementOnTransport
	}
	info.Time = gameTimeMS()
	s.setLastMovementInfo(info)
	packet := protocol.NewBuffer(112)
	writeMovementInfo(packet, info)
	s.server.broadcastToVisibleSetFromSession(s, uint16(opcode), packet.Bytes())
}

// broadcastMovementStatePacketOnly is the packetOnly broadcast leg
// (Player::SetCanFly(true, true), Player.cpp:26862-26867, from
// KnockbackFrom Unit.cpp:12542): MSG_MOVE_UPDATE_CAN_FLY carrying the
// untouched movement word — CAN_FLY is not forced in, FALLING is not
// cleared, and the word is not banked.
func (s *session) broadcastMovementStatePacketOnly(opcode protocol.Opcode) {
	if s == nil || s.server == nil || s.player == nil || opcode == 0 {
		return
	}
	info := s.movementInfoForCreate(*s.player)
	info.Time = gameTimeMS()
	packet := protocol.NewBuffer(112)
	writeMovementInfo(packet, info)
	s.server.broadcastToVisibleSetFromSession(s, uint16(opcode), packet.Bytes())
}

func packedGUIDSize(guid uint64) int {
	size := 1
	for index := 0; index < 8; index++ {
		if byte(guid>>(8*index)) != 0 {
			size++
		}
	}
	return size
}

func (s *session) sendLoginEffect() error {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return nil
	}
	spell, found, err := s.server.Data.Spell(836)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	target := protocol.SpellTargetData{Flags: protocol.SpellTargetFlagUnit, UnitGUID: s.playerGUID}
	target = finalizeSessionSrcTarget(spell, spellGoPacketTarget(spell, target), false, s.player.X, s.player.Y, s.player.Z)
	castFlags := spellCastFlagGo | spellCastFlagPending | protocol.SpellCastFlagPowerLeftSelf
	if spell.StartRecoveryTime == 0 {
		castFlags |= protocol.SpellCastFlagNoGCD
	}
	if spell.PowerType == 0xFFFFFFFE {
		castFlags &^= protocol.SpellCastFlagPowerLeftSelf
	}
	castTime := gameTimeMS()
	var power uint32
	var remainingPower *uint32
	if castFlags&protocol.SpellCastFlagPowerLeftSelf != 0 {
		if spell.PowerType >= uint32(len(s.player.Powers)) {
			return fmt.Errorf("login effect 836 power type %d is out of range", spell.PowerType)
		}
		power = s.player.Powers[spell.PowerType]
		remainingPower = &power
	}
	packet := protocol.BuildSpellGoWithPower(s.playerGUID, s.playerGUID, 0, 836, castFlags, castTime, []uint64{s.playerGUID}, nil, target, remainingPower)
	if err := s.write(uint16(protocol.OpcodeSMSG_SPELL_GO), packet, true); err != nil {
		return err
	}
	nearbyFlags := castFlags &^ protocol.SpellCastFlagPowerLeftSelf
	nearby := protocol.BuildSpellGo(s.playerGUID, s.playerGUID, 0, 836, nearbyFlags, castTime, []uint64{s.playerGUID}, nil, target)
	s.server.broadcastToVisibleSetFromSession(s, uint16(protocol.OpcodeSMSG_SPELL_GO), nearby)
	return nil
}

func buildLoginSetTimeSpeed(now time.Time) []byte {
	packet := protocol.NewBuffer(12)
	packet.WritePackedTime(now)
	packet.WriteF32(float32(0.01666667 * 30))
	packet.WriteU32(0)
	return packet.Bytes()
}

// handleNextCinematicCamera processes CMSG_NEXT_CINEMATIC_CAMERA (0x0FB).
// Reference: WorldSession::HandleNextCinematicCamera (MiscHandler.cpp:905).
func (s *session) handleNextCinematicCamera() bool {
	return true
}

func (s *session) handleOpeningCinematic() bool {
	// Reference: WorldSession::HandleOpeningCinematic (CharacterHandler.cpp:2223):
	// the opcode handler gates on PLAYER_XP alone — a zero-XP player replays
	// the intro on every request, even after the first-login play set the
	// cinematic flag (that flag is only read/set by the login branch).
	if !s.playerLoaded || s.player == nil || s.player.XP != 0 {
		return true
	}
	cinematicID := s.getStartingCinematicID(s.player.Race, s.player.Class)
	if cinematicID == 0 {
		return true
	}
	packet := protocol.NewBuffer(4)
	packet.WriteU32(cinematicID)
	return s.write(uint16(protocol.OpcodeSMSG_TRIGGER_CINEMATIC), packet.Bytes(), true) == nil
}

// handleCompleteCinematic mirrors WorldSession::HandleCompleteCinematic
// (MiscHandler.cpp:899-903): the C++ arm calls
// GetPlayer()->GetCinematicMgr()->EndCinematic() (unbinding the sight-bound
// visual waypoint). Go has no cinematic manager, so there is nothing to
// end — the no-op is a no-bridge gap, not an exact port.
func (s *session) handleCompleteCinematic(ctx context.Context) bool {
	return true
}

func scanEnumCharacter(rows *sql.Rows) (enumCharacter, error) {
	var c enumCharacter
	var guid uint32
	var race, class, gender, skin, face, hairStyle, hairColor, facialStyle, level, zone, mapID int64
	var x, y, z float64
	var guildID, playerFlags, atLogin, petEntry, petDisplay, petLevel, banned sql.NullInt64
	var equipment sql.NullString
	err := rows.Scan(&guid, &c.Name, &race, &class, &gender, &skin, &face, &hairStyle, &hairColor, &facialStyle, &level, &zone, &mapID, &x, &y, &z, &guildID, &playerFlags, &atLogin, &petEntry, &petDisplay, &petLevel, &equipment, &banned)
	if err != nil {
		return c, err
	}
	c.GUID = uint64(guid)
	c.Race, c.Class, c.Gender, c.Skin, c.Face = uint8(race), uint8(class), uint8(gender), uint8(skin), uint8(face)
	c.HairStyle, c.HairColor, c.FacialStyle, c.Level = uint8(hairStyle), uint8(hairColor), uint8(facialStyle), uint8(level)
	c.Zone, c.Map = uint32(zone), uint32(mapID)
	c.X, c.Y, c.Z = float32(x), float32(y), float32(z)
	if guildID.Valid {
		c.GuildID = uint32(guildID.Int64)
	}
	if playerFlags.Valid {
		c.PlayerFlags = uint32(playerFlags.Int64)
	}
	if atLogin.Valid {
		c.AtLogin = uint16(atLogin.Int64)
	}
	if petEntry.Valid {
		c.PetEntry = uint32(petEntry.Int64)
	}
	if petDisplay.Valid {
		c.PetDisplay = uint32(petDisplay.Int64)
	}
	if petLevel.Valid {
		c.PetLevel = uint32(petLevel.Int64)
	}
	if equipment.Valid {
		c.Equipment = equipment.String
	}
	if banned.Valid {
		c.Banned = banned.Int64 != 0
	}
	return c, nil
}

func (s *session) buildEnumCharacter(ctx context.Context, packet *protocol.Buffer, c enumCharacter) {
	packet.WriteU64(c.GUID)
	packet.WriteCString(c.Name)
	packet.WriteU8(c.Race)
	packet.WriteU8(c.Class)
	packet.WriteU8(c.Gender)
	packet.WriteU8(c.Skin)
	packet.WriteU8(c.Face)
	packet.WriteU8(c.HairStyle)
	packet.WriteU8(c.HairColor)
	packet.WriteU8(c.FacialStyle)
	packet.WriteU8(c.Level)
	packet.WriteU32(c.Zone)
	packet.WriteU32(c.Map)
	packet.WriteF32(c.X)
	packet.WriteF32(c.Y)
	packet.WriteF32(c.Z)
	packet.WriteU32(c.GuildID)
	// Player::BuildEnumData (Player.cpp:1469-1471): AT_LOGIN_RESURRECT clears
	// the ghost bit before the character flags and the pet arm are computed.
	playerFlags := c.PlayerFlags
	if c.AtLogin&uint16(atLoginResurrect) != 0 {
		playerFlags &^= playerFlagGhost
	}
	flags := uint32(0)
	if playerFlags&characterFlagHideHelm != 0 {
		flags |= characterFlagHideHelm
	}
	if playerFlags&characterFlagHideCloak != 0 {
		flags |= characterFlagHideCloak
	}
	if playerFlags&playerFlagGhost != 0 {
		flags |= characterFlagGhost
	}
	if c.AtLogin&uint16(atLoginRename) != 0 {
		flags |= characterFlagRename
	}
	if c.Banned {
		flags |= characterFlagLockedByBilling
	}
	flags |= characterFlagDeclined
	packet.WriteU32(flags)
	customize := characterCustomizeNone
	if c.AtLogin&uint16(atLoginCustomize) != 0 {
		customize = characterCustomizeCustomize
	} else if c.AtLogin&uint16(atLoginChangeFaction) != 0 {
		customize = characterCustomizeFaction
	} else if c.AtLogin&uint16(atLoginChangeRace) != 0 {
		customize = characterCustomizeRace
	}
	packet.WriteU32(customize)
	if c.AtLogin&uint16(atLoginFirst) != 0 {
		packet.WriteU8(1)
	} else {
		packet.WriteU8(0)
	}
	petDisplay, petLevel, petFamily := uint32(0), uint32(0), uint32(0)
	// Player::BuildEnumData (Player.cpp:1531-1541): the pet row is shown only
	// for non-ghost warlocks/hunters/death knights whose creature template
	// exists; a missing template zeroes the display and level too.
	if c.PetEntry != 0 && playerFlags&playerFlagGhost == 0 && (c.Class == 3 || c.Class == 6 || c.Class == 9) {
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			var family int64
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(family, 0) FROM creature_template WHERE entry = ?", c.PetEntry).Scan(&family); err == nil {
				petDisplay, petLevel = c.PetDisplay, c.PetLevel
				petFamily = uint32(family)
			}
		}
	}
	packet.WriteU32(petDisplay)
	packet.WriteU32(petLevel)
	packet.WriteU32(petFamily)
	equipment := strings.Fields(c.Equipment)
	for slot := 0; slot < inventorySlotBagEnd; slot++ {
		itemIndex := slot * 2
		if itemIndex >= len(equipment) {
			writeEmptyEnumEquipment(packet)
			continue
		}
		itemID, err := strconv.ParseUint(equipment[itemIndex], 10, 32)
		if err != nil || itemID == 0 || s.server == nil || s.server.WorldStore == nil {
			writeEmptyEnumEquipment(packet)
			continue
		}
		var displayID, inventoryType int64
		err = s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT displayid, InventoryType FROM item_template WHERE entry = ? LIMIT 1", itemID).Scan(&displayID, &inventoryType)
		if err != nil {
			writeEmptyEnumEquipment(packet)
			continue
		}
		enchantVisual := uint32(0)
		if itemIndex+1 < len(equipment) && s.server.Data != nil {
			if packed, parseErr := strconv.ParseUint(equipment[itemIndex+1], 10, 32); parseErr == nil {
				for _, enchantID := range []uint32{uint32(packed) & 0xFFFF, uint32(packed) >> 16} {
					if enchantID == 0 {
						continue
					}
					if enchant, found, enchantErr := s.server.Data.SpellItemEnchantment(enchantID); enchantErr == nil && found {
						enchantVisual = enchant.ItemVisual
						break
					}
				}
			}
		}
		packet.WriteU32(uint32(displayID))
		packet.WriteU8(uint8(inventoryType))
		packet.WriteU32(enchantVisual)
	}
}

func writeEmptyEnumEquipment(packet *protocol.Buffer) {
	packet.WriteU32(0)
	packet.WriteU8(0)
	packet.WriteU32(0)
}

func sendCharacterResult(s *session, opcode uint16, result uint8) bool {
	return s.write(opcode, []byte{result}, true) == nil
}

// checkPlayerName mirrors ObjectMgr::CheckPlayerName
// (Globals/ObjectMgr.cpp) in check order: too long, too short, mixed
// languages, three consecutive — the codes C++ forwards verbatim to
// SendCharCustomize (CharacterHandler.cpp:1433-1437). The length floor is
// CONFIG_MIN_PLAYER_NAME (World.cpp:804-811, default 2, clamped 1..12);
// the language-class arm is isValidString (ObjectMgr.cpp:8563-8593):
// strict 0 accepts any script's letters (extended latin, cyrillic, east
// asian), which is Go's unicode.IsLetter check; strict bit 0x1 restricts
// to basic Latin. The strict 0x2 realm-language arm has no bridge — Go
// has no RealmZone key — so it falls through to the strict-0 arm.
// Returns 0 on success.
// isReservedName mirrors ObjectMgr::IsReservedName (ObjectMgr.cpp:8515-8524):
// lowercased exact match against the reserved_name rows.
func (s *session) isReservedName(ctx context.Context, name string) bool {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return false
	}
	var reserved int
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM reserved_name WHERE name = ?", strings.ToLower(name)).Scan(&reserved); err == nil && reserved > 0 {
		return true
	}
	return false
}

func (s *session) checkPlayerName(name string) uint8 {
	runes := []rune(name)
	if len(runes) > 12 { // MAX_PLAYER_NAME (ObjectMgr.h:904)
		return charNameTooLong
	}
	minName := uint32(2)
	strictMask := uint32(0)
	if s != nil && s.server != nil {
		minName = s.server.Config.MinPlayerName
		strictMask = s.server.Config.StrictPlayerNames
	}
	if minName == 0 || minName > 12 {
		minName = 2
	}
	if uint32(len(runes)) < minName {
		return charNameTooShort
	}
	if strictMask&0x1 != 0 {
		for _, r := range runes {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
				return charNameMixedLanguages
			}
		}
	} else {
		for _, r := range runes {
			if !unicode.IsLetter(r) {
				return charNameMixedLanguages
			}
		}
	}
	lower := []rune(strings.ToLower(name)) // C++ wstrToLower before the check
	for i := 2; i < len(lower); i++ {
		if lower[i] == lower[i-1] && lower[i] == lower[i-2] {
			return charNameThreeConsecutive
		}
	}
	return 0
}

func validCharacterName(name string) bool {
	runes := []rune(name)
	if len(runes) < 2 || len(runes) > 12 {
		return false
	}
	for _, r := range runes {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return true
}

func playableRace(race uint8) bool {
	switch race {
	case 1, 2, 3, 4, 5, 6, 7, 8, 10, 11:
		return true
	default:
		return false
	}
}

// raceKnownUnplayable reports whether id names a ChrRaces row that exists
// but is marked not playable (Alliance == NOT_PLAYABLE or the NOT_PLAYABLE
// flag, wotlk.IsPlayableRace) — CharacterHandler.cpp:359-365 answers such a
// race CHAR_CREATE_DISABLED at the racemask gate. Without DBC data the
// fallback cannot distinguish known-but-unplayable from unknown, so it
// reports false and the lookup-fail arm keeps answering FAILED there.
func (s *Server) raceKnownUnplayable(id uint8) bool {
	if s.Data == nil {
		return false
	}
	race, found, err := s.Data.Race(uint32(id))
	return err == nil && found && !wotlk.IsPlayableRace(race)
}

func (s *Server) raceDefinition(id uint8) (bool, uint32) {
	if s.Data != nil {
		if race, found, err := s.Data.Race(uint32(id)); err == nil && found {
			return wotlk.IsPlayableRace(race), race.RequiredExpansion
		}
	}
	return playableRace(id), raceExpansion(id)
}

func (s *Server) classDefinition(id uint8) (bool, uint32) {
	if s.Data != nil {
		if class, found, err := s.Data.Class(uint32(id)); err == nil && found {
			return class.ID != 0, class.RequiredExpansion
		}
	}
	return playableClass(id), classExpansion(id)
}

func playableClass(class uint8) bool {
	switch class {
	case 1, 2, 3, 4, 5, 6, 7, 8, 9, 11:
		return true
	default:
		return false
	}
}

// raceTeam mirrors Player::TeamForRace (Player.cpp:6619-6633): 1 is
// Alliance, 2 is Horde, and a race with no ChrRaces row defaults to
// Alliance rather than no team.
func raceTeam(race uint8) uint8 {
	switch race {
	case 1, 3, 4, 7, 11:
		return 1
	case 2, 5, 6, 8, 10:
		return 2
	default:
		return 1
	}
}

func raceExpansion(race uint8) uint32 {
	if race == 10 || race == 11 {
		return 1
	}
	return 0
}

func classExpansion(class uint8) uint32 {
	if class == 6 {
		return 2
	}
	return 0
}

func (s *session) loadMountState(ctx context.Context, guid uint64) (*MountState, error) {
	var extraFlags int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT extra_flags FROM characters WHERE guid = ? AND account = ?", guid, s.accountID).Scan(&extraFlags); err != nil {
		return nil, err
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT spell FROM character_spell WHERE guid = ? ORDER BY spell", guid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	spells := make([]LearnedMountSpell, 0)
	for rows.Next() {
		var spellID uint32
		if err := rows.Scan(&spellID); err != nil {
			return nil, err
		}
		if s.server.Data == nil {
			continue
		}
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		for _, effect := range spell.Effects {
			if effect.Aura == wotlk.MountedFlightSpeedAura {
				spells = append(spells, LearnedMountSpell{ID: spellID, MountedFlightSpeed: int(effect.CalcValue())})
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return NewMountState(uint32(extraFlags), spells), nil
}

func (s *session) LearnMountSpell(ctx context.Context, guid uint64, spellID uint32) error {
	if s.mounts == nil || s.server.Data == nil {
		return fmt.Errorf("mount data is unavailable")
	}
	spell, found, err := s.server.Data.Spell(spellID)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("spell %d not found", spellID)
	}
	for _, effect := range spell.Effects {
		if effect.Aura == wotlk.MountedFlightSpeedAura {
			s.mounts.LearnSpell(LearnedMountSpell{ID: spellID, MountedFlightSpeed: int(effect.CalcValue())})
			_, err = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET extra_flags = ? WHERE guid = ? AND account = ?", s.mounts.ExtraFlags(), guid, s.accountID)
			return err
		}
	}
	return nil
}

func (s *session) getStartingCinematicID(race, class uint8) uint32 {
	if s != nil && s.server != nil && s.server.Data != nil {
		if cls, ok, _ := s.server.Data.Class(uint32(class)); ok && cls.CinematicSequence > 0 {
			return cls.CinematicSequence
		}
		if rc, ok, _ := s.server.Data.Race(uint32(race)); ok && rc.CinematicSequence > 0 {
			return rc.CinematicSequence
		}
	}
	if class == 6 { // Death Knight
		return 165
	}
	switch race {
	case 1: // Human
		return 81
	case 2: // Orc
		return 21
	case 3: // Dwarf
		return 41
	case 4: // Night Elf
		return 61
	case 5: // Undead
		return 2
	case 6: // Tauren
		return 141
	case 7: // Gnome
		return 101
	case 8: // Troll
		return 121
	case 10: // Blood Elf
		return 162
	case 11: // Draenei
		return 163
	default:
		return 0
	}
}

func (s *session) createStarterOutfit(ctx context.Context, guid uint64, race, class, gender uint8) {
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	if cdb == nil || wdb == nil {
		return
	}

	var itemIDs []uint32
	seen := make(map[uint32]bool)

	// 1. Get starter items from CharStartOutfit DBC
	outfitSet := make(map[uint32]bool)
	if s.server.Data != nil {
		if outfit, err := s.server.Data.CharStartOutfit(race, class, gender); err == nil && len(outfit) > 0 {
			for _, id := range outfit {
				if id > 0 && !seen[id] {
					seen[id] = true
					outfitSet[id] = true
					itemIDs = append(itemIDs, id)
				}
			}
		}
	}

	// 2. Also check custom items from playercreateinfo_item. The amount
	// column carries the ObjectMgr::LoadPlayerInfo semantics
	// (ObjectMgr.cpp:3926-3970) via PlayerCreateInfoAddItemHelper
	// (ObjectMgr.cpp:3787-3811): amount > 0 grants that many, amount == -1
	// removes the item from the starting outfit, amount == 0 is ignored and
	// amount < -1 is an invalid-count error.
	var customIDs []uint32
	customAmounts := make(map[uint32]int64)
	removals := make(map[uint32]bool)
	rows, err := wdb.QueryContext(ctx, "SELECT itemid, amount FROM playercreateinfo_item WHERE (race = ? OR race = 0) AND (class = ? OR class = 0)", race, class)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var customID, amount int64
			if err := rows.Scan(&customID, &amount); err != nil || customID <= 0 {
				continue
			}
			id := uint32(customID)
			switch {
			case amount == 0:
				if s.server.Logger != nil {
					s.server.Logger.Error("playercreateinfo_item row has amount == 0, ignoring", "item", id, "race", race, "class", class)
				}
			case amount < -1:
				if s.server.Logger != nil {
					s.server.Logger.Error("Invalid count specified on item to be removed from original player create info (use -1)", "count", amount, "item", id)
				}
				// ObjectMgr.cpp:3795-3801: the invalid-count error logs, but
				// the removal still runs — the helper zeroes the outfit slot
				// for count <= 0 regardless of the error.
				removals[id] = true
			case amount == -1:
				removals[id] = true
			default:
				if _, ok := customAmounts[id]; !ok {
					customIDs = append(customIDs, id)
				}
				customAmounts[id] += amount
			}
		}
	}

	// A -1 row zeroes the matching CharStartOutfit slot in C++; Go has no
	// mutable outfit store (CharStartOutfit re-reads the DBC per creation),
	// so the removal is applied to this creation's outfit list instead.
	if len(removals) > 0 {
		for id := range removals {
			if !outfitSet[id] && s.server.Logger != nil {
				s.server.Logger.Error("Item specified to be removed from original create info not found in dbc", "item", id)
			}
		}
		kept := make([]uint32, 0, len(itemIDs))
		for _, id := range itemIDs {
			if removals[id] {
				delete(seen, id)
				continue
			}
			kept = append(kept, id)
		}
		itemIDs = kept
	}

	for _, id := range customIDs {
		if !seen[id] {
			seen[id] = true
			itemIDs = append(itemIDs, id)
		}
	}

	if len(itemIDs) == 0 {
		return
	}

	occupiedSlots := make(map[uint8]bool)
	equippedSlots := make([]uint32, equipSlotEnd)
	equippedGUIDs := make(map[uint8]uint64)
	equippedInvTypes := make(map[uint8]int64)
	firstBackpackSlot := uint8(23)
	// backpackPlaced records items the first pass could not equip, in
	// grant order, for the Player.cpp:656-681 second pass below.
	type backpackPlacement struct {
		entry   uint32
		guid    uint64
		invType int64
	}
	var backpackPlaced []backpackPlacement

	for _, itemEntry := range itemIDs {
		var invType, buyCount, itemClass, itemSubclass, spellCategory, stackable int64
		err := wdb.QueryRowContext(ctx, "SELECT InventoryType, BuyCount, class, subclass, spellcategory_1, stackable FROM item_template WHERE entry = ?", itemEntry).Scan(&invType, &buyCount, &itemClass, &itemSubclass, &spellCategory, &stackable)
		if err != nil {
			continue
		}

		slot := inventoryTypeToSlot(uint8(invType))
		targetBag := uint8(0)
		targetSlot := uint8(0)

		if slot < equipSlotEnd && !occupiedSlots[slot] {
			targetSlot = slot
			occupiedSlots[slot] = true
			equippedSlots[slot] = itemEntry
		} else if slot == equipSlotFinger1 && !occupiedSlots[equipSlotFinger2] {
			targetSlot = equipSlotFinger2
			occupiedSlots[equipSlotFinger2] = true
			equippedSlots[equipSlotFinger2] = itemEntry
		} else if slot == equipSlotTrinket1 && !occupiedSlots[equipSlotTrinket2] {
			targetSlot = equipSlotTrinket2
			occupiedSlots[equipSlotTrinket2] = true
			equippedSlots[equipSlotTrinket2] = itemEntry
		} else if slot == equipSlotMainhand && !occupiedSlots[equipSlotOffhand] && (invType == 13 || invType == 22 || invType == 23) {
			targetSlot = equipSlotOffhand
			occupiedSlots[equipSlotOffhand] = true
			equippedSlots[equipSlotOffhand] = itemEntry
		} else {
			// Find first empty backpack slot in 23..38
			found := false
			for bpSlot := firstBackpackSlot; bpSlot <= 38; bpSlot++ {
				if !occupiedSlots[bpSlot] {
					targetSlot = bpSlot
					occupiedSlots[bpSlot] = true
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}

		count := int64(1)
		if buyCount > 1 {
			count = buyCount
		}
		if outfitSet[itemEntry] && itemClass == 0 && itemSubclass == 0 {
			// Player::Create (Player.cpp:635-650): the outfit loop grants
			// food/drink at special counts instead of BuyCount — food 4
			// (10 for death knights), drink 2 — capped by the item's max
			// stack size. The category is the first spell's
			// SPELL_CATEGORY_FOOD (11) / SPELL_CATEGORY_DRINK (59)
			// (SharedDefines.h:374-375); GetMaxStackSize
			// (ItemTemplate.h:686-689) is Stackable except 2147483647/<=0,
			// which mean unlimited.
			foodDrink := int64(0)
			switch spellCategory {
			case 11: // SPELL_CATEGORY_FOOD
				if class == 6 { // Death Knight
					foodDrink = 10
				} else {
					foodDrink = 4
				}
			case 59: // SPELL_CATEGORY_DRINK
				foodDrink = 2
			}
			if foodDrink > 0 {
				count = foodDrink
				maxStack := stackable
				if maxStack == 2147483647 || maxStack <= 0 {
					maxStack = 0x7FFFFFFF - 1
				}
				if maxStack < count {
					count = maxStack
				}
			}
		}
		if amount, ok := customAmounts[itemEntry]; ok {
			// Player.cpp:635-655 grants the outfit loop and the custom-item
			// loop as separate StoreNewItemInBestSlots calls, so an item in
			// both is granted twice; Go grants one stack, so the counts sum.
			if outfitSet[itemEntry] {
				count += amount
			} else {
				count = amount
			}
		}

		nextItemGUID := uint64(s.server.generateItemGUID())
		if nextItemGUID == 0 {
			nextItemGUID = uint64(time.Now().UnixNano())
		}

		insItemQuery := "INSERT INTO item_instance (guid, itemEntry, owner_guid, creatorGuid, count, duration, charges, flags, enchantments, randomPropertyId, durability, playedTime, text) VALUES (?, ?, ?, 0, ?, ?, ?, 0, '', 0, ?, 0, '')"
		// Item::Create (Item.cpp:288-293) seeds duration, spell charges
		// and durability from the template on every starter-kit item.
		starterDuration, starterCharges, starterDurability := s.server.itemTemplateCreateSeed(ctx, uint32(itemEntry))
		if _, err := cdb.ExecContext(ctx, insItemQuery, nextItemGUID, itemEntry, guid, count, starterDuration, starterCharges, starterDurability); err != nil {
			continue
		}

		insInvQuery := "INSERT INTO character_inventory (guid, bag, slot, item) VALUES (?, ?, ?, ?)"
		_, _ = cdb.ExecContext(ctx, insInvQuery, guid, targetBag, targetSlot, nextItemGUID)
		if targetSlot < equipSlotEnd {
			equippedGUIDs[targetSlot] = nextItemGUID
			equippedInvTypes[targetSlot] = invType
		} else {
			backpackPlaced = append(backpackPlaced, backpackPlacement{entry: itemEntry, guid: nextItemGUID, invType: invType})
		}
	}

	// Player::Create second pass (Player.cpp:656-681): bags and main-hand
	// weapon must be equipped at this moment — re-try every item that lost
	// the first equip race (an offhand weapon/shield that took the mainhand
	// slot before the mainhand weapon was placed, or ammo that never had a
	// slot). An item whose slot freed up equips there; a one-hand mainhand
	// candidate whose slot is held by an offhand-capable weapon shunts the
	// occupant to the offhand slot first (a two-hand candidate never shunts
	// — it needs the offhand empty); ammo (INVTYPE_AMMO, 24) becomes the
	// character's ammo via SetAmmo (Player::SetAmmo, Player.cpp:12109).
	// The re-store leg (CanStoreItem to a better bag slot) is vacuous in
	// Go — the first pass already placed the item in the first free
	// backpack slot.
	movePlaced := func(placed backpackPlacement, slot uint8) {
		_, _ = cdb.ExecContext(ctx, "UPDATE character_inventory SET bag = 0, slot = ? WHERE item = ?", slot, placed.guid)
		occupiedSlots[slot] = true
		equippedSlots[slot] = placed.entry
		equippedGUIDs[slot] = placed.guid
		equippedInvTypes[slot] = placed.invType
	}
	for _, placed := range backpackPlaced {
		slot := inventoryTypeToSlot(uint8(placed.invType))
		switch {
		case slot < equipSlotEnd && !occupiedSlots[slot]:
			movePlaced(placed, slot)
		case slot == equipSlotFinger1 && !occupiedSlots[equipSlotFinger2]:
			movePlaced(placed, equipSlotFinger2)
		case slot == equipSlotTrinket1 && !occupiedSlots[equipSlotTrinket2]:
			movePlaced(placed, equipSlotTrinket2)
		case slot == equipSlotMainhand && !occupiedSlots[equipSlotOffhand] && (placed.invType == 13 || placed.invType == 22 || placed.invType == 23):
			movePlaced(placed, equipSlotOffhand)
		case slot == equipSlotMainhand && !occupiedSlots[equipSlotOffhand] && (placed.invType == 13 || placed.invType == 21):
			if occGUID, ok := equippedGUIDs[equipSlotMainhand]; ok {
				if occInv := equippedInvTypes[equipSlotMainhand]; occInv == 13 || occInv == 22 || occInv == 23 {
					_, _ = cdb.ExecContext(ctx, "UPDATE character_inventory SET bag = 0, slot = ? WHERE item = ?", equipSlotOffhand, occGUID)
					occupiedSlots[equipSlotOffhand] = true
					equippedSlots[equipSlotOffhand] = equippedSlots[equipSlotMainhand]
					equippedGUIDs[equipSlotOffhand] = occGUID
					equippedInvTypes[equipSlotOffhand] = occInv
					movePlaced(placed, equipSlotMainhand)
				}
			}
		case placed.invType == 24: // INVTYPE_AMMO
			_, _ = cdb.ExecContext(ctx, "UPDATE characters SET ammoId = ? WHERE guid = ?", placed.entry, guid)
		}
	}

	// Update equipmentCache in characters table
	parts := make([]string, equipSlotEnd*2)
	for i := 0; i < int(equipSlotEnd); i++ {
		parts[i*2] = strconv.FormatUint(uint64(equippedSlots[i]), 10)
		parts[i*2+1] = "0"
	}
	cacheStr := strings.Join(parts, " ") + " "
	_, _ = cdb.ExecContext(ctx, "UPDATE characters SET equipmentCache = ? WHERE guid = ?", cacheStr, guid)
}

func (s *session) createStarterSpells(ctx context.Context, guid uint64, race, class uint8) {
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	if cdb == nil || wdb == nil {
		return
	}

	// 1. Default racial & language spells
	spells := defaultRacialSpells(race)
	seen := make(map[uint32]bool)
	for _, sp := range spells {
		seen[sp.ID] = true
		_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, 1, 0)", guid, sp.ID)
	}

	// 2. Racial traits
	racialTraits := map[uint8][]uint32{
		1:  {20599, 20598, 20597, 20595, 20864, 59752}, // Human
		2:  {20572, 20573, 20575, 20574},               // Orc
		3:  {20594, 20592, 20596, 2481, 59224},         // Dwarf
		4:  {58984, 20582, 20585, 20583},               // Night Elf
		5:  {7744, 20577, 5227, 20579},                 // Undead
		6:  {20549, 20550, 20552, 20551},               // Tauren
		7:  {20589, 20591, 20593, 20592},               // Gnome
		8:  {26297, 20555, 20557, 20558, 26290, 58943}, // Troll
		10: {28730, 25046, 50613, 28877, 822},          // Blood Elf
		11: {28880, 28875, 28877, 28878, 6562},         // Draenei
	}
	if traits, ok := racialTraits[race]; ok {
		for _, trait := range traits {
			if !seen[trait] {
				seen[trait] = true
				_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, 1, 0)", guid, trait)
			}
		}
	}

	// Custom spells from playercreateinfo_spell_custom (only if PlayerStart.AllSpells enabled)
	raceMask, classMask := playerCreateMask(race), playerCreateMask(class)
	if s.server != nil && s.server.Config.PlayerStartAllSpells {
		rows, err := wdb.QueryContext(ctx, "SELECT Spell FROM playercreateinfo_spell_custom WHERE (racemask = 0 OR (racemask & ?) <> 0) AND (classmask = 0 OR (classmask & ?) <> 0)", raceMask, classMask)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var spellID int64
				if err := rows.Scan(&spellID); err == nil && spellID > 0 {
					id := uint32(spellID)
					if !seen[id] {
						seen[id] = true
						_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_spell (guid, spell, active, disabled) VALUES (?, ?, 1, 0)", guid, id)
					}
				}
			}
		}
	}
}

func (s *session) createStarterSkills(ctx context.Context, guid uint64, race, class, level uint8) {
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	if cdb == nil || wdb == nil {
		return
	}
	current := make(map[uint16]playerSkill)
	for _, skill := range defaultRacialSkills(race, class) {
		current[skill.Skill] = skill
	}

	var racialLangSkill uint32
	switch race {
	case 1:
		racialLangSkill = 98 // Common
	case 2:
		racialLangSkill = 109 // Orcish
	case 3:
		racialLangSkill = 111 // Dwarven
	case 4:
		racialLangSkill = 113 // Darnassian
	case 5:
		racialLangSkill = 673 // Gutterspeak
	case 6:
		racialLangSkill = 115 // Taurahe
	case 7:
		racialLangSkill = 313 // Gnomish
	case 8:
		racialLangSkill = 315 // Troll
	case 10:
		racialLangSkill = 137 // Thalassian
	case 11:
		racialLangSkill = 759 // Draenei
	}
	if racialLangSkill != 0 {
		_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, 300, 300)", guid, racialLangSkill)
	}
	if race == 3 || race == 4 || race == 7 || race == 11 {
		_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, 98, 300, 300)", guid)
	} else if race == 5 || race == 6 || race == 8 || race == 10 {
		_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, 109, 300, 300)", guid)
	}

	raceMask, classMask := playerCreateMask(race), playerCreateMask(class)
	rows, err := wdb.QueryContext(ctx, "SELECT skill, rank FROM playercreateinfo_skills WHERE (raceMask = 0 OR (raceMask & ?) <> 0) AND (classMask = 0 OR (classMask & ?) <> 0) ORDER BY skill", raceMask, classMask)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var skillID, rank int64
			// ObjectMgr::LoadPlayerInfo (ObjectMgr.cpp:4003,4018-4023) drops
			// rows with rank >= MAX_SKILL_STEP (16, DBCStructure.h:1365) or
			// no SkillLine DBC row.
			if rows.Scan(&skillID, &rank) != nil || skillID <= 0 || skillID > 65535 || rank < 0 || rank >= 16 || !s.skillAllowed(race, class, uint16(skillID)) || !s.skillLineExists(uint16(skillID)) {
				continue
			}
			if _, found := current[uint16(skillID)]; found {
				continue
			}
			skill, valid := s.defaultPlayerSkill(race, class, uint16(skillID), uint16(rank), level, current)
			if !valid {
				continue
			}
			_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_skills (guid, skill, value, max) VALUES (?, ?, ?, ?)", guid, skillID, skill.Value, skill.Max)
			current[skill.Skill] = skill
		}
	}
}

func (s *session) createStarterActions(ctx context.Context, guid uint64, race, class uint8) {
	cdb := s.server.CharactersStore.DB
	wdb := s.server.WorldStore.DB
	if cdb == nil || wdb == nil {
		return
	}
	rows, err := wdb.QueryContext(ctx, "SELECT button, action, type FROM playercreateinfo_action WHERE race = ? AND class = ?", race, class)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var button, action, kind int64
			if err := rows.Scan(&button, &action, &kind); err == nil {
				_, _ = cdb.ExecContext(ctx, "REPLACE INTO character_action (guid, spec, button, action, type) VALUES (?, 0, ?, ?, ?)", guid, button, action, kind)
			}
		}
	}
}

// handleCharRename processes CMSG_CHAR_RENAME (0x2C7).
// Reference: WorldSession::HandleCharRenameOpcode/HandleCharRenameCallBack
// (CharacterHandler.cpp:1111-1196), WorldSession::SendCharRename (:2159).
func (s *session) handleCharRename(ctx context.Context, payload []byte) bool {
	if len(payload) < 9 {
		return true
	}
	r := protocol.NewReader(payload)
	guid, err := r.ReadU64()
	if err != nil {
		return true
	}
	rawName, err := r.ReadCString()
	if err != nil {
		return true
	}
	// SendCharRename appends guid+name only on success; failures send the u8 code alone.
	// The name echoed back is the normalized one C++ stored (renameInfo->Name),
	// not the raw packet string (:2159-2165).
	sendRename := func(code uint8, success bool, name string) {
		buf := protocol.NewBuffer(1 + 8 + len(name) + 1)
		buf.WriteU8(code)
		if success {
			buf.WriteU64(guid)
			buf.WriteCString(name)
		}
		_ = s.write(uint16(protocol.OpcodeSMSG_CHAR_RENAME), buf.Bytes(), true)
	}
	if !utf8.ValidString(rawName) {
		sendRename(charNameNoName, false, "")
		return true
	}
	newName := normalizePlayerName(rawName)
	if newName == "" {
		sendRename(charNameNoName, false, "")
		return true
	}
	// ObjectMgr::CheckPlayerName (CharacterHandler.cpp:1124-1128): the
	// specific failure code is forwarded verbatim to SendCharRename — not
	// collapsed to CHAR_NAME_FAILURE (88).
	if res := s.checkPlayerName(newName); res != 0 {
		sendRename(res, false, "")
		return true
	}
	store := s.server.CharactersStore
	if store == nil || store.DB == nil {
		sendRename(charCreateError, false, "")
		return true
	}
	// IsReservedName arm (CharacterHandler.cpp:1133): gated on
	// RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RESERVEDNAME; answers
	// CHAR_NAME_RESERVED (95) ahead of the account/at-login/free-name check,
	// == C++ order (reserved :1133, CHAR_SEL_FREE_NAME :1141).
	if !s.skipReservedNameCheck {
		var reserved int
		if err := store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM reserved_name WHERE name = ?", strings.ToLower(newName)).Scan(&reserved); err == nil && reserved > 0 {
			sendRename(charNameReserved, false, "")
			return true
		}
	}
	// The character must belong to this account, carry AT_LOGIN_RENAME, and
	// the new name must be free — one atomic statement (CHAR_SEL_FREE_NAME,
	// CharacterHandler.cpp:1141): an empty result (not your character OR the
	// name is taken) answers CHAR_CREATE_ERROR (48), per the async callback
	// (CharacterHandler.cpp:1155-1159).
	row, err := store.QueryRowStatement(ctx, database.StatementID("CHAR_SEL_FREE_NAME"), guid, s.accountID, newName)
	var rowGuid uint32
	var oldName string
	var atLogin uint64
	if err != nil || row.Scan(&rowGuid, &oldName, &atLogin) != nil {
		sendRename(charCreateError, false, "")
		return true
	}
	if atLogin&atLoginRename == 0 {
		sendRename(charCreateError, false, "")
		return true
	}
	_, _ = store.ExecStatement(ctx, database.StatementID("CHAR_UPD_CHAR_NAME_AT_LOGIN"), newName, atLogin&^atLoginRename, guid)
	_, _ = store.ExecStatement(ctx, database.StatementID("CHAR_DEL_DECLINED_NAME"), guid)
	sendRename(0, true, newName)
	s.debug("character renamed", "guid", guid, "name", newName)
	return true
}

// handleCharCustomize processes CMSG_CHAR_CUSTOMIZE (0x473).
// Reference: WorldSession::HandleCharCustomize/HandleCharCustomizeCallback
// (CharacterHandler.cpp:1363-1490), WorldSession::SendCharCustomize (:2171).
// Wire order (handler reads, :1376-1383): guid, name, gender, skin,
// hairColor, hairStyle, facialHair, face — the Go parse previously read
// face/hairStyle/hairColor/facialHair scrambled.
func (s *session) handleCharCustomize(ctx context.Context, payload []byte) bool {
	if len(payload) < 15 {
		return true
	}
	r := protocol.NewReader(payload)
	guid, _ := r.ReadU64()
	// Customizing another account's character is a cheat: C++ kicks the
	// session (CharacterHandler.cpp:1368-1374).
	store := s.server.CharactersStore
	if store == nil || store.DB == nil {
		return true
	}
	var legit int
	if err := store.DB.QueryRowContext(ctx, "SELECT 1 FROM characters WHERE guid = ? AND account = ?", guid, s.accountID).Scan(&legit); err != nil {
		s.debug("customize cheat attempt", "guid", guid)
		s.kickSession(s)
		return true
	}
	rawName, _ := r.ReadCString()
	gender, _ := r.ReadU8()
	skin, _ := r.ReadU8()
	hairColor, _ := r.ReadU8()
	hairStyle, _ := r.ReadU8()
	facialHair, _ := r.ReadU8()
	face, _ := r.ReadU8()
	// C++ normalizes the name in place (:1429); every sendCustomize echo
	// carries the normalized name, success or not.
	name := normalizePlayerName(rawName)
	// SendCharCustomize appends the appearance fields only on success.
	sendCustomize := func(code uint8, success bool) {
		buf := protocol.NewBuffer(16 + len(name))
		buf.WriteU8(code)
		if success {
			buf.WriteU64(guid)
			buf.WriteCString(name)
			buf.WriteU8(gender)
			buf.WriteU8(skin)
			buf.WriteU8(face)
			buf.WriteU8(hairStyle)
			buf.WriteU8(hairColor)
			buf.WriteU8(facialHair)
		}
		_ = s.write(uint16(protocol.OpcodeSMSG_CHAR_CUSTOMIZE), buf.Bytes(), true)
	}
	var oldName string
	var race, class, oldGender uint8
	var atLogin uint64
	row, err := store.QueryRowStatement(ctx, database.StatementID("CHAR_SEL_CHAR_CUSTOMIZE_INFO"), guid)
	if err != nil || row.Scan(&oldName, &race, &class, &oldGender, &atLogin) != nil {
		sendCustomize(charCreateError, false)
		return true
	}
	// Player::ValidateAppearance (:1413) — unknown combos are a bridge gap
	// (ValidateAppearance returns known=false without DBC data); treat a
	// known-invalid combo as CHAR_CREATE_ERROR.
	if valid, known, aerr := s.server.Data.ValidateAppearance(race, class, oldGender, hairStyle, hairColor, face, facialHair, skin, true); aerr == nil && known && !valid {
		sendCustomize(charCreateError, false)
		return true
	}
	if atLogin&atLoginCustomize == 0 {
		sendCustomize(charCreateError, false)
		return true
	}
	// HandleCharCustomizeCallback (CharacterHandler.cpp:1421-1426):
	// PreventRenameCharacterOnCustomization (default false) rejects any
	// customize-time name change with CHAR_NAME_FAILURE; C++ compares the
	// raw packet name before normalization.
	if s.server.Config.PreventRenameCharacterOnCustomization && rawName != oldName {
		sendCustomize(charNameFailure, false)
		return true
	}
	if !utf8.ValidString(rawName) || name == "" {
		sendCustomize(charNameNoName, false)
		return true
	}
	// ObjectMgr::CheckPlayerName (Globals/ObjectMgr.cpp) returns distinct
	// codes forwarded verbatim (CharacterHandler.cpp:1433-1437); the
	// normalizePlayerName gate above already converted invalid-UTF-8 to
	// CHAR_NAME_NO_NAME, matching C++ (ObjectMgr.cpp: normalizePlayerName
	// fails -> NO_NAME before CheckPlayerName runs).
	if code := s.checkPlayerName(name); code != 0 {
		sendCustomize(code, false)
		return true
	}
	// ObjectMgr::IsReservedName (ObjectMgr.cpp:8515-8524): lowercased exact
	// match against the reserved_name rows C++ loads from the characters DB
	// (ObjectMgr.cpp:8482), gated on
	// RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RESERVEDNAME
	// (CharacterHandler.cpp:1445-1448). C++ answers CHAR_NAME_RESERVED (95)
	// on a match; the gate sits between the name-validity check and the
	// name-in-use check in both trees.
	if !s.skipReservedNameCheck {
		var reserved int
		if err := store.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM reserved_name WHERE name = ?", strings.ToLower(name)).Scan(&reserved); err == nil && reserved > 0 {
			sendCustomize(charNameReserved, false)
			return true
		}
	}
	if nrow, nerr := store.QueryRowStatement(ctx, database.StatementID("CHAR_SEL_CHECK_NAME"), name); nerr == nil {
		var one int
		if nrow.Scan(&one) == nil && name != oldName {
			sendCustomize(charCreateNameInUse, false)
			return true
		}
	}
	// Player::Customize + name/at_login update (:1451-1470).
	_, _ = store.DB.ExecContext(ctx, "UPDATE characters SET name = ?, gender = ?, skin = ?, face = ?, hairStyle = ?, hairColor = ?, facialStyle = ?, at_login = ? WHERE guid = ?",
		name, gender, skin, face, hairStyle, hairColor, facialHair, atLogin&^atLoginCustomize, guid)
	_, _ = store.ExecStatement(ctx, database.StatementID("CHAR_DEL_DECLINED_NAME"), guid)
	sendCustomize(0, true)
	s.debug("character customized", "guid", guid, "name", name)
	return true
}

// RACEMASK_ALLIANCE / RACEMASK_HORDE (SharedDefines.h:118-122): races
// 1,3,4,7,11 and 2,5,6,8,10 as 1<<(race-1) bitmasks.
const (
	raceMaskAlliance = uint32(1<<0 | 1<<2 | 1<<3 | 1<<6 | 1<<10) // 0x44D
	raceMaskHorde    = uint32(1<<1 | 1<<4 | 1<<5 | 1<<7 | 1<<9)  // 0x2B2
)

func teamForRace(race uint8) uint32 {
	switch race {
	case 1, 3, 4, 7, 11, 22: // Alliance: Human, Dwarf, Night Elf, Gnome, Draenei, Worgen
		return 0
	case 2, 5, 6, 8, 9, 10: // Horde: Orc, Undead, Tauren, Troll, Goblin, Blood Elf
		return 1
	default:
		return 0
	}
}

// effectiveTeamFor is teamForRace for a player state, honoring a
// SetFactionForRace override (Player.cpp:6636: m_team =
// TeamForRace(race) for the GIVEN race, not the player's own).
func effectiveTeamFor(state *playerState) uint32 {
	if state != nil && state.FactionRaceOverrideSet {
		return teamForRace(state.FactionRaceOverride)
	}
	if state == nil {
		return 0
	}
	return teamForRace(state.Race)
}

// handleCharRaceChange processes CMSG_CHAR_RACE_CHANGE (0x4F8).
// Reference: WorldSession::HandleCharFactionOrRaceChange (CharacterHandler.cpp:1616).
// Wire order (:1635-1642): guid, name, gender, skin, hairColor, hairStyle,
// facialHair, face, race — the Go parse previously read face/hair fields scrambled.
func (s *session) handleCharRaceChange(ctx context.Context, payload []byte) bool {
	if len(payload) < 16 {
		return true
	}
	r := protocol.NewReader(payload)
	guid, _ := r.ReadU64()
	// Racing another account's character is a cheat: C++ kicks the session
	// (CharacterHandler.cpp:1622-1630).
	store := s.server.CharactersStore
	if store == nil || store.DB == nil {
		return true
	}
	var legit int
	if err := store.DB.QueryRowContext(ctx, "SELECT 1 FROM characters WHERE guid = ? AND account = ?", guid, s.accountID).Scan(&legit); err != nil {
		s.debug("race change cheat attempt", "guid", guid)
		s.kickSession(s)
		return true
	}
	newName, _ := r.ReadCString()
	gender, _ := r.ReadU8()
	skin, _ := r.ReadU8()
	hairColor, _ := r.ReadU8()
	hairStyle, _ := r.ReadU8()
	facialHair, _ := r.ReadU8()
	face, _ := r.ReadU8()
	race, _ := r.ReadU8()

	// Failures answer the u8 code alone; success appends guid/name/appearance
	// (SendCharFactionChange, CharacterHandler.cpp:2189-2206).
	sendRaceChange := func(code uint8) bool {
		buf := protocol.NewBuffer(1)
		buf.WriteU8(code)
		_ = s.write(uint16(protocol.OpcodeSMSG_CHAR_FACTION_CHANGE), buf.Bytes(), true)
		return true
	}

	cdb := store.DB
	var atLogin uint64
	var oldRace, class uint8
	var oldName string
	if err := cdb.QueryRowContext(ctx, "SELECT at_login, race, class, name FROM characters WHERE guid = ? AND account = ?", guid, s.accountID).Scan(&atLogin, &oldRace, &class, &oldName); err != nil {
		return sendRaceChange(charCreateError)
	}
	// sObjectMgr->GetPlayerInfo(race, class): the race/class combination must
	// exist in playercreateinfo (CharacterHandler.cpp:1659-1663).
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		var comboOK int
		if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM playercreateinfo WHERE race = ? AND class = ? LIMIT 1", race, class).Scan(&comboOK); err != nil {
			return sendRaceChange(charCreateError)
		}
	}
	// usedLoginFlag = AT_LOGIN_CHANGE_RACE (CharacterHandler.cpp:1681-1685).
	if atLogin&atLoginChangeRace == 0 {
		return sendRaceChange(charCreateError)
	}
	// Race change must stay on the same faction team (CharacterHandler.cpp:1687).
	if teamForRace(oldRace) != teamForRace(race) {
		return sendRaceChange(charCreateCharacterRaceOnly)
	}
	// CONFIG_CHARACTER_CREATING_DISABLED_RACEMASK
	// (CharacterHandler.cpp:1695-1702): the shared callback gates the
	// mask for race change too; gated on
	// RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RACEMASK.
	if !s.accountSkipRacemaskCheck(ctx) && s.server.Config.CharacterCreatingDisabledRaceMask&(uint32(1)<<(race-1)) != 0 {
		return sendRaceChange(charCreateError)
	}
	// HandleCharFactionOrRaceChangeCallback (CharacterHandler.cpp:1704):
	// PreventRenameCharacterOnCustomization (default false) rejects any
	// change-time rename with CHAR_NAME_FAILURE; C++ compares the raw
	// packet name to the character cache name before normalization.
	if s.server.Config.PreventRenameCharacterOnCustomization && newName != oldName {
		return sendRaceChange(charNameFailure)
	}
	// normalizePlayerName (CharacterHandler.cpp:1709-1713): empty or
	// invalid-UTF-8 answers CHAR_NAME_NO_NAME.
	if !utf8.ValidString(newName) {
		return sendRaceChange(charNameNoName)
	}
	newName = normalizePlayerName(newName)
	if newName == "" {
		return sendRaceChange(charNameNoName)
	}
	// ObjectMgr::CheckPlayerName (CharacterHandler.cpp:1715-1719): the
	// specific ResponseCode rides back (TOO_LONG, TOO_SHORT,
	// MIXED_LANGUAGES, THREE_CONSECUTIVE) — the same checkPlayerName the
	// rename/customize handlers use.
	if code := s.checkPlayerName(newName); code != 0 {
		return sendRaceChange(code)
	}
	// IsReservedName arm (CharacterHandler.cpp:1722-1726): gated on
	// RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RESERVEDNAME; answers
	// CHAR_NAME_RESERVED (95) on the normalized name == C++ order.
	if !s.skipReservedNameCheck {
		var reserved int
		if err := cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM reserved_name WHERE name = ?", strings.ToLower(newName)).Scan(&reserved); err == nil && reserved > 0 {
			return sendRaceChange(charNameReserved)
		}
	}
	// Name already taken by another character (CharacterHandler.cpp:1729-1736,
	// CHAR_CREATE_NAME_IN_USE).
	var takenBy uint64
	if err := cdb.QueryRowContext(ctx, "SELECT guid FROM characters WHERE name = ?", newName).Scan(&takenBy); err == nil && takenBy != guid {
		return sendRaceChange(charCreateNameInUse)
	}
	// Arena team captain cannot race change (CharacterHandler.cpp:1738-1742).
	var isCaptain int
	if err := cdb.QueryRowContext(ctx, "SELECT 1 FROM arena_team WHERE captainGuid = ?", uint32(guid)).Scan(&isCaptain); err == nil {
		return sendRaceChange(charCreateCharacterArenaLeader)
	}

	// Player::OfflineResurrect (Player.cpp:4801-4808): drop the corpse and queue
	// AT_LOGIN_RESURRECT; the name/at_login row rewrite sets the resurrect flag
	// and clears the change-race flag (CharacterHandler.cpp:1763-1769).
	_, _ = cdb.ExecContext(ctx, "DELETE FROM corpse WHERE guid = ?", guid)
	_, _ = cdb.ExecContext(ctx, "DELETE FROM character_declinedname WHERE guid = ?", guid)
	_, _ = cdb.ExecContext(ctx, fmt.Sprintf("UPDATE characters SET name = ?, gender = ?, skin = ?, face = ?, hairStyle = ?, hairColor = ?, facialStyle = ?, race = ?, at_login = (at_login | %d) & ~%d WHERE guid = ?", atLoginResurrect, atLoginChangeRace),
		newName, gender, skin, face, hairStyle, hairColor, facialHair, race, guid)

	// Language switch on actual race change (CharacterHandler.cpp:1785-1840):
	// delete all languages, re-insert the faction + race languages.
	if oldRace != race {
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_skills WHERE guid = ? AND skill IN (98, 109, 111, 759, 313, 113, 673, 115, 315, 137)", guid)
		var factionLang uint32
		if teamForRace(race) == 0 {
			factionLang = 98 // Common
		} else {
			factionLang = 109 // Orcish
		}
		_, _ = cdb.ExecContext(ctx, "INSERT INTO character_skills (guid, skill, value, max) VALUES (?, ?, 300, 300)", guid, factionLang)
		var racialSkill uint32
		switch race {
		case 3: // Dwarf
			racialSkill = 111
		case 11: // Draenei
			racialSkill = 759
		case 7: // Gnome
			racialSkill = 313
		case 4: // Night Elf
			racialSkill = 113
		case 5: // Undead
			racialSkill = 673
		case 6: // Tauren
			racialSkill = 115
		case 8: // Troll
			racialSkill = 315
		case 10: // Blood Elf
			racialSkill = 137
		}
		if racialSkill != 0 {
			_, _ = cdb.ExecContext(ctx, "INSERT INTO character_skills (guid, skill, value, max) VALUES (?, ?, 300, 300)", guid, racialSkill)
		}
	}

	buf := protocol.NewBuffer(17 + len(newName))
	buf.WriteU8(0) // RESPONSE_SUCCESS
	buf.WriteU64(guid)
	buf.WriteCString(newName)
	buf.WriteU8(gender)
	buf.WriteU8(skin)
	buf.WriteU8(face)
	buf.WriteU8(hairStyle)
	buf.WriteU8(hairColor)
	buf.WriteU8(facialHair)
	buf.WriteU8(race)
	_ = s.write(uint16(protocol.OpcodeSMSG_CHAR_FACTION_CHANGE), buf.Bytes(), true)
	return true
}

// accountSkipRacemaskCheck reports whether the session bypasses the
// CONFIG_CHARACTER_CREATING_DISABLED_RACEMASK gate via
// RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RACEMASK
// (CharacterHandler.cpp:1695-1702); used by both race and faction
// change handlers, which share the C++ callback.
func (s *session) accountSkipRacemaskCheck(ctx context.Context) bool {
	skip := false
	if s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
		var permErr error
		skip, permErr = accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionSkipCheckCharacterCreationRacemask)
		if permErr != nil {
			skip = false
		}
	}
	return skip
}

// handleCharFactionChange processes CMSG_CHAR_FACTION_CHANGE (0x4D9).
// Reference: WorldSession::HandleCharFactionOrRaceChange (CharacterHandler.cpp:1616).
// Wire order (:1635-1642): guid, name, gender, skin, hairColor, hairStyle,
// facialHair, face, race — the Go parse previously read face/hair fields scrambled.
func (s *session) handleCharFactionChange(ctx context.Context, payload []byte) bool {
	if len(payload) < 16 {
		return true
	}
	r := protocol.NewReader(payload)
	guid, _ := r.ReadU64()
	// Faction-changing another account's character is a cheat: C++ kicks the
	// session (CharacterHandler.cpp:1622-1630).
	store := s.server.CharactersStore
	if store == nil || store.DB == nil {
		return true
	}
	var legit int
	if err := store.DB.QueryRowContext(ctx, "SELECT 1 FROM characters WHERE guid = ? AND account = ?", guid, s.accountID).Scan(&legit); err != nil {
		s.debug("faction change cheat attempt", "guid", guid)
		s.kickSession(s)
		return true
	}
	newName, _ := r.ReadCString()
	gender, _ := r.ReadU8()
	skin, _ := r.ReadU8()
	hairColor, _ := r.ReadU8()
	hairStyle, _ := r.ReadU8()
	facialHair, _ := r.ReadU8()
	face, _ := r.ReadU8()
	race, _ := r.ReadU8()

	cdb := store.DB
	{
		var atLogin uint64
		var oldRace, class uint8
		var oldName string
		var level uint8
		var knownTitles sql.NullString
		if err := cdb.QueryRowContext(ctx, "SELECT at_login, race, class, name, level, knownTitles FROM characters WHERE guid = ? AND account = ?", guid, s.accountID).Scan(&atLogin, &oldRace, &class, &oldName, &level, &knownTitles); err != nil {
			buf := protocol.NewBuffer(1)
			buf.WriteU8(charCreateError)
			_ = s.write(uint16(protocol.OpcodeSMSG_CHAR_FACTION_CHANGE), buf.Bytes(), true)
			return true
		}
		// Failures answer the u8 code alone; success appends guid/name/appearance
		// (SendCharFactionChange, CharacterHandler.cpp:2189-2206).
		sendFactionChange := func(code uint8) bool {
			buf := protocol.NewBuffer(1)
			buf.WriteU8(code)
			_ = s.write(uint16(protocol.OpcodeSMSG_CHAR_FACTION_CHANGE), buf.Bytes(), true)
			return true
		}
		// sObjectMgr->GetPlayerInfo(race, class): the race/class combination must
		// exist in playercreateinfo (CharacterHandler.cpp:1659-1663).
		if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			var comboOK int
			if err := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT 1 FROM playercreateinfo WHERE race = ? AND class = ? LIMIT 1", race, class).Scan(&comboOK); err != nil {
				return sendFactionChange(charCreateError)
			}
		}
		// usedLoginFlag = AT_LOGIN_CHANGE_FACTION (CharacterHandler.cpp:1681-1685).
		if atLogin&atLoginChangeFaction == 0 {
			return sendFactionChange(charCreateError)
		}
		newTeam := teamForRace(race)
		// Faction change must swap to the opposite faction team
		// (CharacterHandler.cpp:1687) — ahead of the name arms, == C++ order.
		if teamForRace(oldRace) == newTeam {
			return sendFactionChange(charCreateCharacterSwapFaction)
		}
		// CONFIG_CHARACTER_CREATING_DISABLED_RACEMASK
		// (CharacterHandler.cpp:1695-1702): gated on
		// RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RACEMASK; mirrors the
		// char-create mask check.
		if !s.accountSkipRacemaskCheck(ctx) && s.server.Config.CharacterCreatingDisabledRaceMask&(uint32(1)<<(race-1)) != 0 {
			return sendFactionChange(charCreateError)
		}
		// HandleCharFactionOrRaceChangeCallback (CharacterHandler.cpp:1704):
		// PreventRenameCharacterOnCustomization (default false) rejects any
		// change-time rename with CHAR_NAME_FAILURE; C++ compares the raw
		// packet name to the character cache name before normalization.
		if s.server.Config.PreventRenameCharacterOnCustomization && newName != oldName {
			return sendFactionChange(charNameFailure)
		}
		// normalizePlayerName (CharacterHandler.cpp:1709-1713): empty or
		// invalid-UTF-8 answers CHAR_NAME_NO_NAME.
		if !utf8.ValidString(newName) {
			return sendFactionChange(charNameNoName)
		}
		newName = normalizePlayerName(newName)
		if newName == "" {
			return sendFactionChange(charNameNoName)
		}
		// ObjectMgr::CheckPlayerName (CharacterHandler.cpp:1715-1719): the
		// specific ResponseCode rides back (TOO_LONG, TOO_SHORT,
		// MIXED_LANGUAGES, THREE_CONSECUTIVE) — the same checkPlayerName the
		// rename/customize handlers use.
		if code := s.checkPlayerName(newName); code != 0 {
			return sendFactionChange(code)
		}
		// IsReservedName arm (CharacterHandler.cpp:1722-1726): gated on
		// RBAC_PERM_SKIP_CHECK_CHARACTER_CREATION_RESERVEDNAME; answers
		// CHAR_NAME_RESERVED (95) on the normalized name == C++ order.
		if !s.skipReservedNameCheck {
			var reserved int
			if err := cdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM reserved_name WHERE name = ?", strings.ToLower(newName)).Scan(&reserved); err == nil && reserved > 0 {
				return sendFactionChange(charNameReserved)
			}
		}
		// Name already taken by another character
		// (CharacterHandler.cpp:1729-1736, CHAR_CREATE_NAME_IN_USE).
		var takenBy uint64
		if err := cdb.QueryRowContext(ctx, "SELECT guid FROM characters WHERE name = ?", newName).Scan(&takenBy); err == nil && takenBy != guid {
			return sendFactionChange(charCreateNameInUse)
		}
		// Arena team captain cannot faction change
		// (CharacterHandler.cpp:1738-1742, CHAR_CREATE_CHARACTER_ARENA_LEADER).
		var isCaptain int
		if err := cdb.QueryRowContext(ctx, "SELECT 1 FROM arena_team WHERE captainGuid = ?", uint32(guid)).Scan(&isCaptain); err == nil {
			return sendFactionChange(charCreateCharacterArenaLeader)
		}

		// Player::OfflineResurrect (Player.cpp:4801-4808): drop the corpse and
		// queue AT_LOGIN_RESURRECT (OR'd into at_login below,
		// CharacterHandler.cpp:1763-1769).
		_, _ = cdb.ExecContext(ctx, "DELETE FROM corpse WHERE guid = ?", guid)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_declinedname WHERE guid = ?", guid)

		// Set capital city homebind and world coordinates (CharacterHandler.cpp:1907-1925)
		var spawnMap, spawnZone int64
		var spawnX, spawnY, spawnZ, spawnO float64
		if newTeam == 0 { // Alliance -> Stormwind City
			spawnMap, spawnZone = 0, 1519
			spawnX, spawnY, spawnZ, spawnO = -8867.68, 673.373, 97.9034, 0.0
		} else { // Horde -> Orgrimmar
			spawnMap, spawnZone = 1, 1637
			spawnX, spawnY, spawnZ, spawnO = 1633.33, -4439.11, 15.7588, 0.0
		}

		// CharacterHandler.cpp:1900-1918: C++ deletes and re-inserts the
		// homebind row (CHAR_DEL_PLAYER_HOMEBIND + CHAR_INS_PLAYER_HOMEBIND),
		// so a missing row is recreated, not silently skipped.
		_, _ = cdb.ExecContext(ctx, `INSERT INTO character_homebind (guid, mapId, zoneId, posX, posY, posZ) VALUES (?, ?, ?, ?, ?, ?)
			ON DUPLICATE KEY UPDATE mapId = VALUES(mapId), zoneId = VALUES(zoneId), posX = VALUES(posX), posY = VALUES(posY), posZ = VALUES(posZ)`,
			guid, spawnMap, spawnZone, spawnX, spawnY, spawnZ)
		_, err := cdb.ExecContext(ctx, fmt.Sprintf("UPDATE characters SET name = ?, gender = ?, skin = ?, face = ?, hairStyle = ?, hairColor = ?, facialStyle = ?, race = ?, map = ?, zone = ?, position_x = ?, position_y = ?, position_z = ?, orientation = ?, trans_x = 0, trans_y = 0, trans_z = 0, transguid = 0, cinematic = 1, at_login = (at_login | %d) & ~%d WHERE guid = ?", atLoginResurrect, atLoginChangeFaction),
			newName, gender, skin, face, hairStyle, hairColor, facialHair, race, spawnMap, spawnZone, spawnX, spawnY, spawnZ, spawnO, guid)
		if err != nil {
			_, _ = cdb.ExecContext(ctx, "UPDATE characters SET name = ?, gender = ?, skin = ?, face = ?, hairStyle = ?, hairColor = ?, facialStyle = ?, race = ? WHERE guid = ?",
				newName, gender, skin, face, hairStyle, hairColor, facialHair, race, guid)
		}

		// Delete all flypaths and rebuild the faction taximask when above
		// level 7 (CharacterHandler.cpp:1842-1881): the stream writes exactly
		// 12 words — numFullTaximasks = min(level/7, 11) faction-mask words,
		// the rest zeroed. The death-knight extra mask is cast through uint8
		// (uint8 deathKnightExtraNode, CharacterHandler.cpp:1856), so only
		// its low 8 bits survive the OR — DK flight nodes at bit >= 8 (Ebon
		// Hold 315, Shadow Vault 333) are silently dropped in C++.
		_, _ = cdb.ExecContext(ctx, "UPDATE characters SET taxi_path = '' WHERE guid = ?", guid)
		if level > 7 && s.server != nil && s.server.Data != nil {
			factionMask, terr := s.server.Data.FactionTaxiMask(newTeam == 1, false)
			var dkMask [14]uint32
			var derr error
			if class == classDeathKnight {
				dkMask, derr = s.server.Data.DeathKnightTaxiMask()
			}
			if terr == nil && (class != classDeathKnight || derr == nil) {
				numFull := int(level) / 7
				if numFull > 11 {
					numFull = 11
				}
				parts := make([]string, 12)
				for i := range parts {
					var word uint32
					if i < numFull {
						word = factionMask[i]
						if class == classDeathKnight {
							word |= uint32(uint8(dkMask[i]))
						}
					}
					parts[i] = strconv.FormatUint(uint64(word), 10)
				}
				_, _ = cdb.ExecContext(ctx, "UPDATE characters SET taximask = ? WHERE guid = ?", strings.Join(parts, " "), guid)
			}
		}

		// Reset guild (CharacterHandler.cpp:1884-1891): gated on
		// !CONFIG_ALLOW_TWO_SIDE_INTERACTION_GUILD. An offline non-leader
		// member is erased like Guild::DeleteMember's _DeleteMemberFromDB; a
		// leader crowns the lowest-rank remaining member
		// (Guild::_SetLeaderGUID, Guild.cpp:2521) or disbands when alone
		// (Guild.cpp:2285-2302). Player::LeaveAllArenaTeams
		// (Player.cpp:21461) erases the member rows — the arena-captain gate
		// above guarantees the character is never a captain here.
		if !s.server.Config.AllowTwoSideInteractionGuild {
			var changeGuildID, changeLeaderGUID int64
			if gerr := cdb.QueryRowContext(ctx, `SELECT gm.guildid, g.leaderguid FROM guild_member AS gm
				JOIN guild AS g ON g.guildid = gm.guildid WHERE gm.guid = ? LIMIT 1`, guid).Scan(&changeGuildID, &changeLeaderGUID); gerr == nil && changeGuildID != 0 {
				if uint64(changeLeaderGUID) == guid {
					var newLeader int64
					if lerr := cdb.QueryRowContext(ctx, "SELECT guid FROM guild_member WHERE guildid = ? AND guid != ? ORDER BY rank ASC LIMIT 1", changeGuildID, guid).Scan(&newLeader); lerr == nil && newLeader != 0 {
						_, _ = cdb.ExecContext(ctx, "UPDATE guild_member SET rank = 0 WHERE guildid = ? AND guid = ?", changeGuildID, newLeader)
						_, _ = cdb.ExecContext(ctx, "UPDATE guild SET leaderguid = ? WHERE guildid = ?", newLeader, changeGuildID)
						_, _ = cdb.ExecContext(ctx, "DELETE FROM guild_member WHERE guid = ?", guid)
					} else {
						execGuildDisband(ctx, cdb, changeGuildID)
					}
				} else {
					_, _ = cdb.ExecContext(ctx, "DELETE FROM guild_member WHERE guid = ?", guid)
				}
			}
			leaveAllArenaTeams(ctx, s.server, cdb, guid)
		}

		// Delete friends list and social interactions: only when the account
		// lacks RBAC_PERM_TWO_SIDE_ADD_FRIEND (CharacterHandler.cpp:1898-1906).
		twoSideFriend := false
		if s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
			var permErr error
			twoSideFriend, permErr = accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionTwoSideAddFriend)
			if permErr != nil {
				twoSideFriend = false
			}
		}
		if !twoSideFriend {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM character_social WHERE guid = ? OR friend = ?", guid, guid)
		}

		// Delete all active quests in progress (CharacterHandler.cpp:1959)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_queststatus WHERE guid = ?", guid)

		// Dual-DB conversion tables in WorldStore.DB
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			wdb := s.server.WorldStore.DB

			type idPair struct {
				oldID, newID uint32
			}

			// 1. Spell conversion (player_factionchange_spells)
			var spellPairs []idPair
			sRows, err := wdb.QueryContext(ctx, "SELECT alliance_id, horde_id FROM player_factionchange_spells")
			if err == nil {
				for sRows.Next() {
					var aID, hID uint32
					if err := sRows.Scan(&aID, &hID); err == nil {
						if newTeam == 0 {
							spellPairs = append(spellPairs, idPair{oldID: hID, newID: aID})
						} else {
							spellPairs = append(spellPairs, idPair{oldID: aID, newID: hID})
						}
					}
				}
				sRows.Close()
				for _, pair := range spellPairs {
					_, _ = cdb.ExecContext(ctx, "DELETE FROM character_spell WHERE spell = ? AND guid = ?", pair.newID, guid)
					_, _ = cdb.ExecContext(ctx, "UPDATE character_spell SET spell = ? WHERE spell = ? AND guid = ?", pair.newID, pair.oldID, guid)
				}
			}

			// 2. Item conversion (player_factionchange_items)
			var itemPairs []idPair
			iRows, err := wdb.QueryContext(ctx, "SELECT alliance_id, horde_id FROM player_factionchange_items")
			if err == nil {
				for iRows.Next() {
					var aID, hID uint32
					if err := iRows.Scan(&aID, &hID); err == nil {
						if newTeam == 0 {
							itemPairs = append(itemPairs, idPair{oldID: hID, newID: aID})
						} else {
							itemPairs = append(itemPairs, idPair{oldID: aID, newID: hID})
						}
					}
				}
				iRows.Close()
				for _, pair := range itemPairs {
					_, _ = cdb.ExecContext(ctx, "UPDATE item_instance SET itemEntry = ? WHERE itemEntry = ? AND guid IN (SELECT item FROM character_inventory WHERE guid = ?)", pair.newID, pair.oldID, guid)
				}
			}

			// 3. Quest conversion (rewarded quests, player_factionchange_quests)
			var questPairs []idPair
			qRows, err := wdb.QueryContext(ctx, "SELECT alliance_id, horde_id FROM player_factionchange_quests")
			if err == nil {
				for qRows.Next() {
					var aID, hID uint32
					if err := qRows.Scan(&aID, &hID); err == nil {
						if newTeam == 0 {
							questPairs = append(questPairs, idPair{oldID: hID, newID: aID})
						} else {
							questPairs = append(questPairs, idPair{oldID: aID, newID: hID})
						}
					}
				}
				qRows.Close()
				for _, pair := range questPairs {
					_, _ = cdb.ExecContext(ctx, "DELETE FROM character_queststatus_rewarded WHERE quest = ? AND guid = ?", pair.newID, guid)
					_, _ = cdb.ExecContext(ctx, "UPDATE character_queststatus_rewarded SET quest = ? WHERE quest = ? AND guid = ?", pair.newID, pair.oldID, guid)
				}
			}

			// 4. Achievement conversion (player_factionchange_achievement)
			var achPairs []idPair
			aRows, err := wdb.QueryContext(ctx, "SELECT alliance_id, horde_id FROM player_factionchange_achievement")
			if err == nil {
				for aRows.Next() {
					var aID, hID uint32
					if err := aRows.Scan(&aID, &hID); err == nil {
						if newTeam == 0 {
							achPairs = append(achPairs, idPair{oldID: hID, newID: aID})
						} else {
							achPairs = append(achPairs, idPair{oldID: aID, newID: hID})
						}
					}
				}
				aRows.Close()
				for _, pair := range achPairs {
					_, _ = cdb.ExecContext(ctx, "DELETE FROM character_achievement WHERE achievement = ? AND guid = ?", pair.newID, guid)
					_, _ = cdb.ExecContext(ctx, "UPDATE character_achievement SET achievement = ? WHERE achievement = ? AND guid = ?", pair.newID, pair.oldID, guid)
				}
			}

			// 5. Reputation conversion (player_factionchange_reputations)
			var repPairs []idPair
			rRows, err := wdb.QueryContext(ctx, "SELECT alliance_id, horde_id FROM player_factionchange_reputations")
			if err == nil {
				for rRows.Next() {
					var aID, hID uint32
					if err := rRows.Scan(&aID, &hID); err == nil {
						if newTeam == 0 {
							repPairs = append(repPairs, idPair{oldID: hID, newID: aID})
						} else {
							repPairs = append(repPairs, idPair{oldID: aID, newID: hID})
						}
					}
				}
				rRows.Close()
			}
			// If table is empty, use standard racial defaults
			if len(repPairs) == 0 {
				defaults := [][2]uint32{
					{72, 76},   // Stormwind <-> Orgrimmar
					{47, 81},   // Ironforge <-> Thunder Bluff
					{69, 530},  // Darnassus <-> Darkspear Trolls
					{54, 68},   // Gnomeregan <-> Undercity
					{930, 911}, // Exodar <-> Silvermoon City
				}
				for _, d := range defaults {
					if newTeam == 0 {
						repPairs = append(repPairs, idPair{oldID: d[1], newID: d[0]})
					} else {
						repPairs = append(repPairs, idPair{oldID: d[0], newID: d[1]})
					}
				}
			}
			for _, pair := range repPairs {
				var standing int32
				err := cdb.QueryRowContext(ctx, "SELECT standing FROM character_reputation WHERE faction = ? AND guid = ?", pair.oldID, guid).Scan(&standing)
				if err == nil {
					// CharacterHandler.cpp:2035-2057: the swap preserves the
					// final reputation — the stored delta is re-based from
					// the old faction's base standing (old race/class) to
					// the new faction's base standing (new race/class), via
					// ObjectMgr::GetBaseReputationOf.
					newDBRep := standing
					if s.server != nil && s.server.Data != nil {
						if oldRep, found, rerr := s.server.Data.Reputation(pair.oldID, oldRace, class); rerr == nil && found {
							if newRep, found2, rerr2 := s.server.Data.Reputation(pair.newID, race, class); rerr2 == nil && found2 {
								newDBRep = standing + oldRep.BaseStanding - newRep.BaseStanding
							}
						}
					}
					_, _ = cdb.ExecContext(ctx, "DELETE FROM character_reputation WHERE faction = ? AND guid = ?", pair.newID, guid)
					_, _ = cdb.ExecContext(ctx, "UPDATE character_reputation SET faction = ?, standing = ? WHERE faction = ? AND guid = ?", pair.newID, newDBRep, pair.oldID, guid)
				}
			}
		}

		// Mark all rewarded quests as "active" (CharacterHandler.cpp:1968),
		// then disable old-faction specific quests (:1971-2002): rewarded
		// quests whose AllowableRaces exclude the new team's race mask go
		// inactive.
		_, _ = cdb.ExecContext(ctx, "UPDATE character_queststatus_rewarded SET active = 1 WHERE guid = ?", guid)
		if s.server != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			newRaceMask := uint32(raceMaskAlliance) // RACEMASK_ALLIANCE (SharedDefines.h:118)
			if newTeam == 1 {
				newRaceMask = uint32(raceMaskHorde) // RACEMASK_HORDE
			}
			if qtRows, qterr := s.server.WorldStore.DB.QueryContext(ctx, "SELECT ID, AllowableRaces FROM quest_template"); qterr == nil {
				for qtRows.Next() {
					var questID, allowRaces uint32
					if qtRows.Scan(&questID, &allowRaces) == nil && allowRaces&newRaceMask == 0 {
						_, _ = cdb.ExecContext(ctx, "UPDATE character_queststatus_rewarded SET active = 0 WHERE quest = ? AND guid = ?", questID, guid)
					}
				}
				qtRows.Close()
			}
		}

		// Title conversion (CharacterHandler.cpp:2094-2135): the knownTitles
		// bitfield swaps each old-faction title bit for its new-faction
		// counterpart via player_factionchange_titles + CharTitles MaskID,
		// and the chosen title is reset
		// (CHAR_RES_CHAR_TITLES_FACTION_CHANGE).
		if knownTitles.Valid && strings.TrimSpace(knownTitles.String) != "" && s.server != nil && s.server.Data != nil && s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
			const knownTitleWords = 6 // KNOWN_TITLES_SIZE*2 (Player.h:410)
			titleMasks := make([]uint32, knownTitleWords)
			for i, tok := range strings.Fields(knownTitles.String) {
				if i >= knownTitleWords {
					break
				}
				if v, perr := strconv.ParseUint(tok, 10, 32); perr == nil {
					titleMasks[i] = uint32(v)
				}
			}
			if titleRows, tterr := s.server.WorldStore.DB.QueryContext(ctx, "SELECT alliance_id, horde_id FROM player_factionchange_titles"); tterr == nil {
				convertedPairs := 0
				for titleRows.Next() {
					var allianceID, hordeID uint32
					if titleRows.Scan(&allianceID, &hordeID) != nil {
						continue
					}
					aTitle, aFound, aerr := s.server.Data.CharTitle(allianceID)
					hTitle, hFound, herr := s.server.Data.CharTitle(hordeID)
					if aerr != nil || herr != nil || !aFound || !hFound {
						continue
					}
					convertedPairs++
					oldBit, newBit := aTitle.MaskID, hTitle.MaskID
					if newTeam == 0 { // Alliance: horde bit -> alliance bit
						oldBit, newBit = hTitle.MaskID, aTitle.MaskID
					}
					if oldBit/32 < knownTitleWords && newBit/32 < knownTitleWords &&
						titleMasks[oldBit/32]&(uint32(1)<<(oldBit%32)) != 0 {
						titleMasks[oldBit/32] &^= uint32(1) << (oldBit % 32)
						titleMasks[newBit/32] |= uint32(1) << (newBit % 32)
					}
				}
				titleRows.Close()
				if convertedPairs > 0 {
					var sb strings.Builder
					for _, m := range titleMasks {
						sb.WriteString(strconv.FormatUint(uint64(m), 10))
						sb.WriteByte(' ')
					}
					_, _ = cdb.ExecContext(ctx, "UPDATE characters SET knownTitles = ? WHERE guid = ?", sb.String(), guid)
					_, _ = cdb.ExecContext(ctx, "UPDATE characters SET chosenTitle = 0 WHERE guid = ?", guid)
				}
			}
		}

		// 6. Language skills switch (CharacterHandler.cpp:1787-1840)
		_, _ = cdb.ExecContext(ctx, "DELETE FROM character_skills WHERE guid = ? AND skill IN (98, 109, 111, 759, 313, 113, 673, 115, 315, 137)", guid)
		if newTeam == 0 {
			_, _ = cdb.ExecContext(ctx, "INSERT INTO character_skills (guid, skill, value, max) VALUES (?, 98, 300, 300)", guid) // Common
		} else {
			_, _ = cdb.ExecContext(ctx, "INSERT INTO character_skills (guid, skill, value, max) VALUES (?, 109, 300, 300)", guid) // Orcish
		}
		var racialSkill uint32
		switch race {
		case 3: // Dwarf
			racialSkill = 111
		case 11: // Draenei
			racialSkill = 759
		case 7: // Gnome
			racialSkill = 313
		case 4: // Night Elf
			racialSkill = 113
		case 5: // Undead
			racialSkill = 673
		case 6: // Tauren
			racialSkill = 115
		case 8: // Troll
			racialSkill = 315
		case 10: // Blood Elf
			racialSkill = 137
		}
		if racialSkill != 0 {
			_, _ = cdb.ExecContext(ctx, "INSERT INTO character_skills (guid, skill, value, max) VALUES (?, ?, 300, 300)", guid, racialSkill)
		}

		// 7. Update in-memory player state if active
		if s.player != nil && s.playerGUID == guid {
			s.player.Race = race
			s.player.Gender = gender
			s.player.Name = newName
			s.player.Skin = skin
			s.player.Face = face
			s.player.HairStyle = hairStyle
			s.player.HairColor = hairColor
			s.player.FacialStyle = facialHair
			s.player.Map = uint32(spawnMap)
			s.player.Zone = uint32(spawnZone)
			s.player.X = float32(spawnX)
			s.player.Y = float32(spawnY)
			s.player.Z = float32(spawnZ)
			s.player.Orientation = normalizeOrientation(float32(spawnO))
			s.sendPlayerUpdate()
		}
	}

	buf := protocol.NewBuffer(17 + len(newName))
	buf.WriteU8(0) // RESPONSE_SUCCESS
	buf.WriteU64(guid)
	buf.WriteCString(newName)
	buf.WriteU8(gender)
	buf.WriteU8(skin)
	buf.WriteU8(face)
	buf.WriteU8(hairStyle)
	buf.WriteU8(hairColor)
	buf.WriteU8(facialHair)
	buf.WriteU8(race)
	_ = s.write(uint16(protocol.OpcodeSMSG_CHAR_FACTION_CHANGE), buf.Bytes(), true)
	return true
}

// handleCompleteMovie processes CMSG_COMPLETE_MOVIE (0x465).
// Reference: WorldSession::HandleCompleteMovie (MiscHandler.cpp:969).
func (s *session) handleCompleteMovie(ctx context.Context, payload []byte) bool {
	if s.player == nil || s.player.Movie == 0 {
		return true
	}
	s.player.Movie = 0
	// No OnMovieComplete consumer: no script implements it in the C++ tree, so the
	// sScriptMgr->OnMovieComplete arm (MiscHandler.cpp:969-975) has no bridge target.
	s.debug("movie completed", "account", s.accountName)
	return true
}

// handleComplain processes CMSG_COMPLAIN (0x3C7).
// Reference: WorldSession::HandleComplainOpcode (MiscHandler.cpp:1151).
func (s *session) handleComplain(ctx context.Context, payload []byte) bool {
	r := protocol.NewReader(payload)
	spamType, err := r.ReadU8()
	if err != nil {
		return true
	}
	spammerGUID, err := r.ReadPackedGUID()
	if err != nil {
		return true
	}
	var unk1, unk2, unk3, unk4 uint32
	var description string
	switch spamType {
	case 0: // mail spam: const 0, mail id, const 0 (MiscHandler.cpp:1165)
		if unk1, err = r.ReadU32(); err != nil {
			return true
		}
		if unk2, err = r.ReadU32(); err != nil {
			return true
		}
		if unk3, err = r.ReadU32(); err != nil {
			return true
		}
	case 1: // chat spam: language, message type, channel id, time, description (MiscHandler.cpp:1171)
		if unk1, err = r.ReadU32(); err != nil {
			return true
		}
		if unk2, err = r.ReadU32(); err != nil {
			return true
		}
		if unk3, err = r.ReadU32(); err != nil {
			return true
		}
		if unk4, err = r.ReadU32(); err != nil {
			return true
		}
		if description, err = r.ReadCString(); err != nil {
			return true
		}
	}
	s.debug("report spam", "account", s.accountName, "type", spamType, "spammer", spammerGUID,
		"unk1", unk1, "unk2", unk2, "unk3", unk3, "unk4", unk4, "message", description)
	buf := protocol.NewBuffer(1)
	buf.WriteU8(0) // complain result: 0 = complaint received
	return s.write(uint16(protocol.OpcodeSMSG_COMPLAIN_RESULT), buf.Bytes(), true) == nil
}

const (
	logoutDelay                 = 20 * time.Second
	playerFlagResting           = uint32(0x00000020)
	unitFlagSilenced            = uint32(0x00002000)
	unitFlagPacified            = uint32(0x00020000)
	unitFlagNonAttackable2      = uint32(0x00010000) // UNIT_FLAG_NON_ATTACKABLE_2 (UnitDefines.h:140)
	unitFlagTaxiFlight          = uint32(0x00100000) // UNIT_FLAG_TAXI_FLIGHT (UnitDefines.h:144)
	unitFlagNotSelectable       = uint32(0x02000000) // UNIT_FLAG_NOT_SELECTABLE (UnitDefines.h:149)
	unitFlagStunned             = uint32(0x00040000)
	unitFlagConfused            = uint32(0x00400000)
	unitFlagFleeing             = uint32(0x00800000)
	unitFlagDisarmed            = uint32(0x00200000) // UNIT_FLAG_DISARMED (UnitDefines.h:145)
	unitFlagRemoveClientControl = uint32(0x00000004) // UNIT_FLAG_REMOVE_CLIENT_CONTROL (UnitDefines.h:126)
)

func (s *session) setRooted(root bool) {
	if s.player == nil {
		return
	}
	// The script/vehicle/sit entry owns the rootedByScript marker (see
	// setRootedPlayer): a script-held root survives an aura unroot, and
	// an aura unroot never clears a script-held root.
	s.rootedByScript = root
	s.setRootedPlayer(root)
}

// canFreeMoveForLogout is Unit::CanFreeMove (Unit.cpp:9533-9537) for
// the logout sit/root/stun-flag legs (MiscHandler.cpp:446/472): no
// CONFUSED/FLEEING/IN_FLIGHT/ROOT/STUNNED/DISTRACTED state (live
// auras/flags plus the script mask; player DISTRACTED has no live
// model) and an empty owner GUID. The vehicle check is extra vs
// C++ (its ROOT state covers it there; the Go rooted slot may not
// latch for a passenger). ignoreLogoutLock is the cancel leg: the
// logout countdown's own root/stun-flag must not block the clear,
// so that branch reads the aura legs only.
func (s *session) canFreeMoveForLogout(ignoreLogoutLock bool) bool {
	if s == nil || s.player == nil || s.inFlight || s.player.VehicleGUID != 0 || s.player.SummonedByGUID != 0 ||
		s.player.UnitFlags&(unitFlagConfused|unitFlagFleeing) != 0 ||
		s.scriptUnitState&unitStateCanFreeMoveMask != 0 ||
		s.hasAuraType(spellAuraConfuse) || s.hasAuraType(spellAuraFear) {
		return false
	}
	if ignoreLogoutLock {
		return !s.hasAuraType(spellAuraRoot) && !s.hasAuraType(spellAuraStun)
	}
	return !s.rooted && s.player.UnitFlags&unitFlagStunned == 0 &&
		!s.hasAuraType(spellAuraRoot) && !s.hasAuraType(spellAuraStun)
}

func playerLogoutDecision(inCombat, resting, inFlight, instantPermission, falling, dueling bool) (uint32, bool) {
	instant := (resting && !inCombat) || inFlight || instantPermission
	reason := uint32(0)
	if inCombat && !resting {
		reason = 1
	} else if falling {
		reason = 3
	} else if dueling {
		reason = 2
	}
	return reason, instant
}

func (s *session) handleLogoutRequest(ctx context.Context) bool {
	if !s.playerLoaded {
		return true
	}
	s.releaseActiveLoot()
	inCombat := s.attackTarget != 0 || (s.player != nil && s.player.UnitFlags&unitFlagInCombat != 0)
	resting := s.player != nil && s.player.PlayerFlags&playerFlagResting != 0
	instantLogoutPermission := false
	if s.server != nil && s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
		var permissionErr error
		instantLogoutPermission, permissionErr = accountHasPermission(ctx, s.server.AuthStore.DB, s.accountID, s.server.RealmID, s.security, permissionInstantLogout)
		if permissionErr != nil {
			s.debug("logout permission lookup failed", "account", s.accountName, "permission", permissionInstantLogout, "error", permissionErr)
			instantLogoutPermission = false
		}
	}
	reason, instant := playerLogoutDecision(inCombat, resting, s.inFlight, instantLogoutPermission, s.isFalling, s.duelPartner != 0 || s.hasAura(9454))
	if reason != 0 {
		s.logoutAt = time.Time{}
		response := protocol.NewBuffer(5)
		response.WriteU32(reason)
		if instant {
			response.WriteU8(1)
		} else {
			response.WriteU8(0)
		}
		_ = s.write(uint16(protocol.OpcodeSMSG_LOGOUT_RESPONSE), response.Bytes(), true)
		return true
	}
	response := protocol.NewBuffer(5)
	response.WriteU32(0) // reason 0 = OK
	if instant {
		response.WriteU8(1)
	} else {
		response.WriteU8(0)
	}
	if err := s.write(uint16(protocol.OpcodeSMSG_LOGOUT_RESPONSE), response.Bytes(), true); err != nil {
		return false
	}
	if instant {
		if err := s.completeLogout(ctx); err != nil {
			s.debug("player logout failed", "account", s.accountName, "error", err)
		}
		return true
	}
	s.logoutAt = time.Now().Add(logoutDelay)

	// Reference MiscHandler.cpp:446-453:
	// SetStandState(UNIT_STAND_STATE_SIT), SetRooted(true), SetFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_STUNNED)
	if s.canFreeMoveForLogout(s.logoutFlagsApplied) {
		if s.player.StandState == 0 { // UNIT_STAND_STATE_STAND
			s.setStandState(1) // UNIT_STAND_STATE_SIT
		}
		s.player.UnitFlags |= unitFlagStunned
		s.setRooted(true)
		s.logoutFlagsApplied = true
		s.sendPlayerUpdate()
	}

	s.debug("player logout pending", "account", s.accountName, "delay_seconds", int(logoutDelay/time.Second))
	return true
}

func (s *session) handleLogoutCancel() bool {
	if !s.playerLoaded {
		return true
	}
	s.logoutAt = time.Time{}
	ackErr := s.write(uint16(protocol.OpcodeSMSG_LOGOUT_CANCEL_ACK), nil, true)

	// Reference MiscHandler.cpp:471-483:
	// SetRooted(false), SetStandState(UNIT_STAND_STATE_STAND), RemoveFlag(UNIT_FIELD_FLAGS, UNIT_FLAG_STUNNED)
	if s.canFreeMoveForLogout(s.logoutFlagsApplied) {
		s.setStandState(0) // UNIT_STAND_STATE_STAND
		s.player.UnitFlags &^= unitFlagStunned
		s.setRooted(false)
		s.sendPlayerUpdate()
	}
	s.logoutFlagsApplied = false

	s.debug("player logout cancelled", "account", s.accountName)
	return ackErr == nil
}

// handlePlayerLogout mirrors WorldSession::HandlePlayerLogoutOpcode, whose body
// is empty at the reference commit (MiscHandler.cpp:457): the client sends this
// packet when its own countdown finishes, but logout completion is already
// driven by the server-side pending-logout deadline, so the packet only needs
// to be consumed.
func (s *session) handlePlayerLogout() bool {
	return true
}

func (s *session) completeLogout(ctx context.Context) error {
	return s.completeLogoutWithPacket(ctx, true)
}

// repairStaleLogoutInstanceID resets the InstanceID a failed logout-loop
// transfer leaves on the fallback map: 0 on a continent, the battleground
// instance on a BG/arena map, and 0 on a dungeon map. A dungeon homebind
// keeps no instance here because no round persisted one for it; the next
// login re-derives a character/group bind for that map or creates a fresh
// instance, instead of taking the recovery relocation a stale ID forces.
func (s *session) repairStaleLogoutInstanceID() {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	mapEntry, found, err := s.server.Data.Map(s.player.Map)
	if err != nil || !found {
		return
	}
	if mapEntry.IsBattleground() || mapEntry.IsBattleArena() {
		s.player.InstanceID = s.bgData.InstanceID
		return
	}
	s.player.InstanceID = 0
}

// drainLogoutFarTeleport runs the HandleMoveWorldportAck loop of
// WorldSession::LogoutPlayer for a far teleport pending at logout time.
// It serves both C++ drain sites: the pre-logout loop
// (WorldSession.cpp:499-500) and the post-homebind loop
// (WorldSession.cpp:566-567), which drains a far teleport initiated
// during logout itself — the invalid-instance homebind teleport
// (WorldSession.cpp:540-542), a RepopAtGraveyard cross-map grave, or
// a battleground-leave entry-point teleport — before SaveToDB.
// Without the second call, an invalid-instance far teleport reached
// savePlayerState undrained: teleportTo already overwrote Map/coords
// at initiation while InstanceID is assigned only at the ack, so the
// save persisted homebind coords with the origin instance, and the
// pending flag stayed set on the logged-out session.
// WorldSession::LogoutPlayer (WorldSession.cpp:499-500, 566-567)
// finishes a pending far transfer before starting the logout:
// HandleMoveWorldportAck runs the worldport admission, so the
// logout save carries the destination map and instance instead
// of the destination coords with the origin instance (teleportTo
// overwrites Map/coords at initiation, completeWorldPort assigns
// InstanceID only at the ack). Without this, an expiry logout
// landing in the far-teleport window saved that mismatched pair
// and left farTeleportPending set on the logged-out session, so
// a lagged worldport ack after a fresh login could run the ack
// leg on the new player. A failed completion that leaves the
// transfer pending stops the loop rather than spinning: the ack
// leg clears the flag on every traced path, and a fallback
// homebind re-arms it for one more pass. A completion that fails
// WITHOUT re-arming (a packet-build, persist, or late-write
// failure after completeWorldPort assigned the new InstanceID)
// must not reach the logout save either: the save would claim a
// dungeon instance whose row and bind were never persisted, and
// the next login would recover to homebind instead of entering
// it. MovementHandler.cpp:122-126 (HandleMoveWorldportAck) sends
// that AddPlayerToMap-failure case to homebind, so the loop does
// the same: a far homebind teleport re-arms the loop for the
// homebind completion, and a same-map homebind teleport (the
// second failure round, when the player already stands on the
// homebind map) leaves the flag clear with homebind coords in
// nearTeleportDest, so the loop still terminates. An invalid
// homebind breaks out and saves as-is, the degenerate case the
// in-ack fallbackHomebind already leaves behind.
func (s *session) drainLogoutFarTeleport(ctx context.Context) {
	for s.farTeleportPending && s.player != nil {
		nearPendingBefore := s.nearTeleportPending
		nearDestBefore := s.nearTeleportDest
		if s.completeWorldPort(ctx) {
			// An ack that succeeds through its own near fallback to
			// homebind (a pre-assignment failure on the homebind map
			// itself, or a first-round failure whose destination IS
			// the homebind map) never assigned an instance for the
			// homebind map, so the InstanceID it leaves behind
			// belongs to another map: the loop exits on a success
			// return without ever running its consistency check.
			// The ack tail never lands a near teleport on a clean
			// completion, so a near destination that appears during
			// this ack is the fallback landing, not a leg.
			if s.nearTeleportPending && (!nearPendingBefore || s.nearTeleportDest.X != nearDestBefore.X || s.nearTeleportDest.Y != nearDestBefore.Y || s.nearTeleportDest.Z != nearDestBefore.Z || s.nearTeleportDest.Orientation != nearDestBefore.Orientation) {
				s.repairStaleLogoutInstanceID()
			}
			continue
		}
		if s.farTeleportPending {
			continue
		}
		// A non-dungeon save is consistent only when its InstanceID is
		// already the destination's: 0 on a continent, the battleground
		// instance on a BG/arena map (instances there already exist).
		// A pre-assignment failure leaves the ORIGIN instance on the
		// destination map instead, and the logout save would persist
		// that mismatched pair: the next login keeps it verbatim (the
		// login instance block runs only for dungeons), landing the
		// player in a phantom instance bucket invisible to the map's
		// other players, whose visibility filter keys on InstanceID.
		// A dungeon save always falls back: only a dungeon save can
		// claim an instance row that was never created.
		if s.server == nil || s.server.Data == nil {
			break
		}
		mapEntry, found, mapErr := s.server.Data.Map(s.player.Map)
		if mapErr != nil || !found {
			break
		}
		if !mapEntry.IsDungeon() {
			expectedInstanceID := uint32(0)
			if mapEntry.IsBattleground() || mapEntry.IsBattleArena() {
				expectedInstanceID = s.bgData.InstanceID
			}
			if s.player.InstanceID == expectedInstanceID {
				break
			}
		}
		if !s.validTrinityMapLocation(s.player.HomebindMap, s.player.HomebindX, s.player.HomebindY, s.player.HomebindZ, s.farTeleportOriginOrientation) {
			break
		}
		if !s.teleportTo(s.player.HomebindMap, s.player.HomebindX, s.player.HomebindY, s.player.HomebindZ, s.farTeleportOriginOrientation) {
			break
		}
		// A fallback that lands same-map is a near teleport: no
		// further ack round runs, so an InstanceID assigned for
		// the failed destination (or carried from the origin) would
		// otherwise persist on the homebind map. A far fallback
		// re-arms the loop and the next round governs instead.
		if !s.farTeleportPending {
			s.repairStaleLogoutInstanceID()
		}
	}
}

func (s *session) completeLogoutWithPacket(ctx context.Context, sendLogoutComplete bool) error {
	// A logout discards the pre-login requeue buffer: C++ drops the recv
	// queue with the session, and its recently-logout arm drops lag packets
	// rather than requeueing them for a later login.
	s.preLoginQueue = nil
	// WorldSession::LogoutPlayer (WorldSession.cpp:499-500) finishes a
	// pending far transfer before starting the logout; the second drain
	// below (WorldSession.cpp:566-567) covers teleports initiated during
	// logout itself. See drainLogoutFarTeleport.
	s.drainLogoutFarTeleport(ctx)

	// WorldSession::LogoutPlayer sets m_playerLogout after the first drain
	// loop (WorldSession.cpp:499-502) and clears it at :641, so the flag
	// covers the invalid-instance arm, the second drain and the save but
	// not teleports the first drain's fallbacks initiate. teleportTo
	// gates its transfer packets on it (Player.cpp:1763, 1847, 1875).
	s.loggingOut = true
	defer func() { s.loggingOut = false }()

	if !s.playerLoaded {
		s.clearActiveAuras()
		s.logoutAt = time.Time{}
		s.logoutFlagsApplied = false
		if s.accountID != 0 && !s.superseded && s.server != nil && s.server.AuthStore != nil && s.server.AuthStore.DB != nil {
			_, err := s.server.AuthStore.DB.ExecContext(ctx, "UPDATE account SET online = 0 WHERE id = ?", s.accountID)
			return err
		}
		return nil
	}
	s.worldReady.Store(false)
	// WorldSession::LogoutPlayer (WorldSession.cpp:577) clears the whisper
	// whitelist on logout: it is in-memory only.
	s.whisperWhiteList = nil
	s.stopSpellLifecycle()
	// Unit::RemoveFromWorld (Unit.cpp:9795-9796): a leaving unit's
	// dynamic objects are all removed, not just the current channel's.
	// The game-object half of those lines runs first in C++
	// (RemoveAllGameObjects, Unit.cpp:9795, ahead of RemoveAllDynObjects).
	if s.server != nil {
		s.server.removeAllGameObjectsByOwner(s.playerGUID)
		s.server.despawnAllCasterDynObjects(s.playerGUID)
	}
	s.stopTimedAchievements()
	s.stopPlayerCombat(ctx)
	// Player::RemoveFromWorld (Player.cpp:1970-1971): a logging-out player
	// releases its charm (StopCastingCharm) and its bind-sight viewpoint
	// (StopCastingBindSight) so no charmed unit is left behind and no
	// bind-sight aura lingers on the viewpoint target.
	s.stopCastingCharm(ctx)
	s.stopCastingBindSight()
	// Unit::RemoveFromWorld -> RemoveAllFollowers (Unit.cpp:9804,
	// :8890): creatures following/chasing the departing player lose
	// their target.
	if s.server != nil {
		s.server.removeAllFollowers(s.playerGUID)
	}
	// Player::CleanupsBeforeDelete (Player.cpp:1974): the logging-out
	// player's banked combo points are lost (ClearComboPoints), and so
	// are any points other players banked on the logging-out player
	// (ClearComboPointHolders).
	s.clearSessionComboPoints()
	if s.server != nil {
		s.server.clearComboPointHolders(s.playerGUID)
	}
	// WorldSession::LogoutPlayer (WorldSession.cpp:540-542): a player whose
	// instance is invalid is teleported to their homebind on logout. This
	// reads the pre-removal validity — C++ logout keeps the group membership,
	// so it runs before removeSessionFromGroup marks the dungeon arm.
	// A same-map homebind teleport still leaves the player being-teleported
	// at the save (the near semaphore clears only on the client's ack,
	// MovementHandler.cpp:226, which never arrives mid-logout), so
	// Player::SaveToDB takes its being-teleported branch (Player.cpp:19672-
	// 19690) and writes the destination with instance 0, not the origin
	// instance — the save must repair, not keep, the stale instance.
	if s.player != nil && !s.instanceValid && !sessionIsGameMaster(s) {
		sameMap := s.player.Map == s.player.HomebindMap
		if s.teleportTo(s.player.HomebindMap, s.player.HomebindX, s.player.HomebindY, s.player.HomebindZ, s.player.Orientation) && sameMap {
			s.repairStaleLogoutInstanceID()
		}
	}
	// No ClearAllReactives on logout: Player::CleanupsBeforeDelete
	// (Player.cpp:469-480) never clears reactives (Player.cpp:26311
	// is ActivateSpec's clear) — with the purge leg live, a logout
	// clear would strip self-cast CasterAuraState auras C++ leaves.
	s.broadcastGuildMemberLogout()
	s.triggerLogout(ctx, !sendLogoutComplete)
	s.releaseActiveLoot()
	if s.player != nil && s.player.Health == 0 && s.player.PlayerFlags&playerFlagGhost == 0 && !s.deathTimer.IsZero() {
		// WorldSession::LogoutPlayer sets m_playerLogout before the repop
		// (WorldSession.cpp:502), so WorldSession::isLogingOut() holds here and
		// the MOVE_UNROOT leg is skipped (Player.cpp:4662-4663).
		s.buildPlayerRepop(ctx, true)
		s.repopAtGraveyard(ctx)
	} else if s.player != nil && s.hasAuraType(spellAuraSpiritOfRedemption) {
		// WorldSession::LogoutPlayer (WorldSession.cpp:518-525): a priest who
		// died with Spirit of Redemption and logs out inside the spirit form
		// is killed outright — the shapeshift is stripped and the deferred
		// death runs before the repop legs. The 27827 remove leg fires
		// completeSpiritOfRedemptionDeath ("die at aura end").
		s.removeAurasByType(spellAuraModShapeshift)
		s.removeAura(spiritOfRedemptionSpellID)
		s.buildPlayerRepop(ctx, true)
		s.repopAtGraveyard(ctx)
	} else if s.hasPendingBind() {
		// WorldSession::LogoutPlayer (WorldSession.cpp:528-532): a pending
		// instance-lock bind is answered at logout — repop at the graveyard
		// and clear the pending bind (no BuildPlayerRepop: the player is
		// alive, so no corpse/repop state is built).
		s.repopAtGraveyard(ctx)
		s.setPendingBind(0, 0, 0, 0)
	}
	if s.playerLoaded && s.player != nil {
		// WorldSession::LogoutPlayer (WorldSession.cpp:548-557): a player who
		// logs out while invited to a battleground queue is tracked as a
		// deserter BEFORE the queue slots are cleared below. C++ gates on
		// IsInvitedForBattlegroundQueueType — Go's invited ⇔ InstanceID != 0
		// convention (arenaTeamQueueLocked) — with no isBattleground gate,
		// so arena queues are covered too.
		for i := range s.bgQueues {
			if s.bgQueues[i].Active && s.bgQueues[i].InstanceID != 0 {
				s.trackBGDeserter(ctx, bgDesertionTypeInviteLogout)
			}
		}
		s.handleLeaveBattlefield(ctx, nil, true, false)
	}
	if s.trade != nil {
		// Reference: Player::CleanupsBeforeDelete (Player.cpp:471) -> TradeCancel(false):
		// the logging-out player is NOT answered (sendback=false) — only the
		// trader gets TRADE_STATUS_TRADE_CANCELED. Using handleCancelTrade here
		// (sendback=true) would also send the packet to the disconnecting client.
		s.cancelTrade(false)
	}
	if s.duelPartner != 0 {
		// Player::CleanupsBeforeDelete (Player.cpp:472) -> DuelComplete(DUEL_INTERRUPTED):
		// the logout completes any live duel (SMSG_DUEL_COMPLETE to both duelists,
		// duel state cleared on both sides). The disconnect path (session.logout)
		// already ends the duel before reaching here, so this arm only fires on
		// the direct completeLogout paths (expiry, instant logout, logout
		// request); the duelPartner guard makes a second completion impossible.
		// Without it, a duel accepted past logoutAt left the partner stuck in
		// COUNTDOWN with no completion packet.
		s.endDuel(false, 0, false)
	}
	if s.server != nil {
		s.server.removeSessionFromGroup(s)
		s.server.removeSessionChannels(s)
		s.server.broadcastFriendStatus(s.playerGUID, friendsResultOffline, 0, 0, 0)
	}
	if s.player != nil && s.player.PetGUID != 0 {
		// C++ TempSummons are never saved: a still-active spell-duration
		// guardian is destroyed at logout without a character_pet row
		// (TempSummon::UnSummon, TemporarySummon.cpp:250-304) rather than
		// persisted for the next login to resurrect.
		if s.activePetIsTemporaryGuardian(ctx) {
			s.despawnTemporaryGuardian(ctx)
		} else {
			// WorldSession::LogoutPlayer (WorldSession.cpp:574): RemovePet
			// (nullptr, PET_SAVE_AS_CURRENT, true) — reagents return, and
			// a warlock's non-imp demon unslots instead of staying current.
			s.removePet(ctx, petSaveAsCurrent, true)
		}
	}
	// Unit::RemoveFromWorld (Unit.cpp:9799-9800): unsummon all totems
	// and remove all remaining controlled units after the pet save
	// above, so no guardian/minion/puppet or charmed unit outlives the
	// session on the origin map.
	s.destroyAllTotems()
	if s.server != nil && s.player != nil {
		s.server.removeAllControlled(ctx, s.player.Map, s.player.InstanceID, s.playerGUID)
	}
	// WorldSession::LogoutPlayer (WorldSession.cpp:566-567): drain any far
	// teleport initiated during logout (invalid-instance homebind,
	// repop grave, battleground entry point) before the save, so the
	// save carries the destination map and instance, not the
	// initiation-time coords with the origin instance.
	s.drainLogoutFarTeleport(ctx)
	var firstErr error
	if err := s.savePlayerState(ctx, 0, true); err != nil {
		firstErr = err
		_ = s.savePlayerPosition(ctx)
	}
	// Unit::RemoveFromWorld (Unit.cpp:9791-9792): the charm and
	// bind-sight auras carried on self come off through the remove
	// funnel (RemoveCharmAuras + RemoveBindSightAuras) before
	// clearActiveAuras silently empties the map, so a charmer's
	// control bar / a bind-sight caster's viewpoint releases
	// instead of dangling on the departed player. The caster-side
	// legs (StopCastingCharm/StopCastingBindSight) ran above.
	for _, auraType := range charmAuraTypes {
		s.removeAurasByType(auraType)
	}
	s.removeAurasByType(spellAuraBindSight)
	s.clearActiveAuras()
	// Unit::RemoveFromWorld (Unit.cpp:9786-9802) runs the vehicle arms
	// before the area-aura sweep below: a logging-out base ejects its
	// passengers and drops its kit, and a logging-out passenger frees
	// its kit seat, so neither a ghost seat nor passengers riding a
	// departed base survive the session discard.
	s.releaseVehicleStateAtLogout(ctx)
	// Unit::RemoveAreaAurasDueToLeaveWorld (Unit.cpp:4249-4266): auras
	// the leaving player owns on other targets are stripped.
	if s.server != nil {
		s.server.sweepOwnedAurasOnLeaveWorld(s.playerGUID)
	}
	if err := s.clearBuybackState(ctx); err != nil && firstErr == nil {
		firstErr = err
	}
	if !s.superseded {
		if _, err := s.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_ACCOUNT_ONLINE", s.accountID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if !sendLogoutComplete && !s.superseded {
		if _, err := s.server.AuthStore.DB.ExecContext(ctx, "UPDATE account SET online = 0 WHERE id = ?", s.accountID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if sendLogoutComplete {
		if err := s.write(uint16(protocol.OpcodeSMSG_LOGOUT_COMPLETE), nil, true); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.playerLoaded = false
	s.player = nil
	s.recentlyLoggedOut = true
	s.logoutAt = time.Time{}
	s.logoutFlagsApplied = false
	s.debug("player logged out", "account", s.accountName, "guid", s.playerGUID)
	return firstErr
}

func (s *session) clearBuybackState(ctx context.Context) error {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.playerGUID == 0 {
		return nil
	}
	// Player::_SaveInventory (Player.cpp:19962/19978): a buyback item
	// with ITEM_FLAG_HAS_LOOT drops its stored loot on save. The
	// entries are read before the instance rows are deleted, and
	// assigned only on a committed run, so a transaction retry cannot
	// duplicate them.
	var items, entries []int64
	if err := s.server.CharactersStore.RunTransaction(ctx, func(txCtx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(txCtx, "SELECT item FROM character_inventory WHERE guid = ? AND bag = 0 AND slot BETWEEN 74 AND 85", s.playerGUID)
		if err != nil {
			return err
		}
		scanned := make([]int64, 0, 12)
		for rows.Next() {
			var item int64
			if err := rows.Scan(&item); err != nil {
				_ = rows.Close()
				return err
			}
			scanned = append(scanned, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		scannedEntries := make([]int64, 0, len(scanned))
		for _, item := range scanned {
			var entry int64
			if err := tx.QueryRowContext(txCtx, "SELECT itemEntry FROM item_instance WHERE guid = ?", item).Scan(&entry); err == nil {
				scannedEntries = append(scannedEntries, entry)
			} else {
				scannedEntries = append(scannedEntries, 0)
			}
		}
		if _, err := tx.ExecContext(txCtx, "DELETE FROM character_inventory WHERE guid = ? AND bag = 0 AND slot BETWEEN 74 AND 85", s.playerGUID); err != nil {
			return err
		}
		for _, item := range scanned {
			if _, err := tx.ExecContext(txCtx, "DELETE FROM item_instance WHERE guid = ?", item); err != nil {
				return err
			}
		}
		items, entries = scanned, scannedEntries
		return nil
	}); err != nil {
		return err
	}
	if s.server.WorldStore != nil && s.server.WorldStore.DB != nil {
		for index, item := range items {
			if entries[index] == 0 {
				continue
			}
			var tplFlags int64
			if qerr := s.server.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(Flags, 0) FROM item_template WHERE entry = ? LIMIT 1", entries[index]).Scan(&tplFlags); qerr == nil && tplFlags&0x4 != 0 {
				s.server.removeStoredContainerLoot(ctx, uint64(item))
			}
		}
	}
	for index := range s.buyback {
		s.buyback[index] = nil
	}
	s.currentBuybackSlot = 0
	return nil
}

// lootReleaseCleanupAllowed mirrors the gate ahead of the fully-looted
// legs of WorldSession::DoLootRelease's creature arm (LootHandler.cpp:349-352):
// the cleanup only runs when the creature still exists on the map
// (lootAllowed — a despawned creature's map lookup fails) and is within
// INTERACTION_DISTANCE of the player. A release after a far teleport or a
// despawn silently skips the dynflag/loot-clear legs; the release legs
// (loot-GUID clear, release response, UNIT_FLAG_LOOTING removal) already ran
// unconditionally above. Gameobject loot no longer uses this gate —
// handleLootRelease routes GO targets through releaseGameObjectLoot, which
// applies the DoLootRelease GameObject arm's own distance exemptions
// (owned GO / fishing hole).
func (s *session) lootReleaseCleanupAllowed(loot *activeLootState) bool {
	if s == nil || s.server == nil || loot == nil {
		return false
	}
	// WorldSession::DoLootRelease creature arm (LootHandler.cpp:372):
	// the creature lookup reads the player's CURRENT map
	// (GetMap()->GetCreature), so a release after a far teleport finds
	// nothing — the old-map motion lookup below plus its 3D-only
	// distance check could otherwise pass at coincident coordinates on
	// the new map and clear a creature the player left behind. The
	// same-map behavior is unchanged: the gate only fires cross-map.
	if s.player != nil && (loot.MapID != s.player.Map || loot.InstanceID != s.player.InstanceID) {
		return false
	}
	if high := uint16(loot.TargetGUID >> 48); high == 0xF110 {
		return true
	}
	guid := uint32(loot.TargetGUID & 0x00FFFFFF)
	entry := uint32((loot.TargetGUID >> 24) & 0x00FFFFFF)
	motion := s.server.findCreatureMotion(loot.MapID, loot.InstanceID, creatureWorldGUID(guid, entry))
	if motion == nil || s.player == nil {
		return false
	}
	// WorldSession::DoLootRelease creature arm (LootHandler.cpp:351-354): the
	// cleanup legs only run when the creature's alive state matches the loot
	// type — a pickpocket window released after the mark died, or a corpse
	// window on a creature that's alive again, skips the dynflag/loot-clear
	// legs. CLASS_ROGUE = 4 (SharedDefines.h); mirrors the take-time gate in
	// handleAutostoreLootItem (LootHandler.cpp:87-97).
	isRoguePickpocket := s.player.Class == 4 && loot.LootType == lootTypePickpocketing
	if (motion.Health != 0) != isRoguePickpocket {
		return false
	}
	return distance3D(s.player.X, s.player.Y, s.player.Z, motion.X, motion.Y, motion.Z) < 5.0+1.5+1.5
}

func (s *session) releaseActiveLoot() {
	loot := s.activeLoot
	s.releaseActiveLootCleanup(s.lootReleaseCleanupAllowed(s.activeLoot))
	// WorldSession::DoLootRelease item arm (LootHandler.cpp:321-349) via
	// Player::RemoveFromWorld (Player.cpp:1976-1979) and LogoutPlayer
	// (WorldSession.cpp:511-512): both callers run DoLootRelease while the
	// player is still in world, so the item arm runs there too — a
	// fully-looted container is destroyed at teleport/logout, not left
	// in inventory. The arm resolves by GetItemByGuid (inventory, not
	// map), so it needs no cleanupAllowed gate: the creature-gated gate
	// above is false for item loot (no creature motion decodes from an
	// item GUID) and must not block the destroy. doLootRelease already
	// runs this arm on the packet path; this is the packet-less twin.
	if loot != nil && loot.LootItemGUID != 0 {
		s.releaseItemLoot(loot)
	}
}

// releaseActiveLootCleanup runs the unconditional release legs (loot-GUID
// clear, UNIT_FLAG_LOOTING removal); cleanupAllowed gates the round-robin
// reset, the viewer removal and the fully-looted cleanup legs (dynflag
// clear, loot-state row delete), which the gameobject arm computes with its
// own distance gate instead of lootReleaseCleanupAllowed.
func (s *session) releaseActiveLootCleanup(cleanupAllowed bool) {
	// WorldSession::DoLootRelease (LootHandler.cpp:265): the UNIT_FLAG_LOOTING
	// bit set at loot open is removed on every release arm; clearing ahead of
	// the loot==nil return keeps a stuck flag from surviving any release path.
	if s.player != nil && s.player.UnitFlags&unitFlagLooting != 0 {
		s.player.UnitFlags &^= unitFlagLooting
		s.sendPlayerUpdate()
	}
	loot := s.activeLoot
	if loot == nil {
		return
	}
	// WorldSession::DoLootRelease (LootHandler.cpp:292-296, 376-381): the
	// round-robin reset and the final RemoveLooter sit behind the arms'
	// reachability gates — a blocked release (failed distance/alive gate)
	// returns before both, so the holder keeps the rotation and stays a
	// viewer of the still-open loot.
	if cleanupAllowed {
		if loot.RoundRobinPlayer == s.playerGUID {
			loot.RoundRobinPlayer = 0
		}
		loot.removeViewer(s.playerGUID)
	}
	s.activeLoot = nil
	// WorldSession::DoLootRelease (LootHandler.cpp:349-352): the corpse is
	// only stripped when Loot::isLooted (Loot.h:236) — gold == 0 and
	// unlootedCount == 0, which counts the quest items (Loot.cpp:316) and
	// one entry per viewer per free-for-all row (Loot.cpp:271-293);
	// lootFullyLooted mirrors it.
	if lootFullyLooted(loot) && cleanupAllowed {
		s.clearCreatureLoot(loot)
	}
}

func (s *session) triggerLogout(ctx context.Context, disconnected bool) {
	if !s.playerLoaded || s.logoutHook {
		return
	}
	s.logoutHook = true
	// disconnected is C++ WorldSession::PlayerDisconnected: completeLogoutWithPacket
	// reaches here from completeLogout (clean instant/countdown logout) with
	// sendLogoutComplete=true, and from session.logout (deferred on connection
	// close) with false, so !sendLogoutComplete is exactly the disconnect case.
	if s.server != nil {
		s.server.lfgOnPlayerLogout(s, disconnected)
	}
	s.triggerPlayerEvent(ctx, scripting.PlayerEventLogout, s.luaPlayer())
	// Map::RemovePlayerFromMap on logout: the player leaves its current
	// map with no destination entry following (logoutHook above keeps
	// this single-fire per session).
	s.removePlayerFromMapNotify(ctx)
}

// removePlayerFromMapNotify is Map::RemovePlayerFromMap's observable
// head (Map.cpp:1007-1029): UpdateZone(MAP_INVALID_ZONE, 0) legs
// (battlefield leave, area-dependent aura strip), OnPlayerLeaveMap,
// CombatStop, DestroyForNearbyPlayers via RemoveFromWorld, and
// SendRemoveTransports, all on the origin map before any destination
// overwrite. Grid removal / delete collapse into the session models.
func (s *session) removePlayerFromMapNotify(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil {
		return
	}
	mapID, instanceID := s.player.Map, s.player.InstanceID
	// BattlegroundMap::RemovePlayerFromMap (Map.cpp:4360-4365) is the
	// base removal plus this debug line naming the bg instance.
	if s.server.Data != nil {
		if entry, found, err := s.server.Data.Map(mapID); err == nil && found && teleIsBattlegroundOrArena(entry) {
			s.debug("MAP: Removing player from bg before relocating to another map", "player", s.player.Name, "bg", instanceID, "map", entry.MapName)
		}
	}
	s.fireInstancePlayerLeave(ctx, mapID, instanceID)
	s.handleOutdoorPvPLeaveZone(ctx, s.player.Zone)
	s.server.handleWGPlayerLeave(s)
	s.updateAreaDependentAuras(ctx, 0, 0)
	s.triggerMapLeaveEvent(ctx, mapID, instanceID)
	s.stopPlayerCombat(ctx)
	s.server.destroyForNearbyPlayers(mapID, instanceID, s.playerGUID,
		s.player.X, s.player.Y, s.player.Z, s.currentPlayerPhaseMask(),
		s.server.visibilityRangeForMap(mapID), s.player.CombatReach, false, 0)
	s.sendRemoveTransports(mapID, instanceID)
}

// saveTimeInstanceID is the instance a full save writes for this session:
// the save-time rule value while a near teleport is pending (Player::SaveToDB,
// Player.cpp:19672-19690: destination with instance 0, a battleground/arena
// map keeping the BG instance because Go's login trusts the saved row),
// else the live instance. savePlayerState and the savePlayerPosition
// fallback share it, so a failed full save cannot leave a position row
// paired with an instance the full save would not have written.
func (s *session) saveTimeInstanceID() uint32 {
	if !s.nearTeleportPending {
		return s.player.InstanceID
	}
	if s.server != nil && s.server.Data != nil {
		if mapEntry, found, err := s.server.Data.Map(s.player.Map); err == nil && found && (mapEntry.IsBattleground() || mapEntry.IsBattleArena()) {
			return s.bgData.InstanceID
		}
	}
	return 0
}

// savePositionInDB mirrors Player::SavePositionInDB (Player.cpp:20545-20559):
// CHAR_UPD_CHARACTER_POSITION writes map + position + orientation + zone for
// the given character guid, resetting the transport/taxi/cinematic columns.
// CharacterDatabase.ExecuteOrAppend runs it in the caller's transaction when
// one is given and directly otherwise.
func (s *session) savePositionInDB(ctx context.Context, tx *sql.Tx, mapID uint32, zoneID uint16, x, y, z, o float32, guid uint64) error {
	if s == nil || s.server == nil || s.server.CharactersStore == nil {
		return nil
	}
	if tx != nil {
		_, err := s.server.CharactersStore.ExecStatementTx(ctx, tx, "CHAR_UPD_CHARACTER_POSITION", x, y, z, o, mapID, zoneID, guid)
		return err
	}
	_, err := s.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_CHARACTER_POSITION", x, y, z, o, mapID, zoneID, guid)
	return err
}

// nearTeleportDestTransportGUID resolves the pending near teleport's
// dest movement transport GUID — a GetTransGUID value, so the vehicle
// base while the dest seats the player — to the MO transport GUID the
// characters row's transguid column carries (GetTransport,
// Player.cpp:19573/19698): the dest GUID itself when it names a live
// MO transport spawn, else the vehicle base's own transport through
// the base chain, else 0. Callers hold no motionMu/sessionsMu.
func (s *session) nearTeleportDestTransportGUID() uint64 {
	if s == nil || s.server == nil || s.player == nil || s.nearTeleportDest.Movement.Transport == nil {
		return 0
	}
	destGUID := s.nearTeleportDest.Movement.Transport.GUID
	if spawn, ok := s.server.transportSpawnForGUID(destGUID); ok {
		return transportGUID(spawn.GUID)
	}
	return s.server.resolveTransportGUID(s.player.Map, s.player.InstanceID, destGUID, 0, 0)
}

func (s *session) savePlayerPosition(ctx context.Context) error {
	if !s.playerLoaded || s.player == nil {
		return nil
	}
	x, y, z, orientation := s.player.X, s.player.Y, s.player.Z, s.player.Orientation
	if s.nearTeleportPending {
		x, y, z, orientation = s.nearTeleportDest.X, s.nearTeleportDest.Y, s.nearTeleportDest.Z, s.nearTeleportDest.Orientation
	}
	_, err := s.server.CharactersStore.ExecStatement(ctx, "CHAR_UPD_CHARACTER_POSITION", x, y, z, orientation, s.player.Map, s.player.Zone, s.player.GUID)
	if err != nil {
		return err
	}
	// CHAR_UPD_CHARACTER_POSITION carries no instance column, but the full
	// save writes position, map and instance as one triple (CHAR_UPD_CHARACTER
	// inside Player::SaveToDB's single transaction, Player.cpp:19500-19506):
	// a fallback that advances position while leaving the previously saved
	// instance would pair the new coords with a stale instance — under a
	// pending near teleport, the origin dungeon instance on the destination
	// coords, the pair the save-time rule rewrites to 0/bgData. Write the
	// same value the full save would have written, so the fallback row stays
	// a consistent triple; a failure here leaves the new position with the
	// old instance, the pre-existing transport-leg failure mode, and the
	// error surfaces to the caller.
	if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET instance_id = ? WHERE guid = ?", s.saveTimeInstanceID(), s.player.GUID); err != nil {
		return err
	}
	// CHAR_UPD_CHARACTER_POSITION also clears taxi_path and forces
	// cinematic = 1 — correct at its C++ call sites (faction-change
	// relocation, offline instance-reset graveyard move), where the
	// player is not mid-flight, but not here: the full save writes the
	// live taxi destinations and cinematic flag, and a failed full save
	// in C++ leaves the whole old row untouched. A mid-flight logout is
	// instant, completeLogout never clears TaxiPath, and login resumes
	// the flight from the saved string (continueTaxiFlight), so a wipe
	// would strand the player at saved mid-flight coords with no flight.
	// Restore both live values before the transport tuple below, which
	// is always written (zeros when detached).
	if _, err := s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET taxi_path = ?, cinematic = ? WHERE guid = ?", s.player.TaxiPath, s.player.Cinematic, s.player.GUID); err != nil {
		return err
	}
	// CHAR_UPD_CHARACTER_POSITION zeroes trans_x/y/z and transguid but
	// not trans_o, so a fallback save during a transport pending — or a
	// plain logout on a transport — would strand the player transportless
	// at world coordinates while the transport sails on. During a
	// near-teleport pending the destination is authoritative; otherwise
	// the live attachment is restored. The tuple is always written, not
	// just when attached: a transportless destination (or a detach since
	// the last successful save) must zero trans_o too, matching the full
	// save's detached tuple, instead of leaving the origin transport's
	// orientation behind a zeroed guid.
	var transGUID uint64
	var transX, transY, transZ, transO float32
	if s.nearTeleportPending {
		if s.nearTeleportDest.Movement.Flags&movementOnTransport != 0 && s.nearTeleportDest.Movement.Transport != nil {
			// The dest movement transport GUID is a GetTransGUID
			// value (the vehicle base while seated); the saved
			// transguid is GetTransport's low GUID
			// (Player.cpp:19573/19698), so resolve the dest base
			// to its MO transport before writing it.
			transGUID = s.nearTeleportDestTransportGUID()
			transX, transY, transZ, transO = s.nearTeleportDest.Movement.Transport.X, s.nearTeleportDest.Movement.Transport.Y, s.nearTeleportDest.Movement.Transport.Z, s.nearTeleportDest.Movement.Transport.Orientation
		}
	} else if playerTransGUID(s.player) != 0 {
		transGUID = s.server.playerTransportGUID(s.player)
		transX, transY, transZ, transO = s.player.TransportX, s.player.TransportY, s.player.TransportZ, s.player.TransportO
	}
	_, err = s.server.CharactersStore.DB.ExecContext(ctx, "UPDATE characters SET trans_x = ?, trans_y = ?, trans_z = ?, trans_o = ?, transguid = ? WHERE guid = ?", transX, transY, transZ, transO, transGUID&0xFFFFFFFF, s.player.GUID)
	return err
}

// playerSaveInterval mirrors CONFIG_INTERVAL_SAVE (World.cpp:701):
// PlayerSaveInterval, 15 minutes by default. The Go config carries no
// PlayerSaveInterval twin yet, so the C++ default is used.
const playerSaveInterval = 15 * time.Minute

// randomizedPlayerSaveInterval mirrors LoadFromDB (Player.cpp:17840-17842):
// the first autosave lands in [interval/2, interval*3/2].
func randomizedPlayerSaveInterval() time.Duration {
	half := playerSaveInterval / 2
	return half + time.Duration(rand.IntN(int(playerSaveInterval)+1))
}

// updatePlayerAutosaves runs the Player::Update autosave arm
// (Player.cpp:1258-1267): each loaded player's nextSave counts down by the
// tick diff and SaveToDB fires at zero.
func (s *Server) updatePlayerAutosaves(ctx context.Context, diff time.Duration) {
	if s == nil {
		return
	}
	s.sessionsMu.RLock()
	due := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess != nil && sess.playerLoaded && sess.player != nil {
			due = append(due, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range due {
		sess.updateAutosaveTimer(ctx, diff)
	}
}

func (s *session) updateAutosaveTimer(ctx context.Context, diff time.Duration) {
	if s == nil || s.player == nil {
		return
	}
	if s.nextSave <= 0 {
		s.nextSave = playerSaveInterval
	}
	if diff >= s.nextSave {
		// m_nextSave reset in SaveToDB call (Player.cpp:1262, :19512):
		// the countdown resets even when the save itself defers (far
		// teleport pending) or fails.
		s.nextSave = playerSaveInterval
		_ = s.savePlayerState(ctx, 1, false)
		return
	}
	s.nextSave -= diff
}

func (s *session) savePlayerState(ctx context.Context, online uint32, logout bool) error {
	if !s.playerLoaded || s.player == nil || s.server == nil || s.server.CharactersStore == nil {
		return nil
	}
	// Player::SaveToDB (Player.cpp:19515-19518): a save while a far
	// teleport is pending writes nothing — it schedules DELAYED_SAVE_PLAYER,
	// replayed by ProcessDelayedOperations (Player.cpp:1915-1916) once the
	// transfer completes. Go's far teleport overwrites Map/coords at
	// initiation while InstanceID is assigned only at the ack, so a manual
	// save (.save, .saveall, freeze, revive) landing in that window would
	// persist destination map/coords with the origin instance, the phantom
	// pair the logout drain exists to prevent. Skip the write, before the
	// honor roll and the save hook, which C++ likewise never reaches for a
	// deferred save. The delayed half has no Go equivalent — the next save
	// after the ack persists the correct state — but the no-write-now half
	// is what keeps the row consistent. Logout saves are exempt: logout
	// drains the far transfer first, and the degenerate drain-break case
	// (invalid homebind) must still save as-is.
	if s.farTeleportPending && !logout {
		return nil
	}
	// Eluna PLAYER_EVENT_ON_SAVE (25): Eluna::OnSave (PlayerHooks.cpp:361-366),
	// (event, player), void (CallAllFunctions). Player::SaveToDB
	// (Player.cpp:19528) fires it when !create, before the statements.
	// Player::SaveToDB (Player.cpp:19522) runs UpdateHonorFields before
	// that hook, so the rolled today/yesterday values — not the stale
	// pre-rollover ones — reach the characters row.
	s.updateHonorFields()
	// Player::SaveToDB (Player.cpp:19525): the debug-values dump runs at save.
	s.outDebugValues(s.player)
	s.triggerPlayerEvent(ctx, scripting.PlayerEventSave, s.luaPlayer())
	s.updatePlayedTime(time.Now())
	stateCopy := *s.player
	if s.nearTeleportPending {
		stateCopy.X, stateCopy.Y, stateCopy.Z, stateCopy.Orientation = s.nearTeleportDest.X, s.nearTeleportDest.Y, s.nearTeleportDest.Z, s.nearTeleportDest.Orientation
		if s.nearTeleportDest.Movement.Flags&movementOnTransport != 0 && s.nearTeleportDest.Movement.Transport != nil {
			stateCopy.TransportGUID = s.nearTeleportDest.Movement.Transport.GUID
			stateCopy.TransportX, stateCopy.TransportY, stateCopy.TransportZ, stateCopy.TransportO = s.nearTeleportDest.Movement.Transport.X, s.nearTeleportDest.Movement.Transport.Y, s.nearTeleportDest.Movement.Transport.Z, s.nearTeleportDest.Movement.Transport.Orientation
			stateCopy.TransportSeat = s.nearTeleportDest.Movement.Transport.Seat
		} else {
			stateCopy.TransportGUID = 0
			stateCopy.TransportX, stateCopy.TransportY, stateCopy.TransportZ, stateCopy.TransportO = 0, 0, 0, 0
			stateCopy.TransportSeat = -1
		}
		// Player::SaveToDB (Player.cpp:19672-19690): while being teleported
		// the row carries the teleport destination with instance 0, not the
		// origin instance — the near semaphore clears only on the client's
		// ack, which never arrives before a logout or periodic save lands
		// mid-pending. Only the snapshot takes the rule: the live player
		// keeps its true instance until the ack applies the destination,
		// and the next save after the ack rewrites it. A battleground/arena
		// map keeps its BG instance instead of 0: C++ re-derives the BG from
		// battleground data at login (Player.cpp:17591-17592), while Go's
		// login trusts the saved row, so 0 would strand the player in the
		// map's instance-0 bucket, invisible to the roster keyed on
		// bgData.InstanceID — the same value the logout-loop arm repairs
		// use. A failed map lookup falls back to the C++ literal 0.
		stateCopy.InstanceID = s.saveTimeInstanceID()
	}
	state := &stateCopy
	// Player::SaveToDB (Player.cpp:19584/19709): logout_time is stamped
	// with GameTime on every save, not only at logout — the offline rest
	// bonus, aura and item-duration arms all read it as last-save time.
	// The in-memory field keeps its loaded value: C++ keeps no logout-time
	// member, it only writes the column.
	state.LogoutTime = time.Now().Unix()
	state.LogoutResting = IsPlayerRestingForLogout(state.PlayerFlags)
	taxi := make([]string, len(state.TaxiMask))
	for i, value := range state.TaxiMask {
		taxi[i] = strconv.FormatUint(uint64(value), 10)
	}
	titles := make([]string, len(state.KnownTitles))
	for i, value := range state.KnownTitles {
		titles[i] = strconv.FormatUint(uint64(value), 10)
	}
	explored := serializeExploredZones(state.ExploredZones)
	// Player::SaveToDB (Player.cpp:19573/19698): transguid is the
	// GetTransport low GUID — the MO transport only. The snapshot's
	// TransportGUID stamp carries the vehicle base while seated (and
	// the dest movement GUID under a pending near teleport, likewise
	// a GetTransGUID value), so resolve through playerTransportGUID /
	// nearTeleportDestTransportGUID instead of masking the stamp: a
	// gunship cannon rider saves the gunship, not the cannon. The
	// trans offsets still ride the stamp verbatim, as C++ writes
	// GetTransOffset beside GetTransport. No motionMu/sessionsMu is
	// held here, so the resolvers' internal locking is safe.
	transportLow := uint64(0)
	if s.nearTeleportPending {
		if s.nearTeleportDest.Movement.Flags&movementOnTransport != 0 && s.nearTeleportDest.Movement.Transport != nil {
			transportLow = s.nearTeleportDestTransportGUID() & 0xFFFFFFFF
		}
	} else {
		transportLow = s.server.playerTransportGUID(s.player) & 0xFFFFFFFF
	}
	args := []any{state.Name, state.Race, state.Class, state.Gender, state.Level, state.XP, state.Money, state.Skin, state.Face, state.HairStyle, state.HairColor, state.FacialStyle, state.BankBagSlots, state.RestState, state.PlayerFlags, state.Map, state.InstanceID, state.InstanceModeMask, state.X, state.Y, state.Z, state.Orientation, state.TransportX, state.TransportY, state.TransportZ, state.TransportO, transportLow, strings.Join(taxi, " "), state.Cinematic, state.TotalPlayedTime, state.LevelPlayedTime, state.RestBonus, state.LogoutTime, state.LogoutResting, state.ResetTalentsCost, state.ResetTalentsTime, state.ExtraFlags, state.StableSlots, state.AtLogin, state.Zone, s.deathExpireTime, state.TaxiPath, state.ArenaPoints, state.TotalHonorPoints, state.TodayHonorPoints, state.YesterdayHonorPoints, state.TotalKills, state.TodayKills, state.YesterdayKills, state.ChosenTitle, state.KnownCurrency, state.WatchedFaction, state.DrunkenState, state.Health, state.Powers[0], state.Powers[1], state.Powers[2], state.Powers[3], state.Powers[4], state.Powers[5], state.Powers[6], s.latency.Load(), state.TalentGroupsCount, state.ActiveTalentGroup, explored, state.Equipment, state.AmmoID, strings.Join(titles, " ") + " ", state.ActionBars, state.GrantableLevels, online, state.GUID}
	store := s.server.CharactersStore
	// Player::SaveToDB (Player.cpp:19525+) persists inside a single
	// CharacterDatabaseTransaction; the whole body below is pure database
	// work (all save* helpers take only the tx plus the pre-tx state
	// snapshot), so it runs through Store.RunTransaction for the C++
	// DirectCommitTransaction deadlock-1213 retry. The PLAYER_EVENT_ON_SAVE
	// Lua hook and the played-time mutation above stay outside: they fire
	// exactly once per save, before the transaction begins.
	return store.RunTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := store.ExecStatementTx(ctx, tx, "CHAR_UPD_CHARACTER", args...); err != nil {
			return err
		}
		if err := s.saveFishingSteps(ctx, tx, state); err != nil {
			return err
		}
		if err := s.savePlayerAuras(ctx, tx, state); err != nil {
			return err
		}
		if err := s.savePlayerSpellCooldowns(ctx, tx, state); err != nil {
			return err
		}
		if err := s.savePetState(ctx, tx); err != nil {
			return err
		}
		if err := s.saveBattlegroundData(ctx, tx, state); err != nil {
			return err
		}
		if err := s.saveInstanceTimeRestrictions(ctx, tx); err != nil {
			return err
		}
		if err := s.savePlayerSpells(ctx, tx, state); err != nil {
			return err
		}
		if err := s.savePlayerSkills(ctx, tx, state); err != nil {
			return err
		}
		if err := s.savePlayerGlyphs(ctx, tx, state); err != nil {
			return err
		}
		if err := s.saveCharacterStats(ctx, tx, state, logout); err != nil {
			return err
		}
		return nil
	})
}

func IsPlayerRestingForLogout(playerFlags uint32) bool {
	return playerFlags&playerFlagResting != 0
}

func (s *session) updatePlayedTime(now time.Time) {
	if s == nil || s.player == nil || s.gameTimeStartedAt.IsZero() || !now.After(s.gameTimeStartedAt) {
		return
	}
	elapsed := uint32(now.Sub(s.gameTimeStartedAt) / time.Second)
	if elapsed == 0 {
		return
	}
	s.player.TotalPlayedTime += elapsed
	s.player.LevelPlayedTime += elapsed
	s.gameTimeStartedAt = s.gameTimeStartedAt.Add(time.Duration(elapsed) * time.Second)
}

func (s *session) saveFishingSteps(ctx context.Context, tx *sql.Tx, state *playerState) error {
	if s == nil || tx == nil || state == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return nil
	}
	if state.FishingSteps == 0 {
		if _, err := tx.ExecContext(ctx, "DELETE FROM character_fishingsteps WHERE guid = ?", state.GUID); err != nil && !missingTable(err) {
			return err
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, "REPLACE INTO character_fishingsteps (guid, fishingSteps) VALUES (?, ?)", state.GUID, state.FishingSteps); err != nil && !missingTable(err) {
		return err
	}
	return nil
}

func isReadTimeout(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) && networkError.Timeout()
}

const (
	globalAccountDataMask    uint32 = 0x15
	characterAccountDataMask uint32 = 0xEA
)

func buildLoginVerifyWorld(state playerState) []byte {
	packet := protocol.NewBuffer(20)
	packet.WriteI32(int32(state.Map))
	packet.WriteF32(state.X)
	packet.WriteF32(state.Y)
	packet.WriteF32(state.Z)
	packet.WriteF32(state.Orientation)
	return packet.Bytes()
}

func buildAccountDataTimes(now time.Time, mask uint32) []byte {
	return buildAccountDataTimesWithTimestamps(now, mask, nil)
}

func buildAccountDataTimesWithTimestamps(now time.Time, mask uint32, timestamps []uint32) []byte {
	packet := protocol.NewBuffer(29)
	packet.WriteU32(uint32(now.Unix()))
	packet.WriteU8(1)
	packet.WriteU32(mask)
	for index := uint32(0); index < 8; index++ {
		if mask&(1<<index) != 0 {
			var timestamp uint32
			if int(index) < len(timestamps) {
				timestamp = timestamps[index]
			}
			packet.WriteU32(timestamp)
		}
	}
	return packet.Bytes()
}

func (s *session) loadAccountDataTimes(ctx context.Context, guid uint64, mask uint32) []uint32 {
	timestamps := make([]uint32, 8)
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil {
		return timestamps
	}
	for index := uint32(0); index < 8; index++ {
		if mask&(1<<index) == 0 {
			continue
		}
		var timestamp int64
		var err error
		if globalAccountDataMask&(1<<index) != 0 {
			err = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT time FROM account_data WHERE accountId = ? AND type = ?", s.accountID, index).Scan(&timestamp)
		} else {
			err = s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT time FROM character_account_data WHERE guid = ? AND type = ?", guid, index).Scan(&timestamp)
		}
		if err == nil && timestamp > 0 {
			timestamps[index] = uint32(timestamp)
		}
	}
	return timestamps
}

func buildRealmSplit(payload []byte) ([]byte, error) {
	reader := protocol.NewReader(payload)
	value, err := reader.ReadU32()
	if err != nil {
		return nil, err
	}
	packet := protocol.NewBuffer(17)
	packet.WriteU32(value)
	packet.WriteU32(0)
	packet.WriteCString("01/01/01")
	return packet.Bytes(), nil
}

func buildFeatureSystemStatus() []byte { return []byte{2, 0} }

func buildMotd(message string) []byte {
	lines := strings.Split(message, "@")
	packet := protocol.NewBuffer(4 + len(message) + len(lines))
	packet.WriteU32(uint32(len(lines)))
	for _, line := range lines {
		packet.WriteCString(line)
	}
	return packet.Bytes()
}

func buildLearnedDanceMoves() []byte {
	packet := protocol.NewBuffer(8)
	packet.WriteU32(0)
	packet.WriteU32(0)
	return packet.Bytes()
}

func buildInitWorldStates(state playerState, areaID, arenaSeasonID uint32, arenaSeasonInProgress bool, zoneStates [][2]int32) []byte {
	season := int32(0)
	previousSeason := int32(0)
	if arenaSeasonInProgress {
		season = int32(arenaSeasonID)
		if arenaSeasonID > 0 {
			previousSeason = int32(arenaSeasonID - 1)
		}
	}
	worldStates := [][2]int32{{2264, 0}, {2263, 0}, {2262, 0}, {2261, 0}, {2260, 0}, {2259, 0}, {3191, season}, {3901, previousSeason}}
	if state.Map == 530 {
		worldStates = append(worldStates, [2]int32{2495, 0}, [2]int32{2493, 15}, [2]int32{2491, 15})
	} else if state.Map == 566 {
		worldStates = append(worldStates,
			[2]int32{2753, 0},
			[2]int32{2752, 0},
			[2]int32{2742, 0},
			[2]int32{2741, 0},
			[2]int32{2740, 0},
			[2]int32{2739, 0},
			[2]int32{2738, 0},
			[2]int32{2737, 0},
			[2]int32{2736, 0},
			[2]int32{2735, 0},
			[2]int32{2733, 0},
			[2]int32{2732, 0},
			[2]int32{2731, 1},
			[2]int32{2730, 0},
			[2]int32{2729, 0},
			[2]int32{2728, 1},
			[2]int32{2727, 0},
			[2]int32{2726, 0},
			[2]int32{2725, 1},
			[2]int32{2724, 0},
			[2]int32{2723, 0},
			[2]int32{2722, 1},
			[2]int32{2757, 1},
			[2]int32{2770, 1},
			[2]int32{2769, 1},
			[2]int32{2750, 0}, // Resources Horde
			[2]int32{2749, 0}, // Resources Ally
			[2]int32{2565, 142},
			[2]int32{2720, 0},
			[2]int32{2719, 0},
			[2]int32{2718, 0},
			[2]int32{3085, 379},
		)
	} else if state.Map == 571 && state.Zone == 4197 {
		worldStates = append(worldStates,
			[2]int32{3801, 1}, // WS_BATTLEFIELD_WG_ACTIVE (1 = peace)
			[2]int32{3803, 0}, // WS_BATTLEFIELD_WG_DEFENDER (0 = Alliance)
			[2]int32{3802, 1}, // WS_BATTLEFIELD_WG_ATTACKER (1 = Horde)
			[2]int32{3490, 0}, // WS_BATTLEFIELD_WG_VEHICLE_A
			[2]int32{3491, 8}, // WS_BATTLEFIELD_WG_MAX_VEHICLE_A
			[2]int32{3680, 0}, // WS_BATTLEFIELD_WG_VEHICLE_H
			[2]int32{3681, 8}, // WS_BATTLEFIELD_WG_MAX_VEHICLE_H
		)
	}
	if zoneStates == nil {
		zoneStates = initialZoneWorldStates(state.Zone)
	}
	worldStates = append(worldStates, zoneStates...)
	packet := protocol.NewBuffer(16 + len(worldStates)*8)
	packet.WriteI32(int32(state.Map))
	packet.WriteI32(int32(state.Zone))
	packet.WriteI32(int32(areaID))
	packet.WriteU16(uint16(len(worldStates)))
	for _, worldState := range worldStates {
		packet.WriteI32(worldState[0])
		packet.WriteI32(worldState[1])
	}
	return packet.Bytes()
}

func BuildInitialWorldStates(mapID, zoneID, areaID, arenaSeasonID uint32, arenaSeasonInProgress bool) []byte {
	return buildInitWorldStates(playerState{Map: mapID, Zone: zoneID}, areaID, arenaSeasonID, arenaSeasonInProgress, nil)
}

func buildInstanceDifficulty(difficulty uint32) []byte {
	return buildInstanceDifficultyForMap(difficulty, false)
}

func buildInstanceDifficultyForMap(difficulty uint32, dynamic bool) []byte {
	packet := protocol.NewBuffer(8)
	packet.WriteU32(difficulty)
	if dynamic {
		packet.WriteU32(1)
	} else {
		packet.WriteU32(0)
	}
	return packet.Bytes()
}

func (s *session) loginInstanceDifficulty(ctx context.Context, state playerState) (uint32, bool) {
	difficulty := uint32(0)
	dynamic := false
	instanceDifficulty, hasInstanceDifficulty := s.loadLoginInstanceDifficulty(ctx, state)
	if hasInstanceDifficulty {
		difficulty = instanceDifficulty
	}
	if s == nil || s.server == nil || s.server.Data == nil {
		return difficulty, dynamic
	}
	entry, ok, err := s.server.Data.Map(state.Map)
	if err != nil || !ok {
		return difficulty, dynamic
	}
	if entry.IsRaid() {
		if !hasInstanceDifficulty {
			difficulty = uint32(state.RaidDifficulty)
		}
		dynamic = entry.IsDynamicDifficultyMap() && difficulty >= 2
	} else if entry.IsDungeon() {
		if !hasInstanceDifficulty {
			difficulty = uint32(state.DungeonDifficulty)
		}
		dynamic = entry.IsDynamicDifficultyMap() && difficulty >= 1
	}
	return difficulty, dynamic
}

func (s *session) loadLoginInstanceDifficulty(ctx context.Context, state playerState) (uint32, bool) {
	if s == nil || s.server == nil || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || state.InstanceID == 0 {
		return 0, false
	}
	var difficulty int64
	if err := s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT difficulty FROM instance WHERE id = ?", state.InstanceID).Scan(&difficulty); err != nil || difficulty < 0 {
		return 0, false
	}
	return uint32(difficulty), true
}

func (s *session) sendLoginRaidDifficulty(ctx context.Context, state playerState) error {
	mapDifficulty, mapDifficultyFound := s.loadLoginInstanceDifficulty(ctx, state)
	if !s.raidMapDifficultyInitialized {
		if mapDifficultyFound && mapDifficulty < 4 {
			s.raidMapDifficulty = uint8(mapDifficulty)
		}
		s.raidMapDifficultyInitialized = true
	}
	stored := s.raidMapDifficulty
	if stored >= 4 {
		stored = 0
		s.raidMapDifficulty = 0
	}
	mapIsRaid := false
	if s != nil && s.server != nil && s.server.Data != nil {
		if entry, ok, err := s.server.Data.Map(state.Map); err == nil && ok {
			mapIsRaid = entry.IsRaid()
		}
	}
	forced := state.RaidDifficulty
	if mapIsRaid {
		if mapDifficultyFound {
			if mapDifficulty >= 4 {
				mapDifficulty = 0
			}
			if uint8(mapDifficulty) != state.RaidDifficulty {
				stored = uint8(mapDifficulty)
				s.raidMapDifficulty = stored
				forced = stored
			} else {
				return nil
			}
		} else {
			return nil
		}
	} else if state.RaidDifficulty == stored {
		return nil
	} else {
		forced = state.RaidDifficulty
	}
	isInGroup := uint32(0)
	if s.groupID != 0 {
		isInGroup = 1
	}
	packet := protocol.NewBuffer(12)
	packet.WriteU32(uint32(forced))
	packet.WriteU32(1)
	packet.WriteU32(isInGroup)
	return s.write(uint16(protocol.OpcodeMSG_SET_RAID_DIFFICULTY), packet.Bytes(), true)
}

func buildTimeSyncRequest(counter uint32) []byte {
	packet := protocol.NewBuffer(4)
	packet.WriteU32(counter)
	return packet.Bytes()
}

func buildTutorialFlags(tutorials [8]uint32) []byte {
	packet := protocol.NewBuffer(32)
	for _, tut := range tutorials {
		packet.WriteU32(tut)
	}
	return packet.Bytes()
}

// handleSetPlayerDeclinedNames processes CMSG_SET_PLAYER_DECLINED_NAMES (0x419).
// Reference: WorldSession::HandleSetPlayerDeclinedNames (CharacterHandler.cpp:1198),
// WorldSession::SendSetPlayerDeclinedNamesResult (:2208: u32 result + u64 guid),
// ObjectMgr::CheckDeclinedNames (ObjectMgr.cpp:8808), GetMainPartOfName
// (Util.cpp:466), isCyrillicCharacter (Util.h:141).
func (s *session) handleSetPlayerDeclinedNames(ctx context.Context, payload []byte) bool {
	if len(payload) < 8 {
		return true
	}
	r := protocol.NewReader(payload)
	guid, _ := r.ReadU64()

	send := func(result uint32) bool {
		buf := protocol.NewBuffer(12)
		buf.WriteU32(result)
		buf.WriteU64(guid)
		_ = s.write(uint16(protocol.OpcodeSMSG_SET_PLAYER_DECLINED_NAMES_RESULT), buf.Bytes(), true)
		return true
	}

	// C++ parse order (CharacterHandler.cpp:1200-1255): the guid resolves
	// and the stored name passes the Utf8toWStr + isCyrillicCharacter gates
	// BEFORE the packet name and declined cases are read, and the packet
	// name must match before the declined cases are read at all. A short
	// packet in the tail throws (ByteBufferPositionException) and sends
	// nothing, so tail read errors drop silently instead of answering ERROR.
	cdb := s.server.CharactersStore.DB
	if cdb == nil || guid == 0 {
		return send(1) // DECLINED_NAMES_RESULT_ERROR
	}
	var charName string
	if err := cdb.QueryRowContext(ctx, "SELECT name FROM characters WHERE guid = ?", guid).Scan(&charName); err != nil {
		return send(1)
	}
	if !utf8.ValidString(charName) {
		return send(1)
	}
	if first, _ := utf8.DecodeRuneInString(charName); !isCyrillicRune(first) {
		return send(1)
	}
	name, err := r.ReadCString()
	if err != nil {
		return true
	}
	if name != charName {
		return send(1)
	}
	var declined [5]string
	for i := 0; i < 5; i++ {
		if declined[i], err = r.ReadCString(); err != nil {
			return true
		}
	}
	if normalized, ok := declinedNamesAcceptable(charName, name, declined); ok {
		_, _ = cdb.ExecContext(ctx,
			`REPLACE INTO character_declinedname (guid, genitive, dative, accusative, instrumental, prepositional)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			guid, normalized[0], normalized[1], normalized[2], normalized[3], normalized[4])
		return send(0) // DECLINED_NAMES_RESULT_SUCCESS
	}
	return send(1)
}

// declinedNamesAcceptable mirrors the HandleSetPlayerDeclinedNames gates
// (CharacterHandler.cpp:1204-1247): declined names are accepted only for
// Cyrillic names, the packet name must equal the stored name, every case is
// normalized (empty after normalization fails), and the morphological
// consistency check (CheckDeclinedNames) must pass. The returned forms are the
// normalized ones C++ stores (declinedname.name[i] is normalized in place,
// :1228-1234).
func declinedNamesAcceptable(storedName, packetName string, declined [5]string) ([5]string, bool) {
	normalized := [5]string{}
	if !utf8.ValidString(storedName) {
		return normalized, false
	}
	first, _ := utf8.DecodeRuneInString(storedName)
	if !isCyrillicRune(first) {
		return normalized, false
	}
	if packetName != storedName {
		return normalized, false
	}
	for i := 0; i < 5; i++ {
		if !utf8.ValidString(declined[i]) {
			return normalized, false
		}
		normalized[i] = normalizePlayerName(declined[i])
		if normalized[i] == "" {
			return normalized, false
		}
	}
	if !checkDeclinedNames(storedName, normalized) {
		return normalized, false
	}
	return normalized, true
}

// isCyrillicRune mirrors isCyrillicCharacter (Util.h:141-148).
func isCyrillicRune(r rune) bool {
	return (r >= 0x0410 && r <= 0x044F) || r == 0x0401 || r == 0x0451
}

// declinedNameMainPart mirrors GetMainPartOfName (Util.cpp:466-513): supported
// only for Cyrillic names; strips the first matching declension ending of
// dropEnds[declension] (0 = nominative, 1-5 the declined cases).
func declinedNameMainPart(name []rune, declension int) []rune {
	if len(name) == 0 || !isCyrillicRune(name[0]) || declension < 0 || declension > 5 {
		return name
	}
	dropEnds := [6][][]rune{
		{{0x0430}, {0x043E}, {0x044F}, {0x0435}, {0x044C}, {0x0439}},
		{{0x0430}, {0x044F}, {0x044B}, {0x0438}},
		{{0x0435}, {0x0443}, {0x044E}, {0x0438}},
		{{0x0443}, {0x044E}, {0x043E}, {0x0435}, {0x044C}, {0x044F}, {0x0430}},
		{{0x043E, 0x0439}, {0x0451, 0x0439}, {0x0435, 0x0439}, {0x043E, 0x043C}, {0x0451, 0x043C}, {0x0435, 0x043C}, {0x044E}},
		{{0x0435}, {0x0438}},
	}
	for _, ending := range dropEnds[declension] {
		if len(ending) > len(name) {
			continue
		}
		tail := name[len(name)-len(ending):]
		match := true
		for i := range ending {
			if tail[i] != ending[i] {
				match = false
				break
			}
		}
		if match {
			return name[:len(name)-len(ending)]
		}
	}
	return name
}

// checkDeclinedNames mirrors ObjectMgr::CheckDeclinedNames (ObjectMgr.cpp:8808-8830):
// every declined case must share the nominative's main part (x), or every case
// must equal the base name (y).
func checkDeclinedNames(ownName string, declined [5]string) bool {
	own := []rune(ownName)
	mainPart := string(declinedNameMainPart(own, 0))
	x, y := true, true
	for i := 0; i < 5; i++ {
		if mainPart != string(declinedNameMainPart([]rune(declined[i]), i+1)) {
			x = false
		}
		if ownName != declined[i] {
			y = false
		}
	}
	return x || y
}
