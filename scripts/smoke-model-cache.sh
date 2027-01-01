#!/usr/bin/env bash
# Smoke test: weights on a volume (Model spec.cache) on a k3d cluster. A Pod
# that's deleted comes back without downloading, and the claim goes with the
# Model.
#
# Run from the repo root with a `make dev` cluster up:
#   bash scripts/smoke-model-cache.sh
set -euo pipefail
cd "$(dirname "$0")/.."
trap 'printf "\n\033[1;31mFAIL: line %s: %s\033[0m\n" "$LINENO" "$BASH_COMMAND"' ERR

step() { printf '\n\033[1;34m== %s\033[0m\n' "$*"; }
fail() { printf '\n\033[1;31mFAIL: %s\033[0m\n' "$*"; exit 1; }
NS=smoke-cache
REPO=Qwen/Qwen2.5-0.5B-Instruct-GGUF
cleanup() { [ -n "${KEEP:-}" ] || kubectl delete namespace $NS --wait=false >/dev/null 2>&1 || true; }
trap cleanup EXIT
condition() { kubectl -n $NS get model qwen -o jsonpath='{.status.conditions[?(@.type=="CacheReady")].'"$1"'}' 2>/dev/null || true; }
pod() { kubectl -n $NS get pod -l orch.bairavs.com/model=qwen --field-selector=status.phase=Running -o jsonpath='{.items[-1:].metadata.name}'; }

step "1. build CLI + images, install CRDs/RBAC, restart operator"
make build-cli image-serving image-operator || fail "build"
kubectl apply -f operator/config/crd/bases/
kubectl create namespace bairav-system --dry-run=client -o yaml | kubectl apply -f -
kubectl apply -f operator/config/rbac/
kubectl apply -f operator/config/manager/
kubectl -n bairav-system rollout restart deploy/bairav-operator
kubectl -n bairav-system rollout status deploy/bairav-operator --timeout=120s || fail "operator did not come up"

step "2. deploy with --cache auto"
bin/bairav model deploy $REPO --target k8s --namespace $NS --name qwen --cache auto --timeout 15m || fail "deploy"
for _ in $(seq 1 15); do [ "$(condition status)" = True ] && break; sleep 2; done
echo "condition: $(condition message)"
[ "$(condition status)" = True ] || fail "CacheReady should be True"
kubectl -n $NS get pvc qwen-models
P1=$(pod)
kubectl -n $NS logs "$P1" -c serving | grep "pulling" || fail "the first Pod downloads the model"

step "3. delete the Pod: the next one serves from the volume"
kubectl -n $NS delete pod "$P1" --wait=true >/dev/null
kubectl -n $NS rollout status deploy/qwen --timeout=300s || fail "no new Pod"
P2=$(pod)
[ -n "$P2" ] && [ "$P2" != "$P1" ] || fail "expected a new Pod, got '$P2'"
LOG=$(kubectl -n $NS logs "$P2" -c serving)
grep -q "pulling" <<<"$LOG" && fail "the second Pod downloaded the model again"
grep "launching llama-server" <<<"$LOG" || fail "not serving: $(tail -5 <<<"$LOG")"
echo "✓ no download"

step "4. undeploy: the claim goes with the Model"
bin/bairav model undeploy qwen --target k8s --namespace $NS --force || fail "undeploy"
for _ in $(seq 1 30); do kubectl -n $NS get pvc qwen-models >/dev/null 2>&1 || break; sleep 2; done
kubectl -n $NS get pvc qwen-models >/dev/null 2>&1 && fail "the claim is still there"
echo "✓ claim gone"

printf '\n\033[1;32mmodel cache smoke: all checks passed\033[0m\n'
