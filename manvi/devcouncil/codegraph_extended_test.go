package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func TestCodeToolAdvertisesAll14DevmapKinds(t *testing.T) {
	r := &Registry{session: &Session{}}
	tl := r.codeTool()
	var schema struct {
		Properties struct {
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
			Depth struct {
				Description string `json:"description"`
			} `json:"depth"`
			Budget struct {
				Description string `json:"description"`
			} `json:"budget"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(tl.Schema.InputSchema, &schema); err != nil {
		t.Fatalf("unmarshal code tool schema: %v", err)
	}
	want := []string{
		"explore", "impact", "trace", "affected", "ask_evidence",
		"blast", "suspects", "skeleton", "literals", "doc_drift",
		"routes", "api_impact", "cypher", "preview",
	}
	for _, k := range want {
		if !slices.Contains(schema.Properties.Kind.Enum, k) {
			t.Errorf("devcouncil_code schema missing kind %q (got %v)", k, schema.Properties.Kind.Enum)
		}
	}
	if len(schema.Properties.Kind.Enum) != len(want) {
		t.Errorf("devcouncil_code enum has %d kinds, want %d: %v", len(schema.Properties.Kind.Enum), len(want), schema.Properties.Kind.Enum)
	}
	wantDepthDesc := "walk depth, default 2 (explore, impact, trace, affected, blast, suspects)"
	if schema.Properties.Depth.Description != wantDepthDesc {
		t.Errorf("depth description = %q, want %q", schema.Properties.Depth.Description, wantDepthDesc)
	}
	wantBudgetDesc := "token budget, default 3000 (explore, impact, trace, affected, ask_evidence, skeleton, literals, doc_drift, preview)"
	if schema.Properties.Budget.Description != wantBudgetDesc {
		t.Errorf("budget description = %q, want %q", schema.Properties.Budget.Description, wantBudgetDesc)
	}

	// ask_evidence validates cleanly through codeQueryFor with depth 0, and rejects non-zero depth.
	q, err := codeQueryFor("ask_evidence", "how does auth work", "", nil, 0, 0)
	if err != nil || q.Kind != devmap.QueryAskEvidence {
		t.Fatalf("codeQueryFor(ask_evidence) = (%+v, %v)", q, err)
	}
	if _, err := codeQueryFor("ask_evidence", "how does auth work", "", nil, 2, 0); err == nil {
		t.Fatalf("codeQueryFor(ask_evidence, depth=2) succeeded, want error")
	}
}

func TestExtendedCodeArgsValidatesAndBuildsAll9ExtendedKinds(t *testing.T) {
	cases := []struct {
		name      string
		args      codeQueryArgs
		wantFirst string
		wantHas   string
	}{
		{"blast", codeQueryArgs{Kind: "blast", Since: "HEAD~1", Depth: 2}, "blast", "--since"},
		{"suspects", codeQueryArgs{Kind: "suspects", Query: "Foo", Since: "HEAD~2"}, "suspects", "--depth 2"},
		{"skeleton", codeQueryArgs{Kind: "skeleton", File: "a.go"}, "skeleton", "--budget 3000"},
		{"literals", codeQueryArgs{Kind: "literals", Query: "--flag", Exact: true}, "literals", "--exact"},
		{"doc_drift", codeQueryArgs{Kind: "doc_drift", Targets: []string{"README.md"}}, "doc-drift", "--budget 3000"},
		{"routes", codeQueryArgs{Kind: "routes", Filter: "/v1"}, "routes", "--filter"},
		{"api_impact", codeQueryArgs{Kind: "api_impact", Route: "GET /v1"}, "api-impact", "GET /v1"},
		{"cypher", codeQueryArgs{Kind: "cypher", Query: "MATCH (a)-[:calls]->(b) RETURN a, b", Limit: 5}, "cypher", "--limit"},
		{"preview", codeQueryArgs{Kind: "preview", File: "a.go", Content: "package a\n"}, "preview", "--budget 3000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, stdin, err := extendedCodeArgs("/repo", tc.args)
			if err != nil {
				t.Fatalf("extendedCodeArgs(%s): %v", tc.name, err)
			}
			if len(cli) == 0 || cli[0] != tc.wantFirst {
				t.Fatalf("cli[0] = %q, want %q (all=%q)", cli, tc.wantFirst, cli)
			}
			if !strings.Contains(strings.Join(cli, " "), tc.wantHas) {
				t.Fatalf("cli %q missing %q", cli, tc.wantHas)
			}
			if tc.args.Kind == "preview" && stdin != tc.args.Content {
				t.Fatalf("preview stdin = %q, want %q", stdin, tc.args.Content)
			}
		})
	}
}

func TestExtendedCodeArgsPerKindBounds(t *testing.T) {
	baseArgs := map[string]codeQueryArgs{
		"blast":      {Kind: "blast", Since: "HEAD~1"},
		"suspects":   {Kind: "suspects", Query: "panic", Since: "HEAD~1"},
		"skeleton":   {Kind: "skeleton", File: "a.go"},
		"literals":   {Kind: "literals", Query: "secret"},
		"doc_drift":  {Kind: "doc_drift", Targets: []string{"README.md"}},
		"routes":     {Kind: "routes"},
		"api_impact": {Kind: "api_impact", Route: "GET /v1"},
		"cypher":     {Kind: "cypher", Query: "MATCH (n) RETURN n"},
		"preview":    {Kind: "preview", File: "a.go", Content: "package a\n"},
	}
	depthSupported := map[string]bool{"blast": true, "suspects": true}
	budgetSupported := map[string]bool{"skeleton": true, "literals": true, "doc_drift": true, "preview": true}

	for kind, base := range baseArgs {
		t.Run(kind, func(t *testing.T) {
			// Default flags on zero depth/budget.
			cli, _, err := extendedCodeArgs("/repo", base)
			if err != nil {
				t.Fatalf("default extendedCodeArgs(%s): %v", kind, err)
			}
			joined := strings.Join(cli, " ")
			if depthSupported[kind] {
				if !strings.Contains(joined, "--depth 2") {
					t.Errorf("%s default cli missing --depth 2: %q", kind, joined)
				}
			} else if strings.Contains(joined, "--depth") {
				t.Errorf("%s default cli must not include --depth: %q", kind, joined)
			}
			if budgetSupported[kind] {
				if !strings.Contains(joined, "--budget 3000") {
					t.Errorf("%s default cli missing --budget 3000: %q", kind, joined)
				}
			} else if strings.Contains(joined, "--budget") {
				t.Errorf("%s default cli must not include --budget: %q", kind, joined)
			}

			// Non-zero depth check.
			withDepth := base
			withDepth.Depth = 3
			cli, _, err = extendedCodeArgs("/repo", withDepth)
			if depthSupported[kind] {
				if err != nil || !strings.Contains(strings.Join(cli, " "), "--depth 3") {
					t.Errorf("%s with depth=3: cli=%q err=%v", kind, cli, err)
				}
			} else if err == nil {
				t.Errorf("%s with depth=3 succeeded, want rejection", kind)
			}

			// Non-zero budget check.
			withBudget := base
			withBudget.Budget = 1500
			cli, _, err = extendedCodeArgs("/repo", withBudget)
			if budgetSupported[kind] {
				if err != nil || !strings.Contains(strings.Join(cli, " "), "--budget 1500") {
					t.Errorf("%s with budget=1500: cli=%q err=%v", kind, cli, err)
				}
			} else if err == nil {
				t.Errorf("%s with budget=1500 succeeded, want rejection", kind)
			}
		})
	}
}

func TestWithholdGraphSourcesSkeletonInheritance(t *testing.T) {
	t.Run("readable parent file preserves child signatures", func(t *testing.T) {
		raw := []byte(`{"file":"src/auth.go","presence":"Indexed","items":[{"qualified_name":"auth.Login","kind":"Function","start_line":1,"end_line":10,"signature":"func Login(user string) error"}],"shown":1,"total":1,"truncated":false}`)
		out, withheld, err := withholdGraphSources(raw, refuseSecretsDir)
		if err != nil {
			t.Fatal(err)
		}
		if withheld.total() != 0 {
			t.Errorf("withheld = %+v, want 0: %s", withheld, out)
		}
		if !strings.Contains(string(out), `"signature":"func Login(user string) error"`) {
			t.Errorf("readable skeleton signature was stripped: %s", out)
		}
	})

	t.Run("refused parent file withholds child signatures", func(t *testing.T) {
		raw := []byte(`{"file":"secrets/auth.go","presence":"Indexed","items":[{"qualified_name":"auth.Secret","kind":"Function","start_line":1,"end_line":10,"signature":"func Secret() string"}],"shown":1,"total":1,"truncated":false}`)
		out, withheld, err := withholdGraphSources(raw, refuseSecretsDir)
		if err != nil {
			t.Fatal(err)
		}
		if withheld.excerpts != 1 {
			t.Errorf("withheld.excerpts = %d, want 1: %s", withheld.excerpts, out)
		}
		if strings.Contains(string(out), "func Secret()") {
			t.Errorf("refused skeleton signature leaked: %s", out)
		}
		if !strings.Contains(string(out), `"withheld":"path.secret_read"`) {
			t.Errorf("expected refusal marker in output: %s", out)
		}
	})

	t.Run("pathless skeleton fails closed", func(t *testing.T) {
		raw := []byte(`{"presence":"Indexed","items":[{"qualified_name":"auth.Unknown","signature":"func Unknown()"}]}`)
		out, withheld, err := withholdGraphSources(raw, refuseSecretsDir)
		if err != nil {
			t.Fatal(err)
		}
		if withheld.excerpts != 1 {
			t.Errorf("withheld.excerpts = %d, want 1: %s", withheld.excerpts, out)
		}
		if strings.Contains(string(out), "func Unknown()") {
			t.Errorf("pathless signature leaked: %s", out)
		}
		if !strings.Contains(string(out), `"withheld":"source not attributable to a file"`) {
			t.Errorf("expected unattributable marker in output: %s", out)
		}
	})

	t.Run("child path overrides readable parent path for itself and descendants", func(t *testing.T) {
		raw := []byte(`{"file":"src/public.go","items":[` +
			`{"qualified_name":"pub.OK","signature":"func OK()"},` +
			`{"file_path":"secrets/vault.go","signature":"func Vault()","nested":{"signature":"func NestedSecret()"}}` +
			`]}`)
		out, withheld, err := withholdGraphSources(raw, refuseSecretsDir)
		if err != nil {
			t.Fatal(err)
		}
		if withheld.excerpts != 2 {
			t.Errorf("withheld.excerpts = %d, want 2: %s", withheld.excerpts, out)
		}
		text := string(out)
		if !strings.Contains(text, `"signature":"func OK()"`) {
			t.Errorf("readable sibling signature was stripped: %s", text)
		}
		if strings.Contains(text, "func Vault()") || strings.Contains(text, "func NestedSecret()") {
			t.Errorf("refused child or descendant signature leaked: %s", text)
		}
	})
}

func TestValidateExtendedStatus(t *testing.T) {
	ready := func() *devmap.Status {
		return &devmap.Status{
			HostContractVersion: 1,
			SchemaRelation:      "current",
			ReaderReady:         true,
			QueryReady:          true,
			DBPath:              "/tmp/index.db",
			GenerationID:        7,
			Capabilities:        map[string]any{"explore": true},
		}
	}

	if err := validateExtendedStatus(ready(), "skeleton"); err != nil {
		t.Fatalf("ready status with absent capability rejected: %v", err)
	}
	withCapTrue := ready()
	withCapTrue.Capabilities["skeleton"] = true
	if err := validateExtendedStatus(withCapTrue, "skeleton"); err != nil {
		t.Fatalf("ready status with capability=true rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*devmap.Status)
		nilSt  bool
	}{
		{"nil status", nil, true},
		{"wrong contract version", func(s *devmap.Status) { s.HostContractVersion = 2 }, false},
		{"reader not ready", func(s *devmap.Status) { s.ReaderReady = false }, false},
		{"query not ready", func(s *devmap.Status) { s.QueryReady = false }, false},
		{"empty db path", func(s *devmap.Status) { s.DBPath = "   " }, false},
		{"non-positive generation", func(s *devmap.Status) { s.GenerationID = 0 }, false},
		{"capability explicitly false", func(s *devmap.Status) { s.Capabilities["skeleton"] = false }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var st *devmap.Status
			if !tc.nilSt {
				st = ready()
				tc.mutate(st)
			}
			if err := validateExtendedStatus(st, "skeleton"); err == nil {
				t.Errorf("validateExtendedStatus(%s) = nil, want error", tc.name)
			}
		})
	}
}

func TestRunExtendedCodeCLIReadinessAndGenerationChecks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the devmap stand-in is a #!/bin/sh script, which Windows cannot launch as a program")
	}

	makeFakeDevmap := func(t *testing.T, status1, status2, subcmdOut string) (*devmap.Client, string) {
		t.Helper()
		dir := t.TempDir()
		callsFile := filepath.Join(dir, "calls")
		countFile := filepath.Join(dir, "status_count")
		s1File := filepath.Join(dir, "status1.json")
		s2File := filepath.Join(dir, "status2.json")
		outFile := filepath.Join(dir, "out.json")
		for path, content := range map[string]string{
			s1File:  status1,
			s2File:  status2,
			outFile: subcmdOut,
		} {
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		script := "#!/bin/sh\n" +
			"sub=\"$1\"\n" +
			"if [ \"$1\" = \"--root\" ]; then sub=\"$3\"; fi\n" +
			"if [ \"$sub\" = \"--json\" ]; then sub=\"$2\"; fi\n" +
			"echo \"$sub\" >> " + callsFile + "\n" +
			"case \"$sub\" in\n" +
			"  status)\n" +
			"    if [ -f " + countFile + " ]; then\n" +
			"      cat " + s2File + "\n" +
			"    else\n" +
			"      touch " + countFile + "\n" +
			"      cat " + s1File + "\n" +
			"    fi\n" +
			"    ;;\n" +
			"  skeleton)\n" +
			"    cat " + outFile + "\n" +
			"    ;;\n" +
			"  *) echo 'unexpected subcommand' >&2; exit 1;;\n" +
			"esac\n"
		bin := filepath.Join(dir, "devmap")
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test stand-in binary
			t.Fatal(err)
		}
		return devmap.New(bin, dir), callsFile
	}

	readyStatus := func(db string, gen int, extraCap string) string {
		caps := `"explore":true`
		if extraCap != "" {
			caps += "," + extraCap
		}
		return `{"host_contract_version":1,"schema_version":29,"expected_schema_version":29,` +
			`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"` + db + `",` +
			`"generation_id":` + string(rune('0'+gen)) + `,"is_fresh":true,"capabilities":{` + caps + `}}`
	}

	skeletonOut := `{"file":"a.go","presence":"Indexed","items":[],"shown":0,"total":0,"truncated":false}`

	t.Run("rejects unready pre-query status without running subcommand", func(t *testing.T) {
		unready := `{"host_contract_version":1,"schema_relation":"current","reader_ready":true,"query_ready":false,"db_path":"db","generation_id":4,"capabilities":{"explore":true}}`
		client, callsFile := makeFakeDevmap(t, unready, unready, skeletonOut)
		_, err := runExtendedCodeCLI(context.Background(), client, "skeleton", []string{"skeleton", "--root", client.Root, "--json", "--budget", "3000", "a.go"}, "")
		if err == nil {
			t.Fatal("expected error for unready status, got nil")
		}
		calls, _ := os.ReadFile(callsFile)
		if strings.Contains(string(calls), "skeleton") {
			t.Errorf("subcommand ran despite unready status; calls=%q", calls)
		}
	})

	t.Run("rejects explicitly disabled capability without running subcommand", func(t *testing.T) {
		disabled := readyStatus("db", 4, `"skeleton":false`)
		client, callsFile := makeFakeDevmap(t, disabled, disabled, skeletonOut)
		_, err := runExtendedCodeCLI(context.Background(), client, "skeleton", []string{"skeleton", "--root", client.Root, "--json", "--budget", "3000", "a.go"}, "")
		if err == nil {
			t.Fatal("expected error for disabled capability, got nil")
		}
		calls, _ := os.ReadFile(callsFile)
		if strings.Contains(string(calls), "skeleton") {
			t.Errorf("subcommand ran despite disabled capability; calls=%q", calls)
		}
	})

	t.Run("rejects mid-query generation change", func(t *testing.T) {
		client, _ := makeFakeDevmap(t, readyStatus("db", 4, ""), readyStatus("db", 5, ""), skeletonOut)
		_, err := runExtendedCodeCLI(context.Background(), client, "skeleton", []string{"skeleton", "--root", client.Root, "--json", "--budget", "3000", "a.go"}, "")
		if err == nil || !strings.Contains(err.Error(), "changed during") {
			t.Fatalf("err = %v, want index-changed error", err)
		}
	})

	t.Run("rejects mid-query DBPath change", func(t *testing.T) {
		client, _ := makeFakeDevmap(t, readyStatus("db-a", 4, ""), readyStatus("db-b", 4, ""), skeletonOut)
		_, err := runExtendedCodeCLI(context.Background(), client, "skeleton", []string{"skeleton", "--root", client.Root, "--json", "--budget", "3000", "a.go"}, "")
		if err == nil || !strings.Contains(err.Error(), "changed during") {
			t.Fatalf("err = %v, want index-changed error", err)
		}
	})

	t.Run("succeeds with ready status and absent capability key", func(t *testing.T) {
		st := readyStatus("db", 4, "")
		client, _ := makeFakeDevmap(t, st, st, skeletonOut)
		res, err := runExtendedCodeCLI(context.Background(), client, "skeleton", []string{"skeleton", "--root", client.Root, "--json", "--budget", "3000", "a.go"}, "")
		if err != nil {
			t.Fatalf("runExtendedCodeCLI failed: %v", err)
		}
		if res.Index == nil || res.Index.GenerationID != 4 {
			t.Fatalf("res.Index = %+v, want GenerationID=4", res.Index)
		}
		if string(res.Data) != skeletonOut {
			t.Fatalf("res.Data = %s, want %s", res.Data, skeletonOut)
		}
	})
}
