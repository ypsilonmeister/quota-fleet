package adapter

import (
	"os/exec"
	"testing"
)

func TestShellQuote(t *testing.T) {
	cases := []string{
		"",
		"simple",
		"agy-gemini",
		"with spaces and $VARS",
		"it's quoted 'here'",
		"line1\nline2; rm -rf /",
		"`whoami` && $(id)",
	}
	for _, in := range cases {
		quoted := ShellQuote(in)
		cmd := exec.Command("sh", "-c", "printf '%s' "+quoted)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("sh(%s) failed: %v", quoted, err)
		}
		if string(out) != in {
			t.Errorf("ShellQuote(%q) -> %s -> %q, want %q", in, quoted, string(out), in)
		}
	}
}
