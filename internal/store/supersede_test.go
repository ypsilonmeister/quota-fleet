package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// docs/20-held-supersede.md, Issue #23.

func keyed(reqID, key string) CreateJobParams {
	return CreateJobParams{RequestID: reqID, Title: "publish", SupersedeKey: key}
}

// owned registers so that it cancels only its own owner's entries, which lets older
// entries of one key stay side by side until an unrestricted registration.
func owned(reqID, key string) CreateJobParams {
	p := keyed(reqID, key)
	p.CreatedBy, p.SupersedeOwnOnly = reqID, true
	return p
}

func mustCreate(t *testing.T, st *Store, p CreateJobParams) *Job {
	t.Helper()
	j, _, err := st.CreateJob(context.Background(), p)
	if err != nil {
		t.Fatalf("CreateJob %s: %v", p.RequestID, err)
	}
	return j
}

func mustHold(t *testing.T, st *Store, p CreateJobParams) *HeldJob {
	t.Helper()
	h, _, err := st.HoldJob(context.Background(), HoldJobParams{RequestID: p.RequestID, Pool: "claude", Payload: p})
	if err != nil {
		t.Fatalf("HoldJob %s: %v", p.RequestID, err)
	}
	return h
}

func jobStatus(t *testing.T, st *Store, id int64) Status {
	t.Helper()
	j, err := st.GetJob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return j.Status
}

func heldStatus(t *testing.T, st *Store, id string) HeldStatus {
	t.Helper()
	h, err := st.GetHeldJob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return h.Status
}

func jobInfo(t *testing.T, st *Store, id int64) SupersedeInfo {
	t.Helper()
	info, err := st.JobSupersedeInfo(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func heldInfo(t *testing.T, st *Store, id string) SupersedeInfo {
	t.Helper()
	m, err := st.HeldSupersedeInfo(context.Background(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	return m[id]
}

func countRows(t *testing.T, st *Store, table string) int {
	t.Helper()
	var n int
	if err := st.readDB.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSupersedeCancelsOnlyUnstartedOfSameKey(t *testing.T) {
	for _, newerIsHold := range []bool{false, true} {
		t.Run(fmt.Sprintf("hold=%t", newerIsHold), func(t *testing.T) {
			ctx := context.Background()
			st := openTestStore(t)
			claim := func(j *Job) *Job {
				c, ok, err := st.ClaimByID(ctx, j.ID, 10)
				if err != nil || !ok {
					t.Fatalf("claim: %v %v", ok, err)
				}
				return c
			}
			done := claim(mustCreate(t, st, owned("done", "k")))
			if _, err := st.Complete(ctx, done.ID, done.ClaimedBy, "ok"); err != nil {
				t.Fatal(err)
			}
			failed := claim(mustCreate(t, st, owned("failed", "k")))
			if _, err := st.Fail(ctx, failed.ID, failed.ClaimedBy, "no"); err != nil {
				t.Fatal(err)
			}
			claimed := claim(mustCreate(t, st, owned("claimed", "k")))
			queued := mustCreate(t, st, owned("queued", "k"))
			wp := owned("waiting", "k")
			wp.ParentID = &claimed.ID
			waiting := mustCreate(t, st, wp)
			held := mustHold(t, st, owned("held", "k"))
			otherKey := mustCreate(t, st, owned("other", "k2"))
			noKey := mustCreate(t, st, CreateJobParams{RequestID: "nokey", Title: "publish"})

			var info SupersedeInfo
			if newerIsHold {
				info = heldInfo(t, st, mustHold(t, st, keyed("new", "k")).ID)
			} else {
				info = jobInfo(t, st, mustCreate(t, st, keyed("new", "k")).ID)
			}

			for id, want := range map[int64]Status{
				done.ID: StatusDone, failed.ID: StatusFailed, claimed.ID: StatusClaimed, queued.ID: StatusCancelled,
				waiting.ID: StatusCancelled, otherKey.ID: StatusQueued, noKey.ID: StatusQueued,
			} {
				if got := jobStatus(t, st, id); got != want {
					t.Errorf("job %d = %s, want %s", id, got, want)
				}
			}
			h, err := st.GetHeldJob(ctx, held.ID)
			if err != nil || h.Status != HeldStatusCancelled || h.CancelReason != "superseded: newer registration request_id=new supersede_key=k" {
				t.Fatalf("held: %+v %v", h, err)
			}
			q, _ := st.GetJob(ctx, queued.ID)
			if q.LastError != h.CancelReason {
				t.Errorf("job reason = %q", q.LastError)
			}
			if !reflect.DeepEqual(info.SupersededJobIDs, []int64{queued.ID, waiting.ID}) ||
				!reflect.DeepEqual(info.SupersededHeldIDs, []string{held.ID}) {
				t.Errorf("history: %+v", info)
			}
		})
	}
}

func TestSupersedeDoesNotCascadeAndReleasedJobIsAJob(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	held := mustHold(t, st, keyed("old", "repo#1/publish"))
	out, err := st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version, SelectedPool: "claude"})
	if err != nil || !out.Released {
		t.Fatalf("release: %+v %v", out, err)
	}
	parent := out.Job
	child := mustCreate(t, st, CreateJobParams{RequestID: "child", Title: "c", ParentID: &parent.ID})
	grandchild := mustCreate(t, st, CreateJobParams{RequestID: "grandchild", Title: "g", ParentID: &child.ID})
	other := mustCreate(t, st, keyed("other", "repo#2/publish"))

	newer := mustCreate(t, st, keyed("new", "repo#1/publish"))
	if got := jobStatus(t, st, parent.ID); got != StatusCancelled {
		t.Fatalf("released job = %s", got)
	}
	for _, id := range []int64{child.ID, grandchild.ID} {
		if got := jobStatus(t, st, id); got != StatusWaiting {
			t.Errorf("descendant %d = %s", id, got)
		}
	}
	if got := jobStatus(t, st, other.ID); got != StatusQueued {
		t.Errorf("other key = %s", got)
	}
	info := jobInfo(t, st, newer.ID)
	if !reflect.DeepEqual(info.SupersededJobIDs, []int64{parent.ID}) || info.SupersededHeldIDs != nil {
		t.Errorf("history: %+v", info)
	}
	if by := heldInfo(t, st, held.ID).SupersededBy; by == nil || by.JobID == nil || *by.JobID != newer.ID {
		t.Errorf("superseded_by: %+v", by)
	}

	// A waiting job whose ancestor was superseded cannot be depended on.
	p := keyed("onchild", "repo#3")
	p.ParentID = &grandchild.ID
	if _, _, err := st.CreateJob(ctx, p); !errors.Is(err, ErrParentTerminal) {
		t.Errorf("cancelled ancestor: %v", err)
	}
}

func TestSupersedeRejectionsLeaveOldEntries(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	old := mustCreate(t, st, keyed("old", "k"))
	middle := mustCreate(t, st, CreateJobParams{RequestID: "middle", Title: "m", ParentID: &old.ID})
	dead := mustCreate(t, st, CreateJobParams{RequestID: "dead", Title: "d"})
	if _, err := st.Cancel(ctx, dead.ID, "x"); err != nil {
		t.Fatal(err)
	}
	missing := int64(999)

	cases := map[string]struct {
		parent *int64
		draft  bool
		reqID  string
		key    string
		want   error
	}{
		"own parent":     {parent: &old.ID, reqID: "a", key: "k", want: ErrParentTerminal},
		"own ancestor":   {parent: &middle.ID, reqID: "b", key: "k", want: ErrParentTerminal},
		"draft":          {draft: true, reqID: "c", key: "k", want: ErrInvalidInput},
		"missing parent": {parent: &missing, reqID: "d", key: "k", want: ErrParentNotFound},
		"dead parent":    {parent: &dead.ID, reqID: "e", key: "k", want: ErrParentTerminal},
		"spaced id":      {reqID: " f", key: "k", want: ErrInvalidInput},
		"control":        {reqID: "g", key: "a\x01b", want: ErrInvalidInput},
		"too long":       {reqID: "h", key: strings.Repeat("k", 257), want: ErrInvalidInput},
	}
	for name, c := range cases {
		p := keyed(c.reqID, c.key)
		p.ParentID, p.Draft = c.parent, c.draft
		if _, _, err := st.CreateJob(ctx, p); !errors.Is(err, c.want) {
			t.Errorf("%s: job err = %v, want %v", name, err, c.want)
		}
		if _, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: p.RequestID, Pool: "claude", Payload: p}); !errors.Is(err, c.want) {
			t.Errorf("%s: hold err = %v, want %v", name, err, c.want)
		}
	}
	if got := jobStatus(t, st, old.ID); got != StatusQueued {
		t.Errorf("old = %s", got)
	}
	if n := countRows(t, st, "supersede_events"); n != 0 {
		t.Errorf("events = %d", n)
	}
	if n := countRows(t, st, "supersede_registrations"); n != 1 {
		t.Errorf("registrations = %d", n)
	}
	if n := countRows(t, st, "held_jobs"); n != 0 {
		t.Errorf("holds = %d", n)
	}
}

func TestSupersedeOwnOnly(t *testing.T) {
	st := openTestStore(t)
	mine := owned("me-1", "k")
	mine.CreatedBy = "me"
	a := mustCreate(t, st, owned("you", "k"))
	b := mustCreate(t, st, mine)
	mine.RequestID = "me-2"
	mustCreate(t, st, mine)
	if jobStatus(t, st, a.ID) != StatusQueued || jobStatus(t, st, b.ID) != StatusCancelled {
		t.Fatalf("own-only: %s %s", jobStatus(t, st, a.ID), jobStatus(t, st, b.ID))
	}
}

func TestSupersedeResend(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	job := mustCreate(t, st, keyed("job", "k"))
	if j, created, err := st.CreateJob(ctx, keyed("job", " k ")); err != nil || created || j.ID != job.ID {
		t.Fatalf("same key: %v %v", created, err)
	}
	for _, key := range []string{"", "K"} {
		if _, _, err := st.CreateJob(ctx, keyed("job", key)); !errors.Is(err, ErrConflict) {
			t.Errorf("job resend key %q: %v", key, err)
		}
		if _, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: "job", Payload: keyed("job", key)}); !errors.Is(err, ErrConflict) {
			t.Errorf("hold resend over job, key %q: %v", key, err)
		}
	}

	held := mustHold(t, st, keyed("held", "k2"))
	if h, created, err := st.HoldJob(ctx, HoldJobParams{RequestID: "held", Payload: keyed("held", "k2")}); err != nil || created || h.ID != held.ID {
		t.Fatalf("held resend: %v %v", created, err)
	}
	// Direct creation never takes over keyed held or cancelled work.
	for _, key := range []string{"k2", "", "other"} {
		if _, _, err := st.CreateJob(ctx, keyed("held", key)); !errors.Is(err, ErrConflict) {
			t.Errorf("create over held, key %q: %v", key, err)
		}
	}
	mustHold(t, st, keyed("newer", "k2"))
	if _, _, err := st.CreateJob(ctx, keyed("held", "k2")); !errors.Is(err, ErrConflict) {
		t.Errorf("create over superseded hold: %v", err)
	}
	if _, err := st.GetJobByRequestID(ctx, "held"); !errors.Is(err, ErrNotFound) {
		t.Errorf("superseded work revived: %v", err)
	}

	mustHold(t, st, CreateJobParams{RequestID: "plain", Title: "p"})
	if _, _, err := st.CreateJob(ctx, CreateJobParams{RequestID: "plain", Title: "p"}); err != nil {
		t.Errorf("keyless create over keyless hold: %v", err)
	}
}

func TestSupersedeKeylessWritesNothing(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	mustCreate(t, st, CreateJobParams{RequestID: "a", Title: "a"})
	h := mustHold(t, st, CreateJobParams{RequestID: "b", Title: "b"})
	if _, err := st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: h.ID, ExpectedVersion: h.Version}); err != nil {
		t.Fatal(err)
	}
	if countRows(t, st, "supersede_registrations")+countRows(t, st, "supersede_events") != 0 {
		t.Fatal("keyless registration wrote supersede rows")
	}
}

// missed puts a superseded hold back to held, as if registration had not cancelled it.
func missed(t *testing.T, st *Store, heldID string, dropHistory bool) {
	t.Helper()
	queries := []string{`UPDATE held_jobs SET status = 'held', cancel_reason = '', cancelled_at = NULL WHERE id = ?`}
	if dropHistory {
		queries = append(queries,
			`DELETE FROM supersede_events WHERE held_id = ?`,
			`UPDATE supersede_registrations SET superseded_by_seq = NULL WHERE held_id = ?`)
	}
	for _, q := range queries {
		if _, err := st.writeDB.ExecContext(context.Background(), q, heldID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSupersedeRecheckedOnReleaseAndReassign(t *testing.T) {
	for _, dropHistory := range []bool{true, false} {
		t.Run(fmt.Sprintf("dropHistory=%t", dropHistory), func(t *testing.T) {
			ctx := context.Background()
			st := openTestStore(t)
			old := mustHold(t, st, keyed("old", "k"))
			newer := mustHold(t, st, keyed("new", "k"))
			missed(t, st, old.ID, dropHistory)
			held, err := st.GetHeldJob(ctx, old.ID)
			if err != nil {
				t.Fatal(err)
			}

			// Reassignment is rejected whether or not it would release, and changes nothing.
			for _, gate := range []*GateDecision{nil, {Mode: "enforce", Decision: "would_pass", SelectedPool: "codex"}, {Mode: "enforce", Decision: "would_hold"}} {
				target := held.AgentTarget()
				if gate != nil {
					target.Pool = "codex"
				}
				_, err := st.ReassignHeldJob(ctx, held, AgentChange{Target: target, Reason: "r", Gate: gate})
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("reassign: %v", err)
				}
			}
			after, _ := st.GetHeldJob(ctx, old.ID)
			if !reflect.DeepEqual(after, held) || countRows(t, st, "jobs") != 0 || countRows(t, st, "gate_decisions") != 0 {
				t.Fatalf("reassign changed state: %+v", after)
			}

			out, err := st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: old.ID, ExpectedVersion: held.Version})
			if err != nil || out.Released || out.Job != nil || out.SupersededReason == "" || out.Held.Status != HeldStatusCancelled {
				t.Fatalf("release of superseded: %+v %v", out, err)
			}
			if n := countRows(t, st, "supersede_events"); n != 1 {
				t.Errorf("events = %d", n)
			}
			if got := heldInfo(t, st, newer.ID).SupersededHeldIDs; !reflect.DeepEqual(got, []string{old.ID}) {
				t.Errorf("history = %v", got)
			}
			out, err = st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: newer.ID, ExpectedVersion: newer.Version})
			if err != nil || !out.Released {
				t.Fatalf("release of newest: %+v %v", out, err)
			}
		})
	}
}

func TestSupersedeRequeueKeepsHistory(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	a := mustCreate(t, st, keyed("a", "k"))
	b := mustCreate(t, st, keyed("b", "k"))
	check := func(label string, by *int64) {
		t.Helper()
		got := jobInfo(t, st, a.ID).SupersededBy
		if (by == nil) != (got == nil) || by != nil && *got.JobID != *by {
			t.Errorf("%s: a superseded_by = %+v", label, got)
		}
		if h := jobInfo(t, st, b.ID).SupersededJobIDs; !reflect.DeepEqual(h, []int64{a.ID}) {
			t.Errorf("%s: b history = %v", label, h)
		}
	}
	check("after b", &b.ID)
	if _, ok, err := st.ClaimByID(ctx, b.ID, 10); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := st.Requeue(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	check("after requeue", nil)
	c := mustCreate(t, st, keyed("c", "k"))
	check("after c", &c.ID)
	if h := jobInfo(t, st, c.ID).SupersededJobIDs; !reflect.DeepEqual(h, []int64{a.ID}) {
		t.Errorf("c history = %v", h)
	}
}

func TestSupersedeConcurrent(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := st.CreateJob(ctx, keyed(fmt.Sprintf("c%d", i), "k")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var queued int
	if err := st.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE status = 'queued'`).Scan(&queued); err != nil || queued != 1 {
		t.Fatalf("queued = %d %v", queued, err)
	}

	// Claim against registration: whichever wins, a claimed job stays claimed.
	for i := range 20 {
		key := fmt.Sprintf("race%d", i)
		old := mustCreate(t, st, keyed(key+"-old", key))
		var claimed bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, ok, err := st.ClaimByID(ctx, old.ID, 100)
			claimed = ok && err == nil
		}()
		go func() {
			defer wg.Done()
			if _, _, err := st.CreateJob(ctx, keyed(key+"-new", key)); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		want := StatusCancelled
		if claimed {
			want = StatusClaimed
		}
		if got := jobStatus(t, st, old.ID); got != want {
			t.Fatalf("race %d: %s, want %s", i, got, want)
		}
	}
}

func TestSupersedeMigration(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	open := func() *Store {
		st, err := Open(ctx, path, Options{InstanceID: "mig"})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	old := mustCreate(t, st, CreateJobParams{RequestID: "before", Title: "b"})
	for _, table := range []string{"supersede_events", "supersede_registrations"} {
		if _, err := st.writeDB.ExecContext(ctx, `DROP TABLE `+table); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()
	_ = open().Close()
	st = open()
	defer st.Close()
	mustCreate(t, st, keyed("after", "k"))
	if got := jobStatus(t, st, old.ID); got != StatusQueued {
		t.Fatalf("pre-key job = %s", got)
	}
}

// A newer registration that may not supersede the hold does not block it.
func TestSupersedeRecheckHonoursOwnOnly(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	old := mustHold(t, st, owned("you", "k"))
	mustHold(t, st, owned("me", "k"))
	held, err := st.GetHeldJob(ctx, old.ID)
	if err != nil || held.Status != HeldStatusHeld {
		t.Fatalf("held: %+v %v", held, err)
	}
	out, err := st.ReleaseHeld(ctx, ReleaseHeldParams{HeldID: held.ID, ExpectedVersion: held.Version})
	if err != nil || !out.Released {
		t.Fatalf("release: %+v %v", out, err)
	}
}
