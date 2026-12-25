package adapter

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

var (
	// ErrBindingInvalid indicates a malformed or incomplete launch_attempts.binding_json payload.
	ErrBindingInvalid = errors.New("adapter: launch binding is invalid")
	// ErrEndpointChanged indicates that a launch attempt's recorded endpoint differs from host or endpointFP.
	ErrEndpointChanged = errors.New("adapter: launch binding endpoint changed")
)

// LaunchPlan is everything one attempt is going to run, decided once before the launch
// intent is recorded (Issue #177). BeginLaunch stores it as a launch_attempts row and
// Launch stages exactly this plan, so the two cannot disagree.
type LaunchPlan struct {
	Nonce string
	// AttemptDir is the worker directory of the attempt (<run dir>/attempts/<nonce>).
	// Empty for a launcher without launch fencing.
	AttemptDir string
	// Fenced is true when the launcher implements the launch fencing of docs/22.
	Fenced bool
	// Mode is the planned invocation: fresh or resume.
	Mode string
	// Command is the invocation run first; Pinned and Model say whether it passes the model.
	Command string
	Pinned  bool
	Model   string
	// FallbackCommand is the fresh invocation run when the CLI rejects ResumeSessionID.
	FallbackCommand string
	FallbackPinned  bool
	FallbackModel   string
	ResumeSessionID string
	// SessionPolicy is non-empty when a stored session is deliberately not resumed.
	SessionPolicy string
	CaptureMethod string
	CaptureTarget string
	// Binding is the JSON snapshot of the execution target and EndpointFP its fingerprint.
	Binding    string
	EndpointFP string
	// ExpectedAccount is the account fingerprint run.sh compares before it resumes: the
	// account that recorded the session. Empty means no comparison.
	ExpectedAccount string
	// OperatorStopped lists attempts of the job an operator declared stopped (the
	// launcher reads it from the store; the adapter never reads the database).
	OperatorStopped []string
}

// AttemptInput converts the plan into the row BeginLaunch records.
func (p LaunchPlan) AttemptInput() store.LaunchAttemptInput {
	return store.LaunchAttemptInput{
		Nonce:           p.Nonce,
		AttemptDir:      p.AttemptDir,
		Fenced:          p.Fenced,
		PlannedMode:     p.Mode,
		PlannedModel:    p.Model,
		Pinned:          p.Pinned,
		FallbackModel:   p.FallbackModel,
		FallbackPinned:  p.FallbackPinned,
		ResumeSessionID: p.ResumeSessionID,
		SessionPolicy:   p.SessionPolicy,
		CaptureMethod:   p.CaptureMethod,
		CaptureTarget:   p.CaptureTarget,
		BindingJSON:     p.Binding,
		EndpointFP:      p.EndpointFP,
		ExpectedAccount: p.ExpectedAccount,
	}
}

// runPinned says whether the fresh invocation of the plan (the command, or the fallback on
// a resume) passes the model; run.sh records it in agent.launch.
func (p LaunchPlan) runPinned() bool {
	if p.FallbackCommand != "" {
		return p.FallbackPinned
	}
	return p.Pinned
}

// LaunchNonce is the launch nonce of job's claim.
func LaunchNonce(job *store.Job) string { return claimDigest(job) }

type launchBinding struct {
	Transport  string `json:"transport"`
	SSH        string `json:"ssh"`
	OS         string `json:"os"`
	Workdir    string `json:"workdir"`
	RunDir     string `json:"run_dir,omitempty"`
	AttemptDir string `json:"attempt_dir,omitempty"`
}

// bindPlan records the execution target of the plan. Only the endpoint fields enter the
// fingerprint: credentials (key files, known_hosts, proxy) are always read from the current
// configuration, so rotating them does not change the endpoint.
func bindPlan(plan *LaunchPlan, host config.HostConfig, workdir, runDir string) {
	b := launchBinding{Transport: host.Transport, SSH: host.SSH, OS: host.OS, Workdir: workdir, RunDir: runDir, AttemptDir: plan.AttemptDir}
	if raw, err := json.Marshal(b); err == nil {
		plan.Binding = string(raw)
	}
	plan.EndpointFP = endpointFingerprint(host, workdir)
}

// endpointFingerprint identifies the execution target of an attempt: where commands run and
// in which workdir. Credentials are not part of it.
func endpointFingerprint(host config.HostConfig, workdir string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{host.Transport, host.SSH, host.OS, workdir}, "|")))
	return fmt.Sprintf("%x", sum[:16])
}

// VerifyLaunchBinding validates bindingJSON against endpointFP (when non-empty) and host's
// current endpoint (transport, ssh, os). It returns the bound workdir on success.
func VerifyLaunchBinding(host config.HostConfig, bindingJSON, endpointFP string) (string, error) {
	if strings.TrimSpace(bindingJSON) == "" {
		return "", ErrBindingInvalid
	}
	var b launchBinding
	if err := json.Unmarshal([]byte(bindingJSON), &b); err != nil {
		return "", fmt.Errorf("%w: %v", ErrBindingInvalid, err)
	}
	if strings.TrimSpace(b.Workdir) == "" || (strings.TrimSpace(b.Transport) == "" && strings.TrimSpace(b.SSH) == "") {
		return "", fmt.Errorf("%w: missing transport/ssh or workdir", ErrBindingInvalid)
	}
	if endpointFP != "" {
		got := endpointFingerprint(config.HostConfig{Transport: b.Transport, SSH: b.SSH, OS: b.OS}, b.Workdir)
		if got != endpointFP {
			return "", fmt.Errorf("%w: endpoint_fp mismatch", ErrEndpointChanged)
		}
	}
	normOS := func(s string) string {
		v := strings.ToLower(strings.TrimSpace(s))
		if v == "" {
			return "linux"
		}
		return v
	}
	normTransport := func(tr, ssh string) string {
		v := strings.ToLower(strings.TrimSpace(tr))
		if v != "" {
			return v
		}
		if strings.TrimSpace(ssh) != "" {
			return "ssh"
		}
		return "local"
	}
	if normTransport(b.Transport, b.SSH) != normTransport(host.Transport, host.SSH) ||
		strings.TrimSpace(b.SSH) != strings.TrimSpace(host.SSH) ||
		normOS(b.OS) != normOS(host.OS) {
		return "", fmt.Errorf("%w: host endpoint differs from recorded binding", ErrEndpointChanged)
	}
	return b.Workdir, nil
}

// EndpointFingerprinter is implemented by an adapter that can tell where a job would run
// according to the current configuration.
type EndpointFingerprinter interface {
	CurrentEndpointFP(job *store.Job) (string, error)
}
