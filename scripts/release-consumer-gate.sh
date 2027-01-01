#!/usr/bin/env bash
# Dispatch and await downstream Waylode (GitPulse) and Vani compatibility
# workflows against a candidate Manvi release binary or commit SHA.
#
# Fails closed on:
#   - missing CONSUMER_DISPATCH_TOKEN (never prints values)
#   - malformed RELEASE_COMMIT or MANVI_BINARY_SHA256
#   - any GitHub API dispatch or polling error
#   - bounded timeout (default 1800s / 30 minutes)
#   - any downstream conclusion other than "success"
#
# Required environment:
#   CONSUMER_DISPATCH_TOKEN   Scoped token with actions:write and contents:write on Waylode and Vani
#   RELEASE_COMMIT            Full 40-char Manvi commit SHA
#   GH_REPO                   Source Manvi repository (e.g. bharathvbcr/Manvi)
#
# Optional environment (for release candidate binary mode):
#   MANVI_BINARY_URL            HTTPS URL to candidate manvi Linux amd64 binary (legacy alias for MANVI_LINUX_BINARY_URL)
#   MANVI_BINARY_SHA256         64-char hex SHA-256 of candidate Linux binary (legacy alias for MANVI_LINUX_BINARY_SHA256)
#   MANVI_RUN_ID                Manvi workflow run ID carrying the candidate artifacts
#   MANVI_RUN_ATTEMPT           Manvi workflow run attempt (default: 1)
#   MANVI_ARTIFACT_NAME         Artifact name carrying the candidate Linux binary (legacy alias for MANVI_LINUX_ARTIFACT_NAME)
#   MANVI_LINUX_BINARY_URL      HTTPS URL to candidate manvi Linux amd64 binary
#   MANVI_LINUX_BINARY_SHA256   64-char hex SHA-256 of candidate Linux binary
#   MANVI_LINUX_ARTIFACT_NAME   Artifact name carrying the candidate Linux binary
#   MANVI_MACOS_BINARY_URL      HTTPS URL to candidate manvi macOS arm64 binary
#   MANVI_MACOS_BINARY_SHA256   64-char hex SHA-256 of candidate macOS binary
#   MANVI_MACOS_ARTIFACT_NAME   Artifact name carrying the candidate macOS binary
#
# Optional configuration / test seams:
#   WAYLODE_REPO                    default: bharathvbcr/GitPulse
#   WAYLODE_WORKFLOW                default: manvi-compat.yml
#   WAYLODE_REF                     default: main
#   VANI_REPO                       default: bharathvbcr/Vani
#   VANI_WORKFLOW                   default: manvi-compat.yml
#   VANI_REF                        default: main
#   CONSUMER_GATE_TIMEOUT_SECONDS   default: 1800 (30 minutes)
#   CONSUMER_GATE_POLL_INTERVAL     default: 15 (seconds)
#   CONSUMER_GATE_CORRELATION_PREFIX optional prefix for correlation IDs
set -euo pipefail

if [[ -z "${CONSUMER_DISPATCH_TOKEN:-}" ]]; then
  echo "consumer-gate: missing secret CONSUMER_DISPATCH_TOKEN (requires actions:write and contents:write on Waylode and Vani); refusing to continue" >&2
  exit 1
fi

: "${RELEASE_COMMIT:?RELEASE_COMMIT is required}"
: "${GH_REPO:?GH_REPO is required}"

if [[ ! "$RELEASE_COMMIT" =~ ^[0-9a-f]{40}$ ]]; then
  echo "consumer-gate: RELEASE_COMMIT is not a full 40-char commit id: $RELEASE_COMMIT" >&2
  exit 1
fi
if [[ ! "$GH_REPO" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]]; then
  echo "consumer-gate: invalid GH_REPO: $GH_REPO" >&2
  exit 1
fi

binary_url="${MANVI_BINARY_URL:-}"
binary_sha256="$(printf '%s' "${MANVI_BINARY_SHA256:-}" | tr '[:upper:]' '[:lower:]')"
run_id="${MANVI_RUN_ID:-}"
run_attempt="${MANVI_RUN_ATTEMPT:-1}"
artifact_name="${MANVI_ARTIFACT_NAME:-}"

linux_binary_url="${MANVI_LINUX_BINARY_URL:-$binary_url}"
linux_binary_sha256="$(printf '%s' "${MANVI_LINUX_BINARY_SHA256:-$binary_sha256}" | tr '[:upper:]' '[:lower:]')"
linux_artifact_name="${MANVI_LINUX_ARTIFACT_NAME:-$artifact_name}"

macos_binary_url="${MANVI_MACOS_BINARY_URL:-}"
macos_binary_sha256="$(printf '%s' "${MANVI_MACOS_BINARY_SHA256:-}" | tr '[:upper:]' '[:lower:]')"
macos_artifact_name="${MANVI_MACOS_ARTIFACT_NAME:-}"

validate_candidate_inputs() {
  local prefix="$1" url="$2" sha="$3" art="$4"
  if [[ -n "$sha" && ! "$sha" =~ ^[0-9a-f]{64}$ ]]; then
    echo "consumer-gate: ${prefix}_BINARY_SHA256 must be a 64-char hex digest" >&2
    exit 1
  fi
  if [[ -n "$url" && ! "$url" =~ ^https:// ]]; then
    echo "consumer-gate: ${prefix}_BINARY_URL must start with https://" >&2
    exit 1
  fi
  if [[ -n "$art" && -z "$sha" ]]; then
    echo "consumer-gate: ${prefix}_BINARY_SHA256 is required when ${prefix}_ARTIFACT_NAME is set" >&2
    exit 1
  fi
  if [[ -n "$url" && -z "$sha" ]]; then
    echo "consumer-gate: ${prefix}_BINARY_SHA256 is required when ${prefix}_BINARY_URL is set" >&2
    exit 1
  fi
}

validate_candidate_inputs "MANVI" "$binary_url" "$binary_sha256" "$artifact_name"
validate_candidate_inputs "MANVI_LINUX" "$linux_binary_url" "$linux_binary_sha256" "$linux_artifact_name"
validate_candidate_inputs "MANVI_MACOS" "$macos_binary_url" "$macos_binary_sha256" "$macos_artifact_name"

if [[ -n "$run_id" && ! "$run_id" =~ ^[0-9]+$ ]]; then
  echo "consumer-gate: MANVI_RUN_ID must be numeric" >&2
  exit 1
fi
if [[ ( -n "$linux_artifact_name" || -n "$macos_artifact_name" ) && -z "$run_id" ]]; then
  echo "consumer-gate: MANVI_RUN_ID is required when an artifact name is set" >&2
  exit 1
fi

waylode_repo="${WAYLODE_REPO:-bharathvbcr/GitPulse}"
waylode_workflow="${WAYLODE_WORKFLOW:-manvi-compat.yml}"
waylode_ref="${WAYLODE_REF:-main}"

vani_repo="${VANI_REPO:-bharathvbcr/Vani}"
vani_workflow="${VANI_WORKFLOW:-manvi-compat.yml}"
vani_ref="${VANI_REF:-main}"

timeout_sec="${CONSUMER_GATE_TIMEOUT_SECONDS:-1800}"
poll_sec="${CONSUMER_GATE_POLL_INTERVAL:-15}"
if [[ ! "$timeout_sec" =~ ^[0-9]+$ || "$timeout_sec" -lt 1 ]]; then
  echo "consumer-gate: CONSUMER_GATE_TIMEOUT_SECONDS must be a positive integer" >&2
  exit 1
fi
if [[ ! "$poll_sec" =~ ^[0-9]+$ ]]; then
  echo "consumer-gate: CONSUMER_GATE_POLL_INTERVAL must be a non-negative integer" >&2
  exit 1
fi

corr_prefix="${CONSUMER_GATE_CORRELATION_PREFIX:-manvi-${RELEASE_COMMIT:0:12}-${run_id:-local}-${run_attempt}-$$}"
waylode_corr="${corr_prefix}-waylode"
vani_corr="${corr_prefix}-vani"

command -v gh >/dev/null || { echo "consumer-gate: gh CLI is required" >&2; exit 1; }
command -v jq >/dev/null || { echo "consumer-gate: jq is required" >&2; exit 1; }

dispatch_workflow() {
  local label="$1" repo="$2" workflow="$3" ref="$4" corr="$5" include_per_os="${6:-0}"
  local payload
  if [[ "$include_per_os" == "1" ]]; then
    payload="$(jq -n \
      --arg ref "$ref" \
      --arg manvi_sha "$RELEASE_COMMIT" \
      --arg manvi_binary_url "$linux_binary_url" \
      --arg manvi_binary_sha256 "$linux_binary_sha256" \
      --arg manvi_repo "$GH_REPO" \
      --arg manvi_run_id "$run_id" \
      --arg manvi_artifact_name "$linux_artifact_name" \
      --arg manvi_linux_binary_url "$linux_binary_url" \
      --arg manvi_linux_binary_sha256 "$linux_binary_sha256" \
      --arg manvi_linux_artifact_name "$linux_artifact_name" \
      --arg manvi_macos_binary_url "$macos_binary_url" \
      --arg manvi_macos_binary_sha256 "$macos_binary_sha256" \
      --arg manvi_macos_artifact_name "$macos_artifact_name" \
      --arg correlation_id "$corr" \
      '{
        ref: $ref,
        inputs: {
          manvi_sha: $manvi_sha,
          manvi_binary_url: $manvi_binary_url,
          manvi_binary_sha256: $manvi_binary_sha256,
          manvi_repo: $manvi_repo,
          manvi_run_id: $manvi_run_id,
          manvi_artifact_name: $manvi_artifact_name,
          manvi_linux_binary_url: $manvi_linux_binary_url,
          manvi_linux_binary_sha256: $manvi_linux_binary_sha256,
          manvi_linux_artifact_name: $manvi_linux_artifact_name,
          manvi_macos_binary_url: $manvi_macos_binary_url,
          manvi_macos_binary_sha256: $manvi_macos_binary_sha256,
          manvi_macos_artifact_name: $manvi_macos_artifact_name,
          correlation_id: $correlation_id
        }
      }')"
  else
    payload="$(jq -n \
      --arg ref "$ref" \
      --arg manvi_sha "$RELEASE_COMMIT" \
      --arg manvi_binary_url "$linux_binary_url" \
      --arg manvi_binary_sha256 "$linux_binary_sha256" \
      --arg manvi_repo "$GH_REPO" \
      --arg manvi_run_id "$run_id" \
      --arg manvi_artifact_name "$linux_artifact_name" \
      --arg correlation_id "$corr" \
      '{
        ref: $ref,
        inputs: {
          manvi_sha: $manvi_sha,
          manvi_binary_url: $manvi_binary_url,
          manvi_binary_sha256: $manvi_binary_sha256,
          manvi_repo: $manvi_repo,
          manvi_run_id: $manvi_run_id,
          manvi_artifact_name: $manvi_artifact_name,
          correlation_id: $correlation_id
        }
      }')"
  fi

  echo "consumer-gate: dispatching $label ($repo/$workflow @ $ref, correlation=$corr)"
  if ! printf '%s\n' "$payload" | GH_TOKEN="$CONSUMER_DISPATCH_TOKEN" gh api \
    --method POST \
    -H "Accept: application/vnd.github+json" \
    "repos/${repo}/actions/workflows/${workflow}/dispatches" \
    --input - >/dev/null; then
    echo "consumer-gate: failed to dispatch $label workflow ($repo/$workflow); failing closed" >&2
    return 1
  fi
}

poll_run_state() {
  local repo="$1" workflow="$2" corr="$3"
  local resp
  if ! resp="$(GH_TOKEN="$CONSUMER_DISPATCH_TOKEN" gh api \
    -H "Accept: application/vnd.github+json" \
    "repos/${repo}/actions/workflows/${workflow}/runs?event=workflow_dispatch&per_page=20")"; then
    return 1
  fi
  printf '%s\n' "$resp" | jq -r --arg corr "$corr" '
    (.workflow_runs // [])
    | map(select((.display_title // "") | contains($corr)))
    | .[0] // empty
    | [(.id | tostring), (.status // ""), (.conclusion // ""), (.html_url // "")]
    | @tsv
  '
}

write_summary() {
  local w_status="$1" w_conclusion="$2" w_url="$3"
  local v_status="$4" v_conclusion="$5" v_url="$6"
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    {
      echo "### Downstream Consumer Compatibility Gate"
      echo ""
      echo "| Consumer | Status | Conclusion | Run |"
      echo "|---|---|---|---|"
      echo "| Waylode (\`${waylode_repo}\`) | \`${w_status}\` | \`${w_conclusion:-pending}\` | ${w_url:-n/a} |"
      echo "| Vani (\`${vani_repo}\`) | \`${v_status}\` | \`${v_conclusion:-pending}\` | ${v_url:-n/a} |"
      echo ""
    } >> "$GITHUB_STEP_SUMMARY"
  fi
}

# Dispatch both downstream compatibility workflows before polling.
dispatch_workflow "Waylode" "$waylode_repo" "$waylode_workflow" "$waylode_ref" "$waylode_corr" "1"
dispatch_workflow "Vani" "$vani_repo" "$vani_workflow" "$vani_ref" "$vani_corr" "0"

start_ts="$(date +%s)"
deadline_ts=$((start_ts + timeout_sec))

waylode_done=0
waylode_status="pending"
waylode_conclusion=""
waylode_url=""

vani_done=0
vani_status="pending"
vani_conclusion=""
vani_url=""

while true; do
  if [[ "$waylode_done" -eq 0 ]]; then
    if ! row="$(poll_run_state "$waylode_repo" "$waylode_workflow" "$waylode_corr")"; then
      echo "consumer-gate: GitHub API error polling Waylode ($waylode_repo/$waylode_workflow); failing closed" >&2
      write_summary "$waylode_status" "api_error" "$waylode_url" "$vani_status" "$vani_conclusion" "$vani_url"
      exit 1
    fi
    if [[ -n "$row" ]]; then
      IFS=$'\t' read -r _id st conc url <<< "$row"
      waylode_status="${st:-unknown}"
      waylode_conclusion="${conc:-}"
      waylode_url="${url:-}"
      if [[ "$waylode_status" == "completed" ]]; then
        waylode_done=1
        echo "consumer-gate: Waylode completed with conclusion=${waylode_conclusion:-none} (${waylode_url})"
      fi
    fi
  fi

  if [[ "$vani_done" -eq 0 ]]; then
    if ! row="$(poll_run_state "$vani_repo" "$vani_workflow" "$vani_corr")"; then
      echo "consumer-gate: GitHub API error polling Vani ($vani_repo/$vani_workflow); failing closed" >&2
      write_summary "$waylode_status" "$waylode_conclusion" "$waylode_url" "$vani_status" "api_error" "$vani_url"
      exit 1
    fi
    if [[ -n "$row" ]]; then
      IFS=$'\t' read -r _id st conc url <<< "$row"
      vani_status="${st:-unknown}"
      vani_conclusion="${conc:-}"
      vani_url="${url:-}"
      if [[ "$vani_status" == "completed" ]]; then
        vani_done=1
        echo "consumer-gate: Vani completed with conclusion=${vani_conclusion:-none} (${vani_url})"
      fi
    fi
  fi

  if [[ "$waylode_done" -eq 1 && "$vani_done" -eq 1 ]]; then
    break
  fi

  now_ts="$(date +%s)"
  if [[ "$now_ts" -ge "$deadline_ts" ]]; then
    echo "consumer-gate: timed out after ${timeout_sec}s waiting for downstream runs (Waylode=${waylode_status}/${waylode_conclusion:-pending}, Vani=${vani_status}/${vani_conclusion:-pending}); failing closed" >&2
    write_summary "$waylode_status" "${waylode_conclusion:-timed_out}" "$waylode_url" "$vani_status" "${vani_conclusion:-timed_out}" "$vani_url"
    exit 1
  fi

  if [[ "$poll_sec" -gt 0 ]]; then
    remaining=$((deadline_ts - now_ts))
    sleep_for="$poll_sec"
    if [[ "$remaining" -lt "$sleep_for" ]]; then
      sleep_for="$remaining"
    fi
    sleep "$sleep_for"
  fi
done

write_summary "$waylode_status" "$waylode_conclusion" "$waylode_url" "$vani_status" "$vani_conclusion" "$vani_url"

failed=0
if [[ "$waylode_conclusion" != "success" || -z "$waylode_url" ]]; then
  echo "consumer-gate: Waylode compatibility check did not succeed (conclusion=${waylode_conclusion:-none}, url=${waylode_url:-none})" >&2
  failed=1
fi
if [[ "$vani_conclusion" != "success" || -z "$vani_url" ]]; then
  echo "consumer-gate: Vani compatibility check did not succeed (conclusion=${vani_conclusion:-none}, url=${vani_url:-none})" >&2
  failed=1
fi
if [[ "$failed" -ne 0 ]]; then
  exit 1
fi

echo "consumer-gate: PASS"
echo "waylode_run_url=$waylode_url"
echo "vani_run_url=$vani_url"
if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
  printf 'waylode_run_url=%s\n' "$waylode_url" >> "$GITHUB_OUTPUT"
  printf 'vani_run_url=%s\n' "$vani_url" >> "$GITHUB_OUTPUT"
fi
