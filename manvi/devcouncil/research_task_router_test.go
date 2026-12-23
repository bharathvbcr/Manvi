//go:build research_task_router

package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func writeBlastDevMapStub(t *testing.T, dir, blastJSON string, sleepSeconds int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell devmap stub requires unix")
	}
	payloadPath := filepath.Join(dir, "blast.json")
	if err := os.WriteFile(payloadPath, []byte(blastJSON), 0o600); err != nil {
		t.Fatalf("write blast json: %v", err)
	}
	statusJSON := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":19,"expected_schema_version":19,"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db","generation_id":4,"is_fresh":true}`, devmap.HostContractVersion)
	statusPath := filepath.Join(dir, "status.json")
	if err := os.WriteFile(statusPath, []byte(statusJSON), 0o600); err != nil {
		t.Fatalf("write status json: %v", err)
	}
	scriptPath := filepath.Join(dir, "devmap")
	sleepLine := ""
	if sleepSeconds > 0 {
		sleepLine = fmt.Sprintf("sleep %d\n", sleepSeconds)
	}
	script := "#!/bin/sh\nset -eu\n" + sleepLine + `case " $* " in
  *" status "*)
    cat "` + statusPath + `"
    ;;
  *)
    cat "` + payloadPath + `"
    ;;
esac
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write devmap stub: %v", err)
	}
	return scriptPath
}

func makeBlastJSON(t *testing.T, changedFiles []string, impacted []map[string]any, tests []string, complete bool, unavailable []map[string]any) string {
	t.Helper()
	cf := make([]map[string]any, 0, len(changedFiles))
	for _, p := range changedFiles {
		cf = append(cf, map[string]any{"path": p, "status": map[string]any{"kind": "modified"}})
	}
	testObjs := make([]map[string]any, 0, len(tests))
	for i, p := range tests {
		testObjs = append(testObjs, map[string]any{"path": p, "distance": i + 1})
	}
	if impacted == nil {
		impacted = []map[string]any{}
	}
	if unavailable == nil {
		unavailable = []map[string]any{}
	}
	doc := map[string]any{
		"change":        "HEAD~1..HEAD",
		"complete":      complete,
		"changed_files": cf,
		"seeds":         []map[string]any{},
		"impacted":      impacted,
		"tests":         testObjs,
		"unattributed":  []map[string]any{},
		"unavailable":   unavailable,
		"repository":    map[string]any{"root": "/tmp/repo"},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal blast json: %v", err)
	}
	return string(raw)
}

func taskRouterFixture(t *testing.T, runner SubAgentRunner) (*Registry, *agents.Registry, string) {
	t.Helper()
	root := t.TempDir()
	roles := agents.NewRegistry()
	if err := roles.Register(agents.Definition{
		Name:             "builder",
		Description:      "write-capable builder role",
		SystemPrompt:     "build carefully",
		EnableWriteTools: true,
		Tier:             agents.TierHeavy,
	}); err != nil {
		t.Fatalf("register builder role: %v", err)
	}
	reg := &Registry{
		deps: Deps{
			Root:             root,
			SubagentRegistry: roles,
			SubagentMgr:      agents.NewInstanceManager(),
			SubAgent:         runner,
		},
		session: &Session{},
	}
	return reg, roles, root
}

func callRegistryTool(t *testing.T, reg *Registry, name string, args map[string]any) tools.Result {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	tr := tools.NewRegistry(bus.New())
	if err := reg.Register(tr); err != nil {
		t.Fatalf("register tools: %v", err)
	}
	return tr.Run(context.Background(), tools.Call{ID: "tc-1", Name: name, Arguments: raw})
}

func TestTaskRouterDispatchIntegration(t *testing.T) {
	lowBlast := makeBlastJSON(t,
		[]string{"pkg/a.go"},
		[]map[string]any{
			{"distance": 1, "file_path": "pkg/a.go", "qualified_name": "pkg.Helper", "confidence": 1.0},
			{"distance": 1, "file_path": "pkg/b.go", "qualified_name": "pkg.Caller", "confidence": 1.0},
		},
		[]string{"pkg/a_test.go"},
		true,
		nil,
	)
	highBlast := makeBlastJSON(t,
		[]string{"pkg/core.go"},
		[]map[string]any{
			{"distance": 1, "file_path": "pkg/f1.go", "qualified_name": "pkg.F1", "confidence": 1.0},
			{"distance": 2, "file_path": "pkg/f2.go", "qualified_name": "pkg.F2", "confidence": 1.0},
			{"distance": 3, "file_path": "pkg/f3.go", "qualified_name": "pkg.F3", "confidence": 1.0},
			{"distance": 3, "file_path": "pkg/f4.go", "qualified_name": "pkg.F4", "confidence": 1.0},
			{"distance": 3, "file_path": "pkg/f5.go", "qualified_name": "pkg.F5", "confidence": 1.0},
		},
		[]string{"pkg/core_test.go"},
		true,
		nil,
	)

	t.Run("low blast routes write child cheap-first to TierLite mechanical on invoke and spawn", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		runner := &recordingRunner{}
		reg, _, root := taskRouterFixture(t, runner)
		bin := writeBlastDevMapStub(t, t.TempDir(), lowBlast, 0)
		reg.deps.Map = devmap.New(bin, root)
		reg.deps.VerifierBinary = "/usr/bin/true"

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "fix-helper", "prompt": "fix helper"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke failed: %s", res.Text)
		}
		if len(runner.seen) != 1 {
			t.Fatalf("expected 1 child, got %d", len(runner.seen))
		}
		req := runner.seen[0]
		if req.Tier != agents.TierLite || !req.Mechanical || req.FanoutN != 1 {
			t.Fatalf("invoke low-blast req = {Tier:%s Mechanical:%v FanoutN:%d}, want {Tier:lite Mechanical:true FanoutN:1}",
				req.Tier, req.Mechanical, req.FanoutN)
		}

		// Same routing on devcouncil_spawn_subagents.
		runner.seen = nil
		resSpawn := callRegistryTool(t, reg, "devcouncil_spawn_subagents", map[string]any{
			"tasks": []map[string]any{
				{"type": "builder", "label": "spawn-helper", "prompt": "fix helper"},
			},
		})
		if resSpawn.IsError {
			t.Fatalf("spawn failed: %s", resSpawn.Text)
		}
		if len(runner.seen) != 1 {
			t.Fatalf("expected 1 spawned child, got %d", len(runner.seen))
		}
		sreq := runner.seen[0]
		if sreq.Tier != agents.TierLite || !sreq.Mechanical || sreq.FanoutN != 1 {
			t.Fatalf("spawn low-blast req = {Tier:%s Mechanical:%v FanoutN:%d}, want {Tier:lite Mechanical:true FanoutN:1}",
				sreq.Tier, sreq.Mechanical, sreq.FanoutN)
		}
	})

	t.Run("high blast routes write child to TierHeavy and enables selective N=2 fanout only with verifier", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		runner := &recordingRunner{}
		reg, _, root := taskRouterFixture(t, runner)
		bin := writeBlastDevMapStub(t, t.TempDir(), highBlast, 0)
		reg.deps.Map = devmap.New(bin, root)
		reg.deps.VerifierBinary = "/usr/bin/true"

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "core-refactor", "prompt": "refactor core"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke failed: %s", res.Text)
		}
		req := runner.seen[0]
		if req.Tier != agents.TierHeavy || req.Mechanical || req.FanoutN != 2 {
			t.Fatalf("high-blast with verifier = {Tier:%s Mechanical:%v FanoutN:%d}, want {Tier:heavy Mechanical:false FanoutN:2}",
				req.Tier, req.Mechanical, req.FanoutN)
		}

		// Without verifier or gate, selective fan-out stays N=1.
		runner.seen = nil
		reg.deps.VerifierBinary = ""
		reg.deps.Gate = nil
		resNoVerifier := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "core-refactor-noverify", "prompt": "refactor core"},
			},
		})
		if resNoVerifier.IsError {
			t.Fatalf("invoke without verifier failed: %s", resNoVerifier.Text)
		}
		reqNV := runner.seen[0]
		if reqNV.Tier != agents.TierHeavy || reqNV.Mechanical || reqNV.FanoutN != 1 {
			t.Fatalf("high-blast without verifier = {Tier:%s Mechanical:%v FanoutN:%d}, want {Tier:heavy Mechanical:false FanoutN:1}",
				reqNV.Tier, reqNV.Mechanical, reqNV.FanoutN)
		}
	})

	t.Run("missing binary or timeout falls back cleanly to static agents.Route", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		runner := &recordingRunner{}
		reg, _, root := taskRouterFixture(t, runner)
		reg.deps.Map = devmap.New(filepath.Join(t.TempDir(), "does-not-exist"), root)

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "missing-bin", "prompt": "edit"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke with missing devmap failed: %s", res.Text)
		}
		req := runner.seen[0]
		if req.Tier != agents.TierHeavy || req.Mechanical || req.FanoutN != 1 {
			t.Fatalf("missing binary fallback = {Tier:%s Mechanical:%v FanoutN:%d}, want static {Tier:heavy Mechanical:false FanoutN:1}",
				req.Tier, req.Mechanical, req.FanoutN)
		}

		// Timeout fallback.
		prevTimeout := taskRouterBlastTimeout
		taskRouterBlastTimeout = 50 * time.Millisecond
		t.Cleanup(func() { taskRouterBlastTimeout = prevTimeout })

		slowBin := writeBlastDevMapStub(t, t.TempDir(), lowBlast, 2)
		signals := collectPreDispatchBlast(context.Background(), devmap.New(slowBin, root))
		if signals == nil || !signals.TimedOut {
			t.Fatalf("expected TimedOut=true on slow devmap blast, got %+v", signals)
		}
	})

	t.Run("env unset or 0 bypasses task router and preserves static Route", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "0")
		runner := &recordingRunner{}
		reg, _, root := taskRouterFixture(t, runner)
		bin := writeBlastDevMapStub(t, t.TempDir(), lowBlast, 0)
		reg.deps.Map = devmap.New(bin, root)

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "disabled-router", "prompt": "edit"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke with router disabled failed: %s", res.Text)
		}
		req := runner.seen[0]
		if req.Tier != agents.TierHeavy || req.Mechanical || req.FanoutN != 0 {
			t.Fatalf("disabled router = {Tier:%s Mechanical:%v FanoutN:%d}, want static {Tier:heavy Mechanical:false FanoutN:0}",
				req.Tier, req.Mechanical, req.FanoutN)
		}
	})

	t.Run("enforces role.Ceiling() and excludes TierMain", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		runner := &recordingRunner{}
		reg, roles, root := taskRouterFixture(t, runner)
		if err := roles.Register(agents.Definition{
			Name:             "lite_writer",
			Description:      "write role capped at lite",
			SystemPrompt:     "write carefully",
			EnableWriteTools: true,
			Tier:             agents.TierLite,
		}); err != nil {
			t.Fatalf("register lite_writer: %v", err)
		}
		bin := writeBlastDevMapStub(t, t.TempDir(), highBlast, 0)
		reg.deps.Map = devmap.New(bin, root)

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "lite_writer", "role": "capped", "prompt": "edit"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke lite_writer failed: %s", res.Text)
		}
		req := runner.seen[0]
		if req.Tier != agents.TierLite {
			t.Fatalf("role ceiling violated: got tier %s, want lite", req.Tier)
		}
		if req.Tier == agents.TierMain {
			t.Fatal("child was routed to TierMain")
		}
	})
}
