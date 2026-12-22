package runtime

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// A send failure is retried, and a waiting job survives a restart of the launcher.
func TestPreconditionBlockedReportAndRestart(t *testing.T) {
	e := newPreEnv(t)
	e.gh.status = 401
	job := e.job("blocked", prCondition)
	e.l.DrainOnce(e.ctx)
	e.notifier.fail = errors.New("webhook down")
	r := NewReconciler(ReconcilerOptions{Store: e.st, Adapter: e.ad, Notifier: e.notifier,
		Now: func() time.Time { return e.clock }, Logger: discardLogger()})
	reconcile := func() {
		t.Helper()
		if err := r.ReconcileOnce(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	e.notifier.fail = nil
	reconcile()
	reconcile()
	if reports := e.notifier.Reports(); len(reports) != 1 || reports[0].Kind != "precondition_blocked" {
		t.Fatalf("reports %+v", reports)
	}
	// A new launcher keeps the backoff, then launches once the App recovers.
	e.gh.status = 200
	e.boot()
	if n := e.l.DrainOnce(e.ctx); n != 0 {
		t.Fatalf("launched before the backoff: %d", n)
	}
	e.clock = e.clock.Add(time.Hour)
	if n := e.l.DrainOnce(e.ctx); n != 1 || e.ad.LaunchCalls(job.ID) != 1 {
		t.Fatalf("launched %d", n)
	}
}

type hookGitHub struct {
	*fakeGitHub
	hook func()
}

func (h *hookGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if h.hook != nil {
		h.hook()
		h.hook = nil
	}
	return h.fakeGitHub.RoundTrip(r)
}

// A chain cancelled while its step is being evaluated does not start the CLI, whether the
// evaluation passes or cannot observe.
func TestPreconditionChainCancelledWhileChecking(t *testing.T) {
	for _, status := range []int{200, 503} {
		e := newPreEnv(t)
		d := e.definition("pre-cancel", 3, "")
		parsed, err := statecheck.ParsePreconditions([]byte("[" + prCondition + "]"))
		if err != nil {
			t.Fatal(err)
		}
		d.Steps.Implement.Preconditions = parsed
		run := e.createDefinedRun(d)
		id := e.snapshot(run.ID).Job.ID
		e.gh.status = status
		e.l.stateGitHub.http.Transport = &hookGitHub{fakeGitHub: e.gh, hook: func() {
			if _, err := e.st.CancelChainRun(e.ctx, run.ID, "stop"); err != nil {
				t.Error(err)
			}
		}}
		if n := e.l.DrainOnce(e.ctx); n != 0 || e.ad.LaunchCalls(id) != 0 || e.attempts(id) != 0 {
			t.Fatalf("%d: launched %d", status, n)
		}
		job, err := e.st.GetJob(e.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if job.Status != store.StatusCancelled {
			t.Fatalf("%d: %s", status, job.Status)
		}
		var usage int
		if err := e.raw().QueryRow(`SELECT count(*) FROM jobs WHERE id=? AND (usage_start<>'' OR usage_end<>'')`, id).Scan(&usage); err != nil || usage != 0 {
			t.Fatalf("usage kept: %d %v", usage, err)
		}
	}
}
