package ui

import (
	"os/exec"
	"path/filepath"
	"testing"
)

func TestUIJobDetailUsageDisplayWithNode(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH; skipping JS job detail usage test")
	}
	assets, err := filepath.Abs("assets")
	if err != nil {
		t.Fatal(err)
	}

	script := `
const assert = require("assert");
const path = require("path");
const dir = process.argv[1];
const ORIGIN = "http://ui.test";
Object.defineProperty(globalThis, "navigator", { value: { language: "ja-JP" }, configurable: true });

class El {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.children = [];
    this.attrs = {};
    this.listeners = {};
    this.dataset = {};
    this.className = "";
    this.classList = { toggle() {}, add() {}, remove() {} };
  }
  appendChild(c) { this.children.push(c); return c; }
  replaceChildren(...c) { this.children = c; }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; }
  addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
  contains() { return false; }
  querySelectorAll() { return []; }
  focus() {}
  set textContent(v) { this.children = [{ textContent: String(v) }]; }
  get textContent() { return this.children.map((c) => c.textContent).join(""); }
}
globalThis.Node = El;

function storage(init) {
  const m = new Map(Object.entries(init || {}));
  return {
    getItem: (k) => (m.has(k) ? m.get(k) : null),
    setItem: (k, v) => { m.set(k, String(v)); },
    removeItem: (k) => { m.delete(k); }
  };
}

async function settle() {
  for (let i = 0; i < 12; i += 1) await new Promise((r) => setImmediate(r));
}

async function openJob(jobDoc) {
  const ids = {};
  globalThis.localStorage = storage();
  globalThis.sessionStorage = storage({ quota_fleet_auth_mode: "none" });
  globalThis.history = { state: null, pushState() {}, replaceState() {} };
  globalThis.window = {
    location: { href: ORIGIN + (jobDoc.report ? "/ui/usage" : "/ui/jobs/" + jobDoc.id) },
    addEventListener() {},
    focus() {}
  };
  globalThis.document = {
    documentElement: new El("html"),
    getElementById(id) {
      if (id === "direction-switch") return null;
      return (ids[id] = ids[id] || new El("div"));
    },
    createElement: (tag) => new El(tag),
    createTextNode: (text) => ({ textContent: text }),
    querySelector: () => null,
    querySelectorAll: () => [],
    addEventListener() {}
  };
  globalThis.fetch = async (url) => {
    if (url === "/jobs/" + jobDoc.id) {
      return { ok: true, status: 200, text: async () => JSON.stringify(jobDoc) };
    }
    if (url === "/usage/consumption") {
      return { ok: true, status: 200, text: async () => JSON.stringify(jobDoc.report) };
    }
    if (url.startsWith("/jobs")) {
      return { ok: true, status: 200, text: async () => JSON.stringify({ jobs: [] }) };
    }
    if (url.startsWith("/gate/decisions")) {
      return { ok: true, status: 200, text: async () => JSON.stringify({ decisions: [] }) };
    }
    return { ok: true, status: 200, text: async () => JSON.stringify({}) };
  };
  for (const name of ["direction.js", "i18n.js", "notify.js", "app.js"]) {
    delete require.cache[path.join(dir, name)];
  }
  globalThis.__qfDirection = require(path.join(dir, "direction.js"));
  require(path.join(dir, "i18n.js"));
  require(path.join(dir, "notify.js"));
  require(path.join(dir, "app.js"));
  await settle();
  return ids.app.textContent;
}

(async () => {
  // Case 1: valid integer_percent delta with 0% caveat notes
  const txt1 = await openJob({
    id: 10,
    request_id: "r1",
    title: "job10",
    status: "done",
    agent: "codex",
    host: "local",
    pool: "codex",
    created_at: "2026-12-13T01:00:00Z",
    updated_at: "2026-12-13T01:01:00Z",
    usage_start: {
      pool: "codex", status: "ok", measured_at: "2026-12-13T01:00:00Z",
      weekly_remaining_pct: 80, short_remaining_pct: 90, granularity: "integer_percent"
    },
    usage_end: {
      pool: "codex", status: "ok", measured_at: "2026-12-13T01:01:00Z",
      weekly_remaining_pct: 80, short_remaining_pct: 89, granularity: "integer_percent"
    },
    usage_delta: {
      account_fp: "fp1", duration_seconds: 60,
      weekly_used_pct: 0, short_used_pct: 1, granularity: "integer_percent"
    }
  });
  assert(txt1.includes("codex: 週次 80% / 短期 90%"), txt1);
  assert(txt1.includes("並行ジョブや同一アカウントでの他利用を含む時間窓の差分"), txt1);
  assert(txt1.includes("1% 粒度のため 0% は 1% 未満の消費を含みます"), txt1);

  // Case 2: account mismatch suppressed delta
  const txt2 = await openJob({
    id: 11,
    request_id: "r2",
    title: "job11",
    status: "done",
    agent: "codex",
    host: "local",
    pool: "codex",
    created_at: "2026-12-13T01:00:00Z",
    updated_at: "2026-12-13T01:01:00Z",
    usage_start: { pool: "codex", status: "ok", measured_at: "2026-12-13T01:00:00Z", weekly_remaining_pct: 80 },
    usage_end: { pool: "codex", status: "ok", measured_at: "2026-12-13T01:01:00Z", weekly_remaining_pct: 50 },
    usage_delta: { duration_seconds: 60, reason: "account_mismatch" }
  });
  assert(txt2.includes("アカウント不一致"), txt2);

  // Case 3: running job with usage_start only
  const txt3 = await openJob({
    id: 12,
    request_id: "r3",
    title: "job12",
    status: "claimed",
    agent: "agy",
    host: "local",
    pool: "agy-gemini",
    created_at: "2026-12-13T01:00:00Z",
    updated_at: "2026-12-13T01:00:00Z",
    usage_start: { pool: "agy-gemini", status: "ok", measured_at: "2026-12-13T01:00:00Z", weekly_remaining_pct: 95.5 }
  });
  assert(txt3.includes("実行中・終了未測定"), txt3);

  // Case 4: cancelled job with usage_start only
  const txt4 = await openJob({
    id: 13,
    request_id: "r4",
    title: "job13",
    status: "cancelled",
    agent: "agy",
    host: "local",
    pool: "agy-gemini",
    created_at: "2026-12-13T01:00:00Z",
    updated_at: "2026-12-13T01:00:00Z",
    usage_start: { pool: "agy-gemini", status: "ok", measured_at: "2026-12-13T01:00:00Z", weekly_remaining_pct: 95.5 }
  });
  assert(txt4.includes("終了測定なし"), txt4);
  assert(!txt1.includes("計測不能") && !txt1.includes("重複区間あり"), txt1);
  assert(txt1.includes("週次 0% / 短期 1%"), txt1);

  // Case 5: unchanged window and overlapping jobs
  const txt5 = await openJob({
    id: 14, request_id: "r5", title: "job14", status: "done", agent: "codex", host: "local", pool: "codex",
    created_at: "2026-12-13T01:00:00Z", updated_at: "2026-12-13T01:01:00Z",
    usage_delta: {
      duration_seconds: 60, weekly_used_pct: 0, short_used_pct: 2, weekly_unchanged: true,
      overlap: { overlapped: true, job_ids: [2981, 2984], job_count: 23 }
    }
  });
  assert(txt5.includes("週次 計測不能（変化なし） / 短期 2%"), txt5);
  assert(txt5.includes("重複区間あり: #2981, #2984 ほか 21 件"), txt5);

  // Case 6: aggregation page
  const window = (status, count, extra) => Object.assign(
    { status: status, sample_count: count, unchanged_count: 1, skipped: {}, median: null, min: null, max: null }, extra);
  const txt6 = await openJob({
    report: {
      scanned_done_jobs: 9, measured_jobs: 4,
      groups: [{
        key: { step: "", agent: "codex", model: "m1", pool: "codex", effort: "high" }, job_count: 4,
        excluded: { retried: 1, not_comparable: 0, overlapped: 2 },
        weekly: window("ok", 3, { median: 2, min: 1, max: 4 }),
        short: window("unmeasurable", 2, { skipped: { reset_crossed: 1 } })
      }]
    }
  });
  for (const want of ["利用枠の消費", "チェーン外", "2% (1–4%)", "標本不足（2件）", "標本 3 / 変化なし 1",
    "reset_crossed 1", "再試行 1 / 比較不可 0 / 重複 2"]) {
    assert(txt6.includes(want), want + ": " + txt6);
  }
  const txt7 = await openJob({ report: { groups: [] } });
  assert(txt7.includes("usage_plugin を設定してください"), txt7);
  process.exit(0);
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command(nodeBin, "-e", script, assets)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node UI usage detail test failed: %v\n%s", err, string(out))
	}
}
