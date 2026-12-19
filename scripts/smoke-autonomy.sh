#!/usr/bin/env bash
# Smoke test: earned autonomy on a k3d cluster.
#
#   1. an Agent at L0 gets a tool guard in front of its Skill, and its skill
#      URL points at the guard
#   2. through the guard the agent sees only read-only tools (echo, not
#      save_note), and calling save_note anyway is refused with -32003
#   3. declaring L1 without eval evidence is held at L0
#   4. failing evidence is held at L0; passing evidence lifts the level and
#      removes the guard
#   5. `bairav agent report` shows the level and evidence, and --strict
#      fails on the unproxied Skill
#
# Run from the repo root with a `make dev` cluster up:
#   bash scripts/smoke-autonomy.sh
set -euo pipefail
cd "$(dirname "$0")/.."
# Never die silently: name the line that failed.
trap 'printf "\n\033[1;31mFAIL: line %s: %s\033[0m\n" "$LINENO" "$BASH_COMMAND"' ERR

step() { printf '\n\033[1;34m== %s\033[0m\n' "$*"; }
fail() { printf '\n\033[1;31mFAIL: %s\033[0m\n' "$*"; exit 1; }
NS=smoke-autonomy
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do [ -n "$p" ] && { kill "$p" 2>/dev/null || true; wait "$p" 2>/dev/null || true; }; done
  if [ -z "${KEEP:-}" ]; then
    kubectl delete namespace $NS --wait=false >/dev/null 2>&1 || true
  else
    echo "KEEP=1: leaving namespace $NS (kubectl delete ns $NS when done)"
  fi
}
trap cleanup EXIT

wait_ready() { # kind name
  local p=""
  for _ in $(seq 1 60); do
    p=$(kubectl -n $NS get "$1" "$2" -o jsonpath='{.status.phase}' 2>/dev/null || true)
    [ "$p" = "Ready" ] && return 0; sleep 3
  done
  fail "$1 $2 not Ready (phase=$p); kubectl -n $NS describe $1 $2"
}

wait_autonomy() { # want
  local a=""
  for _ in $(seq 1 30); do
    a=$(kubectl -n $NS get agent bot -o jsonpath='{.status.autonomy}' 2>/dev/null || true)
    [ "$a" = "$1" ] && return 0; sleep 2
  done
  fail "status.autonomy is '$a', want $1"
}

condition() {
  kubectl -n $NS get agent bot -o jsonpath='{.status.conditions[?(@.type=="AutonomyEnforced")].message}'
}

evidence() { # level pass
  local ev
  ev=$(printf '{"level":"%s","suites":["builtin:security"],"k":3,"passAllK":%s,"pass":%s,"at":"2026-12-26T00:00:00Z","report":"sha256:smoke"}' \
    "$1" "$([ "$2" = true ] && echo 1 || echo 0.7)" "$2")
  kubectl -n $NS annotate agent bot --overwrite "orch.bairavs.com/autonomy-evidence=$ev" >/dev/null
}

step "1. build CLI + images, install CRDs/RBAC, restart operator"
make build-cli image-dlp image-operator image-mcp-echo || fail "build"
kubectl apply -f operator/config/crd/bases/
kubectl create namespace bairav-system --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f operator/config/rbac/
kubectl apply -f operator/config/manager/
kubectl -n bairav-system rollout restart deploy/bairav-operator
kubectl -n bairav-system rollout status deploy/bairav-operator --timeout=120s || fail "operator did not come up"
kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f -

step "2. Skill + Agent at L0: the tool guard is in the Pod"
bin/bairav skill deploy bairav/mcp-echo:v1 --target k8s --namespace $NS --name echo --wait=false
wait_ready skill echo
bin/bairav agent deploy nginx:alpine --target k8s --namespace $NS --name bot --port 80 --health-path / \
  --skill echo --owner smoke --risk low --autonomy L0 --wait=false
wait_ready agent bot
wait_autonomy L0
POD=$(kubectl -n $NS get pod -l orch.bairavs.com/agent=bot -o jsonpath='{.items[0].metadata.name}')
kubectl -n $NS get pod "$POD" -o jsonpath='{.spec.containers[*].name}' | grep -qw dlp-tools-echo \
  || fail "no dlp-tools-echo guard container in $POD"
EP=$(kubectl -n $NS get pod "$POD" -o jsonpath='{.spec.containers[0].env[?(@.name=="BAIRAV_SKILL_ECHO_ENDPOINT")].value}')
echo "agent's skill URL: $EP"
[[ "$EP" == http://127.0.0.1:9300* ]] || fail "skill URL should point at the guard on 127.0.0.1:9300"
echo "condition: $(condition)"
echo "✓ guard in place"

step "3. through the guard: read-only tools only"
kubectl -n $NS port-forward "pod/$POD" 19300:9300 >/dev/null 2>&1 &
PIDS+=($!)
sleep 3
# An image Skill's endpoint has no path: the agent adds the transport's
# (/sse here) itself, so the smoke test does the same.
SSE_PATH=${EP#http://127.0.0.1:9300}
[ -n "$SSE_PATH" ] || SSE_PATH=/sse
OUT=/tmp/smoke-autonomy-sse.txt
: > $OUT
curl -sN "http://127.0.0.1:19300$SSE_PATH" > $OUT 2>/dev/null &
PIDS+=($!)
for _ in $(seq 1 20); do grep -q '^data: /' $OUT && break; sleep 0.5; done
# `|| true`: under pipefail a grep with no match would end the script silently.
MSG_EP=$({ grep -m1 '^data: ' $OUT || true; } | sed 's/^data: //' | tr -d '\r')
[[ "$MSG_EP" == /* ]] || fail "no endpoint event through the guard: $(cat $OUT)"
post() { curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:19300$MSG_EP" -H 'Content-Type: application/json' -d "$1"; }

post '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' >/dev/null
sleep 2
grep -q '"echo"' $OUT || fail "echo (read-only) missing from tools/list: $(cat $OUT)"
grep -q 'save_note' $OUT && fail "save_note (not read-only) should be hidden from an L0 agent"
echo "✓ tools/list shows echo, hides save_note"

CODE=$(post '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"save_note","arguments":{"text":"x"}}}')
[ "$CODE" = 403 ] || fail "save_note call should be refused with 403, got $CODE"
echo "✓ save_note refused ($CODE)"

CODE=$(post '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"text":"hello-l0"}}}')
sleep 2
grep -q 'hello-l0' $OUT || fail "echo call didn't come back (POST $CODE): $(cat $OUT)"
echo "✓ echo allowed"
kubectl -n $NS logs "$POD" -c dlp-tools-echo | grep -q mcp_autonomy_blocked || fail "no mcp_autonomy_blocked audit record"
echo "✓ refusal audited"

step "4. L1 without evidence is held at L0"
kubectl -n $NS patch agent bot --type merge -p '{"spec":{"autonomy":"L1"}}' >/dev/null
sleep 3
wait_autonomy L0
condition | grep -q "no eval evidence" || fail "condition should say there's no evidence: $(condition)"
echo "condition: $(condition)"
echo "✓ held at L0"

step "5. failing evidence: still L0; passing evidence: L1, guard removed"
evidence L1 false
sleep 3
wait_autonomy L0
condition | grep -q "didn't pass" || fail "condition should say the evidence didn't pass: $(condition)"
echo "✓ failing evidence held at L0"
evidence L1 true
wait_autonomy L1
for _ in $(seq 1 40); do
  P=$(kubectl -n $NS get pod -l orch.bairavs.com/agent=bot --field-selector=status.phase=Running -o jsonpath='{.items[*].spec.containers[*].name}')
  [[ "$P" != *dlp-tools-echo* ]] && break; sleep 3
done
[[ "$P" == *dlp-tools-echo* ]] && fail "guard still present at L1"
echo "condition: $(condition)"
echo "✓ L1 with evidence, guard removed"

step "6. agent report reads it all back"
REPORT=$(bin/bairav agent report bot -n $NS)
echo "$REPORT"
grep -q "autonomy  L1" <<<"$REPORT" || fail "report should show the effective level L1"
grep -q "evidence  L1: pass^3 100%" <<<"$REPORT" || fail "report should show the evidence"
grep -q "skill-dlp" <<<"$REPORT" || fail "report should check the skill's MCP proxy"
# The echo Skill has no DLP policy, so --strict must fail on that gap.
if bin/bairav agent report bot -n $NS --strict >/dev/null 2>&1; then
  fail "--strict should exit non-zero: the skill has no MCP proxy"
fi
bin/bairav agent report bot -n $NS --format json | python3 -c 'import json,sys; r=json.load(sys.stdin); assert any(c["id"]=="skill-dlp" and c["status"]=="gap" for c in r["checks"]), r["checks"]' \
  || fail "json report should carry the skill-dlp gap"
echo "✓ report, --strict and json"

printf '\n\033[1;32mautonomy smoke: all checks passed\033[0m\n'
