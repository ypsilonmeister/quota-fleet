package inspect

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/redact"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

type builder struct {
	opts       Options
	data       *store.InspectData
	plan       *Plan
	redactor   *redact.Redactor
	include    map[string]bool
	aliases    map[string]string
	aliasCount map[string]int
	// counts gathers the masked matches of the file being built.
	counts        map[string]int
	outputUsed    int
	rawUsed       int
	hasUnresolved bool
}

func (b *builder) add(e Entry) {
	if e.Data != nil {
		e.Size = len(e.Data)
		e.SHA256 = fmt.Sprintf("%x", sha256.Sum256(e.Data))
	}
	b.plan.Entries = append(b.plan.Entries, e)
}

func (b *builder) note(path, state, reason string) {
	b.add(Entry{Path: path, State: state, Reason: reason})
}

// file builds a JSON file; strings are masked while build runs, before encoding.
func (b *builder) file(path string, build func() map[string]any) {
	b.counts = map[string]int{}
	content := build()
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(content); err != nil {
		b.note(path, StateUnsupportedSchema, "encode_failed")
		return
	}
	b.add(Entry{Path: path, State: StateIncluded, Redactions: nonEmpty(b.counts), Data: out.Bytes()})
}

func nonEmpty(m map[string]int) map[string]int {
	if len(m) == 0 {
		return nil
	}
	return m
}

// text adds free text of one --include class, or records that it was left out.
func (b *builder) text(path, class, value string) {
	if value == "" {
		return
	}
	if !b.include[class] {
		b.note(path, StateExcluded, "requires_include:"+class)
		return
	}
	counts := map[string]int{}
	masked := b.redactor.MaskCut(value, counts)
	b.add(Entry{Path: path, State: StateIncluded, Redactions: nonEmpty(counts), Data: []byte(masked)})
}

func jobRow(id int64) func(store.InspectRow) bool {
	return func(r store.InspectRow) bool { return r.Int("job_id") == id }
}

func (b *builder) build(ctx context.Context) error {
	b.aliases, b.aliasCount = map[string]string{}, map[string]int{}
	// Aliases follow the sorted names, not the order the files mention them in.
	for _, source := range []struct{ kind, table, column string }{
		{"host", "jobs", "host"}, {"repo", "chain_artifacts", "repo"}, {"repo", "chain_publish", "repo"},
		{"repo", "chain_resume_provenance", "verified_repo"},
	} {
		var names []string
		for _, row := range b.data.Tables[source.table] {
			names = append(names, row.Text(source.column))
		}
		slices.Sort(names)
		for _, name := range names {
			b.alias(source.kind, name)
		}
	}
	b.summaries()
	for _, job := range b.data.Tables["jobs"] {
		if err := b.job(ctx, job); err != nil {
			return err
		}
	}
	b.heldText()
	if b.plan.Target.Kind == "chain" {
		b.chain()
	}
	b.absent()
	return nil
}

func (b *builder) absent() {
	b.note("diff", StateNotRecorded, "diff_not_saved")
	b.note("usage_snapshot", StateNotRecorded, "raw_snapshot_not_saved")
	b.note("run_files", StateExcluded, "not_collected")
	for _, name := range b.data.Unsupported {
		b.note("database/"+name, StateUnsupportedSchema, "")
	}
	for _, table := range slices.Sorted(maps.Keys(b.data.Omitted)) {
		b.note("database/"+table, StateExcluded, fmt.Sprintf("history_limit:%d_rows", b.data.Omitted[table]))
	}
}

// requeued reports whether a manual or rate-limit requeue or a reset is recorded, which
// clears fields of the job.
func (b *builder) requeued(id int64) bool {
	return slices.ContainsFunc(b.data.Tables["signal_outbox"], func(r store.InspectRow) bool {
		src := r.Text("src")
		return r.Int("job_id") == id && (src == "requeue" || src == "rate_limit_requeue" || src == "reset")
	})
}

func (b *builder) job(ctx context.Context, job store.InspectRow) error {
	id := job.Int("id")
	dir := fmt.Sprintf("jobs/%d/", id)
	b.file(dir+"job.json", func() map[string]any {
		out := map[string]any{"as_of": "recorded", "job": b.record("jobs", job)}
		if b.requeued(id) {
			cleared := map[string]any{}
			for _, col := range []string{"last_error", "usage_start", "usage_end", "claimed_at", "completed_at"} {
				if job.Text(col) == "" {
					cleared[col] = "not_recorded: cleared_by_requeue"
				}
			}
			out["cleared_fields"] = cleared
		}
		for _, table := range []string{"signal_outbox", "host_gate_attempts", "host_gate_preparations",
			"workspace_holds", "leases", "state_check_runs", "chain_report_digests"} {
			out[table] = b.records(table, jobRow(id))
		}
		return out
	})
	for _, col := range []string{"request_id", "title", "target_ref", "instructions", "acceptance_criteria"} {
		b.text(dir+"text/"+col+".txt", "prompt", job.Text(col))
	}
	for _, col := range []string{"result_text", "last_error"} {
		b.text(dir+"text/"+col+".txt", "evaluation", job.Text(col))
	}
	for _, col := range []string{"usage_start", "usage_end"} {
		var u store.UsageMeasurement
		if json.Unmarshal([]byte(job.Text(col)), &u) == nil {
			b.text(dir+"text/"+col+"-stderr.txt", "notes", u.Stderr)
			if usageError(u.Error) == "other" {
				b.text(dir+"text/"+col+"-error.txt", "notes", u.Error)
			}
		}
	}
	return b.attempts(ctx, job, dir)
}

func (b *builder) attempts(ctx context.Context, job store.InspectRow, dir string) error {
	id := job.Int("id")
	var rows []store.InspectRow
	for _, row := range b.data.Tables["launch_attempts"] {
		if row.Int("job_id") == id {
			rows = append(rows, row)
		}
	}
	slices.SortStableFunc(rows, func(x, y store.InspectRow) int {
		return strings.Compare(x.Text("created_at"), y.Text("created_at"))
	})
	allowRunDir := len(rows) <= 1 && !b.requeued(id)
	request := adapter.AttemptLogRequest{JobID: id, Agent: job.Text("agent"), Host: job.Text("host"),
		Workdir: job.Text("workdir"), AllowRunDir: allowRunDir}
	var spec store.WorktreeSpec
	if json.Unmarshal([]byte(job.Text("worktree_spec")), &spec) == nil {
		request.RepoPath = spec.RepoPath
	}
	if len(rows) == 0 {
		name := "unrecorded"
		for _, row := range b.data.Tables["host_gate_attempts"] {
			if row.Int("job_id") == id && row.Text("token") != "" {
				request.Nonce = store.ClaimNonce(row.Text("token"))
				name = request.Nonce
			}
		}
		b.note(dir+"attempts/"+name+"/attempt.json", StateNotRecorded, "no_launch_attempt")
		return b.logs(ctx, request, dir+"attempts/"+name+"/")
	}
	for i, row := range rows {
		nonce := row.Text("nonce")
		name := nonce
		if !validName(name) {
			name = fmt.Sprintf("invalid-%d", i+1)
		}
		path := dir + "attempts/" + name + "/"
		b.file(path+"attempt.json", func() map[string]any {
			return map[string]any{"as_of": "recorded", "attempt": b.record("launch_attempts", row),
				"has_session": row.Text("session_id") != "", "has_resume_session": row.Text("resume_session_id") != ""}
		})
		b.text(path+"revoke_error.txt", "notes", row.Text("revoke_error"))
		if row.Int("rejected_log") != 0 {
			b.note(path+"agent.resume-rejected.log", StateExcluded, "not_collected")
		}
		req := request
		req.Nonce, req.Fenced = nonce, row.Int("fenced") != 0
		req.BindingJSON, req.EndpointFP = row.Text("binding_json"), row.Text("endpoint_fp")
		if err := b.logs(ctx, req, path); err != nil {
			return err
		}
	}
	return nil
}

func validName(s string) bool {
	return s != "" && len(s) <= 64 && strings.Trim(s, "0123456789abcdef") == ""
}

func (b *builder) logs(ctx context.Context, req adapter.AttemptLogRequest, dir string) error {
	host, known := b.opts.Config.Hosts[req.Host]
	windows := known && strings.EqualFold(strings.TrimSpace(host.OS), "windows")
	for _, stream := range []adapter.LogStream{adapter.LogStreamStdout, adapter.LogStreamStderr} {
		if err := ctx.Err(); err != nil {
			return fail("interrupted")
		}
		path := dir + string(stream) + ".txt"
		if stream == adapter.LogStreamStderr && known && !windows {
			b.note(path, StateNotApplicable, "merged_into_stdout")
			continue
		}
		if !b.include["logs"] {
			b.note(path, StateExcluded, "requires_include:logs")
			continue
		}
		claude := stream == adapter.LogStreamStdout && strings.EqualFold(strings.TrimSpace(req.Agent), "claude")
		limits := adapter.AttemptLogLimits{Output: b.opts.MaxLogBytes, Raw: min(b.opts.MaxLogBytes, maxRawBytes)}
		if claude {
			limits.Raw = min(max(b.opts.MaxLogBytes*8, minClaudeRawBytes), maxClaudeRawBytes)
		}
		limits.Output = min(limits.Output, totalOutputBytes-b.outputUsed)
		limits.Raw = min(limits.Raw, totalRawBytes-b.rawUsed)
		if limits.Output <= 0 || limits.Raw <= 0 {
			b.note(path, StateExcluded, "size_limit")
			continue
		}
		req.Stream = stream
		counts := map[string]int{}
		// The renderer masks pieces and then the whole text, so a match is counted once:
		// the second pass finds only markers.
		res := adapter.ReadAttemptLog(ctx, b.opts.Config, b.opts.Transport, req, limits,
			func(s string) string { return b.redactor.MaskCut(s, counts) })
		b.rawUsed += res.RawBytes
		b.outputUsed += len(res.Content)
		e := Entry{Path: path, State: res.State, Reason: res.Reason, SourceBytes: res.SizeBytes, RawBytes: res.RawBytes,
			RawTruncated: res.RawTruncated, OutputTruncated: res.OutputTruncated, Notes: res.Notes}
		if res.State == StateIncluded {
			e.Data, e.Redactions = []byte(res.Content), nonEmpty(counts)
		}
		b.add(e)
	}
	return nil
}
