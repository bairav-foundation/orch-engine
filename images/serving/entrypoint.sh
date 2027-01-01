#!/usr/bin/env bash
# bairav-serve — container entrypoint for bairav/serving:laptop.
#
# Pulls the GGUF on first boot if missing, then exec's llama-server with the
# right flags. Designed to run inside a K8s Pod created by the BAIRAVS operator.
#
# Required env:
#   BAIRAV_REPO    — Hugging Face repo, e.g. "Qwen/Qwen2.5-0.5B-Instruct-GGUF"
#
# Optional env:
#   BAIRAV_FILE         — file path inside the repo (default: the Q4_K_M
#                         file, or the smallest model file)
#   BAIRAV_REVISION     — branch, tag or commit to pull from (default: main)
#   BAIRAV_SHA256       — expected SHA-256 of the file; a download or cached
#                         copy that doesn't match is deleted and the Pod stops
#   BAIRAV_PORT         — bind port (default 8080)
#   BAIRAV_HOST         — bind address (default 0.0.0.0)
#   BAIRAV_CTX_SIZE     — context window in tokens (default: 4096)
#   BAIRAV_PARALLEL     — requests served at once; they share the context
#                         window's memory (default: 1)
#   BAIRAV_REASONING    — on | off | auto: let the model think before it answers
#                         (default: auto, what the model's chat template says)
#   BAIRAV_MODELS_DIR   — cache dir (default /models)
#   BAIRAV_CACHE_ROOT   — set when the cache is a volume that outlives the Pod
#                         (spec.cache): models in other REPO@REVISION
#                         directories under it are deleted, oldest first, when
#                         there's no room for a download
#   BAIRAV_CACHE_KEEP_LAST — 1: never delete the most recently used of those;
#                         an old Pod may still be serving it
#   HF_TOKEN            — HF access token for gated/private repos

set -euo pipefail

: "${BAIRAV_REPO:?BAIRAV_REPO env var required}"
: "${BAIRAV_PORT:=8080}"
: "${BAIRAV_HOST:=0.0.0.0}"
: "${BAIRAV_MODELS_DIR:=/models}"
: "${BAIRAV_REVISION:=main}"

mkdir -p "${BAIRAV_MODELS_DIR}"

curl_args=(--silent --fail --location --retry 3 --retry-delay 2)
if [[ -n "${HF_TOKEN:-}" ]]; then
    curl_args+=(-H "Authorization: Bearer ${HF_TOKEN}")
fi

# If BAIRAV_FILE is empty, pick one the way the CLI does: Q4_K_M, or the
# smallest. Projectors, draft models and parts of split models don't count.
if [[ -z "${BAIRAV_FILE:-}" ]]; then
    echo "[bairav-serve] choosing a .gguf from ${BAIRAV_REPO} ..."
    tree_url="https://huggingface.co/api/models/${BAIRAV_REPO}/tree/${BAIRAV_REVISION}?recursive=true"
    chosen="${BAIRAV_MODELS_DIR}/.chosen"
    BAIRAV_FILE=$({ curl "${curl_args[@]}" "${tree_url}" || echo '[]'; } \
        | jq -r '[.[] | select(.type=="file" and (.path | test("\\.gguf$"; "i"))
                    and (.path | test("(^|[^a-z0-9])(mmproj|mtp|draft|dflash|eagle3?|imatrix)([^a-z0-9]|$)|-[0-9]{5}-of-[0-9]{5}\\.gguf$"; "i") | not))]
                 | sort_by(.size)
                 | (map(select(.path | test("q4_k_m"; "i"))) + .) | first | .path // empty')
    if [[ -z "${BAIRAV_FILE}" && -f "${chosen}" ]]; then
        BAIRAV_FILE="$(cat "${chosen}")"
        echo "[bairav-serve] couldn't ask Hugging Face; using the file chosen last time"
    fi
    if [[ -z "${BAIRAV_FILE}" ]]; then
        echo "[bairav-serve] ERROR: no usable .gguf found in ${BAIRAV_REPO}, or Hugging Face can't be reached" >&2
        exit 1
    fi
    echo "${BAIRAV_FILE}" > "${chosen}"
    echo "[bairav-serve] selected: ${BAIRAV_FILE}"
fi

local_path="${BAIRAV_MODELS_DIR}/${BAIRAV_FILE}"
mkdir -p "$(dirname "${local_path}")"

# matches <path>: true when BAIRAV_SHA256 is unset or the file has that
# hash. A marker next to the file records a verified hash, so a multi-GB
# file isn't re-hashed on every restart; a changed file (different size or
# mtime) doesn't match its marker and is hashed again.
matches() {
    local f="$1" want="${BAIRAV_SHA256:-}"
    [[ -z "${want}" ]] && return 0
    local marker="${f}.sha256-ok" stamp got
    stamp="$(stat -c '%s-%Y' "${f}")"
    if [[ -f "${marker}" && "$(cat "${marker}")" == "${want} ${stamp}" ]]; then
        return 0
    fi
    echo "[bairav-serve] checking SHA-256 of ${BAIRAV_FILE} ..."
    got="$(sha256sum "${f}" | cut -d' ' -f1)"
    if [[ "${got}" != "${want}" ]]; then
        rm -f "${marker}"
        echo "[bairav-serve] SHA-256 is ${got}, the Model pins ${want}"
        return 1
    fi
    echo "${want} ${stamp}" > "${marker}"
    echo "[bairav-serve] SHA-256 ok"
}

# make_room <url>: with a cache volume, delete old models until the download
# fits. Only directories named REPO@REVISION are ours to delete.
make_room() {
    [[ -z "${BAIRAV_CACHE_ROOT:-}" ]] && return 0
    local need free old
    need="$(curl "${curl_args[@]}" --head "$1" | tr -d '\r' | awk 'tolower($1) == "content-length:" {n = $2} END {print n}')" || need=
    [[ "${need}" =~ ^[0-9]+$ ]] || return 0 # no size: just try
    while :; do
        free="$(df -B1 --output=avail "${BAIRAV_CACHE_ROOT}" | tail -1 | tr -d ' ')"
        (( free > need + 64 * 1024 * 1024 )) && return 0
        old="$(find "${BAIRAV_CACHE_ROOT}" -mindepth 1 -maxdepth 1 -type d -name '*@*' ! -path "${BAIRAV_MODELS_DIR}" -printf '%T@ %p\n' \
            | sort -rn | tail -n "+$(( ${BAIRAV_CACHE_KEEP_LAST:-0} + 1 ))" | tail -1 | cut -d' ' -f2-)"
        if [[ -z "${old}" ]]; then
            echo "[bairav-serve] ERROR: the cache volume has $(( free / 1048576 )) MiB free and ${BAIRAV_FILE} needs $(( need / 1048576 )) MiB." >&2
            echo "[bairav-serve] Make spec.cache.size larger, or use upgradeStrategy Recreate, which can delete the old model first." >&2
            return 1
        fi
        echo "[bairav-serve] making room: deleting ${old##*/}"
        rm -rf -- "${old}"
    done
}

if [[ -f "${local_path}" ]] && ! matches "${local_path}"; then
    echo "[bairav-serve] cached copy doesn't match the pin; downloading again"
    rm -f "${local_path}"
fi
if [[ ! -f "${local_path}" ]]; then
    echo "[bairav-serve] pulling ${BAIRAV_REPO}/${BAIRAV_FILE} @ ${BAIRAV_REVISION} ..."
    blob_url="https://huggingface.co/${BAIRAV_REPO}/resolve/${BAIRAV_REVISION}/${BAIRAV_FILE}"
    rm -f "${local_path}.partial" # of a Pod that was stopped halfway
    make_room "${blob_url}"
    curl "${curl_args[@]}" --output "${local_path}.partial" "${blob_url}"
    mv "${local_path}.partial" "${local_path}"
    if ! matches "${local_path}"; then
        rm -f "${local_path}"
        echo "[bairav-serve] ERROR: the downloaded ${BAIRAV_REPO}/${BAIRAV_FILE} doesn't match the SHA-256 the Model pins." >&2
        echo "[bairav-serve] It was deleted and the model will not start. If the repo changed on purpose, redeploy to pin the new version (bairav model deploy ...)." >&2
        exit 1
    fi
    echo "[bairav-serve] cached at ${local_path}"
fi

touch "${BAIRAV_MODELS_DIR}" # last used now; make_room goes by this

# llama-server's own default is the largest context the model supports, which
# for current models is 100k tokens and more: tens of GB. Same for its prompt
# cache (8 GB) and its context checkpoints. A Pod has a memory limit, so these
# are set here, never left to the default.
ctx="${BAIRAV_CTX_SIZE:-0}"
[[ "${ctx}" == "0" ]] && ctx=4096
args=(
    -m "${local_path}"
    --host "${BAIRAV_HOST}"
    --port "${BAIRAV_PORT}"
    --alias "${BAIRAV_REPO}"
    -c "${ctx}"
    --parallel "${BAIRAV_PARALLEL:-1}"
    --cache-ram 0
    --ctx-checkpoints 4
    --reasoning "${BAIRAV_REASONING:-auto}"
    # /slots shows the prompts of whoever else is using the model.
    --no-slots
    --no-ui
    # The file is already here and checked; the server has nothing to fetch.
    --offline
)

echo "[bairav-serve] launching llama-server on ${BAIRAV_HOST}:${BAIRAV_PORT} (context ${ctx}) ..."
exec llama-server "${args[@]}"
