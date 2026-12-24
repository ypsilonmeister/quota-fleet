package chain

import (
	"encoding/json"
	"fmt"

	"github.com/ypsilonmeister/quota-fleet/internal/integration"
	"github.com/ypsilonmeister/quota-fleet/internal/statecheck"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// MaxPredictedBytes bounds predicted-paths.json.
const MaxPredictedBytes = 32 << 10

// PredictedSchema is the schema of predicted-paths.json.
const PredictedSchema = "qf.predicted-paths/1"

// PredictedPath is where a design or design_fix step declares the files to be touched.
func PredictedPath(runID string) string { return ReportPath(runID, "predicted-paths.json") }

// ParsePredictedPaths validates a declaration written by step seq. A bad file never fails
// the step; it is recorded as invalid and shown as undeclared.
func ParsePredictedPaths(data []byte, runID string, seq int) store.ChainPredictedPaths {
	out := store.ChainPredictedPaths{RunID: runID, Seq: seq, Source: integration.SourceDesign, Status: store.ChainArtifactInvalid}
	bad := func(format string, args ...any) store.ChainPredictedPaths {
		out.Reason = fmt.Sprintf(format, args...)
		return out
	}
	if len(data) > MaxPredictedBytes {
		return bad("larger than %d bytes", MaxPredictedBytes)
	}
	if err := statecheck.RejectDuplicateKeys(data); err != nil {
		return bad("%v", err)
	}
	if _, err := decodeStrictObject(data, []string{"schema", "run_id", "seq", "paths"}); err != nil {
		return bad("%v", err)
	}
	var file struct {
		Schema string   `json:"schema"`
		RunID  string   `json:"run_id"`
		Seq    int      `json:"seq"`
		Paths  []string `json:"paths"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return bad("not a valid declaration")
	}
	switch {
	case file.Schema != PredictedSchema:
		return bad("unknown schema")
	case file.RunID != runID:
		return bad("run_id mismatch")
	case file.Seq != seq:
		return bad("stale_seq")
	case len(file.Paths) == 0:
		return bad("paths is empty")
	}
	if err := integration.ValidatePaths(file.Paths); err != nil {
		return bad("%v", err)
	}
	out.Status, out.Paths = store.ChainArtifactCaptured, file.Paths
	return out
}
