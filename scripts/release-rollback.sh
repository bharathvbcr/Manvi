#!/usr/bin/env bash
# Withdraw a bad GitHub Release and put the previous one back as "latest".
#
# Inputs (environment; rollback-release.yml fills them from workflow_dispatch):
#   ROLLBACK_TAG            the tag to withdraw, vX.Y.Z
#   CONFIRM_TAG             must equal ROLLBACK_TAG exactly
#   ROLLBACK_REASON         non-empty explanation of why the release is withdrawn
#   MODE                    prerelease (default) or draft
#   DELETE_ASSETS           true to also delete the release's assets (default false)
#   DELETE_TAG              true to also delete the git tag (default false); never implied
#   PREVIOUS_TAG            release to restore as latest; default is the highest-semver published
#                           non-draft, non-pre-release release other than ROLLBACK_TAG
#   CHANGELOG_FILE          path to CHANGELOG.md to annotate [YANKED] (default: CHANGELOG.md)
#   CONSUMER_REPOS          comma-separated owner/repo list for repository_dispatch
#   CONSUMER_DISPATCH_TOKEN cross-repo token for repository_dispatch
#   ROLLBACK_DRY_RUN=1      prints the mutating commands instead of running them
#   GH_TOKEN, GH_REPO       as for any gh call
#
# The release is marked [YANKED] and removed from latest first, before anything
# irreversible happens. Assets and the tag are removed only on request, and the
# tag only by its own input. Afterwards, a pinned notice issue is opened and
# registered consumer repositories are notified via repository_dispatch.
set -euo pipefail

script_dir="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "${script_dir}/.." && pwd)"

tag="${ROLLBACK_TAG:-}"
confirm="${CONFIRM_TAG:-}"
reason="${ROLLBACK_REASON:-}"
mode="${MODE:-prerelease}"
delete_assets="${DELETE_ASSETS:-false}"
delete_tag="${DELETE_TAG:-false}"
previous="${PREVIOUS_TAG:-}"
changelog_file="${CHANGELOG_FILE:-${repo_root}/CHANGELOG.md}"
dry_run="${ROLLBACK_DRY_RUN:-0}"

fail() { echo "release-rollback: $*" >&2; exit 1; }

[[ "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || fail "tag '${tag}' must be vX.Y.Z"
[[ "$confirm" == "$tag" ]] || fail "confirmation '${confirm}' does not equal the tag '${tag}'; nothing was changed"
[[ -n "${reason//[[:space:]]/}" ]] || fail "ROLLBACK_REASON is required; nothing was changed"
case "$mode" in prerelease|draft) ;; *) fail "MODE must be prerelease or draft, not '${mode}'" ;; esac
case "$delete_assets" in true|false) ;; *) fail "DELETE_ASSETS must be true or false" ;; esac
case "$delete_tag" in true|false) ;; *) fail "DELETE_TAG must be true or false" ;; esac
if [[ -n "$previous" ]]; then
  [[ "$previous" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || fail "PREVIOUS_TAG '${previous}' must be vX.Y.Z"
  [[ "$previous" != "$tag" ]] || fail "PREVIOUS_TAG must differ from the tag being withdrawn"
fi
command -v gh >/dev/null || fail "gh is required"
command -v jq >/dev/null || fail "jq is required"

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

run() {
  if [[ "$dry_run" == "1" ]]; then
    printf 'dry run, would run:'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}

gh release view "$tag" >/dev/null 2>&1 || fail "release $tag does not exist"

# Resolve the replacement before changing anything, so a missing one is
# reported while the release is still untouched.
if [[ -n "$previous" ]]; then
  state="$(gh release view "$previous" --json isDraft,isPrerelease)" || fail "release $previous does not exist"
  [[ "$(jq -r '.isDraft or .isPrerelease' <<<"$state")" == "false" ]] || fail "$previous is a draft or pre-release and cannot be latest"
else
  # Highest semver among the published, non-pre-release tags, not the most
  # recently published: a patch release of an old line published today must
  # not displace a newer line as latest.
  previous="$(gh release list --exclude-drafts --exclude-pre-releases --limit 100 --json tagName \
    | jq -r --arg tag "$tag" '
        [.[] | select(.tagName != $tag and (.tagName | test("^v[0-9]+\\.[0-9]+\\.[0-9]+$")))
             | {tagName, k: (.tagName | ltrimstr("v") | split(".") | map(tonumber))}]
        | sort_by(.k) | last | .tagName // empty')"
fi

replacement_label="${previous:-none}"
existing_body="$(gh release view "$tag" --json body --jq '.body // ""' 2>/dev/null || true)"
yanked_notes="${tmp_dir}/yanked-notes.md"
{
  if [[ "$existing_body" != *"[YANKED]"* ]]; then
    printf '> **[YANKED]** Release `%s` has been withdrawn.\n>\n' "$tag"
    printf '> - **Reason:** %s\n' "$reason"
    printf '> - **Replacement release:** %s\n\n' "$replacement_label"
  fi
  if [[ -n "$existing_body" ]]; then
    printf '%s\n' "$existing_body"
  fi
} > "$yanked_notes"

echo "Withdrawing $tag (mode: $mode, delete assets: $delete_assets, delete tag: $delete_tag, reason: $reason)"
if [[ "$mode" == "draft" ]]; then
  run gh release edit "$tag" --draft --latest=false --title "[YANKED] MANVI ${tag}" --notes-file "$yanked_notes"
else
  run gh release edit "$tag" --prerelease --latest=false --title "[YANKED] MANVI ${tag}" --notes-file "$yanked_notes"
fi

# Annotate CHANGELOG.md with [YANKED] if it contains a section for this version.
if [[ -n "$changelog_file" && -f "$changelog_file" ]]; then
  version="${tag#v}"
  if grep -Eq "^## \[(v?${version//./\\.})\]" "$changelog_file"; then
    if [[ "$dry_run" == "1" ]]; then
      echo "dry run, would mark ${tag} [YANKED] in ${changelog_file}"
    else
      updated_changelog="${tmp_dir}/CHANGELOG.md"
      awk -v ver="$version" -v tag="$tag" -v reason="$reason" -v repl="$replacement_label" '
        BEGIN { marked = 0 }
        {
          if (!marked && ($0 ~ ("^## \\[" ver "\\]") || $0 ~ ("^## \\[v" ver "\\]"))) {
            marked = 1
            if (index($0, "[YANKED]") == 0) {
              print $0 " [YANKED]"
              print ""
              print "> **[YANKED]** Withdrawn (" reason "). Replacement: " repl "."
            } else {
              print $0
            }
          } else {
            print $0
          }
        }
      ' "$changelog_file" > "$updated_changelog"
      mv "$updated_changelog" "$changelog_file"
      echo "Marked ${tag} [YANKED] in ${changelog_file}"
    fi
  else
    echo "release-rollback: no release heading for ${tag} in ${changelog_file}; skipping changelog annotation" >&2
  fi
fi

if [[ "$delete_assets" == "true" ]]; then
  while IFS= read -r asset; do
    [[ -n "$asset" ]] || continue
    run gh release delete-asset "$tag" "$asset" --yes
  done < <(gh release view "$tag" --json assets --jq '.assets[].name')
fi

if [[ -n "$previous" ]]; then
  echo "Restoring $previous as the latest release"
  run gh release edit "$previous" --latest
else
  echo "release-rollback: WARNING: no earlier published release exists to restore as latest" >&2
fi

if [[ "$delete_tag" == "true" ]]; then
  : "${GH_REPO:?GH_REPO is required to delete the tag}"
  echo "Deleting git tag $tag"
  run gh api --method DELETE "repos/${GH_REPO}/git/refs/tags/${tag}"
else
  echo "Git tag $tag left in place."
fi

# Open and pin a public rollback notice issue.
notice_title="[YANKED] Release ${tag} withdrawn"
notice_body="${tmp_dir}/notice-issue.md"
{
  printf 'Release **`%s`** has been withdrawn (`mode: %s`).\n\n' "$tag" "$mode"
  printf -- '- **Reason:** %s\n' "$reason"
  printf -- '- **Replacement release:** `%s`\n' "$replacement_label"
  printf -- '- **Assets deleted:** `%s`\n' "$delete_assets"
  printf -- '- **Git tag deleted:** `%s`\n\n' "$delete_tag"
  printf 'Pinned consumers (Waylode, Jarvis, and Vani) should move to `%s` or wait for the follow-up patch tag on the affected `release/vX.Y` branch.\n' "$replacement_label"
} > "$notice_body"

echo "Opening pinned rollback notice issue for ${tag}"
if [[ "$dry_run" == "1" ]]; then
  run gh issue create --title "$notice_title" --body-file "$notice_body" --label "pinned,regression"
  run gh issue pin "<new-issue>"
else
  issue_url="$(gh issue create --title "$notice_title" --body-file "$notice_body" --label "pinned,regression")"
  if [[ -n "$issue_url" ]]; then
    gh issue pin "$issue_url" || echo "release-rollback: WARNING: could not pin notice issue ${issue_url}" >&2
  fi
fi

# Dispatch repository_dispatch webhooks to registered consumer repositories.
NOTIFY_EVENT_TYPE="manvi_release_rollback" \
RELEASE_TAG="$tag" \
NOTIFY_REASON="$reason" \
REPLACEMENT_TAG="$previous" \
NOTIFY_DRY_RUN="$dry_run" \
  bash "${script_dir}/release-notify-consumers.sh"
