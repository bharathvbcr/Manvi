package serve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	embedExamplePath       = "example_embed_test.go"
	docMarkerHello         = "hello"
	docMarkerGoEmbedding   = "go-embedding"
	docMarkerPolicyFile    = "policy-check-file"
	docMarkerPolicyCommand = "policy-check-command"
	docMarkerErrorCodes    = "error-codes"
	docCanonicalRepoRoot   = "/abs/repo"
	docRegenerateCommand   = "(cd manvi && MANVI_UPDATE_SERVE_DOCS=1 go test ./serve -run '^TestServeHostPlaneDocMatchesGenerator$')"
	embedSnippetStart      = "// [embed-snippet:start]"
	embedSnippetEnd        = "// [embed-snippet:end]"
	embedSnippetMainStart  = "// [embed-snippet-main:start]"
	embedSnippetMainEnd    = "// [embed-snippet-main:end]"
)

// TestServeHostPlaneDocMatchesGenerator verifies that every generated section
// in docs/SERVE_HOST_PLANE.md matches fresh output from contracts/serve.ops.schema.json,
// live in-process serve.Server fixture calls, and example_embed_test.go.
func TestServeHostPlaneDocMatchesGenerator(t *testing.T) {
	rendered := renderServeHostPlaneDoc(t)

	if outPath := os.Getenv("MANVI_SERVE_DOCS_OUT"); outPath != "" {
		if err := os.WriteFile(outPath, rendered, 0o600); err != nil {
			t.Fatalf("write %s: %v", outPath, err)
		}
		return
	}

	if os.Getenv("MANVI_UPDATE_SERVE_DOCS") == "1" || os.Getenv("MANVI_UPDATE_CONTRACT") == "1" {
		// #nosec G306 -- regenerates a tracked, published documentation file; it is
		// world-readable like every other file in the repository.
		if err := os.WriteFile(serveHostPlaneDocPath, rendered, 0o644); err != nil {
			t.Fatalf("write %s: %v", serveHostPlaneDocPath, err)
		}
		return
	}

	got, err := os.ReadFile(serveHostPlaneDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", serveHostPlaneDocPath, err)
	}
	if !bytes.Equal(got, rendered) {
		t.Fatalf("%s differs from the schema/fixture generator.\nRegenerate with: %s",
			serveHostPlaneDocPath, docRegenerateCommand)
	}
}

// TestServeHostPlaneDocGeneratorIsDeterministic ensures repeated runs produce
// byte-identical output with no nondeterministic paths, timestamps, or map order.
func TestServeHostPlaneDocGeneratorIsDeterministic(t *testing.T) {
	first := renderServeHostPlaneDoc(t)
	second := renderServeHostPlaneDoc(t)
	if !bytes.Equal(first, second) {
		t.Fatalf("generator is not deterministic: two consecutive runs produced different output (%d vs %d bytes)",
			len(first), len(second))
	}
}

func updateServeHostPlaneDoc(t *testing.T) {
	t.Helper()
	rendered := renderServeHostPlaneDoc(t)
	// #nosec G306 -- regenerates a tracked, published documentation file; it is
	// world-readable like every other file in the repository.
	if err := os.WriteFile(serveHostPlaneDocPath, rendered, 0o644); err != nil {
		t.Fatalf("write %s: %v", serveHostPlaneDocPath, err)
	}
}

func renderServeHostPlaneDoc(t *testing.T) []byte {
	t.Helper()

	rawDoc, err := os.ReadFile(serveHostPlaneDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", serveHostPlaneDocPath, err)
	}
	contract := loadCommittedContract(t)

	sections := map[string]string{
		docMarkerHello:         renderHelloSection(t, contract),
		docMarkerGoEmbedding:   renderGoEmbeddingSection(t),
		docMarkerPolicyFile:    renderPolicyFileSection(t, contract),
		docMarkerPolicyCommand: renderPolicyCommandSection(t, contract),
		docMarkerErrorCodes:    renderErrorCodesSection(t, contract),
	}

	out := string(rawDoc)
	for _, id := range []string{
		docMarkerHello,
		docMarkerGoEmbedding,
		docMarkerPolicyFile,
		docMarkerPolicyCommand,
		docMarkerErrorCodes,
	} {
		out = replaceMarkedSection(t, out, id, sections[id])
	}
	return []byte(out)
}

func loadCommittedContract(t *testing.T) serveContract {
	t.Helper()
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read %s: %v", contractPath, err)
	}
	var c serveContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("parse %s: %v", contractPath, err)
	}
	return c
}

func replaceMarkedSection(t *testing.T, doc, id, body string) string {
	t.Helper()
	begin := "<!-- BEGIN GENERATED: " + id + " -->"
	end := "<!-- END GENERATED: " + id + " -->"

	startIdx := strings.Index(doc, begin)
	if startIdx < 0 {
		t.Fatalf("%s is missing start marker %q", serveHostPlaneDocPath, begin)
	}
	afterBegin := startIdx + len(begin)
	endIdx := strings.Index(doc[afterBegin:], end)
	if endIdx < 0 {
		t.Fatalf("%s is missing end marker %q", serveHostPlaneDocPath, end)
	}
	endAbs := afterBegin + endIdx

	var b strings.Builder
	b.Grow(len(doc) + len(body))
	b.WriteString(doc[:afterBegin])
	b.WriteByte('\n')
	b.WriteString(strings.TrimRight(body, "\n"))
	b.WriteByte('\n')
	b.WriteString(doc[endAbs:])
	return b.String()
}

func renderHelloSection(t *testing.T, c serveContract) string {
	t.Helper()

	req := Request{
		ID:     "req-1",
		Op:     OpHello,
		Params: mustMarshalRaw(t, HelloParams{Protocol: ProtocolVersion, Host: "example-host"}),
	}
	// Match stock `manvi serve` defaults: hard rules on, host posture, and
	// HarnessModule registered alongside the always-served core operations.
	opts := Options{
		HardRules:       true,
		HardRulesOrigin: "default",
		Posture:         PostureHost,
		Modules: []Module{
			HarnessModule{Resolver: &HarnessResolver{Reserved: func(string) []string { return nil }}},
		},
	}
	resp := roundTrip(t, opts, req)[0]
	if !resp.OK {
		t.Fatalf("hello fixture failed: %+v", resp.Error)
	}

	var b strings.Builder
	b.WriteString("**Request:**\n```json\n")
	b.WriteString(formatDeterministicJSON(t, req, ""))
	b.WriteString("\n```\n\n")
	b.WriteString("**Response (stock `manvi serve` defaults):**\n```json\n")
	b.WriteString(formatDeterministicJSON(t, resp, ""))
	b.WriteString("\n```\n\n")
	b.WriteString("**`HelloParams` schema** (from `contracts/serve.ops.schema.json`):\n\n")
	b.WriteString(renderTypeFieldsTable(t, c, "HelloParams"))
	b.WriteString("\n**`HelloResult` schema** (from `contracts/serve.ops.schema.json`):\n\n")
	b.WriteString(renderTypeFieldsTable(t, c, "HelloResult"))
	b.WriteString("\n**`OpLimit` schema** (from `contracts/serve.ops.schema.json`):\n\n")
	b.WriteString(renderTypeFieldsTable(t, c, "OpLimit"))
	return b.String()
}

func renderGoEmbeddingSection(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile(embedExamplePath)
	if err != nil {
		t.Fatalf("read %s: %v", embedExamplePath, err)
	}
	src := string(raw)
	part1 := extractSnippetBlock(t, src, embedSnippetStart, embedSnippetEnd)
	part2 := dedentSnippet(extractSnippetBlock(t, src, embedSnippetMainStart, embedSnippetMainEnd))

	var b strings.Builder
	b.WriteString("```go\n")
	b.WriteString(part1)
	b.WriteString("\n\n")
	b.WriteString(part2)
	b.WriteString("\n```")
	return b.String()
}

func renderPolicyFileSection(t *testing.T, c serveContract) string {
	t.Helper()

	tmpRoot := t.TempDir()
	docParams := FileCheckParams{
		Root: docCanonicalRepoRoot,
		Path: "src/helper.go",
		Scope: &HostScope{
			TaskID:       "TASK-001",
			PlannedFiles: []string{"src/helper.go"},
		},
	}
	liveParams := docParams
	liveParams.Root = tmpRoot

	docReq := Request{
		ID:     "req-2",
		Op:     OpPolicyCheckFile,
		Params: mustMarshalRaw(t, docParams),
	}
	liveReq := Request{
		ID:     "req-2",
		Op:     OpPolicyCheckFile,
		Params: mustMarshalRaw(t, liveParams),
	}
	resp := roundTrip(t, Options{HardRules: true, Posture: PostureHost}, liveReq)[0]
	if !resp.OK {
		t.Fatalf("policy.check.file fixture failed: %+v", resp.Error)
	}

	var b strings.Builder
	b.WriteString("**Request:**\n```json\n")
	b.WriteString(formatDeterministicJSON(t, docReq, ""))
	b.WriteString("\n```\n\n")
	b.WriteString("**Response:**\n```json\n")
	b.WriteString(formatDeterministicJSON(t, resp, tmpRoot))
	b.WriteString("\n```\n\n")
	b.WriteString("**`FileCheckParams` schema** (from `contracts/serve.ops.schema.json`):\n\n")
	b.WriteString(renderTypeFieldsTable(t, c, "FileCheckParams"))
	b.WriteString("\n**`HostScope` schema** (from `contracts/serve.ops.schema.json`):\n\n")
	b.WriteString(renderTypeFieldsTable(t, c, "HostScope"))
	b.WriteString("\n**`PolicyDecision` (`policy.Decision`) schema** (from `contracts/serve.ops.schema.json`):\n\n")
	b.WriteString(renderTypeFieldsTable(t, c, "PolicyDecision"))
	return b.String()
}

func renderPolicyCommandSection(t *testing.T, c serveContract) string {
	t.Helper()

	tmpRoot := t.TempDir()
	docParams := CommandCheckParams{
		Root:    docCanonicalRepoRoot,
		Command: "git push --force origin main",
		Scope: &HostScope{
			TaskID: "TASK-001",
		},
	}
	liveParams := docParams
	liveParams.Root = tmpRoot

	docReq := Request{
		ID:     "req-3",
		Op:     OpPolicyCheckCommand,
		Params: mustMarshalRaw(t, docParams),
	}
	liveReq := Request{
		ID:     "req-3",
		Op:     OpPolicyCheckCommand,
		Params: mustMarshalRaw(t, liveParams),
	}
	resp := roundTrip(t, Options{HardRules: true, Posture: PostureHost}, liveReq)[0]
	if !resp.OK {
		t.Fatalf("policy.check.command fixture failed: %+v", resp.Error)
	}

	var b strings.Builder
	b.WriteString("**Request:**\n```json\n")
	b.WriteString(formatDeterministicJSON(t, docReq, ""))
	b.WriteString("\n```\n\n")
	b.WriteString("**Response:**\n```json\n")
	b.WriteString(formatDeterministicJSON(t, resp, tmpRoot))
	b.WriteString("\n```\n\n")
	b.WriteString("**`CommandCheckParams` schema** (from `contracts/serve.ops.schema.json`):\n\n")
	b.WriteString(renderTypeFieldsTable(t, c, "CommandCheckParams"))
	b.WriteString("\nReturns `PolicyDecision` (see schema table under `policy.check.file`).")
	return b.String()
}

type serveErrorCodeDoc struct {
	Code    string
	Const   string
	File    string
	Summary string
}

func scanServeErrorCodeDocs(t *testing.T) map[string]serveErrorCodeDoc {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	docs := map[string]serveErrorCodeDoc{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, val := range vs.Values {
					lit, ok := val.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					code, err := strconv.Unquote(lit.Value)
					if err != nil || !strings.HasPrefix(code, "E_") {
						continue
					}
					constName := ""
					if i < len(vs.Names) {
						constName = vs.Names[i].Name
					}
					docGroup := vs.Doc
					if docGroup == nil && len(gd.Specs) == 1 {
						docGroup = gd.Doc
					}
					summary := summarizeErrorDoc(docGroup)
					docs[code] = serveErrorCodeDoc{
						Code:    code,
						Const:   constName,
						File:    "manvi/serve/" + name,
						Summary: summary,
					}
				}
			}
		}
	}
	return docs
}

func summarizeErrorDoc(cg *ast.CommentGroup) string {
	if cg == nil {
		return "—"
	}
	raw := strings.TrimSpace(cg.Text())
	if raw == "" {
		return "—"
	}
	// Take the first paragraph so the table stays concise and single-line.
	if idx := strings.Index(raw, "\n\n"); idx >= 0 {
		raw = raw[:idx]
	}
	summary := strings.Join(strings.Fields(raw), " ")
	summary = strings.ReplaceAll(summary, "|", "\\|")
	return summary
}

func renderErrorCodesSection(t *testing.T, c serveContract) string {
	t.Helper()
	if len(c.Errors) == 0 {
		t.Fatal("contract declares no E_* error codes")
	}
	docs := scanServeErrorCodeDocs(t)
	codes := slices.Clone(c.Errors)
	slices.Sort(codes)

	var b strings.Builder
	b.WriteString("| Code | Go constant | Source | Meaning |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, code := range codes {
		info, ok := docs[code]
		if !ok {
			t.Fatalf("error code %q in contract was not found in non-test manvi/serve/*.go", code)
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %s |\n", info.Code, info.Const, info.File, info.Summary)
	}
	return b.String()
}

func renderTypeFieldsTable(t *testing.T, c serveContract, typeName string) string {
	t.Helper()
	typ := c.Types[typeName]
	if typ == nil || len(typ.Fields) == 0 {
		t.Fatalf("contract type %q is missing or has no fields", typeName)
	}
	names := make([]string, 0, len(typ.Fields))
	for name := range typ.Fields {
		names = append(names, name)
	}
	slices.Sort(names)

	var b strings.Builder
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, name := range names {
		f := typ.Fields[name]
		req := "no"
		if f.Required {
			req = "yes"
		}
		notes := formatFieldNotes(f)
		fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s |\n", name, formatFieldType(f), req, notes)
	}
	return b.String()
}

func formatFieldType(f *contractField) string {
	switch f.Type {
	case "array":
		if f.Items != nil {
			return formatFieldType(f.Items) + "[]"
		}
		return "array"
	case "map":
		if f.Items != nil {
			return "map<string, " + formatFieldType(f.Items) + ">"
		}
		return "map"
	default:
		return f.Type
	}
}

func formatFieldNotes(f *contractField) string {
	var parts []string
	if len(f.Enum) > 0 {
		vals := make([]string, len(f.Enum))
		for i, v := range f.Enum {
			vals[i] = "`" + v + "`"
		}
		parts = append(parts, "enum: "+strings.Join(vals, ", "))
	}
	if f.OmitEmpty {
		parts = append(parts, "omitempty")
	}
	if f.Nullable {
		parts = append(parts, "nullable")
	}
	if len(parts) == 0 {
		return "—"
	}
	return strings.Join(parts, "; ")
}

func mustMarshalRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	return raw
}

// formatDeterministicJSON marshals v through a generic map/slice tree so every
// JSON object (including struct fields) is emitted with sorted keys, 2-space
// indentation, and unescaped HTML characters. If tmpRoot is non-empty, any
// occurrence of tmpRoot in the output is replaced with docCanonicalRepoRoot.
func formatDeterministicJSON(t *testing.T, v any, tmpRoot string) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal %T: %v", v, err)
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		t.Fatalf("decode generic JSON for %T: %v", v, err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(generic); err != nil {
		t.Fatalf("encode generic JSON for %T: %v", v, err)
	}
	out := strings.TrimRight(buf.String(), "\n")
	if tmpRoot != "" {
		out = strings.ReplaceAll(out, tmpRoot, docCanonicalRepoRoot)
	}
	return out
}

func extractSnippetBlock(t *testing.T, src, startMarker, endMarker string) string {
	t.Helper()
	startIdx := strings.Index(src, startMarker)
	if startIdx < 0 {
		t.Fatalf("%s missing marker %q", embedExamplePath, startMarker)
	}
	afterStart := src[startIdx+len(startMarker):]
	afterStart = strings.TrimPrefix(afterStart, "\n")
	endIdx := strings.Index(afterStart, endMarker)
	if endIdx < 0 {
		t.Fatalf("%s missing marker %q", embedExamplePath, endMarker)
	}
	return strings.TrimRight(afterStart[:endIdx], "\n")
}

func dedentSnippet(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimPrefix(line, "\t")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n\t ")
}
