package adapter

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRealSweepCost is V-SAMP: the cost of one sweep over the real /proc of this host with
// a few nonce-carrying processes that are not the CLI (tool descendants). QF_REAL_SAMP=1 only.
func TestRealSweepCost(t *testing.T) {
	if os.Getenv("QF_REAL_SAMP") != "1" {
		t.Skip("set QF_REAL_SAMP=1")
	}
	d := AgentDriver{Name: "agy", Launch: "agy --print", SessionCapture: sessionCaptureAgy}
	dir := t.TempDir()
	lines := []string{
		"set -u", qfStartTimeFunc,
		"qf_t0=$(qf_stt $$)", "qf_rs=$$", "qf_me=0", "qf_proc=/proc",
		"qf_skip=", "qf_cd=$HOME/.gemini/antigravity-cli/conversations", "qf_nonce=abc", "qf_cmd=agy", "qf_dir=" + shellQuote(dir),
	}
	lines = append(lines, samplerFunctions(d)...)
	// Five candidates that carry the nonce but are not the CLI, started after run.sh.
	lines = append(lines,
		"for i in 1 2 3 4 5; do QF_LAUNCH_NONCE=abc sleep 20 & done",
		"sleep 0.2",
		"for n in 1 2 3 4 5 6; do s=$(date +%s%N); qf_sweep; e=$(date +%s%N); echo \"sweep $n: $(( (e - s) / 1000000 )) ms found=${qf_found:-none}\"; done",
		"kill $(jobs -p) 2>/dev/null; exit 0")
	out, err := exec.Command("sh", "-c", strings.Join(lines, "\n")).CombinedOutput()
	t.Logf("procs in /proc: %d\n%s", countProcs(), out)
	if err != nil {
		t.Fatal(err)
	}
	_ = filepath.Join
	_ = time.Now
}

func countProcs() int {
	n := 0
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		if e.Name()[0] >= '0' && e.Name()[0] <= '9' {
			n++
		}
	}
	return n
}
