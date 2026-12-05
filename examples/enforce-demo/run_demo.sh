#!/usr/bin/env bash
# Demonstrate Quota Gate hold -> release under gate_mode: enforce, using a
# synthetic Schema v1 usage snapshot and the mock runtime adapter (no agent
# CLI is launched). The usage data is fabricated: never do this against a
# real deployment's usage file.
#
# Usage (from a repository clone, with the quota-fleet binary built or
# downloaded into the current directory):
#   examples/enforce-demo/run_demo.sh [path-to-quota-fleet-binary]
set -euo pipefail

BIN="${1:-./quota-fleet}"
REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
GEN="$REPO_ROOT/examples/usage-generator/generate_sample.py"
WORK="$(mktemp -d)"
SERVE_PID=""
trap 'kill "$SERVE_PID" 2>/dev/null || true; rm -rf "$WORK"' EXIT

cp "$BIN" "$WORK/quota-fleet"
cd "$WORK"

./quota-fleet init >/dev/null
python3 - <<'PY'
text = open("fleet.yaml").read()
text = text.replace('adapter: "ssh"', 'adapter: "mock"')
text += """
pools:
  demo-pool:
    applies_to: [{ agent: claude }]

quota:
  usage_file: "./usage.json"
  usage_format: "v1"
  stale_after: "45m"
  gate_mode: "enforce"
  gate_check_interval: "5s"
"""
open("fleet.yaml", "w").write(text)
PY
grep -q 'adapter: "mock"' fleet.yaml || {
  echo "error: runtime.adapter was not replaced with mock; aborting" >&2
  exit 1
}

token() {
  python3 - "$1" <<'PY'
import re, sys
t = open("fleet.yaml").read()
m = re.search(r"-\s*name:\s*" + sys.argv[1] + r"\s*\n\s*token:\s*\"?([^\s\"]+)", t)
print(m.group(1))
PY
}
export QUOTA_FLEET_TOKEN="$(token coordinator)"
WATCH_TOKEN="$(token watch)"

echo "== 1. Pool exhausted (weekly 0%, short 0%) =="
python3 "$GEN" --pool demo-pool --weekly 0 --short 0 --out ./usage.json
./quota-fleet gate check --config fleet.yaml --pool demo-pool | grep -E "decision|blocked_by"

./quota-fleet serve --config fleet.yaml > serve.log 2>&1 &
SERVE_PID=$!
sleep 3

echo "== 2. Register a job: the Gate holds it instead of failing it =="
./quota-fleet job create --title "enforce demo" --agent claude \
  --model claude-sonnet-5-5 --host local --pool demo-pool \
  --instructions "demo job"
./quota-fleet gate held --config fleet.yaml

echo "== 3. Pool recovers (weekly 80%, short 60%): the job is released =="
python3 "$GEN" --pool demo-pool --weekly 80 --short 60 --out ./usage.json
for i in $(seq 1 30); do
  if ./quota-fleet gate held --config fleet.yaml | grep -q "no held jobs"; then break; fi
  sleep 2
done
./quota-fleet gate held --config fleet.yaml

echo "== 4. The released job runs (mock adapter) and completes =="
STATUS=""
for i in $(seq 1 30); do
  STATUS="$(python3 - "$WATCH_TOKEN" <<'PY'
import json, sys, urllib.request
req = urllib.request.Request("http://127.0.0.1:8737/jobs/1",
                             headers={"Authorization": "Bearer " + sys.argv[1]})
print(json.load(urllib.request.urlopen(req)).get("status", ""))
PY
)"
  if [ "$STATUS" = "done" ] || [ "$STATUS" = "failed" ]; then break; fi
  sleep 2
done
echo "job #1 status: $STATUS"
[ "$STATUS" = "done" ] || {
  echo "error: demo job did not complete (status: $STATUS)" >&2
  exit 1
}
