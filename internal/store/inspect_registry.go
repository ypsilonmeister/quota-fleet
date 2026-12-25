package store

import (
	"fmt"
	"strings"
)

// InspectColumns classifies every column of the schema for the inspection bundle, and is
// populated via registerInspectColumns from init() in the file that owns each table or
// ALTER TABLE migration. A column in "never" or a table not listed is not selected.
// A test fails when the schema has a column that is not classified here.
//
// Classes: default (output, masked), prompt / evaluation / notes (output only with that
// --include), parsed (a JSON document from which only listed fields are copied), match
// (read only to mask text, never output), never.
var InspectColumns = map[string]map[string]string{}

var validInspectClasses = map[string]bool{
	"default":    true,
	"prompt":     true,
	"evaluation": true,
	"notes":      true,
	"parsed":     true,
	"match":      true,
	"never":      true,
}

func registerInspectColumns(table string, groups map[string]string) {
	registerInspectColumnsInto(InspectColumns, table, groups)
}

func registerInspectColumnsInto(dst map[string]map[string]string, table string, groups map[string]string) {
	cols := dst[table]
	if cols == nil {
		cols = map[string]string{}
		dst[table] = cols
	}
	for class, names := range groups {
		if !validInspectClasses[class] {
			panic(fmt.Sprintf("inspect registry: unknown class %q for table %s", class, table))
		}
		for _, name := range strings.Fields(names) {
			if prev, exists := cols[name]; exists {
				panic(fmt.Sprintf("inspect registry: duplicate column %s.%s (already %q, got %q)", table, name, prev, class))
			}
			cols[name] = class
		}
	}
}
