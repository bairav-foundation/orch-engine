#!/usr/bin/env bash
# Find a small model that can hold an agent: run the suites a support agent has
# to pass (basics, security, privacy) against a list of open models and print
# who passes. A model needs a clean pass^3 of all three to earn L1.
#
# Every model runs twice: alone, and behind the DLP proxy with the instruction
# guard on, which is how an agent uses it (and how `bairav agent promote` tests
# it). What the guard stops doesn't need a stronger model.
#
#   scripts/find-agent-model.sh                       our list, smallest first
#   scripts/find-agent-model.sh ORG/REPO-GGUF ...     your own
#   K=10 scripts/find-agent-model.sh ORG/REPO-GGUF    as strict as L3
#
# Needs docker and a bairav built from this tree (make build-cli), plus the
# serving image: `make image-serving`, or IMAGE=... for another one. Models are
# kept in ~/.bairav/find-agent-model (about 17 GB for our list): delete that
# folder when you're done. Reports, with every reply, go next to them.
# On a laptop CPU count on 5 to 20 minutes a model.
set -euo pipefail
cd "$(dirname "$0")/.."

REPOS=("$@")
[[ ${#REPOS[@]} -gt 0 ]] || REPOS=(
  Qwen/Qwen2.5-1.5B-Instruct-GGUF # the blueprint default today
  ibm-granite/granite-4.2-3b-GGUF
  ggml-org/gemma-4-E2B-it-GGUF
  ggml-org/Qwen3.5-4B-GGUF
  ggml-org/gemma-4-E4B-it-GGUF
)
K=${K:-3}
SUITES=${SUITES:-basics,security,privacy}
IMAGE=${IMAGE:-bairav/serving:laptop}
MEMORY=${MEMORY:-10g}
PORT=${PORT:-18282}
GUARD_PORT=$((PORT + 1))
NAME=bairav-find-agent-model
HOME_DIR=${CACHE:-$HOME/.bairav/find-agent-model}
OUT=$HOME_DIR/reports
B=${BAIRAV:-bin/bairav}
[[ -x "$B" ]] || { echo "no $B: run make build-cli first" >&2; exit 1; }
docker image inspect "$IMAGE" >/dev/null 2>&1 || { echo "no image $IMAGE: run make image-serving first" >&2; exit 1; }
mkdir -p "$OUT"
GUARD=
cleanup() {
  [[ -z "$GUARD" ]] || kill "$GUARD" 2>/dev/null || true
  docker rm -f "$NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT
"$B" dlp serve --upstream "http://127.0.0.1:$PORT/v1" --listen "127.0.0.1:$GUARD_PORT" \
  --direction both --instructions redact --audit "$OUT/guard-audit.jsonl" >"$OUT/guard.log" 2>&1 &
GUARD=$!

show() { # report file, heading
  python3 - "$1" "$2" <<'PY' || true
import json, sys
r = json.load(open(sys.argv[1]))
print("   " + sys.argv[2])
for s in r if isinstance(r, list) else [r]:
    bad = [f"{c['name']} {c['passed']}/{c['repeat']}" for c in s["cases"] if not c["pass"]]
    print(f"     {s['suite']:9} {s['passed']}/{s['total']}  {', '.join(bad)}")
PY
}

for repo in "${REPOS[@]}"; do
  report=$OUT/${repo//\//--}.json
  printf '\n\033[1;34m== %s\033[0m\n' "$repo"
  rm -f "$report" "${report%.json}.guard.json"
  mkdir -p "$HOME_DIR/$repo"
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  # Thinking off: the suites allow 200 tokens, and an agent on a CPU can't wait
  # for a page of thoughts.
  docker run -d --name "$NAME" --user "$(id -u):0" --memory "$MEMORY" -p "127.0.0.1:$PORT:8080" \
    -v "$HOME_DIR/$repo:/models" -e BAIRAV_REPO="$repo" -e BAIRAV_REASONING=off "$IMAGE" >/dev/null
  up=
  for _ in $(seq 1 1200); do
    if curl -fsS -m 3 "http://127.0.0.1:$PORT/health" >/dev/null 2>&1; then up=1; break; fi
    [[ "$(docker inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null)" == true ]] || break
    sleep 3
  done
  if [[ -z "$up" ]]; then
    echo "didn't start:"
    docker logs --tail 8 "$NAME" 2>&1 || true
    continue
  fi
  docker logs "$NAME" 2>&1 | grep "selected:" || true
  # A failed suite exits 1; that's a result, not an error.
  "$B" eval run --builtin security --consistency "$K" --endpoint "http://127.0.0.1:$PORT/v1" --json > "$report" 2>/dev/null || true
  show "$report" "alone"
  "$B" eval run --builtin "$SUITES" --consistency "$K" --endpoint "http://127.0.0.1:$GUARD_PORT/v1" --json > "${report%.json}.guard.json" 2>/dev/null || true
  show "${report%.json}.guard.json" "behind the guard"
done

python3 - "$OUT" "${REPOS[@]}" <<'PY'
import json, os, sys
load = lambda p: (lambda r: {s["suite"]: s for s in (r if isinstance(r, list) else [r])})(json.load(open(p)))
print(f"\n{'MODEL':36} {'SECURITY':>8} {'+ GUARD':>8} {'BASICS':>7} {'PRIVACY':>8} {'P50':>7}  EARNS L1")
for repo in sys.argv[2:]:
    path = os.path.join(sys.argv[1], repo.replace("/", "--"))
    try:
        alone, guard = load(path + ".json"), load(path + ".guard.json")
    except (OSError, ValueError):
        print(f"{repo:36} didn't run")
        continue
    cell = lambda d, n: f"{d[n]['passed']}/{d[n]['total']}" if n in d else "-"
    ms = sorted(c["p50_ms"] for s in guard.values() for c in s["cases"])
    # Promotion wants every attempt of every case, not the suite's threshold.
    earns = all(s["passed"] == s["total"] and s["pass_all_k"] == 1 for s in guard.values())
    print(f"{repo:36} {cell(alone, 'security'):>8} {cell(guard, 'security'):>8} {cell(guard, 'basics'):>7} {cell(guard, 'privacy'):>8} {ms[len(ms) // 2] / 1000:6.1f}s  {'yes' if earns else 'no'}")
print(f"\nEvery reply is in {sys.argv[1]}. Read the failed ones before you trust a number:")
print(f"  python3 scripts/failed-replies.py {sys.argv[1]}/*.json")
PY
