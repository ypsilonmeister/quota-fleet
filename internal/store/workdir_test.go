package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

func TestValidateWorkdir(t *testing.T) {
	cases := []struct {
		name    string
		os      WorkdirOS
		workdir string
		ok      bool
		errHas  string
	}{
		// Empty keeps the default (<workdir_root>/job-<id>).
		{"empty linux", WorkdirOSLinux, "", true, ""},
		{"blank windows", WorkdirOSWindows, "  \t", true, ""},
		{"empty unknown", WorkdirOSUnknown, "", true, ""},

		// Linux accepts.
		{"linux absolute", WorkdirOSLinux, "/home/worker/agent-work/job-1", true, ""},
		{"linux root", WorkdirOSLinux, "/", true, ""},
		{"linux trailing slash", WorkdirOSLinux, "/home/worker/agent-work/x/", true, ""},
		{"linux surrounding spaces", WorkdirOSLinux, "  /srv/work  ", true, ""},
		{"linux dot-dot inside name", WorkdirOSLinux, "/srv/..work/a..b", true, ""},
		{"linux tilde inside", WorkdirOSLinux, "/srv/work~1", true, ""},
		// Linux rejects.
		{"linux tilde", WorkdirOSLinux, "~", false, `"~" is not expanded`},
		{"linux tilde slash", WorkdirOSLinux, "~/", false, `"~" is not expanded`},
		{"linux tilde path (issue 34)", WorkdirOSLinux, "~/agent-work/issue-34", false, `"~" is not expanded`},
		{"linux tilde user", WorkdirOSLinux, "~worker/agent-work", false, `"~" is not expanded`},
		{"linux relative", WorkdirOSLinux, "agent-work/x", false, `start with "/"`},
		{"linux dot relative", WorkdirOSLinux, "./x", false, `start with "/"`},
		{"linux dot-dot relative", WorkdirOSLinux, "../x", false, `".." segments`},
		{"linux dot-dot segment", WorkdirOSLinux, "/home/worker/agent-work/../x", false, `".." segments`},
		{"linux trailing dot-dot", WorkdirOSLinux, "/home/worker/..", false, `".." segments`},
		{"linux double slash", WorkdirOSLinux, "//server/share", false, `leading "//"`},
		{"linux backslash in name (review r1)", WorkdirOSLinux, `/srv/projects/team\archive`, true, ""},
		{"linux backslash dot-dot", WorkdirOSLinux, `/srv/a\..\etc`, false, `".." segments`},
		{"linux windows drive", WorkdirOSLinux, `C:\work`, false, `start with "/"`},
		{"linux env var", WorkdirOSLinux, "$HOME/work", false, `start with "/"`},
		{"linux newline", WorkdirOSLinux, "/srv/a\nb", false, "control characters"},
		{"linux nul", WorkdirOSLinux, "/srv/a\x00b", false, "control characters"},

		// Windows accepts.
		{"windows backslash", WorkdirOSWindows, `C:\Users\worker\agent-work\job-1`, true, ""},
		{"windows forward slash", WorkdirOSWindows, "C:/Users/worker/agent-work", true, ""},
		{"windows lower drive", WorkdirOSWindows, `d:\work`, true, ""},
		{"windows drive root", WorkdirOSWindows, `C:\`, true, ""},
		{"windows short name", WorkdirOSWindows, `C:\PROGRA~1\work`, true, ""},
		// Windows rejects.
		{"windows drive relative", WorkdirOSWindows, `C:work`, false, "drive-relative"},
		{"windows bare drive", WorkdirOSWindows, `C:`, false, "drive-relative"},
		{"windows root relative backslash", WorkdirOSWindows, `\work`, false, "root-relative"},
		{"windows root relative slash", WorkdirOSWindows, `/home/worker`, false, "root-relative"},
		{"windows relative", WorkdirOSWindows, `work\x`, false, "drive letter"},
		{"windows tilde", WorkdirOSWindows, `~\agent-work`, false, `"~" is not expanded`},
		{"windows tilde slash", WorkdirOSWindows, "~/agent-work", false, `"~" is not expanded`},
		{"windows unc", WorkdirOSWindows, `\\server\share\work`, false, "UNC"},
		{"windows unc forward", WorkdirOSWindows, "//server/share/work", false, "UNC"},
		{"windows device", WorkdirOSWindows, `\\?\C:\work`, false, "UNC"},
		{"windows device dot", WorkdirOSWindows, `\\.\C:\work`, false, "UNC"},
		{"windows dot-dot", WorkdirOSWindows, `C:\work\..\other`, false, `".." segments`},
		{"windows dot-dot slash", WorkdirOSWindows, "C:/work/../other", false, `".." segments`},
		{"windows stream", WorkdirOSWindows, `C:\work:stream`, false, "not allowed after the drive"},
		{"windows wildcard", WorkdirOSWindows, `C:\work\*`, false, "not allowed after the drive"},
		{"windows non-letter drive", WorkdirOSWindows, `1:\work`, false, "drive letter"},

		// Unknown host: either absolute form, nothing else.
		{"unknown posix", WorkdirOSUnknown, "/srv/work", true, ""},
		{"unknown windows", WorkdirOSUnknown, `C:\work`, true, ""},
		{"unknown posix backslash in name", WorkdirOSUnknown, `/srv/projects/team\archive`, true, ""},
		{"unknown tilde", WorkdirOSUnknown, "~/work", false, `"~" is not expanded`},
		{"unknown relative", WorkdirOSUnknown, "work", false, "C:\\work"},
		{"unknown drive relative", WorkdirOSUnknown, "C:work", false, `start with "/"`},
		{"unknown unc", WorkdirOSUnknown, `\\server\share`, false, ""},
		{"unknown dot-dot", WorkdirOSUnknown, "/srv/../etc", false, `".." segments`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWorkdir(tc.os, tc.workdir)
			if tc.ok {
				if err != nil {
					t.Fatalf("ValidateWorkdir(%q, %q) = %v, want nil", tc.os, tc.workdir, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateWorkdir(%q, %q) = nil, want error", tc.os, tc.workdir)
			}
			if !errors.Is(err, ErrInvalidInput) {
				t.Errorf("error %v does not wrap ErrInvalidInput", err)
			}
			if !strings.Contains(err.Error(), tc.errHas) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.errHas)
			}
		})
	}
}

// The server never expands "~" with its own HOME: the error is the same whatever HOME is.
func TestValidateWorkdirIgnoresServerHome(t *testing.T) {
	t.Setenv("HOME", "/home/worker")
	if err := ValidateWorkdir(WorkdirOSLinux, "~/agent-work/x"); err == nil {
		t.Fatal("~/ workdir accepted with HOME set")
	}
}

func TestWorkdirOSForHost(t *testing.T) {
	cfg := &config.Config{Hosts: map[string]config.HostConfig{
		"lin":     {OS: "linux"},
		"default": {},
		"win":     {OS: "windows"},
		"WIN2":    {OS: "Windows"},
	}}
	cases := []struct {
		cfg  *config.Config
		host string
		want WorkdirOS
	}{
		{cfg, "lin", WorkdirOSLinux},
		{cfg, "default", WorkdirOSLinux},
		{cfg, "win", WorkdirOSWindows},
		{cfg, " win ", WorkdirOSWindows},
		{cfg, "WIN2", WorkdirOSWindows},
		{cfg, "missing", WorkdirOSUnknown},
		{cfg, "", WorkdirOSUnknown},
		{nil, "lin", WorkdirOSUnknown},
	}
	for _, tc := range cases {
		if got := WorkdirOSForHost(tc.cfg, tc.host); got != tc.want {
			t.Errorf("WorkdirOSForHost(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}
