package devcouncil

import (
	"encoding/json"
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
			q, err := extendedCodeQueryFor(tc.args)
			if err != nil {
				t.Fatalf("extendedCodeQueryFor(%s): %v", tc.name, err)
			}
			cli, stdin, err := devmap.ExtendedQueryArgs(q)
			if err != nil {
				t.Fatalf("ExtendedQueryArgs(%s): %v", tc.name, err)
			}
			if len(cli) == 0 || cli[0] != tc.wantFirst {
				t.Fatalf("cli[0] = %q, want %q (all=%q)", cli, tc.wantFirst, cli)
			}
			if !strings.Contains(strings.Join(cli, " "), tc.wantHas) {
				t.Fatalf("cli %q missing %q", cli, tc.wantHas)
			}
			if tc.args.Kind == "preview" && string(stdin) != tc.args.Content {
				t.Fatalf("preview stdin = %q, want %q", stdin, tc.args.Content)
			}
		})
	}
}
