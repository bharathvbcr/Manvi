#!/usr/bin/env bash
# Start (or stop) the pinned local model server verify.sh's local provider
# gate talks to.
#
#   scripts/local-model-server.sh start CACHE_DIR   download, verify, start, wait
#   scripts/local-model-server.sh stop CACHE_DIR    stop the server start began
#
# The local adapter is the one provider whose live wire contract is free to
# check: its endpoint is a process on this machine. verify.sh already makes one
# real tool-calling round trip to it whenever a local server answers, and
# reported the gate NOT COVERED on every CI runner only because none did. This
# script is that server: llama.cpp's llama-server, at the release pinned in
# scripts/local-model.env, serving a small instruction model with tool
# calling (Qwen2.5-0.5B-Instruct, Q4_K_M) under one alias, on llama.cpp's
# conventional port, which `manvi local --resolve` scans. It runs on the CPU
# (-ngl 0) so a runner's GPU, or the lack of one, is not part of the result.
#
# Every download is checked against the SHA-256 pinned beside its version, and
# a mismatch is a refusal: nothing unverified is extracted or run. Downloads
# are kept in CACHE_DIR, so a cached run makes no request at all.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=local-model.env
. "$here/local-model.env"

usage() {
  printf 'usage: %s start|stop CACHE_DIR\n' "$0" >&2
  exit 2
}

[[ $# -eq 2 ]] || usage
action="$1"
cache="$2"
[[ -n "$cache" ]] || usage
pidfile="$cache/llama-server.pid"
logfile="$cache/llama-server.log"
port="${LOCAL_PROBE_PORT:-8080}"
# LOCAL_PROBE_CTX is what one request may use. llama-server divides -c between its
# slots, so the server is given that much for each of them.
ctx="${LOCAL_PROBE_CTX:-4096}"
slots="${LOCAL_PROBE_SLOTS:-4}"
[[ "$ctx" =~ ^[1-9][0-9]*$ && "$slots" =~ ^[1-9][0-9]*$ ]] || {
  printf 'LOCAL_PROBE_CTX and LOCAL_PROBE_SLOTS must be positive whole numbers\n' >&2
  exit 2
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

# fetch URL DEST SHA256: DEST is kept only if its digest is the pinned one.
fetch() {
  local url="$1" dest="$2" want="$3" got
  if [[ -f "$dest" && "$(sha256_of "$dest")" == "$want" ]]; then
    return 0
  fi
  rm -f "$dest" "$dest.part"
  curl -fsSL --retry 5 --retry-all-errors --connect-timeout 20 --max-time 900 -o "$dest.part" "$url"
  got="$(sha256_of "$dest.part")"
  if [[ "$got" != "$want" ]]; then
    rm -f "$dest.part"
    printf 'refusing %s: sha256 %s, pinned %s\n' "$url" "$got" "$want" >&2
    exit 1
  fi
  mv "$dest.part" "$dest"
}

stop_server() {
  if [[ -f "$pidfile" ]]; then
    local pid
    pid="$(cat "$pidfile")"
    if [[ "$pid" =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null; then
      kill "$pid"
    fi
    rm -f "$pidfile"
  fi
}

case "$action" in
  stop)
    stop_server
    exit 0 ;;
  start) ;;
  *) usage ;;
esac

case "$(uname -s)-$(uname -m)" in
  Linux-x86_64)  asset="ubuntu-x64";   archive_sha="$LLAMA_CPP_SHA256_UBUNTU_X64" ;;
  Darwin-arm64)  asset="macos-arm64";  archive_sha="$LLAMA_CPP_SHA256_MACOS_ARM64" ;;
  *)
    printf 'no pinned llama.cpp build for %s-%s\n' "$(uname -s)" "$(uname -m)" >&2
    exit 1 ;;
esac

mkdir -p "$cache"
archive="$cache/llama-$LLAMA_CPP_VERSION-$asset.tar.gz"
fetch "https://github.com/ggml-org/llama.cpp/releases/download/$LLAMA_CPP_VERSION/llama-$LLAMA_CPP_VERSION-bin-$asset.tar.gz" \
  "$archive" "$archive_sha"
model="$cache/$LOCAL_PROBE_MODEL_FILE"
fetch "https://huggingface.co/$LOCAL_PROBE_MODEL_REPO/resolve/$LOCAL_PROBE_MODEL_REVISION/$LOCAL_PROBE_MODEL_FILE" \
  "$model" "$LOCAL_PROBE_MODEL_SHA256"

bindir="$cache/llama-$LLAMA_CPP_VERSION-$asset"
rm -rf "$bindir"
mkdir -p "$bindir"
tar -xzf "$archive" -C "$bindir" --strip-components=1
server="$bindir/llama-server"
[[ -x "$server" ]] || { printf '%s has no llama-server\n' "$archive" >&2; exit 1; }

stop_server
"$server" -m "$model" --alias "$LOCAL_PROBE_MODEL_ALIAS" --jinja -ngl 0 -c "$((ctx * slots))" -np "$slots" \
  --host 127.0.0.1 --port "$port" >"$logfile" 2>&1 &
echo $! >"$pidfile"

# Bounded: a server that has not loaded a 0.5B model in two minutes is broken,
# and saying so here is clearer than the gate's "cannot reach".
for _ in $(seq 1 120); do
  if ! kill -0 "$(cat "$pidfile")" 2>/dev/null; then
    cat "$logfile" >&2
    printf 'llama-server exited before it was ready\n' >&2
    rm -f "$pidfile"
    exit 1
  fi
  if curl -fs --max-time 2 "http://127.0.0.1:$port/health" >/dev/null 2>&1; then
    printf 'llama-server %s serving %s (%s) on 127.0.0.1:%s\n' \
      "$LLAMA_CPP_VERSION" "$LOCAL_PROBE_MODEL_ALIAS" "$LOCAL_PROBE_MODEL_FILE" "$port"
    exit 0
  fi
  sleep 1
done
cat "$logfile" >&2
stop_server
printf 'llama-server did not become ready within 120s\n' >&2
exit 1
