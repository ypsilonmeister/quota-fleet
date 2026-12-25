package inspect

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ypsilonmeister/quota-fleet/internal/quota"
	"github.com/ypsilonmeister/quota-fleet/internal/store"
)

func words(s ...string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(strings.Join(s, " ")) {
		out[w] = true
	}
	return out
}

// knownCodes are the values of enumerated columns. Anything else is shown as "other".
var knownCodes = words(
	"draft queued claimed waiting done failed cancelled held released running completed stopped",
	"captured missing invalid unavailable pending checking mutation_intent reconciling final",
	"would_pass would_hold unknown off dry-run enforce cooldown weekly short 5h 1d daily",
	"ok_to_merge changes_needed approved start resume fresh fallback exited interrupted revoked operator_stopped",
	"reviewer_fresh_only endpoint_mismatch account_unverifiable account_mismatch resume_rejected",
	"captured_unpinned inherited explicit recorded applied abstained requeue fail",
	"agy_json_dir pinned_model state_head github no_change default operator_override fallback_reverify resume_verified",
	"intent preparing acknowledged held_jobs job gh_pr_ready",
	"design design_review design_fix implement review fix publish resolve",
	"store create promote reset rate_limit_requeue workspace_release workspace_released",
	"design_changes_needed verdict_unavailable step_failed step_cancelled max_rounds_exceeded step_budget_exceeded",
	"release_failed admission_rejected internal_inconsistency fix_no_change",
	"claim claim_by_id limit_blocked held_probe off report-only enforce",
	// convergence_guard (Issue #120).
	"non_convergence record stop match clear distinct repeated empty_change state_repeat",
	"publish_grant_unavailable publish_may_run publish_mutation_reached publish_outcome_unknown",
	"publish_precondition_failed publish_rejected publish_resume_disallowed publish_target_changed",
	"publish_target_mismatch publish_target_unavailable",
	"chain_stopped chain_stalled chain_completed chain_publish_cancel_outcome chain_cancelled",
	"rejected approval_rejected chain_approval_requested",
)

var codeColumns = words(
	"status decision verdict mode planned_mode observed_mode outcome phase session_policy capture_method",
	"session_source session_fallback selection_mode on_rate_limit target_type src event kind step decided_branch",
	"state source result stop_reason source_stop_reason entry_reason entry_step checkpoint_step",
	"source_stopped_step fix_outcome reason blocked_by",
)

var gateReasons = []string{quota.ReasonUnmeasured, quota.ReasonStale, quota.ReasonShortWindowNull,
	quota.ReasonShortWindowMissing, quota.ReasonShortWindowMismatch, quota.ReasonPoolNotFound,
	quota.ReasonPoolNotConfigured, quota.ReasonSnapshotError, quota.ReasonFormatMismatch,
	quota.ReasonTimestampFuture, quota.ReasonTimestampInconsistent, quota.ReasonCollectorError,
	quota.ReasonNoCandidatePools}

// code returns value when every comma-separated part is a known code.
func code(value string) string {
	if value == "" {
		return ""
	}
	for _, part := range strings.Split(value, ",") {
		if !knownCodes[strings.TrimSpace(part)] {
			return "other"
		}
	}
	return value
}

// gateReasonCode is the leading known code of a gate reason, "" when there is none.
func gateReasonCode(reason string) string {
	head, _, _ := strings.Cut(reason, ":")
	head, _, _ = strings.Cut(strings.TrimSpace(head), " ")
	if slices.Contains(gateReasons, head) {
		return head
	}
	return ""
}

func (b *builder) mask(s string) string { return b.redactor.MaskCut(s, b.counts) }

// alias names a host or repository inside the bundle.
func (b *builder) alias(kind, name string) string {
	if name == "" {
		return ""
	}
	key := kind + "\x00" + name
	if a, ok := b.aliases[key]; ok {
		return a
	}
	b.aliasCount[kind]++
	a := fmt.Sprintf("%s-%d", kind, b.aliasCount[kind])
	b.aliases[key] = a
	b.plan.Aliases[a] = name
	return a
}

// value is the output form of a "default" column.
func (b *builder) value(column string, v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	switch {
	case s == "":
		return ""
	case column == "host":
		return b.alias("host", s)
	case column == "repo" || column == "verified_repo":
		return b.alias("repo", s)
	case strings.HasSuffix(column, "alt_pools"):
		var pools []string
		if json.Unmarshal([]byte(s), &pools) != nil {
			return StateUnsupportedSchema
		}
		for i := range pools {
			pools[i] = b.mask(pools[i])
		}
		return pools
	case column == "name":
		// chain_report_digests: only the report names quota-fleet defines.
		if s == "summary.md" || s == "result.txt" || s == "verdict.json" || s == "publish-target.json" {
			return s
		}
		return "other"
	case codeColumns[column]:
		return code(s)
	}
	return b.mask(s)
}

// record copies the "default" columns of a row.
func (b *builder) record(table string, row store.InspectRow) map[string]any {
	out := map[string]any{}
	for column, class := range store.InspectColumns[table] {
		if v, ok := row[column]; ok && class == "default" {
			out[column] = b.value(column, v)
		}
	}
	return out
}

func (b *builder) records(table string, keep func(store.InspectRow) bool) []map[string]any {
	out := []map[string]any{}
	for _, row := range b.data.Tables[table] {
		if keep == nil || keep(row) {
			out = append(out, b.record(table, row))
		}
	}
	return out
}
