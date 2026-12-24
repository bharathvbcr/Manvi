#!/usr/bin/env bash
# Zero-dependency footprint, cold-startup, peak-RSS, and Go hot-path benchmark gate.
#
# Uses only bash, Go, and python3 (falling back to python on Windows) so no new
# dependencies enter the repository.
#
#   usage: check-footprint-perf.sh [options]
#     --binary PATH         Binary to measure (required unless --bench-only)
#     --kind KIND           Artifact kind: manvi (default), manvi-release, desktop, account
#     --os GOOS             Target OS (default: go env GOOS / uname)
#     --arch GOARCH         Target arch (default: go env GOARCH / uname)
#     --budgets PATH        Budgets env file (default: scripts/footprint-budgets.env)
#     --module-dir PATH     Go module dir for benchmarks (default: <repo>/manvi)
#     --summary-file PATH   Write Markdown summary table to PATH (default: $MANVI_FOOTPRINT_SUMMARY)
#     --skip-startup        Skip cold startup and RSS checks (binary size only)
#     --skip-rss            Skip peak RSS check (automatic on --os windows)
#     --skip-bench          Skip Go hot-path benchmarks
#     --bench-only          Run only Go hot-path benchmarks
#
# A ceiling is enforced only for a platform whose budgets file carries one, and
# the budgets file records the measured value and date beside every ceiling. A
# check with no ceiling for the target platform is reported as NOT COVERED, never
# as passed. Exit status: 0 = every check ran and passed, 1 = a check failed,
# 2 = usage error, 3 = nothing failed but at least one check was NOT COVERED.
#
# Benchmarks run one iteration, so the ceiling covers a cold first call. The Go
# runtime sometimes allocates once in the background during that iteration, which
# reads as 1 allocs/op. Such a stray only ever adds, so a benchmark over its
# ceiling is measured again in fresh processes and judged on the lowest count: a
# real regression is over the ceiling in every one. More iterations would not do:
# they warm the buffer pools and hide a first call's cost.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

BINARY=""
KIND="manvi"
TARGET_OS=""
TARGET_ARCH=""
BUDGETS_FILE="$SCRIPT_DIR/footprint-budgets.env"
MODULE_DIR="$REPO_ROOT/manvi"
SUMMARY_FILE="${MANVI_FOOTPRINT_SUMMARY:-}"
SKIP_STARTUP=0
SKIP_RSS=0
SKIP_BENCH=0
BENCH_ONLY=0

usage() {
  cat >&2 <<'USAGE'
usage: check-footprint-perf.sh [options]
  --binary PATH         Binary to measure (required unless --bench-only)
  --kind KIND           Artifact kind: manvi (default), manvi-release, desktop, account
  --os GOOS             Target OS (default: detected)
  --arch GOARCH         Target arch (default: detected)
  --budgets PATH        Budgets env file (default: scripts/footprint-budgets.env)
  --module-dir PATH     Go module dir for benchmarks (default: <repo>/manvi)
  --summary-file PATH   Write Markdown summary table to PATH
  --skip-startup        Skip cold startup and RSS checks
  --skip-rss            Skip peak RSS check (automatic on windows)
  --skip-bench          Skip Go hot-path benchmarks
  --bench-only          Run only Go hot-path benchmarks
USAGE
  exit 2
}

while (( $# > 0 )); do
  case "$1" in
    --binary)
      shift
      [[ -n "${1:-}" ]] || usage
      BINARY="$1" ;;
    --kind)
      shift
      [[ -n "${1:-}" ]] || usage
      KIND="$1" ;;
    --os)
      shift
      [[ -n "${1:-}" ]] || usage
      TARGET_OS="$1" ;;
    --arch)
      shift
      [[ -n "${1:-}" ]] || usage
      TARGET_ARCH="$1" ;;
    --budgets)
      shift
      [[ -n "${1:-}" ]] || usage
      BUDGETS_FILE="$1" ;;
    --module-dir)
      shift
      [[ -n "${1:-}" ]] || usage
      MODULE_DIR="$1" ;;
    --summary-file)
      shift
      [[ -n "${1:-}" ]] || usage
      SUMMARY_FILE="$1" ;;
    --skip-startup) SKIP_STARTUP=1 ;;
    --skip-rss) SKIP_RSS=1 ;;
    --skip-bench) SKIP_BENCH=1 ;;
    --bench-only) BENCH_ONLY=1 ;;
    -h|--help) usage ;;
    *)
      printf 'check-footprint-perf: unknown option: %s\n' "$1" >&2
      usage ;;
  esac
  shift
done

if (( BENCH_ONLY == 0 )) && [[ -z "$BINARY" ]]; then
  printf 'check-footprint-perf: --binary is required unless --bench-only is set\n' >&2
  usage
fi

case "$KIND" in
  manvi|manvi-release|desktop|account) ;;
  *)
    printf 'check-footprint-perf: unsupported --kind: %s (expected manvi, manvi-release, desktop, or account)\n' "$KIND" >&2
    exit 2 ;;
esac

if [[ ! -f "$BUDGETS_FILE" ]]; then
  printf 'check-footprint-perf: budgets file not found: %s\n' "$BUDGETS_FILE" >&2
  exit 2
fi

PYTHON_BIN=""
if command -v python3 >/dev/null 2>&1; then
  PYTHON_BIN="python3"
elif command -v python >/dev/null 2>&1; then
  PYTHON_BIN="python"
else
  printf 'check-footprint-perf: python3 is required\n' >&2
  exit 2
fi

detect_os() {
  if command -v go >/dev/null 2>&1; then
    local g
    g="$(go env GOOS 2>/dev/null || true)"
    if [[ -n "$g" ]]; then
      printf '%s\n' "$g"
      return 0
    fi
  fi
  case "$(uname -s)" in
    Linux) printf 'linux\n' ;;
    Darwin) printf 'darwin\n' ;;
    MINGW*|MSYS*|CYGWIN*) printf 'windows\n' ;;
    *) uname -s | tr '[:upper:]' '[:lower:]' ;;
  esac
}

detect_arch() {
  if command -v go >/dev/null 2>&1; then
    local g
    g="$(go env GOARCH 2>/dev/null || true)"
    if [[ -n "$g" ]]; then
      printf '%s\n' "$g"
      return 0
    fi
  fi
  case "$(uname -m)" in
    x86_64|amd64) printf 'amd64\n' ;;
    aarch64|arm64) printf 'arm64\n' ;;
    *) uname -m ;;
  esac
}

if [[ -z "$TARGET_OS" ]]; then
  TARGET_OS="$(detect_os)"
fi
if [[ -z "$TARGET_ARCH" ]]; then
  TARGET_ARCH="$(detect_arch)"
fi

if [[ "$TARGET_OS" == "windows" ]]; then
  SKIP_RSS=1
fi

# Source budgets after CLI parsing so --budgets can override defaults.
# shellcheck source=scripts/footprint-budgets.env
source "$BUDGETS_FILE"

STARTUP_RUNS="${STARTUP_RUNS:-5}"

target_key="$(printf '%s_%s' "$TARGET_OS" "$TARGET_ARCH" | tr '[:lower:]' '[:upper:]')"

lookup_budget() {
  local var_name="$1"
  eval "printf '%s' \"\${${var_name}:-}\""
}

# Store summary rows in a temp file so the script works on bash 3.2.
SUMMARY_ROWS="$(mktemp)"
BENCH_ROWS="$(mktemp)"
cleanup() {
  rm -f "$SUMMARY_ROWS" "$BENCH_ROWS"
}
trap cleanup EXIT

FAILURES=0
NOT_COVERED=0
record_fail() {
  printf 'FAIL: %s\n' "$1" >&2
  FAILURES=$(( FAILURES + 1 ))
}
# not_covered WHAT BUDGET_VAR: the budgets file holds no measured ceiling for
# this platform, so the check did not run. It is named, not passed.
not_covered() {
  printf 'footprint: NOT COVERED: %s has no measured ceiling for %s/%s (%s); the check did not run\n' "$1" "$TARGET_OS" "$TARGET_ARCH" "$2"
  printf '| %s | not measured | none (%s) | NOT COVERED |\n' "$1" "$2" >>"$SUMMARY_ROWS"
  NOT_COVERED=$(( NOT_COVERED + 1 ))
}

# ------------------------------------------------------------------ 1. Binary size, startup, RSS
if (( BENCH_ONLY == 0 )); then
  if [[ ! -f "$BINARY" ]]; then
    printf 'check-footprint-perf: binary not found: %s\n' "$BINARY" >&2
    exit 1
  fi

  case "$KIND" in
    manvi)         size_var="MANVI_MAX_BYTES_${target_key}" ;;
    manvi-release) size_var="MANVI_RELEASE_MAX_BYTES_${target_key}" ;;
    desktop) size_var="MANVI_DESKTOP_MAX_BYTES_${target_key}" ;;
    account) size_var="ANTHROPIC_ACCOUNT_MAX_BYTES_${target_key}" ;;
  esac
  max_bytes="$(lookup_budget "$size_var")"
  if [[ -z "$max_bytes" ]]; then
    not_covered "${KIND} binary size" "$size_var"
  else
  size_bytes="$("$PYTHON_BIN" -c 'import os, sys; print(os.path.getsize(sys.argv[1]))' "$BINARY")"
  size_mib="$("$PYTHON_BIN" -c 'import sys; print(f"{int(sys.argv[1]) / (1024*1024):.2f}")' "$size_bytes")"
  max_mib="$("$PYTHON_BIN" -c 'import sys; print(f"{int(sys.argv[1]) / (1024*1024):.2f}")' "$max_bytes")"

  if (( size_bytes > max_bytes )); then
    record_fail "${KIND} binary size ${size_bytes} B (${size_mib} MiB) exceeds ${TARGET_OS}/${TARGET_ARCH} ceiling ${max_bytes} B (${max_mib} MiB)"
    printf '| %s binary size | %s B (%s MiB) | <= %s B (%s MiB) | FAIL |\n' "$KIND" "$size_bytes" "$size_mib" "$max_bytes" "$max_mib" >>"$SUMMARY_ROWS"
  else
    printf 'footprint: %s binary size = %s B (%s MiB) <= %s B (%s MiB) [OK]\n' "$KIND" "$size_bytes" "$size_mib" "$max_bytes" "$max_mib"
    printf '| %s binary size | %s B (%s MiB) | <= %s B (%s MiB) | PASS |\n' "$KIND" "$size_bytes" "$size_mib" "$max_bytes" "$max_mib" >>"$SUMMARY_ROWS"
  fi
  fi

  if (( SKIP_STARTUP == 0 )); then
    case "$KIND" in
      manvi-release) startup_var="MANVI_RELEASE_MAX_STARTUP_MS_${target_key}"; rss_var="MANVI_RELEASE_MAX_RSS_KIB_${target_key}" ;;
      *)             startup_var="MANVI_MAX_STARTUP_MS_${target_key}"; rss_var="MANVI_MAX_RSS_KIB_${target_key}" ;;
    esac
    max_startup_ms="$(lookup_budget "$startup_var")"
    if [[ -z "$max_startup_ms" ]]; then
      not_covered "${KIND} cold startup" "$startup_var"
      if (( SKIP_RSS == 0 )); then
        not_covered "${KIND} peak RSS" "$rss_var"
      fi
      SKIP_STARTUP=1
    fi
  fi

  if (( SKIP_STARTUP == 0 )); then
    max_rss_kib=""
    if (( SKIP_RSS == 0 )); then
      max_rss_kib="$(lookup_budget "$rss_var")"
      if [[ -z "$max_rss_kib" ]]; then
        not_covered "${KIND} peak RSS" "$rss_var"
        SKIP_RSS=1
      fi
    fi

    measure_out=""
    measure_status=0
    measure_out="$("$PYTHON_BIN" - "$BINARY" "$STARTUP_RUNS" "$SKIP_RSS" <<'PY'
import os, subprocess, sys, time

binary = sys.argv[1]
runs = int(sys.argv[2])
skip_rss = int(sys.argv[3]) != 0

env = os.environ.copy()
env["MANVI_HARNESS_INIT_ENABLED"] = "false"

times_ms = []
for _ in range(runs):
    t0 = time.perf_counter()
    proc = subprocess.run([binary, "version"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    t1 = time.perf_counter()
    if proc.returncode != 0:
        sys.stderr.write(f"binary version exited {proc.returncode}: {proc.stderr.decode(errors='replace')}\n")
        sys.exit(proc.returncode or 1)
    times_ms.append((t1 - t0) * 1000.0)

min_ms = min(times_ms)
max_rss_kib = -1
if not skip_rss and sys.platform != "win32":
    import resource
    ru = resource.getrusage(resource.RUSAGE_CHILDREN)
    if sys.platform == "darwin":
        max_rss_kib = int(ru.ru_maxrss // 1024)
    else:
        max_rss_kib = int(ru.ru_maxrss)

print(f"min_ms={min_ms:.3f}")
print("runs_ms=" + ",".join(f"{t:.3f}" for t in times_ms))
print(f"max_rss_kib={max_rss_kib}")
PY
)" || measure_status=$?

    if (( measure_status != 0 )); then
      record_fail "${KIND} version failed during startup measurement (exit ${measure_status})"
      printf '| %s cold startup (min of %s) | error (exit %s) | <= %s ms | FAIL |\n' "$KIND" "$STARTUP_RUNS" "$measure_status" "$max_startup_ms" >>"$SUMMARY_ROWS"
    else
      min_ms="$(awk -F= '$1=="min_ms"{print $2}' <<<"$measure_out")"
      runs_ms="$(awk -F= '$1=="runs_ms"{print $2}' <<<"$measure_out")"
      max_rss_kib_val="$(awk -F= '$1=="max_rss_kib"{print $2}' <<<"$measure_out")"

      startup_ok="$("$PYTHON_BIN" -c 'import sys; print("1" if float(sys.argv[1]) <= float(sys.argv[2]) else "0")' "$min_ms" "$max_startup_ms")"
      if [[ "$startup_ok" != "1" ]]; then
        record_fail "${KIND} cold startup min-of-${STARTUP_RUNS} ${min_ms} ms (runs: ${runs_ms}) exceeds ${TARGET_OS}/${TARGET_ARCH} ceiling ${max_startup_ms} ms"
        printf '| %s cold startup (min of %s) | %s ms | <= %s ms | FAIL |\n' "$KIND" "$STARTUP_RUNS" "$min_ms" "$max_startup_ms" >>"$SUMMARY_ROWS"
      else
        printf 'footprint: %s cold startup (min of %s) = %s ms (runs: %s) <= %s ms [OK]\n' "$KIND" "$STARTUP_RUNS" "$min_ms" "$runs_ms" "$max_startup_ms"
        printf '| %s cold startup (min of %s) | %s ms | <= %s ms | PASS |\n' "$KIND" "$STARTUP_RUNS" "$min_ms" "$max_startup_ms" >>"$SUMMARY_ROWS"
      fi

      if (( SKIP_RSS == 0 )); then
        if [[ -z "$max_rss_kib_val" || "$max_rss_kib_val" -lt 0 ]]; then
          record_fail "${KIND} peak RSS could not be measured on ${TARGET_OS}/${TARGET_ARCH}"
          printf '| %s peak RSS | unavailable | <= %s KiB | FAIL |\n' "$KIND" "$max_rss_kib" >>"$SUMMARY_ROWS"
        elif (( max_rss_kib_val > max_rss_kib )); then
          record_fail "${KIND} peak RSS ${max_rss_kib_val} KiB exceeds ${TARGET_OS}/${TARGET_ARCH} ceiling ${max_rss_kib} KiB"
          printf '| %s peak RSS | %s KiB | <= %s KiB | FAIL |\n' "$KIND" "$max_rss_kib_val" "$max_rss_kib" >>"$SUMMARY_ROWS"
        else
          printf 'footprint: %s peak RSS = %s KiB <= %s KiB [OK]\n' "$KIND" "$max_rss_kib_val" "$max_rss_kib"
          printf '| %s peak RSS | %s KiB | <= %s KiB | PASS |\n' "$KIND" "$max_rss_kib_val" "$max_rss_kib" >>"$SUMMARY_ROWS"
        fi
      fi
    fi
  fi
fi

# ------------------------------------------------------------------ 2. Go hot-path benchmarks
bench_budgets=""
if (( SKIP_BENCH == 0 )); then
  bench_budgets_var="BENCH_BUDGETS_${target_key}"
  bench_budgets="$(lookup_budget "$bench_budgets_var")"
  if [[ -z "$bench_budgets" ]]; then
    not_covered "Go hot-path benchmarks (allocs/op)" "$bench_budgets_var"
    SKIP_BENCH=1
  fi
fi
if (( SKIP_BENCH == 0 )); then
  if [[ ! -d "$MODULE_DIR" ]]; then
    printf 'check-footprint-perf: Go module directory not found: %s\n' "$MODULE_DIR" >&2
    exit 1
  fi

  bench_status=0
  "$PYTHON_BIN" - "$MODULE_DIR" "$BENCH_ROWS" "$bench_budgets" <<'PY' || bench_status=$?
import os, re, subprocess, sys

module_dir = sys.argv[1]
bench_rows_path = sys.argv[2]
budgets_raw = sys.argv[3]

# Parse budget lines: <pkg> <regex> <bench_name> <max_allocs_op>
groups = []       # ordered list of (pkg, regex)
group_seen = set()
expected = {}     # (pkg, regex) -> list of (bench_name, max_allocs)

for lineno, raw in enumerate(budgets_raw.splitlines(), 1):
    line = raw.strip()
    if not line or line.startswith("#"):
        continue
    parts = line.split()
    if len(parts) != 4:
        sys.stderr.write(f"check-footprint-perf: malformed BENCH_BUDGETS line {lineno}: {line}\n")
        sys.exit(2)
    pkg, regex, name, ceiling_s = parts
    try:
        ceiling = int(ceiling_s)
    except ValueError:
        sys.stderr.write(f"check-footprint-perf: invalid allocs/op ceiling on line {lineno}: {ceiling_s}\n")
        sys.exit(2)
    key = (pkg, regex)
    if key not in group_seen:
        group_seen.add(key)
        groups.append(key)
        expected[key] = []
    expected[key].append((name, ceiling))

if not groups:
    sys.stderr.write("check-footprint-perf: BENCH_BUDGETS is empty\n")
    sys.exit(2)

# Match standard Go benchmark output lines:
# BenchmarkFoo/bar-4   1   1234 ns/op   567 B/op   89 allocs/op
BENCH_LINE = re.compile(
    r"^(Benchmark\S+?)(?:-\d+)?\s+\d+\s+([0-9.]+)\s+ns/op.*?(\d+)\s+B/op\s+(\d+)\s+allocs/op\s*$"
)

# Fresh processes a benchmark over its ceiling gets, the first one included.
BENCH_RUNS = 5

failures = 0
summary_lines = []


def run_group(pkg, regex):
    """One iteration of each benchmark in a new process: (process, {name: (ns, bytes, allocs)})."""
    cmd = ["go", "test", "-run", "^$", "-benchmem", "-benchtime=1x", f"-bench={regex}", pkg]
    proc = subprocess.run(cmd, cwd=module_dir, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    observed = {}
    for out_line in proc.stdout.splitlines():
        m = BENCH_LINE.match(out_line.strip())
        if m:
            observed[m.group(1)] = (m.group(2), int(m.group(3)), int(m.group(4)))
    return proc, observed


for pkg, regex in groups:
    samples = {name: [] for name, _ in expected[(pkg, regex)]}
    for _ in range(BENCH_RUNS):
        proc, observed = run_group(pkg, regex)
        if proc.returncode != 0:
            break
        for name in samples:
            if name in observed:
                samples[name].append(observed[name])
        # Repeat only for a measured benchmark that has been over its ceiling every time.
        if not any(samples[n] and min(x[2] for x in samples[n]) > c for n, c in expected[(pkg, regex)]):
            break
    if proc.returncode != 0:
        sys.stderr.write(f"FAIL: go benchmark {pkg} ({regex}) exited {proc.returncode}:\n{proc.stdout}\n")
        for name, ceiling in expected[(pkg, regex)]:
            summary_lines.append(f"| `{name}` | error (exit {proc.returncode}) | <= {ceiling} allocs/op | FAIL |")
        failures += 1
        continue

    for name, ceiling in expected[(pkg, regex)]:
        if not samples[name]:
            sys.stderr.write(f"FAIL: benchmark {name} in {pkg} produced no allocs/op measurement\n")
            summary_lines.append(f"| `{name}` | missing | <= {ceiling} allocs/op | FAIL |")
            failures += 1
            continue
        ns_op, b_op, allocs_op = min(samples[name], key=lambda x: x[2])
        repeats = ""
        if len(samples[name]) > 1:
            repeats = f"; lowest of {len(samples[name])} runs: {', '.join(str(x[2]) for x in samples[name])}"
        if allocs_op > ceiling:
            sys.stderr.write(
                f"FAIL: benchmark {name} allocated {allocs_op} allocs/op (ceiling {ceiling}, {b_op} B/op, {ns_op} ns/op{repeats})\n"
            )
            summary_lines.append(f"| `{name}` | {allocs_op} allocs/op ({b_op} B/op) | <= {ceiling} allocs/op | FAIL |")
            failures += 1
        else:
            print(f"bench: {name} = {allocs_op} allocs/op <= {ceiling} ({b_op} B/op, {ns_op} ns/op{repeats}) [OK]")
            summary_lines.append(f"| `{name}` | {allocs_op} allocs/op ({b_op} B/op) | <= {ceiling} allocs/op | PASS |")

with open(bench_rows_path, "w", encoding="utf-8") as fh:
    for row in summary_lines:
        fh.write(row + "\n")

if failures:
    sys.exit(1)
PY

  if (( bench_status != 0 )); then
    FAILURES=$(( FAILURES + 1 ))
  fi
fi

# ------------------------------------------------------------------ 3. Optional Markdown summary
if [[ -n "$SUMMARY_FILE" ]]; then
  {
    printf '### Footprint and benchmark gate (%s/%s)\n\n' "$TARGET_OS" "$TARGET_ARCH"
    if [[ -s "$SUMMARY_ROWS" ]]; then
      printf '| metric | measured | budget | status |\n'
      printf '| --- | ---: | ---: | :---: |\n'
      cat "$SUMMARY_ROWS"
      printf '\n'
    fi
    if [[ -s "$BENCH_ROWS" ]]; then
      printf '| benchmark | measured | budget | status |\n'
      printf '| --- | ---: | ---: | :---: |\n'
      cat "$BENCH_ROWS"
      printf '\n'
    fi
  } >"$SUMMARY_FILE"
fi

if (( FAILURES > 0 )); then
  printf 'check-footprint-perf: %d gate check(s) failed\n' "$FAILURES" >&2
  exit 1
fi
if (( NOT_COVERED > 0 )); then
  printf 'check-footprint-perf: NOT COVERED: %d check(s) had no measured ceiling for %s/%s and did not run\n' "$NOT_COVERED" "$TARGET_OS" "$TARGET_ARCH" >&2
  exit 3
fi
