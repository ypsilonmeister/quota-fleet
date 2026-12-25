package inspect

import (
	"maps"
	"testing"
)

// TestKnownCodesSnapshot ensures refactoring knownCodes to reference store constants
// preserves the exact set of allowed enumeration codes with no additions or omissions.
func TestKnownCodesSnapshot(t *testing.T) {
	want := words(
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
		"non_convergence record stop match clear distinct repeated empty_change state_repeat",
		"publish_grant_unavailable publish_may_run publish_mutation_reached publish_outcome_unknown",
		"publish_precondition_failed publish_rejected publish_resume_disallowed publish_target_changed",
		"publish_target_mismatch publish_target_unavailable",
		"chain_stopped chain_stalled chain_completed chain_publish_cancel_outcome chain_cancelled",
		"rejected approval_rejected chain_approval_requested",
	)
	if !maps.Equal(knownCodes, want) {
		for k := range want {
			if !knownCodes[k] {
				t.Errorf("missing knownCode %q", k)
			}
		}
		for k := range knownCodes {
			if !want[k] {
				t.Errorf("unexpected extra knownCode %q", k)
			}
		}
	}
}
