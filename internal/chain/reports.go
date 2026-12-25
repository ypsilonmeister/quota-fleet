package chain

import (
	"bytes"
	"strconv"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// MaxReportBytes bounds a report file that is digested at completion and reused by a resume.
const MaxReportBytes = 1 << 20

// ResolveReportName is the report a resolve step writes (docs/30).
const ResolveReportName = "resolve.md"

// ReportPath is the workdir-relative path of a run's report file.
func ReportPath(runID, name string) string { return ".qf-chain/" + runID + "/" + name }

// ReportNames are the report files digested when a job of this step completes: everything
// a resume may later reuse with that job as its checkpoint (docs/22 §15).
func ReportNames(step string, round int) []string {
	names := []string{"design.md", "design-review.md"}
	if step == store.ChainStepReview {
		names = append(names, strconv.Itoa(round)+"-review.md")
	}
	if step == store.ChainStepResolve {
		names = append(names, ResolveReportName)
	}
	if step == store.ChainStepFix {
		names = append(names, FixReportName(round))
	}
	return names
}

// FixReportName is the report a fix step of this round writes.
func FixReportName(round int) string { return strconv.Itoa(round) + "-fix.md" }

// ParseFixOutcome returns store.ChainFixOutcomeNoChange when the first line of a fix
// report declares that nothing was changed, and "" otherwise.
func ParseFixOutcome(report []byte) string {
	first, _, _ := bytes.Cut(report, []byte("\n"))
	if string(bytes.TrimSpace(first)) == "qf-fix-outcome: "+store.ChainFixOutcomeNoChange {
		return store.ChainFixOutcomeNoChange
	}
	return ""
}
