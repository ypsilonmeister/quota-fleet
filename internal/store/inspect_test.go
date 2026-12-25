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

func TestInspectRegistryValidation(t *testing.T) {
	t.Run("accepts all seven valid classes", func(t *testing.T) {
		reg := map[string]map[string]string{}
		registerInspectColumnsInto(reg, "t", map[string]string{
			"default":    "c1",
			"prompt":     "c2",
			"evaluation": "c3",
			"notes":      "c4",
			"parsed":     "c5",
			"match":      "c6",
			"never":      "c7",
		})
		for col, want := range map[string]string{
			"c1": "default", "c2": "prompt", "c3": "evaluation", "c4": "notes",
			"c5": "parsed", "c6": "match", "c7": "never",
		} {
			if got := reg["t"][col]; got != want {
				t.Errorf("reg[t][%s] = %q, want %q", col, got, want)
			}
		}
	})

	assertPanics := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic, got none")
				}
			}()
			fn()
		})
	}

	assertPanics("duplicate within single call", func() {
		reg := map[string]map[string]string{}
		registerInspectColumnsInto(reg, "t", map[string]string{
			"default": "col",
			"never":   "col",
		})
	})

	assertPanics("duplicate across calls", func() {
		reg := map[string]map[string]string{}
		registerInspectColumnsInto(reg, "t", map[string]string{"default": "col"})
		registerInspectColumnsInto(reg, "t", map[string]string{"never": "col"})
	})

	assertPanics("unknown class", func() {
		reg := map[string]map[string]string{}
		registerInspectColumnsInto(reg, "t", map[string]string{"bogus": "col"})
	})

	t.Run("jobs.project is deterministically default", func(t *testing.T) {
		if got := InspectColumns["jobs"]["project"]; got != "default" {
			t.Fatalf("InspectColumns[jobs][project] = %q, want %q", got, "default")
		}
	})
}
