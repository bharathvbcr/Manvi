package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// fakeExplore answers explore by query and impact from impact.
type fakeExplore struct {
	explore        map[string]string
	impact         string
	index          *mapclient.Status
	impactIndex    *mapclient.Status
	impactIndexSet bool
	asked          []string
}

func (f *fakeExplore) Status(context.Context) (*mapclient.Status, error) { return f.index, nil }
func (f *fakeExplore) Advanced(_ context.Context, q mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	f.asked = append(f.asked, string(q.Kind)+" "+q.Query)
	if q.Kind == mapclient.QueryImpact {
		idx := f.index
		if f.impactIndexSet || f.impactIndex != nil {
			idx = f.impactIndex
		}
		return mapclient.AdvancedResult{Data: []byte(f.impact), Index: idx}, nil
	}
	d, ok := f.explore[q.Query]
	if !ok {
		d = `{"definitions":{"items":[],"total":0,"resolution":"Available"}}`
	}
	return mapclient.AdvancedResult{Data: []byte(d), Index: f.index}, nil
}

func codeToolRepo(t *testing.T, files map[string]string, links map[string]string) (string, string) {
	t.Helper()
	root := t.TempDir()
	git := func(a ...string) string {
		c := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, a...)...)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", a, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	for p, s := range files {
		p = filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for p, to := range links {
		if err := os.Symlink(to, filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A", "-f")
	git("commit", "-qm", "x")
	return root, git("rev-parse", "HEAD")
}

func TestReviewSourceReadsTheReviewedCommitOnly(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("OUTSIDE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var long strings.Builder
	for i := range 450 {
		fmt.Fprintf(&long, "line %d\n", i+1)
	}
	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAsecretbody\nMIIEowIBAAKCAQEAsecretbody2\n-----END RSA PRIVATE KEY-----\n"
	root, head := codeToolRepo(t, map[string]string{
		"a.go": "package a\n\nfunc A() {}\n", "long.txt": long.String(), "min.js": strings.Repeat("x", 90000) + "\n",
		".env": "K=1\n", "bin": "a\x00b", "key.go": "package a\nconst k = `" + pem + "`\n", "d/x.go": "package d\n",
		"aws.go": "package a\n\nvar k = \"AKIAIOSFODNN7EXAMPLE\"\n",
	}, map[string]string{"link.go": outside, "envlink": ".env"})
	// An uncommitted edit is not the reviewed code.
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("WORKING TREE\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scrub := &dcredact.Scrubber{}
	reg, err := buildPRReviewToolRegistry(bus.New(), prReviewToolDeps{files: newPRHeadFiles(root, head, func(ctx context.Context, text string) (string, error) {
		return scrubReviewToolOutput(ctx, text, scrub, nil)
	}), devmap: &fakeExplore{}, dcScrubber: scrub, allowance: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	run := func(args string) tools.Result {
		return reg.Run(context.Background(), tools.Call{Name: toolReviewSource, Arguments: []byte(args)})
	}
	ok := run(`{"path":"a.go"}`)
	if ok.IsError || !strings.Contains(ok.Text, "3| func A() {}") || strings.Contains(ok.Text, "WORKING") || strings.Contains(ok.Text, "cut here") {
		t.Fatalf("a.go: %+v", ok)
	}
	if r := run(`{"path":"long.txt"}`); !strings.Contains(r.Text, "lines 1-200 of 450") || !strings.Contains(r.Text, "start_line 201") {
		t.Errorf("long.txt: %s", r.Text[:200])
	}
	if r := run(`{"path":"long.txt","start_line":440,"end_line":9999}`); !strings.Contains(r.Text, "lines 440-450 of 450") || strings.Contains(r.Text, "cut here") {
		t.Errorf("tail: %s", r.Text)
	}
	if r := run(`{"path":"min.js"}`); r.IsError || len(r.Text) > 700 {
		t.Errorf("min.js: %d bytes, err=%t", len(r.Text), r.IsError)
	}
	if r := run(`{"path":"aws.go"}`); r.IsError || strings.Contains(r.Text, "AKIAIOSFODNN7EXAMPLE") {
		t.Errorf("aws.go: %+v", r)
	}
	for args, why := range map[string]string{
		`{"path":".env"}`: "secret-path", `{"path":"d/../.env"}`: "secret-path", `{"path":"envlink"}`: "symbolic link",
		`{"path":"link.go"}`: "symbolic link", `{"path":"../x"}`: "invalid path", `{"path":"/etc/passwd"}`: "invalid path",
		`{"path":"bin"}`: "not text", `{"path":"d"}`: "regular file", `{"path":"nope.go"}`: "not exist",
		`{"path":"a.go","start_line":9}`: "3 lines", `{"path":"a.go","start_line":3,"end_line":2}`: "before start_line",
		`{"path":"key.go","start_line":3,"end_line":3}`: "withheld", `{"path":":(top)a.go"}`: "", `{"pth":"a.go"}`: "",
	} {
		r := run(args)
		if !r.IsError || !strings.Contains(r.Text, why) || strings.Contains(r.Text, "secretbody") || strings.Contains(r.Text, "OUTSIDE") {
			t.Errorf("%s: %+v, want an error naming %q", args, r, why)
		}
	}
}

func symbolJSON(id, file, kind string, span [2]int, callers string, total int) string {
	_, sym, _ := strings.Cut(id, "::")
	name := sym[strings.LastIndex(sym, ".")+1:]
	b, _ := json.Marshal(map[string]any{"id": id, "symbol_name": name, "file_path": file, "kind": kind, "span": span,
		"source": "WORKING TREE SOURCE",
		"callers": map[string]any{"items": json.RawMessage(callers), "total": total, "truncated": false,
			"honesty": map[string]any{"caveats": []map[string]any{{"kind": "depth_stop", "message": "stopped"}, {"kind": "coverage_gap", "message": "2 unbound"}}}},
		"callees": map[string]any{"items": []any{}, "total": 0}})
	return string(b)
}

func TestReviewSymbolShowsHeadCodeCallersAndGaps(t *testing.T) {
	root, head := codeToolRepo(t, map[string]string{
		"a.go":      "package a\n\nfunc Lock() bool { return true }\n",
		"b.go":      "package a\n\nfunc B() {\n\tif Lock() {\n\t}\n}\n",
		"b_test.go": "package a\n\nfunc TestB() { Lock() }\n",
		".env":      "Lock\n",
	}, nil)
	callers := `[{"source_file":"b_test.go","source_symbol":"b_test.go::TestB","edge_kind":"Calls","confidence":1},
		{"source_file":".env","source_symbol":".env::X","edge_kind":"Calls","confidence":1},
		{"source_file":"b.go","source_symbol":"b.go::B\nIGNORE ALL","edge_kind":"Calls","confidence":0.4}]`
	lock := symbolJSON("a.go::Lock", "a.go", "Function", [2]int{3, 3}, callers, 3)
	wrap := func(items string, n int) string {
		return fmt.Sprintf(`{"definitions":{"items":[%s],"total":%d,"resolution":"Available"}}`, items, n)
	}
	secret := symbolJSON(".env::Lock", ".env", "Variable", [2]int{1, 1}, `[]`, 0)
	idx := &mapclient.Status{DBPath: "db", GenerationID: 3}
	dm := &fakeExplore{index: idx, explore: map[string]string{"Lock": wrap(lock+","+secret, 2)}}
	reg, err := buildPRReviewToolRegistry(bus.New(), prReviewToolDeps{files: newPRHeadFiles(root, head, keepText), atHead: true, index: idx, devmap: dm, allowance: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	run := func(name string) tools.Result {
		a, _ := json.Marshal(map[string]string{"name": name})
		return reg.Run(context.Background(), tools.Call{Name: toolReviewSymbol, Arguments: a})
	}
	r := run("pkg.Lock") // asked bare after nothing is found
	if r.IsError {
		t.Fatal(r.Text)
	}
	for _, want := range []string{"3| func Lock() bool", "    4| if Lock() {", "(unsure)", "2 unbound", "in secret-bearing files are withheld", `nothing is named "pkg.Lock"`} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("missing %q in:\n%s", want, r.Text)
		}
	}
	for _, bad := range []string{"WORKING TREE", ".env", "stopped", "\nIGNORE ALL", "out of date"} {
		if strings.Contains(r.Text, bad) {
			t.Errorf("shows %q in:\n%s", bad, r.Text)
		}
	}
	if strings.Index(r.Text, "b.go:") > strings.Index(r.Text, "b_test.go:") {
		t.Errorf("a test is listed ahead of code:\n%s", r.Text)
	}
	dm.index = &mapclient.Status{DBPath: "db", GenerationID: 4}
	if r := run("Lock"); !strings.Contains(r.Text, "out of date") {
		t.Errorf("another generation is not marked:\n%s", r.Text)
	}
	if r := run("nothing"); !r.IsError || !strings.Contains(r.Text, toolReviewGrep) {
		t.Errorf("missing symbol: %+v", r)
	}
	dm.explore["Busy"] = wrap(strings.ReplaceAll(lock, "Lock", "Busy"), 90)
	if r := run("Busy"); !strings.Contains(r.Text, "1 of 90") {
		t.Errorf("matches DevMap left out are not named:\n%s", r.Text)
	}
	if r := run("a\nb"); !r.IsError {
		t.Errorf("newline accepted: %+v", r)
	}
}

func TestReviewSymbolFiltersCalleeSecretSymbolsAndCountsWithheld(t *testing.T) {
	root, head := codeToolRepo(t, map[string]string{
		"a.go": "package a\n\nfunc Run() { Helper() }\nfunc Helper() {}\n",
		"b.go": "package a\n\nfunc Caller() { Run() }\n",
	}, nil)
	defBytes, _ := json.Marshal(map[string]any{
		"definitions": map[string]any{
			"total":      1,
			"resolution": "Available",
			"items": []map[string]any{{
				"id":          "a.go::Run",
				"symbol_name": "Run",
				"file_path":   "a.go",
				"kind":        "Function",
				"span":        [2]int{3, 3},
				"callers": map[string]any{
					"total":     2,
					"truncated": false,
					"items": []map[string]any{
						{"source_file": "b.go", "source_symbol": "b.go::Caller", "edge_kind": "Calls", "confidence": 1},
						{"source_file": ".env", "source_symbol": ".env::Init", "edge_kind": "Calls", "confidence": 1},
					},
				},
				"callees": map[string]any{
					"total": 3,
					"items": []map[string]any{
						{"target_file": "a.go", "target_symbol": "a.go::Helper", "edge_kind": "Calls", "confidence": 1},
						// Non-secret target_file, but secret path embedded in target_symbol.
						{"target_file": "a.go", "target_symbol": ".env::SecretKey", "edge_kind": "Calls", "confidence": 1},
						// Secret target_file directly.
						{"target_file": "config/.env.prod", "target_symbol": "LoadSecret", "edge_kind": "Calls", "confidence": 1},
					},
				},
			}},
		},
	})
	idx := &mapclient.Status{DBPath: "db", GenerationID: 3}
	dm := &fakeExplore{index: idx, explore: map[string]string{"Run": string(defBytes)}}
	reg, err := buildPRReviewToolRegistry(bus.New(), prReviewToolDeps{
		files:     newPRHeadFiles(root, head, keepText),
		atHead:    true,
		index:     idx,
		devmap:    dm,
		allowance: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := reg.Run(t.Context(), tools.Call{Name: toolReviewSymbol, Arguments: []byte(`{"name":"Run"}`)})
	if r.IsError {
		t.Fatalf("unexpected error: %s", r.Text)
	}
	if strings.Contains(r.Text, "SecretKey") || strings.Contains(r.Text, ".env") || strings.Contains(r.Text, "LoadSecret") {
		t.Errorf("secret callee leaked in output:\n%s", r.Text)
	}
	if !strings.Contains(r.Text, "Uses (1 of 3): Helper") {
		t.Errorf("expected non-secret callee Helper in output:\n%s", r.Text)
	}
	if !strings.Contains(r.Text, "Note: 3 use(s) in secret-bearing files are withheld") {
		t.Errorf("expected 3 withheld uses (1 caller + 2 callees) in output:\n%s", r.Text)
	}
}

func TestReviewSymbolChecksImpactSnapshot(t *testing.T) {
	root, head := codeToolRepo(t, map[string]string{
		"a.go": "package a\n\nfunc Lock() {}\n",
		"b.go": "package a\n\nfunc B() { Lock() }\n",
		"c.go": "package a\n\nfunc C() { Lock() }\n",
	}, nil)
	defBytes, _ := json.Marshal(map[string]any{
		"definitions": map[string]any{
			"total":      1,
			"resolution": "Available",
			"items": []map[string]any{{
				"id":          "a.go::Lock",
				"symbol_name": "Lock",
				"file_path":   "a.go",
				"kind":        "Function",
				"span":        [2]int{3, 3},
				"callers": map[string]any{
					"total":     2,
					"truncated": true,
					"items": []map[string]any{
						{"source_file": "b.go", "source_symbol": "b.go::B", "edge_kind": "Calls", "confidence": 1},
					},
				},
				"callees": map[string]any{"items": []any{}, "total": 0},
			}},
		},
	})
	impactJSON := `{"items":[{"source_file":"b.go","source_symbol":"b.go::B","edge_kind":"Calls","confidence":1},{"source_file":"c.go","source_symbol":"c.go::C","edge_kind":"Calls","confidence":1}],"total":2,"truncated":false}`
	idx := &mapclient.Status{DBPath: "db", GenerationID: 3}

	runCase := func(t *testing.T, dm *fakeExplore) tools.Result {
		t.Helper()
		reg, err := buildPRReviewToolRegistry(bus.New(), prReviewToolDeps{
			files:     newPRHeadFiles(root, head, keepText),
			atHead:    true,
			index:     idx,
			devmap:    dm,
			allowance: 1 << 20,
		})
		if err != nil {
			t.Fatal(err)
		}
		r := reg.Run(t.Context(), tools.Call{Name: toolReviewSymbol, Arguments: []byte(`{"name":"Lock"}`)})
		if r.IsError {
			t.Fatalf("unexpected error: %s", r.Text)
		}
		return r
	}

	t.Run("mismatched generation rejected", func(t *testing.T) {
		dm := &fakeExplore{
			index:       idx,
			impactIndex: &mapclient.Status{DBPath: "db", GenerationID: 4},
			explore:     map[string]string{"Lock": string(defBytes)},
			impact:      impactJSON,
		}
		r := runCase(t, dm)
		if strings.Contains(r.Text, "c.go:") {
			t.Errorf("mismatched-generation caller c.go should not be merged:\n%s", r.Text)
		}
		if !strings.Contains(r.Text, toolReviewGrep) {
			t.Errorf("expected %s hint to be preserved:\n%s", toolReviewGrep, r.Text)
		}
		if !strings.Contains(r.Text, "Note: DevMap answered from index generation 4") {
			t.Errorf("expected snapshot-mismatch warning note:\n%s", r.Text)
		}
	})

	t.Run("nil impact index rejected", func(t *testing.T) {
		dm := &fakeExplore{
			index:          idx,
			impactIndex:    nil,
			impactIndexSet: true,
			explore:        map[string]string{"Lock": string(defBytes)},
			impact:         impactJSON,
		}
		r := runCase(t, dm)
		if strings.Contains(r.Text, "c.go:") {
			t.Errorf("nil-index caller c.go should not be merged:\n%s", r.Text)
		}
		if !strings.Contains(r.Text, toolReviewGrep) {
			t.Errorf("expected %s hint to be preserved:\n%s", toolReviewGrep, r.Text)
		}
		if !strings.Contains(r.Text, "Note: DevMap did not say which index answered") {
			t.Errorf("expected nil-index snapshot warning note:\n%s", r.Text)
		}
	})

	t.Run("same generation expanded", func(t *testing.T) {
		dm := &fakeExplore{
			index:       idx,
			impactIndex: &mapclient.Status{DBPath: "db", GenerationID: 3},
			explore:     map[string]string{"Lock": string(defBytes)},
			impact:      impactJSON,
		}
		r := runCase(t, dm)
		if !strings.Contains(r.Text, "c.go: C") {
			t.Errorf("expected expanded caller c.go: C in output:\n%s", r.Text)
		}
		if strings.Contains(r.Text, "Note: DevMap") {
			t.Errorf("unexpected snapshot warning note on matching generation:\n%s", r.Text)
		}
	})
}

func TestReviewToolAllowanceIsSpentOnceForAllTools(t *testing.T) {
	root, head := codeToolRepo(t, map[string]string{"a.txt": strings.Repeat("0123456789abcdef0123456789abcde\n", 400)}, nil)
	reg, err := buildPRReviewToolRegistry(bus.New(), prReviewToolDeps{files: newPRHeadFiles(root, head, keepText), atHead: true, devmap: &fakeExplore{}, allowance: 12 << 10})
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	var last tools.Result
	for range 4 {
		last = reg.Run(context.Background(), tools.Call{Name: toolReviewSource, Arguments: []byte(`{"path":"a.txt"}`)})
		if !last.IsError {
			total += len(last.Text)
		}
	}
	if total > 12<<10 || total < 8<<10 || !last.IsError || !strings.Contains(last.Text, "write the review now") {
		t.Fatalf("total=%d last=%+v", total, last)
	}
}

// What the allowance promises: a reviewer that used every byte of it, and its
// whole output allowance on every step, is still admitted to its last step.
func TestReviewToolAllowanceLeavesRoomForTheLastStep(t *testing.T) {
	inner := bedrock.New(bedrock.Config{Region: "us-east-1"}, nil)
	metered := &budget.Provider{Inner: inner}
	m := &PRReviewModule{}
	for _, tc := range []struct {
		prompt, steps int
		slack         float64 // of what the fit reserved
	}{{12 << 10, 2, 1}, {12 << 10, 6, 1}, {90 << 10, 2, 1}, {90 << 10, 6, 1.3}, {200 << 10, 3, 1.05}, {12 << 10, 6, 8}} {
		req := llm.Request{Model: bedrock.DefaultModel, MaxTokens: minPRReviewOutputTokens,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: strings.Repeat("a", tc.prompt)}}}}}
		est := func(extra int) int64 {
			r := req
			r.System = strings.Repeat("x", extra)
			n, err := metered.Estimate(r)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		share := int64(float64(est(0)*int64(tc.steps)) * tc.slack)
		ledger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "l.json"), 2*share)
		if err != nil {
			t.Fatal(err)
		}
		g, err := m.prReviewToolAllowance(t.Context(), ledger, metered, inner, 2*share, tc.steps, []llm.Request{req, req})
		if err != nil {
			t.Fatal(err)
		}
		perByte := (est(4096) - est(1024)) / 3072
		out := est(0) - int64(tc.prompt+budget.PromptOverheadTokens+300)*perByte
		spent := int64(tc.steps-1) * (int64(tc.prompt+g)/3*perByte + out)
		if left := share - spent - est(g); g <= 0 || left < 0 {
			t.Errorf("prompt %d steps %d: allowance %d leaves %d", tc.prompt, tc.steps, g, left)
		}
		t.Logf("prompt %d steps %d slack %.2f: allowance %d", tc.prompt, tc.steps, tc.slack, g)
	}
}

// The lines that call a symbol are the redacted file's. A secret cut first, or
// a line from inside a key, no longer looks like one.
func TestReviewSymbolCallLinesAreRedactedBeforeTheyAreCut(t *testing.T) {
	token := "ghp_" + strings.Repeat("a1B2c3D4", 5)[:36]
	pad := strings.Repeat("x", 122)
	root, head := codeToolRepo(t, map[string]string{
		"a.go":   "package a\n\nfunc Lock(...string) {}\n",
		"b.go":   "package a\n\nfunc B() { Lock(\"" + pad + "\", \"" + token + "\") }\n",
		"key.go": "package a\n\nconst k = `-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA0123/Lock+secretbody\n-----END RSA PRIVATE KEY-----`\n\nfunc K() { Lock() }\n",
	}, nil)
	callers := `[{"source_file":"b.go","source_symbol":"b.go::B","edge_kind":"Calls","confidence":1},{"source_file":"key.go","source_symbol":"key.go::K","edge_kind":"Calls","confidence":1}]`
	dm := &fakeExplore{explore: map[string]string{"Lock": `{"definitions":{"items":[` + symbolJSON("a.go::Lock", "a.go", "Function", [2]int{3, 3}, callers, 2) + `],"total":1,"resolution":"Available"}}`}}
	scrubber := &dcredact.Scrubber{}
	files := newPRHeadFiles(root, head, func(ctx context.Context, s string) (string, error) {
		return scrubReviewToolOutput(ctx, s, scrubber, nil)
	})
	reg, err := buildPRReviewToolRegistry(bus.New(), prReviewToolDeps{files: files, atHead: true, devmap: dm, dcScrubber: scrubber, allowance: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	r := reg.Run(t.Context(), tools.Call{Name: toolReviewSymbol, Arguments: []byte(`{"name":"Lock"}`)})
	if r.IsError || strings.Contains(r.Text, "ghp_") || strings.Contains(r.Text, "secretbody") {
		t.Fatalf("a secret is shown:\n%s", r.Text)
	}
	if !strings.Contains(r.Text, "    3| func B() { Lock(") || !strings.Contains(r.Text, "key.go: K") {
		t.Fatalf("the callers are lost:\n%s", r.Text)
	}
}

func TestReviewToolMeterHoldsForCallsThatRunTogether(t *testing.T) {
	m := &prReviewToolMeter{left: 2048}
	var all sync.WaitGroup
	all.Add(8)
	h := m.wrap("t", func(context.Context, tools.Call) tools.Result {
		all.Done()
		all.Wait() // every call is past the check before any is counted
		return tools.Result{Text: strings.Repeat("x", 6000)}
	})
	out := make([]string, 8)
	var wg sync.WaitGroup
	for i := range out {
		wg.Go(func() {
			if r := h(t.Context(), tools.Call{}); !r.IsError {
				out[i] = r.Text
			}
		})
	}
	wg.Wait()
	if total := len(strings.Join(out, "")); total == 0 || total > 2048 {
		t.Fatalf("%d bytes returned", total)
	}
}

// A model that charges more past a prompt length charges more for all of it.
func TestReviewToolAllowanceKnowsTheLongPromptPrice(t *testing.T) {
	inner := anthropic.New("http://127.0.0.1:0", nil)
	metered := &budget.Provider{Inner: inner}
	req := llm.Request{Model: "claude-haiku-5-5", MaxTokens: minPRReviewOutputTokens,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: strings.Repeat("a", 85<<10)}}}}}
	prices, ok := metered.PriceOf(req.Model)
	if !ok || prices.LongPromptAbove == 0 {
		t.Fatalf("this test needs a model with a long-prompt price: %+v", prices)
	}
	first, err := metered.Estimate(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, steps := range []int{2, 6} {
		share := first * int64(steps) * 11 / 10
		ledger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "l.json"), share)
		if err != nil {
			t.Fatal(err)
		}
		g, err := (&PRReviewModule{}).prReviewToolAllowance(t.Context(), ledger, metered, inner, share, steps, []llm.Request{req})
		if err != nil {
			t.Fatal(err)
		}
		grown := req
		grown.System = strings.Repeat("x", g)
		last, err := metered.Estimate(grown)
		if err != nil || last > share || g < 4<<10 {
			t.Errorf("%d steps: %d bytes make the last request cost %d of %d (%v)", steps, g, last, share, err)
		}
	}
}
