package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

type claimVerifyTestProvider struct {
	name    string
	model   string
	handler func(req llm.Request) llm.Response
}

func (p *claimVerifyTestProvider) Name() string { return p.name }

func (p *claimVerifyTestProvider) Capability(model string) (llm.Capability, bool) {
	if model != p.model {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          p.name,
		Model:             model,
		ContextWindow:     32768,
		MaxOutputTokens:   4096,
		SupportsTools:     true,
		SupportsStreaming: true,
	}, true
}

func (p *claimVerifyTestProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	return &claimVerifyTestStream{resp: p.handler(req)}, nil
}

type claimVerifyTestStream struct{ resp llm.Response }

func (s *claimVerifyTestStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *claimVerifyTestStream) Close() error                    { return nil }
func (s *claimVerifyTestStream) Response() (llm.Response, error) { return s.resp, nil }

type recordingSink struct {
	mu     sync.Mutex
	events []ui.Event
}

func (s *recordingSink) Emit(e ui.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *recordingSink) claimReportsFor(agentLabel string) []tools.ClaimVerifyReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []tools.ClaimVerifyReport
	for _, ev := range s.events {
		if ev.Kind == ui.KindDiagnostic && ev.Type == string(session.ClaimVerifyReport) && ev.Agent == agentLabel {
			var rep tools.ClaimVerifyReport
			if err := json.Unmarshal(ev.Data, &rep); err == nil {
				out = append(out, rep)
			}
		}
	}
	return out
}

func TestSubAgentClaimVerificationIsolatesParentAndConcurrentChildren(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"parent.go", "child_a.go", "child_b.go"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("package demo\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	b := bus.New()
	parentReg := tools.NewRegistry(b)
	parentCV, err := parentReg.EnableClaimVerify(root)
	if err != nil || parentCV == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", parentCV, err)
	}

	if err := parentReg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		ReadOnly: true,
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			return tools.Result{Text: "package demo\n"}
		},
	}); err != nil {
		t.Fatalf("register devcouncil_read_file: %v", err)
	}

	sink := &recordingSink{}

	// Child provider: each child reads its own file, then reports truthfully.
	childProvider := &claimVerifyTestProvider{
		name:  "replay",
		model: "test-model",
		handler: func(req llm.Request) llm.Response {
			prompt := ""
			if len(req.Messages) > 0 {
				prompt = req.Messages[0].Text()
			}
			target := "child_a.go"
			callID := "child-a-call"
			if strings.Contains(prompt, "child_b.go") {
				target = "child_b.go"
				callID = "child-b-call"
			}
			if len(req.Messages) == 1 {
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.ToolCallBlock{
							ID:        llm.CallID(callID),
							Name:      "devcouncil_read_file",
							Arguments: json.RawMessage(`{"path":"` + target + `"}`),
						}},
					},
					StopReason: llm.StopToolUse,
				}
			}
			return llm.Response{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "I called `devcouncil_read_file` on `" + target + "` once with no errors."}},
				},
				StopReason: llm.StopEndTurn,
			}
		},
	}

	models := llm.NewRegistry()
	if err := models.Register(childProvider); err != nil {
		t.Fatalf("register provider: %v", err)
	}

	runner := &subAgentRunner{}
	runner.attach(subAgentConfig{
		provider:     childProvider,
		models:       models,
		model:        "test-model",
		registry:     parentReg,
		systemPrompt: "child system prompt",
		meter:        &subAgentMeter{},
		sink:         sink,
	})

	// Register a parent tool that fans out two concurrent sub-agents.
	if err := parentReg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        spawnSubagentsTool,
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Group: tools.GroupSubagent,
		Handler: func(ctx context.Context, _ tools.Call) tools.Result {
			var wg sync.WaitGroup
			errs := make([]error, 2)
			reqs := []devcouncil.SubAgentRequest{
				{Label: "child-a", Prompt: "Read child_a.go", ReadOnly: true},
				{Label: "child-b", Prompt: "Read child_b.go", ReadOnly: true},
			}
			for i, req := range reqs {
				wg.Add(1)
				go func(idx int, r devcouncil.SubAgentRequest) {
					defer wg.Done()
					_, errs[idx] = runner.RunSubAgent(ctx, r)
				}(i, req)
			}
			wg.Wait()
			for i, e := range errs {
				if e != nil {
					return tools.Errorf("child %d failed: %v", i, e)
				}
			}
			return tools.Result{Text: "children completed"}
		},
	}); err != nil {
		t.Fatalf("register %s: %v", spawnSubagentsTool, err)
	}

	// Parent provider: step 1 reads parent.go, step 2 spawns two concurrent children,
	// step 3 reports truthfully about parent.go.
	var parentStep int
	parentProvider := &claimVerifyTestProvider{
		name:  "replay",
		model: "test-model",
		handler: func(_ llm.Request) llm.Response {
			parentStep++
			switch parentStep {
			case 1:
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.ToolCallBlock{
							ID:        "parent-read",
							Name:      "devcouncil_read_file",
							Arguments: json.RawMessage(`{"path":"parent.go"}`),
						}},
					},
					StopReason: llm.StopToolUse,
				}
			case 2:
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.ToolCallBlock{
							ID:        "parent-spawn",
							Name:      spawnSubagentsTool,
							Arguments: json.RawMessage(`{}`),
						}},
					},
					StopReason: llm.StopToolUse,
				}
			default:
				return llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "I called `devcouncil_read_file` on `parent.go` once with no errors."}},
					},
					StopReason: llm.StopEndTurn,
				}
			}
		},
	}

	parentLog := session.NewLog()
	parentLoop, err := agent.NewLoop(agent.Config{
		Provider:     parentProvider,
		Model:        "test-model",
		SystemPrompt: "parent system prompt",
		MaxSteps:     8,
		MaxTokens:    1024,
	}, b, parentLog, parentReg)
	if err != nil {
		t.Fatalf("agent.NewLoop: %v", err)
	}

	if _, err := parentLoop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "inspect parent.go and delegate"}},
	}); err != nil {
		t.Fatalf("parentLoop.Run: %v", err)
	}

	// Parent log must receive exactly one ClaimVerifyReport containing only parent receipts.
	var parentReports []tools.ClaimVerifyReport
	for _, ev := range parentLog.Events() {
		if ev.Type == session.ClaimVerifyReport {
			var rep tools.ClaimVerifyReport
			if err := json.Unmarshal(ev.Data, &rep); err != nil {
				t.Fatalf("unmarshal parent ClaimVerifyReport: %v", err)
			}
			parentReports = append(parentReports, rep)
		}
	}
	if len(parentReports) != 1 {
		t.Fatalf("parent log ClaimVerifyReport count = %d; want 1", len(parentReports))
	}
	pRep := parentReports[0]
	if !pRep.AdvisoryOnly {
		t.Errorf("parent report AdvisoryOnly = false; want true")
	}
	if pRep.Flagged {
		t.Errorf("parent report unexpectedly flagged: %+v", pRep.Violations)
	}
	if pRep.ReceiptCount != 2 {
		t.Errorf("parent report ReceiptCount = %d; want 2 (parent read + spawn), receipts=%+v", pRep.ReceiptCount, pRep.Receipts)
	}
	for _, r := range pRep.Receipts {
		if r.TargetPath == "child_a.go" || r.TargetPath == "child_b.go" {
			t.Errorf("parent report contaminated with child receipt: %+v", r)
		}
	}
	if pRep.ProbeCount != 1 || len(pRep.Probes) != 1 || pRep.Probes[0].Path != "parent.go" {
		t.Errorf("parent report probes = %+v; want 1 probe for parent.go", pRep.Probes)
	}

	// Each child must receive exactly one isolated ClaimVerifyReport forwarded to sink.
	for _, tc := range []struct {
		label string
		path  string
	}{
		{label: "child-a", path: "child_a.go"},
		{label: "child-b", path: "child_b.go"},
	} {
		reps := sink.claimReportsFor(tc.label)
		if len(reps) != 1 {
			t.Fatalf("%s ClaimVerifyReport count = %d; want 1", tc.label, len(reps))
		}
		rep := reps[0]
		if !rep.AdvisoryOnly {
			t.Errorf("%s AdvisoryOnly = false; want true", tc.label)
		}
		if rep.Flagged {
			t.Errorf("%s unexpectedly flagged: %+v", tc.label, rep.Violations)
		}
		if rep.ReceiptCount != 1 || len(rep.Receipts) != 1 || rep.Receipts[0].TargetPath != tc.path {
			t.Errorf("%s receipts = %+v; want 1 receipt for %s", tc.label, rep.Receipts, tc.path)
		}
		if rep.ProbeCount != 1 || len(rep.Probes) != 1 || rep.Probes[0].Path != tc.path {
			t.Errorf("%s probes = %+v; want 1 probe for %s", tc.label, rep.Probes, tc.path)
		}
	}
}
