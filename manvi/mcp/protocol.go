// Package mcp implements a Model Context Protocol client and manager: the
// initialize handshake for the revisions in handshakeVersions (2024-11-05
// through ProtocolVersionLatest) and the 2.0-stateless request envelope, plus
// the Open Plugin 1.0 standard. It is written against the standard library and
// has no MCP SDK; its only imports from outside the standard library are this
// module's childenv package and DevCouncil's go_orchestrator/proc.
package mcp

import "encoding/json"

// Protocol versions supported.
const (
	// ProtocolVersionLatest is the handshake revision this client asks for: the
	// newest entry of handshakeVersions, which is built from it so the two
	// cannot drift. The lifecycle specification has the client send the latest
	// version it supports. It was "2025-03-20", which is no revision (a server
	// that negotiates exactly counter-offers or, configured modern-first,
	// refuses it with -32022), and then "2025-03-26" while the client already
	// read replies up to 2025-11-25.
	ProtocolVersionLatest     = "2025-11-25"
	ProtocolVersion20250326   = "2025-03-26"
	ProtocolVersionMCP20      = "2.0-stateless"
	ProtocolVersionLegacy     = "2024-11-05"
	OpenPluginStandardVersion = "1.0"
	JSONRPCVersion            = "2.0"
)

// handshakeVersions are the revisions this client will talk after an
// `initialize`: the ones whose requests and results it reads. A server that
// answers with anything else — a per-request revision such as 2026-07-28, which
// has no handshake, or a string nobody defined — has not agreed to a protocol
// this client speaks, and the specification has the client disconnect.
var handshakeVersions = []string{"2024-11-05", ProtocolVersion20250326, "2025-06-18", ProtocolVersionLatest}

// Request is a JSON-RPC 2.0 / MCP 2.0 request envelope.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	// Meta carries stateless execution metadata in MCP 2.0.
	Meta map[string]any `json:"_meta,omitempty"`
}

// Response is a JSON-RPC 2.0 / MCP 2.0 response envelope.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
	Meta    map[string]any  `json:"_meta,omitempty"`

	// synthetic marks a reply this client made up to fail a pending request
	// (failAllPending), as opposed to one the server wrote. It is never decoded
	// from the wire.
	synthetic bool
}

// Notification is a JSON-RPC 2.0 one-way notification.
type Notification struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCError is a standard JSON-RPC error.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// Standard JSON-RPC error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
	// CodeUnsupportedProtocol is MCP's answer to a revision the server does not
	// serve; its data carries `supported` and `requested`.
	CodeUnsupportedProtocol = -32022
)

// Implementation describes a client or server implementation.
type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ClientCapabilities declares features the client supports.
type ClientCapabilities struct {
	Roots     *RootsCapability     `json:"roots,omitempty"`
	Sampling  *SamplingCapability  `json:"sampling,omitempty"`
	Resources *ResourcesCapability `json:"resources,omitempty"`
	Stateless bool                 `json:"stateless,omitempty"`
}

// RootsCapability configures workspace root capabilities.
type RootsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// Root describes a workspace root URI exposed to an MCP server.
type Root struct {
	URI  string `json:"uri"`
	Name string `json:"name,omitempty"`
}

// ListRootsResult is returned in response to a server's "roots/list" request.
type ListRootsResult struct {
	Roots []Root `json:"roots"`
}

// SamplingCapability configures sampling support.
type SamplingCapability struct{}

// ResourcesCapability configures resource subscriptions.
type ResourcesCapability struct {
	Subscribe bool `json:"subscribe,omitempty"`
}

// ServerCapabilities declares features the server provides.
type ServerCapabilities struct {
	Tools     *ToolsCapability     `json:"tools,omitempty"`
	Resources *ResourcesCapability `json:"resources,omitempty"`
	Prompts   *PromptsCapability   `json:"prompts,omitempty"`
	Logging   *LoggingCapability   `json:"logging,omitempty"`
	Stateless bool                 `json:"stateless,omitempty"`
}

// ToolsCapability indicates tool support.
type ToolsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// PromptsCapability indicates prompt template support.
type PromptsCapability struct {
	ListChanged bool `json:"listChanged,omitempty"`
}

// LoggingCapability indicates logging support.
type LoggingCapability struct{}

// InitializeParams is sent in the "initialize" request.
type InitializeParams struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ClientCapabilities `json:"capabilities"`
	ClientInfo      Implementation     `json:"clientInfo"`
}

// InitializeResult is returned from the "initialize" request.
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      Implementation     `json:"serverInfo"`
	Instructions    string             `json:"instructions,omitempty"`
}

// Tool describes an MCP / Open Plugin tool definition.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema"`
	// ReadOnly hints whether the tool is non-mutating.
	ReadOnly bool `json:"readOnly,omitempty"`
}

// ListToolsResult is returned from "tools/list".
type ListToolsResult struct {
	Tools      []Tool `json:"tools"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// CallToolParams is sent in "tools/call".
type CallToolParams struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// ContentBlock is a typed content element returned by tools or prompts.
type ContentBlock struct {
	Type        string           `json:"type"` // "text", "image", "audio", "resource", "resource_link"
	Text        string           `json:"text,omitempty"`
	Data        string           `json:"data,omitempty"`
	MIMEType    string           `json:"mimeType,omitempty"`
	Resource    *ResourceContent `json:"resource,omitempty"`
	URI         string           `json:"uri,omitempty"`
	Name        string           `json:"name,omitempty"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Size        *int64           `json:"size,omitempty"`
}

// CallToolResult is returned from "tools/call".
type CallToolResult struct {
	Content           []ContentBlock  `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError,omitempty"`
}

// Resource describes an MCP data resource.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType,omitempty"`
}

// ListResourcesResult is returned from "resources/list".
type ListResourcesResult struct {
	Resources  []Resource `json:"resources"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

// ReadResourceParams is sent in "resources/read".
type ReadResourceParams struct {
	URI string `json:"uri"`
}

// ResourceContent is one resource payload.
type ResourceContent struct {
	URI      string `json:"uri"`
	MIMEType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ReadResourceResult is returned from "resources/read".
type ReadResourceResult struct {
	Contents []ResourceContent `json:"contents"`
}

// Prompt describes a prompt template.
type Prompt struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

// PromptArgument describes an argument to a prompt template.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// ListPromptsResult is returned from "prompts/list".
type ListPromptsResult struct {
	Prompts    []Prompt `json:"prompts"`
	NextCursor string   `json:"nextCursor,omitempty"`
}

// GetPromptParams is sent in "prompts/get".
type GetPromptParams struct {
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments,omitempty"`
}

// PromptMessage is a message in a prompt template.
type PromptMessage struct {
	Role    string         `json:"role"`
	Content []ContentBlock `json:"content"`
}

// GetPromptResult is returned from "prompts/get".
type GetPromptResult struct {
	Description string          `json:"description,omitempty"`
	Messages    []PromptMessage `json:"messages"`
}
