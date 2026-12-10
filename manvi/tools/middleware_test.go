package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type testCtxKey struct{}

// TestPreExecuteContextPropagatesToHandlerAndPostExecute verifies that a
// PreExecute listener enriching e.Ctx makes that context visible in both the
// tool handler and PostExecute listeners.
func TestPreExecuteContextPropagatesToHandlerAndPostExecute(t *testing.T) {
	var handlerSaw, postSaw string
	r, b := registryWith(t, func(ctx context.Context, c Call) Result {
		handlerSaw, _ = ctx.Value(testCtxKey{}).(string)
		return Result{Text: "ok"}
	})
	if _, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		e.Ctx = context.WithValue(e.Ctx, testCtxKey{}, "carried-by-pre")
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.OnWaterfall(b, func(e PostExecute, next bus.Next[PostExecute]) PostExecute {
		postSaw, _ = e.Ctx.Value(testCtxKey{}).(string)
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	res := r.Run(context.Background(), Call{ID: "1", Name: "probe"})
	if res.IsError {
		t.Fatalf("unexpected error: %+v", res)
	}
	if handlerSaw != "carried-by-pre" {
		t.Fatalf("handler saw %q, want %q", handlerSaw, "carried-by-pre")
	}
	if postSaw != "carried-by-pre" {
		t.Fatalf("PostExecute saw %q, want %q", postSaw, "carried-by-pre")
	}
}

// TestPostExecuteHygieneRunsAfterCustomListeners verifies that the Registry's
// built-in PostExecute hygiene listener runs *after* later-registered custom
// PostExecute listeners, escaping third-party text and scrubbing secrets added
// during PostExecute.
func TestPostExecuteHygieneRunsAfterCustomListeners(t *testing.T) {
	r := NewRegistry(bus.New())
	r.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, "SECRET_TOKEN_42", "[REDACTED]")
	})
	if err := r.Register(Tool{
		Schema:     llm.ToolSchema{Name: "ext", InputSchema: json.RawMessage(`{"type":"object"}`)},
		ThirdParty: true,
		Handler: func(ctx context.Context, c Call) Result {
			return Result{Text: "raw body"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.OnWaterfall(r.Bus(), func(e PostExecute, next bus.Next[PostExecute]) PostExecute {
		e.Result.Text += " \u202eleaked=SECRET_TOKEN_42"
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	res := r.Run(context.Background(), Call{ID: "1", Name: "ext"})
	if strings.Contains(res.Text, "SECRET_TOKEN_42") {
		t.Fatalf("PostExecute secret was not scrubbed: %q", res.Text)
	}
	if !strings.Contains(res.Text, "[REDACTED]") {
		t.Fatalf("expected scrubbed placeholder in %q", res.Text)
	}
	if strings.ContainsRune(res.Text, '\u202e') || !strings.Contains(res.Text, `\u202e`) {
		t.Fatalf("expected ThirdParty bidi character to be escaped in %q", res.Text)
	}
}

// TestRunDeferBackstopSanitizesOnPostExecutePanic verifies that if a custom
// PostExecute listener panics, Registry.Run's defer recovers the panic and
// still applies credential scrubbing before returning.
func TestRunDeferBackstopSanitizesOnPostExecutePanic(t *testing.T) {
	r, b := registryWith(t, func(ctx context.Context, c Call) Result {
		return Result{Text: "ok"}
	})
	r.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, "TOP_SECRET_99", "[REDACTED]")
	})
	if _, err := bus.OnWaterfall(b, func(e PostExecute, next bus.Next[PostExecute]) PostExecute {
		panic("boom TOP_SECRET_99")
	}); err != nil {
		t.Fatal(err)
	}

	res := r.Run(context.Background(), Call{ID: "1", Name: "probe"})
	if !res.IsError {
		t.Fatalf("expected error result on PostExecute panic, got %+v", res)
	}
	if strings.Contains(res.Text, "TOP_SECRET_99") {
		t.Fatalf("panic output leaked secret: %q", res.Text)
	}
	if !strings.Contains(res.Text, "[REDACTED]") {
		t.Fatalf("expected redacted panic text, got %q", res.Text)
	}
}

// TestRoleAndNamespacePrefixLookup verifies Role-based dispatch helpers and
// prefix-based short-name resolution without hardcoded namespace assumptions.
func TestRoleAndNamespacePrefixLookup(t *testing.T) {
	r := NewRegistry(bus.New())
	r.SetNamespacePrefix("acme_")
	if got := r.NamespacePrefix(); got != "acme_" {
		t.Fatalf("NamespacePrefix() = %q, want %q", got, "acme_")
	}

	if err := r.Register(Tool{
		Schema:    llm.ToolSchema{Name: "acme_read", InputSchema: json.RawMessage(`{"type":"object"}`)},
		ReadOnly:  true,
		Batchable: true,
		Handler:   func(ctx context.Context, c Call) Result { return Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(BatchToolNamed("acme_batch", "acme_read")); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(ScriptToolNamed("acme_script", "acme_batch", "acme_read")); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(Tool{
		Schema:   llm.ToolSchema{Name: "acme_activate", InputSchema: json.RawMessage(`{"type":"object"}`)},
		ReadOnly: true,
		Role:     RoleActivate,
		Handler:  func(ctx context.Context, c Call) Result { return Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}

	if !r.HasRole("acme_batch", RoleBatch) || r.HasRole("acme_read", RoleBatch) {
		t.Fatal("HasRole(RoleBatch) mismatch")
	}
	if !r.HasRole("acme_script", RoleScript) || !r.HasRole("acme_activate", RoleActivate) {
		t.Fatal("HasRole(RoleScript/RoleActivate) mismatch")
	}
	if got := r.ToolNameForRole(RoleBatch); got != "acme_batch" {
		t.Fatalf("ToolNameForRole(RoleBatch) = %q, want acme_batch", got)
	}
	if got := r.ToolNameForRole(RoleScript); got != "acme_script" {
		t.Fatalf("ToolNameForRole(RoleScript) = %q, want acme_script", got)
	}
	if got := r.ToolNameForRole(RoleActivate); got != "acme_activate" {
		t.Fatalf("ToolNameForRole(RoleActivate) = %q, want acme_activate", got)
	}
	if got, ok := r.ResolveShortBatchable("read", nil); !ok || got != "acme_read" {
		t.Fatalf("ResolveShortBatchable(read) = (%q, %v), want (acme_read, true)", got, ok)
	}
	if got, ok := r.ResolveShortBatchable("batch", nil); ok || got != "" {
		t.Fatalf("ResolveShortBatchable(batch) = (%q, %v), want (\"\", false)", got, ok)
	}
}

// TestCloneEmptyIsolatesBusAndPreservesConfig verifies that CloneEmpty gives
// the cloned surface its own bus while preserving namespace prefix and
// scrubber configuration.
func TestCloneEmptyIsolatesBusAndPreservesConfig(t *testing.T) {
	parent := NewRegistry(bus.New())
	parent.SetNamespacePrefix("acme_")
	parent.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, "CHILD_SECRET", "[REDACTED]")
	})
	parentFired := false
	if _, err := bus.OnWaterfall(parent.Bus(), func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		parentFired = true
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	child := parent.CloneEmpty()
	if child.Bus() == parent.Bus() {
		t.Fatal("CloneEmpty must allocate an isolated bus")
	}
	if got := child.NamespacePrefix(); got != "acme_" {
		t.Fatalf("child NamespacePrefix = %q, want acme_", got)
	}
	if err := child.Register(Tool{
		Schema:  llm.ToolSchema{Name: "acme_echo", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(ctx context.Context, c Call) Result { return Result{Text: "CHILD_SECRET"} },
	}); err != nil {
		t.Fatal(err)
	}

	res := child.Run(context.Background(), Call{ID: "1", Name: "acme_echo"})
	if parentFired {
		t.Fatal("parent PreExecute listener fired for child registry call")
	}
	if res.Text != "[REDACTED]" {
		t.Fatalf("child did not inherit scrubber: got %q", res.Text)
	}
}
