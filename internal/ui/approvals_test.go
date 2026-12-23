package ui

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// A notification click refreshes an open approvals page without losing a typed comment.
func TestUIApprovalsRefreshWithNode(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available in PATH; skipping JS approvals test")
	}
	assets, err := filepath.Abs("assets")
	if err != nil {
		t.Fatal(err)
	}
	script := `
const assert = require("assert");
const path = require("path");
const dir = process.argv[1];
const listeners = [];
Object.defineProperty(globalThis, "navigator", { configurable: true, value: { language: "en-US", serviceWorker: {
  addEventListener: (type, fn) => { if (type === "message") listeners.push(fn); },
  getRegistration: async () => null,
  register: async () => { throw new Error("no worker"); }
} } });

class El {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.children = [];
    this.attrs = {};
    this.listeners = {};
    this.dataset = {};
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
  get textContent() { return this.children.map((c) => c.textContent).join(" "); }
}
globalThis.Node = El;
const storage = (init) => {
  const m = new Map(Object.entries(init || {}));
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k) };
};
const settle = async () => { for (let i = 0; i < 20; i++) await new Promise((r) => setImmediate(r)); };
const find = (node, tag) => node.tagName === tag ? [node] : (node.children || []).flatMap((c) => find(c, tag));

const run = (id, waiting) => ({ id, title: "title " + id, pending_approval: { gate: "publish_approval", seq: 2, round: 1,
  waiting_seconds: waiting, approver_available: true, rework_available: true } });
let runs = [];
const ids = {};
globalThis.localStorage = storage();
globalThis.sessionStorage = storage({ quota_fleet_auth_mode: "none" });
globalThis.history = { state: null, pushState() {}, replaceState() {} };
globalThis.location = new URL("http://ui.test/ui/approvals");
globalThis.window = { location: globalThis.location, addEventListener() {}, focus() {} };
globalThis.document = {
  documentElement: new El("html"),
  getElementById: (id) => id === "direction-switch" ? null : (ids[id] = ids[id] || new El("div")),
  createElement: (tag) => new El(tag),
  createTextNode: (text) => ({ textContent: text }),
  querySelector: () => null,
  querySelectorAll: () => [],
  addEventListener() {}
};
globalThis.fetch = async (url) => {
  let body = {};
  if (url === "/meta") body = { scopes: ["read", "approve"] };
  if (url.startsWith("/chains?")) body = { runs };
  return { ok: true, status: 200, text: async () => JSON.stringify(body) };
};
globalThis.__qfDirection = require(path.join(dir, "direction.js"));
for (const name of ["i18n.js", "notify.js", "app.js"]) require(path.join(dir, name));

(async () => {
  runs = [run("r1", 60)];
  await settle();
  const first = find(ids.app, "TEXTAREA");
  assert.strictEqual(first.length, 1, ids.app.textContent);
  first[0].value = "half typed";
  for (const fn of first[0].listeners.input) fn();

  runs = [run("r2", 0), run("r1", 600)];
  for (const fn of listeners) fn({ data: { type: "qf-refresh-approvals" } });
  await settle();
  const boxes = find(ids.app, "TEXTAREA");
  assert.deepStrictEqual(boxes.map((b) => b.value), ["", "half typed"]);
  assert.ok(ids.app.textContent.includes("title r2"), ids.app.textContent);
  assert.ok(ids.app.textContent.includes("10 min"), ids.app.textContent);
})().catch((err) => { console.error(err); process.exit(1); });
`
	if out, err := exec.Command(nodeBin, "-e", script, assets).CombinedOutput(); err != nil {
		t.Fatalf("approvals page: %v\n%s", err, out)
	}
}
