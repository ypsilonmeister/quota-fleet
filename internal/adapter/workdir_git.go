package adapter

import (
	"context"
	"regexp"
	"strings"
)

// Problems of VerifyWorkdirGit.
const (
	WorkdirGitStateInvalid = "git_state_invalid"
	WorkdirDirty           = "workdir_dirty"
)

var workdirHeadRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// VerifyWorkdirGit returns the HEAD of a checkout that has no uncommitted changes. problem
// is "" on success; err means the worker could not be asked.
func VerifyWorkdirGit(ctx context.Context, fa FileAccess) (head, problem, message string, err error) {
	res, err := fa.RunCommand(ctx, "git rev-parse --verify HEAD")
	if err != nil {
		return "", "", "", err
	}
	head = strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 || !workdirHeadRe.MatchString(head) {
		return "", WorkdirGitStateInvalid, "git rev-parse --verify HEAD did not return a commit SHA", nil
	}
	// .qf-chain (chain files) and .fleet (the runtime's per-job files) are written into
	// every workdir by the fleet itself.
	res, err = fa.RunCommand(ctx, "git status --porcelain -- ':(exclude).qf-chain' ':(exclude).fleet'")
	if err != nil {
		return "", "", "", err
	}
	if res.ExitCode != 0 {
		return "", WorkdirGitStateInvalid, "git status failed in the workdir", nil
	}
	if strings.TrimSpace(res.Stdout) != "" {
		return "", WorkdirDirty, "the workdir has uncommitted changes outside .qf-chain and .fleet", nil
	}
	return head, "", "", nil
}
