#!/usr/bin/env bash
# Preflight and provisioning helper for self-hosted Linux GPU GitHub Actions
# runners executing local manvibench sweeps (ollama, vllm, or lm-studio).
#
# Usage:
#   bash scripts/setup-gpu-runner.sh --check [--runtime ollama|vllm|lm-studio]
#   bash scripts/setup-gpu-runner.sh --print-registration
#
# Guardrails:
# - Self-hosted GPU runners MUST be registered with labels: self-hosted,linux,gpu
# - Self-hosted GPU runners MUST NEVER execute untrusted pull_request code from forks
# - OS containment (bwrap) MUST be available and enabled (no --allow-uncontained)
# - Single-model residency MUST be enforced (no --share-gpu)
set -euo pipefail

mode="check"
runtime="${LOCAL_RUNTIME:-ollama}"
base_url="${LOCAL_BASE_URL:-}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --check)
      mode="check"
      shift
      ;;
    --print-registration)
      mode="print-registration"
      shift
      ;;
    --runtime)
      runtime="${2:?--runtime requires a value}"
      shift 2
      ;;
    --base-url)
      base_url="${2:?--base-url requires a value}"
      shift 2
      ;;
    -h|--help)
      sed -n '2,15p' "$0"
      exit 0
      ;;
    *)
      echo "setup-gpu-runner: unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

case "$runtime" in
  ollama|vllm|lm-studio) ;;
  *)
    echo "setup-gpu-runner: unsupported runtime '$runtime' (want ollama, vllm, or lm-studio)" >&2
    exit 2
    ;;
esac

if [[ "$mode" == "print-registration" ]]; then
  cat <<'EOF'
# Register a dedicated, repository-scoped GitHub Actions self-hosted GPU runner:
#   1. Provision a dedicated Linux host with an NVIDIA GPU, Docker/systemd,
#      bubblewrap (`bwrap`), Go 1.27+, Python 3.11+, and your chosen local
#      runtime (`ollama`, `vllm`, or `lm-studio`).
#   2. Download the official actions/runner tarball from GitHub Releases and
#      verify its SHA-256 digest before extracting.
#   3. Configure with labels `self-hosted,linux,gpu` and `--ephemeral` (or a
#      clean workspace hook) in a runner group restricted to protected branches
#      and tags (never fork pull requests):
#
#      ./config.sh \
#        --url https://github.com/bharathvbcr/Manvi \
#        --token <REGISTRATION_TOKEN> \
#        --labels self-hosted,linux,gpu \
#        --work _work \
#        --unattended
#   4. Verify host readiness with:
#      bash scripts/setup-gpu-runner.sh --check --runtime ollama
EOF
  exit 0
fi

# --check mode: fail closed on missing OS containment, GPU, or runtime health.
if [[ "$(uname -s)" != "Linux" ]]; then
  echo "setup-gpu-runner: Linux host required for self-hosted GPU runner (got $(uname -s))" >&2
  exit 1
fi

if ! command -v bwrap >/dev/null 2>&1; then
  echo "setup-gpu-runner: bubblewrap (bwrap) is required for OS containment" >&2
  exit 1
fi

if ! command -v nvidia-smi >/dev/null 2>&1; then
  echo "setup-gpu-runner: nvidia-smi not found; GPU driver/runtime is missing" >&2
  exit 1
fi

gpu_info="$(nvidia-smi --query-gpu=name,memory.total --format=csv,noheader 2>/dev/null | head -n 1 || true)"
if [[ -z "$gpu_info" ]]; then
  echo "setup-gpu-runner: nvidia-smi reported no active GPU" >&2
  exit 1
fi

if ! command -v python3 >/dev/null 2>&1; then
  echo "setup-gpu-runner: python3 is required for hidden-test verification and compare.py" >&2
  exit 1
fi

# Resolve default loopback endpoint for the requested local runtime.
if [[ -z "$base_url" ]]; then
  case "$runtime" in
    ollama)    base_url="http://127.0.0.1:11434" ;;
    vllm)      base_url="http://127.0.0.1:8000" ;;
    lm-studio) base_url="http://127.0.0.1:1234" ;;
  esac
fi

# Enforce loopback-only target so single-model GPU residency checks describe this host.
if [[ ! "$base_url" =~ ^https?://(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?(/.*)?$ ]]; then
  echo "setup-gpu-runner: local runtime base URL must target loopback (got '$base_url')" >&2
  exit 1
fi

probe_url="$base_url"
case "$runtime" in
  ollama)    probe_url="${base_url%/}/api/tags" ;;
  vllm)      probe_url="${base_url%/}/v1/models" ;;
  lm-studio) probe_url="${base_url%/}/v1/models" ;;
esac

if ! curl -fsS --max-time 5 "$probe_url" >/dev/null 2>&1; then
  echo "setup-gpu-runner: local runtime '$runtime' is not responding at $probe_url" >&2
  exit 1
fi

echo "setup-gpu-runner: OK (gpu='${gpu_info}', runtime='${runtime}', endpoint='${base_url}', containment=bwrap)"
