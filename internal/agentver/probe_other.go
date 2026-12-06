//go:build !unix

package agentver

import (
	"io/fs"
	"os/exec"
)

func fileOwnerUID(_ fs.FileInfo) (int, bool) {
	return -1, false
}

func configureVerifiedProbeCmd(_ *exec.Cmd) {}
