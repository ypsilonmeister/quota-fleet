package chain

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestDecideUnchangedFix(t *testing.T) {
	head, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	jobID := int64(3)
	snapshot := func(h *store.ChainFixHead, declared string) store.ChainSnapshot {
		return store.ChainSnapshot{
			Run: &store.ChainRun{ID: "r", Status: store.ChainRunRunning, DefinitionVersion: 2, DefinitionJSON: `{"stop_on_unchanged_fix":true}`,
				CurrentSeq: 3, Round: 2, MaxRounds: 3, MaxSteps: 9},
			Step:       &store.ChainStep{RunID: "r", Seq: 3, Step: store.ChainStepFix, Round: 2, JobID: &jobID},
			Job:        &store.Job{ID: jobID, Status: store.StatusDone, ChainRunID: "r", ChainSeq: 3},
			PrevReview: &store.ChainArtifact{Verdict: store.ChainBranchChangesNeeded, ReviewedCommit: head},
			FixHead:    h, FixDeclared: declared,
		}
	}
	observed := func(result, compared, sha string) *store.ChainFixHead {
		return &store.ChainFixHead{Seq: 3, Source: store.ChainFixHeadGitHub, Result: result, ComparedCommit: compared, HeadSHA: sha}
	}
	unavailable := &store.ChainFixHead{Seq: 3, Source: store.ChainFixHeadUnavailable}
	for name, tc := range map[string]struct {
		head     *store.ChainFixHead
		declared string
		stops    bool
	}{
		"unchanged":                {observed("unchanged", head, head), "", true},
		"changed wins declaration": {observed("changed", head, other), "no_change", false},
		"other compared commit":    {observed("unchanged", other, head), "", false},
		"other head":               {observed("unchanged", head, other), "", false},
		"unavailable declared":     {unavailable, "no_change", true},
		"unavailable":              {unavailable, "", false},
	} {
		s := snapshot(tc.head, tc.declared)
		d := Decide(s, time.Now(), 0)
		if tc.stops && d.StopReason != store.ChainStopFixNoChange {
			t.Errorf("%s: %+v", name, d)
		}
		if !tc.stops && (d.Action != store.ChainActionAdvance || d.NextStep != store.ChainStepReview) {
			t.Errorf("%s: %+v", name, d)
		}
		if again := Decide(s, time.Now(), 0); again.Key() != d.Key() {
			t.Errorf("%s: key is not stable", name)
		}
	}
	if d := Decide(snapshot(nil, "no_change"), time.Now(), 0); d.Action != store.ChainActionWait {
		t.Errorf("pending head: %+v", d)
	}
	s := snapshot(nil, "")
	s.PrevReview = nil
	if d := Decide(s, time.Now(), 0); d.Action != store.ChainActionAdvance {
		t.Errorf("no previous review: %+v", d)
	}
	a, b := snapshot(observed("unchanged", head, head), ""), snapshot(nil, "")
	c := snapshot(nil, "no_change")
	if a.Fingerprint() == b.Fingerprint() || b.Fingerprint() == c.Fingerprint() {
		t.Error("fix head and declaration must change the fingerprint")
	}
}

func TestStopOnUnchangedFixDefinition(t *testing.T) {
	v1 := `{"request_id":"r","title":"t","stop_on_unchanged_fix":true,"steps":{}}`
	if _, err := ParseDefinition([]byte(v1), 10); !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), "requires v2") {
		t.Errorf("v1: %v", err)
	}
	bad := `{"definition_version":2,"stop_on_unchanged_fix":"yes","steps":{}}`
	if _, err := ParseDefinition([]byte(bad), 10); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("non-bool: %v", err)
	}
}
