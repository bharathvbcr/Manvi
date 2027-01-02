package codingagent

import (
	"context"
	"encoding/json" // the worker wire's own codec (callWorker / runManviWorker), so the round trip is the production one
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// manviWorkerOptionsCarried and manviWorkerOptionsHostOnly together name every
// Options field. A field added to Options fails this file until it is placed:
// carried fields reach the worker in its initialize request, host-only ones
// are consumed by the host (or by the worker's process environment).
var (
	manviWorkerOptionsCarried  = []string{"Cwd", "Mode", "AcknowledgeBypass", "MaxTurns", "Model", "BaseURL"}
	manviWorkerOptionsHostOnly = []string{"Provider", "Program", "Resume", "McpServers", "MaxBudgetUSD", "Temperature", "TopP", "Seed", "ExtraEnv", "GitHooksPath", "OnChildPGID", "BindParentDeath"}
)

func TestManviWorkerOptionsAreAccountedFor(t *testing.T) {
	typ := reflect.TypeFor[Options]()
	for i := range typ.NumField() {
		name := typ.Field(i).Name
		if !slices.Contains(manviWorkerOptionsCarried, name) && !slices.Contains(manviWorkerOptionsHostOnly, name) {
			t.Errorf("Options.%s is neither carried to the _local-worker nor marked host-only; decide which, so the worker cannot silently run under a different configuration", name)
		}
	}
}

// The worker's loop is configured from exactly what the in-process loop is:
// the host's validated Options, sent over the wire's own codec, rebuilt in the
// worker and validated again, give the same agent.Config.
func TestManviWorkerLoopConfigMatchesInProcess(t *testing.T) {
	dir := t.TempDir()
	prov := &fakeLocalProvider{name: "local-fake"}
	cases := []Options{
		{Provider: "manvi", Cwd: dir},
		{Provider: "manvi", Cwd: dir, Mode: "inspect", MaxTurns: 7, Model: "m1", BaseURL: "http://127.0.0.1:1/v1"},
		{Provider: "manvi", Cwd: dir, Mode: "edit", MaxTurns: 1},
		{Provider: "manvi", Cwd: dir, Mode: "bypass", AcknowledgeBypass: true, Model: "m2"},
		{Provider: "manvi", Cwd: dir, Mode: "auto_review", ExtraEnv: []string{"A=b"}, MaxBudgetUSD: 3},
	}
	for _, in := range cases {
		host, model, err := validateManviOptions(context.Background(), in, "")
		if err != nil {
			t.Fatalf("validate %+v: %v", in, err)
		}
		raw, err := json.Marshal(manviWorkerInitParamsFor(host, model, strings.TrimSpace(host.BaseURL)))
		if err != nil {
			t.Fatal(err)
		}
		var params manviWorkerInitParams
		if err := json.Unmarshal(raw, &params); err != nil {
			t.Fatal(err)
		}
		worker, workerModel, err := validateManviOptions(context.Background(), params.options(nil), params.Model)
		if err != nil {
			t.Fatalf("worker-side validate of %+v: %v", params, err)
		}
		want := manviLoopConfig(host, prov, model)
		got := manviLoopConfig(worker, prov, workerModel)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("worker loop config differs for %+v:\n got  %+v\n want %+v", in, got, want)
		}
		if worker.BaseURL != host.BaseURL || worker.AcknowledgeBypass != host.AcknowledgeBypass {
			t.Fatalf("worker options lost endpoint or bypass acknowledgement: got %+v want %+v", worker, host)
		}
	}
}

// End to end over the worker protocol: a worker initialized from the host's
// options reports the same effective session as the in-process path.
func TestManviWorkerEffectiveMatchesInProcess(t *testing.T) {
	dir := t.TempDir()
	opts := Options{Provider: "manvi", Cwd: dir, Mode: "edit", MaxTurns: 4, Model: "fake-model"}

	inProc, err := StartManviWithProvider(context.Background(), opts, &fakeLocalProvider{name: "local-fake"}, "fake-model")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = inProc.Close() }()
	if err := inProc.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := inProc.Effective()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- RunManviWorkerWithProvider(context.Background(), inR, outW, &fakeLocalProvider{name: "local-fake"}, "")
		_ = outW.Close()
	}()
	host, model, err := validateManviOptions(context.Background(), opts, "")
	if err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(manviWorkerInitParamsFor(host, model, host.BaseURL))
	if err := json.NewEncoder(inW).Encode(packet{ID: json.RawMessage("1"), Method: manviMethodInitialize, Params: params}); err != nil {
		t.Fatal(err)
	}
	var resp packet
	if err := json.NewDecoder(outR).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Error) > 0 {
		t.Fatalf("worker initialize failed: %s", resp.Error)
	}
	var res manviWorkerInitResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	got := res.Effective
	got.Thread.ID, want.Thread.ID = "", ""
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("worker effective session differs from in-process:\n got  %+v\n want %+v", got, want)
	}
	_ = inW.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit after stdin closed")
	}
}

// The settings the native loop reads from the environment rather than from
// Options reach the worker: none of them is stripped as a provider credential
// or by the agent environment filter.
func TestManviWorkerEnvironmentKeepsLoopSettings(t *testing.T) {
	loopReads := []string{
		"WAYLODE_SESSION_ID", "MANVI_SESSION_ID", // agent.nextManviSessionID
		"WAYLODE_TOOL_CONFIG", "GITPULSE_TOOL_CONFIG", "APPDATA", "XDG_CONFIG_HOME", "HOME", // spend breaker config dir
		"MANVI_LLM_LOCAL_KEEP_ALIVE", // llm/local adapter
	}
	var parent []string
	for _, name := range loopReads {
		parent = append(parent, name+"=value-of-"+name)
	}
	cwd := t.TempDir()
	env := agentEnv(mergeExtraEnv(childenv.WithoutProviderCredentials(parent), nil), cwd)
	for _, name := range loopReads {
		if !slices.Contains(env, name+"=value-of-"+name) {
			t.Errorf("worker environment drops %s, which the in-process loop reads", name)
		}
	}
}
