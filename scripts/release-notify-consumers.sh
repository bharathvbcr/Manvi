#!/usr/bin/env bash
# Dispatch repository_dispatch notifications to registered downstream consumer
# repositories (Waylode/GitPulse, Jarvis, Vani) when a MANVI release is
# published or withdrawn.
#
# Inputs (environment):
#   NOTIFY_EVENT_TYPE       manvi_release_published or manvi_release_rollback
#   RELEASE_TAG             tag name, vX.Y.Z
#   NOTIFY_REASON           reason string (required for rollback; optional for publish)
#   REPLACEMENT_TAG         replacement tag vX.Y.Z (optional, may be empty)
#   CONSUMER_REPOS          comma- or whitespace-separated owner/repo list
#                           (default: bharathvbcr/GitPulse,bharathvbcr/Jarvis,bharathvbcr/Vani)
#   CONSUMER_DISPATCH_TOKEN cross-repository GitHub token / App token (optional locally;
#                           required in GitHub Actions because GITHUB_TOKEN is repo-scoped)
#   GH_REPO                 source repository (default: bharathvbcr/Manvi)
#   NOTIFY_DRY_RUN=1        print the gh api commands without executing them
set -euo pipefail

event_type="${NOTIFY_EVENT_TYPE:-}"
tag="${RELEASE_TAG:-}"
reason="${NOTIFY_REASON:-}"
replacement="${REPLACEMENT_TAG:-}"
repos_raw="${CONSUMER_REPOS:-bharathvbcr/GitPulse,bharathvbcr/Jarvis,bharathvbcr/Vani}"
source_repo="${GH_REPO:-bharathvbcr/Manvi}"
dry_run="${NOTIFY_DRY_RUN:-0}"
dispatch_token="${CONSUMER_DISPATCH_TOKEN:-}"

fail() { echo "release-notify-consumers: $*" >&2; exit 1; }

case "$event_type" in
  manvi_release_published|manvi_release_rollback) ;;
  *) fail "NOTIFY_EVENT_TYPE must be manvi_release_published or manvi_release_rollback, not '${event_type}'" ;;
esac

[[ "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || fail "RELEASE_TAG '${tag}' must be vX.Y.Z"
if [[ "$event_type" == "manvi_release_rollback" && -z "${reason//[[:space:]]/}" ]]; then
  fail "NOTIFY_REASON is required for rollback notifications"
fi
if [[ -n "$replacement" ]]; then
  [[ "$replacement" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || fail "REPLACEMENT_TAG '${replacement}' must be vX.Y.Z"
fi

command -v gh >/dev/null || fail "gh is required"

# Parse comma- or whitespace-separated owner/repo entries.
repos=()
normalized="${repos_raw//,/ }"
for entry in $normalized; do
  [[ -n "$entry" ]] || continue
  [[ "$entry" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || fail "invalid consumer repository '${entry}'; expected owner/repo"
  repos+=("$entry")
done

if [[ "${#repos[@]}" -eq 0 ]]; then
  echo "release-notify-consumers: no consumer repositories configured; skipping dispatch" >&2
  exit 0
fi

# In GitHub Actions, GITHUB_TOKEN cannot send repository_dispatch to other
# repositories; require CONSUMER_DISPATCH_TOKEN and warn clearly if absent.
if [[ "$dry_run" != "1" && "${GITHUB_ACTIONS:-}" == "true" && -z "$dispatch_token" ]]; then
  echo "release-notify-consumers: WARNING: CONSUMER_DISPATCH_TOKEN is not set; skipping cross-repository dispatch to ${repos[*]}" >&2
  exit 0
fi

if [[ -n "$dispatch_token" ]]; then
  export GH_TOKEN="$dispatch_token"
fi

run() {
  if [[ "$dry_run" == "1" ]]; then
    printf 'dry run, would run:'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}

for repo in "${repos[@]}"; do
  echo "Dispatching ${event_type} for ${tag} to ${repo}"
  run gh api --method POST "repos/${repo}/dispatches" \
    -f "event_type=${event_type}" \
    -f "client_payload[source_repo]=${source_repo}" \
    -f "client_payload[tag]=${tag}" \
    -f "client_payload[reason]=${reason}" \
    -f "client_payload[replacement_tag]=${replacement}"
done
