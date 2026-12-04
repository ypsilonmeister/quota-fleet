package chain

import (
	"strconv"

	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

// MaxReportBytes bounds a report file that is digested at completion and reused by a resume.
const MaxReportBytes = 1 << 20

// ReportPath is the workdir-relative path of a run's report file.
func ReportPath(runID, name string) string { return ".qf-chain/" + runID + "/" + name }

// ReportNames are the report files digested when a job of this step completes: everything
// a resume may later reuse with that job as its checkpoint (docs/22 §15).
func ReportNames(step string, round int) []string {
	names := []string{"design.md", "design-review.md"}
	if step == store.ChainStepReview {
		names = append(names, strconv.Itoa(round)+"-review.md")
	}
	return names
}
