package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// slashHost is a host whose registry is built as main builds it (user config
// and environment loaded, tier keys defined), with one idle session S1 and a
// transcript to read. The user config is the useHarness's, in a temp dir.
func slashHost(t *testing.T) (*harnessHost, *capturingSink, *useHarness) {
	t.Helper()
	uh := newUseHarness(t)
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	sink := &capturingSink{}
	h := &harnessHost{
		reg:       reg,
		sessions:  map[string]*tuiSession{"S1": {id: "S1"}},
		busyTurns: func(string) []string { return nil },
		sinks:     func(string) ui.Sink { return sink },
	}
	return h, sink, uh
}

// transcript is everything a command put in front of the operator.
func transcript(sink *capturingSink) string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var b strings.Builder
	for _, e := range sink.events {
		b.WriteString(e.Text + "\n")
	}
	return b.String()
}

func TestTheFaceOffersUseTiersAndVersion(t *testing.T) {
	h := &harnessHost{}
	specs := map[string]string{}
	mutating := map[string]bool{}
	for _, c := range h.Commands() {
		specs[c.Name] = c.Args
		mutating[c.Name] = c.Mutating
	}
	for _, name := range []string{"use", "tiers", "version"} {
		if _, ok := specs[name]; !ok {
			t.Errorf("Commands() has no %q", name)
		}
	}
	if got, want := specs["use"], clidocs.FormatCommandArgs("use"); got != want || !mutating["use"] {
		t.Errorf("use spec = %q (want %q) mutating=%v", got, want, mutating["use"])
	}
	if got := specs["lease"]; got != "[list|acquire|release]" {
		t.Errorf("lease Args = %q; an empty argument already means list, so it is all-optional", got)
	}
}

// TestUseInTheFaceSwitchesTheRunningHost. 'manvi use' wrote the user config and
// printed a status read from a registry it rebuilt, while the face kept the one
// it started with, so the switch took effect in no process that was running.
func TestUseInTheFaceSwitchesTheRunningHost(t *testing.T) {
	h, sink, uh := slashHost(t)
	s1 := h.sessions["S1"]
	if s1 == nil {
		t.Fatal("slashHost has no session S1")
	}
	s1.model = "stale-cloud-model"

	if err := h.Command(context.Background(), "S1", "use", "local --base-url http://127.0.0.1:9/v1 --model m"); err != nil {
		t.Fatal(err)
	}
	if got := uh.read(t); !strings.Contains(got, "llm.provider.default: local") {
		t.Fatalf("user config = %q, want the saved choice\ntranscript:\n%s", got, transcript(sink))
	}
	if provider, _, _ := h.reg.String(flags.LLMDefaultProvider); provider != "local" {
		t.Errorf("host registry provider = %q, want local\ntranscript:\n%s", provider, transcript(sink))
	}
	if base, _, _ := h.reg.String(flags.LLMLocalBaseURL); base != "http://127.0.0.1:9/v1" {
		t.Errorf("host registry base URL = %q", base)
	}
	if model, _, _ := h.reg.String(flags.LLMLocalModel); model != "m" {
		t.Errorf("host registry local model = %q", model)
	}
	if s := h.sessions["S1"]; s == nil {
		t.Fatal("session S1 is gone after use")
	} else if s.model != "" {
		t.Errorf("session still holds model %q: its provider would not be re-attached", s.model)
	}
}

func TestUseInTheFaceIsRefusedWhileAnotherSessionIsMidTurn(t *testing.T) {
	h, sink, uh := slashHost(t)
	h.busyTurns = func(string) []string { return []string{"S2"} }

	if err := h.Command(context.Background(), "S1", "use", "local"); err != nil {
		t.Fatal(err)
	}
	if got := uh.read(t); got != "" {
		t.Errorf("config written during another session's turn: %q", got)
	}
	if text := transcript(sink); !strings.Contains(text, "S2") {
		t.Errorf("refusal does not name the busy session:\n%s", text)
	}
	if provider, _, _ := h.reg.String(flags.LLMDefaultProvider); provider == "local" {
		t.Error("host registry switched during another session's turn")
	}
}

// TestUseInTheFaceDoesNotOverrideTheEnvironment. A human-authority Set beats the
// environment, which 'manvi use' never does, so applying the saved value
// blindly would make this face disagree with every process that honours it.
func TestUseInTheFaceDoesNotOverrideTheEnvironment(t *testing.T) {
	uh := newUseHarness(t)
	t.Setenv(flags.EnvKey(flags.LLMDefaultProvider), "anthropic")
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	sink := &capturingSink{}
	h := &harnessHost{reg: reg, sessions: map[string]*tuiSession{"S1": {id: "S1"}},
		busyTurns: func(string) []string { return nil }, sinks: func(string) ui.Sink { return sink }}

	if err := h.Command(context.Background(), "S1", "use", "local"); err != nil {
		t.Fatal(err)
	}
	if got := uh.read(t); !strings.Contains(got, "llm.provider.default: local") {
		t.Errorf("the saved choice was not written: %q", got)
	}
	if provider, origin, _ := h.reg.String(flags.LLMDefaultProvider); provider != "anthropic" || origin != flags.OriginEnv {
		t.Errorf("host registry = %q (%s), want anthropic from the environment", provider, origin)
	}
	text := transcript(sink)
	if !strings.Contains(text, flags.EnvKey(flags.LLMDefaultProvider)) || !strings.Contains(text, "keeps") {
		t.Errorf("the face does not say the environment still decides:\n%s", text)
	}
}

func TestTiersAndVersionRunInTheFace(t *testing.T) {
	h, sink, _ := slashHost(t)
	if err := h.Command(context.Background(), "S1", "tiers", ""); err != nil {
		t.Fatal(err)
	}
	if text := transcript(sink); !strings.Contains(text, "tier profile") {
		t.Errorf("/tiers printed:\n%s", text)
	}
	*sink = capturingSink{}
	if err := h.Command(context.Background(), "S1", "version", ""); err != nil {
		t.Fatal(err)
	}
	if text := transcript(sink); !strings.Contains(text, "platform") || strings.Contains(text, "unknown command") {
		t.Errorf("/version printed:\n%s", text)
	}
}

// --- doctor and flags name the user config ---

func TestDoctorNamesTheUserConfigAndTheRepositoryConfigSeparately(t *testing.T) {
	uh := newUseHarness(t)
	if err := os.MkdirAll(filepath.Dir(uh.config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uh.config, []byte("llm.provider.default: local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := newRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out.String(), "\n")
	user, repo := -1, -1
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "  user config"):
			user = i
		case strings.HasPrefix(l, "  config  "):
			repo = i
		}
	}
	if user < 0 || repo < 0 {
		t.Fatalf("doctor has no separate user config (%d) and config (%d) lines:\n%s", user, repo, out.String())
	}
	if !strings.Contains(lines[user], uh.config) || !strings.Contains(lines[user+1], "llm.provider.default") {
		t.Errorf("user config lines = %q / %q, want the path and the key it holds", lines[user], lines[user+1])
	}
	if !strings.Contains(lines[repo], configPath()) || !strings.Contains(lines[repo+1], "absent") ||
		strings.Contains(lines[repo+1], "llm.provider.default") {
		t.Errorf("config lines = %q / %q, want the repository file, absent, with no key from the user file", lines[repo], lines[repo+1])
	}
}

// TestDoctorSaysWhichConfigWinsForAKeyBothSet. llm.local.model is the one key
// both files may carry; the user config is read after the repository file.
func TestDoctorSaysWhichConfigWinsForAKeyBothSet(t *testing.T) {
	uh := newUseHarness(t)
	for path, body := range map[string]string{
		uh.config:    "llm.local.model: from-user\n",
		configPath(): "llm.local.model: from-repo\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := newRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if model, _, _ := reg.String(flags.LLMLocalModel); model != "from-user" {
		t.Fatalf("the registry reads %q; the doctor wording below assumes the user config wins", model)
	}
	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "llm.local.model also set in the user config, which is read after this file and wins") {
		t.Errorf("doctor does not say which layer wins:\n%s", out.String())
	}
}

func TestFlagsLabelsTheUserConfigLayer(t *testing.T) {
	uh := newUseHarness(t)
	if err := os.MkdirAll(filepath.Dir(uh.config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uh.config, []byte("llm.provider.default: local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := newRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := showFlags(&out, reg, nil); err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, flags.LLMDefaultProvider+" ") {
			if !strings.Contains(l, "user config") {
				t.Errorf("row = %q, want the origin to say user config", l)
			}
			return
		}
	}
	t.Fatalf("no row for %s:\n%s", flags.LLMDefaultProvider, out.String())
}

// --- a server that answered with no models ---

func emptyModelServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func pinnedLocal(t *testing.T, base string) *flags.Registry {
	t.Helper()
	newUseHarness(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), base)
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestAServerWithNoModelsIsNotReportedAsNothingAnswering(t *testing.T) {
	srv := emptyModelServer(t)
	base := srv.URL + "/v1"
	reg := pinnedLocal(t, base)

	var out bytes.Buffer
	if err := showLocal(context.Background(), &out, reg, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "none answered") || !strings.Contains(out.String(), base) ||
		!strings.Contains(out.String(), "no models") {
		t.Errorf("manvi local = \n%s\nwant the address named and no models said", out.String())
	}
	detail := localReadiness(t.Context(), reg).Detail
	if strings.Contains(detail, "nothing answered") || !strings.Contains(detail, base) || !strings.Contains(detail, "no models") {
		t.Errorf("readiness = %q, want the address named and no models said", detail)
	}
}

func TestAClosedPortStillSaysNothingAnswered(t *testing.T) {
	srv := emptyModelServer(t)
	base := srv.URL + "/v1"
	srv.Close()
	reg := pinnedLocal(t, base)

	var out bytes.Buffer
	if err := showLocal(context.Background(), &out, reg, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "none answered") {
		t.Errorf("manvi local = \n%s", out.String())
	}
	if detail := localReadiness(t.Context(), reg).Detail; !strings.Contains(detail, "nothing answered") {
		t.Errorf("readiness = %q", detail)
	}
}

// --- keys kept by anthropic-account ---

func noAnthropicKey(t *testing.T) {
	t.Helper()
	for _, s := range credentials.NewResolver().Statuses() {
		for _, name := range s.EnvVars {
			if strings.Contains(strings.ToUpper(s.Provider), "ANTHROPIC") {
				t.Setenv(name, "")
			}
		}
	}
}

// --- help exits 0 ---

func TestHelpFlagPrintsUsageAndSucceeds(t *testing.T) {
	newUseHarness(t)
	for _, args := range [][]string{{"use", "--help"}, {"use", "-h"}, {"flags", "--help"}, {"flags", "-h"}} {
		out, err := runFlags(t, args...)
		if err != nil {
			t.Errorf("manvi %v failed: %v", args, err)
		}
		if !strings.Contains(out, "usage:") || !strings.Contains(out, "manvi "+args[0]) {
			t.Errorf("manvi %v printed %q, want its usage", args, out)
		}
		if args[0] == "flags" && strings.Contains(out, "safety flag:") {
			t.Errorf("manvi %v printed the table instead of usage", args)
		}
	}
}

// --- budget without a cap ---

func TestBudgetWithoutACapSaysMeteringIsOff(t *testing.T) {
	t.Setenv(envAnthropicLedger, filepath.Join(t.TempDir(), "ledger.json"))
	t.Setenv(envAnthropicBudget, "")
	var out strings.Builder
	if err := showBudget(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "metering is off") || !strings.Contains(out.String(), envAnthropicBudget) {
		t.Errorf("manvi budget = \n%s", out.String())
	}

	t.Setenv(envAnthropicBudget, "50")
	out.Reset()
	if err := showBudget(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "metering is off") {
		t.Errorf("a capped run says metering is off:\n%s", out.String())
	}
}

// TestUseInTheFaceTellsTheStatusBarTheNewModel. A provider switch in the face
// emits one concise KindToolResult carrying the model the next turn will run,
// without duplicating the confirmation in a separate KindNotice or dumping
// CLI-only sections and footers.
func TestUseInTheFaceTellsTheStatusBarTheNewModel(t *testing.T) {
	h, sink, _ := slashHost(t)
	s2Sink := &capturingSink{}
	h.sessions["S2"] = &tuiSession{id: "S2"}
	h.sinks = func(id string) ui.Sink {
		if id == "S2" {
			return s2Sink
		}
		return sink
	}
	if err := h.Command(context.Background(), "S1", "use", "local --base-url http://127.0.0.1:9/v1 --model m"); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if got, want := kinds(sink.events), []ui.Kind{ui.KindToolStart, ui.KindToolResult}; !sameKinds(got, want) {
		t.Fatalf("transcript kinds = %v, want %v (%+v)", got, want, sink.events)
	}
	res := sink.events[1]
	if res.Model != "m" {
		t.Fatalf("tool result model = %q, want m", res.Model)
	}
	if !strings.Contains(res.Text, "manvi runs on local: local") || !strings.Contains(res.Text, "model  m") {
		t.Errorf("tool result missing active mode/model:\n%s", res.Text)
	}
	for _, unwanted := range []string{"cloud  main tier", "bedrock  ", "manvi use cloud", "this face now runs on"} {
		if strings.Contains(res.Text, unwanted) {
			t.Errorf("mutating TUI /use included unwanted text %q:\n%s", unwanted, res.Text)
		}
	}
	s2Sink.mu.Lock()
	defer s2Sink.mu.Unlock()
	if got, want := kinds(s2Sink.events), []ui.Kind{ui.KindNotice}; !sameKinds(got, want) {
		t.Fatalf("S2 kinds = %v, want %v (%+v)", got, want, s2Sink.events)
	}
	if s2Sink.events[0].Model != "m" {
		t.Fatalf("S2 notice model = %q, want m", s2Sink.events[0].Model)
	}
}

// TestTheAccountHintIsSeparatedFromWhatToSet. The hint is a fact on the
// anthropic row and "set ANTHROPIC_API_KEY" follows it on the same line; run
// together they read as one garbled sentence.
// TestUseInTheFaceReachesTheServerItNamed. /use moves the base URL at human
// authority in the running registry; readiness has to treat that URL as the
// one the operator named, and report that server rather than the default scan.
func TestUseInTheFaceReachesTheServerItNamed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m","object":"model"}]}`))
	}))
	defer srv.Close()
	h, sink, _ := slashHost(t)
	if err := h.Command(context.Background(), "S1", "use", "local --base-url "+srv.URL+"/v1 --model m"); err != nil {
		t.Fatal(err)
	}
	got := localReadiness(t.Context(), h.reg)
	if got.State != stateReady || !strings.Contains(got.Detail, srv.URL) {
		t.Fatalf("readiness after /use = %+v, want ready on %s\ntranscript:\n%s", got, srv.URL, transcript(sink))
	}
}

func TestTUICommandArgsIncludeCheckAndAllowCmdFlag(t *testing.T) {
	h := &harnessHost{}
	specs := map[string]string{}
	for _, c := range h.Commands() {
		specs[c.Name] = c.Args
	}
	for _, name := range []string{"check", "allow"} {
		args := specs[name]
		if !strings.Contains(args, "--cmd COMMAND") {
			t.Errorf("/%s Args = %q, want --cmd COMMAND", name, args)
		}
		if !strings.Contains(args, "[--task ID]") {
			t.Errorf("/%s Args = %q, want [--task ID]", name, args)
		}
	}

	// Every CLI-backed command without an intentional TUI-specific override
	// must stay synchronized with clidocs.
	tuiOverride := map[string]bool{
		"lease":    true, // bare /lease defaults to list
		"map":      true, // bare /map defaults to status
		"schedule": true, // TUI-only scheduled session resumption via manvi serve daemon
		"version":  true, // TUI /version rejects arguments
		"compact":  true, // acts on an open conversation; there is no CLI form
	}
	for _, c := range h.Commands() {
		if tuiOverride[c.Name] {
			continue
		}
		if _, ok := clidocs.LookupCommand(c.Name); !ok {
			t.Errorf("command %q is neither in clidocs nor marked as a TUI override", c.Name)
			continue
		}
		if want := clidocs.FormatCommandArgs(c.Name); c.Args != want {
			t.Errorf("/%s Args = %q, want clidocs %q", c.Name, c.Args, want)
		}
	}
}

func TestSlashLeasesHelpPrintsUsageWithoutListingLeases(t *testing.T) {
	h, _, _ := slashHost(t)
	t.Chdir(t.TempDir())

	for _, flag := range []string{"--help", "-h"} {
		var out bytes.Buffer
		if _, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", "leases", []string{flag}, &out); err != nil {
			t.Fatalf("/leases %s failed: %v (output=%q)", flag, err, out.String())
		}
		got := out.String()
		if !strings.Contains(got, "usage:") || !strings.Contains(got, "/lease [list|acquire|release]") || strings.Contains(got, "manvi lease") {
			t.Fatalf("/leases %s printed %q, want concise /lease usage text", flag, got)
		}
	}

	// UI-local commands (help, clear, quit) live exclusively in manvi/ui/tui
	// and are not registered on harnessHost.
	for _, name := range []string{"help", "clear", "cls", "quit", "exit"} {
		var out bytes.Buffer
		if _, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", name, []string{"--help"}, &out); err == nil {
			t.Fatalf("harnessHost.runCommand(%q) succeeded, want unknown command error", name)
		}
	}
}

func TestArgsNoneHostCommandsRejectUnexpectedArgsAndAnswerHelp(t *testing.T) {
	h, _, _ := slashHost(t)
	t.Chdir(t.TempDir())

	specByName := map[string]tui.CommandSpec{}
	for _, spec := range h.Commands() {
		specByName[spec.Name] = spec
	}

	zeroArgHostCmds := []string{"doctor", "providers", "agents", "tiers", "gusset-check", "version"}
	for _, name := range zeroArgHostCmds {
		spec, ok := specByName[name]
		if !ok {
			t.Fatalf("harnessHost.Commands() missing %q", name)
		}
		if spec.ArgPolicy != tui.ArgsNone {
			t.Errorf("/%s ArgPolicy = %v, want tui.ArgsNone", name, spec.ArgPolicy)
		}

		t.Run(name+"/reject-flag", func(t *testing.T) {
			var out bytes.Buffer
			_, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", name, []string{"--bogus"}, &out)
			if err == nil {
				t.Fatalf("/%s --bogus succeeded (output=%q), want error", name, out.String())
			}
			if !strings.Contains(err.Error(), `unknown option "--bogus"`) || !strings.Contains(err.Error(), "/"+name+" --help") || strings.Contains(err.Error(), "manvi "+name) {
				t.Errorf("/%s --bogus err = %q, want surface-aware unknown option error", name, err.Error())
			}
		})

		t.Run(name+"/reject-positional", func(t *testing.T) {
			var out bytes.Buffer
			_, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", name, []string{"extra"}, &out)
			if err == nil {
				t.Fatalf("/%s extra succeeded (output=%q), want error", name, out.String())
			}
			if !strings.Contains(err.Error(), `unexpected argument "extra"`) || !strings.Contains(err.Error(), "/"+name+" --help") || strings.Contains(err.Error(), "manvi "+name) {
				t.Errorf("/%s extra err = %q, want surface-aware unexpected argument error", name, err.Error())
			}
		})

		t.Run(name+"/help", func(t *testing.T) {
			for _, flag := range []string{"-h", "--help"} {
				var out bytes.Buffer
				if _, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", name, []string{flag}, &out); err != nil {
					t.Fatalf("/%s %s failed: %v", name, flag, err)
				}
				if got := out.String(); !strings.Contains(got, "usage:") {
					t.Errorf("/%s %s output = %q, want usage:", name, flag, got)
				}
			}
		})
	}
}

func TestBudgetCommandSummaryMatchesMultiProviderCLIDocs(t *testing.T) {
	h := &harnessHost{}
	var budgetSpec tui.CommandSpec
	found := false
	for _, spec := range h.Commands() {
		if spec.Name == "budget" {
			budgetSpec = spec
			found = true
			break
		}
	}
	if !found {
		t.Fatal("harnessHost.Commands() missing budget")
	}
	if !strings.Contains(budgetSpec.Summary, "hosted provider spend") {
		t.Errorf("harnessHost budget Summary = %q, want substring %q", budgetSpec.Summary, "hosted provider spend")
	}
	for _, want := range []string{"hosted provider spend", "MANVI_BUDGET_DAILY_USD", "MANVI_BUDGET_RUN_USD"} {
		if !strings.Contains(budgetSpec.Detail, want) {
			t.Errorf("harnessHost budget Detail = %q, want substring %q", budgetSpec.Detail, want)
		}
	}
	if strings.Contains(budgetSpec.Summary, "MANVI_ANTHROPIC_BUDGET_USD") || strings.Contains(budgetSpec.Detail, "MANVI_ANTHROPIC_BUDGET_USD") {
		t.Errorf("harnessHost budget copy (%q / %q) should not reference legacy MANVI_ANTHROPIC_BUDGET_USD", budgetSpec.Summary, budgetSpec.Detail)
	}

	usage := clidocs.FormatCommandUsage("budget")
	for _, want := range []string{"hosted provider spend", "MANVI_BUDGET_DAILY_USD", "MANVI_BUDGET_RUN_USD"} {
		if !strings.Contains(usage, want) {
			t.Errorf("clidocs.FormatCommandUsage(budget) = %q, want substring %q", usage, want)
		}
	}
	if strings.Contains(usage, "MANVI_ANTHROPIC_BUDGET_USD") {
		t.Errorf("clidocs.FormatCommandUsage(budget) = %q, should not reference legacy MANVI_ANTHROPIC_BUDGET_USD", usage)
	}
}
