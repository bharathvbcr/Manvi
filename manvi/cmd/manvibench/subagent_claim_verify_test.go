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

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type benchConcurrentProvider struct {
	name    string
	model   string
	handler func(req llm.Request) llm.Response
}

func (p *benchConcurrentProvider) Name() string { return p.name }

func (p *benchConcurrentProvider) Capability(model string) (llm.Capability, bool) {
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

func (p *benchConcurrentProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	return &benchConcurrentStream{resp: p.handler(req)}, nil
}

type benchConcurrentStream struct{ resp llm.Response }

func (s *benchConcurrentStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *benchConcurrentStream) Close() error                    { return nil }
func (s *benchConcurrentStream) Response() (llm.Response, error) { return s.resp, nil }

func TestBenchSubAgentClaimVerificationIsolatesParentAndConcurrentChildren(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"parent.go", "child_a.go", "child_b.go"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("package bench\n"), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	b := bus.New()
	parentReg := tools.NewRegistry(b)
	parentCV, err := parentReg.EnableClaimVerify(root)
	if err != nil || parentCV == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", parentCV, err)
	}

	var parentSinkReports []tools.ClaimVerifyReport
	var sinkMu sync.Mutex
	parentCV.SetTelemetrySink(func(rep tools.ClaimVerifyReport) {
		sinkMu.Lock()
		defer sinkMu.Unlock()
		parentSinkReports = append(parentSinkReports, rep)
	})

	if err := parentReg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		ReadOnly: true,
		Handler: func(_ context.Context, _ tools.Call) tools.Result {
			return tools.Result{Text: "package bench\n"}
		},
	}); err != nil {
		t.Fatalf("register devcouncil_read_file: %v", err)
	}

	// Record a parent tool call before spawning concurrent benchmark sub-agents.
	_ = parentReg.Run(context.Background(), tools.Call{
		ID:        "parent-read",
		Name:      "devcouncil_read_file",
		Arguments: json.RawMessage(`{"path":"parent.go"}`),
	})

	p := &benchConcurrentProvider{
		name:  "replay",
		model: "m",
		handler: func(req llm.Request) llm.Response {
			prompt := ""
			if len(req.Messages) > 0 {
				prompt = req.Messages[0].Text()
			}
			target := "child_a.go"
			callID := llm.CallID("child-a-call")
			if strings.Contains(prompt, "child_b.go") {
				target = "child_b.go"
				callID = llm.CallID("child-b-call")
			}
			if len(req.Messages) == 1 {
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.ToolCallBlock{
							ID:        callID,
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
	if err := models.Register(p); err != nil {
		t.Fatalf("register provider: %v", err)
	}

	runner := newMeteredSubAgentRunner(&SubAgentMeter{}, nil)
	runner.attach(benchSubAgentConfig{
		provider:     p,
		models:       models,
		model:        "m",
		systemPrompt: "bench child",
		repoPath:     root,
		tools:        parentReg,
	})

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
			_, errs[idx] = runner.RunSubAgent(context.Background(), r)
		}(i, req)
	}
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("child %d failed: %v", i, e)
		}
	}

	// Parent receipts and probes must be preserved untouched, and parent telemetry
	// sink must still belong to the parent verifier.
	if recs := parentCV.Receipts(); len(recs) != 1 || recs[0].TargetPath != "parent.go" {
		t.Fatalf("parent receipts after concurrent children = %+v; want 1 receipt for parent.go", recs)
	}
	if probes := parentCV.Probes(); len(probes) != 1 || probes[0].Path != "parent.go" {
		t.Fatalf("parent probes after concurrent children = %+v; want 1 probe for parent.go", probes)
	}

	rep := parentCV.VerifyProse("I called `devcouncil_read_file` on `parent.go` once with no errors.")
	if rep.Flagged {
		t.Errorf("parent VerifyProse unexpectedly flagged: %+v", rep.Violations)
	}
	sinkMu.Lock()
	gotReports := len(parentSinkReports)
	sinkMu.Unlock()
	if gotReports != 1 {
		t.Fatalf("parent telemetry sink received %d report(s); want 1", gotReports)
	}
}
