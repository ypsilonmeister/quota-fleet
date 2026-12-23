// Package inspect collects what is recorded about one job, held item or chain run into a
// local bundle for later examination (docs/28, Issue #123). It never changes the
// database and sends nothing anywhere.
package inspect

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/adapter"
	"github.com/ypsilonmeister/quota-fleet/internal/config"
	"github.com/ypsilonmeister/quota-fleet/internal/jobexplain"
	"github.com/ypsilonmeister/quota-fleet/internal/redact"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// FormatVersion is the version of the bundle layout.
const FormatVersion = "qf.inspect/1"

// Includes are the classes of --include.
var Includes = []string{"logs", "prompt", "evaluation", "notes"}

// Log limits (design §5).
const (
	DefaultMaxLogBytes = 1 << 20
	MaxLogBytes        = 16 << 20
	maxClaudeRawBytes  = 32 << 20
	maxRawBytes        = 16 << 20
	minClaudeRawBytes  = 512 << 10
	totalOutputBytes   = 64 << 20
	totalRawBytes      = 256 << 20
)

// Manifest states.
const (
	StateIncluded          = adapter.AttemptLogIncluded
	StateExcluded          = adapter.AttemptLogExcluded
	StateNotApplicable     = adapter.AttemptLogNotApplicable
	StateNotRecorded       = adapter.AttemptLogNotRecorded
	StateUnsupportedSchema = "unsupported_schema"
)

// Error is a failure with a fixed reason code. Errors of YAML, SQL or SSH can hold
// configured values and are not passed on.
type Error struct{ Code string }

func (e *Error) Error() string { return "inspect: " + e.Code }

func fail(code string) error { return &Error{Code: code} }

// Target is the object to inspect.
type Target struct {
	Kind string `json:"kind"` // job, held or chain
	ID   string `json:"id"`
}

var chainID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ParseTarget tells the kind from the form of the ID.
func ParseTarget(id string) (Target, error) {
	if _, ok := jobexplain.ParseJobID(id); ok {
		return Target{"job", id}, nil
	}
	if jobexplain.ValidHeldID(id) {
		return Target{"held", id}, nil
	}
	if chainID.MatchString(id) {
		return Target{"chain", id}, nil
	}
	return Target{}, fail("invalid_id")
}

// Options of one inspection.
type Options struct {
	Config *config.Config
	DBPath string
	Getenv func(string) string
	Home   string
	// Transport reads remote logs; it must be read-only.
	Transport   adapter.Transport
	Include     []string
	MaxLogBytes int
}

// Entry is one item of the manifest. Data is set for an included file.
type Entry struct {
	Path            string         `json:"path"`
	State           string         `json:"state"`
	Reason          string         `json:"reason,omitempty"`
	Size            int            `json:"size,omitempty"`
	SHA256          string         `json:"sha256,omitempty"`
	Redactions      map[string]int `json:"redactions,omitempty"`
	SourceBytes     int64          `json:"source_bytes,omitempty"`
	RawBytes        int            `json:"raw_bytes,omitempty"`
	RawTruncated    bool           `json:"raw_truncated,omitempty"`
	OutputTruncated bool           `json:"output_truncated,omitempty"`
	Notes           []string       `json:"notes,omitempty"`
	Data            []byte         `json:"-"`
}

// Plan is everything a bundle would hold.
type Plan struct {
	Target      Target
	Include     []string
	MaxLogBytes int
	Entries     []Entry
	Warnings    []string
	// Aliases names the host and repository aliases; shown on the terminal only.
	Aliases map[string]string
	Digest  string

	redactor *redact.Redactor
}

// Entry returns the entry of path, nil when there is none.
func (p *Plan) Entry(path string) *Entry {
	for i := range p.Entries {
		if p.Entries[i].Path == path {
			return &p.Entries[i]
		}
	}
	return nil
}

// Build reads the database and, with --include logs, the logs, and returns the plan. It
// writes nothing.
func Build(ctx context.Context, target Target, opts Options) (*Plan, error) {
	if opts.Config == nil {
		return nil, fail("config_missing")
	}
	if opts.MaxLogBytes == 0 {
		opts.MaxLogBytes = DefaultMaxLogBytes
	}
	if opts.MaxLogBytes < 0 || opts.MaxLogBytes > MaxLogBytes {
		return nil, fail("invalid_max_log_bytes")
	}
	include := slices.Clone(opts.Include)
	slices.Sort(include)
	include = slices.Compact(include)
	for _, c := range include {
		if !slices.Contains(Includes, c) {
			return nil, fail("invalid_include")
		}
	}
	path, err := filepath.Abs(opts.DBPath)
	if err != nil {
		return nil, fail("db_unreadable")
	}
	if err := checkDatabase(path); err != nil {
		return nil, err
	}
	data, err := readData(ctx, path, opts.Config.InstanceID, target)
	if err != nil {
		return nil, err
	}
	b := &builder{opts: opts, data: data, include: map[string]bool{},
		plan: &Plan{Target: target, Include: include, MaxLogBytes: opts.MaxLogBytes, Aliases: map[string]string{}}}
	for _, c := range include {
		b.include[c] = true
	}
	b.redactor = newRedactor(opts, data)
	b.plan.redactor = b.redactor
	if err := b.build(ctx); err != nil {
		return nil, err
	}
	if n := b.redactor.ShortSkipped(); n > 0 {
		b.plan.Warnings = append(b.plan.Warnings, fmt.Sprintf("%d known secrets shorter than 4 bytes are not matched", n))
	}
	b.plan.Digest = digest(b.plan)
	return b.plan, nil
}

// readData closes the read transaction and the database before any log is read, so that
// the WAL can be checkpointed.
func readData(ctx context.Context, path, instanceID string, target Target) (*store.InspectData, error) {
	reader, err := store.NewInspectReader(path)
	if err != nil {
		return nil, fail("db_unreadable")
	}
	defer reader.Close()
	data, err := reader.Read(ctx, instanceID, target.Kind, target.ID)
	switch {
	case errors.Is(err, store.ErrInspectTargetNotFound):
		return nil, fail("target_not_found")
	case errors.Is(err, store.ErrInstanceMismatch):
		return nil, fail("instance_id_mismatch")
	case err != nil:
		return nil, fail("db_unreadable")
	}
	return data, nil
}

func digest(p *Plan) string {
	items := [][]string{{FormatVersion, p.Target.Kind, p.Target.ID, strings.Join(p.Include, ","), fmt.Sprint(p.MaxLogBytes)}}
	for _, e := range p.Entries {
		items = append(items, []string{e.Path, e.State, e.Reason, e.SHA256})
	}
	raw, _ := json.Marshal(items)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}
