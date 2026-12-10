package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The code-graph tools are a stub devmap here: a script that logs the
// subcommand of every invocation, waits a fixed delay, and answers from a
// fixed table. What these tests hold is how many processes a tool call starts
// and how long the fan-out takes, which is the cost the real binary adds.

const stubHealthy = `{"generation_id":7,"node_count":50,"edge_count":90,"is_fresh":true,"degraded_reason":null}`

// stubDevmap returns a registry wired to the stub and a reader for its log.
// delay is applied to every invocation.
func stubDevmap(tb testing.TB, status string, delay time.Duration) (*Registry, func() []string) {
	tb.Helper()
	if runtime.GOOS == "windows" {
		tb.Skip("the stand-in devmap is a #!/bin/sh script counting its own invocations, which Windows cannot start")
	}
	dir := tb.TempDir()
	log := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" --help \"*) printf '      --graph-output <PATH>\\n'; exit 0;; esac\n" +
		"echo \"$2\" >> " + log + "\n" +
		fmt.Sprintf("sleep %.3f\n", delay.Seconds()) +
		"case \"$2\" in\n" +
		"  status) cat <<'JSON'\n" + status + "\nJSON\n;;\n" +
		"  deps) for last; do :; done; printf '{\"items\":[{\"source_file\":\"%s\",\"target_file\":\"dep-of-%s\"}],\"hidden\":0}\\n' \"$last\" \"$last\";;\n" +
		"  *) echo '{\"items\":[{\"file_path\":\"a.go\",\"symbol_name\":\"A\",\"kind\":\"func\"}],\"hidden\":0}';;\n" +
		"esac\n"
	path := filepath.Join(dir, "devmap")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		tb.Fatal(err)
	}
	reg := &Registry{deps: Deps{Root: dir, Map: devmap.New(path, dir)}, session: &Session{}}
	return reg, func() []string {
		raw, err := os.ReadFile(log)
		if err != nil {
			return nil
		}
		return strings.Fields(string(raw))
	}
}

func spawns(calls []string, sub string) int {
	n := 0
	for _, c := range calls {
		if c == sub {
			n++
		}
	}
	return n
}

func callOf(tb testing.TB, args any) tools.Call {
	tb.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		tb.Fatal(err)
	}
	return tools.Call{ID: "c", Arguments: raw}
}

func files(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("pkg/file%02d.go", i)
	}
	return out
}

// codeDead has a strict two-process bound: one status and one dead.
func TestCodeDeadSpawnBound(t *testing.T) {
	reg, calls := stubDevmap(t, stubHealthy, 0)
	res := reg.codeDead(context.Background(), callOf(t, map[string]bool{}))
	if res.IsError {
		t.Fatalf("code_dead failed: %s", res.Text)
	}
	if got := calls(); spawns(got, "status") != 1 || len(got) != 2 {
		t.Fatalf("code_dead started %v, want one status and one dead", got)
	}
}

// The status is a call's, not the client's. A call after an edit has to
// ask again, so three calls are three status reads: a verdict served across
// calls would call a stale index fresh.
func TestGraphStatusIsNotServedAcrossCalls(t *testing.T) {
	reg, calls := stubDevmap(t, stubHealthy, 0)
	for i := 0; i < 3; i++ {
		if res := reg.codeDead(context.Background(), callOf(t, map[string]bool{})); res.IsError {
			t.Fatal(res.Text)
		}
	}
	if got := spawns(calls(), "status"); got != 3 {
		t.Fatalf("three calls read status %d times, want 3", got)
	}
}

// An index that cannot answer is refused, however many calls came before it.
func TestGraphToolsRefuseAnUnbuiltIndex(t *testing.T) {
	reg, calls := stubDevmap(t, `{"generation_id":0,"node_count":0,"is_fresh":false,"degraded_reason":null}`, 0)
	ctx := context.Background()
	res := reg.codeDead(ctx, callOf(t, map[string]bool{}))
	if !res.IsError || !strings.Contains(res.Text, "not a negative result") {
		t.Errorf("code_dead answered from an unbuilt index: %+v", res)
	}
	if got := calls(); spawns(got, "dead") != 0 {
		t.Fatalf("a query ran against an unbuilt index: %v", got)
	}
}

func TestGraphToolsRefuseADegradedIndex(t *testing.T) {
	reg, _ := stubDevmap(t, `{"generation_id":7,"node_count":50,"is_fresh":false,"degraded_reason":"schema mismatch"}`, 0)
	res := reg.codeDead(context.Background(), callOf(t, map[string]bool{}))
	if !res.IsError || !strings.Contains(res.Text, "schema mismatch") {
		t.Fatalf("a degraded index was served: %+v", res)
	}
}

// A cancelled tool call must not condemn the index for the calls after it.
func TestACancelledGraphCallDoesNotPoisonTheNextOne(t *testing.T) {
	reg, _ := stubDevmap(t, stubHealthy, 0)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if res := reg.codeDead(cancelled, callOf(t, map[string]bool{})); !res.IsError {
		t.Fatal("a call whose context was already cancelled succeeded")
	}
	if res := reg.codeDead(context.Background(), callOf(t, map[string]bool{})); res.IsError {
		t.Fatalf("one cancelled call left the code graph unavailable to the next: %s", res.Text)
	}
}
