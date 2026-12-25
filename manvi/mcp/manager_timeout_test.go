package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const timeoutStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"time"
)

func main() {
	mode := "stall"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var q map[string]any
		if json.Unmarshal([]byte(line), &q) != nil {
			continue
		}
		id := q["id"]
		if id == nil {
			continue
		}
		method, _ := q["method"].(string)
		if method == "initialize" {
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": "2025-03-26"},
			})
			fmt.Fprintln(os.Stdout, string(payload))
			continue
		}

		switch mode {
		case "stall":
			// Deliberately never respond to simulate a wedged server.
			continue
		case "slow-paginate":
			if method == "tools/list" {
				time.Sleep(80 * time.Millisecond)
				page := 0
				if params, ok := q["params"].(map[string]any); ok {
					if cur, ok := params["cursor"].(string); ok && cur != "" {
						page, _ = strconv.Atoi(cur)
					}
				}
				res := map[string]any{
					"tools": []any{
						map[string]any{
							"name":        fmt.Sprintf("tool_%d", page),
							"inputSchema": map[string]any{"type": "object"},
						},
					},
				}
				if page < 20 {
					res["nextCursor"] = strconv.Itoa(page + 1)
				}
				payload, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result":  res,
				})
				fmt.Fprintln(os.Stdout, string(payload))
			}
		case "delayed":
			time.Sleep(3 * time.Second)
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "completed"}},
				},
			})
			fmt.Fprintln(os.Stdout, string(payload))
		}
	}
}
`

var (
	timeoutStubOnce sync.Once
	timeoutStubPath string
	timeoutStubErr  error
)

func buildTimeoutStub(t *testing.T) string {
	t.Helper()
	timeoutStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mcp-timeout-stub")
		if err != nil {
			timeoutStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(timeoutStubSource), 0o600); err != nil {
			timeoutStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("timeout-stub"))
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			timeoutStubErr = fmt.Errorf("building timeout stub: %w\n%s", err, out)
			return
		}
		timeoutStubPath = bin
	})
	if timeoutStubErr != nil {
		t.Fatal(timeoutStubErr)
	}
	return timeoutStubPath
}

func TestManagerServerTimeoutResolution(t *testing.T) {
	m := NewManager(t.TempDir())
	if err := m.RegisterServer(ServerConfig{
		Name:           "dur",
		Command:        "cat",
		Timeout:        250 * time.Millisecond,
		TimeoutSeconds: 9,
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterServer(ServerConfig{
		Name:           "secs",
		Command:        "cat",
		TimeoutSeconds: 7,
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterServer(ServerConfig{
		Name:    "default",
		Command: "cat",
	}); err != nil {
		t.Fatal(err)
	}

	if got := m.serverTimeout("dur"); got != 250*time.Millisecond {
		t.Errorf("serverTimeout(dur) = %s, want 250ms", got)
	}
	if got := m.serverTimeout("secs"); got != 7*time.Second {
		t.Errorf("serverTimeout(secs) = %s, want 7s", got)
	}
	if got := m.serverTimeout("default"); got != defaultCallTimeout {
		t.Errorf("serverTimeout(default) = %s, want %s", got, defaultCallTimeout)
	}
	if got := m.serverTimeout("missing"); got != defaultCallTimeout {
		t.Errorf("serverTimeout(missing) = %s, want %s", got, defaultCallTimeout)
	}
}

func TestManagerOperationsEnforceTimeoutUnderLongTurnContext(t *testing.T) {
	stub := buildTimeoutStub(t)

	cases := []struct {
		name string
		run  func(ctx context.Context, m *Manager) error
	}{
		{
			name: "CallTool",
			run: func(ctx context.Context, m *Manager) error {
				_, err := m.CallTool(ctx, "stalled", "ping", map[string]any{})
				return err
			},
		},
		{
			name: "ReadResource",
			run: func(ctx context.Context, m *Manager) error {
				_, err := m.ReadResource(ctx, "stalled", "file:///a.txt")
				return err
			},
		},
		{
			name: "ListTools",
			run: func(ctx context.Context, m *Manager) error {
				_, err := m.ListTools(ctx, "stalled")
				return err
			},
		},
		{
			name: "ListResources",
			run: func(ctx context.Context, m *Manager) error {
				_, err := m.ListResources(ctx, "stalled")
				return err
			},
		},
		{
			name: "Survey.ListTools",
			run: func(ctx context.Context, m *Manager) error {
				survey := m.BeginSurvey()
				res, err := survey.ListTools(ctx, []string{"stalled"}, map[string]bool{"stalled": true})
				if err != nil {
					return err
				}
				if len(res) != 1 || res[0].Error == "" {
					return fmt.Errorf("expected error for stalled server, got %+v", res)
				}
				return errors.New(res[0].Error)
			},
		},
		{
			name: "Survey.ListServerTools",
			run: func(ctx context.Context, m *Manager) error {
				survey := m.BeginSurvey()
				_, err := survey.ListServerTools(ctx, "stalled", true)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := NewManager(t.TempDir())
			if err := m.RegisterServer(ServerConfig{
				Name:           "stalled",
				Command:        stub,
				Args:           []string{"stall"},
				TimeoutSeconds: 1,
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(m.CloseAll)

			// Simulate a 30-minute headless turn deadline.
			turnCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()

			start := time.Now()
			err := tc.run(turnCtx, m)
			elapsed := time.Since(start)

			if err == nil {
				t.Fatalf("%s unexpectedly succeeded against a stalled server", tc.name)
			}
			if turnCtx.Err() != nil {
				t.Fatalf("parent turn context expired unexpectedly: %v", turnCtx.Err())
			}
			if elapsed > 5*time.Second {
				t.Errorf("%s took %s, expected failure near 1s TimeoutSeconds", tc.name, elapsed)
			}
			if !strings.Contains(err.Error(), "timed out after 1s") {
				t.Errorf("%s error %q does not report server timeout duration 1s", tc.name, err.Error())
			}
			if tc.name != "Survey.ListTools" && !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s error %v does not wrap context.DeadlineExceeded", tc.name, err)
			}
		})
	}
}

func TestManagerPaginatedListToolsBoundedBySingleBudget(t *testing.T) {
	stub := buildTimeoutStub(t)
	m := NewManager(t.TempDir())
	if err := m.RegisterServer(ServerConfig{
		Name:    "paged",
		Command: stub,
		Args:    []string{"slow-paginate"},
		Timeout: 250 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.CloseAll)

	turnCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	start := time.Now()
	_, err := m.ListTools(turnCtx, "paged")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("slow paginated ListTools unexpectedly succeeded")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected context.DeadlineExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), "timed out after 250ms") {
		t.Errorf("expected server timeout annotation in error, got %q", err.Error())
	}
	// 20 pages * 80ms = 1.6s; a single 250ms budget must cut it off well before that.
	if elapsed > 1200*time.Millisecond {
		t.Errorf("paginated ListTools took %s, expected single 250ms budget across pages", elapsed)
	}
}

func TestManagerShorterParentDeadlineCancelsBeforeServerTimeout(t *testing.T) {
	stub := buildTimeoutStub(t)
	m := NewManager(t.TempDir())
	if err := m.RegisterServer(ServerConfig{
		Name:    "stalled",
		Command: stub,
		Args:    []string{"stall"},
		Timeout: 5 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.CloseAll)

	// Connect first so cold startup does not eat the short parent deadline.
	if _, err := m.Client(context.Background(), "stalled"); err != nil {
		t.Fatal(err)
	}

	parentCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := m.CallTool(parentCtx, "stalled", "ping", map[string]any{})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("CallTool unexpectedly succeeded under expired parent deadline")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 1500*time.Millisecond {
		t.Errorf("CallTool took %s, expected cancellation near 100ms parent deadline", elapsed)
	}
	if strings.Contains(err.Error(), "timed out after 5s") {
		t.Errorf("parent deadline expiry was mislabelled as server timeout: %q", err.Error())
	}
}

// TestLongerCallerDeadlineIsCappedByServerTimeout pins the per-call ceiling:
// a caller deadline longer than the server's Timeout never extends a call. A
// direct Client.CallTool is cut off at the ceiling, and Manager.CallTool (the
// path PR #134 budgets) does the same and says the server timed out rather than
// blaming the caller's context.
func TestLongerCallerDeadlineIsCappedByServerTimeout(t *testing.T) {
	stub := buildTimeoutStub(t)
	cfg := ServerConfig{
		Name:    "delayed",
		Command: stub,
		Args:    []string{"delayed"},
		// Starting the server is held to it too, so it must outlast a slow start.
		Timeout: time.Second,
	}

	// The server takes 3s (> 1s cfg.Timeout); the caller allows 10s.
	t.Run("direct client", func(t *testing.T) {
		client, err := NewClient(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		start := time.Now()
		_, err = client.CallTool(ctx, "slow_op", map[string]any{})
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("direct Client.CallTool err = %v, want context.DeadlineExceeded from the 1s ceiling", err)
		}
		if elapsed >= 2900*time.Millisecond {
			t.Errorf("direct Client.CallTool took %s; the 1s ceiling must cap the 10s caller deadline", elapsed)
		}
	})

	t.Run("manager", func(t *testing.T) {
		m := NewManager(t.TempDir())
		if err := m.RegisterServer(cfg); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.CloseAll)

		// Connect first so cold startup does not count against the budget.
		if _, err := m.Client(context.Background(), "delayed"); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		start := time.Now()
		_, err := m.CallTool(ctx, "delayed", "slow_op", map[string]any{})
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Manager.CallTool err = %v, want context.DeadlineExceeded", err)
		}
		if !strings.Contains(err.Error(), "timed out after 1s") {
			t.Errorf("expected server timeout annotation in error, got %q", err.Error())
		}
		if elapsed >= 2900*time.Millisecond {
			t.Errorf("Manager.CallTool took %s; the 1s budget must cap the 10s caller deadline", elapsed)
		}
	})
}
