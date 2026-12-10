package devcouncil

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func TestCodeToolSplitIntoCoreAndAdvanced(t *testing.T) {
	r := &Registry{session: &Session{}}
	coreTool := r.codeTool()
	if !coreTool.ReadOnly || !coreTool.Batchable {
		t.Fatalf("devcouncil_code must be ReadOnly and Batchable: %+v", coreTool)
	}
	var coreSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(coreTool.Schema.InputSchema, &coreSchema); err != nil {
		t.Fatalf("unmarshal core code tool schema: %v", err)
	}
	if len(coreSchema.Properties) != 6 {
		t.Errorf("devcouncil_code has %d properties, want 6: %v", len(coreSchema.Properties), coreSchema.Properties)
	}
	var coreKind struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(coreSchema.Properties["kind"], &coreKind); err != nil {
		t.Fatalf("unmarshal core kind enum: %v", err)
	}
	wantCore := []string{"explore", "impact", "trace", "affected", "ask_evidence"}
	if !slices.Equal(coreKind.Enum, wantCore) {
		t.Errorf("devcouncil_code enum = %v, want %v", coreKind.Enum, wantCore)
	}
	marshalledCore, err := json.Marshal(coreTool.Schema)
	if err != nil {
		t.Fatalf("marshal core schema: %v", err)
	}
	if len(marshalledCore) >= 2379/2 {
		t.Errorf("devcouncil_code schema size = %d bytes, want < %d bytes (half of 2,379)", len(marshalledCore), 2379/2)
	}

	advTool := r.codeAdvancedTool()
	if !advTool.ReadOnly || !advTool.Batchable || !advTool.Extended {
		t.Fatalf("devcouncil_code_advanced must be ReadOnly, Batchable, and Extended: %+v", advTool)
	}
	var advSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(advTool.Schema.InputSchema, &advSchema); err != nil {
		t.Fatalf("unmarshal advanced code tool schema: %v", err)
	}
	if _, hasIncludeExempt := advSchema.Properties["include_exempt"]; !hasIncludeExempt {
		t.Error("devcouncil_code_advanced schema missing include_exempt property for kind=dead")
	}
	var advKind struct {
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(advSchema.Properties["kind"], &advKind); err != nil {
		t.Fatalf("unmarshal advanced kind enum: %v", err)
	}
	wantAdv := []string{
		"blast", "suspects", "skeleton", "literals", "doc_drift",
		"routes", "api_impact", "cypher", "preview", "dead",
	}
	if !slices.Equal(advKind.Enum, wantAdv) {
		t.Errorf("devcouncil_code_advanced enum = %v, want %v", advKind.Enum, wantAdv)
	}

	// navigationTools registers only devcouncil_code and devcouncil_code_advanced (zero legacy tools).
	nav := r.navigationTools()
	if len(nav) != 2 || nav[0].Schema.Name != "devcouncil_code" || nav[1].Schema.Name != "devcouncil_code_advanced" {
		t.Errorf("navigationTools() = %d tools, want only [devcouncil_code, devcouncil_code_advanced]", len(nav))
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
