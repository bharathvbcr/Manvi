package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestSlashCommandRegistryMatchesAdvertisedCommands(t *testing.T) {
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatalf("NewHarnessRegistry: %v", err)
	}
	host := &harnessHost{reg: reg}
	for _, spec := range host.Commands() {
		handler, ok := slashCommands()[spec.Name]
		if !ok || handler == nil {
			t.Errorf("advertised slash command %q is missing from slashCommands registry", spec.Name)
		}
	}

	var out bytes.Buffer
	if _, err := host.runCommand(t.Context(), &tuiSession{id: "S1"}, "S1", "no-such-command", nil, &out); err == nil {
		t.Fatal("runCommand on unknown command succeeded; want error")
	}
}

func TestSlashCommandsHonorPreCancelledContext(t *testing.T) {
	hangingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer hangingServer.Close()

	// Point external tool binaries at non-existent paths and local models at a
	// server that never replies unless the request context is cancelled.
	tmp := t.TempDir()
	t.Chdir(tmp)
	t.Setenv("MANVI_STATE_DIR", filepath.Join(tmp, "state"))
	t.Setenv("MANVI_LLM_LOCAL_BASE_URL", hangingServer.URL+"/v1")

	reg, err := newRegistry("")
	if err != nil {
		t.Fatalf("newRegistry: %v", err)
	}

	var toolTimedOut bool
	pipeline := tools.NewRegistry(bus.New())
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "block_on_ctx",
			Description: "blocks until ctx is cancelled",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(ctx context.Context, _ tools.Call) tools.Result {
			select {
			case <-ctx.Done():
				return tools.Result{Text: ctx.Err().Error(), IsError: true}
			case <-time.After(5 * time.Second):
				toolTimedOut = true
				return tools.Result{Text: "timed out waiting for cancellation", IsError: true}
			}
		},
		ReadOnly: true,
	}); err != nil {
		t.Fatalf("register block_on_ctx: %v", err)
	}

	host := &harnessHost{
		reg:       reg,
		sessions:  map[string]*tuiSession{"S1": {id: "S1", pipeline: pipeline}},
		busyTurns: func(string) []string { return nil },
		sinks:     func(string) ui.Sink { return ui.SinkFunc(func(ui.Event) {}) },
	}
	sess := host.sessions["S1"]

	cases := []struct {
		name         string
		args         []string
		wantCanceled bool
	}{
		{name: "doctor", wantCanceled: false},
		{name: "providers", wantCanceled: false},
		{name: "map", args: []string{"status"}, wantCanceled: true},
		{name: "map", args: []string{"build"}, wantCanceled: true},
		{name: "map", args: []string{"rebuild"}, wantCanceled: true},
		{name: "lease", args: []string{"list"}, wantCanceled: true},
		{name: "leases", wantCanceled: true},
		{name: "tool", args: []string{"block_on_ctx"}, wantCanceled: false}, // callTool returns "tool reported an error" after tool observes ctx.Err()
		{name: "compact", wantCanceled: true},
		{name: "budget", wantCanceled: false},
		{name: "local", wantCanceled: false},
		{name: "flags", wantCanceled: false},
		{name: "agents", wantCanceled: false},
		{name: "tiers", wantCanceled: false},
		{name: "version", wantCanceled: false},
		{name: "logo", wantCanceled: false},
		{name: "quit", wantCanceled: false},
		{name: "exit", wantCanceled: false},
		{name: "help", wantCanceled: false},
		{name: "clear", wantCanceled: false},
		{name: "cls", wantCanceled: false},
	}

	for _, tc := range cases {
		label := tc.name
		if len(tc.args) > 0 {
			label += "_" + tc.args[0]
		}
		t.Run(label, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			start := time.Now()
			var out bytes.Buffer
			_, err := host.runCommand(ctx, sess, "S1", tc.name, tc.args, &out)
			elapsed := time.Since(start)

			if elapsed > 2*time.Second {
				t.Fatalf("/%s took %v with a pre-cancelled context; want prompt exit", label, elapsed)
			}
			if tc.wantCanceled && !errors.Is(err, context.Canceled) {
				t.Fatalf("/%s err = %v; want context.Canceled", label, err)
			}
			if tc.name == "tool" {
				if err == nil {
					t.Fatal("/tool with pre-cancelled ctx succeeded; want error")
				}
				if toolTimedOut {
					t.Fatal("/tool did not propagate cancelled turn ctx to pipeline.Run")
				}
			}
		})
	}

	// Verify /map rebuild with a pre-cancelled context did not delete an existing index dir.
	idxDir := indexDir()
	if err := os.MkdirAll(idxDir, 0o750); err != nil {
		t.Fatalf("mkdir indexDir: %v", err)
	}
	marker := filepath.Join(idxDir, "keep")
	if err := os.WriteFile(marker, []byte("ok"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	var out bytes.Buffer
	if _, err := host.runCommand(cancelledCtx, sess, "S1", "map", []string{"rebuild"}, &out); !errors.Is(err, context.Canceled) {
		t.Fatalf("/map rebuild err = %v; want context.Canceled", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("/map rebuild deleted indexDir despite pre-cancelled ctx: %v", err)
	}
}

func TestToolSlashCommandCancelsMidFlightApproval(t *testing.T) {
	reg, err := newRegistry("")
	if err != nil {
		t.Fatalf("newRegistry: %v", err)
	}

	started := make(chan struct{})
	withdrawn := make(chan struct{})

	pipeline := tools.NewRegistry(bus.New())
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "needs_approval",
			Description: "simulates a tool awaiting approval on ctx",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(ctx context.Context, _ tools.Call) tools.Result {
			close(started)
			<-ctx.Done()
			close(withdrawn)
			return tools.Result{Text: ctx.Err().Error(), IsError: true}
		},
		ReadOnly: true,
	}); err != nil {
		t.Fatalf("register needs_approval: %v", err)
	}

	sink := &capturingSink{}
	host := &harnessHost{
		reg:       reg,
		sessions:  map[string]*tuiSession{"S1": {id: "S1", pipeline: pipeline}},
		busyTurns: func(string) []string { return nil },
		sinks:     func(string) ui.Sink { return sink },
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- host.Command(ctx, "S1", "tool", "needs_approval")
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("tool handler never started")
	}

	cancel()

	select {
	case <-withdrawn:
	case <-time.After(2 * time.Second):
		t.Fatal("tool approval wait was not withdrawn after turn ctx cancellation")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Command returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("harnessHost.Command did not exit promptly after ctx cancellation")
	}
}

func TestProvidersAndDoctorCancelMidFlight(t *testing.T) {
	hit := make(chan struct{}, 2)
	hangingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case hit <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer hangingServer.Close()

	tmp := t.TempDir()
	t.Chdir(tmp)
	t.Setenv("MANVI_STATE_DIR", filepath.Join(tmp, "state"))
	t.Setenv("MANVI_LLM_LOCAL_BASE_URL", hangingServer.URL+"/v1")

	reg, err := newRegistry("")
	if err != nil {
		t.Fatalf("newRegistry: %v", err)
	}

	for _, name := range []string{"providers", "doctor"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			done := make(chan error, 1)
			go func() {
				var out bytes.Buffer
				if name == "providers" {
					done <- showProviders(ctx, &out, reg)
				} else {
					done <- doctor(ctx, &out, reg)
				}
			}()

			// Cancel shortly after starting — well below the 3s/10s timeouts.
			go func() {
				select {
				case <-hit:
				case <-time.After(150 * time.Millisecond):
				}
				cancel()
			}()

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("%s err = %v; want nil (diagnostic report completes promptly on cancel)", name, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not abort promptly after mid-flight ctx cancellation", name)
			}
		})
	}
}
