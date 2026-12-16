package cfgmerge

import (
	"fmt"
	"strings"
)

// Validate checks that every required key is present and non-empty.
func Validate(cfg map[string]string, required []string) error {
	for _, k := range required {
		if cfg[k] == "" {
			return fmt.Errorf("missing key %s", k)
		}
	}
	return nil
}

// Redact returns a copy of cfg with sensitive keys masked.
func Redact(cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		// Bug: case-sensitive check and misses token/password/api_key.
		if strings.Contains(k, "secret") {
			out[k] = "[REDACTED]"
		} else {
			out[k] = v
		}
	}
	return out
}
