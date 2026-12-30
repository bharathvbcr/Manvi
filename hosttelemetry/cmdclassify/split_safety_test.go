package cmdclassify

import "testing"

// Phases run in separate shells on two machines. A chain may only be split when
// that cannot change what runs, what it sees, or the exit code.
func TestSplitKeepsTheMeaningOfTheCommand(t *testing.T) {
	for cmd, want := range map[string]Route{
		// Shell state and the last exit code do not cross phases.
		`set -e; xcodebuild test; go test ./...`:        RouteLocal,
		`set -euo pipefail; go test ./...`:              RouteForge,
		`shopt -s globstar; codesign x; go test ./...`:  RouteLocal,
		`trap 'echo x' EXIT; codesign x; go test ./...`: RouteLocal,
		`cargo test; exit $?`:                           RouteForge,
		`cargo test; echo "rc=$?"`:                      RouteForge,
		`cargo test; codesign x; echo $?`:               RouteLocal,
		`umask 077 && codesign x && go test ./...`:      RouteLocal,
		// Compound statements must not be cut open.
		`if true; then codesign x; go test ./...; fi`:       RouteLocal,
		`for p in a b; do go test ./...; codesign $p; done`: RouteLocal,
		`while true; do cargo test; codesign x; done`:       RouteLocal,
		// "a && b; c" runs c even when a fails; phases cannot express that.
		`cargo test && open x; echo done`:           RouteLocal,
		`codesign x; cargo test && open x`:          RouteLocal,
		`cargo test; cargo clippy && go test ./...`: RouteForge,
		`cargo test && open x && echo done`:         RouteSplit,
		`cargo test; open x; echo done`:             RouteSplit,
		// The result of these is a file on the machine that ran them.
		`cargo build --release && ./target/release/app`: RouteLocal,
		`cargo build --release`:                         RouteLocal,
		`cd app && cargo build && cargo test`:           RouteLocal,
		`go build -o bin/x ./cmd/x`:                     RouteLocal,
		`go build ./cmd/x`:                              RouteLocal,
		`go build ./...`:                                RouteForge,
		`go test -coverprofile=c.out ./...`:             RouteLocal,
		`go test -c ./internal/job`:                     RouteLocal,
		`cargo test && cp target/debug/app /tmp`:        RouteLocal,
		// Forge has only the snapshot: a test runs where its setup ran.
		`npm ci && cargo test`:                      RouteForge,
		`make gen && go test ./...`:                 RouteForge,
		`bun install && bun run ci:local`:           RouteForge,
		`codesign x; go test ./...`:                 RouteLocal,
		`npm ci && cargo test && ./deploy.sh`:       RouteLocal,
		`cargo build && cargo test`:                 RouteLocal,
		`cargo test && ./deploy.sh && cargo clippy`: RouteForge,
		`cargo test && cargo clippy && ./deploy.sh`: RouteSplit,
		// Forge has no Python environment and none of the Mac's own paths.
		`pytest -q`:                                   RouteLocal,
		`.venv/bin/python -m pytest`:                  RouteLocal,
		`cargo test && pytest`:                        RouteSplit,
		`cd /Users/me/app && cargo test`:              RouteLocal,
		`cargo test --manifest-path=/Users/me/c.toml`: RouteLocal,
		`CARGO_TARGET_DIR=~/t cargo test`:             RouteLocal,
		`go test ./internal/Users/...`:                RouteForge,
		// Read-only filters are part of the command; anything else is not.
		`cargo test 2>&1 | tail -50`:              RouteForge,
		`cargo test 2>&1 | grep -v ok | head -20`: RouteForge,
		`cargo test | tee out.log`:                RouteLocal,
		`cargo test | tail -5 > out.log`:          RouteLocal,
		`cargo test | sort -o out.log`:            RouteLocal,
		// Wrappers.
		`timeout 600 cargo test`:                RouteForge,
		`timeout -k 5 600 go test -race ./...`:  RouteForge,
		`nice -n 10 cargo test`:                 RouteForge,
		`bash -lc "cargo test && cargo clippy"`: RouteForge,
	} {
		if p := Split(cmd, nil); p.Route != want {
			t.Errorf("%s\n    got %s %+v (%s), want %s", cmd, p.Route, p.Phases, p.Reason, want)
		}
	}
}

// --class overrides the allowlist but never these, however they are wrapped.
func TestLocalOnlyToolsBehindWrappersStayBlocked(t *testing.T) {
	for _, cmd := range []string{
		`sh -c "gcloud auth print-access-token"`,
		`bash -lc 'cd x && firebase deploy'`,
		`sh -c "cargo test | tee x"`,
		`sudo codesign x`, `timeout 5 osascript x`, `nohup brew install x`,
		`caffeinate -i xcodebuild test`, `exec gcloud x`, `xargs git push`,
		`go test -exec xcrun ./...`, `go test -exec "sandbox-exec -p x" ./...`, `go test -exec=xcrun ./...`,
		`CC="xcrun clang" go test ./...`, `go build -toolexec codesign ./...`, `go test -toolexec=/usr/bin/codesign ./...`,
		`bunx firebase-tools@15.33.0 deploy`, `node scripts/ops/firebase-functions-secrets.mjs`,
		`bash -o pipefail -c "gcloud x"`, `cargo test && sh -c 'git -C x push'`,
		`cd x && git pull && cargo test`, `cd x && git stash && cargo test`,
	} {
		if r := Classify(cmd, nil); r.Eligible || !r.HardLocalBlock {
			t.Errorf("%s: %+v, want a hard local block", cmd, r)
		}
	}
	if r := Classify("", []string{"sh", "-c", "gcloud x"}); !r.HardLocalBlock {
		t.Errorf("argv form: %+v, want a hard local block", r)
	}
}
