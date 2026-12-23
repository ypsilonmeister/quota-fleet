package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/chain"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// The secret scan before publish (docs/28). It reads GitHub only: no worker file and no git
// command.

const (
	scanTimeLimit = 60 * time.Second
	// scanLeaseReserve is left of the lease to save the result and to mark ready.
	scanLeaseReserve = 30 * time.Second
	scanMinTime      = 5 * time.Second

	scanMaxCommits       = 100
	scanMaxFiles         = 3000
	scanMaxCompareFiles  = 300
	scanMaxBlob          = 1 << 20
	scanMaxTotal         = 32 << 20
	scanMaxMergeFindings = 100_000
	scanPageSize         = 100
)

// Kinds of a range that could not be scanned.
const (
	gapCommitLimit     = "commit_limit"
	gapFileLimit       = "file_limit"
	gapBlobSize        = "blob_size"
	gapTotalSize       = "total_size"
	gapCountMismatch   = "count_mismatch"
	gapInvalidResponse = "invalid_response"
	gapMergeDiff       = "merge_diff"
	gapMergeFindings   = "merge_findings"
)

var (
	// errScanUnavailable: GitHub could not be asked in time. The stop can be resumed.
	errScanUnavailable = errors.New("secret scan unavailable")
	errScanSize        = errors.New("secret scan size limit")
	errScanResponse    = errors.New("secret scan invalid response")
)

type scanFile struct {
	Filename string `json:"filename"`
	Status   string `json:"status"`
	SHA      string `json:"sha"`
	Patch    string `json:"patch"`
	Changes  int    `json:"changes"`
}

type scanCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
	} `json:"commit"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

// scanRun is the scan of one compared range.
type scanRun struct {
	d       *ChainDriver
	ctx     context.Context
	scanner *secretscan.Scanner
	allowed func(rule, fingerprint string) bool
	token   string
	repo    string
	used    int
	blobs   map[string][]secretscan.Line
	gaps    map[string]bool
	out     *secretscan.Collector
}

// get reads one REST resource within the remaining size budget.
func (r *scanRun) get(path string, out any) error {
	c := r.d.github
	for attempt := 0; ; attempt++ {
		remaining := scanMaxTotal - r.used
		if remaining <= 0 {
			return errScanSize
		}
		raw, outcome := c.get(r.ctx, "/repos/"+r.repo+path, r.token, remaining)
		switch outcome {
		case githubOK:
			if len(raw) > remaining {
				r.used = scanMaxTotal
				return errScanSize
			}
			r.used += len(raw)
			if json.Unmarshal(raw, out) != nil {
				return errScanResponse
			}
			return nil
		case githubRetryable:
			if attempt < 2 {
				select {
				case <-r.ctx.Done():
					return errScanUnavailable
				case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
					continue
				}
			}
			return errScanUnavailable
		case githubRejected:
			return errScanUnavailable
		default:
			return errScanResponse
		}
	}
}

// get performs one bounded GET. A rejected outcome means the token may not read it now.
func (c *githubPublishClient) get(ctx context.Context, path, token string, limit int) ([]byte, githubOutcome) {
	ctx, cancel := context.WithTimeout(ctx, githubTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubAPI+path, nil)
	if err != nil {
		return nil, githubInvalid
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, githubRetryable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 429 || resp.StatusCode >= 500:
		return nil, githubRetryable
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return nil, githubRejected
	case resp.StatusCode != http.StatusOK:
		return nil, githubInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, githubRetryable
	}
	return raw, githubOK
}

// gap records what could not be read and reports whether the scan has to stop as
// unavailable.
func (r *scanRun) gap(kind string, err error) error {
	switch {
	case err == nil:
		r.gaps[kind] = true
	case errors.Is(err, errScanSize):
		r.gaps[gapTotalSize] = true
	case errors.Is(err, errScanResponse):
		r.gaps[kind] = true
	default:
		return errScanUnavailable
	}
	return nil
}

// errBlob: a blob needed for a file without a patch is over the limit.
var errBlob = errors.New("blob over the size limit")

func (r *scanRun) blob(sha string) ([]secretscan.Line, error) {
	if lines, ok := r.blobs[sha]; ok {
		return lines, nil
	}
	if !githubHeadPattern.MatchString(sha) {
		return nil, errScanResponse
	}
	var blob struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Size     *int   `json:"size"`
	}
	if err := r.get("/git/blobs/"+sha, &blob); err != nil {
		return nil, err
	}
	if blob.Size == nil || blob.Encoding != "base64" {
		return nil, errScanResponse
	}
	if *blob.Size > scanMaxBlob {
		return nil, errBlob
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(blob.Content, "\n", ""))
	if err != nil || len(data) != *blob.Size {
		return nil, errScanResponse
	}
	lines := secretscan.TextInput("", "", string(data)).Lines
	r.blobs[sha] = lines
	return lines, nil
}

// fileInputs turns changed files into inputs. A missing patch is never taken as clean: the
// whole blob is read as added lines, except for a pure rename and a removal. failed is the
// gap kind used when a file cannot be read.
func (r *scanRun) fileInputs(source, commit string, files []scanFile, failed string, skipName map[string]bool) ([]secretscan.Input, error) {
	var out []secretscan.Input
	for _, f := range files {
		if f.Status == "removed" {
			continue
		}
		if !skipName[f.Filename] {
			out = append(out, secretscan.Input{Source: secretscan.SourceFileName, Name: f.Filename, Commit: commit,
				Lines: []secretscan.Line{{No: 1, Text: f.Filename}}})
		}
		in := secretscan.Input{Source: source, Name: f.Filename, Commit: commit, Repo: r.repo}
		var err error
		switch {
		case f.Patch != "":
			in.Lines, err = secretscan.ParsePatch(f.Patch)
			if err != nil {
				err = errScanResponse
			}
		case f.Status == "renamed" && f.Changes == 0:
		default:
			in.Lines, err = r.blob(f.SHA)
		}
		if err != nil {
			kind := failed
			if errors.Is(err, errBlob) {
				// Within a merge the parent diff is what stays incomplete.
				if failed != gapMergeDiff {
					kind = gapBlobSize
				}
				err = nil
			}
			if err := r.gap(kind, err); err != nil {
				return nil, err
			}
		}
		out = append(out, in)
	}
	return out, nil
}

func (r *scanRun) add(in ...secretscan.Input) error {
	if err := r.scanner.Walk(r.ctx, secretscan.PhasePublish, r.out.Add, in...); err != nil {
		return errScanUnavailable
	}
	return nil
}

// pages reads a list endpoint until a short page or max entries. full reports that max
// was reached.
func pages[T any](r *scanRun, path string, max int, pick func(json.RawMessage) ([]T, error)) (out []T, full bool, err error) {
	for page := 1; ; page++ {
		var raw json.RawMessage
		if err := r.get(path+"?per_page="+strconv.Itoa(scanPageSize)+"&page="+strconv.Itoa(page), &raw); err != nil {
			return out, false, err
		}
		items, err := pick(raw)
		if err != nil {
			return out, false, errScanResponse
		}
		out = append(out, items...)
		if len(out) >= max {
			return out[:max], true, nil
		}
		if len(items) < scanPageSize {
			return out, false, nil
		}
	}
}

func commitFiles(raw json.RawMessage) ([]scanFile, error) {
	var page struct {
		Files []scanFile `json:"files"`
	}
	err := json.Unmarshal(raw, &page)
	if err == nil && page.Files == nil {
		err = errScanResponse
	}
	return page.Files, err
}

// pullFiles scans the diff of the whole pull request.
func (r *scanRun) pullFiles(number, changed int) (map[string]bool, error) {
	files, full, err := pages(r, "/pulls/"+strconv.Itoa(number)+"/files", scanMaxFiles, func(raw json.RawMessage) ([]scanFile, error) {
		var page []scanFile
		return page, json.Unmarshal(raw, &page)
	})
	if err != nil {
		if err := r.gap(gapInvalidResponse, err); err != nil {
			return nil, err
		}
	}
	switch {
	case changed > scanMaxFiles:
		r.gaps[gapFileLimit] = true
	case err == nil && (len(files) != changed || full && changed != scanMaxFiles):
		r.gaps[gapCountMismatch] = true
	}
	inputs, err := r.fileInputs(secretscan.SourceDiff, "", files, gapInvalidResponse, nil)
	if err != nil {
		return nil, err
	}
	names := map[string]bool{}
	for _, f := range files {
		names[f.Filename] = true
	}
	return names, r.add(inputs...)
}

// commits lists the commits of base...head.
func (r *scanRun) commits(base, head string) ([]scanCommit, error) {
	total := 0
	commits, _, err := pages(r, "/compare/"+base+"..."+head, scanMaxCommits, func(raw json.RawMessage) ([]scanCommit, error) {
		var page struct {
			Total   *int         `json:"total_commits"`
			Commits []scanCommit `json:"commits"`
		}
		if err := json.Unmarshal(raw, &page); err != nil || page.Total == nil {
			return nil, errScanResponse
		}
		total = *page.Total
		return page.Commits, nil
	})
	if err != nil {
		return commits, r.gap(gapInvalidResponse, err)
	}
	switch {
	case total > scanMaxCommits:
		r.gaps[gapCommitLimit] = true
	case len(commits) != total || total == 0 || commits[len(commits)-1].SHA != head:
		r.gaps[gapCountMismatch] = true
	}
	return commits, nil
}

// commit scans the message and the changes of one commit.
func (r *scanRun) commit(c scanCommit, inDiff map[string]bool) error {
	if !githubHeadPattern.MatchString(c.SHA) {
		r.gaps[gapInvalidResponse] = true
		return nil
	}
	message := secretscan.TextInput(secretscan.SourceCommitMessage, "", c.Commit.Message)
	message.Commit = c.SHA
	if err := r.add(message); err != nil {
		return err
	}
	merge := len(c.Parents) > 1
	files, full, err := pages(r, "/commits/"+c.SHA, scanMaxFiles, commitFiles)
	if err != nil {
		kind := gapInvalidResponse
		if merge {
			kind = gapMergeDiff
		}
		return r.gap(kind, err)
	}
	if full {
		r.gaps[gapFileLimit] = true
	}
	if !merge {
		inputs, err := r.fileInputs(secretscan.SourceCommitDiff, c.SHA, files, gapInvalidResponse, inDiff)
		if err != nil {
			return err
		}
		return r.add(inputs...)
	}
	return r.merge(c, files, inDiff)
}

// mergeKey identifies a match across the parents of a merge. The range of a private key
// can differ between diffs, so it is matched by path: too much is reported rather than
// too little.
func mergeKey(f secretscan.Finding) [2]string {
	if f.Rule == secretscan.RulePrivateKey {
		return [2]string{f.Rule, f.Path()}
	}
	return [2]string{f.Rule, f.Fingerprint}
}

// merge reports what a merge commit holds that none of its parents has: what is added
// against every parent. first is the diff against the first parent. Only there are
// allowances consulted, and the limit on kept findings applies to what is left.
func (r *scanRun) merge(c scanCommit, first []scanFile, inDiff map[string]bool) error {
	// incomplete loads a diff of this merge and reports whether all of it was read.
	incomplete := func(load func() ([]secretscan.Input, error)) ([]secretscan.Input, bool, error) {
		earlier := r.gaps
		r.gaps = map[string]bool{}
		inputs, err := load()
		failed := len(r.gaps) > 0
		maps.Copy(earlier, r.gaps)
		r.gaps = earlier
		return inputs, failed, err
	}
	inputs, failed, err := incomplete(func() ([]secretscan.Input, error) {
		return r.fileInputs(secretscan.SourceCommitDiff, c.SHA, first, gapMergeDiff, inDiff)
	})
	if err != nil {
		return err
	}
	var candidates []secretscan.Finding
	over := false
	errOver := errors.New("too many findings")
	err = r.scanner.Walk(r.ctx, secretscan.PhasePublish, func(f secretscan.Finding) error {
		if r.allowed(f.Rule, f.Fingerprint) {
			return r.out.Add(f) // counted as allowed
		}
		if len(candidates) >= r.d.scanMergeLimit {
			over = true
			return errOver
		}
		candidates = append(candidates, f)
		return nil
	}, inputs...)
	switch {
	case over:
		r.gaps[gapMergeFindings] = true
		return nil
	case err != nil:
		return errScanUnavailable
	case failed || len(candidates) == 0:
		return nil
	}
	keys := map[[2]string]bool{}
	for _, f := range candidates {
		keys[mergeKey(f)] = true
	}
	for _, parent := range c.Parents[1:] {
		if !githubHeadPattern.MatchString(parent.SHA) {
			r.gaps[gapMergeDiff] = true
			return nil
		}
		var raw json.RawMessage
		if err := r.get("/compare/"+parent.SHA+"..."+c.SHA, &raw); err != nil {
			return r.gap(gapMergeDiff, err)
		}
		files, err := commitFiles(raw)
		// The compare API lists at most 300 files.
		if err != nil || len(files) >= scanMaxCompareFiles {
			r.gaps[gapMergeDiff] = true
			return nil
		}
		others, failed, err := incomplete(func() ([]secretscan.Input, error) {
			return r.fileInputs(secretscan.SourceCommitDiff, c.SHA, files, gapMergeDiff, nil)
		})
		if err != nil || failed {
			return err
		}
		found := map[[2]string]bool{}
		if err := r.scanner.Walk(r.ctx, secretscan.PhasePublish, func(f secretscan.Finding) error {
			if k := mergeKey(f); keys[k] {
				found[k] = true
			}
			return nil
		}, others...); err != nil {
			return errScanUnavailable
		}
		keys = found
		if len(keys) == 0 {
			return nil
		}
	}
	for _, f := range candidates {
		if keys[mergeKey(f)] {
			if err := r.out.Add(f); err != nil {
				return err
			}
		}
	}
	return nil
}

// scanned is the outcome of one range, without the title and body.
type scanned struct {
	result secretscan.Result
	gaps   []string
}

func (d *ChainDriver) scanRange(ctx context.Context, scanner *secretscan.Scanner, allowed func(string, string) bool, token string, p *store.ChainPublishClaim, pr *githubPR) (scanned, error) {
	r := &scanRun{d: d, ctx: ctx, scanner: scanner, allowed: allowed, token: token, repo: p.Repo,
		blobs: map[string][]secretscan.Line{}, gaps: map[string]bool{}, out: secretscan.NewCollector(allowed)}
	err := func() error {
		if !githubHeadPattern.MatchString(pr.Base) {
			r.gaps[gapInvalidResponse] = true
			return nil
		}
		// The diff goes first: a commit finding it repeats is merged into it.
		inDiff, err := r.pullFiles(p.PR, pr.ChangedFiles)
		if err != nil {
			return err
		}
		commits, err := r.commits(pr.Base, pr.Head)
		if err != nil {
			return err
		}
		for _, c := range commits {
			if err := r.commit(c, inDiff); err != nil {
				return err
			}
		}
		return nil
	}()
	out := scanned{result: r.out.Result()}
	for kind := range r.gaps {
		out.gaps = append(out.gaps, kind)
	}
	slices.Sort(out.gaps)
	if ctx.Err() != nil {
		err = errScanUnavailable
	}
	return out, err
}

// secretScanner is the configured scanner, built on first use when none was passed in.
func (d *ChainDriver) secretScanner(ctx context.Context) (*secretscan.Scanner, error) {
	if d.scanner != nil {
		return d.scanner, nil
	}
	o, err := d.config.SecretScanOptions()
	if err != nil {
		return nil, err
	}
	d.scanner, err = d.store.NewSecretScanner(ctx, o)
	return d.scanner, err
}

// withholdDefinition reports whether admission of a later step must keep the definition's
// values out of the log: something in it matches, allowed or not, or it was not looked for.
func (d *ChainDriver) withholdDefinition(ctx context.Context, def *chain.Definition) bool {
	if d.config.EffectiveSecretScanMode() == config.SecretScanOff {
		return true
	}
	scanner, err := d.secretScanner(ctx)
	if err != nil {
		return true
	}
	body, err := json.Marshal(def)
	if err != nil {
		return true
	}
	res, err := scanner.Scan(ctx, secretscan.PhaseRegister, nil, secretscan.JSONInputs(body, def)...)
	return err != nil || res.BlockedTotal+res.AllowedTotal > 0
}

// scanGaps binds each gap to the compared range, so an allowance covers only what a
// person looked at.
func scanGaps(s *secretscan.Scanner, allowed func(string, string) bool, p *store.ChainPublishClaim, base string, kinds []string) []store.SecretScanGap {
	var out []store.SecretScanGap
	for _, kind := range kinds {
		var value strings.Builder
		for _, part := range []string{p.RepoID, strconv.Itoa(p.PR), base, p.ExpectedSHA, kind} {
			fmt.Fprintf(&value, "%d:%s", len(part), part)
		}
		fp := s.Fingerprint(secretscan.RuleIncomplete, value.String())
		out = append(out, store.SecretScanGap{Kind: kind, Fingerprint: fp, Allowed: allowed(secretscan.RuleIncomplete, fp)})
	}
	return out
}

// publishScan runs the scan between the first read of the pull request and the mutation.
// It returns the pull request to go on with, the record to save, and a result when the
// run has to stop. In dry_run it never stops and reads nothing again.
func (d *ChainDriver) publishScan(ctx context.Context, token string, p *store.ChainPublishClaim, repo *githubRepository) (*githubRepository, *store.ChainSecretScan, *store.ChainPublishResult) {
	mode := d.config.EffectiveSecretScanMode()
	if mode == config.SecretScanOff {
		return repo, nil, nil
	}
	enforce := mode == config.SecretScanEnforce
	record := &store.ChainSecretScan{Mode: mode, Result: store.SecretScanUnavailable, BaseSHA: repo.PR.Base, HeadSHA: p.ExpectedSHA}
	stop := func(reason, detail string) (*githubRepository, *store.ChainSecretScan, *store.ChainPublishResult) {
		result := observePublish(repo)
		result.Reason, result.Detail = reason, detail
		return repo, record, &result
	}
	unavailable := func() (*githubRepository, *store.ChainSecretScan, *store.ChainPublishResult) {
		record.Result = store.SecretScanUnavailable
		if !enforce {
			return repo, record, nil
		}
		return stop("publish_precondition_failed", "secret_scan_unavailable")
	}

	start := d.scanNow()
	limit := start.Add(scanTimeLimit)
	if lease := time.Unix(0, p.Deadline).Add(-scanLeaseReserve); lease.Before(limit) {
		limit = lease
	}
	if limit.Sub(start) < scanMinTime {
		return unavailable()
	}
	sctx, cancel := context.WithTimeout(ctx, limit.Sub(start))
	defer cancel()
	scanner, err := d.secretScanner(sctx)
	if err != nil {
		d.logger.Printf("chain publish: secret scanner is unavailable")
		return unavailable()
	}
	allowed, err := d.store.SecretAllowed(sctx)
	if err != nil {
		return unavailable()
	}
	text := func(pr *githubPR) (secretscan.Result, error) {
		return scanner.Scan(sctx, secretscan.PhasePublish, allowed,
			secretscan.TextInput(secretscan.SourcePRTitle, "", pr.Title), secretscan.TextInput(secretscan.SourcePRBody, "", pr.Body))
	}

	for attempt := 0; ; attempt++ {
		record.BaseSHA = repo.PR.Base
		ranged, err := d.scanRange(sctx, scanner, allowed, token, p, repo.PR)
		if err != nil {
			return unavailable()
		}
		words, err := text(repo.PR)
		if err != nil {
			return unavailable()
		}
		gaps := scanGaps(scanner, allowed, p, repo.PR.Base, ranged.gaps)
		judge := func() bool {
			record.Incomplete = gaps
			record.BlockedTotal = ranged.result.BlockedTotal + words.BlockedTotal
			record.AllowedTotal = ranged.result.AllowedTotal + words.AllowedTotal
			record.Findings = append(append([]secretscan.Finding{}, words.Blocked...), ranged.result.Blocked...)
			record.Findings = record.Findings[:min(len(record.Findings), secretscan.MaxBlocked)]
			switch {
			case record.BlockedTotal > 0:
				record.Result = store.SecretScanBlocked
				return true
			case len(gaps) > 0:
				record.Result = store.SecretScanIncompleted
			default:
				record.Result = store.SecretScanClean
			}
			return false
		}
		blocked := judge()
		if !enforce {
			return repo, record, nil
		}
		if !blocked {
			// The pull request may have changed while it was scanned.
			again, ok := d.github.readPR(sctx, token, p.Repo, p.PR)
			if sctx.Err() != nil {
				return unavailable()
			}
			if failed := publishConditions(again, ok, p); failed != nil {
				return again, nil, failed
			}
			if again.PR.Base != repo.PR.Base {
				repo = again
				if attempt > 0 {
					return unavailable()
				}
				continue
			}
			if again.PR.Title != repo.PR.Title || again.PR.Body != repo.PR.Body {
				if words, err = text(again.PR); err != nil {
					return unavailable()
				}
				blocked = judge()
			}
			repo = again
		}
		var kinds []string
		for _, g := range gaps {
			if !g.Allowed {
				kinds = append(kinds, g.Kind)
			}
		}
		if blocked {
			var rules []string
			for _, f := range record.Findings {
				rules = append(rules, f.Rule)
			}
			slices.Sort(rules)
			detail := fmt.Sprintf("blocked=%d rules=%s", record.BlockedTotal, strings.Join(slices.Compact(rules), ","))
			if len(kinds) > 0 {
				detail += " incomplete=" + strings.Join(kinds, ",")
			}
			return stop(store.ChainStopSecretDetected, detail)
		}
		if len(kinds) > 0 {
			return stop(store.ChainStopSecretIncomplete, strings.Join(kinds, ","))
		}
		return repo, record, nil
	}
}
