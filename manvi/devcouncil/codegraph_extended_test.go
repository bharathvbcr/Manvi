package devcouncil

import (
	"encoding/json"
	"slices"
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

func TestCodeQueryForArgsValidatesAll9ExtendedKinds(t *testing.T) {
	cases := []struct {
		name     string
		args     codeQueryArgs
		wantKind devmap.QueryKind
	}{
		{"blast", codeQueryArgs{Kind: "blast", Since: "HEAD~1", Depth: 2}, devmap.QueryBlast},
		{"suspects", codeQueryArgs{Kind: "suspects", Query: "Foo", Since: "HEAD~2"}, devmap.QuerySuspects},
		{"skeleton", codeQueryArgs{Kind: "skeleton", File: "a.go"}, devmap.QuerySkeleton},
		{"literals", codeQueryArgs{Kind: "literals", Query: "--flag", Exact: true}, devmap.QueryLiterals},
		{"doc_drift", codeQueryArgs{Kind: "doc_drift", Targets: []string{"README.md"}}, devmap.QueryDocDrift},
		{"routes", codeQueryArgs{Kind: "routes", Filter: "/v1"}, devmap.QueryRoutes},
		{"api_impact", codeQueryArgs{Kind: "api_impact", Route: "GET /v1"}, devmap.QueryAPIImpact},
		{"cypher", codeQueryArgs{Kind: "cypher", Query: "MATCH (a)-[:calls]->(b) RETURN a, b", Limit: 5}, devmap.QueryCypher},
		{"preview", codeQueryArgs{Kind: "preview", File: "a.go", Content: "package a\n"}, devmap.QueryPreview},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := codeQueryForArgs(tc.args)
			if err != nil {
				t.Fatalf("codeQueryForArgs(%s): %v", tc.name, err)
			}
			if q.Kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", q.Kind, tc.wantKind)
			}
			if q.Budget != codeDefaultBudget {
				t.Fatalf("budget = %d, want default %d", q.Budget, codeDefaultBudget)
			}
			if tc.args.Kind == "preview" && q.Content != tc.args.Content {
				t.Fatalf("preview content = %q, want %q", q.Content, tc.args.Content)
			}
		})
	}
}
