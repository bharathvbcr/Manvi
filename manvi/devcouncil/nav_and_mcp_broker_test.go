package devcouncil

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func TestCodeExtendedSupportsDeadKindAndProfileStandardExcludesLegacyNav(t *testing.T) {
	// 1. Verify ProfileStandard excludes all 3 legacy nav tools while ProfileFull
	//    and explicit GroupNavLegacy activation include them.
	reg := tools.NewRegistry(nil)
	r := &Registry{deps: Deps{Root: t.TempDir()}}
	for _, tl := range r.navigationTools() {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("register %s: %v", tl.Schema.Name, err)
		}
	}

	reg.SyncToolProfile(tools.ProfileStandard)
	activeStandard := map[string]bool{}
	for _, sc := range reg.ActiveSchemas() {
		activeStandard[sc.Name] = true
	}
	for _, canonical := range []string{"devcouncil_code", "devcouncil_code_extended"} {
		if !activeStandard[canonical] {
			t.Errorf("ProfileStandard missing canonical nav tool %q", canonical)
		}
	}
	for _, legacy := range []string{"devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"} {
		if activeStandard[legacy] {
			t.Errorf("ProfileStandard should exclude legacy nav tool %q", legacy)
		}
	}

	// Explicit activation of GroupNavLegacy surfaces all 3 legacy tools.
	if _, err := reg.Activate(tools.GroupNavLegacy); err != nil {
		t.Fatalf("Activate(%q): %v", tools.GroupNavLegacy, err)
	}
	activeAfterOptIn := map[string]bool{}
	for _, sc := range reg.ActiveSchemas() {
		activeAfterOptIn[sc.Name] = true
	}
	for _, legacy := range []string{"devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"} {
		if !activeAfterOptIn[legacy] {
			t.Errorf("legacy nav tool %q not active after Activate(%q)", legacy, tools.GroupNavLegacy)
		}
	}

	// ProfileFull includes all 3 legacy nav tools.
	regFull := tools.NewRegistry(nil)
	for _, tl := range r.navigationTools() {
		if err := regFull.Register(tl); err != nil {
			t.Fatalf("register %s: %v", tl.Schema.Name, err)
		}
	}
	regFull.SyncToolProfile(tools.ProfileFull)
	activeFull := map[string]bool{}
	for _, sc := range regFull.ActiveSchemas() {
		activeFull[sc.Name] = true
	}
	for _, legacy := range []string{"devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"} {
		if !activeFull[legacy] {
			t.Errorf("ProfileFull should include legacy nav tool %q", legacy)
		}
	}

	// 2. Verify devcouncil_code_extended schema exposes kind=dead and include_exempt.
	extTool := r.codeExtendedTool()
	var schema struct {
		Properties map[string]struct {
			Type string   `json:"type"`
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(extTool.Schema.InputSchema, &schema); err != nil {
		t.Fatalf("decode devcouncil_code_extended schema: %v", err)
	}
	hasDead := false
	for _, k := range schema.Properties["kind"].Enum {
		if k == "dead" {
			hasDead = true
			break
		}
	}
	if !hasDead {
		t.Fatalf("devcouncil_code_extended kind enum missing \"dead\": %v", schema.Properties["kind"].Enum)
	}
	if schema.Properties["include_exempt"].Type != "boolean" {
		t.Fatalf("devcouncil_code_extended include_exempt type = %q, want boolean", schema.Properties["include_exempt"].Type)
	}

	// 3. Verify devcouncil_code_extended dispatches kind=dead (with and without include_exempt).
	if runtime.GOOS == "windows" {
		return
	}
	root := t.TempDir()
	fakeBin := filepath.Join(t.TempDir(), "devmap")
	script := `#!/bin/sh
case "$*" in
  *--help*) echo 'usage: devmap manifest --graph-output <path>' ;;
  *status*) echo '{"status":"ok","generation_id":1,"node_count":10,"edge_count":10,"is_fresh":true}' ;;
  *dead*) echo '{"items":[{"symbol_name":"DeadFn","file_path":"a.go","confidence":0.9,"is_exempt":false},{"symbol_name":"ExemptFn","file_path":"a.go","confidence":0.8,"is_exempt":true,"exemption_reason":"reflection"}],"total":2,"shown":2}' ;;
  *) echo '{"ok":true}' ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake devmap: %v", err)
	}
	r.deps.Root = root
	r.deps.Map = devmap.New(fakeBin, root)
	r.session = &Session{}

	out1 := extTool.Handler(context.Background(), tools.Call{Arguments: json.RawMessage(`{"kind":"dead"}`)})
	if out1.IsError {
		t.Fatalf("code_extended(kind=dead) error: %s", out1.Text)
	}
	if !strings.Contains(out1.Text, "DeadFn") || strings.Contains(out1.Text, "ExemptFn") {
		t.Errorf("code_extended(kind=dead) unexpected output: %s", out1.Text)
	}

	out2 := extTool.Handler(context.Background(), tools.Call{Arguments: json.RawMessage(`{"kind":"dead","include_exempt":true}`)})
	if out2.IsError {
		t.Fatalf("code_extended(kind=dead, include_exempt=true) error: %s", out2.Text)
	}
	if !strings.Contains(out2.Text, "DeadFn") || !strings.Contains(out2.Text, "ExemptFn") {
		t.Errorf("code_extended(kind=dead, include_exempt=true) missing ExemptFn: %s", out2.Text)
	}
}

func TestMCPBrokerListToolsToolNameAndPagination(t *testing.T) {
	// Build an oversized tool catalog whose full schema serialization exceeds
	// maxMCPListBudget (256 KiB).
	bigDesc := strings.Repeat("d", 1024)
	var catalog []mcp.Tool
	for i := 0; i < 160; i++ {
		schemaJSON := fmt.Sprintf(`{"type":"object","properties":{"arg_%03d":{"type":"string","description":%q},"extra_%03d":{"type":"string","description":%q}}}`,
			i, bigDesc, i, bigDesc)
		catalog = append(catalog, mcp.Tool{
			Name:        fmt.Sprintf("tool_%03d", i),
			Description: fmt.Sprintf("Tool number %d", i),
			InputSchema: json.RawMessage(schemaJSON),
		})
	}

	// 1. Exact tool_name lookup returns the full inputSchema intact even when the
	//    full catalog overflows maxMCPListBudget.
	singleRes := brokerMCPToolListSingle("bigsrv", catalog, "tool_075", true, "")
	if singleRes.IsError {
		t.Fatalf("tool_name lookup error: %s", singleRes.Text)
	}
	if len(singleRes.Text) > maxMCPListBudget {
		t.Fatalf("single tool lookup exceeded budget: %d > %d", len(singleRes.Text), maxMCPListBudget)
	}
	var singleResp struct {
		Server string `json:"server"`
		Tools  []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(firstLine(singleRes.Text)), &singleResp); err != nil {
		t.Fatalf("decode single lookup: %v", err)
	}
	if len(singleResp.Tools) != 1 || singleResp.Tools[0].Name != "tool_075" {
		t.Fatalf("unexpected single tool result: %+v", singleResp.Tools)
	}
	if len(singleResp.Tools[0].InputSchema) == 0 || !strings.Contains(string(singleResp.Tools[0].InputSchema), "arg_075") {
		t.Fatalf("single tool lookup stripped inputSchema: %s", string(singleResp.Tools[0].InputSchema))
	}

	// Unknown tool_name returns an error result.
	if res := brokerMCPToolListSingle("bigsrv", catalog, "does_not_exist", true, ""); !res.IsError {
		t.Fatal("expected error for unknown tool_name")
	}

	// 2. Paginated listing walks all 160 tools within maxMCPListBudget per page.
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		pages++
		if pages > 20 {
			t.Fatal("pagination did not terminate within 20 pages")
		}
		res := brokerMCPToolListSingle("bigsrv", catalog, "", true, cursor)
		if res.IsError {
			t.Fatalf("page %d (cursor=%q) error: %s", pages, cursor, res.Text)
		}
		if len(res.Text) > maxMCPListBudget {
			t.Fatalf("page %d exceeded maxMCPListBudget: %d > %d", pages, len(res.Text), maxMCPListBudget)
		}
		var page struct {
			Tools []struct {
				Name        string          `json:"name"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
			NextCursor string `json:"next_cursor"`
		}
		if err := json.Unmarshal([]byte(firstLine(res.Text)), &page); err != nil {
			t.Fatalf("decode page %d: %v", pages, err)
		}
		if len(page.Tools) == 0 {
			t.Fatalf("page %d returned 0 tools", pages)
		}
		for _, tool := range page.Tools {
			if seen[tool.Name] {
				t.Fatalf("duplicate tool %q on page %d", tool.Name, pages)
			}
			seen[tool.Name] = true
			if len(tool.InputSchema) == 0 {
				t.Errorf("paginated tool %q lost inputSchema", tool.Name)
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if pages < 2 {
		t.Fatalf("expected multi-page result for oversized catalog, got %d page(s)", pages)
	}
	if len(seen) != len(catalog) {
		t.Fatalf("visited %d tools across %d pages, want %d", len(seen), pages, len(catalog))
	}
}

func TestMCPBrokerListResourcesPagination(t *testing.T) {
	bigDesc := strings.Repeat("r", 2048)
	var resources []mcp.Resource
	for i := 0; i < 160; i++ {
		resources = append(resources, mcp.Resource{
			URI:         fmt.Sprintf("file:///repo/doc_%03d.md", i),
			Name:        fmt.Sprintf("doc_%03d.md", i),
			Description: bigDesc,
			MIMEType:    "text/markdown",
		})
	}

	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		pages++
		if pages > 20 {
			t.Fatal("resource pagination did not terminate within 20 pages")
		}
		res := brokerMCPResourceList("docs", resources, cursor)
		if res.IsError {
			t.Fatalf("resource page %d (cursor=%q) error: %s", pages, cursor, res.Text)
		}
		if len(res.Text) > maxMCPListBudget {
			t.Fatalf("resource page %d exceeded maxMCPListBudget: %d > %d", pages, len(res.Text), maxMCPListBudget)
		}
		var page struct {
			Resources []struct {
				URI string `json:"uri"`
			} `json:"resources"`
			NextCursor string `json:"next_cursor"`
		}
		if err := json.Unmarshal([]byte(firstLine(res.Text)), &page); err != nil {
			t.Fatalf("decode resource page %d: %v", pages, err)
		}
		if len(page.Resources) == 0 {
			t.Fatalf("resource page %d returned 0 resources", pages)
		}
		for _, r := range page.Resources {
			if seen[r.URI] {
				t.Fatalf("duplicate resource %q on page %d", r.URI, pages)
			}
			seen[r.URI] = true
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if pages < 2 {
		t.Fatalf("expected multi-page resource list, got %d page(s)", pages)
	}
	if len(seen) != len(resources) {
		t.Fatalf("visited %d resources across %d pages, want %d", len(seen), pages, len(resources))
	}
}

func TestMCPBrokerReadResourceBoundedTextOffsetAndBlobSummary(t *testing.T) {
	// 1. Large text resource bounded by limit with byte-offset continuation.
	longText := strings.Repeat("0123456789abcdef", 64) // 1024 bytes
	contents := []mcp.ResourceContent{{
		URI:      "file:///repo/notes.txt",
		MIMEType: "text/plain",
		Text:     longText,
	}}

	var rebuilt strings.Builder
	offset := 0
	chunks := 0
	for {
		chunks++
		if chunks > 20 {
			t.Fatal("offset continuation did not terminate")
		}
		res := brokerMCPResourceRead("srv", "file:///repo/notes.txt", contents, offset, 256)
		if res.IsError {
			t.Fatalf("chunk %d (offset=%d) error: %s", chunks, offset, res.Text)
		}
		if len(res.Text) > maxMCPResultBytes {
			t.Fatalf("chunk %d exceeded maxMCPResultBytes: %d", chunks, len(res.Text))
		}
		var resp struct {
			Contents []struct {
				Text       string `json:"text"`
				NextOffset *int   `json:"next_offset"`
				Truncated  bool   `json:"truncated"`
			} `json:"contents"`
		}
		if err := json.Unmarshal([]byte(firstLine(res.Text)), &resp); err != nil {
			t.Fatalf("decode chunk %d: %v", chunks, err)
		}
		if len(resp.Contents) != 1 {
			t.Fatalf("chunk %d contents len = %d, want 1", chunks, len(resp.Contents))
		}
		c := resp.Contents[0]
		rebuilt.WriteString(c.Text)
		if !c.Truncated {
			break
		}
		if c.NextOffset == nil || *c.NextOffset <= offset {
			t.Fatalf("next_offset did not advance: %v <= %d", c.NextOffset, offset)
		}
		offset = *c.NextOffset
	}
	if chunks < 4 {
		t.Fatalf("expected at least 4 chunks for 1024-byte text at limit=256, got %d", chunks)
	}
	if rebuilt.String() != longText {
		t.Fatalf("rebuilt text mismatch: len=%d want=%d", rebuilt.Len(), len(longText))
	}

	// 2. Binary blob resource is summarized as [blob: N bytes] without emitting raw base64.
	rawBytes := make([]byte, 4096)
	for i := range rawBytes {
		rawBytes[i] = byte(i % 251)
	}
	encoded := base64.StdEncoding.EncodeToString(rawBytes)
	blobContents := []mcp.ResourceContent{{
		URI:      "file:///repo/image.png",
		MIMEType: "image/png",
		Blob:     encoded,
	}}
	blobRes := brokerMCPResourceRead("srv", "file:///repo/image.png", blobContents, 0, 0)
	if blobRes.IsError {
		t.Fatalf("blob read error: %s", blobRes.Text)
	}
	if strings.Contains(blobRes.Text, encoded[:64]) {
		t.Fatal("broker emitted raw base64 blob payload")
	}
	var blobResp struct {
		Contents []struct {
			URI       string `json:"uri"`
			MIMEType  string `json:"mimeType"`
			BlobBytes int    `json:"blob_bytes"`
			Summary   string `json:"summary"`
		} `json:"contents"`
	}
	if err := json.Unmarshal([]byte(firstLine(blobRes.Text)), &blobResp); err != nil {
		t.Fatalf("decode blob response: %v", err)
	}
	if len(blobResp.Contents) != 1 {
		t.Fatalf("blob contents len = %d, want 1", len(blobResp.Contents))
	}
	if blobResp.Contents[0].Summary != "[blob: 4096 bytes]" || blobResp.Contents[0].BlobBytes != 4096 {
		t.Fatalf("unexpected blob summary: %+v", blobResp.Contents[0])
	}
}

// Verify end-to-end tool wiring through mcp_list_tools / mcp_list_resources / mcp_read_resource.
func TestMCPToolsBrokerEndToEndThroughHandlers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell stub")
	}
	stubSrc := `package main
import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
)
func main() {
	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var q map[string]any
		if json.Unmarshal([]byte(line), &q) != nil || q["id"] == nil {
			continue
		}
		method, _ := q["method"].(string)
		params, _ := q["params"].(map[string]any)
		var result map[string]any
		switch method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26"}
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{"name": "alpha", "description": "Alpha tool", "inputSchema": map[string]any{"type": "object"}},
				map[string]any{"name": "beta", "description": "Beta tool", "inputSchema": map[string]any{"type": "object"}},
			}}
		case "resources/list":
			result = map[string]any{"resources": []any{
				map[string]any{"uri": "file:///a.txt", "name": "a.txt", "mimeType": "text/plain"},
				map[string]any{"uri": "file:///b.bin", "name": "b.bin", "mimeType": "application/octet-stream"},
			}}
		case "resources/read":
			uri, _ := params["uri"].(string)
			if uri == "file:///b.bin" {
				result = map[string]any{"contents": []any{
					map[string]any{"uri": uri, "mimeType": "application/octet-stream", "blob": base64.StdEncoding.EncodeToString([]byte("hello-binary"))},
				}}
			} else {
				result = map[string]any{"contents": []any{
					map[string]any{"uri": uri, "mimeType": "text/plain", "text": "abcdefghij"},
				}}
			}
		}
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": q["id"], "result": result})
		fmt.Fprintln(os.Stdout, string(out))
	}
}
`
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "main.go")
	binPath := filepath.Join(dir, "broker-stub")
	if err := os.WriteFile(srcPath, []byte(stubSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", binPath, srcPath).CombinedOutput(); err != nil {
		t.Fatalf("build broker stub: %v\n%s", err, out)
	}

	regFlags := flags.New()
	if err := flags.DefineHarnessFlags(regFlags); err != nil {
		t.Fatalf("DefineHarnessFlags: %v", err)
	}
	if err := regFlags.LoadConfig(map[string]string{flags.HarnessPosture: flags.PostureYolo}); err != nil {
		t.Fatalf("set posture: %v", err)
	}
	g, err := gate.New(regFlags, dir, nil)
	if err != nil {
		t.Fatalf("gate.New: %v", err)
	}
	mgr := mcp.NewManager(dir)
	if err := mgr.RegisterServer(mcp.ServerConfig{Name: "demo", Command: binPath}); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}
	defer mgr.CloseAll()

	r := &Registry{deps: Deps{Root: dir, Gate: g, MCP: mgr}, session: &Session{}}
	ctx := context.Background()

	// mcp_list_tools with tool_name filter
	listOut := r.mcpListTools(ctx, tools.Call{Arguments: json.RawMessage(`{"server_name":"demo","tool_name":"beta"}`)})
	if listOut.IsError {
		t.Fatalf("mcp_list_tools(tool_name=beta) error: %s", listOut.Text)
	}
	if !strings.Contains(listOut.Text, `"beta"`) || strings.Contains(listOut.Text, `"alpha"`) {
		t.Errorf("mcp_list_tools(tool_name=beta) unexpected output: %s", listOut.Text)
	}

	// mcp_list_resources with cursor=1
	resListOut := r.mcpListResources(ctx, tools.Call{Arguments: json.RawMessage(`{"server_name":"demo","cursor":"1"}`)})
	if resListOut.IsError {
		t.Fatalf("mcp_list_resources(cursor=1) error: %s", resListOut.Text)
	}
	if !strings.Contains(resListOut.Text, "file:///b.bin") || strings.Contains(resListOut.Text, "file:///a.txt") {
		t.Errorf("mcp_list_resources(cursor=1) unexpected output: %s", resListOut.Text)
	}

	// mcp_read_resource with offset/limit on text
	readTextOut := r.mcpReadResource(ctx, tools.Call{Arguments: json.RawMessage(`{"server_name":"demo","uri":"file:///a.txt","offset":3,"limit":4}`)})
	if readTextOut.IsError {
		t.Fatalf("mcp_read_resource(text) error: %s", readTextOut.Text)
	}
	if !strings.Contains(readTextOut.Text, `"defg"`) || !strings.Contains(readTextOut.Text, `"next_offset":7`) {
		t.Errorf("mcp_read_resource(text offset=3,limit=4) unexpected output: %s", readTextOut.Text)
	}

	// mcp_read_resource on binary blob
	readBlobOut := r.mcpReadResource(ctx, tools.Call{Arguments: json.RawMessage(`{"server_name":"demo","uri":"file:///b.bin"}`)})
	if readBlobOut.IsError {
		t.Fatalf("mcp_read_resource(blob) error: %s", readBlobOut.Text)
	}
	if !strings.Contains(readBlobOut.Text, `[blob: 12 bytes]`) {
		t.Errorf("mcp_read_resource(blob) missing summary: %s", readBlobOut.Text)
	}
}
