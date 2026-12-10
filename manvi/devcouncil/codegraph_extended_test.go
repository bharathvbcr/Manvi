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
	coreTool := r.codeTool()
	extTool := r.codeExtendedTool()

	var coreSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(coreTool.Schema.InputSchema, &coreSchema); err != nil {
		t.Fatalf("unmarshal core code tool schema: %v", err)
	}
	if len(coreSchema.Properties) != 6 {
		t.Errorf("devcouncil_code has %d parameters, want 6: %v", len(coreSchema.Properties), coreSchema.Properties)
	}

	var coreKind struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(coreSchema.Properties["kind"], &coreKind); err != nil {
		t.Fatalf("unmarshal core kind enum: %v", err)
	}
	wantCore := []string{"explore", "impact", "trace", "affected", "ask_evidence"}
	for _, k := range wantCore {
		if !slices.Contains(coreKind.Enum, k) {
			t.Errorf("devcouncil_code schema missing kind %q (got %v)", k, coreKind.Enum)
		}
	}
	if len(coreKind.Enum) != len(wantCore) {
		t.Errorf("devcouncil_code enum has %d kinds, want %d: %v", len(coreKind.Enum), len(wantCore), coreKind.Enum)
	}

	// Core schema size must drop by more than half from the 2,379-byte monolithic schema.
	coreSchemaBytes := len(coreTool.Schema.Description) + len(coreTool.Schema.InputSchema)
	if coreSchemaBytes >= 2379/2 {
		t.Errorf("devcouncil_code schema size = %d bytes, want < %d bytes", coreSchemaBytes, 2379/2)
	}

	if !extTool.Extended {
		t.Error("devcouncil_code_extended must be Extended")
	}
	var extSchema struct {
		Properties struct {
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(extTool.Schema.InputSchema, &extSchema); err != nil {
		t.Fatalf("unmarshal extended code tool schema: %v", err)
	}
	wantExt := []string{
		"blast", "suspects", "skeleton", "literals", "doc_drift",
		"routes", "api_impact", "cypher", "preview",
	}
	for _, k := range wantExt {
		if !slices.Contains(extSchema.Properties.Kind.Enum, k) {
			t.Errorf("devcouncil_code_extended schema missing kind %q (got %v)", k, extSchema.Properties.Kind.Enum)
		}
	}
	if len(extSchema.Properties.Kind.Enum) != len(wantExt) {
		t.Errorf("devcouncil_code_extended enum has %d kinds, want %d: %v", len(extSchema.Properties.Kind.Enum), len(wantExt), extSchema.Properties.Kind.Enum)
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
