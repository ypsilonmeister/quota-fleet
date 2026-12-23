package secretscan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

const (
	unknownSegment = "[unknown]"
	maxJSONDepth   = 64
)

// JSONInputs returns every string of raw (values and object keys, repeated keys
// included) as a field input named by its JSON path. Path segments that dst, the type the
// document is decoded into, does not define are written as [unknown]. Reading stops at the
// first syntax error: such a document registers nothing. Nesting does not end the scan: below
// maxJSONDepth every string is still returned, named by the path at that depth.
func JSONInputs(raw []byte, dst any) []Input {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out []Input
	var walk func(t reflect.Type, path string, depth int) bool
	var flatten func(path string) bool
	walk = func(t reflect.Type, path string, depth int) bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		t = concrete(t)
		switch v := tok.(type) {
		case string:
			out = append(out, TextInput(SourceField, path, v))
		case json.Delim:
			if depth >= maxJSONDepth {
				return flatten(path)
			}
			for i := 0; dec.More(); i++ {
				if v == '[' {
					var elem reflect.Type
					if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
						elem = t.Elem()
					}
					if !walk(elem, fmt.Sprintf("%s[%d]", path, i), depth+1) {
						return false
					}
					continue
				}
				kt, err := dec.Token()
				if err != nil {
					return false
				}
				key, _ := kt.(string)
				name, child := field(t, key)
				next := strings.TrimPrefix(path+"."+name, ".")
				out = append(out, TextInput(SourceField, next, key))
				if !walk(child, next, depth+1) {
					return false
				}
			}
			if _, err := dec.Token(); err != nil {
				return false
			}
		}
		return true
	}
	// flatten reads the rest of the container just opened without recursing, so that paths
	// and the stack stay bounded.
	flatten = func(path string) bool {
		for open := 1; open > 0; {
			tok, err := dec.Token()
			if err != nil {
				return false
			}
			switch v := tok.(type) {
			case string:
				out = append(out, TextInput(SourceField, path, v))
			case json.Delim:
				if v == '{' || v == '[' {
					open++
				} else {
					open--
				}
			}
		}
		return true
	}
	// Trailing documents are scanned too.
	for walk(reflect.TypeOf(dst), "", 0) {
	}
	return out
}

func concrete(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func field(t reflect.Type, key string) (string, reflect.Type) {
	if t == nil || t.Kind() != reflect.Struct {
		return unknownSegment, nil
	}
	for _, f := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.IsExported() && name != "" && name != "-" && strings.EqualFold(name, key) {
			// POST /jobs keeps these declarations raw.
			if f.Type == reflect.TypeFor[json.RawMessage]() {
				switch name {
				case "state_checks":
					return name, reflect.TypeFor[statecheck.List]()
				case "change_guard":
					return name, reflect.TypeFor[changeguard.Guard]()
				case "preconditions":
					return name, reflect.TypeFor[statecheck.Preconditions]()
				}
			}
			return name, f.Type
		}
	}
	return unknownSegment, nil
}
