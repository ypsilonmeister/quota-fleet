package chain

import (
	"errors"
	"strings"
	"testing"
)

// Issue #207: fresh_session is a boolean of the two reviewer steps only.
func TestFreshSessionDefinition(t *testing.T) {
	step := func(instructions, extra string) string {
		return `{"title":"t","agent":"codex","instructions":"` + instructions + `"` + extra + `}`
	}
	definition := func(implement, review string) string {
		return `{"request_id":"r","title":"t","workspace":{"workdir":"/w"},"steps":{"implement":` + step("do", implement) +
			`,"review":` + step("{{verdict.path}} {{verdict.nonce}}", review) +
			`,"fix":` + step("{{verdict.reviewed_commit}}", "") + `,"publish":` + step("{{verdict.reviewed_commit}}", "") + `}}`
	}
	hash := func(raw string) string {
		t.Helper()
		d, err := ParseDefinition([]byte(raw), 10)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		_, h, err := d.CanonicalJSON()
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	omitted := hash(definition("", ""))
	if got := hash(definition("", `,"fresh_session":false`)); got != omitted {
		t.Fatalf("false changes the hash: %s %s", got, omitted)
	}
	if got := hash(definition("", `,"fresh_session":true`)); got == omitted {
		t.Fatal("true does not change the hash")
	}
	for name, raw := range map[string]string{
		"null":          definition("", `,"fresh_session":null`),
		"string":        definition("", `,"fresh_session":"true"`),
		"number":        definition("", `,"fresh_session":1`),
		"other case":    definition("", `,"Fresh_Session":null`),
		"other step":    definition(`,"fresh_session":false`, ""),
		"other step on": definition(`,"fresh_session":true`, ""),
	} {
		if _, err := ParseDefinition([]byte(raw), 10); !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(strings.ToLower(err.Error()), "fresh_session") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
