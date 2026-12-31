package cmdclassify

import (
	"errors"
	"testing"
)

func TestTokenizeQuotesEscapesAndRedirects(t *testing.T) {
	stmts, err := TokenizeStatements(`go test -run "TestA>B" ./... 2>&1 >/dev/null`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(stmts) != 1 {
		t.Fatalf("got %d statements, want 1", len(stmts))
	}
	got := stmts[0].Tokens
	if len(got) != 9 {
		t.Fatalf("got %d tokens (%+v), want 9", len(got), got)
	}
	if got[3].Kind != TokenWord || got[3].Value != "TestA>B" || !got[3].Quoted {
		t.Fatalf("token[3] = %+v, want quoted word TestA>B", got[3])
	}
	if got[5].Kind != TokenOp || got[5].Value != ">&" || got[5].FD != "2" {
		t.Fatalf("token[5] = %+v, want fd=2 op=>&", got[5])
	}
	if got[6].Kind != TokenWord || got[6].Value != "1" {
		t.Fatalf("token[6] = %+v, want word 1", got[6])
	}
	if got[7].Kind != TokenOp || got[7].Value != ">" {
		t.Fatalf("token[7] = %+v, want op >", got[7])
	}
	if got[8].Kind != TokenWord || got[8].Value != "/dev/null" {
		t.Fatalf("token[8] = %+v, want word /dev/null", got[8])
	}
}

func TestTokenizeErrorsFailClosed(t *testing.T) {
	unbalanced := []string{
		`go test "unclosed`,
		`go test 'unclosed`,
		`go test trailing\`,
	}
	for _, cmd := range unbalanced {
		if _, err := TokenizeStatements(cmd); !errors.Is(err, ErrUnbalancedQuote) {
			t.Errorf("TokenizeStatements(%q) err = %v, want ErrUnbalancedQuote", cmd, err)
		}
	}

	unsupported := []string{
		"cat <<EOF\nhi\nEOF",
		"cat <<-EOF",
		"cat <<<hi",
		"(cargo test)",
		"diff <(a) <(b)",
		"cargo test >(cat)",
		"echo $(cargo test)",
		"echo `cargo test`",
		"cargo test | tee out.log",
		"cargo test |& tee out.log",
		"cargo test || echo fail",
		"cargo test &",
		"cargo test\necho done",
		"&& cargo test",
		"cargo test &&",
	}
	for _, cmd := range unsupported {
		if _, err := TokenizeStatements(cmd); !errors.Is(err, ErrUnsupportedConstruct) {
			t.Errorf("TokenizeStatements(%q) err = %v, want ErrUnsupportedConstruct", cmd, err)
		}
	}
}

func TestClassifyAllowlistAndFalsePositiveFixes(t *testing.T) {
	cases := []struct {
		shell string
		argv  []string
		want  Class
	}{
		{shell: "go test -race ./...", want: ClassHeavy},
		{shell: "go test ./internal/job", want: ClassLight},
		{shell: "go test ./internal/security/...", want: ClassHeavy},
		{shell: `go test -run "TestA>B" ./...`, want: ClassHeavy},
		{shell: `go test -run 'TestA>B' ./...`, want: ClassHeavy},
		{shell: `go test -run TestA\>B ./...`, want: ClassHeavy},
		{shell: "go test ./... >/dev/null 2>&1", want: ClassHeavy},
		{shell: "go build ./...", want: ClassHeavy},
		{shell: "cargo test --locked", want: ClassHeavy},
		{shell: "cargo test open_socket", want: ClassHeavy},
		{shell: "cargo test open-socket", want: ClassHeavy},
		{shell: "cargo clippy --all-targets", want: ClassLight},
		{shell: "bash verify.sh", want: ClassHeavy},
		{shell: "./verify.sh --leg go-test", want: ClassHeavy},
		{shell: "node scripts/ci-local.mjs --continue", want: ClassHeavy},
		{shell: "make ci-local", want: ClassHeavy},
		{shell: "bun run ci:local", want: ClassHeavy},
		{shell: "cd manvi && go test ./devcouncil", want: ClassLight},
		{shell: "cargo clippy && cargo test --workspace", want: ClassHeavy},
		{argv: []string{"go", "test", "./..."}, want: ClassHeavy},
	}
	for _, tc := range cases {
		res := Classify(tc.shell, tc.argv)
		if !res.Eligible || res.HardLocalBlock || res.DefaultClass != tc.want {
			t.Errorf("Classify(%q, %v) = %+v, want Eligible=true HardLocalBlock=false DefaultClass=%q", tc.shell, tc.argv, res, tc.want)
		}
	}
}

func TestClassifyHardLocalBlocksAndNonAllowlisted(t *testing.T) {
	hardBlocked := []string{
		"VERTEX_API_KEY=secret go test ./...",
		"GOOGLE_APPLICATION_CREDENTIALS=/tmp/k.json go test ./...",
		"ANTHROPIC_API_KEY=sk-1 cargo test",
		"OPENAI_API_KEY=sk-1 pytest",
		"GEMINI_API_KEY=x python train.py",
		"AWS_SECRET_ACCESS_KEY=x go test ./...",
		"AWS_ACCESS_KEY_ID=x go test ./...",
		"GH_TOKEN=x go test ./...",
		"GITHUB_TOKEN=x go test ./...",
		"FIREBASE_TOKEN=x go test ./...",
		"STRIPE_SECRET_KEY=x go test ./...",
		"xcodebuild test",
		"/usr/bin/codesign --verify app",
		"env FOO=1 security find-generic-password",
		"git commit -m x",
		"git -C sub push origin main",
		"git branch -D old",
		"go test ./... > /tmp/out.txt",
		"go test ./... >> /tmp/out.txt",
		`eval "cargo test"`,
		"(cargo test)",
		"cargo test | tee out.txt",
		"cargo test || echo fail",
		"cd sub && cargo test && codesign --verify app",
		"export FOO=1 && cargo test && codesign --verify app",
		"unset FOO && cargo test && codesign --verify app",
		"FOO=1; cargo test && codesign --verify app",
	}
	for _, cmd := range hardBlocked {
		res := Classify(cmd, nil)
		if res.Eligible || !res.HardLocalBlock {
			t.Errorf("Classify(%q) = %+v, want Eligible=false HardLocalBlock=true", cmd, res)
		}
	}

	// Non-allowlisted commands without hard local blocks may be overridden via --class.
	softLocal := []string{
		"python train.py",
		"ls -la",
		"git status",
		"echo go test local-fallback",
	}
	for _, cmd := range softLocal {
		res := Classify(cmd, nil)
		if res.Eligible || res.HardLocalBlock {
			t.Errorf("Classify(%q) = %+v, want Eligible=false HardLocalBlock=false", cmd, res)
		}
	}
}

func TestSplitMixedChains(t *testing.T) {
	t.Run("forge heavy then local codesign with &&", func(t *testing.T) {
		plan := Split("cargo test --workspace && codesign --verify app", nil)
		if plan.Route != RouteSplit || plan.Class != ClassHeavy || len(plan.Phases) != 2 {
			t.Fatalf("unexpected plan: %+v", plan)
		}
		if plan.Phases[0].Route != RouteForge || plan.Phases[0].Class != ClassHeavy || plan.Phases[0].Command != "cargo test --workspace" || plan.Phases[0].Operator != "" {
			t.Fatalf("unexpected phase[0]: %+v", plan.Phases[0])
		}
		if plan.Phases[1].Route != RouteLocal || !plan.Phases[1].HardLocalBlock || plan.Phases[1].Command != "codesign --verify app" || plan.Phases[1].Operator != "&&" {
			t.Fatalf("unexpected phase[1]: %+v", plan.Phases[1])
		}
	})

	t.Run("semicolon mixed chain preserves operator", func(t *testing.T) {
		plan := Split("cargo test --release; codesign --verify app", nil)
		if plan.Route != RouteSplit || len(plan.Phases) != 2 {
			t.Fatalf("unexpected plan: %+v", plan)
		}
		if plan.Phases[1].Operator != ";" {
			t.Fatalf("phase[1].Operator = %q, want ';'", plan.Phases[1].Operator)
		}
	})

	t.Run("adjacent forge phases coalesce", func(t *testing.T) {
		plan := Split("cargo test --release && cargo clippy && codesign --verify app", nil)
		if plan.Route != RouteSplit || len(plan.Phases) != 2 {
			t.Fatalf("unexpected plan: %+v", plan)
		}
		if plan.Phases[0].Command != "cargo test --release && cargo clippy" || plan.Phases[0].Class != ClassHeavy {
			t.Fatalf("unexpected coalesced forge phase: %+v", plan.Phases[0])
		}
		if plan.Phases[1].Command != "codesign --verify app" || plan.Phases[1].Route != RouteLocal {
			t.Fatalf("unexpected local phase: %+v", plan.Phases[1])
		}
	})

	t.Run("stateful mixed chain fails closed to local", func(t *testing.T) {
		plan := Split("cd sub && cargo test && codesign --verify app", nil)
		if plan.Route != RouteLocal || !plan.HardLocalBlock || len(plan.Phases) != 0 {
			t.Fatalf("stateful mixed chain should stay local: %+v", plan)
		}
	})
}

// A build is run for the files it leaves, and forge has no Python environment, so
// these stay on the Mac by default. Each
// keeps its class for lease sizing, and --class or --artifact can still send it.
func TestCommandsThatNeedTheMacCanBeOverridden(t *testing.T) {
	for _, tc := range []struct {
		shell string
		want  Class
	}{
		{shell: "pytest", want: ClassHeavy},
		{shell: "python3 -m pytest tests/", want: ClassHeavy},
		{shell: "CUDA_VISIBLE_DEVICES=0 python train.py", want: ClassGPU},
		{shell: "torchrun --nproc_per_node=1 train.py", want: ClassGPU},
		{shell: "go build -race ./cmd/manvi", want: ClassHeavy},
		{shell: "go build ./cmd/manvi", want: ClassLight},
		{shell: "cargo build --release", want: ClassHeavy},
		{shell: "cargo +nightly build --workspace", want: ClassHeavy},
		{shell: "nvcc kernel.cu -o kernel", want: ClassGPU},
	} {
		if r := Classify(tc.shell, nil); r.Eligible || r.HardLocalBlock || r.DefaultClass != tc.want {
			t.Errorf("Classify(%q) = %+v, want a soft local route of class %q", tc.shell, r, tc.want)
		}
	}
}

func TestMacLeaseClass(t *testing.T) {
	cases := []struct {
		shell string
		argv  []string
		want  Class
	}{
		// Parsed heavy & GPU workloads
		{shell: "go build ./...", want: ClassHeavy},
		{shell: "go build -race ./cmd/manvi", want: ClassHeavy},
		{shell: "cargo build --release", want: ClassHeavy},
		{shell: "cargo build --workspace", want: ClassHeavy},
		{shell: "cargo test", want: ClassHeavy},
		{shell: "cargo test open_socket", want: ClassHeavy},
		{shell: "go test ./...", want: ClassHeavy},
		{shell: "go test -race ./devcouncil", want: ClassHeavy},
		{shell: "go test ./internal/security/...", want: ClassHeavy},
		{shell: `go test -run "TestA>B" ./...`, want: ClassHeavy},
		{shell: "./verify.sh", want: ClassHeavy},
		{shell: "pytest", want: ClassHeavy},
		{shell: "nvcc kernel.cu -o kernel", want: ClassHeavy},
		{shell: "cargo test --workspace && codesign --verify app", want: ClassHeavy},
		{shell: "VERTEX_API_KEY=secret cargo test", want: ClassHeavy},
		{shell: "cd sub && cargo test && codesign --verify app", want: ClassHeavy},

		// Parsed light & unclassified local commands
		{shell: "go build ./cmd/manvi", want: ClassLight},
		{shell: "go test ./devcouncil", want: ClassLight},
		{shell: "cargo clippy", want: ClassLight},
		{shell: "echo hello", want: ClassLight},
		{shell: "codesign --verify app", want: ClassLight},
		{shell: "VERTEX_API_KEY=secret true", want: ClassLight},

		// Unparsed compound shell commands must not under-size heavy builds
		{shell: "(cd crates && cargo build -q)", want: ClassHeavy},
		{shell: "(cd manvi && go test -race ./...) || exit 1", want: ClassHeavy},
		{shell: "out=$(cargo test 2>&1); echo $out", want: ClassHeavy},
		{shell: "cargo test --workspace | tee out.log", want: ClassHeavy},
		{shell: "./verify.sh || true", want: ClassHeavy},
		{shell: "cargo clippy && sudo cargo test", want: ClassHeavy},
		{shell: "(cd manvi && go test ./devcouncil)", want: ClassLight},

		// Argv-only inputs
		{argv: []string{"go", "build", "./cmd/manvi"}, want: ClassLight},
		{argv: []string{"cargo", "build", "--release"}, want: ClassHeavy},
		{argv: []string{"sh", "-c", "(cd crates && cargo build -q)"}, want: ClassHeavy},
		{argv: []string{"echo", "hello"}, want: ClassLight},
	}
	for _, tc := range cases {
		if got := MacLeaseClass(tc.shell, tc.argv); got != tc.want {
			t.Errorf("MacLeaseClass(%q, %v) = %q, want %q", tc.shell, tc.argv, got, tc.want)
		}
	}
}
