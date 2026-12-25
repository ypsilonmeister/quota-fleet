package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ypsilonmeister/quota-fleet/internal/secretscan"
)

// Secret scan storage (docs/28). No table holds a matched value.

const metaKeySecretScanKey = "secret_scan_hmac_key"

const secretScanSchema = `
CREATE TABLE IF NOT EXISTS secret_allowances (
 fingerprint TEXT PRIMARY KEY, rule TEXT NOT NULL, reason TEXT NOT NULL,
 created_by TEXT NOT NULL, created_at TEXT NOT NULL, revoked_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS chain_secret_scans (
 run_id TEXT NOT NULL, seq INTEGER NOT NULL,
 mode TEXT NOT NULL, result TEXT NOT NULL,
 incomplete_json TEXT NOT NULL DEFAULT '[]',
 base_sha TEXT NOT NULL, head_sha TEXT NOT NULL,
 blocked_total INTEGER NOT NULL, allowed_total INTEGER NOT NULL, scanned_at TEXT NOT NULL,
 PRIMARY KEY (run_id, seq),
 FOREIGN KEY (run_id, seq) REFERENCES chain_publish(run_id, seq)
);
CREATE TABLE IF NOT EXISTS chain_secret_findings (
 run_id TEXT NOT NULL, seq INTEGER NOT NULL, ordinal INTEGER NOT NULL,
 rule TEXT NOT NULL, source TEXT NOT NULL, name TEXT NOT NULL, commit_sha TEXT NOT NULL,
 line INTEGER NOT NULL, col INTEGER NOT NULL, fingerprint TEXT NOT NULL,
 PRIMARY KEY (run_id, seq, ordinal),
 FOREIGN KEY (run_id, seq) REFERENCES chain_secret_scans(run_id, seq)
);
`

var (
	fingerprintPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	allowanceRule      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// NewSecretScanner completes o with the fingerprint key of this database, creating the key
// on first use.
func (s *Store) NewSecretScanner(ctx context.Context, o secretscan.Options) (*secretscan.Scanner, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	if _, err := s.writeDB.ExecContext(ctx, `INSERT OR IGNORE INTO meta (key, value, updated_at) VALUES (?, ?, ?)`,
		metaKeySecretScanKey, hex.EncodeToString(raw), formatTime(time.Now().UTC())); err != nil {
		return nil, err
	}
	stored, err := s.GetMeta(ctx, metaKeySecretScanKey)
	if err != nil {
		return nil, err
	}
	if o.Key, err = hex.DecodeString(stored); err != nil {
		return nil, errors.New("secret scan key in meta is damaged")
	}
	return secretscan.New(o)
}

// SecretAllowance lets one value under one rule pass the secret scan.
type SecretAllowance struct {
	Fingerprint string `json:"fingerprint"`
	Rule        string `json:"rule"`
	Reason      string `json:"reason"`
	CreatedBy   string `json:"created_by"`
	CreatedAt   string `json:"created_at"`
	RevokedAt   string `json:"revoked_at,omitempty"`
}

// AllowSecret records an allowance, reviving a revoked one. Errors do not quote input.
func (s *Store) AllowSecret(ctx context.Context, a SecretAllowance) (*SecretAllowance, error) {
	a.Reason = strings.TrimSpace(a.Reason)
	if !fingerprintPattern.MatchString(a.Fingerprint) || !allowanceRule.MatchString(a.Rule) || a.Reason == "" {
		return nil, fmt.Errorf("%w: fingerprint (32 hex digits), rule and reason are required", ErrInvalidInput)
	}
	a.CreatedAt, a.RevokedAt = formatTime(time.Now().UTC()), ""
	_, err := s.writeDB.ExecContext(ctx, `INSERT INTO secret_allowances (fingerprint,rule,reason,created_by,created_at) VALUES (?,?,?,?,?)
  ON CONFLICT(fingerprint) DO UPDATE SET rule=excluded.rule, reason=excluded.reason, created_by=excluded.created_by,
  created_at=excluded.created_at, revoked_at=''`, a.Fingerprint, a.Rule, a.Reason, a.CreatedBy, a.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ListSecretAllowances returns every allowance, revoked ones included.
func (s *Store) ListSecretAllowances(ctx context.Context) ([]SecretAllowance, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT fingerprint,rule,reason,created_by,created_at,revoked_at
  FROM secret_allowances ORDER BY created_at, fingerprint`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SecretAllowance{}
	for rows.Next() {
		var a SecretAllowance
		if err := rows.Scan(&a.Fingerprint, &a.Rule, &a.Reason, &a.CreatedBy, &a.CreatedAt, &a.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// RevokeSecretAllowance takes effect from the next scan.
func (s *Store) RevokeSecretAllowance(ctx context.Context, fingerprint string) error {
	res, err := s.writeDB.ExecContext(ctx, `UPDATE secret_allowances SET revoked_at=? WHERE fingerprint=? AND revoked_at=''`,
		formatTime(time.Now().UTC()), fingerprint)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, fmt.Errorf("%w: no active allowance with this fingerprint", ErrNotFound))
	}
	return nil
}

// SecretAllowed reads the active allowances, to be used for one scan.
func (s *Store) SecretAllowed(ctx context.Context) (func(rule, fingerprint string) bool, error) {
	all, err := s.ListSecretAllowances(ctx)
	if err != nil {
		return nil, err
	}
	active := map[[2]string]bool{}
	for _, a := range all {
		if a.RevokedAt == "" {
			active[[2]string{a.Rule, a.Fingerprint}] = true
		}
	}
	return func(rule, fingerprint string) bool { return active[[2]string{rule, fingerprint}] }, nil
}

func migrateSecretScan(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, secretScanSchema)
	return err
}

// Results of a scan before publish.
const (
	SecretScanClean       = "clean"
	SecretScanBlocked     = "blocked"
	SecretScanIncompleted = "incomplete"
	SecretScanUnavailable = "unavailable"
)

// SecretScanGap is a part of a pull request that could not be scanned. Fingerprint allows
// this gap of this compared range under the rule scan-incomplete.
type SecretScanGap struct {
	Kind        string `json:"kind"`
	Fingerprint string `json:"fingerprint"`
	Allowed     bool   `json:"allowed"`
}

// ChainSecretScan is the record of the scan before a publish step.
type ChainSecretScan struct {
	Seq          int                  `json:"seq"`
	Mode         string               `json:"mode"`
	Result       string               `json:"result"`
	Incomplete   []SecretScanGap      `json:"incomplete,omitempty"`
	BaseSHA      string               `json:"base_sha"`
	HeadSHA      string               `json:"head_sha"`
	BlockedTotal int                  `json:"blocked_total"`
	AllowedTotal int                  `json:"allowed_total"`
	ScannedAt    string               `json:"scanned_at"`
	Findings     []secretscan.Finding `json:"findings,omitempty"`
	// The next steps are set when the run waits for a decision on this scan.
	ShowCommand    string `json:"show_command,omitempty"`
	ResumeCommand  string `json:"resume_command,omitempty"`
	ResumeGuidance string `json:"resume_guidance,omitempty"`
	Repo           string `json:"repo,omitempty"`
	PR             int    `json:"pr,omitempty"`
}

// SecretStopReason reports a stop by the scan before publish.
func SecretStopReason(reason string) bool {
	return reason == ChainStopSecretDetected || reason == ChainStopSecretIncomplete
}

func insertChainSecretScanTx(ctx context.Context, c *sql.Conn, runID string, seq int, scan *ChainSecretScan, now string) error {
	gaps := scan.Incomplete
	if gaps == nil {
		gaps = []SecretScanGap{}
	}
	raw, err := json.Marshal(gaps)
	if err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, `INSERT INTO chain_secret_scans
  (run_id,seq,mode,result,incomplete_json,base_sha,head_sha,blocked_total,allowed_total,scanned_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		runID, seq, scan.Mode, scan.Result, string(raw), scan.BaseSHA, scan.HeadSHA, scan.BlockedTotal, scan.AllowedTotal, now); err != nil {
		return err
	}
	for i, f := range scan.Findings {
		if _, err := c.ExecContext(ctx, `INSERT INTO chain_secret_findings
   (run_id,seq,ordinal,rule,source,name,commit_sha,line,col,fingerprint) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			runID, seq, i, f.Rule, f.Source, f.Name, f.Commit, f.Line, f.Column, f.Fingerprint); err != nil {
			return err
		}
	}
	return nil
}

type secretScanReader interface {
	queryRower
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// latestChainSecretScan returns the newest scan of a run, or nil.
func latestChainSecretScan(ctx context.Context, q secretScanReader, runID string) (*ChainSecretScan, error) {
	var out ChainSecretScan
	var gaps string
	err := q.QueryRowContext(ctx, `SELECT s.seq,s.mode,s.result,s.incomplete_json,s.base_sha,s.head_sha,s.blocked_total,s.allowed_total,s.scanned_at,p.repo,p.pr
  FROM chain_secret_scans s JOIN chain_publish p ON p.run_id=s.run_id AND p.seq=s.seq
  WHERE s.run_id=? ORDER BY s.seq DESC LIMIT 1`, runID).Scan(&out.Seq, &out.Mode, &out.Result, &gaps, &out.BaseSHA, &out.HeadSHA,
		&out.BlockedTotal, &out.AllowedTotal, &out.ScannedAt, &out.Repo, &out.PR)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(gaps), &out.Incomplete); err != nil {
		return nil, fmt.Errorf("decode secret scan gaps: %w", err)
	}
	rows, err := q.QueryContext(ctx, `SELECT rule,source,name,commit_sha,line,col,fingerprint FROM chain_secret_findings
  WHERE run_id=? AND seq=? ORDER BY ordinal`, runID, out.Seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f secretscan.Finding
		if err := rows.Scan(&f.Rule, &f.Source, &f.Name, &f.Commit, &f.Line, &f.Column, &f.Fingerprint); err != nil {
			return nil, err
		}
		out.Findings = append(out.Findings, f)
	}
	return &out, rows.Err()
}

// chainSecretStop is the latest scan of a run stopped by it, with the next steps.
func chainSecretStop(ctx context.Context, q secretScanReader, run *ChainRun) (*ChainSecretScan, error) {
	out, err := latestChainSecretScan(ctx, q, run.ID)
	if out == nil || err != nil {
		return out, err
	}
	out.ShowCommand = "quota-fleet chain show " + run.ID
	out.ResumeCommand = "quota-fleet chain resume " + run.ID + " --request-id <新しい一意キー>"
	out.ResumeGuidance = "本物の値なら鍵を失効させて再発行し（GitHub へは送信済みです）、履歴から除いて push してから resume してください。" +
		"誤検知なら operate スコープのトークンで quota-fleet secret allow <fingerprint> --rule <rule> --reason <理由> を実行してから resume してください。"
	if len(out.Incomplete) > 0 {
		out.ResumeGuidance += "検査できなかった範囲は、内容を人が確認した上で rule=scan-incomplete として許可するか、PR を分割してください。"
	}
	out.ResumeGuidance += "再開は review からです。Ready 済みの PR は Draft に戻してから再開してください。"
	return out, nil
}

func init() {
	registerInspectColumns("secret_allowances", map[string]string{
		"never": "fingerprint rule reason created_by created_at revoked_at",
	})
	registerInspectColumns("chain_secret_scans", map[string]string{
		"never": "run_id seq mode result incomplete_json base_sha head_sha blocked_total allowed_total scanned_at",
	})
	registerInspectColumns("chain_secret_findings", map[string]string{
		"never": "run_id seq ordinal rule source name commit_sha line col fingerprint",
	})
}
