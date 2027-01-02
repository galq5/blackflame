#!/bin/sh
# Regenerates internal/icons/names.txt, the icon names the picker searches, from
# the dashboard-icons revision pinned in internal/config/types.go. Run it after
# changing that revision. Needs curl and jq.
set -eu

cd "$(dirname "$0")/.."
rev=$(sed -n 's#.*/dashboard-icons/\([0-9a-f]\{40\}\)/svg".*#\1#p' internal/config/types.go)
[ -n "$rev" ] || { echo "no pinned dashboard-icons revision found" >&2; exit 1; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for dir in svg png; do
  curl -fsSL "https://api.github.com/repos/homarr-labs/dashboard-icons/git/trees/$rev:$dir" -o "$tmp/$dir.json"
  jq -er 'if .truncated then error("incomplete file list") else .tree[].path end' "$tmp/$dir.json" >>"$tmp/files"
done
sed 's/\.[a-z]*$//' "$tmp/files" | LC_ALL=C sort -u >internal/icons/names.txt
echo "$(wc -l <internal/icons/names.txt) icon names from $rev"
