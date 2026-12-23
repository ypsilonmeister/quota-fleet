package inspect

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const runID = "11111111-2222-3333-4444-555555555555"
const heldRow = "held-0123456789abcdef"

type fixture struct {
	dir, db, work string
	sql           *sql.DB
	cfg           *config.Config
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir()}
	f.db, f.work = filepath.Join(f.dir, "fleet.db"), filepath.Join(f.dir, "work")
	s, err := store.Open(context.Background(), f.db, store.Options{InstanceID: "inst-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	f.sql, err = sql.Open("sqlite", "file:"+f.db+"?_pragma=ignore_check_constraints(1)&_pragma=foreign_keys(0)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.sql.Close() })
	f.exec(t, `INSERT OR REPLACE INTO meta (key, value, updated_at) VALUES ('instance_id', 'inst-fixture', 'now')`)
	f.cfg = &config.Config{InstanceID: "inst-fixture", StateDir: f.dir,
		Hosts: map[string]config.HostConfig{"worker-zeta": {Transport: "local", WorkdirRoot: f.work}}}
	return f
}

func (f *fixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.sql.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func marker(table, column string) string { return "MK_" + table + "_" + column + "_END" }

// fill inserts one row whose every text column holds its own marker, except as set.
func (f *fixture) fill(t *testing.T, table string, set map[string]any) {
	t.Helper()
	rows, err := f.sql.Query(`SELECT name, type FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	var names, holes []string
	var args []any
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			t.Fatal(err)
		}
		var v any = marker(table, name)
		if strings.Contains(kind, "INT") || strings.Contains(kind, "REAL") {
			v = 0
		}
		if s, ok := set[name]; ok {
			v = s
		}
		names, holes, args = append(names, name), append(holes, "?"), append(args, v)
	}
	rows.Close()
	f.exec(t, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, strings.Join(names, ","), strings.Join(holes, ",")), args...)
}

func (f *fixture) fillAll(t *testing.T) {
	t.Helper()
	job := map[string]any{"job_id": 1}
	run := map[string]any{"run_id": runID, "seq": 1, "job_id": 1}
	with := func(base map[string]any, extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	f.fill(t, "jobs", map[string]any{"id": 1, "host": "worker-zeta", "agent": "codex", "parent_id": nil, "chain_run_id": runID,
		"workdir": "", "worktree_spec": "", "alt_pools": `[]`,
		"usage_start": `{"pool":"p","stderr":"USAGE_STDERR","account_fp":"ACCOUNTFP0123","error":"USAGE_RAW_ERROR","unknown_key":"UNKNOWN_KEY"}`,
		"usage_end":   ``})
	f.fill(t, "held_jobs", map[string]any{"id": heldRow, "released_job_id": 1, "chain_run_id": runID, "alt_pools": `[]`,
		"payload_json":     `{"title":"PAYLOAD_TITLE","instructions":"PAYLOAD_INSTRUCTIONS","session_id":"PAYLOADSESSION","unknown_key":"UNKNOWN_KEY"}`,
		"snapshot_summary": `{"decision":"would_hold","detail":"SNAPSHOT_DETAIL","unknown_key":"UNKNOWN_KEY"}`})
	f.fill(t, "gate_decisions", map[string]any{"id": 1, "job_id": 1, "held_id": heldRow, "alt_pools": `[]`})
	f.fill(t, "job_agent_changes", map[string]any{"id": 1, "job_id": 1, "from_alt_pools": `[]`, "to_alt_pools": `[]`, "chain_run_id": runID})
	f.fill(t, "launch_attempts", with(job, map[string]any{"nonce": "abc123", "binding_json": "", "rejected_log": 1}))
	f.fill(t, "host_gate_attempts", job)
	f.fill(t, "host_gate_preparations", job)
	f.fill(t, "signal_outbox", with(job, map[string]any{"id": 1}))
	f.fill(t, "pool_cooldowns", map[string]any{"pool": marker("jobs", "pool")})
	f.fill(t, "decision_log", with(job, map[string]any{"id": 1, "review_job_id": 1}))
	f.fill(t, "job_state_checks", with(job, map[string]any{"checks_json": `[{"kind":"github_pr","repo":"CHECK_REPO/x","unknown_key":"UNKNOWN_KEY"}]`}))
	f.fill(t, "state_check_runs", job)
	f.fill(t, "state_check_evidence", with(job, map[string]any{"evidence_json": `{"schema":"qf.state-check/1","unknown_key":"UNKNOWN_KEY"}`}))
	f.fill(t, "chain_runs", map[string]any{"id": runID, "definition_json": `{"steps":{"implement":{"instructions":"DEF_INSTRUCTIONS"}},"unknown_key":"UNKNOWN_KEY"}`})
	f.fill(t, "chain_steps", with(run, map[string]any{"held_id": heldRow}))
	f.fill(t, "chain_artifacts", with(run, map[string]any{"unresolved_findings_json": `["UNRESOLVED_FINDING"]`}))
	f.fill(t, "chain_publish", run)
	f.fill(t, "chain_publish_targets", run)
	f.fill(t, "chain_state_targets", run)
	f.fill(t, "chain_state_heads", run)
	f.fill(t, "chain_fix_heads", run)
	f.fill(t, "chain_fix_trees", run)
	f.fill(t, "chain_convergence_checks", run)
	f.fill(t, "chain_report_digests", job)
	f.fill(t, "chain_resume_provenance", map[string]any{"run_id": runID, "reused_artifacts_json": `[{"sha256":"aa","size":1,"unknown_key":"UNKNOWN_KEY"}]`})
	f.fill(t, "chain_decision_resolutions", map[string]any{"stopped_run_id": runID})
	f.fill(t, "chain_notifications", map[string]any{"run_id": runID})
	f.fill(t, "chain_approvals", map[string]any{"run_id": runID})
	f.fill(t, "workspace_holds", job)
	f.fill(t, "leases", job)
}

func (f *fixture) build(t *testing.T, id string, include ...string) *Plan {
	t.Helper()
	target, err := ParseTarget(id)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Build(context.Background(), target, Options{Config: f.cfg, DBPath: f.db, Include: include,
		Transport: adapter.NewFakeTransport()})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func bundleBytes(t *testing.T, p *Plan) string {
	t.Helper()
	files, err := p.files(time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, file := range files {
		all.Write(file.data)
	}
	return all.String()
}

// Each column appears exactly according to its class.
func TestColumnsFollowTheirClass(t *testing.T) {
	f := newFixture(t)
	f.fillAll(t)
	extra := map[string]string{"USAGE_STDERR": "notes", "USAGE_RAW_ERROR": "notes", "SNAPSHOT_DETAIL": "notes",
		"PAYLOAD_TITLE": "prompt", "PAYLOAD_INSTRUCTIONS": "prompt", "DEF_INSTRUCTIONS": "prompt", "UNRESOLVED_FINDING": "evaluation"}
	never := []string{"UNKNOWN_KEY", "ACCOUNTFP0123", "PAYLOADSESSION", "CHECK_REPO", "worker-zeta", "inst-fixture"}
	for _, include := range [][]string{nil, {"prompt"}, {"evaluation"}, {"notes"}, {"logs", "prompt", "evaluation", "notes"}} {
		all := bundleBytes(t, f.build(t, runID, include...))
		for table, columns := range store.InspectColumns {
			for column, class := range columns {
				present := strings.Contains(all, marker(table, column))
				switch class {
				case "never", "match", "parsed":
					if present {
						t.Errorf("include %v: %s column %s.%s is in the bundle", include, class, table, column)
					}
				case "prompt", "evaluation", "notes":
					if want := slices.Contains(include, class); present != want {
						t.Errorf("include %v: %s.%s present=%v", include, table, column, present)
					}
				}
			}
		}
		for text, class := range extra {
			if present, want := strings.Contains(all, text), slices.Contains(include, class); present != want {
				t.Errorf("include %v: %s present=%v", include, text, present)
			}
		}
		for _, text := range never {
			if strings.Contains(all, text) {
				t.Errorf("include %v: %s is in the bundle", include, text)
			}
		}
	}
	for _, id := range []string{"1", heldRow} {
		p := f.build(t, id, "prompt")
		bundleBytes(t, p)
		if p.Entry("target.json") == nil {
			t.Fatal(id, "has no target.json")
		}
	}
}

func (f *fixture) simpleJob(t *testing.T, agent, log string) string {
	t.Helper()
	f.exec(t, `INSERT INTO jobs (id, request_id, title, status, agent, host, claimed_by, result_text, created_at, updated_at)
		VALUES (7, 'r7', 'title', 'done', ?, 'worker-zeta', 'CLAIMTOKEN-777777', 'overall: FAIL
exit_code: 1
agent_log_tail:
- [PASS] fake', 'a', 'a')`, agent)
	f.exec(t, `INSERT INTO launch_attempts (job_id, nonce, created_at, planned_mode, fenced) VALUES (7, 'abc123', 'a', 'fresh', 1)`)
	dir := filepath.Join(f.work, "job-7", ".fleet", "runs", "7", "attempts", "abc123")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "agent.log")
	if err := os.WriteFile(file, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

const logPath = "jobs/7/attempts/abc123/stdout.txt"

func TestConfigHidesPoolSchedule(t *testing.T) {
	f := newFixture(t)
	reserve := 20.0
	f.cfg.Pools = map[string]config.PoolConfig{"codex": {Schedule: &config.PoolSchedule{Timezone: "Asia/Tokyo",
		Profiles: []config.ScheduleProfile{{Name: "private-name", Days: []string{"thu"}, Start: "09:17", End: "18:43", ReservePercent: &reserve}}}}}
	f.simpleJob(t, "codex", "log")
	f.exec(t, `UPDATE jobs SET pool = 'codex', selection_reason = 'codex(profile=day reserve=20)' WHERE id = 7`)
	p := f.build(t, "7")
	cfg := string(p.Entry("config.json").Data)
	if !strings.Contains(cfg, `"scheduled": true`) {
		t.Errorf("config = %s", cfg)
	}
	for _, private := range []string{"Asia/Tokyo", "private-name", "thu", "09:17", "18:43"} {
		if strings.Contains(cfg, private) {
			t.Errorf("config exposes %s: %s", private, cfg)
		}
	}
	if !strings.Contains(string(p.Entry("selection.json").Data), "profile=day reserve=20") {
		t.Error("selection reason lost the profile")
	}
}

func TestSecretsAndFormats(t *testing.T) {
	f := newFixture(t)
	f.cfg.API.Token = "APITOKEN-abcdef123456"
	log := "token APITOKEN-abcdef123456\nclaim CLAIMTOKEN-777777\nhost worker-zeta\ndir " + f.work + "\n"
	f.simpleJob(t, "codex", log)
	before := hashFile(t, f.db)
	p := f.build(t, "7", "logs", "evaluation")
	if p.Digest != f.build(t, "7", "evaluation", "logs").Digest {
		t.Fatal("digest is not stable")
	}
	e := p.Entry(logPath)
	if e == nil || e.State != StateIncluded || e.Redactions["known_secret"] != 2 {
		t.Fatalf("log entry = %+v", e)
	}
	if eval := string(p.Entry("evaluation.json").Data); !strings.Contains(eval, `"unparsed"`) {
		t.Errorf("a log tail was read as verdicts: %s", eval)
	}
	for _, format := range Formats {
		out := filepath.Join(t.TempDir(), "out")
		if err := p.Write(context.Background(), format, out, time.Now()); err != nil {
			t.Fatal(err)
		}
		files := unpack(t, format, out)
		var manifest struct{ Entries []Entry }
		if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
			t.Fatal(err)
		}
		listed := 2 // manifest.json and README.txt
		for _, entry := range manifest.Entries {
			if entry.State == StateIncluded {
				listed++
				if got := fmt.Sprintf("%x", sha256.Sum256(files[entry.Path])); got != entry.SHA256 {
					t.Errorf("%s: %s differs from the manifest", format, entry.Path)
				}
			}
		}
		if listed != len(files) {
			t.Errorf("%s: %d files, manifest %d", format, len(files), listed)
		}
		for name, data := range files {
			for _, secret := range []string{"APITOKEN-abcdef", "CLAIMTOKEN", "worker-zeta", f.work} {
				if strings.Contains(string(data), secret) {
					t.Errorf("%s %s holds %s", format, name, secret)
				}
			}
		}
		if err := p.Write(context.Background(), format, out, time.Now()); err == nil {
			t.Errorf("%s: an existing output was accepted", format)
		}
	}
	if hashFile(t, f.db) != before {
		t.Error("the database file changed")
	}
}

func TestFinalCheckAndInterruptWriteNothing(t *testing.T) {
	f := newFixture(t)
	f.cfg.API.Token = "APITOKEN-abcdef123456"
	f.simpleJob(t, "codex", "x\n")
	p := f.build(t, "7", "logs")
	out := filepath.Join(t.TempDir(), "out")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, format := range Formats {
		if err := p.Write(cancelled, format, out, time.Now()); err == nil {
			t.Fatal("interrupted write succeeded")
		}
	}
	p.Entry(logPath).Data = []byte("APITOKEN-abcdef123456")
	err := p.Write(context.Background(), "dir", out, time.Now())
	if err == nil || strings.Contains(err.Error(), "APITOKEN") || !strings.Contains(err.Error(), "final_check_failed") {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(filepath.Dir(out)); len(left) != 0 {
		t.Fatal("left behind:", left)
	}
}

func TestBuildRefusals(t *testing.T) {
	f := newFixture(t)
	f.simpleJob(t, "codex", "x\n")
	code := func(id string, cfg *config.Config, db string) string {
		target, err := ParseTarget(id)
		if err == nil {
			_, err = Build(context.Background(), target, Options{Config: cfg, DBPath: db})
		}
		var e *Error
		if !errors.As(err, &e) {
			t.Fatal(err)
		}
		return e.Code
	}
	other := *f.cfg
	other.InstanceID = "someone-else"
	link := filepath.Join(f.dir, "link.db")
	if err := os.Symlink(f.db, link); err != nil {
		t.Fatal(err)
	}
	for got, want := range map[string]string{
		code("../7", f.cfg, f.db): "invalid_id",
		code("8", f.cfg, f.db):    "target_not_found",
		code("7", &other, f.db):   "instance_id_mismatch",
		code("7", f.cfg, link):    "db_is_symlink",
	} {
		if got != want {
			t.Errorf("code %s, want %s", got, want)
		}
	}
}

// Logs are not touched without --include logs, and manual requeue is reported.
func TestOldSchemaRequeueAndAmbiguity(t *testing.T) {
	f := newFixture(t)
	f.simpleJob(t, "codex", "x\n")
	p := f.build(t, "7")
	if e := p.Entry(logPath); e.State != StateExcluded || e.Data != nil {
		t.Fatalf("%+v", e)
	}
	f.exec(t, `INSERT INTO signal_outbox (event_id, job_id, src, event, created_at) VALUES ('e', 7, 'requeue', 'queued', 'b')`)
	f.exec(t, `DELETE FROM launch_attempts`)
	f.exec(t, `ALTER TABLE jobs DROP COLUMN effort`)
	f.exec(t, `DROP TABLE decision_log`)
	p = f.build(t, "7", "logs")
	if e := p.Entry("jobs/7/attempts/unrecorded/stdout.txt"); e.State != StateNotRecorded || e.Reason != "ambiguous_attempt" {
		t.Errorf("%+v", e)
	}
	for _, name := range []string{"database/jobs.effort", "database/decision_log"} {
		if e := p.Entry(name); e == nil || e.State != StateUnsupportedSchema {
			t.Errorf("%s = %+v", name, e)
		}
	}
	if job := string(p.Entry("jobs/7/job.json").Data); !strings.Contains(job, "cleared_by_requeue") {
		t.Error(job)
	}
}

func hashFile(t *testing.T, name string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

func unpack(t *testing.T, format, out string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	strip := func(name string) string { _, rest, _ := strings.Cut(name, "/"); return path.Clean(rest) }
	read := func(r io.Reader) []byte {
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	switch format {
	case "dir":
		err := filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if want := map[bool]os.FileMode{true: 0o700, false: 0o600}[d.IsDir()]; info.Mode().Perm() != want {
				t.Errorf("%s has mode %v", p, info.Mode())
			}
			if !d.IsDir() {
				data, err := os.ReadFile(p)
				rel, _ := filepath.Rel(out, p)
				files[filepath.ToSlash(rel)] = data
				return err
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	case "zip":
		z, err := zip.OpenReader(out)
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		for _, file := range z.File {
			r, err := file.Open()
			if err != nil {
				t.Fatal(err)
			}
			files[strip(file.Name)] = read(r)
			r.Close()
		}
	default:
		in, err := os.Open(out)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		gz, err := gzip.NewReader(in)
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			files[strip(h.Name)] = read(tr)
		}
	}
	return files
}

// A writer keeps writing while bundles are built.
func TestConcurrentWriter(t *testing.T) {
	f := newFixture(t)
	f.simpleJob(t, "codex", "x\n")
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if _, err := f.sql.Exec(`UPDATE jobs SET attempts = ?, rate_limit_retries = ? WHERE id = 7`, i, i); err != nil {
				done <- err
				return
			}
		}
	}()
	for range 20 {
		var out struct {
			Job struct {
				Attempts int `json:"attempts"`
				Retries  int `json:"rate_limit_retries"`
			} `json:"job"`
		}
		if err := json.Unmarshal(f.build(t, "7").Entry("jobs/7/job.json").Data, &out); err != nil {
			t.Fatal(err)
		}
		if out.Job.Attempts != out.Job.Retries {
			t.Errorf("mixed snapshot: %+v", out.Job)
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The convergence_guard values are readable in the bundle, not "other" (Issue #120).
func TestConvergenceCodesAreKnown(t *testing.T) {
	for column, values := range map[string][]string{
		"stop_reason": {store.ChainStopNonConvergence},
		"mode":        {"record", "stop"},
		"result":      {store.ChainCheckClear, store.ChainCheckMatch, store.ChainCheckUnavailable, store.ChainTreeDistinct, store.ChainTreeRepeated},
		"kind":        {store.ChainTreeEmptyChange, store.ChainTreeStateRepeat},
		"state":       {store.ChainTreePending, store.ChainTreeFinal},
	} {
		for _, v := range values {
			if got := code(v); got != v || !codeColumns[column] {
				t.Errorf("%s %q = %q", column, v, got)
			}
		}
	}
}
