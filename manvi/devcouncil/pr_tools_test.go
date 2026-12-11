package devcouncil

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type fakePRDaemonClient struct {
	lastOp     string
	lastParams map[string]any
	reply      json.RawMessage
}

func (f *fakePRDaemonClient) CallPR(_ context.Context, op string, params json.RawMessage) (json.RawMessage, error) {
	f.lastOp = op
	f.lastParams = map[string]any{}
	_ = json.Unmarshal(params, &f.lastParams)
	if len(f.reply) == 0 {
		return json.RawMessage(`{"ok":true}`), nil
	}
	return f.reply, nil
}

func TestPRToolsRegisteredAndForwardToDaemon(t *testing.T) {
	fake := &fakePRDaemonClient{reply: json.RawMessage(`{"cluster_id":"prc-1","duplicate_groups":1}`)}
	reg := &Registry{deps: Deps{Root: "/tmp/example-repo", PR: fake}}

	registered := map[string]tools.Tool{}
	for _, tool := range reg.Tools() {
		registered[tool.Schema.Name] = tool
	}
	wantNames := []string{
		"devcouncil_pr_sync",
		"devcouncil_pr_list",
		"devcouncil_pr_cluster",
		"devcouncil_pr_plan",
		"devcouncil_pr_execute",
		"devcouncil_pr_status",
	}
	for _, name := range wantNames {
		if _, ok := registered[name]; !ok {
			t.Fatalf("expected tool %q to be registered", name)
		}
	}

	res := registered["devcouncil_pr_cluster"].Handler(t.Context(), tools.Call{
		Name:      "devcouncil_pr_cluster",
		Arguments: json.RawMessage(`{"base_ref":"main"}`),
	})
	if res.IsError {
		t.Fatalf("unexpected error from devcouncil_pr_cluster: %s", res.Content)
	}
	if fake.lastOp != "pr.cluster" {
		t.Fatalf("want op pr.cluster, got %q", fake.lastOp)
	}
	if fake.lastParams["repo_root"] != "/tmp/example-repo" || fake.lastParams["base_ref"] != "main" {
		t.Fatalf("unexpected forwarded params: %+v", fake.lastParams)
	}
}
