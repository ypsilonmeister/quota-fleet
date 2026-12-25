package integration

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestValidatePaths(t *testing.T) {
	if err := ValidatePaths([]string{"a.go", "internal/x/**", "new/file.md"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "/a", "a//b", "a/../b", "./a", `a\b`, "a/*", "**", "a/**/b", "a/", "a\n", strings.Repeat("a", 257)} {
		if ValidatePaths([]string{bad}) == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if ValidatePaths(make([]string, MaxPaths+1)) == nil {
		t.Error("too many paths were accepted")
	}
}

func TestSharedAndOverlaps(t *testing.T) {
	if got := Shared([]string{"d/**", "a.go"}, []string{"d/x.go", "a.go", "e.go"}); !slices.Equal(got, []string{"a.go", "d/x.go"}) {
		t.Fatalf("shared %v", got)
	}
	if got := Shared([]string{"d/**"}, []string{"dx/a.go", "d"}); len(got) != 0 {
		t.Fatalf("shared %v", got)
	}
	subjects := []Subject{{ID: "a", Paths: []string{"x"}}, {ID: "b", Paths: []string{"x", "y"}}, {ID: "c", Paths: []string{"y"}}}
	if got := Overlaps(subjects); !slices.Equal(got, []Pair{{"a", "b", "x"}, {"b", "c", "y"}}) {
		t.Fatalf("overlaps %v", got)
	}
}

func TestSubjects(t *testing.T) {
	at := func(n int) time.Time { return time.Unix(int64(n), 0) }
	got := Subjects([]Run{
		{ID: "root", Created: at(1), PR: 1, Source: SourceDefinition, Paths: []string{"a"}},
		{ID: "resumed", Created: at(2), Parent: "root", PR: 1, Target: true},
		{ID: "other", Created: at(3), PR: 1, Target: true, Source: SourceDesign, Paths: []string{"b"}},
		{ID: "separate", Created: at(4), Target: true},
	})
	if len(got) != 2 || got[0].ID != "root" || got[0].RunID != "other" || got[0].PR != 1 || len(got[0].Members) != 3 || got[1].ID != "separate" {
		t.Fatalf("subjects %+v", got)
	}
}
