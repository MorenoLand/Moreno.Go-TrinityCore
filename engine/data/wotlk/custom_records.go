package wotlk

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
)

// CustomTable is a world database table whose rows extend a DBC file (LOAD_DBC_EXT, DBCStores.cpp:400-404); Columns are the DBC fields its columns fill, in order.
type CustomTable struct {
	Table, File, Index string
	Columns            []int
	Floats, Strings    map[int]bool
}

func fieldRuns(runs ...[2]int) (fields []int) {
	for _, run := range runs {
		for field := run[0]; field <= run[1]; field++ {
			fields = append(fields, field)
		}
	}
	return fields
}

func fieldSet(fields []int) map[int]bool {
	set := make(map[int]bool, len(fields))
	for _, field := range fields {
		set[field] = true
	}
	return set
}

// CustomTables lists the extended stores with the columns marked present in DBCfmt.h:22, 113 and 117.
var CustomTables = []CustomTable{
	{Table: "achievement_dbc", File: "Achievement", Index: "ID", Columns: fieldRuns([2]int{0, 2}, [2]int{39, 39}, [2]int{41, 41}, [2]int{60, 61})},
	{Table: "spell_dbc", File: "Spell", Index: "Id", Columns: fieldRuns([2]int{0, 0}, [2]int{2, 12}, [2]int{14, 14}, [2]int{16, 16}, [2]int{28, 28}, [2]int{32, 32}, [2]int{34, 40}, [2]int{46, 46}, [2]int{49, 49}, [2]int{68, 103}, [2]int{107, 118}, [2]int{122, 130}, [2]int{136, 136}, [2]int{207, 214}, [2]int{216, 218}, [2]int{224, 225}), Floats: fieldSet(fieldRuns([2]int{77, 79}, [2]int{101, 103}, [2]int{216, 218})), Strings: fieldSet([]int{136})},
	{Table: "spelldifficulty_dbc", File: "SpellDifficulty", Index: "id", Columns: fieldRuns([2]int{0, 4})},
}

// AddCustomRecords appends database rows to a loaded DBC file (DBCDatabaseLoader::Load, DBCDatabaseLoader.cpp:55-175) and returns how many it added.
func (s *Store) AddCustomRecords(table CustomTable, rows [][]any) (int, error) {
	file, err := s.File(table.File)
	if err != nil {
		return 0, err
	}
	var records, strings []byte
	seen := make(map[uint32]struct{}, len(rows))
	for _, row := range rows {
		if len(row) != len(table.Columns) {
			return 0, fmt.Errorf("%s has %d columns, expected %d", table.Table, len(row), len(table.Columns))
		}
		record := make([]byte, file.RecordSize)
		for i, field := range table.Columns {
			if (field+1)*4 > len(record) {
				return 0, fmt.Errorf("%s field %d is outside %s.dbc", table.Table, field, table.File)
			}
			var value uint32
			if table.Strings[field] {
				value = file.StringBlockSize + uint32(len(strings))
				strings = append(append(strings, columnText(row[i])...), 0)
			} else if number, parseErr := columnNumber(row[i]); parseErr != nil {
				return 0, fmt.Errorf("%s field %d: %w", table.Table, field, parseErr)
			} else if table.Floats[field] {
				value = math.Float32bits(float32(number))
			} else {
				value = uint32(int64(number))
			}
			binary.LittleEndian.PutUint32(record[field*4:], value)
		}
		id := binary.LittleEndian.Uint32(record)
		if _, exists := file.Find(id); exists {
			return 0, fmt.Errorf("index %d already exists in dbc: %s", id, table.Table)
		}
		if _, exists := seen[id]; exists {
			return 0, fmt.Errorf("index %d is listed twice in %s", id, table.Table)
		}
		seen[id] = struct{}{}
		records = append(records, record...)
	}
	extended := file.Extend(records, strings)
	s.mu.Lock()
	s.files[table.File] = extended
	s.mu.Unlock()
	s.trajRanges.Store(nil)
	return len(rows), nil
}

func columnText(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case []byte:
		return string(v)
	}
	return fmt.Sprint(value)
}

func columnNumber(value any) (float64, error) {
	switch v := value.(type) {
	case nil:
		return 0, nil
	case int64:
		return float64(v), nil
	case uint64:
		return float64(v), nil
	case float64:
		return v, nil
	case float32:
		return float64(v), nil
	}
	return strconv.ParseFloat(columnText(value), 64)
}

// TalentRanks lists the rank chains of Talent.dbc with at least two ranks (SpellMgr::LoadSpellTalentRanks, SpellMgr.cpp).
func (s *Store) TalentRanks() ([][]uint32, error) {
	file, err := s.File("Talent")
	if err != nil {
		return nil, err
	}
	spells, err := s.File("Spell")
	if err != nil {
		return nil, err
	}
	var chains [][]uint32
	for index := 0; index < file.Records(); index++ {
		record, err := file.Record(index)
		if err != nil {
			return nil, err
		}
		var chain []uint32
		for field := 4; field < 9; field++ {
			id, err := record.Uint32(field)
			if err != nil {
				return nil, err
			}
			if _, known := spells.Find(id); id == 0 || !known {
				break
			}
			chain = append(chain, id)
		}
		if len(chain) > 1 {
			chains = append(chains, chain)
		}
	}
	return chains, nil
}
