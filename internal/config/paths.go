package config

import (
	"path"
	"strings"
)

// NormalizeRemotePath cleans a worker path for comparison.
func NormalizeRemotePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, `\`, `/`)
	if p == "~" {
		return "~"
	}
	if strings.HasPrefix(p, "~/") {
		cleaned := path.Clean("/" + p[2:])
		if cleaned == "/" {
			return "~"
		}
		return "~" + cleaned
	}
	if len(p) >= 2 && isASCIILetter(p[0]) && p[1] == ':' {
		drive := strings.ToLower(p[:2])
		rest := p[2:]
		if rest == "" || rest == "/" {
			return drive + "/"
		}
		cleaned := path.Clean("/" + rest)
		return drive + strings.ToLower(cleaned)
	}
	if strings.HasPrefix(p, "//") {
		rest := strings.TrimLeft(p, "/")
		if rest == "" {
			return "//"
		}
		cleaned := path.Clean("/" + rest)
		return "/" + strings.ToLower(cleaned)
	}
	return path.Clean(p)
}

// PathDenied reports whether target is, or is below, one of denyPaths.
func PathDenied(target string, denyPaths []string) bool {
	nt := NormalizeRemotePath(target)
	if nt == "" {
		return false
	}
	for _, dp := range denyPaths {
		nd := NormalizeRemotePath(dp)
		if nd == "" {
			continue
		}
		if nt == nd {
			return true
		}
		if strings.HasSuffix(nd, "/") {
			if strings.HasPrefix(nt, nd) {
				return true
			}
			continue
		}
		if strings.HasPrefix(nt, nd+"/") {
			return true
		}
	}
	return false
}
