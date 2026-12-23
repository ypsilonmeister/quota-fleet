package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
)

// Every column of the migrated schema has to be classified for the inspection bundle.
func TestInspectColumnsCoverSchema(t *testing.T) {
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "x.db"), Options{InstanceID: "i"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.readDB.Query(`SELECT m.name, c.name FROM sqlite_schema m, pragma_table_info(m.name) c
		WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := map[string][]string{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			t.Fatal(err)
		}
		found[table] = append(found[table], column)
		if InspectColumns[table][column] == "" {
			t.Errorf("%s.%s is not classified in InspectColumns", table, column)
		}
	}
	for table, columns := range InspectColumns {
		for column := range columns {
			if !slices.Contains(found[table], column) {
				t.Errorf("InspectColumns names %s.%s, which the schema lacks", table, column)
			}
		}
	}
}
