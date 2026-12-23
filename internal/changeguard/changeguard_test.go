package changeguard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	g, err := Parse([]byte(`{"allowed_paths":["internal/**"],"forbidden_paths":["go.sum"],"max_files_changed":0,"max_diff_lines":5}`))
	if err != nil || *g.MaxFilesChanged != 0 || *g.MaxDiffLines != 5 {
		t.Fatalf("%+v %v", g, err)
	}
	if again, err := Parse([]byte(g.Canonical())); err != nil || again.Canonical() != g.Canonical() {
		t.Fatalf("canonical form does not parse: %v", err)
	}
	long := func(n int) string {
		items := make([]string, n)
		for i := range items {
			items[i] = strconv.Quote(strings.Repeat("a", 200) + strconv.Itoa(i))
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	for _, bad := range []string{
		``, `null`, `[]`, `{}`, `{"x":1}`, `{"Max_diff_lines":1}`,
		`{"max_diff_lines":1,"max_diff_lines":2}`, `{"allowed_paths":null}`, `{"allowed_paths":[]}`,
		`{"allowed_paths":[null]}`, `{"allowed_paths":"a"}`, `{"max_diff_lines":-1}`, `{"max_diff_lines":1.5}`,
		`{"max_diff_lines":"1"}`, `{"max_diff_lines":1} {}`,
		`{"allowed_paths":["/a"]}`, `{"allowed_paths":["a/"]}`, `{"allowed_paths":["a//b"]}`, `{"allowed_paths":["./a"]}`,
		`{"allowed_paths":["a/../b"]}`, `{"allowed_paths":["!a"]}`, `{"allowed_paths":["a\\b"]}`, `{"allowed_paths":["["]}`,
		`{"allowed_paths":["` + strings.Repeat("a", 257) + `"]}`,
		`{"allowed_paths":` + long(15) + `,"forbidden_paths":` + long(15) + `}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %.80s", bad)
		}
	}
}

func TestMatch(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"docs/**", "docs/a/b.md", true}, {"docs/**", "docs", true}, {"docs/**", "xdocs/a", false},
		{"**/go.sum", "go.sum", true}, {"**/go.sum", "a/b/go.sum", true}, {"go.sum", "a/go.sum", false},
		{"a/**/b", "a/b", true}, {"a/**/b", "a/x/y/b", true}, {"a/**/b", "a/x/y/c", false},
		{"*.go", "a.go", true}, {"*.go", "a/b.go", false}, {"Docs/**", "docs/a", false},
		{"**/**/**/**/**/**/**/**/x", strings.Repeat("a/", 300) + "y", false},
	} {
		if got := Match(c.pattern, c.name); got != c.want {
			t.Errorf("Match(%q, %q) = %v", c.pattern, c.name, got)
		}
	}
}

type repo struct {
	t    *testing.T
	dir  string
	base string
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

func (r *repo) write(name, body string) {
	r.t.Helper()
	p := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) remove(name string) {
	r.t.Helper()
	if err := os.RemoveAll(filepath.Join(r.dir, name)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) commit(message string) {
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", message)
}

func runner(dir string) Runner {
	return func(ctx context.Context, script string) (Output, error) {
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Dir = dir
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return Output{ExitCode: exit.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String()}, nil
		}
		return Output{Stdout: stdout.String(), Stderr: stderr.String()}, err
	}
}

var baseFiles = map[string]string{
	"go.sum": "a\nb\nc\n", "src/a.go": "package a\n", "src/b.go": "package a\n// b\n",
	".gitignore": "*.log\nbuild/\n", "sub/.gitignore": "*.tmp\n!keep.tmp\n",
}

// shapes runs a case in a plain checkout and in a linked worktree on an awkward path.
func shapes(t *testing.T, fn func(t *testing.T, r *repo)) {
	for _, linked := range []bool{false, true} {
		t.Run(map[bool]string{false: "checkout", true: "linked"}[linked], func(t *testing.T) {
			r := &repo{t: t, dir: t.TempDir()}
			if linked {
				r.dir = filepath.Join(r.dir, "ma:in repo")
				if err := os.Mkdir(r.dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			r.git("init", "-q", "-b", "main")
			for name, body := range baseFiles {
				r.write(name, body)
			}
			r.commit("base")
			if linked {
				wt := filepath.Join(t.TempDir(), "w: t")
				r.git("worktree", "add", "-q", "-b", "work", wt)
				r.dir = wt
			}
			r.base = r.git("rev-parse", "HEAD")
			fn(t, r)
		})
	}
}

func (r *repo) inspect(target Target) (*Changes, error) {
	sha, root, err := Base(context.Background(), runner(r.dir))
	if err != nil {
		return nil, err
	}
	_ = sha
	target.Base, target.Root = r.base, root
	return Inspect(context.Background(), runner(r.dir), target)
}

func (r *repo) paths() []string {
	r.t.Helper()
	c, err := r.inspect(Target{})
	if err != nil {
		r.t.Fatal(err)
	}
	out := []string{}
	for p := range c.Files {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func (r *repo) want(paths ...string) {
	r.t.Helper()
	slices.Sort(paths)
	if got := r.paths(); !slices.Equal(got, paths) {
		r.t.Errorf("changed paths = %q, want %q", got, paths)
	}
}

func (r *repo) judge(declaration string) *Evidence {
	r.t.Helper()
	g, err := Parse([]byte(declaration))
	if err != nil {
		r.t.Fatal(err)
	}
	c, err := r.inspect(Target{})
	if err != nil {
		r.t.Fatal(err)
	}
	return Judge(g, r.base, c)
}

func TestChangeKinds(t *testing.T) {
	for name, fn := range map[string]func(r *repo){
		"clean":     func(r *repo) { r.want() },
		"committed": func(r *repo) { r.write("n", "1\n"); r.commit("n"); r.want("n") },
		"committed then worktree restored": func(r *repo) {
			r.write("src/a.go", "x\n")
			r.commit("x")
			r.write("src/a.go", baseFiles["src/a.go"])
			r.want("src/a.go")
		},
		"staged then restored": func(r *repo) {
			r.write("src/a.go", "x\n")
			r.git("add", "src/a.go")
			r.write("src/a.go", baseFiles["src/a.go"])
			r.want("src/a.go")
		},
		"unstaged": func(r *repo) { r.write("src/a.go", "x\n"); r.want("src/a.go") },
		"delete":   func(r *repo) { r.remove("src/a.go"); r.want("src/a.go") },
		"mode": func(r *repo) {
			if err := os.Chmod(filepath.Join(r.dir, "src/a.go"), 0o755); err != nil {
				r.t.Fatal(err)
			}
			r.want("src/a.go")
			if ev := r.judge(`{"max_diff_lines":0}`); !ev.Passed() || ev.Files != 1 {
				r.t.Errorf("mode only: %+v", ev)
			}
		},
		"symlink": func(r *repo) {
			if err := os.Symlink("/etc/passwd", filepath.Join(r.dir, "link")); err != nil {
				r.t.Fatal(err)
			}
			r.want("link")
		},
		"submodule": func(r *repo) {
			r.git("update-index", "--add", "--cacheinfo", "160000,"+r.base+",mod")
			r.git("commit", "-q", "-m", "mod")
			r.want("mod")
		},
		"special paths": func(r *repo) {
			r.write("a b", "1\n")
			r.write("n\nl", "1\n")
			r.write("bad\xff", "1\n")
			r.write(":(glob)x", "1\n")
			r.git("--literal-pathspecs", "add", ":(glob)x")
			r.want("a b", "n\nl", "bad\xff", ":(glob)x")
		},
		"file to directory": func(r *repo) {
			r.remove("go.sum")
			r.write("go.sum/x", "1\n")
			r.want("go.sum", "go.sum/x")
			ev := r.judge(`{"forbidden_paths":["go.sum"]}`)
			if ev.Passed() || ev.Files != 2 || ev.Lines != 4 {
				r.t.Errorf("%+v", ev)
			}
		},
		"directory to file": func(r *repo) {
			r.remove("src")
			r.write("src", "1\n")
			r.want("src", "src/a.go", "src/b.go")
		},
		"directory to symlink": func(r *repo) {
			r.remove("src")
			if err := os.Symlink("elsewhere", filepath.Join(r.dir, "src")); err != nil {
				r.t.Fatal(err)
			}
			r.want("src", "src/a.go", "src/b.go")
		},
		"nested repositories": func(r *repo) {
			for _, name := range []string{"unborn", "born"} {
				n := &repo{t: r.t, dir: filepath.Join(r.dir, name)}
				r.write(name+"/f", "1\n")
				n.git("init", "-q")
				if name == "born" {
					n.commit("c")
				}
			}
			r.want("born", "unborn")
			r.write("plain", "1\n")
			r.want("born", "unborn", "plain")
			if ev := r.judge(`{"max_diff_lines":100}`); ev.ViolationsTotal != 2 || ev.Violations[0].Rule != RuleUnmeasurable {
				r.t.Errorf("%+v", ev)
			}
		},
		"file to nested repository": func(r *repo) {
			r.remove("go.sum")
			r.write("go.sum/f", "1\n")
			(&repo{t: r.t, dir: filepath.Join(r.dir, "go.sum")}).git("init", "-q")
			r.want("go.sum")
		},
		"added ignore rules hide nothing": func(r *repo) {
			r.write(".gitignore", baseFiles[".gitignore"]+"secret\n")
			r.write("secret", "1\n")
			r.write("new/.gitignore", "*\n")
			r.write("new/hidden", "1\n")
			r.want(".gitignore", "secret", "new/.gitignore", "new/hidden")
			r.commit("rules")
			r.want(".gitignore", "secret", "new/.gitignore", "new/hidden")
		},
		"base ignore rules": func(r *repo) {
			r.write("x.log", "1\n")
			r.write("build/out", "1\n")
			r.write("sub/a.tmp", "1\n")
			r.write("sub/keep.tmp", "1\n")
			r.want("sub/keep.tmp")
			r.git("add", "-f", "x.log")
			r.want("sub/keep.tmp", "x.log")
		},
		"info exclude and excludesFile": func(r *repo) {
			r.write("hidden", "1\n")
			exclude := r.git("rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
			if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
				r.t.Fatal(err)
			}
			if err := os.WriteFile(exclude, []byte("hidden\n"), 0o644); err != nil {
				r.t.Fatal(err)
			}
			r.git("config", "core.excludesFile", exclude)
			r.want("hidden")
		},
		"real index untouched": func(r *repo) {
			r.write("staged", "1\n")
			r.git("add", "staged")
			r.write("untracked", "1\n")
			before := r.git("ls-files", "--stage", "-v")
			r.want("staged", "untracked")
			if after := r.git("ls-files", "--stage", "-v"); after != before {
				r.t.Errorf("index changed:\n%s\n---\n%s", before, after)
			}
		},
		"assume unchanged and skip worktree": func(r *repo) {
			r.git("update-index", "--assume-unchanged", "src/a.go")
			r.git("update-index", "--skip-worktree", "src/b.go")
			r.write("src/a.go", "x\n")
			r.write("src/b.go", "x\n")
			r.git("config", "core.ignoreStat", "true")
			r.want("src/a.go", "src/b.go")
		},
		"amend and reset": func(r *repo) {
			r.write("n", "1\n")
			r.commit("n")
			r.git("commit", "-q", "--amend", "-m", "other")
			r.want("n")
			r.git("reset", "-q", "--soft", r.base)
			r.want("n")
			r.git("reset", "-q", "--hard", r.base)
			r.want()
		},
		"replace ref": func(r *repo) {
			r.write("n", "1\n")
			r.commit("n")
			r.git("replace", r.git("rev-parse", "HEAD"), r.base)
			r.want("n")
		},
		"core.worktree elsewhere": func(r *repo) {
			r.write("n", "1\n")
			sha, root, err := Base(context.Background(), runner(r.dir))
			if err != nil {
				r.t.Fatal(err)
			}
			other := r.t.TempDir()
			r.git("config", "core.worktree", other)
			// A linked worktree ignores the setting and keeps its own directory.
			if _, got, err := Base(context.Background(), runner(r.dir)); err == nil && got != root {
				r.t.Errorf("a base was taken in %s", got)
			}
			c, err := Inspect(context.Background(), runner(r.dir), Target{Base: sha, Root: root})
			if err != nil || c.Files["n"] == nil {
				r.t.Errorf("%+v %v", c, err)
			}
		},
		"fleet directories": func(r *repo) {
			r.write(".fleet/a", "1\n")
			r.write(".qf-chain/a", "1\n")
			r.write("x/.fleet/a", "1\n")
			r.want("x/.fleet/a")
			r.git("add", ".fleet/a")
			r.want("x/.fleet/a", ".fleet/a")
		},
		"fleet file and symlink": func(r *repo) {
			r.write(".fleet", "1\n")
			if err := os.Symlink("src", filepath.Join(r.dir, ".qf-chain")); err != nil {
				r.t.Fatal(err)
			}
			r.want(".fleet", ".qf-chain")
		},
	} {
		t.Run(name, func(t *testing.T) { shapes(t, func(t *testing.T, r *repo) { r.t = t; fn(r) }) })
	}
}

func TestIgnoreFileShapes(t *testing.T) {
	r := &repo{t: t, dir: t.TempDir()}
	r.git("init", "-q")
	r.write("rules", "hidden\n")
	if err := os.Symlink("rules", filepath.Join(r.dir, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	r.commit("symlinked rules only")
	r.base = r.git("rev-parse", "HEAD")
	r.write("hidden", "1\n")
	r.want("hidden")
	r.write("d\nir/.gitignore", "z\n")
	r.commit("newline directory")
	r.base = r.git("rev-parse", "HEAD")
	r.write("d\nir/z", "1\n")
	r.want()
}

func TestRules(t *testing.T) {
	shapes(t, func(t *testing.T, r *repo) {
		r.git("mv", "src/a.go", "moved.go")
		for _, g := range []string{`{"allowed_paths":["src/**"]}`, `{"forbidden_paths":["src/**"]}`} {
			if ev := r.judge(g); ev.Passed() || ev.Files != 2 {
				t.Errorf("rename against %s: %+v", g, ev)
			}
		}
		ev := r.judge(`{"allowed_paths":["**"],"forbidden_paths":["moved.go"]}`)
		if ev.ViolationsTotal != 1 || ev.Violations[0].Rule != RuleForbidden || !strings.Contains(ev.Summary(), "path=moved.go") {
			t.Errorf("forbidden wins: %+v", ev)
		}
		r.git("reset", "-q", "--hard")

		r.write("n", "1\n2\n3\n")
		r.commit("n")
		r.write("n", "1\n2\n3\n")
		if ev := r.judge(`{"max_diff_lines":3,"max_files_changed":1}`); !ev.Passed() {
			t.Errorf("exactly the limit, counted once: %+v", ev)
		}
		if ev := r.judge(`{"max_diff_lines":2,"max_files_changed":0}`); ev.ViolationsTotal != 2 {
			t.Errorf("over the limit: %+v", ev)
		}
		r.write("bin", "a\x00b")
		if ev := r.judge(`{"max_diff_lines":100}`); ev.Passed() || ev.Violations[0].Rule != RuleUnmeasurable {
			t.Errorf("binary: %+v", ev)
		}
		r.remove("bin")
		r.write(".gitattributes", "src/a.go -diff\n")
		r.write("src/a.go", "x\n")
		if ev := r.judge(`{"max_diff_lines":100}`); ev.Passed() {
			t.Errorf("-diff: %+v", ev)
		}
	})
}

func TestBranchAndCommits(t *testing.T) {
	shapes(t, func(t *testing.T, r *repo) {
		r.git("switch", "-q", "-c", "feature")
		r.write("on-branch", "1\n")
		r.commit("b")
		tip := r.git("rev-parse", "HEAD")
		r.git("switch", "-q", "-c", "other", r.base)
		r.git("tag", "feature", r.base)
		r.git("update-ref", "refs/heads/-x", tip)
		for _, target := range []Target{{Branch: "feature"}, {Branch: "-x"}, {Commits: []string{tip}}} {
			c, err := r.inspect(target)
			if err != nil || c.Files["on-branch"] == nil {
				t.Errorf("%+v: %+v %v", target, c, err)
			}
		}
		for reason, target := range map[string]Target{
			ReasonBranchMissing: {Branch: "nope"},
			ReasonCommitMissing: {Commits: []string{strings.Repeat("1", 40)}},
		} {
			var u *Unavailable
			if _, err := r.inspect(target); !errors.As(err, &u) || u.Reason != reason {
				t.Errorf("%s: %v", reason, err)
			}
		}
		r.base = strings.Repeat("1", 40)
		var u *Unavailable
		if _, err := r.inspect(Target{}); !errors.As(err, &u) || u.Reason != ReasonBaseMissing {
			t.Errorf("base: %v", err)
		}
	})
}

func TestInspectionErrors(t *testing.T) {
	r := &repo{t: t, dir: t.TempDir()}
	r.git("init", "-q")
	r.commit("base")
	r.base = r.git("rev-parse", "HEAD")
	_, root, err := Base(context.Background(), runner(r.dir))
	if err != nil {
		t.Fatal(err)
	}
	target := Target{Base: r.base, Root: root}
	ctx := context.Background()

	var full Output
	capture := func(ctx context.Context, script string) (Output, error) {
		out, err := runner(r.dir)(ctx, script)
		full = out
		return out, err
	}
	r.write("n", "1\n")
	if _, err := Inspect(ctx, capture, target); err != nil {
		t.Fatal(err)
	}
	for i := range len(full.Stdout) {
		if _, err := parse(full.Stdout[:i]); err == nil {
			t.Fatalf("accepted output truncated to %d bytes", i)
		}
	}
	for name, run := range map[string]Runner{
		"exit":      func(context.Context, string) (Output, error) { return Output{ExitCode: 1}, nil },
		"transport": func(context.Context, string) (Output, error) { return Output{}, errors.New("lost") },
		"empty":     func(context.Context, string) (Output, error) { return Output{}, nil },
	} {
		if _, err := Inspect(ctx, run, target); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	// Too many changes: only the header comes back.
	for i := range 20000 {
		r.write("many/"+strings.Repeat("x", 100)+strconv.Itoa(i), "")
	}
	var u *Unavailable
	if _, err := Inspect(ctx, capture, target); !errors.As(err, &u) || u.Reason != ReasonDiffTooLarge || len(full.Stdout) > 100 {
		t.Fatalf("too large: %v (%d bytes)", err, len(full.Stdout))
	}
}
