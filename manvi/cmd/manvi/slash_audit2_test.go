package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// TestHelpAfterOtherArgumentsIsStillHelp. The usage text promises that
// '--help' after any command is a help request, and only the second position
// was honoured: 'check README.md --help' judged the write, 'lease list --help'
// read the store, and 'flags set --help' refused for want of a KEY.
func TestHelpAfterOtherArgumentsIsStillHelp(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{
		{"check", "README.md", "--help"},
		{"check", "README.md", "--task", "T", "-h"},
		{"map", "status", "--help"},
		{"lease", "list", "--help"},
		{"flags", "set", "--help"},
	} {
		var out, notes bytes.Buffer
		if err := run(&out, &notes, args); err != nil {
			t.Errorf("manvi %s: %v", strings.Join(args, " "), err)
			continue
		}
		got := out.String()
		if !strings.Contains(got, "manvi "+args[0]) {
			t.Errorf("manvi %s printed no usage for it:\n%s", strings.Join(args, " "), got)
		}
		for _, ran := range []string{"ALLOW", "generation", "no active leases"} {
			if strings.Contains(got, ran) {
				t.Errorf("manvi %s ran the command instead of describing it:\n%s", strings.Join(args, " "), got)
			}
		}
	}
}

// 'use --model X cloud --help': the flag set stopped at the mode and the
// request was refused as an unexpected argument. It is answered, and nothing
// is written.
func TestUseAnswersHelpAfterTheMode(t *testing.T) {
	uh := newUseHarness(t)
	out, err := uh.run(t, "--model", "claude-sonnet-5-5", "cloud", "--help")
	if err != nil {
		t.Fatalf("use --model X cloud --help: %v", err)
	}
	if !strings.Contains(out, "manvi use") {
		t.Fatalf("no usage:\n%s", out)
	}
	if got := uh.read(t); strings.Contains(got, "llm.provider.default") {
		t.Fatalf("a help request wrote the user config:\n%s", got)
	}
}

// /use moves several keys; if the face could adopt only some, it ran on a
// provider from the new choice and a model from the old one. It adopts all of
// them or none.
func TestUseInTheFaceAdoptsAllOrNothing(t *testing.T) {
	h, _, _ := slashHost(t)
	real := h.reg
	partial := flags.New()
	for _, k := range real.Keys() {
		d, _ := real.Def(k)
		if k == flags.LLMLocalModel {
			d.Mutable = flags.Startup // as though the face read it once at boot
		}
		if err := partial.Define(d); err != nil {
			t.Fatal(err)
		}
	}
	partial.Seal()
	h.reg = partial
	before, _, _ := h.reg.String(flags.LLMDefaultProvider)
	var out bytes.Buffer
	if _, err := h.useCommand("S1", &out, []string{"local", "--base-url", "http://127.0.0.1:9/v1", "--model", "m"}); err == nil {
		t.Fatal("a key the face cannot adopt was not reported")
	}
	if got, _, _ := h.reg.String(flags.LLMDefaultProvider); got != before {
		t.Fatalf("provider moved to %q although the model could not; want it left at %q", got, before)
	}
}

// A saved choice the settings then fail to load leaves this face as it was,
// and the message says so.
func TestUseInTheFaceSaysItDidNotSwitchWhenTheSettingsNoLongerLoad(t *testing.T) {
	h, _, _ := slashHost(t)
	h.rebuildRegistry = func() (*flags.Registry, error) { return nil, errors.New("line 3: bad value") }
	var out bytes.Buffer
	_, err := h.useCommand("S1", &out, []string{"local", "--base-url", "http://127.0.0.1:9/v1"})
	if err == nil || !strings.Contains(err.Error(), "did not switch") {
		t.Fatalf("err = %v, want it to say this face did not switch", err)
	}
}

// With no local model set, the status bar named the cloud model the operator
// had just switched away from.
func TestUseLocalWithNoModelNamesTheProviderOnTheStatusBar(t *testing.T) {
	h, sink, _ := slashHost(t)
	if err := h.Command(context.Background(), "S1", "use", "local --base-url http://127.0.0.1:9/v1"); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if got, want := kinds(sink.events), []ui.Kind{ui.KindToolStart, ui.KindToolResult}; !sameKinds(got, want) {
		t.Fatalf("transcript kinds = %v, want %v (%+v)", got, want, sink.events)
	}
	if got := sink.events[1].Model; got != "local" {
		t.Fatalf("tool result model = %q, want local", got)
	}
}

// Another process that edits the user config between this one's read and its
// write lost its edit: the rename replaced the file with one built from the
// old contents.
func TestAConcurrentUserConfigEditIsNotLost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("llm.provider.default: anthropic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	once := false
	beforeUserConfigWrite = func(string) {
		if once {
			return
		}
		once = true
		if err := os.WriteFile(path, []byte("llm.provider.default: anthropic\nllm.tier.main: claude-sonnet-5-5\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { beforeUserConfigWrite = func(string) {} })
	if err := setUserConfigValues(path, []configPair{{flags.LLMLocalModel, "m"}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); !strings.Contains(got, "llm.tier.main: claude-sonnet-5-5") || !strings.Contains(got, "llm.local.model: m") {
		t.Fatalf("an edit was lost:\n%s", got)
	}
}

// ~/.local/bin/manvi-global runs 'manvi global'; the alias is the same switch
// as 'manvi use', on the command line and in the face.
func TestGlobalIsUse(t *testing.T) {
	uh := newUseHarness(t)
	var out, notes bytes.Buffer
	if err := run(&out, &notes, []string{"global", "local", "--base-url", "http://127.0.0.1:9/v1", "--model", "m"}); err != nil {
		t.Fatalf("manvi global local: %v", err)
	}
	if got := uh.read(t); !strings.Contains(got, "llm.provider.default: local") {
		t.Fatalf("manvi global local did not save the choice:\n%s", got)
	}
	out.Reset()
	if err := run(&out, &notes, []string{"global", "--help"}); err != nil || !strings.Contains(out.String(), "manvi use") {
		t.Fatalf("manvi global --help: err=%v\n%s", err, out.String())
	}
	h, sink, faceConfig := slashHost(t)
	if err := h.Command(context.Background(), "S1", "global", "cloud"); err != nil {
		t.Fatal(err)
	}
	if got := faceConfig.read(t); !strings.Contains(got, "llm.provider.default: anthropic") {
		t.Fatalf("/global cloud did not save the choice:\n%s\n%s", got, transcript(sink))
	}
	if got, want := kinds(sink.events), []ui.Kind{ui.KindToolStart, ui.KindToolResult}; !sameKinds(got, want) {
		t.Fatalf("/global cloud kinds = %v, want %v (%+v)", got, want, sink.events)
	}
	for _, unwanted := range []string{"local  http", "bedrock  ", "manvi use cloud", "this face now runs on"} {
		if strings.Contains(sink.events[1].Text, unwanted) {
			t.Errorf("/global cloud included unwanted text %q:\n%s", unwanted, sink.events[1].Text)
		}
	}
}

// '--' ends the options, so what follows it is an argument even when it reads
// like a help request: 'check -- --help' is a question about a file of that name.
func TestHelpRequestedStopsAtTheEndOfOptions(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"--help"}, true},
		{[]string{"a", "b", "-h"}, true},
		{[]string{"--", "--help"}, false},
		{[]string{"a", "--", "-h"}, false},
		{[]string{"--helpful"}, false},
	} {
		if got := helpRequested(c.args); got != c.want {
			t.Errorf("helpRequested(%q) = %v, want %v", c.args, got, c.want)
		}
	}
}

// The face's slash commands do not go through run(), so they need the same
// rule: '/check README.md --help' judged the write.
func TestSlashHelpAfterArgumentsIsHelpInTheFace(t *testing.T) {
	t.Chdir(t.TempDir())
	h, sink, _ := slashHost(t)
	if err := h.Command(context.Background(), "S1", "check", "README.md --help"); err != nil {
		t.Fatal(err)
	}
	got := transcript(sink)
	if !strings.Contains(got, "/check (PATH | --cmd COMMAND)") || strings.Contains(got, "manvi check") || strings.Contains(got, "ALLOW") {
		t.Fatalf("/check README.md --help did not answer with concise slash usage:\n%s", got)
	}
}

// A command that failed with nothing printed left its start row reading
// "Running /issues" for the rest of the session: no result ever answered it.
func TestAFailedCommandWithNoOutputSettlesItsRow(t *testing.T) {
	h, sink, _ := slashHost(t)
	if err := h.Command(context.Background(), "S1", "version", "extra"); err != nil {
		t.Fatal(err)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var kinds []ui.Kind
	settled := false
	for _, e := range sink.events {
		kinds = append(kinds, e.Kind)
		if e.Kind == ui.KindToolResult && e.IsError {
			settled = true
		}
	}
	if !settled {
		t.Fatalf("no failed result answered the command's start row; events = %v", kinds)
	}
}

// Every server answering with nothing loaded is not a ready provider: no turn
// can run on any of them.
func TestDoctorDoesNotCallSeveralIdleServersReady(t *testing.T) {
	idle := []local.Server{{BaseURL: "http://127.0.0.1:11434/v1"}, {BaseURL: "http://127.0.0.1:1234/v1"}}
	r := localReadinessOf(idle, "", "default", false)
	if r.State == stateReady {
		t.Fatalf("two idle servers reported %+v", r)
	}
	if !strings.Contains(r.Detail, "no models") {
		t.Fatalf("detail %q does not say why", r.Detail)
	}
	mixed := []local.Server{idle[0], {BaseURL: "http://127.0.0.1:8080/v1", Models: []local.ServedModel{{ID: "m"}}}}
	if r := localReadinessOf(mixed, "", "default", false); r.State != stateReady {
		t.Fatalf("a server with a model among idle ones reported %+v", r)
	}
}

// 'manvi local' lists idle servers now, and its how-to-use advice must not
// follow them: it told the operator to run against a server with no model.
func TestLocalGivesNoRunAdviceForAnIdleServer(t *testing.T) {
	reg := newTestRegistry(t)
	// As on the machine it was seen on: a local model configured and the
	// provider still cloud, which is the branch that printed the advice.
	if err := reg.Set(flags.Human, flags.LLMLocalModel, "qwen3:0.6b"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	reportHowToUse(context.Background(), &out, reg,
		[]local.Server{{BaseURL: "http://127.0.0.1:9/v1"}}, false)
	got := out.String()
	if strings.Contains(got, "manvi probe local") || strings.Contains(got, "export ") {
		t.Fatalf("advice for a server that serves no model:\n%s", got)
	}
}
