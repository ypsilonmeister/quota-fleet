package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/rough"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

const (
	roughMaxHashFileBytes  = 16 * 1024 * 1024 // 16 MiB
	roughClaudeRawTailSize = 2 * 1024 * 1024  // 2 MiB (design-review.md Finding #5)
)

// RoughBaseline holds the pre-run snapshot captured once per rough task run.
type RoughBaseline struct {
	IsGit             bool
	GitBaseHead       string
	GitPreTree        string
	DiffMode          string
	PreManifest       []rough.ManifestEntry
	ManifestTruncated bool
	CaptureError      string
}

// RoughPostRunOptions configures post-run output and diff/file capture for a rough task turn.
type RoughPostRunOptions struct {
	IsGit            bool
	GitBaseHead      string
	GitPreTree       string
	PreManifest      []rough.ManifestEntry
	MaxOutputBytes   int
	MaxDiffBytes     int
	MaxFileBytes     int
	MaxRunFilesBytes int
	MaxTrackedFiles  int
}

// RoughCapturedFile represents one file change captured after a rough task turn.
type RoughCapturedFile struct {
	Path          string
	ChangeType    string // added | modified | deleted | renamed
	SizeBytes     int64
	OldSizeBytes  int64
	SHA256        string
	IsBinary      bool
	Truncated     bool
	ContentStored bool
	Data          []byte
	Additions     int
	Deletions     int
}

// RoughPostRunResult holds captured output text, git diff/commits, and changed files for a run.
type RoughPostRunResult struct {
	OutputRaw         []byte
	IsGit             bool
	GitPostHead       string
	GitPostTree       string
	GitCommits        []store.RoughGitCommit
	DiffStat          string
	DiffMode          string
	DiffRaw           []byte
	Files             []RoughCapturedFile
	ManifestTruncated bool
	CaptureError      string
}

// RoughCaptureProvider is implemented by adapters that support Rough Task baseline and post-run capture.
type RoughCaptureProvider interface {
	CaptureRoughBaseline(ctx context.Context, job *store.Job, maxTrackedFiles int) (RoughBaseline, error)
	CaptureRoughPostRun(ctx context.Context, job *store.Job, opts RoughPostRunOptions) (RoughPostRunResult, error)
}

var _ RoughCaptureProvider = (*SSHAdapter)(nil)

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// CaptureRoughBaseline inspects job's workdir before launch and records either a
// non-destructive git tree SHA (via temporary GIT_INDEX_FILE) or a non-git file manifest.
func (a *SSHAdapter) CaptureRoughBaseline(ctx context.Context, job *store.Job, maxTrackedFiles int) (RoughBaseline, error) {
	if err := ctx.Err(); err != nil {
		return RoughBaseline{}, err
	}
	host, _, wd, err := a.resolveTarget(ctx, job)
	if err != nil {
		return RoughBaseline{}, err
	}
	if err := checkDeniedPaths(host, job, wd); err != nil {
		return RoughBaseline{}, err
	}
	if isWindowsHost(host) {
		return RoughBaseline{}, fmt.Errorf("adapter: rough task capture is only supported on linux hosts")
	}
	if maxTrackedFiles <= 0 {
		maxTrackedFiles = config.DefaultRoughMaxTrackedFiles
	}

	isGit, err := a.isGitWorkdir(ctx, host, wd)
	if err != nil {
		return RoughBaseline{}, err
	}
	if isGit {
		baseHead, _ := a.gitHeadSHA(ctx, host, wd)
		preTree, treeErr := a.gitWriteTempTree(ctx, host, wd)
		b := RoughBaseline{
			IsGit:       true,
			GitBaseHead: baseHead,
			GitPreTree:  preTree,
			DiffMode:    "tree_diff",
		}
		if treeErr != nil || preTree == "" {
			b.DiffMode = "worktree_fallback"
			if treeErr != nil {
				b.CaptureError = fmt.Sprintf("pre-run git write-tree fallback: %v", treeErr)
			}
		}
		return b, nil
	}

	manifest, truncated, err := a.walkNonGitManifest(ctx, host, wd, maxTrackedFiles)
	if err != nil {
		return RoughBaseline{}, err
	}
	return RoughBaseline{
		IsGit:             false,
		PreManifest:       manifest,
		ManifestTruncated: truncated,
	}, nil
}

// CaptureRoughPostRun reads the tail of agent.log (extracting driver-specific clean output)
// and captures either git diff/commits/numstat or non-git changed file paths & contents.
func (a *SSHAdapter) CaptureRoughPostRun(ctx context.Context, job *store.Job, opts RoughPostRunOptions) (RoughPostRunResult, error) {
	if err := ctx.Err(); err != nil {
		return RoughPostRunResult{}, err
	}
	host, launcher, wd, err := a.resolveTarget(ctx, job)
	if err != nil {
		return RoughPostRunResult{}, err
	}
	if err := checkDeniedPaths(host, job, wd); err != nil {
		return RoughPostRunResult{}, err
	}
	if isWindowsHost(host) {
		return RoughPostRunResult{}, fmt.Errorf("adapter: rough task capture is only supported on linux hosts")
	}

	maxOut := opts.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = config.DefaultRoughMaxOutputBytes
	}
	maxDiff := opts.MaxDiffBytes
	if maxDiff <= 0 {
		maxDiff = config.DefaultRoughMaxDiffBytes
	}
	maxFile := opts.MaxFileBytes
	if maxFile <= 0 {
		maxFile = config.DefaultRoughMaxFileBytes
	}
	maxRunFiles := opts.MaxRunFilesBytes
	if maxRunFiles <= 0 {
		maxRunFiles = config.DefaultRoughMaxRunFilesBytes
	}
	maxTracked := opts.MaxTrackedFiles
	if maxTracked <= 0 {
		maxTracked = config.DefaultRoughMaxTrackedFiles
	}

	var res RoughPostRunResult
	var errs []string

	// 1. Read agent.log from the tail and extract driver-specific output text.
	outText, outErr := a.captureRoughAgentOutput(ctx, host, launcher, wd, job, maxOut)
	if outErr != nil {
		errs = append(errs, fmt.Sprintf("read output: %v", outErr))
	} else {
		res.OutputRaw = []byte(outText)
	}

	// 2. Capture file changes (git vs non-git).
	isGit := opts.IsGit
	if !isGit {
		// Re-check in case the agent ran `git init` or baseline wasn't captured.
		if g, gerr := a.isGitWorkdir(ctx, host, wd); gerr == nil && g && len(opts.PreManifest) == 0 {
			isGit = true
		}
	}
	res.IsGit = isGit

	if isGit {
		a.captureRoughGitDiff(ctx, host, wd, opts, maxDiff, &res, &errs)
	} else {
		a.captureRoughNonGitFiles(ctx, host, wd, opts, maxFile, maxRunFiles, maxTracked, &res, &errs)
	}

	if len(errs) > 0 {
		res.CaptureError = strings.Join(errs, "; ")
	}
	return res, nil
}

func (a *SSHAdapter) captureRoughAgentOutput(ctx context.Context, host config.HostConfig, launcher OSLauncher, wd string, job *store.Job, maxOut int) (string, error) {
	reader, ok := launcher.(logTailer)
	if !ok {
		return "", nil
	}
	rawLimit := maxOut
	if isClaudeAgent(job.Agent) {
		rawLimit = max(maxOut, roughClaudeRawTailSize)
	}
	chunk, err := reader.readJobLog(ctx, host, wd, job, LogStreamStdout, rawLimit)
	if err != nil {
		return "", err
	}
	if !chunk.Available {
		return "", nil
	}
	return extractRoughAgentOutput(job.Agent, chunk.Content, chunk.Truncated), nil
}

// extractRoughAgentOutput converts raw tail bytes of agent.log into clean text per driver.
// When truncated is true for claude stream-json, the leading partial line is discarded before
// parsing so a cut JSON event is never emitted as raw text (design-review.md Finding #5).
func extractRoughAgentOutput(agent, raw string, truncated bool) string {
	if isClaudeAgent(agent) {
		content := raw
		if truncated {
			if _, rest, ok := strings.Cut(content, "\n"); ok {
				content = rest
			}
		}
		if report, ok := claudeFinalReport(content); ok && strings.TrimSpace(report) != "" {
			return strings.TrimSpace(report)
		}
		if rendered, ok := renderClaudeStream(raw, truncated); ok {
			return strings.TrimSpace(rendered)
		}
		return strings.TrimSpace(stripClaudeFragment(content))
	}
	if text, ok := agyJSONResponse(agent, raw); ok {
		return text
	}
	cleaned := ansiEscapeRe.ReplaceAllString(raw, "")
	return strings.TrimSpace(cleaned)
}

func (a *SSHAdapter) isGitWorkdir(ctx context.Context, host config.HostConfig, wd string) (bool, error) {
	cmd := fmt.Sprintf("git -C %s rev-parse --is-inside-work-tree 2>/dev/null", shellPath(wd))
	res, err := a.transport.Run(ctx, host, cmd)
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0 && strings.TrimSpace(res.Stdout) == "true", nil
}

func (a *SSHAdapter) gitHeadSHA(ctx context.Context, host config.HostConfig, wd string) (string, error) {
	cmd := fmt.Sprintf("git -C %s rev-parse --verify HEAD 2>/dev/null || true", shellPath(wd))
	res, err := a.transport.Run(ctx, host, cmd)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(res.Stdout), nil
}

func (a *SSHAdapter) gitWriteTempTree(ctx context.Context, host config.HostConfig, wd string) (string, error) {
	cmd := fmt.Sprintf(
		`tmp=$(mktemp) && trap 'rm -f "$tmp"' EXIT && export GIT_INDEX_FILE="$tmp" && `+
			`cd %s && if git rev-parse --verify HEAD >/dev/null 2>&1; then git read-tree HEAD; else git read-tree --empty; fi && `+
			`git add -A -- . ':!.fleet' ':!.qf-chain' && git write-tree`,
		shellPath(wd),
	)
	res, err := a.transport.Run(ctx, host, cmd)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("git write-tree exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) == 0 {
		return "", errors.New("empty git write-tree output")
	}
	return strings.TrimSpace(lines[len(lines)-1]), nil
}

func (a *SSHAdapter) captureRoughGitDiff(ctx context.Context, host config.HostConfig, wd string, opts RoughPostRunOptions, maxDiff int, res *RoughPostRunResult, errs *[]string) {
	postHead, _ := a.gitHeadSHA(ctx, host, wd)
	res.GitPostHead = postHead

	if opts.GitBaseHead != "" && postHead != "" && opts.GitBaseHead != postHead {
		logCmd := fmt.Sprintf("git -C %s log --format='%%H\t%%s' %s..%s 2>/dev/null", shellPath(wd), shellQuote(opts.GitBaseHead), shellQuote(postHead))
		if logRes, err := a.transport.Run(ctx, host, logCmd); err == nil && logRes.ExitCode == 0 {
			for _, line := range strings.Split(strings.TrimSpace(logRes.Stdout), "\n") {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}
				sha, subj, _ := strings.Cut(line, "\t")
				if sha != "" {
					res.GitCommits = append(res.GitCommits, store.RoughGitCommit{SHA: sha, Subject: subj})
				}
			}
		}
	}

	postTree, treeErr := a.gitWriteTempTree(ctx, host, wd)
	res.GitPostTree = postTree

	if opts.GitPreTree != "" && postTree != "" && treeErr == nil {
		res.DiffMode = "tree_diff"
		// 1. diff --stat
		statCmd := fmt.Sprintf("git -C %s diff --stat --no-color %s %s", shellPath(wd), shellQuote(opts.GitPreTree), shellQuote(postTree))
		if statRes, err := a.transport.Run(ctx, host, statCmd); err == nil && statRes.ExitCode == 0 {
			res.DiffStat = strings.TrimRight(statRes.Stdout, "\r\n")
		} else if err != nil {
			*errs = append(*errs, fmt.Sprintf("git diff stat: %v", err))
		}

		// 2. diff --name-status -z and --numstat -z
		nsCmd := fmt.Sprintf("git -C %s diff --name-status -z --no-color %s %s", shellPath(wd), shellQuote(opts.GitPreTree), shellQuote(postTree))
		numCmd := fmt.Sprintf("git -C %s diff --numstat -z --no-color %s %s", shellPath(wd), shellQuote(opts.GitPreTree), shellQuote(postTree))
		nsRes, nsErr := a.transport.Run(ctx, host, nsCmd)
		numRes, numErr := a.transport.Run(ctx, host, numCmd)
		if nsErr == nil && nsRes.ExitCode == 0 {
			numRaw := ""
			if numErr == nil && numRes.ExitCode == 0 {
				numRaw = numRes.Stdout
			}
			res.Files = parseGitDiffFiles(nsRes.Stdout, numRaw)
		} else if nsErr != nil {
			*errs = append(*errs, fmt.Sprintf("git diff files: %v", nsErr))
		}

		// 3. diff --patch (capped at maxDiff + 1 bytes so truncation is accurately detected without OOM)
		patchCmd := fmt.Sprintf("git -C %s diff --patch --no-color %s %s | head -c %d", shellPath(wd), shellQuote(opts.GitPreTree), shellQuote(postTree), maxDiff+1)
		if patchRes, err := a.transport.Run(ctx, host, patchCmd); err == nil {
			res.DiffRaw = []byte(patchRes.Stdout)
		} else {
			*errs = append(*errs, fmt.Sprintf("git diff patch: %v", err))
		}
		return
	}

	// Fallback mode when git write-tree was unavailable.
	res.DiffMode = "worktree_fallback"
	if treeErr != nil {
		*errs = append(*errs, fmt.Sprintf("post-run git write-tree fallback: %v", treeErr))
	}
	statCmd := fmt.Sprintf("git -C %s diff --stat --no-color HEAD -- . ':!.fleet' ':!.qf-chain' 2>/dev/null || true", shellPath(wd))
	if statRes, err := a.transport.Run(ctx, host, statCmd); err == nil {
		res.DiffStat = strings.TrimRight(statRes.Stdout, "\r\n")
	}
	patchCmd := fmt.Sprintf("git -C %s diff --patch --no-color HEAD -- . ':!.fleet' ':!.qf-chain' 2>/dev/null | head -c %d", shellPath(wd), maxDiff+1)
	if patchRes, err := a.transport.Run(ctx, host, patchCmd); err == nil {
		res.DiffRaw = []byte(patchRes.Stdout)
	}
	nsCmd := fmt.Sprintf("git -C %s diff --name-status -z --no-color HEAD -- . ':!.fleet' ':!.qf-chain' 2>/dev/null || true", shellPath(wd))
	numCmd := fmt.Sprintf("git -C %s diff --numstat -z --no-color HEAD -- . ':!.fleet' ':!.qf-chain' 2>/dev/null || true", shellPath(wd))
	if nsRes, err := a.transport.Run(ctx, host, nsCmd); err == nil {
		numRaw := ""
		if numRes, nerr := a.transport.Run(ctx, host, numCmd); nerr == nil {
			numRaw = numRes.Stdout
		}
		res.Files = parseGitDiffFiles(nsRes.Stdout, numRaw)
	}
	// Also list untracked files (excluding .fleet / .qf-chain).
	porcCmd := fmt.Sprintf("git -C %s status --porcelain --untracked-files=all 2>/dev/null || true", shellPath(wd))
	if porcRes, err := a.transport.Run(ctx, host, porcCmd); err == nil {
		seen := make(map[string]struct{}, len(res.Files))
		for _, f := range res.Files {
			seen[f.Path] = struct{}{}
		}
		for _, line := range filterPorcelainLines(porcRes.Stdout) {
			if strings.HasPrefix(line, "?? ") {
				p := strings.Trim(strings.TrimSpace(line[3:]), `"`)
				if p == "" || isRoughExcludedPath(p) {
					continue
				}
				if _, dup := seen[p]; !dup {
					seen[p] = struct{}{}
					res.Files = append(res.Files, RoughCapturedFile{Path: p, ChangeType: "added"})
				}
			}
		}
		sort.Slice(res.Files, func(i, j int) bool { return res.Files[i].Path < res.Files[j].Path })
	}
}

func parseGitDiffFiles(nameStatusZ, numstatZ string) []RoughCapturedFile {
	type stat struct {
		add, del int
		binary   bool
	}
	stats := make(map[string]stat)
	if numstatZ != "" {
		parts := strings.Split(numstatZ, "\x00")
		for i := 0; i < len(parts); i++ {
			rec := parts[i]
			if rec == "" {
				continue
			}
			fields := strings.SplitN(rec, "\t", 3)
			if len(fields) != 3 {
				continue
			}
			var st stat
			if fields[0] == "-" || fields[1] == "-" {
				st.binary = true
			} else {
				st.add, _ = strconv.Atoi(fields[0])
				st.del, _ = strconv.Atoi(fields[1])
			}
			p := fields[2]
			if p == "" && i+2 < len(parts) {
				// Rename entry: parts[i+1] is old path, parts[i+2] is new path.
				p = parts[i+2]
				i += 2
			}
			if p != "" {
				stats[p] = st
			}
		}
	}

	var out []RoughCapturedFile
	if nameStatusZ == "" {
		return out
	}
	parts := strings.Split(nameStatusZ, "\x00")
	for i := 0; i < len(parts); {
		status := parts[i]
		i++
		if status == "" {
			continue
		}
		var changeType, filePath string
		switch status[0] {
		case 'A':
			if i >= len(parts) {
				break
			}
			changeType, filePath = "added", parts[i]
			i++
		case 'D':
			if i >= len(parts) {
				break
			}
			changeType, filePath = "deleted", parts[i]
			i++
		case 'R', 'C':
			if i+1 >= len(parts) {
				i = len(parts)
				break
			}
			changeType = "renamed"
			if status[0] == 'C' {
				changeType = "added"
			}
			filePath = parts[i+1]
			i += 2
		default:
			if i >= len(parts) {
				break
			}
			changeType, filePath = "modified", parts[i]
			i++
		}
		if filePath == "" || isRoughExcludedPath(filePath) {
			continue
		}
		st := stats[filePath]
		out = append(out, RoughCapturedFile{
			Path:       filePath,
			ChangeType: changeType,
			IsBinary:   st.binary,
			Additions:  st.add,
			Deletions:  st.del,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (a *SSHAdapter) captureRoughNonGitFiles(ctx context.Context, host config.HostConfig, wd string, opts RoughPostRunOptions, maxFile, maxRunFiles, maxTracked int, res *RoughPostRunResult, errs *[]string) {
	postManifest, truncated, err := a.walkNonGitManifest(ctx, host, wd, maxTracked)
	if err != nil {
		*errs = append(*errs, fmt.Sprintf("walk post-run manifest: %v", err))
		return
	}
	res.ManifestTruncated = truncated
	diffs := rough.DiffManifests(opts.PreManifest, postManifest)

	remainingBudget := maxRunFiles
	for _, d := range diffs {
		cf := RoughCapturedFile{
			Path:         d.Path,
			ChangeType:   d.ChangeType,
			SizeBytes:    d.SizeBytes,
			OldSizeBytes: d.OldSizeBytes,
			SHA256:       d.SHA256,
		}
		if d.ChangeType == "deleted" {
			res.Files = append(res.Files, cf)
			continue
		}
		if remainingBudget <= 0 {
			cf.Truncated = true
			res.Files = append(res.Files, cf)
			continue
		}
		readCap := maxFile
		if readCap > remainingBudget {
			readCap = remainingBudget
		}
		data, fileTrunc, rerr := a.readNonGitFileCapped(ctx, host, wd, d.Path, int64(readCap))
		if rerr != nil {
			*errs = append(*errs, fmt.Sprintf("read %s: %v", d.Path, rerr))
			res.Files = append(res.Files, cf)
			continue
		}
		if data != nil {
			cf.IsBinary = rough.IsBinary(data)
			cf.Truncated = fileTrunc || d.SizeBytes > int64(len(data))
			cf.ContentStored = true
			cf.Data = data
			if cf.SHA256 == "" && !cf.Truncated {
				sum := sha256.Sum256(data)
				cf.SHA256 = hex.EncodeToString(sum[:])
			}
			remainingBudget -= len(data)
		}
		res.Files = append(res.Files, cf)
	}
}

func isRoughExcludedPath(rel string) bool {
	norm := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(rel)), "./")
	return norm == ".fleet" || strings.HasPrefix(norm, ".fleet/") ||
		norm == ".qf-chain" || strings.HasPrefix(norm, ".qf-chain/")
}

func (a *SSHAdapter) walkNonGitManifest(ctx context.Context, host config.HostConfig, wd string, maxFiles int) ([]rough.ManifestEntry, bool, error) {
	if isLocalTarget(a.transport, host) {
		return walkLocalNonGitManifest(ctx, wd, host.DenyPaths, maxFiles)
	}
	return a.walkRemoteNonGitManifest(ctx, host, wd, maxFiles)
}

func walkLocalNonGitManifest(ctx context.Context, wd string, denyPaths []string, maxFiles int) ([]rough.ManifestEntry, bool, error) {
	var (
		entries   []rough.ManifestEntry
		truncated bool
	)
	err := filepath.WalkDir(wd, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if fullPath == wd {
			return nil
		}
		rel, err := filepath.Rel(wd, fullPath)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if isRoughExcludedPath(relSlash) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if len(denyPaths) > 0 && isPathDenied(fullPath, denyPaths) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		// Never follow symlinks.
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		if len(entries) >= maxFiles {
			truncated = true
			return filepath.SkipAll
		}
		entry := rough.ManifestEntry{
			Path:      relSlash,
			SizeBytes: info.Size(),
			MtimeNS:   info.ModTime().UnixNano(),
		}
		if info.Size() <= roughMaxHashFileBytes {
			if h, herr := hashLocalNoFollow(fullPath, info.Size()); herr == nil {
				entry.SHA256 = h
			}
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, truncated, nil
}

func hashLocalNoFollow(fullPath string, maxSize int64) (string, error) {
	f, err := openNoFollow(fullPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", errors.New("not regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxSize+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

const remoteManifestPython = `
import hashlib, json, os, stat, sys
root = sys.argv[1]
max_files = int(sys.argv[2])
max_hash = int(sys.argv[3])
entries = []
truncated = False
for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
    rel_dir = os.path.relpath(dirpath, root)
    if rel_dir == '.':
        rel_dir = ''
    dirnames[:] = sorted(d for d in dirnames if not os.path.islink(os.path.join(dirpath, d)) and not (rel_dir == '' and d in ('.fleet', '.qf-chain')))
    for fn in sorted(filenames):
        full = os.path.join(dirpath, fn)
        try:
            st = os.lstat(full)
        except OSError:
            continue
        if not stat.S_ISREG(st.st_mode):
            continue
        rel = fn if not rel_dir else rel_dir.replace('\\', '/') + '/' + fn
        if len(entries) >= max_files:
            truncated = True
            break
        digest = ''
        if st.st_size <= max_hash:
            try:
                fd = os.open(full, os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0))
                try:
                    h = hashlib.sha256()
                    with os.fdopen(fd, 'rb') as f:
                        while True:
                            chunk = f.read(65536)
                            if not chunk:
                                break
                            h.update(chunk)
                    digest = h.hexdigest()
                except Exception:
                    pass
            except OSError:
                pass
        entries.append({'path': rel, 'size_bytes': st.st_size, 'mtime_ns': st.st_mtime_ns, 'sha256': digest})
    if truncated:
        break
print(json.dumps({'entries': entries, 'truncated': truncated}))
`

func (a *SSHAdapter) walkRemoteNonGitManifest(ctx context.Context, host config.HostConfig, wd string, maxFiles int) ([]rough.ManifestEntry, bool, error) {
	cmd := fmt.Sprintf("python3 -c %s %s %d %d", shellQuote(remoteManifestPython), shellPath(wd), maxFiles, roughMaxHashFileBytes)
	res, err := a.transport.Run(ctx, host, cmd)
	if err != nil {
		return nil, false, err
	}
	if res.ExitCode != 0 {
		return nil, false, fmt.Errorf("remote manifest walk exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	var payload struct {
		Entries   []rough.ManifestEntry `json:"entries"`
		Truncated bool                  `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &payload); err != nil {
		return nil, false, fmt.Errorf("parse remote manifest: %w", err)
	}
	var filtered []rough.ManifestEntry
	for _, e := range payload.Entries {
		if isRoughExcludedPath(e.Path) {
			continue
		}
		if len(host.DenyPaths) > 0 && isPathDenied(joinRemotePath(wd, e.Path), host.DenyPaths) {
			continue
		}
		filtered = append(filtered, e)
	}
	sort.Slice(filtered, func(i, j int) bool { return filtered[i].Path < filtered[j].Path })
	return filtered, payload.Truncated, nil
}

func (a *SSHAdapter) readNonGitFileCapped(ctx context.Context, host config.HostConfig, wd, relPath string, maxBytes int64) ([]byte, bool, error) {
	parts, err := relComponents(relPath)
	if err != nil {
		return nil, false, err
	}
	if len(host.DenyPaths) > 0 && isPathDenied(joinRemotePath(wd, relPath), host.DenyPaths) {
		return nil, false, ErrDeniedPath
	}
	if isLocalTarget(a.transport, host) {
		return readLocalFileNoFollowCapped(wd, parts, maxBytes)
	}
	return a.readRemoteFileNoFollowCapped(ctx, host, wd, parts, maxBytes)
}

func readLocalFileNoFollowCapped(wd string, parts []string, maxBytes int64) ([]byte, bool, error) {
	info, stop, err := lstatChain(wd, parts)
	if err != nil {
		return nil, false, err
	}
	if stop != nil || !info.Mode().IsRegular() {
		return nil, false, nil
	}
	full := filepath.Join(append([]string{wd}, parts...)...)
	f, err := openNoFollow(full)
	if err != nil {
		return nil, false, nil
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	again, stop, err := lstatChain(wd, parts)
	if err != nil {
		return nil, false, err
	}
	if stop != nil || !opened.Mode().IsRegular() || !again.Mode().IsRegular() || !os.SameFile(opened, again) {
		return nil, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}

const remoteNoFollowHeadPython = `
import base64, os, stat, sys
root = sys.argv[1]
rel_parts = sys.argv[2:-1]
limit = int(sys.argv[-1])
cur = os.path.realpath(root)
os.chdir(cur)
for d in rel_parts[:-1]:
    if os.path.islink(d) or not os.path.isdir(d):
        print('SKIP')
        sys.exit(0)
    os.chdir(d)
name = rel_parts[-1]
try:
    st = os.lstat(name)
except OSError:
    print('SKIP')
    sys.exit(0)
if not stat.S_ISREG(st.st_mode) or stat.S_ISLNK(st.st_mode):
    print('SKIP')
    sys.exit(0)
try:
    fd = os.open(name, os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0))
except OSError:
    print('SKIP')
    sys.exit(0)
try:
    fst = os.fstat(fd)
    if fst.st_dev != st.st_dev or fst.st_ino != st.st_ino:
        print('SKIP')
        sys.exit(0)
    buf = b''
    want = limit + 1
    while len(buf) < want:
        chunk = os.read(fd, want - len(buf))
        if not chunk:
            break
        buf += chunk
    trunc = len(buf) > limit
    if trunc:
        buf = buf[:limit]
    print(('TRUNC ' if trunc else 'FULL ') + base64.b64encode(buf).decode('ascii'))
finally:
    os.close(fd)
`

func (a *SSHAdapter) readRemoteFileNoFollowCapped(ctx context.Context, host config.HostConfig, wd string, parts []string, maxBytes int64) ([]byte, bool, error) {
	var args []string
	args = append(args, shellPath(wd))
	for _, p := range parts {
		args = append(args, shellQuote(p))
	}
	args = append(args, strconv.FormatInt(maxBytes, 10))
	cmd := fmt.Sprintf("python3 -c %s %s", shellQuote(remoteNoFollowHeadPython), strings.Join(args, " "))
	res, err := a.transport.Run(ctx, host, cmd)
	if err != nil {
		return nil, false, err
	}
	if res.ExitCode != 0 {
		return nil, false, fmt.Errorf("remote capped read exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	out := strings.TrimSpace(res.Stdout)
	if out == "" || out == "SKIP" {
		return nil, false, nil
	}
	tag, b64, ok := strings.Cut(out, " ")
	if !ok || (tag != "FULL" && tag != "TRUNC") {
		return nil, false, fmt.Errorf("invalid remote capped read response")
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, false, err
	}
	return decoded, tag == "TRUNC", nil
}
