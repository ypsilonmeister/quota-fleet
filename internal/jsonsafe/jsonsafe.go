// Package jsonsafe describes JSON decoding errors without quoting the input, so a secret
// sent by mistake is not echoed in a response or a log (docs/28).
package jsonsafe

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
)

// Describe turns err, returned while decoding raw into dst, into a message that names
// only the kind of error, API-defined keys and byte positions.
func Describe(err error, raw []byte, dst any) string {
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	switch {
	case errors.Is(err, statecheck.ErrInvalid), errors.Is(err, changeguard.ErrInvalid): // never quote input
		return err.Error()
	case errors.As(err, &syntax):
		return fmt.Sprintf("not valid JSON at byte %d", syntax.Offset)
	case errors.As(err, &mismatch):
		// Field and Type come from the destination struct; Value may quote a number.
		if mismatch.Field != "" {
			return fmt.Sprintf("cannot unmarshal into field %s (want %s) at byte %d", mismatch.Field, mismatch.Type.Kind(), mismatch.Offset)
		}
		return fmt.Sprintf("cannot unmarshal into %s at byte %d", mismatch.Type.Kind(), mismatch.Offset)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected end of JSON"
	case strings.Contains(err.Error(), "unknown field"):
		if dst != nil {
			var first json.RawMessage
			if json.NewDecoder(strings.NewReader(string(raw))).Decode(&first) == nil {
				if path, keys, ok := unknownKey(first, reflect.TypeOf(dst), ""); ok {
					if path == "" {
						path = "the top-level object"
					}
					return fmt.Sprintf("unknown key in %s (allowed: %s)", path, strings.Join(keys, ", "))
				}
			}
		}
		return "unknown key"
	}
	return "could not decode JSON"
}

var unmarshaler = reflect.TypeFor[json.Unmarshaler]()

// unknownKey finds the first object holding a key its struct type does not define. path
// is built from defined names only.
func unknownKey(raw json.RawMessage, t reflect.Type, path string) (string, []string, bool) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(unmarshaler) {
		return "", nil, false
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return "", nil, false
		}
		for i, item := range items {
			if p, k, ok := unknownKey(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); ok {
				return p, k, true
			}
		}
	case reflect.Struct:
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil {
			return "", nil, false
		}
		fields := map[string]reflect.Type{}
		var names []string
		for _, f := range reflect.VisibleFields(t) {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() || name == "-" || (f.Anonymous && name == "") {
				continue
			}
			if name == "" {
				name = f.Name
			}
			fields[strings.ToLower(name)] = f.Type
			names = append(names, name)
		}
		keys := make([]string, 0, len(object))
		for k := range object {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if _, ok := fields[strings.ToLower(k)]; !ok {
				return path, names, true
			}
		}
		for _, name := range names {
			for _, k := range keys {
				if strings.EqualFold(k, name) {
					child := strings.TrimPrefix(path+"."+name, ".")
					if p, a, ok := unknownKey(object[k], fields[strings.ToLower(name)], child); ok {
						return p, a, true
					}
				}
			}
		}
	}
	return "", nil, false
}
