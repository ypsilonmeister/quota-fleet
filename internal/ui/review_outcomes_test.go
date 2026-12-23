package ui

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestUIReviewOutcomesWithNode(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH; skipping JS review outcomes test")
	}
	assets, err := filepath.Abs("assets")
	if err != nil {
		t.Fatal(err)
	}

	script := `
const assert = require("assert");
const path = require("path");
const dir = process.argv[1];

class El {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.children = [];
    this.attrs = {};
    this.dataset = {};
    this.className = "";
    this.classList = { toggle() {}, add() {}, remove() {} };
  }
  appendChild(c) { this.children.push(c); return c; }
  replaceChildren(...c) { this.children = c; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; }
  addEventListener() {}
  contains() { return false; }
  querySelectorAll() { return []; }
  focus() {}
  set textContent(v) { this.children = [{ textContent: String(v) }]; }
  get textContent() { return this.children.map((c) => c.textContent).join(""); }
}
globalThis.Node = El;

const storage = (init) => {
  const m = new Map(Object.entries(init || {}));
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k) };
};
const find = (node, tag) => (node.tagName === tag ? [node] : []).concat(...(node.children || []).map((c) => find(c, tag)));

async function open(language, doc, status) {
  const ids = {};
  Object.defineProperty(globalThis, "navigator", { value: { language }, configurable: true });
  globalThis.localStorage = storage();
  globalThis.sessionStorage = storage({ quota_fleet_auth_mode: "none" });
  globalThis.history = { state: null, pushState() {}, replaceState() {} };
  globalThis.window = { location: { href: "http://ui.test/ui/review-outcomes" }, addEventListener() {}, focus() {} };
  globalThis.document = {
    documentElement: new El("html"),
    getElementById: (id) => (id === "direction-switch" ? null : (ids[id] = ids[id] || new El("div"))),
    createElement: (tag) => new El(tag),
    createTextNode: (text) => ({ textContent: text }),
    querySelector: () => null,
    querySelectorAll: () => [],
    addEventListener() {}
  };
  globalThis.fetch = async (url) => {
    const mine = url === "/review-outcomes";
    const code = mine ? status : 200;
    return { ok: code === 200, status: code, text: async () => JSON.stringify(mine ? doc : {}) };
  };
  for (const name of ["direction.js", "i18n.js", "notify.js", "app.js"]) delete require.cache[path.join(dir, name)];
  globalThis.__qfDirection = require(path.join(dir, "direction.js"));
  for (const name of ["i18n.js", "notify.js", "app.js"]) require(path.join(dir, name));
  for (let i = 0; i < 12; i += 1) await new Promise((r) => setImmediate(r));
  return { app: ids.app, text: ids.app.textContent + (ids["banner-area"] ? ids["banner-area"].textContent : "") };
}

const counts = { agree_ok: 0, ok_then_changed: 1, ok_then_closed: 0, overruled: 0, agree_rejected: 0, fix_followed: 0, undetermined: 0 };
const group = { evaluated: 1, agreed: 0, agreement: 0, reference_only: true, counts };
const stats = {
  evaluated: 1, agreed: 1, agreement: 1, reference_only: true, after_decision_only: 2,
  counts: { ok_passed: 1, ok_not_passed: 0, changes_passed: 0, changes_not_passed: 0, excluded: 0 },
  bands: [{ from: 0.9, to: 1.0, passed: 1, not_passed: 0, excluded: 0 }]
};
const doc = {
  enabled: false, from: "2026-09-01T00:00:00Z", to: "2026-12-01T00:00:00Z", totals: group,
  by_reviewer: [Object.assign({ agent: "codex", family: "gpt" }, group)],
  by_pairing: [Object.assign({ pairing: "cross" }, group)],
  decision1: [Object.assign({ model: "judge-1", by_reviewer: [Object.assign({ agent: "codex", family: "gpt" }, stats)] }, stats)],
  mismatches: [{ repo: "<img src=x>", pr: 7, run_id: "run-1", job_id: 3, agent: "codex", family: "gpt",
    class: "ok_then_changed", decided_at: "2026-11-01T00:00:00Z" }],
  mismatches_truncated: false,
  unsettled: { open: 1, unobserved: 0, failing: 2 }
};

(async () => {
  const ja = await open("ja-JP", doc, 200);
  for (const want of ["OK の後に変更が入ってマージ: 1", "差し戻しの推定件数: 1", "PR の結末とコミットからの推定です",
    "参考値", "無効です", "失敗している PR が 2 件", "judge-1", "codex / gpt", "0.9-1.0", "決着後の記録しかないレビューが 2 件"]) {
    assert(ja.text.includes(want), want + " :: " + ja.text);
  }
  assert.strictEqual(find(ja.app, "DETAILS").length, 1);
  // A repository name that is not owner/repo is text, never markup or a link.
  assert(ja.text.includes("<img src=x>#7"));
  assert.strictEqual(find(ja.app, "IMG").length, 0);
  assert(!find(ja.app, "A").some((a) => String(a.getAttribute("href")).includes("github.com")));
  for (const [url, linked] of [["https://github.com/o/r/pull/7", true], ["javascript:alert(1)", false], ["https://evil.test/x", false]]) {
    const page = await open("en-US", Object.assign({}, doc, { mismatches: [Object.assign({}, doc.mismatches[0], { repo: "o/r", pr_url: url })] }), 200);
    assert.strictEqual(find(page.app, "A").some((a) => a.getAttribute("href") === url), linked, url);
  }

  const en = await open("en-US", doc, 200);
  for (const want of ["Changed after OK, then merged: 1", "Estimated send-backs: 1", "Estimated from PR outcomes and commits."]) {
    assert(en.text.includes(want), want + " :: " + en.text);
  }

  const zero = Object.assign({}, counts, { ok_then_changed: 0 });
  const none = await open("en-US", Object.assign({}, doc, {
    enabled: true, totals: { evaluated: 0, agreed: 0, agreement: null, reference_only: true, counts: zero },
    by_reviewer: [], by_pairing: [], decision1: [], mismatches: [], unsettled: { open: 0, unobserved: 0, failing: 0 }
  }), 200);
  for (const want of ["Nothing was decided in this period.", "No Decision 1 records", "No disagreements.", "- (0/0)"]) {
    assert(none.text.includes(want), want + " :: " + none.text);
  }
  assert(!none.text.includes("disabled"));

  const failed = await open("en-US", { error: "boom" }, 500);
  assert(failed.text.includes("boom"), failed.text);
  process.exit(0);
})().catch((err) => { console.error(err); process.exit(1); });
`
	if out, err := exec.Command(nodeBin, "-e", script, assets).CombinedOutput(); err != nil {
		t.Fatalf("node review outcomes test failed: %v\n%s", err, out)
	}
}
