package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func findLiveDevmapBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("MANVI_MAP_BINARY"); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	manviRoot := repoRoot(t)
	candidates := []string{
		filepath.Join(manviRoot, "..", "DevCouncil", "rust", "target", "release", "devmap"),
		filepath.Join(manviRoot, "..", "DevCouncil", "rust", "target", "debug", "devmap"),
	}
	if p, err := exec.LookPath("devmap"); err == nil {
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("no devmap binary available on Windows host")
	}
	t.Fatalf("no devmap binary found (checked MANVI_MAP_BINARY, ../DevCouncil/rust/target/{release,debug}/devmap, and PATH)")
	return ""
}

func initLiveDevmapFixtureRepo(t *testing.T) string {
	t.Helper()
	root := initCommittedGitRepo(t, map[string]string{
		"go.mod": "module example.com/livecontract\n\ngo 1.24\n",
		"app/app.go": `package app

import "net/http"

func Helper() string {
	return "live-contract-literal"
}

func HandleHealth(w http.ResponseWriter, r *http.Request) {
	_ = Helper()
	_, _ = w.Write([]byte("ok"))
}

func Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /health", HandleHealth)
}
`,
		"app/app_test.go": `package app

import "testing"

func TestHelper(t *testing.T) {
	if Helper() == "" {
		t.Fatal("empty")
	}
}
`,
		"README.md": "# Live Contract\nSee `app/app.go:5` and `Helper`.\n",
	})
	// Add a second commit so HEAD~1 exists for blast and suspects.
	extraPath := filepath.Join(root, "app", "app.go")
	orig, err := os.ReadFile(extraPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extraPath, append(orig, []byte("\nfunc Extra() string { return Helper() }\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "app/app.go"},
		{"commit", "-m", "add Extra"},
	} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return root
}

func TestDevmapLiveContractCapabilitiesAndAll14QueryKinds(t *testing.T) {
	bin := findLiveDevmapBinary(t)
	root := initLiveDevmapFixtureRepo(t)

	client := devmap.New(bin, root)
	client.Timeout = 60 * time.Second
	ctx := context.Background()

	if _, err := client.Build(ctx, 5*time.Minute); err != nil {
		t.Fatalf("devmap build: %v", err)
	}

	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("devmap status: %v", err)
	}
	if status.HostContractVersion != 1 || !status.ReaderReady || !status.QueryReady {
		t.Fatalf("unexpected status readiness: %+v", status)
	}
	allKinds := []string{
		"explore", "impact", "trace", "affected", "ask_evidence",
		"blast", "suspects", "skeleton", "literals", "doc_drift",
		"routes", "api_impact", "cypher", "preview",
	}
	for _, kind := range allKinds {
		if ok, present := status.Capabilities[kind].(bool); !present || !ok {
			t.Errorf("devmap status capabilities[%q] = %v (present=%v), want true", kind, status.Capabilities[kind], present)
		}
	}

	reg := &Registry{
		deps:    Deps{Root: root, Map: client},
		session: &Session{},
	}

	cases := []struct {
		name string
		args string
	}{
		{"explore", `{"kind":"explore","query":"Helper","depth":2,"budget":2000}`},
		{"impact", `{"kind":"impact","query":"Helper","depth":2,"budget":2000}`},
		{"trace", `{"kind":"trace","query":"Extra","to":"Helper","depth":2,"budget":2000}`},
		{"affected", `{"kind":"affected","targets":["app/app.go"],"depth":2,"budget":2000}`},
		{"ask_evidence", `{"kind":"ask_evidence","query":"health handler","budget":2000}`},
		{"blast", `{"kind":"blast","since":"HEAD~1","depth":2}`},
		{"suspects", `{"kind":"suspects","query":"Extra","since":"HEAD~1","depth":2}`},
		{"skeleton", `{"kind":"skeleton","file":"app/app.go","budget":2000}`},
		{"literals", `{"kind":"literals","query":"live-contract-literal","budget":2000}`},
		{"doc_drift", `{"kind":"doc_drift","targets":["README.md"],"budget":2000}`},
		{"routes", `{"kind":"routes"}`},
		{"api_impact", `{"kind":"api_impact","route":"GET /health"}`},
		{"cypher", `{"kind":"cypher","query":"MATCH (a)-[:calls]->(b) RETURN a, b","limit":5}`},
		{"preview", `{"kind":"preview","file":"app/app.go","content":"package app\nfunc Helper() string { return \"updated\" }\n","budget":2000}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := reg.codeQuery(ctx, tools.Call{
				Name:      "devcouncil_code",
				Arguments: json.RawMessage(tc.args),
			})
			if res.IsError {
				t.Fatalf("devcouncil_code(%s) returned error: %s", tc.name, res.Text)
			}
			var decoded map[string]any
			if err := json.Unmarshal([]byte(res.Text), &decoded); err != nil {
				t.Fatalf("devcouncil_code(%s) returned non-JSON: %v\n%s", tc.name, err, res.Text)
			}
			if decoded["kind"] != tc.name {
				t.Fatalf("devcouncil_code(%s) kind = %v, want %q", tc.name, decoded["kind"], tc.name)
			}
		})
	}
}

func TestDevmapLiveContractMissingCapabilityFailsFast(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell script as the fake devmap binary")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "blast-spawned")
	script := `#!/bin/sh
case "$*" in
  *status*)
    echo '{"host_contract_version":1,"schema_version":30,"expected_schema_version":30,"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db","generation_id":1,"is_fresh":true,"capabilities":{"explore":true,"blast":false}}'
    ;;
  *blast*)
    touch "` + marker + `"
    echo '{"complete":true}'
    ;;
esac
`
	bin := filepath.Join(dir, "devmap")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	client := devmap.New(bin, dir)
	reg := &Registry{
		deps:    Deps{Root: dir, Map: client},
		session: &Session{},
	}
	res := reg.codeQuery(context.Background(), tools.Call{
		Name:      "devcouncil_code",
		Arguments: json.RawMessage(`{"kind":"blast","since":"HEAD~1","depth":2}`),
	})
	if !res.IsError || !strings.Contains(res.Text, `capability "blast"`) {
		t.Fatalf("expected fail-fast capability error, got IsError=%v Text=%s", res.IsError, res.Text)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("devmap blast was spawned despite missing capability in status")
	}
}
