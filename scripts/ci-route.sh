#!/usr/bin/env bash
# Say which parts of verify.yml a pull request can leave out.
#
#   scripts/ci-route.sh BASE HEAD     compare two commits
#   scripts/ci-route.sh --files       read changed paths from stdin
#
# Prints `docs_only=true` or `docs_only=false`. Only a list of changed paths
# that was read, is not empty and names nothing but prose gives true. Everything
# else, a failed comparison included, gives false, which runs everything.
set -euo pipefail

decide() {
  local file seen=false
  while IFS= read -r file; do
    seen=true
    case "$file" in
      docs/*.md | docs/*.html | docs/*.svg | docs/*.png) ;;
      .github/ISSUE_TEMPLATE/* | .github/PULL_REQUEST_TEMPLATE.md) ;;
      LICENSE | LICENSE-* | NOTICE | DCO.txt) ;;
      */*) echo "docs_only=false"; return ;;
      *.md) ;;
      *) echo "docs_only=false"; return ;;
    esac
  done
  echo "docs_only=$seen"
}

if [ "${1:-}" = "--files" ]; then
  changed=$(cat)
else
  # --no-renames: a rename lists its new name only, and moving a source file
  # into docs/ removes that source file.
  if ! changed=$(git diff --no-renames --name-only "${1:?base commit}...${2:?head commit}"); then
    echo "ci-route: the changed files could not be listed, so everything runs" >&2
    changed=""
  fi
fi
if [ -z "$changed" ]; then
  echo "docs_only=false"
  exit 0
fi
decide <<<"$changed"
