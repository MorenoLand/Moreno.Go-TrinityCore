package world

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Dump results (PlayerDump.h DumpReturn).
var (
	errDumpFileOpen         = errors.New("file open")
	errDumpTooManyCharacter = errors.New("too many characters")
	errDumpBroken           = errors.New("dump broken")
	errDumpDeleted          = errors.New("character deleted")
)

type dumpGUID uint8

const (
	dumpAccount dumpGUID = iota + 1
	dumpCharacter
	dumpPet
	dumpMail
	dumpItem
	dumpEquipmentSet
	dumpNull
)

// dumpTable is one table of a character dump; where names the column and the id set that select its rows.
type dumpTable struct {
	name   string
	where  string
	by     dumpGUID
	fields map[string]dumpGUID
}

func dumpCharacterTable(name string) dumpTable {
	return dumpTable{name, "guid", dumpCharacter, map[string]dumpGUID{"guid": dumpCharacter}}
}

func dumpEquipmentFields() map[string]dumpGUID {
	fields := map[string]dumpGUID{"guid": dumpCharacter, "setguid": dumpEquipmentSet}
	for slot := range equipmentSlotEnd {
		fields[fmt.Sprintf("item%d", slot)] = dumpItem
	}
	return fields
}

// dumpTables lists the dumped tables in load order (PlayerDump.cpp DumpTables).
var dumpTables = []dumpTable{
	{"characters", "guid", dumpCharacter, map[string]dumpGUID{"guid": dumpCharacter, "account": dumpAccount, "deleteInfos_Account": dumpNull, "deleteInfos_Name": dumpNull, "deleteDate": dumpNull}},
	dumpCharacterTable("character_account_data"),
	dumpCharacterTable("character_achievement"),
	dumpCharacterTable("character_achievement_progress"),
	dumpCharacterTable("character_action"),
	dumpCharacterTable("character_aura"),
	dumpCharacterTable("character_declinedname"),
	{"character_equipmentsets", "guid", dumpEquipmentSet, dumpEquipmentFields()},
	dumpCharacterTable("character_fishingsteps"),
	dumpCharacterTable("character_glyphs"),
	dumpCharacterTable("character_homebind"),
	{"character_inventory", "guid", dumpCharacter, map[string]dumpGUID{"guid": dumpCharacter, "bag": dumpItem, "item": dumpItem}},
	{"character_pet", "owner", dumpCharacter, map[string]dumpGUID{"id": dumpPet, "owner": dumpCharacter}},
	{"character_pet_declinedname", "owner", dumpCharacter, map[string]dumpGUID{"id": dumpPet, "owner": dumpCharacter}},
	dumpCharacterTable("character_queststatus"),
	dumpCharacterTable("character_queststatus_daily"),
	dumpCharacterTable("character_queststatus_weekly"),
	dumpCharacterTable("character_queststatus_monthly"),
	dumpCharacterTable("character_queststatus_seasonal"),
	dumpCharacterTable("character_queststatus_rewarded"),
	dumpCharacterTable("character_reputation"),
	dumpCharacterTable("character_skills"),
	dumpCharacterTable("character_spell"),
	dumpCharacterTable("character_spell_cooldown"),
	dumpCharacterTable("character_talent"),
	{"mail", "receiver", dumpCharacter, map[string]dumpGUID{"id": dumpMail, "receiver": dumpCharacter}},
	{"mail_items", "mail_id", dumpMail, map[string]dumpGUID{"mail_id": dumpMail, "item_guid": dumpItem, "receiver": dumpCharacter}},
	{"pet_aura", "guid", dumpPet, map[string]dumpGUID{"guid": dumpPet}},
	{"pet_spell", "guid", dumpPet, map[string]dumpGUID{"guid": dumpPet}},
	{"pet_spell_cooldown", "guid", dumpPet, map[string]dumpGUID{"guid": dumpPet}},
	{"item_instance", "guid", dumpItem, map[string]dumpGUID{"guid": dumpItem, "owner_guid": dumpCharacter}},
	{"character_gifts", "item_guid", dumpItem, map[string]dumpGUID{"guid": dumpCharacter, "item_guid": dumpItem}},
}

const dumpNotice = "IMPORTANT NOTE: THIS DUMPFILE IS MADE FOR USE WITH THE 'PDUMP' COMMAND ONLY - EITHER THROUGH INGAME CHAT OR ON CONSOLE!\n" +
	"IMPORTANT NOTE: DO NOT apply it directly - it will irreversibly DAMAGE and CORRUPT your database! You have been warned!\n\n"

var dumpEscaper = strings.NewReplacer("\\", "\\\\", "\x00", "\\0", "\n", "\\n", "\r", "\\r", "'", "\\'", "\"", "\\\"", "\x1a", "\\Z")

func (s *Server) dumpIDs(ctx context.Context, column, table, owner string, guid uint64) ([]string, error) {
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT "+column+" FROM "+table+" WHERE "+owner+" = ?", guid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != 0 {
			ids = append(ids, strconv.FormatUint(id, 10))
		}
	}
	return ids, rows.Err()
}

// dumpCharacter is PlayerDumpWriter::GetDump (PlayerDump.cpp:725-748).
func (s *Server) dumpCharacter(ctx context.Context, guid uint64) ([]byte, error) {
	ids := map[dumpGUID][]string{dumpCharacter: {strconv.FormatUint(guid, 10)}}
	for _, base := range []struct {
		kind                 dumpGUID
		table, column, owner string
	}{{dumpPet, "character_pet", "id", "owner"}, {dumpMail, "mail", "id", "receiver"}, {dumpItem, "item_instance", "guid", "owner_guid"}, {dumpEquipmentSet, "character_equipmentsets", "setguid", "guid"}} {
		found, err := s.dumpIDs(ctx, base.column, base.table, base.owner, guid)
		if err != nil {
			return nil, err
		}
		ids[base.kind] = found
	}
	ids[dumpEquipmentSet] = ids[dumpCharacter][:min(1, len(ids[dumpEquipmentSet]))]
	var out bytes.Buffer
	out.WriteString(dumpNotice)
	for _, table := range dumpTables {
		if len(ids[table.by]) == 0 {
			continue
		}
		if err := s.dumpRows(ctx, &out, table, ids[table.by]); err != nil {
			return nil, err
		}
	}
	return out.Bytes(), nil
}

func (s *Server) dumpRows(ctx context.Context, out *bytes.Buffer, table dumpTable, ids []string) error {
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT * FROM "+table.name+" WHERE "+table.where+" IN ("+strings.Join(ids, ",")+")")
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	deleted := -1
	if table.name == "characters" {
		deleted = slices.Index(columns, "deleteInfos_Account")
	}
	values, targets := make([]any, len(columns)), make([]any, len(columns))
	for i := range values {
		targets[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return err
		}
		if deleted >= 0 && values[deleted] != nil && dumpText(values[deleted]) != "0" {
			return errDumpDeleted
		}
		out.WriteString("INSERT INTO `" + table.name + "` (`" + strings.Join(columns, "`, `") + "`) VALUES (")
		for i, value := range values {
			if i != 0 {
				out.WriteString(", ")
			}
			if value == nil {
				out.WriteString("'NULL'")
			} else {
				out.WriteString("'" + dumpEscaper.Replace(dumpText(value)) + "'")
			}
		}
		out.WriteString(");\n")
	}
	return rows.Err()
}

func dumpText(value any) string {
	switch v := value.(type) {
	case []byte:
		return string(v)
	case bool:
		if v {
			return "1"
		}
		return "0"
	}
	return fmt.Sprint(value)
}

// writeCharacterDump is PlayerDumpWriter::WriteDumpToFile (PlayerDump.cpp:750-776).
func (s *Server) writeCharacterDump(ctx context.Context, file string, guid uint64) error {
	if s.Config.PlayerDumpDisallowPaths && strings.ContainsAny(file, "\\/:") {
		return errDumpFileOpen
	}
	mode := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if s.Config.PlayerDumpDisallowOverwrite {
		mode = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	dump, err := s.dumpCharacter(ctx, guid)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(file, mode, 0o600)
	if err != nil {
		return errDumpFileOpen
	}
	if _, err = out.Write(dump); err != nil {
		out.Close()
		return errDumpFileOpen
	}
	if out.Close() != nil {
		return errDumpFileOpen
	}
	return nil
}

// parseDumpLine splits one INSERT line into its table, columns and values; a nil value is NULL and nil columns mean the old format without names.
func parseDumpLine(line string) (table string, columns []string, values []any, ok bool) {
	rest, ok := strings.CutPrefix(line, "INSERT INTO `")
	if !ok {
		return
	}
	if table, rest, ok = strings.Cut(rest, "` "); !ok {
		return
	}
	if names, tail, named := strings.Cut(rest, "`) VALUES ("); named && strings.HasPrefix(names, "(`") {
		columns, rest = strings.Split(names[2:], "`, `"), tail
	} else if rest, ok = strings.CutPrefix(rest, "VALUES ("); !ok {
		return
	}
	for {
		if rest, ok = strings.CutPrefix(rest, "'"); !ok {
			return
		}
		var text strings.Builder
		i := 0
		for ; i < len(rest) && rest[i] != '\''; i++ {
			c := rest[i]
			if c == '\\' && i+1 < len(rest) {
				i++
				switch c = rest[i]; c {
				case '0':
					c = 0
				case 'n':
					c = '\n'
				case 'r':
					c = '\r'
				case 'Z':
					c = 0x1a
				}
			}
			text.WriteByte(c)
		}
		if i == len(rest) {
			return table, columns, values, false
		}
		if value := text.String(); value == "NULL" {
			values = append(values, nil)
		} else {
			values = append(values, value)
		}
		rest = rest[i+1:]
		if tail, more := strings.CutPrefix(rest, ", "); more {
			rest = tail
			continue
		}
		return table, columns, values, strings.HasPrefix(rest, ")") && (columns == nil || len(columns) == len(values))
	}
}

// dumpColumns names a table's columns in order.
func (s *Server) dumpColumns(ctx context.Context, table string) ([]string, error) {
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT * FROM "+table+" LIMIT 0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rows.Columns()
}

// dumpNewID gives an old id its replacement, allocating one the first time it is seen.
func (s *Server) dumpNewID(ids map[dumpGUID]map[string]uint64, kind dumpGUID, old string) uint64 {
	if id, known := ids[kind][old]; known {
		return id
	}
	var id uint64
	switch kind {
	case dumpPet:
		id = uint64(s.generatePetNumber())
	case dumpMail:
		id = uint64(s.generateMailID())
	case dumpItem:
		id = uint64(s.generateItemGUID())
	case dumpEquipmentSet:
		id = newEquipmentSetGUID()
	}
	if ids[kind] == nil {
		ids[kind] = make(map[string]uint64)
	}
	ids[kind][old] = id
	return id
}

// dumpGUIDFor picks the character guid of a loaded dump: the asked one when it is free, otherwise the next one.
func (s *Server) dumpGUIDFor(ctx context.Context, guid uint64) (uint64, error) {
	if guid != 0 {
		if err := s.initializeCharacterGUIDs(ctx); err != nil {
			return 0, err
		}
		s.characterGUIDMu.Lock()
		used := guid <= s.characterGUIDNext
		s.characterGUIDMu.Unlock()
		var taken int
		if used && s.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM characters WHERE guid = ?", guid).Scan(&taken) == nil && taken == 0 {
			return guid, nil
		}
	}
	return s.allocateCharacterGUID(ctx)
}

// loadCharacterDump is PlayerDumpReader::LoadDump (PlayerDump.cpp:800-1010); every value is bound, so the file's text never runs as SQL.
func (s *Server) loadCharacterDump(ctx context.Context, input io.Reader, account uint32, name string, guid uint64) error {
	db := s.CharactersStore.DB
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(guid) FROM characters WHERE account = ?", account).Scan(&count); err != nil {
		return err
	}
	if count >= 10 {
		return errDumpTooManyCharacter
	}
	guid, err := s.dumpGUIDFor(ctx, guid)
	if err != nil {
		return err
	}
	name = normalizePlayerName(name)
	var taken int
	if s.checkPlayerNameForLocale(name, 0, true) != 0 || db.QueryRowContext(ctx, "SELECT COUNT(*) FROM characters WHERE name = ?", name).Scan(&taken) != nil || taken != 0 {
		name = ""
	}
	var lastSet uint64
	if db.QueryRowContext(ctx, "SELECT COALESCE(MAX(setguid), 0) FROM character_equipmentsets").Scan(&lastSet) == nil {
		reserveEquipmentSetGUID(lastSet)
	}
	known := make(map[string][]string)
	for _, table := range dumpTables {
		if known[table.name], err = s.dumpColumns(ctx, table.name); err != nil {
			return err
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids := make(map[dumpGUID]map[string]uint64)
	reader := bufio.NewReader(input)
	for {
		line, readErr := reader.ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			return errDumpBroken
		}
		if line = strings.Trim(line, " \t\n\r\a"); line != "" && !strings.HasPrefix(line, "IMPORTANT NOTE:") {
			tableName, columns, values, ok := parseDumpLine(line)
			i := slices.IndexFunc(dumpTables, func(t dumpTable) bool { return t.name == tableName })
			if !ok || i < 0 {
				return errDumpBroken
			}
			if columns == nil {
				columns = known[tableName]
			}
			if len(columns) != len(values) || slices.ContainsFunc(columns, func(c string) bool { return !slices.Contains(known[tableName], c) }) {
				return errDumpBroken
			}
			for field, kind := range dumpTables[i].fields {
				at := slices.Index(columns, field)
				if at < 0 {
					return errDumpBroken
				}
				switch kind {
				case dumpAccount:
					values[at] = account
				case dumpCharacter:
					values[at] = guid
				case dumpNull:
					values[at] = nil
				default:
					old, _ := values[at].(string)
					if kind == dumpItem && (old == "" || old == "0") {
						continue
					}
					id := s.dumpNewID(ids, kind, old)
					if id == 0 {
						return errDumpBroken
					}
					values[at] = id
				}
			}
			if tableName == "characters" {
				at, login := slices.Index(columns, "name"), slices.Index(columns, "at_login")
				if at < 0 || login < 0 {
					return errDumpBroken
				}
				if name == "" {
					suffix := fmt.Sprintf("%X", guid)
					original, _ := values[at].(string)
					runes := []rune(original)
					name = string(runes[:min(len(runes), 12-len(suffix))]) + suffix
					values[login] = 1
				}
				values[at] = name
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO `"+tableName+"` (`"+strings.Join(columns, "`, `")+"`) VALUES (?"+strings.Repeat(", ?", len(values)-1)+")", values...); err != nil {
				s.debug("character dump row failed", "table", tableName, "error", err)
				return errDumpBroken
			}
		}
		if readErr == io.EOF {
			return tx.Commit()
		}
	}
}

// pdumpTarget reads the account and the optional name and guid that follow it (cs_character.cpp:863-895).
func (s *session) pdumpTarget(ctx context.Context, args []string) (account uint32, accountName, name string, guid uint64, ok bool) {
	if len(args) == 0 || len(args) > 3 {
		return
	}
	accountName = args[0]
	if account = s.accountIDByName(ctx, accountName); account == 0 {
		if id, err := strconv.ParseUint(accountName, 10, 32); err == nil {
			if accountName = s.accountNameByID(ctx, uint32(id)); accountName != "" {
				account = uint32(id)
			}
		}
	}
	if account == 0 {
		s.sendSysMessage(fmt.Sprintf("Account %s does not exist.", args[0]))
		return
	}
	if len(args) > 1 {
		if name = normalizePlayerName(args[1]); s.server.checkPlayerNameForLocale(name, 0, true) != 0 {
			s.sendSysMessage("Invalid character name!")
			return
		}
	}
	if len(args) > 2 {
		parsed, valid := parseCppBase0Int(args[2])
		if !valid || parsed < 0 || parsed > 0xFFFFFFFF {
			return
		}
		guid = uint64(parsed)
		var taken int
		if s.server.CharactersStore.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM characters WHERE guid = ?", guid).Scan(&taken) == nil && taken != 0 {
			s.sendSysMessage(fmt.Sprintf("The character guid %d is already in use!", guid))
			return
		}
	}
	return account, accountName, name, guid, true
}

// loadDumpFor loads a dump for the target and reports the result.
func (s *session) loadDumpFor(ctx context.Context, input io.Reader, args []string) {
	account, accountName, name, guid, ok := s.pdumpTarget(ctx, args)
	if !ok {
		return
	}
	switch err := s.server.loadCharacterDump(ctx, input, account, name, guid); err {
	case nil:
		s.refreshRealmCharacterCount(ctx, account)
		s.sendSysMessage("Character loaded successfully!")
	case errDumpTooManyCharacter:
		s.sendSysMessage(fmt.Sprintf("The account %s (%d) has reached maximum amount of allowed characters (client limitation).", accountName, account))
	case errDumpBroken:
		s.sendSysMessage("The dump file contains damaged data!")
	default:
		s.debug("character dump load failed", "error", err)
		s.sendSysMessage("Failed to load the character!")
	}
}

// handlePDumpCopy is HandlePDumpCopyCommand (cs_character.cpp:787-829).
func (s *session) handlePDumpCopy(ctx context.Context, args []string) bool {
	if len(args) < 2 {
		return false
	}
	target, rest, ok := s.resolveCharacterTarget(ctx, args)
	if !ok {
		return true
	}
	dump, err := s.server.dumpCharacter(ctx, target.guid)
	switch err {
	case nil:
		s.loadDumpFor(ctx, bytes.NewReader(dump), rest)
	case errDumpDeleted:
		s.sendSysMessage("Unable to dump deleted characters, aborting.")
	default:
		s.sendSysMessage("Character dump failed!")
	}
	return true
}

// handlePDumpLoad is HandlePDumpLoadCommand (cs_character.cpp:831-861).
func (s *session) handlePDumpLoad(ctx context.Context, args []string) bool {
	if len(args) < 2 {
		return false
	}
	file, err := os.Open(args[0])
	if err != nil {
		s.sendSysMessage("Failed to open file: " + args[0])
		return true
	}
	defer file.Close()
	s.loadDumpFor(ctx, file, args[1:])
	return true
}

// handlePDumpWrite is HandlePDumpWriteCommand (cs_character.cpp:897-921).
func (s *session) handlePDumpWrite(ctx context.Context, args []string) bool {
	if len(args) != 2 {
		return false
	}
	target, _, ok := s.resolveCharacterTarget(ctx, args[1:])
	if !ok {
		return true
	}
	switch s.server.writeCharacterDump(ctx, args[0], target.guid) {
	case nil:
		s.sendSysMessage("Character dumped successfully!")
	case errDumpFileOpen:
		s.sendSysMessage("Failed to open file: " + args[0])
	case errDumpDeleted:
		s.sendSysMessage("Unable to dump deleted characters, aborting.")
	default:
		s.sendSysMessage("Character dump failed!")
	}
	return true
}
