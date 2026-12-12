#!/bin/bash
# Upload this repository's committed code (git archive of HEAD) to the Stitch Loop workspace bound in
# .stitch.json (stitch config set workspace <id>; .stitch.json is gitignored).
#
#   scripts/stitch-upload.sh [--dry-run]
#
# Only what HEAD holds leaves this machine: uncommitted edits and untracked files are never uploaded,
# so commit first to include them. Every upload creates a new file in the workspace; it does not
# replace the previous one. Fails closed when stitch, jq or git is missing, when not signed in, when
# Loop is off, when no workspace is configured, or when the archive exceeds STITCH_UPLOAD_MAX_MB
# (default 200).
set -euo pipefail

dry_run=0
for arg in "$@"; do
  case "$arg" in
    --dry-run) dry_run=1 ;;
    -h|--help) sed -n '2,11p' "$0"; exit 0 ;;
    *) echo "stitch-upload: unknown argument: $arg" >&2; exit 2 ;;
  esac
done

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

for tool in stitch jq git; do
  command -v "$tool" >/dev/null || { echo "stitch-upload: $tool not found on PATH" >&2; exit 1; }
done

# stitch prints skill-sync notices on stderr; stdout stays the JSON alone.
status_json="$(stitch status --json 2>/dev/null)" || { echo "stitch-upload: stitch status failed" >&2; exit 1; }
if [ "$(jq -r '.authenticated' <<<"$status_json")" != "true" ]; then
  echo "stitch-upload: not signed in; run stitch login (or set STITCH_API_KEY)" >&2
  exit 1
fi
if [ "$(jq -r '.experiments.loop' <<<"$status_json")" != "true" ]; then
  echo "stitch-upload: Loop is off; run stitch enable loop" >&2
  exit 1
fi
if [ -z "${STITCH_WORKSPACE:-}" ] && ! jq -e '.workspace | strings | length > 0' .stitch.json >/dev/null 2>&1; then
  echo "stitch-upload: no workspace; run stitch config set workspace <id> (or set STITCH_WORKSPACE)" >&2
  exit 1
fi

name="$(basename "$root")"
sha="$(git rev-parse --short HEAD)"
branch="$(git rev-parse --abbrev-ref HEAD)"
desc="$name codebase at $branch@$sha"
if [ -n "$(git status --porcelain)" ]; then
  echo "stitch-upload: note: uncommitted changes are not included; uploading HEAD ($sha)" >&2
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
zip="$tmp/$name.zip"
git archive --format=zip -o "$zip" HEAD

max_mb="${STITCH_UPLOAD_MAX_MB:-200}"
bytes="$(wc -c <"$zip" | tr -d ' ')"
if [ "$bytes" -gt $((max_mb * 1000000)) ]; then
  echo "stitch-upload: archive is $bytes bytes, over $max_mb MB; set STITCH_UPLOAD_MAX_MB to allow it" >&2
  exit 1
fi

preview="$(stitch upload code "$zip" --dry-run --json --name "$name.zip" --description "$desc" 2>/dev/null)" \
  || { echo "stitch-upload: dry run failed" >&2; exit 1; }
workspace="$(jq -r '.workspace' <<<"$preview")"
echo "stitch-upload: $name.zip, $bytes bytes, $desc -> workspace $workspace"

if [ "$dry_run" -eq 1 ]; then
  echo "stitch-upload: dry run only; nothing uploaded"
  exit 0
fi

result="$(stitch upload code "$zip" --json --name "$name.zip" --description "$desc" 2>/dev/null)" \
  || { echo "stitch-upload: upload failed" >&2; exit 1; }
id="$(jq -r '.id // empty' <<<"$result")"
if [ -z "$id" ]; then
  echo "stitch-upload: upload returned no file id" >&2
  exit 1
fi
echo "stitch-upload: uploaded file $id"
