package devcouncil

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func TestCodeGraphToolsExpose14SinglePurposeOps(t *testing.T) {
	r := &Registry{deps: Deps{Map: &devmap.Client{}}, session: &Session{}}
	ops := r.codeGraphTools()
	byName := map[string]int{}
	coreNavBytes := 0
	for _, tl := range ops {
		byName[tl.Schema.Name] = len(tl.Schema.Name) + len(tl.Schema.Description) + len(tl.Schema.InputSchema)
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(tl.Schema.InputSchema, &schema); err != nil {
			t.Fatalf("unmarshal %s schema: %v", tl.Schema.Name, err)
		}
		if _, hasKind := schema.Properties["kind"]; hasKind {
			t.Errorf("%s exposes a multiplexer 'kind' property", tl.Schema.Name)
		}
		isCoreOp := tl.Schema.Name == "devcouncil_code_explore" || tl.Schema.Name == "devcouncil_code_impact"
		if isCoreOp && tl.Extended {
			t.Errorf("%s must be core when Map != nil", tl.Schema.Name)
		}
		if !isCoreOp && !tl.Extended {
			t.Errorf("%s must be Extended in GroupNav", tl.Schema.Name)
		}
		if isCoreOp {
			coreNavBytes += byName[tl.Schema.Name]
		}
	}
	want := []string{
		"devcouncil_code_explore", "devcouncil_code_impact", "devcouncil_code_trace",
		"devcouncil_code_affected", "devcouncil_code_ask_evidence", "devcouncil_code_blast",
		"devcouncil_code_suspects", "devcouncil_code_skeleton", "devcouncil_code_literals",
		"devcouncil_code_doc_drift", "devcouncil_code_routes", "devcouncil_code_api_impact",
		"devcouncil_code_cypher", "devcouncil_code_preview",
	}
	if len(ops) != len(want) {
		t.Fatalf("codeGraphTools returned %d tools, want %d", len(ops), len(want))
	}
	for _, name := range want {
		if _, ok := byName[name]; !ok {
			t.Errorf("missing single-purpose code graph tool %q", name)
		}
	}
	// Baseline monolithic devcouncil_code schema was 2,379 bytes; core explore+impact must be >60% smaller (<951 bytes).
	if coreNavBytes >= 951 {
		t.Errorf("core navigation schema size = %d bytes, want < 951 bytes (>60%% reduction from 2379)", coreNavBytes)
	}

	// ask_evidence validates cleanly through codeQueryFor.
	q, err := codeQueryFor("ask_evidence", "how does auth work", "", nil, 0, 0)
	if err != nil || q.Kind != devmap.QueryAskEvidence {
		t.Fatalf("codeQueryFor(ask_evidence) = (%+v, %v)", q, err)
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
		{"suspects", codeQueryArgs{Kind: "suspects", Query: "Foo", Since: "HEAD~2"}, "suspects", "Foo"},
		{"skeleton", codeQueryArgs{Kind: "skeleton", File: "a.go"}, "skeleton", "a.go"},
		{"literals", codeQueryArgs{Kind: "literals", Query: "--flag", Exact: true}, "literals", "--exact"},
		{"doc_drift", codeQueryArgs{Kind: "doc_drift", Targets: []string{"README.md"}}, "doc-drift", "README.md"},
		{"routes", codeQueryArgs{Kind: "routes", Filter: "/v1"}, "routes", "--filter"},
		{"api_impact", codeQueryArgs{Kind: "api_impact", Route: "GET /v1"}, "api-impact", "GET /v1"},
		{"cypher", codeQueryArgs{Kind: "cypher", Query: "MATCH (a)-[:calls]->(b) RETURN a, b", Limit: 5}, "cypher", "--limit"},
		{"preview", codeQueryArgs{Kind: "preview", File: "a.go", Content: "package a\n"}, "preview", "--content"},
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
