package runtime

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// The saved selection drives every later step, also after a restart.
func TestChainUsesSavedModelSelection(t *testing.T) {
	e := newChainEnv(t, "off")
	d := e.definition("sel", 3, "")
	d.Steps.Implement.Agent, d.Steps.Implement.Model = "", ""
	d.Steps.Review.Agent, d.Steps.Review.Model = "", ""
	d.Steps.Fix.Agent, d.Steps.Fix.Model = "", ""
	pick := func(step, model string) chain.StepSelection {
		return chain.StepSelection{Step: step, Agent: "codex", Model: model, Auto: true, Reason: step + " reason"}
	}
	sel := &chain.ModelSelection{Steps: []chain.StepSelection{pick("implement", "gpt-impl"), pick("review", "gpt-review"), pick("fix", "gpt-fix")}}
	raw, _ := json.Marshal(sel)
	js, hash, err := d.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := chain.NewRunID()
	first, reject, err := chain.PlanStep(e.ctx, e.adm, chain.ApplySelection(d, sel), chain.StepInput{
		Run: &store.ChainRun{ID: runID, Scope: d.Scope, Owner: "owner"}, Step: d.Start, Seq: 1})
	if err != nil || reject != nil {
		t.Fatal(err, reject)
	}
	if _, _, err := e.st.CreateChainRun(e.ctx, store.CreateChainRunParams{
		RequestID: d.RequestID, Owner: "owner", Title: d.Title, Scope: d.Scope, DefinitionJSON: js, DefinitionHash: hash,
		DefinitionVersion: d.EffectiveVersion(), SelectionJSON: string(raw), MaxRounds: d.MaxRounds, MaxSteps: d.StepBudget(),
		RunID: runID, FirstStep: d.Start, First: first,
	}); err != nil {
		t.Fatal(err)
	}
	check := func(step, model string) {
		t.Helper()
		s := e.snapshot(runID)
		if s.Step.Step != step || s.Job.Model != model || s.Job.SelectionMode != chain.SelectionModeChain || s.Job.SelectionReason != step+" reason" {
			t.Fatalf("step %s job %s (%s)", s.Step.Step, s.Job.Model, s.Job.SelectionReason)
		}
	}
	check("implement", "gpt-impl")
	e.finishCurrent(runID, "")
	e.sweep()
	check("review", "gpt-review")
	e.reopen()
	e.finishCurrent(runID, store.ChainBranchChangesNeeded)
	e.sweep()
	check("fix", "gpt-fix")
	e.finishCurrent(runID, "")
	e.sweep()
	check("review", "gpt-review")
}

// A hold made by the gate keeps the reason, and counts as pending work.
func TestHeldChainStepKeepsSelectionReason(t *testing.T) {
	e := newChainEnv(t, "enforce")
	e.snap.set(true)
	d := e.definition("held-sel", 3, "codex")
	d.Steps.Implement.Model = ""
	effective := chain.ApplySelection(d, &chain.ModelSelection{Steps: []chain.StepSelection{
		{Step: "implement", Model: "gpt-impl", Auto: true, Reason: "why"}}})
	js, hash, _ := d.CanonicalJSON()
	runID, _ := chain.NewRunID()
	first, reject, err := chain.PlanStep(e.ctx, e.adm, effective, chain.StepInput{
		Run: &store.ChainRun{ID: runID, Owner: "owner"}, Step: d.Start, Seq: 1})
	if err != nil || reject != nil || !first.Hold {
		t.Fatal(first.Hold, reject, err)
	}
	if _, _, err := e.st.CreateChainRun(e.ctx, store.CreateChainRunParams{
		RequestID: d.RequestID, Owner: "owner", Title: d.Title, DefinitionJSON: js, DefinitionHash: hash,
		DefinitionVersion: d.EffectiveVersion(), MaxRounds: 3, MaxSteps: 7, RunID: runID, FirstStep: d.Start, First: first,
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := e.st.LoadPendingSteps(e.ctx, time.Time{})
	if err != nil || len(pending) != 1 || pending[0].Held == nil || pending[0].Step != "implement" ||
		pending[0].Held.Payload.SelectionReason != "why" {
		t.Fatalf("pending: %+v %v", pending, err)
	}
}
