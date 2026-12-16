package cfgmerge

import (
	"fmt"
	"sort"
	"strings"
)

// Validate checks that every required key is present and non-blank.
func Validate(cfg map[string]string, required []string) error {
	var missing []string
	for _, k := range required {
		if strings.TrimSpace(cfg[k]) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("missing required config key(s): %s", strings.Join(missing, ", "))
}

// Redact returns a copy of cfg with sensitive keys masked.
func Redact(cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		low := strings.ToLower(k)
		sensitive := strings.Contains(low, "secret") ||
			strings.Contains(low, "token") ||
			strings.Contains(low, "password") ||
			strings.Contains(low, "api_key")
		if sensitive && v != "" {
			out[k] = "[REDACTED]"
		} else {
			out[k] = v
		}
	}
	return out
}
