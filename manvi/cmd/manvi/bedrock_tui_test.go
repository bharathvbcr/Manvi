package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
)

func TestParseTUIArgs(t *testing.T) {
	opts, err := parseTUIArgs([]string{"--prompt", "fix tests", "--resume", "abc123"})
	if err != nil {
		t.Fatalf("parseTUIArgs returned error: %v", err)
	}
	if opts.prompt != "fix tests" {
		t.Fatalf("expected prompt %q, got %q", "fix tests", opts.prompt)
	}
	if opts.resume != "abc123" {
		t.Fatalf("expected resume %q, got %q", "abc123", opts.resume)
	}

	optsShort, err := parseTUIArgs([]string{"-p=hello world", "--resume=def456"})
	if err != nil {
		t.Fatalf("parseTUIArgs short/equals returned error: %v", err)
	}
	if optsShort.prompt != "hello world" || optsShort.resume != "def456" {
		t.Fatalf("unexpected short/equals parse: %+v", optsShort)
	}

	if _, err := parseTUIArgs([]string{"--resume"}); err == nil {
		t.Fatal("expected error for missing --resume value")
	}
	if _, err := parseTUIArgs([]string{"--prompt"}); err == nil {
		t.Fatal("expected error for missing --prompt value")
	}
	if _, err := parseTUIArgs([]string{"--unknown"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
}

func TestIsTUIFlag(t *testing.T) {
	for _, flag := range []string{"--prompt", "-p", "--resume", "--prompt=hi", "-p=hi", "--resume=abc"} {
		if !isTUIFlag(flag) {
			t.Errorf("expected isTUIFlag(%q) to be true", flag)
		}
	}
	for _, nonFlag := range []string{"tui", "run", "use", "--help", "--version"} {
		if isTUIFlag(nonFlag) {
			t.Errorf("expected isTUIFlag(%q) to be false", nonFlag)
		}
	}
}

func TestUseBedrockWritesConfigAndReportsJSON(t *testing.T) {
	h := newUseHarness(t)

	out, err := h.run(t,
		"bedrock",
		"--region", "us-west-2",
		"--model", "us.anthropic.claude-sonnet-4-6-v1",
		"--json",
	)
	if err != nil {
		t.Fatalf("runUse bedrock failed: %v", err)
	}

	var status useStatus
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatalf("unmarshal useStatus JSON: %v\nraw: %s", err, out)
	}
	if status.Mode != modeBedrock {
		t.Fatalf("expected mode %q, got %q", modeBedrock, status.Mode)
	}
	if status.Provider != bedrock.Name {
		t.Fatalf("expected provider %q, got %q", bedrock.Name, status.Provider)
	}
	if status.Bedrock == nil {
		t.Fatalf("expected Bedrock status block in JSON, got nil")
	}
	if status.Bedrock.Region != "us-west-2" {
		t.Fatalf("expected region us-west-2, got %q", status.Bedrock.Region)
	}
	if status.Bedrock.Model != "us.anthropic.claude-sonnet-4-6-v1" {
		t.Fatalf("expected model us.anthropic.claude-sonnet-4-6-v1, got %q", status.Bedrock.Model)
	}
	if status.Model != "us.anthropic.claude-sonnet-4-6-v1" {
		t.Fatalf("expected active model us.anthropic.claude-sonnet-4-6-v1, got %q", status.Model)
	}

	// Verify --region is rejected for non-bedrock modes.
	if _, err := h.run(t, "cloud", "--region", "us-west-2"); err == nil || !strings.Contains(err.Error(), "--region") {
		t.Fatalf("expected --region error for cloud mode, got: %v", err)
	}
}
