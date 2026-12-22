package anthropic

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// A declared Claude model passes the whole request check, keeps the rules every
// current model has, and is not priced: a host meters it at its own figure.
func TestDeclaredModelPassesTheRequestCheck(t *testing.T) {
	const model = "claude-declared-in-a-test"
	prev := served
	served = &llm.Served{Adapter: Name, Shipped: catalogue} // a declaration lives as long as the process
	t.Cleanup(func() { served = prev })
	req := llm.Request{Model: model, MaxTokens: 100, Effort: EffortLow,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}}}
	if err := ValidateRequest(req, ThinkingDefault); err == nil {
		t.Fatal("an undeclared model is served")
	}
	if err := DeclareModel(llm.Capability{Model: model, ContextWindow: 1000, MaxOutputTokens: 100,
		SupportsStreaming: true, SupportsReasoning: true, EffortLevels: []string{EffortLow}}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRequest(req, ThinkingDefault); err != nil {
		t.Errorf("declared: %v", err)
	}
	if c, ok := Capability(model); !ok || !c.RejectsSampling {
		t.Errorf("capability = %+v %v", c, ok)
	}
	if _, ok := PriceOf(model); ok {
		t.Error("a declared model has a published price")
	}
}
