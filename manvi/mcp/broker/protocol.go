// Package broker implements a persistent local MCP catalog broker service.
//
// It owns warm mcp.Manager server processes across Manvi sessions, maintains a
// bounded schema index per workspace root, enforces OS-user IPC authentication
// and per-workspace isolation, watches mcp-trust.json for immediate revocation
// teardown, propagates live tools/list_changed updates to subscribed sessions,
// and enforces strict 256 KiB response caps at the broker boundary.
package broker

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

const (
	// MaxPayloadBytes is the strict upper bound (256 KiB) on any single broker
	// listing, catalog update, resource read, or tool call response.
	MaxPayloadBytes = 256 << 10

	// MaxCatalogDescBytes caps individual tool descriptions in catalog summaries.
	MaxCatalogDescBytes = 1024

	// MaxCatalogSchemaBytes caps an individual tool's InputSchema in the index.
	MaxCatalogSchemaBytes = 64 << 10

	// MaxToolContentParts bounds content blocks returned from a tool call.
	MaxToolContentParts = 512

	// SocketEnv overrides the local IPC socket path (used by tests and operators).
	SocketEnv = "MANVI_MCP_BROKER_SOCKET"
)

// Envelope is a line-delimited JSON-RPC-like frame exchanged over the local IPC socket.
type Envelope struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Event  string          `json:"event,omitempty"`
}

// RegisterParams binds an IPC connection to one canonical workspace root.
type RegisterParams struct {
	WorkspaceRoot string          `json:"workspace_root"`
	ConfigSource  mcp.ConfigSource `json:"config_source,omitempty"`
}

// RegisterResult acknowledges workspace registration.
type RegisterResult struct {
	WorkspaceRoot string `json:"workspace_root"`
	Servers       []string `json:"servers,omitempty"`
}

// CatalogTool is a bounded, indexed MCP tool entry served to sessions.
type CatalogTool struct {
	Server      string          `json:"server"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// CatalogServer summarizes one server's indexed tools in the catalog.
type CatalogServer struct {
	Server string        `json:"server"`
	Tools  []CatalogTool `json:"tools,omitempty"`
	Error  string        `json:"error,omitempty"`
	Static bool          `json:"static,omitempty"`
}

// CatalogSnapshot is the bounded catalog state for one workspace.
type CatalogSnapshot struct {
	WorkspaceRoot string          `json:"workspace_root"`
	Revision      int64           `json:"revision"`
	Servers       []CatalogServer `json:"servers,omitempty"`
	Revoked       []string        `json:"revoked,omitempty"`
	Truncated     bool            `json:"truncated,omitempty"`
}

// ListToolsParams requests tool listings for one server or all servers.
type ListToolsParams struct {
	ServerName string `json:"server_name,omitempty"`
}

// ListToolsResult is the bounded reply to tools/list.
type ListToolsResult struct {
	Servers   []mcp.ServerTools `json:"servers,omitempty"`
	Tools     []mcp.Tool        `json:"tools,omitempty"`
	Truncated bool              `json:"truncated,omitempty"`
}

// CallToolParams invokes one tool on a named server.
type CallToolParams struct {
	ServerName string         `json:"server_name"`
	ToolName   string         `json:"tool_name"`
	Arguments  map[string]any `json:"arguments,omitempty"`
}

// CallToolResponse is the bounded reply to tools/call.
type CallToolResponse struct {
	Result    mcp.CallToolResult `json:"result"`
	Truncated bool               `json:"truncated,omitempty"`
	Note      string             `json:"note,omitempty"`
}

// ListResourcesParams requests resources from a named server.
type ListResourcesParams struct {
	ServerName string `json:"server_name"`
}

// ListResourcesResult is the bounded reply to resources/list.
type ListResourcesResult struct {
	Resources []mcp.Resource `json:"resources,omitempty"`
	Truncated bool           `json:"truncated,omitempty"`
}

// ReadResourceParams reads one resource URI from a named server.
type ReadResourceParams struct {
	ServerName string `json:"server_name"`
	URI        string `json:"uri"`
}

// ReadResourceResult is the bounded reply to resources/read.
type ReadResourceResult struct {
	Contents  []mcp.ResourceContent `json:"contents,omitempty"`
	Truncated bool                  `json:"truncated,omitempty"`
}

// BoundTool trims a tool's description and schema to catalog bounds.
func BoundTool(server string, t mcp.Tool) CatalogTool {
	desc := t.Description
	if len(desc) > MaxCatalogDescBytes {
		desc = desc[:MaxCatalogDescBytes-3] + "..."
	}
	schema := t.InputSchema
	if len(schema) == 0 || !json.Valid(schema) {
		schema = json.RawMessage(`{"type":"object"}`)
	} else if len(schema) > MaxCatalogSchemaBytes {
		// Fall back to a minimal valid schema if a server's schema exceeds per-tool bound.
		schema = json.RawMessage(`{"type":"object"}`)
	}
	return CatalogTool{
		Server:      server,
		Name:        t.Name,
		Description: desc,
		InputSchema: schema,
	}
}

// BoundCatalogSnapshot trims snap so its JSON encoding fits strictly within
// maxBytes (leaving headroom for envelope framing).
func BoundCatalogSnapshot(snap CatalogSnapshot, maxBytes int) CatalogSnapshot {
	if maxBytes <= 0 || maxBytes > MaxPayloadBytes {
		maxBytes = MaxPayloadBytes
	}
	// Reserve 1 KiB for outer Envelope framing.
	budget := maxBytes - 1024
	if budget < 2048 {
		budget = maxBytes
	}
	if data, err := json.Marshal(snap); err == nil && len(data) <= budget {
		return snap
	}

	out := CatalogSnapshot{
		WorkspaceRoot: snap.WorkspaceRoot,
		Revision:      snap.Revision,
		Revoked:       snap.Revoked,
		Truncated:     true,
	}
	for _, srv := range snap.Servers {
		candidate := CatalogServer{
			Server: srv.Server,
			Error:  truncateString(srv.Error, MaxCatalogDescBytes),
			Static: srv.Static,
		}
		for _, tool := range srv.Tools {
			candidate.Tools = append(candidate.Tools, tool)
			testOut := out
			testOut.Servers = append(append([]CatalogServer(nil), out.Servers...), candidate)
			if data, err := json.Marshal(testOut); err != nil || len(data) > budget {
				candidate.Tools = candidate.Tools[:len(candidate.Tools)-1]
				if len(candidate.Tools) > 0 || candidate.Error != "" {
					out.Servers = append(out.Servers, candidate)
				}
				return out
			}
		}
		testOut := out
		testOut.Servers = append(append([]CatalogServer(nil), out.Servers...), candidate)
		if data, err := json.Marshal(testOut); err != nil || len(data) > budget {
			return out
		}
		out.Servers = append(out.Servers, candidate)
	}
	return out
}

// BoundServerTools trims a list of ServerTools so its JSON payload stays
// strictly within maxBytes.
func BoundServerTools(servers []mcp.ServerTools, maxBytes int) ([]mcp.ServerTools, bool) {
	if maxBytes <= 0 || maxBytes > MaxPayloadBytes {
		maxBytes = MaxPayloadBytes
	}
	budget := maxBytes - 1024
	if budget < 2048 {
		budget = maxBytes
	}
	if data, err := json.Marshal(ListToolsResult{Servers: servers}); err == nil && len(data) <= budget {
		return servers, false
	}

	out := make([]mcp.ServerTools, 0, len(servers))
	for _, srv := range servers {
		candidate := mcp.ServerTools{
			Server: srv.Server,
			Error:  truncateString(srv.Error, MaxCatalogDescBytes),
			Static: srv.Static,
		}
		for _, t := range srv.Tools {
			bt := BoundTool(srv.Server, t)
			candidate.Tools = append(candidate.Tools, mcp.Tool{
				Name:        bt.Name,
				Description: bt.Description,
				InputSchema: bt.InputSchema,
			})
			test := append(append([]mcp.ServerTools(nil), out...), candidate)
			if data, err := json.Marshal(ListToolsResult{Servers: test, Truncated: true}); err != nil || len(data) > budget {
				candidate.Tools = candidate.Tools[:len(candidate.Tools)-1]
				if len(candidate.Tools) > 0 || candidate.Error != "" {
					out = append(out, candidate)
				}
				return out, true
			}
		}
		test := append(append([]mcp.ServerTools(nil), out...), candidate)
		if data, err := json.Marshal(ListToolsResult{Servers: test, Truncated: true}); err != nil || len(data) > budget {
			return out, true
		}
		out = append(out, candidate)
	}
	return out, true
}

// BoundCallToolResult trims a CallToolResult so its JSON payload stays strictly
// within maxBytes.
func BoundCallToolResult(res *mcp.CallToolResult, maxBytes int) CallToolResponse {
	if maxBytes <= 0 || maxBytes > MaxPayloadBytes {
		maxBytes = MaxPayloadBytes
	}
	budget := maxBytes - 1024
	if budget < 2048 {
		budget = maxBytes
	}
	if res == nil {
		return CallToolResponse{}
	}
	blocks := res.Content
	var notes []string
	truncated := false
	if len(blocks) > MaxToolContentParts {
		notes = append(notes, fmt.Sprintf("the server returned %d content blocks; only the first %d are shown",
			len(blocks), MaxToolContentParts))
		blocks = blocks[:MaxToolContentParts]
		truncated = true
	}

	out := make([]mcp.ContentBlock, 0, len(blocks))
	used := 0
	// Account for JSON escaping overhead conservatively by checking marshaled size.
	for _, b := range blocks {
		candidate := b
		remaining := budget - used
		if remaining <= 0 {
			truncated = true
			break
		}
		if len(candidate.Text) > remaining {
			candidate.Text = candidate.Text[:remaining]
			truncated = true
		}
		if len(candidate.Data) > remaining {
			candidate.Data = candidate.Data[:remaining]
			truncated = true
		}
		testResp := CallToolResponse{
			Result:    mcp.CallToolResult{Content: append(append([]mcp.ContentBlock(nil), out...), candidate), IsError: res.IsError},
			Truncated: truncated,
			Note:      strings.Join(notes, "; "),
		}
		data, err := json.Marshal(testResp)
		if err != nil || len(data) > budget {
			// Shrink text/data to fit remaining byte budget.
			if candidate.Text != "" {
				overflow := len(data) - budget + 64
				if overflow < len(candidate.Text) {
					candidate.Text = candidate.Text[:len(candidate.Text)-overflow]
					out = append(out, candidate)
				}
			}
			truncated = true
			break
		}
		out = append(out, candidate)
		used = len(data)
		if truncated {
			break
		}
	}
	if truncated {
		notes = append(notes, fmt.Sprintf("the reply was capped at %d bytes at the broker boundary", maxBytes))
	}
	return CallToolResponse{
		Result:    mcp.CallToolResult{Content: out, IsError: res.IsError},
		Truncated: truncated,
		Note:      strings.Join(notes, "; "),
	}
}

// BoundResources trims a resource listing to fit strictly within maxBytes.
func BoundResources(resources []mcp.Resource, maxBytes int) ([]mcp.Resource, bool) {
	if maxBytes <= 0 || maxBytes > MaxPayloadBytes {
		maxBytes = MaxPayloadBytes
	}
	budget := maxBytes - 1024
	if budget < 2048 {
		budget = maxBytes
	}
	if data, err := json.Marshal(ListResourcesResult{Resources: resources}); err == nil && len(data) <= budget {
		return resources, false
	}
	out := make([]mcp.Resource, 0, len(resources))
	for _, r := range resources {
		r.Description = truncateString(r.Description, MaxCatalogDescBytes)
		test := append(append([]mcp.Resource(nil), out...), r)
		if data, err := json.Marshal(ListResourcesResult{Resources: test, Truncated: true}); err != nil || len(data) > budget {
			return out, true
		}
		out = append(out, r)
	}
	return out, true
}

// BoundResourceContents trims resource read contents to fit strictly within maxBytes.
func BoundResourceContents(contents []mcp.ResourceContent, maxBytes int) ([]mcp.ResourceContent, bool) {
	if maxBytes <= 0 || maxBytes > MaxPayloadBytes {
		maxBytes = MaxPayloadBytes
	}
	budget := maxBytes - 1024
	if budget < 2048 {
		budget = maxBytes
	}
	if data, err := json.Marshal(ReadResourceResult{Contents: contents}); err == nil && len(data) <= budget {
		return contents, false
	}
	out := make([]mcp.ResourceContent, 0, len(contents))
	for _, c := range contents {
		test := append(append([]mcp.ResourceContent(nil), out...), c)
		data, err := json.Marshal(ReadResourceResult{Contents: test, Truncated: true})
		if err == nil && len(data) <= budget {
			out = append(out, c)
			continue
		}
		if c.Text != "" {
			overflow := len(data) - budget + 64
			if overflow < len(c.Text) {
				c.Text = c.Text[:len(c.Text)-overflow]
				out = append(out, c)
			}
		}
		return out, true
	}
	return out, true
}

func truncateString(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}
