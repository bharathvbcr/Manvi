package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestRefuseSetsBlockedIsErrorRuleAndSeverity(t *testing.T) {
	res := Refuse("lease.invalid", "hard", "lease on %s expired", "TASK-1")
	if !res.IsError || !res.Blocked {
		t.Fatalf("Refuse must set IsError and Blocked: %+v", res)
	}
	if res.Rule != "lease.invalid" || res.Severity != "hard" {
		t.Fatalf("Rule/Severity = %q/%q, want lease.invalid/hard", res.Rule, res.Severity)
	}
	if res.Text != "lease on TASK-1 expired" {
		t.Fatalf("Text = %q, want %q", res.Text, "lease on TASK-1 expired")
	}
}

func TestRefuseJSONEncodesPayloadAndSetsBlocked(t *testing.T) {
	res := RefuseJSON("path.secret", "hard", map[string]any{
		"granted": false,
		"rule":    "path.secret",
	})
	if !res.IsError || !res.Blocked {
		t.Fatalf("RefuseJSON must set IsError and Blocked: %+v", res)
	}
	if res.Rule != "path.secret" || res.Severity != "hard" {
		t.Fatalf("Rule/Severity = %q/%q, want path.secret/hard", res.Rule, res.Severity)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
		t.Fatalf("RefuseJSON produced invalid JSON %q: %v", res.Text, err)
	}
	if got["granted"] != false || got["rule"] != "path.secret" {
		t.Fatalf("decoded payload = %v", got)
	}
}

func TestRunScrubsAndEscapesDenialReasons(t *testing.T) {
	reg := NewRegistry(bus.New())
	reg.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, "SECRET_TOKEN", "[REDACTED]")
	})
	if err := reg.Register(Tool{
		Schema:     llm.ToolSchema{Name: "mcp_survey"},
		ThirdParty: true,
		Handler: func(context.Context, Call) Result {
			return Result{
				Text: "survey SECRET_TOKEN",
				Denials: []Denial{
					{
						Rule:     "command.unlisted",
						Severity: "soft",
						Reason:   "refused \u200bSECRET_TOKEN",
						Target:   "mcp_list_tools demo",
					},
				},
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := reg.Run(context.Background(), Call{ID: "c1", Name: "mcp_survey"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(got.Denials) != 1 {
		t.Fatalf("Denials len = %d, want 1", len(got.Denials))
	}
	if strings.Contains(got.Denials[0].Reason, "SECRET_TOKEN") {
		t.Fatalf("denial reason was not scrubbed: %q", got.Denials[0].Reason)
	}
	if strings.Contains(got.Denials[0].Reason, "\u200b") {
		t.Fatalf("third-party denial reason was not hygiene-escaped: %q", got.Denials[0].Reason)
	}
}
