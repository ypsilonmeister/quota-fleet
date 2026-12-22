package inspect

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/redact"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// newRedactor collects every known secret and internal value of the configuration, the
// environment and all rows in scope (design §6).
func newRedactor(opts Options, data *store.InspectData) *redact.Redactor {
	r := redact.New()
	r.Internal = true
	cfg := opts.Config
	getenv := opts.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	r.AddSecret(cfg.API.Token)
	for _, t := range cfg.API.Tokens {
		r.AddSecret(t.Token)
		r.AddInternal("token_name", t.Name)
	}
	r.AddSecret(cfg.Evaluator.APIKey)
	r.AddSecret(getenv(cfg.Evaluator.EffectiveAPIKeyEnv()))
	r.AddSecret(getenv("QUOTA_FLEET_TOKEN"))
	if wh := cfg.Notifier.EffectiveWebhookURL(); wh != "" {
		r.AddSecret(wh)
		if u, err := url.Parse(wh); err == nil {
			if u.User != nil {
				p, _ := u.User.Password()
				r.AddSecret(p)
				r.AddSecret(u.User.String())
			}
			r.AddSecret(u.RawQuery)
		}
	}
	addSSH := func(target string) {
		r.AddInternal("ssh", target)
		if _, host, ok := strings.Cut(target, "@"); ok {
			r.AddInternal("ssh", host)
		}
	}
	for name, h := range cfg.Hosts {
		r.AddInternal("host", name)
		addSSH(h.SSH)
		if h.ProxyCommand != nil && strings.TrimSpace(*h.ProxyCommand) != "none" {
			r.AddSecret(*h.ProxyCommand)
		}
		for _, a := range h.Agents {
			for _, v := range a.Env {
				r.AddEnvSecret(v)
			}
		}
		for _, p := range append([]string{h.WorkdirRoot, h.KeyFile, h.KnownHostsFile}, h.DenyPaths...) {
			r.AddInternal("path", p)
		}
	}
	for _, p := range []string{cfg.StateDir, cfg.Quota.UsageFile, cfg.Chains.Publish.PrivateKeyFile,
		cfg.StateChecks.PrivateKeyFile, opts.Home, opts.DBPath} {
		r.AddInternal("path", p)
	}
	for name := range cfg.Chains.Publish.LegacyRepositories {
		r.AddInternal("repo", name)
	}
	for name := range cfg.StateChecks.Repositories {
		r.AddInternal("repo", name)
	}
	r.AddInternal("id", cfg.InstanceID)

	secrets := map[string][]string{
		"jobs":               {"claimed_by", "session_id", "session_account", "session_endpoint"},
		"workspace_holds":    {"claim_token", "hold_id"},
		"leases":             {"claim_token"},
		"host_gate_attempts": {"token"},
		"state_check_runs":   {"claim_token", "lease_owner"},
		"launch_attempts":    {"session_id", "resume_session_id", "endpoint_fp", "account_fp", "expected_account"},
		"chain_steps":        {"verdict_nonce"},
	}
	internal := map[string][]string{
		"jobs":                    {"workdir"},
		"workspace_holds":         {"workdir", "branch"},
		"leases":                  {"holder"},
		"launch_attempts":         {"attempt_dir", "capture_target"},
		"chain_artifacts":         {"repo"},
		"chain_publish":           {"repo"},
		"chain_resume_provenance": {"verified_repo"},
	}
	for table, rows := range data.Tables {
		for _, row := range rows {
			for _, col := range secrets[table] {
				r.AddSecret(row.Text(col))
			}
			for _, col := range internal[table] {
				kind := "path"
				if strings.Contains(col, "repo") {
					kind = "repo"
				}
				r.AddInternal(kind, row.Text(col))
			}
			switch table {
			case "jobs":
				addJSONValues(r, row.Text("worktree_spec"))
				for _, col := range []string{"usage_start", "usage_end"} {
					var u store.UsageMeasurement
					if json.Unmarshal([]byte(row.Text(col)), &u) == nil && u.AccountFP != nil {
						r.AddSecret(*u.AccountFP)
					}
				}
			case "held_jobs":
				var p store.CreateJobParams
				if json.Unmarshal([]byte(row.Text("payload_json")), &p) == nil {
					r.AddSecret(p.SessionID)
					r.AddSecret(p.SessionAccount)
					r.AddSecret(p.SessionEndpoint)
					r.AddInternal("path", p.Workdir)
					if p.WorktreeSpec != nil {
						raw, _ := json.Marshal(p.WorktreeSpec)
						addJSONValues(r, string(raw))
					}
				}
			case "launch_attempts":
				var b map[string]string
				if json.Unmarshal([]byte(row.Text("binding_json")), &b) == nil {
					addSSH(b["ssh"])
					for _, key := range []string{"workdir", "run_dir", "attempt_dir"} {
						r.AddInternal("path", b[key])
					}
				}
			}
		}
	}
	return r
}

// addJSONValues registers the strings of a worktree specification that look like a path
// or a branch of this installation. A plain ref such as "main" is not one.
func addJSONValues(r *redact.Redactor, raw string) {
	var spec map[string]any
	if json.Unmarshal([]byte(raw), &spec) != nil {
		return
	}
	for _, v := range spec {
		if s, ok := v.(string); ok && strings.ContainsAny(s, `/\`) {
			r.AddInternal("path", s)
		}
	}
}
