package mcp

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
)

const maxCompiledSchemaCacheEntries = 512

var defaultSchemaCache = newSchemaCache(maxCompiledSchemaCacheEntries)

type schemaCacheKey struct {
	serverName string
	toolName   string
	schemaHash [sha256.Size]byte
}

type schemaCacheEntry struct {
	compiled     *schemaval.CompiledSchema
	uncompilable bool
	compileErr   string
}

type schemaCacheNode struct {
	key   schemaCacheKey
	entry schemaCacheEntry
}

type schemaCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[schemaCacheKey]*list.Element
	order      *list.List
}

func newSchemaCache(maxEntries int) *schemaCache {
	if maxEntries <= 0 {
		maxEntries = maxCompiledSchemaCacheEntries
	}
	return &schemaCache{
		maxEntries: maxEntries,
		entries:    make(map[schemaCacheKey]*list.Element),
		order:      list.New(),
	}
}

func (c *schemaCache) get(key schemaCacheKey) (schemaCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return schemaCacheEntry{}, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*schemaCacheNode).entry, true
}

func (c *schemaCache) put(key schemaCacheKey, entry schemaCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		elem.Value.(*schemaCacheNode).entry = entry
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&schemaCacheNode{key: key, entry: entry})
	c.entries[key] = elem
	for len(c.entries) > c.maxEntries {
		back := c.order.Back()
		if back == nil {
			break
		}
		node := back.Value.(*schemaCacheNode)
		delete(c.entries, node.key)
		c.order.Remove(back)
	}
}

func (c *schemaCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// getOrCompile returns the cached compiled schema for (serverName, toolName,
// sha256(trimmed)), compiling and caching it on a miss. Returns cacheHit=true
// when served from the cache. Any compile failure is cached as uncompilable so
// broken third-party schemas degrade safely without repeated recompilation.
func (c *schemaCache) getOrCompile(serverName, toolName string, trimmed []byte) (schemaCacheEntry, bool) {
	key := schemaCacheKey{
		serverName: serverName,
		toolName:   toolName,
		schemaHash: sha256.Sum256(trimmed),
	}
	if entry, ok := c.get(key); ok {
		return entry, true
	}
	name := toolName
	if serverName != "" && toolName != "" {
		name = serverName + "/" + toolName
	} else if name == "" {
		name = "mcp_tool"
	}
	compiled, err := schemaval.CompileInputSchema(name, trimmed)
	var entry schemaCacheEntry
	if err != nil {
		entry = schemaCacheEntry{
			uncompilable: true,
			compileErr:   hygiene.EscapeLine(err.Error()),
		}
	} else {
		entry = schemaCacheEntry{compiled: compiled}
	}
	c.put(key, entry)
	return entry, false
}

// ValidateToolArguments checks decoded MCP tool call arguments against a JSON
// Schema using the shared jsonschema/v6 engine and multi-error formatter.
// Schemas that cannot be compiled (such as remote $ref URIs or malformed
// third-party schemas) degrade safely and return nil so the call can proceed
// to policy gating and the MCP server.
func ValidateToolArguments(schemaRaw json.RawMessage, args map[string]any) error {
	_, err := validateToolArgumentsWithCache(defaultSchemaCache, "", "", schemaRaw, args, false)
	return err
}

// ValidateToolArgumentsFor checks decoded MCP tool call arguments against a
// cached compiled JSON Schema keyed by (serverName, toolName, schema_hash) and
// formats failures identically to native tool validation:
//
//	invalid arguments for <server>/<tool>: <reasons>. No action was taken.
//
// Schemas that cannot be compiled degrade safely and return nil.
func ValidateToolArgumentsFor(serverName, toolName string, schemaRaw json.RawMessage, args map[string]any) error {
	_, err := validateToolArgumentsWithCache(defaultSchemaCache, serverName, toolName, schemaRaw, args, true)
	return err
}

// ValidateToolArgumentsDetailed checks decoded MCP tool call arguments against
// a cached compiled JSON Schema keyed by (serverName, toolName, schema_hash).
// When the schema cannot be compiled, local validation is bypassed safely
// (err == nil) and warning describes the compile failure so callers can record
// and surface a visible diagnostic rather than failing silently.
func ValidateToolArgumentsDetailed(serverName, toolName string, schemaRaw json.RawMessage, args map[string]any) (warning string, err error) {
	return validateToolArgumentsWithCache(defaultSchemaCache, serverName, toolName, schemaRaw, args, true)
}

func validateToolArgumentsWithCache(
	cache *schemaCache,
	serverName, toolName string,
	schemaRaw json.RawMessage,
	args map[string]any,
	includeHeader bool,
) (string, error) {
	trimmed := bytes.TrimSpace(schemaRaw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("true")) {
		return "", nil
	}

	target := toolName
	if serverName != "" && toolName != "" {
		target = serverName + "/" + toolName
	} else if target == "" {
		target = "mcp_tool"
	}

	entry, _ := cache.getOrCompile(serverName, toolName, trimmed)
	if entry.uncompilable || entry.compiled == nil {
		reason := entry.compileErr
		if reason == "" {
			reason = "schema could not be compiled"
		}
		warning := fmt.Sprintf("schema validation bypassed for %s: inputSchema could not be compiled (%s)",
			hygiene.EscapeLine(target), truncateForMessage(reason))
		return warning, nil
	}

	if args == nil {
		if includeHeader {
			return "", fmt.Errorf("invalid arguments for %s: arguments must be a JSON object. No action was taken.", target)
		}
		return "", errors.New("arguments must be a JSON object")
	}

	if err := entry.compiled.Validate(args); err != nil {
		if includeHeader {
			return "", errors.New(schemaval.FormatValidationError(target, entry.compiled, err))
		}
		return "", errors.New(schemaval.FormatValidationReasons(entry.compiled, err))
	}
	return "", nil
}
