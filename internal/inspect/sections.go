package inspect

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/evaluator"
	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// summaries builds the files that span the whole target.
func (b *builder) summaries() {
	b.file("target.json", b.targetFile)
	b.file("timeline.json", b.timelineFile)
	b.file("gate.json", b.gateFile)
	b.file("selection.json", b.selectionFile)
	b.file("evaluation.json", b.evaluationFile)
	b.file("config.json", b.configFile)
}

func (b *builder) targetFile() map[string]any {
	ids := func(table, column string) []any {
		out := []any{}
		for _, row := range b.data.Tables[table] {
			out = append(out, b.value(column, row[column]))
		}
		return out
	}
	related := []map[string]any{}
	for _, row := range b.data.Related {
		related = append(related, map[string]any{"id": row.Int("id"), "status": code(row.Text("status"))})
	}
	chains := []map[string]any{}
	for _, row := range b.data.Tables["jobs"] {
		if row.Text("chain_run_id") != "" {
			chains = append(chains, map[string]any{"job_id": row.Int("id"),
				"chain_run_id": b.mask(row.Text("chain_run_id")), "chain_seq": row.Int("chain_seq")})
		}
	}
	return map[string]any{"format": FormatVersion, "target": b.plan.Target, "job_ids": ids("jobs", "id"),
		"held_ids": ids("held_jobs", "id"), "related_jobs": related, "chain_membership": chains,
		"diff": "not_recorded"}
}

func (b *builder) timelineFile() map[string]any {
	type event struct {
		At      string `json:"at"`
		Event   string `json:"event"`
		Subject string `json:"subject"`
	}
	events := []event{}
	add := func(table, subject string, columns ...string) {
		for _, row := range b.data.Tables[table] {
			for _, col := range columns {
				if at := row.Text(col); at != "" {
					name := table + "." + col
					if table == "signal_outbox" {
						name += " " + code(row.Text("event")) + " (" + code(row.Text("src")) + ")"
					}
					events = append(events, event{b.mask(at), name, b.mask(row.Text(subject))})
				}
			}
		}
	}
	add("jobs", "id", "created_at", "claimed_at", "completed_at", "delivered_at", "updated_at")
	add("launch_attempts", "job_id", "created_at")
	add("signal_outbox", "job_id", "created_at")
	add("held_jobs", "id", "created_at", "released_at", "cancelled_at")
	add("gate_decisions", "id", "decided_at")
	add("job_agent_changes", "id", "created_at")
	add("chain_runs", "id", "created_at", "updated_at")
	add("chain_steps", "seq", "created_at")
	add("chain_publish", "seq", "started_at", "finished_at")
	slices.SortStableFunc(events, func(x, y event) int {
		return strings.Compare(x.At+"\x00"+x.Event+"\x00"+x.Subject, y.At+"\x00"+y.Event+"\x00"+y.Subject)
	})
	return map[string]any{"as_of": "recorded", "complete": false,
		"note": "No full history of state changes is stored; only recorded events are listed.", "events": events}
}

func usageError(raw string) string {
	if raw == "" {
		return ""
	}
	if quota.SanitizeCollectorError(raw) == raw && raw != quota.RedactedCollectorError {
		return raw
	}
	return "other"
}

// usageView copies the listed fields of a usage measurement.
func (b *builder) usageView(raw string) any {
	if raw == "" {
		return "not_recorded"
	}
	var u store.UsageMeasurement
	if json.Unmarshal([]byte(raw), &u) != nil {
		return StateUnsupportedSchema
	}
	str := func(p *string) any {
		if p == nil {
			return nil
		}
		return b.mask(*p)
	}
	return map[string]any{"pool": b.mask(u.Pool), "status": b.mask(u.Status), "measured_at": u.MeasuredAt,
		"weekly_remaining_pct": u.WeeklyRemainingPct, "short_remaining_pct": u.ShortRemainingPct,
		"reset_at": str(u.ResetAt), "short_reset_at": str(u.ShortResetAt), "granularity": b.mask(u.Granularity),
		"claim_nonce": b.mask(u.ClaimNonce), "error": usageError(u.Error)}
}

type heldSnapshot struct {
	Format     string         `json:"format"`
	Decision   string         `json:"decision"`
	BlockedBy  string         `json:"blocked_by"`
	Reason     string         `json:"reason"`
	Detail     string         `json:"detail"`
	PoolError  string         `json:"pool_error"`
	MeasuredAt string         `json:"measured_at"`
	DecidedAt  string         `json:"decided_at"`
	AgeSeconds *int64         `json:"age_seconds"`
	Pools      []heldSnapPool `json:"pools"`
}

type heldSnapPool struct {
	Pool                   string `json:"pool"`
	Status                 string `json:"status"`
	BlockedBy              string `json:"blocked_by"`
	Reason                 string `json:"reason"`
	Detail                 string `json:"detail"`
	PoolError              string `json:"pool_error"`
	AgeSeconds             *int64 `json:"age_seconds"`
	WeeklyRemainingPercent *int   `json:"weekly_remaining_percent"`
	ShortRemainingPercent  *int   `json:"short_remaining_percent"`
	WeeklyResetAt          string `json:"weekly_reset_at"`
	ShortResetAt           string `json:"short_reset_at"`
	ShortWindow            string `json:"short_window"`
	MeasuredAt             string `json:"measured_at"`
	CooldownUntil          string `json:"cooldown_until"`
	ServiceStale           bool   `json:"service_stale"`
}

func reasonCode(raw string) string {
	if raw == "" || gateReasonCode(raw) == raw {
		return raw
	}
	return "other"
}

func (b *builder) snapshotView(raw string) any {
	if raw == "" {
		return "not_recorded"
	}
	var s heldSnapshot
	if json.Unmarshal([]byte(raw), &s) != nil {
		return StateUnsupportedSchema
	}
	pools := []map[string]any{}
	for _, p := range s.Pools {
		pools = append(pools, map[string]any{"pool": b.mask(p.Pool), "status": b.mask(p.Status),
			"blocked_by": code(p.BlockedBy), "reason": reasonCode(p.Reason), "pool_error": usageError(p.PoolError),
			"age_seconds": p.AgeSeconds, "weekly_remaining_percent": p.WeeklyRemainingPercent,
			"short_remaining_percent": p.ShortRemainingPercent, "weekly_reset_at": b.mask(p.WeeklyResetAt),
			"short_reset_at": b.mask(p.ShortResetAt), "short_window": b.mask(p.ShortWindow),
			"measured_at": b.mask(p.MeasuredAt), "cooldown_until": b.mask(p.CooldownUntil), "stale": p.ServiceStale})
	}
	return map[string]any{"format": b.mask(s.Format), "decision": code(s.Decision), "blocked_by": code(s.BlockedBy),
		"reason": reasonCode(s.Reason), "pool_error": usageError(s.PoolError), "measured_at": b.mask(s.MeasuredAt),
		"decided_at": b.mask(s.DecidedAt), "age_seconds": s.AgeSeconds, "pools": pools}
}

func (b *builder) gateFile() map[string]any {
	decisions := []map[string]any{}
	for _, row := range b.data.Tables["gate_decisions"] {
		rec := b.record("gate_decisions", row)
		rec["reason_code"] = gateReasonCode(row.Text("reason"))
		rec["as_of"] = "recorded"
		decisions = append(decisions, rec)
	}
	held := []map[string]any{}
	for _, row := range b.data.Tables["held_jobs"] {
		held = append(held, map[string]any{"held_id": b.mask(row.Text("id")), "as_of": "recorded",
			"snapshot_summary": b.snapshotView(row.Text("snapshot_summary"))})
	}
	usage := []map[string]any{}
	for _, row := range b.data.Tables["jobs"] {
		usage = append(usage, map[string]any{"job_id": row.Int("id"), "as_of": "recorded",
			"start": b.usageView(row.Text("usage_start")), "end": b.usageView(row.Text("usage_end"))})
	}
	cooldowns := b.records("pool_cooldowns", nil)
	for _, c := range cooldowns {
		c["as_of"] = "bundle_time"
	}
	return map[string]any{"decisions": decisions, "held": held, "usage": usage,
		"current_cooldowns": cooldowns, "usage_snapshot": "not_recorded"}
}

func (b *builder) selectionFile() map[string]any {
	jobs := []map[string]any{}
	for _, row := range b.data.Tables["jobs"] {
		rec := map[string]any{"job_id": row.Int("id")}
		for _, col := range []string{"agent", "model", "launched_model", "pool", "alt_pools", "selected_agent",
			"selected_model", "selected_pool", "selection_reason", "selection_mode", "effort", "project", "priority"} {
			rec[col] = b.value(col, row[col])
		}
		jobs = append(jobs, rec)
	}
	return map[string]any{"as_of": "recorded", "jobs": jobs, "agent_changes": b.records("job_agent_changes", nil),
		"schedule_decisions": b.records("schedule_decisions", nil)}
}

func errorClass(last string) string {
	switch {
	case last == "":
		return "none"
	case strings.HasPrefix(last, "agent exited with code"):
		return "agent_exit"
	case strings.HasPrefix(last, "acceptance criteria failed"):
		return "criteria_failed"
	case strings.HasPrefix(last, "evaluation failed after"):
		return "evaluation_error"
	}
	return "other"
}

// parseResult reads result_text as an evaluation report only when it has exactly one
// line per acceptance criterion, each starting with that criterion, so that lines of a
// log tail are not taken for verdicts.
func parseResult(result, acceptance string) (overall string, criteria []map[string]any, ok bool) {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(result, "\r\n", "\n")), "\n")
	want := evaluator.ParseCriteria(acceptance)
	if len(want) == 0 || len(lines) != len(want)+1 || lines[0] != "overall: PASS" && lines[0] != "overall: FAIL" {
		return "", nil, false
	}
	for i, c := range want {
		line := lines[i+1]
		var verdict string
		for _, v := range []string{"PASS", "FAIL"} {
			if rest, found := strings.CutPrefix(line, "- ["+v+"] "+c); found && (rest == "" || strings.HasPrefix(rest, " (")) {
				verdict = v
			}
		}
		if verdict == "" {
			return "", nil, false
		}
		kind, _, typed := strings.Cut(c, ":")
		if !typed || kind != "file_exists" && kind != "file_nonempty" && kind != "contains" && kind != "command" {
			kind = "natural_language"
		}
		criteria = append(criteria, map[string]any{"number": i + 1, "kind": kind, "verdict": verdict})
	}
	return strings.TrimPrefix(lines[0], "overall: "), criteria, true
}

func (b *builder) evaluationFile() map[string]any {
	jobs := []map[string]any{}
	for _, row := range b.data.Tables["jobs"] {
		rec := map[string]any{"job_id": row.Int("id"), "status": code(row.Text("status")),
			"last_error_class": errorClass(row.Text("last_error"))}
		if result := row.Text("result_text"); result == "" {
			rec["result"] = "not_recorded"
		} else if overall, criteria, ok := parseResult(result, row.Text("acceptance_criteria")); ok {
			rec["result"], rec["criteria"] = overall, criteria
		} else {
			rec["result"] = "unparsed"
		}
		jobs = append(jobs, rec)
	}
	artifacts := []map[string]any{}
	for _, row := range b.data.Tables["chain_artifacts"] {
		rec := b.record("chain_artifacts", row)
		var findings []json.RawMessage
		if raw := row.Text("unresolved_findings_json"); raw != "" {
			if json.Unmarshal([]byte(raw), &findings) != nil {
				rec["unresolved_findings_count"] = StateUnsupportedSchema
			} else {
				rec["unresolved_findings_count"] = len(findings)
			}
		}
		artifacts = append(artifacts, rec)
	}
	decisions := b.records("decision_log", nil)
	for _, d := range decisions {
		d["unverified_reference"] = true
	}
	checks := []map[string]any{}
	for _, row := range b.data.Tables["job_state_checks"] {
		var list []struct {
			Kind string `json:"kind"`
		}
		rec := map[string]any{"job_id": row.Int("job_id")}
		if json.Unmarshal([]byte(row.Text("checks_json")), &list) != nil {
			rec["checks"] = StateUnsupportedSchema
		} else {
			out := []map[string]any{}
			for i, c := range list {
				out = append(out, map[string]any{"number": i + 1, "kind": b.mask(c.Kind)})
			}
			rec["checks"] = out
		}
		checks = append(checks, rec)
	}
	evidence := []any{}
	for _, row := range b.data.Tables["state_check_evidence"] {
		evidence = append(evidence, b.evidenceView(row.Text("evidence_json")))
	}
	return map[string]any{"as_of": "recorded", "jobs": jobs, "verdicts": artifacts, "decision_log": decisions,
		"state_checks": checks, "state_check_evidence": evidence}
}

func (b *builder) evidenceView(raw string) any {
	var e statecheck.Evidence
	if json.Unmarshal([]byte(raw), &e) != nil || e.Schema != statecheck.EvidenceSchema {
		return StateUnsupportedSchema
	}
	checks := []map[string]any{}
	for _, c := range e.Checks {
		differences := []string{}
		for _, d := range c.Differences {
			differences = append(differences, b.mask(string(d)))
		}
		rec := map[string]any{"index": c.Index, "kind": b.mask(c.Expected.Kind), "result": b.mask(c.Result),
			"reason": b.mask(string(c.Reason)), "differences": differences, "http_status": c.HTTPStatus}
		if o := c.Observed; o != nil && o.PR != nil {
			rec["pull_request"] = map[string]any{"number": o.PR.Number, "state": b.mask(o.PR.State),
				"draft": o.PR.IsDraft, "head_sha": b.mask(o.PR.HeadSHA), "mergeable": b.mask(o.PR.Mergeable)}
		}
		if o := c.Observed; o != nil && o.Ref != nil {
			rec["ref_sha"] = b.mask(o.Ref.SHA)
		}
		checks = append(checks, rec)
	}
	return map[string]any{"schema": e.Schema, "job_id": e.JobID, "generation": e.ClaimGeneration, "attempt": e.Attempt,
		"observed_at": e.ObservedAt, "reason": b.mask(string(e.Reason)), "checks": checks}
}

// configFile copies the allowed settings one by one; a new setting does not appear.
func (b *builder) configFile() map[string]any {
	cfg := b.opts.Config
	pools := map[string]bool{}
	for _, table := range []string{"jobs", "held_jobs", "gate_decisions"} {
		for _, row := range b.data.Tables[table] {
			for _, col := range []string{"pool", "selected_pool", "requested_pool", "released_pool"} {
				pools[row.Text(col)] = true
			}
		}
	}
	poolViews := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(pools)) {
		if p, ok := cfg.Pools[name]; ok {
			poolViews[b.mask(name)] = map[string]any{"reserve_percent": p.ReservePercent, "short_window": p.ShortWindow,
				"unmeasured": p.Unmeasured, "weekly_hours": p.WeeklyHours,
				"scheduled": p.Schedule != nil}
		}
	}
	q, ev := cfg.Quota, cfg.Evaluator
	str := func(p *string) any {
		if p == nil {
			return nil
		}
		return b.mask(*p)
	}
	return map[string]any{
		"as_of": "bundle_time", "format": FormatVersion, "instance_id_matches": true,
		"adapter":   b.mask(cfg.Runtime.Adapter),
		"limits":    map[string]any{"max_claimed": cfg.Limits.MaxClaimed, "attempts_cap": cfg.Limits.AttemptsCap},
		"host_gate": map[string]any{"mode": b.mask(cfg.HostGate.EffectiveMode())},
		"quota": map[string]any{"gate_mode": b.mask(q.GateMode), "usage_format": b.mask(q.UsageFormat),
			"stale_after": b.mask(q.StaleAfter),
			"pace":        map[string]any{"mode": b.mask(q.Pace.Mode), "urgent_pace": q.Pace.UrgentPace, "tie": q.Pace.Tie},
			"cooldown": map[string]any{"enabled": q.Cooldown.Enabled, "initial": str(q.Cooldown.Initial),
				"multiplier": q.Cooldown.Multiplier, "max": str(q.Cooldown.Max),
				"streak_reset_after": str(q.Cooldown.StreakResetAfter)},
			"requeue": map[string]any{"enabled": q.Requeue.Enabled, "max_retries": q.Requeue.MaxRetries,
				"stall_after": str(q.Requeue.StallAfter), "failover_alt_pools": q.Requeue.FailoverAltPools}},
		"pools": poolViews,
		"evaluator": map[string]any{"mode": b.mask(ev.Mode), "decision_threshold": ev.DecisionThreshold,
			"max_eval_retries": ev.MaxEvalRetries},
		"selector":    map[string]any{"mode": b.mask(cfg.Selector.Mode)},
		"review_gate": map[string]any{"enabled": cfg.ReviewGate.Enabled},
		"chains": map[string]any{"sweep_interval": b.mask(cfg.Chains.SweepInterval),
			"stall_after": b.mask(cfg.Chains.StallAfter), "fix_head_settle": b.mask(cfg.Chains.FixHeadSettle),
			"fix_head_timeout": b.mask(cfg.Chains.FixHeadTimeout), "max_rounds_cap": cfg.Chains.MaxRoundsCap},
	}
}

func (b *builder) heldText() {
	for _, row := range b.data.Tables["held_jobs"] {
		prefix := "text/held-" + safeID(row.Text("id")) + "-"
		b.text(prefix+"request_id.txt", "prompt", row.Text("request_id"))
		for _, col := range []string{"reason", "last_error", "cancel_reason"} {
			b.text(prefix+col+".txt", "notes", row.Text(col))
		}
		var p store.CreateJobParams
		raw := row.Text("payload_json")
		if raw != "" && json.Unmarshal([]byte(raw), &p) != nil {
			b.note(prefix+"payload", StateUnsupportedSchema, "")
		} else if raw != "" {
			b.text(prefix+"title.txt", "prompt", p.Title)
			b.text(prefix+"instructions.txt", "prompt", p.Instructions)
			b.text(prefix+"acceptance_criteria.txt", "prompt", p.AcceptanceCriteria)
			b.text(prefix+"target_ref.txt", "prompt", p.TargetRef)
			b.file("held/"+safeID(row.Text("id"))+".json", func() map[string]any {
				alt := []string{}
				for _, pool := range p.AltPools {
					alt = append(alt, b.mask(pool))
				}
				return map[string]any{"as_of": "recorded", "held": b.record("held_jobs", row),
					"payload": map[string]any{"agent": b.mask(p.Agent), "model": b.mask(p.Model), "pool": b.mask(p.Pool),
						"alt_pools": alt, "effort": b.mask(p.Effort), "parent_id": p.ParentID}}
			})
		}
		var s heldSnapshot
		if json.Unmarshal([]byte(row.Text("snapshot_summary")), &s) == nil {
			details := []string{}
			note := func(pool, reason, detail, poolError string) {
				if reasonCode(reason) == "other" {
					details = append(details, pool+" reason: "+reason)
				}
				if detail != "" {
					details = append(details, pool+" detail: "+detail)
				}
				if usageError(poolError) == "other" {
					details = append(details, pool+" pool_error: "+poolError)
				}
			}
			note("overall", s.Reason, s.Detail, s.PoolError)
			for _, pool := range s.Pools {
				note(pool.Pool, pool.Reason, pool.Detail, pool.PoolError)
			}
			b.text(prefix+"snapshot.txt", "notes", strings.Join(details, "\n"))
		}
	}
	for _, row := range b.data.Tables["gate_decisions"] {
		b.text(fmt.Sprintf("text/gate-%d-reason.txt", row.Int("id")), "notes", row.Text("reason"))
	}
	for _, row := range b.data.Tables["job_agent_changes"] {
		b.text(fmt.Sprintf("text/agent-change-%d-reason.txt", row.Int("id")), "notes", row.Text("reason"))
	}
	for i, row := range b.data.Tables["pool_cooldowns"] {
		for _, col := range []string{"last_pattern", "cleared_reason"} {
			b.text(fmt.Sprintf("text/cooldown-%d-%s.txt", i+1, col), "notes", row.Text(col))
		}
	}
}

// safeID keeps file names to fixed characters.
func safeID(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, s)
}

func (b *builder) chain() {
	b.file("chain.json", func() map[string]any {
		out := map[string]any{"as_of": "recorded"}
		for _, table := range []string{"chain_runs", "chain_steps", "chain_publish", "chain_publish_targets",
			"chain_state_targets", "chain_state_heads", "chain_fix_heads", "chain_fix_trees", "chain_convergence_checks",
			"chain_decision_resolutions",
			"chain_notifications", "chain_approvals"} {
			out[table] = b.records(table, nil)
		}
		provenance := []map[string]any{}
		for _, row := range b.data.Tables["chain_resume_provenance"] {
			// A run resumed from this one is named by ID only.
			if row.Text("run_id") != b.plan.Target.ID {
				provenance = append(provenance, map[string]any{"resumed_by_run_id": b.mask(row.Text("run_id"))})
				continue
			}
			rec := b.record("chain_resume_provenance", row)
			var reused []map[string]any
			if json.Unmarshal([]byte(row.Text("reused_artifacts_json")), &reused) != nil {
				rec["reused_artifacts"] = StateUnsupportedSchema
			} else {
				views := []map[string]any{}
				for _, a := range reused {
					view := map[string]any{}
					if sha, ok := a["sha256"].(string); ok {
						view["sha256"] = b.mask(sha)
					}
					if size, ok := a["size"].(float64); ok {
						view["size"] = size
					}
					views = append(views, view)
				}
				rec["reused_artifacts_count"], rec["reused_artifacts"] = len(views), views
			}
			provenance = append(provenance, rec)
		}
		out["chain_resume_provenance"] = provenance
		return out
	})
	for _, row := range b.data.Tables["chain_runs"] {
		for _, col := range []string{"request_id", "title", "scope"} {
			b.text("text/chain-"+col+".txt", "prompt", row.Text(col))
		}
		b.text("text/chain-stop_detail.txt", "notes", row.Text("stop_detail"))
		var def struct {
			Steps map[string]map[string]any `json:"steps"`
		}
		if raw := row.Text("definition_json"); raw != "" && json.Unmarshal([]byte(raw), &def) != nil {
			b.note("text/definition", StateUnsupportedSchema, "")
		}
		for _, step := range slices.Sorted(maps.Keys(def.Steps)) {
			for _, field := range []string{"instructions", "acceptance_criteria"} {
				value, _ := def.Steps[step][field].(string)
				if list, ok := def.Steps[step][field].([]any); ok {
					var lines []string
					for _, v := range list {
						lines = append(lines, fmt.Sprint(v))
					}
					value = strings.Join(lines, "\n")
				}
				b.text("text/definition-"+safeID(step)+"-"+field+".txt", "prompt", value)
			}
		}
	}
	for _, t := range []struct{ table, key, column, class string }{
		{"chain_artifacts", "job_id", "reason", "evaluation"},
		{"chain_artifacts", "job_id", "unresolved_findings_json", "evaluation"},
		{"chain_publish", "seq", "detail", "notes"},
		{"chain_publish", "seq", "observed_body_head", "notes"},
		{"chain_fix_heads", "seq", "detail", "notes"},
		{"chain_fix_trees", "seq", "detail", "notes"},
		{"chain_convergence_checks", "seq", "evidence_json", "evaluation"},
		{"chain_resume_provenance", "run_id", "operator_reason", "notes"},
		{"chain_notifications", "revision", "last_error", "notes"},
		{"chain_approvals", "seq", "comment", "notes"},
	} {
		for i, row := range b.data.Tables[t.table] {
			value := row.Text(t.column)
			if t.column == "unresolved_findings_json" {
				value = findingsText(value)
			}
			if t.column == "evidence_json" {
				value = jsonStrings(value)
			}
			if t.table == "chain_resume_provenance" && row.Text("run_id") != b.plan.Target.ID {
				continue
			}
			b.text(fmt.Sprintf("text/%s-%d-%s.txt", t.table, i+1, strings.TrimSuffix(t.column, "_json")), t.class, value)
		}
	}
}

// jsonStrings lists every string of a JSON document, decoded for the same reason as
// findingsText. A value that is not JSON is returned as it is, to be masked as text.
func jsonStrings(raw string) string {
	var doc any
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return raw
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			out = append(out, v)
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(v)) {
				walk(v[key])
			}
		}
	}
	walk(doc)
	return strings.Join(out, "\n")
}

// findingsText decodes the findings so that they are masked before any encoding.
func findingsText(raw string) string {
	var list []string
	if json.Unmarshal([]byte(raw), &list) != nil {
		return ""
	}
	return strings.Join(list, "\n")
}
