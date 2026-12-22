package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

const compactSummaryText = "GOAL: port the parser. DONE: lexer.go. NEXT: fix the failing test."

// compactReplay is a model that answers a long first turn, then the summary
// request, then one more turn.
func compactReplay() *replay.Provider {
	say := func(text string, in, out int) replay.Turn {
		return replay.Turn{
			Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: text}},
			Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: in, OutputTokens: out},
		}
	}
	return replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "m", ContextWindow: 200000,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{
			say(strings.Repeat("a long answer about the parser. ", 400), 100, 10),
			say(compactSummaryText, 300, 30),
			say("continuing", 50, 5),
		},
	})
}

// TestCompactSummarizesTheConversation drives /compact the way the terminal
// does and reads what the next turn sends: the summary in place of the
// transcript, not the transcript.
func TestCompactSummarizesTheConversation(t *testing.T) {
	p := compactReplay()
	h := tuiTurnHostWithProvider(t, p, "m", nil)
	sink := &capturingSink{}
	h.sinks = func(string) ui.Sink { return sink }
	if err := h.Submit(t.Context(), "S1", "port the parser"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if err := h.Command(t.Context(), "S1", "compact", ""); err != nil {
		t.Fatalf("Command: %v", err)
	}
	if text := transcript(sink); !strings.Contains(text, compactSummaryText) || !strings.Contains(text, "tokens") {
		t.Fatalf("/compact did not report the summary and what it saved:\n%s", text)
	}
	usage := 0
	for _, e := range sink.events {
		if e.Kind == ui.KindError {
			t.Fatalf("/compact failed: %s", e.Text)
		}
		if e.Kind == ui.KindUsage && e.InputTokens == 300 && e.OutputTokens == 30 {
			usage++
		}
	}
	if usage != 1 {
		t.Errorf("the summary request's usage was reported %d time(s), want 1", usage)
	}

	if err := h.Submit(t.Context(), "S1", "go on"); err != nil {
		t.Fatalf("Submit after /compact: %v", err)
	}
	reqs := p.Requests()
	if len(reqs) != 3 {
		t.Fatalf("the model was asked %d time(s), want 3", len(reqs))
	}
	var sent strings.Builder
	for _, m := range reqs[2].Messages {
		sent.WriteString(m.Text() + "\n")
	}
	if !strings.Contains(sent.String(), compactSummaryText) || !strings.Contains(sent.String(), "go on") {
		t.Fatalf("the turn after /compact sent %q, want the summary and the new prompt", sent.String())
	}
	if strings.Contains(sent.String(), "a long answer about the parser") {
		t.Fatal("the turn after /compact still sent the transcript the summary replaced")
	}

	// Durable: what the store holds resumes from the summary too.
	h.Flush()
	loaded, _, err := h.sessionStore().Load(h.sessions["S1"].storeID)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	msgs, err := loaded.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) == 0 || !strings.Contains(msgs[0].Text(), compactSummaryText) {
		t.Fatalf("the resumed session does not open with the summary: %+v", msgs)
	}
}

// TestCompactWithNothingToSummarizeAsksNoModel: an empty session is answered
// without a provider, so it works before any credential is configured.
func TestCompactWithNothingToSummarizeAsksNoModel(t *testing.T) {
	h, sink := commandHost(t)
	h.sessions["S1"].log = session.NewLog()
	if err := h.Command(t.Context(), "S1", "compact", ""); err != nil {
		t.Fatal(err)
	}
	if text := transcript(sink); !strings.Contains(text, "nothing to compact") {
		t.Fatalf("transcript = %q, want it to say there is nothing to compact", text)
	}
}

// TestCompactRefusesArgumentsWithoutNamingAMissingCLICommand: there is no
// 'manvi compact' to send anyone to for help.
func TestCompactRefusesArgumentsWithoutNamingAMissingCLICommand(t *testing.T) {
	h, sink := commandHost(t)
	if err := h.Command(t.Context(), "S1", "compact", "on"); err != nil {
		t.Fatal(err)
	}
	if text := transcript(sink); !strings.Contains(text, "/compact takes no arguments") || strings.Contains(text, "manvi compact") {
		t.Fatalf("transcript = %q", text)
	}
}

// TestAFullWindowIsSummarizedWithoutBeingAsked drives two prompts through the
// host with a reply between them that nearly fills the window, with the setting
// at its default and turned off.
func TestAFullWindowIsSummarizedWithoutBeingAsked(t *testing.T) {
	for _, tc := range []struct {
		setting string
		asked   int
	}{{"", 3}, {"false", 2}} {
		t.Run("auto_compact="+tc.setting, func(t *testing.T) {
			say := func(text string) replay.Turn {
				return replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}},
					StopReason: llm.StopEndTurn, Usage: llm.Usage{OutputTokens: 5},
				}
			}
			p := replay.New(replay.Fixture{
				Provider: "replay",
				Capabilities: []llm.Capability{{
					Provider: "replay", Model: "m", ContextWindow: 65536, MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
				}},
				Turns: []replay.Turn{say(strings.Repeat("a long answer about the parser. ", 7000)), say(compactSummaryText), say("continuing")},
			})
			h := tuiTurnHostWithProvider(t, p, "m", nil)
			if tc.setting != "" {
				if err := h.reg.Set(flags.Human, autoCompactKey, tc.setting); err != nil {
					t.Fatal(err)
				}
			}
			sink := &capturingSink{}
			h.sinks = func(string) ui.Sink { return sink }
			for _, prompt := range []string{"port the parser", "go on"} {
				if err := h.Submit(t.Context(), "S1", prompt); err != nil {
					t.Fatalf("Submit %q: %v", prompt, err)
				}
			}
			if got := len(p.Requests()); got != tc.asked {
				t.Fatalf("the model was asked %d time(s), want %d", got, tc.asked)
			}
			if tc.asked == 3 {
				last := p.Requests()[2]
				if text := last.Messages[0].Text(); !strings.Contains(text, compactSummaryText) || !strings.Contains(text, "go on") || strings.Contains(text, "a long answer") {
					t.Errorf("the turn went on with %.300q", text)
				}
			}
		})
	}
}

func TestTheRepositoryCannotSetAutoCompact(t *testing.T) {
	matched := false
	for _, rule := range operatorScopeRules {
		if rule.matches(autoCompactKey) {
			matched = true
			if err := rule.refusal("config.yaml", []string{autoCompactKey}); !strings.Contains(err.Error(), "summary") {
				t.Errorf("refusal = %v", err)
			}
			break
		}
	}
	if !matched {
		t.Error("harness.auto_compact is documented as operator scope and no rule holds it there")
	}
}

// TestEveryManviSettingLoadsFromItsEnvironmentVariable: the registry reads the
// environment before Manvi defines its own settings, and refused the variable of
// one it had not been told about. MANVI_HARNESS_AUTO_COMPACT=false, the
// documented way to turn this off, stopped the program at startup.
func TestEveryManviSettingLoadsFromItsEnvironmentVariable(t *testing.T) {
	for _, def := range harnessFlagDefs() {
		t.Run(def.Key, func(t *testing.T) {
			t.Setenv(flags.EnvKey(def.Key), def.Default)
			if _, err := newRegistry(""); err != nil {
				t.Errorf("newRegistry: %v", err)
			}
		})
	}
	t.Setenv("MANVI_HARNESS_AUTO_COMPACT", "false")
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if autoCompact(reg) {
		t.Error("MANVI_HARNESS_AUTO_COMPACT=false left automatic compaction on")
	}
	bench, err := harnessrun.BuildFlagRegistry(nil)
	if err != nil {
		t.Fatalf("the shared registry builder refused it: %v", err)
	}
	if autoCompact(bench) {
		t.Error("the shared registry builder ignored it")
	}
}
