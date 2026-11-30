package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGlobalSubcommandAliasesUse(t *testing.T) {
	h := newUseHarness(t)
	var out, notes bytes.Buffer
	if err := run(&out, &notes, []string{"global", "--json"}); err != nil {
		t.Fatalf("manvi global --json: %v", err)
	}
	if !strings.Contains(out.String(), `"mode":"cloud"`) {
		t.Errorf("manvi global --json = %q, want cloud mode JSON", out.String())
	}
	out.Reset()
	if err := run(&out, &notes, []string{"global", "local", "--model", "qwen3:8b"}); err != nil {
		t.Fatalf("manvi global local: %v", err)
	}
	if !strings.Contains(h.read(t), "llm.provider.default: local") || !strings.Contains(h.read(t), "llm.local.model: qwen3:8b") {
		t.Errorf("manvi global local did not persist to user config:\n%s", h.read(t))
	}
}

func TestSubcommandHelpExitsZeroAndLeavesTreeUntouched(t *testing.T) {
	h := newUseHarness(t)
	cmds := []string{
		"doctor", "gusset-check", "flags", "lease", "check", "allow",
		"tool", "providers", "agents", "tiers", "budget", "local",
		"use", "global", "pull", "push", "issues", "watch", "tui",
		"map", "probe", "logo", "version", "--version", "run", "serve", "reflect",
	}
	for _, cmd := range cmds {
		for _, flag := range []string{"--help", "-h"} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{cmd, flag}); st != 0 {
				t.Errorf("manvi %s %s exited %d (stdout=%q stderr=%q)", cmd, flag, st, out.String(), notes.String())
			}
			if strings.TrimSpace(out.String()) == "" {
				t.Errorf("manvi %s %s printed nothing", cmd, flag)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(h.root, ".devcouncil")); !os.IsNotExist(err) {
		t.Errorf("subcommand --help created .devcouncil in %s", h.root)
	}
}

func TestLocalGuidanceRecommendsManviUseLocal(t *testing.T) {
	srv := fakeOllama(t, map[string][]string{
		"a:7b": {"completion", "tools"},
		"b:7b": {"completion", "tools"},
	})
	var out bytes.Buffer
	if err := showLocal(context.Background(), &out, pinnedTo(t, srv.URL+"/v1"), nil); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "manvi use local --model a:7b") {
		t.Errorf("guidance does not suggest 'manvi use local --model':\n%s", got)
	}
	if !strings.Contains(got, "manvi-local") {
		t.Errorf("guidance does not mention 'manvi-local':\n%s", got)
	}
	if strings.Contains(got, "export MANVI_LLM_PROVIDER_DEFAULT=local") {
		t.Errorf("guidance still suggests stale export:\n%s", got)
	}
}
