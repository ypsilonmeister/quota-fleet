package store

import (
	"fmt"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
)

// WorkdirOS is the path convention a job workdir is checked against (Issue #34).
type WorkdirOS string

const (
	// WorkdirOSUnknown is used when the job's host is not in fleet.yaml (or no config is
	// loaded). A workdir is accepted if it is absolute under either convention below.
	WorkdirOSUnknown WorkdirOS = ""
	// WorkdirOSLinux is a POSIX host (hosts.<name>.os is "linux" or empty).
	WorkdirOSLinux WorkdirOS = "linux"
	// WorkdirOSWindows is a Windows host (hosts.<name>.os is "windows").
	WorkdirOSWindows WorkdirOS = "windows"
)

// WorkdirOSForHost returns the path convention of host in cfg, or WorkdirOSUnknown when
// cfg is nil or the host is not configured.
func WorkdirOSForHost(cfg *config.Config, host string) WorkdirOS {
	if cfg == nil {
		return WorkdirOSUnknown
	}
	hc, ok := cfg.Hosts[strings.TrimSpace(host)]
	if !ok {
		return WorkdirOSUnknown
	}
	if strings.EqualFold(strings.TrimSpace(hc.OS), "windows") {
		return WorkdirOSWindows
	}
	return WorkdirOSLinux
}

// ValidateWorkdir checks a user-supplied job workdir before it is registered (Issue #34).
// An empty (or whitespace-only) workdir is valid: the adapter then uses
// <workdir_root>/job-<id>. A non-empty workdir must be an absolute path in the host's own
// convention, because the sandbox_flag policy compares it textually with workdir_root and
// the server cannot know the worker's home directory:
//
//   - Linux: starts with a single "/". "~", "~/...", "~user", relative paths, Windows
//     drive paths and "//..." are rejected. A backslash is an ordinary name character on
//     Linux and is accepted; the sandbox policy never relaxes such a workdir
//     (adapter.SandboxDecision).
//   - Windows: a drive letter, ":" and "\" or "/" (C:\work). Drive-relative (C:work),
//     root-relative (\work), "~", relative, UNC (\\server\share) and device (\\?\, \\.\)
//     paths are rejected, as are ":" after the drive and the characters <>"|?*.
//   - Unknown host: accepted if valid for Linux or for Windows.
//
// Under every convention ".." segments (split on "/" and "\") and control characters are
// rejected. Errors wrap ErrInvalidInput.
//
// Only new registrations are checked: callers skip this when the request_id already
// names a job, hold or chain run, so a resend of an older request keeps its documented
// idempotent result (docs/02, docs/22).
func ValidateWorkdir(osKind WorkdirOS, workdir string) error {
	wd := strings.TrimSpace(workdir)
	if wd == "" {
		return nil
	}
	var err error
	switch osKind {
	case WorkdirOSLinux:
		err = checkPOSIXWorkdir(wd)
	case WorkdirOSWindows:
		err = checkWindowsWorkdir(wd)
	default:
		if err = checkPOSIXWorkdir(wd); err != nil && checkWindowsWorkdir(wd) == nil {
			err = nil
		} else if err != nil {
			err = fmt.Errorf("%s; on a windows host use a drive path such as C:\\work", err.Error())
		}
	}
	if err != nil {
		hostDesc := "the host"
		switch osKind {
		case WorkdirOSLinux:
			hostDesc = "the linux host"
		case WorkdirOSWindows:
			hostDesc = "the windows host"
		}
		return fmt.Errorf("%w: workdir %q must be an absolute path on %s: %s (leave workdir empty to use <workdir_root>/job-<id>)", ErrInvalidInput, wd, hostDesc, err.Error())
	}
	return nil
}

func checkWorkdirCommon(wd string) error {
	for _, r := range wd {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("control characters are not allowed")
		}
	}
	if strings.HasPrefix(wd, "~") {
		return fmt.Errorf("\"~\" is not expanded by the server; write the full path")
	}
	for _, seg := range strings.FieldsFunc(wd, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return fmt.Errorf("\"..\" segments are not allowed")
		}
	}
	return nil
}

func checkPOSIXWorkdir(wd string) error {
	if err := checkWorkdirCommon(wd); err != nil {
		return err
	}
	if !strings.HasPrefix(wd, "/") {
		return fmt.Errorf("it must start with \"/\"")
	}
	if strings.HasPrefix(wd, "//") {
		return fmt.Errorf("a leading \"//\" is ambiguous; use a single \"/\"")
	}
	return nil
}

func checkWindowsWorkdir(wd string) error {
	if err := checkWorkdirCommon(wd); err != nil {
		return err
	}
	if strings.HasPrefix(wd, `\\`) || strings.HasPrefix(wd, "//") || strings.HasPrefix(wd, `\/`) || strings.HasPrefix(wd, `/\`) {
		return fmt.Errorf("UNC and device paths are not supported; use a drive path such as C:\\work")
	}
	if len(wd) < 2 || !isASCIILetterByte(wd[0]) || wd[1] != ':' {
		if strings.HasPrefix(wd, `\`) || strings.HasPrefix(wd, "/") {
			return fmt.Errorf("a root-relative path has no drive; use a drive path such as C:\\work")
		}
		return fmt.Errorf("it must start with a drive letter such as C:\\")
	}
	if len(wd) < 3 || (wd[2] != '\\' && wd[2] != '/') {
		return fmt.Errorf("a drive-relative path (C:work) depends on the current directory; use C:\\work")
	}
	if strings.ContainsAny(wd[2:], `:<>"|?*`) {
		return fmt.Errorf("the characters : < > \" | ? * are not allowed after the drive")
	}
	return nil
}

func isASCIILetterByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
