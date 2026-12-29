package rough

import (
	"strings"
	"testing"
)

func TestParseSelfReport(t *testing.T) {
	t.Run("explicit done", func(t *testing.T) {
		out := "Ran tests and updated mesh.\n\n[QF_ITEM_STATUS: done]\n[QF_ITEM_SUMMARY: Generated bracket.stl with 2mm walls]\n"
		sr := ParseSelfReport(out)
		if !sr.Explicit || sr.Status != SelfReportDone {
			t.Fatalf("got %+v, want explicit done", sr)
		}
		if sr.Summary != "Generated bracket.stl with 2mm walls" {
			t.Fatalf("summary = %q", sr.Summary)
		}
	})

	t.Run("case insensitive incomplete and blocked", func(t *testing.T) {
		sr := ParseSelfReport("Needs dimensions\n[qf_item_status: BLOCKED]\n[qf_item_summary: Waiting on bolt diameter]\n")
		if !sr.Explicit || sr.Status != SelfReportBlocked || sr.Summary != "Waiting on bolt diameter" {
			t.Fatalf("got %+v", sr)
		}
		sr2 := ParseSelfReport("[QF_ITEM_STATUS: Incomplete]\n[QF_ITEM_SUMMARY: Halfway through refactor]")
		if !sr2.Explicit || sr2.Status != SelfReportIncomplete {
			t.Fatalf("got %+v", sr2)
		}
	})

	t.Run("multiline summary", func(t *testing.T) {
		out := "Work done\n[QF_ITEM_STATUS: done]\n[QF_ITEM_SUMMARY: First line\nsecond line]\n"
		sr := ParseSelfReport(out)
		if !sr.Explicit || sr.Status != SelfReportDone || sr.Summary != "First line second line" {
			t.Fatalf("got %+v", sr)
		}
	})

	t.Run("absent marker falls back to implicit_done", func(t *testing.T) {
		longLine := strings.Repeat("あ", 250)
		sr := ParseSelfReport("line 1\n" + longLine + "\n")
		if sr.Explicit || sr.Status != SelfReportImplicitDone {
			t.Fatalf("got %+v, want implicit_done", sr)
		}
		if len([]rune(sr.Summary)) != 200 {
			t.Fatalf("summary rune count = %d, want 200", len([]rune(sr.Summary)))
		}
	})
}

func TestBuildPrompts(t *testing.T) {
	p := BuildTodoPrompt("Design hinge", "Use 3mm clearance", "Previous model tried PLA")
	if !strings.Contains(p, "[Handoff Note from Owner]\nPrevious model tried PLA") {
		t.Fatalf("missing handoff note: %s", p)
	}
	if !strings.Contains(p, "[QF_ITEM_STATUS: done]") {
		t.Fatalf("missing self-report trailer: %s", p)
	}
	mp := BuildManualPrompt("Make it thicker", "")
	if mp != "Make it thicker\n" {
		t.Fatalf("manual prompt = %q", mp)
	}
}
