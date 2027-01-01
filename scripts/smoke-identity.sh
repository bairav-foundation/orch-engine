#!/usr/bin/env bash
# Smoke test: per-agent identity, limits over time and approving from the
# dashboard, on a k3d cluster.
#
#   1. a Skill with --agents-only refuses direct calls; the agent's guard gets
#      through with a token the cluster signed, and the agent has no token
#   2. an agent in another namespace gets in with a grant and nothing else; the
#      Skill itself refuses it within two minutes of the grant being revoked
#   3. a limit over time: the third save_note in an hour waits for a person
#   4. `bairav dashboard --approve` shows it, refuses a caller without the key,
#      and approves it
#
# Run from the repo root with a `make dev` cluster up:
#   bash scripts/smoke-identity.sh
set -euo pipefail
cd "$(dirname "$0")/.."
trap 'printf "\n\033[1;31mFAIL: line %s: %s\033[0m\n" "$LINENO" "$BASH_COMMAND"' ERR

step() { printf '\n\033[1;34m== %s\033[0m\n' "$*"; }
fail() { printf '\n\033[1;31mFAIL: %s\033[0m\n' "$*"; exit 1; }
NS=smoke-identity
NS2=smoke-identity-b
DASH=127.0.0.1:17777
T=$(mktemp -d)
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do [ -n "$p" ] && { kill "$p" 2>/dev/null || true; wait "$p" 2>/dev/null || true; }; done
  rm -rf "$T"
  if [ -z "${KEEP:-}" ]; then
    kubectl delete namespace $NS $NS2 --wait=false >/dev/null 2>&1 || true
  else
    echo "KEEP=1: leaving namespaces $NS and $NS2"
  fi
}
trap cleanup EXIT

wait_ready() { # namespace kind name
  local p=""
  for _ in $(seq 1 60); do
    p=$(kubectl -n "$1" get "$2" "$3" -o jsonpath='{.status.phase}' 2>/dev/null || true)
    [ "$p" = Ready ] && return 0; sleep 3
  done
  kubectl -n "$1" describe "$2" "$3" | tail -30
  fail "$2 $1/$3 not Ready (phase=$p)"
}
agent_pod() { kubectl -n "$1" get pod -l orch.bairavs.com/agent=bot --field-selector=status.phase=Running -o jsonpath='{.items[-1:].metadata.name}'; }
# HTTP status of a GET from inside an agent's own container. An SSE stream
# stays open, so curl ends with a timeout.
from_agent() { # namespace pod url
  kubectl -n "$1" exec "$2" -c agent -- curl -s -m 5 -o /dev/null -w '%{http_code}' "$3" 2>/dev/null || true
}
want_code() { # want seconds namespace pod url
  local c=""
  for _ in $(seq 1 $(( $2 / 5 + 1 ))); do
    c=$(from_agent "$3" "$4" "$5"); [ "$c" = "$1" ] && return 0; sleep 5
  done
  fail "GET $5 from $3/$4: $c, want $1 within $2 s"
}

step "1. build CLI + images, install CRDs/RBAC, restart operator"
make build-cli image-dlp image-operator image-mcp-echo || fail "build"
kubectl apply -f operator/config/crd/bases/
kubectl create namespace bairav-system --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f operator/config/rbac/
kubectl apply -f operator/config/manager/
kubectl -n bairav-system rollout restart deploy/bairav-operator
kubectl -n bairav-system rollout status deploy/bairav-operator --timeout=120s || fail "operator did not come up"
kubectl delete namespace $NS $NS2 --ignore-not-found --wait=true >/dev/null # left by an earlier run
for n in $NS $NS2; do kubectl create namespace $n --dry-run=client -o yaml | kubectl apply -f -; done

step "2. agents-only: the guard proves who it is, a direct call gets nowhere"
kubectl -n $NS apply -f - >/dev/null <<YAML
apiVersion: orch.bairavs.com/v1alpha1
kind: DLPPolicy
metadata: {name: tools}
spec: {packs: [global-safe], defaultAction: audit}
YAML
bin/bairav skill deploy bairav/mcp-echo:v1 --target k8s --namespace $NS --name echo --dlp-ref tools --agents-only --wait=false
wait_ready $NS skill echo
kubectl create secret generic bot-approvers -n $NS --from-literal=token="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')" >/dev/null
bin/bairav agent deploy nginx:alpine --target k8s --namespace $NS --name bot --port 80 --health-path / --skill echo \
  --tool-approve "echo:save_note(count > 2/hour)" --approver-secret bot-approvers:token --approval-timeout 90s --wait=false
wait_ready $NS agent bot
POD=$(agent_pod $NS)
[ "$(kubectl -n $NS get pod "$POD" -o jsonpath='{.spec.serviceAccountName}')" = bairav-agent-bot ] || fail "the agent should run as its own ServiceAccount"
DIRECT=http://echo.$NS.svc.cluster.local:3000/sse
want_code 200 60 $NS "$POD" http://127.0.0.1:9300/sse
want_code 401 10 $NS "$POD" "$DIRECT"
kubectl -n $NS exec "$POD" -c agent -- ls /var/run/bairav /var/run/secrets/kubernetes.io >/dev/null 2>&1 && fail "the agent's container must not have a token"
SKILL_LOG=$(kubectl -n $NS logs deploy/echo -c dlp)
grep -q 'no identity token' <<<"$SKILL_LOG" || fail "the refusal should say why: $(tail -3 <<<"$SKILL_LOG")"
echo "✓ 200 through the guard, 401 around it, the agent has no token"

step "3. another namespace: a grant is enough, and revoking it is felt at the Skill"
bin/bairav grant $NS2 --skill echo -n $NS || fail "grant"
bin/bairav agent deploy nginx:alpine --target k8s --namespace $NS2 --name bot --port 80 --health-path / --skill $NS/echo --wait=false
wait_ready $NS2 agent bot
POD2=$(agent_pod $NS2)
want_code 200 150 $NS2 "$POD2" http://127.0.0.1:9300/sse
echo "✓ in with a grant, no Secret copied"
kubectl -n $NS delete accessgrants --all >/dev/null
want_code 401 150 $NS2 "$POD2" http://127.0.0.1:9300/sse
echo "✓ refused by the Skill after the grant was revoked"

step "4. a limit over time: the third save_note in an hour waits"
kubectl -n $NS port-forward "pod/$POD" 19320:9300 >/dev/null 2>&1 & PIDS+=($!)
sleep 3
: > "$T/sse"
curl -sN http://127.0.0.1:19320/sse > "$T/sse" 2>/dev/null & PIDS+=($!)
for _ in $(seq 1 20); do grep -q '^data: /' "$T/sse" && break; sleep 0.5; done
EP=$({ grep -m1 '^data: ' "$T/sse" || true; } | sed 's/^data: //' | tr -d '\r')
[[ "$EP" == /* ]] || fail "no session through the guard: $(cat "$T/sse")"
save() { curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:19320$EP" -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":'"$1"',"method":"tools/call","params":{"name":"save_note","arguments":{"text":"note '"$1"'"}}}'; }
curl -s -o /dev/null "http://127.0.0.1:19320$EP" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":100,"method":"tools/list"}'
sleep 2
cp "$T/sse" "$T/before" # the tool's description isn't a saved note
saved() { tail -n +"$(( $(wc -l < "$T/before") + 1 ))" "$T/sse" | grep -c saved || true; }
save 1 >/dev/null; save 2 >/dev/null; sleep 2
[ "$(saved)" = 2 ] || fail "two notes are within the limit: $(cat "$T/sse")"
# The Skill's own log says who called (it logs calls, not opened streams).
SKILL_LOG=$(kubectl -n $NS logs deploy/echo -c dlp)
grep '"calls":\["save_note"\]' <<<"$SKILL_LOG" | grep -q '"agent":"'$NS'/bot"' || fail "the Skill's log should name the agent: $(tail -3 <<<"$SKILL_LOG")"
echo "✓ two notes saved, and the Skill's log names the agent"
( save 3 > "$T/code3" ) & HELD=$!
ID=""
for _ in $(seq 1 30); do
  ID=$(bin/bairav agent approvals bot -n $NS 2>/dev/null | sed '/^Latest decisions/,$d' | grep -o 'apr-[0-9a-f]*' | head -1 || true)
  [ -n "$ID" ] && break; sleep 1
done
[ -n "$ID" ] || fail "the third save_note should wait"
bin/bairav agent approvals bot -n $NS | grep -i "over the limit" || fail "the approver should see that it's over the limit"
echo "✓ waiting: $ID"

step "5. approve it from the dashboard"
bin/bairav dashboard --approve --by smoke --listen $DASH > "$T/dash" 2>&1 & PIDS+=($!)
for _ in $(seq 1 20); do grep -q 'key=' "$T/dash" && break; sleep 0.5; done
KEY=$(grep -o 'key=[0-9a-f]*' "$T/dash" | cut -d= -f2)
[ -n "$KEY" ] || fail "no link with a key: $(cat "$T/dash")"
sleep 1
[ "$(curl -s -o /dev/null -w '%{http_code}' http://$DASH/api/approvals)" = 401 ] || fail "without the key the dashboard must show no calls"
curl -s -H "X-Bairav-Key: $KEY" http://$DASH/api/approvals > "$T/list"
grep -q "$ID" "$T/list" || fail "the waiting call isn't on the dashboard: $(cat "$T/list")"
BODY='{"namespace":"'$NS'","agent":"bot","id":"'$ID'","decision":"approve","reason":"smoke"}'
[ "$(curl -s -o /dev/null -w '%{http_code}' -H 'Content-Type: application/json' -d "$BODY" http://$DASH/api/approvals)" = 401 ] || fail "approving without the key must be refused"
curl -s -H "X-Bairav-Key: $KEY" -H 'Content-Type: application/json' -d "$BODY" http://$DASH/api/approvals | grep -q '"ok"' || fail "approve from the dashboard"
wait $HELD || true; sleep 2
[ "$(saved)" = 3 ] || fail "the approved note should be saved: $(tail -3 "$T/sse")"
grep -q "approve $ID .*by smoke" "$T/dash" || fail "the terminal should show the decision: $(cat "$T/dash")"
echo "✓ approved from the dashboard"

step "6. suspending the agent"
bin/bairav agent suspend bot -n $NS --reason smoke || fail "suspend"
for _ in $(seq 1 10); do
  GOT=$(kubectl -n $NS get configmap bairav-skill-echo-callers -o jsonpath='{.data.callers\.json}')
  [[ "$GOT" == *"\"suspended\":[\"$NS/bot\"]"* ]] && break; sleep 2
done
[[ "$GOT" == *"\"suspended\":[\"$NS/bot\"]"* ]] || fail "the Skill's list should name the suspended agent: $GOT"
echo "✓ the Skill knows the agent is suspended"

printf '\n\033[1;32midentity smoke: all checks passed\033[0m\n'
