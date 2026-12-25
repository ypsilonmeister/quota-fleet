package chain

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// VerdictPath is the workdir-relative verdict file of review step seq (§7.1).
func VerdictPath(runID string, seq int) string {
	return ".qf-chain/" + runID + "/" + strconv.Itoa(seq) + "/verdict.json"
}

func PublishTargetPath(runID string, seq int) string {
	return strings.TrimSuffix(VerdictPath(runID, seq), "verdict.json") + "publish-target.json"
}

var placeholderRe = regexp.MustCompile(`\{\{(.*?)\}\}`)

func mentions(text, name string) bool {
	for _, m := range placeholderRe.FindAllStringSubmatch(text, -1) {
		if strings.TrimSpace(m[1]) == name {
			return true
		}
	}
	return false
}

// allowedVars lists the variables a step may use (§3.1).
func allowedVars(step string) []string {
	vars := []string{"round", "prev.job_id", "run.id", "run.scope"}
	switch step {
	case store.ChainStepReview, store.ChainStepDesignReview:
		vars = append(vars, "verdict.path", "verdict.nonce")
	case store.ChainStepFix, store.ChainStepPublish:
		vars = append(vars, "verdict.reviewed_commit")
	}
	return vars
}

func placeholderVars(step string, version int, stateTarget, guard, managed bool) map[string]string {
	out := map[string]string{}
	if managed {
		out["workspace.workdir"], out["workspace.branch"] = "x", "x"
	}
	if stateTarget && version != 2 {
		switch step {
		case store.ChainStepImplement:
			out["state_target.path"] = "x"
			out["state_target.nonce"] = "x"
		case store.ChainStepReview, store.ChainStepFix, store.ChainStepPublish:
			out["state_target.pr"] = "x"
		}
	}
	if step == store.ChainStepResolve {
		out["run.id"], out["step.seq"], out["publish.repo"], out["publish.pr"] = "x", "x", "x", "x"
		return out
	}
	if version == 2 {
		out["step.seq"] = "x"
		out["prev.round"] = "x"
		switch step {
		case store.ChainStepDesignFix, store.ChainStepDesignReview, store.ChainStepFix, store.ChainStepReview:
			out["approval.comment"] = "x"
		}
		switch step {
		case store.ChainStepImplement:
			out["publish_target.path"] = "x"
			out["publish_target.nonce"] = "x"
		case store.ChainStepReview:
			out["prev_review.verdict"] = "x"
			out["prev_review.unresolved_findings"] = "x"
			out["prev_review.reviewed_commit"] = "x"
			if guard {
				for _, v := range findingVarNames {
					out[v] = "x"
				}
			}
			fallthrough
		case store.ChainStepFix:
			if step == store.ChainStepFix && stateTarget {
				out["publish_target.path"], out["publish_target.nonce"] = "x", "x"
			}
			out["publish.repo"] = "x"
			out["publish.pr"] = "x"
		}
	}
	for _, v := range allowedVars(step) {
		out[v] = "x"
	}
	return out
}

func knownVar(name string) bool {
	for _, step := range []string{store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix, store.ChainStepPublish} {
		for _, version := range []int{1, 2} {
			if _, ok := placeholderVars(step, version, true, true, true)[name]; ok {
				return true
			}
		}
	}
	return false
}

func unknownAt(text string, vars map[string]string) int {
	for _, m := range placeholderRe.FindAllStringSubmatchIndex(text, -1) {
		if _, ok := vars[strings.TrimSpace(text[m[2]:m[3]])]; !ok {
			return m[0]
		}
	}
	return 0
}

// Expand replaces {{name}} with vars[name]. A placeholder whose name is not in vars is an
// error, so registration-time validation and generation-time expansion (both through this
// function) reject the same inputs.
func Expand(text string, vars map[string]string) (string, error) {
	var firstErr error
	out := placeholderRe.ReplaceAllStringFunc(text, func(m string) string {
		v, ok := vars[strings.TrimSpace(m[2:len(m)-2])]
		if !ok && firstErr == nil {
			// The first unknown placeholder; its name is input and is not quoted.
			before := text[:unknownAt(text, vars)]
			// A name the server defines for some step is safe to repeat.
			what := "unknown or disallowed variable"
			if name := strings.TrimSpace(m[2 : len(m)-2]); knownVar(name) {
				what = "disallowed variable {{" + name + "}}"
			}
			firstErr = fmt.Errorf("%s at line %d, column %d (allowed: %s)", what,
				strings.Count(before, "\n")+1, utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:])+1,
				strings.Join(slices.Sorted(maps.Keys(vars)), ", "))
		}
		return v
	})
	if firstErr != nil {
		return "", firstErr
	}
	return out, nil
}

// StepInput is what the Driver knows when it materializes a step.
type StepInput struct {
	Run            *store.ChainRun
	Step           string
	Seq            int
	Round          int
	ReviewOf       *store.Job // completed implementation or fix for a review
	PrevJobID      int64      // 0 for the first step
	VerdictNonce   string
	ReviewedCommit string
	PublishPR      int
	PrevRound      int
	PrevReview     *store.ChainArtifact
	// ApprovalComment is the comment of the human rejection this step follows.
	ApprovalComment string
	// PrevFindings carries the previous review's finding IDs (guarded runs only).
	PrevFindings *PrevFindings
	// StatePR is the saved state target PR number (v1 runs with state_target).
	StatePR    int
	LatestHead string
	// Workspace is the resolved workspace of a run with a managed worktree.
	Workspace *EffectiveWorkspace
}

// Managed reports whether the fleet allocates the run's worktree (docs/28).
func (d *Definition) Managed() bool {
	return d.Workspace.WorktreeSpec != nil && d.Workspace.WorktreeSpec.Managed
}

// EffectiveWorkspace is where the steps of one run work.
type EffectiveWorkspace struct {
	Host, Workdir, Branch, AllocationID string
}

// ResolveWorkspace returns the workspace of a run: its managed worktree when it has one,
// otherwise what the definition says.
func ResolveWorkspace(d *Definition, alloc *store.WorktreeAllocation) EffectiveWorkspace {
	if alloc != nil {
		return EffectiveWorkspace{Host: alloc.Host, Workdir: alloc.Path, Branch: alloc.Branch, AllocationID: alloc.ID}
	}
	ws := EffectiveWorkspace{Host: d.Workspace.Host, Workdir: d.Workspace.Workdir}
	if wt := d.Workspace.WorktreeSpec; wt != nil {
		ws.Branch = strings.TrimSpace(wt.Branch)
	}
	return ws
}

// BuildStepParams expands the step template into job parameters. RequestID and ParentID
// are left for the Store; CreatedBy is the run owner.
func BuildStepParams(d *Definition, in StepInput) (store.CreateJobParams, error) {
	t := d.Step(in.Step)
	if t == nil {
		return store.CreateJobParams{}, fmt.Errorf("%w: unknown step %q", ErrInvalidDefinition, in.Step)
	}
	vars := map[string]string{
		"round":       strconv.Itoa(in.Round),
		"prev.job_id": "",
		"run.id":      in.Run.ID,
		"run.scope":   in.Run.Scope,
	}
	if in.PrevJobID > 0 {
		vars["prev.job_id"] = strconv.FormatInt(in.PrevJobID, 10)
	}
	if d.Version == 2 {
		vars["step.seq"] = strconv.Itoa(in.Seq)
		vars["prev.round"] = strconv.Itoa(in.PrevRound)
		switch in.Step {
		case store.ChainStepDesignFix, store.ChainStepDesignReview, store.ChainStepFix, store.ChainStepReview:
			vars["approval.comment"] = in.ApprovalComment
		}
		switch in.Step {
		case store.ChainStepResolve:
			vars["publish.repo"] = d.PublishRepo
			vars["publish.pr"] = strconv.Itoa(in.PublishPR)
		case store.ChainStepImplement:
			vars["publish_target.path"] = PublishTargetPath(in.Run.ID, in.Seq)
			vars["publish_target.nonce"] = in.VerdictNonce
		case store.ChainStepReview:
			vars["prev_review.verdict"] = ""
			vars["prev_review.unresolved_findings"] = "null"
			vars["prev_review.reviewed_commit"] = ""
			if in.PrevReview != nil {
				vars["prev_review.verdict"] = in.PrevReview.EffectiveVerdict()
				if len(in.PrevReview.UnresolvedFindings) != 0 {
					vars["prev_review.unresolved_findings"] = string(in.PrevReview.UnresolvedFindings)
				}
				vars["prev_review.reviewed_commit"] = in.PrevReview.ReviewedCommit
			}
			if d.ConvergenceGuard != nil {
				in.PrevFindings.addVars(vars)
			}
			fallthrough
		case store.ChainStepFix:
			if in.Step == store.ChainStepFix && (d.StateTarget != nil || d.Start == store.ChainStepResolve) {
				vars["publish_target.path"] = PublishTargetPath(in.Run.ID, in.Seq)
				vars["publish_target.nonce"] = in.VerdictNonce
			}
			vars["publish.repo"] = d.PublishRepo
			vars["publish.pr"] = strconv.Itoa(in.PublishPR)
		}
	}
	workdir := d.Workspace.Workdir
	if in.Workspace != nil {
		workdir = in.Workspace.Workdir
	}
	if d.Managed() {
		branch := ""
		if in.Workspace != nil {
			branch = in.Workspace.Branch
		}
		if workdir == "" { // a dry run allocates nothing
			workdir, branch = "<allocated>", "<allocated>"
		}
		vars["workspace.workdir"], vars["workspace.branch"] = workdir, branch
		if in.Workspace == nil {
			workdir = ""
		}
	}
	switch in.Step {
	case store.ChainStepReview, store.ChainStepDesignReview:
		vars["verdict.path"] = VerdictPath(in.Run.ID, in.Seq)
		vars["verdict.nonce"] = in.VerdictNonce
	case store.ChainStepFix, store.ChainStepPublish:
		vars["verdict.reviewed_commit"] = in.ReviewedCommit
	}
	if d.StateTarget != nil && d.Version != 2 {
		switch in.Step {
		case store.ChainStepImplement:
			vars["state_target.path"] = statecheck.TargetPath(in.Run.ID, in.Seq)
			vars["state_target.nonce"] = in.VerdictNonce
		case store.ChainStepReview, store.ChainStepFix, store.ChainStepPublish:
			vars["state_target.pr"] = strconv.Itoa(in.StatePR)
		}
	}
	checks, checkBy := t.StateChecks, ""
	if len(checks) > 0 {
		checkBy = in.Run.Owner
		// The implement step's own references resolve from its artifact at evaluation.
		if in.Step != store.ChainStepImplement {
			pr, deferred := in.StatePR, ""
			if d.Version == 2 {
				pr = in.PublishPR
				switch in.Step {
				case store.ChainStepReview:
					deferred = statecheck.RefReviewedCommit
				case store.ChainStepFix:
					deferred = statecheck.RefFixHead
				}
			}
			checks = checks.Resolve(statecheck.Values{PR: pr, ReviewedCommit: in.ReviewedCommit, LatestHead: in.LatestHead})
			if checks.HasRefsExcept(deferred) {
				return store.CreateJobParams{}, fmt.Errorf("%w: steps.%s.state_checks reference is unavailable", ErrInvalidDefinition, in.Step)
			}
		}
	}
	preconditions, preconditionBy := t.Preconditions, ""
	if len(preconditions) > 0 {
		preconditionBy = in.Run.Owner
		values := statecheck.Values{PR: in.StatePR, LatestHead: in.LatestHead, ReviewedCommit: in.ReviewedCommit}
		if d.Version == 2 {
			values.PR = in.PublishPR
		}
		preconditions = preconditions.Resolve(values)
		if preconditions.HasRefs() {
			return store.CreateJobParams{}, fmt.Errorf("%w: steps.%s", ErrPreconditionReference, in.Step)
		}
	}
	if in.Step == store.ChainStepResolve {
		// Only the listed variables, the same as at composition.
		allowed := placeholderVars(in.Step, 2, false, false, d.Managed())
		for name := range vars {
			if _, ok := allowed[name]; !ok {
				delete(vars, name)
			}
		}
	}
	title, err := Expand(t.Title, vars)
	if err != nil {
		return store.CreateJobParams{}, err
	}
	instr, err := Expand(t.Instructions, vars)
	if err != nil {
		return store.CreateJobParams{}, err
	}
	acc, err := Expand(t.AcceptanceCriteria, vars)
	if err != nil {
		return store.CreateJobParams{}, err
	}
	var wt *store.WorktreeSpec
	if d.Workspace.WorktreeSpec != nil {
		cp := *d.Workspace.WorktreeSpec
		wt = &cp
	}
	return store.CreateJobParams{
		Title:              title,
		Agent:              t.Agent,
		Model:              t.Model,
		Effort:             strings.TrimSpace(t.Effort),
		Pool:               t.Pool,
		AltPools:           append([]string(nil), t.AltPools...),
		Host:               d.Workspace.Host,
		Workdir:            workdir,
		WorktreeSpec:       wt,
		TargetRef:          t.TargetRef,
		Instructions:       instr,
		AcceptanceCriteria: acc,
		CreatedBy:          in.Run.Owner,
		OnRateLimit:        t.OnRateLimit,
		StateChecks:        checks,
		StateCheckBy:       checkBy,
		Preconditions:      preconditions,
		PreconditionBy:     preconditionBy,
		ChangeGuard:        d.ChangeGuard,
		Project:            d.Project,
		Priority:           d.Priority,
	}, nil
}
