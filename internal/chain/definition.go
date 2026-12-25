// Package chain holds the deterministic parts of chain runs (docs/22, Issue #26): the
// fixed C1 definition, template expansion, the branch function and the review verdict
// parser. It performs no I/O; the Store persists runs and the Chain Driver (package
// runtime) calls these functions.
package chain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ypsilonmeister/quota-fleet/internal/changeguard"
	"github.com/ypsilonmeister/quota-fleet/internal/criteria"
	"github.com/ypsilonmeister/quota-fleet/internal/integration"
	"github.com/ypsilonmeister/quota-fleet/internal/jsonsafe"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	// DefinitionVersion is the version of the template expander stored with each run.
	DefinitionVersion = 1
	// MaxDefinitionBytes bounds the whole registration body.
	MaxDefinitionBytes = 64 << 10
	// MaxInstructionsBytes bounds one step's instructions template.
	MaxInstructionsBytes = 32 << 10
	// DefaultMaxRounds applies when max_rounds is omitted.
	DefaultMaxRounds = 3
	// DefaultMaxRoundsCap is the server-side cap when chains.max_rounds_cap is unset.
	DefaultMaxRoundsCap = 10
	// StartImplement is the only start point in C1 (§3.4 is deferred).
	StartImplement = store.ChainStepImplement
)

// ErrInvalidDefinition marks a definition the server rejects with 400.
var ErrInvalidDefinition = errors.New("invalid chain definition")

// StepCriteriaError reports a malformed acceptance_criteria line in a named step template.
type StepCriteriaError struct {
	Step string
	Err  *criteria.SyntaxError
}

func (e *StepCriteriaError) Error() string {
	return fmt.Sprintf("%v: steps.%s.%s", ErrInvalidDefinition, e.Step, e.Err.Error())
}

// RedactedError formats the error without quoting the offending acceptance_criteria line.
func (e *StepCriteriaError) RedactedError() string {
	return fmt.Sprintf("%v: steps.%s.%s", ErrInvalidDefinition, e.Step, e.Err.RedactedError())
}

func (e *StepCriteriaError) Unwrap() []error {
	return []error{ErrInvalidDefinition, e.Err}
}

// ValidateAcceptanceCriteria validates every job step template's raw acceptance_criteria
// using the shared criteria grammar. Placeholders must already have been checked by Expand.
func (d *Definition) ValidateAcceptanceCriteria() error {
	for _, name := range d.JobSteps() {
		t := d.Step(name)
		if t == nil {
			continue
		}
		if err := criteria.Validate(t.AcceptanceCriteria); err != nil {
			var se *criteria.SyntaxError
			if errors.As(err, &se) {
				return &StepCriteriaError{Step: name, Err: se}
			}
			return fmt.Errorf("%w: steps.%s.%v", ErrInvalidDefinition, name, err)
		}
	}
	return nil
}

// StepTemplate is what a user may write for one step. Everything else (request_id,
// parent_id, draft, host/workdir, chain columns) is decided by the server; unknown keys
// are rejected.
type StepTemplate struct {
	Action string `json:"action,omitempty"`
	// RequireBodyHead makes the v2 publish step require the pull request body to end
	// with the marker of the reviewed head (Issue #173).
	RequireBodyHead bool `json:"require_body_head,omitempty"`
	// FreshSession makes a reviewer step start a fresh session every round instead of
	// continuing its own from the second round on (Issue #207).
	FreshSession       bool     `json:"fresh_session,omitempty"`
	Title              string   `json:"title"`
	Agent              string   `json:"agent"`
	Model              string   `json:"model,omitempty"`
	Effort             string   `json:"effort,omitempty"`
	Pool               string   `json:"pool,omitempty"`
	AltPools           []string `json:"alt_pools,omitempty"`
	Instructions       string   `json:"instructions"`
	AcceptanceCriteria string   `json:"acceptance_criteria,omitempty"`
	TargetRef          string   `json:"target_ref,omitempty"`
	// OnRateLimit is the step's rate-limit policy (Issue #56): "" (config default; the
	// publish step is then not requeued), "requeue" or "fail".
	OnRateLimit string `json:"on_rate_limit,omitempty"`
	// StateChecks are GitHub state conditions of the step's job (docs/25).
	StateChecks statecheck.List `json:"state_checks,omitempty"`
	// Weight is how heavy a v2 job step is: light, heavy, or standard (omitted).
	Weight string `json:"weight,omitempty"`
	// Selection is the model selection reason of an effective definition; never stored.
	Selection string `json:"-"`
	// Preconditions are judged right before the step's job is launched (docs/28).
	Preconditions statecheck.Preconditions `json:"preconditions,omitempty"`
}

// Steps is the fixed set of C1 step templates.
type Steps struct {
	Design       *StepTemplate `json:"design,omitempty"`
	DesignReview *StepTemplate `json:"design_review,omitempty"`
	DesignFix    *StepTemplate `json:"design_fix,omitempty"`
	Implement    *StepTemplate `json:"implement,omitempty"`
	Review       *StepTemplate `json:"review"`
	Fix          *StepTemplate `json:"fix"`
	Publish      *StepTemplate `json:"publish"`
	// Approval steps (docs/29); omitted they leave the canonical form unchanged.
	DesignApproval *StepTemplate `json:"design_approval,omitempty"`
	// Resolve is written only by serve for an integration run (docs/30).
	Resolve         *StepTemplate `json:"resolve,omitempty"`
	PublishApproval *StepTemplate `json:"publish_approval,omitempty"`
}

// Workspace is shared by all steps of a run.
type Workspace struct {
	Host         string              `json:"host,omitempty"`
	Workdir      string              `json:"workdir,omitempty"`
	WorktreeSpec *store.WorktreeSpec `json:"worktree_spec,omitempty"`
}

// Convergence guard modes and limits (Issue #120).
const (
	ConvergenceRecord       = "record"
	ConvergenceStop         = "stop"
	DefaultUnresolvedStreak = 2
	minUnresolvedStreak     = 2
	maxUnresolvedStreak     = 10
)

// ConvergenceGuard stops (or only records) a review/fix loop that does not converge.
type ConvergenceGuard struct {
	Mode             string `json:"mode"`
	UnresolvedStreak int    `json:"unresolved_streak"`
}

// Definition is the POST /chains body (docs/22 §3.1).
type Definition struct {
	// ConvergenceGuard is optional; omitted it leaves the canonical form unchanged.
	ConvergenceGuard       *ConvergenceGuard `json:"convergence_guard,omitempty"`
	ReuseVerdictOnSameHead bool              `json:"reuse_verdict_on_same_head,omitempty"`
	// StopOnUnchangedFix (v2) stops a run for a decision when a fix left the head unchanged.
	StopOnUnchangedFix bool      `json:"stop_on_unchanged_fix,omitempty"`
	Version            int       `json:"definition_version,omitempty"`
	PublishRepo        string    `json:"publish_repo,omitempty"`
	RequestID          string    `json:"request_id"`
	Title              string    `json:"title"`
	Scope              string    `json:"scope,omitempty"`
	MaxRounds          int       `json:"max_rounds,omitempty"`
	Start              string    `json:"start,omitempty"`
	StartAfterJobID    *int64    `json:"start_after_job_id,omitempty"`
	Workspace          Workspace `json:"workspace"`
	Steps              Steps     `json:"steps"`
	// StateTarget is optional (docs/25); omitted it leaves the canonical form unchanged.
	StateTarget *StateTarget `json:"state_target,omitempty"`
	// ChangeGuard bounds every job step (docs/28-change-guard.md).
	ChangeGuard *changeguard.Guard `json:"change_guard,omitempty"`
	// PredictedPaths (v2) are the files the run is expected to touch; overlaps with other
	// runs are only reported (docs/30).
	PredictedPaths []string `json:"predicted_paths,omitempty"`
	// Project and Priority apply to every job step (docs/29): Project attributes their
	// consumption and counts against the project limits. Omitted, or priority "normal",
	// they leave the canonical form unchanged.
	Project  string `json:"project,omitempty"`
	Priority string `json:"priority,omitempty"`
}

// Step returns the template for a step name.
func (d *Definition) Step(name string) *StepTemplate {
	switch name {
	case store.ChainStepDesign:
		return d.Steps.Design
	case store.ChainStepDesignReview:
		return d.Steps.DesignReview
	case store.ChainStepDesignFix:
		return d.Steps.DesignFix
	case store.ChainStepImplement:
		return d.Steps.Implement
	case store.ChainStepResolve:
		return d.Steps.Resolve
	case store.ChainStepReview:
		return d.Steps.Review
	case store.ChainStepFix:
		return d.Steps.Fix
	case store.ChainStepPublish:
		return d.Steps.Publish
	}
	return nil
}

// ParseDefinition decodes a registration body strictly (unknown keys, trailing data and
// oversize bodies are rejected), applies defaults and validates it against maxRoundsCap.
func ParseDefinition(raw []byte, maxRoundsCap int, allowV2State ...bool) (*Definition, error) {
	if len(raw) > MaxDefinitionBytes {
		return nil, fmt.Errorf("%w: definition exceeds %d bytes", ErrInvalidDefinition, MaxDefinitionBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var d Definition
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidDefinition, jsonsafe.Describe(err, raw, &Definition{}))
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing data after the definition", ErrInvalidDefinition)
	}
	// Check the action object before normalization so even empty job fields are rejected.
	var wire struct {
		Version  json.RawMessage            `json:"definition_version"`
		Target   json.RawMessage            `json:"state_target"`
		Reuse    json.RawMessage            `json:"reuse_verdict_on_same_head"`
		StopFix  json.RawMessage            `json:"stop_on_unchanged_fix"`
		Repo     json.RawMessage            `json:"publish_repo"`
		Converge json.RawMessage            `json:"convergence_guard"`
		Steps    map[string]json.RawMessage `json:"steps"`
		Guard    json.RawMessage            `json:"change_guard"`
		Paths    json.RawMessage            `json:"predicted_paths"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, ErrInvalidDefinition
	}
	if len(wire.Version) != 0 && d.Version != 1 && d.Version != 2 {
		return nil, fmt.Errorf("%w: unsupported definition_version", ErrInvalidDefinition)
	}
	// Only serve composes a definition that starts at resolve.
	resolveStep := d.Steps.Resolve != nil || strings.EqualFold(strings.TrimSpace(d.Start), store.ChainStepResolve)
	for name := range wire.Steps {
		resolveStep = resolveStep || strings.EqualFold(name, store.ChainStepResolve)
	}
	if resolveStep {
		return nil, fmt.Errorf("%w: start: resolve and steps.resolve are not allowed", ErrInvalidDefinition)
	}
	if len(wire.Paths) != 0 {
		if d.Version != 2 {
			return nil, fmt.Errorf("%w: predicted_paths requires v2", ErrInvalidDefinition)
		}
		if err := integration.ValidatePaths(d.PredictedPaths); err != nil {
			return nil, fmt.Errorf("%w: predicted_paths: %v", ErrInvalidDefinition, err)
		}
	}
	stateful, preconditioned := len(wire.Target) != 0, false
	for name, step := range wire.Steps {
		if gate := approvalGateName(name); gate != "" {
			if name != gate || d.Version != 2 {
				return nil, fmt.Errorf("%w: steps.%s is not allowed (use %s on v2)", ErrInvalidDefinition, name, gate)
			}
			fields, err := decodeStrictObject(step, []string{"action"})
			if err != nil || string(bytes.TrimSpace(fields["action"])) != `"`+ApprovalAction+`"` {
				return nil, fmt.Errorf("%w: steps.%s must be {action: %s}", ErrInvalidDefinition, name, ApprovalAction)
			}
			continue
		}
		publish := d.Version == 2 && strings.EqualFold(name, store.ChainStepPublish)
		if publish && name != store.ChainStepPublish {
			return nil, fmt.Errorf("%w: use steps.publish instead of steps.%s", ErrInvalidDefinition, name)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(step, &fields); err != nil {
			return nil, ErrInvalidDefinition
		}
		reviewer := strings.EqualFold(name, store.ChainStepReview) || strings.EqualFold(name, store.ChainStepDesignReview)
		for k, v := range fields {
			if strings.EqualFold(k, "fresh_session") {
				if !reviewer {
					return nil, fmt.Errorf("%w: fresh_session is only allowed on review and design_review", ErrInvalidDefinition)
				}
				// The struct decoder accepts null for a bool, so check the raw value.
				if s := string(bytes.TrimSpace(v)); s != "true" && s != "false" {
					return nil, fmt.Errorf("%w: steps.%s.fresh_session must be a boolean", ErrInvalidDefinition, name)
				}
			}
			if strings.EqualFold(k, "weight") {
				var w string
				if d.Version != 2 || publish {
					return nil, fmt.Errorf("%w: weight is only allowed on v2 job steps", ErrInvalidDefinition)
				}
				if string(bytes.TrimSpace(v)) == "null" || json.Unmarshal(v, &w) != nil ||
					(w != "" && w != WeightLight && w != WeightStandard && w != WeightHeavy) {
					return nil, fmt.Errorf("%w: steps.%s.weight must be light, standard or heavy", ErrInvalidDefinition, name)
				}
			}
			if !publish && strings.EqualFold(k, "require_body_head") {
				return nil, fmt.Errorf("%w: require_body_head is only allowed on v2 publish", ErrInvalidDefinition)
			}
			stateful = stateful || strings.EqualFold(k, "state_checks")
			preconditioned = preconditioned || strings.EqualFold(k, "preconditions")
			if publish && strings.EqualFold(k, "effort") {
				return nil, fmt.Errorf("%w: steps.publish.effort is not allowed on v2 publish", ErrInvalidDefinition)
			}
			if !publish && strings.EqualFold(k, "action") {
				return nil, fmt.Errorf("%w: action is only allowed on v2 publish", ErrInvalidDefinition)
			}
		}
	}
	// The struct decoder merges repeated objects, while a map keeps only
	// the last value. Check the original keys before trusting the action.
	// The struct decoder accepts null for a pointer, so the guard is checked here.
	if len(wire.Guard) != 0 && d.ChangeGuard == nil {
		return nil, fmt.Errorf("%w: change_guard must be an object", ErrInvalidDefinition)
	}
	if stateful || preconditioned || d.Version == 2 || len(wire.Guard) != 0 {
		if err := statecheck.RejectDuplicateKeys(raw); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidDefinition, err)
		}
	}
	if d.Version == 2 {
		fields, err := decodeStrictObject(wire.Steps[store.ChainStepPublish], []string{"action", "require_body_head"})
		if err != nil {
			return nil, fmt.Errorf("%w: steps.publish: %v", ErrInvalidDefinition, err)
		}
		if raw, ok := fields["require_body_head"]; ok {
			if v := string(bytes.TrimSpace(raw)); v != "true" && v != "false" {
				return nil, fmt.Errorf("%w: steps.publish.require_body_head must be a boolean", ErrInvalidDefinition)
			}
		}
		if d.Steps.Publish == nil || d.Steps.Publish.Action != "gh_pr_ready" || !repoPattern.MatchString(d.PublishRepo) || strings.HasSuffix(d.PublishRepo, "/.") || strings.HasSuffix(d.PublishRepo, "/..") {
			return nil, fmt.Errorf("%w: v2 requires publish_repo and steps.publish.action=gh_pr_ready", ErrInvalidDefinition)
		}
		d.PublishRepo = strings.ToLower(d.PublishRepo)
	} else {
		if len(wire.Reuse) != 0 {
			return nil, fmt.Errorf("%w: reuse_verdict_on_same_head requires v2", ErrInvalidDefinition)
		}
		if len(wire.StopFix) != 0 {
			return nil, fmt.Errorf("%w: stop_on_unchanged_fix requires v2", ErrInvalidDefinition)
		}
		if len(wire.Repo) != 0 {
			return nil, fmt.Errorf("%w: publish_repo requires v2", ErrInvalidDefinition)
		}
		d.Version = 0
	}
	if stateful {
		if d.Version == 2 && (len(allowV2State) == 0 || !allowV2State[0]) {
			return nil, fmt.Errorf("%w: v2 state checks are disabled", ErrInvalidDefinition)
		}
		if len(wire.Target) != 0 && d.StateTarget == nil {
			return nil, fmt.Errorf("%w: state_target must be an object", ErrInvalidDefinition)
		}
	}
	if len(wire.Converge) != 0 {
		if err := validateConvergenceGuard(&d, raw, wire.Converge); err != nil {
			return nil, fmt.Errorf("%w: convergence_guard: %v", ErrInvalidDefinition, err)
		}
	}
	if err := d.normalize(maxRoundsCap); err != nil {
		return nil, err
	}
	return &d, nil
}

func approvalGateName(name string) string {
	for _, gate := range []string{store.ChainGateDesign, store.ChainGatePublish} {
		if strings.EqualFold(name, gate) {
			return gate
		}
	}
	return ""
}

func validateConvergenceGuard(d *Definition, raw, guard []byte) error {
	if d.Version != 2 || !d.StopOnUnchangedFix {
		return errors.New("requires v2 and stop_on_unchanged_fix: true")
	}
	if err := statecheck.RejectDuplicateKeys(raw); err != nil {
		return err
	}
	fields, err := decodeStrictObject(guard, []string{"mode", "unresolved_streak"})
	if err != nil || d.ConvergenceGuard == nil {
		return fmt.Errorf("must be an object with mode and optional unresolved_streak: %v", err)
	}
	g := d.ConvergenceGuard
	if g.Mode != ConvergenceRecord && g.Mode != ConvergenceStop {
		return errors.New(`mode must be "record" or "stop"`)
	}
	v, ok := fields["unresolved_streak"]
	if !ok {
		g.UnresolvedStreak = DefaultUnresolvedStreak
	} else if string(bytes.TrimSpace(v)) == "null" || g.UnresolvedStreak < minUnresolvedStreak || g.UnresolvedStreak > maxUnresolvedStreak {
		return fmt.Errorf("unresolved_streak must be between %d and %d", minUnresolvedStreak, maxUnresolvedStreak)
	}
	return nil
}

// JobSteps lists the job templates required by the selected start and version.
func (d *Definition) JobSteps() []string {
	names := []string{store.ChainStepImplement, store.ChainStepReview, store.ChainStepFix}
	if d.Start == store.ChainStepResolve {
		names[0] = store.ChainStepResolve
	}
	if d.Start == store.ChainStepDesign {
		names = append(names, store.ChainStepDesign, store.ChainStepDesignReview)
		if d.Steps.DesignFix != nil {
			names = append(names, store.ChainStepDesignFix)
		}
	}
	if d.Version != 2 {
		names = append(names, store.ChainStepPublish)
	}
	return names
}

// internal allows the start point only serve may use.
func (d *Definition) normalize(maxRoundsCap int, internal ...bool) error {
	if maxRoundsCap <= 0 {
		maxRoundsCap = DefaultMaxRoundsCap
	}
	d.RequestID = strings.TrimSpace(d.RequestID)
	d.Title = strings.TrimSpace(d.Title)
	d.Scope = strings.TrimSpace(d.Scope)
	d.Start = strings.TrimSpace(d.Start)
	if d.RequestID == "" {
		return fmt.Errorf("%w: request_id must not be empty", ErrInvalidDefinition)
	}
	if d.Title == "" {
		return fmt.Errorf("%w: title must not be empty", ErrInvalidDefinition)
	}
	if d.MaxRounds == 0 {
		d.MaxRounds = DefaultMaxRounds
	}
	if d.MaxRounds < 1 || d.MaxRounds > maxRoundsCap {
		return fmt.Errorf("%w: max_rounds must be between 1 and %d (got %d)", ErrInvalidDefinition, maxRoundsCap, d.MaxRounds)
	}
	if d.Start == "" {
		d.Start = StartImplement
	}
	resolving := d.Start == store.ChainStepResolve && len(internal) > 0 && internal[0] && d.Version == 2
	switch d.Start {
	case store.ChainStepResolve:
		if !resolving {
			return fmt.Errorf("%w: start: resolve is not allowed", ErrInvalidDefinition)
		}
	case StartImplement:
		if d.Steps.Design != nil || d.Steps.DesignReview != nil || d.Steps.DesignFix != nil {
			return fmt.Errorf("%w: design steps require start: design", ErrInvalidDefinition)
		}
	case store.ChainStepDesign:
		if d.Version != 2 || d.Steps.Design == nil || d.Steps.DesignReview == nil {
			return fmt.Errorf("%w: start: design requires v2 and both design steps", ErrInvalidDefinition)
		}
	default:
		return fmt.Errorf("%w: start is not supported (allowed: %s, %s)", ErrInvalidDefinition, StartImplement, store.ChainStepDesign)
	}
	if d.StartAfterJobID != nil {
		return fmt.Errorf("%w: start_after_job_id is not supported in C1", ErrInvalidDefinition)
	}
	scheduling := store.CreateJobParams{Project: d.Project, Priority: d.Priority}
	if err := store.ValidateScheduling(&scheduling); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidDefinition, err)
	}
	d.Project, d.Priority = scheduling.Project, scheduling.Priority
	if d.Priority == store.PriorityNormal {
		d.Priority = ""
	}
	d.Workspace.Host = strings.TrimSpace(d.Workspace.Host)
	d.Workspace.Workdir = strings.TrimSpace(d.Workspace.Workdir)
	if ws := d.Workspace.WorktreeSpec; ws != nil {
		ws.RepoPath = strings.TrimSpace(ws.RepoPath)
		ws.BaseRef = strings.TrimSpace(ws.BaseRef)
		ws.Branch = strings.TrimSpace(ws.Branch)
		if ws.RepoPath == "" && ws.BaseRef == "" && ws.Branch == "" && !ws.Managed {
			d.Workspace.WorktreeSpec = nil
		}
	}
	// Every step must run in the same directory (docs/22 §7.2). An empty workdir is
	// resolved per job by the adapter (WorkdirRoot/job-<id>), so worktree_spec alone would
	// give each step its own worktree; the shared workdir is therefore required, and
	// worktree_spec only says how to create it the first time (later steps reuse it).
	if d.Managed() {
		ws := d.Workspace.WorktreeSpec
		switch {
		case d.Workspace.Workdir != "":
			return fmt.Errorf("%w: workspace.workdir must be empty with worktree_spec.managed", ErrInvalidDefinition)
		case d.Workspace.Host == "":
			return fmt.Errorf("%w: workspace.host is required with worktree_spec.managed", ErrInvalidDefinition)
		case !path.IsAbs(ws.RepoPath):
			return fmt.Errorf("%w: worktree_spec.repo_path must be an absolute path with managed", ErrInvalidDefinition)
		}
	} else if d.Workspace.Workdir == "" {
		if d.Workspace.WorktreeSpec != nil {
			return fmt.Errorf("%w: workspace.workdir is required with workspace.worktree_spec (without it each step would get its own worktree)", ErrInvalidDefinition)
		}
		return fmt.Errorf("%w: workspace.workdir is required (all steps share it)", ErrInvalidDefinition)
	}
	for _, name := range d.JobSteps() {
		t := d.Step(name)
		if t != nil && t.Action != "" {
			return fmt.Errorf("%w: action is only allowed on v2 publish", ErrInvalidDefinition)
		}
		if t == nil {
			return fmt.Errorf("%w: steps.%s is required", ErrInvalidDefinition, name)
		}
		t.Title = strings.TrimSpace(t.Title)
		t.Agent = strings.TrimSpace(t.Agent)
		t.Model = strings.TrimSpace(t.Model)
		t.Effort = strings.TrimSpace(t.Effort)
		t.Pool = strings.TrimSpace(t.Pool)
		t.TargetRef = strings.TrimSpace(t.TargetRef)
		t.OnRateLimit = strings.TrimSpace(t.OnRateLimit)
		if err := store.ValidateOnRateLimit(t.OnRateLimit); err != nil {
			return fmt.Errorf("%w: steps.%s.on_rate_limit: %v", ErrInvalidDefinition, name, err)
		}
		if t.Title == "" {
			return fmt.Errorf("%w: steps.%s.title must not be empty", ErrInvalidDefinition, name)
		}
		if t.Weight == WeightStandard {
			t.Weight = ""
		}
		switch {
		case t.Agent == "" && d.Version != 2:
			return fmt.Errorf("%w: steps.%s.agent is required in C1", ErrInvalidDefinition, name)
		case t.Agent == "":
			// The agent may be chosen at registration (docs/28); the pair is checked then.
			if t.Effort != "" && !slices.Contains(store.ValidEfforts, t.Effort) {
				return fmt.Errorf("%w: steps.%s.effort: unknown effort %q", ErrInvalidDefinition, name, t.Effort)
			}
		default:
			if err := store.ValidateEffort(t.Agent, t.Effort); err != nil {
				return fmt.Errorf("%w: steps.%s.effort: %v", ErrInvalidDefinition, name, err)
			}
		}
		if strings.TrimSpace(t.Instructions) == "" {
			return fmt.Errorf("%w: steps.%s.instructions must not be empty", ErrInvalidDefinition, name)
		}
		if len(t.Instructions) > MaxInstructionsBytes {
			return fmt.Errorf("%w: steps.%s.instructions exceeds %d bytes", ErrInvalidDefinition, name, MaxInstructionsBytes)
		}
		for _, field := range []struct{ name, text string }{
			{"title", t.Title}, {"instructions", t.Instructions}, {"acceptance_criteria", t.AcceptanceCriteria},
		} {
			vars := placeholderVars(name, d.Version, d.StateTarget != nil || resolving, d.ConvergenceGuard != nil, d.Managed())
			// A comment in a title or in line-based acceptance criteria could add to them.
			if field.name != "instructions" {
				delete(vars, "approval.comment")
			}
			if _, err := Expand(field.text, vars); err != nil {
				return fmt.Errorf("%w: steps.%s.%s: %v", ErrInvalidDefinition, name, field.name, err)
			}
		}
	}
	if err := d.normalizeApprovals(); err != nil {
		return err
	}
	if err := d.validateStateChecks(); err != nil {
		return err
	}
	if err := d.validatePreconditions(); err != nil {
		return err
	}
	if d.Version == 2 {
		for _, v := range []string{"publish_target.path", "publish_target.nonce"} {
			if !resolving && !mentions(d.Steps.Implement.Instructions, v) {
				return fmt.Errorf("%w: implement instructions require {{%s}}", ErrInvalidDefinition, v)
			}
		}
		for _, v := range []string{"publish.repo", "publish.pr"} {
			if !mentions(d.Steps.Review.Instructions, v) {
				return fmt.Errorf("%w: review instructions require {{%s}}", ErrInvalidDefinition, v)
			}
		}
	}
	for _, name := range []string{store.ChainStepReview, store.ChainStepDesignReview} {
		if t := d.Step(name); t != nil {
			for _, v := range []string{"verdict.path", "verdict.nonce"} {
				if !mentions(t.Instructions, v) {
					return fmt.Errorf("%w: steps.%s.instructions must contain {{%s}}", ErrInvalidDefinition, name, v)
				}
			}
		}
	}
	return nil
}

// CanonicalJSON returns the normalized definition and its SHA-256 (definition_hash).
func (d *Definition) CanonicalJSON() (string, string, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(b)
	return string(b), hex.EncodeToString(sum[:]), nil
}

// MaxSteps is the step budget stored on the run: 2 × max_rounds + 1 (§3.2).
func MaxSteps(maxRounds int) int { return 2*maxRounds + 1 }

func (d Definition) StepBudget() int {
	budget := MaxSteps(d.MaxRounds)
	if d.Start == store.ChainStepDesign {
		if d.Steps.DesignFix != nil {
			return budget + 2*d.MaxRounds
		}
		budget += 2
	}
	return budget
}

// VerdictPath is the workdir-relative verdict file of review step seq (§7.1).
func VerdictPath(runID string, seq int) string {
	return ".qf-chain/" + runID + "/" + strconv.Itoa(seq) + "/verdict.json"
}

func (t StepTemplate) MarshalJSON() ([]byte, error) {
	if t.Action != "" {
		return json.Marshal(struct {
			Action          string `json:"action"`
			RequireBodyHead bool   `json:"require_body_head,omitempty"`
		}{t.Action, t.RequireBodyHead})
	}
	type plain StepTemplate
	return json.Marshal(plain(t))
}

func (d Definition) EffectiveVersion() int {
	if d.Version == 2 {
		return 2
	}
	return 1
}

func PublishTargetPath(runID string, seq int) string {
	return strings.TrimSuffix(VerdictPath(runID, seq), "verdict.json") + "publish-target.json"
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?/[A-Za-z0-9_.-]{1,100}$`)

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

// DecodeStored decodes a definition_json written by CanonicalJSON.
func DecodeStored(raw string) (*Definition, error) {
	var d Definition
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return nil, fmt.Errorf("decode stored chain definition: %w", err)
	}
	return &d, nil
}
