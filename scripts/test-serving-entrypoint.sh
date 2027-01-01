#!/usr/bin/env bash
# Tests images/serving/entrypoint.sh with a fake curl, df and llama-server:
# no Docker, no network. What it covers is the part that would hurt: which
# file is served from a cache volume, and what gets deleted to make room.
set -euo pipefail
cd "$(dirname "$0")/.."
if [[ "$(uname)" != Linux ]]; then
    echo "skipped: the entrypoint uses GNU stat, find and df (runs in CI)"
    exit 0
fi
T="$(mktemp -d)"; trap 'rm -rf "${T}"' EXIT
mkdir -p "${T}/bin" "${T}/vol"
cat > "${T}/bin/curl" <<'S'
#!/usr/bin/env bash
[[ -n "${OFFLINE:-}" ]] && exit 6
out=""; head=""; prev=""
for a in "$@"; do
    [[ "${prev}" == --output ]] && out="${a}"
    [[ "${a}" == --head ]] && head=1
    prev="${a}"
done
if [[ -n "${head}" ]]; then
    printf 'HTTP/2 302\r\ncontent-length: 7\r\n\r\nHTTP/2 200\r\nContent-Length: %s\r\n' "${SIZE}"
elif [[ -n "${out}" ]]; then
    head -c "${SIZE}" /dev/zero > "${out}"
    echo "DOWNLOADED ${prev}"
else
    echo '[{"type":"file","path":"m-q4_k_m.gguf","size":5}]'
fi
S
cat > "${T}/bin/df" <<'S'
#!/usr/bin/env bash
used="$(du -sb --apparent-size "${VOL}" | cut -f1)"
echo Avail; echo "$(( CAP - used ))"
S
printf '#!/usr/bin/env bash\necho "SERVES $2"\n' > "${T}/bin/llama-server"
chmod +x "${T}/bin/"*

M=$((1024 * 1024))
run() { # run REPO@REV [VAR=value ...]
    local m="$1"; shift
    env PATH="${T}/bin:${PATH}" VOL="${T}/vol" CAP=$((200 * M)) SIZE=$((50 * M)) BAIRAV_REPO="${m%@*}" BAIRAV_REVISION="${m#*@}" \
        BAIRAV_MODELS_DIR="${T}/vol/${m/\//--}" BAIRAV_CACHE_ROOT="${T}/vol" "$@" bash images/serving/entrypoint.sh 2>&1 || echo "EXIT $?"
}
fail() { echo "FAIL: $1"; echo "$2"; exit 1; }
has() { [[ "$2" == *"$1"* ]] || fail "wanted '$1'" "$2"; }
hasnt() { [[ "$2" != *"$1"* ]] || fail "didn't want '$1'" "$2"; }

o="$(run a/x@1)"; has DOWNLOADED "${o}"; has "SERVES ${T}/vol/a--x@1/m-q4_k_m.gguf" "${o}"
o="$(run a/x@1)"; hasnt DOWNLOADED "${o}"; has "SERVES" "${o}"
o="$(run a/x@1 OFFLINE=1)"; has "file chosen last time" "${o}"; has "SERVES ${T}/vol/a--x@1/" "${o}"
echo "ok: a restarted Pod serves from the volume, also when Hugging Face is down"

o="$(run b/y@1 BAIRAV_FILE=m-q4_k_m.gguf)"; has DOWNLOADED "${o}"; has "SERVES ${T}/vol/b--y@1/" "${o}"
echo "ok: another repo with the same file name gets its own copy"

touch -d '1 hour ago' "${T}/vol/a--x@1"; mkdir "${T}/vol/lost+found"
o="$(run c/z@1 BAIRAV_CACHE_KEEP_LAST=1)"; has "deleting a--x@1" "${o}"; has "SERVES ${T}/vol/c--z@1/" "${o}"
[[ -d "${T}/vol/b--y@1" && -d "${T}/vol/lost+found" ]] || fail "deleted too much" "$(ls "${T}/vol")"
echo "ok: no room: the oldest model goes, the one in use stays"

o="$(run d/big@1 BAIRAV_CACHE_KEEP_LAST=1 SIZE=$((120 * M)))"; has "spec.cache.size larger" "${o}"; hasnt SERVES "${o}"
[[ "$(find "${T}/vol" -name '*.gguf' | wc -l)" == 1 ]] || fail "the model in use must stay" "$(find "${T}/vol")"
o="$(run d/big@1 SIZE=$((120 * M)))"; has SERVES "${o}"
echo "ok: too small for two: says so, and works with Recreate"

o="$(run e/w@1 SIZE=$((1 * M)) BAIRAV_SHA256="$(printf 'f%.0s' {1..64})")"; has "doesn't match the SHA-256" "${o}"; hasnt SERVES "${o}"
echo "ok: a file that doesn't match its pin is never served"
echo "all passed"
