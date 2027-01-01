#!/usr/bin/env bash
# Keep the version in the docs' copy-paste commands current.
#
#   scripts/docs-version.sh v0.4.0     rewrite it (before tagging a release)
#   scripts/docs-version.sh --check    fail if the README and guides don't agree with the
#                                      newest version in CHANGELOG.md
#
# Only commands and sample output change: our image tags, `V=v...` and the
# dashboard banner. "From v0.2.1 on ..." in the text is history and stays.
set -euo pipefail
cd "$(dirname "$0")/.."

V='v[0-9]+\.[0-9]+\.[0-9]+'
BEFORE='ghcr\.io/bairav-foundation/([a-z-]+|\$i):|^V=|^All examples use `|^# bairav dashboard '
docs=(README.md docs/*.md)

if [[ "${1:-}" == "--check" ]]; then
  want=v$(sed -nE 's/^## \[?v?([0-9]+\.[0-9]+\.[0-9]+).*/\1/p' CHANGELOG.md | head -1)
  [[ "$want" != v ]] || { echo "docs-version: no version found in CHANGELOG.md" >&2; exit 1; }
  stale=$(grep -nE "($BEFORE)$V" "${docs[@]}" | grep -vF "$want" || true)
  [[ -z "$stale" ]] || { printf 'docs-version: these should say %s (run scripts/docs-version.sh %s)\n%s\n' "$want" "$want" "$stale" >&2; exit 1; }
  echo "docs-version: guides use $want"
  exit 0
fi
[[ "${1:-}" =~ ^$V$ ]] || { echo "usage: $0 vX.Y.Z | --check" >&2; exit 2; }
for f in "${docs[@]}"; do
  new=$(sed -E "s~($BEFORE)$V~\1$1~g" "$f"; echo x) # x keeps the trailing newline
  [[ "${new%x}" == "$(cat "$f"; echo)" ]] || { printf '%s' "${new%x}" > "$f"; }
done
exec bash scripts/docs-version.sh --check
