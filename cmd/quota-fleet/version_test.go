package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCLIVersion(t *testing.T) {
	for _, arg := range []string{"version", "--version"} {
		var out, errBuf bytes.Buffer
		if code := run([]string{arg}, &out, &errBuf); code != 0 {
			t.Fatalf("%s exit=%d stderr=%q", arg, code, errBuf.String())
		}
		// Tests are built without -X main.version, so this is the unstamped default.
		if got, want := out.String(), "quota-fleet dev\n"; got != want {
			t.Errorf("%s stdout=%q, want %q", arg, got, want)
		}
		if errBuf.Len() != 0 {
			t.Errorf("%s stderr=%q, want empty", arg, errBuf.String())
		}
	}

	var out, errBuf bytes.Buffer
	if code := run([]string{"help"}, &out, &errBuf); code != 0 {
		t.Fatalf("help exit=%d stderr=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "quota-fleet version") {
		t.Errorf("help does not list the version command: %q", out.String())
	}
}
