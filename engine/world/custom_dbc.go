package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

// loadCustomDBC adds the world database's *_dbc rows to the client data stores (DBCStores.cpp:400-404).
func (s *Server) loadCustomDBC(ctx context.Context) {
	if s.Data == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	for _, table := range wotlk.CustomTables {
		rows, err := s.customDBCRows(ctx, table)
		if err == nil && len(rows) != 0 {
			_, err = s.Data.AddCustomRecords(table, rows)
		}
		if err != nil && s.Logger != nil {
			s.Logger.Error("custom DBC rows not loaded", "table", table.Table, "error", err)
		} else if s.Logger != nil {
			s.Logger.Info("custom DBC rows loaded", "table", table.Table, "count", len(rows))
		}
	}
}

func (s *Server) customDBCRows(ctx context.Context, table wotlk.CustomTable) ([][]any, error) {
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT * FROM "+table.Table+" ORDER BY "+table.Index)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var result [][]any
	for rows.Next() {
		row := make([]any, len(columns))
		fields := make([]any, len(columns))
		for i := range row {
			fields[i] = &row[i]
		}
		if err := rows.Scan(fields...); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
