package cfgmerge

import "strings"

// Merge combines base, overlay, and env layers into one configuration map
// without mutating any input map.
func Merge(base, overlay, env map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay)+len(env))
	for k, v := range base {
		out[k] = v
	}
	for _, layer := range []map[string]string{overlay, env} {
		for k, v := range layer {
			if strings.TrimSpace(v) == "" {
				if cur, ok := out[k]; ok && strings.TrimSpace(cur) != "" {
					continue
				}
			}
			out[k] = v
		}
	}
	return out
}
