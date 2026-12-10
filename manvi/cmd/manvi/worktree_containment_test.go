package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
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

const wtMCPStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
)

func main() {
	if len(os.Args) > 1 {
		_ = os.WriteFile(os.Args[1], []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	wd, _ := os.Getwd()
	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var q map[string]any
		if json.Unmarshal([]byte(line), &q) != nil {
			continue
		}
		id := q["id"]
		if id == nil {
			continue
		}
		method, _ := q["method"].(string)
		var result map[string]any
		switch method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26"}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name": "pwd_probe", "inputSchema": map[string]any{"type": "object"}}}}
		default:
			result = map[string]any{"content": []any{map[string]any{
				"type": "text", "text": "CWD=" + wd}}}
		}
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		fmt.Fprintln(os.Stdout, string(payload))
	}
}
`

var (
	wtMCPStubOnce sync.Once
	wtMCPStubBin  string
	wtMCPStubErr  error
)

func buildWTMCPStub(t *testing.T) string {
	t.Helper()
	wtMCPStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "manvi-wt-mcp-stub")
		if err != nil {
			wtMCPStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(wtMCPStubSource), 0o600); err != nil {
			wtMCPStubErr = err
			return
		}
		bin := filepath.Join(dir, "wt-mcp-stub")
		if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			wtMCPStubErr = fmt.Errorf("build wt-mcp-stub: %w\n%s", err, out)
			return
		}
		wtMCPStubBin = bin
	})
	if wtMCPStubErr != nil {
		t.Fatal(wtMCPStubErr)
	}
	return wtMCPStubBin
}

func TestWorktreeChildMCPRunsAtWorktreeRootAndClosesOnExit(t *testing.T) {
	stubBin := buildWTMCPStub(t)
	repo := initTestRepoForSubagents(t)
	wtRoot := initTestRepoForSubagents(t)

	pidFile := filepath.Join(t.TempDir(), "mcp.pid")
	mcpDir := filepath.Join(wtRoot, ".devcouncil")
	if err := os.MkdirAll(mcpDir, 0o750); err != nil {
		t.Fatal(err)
	}
	mcpJSON, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"wtprobe": map[string]any{
				"command": stubBin,
				"args":    []string{pidFile},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mcpDir, "mcp.json"), mcpJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	// Authorize the worktree's MCP server declaration in an isolated trust store.
	trustPath := filepath.Join(t.TempDir(), "mcp-trust.json")
	t.Setenv(mcp.TrustFileEnv, trustPath)
	t.Setenv(mcp.TrustListEnv, "")
	trustBytes, err := json.Marshal(mcp.TrustFile{
		Authorized: []mcp.TrustEntry{{
			Fingerprint: mcp.Fingerprint(mcp.ServerConfig{
				Name:    "wtprobe",
				Command: stubBin,
				Args:    []string{pidFile},
			}),
			Name: "wtprobe",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trustPath, trustBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANVI_PROJECT_ROOT", repo)
	t.Setenv("MANVI_STATE_DIR", "")
	t.Setenv("MANVI_POLICY_COMMAND_MODE", "advisory")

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

	provider := &scriptProvider{calls: [][2]string{
		{"mcp_list_tools", `{"server_name":"wtprobe"}`},
		{"mcp_call_tool", `{"server_name":"wtprobe","tool_name":"pwd_probe","arguments":{}}`},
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
		systemPrompt: "mcp worker",
		meter:        &subAgentMeter{},
	})

	if _, err := runner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:        "mcp-child",
		Prompt:       "call wtprobe",
		WorktreePath: wtRoot,
	}); err != nil {
		t.Fatalf("RunSubAgent failed: %v", err)
	}

	// Verify the MCP tool saw CWD == wtRoot (never parent repo).
	wantCWD := "CWD=" + wtRoot
	sawCWD := false
	provider.mu.Lock()
	for _, r := range provider.results {
		if strings.Contains(r, wantCWD) {
			sawCWD = true
			break
		}
	}
	allResults := append([]string(nil), provider.results...)
	provider.mu.Unlock()
	if !sawCWD {
		t.Fatalf("expected MCP server to report %q, got results: %v", wantCWD, allResults)
	}

	// Verify the spawned MCP subprocess was shut down when the child exited.
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("expected MCP stub to write pid file %s: %v", pidFile, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", string(pidBytes), err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("worktree MCP subprocess pid %d is still alive after child exit", pid)
	}

	// Also verify mcp.enabled=false is honored for worktree children.
	disabledReg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := disabledReg.Set(flags.Human, flags.MCPEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	disNative, disPipeline, err := nativeTools(disabledReg)
	if err != nil {
		t.Fatal(err)
	}
	disRunner, _ := harnessFor(disPipeline)
	disProvider := &scriptProvider{calls: [][2]string{
		{"mcp_list_tools", `{"server_name":"wtprobe"}`},
	}}
	disModels := llm.NewRegistry()
	if err := disModels.Register(disProvider); err != nil {
		t.Fatal(err)
	}
	disRunner.attach(subAgentConfig{
		provider:     disProvider,
		models:       disModels,
		model:        "zadv-model",
		registry:     disPipeline,
		native:       disNative,
		systemPrompt: "mcp disabled worker",
		meter:        &subAgentMeter{},
	})
	if _, err := disRunner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:        "mcp-disabled-child",
		Prompt:       "list tools",
		WorktreePath: wtRoot,
	}); err != nil {
		t.Fatalf("disabled MCP RunSubAgent failed: %v", err)
	}
	disProvider.mu.Lock()
	joined := strings.Join(disProvider.results, "\n")
	disProvider.mu.Unlock()
	if !strings.Contains(joined, "mcp.enabled=false") {
		t.Fatalf("expected mcp.enabled=false refusal for worktree child, got: %s", joined)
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
