package main

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session/sessiontest"
)

func TestReviewCommandRegisteredAndHelp(t *testing.T) {
	if _, ok := cliCommandHandlers["review"]; !ok {
		t.Fatal("review is not registered in cliCommandHandlers")
	}
	var spec *clidocs.CommandSpec
	for _, c := range clidocs.Commands() {
		if c.Name == "review" {
			cp := c
			spec = &cp
			break
		}
	}
	if spec == nil {
		t.Fatal("review is not declared in clidocs.Commands()")
	}
	if spec.Prepare != clidocs.PrepareNever {
		t.Fatalf("review Prepare = %v, want PrepareNever (must stay read-only on checkout)", spec.Prepare)
	}

	var out, notes bytes.Buffer
	if err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{"--help"}, nil); err != nil {
		t.Fatalf("review --help returned error: %v", err)
	}
	if !strings.Contains(out.String(), "manvi review") || !strings.Contains(out.String(), "--allow-egress") {
		t.Fatalf("unexpected help output:\n%s", out.String())
	}
}

func TestReviewCommandRequiresExplicitEgressConsentForNonLocalProvider(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewProvider: func(context.Context) (llm.Provider, string, error) {
				return &fakeReviewCLIProvider{reply: `{"summary":"ok","findings":[]}`}, "fake-model", nil
			},
			NewSessionLog: newSessionLog,
			SessionStore:  sessiontest.NewStore(t, t.TempDir()),
		},
	}
	var out, notes bytes.Buffer
	err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
		"--checkout", repoDir,
		"--base", base,
		"--head", head,
	}, mod)
	if err == nil {
		t.Fatal("expected error without --allow-egress for non-local provider")
	}
	if !strings.Contains(err.Error(), "egress_consent") {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := statusFor(err, &notes); got != 1 {
		t.Fatalf("statusFor(consent error) = %d, want 1", got)
	}
}

// --allow-egress and MANVI_PR_REVIEW_ALLOW_EGRESS name the endpoint class
// consented to and map onto serve's egress_consent: the CLI used to send
// approved with no class, which serve read as consent to any provider.
func TestReviewCommandEgressConsentNamesTheEndpointClassExactly(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	run := func(t *testing.T, env string, extra ...string) error {
		t.Helper()
		t.Setenv("MANVI_PR_REVIEW_ALLOW_EGRESS", env)
		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return &fakeReviewCLIProvider{reply: `{"summary":"ok","findings":[]}`}, "fake-model", nil
				},
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessiontest.NewStore(t, t.TempDir()),
			},
		}
		var out, notes bytes.Buffer
		return reviewCommandWithModule(context.Background(), &out, &notes, nil, append([]string{"--checkout", repoDir, "--base", base, "--head", head, "--json"}, extra...), mod)
	}
	// Consent is refused by serve (egress_consent) or, for a value that names
	// no endpoint class, by the CLI before anything runs.
	consented := func(err error) bool {
		return err == nil || !(strings.Contains(err.Error(), "egress_consent") || strings.Contains(err.Error(), "endpoint class"))
	}
	for name, tc := range map[string]struct {
		env   string
		flags []string
		ok    bool
	}{
		"flag names the provider's class":        {"", []string{"--allow-egress", serve.PRReviewEndpointAnthropicAPI}, true},
		"env names the provider's class":         {serve.PRReviewEndpointAnthropicAPI, nil, true},
		"flag names another class":               {"", []string{"--allow-egress", serve.PRReviewEndpointAWSBedrock}, false},
		"env names another class":                {serve.PRReviewEndpointAWSBedrock, nil, false},
		"flag wins over env":                     {serve.PRReviewEndpointAWSBedrock, []string{"--allow-egress", serve.PRReviewEndpointAnthropicAPI}, true},
		"a bare yes is not consent to any class": {"1", nil, false},
		"a provider's own name is not a class":   {"", []string{"--allow-egress", "anthropic"}, false},
		"no consent for a third-party provider":  {"", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			if err := run(t, tc.env, tc.flags...); consented(err) != tc.ok {
				t.Fatalf("consented = %v (err=%v), want %v", consented(err), err, tc.ok)
			}
		})
	}
}

func TestReviewCommandArgumentParsingAndSpendValidation(t *testing.T) {
	args, err := splitCheckArgs(`go test -run "TestFoo Bar" ./...`)
	if err != nil {
		t.Fatalf("splitCheckArgs: %v", err)
	}
	want := []string{"go", "test", "-run", "TestFoo Bar", "./..."}
	if !slices.Equal(args, want) {
		t.Fatalf("splitCheckArgs = %q, want %q", args, want)
	}
	if _, err := splitCheckArgs(`go test "unterminated`); err == nil {
		t.Fatal("expected error for unterminated quote")
	}

	var out, notes bytes.Buffer
	if err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{"--max-spend-usd=0"}, nil); err == nil || !strings.Contains(err.Error(), "--max-spend-usd") {
		t.Fatalf("expected error for --max-spend-usd=0, got %v", err)
	}
	if err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{"--max-spend-nano-usd=-1"}, nil); err == nil || !strings.Contains(err.Error(), "--max-spend-nano-usd") {
		t.Fatalf("expected error for --max-spend-nano-usd=-1, got %v", err)
	}

	state := t.TempDir()
	wantDir := filepath.Join(state, "manvi", "review-sessions")
	if runtime.GOOS == "windows" {
		t.Setenv("LOCALAPPDATA", state)
		wantDir = filepath.Join(state, "Manvi", "review-sessions")
	} else {
		t.Setenv("XDG_STATE_HOME", state)
	}
	if got := reviewSessionsDir(); got != wantDir {
		t.Fatalf("reviewSessionsDir() = %q, want %q", got, wantDir)
	}
}

type staticLLMStream struct {
	resp llm.Response
}

func (s *staticLLMStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *staticLLMStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *staticLLMStream) Close() error                    { return nil }

type fakeReviewCLIProvider struct {
	reply string
}

func (f *fakeReviewCLIProvider) Name() string { return "anthropic" }

func (f *fakeReviewCLIProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 128000, MaxOutputTokens: 8192}, true
}

func (f *fakeReviewCLIProvider) Stream(_ context.Context, _ llm.Request) (llm.Stream, error) {
	return &staticLLMStream{
		resp: llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: f.reply}},
			},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: 100, OutputTokens: 40},
		},
	}, nil
}

func initReviewTestRepo(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(childenv.Git(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc Foo() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "main.go")
	git("commit", "-qm", "base")
	base = git("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc Foo() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("commit", "-qam", "head")
	head = git("rev-parse", "HEAD")
	return dir, base, head
}

func TestReviewCommandEndToEndAndExitCodes(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	sessStore := sessiontest.NewStore(t, t.TempDir())

	t.Run("json_needs_review_when_verifier_absent", func(t *testing.T) {
		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return &fakeReviewCLIProvider{
						reply: `{"summary":"Looks clean.","findings":[]}`,
					}, "fake-model", nil
				},
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessStore,
			},
		}
		var out, notes bytes.Buffer
		err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--json",
		}, mod)
		if got := statusFor(err, &notes); got != 11 {
			t.Fatalf("statusFor = %d (err=%v), want 11 (needs_review when verifier not run)", got, err)
		}
		var res serve.PRReviewResult
		if decErr := json.Unmarshal(out.Bytes(), &res); decErr != nil {
			t.Fatalf("decode JSON output: %v\nraw:\n%s", decErr, out.String())
		}
		if res.Verdict == nil || res.Verdict.Recommendation != serve.PRVerdictNeedsReview {
			t.Fatalf("verdict = %+v, want needs_review", res.Verdict)
		}
		if len(res.SessionIDs) < dc.MinIndependentReviewers {
			t.Fatalf("session_ids = %v, want at least %d", res.SessionIDs, dc.MinIndependentReviewers)
		}
	})

	t.Run("exit_code_mapping", func(t *testing.T) {
		var notes bytes.Buffer
		if got := statusFor(reviewExitError(serve.PRReviewResult{Verdict: &serve.PRReviewVerdict{Recommendation: serve.PRVerdictNoConcerns}}), &notes); got != 0 {
			t.Fatalf("no_concerns_found exit = %d, want 0", got)
		}
		if got := statusFor(reviewExitError(serve.PRReviewResult{Verdict: &serve.PRReviewVerdict{Recommendation: serve.PRVerdictChangesRequired}}), &notes); got != 10 {
			t.Fatalf("changes_required exit = %d, want 10", got)
		}
		if got := statusFor(reviewExitError(serve.PRReviewResult{Verdict: &serve.PRReviewVerdict{Recommendation: serve.PRVerdictNeedsReview}}), &notes); got != 11 {
			t.Fatalf("needs_review exit = %d, want 11", got)
		}
	})

	t.Run("ablation_flags_no_devmap_and_no_devcouncil", func(t *testing.T) {
		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return &fakeReviewCLIProvider{
						reply: `{"summary":"Looks clean.","findings":[]}`,
					}, "fake-model", nil
				},
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessStore,
			},
		}
		var out, notes bytes.Buffer
		_ = reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--no-devmap",
			"--no-devcouncil",
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--json",
		}, mod)
		var res serve.PRReviewResult
		if decErr := json.Unmarshal(out.Bytes(), &res); decErr != nil {
			t.Fatalf("decode JSON output: %v\nraw:\n%s", decErr, out.String())
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != serve.PRDevMapImpactSkipped {
			t.Fatalf("DevMapImpact = %+v, want skipped", res.DevMapImpact)
		}
		if res.PRGate == nil || res.PRGate.Mode != "off" || res.PRGate.Outcome != "skipped" {
			t.Fatalf("PRGate = %+v, want mode=off outcome=skipped", res.PRGate)
		}
	})
}

func TestReviewCommandAblationFlags(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	sessStore := sessiontest.NewStore(t, t.TempDir())

	t.Run("help_lists_ablation_flags", func(t *testing.T) {
		var out, notes bytes.Buffer
		if err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{"--help"}, nil); err != nil {
			t.Fatalf("review --help returned error: %v", err)
		}
		if !strings.Contains(out.String(), "--no-devmap") || !strings.Contains(out.String(), "--no-devcouncil") {
			t.Fatalf("help output missing ablation flags:\n%s", out.String())
		}
	})

	t.Run("no_devmap_and_no_devcouncil", func(t *testing.T) {
		devmapCalled := false
		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return &fakeReviewCLIProvider{
						reply: `{"summary":"Ablated review ok.","findings":[]}`,
					}, "fake-model", nil
				},
				Devmap: func(context.Context, string) serve.DevmapClient {
					devmapCalled = true
					return nil
				},
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessStore,
			},
		}
		var out, notes bytes.Buffer
		err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--no-devmap",
			"--no-devcouncil",
			"--json",
		}, mod)
		if got := statusFor(err, &notes); got != 11 {
			t.Fatalf("statusFor = %d (err=%v), want 11", got, err)
		}
		if devmapCalled {
			t.Fatal("Devmap factory should not be called when --no-devmap is set")
		}
		var res serve.PRReviewResult
		if decErr := json.Unmarshal(out.Bytes(), &res); decErr != nil {
			t.Fatalf("decode JSON output: %v\nraw:\n%s", decErr, out.String())
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != serve.PRDevMapImpactSkipped || !strings.Contains(res.DevMapImpact.Reason, "--no-devmap") {
			t.Fatalf("DevMapImpact = %+v, want skipped with --no-devmap reason", res.DevMapImpact)
		}
		if res.PRGate == nil || res.PRGate.Mode != "off" || res.PRGate.Outcome != "skipped" {
			t.Fatalf("PRGate = %+v, want mode=off outcome=skipped", res.PRGate)
		}
	})

	t.Run("no_lappi_and_lappi_shadow_flags", func(t *testing.T) {
		var helpOut, helpNotes bytes.Buffer
		if err := reviewCommandWithModule(context.Background(), &helpOut, &helpNotes, nil, []string{"--help"}, nil); err != nil {
			t.Fatalf("review --help returned error: %v", err)
		}
		if !strings.Contains(helpOut.String(), "--no-lappi") || !strings.Contains(helpOut.String(), "--lappi-shadow") || !strings.Contains(helpOut.String(), "--lappi-mode") {
			t.Fatalf("help output missing Lappi-PR flags:\n%s", helpOut.String())
		}

		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return &fakeReviewCLIProvider{
						reply: `{"summary":"Ablated review ok.","findings":[]}`,
					}, "fake-model", nil
				},
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessStore,
			},
		}
		var out, notes bytes.Buffer
		_ = reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--no-devcouncil",
			"--no-lappi",
			"--json",
		}, mod)
		var res serve.PRReviewResult
		if decErr := json.Unmarshal(out.Bytes(), &res); decErr != nil {
			t.Fatalf("decode JSON output: %v\nraw:\n%s", decErr, out.String())
		}
		if res.LappiFirstPass == nil || res.LappiFirstPass.Status != serve.PRLappiStatusSkipped {
			t.Fatalf("LappiFirstPass = %+v, want skipped", res.LappiFirstPass)
		}

		// --lappi-mode=off matches --no-lappi.
		var offOut, offNotes bytes.Buffer
		_ = reviewCommandWithModule(context.Background(), &offOut, &offNotes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--no-devcouncil",
			"--lappi-mode", "off",
			"--json",
		}, mod)
		var offRes serve.PRReviewResult
		if decErr := json.Unmarshal(offOut.Bytes(), &offRes); decErr != nil {
			t.Fatalf("decode --lappi-mode=off JSON output: %v\nraw:\n%s", decErr, offOut.String())
		}
		if offRes.LappiFirstPass == nil || offRes.LappiFirstPass.Status != serve.PRLappiStatusSkipped {
			t.Fatalf("LappiFirstPass (--lappi-mode=off) = %+v, want skipped", offRes.LappiFirstPass)
		}

		// --lappi-mode=local-only does not require egress consent and returns needs_review when escalated.
		var localOut, localNotes bytes.Buffer
		localErr := reviewCommandWithModule(context.Background(), &localOut, &localNotes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--no-devcouncil",
			"--lappi-mode", "local-only",
			"--json",
		}, mod)
		if !errors.Is(localErr, errVerifyNotRun) {
			t.Fatalf("expected errVerifyNotRun (exit 11) for local-only escalated review, got: %v", localErr)
		}
		var localRes serve.PRReviewResult
		if decErr := json.Unmarshal(localOut.Bytes(), &localRes); decErr != nil {
			t.Fatalf("decode --lappi-mode=local-only JSON output: %v\nraw:\n%s", decErr, localOut.String())
		}
		if localRes.Verdict == nil || localRes.Verdict.Recommendation != serve.PRVerdictNeedsReview {
			t.Fatalf("local-only Verdict = %+v, want needs_review", localRes.Verdict)
		}

		// Invalid --lappi-mode and conflicting flags fail fast.
		if err := reviewCommandWithModule(context.Background(), &bytes.Buffer{}, &bytes.Buffer{}, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--lappi-mode", "bogus",
		}, mod); err == nil {
			t.Fatal("expected error for invalid --lappi-mode")
		}
		if err := reviewCommandWithModule(context.Background(), &bytes.Buffer{}, &bytes.Buffer{}, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--lappi-mode", "enforce",
			"--no-lappi",
		}, mod); err == nil {
			t.Fatal("expected error for conflicting --lappi-mode=enforce and --no-lappi")
		}

		var proseOut, proseNotes bytes.Buffer
		_ = reviewCommandWithModule(context.Background(), &proseOut, &proseNotes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--no-devcouncil",
			"--no-lappi",
		}, mod)
		if !strings.Contains(proseOut.String(), "Lappi-PR:") {
			t.Fatalf("prose output missing Lappi-PR status:\n%s", proseOut.String())
		}
	})
}

type fakeRefreshableReviewDevmap struct {
	blastSeq   []string
	blastIdx   int
	buildCalls int
}

func (f *fakeRefreshableReviewDevmap) Status(_ context.Context) (*mapclient.Status, error) {
	return &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7}, nil
}

func (f *fakeRefreshableReviewDevmap) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	if q.Kind == mapclient.QuerySuspects {
		return mapclient.AdvancedResult{
			Data:  stdjson.RawMessage(`{"complete":true,"unavailable":[],"suspects":[]}`),
			Index: &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7},
		}, nil
	}
	return mapclient.AdvancedResult{}, errors.New("fake devmap: no advanced answer")
}

func (f *fakeRefreshableReviewDevmap) Extended(_ context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	if q.Kind == devmapext.QueryClones {
		return mapclient.AdvancedResult{
			Data:  stdjson.RawMessage(`{"groups":{"items":[]}}`),
			Index: &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7},
		}, nil
	}
	if q.Kind == devmapext.QuerySuspects {
		return mapclient.AdvancedResult{
			Data:  stdjson.RawMessage(`{"complete":true,"unavailable":[],"suspects":[]}`),
			Index: &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7},
		}, nil
	}
	if data := edgeAnswer(q, f.blastSeq, f.blastIdx); data != "" {
		return mapclient.AdvancedResult{Data: stdjson.RawMessage(data), Index: &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 5 + f.blastIdx}}, nil
	}
	if q.Kind != devmapext.QueryBlast || len(f.blastSeq) == 0 {
		return mapclient.AdvancedResult{}, errors.New("fake devmap: unsupported extended query")
	}
	idx := f.blastIdx
	if idx >= len(f.blastSeq) {
		idx = len(f.blastSeq) - 1
	}
	f.blastIdx++
	return mapclient.AdvancedResult{
		Data:  stdjson.RawMessage(f.blastSeq[idx]),
		Index: &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 6 + idx},
	}, nil
}

func (f *fakeRefreshableReviewDevmap) Seed(_ context.Context, _ mapclient.SeedOptions) (*mapclient.SeedReport, error) {
	return &mapclient.SeedReport{Mode: "cow", Method: "reflink"}, nil
}

func (f *fakeRefreshableReviewDevmap) Build(_ context.Context, _ time.Duration) (*mapclient.BuildReport, error) {
	f.buildCalls++
	return &mapclient.BuildReport{}, nil
}

func (f *fakeRefreshableReviewDevmap) BuildSeedFrom(_ context.Context, _ string, _ time.Duration) (*mapclient.BuildReport, error) {
	return &mapclient.BuildReport{}, nil
}

// edgeAnswer is what a DevMap without callers or breaks to report answers to
// neighbors and diff_check for the range of the last blast given, or "".
func edgeAnswer(q devmapext.Query, blasts []string, given int) string {
	if given < 1 || len(blasts) == 0 {
		return ""
	}
	switch q.Kind {
	case devmapext.QueryNeighbors:
		return `{"neighbors":[{}]}`
	case devmapext.QueryDiffCheck:
		var doc struct {
			Change string `json:"change"`
		}
		if stdjson.Unmarshal([]byte(blasts[min(given, len(blasts))-1]), &doc) != nil {
			return ""
		}
		_, head, _ := strings.Cut(doc.Change, "..")
		return fmt.Sprintf(`{"change":"","base_sha":%q,"head_sha":%q,"complete":true,"cancelled":false,"files_total":1,"files_checked":1,"files_skipped_non_source":0,"findings":[],"degraded":[]}`, q.Since, head)
	}
	return ""
}

func makeReviewTestBlastJSON(t *testing.T, root, since, head string) string {
	t.Helper()
	raw, err := stdjson.Marshal(map[string]any{
		"change":        since + ".." + head,
		"complete":      true,
		"changed_files": []map[string]any{{"path": "main.go", "status": map[string]any{"kind": "modified"}}},
		"repository":    map[string]any{"root": root},
		"seeds":         []map[string]any{{"file_path": "main.go", "qualified_name": "main.go::Foo", "distance": 0}},
		"impacted":      []any{},
		"tests":         []any{},
		"unattributed":  []any{},
		"unavailable":   []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// localReviewCLIProvider is a loopback model server: no consent, no prices.
type localReviewCLIProvider struct{ fakeReviewCLIProvider }

func (*localReviewCLIProvider) Name() string    { return "local" }
func (*localReviewCLIProvider) BaseURL() string { return "http://127.0.0.1:11434/v1" }

// --verify-findings reaches the engine and its result reaches the reader. The
// fake model streams no text, so what is shown is that the check failed and the
// finding stands.
func TestReviewCommandVerifyFindingsFlag(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	reply := `{"summary":"found","findings":[{"id":"x","severity":"major","category":"correctness","confidence":"high","path":"main.go","line":3,"quote":"func Foo() int { return 2 }","summary":"Foo is wrong"}]}`
	run := func(t *testing.T, extra ...string) string {
		t.Helper()
		mod := &serve.PRReviewModule{Deps: serve.PRReviewDeps{
			NewProvider: func(context.Context) (llm.Provider, string, error) {
				return &localReviewCLIProvider{fakeReviewCLIProvider{reply: reply}}, "fake-model", nil
			},
			AllowBuiltinRedaction: true,
			NewSessionLog:         newSessionLog,
			SessionStore:          sessiontest.NewStore(t, t.TempDir()),
		}}
		var out, notes bytes.Buffer
		err := reviewCommandWithModule(context.Background(), &out, &notes, nil, append([]string{
			"--checkout", repoDir, "--base", base, "--head", head, "--no-devmap",
		}, extra...), mod)
		if got := statusFor(err, &notes); got != 11 && got != 10 {
			t.Fatalf("statusFor(%v) = %d\n%s", err, got, out.String())
		}
		return out.String()
	}
	if out := run(t); strings.Contains(out, "Second check") {
		t.Fatalf("a check nobody asked for is reported:\n%s", out)
	}
	out := run(t, "--verify-findings")
	for _, w := range []string{"Second check of blocker and major findings (advice only): failed (", "\n  - f-1 main.go:3: inconclusive (not checked)\n", "[major] main.go:3"} {
		if !strings.Contains(out, w) {
			t.Fatalf("output lacks %q:\n%s", w, out)
		}
	}
	if !strings.Contains(reviewUsage, "--verify-findings") {
		t.Fatal("help does not list --verify-findings")
	}
}

// A prior review the command cannot read or rely on never stops the review: it
// is a full one that says why, on stderr too when the file itself was no good.
func TestReviewCommandPriorReviewFlag(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	outside := t.TempDir()
	write := func(path, body string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	run := func(t *testing.T, extra ...string) (serve.PRReviewResult, string, string) {
		t.Helper()
		mod := &serve.PRReviewModule{Deps: serve.PRReviewDeps{
			NewProvider: func(context.Context) (llm.Provider, string, error) {
				return &localReviewCLIProvider{fakeReviewCLIProvider{reply: `{"summary":"ok","findings":[]}`}}, "fake-model", nil
			},
			AllowBuiltinRedaction: true,
			NewSessionLog:         newSessionLog,
			SessionStore:          sessiontest.NewStore(t, t.TempDir()),
		}}
		var out, notes bytes.Buffer
		err := reviewCommandWithModule(context.Background(), &out, &notes, nil, append([]string{
			"--checkout", repoDir, "--base", base, "--head", head, "--no-devmap", "--json",
		}, extra...), mod)
		if got := statusFor(err, &notes); got != 11 && got != 10 {
			t.Fatalf("statusFor(%v) = %d\n%s", err, got, out.String())
		}
		var res serve.PRReviewResult
		if err := json.Unmarshal(out.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res, notes.String(), out.String()
	}

	res, notes, earlier := run(t)
	if res.ReviewChain != nil || strings.Contains(notes, "prior-review") {
		t.Fatalf("a prior review nobody gave is reported: %+v\n%s", res.ReviewChain, notes)
	}
	link := filepath.Join(outside, "link.json")
	if err := os.Symlink(write(filepath.Join(repoDir, "inside.json"), earlier), link); err != nil {
		link = filepath.Join(repoDir, "inside.json") // a host that makes no symlinks
	}
	for _, c := range []struct{ name, path, why string }{
		{"missing", filepath.Join(outside, "none.json"), "not there"},
		{"in the checkout", filepath.Join(repoDir, "inside.json"), "inside the checkout"},
		{"a link into the checkout", link, "inside the checkout"},
		{"not a file", outside, "not a regular file"},
		{"not JSON", write(filepath.Join(outside, "cut.json"), earlier[:len(earlier)/2]), "not the JSON output"},
		{"too large", write(filepath.Join(outside, "big.json"), earlier+strings.Repeat(" ", maxPriorReviewBytes)), "over 2 MiB"},
	} {
		t.Run(c.name, func(t *testing.T) {
			res, notes, _ := run(t, "--prior-review", c.path)
			if res.ReviewChain == nil || res.ReviewChain.Used || !strings.Contains(res.ReviewChain.FallbackReason, c.why) {
				t.Fatalf("review_chain = %+v, want a full review because it is %q", res.ReviewChain, c.why)
			}
			if !strings.Contains(notes, "--prior-review was not used") || !strings.Contains(notes, c.why) || res.IncrementalFromSHA != "" {
				t.Fatalf("notes = %q, incremental from %q", notes, res.IncrementalFromSHA)
			}
			// It is written before anyone knows whether a reviewer will run.
			if strings.Contains(notes, "full review") {
				t.Fatalf("the note promises a full review: %q", notes)
			}
		})
	}

	// A readable one reaches the engine, which finds it has no key to check it.
	res, notes, _ = run(t, "--prior-review", write(filepath.Join(outside, "earlier.json"), earlier))
	if res.ReviewChain == nil || !strings.Contains(res.ReviewChain.FallbackReason, "signing key") || strings.Contains(notes, "prior-review") {
		t.Fatalf("review_chain = %+v, notes %q", res.ReviewChain, notes)
	}
	if !strings.Contains(reviewUsage, "--prior-review") {
		t.Fatal("help does not list --prior-review")
	}
	if strings.Contains(reviewUsage, "the review is a full one and") {
		t.Fatal("help promises a full review whenever the prior one is not used")
	}
}

func TestReviewCommandRefreshDevMapIndexFlag(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	resolvedRoot, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	sessStore := sessiontest.NewStore(t, t.TempDir())
	staleBlast := makeReviewTestBlastJSON(t, resolvedRoot, base, base)
	freshBlast := makeReviewTestBlastJSON(t, resolvedRoot, base, head)

	t.Run("help_lists_refresh_devmap_index", func(t *testing.T) {
		var out, notes bytes.Buffer
		if err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{"--help"}, nil); err != nil {
			t.Fatalf("review --help returned error: %v", err)
		}
		if !strings.Contains(out.String(), "--refresh-devmap-index") {
			t.Fatalf("help output missing --refresh-devmap-index:\n%s", out.String())
		}
	})

	t.Run("default_off_stays_readonly_and_skips_stale_index", func(t *testing.T) {
		dm := &fakeRefreshableReviewDevmap{blastSeq: []string{staleBlast, freshBlast}}
		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return &fakeReviewCLIProvider{reply: `{"summary":"Looks clean.","findings":[]}`}, "fake-model", nil
				},
				Devmap:                func(context.Context, string) serve.DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessStore,
			},
		}
		var out, notes bytes.Buffer
		err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--json",
		}, mod)
		if got := statusFor(err, &notes); got != 11 {
			t.Fatalf("statusFor = %d (err=%v), want 11 when index is stale and flag is off", got, err)
		}
		if dm.buildCalls != 0 {
			t.Fatalf("default review must not refresh DevMap index, got buildCalls=%d", dm.buildCalls)
		}
		var res serve.PRReviewResult
		if decErr := json.Unmarshal(out.Bytes(), &res); decErr != nil {
			t.Fatalf("decode JSON output: %v\nraw:\n%s", decErr, out.String())
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != serve.PRDevMapImpactSkipped || res.DevMapImpact.Refreshed {
			t.Fatalf("DevMapImpact = %+v, want skipped and refreshed=false", res.DevMapImpact)
		}
	})

	t.Run("opt_in_refreshes_stale_index_and_avoids_stale_degradation", func(t *testing.T) {
		dm := &fakeRefreshableReviewDevmap{blastSeq: []string{staleBlast, freshBlast}}
		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return &fakeReviewCLIProvider{reply: `{"summary":"Looks clean.","findings":[]}`}, "fake-model", nil
				},
				Devmap:                func(context.Context, string) serve.DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessStore,
			},
		}
		var out, notes bytes.Buffer
		err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--refresh-devmap-index",
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--json",
		}, mod)
		// Parse JSON output regardless of verifier absence; verify refresh succeeded
		// and no stale-index degradation reason appears in Verdict.DecidedBy.
		var res serve.PRReviewResult
		if decErr := json.Unmarshal(out.Bytes(), &res); decErr != nil {
			t.Fatalf("decode JSON output (err=%v): %v\nraw:\n%s", err, decErr, out.String())
		}
		if dm.buildCalls != 1 {
			t.Fatalf("expected 1 Build call when --refresh-devmap-index is set, got %d", dm.buildCalls)
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != serve.PRDevMapImpactUsed || !res.DevMapImpact.Refreshed {
			t.Fatalf("DevMapImpact = %+v, want status=used and refreshed=true", res.DevMapImpact)
		}
		if res.Verdict != nil {
			for _, reason := range res.Verdict.DecidedBy {
				if strings.Contains(strings.ToLower(reason), "devmap") {
					t.Fatalf("unexpected DevMap degradation in Verdict.DecidedBy after refresh: %v", res.Verdict.DecidedBy)
				}
			}
		}
	})
}

type fakeRefreshableDevmap struct {
	blastSeq   []string
	indexBySeq []*mapclient.Status
	calls      int
	buildCalls int
}

func (f *fakeRefreshableDevmap) Status(context.Context) (*mapclient.Status, error) {
	if len(f.indexBySeq) == 0 {
		return nil, nil
	}
	idx := min(f.calls, len(f.indexBySeq)-1)
	return f.indexBySeq[idx], nil
}

func (f *fakeRefreshableDevmap) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	if q.Kind == mapclient.QuerySuspects {
		var st *mapclient.Status
		if len(f.indexBySeq) > 0 {
			st = f.indexBySeq[min(f.calls, len(f.indexBySeq)-1)]
		}
		return mapclient.AdvancedResult{
			Data:  []byte(`{"complete":true,"unavailable":[],"suspects":[]}`),
			Index: st,
		}, nil
	}
	return mapclient.AdvancedResult{}, nil
}

func (f *fakeRefreshableDevmap) Extended(_ context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	if q.Kind == devmapext.QueryClones {
		var st *mapclient.Status
		if len(f.indexBySeq) > 0 {
			st = f.indexBySeq[min(f.calls, len(f.indexBySeq)-1)]
		}
		return mapclient.AdvancedResult{
			Data:  []byte(`{"groups":{"items":[]}}`),
			Index: st,
		}, nil
	}
	if q.Kind == devmapext.QuerySuspects {
		var st *mapclient.Status
		if len(f.indexBySeq) > 0 {
			st = f.indexBySeq[min(f.calls, len(f.indexBySeq)-1)]
		}
		return mapclient.AdvancedResult{
			Data:  []byte(`{"complete":true,"unavailable":[],"suspects":[]}`),
			Index: st,
		}, nil
	}
	if data := edgeAnswer(q, f.blastSeq, f.calls); data != "" {
		var st *mapclient.Status
		if len(f.indexBySeq) > 0 {
			st = f.indexBySeq[min(f.calls, len(f.indexBySeq))-1]
		}
		return mapclient.AdvancedResult{Data: []byte(data), Index: st}, nil
	}
	idx := f.calls
	f.calls++
	if idx >= len(f.blastSeq) {
		idx = len(f.blastSeq) - 1
	}
	var st *mapclient.Status
	if len(f.indexBySeq) > 0 {
		st = f.indexBySeq[min(idx, len(f.indexBySeq)-1)]
	}
	return mapclient.AdvancedResult{Data: []byte(f.blastSeq[idx]), Index: st}, nil
}

func (f *fakeRefreshableDevmap) Seed(context.Context, mapclient.SeedOptions) (*mapclient.SeedReport, error) {
	return &mapclient.SeedReport{Mode: "cow", Method: "reflink"}, nil
}

func (f *fakeRefreshableDevmap) BuildSeedFrom(context.Context, string, time.Duration) (*mapclient.BuildReport, error) {
	return &mapclient.BuildReport{}, nil
}

func (f *fakeRefreshableDevmap) Build(context.Context, time.Duration) (*mapclient.BuildReport, error) {
	f.buildCalls++
	return &mapclient.BuildReport{}, nil
}

func makeCLIBlastJSON(t *testing.T, root, since, head string) string {
	t.Helper()
	doc := map[string]any{
		"schema":     "devmap.blast/v1",
		"repository": map[string]any{"root": root},
		"change":     since + ".." + head,
		"changed_files": []map[string]any{
			{"path": "main.go", "status": map[string]any{"kind": "modified"}},
		},
		"depth":        3,
		"complete":     true,
		"seeds":        []map[string]any{{"file_path": "main.go", "qualified_name": "main.go::Foo", "distance": 0}},
		"impacted":     []any{},
		"tests":        []any{},
		"unattributed": []any{},
		"unavailable":  []any{},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func startFakeAnthropicReviewServer(t *testing.T) llm.Provider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ""+
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n"+
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"summary\\\":\\\"Looks clean.\\\",\\\"findings\\\":[]}\"}}\n\n"+
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":10}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(srv.Close)
	return anthropic.New(srv.URL, adaptertest.Secret("sk-FIXTURE-not-a-real-key"))
}

func writeFakePassingDCVerify(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "dcverify")
	script := "#!/bin/sh\nprintf '%s\\n' '{\"ok\":true,\"schema_version\":2,\"files\":1,\"in_scope\":[\"main.go\"],\"orphans\":[],\"untouched_planned\":[],\"findings\":[],\"substance\":{\"judged\":false},\"stub_ast_parsed_files\":1,\"runner_hijack_checked\":true}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // G306: test stub binary in t.TempDir
		t.Fatal(err)
	}
	return bin
}

func TestReviewCommandRefreshDevMapIndex(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in dcverify is a #!/bin/sh script, which Windows cannot start")
	}
	repoDir, base, head := initReviewTestRepo(t)
	resolvedRoot, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	staleBlast := makeCLIBlastJSON(t, resolvedRoot, base, base)
	freshBlast := makeCLIBlastJSON(t, resolvedRoot, base, head)
	verifyBin := writeFakePassingDCVerify(t)
	t.Setenv("MANVI_VERIFY_BINARY", verifyBin)
	provider := startFakeAnthropicReviewServer(t)

	t.Run("help_documents_refresh_devmap_index", func(t *testing.T) {
		var out, notes bytes.Buffer
		if err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{"--help"}, nil); err != nil {
			t.Fatalf("review --help returned error: %v", err)
		}
		if !strings.Contains(out.String(), "--refresh-devmap-index") {
			t.Fatalf("help output missing --refresh-devmap-index:\n%s", out.String())
		}
	})

	t.Run("default_false_skips_stale_index_and_exits_11", func(t *testing.T) {
		dm := &fakeRefreshableDevmap{
			blastSeq: []string{staleBlast, freshBlast},
			indexBySeq: []*mapclient.Status{
				{DBPath: filepath.Join(resolvedRoot, ".devmap", "devmap.sqlite"), GenerationID: 6},
				{DBPath: filepath.Join(resolvedRoot, ".devmap", "devmap.sqlite"), GenerationID: 7},
			},
		}
		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return provider, "claude-sonnet-5-5", nil
				},
				VerifierBinary:        verifyBin,
				Devmap:                func(context.Context, string) serve.DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessiontest.NewStore(t, t.TempDir()),
			},
		}
		var out, notes bytes.Buffer
		err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--max-spend-usd", "5",
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--json",
		}, mod)
		if got := statusFor(err, &notes); got != 11 {
			t.Fatalf("statusFor = %d (err=%v), want 11 on stale checkout without --refresh-devmap-index", got, err)
		}
		if dm.buildCalls != 0 {
			t.Fatalf("buildCalls = %d, want 0 when --refresh-devmap-index is not set", dm.buildCalls)
		}
		var res serve.PRReviewResult
		if decErr := json.Unmarshal(out.Bytes(), &res); decErr != nil {
			t.Fatalf("decode JSON output: %v\nraw:\n%s", decErr, out.String())
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != serve.PRDevMapImpactSkipped || res.DevMapImpact.Refreshed {
			t.Fatalf("DevMapImpact = %+v, want skipped without refresh", res.DevMapImpact)
		}
	})

	t.Run("flag_enabled_refreshes_stale_index_and_avoids_exit_11", func(t *testing.T) {
		dm := &fakeRefreshableDevmap{
			blastSeq: []string{staleBlast, freshBlast},
			indexBySeq: []*mapclient.Status{
				{DBPath: filepath.Join(resolvedRoot, ".devmap", "devmap.sqlite"), GenerationID: 6},
				{DBPath: filepath.Join(resolvedRoot, ".devmap", "devmap.sqlite"), GenerationID: 7},
			},
		}
		mod := &serve.PRReviewModule{
			Deps: serve.PRReviewDeps{
				NewProvider: func(context.Context) (llm.Provider, string, error) {
					return provider, "claude-sonnet-5-5", nil
				},
				VerifierBinary:        verifyBin,
				Devmap:                func(context.Context, string) serve.DevmapClient { return dm },
				AllowBuiltinRedaction: true,
				NewSessionLog:         newSessionLog,
				SessionStore:          sessiontest.NewStore(t, t.TempDir()),
			},
		}
		var out, notes bytes.Buffer
		err := reviewCommandWithModule(context.Background(), &out, &notes, nil, []string{
			"--checkout", repoDir,
			"--base", base,
			"--head", head,
			"--max-spend-usd", "5",
			"--refresh-devmap-index",
			"--allow-egress", serve.PRReviewEndpointAnthropicAPI,
			"--json",
		}, mod)
		if got := statusFor(err, &notes); got != 0 {
			t.Fatalf("statusFor = %d (err=%v), want 0 after --refresh-devmap-index refreshes stale checkout\nstdout:\n%s", got, err, out.String())
		}
		if dm.buildCalls != 1 {
			t.Fatalf("buildCalls = %d, want 1 when --refresh-devmap-index is set", dm.buildCalls)
		}
		var res serve.PRReviewResult
		if decErr := json.Unmarshal(out.Bytes(), &res); decErr != nil {
			t.Fatalf("decode JSON output: %v\nraw:\n%s", decErr, out.String())
		}
		if res.DevMapImpact == nil || res.DevMapImpact.Status != serve.PRDevMapImpactUsed || !res.DevMapImpact.Refreshed {
			t.Fatalf("DevMapImpact = %+v, want used with Refreshed=true", res.DevMapImpact)
		}
		if res.Verdict == nil || res.Verdict.Recommendation != serve.PRVerdictNoConcerns {
			t.Fatalf("Verdict = %+v, want %s", res.Verdict, serve.PRVerdictNoConcerns)
		}
	})
}

func TestBuildCLIReviewModuleRedactionConfig(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("MANVI_REDACT_BINARY", "")

	cases := []struct {
		name         string
		provider     string
		fallback     string
		allowBuiltin string
		nilNotes     bool
		wantRequire  bool
		wantAllow    bool
		wantWarning  bool
	}{
		{
			name:        "default_provider_requires_dcredact",
			provider:    "",
			wantRequire: true,
			wantAllow:   false,
		},
		{
			name:        "bedrock_requires_dcredact",
			provider:    "bedrock",
			wantRequire: true,
			wantAllow:   false,
		},
		{
			name:        "anthropic_requires_dcredact",
			provider:    "anthropic",
			wantRequire: true,
			wantAllow:   false,
		},
		{
			name:        "invalid_provider_fails_closed",
			provider:    "openai",
			wantRequire: true,
			wantAllow:   false,
		},
		{
			name:        "local_provider_allows_without_dcredact",
			provider:    "local",
			wantRequire: false,
			wantAllow:   false,
		},
		{
			name:        "blank_provider_falls_back_to_local",
			fallback:    "local",
			wantRequire: false,
		},
		{
			name:        "blank_provider_falls_back_to_anthropic",
			fallback:    "anthropic",
			wantRequire: true,
		},
		{
			name:        "hosted_provider_wins_over_a_local_fallback",
			provider:    "bedrock",
			fallback:    "local",
			wantRequire: true,
		},
		{
			name:         "explicit_opt_in_relaxes_and_warns",
			provider:     "bedrock",
			allowBuiltin: "1",
			wantRequire:  false,
			wantAllow:    true,
			wantWarning:  true,
		},
		{
			name:         "explicit_opt_in_true_warns",
			provider:     "anthropic",
			allowBuiltin: "true",
			wantRequire:  false,
			wantAllow:    true,
			wantWarning:  true,
		},
		{
			name:         "explicit_opt_in_with_nil_notes_does_not_panic",
			provider:     "bedrock",
			allowBuiltin: "yes",
			nilNotes:     true,
			wantRequire:  false,
			wantAllow:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MANVI_PR_REVIEW_PROVIDER", tc.provider)
			t.Setenv("MANVI_LLM_PROVIDER_DEFAULT", tc.fallback)
			t.Setenv("MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION", tc.allowBuiltin)
			reg := newTestRegistry(t)

			var notesBuf bytes.Buffer
			var notes io.Writer
			if !tc.nilNotes {
				notes = &notesBuf
			}

			mod, cleanup, err := buildCLIReviewModule(context.Background(), reg, "", false, notes)
			if err != nil {
				t.Fatalf("buildCLIReviewModule: %v", err)
			}
			defer cleanup()

			if mod.Deps.RequireRedactBinary != tc.wantRequire || mod.Deps.AllowBuiltinRedaction != tc.wantAllow {
				t.Fatalf("got (RequireRedactBinary=%v, AllowBuiltinRedaction=%v), want (%v, %v)",
					mod.Deps.RequireRedactBinary, mod.Deps.AllowBuiltinRedaction, tc.wantRequire, tc.wantAllow)
			}

			gotNotes := notesBuf.String()
			if tc.wantWarning {
				if !strings.Contains(gotNotes, "WEAKENED") || !strings.Contains(gotNotes, "MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION") {
					t.Fatalf("notes = %q, want WEAKENED warning naming MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION", gotNotes)
				}
			} else if gotNotes != "" {
				t.Fatalf("notes = %q, want empty", gotNotes)
			}
		})
	}
}

func TestBuildCLIReviewModuleFailsClosedWithoutDcredact(t *testing.T) {
	repoDir, base, head := initReviewTestRepo(t)
	resolvedRoot, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		resolvedRoot = repoDir
	}

	// Isolate PATH and HOME so dcredact cannot be discovered.
	gitDir := hp.Installed(t, "git")
	hp.SetPath(t, gitDir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("MANVI_REDACT_BINARY", "")

	t.Run("non_local_provider_fails_closed_when_dcredact_missing", func(t *testing.T) {
		t.Setenv("MANVI_PR_REVIEW_PROVIDER", "bedrock")
		t.Setenv("MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION", "")
		reg := newTestRegistry(t)

		var notes bytes.Buffer
		mod, cleanup, err := buildCLIReviewModule(context.Background(), reg, "", false, &notes)
		if err != nil {
			t.Fatalf("buildCLIReviewModule: %v", err)
		}
		defer cleanup()

		_, rpcErr := mod.RunPRReview(context.Background(), serve.PRReviewParams{
			CheckoutPath:      resolvedRoot,
			BaseSHA:           base,
			HeadSHA:           head,
			DisableDevMap:     true,
			DisableDevCouncil: true,
			DisableLappi:      true,
			BudgetEnvelope: serve.PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: defaultReviewMaxSpendNanoUSD,
			},
		})
		if rpcErr == nil {
			t.Fatal("RunPRReview succeeded without dcredact under non-local provider, want fail-closed error")
		}
		if !strings.Contains(rpcErr.Message, "dcredact") || !strings.Contains(rpcErr.Message, "configure egress redaction") {
			t.Fatalf("rpcErr = [%s] %s, want egress redaction error naming dcredact", rpcErr.Code, rpcErr.Message)
		}
	})

	t.Run("explicit_opt_in_logs_warning_and_bypasses_dcredact_requirement", func(t *testing.T) {
		t.Setenv("MANVI_PR_REVIEW_PROVIDER", "bedrock")
		t.Setenv("MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION", "1")
		reg := newTestRegistry(t)

		var notes bytes.Buffer
		mod, cleanup, err := buildCLIReviewModule(context.Background(), reg, "", false, &notes)
		if err != nil {
			t.Fatalf("buildCLIReviewModule: %v", err)
		}
		defer cleanup()

		if !strings.Contains(notes.String(), "WEAKENED") {
			t.Fatalf("notes = %q, want WEAKENED warning on opt-in", notes.String())
		}

		// Override NewProvider to a fake non-local provider; without egress consent
		// RunPRReview should get past initial scrubber setup and fail on egress_consent
		// rather than on missing dcredact.
		mod.Deps.NewProvider = func(context.Context) (llm.Provider, string, error) {
			return &fakeReviewCLIProvider{reply: `{"summary":"ok","findings":[]}`}, "fake-model", nil
		}
		_, rpcErr := mod.RunPRReview(context.Background(), serve.PRReviewParams{
			CheckoutPath:      resolvedRoot,
			BaseSHA:           base,
			HeadSHA:           head,
			DisableDevMap:     true,
			DisableDevCouncil: true,
			DisableLappi:      true,
			BudgetEnvelope: serve.PRReviewBudgetEnvelope{
				MaxSpendNanoUSD: defaultReviewMaxSpendNanoUSD,
			},
		})
		if rpcErr == nil {
			t.Fatal("expected egress_consent error without consent")
		}
		if strings.Contains(rpcErr.Message, "dcredact") {
			t.Fatalf("rpcErr = [%s] %s, should not fail on missing dcredact when opt-in is enabled", rpcErr.Code, rpcErr.Message)
		}
		if !strings.Contains(rpcErr.Message, "egress_consent") {
			t.Fatalf("rpcErr = [%s] %s, want egress_consent error after bypassing dcredact check", rpcErr.Code, rpcErr.Message)
		}
	})
}

func TestReviewHelpSubcommandAndInvalidFlagStderr(t *testing.T) {
	t.Run("review help prints reviewUsage", func(t *testing.T) {
		var out, notes bytes.Buffer
		if st := exitStatus(&out, &notes, []string{"review", "help"}); st != 0 {
			t.Fatalf("manvi review help exited %d (stdout=%q stderr=%q)", st, out.String(), notes.String())
		}
		if notes.Len() != 0 {
			t.Errorf("manvi review help wrote unexpected stderr: %q", notes.String())
		}
		if out.String() != reviewUsage {
			t.Errorf("manvi review help did not print reviewUsage:\ngot:\n%s\nwant:\n%s", out.String(), reviewUsage)
		}
	})

	t.Run("review invalid flag prints error once with double-dash usage", func(t *testing.T) {
		var out, notes bytes.Buffer
		if st := exitStatus(&out, &notes, []string{"review", "--bogus"}); st != 1 {
			t.Fatalf("manvi review --bogus exited %d, want 1 (stdout=%q stderr=%q)", st, out.String(), notes.String())
		}
		if out.Len() != 0 {
			t.Errorf("manvi review --bogus wrote unexpected stdout: %q", out.String())
		}
		stderr := notes.String()
		if strings.Contains(stderr, "Usage of review:") {
			t.Errorf("manvi review --bogus leaked raw Go FlagSet usage:\n%s", stderr)
		}
		if got := strings.Count(stderr, "flag provided but not defined"); got != 1 {
			t.Errorf("manvi review --bogus printed parse error %d times, want 1:\n%s", got, stderr)
		}
		if !strings.Contains(stderr, "manvi review:") {
			t.Errorf("manvi review --bogus stderr missing 'manvi review:' prefix:\n%s", stderr)
		}
		if !strings.Contains(stderr, reviewUsage) {
			t.Errorf("manvi review --bogus stderr missing reviewUsage:\n%s", stderr)
		}
	})
}
