#!/usr/bin/env bash
# Smoke test: `bairav dashboard --control` on a k3d cluster, with the example
# agent (no model, so no download).
#
#   1. without the key from the terminal nothing can chat or stop an agent
#   2. chat reaches the agent, and the agent uses a tool
#   3. a call that needs a person waits in the middle of a chat; approving it
#      on the dashboard lets the answer through; the guards' log shows it
#   4. stop ends the agent's Pods, resume brings it back
#
# Run from the repo root with a `make dev` cluster up:
#   bash scripts/smoke-control.sh
set -euo pipefail
cd "$(dirname "$0")/.."
trap 'printf "\n\033[1;31mFAIL: line %s: %s\033[0m\n" "$LINENO" "$BASH_COMMAND"' ERR

step() { printf '\n\033[1;34m== %s\033[0m\n' "$*"; }
fail() { printf '\n\033[1;31mFAIL: %s\033[0m\n' "$*"; exit 1; }
NS=smoke-control
DASH=127.0.0.1:17778
T=$(mktemp -d)
PID=""
cleanup() {
  [ -z "$PID" ] || { kill "$PID" 2>/dev/null || true; wait "$PID" 2>/dev/null || true; }
  rm -rf "$T"
  [ -n "${KEEP:-}" ] || kubectl delete namespace $NS --wait=false >/dev/null 2>&1 || true
}
trap cleanup EXIT
wait_ready() { # kind name
  local p=""
  for _ in $(seq 1 60); do
    p=$(kubectl -n $NS get "$1" "$2" -o jsonpath='{.status.phase}' 2>/dev/null || true)
    [ "$p" = Ready ] && return 0; sleep 3
  done
  fail "$1 $2 not Ready (phase=$p); kubectl -n $NS describe $1 $2"
}
REF='"target":"k8s","namespace":"'$NS'","agent":"helper"'
api() { # path [body]
  local a=(-s -m 120 -H "X-Bairav-Key: $KEY")
  [ $# -lt 2 ] || a+=(-H 'Content-Type: application/json' -d "$2")
  curl "${a[@]}" "http://$DASH$1"
}
chat() { # text, already escaped for JSON
  api /api/chat '{'"$REF"',"messages":[{"role":"user","content":"'"$1"'"}]}'
}

step "1. build CLI + images, install CRDs/RBAC, restart operator"
make build-cli image-dlp image-operator image-mcp-echo image-chat-agent || fail "build"
kubectl apply -f operator/config/crd/bases/
kubectl create namespace bairav-system --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f operator/config/rbac/
kubectl apply -f operator/config/manager/
kubectl -n bairav-system rollout restart deploy/bairav-operator
kubectl -n bairav-system rollout status deploy/bairav-operator --timeout=120s || fail "operator did not come up"
kubectl delete namespace $NS --ignore-not-found --wait=true >/dev/null # left by an earlier run
kubectl create namespace $NS

step "2. an agent with a tool that needs a person"
bin/bairav skill deploy bairav/mcp-echo:v1 --target k8s --namespace $NS --name notes --wait=false
wait_ready skill notes
kubectl -n $NS create secret generic approvers --from-literal=token="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')" >/dev/null
bin/bairav agent deploy bairav/chat-agent:v1 --target k8s --namespace $NS --name helper --skill notes \
  --tool-approve "notes:save_note" --approver-secret approvers:token --approval-timeout 90s --wait=false
wait_ready agent helper

step "3. the dashboard is locked without its key"
bin/bairav dashboard --control --by smoke --no-docker --listen $DASH > "$T/dash" 2>&1 & PID=$!
for _ in $(seq 1 20); do grep -q 'key=' "$T/dash" && break; sleep 0.5; done
KEY=""
for p in chat agent approvals; do
  C=$(curl -s -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -d '{}' "http://$DASH/api/$p")
  [ "$C" = 401 ] || fail "/api/$p without the key: $C, want 401"
done
KEY=$(grep -o 'key=[0-9a-f]*' "$T/dash" | cut -d= -f2)
[ -n "$KEY" ] || fail "no link with a key: $(cat "$T/dash")"
echo "✓ locked"

step "4. chat"
GOT=$(chat 'call echo {\"text\": \"hello from the browser\"}')
[[ "$GOT" == *"hello from the browser"* ]] || fail "the agent should answer with what its tool said: $GOT"
echo "✓ $GOT"

step "5. a call waits for a person in the middle of a chat"
chat 'call save_note {\"text\": \"from the chat\"}' > "$T/answer" & TALK=$!
ID=""
for _ in $(seq 1 30); do
  ID=$(api /api/approvals | grep -o 'apr-[0-9a-f]*' | head -1 || true)
  [ -n "$ID" ] && break; sleep 1
done
[ -n "$ID" ] || fail "save_note should be waiting: $(api /api/approvals)"
[ ! -s "$T/answer" ] || fail "the agent answered before anyone approved: $(cat "$T/answer")"
api /api/approvals '{"namespace":"'$NS'","agent":"helper","id":"'"$ID"'","decision":"approve","reason":""}' | grep -q '"ok"' || fail "approve"
wait $TALK
grep -q "saved" "$T/answer" || fail "approved, so the note should be saved: $(cat "$T/answer")"
api "/api/activity?target=k8s&namespace=$NS&agent=helper" > "$T/activity"
grep -q "save_note" "$T/activity" || fail "the guards' log should show the call: $(cat "$T/activity")"
echo "✓ waited, approved, answered: $(cat "$T/answer")"

step "6. stop and resume"
api /api/agent '{'"$REF"',"action":"stop","reason":"smoke"}' | grep -q '"ok"' || fail "stop"
LEFT=$(kubectl -n $NS get pod -l orch.bairavs.com/agent=helper --no-headers 2>/dev/null | wc -l | tr -d ' ')
[ "$LEFT" = 0 ] || fail "$LEFT Pod(s) left after stop"
GOT=$(chat hello)
[[ "$GOT" == *'"error"'* ]] || fail "a stopped agent can't answer: $GOT"
api /api/agent '{'"$REF"',"action":"resume","reason":""}' | grep -q '"ok"' || fail "resume"
for _ in $(seq 1 30); do [ "$(kubectl -n $NS get agent helper -o jsonpath='{.status.phase}')" != Suspended ] && break; sleep 2; done
wait_ready agent helper
GOT=""
for _ in $(seq 1 10); do GOT=$(chat 'call echo {\"text\": \"back\"}'); [[ "$GOT" == *back* ]] && break; sleep 3; done
[[ "$GOT" == *back* ]] || fail "after resume the agent should answer: $GOT"
grep -q "stopping $NS/helper (by smoke)" "$T/dash" || fail "the terminal should show who stopped it: $(cat "$T/dash")"
echo "✓ stopped and resumed"

printf '\n\033[1;32mcontrol smoke: all checks passed\033[0m\n'
