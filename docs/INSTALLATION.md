# Installation

The [README](../README.md#quick-start) has the short version. This page covers what the installer puts where, the optional components, building from your own Go module, and setup for host applications.

---

## Install from a checkout

`scripts/install.sh` builds and installs two binaries into one managed directory: `manvi`, the harness, and `anthropic-account`, the multi-organisation Anthropic launcher that Waylode, Blitztree and Vani also use.

```bash
git clone https://github.com/bharathvbcr/Manvi.git
cd Manvi
bash scripts/install.sh                    # or: bash scripts/install.sh --prefix ~/.local
```

You need the Go toolchain named in `manvi/go.mod`. Go resolves DevCouncil and gusset through the module proxy at the pinned versions, so this step needs no sibling checkouts.

Put the active bin directory on `PATH` (`~/.devcouncil/current/bin`, or `<prefix>/current/bin` with `--prefix`), then confirm both binaries:

```bash
manvi --version
anthropic-account version
```

`manvi account` runs the same `exec`, `which`, `list`, `doctor` and `version` subcommands as `anthropic-account`; both call `manvi/anthropicaccount`. Run `bash scripts/install.sh --help` for the remaining options, including `--dry-run` and `--clean-legacy`.

## DevCouncil components

MANVI runs without them and reports what is missing. The analysis suite adds code navigation (`devmap`), task leases (`dcstore`), diff checks (`dcverify`), ignore-aware search (`dcgrep`) and redaction (`dcredact`).

```bash
bash scripts/fetch-modules.sh              # clones the pinned DevCouncil and gusset at ../DevCouncil and ../gusset
bash scripts/install.sh --with-components
```

If you already have a DevCouncil checkout, you can install the suite from there instead:

```bash
bash ../DevCouncil/scripts/install.sh analysis
```

The components must match the wire contract stated in the [README](../README.md#recommended-the-devcouncil-components). `manvi doctor` rejects older ones. [Components and Harness](COMPONENTS_AND_HARNESS.md) explains how each binary is found.

## Build from your own Go module

`go get github.com/bharathvbcr/Manvi/manvi` resolves DevCouncil and gusset at the versions `manvi/go.mod` requires. Your `go.mod` needs no `replace` directives.

To build against local checkouts, use a `go.work` file and adjust the paths to your module directory. Do not commit a `replace`: Manvi's release checks refuse one.

```bash
go work init
go work use . ../../DevCouncil/backend/go_orchestrator ../../gusset
```

## Sign in for managed agents

`manvi serve` can run Claude Code and Antigravity for a host such as Waylode. MANVI needs no sign-in of its own, and it removes `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` from the environment of the agents it starts. Sign in to each agent once in your terminal first, using the native executable rather than a shell wrapper.

```bash
# Claude Code, or use a .claude-account / ~/.claude-accounts seat
claude auth login
claude auth status

# Antigravity: run it once to sign in, then verify
agy
agy models
```

`MANVI_CLAUDE_BINARY` and `MANVI_AGY_BINARY` choose a different executable.

## Host applications

Waylode looks for `manvi` on `PATH`, in `~/go/bin`, in Homebrew and at `WAYLODE_MANVI_BIN`. If `WAYLODE_MANVI_BIN` names a file that does not exist, Waylode refuses it and does not search further.

To install from inside Waylode, point `WAYLODE_MANVI_ROOT` at this checkout or use **Help → Set Up Optional Tools**. The older names `GITPULSE_MANVI_BIN` and `GITPULSE_MANVI_ROOT` still work.

Hosts that keep API keys out of the process environment should use the [credential pipe](SERVE_HOST_PLANE.md#credential-handoff-manvi_credential_fd-v1).
