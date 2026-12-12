package adapter

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	smpNonce = "0123456789abcdef0123456789abcdef"
	smpT0    = 1000
	smpRS    = 4000 // pid of the (fake) run.sh
	smpMe    = 4001 // pid of the sampler itself
	smpUUID1 = "aaaaaaaa-1111-2222-3333-444444444444"
	smpUUID2 = "bbbbbbbb-1111-2222-3333-444444444444"
)

// fakeProc is a /proc tree under a temporary directory.
type fakeProc struct {
	t    *testing.T
	root string
	conv string // conversation directory (physical path)
	dir  string // attempt directory
	bin  string // directory of PATH shims
}

func newFakeProc(t *testing.T) *fakeProc {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeProc{t: t, root: filepath.Join(tmp, "proc"), conv: filepath.Join(tmp, "conv"), dir: filepath.Join(tmp, "attempt"), bin: filepath.Join(tmp, "bin")}
	for _, d := range []string{f.root, f.conv, f.dir, f.bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.setProc(smpRS, procSpec{comm: "sh", start: smpT0, argv: []string{"sh", "run.sh"}, nonce: smpNonce})
	return f
}

type procSpec struct {
	comm   string
	start  int
	argv   []string
	nonce  string   // "" = no QF_LAUNCH_NONCE
	dbs    []string // conversation files held open (file names)
	rawEnv string   // overrides the generated environ
}

func (f *fakeProc) statLine(pid int, comm string, start int) string {
	rest := make([]string, 30)
	for i := range rest {
		rest[i] = "0"
	}
	rest[0] = "S"
	rest[19] = fmt.Sprint(start)
	return fmt.Sprintf("%d (%s) %s\n", pid, comm, strings.Join(rest, " "))
}

func (f *fakeProc) setProc(pid int, s procSpec) {
	f.t.Helper()
	d := filepath.Join(f.root, fmt.Sprint(pid))
	_ = os.RemoveAll(d)
	if err := os.MkdirAll(filepath.Join(d, "fd"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	env := "HOME=/x\x00"
	if s.nonce != "" {
		env += "QF_LAUNCH_NONCE=" + s.nonce + "\x00"
	}
	if s.rawEnv != "" {
		env = s.rawEnv
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	write("stat", f.statLine(pid, s.comm, s.start))
	write("environ", env)
	write("cmdline", strings.Join(s.argv, "\x00")+"\x00")
	for i, db := range s.dbs {
		target := filepath.Join(f.conv, db)
		if err := os.WriteFile(target, nil, 0o644); err != nil {
			f.t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(d, "fd", fmt.Sprint(3+i))); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fakeProc) cand() string {
	b, err := os.ReadFile(filepath.Join(f.dir, sessionCandFileName))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// sampler starts the sampler of driver in a plain sh and returns a wait function.
func (f *fakeProc) sampler(driver AgentDriver, max int, extra ...string) (wait func() time.Duration) {
	f.t.Helper()
	lines := []string{
		"set -u",
		"PATH=" + shellQuote(f.bin) + ":$PATH",
		fmt.Sprintf("qf_t0=%d", smpT0),
		fmt.Sprintf("qf_rs=%d", smpRS),
		fmt.Sprintf("qf_me=%d", smpMe),
		"qf_proc=" + shellQuote(f.root),
		"qf_nonce=" + shellQuote(smpNonce),
		"qf_cmd=" + shellQuote(filepath.Base(driver.ResolveBaseCommand())),
		"qf_dir=" + shellQuote(f.dir),
		"qf_log=" + shellQuote(filepath.Join(f.dir, "agent.log")),
		"qf_startf=" + shellQuote(filepath.Join(f.dir, "agent.start")),
		"qf_cand=" + shellQuote(filepath.Join(f.dir, sessionCandFileName)),
		"qf_cand_tmp=" + shellQuote(filepath.Join(f.dir, sessionCandTmpFileName)),
		fmt.Sprintf("qf_max=%d", max),
		"HOME=" + shellQuote(filepath.Dir(f.conv)),
	}
	lines = append(lines, extra...)
	lines = append(lines, samplerFunctions(driver)...)
	lines = append(lines, "qf_sampler")
	cmd := exec.Command("sh", "-c", strings.Join(lines, "\n"))
	start := time.Now()
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	f.t.Cleanup(func() { _ = cmd.Process.Kill() })
	return func() time.Duration {
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			f.t.Fatal("sampler did not stop")
		}
		return time.Since(start)
	}
}

func agyDriver(t *testing.T, f *fakeProc) AgentDriver {
	t.Helper()
	d := AgentDriver{Name: "agy", Launch: "agy --print", SessionCapture: sessionCaptureAgy, SessionLogGlob: f.conv + "/*.db"}
	return d
}

func agyProc(db ...string) procSpec {
	return procSpec{comm: "agy", start: smpT0 + 5, argv: []string{"/home/u/.local/bin/agy", "--print"}, nonce: smpNonce, dbs: db}
}

// T-A-5(a)(a')(b)(c)(g)(e): which process's database is taken.
func TestSamplerAgyObservation(t *testing.T) {
	db1, wal := smpUUID1+".db", smpUUID1+".db-wal"
	cases := []struct {
		name string
		spec procSpec
		want string // cand content after the claim, "" = none
	}{
		{"agy by argv[0]", agyProc(db1), smpNonce + " " + smpUUID1},
		{"node runner with agy as argv[1]", procSpec{comm: "node", start: smpT0 + 5, argv: []string{"node", "/opt/bin/agy"}, nonce: smpNonce, dbs: []string{db1}}, smpNonce + " " + smpUUID1},
		{"no nonce", procSpec{comm: "agy", start: smpT0 + 5, argv: []string{"agy"}, dbs: []string{db1}}, ""},
		{"nonce but not the CLI (tool descendant)", procSpec{comm: "bash", start: smpT0 + 5, argv: []string{"bash", "-c", "sleep 12"}, nonce: smpNonce, dbs: []string{db1}}, ""},
		{"started before run.sh", procSpec{comm: "agy", start: smpT0 - 1, argv: []string{"agy"}, nonce: smpNonce, dbs: []string{db1}}, ""},
		{"started in the same tick as run.sh", procSpec{comm: "agy", start: smpT0, argv: []string{"agy"}, nonce: smpNonce, dbs: []string{db1}}, smpNonce + " " + smpUUID1},
		{"only -wal", agyProc(wal), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeProc(t)
			f.setProc(5000, tc.spec)
			wait := f.sampler(agyDriver(t, f), 2)
			wait()
			if got := f.cand(); got != tc.want {
				t.Fatalf("cand = %q, want %q", got, tc.want)
			}
		})
	}
}

// T-A-5(f): the first sweep that sees a conversation decides.
func TestSamplerAgyFirstSweepRule(t *testing.T) {
	t.Run("two at once", func(t *testing.T) {
		f := newFakeProc(t)
		f.setProc(5000, agyProc(smpUUID1+".db", smpUUID2+".db"))
		f.sampler(agyDriver(t, f), 3)()
		if got, want := f.cand(), smpNonce+" -"; got != want {
			t.Fatalf("cand = %q, want %q", got, want)
		}
	})
	t.Run("sub-agent conversation later", func(t *testing.T) {
		f := newFakeProc(t)
		f.setProc(5000, agyProc())
		wait := f.sampler(agyDriver(t, f), 5)
		time.Sleep(1200 * time.Millisecond)
		f.setProc(5000, agyProc(smpUUID1+".db"))
		wait()
		if got, want := f.cand(), smpNonce+" "+smpUUID1; got != want {
			t.Fatalf("cand = %q, want %q", got, want)
		}
		// Later conversations change nothing: the sampler is gone.
		f.setProc(5000, agyProc(smpUUID1+".db", smpUUID2+".db"))
		time.Sleep(700 * time.Millisecond)
		if got, want := f.cand(), smpNonce+" "+smpUUID1; got != want {
			t.Fatalf("cand changed to %q", got)
		}
	})
}

// T-A-5(d): an observation whose start time changed while the fds were read is dropped.
func TestSamplerAgyDropsReusedPID(t *testing.T) {
	f := newFakeProc(t)
	f.setProc(5000, agyProc(smpUUID1+".db"))
	counter := filepath.Join(f.bin, "ls-count")
	stat := filepath.Join(f.root, "5000", "stat")
	shim := fmt.Sprintf(`#!/bin/sh
echo x >> %s
if [ "$(wc -l < %s)" -eq 1 ]; then printf '%%s' %s > %s; fi
exec /bin/ls "$@"
`, shellQuote(counter), shellQuote(counter), shellQuote(f.statLine(5000, "agy", smpT0+9)), shellQuote(stat))
	if err := os.WriteFile(filepath.Join(f.bin, "ls"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	f.sampler(agyDriver(t, f), 5)()
	b, _ := os.ReadFile(counter)
	if n := strings.Count(string(b), "x"); n < 2 {
		t.Fatalf("the first observation was kept (%d fd listings)", n)
	}
	if got, want := f.cand(), smpNonce+" "+smpUUID1; got != want {
		t.Fatalf("cand = %q, want %q", got, want)
	}
}

// T-A-5(h)(i)(j): the sampler never outlives its run.sh and its observation window.
func TestSamplerEndsWithItsRunScript(t *testing.T) {
	t.Run("parent gone", func(t *testing.T) {
		f := newFakeProc(t)
		f.setProc(5000, agyProc())
		if err := os.RemoveAll(filepath.Join(f.root, fmt.Sprint(smpRS))); err != nil {
			t.Fatal(err)
		}
		f.setProc(5000, agyProc(smpUUID1+".db"))
		if d := f.sampler(agyDriver(t, f), 60)(); d > 3*time.Second {
			t.Fatalf("took %v", d)
		}
		if f.cand() != "" {
			t.Fatal("wrote a candidate without its parent")
		}
	})
	t.Run("parent pid reused", func(t *testing.T) {
		f := newFakeProc(t)
		f.setProc(smpRS, procSpec{comm: "sh", start: smpT0 + 77, argv: []string{"sh"}, nonce: smpNonce})
		f.setProc(5000, agyProc(smpUUID1+".db"))
		if d := f.sampler(agyDriver(t, f), 60)(); d > 3*time.Second {
			t.Fatalf("took %v", d)
		}
		if f.cand() != "" {
			t.Fatal("wrote a candidate for a reused parent pid")
		}
	})
	t.Run("agent.exit", func(t *testing.T) {
		f := newFakeProc(t)
		f.setProc(5000, agyProc(smpUUID1+".db"))
		_ = os.WriteFile(filepath.Join(f.dir, "agent.exit"), []byte("0\n"), 0o644)
		if d := f.sampler(agyDriver(t, f), 60)(); d > 3*time.Second {
			t.Fatalf("took %v", d)
		}
		if f.cand() != "" {
			t.Fatal("wrote a candidate after agent.exit")
		}
	})
	t.Run("time limit", func(t *testing.T) {
		f := newFakeProc(t)
		d := f.sampler(agyDriver(t, f), 2)()
		if d < time.Second || d > 6*time.Second { // whole-second clock: 1.x s is a 2 s limit
			t.Fatalf("stopped after %v, want about 2s", d)
		}
	})
}

// T-A-5(k)(l): a process judged not ours is remembered, until its comm changes by an exec.
func TestSamplerExclusionCache(t *testing.T) {
	notYet := procSpec{comm: "sh", start: smpT0 + 5, argv: []string{"sh", "-c", "exec agy"}, nonce: smpNonce}
	t.Run("same comm is not judged again", func(t *testing.T) {
		f := newFakeProc(t)
		spec := agyProc(smpUUID1 + ".db")
		spec.comm, spec.nonce = "sh", ""
		f.setProc(5000, spec)
		wait := f.sampler(agyDriver(t, f), 3)
		time.Sleep(900 * time.Millisecond)
		spec.nonce = smpNonce
		f.setProc(5000, spec)
		wait()
		if f.cand() != "" {
			t.Fatal("re-judged a remembered process")
		}
	})
	t.Run("exec changes comm", func(t *testing.T) {
		f := newFakeProc(t)
		f.setProc(5000, notYet)
		wait := f.sampler(agyDriver(t, f), 6)
		time.Sleep(900 * time.Millisecond)
		f.setProc(5000, agyProc(smpUUID1+".db")) // same pid and start time, comm agy now
		wait()
		if got, want := f.cand(), smpNonce+" "+smpUUID1; got != want {
			t.Fatalf("cand = %q, want %q", got, want)
		}
	})
}

// T-A-5(m)(n): run.sh and the sampler are never candidates; odd comms are parsed.
func TestSamplerSkipsItselfAndParsesComm(t *testing.T) {
	t.Run("self and parent", func(t *testing.T) {
		f := newFakeProc(t)
		self := agyProc(smpUUID1 + ".db")
		self.start = smpT0
		f.setProc(smpMe, self)
		f.setProc(smpRS, procSpec{comm: "agy", start: smpT0, argv: []string{"agy"}, nonce: smpNonce, dbs: []string{smpUUID2 + ".db"}})
		f.sampler(agyDriver(t, f), 2)()
		if f.cand() != "" {
			t.Fatalf("took run.sh or the sampler: %q", f.cand())
		}
	})
	t.Run("comm with a space and a parenthesis", func(t *testing.T) {
		f := newFakeProc(t)
		f.setProc(smpRS, procSpec{comm: "a b) (c", start: smpT0, argv: []string{"sh"}, nonce: smpNonce})
		f.setProc(5000, procSpec{comm: "x y) (z", start: smpT0 + 5, argv: []string{"agy"}, nonce: smpNonce, dbs: []string{smpUUID1 + ".db"}})
		f.sampler(agyDriver(t, f), 3)()
		if got, want := f.cand(), smpNonce+" "+smpUUID1; got != want {
			t.Fatalf("cand = %q, want %q", got, want)
		}
	})
}

// T-A-14: codex and claude are observed from their own files while they run.
func TestSamplerCodexAndClaude(t *testing.T) {
	t.Run("codex session id header", func(t *testing.T) {
		f := newFakeProc(t)
		d := AgentDriver{Name: "codex", Launch: "codex exec", SessionCapture: sessionCaptureCodex}
		wait := f.sampler(d, 5)
		time.Sleep(700 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(f.dir, "agent.log"), []byte("banner\nsession id: "+smpUUID1+"\n"), 0o644)
		wait()
		if got, want := f.cand(), smpNonce+" "+smpUUID1; got != want {
			t.Fatalf("cand = %q, want %q", got, want)
		}
	})
	claude := func(t *testing.T, ids ...string) (*fakeProc, func() time.Duration) {
		f := newFakeProc(t)
		cfg := filepath.Join(filepath.Dir(f.conv), "claude")
		if err := os.MkdirAll(filepath.Join(cfg, "projects", "p"), 0o755); err != nil {
			t.Fatal(err)
		}
		start := filepath.Join(f.dir, "agent.start")
		_ = os.WriteFile(start, nil, 0o644)
		_ = os.Chtimes(start, time.Now().Add(-10*time.Second), time.Now().Add(-10*time.Second))
		cwd := filepath.Dir(f.conv)
		for _, id := range ids {
			body := fmt.Sprintf(`{"sessionId":"%s","cwd":"%s"}`+"\n", id, cwd)
			if err := os.WriteFile(filepath.Join(cfg, "projects", "p", id+".jsonl"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		d := AgentDriver{Name: "claude", Launch: "claude -p", SessionCapture: sessionCaptureClaude, SessionLogGlob: cfg + "/projects/*/*.jsonl"}
		return f, f.sampler(d, 4, "qf_cwd_l="+shellQuote(cwd), "qf_cwd_p="+shellQuote(cwd))
	}
	t.Run("claude one transcript", func(t *testing.T) {
		f, wait := claude(t, smpUUID1)
		wait()
		if got, want := f.cand(), smpNonce+" "+smpUUID1; got != want {
			t.Fatalf("cand = %q, want %q", got, want)
		}
	})
	t.Run("claude two transcripts", func(t *testing.T) {
		f, wait := claude(t, smpUUID1, smpUUID2)
		wait()
		if got, want := f.cand(), smpNonce+" -"; got != want {
			t.Fatalf("cand = %q, want %q", got, want)
		}
	})
}
