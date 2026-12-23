package inspect

import "testing"

func TestApprovalCodesAreKnown(t *testing.T) {
	for _, value := range []string{"pending", "approved", "rejected", "cancelled", "approval_rejected", "chain_approval_requested"} {
		if got := code(value); got != value {
			t.Errorf("code(%q) = %q", value, got)
		}
	}
}
