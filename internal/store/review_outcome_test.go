package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/reviewoutcome"
	"github.com/ypsilonmeister/quota-fleet/internal/reviewoutcome/outcometest"
)

func TestReviewOutcomeStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "x.db")
	open := func() *Store {
		s, err := Open(ctx, path, Options{InstanceID: "i"})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// A database from before this feature: the tables are added, the rows stay.
	s := open()
	db := outcometest.DB(t, path)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	outcometest.Seed(t, db, outcometest.Review{JobID: 1, PR: 7, Verdict: "ok_to_merge", ReviewedCommit: "a",
		CapturedAt: at, Agent: "codex", Model: "gpt-5", PrevModel: "claude-x"})
	outcometest.Exec(t, db, `UPDATE jobs SET launched_model = 'gemini-9' WHERE id = 1`)
	outcometest.Exec(t, db, `DROP TABLE pr_outcomes`)
	outcometest.Exec(t, db, `DROP TABLE review_outcome_changes`)
	s.Close()
	open().Close()
	s = open()
	defer s.Close()

	now := at.Add(time.Hour)
	for range 2 {
		if err := s.SyncPROutcomeCandidates(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	due, err := s.ListDuePROutcomes(ctx, now, 20)
	if err != nil || len(due) != 1 || due[0].State != reviewoutcome.StateUnobserved || !due[0].LastReviewAt.Equal(at) {
		t.Fatalf("due = %+v err = %v", due, err)
	}
	reviews, _, err := s.ReviewOutcomeInputs(ctx)
	if err != nil || len(reviews) != 1 || reviews[0].Model != "gemini-9" || reviews[0].PrevModel != "claude-x" {
		t.Fatalf("reviews = %+v err = %v", reviews, err)
	}

	save := func(state, change string, decided, next *time.Time) {
		t.Helper()
		o := *due[0]
		o.State, o.HeadSHA, o.DecidedAt, o.ObservedAt, o.NextCheckAt = state, "h", decided, &now, next
		if err := s.SavePRObservation(ctx, o, func(string) string { return change }); err != nil {
			t.Fatal(err)
		}
	}
	// An invalid change_after rolls the pull request row back too.
	bad := *due[0]
	bad.State = reviewoutcome.StateOpen
	if err := s.SavePRObservation(ctx, bad, func(string) string { return "nope" }); err == nil {
		t.Fatal("want constraint error")
	}
	if o, err := s.GetChainPROutcome(ctx, "run-1"); err != nil || o.State != reviewoutcome.StateUnobserved {
		t.Fatalf("after rollback = %+v %v", o, err)
	}

	// A finished closed pull request is checked again after a newer verdict.
	save(reviewoutcome.StateClosed, "none", &now, nil)
	if err := s.SyncPROutcomeCandidates(ctx, now); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.ListDuePROutcomes(ctx, now, 20); len(d) != 0 {
		t.Fatalf("closed and finished is still due: %+v", d)
	}
	outcometest.Seed(t, db, outcometest.Review{JobID: 2, PR: 7, Verdict: "ok_to_merge", ReviewedCommit: "b",
		CapturedAt: now.Add(500 * time.Millisecond), Agent: "codex"})
	if err := s.SyncPROutcomeCandidates(ctx, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.ListDuePROutcomes(ctx, now.Add(time.Minute), 20); len(d) != 1 {
		t.Fatalf("reopen check not scheduled: %+v", d)
	}

	save(reviewoutcome.StateMerged, "sync_only", &now, nil)
	save(reviewoutcome.StateClosed, "changed", &now, &now)
	if err := s.SavePRCheckFailure(ctx, "R_1", 7, "server", now); err != nil {
		t.Fatal(err)
	}
	reviews, _, err = s.ReviewOutcomeInputs(ctx)
	if err != nil || len(reviews) != 2 {
		t.Fatal(err)
	}
	for _, r := range reviews {
		if r.State != reviewoutcome.StateMerged || r.ChangeAfter != "sync_only" || r.Failures != 0 {
			t.Fatalf("merged was overwritten: %+v", r)
		}
	}
	if _, err := s.GetChainPROutcome(ctx, "no-such-run"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}
