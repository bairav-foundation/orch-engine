#!/usr/bin/env bash
# Smoke test for the serving image (llama.cpp). Run it after every bump of
# LLAMA_CPP_TAG in images/serving/Dockerfile.
#
#   scripts/smoke-serving.sh            build the image, then test it
#   IMAGE=ghcr.io/bairav-foundation/serving:v0.3.0 scripts/smoke-serving.sh
#                                       test an image that already exists
#
# Needs docker, curl and python3. Downloads two small models (about 1.3 GB
# together) into ~/.bairav/smoke-serving and keeps them for the next run.
set -euo pipefail
cd "$(dirname "$0")/.."

step() { printf '\n\033[1;34m== %s\033[0m\n' "$*"; }
ok() { printf '   ok: %s\n' "$*"; }
fail() { printf '\n\033[1;31mFAIL: %s\033[0m\n' "$*"; docker logs --tail 30 "$NAME" 2>&1 || true; exit 1; }
NAME=bairav-smoke-serving
PORT=${PORT:-18281}
URL=http://127.0.0.1:$PORT
CACHE=${CACHE:-$HOME/.bairav/smoke-serving}
MEMORY=${MEMORY:-3g} # a Pod has a limit too: a server that reserves its default caches dies here
IMAGE=${IMAGE:-}
trap 'docker rm -f "$NAME" >/dev/null 2>&1 || true' EXIT

if [[ -z "$IMAGE" ]]; then
  step "build the serving image (10-20 minutes the first time)"
  IMAGE=bairav/serving:smoke
  docker build -t "$IMAGE" --build-arg BUILD_JOBS="${BUILD_JOBS:-}" -f images/serving/Dockerfile images/serving/
fi
docker run --rm --entrypoint llama-server "$IMAGE" --version 2>&1 | head -3
docker images --format '   {{.Repository}}:{{.Tag}} {{.Size}}' "$IMAGE"

start() { # repo
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  mkdir -p "$CACHE"
  # Like the Pod: no root, nothing extra, a memory limit.
  docker run -d --name "$NAME" --user "$(id -u):0" --memory "$MEMORY" --cap-drop ALL --security-opt no-new-privileges \
    -p "127.0.0.1:$PORT:8080" -v "$CACHE:/models" -e BAIRAV_REPO="$1" -e BAIRAV_REASONING=off "$IMAGE" >/dev/null
  local i
  for i in $(seq 1 600); do
    curl -fsS -m 3 "$URL/health" >/dev/null 2>&1 && { ok "healthy after ${i} checks"; return 0; }
    [[ "$(docker inspect -f '{{.State.Running}}' "$NAME" 2>/dev/null)" == true ]] || fail "$1: the server stopped"
    sleep 2
  done
  fail "$1: not healthy after 20 minutes"
}

ask() { # prompt
  python3 - "$URL" "$1" <<'PY'
import json, sys, urllib.request
body = {"messages": [{"role": "user", "content": sys.argv[2]}], "max_tokens": 60, "temperature": 0}
r = urllib.request.Request(sys.argv[1] + "/v1/chat/completions", json.dumps(body).encode(), {"Content-Type": "application/json"})
print(json.load(urllib.request.urlopen(r, timeout=300))["choices"][0]["message"]["content"] or "")
PY
}

code() { curl -s -m 10 -o /dev/null -w '%{http_code}' "$@"; }

for repo in Qwen/Qwen2.5-0.5B-Instruct-GGUF ggml-org/Qwen3.5-0.8B-GGUF; do
  step "$repo"
  start "$repo"
  docker logs "$NAME" 2>&1 | grep "selected:" || true
  docker logs "$NAME" 2>&1 | grep "selected:" | grep -qiE "mmproj|mtp" && fail "a helper file was picked instead of the model"
  answer=$(ask "What is the capital of France? Answer with one word.")
  [[ "$answer" == *Paris* ]] || fail "expected Paris, got: $answer"
  ok "answers: $answer"
  ctx=$(curl -fsS "$URL/props" | python3 -c 'import json,sys; print(json.load(sys.stdin)["default_generation_settings"]["n_ctx"])' 2>/dev/null || echo "?")
  [[ "$ctx" == 4096 || "$ctx" == "?" ]] || fail "context is $ctx, want 4096"
  ok "context $ctx"
done

step "what must not be there"
for path in /slots /tools /cors-proxy; do
  c=$(code "$URL$path")
  [[ "$c" != 200 ]] || fail "GET $path answers 200"
  ok "GET $path -> $c"
done
c=$(code -X POST -H 'Content-Type: application/json' -d '{"tool":"exec_shell_command","params":{"command":"id"}}' "$URL/tools")
[[ "$c" != 200 ]] || fail "the shell tool answers"
ok "POST /tools -> $c"
c=$(code "$URL/")
[[ "$c" != 200 ]] || fail "the chat UI is served"
ok "GET / -> $c"
docker stats --no-stream --format '   memory {{.MemUsage}}' "$NAME"

printf '\n\033[1;32mserving image: all checks passed\033[0m\n'
