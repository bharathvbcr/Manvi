package devcouncil

import (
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
		"routes", "api_impact", "cypher", "preview", "access", "writers",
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
		{"access", codeQueryArgs{Kind: "access", Query: "pkg/a.go::Counter", Depth: 2}, "access", "pkg/a.go::Counter"},
		{"writers", codeQueryArgs{Kind: "writers", Query: "pkg/a.go::Counter", Limit: 10}, "writers", "--limit"},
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

func TestWithholdGraphSourcesRedactsPreviewWas(t *testing.T) {
	raw := []byte(`{"file_path":"secrets/vault.go","symbols":[` +
		`{"file_path":"secrets/vault.go","symbol_name":"Open","qualified_name":"secrets/vault.go::Open","kind":"Function","change":"SignatureChanged","was":"func Open(secret string)","now":"func Open(next string)"},` +
		`{"file_path":"src/public.go","symbol_name":"Pub","qualified_name":"src/public.go::Pub","kind":"Function","change":"SignatureChanged","was":"func Pub(a int)","now":"func Pub(b int)"}` +
		`]}`)
	out, withheld, err := withholdGraphSources(raw, refuseSecretsDir)
	if err != nil {
		t.Fatal(err)
	}
	if withheld.excerpts != 1 {
		t.Fatalf("withheld.excerpts = %d, want 1: %s", withheld.excerpts, out)
	}
	text := string(out)
	if strings.Contains(text, "func Open(secret string)") {
		t.Errorf("refused preview `was` leaked: %s", text)
	}
	if !strings.Contains(text, `"withheld":"path.secret_read"`) {
		t.Errorf("expected refusal marker in preview output: %s", text)
	}
	if !strings.Contains(text, `"was":"func Pub(a int)"`) {
		t.Errorf("allowed preview `was` was stripped: %s", text)
	}
}

func TestCodeQueryLoadsStatusKeyContractAndFallsBack(t *testing.T) {
	t.Run("status-published keys gate future fields automatically", func(t *testing.T) {
		f := newFixture(t)
		s := newStubIndex(t, f, 4, true)
		s.set(t, "status", `{"host_contract_version":2,"schema_version":19,"expected_schema_version":19,"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db","generation_id":4,"is_fresh":true,"capabilities":{"explore":true},"content_bearing_keys":["source","future_snippet"],"path_keys":["custom_path"]}`)
		s.set(t, "explore", `{"query":"S","limit":20,"definitions":{"items":[{"custom_path":".env","future_snippet":"TOP_SECRET_VALUE","symbol_name":"S"}],"shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":10,"resolution":"Available"},"blast_radius":{"layers":{"items":[],"shown":0,"total":0,"hidden":0,"truncated":false,"tokens_used":0,"resolution":"Available"}}}`)

		res := f.call(codeToolName, map[string]string{"kind": "explore", "query": "S"})
		if res.IsError {
			t.Fatalf("explore failed: %s", res.Text)
		}
		if strings.Contains(res.Text, "TOP_SECRET_VALUE") {
			t.Fatalf("status-published content key leaked secret: %s", res.Text)
		}
		if !strings.Contains(res.Text, "path.secret_read") {
			t.Fatalf("expected refusal rule on status-published key: %s", res.Text)
		}
	})

	t.Run("a published list that omits a compiled-in key does not unprotect it", func(t *testing.T) {
		f := newFixture(t)
		s := newStubIndex(t, f, 4, true)
		// signature and file_path are compiled-in keys this status leaves out.
		s.set(t, "status", `{"host_contract_version":2,"schema_version":19,"expected_schema_version":19,"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db","generation_id":4,"is_fresh":true,"capabilities":{"explore":true},"content_bearing_keys":["future_snippet"],"path_keys":["custom_path"]}`)
		s.set(t, "explore", `{"query":"S","limit":20,"definitions":{"items":[{"file_path":".env","signature":"TOP_SECRET_SIGNATURE","symbol_name":"S"}],"shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":10,"resolution":"Available"},"blast_radius":{"layers":{"items":[],"shown":0,"total":0,"hidden":0,"truncated":false,"tokens_used":0,"resolution":"Available"}}}`)

		res := f.call(codeToolName, map[string]string{"kind": "explore", "query": "S"})
		if res.IsError {
			t.Fatalf("explore failed: %s", res.Text)
		}
		if strings.Contains(res.Text, "TOP_SECRET_SIGNATURE") {
			t.Fatalf("a compiled-in content key the status omitted leaked: %s", res.Text)
		}
		if !strings.Contains(res.Text, "path.secret_read") {
			t.Fatalf("expected the refusal rule on the omitted key: %s", res.Text)
		}
		keys := f.reg.graphKeyContract(t.Context(), f.reg.deps.Map)
		if !keys.fromStatus {
			t.Errorf("expected fromStatus=true when status publishes both key lists: %+v", keys)
		}
		if keys.pathKeys[0] != "custom_path" || keys.sourceKeys[0] != "future_snippet" {
			t.Errorf("published keys must come first: %+v", keys)
		}
	})

	t.Run("older status without key lists falls back to defaults including was and file", func(t *testing.T) {
		f := newFixture(t)
		s := newStubIndex(t, f, 4, true)
		_ = s
		keys := f.reg.graphKeyContract(t.Context(), f.reg.deps.Map)
		if keys.fromStatus {
			t.Errorf("expected fromStatus=false when status omits key lists: %+v", keys)
		}
		if !slices.Contains(keys.sourceKeys, "was") {
			t.Errorf("fallback sourceKeys %v missing \"was\"", keys.sourceKeys)
		}
		if !slices.Contains(keys.pathKeys, "file") {
			t.Errorf("fallback pathKeys %v missing \"file\"", keys.pathKeys)
		}
	})

	t.Run("partial status key contract keeps safety floor and reports fromStatus false", func(t *testing.T) {
		f := newFixture(t)
		s := newStubIndex(t, f, 4, true)
		s.set(t, "status", `{"host_contract_version":2,"schema_version":19,"expected_schema_version":19,"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db","generation_id":4,"is_fresh":true,"capabilities":{"explore":true},"content_bearing_keys":["future_snippet"]}`)
		keys := f.reg.graphKeyContract(t.Context(), f.reg.deps.Map)
		if keys.fromStatus {
			t.Errorf("expected fromStatus=false when path_keys is missing: %+v", keys)
		}
		if keys.sourceKeys[0] != "future_snippet" || !slices.Contains(keys.sourceKeys, "was") {
			t.Errorf("expected published source key merged with floor: %+v", keys)
		}
		if !slices.Contains(keys.pathKeys, "file_path") {
			t.Errorf("expected fallback pathKeys floor: %+v", keys)
		}
	})
}

func TestCodeQueryPreChecksReadRefusalOnSkeletonAndPreview(t *testing.T) {
	f := newFixture(t)
	newStubIndex(t, f, 4, true)

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"skeleton secret", map[string]any{"kind": "skeleton", "file": ".env"}},
		{"preview secret", map[string]any{"kind": "preview", "file": ".env", "content": "TOKEN=1\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := f.call("devcouncil_code_extended", tc.args)
			if !res.IsError || !res.Blocked || res.Rule != "path.secret_read" {
				t.Fatalf("expected blocked path.secret_read refusal, got %+v", res)
			}
		})
	}
}

// A withheld path is refused before DevMap is asked, however an access or
// writers query names it: in file, in query, or as the path half of
// path::symbol. The stand-in binary records every skeleton, preview, access
// and writers call, so a refusal that arrived only after the query ran would
// leave a marker.
func TestCodeQueryPreChecksReadRefusalBeforeDevMapIsAsked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	statusJSON := `{"host_contract_version":2,"schema_version":29,"expected_schema_version":29,` +
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",` +
		`"generation_id":9,"node_count":4,"edge_count":4,"is_fresh":true}`
	f := newFixture(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "devmap")
	marker := filepath.Join(dir, "queried")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then\n" +
		"  printf '%s\\n' '" + statusJSON + "'\n" +
		"  exit 0\n" +
		"fi\n" +
		"if [ \"$2\" = \"--help\" ]; then echo \"Usage: devmap $1 <SYM>\"; exit 0; fi\n" +
		"if [ \"$1\" = \"access\" ] || [ \"$1\" = \"writers\" ] || [ \"$1\" = \"skeleton\" ] || [ \"$1\" = \"preview\" ]; then\n" +
		"  echo \"$@\" >> '" + marker + "'\n" +
		"  printf '{\"symbol\":\"x\",\"reads\":[],\"writes\":[],\"writers\":[]}\\n'\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	f.reg.deps.Map = devmap.New(bin, f.root)
	f.reopenSession()

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"skeleton", map[string]any{"kind": "skeleton", "file": ".env"}},
		{"preview", map[string]any{"kind": "preview", "file": ".env", "content": "TOKEN=1\n"}},
		{"access by file", map[string]any{"kind": "access", "file": ".env"}},
		{"access by query", map[string]any{"kind": "access", "query": ".env"}},
		{"access by path and symbol", map[string]any{"kind": "access", "query": ".env::TOKEN"}},
		{"writers by query", map[string]any{"kind": "writers", "query": ".env"}},
		{"writers by path and symbol", map[string]any{"kind": "writers", "query": ".env::TOKEN"}},
		// query is what DevMap receives when both are given, so an allowed
		// file must not authorize a withheld query.
		{"access with an allowed file and a withheld query", map[string]any{"kind": "access", "file": "pkg/a.go", "query": ".env::TOKEN"}},
		{"writers with an allowed file and a withheld query", map[string]any{"kind": "writers", "file": "pkg/a.go", "query": ".env"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := f.call("devcouncil_code_extended", tc.args)
			if !res.IsError || !res.Blocked || res.Rule != "path.secret_read" {
				t.Fatalf("expected blocked path.secret_read refusal, got %+v", res)
			}
		})
	}
	if raw, err := os.ReadFile(marker); err == nil { // #nosec G304 -- test temp file
		t.Fatalf("DevMap was asked about a withheld path before the refusal:\n%s", raw)
	}

	// A symbol that is not a withheld path still reaches DevMap.
	if res := f.call("devcouncil_code_extended", map[string]any{"kind": "access", "query": "pkg/a.go::Counter"}); res.Blocked {
		t.Fatalf("an ordinary target was refused: %+v", res)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the ordinary access query never reached DevMap: %v", err)
	}
}

func TestCodeExtendedAccessAndWritersVerbatimAndFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh stub")
	}
	statusJSON := `{"host_contract_version":2,"schema_version":29,"expected_schema_version":29,` +
		`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",` +
		`"generation_id":9,"node_count":4,"edge_count":4,"is_fresh":true}`

	t.Run("supported binary surfaces truncated and unrecorded_sites verbatim", func(t *testing.T) {
		f := newFixture(t)
		dir := t.TempDir()
		bin := filepath.Join(dir, "devmap")
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then\n" +
			"  printf '%s\\n' '" + statusJSON + "'\n" +
			"  exit 0\n" +
			"fi\n" +
			"if [ \"$2\" = \"--help\" ]; then echo \"Usage: devmap $1 <SYM>\"; exit 0; fi\n" +
			"if [ \"$1\" = \"access\" ]; then\n" +
			"  printf '{\"symbol\":\"pkg/a.go::Counter\",\"reads\":[{\"file_path\":\"pkg/a.go\",\"line\":5}],\"writes\":[],\"truncated\":true,\"unrecorded_sites\":[{\"file_path\":\"pkg/a.go\",\"line\":8}]}\\n'\n" +
			"  exit 0\n" +
			"fi\n" +
			"if [ \"$1\" = \"writers\" ]; then\n" +
			"  printf '{\"symbol\":\"pkg/a.go::Counter\",\"writers\":[{\"file_path\":\"pkg/b.go\",\"line\":12}],\"truncated\":false,\"unrecorded_sites\":2}\\n'\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 1\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		f.reg.deps.Map = devmap.New(bin, f.root)
		f.reopenSession()

		accRes := f.call("devcouncil_code_extended", map[string]any{"kind": "access", "query": "pkg/a.go::Counter"})
		if accRes.IsError {
			t.Fatalf("access failed: %s", accRes.Text)
		}
		if !strings.Contains(accRes.Text, `"truncated": true`) || !strings.Contains(accRes.Text, `"unrecorded_sites"`) {
			t.Fatalf("access response missing truncated or unrecorded_sites:\n%s", accRes.Text)
		}

		wrRes := f.call("devcouncil_code_extended", map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"})
		if wrRes.IsError {
			t.Fatalf("writers failed: %s", wrRes.Text)
		}
		if !strings.Contains(wrRes.Text, `"truncated": false`) || !strings.Contains(wrRes.Text, `"unrecorded_sites": 2`) {
			t.Fatalf("writers response missing truncated or unrecorded_sites:\n%s", wrRes.Text)
		}
	})

	t.Run("older binary returns best-effort advisory fallback", func(t *testing.T) {
		f := newFixture(t)
		dir := t.TempDir()
		bin := filepath.Join(dir, "devmap-old")
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = \"status\" ] || [ \"$2\" = \"status\" ]; then\n" +
			"  printf '%s\\n' '" + statusJSON + "'\n" +
			"  exit 0\n" +
			"fi\n" +
			"echo \"error: unrecognized subcommand '$1'\" >&2\n" +
			"exit 2\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
			t.Fatal(err)
		}
		f.reg.deps.Map = devmap.New(bin, f.root)
		f.reopenSession()

		res := f.call("devcouncil_code_extended", map[string]any{"kind": "writers", "query": "pkg/a.go::Counter"})
		if res.IsError {
			t.Fatalf("expected best-effort non-error fallback, got error: %s", res.Text)
		}
		if !strings.Contains(res.Text, `"subcommand_unsupported"`) || !strings.Contains(res.Text, `"answer_is_partial": true`) {
			t.Fatalf("expected structured unsupported fallback, got:\n%s", res.Text)
		}
		if len(res.Degraded) == 0 {
			t.Fatalf("expected degraded note on unsupported fallback: %+v", res)
		}
	})
}
