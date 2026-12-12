package mcp

import (
	"fmt"
	"strings"
)

// ValidateServerName checks whether name is a valid MCP server identifier.
//
// Server names are restricted to [a-zA-Z0-9_.:-] and at most 256 bytes so they
// never contain '/' (keeping the first '/' in "mcp_call_tool <server>/<tool>"
// an unambiguous delimiter), control characters, whitespace, or shell
// metacharacters.
func ValidateServerName(name string) error {
	if name == "" {
		return fmt.Errorf("server name must not be empty")
	}
	if len(name) > maxToolNameLen {
		return fmt.Errorf("server name is %d bytes, past the %d-byte limit", len(name), maxToolNameLen)
	}
	if hasControlChars(name) {
		return fmt.Errorf("server name contains control characters: %q", truncateForMessage(name))
	}
	for _, r := range name {
		if !isServerNameRune(r) {
			return fmt.Errorf("server name %q contains %q; server names are limited to letters, digits, "+
				"and the characters _-.:", truncateForMessage(name), r)
		}
	}
	return nil
}

// ValidateToolName checks whether name is a valid MCP or Open Plugin tool
// identifier.
//
// Tool names are restricted to [a-zA-Z0-9_.:/-] and at most 256 bytes,
// supporting SEP-986 and the MCP 2025-11-25 Tools specification while refusing
// control characters, whitespace, shell metacharacters, empty slash segments
// (leading '/', trailing '/', or '//'), and '..' path-traversal segments.
func ValidateToolName(name string) error {
	if name == "" {
		return fmt.Errorf("tool name must not be empty")
	}
	if len(name) > maxToolNameLen {
		return fmt.Errorf("tool name is %d bytes, past the %d-byte limit", len(name), maxToolNameLen)
	}
	if hasControlChars(name) {
		return fmt.Errorf("tool name contains control characters: %q", truncateForMessage(name))
	}
	for _, r := range name {
		if !isServerNameRune(r) && r != '/' {
			return fmt.Errorf("tool name %q contains %q; tool names are limited to letters, digits, "+
				"and the characters _-.:/", truncateForMessage(name), r)
		}
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" {
			return fmt.Errorf("tool name %q contains an empty slash segment", truncateForMessage(name))
		}
		if seg == ".." {
			return fmt.Errorf("tool name %q contains a '..' path-traversal segment", truncateForMessage(name))
		}
	}
	return nil
}

func isServerNameRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '_' || r == '-' || r == '.' || r == ':':
		return true
	default:
		return false
	}
}
