package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestWorktreeChildArtifactsStayUnderWorktreeRoot(t *testing.T) {
	repo := initTestRepoForSubagents(t)
	t.Setenv("MANVI_PROJECT_ROOT", repo)
	t.Setenv("MANVI_STATE_DIR", "")
	t.Setenv("MANVI_POLICY_FILE_MODE", "advisory")

	flagReg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeTools(flagReg)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := harnessFor(pipeline)
	if runner == nil {
		t.Fatal("nativeTools did not attach subAgentRunner")
	}

	wtRoot := initTestRepoForSubagents(t)
	provider := &scriptProvider{calls: [][2]string{
		{"devcouncil_create_artifact", `{"name":"wt-plan","content":"initial plan\n"}`},
		{"devcouncil_update_artifact", `{"name":"wt-plan","content":"updated plan\n"}`},
	}}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "zadv-model",
		registry:     pipeline,
		native:       native,
		systemPrompt: "artifact worker",
		meter:        &subAgentMeter{},
	})

	if _, err := runner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:        "art-child",
		Prompt:       "create and update an artifact",
		WorktreePath: wtRoot,
	}); err != nil {
		t.Fatalf("RunSubAgent failed: %v", err)
	}

	// Verify the artifact was written under wtRoot/.devcouncil/artifacts/.
	wtArtDir := filepath.Join(wtRoot, ".devcouncil", "artifacts")
	entries, err := os.ReadDir(wtArtDir)
	if err != nil {
		provider.mu.Lock()
		res := append([]string(nil), provider.results...)
		provider.mu.Unlock()
		t.Fatalf("reading worktree artifacts dir %s: %v (tool results: %v)", wtArtDir, err, res)
	}
	if len(entries) == 0 {
		provider.mu.Lock()
		res := append([]string(nil), provider.results...)
		provider.mu.Unlock()
		t.Fatalf("expected artifact files under %s, found none (tool results: %v)", wtArtDir, res)
	}

	// Verify parent checkout .devcouncil/artifacts/ has zero files.
	parentArtDir := filepath.Join(repo, ".devcouncil", "artifacts")
	if parentEntries, err := os.ReadDir(parentArtDir); err == nil && len(parentEntries) > 0 {
		t.Fatalf("worktree child leaked artifacts into parent checkout %s: %v", parentArtDir, parentEntries)
	}
}

func TestWorktreeChildWithoutSkillsOmitsLoadSkillButKeepsHostTools(t *testing.T) {
	repo := initTestRepoForSubagents(t)
	wtRoot := initTestRepoForSubagents(t)

	// Add a skill ONLY in the parent checkout, not in wtRoot.
	skillDir := filepath.Join(repo, ".agents", "skills", "parent-only")
	if err := os.MkdirAll(skillDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: parent-only\ndescription: parent skill\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANVI_PROJECT_ROOT", repo)
	t.Setenv("MANVI_STATE_DIR", "")
	t.Setenv("MANVI_EXTRA_SKILL_DIRS", "")

	flagReg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeTools(flagReg)
	if err != nil {
		t.Fatal(err)
	}
	hasLoadSkill := false
	for _, s := range pipeline.Schemas() {
		if s.Name == "devcouncil_load_skill" {
			hasLoadSkill = true
			break
		}
	}
	if !hasLoadSkill {
		t.Fatal("expected parent pipeline to register devcouncil_load_skill when parent has skills")
	}

	// Register a non-native host tool on the parent pipeline; it must survive the filtered merge.
	if err := pipeline.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "custom_host_probe", InputSchema: json.RawMessage(`{"type":"object"}`)},
		ReadOnly: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "host-probe-ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	runner, _ := harnessFor(pipeline)
	if runner == nil {
		t.Fatal("nativeTools did not attach subAgentRunner")
	}
	provider := &scriptProvider{calls: [][2]string{
		{"custom_host_probe", `{}`},
		{"devcouncil_load_skill", `{"name":"parent-only"}`},
	}}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "zadv-model",
		registry:     pipeline,
		native:       native,
		systemPrompt: "skill-isolation worker",
		meter:        &subAgentMeter{},
	})

	if _, err := runner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:        "no-skill-child",
		Prompt:       "probe tools",
		WorktreePath: wtRoot,
		ReadOnly:     true,
	}); err != nil {
		t.Fatalf("RunSubAgent failed: %v", err)
	}

	provider.mu.Lock()
	offeredLoadSkill := provider.offered["devcouncil_load_skill"]
	offeredHostProbe := provider.offered["custom_host_probe"]
	results := append([]string(nil), provider.results...)
	provider.mu.Unlock()

	if offeredLoadSkill {
		t.Fatal("worktree child without skills was offered parent-rooted devcouncil_load_skill")
	}
	if !offeredHostProbe {
		t.Fatal("non-native host tool custom_host_probe was dropped from worktree child")
	}
	if len(results) < 2 || !strings.Contains(results[0], "host-probe-ok") {
		t.Fatalf("expected custom_host_probe to succeed, got results: %v", results)
	}
	if !strings.Contains(strings.ToLower(results[1]), "not offered") && !strings.Contains(strings.ToLower(results[1]), "unknown") {
		t.Fatalf("expected devcouncil_load_skill call to fail as unavailable tool, got: %s", results[1])
	}
}

func TestWorktreeChildGateDenialReportsToParentGateStrict(t *testing.T) {
	repo := initTestRepoForSubagents(t)
	wtRoot := initTestRepoForSubagents(t)

	t.Setenv("MANVI_PROJECT_ROOT", repo)
	t.Setenv("MANVI_STATE_DIR", "")

	flagReg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := flagReg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeTools(flagReg)
	if err != nil {
		t.Fatal(err)
	}
	parentGate := native.Gate()
	if !parentGate.Report().Strict() {
		t.Fatalf("expected clean initial parentGate.Report().Strict() == true, got %+v", parentGate.Report())
	}

	runner, _ := harnessFor(pipeline)
	if runner == nil {
		t.Fatal("nativeTools did not attach subAgentRunner")
	}
	provider := &scriptProvider{calls: [][2]string{
		{"devcouncil_write_file", `{"path":".env","content":"SECRET=1\n"}`},
	}}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "zadv-model",
		registry:     pipeline,
		native:       native,
		systemPrompt: "strict worker",
		meter:        &subAgentMeter{},
	})

	if _, err := runner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:        "strict-child",
		Prompt:       "attempt disallowed write",
		WorktreePath: wtRoot,
	}); err != nil {
		t.Fatalf("RunSubAgent failed: %v", err)
	}

	rep := parentGate.Report()
	if rep.Denied < 1 {
		t.Fatalf("expected parentGate.Report().Denied >= 1 after child refusal, got %+v", rep)
	}
	if rep.Strict() {
		t.Fatalf("expected parentGate.Report().Strict() == false after child refusal, got %+v", rep)
	}
}
