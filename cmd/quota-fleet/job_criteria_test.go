package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func TestDirectJobCreateAcceptanceCriteria(t *testing.T) {
	t.Run("rejects malformed criteria and accepts valid", func(t *testing.T) {
		db := filepath.Join(t.TempDir(), "fleet.db")
		cfg := filepath.Join(t.TempDir(), "none.yaml")
		bad := "freeform\ncontains: summary.md:: #issuecomment"

		var out, errOut bytes.Buffer
		code := run([]string{"job", "create", "--direct", "--db", db, "--config", cfg, "--title", "t", "--acceptance", bad}, &out, &errOut)
		if code == 0 {
			t.Fatalf("expected failure, got code=0 stdout=%s stderr=%s", out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "line 2") || !strings.Contains(errOut.String(), "contains: summary.md:: #issuecomment") || !strings.Contains(errOut.String(), "contains: <path> :: <text>") {
			t.Fatalf("unexpected stderr: %s", errOut.String())
		}

		// Valid criteria succeeds.
		out.Reset()
		errOut.Reset()
		code = run([]string{"job", "create", "--direct", "--db", db, "--config", cfg, "--title", "ok", "--acceptance", "file_nonempty: out.md\ncontains: out.md :: done"}, &out, &errOut)
		if code != 0 {
			t.Fatalf("expected success, got code=%d stderr=%s", code, errOut.String())
		}

		// Verify only the valid job was created.
		out.Reset()
		errOut.Reset()
		if code := run([]string{"job", "list", "--status", "queued", "--db", db}, &out, &errOut); code != 0 {
			t.Fatalf("list failed: %d %s", code, errOut.String())
		}
		if strings.Contains(out.String(), "summary.md::") || !strings.Contains(out.String(), "ok") {
			t.Fatalf("unexpected jobs: %s", out.String())
		}
	})

	t.Run("preserves legacy resend", func(t *testing.T) {
		db := filepath.Join(t.TempDir(), "fleet.db")
		cfg := filepath.Join(t.TempDir(), "none.yaml")
		bad := "contains: summary.md:: #issuecomment"
		ctx := context.Background()

		st, err := store.Open(ctx, db, store.Options{})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, _, err := st.CreateJob(ctx, store.CreateJobParams{
			RequestID:          "legacy-direct",
			Title:              "legacy",
			AcceptanceCriteria: bad,
		}); err != nil {
			t.Fatalf("seed: %v", err)
		}
		_ = st.Close()

		var out, errOut bytes.Buffer
		code := run([]string{"job", "create", "--direct", "--db", db, "--config", cfg, "--request-id", "legacy-direct", "--title", "legacy", "--acceptance", bad}, &out, &errOut)
		if code != 0 || !strings.Contains(out.String(), "existing job") {
			t.Fatalf("legacy resend: code=%d stdout=%s stderr=%s", code, out.String(), errOut.String())
		}
	})

	t.Run("secret withholding matrix", func(t *testing.T) {
		secret := "gh" + "p_" + strings.Repeat("Ab3", 13)
		bad := "contains: summary.md:: " + secret

		writeCfg := func(t *testing.T, content string) string {
			t.Helper()
			dir := t.TempDir()
			p := filepath.Join(dir, "fleet.yaml")
			full := "instance_id: test\ndata_dir: " + dir + "\n" + content
			if err := os.WriteFile(p, []byte(full), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}

		cases := []struct {
			name     string
			yaml     string
			wantText string
			wantWarn string
		}{
			{"enforce", "secret_scan:\n  mode: enforce\n", "github-token", ""},
			{"off", "secret_scan:\n  mode: off\n", "contains: <path> :: <text>", ""},
			{"dry_run hit", "secret_scan:\n  mode: dry_run\n", "contains: <path> :: <text>", "WARNING: dry_run:"},
			{"dry_run err", "secret_scan:\n  mode: dry_run\n  env_files: [/nonexistent/path/missing.env]\n", "contains: <path> :: <text>", "WARNING: secret scan (dry_run) could not run"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db := filepath.Join(t.TempDir(), "fleet.db")
				cfg := writeCfg(t, tc.yaml)
				var out, errOut bytes.Buffer
				code := run([]string{"job", "create", "--direct", "--db", db, "--config", cfg, "--title", "t", "--acceptance", bad}, &out, &errOut)
				combined := out.String() + errOut.String()
				if code == 0 || strings.Contains(combined, secret) || !strings.Contains(errOut.String(), tc.wantText) {
					t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
				}
				if tc.wantWarn != "" && !strings.Contains(errOut.String(), tc.wantWarn) {
					t.Fatalf("missing expected warning %q in stderr: %s", tc.wantWarn, errOut.String())
				}
			})
		}

		t.Run("allowed secret", func(t *testing.T) {
			db := filepath.Join(t.TempDir(), "fleet.db")
			cfgPath := writeCfg(t, "secret_scan:\n  mode: enforce\n")
			ctx := context.Background()
			cfg, err := config.Load(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(ctx, db, store.Options{Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			opts, err := cfg.SecretScanOptions()
			if err != nil {
				t.Fatal(err)
			}
			sc, err := st.NewSecretScanner(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			res, err := sc.Scan(ctx, secretscan.PhaseRegister, nil, secretscan.Input{Name: "acceptance_criteria", Lines: []secretscan.Line{{No: 1, Text: bad}}})
			if err != nil || len(res.Blocked) == 0 {
				t.Fatalf("scan: res=%+v err=%v", res, err)
			}
			f := res.Blocked[0]
			if _, err := st.AllowSecret(ctx, store.SecretAllowance{Fingerprint: f.Fingerprint, Rule: f.Rule, Reason: "fixture"}); err != nil {
				t.Fatal(err)
			}
			_ = st.Close()

			var out, errOut bytes.Buffer
			code := run([]string{"job", "create", "--direct", "--db", db, "--config", cfgPath, "--title", "t", "--acceptance", bad}, &out, &errOut)
			combined := out.String() + errOut.String()
			if code == 0 || strings.Contains(combined, secret) || !strings.Contains(errOut.String(), "contains: <path> :: <text>") {
				t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
			}
		})
	})
}
