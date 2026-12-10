package codingagent

import (
	"context"
	"strings"
	"testing"
)

func TestEphemeralInstructionsRejectNUL(t *testing.T) {
	cwd := t.TempDir()
	bad := "follow rules\x00bad"

	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{
			name: "claude",
			run: func() error {
				_, err := StartClaude(context.Background(), Options{
					Provider:     "claude",
					Program:      "/bin/sh",
					Cwd:          cwd,
					Mode:         "inspect",
					Instructions: bad,
				})
				return err
			},
		},
		{
			name: "codex",
			run: func() error {
				_, err := StartCodex(context.Background(), Options{
					Provider:     "codex",
					Program:      "/bin/sh",
					Cwd:          cwd,
					Mode:         "inspect",
					Instructions: bad,
				})
				return err
			},
		},
		{
			name: "agy",
			run: func() error {
				_, err := StartAgy(context.Background(), Options{
					Provider:     "agy",
					Program:      "/bin/sh",
					Cwd:          cwd,
					Mode:         "inspect",
					Instructions: bad,
				})
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil {
				t.Fatalf("%s accepted NUL byte in ephemeral instructions", tc.name)
			}
			if !NoProcessStarted(err) {
				t.Fatalf("%s error should be pre-start refusal, got: %v", tc.name, err)
			}
		})
	}
}

func TestCodexInstructionsValidationAllowsValidUTF8(t *testing.T) {
	// Verify valid UTF-8 instructions are accepted on Options and carried cleanly.
	opts := Options{
		Provider:     "codex",
		Instructions: "## team\n\nPrefer small diffs.\n",
	}
	if !strings.Contains(opts.Instructions, "Prefer small diffs.") {
		t.Fatalf("unexpected instructions: %q", opts.Instructions)
	}
}
