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
	wantCore := []string{"explore", "impact", "trace", "affected", "ask_evidence", "access", "writers"}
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

	// ask_evidence, access, and writers validate cleanly through codeQueryFor.
	q, err := codeQueryFor("ask_evidence", "how does auth work", "", nil, 0, 0)
	if err != nil || q.Kind != devmap.QueryAskEvidence {
		t.Fatalf("codeQueryFor(ask_evidence) = (%+v, %v)", q, err)
	}
	if qAcc, err := codeQueryFor("access", "pkg/a.go::Update", "", nil, 2, 0); err != nil || qAcc.Kind != devmap.QueryAccess {
		t.Fatalf("codeQueryFor(access) = (%+v, %v)", qAcc, err)
	}
	if qWrt, err := codeQueryFor("writers", "pkg/state.go::State.count", "", nil, 2, 0); err != nil || qWrt.Kind != devmap.QueryWriters {
		t.Fatalf("codeQueryFor(writers) = (%+v, %v)", qWrt, err)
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
