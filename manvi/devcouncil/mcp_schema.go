package devcouncil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

const (
	// mcpSchemaResourceURL is the synthetic in-memory URI under which each
	// tool's InputSchema is registered with the JSON Schema compiler so local
	// fragment references (#/$defs/..., #/definitions/...) resolve without
	// touching the network or filesystem.
	mcpSchemaResourceURL = "mcp://local/input-schema.json"

	// maxMCPValidationErrorBytes bounds schema validation error text returned
	// to the model so untrusted schema titles/descriptions cannot swamp context.
	maxMCPValidationErrorBytes = 4 << 10
)

// denyRemoteSchemaLoader refuses every external $ref URI so an untrusted MCP
// server cannot trigger SSRF, filesystem reads, or unbounded remote fetches
// during schema compilation.
type denyRemoteSchemaLoader struct{}

func (denyRemoteSchemaLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("remote $ref %q is not permitted in MCP tool schemas", hygiene.EscapeLine(url))
}

type mcpSchemaCacheKey struct {
	mgr    *mcp.Manager
	server string
}

type mcpCachedTool struct {
	rawSchema  json.RawMessage
	compiled   *jsonschema.Schema
	compileErr error
	done       bool
}

type mcpServerSchemaEntry struct {
	tools map[string]*mcpCachedTool
}

// mcpSchemaCache caches MCP tool InputSchemas per (manager, server) and lazily
// compiles each tool's schema on first use.
type mcpSchemaCache struct {
	mu      sync.RWMutex
	servers map[mcpSchemaCacheKey]*mcpServerSchemaEntry
}

func (c *mcpSchemaCache) store(mgr *mcp.Manager, server string, list []mcp.Tool) {
	entry := &mcpServerSchemaEntry{
		tools: make(map[string]*mcpCachedTool, len(list)),
	}
	for _, t := range list {
		raw := append(json.RawMessage(nil), t.InputSchema...)
		entry.tools[t.Name] = &mcpCachedTool{rawSchema: raw}
	}
	c.mu.Lock()
	if c.servers == nil {
		c.servers = make(map[mcpSchemaCacheKey]*mcpServerSchemaEntry)
	}
	c.servers[mcpSchemaCacheKey{mgr: mgr, server: server}] = entry
	c.mu.Unlock()
}

func (c *mcpSchemaCache) getCompiled(mgr *mcp.Manager, server, tool string) (schema *jsonschema.Schema, serverCached bool, toolFound bool, err error) {
	key := mcpSchemaCacheKey{mgr: mgr, server: server}

	c.mu.RLock()
	entry := c.servers[key]
	if entry == nil {
		c.mu.RUnlock()
		return nil, false, false, nil
	}
	ct, ok := entry.tools[tool]
	if !ok {
		c.mu.RUnlock()
		return nil, true, false, nil
	}
	if ct.done {
		compiled, compileErr := ct.compiled, ct.compileErr
		c.mu.RUnlock()
		return compiled, true, true, compileErr
	}
	raw := ct.rawSchema
	c.mu.RUnlock()

	compiled, compileErr := compileMCPInputSchema(server, tool, raw)

	c.mu.Lock()
	if curEntry := c.servers[key]; curEntry != nil {
		if curTool := curEntry.tools[tool]; curTool != nil && !curTool.done {
			curTool.compiled = compiled
			curTool.compileErr = compileErr
			curTool.done = true
		}
	}
	c.mu.Unlock()

	return compiled, true, true, compileErr
}

// compileMCPInputSchema compiles an untrusted MCP tool InputSchema into a
// validator while enforcing mcp.MaxToolSchemaBytes and blocking remote $ref
// resolution.
func compileMCPInputSchema(server, tool string, raw json.RawMessage) (*jsonschema.Schema, error) {
	if len(raw) > mcp.MaxToolSchemaBytes {
		return nil, fmt.Errorf("inputSchema for %s/%s is %d bytes, past the %d-byte limit",
			server, tool, len(raw), mcp.MaxToolSchemaBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte(`{"type":"object"}`)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(trimmed))
	if err != nil {
		return nil, fmt.Errorf("invalid inputSchema JSON for %s/%s: %s",
			server, tool, sanitizeSchemaErr(err.Error()))
	}
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(denyRemoteSchemaLoader{})
	if err := compiler.AddResource(mcpSchemaResourceURL, doc); err != nil {
		return nil, fmt.Errorf("registering inputSchema for %s/%s: %s",
			server, tool, sanitizeSchemaErr(err.Error()))
	}
	compiled, err := compiler.Compile(mcpSchemaResourceURL)
	if err != nil {
		return nil, fmt.Errorf("compiling inputSchema for %s/%s: %s",
			server, tool, sanitizeSchemaErr(err.Error()))
	}
	return compiled, nil
}

// validateMCPArguments validates raw JSON object arguments against a compiled
// MCP tool InputSchema.
func validateMCPArguments(compiled *jsonschema.Schema, rawArgs json.RawMessage) error {
	val, err := jsonschema.UnmarshalJSON(bytes.NewReader(rawArgs))
	if err != nil {
		return fmt.Errorf("parsing arguments JSON: %s", sanitizeSchemaErr(err.Error()))
	}
	if err := compiled.Validate(val); err != nil {
		return fmt.Errorf("%s", sanitizeSchemaErr(err.Error()))
	}
	return nil
}

func sanitizeSchemaErr(msg string) string {
	escaped := hygiene.Escape(strings.TrimSpace(msg))
	if len(escaped) <= maxMCPValidationErrorBytes {
		return escaped
	}
	return truncateUTF8Bytes(escaped, maxMCPValidationErrorBytes) + "…"
}

// truncateUTF8Bytes returns the longest prefix of s whose byte length is at
// most maxBytes and that ends on a valid UTF-8 rune boundary.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	cut := s[:end]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}
