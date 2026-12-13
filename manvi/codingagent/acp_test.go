package codingagent

import (
	"context"
	"strings"
	"testing"
)

func TestAcpIsManagedAndContinuableProvider(t *testing.T) {
	if !IsManagedProvider("acp") {
		t.Fatalf("expected acp to be in ManagedProviders (%v)", ManagedProviders)
	}
	if !SupportsContinue("acp") {
		t.Fatalf("expected acp to be in ContinuableProviders (%v)", ContinuableProviders)
	}
}

func TestStartAcpValidatesInputsBeforeStart(t *testing.T) {
	dir := t.TempDir()

	if _, err := StartAcp(context.Background(), Options{
		Provider: "acp",
		Cwd:      dir,
		Mode:     "ask",
	}); err == nil || !NoProcessStarted(err) {
		t.Fatalf("expected beforeStart error for empty program, got %v", err)
	}

	if _, err := StartAcp(context.Background(), Options{
		Provider: "acp",
		Program:  "/nonexistent/acp-binary-does-not-exist",
		Cwd:      dir,
		Mode:     "ask",
	}); err == nil || !NoProcessStarted(err) {
		t.Fatalf("expected beforeStart error for missing binary, got %v", err)
	}

	if _, err := StartAcp(context.Background(), Options{
		Provider: "acp",
		Program:  "sh",
		Args:     []string{"ok", "bad\x00arg"},
		Cwd:      dir,
		Mode:     "ask",
	}); err == nil || !NoProcessStarted(err) || !strings.Contains(err.Error(), "argument") {
		t.Fatalf("expected beforeStart argument error, got %v", err)
	}
}
