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

// stubIndex is a devmap whose status, explore and impact answers are files the
// test rewrites between calls, so one session can watch the index fall behind
// its own writes and then catch up.
type stubIndex struct {
	dir string
}

func statusDoc(generation int, fresh bool) string {
	return fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":%d,"node_count":10,"edge_count":20,"is_fresh":%t,`+
		`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true}}`, devmap.HostContractVersion, generation, fresh)
}

const impactTwoCallers = `{"hidden":0,"items":[` +
	`{"edge_kind":"Calls","source_file":"b/b.go","source_symbol":"b/b.go::Bar","target_file":"src/calc.go","target_symbol":"src/calc.go::Add"},` +
	`{"edge_kind":"Calls","source_file":"c/c.go","source_symbol":"c/c.go::Baz","target_file":"src/calc.go","target_symbol":"src/calc.go::Add"},` +
	`{"edge_kind":"Calls","source_file":"src/calc.go","source_symbol":"src/calc.go::Twice","target_file":"src/calc.go","target_symbol":"src/calc.go::Add"}],` +
	`"resolution":"Available","shown":3,"total":3,"tokens_used":40,"truncated":false,` +
	`"source_freshness":{"fresh":null,"reason":"not checked"}}`

func newStubIndex(t *testing.T, f *fixture, generation int, fresh bool) *stubIndex {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the devmap stand-in is a #!/bin/sh script, which Windows cannot launch as a program")
	}
	s := &stubIndex{dir: t.TempDir()}
	script := "#!/bin/sh\n" +
		"case \" $* \" in *\" --help \"*) printf '      --graph-output <PATH>\\n'; exit 0;; esac\n" +
		"echo \"$2\" >> " + filepath.Join(s.dir, "calls") + "\n" +
		"case \"$2\" in\n" +
		"  status) cat " + filepath.Join(s.dir, "status") + ";;\n" +
		"  explore) cat " + filepath.Join(s.dir, "explore") + ";;\n" +
		"  impact) cat " + filepath.Join(s.dir, "impact") + ";;\n" +
		"  affected) cat " + filepath.Join(s.dir, "affected") + "; if [ -f " + filepath.Join(s.dir, "affected.fail") + " ]; then exit 1; fi;;\n" +
		"  search) echo '{\"items\":[],\"hidden\":0}';;\n" +
		"  *) echo '{}'; exit 1;;\n" +
		"esac\n"
	bin := filepath.Join(s.dir, "devmap")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- a stand-in devmap the test execs must be executable
		t.Fatal(err)
	}
	s.set(t, "status", statusDoc(generation, fresh))
	s.set(t, "impact", impactTwoCallers)
	f.reg.deps.Map = devmap.New(bin, f.root)
	f.reopenSession()
	return s
}

func (s *stubIndex) set(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkedOut(t *testing.T, f *fixture) {
	t.Helper()
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout = %v", out)
	}
}

func realExplore(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "devmap_explore_real.json"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

const emptyExplore = `{"definitions":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,` +
	`"truncated":false,"source_freshness":{"fresh":null,"reason":"not checked"}},` +
	`"blast_radius":{"layers":{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,` +
	`"truncated":false,"source_freshness":{"fresh":null,"reason":"not checked"}},"seeds":[],"seeds_total":0,"total_impacted":0,"unmatched_targets":[]},` +
	`"budget":{"total":3000},"limit":10,"query":"Sub"}`

// A write returns immediately without blocking on DevMap, records the path in
// writtenSet synchronously, computes impact in the background, and serves the
// cached impact summary on subsequent edits.
func TestWriteResultCarriesTheImpactSummary(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	newStubIndex(t, f, 4, false)

	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError {
		t.Fatalf("write refused: %s", res.Text)
	}
	if !strings.Contains(res.Text, "wrote src/calc.go") {
		t.Errorf("write result lacks wrote line:\n%s", res.Text)
	}
	if len(res.Wrote) != 1 || res.Wrote[0] != "src/calc.go" {
		t.Errorf("Wrote = %v", res.Wrote)
	}

	// Wait for the background impact worker to populate the cache.
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache")
	}
	for _, want := range []string{"index generation 4", "2 caller(s) of src/calc.go",
		"b/b.go::Bar", "c/c.go::Baz", "The index is stale"} {
		if !strings.Contains(entry.line, want) {
			t.Errorf("cached impact lacks %q:\n%s", want, entry.line)
		}
	}
	if strings.Contains(entry.line, "src/calc.go::Twice") {
		t.Errorf("a caller inside the written file was listed as an outside caller:\n%s", entry.line)
	}

	// A subsequent patch immediately includes the cached impact summary.
	patch := f.call("devcouncil_patch_file", map[string]any{
		"path": "src/calc.go", "target_content": "package calc", "replacement_content": "package calc // v2"})
	if patch.IsError {
		t.Fatalf("patch refused: %s", patch.Text)
	}
	for _, want := range []string{"patched src/calc.go", "index generation 4", "b/b.go::Bar"} {
		if !strings.Contains(patch.Text, want) {
			t.Errorf("patch result lacks cached %q:\n%s", want, patch.Text)
		}
	}
}

func TestPatchResultCarriesTheImpactSummary(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	if res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n// a\n"}); res.IsError {
		t.Fatal(res.Text)
	}
	newStubIndex(t, f, 5, true)
	res := f.call("devcouncil_patch_file", map[string]any{
		"path": "src/calc.go", "target_content": "// a", "replacement_content": "// b"})
	if res.IsError {
		t.Fatalf("patch refused: %s", res.Text)
	}
	if !strings.Contains(res.Text, "patched src/calc.go") {
		t.Errorf("patch result lacks patched line:\n%s", res.Text)
	}
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache after patch")
	}
	if !strings.Contains(entry.line, "index generation 5") || !strings.Contains(entry.line, "b/b.go::Bar") {
		t.Errorf("cached patch impact missing expected summary:\n%s", entry.line)
	}
	if strings.Contains(entry.line, "stale") {
		t.Errorf("a fresh index was described as stale:\n%s", entry.line)
	}
}

func TestWriteImpactCapsTheCallers(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	s := newStubIndex(t, f, 4, true)
	var items []string
	for i := 0; i < 25; i++ {
		items = append(items, fmt.Sprintf(`{"source_file":"p/f%02d.go","source_symbol":"p/f%02d.go::Fn%02d","target_file":"src/calc.go"}`, i, i, i))
	}
	s.set(t, "impact", `{"items":[`+strings.Join(items, ",")+`],"resolution":"Available","shown":25,"total":40,"hidden":15,"tokens_used":300,"truncated":true}`)
	f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache")
	}
	if !strings.Contains(entry.line, "25 caller(s)") || !strings.Contains(entry.line, "and 15 more") ||
		!strings.Contains(entry.line, "lower bound") {
		t.Errorf("cap or truncation not stated:\n%s", entry.line)
	}
	if strings.Contains(entry.line, "Fn10") {
		t.Errorf("more than 10 callers were named:\n%s", entry.line)
	}
	if len(entry.line) > writeImpactMaxBytes+8 {
		t.Errorf("the summary is %d bytes, past the %d bound", len(entry.line), writeImpactMaxBytes)
	}
}

// An index that cannot answer leaves the write intact and says the check did
// not run, rather than saying nothing or reporting no callers.
func TestWriteImpactSaysWhenTheCheckDidNotRun(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	s := newStubIndex(t, f, 4, true)
	s.set(t, "status", `{"generation_id":0}`)
	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError || !strings.Contains(res.Text, "wrote src/calc.go") {
		t.Fatalf("an unavailable index failed the write: %+v", res)
	}
	if !strings.Contains(res.Text, "impact check did not run") || !strings.Contains(res.Text, "unknown") {
		t.Errorf("the write result does not say the impact check did not run:\n%s", res.Text)
	}
	if strings.Contains(res.Text, "no callers") {
		t.Errorf("an unavailable index was reported as having no callers:\n%s", res.Text)
	}
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok || !strings.Contains(entry.line, "impact check did not run") || strings.Contains(entry.line, "no callers") {
		t.Errorf("cached unavailable impact = (%+v, %v)", entry, ok)
	}
}

// Writes, patches, and deletes return immediately without blocking on a hung
// DevMap binary, still update writtenSet synchronously, deduplicate in-flight
// lookups per path, and cancel in-flight lookups when the session context ends.
func TestWriteMutationsDoNotBlockOnDevMapAndDeduplicatePerPath(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	s := newStubIndex(t, f, 4, false)
	bin := filepath.Join(s.dir, "devmap")
	script, err := os.ReadFile(bin) // #nosec G304 -- stub created by newStubIndex
	if err != nil {
		t.Fatal(err)
	}
	hung := strings.Replace(string(script), "  impact) cat ", "  impact) exec sleep 30; cat ", 1)
	if err := os.WriteFile(bin, []byte(hung), 0o700); err != nil { // #nosec G306 G703 -- test executable
		t.Fatal(err)
	}

	// Authorize delete alongside write/patch before starting the latency check.
	insertTask(t, f.db, "TASK-DEL", `[{"path":"src/calc.go","allowed_change":"modify"},{"path":"src/del.go","allowed_change":"delete"}]`)
	if err := os.MkdirAll(filepath.Join(f.root, "src"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "src", "del.go"), []byte("package calc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.call("devcouncil_release_task", map[string]any{})
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-DEL"}); out["acquired"] != true {
		t.Fatalf("checkout TASK-DEL = %v", out)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runWithCtx := func(name string, args any) tools.Result {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return f.pipe.Run(ctx, tools.Call{ID: "c1", Name: name, Arguments: raw})
	}

	start := time.Now()
	if res := runWithCtx("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n// v1\n"}); res.IsError {
		t.Fatalf("write failed: %s", res.Text)
	}
	if res := runWithCtx("devcouncil_patch_file", map[string]any{"path": "src/calc.go", "target_content": "// v1", "replacement_content": "// v2"}); res.IsError {
		t.Fatalf("patch failed: %s", res.Text)
	}
	if res := runWithCtx("devcouncil_delete_file", map[string]string{"path": "src/del.go"}); res.IsError {
		t.Fatalf("delete failed: %s", res.Text)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("write + patch + delete blocked for %s on hung devmap, expected immediate return", elapsed)
	}

	// writtenSet is updated synchronously for both paths before DevMap completes.
	paths, _ := f.reg.written.unseen(4, false)
	if len(paths) != 2 || paths[0] != "src/calc.go" || paths[1] != "src/del.go" {
		t.Fatalf("writtenSet = %v, want [src/calc.go src/del.go]", paths)
	}

	// Only one in-flight lookup is permitted per path (write+patch on src/calc.go deduplicate to 1, delete on src/del.go is 1).
	f.reg.impact.mu.Lock()
	inflight := len(f.reg.impact.inflight)
	f.reg.impact.mu.Unlock()
	if inflight != 2 {
		t.Fatalf("inflight lookups = %d, want 2 (1 per unique path)", inflight)
	}

	// Cancelling the session context terminates the in-flight background worker promptly.
	cancelStart := time.Now()
	cancel()
	f.reg.impact.wait()
	if waitDur := time.Since(cancelStart); waitDur > 5*time.Second {
		t.Fatalf("cancelled background worker took %s to exit", waitDur)
	}
}

// With no navigator the write result is exactly what it was.
func TestWriteResultIsUnchangedWithoutAnIndex(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if strings.Contains(res.Text, "impact") {
		t.Errorf("a session with no index got an impact line:\n%s", res.Text)
	}
}

// After a write the index is behind. An explore for the new function answers
// empty; the notice comes first and says the empty answer is not a negative.
func TestCodeAnswerLeadsWithAStaleNoticeAfterAWrite(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	s := newStubIndex(t, f, 4, false)
	s.set(t, "explore", emptyExplore)
	if res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\nfunc Sub() {}\n"}); res.IsError {
		t.Fatal(res.Text)
	}

	res := f.call(codeToolName, map[string]string{"kind": "explore", "query": "Sub"})
	if res.IsError {
		t.Fatalf("explore failed: %s", res.Text)
	}
	if !strings.HasPrefix(res.Text, "{\n  \"index_notice\": ") {
		t.Fatalf("the notice is not the first field:\n%.400s", res.Text)
	}
	head := res.Text[:strings.Index(res.Text, "\"answer\"")]
	for _, want := range []string{"generation 4", "src/calc.go", "not a negative"} {
		if !strings.Contains(head, want) {
			t.Errorf("notice lacks %q:\n%s", want, head)
		}
	}
	if p := payloadOf(t, res); p["stale"] != true {
		t.Errorf("stale flag lost: %v", p["stale"])
	}

	// The index catches up: a newer generation and a fresh tree, so no notice.
	s.set(t, "status", statusDoc(5, true))
	res = f.call(codeToolName, map[string]string{"kind": "explore", "query": "Sub"})
	if strings.Contains(res.Text, "index_notice") {
		t.Errorf("a fresh index still carried the notice:\n%.400s", res.Text)
	}
}

// A path written under an earlier generation than the current one is in the
// index; only the paths the current generation cannot contain are named.
func TestStaleNoticeNamesOnlyPathsTheIndexHasNotSeen(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	s := newStubIndex(t, f, 4, false)
	s.set(t, "explore", emptyExplore)
	if res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"}); res.IsError {
		t.Fatal(res.Text)
	}
	// Let the background impact lookup record generation 4 before the index rebuilds.
	f.reg.impact.wait()
	// The index is rebuilt (generation 5) but some other file differs, so it is
	// still not fresh. src/calc.go was in that build.
	s.set(t, "status", statusDoc(5, false))
	res := f.call(codeToolName, map[string]string{"kind": "explore", "query": "Sub"})
	head := res.Text[:strings.Index(res.Text, "\"answer\"")]
	if !strings.Contains(head, "behind the tree") || strings.Contains(head, "src/calc.go") {
		t.Errorf("notice should be generic and omit the seen path:\n%s", head)
	}
}

func TestWrittenSetBoundsAndSaysWhatItDropped(t *testing.T) {
	var s writtenSet
	for i := 0; i < maxWrittenPaths+5; i++ {
		s.record(fmt.Sprintf("p/f%d.go", i), 1)
	}
	paths, dropped := s.unseen(1, false)
	if len(paths) != maxWrittenPaths || dropped != 5 {
		t.Fatalf("kept %d dropped %d, want %d and 5", len(paths), dropped, maxWrittenPaths)
	}
	if paths, dropped = s.unseen(1, true); paths != nil || dropped != 0 {
		t.Fatalf("a fresh index left %d paths and %d dropped", len(paths), dropped)
	}
}

func TestWriteImpactSurfacesCaveatsOnZeroCallers(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	s := newStubIndex(t, f, 6, true)
	s.set(t, "status", fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":6,"node_count":10,"edge_count":20,"is_fresh":true,`+
		`"coverage_gaps":{"call_blind":{"count":1},"parse_failed":{"count":2}},`+
		`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true}}`, devmap.HostContractVersion))
	s.set(t, "impact", `{"hidden":0,"items":[],"resolution":"Available","shown":0,"total":0,"tokens_used":0,"truncated":false,`+
		`"walk_incomplete":"main.tf has no call extractor",`+
		`"unresolved_namesakes":{"generation_id":6,"names":["Add"],"sites":[{"source_file":"x.go","source_symbol":"x.go::Run","callee_name":"Add","classification":"dynamic"}],"sites_omitted":2,"truncated":false}}`)

	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError {
		t.Fatalf("write refused: %s", res.Text)
	}
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache")
	}
	for _, want := range []string{
		"no callers of src/calc.go",
		"walk incomplete: main.tf has no call extractor",
		"3 unresolved namesake candidate(s)",
		"index coverage gaps: call_blind, parse_failed",
	} {
		if !strings.Contains(entry.line, want) {
			t.Errorf("zero-caller write line lacks %q:\n%s", want, entry.line)
		}
	}
}

func TestWriteImpactSurfacesCaveatsWithCallersAndRespectsBudget(t *testing.T) {
	f := newFixture(t)
	checkedOut(t, f)
	s := newStubIndex(t, f, 6, true)
	s.set(t, "status", fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
		`"generation_id":6,"node_count":10,"edge_count":20,"is_fresh":true,`+
		`"coverage_gaps":{"parse_failed":{"count":1}},`+
		`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true}}`, devmap.HostContractVersion))
	s.set(t, "impact", `{"hidden":0,"items":[`+
		`{"edge_kind":"Calls","source_file":"b/b.go","source_symbol":"b/b.go::Bar","target_file":"src/calc.go","target_symbol":"src/calc.go::Add"}],`+
		`"resolution":"Available","shown":1,"total":1,"tokens_used":25,"truncated":false,`+
		`"walk_incomplete":"partial analysis",`+
		`"unresolved_namesakes":{"generation_id":6,"names":["Add"],"sites":[],"sites_omitted":0,"names_not_checked":1,"truncated":true}}`)

	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError {
		t.Fatalf("write refused: %s", res.Text)
	}
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache")
	}
	for _, want := range []string{
		"1 caller(s) of src/calc.go",
		"b/b.go::Bar",
		"walk incomplete: partial analysis",
		"0 unresolved namesake candidate(s) (partial)",
		"index coverage gaps: parse_failed",
	} {
		if !strings.Contains(entry.line, want) {
			t.Errorf("caller write line lacks %q:\n%s", want, entry.line)
		}
	}
	if len(entry.line) > writeImpactMaxBytes+8 {
		t.Errorf("the summary is %d bytes, past the %d bound", len(entry.line), writeImpactMaxBytes)
	}
}

func TestWriteImpactAppendsAdvisoryWritersCaveatWhenSupported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	f := newFixture(t)
	checkedOut(t, f)
	dir := t.TempDir()
	bin := filepath.Join(dir, "devmap-writers")
	statusJSON := statusDoc(7, true)
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
		"if [ \"$2\" = \"--help\" ]; then echo \"Usage: devmap $1 <SYM>\"; exit 0; fi\n" +
		"if [ \"$1\" = \"--json\" ] && [ \"$2\" = \"impact\" ]; then printf '%s\\n' '" + impactTwoCallers + "'; exit 0; fi\n" +
		"if [ \"$1\" = \"writers\" ]; then printf '{\"writers\":[{\"file_path\":\"b/b.go\",\"line\":4},{\"file_path\":\"c/c.go\",\"line\":8}],\"truncated\":false,\"unrecorded_sites\":1}\\n'; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	f.reg.deps.Map = devmap.New(bin, f.root)
	f.reopenSession()

	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError {
		t.Fatalf("write refused: %s", res.Text)
	}
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache")
	}
	for _, want := range []string{"2 caller(s) of src/calc.go", "2 writer(s)", "1 unrecorded write site(s)"} {
		if !strings.Contains(entry.line, want) {
			t.Errorf("write impact summary missing %q:\n%s", want, entry.line)
		}
	}
}

func TestWriteImpactSkipsRepeatedHelpProbesOnOlderBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	f := newFixture(t)
	checkedOut(t, f)
	dir := t.TempDir()
	helpLog := filepath.Join(dir, "help.log")
	bin := filepath.Join(dir, "devmap-old-writers")
	statusJSON := statusDoc(8, true) // omits writers from capabilities
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
		"if [ \"$2\" = \"--help\" ]; then echo \"$1\" >> " + helpLog + "; echo \"error: unrecognized subcommand '$1'\" >&2; exit 2; fi\n" +
		"if [ \"$1\" = \"--json\" ] && [ \"$2\" = \"impact\" ]; then printf '%s\\n' '" + impactTwoCallers + "'; exit 0; fi\n" +
		"exit 2\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	client := devmap.New(bin, f.root)

	for i := 0; i < 3; i++ {
		line, gen := writeImpactLine(context.Background(), client, "src/calc.go")
		if gen != 8 || !strings.Contains(line, "2 caller(s) of src/calc.go") || !strings.Contains(line, "writers unverified") {
			t.Fatalf("call %d: unexpected line=%q gen=%d", i, line, gen)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("open temp root: %v", err)
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile("help.log")
	if err != nil {
		t.Fatalf("read helpLog: %v", err)
	}
	probes := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(probes) != 1 || probes[0] != "writers" {
		t.Fatalf("expected exactly 1 --help probe for older binary across 3 writes, got %d: %v", len(probes), probes)
	}
}

func TestWriteImpactEmptyWritersWithPartialOrUnrecordedIsNeverSilent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{
			name:    "truncated true",
			payload: `{"writers":[],"writer_count":0,"truncated":true,"walk_incomplete":null,"unrecorded_sites":0}`,
			want:    "writer check partial",
		},
		{
			name:    "walk_incomplete string",
			payload: `{"writers":[],"writer_count":0,"truncated":false,"walk_incomplete":"depth limit reached","unrecorded_sites":0}`,
			want:    "writer check partial",
		},
		{
			name:    "unrecorded_sites nonzero",
			payload: `{"writers":[],"writer_count":0,"truncated":false,"walk_incomplete":null,"unrecorded_sites":3}`,
			want:    "3 unrecorded write site(s)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "devmap-partial")
			statusJSON := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
				`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
				`"generation_id":9,"node_count":10,"edge_count":20,"is_fresh":true,`+
				`"capabilities":{"explore":true,"impact":true,"writers":true}}`, devmap.HostContractVersion)
			script := "#!/bin/sh\n" +
				"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
				"if [ \"$1\" = \"--json\" ] && [ \"$2\" = \"impact\" ]; then printf '%s\\n' '" + impactTwoCallers + "'; exit 0; fi\n" +
				"if [ \"$1\" = \"writers\" ]; then printf '%s\\n' '" + tc.payload + "'; exit 0; fi\n" +
				"exit 1\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
				t.Fatal(err)
			}
			line, _ := writeImpactLine(context.Background(), devmap.New(bin, dir), "src/calc.go")
			if !strings.Contains(line, tc.want) {
				t.Fatalf("expected caveat %q in %q", tc.want, line)
			}
		})
	}
}

func TestWriteImpactDecodesResponseEnvelopeWithHiddenAndUnrecordedSites(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	f := newFixture(t)
	checkedOut(t, f)
	dir := t.TempDir()
	bin := filepath.Join(dir, "devmap-writers-envelope")
	statusJSON := statusDoc(7, true)
	writersEnvelope := `{"source_freshness":{"fresh":true,"generation_id":7},"writers":[{"file_path":"b/b.go","line":4}],"writer_count":4,"shown":1,"hidden":3,"total":4,"truncated":false,"walk_incomplete":null,"tokens_used":25,"resolution":"Available","unrecorded_sites":2}`
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
		"if [ \"$2\" = \"--help\" ]; then echo \"Usage: devmap $1 <SYM>\"; exit 0; fi\n" +
		"if [ \"$1\" = \"--json\" ] && [ \"$2\" = \"impact\" ]; then printf '%s\\n' '" + impactTwoCallers + "'; exit 0; fi\n" +
		"if [ \"$1\" = \"writers\" ]; then printf '%s\\n' '" + writersEnvelope + "'; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	f.reg.deps.Map = devmap.New(bin, f.root)
	f.reopenSession()

	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError {
		t.Fatalf("write refused: %s", res.Text)
	}
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache")
	}
	want := "4 writer(s), 2 unrecorded write site(s) (partial)"
	if !strings.Contains(entry.line, want) {
		t.Errorf("write impact summary missing %q:\n%s", want, entry.line)
	}
}

func TestWriteImpactNeverCollapsesUnrecordedSitesToZeroWriters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	f := newFixture(t)
	checkedOut(t, f)
	dir := t.TempDir()
	bin := filepath.Join(dir, "devmap-writers-unrecorded")
	statusJSON := statusDoc(7, true)
	writersEnvelope := `{"source_freshness":{"fresh":true,"generation_id":7},"writers":[],"writer_count":0,"shown":0,"hidden":0,"total":0,"truncated":false,"walk_incomplete":null,"tokens_used":10,"resolution":"Available","unrecorded_sites":[{"file_path":"u/u.go","line":9}]}`
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
		"if [ \"$2\" = \"--help\" ]; then echo \"Usage: devmap $1 <SYM>\"; exit 0; fi\n" +
		"if [ \"$1\" = \"--json\" ] && [ \"$2\" = \"impact\" ]; then printf '%s\\n' '" + impactTwoCallers + "'; exit 0; fi\n" +
		"if [ \"$1\" = \"writers\" ]; then printf '%s\\n' '" + writersEnvelope + "'; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	f.reg.deps.Map = devmap.New(bin, f.root)
	f.reopenSession()

	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError {
		t.Fatalf("write refused: %s", res.Text)
	}
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache")
	}
	if !strings.Contains(entry.line, "1 unrecorded write site(s)") {
		t.Errorf("unrecorded write sites collapsed into clean summary:\n%s", entry.line)
	}
}

func TestWriteImpactSurfacesUnsupportedWritersCaveat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	f := newFixture(t)
	checkedOut(t, f)
	dir := t.TempDir()
	bin := filepath.Join(dir, "devmap-no-writers")
	statusJSON := statusDoc(7, true)
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then printf '%s\\n' '" + statusJSON + "'; exit 0; fi\n" +
		"if [ \"$1\" = \"--json\" ] && [ \"$2\" = \"impact\" ]; then printf '%s\\n' '" + impactTwoCallers + "'; exit 0; fi\n" +
		"if [ \"$1\" = \"writers\" ]; then echo \"error: unrecognized subcommand 'writers'\" >&2; exit 2; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	f.reg.deps.Map = devmap.New(bin, f.root)
	f.reopenSession()

	res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"})
	if res.IsError {
		t.Fatalf("write refused: %s", res.Text)
	}
	f.reg.impact.wait()
	entry, ok := f.reg.impact.cached("src/calc.go")
	if !ok {
		t.Fatal("background impact lookup did not populate cache")
	}
	if !strings.Contains(entry.line, "writers unverified") {
		t.Errorf("unsupported writers subcommand was not surfaced in caveat:\n%s", entry.line)
	}
	if len(entry.line) > writeImpactMaxBytes+8 {
		t.Errorf("the summary is %d bytes, past the %d bound", len(entry.line), writeImpactMaxBytes)
	}
}
