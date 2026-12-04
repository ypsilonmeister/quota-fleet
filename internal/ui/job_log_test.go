package ui

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestJobLogControllerWithNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is unavailable")
	}
	app, err := filepath.Abs("assets/app.js")
	if err != nil {
		t.Fatal(err)
	}
	const script = `
const assert = require("node:assert/strict");
const { createJobLogController, stripLogANSI } = require(process.argv[1]);
const flush = () => new Promise(setImmediate);

(async () => {
  const visibility = new EventTarget();
  let paint;
  let polls = 0;
  let final = 0;
  let pending;
  let timerDelay;
  let status = "claimed";
  let fail = false;
  const controller = createJobLogController({
    status, visibility,
    fetchLog: async () => {
      polls++;
      if (fail) throw Error("temporary failure");
      return { job_status: status, content: "line".repeat(polls) };
    },
    render: (args) => { paint = args; },
    onFinal: () => { final++; },
    schedule(fn, delay) { pending = fn; timerDelay = delay; return 1; },
    unschedule() { pending = undefined; }
  });
  await flush();
  assert.equal(paint.data.content, "line");
  assert.equal(timerDelay, 2000);
  await pending();
  assert.equal(paint.data.content, "lineline");

  visibility.hidden = true;
  visibility.dispatchEvent(new Event("visibilitychange"));
  assert.equal(pending, undefined);
  assert.equal(paint.paused, true);
  visibility.hidden = false;
  fail = true;
  visibility.dispatchEvent(new Event("visibilitychange"));
  await flush();
  assert.equal(paint.data.content, "lineline");
  assert.equal(paint.failed, true);
  assert.equal(timerDelay, 4000);

  status = "done";
  fail = false;
  await pending();
  assert.equal(paint.status, "done");
  assert.equal(paint.data.content, "line".repeat(4));
  assert.equal(final, 1);
  assert.equal(pending, undefined);
  controller.stop();
  await controller.refresh();
  assert.equal(polls, 4);

  let signal;
  const stopped = createJobLogController({
    status: "claimed", visibility,
    fetchLog: (_stream, current) => {
      signal = current;
      return new Promise((_, reject) => current.addEventListener("abort", reject));
    },
    render() {},
    onFinal() { assert.fail("aborted request completed"); },
    schedule() { assert.fail("aborted request scheduled a poll"); },
    unschedule() {}
  });
  stopped.stop();
  assert.equal(signal.aborted, true);
  await flush();
  assert.equal(stripLogANSI("\x1b[31m<mark>\x1b[0m"), "<mark>");
})().catch((err) => { console.error(err); process.exitCode = 1; });
`
	if out, err := exec.Command(node, "-e", script, app).CombinedOutput(); err != nil {
		t.Fatalf("node failed: %v\n%s", err, out)
	}
}
