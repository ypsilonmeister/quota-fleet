package ui

import (
	"net/http"
	"strings"
	"testing"
)

func TestUIRoughTaskShellRoutesReturn200(t *testing.T) {
	for _, route := range []string{"/ui/rough-tasks", "/ui/rough-tasks/rough-12345678"} {
		rec := get(t, route)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", route, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `data-route="rough-tasks"`) {
			t.Errorf("GET %s missing rough-tasks nav link", route)
		}
	}
}

func TestUIRoughTaskHelpersWithNode(t *testing.T) {
	runNode(t, "rough ui ok", `
const assert = require("node:assert/strict");
const ui = require("./assets/app.js");

assert.equal(ui.roughStatusLabelKey("idle"), "rough.statusIdle");
assert.equal(ui.roughStatusLabelKey("quota_waiting"), "rough.statusQuotaWaiting");
assert.equal(ui.roughItemStatusLabelKey("pending"), "rough.itemPending");
assert.equal(ui.roughItemStatusLabelKey("done"), "rough.itemDone");

assert.equal(ui.classifyRoughDiffLine("@@ -1,2 +1,3 @@"), "hunk");
assert.equal(ui.classifyRoughDiffLine("+++ b/foo.txt"), "meta");
assert.equal(ui.classifyRoughDiffLine("--- a/foo.txt"), "meta");
assert.equal(ui.classifyRoughDiffLine("+added line"), "add");
assert.equal(ui.classifyRoughDiffLine("-removed line"), "del");
assert.equal(ui.classifyRoughDiffLine(" context"), "ctx");

assert.equal(
  ui.roughRunFileURL("rough-1", 2, "sub dir/part #1.stl", false),
  "/rough-tasks/rough-1/runs/2/files?path=sub%20dir%2Fpart%20%231.stl"
);
assert.equal(
  ui.roughRunFileURL("rough-1", 2, "part.stl", true),
  "/rough-tasks/rough-1/runs/2/files?path=part.stl&raw=1"
);
console.log("rough ui ok");
`, nil)
}
