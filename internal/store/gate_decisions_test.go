package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func gateDecisionFixture() GateDecision {
	measured := time.Date(2026, 11, 23, 10, 30, 0, 123, time.FixedZone("JST", 9*60*60))
	return GateDecision{
		Mode: "  ", RequestedPool: " primary ", AltPools: []string{"alt", "backup"},
		Decision: "would_pass", BlockedBy: " quota ", SelectedPool: " alt ",
		Bypassed: true, Reason: "checked ", MeasuredAt: &measured, DecidedAt: measured.Add(time.Minute),
	}
}

func assertGateDecisionRow(t *testing.T, st *Store, jobID int64, heldID string, held bool, mode, reason string, measured any) int64 {
	t.Helper()
	var id int64
	got := make([]any, 13)
	if err := st.readDB.QueryRow(`
		SELECT id, job_id, held_id, held, mode, requested_pool, alt_pools, decision,
			blocked_by, selected_pool, bypassed, reason, measured_at, decided_at
		FROM gate_decisions ORDER BY id DESC LIMIT 1
	`).Scan(&id, &got[0], &got[1], &got[2], &got[3], &got[4], &got[5], &got[6],
		&got[7], &got[8], &got[9], &got[10], &got[11], &got[12]); err != nil {
		t.Fatal(err)
	}
	var job any
	if jobID > 0 {
		job = jobID
	}
	heldValue := int64(0)
	if held {
		heldValue = 1
	}
	want := []any{job, heldID, heldValue, mode, "primary", `["alt","backup"]`, "would_pass",
		"quota", "alt", int64(1), reason, measured, "2026-11-23T01:31:00.000000123Z"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("saved columns = %#v, want %#v", got, want)
	}
	return id
}

const gateFixtureMeasuredAt = "2026-11-23T01:30:00.000000123Z"

func TestRecordGateDecisionNormalizedRow(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	d := gateDecisionFixture()
	d.HeldID, d.Held = " held-key ", true
	out, err := st.RecordGateDecision(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	id := assertGateDecisionRow(t, st, 0, "held-key", true, "dry-run", "checked", gateFixtureMeasuredAt)
	want := d
	want.ID, want.HeldID, want.Mode = id, "held-key", "dry-run"
	want.RequestedPool, want.BlockedBy, want.SelectedPool, want.Reason = "primary", "quota", "alt", "checked"
	measured := d.MeasuredAt.UTC()
	want.MeasuredAt, want.DecidedAt = &measured, d.DecidedAt.UTC()
	if out.ID <= 0 || !reflect.DeepEqual(*out, want) || out.MeasuredAt == d.MeasuredAt || &out.AltPools[0] == &d.AltPools[0] {
		t.Fatalf("returned %+v, want a normalized copy of %+v", out, want)
	}
	zero := time.Time{}
	d.MeasuredAt = &zero
	out, err = st.RecordGateDecision(ctx, d)
	if err != nil || out.MeasuredAt != nil {
		t.Fatalf("zero measurement: %+v, %v", out, err)
	}
	assertGateDecisionRow(t, st, 0, "held-key", true, "dry-run", "checked", nil)
}

func TestChainGateDecisionRows(t *testing.T) {
	for _, name := range []string{"job", "hold and release"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st := openTestStore(t)
			d := gateDecisionFixture()
			hold := name == "hold and release"
			run, _, err := st.CreateChainRun(ctx, CreateChainRunParams{
				RequestID: "chain-gate", Title: "chain", DefinitionJSON: "{}", DefinitionHash: "hash",
				DefinitionVersion: 1, MaxRounds: 1, MaxSteps: 4, FirstStep: ChainStepImplement,
				First: ChainStepWrite{Hold: hold, HoldPool: "primary", Gate: &d,
					Params: CreateJobParams{Title: "implement", Agent: "codex", Pool: "primary"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			snap, err := st.LoadChainSnapshot(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !hold {
				assertGateDecisionRow(t, st, snap.Job.ID, "", false, "dry-run", "checked", gateFixtureMeasuredAt)
				return
			}
			held := snap.Held
			assertGateDecisionRow(t, st, 0, held.ID, true, "dry-run", "checked", gateFixtureMeasuredAt)
			out, err := st.ReleaseHeld(ctx, ReleaseHeldParams{
				HeldID: held.ID, ExpectedVersion: held.Version, SelectedPool: "alt", Gate: &d,
			})
			if err != nil || !out.Released {
				t.Fatalf("release: %+v, %v", out, err)
			}
			assertGateDecisionRow(t, st, out.Job.ID, held.ID, false, "dry-run", "checked", gateFixtureMeasuredAt)
		})
	}
}

func assertNoGateDecisions(t *testing.T, st *Store) {
	t.Helper()
	var count int
	if err := st.readDB.QueryRow("SELECT count(*) FROM gate_decisions").Scan(&count); err != nil || count != 0 {
		t.Fatalf("gate decision count = %d, want 0: %v", count, err)
	}
}

func TestReassignGateDecisionCommitAndRollback(t *testing.T) {
	for _, name := range []string{"queued", "held", "released"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st := newAgentChangeStore(t, nil)
			d := gateDecisionFixture()
			d.SelectedPool = "alt"
			mode, reason := "dry-run", gateAgentReassignPrefix+" checked"
			if name == "released" {
				d.Mode, mode, reason = "enforce", "enforce", GateManualReleasePrefix+" reassigned checked"
			}
			change := AgentChange{Target: AgentTarget{Agent: "codex", Pool: "alt"}, Reason: "switch", Gate: &d}
			params := CreateJobParams{RequestID: name, Title: name, Agent: "codex", Pool: "primary"}
			if _, err := st.writeDB.Exec(`CREATE TRIGGER fail_agent_change BEFORE INSERT ON job_agent_changes
				WHEN EXISTS (SELECT 1 FROM gate_decisions)
				BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END`); err != nil {
				t.Fatal(err)
			}
			checkRollback := func(err error) {
				t.Helper()
				if err == nil || !strings.Contains(err.Error(), "injected audit failure") {
					t.Fatalf("expected audit failure, got %v", err)
				}
				assertNoGateDecisions(t, st)
				if _, err := st.writeDB.Exec("DROP TRIGGER fail_agent_change"); err != nil {
					t.Fatal(err)
				}
			}
			if name == "queued" {
				job, _, err := st.CreateJob(ctx, params)
				if err != nil {
					t.Fatal(err)
				}
				_, err = st.ReassignQueuedJob(ctx, job, change)
				checkRollback(err)
				after, err := st.GetJob(ctx, job.ID)
				if err != nil || !reflect.DeepEqual(after, job) {
					t.Fatalf("job after rollback: %+v, %v", after, err)
				}
				out, err := st.ReassignQueuedJob(ctx, job, change)
				if err != nil || out.Gate == nil {
					t.Fatalf("reassign queued: %+v, %v", out, err)
				}
				id := assertGateDecisionRow(t, st, job.ID, "", false, mode, reason, gateFixtureMeasuredAt)
				if out.Gate.ID <= 0 || out.Gate.ID != id {
					t.Fatalf("returned gate ID = %d, saved ID = %d", out.Gate.ID, id)
				}
				return
			}

			held, _, err := st.HoldJob(ctx, HoldJobParams{RequestID: name, Pool: params.Pool, Payload: params})
			if err != nil {
				t.Fatal(err)
			}
			_, err = st.ReassignHeldJob(ctx, held, change)
			checkRollback(err)
			after, err := st.GetHeldJob(ctx, held.ID)
			if err != nil || !reflect.DeepEqual(after, held) {
				t.Fatalf("hold after rollback: %+v, %v", after, err)
			}
			if _, err := st.GetJobByRequestID(ctx, name); !errors.Is(err, ErrNotFound) {
				t.Fatalf("job after rollback: %v", err)
			}
			out, err := st.ReassignHeldJob(ctx, held, change)
			if err != nil || out.Released != (name == "released") {
				t.Fatalf("reassign held: %+v, %v", out, err)
			}
			var jobID int64
			if out.Released {
				jobID = out.Job.ID
			}
			assertGateDecisionRow(t, st, jobID, held.ID, !out.Released, mode, reason, gateFixtureMeasuredAt)
		})
	}
}

func TestRequeueGateDecisionRollback(t *testing.T) {
	e := newRequeueEnv(t, true, 3)
	e.add(CreateJobParams{RequestID: "failover", Pool: "p", AltPools: []string{"q"}})
	job := e.claim()
	if out := e.hit(job); !out.Requeued {
		t.Fatalf("fixture did not requeue: %+v", out)
	}
	before := e.job(job.ID)
	d := gateDecisionFixture()
	verdict := &RequeueGateVerdict{Allow: true, SelectedPool: "q", Gate: &d}
	rollback := errors.New("fail after requeue failover")
	err := e.st.withImmediateTx(e.ctx, func(conn *sql.Conn) error {
		if err := e.st.applyRequeueFailover(e.ctx, conn, job.ID, verdict); err != nil {
			return err
		}
		var pool string
		if err := conn.QueryRowContext(e.ctx, `
			SELECT jobs.pool FROM jobs JOIN gate_decisions ON gate_decisions.job_id = jobs.id
			WHERE jobs.id = ?
		`, job.ID).Scan(&pool); err != nil {
			return err
		}
		if pool != "q" {
			return errors.New("failover did not update the pool before rollback")
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("expected injected failure, got %v", err)
	}
	assertNoGateDecisions(t, e.st)
	if after := e.job(job.ID); !reflect.DeepEqual(after, before) {
		t.Fatalf("job changed after rollback: %+v", after)
	}
	e.st.SetRequeueGate(func(context.Context, *Job, string, bool) RequeueGateVerdict { return *verdict })
	if got := e.claim(); got == nil || got.ID != job.ID || got.Pool != "q" {
		t.Fatalf("failover after rollback: %+v", got)
	}
	assertGateDecisionRow(t, e.st, job.ID, "", false, "dry-run", "checked", gateFixtureMeasuredAt)
}
