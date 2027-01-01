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
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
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
	if err := execfiletest.WriteFile(fakeBin, []byte(script)); err != nil {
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
		if len(c.Text) != 256 {
			t.Fatalf("chunk %d text len = %d, want 256", chunks, len(c.Text))
		}
		rebuilt.WriteString(c.Text)
		if !c.Truncated {
			break
		}
		if c.NextOffset == nil || *c.NextOffset <= offset {
			t.Fatalf("next_offset did not advance: %v <= %d", c.NextOffset, offset)
		}
		offset = *c.NextOffset
	}
	if chunks != 4 {
		t.Fatalf("expected exactly 4 chunks for 1024-byte text at limit=256, got %d", chunks)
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

func TestMCPBrokerReadResourceMeasuredEnvelopeAndWireCap(t *testing.T) {
	// 1. Mid-range limits (256..500) must not be clamped by heuristic overhead subtraction.
	for _, limit := range []int{256, 300, 500} {
		t.Run(fmt.Sprintf("mid_range_limit_%d", limit), func(t *testing.T) {
			text := strings.Repeat("a", limit*2)
			contents := []mcp.ResourceContent{{
				URI:      "file:///repo/mid-range-check.txt",
				MIMEType: "text/plain",
				Text:     text,
			}}
			res := brokerMCPResourceRead("srv", "file:///repo/mid-range-check.txt", contents, 0, limit)
			if res.IsError {
				t.Fatalf("unexpected error: %s", res.Text)
			}
			if len(res.Text) > maxMCPResultBytes {
				t.Fatalf("response len %d exceeded maxMCPResultBytes %d", len(res.Text), maxMCPResultBytes)
			}
			var resp struct {
				Contents []struct {
					Text       string `json:"text"`
					NextOffset *int   `json:"next_offset"`
					Truncated  bool   `json:"truncated"`
				} `json:"contents"`
			}
			if err := json.Unmarshal([]byte(firstLine(res.Text)), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if len(resp.Contents) != 1 {
				t.Fatalf("contents len = %d, want 1", len(resp.Contents))
			}
			if len(resp.Contents[0].Text) != limit {
				t.Fatalf("chunk len = %d, want %d", len(resp.Contents[0].Text), limit)
			}
			if !resp.Contents[0].Truncated || resp.Contents[0].NextOffset == nil || *resp.Contents[0].NextOffset != limit {
				t.Fatalf("unexpected pagination state: %+v", resp.Contents[0])
			}
		})
	}

	// 2. Shared caller limit across multiple items allocates remaining caller text budget accurately.
	t.Run("shared_caller_limit_across_items", func(t *testing.T) {
		contents := []mcp.ResourceContent{
			{URI: "file:///repo/a.txt", MIMEType: "text/plain", Text: strings.Repeat("a", 100)},
			{URI: "file:///repo/b.txt", MIMEType: "text/plain", Text: strings.Repeat("b", 300)},
		}
		res := brokerMCPResourceRead("srv", "file:///repo/bundle", contents, 0, 256)
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Text)
		}
		var resp struct {
			Contents []struct {
				Text       string `json:"text"`
				NextOffset *int   `json:"next_offset"`
				Truncated  bool   `json:"truncated"`
			} `json:"contents"`
		}
		if err := json.Unmarshal([]byte(firstLine(res.Text)), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Contents) != 2 {
			t.Fatalf("contents len = %d, want 2", len(resp.Contents))
		}
		if len(resp.Contents[0].Text) != 100 || resp.Contents[0].Truncated {
			t.Fatalf("first item = len %d truncated=%v, want len 100 truncated=false", len(resp.Contents[0].Text), resp.Contents[0].Truncated)
		}
		if len(resp.Contents[1].Text) != 156 || !resp.Contents[1].Truncated || resp.Contents[1].NextOffset == nil || *resp.Contents[1].NextOffset != 156 {
			t.Fatalf("second item = len %d truncated=%v next=%v, want len 156 truncated=true next=156", len(resp.Contents[1].Text), resp.Contents[1].Truncated, resp.Contents[1].NextOffset)
		}
	})

	// 3. Multi-item composite responses with long per-item URIs and mixed text/blob entries stay <= maxMCPResultBytes.
	t.Run("multi_item_long_uris_and_blobs_stay_within_wire_cap", func(t *testing.T) {
		longPath := strings.Repeat("segment/", 1024) // 8192 bytes per URI
		blobEncoded := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("B", 2048)))
		contents := make([]mcp.ResourceContent, 0, 40)
		for i := 0; i < 40; i++ {
			itemURI := fmt.Sprintf("file:///%sitem-%02d", longPath, i)
			if i%2 == 0 {
				contents = append(contents, mcp.ResourceContent{
					URI:      itemURI,
					MIMEType: "text/plain",
					Text:     strings.Repeat("x", 1024),
				})
			} else {
				contents = append(contents, mcp.ResourceContent{
					URI:      itemURI,
					MIMEType: "application/octet-stream",
					Blob:     blobEncoded,
				})
			}
		}

		res := brokerMCPResourceRead("srv", "file:///repo/composite", contents, 0, 0)
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Text)
		}
		if len(res.Text) > maxMCPResultBytes {
			t.Fatalf("multi-item response len %d exceeded maxMCPResultBytes %d", len(res.Text), maxMCPResultBytes)
		}
		var resp struct {
			Contents []map[string]any `json:"contents"`
			Degraded []string         `json:"degraded"`
		}
		if err := json.Unmarshal([]byte(res.Text), &resp); err != nil {
			t.Fatalf("decode composite response: %v", err)
		}
		if len(resp.Contents) == 0 || len(resp.Contents) >= len(contents) {
			t.Fatalf("expected partial contents within wire cap, got %d of %d", len(resp.Contents), len(contents))
		}
		if len(resp.Degraded) == 0 {
			t.Fatal("expected degraded notes when composite items exceed wire cap")
		}
	})
}

func TestFitJSONTextChunkUTF8Boundaries(t *testing.T) {
	cases := []struct {
		name            string
		input           string
		maxEncodedBytes int
		want            string
	}{
		{name: "2-byte rune too small", input: "éabc", maxEncodedBytes: 3, want: ""},
		{name: "2-byte rune exact fit", input: "éabc", maxEncodedBytes: 4, want: "é"},
		{name: "3-byte rune too small", input: "中abc", maxEncodedBytes: 4, want: ""},
		{name: "3-byte rune exact fit", input: "中abc", maxEncodedBytes: 5, want: "中"},
		{name: "4-byte rune too small", input: "🚀abc", maxEncodedBytes: 5, want: ""},
		{name: "4-byte rune exact fit", input: "🚀abc", maxEncodedBytes: 6, want: "🚀"},
		{name: "ascii then 4-byte rune no fit", input: "a🚀b", maxEncodedBytes: 6, want: "a"},
		{name: "ascii then 4-byte rune exact fit", input: "a🚀b", maxEncodedBytes: 7, want: "a🚀"},
		{name: "mixed multibyte sequence", input: "é中🚀z", maxEncodedBytes: 7, want: "é中"},
		{name: "json escaped ascii angle bracket", input: "<abc", maxEncodedBytes: 7, want: ""},
		{name: "json escaped ascii angle bracket exact fit", input: "<abc", maxEncodedBytes: 8, want: "<"},
		{name: "json escaped newline too small", input: "\nabc", maxEncodedBytes: 3, want: ""},
		{name: "json escaped newline exact fit", input: "\nabc", maxEncodedBytes: 4, want: "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := fitJSONTextChunk(tc.input, tc.maxEncodedBytes)
			if got != tc.want {
				t.Fatalf("fitJSONTextChunk(%q, %d) = %q, want %q", tc.input, tc.maxEncodedBytes, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("fitJSONTextChunk(%q, %d) returned invalid UTF-8: %x", tc.input, tc.maxEncodedBytes, got)
			}
			enc, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("marshal result: %v", err)
			}
			if len(enc) > tc.maxEncodedBytes {
				t.Fatalf("encoded len %d exceeds maxEncodedBytes %d", len(enc), tc.maxEncodedBytes)
			}
		})
	}
}

func TestMCPBrokerReadResourceNonAdvancingGuards(t *testing.T) {
	type contentResp struct {
		Text       string `json:"text"`
		NextOffset *int   `json:"next_offset"`
		Truncated  bool   `json:"truncated"`
	}
	decodeResp := func(t *testing.T, res tools.Result) []contentResp {
		t.Helper()
		if res.IsError {
			t.Fatalf("unexpected error result: %s", res.Text)
		}
		var resp struct {
			Contents []contentResp `json:"contents"`
		}
		if err := json.Unmarshal([]byte(firstLine(res.Text)), &resp); err != nil {
			t.Fatalf("decode response: %v (raw: %s)", err, res.Text)
		}
		return resp.Contents
	}

	// 1. Small limits (1..3 bytes) on multi-byte UTF-8 runes must not hang or emit next_offset == start.
	utf8Cases := []struct {
		name  string
		text  string
		limit int
	}{
		{name: "2-byte rune limit 1", text: "éxyz", limit: 1},
		{name: "3-byte rune limit 2", text: "中xyz", limit: 2},
		{name: "4-byte rune limit 1", text: "🚀xyz", limit: 1},
		{name: "4-byte rune limit 2", text: "🚀xyz", limit: 2},
		{name: "4-byte rune limit 3", text: "🚀xyz", limit: 3},
		{name: "json escaped angle bracket limit 5", text: "<script>", limit: 5},
		{name: "json escaped newline limit 1", text: "\nhello", limit: 1},
	}
	for _, tc := range utf8Cases {
		t.Run(tc.name, func(t *testing.T) {
			contents := []mcp.ResourceContent{{
				URI:      "file:///repo/utf8.txt",
				MIMEType: "text/plain",
				Text:     tc.text,
			}}
			res := brokerMCPResourceRead("srv", "file:///repo/utf8.txt", contents, 0, tc.limit)
			items := decodeResp(t, res)
			if len(items) != 1 {
				t.Fatalf("contents len = %d, want 1", len(items))
			}
			if items[0].Text != "" {
				t.Fatalf("expected empty text chunk, got %q", items[0].Text)
			}
			if !items[0].Truncated {
				t.Fatal("expected truncated=true when chunk is empty")
			}
			if items[0].NextOffset != nil {
				t.Fatalf("expected nil next_offset on empty chunk, got %d", *items[0].NextOffset)
			}
			if !strings.Contains(res.Text, "larger limit") {
				t.Fatalf("expected note advising larger limit, got: %s", res.Text)
			}
		})
	}

	// 2. Exhausted remaining budget across multiple content items must not emit next_offset == 0 on later items.
	multiContents := []mcp.ResourceContent{
		{URI: "file:///repo/part1.txt", MIMEType: "text/plain", Text: strings.Repeat("a", 64)},
		{URI: "file:///repo/part2.txt", MIMEType: "text/plain", Text: "second item text"},
	}
	multiRes := brokerMCPResourceRead("srv", "file:///repo/multi.txt", multiContents, 0, 16)
	multiItems := decodeResp(t, multiRes)
	if len(multiItems) != 2 {
		t.Fatalf("multi contents len = %d, want 2", len(multiItems))
	}
	if len(multiItems[0].Text) == 0 || !multiItems[0].Truncated || multiItems[0].NextOffset == nil || *multiItems[0].NextOffset <= 0 {
		t.Fatalf("unexpected first item: %+v", multiItems[0])
	}
	if multiItems[1].Text != "" {
		t.Fatalf("expected second item to fit 0 bytes after budget exhaustion, got %q", multiItems[1].Text)
	}
	if !multiItems[1].Truncated {
		t.Fatal("expected second item truncated=true")
	}
	if multiItems[1].NextOffset != nil {
		t.Fatalf("expected second item next_offset=nil, got %d", *multiItems[1].NextOffset)
	}

	// 3. Multi-byte UTF-8 text with sufficient limit paginates cleanly with strictly advancing offsets.
	utf8Text := "é中🚀aé中🚀b"
	utf8Contents := []mcp.ResourceContent{{
		URI:      "file:///repo/utf8_full.txt",
		MIMEType: "text/plain",
		Text:     utf8Text,
	}}
	var rebuilt strings.Builder
	offset := 0
	for step := 0; step < 20; step++ {
		res := brokerMCPResourceRead("srv", "file:///repo/utf8_full.txt", utf8Contents, offset, 5)
		items := decodeResp(t, res)
		rebuilt.WriteString(items[0].Text)
		if !items[0].Truncated {
			break
		}
		if items[0].NextOffset == nil || *items[0].NextOffset <= offset {
			t.Fatalf("step %d: non-advancing next_offset %v <= %d", step, items[0].NextOffset, offset)
		}
		offset = *items[0].NextOffset
	}
	if rebuilt.String() != utf8Text {
		t.Fatalf("rebuilt UTF-8 text = %q, want %q", rebuilt.String(), utf8Text)
	}
}

func TestMCPBrokerListToolsMultiOversizedDescriptionAndErrorServers(t *testing.T) {
	hugeDesc := strings.Repeat("x", maxMCPListBudget+4096)
	servers := []mcp.ServerTools{
		{Server: "broken", Error: "connection refused"},
		{Server: "empty", Tools: nil},
		{
			Server: "oversized",
			Tools: []mcp.Tool{
				{
					Name:        "giant_tool",
					Description: hugeDesc,
					InputSchema: json.RawMessage(`{"type":"object"}`),
				},
			},
		},
		{
			Server: "normal",
			Tools: []mcp.Tool{
				{
					Name:        "small_tool",
					Description: "small description",
					InputSchema: json.RawMessage(`{"type":"object"}`),
				},
			},
		},
	}

	type pageResp struct {
		Servers []struct {
			Server string `json:"server"`
			Error  string `json:"error"`
			Tools  []struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
		} `json:"servers"`
		Total      int    `json:"total"`
		NextCursor string `json:"next_cursor"`
	}

	// Page 0: preserves error-only server, emits truncated giant_tool, and advances cursor to "1".
	res0 := brokerMCPToolListMulti(servers, "", true, "")
	if res0.IsError {
		t.Fatalf("page 0 error: %s", res0.Text)
	}
	var p0 pageResp
	if err := json.Unmarshal([]byte(firstLine(res0.Text)), &p0); err != nil {
		t.Fatalf("decode page 0: %v", err)
	}
	if p0.Total != 2 {
		t.Fatalf("page 0 total = %d, want 2", p0.Total)
	}
	if p0.NextCursor != "1" {
		t.Fatalf("page 0 next_cursor = %q, want \"1\"", p0.NextCursor)
	}
	sawBroken := false
	sawGiant := false
	shownPage0 := 0
	for _, s := range p0.Servers {
		if s.Server == "broken" && s.Error == "connection refused" {
			sawBroken = true
		}
		for _, tl := range s.Tools {
			shownPage0++
			if s.Server == "oversized" && tl.Name == "giant_tool" {
				sawGiant = true
				if len(tl.Description) > 1024 {
					t.Fatalf("giant_tool description len = %d, want <= 1024", len(tl.Description))
				}
				if len(tl.InputSchema) != 0 {
					t.Fatalf("expected inputSchema omitted on oversized fallback, got %s", string(tl.InputSchema))
				}
			}
		}
	}
	if !sawBroken {
		t.Fatalf("page 0 dropped error-only server entry: %+v", p0.Servers)
	}
	if !sawGiant || shownPage0 != 1 {
		t.Fatalf("page 0 expected 1 tool (giant_tool), got shown=%d servers=%+v", shownPage0, p0.Servers)
	}

	// Page 1 (cursor="1"): returns small_tool and terminates with empty next_cursor.
	res1 := brokerMCPToolListMulti(servers, "", true, p0.NextCursor)
	if res1.IsError {
		t.Fatalf("page 1 error: %s", res1.Text)
	}
	var p1 pageResp
	if err := json.Unmarshal([]byte(firstLine(res1.Text)), &p1); err != nil {
		t.Fatalf("decode page 1: %v", err)
	}
	if p1.NextCursor != "" {
		t.Fatalf("page 1 next_cursor = %q, want empty", p1.NextCursor)
	}
	if len(p1.Servers) != 1 || p1.Servers[0].Server != "normal" || len(p1.Servers[0].Tools) != 1 || p1.Servers[0].Tools[0].Name != "small_tool" {
		t.Fatalf("unexpected page 1 servers: %+v", p1.Servers)
	}

	// Oversized tool at non-zero flat offset (start = 1) also advances cursor to start+1.
	serversOffset := []mcp.ServerTools{
		{
			Server: "first",
			Tools:  []mcp.Tool{{Name: "ok_tool", Description: "ok"}},
		},
		{
			Server: "second",
			Tools: []mcp.Tool{
				{Name: "giant_at_1", Description: hugeDesc},
				{Name: "after_giant", Description: "after"},
			},
		},
	}
	resAt1 := brokerMCPToolListMulti(serversOffset, "", false, "1")
	if resAt1.IsError {
		t.Fatalf("cursor=1 error: %s", resAt1.Text)
	}
	var pAt1 pageResp
	if err := json.Unmarshal([]byte(firstLine(resAt1.Text)), &pAt1); err != nil {
		t.Fatalf("decode cursor=1: %v", err)
	}
	if pAt1.NextCursor != "2" {
		t.Fatalf("cursor=1 next_cursor = %q, want \"2\"", pAt1.NextCursor)
	}
	if len(pAt1.Servers) != 1 || pAt1.Servers[0].Server != "second" || len(pAt1.Servers[0].Tools) != 1 || pAt1.Servers[0].Tools[0].Name != "giant_at_1" {
		t.Fatalf("unexpected cursor=1 result: %+v", pAt1.Servers)
	}
}

func TestMCPBrokerListToolsMultiToolNameMiss(t *testing.T) {
	t.Run("miss across configured servers returns not-found error listing searched servers", func(t *testing.T) {
		servers := []mcp.ServerTools{
			{
				Server: "alpha-srv",
				Tools:  []mcp.Tool{{Name: "tool_a", Description: "A"}},
			},
			{
				Server: "beta-srv",
				Tools:  []mcp.Tool{{Name: "tool_b", Description: "B"}},
			},
		}
		res := brokerMCPToolListMulti(servers, "missing_tool", true, "")
		if !res.IsError {
			t.Fatalf("expected IsError=true on multi-server tool_name miss, got ok: %s", res.Text)
		}
		for _, want := range []string{"missing_tool", "alpha-srv", "beta-srv"} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("error text %q missing %q", res.Text, want)
			}
		}
	})

	t.Run("miss with zero configured servers returns unconfigured not-found error", func(t *testing.T) {
		res := brokerMCPToolListMulti(nil, "missing_tool", true, "")
		if !res.IsError {
			t.Fatalf("expected IsError=true when no servers configured, got ok: %s", res.Text)
		}
		if !strings.Contains(res.Text, "missing_tool") || !strings.Contains(res.Text, "no MCP servers") {
			t.Errorf("unexpected error text: %q", res.Text)
		}
	})

	t.Run("miss with errored server preserves errored server entry", func(t *testing.T) {
		servers := []mcp.ServerTools{
			{
				Server: "broken-srv",
				Error:  "connection refused",
			},
			{
				Server: "healthy-srv",
				Tools:  []mcp.Tool{{Name: "tool_a", Description: "A"}},
			},
		}
		res := brokerMCPToolListMulti(servers, "missing_tool", true, "")
		if res.IsError {
			t.Fatalf("expected IsError=false when errored server entry is preserved, got error: %s", res.Text)
		}
		var resp struct {
			Servers []struct {
				Server string `json:"server"`
				Error  string `json:"error"`
			} `json:"servers"`
		}
		if err := json.Unmarshal([]byte(firstLine(res.Text)), &resp); err != nil {
			t.Fatalf("decode response: %v (raw: %s)", err, res.Text)
		}
		if len(resp.Servers) != 1 || resp.Servers[0].Server != "broken-srv" || resp.Servers[0].Error != "connection refused" {
			t.Fatalf("unexpected servers payload: %+v", resp.Servers)
		}
	})

	t.Run("matching tool across configured servers still succeeds", func(t *testing.T) {
		servers := []mcp.ServerTools{
			{
				Server: "alpha-srv",
				Tools:  []mcp.Tool{{Name: "tool_a", Description: "A"}},
			},
			{
				Server: "beta-srv",
				Tools:  []mcp.Tool{{Name: "tool_b", Description: "B"}},
			},
		}
		res := brokerMCPToolListMulti(servers, "tool_b", true, "")
		if res.IsError {
			t.Fatalf("unexpected error on matching tool_name: %s", res.Text)
		}
		if !strings.Contains(res.Text, `"beta-srv"`) || !strings.Contains(res.Text, `"tool_b"`) || strings.Contains(res.Text, `"alpha-srv"`) {
			t.Errorf("unexpected matching output: %s", res.Text)
		}
	})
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

	// mcp_list_tools with missing tool_name and no server_name returns an explicit not-found error
	missingOut := r.mcpListTools(ctx, tools.Call{Arguments: json.RawMessage(`{"tool_name":"nonexistent_tool"}`)})
	if !missingOut.IsError {
		t.Fatalf("mcp_list_tools(tool_name=nonexistent_tool) expected IsError=true, got ok: %s", missingOut.Text)
	}
	if !strings.Contains(missingOut.Text, "nonexistent_tool") || !strings.Contains(missingOut.Text, "demo") {
		t.Errorf("mcp_list_tools(tool_name=nonexistent_tool) expected missing tool and searched server in error, got: %s", missingOut.Text)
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
