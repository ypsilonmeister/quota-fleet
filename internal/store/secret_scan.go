package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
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
