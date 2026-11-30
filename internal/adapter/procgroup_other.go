//go:build !unix

package adapter

import "os/exec"

// killProcessGroupOnCancel on platforms without Unix process groups keeps the
// exec.CommandContext default: cancellation kills only the direct child process.
func killProcessGroupOnCancel(*exec.Cmd) {}
