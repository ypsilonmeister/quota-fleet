package chainselect

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	opus   = "claude-opus-5-5"
	sonnet = "claude-sonnet-5-5"
	astra  = "gpt-6.3-astra"
	helium = "gemini-helium-high"
	neon   = "gemini-4-neon-high"
)

var now = time.Date(2026, 12, 22, 8, 15, 0, 0, time.UTC)

func candidate(agent, model, effort string, weights ...string) config.ModelCandidate {
	return config.ModelCandidate{Agent: agent, Model: model, Effort: effort, Weights: weights}
}

func table() config.ModelSelectionConfig {
	step := func(c ...config.ModelCandidate) config.ModelSelectionStep {
		return config.ModelSelectionStep{Candidates: c}
	}
	return config.ModelSelectionConfig{Mode: "apply", Steps: map[string]config.ModelSelectionStep{
		"design":        step(candidate("claude", opus, "medium"), candidate("codex", astra, "medium")),
		"design_review": step(candidate("claude", sonnet, "medium"), candidate("codex", astra, "medium"), candidate("agy", helium, "")),
		"design_fix":    {Follow: "design", Effort: "low"},
		"implement":     step(candidate("claude", sonnet, "medium"), candidate("codex", astra, "medium"), candidate("agy", neon, "", "heavy")),
		"review":        step(candidate("codex", astra, "medium"), candidate("agy", helium, ""), candidate("claude", opus, "medium")),
		"fix":           {Follow: "implement", Effort: "low"},
	}}
}

var pools = map[string]config.PoolConfig{
	"claude":     {ShortWeeklyRatioPercent: ptr(9.0), AppliesTo: []config.PoolTarget{{Agent: "claude"}}},
	"codex":      {ShortWeeklyRatioPercent: ptr(15.9), AppliesTo: []config.PoolTarget{{Agent: "codex"}}},
	"agy-gemini": {AppliesTo: []config.PoolTarget{{Agent: "agy"}}},
}

func ptr[T any](v T) *T { return &v }

// snapshot gives the paces of the design's example: claude 0.93, codex 0.77, agy 1.11.
func snapshot(claude, codex, agy int) *quota.Snapshot {
	pool := func(weekly int, hours float64) quota.PoolSnapshot {
		return quota.PoolSnapshot{WeeklyRemainingPercent: weekly, WeeklyResetAt: ptr(now.Add(time.Duration(hours * float64(time.Hour)))),
			ShortRemainingPercent: ptr(90), ShortResetAt: ptr(now.Add(time.Hour)), MeasuredAt: now}
	}
	return &quota.Snapshot{MeasuredAt: now, Pools: map[string]quota.PoolSnapshot{
		"claude": pool(claude, 99.35), "codex": pool(codex, 111.2), "agy-gemini": pool(agy, 99.9)}}
}

func stat(pool, agent, model, effort, step string, solo, short, all int, weekly, shortMedian float64) store.UsageStat {
	gran := "integer_percent"
	if pool == "agy-gemini" {
		gran = "fractional"
	}
	return store.UsageStat{Pool: pool, Agent: agent, Model: model, Effort: effort, StepKind: step, Granularity: gran,
		SoloWeekly: store.WindowStat{N: solo, Median: weekly, Max: weekly},
		SoloShort:  store.WindowStat{N: short, Median: shortMedian, Max: shortMedian},
		AllWeekly:  store.WindowStat{N: all, Median: weekly, Max: weekly},
		AllShort:   store.WindowStat{N: all, Median: shortMedian, Max: shortMedian}, ComputedAt: now}
}

func stats() []store.UsageStat {
	return []store.UsageStat{
		stat("claude", "claude", opus, "medium", "design", 7, 7, 14, 1, 5),
		stat("claude", "claude", sonnet, "medium", "design_review", 19, 19, 32, 0, 3),
		stat("agy-gemini", "agy", helium, "", "design_review", 3, 3, 16, 0.8, 2.8),
		stat("claude", "claude", sonnet, "medium", "implement", 8, 7, 20, 1, 13),
		stat("codex", "codex", astra, "medium", "implement", 1, 1, 2, 2, 15),
		stat("codex", "codex", astra, "medium", "review", 6, 4, 4, 1, 6.5),
		stat("agy-gemini", "agy", helium, "", "review", 2, 2, 2, 0.2, 1),
		stat("claude", "claude", opus, "medium", "review", 9, 9, 12, 0, 3),
	}
}

type fields map[string]map[string]any

func definition(t *testing.T, start string, overrides fields) *chain.Definition {
	t.Helper()
	instr := map[string]string{
		"design": "d", "design_review": "{{verdict.path}} {{verdict.nonce}}", "design_fix": "f",
		"implement": "{{publish_target.path}} {{publish_target.nonce}}",
		"review":    "{{verdict.path}} {{verdict.nonce}} {{publish.repo}} {{publish.pr}}", "fix": "f",
	}
	names := []string{"implement", "review", "fix"}
	if start == "design" {
		names = append(names, "design", "design_review", "design_fix")
	}
	steps := map[string]any{"publish": map[string]any{"action": "gh_pr_ready"}}
	for _, n := range names {
		m := map[string]any{"title": n, "instructions": instr[n]}
		for k, v := range overrides[n] {
			m[k] = v
		}
		steps[n] = m
	}
	raw, _ := json.Marshal(map[string]any{"definition_version": 2, "publish_repo": "o/r", "request_id": "r", "title": "t",
		"start": start, "workspace": map[string]any{"workdir": "/w"}, "steps": steps})
	d, err := chain.ParseDefinition(raw, 10)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func input(t *testing.T, start string, overrides fields) Input {
	return Input{Def: definition(t, start, overrides), Config: table(), Pools: pools, Now: now,
		Snapshot: snapshot(57, 53, 68), Eval: quota.EvalOptions{Now: now, Pools: pools}, Stats: stats()}
}

func decisions(t *testing.T, in Input) map[string]chain.StepSelection {
	t.Helper()
	sel, err := Select(in)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]chain.StepSelection{}
	for _, s := range sel.Steps {
		out[s.Step] = s
	}
	return out
}

func want(t *testing.T, got map[string]chain.StepSelection, step, model, effort, code string) {
	t.Helper()
	s := got[step]
	if s.Model != model || s.Effort != effort || s.Code != code {
		t.Errorf("%s: got %s effort=%q (%s), want %s effort=%q (%s)\n%s", step, s.Model, s.Effort, s.Code, model, effort, code, s.Reason)
	}
}

func TestDesignExample(t *testing.T) {
	in := input(t, "design", nil)
	got := decisions(t, in)
	want(t, got, "design", opus, "medium", CodeDefault)
	want(t, got, "design_review", sonnet, "medium", CodeDefault)
	want(t, got, "design_fix", opus, "low", CodeFollow)
	want(t, got, "implement", sonnet, "medium", CodeDefault)
	want(t, got, "fix", sonnet, "low", CodeFollow)
	want(t, got, "review", astra, "medium", CodeDefaultAlternativeShortStats)
	if c := got["review"].Cost; c.Converted || c.Weekly != 1 || c.Basis != "solo" {
		t.Errorf("review cost: %+v", c)
	}
	if !strings.Contains(got["review"].Reason, "short n=4 is below 5") || !strings.Contains(got["review"].Reason, "same family as implement") {
		t.Errorf("reason:\n%s", got["review"].Reason)
	}
	// Claude carries the design and design review cost when implement is decided.
	if c := got["implement"].PoolState.Committed; c < 0.71 || c > 0.73 {
		t.Errorf("committed = %v", c)
	}
	again := decisions(t, in)
	if !reflect.DeepEqual(got, again) {
		t.Error("the same input gave a different result")
	}
}

func TestReasonCodes(t *testing.T) {
	// Heavy work may use the heavy-only candidate; the default stays first.
	heavy := input(t, "implement", fields{"implement": {"weight": "heavy", "agent": "agy"}})
	got := decisions(t, heavy)
	want(t, got, "implement", neon, "", CodeDefaultInsufficient)
	want(t, got, "review", astra, "medium", CodeDefault)

	in := input(t, "implement", nil)
	in.Stats = nil
	got = decisions(t, in)
	want(t, got, "implement", sonnet, "medium", CodeDefaultNoStats)

	stale := input(t, "implement", nil)
	stale.Now = now.Add(4 * time.Hour)
	stale.Eval.Now = now
	want(t, decisions(t, stale), "implement", sonnet, "medium", CodeDefaultNoStats)

	in = input(t, "implement", nil)
	in.Snapshot = nil
	got = decisions(t, in)
	want(t, got, "implement", sonnet, "medium", CodeDefaultUsageUnavailable)
	want(t, got, "review", astra, "medium", CodeDefaultUsageUnavailable)

	in = input(t, "implement", nil)
	in.Snapshot = snapshot(0, 0, 0)
	got = decisions(t, in)
	want(t, got, "implement", sonnet, "medium", CodeDefaultAllBlocked)
	want(t, got, "review", astra, "medium", CodeDefaultAllBlocked)

	// The default's pool is exhausted: the next candidate with statistics, or without.
	in = input(t, "implement", nil)
	in.Snapshot = snapshot(0, 53, 68)
	got = decisions(t, in)
	want(t, got, "implement", astra, "medium", CodeNextHealthyInsufficient)
	want(t, got, "review", helium, "", CodeFamilySeparation)

	in = input(t, "design", nil)
	in.Snapshot = snapshot(0, 53, 68)
	want(t, decisions(t, in), "design_review", helium, "", CodeDefaultUnavailable)

	// A pool that would end the week with quota to spare wins.
	in = input(t, "design", nil)
	in.Snapshot = snapshot(30, 53, 90)
	want(t, decisions(t, in), "design_review", helium, "", CodePaceSurplus)
}

func TestExplicitFieldsAndFamilies(t *testing.T) {
	// Implement fixed to codex: review must leave the gpt family.
	got := decisions(t, input(t, "implement", fields{"implement": {"agent": "codex", "model": astra}}))
	want(t, got, "implement", astra, "", chain.SelectionExplicit)
	want(t, got, "fix", astra, "low", CodeFollow)
	want(t, got, "review", helium, "", CodeFamilySeparation)

	// Review fixed to claude: implement and fix leave the claude family.
	got = decisions(t, input(t, "implement", fields{"review": {"agent": "claude", "model": opus}}))
	want(t, got, "implement", astra, "medium", CodeDefaultInsufficient)
	want(t, got, "fix", astra, "low", CodeFollow)

	// Both fixed: the same family is accepted.
	got = decisions(t, input(t, "implement", fields{"implement": {"agent": "claude", "model": opus}, "review": {"agent": "claude", "model": opus}}))
	want(t, got, "review", opus, "", chain.SelectionExplicit)
	want(t, got, "fix", opus, "low", CodeFollow)

	// A conflicting fix leaves follow and chooses from implement's candidates.
	got = decisions(t, input(t, "implement", fields{"fix": {"agent": "codex"}}))
	want(t, got, "implement", sonnet, "medium", CodeDefault)
	want(t, got, "review", helium, "", CodeFamilySeparation)
	if f := got["fix"]; f.Model != astra || f.Code != CodeFollowConflict {
		t.Errorf("fix: %+v", f)
	}

	// Only effort given: the candidate keeps it.
	got = decisions(t, input(t, "implement", fields{"implement": {"effort": "high"}, "fix": {"effort": "medium"}}))
	want(t, got, "implement", sonnet, "high", CodeDefaultInsufficient) // statistics are per effort
	want(t, got, "fix", sonnet, "medium", CodeFollow)

	// Model only fills the agent.
	got = decisions(t, input(t, "implement", fields{"implement": {"model": astra}}))
	if got["implement"].Agent != "codex" || !got["implement"].Auto {
		t.Errorf("implement: %+v", got["implement"])
	}

	// Pool keeps the compatible candidates.
	got = decisions(t, input(t, "implement", fields{"implement": {"pool": "codex"}}))
	if got["implement"].Model != astra {
		t.Errorf("implement: %+v", got["implement"])
	}

	for name, o := range map[string]fields{
		"unknown model": {"implement": {"model": "claude-unknown"}},
		"review family": {"review": {"agent": "claude"}, "implement": {"agent": "claude", "model": opus}},
	} {
		if _, err := Select(input(t, "implement", o)); !errors.Is(err, ErrNoCandidate) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestUsableCandidatesAndShortWindow(t *testing.T) {
	in := input(t, "implement", nil)
	in.Usable = func(agent, _ string) error {
		if agent == "claude" {
			return errors.New("not on this host")
		}
		return nil
	}
	got := decisions(t, in)
	if got["implement"].Model != astra {
		t.Errorf("implement: %+v", got["implement"])
	}

	// The first step does not start in a short window without room for it.
	in = input(t, "implement", nil)
	ps := in.Snapshot.Pools["claude"]
	ps.ShortRemainingPercent = ptr(17) // 17-5 < median 13
	in.Snapshot.Pools["claude"] = ps
	if got := decisions(t, in); got["implement"].Model != astra {
		t.Errorf("implement: %+v", got["implement"])
	}
	// Every candidate being short floored keeps them all.
	for name, p := range in.Snapshot.Pools {
		p.ShortRemainingPercent = ptr(5)
		in.Snapshot.Pools[name] = p
	}
	want(t, decisions(t, in), "implement", sonnet, "medium", CodeDefault)
}

func TestPendingWork(t *testing.T) {
	snap := snapshot(57, 53, 68)
	job := func(id int64, status store.Status, model string, done time.Time) store.PendingStep {
		return store.PendingStep{Step: "review", Round: 2, Job: &store.Job{ID: id, Status: status, Agent: "codex", Model: model,
			UpdatedAt: done, CompletedAt: &done}}
	}
	held := store.PendingStep{Step: "implement", Held: &store.HeldJob{Pool: "claude",
		Payload: store.CreateJobParams{Agent: "claude", Model: sonnet, Effort: "medium"}}}
	def := definition(t, "implement", fields{"implement": {"agent": "claude", "model": sonnet},
		"review": {"agent": "codex", "model": astra}, "fix": {"agent": "claude", "model": sonnet}})
	raw, _, err := def.CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	works, err := Pending(
		[]store.PendingStep{job(1, store.StatusQueued, astra, now), job(2, store.StatusDone, astra, now.Add(-time.Minute)),
			job(3, store.StatusDone, astra, now.Add(time.Minute)), held},
		[]store.RunningChain{{Run: &store.ChainRun{DefinitionJSON: raw}, Step: "fix", Round: 2}}, snap, pools)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range works {
		got = append(got, w.Pool+"/"+w.StepKind)
	}
	// The done job measured before the snapshot is already in it; a running fix owes a re-review.
	if exp := []string{"codex/review_r2", "codex/review_r2", "claude/implement", "codex/review_r2"}; !reflect.DeepEqual(got, exp) {
		t.Fatalf("pending = %v, want %v", got, exp)
	}

	// Unknown costs are counted, not guessed; fractional costs are not truncated.
	in := input(t, "implement", nil)
	in.Pending = []Work{{Pool: "claude", StepKind: ""}, {Agent: "claude", Model: opus, Effort: "medium", Pool: "claude", StepKind: "design"}}
	s := decisions(t, in)["implement"].PoolState
	if s.CommittedUnknown != 1 || s.Committed < 0.449 || s.Committed > 0.451 {
		t.Fatalf("state = %+v", s)
	}
}

func TestValidateConfig(t *testing.T) {
	cfg := &config.Config{Pools: pools}
	cfg.Chains.ModelSelection = table()
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	broken := table()
	broken.Steps["fix"] = config.ModelSelectionStep{Follow: "review"}
	broken.Steps["review"] = config.ModelSelectionStep{Candidates: []config.ModelCandidate{candidate("codex", astra, "bogus")}}
	cfg.Chains.ModelSelection = broken
	err := ValidateConfig(cfg)
	for _, part := range []string{"fix.follow", "candidates[0]", "two model families"} {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("missing %q in %v", part, err)
		}
	}
}

func TestImplementChangesWhenNoReviewIsUsable(t *testing.T) {
	in := input(t, "implement", nil)
	in.Snapshot = snapshot(57, 3, 0) // codex has 1pt of headroom, agy nothing
	for i := range in.Stats {
		if in.Stats[i].StepKind == "review" && in.Stats[i].Agent == "codex" {
			in.Stats[i].SoloWeekly.Median = 5
		}
	}
	got := decisions(t, in)
	want(t, got, "implement", astra, "medium", CodeFamilySeparation)
	want(t, got, "review", opus, "medium", CodeDefaultUnavailable)

	// Without a usable replacement the defaults stay and the gate holds the review.
	in.Snapshot = snapshot(57, 0, 0)
	in.Snapshot.Pools["claude"] = snapshot(3, 0, 0).Pools["claude"]
	for i := range in.Stats {
		if in.Stats[i].StepKind == "review" && in.Stats[i].Agent == "claude" {
			in.Stats[i].SoloShort.Median = 90
		}
	}
	got = decisions(t, in)
	if got["implement"].Model != sonnet || got["review"].Model != astra {
		t.Errorf("fallback: %s / %s", got["implement"].Model, got["review"].Model)
	}
}

func TestFixConflictRetriesImplement(t *testing.T) {
	in := input(t, "implement", fields{"implement": {"weight": "heavy"}, "fix": {"agent": "agy"}})
	in.Stats = nil
	got := decisions(t, in)
	if got["implement"].Model != neon || got["fix"].Model != neon || got["fix"].Code != CodeFollow || got["review"].Model != astra {
		t.Errorf("implement %s, fix %s (%s), review %s", got["implement"].Model, got["fix"].Model, got["fix"].Code, got["review"].Model)
	}
	if !strings.Contains(got["implement"].Reason, "leaves no candidate for steps.fix") {
		t.Errorf("reason:\n%s", got["implement"].Reason)
	}
}

func TestFixLeavesReviewFamily(t *testing.T) {
	overrides := fields{"implement": {"agent": "codex", "model": astra}, "review": {"agent": "claude"}}
	in := input(t, "implement", overrides)
	in.Config.Steps["fix"] = config.ModelSelectionStep{Candidates: in.Config.Steps["implement"].Candidates}
	got := decisions(t, in)
	if got["fix"].Model != astra || got["review"].Model != opus {
		t.Errorf("fix %s, review %s", got["fix"].Model, got["review"].Model)
	}
	// A partial constraint on fix that forces the review family still has no answer.
	overrides["fix"] = map[string]any{"agent": "claude"}
	in.Def = definition(t, "implement", overrides)
	if _, err := Select(in); !errors.Is(err, ErrNoCandidate) {
		t.Errorf("err = %v", err)
	}
}

func TestFollowTargets(t *testing.T) {
	for _, name := range []string{"implement", "review"} {
		cfg := &config.Config{Pools: pools}
		cfg.Chains.ModelSelection = table()
		off := false
		cfg.Chains.ModelSelection.SeparateImplementReview = &off
		cfg.Chains.ModelSelection.Steps[name] = config.ModelSelectionStep{Follow: "design"}
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "steps."+name+": needs candidates") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// An accepted follow on another step registers a chain with every model omitted.
	cfg := &config.Config{Pools: pools}
	cfg.Chains.ModelSelection = table()
	cfg.Chains.ModelSelection.Steps["design_review"] = config.ModelSelectionStep{Follow: "design"}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	in := input(t, "design", nil)
	in.Config = cfg.Chains.ModelSelection
	want(t, decisions(t, in), "design_review", opus, "", CodeFollow)
}
