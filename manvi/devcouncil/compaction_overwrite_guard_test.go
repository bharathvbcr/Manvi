package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// TestCompactedReadFilePreventsOverwrite verifies that when Pass 2 compacts a
// devcouncil_read_file result on step 2 before the model ever sees the full
// file, devcouncil_write_file refuses to overwrite it. Conversely, when the
// read fits without compaction, devcouncil_write_file succeeds.
//
// The PostExecute output cap (agent.Loop's toolResultCapBytes) bounds a result
// in bytes at an assumed few bytes per token, and a read it cuts is refused by
// the overwrite guard on its own (TestTruncatedReadRefusesOverwriteWhileUntruncatedReadAllowsIt).
// So the file Pass 2 has to compact is one the cap lets through whole: about
// as many bytes as the budget left after the prompt and tool schemas, in text
// dense enough in tokens (one per byte) that the read alone breaches it.
func TestCompactedReadFilePreventsOverwrite(t *testing.T) {
	runReadThenWrite := func(t *testing.T, content func(*agent.Loop) string, contextWindow int) (*session.Log, agent.Outcome, string, string) {
		t.Helper()
		f := newFixture(t)
		checkout(t, f)

		target := filepath.Join(f.root, "src", "big.go")
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatal(err)
		}

		readArgs, err := json.Marshal(map[string]string{"path": "src/big.go"})
		if err != nil {
			t.Fatal(err)
		}
		writeArgs, err := json.Marshal(map[string]string{"path": "src/big.go", "content": "package big\n// clobbered\n"})
		if err != nil {
			t.Fatal(err)
		}
		readCall := llm.ToolCallBlock{ID: "call-read", Name: "devcouncil_read_file", Arguments: readArgs}
		writeCall := llm.ToolCallBlock{ID: "call-write", Name: "devcouncil_write_file", Arguments: writeArgs}

		provider := replay.New(replay.Fixture{
			Provider: "replay",
			Capabilities: []llm.Capability{{
				Model: "local-32k", Provider: "replay",
				ContextWindow: contextWindow, MaxOutputTokens: 8192,
				SupportsTools: true, SupportsStreaming: true,
			}},
			Turns: []replay.Turn{
				{
					Chunks:     []llm.Chunk{{Kind: llm.ChunkToolCallStart, ToolCallID: readCall.ID, ToolName: readCall.Name}},
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{readCall}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 20, OutputTokens: 8},
				},
				{
					Chunks:     []llm.Chunk{{Kind: llm.ChunkToolCallStart, ToolCallID: writeCall.ID, ToolName: writeCall.Name}},
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{writeCall}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 20, OutputTokens: 8},
				},
				{
					Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "done"}},
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
				},
			},
		})

		log := session.NewLog()
		loop, err := agent.NewLoop(agent.Config{
			Provider: provider, Model: "local-32k", SystemPrompt: "builder",
			MaxSteps: 8, MaxTokens: 8192,
		}, bus.New(), log, f.pipe)
		if err != nil {
			t.Fatal(err)
		}
		written := content(loop)
		if err := os.WriteFile(target, []byte(written), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := loop.Run(context.Background(), llm.Message{
			Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read then write src/big.go"}},
		})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		onDisk, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		return log, out, string(onDisk), written
	}

	t.Run("compacted step-1 read refuses overwrite", func(t *testing.T) {
		dense := func(loop *agent.Loop) string {
			// What the budget leaves for history once the prompt and tool
			// schemas are counted, and a file 2.5% over it: over the
			// threshold on its own, and under the output cap, which gives a
			// result about 5% more bytes than that at one token per byte.
			draft := loop.Draft(llm.Message{Role: llm.RoleUser})
			room := loop.Budget().Threshold() - agent.CountRequestTokens(draft.System, draft.Tools, nil)
			line := "//" + strings.Repeat("0,", 30) + "0\n" // 64 bytes, 64 tokens
			return "package big\n" + strings.Repeat(line, room*41/40/len(line))
		}
		log, out, onDisk, raw := runReadThenWrite(t, dense, 32768)

		compacted := 0
		var writeResult session.ToolResultData
		foundWrite := false
		for _, ev := range log.Events() {
			switch ev.Type {
			case session.ToolResultCompacted:
				compacted++
			case session.ToolResult:
				var tr session.ToolResultData
				if err := json.Unmarshal(ev.Data, &tr); err == nil && tr.ToolCallID == "call-write" {
					writeResult = tr
					foundWrite = true
				}
				if tr.ToolCallID == "call-read" && strings.Contains(tr.Text, "output truncated") {
					t.Fatal("setup: the output cap cut the read, so the overwrite guard was never left to Pass 2")
				}
			}
		}
		if compacted == 0 {
			t.Fatal("expected Pass 2 to compact the token-dense devcouncil_read_file result")
		}
		if out.ContextOverflowed {
			t.Fatal("Outcome.ContextOverflowed = true, want false")
		}
		if !foundWrite {
			t.Fatal("did not find devcouncil_write_file result in session log")
		}
		if !writeResult.IsError || !strings.Contains(writeResult.Text, "has not been read in full") {
			t.Fatalf("expected overwriteRefusal for compacted read, got IsError=%v text=%q",
				writeResult.IsError, writeResult.Text)
		}
		if onDisk != raw {
			t.Fatal("file on disk was overwritten despite its read being compacted before the model saw it")
		}
	})

	t.Run("uncompacted step-1 read permits overwrite", func(t *testing.T) {
		small := func(*agent.Loop) string { return "package big\nfunc Small() {}\n" }
		log, _, onDisk, _ := runReadThenWrite(t, small, 32768)

		for _, ev := range log.Events() {
			if ev.Type == session.ToolResultCompacted {
				t.Fatal("small file should not have been compacted")
			}
		}
		if onDisk != "package big\n// clobbered\n" {
			t.Fatalf("uncompacted read should have permitted overwrite, onDisk=%q", onDisk)
		}
	})
}
