package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type stubContextProvider struct {
	name   string
	stream func(ctx context.Context, req llm.Request) (llm.Stream, error)
}

func (p *stubContextProvider) Name() string { return p.name }

func (p *stubContextProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:        p.name,
		Model:           model,
		ContextWindow:   32768,
		MaxOutputTokens: 4096,
		SupportsTools:   true,
	}, true
}

func (p *stubContextProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return p.stream(ctx, req)
}

func TestManviInProcessDriverStopReasonAndExitCode(t *testing.T) {
	useTestDCStore(t)

	cases := []struct {
		name           string
		providerName   string
		timeout        time.Duration
		cancelParent   bool
		streamErr      error
		wantStopReason string
		wantExitCode   int
		wantStarved    bool
	}{
		{
			name:           "local provider episode deadline exceeded maps to timeout 124 and starved",
			providerName:   "local",
			timeout:        100 * time.Millisecond,
			wantStopReason: "timeout",
			wantExitCode:   124,
			wantStarved:    true,
		},
		{
			name:           "anthropic provider episode deadline exceeded maps to timeout 124 without starvation",
			providerName:   "anthropic",
			timeout:        100 * time.Millisecond,
			wantStopReason: "timeout",
			wantExitCode:   124,
			wantStarved:    false,
		},
		{
			name:           "parent context canceled maps to canceled 130",
			providerName:   "local",
			timeout:        5 * time.Second,
			cancelParent:   true,
			wantStopReason: "canceled",
			wantExitCode:   130,
			wantStarved:    false,
		},
		{
			name:           "generic loop error remains loop_error 1",
			providerName:   "local",
			timeout:        5 * time.Second,
			streamErr:      errors.New("HTTP 500: upstream failure"),
			wantStopReason: "loop_error",
			wantExitCode:   1,
			wantStarved:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			sandbox := filepath.Join(tmp, "sandbox")
			privTmp := filepath.Join(tmp, "tmp")
			if err := os.MkdirAll(sandbox, 0o750); err != nil {
				t.Fatalf("mkdir sandbox: %v", err)
			}
			if err := os.MkdirAll(privTmp, 0o700); err != nil {
				t.Fatalf("mkdir privTmp: %v", err)
			}
			reg, err := harnessrun.BuildFlagRegistry(nil)
			if err != nil {
				t.Fatalf("BuildFlagRegistry: %v", err)
			}

			parentCtx, cancelParent := context.WithCancel(context.Background())
			defer cancelParent()

			provider := &stubContextProvider{
				name: tc.providerName,
				stream: func(ctx context.Context, _ llm.Request) (llm.Stream, error) {
					if tc.streamErr != nil {
						return nil, tc.streamErr
					}
					if tc.cancelParent {
						cancelParent()
					}
					<-ctx.Done()
					return nil, ctx.Err()
				},
			}

			drv := &ManviInProcessDriver{}
			out, err := drv.RunEpisode(parentCtx, EpisodeRequest{
				Task: Task{
					Meta:        TaskMeta{Name: "smoke"},
					Instruction: "Fix the bug.",
				},
				SandboxDir:       sandbox,
				PrivateTmpDir:    privTmp,
				BenchRoot:        repoBenchRoot(t),
				Provider:         tc.providerName,
				Model:            "test-model",
				MaxSteps:         5,
				Timeout:          tc.timeout,
				AllowUncontained: true,
				Notes:            io.Discard,
				Flags:            reg,
				ProviderOverride: provider,
			})
			if err != nil {
				t.Fatalf("RunEpisode returned error: %v", err)
			}
			if out.Finished {
				t.Errorf("Finished = true, want false")
			}
			if out.StopReason != tc.wantStopReason {
				t.Errorf("StopReason = %q, want %q (exit=%d errs=%v)", out.StopReason, tc.wantStopReason, out.ExitCode, out.Errors)
			}
			if out.ExitCode != tc.wantExitCode {
				t.Errorf("ExitCode = %d, want %d (stop=%q errs=%v)", out.ExitCode, tc.wantExitCode, out.StopReason, out.Errors)
			}
			if out.StarvedServing != tc.wantStarved {
				t.Errorf("StarvedServing = %v, want %v (stop=%q exit=%d steps=%d outTok=%d)",
					out.StarvedServing, tc.wantStarved, out.StopReason, out.ExitCode, out.Steps, out.OutputTokens)
			}
		})
	}
}
