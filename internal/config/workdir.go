package config

import (
	"errors"
	"fmt"
	"strings"
)

// NormalizeWindowsPath standardizes Windows path separators, preserving UNC and drive roots.
func NormalizeWindowsPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, "/", `\`)
	isUNC := strings.HasPrefix(p, `\\`)
	for strings.Contains(p, `\\`) {
		if isUNC {
			p = `\\` + strings.ReplaceAll(p[2:], `\\`, `\`)
			if !strings.Contains(p[2:], `\\`) {
				break
			}
		} else {
			p = strings.ReplaceAll(p, `\\`, `\`)
		}
	}
	// Preserve drive root trailing backslash (e.g. C:\), trim trailing backslash elsewhere.
	if len(p) > 3 || (len(p) == 3 && !isASCIILetter(p[0])) {
		p = strings.TrimRight(p, `\`)
	}
	return p
}

func isASCIILetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// JoinWindowsPath joins paths on a Windows worker regardless of the server OS.
func JoinWindowsPath(base, elem string) string {
	base = NormalizeWindowsPath(base)
	elem = strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(elem), "/", `\`), `\`)
	if base == "" {
		return elem
	}
	if elem == "" {
		return base
	}
	if strings.HasSuffix(base, `\`) {
		return base + elem
	}
	return base + `\` + elem
}

// JoinRemotePath joins paths on a Linux worker without cleaning the input.
func JoinRemotePath(base, elem string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	elem = strings.TrimLeft(strings.TrimSpace(elem), "/")
	if base == "" {
		return elem
	}
	if elem == "" {
		return base
	}
	return base + "/" + elem
}

// ResolveWorkdir returns the worker path used for an explicit or generated workspace.
func ResolveWorkdir(host HostConfig, explicit string, jobID int64) (string, error) {
	if wd := strings.TrimSpace(explicit); wd != "" {
		return wd, nil
	}
	if root := strings.TrimSpace(host.WorkdirRoot); root != "" && jobID > 0 {
		if strings.EqualFold(strings.TrimSpace(host.OS), "windows") {
			return JoinWindowsPath(root, fmt.Sprintf("job-%d", jobID)), nil
		}
		return JoinRemotePath(root, fmt.Sprintf("job-%d", jobID)), nil
	}
	return "", errors.New("adapter: job workdir must not be empty")
}
