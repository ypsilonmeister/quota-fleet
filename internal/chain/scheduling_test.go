package chain

import (
	"errors"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestDefinitionHashSchedulingCompat(t *testing.T) {
	const body = `{"request_id":"hash","title":"t","workspace":{"host":"h1","workdir":"/srv/w"},"steps":{"implement":{"title":"i","agent":"codex","instructions":"do"},"review":{"title":"r","agent":"codex","instructions":"{{verdict.path}} {{verdict.nonce}}"},"fix":{"title":"f","agent":"codex","instructions":"fix"},"publish":{"title":"p","agent":"codex","instructions":"pub"}}}`
	// Computed with 667d090, before project and priority existed.
	const before = "985c7997ff67e49d722e4c9d30f33f71d21982f8e0886b1cba6a728831928eed"
	parse := func(extra string) (*Definition, string) {
		t.Helper()
		d, err := ParseDefinition([]byte("{"+extra+body[1:]), 10)
		if err != nil {
			t.Fatal(err)
		}
		_, hash, err := d.CanonicalJSON()
		if err != nil {
			t.Fatal(err)
		}
		return d, hash
	}
	for _, extra := range []string{"", `"priority":"normal",`, `"priority":" normal ","project":"",`, `"priority":null,`} {
		if _, hash := parse(extra); hash != before {
			t.Fatalf("%q hash=%s", extra, hash)
		}
	}
	d, hash := parse(`"project":"a","priority":"urgent",`)
	if hash == before {
		t.Fatal("labels do not change the hash")
	}
	for _, step := range []string{store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix, store.ChainStepPublish} {
		p, err := BuildStepParams(d, StepInput{Run: &store.ChainRun{ID: "r"}, Step: step, Seq: 1})
		if err != nil {
			if strings.Contains(err.Error(), "verdict") {
				continue
			}
			t.Fatal(err)
		}
		if p.Project != "a" || p.Priority != "urgent" {
			t.Fatalf("%s params=%q/%q", step, p.Project, p.Priority)
		}
	}
	if _, err := ParseDefinition([]byte(`{"project":"A",`+body[1:]), 10); !errors.Is(err, ErrInvalidDefinition) {
		t.Fatalf("err=%v", err)
	}
}
